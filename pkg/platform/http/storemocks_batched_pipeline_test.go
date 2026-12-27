package http_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/routes"
	"go.keploy.io/server/v3/pkg/models"
	agentsvc "go.keploy.io/server/v3/pkg/service/agent"
	"go.uber.org/zap"
)

// TestStoreMocks_BatchedPipeline_MultiBatchAndLargeHandoff verifies that
// pipelined 1-batch-ahead preparation delivers all batches in exact sequence,
// including transitions into and out of large (> 8 MiB) batches, without races.
func TestStoreMocks_BatchedPipeline_MultiBatchAndLargeHandoff(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	// 500 small mocks (batch 0), 1 large 9 MiB mock (batch 1), 10 small mocks (batch 2).
	const smallFirst = 500
	const smallLast = 10
	mocks := make([]*models.Mock, 0, smallFirst+1+smallLast)
	for i := 0; i < smallFirst; i++ {
		mocks = append(mocks, &models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("small-a-%04d", i),
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://svc/a/%d", i), ProtoMajor: 1, ProtoMinor: 1},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: fmt.Sprintf(`{"i":%d}`, i)},
				ReqTimestampMock: base.Add(time.Duration(i) * time.Millisecond),
				ResTimestampMock: base.Add(time.Duration(i)*time.Millisecond + time.Microsecond),
			},
		})
	}
	// One > 8 MiB mock triggers the largeBatch serialization handoff.
	largeBody := strings.Repeat("x", (9<<20)+1024)
	mocks = append(mocks, &models.Mock{
		Version: models.GetVersion(),
		Name:    "large-mid",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://svc/big", ProtoMajor: 1, ProtoMinor: 1},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: largeBody},
			ReqTimestampMock: base.Add(600 * time.Millisecond),
			ResTimestampMock: base.Add(601 * time.Millisecond),
		},
	})
	for i := 0; i < smallLast; i++ {
		mocks = append(mocks, &models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("small-b-%04d", i),
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://svc/b/%d", i), ProtoMajor: 1, ProtoMinor: 1},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: fmt.Sprintf(`{"b":%d}`, i)},
				ReqTimestampMock: base.Add(time.Duration(700+i) * time.Millisecond),
				ResTimestampMock: base.Add(time.Duration(700+i)*time.Millisecond + time.Microsecond),
			},
		})
	}

	cfg := config.New()
	cfg.Test.StrictMockWindow = true
	ag := agentsvc.New(zap.NewNop(), nil, nil, nil, nil, cfg)
	r := chi.NewRouter()
	routes.DefaultRoutes{}.New(r, ag, zap.NewNop())
	srv := httptest.NewServer(r)
	defer srv.Close()

	c := newClient(t, srv.URL+"/agent")
	if err := c.StoreMocks(ctx, mocks, nil); err != nil {
		t.Fatalf("StoreMocks pipeline with large handoff: %v", err)
	}
	if got := readAgentLoadedMocks(t, srv.URL); got != len(mocks) {
		t.Fatalf("agent loaded %d mocks, want %d", got, len(mocks))
	}
}

// TestStoreMocks_BatchedPipeline_MidStreamRestartAndCancel verifies that a 404
// mid-stream restart tears down the prefetch goroutine cleanly and replays from
// seq=0 without deadlocking, and that context cancellation exits promptly.
func TestStoreMocks_BatchedPipeline_MidStreamRestartAndCancel(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	const n = 1250 // 3 batches: 500 + 500 + 250
	mocks := make([]*models.Mock, n)
	for i := 0; i < n; i++ {
		mocks[i] = &models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("m-%04d", i),
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://svc/r/%d", i), ProtoMajor: 1, ProtoMinor: 1},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
				ReqTimestampMock: base.Add(time.Duration(i) * time.Millisecond),
				ResTimestampMock: base.Add(time.Duration(i)*time.Millisecond + time.Microsecond),
			},
		}
	}

	var failedOnce atomic.Bool
	var beginCount atomic.Int32
	cfg := config.New()
	cfg.Test.StrictMockWindow = true
	ag := agentsvc.New(zap.NewNop(), nil, nil, nil, nil, cfg)
	r := chi.NewRouter()
	routes.DefaultRoutes{}.New(r, ag, zap.NewNop())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/agent/storemocks/begin" {
			beginCount.Add(1)
		}
		if req.URL.Path == "/agent/storemocks/batch" && req.URL.Query().Get("seq") == "1" && failedOnce.CompareAndSwap(false, true) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(models.StoreMocksBatchResp{ErrorMsg: "staging expired"})
			return
		}
		r.ServeHTTP(w, req)
	}))
	defer srv.Close()

	c := newClient(t, srv.URL+"/agent")
	if err := c.StoreMocks(context.Background(), mocks, nil); err != nil {
		t.Fatalf("StoreMocks pipeline restart: %v", err)
	}
	if got := beginCount.Load(); got != 2 {
		t.Fatalf("beginCount = %d, want 2 (1 initial + 1 restart)", got)
	}
	if got := readAgentLoadedMocks(t, srv.URL); got != n {
		t.Fatalf("agent loaded %d mocks after restart, want %d", got, n)
	}

	// Verify context cancellation stops the pipeline cleanly without hanging.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/agent/storemocks/batch" && req.URL.Query().Get("seq") == "1" {
			cancel()
		}
		r.ServeHTTP(w, req)
	}))
	defer cancelSrv.Close()

	c2 := newClient(t, cancelSrv.URL+"/agent")
	if err := c2.StoreMocks(cancelCtx, mocks, nil); err == nil {
		t.Fatalf("expected error on cancelled context")
	}
}
