package proxy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/starts"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func registerTestColdHTTPKeys(t *testing.T) {
	t.Helper()
	t.Cleanup(models.RegisterRequestKeys(models.HTTP, func(m *models.Mock) []string {
		if m == nil || m.Spec.HTTPReq == nil {
			return nil
		}
		return []string{string(m.Spec.HTTPReq.Method) + " " + m.Spec.HTTPReq.URL}
	}))
}

func makeColdHTTPMock(name, url, body string, at time.Time) *models.Mock {
	return &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method:     "GET",
				URL:        url,
				ProtoMajor: 1,
				ProtoMinor: 1,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       body,
			},
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimePerTest,
			LifetimeDerived: true,
		},
	}
}

func makeColdRedisMock(name, key, payload string, at time.Time) *models.Mock {
	return &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    name,
		Kind:    models.REDIS,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "redis_key": key},
			GenericResponses: []models.Payload{{
				Message: []models.OutputBinary{{Type: "utf-8", Data: payload}},
			}},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimePerTest,
			LifetimeDerived: true,
		},
	}
}

// TestColdCacheReadPool_UnownedPlacedByRecordedTime verifies that unowned
// recordings are placed chronologically among test windows by recorded time:
// only recordings strictly before the first test are start-up; recordings
// between tests get placed in their chronological slot and report
// "recorded between tests".
func TestColdCacheReadPool_UnownedPlacedByRecordedTime(t *testing.T) {
	registerTestColdHTTPKeys(t)

	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	url := "http://config.local/flags"
	key := "GET " + url

	refreshA := makeColdHTTPMock("refresh-a", url, "value-A", base.Add(5*time.Second))
	t2Own := makeColdHTTPMock("mock-t2", url, "value-T2", base.Add(25*time.Second))
	refreshB := makeColdHTTPMock("refresh-b", url, "value-B", base.Add(89*time.Second))

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	for _, m := range []*models.Mock{refreshA, t2Own, refreshB} {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	disk.Finalize()

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	windows := make([]models.TestWindow, 0, 9)
	order := make([]string, 0, 9)
	for i := 1; i <= 9; i++ {
		id := fmt.Sprintf("test-%d", i)
		order = append(order, id)
		start := base.Add(time.Duration(i*10) * time.Second)
		windows = append(windows, models.TestWindow{
			TestCase: id,
			Start:    start,
			End:      start.Add(8 * time.Second),
		})
	}
	mm.SeedRecordedWindows(windows)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.SetColdCacheSource(disk.RangeKeysMeta)
	mm.SetColdCacheOwners(map[string]string{"mock-t2": "test-2"}, order, nil, false)

	// Test 2 reads cold -> must get refresh-a (start-up), NOT refresh-b (after test 8).
	mm.ServeExactTest("test-2", []*models.Mock{t2Own})
	set2, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
	if !ok {
		t.Fatal("ColdCacheReadPool(test-2) = false, want true")
	}
	var winner2 integrations.ColdCacheCandidate
	set2.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
		winner2 = c
		return false
	})
	if winner2.Name != "refresh-a" || winner2.OwnerTest != "" {
		t.Fatalf("test-2 winner = (%q, owner=%q), want (refresh-a, \"\")", winner2.Name, winner2.OwnerTest)
	}
	if msg := integrations.FormatColdCacheReadMessage(winner2.OwnerTest); msg != "answered from a start-up recording" {
		t.Fatalf("test-2 notice = %q, want start-up message", msg)
	}

	// Test 9 reads cold -> must get refresh-b (after test 8), NOT test-2's old recording.
	mm.ServeExactTest("test-9", nil)
	set9, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
	if !ok {
		t.Fatal("ColdCacheReadPool(test-9) = false, want true")
	}
	var winner9 integrations.ColdCacheCandidate
	set9.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
		winner9 = c
		return false
	})
	if winner9.Name != "refresh-b" || winner9.OwnerTest != integrations.ColdCacheBetweenTests {
		t.Fatalf("test-9 winner = (%q, owner=%q), want (refresh-b, %q)", winner9.Name, winner9.OwnerTest, integrations.ColdCacheBetweenTests)
	}
	if msg := integrations.FormatColdCacheReadMessage(winner9.OwnerTest); !strings.Contains(msg, "recorded between tests") {
		t.Fatalf("test-9 notice = %q, want substring %q", msg, "recorded between tests")
	}
	loaded, err := winner9.Load()
	if err != nil || loaded == nil || loaded.Spec.HTTPResp == nil || loaded.Spec.HTTPResp.Body != "value-B" {
		t.Fatalf("winner9.Load() = (%+v, %v), want body value-B", loaded, err)
	}
	if first := integrations.RecordColdCacheRead(mm, models.HTTP, "GET /flags", winner9.OwnerTest, winner9.Name); !first {
		t.Fatal("RecordColdCacheRead first = false, want true")
	}
	served, notices := mm.ColdCacheStats()
	if !slices.Equal(served, []string{"refresh-b"}) {
		t.Fatalf("ColdCacheStats served = %v, want [refresh-b]", served)
	}
	if len(notices) != 1 || !strings.Contains(notices[0].Message, "recorded between tests") {
		t.Fatalf("ColdCacheStats notices = %+v, want recorded between tests", notices)
	}
}

// TestColdCacheReadPool_AbsentOwnersFailsClosed verifies that when
// ExactServing.Owners is absent (e.g., an older strict replayer),
// ColdCacheReadPool returns ok=false.
func TestColdCacheReadPool_AbsentOwnersFailsClosed(t *testing.T) {
	registerTestColdHTTPKeys(t)

	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	url := "http://api.local/cfg"
	key := "GET " + url

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	if err := disk.Add(makeColdHTTPMock("mock-1", url, "v1", base)); err != nil {
		t.Fatal(err)
	}
	disk.Finalize()

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.SetColdCacheSource(disk.RangeKeysMeta)
	mm.ServeExactTest("test-2", nil)

	// Never called SetColdCacheOwners -> ok=false.
	if set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key}); ok || len(set.Candidates) != 0 {
		t.Fatalf("ColdCacheReadPool(no owners) = (%+v, %v), want (zero, false)", set, ok)
	}
	// Explicit empty owners map (older strict replayer) -> ok=false.
	mm.SetColdCacheOwners(nil, []string{"test-1", "test-2"}, nil, false)
	if set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key}); ok || len(set.Candidates) != 0 {
		t.Fatalf("ColdCacheReadPool(empty owners) = (%+v, %v), want (zero, false)", set, ok)
	}
}

// TestColdCacheReadPool_ExclusionsAndDisallowedKinds verifies that the store
// drops IsUndelivered, IsMessageDelivery, IsAsync, IsAsyncLane, and
// IsProtocolPhase recordings, keeps non-excluded worker-scope READ recordings
// eligible in ColdCacheReadPool, and returns ok=false for gRPC, Kafka, and
// Pulsar kinds.
func TestColdCacheReadPool_ExclusionsAndDisallowedKinds(t *testing.T) {
	registerTestColdHTTPKeys(t)

	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	url := "http://api.local/data"
	key := "GET " + url

	eligible := makeColdHTTPMock("mock-eligible", url, "ok", base.Add(1*time.Second))

	undelivered := makeColdHTTPMock("mock-undelivered", url, "bad", base.Add(2*time.Second))
	undelivered.MarkUndelivered()

	delivery := makeColdHTTPMock("mock-delivery", url, "bad", base.Add(3*time.Second))
	delivery.MarkMessageDelivery()

	asyncMock := makeColdHTTPMock("mock-async", url, "bad", base.Add(4*time.Second))
	asyncMock.Spec.Async = &models.AsyncMeta{}

	asyncLane := makeColdHTTPMock("mock-async-lane", url, "bad", base.Add(5*time.Second))
	asyncLane.TestModeInfo.IsAsyncLane = true

	protoPhase := makeColdHTTPMock("mock-proto", url, "bad", base.Add(6*time.Second))
	protoPhase.Spec.Metadata["type"] = "config"

	workerMock := makeColdHTTPMock("mock-worker", url, "ok-worker", base.Add(7*time.Second))

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(1 << 20)
	for _, m := range []*models.Mock{eligible, undelivered, delivery, asyncMock, asyncLane, protoPhase, workerMock} {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	disk.Finalize()

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.SetColdCacheSource(disk.RangeKeysMeta)
	mm.SetColdCacheOwners(
		map[string]string{
			"mock-eligible":    "test-1",
			"mock-undelivered": "test-1",
			"mock-delivery":    "test-1",
			"mock-async":       "test-1",
			"mock-async-lane":  "test-1",
			"mock-proto":       "test-1",
		},
		[]string{"test-1", "test-2"},
		[]string{"mock-worker"},
		false,
	)
	mm.ServeExactTest("test-2", nil)

	set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
	if !ok {
		t.Fatal("ColdCacheReadPool(HTTP) = false, want true")
	}
	names := make([]string, len(set.Candidates))
	for i, c := range set.Candidates {
		names[i] = c.Name
	}
	if !slices.Equal(names, []string{"mock-worker", "mock-eligible"}) {
		t.Fatalf("offered candidates = %v, want [mock-worker mock-eligible] (excluding undelivered/delivery/async/proto)", names)
	}
	if disk.DiskLoads() != 0 {
		t.Fatalf("DiskLoads = %d before Load(), want 0 (metadata-only filter)", disk.DiskLoads())
	}

	for _, kind := range []models.Kind{models.GRPC_EXPORT, models.KAFKA, models.Kind("pulsar"), models.Kind("Pulsar"), models.Kind("grpc")} {
		if got, ok := mm.ColdCacheReadPool(kind, []string{key}); ok || len(got.Candidates) != 0 {
			t.Fatalf("ColdCacheReadPool(%q) = (%+v, %v), want (zero, false)", kind, got, ok)
		}
	}
}

// TestColdCacheReadPool_DiskReadErrorLoggedOnceAndNotCached verifies that a
// failed disk key-index read logs a warning once per set, never caches an
// incomplete list, and returns ok=false.
func TestColdCacheReadPool_DiskReadErrorLoggedOnceAndNotCached(t *testing.T) {
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	core, logs := observer.New(zap.WarnLevel)
	mm := NewMockManager(nil, nil, zap.New(core))
	t.Cleanup(mm.Close)

	var calls atomic.Int32
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.SetColdCacheOwners(map[string]string{"mock-1": "test-1"}, []string{"test-1", "test-2"}, nil, false)
	mm.SetColdCacheSource(func(kind models.Kind, keys []string, visit func(agent.ColdCacheEntry) bool) error {
		n := calls.Add(1)
		// Emit one partial entry before failing on the first 2 calls.
		visit(agent.ColdCacheEntry{
			Name:       "mock-1",
			RecordedAt: base,
			Key:        keys[0],
			Load:       func() (*models.Mock, error) { return &models.Mock{Name: "mock-1", Kind: kind}, nil },
		})
		if n <= 2 {
			return errors.New("simulated disk read I/O error")
		}
		return nil
	})
	mm.ServeExactTest("test-2", nil)

	if set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{"GET /cfg"}); ok || len(set.Candidates) != 0 {
		t.Fatalf("1st call on disk error = (%+v, %v), want (zero, false)", set, ok)
	}
	if mm.coldCacheCachedKeyCount() != 0 {
		t.Fatalf("incomplete list was cached: cachedKeys=%d, want 0", mm.coldCacheCachedKeyCount())
	}
	if set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{"GET /cfg"}); ok || len(set.Candidates) != 0 {
		t.Fatalf("2nd call on disk error = (%+v, %v), want (zero, false)", set, ok)
	}
	if logs.Len() != 1 {
		t.Fatalf("warning log count = %d, want 1 (logged once per set)", logs.Len())
	}

	// 3rd call succeeds: proves nothing incomplete was cached and lookup recovers.
	set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{"GET /cfg"})
	if !ok || len(set.Candidates) != 1 || set.Candidates[0].Name != "mock-1" {
		t.Fatalf("3rd call after recovery = (%+v, %v), want [mock-1], true", set, ok)
	}
}

// TestColdCacheReadPool_SingleflightAndSharedAcrossWorkers verifies
// singleflight deduplication on concurrent first misses, cache & stats sharing
// across Proxy worker MockManagers through real Proxy staging/ServeInstance
// (including a late-joining worker replaying "session" + "mocksWindow" mid-set
// without wiping shared cache/stats or thrashing recordedSetGen), and complete
// drop at ResetForReplaySession and MockManager.Close.
func TestColdCacheReadPool_SingleflightAndSharedAcrossWorkers(t *testing.T) {
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	p := New(zap.NewNop(), nil, &config.Config{})
	run := p.shareWindows(NewMockManager(nil, nil, zap.NewNop()))
	t.Cleanup(run.Close)
	p.setMockManager(run)
	t.Cleanup(p.endInstances)

	var sourceCalls atomic.Int32
	enter := make(chan struct{}, 16)
	release := make(chan struct{})

	// Stage through real Proxy.stage ("session" + "mocksWindow" + owners + source)
	// so ServeInstance replays the exact same staging closures as production.
	p.stage(run, "session", func(m *MockManager) {
		m.ResetForReplaySession()
		m.ArmSetFence()
	})
	if err := p.SetMocksWithWindow(context.Background(), nil, nil, models.BaseTime, base.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := p.SetColdCacheOwners(map[string]string{"mock-1": "test-1"}, []string{"test-1", "test-2"}, nil, false); err != nil {
		t.Fatal(err)
	}
	if err := p.SetColdCacheSource(func(kind models.Kind, keys []string, visit func(agent.ColdCacheEntry) bool) error {
		if sourceCalls.Add(1) == 1 {
			enter <- struct{}{}
			<-release
		}
		visit(agent.ColdCacheEntry{
			Name:       "mock-1",
			RecordedAt: base,
			Key:        keys[0],
			Load:       func() (*models.Mock, error) { return &models.Mock{Name: "mock-1", Kind: kind}, nil },
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	run.ServeExactTest("test-2", nil)
	es1, err := p.ServeInstance(1)
	if err != nil {
		t.Fatalf("ServeInstance(1): %v", err)
	}
	if err := es1.ServeExactTest("test-2", nil); err != nil {
		t.Fatal(err)
	}
	wm1 := p.instanceManager(1)
	if wm1.RecordedSetGen() != run.RecordedSetGen() || run.RecordedSetGen() == 0 {
		t.Fatalf("worker 1 RecordedSetGen = %d, run = %d (must match and be > 0 without manual sync)",
			wm1.RecordedSetGen(), run.RecordedSetGen())
	}

	const goroutines = 16
	var wg sync.WaitGroup
	errs := make(chan error, goroutines)
	for i := 0; i < goroutines; i++ {
		mgr := run
		if i%2 == 1 {
			mgr = wm1
		}
		wg.Add(1)
		go func(m *MockManager) {
			defer wg.Done()
			set, ok := integrations.ColdCacheReadPool(m, models.HTTP, []string{"GET /shared"})
			if !ok || len(set.Candidates) != 1 || set.Candidates[0].Name != "mock-1" {
				errs <- fmt.Errorf("got (%+v, %v), want [mock-1], true", set, ok)
			}
		}(mgr)
	}
	<-enter
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	if got := sourceCalls.Load(); got != 1 {
		t.Fatalf("concurrent first-miss sourceCalls = %d, want 1 (singleflight)", got)
	}
	if got := run.coldCacheIndexBuilds(); got != 1 {
		t.Fatalf("shared indexBuilds = %d, want 1", got)
	}

	// Recording a cold read on worker 1 is visible from Proxy.ColdCacheStats.
	if !integrations.RecordColdCacheRead(wm1, models.HTTP, "GET /shared", "test-1", "mock-1") {
		t.Fatal("RecordColdCacheRead on worker 1 = false, want true")
	}

	// Join worker 2 MID-SET: replaying "session" (ResetForReplaySession +
	// ArmSetFence) and "mocksWindow" onto wm2 MUST NOT wipe run's shared
	// index, servedNames, or notices, and wm2 must share run's RecordedSetGen.
	es2, err := p.ServeInstance(2)
	if err != nil {
		t.Fatalf("ServeInstance(2) mid-set: %v", err)
	}
	if err := es2.ServeExactTest("test-2", nil); err != nil {
		t.Fatal(err)
	}
	wm2 := p.instanceManager(2)
	if wm2.RecordedSetGen() != run.RecordedSetGen() {
		t.Fatalf("mid-set worker 2 RecordedSetGen = %d, want %d", wm2.RecordedSetGen(), run.RecordedSetGen())
	}

	served, notices, err := p.ColdCacheStats()
	if err != nil || !slices.Equal(served, []string{"mock-1"}) || len(notices) != 1 {
		t.Fatalf("Proxy.ColdCacheStats() after mid-set ServeInstance(2) = (%v, %+v, %v), want [mock-1] + 1 notice", served, notices, err)
	}
	if run.coldCacheCachedKeyCount() != 1 {
		t.Fatalf("mid-set ServeInstance(2) wiped shared cache: cachedKeys = %d, want 1", run.coldCacheCachedKeyCount())
	}

	// Alternating reads across run, wm1, and wm2 must reuse the single shared
	// index without thrashing cacheGen or rebuilding.
	for round := 0; round < 6; round++ {
		for _, mgr := range []*MockManager{run, wm1, wm2} {
			set, ok := integrations.ColdCacheReadPool(mgr, models.HTTP, []string{"GET /shared"})
			if !ok || len(set.Candidates) != 1 || set.Candidates[0].Name != "mock-1" {
				t.Fatalf("alternating read round %d = (%+v, %v), want [mock-1], true", round, set, ok)
			}
		}
	}
	if got := sourceCalls.Load(); got != 1 {
		t.Fatalf("alternating run/wm1/wm2 sourceCalls = %d, want 1 (zero thrashing)", got)
	}
	if got := run.coldCacheIndexBuilds(); got != 1 {
		t.Fatalf("alternating run/wm1/wm2 indexBuilds = %d, want 1", got)
	}

	// Stopping worker 1 leaves worker 2's shared cache intact.
	if err := p.StopServingInstance(1); err != nil {
		t.Fatal(err)
	}
	if wm2.coldCacheCachedKeyCount() == 0 {
		t.Fatal("StopServingInstance(1) unexpectedly wiped sibling worker 2's shared cache")
	}

	// Set end (ResetForReplaySession) drops cached index and stats.
	run.ResetForReplaySession()
	if run.coldCacheCachedKeyCount() != 0 {
		t.Fatalf("after ResetForReplaySession cachedKeys = %d, want 0", run.coldCacheCachedKeyCount())
	}
	servedAfter, noticesAfter := run.ColdCacheStats()
	if len(servedAfter) != 0 || len(noticesAfter) != 0 {
		t.Fatalf("after ResetForReplaySession stats = (%v, %+v), want empty", servedAfter, noticesAfter)
	}

	// Standalone MockManager.Close drops cache completely.
	standalone := NewMockManager(nil, nil, zap.NewNop())
	standalone.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	standalone.SetColdCacheOwners(map[string]string{"mock-1": "test-1"}, []string{"test-1", "test-2"}, nil, false)
	standalone.SetColdCacheSource(func(kind models.Kind, keys []string, visit func(agent.ColdCacheEntry) bool) error {
		visit(agent.ColdCacheEntry{Name: "mock-1", RecordedAt: base, Key: keys[0], Load: func() (*models.Mock, error) { return &models.Mock{Name: "mock-1"}, nil }})
		return nil
	})
	standalone.ServeExactTest("test-2", nil)
	if _, ok := integrations.ColdCacheReadPool(standalone, models.HTTP, []string{"GET /x"}); !ok {
		t.Fatal("standalone ColdCacheReadPool = false, want true")
	}
	if standalone.coldCacheCachedKeyCount() != 1 {
		t.Fatalf("standalone cachedKeys = %d, want 1", standalone.coldCacheCachedKeyCount())
	}
	sharedPtr := standalone.coldCache.shared.Load()
	standalone.Close()
	if standalone.coldCache.shared.Load() != nil {
		t.Fatal("standalone.Close() retained shared pointer")
	}
	sharedPtr.mu.RLock()
	remaining := len(sharedPtr.byKey) + len(sharedPtr.setMetaByKind) + len(sharedPtr.pivots)
	sharedPtr.mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("standalone.Close() left %d cached entries, want 0", remaining)
	}
}

// TestColdCacheReadPool_HeldScopeMovedRefusesPoolAndNotice verifies that once
// a heldScope's staging moves, ColdCacheReadPool returns ok=false and
// RecordColdCacheRead returns false without polluting the next set.
func TestColdCacheReadPool_HeldScopeMovedRefusesPoolAndNotice(t *testing.T) {
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.SetColdCacheOwners(map[string]string{"mock-1": "test-1"}, []string{"test-1", "test-2"}, nil, false)
	mm.SetColdCacheSource(func(kind models.Kind, keys []string, visit func(agent.ColdCacheEntry) bool) error {
		visit(agent.ColdCacheEntry{Name: "mock-1", RecordedAt: base, Key: keys[0], Load: func() (*models.Mock, error) { return &models.Mock{Name: "mock-1"}, nil }})
		return nil
	})
	mm.ServeExactTest("test-2", nil)

	call := mm.MarkCallRound()
	held, _ := mm.HoldToRound(call)

	if set, ok := integrations.ColdCacheReadPool(held, models.HTTP, []string{"GET /cfg"}); !ok || len(set.Candidates) != 1 {
		t.Fatalf("held ColdCacheReadPool before move = (%+v, %v), want 1 candidate", set, ok)
	}

	// Simulate next set staging moving the epoch.
	mm.ResetForReplaySession()
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))

	if set, ok := integrations.ColdCacheReadPool(held, models.HTTP, []string{"GET /cfg"}); ok || len(set.Candidates) != 0 {
		t.Fatalf("held ColdCacheReadPool after move = (%+v, %v), want (zero, false)", set, ok)
	}
	if recorded := integrations.RecordColdCacheRead(held, models.HTTP, "GET /cfg", "test-1", "mock-1"); recorded {
		t.Fatal("held RecordColdCacheRead after move = true, want false")
	}
	served, notices := mm.ColdCacheStats()
	if len(served) != 0 || len(notices) != 0 {
		t.Fatalf("late moved call polluted next set stats: served=%v notices=%+v", served, notices)
	}
}

// TestColdCacheReadPool_TwoProcessesNoCrossShareAndRevGuards verifies
// isolation across two processes (svc1#1 and svc2#1) through the real
// MockManager in BOTH orders, and verifies that rev == 0 and non-kept
// revisions (!KeptGeneration(rev)) never read or write the shared cache.
func TestColdCacheReadPool_TwoProcessesNoCrossShareAndRevGuards(t *testing.T) {
	registerTestColdHTTPKeys(t)
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	url := "http://api.local/item"
	key := "GET " + url

	for _, order := range [][]string{{"svc1#1", "svc2#1"}, {"svc2#1", "svc1#1"}} {
		t.Run("kept_rev_order_"+order[0]+"_then_"+order[1], func(t *testing.T) {
			disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			for _, m := range []*models.Mock{
				makeColdHTTPMock("svc1-m1", url, "from-svc1", base.Add(1*time.Second)),
				makeColdHTTPMock("svc2-m1", url, "from-svc2", base.Add(2*time.Second)),
			} {
				if err := disk.Add(m); err != nil {
					t.Fatal(err)
				}
			}
			disk.Finalize()

			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
			mm.SetColdCacheSource(disk.RangeKeysMeta)
			mm.SetPoolOwners(map[string]string{
				"svc1-m1": "svc1#1",
				"svc2-m1": "svc2#1",
			})
			mm.SetColdCacheOwners(
				map[string]string{"svc1-m1": "svc1::t1", "svc2-m1": "svc2::t1"},
				[]string{"svc1::t1", "svc1::t2", "svc2::t1", "svc2::t2"},
				nil,
				true,
			)

			for _, proc := range order {
				mm.ServeExactPool(proc, nil)
				openTest := "svc1::t2"
				wantName := "svc1-m1"
				if proc == "svc2#1" {
					openTest = "svc2::t2"
					wantName = "svc2-m1"
				}
				mm.ServeExactTest(openTest, nil)
				set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
				if !ok {
					t.Fatalf("proc %s: ColdCacheReadPool = false, want true", proc)
				}
				if set.Rev == 0 || !integrations.KeptGeneration(set.Rev) {
					t.Fatalf("proc %s: Rev=%d, want non-zero KeptGeneration", proc, set.Rev)
				}
				if len(set.Candidates) != 1 || set.Candidates[0].Name != wantName {
					t.Fatalf("proc %s: candidates = %+v, want only %s", proc, set.Candidates, wantName)
				}
			}
		})

		t.Run("rev_zero_never_caches_"+order[0]+"_then_"+order[1], func(t *testing.T) {
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			// recordedSetGen stays 0 (no BaseTime staging): must NOT cache.
			mm.SetPoolOwners(map[string]string{"svc1-m1": "svc1#1", "svc2-m1": "svc2#1"})
			mm.SetColdCacheOwners(
				map[string]string{"svc1-m1": "svc1::t1", "svc2-m1": "svc2::t1"},
				[]string{"svc1::t1", "svc1::t2", "svc2::t1", "svc2::t2"},
				nil,
				true,
			)
			mm.SetColdCacheSource(func(kind models.Kind, keys []string, visit func(agent.ColdCacheEntry) bool) error {
				visit(agent.ColdCacheEntry{Name: "svc1-m1", RecordedAt: base.Add(time.Second), Key: keys[0], Load: func() (*models.Mock, error) { return &models.Mock{Name: "svc1-m1"}, nil }})
				visit(agent.ColdCacheEntry{Name: "svc2-m1", RecordedAt: base.Add(2 * time.Second), Key: keys[0], Load: func() (*models.Mock, error) { return &models.Mock{Name: "svc2-m1"}, nil }})
				return nil
			})
			for _, proc := range order {
				mm.ServeExactPool(proc, nil)
				openTest := "svc1::t2"
				wantName := "svc1-m1"
				if proc == "svc2#1" {
					openTest = "svc2::t2"
					wantName = "svc2-m1"
				}
				mm.ServeExactTest(openTest, nil)
				set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
				if !ok || set.Rev != 0 {
					t.Fatalf("proc %s rev=0: got (Rev=%d, ok=%v), want (0, true)", proc, set.Rev, ok)
				}
				if len(set.Candidates) != 1 || set.Candidates[0].Name != wantName {
					t.Fatalf("proc %s rev=0: candidates = %+v, want only %s", proc, set.Candidates, wantName)
				}
			}
			if mm.coldCacheCachedKeyCount() != 0 || mm.coldCacheIndexBuilds() != 0 {
				t.Fatalf("rev=0 populated cache: cachedKeys=%d builds=%d, want 0, 0",
					mm.coldCacheCachedKeyCount(), mm.coldCacheIndexBuilds())
			}
		})
	}

	t.Run("non_kept_elsewhere_rev_never_caches", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
		mm.SetColdCacheOwners(map[string]string{"m1": "test-1"}, []string{"test-1", "test-2", "test-3"}, nil, false)
		mm.SetColdCacheSource(func(kind models.Kind, keys []string, visit func(agent.ColdCacheEntry) bool) error {
			visit(agent.ColdCacheEntry{Name: "m1", RecordedAt: base, Key: keys[0], Load: func() (*models.Mock, error) { return &models.Mock{Name: "m1"}, nil }})
			return nil
		})
		mm.ServeExactTest("test-2", nil)
		call := mm.MarkCallRound()
		held, _ := mm.HoldToRound(call)
		// Switching to test-3 puts held into elsewhere() -> non-kept Rev.
		mm.ServeExactTest("test-3", nil)
		set, ok := integrations.ColdCacheReadPool(held, models.HTTP, []string{key})
		if !ok {
			t.Fatal("held elsewhere ColdCacheReadPool = false, want true")
		}
		if integrations.KeptGeneration(set.Rev) {
			t.Fatalf("held elsewhere Rev = %d, want !KeptGeneration", set.Rev)
		}
		if mm.coldCacheCachedKeyCount() != 0 {
			t.Fatalf("non-kept rev cached %d keys, want 0", mm.coldCacheCachedKeyCount())
		}
	})

	t.Run("non_kept_elsewhere_scoped_never_caches", func(t *testing.T) {
		starts.Default.Reset()
		t.Cleanup(starts.Default.Reset)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
		mm.SetExactMatching(true)
		mm.SetColdCacheOwners(map[string]string{"m1": "test-1"}, []string{"test-1", "test-2", "test-3"}, nil, false)
		mm.SetColdCacheSource(func(kind models.Kind, keys []string, visit func(agent.ColdCacheEntry) bool) error {
			visit(agent.ColdCacheEntry{Name: "m1", RecordedAt: base, Key: keys[0], Load: func() (*models.Mock, error) { return &models.Mock{Name: "m1"}, nil }})
			return nil
		})
		mm.ServeExactTest("test-2", nil)
		call := mm.MarkCallRound()
		held, _ := mm.HoldToRound(call)
		mm.ServeExactTest("test-3", nil)

		sr, ok := held.(scopedColdCacheReader)
		if !ok {
			t.Fatalf("held %T does not implement scopedColdCacheReader", held)
		}
		set, ok := sr.coldCachePoolScoped(models.HTTP, []string{key}, "test-2", "", nil)
		if !ok || set.Rev != 0 || len(set.Candidates) != 1 || set.Candidates[0].Name != "m1" {
			t.Fatalf("scoped held elsewhere: got (Rev=%d, len=%d, ok=%v), want (0, 1, true)", set.Rev, len(set.Candidates), ok)
		}
		if mm.coldCacheCachedKeyCount() != 0 || mm.coldCacheIndexBuilds() != 0 {
			t.Fatalf("scoped held elsewhere populated cache: keys=%d builds=%d, want 0, 0",
				mm.coldCacheCachedKeyCount(), mm.coldCacheIndexBuilds())
		}
	})

	for _, order := range [][]string{{"svc1#1", "svc2#1"}, {"svc2#1", "svc1#1"}} {
		t.Run("scoped_mockdb_two_workers_"+order[0]+"_then_"+order[1], func(t *testing.T) {
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
			mm.SetExactMatching(true)
			mm.SetPoolOwners(map[string]string{
				"svc1-m1": "svc1#1",
				"svc1-m2": "svc1#1",
				"svc2-m1": "svc2#1",
				"svc2-m2": "svc2#1",
			})
			mm.SetColdCacheOwners(
				map[string]string{
					"svc1-m1": "svc1::t1",
					"svc1-m2": "svc1::t2",
					"svc2-m1": "svc2::t1",
					"svc2-m2": "svc2::t2",
				},
				[]string{"svc1::t1", "svc1::t2", "svc2::t1", "svc2::t2"},
				nil,
				true,
			)
			mm.SetColdCacheSource(func(kind models.Kind, keys []string, visit func(agent.ColdCacheEntry) bool) error {
				for idx, name := range []string{"svc1-m1", "svc1-m2", "svc2-m1", "svc2-m2"} {
					n := name
					visit(agent.ColdCacheEntry{
						Name:       n,
						RecordedAt: base.Add(time.Duration(idx+1) * time.Second),
						Key:        keys[0],
						Load:       func() (*models.Mock, error) { return &models.Mock{Name: n, Kind: kind}, nil },
					})
				}
				return nil
			})

			p := New(zap.NewNop(), nil, &config.Config{})
			p.SetMappedUniverse([]string{"svc1-m1", "svc1-m2", "svc2-m1", "svc2-m2"})
			const pid1, pid2 uint32 = 41001, 41002
			p.SetWorkerScope(pid1, []string{"svc1-m2"})
			p.SetWorkerScope(pid2, []string{"svc2-m2"})
			s1 := &scopedMockDb{MockMemDb: mm, src: p, chain: []uint32{pid1}}
			s2 := &scopedMockDb{MockMemDb: mm, src: p, chain: []uint32{pid2}}

			for _, proc := range order {
				view := s1
				want := "svc1-m1"
				if proc == "svc2#1" {
					view = s2
					want = "svc2-m1"
				}
				set, ok := integrations.ColdCacheReadPool(view, models.HTTP, []string{key})
				if !ok || set.Rev != 0 {
					t.Fatalf("scoped %s: got (Rev=%d, ok=%v), want (0, true)", proc, set.Rev, ok)
				}
				var got integrations.ColdCacheCandidate
				set.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
					got = c
					return false
				})
				if got.Name != want {
					t.Fatalf("scoped %s winner = %q, want %q", proc, got.Name, want)
				}
			}
			if builds := mm.coldCacheIndexBuilds(); builds != 1 {
				t.Fatalf("scoped two workers indexBuilds = %d, want 1", builds)
			}
			if keys := mm.coldCacheCachedKeyCount(); keys != 2 {
				t.Fatalf("scoped two workers cachedKeys = %d, want 2 (one per process)", keys)
			}
			if pivots := mm.coldCacheCachedPivotCount(); pivots != 0 {
				t.Fatalf("scoped two workers cachedPivots = %d, want 0 (Pivot stays per call)", pivots)
			}
		})
	}
}

// TestColdCacheReadPool_UnboundedKeepSetNotCountedAsUsed verifies that
// RecordColdCacheRead keeps all served mock names past maxColdCacheNotices
// without counting any of them as consumed.
func TestColdCacheReadPool_UnboundedKeepSetNotCountedAsUsed(t *testing.T) {
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	const total = maxColdCacheNotices + 125
	for i := 0; i < total; i++ {
		name := fmt.Sprintf("mock-cold-%04d", i)
		shape := fmt.Sprintf("GET /item/%d", i)
		first := integrations.RecordColdCacheRead(mm, models.HTTP, shape, "test-8", name)
		if i < maxColdCacheNotices && !first {
			t.Fatalf("call %d (< cap): first = false, want true", i)
		}
		if i >= maxColdCacheNotices && first {
			t.Fatalf("call %d (>= cap): first = true, want false", i)
		}
	}
	// Duplicate callShape with a different mockName still adds mockName to keep set.
	if integrations.RecordColdCacheRead(mm, models.HTTP, "GET /item/0", "test-9", "mock-cold-extra") {
		t.Fatal("duplicate callShape returned first=true, want false")
	}

	served, notices := mm.ColdCacheStats()
	if len(served) != total+1 {
		t.Fatalf("len(ColdCacheServed) = %d, want %d (unbounded by notice cap)", len(served), total+1)
	}
	if len(notices) != maxColdCacheNotices {
		t.Fatalf("len(ColdCacheNotices) = %d, want %d", len(notices), maxColdCacheNotices)
	}
	if consumed := mm.GetConsumedMocks(); len(consumed) != 0 {
		t.Fatalf("GetConsumedMocks = %d, want 0 (cold reads must never be counted as consumed)", len(consumed))
	}
}

// TestColdCacheReadPool_MemoryBoundedAndDropped runs on every test pass with
// 2,000 recordings carrying 50 KB inline answers (~100 MB on DiskMocks) and
// 200 cold reads, verifying lazy single-candidate decode, indexBuilds == 1,
// bounded heap, and zero retained entries after ResetForReplaySession / Close.
func TestColdCacheReadPool_MemoryBoundedAndDropped(t *testing.T) {
	t.Cleanup(models.RegisterRequestKeys(models.REDIS, func(m *models.Mock) []string {
		if m == nil {
			return nil
		}
		if k := m.Spec.Metadata["redis_key"]; k != "" {
			return []string{k}
		}
		return nil
	}))

	const totalMocks = 2_000
	const coldReads = 200
	const distinctKeys = 100
	payload50KB := strings.Repeat("R", 50*1024)
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 4<<20)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)

	owners := make(map[string]string, totalMocks)
	order := make([]string, 0, 100)
	windows := make([]models.TestWindow, 0, 100)
	for ti := 0; ti < 100; ti++ {
		id := fmt.Sprintf("test-%03d", ti)
		order = append(order, id)
		start := base.Add(time.Duration(ti*20) * time.Millisecond)
		windows = append(windows, models.TestWindow{TestCase: id, Start: start, End: start.Add(19 * time.Millisecond)})
	}
	for i := 0; i < totalMocks; i++ {
		name := fmt.Sprintf("mock-%06d", i)
		rk := fmt.Sprintf("GET key:%03d", i%distinctKeys)
		owner := fmt.Sprintf("test-%03d", (i+i/distinctKeys)%100)
		owners[name] = owner
		if err := disk.Add(makeColdRedisMock(name, rk, payload50KB, base.Add(time.Duration(i)*time.Millisecond))); err != nil {
			t.Fatalf("disk.Add(%d): %v", i, err)
		}
	}
	disk.Finalize()

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SeedRecordedWindows(windows)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.SetColdCacheSource(disk.RangeKeysMeta)
	mm.SetColdCacheOwners(owners, order, nil, false)
	mm.ServeExactTest("test-050", nil)

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	loadsBefore := disk.DiskLoads()

	for i := 0; i < coldReads; i++ {
		rk := fmt.Sprintf("GET key:%03d", i%distinctKeys)
		set, ok := integrations.ColdCacheReadPool(mm, models.REDIS, []string{rk})
		if !ok || len(set.Candidates) == 0 {
			t.Fatalf("cold read %d (%s): ok=%v len=%d", i, rk, ok, len(set.Candidates))
		}
		var loaded *models.Mock
		var loadErr error
		set.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
			loaded, loadErr = c.Load()
			return false
		})
		if loadErr != nil || loaded == nil || len(loaded.Spec.GenericResponses) == 0 || len(loaded.Spec.GenericResponses[0].Message[0].Data) != 50*1024 {
			t.Fatalf("cold read %d Load failed: err=%v", i, loadErr)
		}
	}

	runtime.GC()
	runtime.ReadMemStats(&after)
	loadsDelta := disk.DiskLoads() - loadsBefore
	if loadsDelta == 0 || loadsDelta > distinctKeys {
		t.Fatalf("DiskLoads delta = %d, want in [1, %d] (decode at most 1 winner per distinct key via shared cache)", loadsDelta, distinctKeys)
	}
	if builds := mm.coldCacheIndexBuilds(); builds != 1 {
		t.Fatalf("indexBuilds = %d, want 1", builds)
	}
	// 2,000 x 50 KB = 100 MB raw corpus; live heap delta must stay far below corpus size.
	var heapDelta int64
	if after.HeapAlloc > before.HeapAlloc {
		heapDelta = int64(after.HeapAlloc - before.HeapAlloc)
	}
	if heapDelta > 24<<20 {
		t.Fatalf("heap delta = %d bytes (> 24 MiB), cold cache retained bodies", heapDelta)
	}

	mm.ResetForReplaySession()
	if mm.coldCacheCachedKeyCount() != 0 {
		t.Fatalf("after ResetForReplaySession cachedKeys = %d, want 0", mm.coldCacheCachedKeyCount())
	}
}

// TestColdCacheReadPool_Scale100k50KB measures median peak memory and wall time
// across 3 interleaved (baseline, pool) rounds of 1,000 cold reads against
// 100,000 recordings with 50 KB answers on DiskMocks, asserting <= 1.10x peak
// memory and wall time, indexBuilds <= 1, and zero retained cache after
// ResetForReplaySession and Close.
func TestColdCacheReadPool_Scale100k50KB(t *testing.T) {
	if os.Getenv("KEPLOY_COLD_CACHE_SCALE") != "1" {
		t.Skip("set KEPLOY_COLD_CACHE_SCALE=1 to run 100,000 x 50KB scale proof")
	}
	t.Cleanup(models.RegisterRequestKeys(models.REDIS, func(m *models.Mock) []string {
		if m == nil {
			return nil
		}
		if k := m.Spec.Metadata["redis_key"]; k != "" {
			return []string{k}
		}
		return nil
	}))

	const (
		totalMocks   = 100_000
		coldReads    = 1_000
		distinctKeys = 5_000
		coldKeys     = 250
		numTests     = 1_000
		rounds       = 3
	)
	payload50KB := strings.Repeat("K", 50*1024)
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	// Budget 1 byte so every 50 KB recording spills to disk and both baseline
	// and ColdCacheReadPool decode real on-disk records (no d.mem skew).
	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(32 << 20)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	func() {
		owners := make(map[string]string, totalMocks)
		order := make([]string, 0, numTests)
		windows := make([]models.TestWindow, 0, numTests)
		for ti := 0; ti < numTests; ti++ {
			id := fmt.Sprintf("test-%04d", ti)
			order = append(order, id)
			start := base.Add(time.Duration(ti*100) * time.Millisecond)
			windows = append(windows, models.TestWindow{TestCase: id, Start: start, End: start.Add(99 * time.Millisecond)})
		}
		for i := 0; i < totalMocks; i++ {
			name := fmt.Sprintf("mock-%06d", i)
			rk := fmt.Sprintf("GET key:%04d", i%distinctKeys)
			owner := fmt.Sprintf("test-%04d", i%numTests)
			owners[name] = owner
			if err := disk.Add(makeColdRedisMock(name, rk, payload50KB, base.Add(time.Duration(i)*time.Millisecond))); err != nil {
				t.Fatalf("disk.Add(%d): %v", i, err)
			}
		}
		disk.Finalize()
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(24*time.Hour))
		mm.SetColdCacheSource(disk.RangeKeysMeta)
		mm.SetColdCacheOwners(owners, order, nil, false)
	}()
	mm.ServeExactTest("test-0500", nil)

	baseWalls := make([]time.Duration, 0, rounds)
	poolWalls := make([]time.Duration, 0, rounds)
	baseHeaps := make([]uint64, 0, rounds)
	poolHeaps := make([]uint64, 0, rounds)
	var lastBaseAlloc, lastPoolAlloc uint64

	for round := 0; round < rounds; round++ {
		// Arm 1: baseline — 1,000 key-indexed disk lookups + 1 winner decode each.
		runtime.GC()
		var baseBefore, baseAfter runtime.MemStats
		runtime.ReadMemStats(&baseBefore)
		basePeakHeap := baseBefore.HeapAlloc
		baseLoads0 := disk.DiskLoads()
		baseStart := time.Now()
		for i := 0; i < coldReads; i++ {
			rk := fmt.Sprintf("GET key:%04d", i%coldKeys)
			_, rel := integrations.HoldToRound(mm.ServingFor(nil), integrations.MarkCallRound(mm))
			var loaded *models.Mock
			var loadErr error
			if err := disk.RangeKeys(models.REDIS, []string{rk}, func(_ string, load func() (*models.Mock, error)) bool {
				loaded, loadErr = load()
				return false
			}); err != nil {
				rel()
				t.Fatalf("round %d baseline RangeKeys(%d): %v", round, i, err)
			}
			rel()
			if loadErr != nil || loaded == nil || len(loaded.Spec.GenericResponses[0].Message[0].Data) != 50*1024 {
				t.Fatalf("round %d baseline decode(%d): err=%v", round, i, loadErr)
			}
			if i%50 == 0 {
				var cur runtime.MemStats
				runtime.ReadMemStats(&cur)
				if cur.HeapAlloc > basePeakHeap {
					basePeakHeap = cur.HeapAlloc
				}
			}
		}
		baseWall := time.Since(baseStart)
		runtime.ReadMemStats(&baseAfter)
		if baseAfter.HeapAlloc > basePeakHeap {
			basePeakHeap = baseAfter.HeapAlloc
		}
		lastBaseAlloc = baseAfter.TotalAlloc - baseBefore.TotalAlloc
		if baseLoads := disk.DiskLoads() - baseLoads0; baseLoads != coldReads {
			t.Fatalf("round %d baseline DiskLoads = %d, want %d", round, baseLoads, coldReads)
		}
		baseWalls = append(baseWalls, baseWall)
		baseHeaps = append(baseHeaps, basePeakHeap)

		// Arm 2: ColdCacheReadPool — 1,000 cold reads through real MockManager
		// wrapped with ServingFor + HoldToRound (real parser call-view chain).
		runtime.GC()
		var poolBefore, poolAfter runtime.MemStats
		runtime.ReadMemStats(&poolBefore)
		poolPeakHeap := poolBefore.HeapAlloc
		poolLoads0 := disk.DiskLoads()
		poolStart := time.Now()
		for i := 0; i < coldReads; i++ {
			rk := fmt.Sprintf("GET key:%04d", i%coldKeys)
			held, rel := integrations.HoldToRound(mm.ServingFor(nil), integrations.MarkCallRound(mm))
			set, ok := integrations.ColdCacheReadPool(held, models.REDIS, []string{rk})
			if !ok || len(set.Candidates) == 0 {
				rel()
				t.Fatalf("round %d ColdCacheReadPool(%d): ok=%v len=%d", round, i, ok, len(set.Candidates))
			}
			var loaded *models.Mock
			var loadErr error
			set.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
				loaded, loadErr = c.Load()
				return false
			})
			rel()
			if loadErr != nil || loaded == nil || len(loaded.Spec.GenericResponses[0].Message[0].Data) != 50*1024 {
				t.Fatalf("round %d pool decode(%d): err=%v", round, i, loadErr)
			}
			if i%50 == 0 {
				var cur runtime.MemStats
				runtime.ReadMemStats(&cur)
				if cur.HeapAlloc > poolPeakHeap {
					poolPeakHeap = cur.HeapAlloc
				}
			}
		}
		poolWall := time.Since(poolStart)
		runtime.ReadMemStats(&poolAfter)
		if poolAfter.HeapAlloc > poolPeakHeap {
			poolPeakHeap = poolAfter.HeapAlloc
		}
		lastPoolAlloc = poolAfter.TotalAlloc - poolBefore.TotalAlloc
		if poolLoads := disk.DiskLoads() - poolLoads0; poolLoads != coldReads {
			t.Fatalf("round %d pool DiskLoads = %d, want %d", round, poolLoads, coldReads)
		}
		poolWalls = append(poolWalls, poolWall)
		poolHeaps = append(poolHeaps, poolPeakHeap)

		t.Logf("SCALE_100K_50KB_ROUND round=%d base_wall_ms=%.2f pool_wall_ms=%.2f base_heap_mb=%.2f pool_heap_mb=%.2f",
			round+1,
			float64(baseWall.Microseconds())/1000.0,
			float64(poolWall.Microseconds())/1000.0,
			float64(basePeakHeap)/(1024*1024),
			float64(poolPeakHeap)/(1024*1024),
		)
	}

	slices.Sort(baseWalls)
	slices.Sort(poolWalls)
	slices.Sort(baseHeaps)
	slices.Sort(poolHeaps)
	medBaseWall := baseWalls[rounds/2]
	medPoolWall := poolWalls[rounds/2]
	medBaseHeap := baseHeaps[rounds/2]
	medPoolHeap := poolHeaps[rounds/2]

	heapRatio := float64(medPoolHeap) / float64(medBaseHeap)
	wallRatio := float64(medPoolWall) / float64(medBaseWall)
	t.Logf("SCALE_100K_50KB median_base_wall_ms=%.2f median_pool_wall_ms=%.2f wall_ratio=%.3fx median_base_heap_mb=%.2f median_pool_heap_mb=%.2f heap_ratio=%.3fx last_base_alloc_mb=%.2f last_pool_alloc_mb=%.2f pool_loads_per_round=%d index_builds=%d",
		float64(medBaseWall.Microseconds())/1000.0,
		float64(medPoolWall.Microseconds())/1000.0,
		wallRatio,
		float64(medBaseHeap)/(1024*1024),
		float64(medPoolHeap)/(1024*1024),
		heapRatio,
		float64(lastBaseAlloc)/(1024*1024),
		float64(lastPoolAlloc)/(1024*1024),
		coldReads,
		mm.coldCacheIndexBuilds(),
	)

	if builds := mm.coldCacheIndexBuilds(); builds != 1 {
		t.Fatalf("indexBuilds = %d, want 1", builds)
	}
	if heapRatio > 1.10 {
		t.Fatalf("median peak heap ratio = %.3fx (> 1.10x limit)", heapRatio)
	}
	if wallRatio > 1.10 {
		t.Fatalf("median wall time ratio = %.3fx (> 1.10x limit)", wallRatio)
	}

	sharedPtr := mm.coldCache.shared.Load()
	mm.ResetForReplaySession()
	if mm.coldCacheCachedKeyCount() != 0 {
		t.Fatalf("after ResetForReplaySession cachedKeys = %d, want 0", mm.coldCacheCachedKeyCount())
	}
	mm.Close()
	sharedPtr.mu.RLock()
	left := len(sharedPtr.byKey) + len(sharedPtr.setMetaByKind) + len(sharedPtr.pivots)
	sharedPtr.mu.RUnlock()
	if left != 0 {
		t.Fatalf("after Close retained %d entries, want 0", left)
	}
}

// TestColdCacheReadPool_TwoProcessesFailClosedAllPaths proves two processes
// (svc1, svc2) never leak recordings across:
//  1. Open test owning 0 mocks (both identified by TestIDPath and bare unknown test failing closed);
//  2. scopedMockDb.live via starts.Default in both orders;
//  3. Unowned per-process pool/startup recordings (pool["svc2"]);
//  4. Two ServeInstance worker managers without prior ServeExactPool calls.
func TestColdCacheReadPool_TwoProcessesFailClosedAllPaths(t *testing.T) {
	registerTestColdHTTPKeys(t)
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	url := "http://api.local/item"
	key := "GET " + url

	newTwoProcSource := func() agent.ColdCacheSource {
		entries := []struct {
			name string
			at   time.Time
		}{
			{"common-boot", base.Add(500 * time.Millisecond)},
			{"svc1-boot", base.Add(1 * time.Second)},
			{"svc2-boot", base.Add(2 * time.Second)},
			{"svc1-m1", base.Add(10 * time.Second)},
			{"svc2-m1", base.Add(20 * time.Second)},
		}
		return func(kind models.Kind, keys []string, visit func(agent.ColdCacheEntry) bool) error {
			for _, e := range entries {
				name := e.name
				if !visit(agent.ColdCacheEntry{
					Name:       name,
					RecordedAt: e.at,
					Key:        keys[0],
					Load:       func() (*models.Mock, error) { return &models.Mock{Name: name, Kind: kind}, nil },
				}) {
					return nil
				}
			}
			return nil
		}
	}

	procOwners := map[string]string{
		"common-boot": "",
		"svc1-boot":   "svc1",
		"svc2-boot":   "svc2",
		"svc1-m1":     "svc1",
		"svc2-m1":     "svc2",
	}
	testOwners := map[string]string{
		"svc1-m1": "svc1::t1",
		"svc2-m1": "svc2::t1",
	}
	order := []string{"svc1::t1", "svc1::t2", "svc2::t1", "svc2::t2"}

	for _, runOrder := range [][]string{{"svc1", "svc2"}, {"svc2", "svc1"}} {
		t.Run("zero_own_mocks_and_unowned_pool_"+runOrder[0]+"_then_"+runOrder[1], func(t *testing.T) {
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
			mm.SetColdCacheSource(newTwoProcSource())
			mm.SetColdCacheOwners(testOwners, order, nil, true)
			mm.SetColdCacheProcessOwners(procOwners)

			for _, proc := range runOrder {
				// Open a test owning 0 mocks without setting poolCursor first.
				mm.ServeExactTest(proc+"::t2", nil)
				set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
				if !ok {
					t.Fatalf("proc %s: ColdCacheReadPool = false, want true", proc)
				}
				names := make([]string, len(set.Candidates))
				for i, c := range set.Candidates {
					names[i] = c.Name
				}
				want := []string{"common-boot", proc + "-boot", proc + "-m1"}
				if !slices.Equal(names, want) {
					t.Fatalf("proc %s: candidates = %v, want %v", proc, names, want)
				}
			}

			// Bare unknown test with 0 own mocks and PoolKeyNone cursor MUST fail
			// closed: it sees ONLY common-boot, never svc1-* or svc2-*.
			mm.ServeExactPool(models.PoolKeyNone, nil)
			mm.ServeExactTest("TestBareZeroMocks", nil)
			setBare, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
			if !ok {
				t.Fatal("bare zero-mock test: ColdCacheReadPool = false, want true")
			}
			bareNames := make([]string, len(setBare.Candidates))
			for i, c := range setBare.Candidates {
				bareNames[i] = c.Name
			}
			if !slices.Equal(bareNames, []string{"common-boot"}) {
				t.Fatalf("bare zero-mock test leaked process-owned mocks: got %v, want [common-boot]", bareNames)
			}
		})

		t.Run("scoped_mockdb_live_"+runOrder[0]+"_then_"+runOrder[1], func(t *testing.T) {
			starts.Default.Reset()
			t.Cleanup(starts.Default.Reset)

			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
			mm.SetExactMatching(true)
			mm.SetColdCacheSource(newTwoProcSource())
			mm.SetColdCacheOwners(testOwners, order, nil, true)
			mm.SetColdCacheProcessOwners(procOwners)

			const pid1, pid2 uint32 = 42001, 42002
			starts.Default.Begin(pid1, "svc1::t2", "svc1", false, base)
			starts.Default.Begin(pid2, "svc2::t2", "svc2", false, base)

			s1 := &scopedMockDb{MockMemDb: mm, pid: pid1, live: true}
			s2 := &scopedMockDb{MockMemDb: mm, pid: pid2, live: true}

			for _, proc := range runOrder {
				view := s1
				if proc == "svc2" {
					view = s2
				}
				set, ok := integrations.ColdCacheReadPool(view, models.HTTP, []string{key})
				if !ok || set.Rev != 0 {
					t.Fatalf("live %s: got (Rev=%d, ok=%v), want (0, true)", proc, set.Rev, ok)
				}
				names := make([]string, len(set.Candidates))
				for i, c := range set.Candidates {
					names[i] = c.Name
				}
				want := []string{"common-boot", proc + "-boot", proc + "-m1"}
				if !slices.Equal(names, want) {
					t.Fatalf("live %s: candidates = %v, want %v", proc, names, want)
				}
			}
			if builds := mm.coldCacheIndexBuilds(); builds != 1 {
				t.Fatalf("live scopedMockDb indexBuilds = %d, want 1", builds)
			}
			if keys := mm.coldCacheCachedKeyCount(); keys != 2 {
				t.Fatalf("live scopedMockDb cachedKeys = %d, want 2 (one per process)", keys)
			}
			if pivots := mm.coldCacheCachedPivotCount(); pivots != 0 {
				t.Fatalf("live scopedMockDb cachedPivots = %d, want 0 (Pivot stays per call)", pivots)
			}
		})

		t.Run("two_serve_instance_workers_"+runOrder[0]+"_then_"+runOrder[1], func(t *testing.T) {
			p := New(zap.NewNop(), nil, &config.Config{})
			run := p.shareWindows(NewMockManager(nil, nil, zap.NewNop()))
			t.Cleanup(run.Close)
			p.setMockManager(run)
			t.Cleanup(p.endInstances)

			if err := p.SetMocksWithWindow(context.Background(), nil, nil, models.BaseTime, base.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			if err := p.SetColdCacheSource(newTwoProcSource()); err != nil {
				t.Fatal(err)
			}
			if err := p.SetColdCacheOwners(testOwners, order, nil, true); err != nil {
				t.Fatal(err)
			}
			if err := p.SetColdCacheProcessOwners(procOwners); err != nil {
				t.Fatal(err)
			}

			es1, err := p.ServeInstance(1)
			if err != nil {
				t.Fatal(err)
			}
			es2, err := p.ServeInstance(2)
			if err != nil {
				t.Fatal(err)
			}
			if err := es1.ServeExactTest("svc1::t2", nil); err != nil {
				t.Fatal(err)
			}
			if err := es2.ServeExactTest("svc2::t2", nil); err != nil {
				t.Fatal(err)
			}
			wm1 := p.instanceManager(1)
			wm2 := p.instanceManager(2)

			for _, proc := range runOrder {
				mgr := wm1
				if proc == "svc2" {
					mgr = wm2
				}
				set, ok := integrations.ColdCacheReadPool(mgr, models.HTTP, []string{key})
				if !ok {
					t.Fatalf("worker %s: ColdCacheReadPool = false, want true", proc)
				}
				names := make([]string, len(set.Candidates))
				for i, c := range set.Candidates {
					names[i] = c.Name
				}
				want := []string{"common-boot", proc + "-boot", proc + "-m1"}
				if !slices.Equal(names, want) {
					t.Fatalf("worker %s: candidates = %v, want %v", proc, names, want)
				}
			}
		})
	}
}

// TestColdCacheReadPool_RecordingSourceFallbackErrorLoggedOnceAndNotCached
// verifies that the SetRecordingSource fallback logs a warning once per set,
// returns ok=false, and NEVER caches an incomplete bucket when load() errors.
func TestColdCacheReadPool_RecordingSourceFallbackErrorLoggedOnceAndNotCached(t *testing.T) {
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	core, logs := observer.New(zap.WarnLevel)
	mm := NewMockManager(nil, nil, zap.New(core))
	t.Cleanup(mm.Close)

	var calls atomic.Int32
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.SetColdCacheOwners(map[string]string{"m1": "test-1", "m2": "test-1"}, []string{"test-1", "test-2"}, nil, false)
	// Wire ONLY SetRecordingSource (no SetColdCacheSource).
	mm.SetRecordingSource(func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
		n := calls.Add(1)
		if !visit("m1", func() (*models.Mock, error) {
			return makeColdHTTPMock("m1", "http://api/cfg", "v1", base.Add(time.Second)), nil
		}) {
			return nil
		}
		visit("m2", func() (*models.Mock, error) {
			if n <= 2 {
				return nil, errors.New("corrupt disk entry")
			}
			return makeColdHTTPMock("m2", "http://api/cfg", "v2", base.Add(2*time.Second)), nil
		})
		return nil
	})
	mm.ServeExactTest("test-2", nil)

	if set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{"GET http://api/cfg"}); ok || len(set.Candidates) != 0 {
		t.Fatalf("1st fallback call on loadErr = (%+v, %v), want (zero, false)", set, ok)
	}
	if mm.coldCacheCachedKeyCount() != 0 {
		t.Fatalf("incomplete fallback bucket cached: cachedKeys=%d, want 0", mm.coldCacheCachedKeyCount())
	}
	if set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{"GET http://api/cfg"}); ok || len(set.Candidates) != 0 {
		t.Fatalf("2nd fallback call on loadErr = (%+v, %v), want (zero, false)", set, ok)
	}
	if logs.Len() != 1 {
		t.Fatalf("fallback loadErr warning log count = %d, want 1", logs.Len())
	}

	// 3rd call succeeds with BOTH candidates once load() stops failing.
	set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{"GET http://api/cfg"})
	if !ok || len(set.Candidates) != 2 {
		t.Fatalf("3rd fallback call after recovery = (%+v, %v), want 2 candidates, true", set, ok)
	}
}

// TestColdCacheReadPool_RoundScopeMovedRefusesPoolAndNotice verifies that a
// moved *roundScope refuses both ColdCacheReadPool and RecordColdCacheRead.
func TestColdCacheReadPool_RoundScopeMovedRefusesPoolAndNotice(t *testing.T) {
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.SetColdCacheOwners(map[string]string{"mock-1": "test-1"}, []string{"test-1", "test-2"}, nil, false)
	mm.SetColdCacheSource(func(kind models.Kind, keys []string, visit func(agent.ColdCacheEntry) bool) error {
		visit(agent.ColdCacheEntry{Name: "mock-1", RecordedAt: base, Key: keys[0], Load: func() (*models.Mock, error) { return &models.Mock{Name: "mock-1"}, nil }})
		return nil
	})
	mm.ServeExactTest("test-2", nil)

	rs := &roundScope{MockManager: mm}
	if set, ok := integrations.ColdCacheReadPool(rs, models.HTTP, []string{"GET /cfg"}); !ok || len(set.Candidates) != 1 {
		t.Fatalf("roundScope before move = (%+v, %v), want 1 candidate, true", set, ok)
	}

	rs.g.moved = "round moved"
	if set, ok := integrations.ColdCacheReadPool(rs, models.HTTP, []string{"GET /cfg"}); ok || len(set.Candidates) != 0 {
		t.Fatalf("roundScope after move = (%+v, %v), want (zero, false)", set, ok)
	}
	if integrations.RecordColdCacheRead(rs, models.HTTP, "GET /cfg", "test-1", "mock-1") {
		t.Fatal("roundScope RecordColdCacheRead after move = true, want false")
	}
}

// TestColdCacheReadPool_MidSetSeedRecordedWindowsInvalidatesIndex verifies that
// calling SeedRecordedWindows mid-set invalidates cached cold-cache metadata so
// unowned recordings are reclassified against the updated test windows.
func TestColdCacheReadPool_MidSetSeedRecordedWindowsInvalidatesIndex(t *testing.T) {
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.SetColdCacheOwners(map[string]string{"m-t1": "test-1"}, []string{"test-1", "test-2"}, nil, false)
	mm.SetColdCacheSource(func(kind models.Kind, keys []string, visit func(agent.ColdCacheEntry) bool) error {
		visit(agent.ColdCacheEntry{
			Name:       "m-gap",
			RecordedAt: base.Add(25 * time.Second),
			Key:        keys[0],
			Load:       func() (*models.Mock, error) { return &models.Mock{Name: "m-gap", Kind: kind}, nil },
		})
		return nil
	})
	mm.ServeExactTest("test-2", nil)

	// Before windows are seeded, m-gap has no firstStart -> classified as start-up ("").
	set1, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{"GET /cfg"})
	if !ok || len(set1.Candidates) != 1 || set1.Candidates[0].OwnerTest != "" {
		t.Fatalf("before SeedRecordedWindows: got (%+v, %v), want OwnerTest=\"\"", set1, ok)
	}

	// Seed windows mid-set so test-1 ran [10s, 20s]; m-gap at 25s is now between tests.
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(20 * time.Second)},
		{TestCase: "test-2", Start: base.Add(30 * time.Second), End: base.Add(40 * time.Second)},
	})
	set2, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{"GET /cfg"})
	if !ok || len(set2.Candidates) != 1 || set2.Candidates[0].OwnerTest != integrations.ColdCacheBetweenTests {
		t.Fatalf("after mid-set SeedRecordedWindows: got (%+v, %v), want OwnerTest=%q",
			set2, ok, integrations.ColdCacheBetweenTests)
	}
}

// TestColdCacheReadPool_AboveCacheCapStaysBoundedAndAccurate verifies through
// real DiskMocks (disk.RangeKeysMeta) that lookups crossing maxColdCacheKeys,
// maxColdCacheEntries (including a single wide key), and maxColdPivotEntries
// keep cached state bounded while never truncating, refusing, or dropping
// matching candidates, and returning empty for unrelated keys.
func TestColdCacheReadPool_AboveCacheCapStaysBoundedAndAccurate(t *testing.T) {
	registerTestColdHTTPKeys(t)
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	t.Run("above_key_and_entry_cap_real_disk_mocks", func(t *testing.T) {
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })

		const totalKeys = maxColdCacheKeys + 12
		for i := 0; i < totalKeys; i++ {
			url := fmt.Sprintf("http://cap.local/k/%d", i)
			na := fmt.Sprintf("m-%d-a", i)
			nb := fmt.Sprintf("m-%d-b", i)
			if err := disk.Add(makeColdHTTPMock(na, url, "body-"+na, base.Add(time.Second))); err != nil {
				t.Fatalf("disk.Add(%s): %v", na, err)
			}
			if err := disk.Add(makeColdHTTPMock(nb, url, "body-"+nb, base.Add(2*time.Second))); err != nil {
				t.Fatalf("disk.Add(%s): %v", nb, err)
			}
		}
		disk.Finalize()

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
		mm.SetColdCacheOwners(map[string]string{"m-0-a": "test-1"}, []string{"test-1", "test-2"}, nil, false)
		mm.SetColdCacheSource(disk.RangeKeysMeta)
		mm.ServeExactTest("test-2", nil)

		for i := 0; i < totalKeys; i++ {
			k := fmt.Sprintf("GET http://cap.local/k/%d", i)
			set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{k})
			if !ok || len(set.Candidates) != 2 {
				t.Fatalf("key %d (%s): got (len=%d, ok=%v), want (2, true)", i, k, len(set.Candidates), ok)
			}
		}

		if gotKeys := mm.coldCacheCachedKeyCount(); gotKeys > maxColdCacheKeys {
			t.Fatalf("cached keys = %d (> maxColdCacheKeys=%d)", gotKeys, maxColdCacheKeys)
		}
		if gotEntries := mm.coldCacheCachedEntryCount(); gotEntries > maxColdCacheEntries {
			t.Fatalf("cached entries = %d (> maxColdCacheEntries=%d)", gotEntries, maxColdCacheEntries)
		}

		// Above cap: equal matching key returns exact candidates and decodes from disk.
		matchIdx := maxColdCacheKeys + 5
		matchKey := fmt.Sprintf("GET http://cap.local/k/%d", matchIdx)
		wantA := fmt.Sprintf("m-%d-a", matchIdx)
		wantB := fmt.Sprintf("m-%d-b", matchIdx)
		setMatch, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{matchKey})
		if !ok || len(setMatch.Candidates) != 2 || setMatch.Candidates[0].Name != wantA || setMatch.Candidates[1].Name != wantB {
			t.Fatalf("above-cap matching key %s = (%+v, %v), want [%s %s], true", matchKey, setMatch.Candidates, ok, wantA, wantB)
		}
		loaded, err := setMatch.Candidates[0].Load()
		if err != nil || loaded == nil || loaded.Spec.HTTPResp == nil || loaded.Spec.HTTPResp.Body != "body-"+wantA {
			t.Fatalf("above-cap Load(%s) = (%+v, %v), want body-%s", wantA, loaded, err, wantA)
		}

		// Above cap: unrelated key returns empty without growing cache.
		setMiss, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{"GET http://cap.local/unrelated/never-recorded"})
		if !ok || len(setMiss.Candidates) != 0 {
			t.Fatalf("above-cap unrelated key = (%+v, %v), want (empty, true)", setMiss.Candidates, ok)
		}
		if gotKeys := mm.coldCacheCachedKeyCount(); gotKeys > maxColdCacheKeys {
			t.Fatalf("cached keys after unrelated lookup = %d (> maxColdCacheKeys=%d)", gotKeys, maxColdCacheKeys)
		}
		if gotEntries := mm.coldCacheCachedEntryCount(); gotEntries > maxColdCacheEntries {
			t.Fatalf("cached entries after unrelated lookup = %d (> maxColdCacheEntries=%d)", gotEntries, maxColdCacheEntries)
		}
	})

	t.Run("wide_key_exceeding_entry_cap_real_disk_mocks", func(t *testing.T) {
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })

		const wideCount = maxColdCacheEntries + 5
		wideURL := "http://wide.local/shared"
		wideKey := "GET " + wideURL
		for i := 0; i < wideCount; i++ {
			name := fmt.Sprintf("wide-%05d", i)
			body := "equal-payload"
			if i == wideCount-1 {
				body = "different-payload"
			}
			if err := disk.Add(makeColdHTTPMock(name, wideURL, body, base.Add(time.Duration(i+1)*time.Millisecond))); err != nil {
				t.Fatalf("disk.Add(%s): %v", name, err)
			}
		}
		disk.Finalize()

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
		mm.SetColdCacheOwners(map[string]string{"sentinel-t1": "test-1"}, []string{"test-1", "test-2"}, nil, false)
		mm.SetColdCacheSource(disk.RangeKeysMeta)
		mm.ServeExactTest("test-2", nil)

		set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{wideKey})
		if !ok || len(set.Candidates) != wideCount {
			t.Fatalf("wide key candidates = (len=%d, ok=%v), want (%d, true) — must not truncate",
				len(set.Candidates), ok, wideCount)
		}
		if gotEntries := mm.coldCacheCachedEntryCount(); gotEntries > maxColdCacheEntries {
			t.Fatalf("wide key grew cached entries to %d (> maxColdCacheEntries=%d)", gotEntries, maxColdCacheEntries)
		}
		// Verify both an equal-value candidate and the last really-different-value
		// candidate beyond maxColdCacheEntries decode accurately from disk.
		firstLoaded, err := set.Candidates[0].Load()
		if err != nil || firstLoaded == nil || firstLoaded.Spec.HTTPResp == nil || firstLoaded.Spec.HTTPResp.Body != "equal-payload" {
			t.Fatalf("wide first candidate Load() = (%+v, %v), want equal-payload", firstLoaded, err)
		}
		lastLoaded, err := set.Candidates[wideCount-1].Load()
		if err != nil || lastLoaded == nil || lastLoaded.Spec.HTTPResp == nil || lastLoaded.Spec.HTTPResp.Body != "different-payload" {
			t.Fatalf("wide last candidate Load() = (%+v, %v), want different-payload", lastLoaded, err)
		}
		setMiss, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{"GET http://wide.local/unrelated"})
		if !ok || len(setMiss.Candidates) != 0 {
			t.Fatalf("wide unrelated key = (%+v, %v), want (empty, true)", setMiss.Candidates, ok)
		}
	})

	t.Run("above_pivot_cap_real_disk_mocks", func(t *testing.T) {
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })

		const (
			numKeys  = 32
			numTests = maxColdPivotEntries/numKeys + 4
		)
		owners := make(map[string]string, numKeys*2)
		order := make([]string, 0, numTests)
		for ti := 0; ti < numTests; ti++ {
			order = append(order, fmt.Sprintf("test-%04d", ti))
		}
		for ki := 0; ki < numKeys; ki++ {
			url := fmt.Sprintf("http://pivot.local/k/%d", ki)
			nEarly := fmt.Sprintf("p-%d-early", ki)
			nLate := fmt.Sprintf("p-%d-late", ki)
			owners[nEarly] = "test-0001"
			owners[nLate] = fmt.Sprintf("test-%04d", numTests-1)
			if err := disk.Add(makeColdHTTPMock(nEarly, url, "early", base.Add(10*time.Second))); err != nil {
				t.Fatalf("disk.Add(%s): %v", nEarly, err)
			}
			if err := disk.Add(makeColdHTTPMock(nLate, url, "late", base.Add(20*time.Second))); err != nil {
				t.Fatalf("disk.Add(%s): %v", nLate, err)
			}
		}
		disk.Finalize()

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
		mm.SetColdCacheOwners(owners, order, nil, false)
		mm.SetColdCacheSource(disk.RangeKeysMeta)

		for ti := 0; ti < numTests; ti++ {
			mm.ServeExactTest(order[ti], nil)
			for ki := 0; ki < numKeys; ki++ {
				k := fmt.Sprintf("GET http://pivot.local/k/%d", ki)
				if _, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{k}); !ok {
					t.Fatalf("pivot lookup (test=%s, key=%s) = false, want true", order[ti], k)
				}
			}
		}
		if gotPivots := mm.coldCacheCachedPivotCount(); gotPivots > maxColdPivotEntries {
			t.Fatalf("cached pivots = %d (> maxColdPivotEntries=%d)", gotPivots, maxColdPivotEntries)
		}

		// Above pivot cap: test-0500 still gets nearest earlier winner (p-0-early).
		mm.ServeExactTest("test-0500", nil)
		setMid, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{"GET http://pivot.local/k/0"})
		if !ok {
			t.Fatal("above-pivot-cap lookup = false, want true")
		}
		var winner integrations.ColdCacheCandidate
		setMid.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
			winner = c
			return false
		})
		if winner.Name != "p-0-early" {
			t.Fatalf("above-pivot-cap winner = %q, want p-0-early", winner.Name)
		}
	})
}

// TestColdCacheReadPool_RealWrapperChainKeepsIndexOn verifies that the real
// product store wrapper chain (Proxy.scopedFor -> ServingFor -> HoldToRound ->
// HideBackgroundForCall -> DiagnoseInCallView) over a budget-indexed DiskMocks
// store keeps the cold-cache pool and per-set index ON (KeptGeneration Rev,
// indexBuilds == 1, key bucket cached once across repeated reads).
func TestColdCacheReadPool_RealWrapperChainKeepsIndexOn(t *testing.T) {
	registerTestColdHTTPKeys(t)
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)

	url := "http://real-chain.local/config"
	key := "GET " + url
	m1 := makeColdHTTPMock("m-t1", url, "from-t1", base.Add(10*time.Second))
	if err := disk.Add(m1); err != nil {
		t.Fatalf("disk.Add: %v", err)
	}
	disk.Finalize()

	p := New(zap.NewNop(), nil, &config.Config{})
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	p.setMockManager(mm)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.SetColdCacheSource(disk.RangeKeysMeta)
	mm.SetColdCacheOwners(map[string]string{"m-t1": "test-1"}, []string{"test-1", "test-2"}, nil, false)
	mm.ServeExactTest("test-2", nil)

	// Walk the real connection + per-call parser wrapper chain.
	connDb := p.scopedFor(uint32(os.Getpid()), mm)
	servingDb := connDb.(integrations.ServeTeller).ServingFor(nil)
	heldDb, restaged := integrations.HoldToRound(servingDb, integrations.MarkCallRound(connDb))
	if restaged() {
		t.Fatal("freshly held round reported restaged")
	}
	bgDb := heldDb.(integrations.CallBackgroundHider).HideBackgroundForCall(false, func() bool { return false })
	diagDb := integrations.DiagnoseInCallView(bgDb)

	wantRev := mm.RecordedSetGen()
	if wantRev == 0 || !integrations.KeptGeneration(wantRev) {
		t.Fatalf("RecordedSetGen = %d, want non-zero KeptGeneration", wantRev)
	}

	for i, view := range []integrations.MockMemDb{connDb, servingDb, heldDb, bgDb, diagDb} {
		set, ok := integrations.ColdCacheReadPool(view, models.HTTP, []string{key})
		if !ok || set.Rev != wantRev || len(set.Candidates) != 1 || set.Candidates[0].Name != "m-t1" {
			t.Fatalf("wrapper %d: got (Rev=%d, len=%d, ok=%v), want (Rev=%d, 1, true)",
				i, set.Rev, len(set.Candidates), ok, wantRev)
		}
	}
	if builds := mm.coldCacheIndexBuilds(); builds != 1 {
		t.Fatalf("indexBuilds across real wrapper chain = %d, want 1", builds)
	}
	if keys := mm.coldCacheCachedKeyCount(); keys != 1 {
		t.Fatalf("cachedKeys across real wrapper chain = %d, want 1", keys)
	}
}

// TestColdCacheReadPool_ScopedMockDbLive20kTwoPids proves that multi-process
// scopedMockDb.live cold reads over 20,000 resident recordings reuse the
// store's own RecordedSetGen index (index_builds == 1, process-keyed buckets,
// Rev == 0 handed to the parser, Pivot and SkipNames per call) and answer
// 1,000 cold reads across two pids within 1.10x of the released version's resident lookup.
func TestColdCacheReadPool_ScopedMockDbLive20kTwoPids(t *testing.T) {
	// Disable exactViewVerify so both arms measure real production lookup time
	// rather than verify-mode full-tree RBT scans.
	prevVerify := exactViewVerify.Swap(false)
	t.Cleanup(func() { exactViewVerify.Store(prevVerify) })

	starts.Default.Reset()
	t.Cleanup(starts.Default.Reset)

	t.Cleanup(models.RegisterRequestKeys(models.REDIS, func(m *models.Mock) []string {
		if m == nil {
			return nil
		}
		if k := m.Spec.Metadata["redis_key"]; k != "" {
			return []string{k}
		}
		return nil
	}))

	const (
		totalMocks   = 20_000
		coldReads    = 1_000
		distinctKeys = 500
		coldKeys     = 100
		testsPerProc = 100
		rounds       = 3
	)
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	resident := make([]*models.Mock, 0, totalMocks)
	owners := make(map[string]string, totalMocks)
	procOwners := make(map[string]string, totalMocks)
	order := make([]string, 0, testsPerProc*2)
	windows := make([]models.TestWindow, 0, testsPerProc*2)
	for _, proc := range []string{"svc1", "svc2"} {
		for ti := 0; ti < testsPerProc; ti++ {
			id := fmt.Sprintf("%s::t%04d", proc, ti)
			order = append(order, id)
			start := base.Add(time.Duration(len(windows)*100) * time.Millisecond)
			windows = append(windows, models.TestWindow{TestCase: id, Start: start, End: start.Add(99 * time.Millisecond)})
		}
	}
	for i := 0; i < totalMocks; i++ {
		proc := "svc1"
		if i%2 == 1 {
			proc = "svc2"
		}
		name := fmt.Sprintf("%s-mock-%05d", proc, i)
		rk := fmt.Sprintf("GET key:%04d", (i/2)%distinctKeys)
		// Assign owners across tests 0..98 (coprime to distinctKeys=500) so
		// open test t0099 exercises cold-cache reads across every queried key.
		owner := fmt.Sprintf("%s::t%04d", proc, (i/2)%(testsPerProc-1))
		owners[name] = owner
		procOwners[name] = proc
		resident = append(resident, makeColdRedisMock(name, rk, "val-"+name, base.Add(time.Duration(i)*time.Millisecond)))
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SeedRecordedWindows(windows)
	mm.SetMocksWithWindow(nil, resident, models.BaseTime, base.Add(24*time.Hour))
	mm.SetExactMatching(true)
	mm.SetColdCacheOwners(owners, order, nil, true)
	mm.SetColdCacheProcessOwners(procOwners)

	const pid1, pid2 uint32 = 44001, 44002
	starts.Default.Begin(pid1, "svc1::t0099", "svc1", false, base)
	starts.Default.Begin(pid2, "svc2::t0099", "svc2", false, base)
	s1 := &scopedMockDb{MockMemDb: mm, pid: pid1, live: true}
	s2 := &scopedMockDb{MockMemDb: mm, pid: pid2, live: true}

	// Build baseline the released version-style key index on the same 20,000 resident mocks.
	ix := &integrations.MockIndex{Keys: models.RequestKeys}

	baseWalls := make([]time.Duration, 0, rounds)
	poolWalls := make([]time.Duration, 0, rounds)

	for round := 0; round < rounds; round++ {
		// Arm 1: the released version-equivalent resident keyed lookup + process filter.
		baseStart := time.Now()
		for i := 0; i < coldReads; i++ {
			rk := fmt.Sprintf("GET key:%04d", (i/2)%coldKeys)
			wantPrefix := "svc1-"
			if i%2 == 1 {
				wantPrefix = "svc2-"
			}
			cands := mm.unfiltered.keyedValues(ix, []string{rk}, models.REDIS)
			var picked *models.Mock
			for _, m := range cands {
				if m != nil && strings.HasPrefix(m.Name, wantPrefix) {
					picked = m
					break
				}
			}
			if picked == nil || !strings.HasPrefix(picked.Name, wantPrefix) {
				t.Fatalf("round %d baseline(%d): picked=%v want prefix %s", round, i, picked, wantPrefix)
			}
		}
		baseWall := time.Since(baseStart)
		baseWalls = append(baseWalls, baseWall)

		// Arm 2: ColdCacheReadPool through scopedMockDb.live across two pids.
		poolStart := time.Now()
		for i := 0; i < coldReads; i++ {
			rk := fmt.Sprintf("GET key:%04d", (i/2)%coldKeys)
			view := s1
			wantPrefix := "svc1-"
			if i%2 == 1 {
				view = s2
				wantPrefix = "svc2-"
			}
			set, ok := integrations.ColdCacheReadPool(view, models.REDIS, []string{rk})
			if !ok || set.Rev != 0 || len(set.Candidates) == 0 {
				t.Fatalf("round %d scoped live(%d): ok=%v rev=%d len=%d", round, i, ok, set.Rev, len(set.Candidates))
			}
			var loaded *models.Mock
			var loadErr error
			set.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
				if !strings.HasPrefix(c.Name, wantPrefix) {
					t.Fatalf("round %d scoped live(%d): cross-process candidate %q for %s", round, i, c.Name, wantPrefix)
				}
				loaded, loadErr = c.Load()
				return false
			})
			if loadErr != nil || loaded == nil || !strings.HasPrefix(loaded.Name, wantPrefix) {
				t.Fatalf("round %d scoped live load(%d): err=%v loaded=%v", round, i, loadErr, loaded)
			}
		}
		poolWall := time.Since(poolStart)
		poolWalls = append(poolWalls, poolWall)

		t.Logf("SCOPED_LIVE_20K_ROUND round=%d base_wall_ms=%.2f pool_wall_ms=%.2f index_builds=%d cached_keys=%d cached_pivots=%d",
			round+1,
			float64(baseWall.Microseconds())/1000.0,
			float64(poolWall.Microseconds())/1000.0,
			mm.coldCacheIndexBuilds(),
			mm.coldCacheCachedKeyCount(),
			mm.coldCacheCachedPivotCount(),
		)
	}

	slices.Sort(baseWalls)
	slices.Sort(poolWalls)
	medBaseWall := baseWalls[rounds/2]
	medPoolWall := poolWalls[rounds/2]
	wallRatio := float64(medPoolWall) / float64(medBaseWall)

	t.Logf("SCOPED_LIVE_20K median_base_wall_ms=%.2f median_pool_wall_ms=%.2f wall_ratio=%.3fx index_builds=%d cached_keys=%d cached_pivots=%d",
		float64(medBaseWall.Microseconds())/1000.0,
		float64(medPoolWall.Microseconds())/1000.0,
		wallRatio,
		mm.coldCacheIndexBuilds(),
		mm.coldCacheCachedKeyCount(),
		mm.coldCacheCachedPivotCount(),
	)

	if builds := mm.coldCacheIndexBuilds(); builds != 1 {
		t.Fatalf("index_builds = %d, want 1", builds)
	}
	if keys := mm.coldCacheCachedKeyCount(); keys != coldKeys*2 {
		t.Fatalf("cached_keys = %d, want %d (both pids sharing all %d keys)", keys, coldKeys*2, coldKeys)
	}
	if pivots := mm.coldCacheCachedPivotCount(); pivots != 0 {
		t.Fatalf("cached_pivots = %d, want 0 (Pivot stays per call)", pivots)
	}
	mm.treesMu.RLock()
	unfiltered := mm.unfiltered
	mm.treesMu.RUnlock()
	unfiltered.mu.RLock()
	nameIndexed := unfiltered.trackByName
	unfiltered.mu.RUnlock()
	if !nameIndexed {
		t.Fatalf("resident unfiltered tree did not arm trackByName for O(1) Load()")
	}
	if wallRatio > 1.10 {
		t.Fatalf("median wall ratio = %.3fx (> 1.10x limit)", wallRatio)
	}

	mm.ResetForReplaySession()
	if mm.coldCacheCachedKeyCount() != 0 {
		t.Fatalf("after ResetForReplaySession cachedKeys = %d, want 0", mm.coldCacheCachedKeyCount())
	}
}

// TestColdCacheReadPool_FindResidentByNameAndKind verifies that resident
// cold-cache Load() resolves duplicate mock names with different Kinds through
// TreeDb.byNameDup under a single RLock and falls back cleanly on unindexed
// trees.
func TestColdCacheReadPool_FindResidentByNameAndKind(t *testing.T) {
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	t.Run("duplicate_name_distinct_kind_in_indexed_tree", func(t *testing.T) {
		httpMock := makeColdHTTPMock("dup-m", "http://dup.local/x", "http-body", base.Add(1*time.Second))
		redisMock := makeColdRedisMock("dup-m", "GET dup", "redis-val", base.Add(2*time.Second))

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow(nil, []*models.Mock{httpMock, redisMock}, models.BaseTime, base.Add(time.Hour))
		mm.enableTierNameIndexes()

		gotHTTP, err := mm.findResidentMockByName(models.HTTP, "dup-m")
		if err != nil || gotHTTP != httpMock {
			t.Fatalf("findResidentMockByName(HTTP, dup-m) = (%v, %v), want %p", gotHTTP, err, httpMock)
		}
		gotRedis, err := mm.findResidentMockByName(models.REDIS, "dup-m")
		if err != nil || gotRedis != redisMock {
			t.Fatalf("findResidentMockByName(REDIS, dup-m) = (%v, %v), want %p", gotRedis, err, redisMock)
		}
		gotMissing, err := mm.findResidentMockByName(models.Postgres, "dup-m")
		if err != nil || gotMissing != nil {
			t.Fatalf("findResidentMockByName(Postgres, dup-m) = (%v, %v), want nil", gotMissing, err)
		}
	})

	t.Run("unindexed_tree_fallback", func(t *testing.T) {
		redisMock := makeColdRedisMock("unidx-m", "GET k", "val", base.Add(time.Second))
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow(nil, []*models.Mock{redisMock}, models.BaseTime, base.Add(time.Hour))

		got, err := mm.findResidentMockByName(models.REDIS, "unidx-m")
		if err != nil || got != redisMock {
			t.Fatalf("unindexed findResidentMockByName = (%v, %v), want %p", got, err, redisMock)
		}
	})
}

// TestColdCacheReadPool_ScopedPerCallPivotAndSkipNames proves that with
// firstRecordedFirst=false (nearest-earlier pivot mode), scopedMockDb callers
// reuse the store's RecordedSetGen set metadata and process-keyed bucket while
// computing Pivot and SkipNames per call (cached_pivots == 0, Rev == 0).
func TestColdCacheReadPool_ScopedPerCallPivotAndSkipNames(t *testing.T) {
	registerTestColdHTTPKeys(t)
	starts.Default.Reset()
	t.Cleanup(starts.Default.Reset)

	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	url := "http://pivot.local/cfg"
	key := "GET " + url

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.SetExactMatching(true)
	mm.SetColdCacheOwners(
		map[string]string{
			"m-t1": "svc1::t1",
			"m-t3": "svc1::t3",
			"m-t5": "svc1::t5",
		},
		[]string{"svc1::t1", "svc1::t2", "svc1::t3", "svc1::t4", "svc1::t5"},
		nil,
		false, // nearest-earlier pivot mode
	)
	mm.SetColdCacheProcessOwners(map[string]string{
		"m-t1": "svc1",
		"m-t3": "svc1",
		"m-t5": "svc1",
	})
	mm.SetColdCacheSource(func(kind models.Kind, keys []string, visit func(agent.ColdCacheEntry) bool) error {
		for idx, name := range []string{"m-t1", "m-t3", "m-t5"} {
			n := name
			visit(agent.ColdCacheEntry{
				Name:       n,
				RecordedAt: base.Add(time.Duration(idx+1) * time.Second),
				Key:        keys[0],
				Load:       func() (*models.Mock, error) { return &models.Mock{Name: n, Kind: kind}, nil },
			})
		}
		return nil
	})

	const pidA, pidB uint32 = 45001, 45002
	starts.Default.Begin(pidA, "svc1::t2", "svc1", false, base)
	starts.Default.Begin(pidB, "svc1::t4", "svc1", false, base)
	viewA := &scopedMockDb{MockMemDb: mm, pid: pidA, live: true}
	viewB := &scopedMockDb{MockMemDb: mm, pid: pidB, live: true}

	setA, ok := integrations.ColdCacheReadPool(viewA, models.HTTP, []string{key})
	if !ok || setA.Rev != 0 || setA.Pivot != 1 {
		t.Fatalf("viewA (t2): got (ok=%v rev=%d pivot=%d), want (true, 0, 1)", ok, setA.Rev, setA.Pivot)
	}
	var winA string
	setA.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
		winA = c.Name
		return false
	})
	if winA != "m-t1" {
		t.Fatalf("viewA winner = %q, want m-t1", winA)
	}

	setB, ok := integrations.ColdCacheReadPool(viewB, models.HTTP, []string{key})
	if !ok || setB.Rev != 0 || setB.Pivot != 2 {
		t.Fatalf("viewB (t4): got (ok=%v rev=%d pivot=%d), want (true, 0, 2)", ok, setB.Rev, setB.Pivot)
	}
	var winB string
	setB.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
		winB = c.Name
		return false
	})
	if winB != "m-t3" {
		t.Fatalf("viewB winner = %q, want m-t3", winB)
	}

	// Verify per-call SkipNames isolation through src.allow on the same key.
	p := New(zap.NewNop(), nil, &config.Config{})
	p.SetMappedUniverse([]string{"m-t1", "m-t3", "m-t5"})
	const pidC uint32 = 45003
	p.SetWorkerScope(pidC, []string{"m-t3"})
	viewC := &scopedMockDb{MockMemDb: mm, src: p, chain: []uint32{pidC}}
	setC, ok := integrations.ColdCacheReadPool(viewC, models.HTTP, []string{key})
	if !ok || setC.Rev != 0 {
		t.Fatalf("viewC: got (ok=%v rev=%d), want (true, 0)", ok, setC.Rev)
	}
	var winC string
	setC.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
		winC = c.Name
		return false
	})
	if winC != "m-t1" {
		t.Fatalf("viewC (skipping m-t3) winner = %q, want m-t1", winC)
	}

	if builds := mm.coldCacheIndexBuilds(); builds != 1 {
		t.Fatalf("index_builds = %d, want 1", builds)
	}
	if keys := mm.coldCacheCachedKeyCount(); keys != 1 {
		t.Fatalf("cached_keys = %d, want 1 (same processKey bucket reused)", keys)
	}
	if pivots := mm.coldCacheCachedPivotCount(); pivots != 0 {
		t.Fatalf("cached_pivots = %d, want 0 (Pivot stays per call even with firstRecordedFirst=false)", pivots)
	}
}

// TestColdCacheReadPool_ScopedStraddlingSetDropAndRestage verifies that an
// in-flight scopedMockDb.live cold-cache lookup that straddles a set drop
// (ResetForReplaySession), a new set staging (SetMocksWithWindow), or Close:
//  1. never re-populates coldCacheShared after dropAll/Close and never wipes
//     a newer set's cache;
//  2. returns (ColdCacheSet{}, false) instead of a mixed-set snapshot;
//  3. lets the caller fall back to its normal lookup path (never a refusal);
//  4. stays race-free under concurrent cold reads, restages, and drops.
func TestColdCacheReadPool_ScopedStraddlingSetDropAndRestage(t *testing.T) {
	registerTestColdHTTPKeys(t)
	starts.Default.Reset()
	t.Cleanup(starts.Default.Reset)

	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	url := "http://race.local/cfg"
	key := "GET " + url

	t.Run("straddle_set_drop_leaves_cache_empty_and_returns_false", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
		mm.SetExactMatching(true)
		mm.SetColdCacheOwners(map[string]string{"set1-m": "svc1::t1"}, []string{"svc1::t1", "svc1::t2"}, nil, true)
		mm.SetColdCacheProcessOwners(map[string]string{"set1-m": "svc1"})

		entered := make(chan struct{})
		release := make(chan struct{})
		mm.SetColdCacheSource(func(kind models.Kind, keys []string, visit func(agent.ColdCacheEntry) bool) error {
			close(entered)
			<-release
			visit(agent.ColdCacheEntry{
				Name:       "set1-m",
				RecordedAt: base.Add(time.Second),
				Key:        keys[0],
				Load:       func() (*models.Mock, error) { return &models.Mock{Name: "set1-m", Kind: kind}, nil },
			})
			return nil
		})

		const pid uint32 = 46001
		starts.Default.Begin(pid, "svc1::t2", "svc1", false, base)
		view := &scopedMockDb{MockMemDb: mm, pid: pid, live: true}
		sharedPtr := mm.coldCache.shared.Load()

		type res struct {
			set integrations.ColdCacheSet
			ok  bool
		}
		done := make(chan res, 1)
		go func() {
			set, ok := integrations.ColdCacheReadPool(view, models.HTTP, []string{key})
			done <- res{set, ok}
		}()

		<-entered
		mm.ResetForReplaySession()
		close(release)

		got := <-done
		if got.ok || len(got.set.Candidates) != 0 {
			t.Fatalf("straddling set drop returned (%+v, %v), want (zero, false)", got.set, got.ok)
		}
		sharedPtr.mu.RLock()
		remMeta := len(sharedPtr.setMetaByKind)
		remKeys := len(sharedPtr.byKey)
		remPivots := len(sharedPtr.pivots)
		cacheGen := sharedPtr.cacheGen
		sharedPtr.mu.RUnlock()
		if remMeta != 0 || remKeys != 0 || remPivots != 0 || cacheGen != 0 {
			t.Fatalf("stale write re-populated dropped cache: meta=%d keys=%d pivots=%d gen=%d",
				remMeta, remKeys, remPivots, cacheGen)
		}
	})

	t.Run("straddle_new_set_preserves_set2_and_normal_path_answers", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		m1 := makeColdHTTPMock("set1-m", url, "v1", base.Add(1*time.Second))
		mm.SetMocksWithWindow(nil, []*models.Mock{m1}, models.BaseTime, base.Add(time.Hour))
		mm.SetExactMatching(true)
		mm.SetColdCacheOwners(map[string]string{"set1-m": "svc1::t1"}, []string{"svc1::t1", "svc1::t2"}, nil, true)
		mm.SetColdCacheProcessOwners(map[string]string{"set1-m": "svc1"})

		entered := make(chan struct{})
		release := make(chan struct{})
		mm.SetColdCacheSource(func(kind models.Kind, keys []string, visit func(agent.ColdCacheEntry) bool) error {
			close(entered)
			<-release
			visit(agent.ColdCacheEntry{
				Name:       "set1-m",
				RecordedAt: base.Add(1 * time.Second),
				Key:        keys[0],
				Load:       func() (*models.Mock, error) { return m1, nil },
			})
			return nil
		})

		const pid uint32 = 46002
		starts.Default.Begin(pid, "svc1::t2", "svc1", false, base)
		view := &scopedMockDb{MockMemDb: mm, pid: pid, live: true}
		sharedPtr := mm.coldCache.shared.Load()

		type res struct {
			set integrations.ColdCacheSet
			ok  bool
		}
		done := make(chan res, 1)
		go func() {
			set, ok := integrations.ColdCacheReadPool(view, models.HTTP, []string{key})
			done <- res{set, ok}
		}()

		<-entered
		// Stage Set 2 while Set 1's cold-cache read is still in flight.
		m2 := makeColdHTTPMock("set2-m", url, "v2", base.Add(2*time.Second))
		mm.SetMocksWithWindow(nil, []*models.Mock{m2}, models.BaseTime, base.Add(2*time.Hour))
		mm.SetColdCacheOwners(map[string]string{"set2-m": "svc1::t1"}, []string{"svc1::t1", "svc1::t2"}, nil, true)
		mm.SetColdCacheProcessOwners(map[string]string{"set2-m": "svc1"})
		mm.SetColdCacheSource(func(kind models.Kind, keys []string, visit func(agent.ColdCacheEntry) bool) error {
			visit(agent.ColdCacheEntry{
				Name:       "set2-m",
				RecordedAt: base.Add(2 * time.Second),
				Key:        keys[0],
				Load:       func() (*models.Mock, error) { return m2, nil },
			})
			return nil
		})
		gen2 := mm.RecordedSetGen()
		set2Pre, ok2 := integrations.ColdCacheReadPool(view, models.HTTP, []string{key})
		if !ok2 || len(set2Pre.Candidates) != 1 || set2Pre.Candidates[0].Name != "set2-m" {
			t.Fatalf("Set 2 pre-release lookup = (%+v, %v), want set2-m", set2Pre, ok2)
		}

		// Release Set 1's stale in-flight call.
		close(release)
		got1 := <-done
		if got1.ok || len(got1.set.Candidates) != 0 {
			t.Fatalf("straddling Set 1 call returned (%+v, %v), want (zero, false)", got1.set, got1.ok)
		}

		// Set 2's cache must stay intact (cacheGen == gen2, still answers set2-m).
		sharedPtr.mu.RLock()
		gotGen := sharedPtr.cacheGen
		sharedPtr.mu.RUnlock()
		if gotGen != gen2 {
			t.Fatalf("stale Set 1 write clobbered Set 2 cacheGen: got %d, want %d", gotGen, gen2)
		}
		set2Post, ok2Post := integrations.ColdCacheReadPool(view, models.HTTP, []string{key})
		if !ok2Post || len(set2Post.Candidates) != 1 || set2Post.Candidates[0].Name != "set2-m" {
			t.Fatalf("Set 2 post-release lookup = (%+v, %v), want set2-m", set2Post, ok2Post)
		}

		// Normal-path fallback proof: when ColdCacheReadPool answers false (no
		// pool available, e.g. straddling or unowned), the parser takes its
		// normal store path and answers cleanly without refusing.
		parserLookup := func(db integrations.MockMemDb, wantURL string) (*models.Mock, bool) {
			if set, ok := integrations.ColdCacheReadPool(db, models.HTTP, []string{"GET " + wantURL}); ok {
				var hit *models.Mock
				set.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
					if loaded, err := c.Load(); err == nil && loaded != nil {
						hit = loaded
						return false
					}
					return true
				})
				if hit != nil {
					return hit, true
				}
			}
			// ColdCacheReadPool returned false: fall back to normal store path (never refuse).
			unfiltered, err := db.GetSessionScopedMocks()
			if err != nil {
				return nil, false
			}
			for _, m := range unfiltered {
				if m != nil && m.Kind == models.HTTP && m.Spec.HTTPReq != nil && m.Spec.HTTPReq.URL == wantURL {
					return m, true
				}
			}
			return nil, false
		}
		// Force ColdCacheReadPool to answer false (owners cleared while normal
		// staged mock m2 remains available in the store).
		mm.SetColdCacheOwners(nil, nil, nil, false)
		if _, poolOK := integrations.ColdCacheReadPool(view, models.HTTP, []string{key}); poolOK {
			t.Fatal("expected ColdCacheReadPool=false when owners absent")
		}
		fallbackHit, answered := parserLookup(view, url)
		if !answered || fallbackHit == nil || fallbackHit.Name != "set2-m" {
			t.Fatalf("normal fallback after ColdCacheReadPool=false got (%v, %v), want (set2-m, true)", fallbackHit, answered)
		}
	})

	t.Run("mid_set_drop_never_coalesces_post_drop_reader_with_stale_singleflight", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		const pid uint32 = 46005
		const url = "http://midset.local/api"
		const key = "GET " + url
		starts.Default.Begin(pid, "svc::t2", "svc", false, base)
		view := &scopedMockDb{MockMemDb: mm, pid: pid, live: true}

		mOther := makeColdHTTPMock("other-resident-m", "http://midset.local/other", "v0", base)
		mOld := makeColdHTTPMock("old-src-m", url, "v1", base.Add(time.Second))
		mNew := makeColdHTTPMock("new-src-m", url, "v2", base.Add(2*time.Second))

		mm.SetMocksWithWindow(nil, []*models.Mock{mOther}, models.BaseTime, base.Add(time.Hour))
		mm.SetColdCacheOwners(map[string]string{"old-src-m": "svc::t1", "new-src-m": "svc::t1"}, []string{"svc::t1", "svc::t2"}, nil, true)
		mm.SetColdCacheProcessOwners(map[string]string{"old-src-m": "svc", "new-src-m": "svc"})

		inOldSource := make(chan struct{})
		releaseOldSource := make(chan struct{})
		var oldSourceCalls atomic.Int32
		mm.SetColdCacheSource(func(kind models.Kind, keys []string, visit func(agent.ColdCacheEntry) bool) error {
			if oldSourceCalls.Add(1) == 1 {
				close(inOldSource)
				<-releaseOldSource
			}
			visit(agent.ColdCacheEntry{
				Name:       mOld.Name,
				RecordedAt: mOld.Spec.ReqTimestampMock,
				Key:        key,
				Load:       func() (*models.Mock, error) { return mOld, nil },
			})
			return nil
		})

		type poolRes struct {
			set integrations.ColdCacheSet
			ok  bool
		}
		staleDone := make(chan poolRes, 1)
		go func() {
			s, ok := integrations.ColdCacheReadPool(view, models.HTTP, []string{key})
			staleDone <- poolRes{set: s, ok: ok}
		}()
		<-inOldSource

		// Replace the cold-cache source WITHOUT bumping RecordedSetGen (only
		// dropSeq advances), mirroring mid-set staging updates.
		mm.SetColdCacheSource(func(kind models.Kind, keys []string, visit func(agent.ColdCacheEntry) bool) error {
			visit(agent.ColdCacheEntry{
				Name:       mNew.Name,
				RecordedAt: mNew.Spec.ReqTimestampMock,
				Key:        key,
				Load:       func() (*models.Mock, error) { return mNew, nil },
			})
			return nil
		})

		// A post-drop reader arriving while the pre-drop singleflight call is
		// still blocked must NOT coalesce onto it; it must observe only mNew.
		postDone := make(chan poolRes, 1)
		go func() {
			s, ok := integrations.ColdCacheReadPool(view, models.HTTP, []string{key})
			postDone <- poolRes{set: s, ok: ok}
		}()
		select {
		case pr := <-postDone:
			if !pr.ok || len(pr.set.Candidates) != 1 || pr.set.Candidates[0].Name != "new-src-m" {
				t.Fatalf("post-drop reader = (%+v, %v), want [new-src-m]", pr.set, pr.ok)
			}
		case <-time.After(3 * time.Second):
			close(releaseOldSource)
			t.Fatal("post-drop reader coalesced onto blocked pre-drop singleflight call")
		}

		// Release the pre-drop reader: it must return false and must not clobber
		// the post-drop cached bucket.
		close(releaseOldSource)
		sr := <-staleDone
		if sr.ok {
			t.Fatalf("stale pre-drop reader returned ok=true (%+v), want false", sr.set)
		}
		verifySet, okVerify := integrations.ColdCacheReadPool(view, models.HTTP, []string{key})
		if !okVerify || len(verifySet.Candidates) != 1 || verifySet.Candidates[0].Name != "new-src-m" {
			t.Fatalf("post-release cache lookup = (%+v, %v), want [new-src-m]", verifySet, okVerify)
		}
	})

	t.Run("concurrent_reads_with_restage_and_drop_race_free", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		const pid1, pid2 uint32 = 46003, 46004
		starts.Default.Begin(pid1, "svc1::t2", "svc1", false, base)
		starts.Default.Begin(pid2, "svc2::t2", "svc2", false, base)
		v1 := &scopedMockDb{MockMemDb: mm, pid: pid1, live: true}
		v2 := &scopedMockDb{MockMemDb: mm, pid: pid2, live: true}

		var stop atomic.Bool
		var wg sync.WaitGroup
		for _, v := range []*scopedMockDb{v1, v2} {
			view := v
			wg.Add(1)
			go func() {
				defer wg.Done()
				for !stop.Load() {
					_, _ = integrations.ColdCacheReadPool(view, models.HTTP, []string{key})
				}
			}()
		}
		for iter := 0; iter < 25; iter++ {
			m1 := makeColdHTTPMock(fmt.Sprintf("svc1-%d", iter), url, "v1", base.Add(time.Duration(iter)*time.Millisecond))
			m2 := makeColdHTTPMock(fmt.Sprintf("svc2-%d", iter), url, "v2", base.Add(time.Duration(iter+1)*time.Millisecond))
			mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2}, models.BaseTime, base.Add(time.Hour))
			mm.SetColdCacheOwners(
				map[string]string{m1.Name: "svc1::t1", m2.Name: "svc2::t1"},
				[]string{"svc1::t1", "svc1::t2", "svc2::t1", "svc2::t2"},
				nil,
				true,
			)
			mm.SetColdCacheProcessOwners(map[string]string{m1.Name: "svc1", m2.Name: "svc2"})
			if iter%5 == 4 {
				mm.ResetForReplaySession()
			}
		}
		stop.Store(true)
		wg.Wait()

		sharedPtr := mm.coldCache.shared.Load()
		mm.ResetForReplaySession()
		sharedPtr.mu.RLock()
		left := len(sharedPtr.setMetaByKind) + len(sharedPtr.byKey) + len(sharedPtr.pivots)
		sharedPtr.mu.RUnlock()
		if left != 0 {
			t.Fatalf("after concurrent stress + final ResetForReplaySession retained %d entries, want 0", left)
		}
	})
}

// TestColdCachePoolScoped_UnrecordedTestRefused proves that in live mock replay
// (coldCachePoolScoped / scopedMockDb), a brand-new test absent from the
// recorded test order and owning no recordings never borrows another test's
// recording from cold-cache, whereas a recorded test that made zero calls at
// record time (still present in the recorded test order) keeps cold-cache
// lookup.
func TestColdCachePoolScoped_UnrecordedTestRefused(t *testing.T) {
	starts.Default.Reset()
	t.Cleanup(starts.Default.Reset)

	base := time.Date(2026, 12, 26, 7, 0, 0, 0, time.UTC)
	url := "http://shop.local/price/book"
	key := "GET " + url
	m1 := makeColdHTTPMock("mock-book-1", url, `{"price":10}`, base)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(nil, []*models.Mock{m1}, models.BaseTime, base.Add(time.Hour))
	mm.SetExactMatching(true)
	mm.SetColdCacheOwners(
		map[string]string{m1.Name: "TestResponseChanged"},
		[]string{"TestResponseChanged", "TestWarmCacheHit"},
		nil,
		true,
	)
	mm.SetColdCacheSource(func(_ models.Kind, keys []string, visit func(agent.ColdCacheEntry) bool) error {
		visit(agent.ColdCacheEntry{
			Name:       m1.Name,
			RecordedAt: base,
			Key:        keys[0],
			Load:       func() (*models.Mock, error) { return m1, nil },
		})
		return nil
	})

	const pidNew, pidWarm uint32 = 47001, 47002
	starts.Default.Begin(pidNew, "TestLaneNewCall", "", false, base)
	starts.Default.Begin(pidWarm, "TestWarmCacheHit", "", false, base)

	t.Run("unrecorded_test_gets_no_other_tests_recording", func(t *testing.T) {
		view := &scopedMockDb{MockMemDb: mm, pid: pidNew, live: true}
		if set, got := integrations.ColdCacheReadPool(view, models.HTTP, []string{key}); got || len(set.Candidates) > 0 {
			t.Fatalf("unrecorded TestLaneNewCall must not borrow cold-cache mocks: got ok=%v candidates=%d", got, len(set.Candidates))
		}
	})

	t.Run("recorded_zero_mock_test_keeps_cold_cache_lookup", func(t *testing.T) {
		view := &scopedMockDb{MockMemDb: mm, pid: pidWarm, live: true}
		set, got := integrations.ColdCacheReadPool(view, models.HTTP, []string{key})
		if !got || len(set.Candidates) != 1 || set.Candidates[0].Name != m1.Name {
			t.Fatalf("recorded TestWarmCacheHit must keep cold-cache lookup: got ok=%v candidates=%v", got, set.Candidates)
		}
	})
}

// TestColdCacheReadPool_BetweenTestsAheadWorkerReadWhileTestOpen verifies at
// the store layer (with a test open in MockManager) that an equal READ recorded
// once between later tests (e.g. between tests 20 and 21) and staged in the
// worker scope (SetColdCacheOwnersWithSource workers, ServeExactWorker, and
// ServeExactBackground) is returned by ColdCacheReadPool while an earlier test
// (test 5) is open, for both HTTP and MySQL kinds and across both the primary
// ColdCacheSource and fallback RecordingSource paths, without consuming the
// recording, while keeping Pivot priority ordering, MappedToOtherTest, and
// ColdExcluded filtering intact.
func TestColdCacheReadPool_BetweenTestsAheadWorkerReadWhileTestOpen(t *testing.T) {
	registerTestColdHTTPKeys(t)
	t.Cleanup(models.RegisterRequestKeys(models.MySQL, func(m *models.Mock) []string {
		if m == nil || m.Kind != models.MySQL || m.Spec.Metadata == nil {
			return nil
		}
		if q := m.Spec.Metadata["sql_key"]; q != "" {
			return []string{"Q:" + q}
		}
		return nil
	}))

	makeColdMySQLMock := func(name, sqlKey string, at time.Time) *models.Mock {
		return &models.Mock{
			Version: "api.keploy.io/v1beta1",
			Name:    name,
			Kind:    models.MySQL,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":    "mocks",
					"sql_key": sqlKey,
				},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:        models.LifetimePerTest,
				LifetimeDerived: true,
			},
		}
	}

	base := time.Date(2026, 12, 27, 3, 0, 0, 0, time.UTC)
	windows := make([]models.TestWindow, 0, 25)
	order := make([]string, 0, 25)
	for i := 1; i <= 25; i++ {
		id := fmt.Sprintf("test-%d", i)
		order = append(order, id)
		start := base.Add(time.Duration(i*10) * time.Second)
		windows = append(windows, models.TestWindow{
			TestCase: id,
			Start:    start,
			End:      start.Add(5 * time.Second),
		})
	}
	// Gap between test-2 [20s,25s] and test-3 [30s,35s] -> 27s.
	gap2At := base.Add(27 * time.Second)
	// Test-5 window is [50s,55s].
	t5At := base.Add(52 * time.Second)
	// Gap between test-20 [200s,205s] and test-21 [210s,215s] -> 207s.
	gap20At := base.Add(207 * time.Second)

	for _, tc := range []struct {
		name           string
		kind           models.Kind
		useRecFallback bool
		fromMapping    bool
		withBackground bool
	}{
		{"http_primary_window_derived", models.HTTP, false, false, false},
		{"http_primary_proven_bg_mapping", models.HTTP, false, true, true},
		{"http_recording_source_fallback", models.HTTP, true, false, true},
		{"mysql_primary_window_derived", models.MySQL, false, false, false},
		{"mysql_primary_proven_bg", models.MySQL, false, true, true},
		{"mysql_recording_source_fallback", models.MySQL, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ownT5, aheadGap20, sharedGap2, sharedGap20, excludedGap20 *models.Mock
			var aheadKey, sharedKey string

			if tc.kind == models.HTTP {
				ownT5 = makeColdHTTPMock("mock-t5-own", "http://127.0.0.1:8097/own/1000005", "own-5", t5At)
				aheadURL := "http://127.0.0.1:8097/own/2005890"
				aheadKey = "GET " + aheadURL
				aheadGap20 = makeColdHTTPMock("mock-gap20-ahead", aheadURL, "own-2005890", gap20At)

				sharedURL := "http://127.0.0.1:8097/own/shared"
				sharedKey = "GET " + sharedURL
				sharedGap2 = makeColdHTTPMock("mock-gap2-shared", sharedURL, "v-gap2", gap2At)
				sharedGap20 = makeColdHTTPMock("mock-gap20-shared", sharedURL, "v-gap20", gap20At.Add(time.Second))

				excludedGap20 = makeColdHTTPMock("mock-gap20-undelivered", aheadURL, "bad", gap20At.Add(2*time.Second))
				excludedGap20.MarkUndelivered()
			} else {
				ownT5 = makeColdMySQLMock("mock-t5-own", "SELECT value FROM own WHERE id=1000005", t5At)
				aheadSQL := "SELECT value FROM own WHERE id=2005890"
				aheadKey = "Q:" + aheadSQL
				aheadGap20 = makeColdMySQLMock("mock-gap20-ahead", aheadSQL, gap20At)

				sharedSQL := "SELECT value FROM own WHERE id=999999"
				sharedKey = "Q:" + sharedSQL
				sharedGap2 = makeColdMySQLMock("mock-gap2-shared", sharedSQL, gap2At)
				sharedGap20 = makeColdMySQLMock("mock-gap20-shared", sharedSQL, gap20At.Add(time.Second))

				excludedGap20 = makeColdMySQLMock("mock-gap20-undelivered", aheadSQL, gap20At.Add(2*time.Second))
				excludedGap20.MarkUndelivered()
			}

			disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(1 << 20)
			for _, mk := range []*models.Mock{ownT5, aheadGap20, sharedGap2, sharedGap20, excludedGap20} {
				if err := disk.Add(mk); err != nil {
					t.Fatalf("disk.Add(%s): %v", mk.Name, err)
				}
			}
			disk.Finalize()

			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SeedRecordedWindows(windows)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
			if tc.useRecFallback {
				mm.SetRecordingSource(disk.RangeKeys)
			} else {
				mm.SetColdCacheSource(disk.RangeKeysMeta)
			}

			allWorkers := []string{aheadGap20.Name, sharedGap2.Name, sharedGap20.Name, excludedGap20.Name}
			mm.SetColdCacheOwnersWithSource(
				map[string]string{ownT5.Name: "test-5"},
				order,
				allWorkers,
				false,
				tc.fromMapping,
			)
			if tc.withBackground {
				mm.ServeExactBackground(models.RecordedWithS12Routing, nil, allWorkers)
			}
			// Stage reached worker mocks at test-5 (gap-2 reached; gap-20 lies ahead).
			mm.ServeExactWorker([]string{sharedGap2.Name})
			mm.ServeExactTest("test-5", []*models.Mock{ownT5})

			// 1. Ahead between-tests read recorded between test-20 and test-21
			//    MUST be returned while test-5 is open, classified as between tests,
			//    and excluded undelivered mocks must still be omitted.
			setAhead, ok := integrations.ColdCacheReadPool(mm, tc.kind, []string{aheadKey})
			if !ok {
				t.Fatalf("ColdCacheReadPool(test-5, %s) = false, want true", aheadKey)
			}
			var gotAhead []integrations.ColdCacheCandidate
			setAhead.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
				gotAhead = append(gotAhead, c)
				return true
			})
			if len(gotAhead) != 1 || gotAhead[0].Name != aheadGap20.Name || gotAhead[0].OwnerTest != integrations.ColdCacheBetweenTests {
				t.Fatalf("ahead candidates = %+v, want only (%q, owner=%q)", gotAhead, aheadGap20.Name, integrations.ColdCacheBetweenTests)
			}
			loaded, err := gotAhead[0].Load()
			if err != nil || loaded == nil || loaded.Name != aheadGap20.Name {
				t.Fatalf("ahead Load() = (%+v, %v), want %q", loaded, err, aheadGap20.Name)
			}

			// Non-consuming keep & zero cross-test noise charge for between-tests hit.
			if first := integrations.RecordColdCacheRead(mm, tc.kind, aheadKey, gotAhead[0].OwnerTest, gotAhead[0].Name); !first {
				t.Fatal("RecordColdCacheRead first = false, want true")
			}
			if consumed := mm.GetConsumedMocks(); len(consumed) != 0 {
				t.Fatalf("cold-cache ahead read must not consume recording; consumed = %+v", consumed)
			}
			if xhits := mm.ColdCacheCrossTestHits(); len(xhits) != 0 {
				t.Fatalf("between-tests cold-cache read must not charge cross-test hits; got = %+v", xhits)
			}
			served, _ := mm.ColdCacheStats()
			if !slices.Contains(served, aheadGap20.Name) {
				t.Fatalf("ColdCacheStats served = %v, want to contain %q", served, aheadGap20.Name)
			}

			// 2. Priority ordering (Pivot): earlier gap-2 MUST precede ahead gap-20
			//    while test-5 is open, and advancing ServeExactWorker for test-21
			//    must keep both available with gap-20 now nearest-before test-21.
			setShared, ok := integrations.ColdCacheReadPool(mm, tc.kind, []string{sharedKey})
			if !ok {
				t.Fatalf("ColdCacheReadPool(test-5, %s) = false, want true", sharedKey)
			}
			var orderT5 []string
			setShared.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
				orderT5 = append(orderT5, c.Name)
				return true
			})
			if !slices.Equal(orderT5, []string{sharedGap2.Name, sharedGap20.Name}) {
				t.Fatalf("test-5 shared priority order = %v, want [%s %s]", orderT5, sharedGap2.Name, sharedGap20.Name)
			}

			// Worker-scope MappedToOtherTest invariant must still report false.
			if integrations.MappedToOtherTest(mm, aheadGap20.Name) {
				t.Fatalf("MappedToOtherTest(%q) = true, want false for worker-scope recording", aheadGap20.Name)
			}

			// Advance to test-21 with gap-20 now in ServeExactWorker: gap-20 must
			// now precede gap-2 (nearest-before test-21).
			mm.ServeExactWorker([]string{sharedGap2.Name, aheadGap20.Name, sharedGap20.Name})
			mm.ServeExactTest("test-21", nil)
			setShared21, ok := integrations.ColdCacheReadPool(mm, tc.kind, []string{sharedKey})
			if !ok {
				t.Fatalf("ColdCacheReadPool(test-21, %s) = false, want true", sharedKey)
			}
			var orderT21 []string
			setShared21.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
				orderT21 = append(orderT21, c.Name)
				return true
			})
			if !slices.Equal(orderT21, []string{sharedGap20.Name, sharedGap2.Name}) {
				t.Fatalf("test-21 shared priority order = %v, want [%s %s]", orderT21, sharedGap20.Name, sharedGap2.Name)
			}
		})
	}
}
