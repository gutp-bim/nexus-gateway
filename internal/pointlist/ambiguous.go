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
// that more than one point claims, or nil when there are none. A claimant that current
// (optional) already resolves such an address to keeps it, so that a bad row does not
// stop a working point; the other claimants are left out. Release points are virtual, and an
// entry without a connector id or local_id never resolves, so neither can collide.
// Points on different known BACnet Devices may share a local_id (ADR-0012).
func SplitAmbiguous(entries []Entry, current Resolver) ([]Entry, *AmbiguousError) {
	addressable := make([]Entry, 0, len(entries))
	for _, e := range entries {
		if e.ReleaseOf == "" && e.ConnectorID != "" && e.LocalID != "" {
			addressable = append(addressable, e)
		}
	}
	idx := indexAddresses(addressable)
	// rivals are the points an entry cannot be told apart from, itself included.
	rivals := func(e Entry) []string {
		if e.ReleaseOf != "" {
			return nil
		}
		claims := idx[key(e.ConnectorID, e.LocalID)]
		if len(claims) < 2 {
			return nil
		}
		anyUnknown := slices.ContainsFunc(claims, func(c claim) bool { return c.device == anyDevice })
		var ids []string
		for _, c := range claims {
			if (anyUnknown || c.device == e.device()) && !slices.Contains(ids, c.pointID) {
				ids = append(ids, c.pointID)
			}
		}
		if len(ids) < 2 {
			return nil
		}
		return ids
	}

	unique := make([]Entry, 0, len(entries))
	ambiguous := &AmbiguousError{}
	reported := map[string]bool{}
	for _, e := range entries {
		ids := rivals(e)
		if ids == nil {
			unique = append(unique, e)
			continue
		}
		if current != nil {
			if owner, ok := current.Resolve(e.ConnectorID, e.LocalID, e.DeviceRef); ok && owner == e.PointID {
				unique = append(unique, e)
			}
		}
		if k := key(e.ConnectorID, e.LocalID) + "\x00" + strings.Join(ids, "\x00"); !reported[k] {
			reported[k] = true
			ambiguous.Addresses = append(ambiguous.Addresses,
				AmbiguousAddress{ConnectorID: e.ConnectorID, LocalID: e.LocalID, PointIDs: ids})
		}
	}
	if len(ambiguous.Addresses) == 0 {
		return entries, nil
	}
	return unique, ambiguous
}
