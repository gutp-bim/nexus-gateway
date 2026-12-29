# A BACnet point is identified by Device instance and object identifier

**Status:** accepted — 2026-12-29. Direction recorded on #209 (2026-11-01).

An object identifier such as `analogValue,1` is unique only within one BACnet Device, and a real site has tens to hundreds of Devices that reuse the same ones. The gateway resolved points by `(connector_id, local_id)`, and the BACnet connector sent everything to one address, so one connector could serve only one Device. Two Devices behind one connector would have shared a key: telemetry under the wrong point, or a write to the wrong equipment. EP-014 FEAT-066 made that a detected conflict; this ADR removes the limit.

## Decision

**1. The native key is `(connector_id, device_instance, local_id)`.** `local_id` keeps its `<objtype>,<instance>` format, because retained raw events are replayed (ADR-0001) and must still resolve.

**2. `device_ref` carries the Device instance for BACnet.** Both Point List routes fill it from the BACnet source: `native.deviceId` over HTTP, the `device_id_bacnet` column in CSV. The SBCO `device_id` is an equipment name and is no longer used for BACnet rows. For other protocols `device_ref` stays opaque and is not part of the key, since their `local_id` is already unique per connector.

**3. A `device_ref` that is not a Device instance says nothing about the Device.** Existing connectors send a free-text or empty `device_ref`, and so do retained events and persisted Point Lists. When the event or the Point List entry lacks an instance, the address resolves only if exactly one point has it. Two instances that are both known and differ never match, even if only one point has the address.

**4. Duplicates are judged on the same key.** Points on different known Devices may share a `local_id`. A point without an instance that shares its `local_id` with another point is ambiguous, and so is every point it collides with (handling as in ADR-0003).

**5. The gateway side owns a static table from Device instance to BACnet address**, in the connector's configuration. Who-Is/I-Am results may suggest entries but are never the source of truth, in line with ADR-0003. Moving the table to Building OS later is not ruled out.

**6. The connector never sends a command to a Device other than the one named.** A command whose `device_ref` is an instance the connector does not serve is refused.

## Alternatives considered

- **Put the Device in `local_id`** (`1001:analogValue,1`). Every connector, fixture and retained event would change format at once, and replay across the change would fail.
- **One connector process per Device.** Works today, but processes and NATS subjects grow with the Device count, and the SBCO point list has no column to derive a connector id per Device from.
- **Always require the instance.** Simplest rule, but it stops every existing deployment whose connector sends a free-text `device_ref`.

## Consequences

- No migration: persisted Point Lists and retained events resolve by rule 3 until the next sync.
- A connector configured with a numeric `device_ref` that differs from the Point List now has its telemetry dropped as unresolved, and a command for another Device is refused. Both used to be accepted silently.
- To serve two Devices that share an address, the connector must send the Device instance as `device_ref`.
- The simulation clock path (`BACNET_CLOCK_CONFIG_FILE`) stays limited to one Device.
