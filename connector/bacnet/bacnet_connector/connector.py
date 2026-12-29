# Copyright 2026 nexus-gateway contributors
# SPDX-License-Identifier: Apache-2.0

"""BACnet connector: polls / subscribes to BACnet devices and publishes Common Events."""
from __future__ import annotations

import asyncio
import functools
import logging
import math
import time
from typing import Any, Callable, Awaitable

import nats
from nats.js import JetStreamContext

from bacnet_connector.config import Config, PointConfig, ClockConfig
from bacnet_connector.event import make_event, bacnet_quality, utc_now_rfc3339

logger = logging.getLogger(__name__)


# The client bounds each call to read_timeout itself and may return partial results at
# that point; the outer guard must fire later or it would discard them.
_CLIENT_DEADLINE_MARGIN = 1.0

# Seconds for polls and writes in progress at shutdown. Docker kills a container 10 s
# after asking it to stop, and the NATS connection still has to be drained.
_STOP_GRACE = 5.0

# Seconds before COV is requested again for points on which the client gave up.
_COV_RETRY = 3600.0


def describe_error(exc: BaseException) -> str:
    """Format an exception for a log line, naming its type.

    ``str(TimeoutError())`` is empty, which left "failed: " with no reason (#251).
    """
    text = str(exc)
    return f"{type(exc).__name__}: {text}" if text else type(exc).__name__


# BACnetClient is an interface (structural typing) so tests can inject a mock.
class BACnetClient:
    """Minimal interface for BACnet operations needed by the Connector."""

    async def read_property_multiple(
        self,
        address: str,
        device_id: int,
        requests: list[tuple[str, str]],  # [(objid, prop_id), ...]
    ) -> list[tuple[str, float | str | bool | None, str | None]]:
        """Returns [(objid, value, status), ...]. Raises on transport error."""
        raise NotImplementedError

    async def subscribe_cov(
        self,
        address: str,
        device_id: int,
        obj_id: str,
        callback: Callable[[str, float | str | bool, str], Awaitable[None]],
        lifetime: int = 300,
    ) -> None:
        """Subscribe to COV notifications for obj_id. Calls callback on each change."""
        raise NotImplementedError

    async def write_property(
        self,
        address: str,
        device_id: int,
        obj_id: str,
        prop_id: str,
        value: float | int | None,
        priority: int,
    ) -> None:
        """Write a single property. Raises on device error or transport failure."""
        raise NotImplementedError

    async def close(self) -> None:
        pass


class Connector:
    """Connects to BACnet devices, polls points, and publishes Common Events.

    Dependencies are injected so tests can stub the BACnet and NATS layers.
    """

    # Minimum seconds between repeated non-numeric-value WARNINGs for the same
    # point, so a persistently-bad point does not flood the logs. Overridable per
    # instance (e.g. in tests) via ``self._bad_value_warn_window``.
    BAD_VALUE_WARN_WINDOW_SEC: float = 300.0

    def __init__(self, cfg: Config, bacnet: BACnetClient, js: JetStreamContext):
        self._cfg = cfg
        self._bacnet = bacnet
        self._js = js
        self._subject = f"evt.bacnet.{cfg.connector_id}"
        self._read_points = [pt for pt in cfg.points if not pt.release_of]
        self._point_map = {(cfg.point_device(pt), pt.local_id): pt for pt in self._read_points}
        self._device_points: dict[int, list[PointConfig]] = {}
        for pt in self._read_points:
            self._device_points.setdefault(cfg.point_device(pt), []).append(pt)
        self._cov_tasks: list[asyncio.Task] = []
        # Whether the most recent poll of each Device returned at least one value. The
        # connector is healthy while any Device does (or there are no points): one dead
        # Device must not get a connector restarted that serves the others.
        self._reachable: dict[int, bool] = {}
        self._cov_due: dict[int, float] = {}  # monotonic time of the next COV attempt
        self._healthy = False
        # Rate-limit state for the non-numeric-value WARNING: (device, local_id) → last warn
        # monotonic timestamp.
        self._bad_value_warn_window = self.BAD_VALUE_WARN_WINDOW_SEC
        self._last_bad_value_warn: dict[tuple[int, str], float] = {}
        self._last_clock: dict[str, float] = {}
        # Without authenticated run context a backwards clock cannot be assigned
        # to a new run. Keep it uncertain for this connector lifetime.
        self._reset_clocks: set[str] = set()

    def healthy(self) -> bool:
        """Return whether the connector is reachable per the most recent poll cycle."""
        return self._healthy

    async def run(self, *, stop_event: asyncio.Event | None = None,
                  on_stop: Callable[[float], Awaitable[None]] | None = None) -> None:
        """Poll and subscribe to every Device until stop_event is set (or forever if None).

        on_stop runs before the BACnet client is closed, so that writes in progress can
        still complete; it gets the seconds it may take.

        Each Device has its own loop, so one that does not answer never delays the others.
        """
        logger.info("bacnet: connector %s starting (%d devices)",
                    self._cfg.connector_id, len(self._device_points))
        stop = stop_event if stop_event is not None else asyncio.Event()
        if self._cfg.clocks:
            polls = [self._poll_with_clocks]
        else:
            polls = [functools.partial(self._poll_device, device) for device in self._device_points]
        self._healthy = not polls  # nothing to poll: the stack is up, so report healthy
        loops = asyncio.gather(*(self._poll_loop(poll, stop) for poll in polls))
        stopped = asyncio.create_task(stop.wait())
        try:
            if polls:
                # A loop ends before the stop only with an exception, raised below.
                await asyncio.wait({loops, stopped}, return_when=asyncio.FIRST_COMPLETED)
            else:
                await stopped
            # Let polls in progress finish, but do not wait out a Device that is silent.
            finishing = [asyncio.create_task(asyncio.wait({loops}, timeout=_STOP_GRACE))]
            if on_stop is not None and stopped.done():
                finishing.append(asyncio.create_task(on_stop(_STOP_GRACE)))
            await asyncio.gather(*finishing)
            if loops.done():
                loops.result()
        finally:
            for t in (loops, stopped, *self._cov_tasks):
                t.cancel()
            await asyncio.gather(loops, stopped, *self._cov_tasks, return_exceptions=True)
            self._cov_tasks.clear()
            await self._bacnet.close()
            logger.info("bacnet: connector %s stopped", self._cfg.connector_id)

    async def _poll_loop(self, poll: Callable[[], Awaitable[None]], stop: asyncio.Event) -> None:
        # Initial full poll so we have values immediately on startup.
        await poll()

        # Periodic poll loop — keeps values fresh even when COV subscriptions lapse.
        # Uses stop.wait() with a timeout so shutdown is immediate.
        while True:
            try:
                await asyncio.wait_for(stop.wait(), timeout=self._cfg.poll_interval)
                return
            except asyncio.TimeoutError:
                await poll()

    async def _poll_all(self) -> None:
        """One poll of everything; the managed runtime calls this itself."""
        if self._cfg.clocks:
            await self._poll_with_clocks()
            return
        if not self._device_points:
            self._healthy = True
        await asyncio.gather(*(self._poll_device(device) for device in self._device_points))

    def _start_cov(self, points: list[PointConfig]) -> None:
        """Subscribe to COV for these points; the tasks are cancelled on shutdown.

        Not used in poll-only mode: thousands of long-lived COV sessions can overwhelm
        a device, so large deployments rely on periodic polling alone.
        """
        self._cov_tasks = [t for t in self._cov_tasks if not t.done()]
        for pt in points:
            self._cov_tasks.append(asyncio.create_task(self._subscribe_cov(pt), name=f"cov-{pt.local_id}"))

    async def _poll_device(self, device: int) -> None:
        """Poll all points of one Device and publish events.

        Points are read in chunks of ``rpm_chunk_size`` rather than a single
        ReadPropertyMultiple: a response for many points can overflow the device's
        APDU, and devices without segmentation reject the whole request with
        "segmentation-not-supported". A failed chunk is logged and skipped so the
        remaining chunks still publish.
        """
        requests = [(pt.local_id, "presentValue") for pt in self._device_points[device]]
        chunk_size = self._cfg.rpm_chunk_size
        any_success = False
        for start in range(0, len(requests), chunk_size):
            chunk = requests[start:start + chunk_size]
            # Stamp once per chunk, before the request: the client may spend more time on
            # status-flags after the values arrive, and an old value must not look newer
            # than a COV update received meanwhile.
            observed_at = utc_now_rfc3339()
            try:
                results = await self._bacnet.read_property_multiple(
                    self._cfg.address_of(device), device, chunk,
                )
            except Exception as exc:
                logger.warning(
                    "bacnet: device %d poll chunk [%d:%d] failed: %s",
                    device, start, start + len(chunk), describe_error(exc),
                )
                continue

            for obj_id, value, status in results:
                pt = self._point_map.get((device, obj_id))
                if pt is None:
                    # Unconfigured point — skip silently (not our concern).
                    continue
                if value is None:
                    # A configured point returned a non-numeric/None value. Warn
                    # (naming the point) but rate-limit per point so a
                    # persistently-bad point does not flood the logs; still skip.
                    self._warn_bad_value(device, pt.local_id, status)
                    continue
                any_success = True
                await self._publish(pt, value, bacnet_quality(status), timestamp=observed_at)

        # A Device is reachable only if some configured point returned a value: the
        # client reports a timeout or device error as rows of None, not an exception.
        first_poll = device not in self._reachable
        if self._reachable.get(device) != any_success:
            if any_success:
                logger.info("bacnet: device %d is answering", device)
                self._cov_due.pop(device, None)
            else:
                logger.warning("bacnet: device %d returned no values", device)
        self._reachable[device] = any_success
        # The client gives up on COV when it keeps failing, as it does in an outage. Ask
        # again when the Device is back, and now and then in case no poll noticed it.
        # Nothing happens to subscriptions that are still active.
        if (any_success or first_poll) and self._cfg.cov_enabled and time.monotonic() >= self._cov_due.get(device, 0.0):
            self._cov_due[device] = time.monotonic() + _COV_RETRY
            self._start_cov(self._device_points[device])
        self._healthy = any(self._reachable.values())

    async def _read_clock(self, clock: ClockConfig) -> float | None:
        """Probe read permission/presence and units on every boundary; no cache.

        Separate requests avoid relying on the client's object-keyed RPM result
        representation for multiple properties of the same object.
        """
        try:
            values = []
            for prop in (clock.property, "units"):
                rows = await asyncio.wait_for(self._bacnet.read_property_multiple(
                    self._cfg.bacnet_address, self._cfg.bacnet_device_id,
                    [(clock.local_id, prop)],
                ), timeout=self._cfg.read_timeout + _CLIENT_DEADLINE_MARGIN)
                # Only a fault disqualifies a clock: simulators commonly drive theirs
                # through an out-of-service object, and its value is still the clock.
                if len(rows) != 1 or rows[0][0] != clock.local_id or bacnet_quality(rows[0][2]) == "Bad":
                    return None
                values.append(rows[0][1])
            value, unit = values
            # BACnet EngineeringUnits.seconds = 73. bacpypes3 may expose the
            # enumeration numerically; test adapters can return its label.
            if isinstance(unit, bool) or unit not in ("seconds", 73):
                return None
            if isinstance(value, bool) or not isinstance(value, (float, int)) or not math.isfinite(value) or value < 0:
                return None
            return float(value)
        except Exception as exc:
            logger.warning("bacnet: clock read failed clock_id=%s: %s", clock.clock_id, describe_error(exc))
            return None

    async def _poll_with_clocks(self) -> None:
        """Fence the entire poll and every chunk; publish only after checking.

        Equality is observational evidence only: a reset and return to the same
        value between reads is undetectable without Testbed's step fence.
        """
        started_at = utc_now_rfc3339()
        samples: dict[str, list[float | None]] = {c.clock_id: [] for c in self._cfg.clocks}

        async def boundary() -> None:
            for c in self._cfg.clocks:
                value = await self._read_clock(c)
                samples[c.clock_id].append(value)
                if value is not None:
                    previous = self._last_clock.get(c.clock_id)
                    if previous is not None and value < previous:
                        self._reset_clocks.add(c.clock_id)
                    self._last_clock[c.clock_id] = value

        await boundary()
        pending = []
        any_success = False
        # Release points are virtual (no BACnet object to read); skip them here
        # as in the unclocked path.
        for start in range(0, len(self._read_points), self._cfg.rpm_chunk_size):
            points = self._read_points[start:start + self._cfg.rpm_chunk_size]
            chunk_ids = {p.local_id for p in points}
            # Before the request, as in the unclocked path. Sub-second precision matters:
            # rounding down could put it before the start of a fractional-second poll.
            observed_at = utc_now_rfc3339()
            try:
                rows = await asyncio.wait_for(self._bacnet.read_property_multiple(
                    self._cfg.bacnet_address, self._cfg.bacnet_device_id,
                    [(p.local_id, "presentValue") for p in points],
                ), timeout=self._cfg.read_timeout + _CLIENT_DEADLINE_MARGIN)
                for obj_id, value, status in rows:
                    if obj_id not in chunk_ids:
                        continue
                    if value is None:
                        self._warn_bad_value(self._cfg.bacnet_device_id, obj_id, status)
                        continue
                    any_success = True
                    pending.append((self._point_map[self._cfg.bacnet_device_id, obj_id], value, bacnet_quality(status), observed_at))
            except Exception as exc:
                logger.warning("bacnet: clocked poll chunk [%d:%d] failed: %s", start, start + len(points), describe_error(exc))
            await boundary()

        ended_at = utc_now_rfc3339()
        attributes = {}
        for c in self._cfg.clocks:
            values = samples[c.clock_id]
            if c.clock_id in self._reset_clocks:
                quality = "reset"
            elif any(v is None for v in values):
                quality = "missing"
            elif any(v != values[0] for v in values):
                quality = "changed"
            else:
                quality = "stable_unfenced"
            attrs = {"sim_clock_id": c.clock_id, "sim_config_revision": self._cfg.clock_revision,
                     "sim_time_quality": quality, "sim_run_status": "absent"}
            if quality == "stable_unfenced":
                attrs["sim_time_s"] = str(values[0])
            else:
                logger.warning("bacnet: uncertain clock association clock_id=%s sim_time_quality=%s", c.clock_id, quality)
            for local_id in c.point_local_ids:
                attributes[local_id] = attrs
        for pt, value, quality, timestamp in pending:
            await self._publish(pt, value, quality, attributes.get(pt.local_id), timestamp, (started_at, ended_at))
        self._healthy = any_success

    def _warn_bad_value(self, device: int, local_id: str, status: str | None) -> None:
        """Emit a rate-limited WARNING for a configured point with no numeric value.

        At most one WARNING per ``self._bad_value_warn_window`` seconds per
        point (monotonic clock), so a persistently-bad point stays visible
        without flooding the logs.
        """
        now = time.monotonic()
        last = self._last_bad_value_warn.get((device, local_id))
        if last is not None and (now - last) < self._bad_value_warn_window:
            return
        self._last_bad_value_warn[device, local_id] = now
        logger.warning(
            "bacnet: point %s of device %d returned no numeric value (status=%s) — skipping",
            local_id, device, status,
        )

    async def _subscribe_cov(self, pt: PointConfig) -> None:
        """Subscribe to COV for a single point and publish events on each change."""
        async def on_cov(obj_id: str, value: float | str | bool, status: str) -> None:
            await self._publish(pt, value, bacnet_quality(status))

        device = self._cfg.point_device(pt)
        while True:
            try:
                await self._bacnet.subscribe_cov(
                    self._cfg.address_of(device),
                    device,
                    pt.local_id,
                    callback=on_cov,
                )
                return  # subscription active — callbacks will fire
            except asyncio.CancelledError:
                return
            except Exception as exc:
                logger.warning(
                    "bacnet: COV subscribe failed for %s of device %d, retrying in 30s: %s",
                    pt.local_id, device, describe_error(exc),
                )
                await asyncio.sleep(30)

    async def _publish(self, pt: PointConfig, value: float | str | bool, quality: str,
                       attributes: dict[str, str] | None = None, timestamp: str | None = None,
                       poll_interval: tuple[str, str] | None = None) -> None:
        data = make_event(
            connector_id=self._cfg.connector_id,
            local_id=pt.local_id,
            # Always the Device that was read, whatever the configured reference says:
            # the gateway tells Devices apart by it (ADR-0012).
            device_ref=str(self._cfg.point_device(pt)),
            value=value,
            unit=pt.unit,
            quality=quality,
            attributes=attributes,
            timestamp=timestamp,
        )
        try:
            if self._cfg.managed_session:
                headers = {"Nexus-Session": self._cfg.managed_session,
                           "Nexus-Config-Revision": self._cfg.clock_revision}
                if poll_interval is not None:
                    headers["Nexus-Poll-Started-At"], headers["Nexus-Poll-Ended-At"] = poll_interval
                await self._js.publish(self._subject, data, headers=headers)
            else:
                await self._js.publish(self._subject, data)
            logger.debug("bacnet: published %s=%s quality=%s", pt.local_id, value, quality)
        except Exception as exc:
            logger.warning("bacnet: NATS publish failed — withholding for %s: %s", pt.local_id, describe_error(exc))
