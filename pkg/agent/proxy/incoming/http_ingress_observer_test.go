package proxy

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	hooksUtils "go.keploy.io/server/v3/pkg/agent/hooks/conn"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type http1IngressCounts struct{ seen, dropped atomic.Int64 }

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
			c := observeHTTP1Ingress(t)
			stubIngressPaused(t, func() bool { return true })
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte("ok"))
			}))
			t.Cleanup(upstream.Close)

			var hookCalls atomic.Int64
			stubCaptureHook(t, func(ctx context.Context, logger *zap.Logger, tcCh chan *models.TestCase,
				req *http.Request, resp *http.Response, reqTS, respTS time.Time,
				opts models.IncomingOptions, sync bool, mapping bool, appPort uint16) {
				hookCalls.Add(1)
				c.seen.Add(1)
			})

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

			if hookCalls.Load() != 0 {
				t.Fatalf("CaptureHook called %d times under pause, want 0", hookCalls.Load())
			}
			if gotS, gotD := c.seen.Load(), c.dropped.Load(); gotS != tc.wantSeen || gotD != tc.wantDropped {
				t.Fatalf("seen=%d dropped=%d, want %d/%d", gotS, gotD, tc.wantSeen, tc.wantDropped)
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
		wantSeen       int64
		wantDropped    int64
	}{
		{
			name:        "sync_body_over_budget",
			synchronous: true,
			reqBytes:    16,
			respBytes:   maxHTTPBodyCaptureBytes + 1024,
			wantSeen:    1,
			wantDropped: 1,
		},
		{
			name:        "zerocopy_body_over_budget",
			synchronous: false,
			reqBytes:    16,
			respBytes:   maxHTTPBodyCaptureBytes + 1024,
			wantSeen:    1,
			wantDropped: 1,
		},
		{
			name:        "sync_combined_over_budget",
			synchronous: true,
			reqBytes:    (maxHTTPCombinedCaptureBytes / 2) + 64<<10,
			respBytes:   (maxHTTPCombinedCaptureBytes / 2) + 64<<10,
			wantSeen:    1,
			wantDropped: 1,
		},
		{
			name:        "zerocopy_combined_over_budget",
			synchronous: false,
			reqBytes:    (maxHTTPCombinedCaptureBytes / 2) + 64<<10,
			respBytes:   (maxHTTPCombinedCaptureBytes / 2) + 64<<10,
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
			wantCaptured := int64(0)
			if tc.wantDropped == 0 {
				wantCaptured = 1
			}
			if run.captured != wantCaptured {
				t.Fatalf("captured=%d, want %d", run.captured, wantCaptured)
			}
			if gotS, gotD := c.seen.Load(), c.dropped.Load(); gotS != tc.wantSeen || gotD != tc.wantDropped {
				t.Fatalf("seen=%d dropped=%d, want %d/%d", gotS, gotD, tc.wantSeen, tc.wantDropped)
			}
		})
	}
}
