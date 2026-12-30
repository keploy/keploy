package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	mysqlreplayer "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/models"
	mysqlmodels "go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

type arrivalTestDestInfo struct {
	dest *agent.NetworkAddress
}

func (d arrivalTestDestInfo) Get(context.Context, uint16) (*agent.NetworkAddress, error) {
	return d.dest, nil
}

func (d arrivalTestDestInfo) Delete(context.Context, uint16) error { return nil }

// arrivalScriptParser runs a controllable handler over real Proxy.Serve
// connections so tests can control exactly when MarkCallRound runs relative to
// connection accept, Read, Write, and test response receipt.
type arrivalScriptParser struct {
	mu            sync.Mutex
	handler       func(ctx context.Context, src net.Conn, mockDb integrations.MockMemDb) error
	recordHandler func(ctx context.Context, session *integrations.RecordSession) error
}

func (*arrivalScriptParser) MatchType(context.Context, []byte) bool { return true }
func (p *arrivalScriptParser) RecordOutgoing(ctx context.Context, session *integrations.RecordSession) error {
	p.mu.Lock()
	h := p.recordHandler
	p.mu.Unlock()
	if h != nil {
		return h(ctx, session)
	}
	return nil
}
func (*arrivalScriptParser) MockNoise() mocknoise.Adapter { return nil }
func (p *arrivalScriptParser) MockOutgoing(ctx context.Context, src net.Conn, _ *models.ConditionalDstCfg, mockDb integrations.MockMemDb, _ models.OutgoingOptions) error {
	p.mu.Lock()
	h := p.handler
	p.mu.Unlock()
	if h != nil {
		return h(ctx, src, mockDb)
	}
	return nil
}

type arrivalMultiplexedParser struct {
	arrivalScriptParser
}

var _ integrations.RequestHolding = (*arrivalMultiplexedParser)(nil)

func (*arrivalMultiplexedParser) HoldsRequests() bool { return true }

func startArrivalTestProxy(t *testing.T, parser integrations.Integrations, typ integrations.IntegrationType) (*Proxy, *MockManager, string) {
	t.Helper()
	prevSkip := SkipNsswitchForTest
	SkipNsswitchForTest = true
	t.Cleanup(func() { SkipNsswitchForTest = prevSkip })
	cfg := config.New()
	cfg.Agent.Mode = models.MODE_TEST
	cfg.ProxyPort = 0

	dst := &agent.NetworkAddress{
		Version:  4,
		IPv4Addr: 0x7f000001,
		Port:     8096,
	}
	p := New(zap.NewNop(), arrivalTestDestInfo{dest: dst}, cfg)
	p.Integrations = map[integrations.IntegrationType]integrations.Integrations{typ: parser}
	p.integrationsPriority = []ParserPriority{{Priority: 1, ParserType: typ}}

	if err := p.Mock(context.Background(), models.OutgoingOptions{
		DisableMysqlAutoDetect: true,
		Mocking:                true,
	}); err != nil {
		t.Fatalf("p.Mock: %v", err)
	}
	mm := p.getMockManager()
	if mm == nil {
		t.Fatal("p.getMockManager() = nil")
	}
	mm.SetExactMatching(true)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now().Add(time.Hour))

	ctx, cancel := context.WithCancel(context.Background())
	p.StartErrorDrain(ctx)

	ready := make(chan error, 1)
	done := make(chan error, 1)
	go func() { done <- p.Serve(ctx, ready) }()
	if err := <-ready; err != nil {
		cancel()
		t.Fatalf("p.Serve ready: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return p, mm, p.Listener.Addr().String()
}

func reportLineMiss(ctx context.Context, mockDb integrations.MockMemDb, summary string) {
	call := integrations.MarkCallRound(mockDb)
	r := mismatch.NewReport(mismatch.ProtocolHTTP, summary).WithDestination("localhost:8096").Build()
	integrations.StampMark(r, call)
	models.ReportMockMismatch(ctx, models.NewMockMismatchError(models.ErrNoMockMatched, r))
}

func TestCallArrivalTimestampAttribution(t *testing.T) {
	t.Run("pre-response fanout calls delayed past respAt keep accept arrival time", func(t *testing.T) {
		const fanout = 16
		gate := make(chan struct{})
		entered := make(chan struct{}, fanout)
		parser := &arrivalScriptParser{
			handler: func(ctx context.Context, src net.Conn, mockDb integrations.MockMemDb) error {
				br := bufio.NewReader(src)
				line, err := br.ReadString('\n')
				if err != nil {
					return err
				}
				entered <- struct{}{}
				<-gate
				reportLineMiss(ctx, mockDb, strings.TrimSpace(line))
				return nil
			},
		}
		p, mm, addr := startArrivalTestProxy(t, parser, integrations.HTTP)
		mm.ServeExactTest("get-fanout-1", nil)
		p.BeginTestErrorCapture()

		conns := make([]net.Conn, 0, fanout)
		for i := 0; i < fanout; i++ {
			c, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatalf("dial %d: %v", i, err)
			}
			conns = append(conns, c)
		}
		defer func() {
			for _, c := range conns {
				_ = c.Close()
			}
		}()
		for i, c := range conns {
			if _, err := fmt.Fprintf(c, "GET /fanout/%d\n", i); err != nil {
				t.Fatalf("write %d: %v", i, err)
			}
		}
		// Wait until all 16 handlers are active (accepted + read before respAt).
		for i := 0; i < fanout; i++ {
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for fanout handler %d/%d", i+1, fanout)
			}
		}

		// App writes HTTP 200 now; MarkCallRound is delayed past respAt.
		respAt := time.Now()
		time.Sleep(15 * time.Millisecond)
		close(gate)

		// Wait for all 16 connections to close (misses filed before handler exit).
		buf := make([]byte, 1)
		for _, c := range conns {
			_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, _ = c.Read(buf)
		}

		got, err := p.GetMockErrors(models.WithTestEndRead(context.Background(), "get-fanout-1"))
		if err != nil {
			t.Fatalf("GetMockErrors: %v", err)
		}
		if len(got) != fanout {
			t.Fatalf("got %d misses, want %d", len(got), fanout)
		}
		before := 0
		for _, c := range got {
			if !c.ArrivalAt {
				t.Errorf("call %q has ArrivalAt=false; want true", c.ActualSummary)
				continue
			}
			if !c.At.After(respAt) {
				before++
			} else {
				t.Errorf("pre-response call %q has At=%v AFTER respAt=%v (delta=%v)", c.ActualSummary, c.At, respAt, c.At.Sub(respAt))
			}
		}
		if before != fanout {
			t.Fatalf("pre-response fanout calls with At <= respAt = %d, want %d", before, fanout)
		}
	})

	t.Run("genuine post-response call on fresh connection during settle stays after respAt", func(t *testing.T) {
		parser := &arrivalScriptParser{
			handler: func(ctx context.Context, src net.Conn, mockDb integrations.MockMemDb) error {
				br := bufio.NewReader(src)
				line, err := br.ReadString('\n')
				if err != nil {
					return err
				}
				reportLineMiss(ctx, mockDb, strings.TrimSpace(line))
				return nil
			},
		}
		p, mm, addr := startArrivalTestProxy(t, parser, integrations.HTTP)
		mm.ServeExactTest("test-1", nil)
		p.BeginTestErrorCapture()

		// App writes HTTP 200, then fires a post-response call while test-1's
		// view is still open during window-close settle.
		respAt := time.Now()
		time.Sleep(5 * time.Millisecond)

		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("dial post-response: %v", err)
		}
		defer func() { _ = c.Close() }()
		if _, err := io.WriteString(c, "POST /audit\n"); err != nil {
			t.Fatalf("write post-response: %v", err)
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _ = c.Read(make([]byte, 1))

		got, err := p.GetMockErrors(models.WithTestEndRead(context.Background(), "test-1"))
		if err != nil {
			t.Fatalf("GetMockErrors: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("got %d misses, want 1", len(got))
		}
		if !got[0].ArrivalAt || !got[0].At.After(respAt) {
			t.Fatalf("post-response fresh call: ArrivalAt=%v At=%v, want ArrivalAt=true and At > respAt=%v", got[0].ArrivalAt, got[0].At, respAt)
		}
	})

	t.Run("genuine post-response call on pre-warmed idle connection stays after respAt", func(t *testing.T) {
		parser := &arrivalScriptParser{
			handler: func(ctx context.Context, src net.Conn, mockDb integrations.MockMemDb) error {
				br := bufio.NewReader(src)
				line, err := br.ReadString('\n')
				if err != nil {
					return err
				}
				reportLineMiss(ctx, mockDb, strings.TrimSpace(line))
				return nil
			},
		}
		p, mm, addr := startArrivalTestProxy(t, parser, integrations.HTTP)
		// Connection accepted during startup/pool BEFORE test-1 opens.
		mm.ServeExactPool("", nil)

		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("dial pre-warmed: %v", err)
		}
		defer func() { _ = c.Close() }()
		// Let accept complete while pool view is active (acceptTest == "").
		time.Sleep(10 * time.Millisecond)

		mm.ServeExactTest("test-1", nil)
		p.BeginTestErrorCapture()
		respAt := time.Now()
		time.Sleep(10 * time.Millisecond)

		// Now the app sends a post-response call on the pre-warmed socket.
		if _, err := io.WriteString(c, "POST /audit-prewarmed\n"); err != nil {
			t.Fatalf("write pre-warmed: %v", err)
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _ = c.Read(make([]byte, 1))

		got, err := p.GetMockErrors(models.WithTestEndRead(context.Background(), "test-1"))
		if err != nil {
			t.Fatalf("GetMockErrors: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("got %d misses, want 1", len(got))
		}
		if !got[0].ArrivalAt || !got[0].At.After(respAt) {
			t.Fatalf("post-response pre-warmed call: ArrivalAt=%v At=%v, want ArrivalAt=true and At > respAt=%v", got[0].ArrivalAt, got[0].At, respAt)
		}
	})

	t.Run("reused keep-alive connection distinguishes pre-response vs post-response second call", func(t *testing.T) {
		for _, preResponseSecond := range []bool{false, true} {
			name := "post-response second call stays after respAt"
			if preResponseSecond {
				name = "pre-response second call delayed past respAt stays before respAt"
			}
			t.Run(name, func(t *testing.T) {
				req2Read := make(chan struct{}, 1)
				req2Gate := make(chan struct{})
				parser := &arrivalScriptParser{
					handler: func(ctx context.Context, src net.Conn, mockDb integrations.MockMemDb) error {
						br := bufio.NewReader(src)
						if _, err := br.ReadString('\n'); err != nil {
							return err
						}
						// Answer Request #1 via Write().
						if _, err := io.WriteString(src, "OK\n"); err != nil {
							return err
						}
						// Read Request #2 on the same keep-alive socket.
						line2, err := br.ReadString('\n')
						if err != nil {
							return err
						}
						req2Read <- struct{}{}
						if preResponseSecond {
							<-req2Gate
						}
						reportLineMiss(ctx, mockDb, strings.TrimSpace(line2))
						return nil
					},
				}
				p, mm, addr := startArrivalTestProxy(t, parser, integrations.HTTP)
				mm.ServeExactTest("test-1", nil)
				p.BeginTestErrorCapture()

				c, err := net.Dial("tcp", addr)
				if err != nil {
					t.Fatalf("dial keep-alive: %v", err)
				}
				defer func() { _ = c.Close() }()
				if _, err := io.WriteString(c, "GET /req1\n"); err != nil {
					t.Fatalf("write req1: %v", err)
				}
				resp1, err := bufio.NewReader(c).ReadString('\n')
				if err != nil || strings.TrimSpace(resp1) != "OK" {
					t.Fatalf("read resp1 = %q, %v; want OK", resp1, err)
				}

				var respAt time.Time
				if preResponseSecond {
					if _, err := io.WriteString(c, "GET /req2-before\n"); err != nil {
						t.Fatalf("write req2: %v", err)
					}
					select {
					case <-req2Read:
					case <-time.After(5 * time.Second):
						t.Fatal("timed out waiting for req2 read")
					}
					respAt = time.Now()
					time.Sleep(15 * time.Millisecond)
					close(req2Gate)
				} else {
					respAt = time.Now()
					time.Sleep(10 * time.Millisecond)
					if _, err := io.WriteString(c, "POST /req2-after\n"); err != nil {
						t.Fatalf("write req2: %v", err)
					}
					select {
					case <-req2Read:
					case <-time.After(5 * time.Second):
						t.Fatal("timed out waiting for req2 read")
					}
				}
				_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
				_, _ = c.Read(make([]byte, 1))

				got, err := p.GetMockErrors(models.WithTestEndRead(context.Background(), "test-1"))
				if err != nil {
					t.Fatalf("GetMockErrors: %v", err)
				}
				if len(got) != 1 {
					t.Fatalf("got %d misses, want 1", len(got))
				}
				if !got[0].ArrivalAt {
					t.Fatalf("keep-alive call has ArrivalAt=false")
				}
				if preResponseSecond && got[0].At.After(respAt) {
					t.Fatalf("pre-response keep-alive call: At=%v > respAt=%v", got[0].At, respAt)
				}
				if !preResponseSecond && !got[0].At.After(respAt) {
					t.Fatalf("post-response keep-alive call: At=%v <= respAt=%v", got[0].At, respAt)
				}
			})
		}
	})

	t.Run("multiplexed RequestHolding parser does not bleed stream 1 read time into stream 2", func(t *testing.T) {
		stream1Read := make(chan struct{}, 1)
		stream2Gate := make(chan struct{})
		parser := &arrivalMultiplexedParser{
			arrivalScriptParser: arrivalScriptParser{
				handler: func(ctx context.Context, src net.Conn, mockDb integrations.MockMemDb) error {
					br := bufio.NewReader(src)
					// Connection preface + server SETTINGS Write().
					if _, err := br.ReadString('\n'); err != nil {
						return err
					}
					if _, err := io.WriteString(src, "SETTINGS\n"); err != nil {
						return err
					}
					// Stream 1 opens before respAt and stays open without writing.
					if _, err := br.ReadString('\n'); err != nil {
						return err
					}
					stream1Read <- struct{}{}
					// Stream 2 arrives after respAt while Stream 1 has not written.
					line2, err := br.ReadString('\n')
					if err != nil {
						return err
					}
					<-stream2Gate
					reportLineMiss(ctx, mockDb, strings.TrimSpace(line2))
					return nil
				},
			},
		}
		p, mm, addr := startArrivalTestProxy(t, parser, integrations.GRPC)
		mm.ServeExactTest("test-1", nil)
		p.BeginTestErrorCapture()

		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("dial mux: %v", err)
		}
		defer func() { _ = c.Close() }()
		if _, err := io.WriteString(c, "PREFACE\n"); err != nil {
			t.Fatalf("write preface: %v", err)
		}
		if _, err := bufio.NewReader(c).ReadString('\n'); err != nil {
			t.Fatalf("read settings: %v", err)
		}
		if _, err := io.WriteString(c, "STREAM1\n"); err != nil {
			t.Fatalf("write stream1: %v", err)
		}
		select {
		case <-stream1Read:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for stream1")
		}

		respAt := time.Now()
		time.Sleep(10 * time.Millisecond)
		if _, err := io.WriteString(c, "STREAM2-AFTER\n"); err != nil {
			t.Fatalf("write stream2: %v", err)
		}
		close(stream2Gate)
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _ = c.Read(make([]byte, 1))

		got, err := p.GetMockErrors(models.WithTestEndRead(context.Background(), "test-1"))
		if err != nil {
			t.Fatalf("GetMockErrors: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("got %d misses, want 1", len(got))
		}
		if !got[0].ArrivalAt || !got[0].At.After(respAt) {
			t.Fatalf("multiplexed stream 2 post-response call: ArrivalAt=%v At=%v, want ArrivalAt=true and At > respAt=%v", got[0].ArrivalAt, got[0].At, respAt)
		}
	})

	t.Run("gap-started background call reaching into test-2 keeps pre-test-2 arrival while test-2 own call stays in-test", func(t *testing.T) {
		bgRead := make(chan struct{}, 1)
		bgGate := make(chan struct{})
		ownRead := make(chan struct{}, 1)
		ownGate := make(chan struct{})
		parser := &arrivalScriptParser{
			handler: func(ctx context.Context, src net.Conn, mockDb integrations.MockMemDb) error {
				br := bufio.NewReader(src)
				line, err := br.ReadString('\n')
				if err != nil {
					return err
				}
				summary := strings.TrimSpace(line)
				if strings.Contains(summary, "/slowbg") {
					bgRead <- struct{}{}
					<-bgGate
				} else {
					ownRead <- struct{}{}
					<-ownGate
				}
				reportLineMiss(ctx, mockDb, summary)
				return nil
			},
		}
		p, mm, addr := startArrivalTestProxy(t, parser, integrations.HTTP)
		// Gap between test-1 and test-2: pool view open.
		mm.ServeExactPool("", nil)

		bgConn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("dial slowbg: %v", err)
		}
		defer func() { _ = bgConn.Close() }()
		if _, err := io.WriteString(bgConn, "GET /slowbg\n"); err != nil {
			t.Fatalf("write slowbg: %v", err)
		}
		select {
		case <-bgRead:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for slowbg read")
		}

		// test-2 now opens and receives its request AFTER slowbg already arrived.
		time.Sleep(10 * time.Millisecond)
		mm.ServeExactTest("test-2", nil)
		p.BeginTestErrorCapture()
		test2ReqSentAt := time.Now()
		time.Sleep(5 * time.Millisecond)

		// test-2 makes its own synchronous dependency call before answering.
		ownConn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("dial own: %v", err)
		}
		defer func() { _ = ownConn.Close() }()
		if _, err := io.WriteString(ownConn, "GET /test2-own\n"); err != nil {
			t.Fatalf("write own: %v", err)
		}
		select {
		case <-ownRead:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for own read")
		}

		// Both calls reach MarkCallRound after test-2's response is sent.
		test2RespAt := time.Now()
		time.Sleep(15 * time.Millisecond)
		close(bgGate)
		close(ownGate)

		buf := make([]byte, 1)
		_ = bgConn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _ = bgConn.Read(buf)
		_ = ownConn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _ = ownConn.Read(buf)

		got, err := p.GetMockErrors(models.WithTestEndRead(context.Background(), "test-2"))
		if err != nil {
			t.Fatalf("GetMockErrors: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("got %d misses, want 2 (%+v)", len(got), got)
		}
		var sawBG, sawOwn bool
		for _, c := range got {
			if !c.ArrivalAt {
				t.Fatalf("call %q has ArrivalAt=false", c.ActualSummary)
			}
			switch c.ActualSummary {
			case "GET /slowbg":
				sawBG = true
				if !c.At.Before(test2ReqSentAt) {
					t.Errorf("gap-started /slowbg At=%v is not before test2ReqSentAt=%v", c.At, test2ReqSentAt)
				}
			case "GET /test2-own":
				sawOwn = true
				if !c.At.After(test2ReqSentAt) || c.At.After(test2RespAt) {
					t.Errorf("test-2 own call At=%v not in (%v, %v]", c.At, test2ReqSentAt, test2RespAt)
				}
			}
		}
		if !sawBG || !sawOwn {
			t.Fatalf("missing expected misses: sawBG=%v sawOwn=%v (%+v)", sawBG, sawOwn, got)
		}
	})

	t.Run("plain HTTP connection dialled inside test but first written after response keeps post-response arrival", func(t *testing.T) {
		parser := &arrivalScriptParser{
			handler: func(ctx context.Context, src net.Conn, mockDb integrations.MockMemDb) error {
				line, err := bufio.NewReader(src).ReadString('\n')
				if err != nil {
					return err
				}
				reportLineMiss(ctx, mockDb, strings.TrimSpace(line))
				return nil
			},
		}
		p, mm, addr := startArrivalTestProxy(t, parser, integrations.HTTP)
		mm.ServeExactTest("test-1", nil)
		p.BeginTestErrorCapture()

		// Dial inside test-1 and leave the socket idle (no bytes written yet),
		// mimicking http.Transport placing a speculative dial into its idle pool.
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("dial idle conn: %v", err)
		}
		defer func() { _ = c.Close() }()
		// Wait long enough for Accept + serveConnection's initial Read to block.
		time.Sleep(40 * time.Millisecond)

		respAt := time.Now()
		time.Sleep(20 * time.Millisecond)
		if _, err := io.WriteString(c, "POST /audit-after-resp\n"); err != nil {
			t.Fatalf("write post-response call: %v", err)
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _ = c.Read(make([]byte, 1))

		got, err := p.GetMockErrors(models.WithTestEndRead(context.Background(), "test-1"))
		if err != nil {
			t.Fatalf("GetMockErrors: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("got %d misses, want 1", len(got))
		}
		if !got[0].ArrivalAt || !got[0].At.After(respAt) {
			t.Fatalf("idle conn dialled in test then written after resp: ArrivalAt=%v At=%v, want ArrivalAt=true and At > respAt=%v", got[0].ArrivalAt, got[0].At, respAt)
		}
	})

	t.Run("pre-warmed TLS 1.3 connection handshake does not backdate post-response first request", func(t *testing.T) {
		parser := &arrivalScriptParser{
			handler: func(ctx context.Context, src net.Conn, mockDb integrations.MockMemDb) error {
				line, err := bufio.NewReader(src).ReadString('\n')
				if err != nil {
					return err
				}
				reportLineMiss(ctx, mockDb, strings.TrimSpace(line))
				return nil
			},
		}
		p, mm, addr := startArrivalTestProxy(t, parser, integrations.HTTP)
		// Pre-warm TLS 1.3 connection with ClientSessionCache == nil (matching
		// Go net/http.Transport default so no post-handshake session ticket
		// Write clears the client Finished Read stamp).
		raw, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("dial tls: %v", err)
		}
		defer func() { _ = raw.Close() }()
		tlsConn := tls.Client(raw, &tls.Config{
			InsecureSkipVerify: true, //nolint:gosec // local test proxy CA
			ServerName:         "dep.example",
			MinVersion:         tls.VersionTLS13,
			MaxVersion:         tls.VersionTLS13,
		})
		if err := tlsConn.Handshake(); err != nil {
			t.Fatalf("tls 1.3 handshake: %v", err)
		}

		time.Sleep(15 * time.Millisecond)
		mm.ServeExactTest("test-1", nil)
		p.BeginTestErrorCapture()
		respAt := time.Now()
		time.Sleep(20 * time.Millisecond)

		if _, err := io.WriteString(tlsConn, "POST /tls-audit-after-resp\n"); err != nil {
			t.Fatalf("write post-response tls request: %v", err)
		}
		_ = tlsConn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _ = tlsConn.Read(make([]byte, 1))

		got, err := p.GetMockErrors(models.WithTestEndRead(context.Background(), "test-1"))
		if err != nil {
			t.Fatalf("GetMockErrors: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("got %d misses, want 1", len(got))
		}
		if !got[0].ArrivalAt || !got[0].At.After(respAt) {
			t.Fatalf("pre-warmed TLS 1.3 post-response request: ArrivalAt=%v At=%v, want ArrivalAt=true and At > respAt=%v", got[0].ArrivalAt, got[0].At, respAt)
		}
	})

	t.Run("MySQL one-way COM_STMT_CLOSE does not taint post-response miss arrival", func(t *testing.T) {
		p, mm, _ := startArrivalTestProxy(t, &arrivalScriptParser{}, integrations.MYSQL)
		t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

		handshakeMock := &models.Mock{
			Version: "api.keploy.io/v1beta1",
			Name:    "mysql-hs",
			Kind:    models.MySQL,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "config"},
				ReqTimestampMock: t0,
				ResTimestampMock: t0.Add(time.Millisecond),
				MySQLRequests: []mysqlmodels.Request{{
					PacketBundle: mysqlmodels.PacketBundle{
						Header: &mysqlmodels.PacketInfo{
							Header: &mysqlmodels.Header{PayloadLength: 55, SequenceID: 1},
							Type:   "HandshakeResponse41",
						},
						Message: &mysqlmodels.HandshakeResponse41Packet{
							CapabilityFlags: 0x000fa205,
							MaxPacketSize:   16777216,
							CharacterSet:    33,
							Username:        "app",
							AuthPluginName:  "mysql_native_password",
						},
					},
				}},
				MySQLResponses: []mysqlmodels.Response{
					{
						PacketBundle: mysqlmodels.PacketBundle{
							Header: &mysqlmodels.PacketInfo{
								Header: &mysqlmodels.Header{PayloadLength: 74, SequenceID: 0},
								Type:   "HandshakeV10",
							},
							Message: &mysqlmodels.HandshakeV10Packet{
								ProtocolVersion: 10,
								ServerVersion:   "8.0.36",
								ConnectionID:    1,
								AuthPluginData:  []byte("12345678901234567890"),
								CapabilityFlags: 0x000fa205,
								CharacterSet:    33,
								StatusFlags:     2,
								AuthPluginName:  "mysql_native_password",
							},
						},
					},
					{
						PacketBundle: mysqlmodels.PacketBundle{
							Header: &mysqlmodels.PacketInfo{
								Header: &mysqlmodels.Header{PayloadLength: 7, SequenceID: 2},
								Type:   "OK",
							},
							Message: &mysqlmodels.OKPacket{},
						},
					},
				},
			},
		}
		handshakeMock.TestModeInfo.Lifetime = models.LifetimeSession

		stmtCloseMock := &models.Mock{
			Version: "api.keploy.io/v1beta1",
			Name:    "mysql-stmt-close",
			Kind:    models.MySQL,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "config"},
				ReqTimestampMock: t0.Add(2 * time.Millisecond),
				ResTimestampMock: t0.Add(3 * time.Millisecond),
				MySQLRequests: []mysqlmodels.Request{{
					PacketBundle: mysqlmodels.PacketBundle{
						Header: &mysqlmodels.PacketInfo{
							Header: &mysqlmodels.Header{PayloadLength: 5, SequenceID: 0},
							Type:   "COM_STMT_CLOSE",
						},
						Message: &mysqlmodels.StmtClosePacket{StatementID: 7},
					},
				}},
			},
		}
		stmtCloseMock.TestModeInfo.Lifetime = models.LifetimeSession

		mm.SetMocksWithWindow(nil, []*models.Mock{handshakeMock, stmtCloseMock}, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactTest("test-1", nil)
		mm.ServeExactWorker([]string{handshakeMock.Name, stmtCloseMock.Name})
		p.BeginTestErrorCapture()

		clientSide, serverSide := net.Pipe()
		defer func() { _ = clientSide.Close() }()
		defer func() { _ = serverSide.Close() }()

		arrival := &arrivalTracker{acceptAt: time.Now(), acceptTest: "test-1"}
		wrappedServer := newArrivalConn(serverSide, arrival)
		replayCtx := withConnArrival(context.Background(), arrival)
		replayCtx = models.WithMockMismatchReporter(replayCtx, func(err error) {
			p.sendMockNotFoundErrorFrom(replayCtx, err, 0, 0, &models.ConditionalDstCfg{Addr: "127.0.0.1:3306"})
		})

		done := make(chan error, 1)
		go func() {
			done <- mysqlreplayer.Replay(replayCtx, zap.NewNop(), wrappedServer, &models.ConditionalDstCfg{Addr: "127.0.0.1:3306"}, mm, models.OutgoingOptions{})
		}()

		readMySQLPkt := func(c net.Conn) []byte {
			t.Helper()
			hdr := make([]byte, 4)
			if _, err := io.ReadFull(c, hdr); err != nil {
				t.Fatalf("read mysql header: %v", err)
			}
			n := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
			body := make([]byte, n)
			if _, err := io.ReadFull(c, body); err != nil {
				t.Fatalf("read mysql payload: %v", err)
			}
			return body
		}
		writeMySQLPkt := func(c net.Conn, seq byte, payload []byte) {
			t.Helper()
			hdr := []byte{byte(len(payload)), byte(len(payload) >> 8), byte(len(payload) >> 16), seq}
			if _, err := c.Write(append(hdr, payload...)); err != nil {
				t.Fatalf("write mysql packet: %v", err)
			}
		}

		_ = clientSide.SetDeadline(time.Now().Add(10 * time.Second))
		// 1. HandshakeV10 -> HandshakeResponse41 -> OK
		_ = readMySQLPkt(clientSide)
		hsResp := make([]byte, 32)
		binary.LittleEndian.PutUint32(hsResp[0:4], 0x000fa205)
		binary.LittleEndian.PutUint32(hsResp[4:8], 16777216)
		hsResp[8] = 33
		hsResp = append(hsResp, append([]byte("app\x00\x00"), []byte("mysql_native_password\x00")...)...)
		writeMySQLPkt(clientSide, 1, hsResp)
		okPkt := readMySQLPkt(clientSide)
		if len(okPkt) == 0 || okPkt[0] != 0x00 {
			t.Fatalf("expected MySQL OK after login, got %x", okPkt)
		}

		// 2. One-way matched COM_STMT_CLOSE (no response written by server).
		writeMySQLPkt(clientSide, 0, []byte{0x19, 7, 0, 0, 0})
		time.Sleep(25 * time.Millisecond)

		// 3. Test handler finishes and sends response.
		respAt := time.Now()
		time.Sleep(25 * time.Millisecond)

		// 4. Post-response unrecorded query misses on the same connection.
		writeMySQLPkt(clientSide, 0, append([]byte{0x03}, []byte("SELECT 999")...))
		_ = readMySQLPkt(clientSide) // ERR packet answering the miss
		_ = clientSide.Close()
		<-done

		got, err := p.GetMockErrors(models.WithTestEndRead(context.Background(), "test-1"))
		if err != nil {
			t.Fatalf("GetMockErrors: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("got %d misses, want 1 (%+v)", len(got), got)
		}
		if !got[0].ArrivalAt || !got[0].At.After(respAt) {
			t.Fatalf("post-response MySQL miss after COM_STMT_CLOSE: ArrivalAt=%v At=%v, want ArrivalAt=true and At > respAt=%v", got[0].ArrivalAt, got[0].At, respAt)
		}
	})

	t.Run("memcached noreply inside test does not backdate post-response unrecorded get", func(t *testing.T) {
		noreplyRead := make(chan struct{}, 1)
		parser := &arrivalScriptParser{
			handler: func(ctx context.Context, src net.Conn, mockDb integrations.MockMemDb) error {
				br := bufio.NewReader(src)
				// 1. Memcached set ... noreply (no server Write).
				if _, err := br.ReadString('\n'); err != nil {
					return err
				}
				if _, err := br.ReadString('\n'); err != nil {
					return err
				}
				noreplyRead <- struct{}{}
				// 2. Subsequent unrecorded get on the same connection after respAt.
				line, err := br.ReadString('\n')
				if err != nil {
					return err
				}
				reportLineMiss(ctx, mockDb, strings.TrimSpace(line))
				return nil
			},
		}
		p, mm, addr := startArrivalTestProxy(t, parser, integrations.IntegrationType("memcached"))
		mm.ServeExactTest("test-1", nil)
		p.BeginTestErrorCapture()

		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("dial memcached: %v", err)
		}
		defer func() { _ = c.Close() }()
		if _, err := io.WriteString(c, "set k 0 0 1 noreply\r\n1\r\n"); err != nil {
			t.Fatalf("write noreply: %v", err)
		}
		select {
		case <-noreplyRead:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for memcached noreply read")
		}

		// Test answer completes; 50 ms later an unrecorded background get
		// arrives on the same connection.
		respAt := time.Now()
		time.Sleep(50 * time.Millisecond)
		if _, err := io.WriteString(c, "get missing\r\n"); err != nil {
			t.Fatalf("write post-response get: %v", err)
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _ = c.Read(make([]byte, 1))

		got, err := p.GetMockErrors(models.WithTestEndRead(context.Background(), "test-1"))
		if err != nil {
			t.Fatalf("GetMockErrors: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("got %d misses, want 1 (%+v)", len(got), got)
		}
		if !got[0].ArrivalAt || !got[0].At.After(respAt) {
			t.Fatalf("post-response memcached get after noreply: ArrivalAt=%v At=%v, want ArrivalAt=true and At > respAt=%v", got[0].ArrivalAt, got[0].At, respAt)
		}
	})

	t.Run("recording mode passes bare connection without arrivalConn wrapper", func(t *testing.T) {
		hasArrivalWrapper := func(conn net.Conn) bool {
			for c := conn; c != nil; {
				if _, ok := c.(*arrivalConn); ok {
					return true
				}
				switch u := c.(type) {
				case interface{ Unwrap() net.Conn }:
					c = u.Unwrap()
				case interface{ NetConn() net.Conn }:
					c = u.NetConn()
				default:
					return false
				}
			}
			return false
		}

		for _, useTLS := range []bool{false, true} {
			name := "plaintext"
			if useTLS {
				name = "tls"
			}
			t.Run(name, func(t *testing.T) {
				prevSkip := SkipNsswitchForTest
				SkipNsswitchForTest = true
				t.Cleanup(func() { SkipNsswitchForTest = prevSkip })

				var upPort uint32
				if useTLS {
					ts := httptest.NewTLSServer(http.NotFoundHandler())
					defer ts.Close()
					u, uerr := url.Parse(ts.URL)
					if uerr != nil {
						t.Fatalf("parse tls server url: %v", uerr)
					}
					portNum, perr := strconv.Atoi(u.Port())
					if perr != nil {
						t.Fatalf("parse tls server port: %v", perr)
					}
					upPort = uint32(portNum)
				} else {
					upstream, err := net.Listen("tcp", "127.0.0.1:0")
					if err != nil {
						t.Fatalf("listen upstream: %v", err)
					}
					defer func() { _ = upstream.Close() }()
					go func() {
						for {
							uc, uerr := upstream.Accept()
							if uerr != nil {
								return
							}
							_ = uc.Close()
						}
					}()
					upPort = uint32(upstream.Addr().(*net.TCPAddr).Port)
				}

				type recordObs struct {
					wrapped    bool
					hasArrival bool
					connType   string
				}
				obsCh := make(chan recordObs, 1)
				parser := &arrivalScriptParser{
					recordHandler: func(ctx context.Context, session *integrations.RecordSession) error {
						obsCh <- recordObs{
							wrapped:    hasArrivalWrapper(session.Ingress),
							hasArrival: connArrivalFrom(ctx) != nil,
							connType:   fmt.Sprintf("%T", session.Ingress),
						}
						return nil
					},
				}

				cfg := config.New()
				cfg.Agent.Mode = models.MODE_RECORD
				cfg.ProxyPort = 0
				dst := &agent.NetworkAddress{
					Version:  4,
					IPv4Addr: 0x7f000001,
					Port:     upPort,
				}
				p := New(zap.NewNop(), arrivalTestDestInfo{dest: dst}, cfg)
				p.Integrations = map[integrations.IntegrationType]integrations.Integrations{integrations.HTTP: parser}
				p.integrationsPriority = []ParserPriority{{Priority: 1, ParserType: integrations.HTTP}}
				if err := p.Record(context.Background(), make(chan *models.Mock, 16), models.OutgoingOptions{
					DisableMysqlAutoDetect: true,
				}); err != nil {
					t.Fatalf("p.Record: %v", err)
				}

				ctx, cancel := context.WithCancel(context.Background())
				ready := make(chan error, 1)
				done := make(chan error, 1)
				go func() { done <- p.Serve(ctx, ready) }()
				if err := <-ready; err != nil {
					cancel()
					t.Fatalf("p.Serve ready: %v", err)
				}
				t.Cleanup(func() {
					cancel()
					<-done
				})

				raw, err := net.Dial("tcp", p.Listener.Addr().String())
				if err != nil {
					t.Fatalf("dial record proxy: %v", err)
				}
				defer func() { _ = raw.Close() }()
				var clientConn net.Conn = raw
				if useTLS {
					tc := tls.Client(raw, &tls.Config{
						InsecureSkipVerify: true, //nolint:gosec // local test proxy CA
					})
					if err := tc.Handshake(); err != nil {
						t.Fatalf("tls handshake: %v", err)
					}
					clientConn = tc
				}
				if _, err := io.WriteString(clientConn, "GET /rec HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n"); err != nil {
					t.Fatalf("write record request: %v", err)
				}

				select {
				case obs := <-obsCh:
					if obs.wrapped {
						t.Fatalf("MODE_RECORD (%s) wrapped srcConn in *arrivalConn (type=%s)", name, obs.connType)
					}
					if obs.hasArrival {
						t.Fatalf("MODE_RECORD (%s) attached arrivalTracker to parserCtx", name)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("timed out waiting for RecordOutgoing (%s)", name)
				}
			})
		}
	})

	t.Run("arrivalConn.CloseWrite delegates to util.CloseWriteIfPossible", func(t *testing.T) {
		a, b := net.Pipe()
		defer func() { _ = a.Close(); _ = b.Close() }()
		wrappedPipe := newArrivalConn(a, &arrivalTracker{}).(*arrivalConn)
		if err := wrappedPipe.CloseWrite(); !errors.Is(err, util.ErrCannotHalfClose) {
			t.Fatalf("arrivalConn(net.Pipe).CloseWrite() = %v, want ErrCannotHalfClose", err)
		}

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen tcp: %v", err)
		}
		defer func() { _ = ln.Close() }()
		accepted := make(chan net.Conn, 1)
		go func() {
			c, aerr := ln.Accept()
			if aerr == nil {
				accepted <- c
			}
		}()
		tc, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatalf("dial tcp: %v", err)
		}
		defer func() { _ = tc.Close() }()
		sc := <-accepted
		defer func() { _ = sc.Close() }()
		wrappedTCP := newArrivalConn(tc, &arrivalTracker{}).(*arrivalConn)
		if err := wrappedTCP.CloseWrite(); err != nil {
			t.Fatalf("arrivalConn(*net.TCPConn).CloseWrite() = %v, want nil", err)
		}
	})

	t.Run("AnswersEveryRequest closed allowlist", func(t *testing.T) {
		for _, typ := range []integrations.IntegrationType{
			integrations.HTTP,
			integrations.MYSQL,
			integrations.POSTGRES_V1,
			integrations.POSTGRES_V2,
			integrations.POSTGRES_V3,
			integrations.IntegrationType("redis"),
		} {
			if !integrations.AnswersEveryRequest(typ) {
				t.Errorf("AnswersEveryRequest(%q) = false, want true", typ)
			}
		}
		for _, typ := range []integrations.IntegrationType{
			integrations.IntegrationType("memcached"),
			integrations.IntegrationType("couchbase"),
			integrations.IntegrationType("pulsar"),
			integrations.IntegrationType("kafka"),
			integrations.GENERIC,
			integrations.GRPC,
			integrations.HTTP2,
			integrations.MONGO_V2,
			integrations.AEROSPIKE,
		} {
			if integrations.AnswersEveryRequest(typ) {
				t.Errorf("AnswersEveryRequest(%q) = true, want false", typ)
			}
		}
	})
}
