// Copyright 2026 nexus-gateway contributors
// SPDX-License-Identifier: Apache-2.0

package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"nexus-gateway/connector/sdk"
	"nexus-gateway/internal/catalog"
	"nexus-gateway/internal/lifecycle"
	"nexus-gateway/internal/metrics"
	"nexus-gateway/internal/mqttsync"
	"nexus-gateway/internal/pointlist"
	"nexus-gateway/internal/version"
)

const (
	RoleOperator = "gateway-operator"
	RoleViewer   = "gateway-viewer"
)

// ConnectorManager is the lifecycle.Manager subset the Server needs.
type ConnectorManager interface {
	Start(ctx context.Context, id string) error
	Stop(ctx context.Context, id string) error
	Restart(ctx context.Context, id string) error
	Upgrade(ctx context.Context, id, newImage string) error
	Rollback(ctx context.Context, id string) error
}

// ConnectorInstaller installs a connector from the Connector Catalog (ADR-0006).
// A nil Installer disables the /connectors/{name}/install endpoint.
type ConnectorInstaller interface {
	Install(ctx context.Context, name string) error
}

// CatalogSource provides catalog browsing and catalog-driven update operations (ADR-0006).
// A nil CatalogSource disables the /catalog and /connectors/{id}/update endpoints.
type CatalogSource interface {
	ListAll(ctx context.Context) ([]catalog.Manifest, error)
	Update(ctx context.Context, connectorID string) error
}

// PointListSource provides a snapshot of the synced Point List.
// A nil PointListSource disables GET /devices.
type PointListSource interface {
	Snapshot() []pointlist.Entry
}

// MQTTSyncSource previews and applies the MQTT Connector subscription state
// implied by the synced Point List (#119, docs/adr/0008). A nil
// MQTTSyncSource disables the /connectors/{id}/mqtt-subscriptions/* routes.
// Satisfied by *mqttsync.Client.
type MQTTSyncSource interface {
	Preview(ctx context.Context, connectorID string) (mqttsync.Diff, error)
	Apply(ctx context.Context, connectorID string) (sdk.SubscriptionApplyReply, error)
}

// TelemetrySource exposes Store-and-Forward telemetry counters.
// A nil TelemetrySource disables GET /telemetry and the storefwd_* /metrics series.
type TelemetrySource interface {
	Drifts() map[string]int64
	Depth() int64
	Written() int64
	Sent() int64
	Accepted() int64
	Dropped() int64
	// EvictedSent and LostUnsent split Dropped at the buffer cursor (#116):
	// retention expiry of already-acked rows versus un-forwarded frames the
	// gateway will never deliver. Dropped remains their sum.
	EvictedSent() int64
	LostUnsent() int64
	WriteErrors() int64
	// Duplicates counts redelivered source messages skipped by the idempotent
	// buffer write instead of being buffered twice (#186).
	Duplicates() int64
	Capacity() int
	Checkpoints() int64
	SendErrors() int64
	// DriftTotal is the running sum of per-point drift, so designed loss is
	// alertable as one counter (#24). LastCheckpointUnix is the wall clock of the
	// last successful ack-checkpoint, feeding a staleness metric (#23); 0 = never.
	DriftTotal() int64
	LastCheckpointUnix() int64
}

// StreamStatSource exposes JetStream usage for the EVENTS stream (msg/byte counts)
// so the telemetry payload can show ingest backlog end-to-end (#47). A nil source
// omits events_stream from the payload (the buffer has no NATS access itself).
type StreamStatSource interface {
	StreamStats(ctx context.Context) (msgs, bytes uint64, err error)
}

// ConnectorLogger provides recent log lines for a connector container.
// A nil ConnectorLogger disables GET /logs/{id}.
type ConnectorLogger interface {
	Logs(ctx context.Context, connectorID string, tail int) ([]string, error)
}

// GatewayLogSource provides recent gateway (self) log lines for the Logs
// screen's Gateway source (#42). A nil source disables GET /logs/gateway.
type GatewayLogSource interface {
	Lines(tail int) []string
}

// ServerOptions holds all optional feature sources. A nil field disables the
// corresponding endpoints. Use with NewServer (no auth) or NewSecureServer (JWT).
type ServerOptions struct {
	ClockStatus func() any
	Installer   ConnectorInstaller
	Catalog     CatalogSource
	PointList   PointListSource
	MQTTSync    MQTTSyncSource
	Telemetry   TelemetrySource
	StreamStats StreamStatSource
	Recent      *RecentStore
	Logger      ConnectorLogger
	GatewayLogs GatewayLogSource
	// AllowAdhocUpgrade enables the dev-only POST /connectors/{id}/upgrade?image=<ref>
	// action. The MVP update path is catalog-driven (ADR-0006); when false (default)
	// the upgrade action returns 501 Not Implemented.
	AllowAdhocUpgrade bool
	// HealthThresholds tunes the /health degradation rules (#45); zero values fall
	// back to lifecycle.DefaultThresholds inside the evaluator.
	HealthThresholds lifecycle.Thresholds
}

// JWTConfig configures bearer-token authentication for the Admin API. The token
// is validated against the JWKS at JWKSURL, and Audience and Issuer are enforced
// on every operator request. Keycloak/OIDC authenticates human operators here —
// a separate concern from the machine mTLS link to Building OS (ADR-0007).
type JWTConfig struct {
	JWKSURL  string
	Audience string
	Issuer   string
}

// HealthSnapshotter produces gateway health snapshots.
type HealthSnapshotter interface {
	Snapshot(ctx context.Context) lifecycle.GatewayHealth
}

// Server is the Admin HTTP API server.
type Server struct {
	clockStatus func() any
	mux         *http.ServeMux
	auth        *JWTMiddleware
	mgr         ConnectorManager
	installer   ConnectorInstaller // nil if catalog is not configured
	catalog     CatalogSource      // nil if catalog browsing/update is not configured
	devices     PointListSource    // nil if point list is not configured
	mqttSync    MQTTSyncSource     // nil if MQTT Connector subscription sync is not configured
	telemetry   TelemetrySource    // nil if S&F telemetry is not configured
	streamStats StreamStatSource   // nil if JetStream usage is not available
	recent      *RecentStore       // nil if recent-value tracking is not configured
	logger      ConnectorLogger    // nil if log streaming is not configured
	gatewayLogs GatewayLogSource   // nil if gateway self-logs are not captured
	monitor     HealthSnapshotter
	shutdown    context.CancelFunc // stops the JWKS cache refresh goroutine

	allowAdhocUpgrade bool                 // dev-only upgrade?image= action (ADR-0006: catalog-driven by default)
	healthThresholds  lifecycle.Thresholds // /health degradation tuning (#45)
}

// NewServer creates an Admin API Server with authentication DISABLED — for
// dev/local use only. Optional feature sources are supplied via opts; a nil
// field disables the corresponding endpoints.
func NewServer(mgr ConnectorManager, monitor HealthSnapshotter, opts ServerOptions) *Server {
	return buildServer(mgr, monitor, opts, &JWTMiddleware{}, false)
}

// NewSecureServer creates an Admin API Server that authenticates every operator
// request against jwt (JWKS validation + audience/issuer). Optional feature
// sources are supplied via opts. Call Shutdown() to stop the background JWKS refresh.
func NewSecureServer(mgr ConnectorManager, monitor HealthSnapshotter, opts ServerOptions, jwt JWTConfig) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	auth := &JWTMiddleware{keys: newURLKeyFetcher(ctx, jwt.JWKSURL), audience: jwt.Audience, issuer: jwt.Issuer}
	s := buildServer(mgr, monitor, opts, auth, true)
	s.shutdown = cancel
	return s
}

// Shutdown stops the JWKS cache background refresh goroutine.
func (s *Server) Shutdown() {
	if s.shutdown != nil {
		s.shutdown()
	}
}

// buildServer is the single construction path: it wires the options and registers
// routes. authenticated controls whether operator routes go through the JWT middleware.
func buildServer(mgr ConnectorManager, monitor HealthSnapshotter, opts ServerOptions, auth *JWTMiddleware, authenticated bool) *Server {
	s := &Server{
		clockStatus: opts.ClockStatus,
		mux:         http.NewServeMux(),
		auth:        auth,
		mgr:         mgr,
		installer:   opts.Installer,
		catalog:     opts.Catalog,
		devices:     opts.PointList,
		mqttSync:    opts.MQTTSync,
		telemetry:   opts.Telemetry,
		streamStats: opts.StreamStats,
		recent:      opts.Recent,
		logger:      opts.Logger,
		gatewayLogs: opts.GatewayLogs,
		monitor:     monitor,

		allowAdhocUpgrade: opts.AllowAdhocUpgrade,
		healthThresholds:  opts.HealthThresholds,
	}
	s.registerRoutes(authenticated)
	return s
}

func (s *Server) registerRoutes(authenticated bool) {
	require := func(role string, h http.HandlerFunc) http.HandlerFunc {
		if !authenticated {
			return h
		}
		return s.auth.require(role, h)
	}
	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("GET /health/live", s.handleLive)
	s.mux.HandleFunc("GET /metrics", s.handleMetrics)
	s.mux.HandleFunc("GET /capabilities", require(RoleViewer, s.handleCapabilities))
	if s.clockStatus != nil {
		s.mux.HandleFunc("GET /clock-provisioning", require(RoleViewer, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(s.clockStatus())
		}))
	}
	s.mux.HandleFunc("GET /connectors", require(RoleViewer, s.handleListConnectors))
	s.mux.HandleFunc("POST /connectors/{id}/{action}", require(RoleOperator, s.handleAction))
	if s.installer != nil {
		s.mux.HandleFunc("POST /connectors/{name}/install", require(RoleOperator, s.handleInstall))
	}
	if s.catalog != nil {
		s.mux.HandleFunc("GET /catalog", require(RoleViewer, s.handleListCatalog))
	}
	if s.devices != nil {
		s.mux.HandleFunc("GET /devices", require(RoleViewer, s.handleListDevices))
	}
	if s.mqttSync != nil {
		s.mux.HandleFunc("GET /connectors/{id}/mqtt-subscriptions/preview", require(RoleViewer, s.handleMQTTSubscriptionsPreview))
		s.mux.HandleFunc("POST /connectors/{id}/mqtt-subscriptions/apply", require(RoleOperator, s.handleMQTTSubscriptionsApply))
	}
	if s.telemetry != nil {
		s.mux.HandleFunc("GET /telemetry", require(RoleViewer, s.handleTelemetry))
	}
	if s.recent != nil {
		s.mux.HandleFunc("GET /recent", require(RoleViewer, s.handleRecent))
	}
	if s.gatewayLogs != nil {
		// More specific than /logs/{id} (Go 1.22 mux), so it wins for id "gateway".
		s.mux.HandleFunc("GET /logs/gateway", require(RoleViewer, s.handleGatewayLogs))
	}
	if s.logger != nil {
		s.mux.HandleFunc("GET /logs/{id}", require(RoleViewer, s.handleLogs))
	}
}

func (s *Server) handleListDevices(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, s.devices.Snapshot())
}

// handleMQTTSubscriptionsPreview computes the diff between a live MQTT
// Connector's currently applied subscriptions and the latest Point-List-
// derived desired state, without changing anything (#119 — "allow an
// operator to preview... the synchronized settings").
func (s *Server) handleMQTTSubscriptionsPreview(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	diff, err := s.mqttSync.Preview(r.Context(), id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, diff)
}

// handleMQTTSubscriptionsApply pushes the latest Point-List-derived
// subscription state to a live MQTT Connector, which converges to it
// atomically without a restart — the reply carries the applied revision,
// subscribed topic count, and any per-topic errors verbatim (#119
// acceptance criteria).
func (s *Server) handleMQTTSubscriptionsApply(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	reply, err := s.mqttSync.Apply(r.Context(), id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, reply)
}

type recentResponse struct {
	Values []RecentEntry `json:"values"`
}

func (s *Server) handleRecent(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, recentResponse{Values: s.recent.Snapshot()})
}

type logResponse struct {
	ConnectorID string   `json:"connector_id"`
	Lines       []string `json:"lines"`
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	tail := 100
	if q := r.URL.Query().Get("tail"); q != "" {
		if n, err := fmt.Sscanf(q, "%d", &tail); n != 1 || err != nil || tail <= 0 {
			tail = 100
		}
	}
	lines, err := s.logger.Logs(r.Context(), id, tail)
	if err != nil {
		if errors.Is(err, lifecycle.ErrConnectorNotFound) {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if lines == nil {
		lines = []string{}
	}
	writeJSON(w, logResponse{ConnectorID: id, Lines: lines})
}

// handleGatewayLogs serves the gateway's own recent log lines (#42) as the
// "gateway" source alongside per-connector logs. Lines are JSON so the Logs
// screen can filter by the structured severity field. Same RBAC as /logs/{id}.
func (s *Server) handleGatewayLogs(w http.ResponseWriter, r *http.Request) {
	tail := 100
	if q := r.URL.Query().Get("tail"); q != "" {
		if n, err := fmt.Sscanf(q, "%d", &tail); n != 1 || err != nil || tail <= 0 {
			tail = 100
		}
	}
	lines := s.gatewayLogs.Lines(tail)
	if lines == nil {
		lines = []string{}
	}
	writeJSON(w, logResponse{ConnectorID: "gateway", Lines: lines})
}

type eventsStreamUsage struct {
	Msgs  uint64 `json:"msgs"`
	Bytes uint64 `json:"bytes"`
}

// telemetryResponse is the single-document pipeline view for the Telemetry screen
// (#47): ingest→forward→ack throughput, buffer/loss figures, EVENTS stream usage,
// and uplink health. buffer_depth + drifts keep their names/shape for backward
// compatibility with the existing screen.
type telemetryResponse struct {
	Received           int64              `json:"received"` // frames written into the buffer
	Sent               int64              `json:"sent"`     // frames streamed to Building OS
	Accepted           int64              `json:"accepted"` // frames Building OS acknowledged
	BufferDepth        int64              `json:"buffer_depth"`
	Dropped            int64              `json:"dropped"`
	Checkpoints        int64              `json:"checkpoints"`
	SendErrors         int64              `json:"send_errors"`
	Redelivered        int64              `json:"redelivered"` // EVENTS messages JetStream delivered more than once
	Duplicates         int64              `json:"duplicates"`  // redeliveries skipped instead of buffered twice
	Drifts             map[string]int64   `json:"drifts"`
	DriftTotal         int64              `json:"drift_total"`
	UplinkConnected    bool               `json:"uplink_connected"`
	LastCheckpointUnix int64              `json:"last_checkpoint_unix"`
	EventsStream       *eventsStreamUsage `json:"events_stream,omitempty"`
}

func (s *Server) handleTelemetry(w http.ResponseWriter, r *http.Request) {
	t := s.telemetry
	resp := telemetryResponse{
		Received:           t.Written(),
		Sent:               t.Sent(),
		Accepted:           t.Accepted(),
		BufferDepth:        t.Depth(),
		Dropped:            t.Dropped(),
		Checkpoints:        t.Checkpoints(),
		SendErrors:         t.SendErrors(),
		Redelivered:        metrics.NormalizerRedelivered(),
		Duplicates:         t.Duplicates(),
		Drifts:             t.Drifts(),
		DriftTotal:         t.DriftTotal(),
		UplinkConnected:    metrics.UplinkConnected(),
		LastCheckpointUnix: t.LastCheckpointUnix(),
	}
	// EVENTS stream usage is best-effort: a JetStream hiccup must not fail the
	// whole telemetry read, so on error/nil source the field is simply omitted.
	// A short deadline keeps /telemetry snappy even if NATS is unreachable.
	if s.streamStats != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if msgs, bytes, err := s.streamStats.StreamStats(ctx); err == nil {
			resp.EventsStream = &eventsStreamUsage{Msgs: msgs, Bytes: bytes}
		}
	}
	writeJSON(w, resp)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

// handleHealth is the readiness document: it evaluates every subsystem into an
// ok/degraded status with a per-component breakdown (#45). It stays HTTP 200 for
// both — degraded is an alerting signal, not a liveness failure — so the container
// healthcheck targets /health/live instead.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	h := s.monitor.Snapshot(r.Context())
	h.Version = version.String()

	in := lifecycle.HealthInputs{
		NatsConnected:   metrics.NatsConnected(),
		UplinkConnected: metrics.UplinkConnected(),
		Connectors:      h.Connectors,
		Now:             time.Now(),
	}
	if s.telemetry != nil {
		in.HasBuffer = true
		in.BufferDepth = s.telemetry.Depth()
		in.BufferCapacity = s.telemetry.Capacity()
		in.WriteErrors = s.telemetry.WriteErrors()
		in.LastCheckpointUnix = s.telemetry.LastCheckpointUnix()
	}
	if s.devices != nil {
		in.HasPointList = true
		in.PointCount = len(s.devices.Snapshot())
	}
	report := lifecycle.Evaluate(in, s.healthThresholds)
	h.Status = report.Status
	h.Components = report.Components
	writeJSON(w, h)
}

// handleLive is the liveness probe: if this handler answers, the process is
// serving. It does no snapshotting (no disk/docker work) and always returns
// {"status":"ok"} at HTTP 200, so the container healthcheck never restarts a
// degraded-but-serving gateway (#45).
func (s *Server) handleLive(w http.ResponseWriter, _ *http.Request) {
	// version/revision ride along so the endpoint the container healthcheck already
	// polls also answers "which build is this?" — the drift in #120 was invisible
	// precisely because nothing on the liveness path identified the image. Purely
	// additive: the healthcheck matches on "status":"ok".
	live := map[string]string{"status": "ok", "version": version.String()}
	if rev := version.Revision(); rev != "" {
		live["revision"] = rev
	}
	writeJSON(w, live)
}

// capabilitiesResponse advertises server-side feature switches the Admin UI must
// know before rendering write-path affordances. Ad-hoc upgrade (upgrade?image=<ref>)
// is dev-only and disabled by default (ADR-0006), so the UI hides the free-form
// image field unless the server reports it as allowed.
type capabilitiesResponse struct {
	AllowAdhocUpgrade bool `json:"allow_adhoc_upgrade"`
}

func (s *Server) handleCapabilities(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, capabilitiesResponse{AllowAdhocUpgrade: s.allowAdhocUpgrade})
}

type connectorItem struct {
	ID          string `json:"id"`
	Image       string `json:"image"`
	PrevImage   string `json:"prev_image,omitempty"`
	ContainerID string `json:"container_id,omitempty"`
	Running     bool   `json:"running"`
}

func (s *Server) handleListConnectors(w http.ResponseWriter, r *http.Request) {
	h := s.monitor.Snapshot(r.Context())
	items := make([]connectorItem, 0, len(h.Connectors))
	for _, c := range h.Connectors {
		items = append(items, connectorItem{
			ID:          c.ID,
			Image:       c.Image,
			PrevImage:   c.PrevImage,
			ContainerID: c.ContainerID,
			Running:     c.Running,
		})
	}
	writeJSON(w, items)
}

func (s *Server) handleAction(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	action := r.PathValue("action")

	var err error
	switch action {
	case "start":
		err = s.mgr.Start(r.Context(), id)
	case "stop":
		err = s.mgr.Stop(r.Context(), id)
	case "restart":
		err = s.mgr.Restart(r.Context(), id)
	case "upgrade":
		if !s.allowAdhocUpgrade {
			http.Error(w, "ad-hoc upgrade disabled; use catalog-driven update (POST /connectors/{id}/update) — ADR-0006", http.StatusNotImplemented)
			return
		}
		newImage := strings.TrimSpace(r.URL.Query().Get("image"))
		if newImage == "" {
			http.Error(w, "upgrade requires ?image=<ref>", http.StatusBadRequest)
			return
		}
		err = s.mgr.Upgrade(r.Context(), id, newImage)
	case "rollback":
		err = s.mgr.Rollback(r.Context(), id)
	case "update":
		if s.catalog == nil {
			http.Error(w, "catalog not configured", http.StatusNotImplemented)
			return
		}
		err = s.catalog.Update(r.Context(), id)
	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}

	if err != nil {
		if errors.Is(err, lifecycle.ErrConnectorNotFound) {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleInstall(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := s.installer.Install(r.Context(), name); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// catalogEntry is the public representation of a catalog manifest.
type catalogEntry struct {
	Name              string   `json:"name"`
	Version           string   `json:"version"`
	Image             string   `json:"image"`
	Digest            string   `json:"digest"`
	MinGatewayVersion string   `json:"min_gateway_version"`
	SignatureRequired bool     `json:"signature_required"`
	Network           []string `json:"network,omitempty"`
	Mounts            []string `json:"mounts,omitempty"`
}

func (s *Server) handleListCatalog(w http.ResponseWriter, r *http.Request) {
	manifests, err := s.catalog.ListAll(r.Context())
	if err != nil {
		http.Error(w, fmt.Sprintf("catalog: %v", err), http.StatusBadGateway)
		return
	}
	entries := make([]catalogEntry, len(manifests))
	for i, m := range manifests {
		entries[i] = catalogEntry{
			Name:              m.Name,
			Version:           m.Version,
			Image:             m.Image,
			Digest:            m.Digest,
			MinGatewayVersion: m.MinGatewayVersion,
			SignatureRequired: m.SignatureRequired,
			Network:           m.Permissions.Network,
			Mounts:            m.Permissions.Mounts,
		}
	}
	writeJSON(w, entries)
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	h := s.monitor.Snapshot(r.Context())
	running := 0
	for _, c := range h.Connectors {
		if c.Running {
			running++
		}
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintf(w, "# HELP gateway_build_info Gateway build information; value is always 1, version and VCS revision carried as labels.\n")
	fmt.Fprintf(w, "# TYPE gateway_build_info gauge\n")
	fmt.Fprintf(w, "gateway_build_info{version=%q,revision=%q} 1\n", version.String(), version.Revision())
	fmt.Fprintf(w, "gateway_uptime_seconds %g\n", h.UptimeSeconds)
	fmt.Fprintf(w, "gateway_goroutines %d\n", h.GoRoutines)
	fmt.Fprintf(w, "gateway_mem_alloc_mb %g\n", h.MemAllocMB)
	fmt.Fprintf(w, "gateway_cpu_percent %g\n", h.CPUPercent)
	fmt.Fprintf(w, "gateway_connectors_total %d\n", len(h.Connectors))
	fmt.Fprintf(w, "gateway_connectors_running %d\n", running)
	// Per-connector lifecycle state as labeled series (#24) so monitoring can name
	// which connector is down, not only "N of M running" above (unchanged).
	fmt.Fprintf(w, "# HELP gateway_connector_up Per-connector lifecycle state (1 = running, 0 = stopped).\n")
	fmt.Fprintf(w, "# TYPE gateway_connector_up gauge\n")
	for _, c := range h.Connectors {
		up := 0
		if c.Running {
			up = 1
		}
		fmt.Fprintf(w, "gateway_connector_up{connector_id=%q} %d\n", c.ID, up)
	}
	// Broker and Building OS connectivity as gauges (#23) so a link outage is
	// alertable directly instead of inferred from buffer depth.
	fmt.Fprintf(w, "# HELP nats_connected Whether the gateway holds a live NATS connection (1/0).\n")
	fmt.Fprintf(w, "# TYPE nats_connected gauge\n")
	fmt.Fprintf(w, "nats_connected %d\n", metrics.NatsConnectedGauge())
	fmt.Fprintf(w, "# HELP uplink_connected Whether the Building OS telemetry uplink is currently healthy (1/0).\n")
	fmt.Fprintf(w, "# TYPE uplink_connected gauge\n")
	fmt.Fprintf(w, "uplink_connected %d\n", metrics.UplinkConnectedGauge())
	// EP-013: only meaningful under --provisioning-mode=fallback; stays 0 in every other mode.
	fmt.Fprintf(w, "# HELP provisioning_fallback_promoted Whether a fallback-mode Point List provisioning source has promoted from its local-file bootstrap to Building OS (1/0).\n")
	fmt.Fprintf(w, "# TYPE provisioning_fallback_promoted gauge\n")
	fmt.Fprintf(w, "provisioning_fallback_promoted %d\n", metrics.ProvisioningPromotedGauge())
	fmt.Fprintf(w, "# HELP pointlist_ambiguous_addresses Native addresses claimed by more than one point in the latest Point List received; while non-zero that list is not applied as sent.\n")
	fmt.Fprintf(w, "# TYPE pointlist_ambiguous_addresses gauge\n")
	fmt.Fprintf(w, "pointlist_ambiguous_addresses %d\n", metrics.PointListAmbiguous())
	fmt.Fprintf(w, "# HELP normalizer_invalid_total Common Events the Normalizer could not parse.\n")
	fmt.Fprintf(w, "# TYPE normalizer_invalid_total counter\n")
	fmt.Fprintf(w, "normalizer_invalid_total %d\n", metrics.NormalizerInvalid())
	fmt.Fprintf(w, "# HELP normalizer_unresolved_total Common Events whose local_id is absent from the Point List.\n")
	fmt.Fprintf(w, "# TYPE normalizer_unresolved_total counter\n")
	fmt.Fprintf(w, "normalizer_unresolved_total{reason=\"point_list_miss\"} %d\n", metrics.NormalizerUnresolved())
	fmt.Fprintf(w, "# HELP normalizer_redelivered_total EVENTS messages JetStream delivered more than once (ack deadline expired while the pipeline was behind).\n")
	fmt.Fprintf(w, "# TYPE normalizer_redelivered_total counter\n")
	fmt.Fprintf(w, "normalizer_redelivered_total %d\n", metrics.NormalizerRedelivered())

	if s.telemetry != nil {
		t := s.telemetry
		fmt.Fprintf(w, "# HELP storefwd_buffer_depth Un-forwarded frames in the Store-and-Forward buffer (backlog beyond the cursor).\n")
		fmt.Fprintf(w, "# TYPE storefwd_buffer_depth gauge\n")
		fmt.Fprintf(w, "storefwd_buffer_depth %d\n", t.Depth())
		fmt.Fprintf(w, "# HELP storefwd_written_total Frames written to the Store-and-Forward buffer.\n")
		fmt.Fprintf(w, "# TYPE storefwd_written_total counter\n")
		fmt.Fprintf(w, "storefwd_written_total %d\n", t.Written())
		fmt.Fprintf(w, "# HELP storefwd_sent_total Frames sent up to Building OS.\n")
		fmt.Fprintf(w, "# TYPE storefwd_sent_total counter\n")
		fmt.Fprintf(w, "storefwd_sent_total %d\n", t.Sent())
		// Read the split once and derive the total from it. Sampling Dropped()
		// separately would let a concurrent write land between the reads and emit a
		// scrape whose total does not equal its two parts, contradicting the HELP.
		evictedSent, lostUnsent := t.EvictedSent(), t.LostUnsent()
		fmt.Fprintf(w, "# HELP storefwd_dropped_total Frames evicted by drop-oldest at capacity (ADR-0002); the sum of storefwd_evicted_sent_total and storefwd_lost_unsent_total.\n")
		fmt.Fprintf(w, "# TYPE storefwd_dropped_total counter\n")
		fmt.Fprintf(w, "storefwd_dropped_total %d\n", evictedSent+lostUnsent)
		fmt.Fprintf(w, "# HELP storefwd_evicted_sent_total Already-acked frames evicted at capacity (retention expiry, not delivery loss).\n")
		fmt.Fprintf(w, "# TYPE storefwd_evicted_sent_total counter\n")
		fmt.Fprintf(w, "storefwd_evicted_sent_total %d\n", evictedSent)
		fmt.Fprintf(w, "# HELP storefwd_lost_unsent_total Un-forwarded frames evicted at capacity — telemetry the gateway will never deliver (real loss).\n")
		fmt.Fprintf(w, "# TYPE storefwd_lost_unsent_total counter\n")
		fmt.Fprintf(w, "storefwd_lost_unsent_total %d\n", lostUnsent)
		fmt.Fprintf(w, "# HELP storefwd_write_error_total Buffer write attempts that failed to persist (full disk / SQLite error); a frame under persistent failure counts once per redelivery. Distinct from capacity drops.\n")
		fmt.Fprintf(w, "# TYPE storefwd_write_error_total counter\n")
		fmt.Fprintf(w, "storefwd_write_error_total %d\n", t.WriteErrors())
		fmt.Fprintf(w, "# HELP storefwd_duplicate_total Redelivered source messages skipped by the idempotent buffer write instead of being buffered and forwarded twice.\n")
		fmt.Fprintf(w, "# TYPE storefwd_duplicate_total counter\n")
		fmt.Fprintf(w, "storefwd_duplicate_total %d\n", t.Duplicates())
		fmt.Fprintf(w, "# HELP storefwd_checkpoint_total Successful uplink ack-checkpoints.\n")
		fmt.Fprintf(w, "# TYPE storefwd_checkpoint_total counter\n")
		fmt.Fprintf(w, "storefwd_checkpoint_total %d\n", t.Checkpoints())
		fmt.Fprintf(w, "# HELP storefwd_send_error_total Uplink send/checkpoint failures.\n")
		fmt.Fprintf(w, "# TYPE storefwd_send_error_total counter\n")
		fmt.Fprintf(w, "storefwd_send_error_total %d\n", t.SendErrors())
		fmt.Fprintf(w, "# HELP storefwd_drift_total Frames Building OS rejected (accepted<sent, best-effort loss per ADR-0002).\n")
		fmt.Fprintf(w, "# TYPE storefwd_drift_total counter\n")
		fmt.Fprintf(w, "storefwd_drift_total %d\n", t.DriftTotal())
		// Checkpoint staleness only accrues while frames are pending: a quiet, healthy
		// gateway (empty backlog) reports "now" so it never looks stale (#23 AC).
		ts := t.LastCheckpointUnix()
		if t.Depth() == 0 {
			ts = time.Now().Unix()
		}
		fmt.Fprintf(w, "# HELP storefwd_last_checkpoint_timestamp_seconds Unix time of the last successful ack-checkpoint (now when the backlog is empty).\n")
		fmt.Fprintf(w, "# TYPE storefwd_last_checkpoint_timestamp_seconds gauge\n")
		fmt.Fprintf(w, "storefwd_last_checkpoint_timestamp_seconds %d\n", ts)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(data) //nolint:errcheck
}
