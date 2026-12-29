# Copyright 2026 nexus-gateway contributors
# SPDX-License-Identifier: Apache-2.0

"""Entry point: wire Config, BACnet client, NATS, and run the Connector."""
from __future__ import annotations

import asyncio
import logging
import os
import signal
import sys

import nats
from nats.js import JetStreamContext

from bacnet_connector.bacnet_client import Bacpypes3Client
from bacnet_connector.config import Config, ConfigError
from bacnet_connector.connector import Connector
from bacnet_connector.health import start_health_server
from bacnet_connector.logging_setup import configure as configure_logging
from bacnet_connector.write_handler import WriteHandler
from bacnet_connector.managed import ManagedRuntime

logger = logging.getLogger(__name__)


def nats_connect_kwargs() -> dict:
    """Keyword args for nats.connect that survive an arbitrarily long outage (#30).

    nats-py defaults to ~60 reconnect attempts, so an outage longer than ~2 minutes
    would leave the connector permanently silent until manual restart. Unlimited
    reconnects with a fixed backoff match the MQTT/sim connectors.
    """
    return {
        "max_reconnect_attempts": -1,  # -1 = reconnect indefinitely
        "reconnect_time_wait": 2,      # seconds between attempts (backoff)
    }


async def _await_stream(js: JetStreamContext, subject: str, *, poll_interval: float = 5.0) -> None:
    """Block until the JetStream stream covering *subject* exists.

    The EVENTS stream is owned by the gateway; the connector must wait for it
    rather than publishing into a void and emitting WARNING noise on every poll.
    """
    while True:
        try:
            await js.find_stream_name_by_subject(subject)
            return
        except Exception:
            logger.info(
                "bacnet: EVENTS stream not ready for subject %s — waiting %.0fs "
                "(start the gateway, or create the stream manually)",
                subject, poll_interval,
            )
            await asyncio.sleep(poll_interval)


async def _run(cfg: Config) -> None:
    servers = [address.strip() for address in cfg.nats_url.split(",")] if cfg.managed_session else cfg.nats_url
    nc = await nats.connect(servers, **nats_connect_kwargs(), **cfg.nats_auth_options())
    js: JetStreamContext = nc.jetstream()

    subject = f"evt.bacnet.{cfg.connector_id}"
    if not cfg.managed_session:
        await _await_stream(js, subject)

    bacnet = await Bacpypes3Client.create(cfg.local_address, read_timeout=cfg.read_timeout)

    stop_event = asyncio.Event()

    loop = asyncio.get_running_loop()
    for sig in (signal.SIGINT, signal.SIGTERM):
        loop.add_signal_handler(sig, stop_event.set)

    handler = WriteHandler(cfg, bacnet)
    connector = Connector(cfg, bacnet, js)
    managed = ManagedRuntime(cfg, connector, nc, handler) if cfg.managed_session else None
    cmd_subject = f"cmd.bacnet.{cfg.connector_id}"
    sub = await nc.subscribe(cmd_subject, cb=managed.command if managed else handler.dispatch)
    runtime_sub = None
    if managed:
        runtime_sub = await nc.subscribe(f"cfg.bacnet.{cfg.connector_id}.runtime", cb=managed.control)
    logger.info("bacnet: write handler subscribed to %s", cmd_subject)

    health_server = start_health_server(cfg.health_port, connector.healthy)
    try:
        if managed:
            await managed.run(stop_event)
        else:
            async def stop_commands(grace: float) -> None:
                await sub.unsubscribe()
                await handler.stop(grace)

            await connector.run(stop_event=stop_event, on_stop=stop_commands)
    finally:
        if health_server is not None:
            health_server.shutdown()
        try:
            if runtime_sub is not None:
                await sub.unsubscribe()
                await runtime_sub.unsubscribe()
        finally:
            await nc.drain()


def main() -> None:
    # Configure JSON logging before anything else so even a ConfigError below is
    # emitted as a structured line tagged with the connector id.
    configure_logging(os.environ.get("CONNECTOR_ID", "unknown"))
    try:
        cfg = Config.from_env()
    except ConfigError as exc:
        # Fail fast with a single operator-facing line, not a raw traceback.
        logger.error("bacnet: configuration error: %s", exc)
        sys.exit(1)
    asyncio.run(_run(cfg))


if __name__ == "__main__":
    main()
