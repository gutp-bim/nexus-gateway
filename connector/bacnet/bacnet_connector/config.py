# Copyright 2026 nexus-gateway contributors
# SPDX-License-Identifier: Apache-2.0

"""Configuration loaded from environment variables."""
from __future__ import annotations

import json
import os
import re
import hashlib
from dataclasses import dataclass, field
from urllib.parse import urlsplit

from bacpypes3.pdu import Address

from bacnet_connector.command import device_instance


class ConfigError(ValueError):
    """A configuration problem worded for an operator (no traceback needed).

    Subclasses ``ValueError`` so range checks in ``__post_init__`` and callers
    that already expect ``ValueError`` keep working; ``main`` catches this to exit
    non-zero with a single named line instead of a raw stack trace.
    """


def _require(key: str) -> str:
    """Return a required env var's value or raise a named ConfigError."""
    value = os.environ.get(key)
    if value is None or value == "":
        raise ConfigError(f"Missing required environment variable: {key}")
    return value


def _env_int(key: str, default: str) -> int:
    raw = os.environ.get(key, default)
    try:
        return int(raw)
    except ValueError:
        raise ConfigError(f"{key} must be an integer, got {raw!r}") from None


def _env_float(key: str, default: str) -> float:
    raw = os.environ.get(key, default)
    try:
        return float(raw)
    except ValueError:
        raise ConfigError(f"{key} must be a number, got {raw!r}") from None


def _require_int(key: str) -> int:
    raw = _require(key)
    try:
        return int(raw)
    except ValueError:
        raise ConfigError(f"{key} must be an integer, got {raw!r}") from None


def _load_points() -> list[PointConfig]:
    """Points from BACNET_POINTS_FILE, or from BACNET_POINTS when no file is set.

    Linux caps one environment variable at 128 KiB (about 1,900 points), so large
    devices need the file (#245).
    """
    path = os.environ.get("BACNET_POINTS_FILE")
    if not path:
        return _parse_points(os.environ.get("BACNET_POINTS", "[]"))
    if "BACNET_POINTS" in os.environ:
        raise ConfigError("BACNET_POINTS_FILE and BACNET_POINTS cannot be combined")
    try:
        with open(path, encoding="utf-8") as f:
            raw = f.read()
    except (OSError, ValueError) as exc:
        raise ConfigError(f"BACNET_POINTS_FILE: {exc}") from None
    return _parse_points(raw, "BACNET_POINTS_FILE")


# IP[:port], or network:station with the station's IP[:port], MAC or MS/TP number.
_IP_STATION = r"(\d+(?:\.\d+){3})(?::(\d+))?"
_STATION = re.compile(rf"{_IP_STATION}|\d+:(?:{_IP_STATION}|0x(?:[0-9A-Fa-f]{{2}})+|\d+)")


def _parse_devices(raw: str, local_address: str) -> dict[int, str]:
    """Parse BACNET_DEVICES, the static Device instance to address table (ADR-0012).

    Host names are refused: resolving one blocks every Device's polling, and one
    missing DNS record would take the others down.
    """
    def pairs(items: list) -> dict:
        if len({key for key, _ in items}) != len(items):
            raise ConfigError("BACNET_DEVICES: a Device instance is listed twice")
        return dict(items)

    try:
        table = json.loads(raw, object_pairs_hook=pairs)
    except json.JSONDecodeError as exc:
        raise ConfigError(f"BACNET_DEVICES: invalid JSON: {exc}") from None
    if not isinstance(table, dict) or not table:
        raise ConfigError("BACNET_DEVICES: must be a non-empty JSON object of Device instance to address")
    devices: dict[int, str] = {}
    addresses: dict[str, int] = {}
    for key, address in table.items():
        device = device_instance(key)
        if device is None or device in devices:
            raise ConfigError(f"BACNET_DEVICES: {key!r} is not a Device instance, or is listed twice")
        try:
            match = _STATION.fullmatch(address) if isinstance(address, str) else None
            if not match:
                raise ValueError("expected IP[:port] or network:station")
            if ip := match[1] or match[3]:
                port = int(match[2] or match[4] or 47808)
                if not 1 <= port <= 65535 or ip in ("0.0.0.0", "255.255.255.255"):
                    raise ValueError("not the address of one station")
            target = Address(address)
            if target.is_remotestation and "/" not in local_address:
                raise ValueError("a routed Device needs BACNET_LOCAL_ADDRESS with a network mask, "
                                 "e.g. 192.0.2.5/24, to find its router by broadcast")
        except ValueError as exc:
            raise ConfigError(f"BACNET_DEVICES[{key}]: invalid address {address!r}: {exc}") from None
        # Two Devices at one address would be one device read under two names.
        other = addresses.setdefault(str(target), device)
        if other != device:
            raise ConfigError(f"BACNET_DEVICES: Devices {other} and {device} have the same address {address!r}")
        devices[device] = address
    return devices


def _parse_points(raw: str, source: str = "BACNET_POINTS") -> list[PointConfig]:
    """Parse point JSON, naming its source and the offending index/key on failure."""
    try:
        entries = json.loads(raw)
    except json.JSONDecodeError as exc:
        raise ConfigError(f"{source}: invalid JSON: {exc}") from None
    if not isinstance(entries, list):
        raise ConfigError(f"{source}: must be a JSON array, got {type(entries).__name__}")

    points: list[PointConfig] = []
    for i, entry in enumerate(entries):
        if not isinstance(entry, dict):
            raise ConfigError(f"{source}[{i}]: must be a JSON object, got {type(entry).__name__}")
        local_id = entry.get("local_id")
        if local_id is None:
            raise ConfigError(f"{source}[{i}]: missing required key 'local_id'")
        if not isinstance(local_id, str) or local_id == "":
            raise ConfigError(f"{source}[{i}]: 'local_id' must be a non-empty string, got {local_id!r}")
        for key in ("device_ref", "unit"):
            if key in entry and not isinstance(entry[key], str):
                raise ConfigError(f"{source}[{i}]: '{key}' must be a string, got {entry[key]!r}")
        if "writable" in entry and not isinstance(entry["writable"], bool):
            raise ConfigError(f"{source}[{i}]: 'writable' must be a boolean, got {entry['writable']!r}")
        # A release point (RI bos:releaseOf) names the BACnet object it releases.
        # Accept the Go Point List spelling (releaseOf) as well as snake_case.
        # Validate by key presence, not truthiness, so "", 0, false or null are
        # rejected instead of silently turning the entry into an ordinary point.
        release_of = None
        for key in ("release_of", "releaseOf"):
            if key in entry:
                release_of = entry[key]
                if not isinstance(release_of, str) or release_of == "":
                    raise ConfigError(
                        f"{source}[{i}]: 'release_of' must be a non-empty string, got {release_of!r}"
                    )
                break
        points.append(
            PointConfig(
                local_id=local_id,
                device_ref=entry.get("device_ref", ""),
                unit=entry.get("unit", ""),
                writable=entry.get("writable", False),
                release_of=release_of,
            )
        )
    return points


@dataclass
class PointConfig:
    local_id: str        # BACnet native address: "<objtype>,<instance>" e.g. "analogInput,0"
    device_ref: str      # Device instance; free text is allowed while there is only one Device
    unit: str = ""       # engineering unit, e.g. "degC"
    writable: bool = False
    release_of: str | None = None


@dataclass(frozen=True)
class ClockConfig:
    clock_id: str
    local_id: str
    property: str
    point_local_ids: tuple[str, ...]


@dataclass
class Config:
    connector_id: str
    nats_url: str
    bacnet_address: str  # target BACnet device IP address or "host/24"
    bacnet_device_id: int
    points: list[PointConfig] = field(default_factory=list)
    poll_interval: float = 60.0          # seconds between full polls (1-min freshness floor)
    local_address: str = "0.0.0.0"      # local BACnet interface address
    default_write_priority: int = 8     # BACnet write priority (1=highest, 16=lowest)
    write_timeout: float = 10.0         # seconds before a write is declared timed-out
    # Max points per ReadPropertyMultiple request. A single RPM for many points can
    # overflow the device's APDU; devices without segmentation then reject the whole
    # request with "segmentation-not-supported". Polling in chunks keeps each response
    # small enough to fit. Tune to the device's max APDU (smaller = safer, more round-trips).
    rpm_chunk_size: int = 20
    # Per-read deadline. bacpypes3 reads have no built-in timeout: a slow or
    # unresponsive device would otherwise hang the poll loop forever. On timeout the
    # chunk yields no values and polling continues on the next cycle.
    read_timeout: float = 5.0
    # Whether to open a per-point COV (change-of-value) subscription in addition to
    # polling. Each subscription is a long-lived session; thousands of them can
    # overwhelm a device. Disable (poll-only) for large point counts.
    cov_enabled: bool = True
    # Port for the stdlib health HTTP server (GET /health). Device-reachability proxy.
    health_port: int = 8080
    clock_revision: str = ""
    clocks: list[ClockConfig] = field(default_factory=list)
    managed_session: str = ""
    native_hash: str = ""
    nats_auth_file: str = ""
    # Device instance -> address, when one connector serves several Devices. Empty means
    # the single Device given by bacnet_address and bacnet_device_id.
    devices: dict[int, str] = field(default_factory=dict)

    def device_of(self, device_ref: str) -> int | None:
        """The served Device that a reference names; None if it names none of them.

        With a single Device, free text is taken to mean that one (ADR-0012).
        """
        device = device_instance(device_ref)
        if self.devices:
            return device if device in self.devices else None
        return self.bacnet_device_id if device in (None, self.bacnet_device_id) else None

    def point_device(self, pt: PointConfig) -> int:
        """The Device a configured point is read from."""
        if self.devices:
            return int(pt.device_ref)
        return self.bacnet_device_id

    def address_of(self, device: int) -> str:
        return self.devices[device] if self.devices else self.bacnet_address

    def nats_auth_options(self) -> dict:
        """Read only the producer's mounted secret; never format its contents."""
        if not self.managed_session:
            return {}
        try:
            for address in self.nats_url.split(","):
                parsed = urlsplit(address.strip())
                if (parsed.scheme not in ("nats", "tls", "ws", "wss") or not parsed.hostname
                        or parsed.username is not None or parsed.query or parsed.fragment):
                    raise ValueError()
                parsed.port  # Reject malformed ports without printing the input.
            if not os.path.isabs(self.nats_auth_file):
                raise ValueError()
            with open(self.nats_auth_file, encoding="utf-8") as f:
                auth = json.load(f)
            if (not isinstance(auth, dict) or set(auth) != {"user", "password"}
                    or any(not isinstance(value, str) or not value for value in auth.values())):
                raise ValueError()
        except (OSError, ValueError, TypeError):
            raise ConfigError("managed NATS requires server URLs without credentials and a readable NATS_AUTH_FILE containing user/password") from None
        return {"user": auth["user"], "password": auth["password"],
                "inbox_prefix": f"_INBOX.{self.connector_id}".encode()}

    def apply_clock_bundle(self, bundle: dict) -> None:
        """Startup-only native bundle, staged by Core's offline clock-config tool.

        Parse everything before replacing points/clocks. This is not a live apply
        API and never merges a clock revision with a separately supplied point list.
        """
        try:
            if not isinstance(bundle, dict):
                raise ValueError("bundle must be an object")
            if set(bundle) != {"revision", "connector_id", "device_id", "points", "clocks"}:
                raise ValueError("unsupported bundle keys")
            if bundle["connector_id"] != self.connector_id or type(bundle["device_id"]) is not int or bundle["device_id"] != self.bacnet_device_id:
                raise ValueError("connector/device scope mismatch")
            revision = bundle["revision"]
            if not isinstance(revision, str) or not re.fullmatch(r'"sha256:[0-9a-f]{64}"', revision):
                raise ValueError("invalid revision")
            if not isinstance(bundle["points"], list) or not isinstance(bundle["clocks"], list):
                raise ValueError("points and clocks must be arrays")
            for p in bundle["points"]:
                if not isinstance(p, dict) or set(p) != {"local_id", "device_ref", "unit", "writable"}:
                    raise ValueError("unsupported native point keys")
            points = _parse_points(json.dumps(bundle["points"]))
            point_ids = {p.local_id for p in points}
            if len(point_ids) != len(points):
                raise ValueError("duplicate native points")
            clocks, clock_ids, assigned, clock_objects = [], set(), set(), set()
            for c in bundle["clocks"]:
                if not isinstance(c, dict) or set(c) != {"clock_id", "local_id", "property", "point_local_ids"}:
                    raise ValueError("unsupported clock keys")
                if not isinstance(c["clock_id"], str) or not c["clock_id"] or c["clock_id"] in clock_ids:
                    raise ValueError("invalid/duplicate clock ID")
                match = re.fullmatch(r'(analogValue|analogInput),([0-9]+)', c["local_id"])
                if not match or int(match[2]) > 4194303 or c["property"] != "presentValue" or c["local_id"] in point_ids or c["local_id"] in clock_objects:
                    raise ValueError("invalid clock native reference")
                refs = c["point_local_ids"]
                if not isinstance(refs, list) or not refs or any(not isinstance(r, str) for r in refs):
                    raise ValueError("invalid clock point references")
                if len(set(refs)) != len(refs) or not set(refs) <= point_ids or assigned.intersection(refs):
                    raise ValueError("dangling/conflicting clock point references")
                clocks.append(ClockConfig(c["clock_id"], c["local_id"], c["property"], tuple(refs)))
                clock_ids.add(c["clock_id"])
                clock_objects.add(c["local_id"])
                assigned.update(refs)
            if clocks and self.cov_enabled:
                raise ValueError("clock acquisition requires BACNET_COV_ENABLED=false")
        except (ValueError, TypeError, KeyError) as exc:
            raise ConfigError(f"BACNET_CLOCK_CONFIG_FILE: {exc}") from None
        self.points, self.clocks, self.clock_revision = points, clocks, revision

    def __post_init__(self) -> None:
        if self.poll_interval <= 0:
            raise ConfigError(f"BACNET_POLL_INTERVAL must be positive, got {self.poll_interval}")
        if self.rpm_chunk_size < 1:
            raise ConfigError(f"BACNET_RPM_CHUNK_SIZE must be >= 1, got {self.rpm_chunk_size}")
        if self.read_timeout <= 0:
            raise ConfigError(f"BACNET_READ_TIMEOUT must be positive, got {self.read_timeout}")
        if not 1 <= self.default_write_priority <= 16:
            raise ConfigError(f"BACNET_DEFAULT_WRITE_PRIORITY must be 1–16, got {self.default_write_priority}")
        if self.write_timeout <= 0:
            raise ConfigError(f"BACNET_WRITE_TIMEOUT must be positive, got {self.write_timeout}")
        if self.devices:
            seen = set()
            for pt in self.points:
                if pt.release_of:
                    continue
                device = self.device_of(pt.device_ref)
                if device is None:
                    raise ConfigError(f"point {pt.local_id!r}: device_ref {pt.device_ref!r} is not in BACNET_DEVICES")
                if (device, pt.local_id) in seen:
                    raise ConfigError(f"point {pt.local_id!r} is listed twice for Device {device}")
                seen.add((device, pt.local_id))

    @classmethod
    def from_env(cls) -> "Config":
        """Build a Config from the environment, failing fast with a named error.

        Every required variable and per-point parse error raises ConfigError with
        a one-line, operator-facing message identifying the offender; main catches
        it and exits non-zero without a traceback. Mirrors the MQTT connector's
        startup validation.
        """
        raw_devices = os.environ.get("BACNET_DEVICES", "")
        devices = _parse_devices(raw_devices, os.environ.get("BACNET_LOCAL_ADDRESS", "")) if raw_devices else {}
        if devices:
            for key in ("BACNET_ADDRESS", "BACNET_DEVICE_ID", "BACNET_CLOCK_CONFIG_FILE"):
                if os.environ.get(key):
                    raise ConfigError(f"BACNET_DEVICES cannot be combined with {key}")
        cfg = cls(
            connector_id=_require("CONNECTOR_ID"),
            nats_url=os.environ.get("NATS_URL", "nats://localhost:4222"),
            bacnet_address="" if devices else _require("BACNET_ADDRESS"),
            bacnet_device_id=-1 if devices else _require_int("BACNET_DEVICE_ID"),
            devices=devices,
            points=_load_points(),
            poll_interval=_env_float("BACNET_POLL_INTERVAL", "60"),
            local_address=os.environ.get("BACNET_LOCAL_ADDRESS", "0.0.0.0"),
            rpm_chunk_size=_env_int("BACNET_RPM_CHUNK_SIZE", "20"),
            read_timeout=_env_float("BACNET_READ_TIMEOUT", "5"),
            cov_enabled=os.environ.get("BACNET_COV_ENABLED", "true").strip().lower()
            not in ("0", "false", "no"),
            default_write_priority=_env_int("BACNET_DEFAULT_WRITE_PRIORITY", "8"),
            write_timeout=_env_float("BACNET_WRITE_TIMEOUT", "10"),
            health_port=_env_int("HEALTH_PORT", "8080"),
        )
        path = os.environ.get("BACNET_CLOCK_CONFIG_FILE")
        if path:
            if "BACNET_POINTS" in os.environ or os.environ.get("BACNET_POINTS_FILE"):
                raise ConfigError("BACNET_CLOCK_CONFIG_FILE cannot be combined with BACNET_POINTS or BACNET_POINTS_FILE")
            try:
                with open(path, "rb") as f:
                    raw = f.read()
                    bundle = json.loads(raw)
            except (OSError, ValueError) as exc:
                raise ConfigError(f"BACNET_CLOCK_CONFIG_FILE: {exc}") from None
            cfg.apply_clock_bundle(bundle)
            cfg.native_hash = hashlib.sha256(raw).hexdigest()
        cfg.managed_session = os.environ.get("BACNET_MANAGED_SESSION", "")
        if cfg.managed_session and (not re.fullmatch(r"[0-9a-f]{32}", cfg.managed_session) or not path or cfg.cov_enabled):
            raise ConfigError("BACNET_MANAGED_SESSION requires a native bundle, 32 hex characters and poll-only mode")
        cfg.nats_auth_file = os.environ.get("NATS_AUTH_FILE", "")
        if cfg.managed_session:
            cfg.nats_auth_options()
        return cfg
