// Copyright 2026 nexus-gateway contributors
// SPDX-License-Identifier: Apache-2.0

package storeforward_test

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "nexus-gateway/gen"
	"nexus-gateway/internal/storeforward"
)

// prefilledBuffer opens a buffer of the given capacity whose frames table
// already holds rows rows (inserted with raw SQL so setup stays fast), with
// the cursor at acked.
func prefilledBuffer(tb testing.TB, capacity, rows, acked int) *storeforward.Buffer {
	tb.Helper()
	path := tb.TempDir() + "/sf.db"
	buf, err := storeforward.Open(path, capacity)
	require.NoError(tb, err)
	require.NoError(tb, buf.Close())

	db, err := sql.Open("sqlite", path)
	require.NoError(tb, err)
	_, err = db.Exec(`
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO frames (gateway_id, point_id, value, timestamp) SELECT 'gw', 'p', i, 't' FROM n`, rows)
	require.NoError(tb, err)
	_, err = db.Exec(`INSERT OR REPLACE INTO cursor (id, seq) VALUES (1, ?)`, acked)
	require.NoError(tb, err)
	require.NoError(tb, db.Close())

	buf, err = storeforward.Open(path, capacity)
	require.NoError(tb, err)
	tb.Cleanup(func() { buf.Close() }) //nolint:errcheck
	return buf
}

// BenchmarkWriteAtCapacity measures one Write on a full buffer, the steady
// state where every write evicts the oldest row. The cost must not grow with
// the number of rows held (#227).
func BenchmarkWriteAtCapacity(b *testing.B) {
	for _, capacity := range []int{1_000, 10_000, 100_000} {
		b.Run(fmt.Sprintf("rows=%d", capacity), func(b *testing.B) {
			buf := prefilledBuffer(b, capacity, capacity, capacity/2)
			frame := &pb.TelemetryFrame{GatewayId: "gw", PointId: "p", Value: num(1), Timestamp: "t"}
			b.ResetTimer()
			for b.Loop() {
				if err := buf.Write(frame); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// The row count is taken at Open, so a reopened buffer evicts from the rows it
// already holds. Lowering the capacity across a restart trims the excess on
// the next write, split at the cursor like any other eviction (#227, #116).
func TestBuffer_ReopenedBufferEvictsFromExistingRows(t *testing.T) {
	buf := prefilledBuffer(t, 5, 8, 2) // 8 rows held, capacity now 5, seq 1..2 acked

	require.NoError(t, buf.Write(&pb.TelemetryFrame{PointId: "new", Value: num(9), Timestamp: "t"}))

	assert.Equal(t, int64(2), buf.EvictedSent(), "seq 1-2 were acked")
	assert.Equal(t, int64(2), buf.LostUnsent(), "seq 3-4 were not")
	batch, err := buf.ReadBatch(0, 100)
	require.NoError(t, err)
	require.Len(t, batch, 5)
	assert.Equal(t, int64(5), batch[0].Seq, "the oldest rows went first")
	assert.Equal(t, "new", batch[4].Frame.PointId)

	// Steady state afterwards: exactly one eviction per write.
	require.NoError(t, buf.Write(&pb.TelemetryFrame{PointId: "new2", Value: num(10), Timestamp: "t"}))
	assert.Equal(t, int64(5), buf.Dropped())
	batch, err = buf.ReadBatch(0, 100)
	require.NoError(t, err)
	assert.Len(t, batch, 5)
}
