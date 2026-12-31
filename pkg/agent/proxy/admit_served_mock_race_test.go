package proxy

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeSharedAdmitTestMock(kind models.Kind, name string, ts time.Time, rawID int) *models.Mock {
	mk := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    kind,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": string(kind)},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			ID:              rawID,
			SortOrder:       int64(rawID + 1),
			Lifetime:        models.LifetimePerTest,
			LifetimeDerived: true,
		},
	}
	switch kind {
	case models.HTTP:
		mk.Spec.HTTPReq = &models.HTTPReq{Method: models.Method("POST"), URL: "/v1/items"}
		mk.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`}
	case models.HTTP2:
		mk.Spec.HTTP2Req = &models.HTTP2Req{Method: "POST", URL: "/v2/items"}
		mk.Spec.HTTP2Resp = &models.HTTP2Resp{StatusCode: 200, Body: `{"ok":true}`}
	default:
		mk.Spec.GenericRequests = []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: "req"}}}}
		mk.Spec.GenericResponses = []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "resp"}}}}
	}
	return mk
}

// TestExactPoolWindow_AdmitServedMock_ConcurrentReadersNoRace proves that
// admitting a shared *models.Mock through ExactPoolWindow.AdmitServedMock does
// not mutate the caller's pointer (so concurrent IsOutsideEveryTestRecording /
// TestModeInfo readers never race with stampPoolWindowMock), while keeping the
// admitted resident copy properly stamped across UpdateUnFilteredMock and
// DeleteFilteredMock for HTTP (keploy), HTTP/2 (integrations), and Aerospike
// (enterprise).
func TestExactPoolWindow_AdmitServedMock_ConcurrentReadersNoRace(t *testing.T) {
	protocols := []struct {
		name string
		kind models.Kind
	}{
		{name: "http_keploy", kind: models.HTTP},
		{name: "http2_integrations", kind: models.HTTP2},
		{name: "aerospike_enterprise", kind: models.Aerospike},
	}

	for _, tc := range protocols {
		t.Run(tc.name, func(t *testing.T) {
			const count = 32
			t0 := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)

			disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(8 << 20)

			poolNames := make([]string, count)
			sharedMocks := make([]*models.Mock, count)
			for i := 0; i < count; i++ {
				name := fmt.Sprintf("pool-%s-%03d", tc.name, i)
				poolNames[i] = name
				mk := makeSharedAdmitTestMock(tc.kind, name, t0.Add(time.Duration(i)*time.Millisecond), i)
				if err := disk.Add(mk); err != nil {
					t.Fatalf("disk.Add(%d): %v", i, err)
				}
				sharedMocks[i] = mk
			}
			if err := disk.Flush(); err != nil {
				t.Fatalf("disk.Flush: %v", err)
			}
			disk.Finalize()

			pw, err := NewExactPoolWindow(disk, 4<<20, poolNames, true, t0.Add(time.Hour), zap.NewNop())
			if err != nil {
				t.Fatalf("NewExactPoolWindow: %v", err)
			}
			mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			t.Cleanup(mm.Close)
			mm.tierNameIndexEnabled.Store(true)
			mm.SetExactPoolWindow(pw)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, poolNames)

			// Seed a normal startup mock at raw ID=0 so we catch any ID collision
			// if UpdateAdmitted fails to keep poolWindowIDBase + g on updates.
			regular := makeSharedAdmitTestMock(tc.kind, "regular-startup-0", t0.Add(-time.Second), 0)
			regular.TestModeInfo.StagedSet = mm.setGen.Load()
			regular.MarkPooled()
			mm.treesMu.Lock()
			if mm.startup == nil {
				mm.startup = NewTreeDb(customComparator)
			}
			mm.startup.enableNameIndex()
			mm.startup.insert(regular.TestModeInfo, regular)
			mm.treesMu.Unlock()

			curGen := mm.setGen.Load()
			for i, shared := range sharedMocks {
				beforeInfo := shared.TestModeInfo
				beforePooled := shared.Pooled()

				var stop atomic.Bool
				var ready sync.WaitGroup
				var done sync.WaitGroup
				const readers = 4
				ready.Add(readers)
				done.Add(readers)
				for r := 0; r < readers; r++ {
					go func(mk *models.Mock) {
						defer done.Done()
						ready.Done()
						for !stop.Load() {
							_ = mm.IsOutsideEveryTestRecording(mk)
							_ = mk.TestModeInfo.StagedSet
							_ = mk.TestModeInfo.ID
							_ = mk.TestModeInfo.SortOrder
							_ = mk.Pooled()
						}
					}(shared)
				}
				ready.Wait()

				if err := mm.AdmitWindowMock(shared); err != nil {
					stop.Store(true)
					done.Wait()
					t.Fatalf("AdmitWindowMock(%s): %v", shared.Name, err)
				}
				stop.Store(true)
				done.Wait()

				if shared.TestModeInfo != beforeInfo {
					t.Fatalf("caller TestModeInfo mutated for %s: got %+v, want %+v", shared.Name, shared.TestModeInfo, beforeInfo)
				}
				if shared.Pooled() != beforePooled {
					t.Fatalf("caller pooled flag mutated for %s: got %v, want %v", shared.Name, shared.Pooled(), beforePooled)
				}

				res := startupFindByNameAndKind(mm, shared.Name, tc.kind)
				if res == nil {
					t.Fatalf("admitted mock %s not found in m.startup", shared.Name)
				}
				if res == shared {
					t.Fatalf("admitted mock %s aliases caller pointer; must insert a stamped copy", shared.Name)
				}
				if res.TestModeInfo.ID != poolWindowIDBase+i {
					t.Fatalf("admitted mock %s ID = %d, want %d", shared.Name, res.TestModeInfo.ID, poolWindowIDBase+i)
				}
				if res.TestModeInfo.StagedSet != curGen {
					t.Fatalf("admitted mock %s StagedSet = %d, want %d", shared.Name, res.TestModeInfo.StagedSet, curGen)
				}
				if !res.Pooled() {
					t.Fatalf("admitted mock %s must have pooled=true", shared.Name)
				}

				// UpdateUnFilteredMock with a copy derived from the un-mutated caller
				// mock must succeed and preserve poolWindowIDBase + i and StagedSet
				// without disturbing regular-startup-0 at raw ID=0.
				upd := *shared
				upd.TestModeInfo.IsFiltered = false
				upd.TestModeInfo.SortOrder = pkg.GetNextSortNum()
				if !mm.UpdateUnFilteredMock(shared, &upd) {
					t.Fatalf("UpdateUnFilteredMock(%s) failed after copy-on-admit", shared.Name)
				}
				if shared.TestModeInfo != beforeInfo {
					t.Fatalf("caller TestModeInfo mutated after UpdateUnFilteredMock(%s)", shared.Name)
				}
				afterUpd := startupFindByNameAndKind(mm, shared.Name, tc.kind)
				if afterUpd == nil {
					t.Fatalf("updated mock %s missing from m.startup", shared.Name)
				}
				if afterUpd.TestModeInfo.ID != poolWindowIDBase+i {
					t.Fatalf("updated mock %s ID = %d, want %d", shared.Name, afterUpd.TestModeInfo.ID, poolWindowIDBase+i)
				}
				if afterUpd.TestModeInfo.StagedSet != curGen {
					t.Fatalf("updated mock %s StagedSet = %d, want %d", shared.Name, afterUpd.TestModeInfo.StagedSet, curGen)
				}
				if startupFindByNameAndKind(mm, "regular-startup-0", tc.kind) == nil {
					t.Fatalf("regular-startup-0 was clobbered after updating %s", shared.Name)
				}

				// DeleteFilteredMock must still consume the admitted mock cleanly
				// from the un-mutated caller copy and mark it spent in the pool view.
				if !mm.DeleteFilteredMock(*shared) {
					t.Fatalf("DeleteFilteredMock(%s) failed after copy-on-admit", shared.Name)
				}
				if !mm.MockSpent(shared.Name) {
					t.Fatalf("mock %s not marked spent after DeleteFilteredMock", shared.Name)
				}
			}
		})
	}
}

// TestUnfilteredWindow_AdmitServedMock_ConcurrentReadersNoRace proves that
// UnfilteredWindow.AdmitServedMock stamps MarkPooled on its own copy instead of
// mutating the shared caller pointer.
func TestUnfilteredWindow_AdmitServedMock_ConcurrentReadersNoRace(t *testing.T) {
	const count = 32
	t0 := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)

	sharedMocks := make([]*models.Mock, count)
	for i := 0; i < count; i++ {
		mk := makeSharedAdmitTestMock(models.HTTP, fmt.Sprintf("unf-shared-%03d", i), t0.Add(time.Duration(i)*time.Millisecond), i)
		if err := disk.Add(mk); err != nil {
			t.Fatalf("disk.Add(%d): %v", i, err)
		}
		sharedMocks[i] = mk
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	win, err := NewUnfilteredWindow(disk, 4<<20, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	win.published.Store(true)

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetUnfilteredWindow(win)

	for _, shared := range sharedMocks {
		var stop atomic.Bool
		var ready sync.WaitGroup
		var done sync.WaitGroup
		const readers = 4
		ready.Add(readers)
		done.Add(readers)
		for r := 0; r < readers; r++ {
			go func(mk *models.Mock) {
				defer done.Done()
				ready.Done()
				for !stop.Load() {
					cp := *mk
					_ = cp.Pooled()
					_ = cp.TestModeInfo.ID
				}
			}(shared)
		}
		ready.Wait()

		if err := win.AdmitServedMock(mm, shared); err != nil {
			stop.Store(true)
			done.Wait()
			t.Fatalf("UnfilteredWindow.AdmitServedMock(%s): %v", shared.Name, err)
		}
		stop.Store(true)
		done.Wait()

		if shared.Pooled() {
			t.Fatalf("caller pooled flag mutated for %s; must stay false", shared.Name)
		}
	}

	got, err := mm.GetUnFilteredMocksByKind(models.HTTP)
	if err != nil {
		t.Fatalf("GetUnFilteredMocksByKind: %v", err)
	}
	if len(got) != count {
		t.Fatalf("resident unfiltered count = %d, want %d", len(got), count)
	}
	for _, m := range got {
		if !m.Pooled() {
			t.Fatalf("resident unfiltered mock %s must have pooled=true", m.Name)
		}
	}
}

// TestAdmitServedMock_ZeroAllocsWhenNotAdmitted verifies that non-admitting
// calls (already resident, out-of-range ID, or inactive window) perform zero
// heap allocations in both ExactPoolWindow.AdmitServedMock and
// UnfilteredWindow.AdmitServedMock.
func TestAdmitServedMock_ZeroAllocsWhenNotAdmitted(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)

	mk := makeSharedAdmitTestMock(models.HTTP, "alloc-check-0", t0, 0)
	if err := disk.Add(mk); err != nil {
		t.Fatalf("disk.Add: %v", err)
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	pw, err := NewExactPoolWindow(disk, 4<<20, []string{mk.Name}, true, t0.Add(time.Hour), zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactPoolWindow(pw)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{mk.Name})

	// First call admits; subsequent calls must allocate 0.
	if err := pw.AdmitServedMock(mm, mk); err != nil {
		t.Fatalf("initial ExactPoolWindow.AdmitServedMock: %v", err)
	}
	if allocs := testing.AllocsPerRun(50, func() {
		_ = pw.AdmitServedMock(mm, mk)
	}); allocs != 0 {
		t.Fatalf("ExactPoolWindow.AdmitServedMock already-resident allocs = %v, want 0", allocs)
	}

	outOfRange := makeSharedAdmitTestMock(models.HTTP, "alloc-oor", t0, 99999)
	if allocs := testing.AllocsPerRun(50, func() {
		_ = pw.AdmitServedMock(mm, outOfRange)
	}); allocs != 0 {
		t.Fatalf("ExactPoolWindow.AdmitServedMock out-of-range allocs = %v, want 0", allocs)
	}

	win, err := NewUnfilteredWindow(disk, 4<<20, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	win.published.Store(true)
	if err := win.AdmitServedMock(mm, mk); err != nil {
		t.Fatalf("initial UnfilteredWindow.AdmitServedMock: %v", err)
	}
	if allocs := testing.AllocsPerRun(50, func() {
		_ = win.AdmitServedMock(mm, mk)
	}); allocs != 0 {
		t.Fatalf("UnfilteredWindow.AdmitServedMock already-resident allocs = %v, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(50, func() {
		_ = win.AdmitServedMock(mm, outOfRange)
	}); allocs != 0 {
		t.Fatalf("UnfilteredWindow.AdmitServedMock out-of-range allocs = %v, want 0", allocs)
	}
}
