// Copyright 2026 nexus-gateway contributors
// SPDX-License-Identifier: Apache-2.0

package pointlist

// Entry maps one native address to one canonical PointID (ADR-0003).
type Entry struct {
	ReleaseOf     string `json:"release_of,omitempty"` // canonical target point_id; control-only virtual point
	ConnectorID   string `json:"connector_id"`
	Protocol      string `json:"protocol"`
	LocalID       string `json:"local_id"`
	PointID       string `json:"point_id"`
	Unit          string `json:"unit,omitempty"`
	Writable      bool   `json:"writable,omitempty"`
	DeviceRef     string `json:"device_ref,omitempty"`
	ControlSchema string `json:"control_schema,omitempty"`
	// Contested is set by SplitAmbiguous on a point it kept while a point on another
	// Device was left out: an event that names no Device might belong to that one.
	Contested bool `json:"contested,omitempty"`
}

// Resolver resolves a native address to a canonical point_id. deviceRef matters only
// for BACnet, whose local_id is unique per Device only (ADR-0012).
// This is the forward seam consumed by the Normalizer (ADR-0001).
type Resolver interface {
	Resolve(connectorID, localID, deviceRef string) (pointID string, ok bool)
}

// ReverseResolver maps a canonical point_id back to its full Entry.
// This is the reverse seam consumed by control dispatch (ADR-0004) — the mirror
// of the Normalizer's forward lookup over the same Point List.
type ReverseResolver interface {
	ResolveReverse(pointID string) (Entry, bool)
}

// Fixture is a static resolver backed by a slice — used for the walking skeleton
// and tests. The real sync-loop resolver (EP-006) satisfies the same interface.
type Fixture struct {
	index addressIndex
}

func NewFixture(entries []Entry) *Fixture {
	return &Fixture{index: indexAddresses(entries)}
}

func (f *Fixture) Resolve(connectorID, localID, deviceRef string) (string, bool) {
	return f.index.resolve(connectorID, localID, deviceRef)
}

func key(connectorID, localID string) string {
	return connectorID + "\x00" + localID
}
