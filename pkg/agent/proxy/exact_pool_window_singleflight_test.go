package proxy

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeStoreSingleflightHTTPMock(name, path string, ts time.Time) *models.Mock {
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     "Http",
				"lifetime": "session",
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://svc.internal" + path,
				Header: map[string]string{"Host": "svc.internal"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       `{"ok":true}`,
			},
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimeSession,
			LifetimeDerived: true,
			Consume:         models.ConsumeCursorSaturate,
		},
	}
	return m
}

func TestExactPoolWindow_EnsureCohortIn_Singleflight200Callers(t *testing.T) {
	unreg := integrations.RegisterWindowKeyExtractor(models.HTTP, func(m *models.Mock) ([]string, bool, uint8) {
		if m == nil || m.Spec.HTTPReq == nil {
			return nil, true, 0
		}
		return []string{"P\x00GET " + m.Spec.HTTPReq.URL}, false, 0
	})
	t.Cleanup(unreg)

	for _, tc := range []struct {
		name      string
		count     int
		wantGiant bool
		maxLoads  int64
	}{
		{name: "normal_cohort_64_single_reader", count: 64, wantGiant: false, maxLoads: 64},
		{name: "giant_cohort_4200_single_scan", count: 4200, wantGiant: true, maxLoads: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(16 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
			testStart := base.Add(1 * time.Minute)
			testEnd := base.Add(2 * time.Minute)
			pauseStart := base.Add(3 * time.Minute)

			const path = "/v1/shared"
			poolNames := make([]string, 0, tc.count)
			for i := 0; i < tc.count; i++ {
				nm := fmt.Sprintf("epw-sf-%d-%05d", tc.count, i)
				m := makeStoreSingleflightHTTPMock(nm, path, pauseStart.Add(time.Duration(i+1)*time.Millisecond))
				poolNames = append(poolNames, nm)
				if err := disk.Add(m); err != nil {
					t.Fatal(err)
				}
			}
			if err := disk.Flush(); err != nil {
				t.Fatal(err)
			}
			disk.Finalize()

			pw, err := NewExactPoolWindow(disk, 1<<20, poolNames, false, testStart, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactPoolWindow(pw)
			mm.SetRecordedDiskStores([]*DiskMocks{disk}, nil)
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.SetRecordingSource(disk.RangeKeys)
			mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, pauseStart.Add(time.Hour))
			mm.ServeExactPool("gap-0", poolNames)

			const callers = 200
			key := "P\x00GET http://svc.internal" + path
			l0 := disk.DiskLoads()
			k0 := pw.keyLookupCount.Load()

			start := make(chan struct{})
			var (
				wg   sync.WaitGroup
				errs atomic.Int64
			)
			for g := 0; g < callers; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					if err := pw.EnsureCohortIn(mm, mm.activeReadView(), models.HTTP, key); err != nil {
						errs.Add(1)
					}
				}()
			}
			close(start)
			wg.Wait()

			if errs.Load() != 0 {
				t.Fatalf("EnsureCohortIn had %d errors", errs.Load())
			}
			loads := disk.DiskLoads() - l0
			lookups := pw.keyLookupCount.Load() - k0
			if lookups != 1 {
				t.Fatalf("keyLookupCount=%d across %d concurrent callers, want 1 (singleflight)", lookups, callers)
			}
			if loads > tc.maxLoads {
				t.Fatalf("disk loads=%d across %d concurrent callers, want <= %d", loads, callers, tc.maxLoads)
			}
			if gotGiant := pw.HasDeferredGiantCohort(models.HTTP, key); gotGiant != tc.wantGiant {
				t.Fatalf("HasDeferredGiantCohort=%v, want %v", gotGiant, tc.wantGiant)
			}
			if !tc.wantGiant {
				if res := len(pw.resident); res != tc.count {
					t.Fatalf("resident=%d, want %d (chunk stays resident for waiting callers)", res, tc.count)
				}
			}
		})
	}
}

func TestUnfilteredWindow_EnsureCohort_Singleflight200Callers(t *testing.T) {
	unreg := integrations.RegisterWindowKeyExtractor(models.HTTP, func(m *models.Mock) ([]string, bool, uint8) {
		if m == nil || m.Spec.HTTPReq == nil {
			return nil, true, 0
		}
		return []string{"P\x00GET " + m.Spec.HTTPReq.URL}, false, 0
	})
	t.Cleanup(unreg)

	for _, tc := range []struct {
		name      string
		count     int
		wantGiant bool
		maxLoads  int64
	}{
		{name: "normal_cohort_64_single_reader", count: 64, wantGiant: false, maxLoads: 64},
		{name: "giant_cohort_4200_single_scan", count: 4200, wantGiant: true, maxLoads: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(16 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
			const path = "/v1/unf-shared"
			for i := 0; i < tc.count; i++ {
				nm := fmt.Sprintf("unf-sf-%d-%05d", tc.count, i)
				m := makeStoreSingleflightHTTPMock(nm, path, base.Add(time.Duration(i+1)*time.Millisecond))
				if err := disk.Add(m); err != nil {
					t.Fatal(err)
				}
			}
			if err := disk.Flush(); err != nil {
				t.Fatal(err)
			}
			disk.Finalize()

			uw, err := NewUnfilteredWindow(disk, 1<<20, nil, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetUnfilteredWindow(uw)
			mm.SetRecordedDiskStores([]*DiskMocks{disk}, nil)
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.SetRecordingSource(disk.RangeKeys)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))

			const callers = 200
			key := "P\x00GET http://svc.internal" + path
			l0 := disk.DiskLoads()
			k0 := uw.keyLookupCount.Load()

			start := make(chan struct{})
			var (
				wg   sync.WaitGroup
				errs atomic.Int64
			)
			for g := 0; g < callers; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					if err := uw.EnsureCohort(mm, models.HTTP, key); err != nil {
						errs.Add(1)
					}
				}()
			}
			close(start)
			wg.Wait()

			if errs.Load() != 0 {
				t.Fatalf("UnfilteredWindow.EnsureCohort had %d errors", errs.Load())
			}
			loads := disk.DiskLoads() - l0
			lookups := uw.keyLookupCount.Load() - k0
			if lookups != 1 {
				t.Fatalf("keyLookupCount=%d across %d concurrent callers, want 1 (singleflight)", lookups, callers)
			}
			if loads > tc.maxLoads {
				t.Fatalf("disk loads=%d across %d concurrent callers, want <= %d", loads, callers, tc.maxLoads)
			}
			if gotGiant := uw.HasDeferredGiantCohort(models.HTTP, key); gotGiant != tc.wantGiant {
				t.Fatalf("HasDeferredGiantCohort=%v, want %v", gotGiant, tc.wantGiant)
			}
		})
	}
}

func TestStructuralRevisions_InvariantAcrossAdmitAndCleanUpdate(t *testing.T) {
	base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
	m0 := makeStoreSingleflightHTTPMock("rev-0", "/v1/rev", base.Add(time.Second))
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(nil, []*models.Mock{m0}, models.BaseTime, base.Add(time.Hour))

	outStruct0, ok := integrations.OutsidePoolStructuralRevision(mm, models.HTTP)
	if !ok || outStruct0 == 0 {
		t.Fatalf("initial OutsidePoolStructuralRevision=(%d,%v), want non-zero", outStruct0, ok)
	}
	sessStruct0 := mm.SessionStructuralRevisionByKind(models.HTTP)
	if sessStruct0 == 0 {
		t.Fatalf("initial SessionStructuralRevisionByKind=0, want non-zero")
	}

	// Admit bump advances OutsidePoolRevision but keeps OutsidePoolStructuralRevision invariant.
	outRevBefore := mm.OutsidePoolRevision(models.HTTP)
	mm.bumpOutsidePoolAdmitKind(models.HTTP)
	if mm.OutsidePoolRevision(models.HTTP) <= outRevBefore {
		t.Fatalf("bumpOutsidePoolAdmitKind did not advance OutsidePoolRevision")
	}
	if got, _ := integrations.OutsidePoolStructuralRevision(mm, models.HTTP); got != outStruct0 {
		t.Fatalf("OutsidePoolStructuralRevision moved on admit: got %d want %d", got, outStruct0)
	}

	// Clean in-place keeping-door update (shallow copy changing only SortOrder)
	// advances SessionRevisionByKind but keeps SessionStructuralRevisionByKind invariant.
	sessRevBefore := mm.SessionRevisionByKind(models.HTTP)
	cpVal := *m0
	cp := &cpVal
	cp.TestModeInfo.SortOrder++
	if !mm.UpdateUnFilteredMock(m0, cp) {
		t.Fatalf("UpdateUnFilteredMock returned false")
	}
	if mm.SessionRevisionByKind(models.HTTP) <= sessRevBefore {
		t.Fatalf("clean UpdateUnFilteredMock did not advance SessionRevisionByKind")
	}
	if got := mm.SessionStructuralRevisionByKind(models.HTTP); got != sessStruct0 {
		t.Fatalf("SessionStructuralRevisionByKind moved on clean update: got %d want %d", got, sessStruct0)
	}

	// Content change (body modified on same kind/name) must advance BOTH
	// structural revisions (L1: never hidden as a clean SortOrder-only update).
	outStructBeforeBody, _ := integrations.OutsidePoolStructuralRevision(mm, models.HTTP)
	sessStructBeforeBody := mm.SessionStructuralRevisionByKind(models.HTTP)
	bodyChanged := cp.DeepCopy()
	bodyChanged.Spec.HTTPResp.Body = `{"ok":false,"updated":true}`
	bodyChanged.TestModeInfo.SortOrder++
	if !mm.UpdateUnFilteredMock(cp, bodyChanged) {
		t.Fatalf("UpdateUnFilteredMock (body changed) returned false")
	}
	if got := mm.SessionStructuralRevisionByKind(models.HTTP); got <= sessStructBeforeBody {
		t.Fatalf("SessionStructuralRevisionByKind did not advance on body change: got %d want > %d", got, sessStructBeforeBody)
	}
	if got, _ := integrations.OutsidePoolStructuralRevision(mm, models.HTTP); got <= outStructBeforeBody {
		t.Fatalf("OutsidePoolStructuralRevision did not advance on body change: got %d want > %d", got, outStructBeforeBody)
	}

	// Restage must advance BOTH structural revisions.
	mm.SetMocksWithWindow(nil, []*models.Mock{bodyChanged}, models.BaseTime, base.Add(2*time.Hour))
	if got, _ := integrations.OutsidePoolStructuralRevision(mm, models.HTTP); got == outStruct0 {
		t.Fatalf("OutsidePoolStructuralRevision did not advance on restage")
	}
	if got := mm.SessionStructuralRevisionByKind(models.HTTP); got == sessStruct0 {
		t.Fatalf("SessionStructuralRevisionByKind did not advance on restage")
	}
}

// TestExactPoolWindow_OpenTest_200Callers_NeverRecordedAndPartlyVisible proves
// INBOX 02:30 #1: 200 concurrent callers inside an open test on the same key
// with (a) never-recorded key and (b) key recorded partly in another test,
// across both 6,003 and 30,000 recordings on disk. Waiters wait at most once
// so partly visible keys never serialize 200 sequential scans.
func TestExactPoolWindow_OpenTest_200Callers_NeverRecordedAndPartlyVisible(t *testing.T) {
	unreg := integrations.RegisterWindowKeyExtractor(models.HTTP, func(m *models.Mock) ([]string, bool, uint8) {
		if m == nil || m.Spec.HTTPReq == nil {
			return nil, true, 0
		}
		return []string{"P\x00GET " + m.Spec.HTTPReq.URL}, false, 0
	})
	t.Cleanup(unreg)

	for _, totalRecs := range []int{3000, 6003, 30000} {
		t.Run(fmt.Sprintf("total=%d", totalRecs), func(t *testing.T) {
			disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(16 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
			test1Start := base.Add(1 * time.Minute)
			test1End := base.Add(2 * time.Minute)
			test2Start := base.Add(3 * time.Minute)
			test2End := base.Add(4 * time.Minute)

			// Put ALL totalRecs recordings under ONE partly visible key:
			// half visible in test-1 (v.pool), half belonging to test-2
			// (invisible in test-1). At 3,000 (<= 4,096) the key is non-giant
			// and cannot be marked complete in open test-1; at 6,003 and 30,000
			// (> 4,096) it exercises the giant partly-visible key path.
			const partialPath = "/v1/partial-shared"
			visibleCount := totalRecs / 2
			poolNames := make([]string, 0, totalRecs)
			for i := 0; i < totalRecs; i++ {
				nm := fmt.Sprintf("part-%d-%05d", totalRecs, i)
				ts := test1Start.Add(time.Duration(i+1) * time.Microsecond)
				if i >= visibleCount {
					ts = test2Start.Add(time.Duration(i+1) * time.Microsecond)
				}
				m := makeStoreSingleflightHTTPMock(nm, partialPath, ts)
				poolNames = append(poolNames, nm)
				if err := disk.Add(m); err != nil {
					t.Fatal(err)
				}
			}
			if err := disk.Flush(); err != nil {
				t.Fatal(err)
			}
			disk.Finalize()

			pw, err := NewExactPoolWindow(disk, 4<<20, poolNames, false, test1Start, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactPoolWindow(pw)
			mm.SetRecordedDiskStores([]*DiskMocks{disk}, nil)
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.SetRecordingSource(disk.RangeKeys)
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "test-1", Start: test1Start, End: test1End},
				{TestCase: "test-2", Start: test2Start, End: test2End},
			})
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, test2End.Add(time.Hour))
			mm.ServeExactPool("gap-0", poolNames)

			// Open test-1 view where only the first half of partialPath are in v.pool
			// (the second half belong to test-2 -> partly visible in open test-1).
			visibleInTest1 := make(map[string]struct{}, visibleCount)
			for i := 0; i < visibleCount; i++ {
				visibleInTest1[poolNames[i]] = struct{}{}
			}
			openView := &exactView{
				test: "test-1",
				pool: visibleInTest1,
			}

			const callers = 200
			runBurst := func(label, key string) (int64, time.Duration) {
				k0 := pw.keyLookupCount.Load()
				start := make(chan struct{})
				var (
					wg   sync.WaitGroup
					errs atomic.Int64
				)
				t0 := time.Now()
				for g := 0; g < callers; g++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						if err := pw.EnsureCohortIn(mm, openView, models.HTTP, key); err != nil {
							errs.Add(1)
						}
					}()
				}
				close(start)
				wg.Wait()
				wall := time.Since(t0)
				if errs.Load() != 0 {
					t.Fatalf("%s had %d errors", label, errs.Load())
				}
				scans := pw.keyLookupCount.Load() - k0
				t.Logf("OPEN_TEST_200C total=%d case=%s scans=%d wall=%v", totalRecs, label, scans, wall)
				return scans, wall
			}

			neverScans, _ := runBurst("never_recorded", "P\x00GET http://svc.internal/v1/never-recorded")
			if neverScans != 1 {
				t.Fatalf("total=%d never_recorded scans=%d, want 1", totalRecs, neverScans)
			}
			partScans, partWall := runBurst("partly_visible_other_test", "P\x00GET http://svc.internal"+partialPath)
			if totalRecs > giantCohortThreshold {
				if partScans != 1 {
					t.Fatalf("total=%d partly_visible_other_test scans=%d, want 1 (giant key marked once)", totalRecs, partScans)
				}
			} else if partScans == 0 {
				t.Fatalf("total=%d partly_visible_other_test scans=0", totalRecs)
			}
			if partWall > 5*time.Second {
				t.Fatalf("total=%d partly_visible_other_test took %v (want < 5s)", totalRecs, partWall)
			}
		})
	}
}

// TestExactPoolWindow_EnsureCohortIn_6003And20x5000_OneScanBoundedMem proves
// the two INBOX 00:55 #3 invariants on the shared store commit:
//  1. 200 concurrent readers of ONE group of 6,003 equal recordings on disk
//     perform exactly 1 disk scan and keep heap strictly <= 1.10x of the
//     equivalent in-memory store (zero bulk-resident decode of all 6,003).
//  2. 200 concurrent readers across 20 groups of 5,000 recordings on disk
//     (100,000 total) perform exactly 1 scan per group (20 total) and retain
//     zero giant cohorts resident in memory at once.
func TestExactPoolWindow_EnsureCohortIn_6003And20x5000_OneScanBoundedMem(t *testing.T) {
	unreg := integrations.RegisterWindowKeyExtractor(models.HTTP, func(m *models.Mock) ([]string, bool, uint8) {
		if m == nil || m.Spec.HTTPReq == nil {
			return nil, true, 0
		}
		return []string{"P\x00GET " + m.Spec.HTTPReq.URL}, false, 0
	})
	t.Cleanup(unreg)

	measureLiveHeap := func() uint64 {
		runtime.GC()
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return ms.HeapAlloc
	}

	t.Run("one_group_6003_200_readers_one_scan_and_mem_cap", func(t *testing.T) {
		const nRecs = 6003
		const callers = 200
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		testStart := base.Add(1 * time.Minute)
		testEnd := base.Add(2 * time.Minute)
		pauseStart := base.Add(3 * time.Minute)
		const path = "/v1/giant6003"

		// Measure equivalent in-memory resident MockManager baseline in an inner
		// scope so its mocks are GC-eligible before measuring the disk store.
		poolNames := make([]string, 0, nRecs)
		for i := 0; i < nRecs; i++ {
			poolNames = append(poolNames, fmt.Sprintf("g6003-%05d", i))
		}
		inMemHeap := func() uint64 {
			inMemMocks := make([]*models.Mock, 0, nRecs)
			for i := 0; i < nRecs; i++ {
				inMemMocks = append(inMemMocks, makeStoreSingleflightHTTPMock(poolNames[i], path, pauseStart.Add(time.Duration(i+1)*time.Millisecond)))
			}
			mmInMem := NewMockManager(nil, nil, zap.NewNop())
			defer mmInMem.Close()
			mmInMem.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
			mmInMem.SetMocksWithWindow(nil, inMemMocks, models.BaseTime, pauseStart.Add(time.Hour))
			mmInMem.ServeExactPool("gap-0", poolNames)
			h := measureLiveHeap()
			runtime.KeepAlive(mmInMem)
			runtime.KeepAlive(inMemMocks)
			return h
		}()

		// Build the identical 6,003-mock group on disk.
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		for i := 0; i < nRecs; i++ {
			m := makeStoreSingleflightHTTPMock(poolNames[i], path, pauseStart.Add(time.Duration(i+1)*time.Millisecond))
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		pw, err := NewExactPoolWindow(disk, 1<<20, poolNames, false, testStart, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedDiskStores([]*DiskMocks{disk}, nil)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, pauseStart.Add(time.Hour))
		mm.ServeExactPool("gap-0", poolNames)

		key := "P\x00GET http://svc.internal" + path
		l0 := disk.DiskLoads()
		k0 := pw.keyLookupCount.Load()

		start := make(chan struct{})
		var (
			wg   sync.WaitGroup
			errs atomic.Int64
		)
		for g := 0; g < callers; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := pw.EnsureCohortIn(mm, mm.activeReadView(), models.HTTP, key); err != nil {
					errs.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		diskHeap := measureLiveHeap()
		runtime.KeepAlive(mm)
		runtime.KeepAlive(pw)

		if errs.Load() != 0 {
			t.Fatalf("EnsureCohortIn 6003 had %d errors", errs.Load())
		}
		lookups := pw.keyLookupCount.Load() - k0
		loads := disk.DiskLoads() - l0
		ratio := float64(diskHeap) / float64(inMemHeap)
		t.Logf("STORE_SINGLEFLIGHT_6003 callers=%d lookups=%d loads=%d resident=%d diskHeap=%d inMemHeap=%d ratio=%.2fx",
			callers, lookups, loads, len(pw.resident), diskHeap, inMemHeap, ratio)
		if lookups != 1 {
			t.Fatalf("6003 group keyLookupCount=%d across %d callers, want 1", lookups, callers)
		}
		if loads != 0 {
			t.Fatalf("6003 giant group decoded %d mocks in EnsureCohortIn, want 0", loads)
		}
		if len(pw.resident) != 0 {
			t.Fatalf("6003 giant group retained %d resident mocks, want 0", len(pw.resident))
		}
		if ratio > 1.10 {
			t.Fatalf("6003 disk HeapAlloc %.2fx exceeded 1.10x of in-memory (disk=%d inMem=%d)", ratio, diskHeap, inMemHeap)
		}
	})

	t.Run("twenty_groups_5000_200_readers_never_all_resident", func(t *testing.T) {
		const (
			groups          = 20
			perGroup        = 5000
			readersPerGroup = 10 // 20 * 10 = 200 concurrent readers
		)
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		testStart := base.Add(1 * time.Minute)
		testEnd := base.Add(2 * time.Minute)
		pauseStart := base.Add(3 * time.Minute)

		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		poolNames := make([]string, 0, groups*perGroup)
		keys := make([]string, groups)
		for g := 0; g < groups; g++ {
			path := fmt.Sprintf("/v1/group-%02d", g)
			keys[g] = "P\x00GET http://svc.internal" + path
			for i := 0; i < perGroup; i++ {
				nm := fmt.Sprintf("g20-%02d-%05d", g, i)
				m := makeStoreSingleflightHTTPMock(nm, path, pauseStart.Add(time.Duration(g*perGroup+i+1)*time.Microsecond))
				poolNames = append(poolNames, nm)
				if err := disk.Add(m); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		pw, err := NewExactPoolWindow(disk, 1<<20, poolNames, false, testStart, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedDiskStores([]*DiskMocks{disk}, nil)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, pauseStart.Add(time.Hour))
		mm.ServeExactPool("gap-0", poolNames)

		l0 := disk.DiskLoads()
		k0 := pw.keyLookupCount.Load()

		start := make(chan struct{})
		var (
			wg   sync.WaitGroup
			errs atomic.Int64
		)
		for g := 0; g < groups; g++ {
			key := keys[g]
			for r := 0; r < readersPerGroup; r++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					if err := pw.EnsureCohortIn(mm, mm.activeReadView(), models.HTTP, key); err != nil {
						errs.Add(1)
					}
				}()
			}
		}
		close(start)
		wg.Wait()

		if errs.Load() != 0 {
			t.Fatalf("20x5000 EnsureCohortIn had %d errors", errs.Load())
		}
		lookups := pw.keyLookupCount.Load() - k0
		loads := disk.DiskLoads() - l0
		resBytes := pw.residentBytesAtom.Load()
		t.Logf("STORE_SINGLEFLIGHT_20X5000 groups=%d readers=%d lookups=%d loads=%d resident=%d residentBytes=%d",
			groups, groups*readersPerGroup, lookups, loads, len(pw.resident), resBytes)
		if lookups != groups {
			t.Fatalf("20x5000 keyLookupCount=%d across %d concurrent readers, want %d (1 scan per group)", lookups, groups*readersPerGroup, groups)
		}
		if loads != 0 {
			t.Fatalf("20x5000 giant groups decoded %d mocks into memory, want 0", loads)
		}
		if len(pw.resident) != 0 || resBytes != 0 {
			t.Fatalf("20x5000 giant groups retained resident=%d bytes=%d, want 0", len(pw.resident), resBytes)
		}
		for g, key := range keys {
			if !pw.HasDeferredGiantCohort(models.HTTP, key) {
				t.Fatalf("group %d (%s) not marked deferred giant", g, key)
			}
		}
	})
}
