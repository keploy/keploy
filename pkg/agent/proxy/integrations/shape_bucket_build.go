package integrations

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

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
	// own recordings). Parsers should opt in ONLY where v3.13.23 refuses new-UUID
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
	// hiding). Callers MUST run inside BeginWindowCall(db), stream off-heap
	// disk entries BEFORE resident memory (builder deduplicates by Name), and
	// return a non-nil error if the underlying store ended early / incomplete.
	// Passing a nil *models.Mock to visit marks the build incomplete.
	// Stream and Extract must NOT acquire AcquireShapeScanStreamSlot or start a
	// nested shared scan.
	Stream func(ctx context.Context, visit func(m *models.Mock) bool) error
	// StreamResident optionally re-walks only resident in-memory recordings of
	// this shape when OutsidePoolRevision advances during Stream (e.g., an
	// off-heap recording was admitted to memory mid-build). When nil and the
	// revision moves during Stream, GetOrBuildShapeBucketIndex runs one bounded
	// catch-up pass of Stream, skipping already-seen names before Extract.
	StreamResident func(ctx context.Context, visit func(m *models.Mock) bool) error
	// IsHidden optionally excludes mocks before they enter the index (legacy
	// pure extract filter only; staging-scoped callers leave this nil and check
	// per-view visibility at query/claim time).
	IsHidden func(m *models.Mock) bool
	// Extract extracts non-date slots, date slots, data-bearing status, and
	// login hash for one recording.
	Extract func(m *models.Mock) ShapeBucketExtracted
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
	AllAnswersEqual    bool
	AllEchoID          bool
	HasOwnedByOpenTest bool
	UUIDSafeInView     bool
	IsWrite            bool
	NumSlots           int
	NumRecs            int

	baseUnixSec         int64
	nameSlab            string
	recs                []ShapeBucketRecMeta
	pauseOverflow       map[uint32]int32 // nil unless a recording has PauseIdx > math.MaxInt16
	posUnsafe           []bool
	posPreferUUID       []bool // true when slot p kept UUID hashes even if posUnsafe[p] is true
	posBareIDRefusable  []bool // true when every recorded slot p was a bare structured ID on a non-unsafe field
	posUnclearRefusable []bool // true when slot p kept VerdictUnclear hashes for opt-in RefuseUnclear
	posExactOnly        []bool // write-only: hashes kept solely for ProbeSlotValuePresence (never used by Query)
	posMixed            []bool // true when slot p mixed UUID/structured ID with non-UUID recordings
	posUnsafePresence   []bool // true when slot p saw an unsafe field name (blocks ProbeSlotValuePresence)
	posSafeClass        []shapeBucketSlotSafeClass
	posDroppedForSize   []bool // true when slot p was dropped near maxBytes to stay Complete
	posIsDate           []bool
	posCaseInsensitive  []bool
	posIndexes          []shapeBucketPosIndex

	// Date positions (indexed by compact dateSlotOrdinal 0..len(datePosMap)-1).
	datePosOrdinals []int // maps slot p -> ordinal in dateSlots/dateDayIndexes (-1 if not date)
	dateSlots       [][]ShapeBucketParsedDate
	dateDayIndexes  []shapeBucketDateDayIndex
	dateHasRaw      []bool

	// Recordings whose non-date structure was marked Undecided; always included
	// in narrowed candidate sets so undecided entries never cause refusal.
	undecidedRecs []uint32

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
	recGen    uint64
	rulesGen  uint64
	kind      models.Kind
	subKind   uint8
	shapeHash [32]byte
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
	recGen        uint64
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
	raw, kept := Keep(base, shapeBucketStoreSlot{}, func() any {
		return &shapeBucketStore{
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
	st.mu.Lock()
	if !st.hooked {
		st.hooked = true
		WhenRestaged(base, shapeBucketStoreSlot{}, func() {
			st.clearAll()
		})
	}
	st.mu.Unlock()
	return st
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

func (st *shapeBucketStore) syncStagingLocked(recGen, rulesGen uint64) {
	if st.hasSnap && st.recGen == recGen && st.rulesGen == rulesGen {
		return
	}
	old := st.entries
	st.entries = make(map[shapeBucketStoreKey]*shapeBucketStoreEntry)
	st.order = nil
	st.totalBytes = 0
	st.recGen = recGen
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

// shapeBucketBuilder accumulates compact value-only structures during the
// singleflight leader pass and finalizes into an immutable *ShapeBucketIndex.
type shapeBucketBuilder struct {
	sched           *models.WindowSchedule
	hasSched        bool
	isWrite         bool
	uuidSafeInView  bool
	maxBytes        int64
	baseUnix        int64
	hasBase         bool
	numSlots        int
	hasSlots        bool
	varArity        bool
	varArityCount   int
	allHasData      bool
	allAnswersEqual bool
	hasAnswerHash   bool
	firstAnswerHash uint64
	allEchoID       bool
	hasOwnedByOpen  bool
	truncated       bool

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
	posUnsafePresence      []bool
	posSafeClass           []shapeBucketSlotSafeClass
	posDroppedForSize      []bool
	posIsDate              []bool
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
	for _, ds := range b.dateSlots {
		if len(ds) < nRecs {
			padBytes += int64(nRecs-len(ds)) * 12
		}
	}
	return b.totalBytes + padBytes + int64(len(b.dateSlots))*int64(nRecs)*8
}

func (b *shapeBucketBuilder) hasSeenName(name string) bool {
	if name == "" || b.seenNames == nil {
		return false
	}
	_, dup := b.seenNames[name]
	return dup
}

func (b *shapeBucketBuilder) dropSlotHashes(p int, forSize bool) {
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
	b.posSafeClass[p] = shapeBucketSafeClassNone
	if forSize {
		b.posDroppedForSize[p] = true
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

// dropLowestDistinctPositionsToFit sheds write-only posExactOnly slots first,
// then low-selectivity safe/unclear/UUID positions (fewest distinct hash values
// first) whenever projectedBytes exceeds maxBytes, keeping high-cardinality
// ID/email/UUID columns and staying Complete.
func (b *shapeBucketBuilder) dropLowestDistinctPositionsToFit() bool {
	for b.projectedBytes() > b.maxBytes {
		bestP := -1
		bestExactOnly := false
		bestDistinct := math.MaxInt
		bestLen := -1
		for p := 0; p < b.numSlots; p++ {
			if b.posIsDate[p] || len(b.posHashes[p]) == 0 {
				continue
			}
			if b.posUnsafe[p] && !b.posPreferUUID[p] && !b.posUnclearRefusable[p] && !b.posExactOnly[p] {
				continue
			}
			eo := b.posExactOnly[p]
			d := len(b.posDistinct[p])
			n := len(b.posHashes[p])
			better := bestP < 0
			if !better && eo != bestExactOnly {
				better = eo
			} else if !better {
				better = d < bestDistinct || (d == bestDistinct && n > bestLen) || (d == bestDistinct && n == bestLen && p > bestP)
			}
			if better {
				bestP = p
				bestExactOnly = eo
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
		b.posUnsafePresence = make([]bool, nSlots)
		b.posSafeClass = make([]shapeBucketSlotSafeClass, nSlots)
		b.posDroppedForSize = make([]bool, nSlots)
		b.posIsDate = make([]bool, nSlots)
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

	for p := 0; p < nSlots; p++ {
		sl := ext.Slots[p]
		if sl.Class == ShapeBucketSlotDate {
			b.posIsDate[p] = true
			b.dropSlotHashes(p, false)
			ord := b.datePosOrdinals[p]
			if ord < 0 {
				ord = len(b.dateSlots)
				b.datePosOrdinals[p] = ord
				b.dateSlots = append(b.dateSlots, nil)
				b.dateHasRaw = append(b.dateHasRaw, false)
			}
			pd := ParseShapeBucketDate(sl.Value, b.baseUnix)
			if pd.Kind == shapeDateKindRaw {
				b.dateHasRaw[ord] = true
			}
			setDateAt(ord, recIdx, pd)
			continue
		}
		if ord := b.datePosOrdinals[p]; ord >= 0 {
			pd := ParseShapeBucketDate(sl.Value, b.baseUnix)
			if pd.Kind == shapeDateKindRaw {
				b.dateHasRaw[ord] = true
			}
			setDateAt(ord, recIdx, pd)
			continue
		}
		if b.posDroppedForSize[p] || (b.posNonUUIDUnsafe[p] && !b.posUnclearRefusable[p] && !b.posExactOnly[p]) {
			continue
		}
		if b.posUnsafe[p] && !b.posPreferUUID[p] && !b.posUnclearRefusable[p] && !b.posExactOnly[p] {
			continue
		}
		if sl.Class == ShapeBucketSlotUnsafe {
			b.dropSlotHashes(p, false)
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
		if safe && !sawUUID && cls != shapeBucketSafeClassNone {
			merged, okMerge := shapeBucketMergeCohortSafeClass(b.posSafeClass[p], cls)
			if okMerge {
				b.posSafeClass[p] = merged
			} else {
				// Recordings on slot p disagree on safe slot class:
				// downgrade from D1 safe so cross-class pairs never falsely
				// refuse, while checking opt-in RefuseUnclear below.
				safe = false
				b.posSafeClass[p] = shapeBucketSafeClassNone
			}
		}
		if !safe {
			if sawUUID && !b.posNonUUIDUnsafe[p] && !b.posUnclearRefusable[p] && !b.posExactOnly[p] {
				// UUID-only downgrade: mark posUnsafe[p]=true so new UUIDs
				// never falsely refuse, while retaining posPreferUUID[p]=true
				// and keeping hashes so recorded UUIDs narrow to their own row
				// on BOTH reads and writes.
				b.posUnsafe[p] = true
				b.posPreferUUID[p] = true
			} else if !sawUUID && !b.posPreferUUID[p] && !b.posSawUUID[p] {
				if !b.posNotUnclearRefusable[p] {
					_, _, okUnclear, _ := classifyShapeBucketSlot(sl, ShapeBucketSlotSafeOpts{
						UUIDSafeInView:      b.uuidSafeNow(),
						AllowUnclearRefusal: true,
					})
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
						b.dropSlotHashes(p, false)
						continue
					}
				} else if b.isWrite && b.posExactOnly[p] && !b.posNotExactOnly[p] && isShapeBucketExactOnlyEligible(sl) {
					b.posUnsafe[p] = true
					b.posNonUUIDUnsafe[p] = true
					b.posSafeClass[p] = shapeBucketSafeClassNone
				} else {
					b.dropSlotHashes(p, false)
					continue
				}
			} else {
				b.dropSlotHashes(p, false)
				continue
			}
		} else if b.posUnclearRefusable[p] || b.posExactOnly[p] {
			if sawUUID {
				// Mixing an earlier VerdictUnclear/exact-only recording with a
				// UUID or structured ID on slot p drops hashes so mixed slots
				// stay Unknown and never falsely refuse.
				b.dropSlotHashes(p, false)
				continue
			}
			// Earlier recordings were VerdictUnclear or exact-only; keep
			// posUnsafe[p]=true and continue recording hashes so RefuseUnclear
			// / ProbeSlotValuePresence stays complete.
			b.posSafeClass[p] = shapeBucketSafeClassNone
		}
		h, ok := CanonicalShapeBucketHash(sl)
		if !ok {
			b.dropSlotHashes(p, false)
			continue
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
	// Always drop build-time-only tracking maps before returning.
	b.seenNames = nil
	b.posDistinct = nil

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

	for p := 0; p < b.numSlots; p++ {
		keepHashes := !b.posUnsafe[p] || b.posPreferUUID[p] || b.posUnclearRefusable[p] || b.posExactOnly[p]
		if !keepHashes || b.posIsDate[p] || len(b.posHashes[p]) == 0 {
			b.posHashes[p] = nil
			b.posRecIdxs[p] = nil
			b.posUnclearRefusable[p] = false
			b.posExactOnly[p] = false
			continue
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

	return &ShapeBucketIndex{
		Complete:            true,
		Truncated:           false,
		HasVariableArity:    b.varArity,
		AllAnswersHaveData:  b.allHasData,
		AllAnswersEqual:     b.hasAnswerHash && b.allAnswersEqual,
		AllEchoID:           b.allEchoID,
		HasOwnedByOpenTest:  b.hasOwnedByOpen,
		UUIDSafeInView:      uuidSafe,
		IsWrite:             b.isWrite,
		NumSlots:            b.numSlots,
		NumRecs:             len(recs),
		baseUnixSec:         b.baseUnix,
		nameSlab:            nameSlab,
		recs:                recs,
		pauseOverflow:       b.pauseOverflow,
		posUnsafe:           b.posUnsafe,
		posPreferUUID:       posPreferUUID,
		posBareIDRefusable:  posBareIDRefusable,
		posUnclearRefusable: posUnclearRefusable,
		posExactOnly:        posExactOnly,
		posMixed:            posMixed,
		posUnsafePresence:   posUnsafePresence,
		posSafeClass:        posSafeClass,
		posDroppedForSize:   posDroppedForSize,
		posIsDate:           b.posIsDate,
		posCaseInsensitive:  posCaseInsensitive,
		posIndexes:          posIndexes,
		datePosOrdinals:     b.datePosOrdinals,
		dateSlots:           b.dateSlots,
		dateDayIndexes:      dateDayIndexes,
		dateHasRaw:          b.dateHasRaw,
		undecidedRecs:       clipUint32(b.undecidedRecs),
		estBytes:            finalBytes,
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
	revBefore, hasRevBefore := OutsidePoolRevision(base, cfg.Kind)
	if hasRevBefore && !KeptGeneration(revBefore) {
		// Outside pool swap in progress (RestagedGeneration / Elsewhere):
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
		revAfter, hasRevAfter := OutsidePoolRevision(base, cfg.Kind)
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
//   - OwnRepeat(db) and outside-guard bypass (ExactMatchingSuppressed /
//     StrictMockWindowOptedOut) neither read nor populate the staging cache.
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
		recGen, hasRec := RecordedSetGenOf(base)
		if !hasRec || recGen == 0 || !KeptGeneration(recGen) {
			idx, _, err := runShapeBucketBuildPass(ctx, db, base, cfg, maxBytes)
			return idx, false, err
		}
		rulesGen := models.MockRulesGeneration()
		key := shapeBucketStoreKey{
			recGen:    recGen,
			rulesGen:  rulesGen,
			kind:      cfg.Kind,
			subKind:   cfg.SubKind,
			shapeHash: shapeHash,
		}

		st.mu.Lock()
		st.syncStagingLocked(recGen, rulesGen)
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
		)
		func() {
			defer func() {
				if acquired {
					<-st.buildSem
				}
				st.mu.Lock()
				if st.inFlight[key] == call {
					delete(st.inFlight, key)
				}
				curRecGen, curHasRec := RecordedSetGenOf(base)
				if buildErr == nil && idx != nil && cacheable &&
					curHasRec && curRecGen == recGen &&
					models.MockRulesGeneration() == rulesGen {
					st.syncStagingLocked(recGen, rulesGen)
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
		if idx == nil {
			return &ShapeBucketIndex{Complete: false}, false, nil
		}
		return idx, false, nil
	}

	// Exhausted wait retries after repeated leader cancellations/errors: run one
	// bounded build pass directly under the 4-build semaphore without hanging.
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
	if idx == nil {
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
