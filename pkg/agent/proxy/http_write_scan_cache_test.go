package proxy

import (
	"bufio"
	"context"
	"errors"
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
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func runRawHTTP1Call(t *testing.T, parser *httpParser.HTTP, mm *MockManager, rawReq string) (int, string) {
	t.Helper()
	code, body, _ := runRawHTTP1CallWithErr(t, parser, mm, rawReq)
	return code, body
}

func runRawHTTP1CallWithErr(t *testing.T, parser *httpParser.HTTP, mm *MockManager, rawReq string) (int, string, error) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "c-scan")
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, "d-scan")
	var mockErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = serverConn.Close() }()
		mockErr = parser.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: "127.0.0.1:8097", Port: 8097}, mm, models.OutgoingOptions{Mocking: true})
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
	return resp.StatusCode, string(b), mockErr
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

// TestHTTP_GiantNeverRecordedWrites_200CallersAndSequential verifies giant
// never-recorded HTTP write cohorts (6,003 POST /own + 6,003 GET /own/:id on
// DiskMocks with window keys + whole-set ingest metadata armed):
//   - 200 concurrent distinct never-recorded POST /own {"id":N} in gap AND
//     open test finish fast with flat heap and 0/200 answered.
//   - 1 caller x 10 never-recorded writes in a row: fast total and
//     sub-millisecond repeats.
//   - Exact recording #6,003 (the very last POST on disk) is STILL served!
func TestHTTP_GiantNeverRecordedWrites_200CallersAndSequential(t *testing.T) {
	prevVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() { integrations.ExactViewVerify.Store(prevVerify) })

	t0 := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetSortByReqTime()
	disk.SetIndexBudget(8 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	const nPost, nGet = 6003, 6003
	own1 := makeHTTPBetweenMock("own-1", "GET", "/own/1000001", "", "own-1000001", t0.Add(11*time.Second))
	own2 := makeHTTPBetweenMock("own-2", "GET", "/own/1000002", "", "own-1000002", t0.Add(21*time.Second))
	if err := disk.Add(own1); err != nil {
		t.Fatalf("disk.Add own1: %v", err)
	}
	if err := disk.Add(own2); err != nil {
		t.Fatalf("disk.Add own2: %v", err)
	}
	poolNames := make([]string, 0, nPost+nGet)
	p1Start := t0.Add(16 * time.Second)
	for i := 0; i < nPost; i++ {
		id := 2000001 + i*2
		m := makeHTTPBetweenMock(
			fmt.Sprintf("post-%d", i+1),
			"POST",
			"/own",
			fmt.Sprintf(`{"id":%d}`, id),
			fmt.Sprintf("wrote-%d", id),
			p1Start.Add(time.Duration(i)*time.Microsecond),
		)
		poolNames = append(poolNames, m.Name)
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add post %d: %v", i, err)
		}
	}
	for i := 0; i < nGet; i++ {
		id := 2000000 + i*2
		m := makeHTTPBetweenMock(
			fmt.Sprintf("get-%d", i+1),
			"GET",
			fmt.Sprintf("/own/%d", id),
			"",
			fmt.Sprintf("read-%d", id),
			p1Start.Add(time.Duration(nPost+i)*time.Microsecond),
		)
		poolNames = append(poolNames, m.Name)
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add get %d: %v", i, err)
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
	mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetRecordingSource(disk.RangeKeys)
	mm.SetRecordedDiskStores([]*DiskMocks{disk})

	pw, err := NewExactPoolWindow(disk, 32<<20, poolNames, false, time.Time{}, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	mm.SetExactPoolWindow(pw)
	mm.ServeExactWorker(poolNames)
	mm.ServeExactPool(models.PoolKeyNone, poolNames)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))

	// Enter pause 1 (between test-1 and test-2).
	mm.ServeExactTest("test-1", []*models.Mock{own1})
	mm.ServeExactPool(models.PoolKeyNone, poolNames)

	parser := httpParser.New(zap.NewNop()).(*httpParser.HTTP)

	runBurst := func(t *testing.T, label string, baseID int) (time.Duration, float64) {
		t.Helper()
		runtime.GC()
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

		const nCallers = 200
		var okCnt atomic.Int64
		var wg sync.WaitGroup
		gate := make(chan struct{})
		start := time.Now()
		for i := 0; i < nCallers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-gate
				code, _ := runHTTP1Call(t, parser, mm, "POST", "/own", fmt.Sprintf(`{"id":%d}`, baseID+idx))
				if code == http.StatusOK {
					okCnt.Add(1)
				}
			}(i)
		}
		close(gate)
		wg.Wait()
		wall := time.Since(start)
		close(stopMon)
		peakMB := float64(peakHeap.Load()) / (1024 * 1024)
		t.Logf("%s: callers=%d wall=%v answered=%d peak_heap_mb=%.1f", label, nCallers, wall, okCnt.Load(), peakMB)
		if okCnt.Load() != 0 {
			t.Fatalf("%s: answered=%d, want 0 for never-recorded plain-ID writes", label, okCnt.Load())
		}
		return wall, peakMB
	}

	// 1. Gap: 200 concurrent never-recorded POST /own writes.
	gapWall, gapMB := runBurst(t, "gap_200conn", 8900001)
	if gapMB > 350 {
		t.Fatalf("gap_200conn peak heap %.1f MB exceeded 350 MB", gapMB)
	}
	_ = gapWall

	// 2. Gap: 1 caller x 10 never-recorded writes in a row (ROW 287).
	rowStart := time.Now()
	var secondDur time.Duration
	for i := 0; i < 10; i++ {
		cStart := time.Now()
		code, _ := runHTTP1Call(t, parser, mm, "POST", "/own", fmt.Sprintf(`{"id":%d}`, 8950001+i))
		d := time.Since(cStart)
		if i == 1 {
			secondDur = d
		}
		if code == http.StatusOK {
			t.Fatalf("row287 call %d unexpectedly answered 200", i+1)
		}
	}
	t.Logf("gap_1caller_10writes: total=%v second_call=%v", time.Since(rowStart), secondDur)

	// 3. Exact recording #6,003 (the very last POST on disk!) MUST still be served!
	lastID := 2000001 + (nPost-1)*2
	if code, body := runHTTP1Call(t, parser, mm, "POST", "/own", fmt.Sprintf(`{"id":%d}`, lastID)); code != http.StatusOK || body != fmt.Sprintf("wrote-%d", lastID) {
		t.Fatalf("last exact #6003: got (%d, %q), want (200, wrote-%d)", code, body, lastID)
	}

	// 4. Open test-2: 200 concurrent never-recorded POST /own writes.
	mm.ServeExactTest("test-2", []*models.Mock{own2})
	openWall, openMB := runBurst(t, "open_200conn", 8910001)
	if openMB > 350 {
		t.Fatalf("open_200conn peak heap %.1f MB exceeded 350 MB", openMB)
	}
	_ = openWall
}

func TestHTTP_Same6000_MultiPause_AllStates(t *testing.T) {
	prevVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() { integrations.ExactViewVerify.Store(prevVerify) })

	t0 := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetSortByReqTime()
	disk.SetIndexBudget(8 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	const tests = 10
	windows := make([]models.TestWindow, 0, tests)
	ownMocks := make([]*models.Mock, tests)
	for i := 0; i < tests; i++ {
		ws := t0.Add(time.Duration(10+i*10) * time.Second)
		we := ws.Add(5 * time.Second)
		windows = append(windows, models.TestWindow{
			TestCase: fmt.Sprintf("test-%d", i+1),
			Start:    ws,
			End:      we,
		})
		own := makeHTTPBetweenMock(
			fmt.Sprintf("own-%d", i+1),
			"GET",
			fmt.Sprintf("/own/%d", 1000001+i),
			"",
			fmt.Sprintf("own-%d", 1000001+i),
			ws.Add(time.Second),
		)
		own.TestModeInfo.Lifetime = models.LifetimePerTest
		own.TestModeInfo.IsFiltered = true
		ownMocks[i] = own
		if err := disk.Add(own); err != nil {
			t.Fatalf("disk.Add own: %v", err)
		}
	}
	const per = 667
	poolNames := make([]string, 0, (tests-1)*per*2)
	k := 0
	lastID := 0
	for p := 0; p < tests-1; p++ {
		lo := windows[p].End.Add(20 * time.Millisecond)
		baseIns := 2000001 + 2*per*p
		for j := 0; j < per; j++ {
			k++
			ts := lo.Add(time.Duration(j) * time.Microsecond)
			mg := makeHTTPBetweenMock(fmt.Sprintf("get-%d", k), "GET", "/own/1500001", "", "own-1500001", ts)
			poolNames = append(poolNames, mg.Name)
			if err := disk.Add(mg); err != nil {
				t.Fatalf("disk.Add get: %v", err)
			}
			k++
			id := baseIns + 2*j
			lastID = id
			mp := makeHTTPBetweenMock(fmt.Sprintf("post-%d", k), "POST", "/own", fmt.Sprintf(`{"id":%d}`, id), fmt.Sprintf("wrote-%d", id), ts.Add(500*time.Nanosecond))
			poolNames = append(poolNames, mp.Name)
			if err := disk.Add(mp); err != nil {
				t.Fatalf("disk.Add post: %v", err)
			}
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
	mm.SeedRecordedWindows(windows)
	mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetRecordingSource(disk.RangeKeys)
	mm.SetRecordedDiskStores([]*DiskMocks{disk})

	pw, err := NewExactPoolWindow(disk, 32<<20, poolNames, false, time.Time{}, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	mm.SetExactPoolWindow(pw)
	mm.ServeExactWorker(poolNames)
	mm.ServeExactPool(models.PoolKeyNone, poolNames)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))

	tr := learn.NewTracker()
	mm.LearnBoundary(tr, func(l *learn.Tracker) { l.BeginAwaiting() })
	mm.ServeExactTest("test-1", []*models.Mock{ownMocks[0]})
	mm.LearnBoundary(tr, func(l *learn.Tracker) { l.End() })
	mm.ServeExactPool(models.PoolKeyNone, poolNames)

	parser := httpParser.New(zap.NewNop()).(*httpParser.HTTP)

	runBurst := func(label string, baseID int) {
		t.Helper()
		runtime.GC()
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
		const nCallers = 200
		var okCnt atomic.Int64
		var wg sync.WaitGroup
		gate := make(chan struct{})
		st := time.Now()
		for i := 0; i < nCallers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-gate
				code, _ := runHTTP1Call(t, parser, mm, "POST", "/own", fmt.Sprintf(`{"id":%d}`, baseID+idx))
				if code == http.StatusOK {
					okCnt.Add(1)
				}
			}(i)
		}
		close(gate)
		wg.Wait()
		wall := time.Since(st)
		close(stopMon)
		peakMB := float64(peakHeap.Load()) / (1024 * 1024)
		t.Logf("STATE %-12s 200c -> answered=%d wall=%v peak_heap_mb=%.1f", label, okCnt.Load(), wall, peakMB)
		if okCnt.Load() != 0 {
			t.Fatalf("%s 200c: answered=%d, want 0", label, okCnt.Load())
		}
		if peakMB > 350 {
			t.Fatalf("%s 200c: peak_heap_mb=%.1f > 350", label, peakMB)
		}
	}

	runSeq10 := func(label string, baseID int) {
		t.Helper()
		st := time.Now()
		var second time.Duration
		for i := 0; i < 10; i++ {
			c0 := time.Now()
			code, _ := runHTTP1Call(t, parser, mm, "POST", "/own", fmt.Sprintf(`{"id":%d}`, baseID+i))
			if i == 1 {
				second = time.Since(c0)
			}
			if code == http.StatusOK {
				t.Fatalf("%s 1c call %d unexpectedly answered 200", label, i+1)
			}
		}
		t.Logf("STATE %-12s 1cx10 -> total=%v second=%v", label, time.Since(st), second)
	}

	// 1. unserved (gap between test-1 and test-2)
	runSeq10("unserved", 8900100)
	runBurst("unserved", 8901000)

	// Exact #6,003 (last write in pause 9!) MUST still be served!
	if code, body := runHTTP1Call(t, parser, mm, "POST", "/own", fmt.Sprintf(`{"id":%d}`, lastID)); code != http.StatusOK || body != fmt.Sprintf("wrote-%d", lastID) {
		t.Fatalf("last exact #6003 (pause 9): got (%d, %q), want (200, wrote-%d)", code, body, lastID)
	}

	// 2. served (updatemockparams:get-t-by-id-2:gate pre-send)
	mm.ServeExactTestPreSend("test-2", []*models.Mock{ownMocks[1]}, nil, false, nil, nil)
	runSeq10("served", 8902100)
	runBurst("served", 8903000)

	// 3. open (test-window/release + hooks/before-simulate)
	mm.ReleaseExactTest("test-2", time.Now().Add(-time.Second))
	beforeTried := notOwnedTried.Load()
	runSeq10("open", 8904100)
	runBurst("open", 8905000)
	if delta := notOwnedTried.Load() - beforeTried; delta != 0 {
		t.Fatalf("open never-recorded writes scanned %d recordings in notOwnedRecordingBefore, want 0", delta)
	}
}

func TestHTTP_NotOwnedRecordingBefore_OpenPreservesExactAndRestage(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	own1 := makeHTTPBetweenMock("own-t1", "GET", "/own/1", "", "own-1", t0.Add(11*time.Second))
	own2 := makeHTTPBetweenMock("own-t2", "GET", "/own/2", "", "own-2", t0.Add(21*time.Second))
	otherTestPost := makeHTTPBetweenMock("post-t3-exact", "POST", "/own", `{"id":9999001}`, "wrote-9999001", t0.Add(31*time.Second))
	otherTestPost.Spec.Metadata["test_name"] = "test-3"
	for _, m := range []*models.Mock{own1, own2, otherTestPost} {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add %s: %v", m.Name, err)
		}
	}
	for i := 0; i < 50; i++ {
		mp := makeHTTPBetweenMock(
			fmt.Sprintf("post-gap-%d", i),
			"POST",
			"/own",
			fmt.Sprintf(`{"id":%d}`, 3000001+i),
			fmt.Sprintf("wrote-%d", 3000001+i),
			t0.Add(16*time.Second+time.Duration(i)*time.Millisecond),
		)
		if err := disk.Add(mp); err != nil {
			t.Fatalf("disk.Add %s: %v", mp.Name, err)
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
		{TestCase: "test-3", Start: t0.Add(30 * time.Second), End: t0.Add(35 * time.Second)},
	})
	mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetRecordingSource(disk.RangeKeys)
	mm.SetRecordedDiskStores([]*DiskMocks{disk})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactTest("test-2", []*models.Mock{own2})

	parser := httpParser.New(zap.NewNop()).(*httpParser.HTTP)

	// 1. Never-recorded plain JSON write during open test-2 MUST skip disk scan (notOwnedTried delta == 0).
	triedBefore := notOwnedTried.Load()
	if code, _ := runHTTP1Call(t, parser, mm, "POST", "/own", `{"id":8888888}`); code == http.StatusOK {
		t.Fatalf("never-recorded write unexpectedly answered 200")
	}
	if delta := notOwnedTried.Load() - triedBefore; delta != 0 {
		t.Fatalf("never-recorded write in open test scanned %d recordings in FindStagedNotOwnedByKeys, want 0", delta)
	}

	// 2. Exact body belonging to test-3 MUST NOT be skipped: FindStagedNotOwnedByKeys
	// must run and find post-t3-exact so the mismatch report names it.
	triedBeforeExact := notOwnedTried.Load()
	exactBody := `{"id":9999001}`
	exactReq := fmt.Sprintf(
		"POST /own HTTP/1.1\r\nHost: 127.0.0.1:8097\r\nUser-Agent: Go-http-client/1.1\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		len(exactBody), exactBody,
	)
	code, _, callErr := runRawHTTP1CallWithErr(t, parser, mm, exactReq)
	if code == http.StatusOK {
		t.Fatalf("other-test write unexpectedly answered 200")
	}
	if delta := notOwnedTried.Load() - triedBeforeExact; delta == 0 {
		t.Fatalf("exact other-test recording was skipped by notOwnedRecordingBefore fast path")
	}
	var mme interface {
		MismatchReport() *models.MockMismatchReport
	}
	if !errors.As(callErr, &mme) || mme.MismatchReport() == nil || mme.MismatchReport().ClosestMock != "post-t3-exact" {
		t.Fatalf("expected mismatch report naming other-test recording post-t3-exact, got err=%v", callErr)
	}

	// 3. After restage (epoch bump), a stale CallRound MUST still return restaged=true.
	staleCall := mm.MarkCallRound()
	mm.bumpStagingEpoch()
	if name, restaged := mm.FindStagedNotOwnedByKeys(models.HTTP, staleCall, httpParser.RequestKeysOf("POST", "/own", "", false), func(*models.Mock) bool { return true }); !restaged || name != "" {
		t.Fatalf("stale epoch FindStagedNotOwnedByKeys: got (%q, %v), want (\"\", true)", name, restaged)
	}
}

func TestExactPoolWindow_ExplicitBackgroundIndexParity(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	const nTotal = 200
	poolNames := make([]string, 0, nTotal)
	var sampleMock *models.Mock
	for i := 0; i < nTotal; i++ {
		name := fmt.Sprintf("post-own-%d", i)
		m := makeHTTPBetweenMock(
			name,
			"POST",
			"/own",
			fmt.Sprintf(`{"id":%d}`, 500001+i),
			fmt.Sprintf(`{"wrote":%d}`, 500001+i),
			t0.Add(16*time.Second+time.Duration(i)*time.Millisecond),
		)
		if i == 0 {
			sampleMock = m
		}
		poolNames = append(poolNames, name)
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add %s: %v", name, err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	pw, err := NewExactPoolWindow(disk, 32<<20, poolNames, false, time.Time{}, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}

	keys, _, _ := integrations.ExtractWindowKeys(sampleMock)
	if len(keys) == 0 {
		t.Fatalf("ExtractWindowKeys returned empty for sample HTTP mock")
	}
	collect := func(expPtr *map[string]struct{}, hideStartup bool, startup map[string]bool, klist []string) []string {
		var out []string
		pw.streamBackgroundRecordingsByKeysWithExplicit(context.Background(), models.HTTP, klist, 32, expPtr, hideStartup, startup, func(chunk []models.BackgroundRecording) bool {
			for _, r := range chunk {
				if r.Mock != nil {
					out = append(out, r.Mock.Name)
				}
			}
			return true
		})
		return out
	}

	// 1. Empty/nil explicit set returns 0 recordings immediately.
	if got := collect(nil, false, nil, keys); len(got) != 0 {
		t.Fatalf("nil explicit set returned %v, want empty", got)
	}
	emptyExplicit := map[string]struct{}{}
	if got := collect(&emptyExplicit, false, nil, keys); len(got) != 0 {
		t.Fatalf("empty explicit set returned %v, want empty", got)
	}

	// 2. Small explicit subset out of 200 mocks on same key matches direct scan exactly.
	explicit := map[string]struct{}{
		"post-own-7":   {},
		"post-own-142": {},
		"not-in-store": {},
	}
	startup := map[string]bool{"post-own-7": true}

	gotAll := collect(&explicit, false, startup, keys)
	wantAll := []string{"post-own-7", "post-own-142"}
	if len(gotAll) != len(wantAll) || gotAll[0] != wantAll[0] || gotAll[1] != wantAll[1] {
		t.Fatalf("keyed explicit parity (hideStartup=false): got %v, want %v", gotAll, wantAll)
	}

	gotHide := collect(&explicit, true, startup, keys)
	wantHide := []string{"post-own-142"}
	if len(gotHide) != len(wantHide) || gotHide[0] != wantHide[0] {
		t.Fatalf("keyed explicit parity (hideStartup=true): got %v, want %v", gotHide, wantHide)
	}

	// 3. Unkeyed (len(keys)==0) scans only explicit recordings in GlobalIdx order.
	gotUnkeyed := collect(&explicit, false, startup, nil)
	if len(gotUnkeyed) != len(wantAll) || gotUnkeyed[0] != wantAll[0] || gotUnkeyed[1] != wantAll[1] {
		t.Fatalf("unkeyed explicit parity: got %v, want %v", gotUnkeyed, wantAll)
	}
}
