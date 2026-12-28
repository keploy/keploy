package integrations

import (
	"hash/fnv"
	"math"
	"strconv"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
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
