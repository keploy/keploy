package proxy

import (
	"slices"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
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
	phase  []keyedEntry
	rest   []keyedEntry
	byName map[string][]int
}

// storedLocked moves the tree's generation: every change that stores a value
// under a key (insert, swapValue, update, deleteAll) calls it, holding db.mu
// for writing. A removal does not: an entry filed before it is skipped by the
// liveness check every walk makes (liveLocked).
func (db *TreeDb) storedLocked() {
	db.gen++
	db.parts = nil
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
			continue
		}
		p.byName[e.mk.Name] = append(p.byName[e.mk.Name], len(p.rest))
		p.rest = append(p.rest, e)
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

// shownExtra is what a view shows of a keyPart's rest at one tree
// generation, in tree order.
type shownExtra struct {
	gen          uint64
	extra        []keyedEntry
	merged       []*models.Mock
	mergedDelGen uint64
	hasCursor    bool
	base         *sharedShownEntry
}

// sharedShownKey identifies the immutable cross-view inputs to extraLocked and
// shownOf (everything except a view's per-test holds/sourcesReplaced).
type sharedShownKey struct {
	tree      *TreeDb
	ix        *integrations.MockIndex
	key       string
	gen       uint64
	inTest    bool
	worker    *reachedWorker
	bg        *backgroundState
	startup   *backgroundInstall
	declared  *poolSlice
	poolSlice *poolSlice
}

type sharedShownEntry struct {
	extra        []keyedEntry
	merged       []*models.Mock
	mergedDelGen uint64
	hasCursor    bool
}

type bgOrderKey struct {
	ptr        **models.Mock
	n          int
	worker     *reachedWorker
	cutoffNano int64
	cutoffZero bool
}

const maxSharedShownEntries = 64

// sharedShownCache caches view-independent shown slices, reusable unions, and
// background-ordered slices across exactView installs on a MockManager so test
// borders do not rebuild O(N) outside-pool slices when the staged trees and
// pool/worker/background inputs are unchanged.
type sharedShownCache struct {
	mu       sync.RWMutex
	entries  map[sharedShownKey]*sharedShownEntry
	unions   map[reusableUnionKey]reusableUnionEntry
	bgOrders map[bgOrderKey][]*models.Mock
}

func (c *sharedShownCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.entries = nil
	c.unions = nil
	c.bgOrders = nil
	c.mu.Unlock()
}

func (c *sharedShownCache) getEntry(k sharedShownKey) *sharedShownEntry {
	c.mu.RLock()
	e := c.entries[k]
	c.mu.RUnlock()
	return e
}

func (c *sharedShownCache) putEntry(k sharedShownKey, extra []keyedEntry) *sharedShownEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing := c.entries[k]; existing != nil {
		return existing
	}
	if c.entries == nil || len(c.entries) >= maxSharedShownEntries {
		c.entries = make(map[sharedShownKey]*sharedShownEntry, 8)
	}
	e := &sharedShownEntry{extra: extra}
	c.entries[k] = e
	return e
}

func (c *sharedShownCache) getMerged(e *sharedShownEntry, delGen uint64) ([]*models.Mock, bool) {
	c.mu.RLock()
	if e.merged != nil && e.mergedDelGen == delGen {
		m, hc := e.merged, e.hasCursor
		c.mu.RUnlock()
		return m, hc
	}
	c.mu.RUnlock()
	return nil, false
}

func (c *sharedShownCache) setMerged(e *sharedShownEntry, delGen uint64, merged []*models.Mock, hasCursor bool) {
	c.mu.Lock()
	e.merged = merged
	e.mergedDelGen = delGen
	e.hasCursor = hasCursor
	c.mu.Unlock()
}

func (c *sharedShownCache) getUnion(k reusableUnionKey) (reusableUnionEntry, bool) {
	c.mu.RLock()
	u, ok := c.unions[k]
	c.mu.RUnlock()
	return u, ok
}

func (c *sharedShownCache) putUnion(k reusableUnionKey, u reusableUnionEntry) {
	c.mu.Lock()
	if c.unions == nil || len(c.unions) >= maxSharedShownEntries {
		c.unions = make(map[reusableUnionKey]reusableUnionEntry, 8)
	}
	c.unions[k] = u
	c.mu.Unlock()
}

func (c *sharedShownCache) getBgOrder(k bgOrderKey) ([]*models.Mock, bool) {
	c.mu.RLock()
	o, ok := c.bgOrders[k]
	c.mu.RUnlock()
	return o, ok
}

func (c *sharedShownCache) putBgOrder(k bgOrderKey, ordered []*models.Mock) {
	c.mu.Lock()
	if c.bgOrders == nil || len(c.bgOrders) >= maxSharedShownEntries {
		c.bgOrders = make(map[bgOrderKey][]*models.Mock, 8)
	}
	c.bgOrders[k] = ordered
	c.mu.Unlock()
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

// sharesRestBase is sharesRest excluding v.sourcesReplaced (the part shared
// identically across views with the same sharedShownKey).
func (v *exactView) sharesRestBase(mk *models.Mock) bool {
	if v.isWorker(mk.Name) {
		return true
	}
	if v.test != "" && v.startupOwned(mk.Name) {
		return false
	}
	if v.test != "" {
		return v.declaredInPool(mk) || v.bg.inPool(mk.Name) && !mk.IsAsync()
	}
	if _, ok := v.pool[mk.Name]; ok {
		return true
	}
	return v.bg.inPool(mk.Name) && !mk.IsAsync()
}

func (v *exactView) excludesFromBase(p *keyPart) bool {
	for name := range v.index {
		if len(p.byName[name]) > 0 {
			return true
		}
	}
	for name := range v.sourcesReplaced {
		if len(p.byName[name]) > 0 {
			return true
		}
	}
	return false
}

func (v *exactView) sharedKey(db *TreeDb, ix *integrations.MockIndex, key string, gen uint64) sharedShownKey {
	var startup *backgroundInstall
	if v.bgInstallPtr != nil {
		startup = v.bgInstallPtr.Load().at(v.installed.Epoch)
	}
	var ps *poolSlice
	if v.test == "" {
		ps = v.poolSlice
	}
	return sharedShownKey{
		tree:      db,
		ix:        ix,
		key:       key,
		gen:       gen,
		inTest:    v.test != "",
		worker:    v.workerPtr,
		bg:        v.bg,
		startup:   startup,
		declared:  v.declared,
		poolSlice: ps,
	}
}

func (v *exactView) buildExtraEntries(p *keyPart, keep func(*models.Mock) bool) []keyedEntry {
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
	if looks := len(v.worker) + len(pool) + len(bgPool) + len(declared); looks < len(p.rest) {
		keyedExamined.Add(uint64(looks))
		var pos []int
		for name := range v.worker {
			pos = append(pos, p.byName[name]...)
		}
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
			if e := p.rest[i]; keep(e.mk) {
				extra = append(extra, e)
			}
		}
	} else {
		keyedExamined.Add(uint64(len(p.rest)))
		for _, e := range p.rest {
			if keep(e.mk) {
				extra = append(extra, e)
			}
		}
	}
	return extra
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
	if s := v.shown[at]; s != nil && s.gen == gen {
		extra := s.extra
		v.shownMu.Unlock()
		return extra
	}
	v.shownMu.Unlock()

	if v.sharedShown != nil && (v.test != "" || v.poolSlice != nil || len(v.pool) == 0) {
		sk := v.sharedKey(db, ix, key, gen)
		base := v.sharedShown.getEntry(sk)
		if base == nil {
			baseExtra := v.buildExtraEntries(p, v.sharesRestBase)
			base = v.sharedShown.putEntry(sk, baseExtra)
		}
		var extra []keyedEntry
		var baseRef *sharedShownEntry
		if !v.excludesFromBase(p) {
			extra = base.extra
			baseRef = base
		} else {
			extra = make([]keyedEntry, 0, len(base.extra))
			for _, e := range base.extra {
				if !v.holds(e.mk.Name) {
					if _, gone := v.sourcesReplaced[e.mk.Name]; !gone {
						extra = append(extra, e)
					}
				}
			}
		}
		v.shownMu.Lock()
		if v.shown == nil {
			v.shown = map[shownAt]*shownExtra{}
		}
		if cur := v.shown[at]; cur != nil && cur.gen == gen {
			extra = cur.extra
		} else {
			v.shown[at] = &shownExtra{gen: gen, extra: extra, base: baseRef}
		}
		v.shownMu.Unlock()
		return extra
	}

	v.shownMu.Lock()
	defer v.shownMu.Unlock()
	if s := v.shown[at]; s != nil && s.gen == gen {
		return s.extra
	}
	extra := v.buildExtraEntries(p, v.showsStaticRest)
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
	p := db.rlockPart(kindIndex, key)
	extra := v.extraLocked(db, kindIndex, key, p, db.gen)
	at := shownAt{db, kindIndex, key}
	v.shownMu.Lock()
	se := v.shown[at]
	var out []*models.Mock
	var baseRef *sharedShownEntry
	if se != nil && se.gen == db.gen {
		baseRef = se.base
		if se.merged != nil && se.mergedDelGen == db.delGen {
			out = se.merged
		}
	}
	v.shownMu.Unlock()
	if out == nil && baseRef != nil && v.sharedShown != nil {
		if cached, hc := v.sharedShown.getMerged(baseRef, db.delGen); cached != nil {
			out = cached
			v.shownMu.Lock()
			if cur := v.shown[at]; cur != nil && cur.gen == db.gen {
				cur.merged = out
				cur.mergedDelGen = db.delGen
				cur.hasCursor = hc
				v.reusableUnion = nil
			}
			v.shownMu.Unlock()
		}
	}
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
		if baseRef != nil && v.sharedShown != nil {
			v.sharedShown.setMerged(baseRef, db.delGen, out, hasCursor)
		}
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
