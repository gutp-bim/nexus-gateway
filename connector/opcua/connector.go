// Copyright 2026 nexus-gateway contributors
// SPDX-License-Identifier: Apache-2.0

package opcua

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"

	"nexus-gateway/connector/sdk"
	"nexus-gateway/internal/common"
)

// dedupCapacity bounds the control_id idempotency cache (ADR-0004).
const dedupCapacity = 1000

// timestampLayout is RFC3339 UTC with microseconds, as the BACnet connector
// and the gateway use (#226).
const timestampLayout = "2006-01-02T15:04:05.000000Z07:00"

// Publisher publishes one Common Event; jetstream.JetStream satisfies it via
// PublishFunc in production.
type Publisher func(ctx context.Context, subject string, data []byte) error

// Connector reads the configured nodes and publishes them as Common Events.
type Connector struct {
	cfg     Config
	client  Client
	publish Publisher
	subject string
	points  map[string]PointConfig
	nodeIDs []string
	dedup   *sdk.CommandDedup

	published     atomic.Int64
	publishErrors atomic.Int64
	pollErrors    atomic.Int64
	writes        atomic.Int64
	writeErrors   atomic.Int64
}

// New returns a connector for cfg that reads through client and publishes
// through publish.
func New(cfg Config, client Client, publish Publisher) *Connector {
	c := &Connector{
		cfg:     cfg,
		client:  client,
		publish: publish,
		subject: "evt.opcua." + cfg.ConnectorID,
		points:  make(map[string]PointConfig, len(cfg.Points)),
		dedup:   sdk.NewCommandDedup(dedupCapacity),
	}
	for _, p := range cfg.Points {
		c.points[p.LocalID] = p
		c.nodeIDs = append(c.nodeIDs, p.LocalID)
	}
	return c
}

// CommandSubject is the NATS subject write commands arrive on.
func (c *Connector) CommandSubject() string { return "cmd.opcua." + c.cfg.ConnectorID }

// Healthy reports whether the OPC-UA session is active.
func (c *Connector) Healthy() bool { return c.client.Connected() }

// Metrics returns the connector counters for /metrics.
func (c *Connector) Metrics() []sdk.Metric {
	return []sdk.Metric{
		{Name: "opcua_published_total", Type: "counter", Help: "Common Events published to JetStream.", Value: c.published.Load()},
		{Name: "opcua_publish_error_total", Type: "counter", Help: "JetStream publish failures.", Value: c.publishErrors.Load()},
		{Name: "opcua_poll_error_total", Type: "counter", Help: "Periodic reads that failed as a whole.", Value: c.pollErrors.Load()},
		{Name: "opcua_write_total", Type: "counter", Help: "Write commands executed successfully.", Value: c.writes.Load()},
		{Name: "opcua_write_error_total", Type: "counter", Help: "Write commands that failed (bad_request, timeout or device_error).", Value: c.writeErrors.Load()},
	}
}

// Run connects, publishes an initial read, subscribes to value changes, and
// re-reads every PollInterval as a freshness floor (#110) until ctx ends.
// A failed initial connection is returned so the process exits and the
// container restarts, as the Java connector did.
func (c *Connector) Run(ctx context.Context) error {
	slog.Info("opcua: connector starting", "endpoint", c.cfg.Endpoint, "points", len(c.nodeIDs))
	if err := c.client.Connect(ctx); err != nil {
		return err
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := c.client.Close(cctx); err != nil {
			slog.Warn("opcua: close failed", "err", err)
		}
		slog.Info("opcua: connector stopped")
	}()

	// Log the Objects folder to help authoring the Point List.
	if refs, err := c.client.Browse(ctx, "i=85"); err != nil {
		slog.Warn("opcua: browse failed (non-fatal)", "err", err)
	} else {
		slog.Info("opcua: browse found nodes under Objects", "count", len(refs))
		for _, r := range refs {
			slog.Info("opcua: browse", "node", r.NodeID, "name", r.DisplayName)
		}
	}

	c.pollAll(ctx)
	if len(c.nodeIDs) > 0 {
		if err := c.client.Subscribe(ctx, c.nodeIDs, func(nodeID string, v Value) { c.onValue(ctx, nodeID, v) }); err != nil {
			return err
		}
	}
	slog.Info("opcua: subscribed", "points", len(c.nodeIDs), "repoll", c.cfg.PollInterval)

	ticker := time.NewTicker(c.cfg.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			c.pollAll(ctx)
		}
	}
}

func (c *Connector) pollAll(ctx context.Context) {
	if len(c.nodeIDs) == 0 {
		return
	}
	values, err := c.client.Read(ctx, c.nodeIDs)
	if err != nil {
		if ctx.Err() == nil {
			c.pollErrors.Add(1)
			slog.Warn("opcua: poll failed", "err", err)
		}
		return
	}
	// Publish in configured order so a poll's events are deterministic.
	for _, id := range c.nodeIDs {
		if v, ok := values[id]; ok {
			c.onValue(ctx, id, v)
		}
	}
}

func (c *Connector) onValue(ctx context.Context, nodeID string, v Value) {
	p, ok := c.points[nodeID]
	if !ok {
		return
	}
	value, ok := telemetryValue(v)
	if !ok {
		slog.Debug("opcua: skipping value without a telemetry scalar", "node", nodeID, "quality", v.Quality)
		return
	}
	data, err := json.Marshal(common.Event{
		Protocol:    "opcua",
		ConnectorID: c.cfg.ConnectorID,
		LocalID:     p.LocalID,
		DeviceRef:   p.DeviceRef,
		Value:       value,
		Unit:        p.Unit,
		Quality:     v.Quality,
		Timestamp:   time.Now().UTC().Format(timestampLayout),
	})
	if err != nil {
		slog.Warn("opcua: encode event failed", "node", nodeID, "err", err)
		return
	}
	if err := c.publish(ctx, c.subject, data); err != nil {
		if ctx.Err() == nil {
			c.publishErrors.Add(1)
			slog.Warn("opcua: publish failed", "node", nodeID, "err", err)
		}
		return
	}
	c.published.Add(1)
}

// telemetryValue keeps booleans and strings native and numbers as finite
// floats. Bad readings, and values of any other type, are not published.
func telemetryValue(v Value) (common.Value, bool) {
	if v.Quality == QualityBad {
		return common.Value{}, false
	}
	switch x := v.Raw.(type) {
	case bool:
		return common.BoolValue(x), true
	case string:
		return common.StringValue(x), true
	}
	f, ok := toFloat(v.Raw)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
		return common.Value{}, false
	}
	return common.NumberValue(f), true
}

func toFloat(raw any) (float64, bool) {
	switch x := raw.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int8:
		return float64(x), true
	case uint8:
		return float64(x), true
	case int16:
		return float64(x), true
	case uint16:
		return float64(x), true
	case int32:
		return float64(x), true
	case uint32:
		return float64(x), true
	case int64:
		return float64(x), true
	case uint64:
		return float64(x), true
	}
	return 0, false
}

// HandleCommand executes one write command and replies on msg.Reply. Run it
// on its own goroutine so a slow write does not hold up the others; a
// duplicate control_id that arrives meanwhile is answered in_flight.
func (c *Connector) HandleCommand(ctx context.Context, msg *nats.Msg) {
	reply := c.execute(ctx, msg.Data)
	if msg.Reply == "" {
		return
	}
	data, _ := json.Marshal(reply)
	if err := msg.Respond(data); err != nil {
		slog.Warn("opcua: write reply failed", "err", err)
	}
}

func (c *Connector) execute(ctx context.Context, data []byte) sdk.WriteReply {
	var req sdk.WriteRequest
	if err := json.Unmarshal(data, &req); err != nil || req.ControlID == "" {
		slog.Warn("opcua: unparseable write command", "err", err)
		c.writeErrors.Add(1)
		return sdk.WriteReply{Success: false, Response: "bad_request"}
	}
	// Release (BACnet Null relinquish) has no OPC-UA equivalent (#208).
	if req.Release {
		c.writeErrors.Add(1)
		return sdk.WriteReply{Success: false, Response: "bad_request"}
	}

	proceed, cached := c.dedup.TryReserve(req.ControlID)
	if !proceed {
		if cached == nil {
			return sdk.WriteReply{Success: false, Response: "in_flight"}
		}
		return *cached
	}
	reply := c.write(ctx, req)
	c.dedup.Complete(req.ControlID, reply)
	if reply.Success {
		c.writes.Add(1)
	} else {
		c.writeErrors.Add(1)
	}
	return reply
}

func (c *Connector) write(ctx context.Context, req sdk.WriteRequest) sdk.WriteReply {
	p, ok := c.points[req.LocalID]
	if !ok || !p.Writable {
		return sdk.WriteReply{Success: false, Response: "not_writable"}
	}
	wctx, cancel := context.WithTimeout(ctx, c.cfg.WriteTimeout)
	defer cancel()

	var err error
	if p.MethodNodeID != "" {
		err = c.client.Call(wctx, req.LocalID, p.MethodNodeID, req.Value)
	} else {
		err = c.client.Write(wctx, req.LocalID, req.Value)
	}
	switch {
	case err == nil:
		slog.Info("opcua: wrote", "node", req.LocalID, "value", req.Value, "control_id", req.ControlID)
		return sdk.WriteReply{Success: true, Response: "ok"}
	case errors.Is(err, ErrBadValue):
		slog.Warn("opcua: rejected write", "control_id", req.ControlID, "err", err)
		return sdk.WriteReply{Success: false, Response: "bad_request"}
	case errors.Is(err, context.DeadlineExceeded) || wctx.Err() == context.DeadlineExceeded:
		slog.Warn("opcua: write timed out", "node", req.LocalID, "control_id", req.ControlID)
		return sdk.WriteReply{Success: false, Response: "timeout"}
	default:
		slog.Warn("opcua: write device error", "node", req.LocalID, "err", err)
		return sdk.WriteReply{Success: false, Response: "device_error: " + err.Error()}
	}
}
