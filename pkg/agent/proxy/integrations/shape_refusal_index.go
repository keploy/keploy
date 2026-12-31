package integrations

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	defaultShapeRefusalMaxRecordings   = 65536
	defaultShapeRefusalMaxUndecided    = 256
	defaultShapeRefusalCandidateCap    = 64
	defaultShapeRefusalMaxKeys         = 131072
	defaultShapeRefusalMaxMarkedFields = 256
	defaultShapeRefusalMaxBytes        = int64(8 << 20)
	defaultShapeRefusalHalf2MaxBytes   = int64(2 << 20)
	shapeRefusalScanSubKind            = uint8(251)
	maxStandinSampleKeepBytes          = int64(64 << 10)
	maxStandinSampleRawBytes           = int64(4 << 20)
)

var errShapeRefusalExtractPanicked = errors.New("shape refusal extract panicked")

// ShapeRefusalOutcome is the O(1) verdict of querying a finished ShapeRefusalIndex.
type ShapeRefusalOutcome uint8

const (
	// ShapeRefusalUndecided means the index cannot prove refusal (incomplete,
	// TooMany cap, marked/wildcard field, bare-receipt write, undecided
	// recordings present, or bucket overflow); caller falls through to normal
	// matching.
	ShapeRefusalUndecided ShapeRefusalOutcome = iota
	// ShapeRefusalDefinitelyNone means zero recordings of this shape can serve
	// the live call's deciding values; caller may refuse immediately with 0
	// recording loads.
	ShapeRefusalDefinitelyNone
	// ShapeRefusalHasCandidates means specific recorded mock names matched the
	// live deciding keys (bounded by CandidateCap).
	ShapeRefusalHasCandidates
)

// ShapeRefusalBuildStatus records why a finished ShapeRefusalIndex is complete
// or capped. Cap/overflow is always ShapeRefusalBuildTooMany with Err == nil,
// never context.Canceled.
type ShapeRefusalBuildStatus uint8

const (
	ShapeRefusalBuildComplete ShapeRefusalBuildStatus = iota
	ShapeRefusalBuildTooMany
	ShapeRefusalBuildIncomplete
)

// ShapeRefusalKey is one (field, value) deciding pair on a recording or live call.
// Set Who=true for a WHO identity place (named in keployPIIFields or a known
// WHO field): when the index is complete, has zero undecided recordings, and
// the field is not marked/incomplete, a live Who value absent from the
// recorded set returns ShapeRefusalDefinitelyNone (REFUSE) at once even when
// BareReceipt is true and even when app-made IDs beside it differ.
type ShapeRefusalKey struct {
	Field string
	Value string
	Who   bool
}

// ShapeRefusalStandinKind pairs a normalized PII-masked stand-in place with
// its recorder-declared PII kind from keployPIIFields (e.g. "body.email" -> "email").
type ShapeRefusalStandinKind struct {
	Field string
	Kind  string
}

// ShapeRefusalRecordingFacts holds the deciding facts of ONE recording,
// computed once during the single index pass and kept in compact form.
type ShapeRefusalRecordingFacts struct {
	Name                string
	Skip                bool
	Undecided           bool
	BareReceipt         bool
	EarlierTest         bool
	Keys                []ShapeRefusalKey
	MarkedFields        []string
	RecorderPIIFields   []string
	MaskedStandinFields []string
	MaskedStandinKinds  []ShapeRefusalStandinKind
	StandinMockKind     models.Kind
	StandinPIIStamp     string
	StandinPIIFields    string
	StandinSampleMock   *models.Mock
	Flags               uint32
}

// ShapeRefusalSummary holds whole-set facts computed ONCE per set and shape
// during LoadOrBuildShapeRefusalIndex (places only, zero bodies retained).
type ShapeRefusalSummary struct {
	Complete        bool
	TotalRecordings int
	UndecidedCount  int
	HasBareReceipt  bool
	HasWhoPlace     bool
	AllWhoDistinct  bool
	HasEarlierTest  bool
}

// ShapeRefusalNarrowResult returns the COMPLETE list of places (mock names) of
// THIS live WHO value's own recordings only, or ShapeRefusalUndecided (UNKNOWN)
// so the parser runs its normal decision. NarrowByWho NEVER returns
// ShapeRefusalDefinitelyNone (only Half 1 Query refuses).
type ShapeRefusalNarrowResult struct {
	Outcome           ShapeRefusalOutcome
	CandidateNames    []string
	UndecidedNames    []string
	SeenInEarlierTest bool
	Summary           ShapeRefusalSummary
	Checks            int
}

// ShapeRefusalConfig configures one singleflight, staging-scoped build of a
// finished ShapeRefusalIndex on rootDb.
type ShapeRefusalConfig struct {
	Kind          models.Kind
	Shape         string // non-empty canonical shape key; empty => never stored in shared cache
	MaxRecordings int    // default 65536; exceeding => Status=ShapeRefusalBuildTooMany, Err=nil
	MaxUndecided  int    // default 256; exceeding => Status=ShapeRefusalBuildTooMany, Err=nil
	CandidateCap  int    // default 64; bucket > CandidateCap marks bucket overflow (fail-closed Undecided)
	Stream        func(ctx context.Context, visit func(m *models.Mock) bool) error
	Extract       func(m *models.Mock) ShapeRefusalRecordingFacts
}

// ShapeRefusalResult is the ONE finished, immutable build result shared by the
// leader and every waiting caller.
type ShapeRefusalResult struct {
	Index  *ShapeRefusalIndex
	Status ShapeRefusalBuildStatus
	Err    error
}

// ShapeRefusalQueryResult is the O(len(liveKeys)) map-lookup answer for one
// live call without touching or walking any recording.
type ShapeRefusalQueryResult struct {
	Outcome        ShapeRefusalOutcome
	CandidateNames []string
	UndecidedNames []string
	HitBareReceipt bool
	Checks         int
}

type shapeRefusalBucket struct {
	first     uint32
	overflow  bool
	hasWho    bool
	hasNonWho bool
	extra     []uint32
}

func (b shapeRefusalBucket) allIdxs(scratch *[1]uint32) []uint32 {
	if len(b.extra) == 0 {
		scratch[0] = b.first
		return scratch[:]
	}
	out := make([]uint32, 1+len(b.extra))
	out[0] = b.first
	copy(out[1:], b.extra)
	return out
}

type standinResolvedSample struct {
	gen        uint64
	sampleMock *models.Mock
}

// ShapeRefusalIndex holds the immutable, compact per-shape deciding facts built
// in a single pass over the shape's recordings.
type ShapeRefusalIndex struct {
	status               ShapeRefusalBuildStatus
	candidateCap         int
	nameSlab             string
	nameOff              []uint32
	keyBuckets           map[[16]byte]shapeRefusalBucket
	markedFields         map[string]struct{}
	recorderPIIFields    map[string]struct{}
	recorderPIIFieldsRaw string
	maskedStandinFields  map[string]struct{}
	standinKindByField   map[string]string
	standinPIIPrefix     string
	standinPIIFields     string
	standinPIIMixed      bool
	standinSampleName    string
	standinSampleMock    *models.Mock
	standinReservedBytes int64
	standinResolveMu     sync.Mutex
	standinResolved      atomic.Pointer[standinResolvedSample]
	hasWildcardMark      bool
	hasBareReceipt       bool
	hasUnnamedRec        bool
	hasUnnamedUndecided  bool
	hasDuplicateName     bool
	hasListOrWildcardWho bool
	undecidedCount       int
	undecidedNames       []string
	flagsByName          map[string]uint32
	hasWhoPlace          bool
	allWhoDistinct       bool
	recsWithWhoCount     int
	whoFieldRecCount     map[string]int
	whoFieldMultiVal     map[string]struct{}
	hasEarlierTest       bool
	earlierTestKeys      map[[16]byte]struct{}
	half2Capped          bool
	half2EarlierCapped   bool
	summary              ShapeRefusalSummary
}

// Status reports whether the index build completed, hit a cap (TooMany), or
// ended incomplete.
func (idx *ShapeRefusalIndex) Status() ShapeRefusalBuildStatus {
	if idx == nil {
		return ShapeRefusalBuildIncomplete
	}
	return idx.status
}

// NumRecordings returns the number of non-skipped, non-undecided recordings
// indexed in this shape.
func (idx *ShapeRefusalIndex) NumRecordings() int {
	if idx == nil || len(idx.nameOff) <= 1 {
		return 0
	}
	return len(idx.nameOff) - 1
}

// HasBareReceipt reports whether any recording in this shape was classified as
// a bare-receipt write.
func (idx *ShapeRefusalIndex) HasBareReceipt() bool {
	return idx != nil && idx.hasBareReceipt
}

// Summary returns the whole-set facts computed ONCE during index build.
// TotalRecordings counts all non-skipped recordings (indexed + undecided).
func (idx *ShapeRefusalIndex) Summary() ShapeRefusalSummary {
	if idx == nil {
		return ShapeRefusalSummary{}
	}
	return idx.summary
}

// HasRecordedKey reports in O(1) whether the exact (field, value) pair was
// indexed in this shape.
func (idx *ShapeRefusalIndex) HasRecordedKey(field, value string) bool {
	if idx == nil || idx.status != ShapeRefusalBuildComplete || len(idx.keyBuckets) == 0 {
		return false
	}
	nf := normalizeShapeRefusalField(field)
	if nf == "" || value == "" {
		return false
	}
	_, exists := idx.keyBuckets[hashShapeRefusalKey(nf, value)]
	return exists
}

// HasRecorderPIIField reports whether the recorder marked field as personal
// data in keployPIIFields on at least one recording of this shape.
func (idx *ShapeRefusalIndex) HasRecorderPIIField(field string) bool {
	if idx == nil || len(idx.recorderPIIFields) == 0 {
		return false
	}
	nf := normalizeShapeRefusalField(field)
	if nf == "" {
		return false
	}
	if shapeRefusalFieldMatchesSet(nf, idx.recorderPIIFields) {
		return true
	}
	if stripped := stripLeadingRootArray(nf); stripped != nf {
		return shapeRefusalFieldMatchesSet(stripped, idx.recorderPIIFields)
	}
	return false
}

// RecorderPIIFieldsRaw returns the sorted comma-separated normalized
// keployPIIFields places collected once during index build (zero per-call
// allocation).
func (idx *ShapeRefusalIndex) RecorderPIIFieldsRaw() string {
	if idx == nil {
		return ""
	}
	return idx.recorderPIIFieldsRaw
}

// HasMaskedStandinField reports whether field holds a PII-masked stand-in value
// on at least one recording of this shape.
func (idx *ShapeRefusalIndex) HasMaskedStandinField(field string) bool {
	if idx == nil || len(idx.maskedStandinFields) == 0 {
		return false
	}
	nf := normalizeShapeRefusalField(field)
	if nf == "" {
		return false
	}
	if shapeRefusalFieldMatchesSet(nf, idx.maskedStandinFields) {
		return true
	}
	if stripped := stripLeadingRootArray(nf); stripped != nf {
		return shapeRefusalFieldMatchesSet(stripped, idx.maskedStandinFields)
	}
	return false
}

// StandinMetaMock returns the representative *models.Mock for this shape when
// all indexed recordings uniformly carry PII-masked stand-ins with matching
// stamp version prefix and keployPIIFields, or nil if no masked stand-ins
// exist or the shape mixes clear/masked recordings or differing keployPIIFields.
func (idx *ShapeRefusalIndex) StandinMetaMock() *models.Mock {
	if idx == nil || idx.standinPIIMixed || idx.standinSampleName == "" {
		return nil
	}
	return idx.standinSampleMock
}

// StandinSampleName returns the name of the representative PII-masked stand-in
// recording for this shape when all indexed recordings uniformly carry
// PII-masked stand-ins with matching stamp version prefix and keployPIIFields,
// or "" if no masked stand-ins exist or the shape is mixed.
func (idx *ShapeRefusalIndex) StandinSampleName() string {
	if idx == nil || idx.standinPIIMixed {
		return ""
	}
	return idx.standinSampleName
}

// RemaskStandinValue deterministically re-masks liveVal at a PII-masked
// stand-in place using the process-wide registered remasker and a single real
// hydrated representative *models.Mock for this shape (loaded at most once per
// (shape, remaskerGen) under singleflight). Returns ("", false) when no
// remasker is registered, the shape mixes clear/masked recordings or
// keployPIIFields/stamp versions, or the replay key fails HMAC verification.
func (idx *ShapeRefusalIndex) RemaskStandinValue(
	ctx context.Context,
	field, liveVal string,
	loadByName func(context.Context, string) (*models.Mock, bool, error),
) (string, bool) {
	if idx == nil || idx.standinPIIMixed || idx.standinSampleName == "" || liveVal == "" {
		return "", false
	}
	if !mocknoise.HasRegisteredRemasker() {
		return "", false
	}
	gen := mocknoise.RegisteredRemaskerGen()
	kind := idx.StandinKind(field)
	if snap := idx.standinResolved.Load(); snap != nil && snap.gen == gen {
		if snap.sampleMock == nil {
			return "", false
		}
		return mocknoise.RemaskRegisteredValue(snap.sampleMock, field, kind, liveVal)
	}
	if ctx != nil && ctx.Err() != nil {
		return "", false
	}

	idx.standinResolveMu.Lock()
	defer idx.standinResolveMu.Unlock()
	if snap := idx.standinResolved.Load(); snap != nil && snap.gen == gen {
		if snap.sampleMock == nil {
			return "", false
		}
		return mocknoise.RemaskRegisteredValue(snap.sampleMock, field, kind, liveVal)
	}
	if ctx != nil && ctx.Err() != nil || !mocknoise.HasRegisteredRemasker() {
		return "", false
	}
	// Fast path for non-spilled / in-memory shapes where StreamShape already
	// supplied a complete mock: try it first (0 LoadByName calls).
	if idx.standinSampleMock != nil {
		if masked, ok := mocknoise.RemaskRegisteredValue(idx.standinSampleMock, field, kind, liveVal); ok {
			if mocknoise.RegisteredRemaskerGen() == gen {
				idx.standinResolved.Store(&standinResolvedSample{
					gen:        gen,
					sampleMock: idx.standinSampleMock,
				})
			}
			return masked, true
		}
	}
	if loadByName == nil {
		return "", false
	}
	hydrated, found, err := loadByName(ctx, idx.standinSampleName)
	if err != nil || (ctx != nil && ctx.Err() != nil) {
		// Never cache a transient load or context cancellation error.
		return "", false
	}
	if !found || hydrated == nil || hydrated.StoredSize() > maxStandinSampleRawBytes || standinSampleRawBytes(hydrated) > maxStandinSampleRawBytes {
		if mocknoise.RegisteredRemaskerGen() == gen {
			idx.standinResolved.Store(&standinResolvedSample{gen: gen, sampleMock: nil})
		}
		return "", false
	}
	// Retain hydrated in idx.standinResolved ONLY when its real Go-heap
	// footprint fits inside the byte budget already charged to shapeScanStore.
	// Larger mocks still serve this remask call and are released immediately.
	if standinSampleRealBytes(hydrated) <= idx.standinReservedBytes {
		if mocknoise.RegisteredRemaskerGen() == gen {
			idx.standinResolved.Store(&standinResolvedSample{
				gen:        gen,
				sampleMock: hydrated,
			})
		}
	}
	return mocknoise.RemaskRegisteredValue(hydrated, field, kind, liveVal)
}

type standinByteCounter int64

func (c *standinByteCounter) Write(p []byte) (int, error) {
	*c += standinByteCounter(len(p))
	return len(p), nil
}

func standinSampleRawBytes(m *models.Mock) int64 {
	if m == nil {
		return 0
	}
	if sz := m.StoredSize(); sz > 0 {
		return sz
	}
	// Unknown StoredSize (in-memory mock): fast-path check with ApproxMockBytes
	// to avoid serializing huge HTTP/gRPC/Generic bodies, then measure real
	// serialized length via a zero-buffer counting writer for all fields.
	if est := ApproxMockBytes(m); est > (maxStandinSampleRawBytes*9)/2 {
		return (est * 2) / 9
	}
	var cnt standinByteCounter
	if err := json.NewEncoder(&cnt).Encode(m); err == nil && int64(cnt) > 0 {
		return int64(cnt)
	}
	return (ApproxMockBytes(m) * 2) / 9
}

func standinSampleRealBytes(m *models.Mock) int64 {
	if m == nil {
		return 0
	}
	est := ApproxMockBytes(m)
	if m.StoredSize() > 0 {
		return est
	}
	raw := standinSampleRawBytes(m)
	if realEst := (raw * 9) / 2; realEst > est {
		est = realEst
	}
	if est < approxMockMinHeapBytes {
		return approxMockMinHeapBytes
	}
	return est
}

func standinPIIVersionPrefix(stamp string) (string, bool) {
	s := strings.TrimSpace(stamp)
	if s == "" || strings.EqualFold(s, mocknoise.PIIBlankedStamp) {
		return "", false
	}
	prefix, rest, ok := strings.Cut(s, ":")
	if !ok || prefix == "" || rest == "" {
		return "", false
	}
	return prefix, true
}

// StandinKind returns the recorder-declared PII kind for field when uniform
// across the shape's masked stand-in recordings (or "" if unknown/mixed).
func (idx *ShapeRefusalIndex) StandinKind(field string) string {
	if idx == nil || len(idx.standinKindByField) == 0 {
		return ""
	}
	nf := normalizeShapeRefusalField(field)
	if nf == "" {
		return ""
	}
	if k, ok := idx.standinKindByField[nf]; ok {
		return k
	}
	if stripped := stripLeadingRootArray(nf); stripped != nf {
		if k, ok := idx.standinKindByField[stripped]; ok {
			return k
		}
	}
	return ""
}

func (idx *ShapeRefusalIndex) computeSummary() ShapeRefusalSummary {
	if idx == nil {
		return ShapeRefusalSummary{}
	}
	complete := idx.status == ShapeRefusalBuildComplete
	indexed := idx.NumRecordings()
	allWhoDistinct := complete &&
		indexed > 0 &&
		idx.hasWhoPlace &&
		idx.allWhoDistinct &&
		!idx.half2Capped &&
		!idx.hasAnyUndecided() &&
		!idx.hasUnnamedRec &&
		!idx.hasDuplicateName &&
		!idx.hasWildcardMark &&
		!idx.hasListOrWildcardWho &&
		len(idx.whoFieldMultiVal) == 0 &&
		idx.recsWithWhoCount == indexed
	if allWhoDistinct && len(idx.markedFields) > 0 {
		for wf := range idx.whoFieldRecCount {
			if shapeRefusalFieldMatchesSet(wf, idx.markedFields) {
				allWhoDistinct = false
				break
			}
		}
	}
	return ShapeRefusalSummary{
		Complete:        complete,
		TotalRecordings: indexed + idx.undecidedCount,
		UndecidedCount:  idx.undecidedCount,
		HasBareReceipt:  idx.hasBareReceipt,
		HasWhoPlace:     idx.hasWhoPlace,
		AllWhoDistinct:  allWhoDistinct,
		HasEarlierTest:  idx.hasEarlierTest,
	}
}

// UndecidedNames returns a copy of the <= MaxUndecided recording names that
// could not be indexed by deciding keys alone.
func (idx *ShapeRefusalIndex) UndecidedNames() []string {
	if idx == nil || len(idx.undecidedNames) == 0 {
		return nil
	}
	out := make([]string, len(idx.undecidedNames))
	copy(out, idx.undecidedNames)
	return out
}

// RecordingFlags returns the parser-defined per-recording flags recorded once
// for name during the single index pass.
func (idx *ShapeRefusalIndex) RecordingFlags(name string) (uint32, bool) {
	if idx == nil || name == "" || len(idx.flagsByName) == 0 {
		return 0, false
	}
	f, ok := idx.flagsByName[name]
	return f, ok
}

// HasKey reports in O(1) whether any indexed recording carried k.
func (idx *ShapeRefusalIndex) HasKey(k ShapeRefusalKey) bool {
	if idx == nil || idx.status != ShapeRefusalBuildComplete || len(idx.keyBuckets) == 0 {
		return false
	}
	field := normalizeShapeRefusalField(k.Field)
	if field == "" || k.Value == "" {
		return false
	}
	_, ok := idx.keyBuckets[hashShapeRefusalKey(field, k.Value)]
	return ok
}

// IsFieldMarked reports whether field (or any dotted prefix of it, or "*") was
// noise-marked or PII-masked on any recording of this shape.
func (idx *ShapeRefusalIndex) IsFieldMarked(field string) bool {
	if idx == nil {
		return false
	}
	if idx.hasWildcardMark {
		return true
	}
	return shapeRefusalFieldMatchesSet(normalizeShapeRefusalField(field), idx.markedFields)
}

func (idx *ShapeRefusalIndex) recName(rIdx uint32) string {
	i := int(rIdx)
	if idx == nil || i < 0 || i+1 >= len(idx.nameOff) {
		return ""
	}
	return idx.nameSlab[idx.nameOff[i]:idx.nameOff[i+1]]
}

func (idx *ShapeRefusalIndex) hasAnyUndecided() bool {
	return idx != nil && (idx.hasUnnamedUndecided || len(idx.undecidedNames) > 0)
}

// Query performs O(len(liveKeys)) map lookups against the finished index
// without touching or walking any recording.
func (idx *ShapeRefusalIndex) Query(
	liveKeys []ShapeRefusalKey,
	requireAllPresent bool,
	extraMarkedFields map[string]struct{},
) ShapeRefusalQueryResult {
	if idx == nil || idx.status != ShapeRefusalBuildComplete || len(liveKeys) == 0 {
		return ShapeRefusalQueryResult{
			Outcome:        ShapeRefusalUndecided,
			UndecidedNames: idx.UndecidedNames(),
			HitBareReceipt: idx.HasBareReceipt(),
		}
	}
	var extraNorm map[string]struct{}
	if len(extraMarkedFields) > 0 {
		extraNorm = make(map[string]struct{}, len(extraMarkedFields))
		for k := range extraMarkedFields {
			nk := normalizeShapeRefusalField(k)
			if nk == "*" {
				return ShapeRefusalQueryResult{
					Outcome:        ShapeRefusalUndecided,
					UndecidedNames: idx.UndecidedNames(),
					HitBareReceipt: idx.hasBareReceipt,
				}
			}
			if nk != "" {
				extraNorm[nk] = struct{}{}
			}
		}
	}
	if idx.hasWildcardMark {
		return ShapeRefusalQueryResult{
			Outcome:        ShapeRefusalUndecided,
			UndecidedNames: idx.UndecidedNames(),
			HitBareReceipt: idx.hasBareReceipt,
		}
	}

	checks := 0
	// Pass 1 (WHO values): a live WHO value that was never recorded in this
	// complete shape refuses AT ONCE, even on bare-receipt shapes and even when
	// app-made IDs stand beside it and differ. Never refuses when the WHO field
	// is marked/incomplete or when any undecided recording exists.
	for _, lk := range liveKeys {
		if !lk.Who {
			continue
		}
		field := normalizeShapeRefusalField(lk.Field)
		if field == "" || lk.Value == "" {
			continue
		}
		if shapeRefusalFieldMatchesSet(field, idx.markedFields) || shapeRefusalFieldMatchesSet(field, extraNorm) {
			continue
		}
		checks++
		if _, exists := idx.keyBuckets[hashShapeRefusalKey(field, lk.Value)]; !exists {
			if !idx.hasAnyUndecided() {
				return ShapeRefusalQueryResult{
					Outcome: ShapeRefusalDefinitelyNone,
					Checks:  checks,
				}
			}
			return ShapeRefusalQueryResult{
				Outcome:        ShapeRefusalUndecided,
				UndecidedNames: idx.UndecidedNames(),
				HitBareReceipt: idx.hasBareReceipt,
				Checks:         checks,
			}
		}
	}

	var (
		anyChecked  bool
		anyOverflow bool
		anyHit      bool
		sawMarked   bool
		curSet      []uint32
		unionSeen   map[uint32]struct{}
	)
	for _, lk := range liveKeys {
		field := normalizeShapeRefusalField(lk.Field)
		if field == "" || lk.Value == "" {
			continue
		}
		if shapeRefusalFieldMatchesSet(field, idx.markedFields) || shapeRefusalFieldMatchesSet(field, extraNorm) {
			sawMarked = true
			continue
		}
		anyChecked = true
		checks++
		b, exists := idx.keyBuckets[hashShapeRefusalKey(field, lk.Value)]
		if requireAllPresent {
			if !exists {
				if !idx.hasBareReceipt && !idx.hasAnyUndecided() {
					return ShapeRefusalQueryResult{
						Outcome: ShapeRefusalDefinitelyNone,
						Checks:  checks,
					}
				}
				return ShapeRefusalQueryResult{
					Outcome:        ShapeRefusalUndecided,
					UndecidedNames: idx.UndecidedNames(),
					HitBareReceipt: idx.hasBareReceipt,
					Checks:         checks,
				}
			}
			anyHit = true
			if b.overflow {
				anyOverflow = true
				continue
			}
			var scratch [1]uint32
			bIdxs := b.allIdxs(&scratch)
			if curSet == nil && !anyOverflow {
				curSet = append([]uint32(nil), bIdxs...)
			} else if len(curSet) > 0 {
				curSet = intersectSortedRefusalUint32(curSet, bIdxs)
			}
		} else {
			if !exists {
				continue
			}
			anyHit = true
			if b.overflow {
				anyOverflow = true
				continue
			}
			if !anyOverflow {
				var scratch [1]uint32
				bIdxs := b.allIdxs(&scratch)
				if unionSeen == nil {
					unionSeen = make(map[uint32]struct{}, len(bIdxs))
				}
				for _, ri := range bIdxs {
					if _, dup := unionSeen[ri]; dup {
						continue
					}
					unionSeen[ri] = struct{}{}
					curSet = append(curSet, ri)
					if len(curSet) > idx.candidateCap {
						anyOverflow = true
						curSet = nil
						break
					}
				}
			}
		}
	}

	if !requireAllPresent && sawMarked {
		return ShapeRefusalQueryResult{
			Outcome:        ShapeRefusalUndecided,
			UndecidedNames: idx.UndecidedNames(),
			HitBareReceipt: idx.hasBareReceipt,
			Checks:         checks,
		}
	}
	if !anyChecked {
		return ShapeRefusalQueryResult{
			Outcome:        ShapeRefusalUndecided,
			UndecidedNames: idx.UndecidedNames(),
			HitBareReceipt: idx.hasBareReceipt,
			Checks:         checks,
		}
	}
	if !anyHit || (requireAllPresent && !anyOverflow && len(curSet) == 0) {
		if !idx.hasBareReceipt && !idx.hasAnyUndecided() {
			return ShapeRefusalQueryResult{
				Outcome: ShapeRefusalDefinitelyNone,
				Checks:  checks,
			}
		}
		return ShapeRefusalQueryResult{
			Outcome:        ShapeRefusalUndecided,
			UndecidedNames: idx.UndecidedNames(),
			HitBareReceipt: idx.hasBareReceipt,
			Checks:         checks,
		}
	}
	if !anyOverflow && len(curSet) > 0 && len(curSet) <= idx.candidateCap && !idx.hasBareReceipt && !idx.hasAnyUndecided() {
		if !requireAllPresent && len(curSet) > 1 {
			sort.Slice(curSet, func(i, j int) bool { return curSet[i] < curSet[j] })
		}
		names := make([]string, 0, len(curSet))
		var seenOut map[string]struct{}
		if idx.hasDuplicateName && len(curSet) > 1 {
			seenOut = make(map[string]struct{}, len(curSet))
		}
		for _, ri := range curSet {
			if nm := idx.recName(ri); nm != "" {
				if seenOut != nil {
					if _, dup := seenOut[nm]; dup {
						continue
					}
					seenOut[nm] = struct{}{}
				}
				names = append(names, nm)
			}
		}
		if len(names) > 0 {
			return ShapeRefusalQueryResult{
				Outcome:        ShapeRefusalHasCandidates,
				CandidateNames: names,
				Checks:         checks,
			}
		}
	}
	return ShapeRefusalQueryResult{
		Outcome:        ShapeRefusalUndecided,
		UndecidedNames: idx.UndecidedNames(),
		HitBareReceipt: idx.hasBareReceipt,
		Checks:         checks,
	}
}

// NarrowByWho maps a live call's WHO key(s) to the COMPLETE list of places
// (mock names) of ONLY that customer's recordings in O(len(liveWhoKeys)) with
// zero body loads, plus SeenInEarlierTest and the once-per-set Summary.
//
// NarrowByWho NEVER returns ShapeRefusalDefinitelyNone ("none"): only Half 1
// Query refuses. Whenever the narrowed list cannot be proven complete (absent
// WHO value, incomplete/capped build, any unnamed or undecided recording,
// missing or marked WHO place, list or wildcard path, collision, or bucket
// overflow), NarrowByWho returns ShapeRefusalUndecided (UNKNOWN) so the parser
// runs its normal path.
func (idx *ShapeRefusalIndex) NarrowByWho(
	liveWhoKeys []ShapeRefusalKey,
	extraMarkedFields map[string]struct{},
) ShapeRefusalNarrowResult {
	sum := idx.Summary()
	if idx == nil || !sum.Complete || len(liveWhoKeys) == 0 {
		return ShapeRefusalNarrowResult{
			Outcome:        ShapeRefusalUndecided,
			UndecidedNames: idx.UndecidedNames(),
			Summary:        sum,
		}
	}

	// Compute SeenInEarlierTest across all live WHO keys up front so it is
	// independent of key order and early UNKNOWN exits.
	seenEarlier := false
	if idx.earlierTestKeys != nil {
		for _, lk := range liveWhoKeys {
			if !lk.Who || lk.Value == "" {
				continue
			}
			field := normalizeShapeRefusalField(lk.Field)
			if field == "" {
				continue
			}
			if _, ok := idx.earlierTestKeys[hashShapeRefusalKey(field, lk.Value)]; ok {
				seenEarlier = true
				break
			}
		}
	}

	indexed := idx.NumRecordings()
	if !sum.HasWhoPlace || indexed == 0 || idx.half2Capped || idx.half2EarlierCapped || idx.hasAnyUndecided() || idx.hasUnnamedRec || idx.hasDuplicateName || idx.hasWildcardMark {
		return ShapeRefusalNarrowResult{
			Outcome:           ShapeRefusalUndecided,
			UndecidedNames:    idx.UndecidedNames(),
			SeenInEarlierTest: seenEarlier,
			Summary:           sum,
		}
	}
	var extraNorm map[string]struct{}
	if len(extraMarkedFields) > 0 {
		extraNorm = make(map[string]struct{}, len(extraMarkedFields))
		for k := range extraMarkedFields {
			nk := normalizeShapeRefusalField(k)
			if nk == "*" {
				return ShapeRefusalNarrowResult{
					Outcome:           ShapeRefusalUndecided,
					SeenInEarlierTest: seenEarlier,
					Summary:           sum,
				}
			}
			if nk != "" {
				extraNorm[nk] = struct{}{}
			}
		}
	}

	var (
		checks         int
		curSet         []uint32
		seenLiveFields map[string]struct{}
	)
	if len(liveWhoKeys) > 1 {
		seenLiveFields = make(map[string]struct{}, len(liveWhoKeys))
	}
	for _, lk := range liveWhoKeys {
		if !lk.Who {
			return ShapeRefusalNarrowResult{
				Outcome:           ShapeRefusalUndecided,
				SeenInEarlierTest: seenEarlier,
				Summary:           sum,
				Checks:            checks,
			}
		}
		field := normalizeShapeRefusalField(lk.Field)
		if field == "" || lk.Value == "" || isShapeRefusalListOrWildcardPath(field) {
			return ShapeRefusalNarrowResult{
				Outcome:           ShapeRefusalUndecided,
				SeenInEarlierTest: seenEarlier,
				Summary:           sum,
				Checks:            checks,
			}
		}
		if shapeRefusalFieldMatchesSet(field, idx.markedFields) || shapeRefusalFieldMatchesSet(field, extraNorm) {
			return ShapeRefusalNarrowResult{
				Outcome:           ShapeRefusalUndecided,
				SeenInEarlierTest: seenEarlier,
				Summary:           sum,
				Checks:            checks,
			}
		}
		if idx.whoFieldRecCount[field] != indexed {
			return ShapeRefusalNarrowResult{
				Outcome:           ShapeRefusalUndecided,
				SeenInEarlierTest: seenEarlier,
				Summary:           sum,
				Checks:            checks,
			}
		}
		if _, multi := idx.whoFieldMultiVal[field]; multi {
			return ShapeRefusalNarrowResult{
				Outcome:           ShapeRefusalUndecided,
				SeenInEarlierTest: seenEarlier,
				Summary:           sum,
				Checks:            checks,
			}
		}
		if seenLiveFields != nil {
			if _, dup := seenLiveFields[field]; dup {
				return ShapeRefusalNarrowResult{
					Outcome:           ShapeRefusalUndecided,
					SeenInEarlierTest: seenEarlier,
					Summary:           sum,
					Checks:            checks,
				}
			}
			seenLiveFields[field] = struct{}{}
		}
		checks++
		b, exists := idx.keyBuckets[hashShapeRefusalKey(field, lk.Value)]
		if !exists || b.overflow || !b.hasWho || b.hasNonWho {
			return ShapeRefusalNarrowResult{
				Outcome:           ShapeRefusalUndecided,
				SeenInEarlierTest: seenEarlier,
				Summary:           sum,
				Checks:            checks,
			}
		}
		var scratch [1]uint32
		bIdxs := b.allIdxs(&scratch)
		if curSet == nil {
			curSet = append([]uint32(nil), bIdxs...)
		} else if len(curSet) > 0 {
			curSet = intersectSortedRefusalUint32(curSet, bIdxs)
		}
	}
	if len(curSet) == 0 || len(curSet) > idx.candidateCap {
		return ShapeRefusalNarrowResult{
			Outcome:           ShapeRefusalUndecided,
			SeenInEarlierTest: seenEarlier,
			Summary:           sum,
			Checks:            checks,
		}
	}
	names := make([]string, 0, len(curSet))
	for _, ri := range curSet {
		name := idx.recName(ri)
		if name == "" {
			return ShapeRefusalNarrowResult{
				Outcome:           ShapeRefusalUndecided,
				SeenInEarlierTest: seenEarlier,
				Summary:           sum,
				Checks:            checks,
			}
		}
		names = append(names, name)
	}
	return ShapeRefusalNarrowResult{
		Outcome:           ShapeRefusalHasCandidates,
		CandidateNames:    names,
		SeenInEarlierTest: seenEarlier,
		Summary:           sum,
		Checks:            checks,
	}
}

func isShapeRefusalListOrWildcardPath(normField string) bool {
	if normField == "" {
		return true
	}
	if strings.ContainsAny(normField, "*[]") {
		return true
	}
	start := 0
	for i := 0; i <= len(normField); i++ {
		if i < len(normField) && normField[i] != '.' {
			continue
		}
		if i > start {
			allDigits := true
			for j := start; j < i; j++ {
				if normField[j] < '0' || normField[j] > '9' {
					allDigits = false
					break
				}
			}
			if allDigits {
				return true
			}
		}
		start = i + 1
	}
	return false
}

func normalizeShapeRefusalField(field string) string {
	f := strings.ToLower(strings.TrimSpace(field))
	if f == "" {
		return ""
	}
	if f == "*" {
		return "*"
	}
	return f
}

func shapeRefusalFieldMatchesSet(normField string, set map[string]struct{}) bool {
	if normField == "" || len(set) == 0 {
		return false
	}
	if _, ok := set["*"]; ok {
		return true
	}
	if _, ok := set[normField]; ok {
		return true
	}
	for mark := range set {
		if mocknoise.MaybeSamePlace(mark, normField) {
			return true
		}
	}
	return false
}

func hashShapeRefusalKey(normField, value string) [16]byte {
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(normField)))
	h := sha256.New()
	_, _ = h.Write(lenBuf[:])
	_, _ = h.Write([]byte(normField))
	_, _ = h.Write([]byte(value))
	var full [32]byte
	h.Sum(full[:0])
	var out [16]byte
	copy(out[:], full[:16])
	return out
}

func intersectSortedRefusalUint32(a, b []uint32) []uint32 {
	out := make([]uint32, 0, min(len(a), len(b)))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if a[i] == b[j] {
			out = append(out, a[i])
			i++
			j++
		} else if a[i] < b[j] {
			i++
		} else {
			j++
		}
	}
	return out
}

func safeRefusalExtract(fn func(*models.Mock) ShapeRefusalRecordingFacts, m *models.Mock) (facts ShapeRefusalRecordingFacts, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errShapeRefusalExtractPanicked
		}
	}()
	return fn(m), nil
}

func safeRefusalStream(ctx context.Context, fn func(context.Context, func(*models.Mock) bool) error, visit func(*models.Mock) bool) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errShapeRefusalExtractPanicked
		}
	}()
	return fn(ctx, visit)
}

func buildShapeRefusalIndex(ctx context.Context, cfg ShapeRefusalConfig) (ShapeRefusalResult, int64, bool) {
	if cfg.Stream == nil || cfg.Extract == nil {
		return ShapeRefusalResult{
			Index:  &ShapeRefusalIndex{status: ShapeRefusalBuildIncomplete},
			Status: ShapeRefusalBuildIncomplete,
		}, 0, false
	}
	maxRecs := cfg.MaxRecordings
	if maxRecs <= 0 {
		maxRecs = defaultShapeRefusalMaxRecordings
	}
	maxUnd := cfg.MaxUndecided
	if maxUnd <= 0 {
		maxUnd = defaultShapeRefusalMaxUndecided
	}
	candCap := cfg.CandidateCap
	if candCap <= 0 {
		candCap = defaultShapeRefusalCandidateCap
	}

	idx := &ShapeRefusalIndex{
		status:         ShapeRefusalBuildComplete,
		candidateCap:   candCap,
		nameOff:        make([]uint32, 1, 257),
		keyBuckets:     make(map[[16]byte]shapeRefusalBucket, 64),
		allWhoDistinct: true,
	}
	var nameSlabB strings.Builder
	nameSlabB.Grow(2048)
	seenNames := make(map[string]struct{}, 256)
	var (
		hitCap               bool
		incomplete           bool
		extractErr           error
		undecidedCount       int
		totalKeys            int
		approxBytes          int64 = 128
		half2Bytes           int64
		sawAny               bool
		sawMaskedStandinRec  bool
		sawClearNoStandinRec bool
	)

	streamErr := safeRefusalStream(ctx, cfg.Stream, func(m *models.Mock) bool {
		if m == nil {
			incomplete = true
			return false
		}
		facts, perr := safeRefusalExtract(cfg.Extract, m)
		if perr != nil {
			extractErr = perr
			return false
		}
		if facts.Skip {
			return true
		}
		sawAny = true
		name := facts.Name
		if name == "" {
			name = m.Name
		}
		if name == "" {
			idx.hasUnnamedRec = true
		} else {
			if _, dup := seenNames[name]; dup {
				// Record duplicate name for NarrowByWho fail-closed safety,
				// but NEVER return early: two recordings must always contribute
				// both sets of facts (keys, marks, EarlierTest, Undecided, count).
				idx.hasDuplicateName = true
			} else {
				seenNames[name] = struct{}{}
			}
		}
		for _, mf := range facts.MarkedFields {
			nf := normalizeShapeRefusalField(mf)
			if nf == "" {
				continue
			}
			if nf == "*" {
				idx.hasWildcardMark = true
			} else {
				if idx.markedFields == nil {
					idx.markedFields = make(map[string]struct{}, 4)
				}
				if _, exists := idx.markedFields[nf]; !exists {
					if len(idx.markedFields) >= defaultShapeRefusalMaxMarkedFields {
						hitCap = true
						return false
					}
					idx.markedFields[nf] = struct{}{}
					approxBytes += int64(len(nf)) + 24
				}
			}
		}
		for _, pf := range facts.RecorderPIIFields {
			nf := normalizeShapeRefusalField(pf)
			if nf == "" || nf == "*" {
				continue
			}
			if idx.recorderPIIFields == nil {
				idx.recorderPIIFields = make(map[string]struct{}, 4)
			}
			if _, exists := idx.recorderPIIFields[nf]; !exists {
				if len(idx.recorderPIIFields) >= defaultShapeRefusalMaxMarkedFields {
					hitCap = true
					return false
				}
				idx.recorderPIIFields[nf] = struct{}{}
				approxBytes += int64(len(nf)) + 24
			}
		}
		for _, sf := range facts.MaskedStandinFields {
			nf := normalizeShapeRefusalField(sf)
			if nf == "" || nf == "*" {
				continue
			}
			if idx.maskedStandinFields == nil {
				idx.maskedStandinFields = make(map[string]struct{}, 4)
			}
			if _, exists := idx.maskedStandinFields[nf]; !exists {
				if len(idx.maskedStandinFields) >= defaultShapeRefusalMaxMarkedFields {
					hitCap = true
					return false
				}
				idx.maskedStandinFields[nf] = struct{}{}
				approxBytes += int64(len(nf)) + 24
			}
		}
		if !facts.Undecided {
			if len(facts.MaskedStandinFields) == 0 {
				sawClearNoStandinRec = true
				if sawMaskedStandinRec {
					idx.standinPIIMixed = true
					idx.standinSampleName = ""
					idx.standinSampleMock = nil
				}
			} else {
				sawMaskedStandinRec = true
				if sawClearNoStandinRec {
					idx.standinPIIMixed = true
					idx.standinSampleName = ""
					idx.standinSampleMock = nil
				} else if !idx.standinPIIMixed {
					prefix, okPrefix := standinPIIVersionPrefix(facts.StandinPIIStamp)
					normPIIFields := strings.TrimSpace(facts.StandinPIIFields)
					if !okPrefix || name == "" {
						idx.standinPIIMixed = true
						idx.standinSampleName = ""
						idx.standinSampleMock = nil
					} else if idx.standinPIIPrefix == "" {
						idx.standinPIIPrefix = prefix
						idx.standinPIIFields = normPIIFields
						idx.standinSampleName = name
						idx.standinSampleMock = facts.StandinSampleMock
						approxBytes += int64(len(prefix)+len(normPIIFields)+len(name)) + 64
					} else if idx.standinPIIPrefix != prefix || idx.standinPIIFields != normPIIFields {
						idx.standinPIIMixed = true
						idx.standinSampleName = ""
						idx.standinSampleMock = nil
					}
				}
			}
		}
		for _, sk := range facts.MaskedStandinKinds {
			nf := normalizeShapeRefusalField(sk.Field)
			if nf == "" || nf == "*" {
				continue
			}
			if idx.standinKindByField == nil {
				idx.standinKindByField = make(map[string]string, 4)
			}
			if prev, exists := idx.standinKindByField[nf]; !exists {
				if len(idx.standinKindByField) >= defaultShapeRefusalMaxMarkedFields {
					hitCap = true
					return false
				}
				idx.standinKindByField[nf] = sk.Kind
				approxBytes += int64(len(nf)+len(sk.Kind)) + 32
			} else if prev != sk.Kind {
				idx.standinKindByField[nf] = ""
			}
		}
		if facts.BareReceipt {
			idx.hasBareReceipt = true
		}
		if facts.EarlierTest {
			idx.hasEarlierTest = true
		}
		if facts.Flags != 0 && name != "" {
			if idx.flagsByName == nil {
				idx.flagsByName = make(map[string]uint32, 64)
			}
			idx.flagsByName[name] = facts.Flags
			approxBytes += int64(len(name)) + 24
		}
		if facts.Undecided {
			if undecidedCount >= maxUnd {
				hitCap = true
				return false
			}
			undecidedCount++
			idx.undecidedCount = undecidedCount
			if name != "" {
				idx.undecidedNames = append(idx.undecidedNames, name)
				approxBytes += int64(len(name)) + 16
			} else {
				idx.hasUnnamedUndecided = true
			}
			if facts.EarlierTest && !idx.half2EarlierCapped {
				for _, k := range facts.Keys {
					if !k.Who || k.Value == "" {
						continue
					}
					nf := normalizeShapeRefusalField(k.Field)
					if nf == "" {
						continue
					}
					kh := hashShapeRefusalKey(nf, k.Value)
					if idx.earlierTestKeys == nil {
						idx.earlierTestKeys = make(map[[16]byte]struct{}, 64)
					}
					if _, existed := idx.earlierTestKeys[kh]; !existed {
						if half2Bytes+24 > defaultShapeRefusalHalf2MaxBytes {
							idx.half2EarlierCapped = true
							idx.earlierTestKeys = nil
							break
						}
						idx.earlierTestKeys[kh] = struct{}{}
						half2Bytes += 24
					}
				}
			}
			if approxBytes > defaultShapeRefusalMaxBytes {
				hitCap = true
				return false
			}
			return true
		}
		if idx.NumRecordings() >= maxRecs {
			hitCap = true
			return false
		}
		recIdx := uint32(idx.NumRecordings())
		nameSlabB.WriteString(name)
		idx.nameOff = append(idx.nameOff, uint32(nameSlabB.Len()))
		approxBytes += int64(len(name)) + 4
		if approxBytes > defaultShapeRefusalMaxBytes {
			hitCap = true
			return false
		}

		const (
			seenKeyWho    uint8 = 1 << 0
			seenKeyNonWho uint8 = 1 << 1
		)
		var (
			seenKeys      map[[16]byte]uint8
			firstWhoField string
			seenWhoFields map[string]struct{}
			recHadWho     bool
		)
		if len(facts.Keys) > 1 {
			seenKeys = make(map[[16]byte]uint8, len(facts.Keys))
		}
		for _, k := range facts.Keys {
			nf := normalizeShapeRefusalField(k.Field)
			if nf == "" || k.Value == "" {
				continue
			}
			kh := hashShapeRefusalKey(nf, k.Value)
			bit := seenKeyNonWho
			if k.Who {
				bit = seenKeyWho
			}
			var prevBits uint8
			if seenKeys != nil {
				prevBits = seenKeys[kh]
				if prevBits&bit != 0 {
					continue
				}
				seenKeys[kh] = prevBits | bit
			}
			if k.Who {
				idx.hasWhoPlace = true
				recHadWho = true
				if isShapeRefusalListOrWildcardPath(nf) {
					idx.hasListOrWildcardWho = true
				}
				if facts.EarlierTest && !idx.half2EarlierCapped {
					if idx.earlierTestKeys == nil {
						idx.earlierTestKeys = make(map[[16]byte]struct{}, 64)
					}
					if _, existed := idx.earlierTestKeys[kh]; !existed {
						if half2Bytes+24 > defaultShapeRefusalHalf2MaxBytes {
							idx.half2EarlierCapped = true
							idx.earlierTestKeys = nil
						} else {
							idx.earlierTestKeys[kh] = struct{}{}
							half2Bytes += 24
						}
					}
				}
				if !idx.half2Capped {
					dupFieldOnRec := false
					switch firstWhoField {
					case "":
						firstWhoField = nf
					case nf:
						dupFieldOnRec = true
					default:
						if seenWhoFields == nil {
							seenWhoFields = make(map[string]struct{}, 4)
							seenWhoFields[firstWhoField] = struct{}{}
						}
						if _, seen := seenWhoFields[nf]; seen {
							dupFieldOnRec = true
						} else {
							seenWhoFields[nf] = struct{}{}
						}
					}
					if dupFieldOnRec {
						if idx.whoFieldMultiVal == nil {
							idx.whoFieldMultiVal = make(map[string]struct{}, 2)
						}
						idx.whoFieldMultiVal[nf] = struct{}{}
					} else {
						if idx.whoFieldRecCount == nil {
							idx.whoFieldRecCount = make(map[string]int, 4)
						}
						if _, existed := idx.whoFieldRecCount[nf]; !existed {
							if len(idx.whoFieldRecCount) >= defaultShapeRefusalMaxMarkedFields || half2Bytes+int64(len(nf))+24 > defaultShapeRefusalHalf2MaxBytes {
								// Half 2 bookkeeping cap MUST NOT push Half 1 into TooMany.
								idx.half2Capped = true
								idx.whoFieldRecCount = nil
								idx.whoFieldMultiVal = nil
							} else {
								half2Bytes += int64(len(nf)) + 24
								idx.whoFieldRecCount[nf]++
							}
						} else {
							idx.whoFieldRecCount[nf]++
						}
					}
				}
			}
			if prevBits != 0 {
				// Same recording emitted this (field, value) with both Who:true
				// and Who:false: merge polarity and mark collision without
				// duplicating recIdx in the bucket.
				b := idx.keyBuckets[kh]
				b.hasWho = true
				b.hasNonWho = true
				idx.keyBuckets[kh] = b
				idx.allWhoDistinct = false
				continue
			}
			b, exists := idx.keyBuckets[kh]
			if !exists {
				if totalKeys >= defaultShapeRefusalMaxKeys || approxBytes+48 > defaultShapeRefusalMaxBytes {
					hitCap = true
					return false
				}
				idx.keyBuckets[kh] = shapeRefusalBucket{
					first:     recIdx,
					hasWho:    k.Who,
					hasNonWho: !k.Who,
				}
				totalKeys++
				approxBytes += 48
				continue
			}
			if k.Who || b.hasWho {
				idx.allWhoDistinct = false
			}
			if k.Who {
				b.hasWho = true
			} else {
				b.hasNonWho = true
			}
			if b.overflow {
				idx.keyBuckets[kh] = b
				continue
			}
			if 1+len(b.extra) >= candCap {
				b.overflow = true
				b.extra = nil
				idx.keyBuckets[kh] = b
				continue
			}
			if approxBytes+4 > defaultShapeRefusalMaxBytes {
				hitCap = true
				return false
			}
			b.extra = append(b.extra, recIdx)
			idx.keyBuckets[kh] = b
			approxBytes += 4
		}
		if recHadWho {
			idx.recsWithWhoCount++
		}
		return true
	})

	if extractErr != nil {
		return ShapeRefusalResult{
			Index:  &ShapeRefusalIndex{status: ShapeRefusalBuildIncomplete},
			Status: ShapeRefusalBuildIncomplete,
			Err:    extractErr,
		}, 0, false
	}
	if hitCap {
		capped := &ShapeRefusalIndex{
			status:          ShapeRefusalBuildTooMany,
			candidateCap:    candCap,
			hasBareReceipt:  idx.hasBareReceipt,
			hasWildcardMark: idx.hasWildcardMark,
			markedFields:    idx.markedFields,
		}
		capped.summary = capped.computeSummary()
		return ShapeRefusalResult{
			Index:  capped,
			Status: ShapeRefusalBuildTooMany,
			Err:    nil,
		}, minShapeScanItemBytes, true
	}
	if streamErr != nil {
		return ShapeRefusalResult{
			Index:  &ShapeRefusalIndex{status: ShapeRefusalBuildIncomplete},
			Status: ShapeRefusalBuildIncomplete,
			Err:    streamErr,
		}, 0, false
	}
	if incomplete {
		return ShapeRefusalResult{
			Index:  &ShapeRefusalIndex{status: ShapeRefusalBuildIncomplete},
			Status: ShapeRefusalBuildIncomplete,
		}, 0, false
	}
	// Account every retained (or lazily hydrated) stand-in sample mock against
	// approxBytes so shapeScanStore's 16 MiB cap covers stand-in memory with
	// zero untracked heap retention.
	if idx.standinPIIMixed || idx.standinSampleName == "" {
		idx.standinSampleMock = nil
		idx.standinReservedBytes = 0
	} else {
		if idx.standinSampleMock != nil {
			sz := standinSampleRealBytes(idx.standinSampleMock)
			if sz <= maxStandinSampleKeepBytes && approxBytes+sz <= defaultShapeRefusalMaxBytes {
				idx.standinReservedBytes = sz
				approxBytes += sz
			} else {
				idx.standinSampleMock = nil
			}
		}
		if idx.standinSampleMock == nil {
			avail := defaultShapeRefusalMaxBytes - approxBytes
			reserve := maxStandinSampleKeepBytes
			if avail < reserve {
				reserve = avail
			}
			if reserve >= approxMockMinHeapBytes {
				idx.standinReservedBytes = reserve
				approxBytes += reserve
			}
		}
	}
	// Never let Half 2 bookkeeping push the total cached size above Half 1's
	// MaxBytes budget; degrade Half 2 cleanly so Half 1 stays Complete & cached.
	if approxBytes+half2Bytes > defaultShapeRefusalMaxBytes {
		idx.half2Capped = true
		idx.half2EarlierCapped = true
		idx.whoFieldRecCount = nil
		idx.whoFieldMultiVal = nil
		idx.earlierTestKeys = nil
		half2Bytes = 0
	}
	idx.nameSlab = nameSlabB.String()
	if len(idx.recorderPIIFields) > 0 {
		sortedPII := make([]string, 0, len(idx.recorderPIIFields))
		for pf := range idx.recorderPIIFields {
			if !strings.ContainsAny(pf, ",*") {
				sortedPII = append(sortedPII, pf)
			}
		}
		sort.Strings(sortedPII)
		idx.recorderPIIFieldsRaw = strings.Join(sortedPII, ",")
	}
	idx.summary = idx.computeSummary()
	totalBytes := approxBytes + half2Bytes
	if totalBytes < minShapeScanItemBytes {
		totalBytes = minShapeScanItemBytes
	}
	return ShapeRefusalResult{
		Index:  idx,
		Status: ShapeRefusalBuildComplete,
	}, totalBytes, sawAny
}

type shapeRefusalCacheSentinel struct{}

var shapeRefusalBuilds atomic.Int64
var shapeRefusalHits atomic.Int64

// ShapeRefusalStatsForTest returns cumulative singleflight builds and cache
// hits across LoadOrBuildShapeRefusalIndex.
func ShapeRefusalStatsForTest() (builds, hits int64) {
	return shapeRefusalBuilds.Load(), shapeRefusalHits.Load()
}

// ResetShapeRefusalStatsForTest resets ShapeRefusalStatsForTest counters.
func ResetShapeRefusalStatsForTest() {
	shapeRefusalBuilds.Store(0)
	shapeRefusalHits.Store(0)
}

// LoadOrBuildShapeRefusalIndex returns the ONE finished ShapeRefusalResult for
// (db, cfg.Kind, cfg.Shape) stored inside the unified shapeScanStore of
// shape_scan_cache.go (sharing its snapshot generations, byte/bucket caps,
// concurrent-build semaphore, and WhenRestaged clearing). Empty cfg.Shape or
// unversioned/restaged scopes never cache stale entries.
func LoadOrBuildShapeRefusalIndex(
	ctx context.Context,
	db MockMemDb,
	cfg ShapeRefusalConfig,
) ShapeRefusalResult {
	if ctx != nil && ctx.Err() != nil {
		return ShapeRefusalResult{
			Index:  &ShapeRefusalIndex{status: ShapeRefusalBuildIncomplete},
			Status: ShapeRefusalBuildIncomplete,
			Err:    ctx.Err(),
		}
	}
	if cfg.Stream == nil || cfg.Extract == nil {
		return ShapeRefusalResult{
			Index:  &ShapeRefusalIndex{status: ShapeRefusalBuildIncomplete},
			Status: ShapeRefusalBuildIncomplete,
		}
	}
	maxRecs := cfg.MaxRecordings
	if maxRecs <= 0 {
		maxRecs = defaultShapeRefusalMaxRecordings
	}
	maxUnd := cfg.MaxUndecided
	if maxUnd <= 0 {
		maxUnd = defaultShapeRefusalMaxUndecided
	}
	candCap := cfg.CandidateCap
	if candCap <= 0 {
		candCap = defaultShapeRefusalCandidateCap
	}

	base := unwrapShapeScanBase(db)
	// Check db's own StagingEpoch before consulting the shared store so a
	// restaged/elsewhere heldScope never caches or reports Complete on a stale view.
	stageEpoch, hasEpoch := StagingEpochOf(db)
	if hasEpoch && !KeptGeneration(stageEpoch) {
		return ShapeRefusalResult{
			Index:  &ShapeRefusalIndex{status: ShapeRefusalBuildIncomplete},
			Status: ShapeRefusalBuildIncomplete,
		}
	}
	if recGen, hasRec := RecordedSetGenOf(db); hasRec && !KeptGeneration(recGen) {
		return ShapeRefusalResult{
			Index:  &ShapeRefusalIndex{status: ShapeRefusalBuildIncomplete},
			Status: ShapeRefusalBuildIncomplete,
		}
	}

	shapeKey := ""
	if base != nil && cfg.Shape != "" && !shapeBucketBypassedOn(db, base) && (!hasEpoch || stageEpoch != 0) {
		shapeKey = fmt.Sprintf("%s\x00r=%d\x00u=%d\x00c=%d", cfg.Shape, maxRecs, maxUnd, candCap)
	}
	scanKey := ShapeScanKey{
		Kind:    cfg.Kind,
		SubKind: shapeRefusalScanSubKind,
		Shape:   shapeKey,
	}
	lim := ShapeScanLimits{
		MaxItems:      1,
		MaxBytes:      defaultShapeRefusalMaxBytes,
		MaxBuckets:    MaxShapeScanBuckets,
		MaxTotalBytes: DefaultShapeScanMaxTotalBytes,
		SetWide:       true,
	}

	scanRes, fromCache, err := runSharedShapeScanCore[shapeRefusalCacheSentinel, *ShapeRefusalIndex](
		ctx, db, scanKey, lim,
		func(bctx context.Context, emit func(shapeRefusalCacheSentinel, int64) bool, summary **ShapeRefusalIndex) error {
			shapeRefusalBuilds.Add(1)
			built, approxBytes, sawAny := buildShapeRefusalIndex(bctx, cfg)
			if built.Err != nil {
				return built.Err
			}
			if built.Status == ShapeRefusalBuildIncomplete {
				return errShapeRefusalIncomplete
			}
			*summary = built.Index
			if sawAny {
				emit(shapeRefusalCacheSentinel{}, approxBytes)
			}
			return nil
		},
	)
	if err != nil {
		if errors.Is(err, errShapeRefusalIncomplete) {
			return ShapeRefusalResult{
				Index:  &ShapeRefusalIndex{status: ShapeRefusalBuildIncomplete},
				Status: ShapeRefusalBuildIncomplete,
			}
		}
		return ShapeRefusalResult{
			Index:  &ShapeRefusalIndex{status: ShapeRefusalBuildIncomplete},
			Status: ShapeRefusalBuildIncomplete,
			Err:    err,
		}
	}
	if fromCache {
		shapeRefusalHits.Add(1)
	}
	idx := scanRes.Summary
	if idx == nil {
		return ShapeRefusalResult{
			Index:  &ShapeRefusalIndex{status: ShapeRefusalBuildIncomplete},
			Status: ShapeRefusalBuildIncomplete,
		}
	}
	if idx.status == ShapeRefusalBuildTooMany {
		return ShapeRefusalResult{
			Index:  idx,
			Status: ShapeRefusalBuildTooMany,
			Err:    nil,
		}
	}
	if !scanRes.Complete || scanRes.Truncated {
		return ShapeRefusalResult{
			Index:  &ShapeRefusalIndex{status: ShapeRefusalBuildIncomplete},
			Status: ShapeRefusalBuildIncomplete,
		}
	}
	return ShapeRefusalResult{
		Index:  idx,
		Status: idx.status,
	}
}

var errShapeRefusalIncomplete = errors.New("shape refusal build incomplete")
