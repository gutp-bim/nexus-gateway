// Copyright 2026 nexus-gateway contributors
// SPDX-License-Identifier: Apache-2.0

package opcua

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nexus-gateway/connector/sdk"
)

// fakeClient is an in-memory Client.
type fakeClient struct {
	mu         sync.Mutex
	reads      map[string]Value
	readErr    error
	readCount  int
	onValue    func(string, Value)
	subscribed chan struct{}
	writes     []string
	writeErr   error
	writeDelay time.Duration
	connected  bool
}

func newFakeClient() *fakeClient {
	return &fakeClient{reads: map[string]Value{}, subscribed: make(chan struct{})}
}

func (f *fakeClient) Connect(context.Context) error { f.connected = true; return nil }
func (f *fakeClient) Connected() bool               { return f.connected }
func (f *fakeClient) Browse(context.Context, string) ([]BrowseRef, error) {
	return []BrowseRef{{NodeID: "ns=2;s=X", DisplayName: "X"}}, nil
}

func (f *fakeClient) Read(_ context.Context, ids []string) (map[string]Value, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readCount++
	if f.readErr != nil {
		return nil, f.readErr
	}
	out := map[string]Value{}
	for _, id := range ids {
		if v, ok := f.reads[id]; ok {
			out[id] = v
		}
	}
	return out, nil
}

func (f *fakeClient) Subscribe(_ context.Context, _ []string, onValue func(string, Value)) error {
	f.mu.Lock()
	f.onValue = onValue
	f.mu.Unlock()
	close(f.subscribed)
	return nil
}

func (f *fakeClient) record(op string, ctx context.Context) error {
	if f.writeDelay > 0 {
		select {
		case <-time.After(f.writeDelay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, op)
	return f.writeErr
}

func (f *fakeClient) Write(ctx context.Context, id string, v float64) error {
	return f.record(fmt.Sprintf("write %s=%v", id, v), ctx)
}

func (f *fakeClient) Call(ctx context.Context, obj, method string, v float64) error {
	return f.record(fmt.Sprintf("call %s.%s(%v)", obj, method, v), ctx)
}
func (f *fakeClient) Close(context.Context) error { f.connected = false; return nil }

func (f *fakeClient) writeLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.writes...)
}

// recorder collects published events.
type recorder struct {
	mu       sync.Mutex
	subjects []string
	events   []map[string]any
	err      error
}

func (r *recorder) publish(_ context.Context, subject string, data []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	var evt map[string]any
	if err := json.Unmarshal(data, &evt); err != nil {
		return err
	}
	r.subjects = append(r.subjects, subject)
	r.events = append(r.events, evt)
	return nil
}

func (r *recorder) snapshot() ([]string, []map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.subjects...), append([]map[string]any(nil), r.events...)
}

func testConfig(points ...PointConfig) Config {
	return Config{ConnectorID: "opcua-01", Endpoint: "opc.tcp://x", PollInterval: time.Hour, WriteTimeout: time.Second, Points: points}
}

// runUntilSubscribed starts Run and returns once the subscription exists.
func runUntilSubscribed(t *testing.T, c *Connector, f *fakeClient) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	select {
	case <-f.subscribed:
	case err := <-done:
		cancel()
		t.Fatalf("Run returned before subscribing: %v", err)
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("Run never subscribed")
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("Run did not stop")
		}
	})
	return cancel
}

func TestConnector_InitialPollPublishesOneEventPerPoint(t *testing.T) {
	f := newFakeClient()
	f.reads["ns=2;s=A"] = Value{Raw: 21.5, Quality: QualityGood}
	f.reads["ns=2;s=B"] = Value{Raw: true, Quality: QualityGood}
	f.reads["ns=2;s=C"] = Value{Raw: "auto", Quality: QualityGood}
	f.reads["ns=2;s=D"] = Value{Raw: int32(3), Quality: QualityUncertain}
	rec := &recorder{}
	c := New(testConfig(
		PointConfig{LocalID: "ns=2;s=A", DeviceRef: "ahu-01", Unit: "Cel"},
		PointConfig{LocalID: "ns=2;s=B", DeviceRef: "ahu-01"},
		PointConfig{LocalID: "ns=2;s=C", DeviceRef: "ahu-01"},
		PointConfig{LocalID: "ns=2;s=D", DeviceRef: "ahu-01"},
	), f, rec.publish)
	runUntilSubscribed(t, c, f)

	subjects, events := rec.snapshot()
	require.Len(t, events, 4)
	for _, s := range subjects {
		assert.Equal(t, "evt.opcua.opcua-01", s, "the NodeId never appears in the subject")
	}
	assert.Equal(t, map[string]any{
		"protocol": "opcua", "connector_id": "opcua-01", "local_id": "ns=2;s=A", "device_ref": "ahu-01",
		"value": 21.5, "unit": "Cel", "quality": "Good", "timestamp": events[0]["timestamp"],
	}, events[0])
	assert.Equal(t, true, events[1]["value"], "booleans stay booleans")
	assert.Equal(t, "auto", events[2]["value"], "strings stay strings")
	assert.Equal(t, 3.0, events[3]["value"])
	assert.Equal(t, "Uncertain", events[3]["quality"])
	ts, err := time.Parse(time.RFC3339Nano, events[0]["timestamp"].(string))
	require.NoError(t, err)
	assert.Regexp(t, `\.\d{6}Z$`, events[0]["timestamp"], "microsecond precision (#226)")
	assert.WithinDuration(t, time.Now(), ts, 5*time.Second)
}

func TestConnector_SkipsBadUnsupportedAndUnknown(t *testing.T) {
	f := newFakeClient()
	f.reads["ns=2;s=Bad"] = Value{Quality: QualityBad}
	f.reads["ns=2;s=Arr"] = Value{Raw: []float64{1, 2}, Quality: QualityGood}
	f.reads["ns=2;s=NaN"] = Value{Raw: nanValue(), Quality: QualityGood}
	rec := &recorder{}
	c := New(testConfig(PointConfig{LocalID: "ns=2;s=Bad"}, PointConfig{LocalID: "ns=2;s=Arr"}, PointConfig{LocalID: "ns=2;s=NaN"}), f, rec.publish)
	runUntilSubscribed(t, c, f)

	f.onValue("ns=2;s=NotConfigured", Value{Raw: 1.0, Quality: QualityGood})
	_, events := rec.snapshot()
	assert.Empty(t, events)
}

func nanValue() float64 { var z float64; return z / z }

func TestConnector_SubscriptionNotificationPublishes(t *testing.T) {
	f := newFakeClient()
	rec := &recorder{}
	c := New(testConfig(PointConfig{LocalID: "ns=2;s=A"}), f, rec.publish)
	runUntilSubscribed(t, c, f)

	f.onValue("ns=2;s=A", Value{Raw: float32(19.5), Quality: QualityGood})
	_, events := rec.snapshot()
	require.Len(t, events, 1)
	assert.Equal(t, 19.5, events[0]["value"])
}

func TestConnector_PeriodicRepollPublishesStaticValues(t *testing.T) {
	f := newFakeClient()
	f.reads["ns=2;s=A"] = Value{Raw: 1.0, Quality: QualityGood}
	rec := &recorder{}
	cfg := testConfig(PointConfig{LocalID: "ns=2;s=A"})
	cfg.PollInterval = 20 * time.Millisecond
	c := New(cfg, f, rec.publish)
	runUntilSubscribed(t, c, f)

	require.Eventually(t, func() bool { _, e := rec.snapshot(); return len(e) >= 3 }, 2*time.Second, 10*time.Millisecond,
		"the re-poll republishes unchanged values (#110)")
}

func TestConnector_PublishAndPollFailuresDoNotStopRun(t *testing.T) {
	f := newFakeClient()
	f.reads["ns=2;s=A"] = Value{Raw: 1.0, Quality: QualityGood}
	rec := &recorder{err: errors.New("jetstream down")}
	c := New(testConfig(PointConfig{LocalID: "ns=2;s=A"}), f, rec.publish)
	runUntilSubscribed(t, c, f)
	f.onValue("ns=2;s=A", Value{Raw: 2.0, Quality: QualityGood})

	assert.Equal(t, int64(2), metric(c, "opcua_publish_error_total"))
	assert.Equal(t, int64(0), metric(c, "opcua_published_total"))

	f.mu.Lock()
	f.readErr = errors.New("session lost")
	f.mu.Unlock()
	c.pollAll(context.Background())
	assert.Equal(t, int64(1), metric(c, "opcua_poll_error_total"))
}

func TestConnector_HealthFollowsSession(t *testing.T) {
	f := newFakeClient()
	c := New(testConfig(), f, (&recorder{}).publish)
	assert.False(t, c.Healthy())
	require.NoError(t, f.Connect(context.Background()))
	assert.True(t, c.Healthy())
}

func metric(c *Connector, name string) int64 {
	for _, m := range c.Metrics() {
		if m.Name == name {
			return m.Value
		}
	}
	return -1
}

// ── write commands ───────────────────────────────────────────────────────────

func command(controlID, localID string, value float64, extra string) []byte {
	return []byte(fmt.Sprintf(`{"control_id":%q,"local_id":%q,"device_ref":"ahu-01","value":%v,"priority":0%s}`, controlID, localID, value, extra))
}

func writableConfig() Config {
	return testConfig(
		PointConfig{LocalID: "ns=2;s=SP", Writable: true},
		PointConfig{LocalID: "ns=2;s=RO"},
		PointConfig{LocalID: "ns=2;s=Damper", Writable: true, MethodNodeID: "ns=2;s=SetDamper"},
	)
}

func TestWrite_Replies(t *testing.T) {
	for name, tc := range map[string]struct {
		data      []byte
		writeErr  error
		want      sdk.WriteReply
		wantWrite []string
	}{
		"ok":                {data: command("c1", "ns=2;s=SP", 22.5, ""), want: sdk.WriteReply{Success: true, Response: "ok"}, wantWrite: []string{"write ns=2;s=SP=22.5"}},
		"method point":      {data: command("c1", "ns=2;s=Damper", 1, ""), want: sdk.WriteReply{Success: true, Response: "ok"}, wantWrite: []string{"call ns=2;s=Damper.ns=2;s=SetDamper(1)"}},
		"unknown point":     {data: command("c1", "ns=2;s=Nope", 1, ""), want: sdk.WriteReply{Response: "not_writable"}},
		"read-only point":   {data: command("c1", "ns=2;s=RO", 1, ""), want: sdk.WriteReply{Response: "not_writable"}},
		"malformed":         {data: []byte("{not json"), want: sdk.WriteReply{Response: "bad_request"}},
		"no control id":     {data: []byte(`{"local_id":"ns=2;s=SP","value":1}`), want: sdk.WriteReply{Response: "bad_request"}},
		"release":           {data: command("c1", "ns=2;s=SP", 0, `,"release":true`), want: sdk.WriteReply{Response: "bad_request"}},
		"device error":      {data: command("c1", "ns=2;s=SP", 1, ""), writeErr: errors.New("Bad_NotWritable"), want: sdk.WriteReply{Response: "device_error: Bad_NotWritable"}, wantWrite: []string{"write ns=2;s=SP=1"}},
		"unencodable value": {data: command("c1", "ns=2;s=SP", 2, ""), writeErr: fmt.Errorf("ns=2;s=SP: %w", ErrBadValue), want: sdk.WriteReply{Response: "bad_request"}, wantWrite: []string{"write ns=2;s=SP=2"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeClient()
			f.writeErr = tc.writeErr
			c := New(writableConfig(), f, (&recorder{}).publish)
			assert.Equal(t, tc.want, c.execute(context.Background(), tc.data))
			assert.Equal(t, tc.wantWrite, f.writeLog())
		})
	}
}

func TestWrite_TimeoutRepliesTimeout(t *testing.T) {
	f := newFakeClient()
	f.writeDelay = time.Second
	cfg := writableConfig()
	cfg.WriteTimeout = 20 * time.Millisecond
	c := New(cfg, f, (&recorder{}).publish)
	assert.Equal(t, sdk.WriteReply{Response: "timeout"}, c.execute(context.Background(), command("c1", "ns=2;s=SP", 1, "")))
}

func TestWrite_DuplicateControlIDWritesOnce(t *testing.T) {
	f := newFakeClient()
	c := New(writableConfig(), f, (&recorder{}).publish)
	first := c.execute(context.Background(), command("c1", "ns=2;s=SP", 1, ""))
	second := c.execute(context.Background(), command("c1", "ns=2;s=SP", 1, ""))
	assert.Equal(t, first, second, "the cached reply is returned")
	assert.Len(t, f.writeLog(), 1)
}

func TestWrite_ConcurrentDuplicatesAreInFlightAndWriteOnce(t *testing.T) {
	f := newFakeClient()
	f.writeDelay = 100 * time.Millisecond
	c := New(writableConfig(), f, (&recorder{}).publish)

	const n = 8
	replies := make([]sdk.WriteReply, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			replies[i] = c.execute(context.Background(), command("c1", "ns=2;s=SP", 1, ""))
		}()
	}
	wg.Wait()
	var ok, inFlight int
	for _, r := range replies {
		switch r.Response {
		case "ok":
			ok++
		case "in_flight":
			inFlight++
		}
	}
	assert.Equal(t, 1, ok)
	assert.Equal(t, n-1, inFlight)
	assert.Len(t, f.writeLog(), 1)
}

func TestWrite_SubjectsCarryNoNodeID(t *testing.T) {
	c := New(writableConfig(), newFakeClient(), (&recorder{}).publish)
	assert.Equal(t, "cmd.opcua.opcua-01", c.CommandSubject())
	assert.False(t, strings.Contains(c.CommandSubject(), "ns="))
}
