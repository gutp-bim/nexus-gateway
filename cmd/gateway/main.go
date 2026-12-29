// Copyright 2026 nexus-gateway contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"net/http"

	dockerclient "github.com/docker/docker/client"

	"nexus-gateway/connector/sim"
	"nexus-gateway/internal/adminapi"
	"nexus-gateway/internal/catalog"
	"nexus-gateway/internal/clocksync"
	"nexus-gateway/internal/dispatch"
	"nexus-gateway/internal/egress"
	"nexus-gateway/internal/lifecycle"
	"nexus-gateway/internal/logging"
	"nexus-gateway/internal/metrics"
	"nexus-gateway/internal/mqttsync"
	"nexus-gateway/internal/normalizer"
	"nexus-gateway/internal/pointlist"
	"nexus-gateway/internal/pointsync"
	"nexus-gateway/internal/provisioning"
	"nexus-gateway/internal/storeforward"
	"nexus-gateway/internal/transport"
	"nexus-gateway/internal/uplink"
	"nexus-gateway/internal/version"
)

func main() {
	// Answer --version before any environment-dependent setup (logging config,
	// SF_CAP parsing) so a version probe works regardless of the runtime
	// environment — an invalid LOG_LEVEL or SF_CAP must not mask the version (#22).
	if wantsVersion(os.Args[1:]) {
		fmt.Println(version.String())
		return
	}

	// Configure logging from LOG_LEVEL / LOG_FORMAT before anything else so every
	// slog call below honors it (#25). The default logger is still usable if this
	// fails, so the error is reportable.
	if err := logging.Setup(); err != nil {
		slog.Error("logging setup failed", "err", err)
		os.Exit(1)
	}

	natsURL := flag.String("nats", envOrDefault("NATS_URL", nats.DefaultURL), "NATS URL")
	bosAddr := flag.String("bos", envOrDefault("BOS_ADDR", "localhost:50051"), "Building OS gRPC address (default for both ingress and egress; overridden by --bos-ingress-addr / --bos-egress-addr)")
	bosIngressAddr := flag.String("bos-ingress-addr", envOrDefault("BOS_INGRESS_ADDR", ""), "Building OS GatewayIngress gRPC address for telemetry (overrides --bos; env BOS_INGRESS_ADDR)")
	bosEgressAddr := flag.String("bos-egress-addr", envOrDefault("BOS_EGRESS_ADDR", ""), "Building OS GatewayEgress gRPC address for control (overrides --bos; env BOS_EGRESS_ADDR)")
	gatewayID := flag.String("gateway-id", envOrDefault("GATEWAY_ID", "gw-001"), "Gateway ID")
	adminAddr := flag.String("admin-addr", envOrDefault("ADMIN_ADDR", ":8080"), "Admin API listen address")
	jwksURL := flag.String("admin-jwks-url", envOrDefault("KEYCLOAK_JWKS_URL", ""), "Keycloak JWKS URL (empty = auth disabled)")
	adminAudience := flag.String("admin-audience", envOrDefault("KEYCLOAK_AUDIENCE", "account"), "Expected JWT audience")
	adminIssuer := flag.String("admin-issuer", envOrDefault("KEYCLOAK_ISSUER", ""), "Expected JWT issuer")
	plFile := flag.String("point-list", envOrDefault("POINT_LIST_FILE", "fixtures/point_list.json"), "Bootstrap fixture point list (used when both --provisioning-url and --provisioning-file are empty)")
	plPersist := flag.String("point-list-persist", envOrDefault("POINT_LIST_PERSIST", "data/point_list.json"), "Path to persist the synced point list")
	provURL := flag.String("provisioning-url", envOrDefault("PROVISIONING_URL", ""), "Provisioning API base URL (empty = fixture only)")
	provFile := flag.String("provisioning-file", envOrDefault("PROVISIONING_FILE", ""), "File-backed Point List provisioning source (.csv or .json); overridden by --provisioning-url unless --provisioning-mode says otherwise")
	provMode := flag.String("provisioning-mode", envOrDefault("PROVISIONING_MODE", ""), `Point List source selection (EP-013, ADR-0003): "file" pins to --provisioning-file
and never dials --provisioning-url even if set; "url" pins to --provisioning-url and
never reads --provisioning-file; "fallback" starts from --provisioning-file while
--provisioning-url is unreachable and permanently promotes to it on first success
(requires both flags set). Empty (default) reproduces the pre-EP-013 behavior:
--provisioning-url if set, else --provisioning-file, else the --point-list fixture.`)
	provConnID := flag.String("provisioning-connector-id", envOrDefault("PROVISIONING_CONNECTOR_ID", "bacnet-01"), "Fallback connector id stamped on Point List entries (provisioning CSV and HTTP) whose protocol has no --connector-map entry")
	// Point List TLS is configured separately from the gRPC link's BOS_* settings
	// (#135): the two can terminate at different edges, so neither should inherit
	// the other's credentials by accident. Empty = system roots, no client cert.
	provCA := flag.String("provisioning-ca", envOrDefault("PROVISIONING_CA_FILE", ""), "PEM CA bundle to verify the provisioning server cert (empty = system roots)")
	provCert := flag.String("provisioning-cert", envOrDefault("PROVISIONING_CERT_FILE", ""), "Client certificate for mTLS to the provisioning endpoint (CN/SAN = gateway_id)")
	provKey := flag.String("provisioning-key", envOrDefault("PROVISIONING_KEY_FILE", ""), "Client private key for mTLS to the provisioning endpoint")
	provServerName := flag.String("provisioning-servername", envOrDefault("PROVISIONING_SERVER_NAME", ""), "Override the server name verified in the provisioning server cert")
	clockEnabled := flag.Bool("clock-provisioning", envOrDefault("CLOCK_PROVISIONING", "") == "true", "Opt in to dedicated managed BACnet provisioning/v1 (disables legacy sync/normalizer)")
	clockRunContext := flag.String("clock-run-context", envOrDefault("CLOCK_RUN_CONTEXT", ""), "Opt-in operator run-context config JSON; explicit public key and existing durable ledger required")
	clockSpecFile := flag.String("clock-connector-spec", envOrDefault("CLOCK_CONNECTOR_SPEC", ""), "Managed BACnet spec JSON; digest-pinned image must already be installed locally")
	clockStateDir := flag.String("clock-state-dir", envOrDefault("CLOCK_STATE_DIR", ""), "Absolute persistent directory, shared with Docker at the identical host path")
	clockDevice := flag.Int("clock-device-id", envOrDefaultInt("CLOCK_DEVICE_ID", -1), "Expected BACnet native device instance for managed snapshot")
	clockTimeout := flag.Duration("clock-operation-timeout", 15*time.Second, "Managed fetch/apply operation deadline")
	connectorMapStr := flag.String("connector-map", envOrDefault("CONNECTOR_MAP", ""),
		`Comma-separated protocol:connectorID pairs, shared by both the HTTP and
file provisioning paths (e.g. "bacnet:bacnet-01,opcua:opcua-01,mqtt:mqtt-01").
A row/point whose protocol has no entry here falls back to
--provisioning-connector-id. When empty entirely, falls back to
bacnet:<provisioning-connector-id>.`)
	sfDB := flag.String("sf-db", envOrDefault("SF_DB", "data/storeforward.db"), "Store-and-Forward SQLite database path")
	sfCap := flag.Int("sf-cap", envOrDefaultInt("SF_CAP", 100_000), "Store-and-Forward ring buffer capacity (frames; env SF_CAP)")
	devSim := flag.Bool("dev-sim", envOrDefault("DEV_SIM", "") == "true", "Run an in-process sim connector (dev/smoke only, non-production; ADR-0001)")
	devSimInterval := flag.Duration("dev-sim-interval", 60*time.Second, "Publish interval for --dev-sim (1-min default; lower for fast local feedback)")
	allowAdhocUpgrade := flag.Bool("allow-adhoc-upgrade", envOrDefault("ALLOW_ADHOC_UPGRADE", "") == "true", "Enable the dev-only POST /connectors/{id}/upgrade?image= action; MVP update path is catalog-driven (ADR-0006)")
	syncInterval := flag.Duration("point-sync-interval", envOrDefaultDuration("POINT_SYNC_INTERVAL", 10*time.Minute), "Point List poll interval after the initial sync (env POINT_SYNC_INTERVAL; the list is near-static, ADR-0003, so shorten it only where the list changes without a push, #168)")
	mqttSyncSubQoS := flag.String("mqtt-sync-default-qos", envOrDefault("MQTT_SYNC_DEFAULT_QOS_JSON", "{}"), "JSON map of connector_id to default Subscribe QoS for Point-List-synced MQTT topics (#119, docs/adr/0008); a missing or zero entry falls back to 1")
	mqttSyncCmdQoS := flag.String("mqtt-sync-default-command-qos", envOrDefault("MQTT_SYNC_DEFAULT_COMMAND_QOS_JSON", "{}"), "JSON map of connector_id to default write QoS for Point-List-synced MQTT command topics (#119, docs/adr/0008); a missing or zero entry falls back to 1")
	healthCheckpointStale := flag.Duration("health-checkpoint-stale", 60*time.Second, "/health degrades the uplink when a pending backlog is un-checkpointed this long (#45)")
	healthNearCapacityFrac := flag.Float64("health-near-capacity-frac", 0.9, "/health degrades the buffer when depth/capacity exceeds this fraction (#45)")
	bosInsecure := flag.Bool("bos-insecure", envOrDefault("BOS_INSECURE", "") == "true", "Dial Building OS over plaintext h2c (no TLS) — dev/CI only (ADR-0007)")
	bosCA := flag.String("bos-ca", envOrDefault("BOS_CA_FILE", ""), "PEM CA bundle to verify the Building OS server cert (empty = system roots)")
	bosCert := flag.String("bos-cert", envOrDefault("BOS_CERT_FILE", ""), "Client certificate for mTLS to Building OS (CN/SAN = gateway_id)")
	bosKey := flag.String("bos-key", envOrDefault("BOS_KEY_FILE", ""), "Client private key for mTLS to Building OS")
	bosServerName := flag.String("bos-servername", envOrDefault("BOS_SERVER_NAME", ""), "Override the server name verified in the Building OS cert")
	catalogFile := flag.String("catalog-file", envOrDefault("CATALOG_FILE", ""), "File-backed Connector Catalog (JSON []Manifest); enables POST /connectors/{name}/install")
	catalogURL := flag.String("catalog-url", envOrDefault("CATALOG_URL", ""), "Remote Connector Catalog base URL; overrides --catalog-file when set")
	catalogAllowlist := flag.String("catalog-allowlist", envOrDefault("CATALOG_ALLOWLIST", "ghcr.io"), "Comma-separated list of allowed OCI registries (ADR-0006)")
	catalogPollInterval := flag.Duration("catalog-poll-interval", 10*time.Minute, "How often the Updater polls the catalog for new connector versions (ADR-0006)")
	cosignKey := flag.String("cosign-key", envOrDefault("COSIGN_KEY_FILE", ""), "Path to cosign public key for signature verification (ADR-0006); empty = keyless")
	connectorNetwork := flag.String("connector-network", envOrDefault("CONNECTOR_NETWORK", ""), "Docker network name to attach managed connector containers to (e.g. nexus-gateway_default); empty = Docker default bridge")
	cosignIdentity := flag.String("cosign-identity", envOrDefault("COSIGN_IDENTITY", ""), "Expected certificate identity for keyless cosign verification (ADR-0006)")
	cosignOIDCIssuer := flag.String("cosign-oidc-issuer", envOrDefault("COSIGN_OIDC_ISSUER", ""), "Expected OIDC issuer for keyless cosign verification (ADR-0006)")
	cosignGitHubRepo := flag.String("cosign-github-repository", envOrDefault("COSIGN_GITHUB_REPOSITORY", ""), "Expected GitHub repository (owner/name) whose workflow run signed the image, for keyless cosign verification; set it when --cosign-identity is a reusable workflow (ADR-0006)")
	flag.Parse()

	// Fail fast on obviously invalid numeric configuration rather than running
	// with a silently broken setting (#26). Only validate a value that this run
	// will actually use: point-sync-interval is always used, but the dev-sim and
	// catalog-poll intervals are inert unless their feature is enabled, so
	// rejecting them then would regress previously-harmless input.
	if (*catalogURL != "" || *catalogFile != "") && *cosignKey != "" && *cosignGitHubRepo != "" {
		slog.Error("--cosign-github-repository only works with keyless verification; it cannot be combined with --cosign-key")
		os.Exit(1)
	}
	if *sfCap <= 0 {
		slog.Error("invalid --sf-cap / SF_CAP: capacity must be positive (a non-positive ring buffer drops every frame)", "value", *sfCap)
		os.Exit(1)
	}
	if *syncInterval <= 0 {
		slog.Error("invalid duration flag: must be positive", "flag", "--point-sync-interval", "value", *syncInterval)
		os.Exit(1)
	}
	if *devSim && *devSimInterval <= 0 {
		slog.Error("invalid duration flag: must be positive", "flag", "--dev-sim-interval", "value", *devSimInterval)
		os.Exit(1)
	}
	if (*catalogURL != "" || *catalogFile != "") && *catalogPollInterval <= 0 {
		slog.Error("invalid duration flag: must be positive", "flag", "--catalog-poll-interval", "value", *catalogPollInterval)
		os.Exit(1)
	}
	resolvedProvMode, err := resolveProvisioningMode(*provMode, *provURL, *provFile)
	if err != nil {
		slog.Error("invalid --provisioning-mode / PROVISIONING_MODE", "err", err)
		os.Exit(1)
	}
	if err := validateClockMode(*clockEnabled, resolvedProvMode, *provURL, *provFile, *clockStateDir, *clockDevice, *devSim, *catalogURL != "" || *catalogFile != ""); err != nil || (*clockEnabled && *clockTimeout <= 0) {
		slog.Error("invalid clock provisioning options", "err", err)
		os.Exit(1)
	}
	if *clockRunContext != "" && !*clockEnabled {
		slog.Error("clock-run-context requires clock-provisioning")
		os.Exit(1)
	}
	var clockSpec lifecycle.ConnectorSpec
	var clockSource *provisioning.ClockHTTPClient
	var clockScope provisioning.ClockScope
	if *clockEnabled {
		clockSpec, err = loadClockSpec(*clockSpecFile)
		if err != nil {
			slog.Error("clock connector spec invalid", "err", err)
			os.Exit(1)
		}
		clockScope = provisioning.ClockScope{GatewayID: *gatewayID, ConnectorID: clockSpec.ID, DeviceID: *clockDevice}
		clockSource, err = provisioning.NewClockHTTPClient(*provURL, clockScope, provisioning.ClockHTTPOptions{TLS: provisioning.TLSOptions{CAFile: *provCA, CertFile: *provCert, KeyFile: *provKey, ServerName: *provServerName}})
		if err != nil {
			slog.Error("clock provisioning mTLS client invalid", "err", err)
			os.Exit(1)
		}
	}

	*bosIngressAddr = resolveBOSAddr(*bosAddr, *bosIngressAddr)
	*bosEgressAddr = resolveBOSAddr(*bosAddr, *bosEgressAddr)

	// Resolve the protocol→connectorID map, shared by both the HTTP and file
	// provisioning paths. Falls back to {"bacnet": provConnID} when
	// CONNECTOR_MAP is unset for backward compatibility.
	cmap, err := parseConnectorMap(*connectorMapStr)
	if err != nil {
		slog.Error("invalid --connector-map / CONNECTOR_MAP", "err", err)
		os.Exit(1)
	}
	if len(cmap) == 0 {
		cmap = map[string]string{"bacnet": *provConnID}
	}

	// Build the gRPC transport credentials for both Building OS links (ADR-0007).
	bosCreds, err := transport.ClientCredentials(transport.Config{
		Insecure:   *bosInsecure,
		CAFile:     *bosCA,
		CertFile:   *bosCert,
		KeyFile:    *bosKey,
		ServerName: *bosServerName,
	})
	if err != nil {
		slog.Error("Building OS transport credentials", "err", err)
		os.Exit(1)
	}
	if *bosInsecure {
		slog.Warn("Building OS link is plaintext h2c (--bos-insecure) — dev/CI only")
	}

	// One redacted resolved-configuration summary at startup so operators can see
	// what the process actually resolved (#25). Only addresses, modes, and paths
	// are logged — never secret values.
	catalogConfigured := *catalogURL != "" || *catalogFile != ""
	// cosign only takes effect alongside a catalog source (the verifier is built
	// inside the catalog block); report n/a otherwise so the log doesn't imply
	// signature verification is active when it is inert.
	cosignMode := "n/a"
	if catalogConfigured {
		cosignMode = describeSource(*cosignKey != "", "keyed", *cosignIdentity != "" || *cosignOIDCIssuer != "" || *cosignGitHubRepo != "", "keyless", "disabled")
	}
	logLevel, logFormat := logging.Resolved()
	slog.Info("resolved configuration",
		"version", version.String(),
		"gateway_id", *gatewayID,
		"nats", logging.NATSAddress(*natsURL),
		"bos_ingress", *bosIngressAddr,
		"bos_egress", *bosEgressAddr,
		"bos_tls", !*bosInsecure,
		"admin_addr", *adminAddr,
		"auth_enabled", *jwksURL != "",
		"provisioning", describeSource(*provURL != "", "http", *provFile != "", "file", "fixture"),
		"catalog", describeSource(*catalogURL != "", "url", *catalogFile != "", "file", "none"),
		"cosign", cosignMode,
		"sf_db", *sfDB,
		"sf_cap", *sfCap,
		"log_level", logLevel,
		"log_format", logFormat,
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Connect to NATS. Lifecycle callbacks drive the nats_connected gauge and
	// log each transition with structured events (#23), so a broker flap is
	// visible on /metrics and in logs rather than only surfacing as downstream
	// publish errors.
	inboxPrefix := "_INBOX"
	if *clockEnabled {
		inboxPrefix = "_INBOX.core"
	}
	nc, err := nats.Connect(*natsURL,
		nats.CustomInboxPrefix(inboxPrefix),
		nats.RetryOnFailedConnect(true),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(2*time.Second),
		// ConnectHandler covers the initial connect, including the delayed async
		// connect under RetryOnFailedConnect when the broker is down at startup —
		// that path fires ConnectedCB, not ReconnectedCB, so without this the gauge
		// would stay 0 while NATS is actually up.
		nats.ConnectHandler(func(c *nats.Conn) {
			metrics.SetNatsConnected(true)
			slog.Info("nats: connected", "url", logging.NATSAddress(c.ConnectedUrl()))
		}),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			metrics.SetNatsConnected(false)
			slog.Warn("nats: disconnected", "err", logging.NATSError(err))
		}),
		nats.ReconnectHandler(func(c *nats.Conn) {
			metrics.SetNatsConnected(true)
			slog.Info("nats: reconnected", "url", logging.NATSAddress(c.ConnectedUrl()))
		}),
		nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) {
			slog.Warn("nats: asynchronous error", "err", logging.NATSError(err))
		}),
		nats.ClosedHandler(func(_ *nats.Conn) {
			metrics.SetNatsConnected(false)
			slog.Warn("nats: connection closed")
		}),
	)
	if err != nil {
		slog.Error("NATS connect failed", "err", logging.NATSError(err))
		os.Exit(1)
	}
	defer nc.Close()
	metrics.SetNatsConnected(nc.IsConnected())

	js, err := jetstream.New(nc)
	if err != nil {
		slog.Error("JetStream init failed", "err", err)
		os.Exit(1)
	}

	// Provision EVENTS stream (ADR-0005). Limits default to the ADR values
	// (48 h / 2 GB / DiscardOld) and are configurable via env for deployments
	// with different retention needs. Non-positive values are rejected: JetStream
	// treats 0 as *unlimited*, which on an edge device means unbounded disk
	// growth with DiscardOld never engaging — fail fast instead (#26).
	eventsMaxAge := envOrDefaultDuration("EVENTS_MAX_AGE", 48*time.Hour)
	eventsMaxBytes := envOrDefaultInt64("EVENTS_MAX_BYTES", 2*1024*1024*1024)
	if eventsMaxAge <= 0 || eventsMaxBytes <= 0 {
		slog.Error("EVENTS stream limits must be positive (0 would mean unlimited — unbounded disk growth)",
			"EVENTS_MAX_AGE", eventsMaxAge.String(), "EVENTS_MAX_BYTES", eventsMaxBytes)
		os.Exit(1)
	}
	if _, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:      "EVENTS",
		Subjects:  []string{"evt.>"},
		MaxAge:    eventsMaxAge,
		MaxBytes:  eventsMaxBytes,
		Discard:   jetstream.DiscardOld,
		Storage:   jetstream.FileStorage,
		Retention: jetstream.LimitsPolicy,
	}); err != nil {
		slog.Error("EVENTS stream provision failed", "err", err)
		os.Exit(1)
	}

	// Build the live point list resolver. Source precedence (ADR-0003): an
	// authoritative provisioning source (HTTP API, or a file-backed stand-in)
	// always overrides the local fixture bootstrap once synced.
	resolver := pointlist.NewSynced(nil)

	// Lifecycle manager; actual daemon operations remain opt-in.
	connRegistry := lifecycle.NewRegistry()
	docker, dockerErr := dockerclient.NewClientWithOpts(dockerclient.FromEnv, dockerclient.WithAPIVersionNegotiation())
	if dockerErr != nil {
		slog.Warn("admin: Docker client unavailable — lifecycle actions disabled", "err", dockerErr)
	}
	var dockerCC lifecycle.ContainerClient
	if docker != nil {
		dockerCC = docker
	}
	connMgr := lifecycle.NewManagerWithConfig(dockerCC, connRegistry, lifecycle.ManagerConfig{
		NATSURL:          *natsURL,
		ConnectorNetwork: *connectorNetwork,
	})
	healthMon := lifecycle.NewHealthMonitor(dockerCC, connRegistry)

	var mqttSyncSubQoSMap, mqttSyncCmdQoSMap map[string]byte
	if err := json.Unmarshal([]byte(*mqttSyncSubQoS), &mqttSyncSubQoSMap); err != nil {
		slog.Error("MQTT_SYNC_DEFAULT_QOS_JSON: invalid JSON", "err", err)
		os.Exit(1)
	}
	if err := json.Unmarshal([]byte(*mqttSyncCmdQoS), &mqttSyncCmdQoSMap); err != nil {
		slog.Error("MQTT_SYNC_DEFAULT_COMMAND_QOS_JSON: invalid JSON", "err", err)
		os.Exit(1)
	}
	// mqttSync drives the MQTT Connector subscription-sync Admin API routes
	// (#119, docs/adr/0008): it derives the desired subscription set from this
	// same resolver's synced Point List snapshot on every preview/apply call.
	mqttSync := mqttsync.NewClient(nc, resolver, mqttsync.Config{
		DefaultSubscribeQoS: mqttSyncSubQoSMap,
		DefaultCommandQoS:   mqttSyncCmdQoSMap,
	})

	// newProvHTTPClient and newProvFileClient factor out construction shared by
	// more than one provisioningMode branch below (EP-013) — each still exits
	// the process on its own misconfiguration, matching every other flag
	// validation in this function.
	newProvHTTPClient := func() *provisioning.HTTPClient {
		httpProv, err := provisioning.NewHTTPClient(*provURL, *gatewayID, cmap, provisioning.TLSOptions{
			CAFile:     *provCA,
			CertFile:   *provCert,
			KeyFile:    *provKey,
			ServerName: *provServerName,
		})
		if err != nil {
			// Refuse to start rather than poll a Point List endpoint we cannot
			// authenticate to; the alternative is an endless 403 loop at runtime.
			slog.Error("provisioning: TLS configuration invalid", "err", err)
			os.Exit(1)
		}
		// Same fallback the file path applies: a protocol with no CONNECTOR_MAP entry
		// gets --provisioning-connector-id instead of an empty connector id.
		return httpProv.WithFallbackConnectorID(*provConnID)
	}
	newProvFileClient := func() *provisioning.FileClient {
		// Fail fast on a bad path rather than spinning the startup wait and then
		// running with an empty Point List.
		switch fi, err := os.Stat(*provFile); {
		case err != nil:
			slog.Error("provisioning file not readable", "path", *provFile, "err", err)
			os.Exit(1)
		case !fi.Mode().IsRegular():
			slog.Error("provisioning file is not a regular file", "path", *provFile)
			os.Exit(1)
		}
		return provisioning.NewFileClient(*provFile, *provConnID, cmap)
	}
	newPinnedFileClient := func() *provisioning.FileClient {
		// As the only source, an ambiguous file is the operator's to fix, so refuse to
		// start on it (#209). In fallback mode Building OS may still replace it. Other
		// read errors keep their existing handling in the sync loop.
		fc := newProvFileClient()
		if result, err := fc.Fetch(ctx, ""); err == nil {
			exitIfAmbiguous(*provFile, result.Entries)
		}
		return fc
	}

	var provClient provisioning.Client
	if !*clockEnabled {
		switch resolvedProvMode {
		case provisioningModeURL:
			provClient = newProvHTTPClient()
		case provisioningModeFile:
			provClient = newPinnedFileClient()
		case provisioningModeFallback:
			fb := provisioning.NewFallbackClient(newProvHTTPClient(), newProvFileClient())
			fb.OnPromote(func(etag string) {
				slog.Info("provisioning: promoted from local file to Building OS", "url", *provURL, "etag", etag)
				metrics.SetProvisioningPromoted(true)
			})
			provClient = fb
		default: // provisioningModeAuto: pre-EP-013 behavior, byte-for-byte.
			switch {
			case *provURL != "":
				provClient = newProvHTTPClient()
			case *provFile != "":
				provClient = newPinnedFileClient()
			}
		}
	}
	// Ensure the persist directory exists before the sync loop tries to write.
	if *plPersist != "" {
		if err := os.MkdirAll(filepath.Dir(*plPersist), 0o755); err != nil {
			slog.Error("point list persist dir create failed", "err", err)
			os.Exit(1)
		}
	}

	// revalidatePL is signalled by the egress agent on EgressDown.point_list_update (#224/push).
	revalidatePL := make(chan struct{}, 1)
	// revProvider lets the egress agent report the applied point-list ETag up the stream (#230 Phase 2b);
	// only the real sync loop tracks a revision, so it stays nil in the fixture path (sync state unknown).
	var revProvider egress.RevisionProvider
	if provClient != nil {
		// Real sync loop against the provisioning source (ADR-0003)
		syncLoop := pointsync.New(
			provClient,
			resolver,
			pointsync.Config{Interval: *syncInterval, PersistPath: *plPersist},
		).WithRevalidate(revalidatePL)
		revProvider = syncLoop
		go syncLoop.Run(ctx)
		// Wait for the first sync to complete (Ready() closes on success or failure).
		select {
		case <-syncLoop.Ready():
		case <-time.After(30 * time.Second):
		}
		if len(resolver.Snapshot()) == 0 {
			// Proceeding with an empty resolver means every Common Event resolves to a
			// point-list miss and is dropped (ADR-0002). Make that loud rather than silent.
			slog.Error("point list: initial sync did not complete within 30s — starting with an empty Point List; telemetry will be dropped as point-list misses until sync succeeds")
		}
	} else if !*clockEnabled {
		// Bootstrap from fixture file (dev / no provisioning API)
		entries, err := loadFixtureEntries(*plFile)
		if err != nil {
			slog.Error("load point list failed", "err", err)
			os.Exit(1)
		}
		exitIfAmbiguous(*plFile, entries)
		resolver.Update(entries)
	}

	// Start Normalizer
	var norm *normalizer.Normalizer
	if !*clockEnabled {
		norm, err = normalizer.New(ctx, js, resolver, *gatewayID)
		if err != nil {
			slog.Error("normalizer init failed", "err", err)
			os.Exit(1)
		}

	}

	// Open Store-and-Forward buffer (create parent directory if needed)
	if err := os.MkdirAll(filepath.Dir(*sfDB), 0o755); err != nil {
		slog.Error("storeforward dir create failed", "err", err)
		os.Exit(1)
	}
	buf, err := storeforward.Open(*sfDB, *sfCap)
	if err != nil {
		slog.Error("storeforward open failed", "err", err)
		os.Exit(1)
	}
	if n, covers := bufferCoverage(*sfCap, resolver.Snapshot()); n > 0 {
		slog.Info("store-and-forward: estimated uplink outage the buffer covers, assuming one frame per point per minute",
			"capacity", *sfCap, "points", n, "covers", covers.String())
	}
	// Fan-out normalizer frames: drive the S&F pump and update the recent-value
	// store in parallel so the Admin API can serve live "last known value" data.
	recentStore := adminapi.NewRecentStore()
	fanIn := make(chan storeforward.FrameMsg, 256)
	// pipelineWg tracks every goroutine that must finish before the buffer is
	// closed on shutdown — the pump, the fan-out, and (below) the uplink and egress
	// — so buf.Close never races an in-flight write or the uplink's final
	// checkpoint (#27).
	var pipelineWg sync.WaitGroup
	var clockGateway *clocksync.Gateway
	var clockController *clocksync.Controller
	var clockWorkerCancel context.CancelFunc
	var clockSyncDone chan struct{}
	if *clockEnabled {
		clockGateway, err = clocksync.NewGateway(ctx, nc, js, connMgr, clockSpec, *clockStateDir, clockScope, resolver, buf, recentStore.Record)
		if err != nil {
			slog.Error("clock runtime init failed", "err", err)
			os.Exit(1)
		}
		if *clockRunContext != "" {
			if err = clockGateway.EnableRunContextFile(*clockRunContext); err != nil {
				slog.Error("run context verification failed", "err", err)
				os.Exit(1)
			}
		}
		clockController, err = clocksync.New(clockSource, clockGateway.Runtime(), clockScope, *clockTimeout)
		if err != nil {
			slog.Error("clock controller init failed", "err", err)
			os.Exit(1)
		}
		lastGood, restoreErr := clockGateway.LastGood()
		if restoreErr != nil {
			slog.Error("clock recovery journal invalid", "err", restoreErr)
			os.Exit(1)
		}
		if err = clockController.RestoreLastGood(lastGood); err != nil {
			slog.Error("clock recovery failed", "err", err)
			os.Exit(1)
		}
		// Legacy Egress applied_revision denotes the point-only API's ETag.
		// Do not report the full clock snapshot as that different contract.
		// Full desired/applied state is exposed on /clock-provisioning instead.
		workerCtx, workerCancel := context.WithCancel(context.Background())
		clockWorkerCancel = workerCancel
		pipelineWg.Add(1)
		go func() {
			defer pipelineWg.Done()
			if err := clockGateway.Run(workerCtx); err != nil && workerCtx.Err() == nil {
				slog.Error("clock worker stopped", "err", err)
				cancel()
			}
		}()
		clockSyncDone = make(chan struct{})
		go func() { defer close(clockSyncDone); _ = clockController.Run(ctx, *syncInterval) }()
	}
	if !*clockEnabled {
		pipelineWg.Add(1)
		go func() {
			defer pipelineWg.Done()
			storeforward.Pump(ctx, fanIn, buf)
		}()
		pipelineWg.Add(1)
		go func() {
			defer pipelineWg.Done()
			for fm := range norm.Frames() {
				// recentStore is ack-agnostic (live "last known value" only); the
				// source msg rides only the Pump branch, which owns the ack after a
				// durable write (#28).
				recentStore.Record(fm.Frame)
				select {
				case fanIn <- fm:
				case <-ctx.Done():
					return
				}
			}
		}()

	}

	// Start Ingress uplink
	ul, err := uplink.NewIngress(ctx, *bosIngressAddr, *gatewayID, buf, uplink.DefaultConfig, bosCreds)
	if err != nil {
		slog.Error("uplink init failed", "err", err)
		os.Exit(1)
	}
	// Tracked in pipelineWg: the uplink performs its final ack-checkpoint on
	// shutdown, which must complete before buf.Close (#27).
	pipelineWg.Add(1)
	go func() {
		defer pipelineWg.Done()
		ul.Run(ctx)
	}()

	// Start Egress agent (control path, ADR-0004); also signals revalidatePL on PointListUpdate.
	d := dispatch.New(nc, resolver, 5*time.Second)
	if clockGateway != nil {
		d.WithAdmission(clockGateway)
	}
	egressAgent := egress.New(*bosEgressAddr, *gatewayID, d, bosCreds, revalidatePL).
		WithRevisionProvider(revProvider)
	pipelineWg.Add(1)
	go func() {
		defer pipelineWg.Done()
		egressAgent.Run(ctx)
	}()

	// Build the Connector Catalog installer if a catalog source is configured (ADR-0006).
	var catalogInstaller adminapi.ConnectorInstaller
	var catalogSrc adminapi.CatalogSource
	{
		var catalogClient catalog.Client
		switch {
		case *catalogURL != "":
			catalogClient = catalog.NewHTTPClient(*catalogURL)
		case *catalogFile != "":
			catalogClient = catalog.NewFileClient(*catalogFile)
		}
		if catalogClient != nil {
			allowlist := splitComma(*catalogAllowlist)
			var verifier catalog.Verifier
			// An issuer or repository alone is incomplete: cosign then refuses every image, which is
			// safer than running without verification.
			if *cosignKey != "" || *cosignIdentity != "" || *cosignOIDCIssuer != "" || *cosignGitHubRepo != "" {
				verifier = catalog.CosignVerifier{
					KeyPath:    *cosignKey,
					Identity:   *cosignIdentity,
					OIDCIssuer: *cosignOIDCIssuer,

					GitHubRepository: *cosignGitHubRepo,
				}
				slog.Info("catalog: cosign verification enabled", "key", *cosignKey, "identity", *cosignIdentity, "github_repository", *cosignGitHubRepo)
				if *cosignKey == "" && *cosignGitHubRepo == "" && strings.HasPrefix(*cosignIdentity, "https://github.com/") {
					slog.Warn("catalog: if --cosign-identity is a reusable workflow, any repository that can call it can sign accepted images; set --cosign-github-repository")
				}
			} else {
				verifier = catalog.UnconfiguredVerifier{}
				slog.Warn("catalog: cosign verification disabled — connectors with signature_required cannot be installed or updated; set --cosign-key or --cosign-identity before production use (ADR-0006)")
			}
			gi := &gatewayInstaller{
				mgr:       connMgr,
				client:    catalogClient,
				verifier:  verifier,
				allowlist: allowlist,
				gwVersion: version.String(),
			}
			catalogInstaller = gi
			catalogSrc = gi
			// Start the background update loop (ADR-0006 poll-only model).
			updater := lifecycle.NewUpdater(connMgr, connRegistry, catalogClient, verifier, allowlist, version.String(),
				lifecycle.UpdaterConfig{SoakWindow: 30 * time.Second})
			go updater.Run(ctx, *catalogPollInterval)
			slog.Info("catalog: connector install + update enabled", "allowlist", allowlist, "poll_interval", *catalogPollInterval)
		}
	}

	adminOpts := adminapi.ServerOptions{
		Installer:         catalogInstaller,
		Catalog:           catalogSrc,
		PointList:         resolver,
		MQTTSync:          mqttSync,
		Telemetry:         buf,
		StreamStats:       eventsStreamStats{js: js},
		Recent:            recentStore,
		Logger:            connMgr,
		GatewayLogs:       logging.Records(),
		AllowAdhocUpgrade: *allowAdhocUpgrade,
		HealthThresholds: lifecycle.Thresholds{
			CheckpointStale:  *healthCheckpointStale,
			NearCapacityFrac: *healthNearCapacityFrac,
		},
	}
	if clockController != nil {
		adminOpts.MQTTSync = nil
		adminOpts.ClockStatus = func() any { return clockController.Status() }
	}
	var adminSrv *adminapi.Server
	if *jwksURL != "" {
		adminSrv = adminapi.NewSecureServer(connMgr, healthMon, adminOpts,
			adminapi.JWTConfig{JWKSURL: *jwksURL, Audience: *adminAudience, Issuer: *adminIssuer})
	} else {
		slog.Warn("admin: JWT auth disabled — set KEYCLOAK_JWKS_URL before exposing this port")
		adminSrv = adminapi.NewServer(connMgr, healthMon, adminOpts)
	}
	httpSrv := &http.Server{Addr: *adminAddr, Handler: adminSrv}
	go func() {
		slog.Info("admin: listening", "addr", *adminAddr)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("admin: server error", "err", err)
		}
	}()

	// The in-process sim connector is dev/smoke only and off by default: the
	// default build runs no in-process connector, keeping connector isolation
	// (ADR-0001). Real protocol simulators (EP-009) supersede it.
	if *devSim {
		slog.Warn("dev-sim enabled — in-process sim connector running (non-production, ADR-0001)")
		startDevSim(ctx, js, connRegistry, *devSimInterval)
	}

	slog.Info("gateway started", "gateway_id", *gatewayID, "nats", logging.NATSAddress(*natsURL), "bos-ingress", *bosIngressAddr, "bos-egress", *bosEgressAddr)

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	select {
	case <-stop:
	case <-ctx.Done():
	}
	slog.Info("gateway shutting down")
	if clockGateway != nil {
		clockGateway.RequestStop()
	}
	cancel()
	if clockGateway != nil {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 3*(*clockTimeout))
		select {
		case <-clockSyncDone:
		case <-shutdownCtx.Done():
			slog.Error("clock controller shutdown deadline exceeded")
		}
		if err := clockController.WithRuntimeLease(shutdownCtx, clockGateway.Shutdown); err != nil {
			slog.Error("clock producer stop/drain failed; admission held", "err", err)
		}
		clockWorkerCancel()
		shutdownCancel()
	}
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutCancel()
	if err := httpSrv.Shutdown(shutCtx); err != nil {
		slog.Warn("admin: shutdown error", "err", err)
	}
	if adminSrv != nil {
		adminSrv.Shutdown()
	}
	// Wait for the pipeline (pump, fan-out, uplink final checkpoint, egress) to
	// drain before closing the buffer, so the uplink's final ack-checkpoint lands
	// against a live buffer and no in-flight write hits a closed DB (#27). Bounded
	// so a hung Building OS link cannot block stop past the grace period.
	if !waitTimeout(&pipelineWg, shutdownGrace) {
		slog.Warn("shutdown: pipeline drain timed out; closing buffer", "grace", shutdownGrace)
	}
	buf.Close()
}

// shutdownGrace bounds the pipeline drain on SIGTERM. It exceeds the uplink's
// internal drainGrace so the final checkpoint can complete, and with the admin
// shutdown stays inside the container SIGTERM→SIGKILL window (Docker default 10s).
const shutdownGrace = 6 * time.Second

// waitTimeout waits for wg up to d, returning true if it completed and false on
// timeout — so a stuck goroutine cannot block shutdown indefinitely.
func waitTimeout(wg *sync.WaitGroup, d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// eventsStreamStats adapts the JetStream EVENTS stream to adminapi.StreamStatSource
// so the telemetry payload can surface ingest backlog end-to-end (#47).
type eventsStreamStats struct{ js jetstream.JetStream }

func (e eventsStreamStats) StreamStats(ctx context.Context) (msgs, bytes uint64, err error) {
	s, err := e.js.Stream(ctx, "EVENTS")
	if err != nil {
		return 0, 0, err
	}
	info, err := s.Info(ctx)
	if err != nil {
		return 0, 0, err
	}
	return info.State.Msgs, info.State.Bytes, nil
}

// startDevSim registers and runs the in-process sim connector (dev/smoke only).
// It is invoked only under --dev-sim; the connector runs as a goroutine (no
// container), so its ContainerID stays empty and Docker inspection is skipped.
func startDevSim(ctx context.Context, js jetstream.JetStream, reg *lifecycle.Registry, interval time.Duration) {
	reg.Register(lifecycle.ConnectorSpec{ID: "sim-01", Image: "sim:dev"})
	reg.SetRunning("sim-01", "", true)
	connector := sim.New("sim-01", js, interval, []sim.Point{
		{LocalID: "sim://ahu-01/supply_air_temp", DeviceRef: "sim://ahu-01", Unit: "Cel", BaseValue: 22.0, Amplitude: 3.0},
		{LocalID: "sim://ahu-01/fan_run", DeviceRef: "sim://ahu-01", Unit: "", BaseValue: 1.0, Amplitude: 0.0},
	})
	go connector.Run(ctx)
	// Reflect the connector's lifetime in the registry so the Admin UI does not show
	// sim-01 as running after shutdown.
	go func() {
		<-ctx.Done()
		reg.SetRunning("sim-01", "", false)
	}()
}

// exitIfAmbiguous stops startup when a local point list maps one native address to
// more than one point.
func exitIfAmbiguous(path string, entries []pointlist.Entry) {
	if _, ambiguous := pointlist.SplitAmbiguous(entries, nil); ambiguous != nil {
		slog.Error("point list file is ambiguous", "path", path, "err", ambiguous)
		os.Exit(1)
	}
}

func loadFixtureEntries(path string) ([]pointlist.Entry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var entries []pointlist.Entry
	return entries, json.Unmarshal(data, &entries)
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// envOrDefaultInt reads an integer environment variable, falling back to def
// when unset. A set-but-unparseable value fails fast rather than silently
// reverting to the default (#26).
func envOrDefaultInt(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		slog.Error("invalid integer environment variable", "key", key, "value", v, "err", err)
		os.Exit(1)
	}
	return n
}

// envOrDefaultInt64 is envOrDefaultInt for 64-bit values (byte sizes).
func envOrDefaultInt64(key string, def int64) int64 {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		slog.Error("invalid integer environment variable", "key", key, "value", v, "err", err)
		os.Exit(1)
	}
	return n
}

// envOrDefaultDuration reads a Go duration (e.g. "72h") from env, falling back
// to def when unset; a set-but-unparseable value fails fast (#26).
func envOrDefaultDuration(key string, def time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		slog.Error("invalid duration environment variable", "key", key, "value", v, "err", err)
		os.Exit(1)
	}
	return d
}

// wantsVersion reports whether -version/--version appears among the args before
// a "--" terminator. Deliberately lightweight (no flag parsing) so it can run
// before any environment-dependent configuration.
func wantsVersion(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "-version" || a == "--version" {
			return true
		}
	}
	return false
}

// describeSource picks a label for the startup config summary: label1 if cond1,
// else label2 if cond2, else def. Keeps the summary a flat set of short mode
// strings rather than repeating precedence logic inline.
func describeSource(cond1 bool, label1 string, cond2 bool, label2, def string) string {
	switch {
	case cond1:
		return label1
	case cond2:
		return label2
	default:
		return def
	}
}

// resolveBOSAddr returns override when non-empty, otherwise falls back to bosAddr.
// This allows BOS_INGRESS_ADDR / BOS_EGRESS_ADDR to override the shared BOS_ADDR default.
func resolveBOSAddr(bosAddr, override string) string {
	if override != "" {
		return override
	}
	return bosAddr
}

// parseConnectorMap parses a comma-separated "protocol:connectorID" string into a map.
// Empty string and trailing/extra commas are tolerated (empty entries are skipped).
// Returns an error for malformed entries (missing colon, empty key, or empty value after trim).
func parseConnectorMap(s string) (map[string]string, error) {
	m := make(map[string]string)
	for _, pair := range splitComma(s) { // splitComma handles empty entries and outer whitespace
		k, v, ok := strings.Cut(pair, ":")
		// Lowercased: pointlist.LoadCSV always looks protocols up in lowercase
		// (its own inferred/normalized "bacnet"/"opcua"/"mqtt" values), so a
		// CONNECTOR_MAP entry typed with different casing (a natural env-var
		// convention, e.g. "OPCUA:opcua-01") must still resolve rather than
		// silently missing and falling back to the generic default.
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		if !ok || k == "" || v == "" {
			return nil, fmt.Errorf("invalid connector-map entry %q: must be protocol:connectorID", pair)
		}
		m[k] = v
	}
	return m, nil
}

// provisioningMode selects which provisioning.Client construction main() uses
// (EP-013, ADR-0003).
type provisioningMode string

const (
	// provisioningModeAuto reproduces the historical, pre-EP-013 selection:
	// --provisioning-url if set, else --provisioning-file, else the one-shot
	// --point-list fixture. It is the default so an unset --provisioning-mode
	// changes no existing deployment's behavior.
	provisioningModeAuto provisioningMode = ""
	// provisioningModeFile pins to --provisioning-file only, for the process
	// lifetime; --provisioning-url is never dialed even if also set. This is
	// the explicit "never sync to Building OS" mode offline/dev/E2E/CI
	// deployments depend on.
	provisioningModeFile provisioningMode = "file"
	// provisioningModeURL pins to --provisioning-url only; --provisioning-file
	// is never read even if also set.
	provisioningModeURL provisioningMode = "url"
	// provisioningModeFallback starts from --provisioning-file while
	// --provisioning-url is unreachable and permanently promotes to it on its
	// first success (provisioning.FallbackClient).
	provisioningModeFallback provisioningMode = "fallback"
)

// resolveProvisioningMode validates --provisioning-mode/PROVISIONING_MODE
// against the given --provisioning-url/--provisioning-file values and
// normalizes case/whitespace. It performs no I/O. An empty mode always
// resolves to provisioningModeAuto regardless of which of url/file are set —
// see provisioningModeAuto's doc comment for why that must not fail fast on
// an "incomplete" pair the way the three explicit modes below do.
func resolveProvisioningMode(mode, url, file string) (provisioningMode, error) {
	switch m := provisioningMode(strings.ToLower(strings.TrimSpace(mode))); m {
	case provisioningModeAuto:
		return provisioningModeAuto, nil
	case provisioningModeFile:
		if file == "" {
			return "", fmt.Errorf("--provisioning-mode=file requires --provisioning-file to be set")
		}
		return provisioningModeFile, nil
	case provisioningModeURL:
		if url == "" {
			return "", fmt.Errorf("--provisioning-mode=url requires --provisioning-url to be set")
		}
		return provisioningModeURL, nil
	case provisioningModeFallback:
		if url == "" || file == "" {
			return "", fmt.Errorf("--provisioning-mode=fallback requires both --provisioning-url and --provisioning-file to be set")
		}
		return provisioningModeFallback, nil
	default:
		return "", fmt.Errorf("invalid --provisioning-mode %q: want %q, %q, or %q", mode, provisioningModeFile, provisioningModeURL, provisioningModeFallback)
	}
}

func splitComma(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// gatewayInstaller implements adminapi.ConnectorInstaller by fetching a manifest
// from the Connector Catalog and delegating to lifecycle.Manager.Install.
type gatewayInstaller struct {
	mgr       *lifecycle.Manager
	client    catalog.Client
	verifier  catalog.Verifier
	allowlist []string
	gwVersion string
}

func (gi *gatewayInstaller) Install(ctx context.Context, name string) error {
	m, err := gi.client.Fetch(ctx, name)
	if err != nil {
		return err
	}
	return gi.mgr.Install(ctx, m, gi.verifier, gi.allowlist, gi.gwVersion)
}

// ListAll satisfies adminapi.CatalogSource — lists all connectors available in the catalog.
func (gi *gatewayInstaller) ListAll(ctx context.Context) ([]catalog.Manifest, error) {
	return gi.client.List(ctx)
}

// Update satisfies adminapi.CatalogSource — fetches the latest manifest and applies it.
func (gi *gatewayInstaller) Update(ctx context.Context, id string) error {
	m, err := gi.client.Fetch(ctx, id)
	if err != nil {
		return err
	}
	return gi.mgr.Update(ctx, id, m, gi.verifier, gi.allowlist, gi.gwVersion, 30*time.Second)
}

// bufferCoverage estimates how long an uplink outage a Store-and-Forward buffer of
// capacity frames survives (#246). The gateway does not know the connectors' poll
// intervals, so it assumes their common 60 s default. Release points are virtual and
// produce no telemetry.
func bufferCoverage(capacity int, entries []pointlist.Entry) (points int, covers time.Duration) {
	for _, e := range entries {
		if e.ReleaseOf == "" {
			points++
		}
	}
	if points == 0 {
		return 0, 0
	}
	return points, time.Duration(float64(capacity) / float64(points) * float64(time.Minute)).Round(time.Second)
}
