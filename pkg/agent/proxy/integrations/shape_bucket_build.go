package integrations

import (
	"context"
	"crypto/sha256"
	"fmt"
	"hash/fnv"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	shapeBucketSubKindBase         uint8 = 200
	shapeBucketEmitBatchSize             = 256
	shapeBucketMaxRankEntries            = 16
	shapeBucketMaxRankBytes        int64 = 1 << 20
	shapeBucketSmallCandCutoff           = 32
	shapeBucketMaxConcurrentBuilds       = 4
	shapeBucketDefaultMaxEntries         = 64
	shapeBucketMarkerBytes         int64 = 64
	shapeBucketDistinctSampleCap         = 256
	shapeBucketMaxWaitRetries            = 2

	// DefaultShapeBucketMaxBytes is the per-index byte budget (8 MiB) inside
	// DefaultShapeBucketMaxTotalBytes (16 MiB). When a large shape approaches
	// this cap, low-selectivity safe positions (fewest distinct values first)
	// are dropped to keep the index Complete within budget.
	DefaultShapeBucketMaxBytes int64 = 8 << 20

	// DefaultShapeBucketMaxTotalBytes is the hard store-wide byte budget
	// (16 MiB) across all cached ShapeBucketIndex entries and their Layer-2
	// rank lists on one root MockMemDb.
	DefaultShapeBucketMaxTotalBytes int64 = 16 << 20
)

// Additional ShapeBucketRecFlags bits kept in shape_bucket_build.go so
// shape_bucket_slots.go stays untouched across parallel work.
const (
	// ShapeBucketRecNoTime marks a recording whose ReqTimestampMock was zero
	// so RecRecordedAt returns time.Time{} instead of baseUnixSec.
	ShapeBucketRecNoTime ShapeBucketRecFlags = 1 << 6
	// ShapeBucketRecInTestWindow marks a recording whose timestamp lies inside
	// a recorded test window rather than in a between-tests pause.
	ShapeBucketRecInTestWindow ShapeBucketRecFlags = 1 << 7
)

// ShapeBucketConfig configures one shared staging-scoped bucket index build.
//
// The built index is immutable and keyed ONLY by staging (RecordedSetGen,
// MockRulesGeneration, Kind, SubKind, Shape, and pure extract variant flags).
// View state (open test, current pause, before-first, test window, outside
// revision, dynamic scope, and OwnRepeat) is NEVER stored in the cache key or
// baked into the index: visible, hidden, used, pause, and OwnRepeat rules are
// evaluated per candidate at query/claim time.
type ShapeBucketConfig struct {
	Kind    models.Kind
	SubKind uint8
	// IsWrite distinguishes write shapes from read shapes.
	IsWrite bool
	// UUIDSafeInView opts a shape into refusing unknown bare UUIDs on non-unsafe
	// fields (default false: new UUIDs are NEVER refused by default, including
	// at app start, while posPreferUUID still narrows recorded UUIDs to their
	// own recordings). Parsers should opt in ONLY where the released version refuses new-UUID
	// reads between tests (PostgreSQL, MySQL, MongoDB, gRPC). Even when opted in,
	// Query ignores UUIDSafeInView before the first test (app start).
	UUIDSafeInView bool
	// Shape is the canonical protocol shape key (method/op/route/table/collection
	// plus noise/redaction/proven flags). Must NEVER contain a pointer address,
	// view coordinate, or per-call live value.
	Shape string
	// ViewTag optionally disambiguates pure extract variants (never a pointer,
	// open test, pause index, revision, or per-call live value). Staging-scoped
	// callers leave ViewTag empty so all views of the staging share one index.
	ViewTag string
	// Limits overrides byte/bucket caps (defaults to 8 MiB per index inside
	// 16 MiB store-wide total, 64 entries max).
	Limits ShapeScanLimits
	// Stream yields EVERY recording of this shape in the full staging outside
	// set in canonical order (including used recordings and recordings from all
	// pauses, WITHOUT per-call WindowChunkFilter, spent skipping, or OwnRepeat
	// hiding). Callers MUST read the WHOLE staged set anew on every run via
	// RangeAllRecordedSet or RangeAllRecordedSetByKeys (filtering out per-test
	// recordings), NEVER from view-filtered helpers (StreamWindowOffHeapCohort,
	// OutsideTestPool, RangeResidentOutsideStaged) and NEVER by replaying a
	// list already captured by the call. Callers MUST run inside
	// BeginWindowCall(db), stream off-heap disk entries BEFORE resident memory
	// (builder deduplicates by Name), and return a non-nil error if the
	// underlying store ended early / incomplete. Passing a nil *models.Mock to
	// visit marks the build incomplete. Stream and Extract must NOT acquire
	// AcquireShapeScanStreamSlot or start a nested shared scan.
	Stream func(ctx context.Context, visit func(m *models.Mock) bool) error
	// StreamResident optionally re-walks resident in-memory recordings of this
	// shape freshly from the store (never a list captured before the build)
	// when OutsidePoolRevision advances during Stream (e.g., an off-heap
	// recording was admitted to memory mid-build). When nil and the revision
	// moves during Stream, GetOrBuildShapeBucketIndex runs one bounded
	// catch-up pass of Stream, skipping already-seen names before Extract.
	StreamResident func(ctx context.Context, visit func(m *models.Mock) bool) error
	// IsHidden optionally excludes mocks before they enter the index (legacy
	// pure extract filter only; staging-scoped callers leave this nil and check
	// per-view visibility at query/claim time).
	IsHidden func(m *models.Mock) bool
	// Extract extracts non-date slots, date slots, data-bearing status, and
	// login hash for one recording.
	Extract func(m *models.Mock) ShapeBucketExtracted
	// AnswersEqual optionally reports whether two non-skipped recordings of
	// the same LoginHash carry semantically equal answers (for example, equal
	// apart from timestamps and wire receipts) using direct typed comparison
	// with no JSON serialization or row/size cap. When set, ShapeBucketIndex
	// stores one immutable per-LoginHash answer-diversity state directly on
	// the index (zero separate cache, never evicted independently of idx).
	AnswersEqual func(a, b *models.Mock) bool
	// PrepareAnswer optionally prepares the first recording of a LoginHash once
	// before repeated AnswersEqual comparisons during index build (for example,
	// hydrating a spilled response onto a private shallow copy once instead of
	// re-reading from disk on every comparison). The prepared pointer is
	// build-local and dropped in finalize(). Returning ok=false fails closed
	// as data-bearing for that LoginHash.
	PrepareAnswer func(m *models.Mock) (*models.Mock, bool)
	// SlotVariance optionally extracts raw slot text values for one
	// non-skipped recording alongside its total slot count (including trailing
	// nil/non-scalar slots) so ShapeBucketIndex stores per-LoginHash slot
	// variance directly on the index.
	SlotVariance func(m *models.Mock) (vals []string, valid []bool, totalSlots int)
	// Stats optionally records build, cache-hit, singleflight, and rank counts.
	Stats *ShapeBucketStats
}

// ShapeBucketStats exposes deterministic atomic counters for tests and metrics.
type ShapeBucketStats struct {
	Builds            atomic.Int64
	CacheHits         atomic.Int64
	SingleflightWaits atomic.Int64
	RankPasses        atomic.Int64
	FallbackPasses    atomic.Int64
}

// ShapeBucketIndex is an immutable, staging-scoped, pointer-free inverted index
// over one protocol shape's recordings.
type ShapeBucketIndex struct {
	Complete           bool
	Truncated          bool
	HasVariableArity   bool
	AllAnswersHaveData bool
	// AllAnswersEqual is true when every recording in the shape provided a
	// non-zero AnswerHash and all hashes matched (computed once at build time).
	AllAnswersEqual            bool
	AllEchoID                  bool
	HasOwnedByOpenTest         bool
	UUIDSafeInView             bool
	UUIDPositionDroppedForSize bool
	IsWrite                    bool
	NumSlots                   int
	NumRecs                    int

	baseUnixSec           int64
	nameSlab              string
	recs                  []ShapeBucketRecMeta
	pauseOverflow         map[uint32]int32 // nil unless a recording has PauseIdx > math.MaxInt16
	posUnsafe             []bool
	posPreferUUID         []bool // true when slot p kept UUID hashes even if posUnsafe[p] is true
	posPreferNumber       []bool // true when unsafe slot p kept plain-number hashes as a pure preference
	posBareIDRefusable    []bool // true when every recorded slot p was a bare structured ID on a non-unsafe field
	posUnclearRefusable   []bool // true when slot p kept VerdictUnclear hashes for opt-in RefuseUnclear
	posExactOnly          []bool // write-only: hashes kept solely for ProbeSlotValuePresence (never used by Query)
	posHasDateLikeNum     []bool // true when slot p holds >=1 date/period/epoch-like number (skip refusal only on date-like live)
	posHasUncertainNum    []bool // true when slot p holds >=1 uncertain numeric text (e.g. 12e45, 1e21) hashed as text
	posMixed              []bool // true when slot p mixed UUID/structured ID with non-UUID recordings
	posUnsafePresence     []bool // true when slot p saw an unsafe field name (blocks ProbeSlotValuePresence)
	posSafeClass          []shapeBucketSlotSafeClass
	posDroppedForSize     []bool // true when slot p was dropped near maxBytes to stay Complete
	posDroppedUUIDForSize []bool // true when slot p was a UUID/strong-ID position dropped near maxBytes
	posIsDate             []bool
	posCaseInsensitive    []bool
	posIndexes            []shapeBucketPosIndex

	// Date positions (indexed by compact dateSlotOrdinal 0..len(datePosMap)-1).
	datePosOrdinals []int // maps slot p -> ordinal in dateSlots/dateDayIndexes (-1 if not date)
	dateSlots       [][]ShapeBucketParsedDate
	dateDayIndexes  []shapeBucketDateDayIndex
	dateHasRaw      []bool

	// Recordings whose non-date structure was marked Undecided; always included
	// in narrowed candidate sets so undecided entries never cause refusal.
	undecidedRecs []uint32

	// Immutable per-LoginHash answer-diversity bit (1=equal across >=2 recs,
	// 2=distinct/spilled data across >=2 recs) and per-LoginHash slot-variance
	// booleans computed once during index build (zero *models.Mock retained).
	loginAnsState   map[uint64]uint8
	loginSlotVaries map[uint64][]bool

	// estBytes is the accounted heap footprint of the immutable index in bytes.
	estBytes int64

	// Store back-pointer for accounting Layer-2 rank bytes against the store-wide
	// 16 MiB cap. Set once on store insert; cleared on eviction.
	storeMu  sync.Mutex
	store    *shapeBucketStore
	storeKey shapeBucketStoreKey

	// Layer-2 bounded singleflight cache of date-ordered claim lists for giant
	// single buckets (e.g., 6,000 recordings differing only in date).
	rankMu       sync.Mutex
	rankEntries  map[shapeBucketRankKey]*shapeBucketRankEntry
	rankOrder    []shapeBucketRankKey
	rankBytes    int64
	rankInFlight map[shapeBucketRankKey]*shapeBucketRankCall
}

// EstimatedBytes returns the approximate heap footprint of idx in bytes.
func (idx *ShapeBucketIndex) EstimatedBytes() int64 {
	if idx == nil {
		return 0
	}
	return idx.estBytes
}

// RecName returns the recording name for recIdx (zero-allocation substring
// slice from the immutable flat name slab).
func (idx *ShapeBucketIndex) RecName(recIdx uint32) string {
	if idx == nil || int(recIdx) >= len(idx.recs) {
		return ""
	}
	r := idx.recs[recIdx]
	if r.NameLen == 0 || int(r.NameOff)+int(r.NameLen) > len(idx.nameSlab) {
		return ""
	}
	return idx.nameSlab[r.NameOff : r.NameOff+uint32(r.NameLen)]
}

// RecMeta returns the immutable metadata for recIdx.
func (idx *ShapeBucketIndex) RecMeta(recIdx uint32) (ShapeBucketRecMeta, bool) {
	if idx == nil || int(recIdx) >= len(idx.recs) {
		return ShapeBucketRecMeta{}, false
	}
	return idx.recs[recIdx], true
}

// RecPauseIdx returns the full pause index for recIdx (supporting >32,767
// pauses via sparse overflow without widening ShapeBucketRecMeta), or -1 when
// the recording has no pause or lies inside a recorded test window.
func (idx *ShapeBucketIndex) RecPauseIdx(recIdx uint32) int {
	if idx == nil || int(recIdx) >= len(idx.recs) {
		return -1
	}
	r := idx.recs[recIdx]
	if r.Flags&ShapeBucketRecInTestWindow != 0 {
		return -1
	}
	if r.PauseIdx == math.MinInt16 && idx.pauseOverflow != nil {
		if rp, ok := idx.pauseOverflow[recIdx]; ok {
			return int(rp)
		}
		return -1
	}
	return int(r.PauseIdx)
}

// RecRecordedAt reconstructs the recording timestamp (second precision) for recIdx.
// Returns the zero time when the recording had no ReqTimestampMock.
func (idx *ShapeBucketIndex) RecRecordedAt(recIdx uint32) time.Time {
	if idx == nil || int(recIdx) >= len(idx.recs) {
		return time.Time{}
	}
	r := idx.recs[recIdx]
	if r.Flags&ShapeBucketRecNoTime != 0 {
		return time.Time{}
	}
	if idx.baseUnixSec == 0 && r.RecAtDelta == 0 {
		return time.Time{}
	}
	return time.Unix(idx.baseUnixSec+int64(r.RecAtDelta), 0).UTC()
}

// PosUnsafe reports whether slot position p was downgraded to unsafe (never
// used to split a bucket or refuse a live call).
func (idx *ShapeBucketIndex) PosUnsafe(p int) bool {
	if idx == nil || p < 0 || p >= len(idx.posUnsafe) {
		return true
	}
	return idx.posUnsafe[p]
}

// PosPreferUUID reports whether slot position p retains UUID hashes for
// recorded-UUID narrowing even when posUnsafe[p] is true.
func (idx *ShapeBucketIndex) PosPreferUUID(p int) bool {
	if idx == nil || p < 0 || p >= len(idx.posPreferUUID) {
		return false
	}
	return idx.posPreferUUID[p]
}

// PosDroppedForSize reports whether slot position p was dropped during build
// to keep the index Complete inside maxBytes.
func (idx *ShapeBucketIndex) PosDroppedForSize(p int) bool {
	if idx == nil || p < 0 || p >= len(idx.posDroppedForSize) {
		return false
	}
	return idx.posDroppedForSize[p]
}

// PosIsDate reports whether slot position p carries pre-parsed dates.
func (idx *ShapeBucketIndex) PosIsDate(p int) bool {
	if idx == nil || p < 0 || p >= len(idx.posIsDate) {
		return false
	}
	return idx.posIsDate[p]
}

// PosExactOnly reports whether slot position p retains write-only exact hashes
// solely for ProbeSlotValuePresence (never consulted by Query for refusal).
func (idx *ShapeBucketIndex) PosExactOnly(p int) bool {
	if idx == nil || p < 0 || p >= len(idx.posExactOnly) {
		return false
	}
	return idx.posExactOnly[p]
}

// LoginAnswerHasData reports the immutable per-LoginHash whole-shape answer
// classification computed once during index build:
//   - (true, true): >=2 non-skipped recordings in loginHash carry distinct or
//     spilled answers (data-bearing).
//   - (false, true): >=2 non-skipped recordings in loginHash all carry
//     semantically equal answers (e.g., equal apart from timestamps).
//   - (false, false): fewer than 2 non-skipped recordings in loginHash (or
//     AnswersEqual was not configured).
func (idx *ShapeBucketIndex) LoginAnswerHasData(loginHash uint64) (hasData bool, known bool) {
	if idx == nil || len(idx.loginAnsState) == 0 {
		return false, false
	}
	switch idx.loginAnsState[loginHash] {
	case 1, 3:
		return false, true
	case 2:
		return true, true
	default:
		return false, false
	}
}

// LoginSlotVaries returns the immutable per-LoginHash slot-variance slice
// computed once during index build (nil if unavailable).
func (idx *ShapeBucketIndex) LoginSlotVaries(loginHash uint64) []bool {
	if idx == nil || len(idx.loginSlotVaries) == 0 {
		return nil
	}
	return idx.loginSlotVaries[loginHash]
}

// accountRankBytesDelta updates Layer-2 rank byte accounting inside the
// store-wide 16 MiB cap. Returns false when adding delta would exceed the
// store-wide budget even after evicting older cached indexes.
func (idx *ShapeBucketIndex) accountRankBytesDelta(delta int64) bool {
	if idx == nil || delta == 0 {
		return true
	}
	idx.storeMu.Lock()
	st := idx.store
	key := idx.storeKey
	idx.storeMu.Unlock()
	if st == nil {
		return true
	}
	return st.adjustRankBytes(key, idx, delta)
}

type shapeBucketStoreSlot struct{}

type shapeBucketStoreKey struct {
	recGen      uint64
	stageEpoch  uint64
	rulesGen    uint64
	beforeFirst bool
	kind        models.Kind
	subKind     uint8
	shapeHash   [32]byte
}

type shapeBucketStoreEntry struct {
	idx        *ShapeBucketIndex
	indexBytes int64
	rankBytes  int64
}

type shapeBucketInFlight struct {
	done chan struct{}
	idx  *ShapeBucketIndex
	ok   bool
	err  error
}

// shapeBucketStore caches immutable staging-scoped *ShapeBucketIndex entries
// on one root MockMemDb with hard 16 MiB total cap (index + rank bytes),
// 4-concurrent-build cap, singleflight coalescing, and restage invalidation.
type shapeBucketStore struct {
	mu            sync.Mutex
	hooked        bool
	scopeReader   DynamicScopeKeyReader
	recGen        uint64
	stageEpoch    uint64
	rulesGen      uint64
	hasSnap       bool
	maxTotalBytes int64
	totalBytes    int64
	entries       map[shapeBucketStoreKey]*shapeBucketStoreEntry
	order         []shapeBucketStoreKey
	inFlight      map[shapeBucketStoreKey]*shapeBucketInFlight
	buildSem      chan struct{}
}

func getShapeBucketStore(base MockMemDb) *shapeBucketStore {
	if base == nil {
		return nil
	}
	sr, _ := base.(DynamicScopeKeyReader)
	raw, kept := Keep(base, shapeBucketStoreSlot{}, func() any {
		return &shapeBucketStore{
			scopeReader:   sr,
			maxTotalBytes: DefaultShapeBucketMaxTotalBytes,
			entries:       make(map[shapeBucketStoreKey]*shapeBucketStoreEntry),
			inFlight:      make(map[shapeBucketStoreKey]*shapeBucketInFlight),
			buildSem:      make(chan struct{}, shapeBucketMaxConcurrentBuilds),
		}
	})
	if !kept {
		return nil
	}
	st, ok := raw.(*shapeBucketStore)
	if !ok || st == nil {
		return nil
	}
	// Register WhenRestaged OUTSIDE st.mu: on a closed MockManager,
	// WhenRestaged runs clearAll() synchronously on the caller's goroutine,
	// which would self-deadlock if st.mu were still held.
	st.mu.Lock()
	needHook := !st.hooked
	if needHook {
		st.hooked = true
	}
	st.mu.Unlock()
	if needHook {
		WhenRestaged(base, shapeBucketStoreSlot{}, func() {
			st.clearAll()
		})
	}
	return st
}

func (st *shapeBucketStore) currentScopeKey() (string, bool) {
	if st == nil || st.scopeReader == nil {
		return "", false
	}
	return st.scopeReader.DynamicScopeKey(), true
}

func (st *shapeBucketStore) clearAll() {
	if st == nil {
		return
	}
	st.mu.Lock()
	old := st.entries
	st.entries = make(map[shapeBucketStoreKey]*shapeBucketStoreEntry)
	st.order = nil
	st.totalBytes = 0
	st.hasSnap = false
	st.hooked = false
	st.mu.Unlock()
	for _, e := range old {
		if e != nil && e.idx != nil {
			e.idx.detachStore()
		}
	}
}

func (idx *ShapeBucketIndex) detachStore() {
	if idx == nil {
		return
	}
	idx.storeMu.Lock()
	idx.store = nil
	idx.storeMu.Unlock()
}

func (st *shapeBucketStore) syncStagingLocked(recGen, stageEpoch, rulesGen uint64) {
	if st.hasSnap && st.recGen == recGen && st.stageEpoch == stageEpoch && st.rulesGen == rulesGen {
		return
	}
	old := st.entries
	st.entries = make(map[shapeBucketStoreKey]*shapeBucketStoreEntry)
	st.order = nil
	st.totalBytes = 0
	st.recGen = recGen
	st.stageEpoch = stageEpoch
	st.rulesGen = rulesGen
	st.hasSnap = true
	for _, e := range old {
		if e != nil && e.idx != nil {
			e.idx.detachStore()
		}
	}
}

func (st *shapeBucketStore) evictOldestExceptLocked(keep shapeBucketStoreKey) bool {
	for i := 0; i < len(st.order); i++ {
		cand := st.order[i]
		if cand == keep {
			continue
		}
		st.order = append(st.order[:i], st.order[i+1:]...)
		if e, ok := st.entries[cand]; ok {
			delete(st.entries, cand)
			if e != nil {
				st.totalBytes -= e.indexBytes + e.rankBytes
				if st.totalBytes < 0 {
					st.totalBytes = 0
				}
				if e.idx != nil {
					e.idx.detachStore()
				}
			}
			return true
		}
		i--
	}
	return false
}

func (st *shapeBucketStore) storeEntryLocked(key shapeBucketStoreKey, idx *ShapeBucketIndex, maxBuckets int, maxTotalBytes int64) {
	if idx == nil {
		return
	}
	limitTotal := st.maxTotalBytes
	if limitTotal <= 0 || limitTotal > DefaultShapeBucketMaxTotalBytes {
		limitTotal = DefaultShapeBucketMaxTotalBytes
	}
	if maxTotalBytes > 0 && maxTotalBytes < limitTotal {
		limitTotal = maxTotalBytes
	}
	entryBytes := idx.estBytes
	if !idx.Complete || idx.Truncated || idx.NumRecs == 0 || entryBytes < shapeBucketMarkerBytes {
		entryBytes = shapeBucketMarkerBytes
	}
	if entryBytes > limitTotal {
		return
	}
	if prev, exists := st.entries[key]; exists {
		if prev != nil {
			st.totalBytes -= prev.indexBytes + prev.rankBytes
			if st.totalBytes < 0 {
				st.totalBytes = 0
			}
			if prev.idx != nil && prev.idx != idx {
				prev.idx.detachStore()
			}
		}
		delete(st.entries, key)
		for i, k := range st.order {
			if k == key {
				st.order = append(st.order[:i], st.order[i+1:]...)
				break
			}
		}
	}
	for (len(st.entries) >= maxBuckets || st.totalBytes+entryBytes > limitTotal) && len(st.order) > 0 {
		if !st.evictOldestExceptLocked(key) {
			break
		}
	}
	if len(st.entries) >= maxBuckets || st.totalBytes+entryBytes > limitTotal {
		return
	}
	st.entries[key] = &shapeBucketStoreEntry{
		idx:        idx,
		indexBytes: entryBytes,
	}
	st.order = append(st.order, key)
	st.totalBytes += entryBytes
	idx.storeMu.Lock()
	idx.store = st
	idx.storeKey = key
	idx.storeMu.Unlock()
}

func (st *shapeBucketStore) adjustRankBytes(key shapeBucketStoreKey, idx *ShapeBucketIndex, delta int64) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	e, ok := st.entries[key]
	if !ok || e == nil || e.idx != idx {
		return true
	}
	if delta < 0 {
		dec := -delta
		if dec > e.rankBytes {
			dec = e.rankBytes
		}
		e.rankBytes -= dec
		st.totalBytes -= dec
		if st.totalBytes < 0 {
			st.totalBytes = 0
		}
		return true
	}
	limitTotal := st.maxTotalBytes
	if limitTotal <= 0 || limitTotal > DefaultShapeBucketMaxTotalBytes {
		limitTotal = DefaultShapeBucketMaxTotalBytes
	}
	for st.totalBytes+delta > limitTotal {
		if !st.evictOldestExceptLocked(key) {
			return false
		}
	}
	e.rankBytes += delta
	st.totalBytes += delta
	return true
}

func shapeBucketNormalizedLimits(lim ShapeScanLimits) (maxBytes, maxTotalBytes int64, maxBuckets int) {
	maxTotalBytes = lim.MaxTotalBytes
	if maxTotalBytes <= 0 || maxTotalBytes > DefaultShapeBucketMaxTotalBytes {
		maxTotalBytes = DefaultShapeBucketMaxTotalBytes
	}
	maxBytes = lim.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultShapeBucketMaxBytes
	}
	if maxBytes > maxTotalBytes {
		maxBytes = maxTotalBytes
	}
	maxBuckets = lim.MaxBuckets
	if maxBuckets <= 0 {
		maxBuckets = shapeBucketDefaultMaxEntries
	}
	if maxBuckets > MaxShapeScanBuckets {
		maxBuckets = MaxShapeScanBuckets
	}
	return maxBytes, maxTotalBytes, maxBuckets
}

func shapeBucketStagingShapeHash(cfg ShapeBucketConfig) [32]byte {
	var b strings.Builder
	b.Grow(len(cfg.Shape) + len(cfg.ViewTag) + 32)
	b.WriteString("sbi:v2\x00s=")
	b.WriteString(cfg.Shape)
	b.WriteString("\x00v=")
	b.WriteString(cfg.ViewTag)
	fmt.Fprintf(&b, "\x00w=%v\x00u=%v", cfg.IsWrite, cfg.UUIDSafeInView)
	return sha256.Sum256([]byte(b.String()))
}

func shapeBucketBypassedOn(db, base MockMemDb) bool {
	if OwnRepeat(db) || outsideGuardBypassed(db) {
		return true
	}
	if base != nil && base != db {
		if OwnRepeat(base) || outsideGuardBypassed(base) {
			return true
		}
	}
	return false
}

func shapeBucketBeforeFirstOn(db, base MockMemDb) bool {
	if b, ok := db.(BeforeFirstTestChecker); ok {
		return b.BeforeFirstTest()
	}
	if MarkCallRound(db).BeforeFirstTest() {
		return true
	}
	if base != nil && base != db {
		if b, ok := base.(BeforeFirstTestChecker); ok {
			return b.BeforeFirstTest()
		}
		if MarkCallRound(base).BeforeFirstTest() {
			return true
		}
	}
	return false
}

func shapeBucketOutsidePoolRevOn(db, base MockMemDb, kind models.Kind) (uint64, bool) {
	if rev, ok := OutsidePoolRevision(db, kind); ok {
		return rev, true
	}
	if base != nil && base != db {
		return OutsidePoolRevision(base, kind)
	}
	return 0, false
}

type shapeBucketStagingSnap struct {
	recGen      uint64
	stageEpoch  uint64
	rulesGen    uint64
	beforeFirst bool
	hasRec      bool
	kept        bool
}

// captureShapeBucketStagingSnap reads RecordedSetGen, StagingEpoch, and
// StagingGeneration from the caller's store db FIRST (falling back to base
// only when db does not implement the reader), mirroring captureShapeScanKey.
// Returns kept=false when db moved (RestagedGeneration / ElsewhereGeneration)
// or is not yet staged / closed (0).
func captureShapeBucketStagingSnap(db, base MockMemDb, kind models.Kind) shapeBucketStagingSnap {
	recGen, hasRec := RecordedSetGenOf(db)
	if !hasRec && base != nil && base != db {
		recGen, hasRec = RecordedSetGenOf(base)
	}
	stageEpoch, hasEpoch := StagingEpochOf(db)
	if !hasEpoch && base != nil && base != db {
		stageEpoch, hasEpoch = StagingEpochOf(base)
	}
	stageGen, hasStageGen := StagingGenerationOf(db, kind)
	if !hasStageGen && base != nil && base != db {
		stageGen, hasStageGen = StagingGenerationOf(base, kind)
	}
	kept := (!hasRec || (recGen != 0 && KeptGeneration(recGen))) &&
		(!hasEpoch || (stageEpoch != 0 && KeptGeneration(stageEpoch))) &&
		(!hasStageGen || KeptGeneration(stageGen))
	if !hasRec && !hasEpoch {
		return shapeBucketStagingSnap{
			rulesGen:    models.MockRulesGeneration(),
			beforeFirst: shapeBucketBeforeFirstOn(db, base),
			hasRec:      false,
			kept:        kept,
		}
	}
	return shapeBucketStagingSnap{
		recGen:      recGen,
		stageEpoch:  stageEpoch,
		rulesGen:    models.MockRulesGeneration(),
		beforeFirst: shapeBucketBeforeFirstOn(db, base),
		hasRec:      true,
		kept:        kept,
	}
}

// shapeBucketBuilder accumulates compact value-only structures during the
// singleflight leader pass and finalizes into an immutable *ShapeBucketIndex.
type shapeBucketLoginAnsBuild struct {
	count         int
	hasData       bool
	first         *models.Mock
	firstPrepared bool
}

type shapeBucketLoginSlotBuild struct {
	expectedSlots int
	hasFirst      []bool
	firstHash     []uint64
	firstLen      []int
	varies        []bool
	allVarying    bool
}

type shapeBucketBuilder struct {
	sched              *models.WindowSchedule
	hasSched           bool
	isWrite            bool
	uuidSafeInView     bool
	maxBytes           int64
	answersEqual       func(a, b *models.Mock) bool
	prepareAnswer      func(m *models.Mock) (*models.Mock, bool)
	slotVariance       func(m *models.Mock) ([]string, []bool, int)
	loginAns           map[uint64]*shapeBucketLoginAnsBuild
	loginSlots         map[uint64]*shapeBucketLoginSlotBuild
	baseUnix           int64
	hasBase            bool
	numSlots           int
	hasSlots           bool
	varArity           bool
	varArityCount      int
	allHasData         bool
	allAnswersEqual    bool
	hasAnswerHash      bool
	firstAnswerHash    uint64
	allEchoID          bool
	hasOwnedByOpen     bool
	uuidDroppedForSize bool
	truncated          bool

	seenNames     map[string]struct{}
	nameSlab      strings.Builder
	recs          []ShapeBucketRecMeta
	pauseOverflow map[uint32]int32

	posUnsafe              []bool
	posPreferUUID          []bool
	posNotBareIDRefusable  []bool
	posUnclearRefusable    []bool
	posNotUnclearRefusable []bool
	posExactOnly           []bool
	posNotExactOnly        []bool
	posHasDateLikeNum      []bool
	posHasUncertainNum     []bool
	posHashOnly            []bool // build-time only: tentative unsafe hashes kept in case a later UUID activates posPreferUUID
	posUnsafePresence      []bool
	posSafeClass           []shapeBucketSlotSafeClass
	posDroppedForSize      []bool
	posDroppedUUIDForSize  []bool
	posIsDate              []bool
	posSawDate             []bool
	posSawNonDate          []bool
	posSawNumber           []bool
	posSawUUID             []bool
	posSawNonUUID          []bool
	posNonUUIDUnsafe       []bool
	posCaseSeen            []uint8 // 0=unseen, 1=case-sensitive, 2=case-insensitive, 3=mixed(unsafe)
	posHashes              [][]uint64
	posRecIdxs             [][]uint32
	posDistinct            []map[uint64]struct{}

	datePosOrdinals []int
	dateSlots       [][]ShapeBucketParsedDate
	dateHasRaw      []bool
	undecidedRecs   []uint32

	totalBytes int64
}

func newShapeBucketBuilder(db MockMemDb, isWrite, uuidSafeInView bool, maxBytes int64) *shapeBucketBuilder {
	_, sched, hasSched := CurrentPauseIndex(db)
	if maxBytes <= 0 {
		maxBytes = DefaultShapeBucketMaxBytes
	}
	return &shapeBucketBuilder{
		sched:           sched,
		hasSched:        hasSched,
		isWrite:         isWrite,
		uuidSafeInView:  uuidSafeInView,
		maxBytes:        maxBytes,
		allHasData:      true,
		allAnswersEqual: true,
		allEchoID:       true,
		seenNames:       make(map[string]struct{}, 64),
	}
}

func (b *shapeBucketBuilder) observeLoginMeta(m *models.Mock, ext ShapeBucketExtracted) {
	if ext.SkipAnswerAndSlotMeta || m == nil {
		return
	}
	lh := ext.LoginHash
	if b.answersEqual != nil {
		if b.loginAns == nil {
			b.loginAns = make(map[uint64]*shapeBucketLoginAnsBuild, 2)
		}
		st := b.loginAns[lh]
		if st == nil {
			st = &shapeBucketLoginAnsBuild{}
			b.loginAns[lh] = st
		}
		st.count++
		if !st.hasData {
			if st.first == nil {
				st.first = m
			} else {
				if !st.firstPrepared && b.prepareAnswer != nil {
					st.firstPrepared = true
					prepared, ok := b.prepareAnswer(st.first)
					if !ok || prepared == nil {
						st.hasData = true
						st.first = nil
						goto afterAns
					}
					st.first = prepared
				}
				if !b.answersEqual(st.first, m) {
					st.hasData = true
					st.first = nil
				}
			}
		}
	}
afterAns:
	if b.slotVariance != nil {
		vals, valid, totalSlots := b.slotVariance(m)
		if totalSlots <= 0 && len(vals) == 0 {
			return
		}
		if b.loginSlots == nil {
			b.loginSlots = make(map[uint64]*shapeBucketLoginSlotBuild, 2)
		}
		st := b.loginSlots[lh]
		if st == nil {
			st = &shapeBucketLoginSlotBuild{}
			b.loginSlots[lh] = st
		}
		if totalSlots > st.expectedSlots {
			st.expectedSlots = totalSlots
			st.allVarying = false
		}
		if st.allVarying && len(st.varies) == st.expectedSlots {
			return
		}
		needLen := st.expectedSlots
		if len(vals) > needLen {
			needLen = len(vals)
		}
		if needLen > len(st.varies) {
			growBool := func(s []bool) []bool {
				out := make([]bool, needLen)
				copy(out, s)
				return out
			}
			st.hasFirst = growBool(st.hasFirst)
			st.varies = growBool(st.varies)
			fh := make([]uint64, needLen)
			copy(fh, st.firstHash)
			st.firstHash = fh
			fl := make([]int, needLen)
			copy(fl, st.firstLen)
			st.firstLen = fl
		}
		for i := 0; i < len(vals) && i < len(valid); i++ {
			if !valid[i] || st.varies[i] {
				continue
			}
			h := fnv.New64a()
			_, _ = h.Write([]byte(vals[i]))
			sum := h.Sum64()
			if !st.hasFirst[i] {
				st.hasFirst[i] = true
				st.firstHash[i] = sum
				st.firstLen[i] = len(vals[i])
			} else if st.firstHash[i] != sum || st.firstLen[i] != len(vals[i]) {
				st.varies[i] = true
			}
		}
		if st.expectedSlots > 0 && len(st.varies) == st.expectedSlots {
			allV := true
			for _, v := range st.varies {
				if !v {
					allV = false
					break
				}
			}
			st.allVarying = allV
		}
	}
}

// uuidSafeNow depends ONLY on staging-immutable properties (in the staging
// key or derived strictly from the full staged cohort) -- NEVER on view state
// like OutsideTestView. Opt-in only (default false).
func (b *shapeBucketBuilder) uuidSafeNow() bool {
	if !b.uuidSafeInView || b.hasOwnedByOpen {
		return false
	}
	if !b.isWrite {
		return true
	}
	return b.allEchoID
}

func (b *shapeBucketBuilder) projectedBytes() int64 {
	nRecs := len(b.recs)
	padBytes := int64(0)
	activeDateCols := 0
	for p := 0; p < b.numSlots; p++ {
		ord := b.datePosOrdinals[p]
		if ord < 0 || ord >= len(b.dateSlots) || b.posDroppedForSize[p] {
			continue
		}
		activeDateCols++
		if ds := b.dateSlots[ord]; len(ds) < nRecs {
			padBytes += int64(nRecs-len(ds)) * 12
		}
	}
	return b.totalBytes + padBytes + int64(activeDateCols)*int64(nRecs)*8
}

func (b *shapeBucketBuilder) hasSeenName(name string) bool {
	if name == "" || b.seenNames == nil {
		return false
	}
	_, dup := b.seenNames[name]
	return dup
}

func (b *shapeBucketBuilder) markSlotMixedUnsafe(p int, nonNull bool) {
	if b.posDroppedForSize[p] {
		return
	}
	b.posUnsafe[p] = true
	b.posNonUUIDUnsafe[p] = true
	b.posNotBareIDRefusable[p] = true
	b.posUnclearRefusable[p] = false
	b.posNotUnclearRefusable[p] = true
	b.posExactOnly[p] = false
	b.posNotExactOnly[p] = true
	b.posHasDateLikeNum[p] = false
	b.posUnsafePresence[p] = true
	b.posSafeClass[p] = shapeBucketSafeClassNone
	if nonNull {
		b.posSawNonUUID[p] = true
	}
	if b.posSawUUID[p] {
		b.posPreferUUID[p] = true
	} else {
		b.posHashOnly[p] = true
	}
}

func (b *shapeBucketBuilder) dropSlotHashes(p int, forSize bool) {
	wasUUID := b.posSawUUID[p] || b.posPreferUUID[p]
	if len(b.posHashes[p]) > 0 {
		b.totalBytes -= int64(len(b.posHashes[p])) * 12
		b.posHashes[p] = nil
		b.posRecIdxs[p] = nil
	}
	b.posDistinct[p] = nil
	b.posUnsafe[p] = true
	b.posPreferUUID[p] = false
	b.posNotBareIDRefusable[p] = true
	b.posUnclearRefusable[p] = false
	b.posExactOnly[p] = false
	b.posHasDateLikeNum[p] = false
	b.posHasUncertainNum[p] = false
	b.posHashOnly[p] = false
	b.posSafeClass[p] = shapeBucketSafeClassNone
	if forSize {
		b.posDroppedForSize[p] = true
		b.posSawNumber[p] = false
		if wasUUID {
			b.uuidDroppedForSize = true
			b.posDroppedUUIDForSize[p] = true
		}
	} else {
		b.posNonUUIDUnsafe[p] = true
		b.posNotUnclearRefusable[p] = true
		b.posNotExactOnly[p] = true
	}
}

func isShapeBucketExactOnlyEligible(slot ShapeBucketSlot) bool {
	if slot.Class == ShapeBucketSlotUnsafe || slot.Class == ShapeBucketSlotDate {
		return false
	}
	if isShapeBucketUnsafeFieldName(slot.FieldName) {
		return false
	}
	if slot.IsNullOrAbsent {
		return true
	}
	return !isShapeBucketRedactedSentinel(strings.TrimSpace(slot.Value))
}

// dropLowestDistinctPositionsToFit sheds tentative hash-only slots first, then
// write-only posExactOnly slots, then low-selectivity non-UUID safe/unclear
// positions (fewest distinct hash values first), and UUID/strong-ID positions
// LAST whenever projectedBytes exceeds maxBytes.
func (b *shapeBucketBuilder) dropLowestDistinctPositionsToFit() bool {
	for b.projectedBytes() > b.maxBytes {
		bestP := -1
		bestTier := 99 // 0=posHashOnly, 1=posExactOnly, 2=non-UUID safe/unclear, 3=UUID (shed last)
		bestDistinct := math.MaxInt
		bestLen := -1
		for p := 0; p < b.numSlots; p++ {
			if b.posIsDate[p] || b.datePosOrdinals[p] >= 0 || len(b.posHashes[p]) == 0 {
				continue
			}
			if b.posUnsafe[p] && !b.posPreferUUID[p] && !b.posUnclearRefusable[p] && !b.posExactOnly[p] && !b.posHashOnly[p] {
				continue
			}
			tier := 2
			switch {
			case b.posHashOnly[p] && !b.posSawNumber[p]:
				tier = 0
			case b.posExactOnly[p]:
				tier = 1
			case b.posSawUUID[p] || b.posPreferUUID[p]:
				tier = 3
			}
			d := len(b.posDistinct[p])
			n := len(b.posHashes[p])
			better := bestP < 0
			if !better && tier != bestTier {
				better = tier < bestTier
			} else if !better {
				better = d < bestDistinct || (d == bestDistinct && n > bestLen) || (d == bestDistinct && n == bestLen && p > bestP)
			}
			if better {
				bestP = p
				bestTier = tier
				bestDistinct = d
				bestLen = n
			}
		}
		if bestP < 0 {
			return false
		}
		b.dropSlotHashes(bestP, true)
	}
	return true
}

func (b *shapeBucketBuilder) add(m *models.Mock, ext ShapeBucketExtracted) bool {
	if m == nil {
		return false
	}
	if m.Name != "" {
		if _, dup := b.seenNames[m.Name]; dup {
			return true
		}
		b.seenNames[m.Name] = struct{}{}
	}
	recIdx := uint32(len(b.recs))
	flags := ext.Flags
	if m.Spec.ReqTimestampMock.IsZero() {
		flags |= ShapeBucketRecNoTime
	} else {
		if !b.hasBase {
			b.baseUnix = m.Spec.ReqTimestampMock.UTC().Unix()
			b.hasBase = true
		}
	}
	var recDelta int32
	if !m.Spec.ReqTimestampMock.IsZero() {
		recDelta = clampInt32(m.Spec.ReqTimestampMock.UTC().Unix() - b.baseUnix)
	}
	pauseIdx := int16(-1)
	if b.hasSched && b.sched != nil {
		at := models.PlaceOf(m)
		if !at.IsZero() && b.sched.Contains(at) {
			pauseIdx = -1
			flags |= ShapeBucketRecInTestWindow
		} else if rp, ok := RecordingPauseIndex(b.sched, m); ok {
			if rp >= 0 && rp <= math.MaxInt16 {
				pauseIdx = int16(rp)
			} else if rp > math.MaxInt16 {
				pauseIdx = math.MinInt16
				if b.pauseOverflow == nil {
					b.pauseOverflow = make(map[uint32]int32, 8)
				}
				b.pauseOverflow[recIdx] = int32(rp)
				b.totalBytes += 16
			}
		}
	}
	nameOff := uint32(b.nameSlab.Len())
	nameLen := len(m.Name)
	if nameLen > math.MaxUint16 {
		nameLen = math.MaxUint16
	}
	b.nameSlab.WriteString(m.Name[:nameLen])

	if ext.AnswerHasData {
		flags |= ShapeBucketRecHasData
	} else {
		b.allHasData = false
	}
	if ext.AnswerHash == 0 {
		b.allAnswersEqual = false
	} else if !b.hasAnswerHash {
		b.hasAnswerHash = true
		b.firstAnswerHash = ext.AnswerHash
	} else if ext.AnswerHash != b.firstAnswerHash {
		b.allAnswersEqual = false
	}
	if flags&ShapeBucketRecEchoesID == 0 {
		b.allEchoID = false
	}
	if flags&ShapeBucketRecOwnedByOpenTest != 0 {
		b.hasOwnedByOpen = true
	}
	b.observeLoginMeta(m, ext)
	b.recs = append(b.recs, ShapeBucketRecMeta{
		NameOff:    nameOff,
		NameLen:    uint16(nameLen),
		PauseIdx:   pauseIdx,
		Flags:      flags,
		RecAtDelta: recDelta,
		LoginHash:  ext.LoginHash,
	})
	b.totalBytes += int64(nameLen) + 24

	if ext.Undecided {
		b.undecidedRecs = append(b.undecidedRecs, recIdx)
		b.totalBytes += 4
		if b.projectedBytes() > b.maxBytes && !b.dropLowestDistinctPositionsToFit() {
			b.truncated = true
			return false
		}
		return true
	}
	nSlots := len(ext.Slots)
	if !b.hasSlots {
		b.hasSlots = true
		b.numSlots = nSlots
		b.posUnsafe = make([]bool, nSlots)
		b.posPreferUUID = make([]bool, nSlots)
		b.posNotBareIDRefusable = make([]bool, nSlots)
		b.posUnclearRefusable = make([]bool, nSlots)
		b.posNotUnclearRefusable = make([]bool, nSlots)
		b.posExactOnly = make([]bool, nSlots)
		b.posNotExactOnly = make([]bool, nSlots)
		b.posHasDateLikeNum = make([]bool, nSlots)
		b.posHasUncertainNum = make([]bool, nSlots)
		b.posHashOnly = make([]bool, nSlots)
		b.posUnsafePresence = make([]bool, nSlots)
		b.posSafeClass = make([]shapeBucketSlotSafeClass, nSlots)
		b.posDroppedForSize = make([]bool, nSlots)
		b.posDroppedUUIDForSize = make([]bool, nSlots)
		b.posIsDate = make([]bool, nSlots)
		b.posSawDate = make([]bool, nSlots)
		b.posSawNonDate = make([]bool, nSlots)
		b.posSawNumber = make([]bool, nSlots)
		b.posSawUUID = make([]bool, nSlots)
		b.posSawNonUUID = make([]bool, nSlots)
		b.posNonUUIDUnsafe = make([]bool, nSlots)
		b.posCaseSeen = make([]uint8, nSlots)
		b.posHashes = make([][]uint64, nSlots)
		b.posRecIdxs = make([][]uint32, nSlots)
		b.posDistinct = make([]map[uint64]struct{}, nSlots)
		b.datePosOrdinals = make([]int, nSlots)
		for p := 0; p < nSlots; p++ {
			b.datePosOrdinals[p] = -1
		}
	} else if nSlots != b.numSlots {
		b.varArityCount++
		if b.varArityCount > 16 {
			b.varArity = true
		}
		b.undecidedRecs = append(b.undecidedRecs, recIdx)
		b.totalBytes += 4
		if b.projectedBytes() > b.maxBytes && !b.dropLowestDistinctPositionsToFit() {
			b.truncated = true
			return false
		}
		return true
	}

	setDateAt := func(ord int, ri uint32, pd ShapeBucketParsedDate) {
		ds := b.dateSlots[ord]
		need := int(ri) + 1
		if len(ds) < need {
			grow := need - len(ds)
			ds = append(ds, make([]ShapeBucketParsedDate, grow)...)
			b.totalBytes += int64(grow) * 12
		}
		ds[ri] = pd
		b.dateSlots[ord] = ds
	}

	ensureDateSlot := func(p int, ri uint32, markPriorRaw bool) int {
		ord := b.datePosOrdinals[p]
		if ord < 0 {
			ord = len(b.dateSlots)
			b.datePosOrdinals[p] = ord
			b.dateSlots = append(b.dateSlots, nil)
			b.dateHasRaw = append(b.dateHasRaw, false)
			if markPriorRaw && ri > 0 {
				rawPrefix := make([]ShapeBucketParsedDate, int(ri))
				for i := range rawPrefix {
					rawPrefix[i] = ShapeBucketParsedDate{Kind: shapeDateKindRaw}
				}
				b.dateSlots[ord] = rawPrefix
				b.totalBytes += int64(ri) * 12
			}
		}
		return ord
	}

	for p := 0; p < nSlots; p++ {
		sl := ext.Slots[p]
		if sl.Class == ShapeBucketSlotDate {
			b.posSawDate[p] = true
			if b.posDroppedForSize[p] {
				continue
			}
			ord := ensureDateSlot(p, recIdx, b.posSawNonDate[p])
			if b.posSawNonDate[p] {
				// Column already holds non-date values (odd word, UUID, number,
				// etc.): keep parsed dates for ranking with refusal off
				// (dateHasRaw=true) while preserving UUID and number hashes.
				b.dateHasRaw[ord] = true
				b.markSlotMixedUnsafe(p, true)
			} else {
				b.posIsDate[p] = true
				// Any hashes accumulated before the first Date on a pure-date
				// column can only be leading NULL entries (!b.posSawNonDate[p]);
				// release them and reconcile totalBytes so [Null, Date, ...]
				// matches [Date, Null, ...].
				if len(b.posHashes[p]) > 0 {
					b.totalBytes -= int64(len(b.posHashes[p])) * 12
					b.posHashes[p] = nil
					b.posRecIdxs[p] = nil
				}
			}
			pd := ParseShapeBucketDate(sl.Value, b.baseUnix)
			if pd.Kind == shapeDateKindRaw {
				b.dateHasRaw[ord] = true
			}
			setDateAt(ord, recIdx, pd)
			continue
		}
		if ord := b.datePosOrdinals[p]; ord >= 0 {
			if sl.IsNullOrAbsent {
				pd := ParseShapeBucketDate(sl.Value, b.baseUnix)
				if pd.Kind == shapeDateKindRaw {
					b.dateHasRaw[ord] = true
				}
				setDateAt(ord, recIdx, pd)
				continue
			}
			// Non-null non-date value after an earlier Date (odd word such as
			// "today"/"all", UUID, or number): keep dateSlots[ord] for ranking
			// with odd rows marked raw and refusal off (dateHasRaw=true), while
			// clearing posIsDate so UUID and number hashes stay indexed.
			b.posSawNonDate[p] = true
			b.posIsDate[p] = false
			b.dateHasRaw[ord] = true
			setDateAt(ord, recIdx, ShapeBucketParsedDate{Kind: shapeDateKindRaw})
			b.markSlotMixedUnsafe(p, true)
		} else if !sl.IsNullOrAbsent {
			b.posSawNonDate[p] = true
		}
		if b.posDroppedForSize[p] || (b.posNonUUIDUnsafe[p] && !b.posPreferUUID[p] && !b.posUnclearRefusable[p] && !b.posExactOnly[p] && !b.posHashOnly[p]) {
			continue
		}
		if b.posUnsafe[p] && !b.posPreferUUID[p] && !b.posUnclearRefusable[p] && !b.posExactOnly[p] && !b.posHashOnly[p] {
			continue
		}
		if sl.Class == ShapeBucketSlotUnsafe {
			// One unsafe value forbids refusal on column p without wiping
			// UUID or plain-number hashes in either recording order.
			b.markSlotMixedUnsafe(p, !sl.IsNullOrAbsent)
			continue
		}
		if isShapeBucketUnsafeFieldForPresence(sl) {
			b.posUnsafePresence[p] = true
		}
		if !sl.IsNullOrAbsent {
			mode := uint8(1)
			if sl.CaseInsensitive {
				mode = 2
			}
			b.posCaseSeen[p] |= mode
			if b.posCaseSeen[p] == 3 {
				b.dropSlotHashes(p, false)
				continue
			}
		}
		_, cls, safe, sawUUID := classifyShapeBucketSlot(sl, ShapeBucketSlotSafeOpts{
			UUIDSafeInView: b.uuidSafeNow(),
		})
		if !sawUUID && cls == shapeBucketSafeClassNumber {
			b.posSawNumber[p] = true
		}
		if sawUUID {
			b.posSawUUID[p] = true
			if !b.posNotBareIDRefusable[p] && (!safe || cls != shapeBucketSafeClassUUID) && !isShapeBucketBareRefusableID(sl) {
				b.posNotBareIDRefusable[p] = true
			}
		} else {
			b.posNotBareIDRefusable[p] = true
			if !sl.IsNullOrAbsent {
				b.posSawNonUUID[p] = true
			}
		}

		if b.posSawUUID[p] {
			// Position holds at least one UUID / strong ID (either this
			// recording or an earlier one). A foreign value ('N/A', nil UUID,
			// v5, all-digit 16-hex, plain word, etc.) in EITHER recording order
			// NEVER drops the position: keep posPreferUUID=true and all hashes
			// so recorded IDs keep D6 ownership, and forbid refusal on any
			// mixed or non-safe UUID column.
			pureSafeUUID := safe &&
				((sawUUID && cls == shapeBucketSafeClassUUID) || (sl.IsNullOrAbsent && cls == shapeBucketSafeClassEmpty)) &&
				!b.posUnsafe[p] && !b.posSawNonUUID[p] && !b.posNonUUIDUnsafe[p] &&
				!b.posUnclearRefusable[p] && !b.posExactOnly[p] && !b.posHasDateLikeNum[p] && !b.posHashOnly[p]
			if pureSafeUUID {
				b.posSafeClass[p] = shapeBucketSafeClassUUID
			} else {
				b.posUnsafe[p] = true
				b.posPreferUUID[p] = true
				b.posUnclearRefusable[p] = false
				b.posNotUnclearRefusable[p] = true
				b.posExactOnly[p] = false
				b.posNotExactOnly[p] = true
				b.posHasDateLikeNum[p] = false
				b.posHashOnly[p] = false
				b.posSafeClass[p] = shapeBucketSafeClassNone
			}
		} else {
			// Non-UUID column so far. Check whether a rejected plain number is
			// date/period/epoch-like so one 20260714 or US phone number never
			// switches off the whole numeric column.
			valForKey := sl.Value
			if sl.TrimBlank {
				valForKey = strings.TrimSpace(valForKey)
			}
			dateLikeNum, shortDateLikeNum := false, false
			if !safe && !sl.IsNullOrAbsent {
				dateLikeNum, shortDateLikeNum = dynamicval.IsDateOrEpochLikePlainNumber(sl.FieldName, valForKey, dynamicval.SafeDifferentKeyOptions{
					CaseInsensitive: sl.CaseInsensitive,
				})
			}

			effSafe := safe
			effCls := cls
			if !effSafe && shortDateLikeNum {
				effSafe = true
				effCls = shapeBucketSafeClassNumber
				b.posHasDateLikeNum[p] = true
			}

			if effSafe && !b.posUnsafe[p] {
				if effCls != shapeBucketSafeClassNone {
					merged, okMerge := shapeBucketMergeCohortSafeClass(b.posSafeClass[p], effCls)
					if okMerge {
						b.posSafeClass[p] = merged
					} else {
						// Recordings on slot p disagree on safe slot class:
						// downgrade from D1 safe so cross-class pairs never
						// falsely refuse, while checking opt-in RefuseUnclear.
						effSafe = false
						b.posSafeClass[p] = shapeBucketSafeClassNone
					}
				}
			}

			if !effSafe {
				if dateLikeNum {
					// >=10-digit date/epoch-like number (e.g. US phone 2015551234
					// or Unix epoch): never drop hashes; retain posUnclearRefusable
					// with posHasDateLikeNum=true so non-epoch live values keep
					// preference/RefuseUnclear while epoch-like live values skip
					// refusal.
					b.posHasDateLikeNum[p] = true
					if !b.posNotUnclearRefusable[p] {
						b.posUnsafe[p] = true
						b.posNonUUIDUnsafe[p] = true
						b.posUnclearRefusable[p] = true
						b.posSafeClass[p] = shapeBucketSafeClassNone
					} else if b.isWrite && b.posExactOnly[p] && !b.posNotExactOnly[p] && isShapeBucketExactOnlyEligible(sl) {
						b.posUnsafe[p] = true
						b.posNonUUIDUnsafe[p] = true
						b.posSafeClass[p] = shapeBucketSafeClassNone
					} else {
						b.posUnsafe[p] = true
						b.posNonUUIDUnsafe[p] = true
						b.posUnclearRefusable[p] = false
						b.posExactOnly[p] = false
						b.posHashOnly[p] = true
						b.posSafeClass[p] = shapeBucketSafeClassNone
					}
				} else if !b.posNotUnclearRefusable[p] {
					_, _, okUnclear, _ := classifyShapeBucketSlot(sl, ShapeBucketSlotSafeOpts{
						UUIDSafeInView:      b.uuidSafeNow(),
						AllowUnclearRefusal: true,
					})
					if !okUnclear && isShapeBucketUncertainNumeric(sl) &&
						!isShapeBucketUnsafeFieldName(sl.FieldName) &&
						!dynamicval.IsAppMintedOrRuntimeBucketValue(sl.FieldName, strings.TrimSpace(sl.Value)) &&
						!dynamicval.IsMeasuredEqualValue(sl.FieldName, strings.TrimSpace(sl.Value)) {
						// Short hex with large exponent (e.g. "12e45", "123e456",
						// "1e000123") or "1e21": hash as text and flag the slot
						// instead of dropping all hashes in the column.
						okUnclear = true
						b.posHasUncertainNum[p] = true
					}
					if okUnclear {
						b.posUnsafe[p] = true
						b.posNonUUIDUnsafe[p] = true
						b.posUnclearRefusable[p] = true
						b.posSafeClass[p] = shapeBucketSafeClassNone
					} else if b.isWrite && !b.posNotExactOnly[p] && isShapeBucketExactOnlyEligible(sl) {
						// Write-only exact presence: retain hashes solely for
						// ProbeSlotValuePresence (e.g. weekday numbers/names)
						// without affecting Query or read indexes.
						b.posUnsafe[p] = true
						b.posNonUUIDUnsafe[p] = true
						b.posUnclearRefusable[p] = false
						b.posNotUnclearRefusable[p] = true
						b.posExactOnly[p] = true
						b.posSafeClass[p] = shapeBucketSafeClassNone
					} else {
						// Keep tentative hashes until finalize in case a later
						// recording introduces a UUID/strong ID on slot p.
						b.posUnsafe[p] = true
						b.posNonUUIDUnsafe[p] = true
						b.posUnclearRefusable[p] = false
						b.posNotUnclearRefusable[p] = true
						b.posExactOnly[p] = false
						b.posNotExactOnly[p] = true
						b.posHashOnly[p] = true
						b.posSafeClass[p] = shapeBucketSafeClassNone
					}
				} else if b.isWrite && b.posExactOnly[p] && !b.posNotExactOnly[p] && isShapeBucketExactOnlyEligible(sl) {
					b.posUnsafe[p] = true
					b.posNonUUIDUnsafe[p] = true
					b.posSafeClass[p] = shapeBucketSafeClassNone
				} else {
					b.posUnsafe[p] = true
					b.posNonUUIDUnsafe[p] = true
					b.posUnclearRefusable[p] = false
					b.posExactOnly[p] = false
					b.posHashOnly[p] = true
					b.posSafeClass[p] = shapeBucketSafeClassNone
				}
			} else if b.posUnclearRefusable[p] || b.posExactOnly[p] || b.posHashOnly[p] {
				// Earlier recordings were VerdictUnclear, exact-only, or
				// hash-only; keep posUnsafe=true and continue recording hashes
				// so RefuseUnclear / ProbeSlotValuePresence / later-UUID
				// promotion stays complete and order-independent.
				b.posSafeClass[p] = shapeBucketSafeClassNone
			}
		}

		h, ok := CanonicalShapeBucketHash(sl)
		if !ok {
			h = shapeBucketTextHash(sl)
			b.posHasUncertainNum[p] = true
		}
		b.posHashes[p] = append(b.posHashes[p], h)
		b.posRecIdxs[p] = append(b.posRecIdxs[p], recIdx)
		b.totalBytes += 12
		dm := b.posDistinct[p]
		if dm == nil {
			dm = make(map[uint64]struct{}, 16)
			b.posDistinct[p] = dm
		}
		if len(dm) < shapeBucketDistinctSampleCap {
			dm[h] = struct{}{}
		}
	}

	if b.projectedBytes() > b.maxBytes && !b.dropLowestDistinctPositionsToFit() {
		b.truncated = true
		return false
	}
	return true
}

func (b *shapeBucketBuilder) finalize(complete, truncated bool) *ShapeBucketIndex {
	// Always drop build-time-only tracking maps (and any temporary *models.Mock
	// pointers in loginAns) before returning.
	b.seenNames = nil
	b.posDistinct = nil
	loginAns := b.loginAns
	loginSlots := b.loginSlots
	b.loginAns = nil
	b.loginSlots = nil

	// Never retain or sort multi-MiB build buffers for a truncated or
	// incomplete index: release slices immediately so a truncated marker holds
	// zero heap (accounted at shapeBucketMarkerBytes = 64 B in the store).
	if !complete || truncated || b.truncated {
		b.nameSlab.Reset()
		b.recs = nil
		b.pauseOverflow = nil
		b.posHashes = nil
		b.posRecIdxs = nil
		b.dateSlots = nil
		b.undecidedRecs = nil
		return &ShapeBucketIndex{
			Complete:  false,
			Truncated: truncated || b.truncated,
			estBytes:  0,
		}
	}

	// Empty complete scan: cacheable Complete=true, NumRecs=0 marker.
	if len(b.recs) == 0 {
		b.nameSlab.Reset()
		return &ShapeBucketIndex{
			Complete:           true,
			Truncated:          false,
			AllAnswersHaveData: true,
			AllEchoID:          true,
			UUIDSafeInView:     b.uuidSafeNow(),
			IsWrite:            b.isWrite,
			NumRecs:            0,
			estBytes:           0,
		}
	}

	// Retroactively downgrade any position that saw a UUID/ID token when
	// uuidSafeNow() became false mid-cohort, while keeping posPreferUUID[p]=true
	// and preserving its sorted hashes for recorded-UUID narrowing.
	uuidSafe := b.uuidSafeNow()
	for p := 0; p < b.numSlots; p++ {
		if b.posSawUUID[p] && !b.posNonUUIDUnsafe[p] && !b.posDroppedForSize[p] && !b.posIsDate[p] {
			b.posPreferUUID[p] = true
			if !uuidSafe {
				b.posUnsafe[p] = true
			}
		}
	}

	// Final budget check before sorting: shed any remaining low-cardinality
	// positions if needed to stay strictly within maxBytes.
	if b.projectedBytes() > b.maxBytes && !b.dropLowestDistinctPositionsToFit() {
		return b.finalize(false, true)
	}

	posIndexes := make([]shapeBucketPosIndex, b.numSlots)
	var posCaseInsensitive []bool
	var finalBytes int64
	nameSlab := b.nameSlab.String()
	finalBytes += int64(len(nameSlab))
	finalBytes += int64(len(b.recs)) * 24
	finalBytes += int64(len(b.undecidedRecs)) * 4
	if len(b.pauseOverflow) > 0 {
		finalBytes += int64(len(b.pauseOverflow)) * 16
	}

	var posPreferNumber []bool
	for p := 0; p < b.numSlots; p++ {
		preferNum := b.posUnsafe[p] && !b.posDroppedForSize[p] && !b.posIsDate[p] &&
			!b.posUnclearRefusable[p] && !b.posExactOnly[p] &&
			b.posSawNumber[p] && len(b.posHashes[p]) > 0
		keepHashes := !b.posUnsafe[p] || b.posPreferUUID[p] || b.posUnclearRefusable[p] || b.posExactOnly[p] || preferNum
		if !keepHashes || b.posIsDate[p] || len(b.posHashes[p]) == 0 {
			b.posHashes[p] = nil
			b.posRecIdxs[p] = nil
			b.posUnclearRefusable[p] = false
			b.posExactOnly[p] = false
			b.posHasDateLikeNum[p] = false
			b.posHasUncertainNum[p] = false
			continue
		}
		if preferNum {
			if posPreferNumber == nil {
				posPreferNumber = make([]bool, b.numSlots)
			}
			posPreferNumber[p] = true
		}
		if b.posCaseSeen[p] == 2 {
			if posCaseInsensitive == nil {
				posCaseInsensitive = make([]bool, b.numSlots)
			}
			posCaseInsensitive[p] = true
		}
		hashes := b.posHashes[p]
		idxs := b.posRecIdxs[p]
		b.posHashes[p] = nil
		b.posRecIdxs[p] = nil
		sortParallelHashRecs(hashes, idxs)
		hashes = clipUint64(hashes)
		idxs = clipUint32(idxs)
		posIndexes[p] = shapeBucketPosIndex{hashes: hashes, recIdxs: idxs}
		finalBytes += int64(len(hashes)) * 12
	}

	// Compact dateSlots / dateHasRaw / datePosOrdinals across every active
	// date-bearing column (pure-date AND mixed date+non-date columns) so
	// mixed columns keep date ranking with dateHasRaw=true (refusal off).
	activeDateSlots := make([][]ShapeBucketParsedDate, 0, len(b.dateSlots))
	activeDateHasRaw := make([]bool, 0, len(b.dateHasRaw))
	for p := 0; p < b.numSlots; p++ {
		ord := b.datePosOrdinals[p]
		if b.posDroppedForSize[p] || ord < 0 || ord >= len(b.dateSlots) {
			b.datePosOrdinals[p] = -1
			continue
		}
		b.datePosOrdinals[p] = len(activeDateSlots)
		activeDateSlots = append(activeDateSlots, b.dateSlots[ord])
		activeDateHasRaw = append(activeDateHasRaw, b.dateHasRaw[ord])
	}
	b.dateSlots = activeDateSlots
	b.dateHasRaw = activeDateHasRaw

	// Pad any date slot whose first date appeared after recIdx 0 and build
	// sorted dayEpoch index (8 B per recording) for O(log N) date probing.
	dateDayIndexes := make([]shapeBucketDateDayIndex, len(b.dateSlots))
	for ord := range b.dateSlots {
		ds := b.dateSlots[ord]
		if len(ds) < len(b.recs) {
			padded := make([]ShapeBucketParsedDate, len(b.recs))
			copy(padded, ds)
			ds = padded
		} else {
			ds = clipParsedDates(ds)
		}
		b.dateSlots[ord] = ds
		finalBytes += int64(len(ds)) * 12

		days := make([]int32, 0, len(ds))
		ridxs := make([]uint32, 0, len(ds))
		for ri, pd := range ds {
			if pd.Kind == shapeDateKindDay || pd.Kind == shapeDateKindDateTime {
				days = append(days, pd.DayEpoch)
				ridxs = append(ridxs, uint32(ri))
			}
		}
		sortParallelDayRecs(days, ridxs)
		dateDayIndexes[ord] = shapeBucketDateDayIndex{
			dayEpochs: clipInt32Slice(days),
			recIdxs:   clipUint32(ridxs),
		}
		finalBytes += int64(len(days)) * 8
	}

	recs := b.recs
	if len(recs) > 0 && cap(recs) > len(recs)+len(recs)/8 {
		cp := make([]ShapeBucketRecMeta, len(recs))
		copy(cp, recs)
		recs = cp
	}

	var posPreferUUID []bool
	for _, v := range b.posPreferUUID {
		if v {
			posPreferUUID = b.posPreferUUID
			break
		}
	}
	var posBareIDRefusable []bool
	for p := 0; p < b.numSlots; p++ {
		if b.posPreferUUID[p] && !b.posNotBareIDRefusable[p] && !b.posDroppedForSize[p] && !b.posIsDate[p] && len(posIndexes[p].hashes) > 0 {
			if posBareIDRefusable == nil {
				posBareIDRefusable = make([]bool, b.numSlots)
			}
			posBareIDRefusable[p] = true
		}
	}
	var posUnclearRefusable []bool
	for _, v := range b.posUnclearRefusable {
		if v {
			posUnclearRefusable = b.posUnclearRefusable
			break
		}
	}
	var posExactOnly []bool
	if b.isWrite {
		for _, v := range b.posExactOnly {
			if v {
				posExactOnly = b.posExactOnly
				break
			}
		}
	}
	var posHasDateLikeNum []bool
	for _, v := range b.posHasDateLikeNum {
		if v {
			posHasDateLikeNum = b.posHasDateLikeNum
			break
		}
	}
	var posHasUncertainNum []bool
	for _, v := range b.posHasUncertainNum {
		if v {
			posHasUncertainNum = b.posHasUncertainNum
			break
		}
	}
	var posMixed []bool
	for p := 0; p < b.numSlots; p++ {
		if b.posSawUUID[p] && b.posSawNonUUID[p] {
			if posMixed == nil {
				posMixed = make([]bool, b.numSlots)
			}
			posMixed[p] = true
		}
	}
	var posUnsafePresence []bool
	for _, v := range b.posUnsafePresence {
		if v {
			posUnsafePresence = b.posUnsafePresence
			break
		}
	}
	var posSafeClass []shapeBucketSlotSafeClass
	for _, v := range b.posSafeClass {
		if v != shapeBucketSafeClassNone {
			posSafeClass = b.posSafeClass
			break
		}
	}
	var posDroppedForSize []bool
	for _, v := range b.posDroppedForSize {
		if v {
			posDroppedForSize = b.posDroppedForSize
			break
		}
	}
	var posDroppedUUIDForSize []bool
	if b.uuidDroppedForSize {
		posDroppedUUIDForSize = b.posDroppedUUIDForSize
	}

	var loginAnsState map[uint64]uint8
	for lh, st := range loginAns {
		if st == nil || st.count < 1 {
			continue
		}
		if loginAnsState == nil {
			loginAnsState = make(map[uint64]uint8, len(loginAns))
		}
		if st.count < 2 {
			loginAnsState[lh] = 3
		} else if st.hasData {
			loginAnsState[lh] = 2
		} else {
			loginAnsState[lh] = 1
		}
	}
	var loginSlotVaries map[uint64][]bool
	for lh, st := range loginSlots {
		if st == nil || len(st.varies) == 0 {
			continue
		}
		anyV := false
		for _, v := range st.varies {
			if v {
				anyV = true
				break
			}
		}
		if anyV {
			if loginSlotVaries == nil {
				loginSlotVaries = make(map[uint64][]bool, len(loginSlots))
			}
			loginSlotVaries[lh] = st.varies
		}
	}
	if len(loginAnsState) > 0 {
		finalBytes += int64(len(loginAnsState)) * 16
	}
	if len(loginSlotVaries) > 0 {
		finalBytes += int64(len(loginSlotVaries)) * 24
		for _, varies := range loginSlotVaries {
			finalBytes += int64(len(varies))
		}
	}

	return &ShapeBucketIndex{
		Complete:                   true,
		Truncated:                  false,
		HasVariableArity:           b.varArity,
		AllAnswersHaveData:         b.allHasData,
		AllAnswersEqual:            b.hasAnswerHash && b.allAnswersEqual,
		AllEchoID:                  b.allEchoID,
		HasOwnedByOpenTest:         b.hasOwnedByOpen,
		UUIDSafeInView:             uuidSafe,
		UUIDPositionDroppedForSize: b.uuidDroppedForSize,
		loginAnsState:              loginAnsState,
		loginSlotVaries:            loginSlotVaries,
		IsWrite:                    b.isWrite,
		NumSlots:                   b.numSlots,
		NumRecs:                    len(recs),
		baseUnixSec:                b.baseUnix,
		nameSlab:                   nameSlab,
		recs:                       recs,
		pauseOverflow:              b.pauseOverflow,
		posUnsafe:                  b.posUnsafe,
		posPreferUUID:              posPreferUUID,
		posPreferNumber:            posPreferNumber,
		posBareIDRefusable:         posBareIDRefusable,
		posUnclearRefusable:        posUnclearRefusable,
		posExactOnly:               posExactOnly,
		posHasDateLikeNum:          posHasDateLikeNum,
		posHasUncertainNum:         posHasUncertainNum,
		posMixed:                   posMixed,
		posUnsafePresence:          posUnsafePresence,
		posSafeClass:               posSafeClass,
		posDroppedForSize:          posDroppedForSize,
		posDroppedUUIDForSize:      posDroppedUUIDForSize,
		posIsDate:                  b.posIsDate,
		posCaseInsensitive:         posCaseInsensitive,
		posIndexes:                 posIndexes,
		datePosOrdinals:            b.datePosOrdinals,
		dateSlots:                  b.dateSlots,
		dateDayIndexes:             dateDayIndexes,
		dateHasRaw:                 b.dateHasRaw,
		undecidedRecs:              clipUint32(b.undecidedRecs),
		estBytes:                   finalBytes,
	}
}

type parallelHashSorter struct {
	hashes  []uint64
	recIdxs []uint32
}

func (s parallelHashSorter) Len() int { return len(s.hashes) }
func (s parallelHashSorter) Less(i, j int) bool {
	if s.hashes[i] != s.hashes[j] {
		return s.hashes[i] < s.hashes[j]
	}
	return s.recIdxs[i] < s.recIdxs[j]
}
func (s parallelHashSorter) Swap(i, j int) {
	s.hashes[i], s.hashes[j] = s.hashes[j], s.hashes[i]
	s.recIdxs[i], s.recIdxs[j] = s.recIdxs[j], s.recIdxs[i]
}

func sortParallelHashRecs(hashes []uint64, recIdxs []uint32) {
	if len(hashes) <= 1 {
		return
	}
	sort.Sort(parallelHashSorter{hashes: hashes, recIdxs: recIdxs})
}

type parallelDaySorter struct {
	days    []int32
	recIdxs []uint32
}

func (s parallelDaySorter) Len() int { return len(s.days) }
func (s parallelDaySorter) Less(i, j int) bool {
	if s.days[i] != s.days[j] {
		return s.days[i] < s.days[j]
	}
	return s.recIdxs[i] < s.recIdxs[j]
}
func (s parallelDaySorter) Swap(i, j int) {
	s.days[i], s.days[j] = s.days[j], s.days[i]
	s.recIdxs[i], s.recIdxs[j] = s.recIdxs[j], s.recIdxs[i]
}

func sortParallelDayRecs(days []int32, recIdxs []uint32) {
	if len(days) <= 1 {
		return
	}
	sort.Sort(parallelDaySorter{days: days, recIdxs: recIdxs})
}

func clipUint64(s []uint64) []uint64 {
	if len(s) == 0 {
		return nil
	}
	if cap(s) <= len(s)+len(s)/8 {
		return s[:len(s):len(s)]
	}
	cp := make([]uint64, len(s))
	copy(cp, s)
	return cp
}

func clipUint32(s []uint32) []uint32 {
	if len(s) == 0 {
		return nil
	}
	if cap(s) <= len(s)+len(s)/8 {
		return s[:len(s):len(s)]
	}
	cp := make([]uint32, len(s))
	copy(cp, s)
	return cp
}

func clipInt32Slice(s []int32) []int32 {
	if len(s) == 0 {
		return nil
	}
	if cap(s) <= len(s)+len(s)/8 {
		return s[:len(s):len(s)]
	}
	cp := make([]int32, len(s))
	copy(cp, s)
	return cp
}

func clipParsedDates(s []ShapeBucketParsedDate) []ShapeBucketParsedDate {
	if len(s) == 0 {
		return nil
	}
	if cap(s) <= len(s)+len(s)/8 {
		return s[:len(s):len(s)]
	}
	cp := make([]ShapeBucketParsedDate, len(s))
	copy(cp, s)
	return cp
}

func runShapeBucketBuildPass(
	ctx context.Context,
	db, base MockMemDb,
	cfg ShapeBucketConfig,
	maxBytes int64,
) (*ShapeBucketIndex, bool, error) {
	if cfg.Stats != nil {
		cfg.Stats.Builds.Add(1)
	}
	builder := newShapeBucketBuilder(base, cfg.IsWrite, cfg.UUIDSafeInView, maxBytes)
	builder.answersEqual = cfg.AnswersEqual
	builder.prepareAnswer = cfg.PrepareAnswer
	builder.slotVariance = cfg.SlotVariance
	revBefore, hasRevBefore := shapeBucketOutsidePoolRevOn(db, base, cfg.Kind)
	if hasRevBefore && !KeptGeneration(revBefore) {
		// Outside pool swap or staging in progress (RestagedGeneration / Elsewhere):
		// do not cache an incomplete snapshot.
		return &ShapeBucketIndex{Complete: false}, false, nil
	}

	sawNilMock := false
	truncated := false
	visitMock := func(m *models.Mock) bool {
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		if m == nil {
			sawNilMock = true
			return false
		}
		if cfg.IsHidden != nil && cfg.IsHidden(m) {
			return true
		}
		if m.Name != "" && builder.hasSeenName(m.Name) {
			return true
		}
		if !builder.add(m, cfg.Extract(m)) {
			truncated = true
			return false
		}
		return true
	}

	if err := cfg.Stream(ctx, visitMock); err != nil {
		_ = builder.finalize(false, false)
		return nil, false, err
	}
	if ctx != nil && ctx.Err() != nil {
		_ = builder.finalize(false, false)
		return nil, false, ctx.Err()
	}
	if sawNilMock {
		_ = builder.finalize(false, false)
		return &ShapeBucketIndex{Complete: false}, false, nil
	}
	if truncated || builder.truncated {
		return builder.finalize(false, true), true, nil
	}

	// If an off-heap recording moved into memory during Stream
	// (OutsidePoolRevision advanced), catch up any unseen resident recording
	// before finalizing so no recording can fall between disk and memory.
	// Also refuse to publish Complete if an outside-pool swap was in flight
	// (!KeptGeneration) or admits keep racing past the bounded catch-up limit.
	const maxAdmitCatchups = 2
	for catchup := 0; ; catchup++ {
		revAfter, hasRevAfter := shapeBucketOutsidePoolRevOn(db, base, cfg.Kind)
		if hasRevAfter && !KeptGeneration(revAfter) {
			_ = builder.finalize(false, false)
			return &ShapeBucketIndex{Complete: false}, false, nil
		}
		if !hasRevBefore || !hasRevAfter || revAfter == revBefore {
			break
		}
		if catchup >= maxAdmitCatchups {
			_ = builder.finalize(false, false)
			return &ShapeBucketIndex{Complete: false}, false, nil
		}
		revBefore = revAfter
		catchupFn := cfg.StreamResident
		if catchupFn == nil {
			catchupFn = cfg.Stream
		}
		if err := catchupFn(ctx, visitMock); err != nil {
			_ = builder.finalize(false, false)
			return nil, false, err
		}
		if ctx != nil && ctx.Err() != nil {
			_ = builder.finalize(false, false)
			return nil, false, ctx.Err()
		}
		if sawNilMock {
			_ = builder.finalize(false, false)
			return &ShapeBucketIndex{Complete: false}, false, nil
		}
		if truncated || builder.truncated {
			return builder.finalize(false, true), true, nil
		}
	}

	return builder.finalize(true, false), true, nil
}

// GetOrBuildShapeBucketIndex builds (once per staging + shape via store-level
// singleflight) or returns the cached immutable *ShapeBucketIndex.
//
// Guarantees:
//   - Keyed ONLY by staging (RecordedSetGen, MockRulesGeneration, Kind,
//     SubKind, Shape, extract flags): test open/close, pause changes,
//     EnsureWindowCohort, evictions, admits, and message deliveries NEVER wipe
//     or invalidate the warm staging index.
//   - OwnRepeat(db) and outside-guard bypass (StrictMockWindowOptedOut)
//     neither read nor populate the staging cache.
//   - 8 MiB per index inside 16 MiB store-wide cap (including Layer-2 rank
//     lists); near 8 MiB, drops lowest-distinct-value positions first so the
//     index stays Complete.
//   - Truncated and empty complete markers occupy 64 B (never 4-8 MiB).
//   - At most 4 concurrent distinct-shape builds per store (independent of
//     AcquireShapeScanStreamSlot); freed automatically on restage.
func GetOrBuildShapeBucketIndex(ctx context.Context, db MockMemDb, cfg ShapeBucketConfig) (*ShapeBucketIndex, bool, error) {
	if db == nil || cfg.Kind == "" || cfg.Shape == "" || cfg.Stream == nil || cfg.Extract == nil {
		return &ShapeBucketIndex{Complete: false}, false, nil
	}
	base := unwrapShapeScanBase(db)
	if base == nil {
		base = db
	}
	if shapeBucketBypassedOn(db, base) {
		return &ShapeBucketIndex{Complete: false}, false, nil
	}
	maxBytes, maxTotalBytes, maxBuckets := shapeBucketNormalizedLimits(cfg.Limits)

	st := getShapeBucketStore(base)
	if st == nil {
		idx, _, err := runShapeBucketBuildPass(ctx, db, base, cfg, maxBytes)
		return idx, false, err
	}

	shapeHash := shapeBucketStagingShapeHash(cfg)

	for attempt := 0; attempt <= shapeBucketMaxWaitRetries; attempt++ {
		snap := captureShapeBucketStagingSnap(db, base, cfg.Kind)
		if !snap.kept {
			// Store moved (RestagedGeneration / ElsewhereGeneration) or closed /
			// not yet staged: refuse Complete and store nothing.
			return &ShapeBucketIndex{Complete: false}, false, nil
		}
		if !snap.hasRec {
			// Minimal test double without RecordedSetGen/StagingEpoch: build
			// uncached once.
			idx, _, err := runShapeBucketBuildPass(ctx, db, base, cfg, maxBytes)
			return idx, false, err
		}
		key := shapeBucketStoreKey{
			recGen:      snap.recGen,
			stageEpoch:  snap.stageEpoch,
			rulesGen:    snap.rulesGen,
			beforeFirst: snap.beforeFirst,
			kind:        cfg.Kind,
			subKind:     cfg.SubKind,
			shapeHash:   shapeHash,
		}

		st.mu.Lock()
		st.syncStagingLocked(snap.recGen, snap.stageEpoch, snap.rulesGen)
		if e, ok := st.entries[key]; ok && e != nil && e.idx != nil {
			idx := e.idx
			st.mu.Unlock()
			if cfg.Stats != nil {
				cfg.Stats.CacheHits.Add(1)
			}
			return idx, true, nil
		}
		if call, ok := st.inFlight[key]; ok {
			st.mu.Unlock()
			if cfg.Stats != nil {
				cfg.Stats.SingleflightWaits.Add(1)
			}
			if ctx != nil {
				select {
				case <-call.done:
				case <-ctx.Done():
					return nil, false, ctx.Err()
				}
			} else {
				<-call.done
			}
			if call.ok && call.idx != nil {
				if cfg.Stats != nil {
					cfg.Stats.CacheHits.Add(1)
				}
				return call.idx, true, nil
			}
			if ctx != nil && ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			continue
		}

		call := &shapeBucketInFlight{done: make(chan struct{})}
		st.inFlight[key] = call
		st.mu.Unlock()

		// Acquire one of the 4 build slots outside st.mu.
		var acquired bool
		if ctx != nil {
			select {
			case st.buildSem <- struct{}{}:
				acquired = true
			case <-ctx.Done():
				st.mu.Lock()
				if st.inFlight[key] == call {
					delete(st.inFlight, key)
				}
				st.mu.Unlock()
				close(call.done)
				return nil, false, ctx.Err()
			}
		} else {
			st.buildSem <- struct{}{}
			acquired = true
		}

		var (
			idx       *ShapeBucketIndex
			cacheable bool
			buildErr  error
			snapValid bool
		)
		func() {
			defer func() {
				if acquired {
					<-st.buildSem
				}
				afterSnap := captureShapeBucketStagingSnap(db, base, cfg.Kind)
				snapValid = afterSnap.kept &&
					afterSnap.hasRec &&
					afterSnap.recGen == snap.recGen &&
					afterSnap.stageEpoch == snap.stageEpoch &&
					afterSnap.rulesGen == snap.rulesGen &&
					afterSnap.beforeFirst == snap.beforeFirst
				st.mu.Lock()
				if st.inFlight[key] == call {
					delete(st.inFlight, key)
				}
				if buildErr == nil && idx != nil && cacheable && snapValid {
					st.syncStagingLocked(snap.recGen, snap.stageEpoch, snap.rulesGen)
					st.storeEntryLocked(key, idx, maxBuckets, maxTotalBytes)
					call.idx = idx
					call.ok = true
				} else if buildErr != nil {
					call.err = buildErr
				}
				st.mu.Unlock()
				close(call.done)
			}()
			idx, cacheable, buildErr = runShapeBucketBuildPass(ctx, db, base, cfg, maxBytes)
		}()

		if buildErr != nil {
			return nil, false, buildErr
		}
		if idx == nil || !snapValid {
			return &ShapeBucketIndex{Complete: false}, false, nil
		}
		return idx, false, nil
	}

	// Exhausted wait retries after repeated leader cancellations/errors: run one
	// bounded build pass directly under the 4-build semaphore without hanging.
	preSnap := captureShapeBucketStagingSnap(db, base, cfg.Kind)
	if !preSnap.kept {
		return &ShapeBucketIndex{Complete: false}, false, nil
	}
	if ctx != nil {
		select {
		case st.buildSem <- struct{}{}:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	} else {
		st.buildSem <- struct{}{}
	}
	defer func() { <-st.buildSem }()
	idx, _, err := runShapeBucketBuildPass(ctx, db, base, cfg, maxBytes)
	if err != nil {
		return nil, false, err
	}
	postSnap := captureShapeBucketStagingSnap(db, base, cfg.Kind)
	if idx == nil || !postSnap.kept ||
		(preSnap.hasRec && (postSnap.recGen != preSnap.recGen || postSnap.stageEpoch != preSnap.stageEpoch || postSnap.rulesGen != preSnap.rulesGen || postSnap.beforeFirst != preSnap.beforeFirst)) {
		return &ShapeBucketIndex{Complete: false}, false, nil
	}
	return idx, false, nil
}

// HydrateWindowMockByName loads ONLY the single recording targetName in O(1):
// when db implements WindowMockByNameLoader (MockManager, heldScope,
// scopedMockDb), it checks resident memory first and then performs one
// LookupEntryMetaByName lookup on disk (respecting view visibility without
// walking the cohort metadata). Falls back to StreamWindowOffHeapCohortPartitioned
// only for test doubles that do not implement WindowMockByNameLoader.
func HydrateWindowMockByName(db MockMemDb, kind models.Kind, keys []string, targetName string) (*models.Mock, error) {
	if db == nil || kind == "" || targetName == "" {
		return nil, nil
	}
	if mk, supported, err := LoadWindowMockByName(db, kind, targetName); supported {
		return mk, err
	}
	if len(keys) == 0 {
		return nil, nil
	}
	var found *models.Mock
	err := StreamWindowOffHeapCohortPartitioned(
		db,
		kind,
		keys,
		8,
		func(name string) bool { return name != targetName },
		func(chunk []*models.Mock) bool {
			for _, m := range chunk {
				if m != nil && m.Name == targetName {
					found = m
					return false
				}
			}
			return true
		},
		func() bool { return false },
		nil,
	)
	if err != nil {
		return nil, err
	}
	return found, nil
}
