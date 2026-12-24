package generic

import (
	"reflect"
	"sort"
	"sync"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// genericExactMatching reports whether strict exact matching is armed for db.
func genericExactMatching(db integrations.MockMemDb) bool {
	return integrations.ExactMatching(db)
}

// genericCallMode freezes the single outside-of-test + exact-matching decision
// for one generic exchange across framing (prefixTracker), matching
// (fuzzyMatch), and mismatch reporting (buildGenericMismatchReport), and
// carries the OutsidePoolRevision-cached snapshot to avoid per-call pool scans.
type genericCallMode struct {
	outside        bool
	useOutsidePool bool
	exact          bool
	outsideSnap    *genericOutsideSnapshot
	outsideCache   *genericOutsideCache
}

type genericOutsideCacheSlot struct{}

// genericOutsideSnapshot is an immutable revision-scoped index over one
// OutsideTestPool(db, models.GENERIC) read. Every slice and hash bucket is
// sorted in ascending recorded order (ReqTimestampMock, SortOrder, Name) so
// lookups never depend on the slice position returned by the store.
type genericOutsideSnapshot struct {
	pool              []*models.Mock
	ahead             []*models.Mock
	filtered          []*models.Mock
	unfiltered        []*models.Mock
	aheadByKey        map[uint64][]*models.Mock
	filteredByKey     map[uint64][]*models.Mock
	unfilteredByKey   map[uint64][]*models.Mock
	unkeyedFiltered   []*models.Mock
	unkeyedUnfiltered []*models.Mock
	seedUsed          []string

	prefixOnce  sync.Once
	prefixSpecs []recordedSpec
}

func (s *genericOutsideSnapshot) getPrefixSpecs() []recordedSpec {
	if s == nil {
		return nil
	}
	s.prefixOnce.Do(func() {
		total := len(s.ahead) + len(s.pool)
		if total == 0 {
			return
		}
		specs := make([]recordedSpec, 0, total)
		for _, m := range s.ahead {
			if sp, ok := buildRecordedSpec(m, false); ok {
				specs = append(specs, sp)
			}
		}
		for _, m := range s.pool {
			if sp, ok := buildRecordedSpec(m, false); ok {
				specs = append(specs, sp)
			}
		}
		s.prefixSpecs = specs
	})
	return s.prefixSpecs
}

type genericOutsideCache struct {
	mu           sync.Mutex
	hasRev       bool
	rev          uint64
	outside      bool
	stagingEpoch uint64
	snap         *genericOutsideSnapshot
	used         map[string]struct{}
	deleted      map[string]struct{}
	builds       int64
}

func (c *genericOutsideCache) isUsed(name string) bool {
	if c == nil || name == "" {
		return false
	}
	c.mu.Lock()
	_, ok := c.used[name]
	c.mu.Unlock()
	return ok
}

func (c *genericOutsideCache) isDeleted(name string) bool {
	if c == nil || name == "" {
		return false
	}
	c.mu.Lock()
	_, ok := c.deleted[name]
	c.mu.Unlock()
	return ok
}

func (c *genericOutsideCache) markUsed(name string) {
	if c == nil || name == "" {
		return
	}
	c.mu.Lock()
	if c.used == nil {
		c.used = make(map[string]struct{})
	}
	c.used[name] = struct{}{}
	c.mu.Unlock()
}

func (c *genericOutsideCache) markDeleted(name string) {
	if c == nil || name == "" {
		return
	}
	c.mu.Lock()
	if c.deleted == nil {
		c.deleted = make(map[string]struct{})
	}
	c.deleted[name] = struct{}{}
	c.mu.Unlock()
}

func (c *genericOutsideCache) buildCount() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	n := c.builds
	c.mu.Unlock()
	return n
}

func outsideOrderLess(a, b *models.Mock) bool {
	if a == nil || b == nil {
		return a != nil
	}
	ta, tb := a.Spec.ReqTimestampMock, b.Spec.ReqTimestampMock
	if !ta.Equal(tb) {
		return ta.Before(tb)
	}
	if a.TestModeInfo.SortOrder != b.TestModeInfo.SortOrder {
		return a.TestModeInfo.SortOrder < b.TestModeInfo.SortOrder
	}
	return a.Name < b.Name
}

// normalizeOutsideBucket detects any descending suffix placed by the store's
// gapOrder (used recordings newest-first) and returns a copy sorted in
// ascending recorded order alongside the names detected as already used.
func normalizeOutsideBucket(orig []*models.Mock) ([]*models.Mock, []string) {
	if len(orig) <= 1 {
		return orig, nil
	}
	var seedUsed []string
	for i := 1; i < len(orig); i++ {
		if outsideOrderLess(orig[i], orig[i-1]) {
			start := i
			if i == 1 {
				start = 0
			}
			seedUsed = make([]string, 0, len(orig)-start)
			for j := start; j < len(orig); j++ {
				if orig[j] != nil && orig[j].Name != "" {
					seedUsed = append(seedUsed, orig[j].Name)
				}
			}
			break
		}
	}
	sorted := make([]*models.Mock, len(orig))
	copy(sorted, orig)
	sort.SliceStable(sorted, func(i, j int) bool {
		return outsideOrderLess(sorted[i], sorted[j])
	})
	return sorted, seedUsed
}

func buildGenericOutsideSnapshot(pool, ahead []*models.Mock) *genericOutsideSnapshot {
	snap := &genericOutsideSnapshot{}
	if len(ahead) > 0 {
		snap.ahead = make([]*models.Mock, 0, len(ahead))
		snap.aheadByKey = make(map[uint64][]*models.Mock, len(ahead))
		for _, am := range ahead {
			if am == nil || am.Kind != models.GENERIC {
				continue
			}
			snap.ahead = append(snap.ahead, am)
			if k, ok := recordedKey(am); ok {
				snap.aheadByKey[k] = append(snap.aheadByKey[k], am)
			}
		}
	}
	if len(pool) > 0 {
		snap.pool = make([]*models.Mock, 0, len(pool))
		snap.filteredByKey = make(map[uint64][]*models.Mock)
		snap.unfilteredByKey = make(map[uint64][]*models.Mock)
		for _, m := range pool {
			if m == nil || m.Kind != models.GENERIC {
				continue
			}
			snap.pool = append(snap.pool, m)
			if m.TestModeInfo.IsFiltered {
				snap.filtered = append(snap.filtered, m)
				if k, ok := recordedKey(m); ok {
					snap.filteredByKey[k] = append(snap.filteredByKey[k], m)
				} else {
					snap.unkeyedFiltered = append(snap.unkeyedFiltered, m)
				}
			} else {
				snap.unfiltered = append(snap.unfiltered, m)
				if k, ok := recordedKey(m); ok {
					snap.unfilteredByKey[k] = append(snap.unfilteredByKey[k], m)
				} else {
					snap.unkeyedUnfiltered = append(snap.unkeyedUnfiltered, m)
				}
			}
		}
		for k, b := range snap.filteredByKey {
			sorted, su := normalizeOutsideBucket(b)
			snap.filteredByKey[k] = sorted
			snap.seedUsed = append(snap.seedUsed, su...)
		}
		for k, b := range snap.unfilteredByKey {
			sorted, su := normalizeOutsideBucket(b)
			snap.unfilteredByKey[k] = sorted
			snap.seedUsed = append(snap.seedUsed, su...)
		}
		if len(snap.filtered) > 1 {
			snap.filtered, _ = normalizeOutsideBucket(snap.filtered)
		}
		if len(snap.unfiltered) > 1 {
			snap.unfiltered, _ = normalizeOutsideBucket(snap.unfiltered)
		}
		if len(snap.unkeyedFiltered) > 1 {
			var su []string
			snap.unkeyedFiltered, su = normalizeOutsideBucket(snap.unkeyedFiltered)
			snap.seedUsed = append(snap.seedUsed, su...)
		}
		if len(snap.unkeyedUnfiltered) > 1 {
			var su []string
			snap.unkeyedUnfiltered, su = normalizeOutsideBucket(snap.unkeyedUnfiltered)
			snap.seedUsed = append(snap.seedUsed, su...)
		}
	}
	return snap
}

// getGenericOutsideSnapshot returns the OutsidePoolRevision-cached outside
// snapshot for db without scanning the store's pool when the revision has not
// changed. Keeping-door consumes never drop or rebuild the cache.
func getGenericOutsideSnapshot(db integrations.MockMemDb) (*genericOutsideSnapshot, bool, *genericOutsideCache) {
	if !integrations.IsOutsideTest(db) {
		return nil, false, nil
	}
	rev, hasRev := integrations.OutsidePoolRevision(db, models.GENERIC)
	var cache *genericOutsideCache
	if hasRev {
		if kept, ok := integrations.Keep(db, genericOutsideCacheSlot{}, func() any {
			return &genericOutsideCache{}
		}); ok {
			cache = kept.(*genericOutsideCache)
			cache.mu.Lock()
			if cache.hasRev && cache.rev == rev {
				snap, outside := cache.snap, cache.outside
				cache.mu.Unlock()
				return snap, outside, cache
			}
			cache.mu.Unlock()
		}
	}
	pool, ahead, ok := integrations.OutsideTestPool(db, models.GENERIC)
	var snap *genericOutsideSnapshot
	if ok {
		snap = buildGenericOutsideSnapshot(pool, ahead)
	}
	if cache != nil {
		epoch := outsideNoticeEpoch(db)
		cache.mu.Lock()
		if epoch != cache.stagingEpoch {
			cache.used = nil
			cache.stagingEpoch = epoch
		}
		if !cache.hasRev || cache.rev != rev {
			cache.deleted = nil
		}
		if snap != nil && len(snap.seedUsed) > 0 {
			if cache.used == nil {
				cache.used = make(map[string]struct{}, len(snap.seedUsed))
			}
			for _, name := range snap.seedUsed {
				cache.used[name] = struct{}{}
			}
		}
		cache.rev = rev
		cache.hasRev = true
		cache.outside = ok
		cache.snap = snap
		if ok {
			cache.builds++
		}
		cache.mu.Unlock()
	}
	return snap, ok, cache
}

// genericOutsideCacheBuilds returns the number of outside-pool index builds
// performed for db (for tests verifying O(1) revision caching).
func genericOutsideCacheBuilds(db integrations.MockMemDb) int64 {
	if kept, ok := integrations.Keep(db, genericOutsideCacheSlot{}, func() any {
		return &genericOutsideCache{}
	}); ok {
		return kept.(*genericOutsideCache).buildCount()
	}
	return 0
}

// resolveGenericCallMode takes the single call-start mode decision for db,
// consulting the OutsidePoolRevision-cached OutsideTestPool snapshot when
// supported and falling back to integrations.OutsideTestView only for
// lightweight stores that do not implement OutsideTestPoolReader.
func resolveGenericCallMode(db integrations.MockMemDb) genericCallMode {
	if _, has := db.(integrations.OutsideTestPoolReader); has {
		snap, ok, cache := getGenericOutsideSnapshot(db)
		return genericCallMode{
			outside:        ok,
			useOutsidePool: ok,
			exact:          genericExactMatching(db) && !ok,
			outsideSnap:    snap,
			outsideCache:   cache,
		}
	}
	outside := integrations.OutsideTestView(db)
	return genericCallMode{
		outside:        outside,
		useOutsidePool: false,
		exact:          genericExactMatching(db) && !outside,
	}
}

// orderOutsideGenericCandidates orders a sorted-ascending slice so unused
// recordings come first in ascending recorded order and already-used
// recordings come last in descending recorded order (newest first), skipping
// refused and delete-door-spent recordings.
func orderOutsideGenericCandidates(sorted []*models.Mock, refused map[any]struct{}, cache *genericOutsideCache) []*models.Mock {
	if len(sorted) == 0 {
		return nil
	}
	out := make([]*models.Mock, 0, len(sorted))
	var used []*models.Mock
	for _, m := range sorted {
		if m == nil {
			continue
		}
		if _, skip := refused[genericRefusedKey(m)]; skip {
			continue
		}
		if cache.isDeleted(m.Name) {
			continue
		}
		if cache.isUsed(m.Name) {
			used = append(used, m)
			continue
		}
		out = append(out, m)
	}
	for i := len(used) - 1; i >= 0; i-- {
		out = append(out, used[i])
	}
	return out
}

// pickOutsideGenericExact picks the next exact-matching recording from a
// bucket sorted ascending by (ReqTimestampMock, SortOrder, Name): unused
// recordings first in ascending order; once all matching recordings are used,
// the newest recording repeats forever.
func pickOutsideGenericExact(bucket []*models.Mock, reqBuff [][]byte, refused map[any]struct{}, cache *genericOutsideCache) *models.Mock {
	if len(bucket) == 0 {
		return nil
	}
	var lastUsed *models.Mock
	for _, m := range bucket {
		if m == nil {
			continue
		}
		if _, skip := refused[genericRefusedKey(m)]; skip {
			continue
		}
		if cache.isDeleted(m.Name) {
			continue
		}
		if findLiteralExactMatch([]*models.Mock{m}, reqBuff) != 0 {
			continue
		}
		if !cache.isUsed(m.Name) {
			return m
		}
		lastUsed = m
	}
	return lastUsed
}

type genericOutsideNoticeSlot struct{}

type outsideNoticeState struct {
	mu          sync.Mutex
	hasNotified bool
	lastEpoch   uint64
}

func (s *outsideNoticeState) claim(epoch uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hasNotified && s.lastEpoch == epoch {
		return false
	}
	s.hasNotified = true
	s.lastEpoch = epoch
	return true
}

type fallbackNoticeKey struct {
	kind   uint8
	store  any
	epoch  uint64
	cursor any
}

var genericFallbackNotice = struct {
	mu   sync.Mutex
	seen map[fallbackNoticeKey]struct{}
}{
	seen: make(map[fallbackNoticeKey]struct{}),
}

func pointerKey(v any) any {
	if v == nil {
		return nil
	}
	rv := reflect.ValueOf(v)
	if rv.IsValid() && rv.Kind() == reflect.Pointer {
		return v
	}
	return nil
}

func claimFallbackOutsideNotice(db integrations.MockMemDb, epoch uint64) bool {
	store := pointerKey(db)
	key := fallbackNoticeKey{kind: 3, store: store, epoch: epoch}
	if epoch != 0 {
		key.kind = 1
	} else if sv, ok := integrations.SequenceViewOf(db); ok && sv.Cursor != nil {
		if ck := pointerKey(sv.Cursor); ck != nil {
			key = fallbackNoticeKey{kind: 2, store: store, cursor: ck}
		}
	}
	genericFallbackNotice.mu.Lock()
	defer genericFallbackNotice.mu.Unlock()
	if len(genericFallbackNotice.seen) >= 256 {
		genericFallbackNotice.seen = make(map[fallbackNoticeKey]struct{})
	}
	if _, already := genericFallbackNotice.seen[key]; already {
		return false
	}
	genericFallbackNotice.seen[key] = struct{}{}
	return true
}

func outsideNoticeEpoch(db integrations.MockMemDb) uint64 {
	if call := integrations.MarkCallRound(db); call.Read() {
		if ep := call.Epoch(); ep != 0 {
			return ep
		}
	}
	if r, ok := db.(integrations.StagedStartupReader); ok {
		if gen := r.StagedStartupGeneration(); gen != 0 {
			return gen
		}
	}
	return 0
}

// noteGenericOutsideServe emits ONE Info notice per test set the first time an
// outside-of-test call is answered by the released selection under exact
// matching, and logs every subsequent serve at Debug with the recording name.
func noteGenericOutsideServe(logger *zap.Logger, db integrations.MockMemDb, mockName string) {
	if logger == nil {
		return
	}
	epoch := outsideNoticeEpoch(db)
	var first bool
	if kept, ok := integrations.Keep(db, genericOutsideNoticeSlot{}, func() any {
		return &outsideNoticeState{}
	}); ok {
		first = kept.(*outsideNoticeState).claim(epoch)
	} else {
		first = claimFallbackOutsideNotice(db, epoch)
	}
	if first {
		logger.Info("generic: call outside every test answered by released selection",
			zap.String("mock", mockName))
		return
	}
	logger.Debug("generic: call outside every test answered by released selection",
		zap.String("mock", mockName))
}
