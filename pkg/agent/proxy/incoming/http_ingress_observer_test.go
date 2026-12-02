package proxy

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	hooksUtils "go.keploy.io/server/v3/pkg/agent/hooks/conn"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type http1IngressCounts struct{ seen, dropped, hook atomic.Int64 }

func observeHTTP1Ingress(t *testing.T) *http1IngressCounts {
	t.Helper()
	c := &http1IngressCounts{}
	prev := hooksUtils.IngressStatsObserver
	hooksUtils.IngressStatsObserver = func(s, d bool) {
		if s {
			c.seen.Add(1)
		}
		if d {
			c.dropped.Add(1)
		}
	}
	t.Cleanup(func() { hooksUtils.IngressStatsObserver = prev })
	return c
}

func observeHTTP1IngressWithHook(t *testing.T) *http1IngressCounts {
	t.Helper()
	c := observeHTTP1Ingress(t)
	stubCaptureHook(t, func(ctx context.Context, logger *zap.Logger, tcCh chan *models.TestCase,
		req *http.Request, resp *http.Response, reqTS, respTS time.Time,
		opts models.IncomingOptions, sync bool, mapping bool, appPort uint16) {
		c.hook.Add(1)
		c.seen.Add(1)
	})
	return c
}

func runHTTP1IngressExchange(t *testing.T, synchronous bool, opts *models.IncomingOptions, ended, paused bool, host, path string, reqBytes, respBytes int) {
	t.Helper()
	stubIngressPaused(t, func() bool { return paused })
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Length", strconv.Itoa(respBytes))
		_, _ = w.Write(bytes.Repeat([]byte("y"), respBytes))
	}))
	t.Cleanup(upstream.Close)
	mgr := syncMock.New(zap.NewNop())
	if ended {
		mgr.EndRecording()
	}
	pm := &IngressProxyManager{
		logger:      zap.NewNop(),
		tcChan:      make(chan *models.TestCase, 4),
		synchronous: synchronous,
		samplingSem: make(chan struct{}, 1),
	}
	if opts != nil {
		pm.incomingOpts.Store(opts)
	}
	ctx, cancel := context.WithTimeout(syncMock.NewContext(context.Background(), mgr), 30*time.Second)
	defer cancel()
	client, done := ingressPipe(t, ctx, pm, strings.TrimPrefix(upstream.URL, "http://"))
	head := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", path, host, reqBytes)
	go func() {
		_, _ = client.Write([]byte(head))
		_, _ = client.Write(bytes.Repeat([]byte("x"), reqBytes))
	}()
	resp, err := http.ReadResponse(bufio.NewReader(client), nil)
	if err != nil {
		t.Fatal(err)
	}
	n, _ := io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if n != int64(respBytes) {
		t.Fatalf("client got %d bytes, want %d", n, respBytes)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("handler did not end")
	}
	pm.captures.Wait()
}

func TestHTTP1IngressObserver_PauseAtRequest(t *testing.T) {
	tests := []struct {
		name        string
		synchronous bool
		path        string
		filters     []models.Filter
		ended       bool
		wantSeen    int64
		wantDropped int64
	}{
		{
			name:        "sync_paused_non_filtered_counted",
			synchronous: true,
			path:        "/orders",
			wantSeen:    1,
			wantDropped: 1,
		},
		{
			name:        "zerocopy_paused_non_filtered_counted",
			synchronous: false,
			path:        "/orders",
			wantSeen:    1,
			wantDropped: 1,
		},
		{
			name:        "sync_paused_filtered_excluded",
			synchronous: true,
			path:        "/healthz",
			filters:     []models.Filter{{Path: "^/healthz$", FilterPolicy: "exclude"}},
			wantSeen:    0,
			wantDropped: 0,
		},
		{
			name:        "zerocopy_paused_filtered_excluded",
			synchronous: false,
			path:        "/healthz",
			filters:     []models.Filter{{Path: "^/healthz$", FilterPolicy: "exclude"}},
			wantSeen:    0,
			wantDropped: 0,
		},
		{
			name:        "sync_paused_after_recording_ended_excluded",
			synchronous: true,
			path:        "/orders",
			ended:       true,
			wantSeen:    0,
			wantDropped: 0,
		},
		{
			name:        "zerocopy_paused_after_recording_ended_excluded",
			synchronous: false,
			path:        "/orders",
			ended:       true,
			wantSeen:    0,
			wantDropped: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := observeHTTP1IngressWithHook(t)
			stubIngressPaused(t, func() bool { return true })
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte("ok"))
			}))
			t.Cleanup(upstream.Close)

			app := strings.TrimPrefix(upstream.URL, "http://")
			mgr := syncMock.New(zap.NewNop())
			if tc.ended {
				mgr.EndRecording()
			}
			pm := &IngressProxyManager{
				logger:      zap.NewNop(),
				tcChan:      make(chan *models.TestCase, 4),
				synchronous: tc.synchronous,
				samplingSem: make(chan struct{}, 1),
			}
			if len(tc.filters) > 0 {
				pm.incomingOpts.Store(&models.IncomingOptions{Filters: tc.filters})
			}
			ctx, cancel := context.WithTimeout(syncMock.NewContext(context.Background(), mgr), 10*time.Second)
			defer cancel()
			client, done := ingressPipeOn(t, ctx, pm, app, make(chan struct{}, 1), nil)
			pausedExchange(t, client, bufio.NewReader(client), tc.path, true)
			<-done
			pm.captures.Wait()

			if c.hook.Load() != 0 {
				t.Fatalf("CaptureHook called %d times under pause, want 0", c.hook.Load())
			}
			if gotS, gotD := c.seen.Load(), c.dropped.Load(); gotS != tc.wantSeen || gotD != tc.wantDropped {
				t.Fatalf("seen=%d dropped=%d, want %d/%d", gotS, gotD, tc.wantSeen, tc.wantDropped)
			}
		})
	}
}

func TestHTTP1IngressObserver_PauseHostHeaderFilter(t *testing.T) {
	opts := &models.IncomingOptions{
		Filters: []models.Filter{{Headers: map[string]string{"Host": "^internal\\.app$"}, FilterPolicy: models.Exclude}},
	}
	for _, tc := range []struct {
		name string
		sync bool
	}{
		{"sync", true},
		{"zerocopy", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := observeHTTP1IngressWithHook(t)
			runHTTP1IngressExchange(t, tc.sync, opts, false, true, "internal.app", "/orders", 16, 64)
			if gotS, gotD, gotH := c.seen.Load(), c.dropped.Load(), c.hook.Load(); gotS != 0 || gotD != 0 || gotH != 0 {
				t.Fatalf("host-filtered paused exchange counted seen=%d dropped=%d hook=%d, want 0/0/0", gotS, gotD, gotH)
			}
		})
	}
}

func TestHTTP1IngressObserver_OverBudgetAndMidExchangePause(t *testing.T) {
	tests := []struct {
		name           string
		synchronous    bool
		reqBytes       int
		respBytes      int
		pauseMidAnswer bool
		checkLimit     bool
		wantLimit      hooksUtils.SizeLimit
		wantSeen       int64
		wantDropped    int64
	}{
		{
			name:        "sync_body_over_budget",
			synchronous: true,
			reqBytes:    16,
			respBytes:   maxHTTPBodyCaptureBytes + 1024,
			checkLimit:  true,
			wantLimit:   hooksUtils.BodyLimit,
			wantSeen:    1,
			wantDropped: 1,
		},
		{
			name:        "zerocopy_body_over_budget",
			synchronous: false,
			reqBytes:    16,
			respBytes:   maxHTTPBodyCaptureBytes + 1024,
			checkLimit:  true,
			wantLimit:   hooksUtils.BodyLimit,
			wantSeen:    1,
			wantDropped: 1,
		},
		{
			name:        "sync_combined_over_budget",
			synchronous: true,
			reqBytes:    maxHTTPBodyCaptureBytes,
			respBytes:   maxHTTPBodyCaptureBytes,
			checkLimit:  true,
			wantLimit:   hooksUtils.TestCaseLimit,
			wantSeen:    1,
			wantDropped: 1,
		},
		{
			name:        "zerocopy_combined_over_budget",
			synchronous: false,
			reqBytes:    maxHTTPBodyCaptureBytes,
			respBytes:   maxHTTPBodyCaptureBytes,
			checkLimit:  true,
			wantLimit:   hooksUtils.TestCaseLimit,
			wantSeen:    1,
			wantDropped: 1,
		},
		{
			name:           "sync_pause_mid_answer_cut",
			synchronous:    true,
			reqBytes:       16,
			respBytes:      128 << 10,
			pauseMidAnswer: true,
			wantSeen:       1,
			wantDropped:    1,
		},
		{
			name:           "zerocopy_pause_mid_answer_cut",
			synchronous:    false,
			reqBytes:       16,
			respBytes:      128 << 10,
			pauseMidAnswer: true,
			wantSeen:       1,
			wantDropped:    1,
		},
		{
			name:        "sync_normal_exchange_not_double_counted",
			synchronous: true,
			reqBytes:    16,
			respBytes:   64,
			wantSeen:    0,
			wantDropped: 0,
		},
		{
			name:        "zerocopy_normal_exchange_not_double_counted",
			synchronous: false,
			reqBytes:    16,
			respBytes:   64,
			wantSeen:    0,
			wantDropped: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := observeHTTP1Ingress(t)
			run := runOverSizeExchange(t, tc.synchronous, tc.reqBytes, tc.respBytes, tc.pauseMidAnswer)
			if tc.checkLimit {
				assertOverSize(t, run, tc.wantLimit)
			} else {
				wantCaptured := int64(0)
				if tc.wantDropped == 0 {
					wantCaptured = 1
				}
				if run.captured != wantCaptured {
					t.Fatalf("captured=%d, want %d", run.captured, wantCaptured)
				}
			}
			if gotS, gotD := c.seen.Load(), c.dropped.Load(); gotS != tc.wantSeen || gotD != tc.wantDropped {
				t.Fatalf("seen=%d dropped=%d, want %d/%d", gotS, gotD, tc.wantSeen, tc.wantDropped)
			}
		})
	}
}

func TestHTTP1IngressObserver_OverBudgetFilteredAndEnded(t *testing.T) {
	excl := &models.IncomingOptions{
		Filters: []models.Filter{{BypassRule: models.BypassRule{Path: "/big"}, FilterPolicy: models.Exclude}},
	}
	for _, loop := range []struct {
		name string
		sync bool
	}{
		{"sync", true},
		{"zerocopy", false},
	} {
		for _, tc := range []struct {
			name      string
			opts      *models.IncomingOptions
			ended     bool
			reqBytes  int
			respBytes int
		}{
			{"body_filtered", excl, false, 16, maxHTTPBodyCaptureBytes + 1024},
			{"body_ended", nil, true, 16, maxHTTPBodyCaptureBytes + 1024},
			{"combined_filtered", excl, false, maxHTTPBodyCaptureBytes, maxHTTPBodyCaptureBytes},
			{"combined_ended", nil, true, maxHTTPBodyCaptureBytes, maxHTTPBodyCaptureBytes},
		} {
			t.Run(loop.name+"_"+tc.name, func(t *testing.T) {
				c := observeHTTP1IngressWithHook(t)
				runHTTP1IngressExchange(t, loop.sync, tc.opts, tc.ended, false, "app.local", "/big", tc.reqBytes, tc.respBytes)
				if gotS, gotD, gotH := c.seen.Load(), c.dropped.Load(), c.hook.Load(); gotS != 0 || gotD != 0 || gotH != 0 {
					t.Fatalf("over-budget %s_%s counted seen=%d dropped=%d hook=%d, want 0/0/0", loop.name, tc.name, gotS, gotD, gotH)
				}
			})
		}
	}
}

func TestHTTP1IngressObserver_KeepAlivePauseAndCapture(t *testing.T) {
	for _, order := range []string{"paused_first", "captured_first"} {
		t.Run(order, func(t *testing.T) {
			c := observeHTTP1IngressWithHook(t)
			var paused atomic.Bool
			stubIngressPaused(t, paused.Load)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte("ok"))
			}))
			t.Cleanup(upstream.Close)
			mgr := syncMock.New(zap.NewNop())
			pm := &IngressProxyManager{
				logger:      zap.NewNop(),
				tcChan:      make(chan *models.TestCase, 4),
				samplingSem: make(chan struct{}, 1),
			}
			ctx, cancel := context.WithTimeout(syncMock.NewContext(context.Background(), mgr), 10*time.Second)
			defer cancel()
			client, done := ingressPipe(t, ctx, pm, strings.TrimPrefix(upstream.URL, "http://"))
			br := bufio.NewReader(client)
			paused.Store(order == "paused_first")
			pausedExchange(t, client, br, "/first", false)
			paused.Store(order != "paused_first")
			pausedExchange(t, client, br, "/second", false)
			paused.Store(false)
			pausedExchange(t, client, br, "/third", true)
			<-done
			pm.captures.Wait()
			if gotS, gotD, gotH := c.seen.Load(), c.dropped.Load(), c.hook.Load(); gotS != 3 || gotD != 1 || gotH != 2 {
				t.Fatalf("%s: seen=%d dropped=%d hook=%d, want 3/1/2", order, gotS, gotD, gotH)
			}
		})
	}
}

func TestHTTP1IngressObserver_ZeroCopyPausedUpgradeNotCounted(t *testing.T) {
	c := observeHTTP1IngressWithHook(t)
	stubIngressPaused(t, func() bool { return true })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		br := bufio.NewReader(conn)
		_, _ = http.ReadRequest(br)
		_, _ = conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"))
	}()
	mgr := syncMock.New(zap.NewNop())
	pm := &IngressProxyManager{
		logger:      zap.NewNop(),
		tcChan:      make(chan *models.TestCase, 4),
		samplingSem: make(chan struct{}, 1),
	}
	ctx, cancel := context.WithTimeout(syncMock.NewContext(context.Background(), mgr), 10*time.Second)
	defer cancel()
	client, done := ingressPipe(t, ctx, pm, ln.Addr().String())
	_, err = client.Write([]byte("GET /ws HTTP/1.1\r\nHost: app.local\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(client), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	_ = client.Close()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("handler did not end")
	}
	pm.captures.Wait()
	if gotS, gotD, gotH := c.seen.Load(), c.dropped.Load(), c.hook.Load(); gotS != 0 || gotD != 0 || gotH != 0 {
		t.Fatalf("paused HTTP Upgrade counted seen=%d dropped=%d hook=%d, want 0/0/0", gotS, gotD, gotH)
	}
}
