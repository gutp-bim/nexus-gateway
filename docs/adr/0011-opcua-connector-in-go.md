# OPC-UA Connector moves from Java (Eclipse Milo) to Go (gopcua)

**Status:** proposed — 2026-12-19

`connector/opcua` is the only part of nexus-gateway not written in Go. The gateway, the MQTT and sim connectors and the shared connector SDK (`connector/sdk`: dedup, health, metrics, wire format) are Go; the BACnet connector is Python because of bacpypes3. The OPC-UA connector is about 1,300 lines of Java in 14 files (plus about 960 lines of tests). It is built with Gradle on JDK 21 and runs on a JRE image. It re-implements in Java what the Go connectors take from `connector/sdk`: the Common Event shape, write command and reply handling, and the health endpoint.

That split has already cost correctness:

- `.github/workflows/ci.yml` builds and tests Go and Python but not Java. `ConnectorTest.java` stopped compiling when #114 removed `Connector.shouldWarnNonNumeric`, and nothing noticed. Three tests still reference it (#229).
- The connector pins Eclipse Milo 0.6.16 (`org.eclipse.milo:sdk-client`), the last release of that artifact line (2025-04). Milo continues as `org.eclipse.milo:milo-sdk-client` 1.x (1.2.0 as of 2026-12) with a changed API. Staying on Java therefore still means a client rewrite against the new Milo API.
- Every change to the connector contract (`docs/connector-spec.md`) has to be made twice, in Go and in Java, and only the Go side is held to it by CI.

## Decision

**Rewrite the OPC-UA connector in Go on `github.com/gopcua/opcua`, reusing `connector/sdk`, and keep its external contract unchanged.**

- Same container contract: the environment variables stay as they are (`CONNECTOR_ID`, `NATS_URL`, `HEALTH_PORT`, `OPCUA_ENDPOINT`, `OPCUA_POINTS`, `OPCUA_DEVICE_REF`, `OPCUA_POLL_INTERVAL`, `OPCUA_WRITE_TIMEOUT`, `OPCUA_SECURITY_POLICY`, `OPCUA_SECURITY_MODE`, `OPCUA_CLIENT_CERT_FILE`, `OPCUA_CLIENT_KEY_FILE`, `OPCUA_IDENTITY`, `OPCUA_USERNAME`, `OPCUA_PASSWORD`). The subjects (`evt.opcua.<id>`, `cmd.opcua.<id>`), the Common Event fields and the write reply tokens stay the same. An existing deployment swaps the image and nothing else.
- Same behaviour: an initial read of all points, a subscription (1 s publishing interval) for changes, and a periodic re-poll as a freshness floor. Writes return the standard reply tokens. Health degrades while the session is inactive.
- The Java connector stays in the tree until the Go connector passes the acceptance gate below. It is then removed together with its Gradle build, and #229 closes with it. No Java CI job is added in the meantime.

gopcua v0.9.5 covers what the connector uses today. Checked against its source:

| Used by the Java connector | gopcua |
|---|---|
| Security policies None, Basic128Rsa15, Basic256, Basic256Sha256 | `ua.SecurityPolicyURI*` for all four, plus Aes128/Aes256 |
| Security modes None, Sign, SignAndEncrypt; endpoint chosen by policy and mode | `opcua.SecurityPolicy`, `opcua.SecurityMode`, `opcua.SecurityFromEndpoint` |
| Application certificate and key from PEM files | `opcua.CertificateFile`, `opcua.PrivateKeyFile` (or `Certificate`, `PrivateKey`) |
| Anonymous, username and X.509 user identity | `opcua.AuthAnonymous`, `opcua.AuthUsername`, `opcua.AuthCertificate` |
| Read with source timestamps | `Client.Read` |
| Subscription with monitored items | `Client.Subscribe`, `Subscription.Monitor` |
| Write | `Client.Write` |
| Session-state tracking for health | connection state callback and channel (`ConnState`), `AutoReconnect` |

## Acceptance gate

The Go connector replaces the Java one only when:

1. The OPC-UA E2E (`e2e-opcua` in `ci.yml`) runs green against the simulator. It has failed on every manual run since 2026-08 (#230), so it has to be fixed first. It is the test that shows both implementations behave the same.
2. The E2E passes with the Java image and then with the Go image, unchanged.
3. A secured-channel check passes: Basic256Sha256 with SignAndEncrypt, with username identity and with X.509 identity, against a server that requires them.
4. The unit tests that matter in `ConnectorTest`, `WriteHandlerTest` and `SecurityConfigTest` are ported. The stale non-numeric tests from #229 are dropped, not ported.

## Consequences

- One toolchain fewer. CI, the Dockerfiles and Dependabot lose Gradle and the JDK, and the connector image shrinks from a JRE base to a static Go binary.
- `connector/sdk` changes reach the OPC-UA connector automatically and are tested in the same `go test` run.
- **Risk: library maturity.** Milo is the Eclipse reference-grade OPC-UA stack; gopcua is pre-1.0. Gate item 3 and the E2E are the mitigation. If a needed server or security combination fails on gopcua, the fallback is to migrate to Milo 1.x in Java instead, with a Java CI job added. That is the same cost as staying on Java.
- **To decide during implementation:** server certificate validation. The Java connector configures no certificate validator and relies on Milo's default. The Go connector should state its policy explicitly (for example, a trust list via an env var, with an opt-in to accept any certificate for development) rather than inherit a library default. This is an addition to the env contract, documented in `docs/connector-spec.md`.
