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
        await asyncio.wait_for(
            client.write_property("127.0.0.1:47911", 4242, "analogOutput,3", "presentValue", 22.5, 8), 5)
        assert ao.presentValue == 22.5
    finally:
        await client.close()
        server.close()
