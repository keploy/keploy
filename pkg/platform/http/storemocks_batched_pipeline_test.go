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

func makeSmallHTTPMock(name string, i int, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://svc/i/%d", i), ProtoMajor: 1, ProtoMinor: 1},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: fmt.Sprintf(`{"i":%d}`, i)},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Microsecond),
		},
	}
}

func makeLargeHTTPMock(name string, bodyBytes int, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://svc/big", ProtoMajor: 1, ProtoMinor: 1},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: strings.Repeat("x", bodyBytes)},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
	}
}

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
		mocks = append(mocks, makeSmallHTTPMock(fmt.Sprintf("small-a-%04d", i), i, base.Add(time.Duration(i)*time.Millisecond)))
	}
	mocks = append(mocks, makeLargeHTTPMock("large-mid", (9<<20)+1024, base.Add(600*time.Millisecond)))
	for i := 0; i < smallLast; i++ {
		mocks = append(mocks, makeSmallHTTPMock(fmt.Sprintf("small-b-%04d", i), i, base.Add(time.Duration(700+i)*time.Millisecond)))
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

// TestStoreMocks_BatchedPipeline_LargeLastBatchCompletesBeforeDeadline covers
// B1: when the LAST batch of a multi-batch upload exceeds 8 MiB (estimated or
// encoded, in filtered or unfiltered, or across a 404 restart), StoreMocks
// must complete and commit promptly without blocking on largeDone.
func TestStoreMocks_BatchedPipeline_LargeLastBatchCompletesBeforeDeadline(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	newServer := func(t *testing.T, restartOnSeq int) (*httptest.Server, *atomic.Int32) {
		t.Helper()
		cfg := config.New()
		cfg.Test.StrictMockWindow = true
		ag := agentsvc.New(zap.NewNop(), nil, nil, nil, nil, cfg)
		r := chi.NewRouter()
		routes.DefaultRoutes{}.New(r, ag, zap.NewNop())
		var failedOnce atomic.Bool
		var begins atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/agent/storemocks/begin" {
				begins.Add(1)
			}
			if restartOnSeq >= 0 && req.URL.Path == "/agent/storemocks/batch" &&
				req.URL.Query().Get("seq") == fmt.Sprintf("%d", restartOnSeq) &&
				failedOnce.CompareAndSwap(false, true) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(models.StoreMocksBatchResp{ErrorMsg: "staging expired"})
				return
			}
			r.ServeHTTP(w, req)
		}))
		t.Cleanup(srv.Close)
		return srv, &begins
	}

	t.Run("1_small_then_9MiB_last", func(t *testing.T) {
		srv, _ := newServer(t, -1)
		mocks := []*models.Mock{
			makeSmallHTTPMock("s-0", 0, base),
			makeLargeHTTPMock("big-last", (9<<20)+1024, base.Add(time.Millisecond)),
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c := newClient(t, srv.URL+"/agent")
		if err := c.StoreMocks(ctx, mocks, nil); err != nil {
			t.Fatalf("StoreMocks 1_small_then_9MiB_last: %v", err)
		}
		if got := readAgentLoadedMocks(t, srv.URL); got != len(mocks) {
			t.Fatalf("agent loaded %d mocks, want %d", got, len(mocks))
		}
	})

	t.Run("500_small_then_9MiB_last", func(t *testing.T) {
		srv, _ := newServer(t, -1)
		mocks := make([]*models.Mock, 0, 501)
		for i := 0; i < 500; i++ {
			mocks = append(mocks, makeSmallHTTPMock(fmt.Sprintf("s-%03d", i), i, base.Add(time.Duration(i)*time.Millisecond)))
		}
		mocks = append(mocks, makeLargeHTTPMock("big-501", (9<<20)+1024, base.Add(600*time.Millisecond)))
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		c := newClient(t, srv.URL+"/agent")
		if err := c.StoreMocks(ctx, mocks, nil); err != nil {
			t.Fatalf("StoreMocks 500_small_then_9MiB_last: %v", err)
		}
		if got := readAgentLoadedMocks(t, srv.URL); got != len(mocks) {
			t.Fatalf("agent loaded %d mocks, want %d", got, len(mocks))
		}
	})

	t.Run("low_estimate_headers_over_8MiB_encoded_last", func(t *testing.T) {
		srv, _ := newServer(t, -1)
		mocks := make([]*models.Mock, 0, 501)
		for i := 0; i < 500; i++ {
			mocks = append(mocks, makeSmallHTTPMock(fmt.Sprintf("s-%03d", i), i, base.Add(time.Duration(i)*time.Millisecond)))
		}
		// estimateMockBytes ignores HTTP headers, so this mock has a small
		// estimate (< 1 KiB) yet rawBytes > 8 MiB after gob encoding.
		hdrMock := makeSmallHTTPMock("big-hdr-last", 501, base.Add(600*time.Millisecond))
		hdrMock.Spec.HTTPResp.Header = map[string]string{
			"X-Large-Header": strings.Repeat("h", (9<<20)+1024),
		}
		mocks = append(mocks, hdrMock)
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		c := newClient(t, srv.URL+"/agent")
		if err := c.StoreMocks(ctx, mocks, nil); err != nil {
			t.Fatalf("StoreMocks low_estimate_headers_over_8MiB_encoded_last: %v", err)
		}
		if got := readAgentLoadedMocks(t, srv.URL); got != len(mocks) {
			t.Fatalf("agent loaded %d mocks, want %d", got, len(mocks))
		}
	})

	t.Run("unfiltered_large_last_and_404_restart", func(t *testing.T) {
		srv, begins := newServer(t, 1)
		filtered := []*models.Mock{
			makeSmallHTTPMock("f-0", 0, base),
		}
		unfiltered := []*models.Mock{
			makeLargeHTTPMock("u-big-last", (9<<20)+1024, base.Add(time.Millisecond)),
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c := newClient(t, srv.URL+"/agent")
		if err := c.StoreMocks(ctx, filtered, unfiltered); err != nil {
			t.Fatalf("StoreMocks unfiltered_large_last_and_404_restart: %v", err)
		}
		if got := begins.Load(); got != 2 {
			t.Fatalf("begin count = %d, want 2 after 404 restart on large last batch", got)
		}
		if got := readAgentLoadedMocks(t, srv.URL); got != 2 {
			t.Fatalf("agent loaded %d mocks, want 2", got)
		}
	})
}

// TestStoreMocks_BatchedPipeline_LargeBatchPlacementAbortAndMultiSetMatrix
// covers every placement of a >8 MiB batch (only_one, first, middle, last,
// two_in_a_row), with a deadline for each, with an abort in every state, and
// across both 1 and 3 consecutive replay sets reusing the same agent/client.
func TestStoreMocks_BatchedPipeline_LargeBatchPlacementAbortAndMultiSetMatrix(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	const largeSize = (9 << 20) + 1024

	type placement struct {
		name     string
		build    func(setIdx int) []*models.Mock
		abortSeq int
	}
	placements := []placement{
		{
			name: "only_one",
			build: func(s int) []*models.Mock {
				return []*models.Mock{makeLargeHTTPMock(fmt.Sprintf("s%d-only", s), largeSize, base)}
			},
			abortSeq: 0,
		},
		{
			name: "first",
			build: func(s int) []*models.Mock {
				return []*models.Mock{
					makeLargeHTTPMock(fmt.Sprintf("s%d-first", s), largeSize, base),
					makeSmallHTTPMock(fmt.Sprintf("s%d-tail", s), 1, base.Add(time.Millisecond)),
				}
			},
			abortSeq: 0,
		},
		{
			name: "middle",
			build: func(s int) []*models.Mock {
				return []*models.Mock{
					makeSmallHTTPMock(fmt.Sprintf("s%d-head", s), 0, base),
					makeLargeHTTPMock(fmt.Sprintf("s%d-mid", s), largeSize, base.Add(time.Millisecond)),
					makeSmallHTTPMock(fmt.Sprintf("s%d-tail", s), 2, base.Add(2*time.Millisecond)),
				}
			},
			abortSeq: 1,
		},
		{
			name: "last",
			build: func(s int) []*models.Mock {
				return []*models.Mock{
					makeSmallHTTPMock(fmt.Sprintf("s%d-head", s), 0, base),
					makeLargeHTTPMock(fmt.Sprintf("s%d-last", s), largeSize, base.Add(time.Millisecond)),
				}
			},
			abortSeq: 1,
		},
		{
			name: "two_in_a_row",
			build: func(s int) []*models.Mock {
				return []*models.Mock{
					makeSmallHTTPMock(fmt.Sprintf("s%d-head", s), 0, base),
					makeLargeHTTPMock(fmt.Sprintf("s%d-big1", s), largeSize, base.Add(time.Millisecond)),
					makeLargeHTTPMock(fmt.Sprintf("s%d-big2", s), largeSize, base.Add(2*time.Millisecond)),
				}
			},
			abortSeq: 1,
		},
	}

	for _, pl := range placements {
		for _, numSets := range []int{1, 3} {
			for _, doAbort := range []bool{false, true} {
				sub := fmt.Sprintf("%s/sets=%d/abort=%v", pl.name, numSets, doAbort)
				t.Run(sub, func(t *testing.T) {
					cfg := config.New()
					cfg.Test.StrictMockWindow = true
					ag := agentsvc.New(zap.NewNop(), nil, nil, nil, nil, cfg)
					r := chi.NewRouter()
					routes.DefaultRoutes{}.New(r, ag, zap.NewNop())

					var abortHit atomic.Int32
					var failActive atomic.Bool
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
						if req.URL.Path == "/agent/storemocks/abort" {
							abortHit.Add(1)
						}
						if failActive.Load() && req.URL.Path == "/agent/storemocks/batch" &&
							req.URL.Query().Get("seq") == fmt.Sprintf("%d", pl.abortSeq) {
							w.Header().Set("Content-Type", "application/json")
							w.WriteHeader(http.StatusInternalServerError)
							_ = json.NewEncoder(w).Encode(models.StoreMocksBatchResp{ErrorMsg: "injected batch failure"})
							return
						}
						r.ServeHTTP(w, req)
					}))
					defer srv.Close()

					c := newClient(t, srv.URL+"/agent")
					for s := 0; s < numSets; s++ {
						mocks := pl.build(s)
						ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
						if doAbort && s == numSets-1 {
							failActive.Store(true)
							err := c.StoreMocks(ctx, mocks, nil)
							cancel()
							if err == nil {
								t.Fatalf("set %d: expected error on injected batch %d failure", s, pl.abortSeq)
							}
							if abortHit.Load() < 1 {
								t.Fatalf("set %d: expected /storemocks/abort call after failure", s)
							}
							// Verify the agent remains healthy and accepts a clean
							// upload immediately after abort (within 2s idle window).
							failActive.Store(false)
							ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
							err = c.StoreMocks(ctx2, mocks, nil)
							cancel2()
							if err != nil {
								t.Fatalf("set %d post-abort recovery StoreMocks: %v", s, err)
							}
						} else {
							failActive.Store(false)
							err := c.StoreMocks(ctx, mocks, nil)
							cancel()
							if err != nil {
								t.Fatalf("set %d StoreMocks: %v", s, err)
							}
						}
						if got := readAgentLoadedMocks(t, srv.URL); got != len(mocks) {
							t.Fatalf("set %d: agent loaded %d mocks, want %d", s, got, len(mocks))
						}
					}
				})
			}
		}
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
		mocks[i] = makeSmallHTTPMock(fmt.Sprintf("m-%04d", i), i, base.Add(time.Duration(i)*time.Millisecond))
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

// TestStoreMocks_BatchedPipeline_PrefetchCappedAt2MiB verifies that batches
// between 2 MiB and 8 MiB (where prefetch is disabled while zstd reuse remains
// active) complete cleanly across small->3MiB->small, consecutive 3MiB batches
// with a 404 restart, and low-estimate 3MiB-header last batches without hang.
func TestStoreMocks_BatchedPipeline_PrefetchCappedAt2MiB(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	const medSize = (3 << 20) + 1024

	newServer := func(t *testing.T, restartOnSeq int) (*httptest.Server, *atomic.Int32) {
		t.Helper()
		cfg := config.New()
		cfg.Test.StrictMockWindow = true
		ag := agentsvc.New(zap.NewNop(), nil, nil, nil, nil, cfg)
		r := chi.NewRouter()
		routes.DefaultRoutes{}.New(r, ag, zap.NewNop())
		var failedOnce atomic.Bool
		var begins atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/agent/storemocks/begin" {
				begins.Add(1)
			}
			if restartOnSeq >= 0 && req.URL.Path == "/agent/storemocks/batch" &&
				req.URL.Query().Get("seq") == fmt.Sprintf("%d", restartOnSeq) &&
				failedOnce.CompareAndSwap(false, true) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(models.StoreMocksBatchResp{ErrorMsg: "staging expired"})
				return
			}
			r.ServeHTTP(w, req)
		}))
		t.Cleanup(srv.Close)
		return srv, &begins
	}

	t.Run("small_then_3MiB_then_small", func(t *testing.T) {
		srv, _ := newServer(t, -1)
		mocks := []*models.Mock{
			makeSmallHTTPMock("s-0", 0, base),
			makeLargeHTTPMock("m-3m", medSize, base.Add(time.Millisecond)),
			makeSmallHTTPMock("s-2", 2, base.Add(2*time.Millisecond)),
		}
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		c := newClient(t, srv.URL+"/agent")
		if err := c.StoreMocks(ctx, mocks, nil); err != nil {
			t.Fatalf("StoreMocks small_then_3MiB_then_small: %v", err)
		}
		if got := readAgentLoadedMocks(t, srv.URL); got != len(mocks) {
			t.Fatalf("agent loaded %d mocks, want %d", got, len(mocks))
		}
	})

	t.Run("three_3MiB_batches_with_404_restart", func(t *testing.T) {
		srv, begins := newServer(t, 1)
		mocks := []*models.Mock{
			makeLargeHTTPMock("m-0", medSize, base),
			makeLargeHTTPMock("m-1", medSize, base.Add(time.Millisecond)),
			makeLargeHTTPMock("m-2", medSize, base.Add(2*time.Millisecond)),
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c := newClient(t, srv.URL+"/agent")
		if err := c.StoreMocks(ctx, mocks, nil); err != nil {
			t.Fatalf("StoreMocks three_3MiB_batches_with_404_restart: %v", err)
		}
		if got := begins.Load(); got != 2 {
			t.Fatalf("begin count = %d, want 2", got)
		}
		if got := readAgentLoadedMocks(t, srv.URL); got != len(mocks) {
			t.Fatalf("agent loaded %d mocks, want %d", got, len(mocks))
		}
	})

	t.Run("low_estimate_3MiB_headers_last", func(t *testing.T) {
		srv, _ := newServer(t, -1)
		mocks := make([]*models.Mock, 0, 501)
		for i := 0; i < 500; i++ {
			mocks = append(mocks, makeSmallHTTPMock(fmt.Sprintf("s-%03d", i), i, base.Add(time.Duration(i)*time.Millisecond)))
		}
		hdrMock := makeSmallHTTPMock("hdr-3m-last", 501, base.Add(600*time.Millisecond))
		hdrMock.Spec.HTTPResp.Header = map[string]string{
			"X-Large-Header": strings.Repeat("h", medSize),
		}
		mocks = append(mocks, hdrMock)
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		c := newClient(t, srv.URL+"/agent")
		if err := c.StoreMocks(ctx, mocks, nil); err != nil {
			t.Fatalf("StoreMocks low_estimate_3MiB_headers_last: %v", err)
		}
		if got := readAgentLoadedMocks(t, srv.URL); got != len(mocks) {
			t.Fatalf("agent loaded %d mocks, want %d", got, len(mocks))
		}
	})
}
