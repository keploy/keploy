package proxy

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/internal/testnet"
	"go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.uber.org/zap"
)

// The proxy resolves a call to a port the ingress moved only when the ingress
// gave it the mapping (SetRelocatedPort): the connection's context carries it
// to every dial made for the connection, and the call reaches the real
// listener instead of keploy's forwarder on the original port.
func TestSetRelocatedPortResolvesTheDialToTheMovedListener(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen: %v", err)
	}
	defer func() { _ = ln.Close() }()
	moved := uint16(ln.Addr().(*net.TCPAddr).Port)

	origAddr := testnet.RefusedAddr(t, "tcp")
	_, origPortStr, err := net.SplitHostPort(origAddr)
	if err != nil {
		t.Fatalf("split %s: %v", origAddr, err)
	}
	orig, err := strconv.ParseUint(origPortStr, 10, 16)
	if err != nil {
		t.Fatalf("port in %s: %v", origAddr, err)
	}

	accepted := make(chan struct{})
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		close(accepted)
	}()

	p := &Proxy{logger: zap.NewNop()}
	p.SetRelocatedPort(func(port uint16) (uint16, bool) {
		if port == uint16(orig) {
			return moved, true
		}
		return port, true
	})
	conn, err := util.DialDestination(p.withRelocatedPorts(context.Background()), zap.NewNop(), "tcp4",
		util.DialTarget{Addr: net.JoinHostPort("127.0.0.1", origPortStr)})
	if err != nil {
		t.Fatalf("dial to the original port: %v", err)
	}
	defer func() { _ = conn.Close() }()
	select {
	case <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("the listener at the moved port was never reached")
	}
}

// Without an ingress to ask (a run with no port moves), the context is left
// as it is and dials are unchanged.
func TestWithRelocatedPortsIsANoOpWithoutAResolver(t *testing.T) {
	p := &Proxy{logger: zap.NewNop()}
	ctx := context.Background()
	if got := p.withRelocatedPorts(ctx); got != ctx {
		t.Fatal("withRelocatedPorts wrapped a context with no resolver")
	}
}

// Without a private key keploy cannot present the application's client
// certificate. It says why (the error names the setting), and it leaves cfg
// alone rather than half-building a certificate: the caller attempts the call,
// and the destination decides.
func TestApplyMTLSClientCertWithoutAKeySaysWhy(t *testing.T) {
	p := &Proxy{logger: zap.NewNop()}
	cfg := &tls.Config{}
	err := p.applyMTLSClientCert(cfg, &x509.Certificate{Raw: []byte{1, 2, 3}}, "")
	if err == nil {
		t.Fatal("no key: expected an error")
	}
	if !strings.Contains(err.Error(), "tlsPrivateKeyPath") {
		t.Errorf("err = %q, want it to name record.tlsPrivateKeyPath so the operator knows what to set", err)
	}
	if len(cfg.Certificates) != 0 {
		t.Errorf("no key: cfg was given %d certificate(s)", len(cfg.Certificates))
	}
}

// A configured key of the application's certificate is put on cfg, so the
// upstream handshake can present it.
func TestApplyMTLSClientCertWithTheAppsCertAndTheConfiguredKey(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}))
	cert := &x509.Certificate{Raw: []byte{4, 5, 6}}

	p := &Proxy{logger: zap.NewNop()}
	cfg := &tls.Config{}
	if err := p.applyMTLSClientCert(cfg, cert, keyPEM); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(cfg.Certificates) != 1 || len(cfg.Certificates[0].Certificate) != 1 ||
		string(cfg.Certificates[0].Certificate[0]) != string(cert.Raw) || cfg.Certificates[0].PrivateKey == nil {
		t.Fatalf("cfg.Certificates = %+v, want the app's certificate with the configured key", cfg.Certificates)
	}

	if err := p.applyMTLSClientCert(cfg, cert, "not a pem"); err == nil {
		t.Error("a key that is not PEM: expected an error")
	}
	if err := p.applyMTLSClientCert(nil, cert, keyPEM); err != nil {
		t.Errorf("nil cfg: %v", err)
	}
	if err := p.applyMTLSClientCert(cfg, nil, keyPEM); err != nil {
		t.Errorf("nil cert: %v", err)
	}
}
