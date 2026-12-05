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
	// key index's lists an exact view's keyed walk reads (keyParts). Both
	// under mu.
	gen   uint64
	parts map[*integrations.MockIndex]*keyParts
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

func NewTreeDb(comparator func(a, b interface{}) int) *TreeDb {
	return &TreeDb{
		rbt:     redblacktree.NewWith(comparator),
		idIndex: make(map[int]models.TestModeInfo),
	}
}

func (db *TreeDb) insert(key interface{}, obj interface{}) {
	db.mu.Lock()
	db.win = nil   // an entry the window index does not know
	db.keyed = nil // nor do the key indexes
	db.storedLocked()
	db.rbt.Put(key, obj)
	// Update ID index
	if info, ok := key.(models.TestModeInfo); ok {
		db.idIndex[info.ID] = info
	}
	db.mu.Unlock()
}

type treeBatchEntry struct {
	key models.TestModeInfo
	mk  *models.Mock
}

// insertBatchIncremental inserts entries into the tree while incrementally
// updating db.win and db.keyed without dropping or rebuilding them (B5).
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
	db.storedLocked()
}

// removeBatchIncremental removes entries by their TestModeInfo key (falling
// back to db.idIndex[k.ID] if the mock was re-stamped to a higher SortOrder
// while resident) and incrementally updates db.win and db.keyed without
// dropping or rebuilding them (B5). Clears db.parts once so evicted mock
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
		db.storedLocked()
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

// snapshotKeyedEntries returns all live (TestModeInfo, *models.Mock) pairs in
// strict tree order for R3-1 two-pointer merge walks with off-heap entries.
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
	_, found := db.rbt.Get(key)
	if !found {
		return false
	}
	db.rbt.Remove(key)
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
	db.rbt.Put(key, newObj)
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
	delete(db.idIndex, key.ID)
	return true
}

func (db *TreeDb) update(oldKey interface{}, newKey interface{}, newObj interface{}, want models.Mock) bool {
	ok, _ := db.updateReplacing(oldKey, newKey, newObj, want)
	return ok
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
		db.storedLocked()
		db.rbt.Remove(oldKey)
		db.rbt.Put(newKey, newObj)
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
	db.storedLocked()
	db.rbt.Remove(currentKey)
	db.rbt.Put(newKey, newObj)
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
	db.win = nil
	db.keyed = nil
	db.storedLocked()
	db.mu.Unlock()
}

// size returns the number of entries the tree holds.
func (db *TreeDb) size() int {
	db.mu.RLock()
	defer db.mu.RUnlock()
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
