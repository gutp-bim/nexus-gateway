// Copyright 2026 nexus-gateway contributors
// SPDX-License-Identifier: Apache-2.0

package pointlist

import (
	"fmt"
	"slices"
	"strings"
)

// AmbiguousError reports native addresses that more than one point claims (#209).
// Resolving one would file telemetry under the wrong point, or send a command to
// the wrong device.
type AmbiguousError struct {
	Addresses []AmbiguousAddress // in list order
}

// AmbiguousAddress is one native address and the points that claim it.
type AmbiguousAddress struct {
	ConnectorID string
	LocalID     string
	PointIDs    []string
}

func (e *AmbiguousError) Error() string {
	const shown = 5
	var b strings.Builder
	fmt.Fprintf(&b, "pointlist: %d native address(es) are claimed by more than one point", len(e.Addresses))
	for i, a := range e.Addresses {
		if i == shown {
			fmt.Fprintf(&b, "; and %d more", len(e.Addresses)-shown)
			break
		}
		fmt.Fprintf(&b, "; connector %q local_id %q: %s", a.ConnectorID, a.LocalID, strings.Join(a.PointIDs, ", "))
	}
	return b.String()
}

// SplitAmbiguous returns the usable entries, and an error naming the native addresses
// that more than one point claims, or nil when there are none. Points on different known
// BACnet Devices may share a local_id (ADR-0012). Release points are virtual, and an
// entry without a connector id or local_id never resolves, so neither can collide.
//
// All points with a conflicting local_id are left out, also those on other Devices: an
// event that names no Device would otherwise resolve to whichever remained. Points that
// current (optional, itself unambiguous) already has at the address stay, so that a bad
// row does not stop a working point.
func SplitAmbiguous(entries, current []Entry) ([]Entry, *AmbiguousError) {
	groups := map[string][]Entry{}
	addressable := func(e Entry) bool { return e.ReleaseOf == "" && e.ConnectorID != "" && e.LocalID != "" }
	for _, e := range entries {
		if addressable(e) {
			k := key(e.ConnectorID, e.LocalID)
			groups[k] = append(groups[k], e)
		}
	}
	conflicts := map[string]bool{}
	for k, group := range groups {
		for i, a := range group {
			if slices.ContainsFunc(group[:i], func(b Entry) bool { return a.PointID != b.PointID && SameAddress(a, b) }) {
				conflicts[k] = true
				break
			}
		}
	}
	if len(conflicts) == 0 {
		return entries, nil
	}

	previous := make(map[string]Entry, len(current))
	for _, e := range current {
		previous[e.PointID] = e
	}
	unique := make([]Entry, 0, len(entries))
	ambiguous := &AmbiguousError{}
	reported := map[string]bool{}
	for _, e := range entries {
		k := key(e.ConnectorID, e.LocalID)
		if !addressable(e) || !conflicts[k] {
			unique = append(unique, e)
			continue
		}
		if old, ok := previous[e.PointID]; ok && addressable(old) && SameAddress(e, old) {
			if e.device() == anyDevice {
				e.DeviceRef = old.DeviceRef // a Device that went missing must not widen the address
			}
			e.Contested = slices.ContainsFunc(groups[k], func(c Entry) bool { return !SameAddress(e, c) })
			unique = append(unique, e)
		}
		if !reported[k] {
			reported[k] = true
			a := AmbiguousAddress{ConnectorID: e.ConnectorID, LocalID: e.LocalID}
			for _, claimant := range groups[k] {
				if !slices.Contains(a.PointIDs, claimant.PointID) {
					a.PointIDs = append(a.PointIDs, claimant.PointID)
				}
			}
			ambiguous.Addresses = append(ambiguous.Addresses, a)
		}
	}
	return unique, ambiguous
}
