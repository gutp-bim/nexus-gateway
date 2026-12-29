// Copyright 2026 nexus-gateway contributors
// SPDX-License-Identifier: Apache-2.0

package pointlist_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nexus-gateway/internal/pointlist"
)

func TestSplitAmbiguous(t *testing.T) {
	entries := []pointlist.Entry{
		{ConnectorID: "b1", LocalID: "analogValue,1", PointID: "p1", DeviceRef: "101"},
		{ConnectorID: "b1", LocalID: "analogValue,1", PointID: "p2", DeviceRef: "102"},
		{ConnectorID: "b2", LocalID: "analogValue,1", PointID: "p3"},                  // another connector
		{ConnectorID: "b1", LocalID: "analogValue,1", PointID: "r1", ReleaseOf: "p1"}, // virtual
		{ConnectorID: "b1", PointID: "p4"},                                            // no address: never resolves, never collides
		{ConnectorID: "b1", PointID: "p5"},
		{LocalID: "x", PointID: "p6"},
		{LocalID: "x", PointID: "p7"},
	}
	unique, ambiguous := pointlist.SplitAmbiguous(entries)
	require.NotNil(t, ambiguous)
	assert.Equal(t, entries[2:], unique)
	assert.Equal(t, []pointlist.AmbiguousAddress{
		{ConnectorID: "b1", LocalID: "analogValue,1", PointIDs: []string{"p1", "p2"}}}, ambiguous.Addresses)
	assert.Contains(t, ambiguous.Error(), `connector "b1" local_id "analogValue,1": p1, p2`)

	unique, ambiguous = pointlist.SplitAmbiguous(entries[1:])
	assert.Nil(t, ambiguous)
	assert.Len(t, unique, 7)

	_, ambiguous = pointlist.SplitAmbiguous([]pointlist.Entry{entries[0], entries[0]})
	assert.Nil(t, ambiguous, "the same point listed twice is not ambiguous")
}
