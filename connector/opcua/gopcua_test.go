// Copyright 2026 nexus-gateway contributors
// SPDX-License-Identifier: Apache-2.0

package opcua

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/server/attrs"
	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testServer is an in-process gopcua server with a few typed variables.
type testServer struct {
	url string
	ns  *server.NodeNameSpace
	// certPEM is the server certificate when security is enabled.
	certPEM []byte
	holders map[string]*holder
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// variable adds a read/write variable with an explicit built-in DataType
// (dataType 0 leaves the server's default, a non-built-in type definition).
func (s *testServer) variable(name string, dataType uint32, value any) *ua.NodeID {
	nid := ua.NewStringNodeID(s.ns.ID(), name)
	a := map[ua.AttributeID]*ua.DataValue{
		ua.AttributeIDNodeClass:       server.DataValueFromValue(uint32(ua.NodeClassVariable)),
		ua.AttributeIDBrowseName:      server.DataValueFromValue(attrs.BrowseName(name)),
		ua.AttributeIDDisplayName:     server.DataValueFromValue(attrs.DisplayName(name, "")),
		ua.AttributeIDAccessLevel:     server.DataValueFromValue(byte(ua.AccessLevelTypeCurrentRead | ua.AccessLevelTypeCurrentWrite)),
		ua.AttributeIDUserAccessLevel: server.DataValueFromValue(byte(ua.AccessLevelTypeCurrentRead | ua.AccessLevelTypeCurrentWrite)),
	}
	if dataType != 0 {
		a[ua.AttributeIDDataType] = server.DataValueFromValue(ua.NewNumericNodeID(0, dataType))
	}
	h := &holder{v: value}
	s.holders[nid.String()] = h
	n := server.NewNode(nid, a, nil, h.dataValue)
	s.ns.AddNode(n)
	s.ns.Objects().AddRef(n, server.RefTypeIDHasComponent, true)
	return nid
}

func (s *testServer) value(t *testing.T, nid *ua.NodeID) any {
	t.Helper()
	dv := s.ns.Node(nid).Value()
	require.NotNil(t, dv)
	return dv.Value.Value()
}

// set changes a value server-side and notifies subscribers. It goes through
// a synchronised holder rather than SetAttribute, which swaps the node's value
// function unsynchronised against the server's own monitored-item goroutines.
func (s *testServer) set(nid *ua.NodeID, v any) {
	h := s.holders[nid.String()]
	h.mu.Lock()
	h.v = v
	h.mu.Unlock()
	s.ns.ChangeNotification(nid)
}

type holder struct {
	mu sync.Mutex
	v  any
}

func (h *holder) dataValue() *ua.DataValue {
	h.mu.Lock()
	defer h.mu.Unlock()
	return server.DataValueFromValue(h.v)
}

func startServer(t *testing.T, secured bool) *testServer {
	t.Helper()
	port := freePort(t)
	opts := []server.Option{
		server.EndPoint("127.0.0.1", port),
		server.EnableSecurity("None", ua.MessageSecurityModeNone),
		server.EnableAuthMode(ua.UserTokenTypeAnonymous),
	}
	ts := &testServer{url: fmt.Sprintf("opc.tcp://127.0.0.1:%d", port), holders: map[string]*holder{}}
	if secured {
		certPEM, key := selfSigned(t, "nexus-test-server", "urn:nexus:test:server")
		block, _ := pem.Decode(certPEM)
		opts = append(opts,
			server.EnableSecurity("Basic256Sha256", ua.MessageSecurityModeSignAndEncrypt),
			server.PrivateKey(key), server.Certificate(block.Bytes))
		ts.certPEM = certPEM
	}
	srv := server.New(opts...)
	ts.ns = server.NewNodeNameSpace(srv, "test")
	root, err := srv.Namespace(0)
	require.NoError(t, err)
	root.Objects().AddRef(ts.ns.Objects(), id.HasComponent, true)

	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, srv.Start(ctx))
	t.Cleanup(func() {
		cancel()
		srv.Close() //nolint:errcheck
	})
	return ts
}

// selfSigned returns a PEM certificate and its RSA key for an OPC-UA
// application with the given application URI.
func selfSigned(t *testing.T, cn, appURI string) ([]byte, *rsa.PrivateKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	u, err := url.Parse(appURI)
	require.NoError(t, err)
	tmpl := x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageDataEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		URIs:                  []*url.URL{u},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), key
}

// clientCertFiles writes a client certificate and a PKCS#8 key (the format
// the Java connector required) and returns their paths.
func clientCertFiles(t *testing.T) (string, string) {
	t.Helper()
	certPEM, key := selfSigned(t, "nexus-test-client", "urn:gopcua:client")
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "client.pem"), filepath.Join(dir, "client.key")
	require.NoError(t, os.WriteFile(certFile, certPEM, 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600))
	return certFile, keyFile
}

func connect(t *testing.T, endpoint string, sec SecurityConfig, trusted string) *GopcuaClient {
	t.Helper()
	c, err := NewGopcuaClient(endpoint, sec, trusted)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, c.Connect(ctx))
	t.Cleanup(func() { c.Close(context.Background()) }) //nolint:errcheck
	return c
}

var anonymous = SecurityConfig{Policy: PolicyNone, Mode: ModeNone, Identity: IdentityAnonymous}

func TestGopcua_ReadBrowseAndHealth(t *testing.T) {
	s := startServer(t, false)
	temp := s.variable("Temp", 0, 21.5)
	run := s.variable("Run", 0, true)
	mode := s.variable("Mode", 0, int32(2))

	c := connect(t, s.url, anonymous, "")
	assert.True(t, c.Connected())

	ctx := context.Background()
	values, err := c.Read(ctx, []string{temp.String(), run.String(), mode.String(), "ns=1;s=Missing"})
	require.NoError(t, err)
	assert.Equal(t, Value{Raw: 21.5, Quality: QualityGood}, values[temp.String()])
	assert.Equal(t, Value{Raw: true, Quality: QualityGood}, values[run.String()])
	assert.Equal(t, Value{Raw: int32(2), Quality: QualityGood}, values[mode.String()])
	assert.Equal(t, QualityBad, values["ns=1;s=Missing"].Quality)

	refs, err := c.Browse(ctx, "i=85")
	require.NoError(t, err)
	assert.NotEmpty(t, refs)

	require.NoError(t, c.Close(ctx))
	assert.False(t, c.Connected())
}

func TestGopcua_SubscriptionDeliversChanges(t *testing.T) {
	s := startServer(t, false)
	temp := s.variable("Temp", 0, 21.5)
	c := connect(t, s.url, anonymous, "")

	var mu sync.Mutex
	var got []Value
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, c.Subscribe(ctx, []string{temp.String()}, func(nodeID string, v Value) {
		if nodeID == temp.String() {
			mu.Lock()
			got = append(got, v)
			mu.Unlock()
		}
	}))
	s.set(temp, 23.0)
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, v := range got {
			if v.Raw == 23.0 {
				return true
			}
		}
		return false
	}, 10*time.Second, 50*time.Millisecond, "the change arrives through the subscription")
}

func TestGopcua_WriteUsesTheNodeDatatype(t *testing.T) {
	s := startServer(t, false)
	ctx := context.Background()
	// DataType attribute names the built-in type.
	damper := s.variable("Damper", id.Boolean, false)
	mode := s.variable("Mode", id.Int32, int32(1))
	level := s.variable("Level", id.Byte, uint8(0))
	sp := s.variable("SP", id.Double, 20.0)
	// No built-in DataType: falls back to the current value's type.
	ratio := s.variable("Ratio", 0, float32(0.5))
	c := connect(t, s.url, anonymous, "")

	require.NoError(t, c.Write(ctx, damper.String(), 1))
	assert.Equal(t, true, s.value(t, damper))
	require.NoError(t, c.Write(ctx, mode.String(), 3))
	assert.Equal(t, int32(3), s.value(t, mode))
	require.NoError(t, c.Write(ctx, level.String(), 200))
	assert.Equal(t, uint8(200), s.value(t, level))
	require.NoError(t, c.Write(ctx, sp.String(), 22.5))
	assert.Equal(t, 22.5, s.value(t, sp))
	require.NoError(t, c.Write(ctx, ratio.String(), 0.25))
	assert.Equal(t, float32(0.25), s.value(t, ratio))

	for _, tc := range []struct {
		node  *ua.NodeID
		value float64
	}{{damper, 2}, {mode, 1.5}, {level, 256}, {level, -1}} {
		err := c.Write(ctx, tc.node.String(), tc.value)
		assert.True(t, errors.Is(err, ErrBadValue), "%s=%v: %v", tc.node, tc.value, err)
	}
	assert.Equal(t, true, s.value(t, damper), "a rejected write sends nothing")
}

func TestGopcua_SecuredChannelAndServerPinning(t *testing.T) {
	s := startServer(t, true)
	temp := s.variable("Temp", 0, 21.5)
	certFile, keyFile := clientCertFiles(t)
	secured := SecurityConfig{Policy: PolicyBasic256Sha256, Mode: ModeSignAndEncrypt, Identity: IdentityAnonymous, CertFile: certFile, KeyFile: keyFile}

	t.Run("Basic256Sha256 SignAndEncrypt reads", func(t *testing.T) {
		c := connect(t, s.url, secured, "")
		values, err := c.Read(context.Background(), []string{temp.String()})
		require.NoError(t, err)
		assert.Equal(t, 21.5, values[temp.String()].Raw)
	})

	t.Run("pinned to the server certificate", func(t *testing.T) {
		trusted := filepath.Join(t.TempDir(), "trusted.pem")
		require.NoError(t, os.WriteFile(trusted, s.certPEM, 0o600))
		connect(t, s.url, secured, trusted)
	})

	t.Run("pinned to another certificate is refused", func(t *testing.T) {
		other, _ := selfSigned(t, "someone-else", "urn:other")
		trusted := filepath.Join(t.TempDir(), "trusted.pem")
		require.NoError(t, os.WriteFile(trusted, other, 0o600))
		c, err := NewGopcuaClient(s.url, secured, trusted)
		require.NoError(t, err)
		err = c.Connect(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not trusted")
		assert.False(t, c.Connected())
	})

	t.Run("no endpoint for the requested policy", func(t *testing.T) {
		sign := secured
		sign.Policy, sign.Mode = PolicyBasic256, ModeSign
		c, err := NewGopcuaClient(s.url, sign, "")
		require.NoError(t, err)
		err = c.Connect(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no server endpoint matches")
	})
}

func TestCoerceWriteValue(t *testing.T) {
	for _, tc := range []struct {
		typeID ua.TypeID
		in     float64
		want   any
	}{
		{ua.TypeIDBoolean, 0, false},
		{ua.TypeIDBoolean, 1, true},
		{ua.TypeIDSByte, -128, int8(-128)},
		{ua.TypeIDUint16, 65535, uint16(65535)},
		{ua.TypeIDInt32, -7, int32(-7)},
		{ua.TypeIDUint32, 7, uint32(7)},
		{ua.TypeIDInt64, 1 << 40, int64(1 << 40)},
		{ua.TypeIDFloat, 1.5, float32(1.5)},
		{ua.TypeIDDouble, 1.25, 1.25},
		{ua.TypeIDString, 3, 3.0}, // unknown: Double, as before
	} {
		got, err := coerceWriteValue(tc.typeID, tc.in)
		require.NoError(t, err, "%s %v", tc.typeID, tc.in)
		assert.Equal(t, tc.want, got, "%s %v", tc.typeID, tc.in)
	}
	for _, tc := range []struct {
		typeID ua.TypeID
		in     float64
	}{
		{ua.TypeIDBoolean, 0.5}, {ua.TypeIDSByte, 128}, {ua.TypeIDByte, -1},
		{ua.TypeIDInt32, 2.5}, {ua.TypeIDUint32, -1}, {ua.TypeIDFloat, 1e39},
		{ua.TypeIDDouble, nanValue()},
	} {
		_, err := coerceWriteValue(tc.typeID, tc.in)
		assert.True(t, errors.Is(err, ErrBadValue), "%s %v: %v", tc.typeID, tc.in, err)
	}
}

func TestLoadClientKeyPair(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, b, 0o600))
		return p
	}
	certPEM, key := selfSigned(t, "c", "urn:c")
	block, _ := pem.Decode(certPEM)
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	_, otherKey := selfSigned(t, "o", "urn:o")
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	ecDER, err := x509.MarshalPKCS8PrivateKey(ecKey)
	require.NoError(t, err)

	pemCert := write("c.pem", certPEM)
	derCert := write("c.der", block.Bytes)
	pkcs8Key := write("k8.pem", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}))
	pkcs1Key := write("k1.pem", pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	otherRSA := write("other.pem", pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(otherKey)}))
	ec := write("ec.pem", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ecDER}))

	for _, tc := range []struct{ cert, key string }{{pemCert, pkcs8Key}, {derCert, pkcs8Key}, {pemCert, pkcs1Key}} {
		der, got, err := loadClientKeyPair(tc.cert, tc.key)
		require.NoError(t, err, "%s + %s", tc.cert, tc.key)
		assert.Equal(t, block.Bytes, der)
		assert.True(t, key.Equal(got))
	}
	for _, tc := range []struct{ cert, key, wantErr string }{
		{pemCert, otherRSA, "does not match"},
		{pemCert, ec, "must be an RSA key"},
		{pkcs8Key, pkcs8Key, "OPCUA_CLIENT_CERT_FILE"},
		{pemCert, derCert, "not a PEM private key"},
		{filepath.Join(dir, "missing"), pkcs8Key, "OPCUA_CLIENT_CERT_FILE"},
	} {
		_, _, err := loadClientKeyPair(tc.cert, tc.key)
		require.Error(t, err)
		assert.Contains(t, err.Error(), tc.wantErr)
	}
}
