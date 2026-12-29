# Copyright 2026 nexus-gateway contributors
# SPDX-License-Identifier: Apache-2.0

"""bacpypes3-backed BACnetClient implementation."""
from __future__ import annotations

import asyncio
import logging
from typing import Callable, Awaitable

from bacpypes3.app import Application, DeviceObject, NetworkPortObject
from bacpypes3.apdu import AbortPDU, AbortReason, ErrorRejectAbortNack
from bacpypes3.basetypes import ErrorType, PropertyIdentifier, StatusFlags
from bacpypes3.pdu import Address
from bacpypes3.primitivedata import ObjectIdentifier, Null, Real

from bacnet_connector.connector import BACnetClient, describe_error

logger = logging.getLogger(__name__)

_STATUS_FLAGS = str(PropertyIdentifier("statusFlags"))
# Aborts bacpypes3 raises locally when the device never replied.
_NO_ANSWER = (AbortReason.tsmTimeout, AbortReason.serverTimeout, AbortReason.noResponse)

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
    """Set flags as text, e.g. "fault;out-of-service"; None when clear or unreadable."""
    return (str(raw) or None) if isinstance(raw, StatusFlags) else None


class Bacpypes3Client(BACnetClient):
    """BACnetClient backed by a bacpypes3 Application."""

    def __init__(self, app: Application, read_timeout: float = 5.0):
        self._app = app
        self._read_timeout = read_timeout
        # Map of (address, obj_id) -> (asyncio.Task, cancel_event) for active COV subs.
        self._cov_tasks: dict[tuple[str, str], asyncio.Task] = {}
        # Addresses that refused presentValue and statusFlags in one request.
        self._split_status: set[str] = set()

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
        """
        with_status = any(prop_id == "presentValue" for _, prop_id in requests)
        values: dict[tuple[str, str], object] | None = None
        try:
            if with_status and address not in self._split_status:
                try:
                    values = await self._read(address, [
                        (obj_id, [prop_id, "statusFlags"] if prop_id == "presentValue" else [prop_id])
                        for obj_id, prop_id in requests
                    ])
                except ErrorRejectAbortNack as exc:
                    if isinstance(exc, AbortPDU) and exc.reason in _NO_ANSWER:
                        raise  # nobody answered; asking again would only add load
                    logger.debug("bacnet: combined read from %s refused: %s", address, describe_error(exc))
            if values is None:
                # The flags add about half again to the response, so a chunk size
                # that fitted the device's APDU before may not now. Read them apart:
                # losing the flags is better than losing the values.
                values = await self._read(address, [(obj_id, [prop_id]) for obj_id, prop_id in requests])
                if with_status:
                    if address not in self._split_status:
                        self._split_status.add(address)
                        logger.warning(
                            "bacnet: %s refused values and status-flags in one request — reading them "
                            "separately; a lower BACNET_RPM_CHUNK_SIZE may avoid the extra request", address,
                        )
                    values.update(await self._read_status(address, requests))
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

    async def _read(
        self, address: str, specs: list[tuple[str, list[str]]],
    ) -> dict[tuple[str, str], object]:
        """One ReadPropertyMultiple, as {(object, property): raw value}."""
        # bacpypes3 API: flat alternating list [obj_id, [props], obj_id, [props], ...]
        parameter_list: list = []
        for obj_id, props in specs:
            parameter_list += [obj_id, props]
        raw = await asyncio.wait_for(
            self._app.read_property_multiple(Address(address), parameter_list),
            timeout=self._read_timeout,
        )
        # ErrorRejectAbortNack is a BaseException that bacpypes3 may return or raise.
        if isinstance(raw, ErrorRejectAbortNack):
            raise raw
        return {(str(obj), str(prop)): value for obj, prop, _index, value in raw or []}

    async def _read_status(
        self, address: str, requests: list[tuple[str, str]],
    ) -> dict[tuple[str, str], object]:
        """Status-flags alone; on failure the values already read are kept."""
        try:
            return await self._read(
                address, [(obj_id, ["statusFlags"]) for obj_id, prop_id in requests if prop_id == "presentValue"])
        except (asyncio.TimeoutError, ErrorRejectAbortNack) as exc:
            logger.warning("bacnet: status-flags unavailable from %s, quality is unverified: %s",
                           address, describe_error(exc))
            return {}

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
                        prop_id, prop_value = await cov.get_value()
                        if str(prop_id) == "present-value":
                            value = _to_scalar(prop_value)
                        elif str(prop_id) == _STATUS_FLAGS:
                            status = _status_text(prop_value)
                        if value is not None and (str(prop_id) == _STATUS_FLAGS or cov.queue.empty()):
                            await callback(obj_id, value, status or "")
                            value = None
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
