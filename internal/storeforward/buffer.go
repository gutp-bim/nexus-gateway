// Copyright 2026 nexus-gateway contributors
// SPDX-License-Identifier: Apache-2.0

package storeforward

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"
	_ "modernc.org/sqlite"

	pb "nexus-gateway/gen"
)

// StoredFrame pairs a sequence number with a TelemetryFrame read from the buffer.
type StoredFrame struct {
	Seq   int64
	Frame *pb.TelemetryFrame
}

// Buffer is a bounded SQLite ring buffer (ADR-0002).
// On overflow it drops the oldest rows. Cursor tracks the last acked seq.
type Buffer struct {
	db       *sql.DB
	capacity int

	mu     sync.Mutex
	drifts map[string]int64

	// writeMu serialises Write so rows stays exact. rows is the frames row
	// count: Write is the only path that inserts or deletes frames, so it is
	// counted once at Open and then maintained here instead of running
	// COUNT(*) — a full table walk — on every write (#227).
	writeMu sync.Mutex
	rows    int64

	// Store-and-forward observability counters (ADR-0002). Atomic: written from
	// the pump goroutine (written/evictedSent/lostUnsent) and the uplink Forwarder
	// goroutine (sent/checkpoints/sendErrors), read from the Admin API handler
	// goroutine.
	//
	// Capacity eviction is split at the cursor (#116): evicting a row the uplink
	// already acked is retention expiry — the steady state of a full ring buffer
	// and harmless — while evicting an un-acked row is real delivery loss. Kept
	// apart so an operator is not shown a six-figure "dropped" count for a gateway
	// that lost nothing.
	written     atomic.Int64
	evictedSent atomic.Int64
	lostUnsent  atomic.Int64
	writeErrors atomic.Int64
	// duplicates counts redelivered source messages the Pump skipped because their
	// stream sequence was already written (#186).
	duplicates  atomic.Int64
	sent        atomic.Int64
	accepted    atomic.Int64
	checkpoints atomic.Int64
	sendErrors  atomic.Int64

	// driftTotal is the running sum of per-point drift (accepted<sent shortfall,
	// ADR-0002), so designed loss is exposable as a single counter without summing
	// the per-point map on every scrape (#24). lastCheckpointUnix is the wall clock
	// of the most recent successful ack-checkpoint, feeding a staleness metric (#23).
	driftTotal         atomic.Int64
	lastCheckpointUnix atomic.Int64

	// notify is signaled (non-blocking, coalesced) after each successful Write so
	// the single uplink Forwarder can drain immediately instead of polling (#71).
	notify chan struct{}
}

// Open opens (or creates) a Buffer at the given file path with the given capacity.
//
// The pump (Write) and the uplink Forwarder (Advance) both write, so they
// contend for SQLite's single writer. To avoid SQLITE_BUSY 'database is locked'
// under high write rates (#109) we cap the pool at a single connection so all
// access is serialized at the Go layer instead of racing across connections,
// and set WAL + synchronous=NORMAL + busy_timeout on that connection (the
// timeout is a hedge in case the cap is ever raised). Pragmas are applied via
// Exec rather than a `file:` DSN so the raw path is honored verbatim (paths
// containing URI metacharacters like '#', '?', '%', or ':memory:' would be
// misparsed as a URI).
func Open(path string, capacity int) (*Buffer, error) {
	// A non-positive capacity makes every Write insert-then-evict in the same
	// transaction — 100% silent telemetry loss with a green process (#26).
	// Reject it here so a misconfiguration fails fast instead of dropping data.
	if capacity <= 0 {
		return nil, fmt.Errorf("storeforward: capacity must be positive, got %d", capacity)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	// One connection: the pump and Forwarder queue on it rather than colliding
	// on the SQLite writer lock. Set before any Exec so the pragmas below land
	// on the single connection the pool will reuse.
	db.SetMaxOpenConns(1)
	for _, pragma := range []string{
		`PRAGMA journal_mode=WAL`,
		`PRAGMA synchronous=NORMAL`,
		`PRAGMA busy_timeout=5000`,
	} {
		if _, err := db.Exec(pragma); err != nil {
			db.Close() //nolint:errcheck
			return nil, fmt.Errorf("sqlite %s: %w", pragma, err)
		}
	}
	if err := migrate(db); err != nil {
		db.Close() //nolint:errcheck
		return nil, err
	}
	b := &Buffer{db: db, capacity: capacity, drifts: make(map[string]int64), notify: make(chan struct{}, 1)}
	if err := db.QueryRow(`SELECT COUNT(*) FROM frames`).Scan(&b.rows); err != nil {
		db.Close() //nolint:errcheck
		return nil, fmt.Errorf("storeforward: count frames: %w", err)
	}
	// Seed the checkpoint clock to open time so the staleness metric measures
	// "seconds since boot" until the first real checkpoint, instead of reporting
	// epoch 0 (1970) and firing a spurious staleness alert on a fresh gateway that
	// has a backlog but has not yet completed its first ack-checkpoint (#23).
	b.lastCheckpointUnix.Store(time.Now().Unix())
	return b, nil
}

// WriteNotify returns a channel signaled (coalesced to one pending slot) after
// each successful Write. The single uplink consumer selects on it to drain
// promptly; missed signals are covered by the consumer's own backstop tick.
func (b *Buffer) WriteNotify() <-chan struct{} { return b.notify }

// Close closes the underlying database.
func (b *Buffer) Close() error {
	return b.db.Close()
}

// Write appends a frame. If the buffer is at capacity, the oldest row is deleted first.
func (b *Buffer) Write(f *pb.TelemetryFrame) error {
	wire, err := proto.Marshal(f)
	if err != nil {
		return fmt.Errorf("storeforward: marshal frame: %w", err)
	}
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	tx, err := b.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck

	// Attributes (unit / non-Good quality, EP-003) ride as a JSON column so
	// they survive the buffer round-trip; NULL when the frame carries none.
	var attrs any
	if len(f.Attributes) > 0 {
		encoded, err := json.Marshal(f.Attributes)
		if err != nil {
			return fmt.Errorf("storeforward: encode attributes: %w", err)
		}
		attrs = string(encoded)
	}
	_, err = tx.Exec(
		`INSERT INTO frames (gateway_id, point_id, value, timestamp, attributes, frame) VALUES (?, ?, ?, ?, ?, ?)`,
		f.GatewayId, f.PointId, f.GetValueNum(), f.Timestamp, attrs, wire,
	)
	if err != nil {
		return err
	}

	// Evict the oldest rows beyond capacity, splitting them at the cursor
	// (#116): rows at or below the cursor were already forwarded and acked, so
	// evicting them is retention expiry, while rows beyond it leave the gateway
	// undelivered. Both statements walk only the victim rows in primary-key
	// order — normally one row in the steady state of a full buffer — so a
	// write costs the same however many rows the buffer holds (#227).
	var evictedSent, lostUnsent, deleted int64
	if victims := b.rows + 1 - int64(b.capacity); victims > 0 {
		var acked int64
		if err := tx.QueryRow(`
			SELECT COUNT(*) FROM (SELECT seq FROM frames ORDER BY seq ASC LIMIT ?)
			WHERE seq <= COALESCE((SELECT seq FROM cursor WHERE id = 1), 0)`, victims,
		).Scan(&acked); err != nil {
			return err
		}
		res, err := tx.Exec(`DELETE FROM frames WHERE seq IN (SELECT seq FROM frames ORDER BY seq ASC LIMIT ?)`, victims)
		if err != nil {
			return err
		}
		if deleted, err = res.RowsAffected(); err != nil {
			return err
		}
		evictedSent = min(acked, deleted)
		lostUnsent = deleted - evictedSent
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	b.rows += 1 - deleted
	b.written.Add(1)
	if evictedSent > 0 {
		b.evictedSent.Add(evictedSent)
	}
	if lostUnsent > 0 {
		b.lostUnsent.Add(lostUnsent)
	}
	if b.notify != nil {
		select {
		case b.notify <- struct{}{}:
		default: // a signal is already pending; coalesce
		}
	}
	return nil
}

// RecordSent adds n to the count of frames acked-as-sent to Building OS.
func (b *Buffer) RecordSent(n int64) { b.sent.Add(n) }

// RecordAccepted adds n to the count of frames Building OS acknowledged as
// accepted (the cumulative StreamAck delta for a checkpoint). accepted <= sent;
// the shortfall is drift (#47 pipeline figures).
func (b *Buffer) RecordAccepted(n int64) { b.accepted.Add(n) }

// RecordCheckpoint counts one successful ack-checkpoint (ADR-0002) and stamps the
// checkpoint clock used by the staleness metric (#23).
func (b *Buffer) RecordCheckpoint() {
	b.checkpoints.Add(1)
	b.lastCheckpointUnix.Store(time.Now().Unix())
}

// RecordSendError counts one uplink send/checkpoint failure.
func (b *Buffer) RecordSendError() { b.sendErrors.Add(1) }

// Written returns the total frames successfully written to the buffer.
func (b *Buffer) Written() int64 { return b.written.Load() }

// Dropped returns the total frames evicted by drop-oldest at capacity (ADR-0002),
// the sum of EvictedSent and LostUnsent. It is dominated by the harmless half —
// a buffer that sits at capacity evicts an acked row on every write — so alert on
// LostUnsent instead (#116).
func (b *Buffer) Dropped() int64 { return b.evictedSent.Load() + b.lostUnsent.Load() }

// EvictedSent returns the frames evicted at capacity that the uplink had already
// acked (seq <= cursor): retention expiry of delivered rows, not data loss (#116).
func (b *Buffer) EvictedSent() int64 { return b.evictedSent.Load() }

// LostUnsent returns the frames evicted at capacity before the uplink acked them
// (seq > cursor): telemetry the gateway accepted and will never deliver, the one
// eviction figure that is real loss (#116).
func (b *Buffer) LostUnsent() int64 { return b.lostUnsent.Load() }

// RecordWriteError counts one frame that failed to persist (full disk / SQLite
// error). Distinct from Dropped (capacity eviction of already-written rows) — a
// write error means the frame never landed (#28).
func (b *Buffer) RecordWriteError() { b.writeErrors.Add(1) }

// WriteErrors returns the total frames lost to buffer write failures.
func (b *Buffer) WriteErrors() int64 { return b.writeErrors.Load() }

// RecordDuplicate counts one redelivered source message skipped by the Pump's
// idempotent write (#186).
func (b *Buffer) RecordDuplicate() { b.duplicates.Add(1) }

// Duplicates returns the total redelivered messages skipped instead of buffered.
func (b *Buffer) Duplicates() int64 { return b.duplicates.Load() }

// Capacity returns the buffer's configured ring-buffer capacity in frames, so a
// near-capacity health rule can compare it against Depth (#45).
func (b *Buffer) Capacity() int { return b.capacity }

// Sent returns the total frames acked-as-sent to Building OS.
func (b *Buffer) Sent() int64 { return b.sent.Load() }

// Accepted returns the total frames Building OS acknowledged as accepted.
func (b *Buffer) Accepted() int64 { return b.accepted.Load() }

// Checkpoints returns the total successful ack-checkpoints.
func (b *Buffer) Checkpoints() int64 { return b.checkpoints.Load() }

// SendErrors returns the total uplink send/checkpoint failures.
func (b *Buffer) SendErrors() int64 { return b.sendErrors.Load() }

// DriftTotal returns the running sum of per-point drift (frames Building OS
// rejected under best-effort semantics, ADR-0002).
func (b *Buffer) DriftTotal() int64 { return b.driftTotal.Load() }

// LastCheckpointUnix returns the wall-clock unix time of the most recent
// successful ack-checkpoint, or 0 if none has occurred yet.
func (b *Buffer) LastCheckpointUnix() int64 { return b.lastCheckpointUnix.Load() }

// ReadBatch returns up to limit frames with seq > afterSeq, in ascending order.
func (b *Buffer) ReadBatch(afterSeq int64, limit int) ([]StoredFrame, error) {
	rows, err := b.db.Query(
		`SELECT seq, gateway_id, point_id, value, timestamp, attributes, frame FROM frames WHERE seq > ? ORDER BY seq ASC LIMIT ?`,
		afterSeq, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var batch []StoredFrame
	for rows.Next() {
		var sf StoredFrame
		var legacyValue float64
		var attrs sql.NullString
		var wire []byte
		sf.Frame = &pb.TelemetryFrame{}
		if err := rows.Scan(&sf.Seq, &sf.Frame.GatewayId, &sf.Frame.PointId, &legacyValue, &sf.Frame.Timestamp, &attrs, &wire); err != nil {
			return nil, err
		}
		if len(wire) > 0 {
			if err := proto.Unmarshal(wire, sf.Frame); err != nil {
				return nil, fmt.Errorf("storeforward: unmarshal frame: %w", err)
			}
		} else {
			sf.Frame.Value = &pb.TelemetryFrame_ValueNum{ValueNum: legacyValue}
		}
		if len(wire) == 0 && attrs.Valid && attrs.String != "" {
			if err := json.Unmarshal([]byte(attrs.String), &sf.Frame.Attributes); err != nil {
				// A corrupt attributes blob must not wedge the whole uplink:
				// deliver the frame without its ancillary attributes.
				slog.Warn("storeforward: dropping unreadable frame attributes", "seq", sf.Seq, "err", err)
			}
		}
		batch = append(batch, sf)
	}
	return batch, rows.Err()
}

// Advance persists the cursor to seq. Future ReadBatch calls with afterSeq=cursor skip delivered frames.
func (b *Buffer) Advance(seq int64) error {
	_, err := b.db.Exec(`INSERT OR REPLACE INTO cursor (id, seq) VALUES (1, ?)`, seq)
	return err
}

// Cursor returns the current persisted cursor (last acked seq).
// Returns 0 for a fresh buffer (no cursor row yet). Logs a warning for any other error.
func (b *Buffer) Cursor() int64 {
	var seq int64
	err := b.db.QueryRow(`SELECT seq FROM cursor WHERE id = 1`).Scan(&seq)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		slog.Warn("storeforward: cursor read error", "err", err)
	}
	return seq
}

// Depth returns the un-forwarded backlog: frames with seq beyond the cursor.
// Rows are retained after ack (only dropped on capacity overflow), so a plain
// COUNT(*) would track written_total rather than the real send backlog (#109).
func (b *Buffer) Depth() int64 {
	var n int64
	if err := b.db.QueryRow(
		`SELECT COUNT(*) FROM frames WHERE seq > COALESCE((SELECT seq FROM cursor WHERE id = 1), 0)`,
	).Scan(&n); err != nil {
		slog.Warn("storeforward: depth query error", "err", err)
	}
	return n
}

// RecordDrift increments the in-memory drift counter for pointID by delta, and
// the running total for the aggregate counter series (#24).
func (b *Buffer) RecordDrift(pointID string, delta int64) {
	b.mu.Lock()
	b.drifts[pointID] += delta
	b.mu.Unlock()
	b.driftTotal.Add(delta)
}

// Drifts returns a snapshot of per-point_id drift counters.
func (b *Buffer) Drifts() map[string]int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]int64, len(b.drifts))
	for k, v := range b.drifts {
		out[k] = v
	}
	return out
}

// schemaVersion is the on-disk buffer schema this binary understands, tracked via
// SQLite's PRAGMA user_version (#29). Bump it and append a migration step below
// whenever the schema changes.
const schemaVersion = 3

// migrations[i] upgrades the schema from version i to version i+1. Each step must
// be idempotent (a re-run, or a pre-stamp v0 database whose tables already exist,
// must converge without data loss), so DDL uses IF NOT EXISTS. A future step that
// is multi-statement or mutates data must wrap its step+version-stamp in a single
// transaction, since migrate applies each step then stamps without an outer txn.
var migrations = []func(*sql.DB) error{
	// 0 -> 1: initial frames + cursor schema.
	func(db *sql.DB) error {
		_, err := db.Exec(`
			CREATE TABLE IF NOT EXISTS frames (
				seq        INTEGER PRIMARY KEY AUTOINCREMENT,
				gateway_id TEXT NOT NULL DEFAULT '',
				point_id   TEXT NOT NULL,
				value      REAL NOT NULL,
				timestamp  TEXT NOT NULL
			);
			CREATE TABLE IF NOT EXISTS cursor (
				id  INTEGER PRIMARY KEY CHECK (id = 1),
				seq INTEGER NOT NULL DEFAULT 0
			);
		`)
		return err
	},
	// 1 -> 2: attributes column (JSON map; NULL = none) so unit/quality survive
	// the buffer round-trip (EP-003 unification). ALTER..ADD COLUMN is not
	// idempotent in SQLite, so probe table_info first (a pre-stamp database
	// whose column already exists must converge).
	func(db *sql.DB) error {
		var n int
		if err := db.QueryRow(
			`SELECT COUNT(*) FROM pragma_table_info('frames') WHERE name = 'attributes'`,
		).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
		_, err := db.Exec(`ALTER TABLE frames ADD COLUMN attributes TEXT`)
		return err
	},
	// 2 -> 3: complete protobuf frame preserves oneof presence and typed values.
	func(db *sql.DB) error {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('frames') WHERE name = 'frame'`).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
		_, err := db.Exec(`ALTER TABLE frames ADD COLUMN frame BLOB`)
		return err
	},
}

// migrate brings the database schema up to schemaVersion by applying the ordered
// migration steps between its current PRAGMA user_version and schemaVersion. A
// database stamped newer than this binary understands fails fast, leaving the
// file untouched (safe-downgrade). A step is applied then its version stamped, so
// an interrupted upgrade re-runs the (idempotent) step on the next open.
func migrate(db *sql.DB) error {
	var current int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&current); err != nil {
		return fmt.Errorf("storeforward: read schema version: %w", err)
	}
	if current > schemaVersion {
		return fmt.Errorf("storeforward: database schema version %d is newer than this binary understands (%d); refusing to open", current, schemaVersion)
	}
	if len(migrations) < schemaVersion {
		// Developer error: schemaVersion was bumped without appending the step.
		return fmt.Errorf("storeforward: schemaVersion %d but only %d migration steps defined", schemaVersion, len(migrations))
	}
	for v := current; v < schemaVersion; v++ {
		if err := migrations[v](db); err != nil {
			return fmt.Errorf("storeforward: migration %d->%d: %w", v, v+1, err)
		}
		// PRAGMA user_version does not accept a bound parameter; the value is an
		// internal constant, never user input, so interpolation is safe.
		if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", v+1)); err != nil {
			return fmt.Errorf("storeforward: stamp schema version %d: %w", v+1, err)
		}
	}
	return nil
}
