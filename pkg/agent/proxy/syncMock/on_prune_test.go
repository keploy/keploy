package manager

import (
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils/stall"
	"go.uber.org/zap"
)

const onPruneCopyKind models.Kind = "OnPruneCopyServed"

func pruneTestMockAt(at time.Time, tag string) *models.Mock {
	mk := httpMockAt(at)
	mk.ConnectionID = "conn-" + tag
	mk.Spec.Metadata = map[string]string{
		"prune_tag":       tag,
		"keploy_mock_pod": "pod-" + tag,
	}
	return mk
}

func registerOnPruneCopyServed(t *testing.T) {
	t.Helper()
	RegisterServedByCopy(onPruneCopyKind, func(mock *models.Mock) (string, bool) {
		switch k := mock.Spec.Metadata["copy_key"]; k {
		case "":
			return "", false
		case "none":
			return "", true
		default:
			return k, true
		}
	})
	t.Cleanup(func() { RegisterServedByCopy(onPruneCopyKind, nil) })
}

func copyServedPerTestMockAt(at time.Time, tag, copyKey string) *models.Mock {
	mk := pruneTestMockAt(at, tag)
	mk.Kind = onPruneCopyKind
	mk.Spec.Metadata["copy_key"] = copyKey
	return mk
}

type pruneEvent struct {
	mock   *models.Mock
	reason PruneReason
}

type pruneCollector struct {
	mu     sync.Mutex
	events []pruneEvent
}

func (c *pruneCollector) callback() func(*models.Mock, PruneReason) {
	return func(mk *models.Mock, reason PruneReason) {
		c.mu.Lock()
		c.events = append(c.events, pruneEvent{mock: mk, reason: reason})
		c.mu.Unlock()
	}
}

func (c *pruneCollector) eventsSnapshot() []pruneEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]pruneEvent, len(c.events))
	copy(out, c.events)
	return out
}

func (c *pruneCollector) snapshot() []*models.Mock {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*models.Mock, len(c.events))
	for i, ev := range c.events {
		out[i] = ev.mock
	}
	return out
}

type dropCollector struct {
	mu    sync.Mutex
	mocks []*models.Mock
}

func (c *dropCollector) callback() func(*models.Mock) {
	return func(mk *models.Mock) {
		c.mu.Lock()
		c.mocks = append(c.mocks, mk)
		c.mu.Unlock()
	}
}

func (c *dropCollector) snapshot() []*models.Mock {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*models.Mock, len(c.mocks))
	copy(out, c.mocks)
	return out
}

type pruneAttrKey struct {
	at     int64
	connID string
	tag    string
}

func attrKeyOf(mk *models.Mock) (pruneAttrKey, bool) {
	if mk == nil {
		return pruneAttrKey{}, false
	}
	tag := mk.Spec.Metadata["prune_tag"]
	if tag == "" && mk.ConnectionID == "" && mk.Spec.ReqTimestampMock.IsZero() {
		return pruneAttrKey{}, false
	}
	return pruneAttrKey{
		at:     mk.Spec.ReqTimestampMock.UnixNano(),
		connID: mk.ConnectionID,
		tag:    tag,
	}, true
}

func hasPruneTag(got []*models.Mock, tag string) bool {
	for _, mk := range got {
		if mk != nil && mk.Spec.Metadata["prune_tag"] == tag {
			return true
		}
	}
	return false
}

func reasonForTag(events []pruneEvent, tag string) (PruneReason, bool) {
	for _, ev := range events {
		if ev.mock != nil && ev.mock.Spec.Metadata["prune_tag"] == tag {
			return ev.reason, true
		}
	}
	return "", false
}

// assertDisjointPruneDrop verifies that no identified mock fires OnPrune or
// OnDrop twice, and that OnPrune and OnDrop are strictly disjoint by pointer
// identity, attribution tuple, and timestamp (catching original *models.Mock
// vs deferredCutStub(mk) and compact/fail-closed point stubs).
func assertDisjointPruneDrop(t *testing.T, pruned, dropped []*models.Mock) {
	t.Helper()
	seenPrunePtr := make(map[*models.Mock]struct{}, len(pruned))
	seenPruneAttr := make(map[pruneAttrKey]struct{}, len(pruned))
	seenPruneTS := make(map[int64]struct{}, len(pruned))
	for _, mk := range pruned {
		k, ok := attrKeyOf(mk)
		identified := ok && (k.tag != "" || k.connID != "")
		if identified {
			if _, dup := seenPrunePtr[mk]; dup {
				t.Fatalf("OnPrune fired more than once for mock pointer %p", mk)
			}
			if _, dup := seenPruneAttr[k]; dup {
				t.Fatalf("OnPrune fired more than once for mock attribution %+v", k)
			}
			seenPruneAttr[k] = struct{}{}
		}
		seenPrunePtr[mk] = struct{}{}
		if ok && k.at != 0 {
			seenPruneTS[k.at] = struct{}{}
		}
	}
	seenDropAttr := make(map[pruneAttrKey]struct{}, len(dropped))
	for _, mk := range dropped {
		if _, both := seenPrunePtr[mk]; both {
			t.Fatalf("OnPrune and OnDrop both fired for mock pointer %p", mk)
		}
		if k, ok := attrKeyOf(mk); ok {
			if k.tag != "" || k.connID != "" {
				if _, both := seenPruneAttr[k]; both {
					t.Fatalf("OnPrune and OnDrop both fired for mock attribution %+v", k)
				}
				if _, dup := seenDropAttr[k]; dup {
					t.Fatalf("OnDrop fired more than once for mock attribution %+v", k)
				}
				seenDropAttr[k] = struct{}{}
			}
			// Fail-closed evicted spans and compact point stubs carry ReqTimestampMock.
			if k.connID == "" && k.tag == "" && k.at != 0 {
				if _, both := seenPruneTS[k.at]; both {
					t.Fatalf("OnPrune and fail-closed OnDrop both fired for timestamp %d", k.at)
				}
			}
		}
	}
}

func TestOnPruneDuplicateLeftoverResolveRangeAndDeleteBefore(t *testing.T) {
	t.Parallel()

	t.Run("ResolveRange duplicate vs kept", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		t0 := time.Now().Add(-2 * time.Second)
		dup1 := pruneTestMockAt(t0.Add(10*time.Millisecond), "dup-1")
		dup2 := pruneTestMockAt(t0.Add(20*time.Millisecond), "dup-2")
		kept := pruneTestMockAt(t0.Add(250*time.Millisecond), "kept-1")

		mgr.AddMock(dup1)
		mgr.AddMock(dup2)
		mgr.AddMock(kept)

		mgr.ResolveRange(t0, t0.Add(100*time.Millisecond), "dup-tc", false, false)

		events := prunedCol.eventsSnapshot()
		pruned := prunedCol.snapshot()
		dropped := droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		if len(pruned) != 2 || pruned[0] != dup1 || pruned[1] != dup2 {
			t.Fatalf("OnPrune got %v, want exact pointers [%p, %p]", pruned, dup1, dup2)
		}
		if events[0].reason != PruneReasonDuplicate || events[1].reason != PruneReasonDuplicate {
			t.Fatalf("duplicate ResolveRange reasons = (%q, %q), want %q", events[0].reason, events[1].reason, PruneReasonDuplicate)
		}
		if len(dropped) != 0 {
			t.Fatalf("OnDrop fired %d times on duplicate leftovers, want 0", len(dropped))
		}
		if pruned[0].Spec.Metadata["prune_tag"] != "dup-1" || pruned[1].Spec.Metadata["prune_tag"] != "dup-2" {
			t.Fatalf("pruned mock metadata mutated: got %q, %q", pruned[0].Spec.Metadata["prune_tag"], pruned[1].Spec.Metadata["prune_tag"])
		}
		if sent := sentMocks(out); len(sent) != 0 {
			t.Fatalf("duplicate ResolveRange sent %d mocks, want 0", len(sent))
		}

		// Kept window must emit its mock and never fire OnPrune or OnDrop.
		mgr.ResolveRange(t0.Add(200*time.Millisecond), t0.Add(300*time.Millisecond), "kept-tc", true, false)

		if got := len(prunedCol.snapshot()); got != 2 {
			t.Fatalf("kept ResolveRange fired OnPrune: total=%d, want 2", got)
		}
		if got := len(droppedCol.snapshot()); got != 0 {
			t.Fatalf("kept ResolveRange fired OnDrop: total=%d, want 0", got)
		}
		if sent := sentMocks(out); len(sent) != 1 || sent[0] != kept {
			t.Fatalf("kept ResolveRange sent %v, want [%p]", sent, kept)
		}
	})

	t.Run("DeleteMocksStrictlyBefore", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		t0 := time.Now().Add(-2 * time.Second)
		// Establish a resolved kept window so its late mock is rescued, not pruned.
		mgr.ResolveRange(t0.Add(50*time.Millisecond), t0.Add(100*time.Millisecond), "kept-1", true, false)

		beforeDup := pruneTestMockAt(t0.Add(10*time.Millisecond), "before-dup")
		lateKept := pruneTestMockAt(t0.Add(75*time.Millisecond), "late-kept")
		afterHorizon := pruneTestMockAt(t0.Add(500*time.Millisecond), "after-horizon")

		mgr.AddMock(beforeDup)
		mgr.AddMock(lateKept)
		mgr.AddMock(afterHorizon)

		mgr.DeleteMocksStrictlyBefore(t0.Add(200 * time.Millisecond))

		events := prunedCol.eventsSnapshot()
		pruned := prunedCol.snapshot()
		dropped := droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		if len(pruned) != 1 || pruned[0] != beforeDup || events[0].reason != PruneReasonDuplicate {
			t.Fatalf("DeleteMocksStrictlyBefore OnPrune got %v, want [%p] with %q", events, beforeDup, PruneReasonDuplicate)
		}
		if len(dropped) != 0 {
			t.Fatalf("DeleteMocksStrictlyBefore OnDrop got %d, want 0", len(dropped))
		}
		if pruned[0].Spec.Metadata["prune_tag"] != "before-dup" {
			t.Fatalf("pruned mock metadata = %q, want before-dup", pruned[0].Spec.Metadata["prune_tag"])
		}
		if sent := sentMocks(out); len(sent) != 1 || sent[0] != lateKept {
			t.Fatalf("late kept mock not rescued: sent %v, want [%p]", sent, lateKept)
		}
		if _, _, _, bufLen := mgr.GetDropStats(); bufLen != 1 {
			t.Fatalf("buffer size = %d, want 1 (afterHorizon retained)", bufLen)
		}
	})
}

func TestOnPruneOutsideAnyWindowPastStaleHorizon(t *testing.T) {
	t.Parallel()

	t.Run("non-deferred stale cutoff fires OnDrop only", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		stale1 := pruneTestMockAt(now.Add(-StaleHorizon-2*time.Second), "stale-1")
		recent := pruneTestMockAt(now.Add(-time.Second), "recent")
		mgr.AddMock(stale1)
		mgr.AddMock(recent)

		mgr.ResolveRange(now.Add(-100*time.Millisecond), now, "later-kept", true, false)

		pruned := prunedCol.snapshot()
		dropped := droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		if len(pruned) != 0 {
			t.Fatalf("non-deferred stale cutoff in ResolveRange fired OnPrune %d times, want 0", len(pruned))
		}
		if len(dropped) != 1 || dropped[0] != stale1 {
			t.Fatalf("non-deferred stale cutoff in ResolveRange OnDrop got %v, want [%p]", dropped, stale1)
		}

		// Advance clock so recent becomes stale, then sweep via SweepStaleMocks.
		now = now.Add(StaleHorizon + time.Second)
		mgr.SweepStaleMocks()

		pruned = prunedCol.snapshot()
		dropped = droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		if len(pruned) != 0 {
			t.Fatalf("non-deferred SweepStaleMocks fired OnPrune %d times, want 0", len(pruned))
		}
		if len(dropped) != 2 || dropped[1] != recent {
			t.Fatalf("non-deferred SweepStaleMocks OnDrop got %v, want second element %p", dropped, recent)
		}
	})

	t.Run("NoteDiscardedWindow with CanDeferCutDrop false fires OnDrop only", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }
		mgr.SetCanDeferCutDrop(func(*models.Mock) bool { return false })

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		dStart := now.Add(-StaleHorizon - 5*time.Second)
		dEnd := dStart.Add(200 * time.Millisecond)
		mgr.NoteDiscardedWindow(dStart, dEnd)

		mk := pruneTestMockAt(dStart.Add(50*time.Millisecond), "defer-refused")
		mgr.AddMock(mk)

		mgr.SweepStaleMocks()
		mgr.NoteStop(now)
		mgr.EndStoppedRecording()

		pruned := prunedCol.snapshot()
		dropped := droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		if len(pruned) != 0 {
			t.Fatalf("defer-refused stale cutoff fired OnPrune %d times, want 0", len(pruned))
		}
		if len(dropped) != 1 || dropped[0] != mk {
			t.Fatalf("defer-refused stale cutoff OnDrop got %v, want [%p]", dropped, mk)
		}
	})
}

// Not parallel: registers copy-served kind in package-global registry.
func TestOnPruneNeededByNoneOutsideWindow(t *testing.T) {
	registerOnPruneCopyServed(t)

	t.Run("neededByNone stale cut fires PruneReasonOutsideWindow inside and outside discarded span", func(t *testing.T) {
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		// Deliver a copy of key "k1" at tCopy so later stale cuts of key "k1" are neededByNone.
		tCopy := now.Add(-StaleHorizon - 10*time.Second)
		firstCopy := copyServedPerTestMockAt(tCopy, "copy-first", "k1")
		mgr.AddMock(firstCopy)
		mgr.ResolveRange(tCopy.Add(-time.Millisecond), tCopy.Add(time.Millisecond), "kept-copy", true, false)
		_ = sentMocks(out)

		// 1. Outside any discarded span: neededByNone via delivered copy ("k1") and via empty key ("none").
		staleOutsideCopy := copyServedPerTestMockAt(tCopy.Add(2*time.Second), "nbn-outside-copy", "k1")
		staleOutsideNone := copyServedPerTestMockAt(tCopy.Add(3*time.Second), "nbn-outside-none", "none")

		// 2. Inside a discarded span: neededByNone via empty key ("none").
		dStart := tCopy.Add(4 * time.Second)
		mgr.NoteDiscardedWindow(dStart, dStart.Add(200*time.Millisecond))
		staleInsideNone := copyServedPerTestMockAt(dStart.Add(50*time.Millisecond), "nbn-inside-none", "none")

		// 3. Control mock with unknown key "k2" outside discarded span: still fires OnDrop only.
		staleNeeded := copyServedPerTestMockAt(tCopy.Add(5*time.Second), "needed-k2", "k2")

		mgr.AddMock(staleOutsideCopy)
		mgr.AddMock(staleOutsideNone)
		mgr.AddMock(staleInsideNone)
		mgr.AddMock(staleNeeded)
		mgr.SweepStaleMocks()

		events := prunedCol.eventsSnapshot()
		pruned := prunedCol.snapshot()
		dropped := droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)

		if len(pruned) != 3 {
			t.Fatalf("neededByNone OnPrune count = %d, want 3; events=%+v", len(pruned), events)
		}
		for _, tag := range []string{"nbn-outside-copy", "nbn-outside-none", "nbn-inside-none"} {
			r, ok := reasonForTag(events, tag)
			if !ok || r != PruneReasonOutsideWindow {
				t.Fatalf("tag %q reason=(%q, %v), want (%q, true)", tag, r, ok, PruneReasonOutsideWindow)
			}
		}
		if len(dropped) != 1 || dropped[0] != staleNeeded {
			t.Fatalf("OnDrop got %v, want only [%p]", dropped, staleNeeded)
		}
	})

	t.Run("neededByNone stale cut from givenUp hold still classifies as PruneReasonOutsideWindow", func(t *testing.T) {
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		wStart := now.Add(-StaleHorizon - 5*time.Second)
		w := mgr.OpenWindow(wStart, nil)
		mk := copyServedPerTestMockAt(wStart.Add(50*time.Millisecond), "nbn-givenup", "none")
		mgr.AddMock(mk)
		mgr.SweepStaleMocks()
		if got := heldCount(mgr); got != 1 {
			t.Fatalf("heldCount = %d, want 1", got)
		}

		mgr.NoteStop(now)
		mgr.EndStoppedRecording()
		w.Close()

		events := prunedCol.eventsSnapshot()
		pruned := prunedCol.snapshot()
		dropped := droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		if len(pruned) != 1 || pruned[0] != mk || events[0].reason != PruneReasonOutsideWindow {
			t.Fatalf("givenUp neededByNone OnPrune got %+v, want [%p] with %q", events, mk, PruneReasonOutsideWindow)
		}
		if len(dropped) != 0 || mgr.DropBreakdown().TotalUncountedDrops() != 0 {
			t.Fatalf("givenUp neededByNone should not fire OnDrop or DropBreakdown: onDrop=%d breakdown=%+v", len(dropped), mgr.DropBreakdown())
		}
	})

	t.Run("unset OnPrune preserves OnDrop on neededByNone stale cut outside discarded span", func(t *testing.T) {
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var droppedCol dropCollector
		mgr.OnDrop(droppedCol.callback())
		// OnPrune deliberately unset.

		mk := copyServedPerTestMockAt(now.Add(-StaleHorizon-2*time.Second), "nbn-unset", "none")
		mgr.AddMock(mk)
		mgr.SweepStaleMocks()

		if dropped := droppedCol.snapshot(); len(dropped) != 1 || dropped[0] != mk {
			t.Fatalf("unset OnPrune neededByNone OnDrop got %v, want [%p]", dropped, mk)
		}
	})
}

func TestOnPruneUnsetPreservesOnDropBehavior(t *testing.T) {
	t.Parallel()

	t.Run("unset OnPrune EndStoppedRecording then FlushDeferredCutDrops fires OnDrop", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var droppedCol dropCollector
		mgr.OnDrop(droppedCol.callback())
		// OnPrune deliberately unset.

		dStart := now.Add(-StaleHorizon - 5*time.Second)
		dEnd := dStart.Add(200 * time.Millisecond)
		mgr.NoteDiscardedWindow(dStart, dEnd)
		mk := pruneTestMockAt(dStart.Add(50*time.Millisecond), "unset-stop-flush")
		mgr.AddMock(mk)
		mgr.SweepStaleMocks()

		if got := len(droppedCol.snapshot()); got != 0 {
			t.Fatalf("OnDrop before EndStoppedRecording = %d, want 0", got)
		}

		mgr.NoteStop(now)
		mgr.EndStoppedRecording()
		mgr.FlushDeferredCutDrops()

		if got := len(droppedCol.snapshot()); got != 1 {
			t.Fatalf("unset OnPrune EndStoppedRecording+FlushDeferredCutDrops OnDrop = %d, want 1", got)
		}
	})

	t.Run("unset OnPrune pressure then EndStoppedRecording then FlushDeferredCutDrops fires OnDrop", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var droppedCol dropCollector
		mgr.OnDrop(droppedCol.callback())
		// OnPrune deliberately unset.

		dStart := now.Add(-StaleHorizon - 5*time.Second)
		dEnd := dStart.Add(200 * time.Millisecond)
		mgr.NoteDiscardedWindow(dStart, dEnd)
		mgr.AddMock(pruneTestMockAt(dStart.Add(50*time.Millisecond), "unset-press-stop-flush"))
		mgr.SweepStaleMocks()

		mgr.SetMemoryPressure(true)
		mgr.SetMemoryPressure(false)
		mgr.NoteStop(now)
		mgr.EndStoppedRecording()
		mgr.FlushDeferredCutDrops()

		if got := len(droppedCol.snapshot()); got != 1 {
			t.Fatalf("unset OnPrune pressure+EndStoppedRecording+FlushDeferredCutDrops OnDrop = %d, want 1", got)
		}
	})
}

func TestOnPruneDeferredCutLifecycle(t *testing.T) {
	t.Parallel()

	t.Run("CheckedBefore keeps deferred cut armed so late kept test fires OnDrop and never OnPrune", func(t *testing.T) {
		t.Parallel()
		for _, checked := range []bool{false, true} {
			t.Run(fmt.Sprintf("checkedBefore=%v", checked), func(t *testing.T) {
				t.Parallel()
				out := make(chan *models.Mock, 16)
				maps := make(chan models.TestMockMapping, 16)
				mgr := openWindowManager(out, maps)

				now := time.Now().Round(0)
				mgr.clock = func() time.Time { return now }

				var prunedCol pruneCollector
				var droppedCol dropCollector
				mgr.OnPrune(prunedCol.callback())
				mgr.OnDrop(droppedCol.callback())

				d1 := now.Add(-StaleHorizon - 5*time.Second)
				mgr.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
				e1 := pruneTestMockAt(d1.Add(50*time.Millisecond), "late-kept-e1")
				mgr.AddMock(e1)
				mgr.SweepStaleMocks()

				if checked {
					// Hold's earliest held start advances past e1 while a long kept
					// request with an earlier start is still in flight: CheckedBefore
					// compacts e1 out of the stub buffer into pendingPrunes (freeing
					// deferredCutBytes) without firing OnPrune.
					mgr.CheckedBefore(d1.Add(250 * time.Millisecond))
					if got := len(prunedCol.snapshot()); got != 0 {
						t.Fatalf("CheckedBefore fired OnPrune prematurely: got %d, want 0", got)
					}
					mgr.sharedLossMu.Lock()
					stubBytes := mgr.deferredCutBytes
					pendingN := mgr.pendingPrunes.totalCount()
					mgr.sharedLossMu.Unlock()
					if stubBytes != 0 || pendingN != 1 {
						t.Fatalf("after CheckedBefore: deferredCutBytes=%d pendingPrunes=%d, want 0 and 1", stubBytes, pendingN)
					}
				}

				sent := mgr.SendingTestCase("long-kept", d1.Add(-3*time.Second), d1.Add(time.Second))
				if sent {
					t.Fatalf("expected late kept test overlapping cutLost to be refused")
				}

				// Ending the recording afterward must NOT fire OnPrune for e1.
				mgr.NoteStop(now)
				mgr.EndStoppedRecording()
				mgr.FlushDeferredCutDrops()

				pruned, dropped := prunedCol.snapshot(), droppedCol.snapshot()
				assertDisjointPruneDrop(t, pruned, dropped)
				if len(pruned) != 0 {
					t.Fatalf("refused kept test's mock fired OnPrune %d times, want 0", len(pruned))
				}
				if len(dropped) != 1 || dropped[0].Spec.Metadata["keploy_mock_pod"] != "pod-late-kept-e1" || !dropped[0].Spec.ReqTimestampMock.Equal(e1.Spec.ReqTimestampMock) {
					t.Fatalf("late kept test OnDrop = %+v, want pod-late-kept-e1 at %v", dropped, e1.Spec.ReqTimestampMock)
				}
				if !checked && !hasPruneTag(dropped, "late-kept-e1") {
					t.Fatalf("unchecked late kept test OnDrop lost full stub tag: %+v", dropped[0].Spec.Metadata)
				}
			})
		}
	})

	t.Run("EndStoppedRecording retires un-hit deferred cut with pod metadata and suppresses givenUp", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)
		mgr.pool = newHoldPool(4096)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		// 1a. Deferred stale cut compacted by CheckedBefore into pendingPrunes.
		dChecked := now.Add(-StaleHorizon - 6*time.Second)
		mgr.NoteDiscardedWindow(dChecked, dChecked.Add(200*time.Millisecond))
		checkedMk := pruneTestMockAt(dChecked.Add(50*time.Millisecond), "stop-retire-checked")
		mgr.AddMock(checkedMk)

		// 1b. Cleanly deferred stale cut remaining in deferredCutMocks (after CheckedBefore).
		dStart := now.Add(-StaleHorizon - 4*time.Second)
		dEnd := dStart.Add(200 * time.Millisecond)
		mgr.NoteDiscardedWindow(dStart, dEnd)
		cleanMk := pruneTestMockAt(dStart.Add(50*time.Millisecond), "stop-retire-clean")
		outsideMk := pruneTestMockAt(dEnd.Add(50*time.Millisecond), "outside-clean")
		mgr.AddMock(cleanMk)
		mgr.AddMock(outsideMk)
		mgr.SweepStaleMocks()

		// 2. Held stale cut inside a discarded span evicted before stop via
		// hold-bound hard backstop (givenUp=true, not a stop-in-flight leftover).
		wStart := now.Add(-StaleHorizon - 2*time.Second)
		mgr.NoteDiscardedWindow(wStart, wStart.Add(200*time.Millisecond))
		w := mgr.OpenWindow(wStart, nil)
		if !w.Claim() {
			t.Fatalf("expected w.Claim() to succeed")
		}
		givenUpMk := boundMockAt(wStart.Add(50 * time.Millisecond))
		givenUpMk.ConnectionID = "conn-stop-retire-givenup"
		givenUpMk.Spec.Metadata = map[string]string{"prune_tag": "stop-retire-givenup"}
		mgr.AddMock(givenUpMk)
		mgr.SweepStaleMocks()
		if got := heldCount(mgr); got != 0 {
			t.Fatalf("heldCount = %d after hold-bound backstop, want 0", got)
		}
		w.Close()

		// CheckedBefore moves checkedMk into pendingPrunes without retiring early,
		// while leaving cleanMk in deferredCutMocks.
		mgr.CheckedBefore(dChecked.Add(500 * time.Millisecond))
		if got := len(prunedCol.snapshot()); got != 0 {
			t.Fatalf("OnPrune fired before EndStoppedRecording: got %d, want 0", got)
		}

		mgr.NoteStop(now)
		mgr.EndStoppedRecording()

		// Subsequent FlushDeferredCutDrops must fire neither OnDrop nor OnPrune.
		mgr.FlushDeferredCutDrops()

		events := prunedCol.eventsSnapshot()
		pruned := prunedCol.snapshot()
		dropped := droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		if len(pruned) != 2 {
			t.Fatalf("EndStoppedRecording OnPrune got %d events (%+v), want 2", len(pruned), events)
		}
		var sawFullStub, sawCompacted bool
		for _, ev := range events {
			if ev.reason != PruneReasonOutsideWindow {
				t.Fatalf("retired reason = %q, want %q", ev.reason, PruneReasonOutsideWindow)
			}
			if ev.mock.Spec.Metadata["prune_tag"] == "stop-retire-clean" {
				if ev.mock.Spec.Metadata["keploy_mock_pod"] != "pod-stop-retire-clean" || ev.mock.ConnectionID != "conn-stop-retire-clean" || ev.mock.Kind != models.HTTP || !ev.mock.Spec.ReqTimestampMock.Equal(cleanMk.Spec.ReqTimestampMock) {
					t.Fatalf("full stub fields lost: md=%v conn=%q kind=%q req=%v", ev.mock.Spec.Metadata, ev.mock.ConnectionID, ev.mock.Kind, ev.mock.Spec.ReqTimestampMock)
				}
				sawFullStub = true
			} else if ev.mock.Spec.Metadata["keploy_mock_pod"] == "pod-stop-retire-checked" && ev.mock.Spec.ReqTimestampMock.Equal(checkedMk.Spec.ReqTimestampMock) {
				sawCompacted = true
			}
		}
		if !sawFullStub || !sawCompacted {
			t.Fatalf("expected both full stub (%v) and CheckedBefore-compacted entry (%v) retired", sawFullStub, sawCompacted)
		}
		if len(dropped) != 1 || dropped[0] != outsideMk {
			t.Fatalf("OnDrop = %v, want only outsideMk [%p]", dropped, outsideMk)
		}
		if got := mgr.DropBreakdown().GivenUpDeferredDrops; got != 1 {
			t.Fatalf("GivenUpDeferredDrops = %d, want 1", got)
		}
	})

	t.Run("pressure-evicted given-up deferred cut followed by EndStoppedRecording without Flush settles into EvictedDeferredRetired", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		d1 := now.Add(-StaleHorizon - 5*time.Second)
		mgr.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
		w := mgr.OpenWindow(d1, nil)
		mgr.AddMock(pruneTestMockAt(d1.Add(50*time.Millisecond), "evicted-single-runtime"))
		mgr.SweepStaleMocks()

		mgr.SetMemoryPressure(true)
		mgr.SetMemoryPressure(false)
		w.Close()

		// Single-runtime recording end: no FlushDeferredCutDrops and no next SetOutputChannel.
		mgr.NoteStop(now)
		mgr.EndStoppedRecording()

		bd := mgr.DropBreakdown()
		_, pd, _, buf := mgr.GetDropStats()
		pruned, dropped := prunedCol.snapshot(), droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		if len(pruned) != 0 || len(dropped) != 0 || pd != 0 || buf != 0 || bd.EvictedDeferredRetired != 1 || bd.TotalUncountedDrops() != 1 {
			t.Fatalf("single-runtime evicted end mismatch: pruned=%d onDrop=%d pressure=%d buf=%d breakdown=%+v", len(pruned), len(dropped), pd, buf, bd)
		}

		// Subsequent FlushDeferredCutDrops or SetOutputChannel must NOT double-count.
		mgr.FlushDeferredCutDrops()
		mgr.SetOutputChannel(make(chan *models.Mock, 4))
		if len(droppedCol.snapshot()) != 0 || mgr.DropBreakdown().TotalUncountedDrops() != 1 {
			t.Fatalf("post-end Flush/SetOutputChannel double-counted: onDrop=%d breakdown=%+v", len(droppedCol.snapshot()), mgr.DropBreakdown())
		}
	})

	t.Run("budget-evicted deferred cuts move to pendingPrunes and settle as pruned at EndStoppedRecording", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 128)
		maps := make(chan models.TestMockMapping, 128)
		mgr := openWindowManager(out, maps)
		mgr.pool = newHoldPool(2048)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		const n = 40
		d0 := now.Add(-StaleHorizon - 40*time.Second)
		for i := 0; i < n; i++ {
			at := d0.Add(time.Duration(i) * 100 * time.Millisecond)
			mgr.NoteDiscardedWindow(at, at.Add(50*time.Millisecond))
			mgr.AddMock(pruneTestMockAt(at.Add(10*time.Millisecond), fmt.Sprintf("cap-end-%d", i)))
		}
		mgr.SweepStaleMocks()

		mgr.sharedLossMu.Lock()
		buffered, evicted, pending := len(mgr.deferredCutMocks), mgr.deferredCutEvicted, mgr.pendingPrunes.totalCount()
		mgr.sharedLossMu.Unlock()
		if evicted || buffered == 0 || buffered+int(pending) != n || pending == 0 {
			t.Fatalf("fixture: expected budget overflow into pendingPrunes, got buffered=%d pending=%d evicted=%v", buffered, pending, evicted)
		}

		mgr.NoteStop(now)
		mgr.EndStoppedRecording()

		pruned, dropped := prunedCol.snapshot(), droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		bd := mgr.DropBreakdown()
		if len(pruned) != n || bd.EvictedDeferredRetired != 0 || len(dropped) != 0 {
			t.Fatalf("budget-evict EndStoppedRecording mismatch: pruned=%d (want %d), evictedRetired=%d (want 0), onDrop=%d",
				len(pruned), n, bd.EvictedDeferredRetired, len(dropped))
		}
		if got := uint64(len(pruned)+len(dropped)) + bd.TotalUncountedDrops(); got != n {
			t.Fatalf("conservation mismatch: got %d, want %d", got, n)
		}

		// Subsequent FlushDeferredCutDrops must emit 0.
		mgr.FlushDeferredCutDrops()
		if len(droppedCol.snapshot()) != 0 {
			t.Fatalf("FlushDeferredCutDrops after EndStoppedRecording emitted %d, want 0", len(droppedCol.snapshot()))
		}
	})

	t.Run("partial budget eviction then FlushDeferredCutDrops conserves exact count with and without OnPrune", func(t *testing.T) {
		t.Parallel()
		for _, withPrune := range []bool{false, true} {
			t.Run(fmt.Sprintf("onPrune=%v", withPrune), func(t *testing.T) {
				t.Parallel()
				out := make(chan *models.Mock, 128)
				maps := make(chan models.TestMockMapping, 128)
				mgr := openWindowManager(out, maps)
				mgr.pool = newHoldPool(2048)

				now := time.Now().Round(0)
				mgr.clock = func() time.Time { return now }

				var prunedCol pruneCollector
				var droppedCol dropCollector
				if withPrune {
					mgr.OnPrune(prunedCol.callback())
				}
				mgr.OnDrop(droppedCol.callback())

				const n = 40
				d0 := now.Add(-StaleHorizon - 40*time.Second)
				for i := 0; i < n; i++ {
					at := d0.Add(time.Duration(i) * 100 * time.Millisecond)
					mgr.NoteDiscardedWindow(at, at.Add(50*time.Millisecond))
					mgr.AddMock(pruneTestMockAt(at.Add(10*time.Millisecond), fmt.Sprintf("b-%d", i)))
				}
				mgr.SweepStaleMocks()
				mgr.FlushDeferredCutDrops()

				pruned, dropped := prunedCol.snapshot(), droppedCol.snapshot()
				assertDisjointPruneDrop(t, pruned, dropped)
				bd := mgr.DropBreakdown()
				if got := uint64(len(dropped)+len(pruned)) + bd.TotalUncountedDrops(); got != n {
					t.Fatalf("conservation broken: onDrop(%d)+pruned(%d)+uncounted(%d)=%d, want %d", len(dropped), len(pruned), bd.TotalUncountedDrops(), got, n)
				}
				if len(pruned) != 0 || len(dropped) != n {
					t.Fatalf("expected onDrop=%d pruned=0, got onDrop=%d pruned=%d", n, len(dropped), len(pruned))
				}
			})
		}
	})

	t.Run("evicted span overlapped by multiple kept tests and Flush fires OnDrop exactly once", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		d1 := now.Add(-StaleHorizon - 5*time.Second)
		mgr.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
		mgr.AddMock(pruneTestMockAt(d1.Add(50*time.Millisecond), "ev-repeat-1"))
		mgr.SweepStaleMocks()

		mgr.SetMemoryPressure(true)
		mgr.SetMemoryPressure(false)

		if sent := mgr.SendingTestCase("kept-a", d1, d1.Add(100*time.Millisecond)); sent {
			t.Fatal("kept-a overlapping cutLost was not refused")
		}
		if sent := mgr.SendingTestCase("kept-b", d1.Add(-time.Second), d1.Add(time.Second)); sent {
			t.Fatal("kept-b overlapping cutLost was not refused")
		}
		mgr.FlushDeferredCutDrops()
		mgr.NoteStop(now)
		mgr.EndStoppedRecording()

		pruned, dropped := prunedCol.snapshot(), droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		bd := mgr.DropBreakdown()
		if len(dropped) != 1 || len(pruned) != 0 || bd.TotalUncountedDrops() != 0 {
			t.Fatalf("1 evicted mock repeated overlap mismatch: onDrop=%d pruned=%d breakdown=%+v, want (1, 0, 0)", len(dropped), len(pruned), bd)
		}
	})

	t.Run("CheckedBefore then pressure then FlushDeferredCutDrops stays disjoint with exact conservation", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		d1 := now.Add(-StaleHorizon - 5*time.Second)
		mgr.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
		d2 := d1.Add(time.Second)
		mgr.NoteDiscardedWindow(d2, d2.Add(200*time.Millisecond))
		mgr.AddMock(pruneTestMockAt(d1.Add(50*time.Millisecond), "e1"))
		mgr.AddMock(pruneTestMockAt(d2.Add(50*time.Millisecond), "e2"))
		mgr.SweepStaleMocks()

		// CheckedBefore keeps both e1 and e2 armed.
		mgr.CheckedBefore(d1.Add(250 * time.Millisecond))
		if len(prunedCol.snapshot()) != 0 {
			t.Fatalf("CheckedBefore fired OnPrune early: %d", len(prunedCol.snapshot()))
		}

		mgr.SetMemoryPressure(true)
		mgr.SetMemoryPressure(false)
		mgr.FlushDeferredCutDrops()

		pruned, dropped := prunedCol.snapshot(), droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		if len(pruned) != 0 || len(dropped) != 2 || mgr.DropBreakdown().TotalUncountedDrops() != 0 {
			t.Fatalf("CheckedBefore+pressure+Flush mismatch: pruned=%d onDrop=%d breakdown=%+v", len(pruned), len(dropped), mgr.DropBreakdown())
		}
	})

	t.Run("overlapping SendTestCaseOfDests fires OnDrop only and suppresses OnPrune", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		dStart := now.Add(-StaleHorizon - 5*time.Second)
		dEnd := dStart.Add(200 * time.Millisecond)
		mgr.NoteDiscardedWindow(dStart, dEnd)
		mk := pruneTestMockAt(dStart.Add(50*time.Millisecond), "overlap-dests")
		mgr.AddMock(mk)
		mgr.SweepStaleMocks()

		mgr.CheckedBefore(now)
		sent := SendTestCaseOfDests(
			[]SendTestCaseDest{{Mgr: mgr, Dest: "pod-a"}},
			"kept-overlap-dest",
			dStart,
			dEnd,
			func() bool { return true },
		)
		if sent {
			t.Fatalf("SendTestCaseOfDests allowed test overlapping cutLost")
		}

		mgr.NoteStop(now)
		mgr.EndStoppedRecording()

		pruned := prunedCol.snapshot()
		dropped := droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		if len(pruned) != 0 {
			t.Fatalf("overlapping SendTestCaseOfDests fired OnPrune %d times, want 0", len(pruned))
		}
		if len(dropped) != 1 || !dropped[0].Spec.ReqTimestampMock.Equal(dStart.Add(50*time.Millisecond)) {
			t.Fatalf("overlapping SendTestCaseOfDests OnDrop got %v, want 1 stub at %v", dropped, dStart.Add(50*time.Millisecond))
		}
	})

	t.Run("OnPrune only without OnDrop still suppresses OnPrune on overlap and retires cleanly at EndStoppedRecording", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var prunedCol pruneCollector
		mgr.OnPrune(prunedCol.callback())
		// Deliberately leave OnDrop nil.

		d1 := now.Add(-StaleHorizon - 6*time.Second)
		d2 := now.Add(-StaleHorizon - 4*time.Second)
		mgr.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
		mgr.NoteDiscardedWindow(d2, d2.Add(200*time.Millisecond))

		mgr.AddMock(pruneTestMockAt(d1.Add(50*time.Millisecond), "only-onprune-claimed"))
		mgr.AddMock(pruneTestMockAt(d2.Add(50*time.Millisecond), "only-onprune-retired"))
		mgr.SweepStaleMocks()

		mgr.CheckedBefore(now)
		if sent := mgr.SendingTestCase("kept-claims-d1", d1, d1.Add(200*time.Millisecond)); sent {
			t.Fatalf("SendingTestCase should refuse test overlapping d1")
		}

		mgr.NoteStop(now)
		mgr.EndStoppedRecording()

		events := prunedCol.eventsSnapshot()
		pruned := prunedCol.snapshot()
		if len(pruned) != 1 || !pruned[0].Spec.ReqTimestampMock.Equal(d2.Add(50*time.Millisecond)) || events[0].reason != PruneReasonOutsideWindow {
			t.Fatalf("OnPrune-only got %+v, want 1 stub at %v with %q", events, d2.Add(50*time.Millisecond), PruneReasonOutsideWindow)
		}
	})

	t.Run("FlushDeferredCutDrops fires OnDrop only and suppresses OnPrune", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		dStart := now.Add(-StaleHorizon - 5*time.Second)
		dEnd := dStart.Add(200 * time.Millisecond)
		mgr.NoteDiscardedWindow(dStart, dEnd)
		mgr.AddMock(pruneTestMockAt(dStart.Add(50*time.Millisecond), "flush-deferred"))
		mgr.SweepStaleMocks()

		mgr.FlushDeferredCutDrops()
		mgr.NoteStop(now)
		mgr.EndStoppedRecording()

		pruned := prunedCol.snapshot()
		dropped := droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		if len(pruned) != 0 {
			t.Fatalf("FlushDeferredCutDrops fired OnPrune %d times, want 0", len(pruned))
		}
		if len(dropped) != 1 || !hasPruneTag(dropped, "flush-deferred") {
			t.Fatalf("FlushDeferredCutDrops OnDrop got %v, want flush-deferred", dropped)
		}
	})

	t.Run("sharedLoss refusal with overlapping armed deferred cut fires OnDrop and zero OnPrune", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		d1 := now.Add(-StaleHorizon - 5*time.Second)
		mgr.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
		mgr.AddMock(pruneTestMockAt(d1.Add(50*time.Millisecond), "sharedloss-deferred"))
		mgr.SweepStaleMocks()

		// Open sharedLoss from before d1 via an out-of-band session mock drop.
		shared := addMockTo("shared-loss", true)
		shared.Spec.ReqTimestampMock = d1.Add(-time.Second)
		shared.Spec.ResTimestampMock = d1.Add(-900 * time.Millisecond)
		shared.TestModeInfo.Lifetime = models.LifetimeSession
		shared.TestModeInfo.LifetimeDerived = true
		mgr.dropOut(shared, "", mgr.revokeEpoch.Load(), string(MockDroppedOutputFull))

		if mgr.SendingTestCase("tc-refused-shared", d1, d1.Add(200*time.Millisecond)) {
			t.Fatalf("expected SendingTestCase to be refused under sharedLoss")
		}
		mgr.NoteStop(now)
		mgr.EndStoppedRecording()

		pruned := prunedCol.snapshot()
		dropped := droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		if len(pruned) != 0 {
			t.Fatalf("sharedLoss refused deferred cut fired OnPrune %d times, want 0", len(pruned))
		}
		if len(dropped) != 1 || !hasPruneTag(dropped, "sharedloss-deferred") {
			t.Fatalf("sharedLoss refused deferred cut OnDrop got %v, want [sharedloss-deferred]", dropped)
		}
	})

	t.Run("lostOver refusal with overlapping armed deferred cut fires OnDrop and zero OnPrune", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		d1 := now.Add(-StaleHorizon - 5*time.Second)
		mgr.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
		mgr.AddMock(pruneTestMockAt(d1.Add(50*time.Millisecond), "lostover-deferred"))
		mgr.SweepStaleMocks()

		// Record a per-test lostOver entry overlapping the same kept window.
		lostPerTest := pruneTestMockAt(d1.Add(60*time.Millisecond), "lostover-trigger")
		mgr.dropOut(lostPerTest, "", mgr.revokeEpoch.Load(), string(MockDroppedOutputFull))

		if mgr.SendingTestCase("tc-refused-lostover", d1, d1.Add(200*time.Millisecond)) {
			t.Fatalf("expected SendingTestCase to be refused under lostOver")
		}
		mgr.NoteStop(now)
		mgr.EndStoppedRecording()

		pruned := prunedCol.snapshot()
		dropped := droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		if len(pruned) != 0 {
			t.Fatalf("lostOver refused deferred cut fired OnPrune %d times, want 0", len(pruned))
		}
		if len(dropped) != 1 || !hasPruneTag(dropped, "lostover-deferred") {
			t.Fatalf("lostOver refused deferred cut OnDrop got %v, want [lostover-deferred]", dropped)
		}
	})

	t.Run("multi-manager SendTestCaseOfDests refusal by peer manager fires OnDrop on overlapping deferred cut", func(t *testing.T) {
		t.Parallel()
		outA := make(chan *models.Mock, 16)
		mapsA := make(chan models.TestMockMapping, 16)
		mgrA := openWindowManager(outA, mapsA)

		outB := make(chan *models.Mock, 16)
		mapsB := make(chan models.TestMockMapping, 16)
		mgrB := openWindowManager(outB, mapsB)

		now := time.Now().Round(0)
		mgrA.clock = func() time.Time { return now }
		mgrB.clock = func() time.Time { return now }

		var prunedB pruneCollector
		var droppedB dropCollector
		mgrB.OnPrune(prunedB.callback())
		mgrB.OnDrop(droppedB.callback())

		d1 := now.Add(-StaleHorizon - 5*time.Second)

		// Manager A opens sharedLoss before d1 (no deferred cuts on A).
		sharedA := addMockTo("peer-shared-loss", true)
		sharedA.Spec.ReqTimestampMock = d1.Add(-time.Second)
		sharedA.Spec.ResTimestampMock = d1.Add(-900 * time.Millisecond)
		sharedA.TestModeInfo.Lifetime = models.LifetimeSession
		sharedA.TestModeInfo.LifetimeDerived = true
		mgrA.dropOut(sharedA, "", mgrA.revokeEpoch.Load(), string(MockDroppedOutputFull))

		// Manager B holds an armed deferred cut inside [d1, d1+200ms].
		mgrB.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
		mgrB.AddMock(pruneTestMockAt(d1.Add(50*time.Millisecond), "peer-b-deferred"))
		mgrB.SweepStaleMocks()

		// Manager A rejects first; manager B's overlapping deferred cut must still fire OnDrop.
		sent := SendTestCaseOfDests(
			[]SendTestCaseDest{
				{Mgr: mgrA, Dest: "pod-a"},
				{Mgr: mgrB, Dest: "pod-b"},
			},
			"tc-multi-refused",
			d1, d1.Add(200*time.Millisecond),
			func() bool { return true },
		)
		if sent {
			t.Fatalf("expected SendTestCaseOfDests to be refused by mgrA")
		}

		mgrA.NoteStop(now)
		mgrA.EndStoppedRecording()
		mgrB.NoteStop(now)
		mgrB.EndStoppedRecording()

		pruned := prunedB.snapshot()
		dropped := droppedB.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		if len(pruned) != 0 {
			t.Fatalf("peer-refused mgrB deferred cut fired OnPrune %d times, want 0", len(pruned))
		}
		if len(dropped) != 1 || !hasPruneTag(dropped, "peer-b-deferred") {
			t.Fatalf("peer-refused mgrB deferred cut OnDrop got %v, want [peer-b-deferred]", dropped)
		}
	})
}

func TestOnPruneHighVolumeDedupCompaction(t *testing.T) {
	t.Parallel()

	t.Run("18000 dedup-discarded mocks all settle as pruned with zero lost and zero stub bytes", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 64)
		maps := make(chan models.TestMockMapping, 64)
		mgr := openWindowManager(out, maps)
		pool := newHoldPool(MaxHeldBytes)
		mgr.pool = pool

		base := time.Now().Round(0).Add(-10 * time.Minute)
		now := base
		mgr.clock = func() time.Time { return now }

		var prunedCount, podMatched, droppedCount atomic.Uint64
		mgr.OnPrune(func(mk *models.Mock, reason PruneReason) {
			if reason != PruneReasonOutsideWindow {
				t.Errorf("unexpected prune reason %q", reason)
			}
			prunedCount.Add(1)
			if mk != nil && mk.Spec.Metadata["keploy_mock_pod"] == "pod-high-vol" {
				podMatched.Add(1)
			}
		})
		mgr.OnDrop(func(*models.Mock) { droppedCount.Add(1) })

		const batches, per = 12, 1500
		const total = batches * per
		var added uint64
		for b := 0; b < batches; b++ {
			for i := 0; i < per; i++ {
				at := base.Add(time.Duration(b)*20*time.Second + time.Duration(i)*5*time.Millisecond)
				mgr.NoteDiscardedWindow(at, at.Add(2*time.Millisecond))
				mk := pruneTestMockAt(at.Add(time.Millisecond), fmt.Sprintf("hv-%d-%d", b, i))
				mk.Spec.Metadata["keploy_mock_pod"] = "pod-high-vol"
				if got := mgr.AddMock(mk); got == MockTaken {
					added++
				}
			}
			now = base.Add(time.Duration(b)*20*time.Second + 18*time.Second)
			mgr.SweepStaleMocks()
			mgr.CheckedBefore(now.Add(-time.Second))
			_ = sentMocks(out)
		}

		mgr.sharedLossMu.Lock()
		entriesBeforeEnd := len(mgr.pendingPrunes.entries)
		stubBytesBeforeEnd := mgr.deferredCutBytes
		mgr.sharedLossMu.Unlock()
		if entriesBeforeEnd == 0 || entriesBeforeEnd > maxPendingPruneEntries {
			t.Fatalf("pendingPrunes entries = %d, want in (0, %d]", entriesBeforeEnd, maxPendingPruneEntries)
		}
		if stubBytesBeforeEnd != 0 || pool.stubs.Load() != 0 {
			t.Fatalf("expected CheckedBefore to free stub buffer: deferredCutBytes=%d pool.stubs=%d", stubBytesBeforeEnd, pool.stubs.Load())
		}

		mgr.NoteStop(now)
		mgr.EndStoppedRecording()

		bd := mgr.DropBreakdown()
		_, pd, _, buf := mgr.GetDropStats()
		mgr.sharedLossMu.Lock()
		stubBytesAfterEnd := mgr.deferredCutBytes
		mgr.sharedLossMu.Unlock()

		if added != total || prunedCount.Load() != total || podMatched.Load() != total || droppedCount.Load() != 0 || bd.EvictedDeferredRetired != 0 || bd.TotalUncountedDrops() != 0 || pd != 0 || buf != 0 || stubBytesAfterEnd != 0 || pool.total.Load() != 0 {
			t.Fatalf("high-volume dedup mismatch: added=%d pruned=%d podMatched=%d dropped=%d breakdown=%+v pd=%d buf=%d stubBytes=%d pool=%d",
				added, prunedCount.Load(), podMatched.Load(), droppedCount.Load(), bd, pd, buf, stubBytesAfterEnd, pool.total.Load())
		}
	})

	t.Run("compacted joined range fails closed to OnDrop for its whole count on overlapping kept test", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 64)
		maps := make(chan models.TestMockMapping, 64)
		mgr := openWindowManager(out, maps)

		base := time.Now().Round(0).Add(-10 * time.Minute)
		now := base
		mgr.clock = func() time.Time { return now }

		var prunedCount, droppedCount atomic.Uint64
		mgr.OnPrune(func(*models.Mock, PruneReason) { prunedCount.Add(1) })
		mgr.OnDrop(func(*models.Mock) { droppedCount.Add(1) })

		// Insert 5000 distinct non-overlapping mocks (> maxPendingPruneEntries=4096)
		// to force compaction into joined ranges.
		const total = 5000
		for i := 0; i < total; i++ {
			at := base.Add(time.Duration(i) * 2 * time.Millisecond)
			mgr.NoteDiscardedWindow(at, at.Add(time.Millisecond))
			mgr.AddMock(pruneTestMockAt(at.Add(500*time.Microsecond), fmt.Sprintf("cmp-%d", i)))
		}
		now = base.Add(time.Duration(total)*2*time.Millisecond + StaleHorizon + 2*time.Second)
		mgr.SweepStaleMocks()
		mgr.CheckedBefore(now)

		// Find one compacted entry with count > 1 and send a kept test overlapping it.
		var hitEntry pendingPruneEntry
		mgr.sharedLossMu.Lock()
		for _, e := range mgr.pendingPrunes.entries {
			if e.count > 1 {
				hitEntry = e
				break
			}
		}
		mgr.sharedLossMu.Unlock()
		if hitEntry.count <= 1 {
			t.Fatalf("fixture: expected at least one compacted entry with count > 1")
		}

		// Target just the start instant of the joined range: the whole joined
		// range must fail closed to OnDrop.
		if mgr.SendingTestCase("kept-hit-joined", hitEntry.start, hitEntry.start) {
			t.Fatalf("expected kept test overlapping compacted range to be refused")
		}
		if droppedCount.Load() != hitEntry.count {
			t.Fatalf("joined range OnDrop = %d, want full joined count %d", droppedCount.Load(), hitEntry.count)
		}

		mgr.NoteStop(now)
		mgr.EndStoppedRecording()

		bd := mgr.DropBreakdown()
		if prunedCount.Load() != uint64(total)-hitEntry.count || bd.TotalUncountedDrops() != 0 {
			t.Fatalf("post-hit conservation mismatch: dropped=%d pruned=%d breakdown=%+v total=%d",
				droppedCount.Load(), prunedCount.Load(), bd, total)
		}
	})

	t.Run("mixed pod compaction preserves per-pod counts while homogeneous pod stays zero-alloc", func(t *testing.T) {
		t.Parallel()
		var l pendingPruneLedger
		t0 := time.Now().Round(0)
		l.add(t0, "keploy_mock_pod", "pod-a")
		l.add(t0, "keploy_mock_pod", "pod-a")
		if len(l.entries) != 1 || l.entries[0].count != 2 || l.entries[0].pod != "pod-a" || l.entries[0].podKey != "keploy_mock_pod" || len(l.entries[0].podCounts) != 0 {
			t.Fatalf("homogeneous merge mismatch: %+v", l.entries)
		}
		l.add(t0, "keploy_mock_pod", "pod-b")
		if len(l.entries) != 1 || l.entries[0].count != 3 || l.entries[0].pod != "" || l.entries[0].podKey != "" || len(l.entries[0].podCounts) != 2 {
			t.Fatalf("mixed-pod merge mismatch: %+v", l.entries)
		}
		got := map[string]uint64{}
		forEachPendingPruneStub(l.entries[0], func(stub *models.Mock, n uint64) {
			got[stub.Spec.Metadata["keploy_mock_pod"]] += n
		})
		if got["pod-a"] != 2 || got["pod-b"] != 1 || len(got) != 2 {
			t.Fatalf("mixed-pod stub counts = %v, want map[pod-a:2 pod-b:1]", got)
		}
	})
}

func TestOnPruneRefusedKeptWindowOrderIndependence(t *testing.T) {
	t.Parallel()

	t.Run("lostOver refusal gives OnDrop=1 and OnPrune=0 in both orders", func(t *testing.T) {
		t.Parallel()
		for _, cutFirst := range []bool{true, false} {
			cutFirst := cutFirst
			t.Run(fmt.Sprintf("cutFirst=%v", cutFirst), func(t *testing.T) {
				t.Parallel()
				out := make(chan *models.Mock, 16)
				maps := make(chan models.TestMockMapping, 16)
				mgr := openWindowManager(out, maps)

				base := time.Now().Round(0).Add(-time.Minute)
				now := base.Add(time.Second)
				mgr.clock = func() time.Time { return now }

				var prunedCol pruneCollector
				var droppedCol dropCollector
				mgr.OnPrune(prunedCol.callback())
				mgr.OnDrop(droppedCol.callback())

				d1 := base
				mgr.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
				mgr.AddMock(pruneTestMockAt(d1.Add(50*time.Millisecond), "order-lostover"))

				cut := func() {
					now = base.Add(StaleHorizon + 5*time.Second)
					mgr.SweepStaleMocks()
				}
				if cutFirst {
					cut()
				}
				lp := pruneTestMockAt(d1.Add(60*time.Millisecond), "")
				lp.Spec.Metadata = nil
				mgr.dropOut(lp, "", mgr.revokeEpoch.Load(), string(MockDroppedOutputFull))
				if mgr.SendingTestCase("kept", d1, d1.Add(100*time.Millisecond)) {
					t.Fatalf("expected kept test to be refused by lostOver")
				}
				if !cutFirst {
					cut()
				}
				mgr.NoteStop(now)
				mgr.EndStoppedRecording()

				pruned, dropped := prunedCol.snapshot(), droppedCol.snapshot()
				assertDisjointPruneDrop(t, pruned, dropped)
				if len(dropped) != 1 || len(pruned) != 0 {
					t.Fatalf("cutFirst=%v: got onDrop=%d pruned=%d, want (1, 0)", cutFirst, len(dropped), len(pruned))
				}
			})
		}
	})

	t.Run("sharedLoss refusal gives OnDrop=1 and OnPrune=0 in both orders", func(t *testing.T) {
		t.Parallel()
		for _, cutFirst := range []bool{true, false} {
			cutFirst := cutFirst
			t.Run(fmt.Sprintf("cutFirst=%v", cutFirst), func(t *testing.T) {
				t.Parallel()
				out := make(chan *models.Mock, 16)
				maps := make(chan models.TestMockMapping, 16)
				mgr := openWindowManager(out, maps)

				base := time.Now().Round(0).Add(-time.Minute)
				now := base.Add(time.Second)
				mgr.clock = func() time.Time { return now }

				var prunedCol pruneCollector
				var droppedCol dropCollector
				mgr.OnPrune(prunedCol.callback())
				mgr.OnDrop(droppedCol.callback())

				d1 := base
				mgr.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
				mgr.AddMock(pruneTestMockAt(d1.Add(50*time.Millisecond), "order-sharedloss"))

				cut := func() {
					now = base.Add(StaleHorizon + 5*time.Second)
					mgr.SweepStaleMocks()
				}
				if cutFirst {
					cut()
				}
				shared := addMockTo("order-shared", true)
				shared.Spec.ReqTimestampMock = d1.Add(-time.Second)
				shared.Spec.ResTimestampMock = d1.Add(-900 * time.Millisecond)
				shared.TestModeInfo.Lifetime = models.LifetimeSession
				shared.TestModeInfo.LifetimeDerived = true
				mgr.dropOut(shared, "", mgr.revokeEpoch.Load(), string(MockDroppedOutputFull))
				if mgr.SendingTestCase("kept", d1, d1.Add(100*time.Millisecond)) {
					t.Fatalf("expected kept test to be refused by sharedLoss")
				}
				if !cutFirst {
					cut()
				}
				mgr.NoteStop(now)
				mgr.EndStoppedRecording()

				pruned, dropped := prunedCol.snapshot(), droppedCol.snapshot()
				assertDisjointPruneDrop(t, pruned, dropped)
				if len(dropped) != 1 || len(pruned) != 0 {
					t.Fatalf("cutFirst=%v: got onDrop=%d pruned=%d, want (1, 0)", cutFirst, len(dropped), len(pruned))
				}
			})
		}
	})

	t.Run("NoteLeftOut gives OnDrop=1 and OnPrune=0 in both orders and is a no-op when OnPrune unset", func(t *testing.T) {
		t.Parallel()
		// Nil safety.
		var nilMgr *SyncMockManager
		nilMgr.NoteLeftOut(time.Now().Add(-time.Second), time.Now())

		for _, cutFirst := range []bool{true, false} {
			cutFirst := cutFirst
			t.Run(fmt.Sprintf("cutFirst=%v", cutFirst), func(t *testing.T) {
				t.Parallel()
				out := make(chan *models.Mock, 16)
				maps := make(chan models.TestMockMapping, 16)
				mgr := openWindowManager(out, maps)

				base := time.Now().Round(0).Add(-time.Minute)
				now := base.Add(time.Second)
				mgr.clock = func() time.Time { return now }

				var prunedCol pruneCollector
				var droppedCol dropCollector
				mgr.OnPrune(prunedCol.callback())
				mgr.OnDrop(droppedCol.callback())

				d1 := base
				mgr.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
				mgr.AddMock(pruneTestMockAt(d1.Add(50*time.Millisecond), "note-left-out"))

				cut := func() {
					now = base.Add(StaleHorizon + 5*time.Second)
					mgr.SweepStaleMocks()
				}
				if cutFirst {
					cut()
				}
				mgr.NoteLeftOut(d1, d1.Add(100*time.Millisecond))
				if !cutFirst {
					cut()
				}
				mgr.NoteStop(now)
				mgr.EndStoppedRecording()

				pruned, dropped := prunedCol.snapshot(), droppedCol.snapshot()
				assertDisjointPruneDrop(t, pruned, dropped)
				if len(dropped) != 1 || len(pruned) != 0 {
					t.Fatalf("NoteLeftOut cutFirst=%v: got onDrop=%d pruned=%d, want (1, 0)", cutFirst, len(dropped), len(pruned))
				}
			})
		}

		t.Run("open_window_NoteLeftOut_before_cut_fails_closed", func(t *testing.T) {
			t.Parallel()
			out := make(chan *models.Mock, 16)
			maps := make(chan models.TestMockMapping, 16)
			mgr := openWindowManager(out, maps)

			base := time.Now().Round(0).Add(-time.Minute)
			now := base.Add(time.Second)
			mgr.clock = func() time.Time { return now }

			var prunedCol pruneCollector
			var droppedCol dropCollector
			mgr.OnPrune(prunedCol.callback())
			mgr.OnDrop(droppedCol.callback())

			d1 := base
			mgr.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
			mgr.AddMock(pruneTestMockAt(d1.Add(50*time.Millisecond), "open-note-left-out"))

			// Zero start (open window) recorded before any loss or cut must still cover d1+50ms.
			mgr.NoteLeftOut(time.Time{}, d1.Add(100*time.Millisecond))
			now = base.Add(StaleHorizon + 5*time.Second)
			mgr.SweepStaleMocks()
			mgr.NoteStop(now)
			mgr.EndStoppedRecording()

			if len(droppedCol.snapshot()) != 1 || len(prunedCol.snapshot()) != 0 {
				t.Fatalf("open NoteLeftOut: got onDrop=%d pruned=%d, want (1, 0)", len(droppedCol.snapshot()), len(prunedCol.snapshot()))
			}
		})

		t.Run("NoteLeftOut_noop_when_OnPrune_unset", func(t *testing.T) {
			t.Parallel()
			out := make(chan *models.Mock, 16)
			maps := make(chan models.TestMockMapping, 16)
			mgr := openWindowManager(out, maps)

			base := time.Now().Round(0).Add(-time.Minute)
			now := base.Add(StaleHorizon + 5*time.Second)
			mgr.clock = func() time.Time { return now }

			var droppedCol dropCollector
			mgr.OnDrop(droppedCol.callback())

			mgr.NoteDiscardedWindow(base, base.Add(200*time.Millisecond))
			mgr.AddMock(pruneTestMockAt(base.Add(50*time.Millisecond), "unset-nlo"))
			mgr.SweepStaleMocks()

			// With OnPrune unset, NoteLeftOut must not alter OnDrop behavior.
			mgr.NoteLeftOut(base, base.Add(100*time.Millisecond))
			if got := len(droppedCol.snapshot()); got != 0 {
				t.Fatalf("NoteLeftOut with OnPrune unset fired OnDrop %d times, want 0", got)
			}
		})
	})

	t.Run("multi-manager SendTestCaseOfDests peer refusal before cut fires OnDrop on earlier manager", func(t *testing.T) {
		t.Parallel()
		outA := make(chan *models.Mock, 16)
		mapsA := make(chan models.TestMockMapping, 16)
		mgrA := openWindowManager(outA, mapsA)

		outB := make(chan *models.Mock, 16)
		mapsB := make(chan models.TestMockMapping, 16)
		mgrB := openWindowManager(outB, mapsB)

		base := time.Now().Round(0).Add(-time.Minute)
		now := base.Add(time.Second)
		mgrA.clock = func() time.Time { return now }
		mgrB.clock = func() time.Time { return now }

		var prunedA pruneCollector
		var droppedA dropCollector
		mgrA.OnPrune(prunedA.callback())
		mgrA.OnDrop(droppedA.callback())

		d1 := base
		mgrA.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
		mgrA.AddMock(pruneTestMockAt(d1.Add(50*time.Millisecond), "mgrA-after-peer-refusal"))

		// Manager B refuses FIRST while mgrA has no loss yet.
		sharedB := addMockTo("peer-b-shared", true)
		sharedB.Spec.ReqTimestampMock = d1.Add(-time.Second)
		sharedB.Spec.ResTimestampMock = d1.Add(-900 * time.Millisecond)
		sharedB.TestModeInfo.Lifetime = models.LifetimeSession
		sharedB.TestModeInfo.LifetimeDerived = true
		mgrB.dropOut(sharedB, "", mgrB.revokeEpoch.Load(), string(MockDroppedOutputFull))

		sent := SendTestCaseOfDests(
			[]SendTestCaseDest{
				{Mgr: mgrA, Dest: "pod-a"},
				{Mgr: mgrB, Dest: "pod-b"},
			},
			"tc-peer-before-cut",
			d1, d1.Add(100*time.Millisecond),
			func() bool { return true },
		)
		if sent {
			t.Fatalf("expected SendTestCaseOfDests to be refused by mgrB")
		}

		// Now mgrA stale-cuts its discarded-span mock overlapping [d1, d1+100ms].
		now = base.Add(StaleHorizon + 5*time.Second)
		mgrA.SweepStaleMocks()
		mgrA.NoteStop(now)
		mgrA.EndStoppedRecording()

		pruned, dropped := prunedA.snapshot(), droppedA.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		if len(dropped) != 1 || len(pruned) != 0 {
			t.Fatalf("mgrA after peer refusal: onDrop=%d pruned=%d, want (1, 0)", len(dropped), len(pruned))
		}
	})

	t.Run("already-sent kept test revoked by first stale cut keeps second stale cut in same sweep on OnDrop", func(t *testing.T) {
		t.Parallel()
		for _, cutFirst := range []bool{true, false} {
			cutFirst := cutFirst
			t.Run(fmt.Sprintf("cutFirst=%v", cutFirst), func(t *testing.T) {
				t.Parallel()
				out := make(chan *models.Mock, 16)
				maps := make(chan models.TestMockMapping, 16)
				mgr := openWindowManager(out, maps)

				base := time.Now().Round(0).Add(-time.Minute)
				now := base.Add(time.Second)
				mgr.clock = func() time.Time { return now }

				var prunedCol pruneCollector
				var droppedCol dropCollector
				mgr.OnPrune(prunedCol.callback())
				mgr.OnDrop(droppedCol.callback())

				d1 := base
				mgr.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
				mgr.AddMock(pruneTestMockAt(d1.Add(40*time.Millisecond), "sent-same-sweep-e1"))
				mgr.AddMock(pruneTestMockAt(d1.Add(50*time.Millisecond), "sent-same-sweep-e2"))

				cut := func() {
					now = base.Add(StaleHorizon + 5*time.Second)
					mgr.SweepStaleMocks()
				}
				if cutFirst {
					cut()
				}
				sent := mgr.SendingTestCase("kept-1", d1, d1.Add(100*time.Millisecond))
				if cutFirst && sent {
					t.Fatalf("expected kept-1 to be refused when cutFirst=true")
				}
				if !cutFirst && !sent {
					t.Fatalf("expected kept-1 to be sent when cutFirst=false")
				}
				if !cutFirst {
					cut()
				}
				mgr.NoteStop(now)
				mgr.EndStoppedRecording()

				pruned, dropped := prunedCol.snapshot(), droppedCol.snapshot()
				assertDisjointPruneDrop(t, pruned, dropped)
				if len(dropped) != 2 || len(pruned) != 0 {
					t.Fatalf("cutFirst=%v: got onDrop=%d pruned=%d, want (2, 0)", cutFirst, len(dropped), len(pruned))
				}
			})
		}
	})

	t.Run("already-sent kept test revoked by lostOver before stale cut fires OnDrop and zero OnPrune", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		base := time.Now().Round(0).Add(-time.Minute)
		now := base.Add(time.Second)
		mgr.clock = func() time.Time { return now }

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		d1 := base
		mgr.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
		mgr.AddMock(pruneTestMockAt(d1.Add(50*time.Millisecond), "sent-then-lostover"))

		if !mgr.SendingTestCase("kept-1", d1, d1.Add(100*time.Millisecond)) {
			t.Fatalf("expected kept-1 to be sent initially")
		}
		lp := pruneTestMockAt(d1.Add(60*time.Millisecond), "")
		lp.Spec.Metadata = nil
		mgr.dropOut(lp, "", mgr.revokeEpoch.Load(), string(MockDroppedOutputFull))

		now = base.Add(StaleHorizon + 5*time.Second)
		mgr.SweepStaleMocks()
		mgr.NoteStop(now)
		mgr.EndStoppedRecording()

		pruned, dropped := prunedCol.snapshot(), droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		if len(dropped) != 1 || len(pruned) != 0 {
			t.Fatalf("sent -> lostOver -> cut: got onDrop=%d pruned=%d, want (1, 0)", len(dropped), len(pruned))
		}
	})

	t.Run("already-sent kept test revoked by sharedLoss before stale cut fires OnDrop and zero OnPrune", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		base := time.Now().Round(0).Add(-time.Minute)
		now := base.Add(time.Second)
		mgr.clock = func() time.Time { return now }

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		d1 := base
		mgr.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
		mgr.AddMock(pruneTestMockAt(d1.Add(50*time.Millisecond), "sent-then-sharedloss"))

		if !mgr.SendingTestCase("kept-1", d1, d1.Add(100*time.Millisecond)) {
			t.Fatalf("expected kept-1 to be sent initially")
		}
		shared := addMockTo("sent-shared", true)
		shared.Spec.ReqTimestampMock = d1.Add(-time.Second)
		shared.Spec.ResTimestampMock = d1.Add(-900 * time.Millisecond)
		shared.TestModeInfo.Lifetime = models.LifetimeSession
		shared.TestModeInfo.LifetimeDerived = true
		mgr.dropOut(shared, "", mgr.revokeEpoch.Load(), string(MockDroppedOutputFull))

		now = base.Add(StaleHorizon + 5*time.Second)
		mgr.SweepStaleMocks()
		mgr.NoteStop(now)
		mgr.EndStoppedRecording()

		pruned, dropped := prunedCol.snapshot(), droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		if len(dropped) != 1 || len(pruned) != 0 {
			t.Fatalf("sent -> sharedLoss -> cut: got onDrop=%d pruned=%d, want (1, 0)", len(dropped), len(pruned))
		}
	})

	t.Run("already-sent kept test revoked by RevokeTestCase before stale cut fires OnDrop and zero OnPrune", func(t *testing.T) {
		t.Parallel()
		for _, openWin := range []bool{false, true} {
			openWin := openWin
			t.Run(fmt.Sprintf("open=%v", openWin), func(t *testing.T) {
				t.Parallel()
				out := make(chan *models.Mock, 16)
				maps := make(chan models.TestMockMapping, 16)
				mgr := openWindowManager(out, maps)

				base := time.Now().Round(0).Add(-time.Minute)
				now := base.Add(time.Second)
				mgr.clock = func() time.Time { return now }

				var prunedCol pruneCollector
				var droppedCol dropCollector
				mgr.OnPrune(prunedCol.callback())
				mgr.OnDrop(droppedCol.callback())

				d1 := base
				mgr.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
				mgr.AddMock(pruneTestMockAt(d1.Add(50*time.Millisecond), "sent-then-revoke"))

				start := d1
				if openWin {
					start = time.Time{}
				}
				if !mgr.SendingTestCase("kept-revoked", start, d1.Add(100*time.Millisecond)) {
					t.Fatalf("expected kept-revoked to be sent initially")
				}
				mgr.RevokeTestCase("kept-revoked")

				now = base.Add(StaleHorizon + 5*time.Second)
				mgr.SweepStaleMocks()
				mgr.NoteStop(now)
				mgr.EndStoppedRecording()

				pruned, dropped := prunedCol.snapshot(), droppedCol.snapshot()
				assertDisjointPruneDrop(t, pruned, dropped)
				if len(dropped) != 1 || len(pruned) != 0 {
					t.Fatalf("open=%v sent -> RevokeTestCase -> cut: got onDrop=%d pruned=%d, want (1, 0)", openWin, len(dropped), len(pruned))
				}
			})
		}
	})
}

func TestOnPruneHeldMockLifecycle(t *testing.T) {
	t.Parallel()

	t.Run("held then released on Window.Close is strictly disjoint between OnPrune and OnDrop", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		base := time.Now().Round(0)
		curNow := base
		mgr.clock = func() time.Time { return curNow }

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		// Record a discarded span covering heldDeferredStale, not heldUnownedStale.
		mgr.NoteDiscardedWindow(base.Add(18*time.Millisecond), base.Add(25*time.Millisecond))

		w := mgr.OpenWindow(base, nil)

		heldDup := pruneTestMockAt(base.Add(10*time.Millisecond), "held-dup")
		heldDeferredStale := pruneTestMockAt(base.Add(20*time.Millisecond), "held-deferred-stale")
		heldUnownedStale := pruneTestMockAt(base.Add(40*time.Millisecond), "held-unowned-stale")
		mgr.AddMock(heldDup)
		mgr.AddMock(heldDeferredStale)
		mgr.AddMock(heldUnownedStale)

		// Duplicate resolve holds heldDup because w is open starting at base.
		mgr.ResolveRange(base.Add(5*time.Millisecond), base.Add(15*time.Millisecond), "dup-1", false, false)
		if got := len(prunedCol.snapshot()); got != 0 {
			t.Fatalf("held duplicate mock fired OnPrune early: got %d, want 0", got)
		}
		if got := heldCount(mgr); got != 1 {
			t.Fatalf("heldCount = %d, want 1", got)
		}

		// Stale sweep holds heldDeferredStale and heldUnownedStale because w is still open.
		curNow = base.Add(StaleHorizon + 2*time.Second)
		mgr.SweepStaleMocks()
		if got := len(prunedCol.snapshot()); got != 0 {
			t.Fatalf("held stale mocks fired OnPrune early: got %d, want 0", got)
		}
		if got := len(droppedCol.snapshot()); got != 0 {
			t.Fatalf("held stale mocks fired OnDrop early: got %d, want 0", got)
		}
		if got := heldCount(mgr); got != 3 {
			t.Fatalf("heldCount = %d, want 3", got)
		}

		// Closing w releases all 3 unclaimed held mocks (!givenUp):
		// - heldDup -> OnPrune(..., PruneReasonDuplicate) once immediately
		// - heldDeferredStale -> deferred in m.deferredCutMocks until EndStoppedRecording
		// - heldUnownedStale -> OnDrop once immediately, zero OnPrune
		w.Close()
		events := prunedCol.eventsSnapshot()
		pruned := prunedCol.snapshot()
		dropped := droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		if len(pruned) != 1 || pruned[0] != heldDup || events[0].reason != PruneReasonDuplicate {
			t.Fatalf("Window.Close OnPrune got %+v, want [%p] with %q", events, heldDup, PruneReasonDuplicate)
		}
		if len(dropped) != 1 || dropped[0] != heldUnownedStale {
			t.Fatalf("Window.Close OnDrop got %v, want [%p]", dropped, heldUnownedStale)
		}

		// Ending the recording retires heldDeferredStale via OnPrune(..., PruneReasonOutsideWindow).
		mgr.NoteStop(curNow)
		mgr.EndStoppedRecording()
		events = prunedCol.eventsSnapshot()
		pruned = prunedCol.snapshot()
		dropped = droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		if len(pruned) != 2 {
			t.Fatalf("after EndStoppedRecording OnPrune len = %d, want 2", len(pruned))
		}
		if r, ok := reasonForTag(events, "held-dup"); !ok || r != PruneReasonDuplicate {
			t.Fatalf("held-dup reason=(%q, %v), want %q", r, ok, PruneReasonDuplicate)
		}
		if r, ok := reasonForTag(events, "held-deferred-stale"); !ok || r != PruneReasonOutsideWindow {
			t.Fatalf("held-deferred-stale reason=(%q, %v), want %q", r, ok, PruneReasonOutsideWindow)
		}

		// Idempotent second Close and FlushDeferredCutDrops must not fire either callback again.
		w.Close()
		mgr.FlushDeferredCutDrops()
		assertDisjointPruneDrop(t, prunedCol.snapshot(), droppedCol.snapshot())
		if got := len(prunedCol.snapshot()); got != 2 {
			t.Fatalf("second Window.Close/Flush fired OnPrune again: total=%d, want 2", got)
		}
		if got := len(droppedCol.snapshot()); got != 1 {
			t.Fatalf("second Window.Close/Flush fired OnDrop again: total=%d, want 1", got)
		}
	})

	t.Run("held then rescued vs unclaimed on ResolveKept", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		t0 := time.Now().Add(-2 * time.Second)
		w := mgr.OpenWindow(t0, nil)

		unclaimed := pruneTestMockAt(t0.Add(5*time.Millisecond), "unclaimed-held")
		rescued := pruneTestMockAt(t0.Add(60*time.Millisecond), "rescued-held")
		mgr.AddMock(unclaimed)
		mgr.AddMock(rescued)

		mgr.DeleteMocksStrictlyBefore(t0.Add(200 * time.Millisecond))
		if got := heldCount(mgr); got != 2 {
			t.Fatalf("heldCount = %d, want 2", got)
		}
		if got := len(prunedCol.snapshot()); got != 0 {
			t.Fatalf("OnPrune fired while mocks were held: got %d, want 0", got)
		}

		// ResolveKept claims [t0+50ms, t0+100ms] (rescuing rescued) and ends w,
		// pruning unclaimed with !givenUp.
		w.Keep()
		mgr.ResolveKept(w, t0.Add(50*time.Millisecond), t0.Add(100*time.Millisecond), "kept-1", false)
		w.Close()

		events := prunedCol.eventsSnapshot()
		pruned := prunedCol.snapshot()
		dropped := droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		if len(pruned) != 1 || pruned[0] != unclaimed || events[0].reason != PruneReasonDuplicate {
			t.Fatalf("ResolveKept OnPrune got %+v, want [%p] with %q", events, unclaimed, PruneReasonDuplicate)
		}
		if len(dropped) != 0 {
			t.Fatalf("ResolveKept OnDrop got %d, want 0", len(dropped))
		}
		if sent := sentMocks(out); len(sent) != 1 || sent[0] != rescued {
			t.Fatalf("ResolveKept sent %v, want [%p]", sent, rescued)
		}
	})

	t.Run("held with owner owed back to yielded kept window fires zero times", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		var col pruneCollector
		mgr.OnPrune(col.callback())

		t0 := time.Now().Add(-2 * time.Second)
		k := mgr.OpenWindow(t0, nil)
		k.Yield(t0.Add(5 * time.Millisecond))
		other := mgr.OpenWindow(t0.Add(8*time.Millisecond), nil)

		owed := pruneTestMockAt(t0.Add(10*time.Millisecond), "owed-to-k")
		mgr.AddMock(owed)

		// k leaves owed held with owner=k because other claims t0+10ms.
		k.Keep()
		mgr.ResolveKept(k, t0, t0.Add(20*time.Millisecond), "kept-yield", false)
		k.Close()
		if got := heldCount(mgr); got != 1 {
			t.Fatalf("heldCount = %d after yielded resolve, want 1", got)
		}

		// other closes without claiming owed -> owed moves to m.owed (h.owner != nil), never pruned.
		other.Close()
		mgr.FlushOwnedWindows()

		if got := len(col.snapshot()); got != 0 {
			t.Fatalf("owed mock fired OnPrune %d times, want 0", got)
		}
		if sent := sentMocks(out); len(sent) != 1 || sent[0] != owed {
			t.Fatalf("owed mock sent = %v, want [%p]", sent, owed)
		}
	})

	t.Run("held discarded via givenUp (hold bound) fires zero times", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)
		mgr.pool = newHoldPool(1024)

		var col pruneCollector
		mgr.OnPrune(col.callback())

		t0 := time.Now().Add(-2 * time.Second)
		w := mgr.OpenWindow(t0, nil)

		big := boundMockAt(t0.Add(10 * time.Millisecond))
		mgr.AddMock(big)

		// holdOrDropLocked holds big (~32 KiB), then fitHoldLocked exceeds 1 KiB
		// and gives up w with givenUp=true.
		mgr.DeleteMocksStrictlyBefore(t0.Add(100 * time.Millisecond))

		if w.Keep() {
			t.Fatalf("expected w to be given up by hold bound")
		}
		w.Close()
		if got := heldCount(mgr); got != 0 {
			t.Fatalf("heldCount = %d, want 0 after give-up", got)
		}
		if got := len(col.snapshot()); got != 0 {
			t.Fatalf("givenUp (hold bound) fired OnPrune %d times, want 0", got)
		}
		if got := mgr.DropBreakdown().GivenUpHeldDrops; got != 1 {
			t.Fatalf("GivenUpHeldDrops = %d, want 1", got)
		}
	})

	t.Run("fitHoldLocked 2x limit hard OOM backstop with NoteDiscardedWindow fires zero OnPrune", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)
		mgr.pool = newHoldPool(4096)

		base := time.Now().Round(0)
		curNow := base
		mgr.clock = func() time.Time { return curNow }

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		mgr.NoteDiscardedWindow(base, base.Add(100*time.Millisecond))
		w := mgr.OpenWindow(base, nil)
		// Claim w so normal eviction skips it and fitHoldLocked triggers the 2*p.limit hard backstop.
		if !w.Claim() {
			t.Fatalf("expected w.Claim() to succeed")
		}

		big := boundMockAt(base.Add(20 * time.Millisecond))
		big.ConnectionID = "conn-oom-backstop"
		big.Spec.Metadata = map[string]string{"prune_tag": "oom-backstop"}
		mgr.AddMock(big)

		curNow = base.Add(StaleHorizon + 2*time.Second)
		mgr.SweepStaleMocks()

		if got := heldCount(mgr); got != 0 {
			t.Fatalf("heldCount = %d after 2*p.limit hard OOM backstop, want 0", got)
		}
		mgr.sharedLossMu.Lock()
		nDeferred := len(mgr.deferredCutMocks)
		allGivenUp := nDeferred == 1 && mgr.deferredCutMocks[0].givenUp
		mgr.sharedLossMu.Unlock()
		if !allGivenUp {
			t.Fatalf("expected 1 deferredCutMock with givenUp=true after hard OOM backstop, got count=%d", nDeferred)
		}

		// Retiring via EndStoppedRecording must NOT fire OnPrune.
		w.Close()
		mgr.NoteStop(curNow)
		mgr.EndStoppedRecording()

		if got := len(prunedCol.snapshot()); got != 0 {
			t.Fatalf("hard OOM backstop deferred mock fired OnPrune %d times, want 0", got)
		}
		if got := mgr.DropBreakdown().GivenUpDeferredDrops; got != 1 {
			t.Fatalf("GivenUpDeferredDrops = %d, want 1", got)
		}
	})

	t.Run("held stale mock in NoteDiscardedWindow discarded via memory pressure fires zero OnPrune and settles once", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		base := time.Now().Round(0)
		curNow := base
		mgr.clock = func() time.Time { return curNow }

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		mgr.NoteDiscardedWindow(base, base.Add(100*time.Millisecond))
		w := mgr.OpenWindow(base, nil)

		mk := pruneTestMockAt(base.Add(20*time.Millisecond), "held-discarded-givenup")
		mgr.AddMock(mk)

		curNow = base.Add(StaleHorizon + 2*time.Second)
		mgr.SweepStaleMocks()
		if got := heldCount(mgr); got != 1 {
			t.Fatalf("heldCount = %d, want 1", got)
		}

		mgr.SetMemoryPressure(true)
		mgr.SetMemoryPressure(false)

		if w.Keep() {
			t.Fatalf("expected w to be given up under memory pressure")
		}
		w.Close()
		mgr.NoteStop(curNow)
		mgr.EndStoppedRecording()

		_, pd, _, buf := mgr.GetDropStats()
		bd := mgr.DropBreakdown()
		if got := len(prunedCol.snapshot()); got != 0 {
			t.Fatalf("givenUp deferred heldCut mock fired OnPrune %d times, want 0", got)
		}
		if buf != 0 || pd != 0 || bd.EvictedDeferredRetired != 1 || bd.TotalUncountedDrops() != 1 {
			t.Fatalf("conservation mismatch for pressure-evicted held stale mock: pd=%d buf=%d breakdown=%+v", pd, buf, bd)
		}
	})

	t.Run("held duplicate leftover discarded via memory pressure fires zero OnPrune and counts once in pressureDropped", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		var col pruneCollector
		mgr.OnPrune(col.callback())

		t0 := time.Now().Add(-2 * time.Second)
		w := mgr.OpenWindow(t0, nil)

		mk := pruneTestMockAt(t0.Add(10*time.Millisecond), "held-pressure")
		mgr.AddMock(mk)
		mgr.DeleteMocksStrictlyBefore(t0.Add(100 * time.Millisecond))
		if got := heldCount(mgr); got != 1 {
			t.Fatalf("heldCount = %d, want 1", got)
		}

		mgr.SetMemoryPressure(true)
		defer mgr.SetMemoryPressure(false)

		if w.Keep() {
			t.Fatalf("expected w to be given up under memory pressure")
		}
		w.Close()
		_, pd, totalAdded, buf := mgr.GetDropStats()
		if buf != 0 || pd != 1 || totalAdded != 0 || mgr.DropBreakdown().TotalUncountedDrops() != 0 {
			t.Fatalf("held dup under pressure mismatch: pd=%d totalAdded=%d buf=%d breakdown=%+v", pd, totalAdded, buf, mgr.DropBreakdown())
		}
		if got := len(col.snapshot()); got != 0 {
			t.Fatalf("givenUp (memory pressure) fired OnPrune %d times, want 0", got)
		}
	})
}

func TestOnPruneRetroactiveDuplicateWindow(t *testing.T) {
	t.Parallel()

	t.Run("retroactive duplicate discarded in subsequent ResolveRange", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		t0 := time.Now().Add(-2 * time.Second)
		// Resolve a duplicate window before its late mock arrives.
		mgr.ResolveRange(t0, t0.Add(100*time.Millisecond), "dup-1", false, false)

		lateDup := pruneTestMockAt(t0.Add(50*time.Millisecond), "retro-dup-resolve")
		mgr.AddMock(lateDup)
		if got := len(prunedCol.snapshot()); got != 0 {
			t.Fatalf("AddMock buffered mock fired OnPrune early: got %d, want 0", got)
		}

		// Later ResolveRange retroactively bins lateDup against dup-1 and prunes it.
		mgr.ResolveRange(t0.Add(200*time.Millisecond), t0.Add(300*time.Millisecond), "kept-2", true, false)

		events := prunedCol.eventsSnapshot()
		pruned := prunedCol.snapshot()
		dropped := droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		if len(pruned) != 1 || pruned[0] != lateDup || events[0].reason != PruneReasonDuplicate {
			t.Fatalf("retroactive duplicate ResolveRange OnPrune got %+v, want [%p] with %q", events, lateDup, PruneReasonDuplicate)
		}
		if len(dropped) != 0 {
			t.Fatalf("retroactive duplicate ResolveRange OnDrop got %d, want 0", len(dropped))
		}
	})

	t.Run("retroactive duplicate discarded in FlushOwnedWindows", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		t0 := time.Now().Add(-2 * time.Second)
		mgr.ResolveRange(t0, t0.Add(100*time.Millisecond), "dup-1", false, false)

		lateDup := pruneTestMockAt(t0.Add(50*time.Millisecond), "retro-dup-flush")
		mgr.AddMock(lateDup)

		mgr.FlushOwnedWindows()

		events := prunedCol.eventsSnapshot()
		pruned := prunedCol.snapshot()
		dropped := droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		if len(pruned) != 1 || pruned[0] != lateDup || events[0].reason != PruneReasonDuplicate {
			t.Fatalf("retroactive duplicate FlushOwnedWindows OnPrune got %+v, want [%p] with %q", events, lateDup, PruneReasonDuplicate)
		}
		if len(dropped) != 0 {
			t.Fatalf("retroactive duplicate FlushOwnedWindows OnDrop got %d, want 0", len(dropped))
		}
	})

	t.Run("retroactive duplicate discarded in EndStoppedRecording", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		t0 := time.Now().Add(-2 * time.Second)
		mgr.ResolveRange(t0, t0.Add(100*time.Millisecond), "dup-1", false, false)

		lateDup := pruneTestMockAt(t0.Add(50*time.Millisecond), "retro-dup-stop")
		mgr.AddMock(lateDup)

		mgr.NoteStop(t0.Add(200 * time.Millisecond))
		mgr.EndStoppedRecording()

		events := prunedCol.eventsSnapshot()
		pruned := prunedCol.snapshot()
		dropped := droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		if len(pruned) != 1 || pruned[0] != lateDup || events[0].reason != PruneReasonDuplicate {
			t.Fatalf("retroactive duplicate EndStoppedRecording OnPrune got %+v, want [%p] with %q", events, lateDup, PruneReasonDuplicate)
		}
		if len(dropped) != 0 {
			t.Fatalf("retroactive duplicate EndStoppedRecording OnDrop got %d, want 0", len(dropped))
		}
	})
}

// Not parallel: registers copy-served kind in package-global registry.
func TestOnPruneAccountingConservation(t *testing.T) {
	registerOnPruneCopyServed(t)

	// Nil receiver DropBreakdown must return zero stats safely.
	var nilMgr *SyncMockManager
	if got := nilMgr.DropBreakdown(); got.TotalUncountedDrops() != 0 {
		t.Fatalf("nil DropBreakdown = %+v, want zero", got)
	}

	t.Run("unified conservation across kept, duplicate prune, outside-window prune, OnDrop, and given-up drops", func(t *testing.T) {
		out := make(chan *models.Mock, 64)
		maps := make(chan models.TestMockMapping, 64)
		mgr := openWindowManager(out, maps)
		mgr.pool = newHoldPool(4096)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		var added uint64
		add := func(mk *models.Mock) {
			if got := mgr.AddMock(mk); got != MockTaken {
				t.Fatalf("AddMock = %q, want MockTaken", got)
			}
			added++
		}

		// 1. Kept mock -> emitted.
		keptAt := now.Add(-2 * time.Second)
		add(pruneTestMockAt(keptAt, "cons-kept"))
		mgr.ResolveRange(keptAt.Add(-time.Millisecond), keptAt.Add(time.Millisecond), "tc-kept", true, false)

		// 2. Duplicate leftover -> OnPrune(PruneReasonDuplicate).
		dupAt := now.Add(-1500 * time.Millisecond)
		add(pruneTestMockAt(dupAt, "cons-dup"))
		mgr.ResolveRange(dupAt.Add(-time.Millisecond), dupAt.Add(time.Millisecond), "tc-dup", false, false)

		// 3. Deferred discarded-span stale cut retired at EndStoppedRecording -> OnPrune(PruneReasonOutsideWindow).
		dStart := now.Add(-StaleHorizon - 5*time.Second)
		mgr.NoteDiscardedWindow(dStart, dStart.Add(200*time.Millisecond))
		add(pruneTestMockAt(dStart.Add(50*time.Millisecond), "cons-deferred"))

		// 4. neededByNone stale cut outside discarded span -> OnPrune(PruneReasonOutsideWindow).
		add(copyServedPerTestMockAt(now.Add(-StaleHorizon-4*time.Second), "cons-nbn", "none"))

		// 5. Unowned stale cut outside discarded span -> OnDrop.
		add(pruneTestMockAt(now.Add(-StaleHorizon-3*time.Second), "cons-unowned"))

		mgr.SweepStaleMocks()

		// 6. Held duplicate leftover given up by hold bound -> GivenUpHeldDrops.
		wBound := mgr.OpenWindow(now.Add(-1200*time.Millisecond), nil)
		bigDup := boundMockAt(now.Add(-1100 * time.Millisecond))
		bigDup.ConnectionID = "conn-cons-givenup-held"
		add(bigDup)
		mgr.DeleteMocksStrictlyBefore(now.Add(-1000 * time.Millisecond))
		wBound.Close()

		// 7. Held stale mock inside discarded span evicted via 2x hard OOM backstop -> GivenUpDeferredDrops at stop.
		dOOM := now.Add(-StaleHorizon - 2*time.Second)
		mgr.NoteDiscardedWindow(dOOM, dOOM.Add(200*time.Millisecond))
		wClaim := mgr.OpenWindow(dOOM, nil)
		if !wClaim.Claim() {
			t.Fatalf("expected wClaim.Claim() to succeed")
		}
		bigOOM := boundMockAt(dOOM.Add(50 * time.Millisecond))
		bigOOM.ConnectionID = "conn-cons-givenup-def"
		add(bigOOM)
		mgr.SweepStaleMocks()
		wClaim.Close()

		// 8. Recent mock remaining in buffer -> inBuffer.
		add(pruneTestMockAt(now.Add(-500*time.Millisecond), "cons-buffered"))

		mgr.NoteStop(now)
		mgr.EndStoppedRecording()

		emitted := uint64(len(sentMocks(out)))
		pruned := prunedCol.snapshot()
		dropped := droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		breakdown := mgr.DropBreakdown()
		_, pd, _, bufSize := mgr.GetDropStats()

		if breakdown.GivenUpHeldDrops != 1 || breakdown.GivenUpDeferredDrops != 1 {
			t.Fatalf("breakdown = %+v, want GivenUpHeldDrops=1 GivenUpDeferredDrops=1", breakdown)
		}
		gotTotal := emitted + uint64(len(pruned)) + uint64(len(dropped)) + uint64(pd) + breakdown.TotalUncountedDrops() + uint64(bufSize)
		if gotTotal != added {
			t.Fatalf("conservation mismatch: added=%d != emitted(%d)+pruned(%d)+onDrop(%d)+pressure(%d)+unhooked(%d)+inBuffer(%d)=%d (breakdown=%+v)",
				added, emitted, len(pruned), len(dropped), pd, breakdown.TotalUncountedDrops(), bufSize, gotTotal, breakdown)
		}
	})

	t.Run("coalesced evicted spans during FlushDeferredCutDrops credit EvictedDeferredRetired for exact conservation", func(t *testing.T) {
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		// Two given-up mocks sharing the exact same timestamp coalesce into 1 closed span in deferredCutSpans.
		d1 := now.Add(-StaleHorizon - 5*time.Second)
		sameTS := d1.Add(50 * time.Millisecond)
		mgr.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
		w := mgr.OpenWindow(d1, nil)
		mgr.AddMock(pruneTestMockAt(sameTS, "coal-1"))
		mgr.AddMock(pruneTestMockAt(sameTS, "coal-2"))
		mgr.SweepStaleMocks()

		mgr.SetMemoryPressure(true)
		mgr.SetMemoryPressure(false)
		w.Close()
		mgr.FlushDeferredCutDrops()

		pruned := prunedCol.snapshot()
		dropped := droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		breakdown := mgr.DropBreakdown()
		_, _, _, bufSize := mgr.GetDropStats()
		const added = uint64(2)
		gotTotal := uint64(len(sentMocks(out))) + uint64(len(pruned)) + uint64(len(dropped)) + breakdown.TotalUncountedDrops() + uint64(bufSize)
		if len(dropped) != 1 || breakdown.EvictedDeferredRetired != 1 || gotTotal != added {
			t.Fatalf("coalesced FlushDeferredCutDrops conservation mismatch: added=%d onDrop=%d breakdown=%+v total=%d", added, len(dropped), breakdown, gotTotal)
		}
	})

	t.Run("EndStoppedRecording with OnPrune nil does not double-count with FlushDeferredCutDrops", func(t *testing.T) {
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)
		mgr.pool = newHoldPool(4096)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var droppedCol dropCollector
		mgr.OnDrop(droppedCol.callback())

		d1 := now.Add(-StaleHorizon - 5*time.Second)
		mgr.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
		wClaim := mgr.OpenWindow(d1, nil)
		if !wClaim.Claim() {
			t.Fatalf("expected wClaim.Claim() to succeed")
		}
		mgr.AddMock(boundMockAt(d1.Add(50 * time.Millisecond)))
		mgr.SweepStaleMocks()
		wClaim.Close()

		mgr.NoteStop(now)
		mgr.EndStoppedRecording()
		if got := mgr.DropBreakdown().TotalUncountedDrops(); got != 0 {
			t.Fatalf("unset OnPrune EndStoppedRecording credited armed span: got %d, want 0", got)
		}
		mgr.FlushDeferredCutDrops()
		breakdown := mgr.DropBreakdown()
		dropped := droppedCol.snapshot()
		if len(dropped) != 1 || breakdown.TotalUncountedDrops() != 0 {
			t.Fatalf("unset OnPrune EndStoppedRecording+Flush mismatch: onDrop=%d breakdown=%+v", len(dropped), breakdown)
		}
	})

	t.Run("unhooked EndSharedLossWipes conservation for both buffered and pressure-evicted deferred cuts", func(t *testing.T) {
		out1 := make(chan *models.Mock, 16)
		out2 := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out1, maps)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		// e1 is pressure-evicted (stub cleared, span armed in deferredCutSpans).
		d1 := now.Add(-StaleHorizon - 6*time.Second)
		mgr.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
		mgr.AddMock(pruneTestMockAt(d1.Add(50*time.Millisecond), "wipe-evicted-e1"))
		mgr.SweepStaleMocks()
		mgr.SetMemoryPressure(true)
		mgr.SetMemoryPressure(false)

		// e2 remains buffered in deferredCutMocks.
		d2 := now.Add(-StaleHorizon - 4*time.Second)
		mgr.NoteDiscardedWindow(d2, d2.Add(200*time.Millisecond))
		mgr.AddMock(pruneTestMockAt(d2.Add(50*time.Millisecond), "wipe-buffered-e2"))
		mgr.SweepStaleMocks()

		// Replacing output channel without FlushDeferredCutDrops wipes both via endSharedLoss.
		mgr.SetOutputChannel(out2)

		breakdown := mgr.DropBreakdown()
		_, _, _, bufSize := mgr.GetDropStats()
		if breakdown.EndSharedLossWipes != 2 {
			t.Fatalf("EndSharedLossWipes = %d, want 2 (1 evicted + 1 buffered)", breakdown.EndSharedLossWipes)
		}
		const added = uint64(2)
		gotTotal := uint64(len(sentMocks(out1))) + uint64(len(sentMocks(out2))) + uint64(len(prunedCol.snapshot())) + uint64(len(droppedCol.snapshot())) + breakdown.TotalUncountedDrops() + uint64(bufSize)
		if gotTotal != added {
			t.Fatalf("EndSharedLossWipes conservation mismatch: added=%d got=%d (breakdown=%+v)", added, gotTotal, breakdown)
		}
	})

	t.Run("undelivered held duplicate leftover given up by hold bound does not increment GivenUpHeldDrops", func(t *testing.T) {
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)
		mgr.pool = newHoldPool(1024)

		t0 := time.Now().Add(-2 * time.Second)
		w := mgr.OpenWindow(t0, nil)
		u := boundMockAt(t0.Add(10 * time.Millisecond))
		u.MarkUndelivered()
		mgr.AddMock(u)
		mgr.DeleteMocksStrictlyBefore(t0.Add(100 * time.Millisecond))
		w.Close()

		if got := mgr.DropBreakdown().GivenUpHeldDrops; got != 0 {
			t.Fatalf("undelivered held dup incremented GivenUpHeldDrops = %d, want 0", got)
		}
	})

	t.Run("unhooked GoneLetGoDrops conservation", func(t *testing.T) {
		out1 := make(chan *models.Mock, 16)
		out2 := make(chan *models.Mock, 16)
		maps1 := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out1, maps1)

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		t0 := time.Now().Add(-5 * time.Second)
		mgr.ResolveRange(t0, t0.Add(100*time.Millisecond), "tc-ended", true, false)
		mgr.NoteStop(t0.Add(time.Second))
		mgr.EndStoppedRecording()

		// Next recording attaches, then a late mock from the ended recording's window arrives.
		mgr.SetOutputChannel(out2)
		mgr.AddMock(pruneTestMockAt(t0.Add(50*time.Millisecond), "late-gone"))
		mgr.FlushOwnedWindows()

		breakdown := mgr.DropBreakdown()
		_, _, _, bufSize := mgr.GetDropStats()
		if breakdown.GoneLetGoDrops != 1 {
			t.Fatalf("GoneLetGoDrops = %d, want 1", breakdown.GoneLetGoDrops)
		}
		const added = uint64(1)
		gotTotal := uint64(len(sentMocks(out1))) + uint64(len(sentMocks(out2))) + uint64(len(prunedCol.snapshot())) + uint64(len(droppedCol.snapshot())) + breakdown.TotalUncountedDrops() + uint64(bufSize)
		if gotTotal != added {
			t.Fatalf("GoneLetGoDrops conservation mismatch: added=%d got=%d (breakdown=%+v)", added, gotTotal, breakdown)
		}
	})

	t.Run("unhooked OwedLetGoDrops conservation across handOwedLocked and EndStoppedRecording", func(t *testing.T) {
		// Path 1: handOwedLocked lets go of mock owed to ended recording after next recording attaches.
		out1 := make(chan *models.Mock, 16)
		maps1 := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out1, maps1)

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		stopAt := time.Now().Add(-10 * time.Second)
		mgr.NoteStop(stopAt)
		start1 := stopAt.Add(time.Second)
		k1 := mgr.OpenWindow(start1, nil)
		k1.Yield(start1.Add(5 * time.Millisecond))
		c1 := mgr.OpenWindow(start1.Add(8*time.Millisecond), nil)
		mgr.AddMock(pruneTestMockAt(start1.Add(10*time.Millisecond), "owed-next-rec"))
		k1.Keep()
		mgr.ResolveKept(k1, start1, start1.Add(20*time.Millisecond), "test-k1", false)
		k1.Close()
		mgr.EndStoppedRecording()

		out2 := make(chan *models.Mock, 16)
		mgr.SetOutputChannel(out2)
		c1.Close()
		mgr.FlushOwnedWindows()

		// Path 2: EndStoppedRecording drops m.owed when output channel is unbound.
		start2 := stopAt.Add(2 * time.Second)
		mgrUnbound := &SyncMockManager{
			buffer:            make([]*models.Mock, 0, 8),
			firstReqSeen:      true,
			resolvedTestCount: models.StartupMockTestCaseWindow,
		}
		var prunedUnbound pruneCollector
		var droppedUnbound dropCollector
		mgrUnbound.OnPrune(prunedUnbound.callback())
		mgrUnbound.OnDrop(droppedUnbound.callback())
		mgrUnbound.mu.Lock()
		mgrUnbound.owed = append(mgrUnbound.owed, owedMock{
			mock: pruneTestMockAt(start2.Add(15*time.Millisecond), "owed-unbound-stop"),
			to:   &resolvedWindow{testName: "test-u", keep: true},
		})
		mgrUnbound.mu.Unlock()
		mgrUnbound.NoteStop(start2.Add(time.Second))
		mgrUnbound.EndStoppedRecording()

		if got := mgr.DropBreakdown().OwedLetGoDrops; got != 1 {
			t.Fatalf("handOwedLocked OwedLetGoDrops = %d, want 1", got)
		}
		if got := mgrUnbound.DropBreakdown().OwedLetGoDrops; got != 1 {
			t.Fatalf("EndStoppedRecording OwedLetGoDrops = %d, want 1", got)
		}
		if len(prunedCol.snapshot()) != 0 || len(droppedCol.snapshot()) != 0 || len(prunedUnbound.snapshot()) != 0 || len(droppedUnbound.snapshot()) != 0 {
			t.Fatalf("owed let-go unexpectedly fired hooks: pruned=(%d,%d) dropped=(%d,%d)",
				len(prunedCol.snapshot()), len(prunedUnbound.snapshot()), len(droppedCol.snapshot()), len(droppedUnbound.snapshot()))
		}
	})

	t.Run("epoch-mismatched deferred cut credits EndSharedLossWipes for exact conservation", func(t *testing.T) {
		out1 := make(chan *models.Mock, 16)
		out2 := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out1, maps)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnDrop(droppedCol.callback())
		mgr.OnPrune(func(mk *models.Mock, reason PruneReason) {
			prunedCol.callback()(mk, reason)
			// Advance revokeEpoch via SetOutputChannel between ResolveRange's
			// m.mu.Unlock and cutDroppedItems so staleDisc hits epoch mismatch.
			if mk != nil && mk.Spec.Metadata["prune_tag"] == "dup-trigger" {
				mgr.SetOutputChannel(out2)
			}
		})

		t0 := now.Add(-2 * time.Second)
		d1 := now.Add(-StaleHorizon - 5*time.Second)
		mgr.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))

		mgr.AddMock(pruneTestMockAt(t0.Add(50*time.Millisecond), "dup-trigger"))
		mgr.AddMock(pruneTestMockAt(d1.Add(50*time.Millisecond), "stale-epoch-mismatch"))

		mgr.ResolveRange(t0, t0.Add(100*time.Millisecond), "dup-1", false, false)

		pruned := prunedCol.snapshot()
		dropped := droppedCol.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		bd := mgr.DropBreakdown()
		_, _, _, bufSize := mgr.GetDropStats()
		const added = uint64(2)
		gotTotal := uint64(len(sentMocks(out1))) + uint64(len(sentMocks(out2))) + uint64(len(pruned)) + uint64(len(dropped)) + bd.TotalUncountedDrops() + uint64(bufSize)
		if len(pruned) != 1 || len(dropped) != 0 || bd.EndSharedLossWipes != 1 || bufSize != 0 || gotTotal != added {
			t.Fatalf("epoch-mismatch conservation mismatch: added=%d pruned=%d onDrop=%d buf=%d breakdown=%+v total=%d",
				added, len(pruned), len(dropped), bufSize, bd, gotTotal)
		}
	})

	t.Run("EndRecording saves pre-stop buffered mocks when bound and credits EndRecordingBufferDrops when unsavable", func(t *testing.T) {
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var prunedCol pruneCollector
		var droppedCol dropCollector
		mgr.OnPrune(prunedCol.callback())
		mgr.OnDrop(droppedCol.callback())

		mgr.AddMock(pruneTestMockAt(now.Add(-time.Second), "end-buf-1"))
		mgr.AddMock(pruneTestMockAt(now.Add(-500*time.Millisecond), "end-buf-2"))
		mgr.AddMock(unreadAt(now.Add(-200*time.Millisecond), true))

		mgr.EndRecording()

		pruned := prunedCol.snapshot()
		dropped := droppedCol.snapshot()
		bd := mgr.DropBreakdown()
		_, pd, _, bufSize := mgr.GetDropStats()
		const addedCountable = uint64(2)
		sent := sentMocks(out)
		gotTotal := uint64(len(sent)) + uint64(len(pruned)) + uint64(len(dropped)) + uint64(pd) + bd.TotalUncountedDrops() + uint64(bufSize)
		if len(sent) != 2 || len(pruned) != 0 || len(dropped) != 0 || bufSize != 0 || bd.EndRecordingBufferDrops != 0 || gotTotal != addedCountable {
			t.Fatalf("EndRecording bound-save conservation mismatch: added=%d sent=%d pruned=%d onDrop=%d buf=%d breakdown=%+v total=%d",
				addedCountable, len(sent), len(pruned), len(dropped), bufSize, bd, gotTotal)
		}

		// When outChan is unbound (mocks cannot be saved), EndRecording clears
		// m.buffer and credits EndRecordingBufferDrops for exact conservation.
		mgrUnbound := New(nil)
		mgrUnbound.clock = func() time.Time { return now }
		mgrUnbound.SetFirstRequestSignaled()
		mgrUnbound.AddMock(pruneTestMockAt(now.Add(-time.Second), "end-unbound-1"))
		mgrUnbound.AddMock(pruneTestMockAt(now.Add(-500*time.Millisecond), "end-unbound-2"))
		mgrUnbound.AddMock(unreadAt(now.Add(-200*time.Millisecond), true))
		mgrUnbound.EndRecording()
		bdU := mgrUnbound.DropBreakdown()
		_, pdU, _, bufU := mgrUnbound.GetDropStats()
		gotU := uint64(pdU) + bdU.TotalUncountedDrops() + uint64(bufU)
		if bufU != 0 || bdU.EndRecordingBufferDrops != 2 || gotU != addedCountable {
			t.Fatalf("EndRecording unbound conservation mismatch: added=%d buf=%d breakdown=%+v total=%d",
				addedCountable, bufU, bdU, gotU)
		}
	})
}

func TestOnPruneRandomizedConservationProperty(t *testing.T) {
	t.Parallel()

	const (
		numSeeds = 64
		opsPer   = 120
	)
	budgets := []int64{2048, 4096, 8192, MaxHeldBytes}

	type refusedWin struct {
		start, end time.Time
	}

	for seed := int64(1); seed <= numSeeds; seed++ {
		seed := seed
		t.Run(fmt.Sprintf("seed-%02d", seed), func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewSource(seed * 7919))

			out := make(chan *models.Mock, 1024)
			maps := make(chan models.TestMockMapping, 1024)
			mgr := openWindowManager(out, maps)
			mgr.pool = newHoldPool(budgets[seed%int64(len(budgets))])

			// Anchor all mock/window timestamps safely before wall time so pressure
			// spans opened at time.Now() never accidentally match historical timestamps
			// unless explicitly intended.
			base := time.Now().Round(0).Add(-2 * time.Minute)
			curNow := base.Add(30 * time.Second)
			mgr.clock = func() time.Time { return curNow }

			var prunedCol pruneCollector
			var droppedCol dropCollector
			mgr.OnPrune(prunedCol.callback())
			mgr.OnDrop(droppedCol.callback())

			var (
				addedCountable       uint64
				refusedUnderPressure uint64
				emitted              uint64
				openWins             []*Window
				keptWins             []refusedWin
				sentTCNames          []string
				pressureOn           bool
				mockSeq              int
				tcSeq                int
			)

			// randTS picks a timestamp in [base, base+30s] with unique nanosecond offsets
			// per mock so attribution tuples stay unambiguous.
			randSpanStart := func() time.Time {
				return base.Add(time.Duration(rng.Intn(30000)) * time.Millisecond)
			}

			for step := 0; step < opsPer; step++ {
				op := rng.Intn(100)
				switch {
				case op < 30: // AddMock (mix of recent and stale timestamps, occasional large body)
					mockSeq++
					at := base.Add(time.Duration(rng.Intn(30000))*time.Millisecond + time.Duration(mockSeq)*time.Nanosecond)
					tag := fmt.Sprintf("s%d-m%d", seed, mockSeq)
					var mk *models.Mock
					if rng.Intn(6) == 0 {
						mk = boundMockAt(at)
						mk.ConnectionID = "conn-" + tag
						mk.Spec.Metadata = map[string]string{
							"prune_tag":       tag,
							"keploy_mock_pod": "pod-" + tag,
						}
					} else {
						mk = pruneTestMockAt(at, tag)
					}
					switch got := mgr.AddMock(mk); got {
					case MockTaken:
						addedCountable++
					case MockDroppedUnderPressure:
						refusedUnderPressure++
					default:
						t.Fatalf("unexpected AddMock outcome %q", got)
					}

				case op < 42: // NoteDiscardedWindow
					s := randSpanStart()
					e := s.Add(time.Duration(10+rng.Intn(400)) * time.Millisecond)
					mgr.NoteDiscardedWindow(s, e)

				case op < 52: // OpenWindow
					if len(openWins) < 5 {
						s := randSpanStart()
						w := mgr.OpenWindow(s, nil)
						if rng.Intn(5) == 0 {
							w.Claim()
						}
						openWins = append(openWins, w)
					}

				case op < 62: // ResolveRange (kept or duplicate) or ResolveKept on an open window
					tcSeq++
					if len(openWins) > 0 && rng.Intn(2) == 0 {
						idx := rng.Intn(len(openWins))
						w := openWins[idx]
						openWins = append(openWins[:idx], openWins[idx+1:]...)
						end := w.Start().Add(time.Duration(10+rng.Intn(500)) * time.Millisecond)
						if w.Keep() {
							mgr.ResolveKept(w, w.Start(), end, fmt.Sprintf("kept-w-%d", tcSeq), false)
						}
						w.Close()
					} else {
						s := randSpanStart()
						e := s.Add(time.Duration(10+rng.Intn(400)) * time.Millisecond)
						keep := rng.Intn(2) == 0
						mgr.ResolveRange(s, e, fmt.Sprintf("tc-%d", tcSeq), keep, false)
					}

				case op < 68: // Close an open window without keeping
					if len(openWins) > 0 {
						idx := rng.Intn(len(openWins))
						w := openWins[idx]
						openWins = append(openWins[:idx], openWins[idx+1:]...)
						w.Close()
					}

				case op < 74: // DeleteMocksStrictlyBefore
					mgr.DeleteMocksStrictlyBefore(randSpanStart())

				case op < 80: // SweepStaleMocks (sometimes advancing virtual clock)
					if rng.Intn(3) == 0 {
						curNow = curNow.Add(time.Duration(1+rng.Intn(4)) * time.Second)
					}
					mgr.SweepStaleMocks()

				case op < 86: // CheckedBefore (random timestamp -- earlier OR later than future kept tests)
					mgr.CheckedBefore(randSpanStart())

				case op < 90: // SendingTestCase or SendTestCaseOfDests (including occasional send refusal)
					tcSeq++
					s := randSpanStart()
					e := s.Add(time.Duration(20+rng.Intn(800)) * time.Millisecond)

					var name string
					var sent bool
					if rng.Intn(2) == 0 {
						name = fmt.Sprintf("send-%d", tcSeq)
						sent = mgr.SendingTestCase(name, s, e)
					} else {
						name = fmt.Sprintf("dest-%d", tcSeq)
						allowSend := rng.Intn(5) != 0
						sent = SendTestCaseOfDests(
							[]SendTestCaseDest{{Mgr: mgr, Dest: "pod-prop"}},
							name,
							s, e,
							func() bool { return allowSend },
						)
					}
					keptWins = append(keptWins, refusedWin{start: wallTime(s), end: wallTime(e)})
					if sent {
						sentTCNames = append(sentTCNames, name)
					}

				case op < 92: // RevokeTestCase on a previously sent kept test case
					if len(sentTCNames) > 0 {
						idx := rng.Intn(len(sentTCNames))
						name := sentTCNames[idx]
						sentTCNames = append(sentTCNames[:idx], sentTCNames[idx+1:]...)
						mgr.RevokeTestCase(name)
					}

				case op < 94: // NoteLeftOut (pre-SendingTestCase kept-test suppression)
					s := randSpanStart()
					e := s.Add(time.Duration(20+rng.Intn(800)) * time.Millisecond)
					mgr.NoteLeftOut(s, e)
					keptWins = append(keptWins, refusedWin{start: wallTime(s), end: wallTime(e)})

				case op < 96: // FlushOwnedWindows
					mgr.FlushOwnedWindows()

				case op < 98: // Out-of-band dropOut (sharedLoss or lostOver)
					s := randSpanStart()
					if rng.Intn(2) == 0 {
						shared := addMockTo("prop-shared", true)
						shared.Spec.ReqTimestampMock = s
						shared.Spec.ResTimestampMock = s.Add(time.Millisecond)
						shared.TestModeInfo.Lifetime = models.LifetimeSession
						shared.TestModeInfo.LifetimeDerived = true
						mgr.dropOut(shared, "", mgr.revokeEpoch.Load(), string(MockDroppedOutputFull))
					} else {
						lostPT := pruneTestMockAt(s, "prop-lostover")
						mgr.dropOut(lostPT, "", mgr.revokeEpoch.Load(), string(MockDroppedOutputFull))
					}

				default: // Toggle SetMemoryPressure
					pressureOn = !pressureOn
					mgr.SetMemoryPressure(pressureOn)
				}

				emitted += uint64(len(sentMocks(out)))
			}

			// Clean teardown of in-flight state before terminal settlement.
			if pressureOn {
				mgr.SetMemoryPressure(false)
			}
			for _, w := range openWins {
				w.Close()
			}
			if got := heldCount(mgr); got != 0 {
				t.Fatalf("seed %d: heldCount = %d after closing all open windows, want 0", seed, got)
			}
			mgr.FlushOwnedWindows()
			emitted += uint64(len(sentMocks(out)))

			// Terminal settlement across 5 real recording lifecycles.
			switch seed % 5 {
			case 0: // Single-runtime: EndStoppedRecording alone (no Flush)
				mgr.NoteStop(curNow.Add(time.Hour))
				mgr.EndStoppedRecording()
			case 1: // EndStoppedRecording followed by FlushDeferredCutDrops
				mgr.NoteStop(curNow.Add(time.Hour))
				mgr.EndStoppedRecording()
				mgr.FlushDeferredCutDrops()
			case 2: // FlushDeferredCutDrops followed by EndStoppedRecording
				mgr.FlushDeferredCutDrops()
				mgr.NoteStop(curNow.Add(time.Hour))
				mgr.EndStoppedRecording()
			case 3: // New output channel (endSharedLoss) without EndStoppedRecording or Flush
				out2 := make(chan *models.Mock, 16)
				mgr.SetOutputChannel(out2)
				emitted += uint64(len(sentMocks(out2)))
			case 4: // Full EndRecording (FlushOwnedWindows + EndStoppedRecording + buffer clear)
				mgr.EndRecording()
			}
			emitted += uint64(len(sentMocks(out)))

			events := prunedCol.eventsSnapshot()
			pruned := prunedCol.snapshot()
			dropped := droppedCol.snapshot()
			assertDisjointPruneDrop(t, pruned, dropped)

			// Order-independent invariant: NO mock reported as PruneReasonOutsideWindow
			// may overlap ANY kept window (sent, refused, revoked, or NoteLeftOut),
			// regardless of whether the cut happened before or after the kept test.
			for _, ev := range events {
				if ev.reason != PruneReasonOutsideWindow || ev.mock == nil {
					continue
				}
				mStart := wallTime(ev.mock.Spec.ReqTimestampMock)
				mEnd := mStart
				if ev.mock.ConnectionID == "" && ev.mock.Spec.Metadata["prune_tag"] == "" && !ev.mock.Spec.ResTimestampMock.IsZero() {
					// Compacted pendingPruneStub spans [e.start, e.end] of request instants.
					mEnd = wallTime(ev.mock.Spec.ResTimestampMock)
				}
				for _, kw := range keptWins {
					if !mEnd.Before(kw.start) && !mStart.After(kw.end) {
						t.Fatalf("seed %d: mock [%v, %v] (md=%v) fired OnPrune(%q) despite overlapping kept window [%v, %v]",
							seed, mStart, mEnd, ev.mock.Spec.Metadata, ev.reason, kw.start, kw.end)
					}
				}
			}

			_, pressureDropped, _, bufSize := mgr.GetDropStats()
			if seed%5 == 4 && bufSize != 0 {
				t.Fatalf("seed %d (EndRecording): bufSize = %d, want 0", seed, bufSize)
			}
			bd := mgr.DropBreakdown()
			pressureFromTaken := uint64(pressureDropped) - refusedUnderPressure
			gotTotal := emitted + uint64(len(pruned)) + uint64(len(dropped)) + pressureFromTaken + bd.TotalUncountedDrops() + uint64(bufSize)
			if gotTotal != addedCountable {
				t.Fatalf("seed %d (mode=%d): conservation mismatch: added=%d != emitted(%d)+pruned(%d)+onDrop(%d)+pressureFromTaken(%d)+unhooked(%d)+inBuffer(%d)=%d (breakdown=%+v)",
					seed, seed%5, addedCountable, emitted, len(pruned), len(dropped), pressureFromTaken, bd.TotalUncountedDrops(), bufSize, gotTotal, bd)
			}
		})
	}

	// Verify undelivered mocks mixed into randomized operations never fire OnPrune or OnDrop.
	t.Run("undelivered-never-hooked", func(t *testing.T) {
		t.Parallel()
		for seed := int64(1); seed <= 16; seed++ {
			rng := rand.New(rand.NewSource(seed * 104729))
			out := make(chan *models.Mock, 512)
			maps := make(chan models.TestMockMapping, 512)
			mgr := openWindowManager(out, maps)
			mgr.pool = newHoldPool(budgets[seed%int64(len(budgets))])

			base := time.Now().Round(0).Add(-2 * time.Minute)
			curNow := base.Add(30 * time.Second)
			mgr.clock = func() time.Time { return curNow }

			var prunedCol pruneCollector
			var droppedCol dropCollector
			mgr.OnPrune(prunedCol.callback())
			mgr.OnDrop(droppedCol.callback())

			var openWins []*Window
			for step := 0; step < 80; step++ {
				op := rng.Intn(100)
				s := base.Add(time.Duration(rng.Intn(30000)) * time.Millisecond)
				switch {
				case op < 35:
					u := unreadAt(s.Add(time.Duration(step+1)*time.Nanosecond), true)
					mgr.AddMock(u)
				case op < 50:
					mgr.NoteDiscardedWindow(s, s.Add(200*time.Millisecond))
				case op < 65:
					if len(openWins) < 4 {
						openWins = append(openWins, mgr.OpenWindow(s, nil))
					}
				case op < 75:
					mgr.ResolveRange(s, s.Add(200*time.Millisecond), fmt.Sprintf("u-%d", step), rng.Intn(2) == 0, false)
				case op < 85:
					mgr.SweepStaleMocks()
				case op < 92:
					mgr.CheckedBefore(s)
				default:
					mgr.SendingTestCase(fmt.Sprintf("us-%d", step), s, s.Add(300*time.Millisecond))
				}
				_ = sentMocks(out)
			}
			for _, w := range openWins {
				w.Close()
			}
			mgr.FlushOwnedWindows()
			mgr.NoteStop(curNow.Add(time.Hour))
			mgr.EndStoppedRecording()
			mgr.FlushDeferredCutDrops()

			if got := len(prunedCol.snapshot()); got != 0 {
				t.Fatalf("seed %d: undelivered mocks fired OnPrune %d times, want 0", seed, got)
			}
			if got := len(droppedCol.snapshot()); got != 0 {
				t.Fatalf("seed %d: undelivered mocks fired OnDrop %d times, want 0", seed, got)
			}
		}
	})
}

// Not parallel: out-queue byte-bound subtest adjusts package-wide processOutQueued.
func TestOnPruneLossPathsNeverFire(t *testing.T) {
	t.Run("output closed drop fires OnDrop only", func(t *testing.T) {
		mgr := New(zap.NewNop())
		mgr.SetOutputChannel(make(chan *models.Mock, 4))
		mgr.CloseOutChan()

		var pruned, dropped atomic.Int64
		mgr.OnPrune(func(*models.Mock, PruneReason) { pruned.Add(1) })
		mgr.OnDrop(func(*models.Mock) { dropped.Add(1) })

		if got := mgr.AddMock(addMockTo("closed", false)); got != MockDroppedOutputClosed {
			t.Fatalf("AddMock after CloseOutChan = %q, want %q", got, MockDroppedOutputClosed)
		}
		if dropped.Load() != 1 {
			t.Fatalf("OnDrop = %d, want 1", dropped.Load())
		}
		if pruned.Load() != 0 {
			t.Fatalf("OnPrune = %d on closed output drop, want 0", pruned.Load())
		}
	})

	t.Run("out-queue byte-bound drop fires OnDrop only", func(t *testing.T) {
		ch := make(chan *models.Mock, 1)
		ch <- &models.Mock{Name: "filler"}
		clk := &stall.ManualClock{}
		mgr := New(zap.NewNop())
		mgr.outClock, mgr.outStall = clk, time.Hour
		mgr.SetOutputChannel(ch)

		var pruned, dropped atomic.Int64
		mgr.OnPrune(func(*models.Mock, PruneReason) { pruned.Add(1) })
		mgr.OnDrop(func(*models.Mock) { dropped.Add(1) })

		processOutQueued.Add(outQueueMaxBytes)
		defer processOutQueued.Add(-outQueueMaxBytes)

		inHand := addMockTo("qfull", false)
		if got := mgr.AddMock(inHand); got != MockTaken {
			t.Fatalf("first mock behind full channel = %q, want %q", got, MockTaken)
		}
		waitClockPending(t, clk)

		behind := addMockTo("qfull", false)
		if got := mgr.AddMock(behind); got != MockDroppedOutputFull {
			t.Fatalf("overflow mock = %q, want %q", got, MockDroppedOutputFull)
		}
		<-ch
		<-ch
		waitOutQueue(t, mgr)

		if dropped.Load() != 1 {
			t.Fatalf("OnDrop = %d, want 1", dropped.Load())
		}
		if pruned.Load() != 0 {
			t.Fatalf("OnPrune = %d on out-queue full drop, want 0", pruned.Load())
		}
	})

	t.Run("memory pressure AddMock and buffer wipe never fire OnPrune", func(t *testing.T) {
		mgr := &SyncMockManager{firstReqSeen: true, resolvedTestCount: models.StartupMockTestCaseWindow}
		var pruned atomic.Int64
		mgr.OnPrune(func(*models.Mock, PruneReason) { pruned.Add(1) })

		mgr.SetMemoryPressure(true)
		during := time.Now()
		if got := mgr.AddMock(addMockTo("press", false)); got != MockDroppedUnderPressure {
			t.Fatalf("AddMock under pressure = %q, want %q", got, MockDroppedUnderPressure)
		}
		mgr.SetMemoryPressure(false)

		// Inject a pressure-era mock into buffer and trigger wipe on next pressure transition.
		wiped := httpMockAt(during)
		mgr.mu.Lock()
		mgr.buffer = append(mgr.buffer, wiped)
		mgr.mu.Unlock()

		mgr.SetMemoryPressure(true)
		defer mgr.SetMemoryPressure(false)

		if _, pressureDropped, _, bufLen := mgr.GetDropStats(); pressureDropped < 2 || bufLen != 0 {
			t.Fatalf("pressureDropped=%d bufLen=%d, want >=2 and 0", pressureDropped, bufLen)
		}
		if pruned.Load() != 0 {
			t.Fatalf("OnPrune = %d on memory pressure drops, want 0", pruned.Load())
		}
	})

	t.Run("EndRecording and MockDroppedNoRecording never fire OnPrune", func(t *testing.T) {
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		var pruned atomic.Int64
		mgr.OnPrune(func(*models.Mock, PruneReason) { pruned.Add(1) })

		// Recent unowned mock remains in buffer through FlushOwnedWindows and is
		// discarded by EndRecording's buffer clear.
		mgr.AddMock(pruneTestMockAt(time.Now(), "buffered-at-end"))
		mgr.EndRecording()

		if got := mgr.AddMock(pruneTestMockAt(time.Now(), "after-end")); got != MockDroppedNoRecording {
			t.Fatalf("AddMock after EndRecording = %q, want %q", got, MockDroppedNoRecording)
		}
		if pruned.Load() != 0 {
			t.Fatalf("OnPrune = %d on EndRecording / MockDroppedNoRecording, want 0", pruned.Load())
		}
	})

	t.Run("stop given-up held mock never fires OnPrune", func(t *testing.T) {
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		var pruned atomic.Int64
		mgr.OnPrune(func(*models.Mock, PruneReason) { pruned.Add(1) })

		t0 := time.Now().Add(-2 * time.Second)
		w := mgr.OpenWindow(t0, nil)
		mgr.AddMock(pruneTestMockAt(t0.Add(10*time.Millisecond), "held-at-stop"))
		mgr.DeleteMocksStrictlyBefore(t0.Add(100 * time.Millisecond))
		if got := heldCount(mgr); got != 1 {
			t.Fatalf("heldCount = %d, want 1", got)
		}

		mgr.NoteStop(t0.Add(time.Second))
		mgr.EndStoppedRecording()
		if !w.LeftAtStop() {
			t.Fatalf("expected window to be given up at stop")
		}
		w.Close()

		if pruned.Load() != 0 {
			t.Fatalf("OnPrune = %d on stop give-up, want 0", pruned.Load())
		}
		if got := mgr.DropBreakdown().GivenUpHeldDrops; got != 1 {
			t.Fatalf("GivenUpHeldDrops = %d, want 1", got)
		}
	})

	t.Run("undelivered answers never fire OnPrune", func(t *testing.T) {
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var pruned atomic.Int64
		mgr.OnPrune(func(*models.Mock, PruneReason) { pruned.Add(1) })

		// 1. Duplicate ResolveRange.
		uDup := unreadAt(now.Add(-time.Second), true)
		mgr.AddMock(uDup)
		mgr.ResolveRange(now.Add(-2*time.Second), now, "dup", false, false)

		// 2. DeleteMocksStrictlyBefore.
		uDel := unreadAt(now.Add(-500*time.Millisecond), true)
		mgr.AddMock(uDel)
		mgr.DeleteMocksStrictlyBefore(now)

		// 3. Deferred discarded-span stale cutoff + EndStoppedRecording.
		dStart := now.Add(-StaleHorizon - 2*time.Second)
		mgr.NoteDiscardedWindow(dStart, dStart.Add(500*time.Millisecond))
		uStale := unreadAt(dStart.Add(100*time.Millisecond), true)
		mgr.AddMock(uStale)
		mgr.SweepStaleMocks()

		// 4. Held then Window.Close.
		w := mgr.OpenWindow(now.Add(-3*time.Second), nil)
		uHeld := unreadAt(now.Add(-2*time.Second), true)
		mgr.AddMock(uHeld)
		mgr.DeleteMocksStrictlyBefore(now)
		if got := heldCount(mgr); got != 1 {
			t.Fatalf("heldCount = %d for held undelivered mock, want 1", got)
		}
		w.Close()

		mgr.NoteStop(now)
		mgr.EndStoppedRecording()

		if pruned.Load() != 0 {
			t.Fatalf("OnPrune = %d on undelivered mocks, want 0", pruned.Load())
		}
	})
}

func TestOnPruneReentrancyAndRaceSafety(t *testing.T) {
	t.Parallel()

	t.Run("reentrant GetDropStats inside OnPrune does not deadlock", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 64)
		maps := make(chan models.TestMockMapping, 64)
		mgr := openWindowManager(out, maps)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var extMu sync.Mutex
		var calls atomic.Int64
		mgr.OnPrune(func(*models.Mock, PruneReason) {
			extMu.Lock()
			defer extMu.Unlock()
			// Acquires m.mu, sharedLossMu, and atomics; would deadlock if OnPrune ran under any manager lock.
			_, _, _, _ = mgr.GetDropStats()
			_ = mgr.OpenWindows()
			_ = mgr.DropCount()
			_ = mgr.DropBreakdown()
			mgr.CheckedBefore(now.Add(-24 * time.Hour))
			calls.Add(1)
		})

		t0 := now.Add(-2 * time.Second)
		// 1. ResolveRange(keep=false)
		mgr.AddMock(pruneTestMockAt(t0.Add(10*time.Millisecond), "r1"))
		mgr.ResolveRange(t0, t0.Add(50*time.Millisecond), "dup-1", false, false)

		// 2. DeleteMocksStrictlyBefore
		mgr.AddMock(pruneTestMockAt(t0.Add(60*time.Millisecond), "r2"))
		mgr.DeleteMocksStrictlyBefore(t0.Add(100 * time.Millisecond))

		// 3. FlushOwnedWindows (retroactive duplicate)
		mgr.AddMock(pruneTestMockAt(t0.Add(20*time.Millisecond), "r3"))
		mgr.FlushOwnedWindows()

		// 4. Window.Close (held duplicate leftover)
		w := mgr.OpenWindow(t0.Add(200*time.Millisecond), nil)
		mgr.AddMock(pruneTestMockAt(t0.Add(210*time.Millisecond), "r4"))
		mgr.DeleteMocksStrictlyBefore(t0.Add(300 * time.Millisecond))
		w.Close()

		// 5. EndStoppedRecording retirement of deferred discarded-span cut
		dStart := now.Add(-StaleHorizon - 2*time.Second)
		mgr.NoteDiscardedWindow(dStart, dStart.Add(500*time.Millisecond))
		mgr.AddMock(pruneTestMockAt(dStart.Add(100*time.Millisecond), "r5"))
		mgr.SweepStaleMocks()
		mgr.NoteStop(now)
		mgr.EndStoppedRecording()

		if got := calls.Load(); got != 5 {
			t.Fatalf("reentrant OnPrune calls = %d, want 5", got)
		}
	})

	t.Run("concurrent prunes and callback toggles under race", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 1024)
		maps := make(chan models.TestMockMapping, 1024)
		mgr := openWindowManager(out, maps)

		var calls atomic.Int64
		cb := func(*models.Mock, PruneReason) {
			_, _, _, _ = mgr.GetDropStats()
			_ = mgr.DropBreakdown()
			calls.Add(1)
		}
		mgr.OnPrune(cb)

		base := time.Now().Add(-30 * time.Second)
		var wg sync.WaitGroup
		wg.Add(4)

		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				mgr.AddMock(pruneTestMockAt(base.Add(time.Duration(i)*time.Millisecond), "c"))
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				s := base.Add(time.Duration(i*4) * time.Millisecond)
				mgr.ResolveRange(s, s.Add(3*time.Millisecond), "dup", false, false)
				mgr.FlushOwnedWindows()
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				w := mgr.OpenWindow(base.Add(time.Duration(i*4)*time.Millisecond), nil)
				mgr.DeleteMocksStrictlyBefore(base.Add(time.Duration(i*4+2) * time.Millisecond))
				w.Close()
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if i%2 == 0 {
					mgr.OnPrune(nil)
				} else {
					mgr.OnPrune(cb)
				}
				mgr.SweepStaleMocks()
				mgr.CheckedBefore(base.Add(time.Duration(i) * time.Millisecond))
			}
		}()

		wg.Wait()
		// Drain out channel cleanly.
		_ = sentMocks(out)
	})
}

func TestOnPruneNilSafety(t *testing.T) {
	t.Parallel()

	// Nil receiver must not panic.
	var nilMgr *SyncMockManager
	nilMgr.OnPrune(func(*models.Mock, PruneReason) {})
	nilMgr.OnPrune(nil)

	out := make(chan *models.Mock, 16)
	maps := make(chan models.TestMockMapping, 16)
	mgr := openWindowManager(out, maps)

	// Install, observe prune, clear with nil, confirm cleared callback is not invoked.
	var col pruneCollector
	mgr.OnPrune(col.callback())

	t0 := time.Now().Add(-2 * time.Second)
	mk1 := pruneTestMockAt(t0.Add(10*time.Millisecond), "before-clear")
	mgr.AddMock(mk1)
	mgr.ResolveRange(t0, t0.Add(50*time.Millisecond), "dup-1", false, false)
	if got := len(col.snapshot()); got != 1 {
		t.Fatalf("OnPrune before clear = %d, want 1", got)
	}

	mgr.OnPrune(nil)

	mk2 := pruneTestMockAt(t0.Add(110*time.Millisecond), "after-clear")
	mgr.AddMock(mk2)
	mgr.ResolveRange(t0.Add(100*time.Millisecond), t0.Add(150*time.Millisecond), "dup-2", false, false)
	if got := len(col.snapshot()); got != 1 {
		t.Fatalf("OnPrune after OnPrune(nil) = %d, want 1", got)
	}
}

// Not parallel: testing.AllocsPerRun requires sequential execution for exact counts.
func TestOnPruneZeroAllocWhenUnset(t *testing.T) {
	mgr := &SyncMockManager{
		buffer:            make([]*models.Mock, 0, 8),
		firstReqSeen:      true,
		resolvedTestCount: models.StartupMockTestCaseWindow,
		pool:              newHoldPool(MaxHeldBytes),
	}
	mgr.SetLogger(zap.NewNop())

	t0 := time.Now().Add(-2 * time.Second)
	mk := pruneTestMockAt(t0.Add(10*time.Millisecond), "zero-alloc")
	horizon := t0.Add(100 * time.Millisecond)

	// Direct check: recordPrunedLocked must not allocate tally.pruned when unset.
	var tally dropTally
	mgr.mu.Lock()
	mgr.recordPrunedLocked(&tally, mk)
	mgr.mu.Unlock()
	if tally.pruned != nil {
		t.Fatalf("recordPrunedLocked allocated slice when OnPrune unset: len=%d", len(tally.pruned))
	}

	// Warm up one pass so lazy internal structures (windowIndex) are initialized.
	mgr.mu.Lock()
	mgr.buffer = append(mgr.buffer[:0], mk)
	mgr.mu.Unlock()
	mgr.DeleteMocksStrictlyBefore(horizon)

	// Full DeleteMocksStrictlyBefore path with OnPrune unset must do 0 allocations.
	allocsUnset := testing.AllocsPerRun(50, func() {
		mgr.mu.Lock()
		mgr.buffer = append(mgr.buffer[:0], mk)
		mgr.mu.Unlock()
		mgr.DeleteMocksStrictlyBefore(horizon)
	})
	if allocsUnset != 0 {
		t.Fatalf("DeleteMocksStrictlyBefore with OnPrune unset allocated %.1f allocs/run, want 0", allocsUnset)
	}

	// Verify that installing OnPrune exercises the collection slice on the same path.
	var pruned atomic.Int64
	mgr.OnPrune(func(*models.Mock, PruneReason) { pruned.Add(1) })
	allocsSet := testing.AllocsPerRun(10, func() {
		mgr.mu.Lock()
		mgr.buffer = append(mgr.buffer[:0], mk)
		mgr.mu.Unlock()
		mgr.DeleteMocksStrictlyBefore(horizon)
	})
	if pruned.Load() == 0 || allocsSet <= allocsUnset {
		t.Fatalf("expected OnPrune set to fire and allocate pruned slice: pruned=%d allocsSet=%.1f allocsUnset=%.1f", pruned.Load(), allocsSet, allocsUnset)
	}
}

func TestOnPruneKeployPodMetadataSurvivesCompaction(t *testing.T) {
	t.Parallel()

	t.Run("EndStoppedRecording OnPrune preserves keploy.pod", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)
		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var gotPods []string
		var gotReasons []PruneReason
		mgr.OnPrune(func(m *models.Mock, r PruneReason) {
			if m != nil && m.Spec.Metadata != nil {
				gotPods = append(gotPods, m.Spec.Metadata["keploy.pod"])
			} else {
				gotPods = append(gotPods, "")
			}
			gotReasons = append(gotReasons, r)
		})
		d1 := now.Add(-StaleHorizon - 5*time.Second)
		mgr.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
		mk := pruneTestMockAt(d1.Add(50*time.Millisecond), "pod-prune")
		mk.Spec.Metadata = map[string]string{"keploy.pod": "orders-pod-a"}
		mgr.AddMock(mk)
		mgr.SweepStaleMocks()
		mgr.CheckedBefore(now)
		mgr.NoteStop(now)
		mgr.EndStoppedRecording()

		if len(gotPods) != 1 || gotPods[0] != "orders-pod-a" || gotReasons[0] != PruneReasonOutsideWindow {
			t.Fatalf("gotPods=%v gotReasons=%v, want [orders-pod-a] [%s]", gotPods, gotReasons, PruneReasonOutsideWindow)
		}
	})

	t.Run("fail-closed OnDrop from pendingPrunes preserves keploy.pod", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := openWindowManager(out, maps)
		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var pruned atomic.Int64
		var dropPods []string
		mgr.OnPrune(func(*models.Mock, PruneReason) { pruned.Add(1) })
		mgr.OnDrop(func(m *models.Mock) {
			if m != nil && m.Spec.Metadata != nil {
				dropPods = append(dropPods, m.Spec.Metadata["keploy.pod"])
			} else {
				dropPods = append(dropPods, "")
			}
		})
		d1 := now.Add(-StaleHorizon - 5*time.Second)
		mgr.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
		mk := pruneTestMockAt(d1.Add(50*time.Millisecond), "pod-drop")
		mk.Spec.Metadata = map[string]string{"keploy.pod": "orders-pod-b"}
		mgr.AddMock(mk)
		mgr.SweepStaleMocks()
		mgr.CheckedBefore(now)
		// Late kept window overlaps the compacted pendingPrunes entry -> fail-closed OnDrop.
		if sent := mgr.SendingTestCase("late-kept-pod", d1.Add(-10*time.Millisecond), d1.Add(250*time.Millisecond)); sent {
			t.Fatalf("expected late kept test overlapping deferred cut to be refused")
		}
		mgr.NoteStop(now)
		mgr.EndStoppedRecording()

		if pruned.Load() != 0 {
			t.Fatalf("pruned=%d, want 0", pruned.Load())
		}
		if len(dropPods) != 1 || dropPods[0] != "orders-pod-b" {
			t.Fatalf("dropPods=%v, want [orders-pod-b]", dropPods)
		}
	})
}

func TestDropBreakdownIngressUncountedDrops(t *testing.T) {
	t.Parallel()
	out := make(chan *models.Mock, 16)
	maps := make(chan models.TestMockMapping, 16)
	mgr := openWindowManager(out, maps)
	now := time.Now().Round(0)
	mgr.clock = func() time.Time { return now }

	// 1. PressureDropsCountable counts non-undelivered pressure drops and skips undelivered.
	mgr.SetMemoryPressure(true)
	duringPressure := time.Now()
	countablePressure := pruneTestMockAt(duringPressure, "pressure-countable")
	if d := mgr.AddMock(countablePressure); d != MockDroppedUnderPressure {
		t.Fatalf("AddMock under pressure = %v, want MockDroppedUnderPressure", d)
	}
	unreadPressure := pruneTestMockAt(duringPressure, "pressure-unread")
	unreadPressure.MarkUndelivered()
	if d := mgr.AddMock(unreadPressure); d != MockDroppedUnderPressure {
		t.Fatalf("AddMock unread under pressure = %v, want MockDroppedUnderPressure", d)
	}
	mgr.SetMemoryPressure(false)

	bd := mgr.DropBreakdown()
	if bd.PressureDropsCountable != 1 {
		t.Fatalf("PressureDropsCountable = %d, want 1", bd.PressureDropsCountable)
	}
	if bd.TotalUncountedDrops() != 0 {
		t.Fatalf("TotalUncountedDrops() = %d, want 0 (pressure excluded)", bd.TotalUncountedDrops())
	}

	// 2. RefusedAtStopDrops skips undelivered and nil.
	mgr.NotePostRecordRefusedAtStop(nil)
	mgr.NotePostRecordRefusedAtStop(unreadPressure)
	mgr.NotePostRecordRefusedAtStop(pruneTestMockAt(now.Add(12*time.Millisecond), "refused-stop"))
	bd = mgr.DropBreakdown()
	if bd.RefusedAtStopDrops != 1 {
		t.Fatalf("RefusedAtStopDrops = %d, want 1", bd.RefusedAtStopDrops)
	}

	// 3. NoRecordingDrops counts post-end AddMock and SendConfigMock for non-undelivered mocks only.
	mgr.EndRecording()
	if d := mgr.AddMock(pruneTestMockAt(now.Add(13*time.Millisecond), "after-end")); d != MockDroppedNoRecording {
		t.Fatalf("AddMock after EndRecording = %v, want MockDroppedNoRecording", d)
	}
	if d := mgr.SendConfigMock(pruneTestMockAt(now.Add(14*time.Millisecond), "cfg-after-end")); d != MockDroppedNoRecording {
		t.Fatalf("SendConfigMock after EndRecording = %v, want MockDroppedNoRecording", d)
	}
	if d := mgr.AddMock(unreadPressure); d != MockDroppedNoRecording {
		t.Fatalf("AddMock unread after EndRecording = %v, want MockDroppedNoRecording", d)
	}
	bd = mgr.DropBreakdown()
	if bd.NoRecordingDrops != 2 {
		t.Fatalf("NoRecordingDrops = %d, want 2", bd.NoRecordingDrops)
	}
	if got := bd.TotalIngressUncountedDrops(); got != bd.TotalUncountedDrops()+4 {
		t.Fatalf("TotalIngressUncountedDrops() = %d, want %d", got, bd.TotalUncountedDrops()+4)
	}
}

// TestOnPruneLeftoverProductionOrder exercises the exact production stop/end
// call order (NoteStop -> EndStoppedRecording or StartRecordSession ->
// TakeLeftovers -> NoteLeftOut) across all 16 combinations of late/early window
// open, close before/after end, end trigger, and CheckedBefore compaction. A
// deferred discarded-span stale cut inside a stop-in-flight leftover window
// must fire OnDrop immediately at recording end and never OnPrune.
func TestOnPruneLeftoverProductionOrder(t *testing.T) {
	t.Parallel()
	for _, lateOpen := range []bool{false, true} {
		for _, closeBeforeEnd := range []bool{true, false} {
			for _, endBy := range []string{"EndStoppedRecording", "StartRecordSession"} {
				for _, checked := range []bool{false, true} {
					name := fmt.Sprintf("lateOpen=%v/closeBeforeEnd=%v/endBy=%s/checkedBefore=%v", lateOpen, closeBeforeEnd, endBy, checked)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						out := make(chan *models.Mock, 16)
						mgr := openWindowManager(out, make(chan models.TestMockMapping, 16))
						base := time.Now().Round(0).Add(-time.Minute)
						now := base.Add(time.Second)
						mgr.clock = func() time.Time { return now }

						var pc pruneCollector
						var dc dropCollector
						mgr.OnPrune(pc.callback())
						mgr.OnDrop(dc.callback())

						ks := base.Add(-2 * time.Second)
						var inflight *Window
						if !lateOpen {
							inflight = mgr.OpenWindow(ks, nil)
						}

						d1 := base
						mgr.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
						mgr.AddMock(pruneTestMockAt(d1.Add(50*time.Millisecond), "leftover-e1"))
						now = base.Add(StaleHorizon + 5*time.Second)
						mgr.SweepStaleMocks()
						if checked {
							mgr.CheckedBefore(d1.Add(time.Second))
						}
						if lateOpen {
							inflight = mgr.OpenWindow(ks, nil)
						}

						stopAt := now
						ke := stopAt.Add(time.Second)
						mgr.NoteStop(stopAt)
						if closeBeforeEnd {
							inflight.Close()
						}
						if endBy == "StartRecordSession" {
							mgr.StartRecordSession()
						} else {
							mgr.EndStoppedRecording()
						}

						// OnDrop must already have settled at recording end (even before a
						// still-open leftover window closes).
						if pr, dr := len(pc.snapshot()), len(dc.snapshot()); pr != 0 || dr != 1 {
							t.Fatalf("at recording end: pruned=%d onDrop=%d, want 0/1", pr, dr)
						}

						left := mgr.TakeLeftovers()
						_, isLeftover := left[ks.UnixNano()]
						if !isLeftover {
							t.Fatalf("setup: kept request in flight at stop is not in TakeLeftovers")
						}
						mgr.NoteLeftOut(ks, ke)
						if !closeBeforeEnd {
							inflight.Close()
						}

						pruned, dropped := pc.snapshot(), dc.snapshot()
						assertDisjointPruneDrop(t, pruned, dropped)
						if len(pruned) != 0 || len(dropped) != 1 {
							t.Fatalf("after leftover NoteLeftOut+Close: pruned=%d onDrop=%d, want 0/1", len(pruned), len(dropped))
						}
						if bd := mgr.DropBreakdown(); bd.TotalUncountedDrops() != 0 {
							t.Fatalf("TotalUncountedDrops = %d, want 0 (breakdown=%+v)", bd.TotalUncountedDrops(), bd)
						}
					})
				}
			}
		}
	}
}

// TestOnPrunePressurePreservesIntentionalPrunesInLedger verifies that memory
// pressure moves buffered non-givenUp deferred cuts into the fixed-cap
// pendingPrunes ledger (refunding hold-pool bytes) instead of losing them into
// EvictedDeferredRetired, while still firing OnDrop fail-closed on a late kept
// test overlap.
func TestOnPrunePressurePreservesIntentionalPrunesInLedger(t *testing.T) {
	t.Parallel()

	t.Run("no overlapping kept test settles all 50 cuts as pruned with zero pool charge", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 128)
		mgr := openWindowManager(out, make(chan models.TestMockMapping, 128))
		pool := newHoldPool(MaxHeldBytes)
		mgr.pool = pool

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var pc pruneCollector
		var dc dropCollector
		mgr.OnPrune(pc.callback())
		mgr.OnDrop(dc.callback())

		const total = 50
		d0 := now.Add(-StaleHorizon - 30*time.Second)
		for i := 0; i < total; i++ {
			at := d0.Add(time.Duration(i) * 100 * time.Millisecond)
			mgr.NoteDiscardedWindow(at, at.Add(50*time.Millisecond))
			mk := pruneTestMockAt(at.Add(10*time.Millisecond), fmt.Sprintf("press-prune-%d", i))
			mk.Spec.Metadata["keploy.pod"] = "orders-0"
			if got := mgr.AddMock(mk); got != MockTaken {
				t.Fatalf("AddMock(%d) = %v, want MockTaken", i, got)
			}
		}
		mgr.SweepStaleMocks()

		mgr.SetMemoryPressure(true)
		mgr.SetMemoryPressure(false)

		mgr.sharedLossMu.Lock()
		stubBytes := mgr.deferredCutBytes
		buffered := len(mgr.deferredCutMocks)
		pendingCount := mgr.pendingPrunes.totalCount()
		evicted := mgr.deferredCutEvicted
		mgr.sharedLossMu.Unlock()
		if stubBytes != 0 || buffered != 0 || pendingCount != total || evicted || pool.total.Load() != 0 {
			t.Fatalf("after pressure: stubBytes=%d buffered=%d pending=%d evicted=%v poolTotal=%d, want 0/0/%d/false/0",
				stubBytes, buffered, pendingCount, evicted, pool.total.Load(), total)
		}

		mgr.NoteStop(now)
		mgr.EndStoppedRecording()

		pruned, dropped := pc.snapshot(), dc.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		bd := mgr.DropBreakdown()
		if len(pruned) != total || len(dropped) != 0 || bd.EvictedDeferredRetired != 0 || bd.TotalUncountedDrops() != 0 {
			t.Fatalf("post-end mismatch: pruned=%d (want %d) onDrop=%d evictedRetired=%d breakdown=%+v",
				len(pruned), total, len(dropped), bd.EvictedDeferredRetired, bd)
		}
		for i, mk := range pruned {
			if mk == nil || mk.Spec.Metadata["keploy.pod"] != "orders-0" {
				t.Fatalf("pruned[%d] pod metadata lost after pressure move: %+v", i, mk)
			}
		}
	})

	t.Run("late kept test overlapping pressure-moved ledger entry fires OnDrop fail-closed", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 128)
		mgr := openWindowManager(out, make(chan models.TestMockMapping, 128))
		mgr.pool = newHoldPool(MaxHeldBytes)

		now := time.Now().Round(0)
		mgr.clock = func() time.Time { return now }

		var pc pruneCollector
		var dc dropCollector
		mgr.OnPrune(pc.callback())
		mgr.OnDrop(dc.callback())

		const total = 50
		d0 := now.Add(-StaleHorizon - 30*time.Second)
		for i := 0; i < total; i++ {
			at := d0.Add(time.Duration(i) * 100 * time.Millisecond)
			mgr.NoteDiscardedWindow(at, at.Add(50*time.Millisecond))
			mgr.AddMock(pruneTestMockAt(at.Add(10*time.Millisecond), fmt.Sprintf("press-hit-%d", i)))
		}
		mgr.SweepStaleMocks()

		mgr.SetMemoryPressure(true)
		mgr.SetMemoryPressure(false)

		// Overlap mock #10 only.
		hitAt := d0.Add(10 * 100 * time.Millisecond)
		if mgr.SendingTestCase("late-kept-over-press", hitAt, hitAt.Add(30*time.Millisecond)) {
			t.Fatal("late kept test overlapping pressure-moved ledger entry was sent")
		}

		mgr.NoteStop(now)
		mgr.EndStoppedRecording()

		pruned, dropped := pc.snapshot(), dc.snapshot()
		assertDisjointPruneDrop(t, pruned, dropped)
		bd := mgr.DropBreakdown()
		if len(dropped) != 1 || len(pruned) != total-1 || bd.EvictedDeferredRetired != 0 || bd.TotalUncountedDrops() != 0 {
			t.Fatalf("late overlap mismatch: pruned=%d onDrop=%d breakdown=%+v, want %d/1/0",
				len(pruned), len(dropped), bd, total-1)
		}
	})
}

// TestOnPruneLedgerCompactionSpreadsTies verifies that uniform-rate dedup cuts
// compacted past maxPendingPruneEntries distribute tied gap merges evenly
// across the timeline rather than coalescing one large prefix range, keeping
// conservation exact and fail-closed blast radius tightly bounded.
func TestOnPruneLedgerCompactionSpreadsTies(t *testing.T) {
	t.Parallel()
	out := make(chan *models.Mock, 64)
	mgr := openWindowManager(out, make(chan models.TestMockMapping, 64))
	mgr.pool = newHoldPool(MaxHeldBytes)

	base := time.Now().Round(0).Add(-10 * time.Minute)
	now := base
	mgr.clock = func() time.Time { return now }

	var pc pruneCollector
	var dc dropCollector
	mgr.OnPrune(pc.callback())
	mgr.OnDrop(dc.callback())

	const batches = 8
	const perBatch = 1000
	const total = batches * perBatch
	for b := 0; b < batches; b++ {
		var lastAt time.Time
		for i := 0; i < perBatch; i++ {
			idx := b*perBatch + i
			at := base.Add(time.Duration(idx) * 7 * time.Millisecond)
			lastAt = at
			mgr.NoteDiscardedWindow(at, at.Add(2*time.Millisecond))
			if got := mgr.AddMock(pruneTestMockAt(at.Add(time.Millisecond), fmt.Sprintf("u-%d", idx))); got != MockTaken {
				t.Fatalf("AddMock(%d) = %v, want MockTaken", idx, got)
			}
		}
		now = lastAt.Add(StaleHorizon + 2*time.Second)
		mgr.SweepStaleMocks()
		mgr.CheckedBefore(lastAt.Add(2 * time.Millisecond))
		_ = sentMocks(out)
	}

	// Late 30ms kept test in the prefix where left-to-right tie spending used
	// to coalesce ~2000 mocks into one range.
	ks := base.Add(500 * 7 * time.Millisecond)
	if mgr.SendingTestCase("late-uniform-kept", ks, ks.Add(30*time.Millisecond)) {
		t.Fatal("late kept test over compacted uniform cuts was sent")
	}

	mgr.NoteStop(now)
	mgr.EndStoppedRecording()

	pruned, dropped := pc.snapshot(), dc.snapshot()
	_, _, _, buf := mgr.GetDropStats()
	bd := mgr.DropBreakdown()
	if len(pruned)+len(dropped)+buf != total || bd.TotalUncountedDrops() != 0 {
		t.Fatalf("conservation mismatch: pruned=%d onDrop=%d buf=%d total=%d breakdown=%+v",
			len(pruned), len(dropped), buf, total, bd)
	}
	if len(dropped) == 0 || len(dropped) > 64 {
		t.Fatalf("fail-closed blast radius for 30ms kept test = %d, want in [1, 64]", len(dropped))
	}
}

// TestOnPruneLedgerMixedPodAttribution verifies that mixed-pod traffic
// compacted through pendingPrunes retains exact per-pod attribution on both
// OnPrune and fail-closed OnDrop callbacks with zero unattributed stubs.
func TestOnPruneLedgerMixedPodAttribution(t *testing.T) {
	t.Parallel()
	for _, kept := range []bool{false, true} {
		t.Run(fmt.Sprintf("kept=%v", kept), func(t *testing.T) {
			t.Parallel()
			out := make(chan *models.Mock, 64)
			mgr := openWindowManager(out, make(chan models.TestMockMapping, 64))
			mgr.pool = newHoldPool(MaxHeldBytes)

			base := time.Now().Round(0).Add(-10 * time.Minute)
			now := base
			mgr.clock = func() time.Time { return now }

			var pc pruneCollector
			var dc dropCollector
			mgr.OnPrune(pc.callback())
			mgr.OnDrop(dc.callback())

			wantPods := map[string]int{}
			total := 0
			for b := 0; b < 12; b++ {
				for i := 0; i < 1500; i++ {
					at := base.Add(time.Duration(b)*20*time.Second + time.Duration(i)*5*time.Millisecond)
					mgr.NoteDiscardedWindow(at, at.Add(2*time.Millisecond))
					mk := pruneTestMockAt(at.Add(time.Millisecond), fmt.Sprintf("mp-%d-%d", b, i))
					pod := fmt.Sprintf("pod-%d", (b+i)%3)
					mk.Spec.Metadata = map[string]string{"keploy.pod": pod}
					if mgr.AddMock(mk) == MockTaken {
						total++
						wantPods[pod]++
					}
				}
				now = base.Add(time.Duration(b)*20*time.Second + 18*time.Second)
				mgr.SweepStaleMocks()
				mgr.CheckedBefore(now.Add(-time.Second))
				_ = sentMocks(out)
			}

			mgr.sharedLossMu.Lock()
			entries := len(mgr.pendingPrunes.entries)
			mgr.sharedLossMu.Unlock()
			if entries == 0 || entries > maxPendingPruneEntries {
				t.Fatalf("ledger entries = %d, want in (0, %d]", entries, maxPendingPruneEntries)
			}

			if kept {
				ks := base.Add(3*20*time.Second + 100*time.Millisecond)
				if mgr.SendingTestCase("late-mixed-pod-kept", ks, ks.Add(30*time.Millisecond)) {
					t.Fatal("late kept test over compacted mixed-pod cuts was sent")
				}
			}

			mgr.NoteStop(now)
			mgr.EndStoppedRecording()

			pruned, dropped := pc.snapshot(), dc.snapshot()
			if len(pruned)+len(dropped) != total {
				t.Fatalf("conservation: pruned(%d)+dropped(%d) != %d", len(pruned), len(dropped), total)
			}
			if kept && len(dropped) == 0 {
				t.Fatal("late kept test fired no OnDrop")
			}
			if !kept && len(dropped) != 0 {
				t.Fatalf("kept=false fired %d OnDrop, want 0", len(dropped))
			}

			gotPods := map[string]int{}
			for _, mk := range pruned {
				if mk != nil {
					gotPods[mk.Spec.Metadata["keploy.pod"]]++
				}
			}
			for _, mk := range dropped {
				if mk != nil {
					gotPods[mk.Spec.Metadata["keploy.pod"]]++
				}
			}
			if gotPods[""] != 0 {
				t.Fatalf("unattributed stubs = %d, want 0 (gotPods=%v)", gotPods[""], gotPods)
			}
			for p, want := range wantPods {
				if gotPods[p] != want {
					t.Fatalf("pod %s count = %d, want %d (gotPods=%v)", p, gotPods[p], want, gotPods)
				}
			}
		})
	}
}

// TestOnPruneLeftoverTailProductionOrder covers stop-in-flight windows whose
// response closes after stopAt (before EndStoppedRecording / StartRecordSession),
// with a concurrent discarded-span mock arriving in the (stopAt, closeInstant]
// tail and swept before End. End must record [w.start, max(stopAt, closeInstant)]
// so the tail cut fires OnDrop and never OnPrune.
func TestOnPruneLeftoverTailProductionOrder(t *testing.T) {
	t.Parallel()

	t.Run("discarded request after stop", func(t *testing.T) {
		t.Parallel()
		for _, endBy := range []string{"EndStoppedRecording", "StartRecordSession"} {
			for _, checked := range []bool{false, true} {
				name := fmt.Sprintf("endBy=%s/checked=%v", endBy, checked)
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					out := make(chan *models.Mock, 64)
					mgr := openWindowManager(out, make(chan models.TestMockMapping, 64))
					base := time.Now().Round(0).Add(-2 * time.Minute)
					now := base
					mgr.clock = func() time.Time { return now }

					var pc pruneCollector
					var dc dropCollector
					mgr.OnPrune(pc.callback())
					mgr.OnDrop(dc.callback())

					ks := base
					r := mgr.OpenWindow(ks, nil)
					stopAt := base.Add(2 * time.Second)
					now = stopAt
					mgr.NoteStop(stopAt)

					d := stopAt.Add(400 * time.Millisecond)
					now = d
					mgr.NoteDiscardedWindow(d, d.Add(200*time.Millisecond))
					if res := mgr.AddMock(pruneTestMockAt(d.Add(100*time.Millisecond), "tail-d-mock")); res != MockTaken {
						t.Fatalf("AddMock = %v, want MockTaken", res)
					}

					ke := stopAt.Add(3 * time.Second)
					now = ke
					r.Close()

					now = ke.Add(StaleHorizon + time.Second)
					mgr.SweepStaleMocks()
					if checked {
						mgr.CheckedBefore(ke)
					}
					if endBy == "StartRecordSession" {
						mgr.StartRecordSession()
					} else {
						mgr.EndStoppedRecording()
					}
					left := mgr.TakeLeftovers()
					if _, ok := left[ks.UnixNano()]; !ok {
						t.Fatalf("setup: kept request R not in TakeLeftovers")
					}
					mgr.NoteLeftOut(ks, ke)

					pruned, dropped := pc.snapshot(), dc.snapshot()
					assertDisjointPruneDrop(t, pruned, dropped)
					if len(pruned) != 0 || len(dropped) != 1 {
						t.Fatalf("tail mismatch: pruned=%d onDrop=%d, want 0/1", len(pruned), len(dropped))
					}
					if bd := mgr.DropBreakdown(); bd.TotalUncountedDrops() != 0 {
						t.Fatalf("TotalUncountedDrops = %d, want 0 (breakdown=%+v)", bd.TotalUncountedDrops(), bd)
					}
				})
			}
		}
	})

	t.Run("both kept and discarded requests in flight at stop", func(t *testing.T) {
		t.Parallel()
		for _, endBy := range []string{"EndStoppedRecording", "StartRecordSession"} {
			t.Run("endBy="+endBy, func(t *testing.T) {
				t.Parallel()
				out := make(chan *models.Mock, 64)
				mgr := openWindowManager(out, make(chan models.TestMockMapping, 64))
				base := time.Now().Round(0).Add(-2 * time.Minute)
				now := base
				mgr.clock = func() time.Time { return now }

				var pc pruneCollector
				var dc dropCollector
				mgr.OnPrune(pc.callback())
				mgr.OnDrop(dc.callback())

				ks := base
				r := mgr.OpenWindow(ks, nil)
				stopAt := base.Add(2 * time.Second)
				ds := stopAt.Add(-100 * time.Millisecond)
				now = ds
				dw := mgr.OpenWindow(ds, nil)
				now = stopAt
				mgr.NoteStop(stopAt)

				dm := stopAt.Add(500 * time.Millisecond)
				now = dm
				if res := mgr.AddMock(pruneTestMockAt(dm, "tail-both-mock")); res != MockTaken {
					t.Fatalf("AddMock = %v, want MockTaken", res)
				}
				de := stopAt.Add(600 * time.Millisecond)
				now = de
				dw.Close()
				mgr.NoteDiscardedWindow(ds, de)

				ke := stopAt.Add(3 * time.Second)
				now = ke
				r.Close()

				now = ke.Add(StaleHorizon + time.Second)
				mgr.SweepStaleMocks()
				if endBy == "StartRecordSession" {
					mgr.StartRecordSession()
				} else {
					mgr.EndStoppedRecording()
				}
				left := mgr.TakeLeftovers()
				if _, ok := left[ks.UnixNano()]; !ok {
					t.Fatalf("setup: kept request R not in TakeLeftovers")
				}
				mgr.NoteLeftOut(ks, ke)

				pruned, dropped := pc.snapshot(), dc.snapshot()
				assertDisjointPruneDrop(t, pruned, dropped)
				if len(pruned) != 0 || len(dropped) != 1 {
					t.Fatalf("both-in-flight tail mismatch: pruned=%d onDrop=%d, want 0/1", len(pruned), len(dropped))
				}
				if bd := mgr.DropBreakdown(); bd.TotalUncountedDrops() != 0 {
					t.Fatalf("TotalUncountedDrops = %d, want 0 (breakdown=%+v)", bd.TotalUncountedDrops(), bd)
				}
			})
		}
	})

	t.Run("leftover still open at End with sweep before End", func(t *testing.T) {
		t.Parallel()
		for _, endBy := range []string{"EndStoppedRecording", "StartRecordSession"} {
			for _, checked := range []bool{false, true} {
				name := fmt.Sprintf("endBy=%s/checked=%v", endBy, checked)
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					out := make(chan *models.Mock, 64)
					mgr := openWindowManager(out, make(chan models.TestMockMapping, 64))
					base := time.Now().Round(0).Add(-2 * time.Minute)
					now := base
					mgr.clock = func() time.Time { return now }

					var pc pruneCollector
					var dc dropCollector
					mgr.OnPrune(pc.callback())
					mgr.OnDrop(dc.callback())

					ks := base
					r := mgr.OpenWindow(ks, nil)
					stopAt := base.Add(2 * time.Second)
					now = stopAt
					mgr.NoteStop(stopAt)

					d := stopAt.Add(400 * time.Millisecond)
					now = d
					mgr.NoteDiscardedWindow(d, d.Add(200*time.Millisecond))
					if res := mgr.AddMock(pruneTestMockAt(d.Add(100*time.Millisecond), "tail-open-at-end-mock")); res != MockTaken {
						t.Fatalf("AddMock = %v, want MockTaken", res)
					}

					// r remains open past StaleHorizon and through recording end;
					// endStopFoundLocked must extend its span to max(stopAt, m.now())
					// so the post-stop cut settles via OnDrop rather than unhooked drops.
					now = stopAt.Add(StaleHorizon + 2*time.Second)
					mgr.SweepStaleMocks()
					if checked {
						mgr.CheckedBefore(stopAt.Add(time.Second))
					}
					if endBy == "StartRecordSession" {
						mgr.StartRecordSession()
					} else {
						mgr.EndStoppedRecording()
					}
					r.Close()

					pruned, dropped := pc.snapshot(), dc.snapshot()
					assertDisjointPruneDrop(t, pruned, dropped)
					if len(pruned) != 0 || len(dropped) != 1 {
						t.Fatalf("open-at-End tail mismatch: pruned=%d onDrop=%d, want 0/1", len(pruned), len(dropped))
					}
					if bd := mgr.DropBreakdown(); bd.TotalUncountedDrops() != 0 {
						t.Fatalf("TotalUncountedDrops = %d, want 0 (breakdown=%+v)", bd.TotalUncountedDrops(), bd)
					}
				})
			}
		}
	})
}

// TestOnPruneLedgerCompactionNoChainMergeOnDenseMultiBatch verifies that
// repeated ledger compactions over multi-batch high-volume streams never
// chain-merge new singletons into giant entries, keeping every entry's count
// tightly bounded and a narrow late kept window's OnDrop blast radius small.
func TestOnPruneLedgerCompactionNoChainMergeOnDenseMultiBatch(t *testing.T) {
	t.Parallel()
	shapes := []struct {
		name         string
		batches, per int
		spacing      time.Duration
		maxEntry     uint64
		maxDrop      int
	}{
		{name: "6x2000@7ms", batches: 6, per: 2000, spacing: 7 * time.Millisecond, maxEntry: 32, maxDrop: 32},
		{name: "8x3000@3ms", batches: 8, per: 3000, spacing: 3 * time.Millisecond, maxEntry: 32, maxDrop: 48},
		{name: "8x3000@7ms", batches: 8, per: 3000, spacing: 7 * time.Millisecond, maxEntry: 32, maxDrop: 32},
	}
	for _, sh := range shapes {
		t.Run(sh.name, func(t *testing.T) {
			t.Parallel()
			out := make(chan *models.Mock, 64)
			mgr := openWindowManager(out, make(chan models.TestMockMapping, 64))
			mgr.pool = newHoldPool(MaxHeldBytes)
			base := time.Now().Round(0).Add(-30 * time.Minute)
			now := base
			mgr.clock = func() time.Time { return now }

			var pc pruneCollector
			var dc dropCollector
			mgr.OnPrune(pc.callback())
			mgr.OnDrop(dc.callback())

			total := 0
			for b := 0; b < sh.batches; b++ {
				at := base.Add(time.Duration(b) * 60 * time.Second)
				for i := 0; i < sh.per; i++ {
					at = at.Add(sh.spacing)
					mgr.NoteDiscardedWindow(at, at.Add(2*time.Millisecond))
					if mgr.AddMock(pruneTestMockAt(at.Add(time.Millisecond), fmt.Sprintf("dense-%d-%d", b, i))) == MockTaken {
						total++
					}
				}
				now = base.Add(time.Duration(b)*60*time.Second + 58*time.Second)
				mgr.SweepStaleMocks()
				mgr.CheckedBefore(now.Add(-time.Second))
				_ = sentMocks(out)
			}

			mgr.sharedLossMu.Lock()
			var maxEntry uint64
			entriesGE100 := 0
			for _, e := range mgr.pendingPrunes.entries {
				if e.count > maxEntry {
					maxEntry = e.count
				}
				if e.count >= 100 {
					entriesGE100++
				}
			}
			entryCount := len(mgr.pendingPrunes.entries)
			mgr.sharedLossMu.Unlock()

			if entryCount == 0 || entryCount > maxPendingPruneEntries {
				t.Fatalf("entryCount = %d, want in (0, %d]", entryCount, maxPendingPruneEntries)
			}
			if maxEntry > sh.maxEntry || entriesGE100 != 0 {
				t.Fatalf("chain-merge detected: maxEntry=%d (want <= %d) entries>=100=%d (want 0)",
					maxEntry, sh.maxEntry, entriesGE100)
			}

			// Probe a 30ms late kept test inside the latest compacted batch.
			ks := base.Add(time.Duration(sh.batches-1)*60*time.Second + 100*time.Millisecond)
			if mgr.SendingTestCase("dense-late-kept", ks, ks.Add(30*time.Millisecond)) {
				t.Fatal("late kept test overlapping compacted ledger was sent")
			}

			mgr.NoteStop(now)
			mgr.EndStoppedRecording()

			pruned, dropped := pc.snapshot(), dc.snapshot()
			if len(pruned)+len(dropped) != total {
				t.Fatalf("conservation: pruned(%d)+dropped(%d) != %d", len(pruned), len(dropped), total)
			}
			if len(dropped) == 0 || len(dropped) > sh.maxDrop {
				t.Fatalf("30ms kept test fired %d OnDrop, want in (0, %d] (pruned=%d)", len(dropped), sh.maxDrop, len(pruned))
			}
			if bd := mgr.DropBreakdown(); bd.TotalUncountedDrops() != 0 {
				t.Fatalf("TotalUncountedDrops = %d, want 0", bd.TotalUncountedDrops())
			}
		})
	}
}
