package proxy

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type testPreparedHTTPEntry struct {
	name      string
	reqTime   time.Time
	echoValue string
}

type testPreparedHTTPSummary struct {
	count      int
	anyEchoed  bool
	latestTime time.Time
}

// TestRunSharedShapeScan_RealMockManager_200CallersAndLifecycle verifies
// integrations.RunSharedShapeScan and integrations.RunSharedPreparedShapeScan
// end-to-end against a real MockManager and DiskMocks (including heldScope
// pinning, 200 concurrent callers, 6,000-mock compact prepare+fold fitting
// under 4 MiB with Complete=true, explicit 512-item truncation, pause/open-test
// isolation, and WhenRestaged cleanup).
func TestRunSharedShapeScan_RealMockManager_200CallersAndLifecycle(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 3, 0, 0, 0, time.UTC)
	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetSortByReqTime()

	const nTotal = 6000
	poolNames := make([]string, 0, nTotal)
	for i := 0; i < nTotal; i++ {
		ts := t0.Add(16*time.Second + time.Duration(i)*time.Microsecond)
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("ord-%05d", i),
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type": "HTTP_CLIENT",
					"name": fmt.Sprintf("ord-%05d", i),
				},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method("POST"),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://127.0.0.1:8097/orders",
					Header:     map[string]string{"Host": "127.0.0.1:8097", "Content-Type": "application/json"},
					Body:       fmt.Sprintf(`{"id":%d}`, i),
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       fmt.Sprintf(`{"ok":%d}`, i),
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime: models.LifetimePerTest,
			},
		}
		poolNames = append(poolNames, m.Name)
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add %d: %v", i, err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SetRecordedDiskStores([]*DiskMocks{disk})
	mm.SetRecordedAll(disk.RangeAll)
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "test-2", Start: t0.Add(25 * time.Second), End: t0.Add(30 * time.Second)},
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, poolNames)

	const callers = 200

	// 1. RunSharedPreparedShapeScan over all 6,000 recordings with compact
	//    prepare(m) T (~128 B each -> 768 KB < 4 MiB default cap):
	//    200 concurrent callers trigger 1 disk scan and 6,000 prepare() calls
	//    total (NOT 200 x 6,000), ALL 200 receive Complete=true, Truncated=false,
	//    len=6000, cap=6000, and folded cohort Summary.
	t.Run("prepared_6000_200_concurrent_complete_single_scan", func(t *testing.T) {
		prepKey := integrations.ShapeScanKey{
			Kind:    models.HTTP,
			SubKind: 1,
			Shape:   "POST /orders prepared",
		}
		var streamCalls atomic.Int32
		var prepareCalls atomic.Int64
		loadsBefore := disk.DiskLoads()

		var wg sync.WaitGroup
		errs := make(chan error, callers)
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				round := mm.MarkCallRound()
				held, _ := mm.HoldToRound(round)
				res, _, runErr := integrations.RunSharedPreparedShapeScan(
					context.Background(),
					held,
					prepKey,
					integrations.ShapeScanLimits{}, // default 4 MiB cap governs compact T
					func(_ context.Context, visit func(string, func() (*models.Mock, error)) bool) error {
						streamCalls.Add(1)
						stoppedEarly := false
						whole, rErr := integrations.RangeAllRecordedSet(held, func(name string, load func() (*models.Mock, error)) bool {
							if !visit(name, load) {
								stoppedEarly = true
								return false
							}
							return true
						})
						if rErr != nil {
							return rErr
						}
						if !whole && !stoppedEarly {
							return errTestIncompleteRecordedSet
						}
						return nil
					},
					func(m *models.Mock) (testPreparedHTTPEntry, int64, bool) {
						prepareCalls.Add(1)
						if m == nil || m.Kind != models.HTTP {
							return testPreparedHTTPEntry{}, 0, false
						}
						return testPreparedHTTPEntry{
							name:    m.Name,
							reqTime: m.Spec.ReqTimestampMock,
						}, 128, true
					},
					func(sum *testPreparedHTTPSummary, item testPreparedHTTPEntry, _ int64) {
						sum.count++
						if item.echoValue != "" {
							sum.anyEchoed = true
						}
						if item.reqTime.After(sum.latestTime) {
							sum.latestTime = item.reqTime
						}
					},
				)
				if runErr != nil {
					errs <- runErr
					return
				}
				if !res.Complete || res.Truncated || len(res.Items) != nTotal || cap(res.Items) != nTotal || res.Summary.count != nTotal || res.Summary.anyEchoed {
					errs <- fmt.Errorf("got complete=%v truncated=%v len=%d cap=%d sum=%+v", res.Complete, res.Truncated, len(res.Items), cap(res.Items), res.Summary)
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		if got := streamCalls.Load(); got != 1 {
			t.Fatalf("200 concurrent callers ran %d streams, want 1", got)
		}
		if got := prepareCalls.Load(); got != nTotal {
			t.Fatalf("prepare called %d times, want %d (once per recording)", got, nTotal)
		}
		if got := disk.DiskLoads() - loadsBefore; got != nTotal {
			t.Fatalf("disk loads = %d, want %d (single pass)", got, nTotal)
		}
	})

	// 2. Explicit 512-item cap on raw *models.Mock: 200 concurrent callers
	//    trigger 1 disk scan stopping at 512, every caller observes
	//    Truncated=true, Complete=false (never proving "never recorded"),
	//    open-test isolates from pause buckets, and WhenRestaged clears cache.
	t.Run("raw_512_truncated_and_lifecycle_isolation", func(t *testing.T) {
		key := integrations.ShapeScanKey{
			Kind:    models.HTTP,
			SubKind: 2,
			Shape:   "POST /orders target= exact=true",
		}
		lim := integrations.ShapeScanLimits{
			MaxItems: 512,
			MaxBytes: 4 << 20,
		}
		var scanCount atomic.Int32
		var wg sync.WaitGroup
		errs := make(chan error, callers)
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				round := mm.MarkCallRound()
				held, _ := mm.HoldToRound(round)
				res, _, runErr := integrations.RunSharedShapeScan(
					context.Background(),
					held,
					key,
					lim,
					func(_ context.Context, emit func(*models.Mock, int64) bool) error {
						scanCount.Add(1)
						var loadErr error
						stoppedEarly := false
						whole, rErr := integrations.RangeAllRecordedSet(held, func(_ string, load func() (*models.Mock, error)) bool {
							mk, lErr := load()
							if lErr != nil {
								loadErr = lErr
								return false
							}
							if !emit(mk, integrations.ApproxMockBytes(mk)) {
								stoppedEarly = true
								return false
							}
							return true
						})
						if loadErr != nil {
							return loadErr
						}
						if rErr != nil {
							return rErr
						}
						if !whole && !stoppedEarly {
							return errTestIncompleteRecordedSet
						}
						return nil
					},
				)
				if runErr != nil {
					errs <- runErr
					return
				}
				if !res.Truncated || res.Complete || len(res.Items) != 512 || cap(res.Items) != 512 {
					errs <- fmt.Errorf("got truncated=%v complete=%v len=%d cap=%d", res.Truncated, res.Complete, len(res.Items), cap(res.Items))
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		if got := scanCount.Load(); got != 1 {
			t.Fatalf("200 concurrent callers ran %d disk scans, want 1", got)
		}

		// Open test-1 -> different snapshot (inOpenTest=true, openTest="test-1")
		// MUST NOT reuse the pause-0 bucket.
		mm.ServeExactTest("test-1", nil)
		resOpen, hitOpen, errOpen := integrations.RunSharedShapeScan(
			context.Background(),
			mm,
			key,
			lim,
			func(_ context.Context, emit func(*models.Mock, int64) bool) error {
				scanCount.Add(1)
				emit(&models.Mock{Name: "open-1", Kind: models.HTTP}, 512)
				return nil
			},
		)
		if errOpen != nil || hitOpen || !resOpen.Complete || len(resOpen.Items) != 1 || resOpen.Items[0].Name != "open-1" {
			t.Fatalf("open test-1 must not reuse pause bucket: res=%+v hit=%v err=%v", resOpen, hitOpen, errOpen)
		}

		// Release test-1 and restage -> WhenRestaged drops previous buckets cleanly.
		mm.ReleaseExactTest("test-1", time.Now())
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		resAfter, hitAfter, errAfter := integrations.RunSharedShapeScan(
			context.Background(),
			mm,
			key,
			lim,
			func(_ context.Context, emit func(*models.Mock, int64) bool) error {
				scanCount.Add(1)
				emit(&models.Mock{Name: "after-restage", Kind: models.HTTP}, 512)
				return nil
			},
		)
		if errAfter != nil || hitAfter || len(resAfter.Items) != 1 || resAfter.Items[0].Name != "after-restage" {
			t.Fatalf("post-restage call must rebuild: res=%+v hit=%v err=%v", resAfter, hitAfter, errAfter)
		}
	})

	// 3. 200 DIFFERENT shapes arriving concurrently on real MockManager:
	//    hard global byte cap across ALL keys together bounds cached memory
	//    (PeakTotalBytes <= 2 MiB across 200 distinct 64 KiB shapes = 12.8 MiB
	//    attempted) AND caps concurrent distinct-shape builds to <= 4.
	t.Run("200_different_shapes_hard_global_byte_limit", func(t *testing.T) {
		mm2 := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm2.Close)
		mm2.SetExactMatching(true)
		mm2.ResetForReplaySession()
		mm2.ArmSetFence()
		mm2.SetRecordedDiskStores([]*DiskMocks{disk})
		mm2.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
		mm2.ServeExactPool(models.PoolKeyNone, poolNames)

		const globalCap int64 = 2 << 20 // 2 MiB across all 200 distinct shapes together
		lim := integrations.ShapeScanLimits{
			MaxItems:      1024,
			MaxBytes:      256 << 10,
			MaxBuckets:    64,
			MaxTotalBytes: globalCap,
		}
		var wg sync.WaitGroup
		errs := make(chan error, callers)
		for i := 0; i < callers; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				round := mm2.MarkCallRound()
				held, _ := mm2.HoldToRound(round)
				shapeKey := integrations.ShapeScanKey{
					Kind:    models.HTTP,
					SubKind: 3,
					Shape:   fmt.Sprintf("POST /orders/unique-%03d", i),
				}
				res, _, runErr := integrations.RunSharedPreparedShapeScan(
					context.Background(),
					held,
					shapeKey,
					lim,
					func(_ context.Context, visit func(string, func() (*models.Mock, error)) bool) error {
						for j := 0; j < 512; j++ {
							idx := (i*7 + j) % nTotal
							name := poolNames[idx]
							if !visit(name, func() (*models.Mock, error) {
								return &models.Mock{Name: name, Kind: models.HTTP}, nil
							}) {
								return nil
							}
						}
						return nil
					},
					func(m *models.Mock) (testPreparedHTTPEntry, int64, bool) {
						return testPreparedHTTPEntry{name: m.Name}, 128, true
					},
					func(sum *testPreparedHTTPSummary, _ testPreparedHTTPEntry, _ int64) {
						sum.count++
					},
				)
				if runErr != nil {
					errs <- runErr
					return
				}
				if !res.Complete || res.Truncated || len(res.Items) != 512 || res.Summary.count != 512 {
					errs <- fmt.Errorf("shape %d: complete=%v truncated=%v len=%d sum=%+v", i, res.Complete, res.Truncated, len(res.Items), res.Summary)
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		stats := integrations.InspectShapeScanStoreStats(mm2)
		if stats.TotalBytes <= 0 || stats.TotalBytes > globalCap {
			t.Fatalf("real MockManager TotalBytes = %d, want in (0, %d]", stats.TotalBytes, globalCap)
		}
		if stats.PeakTotalBytes > globalCap {
			t.Fatalf("real MockManager PeakTotalBytes = %d, exceeded hard cap %d", stats.PeakTotalBytes, globalCap)
		}
		if stats.PeakActiveBuilds == 0 || stats.PeakActiveBuilds > integrations.DefaultShapeScanMaxConcurrentBuilds {
			t.Fatalf("real MockManager PeakActiveBuilds = %d, want in [1, %d]", stats.PeakActiveBuilds, integrations.DefaultShapeScanMaxConcurrentBuilds)
		}

		// Restaging drops all cached bytes back to 0.
		mm2.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
		if after := integrations.InspectShapeScanStoreStats(mm2); after.TotalBytes != 0 || after.Buckets != 0 {
			t.Fatalf("post-restage stats = %+v, want 0 bytes / 0 buckets", after)
		}
	})
}

var errTestIncompleteRecordedSet = errors.New("incomplete recorded set stream")

// TestRunSharedShapeScan_RealMockManager_HeldViewBoundaryAndWorkerViews
// reproduces and guards against cc2 strict/mem B1, F1, and F4 on a real
// MockManager + DiskMocks + HoldToRound + scopedMockDb worker views:
//  1. A late heldScope from before a test opens reports non-kept generations
//     (ElsewhereGeneration >= 2^62). It MUST bypass caching without wiping
//     warm buckets or forcing 200 normal callers onto uncached scans.
//  2. Distinct scopedMockDb worker views (live/parallel workers with 2^62+
//     revisions) MUST NOT wipe warm normal buckets and MUST stay bounded by
//     DefaultShapeScanMaxConcurrentBuilds.
//  3. 200 concurrent "nothing found" callers MUST stay bounded by
//     DefaultShapeScanMaxConcurrentBuilds.
//  4. Mid-scan snapshot mutation (!samePost) MUST report Complete=false.
func TestRunSharedShapeScan_RealMockManager_HeldViewBoundaryAndWorkerViews(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 4, 15, 0, 0, time.UTC)
	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetSortByReqTime()

	const nTotal = 600
	poolNames := make([]string, 0, nTotal)
	for i := 0; i < nTotal; i++ {
		ts := t0.Add(16*time.Second + time.Duration(i)*time.Microsecond)
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("bnd-%05d", i),
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type": "HTTP_CLIENT",
					"name": fmt.Sprintf("bnd-%05d", i),
				},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method("POST"),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://127.0.0.1:8097/orders",
					Header:     map[string]string{"Host": "127.0.0.1:8097"},
					Body:       fmt.Sprintf(`{"id":%d}`, i),
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Body:       fmt.Sprintf(`{"ok":%d}`, i),
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime: models.LifetimePerTest,
			},
		}
		poolNames = append(poolNames, m.Name)
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add %d: %v", i, err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	newMM := func(t *testing.T) *MockManager {
		t.Helper()
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetRecordedDiskStores([]*DiskMocks{disk})
		mm.SetRecordedAll(disk.RangeAll)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
			{TestCase: "test-2", Start: t0.Add(25 * time.Second), End: t0.Add(30 * time.Second)},
		})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		return mm
	}

	const callers = 200

	// B1(a): Warm cache inside open test-1, run late heldScope captured in
	// pause before test-1 opened (elsewhereGen >= 2^62), then verify 200
	// concurrent normal callers still hit the warm bucket (total 1 stream,
	// nTotal prepares, 0 extra disk loads for the 200 callers).
	t.Run("held_view_across_boundary_preserves_warm_cache_and_single_scan_for_200_callers", func(t *testing.T) {
		mm := newMM(t)

		// Capture late call in pause BEFORE test-1 opens.
		lateRound := mm.MarkCallRound()
		heldLate, _ := mm.HoldToRound(lateRound)

		// Open test-1: heldLate now sees ElsewhereGeneration (>= 2^62).
		mm.ServeExactTest("test-1", nil)
		if rev, ok := integrations.OutsidePoolRevision(heldLate, models.HTTP); !ok || integrations.KeptGeneration(rev) {
			t.Fatalf("expected non-kept OutsidePoolRevision on late heldScope after test open, got (%d, %v)", rev, ok)
		}

		keyWarm := integrations.ShapeScanKey{Kind: models.HTTP, SubKind: 10, Shape: "POST /orders warm-boundary"}
		var normalStreams atomic.Int32
		var normalPrepares atomic.Int64

		runOne := func(view integrations.MockMemDb, key integrations.ShapeScanKey, countNormal bool) (integrations.PreparedShapeScanResult[testPreparedHTTPEntry, testPreparedHTTPSummary], bool, error) {
			return integrations.RunSharedPreparedShapeScan(
				context.Background(),
				view,
				key,
				integrations.ShapeScanLimits{},
				func(_ context.Context, visit func(string, func() (*models.Mock, error)) bool) error {
					if countNormal {
						normalStreams.Add(1)
					}
					stoppedEarly := false
					whole, rErr := integrations.RangeAllRecordedSet(view, func(name string, load func() (*models.Mock, error)) bool {
						if !visit(name, load) {
							stoppedEarly = true
							return false
						}
						return true
					})
					if rErr != nil {
						return rErr
					}
					if !whole && !stoppedEarly {
						return errTestIncompleteRecordedSet
					}
					return nil
				},
				func(m *models.Mock) (testPreparedHTTPEntry, int64, bool) {
					if countNormal {
						normalPrepares.Add(1)
					}
					if m == nil || m.Kind != models.HTTP {
						return testPreparedHTTPEntry{}, 0, false
					}
					return testPreparedHTTPEntry{name: m.Name, reqTime: m.Spec.ReqTimestampMock}, 128, true
				},
				func(sum *testPreparedHTTPSummary, item testPreparedHTTPEntry, _ int64) {
					sum.count++
				},
			)
		}

		// Warm inside test-1 via real HoldToRound view.
		warmRound := mm.MarkCallRound()
		heldWarm, _ := mm.HoldToRound(warmRound)
		warmRes, warmHit, warmErr := runOne(heldWarm, keyWarm, true)
		if warmErr != nil || warmHit || !warmRes.Complete || len(warmRes.Items) != nTotal {
			t.Fatalf("warm scan failed: res=%+v hit=%v err=%v", warmRes, warmHit, warmErr)
		}

		// Run the late heldScope call from the previous pause.
		lateRes, lateHit, lateErr := runOne(heldLate, keyWarm, false)
		if lateErr != nil || lateHit || !lateRes.Complete || len(lateRes.Items) != nTotal {
			t.Fatalf("late heldScope scan failed: res=%+v hit=%v err=%v", lateRes, lateHit, lateErr)
		}

		// Now 200 concurrent normal callers inside test-1 via real HoldToRound:
		// warm bucket MUST still hit (0 extra reads, 0 extra prepares).
		loadsBefore := disk.DiskLoads()
		var wg sync.WaitGroup
		errs := make(chan error, callers)
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r := mm.MarkCallRound()
				hv, _ := mm.HoldToRound(r)
				res, hit, runErr := runOne(hv, keyWarm, true)
				if runErr != nil {
					errs <- runErr
					return
				}
				if !hit || !res.Complete || len(res.Items) != nTotal || res.Summary.count != nTotal {
					errs <- fmt.Errorf("normal caller after late heldScope: hit=%v complete=%v len=%d sum=%d", hit, res.Complete, len(res.Items), res.Summary.count)
				}
			}()
		}
		wg.Wait()
		close(errs)
		for e := range errs {
			t.Fatal(e)
		}
		if got := normalStreams.Load(); got != 1 {
			t.Fatalf("normal streams = %d, want 1 (late heldScope wiped warm cache)", got)
		}
		if got := normalPrepares.Load(); got != nTotal {
			t.Fatalf("normal prepares = %d, want %d (single prepare pass)", got, nTotal)
		}
		if got := disk.DiskLoads() - loadsBefore; got != 0 {
			t.Fatalf("disk loads across 200 warm callers = %d, want 0", got)
		}

		// Cold key AFTER late heldScope already ran: 200 concurrent normal
		// callers via real HoldToRound MUST coalesce into EXACTLY 1 reading
		// and 1 preparing (NOT 200 uncached scans).
		keyCold := integrations.ShapeScanKey{Kind: models.HTTP, SubKind: 11, Shape: "POST /orders cold-after-late"}
		normalStreams.Store(0)
		normalPrepares.Store(0)
		loadsBeforeCold := disk.DiskLoads()
		var wg2 sync.WaitGroup
		errs2 := make(chan error, callers)
		for i := 0; i < callers; i++ {
			wg2.Add(1)
			go func() {
				defer wg2.Done()
				r := mm.MarkCallRound()
				hv, _ := mm.HoldToRound(r)
				res, _, runErr := runOne(hv, keyCold, true)
				if runErr != nil {
					errs2 <- runErr
					return
				}
				if !res.Complete || len(res.Items) != nTotal || res.Summary.count != nTotal {
					errs2 <- fmt.Errorf("cold normal caller after late heldScope: complete=%v len=%d sum=%d", res.Complete, len(res.Items), res.Summary.count)
				}
			}()
		}
		wg2.Wait()
		close(errs2)
		for e := range errs2 {
			t.Fatal(e)
		}
		if got := normalStreams.Load(); got != 1 {
			t.Fatalf("200 concurrent normal callers after late heldScope ran %d streams, want 1", got)
		}
		if got := normalPrepares.Load(); got != nTotal {
			t.Fatalf("200 concurrent normal callers after late heldScope ran %d prepares, want %d", got, nTotal)
		}
		if got := disk.DiskLoads() - loadsBeforeCold; got != nTotal {
			t.Fatalf("200 concurrent normal callers disk loads = %d, want %d", got, nTotal)
		}
	})

	// B1(b): Two distinct scopedMockDb worker views in keploy mock replay mode
	// (no exact view -> ExactServing=false, live=true -> distinct 2^62+
	// revisions) MUST NOT wipe warm cache on mm and MUST respect
	// DefaultShapeScanMaxConcurrentBuilds when running uncached.
	t.Run("two_worker_views_do_not_wipe_and_respect_build_cap", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetRecordedDiskStores([]*DiskMocks{disk})
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
		key := integrations.ShapeScanKey{Kind: models.HTTP, SubKind: 12, Shape: "POST /orders worker-views"}
		var normalBuilds atomic.Int32
		warmRes, warmHit, warmErr := integrations.RunSharedShapeScan(
			context.Background(), mm, key, integrations.ShapeScanLimits{},
			func(_ context.Context, emit func(string, int64) bool) error {
				normalBuilds.Add(1)
				emit("normal-warm", 128)
				return nil
			},
		)
		if warmErr != nil || warmHit || len(warmRes.Items) != 1 {
			t.Fatalf("warm normal failed: res=%+v hit=%v err=%v", warmRes, warmHit, warmErr)
		}

		w1 := &scopedMockDb{MockMemDb: mm, live: true}
		w2 := &scopedMockDb{MockMemDb: mm, live: true}
		if r1, ok1 := integrations.OutsidePoolRevision(w1, models.HTTP); !ok1 || integrations.KeptGeneration(r1) {
			t.Fatalf("expected non-kept rev on w1, got (%d, %v)", r1, ok1)
		}
		if r2, ok2 := integrations.OutsidePoolRevision(w2, models.HTTP); !ok2 || integrations.KeptGeneration(r2) {
			t.Fatalf("expected non-kept rev on w2, got (%d, %v)", r2, ok2)
		}
		var activeWorker atomic.Int32
		var peakWorker atomic.Int32
		var wg sync.WaitGroup
		errs := make(chan error, 32)
		for i := 0; i < 32; i++ {
			view := w1
			if i%2 == 1 {
				view = w2
			}
			wg.Add(1)
			go func(v integrations.MockMemDb) {
				defer wg.Done()
				_, hit, runErr := integrations.RunSharedShapeScan(
					context.Background(), v, key, integrations.ShapeScanLimits{},
					func(_ context.Context, emit func(string, int64) bool) error {
						cur := activeWorker.Add(1)
						for {
							prev := peakWorker.Load()
							if cur <= prev || peakWorker.CompareAndSwap(prev, cur) {
								break
							}
						}
						time.Sleep(10 * time.Millisecond)
						activeWorker.Add(-1)
						emit("worker-item", 128)
						return nil
					},
				)
				if runErr != nil {
					errs <- runErr
					return
				}
				if hit {
					errs <- fmt.Errorf("worker view with non-kept rev unexpectedly hit shared cache")
				}
			}(view)
		}
		wg.Wait()
		close(errs)
		for e := range errs {
			t.Fatal(e)
		}
		if got := peakWorker.Load(); got > integrations.DefaultShapeScanMaxConcurrentBuilds {
			t.Fatalf("uncached worker view peak concurrent builds = %d, want <= %d", got, integrations.DefaultShapeScanMaxConcurrentBuilds)
		}
		// Warm cache on mm MUST still hit.
		afterRes, afterHit, afterErr := integrations.RunSharedShapeScan(
			context.Background(), mm, key, integrations.ShapeScanLimits{},
			func(_ context.Context, emit func(string, int64) bool) error {
				normalBuilds.Add(1)
				emit("should-not-rebuild", 128)
				return nil
			},
		)
		if afterErr != nil || !afterHit || len(afterRes.Items) != 1 || afterRes.Items[0] != "normal-warm" || normalBuilds.Load() != 1 {
			t.Fatalf("worker views wiped warm normal cache: res=%+v hit=%v err=%v builds=%d", afterRes, afterHit, afterErr, normalBuilds.Load())
		}
	})

	// F4: 200 concurrent callers of a "nothing found" shape MUST stay bounded
	// by DefaultShapeScanMaxConcurrentBuilds (never 199 parallel uncached scans).
	t.Run("nothing_found_waiters_bounded_by_leader_sem", func(t *testing.T) {
		mm := newMM(t)
		key := integrations.ShapeScanKey{Kind: models.HTTP, SubKind: 13, Shape: "POST /never-recorded"}
		var active atomic.Int32
		var peak atomic.Int32
		var wg sync.WaitGroup
		const n = 40
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _, _ = integrations.RunSharedShapeScan(
					context.Background(), mm, key, integrations.ShapeScanLimits{},
					func(_ context.Context, _ func(string, int64) bool) error {
						cur := active.Add(1)
						for {
							prev := peak.Load()
							if cur <= prev || peak.CompareAndSwap(prev, cur) {
								break
							}
						}
						time.Sleep(15 * time.Millisecond)
						active.Add(-1)
						return nil // emits 0 items -> nothingFound
					},
				)
			}()
		}
		wg.Wait()
		if got := peak.Load(); got > integrations.DefaultShapeScanMaxConcurrentBuilds {
			t.Fatalf("nothing-found peak concurrent scans = %d, want <= %d", got, integrations.DefaultShapeScanMaxConcurrentBuilds)
		}
	})

	// F1: Mid-scan snapshot mutation (!samePost) MUST report Complete=false.
	t.Run("mid_scan_mutation_reports_complete_false", func(t *testing.T) {
		mm := newMM(t)
		key := integrations.ShapeScanKey{Kind: models.HTTP, SubKind: 14, Shape: "POST /mid-scan-mutate"}
		res, hit, runErr := integrations.RunSharedShapeScan(
			context.Background(), mm, key, integrations.ShapeScanLimits{},
			func(_ context.Context, emit func(string, int64) bool) error {
				emit("partial", 128)
				mm.bumpOutsidePoolAdmitKind(models.HTTP)
				return nil
			},
		)
		if runErr != nil || hit {
			t.Fatalf("mid-scan mutate: hit=%v err=%v", hit, runErr)
		}
		if res.Complete {
			t.Fatalf("mid-scan mutation returned Complete=true, want false")
		}
	})

	// F2: UseStructuralOutsideRevision survives pure off-heap admits without
	// wiping or being wiped by full OutsidePoolRevision callers.
	t.Run("structural_outside_revision_survives_admit", func(t *testing.T) {
		mm := newMM(t)
		key := integrations.ShapeScanKey{Kind: models.HTTP, SubKind: 15, Shape: "POST /orders structural-rev"}
		limStruct := integrations.ShapeScanLimits{UseStructuralOutsideRevision: true}
		limFull := integrations.ShapeScanLimits{UseStructuralOutsideRevision: false}

		var structBuilds, fullBuilds atomic.Int32
		rS1, hS1, eS1 := integrations.RunSharedShapeScan(context.Background(), mm, key, limStruct, func(_ context.Context, emit func(string, int64) bool) error {
			structBuilds.Add(1)
			emit("struct-v1", 128)
			return nil
		})
		if eS1 != nil || hS1 || !rS1.Complete {
			t.Fatalf("struct warm failed: res=%+v hit=%v err=%v", rS1, hS1, eS1)
		}
		rF1, hF1, eF1 := integrations.RunSharedShapeScan(context.Background(), mm, key, limFull, func(_ context.Context, emit func(string, int64) bool) error {
			fullBuilds.Add(1)
			emit("full-v1", 128)
			return nil
		})
		if eF1 != nil || hF1 || !rF1.Complete {
			t.Fatalf("full warm failed: res=%+v hit=%v err=%v", rF1, hF1, eF1)
		}

		// Off-heap admit advances OutsidePoolRevision only, NOT OutsidePoolStructuralRevision.
		mm.bumpOutsidePoolAdmitKind(models.HTTP)

		rF2, hF2, eF2 := integrations.RunSharedShapeScan(context.Background(), mm, key, limFull, func(_ context.Context, emit func(string, int64) bool) error {
			fullBuilds.Add(1)
			emit("full-v2", 128)
			return nil
		})
		if eF2 != nil || hF2 || len(rF2.Items) != 1 || rF2.Items[0] != "full-v2" {
			t.Fatalf("full OutsidePoolRevision must invalidate on admit: res=%+v hit=%v err=%v", rF2, hF2, eF2)
		}
		rS2, hS2, eS2 := integrations.RunSharedShapeScan(context.Background(), mm, key, limStruct, func(_ context.Context, emit func(string, int64) bool) error {
			structBuilds.Add(1)
			emit("struct-v2-unexpected", 128)
			return nil
		})
		if eS2 != nil || !hS2 || len(rS2.Items) != 1 || rS2.Items[0] != "struct-v1" || structBuilds.Load() != 1 {
			t.Fatalf("UseStructuralOutsideRevision must survive admit and not be wiped by full rev: res=%+v hit=%v err=%v builds=%d", rS2, hS2, eS2, structBuilds.Load())
		}
	})
}

// TestAppStartHeldScopeStructuralShapeScanDoesNotRefreshStalePickSeq proves
// that running RunSharedShapeScan with UseStructuralOutsideRevision: true
// through a real heldScope at app start does NOT call noteStartRead() on the
// post-scan revision check: when worker B claims r1 while worker A is scanning,
// worker A's stale pick of r1 MUST still be refused so A re-reads and gets r2.
func TestAppStartHeldScopeStructuralShapeScanDoesNotRefreshStalePickSeq(t *testing.T) {
	r1 := startAgainMock("struct-r1", models.HTTP, 100*time.Millisecond, models.LifetimePerTest, nil)
	r1.Spec.HTTPReq = &models.HTTPReq{Method: "GET", URL: "http://svc/cfg"}
	r1.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: "v1"}
	r2 := startAgainMock("struct-r2", models.HTTP, 150*time.Millisecond, models.LifetimePerTest, nil)
	r2.Spec.HTTPReq = &models.HTTPReq{Method: "GET", URL: "http://svc/cfg"}
	r2.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: "v2"}

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(exactT0.Add(time.Second))
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
	})
	mm.SetMocksWithWindow([]*models.Mock{r1, r2}, nil, models.BaseTime, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, []string{r1.Name, r2.Name})

	callA, relA := mm.HoldToRound(mm.MarkCallRound())
	defer relA()
	callB, relB := mm.HoldToRound(mm.MarkCallRound())
	defer relB()

	// Both workers read the app-start pool before either claims (both see r1 first).
	poolA, _, okA := integrations.OutsideTestPool(callA, models.HTTP)
	poolB, _, okB := integrations.OutsideTestPool(callB, models.HTTP)
	if !okA || !okB || len(poolA) < 2 || len(poolB) < 2 {
		t.Fatalf("initial reads failed: okA=%v lenA=%d okB=%v lenB=%d", okA, len(poolA), okB, len(poolB))
	}

	// Worker A runs a structural-revision shared shape scan; while A is scanning,
	// worker B claims r1 (advancing startKeepSeq). A's post-scan revision check
	// calls heldScope.OutsidePoolStructuralRevision(models.HTTP).
	key := integrations.ShapeScanKey{Kind: models.HTTP, SubKind: 20, Shape: "GET /cfg"}
	res, hit, err := integrations.RunSharedShapeScan(
		context.Background(),
		callA,
		key,
		integrations.ShapeScanLimits{UseStructuralOutsideRevision: true},
		func(_ context.Context, emit func(string, int64) bool) error {
			emit(r1.Name, 128)
			if !callB.DeleteFilteredMock(*r1) {
				return fmt.Errorf("worker B claim of r1 refused")
			}
			return nil
		},
	)
	if err != nil || hit || len(res.Items) != 1 || res.Items[0] != r1.Name {
		t.Fatalf("worker A structural scan failed: res=%+v hit=%v err=%v", res, hit, err)
	}

	// Worker A's stale pick of r1 MUST be refused; otherwise both workers get r1.
	if callA.DeleteFilteredMock(*r1) {
		t.Fatalf("worker A stale pick of r1 succeeded after UseStructuralOutsideRevision scan; both workers got r1")
	}

	// Re-reading the pool refreshes A's startKeepSeq and shows r2 first.
	poolA2, _, _ := integrations.OutsideTestPool(callA, models.HTTP)
	if len(poolA2) == 0 || poolA2[0].Name != r2.Name {
		t.Fatalf("worker A re-read pool=%v, want r2 first", mockNamesOf(poolA2))
	}
	if !callA.DeleteFilteredMock(*r2) {
		t.Fatalf("worker A claim of r2 refused")
	}
}

// TestRunSharedShapeScan_DirectScanMidMoveReportsCompleteFalse verifies cc FA2:
// direct (uncached) scans on real MockManager / heldScope report Complete=false
// whenever the set or staging moves during the scan.
func TestRunSharedShapeScan_DirectScanMidMoveReportsCompleteFalse(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 4, 0, 0, 0, time.UTC)

	newMM := func(t *testing.T) *MockManager {
		t.Helper()
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, nil)
		return mm
	}

	t.Run("nothing_found_direct_waiter_restage_mid_scan", func(t *testing.T) {
		mm := newMM(t)
		key := integrations.ShapeScanKey{Kind: models.HTTP, SubKind: 21, Shape: "POST /direct-nothing-found"}

		leaderEntered := make(chan struct{})
		releaseLeader := make(chan struct{})
		var leaderDone sync.WaitGroup
		leaderDone.Add(1)
		go func() {
			defer leaderDone.Done()
			_, _, _ = integrations.RunSharedShapeScan(
				context.Background(),
				mm,
				key,
				integrations.ShapeScanLimits{},
				func(_ context.Context, _ func(string, int64) bool) error {
					close(leaderEntered)
					<-releaseLeader
					return nil // emits 0 items -> nothingFound
				},
			)
		}()
		<-leaderEntered

		// Start waiter that will block on inFlight.done, see nothingFound, and
		// enter runShapeScanDirectWithSlot.
		type waiterOut struct {
			res integrations.ShapeScanResult[string]
			hit bool
			err error
		}
		waiterCh := make(chan waiterOut, 1)
		go func() {
			res, hit, err := integrations.RunSharedShapeScan(
				context.Background(),
				mm,
				key,
				integrations.ShapeScanLimits{},
				func(_ context.Context, _ func(string, int64) bool) error {
					// Move staging mid-scan on the direct path.
					mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(2*time.Hour))
					return nil
				},
			)
			waiterCh <- waiterOut{res: res, hit: hit, err: err}
		}()

		// Give waiter time to attach to inFlight, then release leader.
		time.Sleep(25 * time.Millisecond)
		close(releaseLeader)
		leaderDone.Wait()

		out := <-waiterCh
		if out.err != nil || out.hit {
			t.Fatalf("direct waiter failed: hit=%v err=%v", out.hit, out.err)
		}
		if out.res.Complete {
			t.Fatalf("direct waiter saw staging move mid-scan and returned Complete=true, want false")
		}
	})

	t.Run("non_kept_held_view_direct_scan_restage_mid_scan", func(t *testing.T) {
		mm := newMM(t)
		lateRound := mm.MarkCallRound()
		heldLate, relLate := mm.HoldToRound(lateRound)
		defer relLate()

		// Open test-1 so heldLate sees ElsewhereGeneration (!okKey -> direct scan).
		mm.ServeExactTest("test-1", nil)
		key := integrations.ShapeScanKey{Kind: models.HTTP, SubKind: 22, Shape: "POST /direct-late-held"}
		res, hit, err := integrations.RunSharedShapeScan(
			context.Background(),
			heldLate,
			key,
			integrations.ShapeScanLimits{},
			func(_ context.Context, _ func(string, int64) bool) error {
				// Restage mid-scan so heldLate moves to RestagedGeneration.
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(2*time.Hour))
				return nil
			},
		)
		if err != nil || hit {
			t.Fatalf("late held direct scan failed: hit=%v err=%v", hit, err)
		}
		if res.Complete {
			t.Fatalf("late held direct scan saw restage mid-scan and returned Complete=true, want false")
		}
	})
}

// TestRunSharedShapeScan_StructuralKeySurvivesSequentialServedMarksAndAdmit
// verifies that with UseStructuralOutsideRevision: true, 20 sequential served
// calls (each triggering AdmitServedMock's bumpRevisionKind +
// bumpOutsidePoolAdmitKind and real held.DeleteFilteredMock's bumpWindowOrder)
// through real MockManager + HoldToRound reuse ONE shared scan (scans == 1),
// while a non-structural caller still invalidates, a real restage invalidates
// the structural bucket, and late/restaged held views still bypass / report
// Complete=false on mid-scan restage.
func TestRunSharedShapeScan_StructuralKeySurvivesSequentialServedMarksAndAdmit(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 5, 0, 0, 0, time.UTC)

	const nServed = 20
	mocks := make([]*models.Mock, 0, nServed)
	names := make([]string, 0, nServed)
	for i := 0; i < nServed; i++ {
		ts := t0.Add(20*time.Second + time.Duration(i)*time.Millisecond)
		m := &models.Mock{
			Name: fmt.Sprintf("h2-seq-%02d", i),
			Kind: models.HTTP2,
			Spec: models.MockSpec{
				HTTP2Req:         &models.HTTP2Req{Method: "POST", URL: "/orders", Body: fmt.Sprintf(`{"n":%d}`, i)},
				HTTP2Resp:        &models.HTTP2Resp{StatusCode: 200, Body: fmt.Sprintf(`{"ok":%d}`, i)},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
		mocks = append(mocks, m)
		names = append(names, m.Name)
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: t0.Add(5 * time.Second), End: t0.Add(10 * time.Second)},
		{TestCase: "test-2", Start: t0.Add(30 * time.Second), End: t0.Add(35 * time.Second)},
	})
	mm.SetMocksWithWindow(mocks, nil, models.BaseTime, t0.Add(time.Hour))
	// Enter Pause 1 (after test-1) so served marks exercise real outside-test
	// windowUsed + AdmitServedMock bumps without app-start keep reordering.
	mm.ServeExactTest("test-1", nil)
	mm.ReleaseExactTest("test-1", t0.Add(11*time.Second))
	mm.ServeExactPool(models.PoolKeyNone, names)

	key := integrations.ShapeScanKey{Kind: models.HTTP2, SubKind: 30, Shape: "POST /orders"}
	limStruct := integrations.ShapeScanLimits{UseStructuralOutsideRevision: true}
	limFull := integrations.ShapeScanLimits{UseStructuralOutsideRevision: false}

	var structScans atomic.Int32
	var fullScans atomic.Int32

	// Warm a non-structural caller first to verify it STILL invalidates.
	rF1, hF1, eF1 := integrations.RunSharedShapeScan(context.Background(), mm, key, limFull, func(_ context.Context, emit func(string, int64) bool) error {
		fullScans.Add(1)
		emit("full-v1", 128)
		return nil
	})
	if eF1 != nil || hF1 || !rF1.Complete {
		t.Fatalf("full warm failed: res=%+v hit=%v err=%v", rF1, hF1, eF1)
	}

	// 20 sequential served calls through real HoldToRound views:
	// each call runs RunSharedShapeScan(UseStructuralOutsideRevision: true),
	// then triggers AdmitServedMock's bumps + real held.DeleteFilteredMock.
	for i := 0; i < nServed; i++ {
		held, rel := mm.HoldToRound(mm.MarkCallRound())
		res, hit, err := integrations.RunSharedShapeScan(
			context.Background(),
			held,
			key,
			limStruct,
			func(_ context.Context, emit func(string, int64) bool) error {
				structScans.Add(1)
				emit("struct-v1", 128)
				return nil
			},
		)
		if err != nil || !res.Complete || len(res.Items) != 1 || res.Items[0] != "struct-v1" {
			rel()
			t.Fatalf("seq call %d scan failed: res=%+v hit=%v err=%v", i, res, hit, err)
		}
		if i > 0 && !hit {
			rel()
			t.Fatalf("seq call %d missed structural shared scan after prior served mark (scans=%d, want 1)", i, structScans.Load())
		}
		// Simulate AdmitServedMock (bumpRevisionKind + bumpOutsidePoolAdmitKind)
		// plus real served mark (DeleteFilteredMock -> bumpWindowOrder).
		mm.bumpRevisionKind(models.HTTP2)
		mm.bumpOutsidePoolAdmitKind(models.HTTP2)
		_ = held.DeleteFilteredMock(*mocks[i])
		rel()
	}
	if got := structScans.Load(); got != 1 {
		t.Fatalf("20 sequential served calls ran %d structural scans, want 1", got)
	}

	// Non-structural caller MUST still invalidate after the served/admit bumps.
	rF2, hF2, eF2 := integrations.RunSharedShapeScan(context.Background(), mm, key, limFull, func(_ context.Context, emit func(string, int64) bool) error {
		fullScans.Add(1)
		emit("full-v2", 128)
		return nil
	})
	if eF2 != nil || hF2 || len(rF2.Items) != 1 || rF2.Items[0] != "full-v2" || fullScans.Load() != 2 {
		t.Fatalf("non-structural caller must invalidate on served/admit: res=%+v hit=%v err=%v scans=%d", rF2, hF2, eF2, fullScans.Load())
	}

	// Real restage MUST invalidate the structural bucket.
	mm.SetMocksWithWindow(mocks, nil, models.BaseTime, t0.Add(2*time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, names)
	heldPost, relPost := mm.HoldToRound(mm.MarkCallRound())
	defer relPost()
	rS2, hS2, eS2 := integrations.RunSharedShapeScan(context.Background(), heldPost, key, limStruct, func(_ context.Context, emit func(string, int64) bool) error {
		structScans.Add(1)
		emit("struct-after-restage", 128)
		return nil
	})
	if eS2 != nil || hS2 || !rS2.Complete || len(rS2.Items) != 1 || rS2.Items[0] != "struct-after-restage" || structScans.Load() != 2 {
		t.Fatalf("real restage must invalidate structural bucket: res=%+v hit=%v err=%v scans=%d", rS2, hS2, eS2, structScans.Load())
	}

	// Late heldScope from before test-2 opens MUST bypass without wiping warm
	// cache, and if restaged mid-scan MUST report Complete=false.
	lateHeld, relLate := mm.HoldToRound(mm.MarkCallRound())
	defer relLate()
	mm.ServeExactTest("test-2", nil)
	rLate, hLate, eLate := integrations.RunSharedShapeScan(context.Background(), lateHeld, key, limStruct, func(_ context.Context, _ func(string, int64) bool) error {
		mm.SetMocksWithWindow(mocks, nil, models.BaseTime, t0.Add(3*time.Hour))
		return nil
	})
	if eLate != nil || hLate || rLate.Complete {
		t.Fatalf("late structural direct scan restaged mid-scan: res=%+v hit=%v err=%v (want hit=false Complete=false)", rLate, hLate, eLate)
	}
}
