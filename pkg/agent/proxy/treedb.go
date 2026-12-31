package proxy

// treeDb is a simple wrapper around redblacktree to provide thread safety
// Here it is used to handle the mocks.

import (
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emirpasic/gods/trees/redblacktree"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

// customComparator is a custom comparator function for the tree db
var customComparator = func(a, b interface{}) int {
	aStruct := a.(models.TestModeInfo)
	bStruct := b.(models.TestModeInfo)
	if aStruct.SortOrder < bStruct.SortOrder {
		return -1
	} else if aStruct.SortOrder > bStruct.SortOrder {
		return 1
	}
	if aStruct.ID < bStruct.ID {
		return -1
	} else if aStruct.ID > bStruct.ID {
		return 1
	}
	return 0
}

type TreeDb struct {
	rbt     *redblacktree.Tree
	idIndex map[int]models.TestModeInfo // O(1) lookup by ID
	mu      sync.RWMutex                // RWMutex: many reads, few writes
	// win indexes the tree's entries by recorded request time once a
	// windowed lookup has asked for it. Built, read and dropped under mu; see
	// windowIndex.
	win *windowIndex
	// keyed holds a keyIndex per integrations.MockIndex a lookup has used.
	// Built, read and dropped under mu.
	keyed map[*integrations.MockIndex]*keyIndex
	// gen is the tree's generation, moved by every change that stores a
	// value under a key (storedLocked); parts is, at gen, the split of each
	// key index's lists an exact view's keyed walk reads (keyParts). gen,
	// parts, trackByName, hasDeletes, byName, and byNameDup are guarded by
	// mu (bootBuilt and held below document their own publication rules).
	gen               uint64
	structGen         uint64
	swapGen           uint64
	swapLog           []treeSwapRec
	parts             map[*integrations.MockIndex]*keyParts
	sharedShown       map[treeShownKey]*treeShownEntry
	sharedShownDelGen uint64
	lastSharedWorker  *reachedWorker
	prevSharedWorker  *reachedWorker
	// trackByName opts this tree into incremental O(1) lookup by mock name
	// via byName (with lazy byNameDup for duplicate names). Auxiliary per-kind
	// and connection trees stay unindexed; tier root trees enable it once
	// exact serving or post-learn outsideState is armed.
	trackByName bool
	// hasDeletes records whether any key has been removed from rbt or idIndex
	// since the tree was created or cleared by deleteAll. Every mutator that
	// removes from rbt or idIndex must set hasDeletes = true; only deleteAll
	// resets it to false. When !hasDeletes, insert skips the overwrite Get if
	// key.ID is absent from idIndex.
	hasDeletes bool
	// delGen increments on every rbt removal or clear under mu so exactView's
	// cached shownOf slice stays valid across reads until a deletion occurs.
	// modGen mirrors every rbt store, swap, removal, or clear atomically so
	// lock-free readers (exactView.sessionCache) can validate tree freshness.
	delGen           uint64
	modGen           atomic.Uint64
	byName           map[string]keyedEntry
	byNameDup        map[string][]keyedEntry
	maxPerTestReqTS  time.Time
	bootCache        map[treeBootKey][]*models.Mock
	bootCacheDelGen  uint64
	bootHasExempt    bool
	bootOrderBroken  bool
	bootHasLast      bool
	bootLastKey      models.TestModeInfo
	bootLastReqTS    time.Time
	bootMetaRulesGen uint64
	tdCacheMu        sync.Mutex
	tdCache          map[treeTeardownKey]*treeTeardownCache
	// bootBuilt marks a startup tier a staging built before the set's first
	// test fired: what it serves is consumed as the app starts
	// (MockManager.carryTaken). Set before the tree is published, read-only
	// after.
	bootBuilt bool
	// held is what a startup tier stores but does not serve without exact
	// serving (MockManager.bootPlaced): a call placed at its answer and
	// answered in a test. Every read of the staged set finds it, and exact
	// serving shows it where its view places it. Nil for every other tree.
	// Set before the tree is published; a swap (swapValue) replaces the set
	// with one that holds the new copy too.
	held atomic.Pointer[map[*models.Mock]struct{}]
	// hasVars records whether any mock inserted into this tree declares
	// Spec.Variables; cleared only by deleteAll.
	hasVars atomic.Bool
}

func (db *TreeDb) noteVars(obj interface{}) {
	if mk, ok := obj.(*models.Mock); ok && mk != nil && len(mk.Spec.Variables) > 0 {
		db.hasVars.Store(true)
	}
}

func (db *TreeDb) hasVariables() bool {
	return db != nil && db.hasVars.Load()
}

// hold sets what the tree stores but does not serve without exact serving
// (held). Called before the tree is published.
func (db *TreeDb) hold(set map[*models.Mock]struct{}) {
	db.held.Store(&set)
}

// serves reports whether the tree serves mk without exact serving: every mock
// it stores but the held ones (held).
func (db *TreeDb) serves(mk *models.Mock) bool {
	h := db.held.Load()
	if h == nil {
		return true
	}
	_, held := (*h)[mk]
	return !held
}

// hasDuplicateNames reports whether this tree currently stores more than one
// mock under the same name.
func (db *TreeDb) hasDuplicateNames() bool {
	if db == nil {
		return false
	}
	db.mu.RLock()
	dup := len(db.byNameDup) > 0
	db.mu.RUnlock()
	return dup
}

func NewTreeDb(comparator func(a, b interface{}) int) *TreeDb {
	return newTreeDbIndexed(comparator, 0)
}

// newTreeDbIndexed constructs a TreeDb that incrementally maintains its
// O(1) byName index on every mutation, presizing idIndex and byName when
// capHint > 0 to avoid map growth during bulk staging builds.
func newTreeDbIndexed(comparator func(a, b interface{}) int, capHint int) *TreeDb {
	if capHint < 0 {
		capHint = 0
	}
	return &TreeDb{
		rbt:         redblacktree.NewWith(comparator),
		idIndex:     make(map[int]models.TestModeInfo, capHint),
		trackByName: true,
		byName:      make(map[string]keyedEntry, capHint),
	}
}

// newTreeDbUnindexed constructs a TreeDb without a byName index. Used for
// per-kind and per-connection auxiliary trees that are never looked up by
// mock name, and for tier root trees before exact serving or post-learn
// outsideState is armed, keeping staging heap and insert cost off those paths.
func newTreeDbUnindexed(comparator func(a, b interface{}) int) *TreeDb {
	return newTreeDbUnindexedWithCap(comparator, 0)
}

// newTreeDbUnindexedWithCap constructs an unindexed TreeDb whose idIndex is
// presized for capHint entries to avoid map growth during bulk staging builds.
func newTreeDbUnindexedWithCap(comparator func(a, b interface{}) int, capHint int) *TreeDb {
	if capHint < 0 {
		capHint = 0
	}
	return &TreeDb{
		rbt:     redblacktree.NewWith(comparator),
		idIndex: make(map[int]models.TestModeInfo, capHint),
	}
}

// enableNameIndex upgrades an unindexed TreeDb in place so findByName answers
// in O(1) under RLock and every subsequent mutation keeps byName/byNameDup in
// step. No-op when name indexing is already enabled.
func (db *TreeDb) enableNameIndex() {
	if db == nil {
		return
	}
	db.mu.Lock()
	if db.trackByName {
		db.mu.Unlock()
		return
	}
	db.trackByName = true
	db.byName = make(map[string]keyedEntry, db.rbt.Size())
	db.byNameDup = nil
	it := db.rbt.Iterator()
	for it.Next() {
		db.byNameAddLocked(it.Key(), it.Value())
	}
	db.mu.Unlock()
}

// notePerTestTSLocked tracks the latest ReqTimestampMock among
// LifetimePerTest entries stored in db so between-tests teardown checks can
// return nil in O(1) when no entry falls after the teardown bound.
func (db *TreeDb) notePerTestTSLocked(obj interface{}) {
	mk, ok := obj.(*models.Mock)
	if !ok || mk == nil || mk.TestModeInfo.Lifetime != models.LifetimePerTest {
		return
	}
	if mk.Spec.ReqTimestampMock.After(db.maxPerTestReqTS) {
		db.maxPerTestReqTS = mk.Spec.ReqTimestampMock
	}
}

// noteBootMetaLocked tracks whether db's entries remain strictly monotonic by
// ReqTimestampMock in tree order and free of app-start exemptions so the
// first app-start pool walk can stop at the first later-pause entry.
// Caller holds db.mu for writing.
func (db *TreeDb) noteBootMetaLocked(key interface{}, obj interface{}) {
	mk, ok := obj.(*models.Mock)
	if !ok || mk == nil {
		db.bootHasExempt = true
		db.bootOrderBroken = true
		return
	}
	if !db.bootHasExempt {
		reqT := mk.Spec.ReqTimestampMock
		resT := mk.Spec.ResTimestampMock
		if mk.TestModeInfo.Lifetime != models.LifetimePerTest ||
			mk.IsProtocolPhase() ||
			isAppStartNoDataAck(mk) ||
			(mk.Spec.Fault != nil && mk.Spec.Fault.OpenAtStop) ||
			models.IsStagedAtStaging(mk) ||
			models.IsCarryOver(mk) ||
			reqT.IsZero() ||
			(!resT.IsZero() && resT.Before(reqT)) {
			db.bootHasExempt = true
		}
	}
	if !db.bootOrderBroken {
		info, isInfo := key.(models.TestModeInfo)
		reqT := mk.Spec.ReqTimestampMock
		if !isInfo || reqT.IsZero() {
			db.bootOrderBroken = true
			return
		}
		if db.bootHasLast {
			if db.rbt.Comparator(db.bootLastKey, info) >= 0 || reqT.Before(db.bootLastReqTS) {
				db.bootOrderBroken = true
				return
			}
			if db.bootMetaRulesGen != models.MockRulesGeneration() {
				db.bootHasExempt = true
			}
			db.bootLastKey = info
			db.bootLastReqTS = reqT
			return
		}
		db.bootHasLast = true
		db.bootLastKey = info
		db.bootLastReqTS = reqT
		db.bootMetaRulesGen = models.MockRulesGeneration()
	}
}

// byNameAddLocked incrementally registers (key, obj) in db.byName (and lazy
// byNameDup when two entries share a mock name). Caller holds db.mu for
// writing.
func (db *TreeDb) byNameAddLocked(key, obj interface{}) {
	if !db.trackByName {
		return
	}
	mk, ok := obj.(*models.Mock)
	if !ok || mk == nil || mk.Name == "" {
		return
	}
	if db.byName == nil {
		db.byName = make(map[string]keyedEntry)
	}
	entry := keyedEntry{key: key, mk: mk}
	if _, exists := db.byName[mk.Name]; !exists {
		db.byName[mk.Name] = entry
		return
	}
	if db.byNameDup == nil {
		db.byNameDup = make(map[string][]keyedEntry)
	}
	db.byNameDup[mk.Name] = append(db.byNameDup[mk.Name], entry)
}

// byNameRemoveLocked incrementally removes obj from db.byName / byNameDup,
// promoting a duplicate-name entry if one remains. Caller holds db.mu for
// writing.
func (db *TreeDb) byNameRemoveLocked(obj interface{}) {
	if !db.trackByName || db.byName == nil {
		return
	}
	mk, ok := obj.(*models.Mock)
	if !ok || mk == nil || mk.Name == "" {
		return
	}
	if db.byName[mk.Name].mk == mk {
		if dups := db.byNameDup[mk.Name]; len(dups) > 0 {
			db.byName[mk.Name] = dups[0]
			dups[0] = keyedEntry{}
			if len(dups) == 1 {
				delete(db.byNameDup, mk.Name)
			} else {
				db.byNameDup[mk.Name] = dups[1:]
			}
		} else {
			delete(db.byName, mk.Name)
		}
		return
	}
	if dups := db.byNameDup[mk.Name]; len(dups) > 0 {
		for i, d := range dups {
			if d.mk == mk {
				copy(dups[i:], dups[i+1:])
				dups[len(dups)-1] = keyedEntry{}
				dups = dups[:len(dups)-1]
				if len(dups) == 0 {
					delete(db.byNameDup, mk.Name)
				} else {
					db.byNameDup[mk.Name] = dups
				}
				return
			}
		}
	}
}

func (db *TreeDb) insert(key interface{}, obj interface{}) {
	db.mu.Lock()
	db.win = nil   // an entry the window index does not know
	db.keyed = nil // nor do the key indexes
	db.storedStructLocked()
	info, isInfo := key.(models.TestModeInfo)
	if db.trackByName {
		// On a tree with no prior deletes, every resident TestModeInfo key's
		// ID is present in db.idIndex. Skipping db.rbt.Get when info.ID is
		// absent avoids an extra O(log N) lookup on every fresh-tree insert.
		needGet := db.hasDeletes || !isInfo
		if !needGet {
			_, needGet = db.idIndex[info.ID]
		}
		if needGet {
			if prev, exists := db.rbt.Get(key); exists {
				db.byNameRemoveLocked(prev)
			}
		}
	}
	db.rbt.Put(key, obj)
	db.byNameAddLocked(key, obj)
	db.notePerTestTSLocked(obj)
	db.noteVars(obj)
	db.noteBootMetaLocked(key, obj)
	// Update ID index
	if isInfo {
		db.idIndex[info.ID] = info
	}
	db.mu.Unlock()
}

type treeBatchEntry struct {
	key models.TestModeInfo
	mk  *models.Mock
}

// insertBatchIncremental inserts entries into the tree while incrementally
// updating db.win and db.keyed without dropping or rebuilding them.
// db.storedLocked() runs once for the whole batch so exactView.shown sees the
// newly admitted mocks.
func (db *TreeDb) insertBatchIncremental(entries []treeBatchEntry) {
	if len(entries) == 0 {
		return
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	var winDrops []windowBatchItem
	var winAdds []windowBatchItem
	for _, e := range entries {
		if prev, exists := db.rbt.Get(e.key); exists {
			db.byNameRemoveLocked(prev)
			if prevMk, ok := prev.(*models.Mock); ok && prevMk != nil {
				if db.win != nil && !db.win.walk {
					winDrops = append(winDrops, windowBatchItem{id: e.key.ID, t: prevMk.Spec.ReqTimestampMock})
				}
				for ix, ki := range db.keyed {
					ki.remove(db, ix, e.key, prevMk)
				}
			}
		} else if prevIDKey, hadID := db.idIndex[e.key.ID]; hadID && prevIDKey != e.key {
			// Two distinct tree keys sharing an ID cannot be resolved through idIndex.
			db.win = nil
		}
		db.rbt.Put(e.key, e.mk)
		db.byNameAddLocked(e.key, e.mk)
		db.notePerTestTSLocked(e.mk)
		db.noteVars(e.mk)
		db.noteBootMetaLocked(e.key, e.mk)
		db.idIndex[e.key.ID] = e.key
		if e.mk != nil {
			if db.win != nil && !db.win.walk {
				winAdds = append(winAdds, windowBatchItem{id: e.key.ID, t: e.mk.Spec.ReqTimestampMock})
			}
			for ix, ki := range db.keyed {
				ki.insert(db, ix, e.key, e.mk)
			}
		}
	}
	if db.win != nil && !db.win.walk {
		if len(winDrops) > 0 {
			db.win.removeBatch(winDrops)
		}
		if len(winAdds) > 0 {
			db.win.insertBatch(winAdds)
		}
	}
	db.storedStructLocked()
}

// removeBatchIncremental removes entries by their TestModeInfo key (falling
// back to db.idIndex[k.ID] if the mock was re-stamped to a higher SortOrder
// while resident) and incrementally updates db.win and db.keyed without
// dropping or rebuilding them. Clears db.parts once so evicted mock
// pointers are immediately eligible for GC.
func (db *TreeDb) removeBatchIncremental(keys []models.TestModeInfo) int {
	if len(keys) == 0 {
		return 0
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	removed := 0
	var winDrops []windowBatchItem
	for _, k := range keys {
		cur, found := db.rbt.Get(k)
		if !found {
			if idKey, ok := db.idIndex[k.ID]; ok {
				k = idKey
				cur, found = db.rbt.Get(k)
			}
		}
		if !found {
			continue
		}
		db.rbt.Remove(k)
		db.hasDeletes = true
		db.delGen++
		db.modGen.Add(1)
		db.byNameRemoveLocked(cur)
		delete(db.idIndex, k.ID)
		if mk, ok := cur.(*models.Mock); ok && mk != nil {
			if db.win != nil && !db.win.walk {
				winDrops = append(winDrops, windowBatchItem{id: k.ID, t: mk.Spec.ReqTimestampMock})
			}
			for ix, ki := range db.keyed {
				ki.remove(db, ix, k, mk)
			}
		}
		removed++
	}
	if db.win != nil && !db.win.walk && len(winDrops) > 0 {
		db.win.removeBatch(winDrops)
	}
	if removed > 0 {
		db.storedStructLocked()
	}
	return removed
}

// getByKeyOrID looks up an entry by its TestModeInfo key, falling back to
// idIndex[key.ID] if its SortOrder was updated.
func (db *TreeDb) getByKeyOrID(key models.TestModeInfo) (interface{}, bool) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	if v, ok := db.rbt.Get(key); ok {
		return v, true
	}
	if idKey, ok := db.idIndex[key.ID]; ok {
		return db.rbt.Get(idKey)
	}
	return nil, false
}

// findByKeyOrID is the O(log N) zero-allocation fast path for finding a live
// mock with Name == want.Name when want carries this tree's TestModeInfo key
// or ID.
func (db *TreeDb) findByKeyOrID(want *models.Mock) *models.Mock {
	if db == nil || want == nil || want.Name == "" {
		return nil
	}
	db.mu.RLock()
	defer db.mu.RUnlock()
	if v, ok := db.rbt.Get(want.TestModeInfo); ok {
		if mk, ok := v.(*models.Mock); ok && mk != nil && mk.Name == want.Name {
			return mk
		}
	}
	if idKey, ok := db.idIndex[want.TestModeInfo.ID]; ok {
		if v, ok := db.rbt.Get(idKey); ok {
			if mk, ok := v.(*models.Mock); ok && mk != nil && mk.Name == want.Name {
				return mk
			}
		}
	}
	return nil
}

// findByName returns a live *models.Mock in db with Name == name in O(1) under
// the read lock using the incrementally maintained byName index.
func (db *TreeDb) findByName(name string) *models.Mock {
	if db == nil || name == "" {
		return nil
	}
	db.mu.RLock()
	mk := db.byName[name].mk
	db.mu.RUnlock()
	return mk
}

// findByNameAndKind returns a live *models.Mock in db matching (name, kind)
// and whether db's incremental name index was enabled, under a single RLock.
// It inspects both byName and byNameDup so duplicate mock names with distinct
// kinds never silently miss, and avoids split-lock races with enableNameIndex.
func (db *TreeDb) findByNameAndKind(name string, kind models.Kind) (*models.Mock, bool) {
	if db == nil || name == "" {
		return nil, false
	}
	db.mu.RLock()
	defer db.mu.RUnlock()
	if !db.trackByName {
		return nil, false
	}
	if mk := db.byName[name].mk; mk != nil && (kind == "" || mk.Kind == kind) {
		return mk, true
	}
	for _, dup := range db.byNameDup[name] {
		if dup.mk != nil && (kind == "" || dup.mk.Kind == kind) {
			return dup.mk, true
		}
	}
	return nil, true
}

// findNamesAndKind resolves a batch of mock names against (name, kind) under a
// single RLock, returning all matched (treeKey, *models.Mock) entries (using
// the earliest tree-key match when duplicate names exist in db), the unresolved
// names (reusing pending's backing array), the number of name probes performed,
// and whether db's incremental name index was enabled.
func (db *TreeDb) findNamesAndKind(pending []string, kind models.Kind) (found []treeBatchEntry, remaining []string, lookups int64, okIdx bool) {
	if db == nil || len(pending) == 0 {
		return nil, pending, 0, true
	}
	db.mu.RLock()
	defer db.mu.RUnlock()
	if !db.trackByName {
		return nil, pending, 0, false
	}
	if len(db.byName) == 0 {
		return nil, pending, 0, true
	}
	keyOf := func(e keyedEntry) models.TestModeInfo {
		if k, ok := e.key.(models.TestModeInfo); ok {
			return k
		}
		if e.mk != nil {
			return e.mk.TestModeInfo
		}
		return models.TestModeInfo{}
	}
	nextPending := pending[:0]
	for _, name := range pending {
		lookups++
		var best *models.Mock
		var bestKey models.TestModeInfo
		if e, exists := db.byName[name]; exists && e.mk != nil && (kind == "" || e.mk.Kind == kind) {
			best = e.mk
			bestKey = keyOf(e)
		}
		for _, dup := range db.byNameDup[name] {
			if dup.mk == nil || (kind != "" && dup.mk.Kind != kind) {
				continue
			}
			dk := keyOf(dup)
			if best == nil || customComparator(dk, bestKey) < 0 {
				best = dup.mk
				bestKey = dk
			}
		}
		if best != nil {
			found = append(found, treeBatchEntry{key: bestKey, mk: best})
		} else {
			nextPending = append(nextPending, name)
		}
	}
	return found, nextPending, lookups, true
}

// snapshotKeyedEntries returns all live (TestModeInfo, *models.Mock) pairs in
// strict tree order for two-pointer merge walks with off-heap entries.
func (db *TreeDb) snapshotKeyedEntries() []treeBatchEntry {
	if db == nil {
		return nil
	}
	db.mu.RLock()
	defer db.mu.RUnlock()
	out := make([]treeBatchEntry, 0, db.rbt.Size())
	it := db.rbt.Iterator()
	for it.Next() {
		key, ok1 := it.Key().(models.TestModeInfo)
		mk, ok2 := it.Value().(*models.Mock)
		if ok1 && ok2 && mk != nil {
			out = append(out, treeBatchEntry{key: key, mk: mk})
		}
	}
	return out
}

// sameMock reports whether the entry stored in a tree is the mock the caller
// means.
//
// Every tree is keyed by models.TestModeInfo, and that key is TIER-LOCAL:
// SortOrder and ID are stamped from zero as each tier builds its own tree, on
// the fresh copies the agent supplies per call, and customComparator orders on
// those two fields alone. So (SortOrder:1, ID:0) addresses "the first entry of
// whichever tree you asked", not one particular mock — and a mock taken from
// one tier can address a DIFFERENT mock in another. Callers do exactly that:
// mongo v2 tries the filtered door before the startup one, and HTTP and MySQL
// match against the startup-union pool and then consume through the filtered
// and unfiltered doors.
//
// Identity is Name plus Kind plus the recorded request timestamp rather than
// Name alone: names are not enforced unique by the manager, and a name-only
// check silently reverts to the collision when two mocks share one. When the
// caller carries no identity at all (an unnamed, kind-less, timestamp-less
// mock) the check abstains, preserving the historical delete-by-key behaviour
// rather than refusing a delete the caller may depend on.
func sameMock(stored interface{}, want models.Mock) bool {
	if want.Name == "" && want.Kind == "" && want.Spec.ReqTimestampMock.IsZero() {
		return true // nothing to compare against; abstain
	}
	mk, ok := stored.(*models.Mock)
	if !ok || mk == nil {
		return true // not a mock value; leave the old behaviour alone
	}
	if mk.Name != want.Name {
		return false
	}
	if mk.Kind != want.Kind {
		return false
	}
	return mk.Spec.ReqTimestampMock.Equal(want.Spec.ReqTimestampMock)
}

func (db *TreeDb) delete(key interface{}) bool {
	db.mu.Lock()
	defer db.mu.Unlock()
	v, found := db.rbt.Get(key)
	if !found {
		return false
	}
	db.rbt.Remove(key)
	db.hasDeletes = true
	db.delGen++
	db.modGen.Add(1)
	db.byNameRemoveLocked(v)
	// Remove from ID index
	if info, ok := key.(models.TestModeInfo); ok {
		delete(db.idIndex, info.ID)
	}
	return true
}

// holds reports whether the entry at key is the mock want names (sameMock).
func (db *TreeDb) holds(key models.TestModeInfo, want *models.Mock) bool {
	if want == nil {
		return false
	}
	db.mu.RLock()
	defer db.mu.RUnlock()
	v, found := db.rbt.Get(key)
	return found && sameMock(v, *want)
}

// deleteMock removes the entry at key only when it is the mock the caller
// means. See sameMock for why the key alone is not enough.
func (db *TreeDb) deleteMock(key interface{}, want models.Mock) bool {
	ok, _ := db.deleteMockReturning(key, want)
	return ok
}

// deleteMockReturning is deleteMock, also returning the mock it removed.
func (db *TreeDb) deleteMockReturning(key interface{}, want models.Mock) (bool, *models.Mock) {
	db.mu.Lock()
	defer db.mu.Unlock()
	v, found := db.rbt.Get(key)
	if !found {
		return false, nil
	}
	if !sameMock(v, want) {
		return false, nil
	}
	db.rbt.Remove(key)
	db.hasDeletes = true
	db.delGen++
	db.modGen.Add(1)
	db.byNameRemoveLocked(v)
	if info, ok := key.(models.TestModeInfo); ok {
		delete(db.idIndex, info.ID)
	}
	removed, _ := v.(*models.Mock)
	return true, removed
}

// deleteByName removes the first entry whose mock Name equals name. Used when
// consuming a mock captured from an earlier staging whose tier-local ID may
// differ in the current staging's tree.
func (db *TreeDb) deleteByName(name string) bool {
	if db == nil || name == "" {
		return false
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	it := db.rbt.Iterator()
	for it.Next() {
		mk, ok := it.Value().(*models.Mock)
		if !ok || mk == nil || mk.Name != name {
			continue
		}
		key := it.Key()
		db.rbt.Remove(key)
		db.hasDeletes = true
		db.delGen++
		db.modGen.Add(1)
		db.byNameRemoveLocked(mk)
		if info, ok := key.(models.TestModeInfo); ok {
			delete(db.idIndex, info.ID)
		}
		return true
	}
	return false
}

// swapValue stores newObj under key in place of old, when the tree holds old
// itself there (by pointer). The key does not change, so the window index stays
// right whenever newObj keeps old's request time, and each key index swaps the
// entry in place (or is dropped, when newObj files under other keys). It
// reports whether it swapped.
func (db *TreeDb) swapValue(key models.TestModeInfo, old, newObj *models.Mock) bool {
	db.mu.Lock()
	defer db.mu.Unlock()
	cur, found := db.rbt.Get(key)
	if !found || cur != old {
		return false
	}
	db.dropWindowUnlessFiled(key.ID, key.ID, newObj)
	for ix, ki := range db.keyed {
		if !ki.swapInPlace(db, ix, key, old, newObj) {
			delete(db.keyed, ix)
		}
	}
	db.storedLocked()
	db.recordSwapLocked(key, old, newObj)
	db.byNameRemoveLocked(old)
	db.rbt.Put(key, newObj)
	db.byNameAddLocked(key, newObj)
	db.notePerTestTSLocked(newObj)
	db.noteVars(newObj)
	db.bootHasExempt = true
	db.bootOrderBroken = true
	// A held mock's copy is held too. The old one stays held: a walk that
	// read it before the swap may still ask.
	if h := db.held.Load(); h != nil {
		if _, was := (*h)[old]; was {
			next := make(map[*models.Mock]struct{}, len(*h)+1)
			for mk := range *h {
				next[mk] = struct{}{}
			}
			next[newObj] = struct{}{}
			db.held.Store(&next)
		}
	}
	return true
}

// removeValue removes the entry under key when the tree holds old itself there
// (by pointer). It reports whether it removed.
func (db *TreeDb) removeValue(key models.TestModeInfo, old *models.Mock) bool {
	db.mu.Lock()
	defer db.mu.Unlock()
	cur, found := db.rbt.Get(key)
	if !found || cur != old {
		return false
	}
	db.rbt.Remove(key)
	db.hasDeletes = true
	db.delGen++
	db.modGen.Add(1)
	db.byNameRemoveLocked(cur)
	delete(db.idIndex, key.ID)
	return true
}

func (db *TreeDb) update(oldKey interface{}, newKey interface{}, newObj interface{}, want models.Mock) bool {
	ok, _ := db.updateReplacing(oldKey, newKey, newObj, want)
	return ok
}

// hasSame reports whether oldKey (or its idIndex entry) currently points to a
// mock matching want in this tree, without mutating the tree.
func (db *TreeDb) hasSame(oldKey models.TestModeInfo, want models.Mock) bool {
	db.mu.RLock()
	defer db.mu.RUnlock()
	if cur, found := db.rbt.Get(oldKey); found && sameMock(cur, want) {
		return true
	}
	if currentKey, exists := db.idIndex[oldKey.ID]; exists {
		if cur, found := db.rbt.Get(currentKey); found && sameMock(cur, want) {
			return true
		}
	}
	return false
}

// updateReplacing is update, also returning the mock the update replaced: the
// one the tree held, which is not always the caller's (the ID-index fallback
// finds the caller's recording under a newer copy).
func (db *TreeDb) updateReplacing(oldKey interface{}, newKey interface{}, newObj interface{}, want models.Mock) (bool, *models.Mock) {
	ok, replaced, _ := db.updateReplacingWithKey(oldKey, newKey, newObj, want)
	return ok, replaced
}

// updateReplacingWithKey is updateReplacing, also returning the TestModeInfo
// key under which the replaced mock was stored prior to the update.
func (db *TreeDb) updateReplacingWithKey(oldKey interface{}, newKey interface{}, newObj interface{}, want models.Mock) (bool, *models.Mock, models.TestModeInfo) {
	db.mu.Lock()
	defer db.mu.Unlock()

	oldInfo, okOld := oldKey.(models.TestModeInfo)
	newInfo, okNew := newKey.(models.TestModeInfo)

	// First try exact match
	cur, found := db.rbt.Get(oldKey)
	if found && !sameMock(cur, want) {
		// The key resolves, but to a different tier's mock. Fall through to
		// the ID index rather than rewriting it; that path is guarded too, so
		// a genuine cross-tier call ends up a no-op instead of a corruption.
		found = false
	}
	if found {
		db.dropWindowUnlessFiled(oldInfo.ID, newInfo.ID, newObj)
		db.followKeyedLocked(oldKey, newKey, cur, newObj)
		db.storedStructLocked()
		db.rbt.Remove(oldKey)
		db.hasDeletes = true
		db.delGen++
		db.modGen.Add(1)
		db.byNameRemoveLocked(cur)
		if db.trackByName {
			if prev, overwrote := db.rbt.Get(newKey); overwrote {
				db.byNameRemoveLocked(prev)
			}
		}
		db.rbt.Put(newKey, newObj)
		db.byNameAddLocked(newKey, newObj)
		db.notePerTestTSLocked(newObj)
		db.noteVars(newObj)
		db.bootHasExempt = true
		db.bootOrderBroken = true
		// Update ID index
		if okOld {
			delete(db.idIndex, oldInfo.ID)
		}
		if okNew {
			db.idIndex[newInfo.ID] = newInfo
		}
		replaced, _ := cur.(*models.Mock)
		return true, replaced, oldInfo
	}

	// If exact match fails, use ID index for O(1) lookup
	if !okOld {
		return false, nil, models.TestModeInfo{}
	}

	currentKey, exists := db.idIndex[oldInfo.ID]
	if !exists {
		return false, nil, models.TestModeInfo{}
	}

	// The ID index is keyed on ID ALONE, and ID is stamped from zero per tier,
	// so idIndex[0] exists in every tree. Without an identity check this
	// fallback fires on any exact-match miss and rewrites whatever sits at that
	// ID in THIS tree — which for a mock that belongs to another tier is a
	// session mock reused by every test in the set, replaced by a foreign mock
	// at a fresh key where it is then served for the rest of the run. That is
	// how an exact-match miss turns into silent cross-tier corruption.
	// Refuse unless the entry the index points at is demonstrably the caller's
	// mock. A missing entry means a dangling index, and falling through would
	// Remove a no-op and then blindly INSERT the caller's mock into this tree —
	// injecting a foreign tier's mock rather than merely rewriting one.
	cur, curFound := db.rbt.Get(currentKey)
	if !curFound || !sameMock(cur, want) {
		return false, nil, models.TestModeInfo{}
	}

	// Found by ID, update it
	db.dropWindowUnlessFiled(currentKey.ID, newInfo.ID, newObj)
	db.followKeyedLocked(currentKey, newKey, cur, newObj)
	db.storedStructLocked()
	db.rbt.Remove(currentKey)
	db.hasDeletes = true
	db.delGen++
	db.modGen.Add(1)
	db.byNameRemoveLocked(cur)
	if db.trackByName {
		if prev, overwrote := db.rbt.Get(newKey); overwrote {
			db.byNameRemoveLocked(prev)
		}
	}
	db.rbt.Put(newKey, newObj)
	db.byNameAddLocked(newKey, newObj)
	db.notePerTestTSLocked(newObj)
	db.noteVars(newObj)
	db.bootHasExempt = true
	db.bootOrderBroken = true
	delete(db.idIndex, oldInfo.ID)
	if okNew {
		db.idIndex[newInfo.ID] = newInfo
	}
	replaced, _ := cur.(*models.Mock)
	return true, replaced, currentKey
}

func (db *TreeDb) deleteAll() {
	db.mu.Lock()
	db.rbt.Clear()
	db.idIndex = make(map[int]models.TestModeInfo) // Reset ID index
	db.hasDeletes = false
	db.hasVars.Store(false)
	db.delGen++
	db.modGen.Add(1)
	if db.trackByName {
		db.byName = make(map[string]keyedEntry)
	} else {
		db.byName = nil
	}
	db.byNameDup = nil
	db.maxPerTestReqTS = time.Time{}
	db.bootCache = nil
	db.bootHasExempt = false
	db.bootOrderBroken = false
	db.bootHasLast = false
	db.bootLastKey = models.TestModeInfo{}
	db.bootLastReqTS = time.Time{}
	db.bootMetaRulesGen = 0
	db.win = nil
	db.keyed = nil
	db.storedStructLocked()
	db.mu.Unlock()
}

// size returns the number of entries the tree holds.
func (db *TreeDb) size() int {
	if db == nil {
		return 0
	}
	db.mu.RLock()
	defer db.mu.RUnlock()
	if db.rbt == nil {
		return 0
	}
	return db.rbt.Size()
}

// rangeValues iterates without allocating a []interface{} snapshot.
func (db *TreeDb) rangeValues(fn func(v interface{}) bool) {
	if w := rangeValuesWatch.Load(); w != nil {
		(*w)(db)
	}
	db.mu.RLock()
	it := db.rbt.Iterator()
	for it.Next() {
		if !fn(it.Value()) {
			break
		}
	}
	db.mu.RUnlock()
}

// rangeValuesWatch, set only by this package's rows, is told of each walk of
// a tree's values (rangeValues): what a row counts the walks of one tree by.
var rangeValuesWatch atomic.Pointer[func(*TreeDb)]

// dropWindowUnlessFiled drops the window index unless it stays right once
// newObj is stored under newID in place of the entry under oldID: the ID does
// not change, and the index files it under newObj's request time. db.mu must
// be held for writing.
func (db *TreeDb) dropWindowUnlessFiled(oldID, newID int, newObj interface{}) {
	if db.win == nil || db.win.walk {
		return // a walk-only index holds nothing an update can make wrong
	}
	n, ok := newObj.(*models.Mock)
	if oldID != newID || !ok || n == nil || !db.win.files(newID, n.Spec.ReqTimestampMock) {
		db.win = nil
	}
}

// valuesInWindow returns, in tree order, the mocks the tree holds recorded in
// [start, end] or undated, found through the window index, which the first
// lookup after a staging or a change builds. It holds the tree's lock from
// reading the index to resolving its IDs, so no change can land in between.
func (db *TreeDb) valuesInWindow(start, end time.Time) []*models.Mock {
	db.mu.RLock()
	if db.win == nil {
		db.mu.RUnlock()
		db.mu.Lock()
		if db.win == nil {
			db.win = db.buildWindowIndexLocked()
		}
		hits := db.windowHitsLocked(start, end)
		db.mu.Unlock()
		return db.inTreeOrder(hits)
	}
	hits := db.windowHitsLocked(start, end)
	db.mu.RUnlock()
	return db.inTreeOrder(hits)
}

type windowHit struct {
	key interface{}
	mk  *models.Mock
}

// windowHitsLocked resolves the index's candidates for [start, end] to the
// mocks the tree holds under them and keeps those recorded in the window.
// db.mu must be held, and db.win set.
func (db *TreeDb) windowHitsLocked(start, end time.Time) []windowHit {
	if db.win.walk {
		var hits []windowHit
		it := db.rbt.Iterator()
		for it.Next() {
			if mk, isMock := it.Value().(*models.Mock); isMock && mk != nil && recordedIn(mk, start, end) {
				hits = append(hits, windowHit{it.Key(), mk})
			}
		}
		return hits
	}
	ids := db.win.idsIn(start, end)
	hits := make([]windowHit, 0, len(ids))
	for _, id := range ids {
		key, ok := db.idIndex[id]
		if !ok {
			continue
		}
		v, found := db.rbt.Get(key)
		if !found {
			continue
		}
		if mk, isMock := v.(*models.Mock); isMock && mk != nil && recordedIn(mk, start, end) {
			hits = append(hits, windowHit{key, mk})
		}
	}
	return hits
}

// inTreeOrder sorts hits by the tree's comparator, which never changes, so it
// needs no lock.
func (db *TreeDb) inTreeOrder(hits []windowHit) []*models.Mock {
	cmp := db.rbt.Comparator
	sort.Slice(hits, func(i, j int) bool { return cmp(hits[i].key, hits[j].key) < 0 })
	out := make([]*models.Mock, len(hits))
	for i, h := range hits {
		out[i] = h.mk
	}
	return out
}
