// Copyright 2026 nexus-gateway contributors
// SPDX-License-Identifier: Apache-2.0

package opcua

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"
)

// Subscription and monitoring parameters, as in the Java connector.
const (
	publishingInterval = time.Second
	samplingInterval   = 250 // ms
	monitorQueueSize   = 10
)

// GopcuaClient implements Client on github.com/gopcua/opcua.
type GopcuaClient struct {
	endpoint string
	security SecurityConfig
	// trustedServerCerts, when non-empty, pins the server certificate: the
	// endpoint's certificate must equal one of them or chain to one.
	trustedServerCerts []*x509.Certificate

	mu        sync.Mutex
	c         *opcua.Client
	connected atomic.Bool
}

// NewGopcuaClient returns a client for endpoint. trustedServerCertFile is an
// optional PEM bundle that pins the server certificate on secured channels.
func NewGopcuaClient(endpoint string, security SecurityConfig, trustedServerCertFile string) (*GopcuaClient, error) {
	g := &GopcuaClient{endpoint: endpoint, security: security}
	if trustedServerCertFile != "" {
		certs, err := loadCertificates(trustedServerCertFile)
		if err != nil {
			return nil, fmt.Errorf("OPCUA_TRUSTED_SERVER_CERT_FILE: %w", err)
		}
		g.trustedServerCerts = certs
	}
	return g, nil
}

// Connect selects the endpoint matching the configured policy and mode,
// applies the identity, and opens the session. gopcua reconnects (and
// restores subscriptions) on its own afterwards; Connected tracks that.
func (g *GopcuaClient) Connect(ctx context.Context) error {
	g.connected.Store(false)
	endpoints, err := opcua.GetEndpoints(ctx, g.endpoint)
	if err != nil {
		return fmt.Errorf("get endpoints from %s: %w", g.endpoint, err)
	}
	ep, err := opcua.SelectEndpoint(endpoints, g.security.Policy, ua.MessageSecurityModeFromString(g.security.Mode))
	if err != nil {
		return fmt.Errorf("no server endpoint matches OPCUA_SECURITY_POLICY=%s / OPCUA_SECURITY_MODE=%s at %s: %w",
			g.security.Policy, g.security.Mode, g.endpoint, err)
	}
	slog.Info("opcua: endpoint selected", "offered", len(endpoints), "policy", g.security.Policy, "mode", g.security.Mode)
	// Dial the configured address: servers often advertise a hostname the
	// connector cannot resolve (e.g. the container's own name).
	ep.EndpointURL = g.endpoint

	if g.security.Secured() {
		if err := g.checkServerCertificate(ep.ServerCertificate); err != nil {
			return err
		}
	}

	opts, err := g.options(ep)
	if err != nil {
		return err
	}
	c, err := opcua.NewClient(g.endpoint, opts...)
	if err != nil {
		return fmt.Errorf("create client: %w", err)
	}
	if err := c.Connect(ctx); err != nil {
		return fmt.Errorf("connect to %s: %w", g.endpoint, err)
	}
	g.mu.Lock()
	g.c = c
	g.mu.Unlock()
	g.connected.Store(c.State() == opcua.Connected)
	slog.Info("opcua: connected", "endpoint", g.endpoint)
	return nil
}

func (g *GopcuaClient) options(ep *ua.EndpointDescription) ([]opcua.Option, error) {
	opts := []opcua.Option{
		opcua.SecurityPolicy(g.security.Policy),
		opcua.SecurityModeString(g.security.Mode),
		opcua.AutoReconnect(true),
		opcua.ReconnectInterval(2 * time.Second),
		opcua.StateChangedFunc(func(s opcua.ConnState) {
			was := g.connected.Swap(s == opcua.Connected)
			if was && s != opcua.Connected {
				slog.Warn("opcua: session inactive — /health now degraded until reconnect", "state", s.String())
			} else if !was && s == opcua.Connected {
				slog.Info("opcua: session active")
			}
		}),
	}

	var cert []byte
	var key *rsa.PrivateKey
	if g.security.Secured() || g.security.Identity == IdentityX509 {
		var err error
		if cert, key, err = loadClientKeyPair(g.security.CertFile, g.security.KeyFile); err != nil {
			return nil, err
		}
		opts = append(opts, opcua.Certificate(cert), opcua.PrivateKey(key))
	}

	switch g.security.Identity {
	case IdentityUsername:
		opts = append(opts, opcua.AuthUsername(g.security.Username, g.security.Password),
			opcua.SecurityFromEndpoint(ep, ua.UserTokenTypeUserName))
	case IdentityX509:
		opts = append(opts, opcua.AuthCertificate(cert), opcua.AuthPrivateKey(key),
			opcua.SecurityFromEndpoint(ep, ua.UserTokenTypeCertificate))
	default:
		opts = append(opts, opcua.AuthAnonymous(), opcua.SecurityFromEndpoint(ep, ua.UserTokenTypeAnonymous))
	}
	return opts, nil
}

// loadClientKeyPair reads the client certificate (PEM or DER, as the Java
// connector accepted) and its RSA private key (PEM, PKCS#8 or PKCS#1), and
// checks that they belong together.
func loadClientKeyPair(certFile, keyFile string) ([]byte, *rsa.PrivateKey, error) {
	raw, err := os.ReadFile(certFile)
	if err != nil {
		return nil, nil, fmt.Errorf("OPCUA_CLIENT_CERT_FILE: %w", err)
	}
	der := raw
	if block, _ := pem.Decode(raw); block != nil {
		der = block.Bytes
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, fmt.Errorf("OPCUA_CLIENT_CERT_FILE: not a PEM or DER certificate: %w", err)
	}
	raw, err = os.ReadFile(keyFile)
	if err != nil {
		return nil, nil, fmt.Errorf("OPCUA_CLIENT_KEY_FILE: %w", err)
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, nil, errors.New("OPCUA_CLIENT_KEY_FILE: not a PEM private key")
	}
	var parsed any
	if parsed, err = x509.ParsePKCS8PrivateKey(block.Bytes); err != nil {
		if parsed, err = x509.ParsePKCS1PrivateKey(block.Bytes); err != nil {
			return nil, nil, errors.New("OPCUA_CLIENT_KEY_FILE: not a PKCS#8 or PKCS#1 private key")
		}
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, nil, errors.New("OPCUA_CLIENT_KEY_FILE: the client key must be an RSA key")
	}
	if pub, ok := cert.PublicKey.(*rsa.PublicKey); !ok || !pub.Equal(&key.PublicKey) {
		return nil, nil, errors.New("OPCUA_CLIENT_KEY_FILE: the key does not match OPCUA_CLIENT_CERT_FILE")
	}
	return der, key, nil
}

// checkServerCertificate applies OPCUA_TRUSTED_SERVER_CERT_FILE. Without it the
// server certificate is accepted unchecked, as the Java connector did, and a
// warning says so.
func (g *GopcuaClient) checkServerCertificate(der []byte) error {
	if len(g.trustedServerCerts) == 0 {
		slog.Warn("opcua: server certificate is not verified — set OPCUA_TRUSTED_SERVER_CERT_FILE to pin it")
		return nil
	}
	server, err := x509.ParseCertificate(der)
	if err != nil {
		return fmt.Errorf("opcua: cannot parse the server certificate: %w", err)
	}
	pool := x509.NewCertPool()
	for _, t := range g.trustedServerCerts {
		if bytes.Equal(t.Raw, server.Raw) {
			return nil
		}
		pool.AddCert(t)
	}
	if _, err := server.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		return fmt.Errorf("opcua: server certificate %q is not trusted by OPCUA_TRUSTED_SERVER_CERT_FILE: %w", server.Subject.String(), err)
	}
	return nil
}

func loadCertificates(file string) ([]*x509.Certificate, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var certs []*x509.Certificate
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		certs = append(certs, cert)
	}
	if len(certs) == 0 {
		return nil, fmt.Errorf("no PEM certificate found in %s", file)
	}
	return certs, nil
}

// Connected reports whether the session is active.
func (g *GopcuaClient) Connected() bool { return g.connected.Load() }

func (g *GopcuaClient) client() (*opcua.Client, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.c == nil {
		return nil, errors.New("opcua: not connected")
	}
	return g.c, nil
}

// Browse lists objects and variables referenced hierarchically from root.
func (g *GopcuaClient) Browse(ctx context.Context, root string) ([]BrowseRef, error) {
	c, err := g.client()
	if err != nil {
		return nil, err
	}
	rootID, err := ua.ParseNodeID(root)
	if err != nil {
		return nil, err
	}
	res, err := c.Browse(ctx, &ua.BrowseRequest{
		NodesToBrowse: []*ua.BrowseDescription{{
			NodeID:          rootID,
			BrowseDirection: ua.BrowseDirectionForward,
			ReferenceTypeID: ua.NewNumericNodeID(0, id.HierarchicalReferences),
			IncludeSubtypes: true,
			NodeClassMask:   uint32(ua.NodeClassObject | ua.NodeClassVariable),
			ResultMask:      uint32(ua.BrowseResultMaskAll),
		}},
	})
	if err != nil {
		return nil, err
	}
	var refs []BrowseRef
	for _, r := range res.Results {
		if r.StatusCode != ua.StatusOK {
			return nil, fmt.Errorf("browse %s: %s", root, r.StatusCode)
		}
		for _, ref := range r.References {
			name := ""
			if ref.DisplayName != nil {
				name = ref.DisplayName.Text
			}
			refs = append(refs, BrowseRef{NodeID: ref.NodeID.NodeID.String(), DisplayName: name})
		}
	}
	return refs, nil
}

// Read reads the Value attribute of each node with source timestamps.
func (g *GopcuaClient) Read(ctx context.Context, nodeIDs []string) (map[string]Value, error) {
	c, err := g.client()
	if err != nil {
		return nil, err
	}
	req := &ua.ReadRequest{TimestampsToReturn: ua.TimestampsToReturnSource}
	for _, n := range nodeIDs {
		nid, err := ua.ParseNodeID(n)
		if err != nil {
			return nil, err
		}
		req.NodesToRead = append(req.NodesToRead, &ua.ReadValueID{NodeID: nid, AttributeID: ua.AttributeIDValue})
	}
	res, err := c.Read(ctx, req)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Value, len(nodeIDs))
	for i := 0; i < len(nodeIDs) && i < len(res.Results); i++ {
		out[nodeIDs[i]] = toValue(res.Results[i])
	}
	return out, nil
}

// Subscribe monitors the nodes' values and delivers changes to onValue until
// ctx is cancelled.
func (g *GopcuaClient) Subscribe(ctx context.Context, nodeIDs []string, onValue func(string, Value)) error {
	c, err := g.client()
	if err != nil {
		return err
	}
	notifyCh := make(chan *opcua.PublishNotificationData, 64)
	sub, err := c.Subscribe(ctx, &opcua.SubscriptionParameters{Interval: publishingInterval}, notifyCh)
	if err != nil {
		return fmt.Errorf("create subscription: %w", err)
	}

	// Client handle i+1 maps a notification back to nodeIDs[i].
	reqs := make([]*ua.MonitoredItemCreateRequest, 0, len(nodeIDs))
	for i, n := range nodeIDs {
		nid, err := ua.ParseNodeID(n)
		if err != nil {
			return err
		}
		req := opcua.NewMonitoredItemCreateRequestWithDefaults(nid, ua.AttributeIDValue, uint32(i+1))
		req.RequestedParameters.SamplingInterval = samplingInterval
		req.RequestedParameters.QueueSize = monitorQueueSize
		req.RequestedParameters.DiscardOldest = true
		reqs = append(reqs, req)
	}
	res, err := sub.Monitor(ctx, ua.TimestampsToReturnBoth, reqs...)
	if err != nil {
		return fmt.Errorf("create monitored items: %w", err)
	}
	for i, r := range res.Results {
		if i < len(nodeIDs) && r.StatusCode != ua.StatusOK {
			slog.Warn("opcua: failed to monitor node", "node", nodeIDs[i], "status", r.StatusCode.Error())
		}
	}

	go func() {
		defer func() {
			cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = sub.Cancel(cctx)
		}()
		for {
			select {
			case <-ctx.Done():
				return
			case n := <-notifyCh:
				if n.Error != nil {
					slog.Warn("opcua: subscription notification error", "err", n.Error)
					continue
				}
				dc, ok := n.Value.(*ua.DataChangeNotification)
				if !ok {
					continue
				}
				for _, item := range dc.MonitoredItems {
					h := int(item.ClientHandle) - 1
					if h < 0 || h >= len(nodeIDs) || item.Value == nil {
						continue
					}
					onValue(nodeIDs[h], toValue(item.Value))
				}
			}
		}
	}()
	return nil
}

// Write writes value to the node's Value attribute in the node's datatype.
func (g *GopcuaClient) Write(ctx context.Context, nodeID string, value float64) error {
	c, err := g.client()
	if err != nil {
		return err
	}
	nid, err := ua.ParseNodeID(nodeID)
	if err != nil {
		return err
	}
	typeID, err := g.valueType(ctx, c, nid)
	if err != nil {
		return err
	}
	v, err := coerceWriteValue(typeID, value)
	if err != nil {
		return fmt.Errorf("%s: %w", nodeID, err)
	}
	variant, err := ua.NewVariant(v)
	if err != nil {
		return fmt.Errorf("%s: %w: %v", nodeID, ErrBadValue, err)
	}
	res, err := c.Write(ctx, &ua.WriteRequest{NodesToWrite: []*ua.WriteValue{{
		NodeID:      nid,
		AttributeID: ua.AttributeIDValue,
		Value:       &ua.DataValue{EncodingMask: ua.DataValueValue, Value: variant},
	}}})
	if err != nil {
		return err
	}
	if len(res.Results) == 0 {
		return fmt.Errorf("write returned no results for %s", nodeID)
	}
	if sc := res.Results[0]; sc != ua.StatusOK && !isGood(sc) {
		return fmt.Errorf("write bad status %s for %s", sc.Error(), nodeID)
	}
	return nil
}

// valueType resolves the built-in type to write: the DataType attribute when
// it names a built-in scalar type, otherwise the type of the current value,
// otherwise Double (the Java connector's only type).
func (g *GopcuaClient) valueType(ctx context.Context, c *opcua.Client, nid *ua.NodeID) (ua.TypeID, error) {
	res, err := c.Read(ctx, &ua.ReadRequest{NodesToRead: []*ua.ReadValueID{
		{NodeID: nid, AttributeID: ua.AttributeIDDataType},
		{NodeID: nid, AttributeID: ua.AttributeIDValue},
	}})
	if err != nil {
		return 0, err
	}
	if len(res.Results) == 2 {
		if dt := res.Results[0]; isGood(dt.Status) && dt.Value != nil {
			var dtID *ua.NodeID
			switch x := dt.Value.Value().(type) {
			case *ua.NodeID:
				dtID = x
			case *ua.ExpandedNodeID:
				dtID = x.NodeID
			}
			if dtID != nil && dtID.Namespace() == 0 {
				if t := ua.TypeID(dtID.IntID()); t >= ua.TypeIDBoolean && t <= ua.TypeIDDouble {
					return t, nil
				}
			}
		}
		if cur := res.Results[1]; isGood(cur.Status) && cur.Value != nil && cur.Value.Type() != 0 {
			return cur.Value.Type(), nil
		}
	}
	return ua.TypeIDDouble, nil
}

// coerceWriteValue converts a command's float to the Go type gopcua encodes as
// typeID. Booleans take 0 or 1, integers must be integral and in range.
func coerceWriteValue(typeID ua.TypeID, v float64) (any, error) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil, fmt.Errorf("%w: %v is not finite", ErrBadValue, v)
	}
	intIn := func(lo, hi float64) error {
		if v != math.Trunc(v) || v < lo || v > hi {
			return fmt.Errorf("%w: %v is not an integer in [%v, %v] for %s", ErrBadValue, v, lo, hi, typeID)
		}
		return nil
	}
	switch typeID {
	case ua.TypeIDBoolean:
		if v != 0 && v != 1 {
			return nil, fmt.Errorf("%w: Boolean takes 0 or 1, got %v", ErrBadValue, v)
		}
		return v == 1, nil
	case ua.TypeIDSByte:
		return int8(v), intIn(math.MinInt8, math.MaxInt8)
	case ua.TypeIDByte:
		return uint8(v), intIn(0, math.MaxUint8)
	case ua.TypeIDInt16:
		return int16(v), intIn(math.MinInt16, math.MaxInt16)
	case ua.TypeIDUint16:
		return uint16(v), intIn(0, math.MaxUint16)
	case ua.TypeIDInt32:
		return int32(v), intIn(math.MinInt32, math.MaxInt32)
	case ua.TypeIDUint32:
		return uint32(v), intIn(0, math.MaxUint32)
	case ua.TypeIDInt64:
		return int64(v), intIn(-(1 << 53), 1<<53)
	case ua.TypeIDUint64:
		return uint64(v), intIn(0, 1<<53)
	case ua.TypeIDFloat:
		if math.Abs(v) > math.MaxFloat32 {
			return nil, fmt.Errorf("%w: %v overflows Float", ErrBadValue, v)
		}
		return float32(v), nil
	default:
		return v, nil
	}
}

// Call calls methodID on objectID with value as a Double argument.
func (g *GopcuaClient) Call(ctx context.Context, objectID, methodID string, value float64) error {
	c, err := g.client()
	if err != nil {
		return err
	}
	obj, err := ua.ParseNodeID(objectID)
	if err != nil {
		return err
	}
	method, err := ua.ParseNodeID(methodID)
	if err != nil {
		return err
	}
	res, err := c.Call(ctx, &ua.CallMethodRequest{
		ObjectID:       obj,
		MethodID:       method,
		InputArguments: []*ua.Variant{ua.MustVariant(value)},
	})
	if err != nil {
		return err
	}
	if !isGood(res.StatusCode) {
		return fmt.Errorf("call bad status %s for %s", res.StatusCode.Error(), methodID)
	}
	return nil
}

// Close closes the session.
func (g *GopcuaClient) Close(ctx context.Context) error {
	g.connected.Store(false)
	c, err := g.client()
	if err != nil {
		return nil
	}
	return c.Close(ctx)
}

func isGood(sc ua.StatusCode) bool { return uint32(sc)&0xC0000000 == 0 }

func isUncertain(sc ua.StatusCode) bool { return uint32(sc)&0xC0000000 == 0x40000000 }

// toValue maps a DataValue to a Value: Bad status carries no value.
func toValue(dv *ua.DataValue) Value {
	if dv == nil {
		return Value{Quality: QualityBad}
	}
	if !isGood(dv.Status) && !isUncertain(dv.Status) {
		return Value{Quality: QualityBad}
	}
	var raw any
	if dv.Value != nil {
		raw = dv.Value.Value()
	}
	if isUncertain(dv.Status) {
		return Value{Raw: raw, Quality: QualityUncertain}
	}
	return Value{Raw: raw, Quality: QualityGood}
}
