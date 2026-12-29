// Copyright 2026 nexus-gateway contributors
// SPDX-License-Identifier: Apache-2.0

package mqtt_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pahoClient "github.com/eclipse/paho.golang/paho"
	natssrv "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mqttconn "nexus-gateway/connector/mqtt"
	"nexus-gateway/connector/sdk"
	"nexus-gateway/internal/common"
	"nexus-gateway/internal/testbroker"
)

func eventNumber(t *testing.T, evt common.Event) float64 {
	t.Helper()
	value, ok := evt.Value.Number()
	require.True(t, ok, "event value must be numeric")
	return value
}

// TestMQTT_NumericPayload: plain float payload → Common Event on NATS.
func TestMQTT_NumericPayload(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	brokerAddr := startBroker(t)
	nc, js := startNATS(t)

	conn := mqttconn.New(mqttconn.Config{
		ConnectorID:   "mqtt-01",
		BrokerURL:     "mqtt://" + brokerAddr,
		ClientID:      "nexus-gw-num",
		KeepAlive:     30,
		SessionExpiry: 60,
		Points: []mqttconn.PointConfig{
			{Topic: "sensors/temp", DeviceRef: "dev:ahu-01", Unit: "Cel"},
		},
	}, nc, js)
	go conn.Run(ctx)
	require.NoError(t, conn.AwaitReady(ctx))

	publishMQTT(t, brokerAddr, "sensors/temp", []byte("22.5"))

	evt := consumeOneEvent(t, ctx, js, "evt.mqtt.mqtt-01")
	assert.Equal(t, "mqtt", evt.Protocol)
	assert.Equal(t, "mqtt-01", evt.ConnectorID)
	assert.Equal(t, "sensors/temp", evt.LocalID)
	assert.InDelta(t, 22.5, eventNumber(t, evt), 0.001)
	assert.Equal(t, "Cel", evt.Unit)
	assert.Equal(t, "Good", evt.Quality)
}

// TestMQTT_JSONPayload: {"value": N} JSON payload → Common Event.
func TestMQTT_JSONPayload(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	brokerAddr := startBroker(t)
	nc, js := startNATS(t)

	conn := mqttconn.New(mqttconn.Config{
		ConnectorID:   "mqtt-02",
		BrokerURL:     "mqtt://" + brokerAddr,
		ClientID:      "nexus-gw-json",
		KeepAlive:     30,
		SessionExpiry: 60,
		Points: []mqttconn.PointConfig{
			{Topic: "sensors/co2", DeviceRef: "dev:room-01", Unit: "ppm"},
		},
	}, nc, js)
	go conn.Run(ctx)
	require.NoError(t, conn.AwaitReady(ctx))

	payload, _ := json.Marshal(map[string]any{"value": 850.0, "unit": "ppm"})
	publishMQTT(t, brokerAddr, "sensors/co2", payload)

	evt := consumeOneEvent(t, ctx, js, "evt.mqtt.mqtt-02")
	assert.InDelta(t, 850.0, eventNumber(t, evt), 0.001)
	assert.Equal(t, "sensors/co2", evt.LocalID)
}

func TestMQTT_WildcardSubscriptionPublishesExactTopic(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	brokerAddr := startBroker(t)
	nc, js := startNATS(t)
	topic := "example.com/site-a/AHU-01/current/R"
	conn := mqttconn.New(mqttconn.Config{
		ConnectorID: "mqtt-wildcard", BrokerURL: "mqtt://" + brokerAddr,
		ClientID: "nexus-gw-wildcard", KeepAlive: 30,
		Subscriptions: []mqttconn.SubscriptionConfig{{Filter: "example.com/site-a/#", QoS: 1}},
		Points:        []mqttconn.PointConfig{{Topic: topic, DeviceRef: "AHU-01", Unit: "A"}},
	}, nc, js)
	go conn.Run(ctx)
	require.NoError(t, conn.AwaitReady(ctx))

	publishMQTT(t, brokerAddr, topic, []byte(`{"datetime":"2026-08-06T12:50:37Z","value":"0.0"}`))
	evt := consumeOneEvent(t, ctx, js, "evt.mqtt.mqtt-wildcard")
	assert.Equal(t, topic, evt.LocalID)
	assert.Equal(t, "2026-08-06T12:50:37Z", evt.Timestamp)
	assert.Zero(t, eventNumber(t, evt))
}

func TestMQTT_ExplicitlyIgnoredTopicProducesNoEvent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	brokerAddr := startBroker(t)
	nc, js := startNATS(t)
	conn := mqttconn.New(mqttconn.Config{
		ConnectorID: "mqtt-ignore", BrokerURL: "mqtt://" + brokerAddr,
		ClientID: "nexus-gw-ignore", KeepAlive: 30,
		Subscriptions: []mqttconn.SubscriptionConfig{{Filter: "#", QoS: 1}},
		IgnoreTopics:  []string{"tas/heartbeat"},
		Points:        []mqttconn.PointConfig{{Topic: "tas/heartbeat"}},
	}, nc, js)
	go conn.Run(ctx)
	require.NoError(t, conn.AwaitReady(ctx))

	publishMQTT(t, brokerAddr, "tas/heartbeat", []byte(`{"datetime":"2026-08-06T12:48:03Z","status":"healthy"}`))
	assertNoEvent(t, ctx, js, "evt.mqtt.mqtt-ignore")
}

func TestMQTT_OversizePayloadProducesNoEvent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	brokerAddr := startBroker(t)
	nc, js := startNATS(t)
	conn := mqttconn.New(mqttconn.Config{
		ConnectorID: "mqtt-size", BrokerURL: "mqtt://" + brokerAddr,
		ClientID: "nexus-gw-size", KeepAlive: 30, MaxPayloadBytes: 32,
		Points: []mqttconn.PointConfig{{Topic: "sensors/text"}},
	}, nc, js)
	go conn.Run(ctx)
	require.NoError(t, conn.AwaitReady(ctx))
	publishMQTT(t, brokerAddr, "sensors/text", []byte(`{"datetime":"2026-08-06T12:48:03Z","value":"this is too large"}`))
	assertNoEvent(t, ctx, js, "evt.mqtt.mqtt-size")
}

func TestMQTT_GeneralStringPayloadPublishedAsAttribute(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	brokerAddr := startBroker(t)
	nc, js := startNATS(t)
	conn := mqttconn.New(mqttconn.Config{
		ConnectorID: "mqtt-text", BrokerURL: "mqtt://" + brokerAddr,
		ClientID: "nexus-gw-text", KeepAlive: 30,
		Points: []mqttconn.PointConfig{{Topic: "equipment/status"}},
	}, nc, js)
	go conn.Run(ctx)
	require.NoError(t, conn.AwaitReady(ctx))
	publishMQTT(t, brokerAddr, "equipment/status", []byte(`{"datetime":"2026-08-06T12:48:03Z","value":"運転"}`))
	evt := consumeOneEvent(t, ctx, js, "evt.mqtt.mqtt-text")
	value, ok := evt.Value.String()
	require.True(t, ok)
	assert.Equal(t, "運転", value)
	assert.NotContains(t, evt.Attributes, "value_text")
}

func TestMQTT_AWSIoTConfiguredTopicsReachJetStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	brokerAddr := startBroker(t)
	nc, js := startNATS(t)
	hvacTopic := "example.com/site-a/AHU-01/AHU_RT/R"
	lightTopic := "example.com/site-a/LIGHT-01/status_half/R"
	conn := mqttconn.New(mqttconn.Config{
		ConnectorID: "mqtt-aws-topics", BrokerURL: "mqtt://" + brokerAddr,
		ClientID: "nexus-gw-aws-topics", KeepAlive: 30,
		Subscriptions: []mqttconn.SubscriptionConfig{{Filter: "#", QoS: 1}},
		Points: []mqttconn.PointConfig{
			{Topic: hvacTopic, DeviceRef: "AHU-01"},
			{Topic: lightTopic, DeviceRef: "LIGHT-01"},
		},
	}, nc, js)
	go conn.Run(ctx)
	require.NoError(t, conn.AwaitReady(ctx))
	// Mochi may return SUBACK just before its routing table is visible to a new
	// publisher connection on Windows. Give that handoff a short settling window.
	time.Sleep(100 * time.Millisecond)

	publishMQTT(t, brokerAddr, hvacTopic, []byte(`{"datetime":"2026-08-06T12:50:37Z","value":23.5}`))
	hvac := consumeOneEvent(t, ctx, js, "evt.mqtt.mqtt-aws-topics")
	assert.Equal(t, hvacTopic, hvac.LocalID)
	assert.InDelta(t, 23.5, eventNumber(t, hvac), 0.001)

	publishMQTT(t, brokerAddr, lightTopic, []byte(`{"datetime":"2026-08-06T12:50:37Z","value":"0"}`))
	light := consumeOneEvent(t, ctx, js, "evt.mqtt.mqtt-aws-topics")
	assert.Equal(t, lightTopic, light.LocalID)
	assert.Zero(t, eventNumber(t, light))
}

// TestMQTT_UnknownTopicDropped: message on unconfigured topic → no event emitted.
func TestMQTT_UnknownTopicDropped(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	brokerAddr := startBroker(t)
	nc, js := startNATS(t)

	// Connector with no configured topics — subscribes to nothing
	conn := mqttconn.New(mqttconn.Config{
		ConnectorID:   "mqtt-03",
		BrokerURL:     "mqtt://" + brokerAddr,
		ClientID:      "nexus-gw-drop",
		KeepAlive:     30,
		SessionExpiry: 60,
		Points:        []mqttconn.PointConfig{},
	}, nc, js)
	go conn.Run(ctx)

	// Publish on a random topic; connector has no subscription
	time.Sleep(200 * time.Millisecond)
	publishMQTT(t, brokerAddr, "unconfigured/topic", []byte("99.0"))

	// Verify no event arrives within 500ms
	cons, err := js.CreateOrUpdateConsumer(ctx, "EVENTS", jetstream.ConsumerConfig{
		Durable:       "drop-check",
		FilterSubject: "evt.mqtt.mqtt-03",
		AckPolicy:     jetstream.AckExplicitPolicy,
	})
	require.NoError(t, err)
	msgs, err := cons.Fetch(1, jetstream.FetchMaxWait(500*time.Millisecond))
	require.NoError(t, err)
	count := 0
	for range msgs.Messages() {
		count++
	}
	assert.Equal(t, 0, count, "no events should be emitted for unconfigured topic")
}

// TestMQTT_WriteSuccess: NATS request on cmd subject → broker receives write → success reply.
func TestMQTT_WriteSuccess(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	brokerAddr := startBroker(t)
	nc, js := startNATS(t)

	conn := mqttconn.New(mqttconn.Config{
		ConnectorID:   "mqtt-w1",
		BrokerURL:     "mqtt://" + brokerAddr,
		ClientID:      "nexus-gw-write1",
		KeepAlive:     30,
		SessionExpiry: 60,
		Points: []mqttconn.PointConfig{
			{
				Topic:           "sensors/temp",
				DeviceRef:       "dev:ahu-01",
				Unit:            "Cel",
				Writable:        true,
				CommandTopic:    "actuators/temp/set",
				PayloadTemplate: `{"present_value": %g}`,
			},
		},
	}, nc, js)
	go conn.Run(ctx)
	require.NoError(t, conn.AwaitReady(ctx))

	// Subscribe on broker to capture the written payload
	received := make(chan []byte, 1)
	sub := subscribeOnBroker(t, ctx, brokerAddr, "actuators/temp/set", received)
	defer sub.Disconnect(&pahoClient.Disconnect{})

	// Dispatcher sends a write request via NATS request-reply
	req, _ := json.Marshal(map[string]any{
		"control_id": "ctrl-001",
		"local_id":   "sensors/temp",
		"value":      23.5,
	})
	msg, err := nc.RequestWithContext(ctx, "cmd.mqtt.mqtt-w1", req)
	require.NoError(t, err)

	var reply mqttconn.WriteReply
	require.NoError(t, json.Unmarshal(msg.Data, &reply))
	assert.True(t, reply.Success)
	assert.Equal(t, "ok", reply.Response)

	// Broker received the formatted payload
	select {
	case payload := <-received:
		assert.Equal(t, `{"present_value": 23.5}`, string(payload))
	case <-ctx.Done():
		t.Fatal("broker did not receive write command")
	}
}

// TestMQTT_WriteDedup: same control_id twice → second call returns cached reply without re-publishing.
func TestMQTT_WriteDedup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	brokerAddr := startBroker(t)
	nc, js := startNATS(t)

	conn := mqttconn.New(mqttconn.Config{
		ConnectorID:   "mqtt-w2",
		BrokerURL:     "mqtt://" + brokerAddr,
		ClientID:      "nexus-gw-write2",
		KeepAlive:     30,
		SessionExpiry: 60,
		Points: []mqttconn.PointConfig{
			{
				Topic:           "sensors/temp",
				Writable:        true,
				CommandTopic:    "actuators/temp/set",
				PayloadTemplate: `%g`,
			},
		},
	}, nc, js)
	go conn.Run(ctx)
	require.NoError(t, conn.AwaitReady(ctx))

	received := make(chan []byte, 10)
	sub := subscribeOnBroker(t, ctx, brokerAddr, "actuators/temp/set", received)
	defer sub.Disconnect(&pahoClient.Disconnect{})

	req, _ := json.Marshal(map[string]any{"control_id": "ctrl-dup", "local_id": "sensors/temp", "value": 10.0})

	// First call
	msg1, err := nc.RequestWithContext(ctx, "cmd.mqtt.mqtt-w2", req)
	require.NoError(t, err)
	var r1 mqttconn.WriteReply
	require.NoError(t, json.Unmarshal(msg1.Data, &r1))
	assert.True(t, r1.Success)

	// Drain received
	<-received

	// Second call with same control_id — should return cached result, not publish again
	msg2, err := nc.RequestWithContext(ctx, "cmd.mqtt.mqtt-w2", req)
	require.NoError(t, err)
	var r2 mqttconn.WriteReply
	require.NoError(t, json.Unmarshal(msg2.Data, &r2))
	assert.True(t, r2.Success)

	// No second publish to broker
	select {
	case <-received:
		t.Fatal("broker received duplicate write — dedup failed")
	case <-time.After(300 * time.Millisecond):
		// expected: no second publish
	}
}

// TestMQTT_TelemetryDuringWrite: telemetry subscriptions continue while a write is in flight.
func TestMQTT_TelemetryDuringWrite(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	brokerAddr := startBroker(t)
	nc, js := startNATS(t)

	conn := mqttconn.New(mqttconn.Config{
		ConnectorID:   "mqtt-w3",
		BrokerURL:     "mqtt://" + brokerAddr,
		ClientID:      "nexus-gw-write3",
		KeepAlive:     30,
		SessionExpiry: 60,
		Points: []mqttconn.PointConfig{
			{
				Topic:           "sensors/temp",
				DeviceRef:       "dev:ahu-01",
				Unit:            "Cel",
				Writable:        true,
				CommandTopic:    "actuators/temp/set",
				PayloadTemplate: `%g`,
			},
		},
	}, nc, js)
	go conn.Run(ctx)
	require.NoError(t, conn.AwaitReady(ctx))

	// Telemetry comes in while write is processed
	publishMQTT(t, brokerAddr, "sensors/temp", []byte("21.0"))
	evt := consumeOneEvent(t, ctx, js, "evt.mqtt.mqtt-w3")
	assert.InDelta(t, 21.0, eventNumber(t, evt), 0.001)

	// Write request
	req, _ := json.Marshal(map[string]any{"control_id": "ctrl-telem", "local_id": "sensors/temp", "value": 25.0})
	msg, err := nc.RequestWithContext(ctx, "cmd.mqtt.mqtt-w3", req)
	require.NoError(t, err)
	var reply mqttconn.WriteReply
	require.NoError(t, json.Unmarshal(msg.Data, &reply))
	assert.True(t, reply.Success)

	// Telemetry still works after the write
	publishMQTT(t, brokerAddr, "sensors/temp", []byte("22.0"))
	evt2 := consumeOneEvent(t, ctx, js, "evt.mqtt.mqtt-w3")
	assert.InDelta(t, 22.0, eventNumber(t, evt2), 0.001)
}

// TestMQTT_FreshnessFloorRepublishes: with a silent broker after one update, the
// connector re-publishes the last-known value within the freshness floor (#34), so
// a never-changing Point does not look perpetually stale to Building OS.
func TestMQTT_FreshnessFloorRepublishes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	brokerAddr := startBroker(t)
	nc, js := startNATS(t)

	conn := mqttconn.New(mqttconn.Config{
		ConnectorID:       "mqtt-fresh",
		BrokerURL:         "mqtt://" + brokerAddr,
		ClientID:          "nexus-gw-fresh",
		KeepAlive:         30,
		SessionExpiry:     60,
		FreshnessInterval: 200 * time.Millisecond,
		Points: []mqttconn.PointConfig{
			{Topic: "sensors/temp", DeviceRef: "dev:ahu-01", Unit: "Cel"},
		},
	}, nc, js)
	go conn.Run(ctx)
	require.NoError(t, conn.AwaitReady(ctx))

	// One broker update seeds the last-known value and emits the first event.
	publishMQTT(t, brokerAddr, "sensors/temp", []byte("22.5"))
	evt1 := consumeOneEvent(t, ctx, js, "evt.mqtt.mqtt-fresh")
	assert.InDelta(t, 22.5, eventNumber(t, evt1), 0.001)

	// With no further broker traffic, the floor ticker must re-publish the same
	// value — the next event arrives from the freshness floor, not the broker.
	evt2 := consumeOneEvent(t, ctx, js, "evt.mqtt.mqtt-fresh")
	assert.InDelta(t, 22.5, eventNumber(t, evt2), 0.001)
	assert.Equal(t, "sensors/temp", evt2.LocalID)
}

// TestMQTT_BurstIsNotDropped: a burst larger than a broker's default in-flight
// window must reach JetStream in full. Before #117 the receive callback published
// to JetStream inline and withheld PUBACK until it returned, so the broker's send
// queue overflowed and messages were dropped before the connector ever saw them —
// invisibly, since the connector had no /metrics surface. received == published
// with the full event count is the regression guard.
func TestMQTT_BurstIsNotDropped(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	brokerAddr := startBroker(t)
	nc, js := startNATS(t)

	const burst = 500
	topic := "sensors/burst"
	conn := mqttconn.New(mqttconn.Config{
		ConnectorID:   "mqtt-burst",
		BrokerURL:     "mqtt://" + brokerAddr,
		ClientID:      "nexus-gw-burst",
		KeepAlive:     30,
		SessionExpiry: 60,
		Points:        []mqttconn.PointConfig{{Topic: topic, DeviceRef: "dev:ahu-01", Unit: "Cel"}},
	}, nc, js)
	go conn.Run(ctx)
	require.NoError(t, conn.AwaitReady(ctx))

	publishMQTTBurst(t, brokerAddr, topic, burst)

	values := consumeEvents(t, ctx, js, "evt.mqtt.mqtt-burst", burst)
	require.Len(t, values, burst, "every published message must reach JetStream")
	for i := range burst {
		assert.InDelta(t, float64(i), values[i], 0.001, "event %d", i)
	}

	// The counters must agree: nothing was received and then silently discarded.
	require.Eventually(t, func() bool {
		return metricValue(t, conn.Metrics(), "mqtt_published_total") == int64(burst)
	}, 10*time.Second, 50*time.Millisecond)
	assert.Equal(t, int64(burst), metricValue(t, conn.Metrics(), "mqtt_received_total"))
	assert.Zero(t, metricValue(t, conn.Metrics(), "mqtt_publish_error_total"))
}

// A graceful shutdown must flush the hand-off queue rather than leave it to QoS 1
// redelivery: with the shipped default MQTT_SESSION_EXPIRY=0 the session ends at
// disconnect, so the broker discards its unacked state and anything still queued
// would be lost outright.
func TestMQTT_ShutdownFlushesQueuedPublishes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	brokerAddr := startBroker(t)
	nc, js := startNATS(t)

	const burst = 500
	topic := "sensors/shutdown"
	connCtx, stopConn := context.WithCancel(ctx)
	conn := mqttconn.New(mqttconn.Config{
		ConnectorID:   "mqtt-shutdown",
		BrokerURL:     "mqtt://" + brokerAddr,
		ClientID:      "nexus-gw-shutdown",
		KeepAlive:     30,
		SessionExpiry: 0, // shipped default: nothing is redelivered after disconnect
		Points:        []mqttconn.PointConfig{{Topic: topic, DeviceRef: "dev:ahu-01", Unit: "Cel"}},
	}, nc, js)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		conn.Run(connCtx)
	}()
	require.NoError(t, conn.AwaitReady(connCtx))

	publishMQTTBurst(t, brokerAddr, topic, burst)

	// Wait until every frame has been taken off the wire, so the whole burst is
	// in-process (queued or published) when we stop. Frames the broker has
	// accepted but not yet delivered are a session-expiry concern, not something
	// the connector can flush.
	require.Eventually(t, func() bool {
		return metricValue(t, conn.Metrics(), "mqtt_received_total") == int64(burst)
	}, 20*time.Second, 20*time.Millisecond)

	// Stop while the publisher is still working through the queue — that backlog
	// is exactly what the shutdown flush has to rescue.
	stopConn()
	<-runDone

	// The invariant: every received frame is accounted for — published, or counted
	// as an error — never silently discarded. (Plain published==received would be
	// confounded by runFreshnessFloor, which republishes last known values on its
	// own without touching these counters.) A receive callback can still be
	// finishing its flush when Run returns — autopaho owns that goroutine — so
	// settle rather than sampling the instant Run comes back.
	assert.Eventually(t, func() bool {
		m := conn.Metrics()
		return metricValue(t, m, "mqtt_published_total")+metricValue(t, m, "mqtt_publish_error_total") == int64(burst)
	}, 5*time.Second, 20*time.Millisecond, "received frames must not be silently dropped at shutdown")
	assert.Equal(t, int64(burst), metricValue(t, conn.Metrics(), "mqtt_published_total"),
		"the shutdown flush should publish them, not fail them")
}

// flakyJS fails the first failLeft Publish calls, standing in for a NATS
// slowdown that makes a publish time out.
type flakyJS struct {
	jetstream.JetStream
	failLeft atomic.Int32
}

func (f *flakyJS) Publish(ctx context.Context, subject string, payload []byte, opts ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	if f.failLeft.Add(-1) >= 0 {
		return nil, context.DeadlineExceeded
	}
	return f.JetStream.Publish(ctx, subject, payload, opts...)
}

// TestMQTT_PublishFailureRetriesAndIngestionResumes: a transient JetStream publish
// failure must not stall ingestion (#185). The failed frame is retried in place and
// every frame lands exactly once, in order — no reconnect needed.
func TestMQTT_PublishFailureRetriesAndIngestionResumes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	brokerAddr := startBroker(t)
	nc, realJS := startNATS(t)
	js := &flakyJS{JetStream: realJS}
	js.failLeft.Store(3)

	const n = 5
	topic := "sensors/retry"
	conn := mqttconn.New(mqttconn.Config{
		ConnectorID: "mqtt-retry", BrokerURL: "mqtt://" + brokerAddr,
		ClientID: "nexus-gw-retry", KeepAlive: 30,
		Points: []mqttconn.PointConfig{{Topic: topic}},
	}, nc, js)
	go conn.Run(ctx)
	require.NoError(t, conn.AwaitReady(ctx))

	publishMQTTBurst(t, brokerAddr, topic, n)

	got := consumeEvents(t, ctx, realJS, "evt.mqtt.mqtt-retry", n)
	assert.Equal(t, []float64{0, 1, 2, 3, 4}, got, "every frame lands once, in order")
	assert.Equal(t, int64(3), metricValue(t, conn.Metrics(), "mqtt_publish_error_total"))
	// The event is consumable before the connector sees the ack and counts it.
	require.Eventually(t, func() bool {
		return metricValue(t, conn.Metrics(), "mqtt_published_total") == int64(n)
	}, 5*time.Second, 10*time.Millisecond, "every frame is counted as published")
	assert.Zero(t, metricValue(t, conn.Metrics(), "mqtt_publish_stalled_seconds"), "recovered publishes clear the stall")
	assert.True(t, conn.Healthy())
}

// ── helpers ──────────────────────────────────────────────────────────────────

func metricValue(t *testing.T, metrics []sdk.Metric, name string) int64 {
	t.Helper()
	for _, m := range metrics {
		if m.Name == name {
			return m.Value
		}
	}
	t.Fatalf("metric %s not exposed", name)
	return 0
}

// startBroker runs a real Mosquitto broker (see internal/testbroker).
func startBroker(t *testing.T) string {
	t.Helper()
	return testbroker.Start(t)
}

func startNATS(t *testing.T) (*nats.Conn, jetstream.JetStream) {
	t.Helper()
	ctx := context.Background()
	opts := &natssrv.Options{Port: -1, JetStream: true, StoreDir: t.TempDir()}
	ns, err := natssrv.NewServer(opts)
	require.NoError(t, err)
	go ns.Start()
	require.True(t, ns.ReadyForConnections(5*time.Second))
	t.Cleanup(ns.Shutdown)

	nc, err := nats.Connect(ns.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)

	js, err := jetstream.New(nc)
	require.NoError(t, err)

	_, err = js.CreateStream(ctx, jetstream.StreamConfig{
		Name:     "EVENTS",
		Subjects: []string{"evt.>"},
		Storage:  jetstream.MemoryStorage,
	})
	require.NoError(t, err)

	return nc, js
}

// publishMQTTBurst sends n QoS 1 messages back-to-back over a single connection,
// each carrying its index as the payload so a gap in the delivered sequence is
// visible. Keep n below the broker's per-client queue (Mosquitto's
// max_queued_messages defaults to 1000): messages past it are dropped by the
// broker itself, which would fail the test for a broker-side reason of its own.
func publishMQTTBurst(t *testing.T, brokerAddr, topic string, n int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	c, err := dialPaho(ctx, brokerAddr, fmt.Sprintf("test-burst-%d", time.Now().UnixNano()))
	require.NoError(t, err)
	defer c.Disconnect(&pahoClient.Disconnect{})

	for i := range n {
		_, err := c.Publish(ctx, &pahoClient.Publish{
			Topic:   topic,
			QoS:     1,
			Payload: []byte(strconv.Itoa(i)),
		})
		require.NoError(t, err, "publish %d", i)
	}
}

func publishMQTT(t *testing.T, brokerAddr, topic string, payload []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c, err := dialPaho(ctx, brokerAddr, fmt.Sprintf("test-pub-%d", time.Now().UnixNano()))
	require.NoError(t, err)
	defer c.Disconnect(&pahoClient.Disconnect{})

	_, err = c.Publish(ctx, &pahoClient.Publish{
		Topic:   topic,
		QoS:     1,
		Payload: payload,
	})
	require.NoError(t, err)
}

func subscribeOnBroker(t *testing.T, ctx context.Context, brokerAddr, topic string, ch chan<- []byte) *pahoClient.Client {
	t.Helper()
	conn, err := net.Dial("tcp", brokerAddr)
	require.NoError(t, err)

	clientID := fmt.Sprintf("test-sub-%d", time.Now().UnixNano())
	capturedTopic := topic
	c := pahoClient.NewClient(pahoClient.ClientConfig{
		Conn:     conn,
		ClientID: clientID,
		OnPublishReceived: []func(pahoClient.PublishReceived) (bool, error){
			func(pr pahoClient.PublishReceived) (bool, error) {
				if pr.Packet.Topic == capturedTopic {
					payload := make([]byte, len(pr.Packet.Payload))
					copy(payload, pr.Packet.Payload)
					select {
					case ch <- payload:
					default:
					}
				}
				return true, nil
			},
		},
	})
	_, err = c.Connect(ctx, &pahoClient.Connect{
		KeepAlive:  30,
		ClientID:   clientID,
		CleanStart: true,
	})
	require.NoError(t, err)

	_, err = c.Subscribe(ctx, &pahoClient.Subscribe{
		Subscriptions: []pahoClient.SubscribeOptions{{Topic: topic, QoS: 1}},
	})
	require.NoError(t, err)
	return c
}

func dialPaho(ctx context.Context, addr, clientID string) (*pahoClient.Client, error) {
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		return nil, err
	}
	c := pahoClient.NewClient(pahoClient.ClientConfig{
		Conn:     conn,
		ClientID: clientID,
	})
	_, err = c.Connect(ctx, &pahoClient.Connect{
		KeepAlive:  30,
		ClientID:   clientID,
		CleanStart: true,
	})
	if err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

func consumeOneEvent(t *testing.T, ctx context.Context, js jetstream.JetStream, subject string) common.Event {
	t.Helper()
	cons, err := js.CreateOrUpdateConsumer(ctx, "EVENTS", jetstream.ConsumerConfig{
		Durable:       "test-" + strings.ReplaceAll(subject, ".", "-"),
		FilterSubject: subject,
		AckPolicy:     jetstream.AckExplicitPolicy,
	})
	require.NoError(t, err)

	msgs, err := cons.Fetch(1, jetstream.FetchMaxWait(10*time.Second))
	require.NoError(t, err)

	var evt common.Event
	for msg := range msgs.Messages() {
		require.NoError(t, json.Unmarshal(msg.Data(), &evt))
		_ = msg.Ack()
		return evt
	}
	t.Fatal("no event received within timeout")
	return evt
}

// consumeEvents drains want events from subject and returns their numeric values
// in arrival order. It stops early if a fetch window passes with no progress, so
// a shortfall surfaces as a length mismatch rather than a test-wide timeout.
func consumeEvents(t *testing.T, ctx context.Context, js jetstream.JetStream, subject string, want int) []float64 {
	t.Helper()
	cons, err := js.CreateOrUpdateConsumer(ctx, "EVENTS", jetstream.ConsumerConfig{
		Durable:       "burst-" + strings.ReplaceAll(subject, ".", "-"),
		FilterSubject: subject,
		AckPolicy:     jetstream.AckExplicitPolicy,
	})
	require.NoError(t, err)

	values := make([]float64, 0, want)
	for len(values) < want {
		msgs, err := cons.Fetch(want-len(values), jetstream.FetchMaxWait(5*time.Second))
		require.NoError(t, err)
		fetched := 0
		for msg := range msgs.Messages() {
			var evt common.Event
			require.NoError(t, json.Unmarshal(msg.Data(), &evt))
			values = append(values, eventNumber(t, evt))
			_ = msg.Ack()
			fetched++
		}
		require.NoError(t, msgs.Error())
		if fetched == 0 {
			break
		}
	}
	return values
}

func assertNoEvent(t *testing.T, ctx context.Context, js jetstream.JetStream, subject string) {
	t.Helper()
	cons, err := js.CreateOrUpdateConsumer(ctx, "EVENTS", jetstream.ConsumerConfig{
		Durable: "no-event-" + strings.ReplaceAll(subject, ".", "-"), FilterSubject: subject,
	})
	require.NoError(t, err)
	msgs, err := cons.Fetch(1, jetstream.FetchMaxWait(500*time.Millisecond))
	require.NoError(t, err)
	for range msgs.Messages() {
		t.Fatalf("unexpected event on %s", subject)
	}
}

// A release command is BACnet-only (#208): the MQTT connector must reject it
// as bad_request and publish nothing to the command topic.
func TestMQTT_ReleaseRejected(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	brokerAddr := startBroker(t)
	nc, js := startNATS(t)
	conn := mqttconn.New(mqttconn.Config{ConnectorID: "mqtt-release", BrokerURL: "mqtt://" + brokerAddr, ClientID: "release-test", KeepAlive: 30, SessionExpiry: 60,
		Points: []mqttconn.PointConfig{{Topic: "point", Writable: true, CommandTopic: "commands", PayloadTemplate: `%g`}}}, nc, js)
	go conn.Run(ctx)
	require.NoError(t, conn.AwaitReady(ctx))
	received := make(chan []byte, 1)
	sub := subscribeOnBroker(t, ctx, brokerAddr, "commands", received)
	defer sub.Disconnect(&pahoClient.Disconnect{})
	msg, err := nc.RequestWithContext(ctx, "cmd.mqtt.mqtt-release", []byte(`{"control_id":"release","local_id":"point","release":true,"value":0}`))
	require.NoError(t, err)
	var reply mqttconn.WriteReply
	require.NoError(t, json.Unmarshal(msg.Data, &reply))
	assert.False(t, reply.Success)
	assert.Equal(t, "bad_request", reply.Response)
	select {
	case <-received:
		t.Fatal("unsupported release published a value")
	case <-time.After(100 * time.Millisecond):
	}
}
