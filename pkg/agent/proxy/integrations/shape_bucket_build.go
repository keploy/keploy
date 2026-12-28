package integrations

import (
	"context"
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
	shapeBucketSubKindBase     uint8 = 200
	shapeBucketEmitBatchSize         = 256
	shapeBucketMaxRankEntries        = 16
	shapeBucketMaxRankBytes    int64 = 1 << 20
	shapeBucketSmallCandCutoff       = 32
	shapeBucketFallbackSlots         = 4
)

// ShapeBucketConfig configures one shared view-scoped bucket index build.
type ShapeBucketConfig struct {
	Kind    models.Kind
	SubKind uint8
	// IsWrite distinguishes write shapes from read shapes for UUID safety:
	//   - Reads (!IsWrite): UUID is SAFE when the parser/3.13.23 refuses that
	//     read in the same state (e.g. PostgreSQL, MySQL, MongoDB, gRPC).
	//     Where the parser/3.13.23 answers a new-UUID read in that state
	//     (e.g. HTTP/1.1, HTTP/2, Redis), set UUIDUnsafeInView = true so the
	//     index NEVER changes an answer.
	//   - Writes (IsWrite) with a test open (!OutsideTestView): UUID is SAFE
	//     when answers carry data, UNSAFE when answers are bare receipts.
	//   - Writes (IsWrite) between tests (OutsideTestView): UUID is UNSAFE
	//     (both bare receipts and data-bearing RETURNING/generated-id writes
	//     use the cursor in the present pause) unless every recording in the
	//     cohort echoes the request ID (ShapeBucketRecEchoesID).
	IsWrite bool
	// UUIDUnsafeInView marks UUID/ULID/KSUID/ObjectID/HexID slots UNSAFE for
	// this view regardless of IsWrite or AnswerHasData. The index may never
	// change an answer: parsers set UUIDUnsafeInView = true whenever the
	// parser/3.13.23 answers a call differing only in a new UUID in this
	// state (such as HTTP/1.1 and HTTP/2 reads in both states, and Redis
	// reads), so Query narrows on all other safe positions and never returns
	// NeverRecorded on a UUID-only difference.
	UUIDUnsafeInView bool
	// Shape is the canonical protocol shape key (method/op/route/table/collection
	// plus noise/redaction/proven flags). Must NEVER contain a pointer address or
	// per-call live value.
	Shape string
	// ViewTag optionally disambiguates extra view predicates (pure value, never
	// a pointer). Standard view coordinates (RecordedSetGen, rulesGen, curPause,
	// structural stageGen/outsideRev, openTest, winStart/winEnd, dynScope,
	// beforeFirst, outsideView) are encoded automatically.
	ViewTag string
	// Limits overrides ShapeScanLimits (defaults to 4 MiB bucket / 16 MiB store,
	// with UseStructuralOutsideRevision always forced true so AdmitWindowMock
	// never invalidates the warm index).
	Limits ShapeScanLimits
	// Stream yields every candidate recording in this view in canonical order.
	// Callers should stream both resident and off-heap cohorts filtered through
	// the caller's view (e.g. WindowChunkFilter).
	Stream func(ctx context.Context, visit func(m *models.Mock) bool) error
	// IsHidden optionally excludes mocks hidden from the current caller view
	// (e.g. later-pause mocks at app start) before they enter the index.
	IsHidden func(m *models.Mock) bool
	// Extract extracts non-date slots, date slots, data-bearing status, and
	// login hash for one visible recording.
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

// ShapeBucketIndex is an immutable, view-scoped, pointer-free inverted index
// over one protocol shape's visible recordings.
type ShapeBucketIndex struct {
	Complete           bool
	Truncated          bool
	HasVariableArity   bool
	AllAnswersHaveData bool
	UUIDSafeInView     bool
	NumSlots           int
	NumRecs            int

	baseUnixSec         int64
	nameSlab            string
	recs                []ShapeBucketRecMeta
	posUnsafe           []bool
	posPreferUUID       []bool
	posUnclearRefusable []bool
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

	// estBytes is the accounted heap footprint in bytes.
	estBytes int64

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

// RecRecordedAt reconstructs the recording timestamp (second precision) for recIdx.
func (idx *ShapeBucketIndex) RecRecordedAt(recIdx uint32) time.Time {
	if idx == nil || int(recIdx) >= len(idx.recs) {
		return time.Time{}
	}
	r := idx.recs[recIdx]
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

// PosIsDate reports whether slot position p carries pre-parsed dates.
func (idx *ShapeBucketIndex) PosIsDate(p int) bool {
	if idx == nil || p < 0 || p >= len(idx.posIsDate) {
		return false
	}
	return idx.posIsDate[p]
}
func shapeBucketViewShapeKey(db MockMemDb, cfg ShapeBucketConfig) string {
	var ws, we int64
	if db != nil {
		s, e := db.CurrentTestWindow()
		if !s.IsZero() {
			ws = s.UnixNano()
		}
		if !e.IsZero() {
			we = e.UnixNano()
		}
	}
	dynScope := DynamicScopeKeyOf(db)
	outsideView := OutsideTestView(db)
	var b strings.Builder
	b.Grow(len(cfg.Shape) + len(cfg.ViewTag) + len(dynScope) + 64)
	b.WriteString("sbi:v1\x00s=")
	b.WriteString(cfg.Shape)
	b.WriteString("\x00v=")
	b.WriteString(cfg.ViewTag)
	b.WriteString("\x00ds=")
	b.WriteString(dynScope)
	fmt.Fprintf(&b, "\x00ws=%d\x00we=%d\x00out=%v\x00w=%v\x00u=%v", ws, we, outsideView, cfg.IsWrite, cfg.UUIDUnsafeInView)
	return b.String()
}

// shapeBucketBuilder accumulates compact value-only structures during the
// singleflight leader pass and finalizes into an immutable *ShapeBucketIndex.
type shapeBucketBuilder struct {
	curPause         int
	sched            *models.WindowSchedule
	hasSched         bool
	isWrite          bool
	uuidUnsafeInView bool
	outsideView      bool
	baseUnix         int64
	hasBase          bool
	numSlots         int
	hasSlots         bool
	varArity         bool
	varArityCount    int
	allHasData       bool
	allEchoID        bool

	nameSlab      strings.Builder
	recs          []ShapeBucketRecMeta
	posUnsafe     []bool
	posPreferUUID []bool
	posIsDate     []bool
	posSawUUID    []bool
	posCaseSeen   []uint8 // 0=unseen, 1=case-sensitive, 2=case-insensitive, 3=mixed(unsafe)
	posHashes     [][]uint64
	posRecIdxs    [][]uint32

	datePosOrdinals []int
	dateSlots       [][]ShapeBucketParsedDate
	dateHasRaw      []bool
	undecidedRecs   []uint32

	accountedBytes int64
	totalBytes     int64
}

func newShapeBucketBuilder(db MockMemDb, isWrite, uuidUnsafeInView bool) *shapeBucketBuilder {
	curPause, sched, hasSched := CurrentPauseIndex(db)
	outsideView := OutsideTestView(db)
	if sv, ok := SequenceViewOf(db); ok && sv.Test != "" {
		outsideView = false
	}
	return &shapeBucketBuilder{
		curPause:         curPause,
		sched:            sched,
		hasSched:         hasSched,
		isWrite:          isWrite,
		uuidUnsafeInView: uuidUnsafeInView,
		outsideView:      outsideView,
		allHasData:       true,
		allEchoID:        true,
	}
}

func (b *shapeBucketBuilder) uuidSafeNow() bool {
	if b.uuidUnsafeInView {
		// Parser/3.13.23 answers new-UUID calls in this view (e.g. HTTP/1.1,
		// HTTP/2, Redis reads): index must never refuse on a UUID-only diff.
		return false
	}
	if !b.isWrite {
		// Reads where parser/3.13.23 refuses new UUIDs: SAFE in this view.
		return true
	}
	if b.outsideView {
		// Writes between tests: UUID is UNSAFE (uses present-pause cursor)
		// unless every recording in the cohort echoes the request ID.
		return b.allEchoID
	}
	// Writes with a test open: UUID is SAFE when answers carry data, UNSAFE
	// when answers are bare receipts.
	return b.allHasData
}

func (b *shapeBucketBuilder) add(m *models.Mock, ext ShapeBucketExtracted) {
	if m == nil {
		return
	}
	recIdx := uint32(len(b.recs))
	if !b.hasBase && !m.Spec.ReqTimestampMock.IsZero() {
		b.baseUnix = m.Spec.ReqTimestampMock.UTC().Unix()
		b.hasBase = true
	}
	var recDelta int32
	if !m.Spec.ReqTimestampMock.IsZero() {
		recDelta = clampInt32(m.Spec.ReqTimestampMock.UTC().Unix() - b.baseUnix)
	}
	pauseIdx := int16(-1)
	if b.hasSched && b.sched != nil {
		if rp, ok := RecordingPauseIndex(b.sched, m); ok && rp >= math.MinInt16 && rp <= math.MaxInt16 {
			pauseIdx = int16(rp)
		}
	}
	nameOff := uint32(b.nameSlab.Len())
	nameLen := len(m.Name)
	if nameLen > math.MaxUint16 {
		nameLen = math.MaxUint16
	}
	b.nameSlab.WriteString(m.Name[:nameLen])

	flags := ext.Flags
	if ext.AnswerHasData {
		flags |= ShapeBucketRecHasData
	} else {
		b.allHasData = false
	}
	if flags&ShapeBucketRecEchoesID == 0 {
		b.allEchoID = false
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
		return
	}
	nSlots := len(ext.Slots)
	if !b.hasSlots {
		b.hasSlots = true
		b.numSlots = nSlots
		b.posUnsafe = make([]bool, nSlots)
		b.posPreferUUID = make([]bool, nSlots)
		b.posIsDate = make([]bool, nSlots)
		b.posSawUUID = make([]bool, nSlots)
		b.posCaseSeen = make([]uint8, nSlots)
		b.posHashes = make([][]uint64, nSlots)
		b.posRecIdxs = make([][]uint32, nSlots)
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
		return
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
			b.posUnsafe[p] = true
			b.posPreferUUID[p] = false
			// Drop any earlier non-date hashes on this slot to reclaim RAM.
			if len(b.posHashes[p]) > 0 {
				b.totalBytes -= int64(len(b.posHashes[p])) * 12
				b.posHashes[p] = nil
				b.posRecIdxs[p] = nil
			}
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
			// A prior recording marked slot p as a date slot; parse this one too.
			pd := ParseShapeBucketDate(sl.Value, b.baseUnix)
			if pd.Kind == shapeDateKindRaw {
				b.dateHasRaw[ord] = true
			}
			setDateAt(ord, recIdx, pd)
			continue
		}
		if b.posUnsafe[p] && !b.posPreferUUID[p] {
			continue
		}
		if !sl.IsNullOrAbsent {
			mode := uint8(1)
			if sl.CaseInsensitive {
				mode = 2
			}
			b.posCaseSeen[p] |= mode
			if b.posCaseSeen[p] == 3 {
				// Mixed case-sensitivity across recordings on slot p: cannot
				// safely match earlier case-sensitive hashes, so downgrade to
				// posUnsafe to guarantee Condition (a) parity.
				b.posUnsafe[p] = true
				b.posPreferUUID[p] = false
				if len(b.posHashes[p]) > 0 {
					b.totalBytes -= int64(len(b.posHashes[p])) * 12
					b.posHashes[p] = nil
					b.posRecIdxs[p] = nil
				}
				continue
			}
		}
		safe, sawUUID := isShapeBucketSlotSafe(sl, b.uuidSafeNow())
		if sawUUID {
			b.posSawUUID[p] = true
		}
		if !safe {
			if sawUUID {
				// Downgraded ONLY because UUID is unsafe in this view (reads
				// OR writes): keep posUnsafe=true so unknown UUIDs open the
				// bucket without refusing, while retaining a sorted UUID hash
				// index so a RECORDED UUID always owns its recordings first.
				b.posUnsafe[p] = true
				b.posPreferUUID[p] = true
			} else {
				b.posUnsafe[p] = true
				b.posPreferUUID[p] = false
				if len(b.posHashes[p]) > 0 {
					b.totalBytes -= int64(len(b.posHashes[p])) * 12
					b.posHashes[p] = nil
					b.posRecIdxs[p] = nil
				}
				continue
			}
		}
		h, ok := CanonicalShapeBucketHash(sl)
		if !ok {
			b.posUnsafe[p] = true
			b.posPreferUUID[p] = false
			if len(b.posHashes[p]) > 0 {
				b.totalBytes -= int64(len(b.posHashes[p])) * 12
				b.posHashes[p] = nil
				b.posRecIdxs[p] = nil
			}
			continue
		}
		b.posHashes[p] = append(b.posHashes[p], h)
		b.posRecIdxs[p] = append(b.posRecIdxs[p], recIdx)
		b.totalBytes += 12
	}
}

func (b *shapeBucketBuilder) flushDeltaBytes() int64 {
	// Include space for sorted dateDayIndexes (8 B per recording per date slot).
	est := b.totalBytes + int64(len(b.dateSlots))*int64(len(b.recs))*8
	delta := est - b.accountedBytes
	if delta < minShapeScanItemBytes {
		delta = minShapeScanItemBytes
	}
	b.accountedBytes += delta
	return delta
}

func (b *shapeBucketBuilder) finalize(complete, truncated bool) *ShapeBucketIndex {
	// Never retain or sort multi-MiB build buffers for a truncated or
	// incomplete index (Condition d & e): release slices immediately so a
	// truncated marker holds zero heap.
	if !complete || truncated {
		b.nameSlab.Reset()
		b.recs = nil
		b.posHashes = nil
		b.posRecIdxs = nil
		b.dateSlots = nil
		b.undecidedRecs = nil
		return &ShapeBucketIndex{
			Complete:  false,
			Truncated: truncated,
		}
	}

	// Condition (b) + UUID view safety: retroactively downgrade any position
	// that saw a UUID/ID token when uuidSafeNow() became false mid-cohort,
	// keeping posPreferUUID=true so recorded UUIDs still own their recordings.
	uuidSafe := b.uuidSafeNow()
	if !uuidSafe {
		for p := 0; p < b.numSlots; p++ {
			if b.posSawUUID[p] && !b.posUnsafe[p] {
				b.posUnsafe[p] = true
				b.posPreferUUID[p] = true
			}
		}
	}

	posIndexes := make([]shapeBucketPosIndex, b.numSlots)
	var posCaseInsensitive []bool
	var posPreferUUID []bool
	var finalBytes int64
	nameSlab := b.nameSlab.String()
	finalBytes += int64(len(nameSlab))
	finalBytes += int64(len(b.recs)) * 24
	finalBytes += int64(len(b.undecidedRecs)) * 4

	for p := 0; p < b.numSlots; p++ {
		if (b.posUnsafe[p] && !b.posPreferUUID[p]) || len(b.posHashes[p]) == 0 {
			b.posHashes[p] = nil
			b.posRecIdxs[p] = nil
			continue
		}
		if b.posPreferUUID[p] {
			if posPreferUUID == nil {
				posPreferUUID = make([]bool, b.numSlots)
			}
			posPreferUUID[p] = true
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

	return &ShapeBucketIndex{
		Complete:           true,
		Truncated:          false,
		HasVariableArity:   b.varArity,
		AllAnswersHaveData: b.allHasData,
		UUIDSafeInView:     uuidSafe,
		NumSlots:           b.numSlots,
		NumRecs:            len(recs),
		baseUnixSec:        b.baseUnix,
		nameSlab:           nameSlab,
		recs:               recs,
		posUnsafe:          b.posUnsafe,
		posPreferUUID:      posPreferUUID,
		posIsDate:          b.posIsDate,
		posCaseInsensitive: posCaseInsensitive,
		posIndexes:         posIndexes,
		datePosOrdinals:    b.datePosOrdinals,
		dateSlots:          b.dateSlots,
		dateDayIndexes:     dateDayIndexes,
		dateHasRaw:         b.dateHasRaw,
		undecidedRecs:      clipUint32(b.undecidedRecs),
		estBytes:           finalBytes,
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

// GetOrBuildShapeBucketIndex builds (once per store snapshot + view + shape via
// RunSharedPreparedShapeScan) or returns the cached *ShapeBucketIndex.
//
// Guarantees:
//   - Zero changes to shape_scan_cache.go; inherits its 4 MiB bucket cap,
//     16 MiB store-wide cap, 4-leader cap, singleflight, restage invalidation,
//     and FIFO eviction automatically.
//   - Always sets UseStructuralOutsideRevision=true so AdmitWindowMock never
//     invalidates the warm bucket index.
//   - Zero pointer addresses and zero live values in the cache key.
//   - Truncated / over-limit indexes ALWAYS return Complete=false, Truncated=true
//     and never cause a false refusal.
func GetOrBuildShapeBucketIndex(ctx context.Context, db MockMemDb, cfg ShapeBucketConfig) (*ShapeBucketIndex, bool, error) {
	if db == nil || cfg.Kind == "" || cfg.Shape == "" || cfg.Stream == nil || cfg.Extract == nil {
		return &ShapeBucketIndex{Complete: false}, false, nil
	}
	lim := cfg.Limits
	lim.UseStructuralOutsideRevision = true

	subKind := shapeBucketSubKindBase + (cfg.SubKind % 55)
	key := ShapeScanKey{
		Kind:    cfg.Kind,
		SubKind: subKind,
		Shape:   shapeBucketViewShapeKey(db, cfg),
	}

	type bucketSummary struct {
		idx *ShapeBucketIndex
	}

	var (
		leaderBuilt   bool
		leaderBuilder *shapeBucketBuilder
		builtIdx      *ShapeBucketIndex
		finalized     bool
	)
	sentinelMock := &models.Mock{}

	streamFn := func(bctx context.Context, visit func(name string, load func() (*models.Mock, error)) bool) error {
		leaderBuilt = true
		if cfg.Stats != nil {
			cfg.Stats.Builds.Add(1)
		}
		leaderBuilder = newShapeBucketBuilder(db, cfg.IsWrite, cfg.UUIDUnsafeInView)
		batchCount := 0
		sawRawMocks := 0
		truncated := false

		emitChunk := func() bool {
			if truncated {
				return false
			}
			if !visit("", func() (*models.Mock, error) { return sentinelMock, nil }) {
				truncated = true
				return false
			}
			return true
		}

		streamErr := cfg.Stream(bctx, func(m *models.Mock) bool {
			if bctx != nil && bctx.Err() != nil {
				return false
			}
			if m == nil {
				return true
			}
			sawRawMocks++
			if cfg.IsHidden != nil && cfg.IsHidden(m) {
				return true
			}
			leaderBuilder.add(m, cfg.Extract(m))
			batchCount++
			if batchCount >= shapeBucketEmitBatchSize {
				batchCount = 0
				if !emitChunk() {
					return false
				}
			}
			return true
		})
		if streamErr != nil {
			return streamErr
		}
		if bctx != nil && bctx.Err() != nil {
			return bctx.Err()
		}
		if truncated {
			// Drop all mutable build buffers immediately; never publish or
			// retain a multi-MiB zombie index when over the byte limit.
			_ = leaderBuilder.finalize(false, true)
			builtIdx = nil
			finalized = true
			return nil
		}
		// Always emit one finalizing chunk when sawRawMocks > 0 (even when
		// len(recs) is a multiple of 256 or all raw mocks were hidden in this
		// view) so foldFn attaches the immutable *ShapeBucketIndex to summary
		// ONLY if the final byte delta fits inside MaxBytes. When sawRawMocks
		// == 0 (unloaded/empty store), emit nothing so RunSharedPreparedShapeScan
		// never caches "nothing found".
		if sawRawMocks > 0 {
			builtIdx = leaderBuilder.finalize(true, false)
			finalized = true
			if !emitChunk() {
				builtIdx = nil
			}
		}
		return nil
	}

	prepareFn := func(_ *models.Mock) (struct{}, int64, bool) {
		if leaderBuilder == nil {
			return struct{}{}, minShapeScanItemBytes, true
		}
		if finalized && builtIdx != nil {
			rem := builtIdx.estBytes - leaderBuilder.accountedBytes
			if rem < minShapeScanItemBytes {
				rem = minShapeScanItemBytes
			}
			leaderBuilder.accountedBytes += rem
			return struct{}{}, rem, true
		}
		return struct{}{}, leaderBuilder.flushDeltaBytes(), true
	}

	foldFn := func(summary *bucketSummary, _ struct{}, _ int64) {
		if builtIdx != nil {
			summary.idx = builtIdx
		}
	}

	res, fromCache, err := RunSharedPreparedShapeScan[struct{}, bucketSummary](
		ctx, db, key, lim, streamFn, prepareFn, foldFn,
	)
	if err != nil {
		return nil, false, err
	}
	if fromCache && !leaderBuilt && cfg.Stats != nil {
		cfg.Stats.CacheHits.Add(1)
	}
	// Build-then-publish immutability: NEVER mutate res.Summary.idx after
	// RunSharedPreparedShapeScan returns. Any truncated or incomplete result
	// returns a fresh zero-footprint marker so concurrent readers never race
	// on Complete/Truncated and a cut index is never treated as complete.
	if !res.Complete || res.Truncated {
		return &ShapeBucketIndex{Complete: false, Truncated: res.Truncated}, fromCache, nil
	}
	if res.Summary.idx == nil {
		return &ShapeBucketIndex{Complete: false}, fromCache, nil
	}
	return res.Summary.idx, fromCache, nil
}

// HydrateWindowMockByName loads ONLY the single recording targetName from the
// off-heap cohort keys using StreamWindowOffHeapCohortPartitioned's pre-decode
// deferName predicate (decoding 0 other recordings). Returns (nil, nil) when
// targetName is not found off-heap.
func HydrateWindowMockByName(db MockMemDb, kind models.Kind, keys []string, targetName string) (*models.Mock, error) {
	if db == nil || kind == "" || len(keys) == 0 || targetName == "" {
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
