# Copyright 2026 nexus-gateway contributors
# SPDX-License-Identifier: Apache-2.0

"""BACnet write handler: subscribe to cmd.<protocol>.<connector_id>, execute WriteProperty."""
from __future__ import annotations

import asyncio
import logging
from collections import defaultdict

from bacnet_connector.command import ControlCommand, WriteReply
from bacnet_connector.config import Config
from bacnet_connector.connector import BACnetClient
from bacnet_connector.write_value import WriteValueError, coerce_write_value

logger = logging.getLogger(__name__)

_DEDUP_MAX = 1000  # maximum cached control_ids kept in memory


class WriteHandler:
    """Handles write commands arriving on cmd.bacnet.<connector_id>.

    Designed for direct testing via handle() without a real NATS connection.
    Wire up the NATS subscription separately in main.py.
    """

    def __init__(self, cfg: Config, bacnet: BACnetClient) -> None:
        self._cfg = cfg
        self._bacnet = bacnet
        self._point_map = {(cfg.point_device(pt), pt.local_id): pt for pt in cfg.points if not pt.release_of}
        self._dedup: dict[str, WriteReply] = {}
        # Writes to one Device stay in order; a dead Device does not delay the others.
        self._locks: defaultdict[int | None, asyncio.Lock] = defaultdict(asyncio.Lock)
        self._tasks: set[asyncio.Task] = set()
        self._stopping = False

    async def dispatch(self, msg: object) -> None:
        """NATS callback: handle without holding up the next command.

        The client awaits each callback before it delivers the next message.
        """
        task = asyncio.create_task(self.handle(msg))
        self._tasks.add(task)
        task.add_done_callback(self._tasks.discard)

    async def stop(self, grace: float) -> None:
        """Answer every accepted command: writes in progress get ``grace`` seconds to
        finish, and those still waiting for their Device are not started."""
        self._stopping = True
        if self._tasks:
            _, late = await asyncio.wait(self._tasks, timeout=grace)
            for task in late:
                task.cancel()
            await asyncio.gather(*late, return_exceptions=True)

    async def handle(self, msg: object) -> None:
        """Process one command message and reply via msg.respond()."""
        try:
            cmd = ControlCommand.from_bytes(msg.data)  # type: ignore[union-attr]
        except Exception as exc:
            logger.warning("bacnet: write handler received unparseable command: %s", exc)
            await msg.respond(WriteReply(success=False, response="bad_request").encode())  # type: ignore[union-attr]
            return

        # Idempotency: reserve sentinel before first await to prevent TOCTOU double-write.
        if cmd.control_id in self._dedup:
            cached = self._dedup[cmd.control_id]
            if cached is not None:
                await msg.respond(cached.encode())  # type: ignore[union-attr]
            else:
                # In-flight duplicate: reply immediately with the standard in_flight
                # token so the Command Channel does not stall to its timeout (#30).
                await msg.respond(  # type: ignore[union-attr]
                    WriteReply(success=False, response="in_flight").encode()
                )
            return

        self._dedup[cmd.control_id] = None  # type: ignore[assignment]  # reserve slot
        device = self._cfg.device_of(cmd.device_ref)
        result = WriteReply(success=False, response="device_error: connector is stopping")
        try:
            async with self._locks[device]:
                if not self._stopping:
                    result = WriteReply(success=False, response="timeout")  # if cancelled from here on
                    result = await self._execute(cmd, device)
        except asyncio.CancelledError:
            pass  # stop() ran out of patience; still reply
        self._cache(cmd.control_id, result)
        await msg.respond(result.encode())  # type: ignore[union-attr]

    async def _execute(self, cmd: ControlCommand, device: int | None) -> WriteReply:
        # Object identifiers repeat across Devices: never write to another one (ADR-0012).
        if device is None:
            logger.warning("bacnet: refused write control_id=%s: this connector does not serve device_ref %r (%s)",
                           cmd.control_id, cmd.device_ref, cmd.local_id)
            return WriteReply(success=False, response="not_writable")

        pt = self._point_map.get((device, cmd.local_id))
        if pt is None or not pt.writable:
            return WriteReply(success=False, response="not_writable")

        priority = cmd.priority if cmd.priority > 0 else self._cfg.default_write_priority

        # Validate before sending so an unencodable value is reported as the
        # caller's error, not a device_error with no BACnet code (#212).
        try:
            value = coerce_write_value(cmd.local_id, None if cmd.release else cmd.value)
        except WriteValueError as exc:
            logger.warning("bacnet: rejected write control_id=%s: %s", cmd.control_id, exc)
            return WriteReply(success=False, response="bad_request")

        try:
            await asyncio.wait_for(
                self._bacnet.write_property(
                    self._cfg.address_of(device),
                    device,
                    cmd.local_id,
                    "presentValue",
                    value,
                    priority,
                ),
                timeout=self._cfg.write_timeout,
            )
            if cmd.release:
                logger.info(
                    "bacnet: released %s priority=%d for control_id=%s",
                    cmd.local_id, priority, cmd.control_id,
                )
            else:
                logger.info(
                    "bacnet: wrote %s=%s priority=%d for control_id=%s",
                    cmd.local_id, cmd.value, priority, cmd.control_id,
                )
            return WriteReply(success=True, response="ok")
        except asyncio.TimeoutError:
            logger.warning("bacnet: write timed out for %s control_id=%s", cmd.local_id, cmd.control_id)
            return WriteReply(success=False, response="timeout")
        except Exception as exc:
            logger.warning("bacnet: write device error for %s: %s", cmd.local_id, exc)
            return WriteReply(success=False, response=f"device_error: {exc}")

    def _cache(self, control_id: str, result: WriteReply) -> None:
        # Re-insert at the end: the slot was reserved on arrival, and a slow write must not
        # be the next to go once it finishes.
        self._dedup.pop(control_id, None)
        if len(self._dedup) >= _DEDUP_MAX:
            # Evict the oldest finished entry (insertion-ordered dict). One still in
            # progress (None) must stay, or a retry would write a second time.
            oldest = next((key for key, reply in self._dedup.items() if reply is not None), None)
            if oldest is not None:
                del self._dedup[oldest]
        self._dedup[control_id] = result
