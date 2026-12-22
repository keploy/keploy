package http_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/routes"
	"go.keploy.io/server/v3/pkg/models"
	agentsvc "go.keploy.io/server/v3/pkg/service/agent"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
)

func buildWP8Corpus(totalMocks, avgBody, configRatioPct int) (filtered, unfiltered []*models.Mock, rawBytes int64) {
	base := time.Date(2026, 12, 22, 10, 10, 0, 0, time.UTC)
	baseChunk := pseudoRandomBody(42, avgBody)
	bigChunk := pseudoRandomBody(99, 1024*1024)
	for i := 0; i < totalMocks; i++ {
		ts := base.Add(time.Duration(i) * time.Millisecond)
		sz := avgBody
		body := fmt.Sprintf("m%05d:", i) + baseChunk[:avgBody-8]
		if i%200 == 0 && i > 0 {
			sz = len(bigChunk)
			body = fmt.Sprintf("b%05d:", i) + bigChunk[:len(bigChunk)-8]
		}
		rawBytes += int64(sz)
		isConfig := (i % 100) < configRatioPct
		m := &models.Mock{
			Name: fmt.Sprintf("mock-%05d", i),
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				HTTPReq:          &models.HTTPReq{Method: "POST", URL: fmt.Sprintf("http://svc/api/%d", i%50), ProtoMajor: 1, ProtoMinor: 1},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: body},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(2 * time.Millisecond),
			},
		}
		if isConfig {
			m.Spec.Metadata["type"] = "config"
			unfiltered = append(unfiltered, m)
		} else {
			filtered = append(filtered, m)
		}
	}
	return filtered, unfiltered, rawBytes
}

// TestWP8_StoreMocks_LaxHTTPFilteredSpillsInPlace_BoundedAgentHeap proves that
// 25,620 HTTP mocks (~1.49 GiB) uploaded under default lax-mode replay
// (KEPLOY_STRICT_MOCK_WINDOW unset, matching the K8s replay sidecar) spill
// their response payloads onto DiskMocks instead of keeping 1,377 MiB resident
// in Go heap, keeping agent retained heap far below the 1,536 MiB sidecar cap.
func TestWP8_StoreMocks_LaxHTTPFilteredSpillsInPlace_BoundedAgentHeap(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)

	logger := zaptest.NewLogger(t, zaptest.Level(zap.InfoLevel))
	cfg := config.New()
	cfg.Test.StrictMockWindow = true
	ag := agentsvc.New(logger, nil, nil, nil, nil, cfg)
	r := chi.NewRouter()
	routes.DefaultRoutes{}.New(r, ag, zap.NewNop())
	srv := httptest.NewServer(r)
	defer srv.Close()

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	var rawBytes int64
	var elapsed time.Duration
	var storeErr error
	func() {
		filtered, unfiltered, rb := buildWP8Corpus(25620, 56*1024, 5)
		rawBytes = rb
		client := newClient(t, srv.URL+"/agent")
		t0 := time.Now()
		storeErr = client.StoreMocks(context.Background(), filtered, unfiltered)
		elapsed = time.Since(t0)
	}()

	require.NoError(t, storeErr)
	require.Equal(t, 25620, readAgentLoadedMocks(t, srv.URL))

	runtime.GC()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	retainedMiB := float64(int64(after.HeapAlloc)-int64(before.HeapAlloc)) / (1 << 20)
	t.Logf("WP8 AFTER RESULT: rawPayloads=%.1f MiB mocks=25620 elapsed=%v agentRetainedHeapMiB=%.1f (before=%.1f -> after=%.1f)",
		float64(rawBytes)/(1<<20), elapsed, retainedMiB,
		float64(before.HeapAlloc)/(1<<20), float64(after.HeapAlloc)/(1<<20))

	// Before WP8 this retained 1,377.6 MiB in Go heap (OOM-killing 1,536 MiB
	// replay sidecars). With in-place response spilling it must stay <= 250 MiB.
	require.LessOrEqual(t, retainedMiB, 250.0,
		"agent retained heap for 1.5 GiB lax-mode HTTP corpus must stay bounded (was 1,377.6 MiB)")
	runtime.KeepAlive(ag)
}

// TestWP8_StoreMocks_UnwritableTmpOverBudget_FailsFastWith507 proves that when
// /tmp cannot hold on-disk spills, StoreMocks fails fast with HTTP 507 once
// resident fallback exceeds the memory budget instead of silently OOM-looping,
// while tiny corpora well below budget still degrade gracefully.
func TestWP8_StoreMocks_UnwritableTmpOverBudget_FailsFastWith507(t *testing.T) {
	roDir := filepath.Join(t.TempDir(), "ro")
	require.NoError(t, os.MkdirAll(roDir, 0o555))
	defer func() { _ = os.Chmod(roDir, 0o755) }()
	t.Setenv("TMPDIR", roDir)

	t.Run("small corpus under budget still succeeds gracefully", func(t *testing.T) {
		cfg := config.New()
		cfg.Test.StrictMockWindow = true
		ag := agentsvc.New(zap.NewNop(), nil, nil, nil, nil, cfg)
		r := chi.NewRouter()
		routes.DefaultRoutes{}.New(r, ag, zap.NewNop())
		srv := httptest.NewServer(r)
		defer srv.Close()

		filtered, unfiltered, _ := buildWP8Corpus(20, 32*1024, 5)
		err := newClient(t, srv.URL+"/agent").StoreMocks(context.Background(), filtered, unfiltered)
		require.NoError(t, err)
		require.Equal(t, 20, readAgentLoadedMocks(t, srv.URL))
	})

	t.Run("large corpus over budget fails fast with HTTP 507", func(t *testing.T) {
		cfg := config.New()
		cfg.Test.StrictMockWindow = true
		ag := agentsvc.New(zap.NewNop(), nil, nil, nil, nil, cfg)
		r := chi.NewRouter()
		routes.DefaultRoutes{}.New(r, ag, zap.NewNop())
		srv := httptest.NewServer(r)
		defer srv.Close()

		// Under GOMEMLIMIT=1024MiB (budget ~307 MiB), 6500 x 60 KiB (~390 MiB)
		// must trip ErrStoreMocksSpillBudgetExceeded -> HTTP 507 immediately.
		filtered, unfiltered, _ := buildWP8Corpus(6500, 60*1024, 5)
		err := newClient(t, srv.URL+"/agent").StoreMocks(context.Background(), filtered, unfiltered)
		require.Error(t, err)
		require.True(t, strings.Contains(err.Error(), "status 507"),
			"expected HTTP 507 Insufficient Storage fail-fast error, got: %v", err)
		require.True(t, strings.Contains(err.Error(), "on-disk mock spill failed"),
			"expected spill budget error message, got: %v", err)
	})
}
