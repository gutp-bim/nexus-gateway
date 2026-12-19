// Copyright 2026 nexus-gateway contributors
// SPDX-License-Identifier: Apache-2.0

// Command opcua-connector is the OPC-UA connector (ADR-0011). Configuration
// is by environment, as documented in docs/connector-spec.md.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	opcuaconn "nexus-gateway/connector/opcua"
	"nexus-gateway/connector/sdk"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	os.Exit(run())
}

func run() int {
	sigCtx, stopNotify := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stopNotify()

	cfg, err := opcuaconn.ConfigFromEnv(os.Getenv)
	if err != nil {
		slog.Error("opcua: invalid configuration", "err", err)
		return 1
	}
	slog.SetDefault(slog.Default().With("connector_id", cfg.ConnectorID))
	slog.Info("opcua: starting", "endpoint", cfg.Endpoint, "points", len(cfg.Points),
		"policy", cfg.Security.Policy, "mode", cfg.Security.Mode, "identity", cfg.Security.Identity)

	client, err := opcuaconn.NewGopcuaClient(cfg.Endpoint, cfg.Security, os.Getenv("OPCUA_TRUSTED_SERVER_CERT_FILE"))
	if err != nil {
		slog.Error("opcua: invalid configuration", "err", err)
		return 1
	}

	nc, err := nats.Connect(cfg.NATSURL,
		nats.RetryOnFailedConnect(true),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(2*time.Second),
	)
	if err != nil {
		slog.Error("opcua: NATS connect failed", "err", err)
		return 1
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		slog.Error("opcua: JetStream init failed", "err", err)
		return 1
	}

	ctx, cancel := context.WithCancel(sigCtx)
	defer cancel()

	connector := opcuaconn.New(cfg, client, func(ctx context.Context, subject string, data []byte) error {
		_, err := js.Publish(ctx, subject, data)
		return err
	})

	healthPort := os.Getenv("HEALTH_PORT")
	if healthPort == "" {
		healthPort = "8080"
	}
	health := sdk.StartHealthServer(":"+healthPort, connector.Healthy, connector.Metrics)
	defer health.Shutdown(context.Background())

	sub, err := nc.Subscribe(connector.CommandSubject(), func(msg *nats.Msg) {
		go connector.HandleCommand(ctx, msg)
	})
	if err != nil {
		slog.Error("opcua: command subscribe failed", "subject", connector.CommandSubject(), "err", err)
		return 1
	}
	defer sub.Unsubscribe() //nolint:errcheck
	slog.Info("opcua: write handler subscribed", "subject", connector.CommandSubject())

	// The gateway owns the EVENTS stream; wait for it so no events are lost.
	if err := sdk.AwaitStream(ctx, js, "EVENTS", 5*time.Second); err != nil {
		slog.Info("opcua: shutting down before the EVENTS stream was ready")
		return 0
	}

	if err := connector.Run(ctx); err != nil {
		slog.Error("opcua: connector failed", "err", err)
		return 1
	}
	return 0
}
