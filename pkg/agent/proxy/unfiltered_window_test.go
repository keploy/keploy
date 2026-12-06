package proxy

import (
	"context"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

const testWindowKind models.Kind = "WindowTestProto"

func registerTestWindowExtractor(t *testing.T) {
	t.Helper()
	unreg := integrations.RegisterWindowKeyExtractor(testWindowKind, func(m *models.Mock) ([]string, bool, uint8) {
		if m == nil {
			return nil, true, 0
		}
		if m.Spec.Metadata["pinned"] == "true" {
			return nil, true, 0
		}
		var keys []string
		if k := m.Spec.Metadata["wkey"]; k != "" {
			keys = append(keys, k)
		}
		if k2 := m.Spec.Metadata["wkey2"]; k2 != "" {
			keys = append(keys, k2)
		}
		if k3 := m.Spec.Metadata["wkey3"]; k3 != "" {
			keys = append(keys, k3)
		}
		return keys, false, 0
	})
	t.Cleanup(unreg)
}

func makeTestWindowMock(name string, kind models.Kind, ts time.Time, meta map[string]string) *models.Mock {
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    kind,
		Spec: models.MockSpec{
			Metadata:         meta,
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(10 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimePerTest,
		},
	}
	return m
}

func newTestWindowDisk(t *testing.T, mocks []*models.Mock) *DiskMocks {
	t.Helper()
	d, err := NewDiskMocksWithBudget(zap.NewNop(), 256<<10)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	d.SetIndexBudget(1 << 20)
	d.SetSortByReqTime()
	d.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, mk := range mocks {
		if err := d.Add(mk); err != nil {
			t.Fatalf("DiskMocks.Add(%s): %v", mk.Name, err)
		}
	}
	d.Finalize()
	return d
}

// TestUnfilteredWindow_MergedTreeOrder verifies that findNotOwned and
// RangeStagedRecordings merge resident and off-heap unfiltered entries by tree
// key {preSetSortOrder or g+1, g} inside m.unfiltered's slot (after m.filtered,
// before m.startup), never concatenating off-heap after resident.
func TestUnfilteredWindow_MergedTreeOrder(t *testing.T) {
	registerTestWindowExtractor(t)
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	// Build 600 mocks so with a tiny budget, early mocks (g=0..9) can be off-heap
	// when the active window is centered around g=500..550!
	mocks := make([]*models.Mock, 600)
	for i := 0; i < 600; i++ {
		meta := map[string]string{"wkey": fmt.Sprintf("k-%d", i)}
		if i == 5 || i == 8 || i == 10 || i == 520 {
			meta["target"] = "yes"
		}
		mocks[i] = makeTestWindowMock(fmt.Sprintf("u-%04d", i), testWindowKind, base.Add(time.Duration(i)*time.Second), meta)
	}
	// Non-monotonic PreSetSortOrder check: u-0005 gets SortOrder=10,
	// u-0008 gets non-monotonic SortOrder=1000 (> u-0010=11 and > resident u-0520=521).
	mocks[5].TestModeInfo.SortOrder = 10
	mocks[8].TestModeInfo.SortOrder = 1000

	disk := newTestWindowDisk(t, mocks)
	// Tiny budget so only active test band around g=520 is resident; g=5 (U_early) is off-heap.
	win, err := NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetUnfilteredWindow(win)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))

	// Slide window to test around t=520s so U_late (u-0520) is RESIDENT and U_early (u-0005) is OFF-HEAP.
	testStart := base.Add(520 * time.Second)
	testEnd := base.Add(522 * time.Second)
	startupMock := makeTestWindowMock("st-after", testWindowKind, base.Add(-10*time.Second), map[string]string{"target": "yes"})
	mm.SetFilteredMocksWithMappingWindow([]*models.Mock{startupMock}, nil, testStart, testEnd)

	// Verify precondition: u-0005 is off-heap and u-0520 is resident!
	win.mu.Lock()
	_, earlyRes := win.residentByName["u-0005"]
	_, lateRes := win.residentByName["u-0520"]
	win.mu.Unlock()
	if earlyRes {
		t.Fatalf("precondition failed: u-0005 should be off-heap")
	}
	if !lateRes {
		t.Fatalf("precondition failed: u-0520 should be resident")
	}

	// RangeStagedRecordings must visit u-0005 BEFORE u-0520, and BOTH before st-after!
	var order []string
	if err := mm.RangeStagedRecordings(testWindowKind, nil, func(mk *models.Mock) bool {
		if mk.Spec.Metadata["target"] == "yes" {
			order = append(order, mk.Name)
		}
		return true
	}); err != nil {
		t.Fatalf("RangeStagedRecordings: %v", err)
	}
	want := []string{"u-0005", "u-0010", "u-0520", "u-0008", "st-after"}
	if len(order) != len(want) || order[0] != want[0] || order[1] != want[1] || order[2] != want[2] || order[3] != want[3] || order[4] != want[4] {
		t.Fatalf("RangeStagedRecordings order = %v, want %v (merged tree + non-monotonic PreSetSortOrder)", order, want)
	}

	// Also verify FindStagedNotOwned picks U_early (u-0005) BEFORE U_late (u-0520) under exact view!
	mm.ServeExactTest("t1", nil)
	call := mm.MarkCallRound()
	gotName, restaged := mm.FindStagedNotOwned(testWindowKind, call, func(mk *models.Mock) bool {
		return mk.Spec.Metadata["target"] == "yes"
	})
	if restaged || gotName != "u-0005" {
		t.Fatalf("FindStagedNotOwned = (%q, %v), want (\"u-0005\", false)", gotName, restaged)
	}
}

// TestUnfilteredWindow_FullPoolSortCounter verifies that every windowed
// staging advances pkg.UpdateSortCounterIfHigher over the FULL pool (N), so
// re-stamped SortOrder after a serve always sorts after every off-heap mock.
func TestUnfilteredWindow_FullPoolSortCounter(t *testing.T) {
	registerTestWindowExtractor(t)
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	// Give the last mock a high pre-set SortOrder above any prior test's counter.
	const highSort int64 = 50_000_000
	mocks := make([]*models.Mock, 200)
	for i := 0; i < 200; i++ {
		mocks[i] = makeTestWindowMock(fmt.Sprintf("s-%04d", i), testWindowKind, base.Add(time.Duration(i)*time.Second), map[string]string{
			"wkey": fmt.Sprintf("sk-%d", i),
		})
	}
	mocks[199].TestModeInfo.SortOrder = highSort

	disk := newTestWindowDisk(t, mocks)
	win, err := NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetUnfilteredWindow(win)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))

	// Even though mocks[199] is off-heap, GetNextSortNum must be strictly > highSort!
	nextSort := pkg.GetNextSortNum()
	if nextSort <= highSort {
		t.Fatalf("GetNextSortNum() = %d, want > %d", nextSort, highSort)
	}
}

// TestUnfilteredWindow_NoMidTestEviction_AndConcurrentRace verifies that
// mid-test admissions ONLY grow resident memory (zero mid-test evictions, one
// WARN per test) and are race-free across concurrent goroutines.
func TestUnfilteredWindow_NoMidTestEviction_AndConcurrentRace(t *testing.T) {
	registerTestWindowExtractor(t)
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	mocks := make([]*models.Mock, 500)
	for i := 0; i < 500; i++ {
		mocks[i] = makeTestWindowMock(fmt.Sprintf("c-%04d", i), testWindowKind, base.Add(time.Duration(i)*time.Second), map[string]string{
			"wkey":  fmt.Sprintf("q-%d", i%50),
			"wkey2": fmt.Sprintf("qm-%d", i%25),
			"wkey3": fmt.Sprintf("qs-%d", i%10),
		})
	}
	disk := newTestWindowDisk(t, mocks)
	// Tiny 32 KiB budget so mid-test admissions definitely overrun B.
	win, err := NewUnfilteredWindow(disk, 32<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetUnfilteredWindow(win)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.SetFilteredMocksWithMappingWindow(nil, nil, base, base.Add(2*time.Second))

	// Snapshot a resident band mock before mid-test admissions; mid-test
	// EnsureCohort must never evict resident band mocks.
	win.mu.Lock()
	_, band0Before := win.residentByName["c-0000"]
	win.mu.Unlock()
	if !band0Before {
		t.Fatalf("precondition failed: c-0000 should be resident in initial band")
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for step := 0; step < 20; step++ {
				endCall := integrations.BeginWindowCall(mm)
				k := fmt.Sprintf("q-%d", (id*7+step)%50)
				km := fmt.Sprintf("qm-%d", (id*3+step)%25)
				ks := fmt.Sprintf("qs-%d", (id+step)%10)
				if err := integrations.EnsureWindowCohort(mm, testWindowKind, k, km, ks); err != nil {
					t.Errorf("EnsureWindowCohort: %v", err)
				}
				_, _ = mm.GetSessionMocks()
				endCall()
			}
		}(g)
	}
	// Concurrent SetReplaced + RangeStagedRecordings + RangeRecordedBefore under -race.
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 30; i++ {
			win.SetReplaced(map[string]struct{}{fmt.Sprintf("replaced-%d", i): {}})
		}
		win.SetReplaced(nil)
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			_ = mm.RangeStagedRecordings(testWindowKind, nil, func(*models.Mock) bool { return true })
			_ = mm.RangeRecordedBefore(base.Add(10*time.Second), func(*models.Mock) bool { return true })
		}
	}()
	wg.Wait()

	// Verify c-0000 was NOT evicted from m.unfiltered during mid-test admissions.
	allSess, _ := mm.GetSessionMocks()
	foundBand0 := false
	for _, mk := range allSess {
		if mk != nil && mk.Name == "c-0000" {
			foundBand0 = true
			break
		}
	}
	if !foundBand0 {
		t.Fatalf("c-0000 was evicted from resident pool mid-test")
	}

	st := win.Stats()
	if st.EvictCount != 0 {
		t.Fatalf("mid-test EvictCount = %d, want 0", st.EvictCount)
	}
	if st.OverrunWarnCount != 1 {
		t.Fatalf("mid-test OverrunWarnCount = %d, want 1 (one WARN per test)", st.OverrunWarnCount)
	}
	if st.InFlightCalls != 0 {
		t.Fatalf("InFlightCalls = %d after all goroutines exited, want 0", st.InFlightCalls)
	}

	// Next test boundary MUST evict W_admit back toward budget!
	mm.SetFilteredMocksWithMappingWindow(nil, nil, base.Add(400*time.Second), base.Add(402*time.Second))
	stAfter := win.Stats()
	if stAfter.EvictCount == 0 {
		t.Fatalf("boundary EvictCount = 0, expected LRU eviction of W_admit at test boundary")
	}
	if stAfter.CompleteKeysCount != 0 {
		t.Fatalf("CompleteKeysCount = %d after boundary eviction, want 0", stAfter.CompleteKeysCount)
	}
}

// TestUnfilteredWindow_InFlightGuard_BoundaryAndRearm verifies that boundary
// eviction AND RearmAppStart defer eviction while any matcher holds
// BeginWindowCall(), logging WARN and evicting on the next idle boundary.
func TestUnfilteredWindow_InFlightGuard_BoundaryAndRearm(t *testing.T) {
	registerTestWindowExtractor(t)
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	mocks := make([]*models.Mock, 300)
	for i := 0; i < 300; i++ {
		mocks[i] = makeTestWindowMock(fmt.Sprintf("ifg-%04d", i), testWindowKind, base.Add(time.Duration(i)*time.Second), map[string]string{
			"wkey": fmt.Sprintf("ifgk-%d", i),
		})
	}
	disk := newTestWindowDisk(t, mocks)
	win, err := NewUnfilteredWindow(disk, 32<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetUnfilteredWindow(win)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))

	// (1) RearmAppStart while a matcher holds BeginWindowCall: must defer eviction!
	endRearmCall := integrations.BeginWindowCall(mm)
	if err := integrations.EnsureWindowCohort(mm, testWindowKind, "ifgk-250"); err != nil {
		t.Fatalf("EnsureWindowCohort: %v", err)
	}
	if err := mm.RearmAppStart(); err != nil {
		t.Fatalf("RearmAppStart: %v", err)
	}
	if win.Stats().EvictionDeferred < 1 {
		t.Fatalf("RearmAppStart did not defer eviction while inFlight > 0")
	}
	win.mu.Lock()
	_, stillAlive := win.residentByName["ifg-0250"]
	win.mu.Unlock()
	if !stillAlive {
		t.Fatalf("RearmAppStart evicted ifg-0250 while matcher call was in flight")
	}
	endRearmCall()

	// Once idle, RearmAppStart re-arms cleanly!
	if err := mm.RearmAppStart(); err != nil {
		t.Fatalf("RearmAppStart (idle): %v", err)
	}

	// (2) Test boundary slide while a matcher holds BeginWindowCall: must defer eviction!
	mm.SetFilteredMocksWithMappingWindow(nil, nil, base, base.Add(2*time.Second))
	endStraddle := integrations.BeginWindowCall(mm)
	if err := integrations.EnsureWindowCohort(mm, testWindowKind, "ifgk-260"); err != nil {
		t.Fatalf("EnsureWindowCohort: %v", err)
	}
	prevDeferred := win.Stats().EvictionDeferred
	prevEvict := win.Stats().EvictCount
	mm.SetFilteredMocksWithMappingWindow(nil, nil, base.Add(150*time.Second), base.Add(152*time.Second))
	stMid := win.Stats()
	if stMid.EvictCount != prevEvict {
		t.Fatalf("boundary evicted %d mocks while call was in flight", stMid.EvictCount-prevEvict)
	}
	if stMid.EvictionDeferred <= prevDeferred {
		t.Fatalf("expected EvictionDeferred increment on straddling boundary")
	}
	win.mu.Lock()
	_, stillAlive = win.residentByName["ifg-0260"]
	win.mu.Unlock()
	if !stillAlive {
		t.Fatalf("ifg-0260 evicted while call held in-flight guard")
	}
	endStraddle()

	// Next boundary with inFlight == 0 evicts cleanly!
	mm.SetFilteredMocksWithMappingWindow(nil, nil, base.Add(160*time.Second), base.Add(162*time.Second))
	if win.Stats().EvictCount <= prevEvict {
		t.Fatalf("expected eviction on subsequent idle boundary, EvictCount=%d", win.Stats().EvictCount)
	}
}

// TestUnfilteredWindow_CompleteKeysClearOnSlideAndOverlap verifies that
// evicting a band member or overlapping Q/QM/QS sibling clears completeKeys in
// full so subsequent EnsureWindowCohort re-admits cleanly.
func TestUnfilteredWindow_CompleteKeysClearOnSlideAndOverlap(t *testing.T) {
	registerTestWindowExtractor(t)
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	mocks := make([]*models.Mock, 300)
	for i := 0; i < 300; i++ {
		meta := map[string]string{"wkey": fmt.Sprintf("u-%d", i)}
		if i == 5 {
			// Band member in Test 1, shares overlapping coarse key "overlap-qm" with i=280.
			meta["wkey"] = "exact-5"
			meta["wkey2"] = "overlap-qm"
		}
		if i == 280 {
			meta["wkey"] = "exact-280"
			meta["wkey2"] = "overlap-qm"
		}
		mocks[i] = makeTestWindowMock(fmt.Sprintf("ck-%04d", i), testWindowKind, base.Add(time.Duration(i)*time.Second), meta)
	}
	disk := newTestWindowDisk(t, mocks)
	win, err := NewUnfilteredWindow(disk, 32<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetUnfilteredWindow(win)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))

	// Test 1 around t=5s: ck-0005 is in the band (NOT W_admit).
	mm.SetFilteredMocksWithMappingWindow(nil, nil, base.Add(4*time.Second), base.Add(6*time.Second))
	// Ensure overlapping key "overlap-qm": admits ck-0280 and marks "overlap-qm" complete.
	if err := integrations.EnsureWindowCohort(mm, testWindowKind, "overlap-qm"); err != nil {
		t.Fatalf("EnsureWindowCohort(overlap-qm): %v", err)
	}
	if win.Stats().CompleteKeysCount == 0 {
		t.Fatalf("expected overlap-qm in completeKeys")
	}

	// Test 2 slides band far away to t=150s, evicting ck-0005 (band) and ck-0280 (W_admit).
	mm.SetFilteredMocksWithMappingWindow(nil, nil, base.Add(150*time.Second), base.Add(152*time.Second))
	if win.Stats().CompleteKeysCount != 0 {
		t.Fatalf("completeKeys must be empty after any boundary eviction, got %d", win.Stats().CompleteKeysCount)
	}

	// Test 2 asks for "overlap-qm" again: MUST re-admit BOTH ck-0005 and ck-0280!
	if err := integrations.EnsureWindowCohort(mm, testWindowKind, "overlap-qm"); err != nil {
		t.Fatalf("EnsureWindowCohort(overlap-qm) after slide: %v", err)
	}
	win.mu.Lock()
	_, has5 := win.residentByName["ck-0005"]
	_, has280 := win.residentByName["ck-0280"]
	win.mu.Unlock()
	if !has5 || !has280 {
		t.Fatalf("after slide + EnsureWindowCohort(overlap-qm): has5=%v has280=%v, want both true", has5, has280)
	}
}

// TestUnfilteredWindow_MockManagerLearnedStateOverlayAndRestore verifies that
// UpdateUnFilteredMock and DeleteUnFilteredMock preserve full post-serve state
// mid-test and cleanly restore at the next test boundary.
func TestUnfilteredWindow_MockManagerLearnedStateOverlayAndRestore(t *testing.T) {
	registerTestWindowExtractor(t)
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	mocks := make([]*models.Mock, 100)
	for i := 0; i < 100; i++ {
		mocks[i] = makeTestWindowMock(fmt.Sprintf("ov-%04d", i), testWindowKind, base.Add(time.Duration(i)*time.Second), map[string]string{
			"wkey": fmt.Sprintf("ovk-%d", i),
		})
	}
	disk := newTestWindowDisk(t, mocks)
	win, err := NewUnfilteredWindow(disk, 32<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetUnfilteredWindow(win)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))

	// Test 1 maps ov-0001 (IsFiltered=true) and ov-0002.
	mm.SetFilteredMocksWithMappingWindow(nil, []string{"ov-0001", "ov-0002"}, base, base.Add(5*time.Second))

	// Find ov-0001 and ov-0002 in session mocks.
	sess, err := mm.GetSessionMocks()
	if err != nil {
		t.Fatalf("GetSessionMocks: %v", err)
	}
	var m1, m2 *models.Mock
	for _, mk := range sess {
		if mk.Name == "ov-0001" {
			m1 = mk
		}
		if mk.Name == "ov-0002" {
			m2 = mk
		}
	}
	if m1 == nil || m2 == nil {
		t.Fatalf("missing mapped mocks m1=%v m2=%v", m1 != nil, m2 != nil)
	}
	if !m1.TestModeInfo.IsFiltered {
		t.Fatalf("expected ov-0001 IsFiltered=true in Test 1")
	}

	// Mid-test UpdateUnFilteredMock: bump SortOrder, flip IsFiltered=false, attach learned noise + clocks.
	updated := m1.ShallowCopy()
	updated.TestModeInfo.IsFiltered = false
	updated.TestModeInfo.SortOrder = pkg.GetNextSortNum()
	updated.Spec.ReqBodyNoise = map[string][]string{"body.ts": {"2026-06-01"}}
	updated.Spec.Clocks = map[string]models.ClockOffset{"body.ts": {Res: time.Second}}
	if !mm.UpdateUnFilteredMock(m1, updated) {
		t.Fatalf("UpdateUnFilteredMock(ov-0001) failed")
	}
	// Mid-test DeleteUnFilteredMock on ov-0002.
	if !mm.DeleteUnFilteredMock(*m2) {
		t.Fatalf("DeleteUnFilteredMock(ov-0002) failed")
	}
	// Re-checking EnsureWindowCohort(ovk-2) mid-test MUST NOT resurrect deleted ov-0002!
	_ = integrations.EnsureWindowCohort(mm, testWindowKind, "ovk-2")
	sessMid, _ := mm.GetSessionMocks()
	for _, mk := range sessMid {
		if mk.Name == "ov-0002" {
			t.Fatalf("deleted mock ov-0002 was resurrected mid-test")
		}
		if mk.Name == "ov-0001" {
			if mk.TestModeInfo.IsFiltered || len(mk.Spec.ReqBodyNoise["body.ts"]) == 0 || len(mk.Spec.Clocks) == 0 {
				t.Fatalf("updated mock ov-0001 lost learned post-serve state mid-test")
			}
		}
	}

	// Test 2 boundary: BOTH ov-0001 (mutated) and ov-0002 (deleted) MUST be cleanly restored!
	mm.SetFilteredMocksWithMappingWindow(nil, []string{"ov-0001", "ov-0002"}, base, base.Add(5*time.Second))
	sessNext, _ := mm.GetSessionMocks()
	var m1Next, m2Next *models.Mock
	for _, mk := range sessNext {
		if mk.Name == "ov-0001" {
			m1Next = mk
		}
		if mk.Name == "ov-0002" {
			m2Next = mk
		}
	}
	if m1Next == nil || m2Next == nil {
		t.Fatalf("boundary restore failed: m1Next=%v m2Next=%v", m1Next != nil, m2Next != nil)
	}
	if !m1Next.TestModeInfo.IsFiltered || len(m1Next.Spec.ReqBodyNoise) != 0 || m1Next.TestModeInfo.SortOrder != 2 {
		t.Fatalf("ov-0001 not cleanly restored at boundary: IsFiltered=%v SortOrder=%d noise=%v",
			m1Next.TestModeInfo.IsFiltered, m1Next.TestModeInfo.SortOrder, m1Next.Spec.ReqBodyNoise)
	}
}

// TestUnfilteredWindow_UnshrinkableActiveFloorUnder1MiB verifies that a test
// window with >2,048 mocks stays 100% resident under a 1 MiB budget, logging
// one WARN instead of evicting floor mocks.
func TestUnfilteredWindow_UnshrinkableActiveFloorUnder1MiB(t *testing.T) {
	registerTestWindowExtractor(t)
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	const floorCount = 2200
	mocks := make([]*models.Mock, floorCount+200)
	for i := 0; i < floorCount; i++ {
		mocks[i] = makeTestWindowMock(fmt.Sprintf("fl-%04d", i), testWindowKind, base.Add(time.Duration(i)*time.Millisecond), map[string]string{
			"wkey": fmt.Sprintf("fk-%d", i),
		})
	}
	for i := 0; i < 200; i++ {
		mocks[floorCount+i] = makeTestWindowMock(fmt.Sprintf("out-%04d", i), testWindowKind, base.Add(10*time.Minute+time.Duration(i)*time.Second), map[string]string{
			"wkey": fmt.Sprintf("ok-%d", i),
		})
	}
	disk := newTestWindowDisk(t, mocks)
	win, err := NewUnfilteredWindow(disk, 1<<20, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetUnfilteredWindow(win)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))

	// Stage test window covering all 2200 floor mocks (> 6 MiB decoded > 1 MiB budget).
	mm.SetFilteredMocksWithMappingWindow(nil, nil, base, base.Add(3*time.Second))
	st := win.Stats()
	if st.FloorHi-st.FloorLo < floorCount {
		t.Fatalf("floor span [%d,%d) < %d", st.FloorLo, st.FloorHi, floorCount)
	}
	if st.ResidentMocks < floorCount {
		t.Fatalf("ResidentMocks = %d < %d floor mocks", st.ResidentMocks, floorCount)
	}
	if st.OverrunWarnCount == 0 {
		t.Fatalf("expected overrun WARN when active floor exceeds 1 MiB budget")
	}
}

// TestUnfilteredWindow_IncrementalTreeDbIndexes verifies that mid-test
// admissions and boundary slides update TreeDb.win and TreeDb.keyed
// incrementally with ZERO full keyIndex rebuilds and ZERO idIndex collisions.
func TestUnfilteredWindow_IncrementalTreeDbIndexes(t *testing.T) {
	registerTestWindowExtractor(t)
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	mocks := make([]*models.Mock, 400)
	for i := 0; i < 400; i++ {
		mocks[i] = makeTestWindowMock(fmt.Sprintf("inc-%04d", i), testWindowKind, base.Add(time.Duration(i)*time.Second), map[string]string{
			"wkey": fmt.Sprintf("inck-%d", i%40),
		})
	}
	disk := newTestWindowDisk(t, mocks)
	win, err := NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetUnfilteredWindow(win)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))

	ix := &integrations.MockIndex{Keys: func(mk *models.Mock) []string {
		if mk == nil {
			return nil
		}
		if k := mk.Spec.Metadata["wkey"]; k != "" {
			return []string{k}
		}
		return nil
	}}

	// Build initial keyIndex and windowIndex once on m.unfiltered.
	mm.SetFilteredMocksWithMappingWindow(nil, nil, base, base.Add(5*time.Second))
	_ = mm.RangeSessionMocksWithKey(ix, "inck-0", func(*models.Mock) bool { return true })
	_, _ = mm.GetSessionMocksInWindow(base, base.Add(5*time.Second))
	buildsBefore := KeyIndexBuilds()

	// Perform 15 mid-test admissions AND 15 test boundary slides while querying both indexes.
	for step := 1; step <= 15; step++ {
		if err := integrations.EnsureWindowCohort(mm, testWindowKind, fmt.Sprintf("inck-%d", step)); err != nil {
			t.Fatalf("EnsureWindowCohort: %v", err)
		}
		var found []string
		_ = mm.RangeSessionMocksWithKey(ix, fmt.Sprintf("inck-%d", step), func(mk *models.Mock) bool {
			found = append(found, mk.Name)
			return true
		})
		if len(found) != 10 {
			t.Fatalf("step %d: RangeSessionMocksWithKey returned %d mocks, want 10 (incremental keyIndex missed admitted mocks)", step, len(found))
		}
		ts := base.Add(time.Duration(step*20) * time.Second)
		mm.SetFilteredMocksWithMappingWindow(nil, nil, ts, ts.Add(5*time.Second))
		winMocks, _ := mm.GetSessionMocksInWindow(ts, ts.Add(5*time.Second))
		if len(winMocks) < 5 {
			t.Fatalf("step %d: GetSessionMocksInWindow returned %d mocks, want >= 5", step, len(winMocks))
		}
		// idIndex must have ZERO collisions and windowIndex must NOT fall back to walk!
		mm.treesMu.RLock()
		mm.unfiltered.mu.RLock()
		idLen := len(mm.unfiltered.idIndex)
		rbtLen := mm.unfiltered.rbt.Size()
		walkMode := mm.unfiltered.win != nil && mm.unfiltered.win.walk
		mm.unfiltered.mu.RUnlock()
		mm.treesMu.RUnlock()
		if idLen != rbtLen || walkMode {
			t.Fatalf("step %d: idIndex collision! idLen=%d rbtLen=%d walk=%v", step, idLen, rbtLen, walkMode)
		}
	}

	buildsAfter := KeyIndexBuilds()
	if buildsAfter != buildsBefore {
		t.Fatalf("keyIndex rebuilt %d times during incremental admissions/slides", buildsAfter-buildsBefore)
	}
}

// TestUnfilteredWindow_MissAnnotation_And_WrapperUnwrap verifies that
// WindowMissAnnotation reports resident-vs-total counts when N < M,
// BeginWindowCall / EnsureWindowCohort / WindowMissAnnotation unwrap cleanly
// through *heldScope and *scopedMockDb, and FilterWindowChunk enforces
// exactView.shows under real KEPLOY_PROVEN=1 (using t.Setenv because
// switchtest.Main strips inherited KEPLOY_PROVEN).
func TestUnfilteredWindow_MissAnnotation_And_WrapperUnwrap(t *testing.T) {
	registerTestWindowExtractor(t)
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			if got := provenswitch.On(); got != (proven == "1") {
				t.Fatalf("provenswitch.On()=%v, want %v", got, proven == "1")
			}

			mocks := make([]*models.Mock, 200)
			for i := 0; i < 200; i++ {
				mocks[i] = makeTestWindowMock(fmt.Sprintf("ma-%04d", i), testWindowKind, base.Add(time.Duration(i)*time.Second), map[string]string{
					"wkey": fmt.Sprintf("mak-%d", i),
				})
			}
			disk := newTestWindowDisk(t, mocks)
			win, err := NewUnfilteredWindow(disk, 32<<10, nil, zap.NewNop())
			if err != nil {
				t.Fatalf("NewUnfilteredWindow: %v", err)
			}
			mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			mm.SetUnfilteredWindow(win)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))

			// Wrap mm in both *heldScope (PROVEN=1) and *scopedMockDb!
			mm.ServeExactTest("t1", nil)
			held, _ := mm.HoldToRound(mm.MarkCallRound())
			scoped := &scopedMockDb{MockMemDb: held}

			ann := integrations.WindowMissAnnotation(scoped, testWindowKind)
			if !strings.Contains(ann, "loaded of 200 unfiltered mocks") {
				t.Fatalf("WindowMissAnnotation through scoped->held->MockManager = %q, want 'closest among N loaded of 200 unfiltered mocks'", ann)
			}
			end := integrations.BeginWindowCall(scoped)
			if win.InFlight() != 1 {
				t.Fatalf("BeginWindowCall through wrappers did not increment inFlight")
			}
			if err := integrations.EnsureWindowCohort(scoped, testWindowKind, "mak-199"); err != nil {
				t.Fatalf("EnsureWindowCohort through wrappers: %v", err)
			}
			end()
			if win.InFlight() != 0 {
				t.Fatalf("BeginWindowCall release did not decrement inFlight")
			}
			win.mu.Lock()
			_, ok := win.residentByName["ma-0199"]
			win.mu.Unlock()
			if !ok {
				t.Fatalf("ma-0199 was not admitted via EnsureWindowCohort through scoped->held wrappers")
			}

			// Under real KEPLOY_PROVEN=1 exact serving, FilterWindowChunk on
			// both MockManager and heldScope MUST call v.keep (enforcing exactView.shows),
			// dropping off-heap mocks not shown to open test "t1" (prevents infinite retry loop).
			if proven == "1" {
				otherMock := makeTestWindowMock("other-test-session", testWindowKind, base.Add(50*time.Second), nil)
				if got := mm.FilterWindowChunk([]*models.Mock{otherMock}); len(got) != 0 {
					t.Fatalf("MockManager.FilterWindowChunk returned %d unshown mocks under ServeExactTest, want 0", len(got))
				}
				if got := held.(integrations.WindowChunkFilter).FilterWindowChunk([]*models.Mock{otherMock}); len(got) != 0 {
					t.Fatalf("heldScope.FilterWindowChunk returned %d unshown mocks under ServeExactTest, want 0", len(got))
				}
			}
		})
	}
}

// TestUnfilteredWindow_DNSStatelessBackstop_And_GiantCohortStreaming verifies
// DNS admission via MockManager.statelessMocksWithErr, giant cohort (>4096)
// transient streaming without bulk insertion (AdmitWindowMock admits only the
// served member), and 85% GOMEMLIMIT shrinkPending execution at boundary.
func TestUnfilteredWindow_DNSStatelessBackstop_And_GiantCohortStreaming(t *testing.T) {
	registerTestWindowExtractor(t)
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	// (1) DNS backstop: 200 DNS mocks, tiny budget so last DNS host is off-heap.
	dnsMocks := make([]*models.Mock, 200)
	for i := 0; i < 200; i++ {
		m := makeTestWindowMock(fmt.Sprintf("dns-%04d", i), models.DNS, base.Add(time.Duration(i)*time.Second), nil)
		m.Spec.DNSReq = &models.DNSReq{Name: fmt.Sprintf("svc-%d.internal.", i)}
		dnsMocks[i] = m
	}
	dnsDisk := newTestWindowDisk(t, dnsMocks)
	dnsWin, err := NewUnfilteredWindow(dnsDisk, 32<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow(dns): %v", err)
	}
	dnsMM := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	dnsMM.SetUnfilteredWindow(dnsWin)
	dnsMM.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))

	_, gotDNS, err := dnsMM.statelessMocksWithErr(models.DNS, "svc-199.internal")
	if err != nil || len(gotDNS) != 1 || gotDNS[0].Name != "dns-0199" {
		t.Fatalf("statelessMocksWithErr(DNS, svc-199.internal) = %d mocks err=%v, want dns-0199", len(gotDNS), err)
	}

	// (2) Giant cohort: 5,000 mocks sharing one key (> giantCohortThreshold=4096).
	const giantN = 5000
	giantMocks := make([]*models.Mock, giantN)
	for i := 0; i < giantN; i++ {
		giantMocks[i] = makeTestWindowMock(fmt.Sprintf("g-%05d", i), testWindowKind, base.Add(time.Duration(i)*time.Millisecond), map[string]string{
			"wkey": "giant-hot-key",
		})
	}
	giantDisk := newTestWindowDisk(t, giantMocks)
	giantWin, err := NewUnfilteredWindow(giantDisk, 128<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow(giant): %v", err)
	}
	giantMM := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	giantMM.SetUnfilteredWindow(giantWin)
	giantMM.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))

	beforeRes := giantWin.Stats().ResidentMocks
	if err := integrations.EnsureWindowCohort(giantMM, testWindowKind, "giant-hot-key"); err != nil {
		t.Fatalf("EnsureWindowCohort(giant): %v", err)
	}
	afterRes := giantWin.Stats().ResidentMocks
	if afterRes-beforeRes > 0 {
		t.Fatalf("giant cohort bulk-inserted %d mocks into resident tree; requires transient streaming", afterRes-beforeRes)
	}
	var streamed int
	var target *models.Mock
	if err := integrations.StreamWindowOffHeapCohort(giantMM, testWindowKind, []string{"giant-hot-key"}, 512, func(chunk []*models.Mock) bool {
		streamed += len(chunk)
		for _, mk := range chunk {
			if mk.Name == "g-04999" {
				target = mk
				return false
			}
		}
		return true
	}); err != nil {
		t.Fatalf("StreamWindowOffHeapCohort: %v", err)
	}
	if target == nil || streamed == 0 {
		t.Fatalf("failed to find g-04999 in streamed giant cohort (streamed=%d)", streamed)
	}
	if err := integrations.AdmitWindowMock(giantMM, target); err != nil {
		t.Fatalf("AdmitWindowMock: %v", err)
	}
	if giantWin.Stats().ResidentMocks != beforeRes+1 {
		t.Fatalf("AdmitWindowMock should admit ONLY the 1 served member: before=%d after=%d", beforeRes, giantWin.Stats().ResidentMocks)
	}

	// (3) shrinkPending flag executed at boundary under idle in-flight guard.
	prevLim := debug.SetMemoryLimit(-1)
	defer debug.SetMemoryLimit(prevLim)
	giantWin.shrinkPending.Store(true)
	giantMM.SetFilteredMocksWithMappingWindow(nil, nil, base.Add(2*time.Second), base.Add(3*time.Second))
	if giantWin.Stats().BoundaryShrinks < 1 {
		t.Fatalf("expected shrinkPending to trigger boundary shrink under idle in-flight guard")
	}
	_ = context.Background()
}

// TestUnfilteredWindow_RecordedBeforeTieOrder_StatedKinds_And_UndatedPinned verifies:
//   - RangeRecordedBefore / rangeRecordedInOrder visit off-heap unfiltered
//     mocks in exact (reqTsNano, off) tie order;
//   - StatedKinds: StatesLifetimes(kind) stays true even when the only
//     lifetime-stating mock is off-heap;
//   - Undated/odd-timestamp mocks stay permanently pinned resident.
func TestUnfilteredWindow_RecordedBeforeTieOrder_StatedKinds_And_UndatedPinned(t *testing.T) {
	registerTestWindowExtractor(t)
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	mocks := make([]*models.Mock, 0, 150)
	// Undated mock (ReqTimestampMock == zero) -> MUST be pinned.
	undated := makeTestWindowMock("undated-pin", testWindowKind, time.Time{}, map[string]string{"wkey": "und"})
	mocks = append(mocks, undated)

	// Two mocks with IDENTICAL reqTsNano at t=base+100s (off-heap under tiny budget)
	// to verify (reqTsNano, off) tie order.
	for i := 0; i < 140; i++ {
		ts := base.Add(time.Duration(i) * time.Second)
		if i == 101 {
			ts = base.Add(100 * time.Second) // exact tie with i=100!
		}
		m := makeTestWindowMock(fmt.Sprintf("rb-%04d", i), testWindowKind, ts, map[string]string{"wkey": fmt.Sprintf("rbk-%d", i)})
		if i == 135 {
			// Off-heap HTTP mock that states its lifetime (lifetime: perTest).
			m.Kind = models.HTTP
			m.Spec.HTTPReq = &models.HTTPReq{Method: models.Method("GET"), URL: "http://api.internal/v1/stated"}
			m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		}
		mocks = append(mocks, m)
	}
	disk := newTestWindowDisk(t, mocks)
	win, err := NewUnfilteredWindow(disk, 32<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetUnfilteredWindow(win)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.SetFilteredMocksWithMappingWindow(nil, nil, base, base.Add(2*time.Second))

	// (1) Undated mock must be pinned resident.
	win.mu.Lock()
	_, hasUndated := win.residentByName["undated-pin"]
	_, has135 := win.residentByName["rb-0135"]
	win.mu.Unlock()
	if !hasUndated {
		t.Fatalf("undated mock was not pinned resident")
	}
	if has135 {
		t.Fatalf("precondition failed: rb-0135 should be off-heap")
	}

	// (2) StatedKinds must reflect off-heap rb-0135 (models.HTTP)!
	if !mm.StatesLifetimes(models.HTTP) {
		t.Fatalf("StatesLifetimes(HTTP) = false, want true from off-heap DiskMocks.StatedKinds()")
	}

	// (3) rangeRecordedInOrder up to base+100s must visit rb-0100 BEFORE rb-0101!
	var tieOrder []string
	if err := mm.rangeRecordedInOrder(base.Add(100*time.Second), func(mk *models.Mock) bool {
		if mk.Name == "rb-0100" || mk.Name == "rb-0101" {
			tieOrder = append(tieOrder, mk.Name)
		}
		return true
	}); err != nil {
		t.Fatalf("rangeRecordedInOrder: %v", err)
	}
	if len(tieOrder) != 2 || tieOrder[0] != "rb-0100" || tieOrder[1] != "rb-0101" {
		t.Fatalf("rangeRecordedInOrder tie order = %v, want [rb-0100 rb-0101]", tieOrder)
	}
}

// TestUnfilteredWindow_LoadGenRefresh_RearmPinnedKinds_And_DeferredOverlay verifies:
//   - Installing a brand-new UnfilteredWindow mid-set (LoadGen refresh) replaces
//     m.unfiltered cleanly with zero orphaned mocks from win1;
//   - PinKind(kind) followed by RearmAppStart preserves ALL mocks of the pinned
//     kind instead of dropping non-band entries;
//   - Boundary slide while inFlight > 0 defers memory eviction while still
//     clearing the dirty overlay and restoring clean pre-mutation state.
func TestUnfilteredWindow_LoadGenRefresh_RearmPinnedKinds_And_DeferredOverlay(t *testing.T) {
	registerTestWindowExtractor(t)
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	// (1) LoadGen refresh mid-set: win1 has old-0000..old-0199, win2 has new-0000..new-0199.
	oldMocks := make([]*models.Mock, 200)
	newMocks := make([]*models.Mock, 200)
	for i := 0; i < 200; i++ {
		oldMocks[i] = makeTestWindowMock(fmt.Sprintf("old-%04d", i), testWindowKind, base.Add(time.Duration(i)*time.Second), map[string]string{"wkey": fmt.Sprintf("ok-%d", i)})
		newMocks[i] = makeTestWindowMock(fmt.Sprintf("new-%04d", i), testWindowKind, base.Add(time.Duration(i)*time.Second), map[string]string{"wkey": fmt.Sprintf("nk-%d", i)})
	}
	disk1 := newTestWindowDisk(t, oldMocks)
	disk2 := newTestWindowDisk(t, newMocks)
	win1, err := NewUnfilteredWindow(disk1, 32<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow(win1): %v", err)
	}
	win2, err := NewUnfilteredWindow(disk2, 32<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow(win2): %v", err)
	}
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetUnfilteredWindow(win1)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.SetFilteredMocksWithMappingWindow(nil, []string{"old-0005"}, base.Add(5*time.Second), base.Add(6*time.Second))

	// Swap in brand-new win2 mid-set on a non-BaseTime test (simulating LoadGen bump).
	mm.SetUnfilteredWindow(win2)
	mm.SetFilteredMocksWithMappingWindow(nil, []string{"new-0150"}, base.Add(150*time.Second), base.Add(151*time.Second))

	sess, _ := mm.GetSessionMocks()
	foundNew150 := false
	for _, mk := range sess {
		if strings.HasPrefix(mk.Name, "old-") {
			t.Fatalf("LoadGen refresh leaked orphaned win1 mock %s in m.unfiltered", mk.Name)
		}
		if mk.Name == "new-0150" {
			foundNew150 = true
		}
	}
	if !foundNew150 {
		t.Fatalf("LoadGen refresh did not stage mapped mock new-0150 from win2")
	}

	// (2) PinKind + RearmAppStart (while appStart is armed before test 1) must
	// keep ALL 200 mocks of testWindowKind resident!
	winPin, err := NewUnfilteredWindow(disk2, 32<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow(winPin): %v", err)
	}
	mmPin := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mmPin.SetUnfilteredWindow(winPin)
	mmPin.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	if winPin.Stats().ResidentMocks >= 200 {
		t.Fatalf("precondition failed: expected bounded initial residency < 200, got %d", winPin.Stats().ResidentMocks)
	}
	if err := integrations.PinWindowKind(mmPin, testWindowKind, "urlNoise"); err != nil {
		t.Fatalf("PinWindowKind: %v", err)
	}
	if winPin.Stats().ResidentMocks != 200 {
		t.Fatalf("after PinWindowKind, ResidentMocks = %d, want 200", winPin.Stats().ResidentMocks)
	}
	if err := mmPin.RearmAppStart(); err != nil {
		t.Fatalf("RearmAppStart: %v", err)
	}
	if winPin.Stats().ResidentMocks != 200 {
		t.Fatalf("RearmAppStart dropped dynamically pinned kind mocks: ResidentMocks = %d, want 200", winPin.Stats().ResidentMocks)
	}

	// (3) Boundary slide while inFlight > 0 defers memory eviction ONLY
	// while still clearing the dirty overlay and restoring clean pre-mutation state.
	win3, _ := NewUnfilteredWindow(disk2, 32<<10, nil, zap.NewNop())
	mm3 := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm3.SetUnfilteredWindow(win3)
	mm3.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm3.SetFilteredMocksWithMappingWindow(nil, []string{"new-0000"}, base, base.Add(2*time.Second))

	all3, _ := mm3.GetSessionMocks()
	var target *models.Mock
	for _, mk := range all3 {
		if mk.Name == "new-0000" {
			target = mk
			break
		}
	}
	if target == nil {
		t.Fatalf("new-0000 not resident")
	}
	mutated := target.ShallowCopy()
	mutated.Spec.Metadata = map[string]string{"wkey": "nk-0", "mutated": "yes"}
	mm3.UpdateUnFilteredMock(target, mutated)

	endCall := integrations.BeginWindowCall(mm3)
	mm3.SetFilteredMocksWithMappingWindow(nil, []string{"new-0000"}, base.Add(1*time.Second), base.Add(3*time.Second))
	if win3.Stats().EvictionDeferred == 0 {
		t.Fatalf("expected boundary slide while inFlight > 0 to defer memory eviction")
	}
	win3.mu.Lock()
	_, stillInOverlay := win3.overlay["new-0000"]
	win3.mu.Unlock()
	if stillInOverlay {
		t.Fatalf("boundary slide while inFlight > 0 must still clear dirty overlay")
	}
	restoredAll, _ := mm3.GetSessionMocks()
	for _, mk := range restoredAll {
		if mk.Name == "new-0000" && mk.Spec.Metadata["mutated"] == "yes" {
			t.Fatalf("boundary slide while inFlight > 0 leaked dirty mutated mock into next test")
		}
	}
	endCall()

	// Next idle boundary proceeds with eviction normally.
	mm3.SetFilteredMocksWithMappingWindow(nil, []string{"new-0000"}, base.Add(2*time.Second), base.Add(4*time.Second))
	win3.mu.Lock()
	_, afterIdle := win3.overlay["new-0000"]
	win3.mu.Unlock()
	if afterIdle {
		t.Fatalf("idle boundary left stale overlay entry")
	}
}

// TestUnfilteredWindow_OutsideState_ResTimestampAndStaleWindowRefusal
// verifies BOTH real KEPLOY_PROVEN="" and KEPLOY_PROVEN=1:
//  1. resolveOutsideStaged decodes the authoritative disk record so a caller
//     mock with a mismatched ResTimestampMock is refused by consumeOutside
//     and consumeBetween (never poisoning st.admitted);
//  2. An explicit non-windowed SetMocksWithWindow detaches the prior epoch's
//     UnfilteredWindow so replaced-epoch off-heap mocks are refused.
func TestUnfilteredWindow_OutsideState_ResTimestampAndStaleWindowRefusal(t *testing.T) {
	registerTestWindowExtractor(t)
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			if got := provenswitch.On(); got != (proven == "1") {
				t.Fatalf("provenswitch.On()=%v, want %v", got, proven == "1")
			}

			mocks := make([]*models.Mock, 150)
			for i := 0; i < 150; i++ {
				mocks[i] = makeTestWindowMock(fmt.Sprintf("outs-%04d", i), testWindowKind, base.Add(time.Duration(i)*time.Second), map[string]string{
					"wkey": fmt.Sprintf("outsk-%d", i),
				})
			}
			disk := newTestWindowDisk(t, mocks)
			win, err := NewUnfilteredWindow(disk, 32<<10, nil, zap.NewNop())
			if err != nil {
				t.Fatalf("NewUnfilteredWindow: %v", err)
			}
			mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			defer mm.Close()
			mm.SetUnfilteredWindow(win)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
			mm.SetFilteredMocksWithMappingWindow(nil, nil, base, base.Add(2*time.Second))
			mm.prepareOutside()

			// (1) Mismatched ResTimestampMock on off-heap mock outs-0149 MUST be refused!
			bad := mocks[149].DeepCopy()
			bad.TestModeInfo.ID = 149
			bad.Spec.ResTimestampMock = bad.Spec.ResTimestampMock.Add(42 * time.Second)
			if v := mm.consumeOutside(bad, true); v != exactRefused {
				t.Fatalf("consumeOutside accepted mismatched ResTimestampMock: got %v, want exactRefused", v)
			}
			if v, _ := mm.consumeBetween(bad); v != exactRefused {
				t.Fatalf("consumeBetween accepted mismatched ResTimestampMock: got %v, want exactRefused", v)
			}

			// Exact matching off-heap mock outs-0149 MUST still be accepted (st.admitted not poisoned)!
			good := mocks[149].DeepCopy()
			good.TestModeInfo.ID = 149
			if v := mm.consumeOutside(good, true); v != exactServed {
				t.Fatalf("consumeOutside refused valid off-heap mock after bad probe: got %v, want exactServed", v)
			}

			// (2) Explicit non-windowed SetMocksWithWindow MUST detach prior epoch's UnfilteredWindow!
			replacement := makeTestWindowMock("explicit-ep2", testWindowKind, base.Add(500*time.Second), nil)
			mm.SetMocksWithWindow(nil, []*models.Mock{replacement}, models.BaseTime, base.Add(2*time.Hour))
			mm.prepareOutside()
			staleOff := mocks[148].DeepCopy()
			staleOff.TestModeInfo.ID = 148
			if v := mm.consumeOutside(staleOff, true); v != exactRefused {
				t.Fatalf("consumeOutside accepted stale-window off-heap mock after explicit SetMocksWithWindow: got %v, want exactRefused", v)
			}
		})
	}
}

// TestUnfilteredWindow_DNSOrderAndFailClosedSERVFAIL verifies both:
// (1) DNS admission & restore preserve canonical (SortOrder, ID) order in
// statelessUnfiltered[models.DNS], and (2) an unreadable spill store returns
// an error from GetStatelessMocksWithErr and SERVFAIL from DNS resolution
// instead of failing open to the live resolver.
func TestUnfilteredWindow_DNSOrderAndFailClosedSERVFAIL(t *testing.T) {
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	var mocks []*models.Mock
	for j := 0; j < 6; j++ {
		ts := base.Add(time.Duration(j) * 20 * time.Second)
		if j >= 2 {
			// Place 200 padding mocks between dns-ord-01 and dns-ord-02 so sliding onto
			// dns-ord-02 genuinely evicts dns-ord-00 and dns-ord-01 off-heap.
			ts = base.Add(10*time.Minute + time.Duration(j-2)*20*time.Second)
		}
		mocks = append(mocks, &models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("dns-ord-%02d", j),
			Kind:    models.DNS,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				DNSReq:           &models.DNSReq{Name: "ordered.rv.local.", Qtype: dns.TypeA},
				DNSResp:          &models.DNSResp{Rcode: dns.RcodeSuccess, Answers: []string{fmt.Sprintf("ordered.rv.local. 60 IN A 10.0.0.%d", j+1)}},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		})
	}
	for j := 0; j < 200; j++ {
		mocks = append(mocks, makeTestWindowMock(fmt.Sprintf("dns-mid-%03d", j), models.DNS, base.Add(time.Minute+time.Duration(j)*time.Second), nil))
		mocks[len(mocks)-1].Spec.DNSReq = &models.DNSReq{Name: fmt.Sprintf("mid-%03d.rv.local.", j), Qtype: dns.TypeA}
		mocks[len(mocks)-1].Spec.DNSResp = &models.DNSResp{Rcode: dns.RcodeSuccess}
	}
	for j := 0; j < 200; j++ {
		mocks = append(mocks, makeTestWindowMock(fmt.Sprintf("dns-pad-%03d", j), models.DNS, base.Add(time.Hour+time.Duration(j)*time.Second), nil))
		mocks[len(mocks)-1].Spec.DNSReq = &models.DNSReq{Name: fmt.Sprintf("pad-%03d.rv.local.", j), Qtype: dns.TypeA}
		mocks[len(mocks)-1].Spec.DNSResp = &models.DNSResp{Rcode: dns.RcodeSuccess}
	}

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 8<<10)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	disk.SetIndexBudget(4 << 20)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range mocks {
		if err := disk.Add(m.DeepCopy()); err != nil {
			t.Fatalf("disk.Add: %v", err)
		}
	}
	disk.Finalize()

	win, err := NewUnfilteredWindow(disk, 8<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	defer mm.Close()
	mm.SetUnfilteredWindow(win)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(3*time.Hour))
	// Slide window onto dns-ord-02 (base+10m), so dns-ord-00 & dns-ord-01 are
	// off-heap while dns-ord-02 is resident; admitting ordered.rv.local. MUST
	// insert dns-ord-00 and dns-ord-01 AHEAD of dns-ord-02!
	mm.SetFilteredMocksWithMappingWindow(nil, nil, base.Add(10*time.Minute), base.Add(10*time.Minute+2*time.Second))
	win.mu.Lock()
	_, has0 := win.residentByName["dns-ord-00"]
	_, has2 := win.residentByName["dns-ord-02"]
	win.mu.Unlock()
	if has0 || !has2 {
		t.Fatalf("setup invariant failed: want dns-ord-00 off-heap and dns-ord-02 resident, got has0=%v has2=%v", has0, has2)
	}

	_, gotU, err := mm.GetStatelessMocksWithErr(models.DNS, "ordered.rv.local.")
	if err != nil {
		t.Fatalf("GetStatelessMocksWithErr readable store: %v", err)
	}
	if len(gotU) != 6 {
		t.Fatalf("expected 6 DNS mocks, got %d", len(gotU))
	}
	for i, m := range gotU {
		want := fmt.Sprintf("dns-ord-%02d", i)
		if m.Name != want {
			t.Fatalf("DNS order mismatch at index %d: got %s, want %s", i, m.Name, want)
		}
	}

	// Now slide far away to evict ordered.rv.local., close the spill store,
	// and verify both GetStatelessMocksWithErr AND Proxy.resolveUncachedDNSResponse
	// fail closed (error + RcodeServerFailure, never falling through).
	mm.SetFilteredMocksWithMappingWindow(nil, nil, base.Add(time.Hour+100*time.Second), base.Add(time.Hour+102*time.Second))
	_ = disk.Close()

	_, _, err = mm.GetStatelessMocksWithErr(models.DNS, "ordered.rv.local.")
	if err == nil {
		t.Fatal("fail-closed violation: GetStatelessMocksWithErr returned nil error on closed spill store")
	}

	p := &Proxy{logger: zap.NewNop(), mockManager: mm, errChannel: make(chan error, 4)}
	q := dns.Question{Name: "ordered.rv.local.", Qtype: dns.TypeA, Qclass: dns.ClassINET}
	entry := p.resolveUncachedDNSResponse(q, models.MODE_TEST, true, base, nil)
	if entry.Msg == nil || entry.Rcode != dns.RcodeServerFailure {
		rcode := -1
		if entry.Msg != nil {
			rcode = entry.Rcode
		}
		t.Fatalf("fail-closed violation: resolveUncachedDNSResponse returned rcode=%d, want SERVFAIL (%d)", rcode, dns.RcodeServerFailure)
	}
	select {
	case repErr := <-p.errChannel:
		if !strings.Contains(repErr.Error(), "keploy internal DNS mock window lookup error") {
			t.Fatalf("DNS internal error report mismatch: got %q", repErr.Error())
		}
	default:
		t.Fatal("expected DNS store read failure to surface an internal error report on errChannel")
	}
}

// TestWindowIndex_BatchInsertRemoveParity verifies that O(n + k log k)
// insertBatch and O(n) removeBatch keep windowIndex identical to a fresh build.
func TestWindowIndex_BatchInsertRemoveParity(t *testing.T) {
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	db := NewTreeDb(customComparator)
	initial := make([]treeBatchEntry, 0, 200)
	for i := 0; i < 200; i++ {
		ts := base.Add(time.Duration(i*10) * time.Millisecond)
		if i%25 == 0 {
			ts = time.Time{}
		}
		mk := makeTestWindowMock(fmt.Sprintf("wi-%04d", i), testWindowKind, ts, nil)
		mk.TestModeInfo = models.TestModeInfo{ID: i, SortOrder: int64(i + 1)}
		initial = append(initial, treeBatchEntry{key: mk.TestModeInfo, mk: mk})
	}
	db.insertBatchIncremental(initial)
	// Trigger windowIndex build.
	db.mu.Lock()
	db.win = db.buildWindowIndexLocked()
	db.mu.Unlock()

	// Remove 80 entries and insert 120 interleaved entries via batch APIs.
	drops := make([]models.TestModeInfo, 0, 80)
	for i := 0; i < 80; i++ {
		drops = append(drops, initial[i*2].key)
	}
	db.removeBatchIncremental(drops)

	adds := make([]treeBatchEntry, 0, 120)
	for i := 0; i < 120; i++ {
		id := 1000 + i
		ts := base.Add(time.Duration(i*15+5) * time.Millisecond)
		if i%20 == 0 {
			ts = time.Time{}
		}
		mk := makeTestWindowMock(fmt.Sprintf("wi-add-%04d", i), testWindowKind, ts, nil)
		mk.TestModeInfo = models.TestModeInfo{ID: id, SortOrder: int64(id + 1)}
		adds = append(adds, treeBatchEntry{key: mk.TestModeInfo, mk: mk})
	}
	db.insertBatchIncremental(adds)

	db.mu.Lock()
	gotIDs := db.win.idsIn(base.Add(100*time.Millisecond), base.Add(900*time.Millisecond))
	gotAllIDs := db.win.idsIn(base, base.Add(3*time.Second))
	fresh := db.buildWindowIndexLocked()
	wantIDs := fresh.idsIn(base.Add(100*time.Millisecond), base.Add(900*time.Millisecond))
	wantAllIDs := fresh.idsIn(base, base.Add(3*time.Second))
	datedEq := slices.Equal(db.win.dated, fresh.dated)
	undatedEq := slices.Equal(db.win.undated, fresh.undated)
	oddEq := slices.Equal(db.win.odd, fresh.odd)
	db.mu.Unlock()

	if fmt.Sprint(gotIDs) != fmt.Sprint(wantIDs) {
		t.Fatalf("windowIndex batch sub-range parity mismatch:\n got=%v\nwant=%v", gotIDs, wantIDs)
	}
	if fmt.Sprint(gotAllIDs) != fmt.Sprint(wantAllIDs) {
		t.Fatalf("windowIndex batch full-range parity mismatch:\n got=%v\nwant=%v", gotAllIDs, wantAllIDs)
	}
	if !datedEq || !undatedEq || !oddEq {
		t.Fatalf("windowIndex batch internal slice parity mismatch: datedEq=%v undatedEq=%v oddEq=%v", datedEq, undatedEq, oddEq)
	}
}

// TestUnfilteredWindow_TimestampMode_StampingOrderingAndRearmError verifies:
//   - Timestamp-mode staging (applyMapping=false) marks in-window, startup, and
//     untimed mocks IsFiltered=true and orders them ahead of out-of-window
//     IsFiltered=false mocks, matching FilterConfigMocksTierAwareNoDeepCopy for
//     both resident pinned kinds and on-demand admitted DNS mocks;
//   - Transitioning mapped -> timestamp -> timestamp -> mapped cleanly restamps
//     and reorders surviving resident mocks without LoadAll;
//   - RearmAppStart propagates windowed store errors instead of discarding them.
func TestUnfilteredWindow_TimestampMode_StampingOrderingAndRearmError(t *testing.T) {
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	first := base.Add(10 * time.Second)

	var mocks []*models.Mock
	for j := 0; j < 6; j++ {
		ts := first.Add(time.Duration(j) * 10 * time.Second)
		mocks = append(mocks, &models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("pin-pg-%02d", j),
			Kind:    models.PostgresV3,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		})
	}
	for j := 0; j < 4; j++ {
		ts := first.Add(time.Duration(j) * 10 * time.Second)
		mocks = append(mocks, &models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("ts-dns-%02d", j),
			Kind:    models.DNS,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				DNSReq:           &models.DNSReq{Name: "ts.local.", Qtype: dns.TypeA},
				DNSResp:          &models.DNSResp{Rcode: dns.RcodeSuccess, Answers: []string{fmt.Sprintf("ts.local. 60 IN A 10.1.0.%d", j+1)}},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		})
	}
	for j := 0; j < 200; j++ {
		ts := first.Add(2*time.Minute + time.Duration(j)*time.Second)
		mocks = append(mocks, &models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("pad-dns-%03d", j),
			Kind:    models.DNS,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				DNSReq:           &models.DNSReq{Name: fmt.Sprintf("pad-%d.local.", j), Qtype: dns.TypeA},
				DNSResp:          &models.DNSResp{Rcode: dns.RcodeSuccess},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		})
	}

	disk, err := NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatalf("NewDiskMocks: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(1 << 20)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range mocks {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	disk.Finalize()

	win, err := NewUnfilteredWindow(disk, 128<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SeedStartupCutoff(first)
	mm.SetUnfilteredWindow(win)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, first.Add(time.Hour))

	// 1. Mapped test: chronological order, only mapped entry has IsFiltered=true.
	mm.SetFilteredMocksWithMappingWindow(nil, []string{"pin-pg-03"}, first, first.Add(2*time.Second))
	pgs, err := mm.GetUnFilteredMocksByKind(models.PostgresV3)
	if err != nil || len(pgs) != 6 {
		t.Fatalf("mapped PostgresV3 len=%d err=%v", len(pgs), err)
	}
	if pgs[0].Name != "pin-pg-00" || pgs[0].TestModeInfo.IsFiltered || !pgs[3].TestModeInfo.IsFiltered {
		t.Fatalf("mapped order/stamping mismatch: head=%s:%v idx3=%s:%v",
			pgs[0].Name, pgs[0].TestModeInfo.IsFiltered, pgs[3].Name, pgs[3].TestModeInfo.IsFiltered)
	}

	// 2. Unmapped timestamp-mode test at [first+20s, first+22s]: pin-pg-02 and ts-dns-02
	// must get IsFiltered=true and sort first ahead of 00/01/03...
	t2Start := first.Add(20 * time.Second)
	t2End := t2Start.Add(2 * time.Second)
	if !mm.SetFilteredMocksWithWindow(nil, t2Start, t2End) {
		t.Fatal("SetFilteredMocksWithWindow failed")
	}
	pgs, err = mm.GetUnFilteredMocksByKind(models.PostgresV3)
	if err != nil || len(pgs) != 6 {
		t.Fatalf("timestamp PostgresV3 len=%d err=%v", len(pgs), err)
	}
	if pgs[0].Name != "pin-pg-02" || !pgs[0].TestModeInfo.IsFiltered || pgs[1].Name != "pin-pg-00" || pgs[1].TestModeInfo.IsFiltered {
		t.Fatalf("timestamp PostgresV3 mismatch: [0]=%s:%v [1]=%s:%v",
			pgs[0].Name, pgs[0].TestModeInfo.IsFiltered, pgs[1].Name, pgs[1].TestModeInfo.IsFiltered)
	}
	_, dnsUnf, err := mm.GetStatelessMocksWithErr(models.DNS, "ts.local.")
	if err != nil || len(dnsUnf) != 4 {
		t.Fatalf("timestamp DNS len=%d err=%v", len(dnsUnf), err)
	}
	if dnsUnf[0].Name != "ts-dns-02" || !dnsUnf[0].TestModeInfo.IsFiltered || dnsUnf[1].Name != "ts-dns-00" || dnsUnf[1].TestModeInfo.IsFiltered {
		t.Fatalf("timestamp DNS order/stamping mismatch: [0]=%s:%v [1]=%s:%v",
			dnsUnf[0].Name, dnsUnf[0].TestModeInfo.IsFiltered, dnsUnf[1].Name, dnsUnf[1].TestModeInfo.IsFiltered)
	}

	// 3. Transition back to mapped test: order returns to chronological.
	mm.SetFilteredMocksWithMappingWindow(nil, []string{"pin-pg-05"}, first.Add(30*time.Second), first.Add(32*time.Second))
	pgs, err = mm.GetUnFilteredMocksByKind(models.PostgresV3)
	if err != nil || len(pgs) != 6 {
		t.Fatalf("remapped PostgresV3 len=%d err=%v", len(pgs), err)
	}
	if pgs[0].Name != "pin-pg-00" || pgs[0].TestModeInfo.IsFiltered || !pgs[5].TestModeInfo.IsFiltered {
		t.Fatalf("remapped PostgresV3 mismatch: [0]=%s:%v [5]=%s:%v",
			pgs[0].Name, pgs[0].TestModeInfo.IsFiltered, pgs[5].Name, pgs[5].TestModeInfo.IsFiltered)
	}
	if disk.LoadAllCalls() != 0 {
		t.Fatalf("expected zero LoadAll calls across mapped/timestamp transitions, got %d", disk.LoadAllCalls())
	}

	// 4. Verify RearmAppStart propagates windowed staging errors rather than discarding them.
	mm2 := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm2.Close)
	mm2.ResetForReplaySession()
	mm2.ArmSetFence()
	win2, err := NewUnfilteredWindow(disk, 128<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow(2): %v", err)
	}
	mm2.SetUnfilteredWindow(win2)
	mm2.SetMocksWithWindow(nil, nil, models.BaseTime, first.Add(time.Hour))
	_ = disk.Close()
	if err := mm2.RearmAppStart(); err == nil {
		t.Fatal("expected RearmAppStart to return error when windowed spill store is closed, got nil")
	}
}

// TestUnfilteredWindow_TimestampEdgeCases_PinKindGiantDNSWalkAndAdmitPreSet
// verifies four timestamp-mode invariants under Pass-2 windowing:
//  1. PinKind records all kind globalIdxs in pinnedIdxs so mocks excluded during
//     a timestamp-mode test (e.g. Res < Req or stated per-test out-of-window) are
//     cleanly reloaded on subsequent mapped tests (both when PinKind ran before
//     and when PinKind ran during the timestamp test);
//  2. Giant DNS cohorts (>4096) in timestamp mode stream filtered-partition
//     mocks ahead of unfiltered-partition mocks before applying the per-qtype cap;
//  3. walkMergedUnfiltered (RangeStagedRecordings) in timestamp mode merges
//     off-heap filtered-partition entries ahead of unfiltered entries;
//  4. AdmitServedMock preserves meta.PreSetSortOrder across timestamp restamps.
func TestUnfilteredWindow_TimestampEdgeCases_PinKindGiantDNSWalkAndAdmitPreSet(t *testing.T) {
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	first := base.Add(10 * time.Second)

	// (1) PinKind across mapped -> timestamp -> mapped (and PinKind during timestamp).
	t.Run("PinKindReloadAfterTimestampExclusion", func(t *testing.T) {
		for _, pinDuringTS := range []bool{false, true} {
			var mocks []*models.Mock
			for j := 0; j < 200; j++ {
				ts := first.Add(time.Duration(j) * time.Second)
				mocks = append(mocks, &models.Mock{
					Version: models.GetVersion(),
					Name:    fmt.Sprintf("http-%03d", j),
					Kind:    models.HTTP,
					Spec: models.MockSpec{
						Metadata:         map[string]string{"type": "mocks"},
						HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://api.local/p/%d", j)},
						HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
						ReqTimestampMock: ts,
						ResTimestampMock: ts.Add(time.Millisecond),
					},
				})
			}
			// Skewed mock (Res < Req -> ruleAnsweredBeforeAsked -> excluded in timestamp mode).
			skewTs := first.Add(250 * time.Second)
			mocks = append(mocks, &models.Mock{
				Version: models.GetVersion(),
				Name:    "http-skew",
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks"},
					HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://api.local/skew"},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "skew"},
					ReqTimestampMock: skewTs,
					ResTimestampMock: skewTs.Add(-5 * time.Millisecond),
				},
			})
			// Stated per-test mock outside window -> ruleOutOfWindow -> excluded in timestamp mode.
			ptTs := first.Add(260 * time.Second)
			mocks = append(mocks, &models.Mock{
				Version: models.GetVersion(),
				Name:    "http-stated-pt",
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"type":                     "mocks",
						models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
					},
					HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://api.local/pt"},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "pt"},
					ReqTimestampMock: ptTs,
					ResTimestampMock: ptTs.Add(time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			})

			disk, err := NewDiskMocks(zap.NewNop())
			if err != nil {
				t.Fatalf("NewDiskMocks: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(1 << 20)
			disk.SetSortByReqTime()
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			for _, m := range mocks {
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add(%s): %v", m.Name, err)
				}
			}
			disk.Finalize()

			win, err := NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
			if err != nil {
				t.Fatalf("NewUnfilteredWindow: %v", err)
			}
			mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SeedStartupCutoff(first)
			mm.SetUnfilteredWindow(win)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, first.Add(time.Hour))

			// T0 mapped.
			mm.SetFilteredMocksWithMappingWindow(nil, []string{"http-000"}, first, first.Add(2*time.Second))
			if !pinDuringTS {
				if err := win.PinKind(mm, models.HTTP, "urlNoise"); err != nil {
					t.Fatalf("PinKind before ts: %v", err)
				}
			}
			// T1 unmapped timestamp mode (excludes http-skew and http-stated-pt).
			if !mm.SetFilteredMocksWithWindow(nil, first.Add(10*time.Second), first.Add(12*time.Second)) {
				t.Fatal("SetFilteredMocksWithWindow T1 failed")
			}
			if pinDuringTS {
				if err := win.PinKind(mm, models.HTTP, "urlNoise"); err != nil {
					t.Fatalf("PinKind during ts: %v", err)
				}
			}
			// T2 mapped: both http-skew and http-stated-pt MUST be reloaded!
			mm.SetFilteredMocksWithMappingWindow(nil, []string{"http-001"}, first.Add(20*time.Second), first.Add(22*time.Second))
			got, err := mm.GetUnFilteredMocksByKind(models.HTTP)
			if err != nil {
				t.Fatalf("GetUnFilteredMocksByKind: %v", err)
			}
			hasSkew, hasPT := false, false
			for _, m := range got {
				if m.Name == "http-skew" {
					hasSkew = true
				}
				if m.Name == "http-stated-pt" {
					hasPT = true
				}
			}
			if !hasSkew || !hasPT {
				t.Fatalf("pinDuringTS=%v: missing reloaded pinned mocks after timestamp exclusion: skew=%v pt=%v", pinDuringTS, hasSkew, hasPT)
			}
		}
	})

	// (2) Giant DNS (>4096) in timestamp mode puts off-heap untimed (filtered-partition) mock first.
	t.Run("GiantDNSTimestampOrder", func(t *testing.T) {
		const total = 4200
		disk, err := NewDiskMocks(zap.NewNop())
		if err != nil {
			t.Fatalf("NewDiskMocks: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(4 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		for j := 0; j < total; j++ {
			ts := first.Add(time.Duration(j) * 10 * time.Second)
			resTs := ts.Add(time.Millisecond)
			name := fmt.Sprintf("dns-%04d", j)
			if j == total-1 {
				name = fmt.Sprintf("dns-%04d-untimed", j)
				resTs = time.Time{} // half-timed -> ruleUntimed -> filteredPartition=true
			}
			if err := disk.Add(&models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.DNS,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks"},
					DNSReq:           &models.DNSReq{Name: "giant-ts.local.", Qtype: dns.TypeA},
					DNSResp:          &models.DNSResp{Rcode: dns.RcodeSuccess, Answers: []string{"giant-ts.local. 60 IN A 10.2.0.1"}},
					ReqTimestampMock: ts,
					ResTimestampMock: resTs,
				},
			}); err != nil {
				t.Fatalf("disk.Add(%d): %v", j, err)
			}
		}
		disk.Finalize()

		win, err := NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
		if err != nil {
			t.Fatalf("NewUnfilteredWindow: %v", err)
		}
		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SeedStartupCutoff(first)
		mm.SetUnfilteredWindow(win)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, first.Add(14*time.Hour))
		// Place the unmapped test window in the gap [first+3s, first+5s] between
		// j=0 and j=1 so no timed mock is in-window and dns-4199-untimed is off-heap.
		if !mm.SetFilteredMocksWithWindow(nil, first.Add(3*time.Second), first.Add(5*time.Second)) {
			t.Fatal("SetFilteredMocksWithWindow failed")
		}
		_, unf, err := mm.GetStatelessMocksWithErr(models.DNS, "giant-ts.local.")
		if err != nil {
			t.Fatalf("GetStatelessMocksWithErr: %v", err)
		}
		if len(unf) == 0 || unf[0].Name != "dns-4199-untimed" || !unf[0].TestModeInfo.IsFiltered {
			head := "<empty>"
			if len(unf) > 0 {
				head = fmt.Sprintf("%s(flt=%v)", unf[0].Name, unf[0].TestModeInfo.IsFiltered)
			}
			t.Fatalf("giant DNS timestamp head = %s, want dns-4199-untimed(flt=true)", head)
		}
	})

	// (3) walkMergedUnfiltered (RangeStagedRecordings) in timestamp mode visits
	// off-heap filtered-partition mock ahead of earlier unfiltered mock.
	t.Run("WalkMergedUnfilteredTimestampOrder", func(t *testing.T) {
		disk, err := NewDiskMocks(zap.NewNop())
		if err != nil {
			t.Fatalf("NewDiskMocks: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(1 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		for j := 0; j < 250; j++ {
			ts := first.Add(time.Duration(j) * time.Second)
			resTs := ts.Add(time.Millisecond)
			name := fmt.Sprintf("h-%03d", j)
			if j == 200 {
				name = "h-200-untimed"
				resTs = time.Time{} // half-timed -> filteredPartition=true, off-heap when window is at +10s
			}
			if err := disk.Add(&models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks"},
					HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://api.local/w/%d", j)},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: strings.Repeat("x", 2048)},
					ReqTimestampMock: ts,
					ResTimestampMock: resTs,
				},
			}); err != nil {
				t.Fatalf("disk.Add(%d): %v", j, err)
			}
		}
		disk.Finalize()

		win, err := NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
		if err != nil {
			t.Fatalf("NewUnfilteredWindow: %v", err)
		}
		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SeedStartupCutoff(first)
		mm.SetUnfilteredWindow(win)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, first.Add(time.Hour))
		if !mm.SetFilteredMocksWithWindow(nil, first.Add(10*time.Second), first.Add(12*time.Second)) {
			t.Fatal("SetFilteredMocksWithWindow failed")
		}
		// Pick the first mock from {h-000, h-200-untimed} visited by RangeStagedRecordings.
		firstSeen := ""
		if err := mm.RangeStagedRecordings(models.HTTP, nil, func(mk *models.Mock) bool {
			if mk.Name == "h-000" || mk.Name == "h-200-untimed" {
				firstSeen = mk.Name
				return false
			}
			return true
		}); err != nil {
			t.Fatalf("RangeStagedRecordings: %v", err)
		}
		if firstSeen != "h-200-untimed" {
			t.Fatalf("RangeStagedRecordings firstSeen = %q, want h-200-untimed", firstSeen)
		}
	})

	// (4) AdmitServedMock preserves meta.PreSetSortOrder across timestamp restamps.
	t.Run("AdmitServedMockPreservesPreSetSortOrder", func(t *testing.T) {
		disk, err := NewDiskMocks(zap.NewNop())
		if err != nil {
			t.Fatalf("NewDiskMocks: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(1 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		for j := 0; j < 200; j++ {
			ts := first.Add(time.Duration(j) * time.Second)
			mk := &models.Mock{
				Version: models.GetVersion(),
				Name:    fmt.Sprintf("ps-%03d", j),
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks"},
					HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://api.local/ps/%d", j)},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: strings.Repeat("y", 2048)},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
				},
			}
			if j == 199 {
				mk.TestModeInfo.SortOrder = 777777
			}
			if err := disk.Add(mk); err != nil {
				t.Fatalf("disk.Add(%d): %v", j, err)
			}
		}
		disk.Finalize()

		win, err := NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
		if err != nil {
			t.Fatalf("NewUnfilteredWindow: %v", err)
		}
		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SeedStartupCutoff(first)
		mm.SetUnfilteredWindow(win)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, first.Add(time.Hour))
		mm.SetFilteredMocksWithMappingWindow(nil, []string{"ps-000"}, first, first.Add(2*time.Second))

		// Admit off-heap ps-199 via AdmitServedMock, then transition to timestamp mode
		// whose window contains ps-199; pre-set SortOrder 777777 MUST be preserved!
		loaded, err := disk.LoadGlobalIdxsWithIdx([]uint32{199})
		if err != nil || len(loaded) != 1 {
			t.Fatalf("LoadGlobalIdxsWithIdx(199): len=%d err=%v", len(loaded), err)
		}
		served := loaded[0].Mock
		served.TestModeInfo.ID = 199
		if err := win.AdmitServedMock(mm, served); err != nil {
			t.Fatalf("AdmitServedMock: %v", err)
		}
		if !mm.SetFilteredMocksWithWindow(nil, first.Add(198*time.Second), first.Add(200*time.Second)) {
			t.Fatal("SetFilteredMocksWithWindow failed")
		}
		got, err := mm.GetUnFilteredMocksByKind(models.HTTP)
		if err != nil {
			t.Fatalf("GetUnFilteredMocksByKind: %v", err)
		}
		found := false
		for _, m := range got {
			if m.Name == "ps-199" {
				found = true
				if m.TestModeInfo.SortOrder != 777777 {
					t.Fatalf("ps-199 SortOrder after timestamp restamp = %d, want 777777", m.TestModeInfo.SortOrder)
				}
			}
		}
		if !found {
			t.Fatal("ps-199 not found in unfiltered mocks after AdmitServedMock + timestamp slide")
		}
	})
}

func TestUnfilteredWindow_TimestampLifetimeRestoreAndStrictFlag(t *testing.T) {
	first := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("LifetimeRestoredOnTimestampToMappedSlide", func(t *testing.T) {
		disk, err := NewDiskMocks(zap.NewNop())
		if err != nil {
			t.Fatalf("NewDiskMocks: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(64 << 20)
		disk.SetSortByReqTime()

		// Underived type:config mock starts with LifetimePerTest on disk;
		// timestamp mode stamps LifetimeSession (ruleTaggedConfig). Sliding to
		// mapped mode must restore its original LifetimePerTest rather than
		// leaking the rewritten Lifetime.
		taggedCfg := &models.Mock{
			Name: "cfg-orig-pt",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "config"},
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://svc/cfg"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
				ReqTimestampMock: first.Add(10 * time.Second),
				ResTimestampMock: first.Add(11 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
		if err := disk.Add(taggedCfg); err != nil {
			t.Fatalf("disk.Add(taggedCfg): %v", err)
		}
		// Add filler so window engages cleanly.
		for i := 0; i < 10; i++ {
			ts := first.Add(time.Duration(20+i) * time.Second)
			if err := disk.Add(&models.Mock{
				Name: fmt.Sprintf("fill-%02d", i),
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://svc/f/%d", i)},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(100 * time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
			}); err != nil {
				t.Fatalf("disk.Add(fill): %v", err)
			}
		}

		win, err := NewUnfilteredWindow(disk, 256<<10, nil, zap.NewNop())
		if err != nil {
			t.Fatalf("NewUnfilteredWindow: %v", err)
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetUnfilteredWindow(win)

		// Timestamp-mode test: cfg-orig-pt must be stamped LifetimeSession.
		mm.SetMocksWithWindow(nil, nil, first.Add(5*time.Second), first.Add(15*time.Second))
		gotTS, err := mm.GetUnFilteredMocks()
		if err != nil {
			t.Fatalf("GetUnFilteredMocks (timestamp): %v", err)
		}
		found := false
		for _, m := range gotTS {
			if m.Name == "cfg-orig-pt" {
				found = true
				if m.TestModeInfo.Lifetime != models.LifetimeSession || m.TestModeInfo.IsFiltered {
					t.Fatalf("timestamp mode: got Lifetime=%v IsFiltered=%v, want Session/false",
						m.TestModeInfo.Lifetime, m.TestModeInfo.IsFiltered)
				}
			}
		}
		if !found {
			t.Fatal("cfg-orig-pt missing in timestamp mode")
		}

		// Slide to mapped mode: original LifetimePerTest must be restored.
		mm.SetFilteredMocksWithMappingWindow(nil, []string{"cfg-orig-pt"}, first.Add(5*time.Second), first.Add(15*time.Second))
		gotMap, err := mm.GetUnFilteredMocks()
		if err != nil {
			t.Fatalf("GetUnFilteredMocks (mapped): %v", err)
		}
		found = false
		for _, m := range gotMap {
			if m.Name == "cfg-orig-pt" {
				found = true
				if m.TestModeInfo.Lifetime != models.LifetimePerTest || !m.TestModeInfo.IsFiltered {
					t.Fatalf("mapped mode after timestamp: got Lifetime=%v IsFiltered=%v, want PerTest/true",
						m.TestModeInfo.Lifetime, m.TestModeInfo.IsFiltered)
				}
			}
		}
		if !found {
			t.Fatal("cfg-orig-pt missing after slide to mapped mode")
		}
	})

	t.Run("SetTimestampStrictControlsOutOfWindowUnstatedMock", func(t *testing.T) {
		disk, err := NewDiskMocks(zap.NewNop())
		if err != nil {
			t.Fatalf("NewDiskMocks: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(64 << 20)
		disk.SetSortByReqTime()

		// Unstated per-test mock recorded outside [first+10s, first+20s].
		outMock := &models.Mock{
			Name: "unstated-out",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://svc/out"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
				ReqTimestampMock: first.Add(50 * time.Second),
				ResTimestampMock: first.Add(51 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
		if err := disk.Add(outMock); err != nil {
			t.Fatalf("disk.Add: %v", err)
		}

		win, err := NewUnfilteredWindow(disk, 256<<10, nil, zap.NewNop())
		if err != nil {
			t.Fatalf("NewUnfilteredWindow: %v", err)
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetUnfilteredWindow(win)

		// Lax (tsStrict=false): unstated out-of-window mock is promoted (included, IsFiltered=false).
		win.SetTimestampStrict(false)
		mm.SetMocksWithWindow(nil, nil, first.Add(10*time.Second), first.Add(20*time.Second))
		gotLax, err := mm.GetUnFilteredMocks()
		if err != nil {
			t.Fatalf("GetUnFilteredMocks (lax): %v", err)
		}
		hasOut := false
		for _, m := range gotLax {
			if m.Name == "unstated-out" {
				hasOut = true
			}
		}
		if !hasOut {
			t.Fatal("tsStrict=false: expected unstated-out promoted into unfiltered mocks")
		}

		// Flip to strict (tsStrict=true) on the SAME window bounds: must trigger
		// restamp and drop unstated-out (ruleOutOfWindow).
		win.SetTimestampStrict(true)
		mm.SetMocksWithWindow(nil, nil, first.Add(10*time.Second), first.Add(20*time.Second))
		gotStrict, err := mm.GetUnFilteredMocks()
		if err != nil {
			t.Fatalf("GetUnFilteredMocks (strict): %v", err)
		}
		for _, m := range gotStrict {
			if m.Name == "unstated-out" {
				t.Fatal("tsStrict=true: expected unstated-out dropped by ruleOutOfWindow")
			}
		}
	})

	// Covers the giant-cohort AdmitServedMock path: an off-heap mock whose
	// raw disk Lifetime is LifetimePerTest is admitted with a timestamp-stamped
	// LifetimeSession copy; sliding to mapped mode must restore LifetimePerTest
	// directly from compactEntry metadata without leaking LifetimeSession.
	t.Run("AdmitServedMockRestoresOriginalLifetimeOnTimestampToMappedSlide", func(t *testing.T) {
		registerTestWindowExtractor(t)
		disk, err := NewDiskMocks(zap.NewNop())
		if err != nil {
			t.Fatalf("NewDiskMocks: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(64 << 20)
		disk.SetSortByReqTime()

		// Add off-heap (evictable, non-pinned, out-of-band) mocks whose
		// original on-disk Lifetime is LifetimePerTest.
		for i := 0; i < 40; i++ {
			ts := first.Add(time.Duration(i*10) * time.Second)
			if err := disk.Add(&models.Mock{
				Name: fmt.Sprintf("admit-lt-%02d", i),
				Kind: testWindowKind,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"wkey": fmt.Sprintf("admit-%02d", i)},
					HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://svc/admit/%d", i), Body: strings.Repeat("x", 4096)},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: strings.Repeat("y", 4096)},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(100 * time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			}); err != nil {
				t.Fatalf("disk.Add(%d): %v", i, err)
			}
		}

		// Tight budget so far-future mock admit-lt-39 stays off-heap initially.
		win, err := NewUnfilteredWindow(disk, 32<<10, nil, zap.NewNop())
		if err != nil {
			t.Fatalf("NewUnfilteredWindow: %v", err)
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetUnfilteredWindow(win)

		// Stage timestamp-mode window around t=0..5s so admit-lt-39 (t=390s) is off-heap.
		mm.SetMocksWithWindow(nil, nil, first, first.Add(5*time.Second))
		if _, isRes := win.resident[39]; isRes {
			t.Fatal("precondition failed: admit-lt-39 unexpectedly resident before AdmitServedMock")
		}

		// Simulate a giant-cohort streamed mock whose Lifetime was rewritten to
		// LifetimeSession by timestamp mode before AdmitServedMock is called.
		meta, ok, err := disk.LookupEntryMetaAt(39)
		if err != nil || !ok {
			t.Fatalf("LookupEntryMetaAt(39) = (%v, %v, %v)", meta, ok, err)
		}
		if meta.OrigLifetime != models.LifetimePerTest {
			t.Fatalf("meta.OrigLifetime = %v, want LifetimePerTest", meta.OrigLifetime)
		}
		streamed, err := disk.DecodeOffHeapMeta(meta)
		if err != nil {
			t.Fatalf("DecodeOffHeapMeta: %v", err)
		}
		streamed.TestModeInfo.ID = 39
		streamed.TestModeInfo.SortOrder = 40
		streamed.TestModeInfo.Lifetime = models.LifetimeSession
		streamed.TestModeInfo.IsFiltered = false

		if err := win.AdmitServedMock(mm, streamed); err != nil {
			t.Fatalf("AdmitServedMock: %v", err)
		}

		// Slide to mapped mode mapping admit-lt-39: its original LifetimePerTest
		// must be restored (not stuck at LifetimeSession).
		mm.SetFilteredMocksWithMappingWindow(nil, []string{"admit-lt-39"}, first, first.Add(5*time.Second))
		gotMap, err := mm.GetUnFilteredMocks()
		if err != nil {
			t.Fatalf("GetUnFilteredMocks (mapped): %v", err)
		}
		found := false
		for _, m := range gotMap {
			if m.Name == "admit-lt-39" {
				found = true
				if m.TestModeInfo.Lifetime != models.LifetimePerTest || !m.TestModeInfo.IsFiltered {
					t.Fatalf("admit-lt-39 after AdmitServedMock -> mapped slide: got Lifetime=%v IsFiltered=%v, want PerTest/true",
						m.TestModeInfo.Lifetime, m.TestModeInfo.IsFiltered)
				}
			}
		}
		if !found {
			t.Fatal("admit-lt-39 missing after slide to mapped mode")
		}
	})

	// Covers strict-flag persistence across slides and mid-test EnsureCohort:
	// flipping SetTimestampStrict(true) and sliding must save stagedTsStrict=true
	// so a subsequent EnsureCohort (and later slide) evaluates strict=true rather
	// than admitting an out-of-window unstated mock under a stale false flag.
	t.Run("SlidePersistsStagedTimestampStrictFlagForEnsureCohort", func(t *testing.T) {
		registerTestWindowExtractor(t)
		disk, err := NewDiskMocks(zap.NewNop())
		if err != nil {
			t.Fatalf("NewDiskMocks: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(64 << 20)
		disk.SetSortByReqTime()

		const targetKey = "strict-offheap-key"
		for i := 0; i < 30; i++ {
			ts := first.Add(time.Duration(i*5) * time.Second)
			if err := disk.Add(&models.Mock{
				Name: fmt.Sprintf("pad-%02d", i),
				Kind: testWindowKind,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"wkey": fmt.Sprintf("pad-%02d", i)},
					HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://svc/pad-%02d", i), Body: strings.Repeat("a", 4096)},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: strings.Repeat("b", 4096)},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(100 * time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			}); err != nil {
				t.Fatalf("disk.Add(pad-%d): %v", i, err)
			}
		}
		if err := disk.Add(&models.Mock{
			Name: "strict-offheap-out",
			Kind: testWindowKind,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"wkey": targetKey},
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://svc/strict-offheap", Body: strings.Repeat("a", 4096)},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: strings.Repeat("b", 4096)},
				ReqTimestampMock: first.Add(500 * time.Second),
				ResTimestampMock: first.Add(501 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}); err != nil {
			t.Fatalf("disk.Add(strict-offheap-out): %v", err)
		}

		win, err := NewUnfilteredWindow(disk, 32<<10, nil, zap.NewNop())
		if err != nil {
			t.Fatalf("NewUnfilteredWindow: %v", err)
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetUnfilteredWindow(win)

		// Initial staging in lax mode, then flip to strict and slide.
		win.SetTimestampStrict(false)
		mm.SetMocksWithWindow(nil, nil, first, first.Add(10*time.Second))
		win.SetTimestampStrict(true)
		mm.SetMocksWithWindow(nil, nil, first, first.Add(10*time.Second))

		// Verify stagedTsStrict was persisted by the slide.
		win.mu.Lock()
		savedStrict := win.stagedTsStrict
		win.mu.Unlock()
		if !savedStrict {
			t.Fatal("stagedTsStrict = false after strict slide, want true")
		}

		// Mid-test EnsureCohort on the off-heap out-of-window unstated mock
		// must honor stagedTsStrict=true and drop it instead of admitting it.
		if err := win.EnsureCohort(mm, testWindowKind, targetKey); err != nil {
			t.Fatalf("EnsureCohort: %v", err)
		}
		got, err := mm.GetUnFilteredMocks()
		if err != nil {
			t.Fatalf("GetUnFilteredMocks: %v", err)
		}
		for _, m := range got {
			if m.Name == "strict-offheap-out" {
				t.Fatal("EnsureCohort admitted out-of-window unstated mock despite stagedTsStrict=true")
			}
		}
	})

	// Covers initial staging (buildInitialResident) with SetTimestampStrict(true)
	// set BEFORE the very first window stage (no prior slide).
	t.Run("InitialStagingHonorsTimestampStrictFlag", func(t *testing.T) {
		disk, err := NewDiskMocks(zap.NewNop())
		if err != nil {
			t.Fatalf("NewDiskMocks: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(64 << 20)
		disk.SetSortByReqTime()

		if err := disk.Add(&models.Mock{
			Name: "init-strict-out",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://svc/init-out"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
				ReqTimestampMock: first.Add(60 * time.Second),
				ResTimestampMock: first.Add(61 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}); err != nil {
			t.Fatalf("disk.Add: %v", err)
		}

		win, err := NewUnfilteredWindow(disk, 256<<10, nil, zap.NewNop())
		if err != nil {
			t.Fatalf("NewUnfilteredWindow: %v", err)
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetUnfilteredWindow(win)

		// Set strict=true BEFORE the very first SetMocksWithWindow (initial staging).
		win.SetTimestampStrict(true)
		mm.SetMocksWithWindow(nil, nil, first.Add(10*time.Second), first.Add(20*time.Second))
		got, err := mm.GetUnFilteredMocks()
		if err != nil {
			t.Fatalf("GetUnFilteredMocks: %v", err)
		}
		for _, m := range got {
			if m.Name == "init-strict-out" {
				t.Fatal("initial staging with tsStrict=true unexpectedly included out-of-window unstated mock")
			}
		}
	})

	// Verifies all three models.Lifetime values (PerTest=0, Session=1,
	// Connection=2) round-trip through compactEntry.flags bits 6-7 via
	// LookupEntryMetaAt, ReadOffHeapChunk, SortedPreSetMeta, wire encode/decode,
	// and AdmitServedMock (non-zero LifetimeSession preserved across slide).
	t.Run("CompactEntryPreservesAllLifetimesAcrossMetaAndAdmit", func(t *testing.T) {
		registerTestWindowExtractor(t)
		disk, err := NewDiskMocks(zap.NewNop())
		if err != nil {
			t.Fatalf("NewDiskMocks: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(64 << 20)
		disk.SetSortByReqTime()

		cases := []struct {
			name      string
			lt        models.Lifetime
			sortOrder int64
		}{
			{"lt-pertest", models.LifetimePerTest, 1001},
			{"lt-session", models.LifetimeSession, 1002},
			{"lt-connection", models.LifetimeConnection, 1003},
		}
		for i, tc := range cases {
			ts := first.Add(time.Duration(i*5) * time.Second)
			if err := disk.Add(&models.Mock{
				Name: tc.name,
				Kind: testWindowKind,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"wkey": tc.name},
					HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://svc/" + tc.name, Body: strings.Repeat("p", 4096)},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: strings.Repeat("q", 4096)},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(100 * time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: tc.lt, SortOrder: tc.sortOrder},
			}); err != nil {
				t.Fatalf("disk.Add(%s): %v", tc.name, err)
			}
		}
		// Add filler + a far-future LifetimeSession mock kept off-heap for AdmitServedMock.
		for i := 0; i < 30; i++ {
			ts := first.Add(time.Duration(20+i*5) * time.Second)
			if err := disk.Add(&models.Mock{
				Name: fmt.Sprintf("lt-pad-%02d", i),
				Kind: testWindowKind,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"wkey": fmt.Sprintf("lt-pad-%02d", i)},
					HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://svc/pad/%d", i), Body: strings.Repeat("p", 4096)},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: strings.Repeat("q", 4096)},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(100 * time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			}); err != nil {
				t.Fatalf("disk.Add(pad %d): %v", i, err)
			}
		}
		offIdx := len(cases) + 30
		if err := disk.Add(&models.Mock{
			Name: "lt-offheap-session",
			Kind: testWindowKind,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"wkey": "lt-offheap-session"},
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://svc/offheap-session", Body: strings.Repeat("p", 4096)},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: strings.Repeat("q", 4096)},
				ReqTimestampMock: first.Add(500 * time.Second),
				ResTimestampMock: first.Add(501 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		}); err != nil {
			t.Fatalf("disk.Add(lt-offheap-session): %v", err)
		}

		// 1. LookupEntryMetaAt + wire encodeCompactEntry/decodeCompactEntry.
		for i, tc := range cases {
			meta, ok, err := disk.LookupEntryMetaAt(i)
			if err != nil || !ok {
				t.Fatalf("LookupEntryMetaAt(%d): %v %v", i, ok, err)
			}
			if meta.OrigLifetime != tc.lt {
				t.Fatalf("LookupEntryMetaAt(%s).OrigLifetime = %v, want %v", tc.name, meta.OrigLifetime, tc.lt)
			}
			var wire [compactEntryDiskBytes]byte
			ce := compactEntry{flags: (uint8(tc.lt) & 0x3) << compactFlagLifetimeShift}
			encodeCompactEntry(wire[:], ce)
			if got := decodeCompactEntry(wire[:]).origLifetime(); got != tc.lt {
				t.Fatalf("wire round-trip(%s) = %v, want %v", tc.name, got, tc.lt)
			}
		}

		// 2. ReadOffHeapChunk and SortedPreSetMeta.
		chunk, err := disk.ReadOffHeapChunk(0, len(cases))
		if err != nil {
			t.Fatalf("ReadOffHeapChunk: %v", err)
		}
		for i, tc := range cases {
			if chunk[i].OrigLifetime != tc.lt {
				t.Fatalf("ReadOffHeapChunk[%d].OrigLifetime = %v, want %v", i, chunk[i].OrigLifetime, tc.lt)
			}
		}
		preSet, _, err := disk.SortedPreSetMeta()
		if err != nil {
			t.Fatalf("SortedPreSetMeta: %v", err)
		}
		if len(preSet) != len(cases) {
			t.Fatalf("SortedPreSetMeta len = %d, want %d", len(preSet), len(cases))
		}
		for i, tc := range cases {
			if preSet[i].OrigLifetime != tc.lt {
				t.Fatalf("SortedPreSetMeta[%d].OrigLifetime = %v, want %v", i, preSet[i].OrigLifetime, tc.lt)
			}
		}

		// 3. AdmitServedMock preserves non-zero LifetimeSession even if the
		// admitted copy carries a stamped LifetimePerTest, and restores
		// LifetimeSession on a subsequent slide to mapped mode.
		win, err := NewUnfilteredWindow(disk, 32<<10, nil, zap.NewNop())
		if err != nil {
			t.Fatalf("NewUnfilteredWindow: %v", err)
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetUnfilteredWindow(win)
		mm.SetMocksWithWindow(nil, nil, first, first.Add(5*time.Second))
		if _, isRes := win.resident[uint32(offIdx)]; isRes {
			t.Fatal("precondition failed: lt-offheap-session unexpectedly resident")
		}
		offMeta, ok, err := disk.LookupEntryMetaAt(offIdx)
		if err != nil || !ok {
			t.Fatalf("LookupEntryMetaAt(%d): %v %v", offIdx, ok, err)
		}
		if offMeta.OrigLifetime != models.LifetimeSession {
			t.Fatalf("offMeta.OrigLifetime = %v, want LifetimeSession", offMeta.OrigLifetime)
		}
		streamed, err := disk.DecodeOffHeapMeta(offMeta)
		if err != nil {
			t.Fatalf("DecodeOffHeapMeta: %v", err)
		}
		streamed.TestModeInfo.ID = offIdx
		streamed.TestModeInfo.SortOrder = int64(offIdx + 1)
		streamed.TestModeInfo.Lifetime = models.LifetimePerTest
		streamed.TestModeInfo.IsFiltered = true
		if err := win.AdmitServedMock(mm, streamed); err != nil {
			t.Fatalf("AdmitServedMock: %v", err)
		}
		mm.SetFilteredMocksWithMappingWindow(nil, []string{"lt-offheap-session"}, first, first.Add(5*time.Second))
		gotMap, err := mm.GetUnFilteredMocks()
		if err != nil {
			t.Fatalf("GetUnFilteredMocks: %v", err)
		}
		found := false
		for _, m := range gotMap {
			if m.Name == "lt-offheap-session" {
				found = true
				if m.TestModeInfo.Lifetime != models.LifetimeSession {
					t.Fatalf("lt-offheap-session after slide: got Lifetime=%v, want LifetimeSession", m.TestModeInfo.Lifetime)
				}
			}
		}
		if !found {
			t.Fatal("lt-offheap-session missing after slide")
		}
	})
}

// TestUnfilteredWindow_StreamOffHeapKind_OrderTimestampPreSetAndOverlay
// verifies StreamOffHeapKind in mapping mode, timestamp mode (filtered-first),
// explicit pre-set SortOrder merging, byReqTime ordering, and overlay/replaced
// filtering without pinning kind resident or calling LoadAll.
func TestUnfilteredWindow_StreamOffHeapKind_OrderTimestampPreSetAndOverlay(t *testing.T) {
	unreg := integrations.RegisterWindowKeyExtractor(testWindowKind, func(m *models.Mock) ([]string, bool, uint8) {
		return []string{m.Name}, false, 0
	})
	t.Cleanup(unreg)

	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 16<<10)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(1 << 20)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	// Add two off-heap pre-window mocks to exercise timestamp-mode filtered-first
	// streaming: an earlier LifetimeSession mock (unfiltered partition, SortOrder>0)
	// followed by a later LifetimePerTest startup mock (filtered partition, SortOrder<0).
	if err := disk.Add(&models.Mock{
		Version: models.GetVersion(),
		Name:    "sk-ts-sess-early",
		Kind:    testWindowKind,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks", "pad": strings.Repeat("p", 512)},
			ReqTimestampMock: base.Add(-20 * time.Minute),
			ResTimestampMock: base.Add(-20*time.Minute + time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}); err != nil {
		t.Fatalf("disk.Add(sk-ts-sess-early): %v", err)
	}
	if err := disk.Add(&models.Mock{
		Version: models.GetVersion(),
		Name:    "sk-ts-startup-late",
		Kind:    testWindowKind,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks", "pad": strings.Repeat("p", 512)},
			ReqTimestampMock: base.Add(-10 * time.Minute),
			ResTimestampMock: base.Add(-10*time.Minute + time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}); err != nil {
		t.Fatalf("disk.Add(sk-ts-startup-late): %v", err)
	}
	// Buffer mocks between startup cutoff (-5m) and the active window (base)
	// so computeBandLocked's symmetric expansion never pulls sk-ts-startup-late
	// into resident memory.
	for j := 0; j < 12; j++ {
		if err := disk.Add(&models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("sk-buf-%02d", j),
			Kind:    testWindowKind,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks", "pad": strings.Repeat("p", 512)},
				ReqTimestampMock: base.Add(-4*time.Minute + time.Duration(j)*time.Second),
				ResTimestampMock: base.Add(-4*time.Minute + time.Duration(j)*time.Second + time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		}); err != nil {
			t.Fatalf("disk.Add(sk-buf-%02d): %v", j, err)
		}
	}
	for i := 0; i < 60; i++ {
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("sk-%03d", i),
			Kind:    testWindowKind,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks", "pad": strings.Repeat("p", 512)},
				ReqTimestampMock: base.Add(time.Duration(i) * time.Second),
				ResTimestampMock: base.Add(time.Duration(i)*time.Second + time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		}
		switch i {
		case 55:
			// Explicit low SortOrder at a late GlobalIdx: must precede
			// default off-heap entries in canonical order, while staying at its
			// timestamp slot in byReqTime order.
			m.TestModeInfo.SortOrder = -500
		case 50:
			// Explicit negative SortOrder: sorts ahead of all other entries.
			m.TestModeInfo.SortOrder = -1000
		}
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add(%d): %v", i, err)
		}
	}
	disk.Finalize()

	replaced := map[string]bool{"sk-042": true}
	win, err := NewUnfilteredWindow(disk, 16<<10, replaced, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SeedStartupCutoff(base.Add(-5 * time.Minute))
	mm.SetUnfilteredWindow(win)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
	mm.SetFilteredMocksWithMappingWindow(nil, nil, base, base.Add(2*time.Second))

	// Overlay-delete an off-heap entry; it must not appear in streamed chunks.
	win.NoteDelete("sk-045")

	// 1. Mapping mode canonical order (byReqTime=false): pre-set SortOrder=-1000
	// (sk-050) and SortOrder=2 (sk-055) must sort in exact (SortOrder, ID) order,
	// while resident, replaced (sk-042), and overlay-deleted (sk-045) are skipped.
	var gotCanon []*models.Mock
	if err := integrations.StreamWindowOffHeapKind(mm, testWindowKind, 7, func(ch []*models.Mock) bool {
		gotCanon = append(gotCanon, ch...)
		return true
	}); err != nil {
		t.Fatalf("StreamWindowOffHeapKind: %v", err)
	}
	if len(gotCanon) == 0 {
		t.Fatal("expected non-empty off-heap kind stream")
	}
	for i := 1; i < len(gotCanon); i++ {
		if customComparator(gotCanon[i-1].TestModeInfo, gotCanon[i].TestModeInfo) >= 0 {
			t.Fatalf("canonical order violation at %d: %s(%+v) >= %s(%+v)",
				i, gotCanon[i-1].Name, gotCanon[i-1].TestModeInfo, gotCanon[i].Name, gotCanon[i].TestModeInfo)
		}
	}
	if gotCanon[0].Name != "sk-050" || gotCanon[1].Name != "sk-055" {
		t.Fatalf("expected pre-set SortOrder entries sk-050, sk-055 first, got %s, %s", gotCanon[0].Name, gotCanon[1].Name)
	}
	for _, m := range gotCanon {
		if m.Name == "sk-042" || m.Name == "sk-045" {
			t.Fatalf("stream unexpectedly yielded excluded mock %s", m.Name)
		}
	}

	// 2. Record order (byReqTime=true): strictly ascending ReqTimestampMock/ID.
	var gotReq []*models.Mock
	if err := integrations.StreamWindowOffHeapKindByReqTime(mm, testWindowKind, 7, func(ch []*models.Mock) bool {
		gotReq = append(gotReq, ch...)
		return true
	}); err != nil {
		t.Fatalf("StreamWindowOffHeapKindByReqTime: %v", err)
	}
	for i := 1; i < len(gotReq); i++ {
		if gotReq[i-1].TestModeInfo.ID >= gotReq[i].TestModeInfo.ID {
			t.Fatalf("byReqTime order violation at %d: ID %d >= %d", i, gotReq[i-1].TestModeInfo.ID, gotReq[i].TestModeInfo.ID)
		}
	}

	// 3. Timestamp mode filtered-first: negative SortOrder strictly before >=0,
	// including off-heap startup LifetimePerTest (sk-ts-startup-late) strictly
	// ahead of earlier off-heap LifetimeSession (sk-ts-sess-early).
	if !mm.SetFilteredMocksWithWindow(nil, base, base.Add(2*time.Second)) {
		t.Fatal("SetFilteredMocksWithWindow failed")
	}
	var gotTS []*models.Mock
	if err := integrations.StreamWindowOffHeapKind(mm, testWindowKind, 7, func(ch []*models.Mock) bool {
		gotTS = append(gotTS, ch...)
		return true
	}); err != nil {
		t.Fatalf("StreamWindowOffHeapKind (timestamp): %v", err)
	}
	idxStartup, idxSess := -1, -1
	for i, m := range gotTS {
		if m.Name == "sk-ts-startup-late" {
			idxStartup = i
		}
		if m.Name == "sk-ts-sess-early" {
			idxSess = i
		}
		if i > 0 && customComparator(gotTS[i-1].TestModeInfo, m.TestModeInfo) >= 0 {
			t.Fatalf("timestamp canonical order violation at %d: %s(%+v) >= %s(%+v)",
				i, gotTS[i-1].Name, gotTS[i-1].TestModeInfo, m.Name, m.TestModeInfo)
		}
	}
	if idxStartup < 0 || idxSess < 0 || idxStartup >= idxSess {
		t.Fatalf("expected off-heap startup filtered-partition mock ahead of earlier session mock: idxStartup=%d idxSess=%d", idxStartup, idxSess)
	}
	if !integrations.WindowKindActive(mm, testWindowKind) || disk.LoadAllCalls() != 0 {
		t.Fatalf("expected kind active and loadAll=0, got active=%v loadAll=%d", integrations.WindowKindActive(mm, testWindowKind), disk.LoadAllCalls())
	}
}
