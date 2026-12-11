package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	pTls "go.keploy.io/server/v3/pkg/agent/proxy/tls"
	"go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
)

func startTLSDBFixture(t *testing.T, name string) (string, func() *tls.Config) {
	t.Helper()
	tlsCert, pool := selfSignedTLSCert(t, name)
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
		tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{tlsCert}, MinVersion: tls.VersionTLS12})
		if err := tc.Handshake(); err != nil {
			return
		}
		line, err := bufio.NewReader(tc).ReadString('\n')
		if err != nil {
			return
		}
		_, _ = tc.Write([]byte("db-ok:" + line))
	}()
	return ln.Addr().String(), func() *tls.Config {
		return &tls.Config{ServerName: name, RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
}

// TestSelectiveNoCAPredicateV2SupervisorSTARTTLS exercises the V2 supervisor
// STARTTLS upgrade site for both splice (predicate true) and MITM (predicate false).
func TestSelectiveNoCAPredicateV2SupervisorSTARTTLS(t *testing.T) {
	for _, tc := range []struct {
		pid        uint32
		wantSplice bool
	}{{4242, true}, {9999, false}} {
		t.Run(fmt.Sprintf("pid=%d", tc.pid), func(t *testing.T) {
			pTls.ResetCAReadyForTest()
			t.Cleanup(pTls.ResetCAReadyForTest)

			addr, clientCfg := startTLSDBFixture(t, "v2-db.noca.test")
			app, src := acceptedConn(t)
			_ = app.SetDeadline(time.Now().Add(15 * time.Second))
			dst, err := util.DialUpstream(context.Background(), &net.Dialer{}, "tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = dst.Close() })

			p := New(zap.NewNop(), nil, config.New())
			var seenMu sync.Mutex
			var seen []NoCATLSPassthroughInfo
			p.SetNoCATLSPredicate(func(info NoCATLSPassthroughInfo) bool {
				seenMu.Lock()
				seen = append(seen, info)
				seenMu.Unlock()
				return info.SrcPID == 4242
			})
			t.Cleanup(func() { p.SetNoCATLSPredicate(nil) })

			hookCh := make(chan NoCATLSPassthroughInfo, 4)
			p.SetNoCATLSPassthroughHook(func(info NoCATLSPassthroughInfo) { hookCh <- info })

			eg, egCtx := errgroup.WithContext(withConnNoCADecision(context.Background()))
			done := make(chan error, 1)
			go func() {
				done <- p.recordViaSupervisor(egCtx, src, dst, stubPostgresParser{cleartext: make(chan string, 1)}, integrations.POSTGRES_V3,
					make(chan *models.Mock, 8), eg, zap.NewNop(), 1, 2,
					models.OutgoingOptions{SrcPid: tc.pid, DstCfg: &models.ConditionalDstCfg{Addr: addr}})
			}()

			if _, err := app.Write([]byte{0, 0, 0, 8, 4, 0xd2, 0x16, 0x2f}); err != nil {
				t.Fatal(err)
			}
			ack := make([]byte, 1)
			if _, err := io.ReadFull(app, ack); err != nil || ack[0] != 'S' {
				t.Fatalf("ack %q err=%v", ack, err)
			}

			if tc.wantSplice {
				client := tls.Client(app, clientCfg())
				if err := client.Handshake(); err != nil {
					t.Fatalf("splice pid: handshake against real DB cert failed: %v", err)
				}
				_, _ = client.Write([]byte("SELECT 1\n"))
				resp, err := bufio.NewReader(client).ReadString('\n')
				if err != nil || resp != "db-ok:SELECT 1\n" {
					t.Fatalf("got %q err=%v", resp, err)
				}
				_ = client.Close()
			} else {
				client := leafCheckingClient(app, "v2-db.noca.test", "v2-db.noca.test")
				if err := client.Handshake(); err != nil {
					t.Fatalf("MITM pid: handshake against Keploy CA failed: %v", err)
				}
				_ = client.Close()
			}
			_ = app.Close()
			_ = awaitEvent(t, done, "recordViaSupervisor exit")

			select {
			case info := <-hookCh:
				if !tc.wantSplice {
					t.Fatalf("MITM pid: passthrough hook fired unexpectedly: %+v", info)
				}
			default:
				if tc.wantSplice {
					t.Fatal("splice pid: passthrough hook did not fire")
				}
			}

			seenMu.Lock()
			if len(seen) != 1 {
				t.Fatalf("predicate invoked %d times, want 1 (%+v)", len(seen), seen)
			}
			seenMu.Unlock()
		})
	}
}

// TestSelectiveNoCAPredicatePostgresSSLRequestSite exercises the Postgres
// SSLRequest interception path and verifies the predicate is memoized per
// connection (evaluated once even though handleConnection and
// recordViaSupervisor both consult shouldNoCATLSForConn).
func TestSelectiveNoCAPredicatePostgresSSLRequestSite(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wantSplice bool
	}{
		{"splice", true},
		{"mitm", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pTls.ResetCAReadyForTest()
			t.Cleanup(pTls.ResetCAReadyForTest)
			prev := agent.InterceptPostgresSSLRequest
			agent.InterceptPostgresSSLRequest = true
			t.Cleanup(func() { agent.InterceptPostgresSSLRequest = prev })

			addr, clientCfg := startTLSDBFixture(t, "pg-sslreq.noca.test")
			isolateGlobalSyncMock(t)
			p := New(zap.NewNop(), fakeDestInfo{dest: ipv4Dest(t, addr)}, config.New())
			parser := stubPostgresParser{cleartext: make(chan string, 1)}
			p.Integrations = map[integrations.IntegrationType]integrations.Integrations{integrations.POSTGRES_V3: parser}
			p.integrationsPriority = []ParserPriority{{Priority: 1, ParserType: integrations.POSTGRES_V3}}

			var calls atomic.Int32
			wantSplice := tc.wantSplice
			p.SetNoCATLSPredicate(func(info NoCATLSPassthroughInfo) bool {
				calls.Add(1)
				return wantSplice && info.DstAddr == addr
			})
			t.Cleanup(func() { p.SetNoCATLSPredicate(nil) })

			if err := p.Record(context.Background(), make(chan *models.Mock, 16), models.OutgoingOptions{DisableMysqlAutoDetect: true}); err != nil {
				t.Fatal(err)
			}
			app, src := acceptedConn(t)
			_ = app.SetDeadline(time.Now().Add(15 * time.Second))
			done := make(chan error, 1)
			go func() { done <- p.handleConnection(context.Background(), src) }()

			if _, err := app.Write([]byte{0, 0, 0, 8, 4, 0xd2, 0x16, 0x2f}); err != nil {
				t.Fatal(err)
			}
			ack := make([]byte, 1)
			if _, err := io.ReadFull(app, ack); err != nil || ack[0] != 'S' {
				t.Fatalf("ack %q err=%v", ack, err)
			}
			if tc.wantSplice {
				client := tls.Client(app, clientCfg())
				if err := client.Handshake(); err != nil {
					t.Fatalf("splice Postgres SSLRequest: handshake against real DB cert failed: %v", err)
				}
				_, _ = client.Write([]byte("SELECT 42\n"))
				resp, err := bufio.NewReader(client).ReadString('\n')
				if err != nil || resp != "db-ok:SELECT 42\n" {
					t.Fatalf("got %q err=%v", resp, err)
				}
				_ = client.Close()
			} else {
				client := leafCheckingClient(app, "pg-sslreq.noca.test", "pg-sslreq.noca.test")
				if err := client.Handshake(); err != nil {
					t.Fatalf("MITM Postgres SSLRequest: handshake against Keploy CA failed: %v", err)
				}
				_ = client.Close()
			}
			_ = app.Close()
			_ = awaitEvent(t, done, "handleConnection exit")

			if got := calls.Load(); got != 1 {
				t.Fatalf("predicate called %d times on one Postgres SSLRequest connection, want 1", got)
			}
		})
	}
}

type legacyDBUpgraderProbeParser struct {
	match func([]byte) bool
	got   chan string
}

func (p legacyDBUpgraderProbeParser) MatchType(_ context.Context, buf []byte) bool {
	return p.match != nil && p.match(buf)
}
func (legacyDBUpgraderProbeParser) MockNoise() mocknoise.Adapter { return nil }
func (legacyDBUpgraderProbeParser) MockOutgoing(context.Context, net.Conn, *models.ConditionalDstCfg, integrations.MockMemDb, models.OutgoingOptions) error {
	return nil
}
func (p legacyDBUpgraderProbeParser) RecordOutgoing(_ context.Context, sess *integrations.RecordSession) error {
	p.got <- fmt.Sprintf("%T", sess.TLSUpgrader)
	return nil
}

// TestSelectiveNoCAPredicateLegacyDBUpgraderSite exercises the legacy non-V2
// parser dispatch site to verify which TLSUpgrader is handed to the parser.
func TestSelectiveNoCAPredicateLegacyDBUpgraderSite(t *testing.T) {
	for _, tc := range []struct {
		splice bool
		want   string
	}{{true, "*proxy.noCADBTLSUpgrader"}, {false, "*util.ConnTLSUpgrader"}} {
		t.Run(fmt.Sprintf("splice=%v", tc.splice), func(t *testing.T) {
			pTls.ResetCAReadyForTest()
			t.Cleanup(pTls.ResetCAReadyForTest)
			prev := agent.InterceptPostgresSSLRequest
			agent.InterceptPostgresSSLRequest = false
			t.Cleanup(func() { agent.InterceptPostgresSSLRequest = prev })

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			stopSrv := make(chan struct{})
			t.Cleanup(func() {
				close(stopSrv)
				_ = ln.Close()
			})
			go func() {
				c, err := ln.Accept()
				if err == nil {
					<-stopSrv
					_ = c.Close()
				}
			}()

			addr := ln.Addr().String()
			isolateGlobalSyncMock(t)
			p := New(zap.NewNop(), fakeDestInfo{dest: ipv4Dest(t, addr)}, config.New())
			parser := legacyDBUpgraderProbeParser{
				match: isPostgresSSLRequest,
				got:   make(chan string, 1),
			}
			p.Integrations = map[integrations.IntegrationType]integrations.Integrations{integrations.POSTGRES_V3: parser}
			p.integrationsPriority = []ParserPriority{{Priority: 1, ParserType: integrations.POSTGRES_V3}}
			splice := tc.splice
			p.SetNoCATLSPredicate(func(NoCATLSPassthroughInfo) bool { return splice })
			t.Cleanup(func() { p.SetNoCATLSPredicate(nil) })

			if err := p.Record(context.Background(), make(chan *models.Mock, 16), models.OutgoingOptions{DisableMysqlAutoDetect: true}); err != nil {
				t.Fatal(err)
			}
			app, src := acceptedConn(t)
			_ = app.SetDeadline(time.Now().Add(15 * time.Second))
			done := make(chan error, 1)
			go func() { done <- p.handleConnection(context.Background(), src) }()
			if _, err := app.Write([]byte{0, 0, 0, 8, 4, 0xd2, 0x16, 0x2f}); err != nil {
				t.Fatal(err)
			}
			got := awaitEvent(t, parser.got, "legacy parser RecordOutgoing")
			if got != tc.want {
				t.Fatalf("legacy parser handed %s, want %s", got, tc.want)
			}
			_ = app.Close()
			_ = awaitEvent(t, done, "handleConnection exit")
		})
	}
}

// TestSelectiveNoCAPredicateMySQLProbeSite exercises the listed MySQL port
// early-dispatch site to verify the selective predicate chooses the right upgrader.
func TestSelectiveNoCAPredicateMySQLProbeSite(t *testing.T) {
	for _, tc := range []struct {
		splice bool
		want   string
	}{{true, "*proxy.noCADBTLSUpgrader"}, {false, "*util.ConnTLSUpgrader"}} {
		t.Run(fmt.Sprintf("splice=%v", tc.splice), func(t *testing.T) {
			pTls.ResetCAReadyForTest()
			t.Cleanup(pTls.ResetCAReadyForTest)

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			stopSrv := make(chan struct{})
			t.Cleanup(func() {
				close(stopSrv)
				_ = ln.Close()
			})
			go func() {
				c, err := ln.Accept()
				if err == nil {
					<-stopSrv
					_ = c.Close()
				}
			}()

			addr := ln.Addr().String()
			dest := ipv4Dest(t, addr)
			isolateGlobalSyncMock(t)
			p := New(zap.NewNop(), fakeDestInfo{dest: dest}, config.New())
			parser := legacyDBUpgraderProbeParser{got: make(chan string, 1)}
			p.Integrations = map[integrations.IntegrationType]integrations.Integrations{integrations.MYSQL: parser}
			p.integrationsPriority = []ParserPriority{{Priority: 1, ParserType: integrations.MYSQL}}
			splice := tc.splice
			p.SetNoCATLSPredicate(func(NoCATLSPassthroughInfo) bool { return splice })
			t.Cleanup(func() { p.SetNoCATLSPredicate(nil) })

			if err := p.Record(context.Background(), make(chan *models.Mock, 16), models.OutgoingOptions{MysqlPorts: []uint32{dest.Port}}); err != nil {
				t.Fatal(err)
			}
			app, src := acceptedConn(t)
			_ = app.SetDeadline(time.Now().Add(15 * time.Second))
			done := make(chan error, 1)
			go func() { done <- p.handleConnection(context.Background(), src) }()
			got := awaitEvent(t, parser.got, "legacy MySQL parser RecordOutgoing")
			if got != tc.want {
				t.Fatalf("MySQL probe site handed %s, want %s", got, tc.want)
			}
			_ = app.Close()
			_ = awaitEvent(t, done, "handleConnection exit")
		})
	}
}

// TestSelectiveNoCAPredicateOpportunisticTLS exercises opportunisticTLSIntercept
// / hijackAndMITM when the selective predicate requests raw splice vs MITM.
func TestSelectiveNoCAPredicateOpportunisticTLS(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wantSplice bool
	}{
		{"splice", true},
		{"mitm", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pTls.ResetCAReadyForTest()
			t.Cleanup(pTls.ResetCAReadyForTest)

			ln, pool := selfSignedTLSServer(t, "opp.noca.test")
			app, src := acceptedConn(t)
			_ = app.SetDeadline(time.Now().Add(15 * time.Second))

			p := New(zap.NewNop(), nil, config.New())
			p.peekChunkWindow = 100 * time.Millisecond
			wantSplice := tc.wantSplice
			p.SetNoCATLSPredicate(func(info NoCATLSPassthroughInfo) bool {
				return wantSplice && info.SNI == "opp.noca.test"
			})
			t.Cleanup(func() { p.SetNoCATLSPredicate(nil) })

			hookCh := make(chan NoCATLSPassthroughInfo, 2)
			p.SetNoCATLSPassthroughHook(func(info NoCATLSPassthroughInfo) { hookCh <- info })

			done := make(chan error, 1)
			go func() {
				done <- p.opportunisticTLSIntercept(
					withConnNoCADecision(context.Background()),
					models.MODE_RECORD,
					src, ln.Addr().String(), nil, time.Time{},
					models.OutgoingOptions{SrcPid: 777},
				)
			}()

			if tc.wantSplice {
				client := tls.Client(app, &tls.Config{
					ServerName: "opp.noca.test",
					RootCAs:    pool,
					MinVersion: tls.VersionTLS12,
				})
				if err := client.Handshake(); err != nil {
					t.Fatalf("opportunistic splice: handshake against real upstream cert failed: %v", err)
				}
				if _, err := client.Write([]byte("opp-splice\n")); err != nil {
					t.Fatal(err)
				}
				line, err := bufio.NewReader(client).ReadString('\n')
				if err != nil || line != "echo:opp-splice\n" {
					t.Fatalf("got %q err=%v, want echo:opp-splice", line, err)
				}
				_ = client.Close()
			} else {
				client := leafCheckingClient(app, "opp.noca.test", "opp.noca.test")
				if err := client.Handshake(); err != nil {
					t.Fatalf("opportunistic MITM: handshake against Keploy CA failed: %v", err)
				}
				if _, err := client.Write([]byte("opp-mitm\n")); err != nil {
					t.Fatal(err)
				}
				line, err := bufio.NewReader(client).ReadString('\n')
				if err != nil || line != "echo:opp-mitm\n" {
					t.Fatalf("got %q err=%v, want echo:opp-mitm", line, err)
				}
				_ = client.Close()
			}
			_ = awaitEvent(t, done, "opportunisticTLSIntercept exit")

			select {
			case info := <-hookCh:
				if !tc.wantSplice {
					t.Fatalf("opportunistic MITM: passthrough hook fired unexpectedly: %+v", info)
				}
			default:
				if tc.wantSplice {
					t.Fatal("opportunistic splice: passthrough hook did not fire")
				}
			}
		})
	}
}

// TestSelectiveNoCAPredicatePanicFailsSafeToSplice proves a panicking predicate
// recovers and splices raw TLS (failing toward not breaking the app) instead of
// crashing the connection or MITM'ing an untrusted process.
func TestSelectiveNoCAPredicatePanicFailsSafeToSplice(t *testing.T) {
	pTls.ResetCAReadyForTest()
	t.Cleanup(pTls.ResetCAReadyForTest)

	ln, pool := selfSignedTLSServer(t, "panic-safe.noca.test")
	app, src := acceptedConn(t)
	_ = app.SetDeadline(time.Now().Add(15 * time.Second))

	p := &Proxy{
		logger:     zap.NewNop(),
		DestInfo:   fakeDestInfo{dest: ipv4Dest(t, ln.Addr().String())},
		mysqlPorts: newMysqlPortRegistry(),
	}
	p.SetNoCATLSPredicate(func(NoCATLSPassthroughInfo) bool {
		panic("simulated predicate failure")
	})
	t.Cleanup(func() { p.SetNoCATLSPredicate(nil) })
	p.setSession(&agent.Session{
		Mode:            models.MODE_RECORD,
		OutgoingOptions: models.OutgoingOptions{DisableMysqlAutoDetect: true},
	})

	done := make(chan error, 1)
	go func() { done <- p.handleConnection(context.Background(), src) }()

	client := tls.Client(app, &tls.Config{
		ServerName: "panic-safe.noca.test",
		RootCAs:    pool,
		MinVersion: tls.VersionTLS12,
	})
	if err := client.Handshake(); err != nil {
		t.Fatalf("panicking predicate must splice raw TLS so app still succeeds: %v", err)
	}
	if _, err := client.Write([]byte("still-alive\n")); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(client).ReadString('\n')
	if err != nil || line != "echo:still-alive\n" {
		t.Fatalf("got %q err=%v, want echo:still-alive", line, err)
	}
	_ = client.Close()
	_ = awaitEvent(t, done, "handleConnection exit after panicking predicate")
}

// stubV2EchoParser matches any decrypted payload after ClientHello MITM so
// handleConnection transitions into recordViaSupervisor on the same connection.
type stubV2EchoParser struct {
	seen chan string
}

func (stubV2EchoParser) MatchType(context.Context, []byte) bool { return true }
func (stubV2EchoParser) IsV2() bool                             { return true }
func (stubV2EchoParser) MockNoise() mocknoise.Adapter           { return nil }
func (stubV2EchoParser) MockOutgoing(context.Context, net.Conn, *models.ConditionalDstCfg, integrations.MockMemDb, models.OutgoingOptions) error {
	return nil
}
func (s stubV2EchoParser) RecordOutgoing(_ context.Context, sess *integrations.RecordSession) error {
	if sess.V2 == nil {
		return nil
	}
	go func() { _, _ = io.Copy(io.Discard, sess.V2.DestStream) }()
	line, err := bufio.NewReader(sess.V2.ClientStream).ReadString('\n')
	if err == nil {
		s.seen <- line
	}
	_, _ = io.Copy(io.Discard, sess.V2.ClientStream)
	return nil
}

// TestSelectiveNoCAPredicateClientHelloToV2EvaluatesOnce proves that a TLS
// connection going through the ClientHello site (MITM) and then into a V2
// parser (recordViaSupervisor) evaluates the predicate at most once (memoized).
func TestSelectiveNoCAPredicateClientHelloToV2EvaluatesOnce(t *testing.T) {
	pTls.ResetCAReadyForTest()
	t.Cleanup(pTls.ResetCAReadyForTest)

	ln, _ := selfSignedTLSServer(t, "localhost")
	addr := ln.Addr().String()
	isolateGlobalSyncMock(t)

	p := New(zap.NewNop(), fakeDestInfo{dest: ipv4Dest(t, addr)}, config.New())
	parser := stubV2EchoParser{seen: make(chan string, 1)}
	p.Integrations = map[integrations.IntegrationType]integrations.Integrations{integrations.HTTP: parser}
	p.integrationsPriority = []ParserPriority{{Priority: 1, ParserType: integrations.HTTP}}

	var calls atomic.Int32
	p.SetNoCATLSPredicate(func(NoCATLSPassthroughInfo) bool {
		calls.Add(1)
		return false
	})
	t.Cleanup(func() { p.SetNoCATLSPredicate(nil) })

	if err := p.Record(context.Background(), make(chan *models.Mock, 16), models.OutgoingOptions{DisableMysqlAutoDetect: true}); err != nil {
		t.Fatal(err)
	}

	app, src := acceptedConn(t)
	_ = app.SetDeadline(time.Now().Add(15 * time.Second))
	done := make(chan error, 1)
	go func() { done <- p.handleConnection(context.Background(), src) }()

	client := leafCheckingClient(app, "localhost", "localhost")
	if err := client.Handshake(); err != nil {
		t.Fatalf("MITM handshake failed: %v", err)
	}
	if _, err := client.Write([]byte("hello-v2\n")); err != nil {
		t.Fatal(err)
	}
	resp, err := bufio.NewReader(client).ReadString('\n')
	if err != nil || resp != "echo:hello-v2\n" {
		t.Fatalf("got %q err=%v, want echo:hello-v2", resp, err)
	}
	if got := awaitEvent(t, parser.seen, "V2 parser saw decrypted payload"); got != "hello-v2\n" {
		t.Fatalf("V2 parser saw %q, want hello-v2", got)
	}
	_ = client.Close()
	_ = awaitEvent(t, done, "handleConnection exit")

	if got := calls.Load(); got != 1 {
		t.Fatalf("predicate called %d times on ClientHello -> V2 connection, want 1", got)
	}
}

// TestSelectiveNoCAPredicateOpportunisticReplayAndSTARTTLS verifies:
// (1) MODE_TEST (replay) never splices raw on the opportunistic path even when
// a predicate returning true is registered;
// (2) pre-TLS bytes followed by ClientHello (STARTTLS) notify with Protocol="STARTTLS".
func TestSelectiveNoCAPredicateOpportunisticReplayAndSTARTTLS(t *testing.T) {
	t.Run("MODE_TEST never splices raw on opportunistic path", func(t *testing.T) {
		pTls.ResetCAReadyForTest()
		t.Cleanup(pTls.ResetCAReadyForTest)

		ln, _ := selfSignedTLSServer(t, "opp-replay.noca.test")
		app, src := acceptedConn(t)
		_ = app.SetDeadline(time.Now().Add(15 * time.Second))

		p := New(zap.NewNop(), nil, config.New())
		p.peekChunkWindow = 100 * time.Millisecond
		var predCalled atomic.Bool
		p.SetNoCATLSPredicate(func(NoCATLSPassthroughInfo) bool {
			predCalled.Store(true)
			return true
		})
		t.Cleanup(func() { p.SetNoCATLSPredicate(nil) })

		done := make(chan error, 1)
		go func() {
			done <- p.opportunisticTLSIntercept(
				withConnNoCADecision(context.Background()),
				models.MODE_TEST,
				src, ln.Addr().String(), nil, time.Time{},
				models.OutgoingOptions{SrcPid: 777},
			)
		}()

		client := leafCheckingClient(app, "opp-replay.noca.test", "opp-replay.noca.test")
		if err := client.Handshake(); err != nil {
			t.Fatalf("opportunistic replay MITM failed: %v", err)
		}
		_ = client.Close()
		_ = awaitEvent(t, done, "opportunisticTLSIntercept MODE_TEST exit")
		if predCalled.Load() {
			t.Fatal("predicate must NEVER be consulted in MODE_TEST on opportunistic path")
		}
	})

	t.Run("opportunistic STARTTLS splice reports Protocol=STARTTLS", func(t *testing.T) {
		pTls.ResetCAReadyForTest()
		t.Cleanup(pTls.ResetCAReadyForTest)

		addr, clientCfg := startTLSDBFixture(t, "opp-starttls.noca.test")
		app, src := acceptedConn(t)
		_ = app.SetDeadline(time.Now().Add(15 * time.Second))

		p := New(zap.NewNop(), nil, config.New())
		p.peekChunkWindow = 100 * time.Millisecond
		p.SetNoCATLSPredicate(func(NoCATLSPassthroughInfo) bool { return true })
		t.Cleanup(func() { p.SetNoCATLSPredicate(nil) })

		hookCh := make(chan NoCATLSPassthroughInfo, 2)
		p.SetNoCATLSPassthroughHook(func(info NoCATLSPassthroughInfo) { hookCh <- info })

		done := make(chan error, 1)
		go func() {
			done <- p.opportunisticTLSIntercept(
				withConnNoCADecision(context.Background()),
				models.MODE_RECORD,
				src, addr, nil, time.Time{},
				models.OutgoingOptions{SrcPid: 888},
			)
		}()

		if _, err := app.Write([]byte{0, 0, 0, 8, 4, 0xd2, 0x16, 0x2f}); err != nil {
			t.Fatal(err)
		}
		ack := make([]byte, 1)
		if _, err := io.ReadFull(app, ack); err != nil || ack[0] != 'S' {
			t.Fatalf("ack %q err=%v", ack, err)
		}
		client := tls.Client(app, clientCfg())
		if err := client.Handshake(); err != nil {
			t.Fatalf("opportunistic STARTTLS splice handshake failed: %v", err)
		}
		_, _ = client.Write([]byte("SELECT 1\n"))
		resp, err := bufio.NewReader(client).ReadString('\n')
		if err != nil || resp != "db-ok:SELECT 1\n" {
			t.Fatalf("got %q err=%v", resp, err)
		}
		_ = client.Close()
		_ = awaitEvent(t, done, "opportunistic STARTTLS exit")

		info := awaitEvent(t, hookCh, "opportunistic STARTTLS passthrough hook")
		if info.Protocol != "STARTTLS" {
			t.Fatalf("hook Protocol = %q, want STARTTLS", info.Protocol)
		}
	})

	t.Run("noCADBProtocolName maps postgres_v2 to PostgreSQL", func(t *testing.T) {
		if got := noCADBProtocolName(string(integrations.POSTGRES_V2)); got != "PostgreSQL" {
			t.Fatalf("noCADBProtocolName(postgres_v2) = %q, want PostgreSQL", got)
		}
	})
}
