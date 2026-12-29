# Copyright 2026 nexus-gateway contributors
# SPDX-License-Identifier: Apache-2.0

"""bacpypes3-backed BACnetClient implementation."""
from __future__ import annotations

import asyncio
import logging
import time
from typing import Callable, Awaitable

from bacpypes3.app import Application, DeviceObject, NetworkPortObject
from bacpypes3.apdu import AbortPDU, AbortReason, ErrorRejectAbortNack
from bacpypes3.basetypes import ErrorType, PropertyIdentifier, StatusFlags
from bacpypes3.pdu import Address
from bacpypes3.primitivedata import BitString, ObjectIdentifier, Null, Real

from bacnet_connector.connector import BACnetClient, describe_error
from bacnet_connector.event import STATUS_UNAVAILABLE

logger = logging.getLogger(__name__)

_STATUS_FLAGS = str(PropertyIdentifier("statusFlags"))
# Aborts bacpypes3 raises locally when the device never replied.
_NO_ANSWER = (AbortReason.tsmTimeout, AbortReason.serverTimeout, AbortReason.noResponse)
# How long a request form a device failed is avoided before it is tried again, so
# that one transient refusal does not double the traffic for good.
_STATUS_BACKOFF = 600.0

_COV_BACKOFF_INITIAL = 5.0   # seconds before first COV retry
_COV_BACKOFF_CAP = 300.0     # maximum backoff (5 minutes)
_COV_GIVE_UP_AFTER = 5       # consecutive failures before abandoning COV for this point


def _to_scalar(raw: object) -> float | str | bool | None:
    """Convert a bacpypes3 primitive to a supported telemetry JSON scalar."""
    if raw is None or isinstance(raw, (Null, ErrorType)):
        return None
    if isinstance(raw, BaseException):
        # bacpypes3 >= 0.2 hands back a decode failure as the property value;
        # str() below would publish the error text as Good telemetry.
        logger.warning("bacnet: undecodable property value: %s", describe_error(raw))
        return None
    if isinstance(raw, bool):
        return raw
    if isinstance(raw, str):
        return raw
    try:
        return float(raw)  # type: ignore[arg-type]
    except (TypeError, ValueError):
        text = str(raw)
        return text if text else None


def _status_text(raw: object) -> str | None:
    """Set flags as text, e.g. "fault;out-of-service".

    None when no flag is set or the object has no status-flags (an ErrorType).
    """
    if raw == STATUS_UNAVAILABLE or isinstance(raw, BaseException):
        return STATUS_UNAVAILABLE
    if isinstance(raw, BitString):  # a plain one for object types bacpypes3 does not know
        return str(StatusFlags(list(raw)[:4])) or None
    return None


class Bacpypes3Client(BACnetClient):
    """BACnetClient backed by a bacpypes3 Application."""

    def __init__(self, app: Application, read_timeout: float = 5.0):
        self._app = app
        self._read_timeout = read_timeout
        # Map of (address, obj_id) -> (asyncio.Task, cancel_event) for active COV subs.
        self._cov_tasks: dict[tuple[str, str], asyncio.Task] = {}
        # (request form, address) -> monotonic time until which it is not tried.
        self._backoff_until: dict[tuple[str, str], float] = {}

    @classmethod
    async def create(cls, local_address: str, read_timeout: float = 5.0) -> "Bacpypes3Client":
        dev = DeviceObject(
            objectIdentifier=("device", 599),
            objectName="nexus-bacnet-client",
            vendorIdentifier=999,
            maxApduLengthAccepted=1476,
            segmentationSupported="noSegmentation",
            # bacpypes3 >= 0.2 reads these from the local device object and no
            # longer falls back when they are None, so every confirmed request
            # failed with a TypeError in ClientSSM. Values match the SAP defaults.
            apduTimeout=3000,
            apduSegmentTimeout=1500,
            numberOfApduRetries=3,
        )
        net = NetworkPortObject(
            local_address,
            objectIdentifier=("network-port", 1),
            objectName="NP-1",
        )
        app = Application.from_object_list([dev, net])
        return cls(app, read_timeout=read_timeout)

    async def read_property_multiple(
        self,
        address: str,
        device_id: int,
        requests: list[tuple[str, str]],
    ) -> list[tuple[str, float | str | bool | None, str | None]]:
        """Read each (object, property); the status slot carries the object's
        status-flags (e.g. "fault;out-of-service") for a presentValue request (#250).

        The whole call shares one ``read_timeout``, however many requests it makes.
        """
        deadline = asyncio.get_running_loop().time() + self._read_timeout
        flagged = [obj_id for obj_id, prop_id in requests if prop_id == "presentValue"]
        try:
            if flagged and not self._backing_off("combined", address):
                values = await self._read_combined(address, requests, deadline)
            else:
                values = await self._read_apart(address, requests, flagged, deadline)
        except asyncio.TimeoutError:
            logger.warning(
                "bacnet: read from %s timed out after %.0fs (%d points)",
                address, self._read_timeout, len(requests),
            )
            return [(obj_id, None, None) for obj_id, _ in requests]
        except ErrorRejectAbortNack as exc:
            logger.warning("bacnet: device error from %s: %s", address, describe_error(exc))
            return [(obj_id, None, None) for obj_id, _ in requests]

        out = []
        for obj_id, prop_id in requests:
            obj = str(ObjectIdentifier(obj_id))
            value = _to_scalar(values.get((obj, str(PropertyIdentifier(prop_id)))))
            status = _status_text(values.get((obj, _STATUS_FLAGS))) if prop_id == "presentValue" else None
            out.append((obj_id, value, status))
        return out

    async def _read_combined(
        self, address: str, requests: list[tuple[str, str]], deadline: float,
    ) -> dict[tuple[str, str], object]:
        """Values and status-flags in one request, falling back to separate ones.

        The flags add about half again to the response, so a chunk size that fitted
        the device's APDU before may not now.
        """
        try:
            return await self._read(address, [
                (obj_id, [prop_id, "statusFlags"] if prop_id == "presentValue" else [prop_id])
                for obj_id, prop_id in requests
            ], deadline)
        except (asyncio.TimeoutError, ErrorRejectAbortNack) as exc:
            # A device may also drop an oversized response silently, so after a timeout
            # the next cycle asks for less; no time is left to do so in this one.
            self._back_off("combined", address)
            logger.warning(
                "bacnet: %s did not answer values and status-flags in one request (%s) — reading them "
                "separately for %.0fs; a lower BACNET_RPM_CHUNK_SIZE may avoid this",
                address, describe_error(exc), _STATUS_BACKOFF,
            )
            if isinstance(exc, asyncio.TimeoutError) or (isinstance(exc, AbortPDU) and exc.reason in _NO_ANSWER):
                raise
        flagged = [obj_id for obj_id, prop_id in requests if prop_id == "presentValue"]
        return await self._read_apart(address, requests, flagged, deadline)

    async def _read_apart(
        self, address: str, requests: list[tuple[str, str]], flagged: list[str], deadline: float,
    ) -> dict[tuple[str, str], object]:
        """Values first, then status-flags; a flags failure never costs the values."""
        values = await self._read(address, [(obj_id, [prop_id]) for obj_id, prop_id in requests], deadline)
        if not flagged:
            return values
        if not self._backing_off("status", address):
            try:
                values.update(await self._read(address, [(obj_id, ["statusFlags"]) for obj_id in flagged], deadline))
                return values
            except (asyncio.TimeoutError, ErrorRejectAbortNack) as exc:
                # Remembered, so an unanswered request does not cost every chunk a timeout.
                self._back_off("status", address)
                logger.warning(
                    "bacnet: status-flags unavailable from %s (%s) — quality is Uncertain for %.0fs",
                    address, describe_error(exc), _STATUS_BACKOFF,
                )
        for obj_id in flagged:
            values[(str(ObjectIdentifier(obj_id)), _STATUS_FLAGS)] = STATUS_UNAVAILABLE
        return values

    def _back_off(self, what: str, address: str) -> None:
        self._backoff_until[(what, address)] = time.monotonic() + _STATUS_BACKOFF

    def _backing_off(self, what: str, address: str) -> bool:
        return time.monotonic() < self._backoff_until.get((what, address), 0.0)

    async def _read(
        self, address: str, specs: list[tuple[str, list[str]]], deadline: float,
    ) -> dict[tuple[str, str], object]:
        """One ReadPropertyMultiple, as {(object, property): raw value}."""
        # bacpypes3 API: flat alternating list [obj_id, [props], obj_id, [props], ...]
        parameter_list: list = []
        for obj_id, props in specs:
            parameter_list += [obj_id, props]
        raw = await asyncio.wait_for(
            self._app.read_property_multiple(Address(address), parameter_list),
            timeout=deadline - asyncio.get_running_loop().time(),
        )
        # ErrorRejectAbortNack is a BaseException that bacpypes3 may return or raise.
        if isinstance(raw, ErrorRejectAbortNack):
            raise raw
        return {(str(obj), str(prop)): value for obj, prop, _index, value in raw or []}

    async def subscribe_cov(
        self,
        address: str,
        device_id: int,
        obj_id: str,
        callback: Callable[[str, float | str | bool, str], Awaitable[None]],
        lifetime: int = 300,
    ) -> None:
        key = (address, obj_id)
        if key in self._cov_tasks and not self._cov_tasks[key].done():
            return  # already subscribed and still running

        task = asyncio.create_task(
            self._cov_loop(address, obj_id, callback, lifetime),
            name=f"bacpypes3-cov-{obj_id}",
        )
        self._cov_tasks[key] = task

    async def _cov_loop(
        self,
        address: str,
        obj_id: str,
        callback: Callable[[str, float | str | bool, str], Awaitable[None]],
        lifetime: int,
    ) -> None:
        """Maintain a COV subscription, renewing before it expires.

        Uses exponential backoff on failure.  After _COV_GIVE_UP_AFTER consecutive
        failures the loop exits so the connector relies entirely on polling — this
        is the correct behaviour when a device does not support COV for an object type.
        """
        addr = Address(address)
        oid = ObjectIdentifier(obj_id)
        backoff = _COV_BACKOFF_INITIAL
        consecutive_failures = 0

        while True:
            try:
                async with self._app.change_of_value(addr, oid, lifetime=lifetime) as cov:
                    consecutive_failures = 0
                    backoff = _COV_BACKOFF_INITIAL
                    value, status = None, None
                    while True:
                        # get_value() decodes the next PropertyValue from the queue. A
                        # notification lists present-value, then status-flags, and is
                        # queued whole: hold the value until its flags are read.
                        try:
                            prop_id, prop_value = await cov.get_value()
                        except Exception:
                            if value is not None:  # its flags could not be decoded
                                await callback(obj_id, value, STATUS_UNAVAILABLE)
                            raise
                        prop = str(prop_id)
                        if prop == "present-value":
                            if value is not None:  # the previous one came without flags
                                await callback(obj_id, value, status or "")
                                status = None
                            value = _to_scalar(prop_value)
                        elif prop == _STATUS_FLAGS:
                            status = _status_text(prop_value)
                        if value is not None and (prop == _STATUS_FLAGS or cov.queue.empty()):
                            await callback(obj_id, value, status or "")
                            value, status = None, None
            except asyncio.CancelledError:
                return
            except (Exception, ErrorRejectAbortNack) as exc:
                consecutive_failures += 1
                if consecutive_failures >= _COV_GIVE_UP_AFTER:
                    logger.info(
                        "bacnet: COV not supported for %s (%s) — relying on polling only",
                        obj_id, describe_error(exc),
                    )
                    return
                logger.warning(
                    "bacnet: COV loop error for %s: %s — retry in %.0fs",
                    obj_id, describe_error(exc), backoff,
                )
                await asyncio.sleep(backoff)
                backoff = min(backoff * 2, _COV_BACKOFF_CAP)

    async def write_property(
        self,
        address: str,
        device_id: int,
        obj_id: str,
        prop_id: str,
        value: float | int | None,
        priority: int,
    ) -> None:
        try:
            await self._app.write_property(
                address,
                obj_id,
                prop_id,
                _encode_write_value(value),
                priority=priority,
            )
        except ErrorRejectAbortNack as exc:
            raise RuntimeError(f"BACnet write rejected: {exc}") from exc

    async def close(self) -> None:
        for task in self._cov_tasks.values():
            task.cancel()
        if self._cov_tasks:
            await asyncio.gather(*self._cov_tasks.values(), return_exceptions=True)
        self._cov_tasks.clear()
        self._app.close()


def _encode_write_value(value: float | int | None) -> Null | Real | int:
    """Null releases; an int (from coerce_write_value) is left for bacpypes3 to
    cast to the property's datatype (BinaryPV, Unsigned, Integer); a float is
    sent as Real (#212)."""
    if value is None:
        return Null(())
    if isinstance(value, int) and not isinstance(value, bool):
        return value
    return Real(value)
