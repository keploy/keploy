package proxy

import (
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

// Store-level tests for overlapping recorded tests: symmetric claiming between
// Owned, Concurrent, and pool-view Ahead slots; read repeats via cold-cache
// fallback in forward and reverse replay orders; write exhaustion; concurrent
// write claim race; and O(1) amortized skip of already-taken candidates.

func sliceColdSource(mocks []*models.Mock) agent.ColdCacheSource {
	return func(kind models.Kind, keys []string, visit func(agent.ColdCacheEntry) bool) error {
		for _, m := range mocks {
			if m == nil || m.Kind != kind {
				continue
			}
			for _, k := range keys {
				if !visit(agent.ColdCacheEntry{
					Name:       m.Name,
					RecordedAt: m.Spec.ReqTimestampMock,
					Key:        k,
					Load:       func() (*models.Mock, error) { return m.ShallowCopy(), nil },
				}) {
					return nil
				}
			}
		}
		return nil
	}
}

func TestExactOverlap_OwnedClaimHidesFromSiblingConcurrent(t *testing.T) {
	m1 := exactMock("m1", 0, models.LifetimePerTest)
	m2 := exactMock("m2", time.Second, models.LifetimePerTest)
	mm := stagedManager(t, []*models.Mock{m1, m2}, nil)
	mm.ServeExactPool("-", nil)

	// Test A owns both m1 and m2 (e.g., earliest-opened test of an overlap group)
	// and has no Concurrent candidates of its own.
	mm.ServeExactTest("A", []*models.Mock{m1, m2})
	pt, _ := mm.GetPerTestMocksInWindow()
	equalNames(t, "A view", pt, "m1", "m2")
	if !mm.DeleteFilteredMock(*pt[0]) {
		t.Fatal("A's consume of m1 was refused")
	}

	// Test B overlapped A and gets [m1, m2] as Concurrent candidates.
	// m1 was already consumed by A and must NOT be shown or servable to B.
	mm.ServeExactPool("-", nil)
	mm.ServeExactTestConcurrent("B", nil, []*models.Mock{m1, m2})
	pt, _ = mm.GetPerTestMocksInWindow()
	equalNames(t, "B view after A consumed m1", pt, "m2")
	if mm.DeleteFilteredMock(*m1.ShallowCopy()) {
		t.Fatal("B re-consumed m1 that A already consumed via Owned")
	}
	if !mm.DeleteFilteredMock(*pt[0]) {
		t.Fatal("B's consume of m2 was refused")
	}
}

func TestExactOverlap_ConcurrentClaimHidesFromOwnerOwned(t *testing.T) {
	m1 := exactMock("m1", 0, models.LifetimePerTest)
	m2 := exactMock("m2", time.Second, models.LifetimePerTest)
	mm := stagedManager(t, []*models.Mock{m1, m2}, nil)
	mm.ServeExactPool("-", nil)

	// Reverse replay order: B runs first and claims m2 via Concurrent.
	mm.ServeExactTestConcurrent("B", nil, []*models.Mock{m1, m2})
	pt, _ := mm.GetPerTestMocksInWindow()
	equalNames(t, "B view", pt, "m1", "m2")
	if !mm.DeleteFilteredMock(*pt[1]) {
		t.Fatal("B's consume of m2 was refused")
	}

	// A opens next with Owned=[m1, m2]: m2 was already taken by B and must be
	// hidden and refused from A's view so m2 is never answered twice.
	mm.ServeExactPool("-", nil)
	mm.ServeExactTest("A", []*models.Mock{m1, m2})
	pt, _ = mm.GetPerTestMocksInWindow()
	equalNames(t, "A view after B claimed m2", pt, "m1")
	if mm.DeleteFilteredMock(*m2.ShallowCopy()) {
		t.Fatal("A re-consumed m2 that B already claimed via Concurrent")
	}
	if !mm.DeleteFilteredMock(*pt[0]) {
		t.Fatal("A's consume of m1 was refused")
	}
}

func TestExactOverlap_PoolAheadRefusesAlreadyClaimedWrite(t *testing.T) {
	m1 := exactMock("m1", 0, models.LifetimePerTest)
	m2 := exactMock("m2", time.Second, models.LifetimePerTest)
	mm := stagedManager(t, []*models.Mock{m1, m2}, nil)
	mm.ServeExactPool("-", nil)

	// Overlapping sibling B runs first and claims m1 via Concurrent.
	mm.ServeExactTestConcurrent("B", nil, []*models.Mock{m1, m2})
	pt, _ := mm.GetPerTestMocksInWindow()
	if !mm.DeleteFilteredMock(*pt[0]) {
		t.Fatal("B failed to claim m1")
	}

	// Pool view opens ahead of A with Ahead=[m1, m2]: already-claimed m1 must
	// be hidden from pool-view reads (leaving only [m2]) and refused on consume.
	mm.ServeExactPool("-", nil, m1, m2)
	pt, _ = mm.GetPerTestMocksInWindow()
	equalNames(t, "pool-view Ahead after B claimed m1", pt, "m2")
	if mm.DeleteFilteredMock(*m1.ShallowCopy()) {
		t.Fatal("pool-view Ahead double-served m1 already claimed by B")
	}
	if !mm.DeleteFilteredMock(*m2.ShallowCopy()) {
		t.Fatal("pool-view Ahead refused unclaimed m2")
	}

	// When A opens, m1 is taken by B and m2 was carried as consumed in the gap,
	// so neither can be served again.
	mm.ServeExactTest("A", []*models.Mock{m1, m2})
	if rem, _ := mm.GetPerTestMocksInWindow(); len(rem) != 0 {
		t.Fatalf("A view = %v, want empty", exactNames(rem))
	}
}

// When an ahead answer carried into a test view loses a claimOwned race to a
// concurrent sibling, the rollback must drop its index from v.order so neither
// ConsumedTestMocks nor ExactTestOutcome reports the refused mock as consumed.
func TestExactOverlap_CarryRollbackDropsFromOrder(t *testing.T) {
	m1 := exactMock("m1", 0, models.LifetimePerTest)
	m2 := exactMock("m2", time.Second, models.LifetimePerTest)
	mm := stagedManager(t, []*models.Mock{m1, m2}, nil)
	mm.ServeExactPool("-", nil, m1, m2)

	// Gap serves m1 as an ahead answer.
	if !mm.DeleteFilteredMock(*m1.ShallowCopy()) {
		t.Fatal("pool-view Ahead failed to serve m1")
	}
	// Simulate concurrent sibling B winning the shared claim on m1 before A's
	// install acquires claimOwned.
	mm.exact.claims.claim(mm.stagingEpoch.Load(), "m1", "B")

	// Opening A rolls back the carried consume of m1.
	mm.ServeExactTest("A", []*models.Mock{m1, m2})
	if got := mm.ConsumedTestMocks(); len(got) != 0 {
		t.Fatalf("ConsumedTestMocks after rollback = %v, want empty", exactNames(got))
	}
	gotTest, gotConsumed, gotUnconsumed, ok := mm.ExactTestOutcome()
	if !ok || gotTest != "A" {
		t.Fatalf("ExactTestOutcome() = (test=%q, ok=%v), want (A, true)", gotTest, ok)
	}
	if len(gotConsumed) != 0 {
		t.Fatalf("ExactTestOutcome consumed after rollback = %v, want empty", gotConsumed)
	}
	if len(gotUnconsumed) != 2 {
		t.Fatalf("ExactTestOutcome unconsumed after rollback = %v, want [m1 m2]", gotUnconsumed)
	}
	// m2 remains available to A.
	pt, _ := mm.GetPerTestMocksInWindow()
	equalNames(t, "A view after m1 rollback", pt, "m2")
	if !mm.DeleteFilteredMock(*pt[0]) {
		t.Fatal("A failed to consume m2")
	}
}

func TestExactOverlap_ReadRepeatAfterSiblingClaimViaColdCache(t *testing.T) {
	registerTestColdHTTPKeys(t)
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	t.Run("forward_owner_then_sibling", func(t *testing.T) {
		mRead := makeColdHTTPMock("m-read", "http://svc.local/items/1", `{"id":1}`, base.Add(10*time.Millisecond))
		mm := stagedManager(t, []*models.Mock{mRead}, nil)
		mm.SetColdCacheSource(sliceColdSource([]*models.Mock{mRead}))
		mm.SetColdCacheOwners(map[string]string{"m-read": "A"}, []string{"A", "B"}, nil, false)
		mm.ServeExactPool("-", nil)

		// A runs first and consumes the group's single read recording via Owned.
		mm.ServeExactTest("A", []*models.Mock{mRead})
		pt, _ := mm.GetPerTestMocksInWindow()
		if len(pt) != 1 || !mm.DeleteFilteredMock(*pt[0]) {
			t.Fatalf("A failed to consume m-read")
		}

		// B runs second with m-read in Concurrent: m-read is taken by A, so
		// unanswered is empty and ColdCacheReadPool offers m-read as read repeat.
		mm.ServeExactPool("-", nil)
		mm.ServeExactTestConcurrent("B", nil, []*models.Mock{mRead})
		if pt, _ := mm.GetPerTestMocksInWindow(); len(pt) != 0 {
			t.Fatalf("B should not see taken m-read in unanswered, got %v", exactNames(pt))
		}
		set, ok := mm.ColdCacheReadPool(models.HTTP, []string{"GET http://svc.local/items/1"})
		if !ok {
			t.Fatal("ColdCacheReadPool returned ok=false for B")
		}
		var gotNames []string
		set.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
			gotNames = append(gotNames, c.Name)
			return true
		})
		if len(gotNames) != 1 || gotNames[0] != "m-read" {
			t.Fatalf("B ColdCacheReadPool eligible = %v, want [m-read]", gotNames)
		}
	})

	t.Run("reverse_sibling_then_owner", func(t *testing.T) {
		mRead := makeColdHTTPMock("m-read", "http://svc.local/items/1", `{"id":1}`, base.Add(10*time.Millisecond))
		mm := stagedManager(t, []*models.Mock{mRead}, nil)
		mm.SetColdCacheSource(sliceColdSource([]*models.Mock{mRead}))
		mm.SetColdCacheOwners(map[string]string{"m-read": "A"}, []string{"A", "B"}, nil, false)
		mm.ServeExactPool("-", nil)

		// B runs first and consumes the group's single read recording via Concurrent.
		mm.ServeExactTestConcurrent("B", nil, []*models.Mock{mRead})
		pt, _ := mm.GetPerTestMocksInWindow()
		if len(pt) != 1 || !mm.DeleteFilteredMock(*pt[0]) {
			t.Fatalf("B failed to consume m-read")
		}

		// A (the listed owner) runs second: m-read is taken by B, so unanswered
		// is empty and ColdCacheReadPool still offers m-read to A as read repeat.
		mm.ServeExactPool("-", nil)
		mm.ServeExactTest("A", []*models.Mock{mRead})
		if pt, _ := mm.GetPerTestMocksInWindow(); len(pt) != 0 {
			t.Fatalf("A should not see taken m-read in unanswered, got %v", exactNames(pt))
		}
		set, ok := mm.ColdCacheReadPool(models.HTTP, []string{"GET http://svc.local/items/1"})
		if !ok {
			t.Fatal("ColdCacheReadPool returned ok=false for A")
		}
		var gotNames []string
		set.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
			gotNames = append(gotNames, c.Name)
			return true
		})
		if len(gotNames) != 1 || gotNames[0] != "m-read" {
			t.Fatalf("A ColdCacheReadPool eligible = %v, want [m-read]", gotNames)
		}
	})
}

func TestExactOverlap_WriteTakesNextUnusedThenRefusesThird(t *testing.T) {
	w1 := exactMock("w1", 0, models.LifetimePerTest)
	w2 := exactMock("w2", time.Second, models.LifetimePerTest)
	mm := stagedManager(t, []*models.Mock{w1, w2}, nil)
	mm.ServeExactPool("-", nil)

	// A (owner) takes w1.
	mm.ServeExactTest("A", []*models.Mock{w1, w2})
	pt, _ := mm.GetPerTestMocksInWindow()
	equalNames(t, "A view", pt, "w1", "w2")
	if !mm.DeleteFilteredMock(*pt[0]) {
		t.Fatal("A failed to consume w1")
	}

	// B (overlap sibling) sees only w2 and takes w2.
	mm.ServeExactPool("-", nil)
	mm.ServeExactTestConcurrent("B", nil, []*models.Mock{w1, w2})
	pt, _ = mm.GetPerTestMocksInWindow()
	equalNames(t, "B view", pt, "w2")
	if !mm.DeleteFilteredMock(*pt[0]) {
		t.Fatal("B failed to consume w2")
	}

	// C (third sibling) sees zero unused writes and cannot consume either w1 or w2.
	mm.ServeExactPool("-", nil)
	mm.ServeExactTestConcurrent("C", nil, []*models.Mock{w1, w2})
	pt, _ = mm.GetPerTestMocksInWindow()
	if len(pt) != 0 {
		t.Fatalf("C view = %v, want empty (all writes exhausted)", exactNames(pt))
	}
	if mm.DeleteFilteredMock(*w1.ShallowCopy()) || mm.DeleteFilteredMock(*w2.ShallowCopy()) {
		t.Fatal("C consumed an already-used write")
	}
}

// No write recording is ever given out twice, even when 10 parallel callers
// ask at the same moment across 20 repeats (run under -race).
func TestExactOverlap_ConcurrentWriteClaimRace_10Parallel_20Repeats(t *testing.T) {
	const (
		parallel = 10
		repeats  = 20
	)
	for rep := 0; rep < repeats; rep++ {
		w := exactMock("w-race", 0, models.LifetimePerTest)
		mm := stagedManager(t, []*models.Mock{w}, nil)
		mm.ServeExactPool("-", nil)
		mm.ServeExactTestConcurrent("T-race", nil, []*models.Mock{w})
		start := make(chan struct{})
		wins := make(chan int, parallel)
		for g := 0; g < parallel; g++ {
			go func() {
				<-start
				if mm.DeleteFilteredMock(*w.ShallowCopy()) {
					wins <- 1
				} else {
					wins <- 0
				}
			}()
		}
		close(start)
		total := 0
		for g := 0; g < parallel; g++ {
			total += <-wins
		}
		if total != 1 {
			t.Fatalf("repeat %d: write recording was served %d times across %d concurrent callers, want exactly 1", rep, total, parallel)
		}
		mm.ServeExactPool("-", nil)
		mm.ServeExactTest("T-owner", []*models.Mock{w})
		start2 := make(chan struct{})
		wins2 := make(chan int, parallel)
		for g := 0; g < parallel; g++ {
			go func() {
				<-start2
				if mm.DeleteFilteredMock(*w.ShallowCopy()) {
					wins2 <- 1
				} else {
					wins2 <- 0
				}
			}()
		}
		close(start2)
		total2 := 0
		for g := 0; g < parallel; g++ {
			total2 += <-wins2
		}
		if total2 != 0 {
			t.Fatalf("repeat %d: already-claimed write was served %d more times in T-owner, want 0", rep, total2)
		}
	}
}

// When a long-spanning test opens after earlier overlapping tests claimed all
// 10,000 shared candidates, liveList path-compresses past them in one pass and
// unspentFrom advances nextFrom in O(1) so subsequent reads do zero full scans.
func TestExactOverlap_LongSpanningViewSkipsTakenInO1(t *testing.T) {
	const total = 2000
	mocks := make([]*models.Mock, total)
	for i := 0; i < total; i++ {
		mocks[i] = exactMock(fmt.Sprintf("m-%d", i), time.Duration(i)*time.Millisecond, models.LifetimePerTest)
	}
	mm := stagedManager(t, mocks, nil)
	mm.ServeExactPool("-", nil)

	// Earlier short test claims all mocks via Owned.
	mm.ServeExactTest("T-short", mocks)
	for _, m := range mocks {
		if !mm.DeleteFilteredMock(*m.ShallowCopy()) {
			t.Fatalf("T-short failed to consume %s", m.Name)
		}
	}

	// Long spanning test opens with all mocks as Concurrent candidates.
	mm.ServeExactPool("-", nil)
	mm.ServeExactTestConcurrent("T-long", nil, mocks)

	// First read compresses liveList past all taken entries.
	if pt, _ := mm.GetPerTestMocksInWindow(); len(pt) != 0 {
		t.Fatalf("T-long 1st read = %d mocks, want 0", len(pt))
	}
	// Subsequent 50 reads must visit at most 1 link jump each (total <= 100),
	// never re-scanning all 2,000 entries.
	before := unansweredVisited.Load()
	for r := 0; r < 50; r++ {
		if pt, _ := mm.GetPerTestMocksInWindow(); len(pt) != 0 {
			t.Fatalf("T-long repeat read %d = %d mocks, want 0", r, len(pt))
		}
	}
	delta := unansweredVisited.Load() - before
	if delta > 100 {
		t.Fatalf("50 repeat reads visited %d positions (want <= 100 via path-compressed skip of taken entries)", delta)
	}

	// unspentFrom must skip taken entries without advancing nextFrom past
	// non-consumed entries (preserving its invariant if stagingEpoch moves).
	v := mm.exactView()
	_, nextFrom, ok := v.unspentFrom(nil, nil, 0)
	if ok || nextFrom != 0 {
		t.Fatalf("unspentFrom = (nextFrom=%d, ok=%v), want (nextFrom=0, ok=false)", nextFrom, ok)
	}
}

// When stagingEpoch advances while a view with install-time v.taken is still
// open, liveList skip links reset and takenByOther/unspentFrom expose the
// released entries again.
func TestExactOverlap_TakenRespectsStagingEpochBump(t *testing.T) {
	m1 := exactMock("m1", 0, models.LifetimePerTest)
	m2 := exactMock("m2", time.Second, models.LifetimePerTest)
	mm := stagedManager(t, []*models.Mock{m1, m2}, nil)
	mm.ServeExactPool("-", nil)

	mm.ServeExactTest("A", []*models.Mock{m1, m2})
	if !mm.DeleteFilteredMock(*m1.ShallowCopy()) || !mm.DeleteFilteredMock(*m2.ShallowCopy()) {
		t.Fatal("A failed to consume m1, m2")
	}

	mm.ServeExactPool("-", nil)
	mm.ServeExactTestConcurrent("B", nil, []*models.Mock{m1, m2})
	// First read compresses liveList past v.taken.
	if pt, _ := mm.GetPerTestMocksInWindow(); len(pt) != 0 {
		t.Fatalf("B before epoch bump = %v, want empty", exactNames(pt))
	}
	v := mm.exactView()
	if _, nextFrom, ok := v.unspentFrom(nil, nil, 0); ok || nextFrom != 0 {
		t.Fatalf("unspentFrom before epoch bump = (nextFrom=%d, ok=%v), want (0, false)", nextFrom, ok)
	}

	// Bump stagingEpoch while B's view is still open: claims of the prior
	// staging are given back, so m1 and m2 must show again in every read path.
	mm.stagingEpoch.Add(1)
	pt, _ := mm.GetPerTestMocksInWindow()
	equalNames(t, "B after epoch bump (GetPerTestMocksInWindow)", pt, "m1", "m2")
	var ranged []*models.Mock
	_ = mm.RangePerTestMocksInWindow(func(mk *models.Mock) bool {
		ranged = append(ranged, mk)
		return true
	})
	equalNames(t, "B after epoch bump (RangePerTestMocksInWindow)", ranged, "m1", "m2")
	if idx, nextFrom, ok := v.unspentFrom(nil, nil, 0); !ok || idx != 0 || nextFrom != 0 {
		t.Fatalf("unspentFrom after epoch bump = (%d, %d, %v), want (0, 0, true)", idx, nextFrom, ok)
	}
}
