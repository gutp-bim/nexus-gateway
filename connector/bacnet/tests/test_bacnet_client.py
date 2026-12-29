# Copyright 2026 nexus-gateway contributors
# SPDX-License-Identifier: Apache-2.0

"""Tests for Bacpypes3Client behaviour that does not require a real device."""
from __future__ import annotations

import asyncio

import pytest

from bacnet_connector.bacnet_client import Bacpypes3Client, _to_scalar


def test_to_scalar_preserves_telemetry_types():
    assert _to_scalar(12.5) == 12.5
    assert _to_scalar(True) is True
    assert _to_scalar(False) is False
    assert _to_scalar("running") == "running"


@pytest.mark.asyncio
async def test_undecodable_value_is_not_telemetry():
    """bacpypes3 0.2 returns a decode exception in the value slot of the result row."""
    from unittest.mock import AsyncMock
    from bacpypes3.primitivedata import ObjectIdentifier
    app = AsyncMock()
    app.read_property_multiple.return_value = [
        (ObjectIdentifier("analogInput,0"), "present-value", None, ValueError("bad data")),
    ]
    rows = await Bacpypes3Client(app).read_property_multiple("127.0.0.1", 42, [("analogInput,0", "presentValue")])
    assert rows == [("analogInput,0", None, None)]


class HangingApp:
    """bacpypes3 Application stub whose read never returns — simulates a dead device."""

    async def read_property_multiple(self, address, parameter_list):
        await asyncio.sleep(60)  # longer than any test timeout


@pytest.mark.asyncio
async def test_read_property_multiple_times_out():
    """A read that never returns must time out and yield all-None, not hang."""
    client = Bacpypes3Client(HangingApp(), read_timeout=0.05)
    requests = [("analogInput,0", "presentValue"), ("analogInput,1", "presentValue")]

    result = await asyncio.wait_for(
        client.read_property_multiple("192.168.1.100", 42, requests),
        timeout=2.0,  # the call itself must return well before this
    )

    assert result == [("analogInput,0", None, None), ("analogInput,1", None, None)]

@pytest.mark.asyncio
@pytest.mark.parametrize("value", [None, 21.5])
async def test_write_property_encodes_null_or_real(value):
    from unittest.mock import AsyncMock
    from bacpypes3.primitivedata import Null, Real
    app = AsyncMock()
    await Bacpypes3Client(app).write_property("127.0.0.1", 42, "analogOutput,37", "presentValue", value, 8)
    args = app.write_property.call_args
    assert isinstance(args.args[3], Null if value is None else Real)
    assert args.kwargs["priority"] == 8

@pytest.mark.parametrize("obj_id,value,expected", [
    ("binaryOutput,1", 1.0, "active"),
    ("binaryOutput,1", 0.0, "inactive"),
    ("binaryValue,2", 1.0, "active"),
    ("multiStateOutput,3", 2.0, 2),
    ("analogOutput,37", 21.5, 21.5),
])
def test_encoded_write_value_survives_bacpypes_presentvalue_cast(obj_id, value, expected):
    """bacpypes3's write_property casts the value with the object's presentValue
    datatype before sending; a Real fails that cast for BinaryPV (#212)."""
    from bacpypes3.primitivedata import ObjectType
    from bacpypes3.vendor import get_vendor_info
    from bacnet_connector.bacnet_client import _encode_write_value
    from bacnet_connector.write_value import coerce_write_value
    obj_type = obj_id.split(",")[0]
    # The same lookup bacpypes3's write_property does before casting.
    property_type = get_vendor_info(0).get_object_class(ObjectType(obj_type)).get_property_type("presentValue")
    encoded = _encode_write_value(coerce_write_value(obj_id, value))
    cast = encoded if isinstance(encoded, property_type) else property_type(encoded)
    assert (str(cast) if isinstance(expected, str) else cast) == expected


def test_real_fails_binary_cast_regression():
    """Documents the #212 failure mode the encoding avoids."""
    from bacpypes3.basetypes import BinaryPV
    from bacpypes3.primitivedata import Real
    with pytest.raises(TypeError):
        BinaryPV(Real(1.0))

@pytest.mark.asyncio
async def test_release_changes_real_bacpypes_priority_array():
    """Use BACpypes' commandable object, including arbitration and relinquishDefault."""
    from bacpypes3.local.analog import AnalogOutputObject
    obj = AnalogOutputObject(objectIdentifier=("analogOutput", 37), objectName="release-test",
                             presentValue=18.0, relinquishDefault=18.0)
    class LocalApp:
        async def write_property(self, address, obj_id, prop_id, value, priority):
            await obj.write_property(prop_id, value, priority=priority)
    client = Bacpypes3Client(LocalApp())
    async def write(value, priority):
        await client.write_property("127.0.0.1", 42, "analogOutput,37", "presentValue", value, priority)
    await write(22.0, 8)
    assert obj.presentValue == 22.0
    await write(None, 8)
    assert obj.priorityArray[7].null is not None
    assert obj.presentValue == obj.relinquishDefault == 18.0
    await write(19.0, 10)
    await write(22.0, 8)
    await write(None, 8)
    assert obj.presentValue == 19.0
    assert obj.priorityArray[9].real == 19.0


def _abort(reason):
    from bacpypes3.apdu import AbortPDU
    return AbortPDU(reason=reason)


class PropertyApp:
    """Answers ReadPropertyMultiple from {obj: {prop: value}}; ``refuse`` may return an error."""

    def __init__(self, objects, refuse=lambda props: None):
        self.objects, self.refuse, self.calls = objects, refuse, []

    async def read_property_multiple(self, address, params):
        from bacpypes3.basetypes import PropertyIdentifier
        from bacpypes3.primitivedata import ObjectIdentifier
        specs = list(zip(params[::2], params[1::2]))
        self.calls.append([props for _, props in specs])
        error = self.refuse(specs[0][1])
        if error is not None:
            return error
        return [(ObjectIdentifier(o), PropertyIdentifier(p), None, self.objects[o].get(p))
                for o, props in specs for p in props]


PV = [("analogInput,0", "presentValue"), ("binaryInput,2", "presentValue")]


def _objects():
    from bacpypes3.basetypes import StatusFlags
    return {"analogInput,0": {"presentValue": 21.5, "statusFlags": StatusFlags([0, 0, 0, 0])},
            "binaryInput,2": {"presentValue": 0, "statusFlags": StatusFlags([0, 1, 0, 1])}}


@pytest.mark.asyncio
async def test_read_returns_status_flags_with_the_value():
    app = PropertyApp(_objects())
    rows = await Bacpypes3Client(app).read_property_multiple("127.0.0.1", 42, PV)
    assert rows == [("analogInput,0", 21.5, None), ("binaryInput,2", 0.0, "fault;out-of-service")]
    assert len(app.calls) == 1


@pytest.mark.asyncio
async def test_object_without_status_flags_still_delivers_its_value():
    from bacpypes3.basetypes import ErrorType
    objects = _objects()
    objects["analogInput,0"]["statusFlags"] = ErrorType(errorClass="property", errorCode="unknownProperty")
    rows = await Bacpypes3Client(PropertyApp(objects)).read_property_multiple("127.0.0.1", 42, PV)
    assert rows[0] == ("analogInput,0", 21.5, None)


@pytest.mark.asyncio
async def test_combined_read_refused_falls_back_to_separate_reads():
    """A chunk whose flags overflow the APDU keeps both values and flags, and the
    device is not asked for the combined form again."""
    app = PropertyApp(_objects(), lambda props: _abort("segmentationNotSupported") if len(props) > 1 else None)
    client = Bacpypes3Client(app)
    want = [("analogInput,0", 21.5, None), ("binaryInput,2", 0.0, "fault;out-of-service")]
    assert await client.read_property_multiple("127.0.0.1", 42, PV) == want
    assert len(app.calls) == 3
    assert await client.read_property_multiple("127.0.0.1", 42, PV) == want
    assert len(app.calls) == 5


@pytest.mark.asyncio
async def test_status_read_failure_keeps_values():
    app = PropertyApp(_objects(), lambda props: _abort("other") if "statusFlags" in props else None)
    rows = await Bacpypes3Client(app).read_property_multiple("127.0.0.1", 42, PV)
    assert rows == [("analogInput,0", 21.5, None), ("binaryInput,2", 0.0, None)]


@pytest.mark.asyncio
async def test_unanswered_read_is_not_retried():
    app = PropertyApp(_objects(), lambda props: _abort("noResponse"))
    client = Bacpypes3Client(app)
    assert await client.read_property_multiple("127.0.0.1", 42, PV) == [(o, None, None) for o, _ in PV]
    assert len(app.calls) == 1
    assert not client._split_status


@pytest.mark.asyncio
async def test_cov_applies_flags_from_the_same_notification():
    """present-value is queued before status-flags; the value must wait for them."""
    from contextlib import asynccontextmanager
    from bacpypes3.basetypes import StatusFlags
    queue = asyncio.Queue()

    class Cov:
        def __init__(self):
            self.queue = queue

        async def get_value(self):
            return await queue.get()

    class App:
        @asynccontextmanager
        async def change_of_value(self, *a, **kw):
            yield Cov()

    seen = asyncio.Queue()

    async def on_cov(obj_id, value, status):
        await seen.put((value, status))

    task = asyncio.create_task(Bacpypes3Client(App())._cov_loop("127.0.0.1", "analogInput,0", on_cov, 300))
    try:
        for value, flags in ((1.0, [0, 1, 0, 0]), (2.0, [0, 0, 0, 0])):
            queue.put_nowait(("present-value", value))
            queue.put_nowait(("status-flags", StatusFlags(flags)))
        assert await asyncio.wait_for(seen.get(), 2) == (1.0, "fault")
        assert await asyncio.wait_for(seen.get(), 2) == (2.0, "")
        queue.put_nowait(("present-value", 3.0))  # a device that sends no flags
        assert await asyncio.wait_for(seen.get(), 2) == (3.0, "")
        assert seen.empty()
    finally:
        task.cancel()


@pytest.mark.asyncio
async def test_create_client_round_trips_over_udp():
    """create() must yield a client that completes confirmed requests over real
    BACnet/UDP: bacpypes3 0.2 fails every request when the local device object
    has no APDU timeouts."""
    from bacpypes3.app import Application, DeviceObject, NetworkPortObject
    from bacpypes3.local.analog import AnalogOutputObject
    device = DeviceObject(objectIdentifier=("device", 4242), objectName="udp-dut", vendorIdentifier=999,
                          maxApduLengthAccepted=1476, segmentationSupported="noSegmentation",
                          apduTimeout=3000, apduSegmentTimeout=1500, numberOfApduRetries=0)
    port = NetworkPortObject("127.0.0.1/8:47911", objectIdentifier=("network-port", 1), objectName="NP")
    ao = AnalogOutputObject(objectIdentifier=("analogOutput", 3), objectName="sp", presentValue=20.0,
                            relinquishDefault=20.0, units="degreesCelsius")
    server = Application.from_object_list([device, port, ao])
    client = await Bacpypes3Client.create("127.0.0.1/8:47912", read_timeout=3)
    try:
        rows = await client.read_property_multiple("127.0.0.1:47911", 4242, [("analogOutput,3", "presentValue")])
        assert rows == [("analogOutput,3", 20.0, None)]
        ao.outOfService = True  # bacpypes3 derives statusFlags from it
        rows = await client.read_property_multiple("127.0.0.1:47911", 4242, [("analogOutput,3", "presentValue")])
        assert rows == [("analogOutput,3", 20.0, "out-of-service")]
        await asyncio.wait_for(
            client.write_property("127.0.0.1:47911", 4242, "analogOutput,3", "presentValue", 22.5, 8), 5)
        assert ao.presentValue == 22.5
    finally:
        await client.close()
        server.close()
