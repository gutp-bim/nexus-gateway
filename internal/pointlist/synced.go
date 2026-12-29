// Copyright 2026 nexus-gateway contributors
// SPDX-License-Identifier: Apache-2.0

package pointlist

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"unsafe"
)

// index is the immutable snapshot of the point list, swapped atomically on update.
type index struct {
	forward addressIndex
	reverse map[string]Entry // pointID → Entry
	entries []Entry
}

// SyncedResolver is a thread-safe, live-updatable resolver (ADR-0003).
// It implements the Resolver interface for the Normalizer and supports reverse
// lookups (point_id → Entry) for control dispatch.
type SyncedResolver struct {
	ptr unsafe.Pointer // *index, swapped atomically
	// notify is an optional channel signaled on each Update (for tests / sync loop).
	notify chan struct{}
}

// NewSynced creates an empty SyncedResolver. notify is optional — pass nil to skip.
func NewSynced(notify chan struct{}) *SyncedResolver {
	r := &SyncedResolver{notify: notify}
	r.storeIndex(&index{
		reverse: make(map[string]Entry),
	})
	return r
}

// Resolve implements the Resolver interface: native address → point_id.
func (r *SyncedResolver) Resolve(connectorID, localID, deviceRef string) (string, bool) {
	return r.loadIndex().forward.resolve(connectorID, localID, deviceRef)
}

// ResolveReverse maps a canonical point_id back to its full Entry (for control dispatch).
func (r *SyncedResolver) ResolveReverse(pointID string) (Entry, bool) {
	idx := r.loadIndex()
	e, ok := idx.reverse[pointID]
	return e, ok
}

// Update atomically replaces the entire point list.
// Safe to call concurrently with Resolve/ResolveReverse.
func (r *SyncedResolver) Update(entries []Entry) {
	newIdx := &index{
		forward: indexAddresses(entries),
		reverse: make(map[string]Entry, len(entries)),
		entries: make([]Entry, len(entries)),
	}
	copy(newIdx.entries, entries)
	for _, e := range entries {
		newIdx.reverse[e.PointID] = e
	}
	r.storeIndex(newIdx)
	if r.notify != nil {
		select {
		case r.notify <- struct{}{}:
		default:
		}
	}
}

// Snapshot returns a copy of the current entry list.
func (r *SyncedResolver) Snapshot() []Entry {
	idx := r.loadIndex()
	out := make([]Entry, len(idx.entries))
	copy(out, idx.entries)
	return out
}

// persisted is the snapshot file. Before ADR-0012 the file was the bare entry array.
type persisted struct {
	Version int     `json:"version"`
	Entries []Entry `json:"entries"`
}

// Persist writes the current snapshot to path as JSON.
func (r *SyncedResolver) Persist(path string) error {
	data, err := json.MarshalIndent(persisted{Version: 2, Entries: r.Snapshot()}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// Load reads a JSON snapshot from path and applies it.
// A missing file is silently ignored (fresh start). Any other error is returned.
func (r *SyncedResolver) Load(path string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var p persisted
	if bytes.HasPrefix(bytes.TrimSpace(data), []byte("[")) {
		if err := json.Unmarshal(data, &p.Entries); err != nil {
			return err
		}
		// In the old format a BACnet device_ref could be an equipment id, which must
		// not be read as a Device instance. Unknown is safe until the next sync.
		for i := range p.Entries {
			if strings.EqualFold(p.Entries[i].Protocol, protocolBACnet) {
				p.Entries[i].DeviceRef = ""
			}
		}
	} else if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	r.Update(p.Entries)
	return nil
}

func (r *SyncedResolver) loadIndex() *index {
	return (*index)(atomic.LoadPointer(&r.ptr))
}

func (r *SyncedResolver) storeIndex(idx *index) {
	atomic.StorePointer(&r.ptr, unsafe.Pointer(idx))
}

// ResolveControl resolves a command and its release target from the same snapshot.
// A missing target is returned as a zero Entry so dispatch can reject the relation.
func (r *SyncedResolver) ResolveControl(pointID string) (Entry, Entry, bool) {
	idx := r.loadIndex()
	entry, ok := idx.reverse[pointID]
	target := entry
	if entry.ReleaseOf != "" {
		target = idx.reverse[entry.ReleaseOf]
	}
	return entry, target, ok
}
