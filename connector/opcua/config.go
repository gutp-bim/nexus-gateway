// Copyright 2026 nexus-gateway contributors
// SPDX-License-Identifier: Apache-2.0

// Package opcua is the OPC-UA connector (ADR-0011): it reads configured nodes
// from one OPC-UA server, publishes them as Common Events on
// evt.opcua.<connector_id>, and executes write commands from
// cmd.opcua.<connector_id>. Its environment and NATS contract match the Java
// connector it replaces (docs/connector-spec.md).
package opcua

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gopcua/opcua/ua"
)

// Security policies accepted in OPCUA_SECURITY_POLICY, by their exact label.
const (
	PolicyNone           = "None"
	PolicyBasic128Rsa15  = "Basic128Rsa15"
	PolicyBasic256       = "Basic256"
	PolicyBasic256Sha256 = "Basic256Sha256"
)

// Message security modes accepted in OPCUA_SECURITY_MODE.
const (
	ModeNone           = "None"
	ModeSign           = "Sign"
	ModeSignAndEncrypt = "SignAndEncrypt"
)

// User identity token types accepted in OPCUA_IDENTITY.
const (
	IdentityAnonymous = "anonymous"
	IdentityUsername  = "username"
	IdentityX509      = "x509"
)

var (
	policies = []string{PolicyNone, PolicyBasic128Rsa15, PolicyBasic256, PolicyBasic256Sha256}
	modes    = []string{ModeNone, ModeSign, ModeSignAndEncrypt}
)

// SecurityConfig is the channel security and user identity, resolved and
// validated from the environment.
type SecurityConfig struct {
	Policy   string // one of the Policy* labels
	Mode     string // one of the Mode* labels
	Identity string // one of the Identity* values
	Username string
	Password string
	CertFile string // PEM application (and x509 user) certificate
	KeyFile  string // PEM private key (PKCS#8 or PKCS#1)
}

// Secured reports whether a secured channel (policy other than None) is requested.
func (s SecurityConfig) Secured() bool { return s.Policy != PolicyNone }

// PointConfig is one configured node.
type PointConfig struct {
	LocalID      string // NodeId string, e.g. ns=2;s=PT001
	DeviceRef    string
	Unit         string
	Writable     bool
	MethodNodeID string // non-empty: writes call this method on LocalID instead of writing Value
}

// Config is the connector configuration.
type Config struct {
	ConnectorID  string
	NATSURL      string
	Endpoint     string
	DeviceRef    string
	Points       []PointConfig
	PollInterval time.Duration
	WriteTimeout time.Duration
	Security     SecurityConfig
}

type pointEnv struct {
	LocalID      string  `json:"local_id"`
	DeviceRef    *string `json:"device_ref"`
	Unit         string  `json:"unit"`
	Writable     bool    `json:"writable"`
	MethodNodeID string  `json:"method_node_id"`
}

// ConfigFromEnv reads the connector configuration through getenv (os.Getenv
// in production). Errors name the offending variable.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	get := func(key string) string { return strings.TrimSpace(getenv(key)) }
	orDefault := func(key, def string) string {
		if v := get(key); v != "" {
			return v
		}
		return def
	}

	cfg := Config{
		ConnectorID: get("CONNECTOR_ID"),
		NATSURL:     orDefault("NATS_URL", "nats://localhost:4222"),
		Endpoint:    get("OPCUA_ENDPOINT"),
		DeviceRef:   orDefault("OPCUA_DEVICE_REF", "opcua-server"),
	}
	if cfg.ConnectorID == "" {
		return Config{}, errors.New("missing env var: CONNECTOR_ID")
	}
	if cfg.Endpoint == "" {
		return Config{}, errors.New("missing env var: OPCUA_ENDPOINT")
	}
	var err error
	if cfg.PollInterval, err = positiveSeconds("OPCUA_POLL_INTERVAL", orDefault("OPCUA_POLL_INTERVAL", "60")); err != nil {
		return Config{}, err
	}
	if cfg.WriteTimeout, err = positiveSeconds("OPCUA_WRITE_TIMEOUT", orDefault("OPCUA_WRITE_TIMEOUT", "10")); err != nil {
		return Config{}, err
	}
	if cfg.Points, err = parsePoints(orDefault("OPCUA_POINTS", "[]"), cfg.DeviceRef); err != nil {
		return Config{}, err
	}
	if cfg.Security, err = SecurityFromEnv(getenv); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// positiveSeconds parses a (possibly fractional) number of seconds.
func positiveSeconds(key, raw string) (time.Duration, error) {
	secs, err := strconv.ParseFloat(raw, 64)
	if err != nil || !(secs > 0) || secs > 1e9 {
		return 0, fmt.Errorf("%s must be a positive number of seconds, got %q", key, raw)
	}
	return time.Duration(secs * float64(time.Second)), nil
}

func parsePoints(raw, defaultDeviceRef string) ([]PointConfig, error) {
	var entries []pointEnv
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, fmt.Errorf("OPCUA_POINTS: invalid JSON: %w", err)
	}
	points := make([]PointConfig, 0, len(entries))
	seen := make(map[string]bool, len(entries))
	for i, e := range entries {
		if strings.TrimSpace(e.LocalID) == "" {
			return nil, fmt.Errorf("OPCUA_POINTS: entry %d is missing required local_id", i)
		}
		// Fail fast on an unparseable NodeId instead of at subscribe time.
		if _, err := ua.ParseNodeID(e.LocalID); err != nil {
			return nil, fmt.Errorf("OPCUA_POINTS: entry %d: invalid NodeId %q: %w", i, e.LocalID, err)
		}
		if e.MethodNodeID != "" {
			if _, err := ua.ParseNodeID(e.MethodNodeID); err != nil {
				return nil, fmt.Errorf("OPCUA_POINTS: entry %d: invalid method_node_id %q: %w", i, e.MethodNodeID, err)
			}
		}
		if seen[e.LocalID] {
			return nil, fmt.Errorf("OPCUA_POINTS: duplicate local_id %q", e.LocalID)
		}
		seen[e.LocalID] = true
		deviceRef := defaultDeviceRef
		if e.DeviceRef != nil {
			deviceRef = *e.DeviceRef
		}
		points = append(points, PointConfig{
			LocalID:      e.LocalID,
			DeviceRef:    deviceRef,
			Unit:         e.Unit,
			Writable:     e.Writable,
			MethodNodeID: e.MethodNodeID,
		})
	}
	return points, nil
}

// SecurityFromEnv resolves and validates the security configuration with the
// same rules and defaults as the Java connector's SecurityConfig.
func SecurityFromEnv(getenv func(string) string) (SecurityConfig, error) {
	val := func(key string) string { return strings.TrimSpace(getenv(key)) }
	policyRaw, modeRaw, identityRaw := val("OPCUA_SECURITY_POLICY"), val("OPCUA_SECURITY_MODE"), val("OPCUA_IDENTITY")
	s := SecurityConfig{
		Username: val("OPCUA_USERNAME"),
		Password: val("OPCUA_PASSWORD"),
		CertFile: val("OPCUA_CLIENT_CERT_FILE"),
		KeyFile:  val("OPCUA_CLIENT_KEY_FILE"),
	}

	s.Policy = PolicyNone
	if policyRaw != "" {
		var ok bool
		if s.Policy, ok = matchLabel(policyRaw, policies); !ok {
			return SecurityConfig{}, fmt.Errorf("OPCUA_SECURITY_POLICY: unknown value %q (accepted: %s)", policyRaw, strings.Join(policies, ", "))
		}
	}

	switch {
	case modeRaw != "":
		var ok bool
		if s.Mode, ok = matchLabel(modeRaw, modes); !ok {
			return SecurityConfig{}, fmt.Errorf("OPCUA_SECURITY_MODE: unknown value %q (accepted: %s)", modeRaw, strings.Join(modes, ", "))
		}
	case s.Policy == PolicyNone:
		s.Mode = ModeNone
	default:
		s.Mode = ModeSignAndEncrypt
	}
	if s.Mode != ModeNone && s.Policy == PolicyNone {
		return SecurityConfig{}, fmt.Errorf("OPCUA_SECURITY_MODE: %s requires OPCUA_SECURITY_POLICY != None", s.Mode)
	}
	if s.Mode == ModeNone && s.Policy != PolicyNone {
		return SecurityConfig{}, fmt.Errorf("OPCUA_SECURITY_MODE: None cannot be used with OPCUA_SECURITY_POLICY=%s", s.Policy)
	}

	switch strings.ToLower(identityRaw) {
	case "":
		s.Identity = IdentityAnonymous
		if s.Username != "" {
			s.Identity = IdentityUsername
		}
	case IdentityAnonymous, IdentityUsername, IdentityX509:
		s.Identity = strings.ToLower(identityRaw)
	default:
		return SecurityConfig{}, fmt.Errorf("OPCUA_IDENTITY: unknown value %q (accepted: anonymous, username, x509)", identityRaw)
	}

	if s.Username != "" && s.Password == "" {
		return SecurityConfig{}, errors.New("missing env var: OPCUA_PASSWORD (OPCUA_USERNAME requires OPCUA_PASSWORD)")
	}
	if s.Password != "" && s.Username == "" {
		return SecurityConfig{}, errors.New("missing env var: OPCUA_USERNAME (OPCUA_PASSWORD requires OPCUA_USERNAME)")
	}
	if s.Identity == IdentityUsername && s.Username == "" {
		return SecurityConfig{}, errors.New("missing env var: OPCUA_USERNAME (OPCUA_IDENTITY=username requires OPCUA_USERNAME)")
	}

	if s.Secured() || s.Identity == IdentityX509 {
		reason := "OPCUA_IDENTITY=x509 requires a client certificate"
		if s.Secured() {
			reason = "a secured channel needs a client application certificate"
		}
		if s.CertFile == "" {
			return SecurityConfig{}, fmt.Errorf("missing env var: OPCUA_CLIENT_CERT_FILE (%s)", reason)
		}
		if s.KeyFile == "" {
			return SecurityConfig{}, fmt.Errorf("missing env var: OPCUA_CLIENT_KEY_FILE (%s)", reason)
		}
	}
	return s, nil
}

func matchLabel(raw string, labels []string) (string, bool) {
	for _, l := range labels {
		if strings.EqualFold(l, raw) {
			return l, true
		}
	}
	return "", false
}
