package proxy

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func buildLockLoopReadCacheFixture(t *testing.T, nOwn, nWorker int) (*MockManager, []*models.Mock, []*models.Mock, []*models.Mock) {
	t.Helper()
	base := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	makeMock := func(name string, kind models.Kind, id int, lt models.Lifetime) *models.Mock {
		ts := base.Add(time.Duration(id) * time.Millisecond)
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    kind,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				ID:        id,
				SortOrder: int64(id),
				Lifetime:  lt,
			},
		}
	}

	workerMocks := make([]*models.Mock, 0, nWorker)
	workerNames := make([]string, 0, nWorker)
	for i := 0; i < nWorker; i++ {
		kind := models.MySQL
		if i%2 == 1 {
			kind = models.HTTP
		}
		nm := fmt.Sprintf("worker-loop-%04d", i)
		mk := makeMock(nm, kind, i+1, models.LifetimeSession)
		workerMocks = append(workerMocks, mk)
		workerNames = append(workerNames, nm)
	}

	ownT1 := make([]*models.Mock, 0, nOwn)
	for i := 0; i < nOwn; i++ {
		kind := models.MySQL
		if i%2 == 1 {
			kind = models.HTTP
		}
		ownT1 = append(ownT1, makeMock(fmt.Sprintf("t1-own-%04d", i), kind, nWorker+i+1, models.LifetimePerTest))
	}

	ownT2 := make([]*models.Mock, 0, nOwn)
	for i := 0; i < nOwn; i++ {
		ownT2 = append(ownT2, makeMock(fmt.Sprintf("t2-own-%04d", i), models.MySQL, nWorker+nOwn+i+1, models.LifetimePerTest))
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindowThreeTier(nil, workerMocks, workerMocks, models.BaseTime, base.Add(time.Hour))
	mm.ServeExactWorker(workerNames)
	mm.ServeExactTest("T1", ownT1)
	return mm, ownT1, ownT2, workerMocks
}

func walkOracleSlice(t *testing.T, fn func() ([]*models.Mock, error)) []*models.Mock {
	t.Helper()
	prev := tierReadsWalk.Swap(true)
	defer tierReadsWalk.Store(prev)
	out, err := fn()
	if err != nil {
		t.Fatalf("oracle read failed: %v", err)
	}
	return out
}

func mockNamesSlice(ms []*models.Mock) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		if m != nil {
			out[i] = m.Name
		}
	}
	return out
}

// TestHeldScopeRangePerTestMocksInWindow_BuiltOncePerTestAndState verifies
// that RangePerTestMocksInWindow builds what a call sees of its own recordings
// and staged per-test tail once per test and state rather than re-walking on
// every call (verified by visit counters, not a clock).
func TestHeldScopeRangePerTestMocksInWindow_BuiltOncePerTestAndState(t *testing.T) {
	prevVerify := exactViewVerify.Swap(false)
	t.Cleanup(func() { exactViewVerify.Store(prevVerify) })

	const nOwn, nWorker = 60, 600
	mm, ownT1, ownT2, workerMocks := buildLockLoopReadCacheFixture(t, nOwn, nWorker)

	// Spend one worker mock so hasSpent is true (steady state of a live loop).
	v := mm.exactView()
	if v == nil {
		t.Fatal("expected active exactView")
	}
	v.markSpent(workerMocks[0].Name)

	runRange := func() []*models.Mock {
		call := mm.MarkCallRound()
		held, release := integrations.HoldToRound(mm, call)
		defer release()
		hs := held.(*heldScope)
		var out []*models.Mock
		if err := hs.RangePerTestMocksInWindow(func(mk *models.Mock) bool {
			out = append(out, mk)
			return true
		}); err != nil {
			t.Fatalf("RangePerTestMocksInWindow: %v", err)
		}
		return out
	}

	want := walkOracleSlice(t, func() ([]*models.Mock, error) { return mm.GetPerTestMocksInWindow() })
	gotFirst := runRange()
	if !slices.Equal(mockNamesSlice(gotFirst), mockNamesSlice(want)) {
		t.Fatalf("first RangePerTestMocksInWindow mismatch: got %d, want %d", len(gotFirst), len(want))
	}

	const repeats = 50
	u0, e0, n0 := unansweredVisited.Load(), keyedExamined.Load(), viewNarrowed.Load()
	for i := 0; i < repeats; i++ {
		got := runRange()
		if !slices.Equal(mockNamesSlice(got), mockNamesSlice(want)) {
			t.Fatalf("repeat %d RangePerTestMocksInWindow mismatch: got %d, want %d", i, len(got), len(want))
		}
	}
	du := unansweredVisited.Load() - u0
	de := keyedExamined.Load() - e0
	dn := viewNarrowed.Load() - n0
	if du != 0 || de != 0 || dn != 0 {
		t.Fatalf("%d repeated RangePerTestMocksInWindow calls in same test+state re-walked: unansweredVisited=%d keyedExamined=%d viewNarrowed=%d (want 0, 0, 0)",
			repeats, du, de, dn)
	}

	// Mutation 1: consume one own mock -> immediately reflected, then 0 visits again.
	if got := mm.exactConsume(ownT1[0], true); got != exactServed {
		t.Fatalf("exactConsume(ownT1[0]) = %v, want served", got)
	}
	wantAfterConsume := walkOracleSlice(t, func() ([]*models.Mock, error) { return mm.GetPerTestMocksInWindow() })
	if got := runRange(); !slices.Equal(mockNamesSlice(got), mockNamesSlice(wantAfterConsume)) {
		t.Fatalf("post-consume mismatch: got %d, want %d", len(got), len(wantAfterConsume))
	}
	u0, e0, n0 = unansweredVisited.Load(), keyedExamined.Load(), viewNarrowed.Load()
	for i := 0; i < 20; i++ {
		if got := runRange(); !slices.Equal(mockNamesSlice(got), mockNamesSlice(wantAfterConsume)) {
			t.Fatalf("post-consume repeat %d mismatch", i)
		}
	}
	if du, de, dn := unansweredVisited.Load()-u0, keyedExamined.Load()-e0, viewNarrowed.Load()-n0; du != 0 || de != 0 || dn != 0 {
		t.Fatalf("post-consume repeats re-walked: unansweredVisited=%d keyedExamined=%d viewNarrowed=%d (want 0, 0, 0)", du, de, dn)
	}

	// Mutation 2: spend another worker mock -> immediately reflected, then 0 visits again.
	v.markSpent(workerMocks[1].Name)
	wantAfterSpend := walkOracleSlice(t, func() ([]*models.Mock, error) { return mm.GetPerTestMocksInWindow() })
	if got := runRange(); !slices.Equal(mockNamesSlice(got), mockNamesSlice(wantAfterSpend)) {
		t.Fatalf("post-spend mismatch: got %d, want %d", len(got), len(wantAfterSpend))
	}
	u0, e0, n0 = unansweredVisited.Load(), keyedExamined.Load(), viewNarrowed.Load()
	for i := 0; i < 20; i++ {
		if got := runRange(); !slices.Equal(mockNamesSlice(got), mockNamesSlice(wantAfterSpend)) {
			t.Fatalf("post-spend repeat %d mismatch", i)
		}
	}
	if du, de, dn := unansweredVisited.Load()-u0, keyedExamined.Load()-e0, viewNarrowed.Load()-n0; du != 0 || de != 0 || dn != 0 {
		t.Fatalf("post-spend repeats re-walked: unansweredVisited=%d keyedExamined=%d viewNarrowed=%d (want 0, 0, 0)", du, de, dn)
	}

	// Mutation 2b: consume a worker mock via DeleteUnFilteredMock -> outsideState.rev bumps,
	// immediately reflected, then 0 visits again.
	if !mm.DeleteUnFilteredMock(*workerMocks[2]) {
		t.Fatalf("expected DeleteUnFilteredMock(%q) to succeed", workerMocks[2].Name)
	}
	wantAfterDel := walkOracleSlice(t, func() ([]*models.Mock, error) { return mm.GetPerTestMocksInWindow() })
	if got := runRange(); !slices.Equal(mockNamesSlice(got), mockNamesSlice(wantAfterDel)) {
		t.Fatalf("post-DeleteUnFilteredMock mismatch: got %d, want %d", len(got), len(wantAfterDel))
	}
	u0, e0, n0 = unansweredVisited.Load(), keyedExamined.Load(), viewNarrowed.Load()
	for i := 0; i < 20; i++ {
		if got := runRange(); !slices.Equal(mockNamesSlice(got), mockNamesSlice(wantAfterDel)) {
			t.Fatalf("post-DeleteUnFilteredMock repeat %d mismatch", i)
		}
	}
	if du, de, dn := unansweredVisited.Load()-u0, keyedExamined.Load()-e0, viewNarrowed.Load()-n0; du != 0 || de != 0 || dn != 0 {
		t.Fatalf("post-DeleteUnFilteredMock repeats re-walked: unansweredVisited=%d keyedExamined=%d viewNarrowed=%d (want 0, 0, 0)", du, de, dn)
	}

	// Mutation 2c: SetKeptLearning overlay -> kept pointer bumps, learned copy visible immediately.
	mm.SetKeptLearning(learn.NewKeptLearning([]models.MockState{{
		Name:         workerMocks[3].Name,
		ReqBodyNoise: map[string][]string{"body.req_id": {}},
	}}))
	afterKept := runRange()
	foundKept := false
	for _, mk := range afterKept {
		if mk != nil && mk.Name == workerMocks[3].Name {
			_, foundKept = mk.Spec.ReqBodyNoise["body.req_id"]
			break
		}
	}
	if !foundKept {
		t.Fatalf("stale cache missed SetKeptLearning overlay on %q", workerMocks[3].Name)
	}

	// Mutation 3: open next test T2 -> sees T2's recordings, built once, then 0 visits again.
	mm.ServeExactTest("T2", ownT2)
	wantT2 := walkOracleSlice(t, func() ([]*models.Mock, error) { return mm.GetPerTestMocksInWindow() })
	if got := runRange(); !slices.Equal(mockNamesSlice(got), mockNamesSlice(wantT2)) {
		t.Fatalf("T2 mismatch: got %d, want %d", len(got), len(wantT2))
	}
	u0, e0, n0 = unansweredVisited.Load(), keyedExamined.Load(), viewNarrowed.Load()
	for i := 0; i < 20; i++ {
		if got := runRange(); !slices.Equal(mockNamesSlice(got), mockNamesSlice(wantT2)) {
			t.Fatalf("T2 repeat %d mismatch", i)
		}
	}
	if du, de, dn := unansweredVisited.Load()-u0, keyedExamined.Load()-e0, viewNarrowed.Load()-n0; du != 0 || de != 0 || dn != 0 {
		t.Fatalf("T2 repeats re-walked: unansweredVisited=%d keyedExamined=%d viewNarrowed=%d (want 0, 0, 0)", du, de, dn)
	}
}

// TestTierReads_BuiltOncePerTestAndState verifies across all shared tier read
// doors (GetPerTestMocksInWindow, GetFilteredMocks, GetFilteredMocksByKind,
// GetSessionMocks, GetUnFilteredMocks, GetStartupMocks, GetStartupMocksByKind,
// GetUnFilteredMocksByKind) that each builds once per test and state with zero
// visits on repeated calls.
func TestTierReads_BuiltOncePerTestAndState(t *testing.T) {
	prevVerify := exactViewVerify.Swap(false)
	t.Cleanup(func() { exactViewVerify.Store(prevVerify) })

	const nOwn, nWorker = 60, 600
	mm, _, _, workerMocks := buildLockLoopReadCacheFixture(t, nOwn, nWorker)
	mm.exactView().markSpent(workerMocks[0].Name)

	doors := []struct {
		name string
		read func(hs *heldScope) ([]*models.Mock, error)
		raw  func() ([]*models.Mock, error)
	}{
		{"GetPerTestMocksInWindow", func(hs *heldScope) ([]*models.Mock, error) { return hs.GetPerTestMocksInWindow() }, mm.GetPerTestMocksInWindow},
		{"GetFilteredMocks", func(hs *heldScope) ([]*models.Mock, error) { return hs.GetFilteredMocks() }, mm.GetFilteredMocks},
		{"GetFilteredMocksByKind(MySQL)", func(hs *heldScope) ([]*models.Mock, error) { return hs.GetFilteredMocksByKind(models.MySQL) }, func() ([]*models.Mock, error) { return mm.GetFilteredMocksByKind(models.MySQL) }},
		{"GetSessionMocks", func(hs *heldScope) ([]*models.Mock, error) { return hs.GetSessionMocks() }, mm.GetSessionMocks},
		{"GetUnFilteredMocks", func(hs *heldScope) ([]*models.Mock, error) { return hs.GetUnFilteredMocks() }, mm.GetUnFilteredMocks},
		{"GetStartupMocks", func(hs *heldScope) ([]*models.Mock, error) { return hs.GetStartupMocks() }, mm.GetStartupMocks},
		{"GetStartupMocksByKind(HTTP)", func(hs *heldScope) ([]*models.Mock, error) { return hs.GetStartupMocksByKind(models.HTTP) }, func() ([]*models.Mock, error) { return mm.GetStartupMocksByKind(models.HTTP) }},
		{"GetUnFilteredMocksByKind(HTTP)", func(hs *heldScope) ([]*models.Mock, error) { return hs.GetUnFilteredMocksByKind(models.HTTP) }, func() ([]*models.Mock, error) { return mm.GetUnFilteredMocksByKind(models.HTTP) }},
	}

	for _, d := range doors {
		t.Run(d.name, func(t *testing.T) {
			want := walkOracleSlice(t, d.raw)

			callOnce := func() []*models.Mock {
				call := mm.MarkCallRound()
				held, release := integrations.HoldToRound(mm, call)
				defer release()
				out, err := d.read(held.(*heldScope))
				if err != nil {
					t.Fatalf("%s: %v", d.name, err)
				}
				return out
			}

			first := callOnce()
			if !slices.Equal(mockNamesSlice(first), mockNamesSlice(want)) {
				t.Fatalf("%s first read mismatch: got %d, want %d", d.name, len(first), len(want))
			}

			u0, e0, n0 := unansweredVisited.Load(), keyedExamined.Load(), viewNarrowed.Load()
			const repeats = 40
			for i := 0; i < repeats; i++ {
				got := callOnce()
				if !slices.Equal(mockNamesSlice(got), mockNamesSlice(want)) {
					t.Fatalf("%s repeat %d mismatch: got %d, want %d", d.name, i, len(got), len(want))
				}
			}
			du, de, dn := unansweredVisited.Load()-u0, keyedExamined.Load()-e0, viewNarrowed.Load()-n0
			if du != 0 || de != 0 || dn != 0 {
				t.Fatalf("%s: %d repeated calls in same test+state re-walked: unansweredVisited=%d keyedExamined=%d viewNarrowed=%d (want 0, 0, 0)",
					d.name, repeats, du, de, dn)
			}
			if len(first) > 0 && cap(first) != len(first) {
				t.Fatalf("%s returned unclipped slice cap=%d != len=%d", d.name, cap(first), len(first))
			}
		})
	}
}

// TestExactViewReadCache_EarlyStopStillO1 ensures that when a caller stops on
// the first unanswered own mock and consumes it, rangeUnansweredCached stays
// O(1) per call instead of eagerly materializing all remaining own mocks.
func TestExactViewReadCache_EarlyStopStillO1(t *testing.T) {
	prevVerify := exactViewVerify.Swap(false)
	t.Cleanup(func() { exactViewVerify.Store(prevVerify) })

	const nOwn = 400
	mm, ownT1, _, _ := buildLockLoopReadCacheFixture(t, nOwn, 200)
	maxVisited := uint64(0)
	for i := 0; i < 50; i++ {
		before := unansweredVisited.Load()
		var got *models.Mock
		if err := mm.RangePerTestMocksInWindow(func(mk *models.Mock) bool {
			got = mk
			return false
		}); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
		if d := unansweredVisited.Load() - before; d > maxVisited {
			maxVisited = d
		}
		if got == nil || got.Name != ownT1[i].Name {
			t.Fatalf("call %d: got %v, want %s", i, got, ownT1[i].Name)
		}
		if res := mm.exactConsume(got, true); res != exactServed {
			t.Fatalf("call %d: exactConsume=%v", i, res)
		}
	}
	if maxVisited > 4 {
		t.Fatalf("early-stop RangePerTestMocksInWindow visited up to %d owned slots (want <= 4)", maxVisited)
	}
}

// TestExactViewReadCache_DeliveryUsedMutatorsInvalidate verifies that both
// releaseDeliveryUsedByName and transferDeliveryClaimOwner bump outsideState.rev
// so cached owned, per-test, and session slices reflect delivery visibility
// immediately without serving stale hidden entries.
func TestExactViewReadCache_DeliveryUsedMutatorsInvalidate(t *testing.T) {
	prevVerify := exactViewVerify.Swap(true)
	t.Cleanup(func() { exactViewVerify.Store(prevVerify) })

	base := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	mkDelivery := func(name string, id int) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: base.Add(time.Duration(id) * time.Millisecond),
				ResTimestampMock: base.Add(time.Duration(id+1) * time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				ID:        id,
				SortOrder: int64(id),
				Lifetime:  models.LifetimePerTest,
			},
		}
		m.MarkMessageDelivery()
		return m
	}

	d1 := mkDelivery("deliv-release", 1)
	d2 := mkDelivery("deliv-transfer", 2)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(nil, []*models.Mock{d1, d2}, models.BaseTime, base.Add(time.Hour))
	mm.ServeExactTest("T1", []*models.Mock{d1, d2})

	v := mm.exactView()
	if v == nil || v.outside == nil || v.epoch == nil {
		t.Fatal("expected exactView with outsideState")
	}
	mm.prepareOutside()
	st := mm.outsideNow()
	if st == nil {
		t.Fatal("expected prepared outsideState")
	}

	// Case 1: claim d1 under another test "T-other", warm caches (d1 hidden from T1),
	// then releaseDeliveryUsedByName("deliv-release", "T-other") -> d1 visible immediately.
	if !st.claimDeliveryUsed(d1.Name, "T-other") {
		t.Fatal("claimDeliveryUsed(d1, T-other) failed")
	}
	hasName := func(ms []*models.Mock, nm string) bool {
		for _, m := range ms {
			if m != nil && m.Name == nm {
				return true
			}
		}
		return false
	}
	if own := v.unanswered(""); hasName(own, d1.Name) {
		t.Fatalf("expected %s hidden while claimed by T-other", d1.Name)
	}
	if pt, err := mm.GetPerTestMocksInWindow(); err != nil || hasName(pt, d1.Name) {
		t.Fatalf("expected %s hidden in GetPerTestMocksInWindow (err=%v)", d1.Name, err)
	}
	if sess, err := mm.GetSessionMocks(); err != nil || hasName(sess, d1.Name) {
		t.Fatalf("expected %s hidden in GetSessionMocks (err=%v)", d1.Name, err)
	}
	if !st.releaseDeliveryUsedByName(d1.Name, "T-other") {
		t.Fatal("releaseDeliveryUsedByName returned false")
	}
	if own := v.unanswered(""); !hasName(own, d1.Name) {
		t.Fatalf("stale ownedAllCache hid %s after releaseDeliveryUsedByName", d1.Name)
	}
	if pt, err := mm.GetPerTestMocksInWindow(); err != nil || !hasName(pt, d1.Name) {
		t.Fatalf("stale perTestAllCache hid %s after releaseDeliveryUsedByName (err=%v)", d1.Name, err)
	}
	if sess, err := mm.GetSessionMocks(); err != nil || !hasName(sess, d1.Name) {
		t.Fatalf("stale sessionCache hid %s after releaseDeliveryUsedByName (err=%v)", d1.Name, err)
	}

	// Case 2: unowned pool-ahead claim ("") on d2 hides d2 from T1; warm caches,
	// then transferDeliveryClaimOwner(d2.Name, "T1") -> d2 visible to T1 immediately.
	if !st.claimDeliveryUsed(d2.Name, "") {
		t.Fatal("claimDeliveryUsed(d2, \"\") failed")
	}
	if own := v.unanswered(""); hasName(own, d2.Name) {
		t.Fatalf("expected %s hidden while unowned-claimed", d2.Name)
	}
	if pt, err := mm.GetPerTestMocksInWindow(); err != nil || hasName(pt, d2.Name) {
		t.Fatalf("expected %s hidden in GetPerTestMocksInWindow (err=%v)", d2.Name, err)
	}
	if sess, err := mm.GetSessionMocks(); err != nil || hasName(sess, d2.Name) {
		t.Fatalf("expected %s hidden in GetSessionMocks (err=%v)", d2.Name, err)
	}
	st.transferDeliveryClaimOwner(d2.Name, "T1")
	if own := v.unanswered(""); !hasName(own, d2.Name) {
		t.Fatalf("stale ownedAllCache hid %s after transferDeliveryClaimOwner", d2.Name)
	}
	if pt, err := mm.GetPerTestMocksInWindow(); err != nil || !hasName(pt, d2.Name) {
		t.Fatalf("stale perTestAllCache hid %s after transferDeliveryClaimOwner (err=%v)", d2.Name, err)
	}
	if sess, err := mm.GetSessionMocks(); err != nil || !hasName(sess, d2.Name) {
		t.Fatalf("stale sessionCache hid %s after transferDeliveryClaimOwner (err=%v)", d2.Name, err)
	}
}

// TestExactViewReadCache_ConcurrentRaceAndVerify exercises concurrent readers
// across all cached tier doors alongside live consumes, spends, and view swaps
// under both verify=false and verify=true.
func TestExactViewReadCache_ConcurrentRaceAndVerify(t *testing.T) {
	for _, verify := range []bool{false, true} {
		t.Run(fmt.Sprintf("verify=%v", verify), func(t *testing.T) {
			prevVerify := exactViewVerify.Swap(verify)
			t.Cleanup(func() { exactViewVerify.Store(prevVerify) })

			mm, ownT1, ownT2, workerMocks := buildLockLoopReadCacheFixture(t, 40, 120)
			var wg sync.WaitGroup
			stop := make(chan struct{})
			for g := 0; g < 8; g++ {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					for {
						select {
						case <-stop:
							return
						default:
						}
						call := mm.MarkCallRound()
						held, release := integrations.HoldToRound(mm, call)
						hs := held.(*heldScope)
						switch id % 4 {
						case 0:
							_ = hs.RangePerTestMocksInWindow(func(*models.Mock) bool { return true })
						case 1:
							_, _ = hs.GetSessionMocks()
						case 2:
							_, _ = hs.GetUnFilteredMocks()
						case 3:
							_, _ = hs.GetPerTestMocksInWindow()
						}
						release()
					}
				}(g)
			}

			for i := 0; i < 15; i++ {
				mm.exactConsume(ownT1[i], true)
				if v := mm.exactView(); v != nil {
					v.markSpent(workerMocks[i].Name)
				}
			}
			mm.ServeExactTest("T2", ownT2)
			for i := 0; i < 15; i++ {
				mm.exactConsume(ownT2[i], true)
			}
			close(stop)
			wg.Wait()
		})
	}
}

// TestExactViewReadCache_ConcurrentDeliveryMarkVerifySafe pounds unanswered(),
// liveChunk(), and GetFilteredMocksInWindow() under exactViewVerify=true while
// concurrent goroutines toggle outsideState.deliveryUsed marks via all delivery
// mutators, proving the exactViewVerify seqlock guard never panics on a
// lock-free deliveryUsed update between the live walk and unansweredWalkLocked.
func TestExactViewReadCache_ConcurrentDeliveryMarkVerifySafe(t *testing.T) {
	prevVerify := exactViewVerify.Swap(true)
	t.Cleanup(func() { exactViewVerify.Store(prevVerify) })

	base := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	delivs := make([]*models.Mock, 8)
	for i := range delivs {
		m := &models.Mock{
			Name: fmt.Sprintf("deliv-verify-%d", i),
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: base.Add(time.Duration(i+1) * time.Second),
				ResTimestampMock: base.Add(time.Duration(i+1)*time.Second + 10*time.Millisecond),
				Metadata: map[string]string{
					"lifetime": models.MetadataLifetimePerTest,
				},
			},
			TestModeInfo: models.TestModeInfo{
				ID:        i + 1,
				SortOrder: int64(i + 1),
				Lifetime:  models.LifetimePerTest,
			},
		}
		m.MarkMessageDelivery()
		delivs[i] = m
	}

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SetMocksWithWindow(delivs, nil, models.BaseTime, base.Add(time.Hour))
	mm.prepareOutside()
	st := mm.outsideNow()
	if st == nil {
		t.Fatal("outsideNow() returned nil")
	}
	mm.ServeExactTest("T-verify", delivs)

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				switch id % 3 {
				case 0:
					_, _ = mm.GetFilteredMocksInWindow()
				case 1:
					_ = mm.RangePerTestMocksInWindow(func(*models.Mock) bool { return true })
				case 2:
					if v := mm.exactView(); v != nil {
						_ = v.unanswered("")
					}
				}
			}
		}(g)
	}

	for iter := 0; iter < 400; iter++ {
		name := delivs[iter%len(delivs)].Name
		st.spendMu.Lock()
		st.markDeliveryUsed(name)
		st.spendMu.Unlock()
		st.spendMu.Lock()
		st.unmarkDeliveryUsed(name)
		st.spendMu.Unlock()
		_ = st.claimDeliveryUsed(name, "T-other")
		_ = st.releaseDeliveryUsedByName(name, "T-other")
		_ = st.claimDeliveryUsed(name, "")
		st.transferDeliveryClaimOwner(name, "T-verify")
		_ = st.releaseDeliveryUsedByTest("T-verify")
	}
	close(stop)
	wg.Wait()

	if m := st.mutating.Load(); m != 0 {
		t.Fatalf("outsideState.mutating left non-zero (%d) after mutators completed", m)
	}
}

// TestExactViewReadCache_StandInCloseInvalidatesOldView verifies that when a
// closing view settles StandIn recordings via standInsLocked (setting
// v.consumed[i] = true), v.ownedRev bumps so an in-flight call still reading
// through the old held view never gets a stale cached list containing the
// already-consumed stand-in mock.
func TestExactViewReadCache_StandInCloseInvalidatesOldView(t *testing.T) {
	prevVerify := exactViewVerify.Swap(false)
	t.Cleanup(func() { exactViewVerify.Store(prevVerify) })

	mm, ownT1, ownT2, _ := buildLockLoopReadCacheFixture(t, 4, 8)
	// Hold a call-round scope on T1's view before T1 closes (in-flight call).
	call := mm.MarkCallRound()
	held, release := integrations.HoldToRound(mm, call)
	defer release()
	oldScope := held.(*heldScope)

	// Warm all owned & tier caches on the old view.
	gotBefore, err := oldScope.GetPerTestMocksInWindow()
	if err != nil {
		t.Fatalf("GetPerTestMocksInWindow before close: %v", err)
	}
	var served0 *models.Mock
	for _, mk := range gotBefore {
		if mk.Name == ownT1[0].Name {
			served0 = mk
			break
		}
	}
	if served0 == nil {
		t.Fatalf("expected %s in old view before StandIn", ownT1[0].Name)
	}
	if err := oldScope.RangePerTestMocksInWindow(func(*models.Mock) bool { return true }); err != nil {
		t.Fatalf("RangePerTestMocksInWindow before close: %v", err)
	}
	if _, err := oldScope.GetSessionMocks(); err != nil {
		t.Fatalf("GetSessionMocks before close: %v", err)
	}

	// File StandIn for ownT1[0], then close T1 by switching to T2 (runs standInsLocked).
	if again := mm.StandIn(served0); again {
		t.Fatalf("first StandIn(%s) reported again=true", served0.Name)
	}
	mm.ServeExactTest("T2", ownT2)

	// Reads through the OLD held view must no longer see ownT1[0].
	hasName := func(list []*models.Mock, name string) bool {
		for _, mk := range list {
			if mk != nil && mk.Name == name {
				return true
			}
		}
		return false
	}
	if gotAfter, err := oldScope.GetPerTestMocksInWindow(); err != nil || hasName(gotAfter, ownT1[0].Name) {
		t.Fatalf("stale perTestAllCache returned stood-in mock %s through old view after close (err=%v)", ownT1[0].Name, err)
	}
	var sawInRange bool
	if err := oldScope.RangePerTestMocksInWindow(func(mk *models.Mock) bool {
		if mk != nil && mk.Name == ownT1[0].Name {
			sawInRange = true
		}
		return true
	}); err != nil || sawInRange {
		t.Fatalf("stale ownedAllCache returned stood-in mock %s in RangePerTestMocksInWindow through old view after close (err=%v)", ownT1[0].Name, err)
	}
	if sessAfter, err := oldScope.GetSessionMocks(); err != nil || hasName(sessAfter, ownT1[0].Name) {
		t.Fatalf("stale sessionCache returned stood-in mock %s through old view after close (err=%v)", ownT1[0].Name, err)
	}
}

// TestExactViewReadCache_PerTestRestSharedShownNotAliasedOnKeyMove verifies
// that when len(own)==0, nothing is spent, and the tier key moves between
// keepPerTestFromShown and the cache store, exactPerTestTreeIn still returns a
// caller-isolated copy so overwriting element 0 never corrupts TreeDb's shared
// shown slice for another view.
func TestExactViewReadCache_PerTestRestSharedShownNotAliasedOnKeyMove(t *testing.T) {
	prevVerify := exactViewVerify.Swap(false)
	t.Cleanup(func() { exactViewVerify.Store(prevVerify) })

	base := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	w0 := &models.Mock{
		Name: "shared-shown-w0",
		Kind: models.MySQL,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(1 * time.Second),
			ResTimestampMock: base.Add(2 * time.Second),
			Metadata:         map[string]string{"lifetime": models.MetadataLifetimePerTest},
		},
		TestModeInfo: models.TestModeInfo{ID: 1, SortOrder: 1, Lifetime: models.LifetimePerTest},
	}
	w1 := &models.Mock{
		Name: "shared-shown-w1",
		Kind: models.MySQL,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(3 * time.Second),
			ResTimestampMock: base.Add(4 * time.Second),
			Metadata:         map[string]string{"lifetime": models.MetadataLifetimePerTest},
		},
		TestModeInfo: models.TestModeInfo{ID: 2, SortOrder: 2, Lifetime: models.LifetimePerTest},
	}

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SetMocksWithWindow([]*models.Mock{w0, w1}, nil, models.BaseTime, base.Add(time.Hour))
	mm.ServeExactWorker([]string{w0.Name, w1.Name})
	mm.ServeExactTest("T1", nil)

	hookFired := false
	hook := func() {
		hookFired = true
		mm.exact.claims.rev.Add(1)
	}
	prevHook := testHookAfterPerTestRestBuild.Swap(&hook)
	t.Cleanup(func() { testHookAfterPerTestRestBuild.Store(prevHook) })

	got1, err := mm.GetPerTestMocksInWindow()
	if err != nil {
		t.Fatalf("GetPerTestMocksInWindow(T1): %v", err)
	}
	if !hookFired {
		t.Fatal("expected testHookAfterPerTestRestBuild to fire")
	}
	if len(got1) != 2 || got1[0] == nil || got1[0].Name != w0.Name {
		t.Fatalf("T1 got unexpected slice: len=%d first=%v", len(got1), got1)
	}

	// Simulate a caller mutating its returned slice in place.
	got1[0] = nil

	// A second view reading the same shared TreeDb shown slice must still see w0 intact.
	testHookAfterPerTestRestBuild.Store(nil)
	mm.ServeExactTest("T2", nil)
	got2, err := mm.GetPerTestMocksInWindow()
	if err != nil {
		t.Fatalf("GetPerTestMocksInWindow(T2): %v", err)
	}
	if len(got2) != 2 || got2[0] == nil || got2[0].Name != w0.Name {
		t.Fatalf("caller mutation of T1 slice corrupted shared shown slice for T2: len=%d got2[0]=%v", len(got2), got2[0])
	}
}

// TestExactViewReadCache_TwoConcurrentMarkersVerify200Rounds runs 200 rounds
// where two goroutines concurrently mark/unmark exactView.spent and
// outsideState (markSpent, unmarkSpent, markInTests, unmarkInTests,
// markTrailUsed, unmarkTrailUsed) while readers hit all cached tier doors with
// exactViewVerify enabled under -race, proving the non-parity mutating counter
// never collapses to 0 when two markers overlap.
func TestExactViewReadCache_TwoConcurrentMarkersVerify200Rounds(t *testing.T) {
	prevVerify := exactViewVerify.Swap(true)
	t.Cleanup(func() { exactViewVerify.Store(prevVerify) })

	base := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	for round := 0; round < 200; round++ {
		w0 := &models.Mock{
			Name: fmt.Sprintf("m200-%d-w0", round),
			Kind: models.MySQL,
			Spec: models.MockSpec{
				ReqTimestampMock: base.Add(1 * time.Second),
				ResTimestampMock: base.Add(2 * time.Second),
				Metadata:         map[string]string{"lifetime": models.MetadataLifetimePerTest},
			},
			TestModeInfo: models.TestModeInfo{ID: 1, SortOrder: 1, Lifetime: models.LifetimePerTest},
		}
		w1 := &models.Mock{
			Name: fmt.Sprintf("m200-%d-w1", round),
			Kind: models.MySQL,
			Spec: models.MockSpec{
				ReqTimestampMock: base.Add(3 * time.Second),
				ResTimestampMock: base.Add(4 * time.Second),
				Metadata:         map[string]string{"lifetime": models.MetadataLifetimeSession},
			},
			TestModeInfo: models.TestModeInfo{ID: 2, SortOrder: 2, Lifetime: models.LifetimeSession},
		}
		w2 := &models.Mock{
			Name: fmt.Sprintf("m200-%d-w2", round),
			Kind: models.MySQL,
			Spec: models.MockSpec{
				ReqTimestampMock: base.Add(5 * time.Second),
				ResTimestampMock: base.Add(6 * time.Second),
				Metadata:         map[string]string{"lifetime": models.MetadataLifetimePerTest},
			},
			TestModeInfo: models.TestModeInfo{ID: 3, SortOrder: 3, Lifetime: models.LifetimePerTest},
		}

		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow([]*models.Mock{w0, w2}, []*models.Mock{w1}, models.BaseTime, base.Add(time.Hour))
		mm.ServeExactWorker([]string{w0.Name, w1.Name, w2.Name})
		mm.ServeExactTest("T1", nil)
		mm.prepareOutside()
		v := mm.exactView()
		st := mm.outsideNow()
		if v == nil || st == nil {
			mm.Close()
			t.Fatalf("round %d: expected exactView and outsideState", round)
		}

		// Warm caches before concurrent marking starts.
		_, _ = mm.GetPerTestMocksInWindow()
		_, _ = mm.GetUnFilteredMocks()
		_, _ = mm.GetSessionMocks()

		start := make(chan struct{})
		var wg sync.WaitGroup

		// Marker 1: marks view spent + outside inTests/spent.
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			v.markSpent(w0.Name)
			st.markInTests(w0.Name)
			st.markSpent(w1.Name)
			st.unmarkSpent(w1.Name)
		}()
		// Marker 2: concurrently marks/unmarks overlapping outsideState + view spent.
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			v.markSpent(w2.Name)
			st.markInTests(w2.Name)
			st.markTrailUsed(w1.Name)
			st.unmarkInTests(w2.Name)
			st.unmarkTrailUsed(w1.Name)
		}()
		// 2 concurrent readers pounding all cached tier doors with exactViewVerify=true.
		for r := 0; r < 2; r++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-start
				for j := 0; j < 8; j++ {
					switch (id + j) % 4 {
					case 0:
						_, _ = mm.GetPerTestMocksInWindow()
					case 1:
						_, _ = mm.GetUnFilteredMocks()
					case 2:
						_, _ = mm.GetSessionMocks()
					case 3:
						_ = mm.RangePerTestMocksInWindow(func(*models.Mock) bool { return true })
					}
				}
			}(r)
		}
		close(start)
		wg.Wait()

		if vm := v.mutating.Load(); vm != 0 {
			mm.Close()
			t.Fatalf("round %d: exactView.mutating left non-zero (%d)", round, vm)
		}
		if sm := st.mutating.Load(); sm != 0 {
			mm.Close()
			t.Fatalf("round %d: outsideState.mutating left non-zero (%d)", round, sm)
		}
		mm.Close()
	}
}
