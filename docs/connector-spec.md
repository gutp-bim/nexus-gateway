# Connector Wire Protocol Specification

Version: 1.0 (nexus-gateway v0.x)  
Status: Normative

This document defines the complete contract a connector container must satisfy to interoperate with nexus-gateway. It covers NATS topics, message schemas, container environment, point list format, and the Connector Catalog manifest.

Reference implementations: [`connector/bacnet/`](../connector/bacnet/), [`connector/opcua/`](../connector/opcua/), [`connector/mqtt/`](../connector/mqtt/)

---

## Contents

1. [Architecture overview](#1-architecture-overview)
2. [NATS topology](#2-nats-topology)
3. [Telemetry channel — Common Event](#3-telemetry-channel--common-event)
4. [Control channel — Write command](#4-control-channel--write-command)
5. [Container contract](#5-container-contract)
6. [Point list format](#6-point-list-format)
7. [Connector Catalog manifest](#7-connector-catalog-manifest)
8. [Idempotency requirements](#8-idempotency-requirements)
9. [Behaviour rules summary](#9-behaviour-rules-summary)

---

## 1. Architecture overview

```
Field device
    │  (BACnet / OPC-UA / MQTT / …)
    ▼
┌─────────────────────┐
│  Connector container │   publishes Common Events
│  (your code here)   │ ─────────────────────────────►  NATS JetStream
│                     │                                  stream: EVENTS
│                     │ ◄───────────────────────────── NATS core request-reply
│                     │   receives write commands        subject: cmd.<proto>.<id>
└─────────────────────┘
                                    │
                          ┌─────────▼───────────┐
                          │   nexus-gateway core  │
                          │  (normalizer / egress)│
                          └───────────────────────┘
                                    │  gRPC
                                    ▼
                             Building OS (BOS)
```

A connector has exactly two NATS interactions:

| Direction | Mechanism | Subject |
|-----------|-----------|---------|
| Connector → Gateway | JetStream publish | `evt.<protocol>.<connector_id>` |
| Gateway → Connector | Core request-reply | `cmd.<protocol>.<connector_id>` |

The gateway is responsible for everything above NATS: normalization, BOS provisioning, store-and-forward, and mTLS to BOS.

---

## 2. NATS topology

### 2.1 EVENTS stream

The gateway provisions the stream. Connectors do not create it; they only publish to it.

| Parameter | Value |
|-----------|-------|
| Stream name | `EVENTS` |
| Subject filter | `evt.>` |
| Retention | Limits (not Work Queue) |
| Storage | File |
| Max age | 48 hours |
| Max bytes | 2 GiB |
| Discard policy | Old (drop head when full) |

### 2.2 Subject naming

```
evt.<protocol>.<connector_id>
```

Examples:
- `evt.bacnet.bacnet-01`
- `evt.opcua.opcua-01`
- `evt.mqtt.mqtt-edge`

**Rules:**
- `<protocol>` must be a lowercase ASCII identifier matching the CONNECTOR_MAP key (see §5.3).
- `<connector_id>` must match the `CONNECTOR_ID` environment variable.
- Connectors **must not** publish to subjects outside `evt.<protocol>.<connector_id>`.

### 2.3 Control subject

```
cmd.<protocol>.<connector_id>
```

The gateway sends a NATS core `Request` to this subject. Connectors **subscribe** to it and must **reply** synchronously (within the request timeout, default 5 s). This is not JetStream; it is NATS core request-reply.

### 2.4 MQTT subscription-sync subjects (#119, docs/adr/0008)

```
cfg.mqtt.<connector_id>.status
cfg.mqtt.<connector_id>.apply
```

MQTT-only. Same NATS core request-reply shape as §2.3, used by the gateway's `internal/mqttsync` to converge a running MQTT connector's broker subscriptions to the Building OS Point List without a restart — see §6.3 for the point config fields these carry.

`.status` takes an empty request and replies with the connector's currently applied state:

```json
{
  "applied_revision": "sha256:...",
  "subscriptions": [ { "topic": "...", "qos": 1, "writable": false, ... } ]
}
```

`.apply` takes a full desired subscription set and replies with the outcome:

```json
// request
{ "revision": "sha256:...", "points": [ { "topic": "...", "qos": 1, ... } ] }

// reply
{
  "applied": true,
  "applied_revision": "sha256:...",
  "subscribed_count": 12,
  "added": ["..."], "changed": ["..."], "removed": ["..."],
  "errors": []
}
```

The connector Subscribes every added/changed topic first; if any of them fails, it aborts without touching anything else — `applied` is `false`, `applied_revision`/`subscriptions` are unchanged from before the request, and the previously applied subscriptions are retained. Only once every addition/change succeeds are the removed topics Unsubscribed (best-effort — a failure there is reported in `errors` but does not block the commit) and the new state applied. A topic already covered by a static `MQTT_SUBSCRIPTIONS` wildcard filter never gets its own explicit Subscribe/Unsubscribe call — only its point-list-routing metadata changes.

---

## 3. Telemetry channel — Common Event

### 3.1 Schema

The core fields are required; `attributes` is optional. Published as UTF-8 JSON, no envelope or framing.

```json
{
  "protocol":     "bacnet",
  "connector_id": "bacnet-01",
  "local_id":     "analogInput,0",
  "device_ref":   "device-001",
  "value":        23.5,
  "unit":         "degC",
  "quality":      "Good",
  "timestamp":    "2026-06-20T04:30:00Z",
  "attributes":   {}
}
```

| Field | Type | Description |
|-------|------|-------------|
| `protocol` | string | Protocol name. Must match the subject prefix (`evt.<protocol>.*`). |
| `connector_id` | string | Value of `CONNECTOR_ID` env var. Must match the subject suffix. |
| `local_id` | string | Native protocol address of the data point. **Never** a canonical `point_id`. |
| `device_ref` | string | Device identifier, opaque except for BACnet: there, a Device instance number tells apart Devices that reuse the same `local_id`, so the BACnet connector always sends the instance it read (ADR-0012). |
| `value` | number | Numeric present-value. Non-numeric values are not supported in v1. |
| `unit` | string | Engineering unit string (e.g. `"degC"`, `"Pa"`, `""`). May be empty. |
| `quality` | string | One of `"Good"`, `"Bad"`, `"Uncertain"`. |
| `timestamp` | string | RFC 3339 UTC timestamp of the observation (`…Z` suffix required). |
| `attributes` | object | Optional string-to-string ancillary values; never a substitute for the primary typed `value`. |

### 3.2 `local_id` format

`local_id` is the connector's native address for the data point, taken directly from the point list (see §6). The gateway never interprets it. Examples:

| Protocol | Example `local_id` |
|----------|--------------------|
| BACnet | `"analogInput,0"` |
| OPC-UA | `"ns=2;s=Temperature"` |
| MQTT | `"sensors/floor3/temp"` |

**MQTT:** `local_id` is always the concrete MQTT topic the broker delivered. `MQTT_SUBSCRIPTIONS` may use MQTT wildcard filters (`+`, `#`) to keep the broker subscription count bounded. The received concrete topic is matched to `MQTT_POINTS` by exact string equality first; if none matches, the most specific `MQTT_POINTS[].topic` that is itself a wildcard filter supplies the metadata (`device_ref`, `unit`), and the concrete topic — never the filter — is emitted as `local_id` (#173). Such wildcard-matched topics are rate-limited (`MQTT_WILDCARD_MIN_INTERVAL`); exactly configured topics never are. Messages arriving on a topic matched by no point are acknowledged immediately and discarded. The gateway Normalizer looks up the concrete topic string in the Point List to resolve the canonical `point_id`; the connector never performs this resolution.

### 3.3 `quality` semantics

| Value | Meaning |
|-------|---------|
| `"Good"` | Device read succeeded; value is reliable. |
| `"Bad"` | Device unreachable, comm failure, or hardware fault. |
| `"Uncertain"` | Device responded but with a non-fatal warning status. |

**BACnet:** the connector reads `status-flags` with `present-value` (poll and COV). FAULT is `"Bad"`, OUT_OF_SERVICE is `"Uncertain"` (the value may be a manual substitute), and IN_ALARM or OVERRIDDEN alone stay `"Good"`. An object without `status-flags` is `"Good"` when the read succeeds; if the flags exist but could not be read, the value is `"Uncertain"`.

Publish `"Bad"` quality events rather than dropping them — the gateway forwards quality to BOS so it can alert operators.

### 3.4 Publish behaviour

- Use JetStream `Publish` (acknowledged publish), not core `Publish`.
- On NATS publish error, **log and skip** — do not terminate. The gateway's store-and-forward handles downstream outages; the connector must remain healthy.
- Do not buffer events in memory for retry. Each poll cycle publishes fresh values.

### 3.5 BACnet COV subscription behaviour

The BACnet connector implements COV subscriptions **in parallel with polling** (not as a replacement). The design and its pipeline implications are:

- On startup, after the initial full poll, a `_cov_loop` task is spawned for every configured point. It calls `SubscribeCOV` with `lifetime=300 s` and renews the subscription before expiry.
- Each COV notification fires `js.publish()` immediately — there is no batching or rate-limiting at the connector level.
- If `SubscribeCOV` fails for a point five consecutive times, the loop exits and that point relies on polling only. This is the correct fallback for devices or object types that do not support COV.
- COV events enter JetStream on the same subject (`evt.bacnet.<connector_id>`) and are processed by the Normalizer identically to polled events. **The `TelemetryFrame` delivered to Building OS carries no flag indicating whether the event was COV- or poll-triggered.**

The periodic poll loop continues running alongside COV subscriptions, acting as a backstop for values missed during subscription gaps.

**Latency path for a COV notification reaching Building OS:**

```
BACnet device (covIncrement threshold crossed)
  → connector _cov_loop  [< 5 ms]
  → NATS JetStream publish  [< 1 ms]
  → Normalizer Fetch (maxWait=500 ms)  [0–500 ms; typically < 50 ms under load]
  → storeforward.Buffer.Write + WriteNotify  [< 2 ms]
  → Forwarder.drain → grpcSink.Send  [< 5 ms; no send-side batching]
  → Building OS GatewayIngress StreamTelemetry
```

Total gateway-side latency is dominated by the Normalizer `maxWait` (up to 500 ms in the worst case of an otherwise-idle stream).

### 3.6 Acquisition cadence — 1-minute freshness floor

Every point must be obtainable on at least a **1-minute cycle** (the default). Change-driven
paths (BACnet COV, OPC-UA MonitoredItem subscriptions) deliver faster immediate updates *on
top of* this floor; the periodic poll is the guarantee that still holds when values are static.

- **BACnet** — periodic poll every `BACNET_POLL_INTERVAL` (default **60 s**) plus per-point COV (§3.5).
- **OPC-UA** — initial poll + a change-driven subscription (1 s publishing / 250 ms sampling)
  **and** a periodic re-poll every `OPCUA_POLL_INTERVAL` (default **60 s**) as the freshness
  floor (#110). With static server values the subscription is silent, so the re-poll is what
  keeps telemetry flowing. For an actively-changing point both paths may emit within an
  interval (a subscription event plus the next re-poll); like BACnet COV (§3.5) the frame
  carries no poll-vs-subscription flag and the Normalizer treats them identically.
- **sim** — fixed ticker. Standalone `cmd/sim-connector`: `--interval` / `SIM_POLL_INTERVAL`
  (default **60 s**). In-process `--dev-sim`: `--dev-sim-interval` flag (default **60 s**;
  lower it for fast local feedback). A non-positive interval is clamped to the 60 s default.
- **MQTT** — push-based: it emits when a broker message arrives and has no poll. A
  freshness-floor re-publish of each point's last-known value once per interval is
  **planned, not yet implemented**.

### 3.7 MQTT telemetry payload formats

The MQTT connector accepts the payload formats below. Non-numeric or otherwise unparseable payloads are acknowledged to the broker and discarded (a `WARN` log is emitted). A JSON object with `status` but no `value` is treated as a heartbeat and silently ignored.

**Format 1 — plain numeric string**

The entire payload is a UTF-8 decimal or floating-point number (whitespace is trimmed).

```
22.5
```

```
42
```

**Format 2 — JSON object with a numeric field**

A JSON object containing one of the keys `"value"`, `"Value"`, or `"v"` (checked in that order). The field value may be a JSON number or a quoted numeric string.

```json
{"value": 22.5}
```

```json
{"Value": "22.5", "unit": "Cel"}
```

```json
{"v": 42}
```

The extracted number becomes the `value` field of the emitted Common Event. Quality is always `"Good"` for successfully parsed messages; the connector has no device-level quality signal from MQTT.

Numeric strings are accepted and converted to numbers. JSON booleans and general strings remain first-class boolean and string Common Event values and map to the Building OS `value_bool` and `value_str` cases. `null`, compound JSON, NaN, and infinity are rejected. When present, RFC 3339 `datetime` is used as the observation timestamp; valid `snapshot_at` and then connector receive time are fallbacks.

---

## 4. Control channel — Write command

### 4.1 WriteRequest

Sent by the gateway as the body of a NATS core `Request`. The connector receives it on `cmd.<protocol>.<connector_id>`.

```json
{
  "control_id": "ctrl-abc123",
  "local_id":   "analogOutput,0",
  "device_ref": "device-001",
  "value":      22.0,
  "priority":   8
}
```

| Field | Type | Description |
|-------|------|-------------|
| `control_id` | string | Globally unique command identifier. Used for idempotency (§8). |
| `local_id` | string | Native address of the point to write. Matches a `local_id` in the point list. |
| `device_ref` | string | Device reference from the point list. For BACnet it is the Device instance; a command that names another Device than the connector serves is refused with `not_writable`. |
| `value` | number | Value to write as present-value. May be omitted for `release: true`. |
| `release` | boolean | Optional; defaults to false. BACnet only: write Null at the requested priority. Unsupported connectors return `bad_request`. |
| `priority` | integer | Write priority. `0` means "use connector default". For BACnet: 1 (highest) – 16 (lowest). |

A release point is a control-only virtual point. The Building OS export supplies
`releaseOf` as the target canonical point ID; gateway snapshots and local JSON/CSV
use `release_of`. The gateway accepts only value `1`, validates both points as
writable, resolves the target from the same Point List snapshot, and sends
`release: true` with the **target's** native address. Missing targets, chained
release points, unsupported protocols, or invalid priorities return `bad_request`.
The public gRPC command continues to identify the release point; its `control_id`
is retained in the result and for connector deduplication.

```json
{"control_id":"release-1","local_id":"analogOutput,37","device_ref":"device-001","release":true,"priority":8}
```

Only the specified priority slot is cleared; `0` selects the connector's configured
default (normally 8). Other slots remain intact. `presentValue` returns to
`relinquishDefault` only when all slots are empty. This does not implement automatic
release on upstream disconnect or TTL expiry.

BACnet `BACNET_POINTS` entries can carry `release_of` (or export-style `releaseOf`)
to exclude virtual points from polling and COV. The physical target must remain in
the connector's configured points and be writable. Connector point lists are
currently injected at startup; a new physical target requires updating that
configuration independently of gateway Point List synchronization.

The target's protocol must be exactly `bacnet`; a target exported with another
protocol string (for example `bacnet-sim`) is rejected as `bad_request` even if
ordinary writes to it route to `cmd.<protocol>.*`. Confirm the RI export's
top-level `protocol` before relying on release in an environment.

The local CSV `release_of` column is a Nexus-only optional extension. The SBCO
Data Model Builder CSV schema has no such column, so release points cannot be
expressed through a Builder-generated CSV today; they arrive only through the RI
HTTP export (`releaseOf`). CSVs without the column parse as before.

### 4.2 WriteReply

The connector **must reply** to every `Request` with a WriteReply JSON body.

```json
{ "success": true,  "response": "ok" }
{ "success": false, "response": "not_writable" }
```

| Field | Type | Description |
|-------|------|-------------|
| `success` | boolean | `true` if the write reached the device without error. |
| `response` | string | Human-readable result token. See §4.3. |

### 4.3 Standard `response` tokens

| Token | Meaning |
|-------|---------|
| `"ok"` | Write succeeded. |
| `"not_writable"` | The point exists but is not writable. |
| `"bad_request"` | Cannot parse the WriteRequest, or the value cannot be represented in the target point's datatype (for example, BACnet binary points accept only 0 or 1). |
| `"timeout"` | Device did not respond within the write timeout. |
| `"device_error: <detail>"` | Device returned an error. Include the error message. |
| `"in_flight"` | A duplicate `control_id` is already being processed (in-flight). |

Custom tokens are allowed but the above set must be used where semantically appropriate.

### 4.4 Timeout

Reply **before** the request context deadline. The gateway's default request timeout is 5 seconds. If the device write takes longer, reply `"timeout"` rather than missing the deadline entirely — a missed NATS reply leaves the gateway blocking until it times out on its side.

---

## 5. Container contract

### 5.1 Required environment variables

| Variable | Required | Description |
|----------|----------|-------------|
| `CONNECTOR_ID` | **Yes** | Unique connector identifier. Must match the `CONNECTOR_MAP` value for this protocol. Used as the subject suffix for both `evt.*` and `cmd.*`. |
| `NATS_URL` | **Yes** | NATS server URL. Default: `nats://localhost:4222`. Injected by the gateway at container start. |

### 5.2 Protocol-specific environment variables

The gateway passes these through from the connector registration. Protocol-specific connectors define their own variable names.

**BACnet connector:**

| Variable | Default | Description |
|----------|---------|-------------|
| `BACNET_ADDRESS` | — | BACnet device IP address or CIDR (`host/24`). |
| `BACNET_DEVICE_ID` | — | BACnet device instance number. Must match the Point List: it is published as `device_ref` in every event. |
| `BACNET_DEVICES` | _(empty)_ | Serves several Devices from one connector: a JSON object from Device instance to address, e.g. `{"1001":"192.0.2.10","1002":"192.0.2.11:47809","1003":"7:0x0a"}`. Host names are not accepted. A Device behind a BACnet router is written `network:station` (see below). Replaces `BACNET_ADDRESS` and `BACNET_DEVICE_ID`. Every point then needs a `device_ref` that is one of these instances. Each Device is polled in its own loop, and `/health` is ok while at least one answers; the log names a Device that stops answering. |
| `BACNET_POINTS` | `[]` | JSON array of point configs (see §6.1). Linux limits one environment variable to 128 KiB, about 1,900 points. |
| `BACNET_POINTS_FILE` | _(empty)_ | Path to a JSON file containing the same array as `BACNET_POINTS`; recommended for large point lists. Setting both is an error. |
| `BACNET_POLL_INTERVAL` | `60` | Seconds between full polls (1-min freshness floor; §3.6). |
| `BACNET_RPM_CHUNK_SIZE` | `20` | Max points per ReadPropertyMultiple; each point reads `present-value` and `status-flags`. If a device refuses the combined request, the connector reads the two separately and tries again later. Polling in chunks keeps each response within the device's APDU; devices without segmentation otherwise reject large reads with `segmentation-not-supported`. Lower it for devices with a small max APDU. |
| `BACNET_READ_TIMEOUT` | `5` | Per-read deadline in seconds. A slow/unresponsive device otherwise hangs the poll loop indefinitely; on timeout the chunk yields no values and polling continues. |
| `BACNET_COV_ENABLED` | `true` | Open a per-point COV subscription in addition to polling. Set `false` (poll-only) for large point counts, where thousands of COV sessions can overwhelm a device. |
| `BACNET_LOCAL_ADDRESS` | `0.0.0.0` | Local BACnet interface, optionally with mask and port, e.g. `192.0.2.5/24:47808`. |
| `BACNET_DEFAULT_WRITE_PRIORITY` | `8` | BACnet priority 1–16 used when `priority` is 0. |
| `BACNET_WRITE_TIMEOUT` | `10` | Device write timeout in seconds. |

**BACnet Device behind a router.** The connector finds the router by broadcast, so it needs a local address with a network mask, on the router's subnet and UDP port:

```bash
BACNET_LOCAL_ADDRESS=192.0.2.5/24:47808
# 7:10     MS/TP station 10 on BACnet network 7
# 8:0x0a   station with MAC address 0a on network 8
BACNET_DEVICES='{"1003":"7:10","1004":"8:0x0a"}'
```

If no router answers for a network, reads fail and the log shows `unknown-route`. The connector's container must be able to send and receive broadcasts on that subnet, which a Docker bridge network does not allow; use host networking or a macvlan network. Polling, COV, writes and a router restart are tested against a simulated router, not yet against a real one (E2E-05 on #209).

**OPC-UA connector:**

| Variable | Default | Description |
|----------|---------|-------------|
| `OPCUA_ENDPOINT` | — | OPC-UA endpoint URL, e.g. `opc.tcp://host:4840`. |
| `OPCUA_POINTS` | `[]` | JSON array of point configs (see §6.2). |
| `OPCUA_POLL_INTERVAL` | `60` | Seconds between periodic re-polls, run alongside the change-driven subscription as the freshness floor (§3.6, #110). |
| `OPCUA_DEVICE_REF` | `opcua-server` | Device reference echoed in emitted events. |
| `OPCUA_WRITE_TIMEOUT` | `10` | Device write timeout in seconds. |
| `OPCUA_SECURITY_POLICY` | `None` | Secure-channel policy: `None`, `Basic128Rsa15`, `Basic256`, `Basic256Sha256` (case-insensitive). The connector picks the server endpoint offering exactly this policy and mode, and fails at start-up if there is none. |
| `OPCUA_SECURITY_MODE` | `SignAndEncrypt` with a policy, else `None` | `None`, `Sign` or `SignAndEncrypt`. Setting a mode without a policy, or `None` with a policy, is a configuration error. |
| `OPCUA_IDENTITY` | `username` if `OPCUA_USERNAME` is set, else `anonymous` | User identity token: `anonymous`, `username` or `x509`. |
| `OPCUA_USERNAME` / `OPCUA_PASSWORD` | _(empty)_ | Credentials for the `username` identity; both or neither. |
| `OPCUA_CLIENT_CERT_FILE` / `OPCUA_CLIENT_KEY_FILE` | _(empty)_ | Client application certificate (PEM or DER) and RSA private key (PEM, PKCS#8 or PKCS#1). Required for any policy other than `None` and for the `x509` identity, which presents the same certificate. The certificate's URI SAN is sent as the application URI. |
| `OPCUA_TRUSTED_SERVER_CERT_FILE` | _(empty)_ | PEM file of the server certificate, or of the CA that issued it. With a policy other than `None`, the server's certificate must match it exactly or chain to it, or the connector refuses to connect. When empty, the server certificate is not verified and a warning is logged — the same as the former Java connector, which accepted any server certificate. |

**MQTT connector:**

| Variable | Default | Description |
|----------|---------|-------------|
| `MQTT_BROKER_URL` | `mqtt://localhost:1883` | MQTT broker URL. Supported schemes: `mqtt://` (plain TCP), `mqtts://` (TLS). |
| `MQTT_CLIENT_ID` | value of `CONNECTOR_ID` | MQTT client identifier presented to the broker. Must be unique per broker. |
| `MQTT_USERNAME` | _(empty)_ | Broker authentication username. Omit if broker allows anonymous connections. |
| `MQTT_PASSWORD` | _(empty)_ | Broker authentication password. |
| `MQTT_KEEPALIVE` | `30` | MQTT KeepAlive interval in seconds. |
| `MQTT_SESSION_EXPIRY` | `0` | MQTT 5.0 session expiry interval in seconds. `0` = session ends on disconnect (clean session behaviour). |
| `MQTT_RECEIVE_MAXIMUM` | `1024` | MQTT 5.0 Receive Maximum advertised in CONNECT: how many QoS>0 messages the broker may have in flight to the connector before it must wait for a `PUBACK`. Left to the broker default (Mosquitto: 20) a burst overflows the broker's send queue and is dropped before the connector sees it. Must be between 1 and 65535. |
| `MQTT_MAX_PAYLOAD_BYTES` | `1024` | Maximum MQTT application payload size in bytes. Larger payloads are acknowledged and discarded before JSON decoding. Must be greater than zero. |
| `MQTT_POINTS` | `[]` | JSON array of point configs (see §6.3). |
| `MQTT_POINTS_FILE` | _(empty)_ | Read-only JSON file containing the same array as `MQTT_POINTS`. When set, it takes precedence; recommended for large point lists. |
| `MQTT_SUBSCRIPTIONS` | `[]` | JSON array of `{filter,qos}` MQTT topic filters. Supports `+` and `#`. When empty, each `MQTT_POINTS[].topic` is subscribed at QoS 1 for backward compatibility. A topic already covered by one of these filters is never separately Subscribed for a Point-List-synced point (§2.4). |
| `MQTT_IGNORE_TOPICS` | `[]` | JSON array of exact topics to acknowledge and ignore, e.g. `["tas/heartbeat"]`. |
| `MQTT_WILDCARD_MIN_INTERVAL` | `10s` | Minimum spacing between accepted messages on one concrete topic that matched only a wildcard point (§6.3), as a Go duration. Extra messages are acknowledged and dropped, so a `#` point cannot let an unconfigured 1 s publisher load the pipeline. Exactly configured topics are never limited. `0` disables the limit. Dropped messages are counted in `mqtt_wildcard_throttled_total`. |
| `MQTT_CA_FILE` | _(system roots)_ | Optional PEM CA bundle path for server verification. |
| `MQTT_CERT_FILE` | _(empty)_ | PEM client certificate path for mutual TLS. Must be set with `MQTT_KEY_FILE`. |
| `MQTT_KEY_FILE` | _(empty)_ | PEM private-key path for mutual TLS. Must be set with `MQTT_CERT_FILE`. |

### 5.3 CONNECTOR_MAP

The gateway `CONNECTOR_MAP` env var maps `protocol → connector_id`:

```
CONNECTOR_MAP=bacnet:bacnet-01,opcua:opcua-01
```

Each connector's `CONNECTOR_ID` must match the value for its protocol entry in this map. The gateway uses CONNECTOR_MAP to route provisioning updates and control commands to the right connector.

### 5.4 Network

Connectors run on the same Docker network as the gateway and NATS. The gateway injects `NATS_URL` pointing to the NATS container. Connectors must not assume a fixed NATS hostname; always read from `NATS_URL`.

Field device connectivity (BACnet UDP broadcast, OPC-UA TCP, MQTT TCP) requires appropriate Docker network access. For BACnet UDP broadcast, `host` network mode or a MACVLAN network is typically required.

### 5.5 Health check

Docker health check: the gateway inspects the container state. Connectors may expose a minimal HTTP `/health` endpoint that returns `{"status":"ok"}`, though it is not strictly required — container `running` state is the primary liveness signal.

If implemented, the health response must include the literal string `"status":"ok"` for the gateway's health monitor grep to detect it.

A connector may serve `GET /metrics` on the same port in Prometheus text exposition format (the format the gateway's Admin API `/metrics` uses). The MQTT connector exposes `mqtt_received_total` / `mqtt_published_total` / `mqtt_publish_error_total`, counted so that a message received from the broker but not forwarded to JetStream is visible as a gap between the first two.

### 5.6 Graceful shutdown

Handle `SIGTERM`: close device connections, flush pending publishes, and exit within 10 seconds. The gateway sends `SIGTERM` before `SIGKILL`.

### 5.7 Dockerfile requirements

```dockerfile
FROM <base image>
# ...
ENTRYPOINT ["<connector-binary>"]
# No CMD required; config comes from environment variables.
```

- Do not embed credentials or device addresses in the image.
- All config must come from environment variables.
- Log to stdout/stderr (JSON or plain text). The gateway captures container logs via Docker API.

---

## 6. Point list format

The point list tells a connector which data points to poll and how to address them. It is injected via environment variables at container startup.

### 6.1 BACnet point config (per element of `BACNET_POINTS` / `BACNET_POINTS_FILE`)

```json
{
  "local_id":   "analogInput,0",
  "device_ref": "device-001",
  "unit":       "degC",
  "writable":   false
}
```

| Field | Type | Description |
|-------|------|-------------|
| `local_id` | string | BACnet object identifier: `"<objectType>,<instance>"`. |
| `device_ref` | string | Opaque device reference. Echo this in all events and write replies. |
| `unit` | string | Engineering unit. Echo this in events. |
| `writable` | boolean | Whether the gateway may send write commands for this point. |

### 6.2 OPC-UA point config (per element of `OPCUA_POINTS`)

```json
{
  "local_id":       "ns=2;s=Temperature",
  "device_ref":     "opcua-device-01",
  "unit":           "degC",
  "writable":       false,
  "method_node_id": ""
}
```

`local_id` is the OPC-UA NodeId string as returned by the Browse service; it
must parse as a NodeId and be unique in the list. `device_ref` defaults to
`OPCUA_DEVICE_REF`. For a writable point, `method_node_id` (optional) names a
Method to call on the `local_id` object with the value as a single `Double`
argument instead of writing the Value attribute.

A write sends the value as the variable's own DataType (Boolean, the integer
types, Float or Double) — read from its `DataType` attribute, or from the
current value when that is not a built-in type. A value the type cannot hold
(e.g. `2` for a Boolean, `1.5` for an Int32, out of range) is answered with
`bad_request` and nothing is written. (The former Java connector always wrote
a `Double`, which servers reject with `Bad_TypeMismatch` on non-Double variables.)

### 6.3 MQTT point config (per element of `MQTT_POINTS`)

```json
{
  "topic":            "sensors/floor3/temp",
  "device_ref":       "mqtt://floor3",
  "unit":             "Cel",
  "writable":         false,
  "command_topic":    "",
  "payload_template": "",
  "qos":              0,
  "command_qos":      0
}
```

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `topic` | string | **Yes** | MQTT topic to subscribe to. For an exact topic this is the `local_id` of emitted events. It may also be a wildcard filter (`+`, `#`): it then applies to every concrete topic that no exact point claims, those events carry the concrete topic as `local_id`, and they are rate-limited (§3.2, `MQTT_WILDCARD_MIN_INTERVAL`). Wildcard points are not command targets — writes need an exact point. An exact point that a wildcard point (or a `MQTT_SUBSCRIPTIONS` filter) already reaches gets no Subscribe of its own, so a broker that delivers once per overlapping subscription cannot double-count it; as with static filters, such a point loses per-topic MQTT5 `No Local`, so do not mark a `writable` point that falls under a wildcard (docs/adr/0008). |
| `device_ref` | string | **Yes** | Opaque device reference echoed in all events. |
| `unit` | string | **Yes** | Engineering unit echoed in events. May be empty (`""`). |
| `writable` | boolean | No | `true` if the gateway may send write commands for this point. Default `false`. |
| `command_topic` | string | Conditional | MQTT topic the connector publishes writes to. Required when `writable` is `true`; may differ from `topic`. When it equals `topic`, the connector Subscribes with MQTT5 `No Local` so its own writes are never echoed back to it as telemetry (#119, docs/adr/0008). |
| `payload_template` | string | No | `fmt.Sprintf` template for the outbound write payload. The single argument is the `value` (float64); use `%g` for a compact decimal. Examples: `"%g"` → `"22.5"`, `{"setpoint":%g}` → `{"setpoint":22.5}`. When empty, the connector writes a plain float string. An invalid verb falls back silently to a plain float string. |
| `qos` | integer | No | Subscribe QoS for `topic` (0 or 1). `0`/omitted falls back to `1` (#119). |
| `command_qos` | integer | No | Publish QoS used for writes to `command_topic` (0 or 1). `0`/omitted falls back to `1`. Independent of `qos` (#119). |

Point-List-synced subscriptions (§2.4) use this same shape, derived from the Building OS Point List: `topic` = the point's `local_id`; for a `writable` point, `command_topic` is the same string as `topic` (Building OS's Point model carries no separate write-topic field for MQTT — confirmed convention, docs/adr/0008); `qos`/`command_qos` come from the gateway's per-connector `MQTT_SYNC_DEFAULT_QOS_JSON`/`MQTT_SYNC_DEFAULT_COMMAND_QOS_JSON` (default `1`), not from the Point List itself.

### 6.4 Connector responsibilities

- Only poll points whose `local_id` is in the point list.
- Set `writable: false` points as read-only; reply `"not_writable"` to any write command for them.
- Echo `device_ref` and `unit` unchanged in every Common Event (except BACnet, whose `device_ref` is the Device instance that was read).
- **Do not** resolve `point_id` — that is the gateway's responsibility, not the connector's.

---

## 7. Connector Catalog manifest

To be installable via the gateway Admin API (`POST /connectors/{name}/install`), a connector image must be listed in the Connector Catalog. The catalog is a JSON array of manifests.

### 7.1 Manifest schema

```json
{
  "name":                "bacnet-connector",
  "version":             "1.2.3",
  "image":               "ghcr.io/myorg/bacnet-connector",
  "digest":              "sha256:abc123...64hexchars",
  "min_gateway_version": "0.2.0",
  "permissions": {
    "network": ["bacnet-udp"],
    "mounts":  []
  },
  "signature_required": true
}
```

| Field | Type | Description |
|-------|------|-------------|
| `name` | string | Unique name in the catalog. Used as the URL path component. |
| `version` | string | Semantic version of the connector. |
| `image` | string | OCI image reference without tag or digest (registry + path only). |
| `digest` | string | `sha256:<64 hex chars>` pinned digest. Required; tag-only references are rejected. |
| `min_gateway_version` | string | Minimum nexus-gateway version required. Omit or `""` for no restriction. |
| `permissions.network` | string[] | Network capabilities declared (informational for v0.x; not enforced). |
| `permissions.mounts` | string[] | Host paths to bind-mount read-only into the container. |
| `signature_required` | boolean | If `true`, the gateway verifies a cosign signature before install (ADR-0006). A gateway with cosign settings verifies every image, even if this is `false`. |

### 7.2 Registry allowlist

By default, only images from `ghcr.io` are allowed. The gateway operator sets `CATALOG_ALLOWLIST` (comma-separated) to expand the allowlist. An entry is a registry host, optionally with a path or a full image name, and matches whole names: `ghcr.io/org` allows `ghcr.io/org/img`, not `ghcr.io/org-other/img`.

### 7.3 Keyless vs. keyed signature verification

A gateway with cosign settings verifies every image it installs or updates from the catalog, and never uses a locally built one. The dev-only ad-hoc upgrade (`--allow-adhoc-upgrade`) is not verified. The settings are:

- **Keyed**: set `COSIGN_KEY_FILE` on the gateway. The image signature must match the public key. The keyless settings below have no effect with a key; `COSIGN_GITHUB_REPOSITORY` together with a key is refused at startup.
- **Keyless (Sigstore)**: set `COSIGN_IDENTITY` and `COSIGN_OIDC_ISSUER`. The certificate chain is verified against the Sigstore transparency log. For images published by this repository's workflow, the issuer is `https://token.actions.githubusercontent.com` and the identity is expected to be the reusable workflow, `https://github.com/gutp-bim/nexus-gateway/.github/workflows/connector-publish.yml@refs/heads/master`. That identity names the workflow, not the repository that called it, and anyone can call a reusable workflow in a public repository. So also set `COSIGN_GITHUB_REPOSITORY` to the calling repository, `gutp-bim/nexus-gateway`; if it is unset, the caller is not checked. All images must then come from that one repository, and every branch of it is trusted: the check does not cover the branch that made the call. As a second layer, restrict `CATALOG_ALLOWLIST` to `ghcr.io/gutp-bim/nexus-gateway`.
- **Neither set**: connectors with `signature_required: true` are refused; others run unverified (development only).

The gateway calls the `cosign` CLI, which `Dockerfile.gateway` includes. A gateway run outside that image needs `cosign` on its `PATH`. Keyless verification also needs network access to Sigstore.

### 7.4 Catalog Server HTTP API

The gateway polls a catalog server for manifests. Any HTTP server that implements the following two endpoints is a conforming catalog server.

| Method | Path | Response | Description |
|--------|------|----------|-------------|
| `GET` | `/connectors` | `[]Manifest` | List all available manifests. |
| `GET` | `/connectors/{name}` | `Manifest` | Fetch a single manifest by `name`. Returns `404` if not found. |

Both responses are `application/json`. The gateway's auto-updater (`Updater`) calls `GET /connectors/{name}` once per installed connector per poll cycle; `GET /connectors` is called only by `GET /catalog` on the Admin API.

**Gateway configuration:**

| Flag | Env var | Default | Description |
|------|---------|---------|-------------|
| `--catalog-url` | `CATALOG_URL` | _(unset)_ | Remote catalog server base URL. When set, overrides `--catalog-file`. |
| `--catalog-file` | `CATALOG_FILE` | _(unset)_ | Path to a local JSON `[]Manifest` file. For dev / docker-compose environments without a catalog server. |
| `--catalog-allowlist` | `CATALOG_ALLOWLIST` | `ghcr.io` | Comma-separated list of OCI registries, optionally with a path (§7.2), the gateway will pull from. Images outside this list are rejected before pull. |
| `--catalog-poll-interval` | — | `10m` | How often the auto-updater polls the catalog for new connector versions. |
| `--cosign-key` | `COSIGN_KEY_FILE` | _(unset)_ | Path to cosign public key. Empty = keyless verification. |
| `--cosign-identity` | `COSIGN_IDENTITY` | _(unset)_ | Expected certificate identity for keyless cosign. |
| `--cosign-oidc-issuer` | `COSIGN_OIDC_ISSUER` | _(unset)_ | Expected OIDC issuer for keyless cosign. |
| `--cosign-github-repository` | `COSIGN_GITHUB_REPOSITORY` | _(unset)_ | Expected GitHub repository (`owner/name`) whose workflow run signed the image, for keyless cosign. Unset = not checked (§7.3). |

### 7.5 Gateway-side install and update operations

#### Install

Triggered by `POST /connectors/{name}/install` on the Admin API (requires `gateway-operator` role). The gateway executes the following sequence atomically per connector:

1. Fetch manifest from the catalog by `{name}`.
2. Validate: digest format, registry allowlist, `min_gateway_version`.
3. Pull the digest-pinned image reference (`image@sha256:…`). Registry is never contacted if validation fails.
4. If cosign is configured or `signature_required: true`: verify the cosign signature. Container is never created if verification fails. Otherwise, an image of the same name that exists locally is used instead of the pull in step 3 (development only).
5. Register the connector spec and start the container with the declared `permissions` only.

An unsigned image, a digest mismatch, or a registry outside the allowlist causes the install to fail — **the container is never started**.

#### Catalog-driven update (auto-update)

The gateway runs a background `Updater` that polls the catalog at `--catalog-poll-interval` (default **10 min**) and applies updates to all **running** connectors:

1. `GET /connectors/{id}` → compare digest; **skip if unchanged**. If the running image was installed unverified and now needs a signature, it is verified first; a failure is logged at each poll, and the connector keeps running.
2. Pull new digest-pinned image.
3. Cosign verify (as for install).
4. Stop old container.
5. Start new container with updated permissions.
6. **Health soak** (default **30 s**): poll `ContainerInspect` every 50 ms. If the container exits before the soak window elapses → automatic rollback (step 7).
7. **Rollback**: start the previous image (already local — no pull needed). The failed update is logged as an error; the previous version keeps running.

Manual catalog-driven update: `POST /connectors/{id}/update` (Admin API).

#### Rollback

`POST /connectors/{id}/rollback` (Admin API) restores the connector to its previous pinned digest without a pull. The gateway retains exactly one previous image (`PrevImage`), so a maximum of one step back is supported. A second rollback call swaps current ↔ prev again. It is refused if the current image was verified and the previous one was not. The automatic rollback after a failed update is not restricted.

#### Dev-only ad-hoc upgrade

`POST /connectors/{id}/upgrade?image=<ref>` swaps the image without using the catalog. Disabled by default; enable with `--allow-adhoc-upgrade` / `ALLOW_ADHOC_UPGRADE=true`. Not for production use (ADR-0006).

### 7.6 Admin API catalog endpoints (summary)

| Method | Path | Auth role | Requires | Description |
|--------|------|-----------|----------|-------------|
| `GET` | `/catalog` | viewer | `CATALOG_URL` or `CATALOG_FILE` | List all manifests from the configured catalog. |
| `POST` | `/connectors/{name}/install` | operator | same | Fetch manifest by name, verify, and install. |
| `POST` | `/connectors/{id}/update` | operator | same | Catalog-driven update for one connector (same flow as auto-update). |
| `POST` | `/connectors/{id}/rollback` | operator | — | Restore previous pinned image without a catalog call. |

---

## 8. Idempotency requirements

The gateway may re-deliver a write command if it receives no reply (network partition, connector restart). Connectors **must** deduplicate by `control_id`.

### 8.1 Required dedup behaviour

```
On receiving WriteRequest with control_id C:
  if C is cached → return cached WriteReply immediately
  if C is in-flight → return {"success": false, "response": "in_flight"}
  otherwise:
    mark C as in-flight
    execute the device write
    cache the WriteReply
    return the WriteReply
```

### 8.2 Cache bounds

Keep at least the last **1000** `control_id` → WriteReply entries. Evict the oldest on overflow (LRU or insertion order). The gateway's own dispatcher also deduplicates on its side; connector-side dedup prevents double-writes during connector restart.

---

## 9. Behaviour rules summary

| Rule | Must / Should / May |
|------|---------------------|
| Publish on `evt.<protocol>.<connector_id>` only | **Must** |
| Use JetStream acknowledged publish | **Must** |
| Reply to every `cmd.*` Request within timeout | **Must** |
| Deduplicate write commands by `control_id` | **Must** |
| Never resolve `point_id` | **Must** |
| Echo `device_ref`, `unit` unchanged in events | **Must** |
| Read all config from environment variables | **Must** |
| Log to stdout/stderr | **Must** |
| Handle SIGTERM within 10 s | **Must** |
| Publish `"Bad"` quality on device comm failure | **Should** |
| Expose `GET /health` → `{"status":"ok"}` | **Should** |
| Avoid unbounded in-memory event buffering | **Should** |
| Implement BACnet COV subscriptions (in addition to poll) | **May** |

---

## Appendix: JSON Schema (informative)

### Common Event

```json
{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "required": ["protocol","connector_id","local_id","device_ref","value","unit","quality","timestamp"],
  "properties": {
    "protocol":     { "type": "string" },
    "connector_id": { "type": "string" },
    "local_id":     { "type": "string" },
    "device_ref":   { "type": "string" },
    "value":        { "type": "number" },
    "unit":         { "type": "string" },
    "quality":      { "type": "string", "enum": ["Good","Bad","Uncertain"] },
    "timestamp":    { "type": "string", "format": "date-time" }
  }
}
```

### WriteRequest

```json
{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "required": ["control_id","local_id","device_ref","priority"],
  "if": { "properties": { "release": { "const": true } }, "required": ["release"] },
  "else": { "required": ["value"] },
  "properties": {
    "control_id": { "type": "string" },
    "local_id":   { "type": "string" },
    "device_ref": { "type": "string" },
    "value":      { "type": "number" },
    "release":    { "type": "boolean", "default": false },
    "priority":   { "type": "integer", "minimum": 0 }
  }
}
```

### WriteReply

```json
{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "required": ["success","response"],
  "properties": {
    "success":  { "type": "boolean" },
    "response": { "type": "string" }
  }
}
```

### Release verification (#208 / RI #600)

The normal Go CI job runs BACnet unit tests and `TestControl_BACnetRelease` with
Python installed. To reproduce locally from the repository root:

```sh
python3 -m venv /tmp/nexus-release-tests
/tmp/nexus-release-tests/bin/pip install -e ./connector/bacnet pytest pytest-asyncio
/tmp/nexus-release-tests/bin/python -m pytest connector/bacnet/tests -q
E2E_BACNET_PYTHON=/tmp/nexus-release-tests/bin/python \
  go test -race ./integration -run TestControl_BACnetRelease -v -timeout 60s
```

This test uses production HTTP provisioning parsing, the gRPC egress agent, NATS,
the Python write handler/client, and BACpypes' real commandable priority array.
The Building OS HTTP/gRPC servers and BACnet Application transport boundary are
test doubles; this is a contract integration test, not proof of RI authorization,
audit, WaitForResult, or BACnet UDP interoperability.

`TestE2E_BosReleaseDispatch` is the opt-in real-RI counterpart. It requires RI #600
implemented and running, with a dedicated gateway bound to `bacnet-sim`, not
already connected to another gateway agent. Seed a writable target point at
`analogOutput,37`, plus a writable release point whose `releaseOf` is the target
point ID and whose ControlSchema accepts only numeric `1`. The local BACpypes
object starts at `relinquishDefault=18`; physical device transport remains local
in this test too. Required environment variables:

- `E2E_BOS_RELEASE=1`
- `E2E_BOS_API_URL` — RI API base, e.g. `http://localhost:5000`
- `E2E_BOS_EGRESS_ADDR` — local RI GatewayBridge h2c endpoint, e.g. `localhost:5052`
- `E2E_GATEWAY_ID`, `E2E_WRITABLE_POINT_ID`, `E2E_RELEASE_POINT_ID`
- `E2E_BOS_TOKEN` — admin JWT for provisioning and control/audit on the test points
- `E2E_BOS_ACTOR_SUB` — expected audit actor for that token
- `E2E_BACNET_PYTHON` — Python executable with the connector installed

Run `go test ./integration -run TestE2E_BosReleaseDispatch -v -timeout 60s`.
It checks the actual export, REST write/release, returned result persisted in
control-audit with actor identity, schema rejection of zero, and unauthenticated
rejection without additional device writes. The RI REST request currently accepts
only `value`, so explicit priority coverage is in the contract integration test.

Joint release verification still needs a BACnet UDP device/simulator run and a
`PointControlService.WaitForResult` subscriber alongside REST, plus Point List
relation updates, unauthorized authenticated actors, and outage/no-stale-replay
checks. Do not count the opt-in RI test as passed when it was skipped because RI
#600 or its isolated fixture is unavailable.
