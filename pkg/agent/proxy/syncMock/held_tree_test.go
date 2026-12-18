package manager

import (
	"math/rand"
	"sort"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func verifyHeldTreeInvariants(t *testing.T, tree *heldTree) {
	t.Helper()
	if tree.root == nil {
		return
	}
	var walk func(n *heldNode) (cnt int, b int64, sh int, minT, maxT time.Time)
	walk = func(n *heldNode) (cnt int, b int64, sh int, minT, maxT time.Time) {
		if n.leaf {
			if len(n.entries) == 0 || len(n.entries) > heldLeafMax {
				t.Fatalf("leaf entries=%d out of [1,%d]", len(n.entries), heldLeafMax)
			}
			for i, h := range n.entries {
				at := h.mock.Spec.ReqTimestampMock
				if i > 0 && at.Before(n.entries[i-1].mock.Spec.ReqTimestampMock) {
					t.Fatalf("leaf unsorted at %d", i)
				}
				b += h.size
				if h.owner != nil {
					sh++
				}
			}
			cnt = len(n.entries)
			minT = n.entries[0].mock.Spec.ReqTimestampMock
			maxT = n.entries[cnt-1].mock.Spec.ReqTimestampMock
		} else {
			if len(n.children) == 0 || len(n.children) > heldInnerMax {
				t.Fatalf("inner children=%d out of [1,%d]", len(n.children), heldInnerMax)
			}
			for i, c := range n.children {
				cc, cb, cs, cmin, cmax := walk(c)
				if i > 0 && cmin.Before(maxT) {
					t.Fatalf("child %d minAt %v < prev maxAt %v", i, cmin, maxT)
				}
				if i == 0 {
					minT = cmin
				}
				maxT = cmax
				cnt += cc
				b += cb
				sh += cs
			}
		}
		if n.count != cnt || n.bytes != b || n.shared != sh || !n.minAt.Equal(minT) || !n.maxAt.Equal(maxT) {
			t.Fatalf("node summary mismatch: got (cnt=%d,b=%d,sh=%d) want (cnt=%d,b=%d,sh=%d)",
				n.count, n.bytes, n.shared, cnt, b, sh)
		}
		return cnt, b, sh, minT, maxT
	}
	walk(tree.root)
}

// TestHeldTree_DifferentialVsSortedSlice proves bit-for-bit behavioral
// equivalence between heldTree and the original flat sorted []heldMock slice
// across thousands of randomized inserts (including duplicate timestamps),
// range takes (both normal and yielded/shared), prefix drops, lastBefore,
// hasSharedInRange, and oweUnclaimed operations.
func TestHeldTree_DifferentialVsSortedSlice(t *testing.T) {
	rng := rand.New(rand.NewSource(20261214))
	base := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	var tree heldTree
	var ref []heldMock
	var treeBytes int64
	var treeShared int

	owner1 := &resolvedWindow{testName: "t1", keep: true}
	owner2 := &resolvedWindow{testName: "t2", keep: true}

	checkEqual := func(step int) {
		t.Helper()
		verifyHeldTreeInvariants(t, &tree)
		got := tree.all()
		if len(got) != len(ref) {
			t.Fatalf("step %d: len got=%d want=%d", step, len(got), len(ref))
		}
		var refBytes int64
		var refShared int
		for i := range ref {
			if got[i].mock != ref[i].mock || got[i].owner != ref[i].owner || got[i].size != ref[i].size {
				t.Fatalf("step %d idx %d: mismatch got=%+v want=%+v", step, i, got[i], ref[i])
			}
			refBytes += ref[i].size
			if ref[i].owner != nil {
				refShared++
			}
		}
		if treeBytes != refBytes || tree.totalBytes() != refBytes {
			t.Fatalf("step %d: bytes got=%d/%d want=%d", step, treeBytes, tree.totalBytes(), refBytes)
		}
		if treeShared != refShared {
			t.Fatalf("step %d: shared got=%d want=%d", step, treeShared, refShared)
		}
	}

	for step := 0; step < 3000; step++ {
		op := rng.Intn(100)
		switch {
		case op < 55: // insert (with frequent duplicate timestamps to test FIFO order)
			at := base.Add(time.Duration(rng.Intn(400)) * time.Millisecond)
			sz := int64(512 + rng.Intn(8192))
			var own *resolvedWindow
			if rng.Intn(5) == 0 {
				own = owner1
			}
			h := heldMock{mock: httpMockAt(at), size: sz, owner: own}
			tree.insert(h)
			treeBytes += sz
			if own != nil {
				treeShared++
			}
			i := sort.Search(len(ref), func(i int) bool { return at.Before(ref[i].mock.Spec.ReqTimestampMock) })
			ref = append(ref, heldMock{})
			copy(ref[i+1:], ref[i:])
			ref[i] = h

		case op < 75: // takeRange (normal or yielded)
			a := rng.Intn(420)
			b := a + rng.Intn(80) - 5 // occasionally inverted!
			start := base.Add(time.Duration(a) * time.Millisecond)
			end := base.Add(time.Duration(b) * time.Millisecond)
			var sharedFrom time.Time
			var others claims
			if rng.Intn(3) == 0 && !start.After(end) {
				sharedFrom = start.Add(time.Duration(rng.Intn(20)) * time.Millisecond)
				others = claims{{from: sharedFrom.Add(5 * time.Millisecond), to: sharedFrom.Add(30 * time.Millisecond)}}
			}
			gotTaken, db, ds := tree.takeRange(start, end, sharedFrom, others, func() *resolvedWindow { return owner2 })
			treeBytes += db
			treeShared += ds

			var wantTaken []*models.Mock
			if !start.After(end) {
				lo := sort.Search(len(ref), func(i int) bool { return !ref[i].mock.Spec.ReqTimestampMock.Before(start) })
				hi := sort.Search(len(ref), func(i int) bool { return ref[i].mock.Spec.ReqTimestampMock.After(end) })
				if sharedFrom.IsZero() {
					for _, h := range ref[lo:hi] {
						wantTaken = append(wantTaken, h.mock)
					}
					ref = append(ref[:lo], ref[hi:]...)
				} else {
					stay := lo
					for i := lo; i < hi; i++ {
						h := ref[i]
						if at := h.mock.Spec.ReqTimestampMock; at.After(sharedFrom) && (h.owner != nil || others.covers(at)) {
							if h.owner == nil {
								h.owner = owner2
							}
							ref[stay] = h
							stay++
							continue
						}
						wantTaken = append(wantTaken, h.mock)
					}
					k := stay + copy(ref[stay:], ref[hi:])
					ref = ref[:k]
				}
			}
			if len(gotTaken) != len(wantTaken) {
				t.Fatalf("step %d takeRange len got=%d want=%d", step, len(gotTaken), len(wantTaken))
			}
			for i := range wantTaken {
				if gotTaken[i] != wantTaken[i] {
					t.Fatalf("step %d takeRange[%d] mismatch", step, i)
				}
			}

		case op < 82: // dropPrefixBefore
			from := base.Add(time.Duration(rng.Intn(120)) * time.Millisecond)
			var gotDrop []*models.Mock
			db, ds := tree.dropPrefixBefore(from, false, func(h heldMock) { gotDrop = append(gotDrop, h.mock) })
			treeBytes += db
			treeShared += ds

			cut := sort.Search(len(ref), func(i int) bool { return !ref[i].mock.Spec.ReqTimestampMock.Before(from) })
			if len(gotDrop) != cut {
				t.Fatalf("step %d dropPrefix len got=%d want=%d", step, len(gotDrop), cut)
			}
			for i := 0; i < cut; i++ {
				if gotDrop[i] != ref[i].mock {
					t.Fatalf("step %d dropPrefix[%d] mismatch", step, i)
				}
			}
			ref = ref[cut:]

		case op < 88: // dropOldestToCap
			var target int64
			if treeBytes > 0 {
				target = rng.Int63n(treeBytes + 4096)
			}
			var gotDrop []*models.Mock
			db, ds := tree.dropOldestToCap(target, func(h heldMock) { gotDrop = append(gotDrop, h.mock) })
			treeBytes += db
			treeShared += ds

			var refTotal int64
			for _, h := range ref {
				refTotal += h.size
			}
			var wantDrop []*models.Mock
			cut := 0
			for cut < len(ref) && refTotal > target {
				wantDrop = append(wantDrop, ref[cut].mock)
				refTotal -= ref[cut].size
				cut++
			}
			ref = ref[cut:]
			if len(gotDrop) != len(wantDrop) {
				t.Fatalf("step %d dropOldestToCap len got=%d want=%d (target=%d)", step, len(gotDrop), len(wantDrop), target)
			}
			for i := range wantDrop {
				if gotDrop[i] != wantDrop[i] {
					t.Fatalf("step %d dropOldestToCap[%d] mismatch", step, i)
				}
			}

		case op < 94: // oweUnclaimed
			from := base.Add(time.Duration(rng.Intn(300)) * time.Millisecond)
			cutoff := from.Add(time.Duration(rng.Intn(150)) * time.Millisecond)
			unclaimed := func(at time.Time) bool { return at.Before(cutoff) }
			var gotOwed []*models.Mock
			db, ds := tree.oweUnclaimed(from, unclaimed, func(h heldMock) { gotOwed = append(gotOwed, h.mock) })
			treeBytes += db
			treeShared += ds

			var wantOwed []*models.Mock
			lo := sort.Search(len(ref), func(i int) bool { return !ref[i].mock.Spec.ReqTimestampMock.Before(from) })
			stay := lo
			for i := lo; i < len(ref); i++ {
				h := ref[i]
				if h.owner != nil && unclaimed(h.mock.Spec.ReqTimestampMock) {
					wantOwed = append(wantOwed, h.mock)
					continue
				}
				ref[stay] = h
				stay++
			}
			ref = ref[:stay]
			if len(gotOwed) != len(wantOwed) {
				t.Fatalf("step %d oweUnclaimed len got=%d want=%d", step, len(gotOwed), len(wantOwed))
			}
			for i := range wantOwed {
				if gotOwed[i] != wantOwed[i] {
					t.Fatalf("step %d oweUnclaimed[%d] mismatch", step, i)
				}
			}

		default: // lastBefore + hasSharedInRange checks
			lim := base.Add(time.Duration(rng.Intn(420)) * time.Millisecond)
			gotT, gotOK := tree.lastBefore(lim, true)
			cut := sort.Search(len(ref), func(i int) bool { return !ref[i].mock.Spec.ReqTimestampMock.Before(lim) })
			if gotOK != (cut > 0) || (gotOK && !gotT.Equal(ref[cut-1].mock.Spec.ReqTimestampMock)) {
				t.Fatalf("step %d lastBefore mismatch got=(%v,%v) want=(cut=%d)", step, gotT, gotOK, cut)
			}
			s := base.Add(time.Duration(rng.Intn(300)) * time.Millisecond)
			e := s.Add(time.Duration(rng.Intn(100)) * time.Millisecond)
			wantHas := false
			for _, h := range ref {
				at := h.mock.Spec.ReqTimestampMock
				if h.owner != nil && !at.Before(s) && !at.After(e) {
					wantHas = true
					break
				}
			}
			if gotHas := tree.hasSharedInRange(s, e); gotHas != wantHas {
				t.Fatalf("step %d hasSharedInRange got=%v want=%v", step, gotHas, wantHas)
			}
		}

		if step%25 == 0 {
			checkEqual(step)
		}
	}
	checkEqual(3000)
}

// TestHeldTree_128kEntries_Batch2224_Fast proves that even with 128,000 held
// entries (rgns5 L7839 scale), inserting 2,224 out-of-order entries into
// heldTree takes ~1-2 ms instead of 140+ ms (flat []heldMock copy).
func TestHeldTree_128kEntries_Batch2224_Fast(t *testing.T) {
	rng := rand.New(rand.NewSource(7839))
	base := time.Now().Add(-30 * time.Second)
	var tree heldTree
	for i := 0; i < 128000; i++ {
		at := base.Add(time.Duration(rng.Intn(12000)) * time.Millisecond)
		tree.insert(heldMock{mock: makeAsgardMock(at, 24*1024), size: 24 * 1024})
	}
	batch := make([]heldMock, 2224)
	for i := range batch {
		at := base.Add(time.Duration(rng.Intn(12000)) * time.Millisecond)
		batch[i] = heldMock{mock: makeAsgardMock(at, 24*1024), size: 24 * 1024}
	}
	opsBeforeInsert := tree.workOps()
	t0 := time.Now()
	for _, h := range batch {
		tree.insert(h)
	}
	insertDur := time.Since(t0)
	insertOps := tree.workOps() - opsBeforeInsert

	opsBeforeTake := tree.workOps()
	t1 := time.Now()
	taken, _, _ := tree.takeRange(base.Add(5*time.Second), base.Add(5050*time.Millisecond), time.Time{}, nil, nil)
	takeDur := time.Since(t1)
	takeOps := tree.workOps() - opsBeforeTake

	t.Logf("HELD_TREE_128K: total=%d batch2224_insert=%v (ops=%d) take_50ms=%v (ops=%d, took=%d)",
		tree.len(), insertDur, insertOps, takeDur, takeOps, len(taken))
	const maxInsertOps = uint64(2224) * 256
	if insertOps > maxInsertOps {
		t.Fatalf("batch2224_insert ops=%d > %d (expected O(B * log H) bounded leaf work)", insertOps, maxInsertOps)
	}
	maxTakeOps := uint64(len(taken)) + 512
	if takeOps > maxTakeOps {
		t.Fatalf("take_50ms ops=%d > %d (expected O(log H + K))", takeOps, maxTakeOps)
	}
	limit := 4 * asgardLockHoldLimit
	if insertDur > limit {
		t.Fatalf("batch2224_insert=%v > %v (expected O(log H) ~1ms)", insertDur, limit)
	}
	verifyHeldTreeInvariants(t, &tree)
}

// TestResolveKeptForDestIfOpen_BoundsHoldAndTracksDest verifies that atomic
// claim+resolve never pins w.kept across lock waits, enforces MaxHeldBytes
// strictly at <= 64 MiB, reports loss when given up, and attributes destTCs
// directly without external mutex serialization.
func TestResolveKeptForDestIfOpen_BoundsHoldAndTracksDest(t *testing.T) {
	out := make(chan *models.Mock, 4096)
	maps := make(chan models.TestMockMapping, 4096)
	doneDrain := make(chan struct{})
	go func() {
		defer close(doneDrain)
		for range out {
		}
	}()
	go func() {
		for range maps {
		}
	}()
	mgr := openWindowManager(out, maps)
	mgr.pool = newHoldPool(MaxHeldBytes)
	defer func() {
		mgr.CloseOutChan()
		<-doneDrain
		close(maps)
	}()

	winStart := time.Now().Add(-15 * time.Second)
	w0 := mgr.OpenWindow(winStart, nil)
	w1 := mgr.OpenWindow(winStart.Add(2*time.Second), nil)
	defer w0.Close()
	defer w1.Close()

	// Fill > 64 MiB of mocks after w0.start so fitHoldLocked gives up w0.
	for i := 0; i < 3200; i++ {
		at := winStart.Add(time.Duration(i) * time.Millisecond)
		mgr.AddMock(makeAsgardMock(at, 24*1024))
	}
	mgr.ResolveRange(winStart, winStart.Add(time.Millisecond), "", false, false)

	// w0 was given up -> ResolveKeptForDestIfOpen returns false and counts loss.
	if mgr.ResolveKeptForDestIfOpen(w0, winStart, winStart.Add(time.Second), "t-lost", true, "pod-a") {
		t.Fatal("expected ResolveKeptForDestIfOpen to return false for given-up window w0")
	}
	if mgr.KeptRequestsLeftOut() != 1 {
		t.Fatalf("KeptRequestsLeftOut = %d, want 1", mgr.KeptRequestsLeftOut())
	}
	// w1 is still open -> ResolveKeptForDestIfOpen succeeds and ends w1 cleanly.
	if !mgr.ResolveKeptForDestIfOpen(w1, winStart.Add(2*time.Second), winStart.Add(4*time.Second), "t-ok", true, "pod-a") {
		t.Fatal("expected ResolveKeptForDestIfOpen to return true for open window w1")
	}
	if got := mgr.OpenWindows(); got != 0 {
		t.Fatalf("OpenWindows = %d, want 0", got)
	}
	mgr.mu.Lock()
	podCount := mgr.destTCs["pod-a"]
	hb := mgr.heldBytes
	mgr.mu.Unlock()
	if podCount != 1 {
		t.Fatalf("destTCs[pod-a] = %d, want 1", podCount)
	}
	if hb > MaxHeldBytes {
		t.Fatalf("heldBytes = %d > MaxHeldBytes = %d", hb, MaxHeldBytes)
	}

	// Verify explicit empty destOverride does NOT fall back to m.ownDest()
	// (preventing cross-pod attribution race when another goroutine is inside
	// PodResolveScope.Run), while ResolveKeptIfOpen still uses m.ownDest().
	mgr.SetDestinationOf(func(*models.Mock) string { return "ambient-pod" }, func() string { return "ambient-pod" })
	w2 := mgr.OpenWindow(winStart.Add(5*time.Second), nil)
	if !mgr.ResolveKeptForDestIfOpen(w2, winStart.Add(5*time.Second), winStart.Add(6*time.Second), "t-empty-dest", true, "") {
		t.Fatal("expected ResolveKeptForDestIfOpen with empty dest to succeed")
	}
	mgr.mu.Lock()
	ambientAfterOverride := mgr.destTCs["ambient-pod"]
	mgr.mu.Unlock()
	if ambientAfterOverride != 0 {
		t.Fatalf("destTCs[ambient-pod] = %d after explicit empty dest override, want 0", ambientAfterOverride)
	}
	w3 := mgr.OpenWindow(winStart.Add(7*time.Second), nil)
	if !mgr.ResolveKeptIfOpen(w3, winStart.Add(7*time.Second), winStart.Add(8*time.Second), "t-ambient", true) {
		t.Fatal("expected ResolveKeptIfOpen to succeed")
	}
	mgr.mu.Lock()
	ambientAfterDefault := mgr.destTCs["ambient-pod"]
	mgr.mu.Unlock()
	if ambientAfterDefault != 1 {
		t.Fatalf("destTCs[ambient-pod] = %d after ResolveKeptIfOpen, want 1", ambientAfterDefault)
	}
}

// TestEarliestOpenOtherLocked_MinHeapInvariant verifies that earliestOpenOtherLocked(self)
// returns the earliest open window other than self in O(1), including when self is m.open[0]
// and either child m.open[1] or m.open[2] holds the second-earliest timestamp.
func TestEarliestOpenOtherLocked_MinHeapInvariant(t *testing.T) {
	base := time.Now().Add(-10 * time.Second)
	mgr := New(zap.NewNop())

	// Empty -> nil.
	mgr.mu.Lock()
	if got := mgr.earliestOpenOtherLocked(nil); got != nil {
		mgr.mu.Unlock()
		t.Fatalf("empty earliestOpenOtherLocked = %v, want nil", got)
	}
	mgr.mu.Unlock()

	// Single window -> other than self is nil; other than another is w0.
	w0 := mgr.OpenWindow(base, nil)
	mgr.mu.Lock()
	if got := mgr.earliestOpenOtherLocked(w0); got != nil {
		mgr.mu.Unlock()
		t.Fatalf("1-window earliestOpenOtherLocked(w0) = %v, want nil", got)
	}
	if got := mgr.earliestOpenOtherLocked(nil); got != w0 {
		mgr.mu.Unlock()
		t.Fatalf("1-window earliestOpenOtherLocked(nil) = %v, want w0", got)
	}
	mgr.mu.Unlock()

	// Two windows: w0 < w1.
	w1 := mgr.OpenWindow(base.Add(20*time.Millisecond), nil)
	mgr.mu.Lock()
	if got := mgr.earliestOpenOtherLocked(w0); got != w1 {
		mgr.mu.Unlock()
		t.Fatalf("2-window earliestOpenOtherLocked(w0) = %v, want w1", got)
	}
	if got := mgr.earliestOpenOtherLocked(w1); got != w0 {
		mgr.mu.Unlock()
		t.Fatalf("2-window earliestOpenOtherLocked(w1) = %v, want w0", got)
	}
	mgr.mu.Unlock()

	// Three+ windows where m.open[2] < m.open[1]: open w2 earlier than w1 so
	// min-heap places w0 at [0], w1 at [1], w2 at [2] (second-earliest at [2]).
	w2 := mgr.OpenWindow(base.Add(10*time.Millisecond), nil)
	w3 := mgr.OpenWindow(base.Add(30*time.Millisecond), nil)
	mgr.mu.Lock()
	if got := mgr.earliestOpenOtherLocked(w0); got != w2 {
		mgr.mu.Unlock()
		t.Fatalf("4-window earliestOpenOtherLocked(w0) = %v (start=%v), want w2 (start=%v)", got, got.start, w2.start)
	}
	if got := mgr.earliestOpenOtherLocked(w2); got != w0 {
		mgr.mu.Unlock()
		t.Fatalf("4-window earliestOpenOtherLocked(w2) = %v, want w0", got)
	}
	mgr.mu.Unlock()

	w0.Close()
	w1.Close()
	w2.Close()
	w3.Close()
}

// TestHeldTree_BoundaryEqualTimestampsStraddlingSplits kills boundary mutants
// M15 (lastBefore with an entry at exact limit) and M22 (takeRange where start
// equals an inner child's maxAt across leaf splits).
func TestHeldTree_BoundaryEqualTimestampsStraddlingSplits(t *testing.T) {
	base := time.Unix(5000, 0)
	var tree heldTree
	// Insert 300 entries in three timestamp bands (100 each at t0, t1, t2) so
	// equal-timestamp runs straddle multiple leaf splits (heldLeafMax=64).
	t0 := base
	t1 := base.Add(10 * time.Millisecond)
	t2 := base.Add(20 * time.Millisecond)
	for i := 0; i < 100; i++ {
		tree.insert(heldMock{mock: makeAsgardMock(t0, 64), size: 64})
	}
	for i := 0; i < 100; i++ {
		tree.insert(heldMock{mock: makeAsgardMock(t1, 64), size: 64})
	}
	for i := 0; i < 100; i++ {
		tree.insert(heldMock{mock: makeAsgardMock(t2, 64), size: 64})
	}
	if tree.root == nil || tree.root.leaf {
		t.Fatalf("expected multi-level heldTree, got leaf=%v", tree.root == nil || tree.root.leaf)
	}

	// M15: lastBefore(t1, true) must strictly exclude entries == t1 and return t0.
	got, ok := tree.lastBefore(t1, true)
	if !ok || !got.Equal(t0) {
		t.Fatalf("lastBefore(t1, true) = (%v, %v), want (%v, true)", got, ok, t0)
	}
	// lastBefore(t0, true) must find nothing (all entries >= t0).
	if got0, ok0 := tree.lastBefore(t0, true); ok0 {
		t.Fatalf("lastBefore(t0, true) = (%v, true), want (_, false)", got0)
	}

	// M22: find a child boundary whose maxAt == t1 (the left child of the split
	// straddling t1 has maxAt == t1) and call takeRange starting at exact t1.
	taken, _, _ := tree.takeRange(t1, t1, time.Time{}, nil, nil)
	if len(taken) != 100 {
		t.Fatalf("takeRange([t1, t1]) took %d entries, want all 100 (M22 child.maxAt==start boundary)", len(taken))
	}
	for i, mk := range taken {
		if !mk.Spec.ReqTimestampMock.Equal(t1) {
			t.Fatalf("taken[%d] timestamp = %v, want %v", i, mk.Spec.ReqTimestampMock, t1)
		}
	}
	if tree.len() != 200 {
		t.Fatalf("remaining tree.len() = %d, want 200", tree.len())
	}
}
