// Copyright 2026 nexus-gateway contributors
// SPDX-License-Identifier: Apache-2.0

package pointlist

import (
	"slices"
	"strconv"
	"strings"
)

// anyDevice marks an address whose BACnet Device is unknown, or a protocol whose
// local_id does not need one.
const anyDevice = -1

// deviceInstance reads a device_ref as a BACnet Device instance. Any other text says
// nothing about the Device (ADR-0012).
func deviceInstance(ref string) int {
	n, err := strconv.ParseUint(strings.TrimSpace(ref), 10, 32)
	if err != nil || n > 4194302 { // 4194303 is the wildcard
		return anyDevice
	}
	return int(n)
}

func (e Entry) device() int {
	if !strings.EqualFold(e.Protocol, protocolBACnet) {
		return anyDevice
	}
	return deviceInstance(e.DeviceRef)
}

// SameAddress reports whether two entries cannot be told apart by native address: a
// Device that is not known on both sides could be the same one (ADR-0012).
func SameAddress(a, b Entry) bool {
	return a.ConnectorID == b.ConnectorID && a.LocalID == b.LocalID &&
		(a.device() == b.device() || a.device() == anyDevice || b.device() == anyDevice)
}

type claim struct {
	device    int
	pointID   string
	contested bool
}

// addressIndex maps key(connector_id, local_id) to the points with that address.
type addressIndex map[string][]claim

func indexAddresses(entries []Entry) addressIndex {
	idx := make(addressIndex, len(entries))
	for _, e := range entries {
		if e.ReleaseOf != "" {
			continue
		}
		k, c := key(e.ConnectorID, e.LocalID), claim{e.device(), e.PointID, e.Contested}
		if !slices.Contains(idx[k], c) {
			idx[k] = append(idx[k], c)
		}
	}
	return idx
}

// resolve never guesses: it returns the point on the named Device, or, when the event
// or the entry does not name one, the point only if no other has the address.
func (idx addressIndex) resolve(connectorID, localID, deviceRef string) (string, bool) {
	claims := idx[key(connectorID, localID)]
	device := deviceInstance(deviceRef)
	var match []claim
	for _, c := range claims {
		if c.device == device && device != anyDevice {
			match = append(match, c)
		}
	}
	if len(match) == 0 {
		match = claims
	}
	if len(match) == 0 || hasSeveralPoints(match) {
		return "", false
	}
	for _, c := range match {
		if device == anyDevice && c.device != anyDevice && c.contested {
			continue
		}
		if device == anyDevice || c.device == anyDevice || c.device == device {
			return c.pointID, true
		}
	}
	return "", false
}

func hasSeveralPoints(claims []claim) bool {
	return slices.ContainsFunc(claims, func(c claim) bool { return c.pointID != claims[0].pointID })
}
