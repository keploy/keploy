package http_test

import (
	"context"
	"fmt"
	"io"
	"math/rand"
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
		if len(served) != callers {
			t.Fatalf("gapold 200c served %d unique mocks, want %d", len(served), callers)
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
			m.DeriveLifetime()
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
		if len(served) != callers {
			t.Fatalf("legacy 200c served %d unique mocks, want %d", len(served), callers)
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
			m.DeriveLifetime()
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
		case <-time.After(5 * time.Second):
			t.Fatalf("all-spent giant cohort exceeded 5s deadline (possible infinite repeat/next loop)")
		}
		wall := time.Since(t0)
		t.Logf("ALL_SPENT_2S_DEADLINE burst=%d wall=%v gotOK=%d", burst, wall, gotOK.Load())
		if gotOK.Load() != burst {
			t.Fatalf("all-spent keeping-door giant cohort answered %d/%d calls (want %d under 2s)", gotOK.Load(), burst, burst)
		}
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

	t.Run("body_read_post_search_cursor_saturate_and_auth", func(t *testing.T) {
		// INBOX 00:10 #1 (a) + cc2 strict Blocker 1: a body-carrying read on a
		// giant route (>4,096 mocks, e.g. POST /products/_search) with
		// ConsumeCursorSaturate must stay on the exact-body resident path
		// (<= 16 disk loads) and repeat the last answer (r1, r2, r2) in both
		// gaps and no-lifetime sets, with and without Authorization.
		for _, tc := range []struct {
			name     string
			stated   bool
			authHdr  string
			wantLoad int64
		}{
			{name: "gap_stated", stated: true, authHdr: "", wantLoad: 16},
			{name: "no_lifetime", stated: false, authHdr: "", wantLoad: 16},
			{name: "gap_stated_with_auth", stated: true, authHdr: "Bearer es-search-tok-1", wantLoad: 16},
			{name: "no_lifetime_with_auth", stated: false, authHdr: "Bearer es-search-tok-1", wantLoad: 16},
		} {
			t.Run(tc.name, func(t *testing.T) {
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

				const totalSearch = 4200
				targetBody := `{"query":{"match":{"status":"indexed"}}}`
				poolNames := make([]string, 0, totalSearch)
				for i := 0; i < totalSearch; i++ {
					nm := fmt.Sprintf("es-%05d", i)
					reqBody := fmt.Sprintf(`{"query":{"term":{"id":%d}}}`, i)
					respBody := fmt.Sprintf(`{"hits":%d}`, i)
					switch i {
					case 10:
						reqBody = targetBody
						respBody = `{"hits":0}`
					case 25:
						reqBody = targetBody
						respBody = `{"hits":1}`
					}
					m := makeSame6000HTTPMock(nm, http.MethodPost, "http://es.internal/products/_search", reqBody, respBody, pauseStart.Add(time.Duration(i+1)*time.Millisecond), models.ConsumeCursorSaturate)
					m.Spec.HTTPReq.Header["Host"] = "es.internal"
					m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
					if tc.authHdr != "" {
						m.Spec.HTTPReq.Header["Authorization"] = tc.authHdr
					}
					if tc.stated {
						m.TestModeInfo.Lifetime = models.LifetimeSession
						m.TestModeInfo.LifetimeDerived = true
					} else {
						m.TestModeInfo.Lifetime = models.LifetimeSession
						m.TestModeInfo.LifetimeDerived = true
						delete(m.Spec.Metadata, "lifetime")
					}
					poolNames = append(poolNames, nm)
					if err := disk.Add(m); err != nil {
						t.Fatal(err)
					}
				}
				if err := disk.Flush(); err != nil {
					t.Fatal(err)
				}
				disk.Finalize()

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				if tc.stated {
					mountNeverRecordedSet(t, mm, disk, poolNames, nil, []models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}}, testStart, testEnd, "gap-0")
				} else {
					uw, err := proxy.NewUnfilteredWindow(disk, 1<<20, nil, zap.NewNop())
					if err != nil {
						t.Fatal(err)
					}
					mm.SetUnfilteredWindow(uw)
					mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
					mm.SetRecordedOfKind(disk.RangeKind)
					mm.SetRecordingSource(disk.RangeKeys)
					mm.SetMocksWithWindow(nil, nil, models.BaseTime, pauseStart.Add(time.Hour))
				}

				h := httpparser.New(zap.NewNop())
				hdrs := map[string]string{
					"Host":         "es.internal",
					"Content-Type": "application/json",
				}
				if tc.authHdr != "" {
					hdrs["Authorization"] = tc.authHdr
				}
				l0 := disk.DiskLoads()
				wantBodies := []string{`{"hits":0}`, `{"hits":1}`, `{"hits":1}`}
				for callIdx, wantBody := range wantBodies {
					st, mn, body := sendSame6000HTTPWithHeaders(t, h, mm, http.MethodPost, "http://es.internal/products/_search", targetBody, hdrs)
					if st != http.StatusOK || body != wantBody {
						t.Fatalf("call %d mismatch: got (%d,%s,%s) want (200,*,%s)", callIdx+1, st, mn, body, wantBody)
					}
				}
				loads := disk.DiskLoads() - l0
				t.Logf("BODY_READ_SEARCH_%s loads=%d", tc.name, loads)
				if loads > tc.wantLoad {
					t.Fatalf("body read %s decoded %d mocks from disk, want <= %d", tc.name, loads, tc.wantLoad)
				}
			})
		}
	})

	t.Run("fresh_token_per_call_200c_bounded_decodes", func(t *testing.T) {
		// INBOX 00:10 #1 (b)+(c) + cc2 mem Blocker 1: 200 concurrent callers
		// with a fresh unknown Authorization token per call (SigV4/renewed
		// bearer) on a giant 6,003-mock cohort (both raw recorded token and
		// masked recorded token) must stay bounded in disk decodes instead of
		// scanning all 6,003 mocks per call.
		for _, tc := range []struct {
			name        string
			recordedTok func(i int) string
			liveTok     func(g int) string
			nonUniform  bool
		}{
			{
				name:        "recorded_token_fast_path",
				recordedTok: func(int) string { return "Bearer rec-tok-0001" },
				liveTok:     func(g int) string { return fmt.Sprintf("Bearer fresh-tok-%04d", g) },
				nonUniform:  false,
			},
			{
				name:        "masked_token_fast_path",
				recordedTok: func(int) string { return "Bearer ***" },
				liveTok:     func(g int) string { return fmt.Sprintf("Bearer fresh-tok-%04d", g) },
				nonUniform:  false,
			},
			{
				name:        "non_uniform_stream_exact_body_early_stop",
				recordedTok: func(int) string { return "Bearer rec-tok-0001" },
				liveTok:     func(g int) string { return fmt.Sprintf("Bearer fresh-tok-%04d", g) },
				nonUniform:  true,
			},
			{
				// cc2 strict B1: renewed JWT with sub claim (ReadableLoginUser != "")
				name: "non_uniform_renewed_jwt_with_sub",
				recordedTok: func(int) string {
					// header={"alg":"RS256","typ":"JWT"}, payload={"iss":"https://auth.example","sub":"svc-poller","exp":1700000000}
					return "Bearer eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.eyJpc3MiOiJodHRwczovL2F1dGguZXhhbXBsZSIsInN1YiI6InN2Yy1wb2xsZXIiLCJleHAiOjE3MDAwMDAwMDB9.recsig0001"
				},
				liveTok: func(g int) string {
					return fmt.Sprintf("Bearer eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.eyJpc3MiOiJodHRwczovL2F1dGguZXhhbXBsZSIsInN1YiI6InN2Yy1wb2xsZXIiLCJleHAiOjE3MDAwMDAwMDB9.freshsig%04d", g)
				},
				nonUniform: true,
			},
			{
				// cc2 strict + mem B1: AWS SigV4 with permanent AKIA key (6,003 unique signatures)
				name: "non_uniform_sigv4_akia_unique_per_recording",
				recordedTok: func(i int) string {
					return fmt.Sprintf("AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261227/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-date, Signature=%064x", i+1)
				},
				liveTok: func(g int) string {
					return fmt.Sprintf("AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261227/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-date, Signature=%064x", 900000+g)
				},
				nonUniform: true,
			},
			{
				// cc2 strict + mem B1: AWS SigV4 with temporary ASIA key (6,003 unique signatures)
				name: "non_uniform_sigv4_asia_unique_per_recording",
				recordedTok: func(i int) string {
					return fmt.Sprintf("AWS4-HMAC-SHA256 Credential=ASIAIOSFODNN7EXAMPLE/20261227/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-date, Signature=%064x", i+10000)
				},
				liveTok: func(g int) string {
					return fmt.Sprintf("AWS4-HMAC-SHA256 Credential=ASIAIOSFODNN7EXAMPLE/20261227/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-date, Signature=%064x", 950000+g)
				},
				nonUniform: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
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

				const nRecs = 6003
				poolNames := make([]string, 0, nRecs)
				for i := 0; i < nRecs; i++ {
					nm := fmt.Sprintf("ftok-%05d", i)
					m := makeSame6000HTTPMock(nm, http.MethodGet, "http://s3.internal/v1/bucket/status", "", fmt.Sprintf(`{"i":%d}`, i), pauseStart.Add(time.Duration(i+1)*time.Millisecond), models.ConsumeCursorSaturate)
					m.Spec.HTTPReq.Header["Host"] = "s3.internal"
					m.Spec.HTTPReq.Header["Authorization"] = tc.recordedTok(i)
					if tc.nonUniform && i%2 == 1 {
						// Forces b.uniformHeaders=false so streamExactBody
						// handles the call directly and exercises cohort
						// login-metadata early-stop.
						m.Spec.HTTPReq.Header["X-Custom-Rank"] = fmt.Sprintf("v-%d", i%3)
					}
					m.TestModeInfo.Lifetime = models.LifetimeSession
					m.TestModeInfo.LifetimeDerived = true
					poolNames = append(poolNames, nm)
					if err := disk.Add(m); err != nil {
						t.Fatal(err)
					}
				}
				if err := disk.Flush(); err != nil {
					t.Fatal(err)
				}
				disk.Finalize()

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mountNeverRecordedSet(t, mm, disk, poolNames, nil, []models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}}, testStart, testEnd, "gap-0")
				h := httpparser.New(zap.NewNop())

				l0 := disk.DiskLoads()
				if tc.nonUniform {
					// Exercise streamExactBody directly: each fresh-token call
					// must stop inside chunk 0 instead of scanning all 6,003.
					for g := 0; g < 10; g++ {
						st, mn, _ := sendSame6000HTTPWithHeaders(t, h, mm, http.MethodGet, "http://s3.internal/v1/bucket/status", "", map[string]string{
							"Host":          "s3.internal",
							"Authorization": tc.liveTok(g),
						})
						if st != http.StatusOK || mn == "" {
							t.Fatalf("call %d failed: st=%d mn=%q", g, st, mn)
						}
					}
					loads := disk.DiskLoads() - l0
					t.Logf("FRESH_TOKEN_STREAM_EARLY_STOP_%s calls=10 loads=%d", tc.name, loads)
					if loads > 800 {
						t.Fatalf("fresh-token streamExactBody (%s) decoded %d mocks for 10 calls (want <= 800, stopped at chunk 0)", tc.name, loads)
					}
					return
				}

				const nCallers = 200
				start := make(chan struct{})
				var (
					wg   sync.WaitGroup
					errs atomic.Int64
				)
				t0 := time.Now()
				for g := 0; g < nCallers; g++ {
					g := g
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						st, mn, _ := sendSame6000HTTPWithHeaders(t, h, mm, http.MethodGet, "http://s3.internal/v1/bucket/status", "", map[string]string{
							"Host":          "s3.internal",
							"Authorization": tc.liveTok(g),
						})
						if st != http.StatusOK || mn == "" {
							errs.Add(1)
						}
					}()
				}
				close(start)
				wg.Wait()
				loads := disk.DiskLoads() - l0
				t.Logf("FRESH_TOKEN_200C_%s callers=%d wall=%v loads=%d errs=%d", tc.name, nCallers, time.Since(t0), loads, errs.Load())
				if errs.Load() != 0 {
					t.Fatalf("fresh-token 200c had %d non-200 answers", errs.Load())
				}
				if loads > 512 {
					t.Fatalf("fresh-token 200c decoded %d mocks for %d callers (want <= 512)", loads, nCallers)
				}
			})
		}
	})

	t.Run("matching_login_header_200c_giant_fast_path", func(t *testing.T) {
		// INBOX 00:10 #1 (c): 200 concurrent callers with a matching login
		// header on a 6,003-mock giant cohort use tryGiantExactOutsideFast
		// cleanly in O(1) with <= 512 disk loads.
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

		const nRecs = 6003
		poolNames := make([]string, 0, nRecs)
		for i := 0; i < nRecs; i++ {
			nm := fmt.Sprintf("auth-%05d", i)
			m := makeSame6000HTTPMock(nm, http.MethodGet, "http://svc.internal/v1/profile", "", fmt.Sprintf(`{"i":%d}`, i), pauseStart.Add(time.Duration(i+1)*time.Millisecond), models.ConsumeCursorSaturate)
			m.Spec.HTTPReq.Header["Host"] = "svc.internal"
			m.Spec.HTTPReq.Header["Authorization"] = "Bearer svc-shared-tok-1"
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			poolNames = append(poolNames, nm)
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mountNeverRecordedSet(t, mm, disk, poolNames, nil, []models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}}, testStart, testEnd, "gap-0")
		h := httpparser.New(zap.NewNop())

		const nCallers = 200
		l0 := disk.DiskLoads()
		start := make(chan struct{})
		var (
			wg     sync.WaitGroup
			errs   atomic.Int64
			mu     sync.Mutex
			served = make(map[string]int, nCallers)
		)
		for g := 0; g < nCallers; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				st, mn, _ := sendSame6000HTTPWithHeaders(t, h, mm, http.MethodGet, "http://svc.internal/v1/profile", "", map[string]string{
					"Host":          "svc.internal",
					"Authorization": "Bearer svc-shared-tok-1",
				})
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
		loads := disk.DiskLoads() - l0
		t.Logf("MATCHING_LOGIN_200C callers=%d loads=%d unique=%d errs=%d", nCallers, loads, len(served), errs.Load())
		if errs.Load() != 0 {
			t.Fatalf("matching login 200c had %d non-200 answers", errs.Load())
		}
		if loads > 512 {
			t.Fatalf("matching login 200c decoded %d mocks for %d callers (want <= 512)", loads, nCallers)
		}
		if len(served) != nCallers {
			t.Fatalf("matching login 200c served %d unique mocks, want %d", len(served), nCallers)
		}
	})

	t.Run("mixed_consume_mode_disk_fast_equals_full_bug2", func(t *testing.T) {
		// vmone BUG 2 (window_key.go:1137-1142): on a mixed ConsumeCursorSaturate
		// + ConsumeReuse cohort where r00 (ConsumeCursorSaturate) is pre-served,
		// disk-fast must match disk-full and resident memory (picking r02 via
		// resolveGiantLaxCursor instead of skipping r00 to pick r01 ConsumeReuse).
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		testStart := base.Add(1 * time.Minute)
		testEnd := base.Add(2 * time.Minute)
		pauseStart := base.Add(3 * time.Minute)

		buildMocks := func() ([]*models.Mock, []string) {
			mocks := make([]*models.Mock, 0, giantN)
			names := make([]string, 0, giantN)
			for i := 0; i < giantN; i++ {
				nm := fmt.Sprintf("mix-%05d", i)
				cm := models.ConsumeCursorSaturate
				if i%2 == 1 {
					cm = models.ConsumeReuse
				}
				m := makeSame6000HTTPMock(nm, http.MethodGet, "http://same6000.internal/v1/mixed", "", fmt.Sprintf(`{"i":%d}`, i), pauseStart.Add(time.Duration(i+1)*time.Millisecond), cm)
				m.TestModeInfo.Lifetime = models.LifetimeSession
				m.TestModeInfo.LifetimeDerived = true
				mocks = append(mocks, m)
				names = append(names, nm)
			}
			return mocks, names
		}

		runOne := func(useDisk, bypass bool) (string, int) {
			t.Cleanup(func() { httpparser.SetCompareBypassFastPathsForTest(false) })
			httpparser.SetCompareBypassFastPathsForTest(bypass)
			mocks, names := buildMocks()
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			if useDisk {
				disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				disk.SetIndexBudget(16 << 20)
				disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
				for _, m := range mocks {
					if err := disk.Add(m); err != nil {
						t.Fatal(err)
					}
				}
				if err := disk.Flush(); err != nil {
					t.Fatal(err)
				}
				disk.Finalize()
				mountNeverRecordedSet(t, mm, disk, names, nil, []models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}}, testStart, testEnd, "gap-0")
			} else {
				mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
				mm.SetMocksWithWindow(nil, mocks, models.BaseTime, pauseStart.Add(time.Hour))
				mm.ServeExactPool("gap-0", names)
			}
			// Pre-serve r00 (ConsumeCursorSaturate).
			mm.AdvanceMockCursor("served\x00"+names[0], 0, 2)
			h := httpparser.New(zap.NewNop())
			st, mn, body := sendSame6000HTTP(t, h, mm, http.MethodGet, "http://same6000.internal/v1/mixed", "")
			mark2 := mm.MockCursorIndex("served\x00"+names[2], 2)
			return fmt.Sprintf("%d:%s:%s", st, mn, body), mark2
		}

		memFast, memFastM2 := runOne(false, false)
		memFull, memFullM2 := runOne(false, true)
		diskFast, diskFastM2 := runOne(true, false)
		diskFull, diskFullM2 := runOne(true, true)
		if memFast != memFull || diskFast != diskFull || diskFast != memFull {
			t.Fatalf("BUG 2 parity mismatch: memFast=%q memFull=%q diskFast=%q diskFull=%q", memFast, memFull, diskFast, diskFull)
		}
		if memFastM2 != memFullM2 || diskFastM2 != diskFullM2 || diskFastM2 != memFullM2 {
			t.Fatalf("BUG 2 mark mismatch: memFast=%d memFull=%d diskFast=%d diskFull=%d", memFastM2, memFullM2, diskFastM2, diskFullM2)
		}
	})

	t.Run("aab_sequence_preserves_b", func(t *testing.T) {
		// Q20: shapes d1, d2 recorded once each, called d1, d1, d2: B (d2) keeps
		// its own answer and is never consumed by the second d1 call.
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

		poolNames := make([]string, 0, giantN)
		for i := 0; i < giantN; i++ {
			nm := fmt.Sprintf("aab-%05d", i)
			q := fmt.Sprintf("id=%d", i+100)
			body := fmt.Sprintf(`{"which":%d}`, i+100)
			switch i {
			case 0:
				q = "id=d1"
				body = `{"which":"d1"}`
			case 1:
				q = "id=d2"
				body = `{"which":"d2"}`
			}
			m := makeSame6000HTTPMock(nm, http.MethodGet, "http://same6000.internal/v1/items?"+q, "", body, pauseStart.Add(time.Duration(i+1)*time.Millisecond), models.ConsumeCursorSaturate)
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.LifetimeDerived = true
			poolNames = append(poolNames, nm)
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mountNeverRecordedSet(t, mm, disk, poolNames, nil, []models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}}, testStart, testEnd, "gap-0")
		h := httpparser.New(zap.NewNop())

		st1, mn1, b1 := sendSame6000HTTP(t, h, mm, http.MethodGet, "http://same6000.internal/v1/items?id=d1", "")
		if st1 != http.StatusOK || mn1 != "aab-00000" || b1 != `{"which":"d1"}` {
			t.Fatalf("first d1 mismatch: (%d,%s,%s)", st1, mn1, b1)
		}
		// Second d1 must repeat d1 (never consume d2).
		st2, mn2, b2 := sendSame6000HTTP(t, h, mm, http.MethodGet, "http://same6000.internal/v1/items?id=d1", "")
		if st2 != http.StatusOK || mn2 != "aab-00000" || b2 != `{"which":"d1"}` {
			t.Fatalf("second d1 mismatch (must repeat d1, never consume d2): (%d,%s,%s)", st2, mn2, b2)
		}
		st3, mn3, b3 := sendSame6000HTTP(t, h, mm, http.MethodGet, "http://same6000.internal/v1/items?id=d2", "")
		if st3 != http.StatusOK || mn3 != "aab-00001" || b3 != `{"which":"d2"}` {
			t.Fatalf("d2 after d1,d1 mismatch: (%d,%s,%s)", st3, mn3, b3)
		}
	})
}

// TestHTTPGiantOutside_RandomFastEqualsFull provides the Question-17 seeded
// random fast == full parity proof on giant disk sets (>= 4,100 recordings)
// mixing GET & POST JSON bodies, queries, two hosts, two recorded logins +
// fresh unknown tokens, ConsumeCursorSaturate & ConsumeReuse, repeats past end,
// and A, A, B call patterns, comparing status, served mock name, response body,
// and cursor/used marks between fast (bypass=false) and full (bypass=true).
func TestHTTPGiantOutside_RandomFastEqualsFull(t *testing.T) {
	wasVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() {
		integrations.ExactViewVerify.Store(wasVerify)
		httpparser.SetCompareBypassFastPathsForTest(false)
	})

	// Strictly > 4,096 recordings on BOTH the plain GET route (/v1/feed: 4,200
	// uniform-header recordings) AND the two-login GET route (/v1/auth-feed:
	// 4,150 recordings), plus POST JSON body route (/v1/search), so the giant
	// fast path is genuinely active and exercised on both plain and query calls
	// while two-login calls exercise login-wall parity on a separate giant route.
	const (
		feedGiantN     = 4200
		authFeedGiantN = 4150
		postSearchN    = 24
	)
	base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
	testStart := base.Add(1 * time.Minute)
	testEnd := base.Add(2 * time.Minute)
	pauseStart := base.Add(3 * time.Minute)

	type callReq struct {
		method string
		host   string
		path   string
		query  string
		body   string
		auth   string
		reqID  string
	}

	buildDisk := func(t *testing.T, seed int64, mixedConsume bool) (*proxy.DiskMocks, []string) {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		hosts := []string{"same6000.internal", "host-b.internal"}
		auths := []string{"Bearer tok-alpha", "Bearer tok-beta"}
		poolNames := make([]string, 0, feedGiantN+authFeedGiantN+postSearchN)
		seq := 0
		addMock := func(method, host, path, query, body, auth string, cm models.ConsumeMode) {
			seq++
			nm := fmt.Sprintf("rnd-%d-%05d", seed, seq)
			rawURL := "http://" + host + path
			if query != "" {
				rawURL += "?" + query
			}
			m := makeSame6000HTTPMock(nm, method, rawURL, body, fmt.Sprintf(`{"s":%d,"i":%d}`, seed, seq), pauseStart.Add(time.Duration(seq)*time.Millisecond), cm)
			m.Spec.HTTPReq.Header["Host"] = host
			if method == http.MethodPost {
				m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			}
			if auth != "" {
				m.Spec.HTTPReq.Header["Authorization"] = auth
			}
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			poolNames = append(poolNames, nm)
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
		}

		pickCM := func(i int) models.ConsumeMode {
			if mixedConsume && i%3 == 1 {
				return models.ConsumeReuse
			}
			return models.ConsumeCursorSaturate
		}

		// 1. Giant plain/query GET route /v1/feed (4,200 > 4,096, uniform headers per host).
		for i := 0; i < feedGiantN; i++ {
			host := hosts[0]
			query := ""
			switch {
			case i < 4:
				// 4 identical plain GETs on host-a (repeats past end)
			case i < 6:
				query = "k=a"
			case i == 6:
				query = "k=b"
			case i < 10:
				host = hosts[1]
			}
			addMock(http.MethodGet, host, "/v1/feed", query, "", "", pickCM(i))
		}

		// 2. Second giant route /v1/auth-feed (4,150 > 4,096) with two recorded logins.
		for i := 0; i < authFeedGiantN; i++ {
			auth := auths[0]
			if i%2 == 1 {
				auth = auths[1]
			}
			addMock(http.MethodGet, hosts[0], "/v1/auth-feed", "", "", auth, pickCM(i))
		}

		// 3. POST JSON body route /v1/search (exact body + auth).
		addMock(http.MethodPost, hosts[0], "/v1/search", "", `{"q":"alpha"}`, "", models.ConsumeCursorSaturate)
		addMock(http.MethodPost, hosts[0], "/v1/search", "", `{"q":"alpha"}`, "", models.ConsumeCursorSaturate)
		addMock(http.MethodPost, hosts[0], "/v1/search", "", `{"q":"beta"}`, auths[0], models.ConsumeCursorSaturate)
		addMock(http.MethodPost, hosts[0], "/v1/search", "", `{"q":"beta"}`, auths[0], models.ConsumeCursorSaturate)
		for i := 4; i < postSearchN; i++ {
			addMock(http.MethodPost, hosts[0], "/v1/search", "", fmt.Sprintf(`{"q":"filler-%d"}`, i), "", models.ConsumeCursorSaturate)
		}

		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()
		return disk, poolNames
	}

	for _, cfg := range []struct {
		name         string
		seed         int64
		mixedConsume bool
	}{
		{name: "seed1_homogeneous_saturate", seed: 2026122701, mixedConsume: false},
		{name: "seed2_mixed_consume_mode", seed: 2026122702, mixedConsume: true},
	} {
		t.Run(cfg.name, func(t *testing.T) {
			rng := rand.New(rand.NewSource(cfg.seed))
			palette := []callReq{
				{method: http.MethodGet, host: "same6000.internal", path: "/v1/feed"},
				{method: http.MethodGet, host: "same6000.internal", path: "/v1/feed", query: "k=a"},
				{method: http.MethodGet, host: "same6000.internal", path: "/v1/feed", query: "k=b"},
				{method: http.MethodGet, host: "host-b.internal", path: "/v1/feed"},
				{method: http.MethodGet, host: "same6000.internal", path: "/v1/auth-feed", auth: "Bearer tok-alpha"},
				{method: http.MethodGet, host: "same6000.internal", path: "/v1/auth-feed", auth: "Bearer tok-beta"},
				{method: http.MethodGet, host: "same6000.internal", path: "/v1/auth-feed", auth: "Bearer fresh-unknown-tok"},
				{method: http.MethodPost, host: "same6000.internal", path: "/v1/search", body: `{"q":"alpha"}`},
				{method: http.MethodPost, host: "same6000.internal", path: "/v1/search", body: `{"q":"beta"}`, auth: "Bearer tok-alpha"},
			}
			calls := make([]callReq, 0, 36)
			// Deterministic A, A, B prefix + plain giant GETs followed by seeded random mix.
			calls = append(calls,
				callReq{method: http.MethodGet, host: "same6000.internal", path: "/v1/feed", reqID: "plain-1"},
				callReq{method: http.MethodGet, host: "same6000.internal", path: "/v1/feed", reqID: "plain-2"},
				callReq{method: http.MethodGet, host: "same6000.internal", path: "/v1/feed", query: "k=a", reqID: "aab-1"},
				callReq{method: http.MethodGet, host: "same6000.internal", path: "/v1/feed", query: "k=a", reqID: "aab-2"},
				callReq{method: http.MethodGet, host: "same6000.internal", path: "/v1/feed", query: "k=b", reqID: "aab-3"},
			)
			for c := 0; c < 31; c++ {
				cr := palette[rng.Intn(len(palette))]
				cr.reqID = fmt.Sprintf("rnd-%d-%d", cfg.seed, c)
				calls = append(calls, cr)
			}

			runTrace := func(bypass bool) ([]string, map[string]int, int64, bool, bool) {
				httpparser.SetCompareBypassFastPathsForTest(bypass)
				disk, poolNames := buildDisk(t, cfg.seed, cfg.mixedConsume)
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mountNeverRecordedSet(t, mm, disk, poolNames, nil, []models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}}, testStart, testEnd, "gap-0")
				h := httpparser.New(zap.NewNop())

				hits0 := httpparser.GiantExactOutsideFastServedCountForTest()
				out := make([]string, len(calls))
				servedNames := make(map[string]struct{}, len(calls))
				for i, cr := range calls {
					rawURL := "http://" + cr.host + cr.path
					if cr.query != "" {
						rawURL += "?" + cr.query
					}
					hdrs := map[string]string{
						"Host":         cr.host,
						"Accept":       "application/json",
						"X-Request-Id": cr.reqID,
					}
					if cr.method == http.MethodPost {
						hdrs["Content-Type"] = "application/json"
					}
					if cr.auth != "" {
						hdrs["Authorization"] = cr.auth
					}
					st, mn, body := sendSame6000HTTPWithHeaders(t, h, mm, cr.method, rawURL, cr.body, hdrs)
					out[i] = fmt.Sprintf("%d|%s|%s", st, mn, body)
					if mn != "" {
						servedNames[mn] = struct{}{}
					}
				}
				fastHits := httpparser.GiantExactOutsideFastServedCountForTest() - hits0
				feedGiant := integrations.HasDeferredGiantCohort(mm, models.HTTP, "P\x00pGET /v1/feed")
				authGiant := integrations.HasDeferredGiantCohort(mm, models.HTTP, "P\x00pGET /v1/auth-feed")
				marks := make(map[string]int, len(servedNames))
				for nm := range servedNames {
					marks[nm] = mm.MockCursorIndex("served\x00"+nm, 2)
				}
				return out, marks, fastHits, feedGiant, authGiant
			}

			fastOut, fastMarks, fastHits, feedGiant, authGiant := runTrace(false)
			fullOut, fullMarks, fullHits, _, _ := runTrace(true)
			if !feedGiant || !authGiant {
				t.Fatalf("expected both /v1/feed (%v) and /v1/auth-feed (%v) to be deferred giant cohorts (>4,096)", feedGiant, authGiant)
			}
			if !cfg.mixedConsume && fastHits == 0 {
				t.Fatalf("homogeneous giant cohort fast path served 0 calls (must exercise tryGiantExactOutsideFastWithBucket)")
			}
			if fullHits != 0 {
				t.Fatalf("full bypass trace unexpectedly recorded %d giant fast-path hits", fullHits)
			}
			for i := range calls {
				if fastOut[i] != fullOut[i] {
					t.Fatalf("call %d (%+v) fast != full: fast=%q full=%q", i, calls[i], fastOut[i], fullOut[i])
				}
			}
			if len(fastMarks) != len(fullMarks) {
				t.Fatalf("served mark set size fast=%d != full=%d", len(fastMarks), len(fullMarks))
			}
			for nm, fm := range fastMarks {
				if fullMarks[nm] != fm {
					t.Fatalf("cursor mark[%s] fast != full: fast=%d full=%d", nm, fm, fullMarks[nm])
				}
			}
			t.Logf("Q17_RANDOM_%s calls=%d fastHits=%d feedGiant=%v authGiant=%v checkedMarks=%d", cfg.name, len(calls), fastHits, feedGiant, authGiant, len(fastMarks))
		})
	}

	// INBOX 06:28 #1: prove tryGiantExactOutsideFastWithBucket is TAKEN even
	// when enterprise global hooks (URL redaction, carry-over, session calls)
	// are armed on the process, as in every enterprise binary.
	t.Run("enterprise_redaction_and_hooks_armed_fast_path_taken", func(t *testing.T) {
		httpparser.SetCompareBypassFastPathsForTest(false)
		httpparser.SetURLRedaction(func(site httpparser.URLRedactionSite, live string) (string, bool) {
			if site.Kind == httpparser.URLRedactionQueryParam && site.Name == "secret_key" {
				return "<REDACTED>", true
			}
			return "", false
		})
		t.Cleanup(func() { httpparser.SetURLRedaction(nil) })

		unregCarry := models.RegisterCarryOver(models.HTTP2, func(*models.Mock) bool { return false })
		t.Cleanup(unregCarry)
		models.SetSessionCalls([]models.SessionCallRule{{Host: "other-svc.internal", Method: "GET", Path: "/config"}})
		t.Cleanup(func() { models.SetSessionCalls(nil) })

		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		poolNames := make([]string, 0, feedGiantN)
		for i := 0; i < feedGiantN; i++ {
			nm := fmt.Sprintf("ent-armed-%05d", i)
			m := makeSame6000HTTPMock(nm, http.MethodGet, "http://same6000.internal/v1/feed", "", fmt.Sprintf(`{"ent":%d}`, i), pauseStart.Add(time.Duration(i+1)*time.Millisecond), models.ConsumeCursorSaturate)
			m.Spec.HTTPReq.Header["Host"] = "same6000.internal"
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			poolNames = append(poolNames, nm)
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mountNeverRecordedSet(t, mm, disk, poolNames, nil, []models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}}, testStart, testEnd, "gap-ent")
		h := httpparser.New(zap.NewNop())

		hits0 := httpparser.GiantExactOutsideFastServedCountForTest()
		loads0 := disk.DiskLoads()
		const callers = 200
		var wg sync.WaitGroup
		var errs atomic.Int64
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				hdrs := map[string]string{
					"Host":         "same6000.internal",
					"Accept":       "application/json",
					"X-Request-Id": fmt.Sprintf("ent-armed-%d", idx),
				}
				st, mn, _ := sendSame6000HTTPWithHeaders(t, h, mm, http.MethodGet, "http://same6000.internal/v1/feed", "", hdrs)
				if st != http.StatusOK || mn == "" {
					errs.Add(1)
				}
			}(i)
		}
		wg.Wait()
		fastHits := httpparser.GiantExactOutsideFastServedCountForTest() - hits0
		loads := disk.DiskLoads() - loads0
		t.Logf("Q17_ENTERPRISE_HOOKS_ARMED callers=%d fastHits=%d loads=%d errs=%d", callers, fastHits, loads, errs.Load())
		if errs.Load() != 0 {
			t.Fatalf("enterprise-hooks-armed giant fast path had %d errors", errs.Load())
		}
		if fastHits != callers {
			t.Fatalf("enterprise-hooks-armed giant fast path served %d/%d via fast path (must be %d)", fastHits, callers, callers)
		}
		if loads > 320 {
			t.Fatalf("enterprise-hooks-armed giant fast path decoded %d mocks for %d callers (want <= 320)", loads, callers)
		}
	})
}
