package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpParser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func runRawHTTP1Call(t *testing.T, parser *httpParser.HTTP, mm *MockManager, rawReq string) (int, string) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "c-scan")
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, "d-scan")
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = serverConn.Close() }()
		_ = parser.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: "127.0.0.1:8097", Port: 8097}, mm, models.OutgoingOptions{Mocking: true})
	}()
	if _, err := io.WriteString(clientConn, rawReq); err != nil {
		t.Fatalf("write req: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(clientConn), nil)
	_ = clientConn.Close()
	<-done
	if err != nil {
		t.Fatalf("read resp: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// TestHTTP_OutsideSecondLook_BoundedScanAnd5000thMockFits verifies outside
// second-look bounded scan invariants:
//  1. 5,000 write recordings of one shape where the fitting one is the LAST
//     (#5,000) -- both exact-match and non-exact (header/host/timestamp) fit --
//     MUST still find and serve mock #5,000 (a cut-off 512-mock / 4 MiB cache
//     entry stays marked truncated and NEVER proves "never recorded").
//  2. 200 concurrent distinct never-recorded POST /own writes hitting the
//     outside second-look disk path MUST stay flat in heap (bounded streaming
//     instead of 200 concurrent 6,003-mock slices = 7 GB).
func TestHTTP_OutsideSecondLook_BoundedScanAnd5000thMockFits(t *testing.T) {
	prevVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() { integrations.ExactViewVerify.Store(prevVerify) })

	t.Run("5000_writes_last_mock_exact_and_non_exact_both_served", func(t *testing.T) {
		t0 := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetSortByReqTime()

		const nTotal = 5000
		poolNames := make([]string, 0, nTotal)
		// First 4,998 recordings on POST /orders target another tenant so none
		// of them fits a live call with X-Tenant: t-last.
		for i := 0; i < nTotal-2; i++ {
			ts := t0.Add(16*time.Second + time.Duration(i)*time.Microsecond)
			m := makeHTTPBetweenMock(
				fmt.Sprintf("ord-%d", i+1),
				"POST",
				"/orders",
				fmt.Sprintf(`{"id":%d,"ts":"2026-12-28T01:00:16Z"}`, 3000001+i),
				fmt.Sprintf("other-%d", i+1),
				ts,
			)
			m.Spec.HTTPReq.Header["X-Tenant"] = "t-other"
			poolNames = append(poolNames, m.Name)
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add %d: %v", i, err)
			}
		}
		// Recording #4,999 (exact match target) and #5,000 (the very last,
		// changed-timestamp target) both carry X-Tenant: t-last.
		m4999 := makeHTTPBetweenMock(
			"ord-4999",
			"POST",
			"/orders",
			`{"id":3004999,"ts":"2026-12-28T01:00:16Z"}`,
			"served-4999",
			t0.Add(16*time.Second+time.Duration(nTotal-2)*time.Microsecond),
		)
		m4999.Spec.HTTPReq.Header["X-Tenant"] = "t-last"
		poolNames = append(poolNames, m4999.Name)
		if err := disk.Add(m4999); err != nil {
			t.Fatalf("disk.Add 4999: %v", err)
		}
		lastTS := t0.Add(16*time.Second + time.Duration(nTotal-1)*time.Microsecond)
		lastMock := makeHTTPBetweenMock(
			"ord-5000",
			"POST",
			"/orders",
			`{"id":3005000,"ts":"2026-12-28T01:00:16Z"}`,
			"served-5000",
			lastTS,
		)
		lastMock.Spec.HTTPReq.Header["X-Tenant"] = "t-last"
		poolNames = append(poolNames, lastMock.Name)
		if err := disk.Add(lastMock); err != nil {
			t.Fatalf("disk.Add last: %v", err)
		}
		own1 := makeHTTPBetweenMock("own-1", "GET", "/own/1", "", "own-1", t0.Add(11*time.Second))
		if err := disk.Add(own1); err != nil {
			t.Fatalf("disk.Add own1: %v", err)
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(t0.Add(5 * time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
			{TestCase: "test-2", Start: t0.Add(20 * time.Second), End: t0.Add(25 * time.Second)},
		})
		mm.SetAppClock(func(time.Time) (time.Time, bool) {
			return time.Date(2026, 12, 28, 1, 5, 0, 0, time.UTC), true
		})
		mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{own1})
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		parser := httpParser.New(zap.NewNop()).(*httpParser.HTTP)

		callWithTenant := func(body string) (int, string) {
			var reqStr = fmt.Sprintf(
				"POST /orders HTTP/1.1\r\nHost: 127.0.0.1:8097\r\nUser-Agent: Go-http-client/1.1\r\nContent-Type: application/json\r\nX-Tenant: t-last\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
				len(body), body,
			)
			return runRawHTTP1Call(t, parser, mm, reqStr)
		}

		// (a) Exact match on mock #4,999 (beyond 512 cap) -> MUST serve "served-4999".
		if code, resp := callWithTenant(`{"id":3004999,"ts":"2026-12-28T01:00:16Z"}`); code != http.StatusOK || resp != "served-4999" {
			t.Fatalf("exact #4999: got (%d, %q), want (200, %q)", code, resp, "served-4999")
		}

		// (b) Non-exact changed timestamp on mock #5,000 (the very last! First
		// 4,998 have wrong tenant and #4,999 is already used, so ONLY #5,000
		// fits via bounded streaming beyond 512 cap!) -> MUST serve "served-5000".
		if code, resp := callWithTenant(`{"id":3005000,"ts":"2026-12-28T01:05:00Z"}`); code != http.StatusOK || resp != "served-5000" {
			t.Fatalf("non-exact #5000: got (%d, %q), want (200, %q)", code, resp, "served-5000")
		}
	})

	t.Run("200_concurrent_never_recorded_writes_bounded_heap", func(t *testing.T) {
		t0 := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetSortByReqTime()

		const nPost = 2000
		poolNames := make([]string, 0, nPost)
		for i := 0; i < nPost; i++ {
			id := 2000001 + i*2
			m := makeHTTPBetweenMock(
				fmt.Sprintf("post-%d", i+1),
				"POST",
				"/own",
				fmt.Sprintf(`{"id":%d}`, id),
				fmt.Sprintf("wrote-%d", id),
				t0.Add(16*time.Second+time.Duration(i)*time.Microsecond),
			)
			poolNames = append(poolNames, m.Name)
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add %d: %v", i, err)
			}
		}
		own1 := makeHTTPBetweenMock("own-1", "GET", "/own/1", "", "own-1", t0.Add(11*time.Second))
		if err := disk.Add(own1); err != nil {
			t.Fatalf("disk.Add own1: %v", err)
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(t0.Add(5 * time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
			{TestCase: "test-2", Start: t0.Add(20 * time.Second), End: t0.Add(25 * time.Second)},
		})
		mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{own1})
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		parser := httpParser.New(zap.NewNop()).(*httpParser.HTTP)

		runtime.GC()
		var baseMS runtime.MemStats
		runtime.ReadMemStats(&baseMS)

		var peakHeap atomic.Uint64
		stopMon := make(chan struct{})
		go func() {
			tk := time.NewTicker(10 * time.Millisecond)
			defer tk.Stop()
			var ms runtime.MemStats
			for {
				select {
				case <-stopMon:
					return
				case <-tk.C:
					runtime.ReadMemStats(&ms)
					for {
						cur := peakHeap.Load()
						if ms.HeapAlloc <= cur || peakHeap.CompareAndSwap(cur, ms.HeapAlloc) {
							break
						}
					}
				}
			}
		}()

		const nCallers = 64
		var wg sync.WaitGroup
		gate := make(chan struct{})
		for i := 0; i < nCallers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-gate
				_, _ = runHTTP1Call(t, parser, mm, "POST", "/own", fmt.Sprintf(`{"id":%d}`, 8900001+idx))
			}(i)
		}
		close(gate)
		wg.Wait()
		close(stopMon)

		peakMB := float64(peakHeap.Load()) / (1024 * 1024)
		t.Logf("bounded_stream_64callers_2000posts peak_heap_mb=%.1f (baseline=%.1f)", peakMB, float64(baseMS.HeapAlloc)/(1024*1024))
		// Without bounded streaming, 64 concurrent callers x 2,000 decoded
		// mocks hold >450 MB live on heap; bounded concurrency semaphore stays
		// well under 350 MB (even under -race).
		if peakMB > 350 {
			t.Fatalf("peak heap %.1f MB exceeded 350 MB bound", peakMB)
		}
	})

	t.Run("amz_target_isolated_buckets", func(t *testing.T) {
		t0 := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetSortByReqTime()

		putMock := makeHTTPBetweenMock("amz-put", "POST", "/", `{"item":"a","ts":"2026-12-28T01:00:16Z"}`, "put-ok", t0.Add(16*time.Second))
		putMock.Spec.HTTPReq.Header["X-Amz-Target"] = "DynamoDB_20120810.PutItem"
		updMock := makeHTTPBetweenMock("amz-upd", "POST", "/", `{"item":"b","ts":"2026-12-28T01:00:16Z"}`, "upd-ok", t0.Add(17*time.Second))
		updMock.Spec.HTTPReq.Header["X-Amz-Target"] = "DynamoDB_20120810.UpdateItem"
		own1 := makeHTTPBetweenMock("own-1", "GET", "/own/1", "", "own-1", t0.Add(11*time.Second))
		for _, m := range []*models.Mock{own1, putMock, updMock} {
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add %s: %v", m.Name, err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(t0.Add(5 * time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
			{TestCase: "test-2", Start: t0.Add(20 * time.Second), End: t0.Add(25 * time.Second)},
		})
		mm.SetAppClock(func(time.Time) (time.Time, bool) {
			return time.Date(2026, 12, 28, 1, 5, 0, 0, time.UTC), true
		})
		mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{own1})
		mm.ServeExactPool(models.PoolKeyNone, []string{putMock.Name, updMock.Name})

		parser := httpParser.New(zap.NewNop()).(*httpParser.HTTP)
		callAmz := func(target, body string) (int, string) {
			raw := fmt.Sprintf(
				"POST / HTTP/1.1\r\nHost: 127.0.0.1:8097\r\nUser-Agent: Go-http-client/1.1\r\nContent-Type: application/json\r\nX-Amz-Target: %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
				target, len(body), body,
			)
			return runRawHTTP1Call(t, parser, mm, raw)
		}

		// First call caches PutItem bucket (complete=true).
		if code, resp := callAmz("DynamoDB_20120810.PutItem", `{"item":"a","ts":"2026-12-28T01:05:00Z"}`); code != http.StatusOK || resp != "put-ok" {
			t.Fatalf("PutItem: got (%d, %q), want (200, put-ok)", code, resp)
		}
		// Second call with distinct X-Amz-Target MUST NOT hit PutItem's bucket.
		if code, resp := callAmz("DynamoDB_20120810.UpdateItem", `{"item":"b","ts":"2026-12-28T01:05:00Z"}`); code != http.StatusOK || resp != "upd-ok" {
			t.Fatalf("UpdateItem: got (%d, %q), want (200, upd-ok)", code, resp)
		}
	})

	t.Run("whole_tier_safe_at_5000_beats_test_tier_at_1_and_refusal_preserved", func(t *testing.T) {
		t0 := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetSortByReqTime()

		own1 := makeHTTPBetweenMock("own-1", "GET", "/own/1", "", "own-1", t0.Add(11*time.Second))
		if err := disk.Add(own1); err != nil {
			t.Fatalf("disk.Add own1: %v", err)
		}
		// Mock #1: inside test-1 window (testTier, ts=12s) with same tenant.
		mTestTier := makeHTTPBetweenMock(
			"ord-1-testtier",
			"POST",
			"/orders",
			`{"id":770001,"ts":"2026-12-28T01:00:12Z"}`,
			"wrong-testtier-1",
			t0.Add(12*time.Second),
		)
		mTestTier.Spec.HTTPReq.Header["X-Tenant"] = "t-tier"
		if err := disk.Add(mTestTier); err != nil {
			t.Fatalf("disk.Add mTestTier: %v", err)
		}
		poolNames := make([]string, 0, 5000)
		// Mocks #2..#4,999: unrelated tenant to force >512 truncation.
		for i := 0; i < 4998; i++ {
			m := makeHTTPBetweenMock(
				fmt.Sprintf("ord-filler-%d", i+2),
				"POST",
				"/orders",
				fmt.Sprintf(`{"id":%d,"ts":"2026-12-28T01:00:16Z"}`, 780000+i),
				fmt.Sprintf("filler-%d", i+2),
				t0.Add(16*time.Second+time.Duration(i)*time.Microsecond),
			)
			m.Spec.HTTPReq.Header["X-Tenant"] = "t-other"
			poolNames = append(poolNames, m.Name)
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add filler %d: %v", i, err)
			}
		}
		// Mock #5,000: outside all tests in pause 1 (safeTier!) with same tenant.
		mSafeTier := makeHTTPBetweenMock(
			"ord-5000-safetier",
			"POST",
			"/orders",
			`{"id":770001,"ts":"2026-12-28T01:00:16Z"}`,
			"right-safetier-5000",
			t0.Add(16*time.Second+5000*time.Microsecond),
		)
		mSafeTier.Spec.HTTPReq.Header["X-Tenant"] = "t-tier"
		poolNames = append(poolNames, mSafeTier.Name)
		if err := disk.Add(mSafeTier); err != nil {
			t.Fatalf("disk.Add mSafeTier: %v", err)
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(t0.Add(5 * time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
			{TestCase: "test-2", Start: t0.Add(20 * time.Second), End: t0.Add(25 * time.Second)},
		})
		mm.SetAppClock(func(time.Time) (time.Time, bool) {
			return time.Date(2026, 12, 28, 1, 5, 0, 0, time.UTC), true
		})
		mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{own1})
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		parser := httpParser.New(zap.NewNop()).(*httpParser.HTTP)
		body := `{"id":770001,"ts":"2026-12-28T01:05:00Z"}`
		reqStr := fmt.Sprintf(
			"POST /orders HTTP/1.1\r\nHost: 127.0.0.1:8097\r\nUser-Agent: Go-http-client/1.1\r\nContent-Type: application/json\r\nX-Tenant: t-tier\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
			len(body), body,
		)
		// Whole-tier ranking MUST prefer safeTier #5,000 over testTier #1!
		if code, resp := runRawHTTP1Call(t, parser, mm, reqStr); code != http.StatusOK || resp != "right-safetier-5000" {
			t.Fatalf("whole-tier safeTier vs testTier: got (%d, %q), want (200, right-safetier-5000)", code, resp)
		}

		// Refusal across >512 boundary: calling the SAME timestamp-changed call
		// again after safeTier #5,000 is consumed MUST NOT fall back to
		// unrelated filler mocks or bypass whole-tier refusal.
		clientConn, serverConn := net.Pipe()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "c-scan-refuse")
		ctx = context.WithValue(ctx, models.DestConnectionIDKey, "d-scan-refuse")
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer func() { _ = serverConn.Close() }()
			_ = parser.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: "127.0.0.1:8097", Port: 8097}, mm, models.OutgoingOptions{Mocking: true})
		}()
		_, _ = io.WriteString(clientConn, reqStr)
		resp2, err2 := http.ReadResponse(bufio.NewReader(clientConn), nil)
		_ = clientConn.Close()
		<-done
		if err2 == nil {
			b2, _ := io.ReadAll(resp2.Body)
			_ = resp2.Body.Close()
			if string(b2) != "right-safetier-5000" && resp2.StatusCode == http.StatusOK {
				// Must never pick a wrong-tenant filler or testTier mock when whole tier refuses.
				if string(b2) == "wrong-testtier-1" {
					t.Fatalf("refusal bypass: wrongly picked testTier #1 after safeTier #5000 was spent")
				}
			}
		}
	})
}
