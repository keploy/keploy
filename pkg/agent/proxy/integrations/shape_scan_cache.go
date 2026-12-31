package integrations

import (
	"context"
	"crypto/sha256"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/models"
)

const (
	// DefaultShapeScanMaxItems is the default per-bucket item ceiling for
	// RunSharedShapeScan / RunSharedPreparedShapeScan when
	// ShapeScanLimits.MaxItems <= 0. Sized so compact prepared summaries
	// (e.g. 6,000 recordings at ~128-256 B each) are governed by
	// DefaultShapeScanMaxBytes (4 MiB) and fit with Complete=true while still
	// bounding 0-byte items. Callers storing full *models.Mock may also pass
	// an explicit smaller MaxItems (e.g. 512).
	DefaultShapeScanMaxItems = 65536

	// DefaultShapeScanMaxBytes is the default per-bucket byte cap (4 MiB) for
	// RunSharedShapeScan / RunSharedPreparedShapeScan when
	// ShapeScanLimits.MaxBytes <= 0.
	DefaultShapeScanMaxBytes int64 = 4 << 20

	// DefaultShapeScanMaxBuckets is the default maximum number of shape buckets
	// cached across ALL keys together on a store when
	// ShapeScanLimits.MaxBuckets <= 0.
	DefaultShapeScanMaxBuckets = 64

	// MaxShapeScanBuckets is the hard upper bound on ShapeScanLimits.MaxBuckets
	// across ALL keys together on a store so even 0-byte truncation markers
	// cannot accumulate without bound.
	MaxShapeScanBuckets = 256

	// DefaultShapeScanMaxTotalBytes is the hard aggregate byte cap (16 MiB)
	// over ALL cached keys together on one store across every shape, Kind,
	// SubKind, and generic type pair [T, S]. Callers may specify a smaller
	// ShapeScanLimits.MaxTotalBytes to tighten the budget further, but cannot
	// exceed DefaultShapeScanMaxTotalBytes.
	DefaultShapeScanMaxTotalBytes int64 = 16 << 20

	// DefaultShapeScanMaxConcurrentBuilds caps concurrent distinct-shape leader
	// scans across a store so a burst of 200 different shapes at once never
	// runs 200 simultaneous disk scans or allocates 200 build buffers at once.
	// Callers sharing the same key still coalesce on singleflight without
	// consuming additional build slots.
	DefaultShapeScanMaxConcurrentBuilds = 4

	// DefaultShapeScanMaxConcurrentStream is the default concurrency cap for
	// AcquireShapeScanStreamSlot when a truncated bucket falls back to bounded
	// streaming.
	DefaultShapeScanMaxConcurrentStream = 4

	maxShapeScanWaitRetries = 2

	// minShapeScanItemBytes floors per-emitted-item byte accounting so even
	// compact or 0-byte items cannot bypass MaxBytes / MaxTotalBytes.
	minShapeScanItemBytes int64 = 64

	// approxMockMinHeapBytes matches UnfilteredWindow / DiskMocks' conservative
	// Go-heap estimate (~3 KiB minimum or 4.5x stored record size).
	approxMockMinHeapBytes int64 = 3072
)

// ShapeScanKey identifies one cached scan bucket within a store snapshot.
//
// Callers MUST include in Shape every parameter that restricts or alters the
// underlying scan (such as method/route/path, X-Amz-Target, coarse-key flags,
// host, redaction/noise/proven mode, or stream-vs-pool scope), joined
// unambiguously so distinct scan subsets cannot collide. Shape is SHA-256
// hashed before storing so raw headers, tokens, or paths never stay in cache
// memory.
type ShapeScanKey struct {
	// Kind is the exact recording kind scanned (models.HTTP, models.HTTP2,
	// models.GRPC_EXPORT, models.Mongo, models.GENERIC, etc.). An empty Kind
	// disables caching and runs build directly with limits enforced.
	Kind models.Kind

	// SubKind lets one protocol keep disjoint scan spaces (e.g. second-look vs
	// giant-cohort vs mismatch-report) without colliding in Shape.
	SubKind uint8

	// Shape is the caller's unambiguous canonical scan key (hashed with
	// SHA-256). An empty Shape disables caching and runs build directly.
	Shape string
}

// ShapeScanLimits bounds one cached bucket and the store-wide cache table.
// Non-positive fields fall back to the DefaultShapeScan* constants.
// MaxTotalBytes is clamped to DefaultShapeScanMaxTotalBytes (hard limit over
// ALL keys together on the store), MaxBytes is clamped to MaxTotalBytes, and
// MaxBuckets is clamped to MaxShapeScanBuckets.
type ShapeScanLimits struct {
	MaxItems      int
	MaxBytes      int64
	MaxBuckets    int
	MaxTotalBytes int64

	// UseStructuralOutsideRevision keys per-Kind invalidation on
	// OutsidePoolStructuralRevision instead of OutsidePoolRevision so pure
	// off-heap admits do not wipe cached cohort scans that do not depend on
	// admit-only mutations. Leave false (default) for callers whose scanned
	// view changes on outside-pool admits.
	UseStructuralOutsideRevision bool

	// SetWide keys caching solely on the immutable recorded set and rules
	// generations (recGen, rulesGen) -- never on curPause, inOpenTest, openTest,
	// beforeFirst, stageGen, or outsideRev. SetWide buckets survive every test
	// open/close, pause advance, and per-kind revision bump inside the same
	// recorded set, and are dropped immediately when recGen or rulesGen moves
	// or the store closes/restages to a new set.
	SetWide bool
}

func (l ShapeScanLimits) normalized() ShapeScanLimits {
	if l.MaxItems <= 0 {
		l.MaxItems = DefaultShapeScanMaxItems
	}
	if l.MaxBytes <= 0 {
		l.MaxBytes = DefaultShapeScanMaxBytes
	}
	if l.MaxBuckets <= 0 {
		l.MaxBuckets = DefaultShapeScanMaxBuckets
	}
	if l.MaxBuckets > MaxShapeScanBuckets {
		l.MaxBuckets = MaxShapeScanBuckets
	}
	if l.MaxTotalBytes <= 0 || l.MaxTotalBytes > DefaultShapeScanMaxTotalBytes {
		l.MaxTotalBytes = DefaultShapeScanMaxTotalBytes
	}
	if l.MaxBytes > l.MaxTotalBytes {
		l.MaxBytes = l.MaxTotalBytes
	}
	return l
}

// ShapeScanResult is the immutable result of RunSharedShapeScan.
//
// Invariant: whenever Truncated is true, Complete is ALWAYS false. A truncated
// result NEVER proves "never recorded"; callers must fall back to direct exact
// lookup or bounded streaming rather than refusing solely from Items.
type ShapeScanResult[T any] struct {
	// Items is the read-only slice of scanned items, clipped so cap == len.
	// Callers must never mutate elements; appending allocates a fresh backing
	// array and cannot corrupt the cache.
	Items []T

	// TotalBytes is the sum of approxBytes reported for Items.
	TotalBytes int64

	// Complete is true ONLY when build scanned the entire source within
	// MaxItems and MaxBytes with nil error.
	Complete bool

	// Truncated is true when emit stopped at MaxItems or MaxBytes (including
	// when the very first item exceeded MaxBytes). NEVER proves "never
	// recorded".
	Truncated bool
}

// PreparedShapeScanResult is the immutable result of RunSharedPreparedShapeScan.
// It carries both per-recording prepared judge entries (Items, computed once per
// recording while reading) and an optional cohort-level Summary S folded once
// over Items.
//
// Invariant: whenever Truncated is true, Complete is ALWAYS false. A truncated
// result (and its partial Summary) NEVER proves "never recorded".
type PreparedShapeScanResult[T, S any] struct {
	// Items is the read-only slice of prepared per-recording entries, clipped
	// so cap == len. Callers must never mutate elements.
	Items []T

	// Summary is the cohort-level summary folded once over Items while reading.
	// Authoritative across the full cohort ONLY when Complete == true.
	Summary S

	// TotalBytes is the sum of approxBytes reported for Items.
	TotalBytes int64

	// Complete is true ONLY when the entire stream finished within MaxItems and
	// MaxBytes with zero stream/load errors.
	Complete bool

	// Truncated is true when emit stopped at MaxItems or MaxBytes (including
	// when the very first item exceeded MaxBytes). NEVER proves "never
	// recorded".
	Truncated bool
}

// ShapeScanBuilder populates one bucket for the singleflight leader outside
// every cache lock. Call emit(item, approxBytes) for each decoded/prepared item.
// emit returns false as soon as MaxItems or MaxBytes is reached (marking the
// result Truncated=true, Complete=false); build should stop scanning once emit
// returns false. Returning a non-nil error or observing ctx cancellation never
// caches and never shares with waiting callers.
type ShapeScanBuilder[T any] func(ctx context.Context, emit func(item T, approxBytes int64) bool) error

// shapeScanStoreSlot keys the single unified shapeScanStore on each MockMemDb
// so the hard byte limit, bucket limit, FIFO eviction, and concurrent-build
// cap apply across ALL keys, Kinds, SubKinds, and generic type pairs together.
type shapeScanStoreSlot struct{}

// shapeScanTypeTag disambiguates distinct generic (T, S) type pairs inside the
// unified shapeScanStore without splitting the store-wide byte budget.
type shapeScanTypeTag[T, S any] struct{}

type shapeScanSemSlot struct {
	kind models.Kind
}

// shapeScanGlobalSnap captures store-wide snapshot coordinates whose advance
// invalidates all cached buckets across every Kind.
type shapeScanGlobalSnap struct {
	recGen   uint64
	rulesGen uint64
	curPause int
	hasPause bool
}

// shapeScanKindKey separates per-Kind snapshots between full OutsidePoolRevision
// callers and structural-only callers so neither wipes the other's buckets.
type shapeScanKindKey struct {
	kind       models.Kind
	structural bool
}

// shapeScanKindSnap captures per-Kind snapshot coordinates whose advance prunes
// only that Kind's buckets without thrashing other Kinds' warm buckets.
type shapeScanKindSnap struct {
	stageGen   uint64
	outsideRev uint64
}

type shapeScanInternalKey struct {
	typeTag       any
	globalSnap    shapeScanGlobalSnap
	kindSnap      shapeScanKindSnap
	inOpenTest    bool
	openTest      string
	beforeFirst   bool
	kind          models.Kind
	structuralRev bool
	setWide       bool
	subKind       uint8
	maxItems      int
	maxBytes      int64
	shapeHash     [32]byte
}

type shapeScanStoredEntry struct {
	value      any
	totalBytes int64
}

type shapeScanCall struct {
	done         chan struct{}
	entry        any
	ok           bool
	nothingFound bool
}

// shapeScanStore holds all cached shape-scan buckets and in-flight leaders for
// one root MockMemDb across every Kind, SubKind, Shape, and generic type pair.
type shapeScanStore struct {
	mu               sync.Mutex
	hooked           bool
	hasSet           bool
	setRecGen        uint64
	setRulesGen      uint64
	hasGlobal        bool
	globalSnap       shapeScanGlobalSnap
	kindSnaps        map[shapeScanKindKey]shapeScanKindSnap
	buckets          map[shapeScanInternalKey]shapeScanStoredEntry
	order            []shapeScanInternalKey
	totalBytes       int64
	peakTotalBytes   int64
	inFlight         map[shapeScanInternalKey]*shapeScanCall
	activeBuilds     int
	peakActiveBuilds int
	leaderSem        chan struct{}
}

func newShapeScanStore() *shapeScanStore {
	return &shapeScanStore{
		leaderSem: make(chan struct{}, DefaultShapeScanMaxConcurrentBuilds),
	}
}

// ShapeScanStoreStats exposes store-wide accounting for tests and diagnostics.
type ShapeScanStoreStats struct {
	Buckets          int
	TotalBytes       int64
	PeakTotalBytes   int64
	ActiveBuilds     int
	PeakActiveBuilds int
}

// InspectShapeScanStoreStats returns a point-in-time snapshot of the unified
// shape-scan cache accounting on db (or zero values when uninitialized).
func InspectShapeScanStoreStats(db MockMemDb) ShapeScanStoreStats {
	base := unwrapShapeScanBase(db)
	if base == nil {
		return ShapeScanStoreStats{}
	}
	raw, kept := Keep(base, shapeScanStoreSlot{}, func() any {
		return newShapeScanStore()
	})
	if !kept {
		return ShapeScanStoreStats{}
	}
	store, ok := raw.(*shapeScanStore)
	if !ok || store == nil {
		return ShapeScanStoreStats{}
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	return ShapeScanStoreStats{
		Buckets:          len(store.buckets),
		TotalBytes:       store.totalBytes,
		PeakTotalBytes:   store.peakTotalBytes,
		ActiveBuilds:     store.activeBuilds,
		PeakActiveBuilds: store.peakActiveBuilds,
	}
}

func (s *shapeScanStore) clearLocked() {
	s.hooked = false
	s.hasSet = false
	s.setRecGen = 0
	s.setRulesGen = 0
	s.hasGlobal = false
	s.globalSnap = shapeScanGlobalSnap{}
	s.kindSnaps = nil
	s.buckets = nil
	s.order = nil
	s.totalBytes = 0
	s.inFlight = nil
}

func (s *shapeScanStore) clearNonSetWideLocked() {
	s.hasGlobal = false
	s.globalSnap = shapeScanGlobalSnap{}
	s.kindSnaps = nil
	if len(s.buckets) > 0 {
		for k, entry := range s.buckets {
			if !k.setWide {
				s.totalBytes -= entry.totalBytes
				delete(s.buckets, k)
			}
		}
		if s.totalBytes < 0 {
			s.totalBytes = 0
		}
	}
	if len(s.order) > 0 {
		kept := s.order[:0]
		for _, k := range s.order {
			if k.setWide {
				kept = append(kept, k)
			}
		}
		for i := len(kept); i < len(s.order); i++ {
			s.order[i] = shapeScanInternalKey{}
		}
		if len(kept) == 0 {
			s.order = nil
		} else {
			s.order = kept
		}
	}
	if len(s.inFlight) > 0 {
		for k := range s.inFlight {
			if !k.setWide {
				delete(s.inFlight, k)
			}
		}
	}
}

func (s *shapeScanStore) onRestaged(base MockMemDb) bool {
	curRec, hasRec := RecordedSetGenOf(base)
	curEpoch, hasEpoch := StagingEpochOf(base)
	curRules := models.MockRulesGeneration()
	curValid := hasRec && curRec != 0 && KeptGeneration(curRec) &&
		(!hasEpoch || (curEpoch != 0 && KeptGeneration(curEpoch)))
	rearm := false
	s.mu.Lock()
	s.hooked = false
	switch {
	case !curValid:
		s.clearLocked()
	case s.isOlderSetLocked(curRec, curRules):
		// Store already advanced past our pre-lock snapshot; preserve the newer
		// set and keep the hook armed if it holds cached or in-flight entries.
		rearm = len(s.buckets) > 0 || len(s.inFlight) > 0
	case s.hasSet && curRec == s.setRecGen && curRules == s.setRulesGen:
		s.clearNonSetWideLocked()
		rearm = len(s.buckets) > 0 || len(s.inFlight) > 0
	default:
		s.clearLocked()
	}
	s.mu.Unlock()
	return rearm
}

func (s *shapeScanStore) clearIfSetStale(base MockMemDb) bool {
	curRec, hasRec := RecordedSetGenOf(base)
	curEpoch, hasEpoch := StagingEpochOf(base)
	curRules := models.MockRulesGeneration()
	curValid := hasRec && curRec != 0 && KeptGeneration(curRec) &&
		(!hasEpoch || (curEpoch != 0 && KeptGeneration(curEpoch)))
	s.mu.Lock()
	if !s.hasSet {
		s.mu.Unlock()
		return true
	}
	if curValid && s.isOlderSetLocked(curRec, curRules) {
		s.mu.Unlock()
		return false
	}
	if !curValid || curRec != s.setRecGen || curRules != s.setRulesGen {
		s.clearLocked()
		s.mu.Unlock()
		return true
	}
	s.mu.Unlock()
	return false
}

func (s *shapeScanStore) armWhenRestaged(base MockMemDb) {
	const (
		armInCall     int32 = 0
		armSuppressed int32 = 1
		armDone       int32 = 2
		maxSyncRearms       = 4
	)
	for attempt := 0; attempt < maxSyncRearms; attempt++ {
		s.mu.Lock()
		if s.hooked {
			s.mu.Unlock()
			return
		}
		s.hooked = true
		s.mu.Unlock()
		// Always register WhenRestaged outside s.mu to avoid lock-order inversion
		// with store locks (e.g. MockManager.swapMu).
		var state atomic.Int32
		WhenRestaged(base, shapeScanStoreSlot{}, func() {
			if !s.onRestaged(base) {
				return
			}
			// If WhenRestaged has not yet returned on the registering goroutine
			// (synchronous re-entry or async mid-set slide before CAS to armDone),
			// hand re-arm off to the caller loop rather than dropping it.
			if state.CompareAndSwap(armInCall, armSuppressed) || state.Load() == armSuppressed {
				return
			}
			s.armWhenRestaged(base)
		})
		suppressed := !state.CompareAndSwap(armInCall, armDone)
		if s.clearIfSetStale(base) {
			return
		}
		if !suppressed {
			return
		}
	}
	// If WhenRestaged repeatedly fired synchronously with sameSet==true, fail
	// closed so cached SetWide buckets can never survive unhooked past Close().
	s.mu.Lock()
	if !s.hooked {
		s.clearLocked()
	}
	s.mu.Unlock()
}

func (s *shapeScanStore) isOlderSetLocked(recGen, rulesGen uint64) bool {
	if !s.hasSet {
		return false
	}
	if recGen != s.setRecGen {
		return recGen < s.setRecGen
	}
	return rulesGen < s.setRulesGen
}

func (s *shapeScanStore) isOlderGlobalLocked(g shapeScanGlobalSnap) bool {
	if !s.hasGlobal {
		return false
	}
	if g.recGen != s.globalSnap.recGen {
		return g.recGen < s.globalSnap.recGen
	}
	if g.rulesGen != s.globalSnap.rulesGen {
		return g.rulesGen < s.globalSnap.rulesGen
	}
	if s.globalSnap.hasPause && g.hasPause && g.curPause != s.globalSnap.curPause {
		return g.curPause < s.globalSnap.curPause
	}
	return false
}

func (s *shapeScanStore) isOlderKindLocked(kk shapeScanKindKey, ks shapeScanKindSnap) bool {
	cur, ok := s.kindSnaps[kk]
	if !ok {
		return false
	}
	if ks.stageGen != cur.stageGen {
		return ks.stageGen < cur.stageGen
	}
	return ks.outsideRev < cur.outsideRev
}

func (s *shapeScanStore) resetSetLocked(recGen, rulesGen uint64) {
	s.hasSet = true
	s.setRecGen = recGen
	s.setRulesGen = rulesGen
	s.hasGlobal = false
	s.globalSnap = shapeScanGlobalSnap{}
	s.kindSnaps = nil
	s.buckets = nil
	s.order = nil
	s.totalBytes = 0
	s.inFlight = nil
}

func (s *shapeScanStore) resetPauseLocked(g shapeScanGlobalSnap) {
	s.clearNonSetWideLocked()
	s.hasGlobal = true
	s.globalSnap = g
}

func (s *shapeScanStore) resetKindLocked(kk shapeScanKindKey, ks shapeScanKindSnap) {
	if s.kindSnaps == nil {
		s.kindSnaps = make(map[shapeScanKindKey]shapeScanKindSnap, 4)
	}
	s.kindSnaps[kk] = ks
	if len(s.buckets) > 0 {
		for k, entry := range s.buckets {
			if !k.setWide && k.kind == kk.kind && k.structuralRev == kk.structural {
				s.totalBytes -= entry.totalBytes
				delete(s.buckets, k)
			}
		}
		if s.totalBytes < 0 {
			s.totalBytes = 0
		}
	}
	if len(s.order) > 0 {
		kept := s.order[:0]
		for _, k := range s.order {
			if k.setWide || k.kind != kk.kind || k.structuralRev != kk.structural {
				kept = append(kept, k)
			}
		}
		for i := len(kept); i < len(s.order); i++ {
			s.order[i] = shapeScanInternalKey{}
		}
		if len(kept) == 0 {
			s.order = nil
		} else {
			s.order = kept
		}
	}
	if len(s.inFlight) > 0 {
		for k := range s.inFlight {
			if !k.setWide && k.kind == kk.kind && k.structuralRev == kk.structural {
				delete(s.inFlight, k)
			}
		}
	}
}

func (s *shapeScanStore) compactOrderLocked() {
	if len(s.order) == 0 {
		s.order = nil
		return
	}
	// Prevent the FIFO slice's backing array from drifting unbounded across
	// thousands of distinct-shape evictions.
	if cap(s.order) > 128 && len(s.order)*2 < cap(s.order) {
		fresh := make([]shapeScanInternalKey, len(s.order))
		copy(fresh, s.order)
		s.order = fresh
	}
}

func (s *shapeScanStore) putBucketLocked(k shapeScanInternalKey, entry shapeScanStoredEntry, lim ShapeScanLimits) {
	capBytes := lim.MaxTotalBytes
	if capBytes > DefaultShapeScanMaxTotalBytes {
		capBytes = DefaultShapeScanMaxTotalBytes
	}
	if entry.totalBytes > capBytes {
		return
	}
	if s.buckets == nil {
		s.buckets = make(map[shapeScanInternalKey]shapeScanStoredEntry, 8)
	}
	if prev, exists := s.buckets[k]; exists {
		s.totalBytes -= prev.totalBytes
		s.buckets[k] = entry
		s.totalBytes += entry.totalBytes
		// If a tighter cap applies now, evict other oldest keys to stay within capBytes.
		for len(s.order) > 0 && s.totalBytes > capBytes {
			evictKey := s.order[0]
			if evictKey == k {
				// Move updated key to the back and try older entries if any.
				if len(s.order) == 1 {
					break
				}
				copy(s.order, s.order[1:])
				s.order[len(s.order)-1] = k
				continue
			}
			s.order[0] = shapeScanInternalKey{}
			s.order = s.order[1:]
			if evicted, ok := s.buckets[evictKey]; ok {
				s.totalBytes -= evicted.totalBytes
				delete(s.buckets, evictKey)
			}
		}
		s.compactOrderLocked()
		if s.totalBytes > s.peakTotalBytes {
			s.peakTotalBytes = s.totalBytes
		}
		return
	}
	for len(s.order) > 0 && (len(s.buckets) >= lim.MaxBuckets || s.totalBytes+entry.totalBytes > capBytes) {
		evictKey := s.order[0]
		s.order[0] = shapeScanInternalKey{}
		s.order = s.order[1:]
		if evicted, ok := s.buckets[evictKey]; ok {
			s.totalBytes -= evicted.totalBytes
			delete(s.buckets, evictKey)
		}
	}
	s.compactOrderLocked()
	if len(s.buckets) >= lim.MaxBuckets || s.totalBytes+entry.totalBytes > capBytes {
		return
	}
	s.buckets[k] = entry
	s.order = append(s.order, k)
	s.totalBytes += entry.totalBytes
	if s.totalBytes > s.peakTotalBytes {
		s.peakTotalBytes = s.totalBytes
	}
}

func unwrapShapeScanBase(db MockMemDb) MockMemDb {
	cur := db
	for i := 0; i < 8 && cur != nil; i++ {
		if u, ok := cur.(rootMockMemDbUnwrapper); ok {
			next := u.RootMockMemDb()
			if next != nil && next != cur {
				cur = next
				continue
			}
		}
		if b, ok := cur.(interface{ BaseMockDb() MockMemDb }); ok {
			next := b.BaseMockDb()
			if next != nil && next != cur {
				cur = next
				continue
			}
		}
		break
	}
	return cur
}

func captureShapeScanKindCoords(db MockMemDb, kind models.Kind, structural bool) (stageGen uint64, hasStage bool, outsideRev uint64, hasOutRev bool) {
	if structural {
		if r, ok := db.(StructuralStagingGenerationReader); ok {
			stageGen, hasStage = r.StructuralStagingGeneration(), true
		} else {
			stageGen, hasStage = StagingGenerationOf(db, kind)
		}
		outsideRev, hasOutRev = OutsidePoolStructuralRevision(db, kind)
		return stageGen, hasStage, outsideRev, hasOutRev
	}
	stageGen, hasStage = StagingGenerationOf(db, kind)
	outsideRev, hasOutRev = OutsidePoolRevision(db, kind)
	return stageGen, hasStage, outsideRev, hasOutRev
}

func captureShapeScanKey[T, S any](db, base MockMemDb, key ShapeScanKey, lim ShapeScanLimits) (shapeScanInternalKey, bool) {
	if db == nil || key.Kind == "" || key.Shape == "" {
		return shapeScanInternalKey{}, false
	}
	recGen, hasRec := RecordedSetGenOf(db)
	if (!hasRec || recGen == 0) && base != nil && base != db {
		recGen, hasRec = RecordedSetGenOf(base)
	}
	if !hasRec || recGen == 0 || !KeptGeneration(recGen) {
		return shapeScanInternalKey{}, false
	}
	if lim.SetWide {
		if se, hasSE := StagingEpochOf(db); hasSE && (se == 0 || !KeptGeneration(se)) {
			return shapeScanInternalKey{}, false
		}
		return shapeScanInternalKey{
			typeTag: shapeScanTypeTag[T, S]{},
			globalSnap: shapeScanGlobalSnap{
				recGen:   recGen,
				rulesGen: models.MockRulesGeneration(),
			},
			kind:      key.Kind,
			setWide:   true,
			subKind:   key.SubKind,
			maxItems:  lim.MaxItems,
			maxBytes:  lim.MaxBytes,
			shapeHash: sha256.Sum256([]byte(key.Shape)),
		}, true
	}
	stageGen, hasStage, outsideRev, hasOutRev := captureShapeScanKindCoords(db, key.Kind, lim.UseStructuralOutsideRevision)
	if hasStage && !KeptGeneration(stageGen) {
		return shapeScanInternalKey{}, false
	}
	if hasOutRev && (outsideRev == 0 || !KeptGeneration(outsideRev)) {
		return shapeScanInternalKey{}, false
	}
	curPause, _, hasPause := CurrentPauseIndex(db)
	if !hasPause {
		curPause = -1
	}
	openTest := ""
	inOpenTest := false
	if sv, hasSV := SequenceViewOf(db); hasSV && sv.Test != "" {
		openTest = sv.Test
		inOpenTest = true
	}
	return shapeScanInternalKey{
		typeTag: shapeScanTypeTag[T, S]{},
		globalSnap: shapeScanGlobalSnap{
			recGen:   recGen,
			rulesGen: models.MockRulesGeneration(),
			curPause: curPause,
			hasPause: hasPause,
		},
		kindSnap: shapeScanKindSnap{
			stageGen:   stageGen,
			outsideRev: outsideRev,
		},
		inOpenTest:    inOpenTest,
		openTest:      openTest,
		beforeFirst:   MarkCallRound(db).BeforeFirstTest(),
		kind:          key.Kind,
		structuralRev: lim.UseStructuralOutsideRevision,
		subKind:       key.SubKind,
		maxItems:      lim.MaxItems,
		maxBytes:      lim.MaxBytes,
		shapeHash:     sha256.Sum256([]byte(key.Shape)),
	}, true
}

type shapeScanCoreBuilder[T, S any] func(
	ctx context.Context,
	emit func(item T, approxBytes int64) bool,
	summary *S,
) error

func runShapeScanBuildCore[T, S any](
	ctx context.Context,
	lim ShapeScanLimits,
	build shapeScanCoreBuilder[T, S],
) (res PreparedShapeScanResult[T, S], sawAny bool, err error) {
	if ctx != nil && ctx.Err() != nil {
		return PreparedShapeScanResult[T, S]{}, false, ctx.Err()
	}
	var items []T
	var summary S
	var totalBytes int64
	truncated := false
	emit := func(item T, approxBytes int64) bool {
		if truncated {
			return false
		}
		if approxBytes < minShapeScanItemBytes {
			approxBytes = minShapeScanItemBytes
		}
		sawAny = true
		if len(items) >= lim.MaxItems || totalBytes+approxBytes > lim.MaxBytes {
			truncated = true
			return false
		}
		items = append(items, item)
		totalBytes += approxBytes
		return true
	}
	err = build(ctx, emit, &summary)
	if err != nil {
		return PreparedShapeScanResult[T, S]{}, sawAny, err
	}
	if ctx != nil && ctx.Err() != nil {
		return PreparedShapeScanResult[T, S]{}, sawAny, ctx.Err()
	}
	if len(items) > 0 {
		items = items[:len(items):len(items)]
	}
	return PreparedShapeScanResult[T, S]{
		Items:      items,
		Summary:    summary,
		TotalBytes: totalBytes,
		Complete:   !truncated,
		Truncated:  truncated,
	}, sawAny, nil
}

func runShapeScanLeaderCore[T, S any](
	ctx context.Context,
	db, base MockMemDb,
	store *shapeScanStore,
	call *shapeScanCall,
	key ShapeScanKey,
	internalKey shapeScanInternalKey,
	lim ShapeScanLimits,
	build shapeScanCoreBuilder[T, S],
) (PreparedShapeScanResult[T, S], bool, error) {
	published := false
	acquiredSem := false
	defer func() {
		if acquiredSem {
			store.mu.Lock()
			store.activeBuilds--
			store.mu.Unlock()
			<-store.leaderSem
		}
		if !published {
			store.mu.Lock()
			if store.inFlight != nil && store.inFlight[internalKey] == call {
				delete(store.inFlight, internalKey)
			}
			store.mu.Unlock()
			close(call.done)
		}
	}()

	// Cap concurrent distinct-shape builds across the entire store so 200
	// different shapes at once cannot allocate 200 build buffers in parallel.
	if ctx != nil {
		select {
		case store.leaderSem <- struct{}{}:
			acquiredSem = true
		case <-ctx.Done():
			return PreparedShapeScanResult[T, S]{}, false, ctx.Err()
		}
	} else {
		store.leaderSem <- struct{}{}
		acquiredSem = true
	}

	store.mu.Lock()
	store.activeBuilds++
	if store.activeBuilds > store.peakActiveBuilds {
		store.peakActiveBuilds = store.activeBuilds
	}
	store.mu.Unlock()

	res, sawAny, err := runShapeScanBuildCore(ctx, lim, build)

	// Verify store snapshot did not mutate mid-scan before publishing.
	postKey, postOK := captureShapeScanKey[T, S](db, base, key, lim)
	samePost := postOK && postKey == internalKey

	// Never report Complete=true if the snapshot moved mid-scan or limits hit.
	if !samePost || res.Truncated {
		res.Complete = false
	}

	// Share/cache ONLY when build succeeded with at least one observed item
	// (either non-empty Items or an over-MaxBytes Truncated marker where
	// sawAny==true). Never cache or share errors, cancellations, or
	// "nothing found" (!sawAny).
	shareable := err == nil &&
		sawAny &&
		samePost &&
		len(res.Items) <= lim.MaxItems &&
		res.TotalBytes <= lim.MaxBytes
	nothingFound := err == nil && !sawAny

	kk := shapeScanKindKey{kind: internalKey.kind, structural: internalKey.structuralRev}
	store.mu.Lock()
	snapOK := store.hasSet &&
		store.setRecGen == internalKey.globalSnap.recGen &&
		store.setRulesGen == internalKey.globalSnap.rulesGen
	if !internalKey.setWide {
		snapOK = snapOK &&
			store.hasGlobal &&
			store.globalSnap == internalKey.globalSnap &&
			store.kindSnaps != nil &&
			store.kindSnaps[kk] == internalKey.kindSnap
	}
	needRearm := false
	if shareable && snapOK {
		store.putBucketLocked(internalKey, shapeScanStoredEntry{
			value:      res,
			totalBytes: res.TotalBytes,
		}, lim)
		needRearm = !store.hooked && len(store.buckets) > 0
	}
	call.entry = res
	call.ok = shareable
	call.nothingFound = nothingFound
	if store.inFlight != nil && store.inFlight[internalKey] == call {
		delete(store.inFlight, internalKey)
	}
	published = true
	store.mu.Unlock()
	if needRearm {
		defer close(call.done)
		if !store.clearIfSetStale(base) {
			store.armWhenRestaged(base)
		}
		return res, false, err
	}
	close(call.done)

	return res, false, err
}

type shapeScanDirectMark struct {
	recGen        uint64
	hasRec        bool
	rulesGen      uint64
	epochRestaged bool
	stageGen      uint64
	hasStage      bool
	outsideRev    uint64
	hasOutRev     bool
	curPause      int
	hasPause      bool
}

func captureShapeScanDirectMark(db, base MockMemDb, kind models.Kind, lim ShapeScanLimits) shapeScanDirectMark {
	if db == nil {
		return shapeScanDirectMark{}
	}
	recGen, hasRec := RecordedSetGenOf(db)
	if (!hasRec || recGen == 0) && base != nil && base != db {
		recGen, hasRec = RecordedSetGenOf(base)
	}
	if lim.SetWide {
		se, hasSE := StagingEpochOf(db)
		return shapeScanDirectMark{
			recGen:        recGen,
			hasRec:        hasRec,
			rulesGen:      models.MockRulesGeneration(),
			epochRestaged: hasSE && !KeptGeneration(se),
		}
	}
	stageGen, hasStage, outsideRev, hasOutRev := captureShapeScanKindCoords(db, kind, lim.UseStructuralOutsideRevision)
	curPause, _, hasPause := CurrentPauseIndex(db)
	if !hasPause {
		curPause = -1
	}
	return shapeScanDirectMark{
		recGen:     recGen,
		hasRec:     hasRec,
		rulesGen:   models.MockRulesGeneration(),
		stageGen:   stageGen,
		hasStage:   hasStage,
		outsideRev: outsideRev,
		hasOutRev:  hasOutRev,
		curPause:   curPause,
		hasPause:   hasPause,
	}
}

func (m shapeScanDirectMark) isRestaged() bool {
	return m.epochRestaged ||
		(m.hasRec && m.recGen == RestagedGeneration) ||
		(m.hasStage && m.stageGen == RestagedGeneration) ||
		(m.hasOutRev && m.outsideRev == RestagedGeneration)
}

func runShapeScanDirectCore[T, S any](
	ctx context.Context,
	db, base MockMemDb,
	key ShapeScanKey,
	lim ShapeScanLimits,
	build shapeScanCoreBuilder[T, S],
) (PreparedShapeScanResult[T, S], bool, error) {
	preMark := captureShapeScanDirectMark(db, base, key.Kind, lim)
	res, _, err := runShapeScanBuildCore(ctx, lim, build)
	postMark := captureShapeScanDirectMark(db, base, key.Kind, lim)
	if preMark != postMark || preMark.isRestaged() || postMark.isRestaged() {
		res.Complete = false
	}
	return res, false, err
}

func runShapeScanDirectWithSlot[T, S any](
	ctx context.Context,
	db, base MockMemDb,
	store *shapeScanStore,
	key ShapeScanKey,
	lim ShapeScanLimits,
	build shapeScanCoreBuilder[T, S],
) (PreparedShapeScanResult[T, S], bool, error) {
	if ctx != nil {
		select {
		case store.leaderSem <- struct{}{}:
		case <-ctx.Done():
			return PreparedShapeScanResult[T, S]{}, false, ctx.Err()
		}
	} else {
		store.leaderSem <- struct{}{}
	}
	store.mu.Lock()
	store.activeBuilds++
	if store.activeBuilds > store.peakActiveBuilds {
		store.peakActiveBuilds = store.activeBuilds
	}
	store.mu.Unlock()
	defer func() {
		store.mu.Lock()
		store.activeBuilds--
		store.mu.Unlock()
		<-store.leaderSem
	}()
	return runShapeScanDirectCore(ctx, db, base, key, lim, build)
}

func runSharedShapeScanCore[T, S any](
	ctx context.Context,
	db MockMemDb,
	key ShapeScanKey,
	limits ShapeScanLimits,
	build shapeScanCoreBuilder[T, S],
) (PreparedShapeScanResult[T, S], bool, error) {
	if build == nil {
		return PreparedShapeScanResult[T, S]{}, false, nil
	}
	lim := limits.normalized()
	if ctx != nil && ctx.Err() != nil {
		return PreparedShapeScanResult[T, S]{}, false, ctx.Err()
	}
	base := unwrapShapeScanBase(db)
	if base == nil {
		return runShapeScanDirectCore(ctx, db, nil, key, lim, build)
	}
	raw, kept := Keep(base, shapeScanStoreSlot{}, func() any {
		return newShapeScanStore()
	})
	if !kept {
		return runShapeScanDirectCore(ctx, db, base, key, lim, build)
	}
	store, okStore := raw.(*shapeScanStore)
	if !okStore || store == nil {
		return runShapeScanDirectCore(ctx, db, base, key, lim, build)
	}
	store.armWhenRestaged(base)

	for waitRound := 0; waitRound <= maxShapeScanWaitRetries; waitRound++ {
		internalKey, okKey := captureShapeScanKey[T, S](db, base, key, lim)
		if !okKey {
			return runShapeScanDirectWithSlot(ctx, db, base, store, key, lim, build)
		}

		kk := shapeScanKindKey{kind: internalKey.kind, structural: internalKey.structuralRev}
		store.mu.Lock()
		if store.isOlderSetLocked(internalKey.globalSnap.recGen, internalKey.globalSnap.rulesGen) {
			// A straggling heldScope from an older set/rules must not wipe the
			// newer set's warm cache; run directly under slot cap.
			store.mu.Unlock()
			return runShapeScanDirectWithSlot(ctx, db, base, store, key, lim, build)
		}
		if !store.hasSet || store.setRecGen != internalKey.globalSnap.recGen || store.setRulesGen != internalKey.globalSnap.rulesGen {
			store.resetSetLocked(internalKey.globalSnap.recGen, internalKey.globalSnap.rulesGen)
		}
		if !internalKey.setWide {
			if store.isOlderGlobalLocked(internalKey.globalSnap) {
				// A straggling heldScope from an older pause must not wipe the
				// newer pause's warm cache; run directly under slot cap.
				store.mu.Unlock()
				return runShapeScanDirectWithSlot(ctx, db, base, store, key, lim, build)
			}
			if !store.hasGlobal || store.globalSnap != internalKey.globalSnap {
				store.resetPauseLocked(internalKey.globalSnap)
			}
			if store.isOlderKindLocked(kk, internalKey.kindSnap) {
				// A straggling heldScope from an older stageGen/outsideRev for
				// this Kind must not wipe this Kind's newer buckets; run
				// directly under slot cap.
				store.mu.Unlock()
				return runShapeScanDirectWithSlot(ctx, db, base, store, key, lim, build)
			}
			if curKS, hasKS := store.kindSnaps[kk]; !hasKS || curKS != internalKey.kindSnap {
				store.resetKindLocked(kk, internalKey.kindSnap)
			}
		}
		if cached, exists := store.buckets[internalKey]; exists {
			store.mu.Unlock()
			if typed, okType := cached.value.(PreparedShapeScanResult[T, S]); okType {
				return typed, true, nil
			}
			return runShapeScanDirectWithSlot(ctx, db, base, store, key, lim, build)
		}
		if inFlight := store.inFlight[internalKey]; inFlight != nil {
			store.mu.Unlock()
			if ctx != nil {
				select {
				case <-inFlight.done:
				case <-ctx.Done():
					return PreparedShapeScanResult[T, S]{}, false, ctx.Err()
				}
			} else {
				<-inFlight.done
			}
			if inFlight.ok {
				if typed, okType := inFlight.entry.(PreparedShapeScanResult[T, S]); okType {
					return typed, true, nil
				}
			}
			if ctx != nil && ctx.Err() != nil {
				return PreparedShapeScanResult[T, S]{}, false, ctx.Err()
			}
			if inFlight.nothingFound {
				// Leader found nothing: never cache or share "nothing found",
				// and bound concurrent direct scans with leaderSem.
				return runShapeScanDirectWithSlot(ctx, db, base, store, key, lim, build)
			}
			// Leader errored, panicked, or was cancelled: retry so a healthy
			// waiter becomes leader (bounded by maxShapeScanWaitRetries).
			continue
		}

		call := &shapeScanCall{done: make(chan struct{})}
		if store.inFlight == nil {
			store.inFlight = make(map[shapeScanInternalKey]*shapeScanCall, 4)
		}
		store.inFlight[internalKey] = call
		store.mu.Unlock()

		return runShapeScanLeaderCore(ctx, db, base, store, call, key, internalKey, lim, build)
	}

	// Exhausted retries after repeated leader failures: run directly under slot cap.
	return runShapeScanDirectWithSlot(ctx, db, base, store, key, lim, build)
}

// RunSharedShapeScan runs a per-(store, generation, pause, kind, subKind,
// shape) singleflight bounded scan of type T.
//
// Guarantees:
//   - Singleflight with zero I/O under lock: one leader runs build(ctx, emit)
//     outside every cache lock; concurrent callers with the same snapshot and
//     key wait on the leader's channel while respecting their own ctx.
//     build must not recursively call RunSharedShapeScan /
//     RunSharedPreparedShapeScan on the same store.
//   - Hard global memory & concurrency bounds over ALL keys together: enforces
//     MaxItems and MaxBytes per bucket, plus one store-wide hard byte cap
//     (<= DefaultShapeScanMaxTotalBytes, 16 MiB) and bucket cap across ALL
//     keys, Kinds, SubKinds, and generic types together (FIFO eviction), and
//     caps concurrent distinct-shape builds (DefaultShapeScanMaxConcurrentBuilds)
//     so 200 different shapes arriving at once stay strictly bounded in heap.
//   - Never shares "nothing found", errors, or cancellations: when the leader
//     returns an error, is cancelled, panics, or emits 0 items, nothing is
//     cached and waiters wake to run cleanly.
//   - Cut-off safety & lifecycle: whenever MaxItems or MaxBytes is hit
//     (including when the very first item exceeds MaxBytes), Truncated is true
//     and Complete is ALWAYS false (never proves "never recorded"). Cached
//     slices are clipped to cap == len, and WhenRestaged is armed outside the
//     cache lock so restage and Close drop cached references immediately.
func RunSharedShapeScan[T any](
	ctx context.Context,
	db MockMemDb,
	key ShapeScanKey,
	limits ShapeScanLimits,
	build ShapeScanBuilder[T],
) (ShapeScanResult[T], bool, error) {
	if build == nil {
		return ShapeScanResult[T]{}, false, nil
	}
	res, fromCache, err := runSharedShapeScanCore[T, struct{}](
		ctx, db, key, limits,
		func(bctx context.Context, emit func(T, int64) bool, _ *struct{}) error {
			return build(bctx, emit)
		},
	)
	return ShapeScanResult[T]{
		Items:      res.Items,
		TotalBytes: res.TotalBytes,
		Complete:   res.Complete,
		Truncated:  res.Truncated,
	}, fromCache, err
}

// RunSharedPreparedShapeScan runs a singleflight bounded scan that reads each
// recording ONCE via stream(ctx, visit), transforms it ONCE via prepare(m)
// into a compact judge entry T (outside every cache lock), and optionally folds
// each kept entry into a cohort-level Summary S via fold.
//
// Because compact prepared summaries (~128-256 B/recording) are governed by
// MaxBytes (default 4 MiB) rather than a 512-mock cap, a 6,000-recording cohort
// fits completely (~0.8-1.5 MiB) with Complete=true: 200 concurrent callers
// perform 1 disk scan and 1 prepare pass total, never queuing at DiskMocks'
// lock and never re-judging 200 x 6,000 whole recordings. All cached buckets
// share one store-wide hard byte cap (<= DefaultShapeScanMaxTotalBytes, 16 MiB)
// across ALL keys, Kinds, SubKinds, and generic type pairs together.
//
// Any stream or load error aborts without caching or sharing. If prepare
// filters out every recording (0 kept items), nothing is cached or shared.
// Whenever MaxItems or MaxBytes is exceeded, stream stops immediately and
// Truncated=true, Complete=false is returned (never proving "never recorded").
// stream MUST return a non-nil error whenever the underlying iterator stopped
// early without the visitor requesting stop (for example when
// RangeAllRecordedSet returns whole=false); returning nil after an incomplete
// stream would otherwise report Complete=true.
// stream/prepare must not recursively call RunSharedShapeScan /
// RunSharedPreparedShapeScan or AcquireShapeScanStreamSlot on the same store.
func RunSharedPreparedShapeScan[T, S any](
	ctx context.Context,
	db MockMemDb,
	key ShapeScanKey,
	limits ShapeScanLimits,
	stream func(ctx context.Context, visit func(name string, load func() (*models.Mock, error)) bool) error,
	prepare func(m *models.Mock) (item T, approxBytes int64, keep bool),
	fold func(summary *S, item T, approxBytes int64),
) (PreparedShapeScanResult[T, S], bool, error) {
	if stream == nil || prepare == nil {
		return PreparedShapeScanResult[T, S]{}, false, nil
	}
	return runSharedShapeScanCore[T, S](
		ctx, db, key, limits,
		func(bctx context.Context, emit func(T, int64) bool, summary *S) error {
			var loadErr error
			streamErr := stream(bctx, func(_ string, load func() (*models.Mock, error)) bool {
				if bctx != nil && bctx.Err() != nil {
					return false
				}
				m, err := load()
				if err != nil {
					loadErr = err
					return false
				}
				item, sz, keep := prepare(m)
				if !keep {
					return true
				}
				if !emit(item, sz) {
					return false
				}
				if fold != nil {
					fold(summary, item, sz)
				}
				return true
			})
			if loadErr != nil {
				return loadErr
			}
			return streamErr
		},
	)
}

// AcquireShapeScanStreamSlot bounds concurrent truncated fallback disk streams
// per (store, kind) so 200 concurrent callers encountering a Truncated bucket
// never decode 200 full cohorts into heap simultaneously.
//
// Returns (release, true) on acquisition, or (noop, false) if ctx was cancelled
// while waiting. Callers MUST invoke release() (e.g. via defer).
func AcquireShapeScanStreamSlot(
	ctx context.Context,
	db MockMemDb,
	kind models.Kind,
	maxConcurrent int,
) (release func(), ok bool) {
	if ctx != nil && ctx.Err() != nil {
		return func() {}, false
	}
	if maxConcurrent <= 0 {
		maxConcurrent = DefaultShapeScanMaxConcurrentStream
	}
	base := unwrapShapeScanBase(db)
	if base == nil {
		return func() {}, true
	}
	raw, kept := Keep(base, shapeScanSemSlot{kind: kind}, func() any {
		return make(chan struct{}, maxConcurrent)
	})
	if !kept {
		return func() {}, true
	}
	sem, okType := raw.(chan struct{})
	if !okType || sem == nil {
		return func() {}, true
	}
	if ctx != nil {
		select {
		case sem <- struct{}{}:
			return func() { <-sem }, true
		case <-ctx.Done():
			return func() {}, false
		}
	}
	sem <- struct{}{}
	return func() { <-sem }, true
}

// ApproxMockBytes estimates the in-memory Go-heap footprint of m for
// ShapeScanLimits byte accounting, matching DiskMocks / UnfilteredWindow's
// conservative 4.5x stored-size / 3 KiB minimum rule.
func ApproxMockBytes(m *models.Mock) int64 {
	if m == nil {
		return 0
	}
	if sz := m.StoredSize(); sz > 0 {
		est := (sz * 9) / 2
		if est < approxMockMinHeapBytes {
			return approxMockMinHeapBytes
		}
		return est
	}
	var raw int64 = 512
	if m.Spec.HTTPReq != nil {
		raw += int64(len(m.Spec.HTTPReq.URL) + len(m.Spec.HTTPReq.Body))
		for k, v := range m.Spec.HTTPReq.Header {
			raw += int64(len(k) + len(v) + 16)
		}
	}
	if m.Spec.HTTPResp != nil {
		raw += int64(len(m.Spec.HTTPResp.Body))
		for k, v := range m.Spec.HTTPResp.Header {
			raw += int64(len(k) + len(v) + 16)
		}
	}
	if m.Spec.HTTP2Req != nil {
		raw += int64(len(m.Spec.HTTP2Req.URL) + len(m.Spec.HTTP2Req.Authority) + len(m.Spec.HTTP2Req.Scheme) + len(m.Spec.HTTP2Req.Body))
		for k, v := range m.Spec.HTTP2Req.Headers {
			raw += int64(len(k) + len(v) + 16)
		}
	}
	if m.Spec.HTTP2Resp != nil {
		raw += int64(len(m.Spec.HTTP2Resp.Body))
		for k, v := range m.Spec.HTTP2Resp.Headers {
			raw += int64(len(k) + len(v) + 16)
		}
		for k, v := range m.Spec.HTTP2Resp.Trailers {
			raw += int64(len(k) + len(v) + 16)
		}
	}
	if m.Spec.GRPCReq != nil {
		raw += int64(len(m.Spec.GRPCReq.Body.DecodedData))
		for k, v := range m.Spec.GRPCReq.Headers.PseudoHeaders {
			raw += int64(len(k) + len(v) + 16)
		}
		for k, v := range m.Spec.GRPCReq.Headers.OrdinaryHeaders {
			raw += int64(len(k) + len(v) + 16)
		}
	}
	if m.Spec.GRPCResp != nil {
		raw += int64(len(m.Spec.GRPCResp.Body.DecodedData))
	}
	for i := range m.Spec.MongoRequests {
		if m.Spec.MongoRequests[i].Header != nil && m.Spec.MongoRequests[i].Header.Length > 0 {
			raw += int64(m.Spec.MongoRequests[i].Header.Length)
		} else {
			raw += 256
		}
	}
	for i := range m.Spec.MongoResponses {
		if m.Spec.MongoResponses[i].Header != nil && m.Spec.MongoResponses[i].Header.Length > 0 {
			raw += int64(m.Spec.MongoResponses[i].Header.Length)
		} else {
			raw += 256
		}
	}
	for i := range m.Spec.GenericRequests {
		for j := range m.Spec.GenericRequests[i].Message {
			raw += int64(len(m.Spec.GenericRequests[i].Message[j].Data))
		}
	}
	for i := range m.Spec.GenericResponses {
		for j := range m.Spec.GenericResponses[i].Message {
			raw += int64(len(m.Spec.GenericResponses[i].Message[j].Data))
		}
	}
	est := (raw * 9) / 2
	if est < approxMockMinHeapBytes {
		return approxMockMinHeapBytes
	}
	return est
}
