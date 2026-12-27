package proxy

import (
	"context"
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
						_, rErr := integrations.RangeAllRecordedSet(held, visit)
						return rErr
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
						_, rErr := integrations.RangeAllRecordedSet(held, func(_ string, load func() (*models.Mock, error)) bool {
							mk, lErr := load()
							if lErr != nil {
								return true
							}
							return emit(mk, integrations.ApproxMockBytes(mk))
						})
						return rErr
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
