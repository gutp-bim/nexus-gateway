# A BACnet point is identified by Device instance and object identifier

**Status:** accepted — 2026-12-29. Direction recorded on #209 (2026-11-01).

An object identifier such as `analogValue,1` is unique only within one BACnet Device, and a real site has tens to hundreds of Devices that reuse the same ones. The gateway resolved points by `(connector_id, local_id)`, and the BACnet connector sent everything to one address, so one connector could serve only one Device. Two Devices behind one connector would have shared a key: telemetry under the wrong point, or a write to the wrong equipment. EP-014 FEAT-066 made that a detected conflict; this ADR removes the limit.

## Decision

**1. The native key is `(connector_id, device_instance, local_id)`.** `local_id` keeps its `<objtype>,<instance>` format, because retained raw events are replayed (ADR-0001) and must still resolve.

**2. `device_ref` carries the Device instance for BACnet.** Both Point List routes fill it from the BACnet source: `native.deviceId` over HTTP, the `device_id_bacnet` column in CSV. The SBCO `device_id` is an equipment name and is no longer used for BACnet rows. For other protocols `device_ref` stays opaque and is not part of the key, since their `local_id` is already unique per connector.

**3. A `device_ref` that is not a Device instance says nothing about the Device.** Connectors up to this change send a free-text or empty `device_ref`, so retained events and persisted Point Lists have them. When the event or the Point List entry lacks an instance, the address resolves only if exactly one point has it. Two instances that are both known and differ never match, even if only one point has the address.

**4. Duplicates are judged on the same key.** Points on different known Devices may share a `local_id`. A point without an instance conflicts with any other point that has its `local_id`. A conflict holds back every point with that `local_id`, on any Device, except those already working (ADR-0003): an event without an instance could otherwise resolve to the one that remained.

**5. The gateway side owns a static table from Device instance to BACnet address**, in the connector's configuration (`BACNET_DEVICES`). Who-Is/I-Am results may suggest entries but are never the source of truth, in line with ADR-0003. Moving the table to Building OS later is not ruled out.

**6. The BACnet connector names the Device it read, and only writes to the Device a command names.** Every event carries the instance of the Device that was read, whatever reference the point configuration has. A command whose `device_ref` is an instance the connector does not serve is refused.

## Alternatives considered

- **Put the Device in `local_id`** (`1001:analogValue,1`). Every connector, fixture and retained event would change format at once, and replay across the change would fail.
- **One connector process per Device.** Works today, but processes and NATS subjects grow with the Device count, and the SBCO point list has no column to derive a connector id per Device from.
- **Always require the instance.** Simplest rule, but it stops every existing deployment whose connector sends a free-text `device_ref`.

## Consequences

- **Check before upgrading:** where `device_ref` holds a number that is an equipment id, it is now read as a Device instance. In a JSON point list, replace it with the instance, or the points stop resolving. Events that an old connector left in the stream with such a number are dropped as unresolved (at most the 48 h retention; ADR-0002 best effort).
- Otherwise no migration is needed: retained events with a free-text or empty `device_ref` resolve by rule 3. The persisted Point List file gains a version; an older file is read without its BACnet `device_ref`, which could be an equipment id.
- `BACNET_DEVICE_ID`, which nothing checked before, must now be right. A connector whose Device instance differs from the Point List has its telemetry dropped as unresolved, and a command for another Device is refused. Both used to be accepted silently.
- The simulation clock path (`BACNET_CLOCK_CONFIG_FILE`) stays limited to one Device.
