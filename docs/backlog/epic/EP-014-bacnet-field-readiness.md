# EP-014: BACnet Field Readiness & Open-Issue Backlog

**Status:** In progress (issue triage 2026-12-29, against master `34cdda8`)
**Priority:** P1

## Goal

Make the BACnet path safe to point at a real building network: values the device itself
distrusts must not arrive as `Good`, an unreachable device must not look healthy, and a point
must never resolve to the wrong device. The remaining open issues (CI, release, Admin UI) are
sequenced here too, so there is one ordered list.

## Issue Triage

| Issue | Finding | Disposition |
|---|---|---|
| #251 bacpypes3 unpinned, reads fail on 0.2.2 | The crash is **already fixed** on master by #235 (`51b48dd`); the report was measured on `76839b0`, which predates it. The connector suite, including a real-UDP round trip, passes on 0.2.2 (225 passed). Version bound and exception logging are still open. | Narrow to FEAT-060 / FEAT-061 |
| #250 FAULT sent as `Good` | Valid. Poll, clocked poll and COV all ignore `status-flags`. | FEAT-062 |
| #245 `BACNET_POINTS` hits the env size limit | Valid. | FEAT-064 |
| #246 `SF_CAP` outage time is unclear | Valid. | FEAT-065 |
| #231 sim-connector publish always fails on Trivy | **Cause found**, see FEAT-063. Not a CRITICAL finding. | FEAT-063 |
| #209 one Device per connector / Point List | Valid. Split: detection first, support later. | FEAT-066, then FEAT-068 to FEAT-070 |
| #96 TypeScript 7 watch | **No longer blocked.** With TypeScript 7.1.2, `next build` passes on both the locked Next 16.3.8 and 16.5.3. On 16.5.3, `tsc --noEmit` and all 112 tests also pass, and the build still rejects a deliberate type error. | FEAT-067 |
| #118 SBCO hierarchy and Building OS UI visibility | Proven at 30 points. Left: a Building-scoped operator check and a 1,865-point rerun, which its last comments tie to fixes in other repositories. Their current state was not checked. | Blocked, see below |

Found during triage, with no issue yet:

- **Unreachable device reports healthy.** On timeout or device error, `Bacpypes3Client` returns rows
  of `None` instead of raising, and `Connector._poll_all` sets `any_success = True` before looking at
  them. Reproduced with no device present: `healthy()` is `True`. The clocked path is not affected.
  (FEAT-061)
- **Two flaky Go tests.** `TestMQTT_PublishFailureRetriesAndIngestionResumes` failed the 2026-12-27
  nightly; `TestClockHTTPBodyTimeout` failed on Dependabot PR #249, which only touches `admin-ui`.
  (FEAT-060)

## Child Features

Sizes are relative (S / M / L).

### Wave 1: stop wrong data and restore a trustworthy CI

- [x] **FEAT-060: Reproducible builds and stable CI** (S, #251)
  - Bound `bacpypes3` to the tested range (`>=0.2.2,<0.3`), so a minor bump arrives as a Dependabot
    PR that runs the UDP round-trip test. Lock transitive dependencies only if this proves too weak.
  - MQTT test: poll for `mqtt_published_total` instead of reading it once. Likely cause: the event is
    consumable before the counter is incremented.
  - Clock HTTP test: its 30 ms timeout likely also covers the TLS handshake, so an attempt can expire
    before reaching the handler. Give the handshake room without weakening the retry assertion.
- [x] **FEAT-061: Truthful BACnet read failures** (S, #251)
  - A cycle in which no configured point returned a value is unhealthy, on both poll paths.
  - Failure logs include the exception type; `TimeoutError` currently logs an empty reason.
- [x] **FEAT-062: `status-flags` to quality** (M, #250)
  - Request `statusFlags` with `presentValue` on both poll paths. `read_property_multiple` indexes
    results by object only, so a second property would overwrite the first: key by (object, property).
  - `BACNET_RPM_CHUNK_SIZE` keeps meaning points, but each point now costs two properties. Re-check
    that the default of 20 fits the response in the APDU without segmentation.
  - COV: apply the flags from the same notification. The loop publishes as soon as it sees
    `present-value`, so flags arriving after it would be missed.
  - A device that rejects `statusFlags` for an object still delivers its value.
- [x] **FEAT-063: Fix the Trivy gate** (S, #231)
  - Cause: with `format: sarif`, `trivy-action` unsets `TRIVY_SEVERITY` unless
    `limit-severities-for-sarif: true`. The failing log says "Building SARIF report with all
    severities", so `exit-code: 1` fires on any fixable finding, such as the HIGH in
    `klauspost/compress` 1.20.0.
  - Split the scan in `connector-publish.yml`: a SARIF report of all severities that never fails, a
    gate on fixable CRITICAL vulnerabilities, and a gate on secrets. This is the shared workflow, so
    it fixes the gate for every connector that uses it. `limit-severities-for-sarif: true` alone
    would hide lower severities and let HIGH secrets such as private keys through.
  - Bump `klauspost/compress` to 1.20.2 or later.
  - Done when `publish-sim-connector` passes. A passing run pushes an image, so it needs approval.

### Wave 2: scale and guard rails (required before a real BACnet network)

- [x] **FEAT-064: `BACNET_POINTS_FILE`** (S, #245)
  - Same JSON schema as `BACNET_POINTS`. Setting both, or combining it with
    `BACNET_CLOCK_CONFIG_FILE`, is a `ConfigError`. Update `connector-spec.md` and the managed-clock
    environment check in `cmd/gateway/clock.go`.
- [x] **FEAT-065: Store-and-Forward sizing** (S, #246)
  - Both READMEs: `frames = points x (outage seconds / poll interval seconds)`, with an example.
  - Optional startup log of the estimate. The gateway does not know each connector's poll interval,
    so state the assumed interval in the log line.
- [x] **FEAT-066: Reject ambiguous native addresses** (M, #209 option 3)
  - Detect two non-release entries that share `(connector_id, local_id)` but have different
    `point_id`s. Today the later one silently wins, so telemetry is filed under the wrong point.
  - Cover every entry route: fixture, CSV, HTTP full and delta sync, and the persisted snapshot.
  - The existing key is enough, so this does not wait for the `DeviceRef` clean-up in FEAT-068.
- [x] **FEAT-067: TypeScript 7 for the Admin UI** (S, #96)

### Wave 3: multiple BACnet Devices (#209)

Direction already recorded on the issue (2026-11-01): the key becomes
`(connector_id, device_instance, objtype, instance)`, the `local_id` string format is unchanged, and
the gateway owns a static device-instance-to-address table.

- [x] **FEAT-068: ADR and `DeviceRef` semantics** (M, ADR-0012). Write the ADR first. Then make `DeviceRef` mean
      the BACnet device instance on both routes: HTTP uses `native.deviceId`, but CSV uses the SBCO
      `device_id` column instead of `device_id_bacnet`.
- [x] **FEAT-069: Device-aware resolution** (M). `Resolver.Resolve` takes only connector and local id
      today. Cover the Normalizer, control dispatch, persisted-snapshot upgrade and replay of retained
      events. Relax FEAT-066 to the new key.
- [x] **FEAT-070: One connector, many Devices** (L). Address table, per-Device chunking, COV, writes
      and health; one dead Device must not stall the others. Includes an E2E with two simulated
      Devices sharing an object identifier.

## Delivery Order

```text
Wave 1: FEAT-060 -> FEAT-061 -> FEAT-062      FEAT-063 (independent)
Wave 2: FEAT-064, FEAT-065, FEAT-066, FEAT-067 (independent of each other)
Wave 3: FEAT-068 -> FEAT-069 -> FEAT-070      (after FEAT-064 and FEAT-066)
```

FEAT-060 to FEAT-062 are ordered because they share the BACnet client and its tests.

## Decisions

- **D1 (FEAT-062): quality mapping.** Adopted: FAULT is `Bad`; OUT_OF_SERVICE is `Uncertain`, since
  the value may be a manual substitute; IN_ALARM and OVERRIDDEN stay `Good`.
- **D2 (FEAT-066): reaction to a duplicate.** Adopted: refuse to start when a local file is the only
  source. For a live sync, hold back only the conflict: the address keeps the point it had, the rest
  of the list is applied, and a metric and an error report it, so that one bad row in Building OS
  does not stop a running gateway. (First proposed as keeping the whole previous list; that blocked
  unrelated updates and failed when there was no previous list.)
- **D3 (Wave 3): timing.** Not needed while each simulator is a single Device. It is needed before
  the first real BACnet network (E2E-05 on #209). A Device behind a BACnet router is tested against
  a simulated router only, so E2E-05 should include a real one.

## Blocked

- **#118** resumes once the RDF builder, SHACL unit list and Building OS orphan-detection fixes named
  in its comments are confirmed. The Building-scoped operator check also needs a viewer user, which
  the bundled realm lacks.

## Out of Scope

- Who-Is/I-Am as a source of truth. Per #209, discovery results stay suggestions.
- Moving the device-address table to Building OS.
- Deferred items recorded in EP-001 to EP-013.
