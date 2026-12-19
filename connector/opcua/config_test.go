// Copyright 2026 nexus-gateway contributors
// SPDX-License-Identifier: Apache-2.0

package opcua

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func baseEnv() map[string]string {
	return map[string]string{"CONNECTOR_ID": "opcua-01", "OPCUA_ENDPOINT": "opc.tcp://sim:4840"}
}

func TestConfigFromEnv_Defaults(t *testing.T) {
	cfg, err := ConfigFromEnv(envOf(baseEnv()))
	require.NoError(t, err)
	assert.Equal(t, "nats://localhost:4222", cfg.NATSURL)
	assert.Equal(t, "opcua-server", cfg.DeviceRef)
	assert.Equal(t, 60*time.Second, cfg.PollInterval)
	assert.Equal(t, 10*time.Second, cfg.WriteTimeout)
	assert.Empty(t, cfg.Points)
	assert.Equal(t, SecurityConfig{Policy: PolicyNone, Mode: ModeNone, Identity: IdentityAnonymous}, cfg.Security)
}

func TestConfigFromEnv_Points(t *testing.T) {
	env := baseEnv()
	env["OPCUA_DEVICE_REF"] = "ahu-01"
	env["OPCUA_POLL_INTERVAL"] = "0.5"
	env["OPCUA_POINTS"] = `[
		{"local_id":"ns=2;s=PT001","unit":"Cel"},
		{"local_id":"ns=2;s=PT004","device_ref":"ahu-02","writable":true,"method_node_id":"ns=2;s=SetDamper"}
	]`
	cfg, err := ConfigFromEnv(envOf(env))
	require.NoError(t, err)
	assert.Equal(t, 500*time.Millisecond, cfg.PollInterval)
	assert.Equal(t, []PointConfig{
		{LocalID: "ns=2;s=PT001", DeviceRef: "ahu-01", Unit: "Cel"},
		{LocalID: "ns=2;s=PT004", DeviceRef: "ahu-02", Writable: true, MethodNodeID: "ns=2;s=SetDamper"},
	}, cfg.Points)
}

func TestConfigFromEnv_Rejects(t *testing.T) {
	for name, tc := range map[string]struct {
		key, value, wantErr string
	}{
		"missing connector id": {"CONNECTOR_ID", "", "CONNECTOR_ID"},
		"missing endpoint":     {"OPCUA_ENDPOINT", "", "OPCUA_ENDPOINT"},
		"zero poll interval":   {"OPCUA_POLL_INTERVAL", "0", "OPCUA_POLL_INTERVAL"},
		"bad write timeout":    {"OPCUA_WRITE_TIMEOUT", "abc", "OPCUA_WRITE_TIMEOUT"},
		"points not JSON":      {"OPCUA_POINTS", "{", "OPCUA_POINTS"},
		"point without id":     {"OPCUA_POINTS", `[{"unit":"Cel"}]`, "local_id"},
		"invalid node id":      {"OPCUA_POINTS", `[{"local_id":"nonsense;;"}]`, "invalid NodeId"},
		"duplicate node id":    {"OPCUA_POINTS", `[{"local_id":"ns=2;s=A"},{"local_id":"ns=2;s=A"}]`, "duplicate"},
	} {
		t.Run(name, func(t *testing.T) {
			env := baseEnv()
			env[tc.key] = tc.value
			_, err := ConfigFromEnv(envOf(env))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestSecurityFromEnv(t *testing.T) {
	cert := map[string]string{"OPCUA_CLIENT_CERT_FILE": "/c.pem", "OPCUA_CLIENT_KEY_FILE": "/k.pem"}
	with := func(extra ...map[string]string) map[string]string {
		m := map[string]string{}
		for _, e := range extra {
			for k, v := range e {
				m[k] = v
			}
		}
		return m
	}
	for name, tc := range map[string]struct {
		env     map[string]string
		want    SecurityConfig
		wantErr string
	}{
		"secured policy defaults to SignAndEncrypt": {
			env:  with(map[string]string{"OPCUA_SECURITY_POLICY": "basic256sha256"}, cert),
			want: SecurityConfig{Policy: PolicyBasic256Sha256, Mode: ModeSignAndEncrypt, Identity: IdentityAnonymous, CertFile: "/c.pem", KeyFile: "/k.pem"},
		},
		"explicit Sign": {
			env:  with(map[string]string{"OPCUA_SECURITY_POLICY": "Basic256", "OPCUA_SECURITY_MODE": "sign"}, cert),
			want: SecurityConfig{Policy: PolicyBasic256, Mode: ModeSign, Identity: IdentityAnonymous, CertFile: "/c.pem", KeyFile: "/k.pem"},
		},
		"username inferred from credentials": {
			env:  map[string]string{"OPCUA_USERNAME": "op", "OPCUA_PASSWORD": "pw"},
			want: SecurityConfig{Policy: PolicyNone, Mode: ModeNone, Identity: IdentityUsername, Username: "op", Password: "pw"},
		},
		"x509 on a None channel needs only the certificate": {
			env:  with(map[string]string{"OPCUA_IDENTITY": "X509"}, cert),
			want: SecurityConfig{Policy: PolicyNone, Mode: ModeNone, Identity: IdentityX509, CertFile: "/c.pem", KeyFile: "/k.pem"},
		},
		"unknown policy":               {env: map[string]string{"OPCUA_SECURITY_POLICY": "Aes"}, wantErr: "OPCUA_SECURITY_POLICY"},
		"unknown mode":                 {env: map[string]string{"OPCUA_SECURITY_MODE": "Encrypt"}, wantErr: "OPCUA_SECURITY_MODE"},
		"mode without policy":          {env: map[string]string{"OPCUA_SECURITY_MODE": "Sign"}, wantErr: "requires OPCUA_SECURITY_POLICY"},
		"policy with mode None":        {env: with(map[string]string{"OPCUA_SECURITY_POLICY": "Basic256Sha256", "OPCUA_SECURITY_MODE": "None"}, cert), wantErr: "None cannot be used"},
		"unknown identity":             {env: map[string]string{"OPCUA_IDENTITY": "token"}, wantErr: "OPCUA_IDENTITY"},
		"username without password":    {env: map[string]string{"OPCUA_USERNAME": "op"}, wantErr: "OPCUA_PASSWORD"},
		"password without username":    {env: map[string]string{"OPCUA_PASSWORD": "pw"}, wantErr: "OPCUA_USERNAME"},
		"username identity, no user":   {env: map[string]string{"OPCUA_IDENTITY": "username"}, wantErr: "OPCUA_USERNAME"},
		"secured channel without cert": {env: map[string]string{"OPCUA_SECURITY_POLICY": "Basic256Sha256"}, wantErr: "OPCUA_CLIENT_CERT_FILE"},
		"x509 without key":             {env: map[string]string{"OPCUA_IDENTITY": "x509", "OPCUA_CLIENT_CERT_FILE": "/c.pem"}, wantErr: "OPCUA_CLIENT_KEY_FILE"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := SecurityFromEnv(envOf(tc.env))
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
