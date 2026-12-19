# Copyright 2026 nexus-gateway contributors
# SPDX-License-Identifier: Apache-2.0

"""Tests for coerce_write_value (#212)."""
from __future__ import annotations

import math

import pytest

from bacnet_connector.write_value import WriteValueError, coerce_write_value


@pytest.mark.parametrize("obj_id,value,expected", [
    ("binaryOutput,1", 1.0, 1),
    ("binaryOutput,1", 0.0, 0),
    ("binaryValue,3", 1, 1),
    ("binaryInput,0", 0.0, 0),
    ("multiStateOutput,2", 3.0, 3),
    ("multiStateValue,2", 1.0, 1),
    ("positiveIntegerValue,1", 0.0, 0),
    ("integerValue,1", -4.0, -4),
    ("analogOutput,0", 21.5, 21.5),
    ("analogValue,0", 3, 3.0),
    ("binaryOutput,1", None, None),  # release
])
def test_coerces_to_datatype(obj_id, value, expected):
    out = coerce_write_value(obj_id, value)
    assert out == expected
    assert type(out) is type(expected)


@pytest.mark.parametrize("obj_id,value", [
    ("binaryOutput,1", 2.0),
    ("binaryOutput,1", 0.5),
    ("binaryOutput,1", -1.0),
    ("multiStateOutput,2", 0.0),
    ("multiStateOutput,2", 2.5),
    ("positiveIntegerValue,1", -1.0),
    ("integerValue,1", 1.5),
    ("analogOutput,0", math.nan),
    ("analogOutput,0", math.inf),
    ("binaryOutput,1", True),
])
def test_rejects_values_the_datatype_cannot_hold(obj_id, value):
    with pytest.raises(WriteValueError):
        coerce_write_value(obj_id, value)
