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
		{ConnectorID: "b1", Protocol: "bacnet", LocalID: "analogValue,1", PointID: "p1", DeviceRef: "101"},
		{ConnectorID: "b1", Protocol: "bacnet", LocalID: "analogValue,1", PointID: "p2", DeviceRef: "0101"},
		{ConnectorID: "b2", LocalID: "analogValue,1", PointID: "p3"},                  // another connector
		{ConnectorID: "b1", LocalID: "analogValue,1", PointID: "r1", ReleaseOf: "p1"}, // virtual
		{ConnectorID: "b1", PointID: "p4"},                                            // no address: never resolves, never collides
		{ConnectorID: "b1", PointID: "p5"},
		{LocalID: "x", PointID: "p6"},
		{LocalID: "x", PointID: "p7"},
	}
	unique, ambiguous := pointlist.SplitAmbiguous(entries, nil)
	require.NotNil(t, ambiguous)
	assert.Equal(t, entries[2:], unique)
	assert.Equal(t, []pointlist.AmbiguousAddress{
		{ConnectorID: "b1", LocalID: "analogValue,1", PointIDs: []string{"p1", "p2"}}}, ambiguous.Addresses)
	assert.Contains(t, ambiguous.Error(), `connector "b1" local_id "analogValue,1": p1, p2`)

	unique, ambiguous = pointlist.SplitAmbiguous(entries[1:], nil)
	assert.Nil(t, ambiguous)
	assert.Len(t, unique, 7)

	_, ambiguous = pointlist.SplitAmbiguous([]pointlist.Entry{entries[0], entries[0]}, nil)
	assert.Nil(t, ambiguous, "the same point listed twice is not ambiguous")
}

func TestSplitAmbiguous_KeepsTheCurrentOwner(t *testing.T) {
	a1 := pointlist.Entry{ConnectorID: "b1", LocalID: "a", PointID: "p1", Unit: "new"}
	a2 := pointlist.Entry{ConnectorID: "b1", LocalID: "a", PointID: "p2"}
	owned := func(id string) []pointlist.Entry {
		return []pointlist.Entry{{ConnectorID: "b1", LocalID: "a", PointID: id}}
	}
	unique, ambiguous := pointlist.SplitAmbiguous([]pointlist.Entry{a1, a2}, owned("p1"))
	require.NotNil(t, ambiguous)
	assert.Equal(t, []pointlist.Entry{a1}, unique)

	unique, ambiguous = pointlist.SplitAmbiguous([]pointlist.Entry{a1, a2}, owned("p0"))
	require.NotNil(t, ambiguous)
	assert.Empty(t, unique, "a former owner that no longer claims the address does not decide")
}

func bacnet(device, point string) pointlist.Entry {
	return pointlist.Entry{ConnectorID: "b1", Protocol: "bacnet", LocalID: "analogValue,1", PointID: point, DeviceRef: device}
}

func TestSplitAmbiguous_Devices(t *testing.T) {
	mqtt := func(device, point string) pointlist.Entry {
		e := bacnet(device, point)
		e.Protocol = "mqtt"
		return e
	}
	for name, tc := range map[string]struct {
		entries []pointlist.Entry
		held    [][]string
	}{
		"different devices":              {[]pointlist.Entry{bacnet("101", "p1"), bacnet("102", "p2")}, nil},
		"a conflict holds all":           {[]pointlist.Entry{bacnet("101", "p1"), bacnet("101", "p2"), bacnet("102", "p3")}, [][]string{{"p1", "p2", "p3"}}},
		"unknown device":                 {[]pointlist.Entry{bacnet("101", "p1"), bacnet("ahu-01", "p2")}, [][]string{{"p1", "p2"}}},
		"device_ref of another protocol": {[]pointlist.Entry{mqtt("101", "p1"), mqtt("102", "p2")}, [][]string{{"p1", "p2"}}},
	} {
		t.Run(name, func(t *testing.T) {
			_, ambiguous := pointlist.SplitAmbiguous(tc.entries, nil)
			var held [][]string
			if ambiguous != nil {
				for _, a := range ambiguous.Addresses {
					held = append(held, a.PointIDs)
				}
			}
			assert.Equal(t, tc.held, held)
		})
	}
}

func TestResolve_Devices(t *testing.T) {
	two := []pointlist.Entry{bacnet("101", "p1"), bacnet("102", "p2")}
	for _, tc := range []struct {
		name    string
		entries []pointlist.Entry
		event   string
		want    string // "" = must not resolve
	}{
		{"named device", two, "102", "p2"},
		{"device not in the list", two, "103", ""},
		{"no device, two candidates", two, "", ""},
		{"no device, one candidate", two[:1], "ahu-01", "p1"},
		{"wrong device, one candidate", two[:1], "102", ""},
		{"list without device", []pointlist.Entry{bacnet("ahu-01", "p1")}, "101", "p1"},
		{"instance beyond 22 bits is not a device", two[:1], "4194304", "p1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synced := pointlist.NewSynced(nil)
			synced.Update(tc.entries)
			for _, r := range []pointlist.Resolver{synced, pointlist.NewFixture(tc.entries)} {
				got, ok := r.Resolve("b1", "analogValue,1", tc.event)
				assert.Equal(t, tc.want, got)
				assert.Equal(t, tc.want != "", ok)
			}
		})
	}
}

// One sync loses p1's Device: both working points stay, on their known Devices.
func TestSplitAmbiguous_LostDeviceKeepsWorkingPoints(t *testing.T) {
	current := []pointlist.Entry{bacnet("101", "p1"), bacnet("102", "p2")}
	unique, ambiguous := pointlist.SplitAmbiguous([]pointlist.Entry{bacnet("", "p1"), bacnet("102", "p2"), bacnet("103", "p3")}, current)
	require.NotNil(t, ambiguous)
	require.Len(t, unique, 2)
	assert.Equal(t, "101", unique[0].DeviceRef)
	assert.Equal(t, "102", unique[1].DeviceRef)

	// With only p1 left, an event that names no Device might still be another Device's.
	unique, _ = pointlist.SplitAmbiguous([]pointlist.Entry{bacnet("101", "p1"), bacnet("103", "p2"), bacnet("101", "p3")}, current)
	r := pointlist.NewFixture(unique)
	pid, _ := r.Resolve("b1", "analogValue,1", "101")
	assert.Equal(t, "p1", pid)
	_, ok := r.Resolve("b1", "analogValue,1", "ahu-01")
	assert.False(t, ok)

	// A duplicate on the same Device does not silence events that name none.
	unique, _ = pointlist.SplitAmbiguous([]pointlist.Entry{bacnet("101", "p1"), bacnet("101", "p2")}, current[:1])
	pid, _ = pointlist.NewFixture(unique).Resolve("b1", "analogValue,1", "ahu-01")
	assert.Equal(t, "p1", pid)
}
