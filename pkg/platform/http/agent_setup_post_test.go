package http

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/neterr"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type resetFaultMode int

const (
	// faultResetReusedOnce sends a TCP RST on the first non-warmup request that
	// arrives on an already-used (kept-alive) connection, before writing any
	// response byte, and answers subsequent requests cleanly.
	faultResetReusedOnce resetFaultMode = iota
	// faultResetAllReused sends a TCP RST on EVERY non-warmup request arriving
	// on a reused connection, while answering fresh connections cleanly. Used
	// with 2 warmed pooled connections to prove the retry dials a fresh
	// ownConnection rather than reusing another pooled socket from a.client.
	faultResetAllReused
	// faultEOFReusedOnce cleanly closes (FIN) the kept-alive connection before
	// writing any response byte on the first non-warmup request.
	faultEOFReusedOnce
	// faultResetFreshOnce sends a TCP RST on the first non-warmup request
	// arriving on a brand-new (never-reused) connection.
	faultResetFreshOnce
	// faultResetAfterFirstByte writes a partial HTTP status line on the reused
	// connection, waits for the client's GotFirstResponseByte trace hook, and
	// then sends a TCP RST so doAgent itself fails after GotFirstResponseByte
	// has deterministically fired (even on Windows where Winsock discards unread
	// receive-buffer bytes on RST).
	faultResetAfterFirstByte
	// faultResetMidBody writes a complete 200 OK header with an unsatisfied
	// Content-Length, waits for GotFirstResponseByte, and then sends a TCP RST
	// so reading the response body fails.
	faultResetMidBody
	// faultResetAlways sends a TCP RST on every non-warmup request (both reused
	// and fresh retry connections).
	faultResetAlways
	// faultHTTP500 answers 500 Internal Server Error on the first non-warmup
	// request on a reused connection.
	faultHTTP500
	// faultHoldReusedSilent accepts a non-warmup request on a reused connection
	// and stays silent without writing any response byte until the connection
	// closes or the server shuts down (used to exercise ResponseHeaderTimeout
	// and in-flight context cancellation on a reused connection).
	faultHoldReusedSilent
)

type recordedSetupReq struct {
	method      string
	path        string
	auth        string
	contentType string
	body        string
	reusedConn  bool
}

// resettableAgentServer is a real TCP HTTP/1.1 server that gives deterministic
// control over kept-alive connections and TCP RST injection (SetLinger(0)).
type resettableAgentServer struct {
	ln        net.Listener
	mode      resetFaultMode
	instance  string
	faultDone atomic.Bool

	// firstByteSeen is closed by the test's httptrace.GotFirstResponseByte hook
	// before serveConn sends a TCP RST in faultResetAfterFirstByte /
	// faultResetMidBody, avoiding a kernel/Winsock RST race.
	firstByteSeen chan struct{}
	// holdRelease releases faultHoldReusedSilent handlers on cleanup.
	holdRelease chan struct{}
	// healthGate, when non-nil, holds /health responses until closed so two
	// concurrent /health calls open two distinct kept-alive connections.
	healthGate chan struct{}
	// healthArrived receives once for each /health request that arrives.
	healthArrived chan struct{}
	// silentArrived receives when faultHoldReusedSilent has read a request on a
	// reused connection and is holding it open.
	silentArrived chan struct{}

	mu       sync.Mutex
	closed   bool
	conns    []net.Conn
	attempts []recordedSetupReq
	wg       sync.WaitGroup
}

func newResettableAgentServer(t *testing.T, mode resetFaultMode) *resettableAgentServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &resettableAgentServer{
		ln:            ln,
		mode:          mode,
		instance:      "agent-inst-1",
		firstByteSeen: make(chan struct{}),
		holdRelease:   make(chan struct{}),
		healthArrived: make(chan struct{}, 8),
		silentArrived: make(chan struct{}, 8),
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			if s.closed {
				s.mu.Unlock()
				_ = conn.Close()
				return
			}
			s.conns = append(s.conns, conn)
			s.mu.Unlock()
			s.wg.Add(1)
			go func(c net.Conn) {
				defer s.wg.Done()
				s.serveConn(c)
			}(conn)
		}
	}()
	t.Cleanup(func() {
		close(s.holdRelease)
		_ = ln.Close()
		s.mu.Lock()
		s.closed = true
		conns := append([]net.Conn(nil), s.conns...)
		s.mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
		s.wg.Wait()
	})
	return s
}

func (s *resettableAgentServer) url() string {
	return "http://" + s.ln.Addr().String()
}

func (s *resettableAgentServer) getAttempts() []recordedSetupReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]recordedSetupReq, len(s.attempts))
	copy(out, s.attempts)
	return out
}

func rstClose(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetLinger(0)
	}
	_ = c.Close()
}

func (s *resettableAgentServer) serveConn(c net.Conn) {
	defer func() { _ = c.Close() }()
	br := bufio.NewReader(c)
	reqIdx := 0
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		bodyBytes, _ := io.ReadAll(req.Body)
		_ = req.Body.Close()

		reusedOnConn := reqIdx > 0
		reqIdx++

		if req.URL.Path == "/health" {
			select {
			case s.healthArrived <- struct{}{}:
			default:
			}
			if s.healthGate != nil {
				select {
				case <-s.healthGate:
				case <-s.holdRelease:
					return
				}
			}
			resp := "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 4\r\n\r\n\"OK\""
			if _, err := io.WriteString(c, resp); err != nil {
				return
			}
			continue
		}

		s.mu.Lock()
		s.attempts = append(s.attempts, recordedSetupReq{
			method:      req.Method,
			path:        req.URL.Path,
			auth:        req.Header.Get("Authorization"),
			contentType: req.Header.Get("Content-Type"),
			body:        string(bodyBytes),
			reusedConn:  reusedOnConn,
		})
		s.mu.Unlock()

		switch s.mode {
		case faultResetReusedOnce:
			if reusedOnConn && s.faultDone.CompareAndSwap(false, true) {
				rstClose(c)
				return
			}
		case faultResetAllReused:
			if reusedOnConn {
				rstClose(c)
				return
			}
		case faultEOFReusedOnce:
			if reusedOnConn && s.faultDone.CompareAndSwap(false, true) {
				_ = c.Close()
				return
			}
		case faultResetFreshOnce:
			if !reusedOnConn && s.faultDone.CompareAndSwap(false, true) {
				rstClose(c)
				return
			}
		case faultResetAfterFirstByte:
			if reusedOnConn && s.faultDone.CompareAndSwap(false, true) {
				_, _ = io.WriteString(c, "HTTP/1.1 200 ")
				select {
				case <-s.firstByteSeen:
				case <-s.holdRelease:
				}
				rstClose(c)
				return
			}
		case faultResetMidBody:
			if reusedOnConn && s.faultDone.CompareAndSwap(false, true) {
				_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 50\r\n\r\n")
				select {
				case <-s.firstByteSeen:
				case <-s.holdRelease:
				}
				rstClose(c)
				return
			}
		case faultResetAlways:
			rstClose(c)
			return
		case faultHTTP500:
			if reusedOnConn && s.faultDone.CompareAndSwap(false, true) {
				resp := "HTTP/1.1 500 Internal Server Error\r\nContent-Length: 4\r\n\r\nboom"
				_, _ = io.WriteString(c, resp)
				continue
			}
		case faultHoldReusedSilent:
			if reusedOnConn {
				select {
				case s.silentArrived <- struct{}{}:
				default:
				}
				<-s.holdRelease
				return
			}
		}

		respBody := s.okBody(req.URL.Path, bodyBytes)
		var b strings.Builder
		b.WriteString("HTTP/1.1 200 OK\r\n")
		b.WriteString(models.AgentInstanceHeader + ": " + s.instance + "\r\n")
		if respBody != "" {
			b.WriteString("Content-Type: application/json\r\n")
		}
		fmt.Fprintf(&b, "Content-Length: %d\r\n\r\n", len(respBody))
		b.WriteString(respBody)
		if _, err := io.WriteString(c, b.String()); err != nil {
			return
		}
	}
}

func (s *resettableAgentServer) okBody(path string, reqBody []byte) string {
	switch path {
	case "/mock":
		b, _ := json.Marshal(models.AgentResp{IsSuccess: true})
		return string(b)
	case "/hooks/clock-run", "/real":
		return ""
	case "/scope/table":
		b, _ := json.Marshal(models.ScopeTableResp{Status: "ok"})
		return string(b)
	case "/replay/clock":
		return `{"status":"ok"}`
	case "/replay/gate":
		var g models.ScopeGateReq
		_ = json.Unmarshal(reqBody, &g)
		b, _ := json.Marshal(models.ScopeGateResp{
			V:      models.ScopeProtocolVersion,
			Status: "ok",
			Skips:  len(g.Skip),
			Needs:  len(g.Needs),
		})
		return string(b)
	case "/test-capture/begin", "/test-window/close", "/non-idempotent":
		return `{"status":"ok"}`
	default:
		return `{"status":"ok"}`
	}
}

func newSetupPostTestClient(t *testing.T, uri, token string) *AgentClient {
	t.Helper()
	a := &AgentClient{
		logger: zap.NewNop(),
		client: agentHTTPClient(token),
		conf:   &config.Config{Agent: config.Agent{AgentURI: uri}},
	}
	t.Cleanup(func() { a.client.CloseIdleConnections() })
	return a
}

// warmKeepAlivePool sends a GET /health on a.client so the next request on
// a.client reuses a kept-alive TCP connection from the pool.
func warmKeepAlivePool(t *testing.T, a *AgentClient) {
	t.Helper()
	req, err := newAgentRequest(context.Background(), http.MethodGet, a.conf.AgentURI()+"/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := doAgent(&a.client, req)
	if err != nil {
		t.Fatalf("warm /health failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
}

// warmKeepAlivePoolTwo opens two concurrent GET /health requests held at
// srv.healthGate so a.client ends up with two idle kept-alive connections in
// its pool.
func warmKeepAlivePoolTwo(t *testing.T, srv *resettableAgentServer, a *AgentClient) {
	t.Helper()
	srv.healthGate = make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, err := newAgentRequest(context.Background(), http.MethodGet, a.conf.AgentURI()+"/health", nil)
			if err != nil {
				errs <- err
				return
			}
			res, err := doAgent(&a.client, req)
			if err != nil {
				errs <- err
				return
			}
			_, _ = io.Copy(io.Discard, res.Body)
			_ = res.Body.Close()
		}()
	}
	for range 2 {
		<-srv.healthArrived
	}
	close(srv.healthGate)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("warm /health failed: %v", err)
	}
}

type setupPostCase struct {
	name     string
	wantPath string
	call     func(ctx context.Context, a *AgentClient) error
}

func idempotentSetupPostCases() []setupPostCase {
	return []setupPostCase{
		{
			name:     "replay gate",
			wantPath: "/replay/gate",
			call: func(ctx context.Context, a *AgentClient) error {
				return a.PushScopeGate(ctx, []string{"pkg::TestA"}, "selected")
			},
		},
		{
			name:     "scope skips",
			wantPath: "/replay/gate",
			call: func(ctx context.Context, a *AgentClient) error {
				return a.PushScopeSkips(ctx, map[string]string{"pkg::TestSkip": "quarantined"}, nil, []string{"--name", "set"}, false)
			},
		},
		{
			name:     "test begins",
			wantPath: "/replay/clock",
			call: func(ctx context.Context, a *AgentClient) error {
				return a.PushTestBegins(ctx, map[string]time.Time{"pkg::TestA": time.Unix(1700000000, 0).UTC()}, nil, nil, nil)
			},
		},
		{
			name:     "proven table",
			wantPath: "/scope/table",
			call: func(ctx context.Context, a *AgentClient) error {
				return a.PushProvenTableWithStartupRules(ctx, map[string][]string{"pkg::TestA": {"mock-1"}}, map[string][]string{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, false, false)
			},
		},
		{
			name:     "scope table",
			wantPath: "/scope/table",
			call: func(ctx context.Context, a *AgentClient) error {
				return a.PushScopeTableWithBackground(ctx, map[string][]string{"pkg::TestA": {"mock-1"}}, nil, nil, nil, nil, nil, nil, false)
			},
		},
		{
			name:     "set table",
			wantPath: "/scope/table",
			call: func(ctx context.Context, a *AgentClient) error {
				return a.PushSetTable(ctx, "/repo", map[string]models.SetTable{
					"set-1": {
						Boots: map[string][]string{"app": {"mock-1"}},
						Tests: map[string][]models.Owned{"pkg::TestA": {{Name: "mock-1"}}},
					},
				})
			},
		},
		{
			name:     "mock outgoing",
			wantPath: "/mock",
			call: func(ctx context.Context, a *AgentClient) error {
				return a.MockOutgoing(ctx, models.OutgoingOptions{Mocking: true})
			},
		},
		{
			name:     "push real deps",
			wantPath: "/real",
			call: func(ctx context.Context, a *AgentClient) error {
				return a.PushRealDeps(ctx, []string{"api.example.com:443"})
			},
		},
		{
			name:     "keep real deps",
			wantPath: "/real",
			call: func(ctx context.Context, a *AgentClient) error {
				return a.KeepRealDeps(ctx, []string{"api.example.com:443"})
			},
		},
	}
}

// Every idempotent setup POST retries ONCE on a fresh connection when a reused
// kept-alive connection is reset (TCP RST) or closed (EOF) before any response
// byte, preserving its JSON body, Content-Type, Bearer token, and agent
// instance note.
func TestIdempotentSetupPOSTRetriesOnceOnReusedConnReset(t *testing.T) {
	for _, fault := range []struct {
		name string
		mode resetFaultMode
	}{
		{"tcp_rst", faultResetReusedOnce},
		{"eof_close", faultEOFReusedOnce},
	} {
		for _, tc := range idempotentSetupPostCases() {
			t.Run(fault.name+"/"+tc.name, func(t *testing.T) {
				srv := newResettableAgentServer(t, fault.mode)
				a := newSetupPostTestClient(t, srv.url(), "tok-retry")
				warmKeepAlivePool(t, a)

				if err := tc.call(context.Background(), a); err != nil {
					t.Fatalf("%s failed despite single retry on fresh connection: %v", tc.name, err)
				}

				got := srv.getAttempts()
				if len(got) != 2 {
					t.Fatalf("got %d attempts, want 2 (1 reset reused + 1 fresh retry): %+v", len(got), got)
				}
				if !got[0].reusedConn {
					t.Fatalf("attempt 1 did not reuse the kept-alive connection")
				}
				if got[1].reusedConn {
					t.Fatalf("attempt 2 reused a connection instead of dialing a fresh one")
				}
				if got[1].path != tc.wantPath || got[1].method != http.MethodPost {
					t.Fatalf("attempt 2 = %s %s, want POST %s", got[1].method, got[1].path, tc.wantPath)
				}
				if got[1].auth != "Bearer tok-retry" {
					t.Fatalf("attempt 2 auth = %q, want Bearer tok-retry", got[1].auth)
				}
				if got[1].contentType != "application/json" {
					t.Fatalf("attempt 2 Content-Type = %q, want application/json", got[1].contentType)
				}
				if got[1].body != got[0].body || got[1].body == "" {
					t.Fatalf("attempt 2 body = %q, want exact match with attempt 1 body %q", got[1].body, got[0].body)
				}
				s := instancesAt(strings.TrimPrefix(srv.url(), "http://"))
				s.mu.Lock()
				latest := s.latest
				s.mu.Unlock()
				if latest != srv.instance {
					t.Fatalf("agent instance noted = %q, want %q", latest, srv.instance)
				}
			})
		}
	}
}

// The retry MUST dial a fresh ownConnection rather than reusing another idle
// socket from a.client's pool: with two poisoned pooled connections and a
// server that resets every reused connection, retrying on &a.client grabs the
// second pooled connection and fails, while ownConnection dials fresh and wins.
func TestIdempotentSetupPOSTRetryUsesOwnConnectionNotPool(t *testing.T) {
	srv := newResettableAgentServer(t, faultResetAllReused)
	a := newSetupPostTestClient(t, srv.url(), "tok-own")
	warmKeepAlivePoolTwo(t, srv, a)

	if err := a.PushScopeGate(context.Background(), []string{"pkg::TestA"}, "selected"); err != nil {
		t.Fatalf("PushScopeGate failed with 2 poisoned pooled conns (retry must use ownConnection): %v", err)
	}
	got := srv.getAttempts()
	if len(got) != 2 {
		t.Fatalf("got %d attempts, want 2: %+v", len(got), got)
	}
	if !got[0].reusedConn || got[1].reusedConn {
		t.Fatalf("want attempt 1 reused and attempt 2 fresh via ownConnection, got %+v", got)
	}
}

// handClockRun uses ownConnection directly, so a poisoned/reset kept-alive
// connection in the shared pool never breaks it (and it cannot trigger #82547),
// while a reset on its own fresh connection still fails closed (no retry).
func TestHandClockRunIgnoresPoisonedPoolAndFailsClosedOnFreshReset(t *testing.T) {
	t.Run("uses_fresh_conn_even_when_pool_resets", func(t *testing.T) {
		useStartupHook(t, &clockRunStarter{run: "run-fresh"})
		srv := newResettableAgentServer(t, faultResetReusedOnce)
		core, logs := observer.New(zap.WarnLevel)
		a := newSetupPostTestClient(t, srv.url(), "tok-clock")
		a.logger = zap.New(core)
		warmKeepAlivePool(t, a)

		a.handClockRun(context.Background())

		if logs.Len() != 0 {
			t.Fatalf("handClockRun warned unexpectedly: %v", logs.All())
		}
		got := srv.getAttempts()
		if len(got) != 1 || got[0].reusedConn {
			t.Fatalf("got %+v, want 1 fresh attempt on /hooks/clock-run", got)
		}
		if got[0].auth != "Bearer tok-clock" {
			t.Fatalf("auth = %q, want Bearer tok-clock", got[0].auth)
		}
	})

	t.Run("fails_closed_on_fresh_reset_without_retry", func(t *testing.T) {
		useStartupHook(t, &clockRunStarter{run: "run-reset"})
		srv := newResettableAgentServer(t, faultResetFreshOnce)
		core, logs := observer.New(zap.WarnLevel)
		a := newSetupPostTestClient(t, srv.url(), "tok-clock")
		a.logger = zap.New(core)

		a.handClockRun(context.Background())

		if logs.Len() == 0 {
			t.Fatal("handClockRun did not report fresh-connection reset")
		}
		got := srv.getAttempts()
		if len(got) != 1 {
			t.Fatalf("got %d attempts on fresh reset, want 1 (must not retry fresh conn)", len(got))
		}
	})
}

// Anything other than a reset/EOF/idle-close on a reused connection before any
// response byte must fail closed with no retry (or at most 1 retry if the fresh
// retry also resets).
func TestIdempotentSetupPOSTFailsClosed(t *testing.T) {
	t.Run("fresh_conn_reset_no_retry", func(t *testing.T) {
		for _, tc := range idempotentSetupPostCases() {
			t.Run(tc.name, func(t *testing.T) {
				srv := newResettableAgentServer(t, faultResetFreshOnce)
				a := newSetupPostTestClient(t, srv.url(), "tok")
				// Deliberately do NOT warm the pool: attempt 1 dials fresh.
				if err := tc.call(context.Background(), a); err == nil {
					t.Fatalf("%s unexpectedly succeeded on a fresh-connection reset", tc.name)
				}
				if got := len(srv.getAttempts()); got != 1 {
					t.Fatalf("%s made %d attempts on a fresh-connection reset, want 1", tc.name, got)
				}
			})
		}
	})

	t.Run("reset_after_first_response_byte_partial_header_no_retry", func(t *testing.T) {
		for _, tc := range idempotentSetupPostCases() {
			t.Run(tc.name, func(t *testing.T) {
				srv := newResettableAgentServer(t, faultResetAfterFirstByte)
				a := newSetupPostTestClient(t, srv.url(), "tok")
				warmKeepAlivePool(t, a)
				var once sync.Once
				ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
					GotFirstResponseByte: func() { once.Do(func() { close(srv.firstByteSeen) }) },
				})
				if err := tc.call(ctx, a); err == nil {
					t.Fatalf("%s unexpectedly succeeded after partial-header reset past first response byte", tc.name)
				}
				if got := len(srv.getAttempts()); got != 1 {
					t.Fatalf("%s made %d attempts after partial-header reset past first response byte, want 1", tc.name, got)
				}
			})
		}
	})

	t.Run("reset_after_first_response_byte_mid_body_no_retry", func(t *testing.T) {
		for _, tc := range idempotentSetupPostCases() {
			t.Run(tc.name, func(t *testing.T) {
				srv := newResettableAgentServer(t, faultResetMidBody)
				a := newSetupPostTestClient(t, srv.url(), "tok")
				warmKeepAlivePool(t, a)
				var once sync.Once
				ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
					GotFirstResponseByte: func() { once.Do(func() { close(srv.firstByteSeen) }) },
				})
				err := tc.call(ctx, a)
				if (tc.name == "scope skips" || tc.name == "mock outgoing") && err == nil {
					t.Fatalf("%s unexpectedly succeeded after mid-body reset", tc.name)
				}
				if got := len(srv.getAttempts()); got != 1 {
					t.Fatalf("%s made %d attempts after mid-body reset, want 1", tc.name, got)
				}
			})
		}
	})

	t.Run("http_500_no_retry", func(t *testing.T) {
		for _, tc := range idempotentSetupPostCases() {
			t.Run(tc.name, func(t *testing.T) {
				srv := newResettableAgentServer(t, faultHTTP500)
				a := newSetupPostTestClient(t, srv.url(), "tok")
				warmKeepAlivePool(t, a)
				if err := tc.call(context.Background(), a); err == nil {
					t.Fatalf("%s unexpectedly succeeded on HTTP 500", tc.name)
				}
				if got := len(srv.getAttempts()); got != 1 {
					t.Fatalf("%s made %d attempts on HTTP 500, want 1", tc.name, got)
				}
			})
		}
	})

	t.Run("fresh_retry_also_resets_stops_after_2_attempts", func(t *testing.T) {
		for _, tc := range idempotentSetupPostCases() {
			t.Run(tc.name, func(t *testing.T) {
				srv := newResettableAgentServer(t, faultResetAlways)
				a := newSetupPostTestClient(t, srv.url(), "tok")
				warmKeepAlivePool(t, a)
				if err := tc.call(context.Background(), a); err == nil {
					t.Fatalf("%s unexpectedly succeeded when every connection resets", tc.name)
				}
				got := srv.getAttempts()
				if len(got) != 2 {
					t.Fatalf("%s made %d attempts when both reused and fresh reset, want 2", tc.name, len(got))
				}
				if !got[0].reusedConn || got[1].reusedConn {
					t.Fatalf("want attempt 1 reused and attempt 2 fresh, got %+v", got)
				}
			})
		}
	})

	// End-to-end proof of the error classifier on a reused connection before
	// any response byte arrives with a live caller context: a response-header
	// timeout is NOT a peer reset and must fail closed with 1 attempt.
	t.Run("reused_conn_response_header_timeout_no_retry", func(t *testing.T) {
		srv := newResettableAgentServer(t, faultHoldReusedSilent)
		tr := &http.Transport{ResponseHeaderTimeout: 60 * time.Millisecond}
		a := &AgentClient{
			logger: zap.NewNop(),
			client: http.Client{Transport: &instanceTransport{base: tr}},
			conf:   &config.Config{Agent: config.Agent{AgentURI: srv.url()}},
		}
		t.Cleanup(func() { a.client.CloseIdleConnections() })
		warmKeepAlivePool(t, a)

		if err := a.PushScopeGate(context.Background(), []string{"pkg::TestA"}, "selected"); err == nil {
			t.Fatal("PushScopeGate unexpectedly succeeded on silent reused conn timeout")
		}
		got := srv.getAttempts()
		if len(got) != 1 || !got[0].reusedConn {
			t.Fatalf("got %+v, want 1 reused attempt (must not retry timeout)", got)
		}
	})

	// End-to-end proof that an in-flight context cancellation after GotConn
	// returned a reused connection fails closed with 1 attempt and no retry.
	t.Run("in_flight_ctx_cancel_on_reused_conn_no_retry", func(t *testing.T) {
		srv := newResettableAgentServer(t, faultHoldReusedSilent)
		a := newSetupPostTestClient(t, srv.url(), "tok")
		warmKeepAlivePool(t, a)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- a.PushScopeGate(ctx, []string{"pkg::TestA"}, "selected")
		}()
		<-srv.silentArrived
		cancel()
		if err := <-done; err == nil {
			t.Fatal("PushScopeGate succeeded after in-flight context cancel")
		}
		got := srv.getAttempts()
		if len(got) != 1 || !got[0].reusedConn {
			t.Fatalf("got %+v, want 1 reused attempt (must not retry after ctx cancel)", got)
		}
	})

	t.Run("cancelled_ctx_no_retry", func(t *testing.T) {
		srv := newResettableAgentServer(t, faultResetReusedOnce)
		a := newSetupPostTestClient(t, srv.url(), "tok")
		warmKeepAlivePool(t, a)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := a.PushScopeSkips(ctx, map[string]string{}, nil, nil, false); err == nil {
			t.Fatal("PushScopeSkips succeeded on cancelled ctx")
		}
		if got := len(srv.getAttempts()); got != 0 {
			t.Fatalf("got %d server attempts on pre-cancelled ctx, want 0", got)
		}
	})
}

// Non-idempotent POSTs must never retry on a reset kept-alive connection.
func TestNonIdempotentPOSTNeverRetriesOnReusedConnReset(t *testing.T) {
	cases := []struct {
		name string
		call func(ctx context.Context, a *AgentClient) error
	}{
		{
			name: "BeginTestErrorCapture",
			call: func(ctx context.Context, a *AgentClient) error {
				return a.BeginTestErrorCapture(ctx)
			},
		},
		{
			name: "CloseActiveTestWindow",
			call: func(ctx context.Context, a *AgentClient) error {
				return a.CloseActiveTestWindow(ctx, "TestA")
			},
		},
		{
			name: "Call_POST",
			call: func(ctx context.Context, a *AgentClient) error {
				_, _, err := a.Call(ctx, http.MethodPost, "/non-idempotent", []byte(`{"x":1}`))
				return err
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newResettableAgentServer(t, faultResetReusedOnce)
			a := newSetupPostTestClient(t, srv.url(), "tok")
			warmKeepAlivePool(t, a)
			if err := tc.call(context.Background(), a); err == nil {
				t.Fatalf("non-idempotent %s unexpectedly succeeded on a reset kept-alive connection", tc.name)
			}
			got := srv.getAttempts()
			if len(got) != 1 {
				t.Fatalf("non-idempotent %s made %d attempts on reset kept-alive connection, want 1 (must never retry)", tc.name, len(got))
			}
		})
	}
}

// When the retry on a fresh connection also fails (for example the agent died
// between the reused-connection reset and the retry dial), the returned error
// must preserve BOTH the retry failure and the first-attempt cause in its
// unwrap chain so the initial reset is never hidden behind connection refused.
func TestSecondFailureNamesTheFirst(t *testing.T) {
	srv := newResettableAgentServer(t, faultResetReusedOnce)
	a := newSetupPostTestClient(t, srv.url(), "tok")
	warmKeepAlivePool(t, a)
	_ = srv.ln.Close() // the agent takes no new connection

	err := a.PushScopeSkips(context.Background(), map[string]string{"pkg::TestSkip": "quarantined"}, nil, nil, false)
	if err == nil {
		t.Fatal("expected error when retry connection is refused")
	}
	if !neterr.IsPeerReset(err) {
		t.Errorf("first cause lost from second-failure error unwrap chain: %v", err)
	}
	if !neterr.IsConnRefused(err) {
		t.Errorf("retry cause lost from second-failure error unwrap chain: %v", err)
	}
}

// A successful retry logs at Info level so reused-connection resets remain
// visible at default log verbosity.
func TestIdempotentSetupPOSTRetryLogsAtInfoOnSuccess(t *testing.T) {
	srv := newResettableAgentServer(t, faultResetReusedOnce)
	core, logs := observer.New(zap.InfoLevel)
	a := newSetupPostTestClient(t, srv.url(), "tok")
	a.logger = zap.New(core)
	warmKeepAlivePool(t, a)

	if err := a.PushScopeGate(context.Background(), []string{"pkg::TestA"}, "selected"); err != nil {
		t.Fatalf("PushScopeGate failed despite retry: %v", err)
	}
	if logs.Len() == 0 {
		t.Fatal("expected an Info log entry when a setup POST retry succeeded")
	}
}

type fakeTimeoutErr struct{}

func (fakeTimeoutErr) Error() string   { return "i/o timeout" }
func (fakeTimeoutErr) Timeout() bool   { return true }
func (fakeTimeoutErr) Temporary() bool { return true }

func TestIsReusedConnResetBeforeResponse(t *testing.T) {
	bg := context.Background()
	cancelled, cancel := context.WithCancel(bg)
	cancel()

	// Wrap errServerClosedIdle through ShownAgentURIError with a password
	// containing '/' so agentRequestFailed hides the inner message behind
	// "the request failed" while preserving it via Unwrap().
	maskedIdleErr := pkg.ShownAgentURIError(&url.Error{
		Op:  "Post",
		URL: "http://user:p/w@127.0.0.1:36789/agent/replay/gate",
		Err: errors.New(errMsgServerClosedIdle),
	})
	if strings.Contains(maskedIdleErr.Error(), errMsgServerClosedIdle) {
		t.Fatalf("expected ShownAgentURIError to hide inner idle-close text, got %q", maskedIdleErr.Error())
	}

	cases := []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{"nil", bg, nil, false},
		{"eof", bg, io.EOF, true},
		{"unexpected_eof", bg, io.ErrUnexpectedEOF, true},
		{"net_err_closed", bg, &net.OpError{Op: "write", Net: "tcp", Err: net.ErrClosed}, true},
		{"econnreset", bg, &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}, true},
		{"epipe", bg, &net.OpError{Op: "write", Net: "tcp", Err: syscall.EPIPE}, true},
		{"server_closed_idle", bg, errors.New(errMsgServerClosedIdle), true},
		{"masked_server_closed_idle", bg, maskedIdleErr, true},
		{"substring_not_exact_idle", bg, errors.New("app said: http: server closed idle connection later"), false},
		{"econnrefused", bg, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, false},
		{"context_canceled", bg, context.Canceled, false},
		{"context_deadline", bg, context.DeadlineExceeded, false},
		{"cancelled_ctx_with_reset", cancelled, syscall.ECONNRESET, false},
		{"timeout_err", bg, fakeTimeoutErr{}, false},
		{"other_err", bg, errors.New("tls: bad certificate"), false},
	}
	if runtime.GOOS == "windows" {
		cases = append(cases,
			struct {
				name string
				ctx  context.Context
				err  error
				want bool
			}{"win_wsaeconnreset", bg, &net.OpError{Op: "read", Net: "tcp", Err: syscall.Errno(10054)}, true},
			struct {
				name string
				ctx  context.Context
				err  error
				want bool
			}{"win_wsaeconnaborted", bg, &net.OpError{Op: "read", Net: "tcp", Err: syscall.Errno(10053)}, true},
			struct {
				name string
				ctx  context.Context
				err  error
				want bool
			}{"win_netname_deleted", bg, &net.OpError{Op: "read", Net: "tcp", Err: syscall.Errno(64)}, true},
			struct {
				name string
				ctx  context.Context
				err  error
				want bool
			}{"win_connection_aborted", bg, &net.OpError{Op: "read", Net: "tcp", Err: syscall.Errno(1236)}, true},
			struct {
				name string
				ctx  context.Context
				err  error
				want bool
			}{"win_wsaeshutdown", bg, &net.OpError{Op: "write", Net: "tcp", Err: syscall.Errno(10058)}, true},
			struct {
				name string
				ctx  context.Context
				err  error
				want bool
			}{"win_wsaeconnrefused", bg, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.Errno(10061)}, false},
		)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isReusedConnResetBeforeResponse(tc.ctx, tc.err); got != tc.want {
				t.Fatalf("isReusedConnResetBeforeResponse(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
