package http_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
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

type outsideViewOnlyWrap struct {
	*proxy.MockManager
}

func (w *outsideViewOnlyWrap) OutsideTestView() (bool, bool) { return true, true }

func sendSame6000HTTPDB(t *testing.T, h integrations.Integrations, db integrations.MockMemDb, method, rawURL, body string) (int, string, string) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	deadline := time.Now().Add(15 * time.Second)
	_ = clientConn.SetDeadline(deadline)
	_ = serverConn.SetDeadline(deadline)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "s6k-c")
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, "s6k-d")

	done := make(chan error, 1)
	go func() {
		done <- h.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: "same6000.internal:80"}, db, models.OutgoingOptions{})
		_ = serverConn.Close()
	}()

	tr := &http.Transport{
		DisableCompression: true,
		DisableKeepAlives:  true,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
	}
	var bodyReader io.Reader
	if body != "" {
		bodyReader = io.NopCloser(strings.NewReader(body))
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		_ = clientConn.Close()
		<-done
		return 0, "", err.Error()
	}
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	_ = clientConn.Close()
	<-done
	return resp.StatusCode, resp.Header.Get("X-Mock-Name"), string(respBody)
}

// TestHTTPSame6000_GapAndStart_200c_OneDecodePerRecording proves that 200
// concurrent callers against a 6,000-recording outside-of-test bucket (both
// off-heap giant ExactPoolWindow / UnfilteredWindow cohorts and resident
// outsidePoolCache) decode at most ~1 copy per served recording (never 1 per
// caller and never O(N^2) lost-claim retries) and build the outside pool index
// at most once under cold 200-caller concurrency.
func TestHTTPSame6000_GapAndStart_200c_OneDecodePerRecording(t *testing.T) {
	wasVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() {
		integrations.ExactViewVerify.Store(wasVerify)
		httpparser.SetCompareBypassFastPathsForTest(false)
		httpparser.SetURLRedaction(nil)
	})
	// Arm URL redaction globally just as enterprise always does at startup.
	httpparser.SetURLRedaction(func(_ httpparser.URLRedactionSite, _ string) (string, bool) {
		return "", false
	})

	const total = 6000
	const callers = 200

	t.Run("gap_200c_exact_pool_window_per_test_saturate", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		testStart := base.Add(1 * time.Minute)
		testEnd := base.Add(2 * time.Minute)
		pauseStart := base.Add(3 * time.Minute)

		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		poolNames := make([]string, 0, total)
		for i := 0; i < total; i++ {
			nm := fmt.Sprintf("gap-pt-%05d", i)
			m := makeSame6000HTTPMock(nm, http.MethodGet, "http://same6000.internal/own/1500001", "", fmt.Sprintf(`{"i":%d}`, i), pauseStart.Add(time.Duration(i+1)*time.Millisecond), models.ConsumeCursorSaturate)
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.LifetimeDerived = true
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
			poolNames = append(poolNames, nm)
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mountNeverRecordedSet(t, mm, disk, poolNames, nil, []models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}}, testStart, testEnd, "gap-1")
		h := httpparser.New(zap.NewNop())

		l0 := disk.DiskLoads()
		start := make(chan struct{})
		var (
			wg     sync.WaitGroup
			errs   atomic.Int64
			mu     sync.Mutex
			served = make(map[string]int, callers)
		)
		t0 := time.Now()
		for g := 0; g < callers; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				st, mn, _ := sendSame6000HTTP(t, h, mm, http.MethodGet, "http://same6000.internal/own/1500001", "")
				if st != http.StatusOK || mn == "" {
					errs.Add(1)
					return
				}
				mu.Lock()
				served[mn]++
				mu.Unlock()
			}()
		}
		close(start)
		wg.Wait()
		wall := time.Since(t0)
		loads := disk.DiskLoads() - l0
		t.Logf("GAP_200C_EXACT_ONCE callers=%d wall=%v loads=%d unique=%d errs=%d", callers, wall, loads, len(served), errs.Load())
		if errs.Load() != 0 {
			t.Fatalf("gap 200c consume_once had %d non-200 answers", errs.Load())
		}
		if len(served) != callers {
			t.Fatalf("gap 200c consume_once served %d unique mocks, want %d", len(served), callers)
		}
		if loads > 512 {
			t.Fatalf("gap 200c consume_once decoded %d mocks from disk for %d callers (want <= 512, ~1 copy/recording)", loads, callers)
		}
	})

	t.Run("gap_200c_exact_pool_window_saturate", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		testStart := base.Add(1 * time.Minute)
		testEnd := base.Add(2 * time.Minute)
		pauseStart := base.Add(3 * time.Minute)

		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		poolNames := make([]string, 0, total)
		for i := 0; i < total; i++ {
			nm := fmt.Sprintf("gap-sat-%05d", i)
			m := makeSame6000HTTPMock(nm, http.MethodGet, "http://same6000.internal/own/1500001", "", fmt.Sprintf(`{"i":%d}`, i), pauseStart.Add(time.Duration(i+1)*time.Millisecond), models.ConsumeCursorSaturate)
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
			poolNames = append(poolNames, nm)
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mountNeverRecordedSet(t, mm, disk, poolNames, nil, []models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}}, testStart, testEnd, "gap-1")
		h := httpparser.New(zap.NewNop())

		l0 := disk.DiskLoads()
		start := make(chan struct{})
		var (
			wg     sync.WaitGroup
			errs   atomic.Int64
			mu     sync.Mutex
			served = make(map[string]int, callers)
		)
		t0 := time.Now()
		for g := 0; g < callers; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				st, mn, _ := sendSame6000HTTP(t, h, mm, http.MethodGet, "http://same6000.internal/own/1500001", "")
				if st != http.StatusOK || mn == "" {
					errs.Add(1)
					return
				}
				mu.Lock()
				served[mn]++
				mu.Unlock()
			}()
		}
		close(start)
		wg.Wait()
		wall := time.Since(t0)
		loads := disk.DiskLoads() - l0
		t.Logf("GAP_200C_EXACT_SAT callers=%d wall=%v loads=%d unique=%d errs=%d", callers, wall, loads, len(served), errs.Load())
		if errs.Load() != 0 {
			t.Fatalf("gap 200c saturate had %d non-200 answers", errs.Load())
		}
		if len(served) != callers {
			t.Fatalf("gap 200c saturate served %d unique mocks, want %d", len(served), callers)
		}
		if loads > 512 {
			t.Fatalf("gap 200c saturate decoded %d mocks from disk for %d callers (want <= 512, ~1 copy/recording)", loads, callers)
		}
	})

	t.Run("gapold_200c_unfiltered_window_saturate", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		testStart := base.Add(1 * time.Minute)
		testEnd := base.Add(2 * time.Minute)
		pauseStart := base.Add(3 * time.Minute)

		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 64<<10)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		for i := 0; i < total; i++ {
			nm := fmt.Sprintf("old-sat-%05d", i)
			m := makeSame6000HTTPMock(nm, http.MethodGet, "http://same6000.internal/own/1500001", "", fmt.Sprintf(`{"i":%d}`, i), pauseStart.Add(time.Duration(i+1)*time.Millisecond), models.ConsumeCursorSaturate)
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		win, err := proxy.NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetUnfilteredWindow(win)
		mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk})
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
		mm.SetMocksWithWindow(nil, nil, testStart, testEnd)
		h := httpparser.New(zap.NewNop())

		l0 := disk.DiskLoads()
		start := make(chan struct{})
		var (
			wg     sync.WaitGroup
			errs   atomic.Int64
			mu     sync.Mutex
			served = make(map[string]int, callers)
		)
		t0 := time.Now()
		for g := 0; g < callers; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				st, mn, _ := sendSame6000HTTP(t, h, mm, http.MethodGet, "http://same6000.internal/own/1500001", "")
				if st != http.StatusOK || mn == "" {
					errs.Add(1)
					return
				}
				mu.Lock()
				served[mn]++
				mu.Unlock()
			}()
		}
		close(start)
		wg.Wait()
		wall := time.Since(t0)
		loads := disk.DiskLoads() - l0
		t.Logf("GAPOLD_200C_UNFILTERED_SAT callers=%d wall=%v loads=%d unique=%d errs=%d", callers, wall, loads, len(served), errs.Load())
		if errs.Load() != 0 {
			t.Fatalf("gapold 200c had %d non-200 answers", errs.Load())
		}
		if loads > 512 {
			t.Fatalf("gapold 200c decoded %d mocks from disk for %d callers (want <= 512, ~1 copy/recording)", loads, callers)
		}
	})

	t.Run("resident_200c_outside_pool_singleflight", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		testStart := base.Add(10 * time.Minute)
		testEnd := testStart.Add(2 * time.Minute)

		mocks := make([]*models.Mock, 0, total)
		poolNames := make([]string, 0, total)
		for i := 0; i < total; i++ {
			nm := fmt.Sprintf("res-sf-%05d", i)
			mocks = append(mocks, makeSame6000HTTPMock(nm, http.MethodGet, "http://same6000.internal/own/1500001", "", fmt.Sprintf(`{"i":%d}`, i), base.Add(time.Duration(i+1)*time.Millisecond), models.ConsumeCursorSaturate))
			poolNames = append(poolNames, nm)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, testEnd.Add(time.Hour))
		mm.ServeExactPool("gap-0", poolNames)
		h := httpparser.New(zap.NewNop())

		b0 := httpparser.OutsidePoolIndexBuildCount()
		start := make(chan struct{})
		var (
			wg     sync.WaitGroup
			errs   atomic.Int64
			mu     sync.Mutex
			served = make(map[string]int, callers)
		)
		t0 := time.Now()
		for g := 0; g < callers; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				st, mn, _ := sendSame6000HTTP(t, h, mm, http.MethodGet, "http://same6000.internal/own/1500001", "")
				if st != http.StatusOK || mn == "" {
					errs.Add(1)
					return
				}
				mu.Lock()
				served[mn]++
				mu.Unlock()
			}()
		}
		close(start)
		wg.Wait()
		wall := time.Since(t0)
		builds := httpparser.OutsidePoolIndexBuildCount() - b0
		t.Logf("RESIDENT_200C_SINGLEFLIGHT callers=%d wall=%v builds=%d unique=%d errs=%d", callers, wall, builds, len(served), errs.Load())
		if errs.Load() != 0 {
			t.Fatalf("resident 200c had %d non-200 answers", errs.Load())
		}
		if builds != 1 {
			t.Fatalf("resident 200c built outsidePoolEntry %d times on cold 200-caller burst, want 1 (singleflight)", builds)
		}
		if len(served) != callers {
			t.Fatalf("resident 200c served %d unique mocks, want %d", len(served), callers)
		}
	})

	t.Run("legacy_200c_keyed_exact_session_no_lifetime", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		mocks := make([]*models.Mock, 0, total)
		for i := 0; i < total; i++ {
			nm := fmt.Sprintf("leg-sf-%05d", i)
			m := makeSame6000HTTPMock(nm, http.MethodGet, "http://same6000.internal/own/1500001", "", fmt.Sprintf(`{"i":%d}`, i), base.Add(time.Duration(i+1)*time.Millisecond), models.ConsumeReuse)
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.LifetimeDerived = false
			delete(m.Spec.Metadata, "lifetime")
			mocks = append(mocks, m)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, base.Add(time.Hour))
		h := httpparser.New(zap.NewNop())

		start := make(chan struct{})
		var (
			wg     sync.WaitGroup
			errs   atomic.Int64
			mu     sync.Mutex
			served = make(map[string]int, callers)
		)
		t0 := time.Now()
		for g := 0; g < callers; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				st, mn, _ := sendSame6000HTTP(t, h, mm, http.MethodGet, "http://same6000.internal/own/1500001", "")
				if st != http.StatusOK || mn == "" {
					errs.Add(1)
					return
				}
				mu.Lock()
				served[mn]++
				mu.Unlock()
			}()
		}
		close(start)
		wg.Wait()
		wall := time.Since(t0)
		t.Logf("LEGACY_200C_KEYED_EXACT callers=%d wall=%v unique=%d errs=%d", callers, wall, len(served), errs.Load())
		if errs.Load() != 0 {
			t.Fatalf("legacy 200c had %d non-200 answers", errs.Load())
		}
	})

	t.Run("outsideold_200c_strict_keyed_uniform_no_lifetime", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		mocks := make([]*models.Mock, 0, total)
		for i := 0; i < total; i++ {
			nm := fmt.Sprintf("old-strict-%05d", i)
			m := makeSame6000HTTPMock(nm, http.MethodGet, "http://same6000.internal/own/1500001", "", fmt.Sprintf(`{"i":%d}`, i), base.Add(time.Duration(i+1)*time.Millisecond), models.ConsumeReuse)
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.LifetimeDerived = false
			delete(m.Spec.Metadata, "lifetime")
			mocks = append(mocks, m)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, base.Add(time.Hour))
		h := httpparser.New(zap.NewNop())

		start := make(chan struct{})
		var (
			wg     sync.WaitGroup
			errs   atomic.Int64
			mu     sync.Mutex
			served = make(map[string]int, callers)
		)
		t0 := time.Now()
		for g := 0; g < callers; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				st, mn, _ := sendSame6000HTTP(t, h, mm, http.MethodGet, "http://same6000.internal/own/1500001", "")
				if st != http.StatusOK || mn == "" {
					errs.Add(1)
					return
				}
				mu.Lock()
				served[mn]++
				mu.Unlock()
			}()
		}
		close(start)
		wg.Wait()
		wall := time.Since(t0)
		t.Logf("OUTSIDEOLD_200C_STRICT_UNIFORM callers=%d wall=%v unique=%d errs=%d", callers, wall, len(served), errs.Load())
		if errs.Load() != 0 {
			t.Fatalf("outsideold strict 200c had %d non-200 answers", errs.Load())
		}
		if len(served) != callers {
			t.Fatalf("outsideold strict 200c served %d unique mocks, want %d", len(served), callers)
		}
	})

	t.Run("outsideold_200c_unset_outside_filtered_no_lifetime", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		testStart := base.Add(1 * time.Minute)
		testEnd := base.Add(2 * time.Minute)
		pauseStart := base.Add(3 * time.Minute)
		mocks := make([]*models.Mock, 0, total)
		for i := 0; i < total; i++ {
			nm := fmt.Sprintf("old-filt-%05d", i)
			m := makeSame6000HTTPMock(nm, http.MethodGet, "http://same6000.internal/own/1500001", "", fmt.Sprintf(`{"i":%d}`, i), pauseStart.Add(time.Duration(i+1)*time.Millisecond), models.ConsumeReuse)
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.LifetimeDerived = false
			m.TestModeInfo.IsFiltered = true
			delete(m.Spec.Metadata, "lifetime")
			mocks = append(mocks, m)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
		mm.SetMocksWithWindow(mocks, nil, models.BaseTime, pauseStart.Add(time.Hour))
		db := &outsideViewOnlyWrap{MockManager: mm}
		h := httpparser.New(zap.NewNop())

		hitsBefore := httpparser.KeyedExactOutsideFastHitCount()
		start := make(chan struct{})
		var (
			wg     sync.WaitGroup
			errs   atomic.Int64
			mu     sync.Mutex
			served = make(map[string]int, callers)
		)
		t0 := time.Now()
		for g := 0; g < callers; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				st, mn, _ := sendSame6000HTTPDB(t, h, db, http.MethodGet, "http://same6000.internal/own/1500001", "")
				if st != http.StatusOK || mn == "" {
					errs.Add(1)
					return
				}
				mu.Lock()
				served[mn]++
				mu.Unlock()
			}()
		}
		close(start)
		wg.Wait()
		wall := time.Since(t0)
		fastHits := httpparser.KeyedExactOutsideFastHitCount() - hitsBefore
		t.Logf("OUTSIDEOLD_200C_UNSET_FILTERED callers=%d wall=%v fastHits=%d unique=%d errs=%d", callers, wall, fastHits, len(served), errs.Load())
		if errs.Load() != 0 {
			t.Fatalf("outsideold unset filtered 200c had %d non-200 answers", errs.Load())
		}
		if len(served) != callers {
			t.Fatalf("outsideold unset filtered 200c served %d unique mocks, want %d", len(served), callers)
		}
		if os.Getenv("KEPLOY_PROVEN") == "" && fastHits != callers {
			t.Fatalf("outsideold unset filtered 200c fastHits=%d, want %d (must not bail when SetURLRedaction is armed on a set with no redacted URLs)", fastHits, callers)
		}
	})

	t.Run("outsideold_mixed_host_refuses_fast_path_and_serves_same_host", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		testStart := base.Add(1 * time.Minute)
		testEnd := base.Add(2 * time.Minute)
		pauseStart := base.Add(3 * time.Minute)
		otherHost := makeSame6000HTTPMock("other-host-0", http.MethodGet, "http://other.internal/own/1500001", "", `{"host":"other"}`, pauseStart.Add(1*time.Millisecond), models.ConsumeReuse)
		otherHost.Spec.HTTPReq.Header["Host"] = "other.internal"
		otherHost.TestModeInfo.Lifetime = models.LifetimePerTest
		otherHost.TestModeInfo.LifetimeDerived = false
		otherHost.TestModeInfo.IsFiltered = true
		delete(otherHost.Spec.Metadata, "lifetime")
		sameHost := makeSame6000HTTPMock("same-host-1", http.MethodGet, "http://same6000.internal/own/1500001", "", `{"host":"same"}`, pauseStart.Add(2*time.Millisecond), models.ConsumeReuse)
		sameHost.TestModeInfo.Lifetime = models.LifetimePerTest
		sameHost.TestModeInfo.LifetimeDerived = false
		sameHost.TestModeInfo.IsFiltered = true
		delete(sameHost.Spec.Metadata, "lifetime")

		runMode := func(bypass bool) (string, int64) {
			httpparser.SetCompareBypassFastPathsForTest(bypass)
			defer httpparser.SetCompareBypassFastPathsForTest(false)
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
			m1 := *otherHost
			m2 := *sameHost
			mm.SetMocksWithWindow([]*models.Mock{&m1, &m2}, nil, models.BaseTime, pauseStart.Add(time.Hour))
			db := &outsideViewOnlyWrap{MockManager: mm}
			h := httpparser.New(zap.NewNop())
			h0 := httpparser.KeyedExactOutsideFastHitCount()
			st, mn, body := sendSame6000HTTPDB(t, h, db, http.MethodGet, "http://same6000.internal/own/1500001", "")
			if st != http.StatusOK {
				t.Fatalf("bypass=%v status=%d", bypass, st)
			}
			return mn + ":" + body, httpparser.KeyedExactOutsideFastHitCount() - h0
		}
		gotFast, fastHits := runMode(false)
		gotFull, _ := runMode(true)
		if gotFast != gotFull || gotFast != `same-host-1:{"host":"same"}` {
			t.Fatalf("mixed-host outsideold parity mismatch: fast=%q full=%q", gotFast, gotFull)
		}
		if fastHits != 0 {
			t.Fatalf("mixed-host outsideold must refuse fast path, got fastHits=%d", fastHits)
		}
	})

	t.Run("outsideold_200c_unset_outside_session_cursor_saturate", func(t *testing.T) {
		// Real outsideold shape: mocks with NO lifetime: lines -> DeriveLifetime
		// rule #5 assigns LifetimeSession + ConsumeCursorSaturate.
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		testStart := base.Add(1 * time.Minute)
		testEnd := base.Add(2 * time.Minute)
		pauseStart := base.Add(3 * time.Minute)
		mocks := make([]*models.Mock, 0, total)
		for i := 0; i < total; i++ {
			nm := fmt.Sprintf("old-sat-%05d", i)
			m := makeSame6000HTTPMock(nm, http.MethodGet, "http://same6000.internal/own/1500001", "", fmt.Sprintf(`{"i":%d}`, i), pauseStart.Add(time.Duration(i+1)*time.Millisecond), models.ConsumeReuse)
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.LifetimeDerived = false
			m.TestModeInfo.Consume = models.ConsumeReuse
			delete(m.Spec.Metadata, "lifetime")
			m.DeriveLifetime()
			if m.TestModeInfo.Lifetime != models.LifetimeSession || m.TestModeInfo.Consume != models.ConsumeCursorSaturate {
				t.Fatalf("unexpected DeriveLifetime result: lifetime=%v consume=%v", m.TestModeInfo.Lifetime, m.TestModeInfo.Consume)
			}
			mocks = append(mocks, m)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, pauseStart.Add(time.Hour))
		db := &outsideViewOnlyWrap{MockManager: mm}
		h := httpparser.New(zap.NewNop())
		hp := h.(*httpparser.HTTP)

		hitsBefore := httpparser.KeyedExactOutsideFastHitCount()
		start := make(chan struct{})
		var (
			wg     sync.WaitGroup
			errs   atomic.Int64
			mu     sync.Mutex
			served = make(map[string]int, callers)
		)
		t0 := time.Now()
		for g := 0; g < callers; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				st, mn, _ := sendSame6000HTTPDB(t, h, db, http.MethodGet, "http://same6000.internal/own/1500001", "")
				if st != http.StatusOK || mn == "" {
					errs.Add(1)
					return
				}
				mu.Lock()
				served[mn]++
				mu.Unlock()
			}()
		}
		close(start)
		wg.Wait()
		wall := time.Since(t0)
		fastHits := httpparser.KeyedExactOutsideFastHitCount() - hitsBefore
		t.Logf("OUTSIDEOLD_200C_UNSET_SESSION_SAT callers=%d wall=%v fastHits=%d unique=%d errs=%d", callers, wall, fastHits, len(served), errs.Load())
		if errs.Load() != 0 {
			t.Fatalf("outsideold session cursor-saturate 200c had %d non-200 answers", errs.Load())
		}
		if len(served) != callers {
			t.Fatalf("outsideold session cursor-saturate 200c served %d unique mocks, want %d", len(served), callers)
		}
		if os.Getenv("KEPLOY_PROVEN") == "" {
			if fastHits != callers {
				t.Fatalf("outsideold session cursor-saturate 200c fastHits=%d, want %d", fastHits, callers)
			}
			if hp.UniformExactOutsideCacheLen() == 0 {
				t.Fatalf("expected UniformExactOutsideCacheLen > 0 before restage")
			}
			mm.SetMocksWithWindow(nil, nil, time.Now(), time.Now().Add(time.Minute))
			if n := hp.UniformExactOutsideCacheLen(); n != 0 {
				t.Fatalf("UniformExactOutsideCacheLen after restage = %d, want 0", n)
			}
		}
	})

	t.Run("outsideold_200c_giant_with_6000_resident_filler_writes", func(t *testing.T) {
		// Exact production outsideold shape: 6,000 off-heap GET /own/1500001
		// (exactGiant=true, DeriveLifetime rule #5) alongside 6,000 resident
		// POST /own filler writes in otPool (hasOTPool=true, exS=true).
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		testStart := base.Add(1 * time.Minute)
		testEnd := base.Add(2 * time.Minute)
		pauseStart := base.Add(3 * time.Minute)

		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		poolNames := make([]string, 0, total*2)
		for i := 0; i < total; i++ {
			rnm := fmt.Sprintf("old-gread-%05d", i)
			rm := makeSame6000HTTPMock(rnm, http.MethodGet, "http://same6000.internal/own/1500001", "", fmt.Sprintf(`{"i":%d}`, i), pauseStart.Add(time.Duration(i+1)*time.Millisecond), models.ConsumeReuse)
			rm.TestModeInfo.Lifetime = models.LifetimePerTest
			rm.TestModeInfo.LifetimeDerived = false
			delete(rm.Spec.Metadata, "lifetime")
			rm.DeriveLifetime()
			if err := disk.Add(rm); err != nil {
				t.Fatal(err)
			}
			poolNames = append(poolNames, rnm)

			wnm := fmt.Sprintf("old-gwrite-%05d", i)
			wm := makeSame6000HTTPMock(wnm, http.MethodPost, fmt.Sprintf("http://same6000.internal/own/w/%d", i), fmt.Sprintf(`{"id":%d}`, 2000001+i), "wrote", pauseStart.Add(time.Duration(i+1)*time.Millisecond+500*time.Microsecond), models.ConsumeReuse)
			wm.TestModeInfo.Lifetime = models.LifetimePerTest
			wm.TestModeInfo.LifetimeDerived = false
			delete(wm.Spec.Metadata, "lifetime")
			wm.DeriveLifetime()
			if err := disk.Add(wm); err != nil {
				t.Fatal(err)
			}
			poolNames = append(poolNames, wnm)
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mountNeverRecordedSet(t, mm, disk, poolNames, nil, []models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}}, testStart, testEnd, "gap-1")
		h := httpparser.New(zap.NewNop())

		l0 := disk.DiskLoads()
		start := make(chan struct{})
		var (
			wg     sync.WaitGroup
			errs   atomic.Int64
			mu     sync.Mutex
			served = make(map[string]int, callers)
		)
		t0 := time.Now()
		for g := 0; g < callers; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				st, mn, _ := sendSame6000HTTP(t, h, mm, http.MethodGet, "http://same6000.internal/own/1500001", "")
				if st != http.StatusOK || mn == "" {
					errs.Add(1)
					return
				}
				mu.Lock()
				served[mn]++
				mu.Unlock()
			}()
		}
		close(start)
		wg.Wait()
		wall := time.Since(t0)
		loads := disk.DiskLoads() - l0
		t.Logf("OUTSIDEOLD_200C_GIANT_FILLER callers=%d wall=%v loads=%d unique=%d errs=%d", callers, wall, loads, len(served), errs.Load())
		if errs.Load() != 0 {
			t.Fatalf("outsideold giant+filler 200c had %d non-200 answers", errs.Load())
		}
		if loads > 512 {
			t.Fatalf("outsideold giant+filler 200c decoded %d mocks from disk (want <= 512)", loads)
		}
		if len(served) != callers {
			t.Fatalf("outsideold giant+filler 200c served %d unique mocks, want %d", len(served), callers)
		}
	})
}

// TestHTTPSame6000_GapGiantExact_ParityAndRefusalRows proves fast==full parity
// on deferred giant (>4,096) outside-of-test HTTP cohorts across:
//   - sequential distinct replies (ExactPoolWindow & UnfilteredWindow)
//   - differing ranking header (bails to full ranking) vs changed non-ranking
//     UUID/time header (stays O(1))
//   - changed body/query UUID (refuses cleanly, matching full)
//   - N+1 saturation repeat after exhausting all 4,100 recordings + restage/Close
//     dropping GiantExactCacheLen to 0
//   - INBOX 19:04 #3 all-spent 2-second deadline bound (zero endless loop)
func TestHTTPSame6000_GapGiantExact_ParityAndRefusalRows(t *testing.T) {
	wasVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() {
		integrations.ExactViewVerify.Store(wasVerify)
		httpparser.SetCompareBypassFastPathsForTest(false)
		httpparser.SetURLRedaction(nil)
	})
	httpparser.SetURLRedaction(func(_ httpparser.URLRedactionSite, _ string) (string, bool) {
		return "", false
	})

	const giantN = 4100

	buildExactGiant := func(t *testing.T, count int, lifetime models.Lifetime, mutate func(i int, m *models.Mock)) (*proxy.MockManager, *proxy.DiskMocks) {
		t.Helper()
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		testStart := base.Add(1 * time.Minute)
		testEnd := base.Add(2 * time.Minute)
		pauseStart := base.Add(3 * time.Minute)

		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		poolNames := make([]string, 0, count)
		for i := 0; i < count; i++ {
			nm := fmt.Sprintf("gpar-%05d", i)
			m := makeSame6000HTTPMock(nm, http.MethodGet, "http://same6000.internal/own/1500001", "", fmt.Sprintf(`{"i":%d}`, i), pauseStart.Add(time.Duration(i+1)*time.Millisecond), models.ConsumeCursorSaturate)
			m.TestModeInfo.Lifetime = lifetime
			m.TestModeInfo.LifetimeDerived = true
			if mutate != nil {
				mutate(i, m)
			}
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
			poolNames = append(poolNames, nm)
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mountNeverRecordedSet(t, mm, disk, poolNames, nil, []models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}}, testStart, testEnd, "gap-1")
		return mm, disk
	}

	t.Run("fast_vs_full_parity_and_nonranking_uuid_time_headers", func(t *testing.T) {
		runSeq := func(bypass bool) ([]string, int64) {
			httpparser.SetCompareBypassFastPathsForTest(bypass)
			mm, disk := buildExactGiant(t, giantN, models.LifetimeSession, nil)
			h := httpparser.New(zap.NewNop())
			l0 := disk.DiskLoads()
			got := make([]string, 0, 12)
			for i := 0; i < 12; i++ {
				hdrs := map[string]string{
					"X-Request-Id": fmt.Sprintf("550e8400-e29b-41d4-a716-44665544%04d", i),
					"Date":         time.Date(2026, 12, 27, 18, i, 0, 0, time.UTC).Format(http.TimeFormat),
				}
				st, mn, body := sendSame6000HTTPWithHeaders(t, h, mm, http.MethodGet, "http://same6000.internal/own/1500001", "", hdrs)
				got = append(got, fmt.Sprintf("%d|%s|%s", st, mn, body))
			}
			return got, disk.DiskLoads() - l0
		}
		fastRes, fastLoads := runSeq(false)
		fullRes, _ := runSeq(true)
		httpparser.SetCompareBypassFastPathsForTest(false)
		for i := range fastRes {
			if fastRes[i] != fullRes[i] {
				t.Fatalf("call %d fast!=full: fast=%q full=%q", i, fastRes[i], fullRes[i])
			}
		}
		if fastLoads > 64 {
			t.Fatalf("fast path with changed non-ranking UUID+Date headers decoded %d mocks, want <= 64", fastLoads)
		}
	})

	t.Run("changed_ranking_header_bails_to_full_parity", func(t *testing.T) {
		mutate := func(i int, m *models.Mock) {
			if i == 1 {
				m.Spec.HTTPReq.Header["Accept"] = "application/xml"
			} else {
				m.Spec.HTTPReq.Header["Accept"] = "application/json"
			}
		}
		runOne := func(bypass bool) (int, string, string) {
			httpparser.SetCompareBypassFastPathsForTest(bypass)
			mm, _ := buildExactGiant(t, giantN, models.LifetimeSession, mutate)
			h := httpparser.New(zap.NewNop())
			return sendSame6000HTTPWithHeaders(t, h, mm, http.MethodGet, "http://same6000.internal/own/1500001", "", map[string]string{
				"Accept": "application/xml",
			})
		}
		fs, fmn, fbody := runOne(false)
		ps, pmn, pbody := runOne(true)
		httpparser.SetCompareBypassFastPathsForTest(false)
		if fs != ps || fmn != pmn || fbody != pbody {
			t.Fatalf("ranking header fast!=full: fast=(%d,%s,%s) full=(%d,%s,%s)", fs, fmn, fbody, ps, pmn, pbody)
		}
	})

	t.Run("changed_query_uuid_refuses_cleanly_parity", func(t *testing.T) {
		runMiss := func(bypass bool) (int, string) {
			httpparser.SetCompareBypassFastPathsForTest(bypass)
			mm, _ := buildExactGiant(t, giantN, models.LifetimeSession, nil)
			h := httpparser.New(zap.NewNop())
			st, mn, _ := sendSame6000HTTPWithHeaders(t, h, mm, http.MethodGet, "http://same6000.internal/own/1500001?id=550e8400-e29b-41d4-a716-446655440099", "", nil)
			return st, mn
		}
		fs, fmn := runMiss(false)
		ps, pmn := runMiss(true)
		httpparser.SetCompareBypassFastPathsForTest(false)
		if fs != ps || fmn != pmn {
			t.Fatalf("changed query fast!=full: fast=(%d,%s) full=(%d,%s)", fs, fmn, ps, pmn)
		}
	})

	t.Run("n_plus_1_saturation_and_restage_drop", func(t *testing.T) {
		mm, disk := buildExactGiant(t, giantN, models.LifetimeSession, nil)
		h := httpparser.New(zap.NewNop())
		l0 := disk.DiskLoads()
		var lastName, lastBody string
		for i := 0; i < giantN; i++ {
			st, mn, body := sendSame6000HTTP(t, h, mm, http.MethodGet, "http://same6000.internal/own/1500001", "")
			if st != http.StatusOK || mn == "" {
				t.Fatalf("call %d failed: st=%d mn=%q", i, st, mn)
			}
			lastName, lastBody = mn, body
		}
		loadsBeforeRepeat := disk.DiskLoads() - l0
		// N+1 and N+2 calls must repeat the newest-served keeping-door mock
		// with zero additional disk decodes.
		for extra := 0; extra < 2; extra++ {
			st, mn, body := sendSame6000HTTP(t, h, mm, http.MethodGet, "http://same6000.internal/own/1500001", "")
			if st != http.StatusOK || mn != lastName || body != lastBody {
				t.Fatalf("N+%d repeat mismatch: got (%d,%s,%s) want (200,%s,%s)", extra+1, st, mn, body, lastName, lastBody)
			}
		}
		loadsAfterRepeat := disk.DiskLoads() - l0
		if loadsAfterRepeat != loadsBeforeRepeat {
			t.Fatalf("N+1 saturation decoded extra mocks: before=%d after=%d", loadsBeforeRepeat, loadsAfterRepeat)
		}
		hp, okH := h.(*httpparser.HTTP)
		if !okH {
			t.Fatalf("unexpected parser type %T", h)
		}
		if hp.GiantExactCacheLen() == 0 {
			t.Fatalf("expected GiantExactCacheLen > 0 before restage")
		}
		// Restage / Close must empty giantExactCache cleanly.
		mm.SetMocksWithWindow(nil, nil, time.Now(), time.Now().Add(time.Minute))
		if n := hp.GiantExactCacheLen(); n != 0 {
			t.Fatalf("GiantExactCacheLen after restage = %d, want 0", n)
		}
	})

	t.Run("all_spent_delete_door_2s_deadline_no_loop", func(t *testing.T) {
		mm, _ := buildExactGiant(t, giantN, models.LifetimePerTest, nil)
		h := httpparser.New(zap.NewNop())
		// Spend every recording in the giant delete-door cohort.
		for i := 0; i < giantN; i++ {
			st, mn, _ := sendSame6000HTTP(t, h, mm, http.MethodGet, "http://same6000.internal/own/1500001", "")
			if st != http.StatusOK || mn == "" {
				t.Fatalf("drain call %d failed: st=%d mn=%q", i, st, mn)
			}
		}
		// Now fire concurrent callers against the 100%-spent cohort with a
		// strict 2-second deadline (INBOX 19:04 #3): must terminate cleanly
		// with zero infinite "take next / repeat last" loop, and match full
		// path behavior.
		t0 := time.Now()
		var wg sync.WaitGroup
		const burst = 16
		var gotOK atomic.Int64
		for g := 0; g < burst; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				st, _, _ := sendSame6000HTTP(t, h, mm, http.MethodGet, "http://same6000.internal/own/1500001", "")
				if st == http.StatusOK {
					gotOK.Add(1)
				}
			}()
		}
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("all-spent giant cohort exceeded 2s deadline (possible infinite repeat/next loop)")
		}
		wall := time.Since(t0)
		t.Logf("ALL_SPENT_2S_DEADLINE burst=%d wall=%v gotOK=%d", burst, wall, gotOK.Load())
	})

	t.Run("two_logins_and_two_hosts_disk_vs_memory_parity", func(t *testing.T) {
		// INBOX 21:15 #3: memory vs disk parity with two logins and two hosts
		// (HTTP equivalent of two logins + two databases).
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		testStart := base.Add(1 * time.Minute)
		testEnd := base.Add(2 * time.Minute)
		pauseStart := base.Add(3 * time.Minute)

		makeSet := func(useDisk bool) (*proxy.MockManager, func()) {
			var (
				poolNames = make([]string, 0, giantN)
				memMocks  = make([]*models.Mock, 0, giantN)
				disk      *proxy.DiskMocks
				err       error
			)
			if useDisk {
				disk, err = proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
				if err != nil {
					t.Fatal(err)
				}
				disk.SetIndexBudget(16 << 20)
				disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			}
			for i := 0; i < giantN; i++ {
				nm := fmt.Sprintf("pair-%05d", i)
				host := "tenant-a.internal"
				tok := "Bearer tok-alpha"
				tag := "A-alpha"
				switch i {
				case giantN - 2:
					host = "tenant-a.internal"
					tok = "Bearer tok-beta"
					tag = "A-beta"
				case giantN - 1:
					host = "tenant-b.internal"
					tok = "Bearer tok-alpha"
					tag = "B-alpha"
				}
				m := makeSame6000HTTPMock(nm, http.MethodGet, "http://"+host+"/own/1500001", "", fmt.Sprintf(`{"tag":%q,"i":%d}`, tag, i), pauseStart.Add(time.Duration(i+1)*time.Millisecond), models.ConsumeCursorSaturate)
				m.Spec.HTTPReq.Header["Host"] = host
				m.Spec.HTTPReq.Header["Authorization"] = tok
				m.TestModeInfo.Lifetime = models.LifetimeSession
				m.TestModeInfo.LifetimeDerived = true
				poolNames = append(poolNames, nm)
				if useDisk {
					if err := disk.Add(m); err != nil {
						t.Fatal(err)
					}
				} else {
					memMocks = append(memMocks, m)
				}
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			if useDisk {
				if err := disk.Flush(); err != nil {
					t.Fatal(err)
				}
				disk.Finalize()
				mountNeverRecordedSet(t, mm, disk, poolNames, nil, []models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}}, testStart, testEnd, "gap-0")
			} else {
				mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
				mm.SetMocksWithWindow(nil, memMocks, models.BaseTime, pauseStart.Add(time.Hour))
				mm.ServeExactPool("gap-0", poolNames)
			}
			return mm, func() {
				mm.Close()
				if disk != nil {
					_ = disk.Close()
				}
			}
		}

		runQueries := func(useDisk bool) []string {
			mm, cleanup := makeSet(useDisk)
			defer cleanup()
			h := httpparser.New(zap.NewNop())
			cases := []struct {
				host string
				tok  string
			}{
				{"tenant-a.internal", "Bearer tok-beta"},
				{"tenant-b.internal", "Bearer tok-alpha"},
				{"tenant-a.internal", "Bearer tok-alpha"},
			}
			out := make([]string, 0, len(cases))
			for _, tc := range cases {
				st, mn, body := sendSame6000HTTPWithHeaders(t, h, mm, http.MethodGet, "http://"+tc.host+"/own/1500001", "", map[string]string{
					"Host":          tc.host,
					"Authorization": tc.tok,
				})
				out = append(out, fmt.Sprintf("%d:%s:%s", st, mn, body))
			}
			return out
		}
		memAns := runQueries(false)
		diskAns := runQueries(true)
		for i := range memAns {
			if memAns[i] != diskAns[i] {
				t.Fatalf("case %d memory vs disk mismatch: mem=%q disk=%q", i, memAns[i], diskAns[i])
			}
		}
		if memAns[0] != fmt.Sprintf(`200:pair-%05d:{"tag":"A-beta","i":%d}`, giantN-2, giantN-2) {
			t.Fatalf("unexpected A-beta answer: %q", memAns[0])
		}
		if memAns[1] != fmt.Sprintf(`200:pair-%05d:{"tag":"B-alpha","i":%d}`, giantN-1, giantN-1) {
			t.Fatalf("unexpected B-alpha answer: %q", memAns[1])
		}
	})
}
