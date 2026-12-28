package integrations

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

// ShapeBucketSlotClass classifies one extracted request slot for bucket
// indexing. Built-in safety downgrades in ShapeBucketIndex ensure that an
// index position is never stricter than the shared dynamicval judge.
type ShapeBucketSlotClass uint8

const (
	// ShapeBucketSlotPlain is a deterministic identity value (whole number,
	// decimal, plain string, e-mail, name, path segment, or NULL/absent).
	ShapeBucketSlotPlain ShapeBucketSlotClass = iota

	// ShapeBucketSlotUUID is a UUID token. Safe only when the cohort's answers
	// carry data; automatically forced posUnsafe when answers are receipt-only
	// or the field name is a correlation/token/credential/request-id header.
	ShapeBucketSlotUUID

	// ShapeBucketSlotDate is a calendar date, timestamp, or dated text slot.
	// Never used as an equality bucket; parsed once at build time into a
	// compact ShapeBucketParsedDate for fast date-only evaluation.
	ShapeBucketSlotDate

	// ShapeBucketSlotUnsafe marks a slot that the shared judge allows to differ
	// (measured latency/duration, counter, app-minted token, noised or redacted
	// value, range predicate, or undecided). Forces posUnsafe across the cohort.
	ShapeBucketSlotUnsafe
)

// ShapeBucketSlot describes one extracted position/field of a recording or
// live request.
type ShapeBucketSlot struct {
	FieldName      string
	Value          string
	Class          ShapeBucketSlotClass
	IsNullOrAbsent bool
	// CaseInsensitive folds ASCII/Unicode case consistently across build and
	// Query for this slot position.
	CaseInsensitive bool
	// TrimBlank documents whitespace trimming intent; CanonicalShapeBucketHash
	// always trims leading/trailing whitespace so the index is never stricter
	// than the shared judge.
	TrimBlank bool
}

// ShapeBucketRecFlags stores compact immutable per-recording visibility and
// semantic flags without retaining *models.Mock pointers.
type ShapeBucketRecFlags uint16

const (
	ShapeBucketRecOutside ShapeBucketRecFlags = 1 << iota
	ShapeBucketRecHasData
	ShapeBucketRecConfig
	ShapeBucketRecOpenAtStop
	ShapeBucketRecOwnedByOpenTest
	// ShapeBucketRecEchoesID marks a recording whose answer repeats/echoes the
	// request ID (e.g. "wrote-<uuid>"); a changed UUID never matches it even
	// on writes between tests.
	ShapeBucketRecEchoesID
)

// ShapeBucketExtracted holds the per-recording fields extracted once during
// index construction.
type ShapeBucketExtracted struct {
	Slots         []ShapeBucketSlot
	AnswerHasData bool
	LoginHash     uint64
	Flags         ShapeBucketRecFlags
	// Undecided marks a recording whose non-date structure could not be
	// classified cleanly; undecided recordings are always checked on lookup and
	// never cause a false refusal.
	Undecided bool
}

// ShapeBucketRecMeta holds 24 bytes of immutable per-recording metadata
// (zero pointers, zero GC scanning).
type ShapeBucketRecMeta struct {
	NameOff    uint32
	NameLen    uint16
	PauseIdx   int16
	Flags      ShapeBucketRecFlags
	_          uint16
	RecAtDelta int32
	LoginHash  uint64
}

const (
	shapeDateKindNone     uint8 = 0
	shapeDateKindDay      uint8 = 1
	shapeDateKindDateTime uint8 = 2
	shapeDateKindRaw      uint8 = 3

	shapeDateTZNaive int16 = math.MinInt16

	// Compact date format families mirroring dynamicval.parseCalendarDayPair.
	shapeDateFmtNone     uint8 = 0
	shapeDateFmtISODash  uint8 = 1 // 2006-01-02
	shapeDateFmtISOSlash uint8 = 2 // 2006/01/02
	shapeDateFmtISODot   uint8 = 3 // 2006.01.02
	shapeDateFmtISOUnder uint8 = 4 // 2006_01_02
	shapeDateFmtCompact  uint8 = 5 // 20060102
	shapeDateFmtNamed    uint8 = 6 // Mon/Jan named or extra calendar day
	shapeDateFmtDateTime uint8 = 7 // date + time
)

// ShapeBucketParsedDate holds 12 bytes of pre-parsed recorded date metadata
// (zero pointers).
type ShapeBucketParsedDate struct {
	Kind      uint8
	FormatTag uint8
	TZOffsetM int16
	DayEpoch  int32
	UnixSec   int32
}

// shapeBucketPosIndex stores one safe non-date position as two parallel sorted
// slices: hashes[i] (8 B) + recIdxs[i] (4 B) = 12 bytes per recording, zero
// map overhead, zero GC pointers.
type shapeBucketPosIndex struct {
	hashes  []uint64
	recIdxs []uint32
}

// shapeBucketDateDayIndex stores one date position sorted by DayEpoch:
// dayEpochs[i] (4 B) + recIdxs[i] (4 B) = 8 bytes per recording, zero pointers.
type shapeBucketDateDayIndex struct {
	dayEpochs []int32
	recIdxs   []uint32
}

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

	baseUnixSec        int64
	nameSlab           string
	recs               []ShapeBucketRecMeta
	posUnsafe          []bool
	posIsDate          []bool
	posCaseInsensitive []bool
	posIndexes         []shapeBucketPosIndex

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

// ShapeBucketQueryOpts parameterizes one live lookup against ShapeBucketIndex.
type ShapeBucketQueryOpts struct {
	Now              time.Time
	AppZone          *time.Location
	LoginHash        uint64
	CurPause         int
	HasCurPause      bool
	PresentPauseOnly bool
	ExcludeOutside   bool
	// RejectDateMismatch drops candidates whose pre-parsed calendar date ranks
	// DateZoneRankMismatch (2) when all date slots parsed cleanly (!dateHasRaw).
	// Set true when the date slot is not user-noised and mismatched dates cannot
	// match; yields 0 disk loads on never-recorded dates in giant dated cohorts.
	RejectDateMismatch bool
	// DynamicOpts, when provided with RecordedAt set per candidate, is used
	// only for raw/embedded date fallback evaluation.
	BaseDynamicOpts dynamicval.Options
	Stats           *ShapeBucketStats
}

// ShapeBucketQueryResult describes the outcome of Query.
type ShapeBucketQueryResult struct {
	// NeverRecorded is true ONLY when idx.Complete && !idx.Truncated and at
	// least one safe non-date position proved zero matching visible recordings
	// (or zero visible recordings exist in this view). Zero disk loads needed.
	NeverRecorded bool
	// UseSlowPath is true when the index is incomplete/truncated/variable-arity
	// or every slot was unsafe and the caller must run its normal fallback.
	UseSlowPath bool
	// Candidates holds the matching recIdxs when narrowed to a small set (sorted
	// by login -> DateZoneRank -> pause -> recordedOrder when dates/order apply).
	Candidates []uint32
	// GiantBucket is true when matching candidates exceed shapeBucketSmallCandCutoff
	// (e.g., 6,000 recordings differing only in date); callers should use
	// ClaimNextOrdered so 200 callers share ONE ranking pass and O(1) claims.
	GiantBucket bool
	// BucketSig is the collision-free SHA-256 signature of the matched static
	// bucket for ClaimNextOrdered.
	BucketSig [32]byte
}

// ShapeBucketClaimStatus reports the outcome of a caller's tryClaim callback
// in ClaimNextOrdered.
type ShapeBucketClaimStatus uint8

const (
	// ShapeBucketClaimWon means this caller claimed and consumed recIdx;
	// marks the entry spent in the cursor bitset and advances headIdx.
	ShapeBucketClaimWon ShapeBucketClaimStatus = iota
	// ShapeBucketClaimWonKeepUnspent means this caller matched recIdx for a
	// non-consuming/repeatable read; returns won=true WITHOUT marking spentBits
	// so later callers may reuse the same recording.
	ShapeBucketClaimWonKeepUnspent
	// ShapeBucketClaimAlreadySpent means another caller or prior request already
	// spent recIdx globally; marks spent, advances cursor, and continues.
	ShapeBucketClaimAlreadySpent
	// ShapeBucketClaimSkipCaller means recIdx did not fit this caller's extra
	// predicate (e.g. unconsumable or transient error); leaves entry unspent
	// for other callers and continues scanning without advancing headIdx.
	ShapeBucketClaimSkipCaller
	// ShapeBucketClaimStop stops ClaimNextOrdered immediately without marking
	// recIdx spent.
	ShapeBucketClaimStop
)

// shapeBucketRankKey is a pure value key (zero pointers, zero raw live dates)
// for a Layer-2 date-ordered giant-bucket claim entry.
type shapeBucketRankKey struct {
	bucketSig          [32]byte
	liveDateHash       uint64
	liveDayUTC         int32
	appZoneKey         string
	loginHash          uint64
	curPause           int16
	hasCurPause        bool
	presentPauseOnly   bool
	excludeOut         bool
	rejectDateMismatch bool
}

type shapeBucketRankEntry struct {
	ordered      []uint32 // recIdxs sorted in (login -> DateZoneRank -> pause -> recIdx) order
	headIdx      atomic.Int64
	spentBits    []atomic.Uint64
	inFlightBits []atomic.Uint64
}

type shapeBucketRankCall struct {
	done  chan struct{}
	entry *shapeBucketRankEntry
}

var (
	shapeBucketNullHash = fnv64Domain('N', "")
)

func fnv64Domain(domain byte, s string) uint64 {
	h := fnv.New64a()
	var d [2]byte
	d[0] = domain
	d[1] = 0
	_, _ = h.Write(d[:])
	if len(s) > 0 {
		_, _ = h.Write([]byte(s))
	}
	return h.Sum64()
}

// CanonicalShapeBucketHash computes the 64-bit bucket hash for slot after
// applying Condition (a) equivalence normalization (number-as-text, 1 == 1.0,
// leading/trailing blank padding, case folding where requested, UUID
// dash/case folding, and NULL == missing). Returns (0, false) when the value
// is uncertain and must force posUnsafe.
func CanonicalShapeBucketHash(slot ShapeBucketSlot) (uint64, bool) {
	if slot.IsNullOrAbsent {
		return shapeBucketNullHash, true
	}
	trimmed := strings.TrimSpace(slot.Value)
	if trimmed == "" {
		// Empty string vs blank-padded empty string: keep distinct from NULL
		// unless caller marked IsNullOrAbsent, while trimming blank padding.
		return fnv64Domain('S', ""), true
	}
	if slot.Class == ShapeBucketSlotUUID || dynamicval.IsUUID(trimmed) || dynamicval.IsUUIDNoDash(trimmed) {
		norm := normalizeUUIDForBucket(trimmed)
		if norm == "" {
			return 0, false
		}
		return fnv64Domain('U', norm), true
	}
	if num, isNum, uncertain := canonicalNumericText(trimmed); uncertain {
		return 0, false
	} else if isNum {
		return fnv64Domain('#', num), true
	}
	s := trimmed
	if slot.CaseInsensitive {
		s = strings.ToLower(s)
	}
	return fnv64Domain('S', s), true
}

func normalizeUUIDForBucket(s string) string {
	var b [32]byte
	n := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '-' {
			continue
		}
		if n >= 32 {
			return ""
		}
		switch {
		case c >= '0' && c <= '9':
			b[n] = c
		case c >= 'a' && c <= 'f':
			b[n] = c
		case c >= 'A' && c <= 'F':
			b[n] = c + ('a' - 'A')
		default:
			return ""
		}
		n++
	}
	if n != 32 {
		return ""
	}
	return string(b[:])
}

// canonicalNumericText normalizes integer, decimal, and bounded scientific
// notation into one canonical form so "1", "1.0", "1.00", "+1", "01", "1e0"
// produce "1", and "-0.0" produces "0". Never uses float64 so >53-bit IDs keep
// exact precision. Returns uncertain=true when a numeric-looking token has an
// extreme exponent or ambiguous syntax so callers mark posUnsafe instead of
// risking a false mismatch.
func canonicalNumericText(s string) (norm string, isNum bool, uncertain bool) {
	if len(s) == 0 {
		return "", false, false
	}
	i := 0
	neg := false
	if s[i] == '+' || s[i] == '-' {
		neg = s[i] == '-'
		i++
		if i == len(s) {
			return "", false, false
		}
	}
	intStart := i
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	intEnd := i
	fracStart, fracEnd := i, i
	if i < len(s) && s[i] == '.' {
		i++
		fracStart = i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		fracEnd = i
	}
	if intStart == intEnd && fracStart == fracEnd {
		return "", false, false
	}
	expVal := 0
	hasExp := false
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		hasExp = true
		i++
		if i == len(s) {
			return "", false, false
		}
		expNeg := false
		if s[i] == '+' || s[i] == '-' {
			expNeg = s[i] == '-'
			i++
		}
		expDigStart := i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if expDigStart == i || i != len(s) {
			return "", false, false
		}
		ev, err := strconv.Atoi(s[expDigStart:i])
		if err != nil || ev > 20 {
			return "", true, true
		}
		if expNeg {
			ev = -ev
		}
		expVal = ev
	}
	if i != len(s) {
		return "", false, false
	}
	intPart := s[intStart:intEnd]
	fracPart := s[fracStart:fracEnd]
	// Combine digits and track decimal point position.
	digits := make([]byte, 0, len(intPart)+len(fracPart)+24)
	digits = append(digits, intPart...)
	digits = append(digits, fracPart...)
	decPos := len(intPart)
	if hasExp {
		decPos += expVal
	}
	// Strip leading zeros while keeping decPos accurate.
	lead := 0
	for lead < len(digits) && digits[lead] == '0' {
		lead++
	}
	if lead == len(digits) {
		return "0", true, false
	}
	digits = digits[lead:]
	decPos -= lead
	// Strip trailing zeros after the decimal point.
	end := len(digits)
	for end > 0 && end > decPos && digits[end-1] == '0' {
		end--
	}
	digits = digits[:end]

	var b strings.Builder
	b.Grow(len(digits) + 8)
	if neg {
		b.WriteByte('-')
	}
	switch {
	case decPos <= 0:
		b.WriteString("0.")
		for k := 0; k < -decPos; k++ {
			b.WriteByte('0')
		}
		b.Write(digits)
	case decPos >= len(digits):
		b.Write(digits)
		for k := len(digits); k < decPos; k++ {
			b.WriteByte('0')
		}
	default:
		b.Write(digits[:decPos])
		b.WriteByte('.')
		b.Write(digits[decPos:])
	}
	return b.String(), true, false
}

func isShapeBucketRedactedSentinel(trimmed string) bool {
	if trimmed == "{}" || trimmed == "<redacted>" || trimmed == "[REDACTED]" || trimmed == "__redacted__" {
		return true
	}
	return strings.Contains(trimmed, "{{") && strings.Contains(trimmed, "}}")
}

func isShapeBucketUnsafeFieldName(fieldName string) bool {
	if fieldName == "" {
		return false
	}
	if dynamicval.IsCorrelationHeader(fieldName) ||
		dynamicval.IsOpaqueTokenFieldName(fieldName) ||
		dynamicval.IsCredentialFieldName(fieldName) ||
		dynamicval.IsDeniedDigestFieldName(fieldName) {
		return true
	}
	low := strings.ToLower(strings.TrimSpace(fieldName))
	if idx := strings.LastIndexAny(low, "./:"); idx >= 0 && idx+1 < len(low) {
		low = low[idx+1:]
	}
	switch low {
	case "count", "cnt", "attempt", "attempts", "retry", "retries", "step", "tick",
		"duration", "duration_ms", "durationms", "latency", "latency_ms", "latencyms",
		"elapsed", "elapsed_ms", "elapsedms", "took", "took_ms", "tookms",
		"response_ms", "responsems", "ms", "ns", "us",
		"seq", "sequence", "seq_id", "seqid",
		"ts", "timestamp", "time", "date", "created_at", "updated_at", "modified_at", "sent_at",
		"nonce", "trace", "trace_id", "traceid", "span", "span_id", "spanid",
		"request_id", "requestid", "req_id", "reqid",
		"correlation_id", "correlationid", "idempotency_key", "idempotencykey",
		"etag", "version", "generation":
		return true
	}
	return false
}

// shapeBucketValueHasDateHint is a fast zero-alloc prefilter catching calendar
// dates, timestamps, and month-named dates so a date token accidentally tagged
// as ShapeBucketSlotPlain never splits a static bucket.
func shapeBucketValueHasDateHint(s string) bool {
	n := len(s)
	if n < 6 {
		return false
	}
	isDig := func(c byte) bool { return c >= '0' && c <= '9' }
	for i := 0; i < n; i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			// YYYY-MM-DD / YYYY/MM/DD / YYYY.MM.DD / YYYY_MM_DD
			if i+9 < n && isDig(s[i+1]) && isDig(s[i+2]) && isDig(s[i+3]) {
				sep := s[i+4]
				if (sep == '-' || sep == '/' || sep == '.' || sep == '_') &&
					isDig(s[i+5]) && isDig(s[i+6]) && s[i+7] == sep &&
					isDig(s[i+8]) && isDig(s[i+9]) {
					y := int(s[i]-'0')*1000 + int(s[i+1]-'0')*100 + int(s[i+2]-'0')*10 + int(s[i+3]-'0')
					if y >= 1970 && y <= 2199 {
						return true
					}
				}
			}
			// DD-MM-YYYY / DD/MM/YYYY / MM/DD/YYYY
			if i+9 < n && isDig(s[i+1]) && (s[i+2] == '-' || s[i+2] == '/' || s[i+2] == '.') &&
				isDig(s[i+3]) && isDig(s[i+4]) && s[i+5] == s[i+2] &&
				isDig(s[i+6]) && isDig(s[i+7]) && isDig(s[i+8]) && isDig(s[i+9]) {
				y := int(s[i+6]-'0')*1000 + int(s[i+7]-'0')*100 + int(s[i+8]-'0')*10 + int(s[i+9]-'0')
				if y >= 1970 && y <= 2199 {
					return true
				}
			}
			// Compact YYYYMMDD
			if i+7 < n && (i == 0 || !isDig(s[i-1])) && (i+8 == n || !isDig(s[i+8])) &&
				isDig(s[i+1]) && isDig(s[i+2]) && isDig(s[i+3]) &&
				isDig(s[i+4]) && isDig(s[i+5]) && isDig(s[i+6]) && isDig(s[i+7]) {
				y := int(s[i]-'0')*1000 + int(s[i+1]-'0')*100 + int(s[i+2]-'0')*10 + int(s[i+3]-'0')
				m := int(s[i+4]-'0')*10 + int(s[i+5]-'0')
				d := int(s[i+6]-'0')*10 + int(s[i+7]-'0')
				if y >= 1970 && y <= 2199 && m >= 1 && m <= 12 && d >= 1 && d <= 31 {
					return true
				}
			}
			// HH:MM:SS
			if i+7 < n && isDig(s[i+1]) && s[i+2] == ':' && isDig(s[i+3]) && isDig(s[i+4]) && s[i+5] == ':' && isDig(s[i+6]) && isDig(s[i+7]) {
				hh := int(s[i]-'0')*10 + int(s[i+1]-'0')
				mm := int(s[i+3]-'0')*10 + int(s[i+4]-'0')
				ss := int(s[i+6]-'0')*10 + int(s[i+7]-'0')
				if hh <= 23 && mm <= 59 && ss <= 60 {
					return true
				}
			}
		}
	}
	// Calendar-period prefix (YYYY-MM, YYYY_MM, YYYY-Qn, YYYY-Www) for 1970..2199.
	if n >= 7 && n <= 9 && isDig(s[0]) && isDig(s[1]) && isDig(s[2]) && isDig(s[3]) && (s[4] == '-' || s[4] == '_' || s[4] == '/') {
		y := int(s[0]-'0')*1000 + int(s[1]-'0')*100 + int(s[2]-'0')*10 + int(s[3]-'0')
		if y >= 1970 && y <= 2199 {
			return true
		}
	}
	if _, ok := parseShapeBucketCalendarDate(s); ok {
		return true
	}
	return false
}

// isShapeBucketSlotSafe enforces Condition (a), Condition (b), and UUID view
// safety: returns (safe, sawUUID). uuidSafeInView is true for reads in every
// state, for data-bearing writes with a test open, and for writes whose answers
// echo the request ID; false for bare-receipt writes and for non-echoing writes
// between tests.
func isShapeBucketSlotSafe(slot ShapeBucketSlot, uuidSafeInView bool) (safe bool, sawUUID bool) {
	if slot.Class == ShapeBucketSlotUnsafe || slot.Class == ShapeBucketSlotDate {
		return false, false
	}
	if isShapeBucketUnsafeFieldName(slot.FieldName) {
		return false, false
	}
	if slot.IsNullOrAbsent {
		return true, false
	}
	trimmed := strings.TrimSpace(slot.Value)
	if trimmed == "" {
		return true, false
	}
	if isShapeBucketRedactedSentinel(trimmed) {
		return false, false
	}
	if dynamicval.IsMeasuredEqualValue(slot.FieldName, trimmed) {
		return false, false
	}
	if shapeBucketValueHasDateHint(trimmed) {
		return false, false
	}
	isUUID := slot.Class == ShapeBucketSlotUUID || dynamicval.IsUUID(trimmed) || dynamicval.IsUUIDNoDash(trimmed)
	if isUUID {
		if !uuidSafeInView {
			return false, true
		}
		return true, true
	}
	// Structured IDs (ULID/KSUID/ObjectID/HexID) follow the same view safety as
	// UUIDs: safe on reads and open-test data writes, unsafe on bare-receipt and
	// between-tests writes.
	if dynamicval.IsULID(trimmed) || dynamicval.IsKSUID(trimmed) || dynamicval.IsObjectID(trimmed) || dynamicval.IsHexID(trimmed) {
		if !uuidSafeInView {
			return false, true
		}
		return true, true
	}
	// High-entropy opaque tokens and standard base64 tokens (containing +, /, =
	// or when UUIDs are unsafe in this view) never split a bucket, while plain
	// URL-safe text IDs/emails stay bucketable on data-bearing reads.
	if dynamicval.IsHighEntropyOpaqueToken(trimmed) {
		return false, false
	}
	if dynamicval.IsBase64Token(trimmed) && (!uuidSafeInView || strings.ContainsAny(trimmed, "+/=")) {
		return false, false
	}
	// Epoch seconds/millis/nanos near modern clocks (10..19 digits starting with 15..22).
	if isLikelyEpochTimestampDigits(trimmed) {
		return false, false
	}
	return true, false
}

func isLikelyEpochTimestampDigits(s string) bool {
	n := len(s)
	if n != 10 && n != 13 && n != 16 && n != 19 {
		return false
	}
	for i := 0; i < n; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	// Unix seconds 1_500_000_000 (2017) through 2_200_000_000 (2039).
	p2 := int(s[0]-'0')*10 + int(s[1]-'0')
	return p2 >= 15 && p2 <= 22
}

// parseShapeBucketCalendarDate parses a standalone calendar-day token using
// the same layout families as dynamicval.parseCalendarDayToken.
func parseShapeBucketCalendarDate(s string) (ShapeBucketParsedDate, bool) {
	s = strings.TrimSpace(s)
	if len(s) < 8 || len(s) > 40 {
		return ShapeBucketParsedDate{}, false
	}
	if len(s) == 10 {
		sep := s[4]
		if (sep == '-' || sep == '/' || sep == '.' || sep == '_') && s[7] == sep {
			var layout string
			var fmtTag uint8
			switch sep {
			case '-':
				layout, fmtTag = "2006-01-02", shapeDateFmtISODash
			case '/':
				layout, fmtTag = "2006/01/02", shapeDateFmtISOSlash
			case '.':
				layout, fmtTag = "2006.01.02", shapeDateFmtISODot
			case '_':
				layout, fmtTag = "2006_01_02", shapeDateFmtISOUnder
			}
			if t, err := time.Parse(layout, s); err == nil {
				return ShapeBucketParsedDate{
					Kind:      shapeDateKindDay,
					FormatTag: fmtTag,
					TZOffsetM: shapeDateTZNaive,
					DayEpoch:  utcDayEpoch(t),
				}, true
			}
		}
	}
	if len(s) == 8 {
		allDig := true
		for i := 0; i < 8; i++ {
			if s[i] < '0' || s[i] > '9' {
				allDig = false
				break
			}
		}
		if allDig {
			if t, err := time.Parse("20060102", s); err == nil && t.Year() >= 1970 && t.Year() <= 2199 {
				return ShapeBucketParsedDate{
					Kind:      shapeDateKindDay,
					FormatTag: shapeDateFmtCompact,
					TZOffsetM: shapeDateTZNaive,
					DayEpoch:  utcDayEpoch(t),
				}, true
			}
		}
	}
	if t, hasHour, ok := dynamicval.ParseExtraDateForm(s); ok && !hasHour {
		return ShapeBucketParsedDate{
			Kind:      shapeDateKindDay,
			FormatTag: shapeDateFmtNamed,
			TZOffsetM: shapeDateTZNaive,
			DayEpoch:  utcDayEpoch(t),
		}, true
	}
	return ShapeBucketParsedDate{}, false
}

// ParseShapeBucketDate parses one date/datetime value into a 12-byte
// ShapeBucketParsedDate once at build (or live query) time.
func ParseShapeBucketDate(raw string, baseUnixSec int64) ShapeBucketParsedDate {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ShapeBucketParsedDate{Kind: shapeDateKindNone, TZOffsetM: shapeDateTZNaive}
	}
	if pd, ok := parseShapeBucketCalendarDate(trimmed); ok {
		return pd
	}
	// RFC3339 / RFC3339Nano / SQL space-separated timestamps.
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
	} {
		if t, err := time.Parse(layout, trimmed); err == nil {
			tzM := shapeDateTZNaive
			if strings.Contains(layout, "Z07") {
				_, offSec := t.Zone()
				tzM = int16(offSec / 60)
			}
			delta := clampInt32(t.Unix() - baseUnixSec)
			return ShapeBucketParsedDate{
				Kind:      shapeDateKindDateTime,
				FormatTag: shapeDateFmtDateTime,
				TZOffsetM: tzM,
				DayEpoch:  utcDayEpoch(t),
				UnixSec:   delta,
			}
		}
	}
	if t, hasHour, ok := dynamicval.ParseExtraDateForm(trimmed); ok {
		kind := shapeDateKindDay
		if hasHour {
			kind = shapeDateKindDateTime
		}
		return ShapeBucketParsedDate{
			Kind:      kind,
			FormatTag: shapeDateFmtNamed,
			TZOffsetM: shapeDateTZNaive,
			DayEpoch:  utcDayEpoch(t),
			UnixSec:   clampInt32(t.Unix() - baseUnixSec),
		}
	}
	return ShapeBucketParsedDate{Kind: shapeDateKindRaw, TZOffsetM: shapeDateTZNaive}
}

func utcDayEpoch(t time.Time) int32 {
	u := t.UTC()
	y, m, d := u.Date()
	return int32(time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Unix() / 86400)
}

func dayEpochInLoc(t time.Time, loc *time.Location) int32 {
	if loc == nil {
		return utcDayEpoch(t)
	}
	y, m, d := t.In(loc).Date()
	return int32(time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Unix() / 86400)
}

func clampInt32(v int64) int32 {
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	if v < math.MinInt32 {
		return math.MinInt32
	}
	return int32(v)
}

func formatDayEpochISO(dayEpoch int32) string {
	return time.Unix(int64(dayEpoch)*86400, 0).UTC().Format("2006-01-02")
}

// ClockDateZoneRankParsed computes the 3-tier dynamicval.ClockDateZoneRank
// by delegating directly to dynamicval.ClockDateZoneRank (which uses
// dynamicval.SameClockDateInKnownZones with opts.AppZone) rather than copying
// calendar-day or timezone-offset logic.
func ClockDateZoneRankParsed(recDate, liveDate ShapeBucketParsedDate, recAt, now time.Time, appZone *time.Location) uint8 {
	if recAt.IsZero() || now.IsZero() {
		return dynamicval.DateZoneRankKnownZone
	}
	if recDate.Kind != shapeDateKindDay || liveDate.Kind != shapeDateKindDay {
		return dynamicval.DateZoneRankKnownZone
	}
	return dynamicval.ClockDateZoneRank(
		formatDayEpochISO(recDate.DayEpoch),
		formatDayEpochISO(liveDate.DayEpoch),
		dynamicval.Options{
			RecordedAt: recAt,
			Now:        now,
			AppZone:    appZone,
		},
	)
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

	nameSlab    strings.Builder
	recs        []ShapeBucketRecMeta
	posUnsafe   []bool
	posIsDate   []bool
	posSawUUID  []bool
	posCaseSeen []uint8 // 0=unseen, 1=case-sensitive, 2=case-insensitive, 3=mixed(unsafe)
	posHashes   [][]uint64
	posRecIdxs  [][]uint32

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
		if b.posUnsafe[p] {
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
			b.posUnsafe[p] = true
			if len(b.posHashes[p]) > 0 {
				b.totalBytes -= int64(len(b.posHashes[p])) * 12
				b.posHashes[p] = nil
				b.posRecIdxs[p] = nil
			}
			continue
		}
		h, ok := CanonicalShapeBucketHash(sl)
		if !ok {
			b.posUnsafe[p] = true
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
	// that saw a UUID/ID token when uuidSafeNow() became false mid-cohort.
	uuidSafe := b.uuidSafeNow()
	if !uuidSafe {
		for p := 0; p < b.numSlots; p++ {
			if b.posSawUUID[p] && !b.posUnsafe[p] {
				b.posUnsafe[p] = true
				b.posHashes[p] = nil
				b.posRecIdxs[p] = nil
			}
		}
	}

	posIndexes := make([]shapeBucketPosIndex, b.numSlots)
	var posCaseInsensitive []bool
	var finalBytes int64
	nameSlab := b.nameSlab.String()
	finalBytes += int64(len(nameSlab))
	finalBytes += int64(len(b.recs)) * 24
	finalBytes += int64(len(b.undecidedRecs)) * 4

	for p := 0; p < b.numSlots; p++ {
		if b.posUnsafe[p] || len(b.posHashes[p]) == 0 {
			b.posHashes[p] = nil
			b.posRecIdxs[p] = nil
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

// canonicalQuerySlotHash aligns live slot case-folding with the cohort's
// built normalization on position p so Query and build never diverge.
func (idx *ShapeBucketIndex) canonicalQuerySlotHash(p int, liveSl ShapeBucketSlot) (uint64, bool) {
	if idx.posCaseInsensitive != nil && p < len(idx.posCaseInsensitive) && idx.posCaseInsensitive[p] {
		liveSl.CaseInsensitive = true
	} else if liveSl.CaseInsensitive && !liveSl.IsNullOrAbsent {
		// Cohort indexed position p case-sensitively, while live asks for
		// case-insensitive equivalence: skip position p rather than risking a
		// false refusal.
		return 0, false
	}
	return CanonicalShapeBucketHash(liveSl)
}

// Query narrows visible recordings in idx using safe non-date positions first
// (Condition a, b, c, f). If any safe non-date position has 0 matching visible
// recordings and idx.Complete && !idx.Truncated, returns NeverRecorded=true
// with zero disk loads and zero date evaluations.
func (idx *ShapeBucketIndex) Query(liveSlots []ShapeBucketSlot, opts ShapeBucketQueryOpts) ShapeBucketQueryResult {
	if idx == nil || !idx.Complete || idx.Truncated || idx.HasVariableArity {
		return ShapeBucketQueryResult{UseSlowPath: true}
	}
	if idx.NumRecs == 0 {
		return ShapeBucketQueryResult{NeverRecorded: true}
	}
	if len(liveSlots) != idx.NumSlots {
		return ShapeBucketQueryResult{UseSlowPath: true}
	}

	type matchedRange struct {
		pos     int
		lo, hi  int
		recIdxs []uint32
	}
	var ranges []matchedRange
	sigH := sha256.New()
	var sigBuf [12]byte

	for p := 0; p < idx.NumSlots; p++ {
		if idx.posUnsafe[p] || idx.posIsDate[p] {
			continue
		}
		liveSl := liveSlots[p]
		// Apply the same Condition (a)/(b) safety check on the live slot so an
		// uncertain or dynamic live value never triggers a false refusal.
		safe, _ := isShapeBucketSlotSafe(liveSl, idx.UUIDSafeInView)
		if !safe {
			continue
		}
		h, ok := idx.canonicalQuerySlotHash(p, liveSl)
		if !ok {
			continue
		}
		pi := &idx.posIndexes[p]
		lo, hi := findHashRange(pi.hashes, h)
		if lo == hi {
			if len(idx.undecidedRecs) == 0 {
				return ShapeBucketQueryResult{NeverRecorded: true}
			}
			// Must still inspect undecided recordings (never falsely refuse).
			cands := idx.filterVisibleRecs(idx.undecidedRecs, opts)
			if len(cands) == 0 {
				return ShapeBucketQueryResult{NeverRecorded: true}
			}
			return idx.finalizeSmallCandidates(cands, liveSlots, opts)
		}
		ranges = append(ranges, matchedRange{
			pos:     p,
			lo:      lo,
			hi:      hi,
			recIdxs: pi.recIdxs[lo:hi],
		})
		binary.LittleEndian.PutUint32(sigBuf[0:4], uint32(p))
		binary.LittleEndian.PutUint64(sigBuf[4:12], h)
		_, _ = sigH.Write(sigBuf[:])
	}

	var bucketSig [32]byte
	if len(ranges) > 0 {
		copy(bucketSig[:], sigH.Sum(nil))
	}

	if len(ranges) == 0 {
		// All slots are dates or unsafe (e.g., 6,000 recordings differing only
		// in date). If small, score inline; if giant, route to ClaimNextOrdered.
		if idx.NumRecs > shapeBucketSmallCandCutoff {
			return ShapeBucketQueryResult{
				GiantBucket: true,
				BucketSig:   bucketSig,
			}
		}
		all := make([]uint32, 0, idx.NumRecs)
		for i := 0; i < idx.NumRecs; i++ {
			if !idx.recMatchesOpts(uint32(i), opts) {
				continue
			}
			all = append(all, uint32(i))
		}
		if len(all) == 0 {
			return ShapeBucketQueryResult{NeverRecorded: true}
		}
		return idx.finalizeSmallCandidates(all, liveSlots, opts)
	}

	// Intersect smallest posting list first.
	sort.Slice(ranges, func(i, j int) bool {
		return len(ranges[i].recIdxs) < len(ranges[j].recIdxs)
	})

	// Fast check: if the smallest posting list is already giant (> cutoff) and
	// there is only 1 range (no further narrowing), avoid copying 6,000 uint32s
	// per caller and hand off directly to ClaimNextOrdered.
	if len(ranges) == 1 && len(ranges[0].recIdxs)+len(idx.undecidedRecs) > shapeBucketSmallCandCutoff {
		return ShapeBucketQueryResult{
			GiantBucket: true,
			BucketSig:   bucketSig,
		}
	}

	cur := ranges[0].recIdxs
	for ri := 1; ri < len(ranges) && len(cur) > 0; ri++ {
		cur = intersectSortedUint32(cur, ranges[ri].recIdxs)
	}
	if len(idx.undecidedRecs) > 0 {
		cur = unionSortedUint32(cur, idx.undecidedRecs)
	}
	if opts.ExcludeOutside || (opts.PresentPauseOnly && opts.HasCurPause && opts.CurPause >= 0) {
		cur = idx.filterVisibleRecs(cur, opts)
	}
	if len(cur) == 0 {
		return ShapeBucketQueryResult{NeverRecorded: true}
	}
	if len(cur) > shapeBucketSmallCandCutoff {
		return ShapeBucketQueryResult{
			GiantBucket: true,
			BucketSig:   bucketSig,
		}
	}
	// Copy out before sorting in place so we never mutate pi.recIdxs.
	out := make([]uint32, len(cur))
	copy(out, cur)
	res := idx.finalizeSmallCandidates(out, liveSlots, opts)
	res.BucketSig = bucketSig
	return res
}

func (idx *ShapeBucketIndex) recMatchesOpts(ri uint32, opts ShapeBucketQueryOpts) bool {
	if int(ri) >= len(idx.recs) {
		return false
	}
	r := idx.recs[ri]
	if opts.ExcludeOutside && r.Flags&ShapeBucketRecOutside != 0 {
		return false
	}
	if opts.PresentPauseOnly && opts.HasCurPause && opts.CurPause >= 0 && int(r.PauseIdx) != opts.CurPause {
		return false
	}
	return true
}

func (idx *ShapeBucketIndex) filterVisibleRecs(in []uint32, opts ShapeBucketQueryOpts) []uint32 {
	if !opts.ExcludeOutside && (!opts.PresentPauseOnly || !opts.HasCurPause || opts.CurPause < 0) {
		return in
	}
	var out []uint32
	for _, ri := range in {
		if idx.recMatchesOpts(ri, opts) {
			out = append(out, ri)
		}
	}
	return out
}

func (idx *ShapeBucketIndex) canRejectDateMismatch() bool {
	if len(idx.dateSlots) == 0 {
		return false
	}
	for _, raw := range idx.dateHasRaw {
		if raw {
			return false
		}
	}
	return true
}

func (idx *ShapeBucketIndex) filterDateMismatches(cands []uint32, liveDates []ShapeBucketParsedDate, opts ShapeBucketQueryOpts) []uint32 {
	if !opts.RejectDateMismatch || len(liveDates) == 0 || opts.Now.IsZero() || !idx.canRejectDateMismatch() {
		return cands
	}
	kept := make([]uint32, 0, len(cands))
	for _, ri := range cands {
		if idx.candidateDateZoneRank(ri, liveDates, opts) < dynamicval.DateZoneRankMismatch {
			kept = append(kept, ri)
		}
	}
	return kept
}

func (idx *ShapeBucketIndex) finalizeSmallCandidates(cands []uint32, liveSlots []ShapeBucketSlot, opts ShapeBucketQueryOpts) ShapeBucketQueryResult {
	liveDates := idx.parseLiveDates(liveSlots)
	cands = idx.filterDateMismatches(cands, liveDates, opts)
	if len(cands) == 0 {
		return ShapeBucketQueryResult{NeverRecorded: true}
	}
	if len(cands) <= 1 {
		return ShapeBucketQueryResult{Candidates: cands}
	}
	idx.sortCandidatesInPlace(cands, liveDates, opts)
	return ShapeBucketQueryResult{Candidates: cands}
}

func (idx *ShapeBucketIndex) parseLiveDates(liveSlots []ShapeBucketSlot) []ShapeBucketParsedDate {
	if len(idx.dateSlots) == 0 {
		return nil
	}
	out := make([]ShapeBucketParsedDate, len(idx.dateSlots))
	for p, ord := range idx.datePosOrdinals {
		if ord < 0 || p >= len(liveSlots) {
			continue
		}
		out[ord] = ParseShapeBucketDate(liveSlots[p].Value, idx.baseUnixSec)
	}
	return out
}

// candidateDateZoneRank returns the worst ClockDateZoneRank across all date
// slots for recIdx using pre-parsed 12-byte dates.
func (idx *ShapeBucketIndex) candidateDateZoneRank(recIdx uint32, liveDates []ShapeBucketParsedDate, opts ShapeBucketQueryOpts) uint8 {
	if len(liveDates) == 0 || opts.Now.IsZero() {
		return dynamicval.DateZoneRankKnownZone
	}
	recAt := idx.RecRecordedAt(recIdx)
	if recAt.IsZero() {
		return dynamicval.DateZoneRankKnownZone
	}
	worst := uint8(dynamicval.DateZoneRankKnownZone)
	for ord, liveD := range liveDates {
		if liveD.Kind != shapeDateKindDay {
			continue
		}
		if ord >= len(idx.dateSlots) || int(recIdx) >= len(idx.dateSlots[ord]) {
			continue
		}
		recD := idx.dateSlots[ord][recIdx]
		if recD.Kind != shapeDateKindDay {
			continue
		}
		if r := ClockDateZoneRankParsed(recD, liveD, recAt, opts.Now, opts.AppZone); r > worst {
			worst = r
			if worst >= dynamicval.DateZoneRankMismatch {
				return worst
			}
		}
	}
	return worst
}

func (idx *ShapeBucketIndex) loginTierOf(recIdx uint32, liveLogin uint64) uint8 {
	if liveLogin == 0 || int(recIdx) >= len(idx.recs) {
		return 0
	}
	recLogin := idx.recs[recIdx].LoginHash
	if recLogin == liveLogin {
		return 0
	}
	if recLogin == 0 {
		return 1
	}
	return 2
}

func (idx *ShapeBucketIndex) pauseTierOf(recIdx uint32, opts ShapeBucketQueryOpts) uint8 {
	if !opts.HasCurPause || opts.CurPause < 0 || int(recIdx) >= len(idx.recs) {
		return 0
	}
	rp := int(idx.recs[recIdx].PauseIdx)
	if rp == opts.CurPause {
		return 0
	}
	return 1
}

// sortCandidatesInPlace orders candidates strictly by:
//  1. login tier (same known > unknown > other known -- login before zone!)
//  2. ClockDateZoneRank (known zone 0 > other offset 1 > mismatch 2)
//  3. present pause first
//  4. recorded order (recIdx)
func (idx *ShapeBucketIndex) sortCandidatesInPlace(cands []uint32, liveDates []ShapeBucketParsedDate, opts ShapeBucketQueryOpts) {
	if len(cands) <= 1 {
		return
	}
	type scored struct {
		recIdx uint32
		key    uint64
	}
	buf := make([]scored, len(cands))
	for i, ri := range cands {
		lt := uint64(idx.loginTierOf(ri, opts.LoginHash))
		dz := uint64(idx.candidateDateZoneRank(ri, liveDates, opts))
		pt := uint64(idx.pauseTierOf(ri, opts))
		// Pack (loginTier:2 | dateZoneRank:2 | pauseTier:1 | recIdx:32) into uint64.
		buf[i] = scored{
			recIdx: ri,
			key:    (lt << 36) | (dz << 34) | (pt << 33) | uint64(ri),
		}
	}
	sort.Slice(buf, func(i, j int) bool {
		return buf[i].key < buf[j].key
	})
	for i := range buf {
		cands[i] = buf[i].recIdx
	}
}

func liveDateDayDistanceHash(liveDates []ShapeBucketParsedDate, now time.Time, appZone *time.Location) (uint64, int32) {
	nowDay := int32(0)
	utcDay := int32(0)
	if !now.IsZero() {
		nowDay = dayEpochInLoc(now, appZone)
		utcDay = utcDayEpoch(now)
	}
	h := sha256.New()
	var buf [12]byte
	for _, ld := range liveDates {
		buf[0] = ld.Kind
		buf[1] = ld.FormatTag
		binary.LittleEndian.PutUint16(buf[2:4], uint16(ld.TZOffsetM))
		dayDist := ld.DayEpoch - nowDay
		binary.LittleEndian.PutUint32(buf[4:8], uint32(dayDist))
		binary.LittleEndian.PutUint32(buf[8:12], uint32(utcDay))
		_, _ = h.Write(buf[:])
	}
	sum := h.Sum(nil)
	return binary.LittleEndian.Uint64(sum[:8]), nowDay
}

func appZoneValueKey(loc *time.Location, now time.Time) string {
	if loc == nil {
		return ""
	}
	ref := now
	if ref.IsZero() {
		ref = time.Unix(0, 0).UTC()
	}
	name, off := ref.In(loc).Zone()
	return fmt.Sprintf("%s|%s|%d", loc.String(), name, off)
}

func (idx *ShapeBucketIndex) buildRankEntryCandidates(liveSlots []ShapeBucketSlot, opts ShapeBucketQueryOpts) []uint32 {
	type matchedRange struct {
		recIdxs []uint32
	}
	var ranges []matchedRange
	for p := 0; p < idx.NumSlots; p++ {
		if idx.posUnsafe[p] || idx.posIsDate[p] || p >= len(liveSlots) {
			continue
		}
		liveSl := liveSlots[p]
		safe, _ := isShapeBucketSlotSafe(liveSl, idx.UUIDSafeInView)
		if !safe {
			continue
		}
		h, ok := idx.canonicalQuerySlotHash(p, liveSl)
		if !ok {
			continue
		}
		pi := &idx.posIndexes[p]
		lo, hi := findHashRange(pi.hashes, h)
		if lo == hi {
			if len(idx.undecidedRecs) == 0 {
				return nil
			}
			return idx.filterVisibleRecs(idx.undecidedRecs, opts)
		}
		ranges = append(ranges, matchedRange{recIdxs: pi.recIdxs[lo:hi]})
	}

	var cur []uint32
	if len(ranges) == 0 {
		cur = make([]uint32, 0, idx.NumRecs)
		for i := 0; i < idx.NumRecs; i++ {
			if !idx.recMatchesOpts(uint32(i), opts) {
				continue
			}
			cur = append(cur, uint32(i))
		}
	} else {
		sort.Slice(ranges, func(i, j int) bool {
			return len(ranges[i].recIdxs) < len(ranges[j].recIdxs)
		})
		cur = ranges[0].recIdxs
		for ri := 1; ri < len(ranges) && len(cur) > 0; ri++ {
			cur = intersectSortedUint32(cur, ranges[ri].recIdxs)
		}
		if len(idx.undecidedRecs) > 0 {
			cur = unionSortedUint32(cur, idx.undecidedRecs)
		}
		if opts.ExcludeOutside || (opts.PresentPauseOnly && opts.HasCurPause && opts.CurPause >= 0) {
			cur = idx.filterVisibleRecs(cur, opts)
		}
		cp := make([]uint32, len(cur))
		copy(cp, cur)
		cur = cp
	}
	liveDates := idx.parseLiveDates(liveSlots)
	cur = idx.filterDateMismatches(cur, liveDates, opts)
	idx.sortCandidatesInPlace(cur, liveDates, opts)
	return cur
}

func (idx *ShapeBucketIndex) getOrBuildRankEntry(
	ctx context.Context,
	bucketSig [32]byte,
	liveSlots []ShapeBucketSlot,
	opts ShapeBucketQueryOpts,
) (*shapeBucketRankEntry, error) {
	liveDates := idx.parseLiveDates(liveSlots)
	ldHash, liveDay := liveDateDayDistanceHash(liveDates, opts.Now, opts.AppZone)
	curPause := int16(-1)
	if opts.HasCurPause && opts.CurPause >= math.MinInt16 && opts.CurPause <= math.MaxInt16 {
		curPause = int16(opts.CurPause)
	}
	rk := shapeBucketRankKey{
		bucketSig:          bucketSig,
		liveDateHash:       ldHash,
		liveDayUTC:         liveDay,
		appZoneKey:         appZoneValueKey(opts.AppZone, opts.Now),
		loginHash:          opts.LoginHash,
		curPause:           curPause,
		hasCurPause:        opts.HasCurPause,
		presentPauseOnly:   opts.PresentPauseOnly,
		excludeOut:         opts.ExcludeOutside,
		rejectDateMismatch: opts.RejectDateMismatch,
	}

	idx.rankMu.Lock()
	if e, ok := idx.rankEntries[rk]; ok {
		idx.rankMu.Unlock()
		return e, nil
	}
	if inFlight, ok := idx.rankInFlight[rk]; ok {
		idx.rankMu.Unlock()
		if opts.Stats != nil {
			opts.Stats.SingleflightWaits.Add(1)
		}
		if ctx != nil {
			select {
			case <-inFlight.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		} else {
			<-inFlight.done
		}
		return inFlight.entry, nil
	}
	call := &shapeBucketRankCall{done: make(chan struct{})}
	if idx.rankInFlight == nil {
		idx.rankInFlight = make(map[shapeBucketRankKey]*shapeBucketRankCall, 4)
	}
	idx.rankInFlight[rk] = call
	idx.rankMu.Unlock()

	published := false
	defer func() {
		if !published {
			idx.rankMu.Lock()
			if idx.rankInFlight[rk] == call {
				delete(idx.rankInFlight, rk)
			}
			idx.rankMu.Unlock()
			close(call.done)
		}
	}()

	// Rank outside every lock.
	if opts.Stats != nil {
		opts.Stats.RankPasses.Add(1)
	}
	ordered := idx.buildRankEntryCandidates(liveSlots, opts)
	words := (len(ordered) + 63) / 64
	entry := &shapeBucketRankEntry{
		ordered:      clipUint32(ordered),
		spentBits:    make([]atomic.Uint64, words),
		inFlightBits: make([]atomic.Uint64, words),
	}

	entryBytes := int64(len(entry.ordered))*4 + int64(len(entry.spentBits)+len(entry.inFlightBits))*8 + 64
	idx.rankMu.Lock()
	if idx.rankEntries == nil {
		idx.rankEntries = make(map[shapeBucketRankKey]*shapeBucketRankEntry, 4)
	}
	for len(idx.rankOrder) > 0 && (len(idx.rankOrder) >= shapeBucketMaxRankEntries || idx.rankBytes+entryBytes > shapeBucketMaxRankBytes) {
		evict := idx.rankOrder[0]
		idx.rankOrder = idx.rankOrder[1:]
		if old, ok := idx.rankEntries[evict]; ok {
			oldBytes := int64(len(old.ordered))*4 + int64(len(old.spentBits)+len(old.inFlightBits))*8 + 64
			idx.rankBytes -= oldBytes
			if idx.rankBytes < 0 {
				idx.rankBytes = 0
			}
			delete(idx.rankEntries, evict)
		}
	}
	idx.rankEntries[rk] = entry
	idx.rankOrder = append(idx.rankOrder, rk)
	idx.rankBytes += entryBytes
	call.entry = entry
	if idx.rankInFlight[rk] == call {
		delete(idx.rankInFlight, rk)
	}
	published = true
	idx.rankMu.Unlock()
	close(call.done)
	return entry, nil
}

// ClaimNextOrdered handles giant single buckets (e.g. 6,000 recordings
// differing only in date, or 200 concurrent callers claiming the recorded call
// with today's date, or 200 bare-receipt / between-tests data writes with a new
// UUID): ranks candidates ONCE via singleflight under a value-only key and
// hands each concurrent caller the next unused recording in O(1) amortized via
// lock-free spent/inFlight bitsets.
//
// Between-tests data writes should set opts.PresentPauseOnly = true (and/or
// check meta.PauseIdx == curPause in tryClaim, returning ShapeBucketClaimStop
// if outside the present pause) so writes never cross pauses. Repeatable reads
// that should not permanently burn spentBits may return
// ShapeBucketClaimWonKeepUnspent.
//
// isSpent is checked on recording name metadata BEFORE tryClaim loads or
// admits the mock from disk.
func (idx *ShapeBucketIndex) ClaimNextOrdered(
	ctx context.Context,
	bucketSig [32]byte,
	liveSlots []ShapeBucketSlot,
	opts ShapeBucketQueryOpts,
	isSpent func(name string) bool,
	tryClaim func(recIdx uint32, name string, meta ShapeBucketRecMeta) (ShapeBucketClaimStatus, error),
) (won bool, wonRecIdx uint32, err error) {
	if idx == nil || !idx.Complete || idx.Truncated || tryClaim == nil {
		return false, 0, nil
	}
	entry, err := idx.getOrBuildRankEntry(ctx, bucketSig, liveSlots, opts)
	if err != nil || entry == nil || len(entry.ordered) == 0 {
		return false, 0, err
	}

	n := len(entry.ordered)
	markSpent := func(pos int) {
		w := pos >> 6
		bit := uint64(1) << uint(pos&63)
		for {
			old := entry.spentBits[w].Load()
			if old&bit != 0 {
				break
			}
			if entry.spentBits[w].CompareAndSwap(old, old|bit) {
				break
			}
		}
		// Advance headIdx monotonically across contiguous spent prefix.
		for {
			h := int(entry.headIdx.Load())
			if h >= n {
				return
			}
			hw := h >> 6
			hbit := uint64(1) << uint(h&63)
			if entry.spentBits[hw].Load()&hbit == 0 {
				return
			}
			entry.headIdx.CompareAndSwap(int64(h), int64(h+1))
		}
	}

	tryAcquireInFlight := func(pos int) bool {
		w := pos >> 6
		bit := uint64(1) << uint(pos&63)
		for {
			old := entry.inFlightBits[w].Load()
			if old&bit != 0 {
				return false
			}
			if entry.inFlightBits[w].CompareAndSwap(old, old|bit) {
				return true
			}
		}
	}

	releaseInFlight := func(pos int) {
		w := pos >> 6
		bit := uint64(1) << uint(pos&63)
		for {
			old := entry.inFlightBits[w].Load()
			if old&bit == 0 {
				return
			}
			if entry.inFlightBits[w].CompareAndSwap(old, old&^bit) {
				return
			}
		}
	}

	for pass := 0; pass < 2; pass++ {
		start := int(entry.headIdx.Load())
		if start >= n {
			return false, 0, nil
		}
		sawInFlight := false
		for pos := start; pos < n; pos++ {
			if ctx != nil && ctx.Err() != nil {
				return false, 0, ctx.Err()
			}
			w := pos >> 6
			bit := uint64(1) << uint(pos&63)
			if entry.spentBits[w].Load()&bit != 0 {
				continue
			}
			if !tryAcquireInFlight(pos) {
				sawInFlight = true
				continue
			}
			// Re-check spent after acquiring inFlight.
			if entry.spentBits[w].Load()&bit != 0 {
				releaseInFlight(pos)
				continue
			}
			ri := entry.ordered[pos]
			name := idx.RecName(ri)
			if isSpent != nil && name != "" && isSpent(name) {
				markSpent(pos)
				releaseInFlight(pos)
				continue
			}
			status, cerr := tryClaim(ri, name, idx.recs[ri])
			if cerr != nil {
				releaseInFlight(pos)
				return false, 0, cerr
			}
			switch status {
			case ShapeBucketClaimWon:
				markSpent(pos)
				releaseInFlight(pos)
				return true, ri, nil
			case ShapeBucketClaimWonKeepUnspent:
				releaseInFlight(pos)
				return true, ri, nil
			case ShapeBucketClaimAlreadySpent:
				markSpent(pos)
				releaseInFlight(pos)
			case ShapeBucketClaimSkipCaller:
				releaseInFlight(pos)
			case ShapeBucketClaimStop:
				releaseInFlight(pos)
				return false, 0, nil
			}
		}
		if !sawInFlight {
			break
		}
	}
	return false, 0, nil
}

// ProbeDateDayRange returns the recIdxs in date slot p whose pre-parsed
// DayEpoch lies in [minDay, maxDay] inclusive (binary search, O(log N)).
// Useful when callers want to probe only liveDay - clockShift +- 1 on an
// all-date-only cohort.
func (idx *ShapeBucketIndex) ProbeDateDayRange(slotPos int, minDay, maxDay int32) []uint32 {
	if idx == nil || slotPos < 0 || slotPos >= len(idx.datePosOrdinals) || minDay > maxDay {
		return nil
	}
	ord := idx.datePosOrdinals[slotPos]
	if ord < 0 || ord >= len(idx.dateDayIndexes) {
		return nil
	}
	di := &idx.dateDayIndexes[ord]
	lo := sort.Search(len(di.dayEpochs), func(i int) bool { return di.dayEpochs[i] >= minDay })
	hi := sort.Search(len(di.dayEpochs), func(i int) bool { return di.dayEpochs[i] > maxDay })
	if lo >= hi {
		return nil
	}
	out := make([]uint32, hi-lo)
	copy(out, di.recIdxs[lo:hi])
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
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

type shapeBucketFallbackSlot[R any] struct{}

type shapeBucketFallbackCall[R any] struct {
	done chan struct{}
	res  R
	err  error
}

type shapeBucketFallbackCoalescer[R any] struct {
	mu       sync.Mutex
	hooked   bool
	inFlight map[[32]byte]*shapeBucketFallbackCall[R]
}

func (fc *shapeBucketFallbackCoalescer[R]) clear() {
	fc.mu.Lock()
	fc.hooked = false
	fc.inFlight = nil
	fc.mu.Unlock()
}

func (fc *shapeBucketFallbackCoalescer[R]) armWhenRestaged(base MockMemDb) {
	fc.mu.Lock()
	if fc.hooked {
		fc.mu.Unlock()
		return
	}
	fc.hooked = true
	fc.mu.Unlock()
	WhenRestaged(base, shapeBucketFallbackSlot[R]{}, func() {
		fc.clear()
	})
}

// RunShapeBucketSharedFallback runs a singleflight-coalesced fallback pass when
// a ShapeBucketIndex was truncated (Condition d), ensuring 200 concurrent
// callers with the same (kind, shape, live-day-distance, view) share ONE pass
// bounded by AcquireShapeScanStreamSlot instead of 200 concurrent walks. Never
// caches results across calls and never puts a pointer in the coalescing key.
func RunShapeBucketSharedFallback[R any](
	ctx context.Context,
	db MockMemDb,
	kind models.Kind,
	shapeKey string,
	liveSlots []ShapeBucketSlot,
	now time.Time,
	appZone *time.Location,
	stats *ShapeBucketStats,
	run func(ctx context.Context) (R, error),
) (R, bool, error) {
	var zero R
	if run == nil {
		return zero, false, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return zero, false, ctx.Err()
	}
	base := unwrapShapeScanBase(db)
	if base == nil {
		res, err := run(ctx)
		return res, false, err
	}
	raw, kept := Keep(base, shapeBucketFallbackSlot[R]{}, func() any {
		return &shapeBucketFallbackCoalescer[R]{}
	})
	if !kept {
		res, err := run(ctx)
		return res, false, err
	}
	fc, ok := raw.(*shapeBucketFallbackCoalescer[R])
	if !ok || fc == nil {
		res, err := run(ctx)
		return res, false, err
	}
	fc.armWhenRestaged(base)

	fk := buildFallbackCoalesceKey(db, base, kind, shapeKey, liveSlots, now, appZone)
	for round := 0; round <= maxShapeScanWaitRetries; round++ {
		fc.mu.Lock()
		if inFlight, exists := fc.inFlight[fk]; exists {
			fc.mu.Unlock()
			if stats != nil {
				stats.SingleflightWaits.Add(1)
			}
			if ctx != nil {
				select {
				case <-inFlight.done:
				case <-ctx.Done():
					return zero, false, ctx.Err()
				}
			} else {
				<-inFlight.done
			}
			if ctx != nil && ctx.Err() != nil {
				return zero, false, ctx.Err()
			}
			if inFlight.err != nil {
				// Do not poison healthy waiters with a cancelled/errored leader;
				// retry so a healthy waiter can lead.
				continue
			}
			return inFlight.res, true, nil
		}
		call := &shapeBucketFallbackCall[R]{done: make(chan struct{})}
		if fc.inFlight == nil {
			fc.inFlight = make(map[[32]byte]*shapeBucketFallbackCall[R], 4)
		}
		fc.inFlight[fk] = call
		fc.mu.Unlock()

		var (
			res       R
			err       error
			published bool
		)
		func() {
			defer func() {
				if !published {
					fc.mu.Lock()
					if fc.inFlight != nil && fc.inFlight[fk] == call {
						delete(fc.inFlight, fk)
					}
					if call.err == nil {
						call.err = context.Canceled
					}
					fc.mu.Unlock()
					close(call.done)
				}
			}()
			rel, acquired := AcquireShapeScanStreamSlot(ctx, db, kind, shapeBucketFallbackSlots)
			if !acquired {
				err = ctx.Err()
				call.err = err
				return
			}
			defer rel()
			if stats != nil {
				stats.FallbackPasses.Add(1)
			}
			res, err = run(ctx)
			fc.mu.Lock()
			call.res = res
			call.err = err
			if fc.inFlight != nil && fc.inFlight[fk] == call {
				delete(fc.inFlight, fk)
			}
			published = true
			fc.mu.Unlock()
			close(call.done)
		}()
		return res, false, err
	}
	rel, acquired := AcquireShapeScanStreamSlot(ctx, db, kind, shapeBucketFallbackSlots)
	if !acquired {
		return zero, false, ctx.Err()
	}
	defer rel()
	if stats != nil {
		stats.FallbackPasses.Add(1)
	}
	res, err := run(ctx)
	return res, false, err
}

func buildFallbackCoalesceKey(db, base MockMemDb, kind models.Kind, shapeKey string, liveSlots []ShapeBucketSlot, now time.Time, appZone *time.Location) [32]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(kind))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(shapeKey))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(DynamicScopeKeyOf(db)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(appZoneValueKey(appZone, now)))

	recGen, hasRec := RecordedSetGenOf(db)
	if (!hasRec || recGen == 0) && base != nil && base != db {
		recGen, hasRec = RecordedSetGenOf(base)
	}
	stageEpoch, hasEpoch := StagingEpochOf(db)
	if (!hasEpoch || stageEpoch == 0) && base != nil && base != db {
		stageEpoch, hasEpoch = StagingEpochOf(base)
	}
	stageGen, hasStage, outsideRev, hasOutRev := captureShapeScanKindCoords(db, kind, true)
	curPause, _, hasPause := CurrentPauseIndex(db)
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
	var pbuf [76]byte
	binary.LittleEndian.PutUint64(pbuf[0:8], recGen)
	binary.LittleEndian.PutUint64(pbuf[8:16], models.MockRulesGeneration())
	binary.LittleEndian.PutUint64(pbuf[16:24], stageEpoch)
	binary.LittleEndian.PutUint64(pbuf[24:32], stageGen)
	binary.LittleEndian.PutUint64(pbuf[32:40], outsideRev)
	binary.LittleEndian.PutUint64(pbuf[40:48], uint64(ws))
	binary.LittleEndian.PutUint64(pbuf[48:56], uint64(we))
	binary.LittleEndian.PutUint32(pbuf[56:60], uint32(curPause))
	if hasPause {
		pbuf[60] = 1
	}
	if hasRec {
		pbuf[61] |= 1
	}
	if hasEpoch {
		pbuf[61] |= 2
	}
	if hasStage {
		pbuf[61] |= 4
	}
	if hasOutRev {
		pbuf[61] |= 8
	}
	if sv, ok := SequenceViewOf(db); ok && sv.Test != "" {
		pbuf[62] = 1
		_, _ = h.Write([]byte(sv.Test))
	}
	if OutsideTestView(db) {
		pbuf[63] = 1
	}
	if MarkCallRound(db).BeforeFirstTest() {
		pbuf[64] = 1
	}
	nowDay := int32(0)
	utcDay := int32(0)
	if !now.IsZero() {
		nowDay = dayEpochInLoc(now, appZone)
		utcDay = utcDayEpoch(now)
	}
	binary.LittleEndian.PutUint32(pbuf[68:72], uint32(nowDay))
	binary.LittleEndian.PutUint32(pbuf[72:76], uint32(utcDay))
	_, _ = h.Write(pbuf[:76])

	var sbuf [12]byte
	for _, sl := range liveSlots {
		if sl.Class == ShapeBucketSlotDate || shapeBucketValueHasDateHint(strings.TrimSpace(sl.Value)) {
			pd := ParseShapeBucketDate(sl.Value, 0)
			sbuf[0] = 'D'
			sbuf[1] = pd.Kind
			sbuf[2] = pd.FormatTag
			binary.LittleEndian.PutUint32(sbuf[4:8], uint32(pd.DayEpoch-nowDay))
			_, _ = h.Write(sbuf[:8])
			continue
		}
		if hv, ok := CanonicalShapeBucketHash(sl); ok {
			sbuf[0] = 'V'
			binary.LittleEndian.PutUint64(sbuf[4:12], hv)
			_, _ = h.Write(sbuf[:12])
		} else {
			_, _ = h.Write([]byte{'X', 0})
			_, _ = h.Write([]byte(sl.Value))
		}
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func findHashRange(hashes []uint64, target uint64) (lo, hi int) {
	lo = sort.Search(len(hashes), func(i int) bool { return hashes[i] >= target })
	if lo >= len(hashes) || hashes[lo] != target {
		return lo, lo
	}
	hi = lo + 1
	for hi < len(hashes) && hashes[hi] == target {
		hi++
	}
	return lo, hi
}

func intersectSortedUint32(a, b []uint32) []uint32 {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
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

func unionSortedUint32(a, b []uint32) []uint32 {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	out := make([]uint32, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if a[i] == b[j] {
			out = append(out, a[i])
			i++
			j++
		} else if a[i] < b[j] {
			out = append(out, a[i])
			i++
		} else {
			out = append(out, b[j])
			j++
		}
	}
	out = append(out, a[i:]...)
	out = append(out, b[j:]...)
	return out
}
