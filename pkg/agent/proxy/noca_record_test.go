package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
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
	pTls "go.keploy.io/server/v3/pkg/agent/proxy/tls"
	"go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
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

func TestNoCARecordDBTLSUpgradeReachesRealServer(t *testing.T) {
	t.Run("v2 supervisor relays DB STARTTLS raw to real server with zero Keploy CA", func(t *testing.T) {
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
		hookCh := make(chan NoCATLSPassthroughInfo, 1)
		p.SetNoCATLSPassthroughHook(func(info NoCATLSPassthroughInfo) { hookCh <- info })

		mocks := make(chan *models.Mock, 8)
		eg, egCtx := errgroup.WithContext(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- p.recordViaSupervisor(
				egCtx, src, dst, stubV2StartTLSParser{}, integrations.MYSQL,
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
		_ = awaitEvent(t, done, "recordViaSupervisor exit")

		info := awaitEvent(t, hookCh, "NoCATLSPassthroughHook on DB STARTTLS")
		if info.DstAddr != ln.Addr().String() || info.Protocol != "MySQL" {
			t.Fatalf("hook=(DstAddr=%q Protocol=%q) want (%q, MySQL)", info.DstAddr, info.Protocol, ln.Addr().String())
		}
		losses := p.CaptureLosses()
		wantNamed := "MySQL on " + ln.Addr().String() + " was not recorded"
		if got := findLoss(losses, models.CaptureLossSTARTTLS); got == nil || got.Count < 1 || !strings.Contains(got.What, wantNamed) {
			t.Fatalf("expected CaptureLossSTARTTLS naming %q, got %+v", wantNamed, losses)
		}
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

func TestNoCARecordPostgresSSLRequestReachesRealServer(t *testing.T) {
	pTls.ResetCAReadyForTest()
	t.Cleanup(pTls.ResetCAReadyForTest)

	prevIntercept := agent.InterceptPostgresSSLRequest
	agent.InterceptPostgresSSLRequest = true
	t.Cleanup(func() { agent.InterceptPostgresSSLRequest = prevIntercept })

	tlsCert, pool := selfSignedTLSCert(t, "pg.noca.test")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var sawSSLReq atomic.Bool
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
		if bytes.Equal(hdr, []byte{0x00, 0x00, 0x00, 0x08, 0x04, 0xd2, 0x16, 0x2f}) {
			sawSSLReq.Store(true)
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
		_, _ = tc.Write([]byte("pg-ok:" + line))
	}()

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
	p.SetNoCATLSPassthroughHook(func(info NoCATLSPassthroughInfo) { hookCh <- info })

	done := make(chan error, 1)
	go func() { done <- p.handleConnection(context.Background(), src) }()

	sslReq := []byte{0x00, 0x00, 0x00, 0x08, 0x04, 0xd2, 0x16, 0x2f}
	if _, err := app.Write(sslReq); err != nil {
		t.Fatal(err)
	}
	ack := make([]byte, 1)
	if _, err := io.ReadFull(app, ack); err != nil || ack[0] != 'S' {
		t.Fatalf("expected 'S' from real Postgres server, got %q err=%v", ack, err)
	}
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
	if !sawSSLReq.Load() {
		t.Fatal("real Postgres server never received raw 8-byte SSLRequest")
	}
	pgInfo := awaitEvent(t, hookCh, "NoCATLSPassthroughHook on Postgres SSLRequest")
	if pgInfo.Protocol != "PostgreSQL" {
		t.Fatalf("Postgres hook Protocol=%q want PostgreSQL", pgInfo.Protocol)
	}
	losses := p.CaptureLosses()
	wantPG := "PostgreSQL on " + ln.Addr().String() + " was not recorded"
	if got := findLoss(losses, models.CaptureLossSTARTTLS); got == nil || got.Count < 1 || !strings.Contains(got.What, wantPG) {
		t.Fatalf("expected CaptureLossSTARTTLS naming %q, got %+v", wantPG, losses)
	}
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
