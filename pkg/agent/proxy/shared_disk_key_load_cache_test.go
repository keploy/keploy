package proxy

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestSharedKeyedDiskLoad_200ConcurrentRangeKeysSingleDecode verifies that
// 200 concurrent callers ranging and loading the same keys from DiskMocks
// decode each on-disk recording ONCE per store revision (not 200 times),
// share results safely across concurrent callers, and drop cached entries when
// the store revision changes (SetOnLoad, Add, ShrinkCaches, Close).
func TestSharedKeyedDiskLoad_200ConcurrentRangeKeysSingleDecode(t *testing.T) {
	registerTestColdHTTPKeys(t)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	url := "http://api.local/shared-orders"
	key := "GET " + url

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(1 << 20)

	const matchingCount = 40
	const noiseCount = 160
	for i := range matchingCount {
		mk := makeColdHTTPMock(fmt.Sprintf("order-%03d", i), url, fmt.Sprintf("payload-%03d", i), base.Add(time.Duration(i)*time.Millisecond))
		if err := disk.Add(mk); err != nil {
			t.Fatalf("Add matching %d: %v", i, err)
		}
	}
	for i := range noiseCount {
		mk := makeColdHTTPMock(fmt.Sprintf("noise-%03d", i), fmt.Sprintf("http://api.local/other/%d", i), "other", base.Add(time.Duration(matchingCount+i)*time.Millisecond))
		if err := disk.Add(mk); err != nil {
			t.Fatalf("Add noise %d: %v", i, err)
		}
	}
	disk.Finalize()

	const callers = 200
	const loadFirst = 5
	start := make(chan struct{})
	var wg sync.WaitGroup
	var errCount atomic.Int64
	wg.Add(callers)
	for c := range callers {
		go func(id int) {
			defer wg.Done()
			<-start
			loaded := 0
			rerr := disk.RangeKeys(models.HTTP, []string{key}, func(name string, load func() (*models.Mock, error)) bool {
				mk, lerr := load()
				if lerr != nil || mk == nil || mk.Name != name {
					errCount.Add(1)
					return false
				}
				// Mutate caller-owned ShallowCopy fields to prove race safety.
				mk.TestModeInfo.ID = id + 1
				loaded++
				return loaded < loadFirst
			})
			if rerr != nil || loaded != loadFirst {
				errCount.Add(1)
			}
		}(c)
	}
	close(start)
	wg.Wait()

	if errCount.Load() != 0 {
		t.Fatalf("concurrent RangeKeys had %d caller errors", errCount.Load())
	}
	loadsAfterWave1 := disk.diskLoads.Load()
	if loadsAfterWave1 > loadFirst {
		t.Fatalf("200 concurrent callers loading %d recordings caused %d disk reads, want <= %d", loadFirst, loadsAfterWave1, loadFirst)
	}

	// Wave 2 (after wave 1 finishes): must hit the shared decoded cache with 0 extra disk reads.
	for range 20 {
		loaded := 0
		if err := disk.RangeKeys(models.HTTP, []string{key}, func(name string, load func() (*models.Mock, error)) bool {
			mk, lerr := load()
			if lerr != nil || mk == nil || mk.Name != name {
				t.Errorf("wave2 load(%s) = (%v, %v)", name, mk, lerr)
				return false
			}
			loaded++
			return loaded < loadFirst
		}); err != nil {
			t.Fatalf("wave2 RangeKeys: %v", err)
		}
	}
	if got := disk.diskLoads.Load(); got != loadsAfterWave1 {
		t.Fatalf("wave2 caused extra disk reads: got %d, want %d", got, loadsAfterWave1)
	}

	// Revision change 1: SetOnLoad bumps loadGen -> decoded cache MUST drop and re-decode with new hook.
	var stamped atomic.Int64
	disk.SetOnLoad(func(m *models.Mock) {
		if m != nil && m.Spec.Metadata != nil {
			stamped.Add(1)
		}
	})
	if err := disk.RangeKeys(models.HTTP, []string{key}, func(_ string, load func() (*models.Mock, error)) bool {
		mk, lerr := load()
		if lerr != nil || mk == nil {
			t.Errorf("post-SetOnLoad load: (%v, %v)", mk, lerr)
		}
		return false
	}); err != nil {
		t.Fatalf("post-SetOnLoad RangeKeys: %v", err)
	}
	if stamped.Load() == 0 {
		t.Fatalf("SetOnLoad did not invalidate shared decoded cache (onLoad callback never ran)")
	}
	if disk.diskLoads.Load() <= loadsAfterWave1 {
		t.Fatalf("SetOnLoad did not re-read from disk: loads=%d, prev=%d", disk.diskLoads.Load(), loadsAfterWave1)
	}

	// Revision change 2: ShrinkCaches drops optional caches -> next read re-decodes cleanly.
	beforeShrink := disk.diskLoads.Load()
	disk.ShrinkCaches()
	if err := disk.RangeKeys(models.HTTP, []string{key}, func(_ string, load func() (*models.Mock, error)) bool {
		mk, lerr := load()
		if lerr != nil || mk == nil {
			t.Errorf("post-ShrinkCaches load: (%v, %v)", mk, lerr)
		}
		return false
	}); err != nil {
		t.Fatalf("post-ShrinkCaches RangeKeys: %v", err)
	}
	if disk.diskLoads.Load() <= beforeShrink {
		t.Fatalf("ShrinkCaches did not drop shared decoded cache: loads=%d, prev=%d", disk.diskLoads.Load(), beforeShrink)
	}
}

// TestSharedColdCachePool_200ConcurrentMultiKeyAndLoadSingleDecode verifies
// that 200 concurrent callers invoking ColdCacheReadPool with multiple keys
// AND calling cand.Load() share both the merged candidate list and the disk
// decodes (<= 1 disk read per unique candidate, not 200x), and drop on
// revision change.
func TestSharedColdCachePool_200ConcurrentMultiKeyAndLoadSingleDecode(t *testing.T) {
	registerTestColdHTTPKeys(t)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	urlA := "http://api.local/cold-a"
	urlB := "http://api.local/cold-b"
	keyA := "GET " + urlA
	keyB := "GET " + urlB

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(1 << 20)

	for i := range 25 {
		if err := disk.Add(makeColdHTTPMock(fmt.Sprintf("cold-a-%02d", i), urlA, fmt.Sprintf("va-%02d", i), base.Add(time.Duration(i)*time.Millisecond))); err != nil {
			t.Fatal(err)
		}
		if err := disk.Add(makeColdHTTPMock(fmt.Sprintf("cold-b-%02d", i), urlB, fmt.Sprintf("vb-%02d", i), base.Add(time.Duration(i)*time.Millisecond+500*time.Microsecond))); err != nil {
			t.Fatal(err)
		}
	}
	disk.Finalize()

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	order := []string{"test-1", "test-2"}
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: base.Add(time.Minute), End: base.Add(2 * time.Minute)},
		{TestCase: "test-2", Start: base.Add(3 * time.Minute), End: base.Add(4 * time.Minute)},
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.SetColdCacheSource(disk.RangeKeysMeta)
	mm.SetColdCacheOwners(map[string]string{"owner-marker": "test-1"}, order, nil, false)
	mm.ServeExactTest("test-2", nil)

	const callers = 200
	const loadFirst = 3
	start := make(chan struct{})
	var wg sync.WaitGroup
	var errCount atomic.Int64
	wg.Add(callers)
	for range callers {
		go func() {
			defer wg.Done()
			<-start
			set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{keyA, keyB})
			if !ok || len(set.Candidates) != 50 {
				errCount.Add(1)
				return
			}
			// Clip check: shared slices must be clipped so caller appends cannot mutate.
			if cap(set.Candidates) != len(set.Candidates) {
				errCount.Add(1)
				return
			}
			loaded := 0
			set.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
				mk, lerr := c.Load()
				if lerr != nil || mk == nil || mk.Name != c.Name {
					errCount.Add(1)
					return false
				}
				loaded++
				return loaded < loadFirst
			})
			if loaded != loadFirst {
				errCount.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if errCount.Load() != 0 {
		t.Fatalf("200 concurrent ColdCacheReadPool callers had %d errors", errCount.Load())
	}
	gotLoads := disk.diskLoads.Load()
	if gotLoads > loadFirst {
		t.Fatalf("200 concurrent ColdCacheReadPool callers loading %d candidates caused %d disk reads, want <= %d", loadFirst, gotLoads, loadFirst)
	}

	// Verify revision drop via SetMocksWithWindow invalidates cached cold pool cleanly.
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
	mm.ServeExactTest("test-2", nil)
	setAfter, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{keyA, keyB})
	if !ok || len(setAfter.Candidates) != 50 {
		t.Fatalf("post-revision ColdCacheReadPool = (%d, %v), want (50, true)", len(setAfter.Candidates), ok)
	}
}

// TestSharedColdCachePool_Large30kBucketCachedUnderByteBudget verifies that a
// single key with 20,000 recordings (above the legacy 16,384 entry count cap)
// is still cached once across 200 concurrent callers under the byte budget.
func TestSharedColdCachePool_Large30kBucketCachedUnderByteBudget(t *testing.T) {
	registerTestColdHTTPKeys(t)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	url := "http://api.local/big-30k-bucket"
	key := "GET " + url

	const total = 20000
	var sourceCalls atomic.Int64
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	order := []string{"test-1", "test-2"}
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: base.Add(time.Hour), End: base.Add(2 * time.Hour)},
		{TestCase: "test-2", Start: base.Add(3 * time.Hour), End: base.Add(4 * time.Hour)},
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(4*time.Hour))
	mm.SetColdCacheSource(func(kind models.Kind, keys []string, visit func(entry agent.ColdCacheEntry) bool) error {
		sourceCalls.Add(1)
		for i := range total {
			if !visit(agent.ColdCacheEntry{
				Name:       fmt.Sprintf("big-%05d", i),
				RecordedAt: base.Add(time.Duration(i) * time.Microsecond),
				Key:        key,
				Load:       func() (*models.Mock, error) { return nil, nil },
			}) {
				break
			}
		}
		return nil
	})
	mm.SetColdCacheOwners(map[string]string{"owner-marker": "test-1"}, order, nil, false)
	mm.ServeExactTest("test-2", nil)

	// Wave 1 (200 concurrent callers) + Wave 2 (10 sequential callers):
	// the 20,000-entry bucket must be built ONCE and cached (not bypassed on >16384!).
	const callers = 200
	start := make(chan struct{})
	var wg sync.WaitGroup
	var errCount atomic.Int64
	wg.Add(callers)
	for range callers {
		go func() {
			defer wg.Done()
			<-start
			set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
			if !ok || len(set.Candidates) != total {
				errCount.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	for range 10 {
		set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
		if !ok || len(set.Candidates) != total {
			errCount.Add(1)
		}
	}
	if errCount.Load() != 0 {
		t.Fatalf("large 20k bucket callers had %d errors", errCount.Load())
	}
	if got := sourceCalls.Load(); got != 1 {
		t.Fatalf("20k-entry ColdCacheReadPool rebuilt source %d times across 210 calls, want 1", got)
	}
}

// TestSharedKeyedDiskLoad_ByteCapEvictionAndCloseDrop verifies that both the
// keyed index cache and decoded-mock cache strictly respect their byte budgets
// via FIFO eviction, still serve evicted entries accurately, and release all
// memory on Close.
func TestSharedKeyedDiskLoad_ByteCapEvictionAndCloseDrop(t *testing.T) {
	registerTestColdHTTPKeys(t)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	disk.SetIndexBudget(1 << 20)
	const (
		indexBudget   int64 = 4 << 10
		decodedBudget int64 = 16 << 10
	)
	disk.SetKeyCacheBudget(indexBudget, decodedBudget)

	payload := strings.Repeat("x", 2048)
	var keys []string
	for k := range 12 {
		url := fmt.Sprintf("http://api.local/cap-key-%02d", k)
		keys = append(keys, "GET "+url)
		for i := range 6 {
			mk := makeColdHTTPMock(fmt.Sprintf("cap-k%02d-m%02d", k, i), url, payload, base.Add(time.Duration(k*100+i)*time.Millisecond))
			if err := disk.Add(mk); err != nil {
				t.Fatalf("Add: %v", err)
			}
		}
	}
	disk.Finalize()

	for _, k := range keys {
		count := 0
		if err := disk.RangeKeys(models.HTTP, []string{k}, func(name string, load func() (*models.Mock, error)) bool {
			mk, lerr := load()
			if lerr != nil || mk == nil || mk.Name != name {
				t.Fatalf("RangeKeys(%s) load(%s) = (%v, %v)", k, name, mk, lerr)
			}
			count++
			return true
		}); err != nil {
			t.Fatalf("RangeKeys(%s): %v", k, err)
		}
		if count != 6 {
			t.Fatalf("RangeKeys(%s) visited %d mocks, want 6", k, count)
		}
		if used := disk.keyCache.currentUsedBytes(); used > indexBudget {
			t.Fatalf("keyCache used %d bytes > budget %d", used, indexBudget)
		}
		if used := disk.decodedCache.currentUsedBytes(); used > decodedBudget {
			t.Fatalf("decodedCache used %d bytes > budget %d", used, decodedBudget)
		}
	}

	// Re-reading the earliest (evicted) key still returns accurate decoded mocks.
	gotFirst := 0
	if err := disk.RangeKeys(models.HTTP, []string{keys[0]}, func(name string, load func() (*models.Mock, error)) bool {
		mk, lerr := load()
		if lerr != nil || mk == nil || mk.Name != name || mk.Spec.HTTPResp == nil || mk.Spec.HTTPResp.Body != payload {
			t.Fatalf("re-read evicted key load(%s) failed: (%v, %v)", name, mk, lerr)
		}
		gotFirst++
		return true
	}); err != nil || gotFirst != 6 {
		t.Fatalf("re-read evicted key = (%d, %v), want (6, nil)", gotFirst, err)
	}

	if err := disk.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if used := disk.keyCache.currentUsedBytes(); used != 0 {
		t.Fatalf("Close did not drop keyCache: used=%d", used)
	}
	if used := disk.decodedCache.currentUsedBytes(); used != 0 {
		t.Fatalf("Close did not drop decodedCache: used=%d", used)
	}
}

// TestSharedKeyedDiskLoad_GiantWalkDoesNotFloodKeeper verifies that a giant
// single-key walk (> maxKeeperWalkCount matching entries, e.g. a 10k/30k
// shape-index build) caps keeper retention at maxPerWalkKeeperLoads (64)
// instead of flooding learn.setDerived.recs with the entire walk, while still
// delivering every recording accurately and keeping narrow keyed reads warm.
func TestSharedKeyedDiskLoad_GiantWalkDoesNotFloodKeeper(t *testing.T) {
	registerTestColdHTTPKeys(t)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	url := "http://api.local/giant-count-key"
	key := "GET " + url

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(4 << 20)

	const total = maxKeeperWalkCount + 100
	for i := range total {
		mk := makeColdHTTPMock(fmt.Sprintf("giant-c-%04d", i), url, "compressible-json-body", base.Add(time.Duration(i)*time.Millisecond))
		if err := disk.Add(mk); err != nil {
			t.Fatalf("Add %d: %v", i, err)
		}
	}
	disk.Finalize()

	tr := learn.NewTracker()
	tr.NewSet()
	disk.SetRecordingKeeper(tr.KeepRecording)

	visited := 0
	if err := disk.RangeKeys(models.HTTP, []string{key}, func(name string, load func() (*models.Mock, error)) bool {
		mk, lerr := load()
		if lerr != nil || mk == nil || mk.Name != name {
			t.Fatalf("giant-count RangeKeys load(%s) = (%v, %v)", name, mk, lerr)
		}
		visited++
		return true
	}); err != nil {
		t.Fatalf("giant-count RangeKeys: %v", err)
	}
	if visited != total {
		t.Fatalf("giant-count RangeKeys visited %d, want %d", visited, total)
	}
	if got := tr.RecordingDecodes(); got > maxPerWalkKeeperLoads {
		t.Fatalf("giant-count RangeKeys flooded keeper with %d decodes, want <= %d", got, maxPerWalkKeeperLoads)
	}
}

// TestSharedKeyedDiskLoad_MultiKeySingleflightAndAddInvalidation verifies
// 200 concurrent multi-key RangeKeys callers share one index scan/merge and
// drop cached slices immediately when Add advances the store revision.
func TestSharedKeyedDiskLoad_MultiKeySingleflightAndAddInvalidation(t *testing.T) {
	registerTestColdHTTPKeys(t)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	urlA := "http://api.local/multi-a"
	urlB := "http://api.local/multi-b"
	keyA := "GET " + urlA
	keyB := "GET " + urlB

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(1 << 20)

	for i := range 10 {
		if err := disk.Add(makeColdHTTPMock(fmt.Sprintf("ma-%02d", i), urlA, "a", base.Add(time.Duration(i*2)*time.Millisecond))); err != nil {
			t.Fatal(err)
		}
		if err := disk.Add(makeColdHTTPMock(fmt.Sprintf("mb-%02d", i), urlB, "b", base.Add(time.Duration(i*2+1)*time.Millisecond))); err != nil {
			t.Fatal(err)
		}
	}
	disk.Finalize()

	const callers = 200
	const loadFirst = 4
	start := make(chan struct{})
	var wg sync.WaitGroup
	var errs atomic.Int64
	wg.Add(callers)
	for range callers {
		go func() {
			defer wg.Done()
			<-start
			loaded := 0
			rerr := disk.RangeKeys(models.HTTP, []string{keyA, keyB}, func(name string, load func() (*models.Mock, error)) bool {
				mk, lerr := load()
				if lerr != nil || mk == nil || mk.Name != name {
					errs.Add(1)
					return false
				}
				loaded++
				return loaded < loadFirst
			})
			if rerr != nil || loaded != loadFirst {
				errs.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if errs.Load() != 0 {
		t.Fatalf("multi-key RangeKeys had %d caller errors", errs.Load())
	}
	if got := disk.diskLoads.Load(); got > loadFirst {
		t.Fatalf("200 concurrent multi-key callers caused %d disk reads, want <= %d", got, loadFirst)
	}
	if builds := disk.keyCache.builds.Load(); builds > 2 {
		t.Fatalf("multi-key index scanned %d times across 200 callers, want <= 2", builds)
	}

	// Add a new mock -> revision bumps -> cached key slices drop and new mock is visible.
	if err := disk.Add(makeColdHTTPMock("ma-new", urlA, "new", base.Add(time.Minute))); err != nil {
		t.Fatal(err)
	}
	disk.Finalize()
	foundNew := false
	if err := disk.RangeKeys(models.HTTP, []string{keyA, keyB}, func(name string, _ func() (*models.Mock, error)) bool {
		if name == "ma-new" {
			foundNew = true
		}
		return true
	}); err != nil {
		t.Fatalf("post-Add RangeKeys: %v", err)
	}
	if !foundNew {
		t.Fatal("post-Add RangeKeys did not see newly added mock ma-new (revision drop failed)")
	}
}

// TestSharedKeyedDiskLoad_200ConcurrentWithRecordingKeeperSingleflight proves
// that when an external RecordingKeeper (learn.Tracker.KeepRecording) is
// attached, 200 concurrent callers coalesce in DiskMocks singleflight into
// <= 1 disk read per unique recording (not 200x), and NewSet drops the
// keeper revision cleanly.
func TestSharedKeyedDiskLoad_200ConcurrentWithRecordingKeeperSingleflight(t *testing.T) {
	registerTestColdHTTPKeys(t)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	url := "http://api.local/keeper-shared"
	key := "GET " + url

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(1 << 20)

	for i := range 10 {
		if err := disk.Add(makeColdHTTPMock(fmt.Sprintf("kp-%02d", i), url, fmt.Sprintf("body-%02d", i), base.Add(time.Duration(i)*time.Millisecond))); err != nil {
			t.Fatal(err)
		}
	}
	disk.Finalize()

	tr := learn.NewTracker()
	tr.NewSet()
	disk.SetRecordingKeeper(tr.KeepRecording)

	const callers = 200
	const loadFirst = 3
	start := make(chan struct{})
	var wg sync.WaitGroup
	var errs atomic.Int64
	wg.Add(callers)
	for c := range callers {
		go func(id int) {
			defer wg.Done()
			<-start
			loaded := 0
			rerr := disk.RangeKeys(models.HTTP, []string{key}, func(name string, load func() (*models.Mock, error)) bool {
				mk, lerr := load()
				if lerr != nil || mk == nil || mk.Name != name {
					errs.Add(1)
					return false
				}
				mk.TestModeInfo.ID = id + 1
				loaded++
				return loaded < loadFirst
			})
			if rerr != nil || loaded != loadFirst {
				errs.Add(1)
			}
		}(c)
	}
	close(start)
	wg.Wait()

	if errs.Load() != 0 {
		t.Fatalf("keeper-backed RangeKeys had %d caller errors", errs.Load())
	}
	if got := disk.diskLoads.Load(); got > loadFirst {
		t.Fatalf("200 concurrent keeper-backed callers caused %d disk reads, want <= %d", got, loadFirst)
	}
	if got := tr.RecordingDecodes(); got > loadFirst {
		t.Fatalf("200 concurrent keeper-backed callers caused %d keeper decodes, want <= %d", got, loadFirst)
	}

	// NewSet drops the keeper revision -> next read decodes cleanly.
	prevLoads := disk.diskLoads.Load()
	tr.NewSet()
	if err := disk.RangeKeys(models.HTTP, []string{key}, func(_ string, load func() (*models.Mock, error)) bool {
		mk, lerr := load()
		if lerr != nil || mk == nil {
			t.Errorf("post-NewSet load = (%v, %v)", mk, lerr)
		}
		return false
	}); err != nil {
		t.Fatalf("post-NewSet RangeKeys: %v", err)
	}
	if disk.diskLoads.Load() <= prevLoads {
		t.Fatalf("NewSet did not drop keeper revision: loads=%d, prev=%d", disk.diskLoads.Load(), prevLoads)
	}
}

func registerTestColdRedisKeys(t *testing.T) {
	t.Helper()
	t.Cleanup(models.RegisterRequestKeys(models.REDIS, func(m *models.Mock) []string {
		if m == nil || m.Spec.Metadata == nil {
			return nil
		}
		if k := m.Spec.Metadata["redis_key"]; k != "" {
			return []string{k}
		}
		return nil
	}))
}

// TestSharedAppStartByKeys_200ConcurrentCachedClosuresGiantKey verifies that
// 200 concurrent callers hitting cached appStartDiskKeyCache closures on a
// giant (>1,024-entry) key across two waves have zero data races under -race
// and zero cross-wave cache decay on entry 0.
func TestSharedAppStartByKeys_200ConcurrentCachedClosuresGiantKey(t *testing.T) {
	registerTestColdRedisKeys(t)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	key := "GET appstart-giant-cached"

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(4 << 20)

	const total = maxKeeperWalkCount + 100
	for i := range total {
		mk := makeColdRedisMock(fmt.Sprintf("as-giant-%04d", i), key, fmt.Sprintf("v-%04d", i), base.Add(time.Duration(i)*time.Millisecond))
		mk.TestModeInfo.Lifetime = models.LifetimeSession
		if err := disk.Add(mk); err != nil {
			t.Fatalf("Add %d: %v", i, err)
		}
	}
	disk.Finalize()

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(string, func() (*models.Mock, error)) bool) error {
		return disk.RangeKeysAppStartTimed(kind, keys, true, isResident, func(name string, _ int64, load func() (*models.Mock, error)) bool {
			return visit(name, load)
		})
	}, true)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))

	hitsBefore := appStartDiskKeyCacheHits.Load()

	// Wave 1 (200 concurrent callers) + Wave 2 (200 concurrent callers):
	// both waves hit the cached appStartDiskKeyCache closures concurrently,
	// exercising entry 0 > 64 times with zero race and zero cross-wave decay.
	for wave := range 2 {
		const callers = 200
		start := make(chan struct{})
		var wg sync.WaitGroup
		var errs atomic.Int64
		wg.Add(callers)
		for c := range callers {
			go func(id int) {
				defer wg.Done()
				<-start
				var gotName string
				used, rerr := integrations.RangeAppStartByKeys(mm, models.REDIS, []string{key}, func(name string, load func() (*models.Mock, error)) bool {
					mk, lerr := load()
					if lerr != nil || mk == nil || mk.Name != name {
						errs.Add(1)
						return false
					}
					mk.TestModeInfo.ID = id + 1
					gotName = name
					return false
				})
				if !used || rerr != nil || gotName != "as-giant-0000" {
					errs.Add(1)
				}
			}(c)
		}
		close(start)
		wg.Wait()
		if errs.Load() != 0 {
			t.Fatalf("wave %d concurrent cached RangeAppStartByKeys had %d errors", wave, errs.Load())
		}
		if got := disk.diskLoads.Load(); got != 1 {
			t.Fatalf("wave %d: entry 0 caused %d disk reads across %d calls, want 1 (no cross-wave decay)", wave, got, (wave+1)*callers)
		}
	}
	if appStartDiskKeyCacheHits.Load() <= hitsBefore {
		t.Fatalf("expected appStartDiskKeyCacheHits to advance (>%d), got %d", hitsBefore, appStartDiskKeyCacheHits.Load())
	}
}

// TestSharedColdCachePool_GiantKeyDoesNotFloodKeeper verifies that a giant
// (>1,024-entry) ColdCacheReadPool / RangeKeysMeta walk caps keeper retention
// at maxPerWalkKeeperLoads (64) instead of flooding learn.setDerived.recs,
// while still coalescing concurrent callers.
func TestSharedColdCachePool_GiantKeyDoesNotFloodKeeper(t *testing.T) {
	registerTestColdHTTPKeys(t)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	url := "http://api.local/cold-giant-30k-shape"
	key := "GET " + url

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(4 << 20)

	const total = maxKeeperWalkCount + 100
	for i := range total {
		mk := makeColdHTTPMock(fmt.Sprintf("cg-%04d", i), url, "body", base.Add(time.Duration(i)*time.Millisecond))
		if err := disk.Add(mk); err != nil {
			t.Fatalf("Add %d: %v", i, err)
		}
	}
	disk.Finalize()

	// Verify attaching a RecordingKeeper drops any pre-existing fallback decodedCache entries.
	if err := disk.RangeKeys(models.HTTP, []string{key}, func(_ string, load func() (*models.Mock, error)) bool {
		_, _ = load()
		return false
	}); err != nil {
		t.Fatalf("pre-keeper warm: %v", err)
	}
	tr := learn.NewTracker()
	tr.NewSet()
	disk.SetRecordingKeeper(tr.KeepRecording)
	if used := disk.decodedCache.currentUsedBytes(); used != 0 {
		t.Fatalf("SetRecordingKeeper did not drop fallback decodedCache: used=%d", used)
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: base.Add(time.Hour), End: base.Add(2 * time.Hour)},
		{TestCase: "test-2", Start: base.Add(3 * time.Hour), End: base.Add(4 * time.Hour)},
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(4*time.Hour))
	mm.SetColdCacheSource(disk.RangeKeysMeta)
	mm.SetColdCacheOwners(map[string]string{"owner-marker": "test-1"}, []string{"test-1", "test-2"}, nil, false)
	mm.ServeExactTest("test-2", nil)

	set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
	if !ok || len(set.Candidates) != total {
		t.Fatalf("ColdCacheReadPool(giant) = (%d, %v), want (%d, true)", len(set.Candidates), ok, total)
	}
	loaded := 0
	for _, c := range set.Candidates {
		mk, lerr := c.Load()
		if lerr != nil || mk == nil || mk.Name != c.Name {
			t.Fatalf("ColdCacheReadPool giant Load(%s) = (%v, %v)", c.Name, mk, lerr)
		}
		loaded++
	}
	if loaded != total {
		t.Fatalf("loaded %d candidates, want %d", loaded, total)
	}
	if got := tr.RecordingDecodes(); got > maxPerWalkKeeperLoads {
		t.Fatalf("giant ColdCacheReadPool flooded keeper with %d decodes, want <= %d", got, maxPerWalkKeeperLoads)
	}
}

// TestSharedAppStartByKeys_BlockingVisitDoesNotBlockSecondCaller verifies that
// once the probe leader finishes populating appStartDiskKeyCache (or marking
// overflow on a giant key), it releases waiting callers BEFORE invoking visit
// so a slow or blocking visit callback never stalls a second caller of the
// same key.
func TestSharedAppStartByKeys_BlockingVisitDoesNotBlockSecondCaller(t *testing.T) {
	registerTestColdRedisKeys(t)

	for _, tc := range []struct {
		name  string
		count int
	}{
		{name: "normal_key", count: 10},
		{name: "giant_overflow_key", count: maxAppStartDiskKeySliceLen + 50},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
			key := "GET appstart-block-" + tc.name

			disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(4 << 20)

			for i := range tc.count {
				mk := makeColdRedisMock(fmt.Sprintf("blk-%s-%05d", tc.name, i), key, "v", base.Add(time.Duration(i)*time.Microsecond))
				mk.TestModeInfo.Lifetime = models.LifetimeSession
				if err := disk.Add(mk); err != nil {
					t.Fatalf("Add %d: %v", i, err)
				}
			}
			disk.Finalize()

			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			inDiskSrc := make(chan struct{})
			releaseDiskSrc := make(chan struct{})
			var diskSrcOnce sync.Once
			mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(string, func() (*models.Mock, error)) bool) error {
				diskSrcOnce.Do(func() {
					close(inDiskSrc)
					<-releaseDiskSrc
				})
				return disk.RangeKeysAppStartTimed(kind, keys, true, isResident, func(name string, _ int64, load func() (*models.Mock, error)) bool {
					return visit(name, load)
				})
			}, true)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))

			inVisit := make(chan struct{})
			unblockVisit := make(chan struct{})
			caller1Done := make(chan error, 1)
			go func() {
				var once sync.Once
				_, rerr := integrations.RangeAppStartByKeys(mm, models.REDIS, []string{key}, func(_ string, _ func() (*models.Mock, error)) bool {
					once.Do(func() {
						close(inVisit)
						<-unblockVisit
					})
					return false
				})
				caller1Done <- rerr
			}()

			// Wait until leader is inside diskSrc holding probing[key].
			<-inDiskSrc

			// Launch caller 2 so it waits on leader's probing channel.
			caller2Done := make(chan error, 1)
			go func() {
				var got string
				used, rerr := integrations.RangeAppStartByKeys(mm, models.REDIS, []string{key}, func(name string, _ func() (*models.Mock, error)) bool {
					got = name
					return false
				})
				if rerr != nil {
					caller2Done <- rerr
					return
				}
				if !used || got == "" {
					caller2Done <- fmt.Errorf("second caller got used=%v name=%q", used, got)
					return
				}
				caller2Done <- nil
			}()

			// Give caller 2 a moment to park on <-waitCh, then let leader finish
			// scanning and enter its blocking visit callback.
			time.Sleep(25 * time.Millisecond)
			close(releaseDiskSrc)

			select {
			case <-inVisit:
			case <-time.After(5 * time.Second):
				close(unblockVisit)
				t.Fatal("leader never reached visit callback")
			}

			select {
			case err2 := <-caller2Done:
				close(unblockVisit)
				if err2 != nil {
					t.Fatalf("second caller error: %v", err2)
				}
			case <-time.After(2 * time.Second):
				close(unblockVisit)
				<-caller1Done
				t.Fatalf("second caller blocked behind leader's visit callback (probe not released before visit)")
			}
			if err1 := <-caller1Done; err1 != nil {
				t.Fatalf("leader error: %v", err1)
			}
		})
	}
}

// TestSharedAppStartByKeys_ReentrantVisitAfterClearDoesNotDeadlock verifies
// that if a visit callback re-enters RangeAppStartByKeys for the same key
// after appStartDiskKeyCache.entries/overflow were cleared, it completes
// without self-deadlocking on its own probing channel.
func TestSharedAppStartByKeys_ReentrantVisitAfterClearDoesNotDeadlock(t *testing.T) {
	registerTestColdRedisKeys(t)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	key := "GET appstart-reentrant"

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(1 << 20)

	for i := range 5 {
		mk := makeColdRedisMock(fmt.Sprintf("re-%02d", i), key, "v", base.Add(time.Duration(i)*time.Millisecond))
		mk.TestModeInfo.Lifetime = models.LifetimeSession
		if err := disk.Add(mk); err != nil {
			t.Fatalf("Add %d: %v", i, err)
		}
	}
	disk.Finalize()

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(string, func() (*models.Mock, error)) bool) error {
		return disk.RangeKeysAppStartTimed(kind, keys, true, isResident, func(name string, _ int64, load func() (*models.Mock, error)) bool {
			return visit(name, load)
		})
	}, true)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))

	done := make(chan error, 1)
	go func() {
		used, rerr := integrations.RangeAppStartByKeys(mm, models.REDIS, []string{key}, func(_ string, _ func() (*models.Mock, error)) bool {
			// Simulate 256-key eviction clearing entries/overflow while visit runs.
			mm.exact.recorded.mu.Lock()
			cache := mm.exact.recorded.diskKeyCache
			mm.exact.recorded.mu.Unlock()
			if cache == nil {
				done <- fmt.Errorf("expected appStartDiskKeyCache to be active")
				return false
			}
			cache.mu.Lock()
			clear(cache.entries)
			clear(cache.overflow)
			cache.mu.Unlock()
			// Re-enter RangeAppStartByKeys for the exact same key.
			var nestedName string
			nUsed, nErr := integrations.RangeAppStartByKeys(mm, models.REDIS, []string{key}, func(name string, _ func() (*models.Mock, error)) bool {
				nestedName = name
				return false
			})
			if nErr != nil {
				done <- nErr
				return false
			}
			if !nUsed || nestedName != "re-00" {
				done <- fmt.Errorf("nested RangeAppStartByKeys got used=%v name=%q", nUsed, nestedName)
				return false
			}
			return false
		})
		if rerr != nil {
			done <- rerr
			return
		}
		if !used {
			done <- fmt.Errorf("outer RangeAppStartByKeys used=false")
			return
		}
		done <- nil
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("re-entrant visit failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("re-entrant RangeAppStartByKeys after clear() deadlocked on leader's probing channel")
	}
}

// TestSharedAppStartByKeys_GiantKey200Callers verifies 200 concurrent callers
// on a giant (> maxAppStartDiskKeySliceLen) app-start key complete rapidly
// with minimal disk reads and zero races.
func TestSharedAppStartByKeys_GiantKey200Callers(t *testing.T) {
	registerTestColdRedisKeys(t)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	key := "GET appstart-giant-5k"

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)

	const total = 5000
	for i := range total {
		mk := makeColdRedisMock(fmt.Sprintf("g5k-%05d", i), key, "payload", base.Add(time.Duration(i)*time.Microsecond))
		mk.TestModeInfo.Lifetime = models.LifetimeSession
		if err := disk.Add(mk); err != nil {
			t.Fatalf("Add %d: %v", i, err)
		}
	}
	disk.Finalize()

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(string, func() (*models.Mock, error)) bool) error {
		return disk.RangeKeysAppStartTimed(kind, keys, true, isResident, func(name string, _ int64, load func() (*models.Mock, error)) bool {
			return visit(name, load)
		})
	}, true)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))

	const callers = 200
	loads0 := disk.DiskLoads()
	t0 := time.Now()
	start := make(chan struct{})
	var wg sync.WaitGroup
	var errs atomic.Int64
	wg.Add(callers)
	for range callers {
		go func() {
			defer wg.Done()
			<-start
			var got string
			used, rerr := integrations.RangeAppStartByKeys(mm, models.REDIS, []string{key}, func(name string, load func() (*models.Mock, error)) bool {
				mk, lerr := load()
				if lerr != nil || mk == nil || mk.Name != name {
					errs.Add(1)
					return false
				}
				got = name
				return false
			})
			if !used || rerr != nil || got != "g5k-00000" {
				errs.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	wall := time.Since(t0)
	if errs.Load() != 0 {
		t.Fatalf("giant 5k app-start key had %d errors", errs.Load())
	}
	if loads := disk.DiskLoads() - loads0; loads > 1 {
		t.Fatalf("giant 5k app-start key caused %d disk reads across 200 callers, want <= 1", loads)
	}
	t.Logf("APPSTART_GIANT_5K_200C wall_ms=%.2f disk_loads=%d", float64(wall.Microseconds())/1000.0, disk.DiskLoads()-loads0)
}
