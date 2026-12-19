// Copyright 2026 nexus-gateway contributors
// SPDX-License-Identifier: Apache-2.0

package opcua

import (
	"context"
	"errors"
)

// Common Event quality labels (docs/connector-spec.md).
const (
	QualityGood      = "Good"
	QualityUncertain = "Uncertain"
	QualityBad       = "Bad"
)

// Value is one node reading: the raw scalar and its quality.
type Value struct {
	Raw     any
	Quality string
}

// BrowseRef is one reference returned by Browse.
type BrowseRef struct {
	NodeID      string
	DisplayName string
}

// ErrBadValue marks a write value the target node's datatype cannot hold.
// The write handler replies bad_request for it rather than device_error.
var ErrBadValue = errors.New("value cannot be represented in the node's datatype")

// Client is the OPC-UA surface the connector needs. It isolates gopcua from
// the connector logic so that can be tested with a fake.
type Client interface {
	// Connect opens the session. Health follows the session state afterwards.
	Connect(ctx context.Context) error
	// Connected reports whether the session is currently active.
	Connected() bool
	// Browse lists the hierarchical children (objects and variables) of root.
	Browse(ctx context.Context, root string) ([]BrowseRef, error)
	// Read reads the Value attribute of each node, keyed by node id.
	Read(ctx context.Context, nodeIDs []string) (map[string]Value, error)
	// Subscribe monitors the nodes' values and calls onValue for every change
	// until ctx is cancelled. It returns once the monitored items are created;
	// per-node failures are logged, not returned.
	Subscribe(ctx context.Context, nodeIDs []string, onValue func(nodeID string, v Value)) error
	// Write writes value to the node's Value attribute, converted to the
	// node's datatype. Returns an error wrapping ErrBadValue when it cannot be.
	Write(ctx context.Context, nodeID string, value float64) error
	// Call calls method on object with value as its single argument.
	Call(ctx context.Context, objectID, methodID string, value float64) error
	// Close closes the session.
	Close(ctx context.Context) error
}
