package generic

import (
	"bytes"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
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
	amqpConfirmed  map[uint16]bool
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
	maskedFiltered    []*models.Mock
	maskedUnfiltered  []*models.Mock
	tdsLogin7         []*models.Mock
	tdsPrelogin       []*models.Mock

	prefixOnce          sync.Once
	prefixSpecs         []recordedSpec
	poolByNameOnce      sync.Once
	poolByName          map[string]*models.Mock
	rootOwnedOnce       sync.Once
	rootOwned           map[*models.Mock]struct{}
	rootConfigFiltOut   []*models.Mock
	rootNonOwnedBuckets sync.Map // map[*models.Mock]nonOwnedBucketEntry
	strictPIIMaskOnce   sync.Once
	strictPIIMask       genericStrictPIIKindMask
}

type nonOwnedBucketEntry struct {
	list     []*models.Mock
	filtered bool
}

type genericBucketCursorKey struct {
	first    *models.Mock
	nonOwned bool
}

func (s *genericOutsideSnapshot) ensureRootOwned(mockDb integrations.MockMemDb) {
	if s == nil || mockDb == nil {
		return
	}
	s.rootOwnedOnce.Do(func() {
		var owned map[*models.Mock]struct{}
		var handshakeBySig map[genericReqPayloadSig]bool
		if len(s.pool) >= 16 {
			handshakeBySig = make(map[genericReqPayloadSig]bool, 16)
		}
		for _, m := range s.pool {
			if m != nil && outsideMockOwnedByTestWithHandshakeCache(mockDb, m, handshakeBySig) {
				if owned == nil {
					owned = make(map[*models.Mock]struct{})
				}
				owned[m] = struct{}{}
			}
		}
		var cfgOut []*models.Mock
		for _, m := range s.filtered {
			if m == nil || m.Spec.Metadata["type"] != "config" {
				continue
			}
			if _, isOwned := owned[m]; isOwned {
				continue
			}
			if !integrations.IsOutsideEveryTestRecording(mockDb, m) {
				continue
			}
			cfgOut = append(cfgOut, m)
		}
		s.rootOwned = owned
		s.rootConfigFiltOut = cfgOut
	})
}

func (s *genericOutsideSnapshot) getRootOwned(mockDb integrations.MockMemDb) map[*models.Mock]struct{} {
	if s == nil || mockDb == nil {
		return nil
	}
	s.ensureRootOwned(mockDb)
	return s.rootOwned
}

func (s *genericOutsideSnapshot) getStrictPIIBodyKeyMask() genericStrictPIIKindMask {
	if s == nil {
		return 0
	}
	s.strictPIIMaskOnce.Do(func() {
		if len(s.maskedUnfiltered) == 0 && len(s.maskedFiltered) == 0 {
			return
		}
		s.strictPIIMask = detectGenericPoolStrictPIIMask(s.maskedUnfiltered, s.maskedFiltered)
	})
	return s.strictPIIMask
}

func (s *genericOutsideSnapshot) allMocksOwnedByTest(mockDb integrations.MockMemDb) bool {
	if s == nil || mockDb == nil || len(s.pool) == 0 || mockDb != unwrapGenericRootDB(mockDb) || genericBeforeFirstTest(mockDb) {
		return false
	}
	return len(s.getRootOwned(mockDb)) >= len(s.pool)
}

func (s *genericOutsideSnapshot) getRootConfigFilteredOutside(mockDb integrations.MockMemDb) []*models.Mock {
	if s == nil || mockDb == nil {
		return nil
	}
	s.ensureRootOwned(mockDb)
	return s.rootConfigFiltOut
}

func (s *genericOutsideSnapshot) isOwnedByTest(mockDb integrations.MockMemDb, m *models.Mock) bool {
	if m == nil || mockDb == nil {
		return false
	}
	if s == nil || mockDb != unwrapGenericRootDB(mockDb) {
		return outsideMockOwnedByTest(mockDb, m)
	}
	owned := s.getRootOwned(mockDb)
	if len(owned) == 0 {
		return false
	}
	_, ok := owned[m]
	return ok
}

func (s *genericOutsideSnapshot) filterNonOwnedBucket(mockDb integrations.MockMemDb, bucket []*models.Mock) ([]*models.Mock, bool) {
	if len(bucket) == 0 || s == nil || mockDb == nil || mockDb != unwrapGenericRootDB(mockDb) {
		return bucket, false
	}
	owned := s.getRootOwned(mockDb)
	if len(owned) == 0 {
		return bucket, false
	}
	key := bucket[0]
	if cached, ok := s.rootNonOwnedBuckets.Load(key); ok {
		ent := cached.(nonOwnedBucketEntry)
		return ent.list, ent.filtered
	}
	var out []*models.Mock
	filtered := false
	for i, m := range bucket {
		if _, isOwned := owned[m]; isOwned {
			if !filtered {
				filtered = true
				if i > 0 {
					out = make([]*models.Mock, 0, len(bucket)-1)
					out = append(out, bucket[:i]...)
				}
			}
			continue
		}
		if filtered {
			out = append(out, m)
		}
	}
	if !filtered {
		out = bucket
	}
	actual, _ := s.rootNonOwnedBuckets.LoadOrStore(key, nonOwnedBucketEntry{list: out, filtered: filtered})
	ent := actual.(nonOwnedBucketEntry)
	return ent.list, ent.filtered
}

func (s *genericOutsideSnapshot) getPoolByName() map[string]*models.Mock {
	if s == nil {
		return nil
	}
	s.poolByNameOnce.Do(func() {
		total := len(s.unfiltered) + len(s.filtered)
		m := make(map[string]*models.Mock, total)
		for _, mk := range s.unfiltered {
			if mk != nil && mk.Name != "" {
				if _, exists := m[mk.Name]; !exists {
					m[mk.Name] = mk
				}
			}
		}
		for _, mk := range s.filtered {
			if mk != nil && mk.Name != "" {
				if _, exists := m[mk.Name]; !exists {
					m[mk.Name] = mk
				}
			}
		}
		s.poolByName = m
	})
	return s.poolByName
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

type genericOutsideBuildCall struct {
	done    chan struct{}
	snap    *genericOutsideSnapshot
	outside bool
}

type genericOutsideCache struct {
	mu           sync.Mutex
	armed        bool
	stagingEpoch uint64
	hasRev       bool
	rev          uint64
	outside      bool
	snap         *genericOutsideSnapshot
	inFlight     map[uint64]*genericOutsideBuildCall
	used         map[string]struct{}
	servedNames  map[string]struct{}
	deleted      map[string]struct{}
	promoted     map[string]struct{}
	bucketCursor map[genericBucketCursorKey]int
	builds       int64
}

func (c *genericOutsideCache) dropAll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.armed = false
	c.stagingEpoch = 0
	c.hasRev = false
	c.rev = 0
	c.outside = false
	c.snap = nil
	c.used = nil
	c.servedNames = nil
	c.deleted = nil
	c.promoted = nil
	c.bucketCursor = nil
	c.mu.Unlock()
}

func (c *genericOutsideCache) armWhenRestaged(db integrations.MockMemDb) {
	integrations.WhenRestaged(db, genericOutsideCacheSlot{}, func() {
		c.dropAll()
	})
}

func (c *genericOutsideCache) retainedCount() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	n := len(c.used) + len(c.servedNames) + len(c.deleted) + len(c.promoted)
	if c.snap != nil {
		n++
	}
	c.mu.Unlock()
	return n
}

// outsideNonKeptViewRev returns the view's OutsidePoolRevision when it is a
// per-connection/worker non-kept revision (e.g. *scopedMockDb), or 0 when the
// store uses a shared kept generation. Used to isolate per-view state when
// scopedMockDb.Keep forwards to its shared *MockManager.
func outsideNonKeptViewRev(db integrations.MockMemDb) uint64 {
	if db == nil {
		return 0
	}
	if rev, ok := integrations.OutsidePoolRevision(db, models.GENERIC); ok && rev != 0 && !integrations.KeptGeneration(rev) {
		return rev
	}
	return 0
}

func outsideNonKeptViewIdentity(db integrations.MockMemDb) (string, bool) {
	rev := outsideNonKeptViewRev(db)
	if rev == 0 {
		return "", false
	}
	view := unwrapGenericCacheView(db)
	var ptr uintptr
	if view != nil {
		rv := reflect.ValueOf(view)
		if rv.Kind() == reflect.Pointer {
			ptr = rv.Pointer()
		}
	}
	return strconv.FormatUint(uint64(ptr), 16) + ":" + strconv.FormatUint(rev, 10), true
}

func outsideServedKey(db integrations.MockMemDb, name string) string {
	if id, ok := outsideNonKeptViewIdentity(db); ok {
		return id + "\x00" + name
	}
	return name
}

func markOutsideServedOnDB(db integrations.MockMemDb, m *models.Mock) {
	if db == nil || m == nil || m.Name == "" {
		return
	}
	kdb := genericKeepDB(db)
	kept, ok := integrations.Keep(kdb, genericOutsideCacheSlot{}, func() any {
		return &genericOutsideCache{}
	})
	if !ok {
		return
	}
	c := kept.(*genericOutsideCache)
	ep := outsideNoticeEpoch(db)
	key := outsideServedKey(db, m.Name)
	c.mu.Lock()
	if !c.armed {
		c.armed = true
		c.mu.Unlock()
		c.armWhenRestaged(kdb)
		c.mu.Lock()
	}
	if c.stagingEpoch != 0 && ep != c.stagingEpoch {
		c.servedNames = nil
		c.stagingEpoch = ep
	} else if c.stagingEpoch == 0 {
		c.stagingEpoch = ep
	}
	if c.servedNames == nil {
		c.servedNames = make(map[string]struct{})
	}
	if len(c.servedNames) < 4096 {
		c.servedNames[key] = struct{}{}
	}
	c.mu.Unlock()
}

func isOutsideServedOnDB(db integrations.MockMemDb, m *models.Mock) bool {
	if db == nil || m == nil || m.Name == "" {
		return false
	}
	kept, ok := integrations.Keep(genericKeepDB(db), genericOutsideCacheSlot{}, func() any {
		return &genericOutsideCache{}
	})
	if !ok {
		return false
	}
	c := kept.(*genericOutsideCache)
	ep := outsideNoticeEpoch(db)
	key := outsideServedKey(db, m.Name)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stagingEpoch != 0 && ep != c.stagingEpoch {
		return false
	}
	_, seen := c.servedNames[key]
	return seen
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

func (c *genericOutsideCache) isPromoted(name string) bool {
	if c == nil || name == "" {
		return false
	}
	c.mu.Lock()
	_, ok := c.promoted[name]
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

func (c *genericOutsideCache) markPromoted(name string) {
	if c == nil || name == "" {
		return
	}
	c.mu.Lock()
	if c.promoted == nil {
		c.promoted = make(map[string]struct{})
	}
	c.promoted[name] = struct{}{}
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

// sortOutsideBucket returns a copy of orig sorted in ascending recorded order
// (ReqTimestampMock, SortOrder, Name) for unused recordings, followed by any
// store-used recordings in descending recorded order (latest placed first) so
// uncached reads serve unused recordings first and then repeat the last answer.
func sortOutsideBucket(orig []*models.Mock, isUsed func(string) bool) []*models.Mock {
	if len(orig) <= 1 {
		return orig
	}
	if isUsed == nil {
		sorted := make([]*models.Mock, len(orig))
		copy(sorted, orig)
		sort.SliceStable(sorted, func(i, j int) bool {
			return outsideOrderLess(sorted[i], sorted[j])
		})
		return sorted
	}
	var unused, used []*models.Mock
	for _, m := range orig {
		if m != nil && isUsed(m.Name) {
			used = append(used, m)
		} else {
			unused = append(unused, m)
		}
	}
	if len(unused) > 1 {
		sort.SliceStable(unused, func(i, j int) bool {
			return outsideOrderLess(unused[i], unused[j])
		})
	}
	if len(used) > 1 {
		sort.SliceStable(used, func(i, j int) bool {
			return outsideOrderLess(used[j], used[i])
		})
	}
	if len(used) == 0 {
		return unused
	}
	if len(unused) == 0 {
		return used
	}
	out := make([]*models.Mock, 0, len(unused)+len(used))
	out = append(out, unused...)
	out = append(out, used...)
	return out
}

func buildGenericOutsideSnapshot(pool, ahead []*models.Mock, sortBuckets bool, isUsed func(string) bool) *genericOutsideSnapshot {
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
			if isTDSLogin7Mock(m) {
				snap.tdsLogin7 = append(snap.tdsLogin7, m)
			} else if isTDSPreloginMock(m) {
				snap.tdsPrelogin = append(snap.tdsPrelogin, m)
			}
			hasNoise := genericMockHasRequestMask(m)
			if m.TestModeInfo.IsFiltered {
				snap.filtered = append(snap.filtered, m)
				if k, ok := recordedKey(m); ok {
					snap.filteredByKey[k] = append(snap.filteredByKey[k], m)
					if hasNoise {
						snap.maskedFiltered = append(snap.maskedFiltered, m)
					}
					continue
				}
				if hasNoise {
					snap.maskedFiltered = append(snap.maskedFiltered, m)
				} else {
					snap.unkeyedFiltered = append(snap.unkeyedFiltered, m)
				}
			} else {
				snap.unfiltered = append(snap.unfiltered, m)
				if k, ok := recordedKey(m); ok {
					snap.unfilteredByKey[k] = append(snap.unfilteredByKey[k], m)
					if hasNoise {
						snap.maskedUnfiltered = append(snap.maskedUnfiltered, m)
					}
					continue
				}
				if hasNoise {
					snap.maskedUnfiltered = append(snap.maskedUnfiltered, m)
				} else {
					snap.unkeyedUnfiltered = append(snap.unkeyedUnfiltered, m)
				}
			}
		}
		if sortBuckets {
			for k, b := range snap.filteredByKey {
				snap.filteredByKey[k] = sortOutsideBucket(b, isUsed)
			}
			for k, b := range snap.unfilteredByKey {
				snap.unfilteredByKey[k] = sortOutsideBucket(b, isUsed)
			}
			snap.filtered = sortOutsideBucket(snap.filtered, isUsed)
			snap.unfiltered = sortOutsideBucket(snap.unfiltered, isUsed)
			snap.unkeyedFiltered = sortOutsideBucket(snap.unkeyedFiltered, isUsed)
			snap.unkeyedUnfiltered = sortOutsideBucket(snap.unkeyedUnfiltered, isUsed)
			snap.maskedFiltered = sortOutsideBucket(snap.maskedFiltered, isUsed)
			snap.maskedUnfiltered = sortOutsideBucket(snap.maskedUnfiltered, isUsed)
			snap.tdsLogin7 = sortOutsideBucket(snap.tdsLogin7, isUsed)
			snap.tdsPrelogin = sortOutsideBucket(snap.tdsPrelogin, isUsed)
		}
	}
	return snap
}

func isTDSLogin7Mock(m *models.Mock) bool {
	if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericResponses) == 0 {
		return false
	}
	raw, ok := mockRecordedRawBounded(m)
	return ok && len(raw) >= 8 && raw[0] == 0x10
}

func isTDSPreloginMock(m *models.Mock) bool {
	if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericResponses) == 0 {
		return false
	}
	raw, ok := mockRecordedRawBounded(m)
	return ok && len(raw) >= 9 && raw[0] == 0x12
}

// matchTDSPreloginMockInList resolves a live MS-TDS PreLogin (0x12) packet
// against the small list of PreLogin mocks in O(1) without scanning thousands
// of query mocks, ignoring per-process/per-connection THREADID/TRACEID/NONCE.
func matchTDSPreloginMockInList(cands []*models.Mock, liveRaw []byte, skip func(*models.Mock) bool) *models.Mock {
	if len(cands) == 0 || len(liveRaw) < 9 || liveRaw[0] != 0x12 {
		return nil
	}
	liveNorm, hasLiveNorm := normalizeTDSPreloginForColdCache(liveRaw)
	for _, m := range cands {
		if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericResponses) == 0 {
			continue
		}
		if skip != nil && skip(m) {
			continue
		}
		recRaw, okRec := mockRecordedRawBounded(m)
		if !okRec || len(recRaw) < 9 || recRaw[0] != 0x12 {
			continue
		}
		if bytes.Equal(recRaw, liveRaw) {
			return m
		}
		if hasLiveNorm {
			if recNorm, okN := normalizeTDSPreloginForColdCache(recRaw); okN && bytes.Equal(recNorm, liveNorm) {
				return m
			}
		}
	}
	return nil
}

// matchTDSLogin7MockInList resolves a live MS-TDS Login7 (0x10) packet against
// the small list of Login7 mocks in O(1) without scanning thousands of query
// mocks, preserving exact credential/user/db checks for unmasked, hook-redacted,
// and PII-password-masked Login7 recordings.
func matchTDSLogin7MockInList(cands []*models.Mock, liveRaw []byte, skip func(*models.Mock) bool) *models.Mock {
	if len(cands) == 0 || len(liveRaw) < 8 || liveRaw[0] != 0x10 {
		return nil
	}
	liveTDSNorm, hasLiveTDSNorm := normalizeTDSForColdCache(liveRaw)
	var hookLiveTDSLogin7Norm []byte
	hasHookLiveTDSLogin7Norm := false
	if hasPayloadHook() {
		if hookRaw, okHook := applyGenericPayloadHook(liveRaw); okHook {
			hookLiveTDSLogin7Norm, hasHookLiveTDSLogin7Norm = normalizeTDSLogin7ForColdCache(hookRaw)
		}
	}
	liveTDSLogin7NoPwNorm, hasLiveTDSLogin7NoPwNorm := normalizeTDSLogin7ForColdCacheOpts(liveRaw, false)
	for _, m := range cands {
		if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericResponses) == 0 {
			continue
		}
		if skip != nil && skip(m) {
			continue
		}
		if len(m.Noise) == 0 && genericMockHasRequestMask(m) {
			continue
		}
		recRaw, okRec := mockRecordedRawBounded(m)
		if !okRec || len(recRaw) < 8 || recRaw[0] != 0x10 {
			continue
		}
		if len(m.Noise) > 0 {
			if hasPayloadHook() {
				if hasHookLiveTDSLogin7Norm {
					if recTDSNorm, okT := normalizeTDSLogin7ForColdCache(recRaw); okT && bytes.Equal(recTDSNorm, hookLiveTDSLogin7Norm) {
						return m
					}
				}
				piiMaskedPw := m.Spec.Metadata["keployPII"] != "" &&
					m.Spec.Metadata["keployRedaction"] == "" &&
					(m.Spec.Metadata["keployPIIFields"] == "" ||
						strings.Contains(strings.ToLower(m.Spec.Metadata["keployPIIFields"]), "password"))
				if (!hasHookLiveTDSLogin7Norm || piiMaskedPw) &&
					hasLiveTDSLogin7NoPwNorm && tdsLogin7OnlyPasswordNoisy(recRaw, m.Noise) {
					if recNoPw, okT := normalizeTDSLogin7ForColdCacheOpts(recRaw, false); okT && bytes.Equal(recNoPw, liveTDSLogin7NoPwNorm) {
						return m
					}
				}
			} else if hasLiveTDSLogin7NoPwNorm && tdsLogin7OnlyPasswordNoisy(recRaw, m.Noise) {
				if recNoPw, okT := normalizeTDSLogin7ForColdCacheOpts(recRaw, false); okT && bytes.Equal(recNoPw, liveTDSLogin7NoPwNorm) {
					return m
				}
			}
			continue
		}
		if bytes.Equal(recRaw, liveRaw) {
			return m
		}
		if hasLiveTDSNorm {
			if recTDSNorm, okT := normalizeTDSForColdCache(recRaw); okT && bytes.Equal(recTDSNorm, liveTDSNorm) {
				return m
			}
		}
	}
	return nil
}

// getGenericOutsideSnapshot returns the OutsidePoolRevision-cached outside
// snapshot for db without scanning the store's pool when the revision has not
// changed. Keeping-door consumes never drop or rebuild the cache; non-keepable
// generations (RestagedGeneration / ElsewhereGeneration) bypass the shared
// cache so late held calls never clobber the active set's snapshot, and
// WhenRestaged drops the entire cache on restage/set-end/Close.
// clearGenericOutsideSnapshot releases the cached between-tests snapshot when
// a pause ends and an open test begins so the snapshot is not retained across
// tests.
func clearGenericOutsideSnapshot(db integrations.MockMemDb) {
	if db == nil {
		return
	}
	kept, ok := integrations.Keep(genericKeepDB(db), genericOutsideCacheSlot{}, func() any {
		return &genericOutsideCache{}
	})
	if !ok {
		return
	}
	cache, ok := kept.(*genericOutsideCache)
	if !ok || cache == nil {
		return
	}
	cache.mu.Lock()
	if cache.snap != nil {
		cache.snap = nil
		cache.hasRev = false
		cache.rev = 0
		cache.outside = false
	}
	cache.mu.Unlock()
}

func getGenericOutsideSnapshot(db integrations.MockMemDb) (*genericOutsideSnapshot, bool, *genericOutsideCache) {
	if !integrations.IsOutsideTest(db) {
		return nil, false, nil
	}
	rev, hasRev := integrations.OutsidePoolRevision(db, models.GENERIC)
	canCache := hasRev && rev != 0 && integrations.KeptGeneration(rev)
	var cache *genericOutsideCache
	if canCache {
		if kept, ok := integrations.Keep(genericKeepDB(db), genericOutsideCacheSlot{}, func() any {
			return &genericOutsideCache{}
		}); ok {
			cache = kept.(*genericOutsideCache)
			cache.mu.Lock()
			if cache.hasRev && cache.rev == rev {
				snap, outside := cache.snap, cache.outside
				cache.mu.Unlock()
				return snap, outside, cache
			}
			if inflight := cache.inFlight[rev]; inflight != nil {
				cache.mu.Unlock()
				<-inflight.done
				return inflight.snap, inflight.outside, cache
			}
			call := &genericOutsideBuildCall{done: make(chan struct{})}
			if cache.inFlight == nil {
				cache.inFlight = make(map[uint64]*genericOutsideBuildCall)
			}
			cache.inFlight[rev] = call
			needArm := !cache.armed
			if needArm {
				cache.armed = true
			}
			cache.mu.Unlock()
			completed := false
			defer func() {
				if !completed {
					cache.mu.Lock()
					delete(cache.inFlight, rev)
					cache.mu.Unlock()
					close(call.done)
				}
			}()

			if needArm {
				cache.armWhenRestaged(db)
			}
			if echo, _, _, _ := getGenericDynamicEcho(db); echo != nil {
				echo.clearStagedSnaps()
			}

			pool, ahead, ok := integrations.OutsideTestPool(db, models.GENERIC)
			var snap *genericOutsideSnapshot
			var storeUsed map[string]struct{}
			if ok {
				snap = buildGenericOutsideSnapshot(pool, ahead, true, nil)
				for _, m := range pool {
					if m != nil && (integrations.IsOutsidePoolUsed(db, m.Name) || integrations.PoolOwnedClaimed(db, m.Name)) {
						if storeUsed == nil {
							storeUsed = make(map[string]struct{})
						}
						storeUsed[m.Name] = struct{}{}
					}
				}
			}
			// Re-sample revision after pool read: only store if the
			// generation is still keepable and matches rev so a concurrent
			// restage cannot leave stale recordings pinned in the cache.
			postRev, postHasRev := integrations.OutsidePoolRevision(db, models.GENERIC)
			epoch := outsideNoticeEpoch(db)
			cache.mu.Lock()
			delete(cache.inFlight, rev)
			if postHasRev && postRev != 0 && postRev == rev && integrations.KeptGeneration(postRev) {
				if !cache.hasRev || cache.rev != rev || epoch != cache.stagingEpoch {
					if epoch == cache.stagingEpoch && len(cache.used) > 0 {
						for name := range cache.used {
							if integrations.IsOutsidePoolUsed(db, name) || integrations.PoolOwnedClaimed(db, name) {
								if storeUsed == nil {
									storeUsed = make(map[string]struct{})
								}
								storeUsed[name] = struct{}{}
							}
						}
					}
					if epoch != cache.stagingEpoch {
						cache.servedNames = nil
					}
					cache.used = storeUsed
					cache.deleted = nil
					cache.promoted = nil
					cache.bucketCursor = nil
					cache.stagingEpoch = epoch
				}
				cache.hasRev = true
				cache.rev = rev
				cache.outside = ok
				cache.snap = snap
				cache.bucketCursor = nil
				if ok {
					cache.builds++
				}
			}
			cache.mu.Unlock()
			call.snap = snap
			call.outside = ok
			completed = true
			close(call.done)
			return snap, ok, cache
		}
	}
	// When the store cannot cache the pool revision (rev == 0, non-keepable
	// generation such as ElsewhereGeneration/RestagedGeneration, or exact
	// serving off), keep nothing on the store: partition unused (ascending
	// recorded order) before store-used (latest placed first) directly from
	// OutsideTestPool so every scope stays isolated with 1,2,3,3,3 ordering.
	pool, ahead, ok := integrations.OutsideTestPool(db, models.GENERIC)
	if ok && rev == integrations.ElsewhereGeneration && len(pool) > 256 {
		if rootDb := unwrapGenericRootDB(db); rootDb != nil && rootDb != db {
			if recGen, okRec := integrations.RecordedSetGenOf(db); okRec && recGen != 0 && integrations.KeptGeneration(recGen) {
				if rootRecGen, okRoot := integrations.RecordedSetGenOf(rootDb); okRoot && rootRecGen == recGen {
					if kept, okK := integrations.Keep(genericKeepDB(rootDb), genericOutsideCacheSlot{}, func() any {
						return &genericOutsideCache{}
					}); okK {
						rc := kept.(*genericOutsideCache)
						rc.mu.Lock()
						rSnap, rHas := rc.snap, rc.hasRev && rc.outside
						rc.mu.Unlock()
						if rHas && rSnap != nil && len(rSnap.pool) == len(pool) && len(rSnap.ahead) == len(ahead) &&
							rSnap.pool[0] == pool[0] && rSnap.pool[len(pool)-1] == pool[len(pool)-1] {
							return rSnap, true, nil
						}
					}
				}
			}
		}
	}
	var snap *genericOutsideSnapshot
	if ok {
		snap = buildGenericOutsideSnapshot(pool, ahead, true, func(name string) bool {
			return integrations.IsOutsidePoolUsed(db, name) || integrations.PoolOwnedClaimed(db, name)
		})
	}
	return snap, ok, nil
}

// genericOutsideCacheBuilds returns the number of outside-pool index builds
// performed for db (for tests verifying O(1) revision caching).
func genericOutsideCacheBuilds(db integrations.MockMemDb) int64 {
	if kept, ok := integrations.Keep(genericKeepDB(db), genericOutsideCacheSlot{}, func() any {
		return &genericOutsideCache{}
	}); ok {
		return kept.(*genericOutsideCache).buildCount()
	}
	return 0
}

func genericOutsideCacheRetained(db integrations.MockMemDb) int {
	if kept, ok := integrations.Keep(genericKeepDB(db), genericOutsideCacheSlot{}, func() any {
		return &genericOutsideCache{}
	}); ok {
		return kept.(*genericOutsideCache).retainedCount()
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
		outside := ok || integrations.OutsideTestView(db)
		return genericCallMode{
			outside:        outside,
			useOutsidePool: ok,
			exact:          genericExactMatching(db) && !outside,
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

func genericAppStartCutoff(db integrations.MockMemDb) time.Time {
	if db == nil {
		return time.Time{}
	}
	b, ok := db.(integrations.BeforeFirstTestChecker)
	if !ok || !b.BeforeFirstTest() {
		return time.Time{}
	}
	sched := integrations.RecordedWindowScheduleOf(db)
	if sched == nil || sched.Len() == 0 {
		return time.Time{}
	}
	return sched.Window(0).Start
}

func genericIsAtAppStart(db integrations.MockMemDb, inOpenTest bool) bool {
	if inOpenTest {
		return false
	}
	if db == nil {
		return true
	}
	if b, ok := db.(integrations.BeforeFirstTestChecker); ok {
		return b.BeforeFirstTest()
	}
	sched := integrations.RecordedWindowScheduleOf(db)
	return sched == nil || sched.Len() == 0
}

func isBeforeAppStartCutoff(m *models.Mock, cutoff time.Time) bool {
	if cutoff.IsZero() || m == nil {
		return true
	}
	place := models.PlaceOf(m)
	return place.IsZero() || place.Before(cutoff)
}

// appendOutsideMocks returns base combined with extra in a newly allocated
// slice whenever extra is non-empty so callers never mutate a shared snapshot
// slice's backing array.
func appendOutsideMocks(base, extra []*models.Mock) []*models.Mock {
	if len(extra) == 0 {
		return base
	}
	merged := make([]*models.Mock, 0, len(base)+len(extra))
	merged = append(merged, base...)
	merged = append(merged, extra...)
	return merged
}

// orderOutsideGenericCandidates orders a sorted-ascending slice so unused
// recordings come first in ascending recorded order and already-used
// recordings come last in descending recorded order (newest first), skipping
// refused and delete-door-spent recordings. When appStartCutoff is non-zero
// (strictly before the first test with a recorded schedule), recordings before
// appStartCutoff (unused ascending, then used descending) strictly precede any
// later recordings so startup repeats stay within app-start while
// start-only-later calls can still answer when no app-start recording exists.
// promotedMode: 0=all, 1=skip promoted (filtered tier), 2=only promoted
// (promoted into unfiltered tier).
func orderOutsideGenericCandidates(sorted []*models.Mock, refused map[any]struct{}, cache *genericOutsideCache, promotedMode int, appStartCutoff time.Time) []*models.Mock {
	if len(sorted) == 0 {
		return nil
	}
	var hasDel, hasUsed, hasProm bool
	if cache != nil {
		cache.mu.Lock()
		hasDel = len(cache.deleted) > 0
		hasUsed = len(cache.used) > 0
		hasProm = len(cache.promoted) > 0
		if len(refused) == 0 && !hasDel && !hasUsed && (promotedMode == 0 || (promotedMode == 1 && !hasProm)) && appStartCutoff.IsZero() {
			cache.mu.Unlock()
			return sorted[:len(sorted):len(sorted)]
		}
		if promotedMode == 2 && !hasProm {
			cache.mu.Unlock()
			return nil
		}
		out := make([]*models.Mock, 0, len(sorted))
		var used []*models.Mock
		var laterUnused []*models.Mock
		var laterUsed []*models.Mock
		for _, m := range sorted {
			if m == nil {
				continue
			}
			if _, skip := refused[genericRefusedKey(m)]; skip {
				continue
			}
			if hasDel {
				if _, ok := cache.deleted[m.Name]; ok {
					continue
				}
			}
			if promotedMode != 0 {
				_, prom := cache.promoted[m.Name]
				if (promotedMode == 1 && prom) || (promotedMode == 2 && !prom) {
					continue
				}
			}
			before := isBeforeAppStartCutoff(m, appStartCutoff)
			if hasUsed {
				if _, ok := cache.used[m.Name]; ok {
					if before {
						used = append(used, m)
					} else {
						laterUsed = append(laterUsed, m)
					}
					continue
				}
			}
			if before {
				out = append(out, m)
			} else {
				laterUnused = append(laterUnused, m)
			}
		}
		cache.mu.Unlock()
		for i := len(used) - 1; i >= 0; i-- {
			out = append(out, used[i])
		}
		out = append(out, laterUnused...)
		for i := len(laterUsed) - 1; i >= 0; i-- {
			out = append(out, laterUsed[i])
		}
		return out
	}
	if len(refused) == 0 && promotedMode != 2 && appStartCutoff.IsZero() {
		return sorted
	}
	if promotedMode == 2 {
		return nil
	}
	out := make([]*models.Mock, 0, len(sorted))
	var laterUnused []*models.Mock
	for _, m := range sorted {
		if m == nil {
			continue
		}
		if _, skip := refused[genericRefusedKey(m)]; skip {
			continue
		}
		if isBeforeAppStartCutoff(m, appStartCutoff) {
			out = append(out, m)
		} else {
			laterUnused = append(laterUnused, m)
		}
	}
	out = append(out, laterUnused...)
	return out
}

// pickOutsideGenericLiteralExact picks the next strictly literal byte-for-byte
// matching recording from a bucket sorted ascending by (ReqTimestampMock,
// SortOrder, Name), NEVER running mock.Noise fuzzy/masked matching and NEVER
// reusing a spent recording for a noisy/masked write: unused recordings first
// in ascending order; once all literal-identical recordings are used, repeats
// only for exact literal unchanged non-noisy writes.
func (c *genericOutsideCache) getBucketCursor(snap *genericOutsideSnapshot, key genericBucketCursorKey) int {
	if c == nil || snap == nil || key.first == nil {
		return 0
	}
	c.mu.Lock()
	var n int
	if c.snap == snap {
		n = c.bucketCursor[key]
	}
	c.mu.Unlock()
	return n
}

func (c *genericOutsideCache) advanceBucketCursor(snap *genericOutsideSnapshot, key genericBucketCursorKey, idx int) {
	if c == nil || snap == nil || key.first == nil || idx <= 0 {
		return
	}
	c.mu.Lock()
	if c.snap == snap {
		if c.bucketCursor == nil {
			c.bucketCursor = make(map[genericBucketCursorKey]int, 8)
		}
		if idx > c.bucketCursor[key] {
			c.bucketCursor[key] = idx
		}
	}
	c.mu.Unlock()
}

func pickOutsideGenericLiteralExact(snap *genericOutsideSnapshot, bucket []*models.Mock, req *sentRequest, refused map[any]struct{}, cache *genericOutsideCache, promotedMode int, appStartCutoff time.Time) *models.Mock {
	if len(bucket) == 0 {
		return nil
	}
	eligible := func(m *models.Mock) bool {
		if m == nil || cache.isDeleted(m.Name) {
			return false
		}
		if _, skip := refused[genericRefusedKey(m)]; skip {
			return false
		}
		if promotedMode != 0 {
			prom := cache.isPromoted(m.Name)
			if (promotedMode == 1 && prom) || (promotedMode == 2 && !prom) {
				return false
			}
		}
		return true
	}
	if !appStartCutoff.IsZero() {
		// Strictly before the first test: unused Pause-0 recordings first,
		// then repeat Pause-0's latest used recording without leaking Test 1
		// or Pause 1. Only when no Pause-0 recording matches (start-only-later)
		// fall through to later recordings.
		for _, m := range bucket {
			if !eligible(m) || cache.isUsed(m.Name) || !isBeforeAppStartCutoff(m, appStartCutoff) {
				continue
			}
			if req.isRecorded(m.Spec.GenericRequests, nil, true) {
				return m
			}
		}
		for i := len(bucket) - 1; i >= 0; i-- {
			m := bucket[i]
			if !eligible(m) || genericMockHasRequestMask(m) || !isBeforeAppStartCutoff(m, appStartCutoff) {
				continue
			}
			if req.isRecorded(m.Spec.GenericRequests, nil, true) {
				return m
			}
		}
		for _, m := range bucket {
			if !eligible(m) || cache.isUsed(m.Name) || isBeforeAppStartCutoff(m, appStartCutoff) {
				continue
			}
			if req.isRecorded(m.Spec.GenericRequests, nil, true) {
				return m
			}
		}
		for i := len(bucket) - 1; i >= 0; i-- {
			m := bucket[i]
			if !eligible(m) || genericMockHasRequestMask(m) || isBeforeAppStartCutoff(m, appStartCutoff) {
				continue
			}
			if req.isRecorded(m.Spec.GenericRequests, nil, true) {
				return m
			}
		}
		return nil
	}
	// Pass 1: O(1) amortized scan for the earliest unused literal exact match,
	// advancing the per-bucket monotonic cursor past leading deleted/used
	// recordings before running byte comparisons.
	cursorKey := genericBucketCursorKey{first: bucket[0]}
	start := cache.getBucketCursor(snap, cursorKey)
	if start > len(bucket) {
		start = len(bucket)
	}
	advancing := true
	newStart := start
	for i := start; i < len(bucket); i++ {
		m := bucket[i]
		if m == nil || cache.isDeleted(m.Name) || cache.isUsed(m.Name) {
			if advancing {
				newStart = i + 1
			}
			continue
		}
		advancing = false
		if _, skip := refused[genericRefusedKey(m)]; skip {
			continue
		}
		if promotedMode != 0 {
			prom := cache.isPromoted(m.Name)
			if (promotedMode == 1 && prom) || (promotedMode == 2 && !prom) {
				continue
			}
		}
		if req.isRecorded(m.Spec.GenericRequests, nil, true) {
			if newStart > start {
				cache.advanceBucketCursor(snap, cursorKey, newStart)
			}
			return m
		}
	}
	if newStart > start {
		cache.advanceBucketCursor(snap, cursorKey, newStart)
	}
	// Pass 2: all matching recordings are used; scan backward from the end to
	// return the latest used literal match (O(1) when all entries are identical).
	for i := len(bucket) - 1; i >= 0; i-- {
		m := bucket[i]
		if !eligible(m) || genericMockHasRequestMask(m) {
			continue
		}
		if req.isRecorded(m.Spec.GenericRequests, nil, true) {
			return m
		}
	}
	return nil
}

// isGenericOpenTestOwnSessionMock reports whether an unfiltered session-scoped
// non-handshake recording m was recorded inside the currently open test's own
// window (for example the first exchange on a newly opened persistent Generic
// TCP connection, which the recorder stamps lifetime=session while subsequent
// exchanges on the same connection carry lifetime=perTest).
func isGenericOpenTestOwnSessionMock(
	db integrations.MockMemDb,
	sv integrations.SequenceView,
	exact bool,
	sched *models.WindowSchedule,
	m *models.Mock,
) bool {
	if m == nil || m.TestModeInfo.IsFiltered || !exact || sv.Test == "" {
		return false
	}
	isSession := m.TestModeInfo.Lifetime == models.LifetimeSession ||
		(m.Spec.Metadata != nil && m.Spec.Metadata[models.MetadataLifetimeKey] == models.MetadataLifetimeSession)
	if !isSession {
		return false
	}
	if isTDSLogin7Mock(m) || isTDSPreloginMock(m) {
		return false
	}
	if integrations.InBackground(db, m.Name) ||
		integrations.IsWorkerScopeMock(db, m.Name) ||
		integrations.MappedToOtherTest(db, m.Name) {
		return false
	}
	if sched != nil {
		return mockInOpenTestWindowWithSched(sv, exact, sched, m)
	}
	if sv.Start.IsZero() || sv.End.IsZero() {
		return false
	}
	place := models.PlaceOf(m)
	if place.IsZero() {
		return false
	}
	qStart := sv.Start.Add(-models.MockWindowEdgeSkew)
	qEnd := sv.End.Add(models.MockWindowEdgeSkew)
	return !place.Before(qStart) && !place.After(qEnd)
}

func isGenericOpenTestOwnedSessionCandidate(db integrations.MockMemDb, m *models.Mock) bool {
	if db == nil || m == nil {
		return false
	}
	sv, exact := integrations.SequenceViewOf(db)
	sched := integrations.RecordedWindowScheduleOf(db)
	return isGenericOpenTestOwnSessionMock(db, sv, exact, sched, m)
}

func isGenericOpenTestOwnedMock(db integrations.MockMemDb, m *models.Mock) bool {
	if db == nil || m == nil {
		return false
	}
	if integrations.OwnedByOpenTest(db, m) {
		return true
	}
	sv, exact := integrations.SequenceViewOf(db)
	sched := integrations.RecordedWindowScheduleOf(db)
	return isGenericOpenTestOwnSessionMock(db, sv, exact, sched, m)
}

func genericMockPlaceEarlier(a, b *models.Mock) bool {
	if a == nil || b == nil {
		return false
	}
	pa := models.PlaceOf(a)
	pb := models.PlaceOf(b)
	if pa.IsZero() || pb.IsZero() {
		return false
	}
	return pa.Before(pb)
}

type genericBareReceiptBucket struct {
	bucket       []*models.Mock
	promotedMode int
	alreadySpent bool
}

// pickOutsideBareReceiptExact selects the exact-matching bare-receipt write
// recording for a pause/gap call across all candidate buckets (including
// already-spent recordings of the present pause so an exhausted pause repeats
// its own last receipt and never borrows from another pause):
//   - If all eligible literal-exact recordings of the call carry identical bare
//     receipts, returns the first (preferring the present pause) with
//     leaveUnspent=true so it always confirms without consuming any recording.
//   - If eligible literal-exact bare-receipt recordings carry differing
//     receipts (such as a cleanup loop returning row counts 3, 2, 0), steps
//     through the present pause's unused recordings in recorded order (each
//     once), then repeats the present pause's last receipt once spent; if the
//     present pause has none, borrows another pause's last receipt with
//     leaveUnspent=true so that pause remains unspent.
func pickOutsideBareReceiptExactMulti(
	mockDb integrations.MockMemDb,
	buckets []genericBareReceiptBucket,
	req *sentRequest,
	refused map[any]struct{},
	cache *genericOutsideCache,
	appStartCutoff time.Time,
	skipOwned bool,
) (chosen *models.Mock, leaveUnspent bool, handled bool) {
	if len(buckets) == 0 || req == nil {
		return nil, false, false
	}
	isUsedFn := func(m *models.Mock, alreadySpent bool) bool {
		if m == nil {
			return false
		}
		if alreadySpent {
			return true
		}
		if cache != nil && cache.isUsed(m.Name) {
			return true
		}
		return integrations.IsRecordingUsed(mockDb, m) || isOutsideServedOnDB(mockDb, m) || wasBgMockServed(mockDb, m)
	}
	type bareMatch struct {
		m    *models.Mock
		used bool
	}
	var matches []bareMatch
	seenPtr := make(map[*models.Mock]struct{}, 8)
	seenName := make(map[string]struct{}, 8)
	for _, spec := range buckets {
		for _, m := range spec.bucket {
			if m == nil || (cache != nil && cache.isDeleted(m.Name)) {
				continue
			}
			if _, dup := seenPtr[m]; dup {
				continue
			}
			if m.Name != "" {
				if _, dup := seenName[m.Name]; dup {
					continue
				}
			}
			if refused != nil {
				if _, skip := refused[genericRefusedKey(m)]; skip {
					continue
				}
			}
			if spec.promotedMode != 0 && cache != nil {
				prom := cache.isPromoted(m.Name)
				if (spec.promotedMode == 1 && prom) || (spec.promotedMode == 2 && !prom) {
					continue
				}
			}
			if skipOwned && outsideMockOwnedByTest(mockDb, m) {
				continue
			}
			if !req.isRecorded(m.Spec.GenericRequests, nil, true) {
				continue
			}
			if models.IsMessageDelivery(m) || !genericMockIsBareReceipt(m) {
				return nil, false, false
			}
			seenPtr[m] = struct{}{}
			if m.Name != "" {
				seenName[m.Name] = struct{}{}
			}
			matches = append(matches, bareMatch{m: m, used: isUsedFn(m, spec.alreadySpent)})
		}
	}
	if len(matches) == 0 {
		return nil, false, false
	}
	sort.SliceStable(matches, func(i, j int) bool {
		pi := models.PlaceOf(matches[i].m)
		pj := models.PlaceOf(matches[j].m)
		if !pi.Equal(pj) {
			return pi.Before(pj)
		}
		if matches[i].m.TestModeInfo.SortOrder != matches[j].m.TestModeInfo.SortOrder {
			return matches[i].m.TestModeInfo.SortOrder < matches[j].m.TestModeInfo.SortOrder
		}
		return matches[i].m.Name < matches[j].m.Name
	})
	allSame := true
	firstResp := matches[0].m.Spec.GenericResponses
	for _, bm := range matches[1:] {
		if !sameGenericResponses(firstResp, bm.m.Spec.GenericResponses) {
			allSame = false
			break
		}
	}
	rootDb := unwrapGenericRootDB(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	curP, schedP, hasP := integrations.CurrentPauseIndex(rootDb)
	inCurPause := func(m *models.Mock) bool {
		if !appStartCutoff.IsZero() {
			return isBeforeAppStartCutoff(m, appStartCutoff)
		}
		if hasP && schedP != nil {
			rp, placed := integrations.RecordingPauseIndex(schedP, m)
			return placed && rp == curP
		}
		return true
	}
	if allSame {
		return nil, false, false
	}
	// Differing bare receipts (e.g. cleanup loop row counts 3, 2, 0).
	var curMatches []bareMatch
	for _, bm := range matches {
		if genericMockSpendsAsS12Pool(mockDb, bm.m) {
			continue
		}
		if inCurPause(bm.m) {
			curMatches = append(curMatches, bm)
		}
	}
	if len(curMatches) > 0 {
		for _, bm := range curMatches {
			if !bm.used {
				return bm.m, false, true
			}
		}
		return curMatches[len(curMatches)-1].m, true, true
	}
	// Present pause has no matching recordings: borrow another pause's last
	// receipt and leave it unspent there.
	if hasP && schedP != nil {
		targetPause, targetPlaced := integrations.RecordingPauseIndex(schedP, matches[0].m)
		lastOfPause := matches[0].m
		if targetPlaced {
			for _, bm := range matches[1:] {
				if rp, placed := integrations.RecordingPauseIndex(schedP, bm.m); placed && rp == targetPause {
					lastOfPause = bm.m
				}
			}
		}
		return lastOfPause, true, true
	}
	return matches[len(matches)-1].m, true, true
}

// pickOutsideGenericExact picks the next exact-matching recording (including
// released mock.Noise skipped pieces) from a bucket sorted ascending by
// (ReqTimestampMock, SortOrder, Name): unused recordings first in ascending
// order; once all matching recordings are used, the newest recording repeats.
func pickOutsideGenericExact(snap *genericOutsideSnapshot, bucket []*models.Mock, req *sentRequest, refused map[any]struct{}, cache *genericOutsideCache, promotedMode int, appStartCutoff time.Time, skip func(*models.Mock) bool) *models.Mock {
	if len(bucket) == 0 {
		return nil
	}
	return pickOutsideGenericExactWithCursorKey(snap, bucket, genericBucketCursorKey{first: bucket[0]}, req, refused, cache, promotedMode, appStartCutoff, skip)
}

func pickOutsideGenericExactWithCursorKey(snap *genericOutsideSnapshot, bucket []*models.Mock, cursorKey genericBucketCursorKey, req *sentRequest, refused map[any]struct{}, cache *genericOutsideCache, promotedMode int, appStartCutoff time.Time, skip func(*models.Mock) bool) *models.Mock {
	if len(bucket) == 0 {
		return nil
	}
	var reqTDSByte byte
	if req != nil && len(req.pieces) == 1 && len(req.pieces[0]) >= 8 {
		b := req.pieces[0][0]
		if b == 0x01 || b == 0x03 || b == 0x10 || b == 0x12 {
			reqTDSByte = b
		}
	}
	matchExact := func(m *models.Mock) bool {
		if reqTDSByte != 0 {
			if recRaw, okR := mockRecordedRawBounded(m); !okR || len(recRaw) < 8 || recRaw[0] != reqTDSByte {
				return false
			}
		}
		if genericMockHasRequestMask(m) && len(m.Noise) > 0 {
			nc := util.NewNoiseChecker(m.Noise)
			return req.isRecorded(m.Spec.GenericRequests, nc, false) || req.isRecordedMasked(m.Spec.GenericRequests, nc)
		}
		return req.isRecorded(m.Spec.GenericRequests, nil, true)
	}
	eligible := func(m *models.Mock) bool {
		if m == nil || cache.isDeleted(m.Name) {
			return false
		}
		if _, skipRef := refused[genericRefusedKey(m)]; skipRef {
			return false
		}
		if promotedMode != 0 {
			prom := cache.isPromoted(m.Name)
			if (promotedMode == 1 && prom) || (promotedMode == 2 && !prom) {
				return false
			}
		}
		return true
	}
	acceptMatch := func(m *models.Mock) bool {
		if !matchExact(m) {
			return false
		}
		return skip == nil || !skip(m)
	}
	if !appStartCutoff.IsZero() {
		start := cache.getBucketCursor(snap, cursorKey)
		if start > len(bucket) {
			start = len(bucket)
		}
		advancing := true
		newStart := start
		for i := start; i < len(bucket); i++ {
			m := bucket[i]
			if m == nil || cache.isDeleted(m.Name) || cache.isUsed(m.Name) {
				if advancing && isBeforeAppStartCutoff(m, appStartCutoff) {
					newStart = i + 1
				}
				continue
			}
			if !isBeforeAppStartCutoff(m, appStartCutoff) {
				advancing = false
				continue
			}
			advancing = false
			if !eligible(m) {
				continue
			}
			if acceptMatch(m) {
				if newStart > start {
					cache.advanceBucketCursor(snap, cursorKey, newStart)
				}
				return m
			}
		}
		if newStart > start {
			cache.advanceBucketCursor(snap, cursorKey, newStart)
		}
		for i := len(bucket) - 1; i >= 0; i-- {
			m := bucket[i]
			if !eligible(m) || !isBeforeAppStartCutoff(m, appStartCutoff) {
				continue
			}
			if acceptMatch(m) {
				return m
			}
		}
		for _, m := range bucket {
			if !eligible(m) || cache.isUsed(m.Name) || isBeforeAppStartCutoff(m, appStartCutoff) {
				continue
			}
			if acceptMatch(m) {
				return m
			}
		}
		for i := len(bucket) - 1; i >= 0; i-- {
			m := bucket[i]
			if !eligible(m) || isBeforeAppStartCutoff(m, appStartCutoff) {
				continue
			}
			if acceptMatch(m) {
				return m
			}
		}
		return nil
	}
	start := cache.getBucketCursor(snap, cursorKey)
	if start > len(bucket) {
		start = len(bucket)
	}
	advancing := true
	newStart := start
	for i := start; i < len(bucket); i++ {
		m := bucket[i]
		if m == nil || cache.isDeleted(m.Name) || cache.isUsed(m.Name) {
			if advancing {
				newStart = i + 1
			}
			continue
		}
		advancing = false
		if !eligible(m) {
			continue
		}
		if acceptMatch(m) {
			if newStart > start {
				cache.advanceBucketCursor(snap, cursorKey, newStart)
			}
			return m
		}
	}
	if newStart > start {
		cache.advanceBucketCursor(snap, cursorKey, newStart)
	}
	for i := len(bucket) - 1; i >= 0; i-- {
		m := bucket[i]
		if !eligible(m) {
			continue
		}
		if acceptMatch(m) {
			return m
		}
	}
	return nil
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
	if ep, ok := integrations.StagingEpochOf(db); ok && ep != 0 {
		return ep
	}
	if r, ok := db.(integrations.StagedStartupReader); ok {
		if gen := r.StagedStartupGeneration(); gen != 0 {
			return gen
		}
	}
	return 0
}

type genericMaskedNoticeSlot struct{}

type genericOutsideLimitNoticeSlot struct{}

var genericFallbackLimitNotice = struct {
	mu   sync.Mutex
	seen map[fallbackNoticeKey]struct{}
}{
	seen: make(map[fallbackNoticeKey]struct{}),
}

func claimFallbackLimitNotice(db integrations.MockMemDb, epoch uint64) bool {
	store := pointerKey(db)
	key := fallbackNoticeKey{kind: 3, store: store, epoch: epoch}
	if epoch != 0 {
		key.kind = 1
	} else if sv, ok := integrations.SequenceViewOf(db); ok && sv.Cursor != nil {
		if ck := pointerKey(sv.Cursor); ck != nil {
			key = fallbackNoticeKey{kind: 2, store: store, cursor: ck}
		}
	}
	genericFallbackLimitNotice.mu.Lock()
	defer genericFallbackLimitNotice.mu.Unlock()
	if len(genericFallbackLimitNotice.seen) >= 256 {
		genericFallbackLimitNotice.seen = make(map[fallbackNoticeKey]struct{})
	}
	if _, already := genericFallbackLimitNotice.seen[key]; already {
		return false
	}
	genericFallbackLimitNotice.seen[key] = struct{}{}
	return true
}

// noteGenericOutsideWriteLimitServe emits ONE Info notice per test set epoch
// when matchOutsideChangedWrite stops early at the scan work/abort limit and
// answers from already-collected fitting recordings, logging subsequent hits
// at Debug.
func noteGenericOutsideWriteLimitServe(logger *zap.Logger, db integrations.MockMemDb, shapeKey, mockName string, fitsCount int) {
	if logger == nil {
		return
	}
	if shapeKey == "" {
		shapeKey = "generic_write"
	}
	epoch := outsideNoticeEpoch(db)
	var first bool
	if kept, ok := integrations.Keep(genericKeepDB(db), genericOutsideLimitNoticeSlot{}, func() any {
		return &outsideNoticeState{}
	}); ok {
		first = kept.(*outsideNoticeState).claim(epoch)
	} else {
		first = claimFallbackLimitNotice(db, epoch)
	}
	if first {
		logger.Info("generic: outside changed-write scan reached limit; answered from partial fits (one notice per test set; further hits logged at debug)",
			zap.String("shape", shapeKey),
			zap.String("mock", mockName),
			zap.Int("fits", fitsCount))
		return
	}
	logger.Debug("generic: outside changed-write scan reached limit; answered from partial fits",
		zap.String("shape", shapeKey),
		zap.String("mock", mockName),
		zap.Int("fits", fitsCount))
}

var genericFallbackMaskedNotice = struct {
	mu   sync.Mutex
	seen map[fallbackNoticeKey]struct{}
}{
	seen: make(map[fallbackNoticeKey]struct{}),
}

func claimFallbackMaskedNotice(db integrations.MockMemDb, epoch uint64) bool {
	store := pointerKey(db)
	key := fallbackNoticeKey{kind: 3, store: store, epoch: epoch}
	if epoch != 0 {
		key.kind = 1
	} else if sv, ok := integrations.SequenceViewOf(db); ok && sv.Cursor != nil {
		if ck := pointerKey(sv.Cursor); ck != nil {
			key = fallbackNoticeKey{kind: 2, store: store, cursor: ck}
		}
	}
	genericFallbackMaskedNotice.mu.Lock()
	defer genericFallbackMaskedNotice.mu.Unlock()
	if len(genericFallbackMaskedNotice.seen) >= 256 {
		genericFallbackMaskedNotice.seen = make(map[fallbackNoticeKey]struct{})
	}
	if _, already := genericFallbackMaskedNotice.seen[key]; already {
		return false
	}
	genericFallbackMaskedNotice.seen[key] = struct{}{}
	return true
}

// noteGenericMaskedServe emits ONE Info notice per test set (recording name
// only, never values) the first time a call is answered through a masked
// recording, and logs subsequent masked matches at Debug.
func noteGenericMaskedServe(logger *zap.Logger, db integrations.MockMemDb, mockName string) {
	if logger == nil {
		return
	}
	epoch := outsideNoticeEpoch(db)
	var first bool
	if kept, ok := integrations.Keep(genericKeepDB(db), genericMaskedNoticeSlot{}, func() any {
		return &outsideNoticeState{}
	}); ok {
		first = kept.(*outsideNoticeState).claim(epoch)
	} else {
		first = claimFallbackMaskedNotice(db, epoch)
	}
	if first {
		logger.Info("generic: call matched through masked value (one notice per test set; further matches logged at debug)",
			zap.String("mock", mockName))
		return
	}
	logger.Debug("generic: call matched through masked value",
		zap.String("mock", mockName))
}

// noteGenericMarkedFieldDiff emits a shared marked-field diff notice (field
// name only; non-date values are never stored) when a Generic call is served
// through a noise-marked recording under partial marking or >=5-word text.
func noteGenericMarkedFieldDiff(db integrations.MockMemDb, served *models.Mock, reqBuff [][]byte, markedCount, totalOfKind int) {
	if db == nil || served == nil {
		return
	}
	var recText string
	for _, p := range served.Spec.GenericRequests {
		if len(p.Message) > 0 && len(p.Message[0].Data) > 0 {
			recText = p.Message[0].Data
			break
		}
	}
	var liveText string
	for _, chunk := range reqBuff {
		if len(chunk) > 0 {
			liveText = string(chunk)
			break
		}
	}
	integrations.RecordMarkedFieldDiffNotice(db, "generic", served.Name, "payload", recText, liveText, markedCount, totalOfKind)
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
	if kept, ok := integrations.Keep(genericKeepDB(db), genericOutsideNoticeSlot{}, func() any {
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

// noteGenericOutsideWriteServe emits ONE Info notice per call shape per set
// epoch when an outside-of-test changed write is answered by an unused
// recording belonging to no test, logging subsequent serves at Debug.
func noteGenericOutsideWriteServe(logger *zap.Logger, db integrations.MockMemDb, shapeKey, mockName string) {
	if logger == nil {
		return
	}
	if shapeKey == "" {
		shapeKey = "generic_write"
	}
	if echo, epoch, _, _ := getGenericDynamicEcho(db); echo != nil {
		if echo.claimOutsideWriteNotice(epoch, shapeKey) {
			logger.Info("generic: changed write outside every test answered by unused unowned recording",
				zap.String("shape", shapeKey),
				zap.String("mock", mockName))
			return
		}
		logger.Debug("generic: changed write outside every test answered by unused unowned recording",
			zap.String("shape", shapeKey),
			zap.String("mock", mockName))
		return
	}
	noteGenericOutsideServe(logger, db, mockName)
}

// noteGenericOutsideEqualWriteRepeat emits ONE Info notice per request shape
// per set epoch when a repeated equal write outside any open test is answered
// by the last own recording in default mode.
func noteGenericOutsideEqualWriteRepeat(logger *zap.Logger, db integrations.MockMemDb, shapeKey, mockName string) {
	if logger == nil {
		return
	}
	if shapeKey == "" {
		shapeKey = "generic_write"
	}
	if echo, epoch, _, _ := getGenericDynamicEcho(db); echo != nil {
		if echo.claimOutsideWriteNotice(epoch, "eq_repeat:"+shapeKey) {
			logger.Info("generic: repeated equal write outside test answered by last own recording",
				zap.String("shape", shapeKey),
				zap.String("mock", mockName))
			return
		}
		logger.Debug("generic: repeated equal write outside test answered by last own recording",
			zap.String("shape", shapeKey),
			zap.String("mock", mockName))
		return
	}
	noteGenericOutsideServe(logger, db, mockName)
}

// noteGenericOutsideSecondLookServe emits ONE Info notice per request shape
// per set epoch when an outside-of-test call is answered non-consumingly by
// released selection after strict outside selection finds nothing.
func noteGenericOutsideSecondLookServe(logger *zap.Logger, db integrations.MockMemDb, shapeKey, mockName string) {
	if logger == nil {
		return
	}
	if shapeKey == "" {
		shapeKey = "generic_write"
	}
	if echo, epoch, _, _ := getGenericDynamicEcho(db); echo != nil {
		if echo.claimOutsideWriteNotice(epoch, shapeKey) {
			logger.Info("generic: call outside every test answered non-consumingly by second look",
				zap.String("shape", shapeKey),
				zap.String("mock", mockName))
			return
		}
		logger.Debug("generic: call outside every test answered non-consumingly by second look",
			zap.String("shape", shapeKey),
			zap.String("mock", mockName))
		return
	}
	noteGenericOutsideServe(logger, db, mockName)
}
