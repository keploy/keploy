//go:build linux || darwin

package routes

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	incoming "go.keploy.io/server/v3/pkg/agent/proxy/incoming"
	syncmgr "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	agentClient "go.keploy.io/server/v3/pkg/platform/http"
	agentSvc "go.keploy.io/server/v3/pkg/service/agent"
	"go.uber.org/zap"
)

type routeHandoffHooks struct {
	coreAgent.Hooks
}

func (routeHandoffHooks) Load(context.Context, coreAgent.HookCfg, config.Agent) error { return nil }
func (routeHandoffHooks) WatchBindEvents(ctx context.Context) (<-chan models.IngressEvent, error) {
	ch := make(chan models.IngressEvent)
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	return ch, nil
}

type routeHandoffProxy struct {
	coreAgent.Proxy
	gracefulCalls atomic.Int32
}

func (p *routeHandoffProxy) StartProxy(context.Context, coreAgent.ProxyOptions) error { return nil }
func (p *routeHandoffProxy) SetAuxiliaryHook(coreAgent.AuxiliaryProxyHook)            {}
func (p *routeHandoffProxy) SetGracefulShutdown(context.Context) error {
	p.gracefulCalls.Add(1)
	return nil
}

type realHandoffStack struct {
	srv           *httptest.Server
	agent         *agentSvc.Agent
	pm            *incoming.IngressProxyManager
	proxy         *routeHandoffProxy
	appAddr       string
	setupCtx      context.Context
	incomingExits chan struct{}
	cleanup       func()
}

func startRealHandoffStack(t *testing.T, maxCount int, maxBytes int64, ttl time.Duration) *realHandoffStack {
	t.Helper()
	syncmgr.Get().StartRecordSession()
	t.Cleanup(syncmgr.Get().StartRecordSession)
	appLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	appSrv := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = fmt.Fprintf(w, "ok:%s", r.URL.Path)
		}),
	}
	go func() { _ = appSrv.Serve(appLn) }()

	cfg := config.New()
	cfg.Agent.MockMode = true
	cfg.Agent.RecordRequests = true
	cfg.Agent.MemoryLimit = 0

	pm := incoming.New(zap.NewNop(), routeHandoffHooks{}, cfg)
	proxy := &routeHandoffProxy{}
	svc := agentSvc.New(zap.NewNop(), routeHandoffHooks{}, proxy, nil, pm, cfg)
	svc.SetHandoffBufferLimits(maxCount, maxBytes, ttl)

	setupCtx, setupCancel := context.WithCancel(context.Background())
	startCh := make(chan int, 1)
	setupDone := make(chan struct{})
	go func() {
		defer close(setupDone)
		_ = svc.Setup(setupCtx, startCh)
	}()
	select {
	case <-startCh:
	case <-time.After(10 * time.Second):
		setupCancel()
		t.Fatalf("timed out waiting for real Agent.Setup")
	}

	incomingExits := make(chan struct{}, 8)
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/agent/incoming" {
				defer func() { incomingExits <- struct{}{} }()
			}
			next.ServeHTTP(w, req)
		})
	})
	(DefaultRoutes{}).New(r, svc, zap.NewNop())
	srv := httptest.NewServer(r)

	cleanup := func() {
		srv.Close()
		setupCancel()
		<-setupDone
		_ = appSrv.Close()
		_ = appLn.Close()
	}
	t.Cleanup(cleanup)

	return &realHandoffStack{
		srv:           srv,
		agent:         svc,
		pm:            pm,
		proxy:         proxy,
		appAddr:       appLn.Addr().String(),
		setupCtx:      setupCtx,
		incomingExits: incomingExits,
		cleanup:       cleanup,
	}
}

func driveRouteExchange(t *testing.T, ctx context.Context, pm *incoming.IngressProxyManager, appAddr, path string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	accepted := make(chan net.Conn, 1)
	go func() {
		c, aerr := ln.Accept()
		if aerr == nil {
			accepted <- c
		}
	}()

	client, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	_ = client.SetDeadline(time.Now().Add(10 * time.Second))

	proxied := <-accepted
	done := make(chan struct{})
	go func() {
		defer close(done)
		pm.ServeLive(ctx, proxied, appAddr, 8080)
		_ = proxied.Close()
	}()

	if _, err := fmt.Fprintf(client, "GET %s HTTP/1.1\r\nHost: app\r\nConnection: close\r\n\r\n", path); err != nil {
		t.Fatalf("write request %s: %v", path, err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(client), nil)
	if err != nil {
		t.Fatalf("read response %s: %v", path, err)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("read body %s: %v", path, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200", path, resp.StatusCode)
	}
	<-done
}

func openIncomingHTTPStream(t *testing.T, baseURL, tok string) (*http.Response, context.CancelFunc) {
	t.Helper()
	b, err := json.Marshal(models.IncomingReq{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/agent/incoming", bytes.NewReader(b))
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if tok != "" {
		req.Header.Set(models.DrainsAfterStopHeader, "true")
		req.Header.Set(models.StreamEndTokenHeader, tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		cancel()
		_ = resp.Body.Close()
		t.Fatalf("POST /agent/incoming status = %d, want 200", resp.StatusCode)
	}
	return resp, cancel
}

func readIncomingPartsUntilEnd(t *testing.T, resp *http.Response, onTC func(count int)) (urls []string, summary models.StreamEndSummary, sawSummary bool) {
	t.Helper()
	_, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		t.Fatalf("ParseMediaType: %v", err)
	}
	mr := multipart.NewReader(resp.Body, params["boundary"])
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("NextPart: %v", err)
		}
		switch part.FormName() {
		case "metadata":
			var tc models.TestCase
			if err := json.NewDecoder(part).Decode(&tc); err != nil {
				t.Fatalf("decode metadata: %v", err)
			}
			urls = append(urls, tc.HTTPReq.URL)
			if onTC != nil {
				onTC(len(urls))
			}
		case models.StreamEndPart:
			if err := json.NewDecoder(part).Decode(&summary); err != nil {
				t.Fatalf("decode StreamEndSummary: %v", err)
			}
			sawSummary = true
		}
		_ = part.Close()
	}
	return urls, summary, sawSummary
}

func TestRoutesHandoffBuffer_EndToEnd_RealAgentAndIngress(t *testing.T) {
	t.Run("preserves_during_handoff_cases_and_skips_proxy_terminal_shutdown", func(t *testing.T) {
		stack := startRealHandoffStack(t, 64, 16*1024*1024, 30*time.Second)

		cfgA := config.New()
		cfgA.Agent.AgentURI = stack.srv.URL + "/agent"
		cliA := agentClient.New(zap.NewNop(), nil, cfgA)

		resp1, cancel1 := openIncomingHTTPStream(t, stack.srv.URL, "")
		defer cancel1()
		defer func() { _ = resp1.Body.Close() }()
		// Drive 2 pre-handoff requests and read both metadata parts from stream 1
		// (HandleIncoming.send emits metadata + delimiter per test case).
		_, params1, err := mime.ParseMediaType(resp1.Header.Get("Content-Type"))
		if err != nil {
			t.Fatal(err)
		}
		mr1 := multipart.NewReader(resp1.Body, params1["boundary"])
		for i := 0; i < 2; i++ {
			driveRouteExchange(t, stack.setupCtx, stack.pm, stack.appAddr, fmt.Sprintf("/e2e-pre/%d", i))
			for {
				part, err := mr1.NextPart()
				if err != nil {
					t.Fatalf("stream1 NextPart(%d): %v", i, err)
				}
				name := part.FormName()
				_ = part.Close()
				if name == "metadata" {
					break
				}
			}
		}

		// Outgoing owner sends handoff graceful-shutdown and closes stream 1.
		if err := cliA.NotifyGracefulShutdown(models.WithRecordHandoff(context.Background())); err != nil {
			t.Fatalf("NotifyGracefulShutdown(handoff): %v", err)
		}
		if stack.proxy.gracefulCalls.Load() != 0 {
			t.Fatalf("handoff must not call Proxy.SetGracefulShutdown, got %d", stack.proxy.gracefulCalls.Load())
		}
		cancel1()
		_ = resp1.Body.Close()
		select {
		case <-stack.incomingExits:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for server-side stream 1 HandleIncoming to exit")
		}

		// Drive 8 during-handoff requests while NO /agent/incoming is connected.
		// Pace each request until the async ServeLive capture goroutine reaches
		// tcChan and the handoff drainer appends it to handoffBuf, guaranteeing
		// strict FIFO order even under -race/-cpu=1 contention.
		const during = 8
		for i := 0; i < during; i++ {
			driveRouteExchange(t, stack.setupCtx, stack.pm, stack.appAddr, fmt.Sprintf("/e2e-mid/%02d", i))
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if stack.agent.HandoffBufferedCount() >= i+1 {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			if got := stack.agent.HandoffBufferedCount(); got < i+1 {
				t.Fatalf("handoff buffer count = %d after mid request %d, want >= %d", got, i, i+1)
			}
		}

		// Replacement owner opens stream 2 with end-stream marker support.
		tok2 := rand.Text()
		resp2, cancel2 := openIncomingHTTPStream(t, stack.srv.URL, tok2)
		defer cancel2()
		defer func() { _ = resp2.Body.Close() }()

		// Drive 2 post-handoff requests on stream 2.
		for i := 0; i < 2; i++ {
			driveRouteExchange(t, stack.setupCtx, stack.pm, stack.appAddr, fmt.Sprintf("/e2e-post/%02d", i))
		}

		// Wait until stream 2 has received all 10 cases (8 mid + 2 post), then
		// close cleanly with the stream-end marker.
		allGot := make(chan struct{})
		readDone := make(chan struct{})
		var urls []string
		var summary models.StreamEndSummary
		var sawSummary bool
		go func() {
			defer close(readDone)
			urls, summary, sawSummary = readIncomingPartsUntilEnd(t, resp2, func(n int) {
				if n == during+2 {
					close(allGot)
				}
			})
		}()

		select {
		case <-allGot:
		case <-time.After(10 * time.Second):
			endRecordingStreams(tok2)
			<-readDone
			t.Fatalf("timed out waiting for all %d test cases on stream 2 (got %d: %v)", during+2, len(urls), urls)
		}
		endRecordingStreams(tok2)
		select {
		case <-readDone:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out reading stream 2 until end marker")
		}

		if !sawSummary {
			t.Fatalf("stream 2 ended without StreamEndSummary marker")
		}
		if len(urls) != during+2 {
			t.Fatalf("stream 2 received %d test cases (%v), want %d (8 mid + 2 post)", len(urls), urls, during+2)
		}
		for i := 0; i < during; i++ {
			want := fmt.Sprintf("/e2e-mid/%02d", i)
			if !strings.Contains(urls[i], want) {
				t.Fatalf("urls[%d] = %q, want %s (FIFO during-handoff order)", i, urls[i], want)
			}
		}
		if summary.NotHandedOn != 0 {
			t.Fatalf("summary.NotHandedOn = %d, want 0 within buffer bound", summary.NotHandedOn)
		}
	})

	t.Run("over_100_during_gap_never_stalls_and_reports_overflow_in_stream_summary", func(t *testing.T) {
		const maxCount = 15
		const totalGap = 135 // > 100 tcChan + 16 capture slots
		stack := startRealHandoffStack(t, maxCount, 16*1024*1024, 30*time.Second)

		cfgA := config.New()
		cfgA.Agent.AgentURI = stack.srv.URL + "/agent"
		cliA := agentClient.New(zap.NewNop(), nil, cfgA)

		resp1, cancel1 := openIncomingHTTPStream(t, stack.srv.URL, "")
		defer cancel1()
		defer func() { _ = resp1.Body.Close() }()
		if err := cliA.NotifyGracefulShutdown(models.WithRecordHandoff(context.Background())); err != nil {
			t.Fatalf("NotifyGracefulShutdown(handoff): %v", err)
		}
		cancel1()
		_ = resp1.Body.Close()
		select {
		case <-stack.incomingExits:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for server-side stream 1 HandleIncoming to exit")
		}

		beforeGlobal := syncmgr.Get().NotHandedOn()
		for i := 0; i < totalGap; i++ {
			driveRouteExchange(t, stack.setupCtx, stack.pm, stack.appAddr, fmt.Sprintf("/e2e-ovf/%03d", i))
		}
		wantDropped := uint64(totalGap - maxCount)
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if syncmgr.Get().NotHandedOn()-beforeGlobal >= wantDropped {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if got := syncmgr.Get().NotHandedOn() - beforeGlobal; got != wantDropped {
			t.Fatalf("syncMock.NotHandedOn delta = %d, want %d", got, wantDropped)
		}

		// Replacement owner attaches and receives the 15 kept cases AND the
		// exact 120 overflow count in StreamEndSummary.NotHandedOn.
		tok2 := rand.Text()
		resp2, cancel2 := openIncomingHTTPStream(t, stack.srv.URL, tok2)
		defer cancel2()
		defer func() { _ = resp2.Body.Close() }()

		allKept := make(chan struct{})
		readDone := make(chan struct{})
		var urls []string
		var summary models.StreamEndSummary
		var sawSummary bool
		go func() {
			defer close(readDone)
			urls, summary, sawSummary = readIncomingPartsUntilEnd(t, resp2, func(n int) {
				if n == maxCount {
					close(allKept)
				}
			})
		}()

		select {
		case <-allKept:
		case <-time.After(10 * time.Second):
			endRecordingStreams(tok2)
			<-readDone
			t.Fatalf("timed out waiting for %d kept test cases on stream 2 (got %d)", maxCount, len(urls))
		}
		endRecordingStreams(tok2)
		select {
		case <-readDone:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for stream 2 end marker")
		}

		if !sawSummary {
			t.Fatalf("stream 2 ended without StreamEndSummary")
		}
		if len(urls) != maxCount {
			t.Fatalf("stream 2 received %d test cases, want %d", len(urls), maxCount)
		}
		if summary.NotHandedOn != wantDropped {
			t.Fatalf("StreamEndSummary.NotHandedOn = %d, want %d", summary.NotHandedOn, wantDropped)
		}
	})

	t.Run("genuine_stop_discards_without_reporting_handoff_loss_and_notifies_proxy", func(t *testing.T) {
		stack := startRealHandoffStack(t, 64, 16*1024*1024, 30*time.Second)

		cfgA := config.New()
		cfgA.Agent.AgentURI = stack.srv.URL + "/agent"
		cliA := agentClient.New(zap.NewNop(), nil, cfgA)

		resp1, cancel1 := openIncomingHTTPStream(t, stack.srv.URL, "")
		defer cancel1()
		defer func() { _ = resp1.Body.Close() }()
		if err := cliA.NotifyGracefulShutdown(context.Background()); err != nil {
			t.Fatalf("NotifyGracefulShutdown(genuine): %v", err)
		}
		if stack.proxy.gracefulCalls.Load() != 1 {
			t.Fatalf("genuine shutdown Proxy.SetGracefulShutdown calls = %d, want 1", stack.proxy.gracefulCalls.Load())
		}
		cancel1()
		_ = resp1.Body.Close()
		select {
		case <-stack.incomingExits:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for server-side stream 1 HandleIncoming to exit")
		}

		// Even 130 post-stop exchanges must NEVER stall ingress, and must be
		// discarded cleanly (not buffered for a later recording).
		for i := 0; i < 130; i++ {
			driveRouteExchange(t, stack.setupCtx, stack.pm, stack.appAddr, fmt.Sprintf("/post-stop/%03d", i))
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && len(stack.pm.TCChan()) > 0 {
			time.Sleep(10 * time.Millisecond)
		}

		tok2 := rand.Text()
		resp2, cancel2 := openIncomingHTTPStream(t, stack.srv.URL, tok2)
		defer cancel2()
		defer func() { _ = resp2.Body.Close() }()

		readDone := make(chan struct{})
		var urls []string
		var summary models.StreamEndSummary
		var sawSummary bool
		go func() {
			defer close(readDone)
			urls, summary, sawSummary = readIncomingPartsUntilEnd(t, resp2, nil)
		}()

		endRecordingStreams(tok2)
		select {
		case <-readDone:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for stream 2 end marker")
		}
		if !sawSummary {
			t.Fatalf("stream 2 ended without StreamEndSummary")
		}
		if len(urls) != 0 {
			t.Fatalf("stream 2 received %d stale post-stop test cases, want 0", len(urls))
		}
		if summary.NotHandedOn != 0 {
			t.Fatalf("genuine stop reported summary.NotHandedOn = %d, want 0", summary.NotHandedOn)
		}
	})
}
