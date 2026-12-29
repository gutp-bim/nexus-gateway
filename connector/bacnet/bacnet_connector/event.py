# Copyright 2026 nexus-gateway contributors
# SPDX-License-Identifier: Apache-2.0

"""Common Event formatting (ADR-0001)."""
from __future__ import annotations

import json
from dataclasses import asdict, dataclass
from datetime import datetime, timezone


def utc_now_rfc3339() -> str:
    """Current UTC time as RFC3339 with microseconds and a ``Z`` suffix.

    Second precision would collapse sub-second observations of the same point
    onto one timestamp (and so one downstream id), dropping data (#226).
    """
    return datetime.now(timezone.utc).isoformat(timespec="microseconds").replace("+00:00", "Z")


@dataclass
class CommonEvent:
    protocol: str
    connector_id: str
    local_id: str   # BACnet native address — never a resolved point_id
    device_ref: str
    value: float | str | bool
    unit: str
    quality: str    # "Good" | "Bad" | "Uncertain"
    timestamp: str  # RFC3339 UTC
    attributes: dict[str, str] | None = None


def make_event(
    connector_id: str,
    local_id: str,
    device_ref: str,
    value: float | str | bool,
    unit: str,
    quality: str,
    attributes: dict[str, str] | None = None,
    timestamp: str | None = None,
) -> bytes:
    evt = CommonEvent(
        protocol="bacnet",
        connector_id=connector_id,
        local_id=local_id,
        device_ref=device_ref,
        value=value,
        unit=unit,
        quality=quality,
        timestamp=timestamp or utc_now_rfc3339(),
        attributes=attributes,
    )
    body = asdict(evt)
    if attributes is None:
        del body["attributes"]
    return json.dumps(body).encode()


# The value was read but its status-flags could not be: quality is unverified.
STATUS_UNAVAILABLE = "status-unavailable"


# BACnet status-code to Common Event quality mapping.
def bacnet_quality(status: str | None) -> str:
    """Map a BACnet status-code or status-flags string to Common Event quality.

    status-unavailable and out-of-service fall through to
    Uncertain: an out-of-service value may be a manual substitute for the input.
    """
    if status is None:
        return "Good"
    s = status.lower()
    flags = set(s.split(";"))
    if "fault" in flags:
        return "Bad"
    if flags <= {"in-alarm", "overridden"}:
        return "Good"  # the value itself is still the device's own reading
    if "no-error" in s or s == "":
        return "Good"
    if "comm-failure" in s or "unreachable" in s or "timeout" in s:
        return "Bad"
    return "Uncertain"
