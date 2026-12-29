# Copyright 2026 nexus-gateway contributors
# SPDX-License-Identifier: Apache-2.0

"""One connector serving several BACnet Devices (#209, ADR-0012)."""
from __future__ import annotations

import asyncio
import json
from types import SimpleNamespace

import pytest

from bacnet_connector.bacnet_client import Bacpypes3Client
from bacnet_connector.config import Config, ConfigError, PointConfig
from bacnet_connector.connector import BACnetClient, Connector
from bacnet_connector.write_handler import WriteHandler

SHARED = "analogOutput,1"  # the object identifier every Device here has


def config(devices, **kw):
    return Config(connector_id="b", nats_url="", bacnet_address="", bacnet_device_id=-1, devices=devices,
                  points=[PointConfig(SHARED, str(d), writable=True) for d in devices],
                  **{"poll_interval": 0.02, "cov_enabled": False, **kw})


class Recorder:
    def __init__(self):
        self.events = []

    async def publish(self, _subject, data, **_kw):
        self.events.append(json.loads(data))

    def values(self, device):
        return [e["value"] for e in self.events if e["device_ref"] == str(device)]


class Msg:
    def __init__(self, device, value=1.0, control_id=None):
        self.data = json.dumps({"control_id": control_id or f"c-{device}-{value}", "local_id": SHARED,
                                "device_ref": str(device), "value": value, "priority": 8}).encode()
        self.replied = asyncio.Event()

    async def respond(self, data):
        self.reply = json.loads(data)["response"]
        self.replied.set()


class Net(BACnetClient):
    """Devices by address; "silent" never answers until its request is cancelled."""

    def __init__(self):
        self.writes = []
        self.reads = 0
        self.closed = False

    async def read_property_multiple(self, address, device_id, requests):
        if address == "silent":
            await asyncio.Event().wait()
        self.reads += 1
        return [(obj, float(device_id), None) for obj, _ in requests]

    async def write_property(self, address, device_id, obj_id, prop_id, value, priority):
        if address == "silent":
            await asyncio.Event().wait()
        if value == 1.0:
            await asyncio.sleep(0.02)  # let a later write overtake, if it can
        self.writes.append((address, device_id, value))

    async def close(self):
        self.closed = True


async def until(condition, timeout=5.0):
    async with asyncio.timeout(timeout):
        while not condition():
            await asyncio.sleep(0.005)


@pytest.mark.asyncio
async def test_silent_device_does_not_stall_the_others(monkeypatch):
    net, js, stop = Net(), Recorder(), asyncio.Event()
    monkeypatch.setattr("bacnet_connector.connector._STOP_GRACE", 0.05)
    conn = Connector(config({101: "a", 102: "silent", 103: "c"}), net, js)
    conn_task = asyncio.create_task(conn.run(stop_event=stop))
    await until(lambda: len(js.values(101)) >= 3 and len(js.values(103)) >= 3)
    assert set(js.values(101)) == {101.0} and set(js.values(103)) == {103.0}
    assert js.values(102) == []
    assert conn.healthy()
    stop.set()
    await asyncio.wait_for(conn_task, 5)  # and does not hold up the shutdown
    assert net.closed


@pytest.mark.asyncio
async def test_unhealthy_when_no_device_answers():
    class Dead(Net):
        async def read_property_multiple(self, address, device_id, requests):
            return [(obj, None, None) for obj, _ in requests]
    conn = Connector(config({101: "a", 102: "b"}), Dead(), Recorder())
    await conn._poll_all()
    assert not conn.healthy()


@pytest.mark.asyncio
async def test_failure_in_one_loop_ends_the_connector():
    """All of it: the other loops stop, and a write in progress is still answered."""
    net, cfg = Net(), config({101: "a", 102: "b"})
    conn, handler = Connector(cfg, net, Recorder()), WriteHandler(cfg, net)
    poll = conn._poll_device

    async def failing(device):
        if device == 101:
            raise RuntimeError("bug")
        await poll(device)
    conn._poll_device = failing
    msg = Msg(102, 1.0)
    await handler.dispatch(msg)
    with pytest.raises(RuntimeError, match="bug"):
        await asyncio.wait_for(conn.run(stop_event=asyncio.Event(), on_stop=handler.stop), 5)
    assert msg.reply == "ok"
    reads = net.reads
    await asyncio.sleep(0.1)
    assert net.reads == reads


@pytest.mark.asyncio
async def test_writes_reach_the_named_device_in_order():
    net = Net()
    handler = WriteHandler(config({101: "a", 102: "silent", 103: "c"}, write_timeout=0.5), net)
    stuck, first, second = Msg(102), Msg(101, 1.0), Msg(101, 2.0)
    unknown, unnamed = Msg(104), Msg("ahu-01")
    for msg in (stuck, first, second, unknown, unnamed):
        await handler.dispatch(msg)
    await asyncio.wait_for(asyncio.gather(*(m.replied.wait() for m in (first, second, unknown, unnamed))), 0.4)
    assert net.writes == [("a", 101, 1.0), ("a", 101, 2.0)]
    assert not stuck.replied.is_set()
    assert (unknown.reply, unnamed.reply) == ("not_writable", "not_writable")
    queued = Msg(102, 2.0)
    await handler.dispatch(queued)
    await handler.stop(0.05)
    assert (stuck.reply, queued.reply) == ("timeout", "device_error: connector is stopping")


@pytest.mark.asyncio
async def test_write_in_progress_at_shutdown_completes_before_the_client_closes():
    class Net2(Net):
        async def write_property(self, *args):
            await super().write_property(*args)
            assert not self.closed
    net, stop = Net2(), asyncio.Event()
    cfg = config({101: "a"})
    handler = WriteHandler(cfg, net)
    running = asyncio.create_task(Connector(cfg, net, Recorder()).run(stop_event=stop, on_stop=handler.stop))
    msg = Msg(101, 1.0)
    await handler.dispatch(msg)
    await asyncio.sleep(0)
    stop.set()
    await asyncio.wait_for(running, 5)
    assert msg.reply == "ok"
    assert net.closed


@pytest.mark.asyncio
async def test_retry_of_a_write_in_progress_is_recognised_after_many_others(monkeypatch):
    monkeypatch.setattr("bacnet_connector.write_handler._DEDUP_MAX", 2)
    handler = WriteHandler(config({101: "a", 102: "silent"}), Net())
    first, retry = Msg(102, control_id="x"), Msg(102, control_id="x")
    await handler.dispatch(first)
    await asyncio.sleep(0)  # let it start
    for i in range(5):
        msg = Msg(101, 2.0, control_id=f"other-{i}")
        await handler.handle(msg)
    await handler.handle(retry)
    assert retry.reply == "in_flight"
    await handler.stop(0)


@pytest.mark.asyncio
async def test_slow_write_is_remembered_after_it_finishes(monkeypatch):
    monkeypatch.setattr("bacnet_connector.write_handler._DEDUP_MAX", 3)
    net = Net()
    handler = WriteHandler(config({101: "a", 102: "b"}), net)
    slow = Msg(102, 1.0, control_id="x")
    await handler.dispatch(slow)
    await asyncio.sleep(0)
    for i in range(3):
        await handler.handle(Msg(101, 2.0, control_id=f"during-{i}"))
    await slow.replied.wait()
    await handler.handle(Msg(101, 2.0, control_id="after"))
    retry = Msg(102, 1.0, control_id="x")
    await handler.handle(retry)
    assert retry.reply == "ok"
    assert [w for w in net.writes if w[1] == 102] == [("b", 102, 1.0)]


@pytest.mark.asyncio
async def test_cov_is_renewed_when_a_device_comes_back():
    class Flaky(Net):
        up = False
        subscribed = 0

        async def read_property_multiple(self, address, device_id, requests):
            return [(obj, 1.0 if self.up else None, None) for obj, _ in requests]

        async def subscribe_cov(self, *_args, **_kw):
            self.subscribed += 1
    net, stop = Flaky(), asyncio.Event()
    conn = Connector(config({101: "a"}, cov_enabled=True), net, Recorder())
    running = asyncio.create_task(conn.run(stop_event=stop))
    net.up = True
    await until(lambda: net.subscribed == 1)
    await asyncio.sleep(0.1)  # several more polls
    assert net.subscribed == 1
    net.up = False
    await until(lambda: not conn.healthy())
    net.up = True
    await until(lambda: net.subscribed == 2)
    conn._cov_due[101] = 0.0  # the periodic retry
    await until(lambda: net.subscribed == 3)
    stop.set()
    await running


@pytest.fixture
def env(monkeypatch):
    monkeypatch.setenv("CONNECTOR_ID", "b")
    for key in ("BACNET_ADDRESS", "BACNET_DEVICE_ID", "BACNET_POINTS", "BACNET_POINTS_FILE", "BACNET_CLOCK_CONFIG_FILE",
                "BACNET_LOCAL_ADDRESS"):
        monkeypatch.delenv(key, raising=False)
    return monkeypatch.setenv


def test_devices_from_env(env):
    env("BACNET_DEVICES", '{"101": "192.0.2.1", "102": "192.0.2.2:47809", "103": "7:0x0a"}')
    env("BACNET_LOCAL_ADDRESS", "192.0.2.5/24")
    env("BACNET_POINTS", json.dumps([{"local_id": SHARED, "device_ref": d} for d in ("101", "102")]
                                    + [{"local_id": "x", "release_of": SHARED}]))
    cfg = Config.from_env()
    assert cfg.devices == {101: "192.0.2.1", 102: "192.0.2.2:47809", 103: "7:0x0a"}
    assert [cfg.point_device(p) for p in cfg.points[:2]] == [101, 102]


@pytest.mark.parametrize("devices,points,extra,message", [
    ("[]", "[]", {}, "non-empty JSON object"),
    ("{", "[]", {}, "invalid JSON"),
    ('{"ahu": "192.0.2.1"}', "[]", {}, "not a Device instance"),
    ('{"4194303": "192.0.2.1"}', "[]", {}, "not a Device instance"),
    ('{"1": "192.0.2.1", "1": "192.0.2.2"}', "[]", {}, "listed twice"),
    ('{"1": "192.0.2.1", "01": "192.0.2.2"}', "[]", {}, "listed twice"),
    ('{"1": "192.0.2.1", "2": "192.0.2.1:47808"}', "[]", {}, "same address"),
    ('{"1": "not an address"}', "[]", {}, "invalid address"),
    ('{"1": "*"}', "[]", {}, "invalid address"),
    ('{"1": "localhost"}', "[]", {}, "invalid address"),
    ('{"1": "10"}', "[]", {}, "invalid address"),
    ('{"1": "0x0a"}', "[]", {}, "invalid address"),
    ('{"1": "192.0.2.1:99999"}', "[]", {}, "invalid address"),
    ('{"1": "255.255.255.255"}', "[]", {}, "invalid address"),
    ('{"1": "192.0.2.999"}', "[]", {}, "invalid address"),
    ('{"1": "7:0x0a"}', "[]", {}, "network mask"),
    ('{"1": 5}', "[]", {}, "invalid address"),
    ('{"1": "192.0.2.1"}', '[{"local_id": "x", "device_ref": "2"}]', {}, "not in BACNET_DEVICES"),
    ('{"1": "192.0.2.1"}', '[{"local_id": "x"}]', {}, "not in BACNET_DEVICES"),
    ('{"1": "192.0.2.1"}', '[{"local_id": "x", "device_ref": "1"}, {"local_id": "x", "device_ref": "01"}]', {}, "twice"),
    ('{"1": "192.0.2.1"}', "[]", {"BACNET_ADDRESS": "192.0.2.1"}, "cannot be combined"),
    ('{"1": "192.0.2.1"}', "[]", {"BACNET_CLOCK_CONFIG_FILE": "/x"}, "cannot be combined"),
])
def test_bad_devices_are_refused(env, devices, points, extra, message):
    env("BACNET_DEVICES", devices)
    env("BACNET_POINTS", points)
    for key, value in extra.items():
        env(key, value)
    with pytest.raises(ConfigError, match=message):
        Config.from_env()


@pytest.mark.asyncio
async def test_two_devices_sharing_an_object_identifier_over_udp():
    """Poll, COV and write against two real bacpypes3 Devices, plus one that is absent."""
    from bacpypes3.app import Application, DeviceObject, NetworkPortObject
    from bacpypes3.local.analog import AnalogOutputObject

    def device(instance, port, value):
        ao = AnalogOutputObject(objectIdentifier=("analogOutput", 1), objectName="sp", presentValue=value,
                                relinquishDefault=value, units="degreesCelsius", covIncrement=0.1)
        app = Application.from_object_list([
            DeviceObject(objectIdentifier=("device", instance), objectName=f"dut-{instance}", vendorIdentifier=999,
                         maxApduLengthAccepted=1476, segmentationSupported="noSegmentation",
                         apduTimeout=3000, apduSegmentTimeout=1500, numberOfApduRetries=0),
            NetworkPortObject(f"127.0.0.1/8:{port}", objectIdentifier=("network-port", 1), objectName="NP"), ao])
        return SimpleNamespace(app=app, ao=ao)

    one, two = device(101, 47921, 10.0), device(102, 47922, 20.0)
    cfg = config({101: "127.0.0.1:47921", 102: "127.0.0.1:47922", 103: "127.0.0.1:47923"},
                 poll_interval=60, read_timeout=2, cov_enabled=True)
    client = await Bacpypes3Client.create("127.0.0.1/8:47924", read_timeout=2)
    js, stop, handler = Recorder(), asyncio.Event(), WriteHandler(cfg, client)
    running = asyncio.create_task(Connector(cfg, client, js).run(stop_event=stop))
    try:
        await until(lambda: js.values(101) and js.values(102))
        assert (js.values(101)[0], js.values(102)[0]) == (10.0, 20.0)
        msg = Msg(102, 25.0)
        await handler.dispatch(msg)
        await asyncio.wait_for(msg.replied.wait(), 5)
        assert msg.reply == "ok"
        assert (one.ao.presentValue, two.ao.presentValue) == (10.0, 25.0)
        # The interval is 60 s, so this update can only be the COV notification.
        await until(lambda: 25.0 in js.values(102))
        assert set(js.values(101)) == {10.0} and js.values(103) == []
    finally:
        stop.set()
        await asyncio.wait_for(running, 10)
        one.app.close()
        two.app.close()


@pytest.mark.asyncio
async def test_device_behind_a_router():
    """Poll, COV and write through a simulated BACnet router, which then restarts."""
    from bacpypes3.app import Application, DeviceObject, NetworkPortObject
    from bacpypes3.local.analog import AnalogOutputObject
    from bacpypes3.vlan import VirtualNetwork

    client_port, router_port = 47931, 47932

    def app(instance, *objects):
        return Application.from_object_list([
            DeviceObject(objectIdentifier=("device", instance), objectName=f"dut-{instance}", vendorIdentifier=999,
                         maxApduLengthAccepted=1476, segmentationSupported="noSegmentation",
                         apduTimeout=3000, apduSegmentTimeout=1500, numberOfApduRetries=0), *objects])

    def station(number, mac):  # a port on BACnet network 7, behind the router
        return NetworkPortObject(objectIdentifier=("network-port", number), objectName=f"NP-{number}",
                                 networkType="virtual", protocolLevel="bacnetApplication", macAddress=mac,
                                 networkInterfaceName="net-7", networkNumber=7, networkNumberQuality="configured")

    def link(application, number):
        return next(layer for key, layer in application.link_layers.items() if key[1] == number)

    def broadcast_to(application, port):
        # bacpypes3 treats any 127.x address on its own port as itself, so router and
        # client use different ports here and each broadcasts to the other's.
        link(application, 1).server.broadcast_address = ("127.255.255.255", port)

    def start_router():
        router = app(900, NetworkPortObject(f"127.0.0.1/8:{router_port}", objectIdentifier=("network-port", 1),
                                            objectName="NP-1", networkNumber=1, networkNumberQuality="configured"),
                     station(2, b"\x01"))
        broadcast_to(router, client_port)
        return router

    def stop_router(router):
        router.close()
        net7.remove_node(link(router, 2).node)

    net7 = VirtualNetwork("net-7")
    ao = AnalogOutputObject(objectIdentifier=("analogOutput", 1), objectName="sp", presentValue=10.0,
                            relinquishDefault=10.0, units="degreesCelsius", covIncrement=0.1)
    device, router = app(101, station(1, b"\x0a"), ao), start_router()
    await asyncio.sleep(0.1)  # its announcement is over, so the client has to ask for the route
    cfg = config({101: "7:0x0a"}, poll_interval=60, read_timeout=1, cov_enabled=True)
    client = await Bacpypes3Client.create(f"127.0.0.1/8:{client_port}", read_timeout=1)
    broadcast_to(client._app, router_port)
    js, stop, handler = Recorder(), asyncio.Event(), WriteHandler(cfg, client)
    conn = Connector(cfg, client, js)
    running = asyncio.create_task(conn.run(stop_event=stop))

    async def write_arrives_by_cov(value):  # the poll interval is 60 s
        msg = Msg(101, value)
        await handler.dispatch(msg)
        await asyncio.wait_for(msg.replied.wait(), 5)
        assert msg.reply == "ok"
        await until(lambda: value in js.values(101))

    try:
        await until(lambda: 10.0 in js.values(101))
        await write_arrives_by_cov(25.0)

        stop_router(router)
        await conn._poll_device(101)
        assert not conn.healthy()

        router = start_router()
        await asyncio.sleep(0.1)
        await conn._poll_device(101)
        assert conn.healthy()
        await write_arrives_by_cov(30.0)
    finally:
        stop.set()
        await asyncio.wait_for(running, 10)
        stop_router(router)
        device.close()
