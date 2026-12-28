package proxy

import (
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// Per-(view, state) read caches for exactView tier reads.
//
// In lock-loop workloads with an open test (HTTP/1.1, MySQL, PostgreSQL),
// callers repeatedly invoke RangePerTestMocksInWindow, GetPerTestMocksInWindow,
// GetSessionMocks, GetUnFilteredMocks, GetStartupMocks, and their ByKind forms
// within the same test view and state. Without per-(view, state) caching, each
// call re-walks exactView.owned, re-enters TreeDb shownOf, and re-filters/sorts
// the staged tail.
//
// Every cached slice is clipped to [:len:len] so callers appending to a
// returned slice cannot mutate the shared backing array, and every cache key
// captures all atomic revision counters that can change visibility or order.

type ownedReadKey struct {
	kind        models.Kind
	sessionOnly bool
	epoch       uint64
	ownedRev    uint64
	claimsRev   uint64
	outside     *outsideState
	outsideRev  uint64
	outsideBusy bool
	series      *seriesIndex
}

func (k ownedReadKey) stable() bool {
	return !k.outsideBusy
}

type ownedReadSnap struct {
	key   ownedReadKey
	mocks []*models.Mock
}

type ownedKindSlot struct {
	kind        models.Kind
	sessionOnly bool
}

type tierCacheSlot uint8

const (
	tierSlotPerTestRest tierCacheSlot = iota + 1
	tierSlotPerTestFull
	tierSlotUnfiltered
	tierSlotStartup
)

type tierKindSlot struct {
	slot tierCacheSlot
	kind models.Kind
}

type tierReadKey struct {
	setGen       uint64
	epoch        uint64
	fired        bool
	proven       bool
	ownedRev     uint64
	claimsRev    uint64
	spentN       int64
	cursorRev    uint64
	bgRev        uint64
	outside      *outsideState
	outsideRev   uint64
	viewBusy     bool
	outsideBusy  bool
	kept         *keptLoad
	series       *seriesIndex
	trails       *map[string]string
	windows      *models.WindowSchedule
	poolNames    *map[string]struct{}
	primaryTree  *TreeDb
	primaryMod   uint64
	otherTree    *TreeDb
	otherMod     uint64
	mockRulesGen uint64
}

func (k tierReadKey) stable() bool {
	return !k.viewBusy && !k.outsideBusy
}

type tierReadSnap struct {
	key   tierReadKey
	mocks []*models.Mock
}

func clipMockSlice(s []*models.Mock) []*models.Mock {
	if len(s) == 0 {
		return nil
	}
	return s[:len(s):len(s)]
}

func cloneClippedMockSlice(s []*models.Mock) []*models.Mock {
	if len(s) == 0 {
		return nil
	}
	cp := make([]*models.Mock, len(s))
	copy(cp, s)
	return cp
}

func (v *exactView) canUseReadCache() bool {
	return v != nil && !tierReadsWalk.Load() && (v.spentMapN.Load() > 0 || !syncMapNonEmpty(&v.spent))
}

func (v *exactView) ownedReadKeyFor(kind models.Kind, sessionOnly bool) ownedReadKey {
	var epoch uint64
	if v.epoch != nil {
		epoch = v.epoch.Load()
	}
	var claimsRev uint64
	if v.claims != nil {
		claimsRev = v.claims.rev.Load()
	}
	var st *outsideState
	var outsideRev uint64
	var outsideBusy bool
	if v.outside != nil {
		if cur := v.outside.cur.Load(); cur != nil && cur.epoch == epoch {
			st = cur
			outsideRev = cur.rev.Load()
			outsideBusy = cur.mutating.Load() != 0
		}
	}
	var series *seriesIndex
	if v.series != nil {
		series = v.series.Load()
	}
	return ownedReadKey{
		kind:        kind,
		sessionOnly: sessionOnly,
		epoch:       epoch,
		ownedRev:    v.ownedRev.Load(),
		claimsRev:   claimsRev,
		outside:     st,
		outsideRev:  outsideRev,
		outsideBusy: outsideBusy,
		series:      series,
	}
}

func (v *exactView) loadOwnedCache(key ownedReadKey) (*ownedReadSnap, bool) {
	if !key.stable() {
		return nil, false
	}
	if key.kind == "" {
		var snap *ownedReadSnap
		if key.sessionOnly {
			snap = v.ownedSessionCache.Load()
		} else {
			snap = v.ownedAllCache.Load()
		}
		if snap != nil && snap.key == key {
			return snap, true
		}
		return nil, false
	}
	v.ownedCacheMu.RLock()
	snap := v.ownedByKindCache[ownedKindSlot{kind: key.kind, sessionOnly: key.sessionOnly}]
	v.ownedCacheMu.RUnlock()
	if snap != nil && snap.key == key {
		return snap, true
	}
	return nil, false
}

func (v *exactView) storeOwnedCache(key ownedReadKey, mocks []*models.Mock) {
	snap := &ownedReadSnap{key: key, mocks: clipMockSlice(mocks)}
	if key.kind == "" {
		if key.sessionOnly {
			v.ownedSessionCache.Store(snap)
		} else {
			v.ownedAllCache.Store(snap)
		}
		return
	}
	v.ownedCacheMu.Lock()
	if v.ownedByKindCache == nil {
		v.ownedByKindCache = make(map[ownedKindSlot]*ownedReadSnap, 4)
	}
	v.ownedByKindCache[ownedKindSlot{kind: key.kind, sessionOnly: key.sessionOnly}] = snap
	v.ownedCacheMu.Unlock()
}

// rangeUnansweredCached iterates the view's unanswered own mocks for (kind, only)
// using the per-(view, state) owned cache when warm. On a cold cache it streams
// lazily in chunks (preserving O(1) early-stop when fn stops early) and caches
// the full slice only when the walk reaches the end with state unchanged.
func (v *exactView) rangeUnansweredCached(kind models.Kind, only bool, fn func(*models.Mock) bool) bool {
	if len(v.owned) == 0 {
		return true
	}
	if tierReadsWalk.Load() || liveReadsWalk.Load() {
		return v.rangeLive(liveKey{kind: kind, session: only}, fn)
	}
	key := v.ownedReadKeyFor(kind, only)
	if snap, ok := v.loadOwnedCache(key); ok {
		if exactViewVerify.Load() && key.stable() {
			k := liveKey{kind: kind, session: only}
			v.mu.Lock()
			var want []*models.Mock
			same := v.ownedReadKeyFor(kind, only) == key
			if same {
				want = v.unansweredWalkLocked(k, 0, len(v.owned))
				same = v.ownedReadKeyFor(kind, only) == key
			}
			v.mu.Unlock()
			if same {
				verifyExactRead(k.what()+" cached", want, snap.mocks)
			}
		}
		var liveBuf [unansweredChunk]*models.Mock
		for idx := 0; idx < len(snap.mocks); {
			if idx > 0 && v.ownedReadKeyFor(kind, only) != key {
				// Owned/claim state moved mid-walk: filter liveness per chunk
				// (one v.mu hold per unansweredChunk mocks, matching liveChunk).
				end := min(idx+unansweredChunk, len(snap.mocks))
				for _, mk := range v.filterOwnedMocksLive(snap.mocks[idx:end], liveBuf[:0]) {
					if !fn(mk) {
						return false
					}
				}
				idx = end
				continue
			}
			if !fn(snap.mocks[idx]) {
				return false
			}
			idx++
		}
		return true
	}

	k := liveKey{kind: kind, session: only}
	var buf [unansweredChunk]*models.Mock
	collecting := key.stable() && v.ownedCollecting.CompareAndSwap(0, 1)
	if collecting {
		defer func() {
			if collecting {
				v.ownedCollecting.Store(0)
			}
		}()
	}
	var collected []*models.Mock
	j, size := 0, 1
	for {
		got, next, end := v.liveChunk(k, j, size, buf[:0])
		for _, mk := range got {
			if !fn(mk) {
				return false
			}
		}
		if collecting {
			if v.ownedReadKeyFor(kind, only) != key {
				// State moved mid-walk: stop collecting immediately to avoid
				// allocating and discarding slices under concurrent mutation.
				collected = nil
				collecting = false
				v.ownedCollecting.Store(0)
			} else if len(got) > 0 {
				collected = append(collected, got...)
			}
		}
		if end {
			if collecting && v.ownedReadKeyFor(kind, only) == key {
				v.storeOwnedCache(key, collected)
			}
			return true
		}
		j, size = next, min(2*size, len(buf))
	}
}

func (v *exactView) filterOwnedMocksLive(chunk, dst []*models.Mock) []*models.Mock {
	v.mu.Lock()
	for _, mk := range chunk {
		if mk == nil || mk.Name == "" {
			continue
		}
		if i, ok := v.index[mk.Name]; ok && !v.consumed[i] && !v.takenByOther(i) {
			dst = append(dst, mk)
		}
	}
	v.mu.Unlock()
	return dst
}

func (m *MockManager) tierReadKeyFor(v *exactView, primaryTree, otherTree *TreeDb, includeOwned, includePerTestTail bool) tierReadKey {
	var epoch uint64
	if v.epoch != nil {
		epoch = v.epoch.Load()
	}
	var claimsRev uint64
	if v.claims != nil {
		claimsRev = v.claims.rev.Load()
	}
	var st *outsideState
	var outsideRev uint64
	var outsideBusy bool
	if v.outside != nil {
		if cur := v.outside.cur.Load(); cur != nil && cur.epoch == epoch {
			st = cur
			outsideRev = cur.rev.Load()
			outsideBusy = cur.mutating.Load() != 0
		}
	}
	var kept *keptLoad
	if v.kept != nil {
		kept = v.kept.cur.Load()
	}
	var series *seriesIndex
	if v.series != nil {
		series = v.series.Load()
	}
	var trails *map[string]string
	if v.trails != nil {
		trails = v.trails.Load()
	}
	var ownedRev uint64
	if includeOwned {
		ownedRev = v.ownedRev.Load()
	}
	var fired, proven bool
	var windows *models.WindowSchedule
	var poolNames *map[string]struct{}
	if includePerTestTail {
		fired = m.exact.fired.Load()
		proven = provenswitch.ExactMatching()
		windows = m.testWindows.Load()
		poolNames = m.exact.poolNames.Load()
	}
	return tierReadKey{
		setGen:       m.setGen.Load(),
		epoch:        epoch,
		fired:        fired,
		proven:       proven,
		ownedRev:     ownedRev,
		claimsRev:    claimsRev,
		spentN:       v.spentMapN.Load(),
		cursorRev:    v.cursorRev.Load(),
		bgRev:        v.bg.revLoad(),
		outside:      st,
		outsideRev:   outsideRev,
		viewBusy:     v.mutating.Load() != 0,
		outsideBusy:  outsideBusy,
		kept:         kept,
		series:       series,
		trails:       trails,
		windows:      windows,
		poolNames:    poolNames,
		primaryTree:  primaryTree,
		primaryMod:   primaryTree.modGenLoad(),
		otherTree:    otherTree,
		otherMod:     otherTree.modGenLoad(),
		mockRulesGen: models.MockRulesGeneration(),
	}
}

func (v *exactView) loadTierCache(slot tierCacheSlot, kind models.Kind, key tierReadKey) (*tierReadSnap, bool) {
	if !key.stable() {
		return nil, false
	}
	if kind == "" {
		var snap *tierReadSnap
		switch slot {
		case tierSlotPerTestRest:
			snap = v.perTestRestAllCache.Load()
		case tierSlotPerTestFull:
			snap = v.perTestAllCache.Load()
		case tierSlotUnfiltered:
			snap = v.unfilteredAllCache.Load()
		case tierSlotStartup:
			snap = v.startupAllCache.Load()
		}
		if snap != nil && snap.key == key {
			return snap, true
		}
		return nil, false
	}
	v.tierCacheMu.RLock()
	snap := v.tierByKindCache[tierKindSlot{slot: slot, kind: kind}]
	v.tierCacheMu.RUnlock()
	if snap != nil && snap.key == key {
		return snap, true
	}
	return nil, false
}

func (v *exactView) storeTierCache(slot tierCacheSlot, kind models.Kind, key tierReadKey, mocks []*models.Mock) {
	snap := &tierReadSnap{key: key, mocks: clipMockSlice(mocks)}
	if kind == "" {
		switch slot {
		case tierSlotPerTestRest:
			v.perTestRestAllCache.Store(snap)
		case tierSlotPerTestFull:
			v.perTestAllCache.Store(snap)
		case tierSlotUnfiltered:
			v.unfilteredAllCache.Store(snap)
		case tierSlotStartup:
			v.startupAllCache.Store(snap)
		}
		return
	}
	v.tierCacheMu.Lock()
	if v.tierByKindCache == nil {
		v.tierByKindCache = make(map[tierKindSlot]*tierReadSnap, 8)
	}
	v.tierByKindCache[tierKindSlot{slot: slot, kind: kind}] = snap
	v.tierCacheMu.Unlock()
}

// exactPerTestRestIn returns the staged + startup-worker/teardown tail of
// exactPerTest / rangeExactPerTest, built once per (view, state) and shared
// read-only (clipped [:len:len]) across calls.
func (m *MockManager) exactPerTestRestIn(v *exactView, kind models.Kind, tree *TreeDb, treeKind models.Kind) []*models.Mock {
	build := func() []*models.Mock {
		teardown, tdCursor, tdBG := m.exactFromStartupForPerTest(v, kind)
		return clipMockSlice(v.keepPerTestFromShown(v.shownOf(tree, treeKind), teardown, tdCursor, tdBG, false))
	}
	if !v.canUseReadCache() {
		return build()
	}
	startupTree := m.startupTree()
	key := m.tierReadKeyFor(v, tree, startupTree, false, true)
	if snap, ok := v.loadTierCache(tierSlotPerTestRest, kind, key); ok {
		if exactViewVerify.Load() {
			want := build()
			if m.tierReadKeyFor(v, tree, m.startupTree(), false, true) == key {
				verifyExactRead("perTestRest", want, snap.mocks)
			}
		}
		return snap.mocks
	}
	locked := v.tierBuildMu.TryLock()
	if !locked && m.tierReadKeyFor(v, tree, m.startupTree(), false, true) == key {
		v.tierBuildMu.Lock()
		locked = true
	}
	if locked {
		startupTree = m.startupTree()
		key2 := m.tierReadKeyFor(v, tree, startupTree, false, true)
		if snap, ok := v.loadTierCache(tierSlotPerTestRest, kind, key2); ok {
			v.tierBuildMu.Unlock()
			if exactViewVerify.Load() {
				want := build()
				if m.tierReadKeyFor(v, tree, m.startupTree(), false, true) == key2 {
					verifyExactRead("perTestRest", want, snap.mocks)
				}
			}
			return snap.mocks
		}
		if key2 != key {
			// State moved while waiting; build in parallel outside tierBuildMu.
			v.tierBuildMu.Unlock()
			locked = false
			key = key2
		}
	} else {
		key = m.tierReadKeyFor(v, tree, m.startupTree(), false, true)
	}
	out := build()
	if key.stable() && m.tierReadKeyFor(v, tree, m.startupTree(), false, true) == key {
		v.storeTierCache(tierSlotPerTestRest, kind, key, out)
	}
	if locked {
		v.tierBuildMu.Unlock()
	}
	return out
}

// testHookAfterPerTestRestBuild is an optional test-only hook invoked in
// exactPerTestTreeIn between building rest from keepPerTestFromShown and
// checking whether restKey moved before caching. Nil in production.
var testHookAfterPerTestRestBuild atomic.Pointer[func()]

// exactPerTestTreeIn returns the full per-test view slice (own unanswered +
// staged/teardown tail) for (v, kind, tree), built once per (view, state) and
// cloned for caller mutation isolation.
func (m *MockManager) exactPerTestTreeIn(v *exactView, kind models.Kind, tree *TreeDb, treeKind models.Kind) []*models.Mock {
	if tierReadsWalk.Load() {
		return v.perTest(kind, v.shownOf(tree, treeKind), m.exactFromStartup(v, kind))
	}
	if !v.canUseReadCache() {
		return m.exactPerTest(v, kind, v.shownOf(tree, treeKind))
	}
	startupTree := m.startupTree()
	key := m.tierReadKeyFor(v, tree, startupTree, true, true)
	if snap, ok := v.loadTierCache(tierSlotPerTestFull, kind, key); ok {
		if exactViewVerify.Load() {
			want := m.exactPerTest(v, kind, v.shownOf(tree, treeKind))
			if m.tierReadKeyFor(v, tree, m.startupTree(), true, true) == key {
				verifyExactRead("perTest", want, snap.mocks)
			}
		}
		return cloneClippedMockSlice(snap.mocks)
	}
	locked := v.tierBuildMu.TryLock()
	if !locked && m.tierReadKeyFor(v, tree, m.startupTree(), true, true) == key {
		v.tierBuildMu.Lock()
		locked = true
	}
	if locked {
		startupTree = m.startupTree()
		key2 := m.tierReadKeyFor(v, tree, startupTree, true, true)
		if snap, ok := v.loadTierCache(tierSlotPerTestFull, kind, key2); ok {
			v.tierBuildMu.Unlock()
			if exactViewVerify.Load() {
				want := m.exactPerTest(v, kind, v.shownOf(tree, treeKind))
				if m.tierReadKeyFor(v, tree, m.startupTree(), true, true) == key2 {
					verifyExactRead("perTest", want, snap.mocks)
				}
			}
			return cloneClippedMockSlice(snap.mocks)
		}
		if key2 != key {
			// State moved while waiting; build in parallel outside tierBuildMu.
			v.tierBuildMu.Unlock()
			locked = false
			key = key2
		}
	} else {
		key = m.tierReadKeyFor(v, tree, m.startupTree(), true, true)
	}
	own, ownShared := v.unansweredOwned(kind, false, locked)
	restKey := key
	restKey.ownedRev = 0
	var rest []*models.Mock
	// keepPerTestFromShown(..., false) may return the shared TreeDb shown
	// slice uncopied when nothing is spent, so rest is always treated as shared.
	const restShared = true
	if snap, ok := v.loadTierCache(tierSlotPerTestRest, kind, restKey); ok {
		rest = snap.mocks
	} else {
		teardown, tdCursor, tdBG := m.exactFromStartupForPerTest(v, kind)
		rest = clipMockSlice(v.keepPerTestFromShown(v.shownOf(tree, treeKind), teardown, tdCursor, tdBG, false))
		if hp := testHookAfterPerTestRestBuild.Load(); hp != nil {
			(*hp)()
		}
		if restKey.stable() && m.tierReadKeyFor(v, tree, m.startupTree(), false, true) == restKey {
			v.storeTierCache(tierSlotPerTestRest, kind, restKey, rest)
		}
	}
	var out []*models.Mock
	var outShared bool
	switch {
	case len(rest) == 0:
		out = clipMockSlice(own)
		outShared = ownShared
	case len(own) == 0:
		out = rest
		outShared = restShared
	default:
		joined := make([]*models.Mock, len(own)+len(rest))
		copy(joined, own)
		copy(joined[len(own):], rest)
		out = clipMockSlice(joined)
		outShared = false
	}
	if locked && key.stable() && m.tierReadKeyFor(v, tree, m.startupTree(), true, true) == key {
		v.storeTierCache(tierSlotPerTestFull, kind, key, out)
		outShared = true
	}
	if locked {
		v.tierBuildMu.Unlock()
	}
	if outShared {
		return cloneClippedMockSlice(out)
	}
	return out
}

// exactReusableTreeIn returns a reusable tier read (GetUnFilteredMocks,
// GetStartupMocks, GetStartupMocksByKind, GetUnFilteredMocksByKind), built
// once per (view, state). When cloneForCaller is true, the returned slice is a
// fresh copy so in-place element writes by callers cannot corrupt the cache.
func (m *MockManager) exactReusableTreeIn(v *exactView, slot tierCacheSlot, kind models.Kind, primaryTree *TreeDb, primaryKind models.Kind, otherTree *TreeDb, otherKind models.Kind, cloneForCaller bool) []*models.Mock {
	build := func() []*models.Mock {
		return clipMockSlice(v.reusable(kind, v.shownOf(primaryTree, primaryKind), v.shownOf(otherTree, otherKind)))
	}
	ret := func(s []*models.Mock) []*models.Mock {
		if cloneForCaller {
			return cloneClippedMockSlice(s)
		}
		return s
	}
	if !v.canUseReadCache() {
		return ret(build())
	}
	key := m.tierReadKeyFor(v, primaryTree, otherTree, true, false)
	if snap, ok := v.loadTierCache(slot, kind, key); ok {
		if exactViewVerify.Load() {
			want := build()
			if m.tierReadKeyFor(v, primaryTree, otherTree, true, false) == key {
				verifyExactRead("reusable", want, snap.mocks)
			}
		}
		return ret(snap.mocks)
	}
	locked := v.tierBuildMu.TryLock()
	if !locked && m.tierReadKeyFor(v, primaryTree, otherTree, true, false) == key {
		v.tierBuildMu.Lock()
		locked = true
	}
	if locked {
		key2 := m.tierReadKeyFor(v, primaryTree, otherTree, true, false)
		if snap, ok := v.loadTierCache(slot, kind, key2); ok {
			v.tierBuildMu.Unlock()
			if exactViewVerify.Load() {
				want := build()
				if m.tierReadKeyFor(v, primaryTree, otherTree, true, false) == key2 {
					verifyExactRead("reusable", want, snap.mocks)
				}
			}
			return ret(snap.mocks)
		}
		if key2 != key {
			// State moved while waiting; build in parallel outside tierBuildMu.
			v.tierBuildMu.Unlock()
			locked = false
			key = key2
		}
	} else {
		key = m.tierReadKeyFor(v, primaryTree, otherTree, true, false)
	}
	out := build()
	if key.stable() && m.tierReadKeyFor(v, primaryTree, otherTree, true, false) == key {
		v.storeTierCache(slot, kind, key, out)
	}
	if locked {
		v.tierBuildMu.Unlock()
	}
	return ret(out)
}
