# Copyright 2026 nexus-gateway contributors
# SPDX-License-Identifier: Apache-2.0

"""Shape a command value for the target BACnet object's presentValue (#212).

Commands carry a float. bacpypes3 casts the value to the property's datatype
before sending, and that cast rejects a float for enumerated and unsigned
types (``BinaryPV(Real(1.0))`` raises an empty TypeError), so binary and
multistate writes never left the connector. Pure: no bacpypes3 import.
"""
from __future__ import annotations

import math

# presentValue datatype by object type (ASHRAE 135, clause 12).
_BINARY = {"binaryInput", "binaryOutput", "binaryValue"}  # BinaryPV
_MULTISTATE = {"multiStateInput", "multiStateOutput", "multiStateValue"}  # Unsigned, 1..n
_UNSIGNED = {"positiveIntegerValue"}  # Unsigned
_INTEGER = {"integerValue"}  # Integer


class WriteValueError(ValueError):
    """The value cannot be represented in the target object's datatype."""


def coerce_write_value(obj_id: str, value: float | None) -> float | int | None:
    """Return ``value`` as the Python type bacpypes3 can cast for ``obj_id``.

    ``None`` (release) passes through. Enumerated and unsigned types get an
    ``int``; everything else keeps the float, sent as Real as before.
    Raises WriteValueError for a value the datatype cannot hold.
    """
    if value is None:
        return None
    obj_type = obj_id.split(",", 1)[0]
    if isinstance(value, bool) or not isinstance(value, (int, float)) or not math.isfinite(value):
        raise WriteValueError(f"{obj_id}: value {value!r} is not a finite number")
    if obj_type in _BINARY:
        if value not in (0, 1):
            raise WriteValueError(f"{obj_id}: binary value must be 0 (inactive) or 1 (active), got {value!r}")
        return int(value)
    if obj_type in _MULTISTATE | _UNSIGNED | _INTEGER:
        if not float(value).is_integer():
            raise WriteValueError(f"{obj_id}: value must be an integer, got {value!r}")
        n = int(value)
        if obj_type in _MULTISTATE and n < 1:
            raise WriteValueError(f"{obj_id}: multistate value must be 1 or greater, got {value!r}")
        if obj_type in _UNSIGNED and n < 0:
            raise WriteValueError(f"{obj_id}: unsigned value must be 0 or greater, got {value!r}")
        return n
    return float(value)
