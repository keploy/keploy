package proxy

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/proxy/directive"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/relay"
	pTls "go.keploy.io/server/v3/pkg/agent/proxy/tls"
	"go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sync/errgroup"
)

func selfSignedTLSCert(t *testing.T, dnsName string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: dnsName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{dnsName},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(certPEM)
	return tlsCert, pool
}

func selfSignedTLSServer(t *testing.T, dnsName string) (net.Listener, *x509.CertPool) {
	t.Helper()
	tlsCert, pool := selfSignedTLSCert(t, dnsName)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{tlsCert},
		MinVersion:   tls.VersionTLS12,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				r := bufio.NewReader(c)
				line, err := r.ReadString('\n')
				if err != nil {
					return
				}
				_, _ = c.Write([]byte("echo:" + line))
			}(c)
		}
	}()
	return ln, pool
}

func TestSetNoCARecordSkipsSetupCAAndSplicesRawTLSOnlyInRecordMode(t *testing.T) {
	pTls.ResetCAReadyForTest()
	t.Cleanup(pTls.ResetCAReadyForTest)

	var caCalls atomic.Int32
	prevSetup := setupCAForApp
	setupCAForApp = func(context.Context, *zap.Logger, bool, int, string) error {
		caCalls.Add(1)
		return nil
	}
	t.Cleanup(func() { setupCAForApp = prevSetup })

	cfg := config.New()
	p := New(zap.NewNop(), nil, cfg)
	p.SetNoCARecord(true)
	t.Cleanup(func() { p.SetNoCARecord(false) })

	if !p.NoCARecord() || !pTls.IsNoCAMode() {
		t.Fatal("SetNoCARecord(true) must activate both proxy and tls no-CA state")
	}
	if err := p.setupCA(context.Background()); err != nil {
		t.Fatalf("setupCA in no-CA mode returned error: %v", err)
	}
	if caCalls.Load() != 0 {
		t.Fatalf("setupCAForApp called %d times in no-CA mode, want 0", caCalls.Load())
	}

	p.SetNoCARecord(false)
	if err := p.setupCA(context.Background()); err != nil {
		t.Fatalf("setupCA with no-CA off returned error: %v", err)
	}
	if caCalls.Load() != 1 {
		t.Fatalf("setupCAForApp called %d times with no-CA off, want 1", caCalls.Load())
	}

	// Record mode: raw TLS ClientHello is spliced untouched to real upstream
	// (verified against server's own self-signed cert, proving zero MITM) and
	// invokes NoCATLSPassthroughHook.
	t.Run("record mode splices raw TLS and notifies hook", func(t *testing.T) {
		pTls.ResetCAReadyForTest()
		t.Cleanup(pTls.ResetCAReadyForTest)

		ln, pool := selfSignedTLSServer(t, "upstream.noca.test")
		app, src := acceptedConn(t)

		p := &Proxy{
			logger:     zap.NewNop(),
			DestInfo:   fakeDestInfo{dest: ipv4Dest(t, ln.Addr().String())},
			mysqlPorts: newMysqlPortRegistry(),
		}
		p.SetNoCARecord(true)
		t.Cleanup(func() { p.SetNoCARecord(false) })
		p.setSession(&agent.Session{
			Mode:            models.MODE_RECORD,
			OutgoingOptions: models.OutgoingOptions{DisableMysqlAutoDetect: true},
		})

		hookCh := make(chan NoCATLSPassthroughInfo, 1)
		p.SetNoCATLSPassthroughHook(func(info NoCATLSPassthroughInfo) {
			hookCh <- info
		})

		done := make(chan error, 1)
		go func() { done <- p.handleConnection(context.Background(), src) }()

		// Strictly verify against the real upstream's self-signed cert ONLY.
		// If Keploy MITM'd this connection, Handshake would fail certificate verification.
		client := tls.Client(app, &tls.Config{
			ServerName: "upstream.noca.test",
			RootCAs:    pool,
			MinVersion: tls.VersionTLS12,
		})
		if err := client.Handshake(); err != nil {
			t.Fatalf("direct TLS handshake through no-CA passthrough failed: %v", err)
		}
		if _, err := client.Write([]byte("hello-noca\n")); err != nil {
			t.Fatal(err)
		}
		line, err := bufio.NewReader(client).ReadString('\n')
		if err != nil || line != "echo:hello-noca\n" {
			t.Fatalf("got %q err=%v, want echo:hello-noca", line, err)
		}
		_ = client.Close()
		_ = awaitEvent(t, done, "handleConnection exit")

		info := awaitEvent(t, hookCh, "NoCATLSPassthroughHook callback")
		if info.SNI != "upstream.noca.test" {
			t.Fatalf("hook SNI = %q, want upstream.noca.test", info.SNI)
		}
		if info.DstAddr != ln.Addr().String() {
			t.Fatalf("hook DstAddr = %q, want %q", info.DstAddr, ln.Addr().String())
		}
		if info.SrcPort == 0 {
			t.Fatal("hook SrcPort = 0, want real client port")
		}
	})

	// Replay mode MUST NEVER passthrough raw TLS even if SetNoCARecord(true).
	t.Run("replay mode never uses no-CA TLS passthrough", func(t *testing.T) {
		pTls.ResetCAReadyForTest()
		t.Cleanup(pTls.ResetCAReadyForTest)

		ln, pool := selfSignedTLSServer(t, "upstream.noca.test")
		app, src := acceptedConn(t)

		p := replayProxyTo(t, ln.Addr().String(), models.OutgoingOptions{})
		p.SetNoCARecord(true)
		t.Cleanup(func() { p.SetNoCARecord(false) })

		var hookFired atomic.Bool
		p.SetNoCATLSPassthroughHook(func(NoCATLSPassthroughInfo) {
			hookFired.Store(true)
		})

		done := make(chan error, 1)
		go func() { done <- p.handleConnection(context.Background(), src) }()

		client := tls.Client(app, &tls.Config{
			ServerName: "upstream.noca.test",
			RootCAs:    pool,
			MinVersion: tls.VersionTLS12,
		})
		// Because replay MUST NOT passthrough raw TLS, the client expecting
		// the real upstream's self-signed cert must fail handshake against
		// Keploy's MITM leaf.
		if err := client.Handshake(); err == nil {
			t.Fatal("replay mode unexpectedly passed raw TLS through to real upstream")
		}
		_ = client.Close()
		_ = awaitEvent(t, done, "handleConnection exit in replay")
		if hookFired.Load() {
			t.Fatal("NoCATLSPassthroughHook must NEVER fire in MODE_TEST (replay)")
		}
	})
}

// stubV2StartTLSParser triggers a directive.KindUpgradeTLS immediately on the
// first client packet (mirroring MySQL/Postgres V2 recorders on SSLRequest).
type stubV2StartTLSParser struct{}

func (stubV2StartTLSParser) MatchType(context.Context, []byte) bool { return true }
func (stubV2StartTLSParser) MockNoise() mocknoise.Adapter           { return nil }
func (stubV2StartTLSParser) MockOutgoing(context.Context, net.Conn, *models.ConditionalDstCfg, integrations.MockMemDb, models.OutgoingOptions) error {
	return nil
}
func (stubV2StartTLSParser) RecordOutgoing(_ context.Context, sess *integrations.RecordSession) error {
	if sess.V2 == nil {
		return nil
	}
	buf := make([]byte, 8)
	if _, err := io.ReadFull(sess.V2.ClientStream, buf); err != nil {
		return err
	}
	sess.V2.Directives <- directive.UpgradeTLS(&tls.Config{InsecureSkipVerify: true}, &tls.Config{}, "db-starttls")
	ack := <-sess.V2.Acks
	if !ack.OK {
		return ack.Err
	}
	return nil
}

// lateStartTLSParser asks for the same STARTTLS upgrade as
// stubV2StartTLSParser, but only once the relay has finished the connection:
// it reads the SSLRequest, then waits until the relay has closed its ack
// channel (the last thing Relay.Run does) before sending the directive. Like
// the stub, it holds no client bytes back, so the client's whole TLS exchange
// goes through the relay raw before the parser asks for the upgrade: the order
// a loaded host once gave the stub, made certain here.
type lateStartTLSParser struct{ stubV2StartTLSParser }

// errAckBeforeDirective is lateStartTLSParser's error for an ack that came
// before it sent any directive.
var errAckBeforeDirective = errors.New("an ack before any directive was sent")

func (lateStartTLSParser) RecordOutgoing(_ context.Context, sess *integrations.RecordSession) error {
	if sess.V2 == nil {
		return nil
	}
	buf := make([]byte, 8)
	if _, err := io.ReadFull(sess.V2.ClientStream, buf); err != nil {
		return err
	}
	// Block until the relay closes its ack channel. An ack arriving here would
	// answer a directive this parser never sent.
	if _, ok := <-sess.V2.Acks; ok {
		return errAckBeforeDirective
	}
	sess.V2.Directives <- directive.UpgradeTLS(&tls.Config{InsecureSkipVerify: true}, &tls.Config{}, "db-starttls")
	// The relay is gone: this reads the closed ack channel's zero Ack.
	<-sess.V2.Acks
	return nil
}

// noCADBStartTLSThroughSupervisor runs a STARTTLS DB connection through
// recordViaSupervisor in no-CA record mode with parser as its recorder, and
// checks the client's TLS reached the real server untouched and the upgrade
// left unrecorded was reported, to the hook and as a capture loss. With
// wantNoErr, recordViaSupervisor must also return nil: a parser that hands
// back the refusal's ack.Err makes it return that instead.
func noCADBStartTLSThroughSupervisor(t *testing.T, parser integrations.Integrations, wantNoErr bool) {
	t.Helper()
	pTls.ResetCAReadyForTest()
	t.Cleanup(pTls.ResetCAReadyForTest)

	tlsCert, pool := selfSignedTLSCert(t, "db.noca.test")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	// Simulated DB server: expects 8-byte SSLRequest preamble, replies 'S',
	// then upgrades directly to TLS using its own real certificate.
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		hdr := make([]byte, 8)
		if _, err := io.ReadFull(c, hdr); err != nil {
			return
		}
		_, _ = c.Write([]byte{'S'})
		tc := tls.Server(c, &tls.Config{
			Certificates: []tls.Certificate{tlsCert},
			MinVersion:   tls.VersionTLS12,
		})
		if err := tc.Handshake(); err != nil {
			return
		}
		r := bufio.NewReader(tc)
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		_, _ = tc.Write([]byte("db-ok:" + line))
	}()

	app, src := acceptedConn(t)
	dst, err := util.DialUpstream(context.Background(), &net.Dialer{}, "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dst.Close() })

	p := New(zap.NewNop(), nil, config.New())
	p.SetNoCARecord(true)
	t.Cleanup(func() { p.SetNoCARecord(false) })
	// Room for more calls than one, so a second is seen, not a blocked hook.
	hookCh := make(chan NoCATLSPassthroughInfo, 4)
	p.SetNoCATLSPassthroughHook(func(info NoCATLSPassthroughInfo) { hookCh <- info })

	mocks := make(chan *models.Mock, 8)
	eg, egCtx := errgroup.WithContext(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- p.recordViaSupervisor(
			egCtx, src, dst, parser, integrations.MYSQL,
			mocks, eg, zap.NewNop(), 1, 2,
			models.OutgoingOptions{DstCfg: &models.ConditionalDstCfg{Addr: ln.Addr().String()}},
		)
	}()

	sslReq := []byte{0x00, 0x00, 0x00, 0x08, 0x04, 0xd2, 0x16, 0x2f}
	if _, err := app.Write(sslReq); err != nil {
		t.Fatal(err)
	}
	ack := make([]byte, 1)
	if _, err := io.ReadFull(app, ack); err != nil || ack[0] != 'S' {
		t.Fatalf("expected 'S' from real DB server, got %q err=%v", ack, err)
	}
	client := tls.Client(app, &tls.Config{
		ServerName: "db.noca.test",
		RootCAs:    pool,
		MinVersion: tls.VersionTLS12,
	})
	if err := client.Handshake(); err != nil {
		t.Fatalf("DB TLS verify against real server cert failed (Keploy CA leaked?): %v", err)
	}
	if _, err := client.Write([]byte("SELECT 1\n")); err != nil {
		t.Fatal(err)
	}
	resp, err := bufio.NewReader(client).ReadString('\n')
	if err != nil || resp != "db-ok:SELECT 1\n" {
		t.Fatalf("got %q err=%v, want db-ok:SELECT 1", resp, err)
	}
	_ = client.Close()
	if err := awaitEvent(t, done, "recordViaSupervisor exit"); wantNoErr && err != nil {
		t.Fatalf("recordViaSupervisor returned %v, want nil", err)
	}

	info := awaitEvent(t, hookCh, "NoCATLSPassthroughHook on DB STARTTLS")
	if info.DstAddr != ln.Addr().String() || info.Protocol != "MySQL" {
		t.Fatalf("hook=(DstAddr=%q Protocol=%q) want (%q, MySQL)", info.DstAddr, info.Protocol, ln.Addr().String())
	}
	select {
	case again := <-hookCh:
		t.Fatalf("NoCATLSPassthroughHook fired a second time: %+v", again)
	default:
	}
	losses := p.CaptureLosses()
	wantNamed := "MySQL on " + ln.Addr().String() + " was not recorded"
	if got := findLoss(losses, models.CaptureLossSTARTTLS); got == nil || got.Count != 1 || !strings.Contains(got.What, wantNamed) {
		t.Fatalf("expected one CaptureLossSTARTTLS naming %q, got %+v", wantNamed, losses)
	}
}

// onTimeStartTLSParser asks for the STARTTLS upgrade as soon as it has read
// the SSLRequest, as stubV2StartTLSParser does, and closes acked once the
// running relay has answered (refused: no upgrader in no-CA mode), so a test
// can hold its client until then and pin the on-time path.
type onTimeStartTLSParser struct {
	stubV2StartTLSParser
	acked chan struct{}
}

func (p onTimeStartTLSParser) RecordOutgoing(_ context.Context, sess *integrations.RecordSession) error {
	if sess.V2 == nil {
		return nil
	}
	buf := make([]byte, 8)
	if _, err := io.ReadFull(sess.V2.ClientStream, buf); err != nil {
		return err
	}
	sess.V2.Directives <- directive.UpgradeTLS(&tls.Config{InsecureSkipVerify: true}, &tls.Config{}, "db-starttls")
	ack, ok := <-sess.V2.Acks
	if !ok || ack.OK || !errors.Is(ack.Err, relay.ErrNoTLSUpgrader) {
		return fmt.Errorf("%w: ack=%+v open=%v", errOnTimeUpgradeNotRefused, ack, ok)
	}
	close(p.acked)
	return nil
}

// errOnTimeUpgradeNotRefused is onTimeStartTLSParser's error for an upgrade the
// running relay did not refuse for want of an upgrader.
var errOnTimeUpgradeNotRefused = errors.New("the running relay did not refuse the upgrade with ErrNoTLSUpgrader")

// A connection that sends its SSLRequest and hangs up once the server accepts
// TLS (a health check, a pool's validation) carries nothing after the request:
// whether its parser asks for the upgrade while the relay runs (refused, no
// upgrader in no-CA mode) or after the connection ended, nothing went through
// raw, so no STARTTLS loss is charged, no CAPTURE LOSS warning is logged and
// the no-CA passthrough hook does not fire. One that sends a byte after the
// answer has that byte go through raw and is charged, once, either way. Each
// row pins its path: the client waits for the on-time parser's refusal before
// it goes on, and the late parser waits for the relay to end.
func TestNoCARecordDBStartTLSProbeIsChargedOnlyForRawBytes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		late     bool
		after    []byte // what the client sends after the server's 'S'
		wantLoss int
	}{
		{"parser on time, probe hangs up", false, nil, 0},
		{"parser late, probe hangs up", true, nil, 0},
		{"parser on time, a byte after the request", false, []byte{0x16}, 1},
		{"parser late, a byte after the request", true, []byte{0x16}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var parser integrations.Integrations = lateStartTLSParser{}
			var acked chan struct{}
			if !tc.late {
				acked = make(chan struct{})
				parser = onTimeStartTLSParser{acked: acked}
			}
			noCADBStartTLSProbe(t, parser, acked, tc.after, tc.wantLoss)
		})
	}
}

// noCADBStartTLSProbe runs a probe-like STARTTLS connection through
// recordViaSupervisor in no-CA record mode: the client sends its SSLRequest,
// reads the server's 'S', waits for acked if it is set (the parser's upgrade
// refused while the relay runs), sends after, and hangs up. It checks the
// hook, the STARTTLS loss and the CAPTURE LOSS warnings each came wantLoss
// times, and that recordViaSupervisor returned nil.
func noCADBStartTLSProbe(t *testing.T, parser integrations.Integrations, acked chan struct{}, after []byte, wantLoss int) {
	t.Helper()
	pTls.ResetCAReadyForTest()
	t.Cleanup(pTls.ResetCAReadyForTest)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		hdr := make([]byte, 8)
		if _, err := io.ReadFull(c, hdr); err != nil {
			return
		}
		_, _ = c.Write([]byte{'S'})
		_, _ = io.Copy(io.Discard, c) // until the client hangs up
	}()

	app, src := acceptedConn(t)
	dst, err := util.DialUpstream(context.Background(), &net.Dialer{}, "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dst.Close() })

	core, logs := observer.New(zap.WarnLevel)
	p := New(zap.New(core), nil, config.New())
	p.SetNoCARecord(true)
	t.Cleanup(func() { p.SetNoCARecord(false) })
	var hooks atomic.Int32
	p.SetNoCATLSPassthroughHook(func(NoCATLSPassthroughInfo) { hooks.Add(1) })

	mocks := make(chan *models.Mock, 8)
	eg, egCtx := errgroup.WithContext(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- p.recordViaSupervisor(
			egCtx, src, dst, parser, integrations.MYSQL,
			mocks, eg, zap.NewNop(), 1, 2,
			models.OutgoingOptions{DstCfg: &models.ConditionalDstCfg{Addr: ln.Addr().String()}},
		)
	}()

	if _, err := app.Write([]byte{0x00, 0x00, 0x00, 0x08, 0x04, 0xd2, 0x16, 0x2f}); err != nil {
		t.Fatal(err)
	}
	ack := make([]byte, 1)
	if _, err := io.ReadFull(app, ack); err != nil || ack[0] != 'S' {
		t.Fatalf("expected 'S' from the DB server, got %q err=%v", ack, err)
	}
	if acked != nil {
		// A parser that failed returns before closing acked: say why. Bounded
		// as awaitEvent bounds its wait.
		var expired <-chan time.Time
		if dl, ok := t.Deadline(); ok {
			timer := time.NewTimer(time.Until(dl) / 4)
			defer timer.Stop()
			expired = timer.C
		}
		select {
		case <-acked:
		case err := <-done:
			t.Fatalf("recordViaSupervisor returned %v before the parser's upgrade was refused", err)
		case <-expired:
			t.Fatal("the running relay never refused the parser's upgrade")
		}
	}
	if len(after) > 0 {
		if _, err := app.Write(after); err != nil {
			t.Fatal(err)
		}
	}
	_ = app.Close()
	if err := awaitEvent(t, done, "recordViaSupervisor exit"); err != nil {
		t.Fatalf("recordViaSupervisor returned %v, want nil", err)
	}

	if got := int(hooks.Load()); got != wantLoss {
		t.Fatalf("NoCATLSPassthroughHook fired %d times, want %d", got, wantLoss)
	}
	charged := 0
	if got := findLoss(p.CaptureLosses(), models.CaptureLossSTARTTLS); got != nil {
		charged = int(got.Count)
	}
	if charged != wantLoss {
		t.Fatalf("%d STARTTLS losses charged, want %d", charged, wantLoss)
	}
	if n := logs.FilterMessageSnippet("CAPTURE LOSS").Len(); n != wantLoss {
		t.Fatalf("%d CAPTURE LOSS warnings, want %d: %v", n, wantLoss, logs.All())
	}
}

func TestNoCARecordDBTLSUpgradeReachesRealServer(t *testing.T) {
	t.Run("v2 supervisor relays DB STARTTLS raw to real server with zero Keploy CA", func(t *testing.T) {
		// The stub returns the refusal's ack.Err, or nil when its directive
		// came after the relay ended, so the error is not asserted.
		noCADBStartTLSThroughSupervisor(t, stubV2StartTLSParser{}, false)
	})

	// A parser that asks for the upgrade only after the relay has finished
	// the connection: the client's TLS went through raw all the same, and
	// the upgrade is just as unrecorded, so it is reported the same way.
	t.Run("v2 supervisor reports a DB STARTTLS its parser asks for after the relay ended", func(t *testing.T) {
		noCADBStartTLSThroughSupervisor(t, lateStartTLSParser{}, true)
	})

	t.Run("legacy noCADBTLSUpgrader relays TLS ClientHello raw without MITM CA", func(t *testing.T) {
		pTls.ResetCAReadyForTest()
		t.Cleanup(pTls.ResetCAReadyForTest)

		ln, pool := selfSignedTLSServer(t, "legacy-db.noca.test")
		app, src := acceptedConn(t)
		dst, err := util.DialUpstream(context.Background(), &net.Dialer{}, "tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = dst.Close() })

		p := New(zap.NewNop(), nil, config.New())
		p.SetNoCARecord(true)
		t.Cleanup(func() { p.SetNoCARecord(false) })
		hookCh := make(chan NoCATLSPassthroughInfo, 1)
		p.SetNoCATLSPassthroughHook(func(info NoCATLSPassthroughInfo) { hookCh <- info })

		var srcRef net.Conn = src
		var dstRef net.Conn = dst
		upg := p.newNoCADBTLSUpgrader(&srcRef, &dstRef, ln.Addr().String(), 54321, 99, string(integrations.MYSQL))

		done := make(chan error, 1)
		go func() {
			_, isTLS, _, uErr := upg.UpgradeClientTLS(context.Background(), time.Time{})
			if isTLS {
				done <- io.ErrUnexpectedEOF
				return
			}
			done <- uErr
		}()

		client := tls.Client(app, &tls.Config{
			ServerName: "legacy-db.noca.test",
			RootCAs:    pool,
			MinVersion: tls.VersionTLS12,
		})
		if err := client.Handshake(); err != nil {
			t.Fatalf("legacy DB TLS verify failed: %v", err)
		}
		if _, err := client.Write([]byte("ping\n")); err != nil {
			t.Fatal(err)
		}
		resp, err := bufio.NewReader(client).ReadString('\n')
		if err != nil || resp != "echo:ping\n" {
			t.Fatalf("got %q err=%v, want echo:ping", resp, err)
		}
		_ = client.Close()
		_ = awaitEvent(t, done, "legacy UpgradeClientTLS exit")
		legInfo := awaitEvent(t, hookCh, "legacy noCADBTLSUpgrader hook")
		if legInfo.Protocol != "MySQL" {
			t.Fatalf("legacy hook Protocol=%q want MySQL", legInfo.Protocol)
		}
		losses := p.CaptureLosses()
		wantNamed := "MySQL on " + ln.Addr().String() + " was not recorded"
		if got := findLoss(losses, models.CaptureLossSTARTTLS); got == nil || got.Count < 1 || !strings.Contains(got.What, wantNamed) {
			t.Fatalf("expected CaptureLossSTARTTLS naming %q, got %+v", wantNamed, losses)
		}
	})
}

func findLoss(losses models.CaptureLosses, kind models.CaptureLossKind) *models.CaptureLoss {
	for i := range losses {
		if losses[i].Kind == kind {
			return &losses[i]
		}
	}
	return nil
}

// stubPostgresParser asks for the TLS upgrade as the Postgres recorder does:
// before the server has answered the client's SSLRequest, the relay holding
// the request until then. Where the server declines TLS, it reads on.
type stubPostgresParser struct{ cleartext chan string }

func (stubPostgresParser) MatchType(_ context.Context, buf []byte) bool {
	return isPostgresSSLRequest(buf)
}
func (stubPostgresParser) IsV2() bool                   { return true }
func (stubPostgresParser) WantsPreDispatchPause() bool  { return true }
func (stubPostgresParser) MockNoise() mocknoise.Adapter { return nil }
func (stubPostgresParser) MockOutgoing(context.Context, net.Conn, *models.ConditionalDstCfg, integrations.MockMemDb, models.OutgoingOptions) error {
	return nil
}
func (s stubPostgresParser) RecordOutgoing(_ context.Context, sess *integrations.RecordSession) error {
	if _, err := io.ReadFull(sess.V2.ClientStream, make([]byte, 8)); err != nil {
		return err
	}
	d := directive.UpgradeTLS(&tls.Config{InsecureSkipVerify: true}, &tls.Config{}, "postgres sslrequest")
	d.TLS.PreambleReadFromDest = 1
	d.TLS.PreambleForwardToSrc = true
	d.TLS.ProceedOnPreamble = []byte{'S'}
	sess.V2.Directives <- d
	if ack := <-sess.V2.Acks; !ack.OK {
		return ack.Err
	}
	line, err := bufio.NewReader(sess.V2.ClientStream).ReadString('\n')
	s.cleartext <- line
	return err
}

// startNoCAPostgresRecord records, with no CA, one connection of the app it
// returns to a Postgres server that answers its SSLRequest with answer and
// then serves the connection with serve.
func startNoCAPostgresRecord(t *testing.T, answer byte, serve func(net.Conn)) (p *Proxy, app net.Conn, addr string, parser stubPostgresParser, hook chan NoCATLSPassthroughInfo, done chan error) {
	t.Helper()
	pTls.ResetCAReadyForTest()
	t.Cleanup(pTls.ResetCAReadyForTest)

	prevIntercept := agent.InterceptPostgresSSLRequest
	agent.InterceptPostgresSSLRequest = true
	t.Cleanup(func() { agent.InterceptPostgresSSLRequest = prevIntercept })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		hdr := make([]byte, 8)
		if _, err := io.ReadFull(c, hdr); err != nil || !isPostgresSSLRequest(hdr) {
			return
		}
		_, _ = c.Write([]byte{answer})
		serve(c)
	}()

	addr = ln.Addr().String()
	isolateGlobalSyncMock(t)
	p = New(zap.NewNop(), fakeDestInfo{dest: ipv4Dest(t, addr)}, config.New())
	parser = stubPostgresParser{cleartext: make(chan string, 1)}
	p.Integrations = map[integrations.IntegrationType]integrations.Integrations{integrations.POSTGRES_V3: parser}
	p.integrationsPriority = []ParserPriority{{Priority: 1, ParserType: integrations.POSTGRES_V3}}
	p.SetNoCARecord(true)
	t.Cleanup(func() { p.SetNoCARecord(false) })
	if err := p.Record(context.Background(), make(chan *models.Mock, 16), models.OutgoingOptions{DisableMysqlAutoDetect: true}); err != nil {
		t.Fatal(err)
	}
	hook = make(chan NoCATLSPassthroughInfo, 1)
	p.SetNoCATLSPassthroughHook(func(info NoCATLSPassthroughInfo) { hook <- info })

	app, src := acceptedConn(t)
	done = make(chan error, 1)
	go func() { done <- p.handleConnection(context.Background(), src) }()

	_ = app.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := app.Write([]byte{0x00, 0x00, 0x00, 0x08, 0x04, 0xd2, 0x16, 0x2f}); err != nil {
		t.Fatal(err)
	}
	ack := make([]byte, 1)
	if _, err := io.ReadFull(app, ack); err != nil || ack[0] != answer {
		t.Fatalf("the app read %q to its SSLRequest, err=%v, want the server's %q", ack, err, answer)
	}
	return p, app, addr, parser, hook, done
}

func TestNoCARecordPostgresSSLRequestReachesRealServer(t *testing.T) {
	tlsCert, pool := selfSignedTLSCert(t, "pg.noca.test")
	p, app, addr, _, hook, done := startNoCAPostgresRecord(t, 'S', func(c net.Conn) {
		tc := tls.Server(c, &tls.Config{
			Certificates: []tls.Certificate{tlsCert},
			MinVersion:   tls.VersionTLS12,
		})
		if err := tc.Handshake(); err != nil {
			return
		}
		r := bufio.NewReader(tc)
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		_, _ = tc.Write([]byte("pg-ok:" + line))
	})

	client := tls.Client(app, &tls.Config{
		ServerName: "pg.noca.test",
		RootCAs:    pool,
		MinVersion: tls.VersionTLS12,
	})
	if err := client.Handshake(); err != nil {
		t.Fatalf("Postgres SSLRequest direct TLS handshake failed: %v", err)
	}
	if _, err := client.Write([]byte("SELECT 42\n")); err != nil {
		t.Fatal(err)
	}
	resp, err := bufio.NewReader(client).ReadString('\n')
	if err != nil || resp != "pg-ok:SELECT 42\n" {
		t.Fatalf("got %q err=%v, want pg-ok:SELECT 42", resp, err)
	}
	_ = client.Close()
	_ = awaitEvent(t, done, "handleConnection Postgres SSLRequest exit")
	pgInfo := awaitEvent(t, hook, "NoCATLSPassthroughHook on Postgres SSLRequest")
	if pgInfo.Protocol != "PostgreSQL" {
		t.Fatalf("Postgres hook Protocol=%q want PostgreSQL", pgInfo.Protocol)
	}
	losses := p.CaptureLosses()
	wantPG := "PostgreSQL on " + addr + " was not recorded"
	if got := findLoss(losses, models.CaptureLossSTARTTLS); got == nil || got.Count < 1 || !strings.Contains(got.What, wantPG) {
		t.Fatalf("expected CaptureLossSTARTTLS naming %q, got %+v", wantPG, losses)
	}
}

// A Postgres client asks for TLS by default (sslmode=prefer) and goes on in
// cleartext, on the same connection, with a server that has none: what it
// sends then reaches the parser, and nothing is reported as not recorded.
func TestNoCARecordPostgresThatDeclinesTLSIsRecorded(t *testing.T) {
	p, app, _, parser, hook, done := startNoCAPostgresRecord(t, 'N', func(c net.Conn) {
		line, err := bufio.NewReader(c).ReadString('\n')
		if err != nil {
			return
		}
		_, _ = c.Write([]byte("pg-ok:" + line))
	})

	if _, err := app.Write([]byte("SELECT 42\n")); err != nil {
		t.Fatal(err)
	}
	resp, err := bufio.NewReader(app).ReadString('\n')
	if err != nil || resp != "pg-ok:SELECT 42\n" {
		t.Fatalf("got %q err=%v, want pg-ok:SELECT 42", resp, err)
	}
	if got := awaitEvent(t, parser.cleartext, "the parser reading what follows the server's refusal"); got != "SELECT 42\n" {
		t.Fatalf("the parser read %q, want the app's bytes", got)
	}
	_ = app.Close()
	_ = awaitEvent(t, done, "handleConnection exit")
	if losses := p.CaptureLosses(); findLoss(losses, models.CaptureLossSTARTTLS) != nil {
		t.Fatalf("a connection that went on in cleartext is reported as TLS that was not recorded: %+v", losses)
	}
	select {
	case info := <-hook:
		t.Fatalf("the passthrough hook fired for a cleartext connection: %+v", info)
	default:
	}
}

func TestSelectiveNoCATLSPredicateModeAndRouting(t *testing.T) {
	p := New(zap.NewNop(), fakeDestInfo{}, config.New())
	t.Cleanup(func() {
		p.SetNoCATLSPredicate(nil)
		p.SetNoCARecord(false)
	})

	const tappedPID = uint32(4242)
	const untappedPID = uint32(9999)

	p.SetNoCATLSPredicate(func(info NoCATLSPassthroughInfo) bool {
		return info.SrcPID == tappedPID
	})

	if !p.HasNoCATLSPredicate() {
		t.Fatal("HasNoCATLSPredicate() = false, want true")
	}
	if !pTls.SkipJavaTrustStore() {
		t.Fatal("SetNoCATLSPredicate(non-nil) must set pTls.SkipJavaTrustStore() = true")
	}
	if p.NoCARecord() {
		t.Fatal("SetNoCATLSPredicate must NOT flip global NoCARecord on")
	}

	// In MODE_RECORD, tapped PID splices raw while untapped PID stays on MITM.
	if !p.shouldNoCATLS(models.MODE_RECORD, NoCATLSPassthroughInfo{SrcPID: tappedPID, SNI: "api.example.com"}) {
		t.Fatal("tapped PID must be selected for no-CA passthrough in MODE_RECORD")
	}
	if p.shouldNoCATLS(models.MODE_RECORD, NoCATLSPassthroughInfo{SrcPID: untappedPID, SNI: "api.example.com"}) {
		t.Fatal("untapped PID must NOT be selected for no-CA passthrough in MODE_RECORD")
	}
	// In MODE_TEST (replay), the predicate must NEVER fire even for tapped PID.
	if p.shouldNoCATLS(models.MODE_TEST, NoCATLSPassthroughInfo{SrcPID: tappedPID, SNI: "api.example.com"}) {
		t.Fatal("selective no-CA predicate must NEVER fire in MODE_TEST")
	}
	// Global noCARecord also stays gated to MODE_RECORD.
	p.SetNoCARecord(true)
	if !p.shouldNoCATLS(models.MODE_RECORD, NoCATLSPassthroughInfo{SrcPID: untappedPID}) {
		t.Fatal("global noCARecord must select all PIDs in MODE_RECORD")
	}
	if p.shouldNoCATLS(models.MODE_TEST, NoCATLSPassthroughInfo{SrcPID: untappedPID}) {
		t.Fatal("global noCARecord must NEVER fire in MODE_TEST")
	}

	// Clearing predicate clears SkipJavaTrustStore.
	p.SetNoCATLSPredicate(nil)
	if p.HasNoCATLSPredicate() {
		t.Fatal("HasNoCATLSPredicate() = true after nil clear")
	}
	if pTls.SkipJavaTrustStore() {
		t.Fatal("SetNoCATLSPredicate(nil) must clear pTls.SkipJavaTrustStore()")
	}
}

func TestSelectiveNoCATLSPredicateLiveHandshake(t *testing.T) {
	t.Run("predicate true splices raw TLS to upstream without MITM", func(t *testing.T) {
		pTls.ResetCAReadyForTest()
		t.Cleanup(pTls.ResetCAReadyForTest)

		ln, pool := selfSignedTLSServer(t, "selective-tapped.noca.test")
		app, src := acceptedConn(t)

		p := &Proxy{
			logger:     zap.NewNop(),
			DestInfo:   fakeDestInfo{dest: ipv4Dest(t, ln.Addr().String())},
			mysqlPorts: newMysqlPortRegistry(),
		}
		p.SetNoCATLSPredicate(func(info NoCATLSPassthroughInfo) bool {
			return info.SNI == "selective-tapped.noca.test"
		})
		t.Cleanup(func() { p.SetNoCATLSPredicate(nil) })
		p.setSession(&agent.Session{
			Mode:            models.MODE_RECORD,
			OutgoingOptions: models.OutgoingOptions{DisableMysqlAutoDetect: true},
		})

		hookCh := make(chan NoCATLSPassthroughInfo, 1)
		p.SetNoCATLSPassthroughHook(func(info NoCATLSPassthroughInfo) { hookCh <- info })

		done := make(chan error, 1)
		go func() { done <- p.handleConnection(context.Background(), src) }()

		client := tls.Client(app, &tls.Config{
			ServerName: "selective-tapped.noca.test",
			RootCAs:    pool,
			MinVersion: tls.VersionTLS12,
		})
		if err := client.Handshake(); err != nil {
			t.Fatalf("tapped raw TLS handshake failed: %v", err)
		}
		if _, err := client.Write([]byte("tapped-ok\n")); err != nil {
			t.Fatal(err)
		}
		line, err := bufio.NewReader(client).ReadString('\n')
		if err != nil || line != "echo:tapped-ok\n" {
			t.Fatalf("got %q err=%v, want echo:tapped-ok", line, err)
		}
		_ = client.Close()
		_ = awaitEvent(t, done, "handleConnection tapped exit")
		info := awaitEvent(t, hookCh, "NoCATLSPassthroughHook tapped callback")
		if info.SNI != "selective-tapped.noca.test" {
			t.Fatalf("hook SNI = %q, want selective-tapped.noca.test", info.SNI)
		}
	})

	t.Run("predicate false replays ClientHello into working MITM without passthrough hook", func(t *testing.T) {
		pTls.ResetCAReadyForTest()
		t.Cleanup(pTls.ResetCAReadyForTest)

		ln, _ := selfSignedTLSServer(t, "selective-mitm.noca.test")
		app, src := acceptedConn(t)

		p := &Proxy{
			logger:     zap.NewNop(),
			DestInfo:   fakeDestInfo{dest: ipv4Dest(t, ln.Addr().String())},
			mysqlPorts: newMysqlPortRegistry(),
		}
		var observedSNI atomic.Value
		p.SetNoCATLSPredicate(func(info NoCATLSPassthroughInfo) bool {
			if info.SNI != "" {
				observedSNI.Store(info.SNI)
			}
			return false
		})
		t.Cleanup(func() { p.SetNoCATLSPredicate(nil) })
		p.setSession(&agent.Session{
			Mode:            models.MODE_RECORD,
			OutgoingOptions: models.OutgoingOptions{DisableMysqlAutoDetect: true},
		})

		hookFired := atomic.Bool{}
		p.SetNoCATLSPassthroughHook(func(NoCATLSPassthroughInfo) { hookFired.Store(true) })

		done := make(chan error, 1)
		go func() { done <- p.handleConnection(context.Background(), src) }()

		// Verify the MITM handshake actually completes against Keploy's
		// active run CA (not merely that it fails against upstreamPool),
		// proving ClientHello replay into HandleTLSConnection works end-to-end.
		client := leafCheckingClient(app, "selective-mitm.noca.test", "selective-mitm.noca.test")
		if err := client.Handshake(); err != nil {
			t.Fatalf("MITM handshake against Keploy CA failed when predicate returned false: %v", err)
		}
		_ = client.Close()
		_ = awaitEvent(t, done, "handleConnection mitm exit")
		if got, _ := observedSNI.Load().(string); got != "selective-mitm.noca.test" {
			t.Fatalf("selective no-CA predicate observed SNI = %q, want selective-mitm.noca.test", got)
		}
		if hookFired.Load() {
			t.Fatal("NoCATLSPassthroughHook must NOT fire when predicate returned false")
		}
	})
}

func TestRecordCaptureLossForwardsToProxyLosses(t *testing.T) {
	p := New(zap.NewNop(), nil, config.New())
	p.RecordCaptureLoss(models.CaptureLossTLSAbort, "in-process tap dropped 2 truncated frames")
	losses := p.CaptureLosses()
	got := findLoss(losses, models.CaptureLossTLSAbort)
	if got == nil || got.Count != 1 || !strings.Contains(got.What, "truncated frames") {
		t.Fatalf("RecordCaptureLoss did not populate CaptureLosses: %+v", losses)
	}
}
