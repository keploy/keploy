package http_test

import (
	"fmt"
	"net/http"
	"os"
	"runtime"
	"runtime/pprof"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestHTTP_GapArray30k_NewRequestID_TimeAndHeapBound verifies that 1,300
// sequential HTTP/1.1 array-body calls between tests on a 30,000-recording
// cohort with a fresh request_id per call perform exactly ONE route-index build
// (never rebuilding or leaking per gap consume), retain at most the current
// epoch and one prior epoch in the cache, stay fast (median <= 5ms,
// p95 <= 10ms), and keep body-read memory bounded to <= 32 MiB across all
// callers together.
func TestHTTP_GapArray30k_NewRequestID_TimeAndHeapBound(t *testing.T) {
	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
	}

	makeMock := func(name, url, body, resp string, ts time.Time, reqNoise map[string][]string) *models.Mock {
		m := make1817Mock(name, http.MethodPost, url, body, resp, http.StatusOK, ts, "")
		// Real recorded session mocks do NOT set ConsumeReuse; first consume in
		// a gap advances gap-order in MockManager.
		m.TestModeInfo.Consume = 0
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.LifetimeDerived = true
		if len(reqNoise) > 0 {
			m.Spec.ReqBodyNoise = reqNoise
		}
		return m
	}

	setupDiskPool := func(t *testing.T, mocks []*models.Mock) (*proxy.MockManager, *atomic.Int64) {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		tc1 := makeHTTPWindowMock("tc1-seed", http.MethodGet, "http://127.0.0.1:8097/tc1", `{"tc":1}`, base.Add(25*time.Second))
		tc1.TestModeInfo.IsFiltered = true
		tc1.TestModeInfo.Lifetime = models.LifetimePerTest
		tc1.TestModeInfo.LifetimeDerived = true
		if err := disk.Add(tc1); err != nil {
			t.Fatal(err)
		}
		poolNames := make([]string, 0, len(mocks))
		for _, m := range mocks {
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
			poolNames = append(poolNames, m.Name)
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		pw, err := proxy.NewExactPoolWindow(disk, 1, poolNames, false, time.Time{}, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedStartupCutoff(base.Add(20 * time.Second))
		mm.SeedRecordedWindows(wins)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
		mm.SetRecordedOfKind(disk.RangeKind)

		var fullRouteScans atomic.Int64
		mm.SetRecordingSource(func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
			var visited int
			err := disk.RangeKeys(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
				visited++
				return visit(name, load)
			})
			if visited >= 100 {
				fullRouteScans.Add(1)
			}
			return err
		})
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(500*time.Second))
		mm.ServeExactWorker(poolNames)
		mm.ServeExactTest("tc-1", []*models.Mock{tc1})
		mm.CloseActiveTestWindow()
		mm.ServeExactPool("gap-1", poolNames)
		return mm, &fullRouteScans
	}

	t.Run("same_body_15k_copies_gap_1300_calls_30k", func(t *testing.T) {
		const totalRecs = 30000
		const sameCopies = 15000
		mocks := make([]*models.Mock, 0, totalRecs)
		for i := 0; i < totalRecs; i++ {
			reqID := fmt.Sprintf("679ca37c-dcf8-4c78-a3e0-%012x", i+1)
			var body, resp string
			var noise map[string][]string
			if i < sameCopies {
				body = fmt.Sprintf(`{"request_id":%q,"filters":[{"field":"created_at","op":"gte","value":"2026-12-28"},{"field":"status","op":"eq","value":"open"}]}`, reqID)
				resp = "own-open"
				if i == 0 {
					noise = map[string][]string{"body.request_id": nil}
				}
			} else {
				body = fmt.Sprintf(`{"request_id":%q,"filters":[{"field":"created_at","op":"gte","value":"2026-12-28"},{"field":"status","op":"eq","value":"other-%d"}]}`, reqID, i)
				resp = fmt.Sprintf("own-other-%d", i)
			}
			var ts time.Time
			if i == 0 {
				ts = base.Add(5 * time.Second)
			} else {
				ts = base.Add(45*time.Second + time.Duration(i)*time.Millisecond)
			}
			mocks = append(mocks, makeMock(fmt.Sprintf("mock-%05d", i), "http://127.0.0.1:8097/own/find", body, resp, ts, noise))
		}
		mm, fullRouteScans := setupDiskPool(t, mocks)
		h := httpparser.New(zap.NewNop())
		httpparser.ResetHTTPArrayRouteIndexStatsForTest()

		runtime.GC()
		var msBefore runtime.MemStats
		runtime.ReadMemStats(&msBefore)

		const calls = 1300
		durs := make([]time.Duration, 0, calls)
		t0 := time.Now()
		completed := 0
		for i := 1; i <= calls; i++ {
			reqID := fmt.Sprintf("99990000-0000-4000-8000-%012x", i)
			liveBody := fmt.Sprintf(`{"request_id":%q,"filters":[{"field":"created_at","op":"gte","value":"2026-12-29"},{"field":"status","op":"eq","value":"open"}]}`, reqID)
			c0 := time.Now()
			code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own/find", liveBody)
			durs = append(durs, time.Since(c0))
			completed++
			if code != http.StatusOK || strings.TrimSpace(body) != "own-open" {
				t.Fatalf("call %d want 200 own-open, got %d %q", i, code, body)
			}
			if i >= 30 && fullRouteScans.Load() > 25 {
				break
			}
		}
		wall := time.Since(t0)

		runtime.GC()
		if profPath := os.Getenv("KEPLOY_TEST_HEAP_PROF"); profPath != "" {
			if f, err := os.Create(profPath); err == nil {
				_ = pprof.WriteHeapProfile(f)
				_ = f.Close()
			}
		}
		var msAfter runtime.MemStats
		runtime.ReadMemStats(&msAfter)
		var deltaBytes int64
		if msAfter.HeapAlloc > msBefore.HeapAlloc {
			deltaBytes = int64(msAfter.HeapAlloc - msBefore.HeapAlloc)
		}

		steady := append([]time.Duration(nil), durs[1:]...)
		sort.Slice(steady, func(i, j int) bool { return steady[i] < steady[j] })
		med := steady[len(steady)/2]
		p95 := steady[(len(steady)*95)/100]
		maxD := steady[len(steady)-1]
		scans := fullRouteScans.Load()
		builds, hits, misses := httpparser.HTTPArrayRouteIndexStatsForTest()
		cacheEntries := httpparser.HTTPArrayRouteIndexCacheLenForTest(mm)
		t.Logf("[30k gap 15k-same completed=%d/%d] builds=%d hits=%d misses=%d cacheEntries=%d fullRouteScans=%d first=%v wall=%v med=%v p95=%v max=%v heapBefore=%.2fMiB heapAfter=%.2fMiB delta=%.2fMiB",
			completed, calls, builds, hits, misses, cacheEntries, scans, durs[0], wall, med, p95, maxD,
			float64(msBefore.HeapAlloc)/(1<<20), float64(msAfter.HeapAlloc)/(1<<20), float64(deltaBytes)/(1<<20))

		if completed != calls {
			t.Errorf("aborted early at %d/%d calls (builds=%d, fullRouteScans=%d, want 1)", completed, calls, builds, scans)
		}
		if builds != 1 || scans != 1 {
			t.Errorf("want exactly 1 route index build and 1 full-route scan across %d calls, got builds=%d fullRouteScans=%d", calls, builds, scans)
		}
		if cacheEntries != 1 {
			t.Errorf("want 1 entry in route index cache after %d calls, got %d", calls, cacheEntries)
		}
		if med > 5*time.Millisecond {
			t.Errorf("30k gap steady median %v exceeded 5ms bar (p95=%v, wall=%v)", med, p95, wall)
		}
		if p95 > 10*time.Millisecond {
			t.Errorf("30k gap steady p95 %v exceeded 10ms bar (med=%v, wall=%v)", p95, med, wall)
		}
		if deltaBytes > 32<<20 {
			t.Errorf("30k gap live heap delta %.2f MiB exceeded 32 MiB bound across %d calls",
				float64(deltaBytes)/(1<<20), completed)
		}
	})

	t.Run("distinct_5000_customers_gap_1300_calls_30k", func(t *testing.T) {
		const numCustomers = 5000
		const copiesPerCust = 6
		mocks := make([]*models.Mock, 0, numCustomers*copiesPerCust)
		idx := 0
		for c := 0; c < numCustomers; c++ {
			for k := 0; k < copiesPerCust; k++ {
				reqID := fmt.Sprintf("779ca37c-dcf8-4c78-a3e0-%012x", idx+1)
				body := fmt.Sprintf(`{"request_id":%q,"customer":"cust-%04d","filters":[{"field":"created_at","op":"gte","value":"2026-12-28"},{"field":"status","op":"eq","value":"open"}]}`, reqID, c)
				resp := fmt.Sprintf("row-cust-%04d", c)
				ts := base.Add(45*time.Second + time.Duration(idx)*time.Millisecond)
				mocks = append(mocks, makeMock(fmt.Sprintf("cust-%05d", idx), "http://127.0.0.1:8097/own/find", body, resp, ts, nil))
				idx++
			}
		}
		mm, fullRouteScans := setupDiskPool(t, mocks)
		h := httpparser.New(zap.NewNop())
		httpparser.ResetHTTPArrayRouteIndexStatsForTest()

		runtime.GC()
		var msBefore runtime.MemStats
		runtime.ReadMemStats(&msBefore)

		const calls = 1300
		durs := make([]time.Duration, 0, calls)
		completed := 0
		for i := 1; i <= calls; i++ {
			c := (i * 73) % numCustomers
			reqID := fmt.Sprintf("88880000-0000-4000-8000-%012x", i)
			liveBody := fmt.Sprintf(`{"request_id":%q,"customer":"cust-%04d","filters":[{"field":"created_at","op":"gte","value":"2026-12-29"},{"field":"status","op":"eq","value":"open"}]}`, reqID, c)
			want := fmt.Sprintf("row-cust-%04d", c)
			c0 := time.Now()
			code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own/find", liveBody)
			durs = append(durs, time.Since(c0))
			completed++
			if code != http.StatusOK || strings.TrimSpace(body) != want {
				t.Fatalf("call %d (cust-%04d) want 200 %q, got %d %q", i, c, want, code, body)
			}
			if i >= 25 && fullRouteScans.Load() > 20 {
				break
			}
		}

		runtime.GC()
		var msAfter runtime.MemStats
		runtime.ReadMemStats(&msAfter)
		var deltaBytes int64
		if msAfter.HeapAlloc > msBefore.HeapAlloc {
			deltaBytes = int64(msAfter.HeapAlloc - msBefore.HeapAlloc)
		}
		steady := append([]time.Duration(nil), durs[1:]...)
		sort.Slice(steady, func(i, j int) bool { return steady[i] < steady[j] })
		med := steady[len(steady)/2]
		p95 := steady[(len(steady)*95)/100]
		scans := fullRouteScans.Load()
		builds, hits, misses := httpparser.HTTPArrayRouteIndexStatsForTest()
		cacheEntries := httpparser.HTTPArrayRouteIndexCacheLenForTest(mm)
		t.Logf("[30k gap 5000-customers completed=%d/%d] builds=%d hits=%d misses=%d cacheEntries=%d fullRouteScans=%d first=%v med=%v p95=%v heapBefore=%.2fMiB heapAfter=%.2fMiB delta=%.2fMiB",
			completed, calls, builds, hits, misses, cacheEntries, scans, durs[0], med, p95,
			float64(msBefore.HeapAlloc)/(1<<20), float64(msAfter.HeapAlloc)/(1<<20), float64(deltaBytes)/(1<<20))

		if completed != calls {
			t.Errorf("aborted early at %d/%d calls (builds=%d, fullRouteScans=%d, want 1)", completed, calls, builds, scans)
		}
		if builds != 1 || scans != 1 {
			t.Errorf("5000-customer want 1 build and 1 full-route scan across %d calls, got builds=%d fullRouteScans=%d", calls, builds, scans)
		}
		if cacheEntries != 1 {
			t.Errorf("5000-customer want 1 entry in route index cache after %d calls, got %d", calls, cacheEntries)
		}
		if med > 5*time.Millisecond {
			t.Errorf("5000-customer 30k gap median %v exceeded 5ms bar (p95=%v)", med, p95)
		}
		if p95 > 10*time.Millisecond {
			t.Errorf("5000-customer 30k gap p95 %v exceeded 10ms bar (med=%v)", p95, med)
		}
		if deltaBytes > 32<<20 {
			t.Errorf("5000-customer 30k gap live heap delta %.2f MiB exceeded 32 MiB bound", float64(deltaBytes)/(1<<20))
		}
	})

	t.Run("evicts_old_epochs_keeps_at_most_current_and_one_before", func(t *testing.T) {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		for ep := uint64(1); ep <= 6; ep++ {
			n := httpparser.PruneHTTPArrayRouteIndexCacheForTest(mm, "/own/find", ep)
			if n > 2 {
				t.Fatalf("after structural epoch %d want <= 2 cache entries (current + 1 prior), got %d", ep, n)
			}
		}
		if got := httpparser.HTTPArrayRouteIndexCacheLenForTest(mm); got != 2 {
			t.Fatalf("want exactly 2 retained epochs (current + 1 prior), got %d", got)
		}
	})

	t.Run("large_bodies_over_32mib_bounded_chunk_concurrent", func(t *testing.T) {
		// 4,200 recordings (>4096 off-heap threshold) x ~10 KiB body = ~42 MiB total (>32 MiB).
		const totalRecs = 4200
		pad := strings.Repeat("p", 10*1024)
		mocks := make([]*models.Mock, 0, totalRecs)
		for i := 0; i < totalRecs; i++ {
			reqID := fmt.Sprintf("559ca37c-dcf8-4c78-a3e0-%012x", i+1)
			body := fmt.Sprintf(`{"request_id":%q,"cust":"big-%04d","blob":%q,"filters":[{"field":"created_at","op":"gte","value":"2026-12-28"},{"field":"status","op":"eq","value":"open"}]}`, reqID, i, pad)
			resp := fmt.Sprintf("big-ans-%04d", i)
			ts := base.Add(45*time.Second + time.Duration(i)*time.Millisecond)
			mocks = append(mocks, makeMock(fmt.Sprintf("big-%04d", i), "http://127.0.0.1:8097/own/bulk", body, resp, ts, nil))
		}
		mm, fullRouteScans := setupDiskPool(t, mocks)
		h := httpparser.New(zap.NewNop())
		httpparser.ResetHTTPArrayRouteIndexStatsForTest()
		httpparser.ResetHTTPFallbackBodyBudgetPeakForTest()

		runtime.GC()
		var msBefore runtime.MemStats
		runtime.ReadMemStats(&msBefore)

		const callers = 16
		var okN atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < callers; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				target := (i * 197) % totalRecs
				reqID := fmt.Sprintf("559ca37c-dcf8-4c78-a3e0-ff000000%04x", i+1)
				liveBody := fmt.Sprintf(`{"request_id":%q,"cust":"big-%04d","blob":%q,"filters":[{"field":"created_at","op":"gte","value":"2026-12-29"},{"field":"status","op":"eq","value":"open"}]}`, reqID, target, pad)
				want := fmt.Sprintf("big-ans-%04d", target)
				code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own/bulk", liveBody)
				if code == http.StatusOK && strings.TrimSpace(body) == want {
					okN.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()

		runtime.GC()
		var msAfter runtime.MemStats
		runtime.ReadMemStats(&msAfter)
		var deltaBytes int64
		if msAfter.HeapAlloc > msBefore.HeapAlloc {
			deltaBytes = int64(msAfter.HeapAlloc - msBefore.HeapAlloc)
		}
		builds, hits, misses := httpparser.HTTPArrayRouteIndexStatsForTest()
		inUse, peakBudget := httpparser.HTTPFallbackBodyBudgetStatsForTest()
		t.Logf("[42MiB off-heap cohort %dc] ok=%d/%d builds=%d hits=%d misses=%d fullRouteScans=%d budgetInUse=%d budgetPeak=%.2fMiB heapBefore=%.2fMiB heapAfter=%.2fMiB delta=%.2fMiB",
			callers, okN.Load(), callers, builds, hits, misses, fullRouteScans.Load(), inUse, float64(peakBudget)/(1<<20),
			float64(msBefore.HeapAlloc)/(1<<20), float64(msAfter.HeapAlloc)/(1<<20), float64(deltaBytes)/(1<<20))
		if okN.Load() != callers {
			t.Fatalf("large-body concurrent want %d/%d, got %d/%d", callers, callers, okN.Load(), callers)
		}
		if builds != 1 {
			t.Errorf("large-body concurrent want 1 singleflight build across %d callers, got %d", callers, builds)
		}
		if inUse != 0 {
			t.Errorf("fallback body budget leaked %d bytes after completion", inUse)
		}
		if peakBudget <= 0 || peakBudget > 32<<20 {
			t.Errorf("fallback body budget peak %.2f MiB want in (0, 32 MiB]", float64(peakBudget)/(1<<20))
		}
		if deltaBytes > 32<<20 {
			t.Errorf("large-body live heap delta %.2f MiB exceeded 32 MiB cap", float64(deltaBytes)/(1<<20))
		}
	})
}
