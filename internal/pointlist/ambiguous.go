// Copyright 2026 nexus-gateway contributors
// SPDX-License-Identifier: Apache-2.0

package pointlist

import (
	"fmt"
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
func SplitAmbiguous(entries []Entry, current Resolver) ([]Entry, *AmbiguousError) {
	claims := make(map[string][]string, len(entries))
	addressable := func(e Entry) bool { return e.ReleaseOf == "" && e.ConnectorID != "" && e.LocalID != "" }
	claimed := func(ids []string, id string) bool {
		for _, v := range ids {
			if v == id {
				return true
			}
		}
		return false
	}
	conflicts := false
	for _, e := range entries {
		if !addressable(e) {
			continue
		}
		k := key(e.ConnectorID, e.LocalID)
		if !claimed(claims[k], e.PointID) {
			claims[k] = append(claims[k], e.PointID)
			conflicts = conflicts || len(claims[k]) > 1
		}
	}
	if !conflicts {
		return entries, nil
	}

	unique := make([]Entry, 0, len(entries))
	ambiguous := &AmbiguousError{}
	reported := map[string]bool{}
	for _, e := range entries {
		k := key(e.ConnectorID, e.LocalID)
		if !addressable(e) || len(claims[k]) == 1 {
			unique = append(unique, e)
			continue
		}
		if current != nil {
			if owner, ok := current.Resolve(e.ConnectorID, e.LocalID); ok && owner == e.PointID {
				unique = append(unique, e)
			}
		}
		if !reported[k] {
			reported[k] = true
			ambiguous.Addresses = append(ambiguous.Addresses,
				AmbiguousAddress{ConnectorID: e.ConnectorID, LocalID: e.LocalID, PointIDs: claims[k]})
		}
	}
	return unique, ambiguous
}
