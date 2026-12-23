// Package dynamicval provides the single shared closed-allowlist matcher for
// per-run dynamic values across all Keploy protocol parsers (HTTP/1.1, HTTP/2,
// gRPC, MongoDB, SQL, Redis, Kafka, generic).
//
// Design rule:
//   - Values that genuinely change on every run by nature (UUID with/without
//     dashes, ULID, ObjectID, KSUID, >=16-char hex span/nonce IDs with digits
//     and hex letters, structured IDs wrapped with identical prefix/suffix such
//     as "<uuid>.json" or "user/<oid>/avatar", high-entropy opaque tokens
//     >= 20 chars not sent in clear elsewhere, timestamps matching the same
//     relative clock offset or today's plain date, and standard correlation/
//     tracing headers) are matched only when EVERY differing field of a
//     candidate fits the allowlist.
//   - Plain business values (amounts, phone numbers, order numbers, version
//     strings, dates of birth, plain strings, enums, booleans, static dates,
//     short tokens < 20 chars, or values sent in clear elsewhere) NEVER match
//     and remain strict misses.
package dynamicval

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// MinOpaqueTokenLen is the strict minimum length for a generic
	// high-entropy opaque token (non-UUID/ULID/ObjectID/KSUID/hex-ID).
	MinOpaqueTokenLen = 20

	// MaxOpaqueTokenLen bounds generic opaque token scanning.
	MaxOpaqueTokenLen = 256

	// MinOpaqueTokenEntropy is the minimum Shannon entropy (bits/char) for a
	// generic opaque token.
	MinOpaqueTokenEntropy = 3.2

	// MinHexIDLen is the minimum length for a hex span ID / 8-byte nonce.
	MinHexIDLen = 16

	// MaxHexIDLen bounds hex ID matching (up to 64 hex chars / 256-bit trace).
	MaxHexIDLen = 64

	// DefaultClockWindow is the default maximum distance between a recorded
	// timestamp and Options.RecordedAt, and between a live timestamp and
	// Options.Now, for direct near-clock checks. Kept tight (30s) so sub-hour
	// TTL/expiry regressions (e.g. +5m -> +55m or +30m -> -30m) are never
	// masked as near-clock matches.
	DefaultClockWindow = 30 * time.Second

	// DefaultOffsetTolerance is the allowed drift between (liveTime - Now) and
	// (recTime - RecordedAt) so relative-offset timestamps like "expires in 24h"
	// or "since 30 days" match while fixed dates (dates of birth, static
	// deadlines, or changed TTLs) stay rejected.
	DefaultOffsetTolerance = 10 * time.Second

	// maxRelativeEpochAge caps how far a numeric epoch (sec/ms/us/ns/decimal)
	// may sit from RecordedAt/Now when matching by relative offset, preventing
	// plain 10-digit numbers from decades ago from ever matching even if a
	// replay runs seconds after a record.
	maxRelativeEpochAge = 366 * 24 * time.Hour
)

// Kind identifies which closed-allowlist class matched both recorded and live
// values.
type Kind string

const (
	KindNone              Kind = ""
	KindUUID              Kind = "uuid"
	KindULID              Kind = "ulid"
	KindObjectID          Kind = "objectid"
	KindKSUID             Kind = "ksuid"
	KindHexID             Kind = "hex_id"
	KindPrefixedID        Kind = "prefixed_id"
	KindOpaqueToken       Kind = "opaque_token"
	KindTimestamp         Kind = "timestamp"
	KindCorrelationHeader Kind = "correlation_header"
)

// Options supplies the per-call context required for timestamp proximity and
// clear-value checks.
type Options struct {
	// RecordedAt is the recording's timestamp (e.g. mock.Spec.ReqTimestampMock).
	// If zero, MatchTimestamp / timestamp matching always returns false so a
	// plain 10-digit number or static date can never match without a recording
	// clock anchor.
	RecordedAt time.Time

	// Now is the replay clock. If zero, time.Now() is used.
	Now time.Time

	// ClockWindow bounds |recTime - RecordedAt| and |liveTime - Now| for
	// near-clock matches. If <= 0, DefaultClockWindow (1h) is used.
	ClockWindow time.Duration

	// SeenClear, when non-nil, reports whether liveVal was already observed in
	// clear elsewhere in the replay run (e.g. an earlier request's static field).
	// When true, generic KindOpaqueToken is refused because the value is
	// application data rather than a per-run nonce.
	SeenClear func(liveVal string) bool

	// RecClearCount, when non-nil, returns how many times recVal appeared in
	// clear across the recorded request. A count > 1 refuses KindOpaqueToken.
	RecClearCount func(recVal string) int

	// LiveClearCount, when non-nil, returns how many times liveVal appeared in
	// clear across the live request. A count > 1 refuses KindOpaqueToken.
	LiveClearCount func(liveVal string) int
}

// correlationHeaders is the closed allowlist of standard request-ID and
// distributed-tracing headers.
var correlationHeaders = map[string]bool{
	"x-request-id":     true,
	"x-correlation-id": true,
	"x-trace-id":       true,
	"traceparent":      true,
	"tracestate":       true,
	"x-amzn-trace-id":  true,
	"x-b3-traceid":     true,
	"x-b3-spanid":      true,
	"idempotency-key":  true,
}

// credentialHeaders is the closed allowlist of credential headers:
// when BOTH recorded and live requests carry the header with a non-empty value,
// the value difference is ignored; absence on either side remains a strict miss.
var credentialHeaders = map[string]bool{
	"authorization":       true,
	"proxy-authorization": true,
	"x-api-key":           true,
	"api-key":             true,
	"x-auth-token":        true,
	"cookie":              true,
}

// IsCorrelationHeader reports whether headerName (case-insensitive) is in the
// closed correlation/tracing header allowlist.
func IsCorrelationHeader(headerName string) bool {
	return correlationHeaders[strings.ToLower(strings.TrimSpace(headerName))]
}

// IsCredentialHeader reports whether headerName (case-insensitive) is in the
// closed credential header list.
func IsCredentialHeader(headerName string) bool {
	return credentialHeaders[strings.ToLower(strings.TrimSpace(headerName))]
}

// MatchValue reports whether recVal and liveVal (non-empty and distinct)
// belong to the SAME closed per-run dynamic class: structured ID, wrapped/
// prefixed/suffixed structured ID, >=16-char hex ID (with digits and hex
// letters), high-entropy opaque token (>= 20 chars, not seen in clear
// elsewhere), or timestamp matching the clock / relative clock offset.
func MatchValue(recVal, liveVal string, opts Options) (Kind, bool) {
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return KindNone, false
	}
	if kind, ok := MatchIDOrToken(recVal, liveVal, opts); ok {
		return kind, true
	}
	if MatchTimestamp(recVal, liveVal, opts) {
		return KindTimestamp, true
	}
	return KindNone, false
}

// MatchIDOrToken checks only ID and opaque-token forms (no timestamps), e.g.
// for URL path segments or ID fields.
func MatchIDOrToken(recVal, liveVal string, opts Options) (Kind, bool) {
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return KindNone, false
	}
	if kind, ok := matchBareStructuredID(recVal, liveVal); ok {
		return kind, true
	}
	if IsPrefixedStructuredID(recVal, liveVal) {
		return KindPrefixedID, true
	}
	// Never downgrade a structured ID (or wrapped structured ID with a
	// different prefix/suffix, e.g. ord_<id> vs inv_<id>, or UUID vs ObjectID)
	// into a generic high-entropy opaque token.
	if isAnyStructuredID(recVal) || isAnyStructuredID(liveVal) {
		return KindNone, false
	}
	if IsHighEntropyOpaqueToken(recVal) && IsHighEntropyOpaqueToken(liveVal) {
		if opts.LiveClearCount != nil && opts.LiveClearCount(liveVal) > 1 {
			return KindNone, false
		}
		if opts.RecClearCount != nil && opts.RecClearCount(recVal) > 1 {
			return KindNone, false
		}
		if opts.SeenClear != nil && opts.SeenClear(liveVal) {
			return KindNone, false
		}
		return KindOpaqueToken, true
	}
	return KindNone, false
}

func matchBareStructuredID(recVal, liveVal string) (Kind, bool) {
	if IsUUID(recVal) && IsUUID(liveVal) {
		return KindUUID, true
	}
	if IsUUIDNoDash(recVal) && IsUUIDNoDash(liveVal) {
		return KindUUID, true
	}
	if IsULID(recVal) && IsULID(liveVal) {
		return KindULID, true
	}
	if IsObjectID(recVal) && IsObjectID(liveVal) {
		return KindObjectID, true
	}
	if IsKSUID(recVal) && IsKSUID(liveVal) {
		return KindKSUID, true
	}
	if len(recVal) == len(liveVal) && IsHexID(recVal) && IsHexID(liveVal) {
		return KindHexID, true
	}
	return KindNone, false
}

// MatchHeader checks a header value pair (case-insensitive headerName):
//   - "date" requires MatchTimestamp.
//   - Standard correlation/tracing headers accept W3C/AWS/B3 trace formats or
//     MatchIDOrToken.
//   - Any other header falls through to MatchValue.
//
// Callers enforcing the credential-header guard check
// IsCredentialHeader separately when both sides are present and non-empty.
func MatchHeader(headerName, recVal, liveVal string, opts Options) (Kind, bool) {
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return KindNone, false
	}
	hdrLower := strings.ToLower(strings.TrimSpace(headerName))
	if hdrLower == "date" {
		if MatchTimestamp(recVal, liveVal, opts) {
			return KindTimestamp, true
		}
		return KindNone, false
	}
	if correlationHeaders[hdrLower] {
		if isCorrelationTraceValue(hdrLower, recVal, liveVal) {
			return KindCorrelationHeader, true
		}
		if kind, ok := MatchIDOrToken(recVal, liveVal, opts); ok {
			return kind, true
		}
		return KindNone, false
	}
	return MatchValue(recVal, liveVal, opts)
}

// MatchTimestamp reports whether recVal and liveVal parse as the SAME
// timestamp format and satisfy either:
//   - Plain date ("2006-01-02"): ONLY when recVal is today at opts.RecordedAt
//     AND liveVal is today at opts.Now (rejecting static dates / dates of birth).
//   - Full date-time / epoch (RFC3339/Nano, HTTP-date, SQL/Python naive
//     datetime "2006-01-02 15:04:05[.ffffff]", Unix sec/ms/us/ns, or decimal
//     Unix seconds like time.time()):
//     1) Same relative offset from clock:
//     |(liveTime - now) - (recTime - recordedAt)| <= DefaultOffsetTolerance
//     (so "expires in 24h" and "since 30 days" pass while a real other
//     date or changed TTL fails; numeric epochs also require recTime
//     within maxRelativeEpochAge of recordedAt so plain 10-digit numbers
//     from decades ago never match), OR
//     2) Both near their respective clocks within opts.ClockWindow.
func MatchTimestamp(recVal, liveVal string, opts Options) bool {
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return false
	}
	if opts.RecordedAt.IsZero() {
		return false
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	if isPlainDate(recVal) && isPlainDate(liveVal) {
		return isDateOnDay(recVal, opts.RecordedAt) && isDateOnDay(liveVal, now)
	}
	window := opts.ClockWindow
	if window <= 0 {
		window = DefaultClockWindow
	}
	recTime, recFmt := parseTimestamp(recVal, opts.RecordedAt.Location())
	liveTime, liveFmt := parseTimestamp(liveVal, now.Location())
	if recFmt == tsFormatNone || recFmt != liveFmt {
		return false
	}
	recOffset := recTime.Sub(opts.RecordedAt)
	liveOffset := liveTime.Sub(now)
	// 1. Direct near-clock match (within ClockWindow of both anchors).
	if absDuration(recOffset) <= window && absDuration(liveOffset) <= window {
		return true
	}
	// 2. Relative-offset match ("expires in 24h", "since 30 days"):
	//    live - now == recorded - recordedAt within DefaultOffsetTolerance.
	if isNumericEpochFormat(recFmt) && absDuration(recOffset) > maxRelativeEpochAge {
		return false
	}
	if absDuration(liveOffset-recOffset) <= DefaultOffsetTolerance {
		return true
	}
	return false
}

// IsUUID reports whether s is an RFC 4122 UUID (8-4-4-4-12 hex).
func IsUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		switch i {
		case 8, 13, 18, 23:
			if s[i] != '-' {
				return false
			}
		default:
			if !isHexByte(s[i]) {
				return false
			}
		}
	}
	return true
}

// IsUUIDNoDash reports whether s is a 32-hex-character UUID without dashes
// (requiring both digits and hex letters, not all identical).
func IsUUIDNoDash(s string) bool {
	return len(s) == 32 && isMixedHex(s)
}

// IsULID reports whether s is a 26-character Crockford base32 ULID.
func IsULID(s string) bool {
	if len(s) != 26 || s[0] < '0' || s[0] > '7' {
		return false
	}
	hasDigit, hasAlpha := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			hasDigit = true
		case (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z'):
			u := c
			if u >= 'a' {
				u -= 'a' - 'A'
			}
			if u == 'I' || u == 'L' || u == 'O' || u == 'U' {
				return false
			}
			hasAlpha = true
		default:
			return false
		}
	}
	return hasDigit && hasAlpha && shannonEntropy(s) >= 2.8
}

// IsObjectID reports whether s is a non-trivial 24-hex MongoDB ObjectID.
func IsObjectID(s string) bool {
	return len(s) == 24 && isMixedHex(s)
}

// IsHexID reports whether s is a hex identifier (span ID, 8-byte nonce, trace
// ID) of length 16..64 containing BOTH digits and hex letters (a-f/A-F), not
// all identical. Pure decimal numbers and pure alphabetic words return false.
func IsHexID(s string) bool {
	if len(s) < MinHexIDLen || len(s) > MaxHexIDLen {
		return false
	}
	return isMixedHex(s)
}

func isMixedHex(s string) bool {
	if len(s) == 0 {
		return false
	}
	hasDigit, hasHexAlpha := false, false
	first := s[0]
	allSame := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !isHexByte(c) {
			return false
		}
		if c != first {
			allSame = false
		}
		if c >= '0' && c <= '9' {
			hasDigit = true
		} else {
			hasHexAlpha = true
		}
	}
	return !allSame && hasDigit && hasHexAlpha
}

// IsKSUID reports whether s is a 27-character base62 KSUID.
func IsKSUID(s string) bool {
	if len(s) != 27 {
		return false
	}
	var hasLower, hasUpper, hasDigit bool
	for i := 0; i < 27; i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			hasDigit = true
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		default:
			return false
		}
	}
	return boolCount(hasLower, hasUpper, hasDigit) >= 2 && shannonEntropy(s) >= MinOpaqueTokenEntropy
}

func isWrapperDelim(c byte) bool {
	return c == '-' || c == '_' || c == '/' || c == '.' || c == ':'
}

// IsPrefixedStructuredID reports whether recVal and liveVal wrap a structured
// ID (UUID, dashless UUID, ULID, ObjectID, KSUID, or >=16-char hex ID) with
// an identical static prefix, suffix, or both (e.g. "req-<uuid>",
// "<uuid>.json", "user/<oid>/avatar"). The static prefix must end on a
// delimiter and the static suffix must start on a delimiter so arbitrary
// substrings inside a token are never split.
func IsPrefixedStructuredID(recVal, liveVal string) bool {
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return false
	}
	// Longest common prefix.
	maxPref := len(recVal)
	if len(liveVal) < maxPref {
		maxPref = len(liveVal)
	}
	pref := 0
	for pref < maxPref && recVal[pref] == liveVal[pref] {
		pref++
	}
	// Trim prefix back to the last delimiter boundary (or 0 for ID-in-front).
	for pref > 0 && !isWrapperDelim(recVal[pref-1]) {
		pref--
	}

	// Longest common suffix in the remaining slice.
	recRem, liveRem := recVal[pref:], liveVal[pref:]
	maxSuf := len(recRem)
	if len(liveRem) < maxSuf {
		maxSuf = len(liveRem)
	}
	suf := 0
	for suf < maxSuf && recRem[len(recRem)-1-suf] == liveRem[len(liveRem)-1-suf] {
		suf++
	}
	// Trim suffix back to the first delimiter boundary (or 0 for ID-at-end).
	for suf > 0 && !isWrapperDelim(recRem[len(recRem)-suf]) {
		suf--
	}

	// Must have at least one non-empty static affix (prefix or suffix).
	if pref == 0 && suf == 0 {
		return false
	}
	recMid := recRem[:len(recRem)-suf]
	liveMid := liveRem[:len(liveRem)-suf]
	if recMid == "" || liveMid == "" || recMid == liveMid {
		return false
	}
	_, ok := matchBareStructuredID(recMid, liveMid)
	return ok
}

func isAnyStructuredID(s string) bool {
	if isBareStructuredID(s) {
		return true
	}
	// Check wrapped forms split on delimiter boundaries (e.g. "ord_<oid>",
	// "<uuid>.json", "user/<oid>/avatar") so a different prefix/suffix never
	// falls through to KindOpaqueToken.
	for i := 0; i < len(s); i++ {
		if !isWrapperDelim(s[i]) {
			continue
		}
		if i > 0 && isBareStructuredID(s[:i]) {
			return true
		}
		if i+1 < len(s) && isBareStructuredID(s[i+1:]) {
			return true
		}
		for j := i + 1; j < len(s); j++ {
			if isWrapperDelim(s[j]) && j > i+1 && isBareStructuredID(s[i+1:j]) {
				return true
			}
		}
	}
	return false
}

func isBareStructuredID(s string) bool {
	return IsUUID(s) || IsUUIDNoDash(s) || IsULID(s) || IsObjectID(s) || IsKSUID(s) || IsHexID(s)
}

// IsHighEntropyOpaqueToken reports whether s satisfies the strict generic
// opaque token predicate: length in [20, 256], >= 2 character classes
// (requiring digits alongside letters, or mixed case), and Shannon entropy
// >= 3.2 bits/char. Plain English words, slugs, and pure numbers return false.
func IsHighEntropyOpaqueToken(s string) bool {
	if len(s) < MinOpaqueTokenLen || len(s) > MaxOpaqueTokenLen {
		return false
	}
	var hasLower, hasUpper, hasDigit, hasSym bool
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			hasDigit = true
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		case c == '-' || c == '_' || c == '.':
			hasSym = true
		default:
			return false
		}
	}
	if boolCount(hasLower, hasUpper, hasDigit, hasSym) < 2 {
		return false
	}
	if !hasDigit && !(hasLower && hasUpper) {
		return false
	}
	return shannonEntropy(s) >= MinOpaqueTokenEntropy
}

func isCorrelationTraceValue(hdrLower, recVal, liveVal string) bool {
	switch hdrLower {
	case "traceparent":
		return isW3CTraceparent(recVal) && isW3CTraceparent(liveVal)
	case "x-amzn-trace-id":
		return strings.HasPrefix(recVal, "Root=1-") && strings.HasPrefix(liveVal, "Root=1-")
	case "x-b3-traceid", "x-b3-spanid":
		return isHexToken(recVal, 16, 32) && isHexToken(liveVal, 16, 32)
	case "tracestate":
		return recVal != "" && liveVal != "" && strings.Contains(recVal, "=") && strings.Contains(liveVal, "=")
	}
	return false
}

func isW3CTraceparent(s string) bool {
	parts := strings.Split(s, "-")
	return len(parts) == 4 &&
		isHexToken(parts[0], 2, 2) &&
		isHexToken(parts[1], 32, 32) &&
		isHexToken(parts[2], 16, 16) &&
		isHexToken(parts[3], 2, 2)
}

func isHexToken(s string, minLen, maxLen int) bool {
	if len(s) < minLen || len(s) > maxLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isHexByte(s[i]) {
			return false
		}
	}
	return true
}

type tsFormat uint8

const (
	tsFormatNone tsFormat = iota
	tsFormatRFC3339
	tsFormatHTTPDate
	tsFormatNaiveDateTime
	tsFormatUnixSec
	tsFormatUnixMilli
	tsFormatUnixMicro
	tsFormatUnixNano
	tsFormatUnixFloat
)

func isNumericEpochFormat(f tsFormat) bool {
	switch f {
	case tsFormatUnixSec, tsFormatUnixMilli, tsFormatUnixMicro, tsFormatUnixNano, tsFormatUnixFloat:
		return true
	}
	return false
}

func isPlainDate(s string) bool {
	if len(s) != 10 || s[4] != '-' || s[7] != '-' {
		return false
	}
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}

func isDateOnDay(dateStr string, anchor time.Time) bool {
	if dateStr == anchor.UTC().Format("2006-01-02") {
		return true
	}
	return dateStr == anchor.Format("2006-01-02")
}

func parseTimestamp(s string, loc *time.Location) (time.Time, tsFormat) {
	if s == "" {
		return time.Time{}, tsFormatNone
	}
	if loc == nil {
		loc = time.UTC
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, tsFormatRFC3339
		}
	}
	for _, layout := range []string{http.TimeFormat, time.RFC1123, time.RFC1123Z} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, tsFormatHTTPDate
		}
	}
	// Naive SQL/Python datetime without zone: "2006-01-02 15:04:05[.fffffffff]"
	if len(s) >= 19 && s[4] == '-' && s[7] == '-' && s[10] == ' ' && s[13] == ':' && s[16] == ':' {
		for _, layout := range []string{"2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05"} {
			if t, err := time.ParseInLocation(layout, s, loc); err == nil {
				return t, tsFormatNaiveDateTime
			}
		}
	}
	// Decimal Unix seconds (Python time.time()): 10 digits + "." + 1..9 digits
	if dot := strings.IndexByte(s, '.'); dot == 10 && len(s) > 11 && len(s) <= 20 {
		intPart, fracPart := s[:dot], s[dot+1:]
		if isAllDigits(intPart) && isAllDigits(fracPart) {
			sec, err := strconv.ParseInt(intPart, 10, 64)
			if err == nil && sec >= 946684800 && sec <= 4102444800 {
				// Scale fractional digits to nanoseconds.
				padded := fracPart + strings.Repeat("0", 9-len(fracPart))
				nsec, nerr := strconv.ParseInt(padded, 10, 64)
				if nerr == nil {
					return time.Unix(sec, nsec).UTC(), tsFormatUnixFloat
				}
			}
		}
	}
	if isAllDigits(s) {
		switch len(s) {
		case 10:
			sec, err := strconv.ParseInt(s, 10, 64)
			if err == nil && sec >= 946684800 && sec <= 4102444800 {
				return time.Unix(sec, 0).UTC(), tsFormatUnixSec
			}
		case 13:
			ms, err := strconv.ParseInt(s, 10, 64)
			if err == nil && ms >= 946684800000 && ms <= 4102444800000 {
				return time.UnixMilli(ms).UTC(), tsFormatUnixMilli
			}
		case 16:
			us, err := strconv.ParseInt(s, 10, 64)
			if err == nil && us >= 946684800000000 && us <= 4102444800000000 {
				return time.UnixMicro(us).UTC(), tsFormatUnixMicro
			}
		case 19:
			ns, err := strconv.ParseInt(s, 10, 64)
			if err == nil && ns >= 946684800000000000 && ns <= 4102444800000000000 {
				return time.Unix(0, ns).UTC(), tsFormatUnixNano
			}
		}
	}
	return time.Time{}, tsFormatNone
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isHexByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func boolCount(bs ...bool) int {
	n := 0
	for _, b := range bs {
		if b {
			n++
		}
	}
	return n
}

func shannonEntropy(s string) float64 {
	if len(s) == 0 {
		return 0
	}
	var freq [256]int
	for i := 0; i < len(s); i++ {
		freq[s[i]]++
	}
	n := float64(len(s))
	var ent float64
	for _, c := range freq {
		if c == 0 {
			continue
		}
		p := float64(c) / n
		ent -= p * math.Log2(p)
	}
	return ent
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}
