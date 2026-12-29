package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func nestedOrderBody(i int) string {
	return fmt.Sprintf(
		`{"order":{"id":"ord-%05d","customer":{"id":"cust-%04d","tier":"gold","region":"us-east-1"},"items":[{"sku":"sku-%05d-a","qty":%d,"price":1999},{"sku":"sku-%05d-b","qty":1,"price":499}],"meta":{"source":"checkout","attempt":1}}}`,
		i, i%500, i, (i%5)+1, i,
	)
}

func disableTestOnlyHooksForBench(b *testing.B) {
	b.Helper()
	verify := exactViewVerify.Load()
	exactViewVerify.Store(false)
	disableRoundMutexHookForBench(b)
	b.Cleanup(func() {
		exactViewVerify.Store(verify)
	})
}

func runNestedBodiesBench(b *testing.B, n int) {
	b.Helper()
	disableTestOnlyHooksForBench(b)
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	raws := make([][]byte, n)
	for i := 0; i < n; i++ {
		raws[i] = makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json", nestedOrderBody(i))
	}
	b.ReportAllocs()
	b.ResetTimer()
	for iter := 0; iter < b.N; iter++ {
		b.StopTimer()
		mocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			mocks[i] = makeExactHTTPMock("ord-"+strconv.Itoa(i), http.MethodPost, "orders.local", "/v1/orders", "application/json", nestedOrderBody(i), `{"ok":true}`, t0.Add(time.Duration(i)*time.Millisecond))
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		start, end := t0.Add(-time.Second), t0.Add(time.Duration(n)*time.Millisecond+time.Second)
		mm.SetMocksWithWindow(mocks, nil, start, end)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "t-bench", Start: start, End: end}})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("t-bench", mm.StagedMocks())
		h := httpint.New(zap.NewNop())
		b.StartTimer()
		for i := 0; i < n; i++ {
			status, err := serveRawHTTPBench(h, mm, raws[i])
			if err != nil || status != http.StatusOK {
				b.Fatalf("call %d: status=%d err=%v", i, status, err)
			}
		}
		b.StopTimer()
		mm.Close()
	}
}

func serveRawHTTPBench(h integrations.Integrations, mm *MockManager, raw []byte) (int, error) {
	app, agent := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- h.MockOutgoing(ctx, agent, &models.ConditionalDstCfg{}, mm, models.OutgoingOptions{})
		_ = agent.Close()
	}()
	go func() {
		_, _ = app.Write(raw)
	}()
	resp, err := http.ReadResponse(bufio.NewReader(app), nil)
	if err != nil {
		_ = app.Close()
		return 0, fmt.Errorf("read response: %w (mockOutgoing: %v)", err, <-done)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	_ = app.Close()
	<-done
	return resp.StatusCode, nil
}

func BenchmarkHTTPStrict_200DifferentNestedBodies(b *testing.B) {
	runNestedBodiesBench(b, 200)
}

func BenchmarkHTTPStrict_2000DifferentNestedBodies(b *testing.B) {
	runNestedBodiesBench(b, 2000)
}

func BenchmarkHTTPStrict_200IdenticalGETsWithAuthorization(b *testing.B) {
	disableTestOnlyHooksForBench(b)
	const n = 200
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	liveRaw := []byte("GET /v1/profile HTTP/1.1\r\nHost: api.local\r\nUser-Agent: Go-http-client/1.1\r\nAuthorization: Bearer live-renewed-token-999\r\n\r\n")
	b.ReportAllocs()
	b.ResetTimer()
	for iter := 0; iter < b.N; iter++ {
		b.StopTimer()
		mocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			m := makeExactHTTPMock("prof-"+strconv.Itoa(i), http.MethodGet, "api.local", "/v1/profile", "", "", `{"user":"alice"}`, t0.Add(time.Duration(i)*time.Millisecond))
			m.Spec.HTTPReq.Header["Authorization"] = "Bearer rec-recorded-token-111"
			mocks[i] = m
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		start, end := t0.Add(-time.Second), t0.Add(time.Duration(n)*time.Millisecond+time.Second)
		mm.SetMocksWithWindow(mocks, nil, start, end)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "t-auth-bench", Start: start, End: end}})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("t-auth-bench", mm.StagedMocks())
		h := httpint.New(zap.NewNop())
		b.StartTimer()
		for i := 0; i < n; i++ {
			status, err := serveRawHTTPBench(h, mm, liveRaw)
			if err != nil || status != http.StatusOK {
				b.Fatalf("call %d: status=%d err=%v", i, status, err)
			}
		}
		b.StopTimer()
		mm.Close()
	}
}

// BenchmarkHTTPStrict_1000StartupCallsOver100kRecordings measures 1,000
// start-up calls against 100,000 staged HTTP recordings in outside-of-test
// exact mode (cached by OutsidePoolRevision) for A/B comparison against v3.8.9.
func BenchmarkHTTPStrict_1000StartupCallsOver100kRecordings(b *testing.B) {
	disableTestOnlyHooksForBench(b)

	const (
		totalRecordings = 100_000
		bootEndpoints   = 10
		pollsPerEP      = 3
		startupCalls    = 1_000
	)
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	mocks := make([]*models.Mock, 0, totalRecordings)
	bootNames := make([]string, 0, bootEndpoints*pollsPerEP)
	for ep := 0; ep < bootEndpoints; ep++ {
		path := "/v1/boot/flags/" + strconv.Itoa(ep)
		for p := 0; p < pollsPerEP; p++ {
			name := fmt.Sprintf("boot-%d-%d", ep, p)
			m := makeExactHTTPMock(name, http.MethodGet, "boot.local", path, "", "", fmt.Sprintf(`{"ep":%d,"v":%d}`, ep, p+1), t0.Add(time.Duration(ep*pollsPerEP+p)*time.Millisecond))
			m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
			m.TestModeInfo.LifetimeDerived = false
			m.DeriveLifetime()
			mocks = append(mocks, m)
			bootNames = append(bootNames, name)
		}
	}
	cutoff := t0.Add(time.Second)
	for i := len(mocks); i < totalRecordings; i++ {
		m := makeExactHTTPMock("rec-"+strconv.Itoa(i), http.MethodGet, "api.local", "/v1/items/"+strconv.Itoa(i), "", "", `{"ok":true}`, cutoff.Add(time.Duration(i)*time.Microsecond))
		mocks = append(mocks, m)
	}
	raws := make([][]byte, bootEndpoints)
	for ep := 0; ep < bootEndpoints; ep++ {
		raws[ep] = makeRawHTTPRequest(http.MethodGet, "boot.local", "/v1/boot/flags/"+strconv.Itoa(ep), "", "")
	}

	b.ReportAllocs()
	b.ResetTimer()
	for iter := 0; iter < b.N; iter++ {
		b.StopTimer()
		mm := NewMockManager(nil, nil, zap.NewNop())
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(cutoff)
		mm.SetMocksWithWindow(mocks, nil, models.BaseTime, cutoff.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, bootNames)
		h := httpint.New(zap.NewNop())
		b.StartTimer()
		for i := 0; i < startupCalls; i++ {
			status, err := serveRawHTTPBench(h, mm, raws[i%bootEndpoints])
			if err != nil || status != http.StatusOK {
				b.Fatalf("call %d: status=%d err=%v", i, status, err)
			}
		}
		b.StopTimer()
		mm.Close()
	}
}
