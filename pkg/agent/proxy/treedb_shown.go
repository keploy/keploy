package proxy

import (
	"slices"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// keyedExamined counts the tree entries keyed walks examined (rangeKeyed,
// exactView.rangeShownKeyed, and a view filing what it shows of a key,
// extraLocked): what a keyed read costs, read by the rows that pin it. shownBuilds counts the times an exact view's keyed walk filed what
// it shows of a tree under a key (keyPart and the view's extras): once per
// view, tree generation and key, never on a call.
var keyedExamined, shownBuilds atomic.Uint64

// ShownBuilds returns the cumulative number of exactView keyPart/shown builds
// (used by incremental update regression tests).
func ShownBuilds() uint64 { return shownBuilds.Load() }

// verifyExamined counts the entries the verify mode's walk of a key examined
// (exactView.walkedLocked), read by the row that pins it: once per view,
// tree, key and generation, never on every read.
var verifyExamined atomic.Uint64

// viewNarrowed counts the staged mocks an exact view's reads were handed to
// narrow to what it shows (keep, reusable, teardown): what an unkeyed read
// costs beside the tree's split, read by the rows that pin it. A tier read
// hands them what the view shows of the tier (shownOf), never its values.
var viewNarrowed atomic.Uint64

// unansweredVisited counts the owned positions an exact view's per-test reads
// looked at (unanswered, rangeUnanswered): consumed ones included, each run of
// them once (liveList). Read by the rows that pin it.
var unansweredVisited atomic.Uint64

// liveReadsWalk, set only by this package's rows, makes a per-test read look
// at every consumed position, as it did before the view kept its links: the
// oracle a row fails against.
var liveReadsWalk atomic.Bool

// tierReadsWalk, set only by this package's rows, makes shownOf hand a tier's
// values of the kind, as the view's reads were handed them before it: the
// oracle a row compares each read with.
var tierReadsWalk atomic.Bool

// keyParts is a tree's split, at one generation (TreeDb.gen), of the entries a
// MockIndex files under each key a walk asked for. Built under the tree's
// write lock, read under its read lock, and dropped whole when the generation
// moves.
type keyParts struct {
	gen   uint64
	lists map[string]*keyPart
}

// keyPart is the split of the entries filed under one key, each in tree order
// and live when it was built: phase holds the protocol-phase ones, which every
// exact view shows; rest holds every other, and byName their positions in
// rest by mock name, so a view finds the few of them it shows (its worker
// scope, its pool) without examining the rest.
type keyPart struct {
	phase          []keyedEntry
	rest           []keyedEntry
	byName         map[string][]int
	phaseHasCursor bool
	restHasCursor  bool
}

// storedLocked moves the tree's generation: every change that stores a value
// under a key (insert, swapValue, update, deleteAll) calls it, holding db.mu
// for writing. A removal does not: an entry filed before it is skipped by the
// liveness check every walk makes (liveLocked).
func (db *TreeDb) storedLocked() {
	db.gen++
	db.parts = nil
	db.sharedShown = nil
}

// rlockPart returns db's split of what ix files under key at the tree's
// current generation, holding db.mu for reading; the caller releases it. The
// first call at a generation builds it under the write lock.
func (db *TreeDb) rlockPart(ix *integrations.MockIndex, key string) *keyPart {
	for {
		db.mu.RLock()
		if ps := db.parts[ix]; ps != nil && ps.gen == db.gen {
			if p := ps.lists[key]; p != nil {
				return p
			}
		}
		db.mu.RUnlock()
		db.mu.Lock()
		db.buildPartLocked(ix, key)
		db.mu.Unlock()
	}
}

// buildPartLocked files db's split of what ix files under key, building the
// key index first when it has none. db.mu must be held for writing.
func (db *TreeDb) buildPartLocked(ix *integrations.MockIndex, key string) {
	ps := db.parts[ix]
	if ps != nil && ps.gen == db.gen && ps.lists[key] != nil {
		return
	}
	if db.keyed[ix] == nil {
		if db.keyed == nil {
			db.keyed = map[*integrations.MockIndex]*keyIndex{}
		}
		db.keyed[ix] = db.buildKeyIndexLocked(ix)
	}
	if ps == nil || ps.gen != db.gen {
		ps = &keyParts{gen: db.gen, lists: map[string]*keyPart{}}
		if db.parts == nil {
			db.parts = map[*integrations.MockIndex]*keyParts{}
		}
		db.parts[ix] = ps
	}
	shownBuilds.Add(1)
	p := &keyPart{byName: map[string][]int{}}
	for _, e := range db.keyed[ix].lists[key] {
		if !db.liveLocked(e) {
			continue
		}
		if e.mk.IsProtocolPhase() {
			p.phase = append(p.phase, e)
			if !p.phaseHasCursor && models.MayBeOutsideCursor(e.mk) {
				p.phaseHasCursor = true
			}
			continue
		}
		p.byName[e.mk.Name] = append(p.byName[e.mk.Name], len(p.rest))
		p.rest = append(p.rest, e)
		if !p.restHasCursor && models.MayBeOutsideCursor(e.mk) {
			p.restHasCursor = true
		}
	}
	ps.lists[key] = p
}

// shownAt names one tree's entries under one key of one MockIndex, for the
// view's own extras (exactView.shown).
type shownAt struct {
	tree *TreeDb
	ix   *integrations.MockIndex
	key  string
}

// workerDataIndex is a sentinel *integrations.MockIndex used solely as a map
// key in exactView.shown to cache shownWorkerDataOf results per view.
var workerDataIndex = &integrations.MockIndex{}

// shownExtra is what a view shows of a keyPart's rest at one tree
// generation, in tree order.
type shownExtra struct {
	gen               uint64
	extra             []keyedEntry
	merged            []*models.Mock
	mergedDelGen      uint64
	hasCursor         bool
	fromShared        bool
	sharedEntry       *treeShownEntry
	workerCached      bool
	workerExcluded    bool
	workerBGCached    bool
	workerBG          []*models.Mock
	workerBGHasCursor bool
}

// maxTreeSharedShown bounds TreeDb.sharedShown at one tree generation so
// progressive worker updates cannot retain unbounded obsolete views.
const maxTreeSharedShown = 64

// treeShownKey identifies the view-independent shown slice of one tree at a
// fixed (TreeDb.gen, TreeDb.delGen): everything the tree shows before
// subtracting a specific test's own held mocks (v.holds), derived replacements
// (v.sourcesReplaced), and dynamic spends/uses.
type treeShownKey struct {
	kind     string
	windowed bool
	worker   *reachedWorker
	bg       *backgroundState
	bgIn     *backgroundInstall
	declared *poolSlice
	pool     *poolSlice
	rulesGen uint64
	proven   bool
}

type treeUnionKey struct {
	kind  models.Kind
	other *treeShownEntry
}

type treeAfterTestsKey struct {
	bound   *teardownBound
	windows *models.WindowSchedule
	proven  bool
}

// treeShownEntry caches, once per (TreeDb.gen, TreeDb.delGen, treeShownKey),
// the live mocks a tree shows in tree order, plus the pre-filtered data-plane
// worker slice (and its workerOrder-sorted copy when background rules apply).
type treeShownEntry struct {
	kind            string
	worker          *reachedWorker
	part            *keyPart
	merged          []*models.Mock
	workerData      []*models.Mock
	workerDataBG    []*models.Mock
	extraCount      int
	hasCursor       bool
	workerHasCursor bool
	unionsMu        sync.RWMutex
	unions          map[treeUnionKey]reusableUnionEntry
	afterTests      map[treeAfterTestsKey]reusableUnionEntry
}

func mockInShownEntry(e *treeShownEntry, mk *models.Mock) bool {
	if mk == nil || e == nil || len(e.merged) == 0 {
		return false
	}
	if p := e.part; p != nil {
		if mk.IsProtocolPhase() {
			for _, pe := range p.phase {
				if pe.mk == mk {
					return slices.Contains(e.merged, mk)
				}
			}
			return false
		}
		if len(p.byName[mk.Name]) == 0 {
			return false
		}
	}
	return slices.Contains(e.merged, mk)
}

func cachedSharedUnion(kind models.Kind, e0, e1 *treeShownEntry) ([]*models.Mock, bool) {
	key := treeUnionKey{kind: kind, other: e1}
	e0.unionsMu.RLock()
	if cached, ok := e0.unions[key]; ok {
		e0.unionsMu.RUnlock()
		return cached.mocks, cached.hasCursor
	}
	e0.unionsMu.RUnlock()

	s0, s1 := e0.merged, e1.merged
	sameKind := kind == "" || (e0.kind == string(kind) && e1.kind == string(kind))
	var dedup []*models.Mock
	var hasCursor bool
	switch {
	case sameKind && len(s0) == 0:
		dedup, hasCursor = s1, e1.hasCursor
	case sameKind && len(s1) == 0:
		dedup, hasCursor = s0, e0.hasCursor
	case sameKind && len(s0) == len(s1) && slices.Equal(s0, s1):
		dedup, hasCursor = s0, e0.hasCursor
	case sameKind && len(s1) <= 64 && len(s0) > len(s1)*4 && e0.part != nil:
		var extra []*models.Mock
		extraCursor := false
		for _, mk := range s1 {
			if mockInShownEntry(e0, mk) {
				continue
			}
			extra = append(extra, mk)
			if e1.hasCursor && !extraCursor && models.MayBeOutsideCursor(mk) {
				extraCursor = true
			}
		}
		if len(extra) == 0 {
			dedup, hasCursor = s0, e0.hasCursor
		} else {
			dedup = make([]*models.Mock, 0, len(s0)+len(extra))
			dedup = append(dedup, s0...)
			dedup = append(dedup, extra...)
			dedup = dedup[:len(dedup):len(dedup)]
			hasCursor = e0.hasCursor || extraCursor
		}
	default:
		seen := make(map[*models.Mock]struct{}, len(s0))
		dedup = make([]*models.Mock, 0, len(s0))
		checkCursor := e0.hasCursor || e1.hasCursor
		for _, list := range [2][]*models.Mock{s0, s1} {
			for _, mk := range list {
				if kind != "" && mk.Kind != kind {
					continue
				}
				if _, dup := seen[mk]; dup {
					continue
				}
				seen[mk] = struct{}{}
				dedup = append(dedup, mk)
				if checkCursor && !hasCursor && models.MayBeOutsideCursor(mk) {
					hasCursor = true
				}
			}
		}
		dedup = dedup[:len(dedup):len(dedup)]
	}

	e0.unionsMu.Lock()
	if e0.unions == nil || len(e0.unions) >= 8 {
		e0.unions = make(map[treeUnionKey]reusableUnionEntry, 4)
	} else {
		for uk := range e0.unions {
			if uk.other != nil && uk.other.worker != e1.worker {
				delete(e0.unions, uk)
			}
		}
	}
	e0.unions[key] = reusableUnionEntry{mocks: dedup, hasCursor: hasCursor}
	e0.unionsMu.Unlock()
	return dedup, hasCursor
}

func (v *exactView) sharedShownKey(kind string) (treeShownKey, bool) {
	windowed := v.test != ""
	if !windowed && v.poolSrc == nil && len(v.pool) > 0 {
		return treeShownKey{}, false
	}
	var bgIn *backgroundInstall
	if windowed && v.bg != nil && v.bg.ownedInTest != nil {
		if v.bgPtr == nil {
			return treeShownKey{}, false
		}
		bgIn = v.bgPtr.Load().at(v.installed.Epoch)
	}
	k := treeShownKey{
		kind:     kind,
		windowed: windowed,
		worker:   v.workerSrc,
		bg:       v.bg,
		bgIn:     bgIn,
	}
	if windowed {
		k.declared = v.declared
		if v.declared != nil {
			k.rulesGen = models.MockRulesGeneration()
			k.proven = provenswitch.On()
		}
	} else {
		k.pool = v.poolSrc
	}
	return k, true
}

func (db *TreeDb) rlockSharedShown(key treeShownKey) (*keyPart, *treeShownEntry) {
	for {
		db.mu.RLock()
		if ps := db.parts[kindIndex]; ps != nil && ps.gen == db.gen {
			if p := ps.lists[key.kind]; p != nil {
				if db.sharedShown != nil && db.sharedShownDelGen == db.delGen {
					if e := db.sharedShown[key]; e != nil {
						return p, e
					}
				}
			}
		}
		db.mu.RUnlock()
		db.mu.Lock()
		db.buildPartLocked(kindIndex, key.kind)
		db.buildSharedShownLocked(key)
		db.mu.Unlock()
	}
}

func (db *TreeDb) buildSharedShownLocked(key treeShownKey) {
	if db.sharedShown == nil || db.sharedShownDelGen != db.delGen {
		db.sharedShown = map[treeShownKey]*treeShownEntry{}
		db.sharedShownDelGen = db.delGen
	}
	if db.sharedShown[key] != nil {
		return
	}
	// Evict cached entries belonging to superseded worker scopes so old
	// reachedWorker snapshots and their shown slices are never pinned across
	// pause/test transitions.
	for k := range db.sharedShown {
		if k.worker != key.worker {
			delete(db.sharedShown, k)
		}
	}
	if len(db.sharedShown) >= maxTreeSharedShown {
		clear(db.sharedShown)
	}
	p := db.parts[kindIndex].lists[key.kind]
	shownBuilds.Add(1)

	var workerOrder map[string]int
	var workerNames []string
	var workerLimit int
	if key.worker != nil && key.worker.limit > 0 && key.worker.store != nil {
		key.worker.store.mu.RLock()
		defer key.worker.store.mu.RUnlock()
		workerOrder = key.worker.store.order
		workerNames = key.worker.store.names
		workerLimit = key.worker.limit
	}
	inWorker := func(name string) bool {
		if workerLimit == 0 {
			return false
		}
		idx, ok := workerOrder[name]
		return ok && idx < workerLimit
	}
	var poolSet, bgPool, declaredSet map[string]struct{}
	if key.windowed {
		if key.bg != nil {
			bgPool = key.bg.pool
		}
		if key.declared != nil {
			declaredSet = key.declared.names
		}
	} else {
		if key.pool != nil {
			poolSet = key.pool.names
		}
		if key.bg != nil {
			bgPool = key.bg.pool
		}
	}
	var startupOwned map[string]bool
	if key.windowed && key.bgIn != nil {
		startupOwned = key.bgIn.startup
	}

	checkLive := db.hasDeletes
	sharesRest := func(mk *models.Mock) (shares, isWorker bool) {
		if inWorker(mk.Name) {
			return true, true
		}
		if startupOwned != nil && startupOwned[mk.Name] {
			return false, false
		}
		if key.windowed {
			if declaredSet != nil {
				if _, ok := declaredSet[mk.Name]; ok && mk.ServedAsSessionCall() {
					return true, false
				}
			}
			if bgPool != nil {
				if _, ok := bgPool[mk.Name]; ok && !mk.IsAsync() {
					return true, false
				}
			}
			return false, false
		}
		if poolSet != nil {
			if _, ok := poolSet[mk.Name]; ok {
				return true, false
			}
		}
		if bgPool != nil {
			if _, ok := bgPool[mk.Name]; ok && !mk.IsAsync() {
				return true, false
			}
		}
		return false, false
	}

	var extra []keyedEntry
	var workerData []*models.Mock
	workerHasCursor := false
	extraHasCursor := false
	checkRestCursor := p.restHasCursor
	looks := workerLimit + len(poolSet) + len(bgPool) + len(declaredSet)
	switch {
	case looks == 0:
		// No non-protocol-phase names are shown by this key.
	case looks*8 < len(p.rest):
		var pos []int
		for i := 0; i < workerLimit; i++ {
			pos = append(pos, p.byName[workerNames[i]]...)
		}
		for name := range poolSet {
			pos = append(pos, p.byName[name]...)
		}
		for name := range bgPool {
			pos = append(pos, p.byName[name]...)
		}
		for name := range declaredSet {
			pos = append(pos, p.byName[name]...)
		}
		slices.Sort(pos)
		pos = slices.Compact(pos)
		for _, i := range pos {
			e := p.rest[i]
			if checkLive && !db.liveLocked(e) {
				continue
			}
			if ok, isW := sharesRest(e.mk); ok {
				extra = append(extra, e)
				isCur := checkRestCursor && (!extraHasCursor || (isW && !workerHasCursor)) && models.MayBeOutsideCursor(e.mk)
				if isCur {
					extraHasCursor = true
				}
				if isW {
					workerData = append(workerData, e.mk)
					if isCur {
						workerHasCursor = true
					}
				}
			}
		}
	default:
		for _, e := range p.rest {
			if checkLive && !db.liveLocked(e) {
				continue
			}
			if ok, isW := sharesRest(e.mk); ok {
				extra = append(extra, e)
				isCur := checkRestCursor && (!extraHasCursor || (isW && !workerHasCursor)) && models.MayBeOutsideCursor(e.mk)
				if isCur {
					extraHasCursor = true
				}
				if isW {
					workerData = append(workerData, e.mk)
					if isCur {
						workerHasCursor = true
					}
				}
			}
		}
	}

	merged := make([]*models.Mock, 0, len(p.phase)+len(extra))
	cmp := db.rbt.Comparator
	hasCursor := extraHasCursor
	checkPhaseCursor := p.phaseHasCursor && !hasCursor
	i, j := 0, 0
	for i < len(p.phase) || j < len(extra) {
		var e keyedEntry
		if j >= len(extra) || (i < len(p.phase) && cmp(p.phase[i].key, extra[j].key) < 0) {
			e = p.phase[i]
			i++
			if checkLive && !db.liveLocked(e) {
				continue
			}
			if checkPhaseCursor && models.MayBeOutsideCursor(e.mk) {
				hasCursor = true
				checkPhaseCursor = false
			}
		} else {
			e = extra[j]
			j++
		}
		merged = append(merged, e.mk)
	}
	merged = merged[:len(merged):len(merged)]
	workerData = workerData[:len(workerData):len(workerData)]

	var workerDataBG []*models.Mock
	if key.bg != nil && len(workerData) > 0 {
		if len(workerData) > 1 && workerLimit > 0 {
			workerDataBG = append(make([]*models.Mock, 0, len(workerData)), workerData...)
			sort.SliceStable(workerDataBG, func(a, b int) bool {
				return workerOrder[workerDataBG[a].Name] < workerOrder[workerDataBG[b].Name]
			})
		} else {
			workerDataBG = workerData
		}
	}

	db.sharedShown[key] = &treeShownEntry{
		kind:            key.kind,
		worker:          key.worker,
		part:            p,
		merged:          merged,
		workerData:      workerData,
		workerDataBG:    workerDataBG,
		extraCount:      len(extra),
		hasCursor:       hasCursor,
		workerHasCursor: workerHasCursor,
	}
}

func (v *exactView) mayShareRestName(name string) bool {
	if v.isWorker(name) {
		return true
	}
	if v.bg.inPool(name) {
		return true
	}
	if v.test != "" {
		return v.declared.has(name)
	}
	_, ok := v.pool[name]
	return ok
}

func (v *exactView) excludesAnySharedRest(p *keyPart, extraCount int) bool {
	if extraCount == 0 || (len(v.index) == 0 && len(v.sourcesReplaced) == 0) {
		return false
	}
	for name := range v.index {
		if len(p.byName[name]) > 0 && v.mayShareRestName(name) {
			return true
		}
	}
	for name := range v.sourcesReplaced {
		if len(p.byName[name]) > 0 && v.mayShareRestName(name) {
			return true
		}
	}
	return false
}

func (v *exactView) excludesAnyWorker(p *keyPart, workerLen int) bool {
	if workerLen == 0 || (len(v.index) == 0 && len(v.sourcesReplaced) == 0) {
		return false
	}
	for name := range v.index {
		if v.isWorker(name) && len(p.byName[name]) > 0 {
			return true
		}
	}
	for name := range v.sourcesReplaced {
		if v.isWorker(name) && len(p.byName[name]) > 0 {
			return true
		}
	}
	return false
}

func (v *exactView) filterExcludedShared(in []*models.Mock) ([]*models.Mock, bool) {
	out := make([]*models.Mock, 0, len(in))
	hasCursor := false
	for _, mk := range in {
		if mk == nil {
			continue
		}
		_, rep := v.sourcesReplaced[mk.Name]
		if (v.holds(mk.Name) || rep) && !mk.IsProtocolPhase() {
			continue
		}
		out = append(out, mk)
		if !hasCursor && models.MayBeOutsideCursor(mk) {
			hasCursor = true
		}
	}
	return out[:len(out):len(out)], hasCursor
}

func (v *exactView) filterExcludedWorker(in []*models.Mock) ([]*models.Mock, bool) {
	out := make([]*models.Mock, 0, len(in))
	hasCursor := false
	for _, mk := range in {
		if mk == nil {
			continue
		}
		_, rep := v.sourcesReplaced[mk.Name]
		if v.holds(mk.Name) || rep {
			continue
		}
		out = append(out, mk)
		if !hasCursor && models.MayBeOutsideCursor(mk) {
			hasCursor = true
		}
	}
	return out[:len(out):len(out)], hasCursor
}

// showsStatic is shows less the spends: what the view shows of mk for what mk
// is and what the view was installed with, neither of which changes while the
// view is in force. A mock in a tree is not changed in place once it is
// pooled (models.Mock.MarkPooled): a change stores a new value, and moves the
// tree's generation.
func (v *exactView) showsStatic(mk *models.Mock) bool {
	return v.showsStaticTo(mk, v.test != "")
}

// showsStaticTo is showsStatic to a call read in a test's window (windowed)
// or between tests, whatever view is in force as it settles (showsTo,
// sharesRestTo).
func (v *exactView) showsStaticTo(mk *models.Mock, windowed bool) bool {
	if mk == nil {
		return false
	}
	if mk.IsProtocolPhase() {
		return true
	}
	return !v.holds(mk.Name) && v.sharesRestTo(mk, windowed)
}

// showsStaticRest is showsStatic of a mock that is not protocol-phase.
//
// The view's own recordings (the open test's, a pool view's ahead: holds) are
// never shown from the staged trees, whatever else the view shows them as: a
// read hands each out once, as the view's (unanswered), and only until it
// answered. The trees' copy would be one the view refuses once its own
// answered (exactConsumeIn), and a parser that reads a refused recording
// again reads it again without end. The agent never makes a protocol-phase
// recording a test's own (testMocks), so showsStatic needs no such check.
func (v *exactView) showsStaticRest(mk *models.Mock) bool {
	return !v.holds(mk.Name) && v.sharesRest(mk)
}

// sharesRest is what the view shows of a mock that is not protocol-phase, its
// own apart, to a call read in it (sharesRestTo).
func (v *exactView) sharesRest(mk *models.Mock) bool {
	return v.sharesRestTo(mk, v.test != "")
}

// sharesRestTo is sharesRest to a call read in a test's window (windowed) or
// between tests, whatever view is in force as it settles
// (roundGuard.windowed): one of the reached worker scope; in a test, one of
// the pool under the background rules, or one a declared session call names
// (declaredInPool); between tests, one of the pool slice served. To a call
// read in a test's window it never shows one of the set's plain startup:
// recordings (startupOwned), which such a call is the test's own call in,
// and to one read between tests it shows them as the pool's, though the
// next test opened before it settled. It never shows a recording the open
// test's derived mocks replace (exactView.sourcesReplaced).
func (v *exactView) sharesRestTo(mk *models.Mock, windowed bool) bool {
	if _, gone := v.sourcesReplaced[mk.Name]; gone {
		return false
	}
	if v.isWorker(mk.Name) {
		return true
	}
	if windowed && v.startupOwned(mk.Name) {
		return false
	}
	if v.test != "" {
		// Under the background rules the pool answers in a test too,
		// after the test's own and the worker scope (keep); an async
		// lane's recording keeps today's rules.
		return v.declaredInPool(mk) || v.bg.inPool(mk.Name) && !mk.IsAsync()
	}
	if _, ok := v.pool[mk.Name]; ok {
		return true
	}
	return v.bg.inPool(mk.Name) && !mk.IsAsync()
}

// declaredInPool reports whether mk, in a test's view, is a recording made
// outside every test (the pool slice served before the test opened) that
// a keploy.yaml sessionCalls entry names exactly, by its method and whole
// path, served to every test
// (models.Mock.DeclaredSessionCall). Every test of the run is served it,
// whatever test opened: a call the app makes once at start-up and caches
// (a token, a configuration read) that a test makes again. Another test's
// recording of it is that test's alone. On a pool view it reports the same
// of the view's own slice, for a stateful walk (sequenceViewOf), never for
// what the view shows.
func (v *exactView) declaredInPool(mk *models.Mock) bool {
	return v.declared.has(mk.Name) && mk.ServedAsSessionCall()
}

// unspentNow reports whether mk is neither spent in the view nor consumed
// outside every test in the staging: the part of shows that changes while the
// view is in force.
func (v *exactView) unspentNow(mk *models.Mock) bool {
	return !v.spentIn(mk.Name) && !v.spentOutside(mk.Name)
}

// spentIn reports whether a parser spent name in v (exactView.spent). It takes
// no lock.
func (v *exactView) spentIn(name string) bool {
	_, spent := v.spent.Load(name)
	return spent
}

// extraLocked returns what v shows of p.rest, the part of db's entries under
// key that are not protocol-phase, at db's generation gen, built on its first
// use at that generation. db.mu must be held, for reading at least.
//
// The view's names are few beside the set (its worker scope and its pool), so
// it looks each one up in p.byName rather than examining p.rest, unless rest
// is the smaller.
func (v *exactView) extraLocked(db *TreeDb, ix *integrations.MockIndex, key string, p *keyPart, gen uint64) []keyedEntry {
	at := shownAt{db, ix, key}
	v.shownMu.Lock()
	defer v.shownMu.Unlock()
	if s := v.shown[at]; s != nil && s.gen == gen && !s.fromShared {
		return s.extra
	}
	shownBuilds.Add(1)
	var pool, bgPool, declared map[string]struct{}
	if v.test != "" {
		if v.bg != nil {
			pool = v.bg.pool
		}
		if v.declared != nil {
			declared = v.declared.names
		}
	} else {
		pool = v.pool
		if v.bg != nil {
			bgPool = v.bg.pool
		}
	}
	var extra []keyedEntry
	workerN := v.workerCount()
	if looks := workerN + len(pool) + len(bgPool) + len(declared); looks < len(p.rest) {
		keyedExamined.Add(uint64(looks))
		var pos []int
		v.workerSrc.forEach(func(name string) bool {
			pos = append(pos, p.byName[name]...)
			return true
		})
		for name := range pool {
			pos = append(pos, p.byName[name]...)
		}
		for name := range bgPool {
			pos = append(pos, p.byName[name]...)
		}
		for name := range declared {
			pos = append(pos, p.byName[name]...)
		}
		slices.Sort(pos)
		pos = slices.Compact(pos)
		for _, i := range pos {
			if e := p.rest[i]; v.showsStaticRest(e.mk) {
				extra = append(extra, e)
			}
		}
	} else {
		keyedExamined.Add(uint64(len(p.rest)))
		for _, e := range p.rest {
			if v.showsStaticRest(e.mk) {
				extra = append(extra, e)
			}
		}
	}
	if v.shown == nil {
		v.shown = map[shownAt]*shownExtra{}
	}
	v.shown[at] = &shownExtra{gen: gen, extra: extra}
	return extra
}

// rangeShownKeyed is db.rangeKeyed(ix, key, ·) narrowed to the mocks v shows:
// it calls fn, in tree order, with each mock db holds that ix files under key
// and v shows, until fn returns false. It examines only those: the
// protocol-phase entries the tree split out at its generation (keyPart), and
// the few others the view shows (extraLocked), never the open test's own
// recordings the tree also files there.
//
// Like rangeKeyed, fn runs without db.mu held, a few entries at a time, and a
// walk resumes after the tree key of the last entry it examined, rebuilding
// both lists when the tree's generation moved in between. Whether the view
// spent a mock is read as fn is about to be called with it, as shows reads it.
func (v *exactView) rangeShownKeyed(db *TreeDb, ix *integrations.MockIndex, key string, fn func(*models.Mock) bool) {
	const batch = 16
	cmp := db.rbt.Comparator
	var (
		after interface{}
		buf   = make([]*models.Mock, 0, batch)
	)
	first := true
	for {
		buf = buf[:0]
		p := db.rlockPart(ix, key)
		extra := v.extraLocked(db, ix, key, p, db.gen)
		var want, got []*models.Mock
		verify := first && exactViewVerify.Load()
		if verify {
			want, got = v.recomputeShownLocked(db, ix, key, p, extra)
		}
		first = false
		i, j := 0, 0
		if after != nil {
			i = sort.Search(len(p.phase), func(k int) bool { return cmp(p.phase[k].key, after) > 0 })
			j = sort.Search(len(extra), func(k int) bool { return cmp(extra[k].key, after) > 0 })
		}
		examined := 0
		for (i < len(p.phase) || j < len(extra)) && len(buf) < batch {
			var e keyedEntry
			if j >= len(extra) || (i < len(p.phase) && cmp(p.phase[i].key, extra[j].key) < 0) {
				e = p.phase[i]
				i++
			} else {
				e = extra[j]
				j++
			}
			examined++
			after = e.key
			if db.liveLocked(e) {
				buf = append(buf, e.mk)
			}
		}
		more := i < len(p.phase) || j < len(extra)
		db.mu.RUnlock()
		if verify {
			verifyExactRead("the staged mocks the view shows under key "+strconv.Quote(key), want, got)
		}
		keyedExamined.Add(uint64(examined))
		for _, mk := range buf {
			if v.unspentNow(mk) && !fn(mk) {
				return
			}
		}
		if !more {
			return
		}
	}
}

// verifyWalk is the verify mode's walk of every entry a key index files under
// one key, narrowed to those the view shows (showsStatic), at one version of
// that index (keyIndex.ver), in the index's order. A read narrows it to the
// live ones.
type verifyWalk struct {
	ki   *keyIndex
	ver  uint64
	want []keyedEntry
}

// recomputeShownLocked gives, for the verify mode, what rangeShownKeyed reads
// from p and extra (got), and the same read the way the walk made it before
// the tree split it (want): every live entry the key index files under key
// that the view shows, spends aside (both read those the same way, as fn is
// called). db.mu must be held, so no change falls between the two; the
// caller compares them once it is released (verifyExactRead panics).
//
// The walk examines every entry filed under key, so it is made once per view,
// tree, MockIndex, key and version of the tree's key index (walkedLocked);
// each read narrows it to the entries live at that read. That is the walk the
// read would make: the index's lists change only by a rebuild, which is a new
// index, or by follow and swapInPlace, which move its version; and what the
// view shows of a mock (showsStatic) does not change while the view is in
// force. The walk does not read the tree's generation, which the split it
// checks (keyParts) trusts: a store that changes the index without moving
// the generation leaves the split stale, and the next read panics. Every read
// is still compared whole, and a call's read costs what the view shows, not
// every recording of the key.
func (v *exactView) recomputeShownLocked(db *TreeDb, ix *integrations.MockIndex, key string, p *keyPart, extra []keyedEntry) (want, got []*models.Mock) {
	for _, e := range v.walkedLocked(db, ix, key) {
		if db.liveLocked(e) {
			want = append(want, e.mk)
		}
	}
	cmp := db.rbt.Comparator
	i, j := 0, 0
	for i < len(p.phase) || j < len(extra) {
		var e keyedEntry
		if j >= len(extra) || (i < len(p.phase) && cmp(p.phase[i].key, extra[j].key) < 0) {
			e = p.phase[i]
			i++
		} else {
			e = extra[j]
			j++
		}
		if db.liveLocked(e) {
			got = append(got, e.mk)
		}
	}
	return want, got
}

// walkedLocked returns the verify mode's walk of what ix files under key in db
// that v shows, at the current version of db's key index for ix, making it on
// its first use there; nothing when db has no index for ix. db.mu must be
// held, for reading at least.
func (v *exactView) walkedLocked(db *TreeDb, ix *integrations.MockIndex, key string) []keyedEntry {
	ki := db.keyed[ix]
	if ki == nil {
		return nil
	}
	at := shownAt{db, ix, key}
	v.shownMu.Lock()
	defer v.shownMu.Unlock()
	if w := v.walked[at]; w != nil && w.ki == ki && w.ver == ki.ver {
		return w.want
	}
	w := &verifyWalk{ki: ki, ver: ki.ver}
	verifyExamined.Add(uint64(len(ki.lists[key])))
	for _, e := range ki.lists[key] {
		if v.showsStatic(e.mk) {
			w.want = append(w.want, e)
		}
	}
	if v.walked == nil {
		v.walked = map[shownAt]*verifyWalk{}
	}
	v.walked[at] = w
	return w.want
}

// kindIndex files every mock under "" and under its kind, so an exact view's
// unkeyed read of a tier (shownOf) goes through the split its keyed reads use
// (keyPart, extraLocked): what it examines is what the view shows of the
// tier, never the whole tier, whose values under keploy mock replay are every
// test's recordings.
var kindIndex = &integrations.MockIndex{Keys: func(mk *models.Mock) []string {
	return []string{"", string(mk.Kind)}
}}

// shownOf is, of db's values of kind (every kind for ""), in tree order, those
// v shows for what each is and what v was installed with (showsStatic): the
// protocol-phase ones, and the few of its own names (its worker scope, its
// pool). The spends are not read here: the view's reads (keep, reusable,
// perTest) narrow the list with shows, as they narrowed the tier's values, and
// get the same list from it, since shows is showsStatic and unspentNow. nil
// for a nil tree.
//
// It examines the protocol-phase entries the tree split out at its generation
// and the view's extras, built once per view and generation (extraLocked);
// the tree's split is built once per generation, on the first read, by one
// walk of the tree. In the verify mode the read is recomputed, under the same
// lock, from the walk of every entry the tree's kind index files under kind
// that v shows, and a difference panics. That walk is made once per view,
// tree, kind and version of the kind index (walkedLocked), as a keyed read's
// is (recomputeShownLocked): it does not read the generation the split
// trusts, so a change that misses the generation still panics the next read.
func (v *exactView) shownOf(db *TreeDb, kind models.Kind) []*models.Mock {
	if db == nil {
		return nil
	}
	if tierReadsWalk.Load() {
		var all []*models.Mock
		db.rangeValues(func(x interface{}) bool {
			if mk, ok := x.(*models.Mock); ok && mk != nil && (kind == "" || mk.Kind == kind) {
				all = append(all, mk)
			}
			return true
		})
		return all
	}
	key := string(kind)
	if sk, ok := v.sharedShownKey(key); ok {
		p, entry := db.rlockSharedShown(sk)
		at := shownAt{db, kindIndex, key}
		var out []*models.Mock
		v.shownMu.Lock()
		if se := v.shown[at]; se != nil && se.gen == db.gen && se.merged != nil && se.mergedDelGen == db.delGen {
			out = se.merged
		}
		v.shownMu.Unlock()
		if out == nil {
			hasCursor := entry.hasCursor
			var sharedEntry *treeShownEntry
			if !v.excludesAnySharedRest(p, entry.extraCount) {
				out = entry.merged
				sharedEntry = entry
			} else {
				out, hasCursor = v.filterExcludedShared(entry.merged)
			}
			v.shownMu.Lock()
			if v.shown == nil {
				v.shown = map[shownAt]*shownExtra{}
			}
			v.shown[at] = &shownExtra{
				gen:          db.gen,
				merged:       out,
				mergedDelGen: db.delGen,
				hasCursor:    hasCursor,
				fromShared:   true,
				sharedEntry:  sharedEntry,
			}
			v.reusableUnion = nil
			v.shownMu.Unlock()
		}
		var want []*models.Mock
		verify := exactViewVerify.Load()
		if verify {
			for _, e := range v.walkedLocked(db, kindIndex, key) {
				if db.liveLocked(e) {
					want = append(want, e.mk)
				}
			}
		}
		db.mu.RUnlock()
		keyedExamined.Add(uint64(len(out)))
		if verify {
			verifyExactRead("the staged mocks of kind "+strconv.Quote(key)+" the view shows", want, out)
		}
		return out
	}

	p := db.rlockPart(kindIndex, key)
	extra := v.extraLocked(db, kindIndex, key, p, db.gen)
	at := shownAt{db, kindIndex, key}
	v.shownMu.Lock()
	se := v.shown[at]
	var out []*models.Mock
	if se != nil && se.gen == db.gen && se.merged != nil && se.mergedDelGen == db.delGen {
		out = se.merged
	}
	v.shownMu.Unlock()
	if out == nil {
		out = make([]*models.Mock, 0, len(p.phase)+len(extra))
		cmp := db.rbt.Comparator
		checkLive := db.hasDeletes
		hasCursor := false
		i, j := 0, 0
		for i < len(p.phase) || j < len(extra) {
			var e keyedEntry
			if j >= len(extra) || (i < len(p.phase) && cmp(p.phase[i].key, extra[j].key) < 0) {
				e = p.phase[i]
				i++
			} else {
				e = extra[j]
				j++
			}
			if !checkLive || db.liveLocked(e) {
				out = append(out, e.mk)
				if !hasCursor && models.MayBeOutsideCursor(e.mk) {
					hasCursor = true
				}
			}
		}
		out = out[:len(out):len(out)]
		v.shownMu.Lock()
		if cur := v.shown[at]; cur != nil && cur.gen == db.gen {
			cur.merged = out
			cur.mergedDelGen = db.delGen
			cur.hasCursor = hasCursor
			v.reusableUnion = nil
		}
		v.shownMu.Unlock()
	}
	var want []*models.Mock
	verify := exactViewVerify.Load()
	if verify {
		for _, e := range v.walkedLocked(db, kindIndex, key) {
			if db.liveLocked(e) {
				want = append(want, e.mk)
			}
		}
	}
	db.mu.RUnlock()
	keyedExamined.Add(uint64(len(p.phase) + len(extra)))
	if verify {
		verifyExactRead("the staged mocks of kind "+strconv.Quote(key)+" the view shows", want, out)
	}
	return out
}

// shownKeyed returns, of db's entries filed under (ix, key), the live ones v
// shows in tree order, using db's keyPart index so a keyed per-test walk visits
// only the bucket's recordings rather than the whole tree.
func (v *exactView) shownKeyed(db *TreeDb, ix *integrations.MockIndex, key string) []*models.Mock {
	if db == nil {
		return nil
	}
	if ix == nil || tierReadsWalk.Load() {
		return v.shownOf(db, "")
	}
	p := db.rlockPart(ix, key)
	extra := v.extraLocked(db, ix, key, p, db.gen)
	at := shownAt{db, ix, key}
	v.shownMu.Lock()
	var cached []*models.Mock
	if se := v.shown[at]; se != nil && se.gen == db.gen && se.merged != nil && se.mergedDelGen == db.delGen {
		cached = se.merged
	}
	v.shownMu.Unlock()

	var out []*models.Mock
	if cached != nil {
		out = cached
	} else {
		out = make([]*models.Mock, 0, len(p.phase)+len(extra))
		cmp := db.rbt.Comparator
		checkLive := db.hasDeletes
		hasCursor := false
		checkCursor := p.phaseHasCursor || p.restHasCursor
		i, j := 0, 0
		for i < len(p.phase) || j < len(extra) {
			var e keyedEntry
			if j >= len(extra) || (i < len(p.phase) && cmp(p.phase[i].key, extra[j].key) < 0) {
				e = p.phase[i]
				i++
			} else {
				e = extra[j]
				j++
			}
			if checkLive && !db.liveLocked(e) {
				continue
			}
			out = append(out, e.mk)
			if checkCursor && !hasCursor && models.MayBeOutsideCursor(e.mk) {
				hasCursor = true
			}
		}
		out = out[:len(out):len(out)]
		v.shownMu.Lock()
		if se := v.shown[at]; se != nil && se.gen == db.gen {
			se.merged = out
			se.mergedDelGen = db.delGen
			se.hasCursor = hasCursor
		}
		v.shownMu.Unlock()
	}
	var want []*models.Mock
	verify := exactViewVerify.Load()
	if verify {
		for _, e := range v.walkedLocked(db, ix, key) {
			if db.liveLocked(e) {
				want = append(want, e.mk)
			}
		}
	}
	db.mu.RUnlock()
	keyedExamined.Add(uint64(len(out)))
	if verify {
		verifyExactRead("the keyed staged mocks under "+strconv.Quote(key)+" the view shows", want, out)
	}
	return out
}

// shownWorkerDataKeyed returns, of db's entries filed under (ix, key), the live
// data-plane worker-scope recordings v shows in tree order, examining only
// p.rest (or v.worker when smaller) rather than the full tree.
func (v *exactView) shownWorkerDataKeyed(db *TreeDb, ix *integrations.MockIndex, key string) []*models.Mock {
	workerN := v.workerCount()
	if db == nil || workerN == 0 {
		return nil
	}
	p := db.rlockPart(ix, key)
	checkLive := db.hasDeletes
	var out []*models.Mock
	if workerN < len(p.rest) {
		var pos []int
		v.workerSrc.forEach(func(name string) bool {
			pos = append(pos, p.byName[name]...)
			return true
		})
		slices.Sort(pos)
		pos = slices.Compact(pos)
		for _, i := range pos {
			e := p.rest[i]
			if checkLive && !db.liveLocked(e) {
				continue
			}
			if _, rep := v.sourcesReplaced[e.mk.Name]; rep || v.holds(e.mk.Name) {
				continue
			}
			out = append(out, e.mk)
		}
	} else {
		for _, e := range p.rest {
			if checkLive && !db.liveLocked(e) {
				continue
			}
			if !v.isWorker(e.mk.Name) {
				continue
			}
			if _, rep := v.sourcesReplaced[e.mk.Name]; rep || v.holds(e.mk.Name) {
				continue
			}
			out = append(out, e.mk)
		}
	}
	var want []*models.Mock
	verify := exactViewVerify.Load()
	if verify {
		for _, e := range v.walkedLocked(db, ix, key) {
			if db.liveLocked(e) && v.isWorker(e.mk.Name) && !e.mk.IsProtocolPhase() {
				want = append(want, e.mk)
			}
		}
	}
	db.mu.RUnlock()
	keyedExamined.Add(uint64(len(out)))
	if verify {
		verifyExactRead("the keyed startup worker-scope mocks under "+strconv.Quote(key)+" the view shows", want, out)
	}
	return out
}

// shownAfterTestsOf returns, for a between-tests view after the first test has
// fired, the cached teardown + worker-scope slice of db for kind. It caches the
// result on treeShownEntry keyed by the immutable teardown bound pointer so
// repeated between-tests reads do not re-walk all startup mocks.
func (m *MockManager) shownAfterTestsOf(v *exactView, db *TreeDb, kind models.Kind) (mocks []*models.Mock, hasCursor, ok bool) {
	if db == nil {
		return nil, false, true
	}
	sk, okKey := v.sharedShownKey(string(kind))
	if !okKey {
		return nil, true, false
	}
	p, entry := db.rlockSharedShown(sk)
	if v.excludesAnySharedRest(p, entry.extraCount) {
		db.mu.RUnlock()
		return nil, true, false
	}
	db.mu.RUnlock()

	atKey, on := m.teardownKeyAndOn(v.poolKey)
	if on == nil {
		keyedExamined.Add(uint64(len(entry.workerData)))
		return entry.workerData, entry.workerHasCursor, true
	}
	if atKey.bound == nil && atKey.windows == nil {
		return nil, true, false
	}

	entry.unionsMu.RLock()
	if cached, hit := entry.afterTests[atKey]; hit {
		entry.unionsMu.RUnlock()
		keyedExamined.Add(uint64(len(cached.mocks)))
		return cached.mocks, cached.hasCursor, true
	}
	entry.unionsMu.RUnlock()

	td := m.teardownWithOn(on, entry.merged)
	var out []*models.Mock
	var hc bool
	switch {
	case len(td) == 0:
		out = entry.workerData
		hc = entry.workerHasCursor
	case len(entry.workerData) == 0:
		out = td[:len(td):len(td)]
		if entry.hasCursor {
			for _, mk := range out {
				if models.MayBeOutsideCursor(mk) {
					hc = true
					break
				}
			}
		}
	default:
		seen := make(map[*models.Mock]struct{}, len(td))
		for _, mk := range td {
			seen[mk] = struct{}{}
		}
		out = append(make([]*models.Mock, 0, len(td)+len(entry.workerData)), td...)
		for _, mk := range entry.workerData {
			if _, dup := seen[mk]; !dup {
				out = append(out, mk)
			}
		}
		out = out[:len(out):len(out)]
		hc = entry.workerHasCursor
		if !hc && entry.hasCursor {
			for _, mk := range td {
				if models.MayBeOutsideCursor(mk) {
					hc = true
					break
				}
			}
		}
	}

	entry.unionsMu.Lock()
	if entry.afterTests == nil || len(entry.afterTests) >= 8 {
		entry.afterTests = make(map[treeAfterTestsKey]reusableUnionEntry, 4)
	}
	entry.afterTests[atKey] = reusableUnionEntry{mocks: out, hasCursor: hc}
	entry.unionsMu.Unlock()
	keyedExamined.Add(uint64(len(out)))
	return out, hc, true
}

// shownWorkerDataOf returns, of db's entries of kind (every kind for ""), the
// live data-plane worker-scope recordings v shows: identical to
// v.windowWorker(v.shownOf(db, kind)), without merging protocol-phase or pool
// entries and without re-evaluating IsProtocolPhase on every test view.
// When forBG is true and background rules are active on the shared entry,
// mocks are returned already sorted by workerOrder (bgOrdered=true).
func (v *exactView) shownWorkerDataOf(db *TreeDb, kind models.Kind, forBG bool) (mocks []*models.Mock, hasCursor, bgOrdered bool) {
	if db == nil || v.workerCount() == 0 {
		return nil, false, false
	}
	key := string(kind)
	if sk, ok := v.sharedShownKey(key); ok {
		p, entry := db.rlockSharedShown(sk)
		at := shownAt{db, workerDataIndex, key}
		var out []*models.Mock
		var excluded bool
		v.shownMu.Lock()
		if se := v.shown[at]; se != nil && se.gen == db.gen && se.mergedDelGen == db.delGen && se.workerCached {
			excluded = se.workerExcluded
			if !forBG || entry.workerDataBG == nil {
				out = se.merged
				hasCursor = se.hasCursor
			} else if se.workerBGCached {
				out = se.workerBG
				hasCursor = se.workerBGHasCursor
				bgOrdered = true
			}
		}
		v.shownMu.Unlock()
		if out == nil {
			v.shownMu.Lock()
			se := v.shown[at]
			knownExcl := se != nil && se.gen == db.gen && se.mergedDelGen == db.delGen && se.workerCached
			if knownExcl {
				excluded = se.workerExcluded
			}
			v.shownMu.Unlock()
			if !knownExcl {
				excluded = v.excludesAnyWorker(p, len(entry.workerData))
			}
			base := entry.workerData
			if forBG && entry.workerDataBG != nil {
				base = entry.workerDataBG
				bgOrdered = true
			}
			hasCursor = entry.workerHasCursor
			if !excluded {
				out = base
			} else {
				out, hasCursor = v.filterExcludedWorker(base)
			}
			v.shownMu.Lock()
			if v.shown == nil {
				v.shown = map[shownAt]*shownExtra{}
			}
			cur := v.shown[at]
			if cur == nil || cur.gen != db.gen || cur.mergedDelGen != db.delGen {
				cur = &shownExtra{gen: db.gen, mergedDelGen: db.delGen, fromShared: true}
				v.shown[at] = cur
			}
			cur.workerCached = true
			cur.workerExcluded = excluded
			if bgOrdered {
				cur.workerBGCached = true
				cur.workerBG = out
				cur.workerBGHasCursor = hasCursor
			} else {
				cur.merged = out
				cur.hasCursor = hasCursor
			}
			v.shownMu.Unlock()
		}
		var want, gotTreeOrder []*models.Mock
		verify := exactViewVerify.Load()
		if verify {
			for _, e := range v.walkedLocked(db, kindIndex, key) {
				if db.liveLocked(e) && v.isWorker(e.mk.Name) && !e.mk.IsProtocolPhase() {
					want = append(want, e.mk)
				}
			}
			if !excluded {
				gotTreeOrder = entry.workerData
			} else if !bgOrdered {
				gotTreeOrder = out
			} else {
				gotTreeOrder, _ = v.filterExcludedWorker(entry.workerData)
			}
		}
		db.mu.RUnlock()
		keyedExamined.Add(uint64(len(out)))
		if verify {
			verifyExactRead("the startup worker-scope mocks of kind "+strconv.Quote(key)+" the view shows", want, gotTreeOrder)
		}
		return out, hasCursor, bgOrdered
	}
	return v.windowWorker(v.shownOf(db, kind)), true, false
}
