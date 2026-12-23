// Package dynamicval provides the single shared closed-allowlist matcher for
// per-run dynamic values across all Keploy protocol parsers (HTTP/1.1, HTTP/2,
// gRPC, MongoDB, SQL, Redis, Kafka, generic).
//
// Design rule (Case 38 / 2026-12-24):
//   - Values that genuinely change on every run by nature (UUID, ULID,
//     ObjectID, KSUID, prefixed structured IDs, high-entropy opaque tokens
//     >= 20 chars not sent in clear elsewhere, timestamps near recording &
//     replay clocks, and standard correlation/tracing headers) are matched
//     only when EVERY differing field of a candidate fits the allowlist.
//   - Plain business values (prices, counts, strings, enums, booleans, static
//     dates, plain 10-digit numbers, short tokens < 20 chars, or values sent
//     in clear elsewhere) NEVER match and remain strict misses.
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
	// high-entropy opaque token (non-UUID/ULID/ObjectID/KSUID).
	MinOpaqueTokenLen = 20

	// MaxOpaqueTokenLen bounds generic opaque token scanning.
	MaxOpaqueTokenLen = 256

	// MinOpaqueTokenEntropy is the minimum Shannon entropy (bits/char) for a
	// generic opaque token.
	MinOpaqueTokenEntropy = 3.2

	// DefaultClockWindow is the default maximum distance between a recorded
	// timestamp and Options.RecordedAt, and between a live timestamp and
	// Options.Now.
	DefaultClockWindow = time.Hour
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

	// ClockWindow bounds |recTime - RecordedAt| and |liveTime - Now|.
	// If <= 0, DefaultClockWindow (1h) is used.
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

// credentialHeaders is the closed allowlist of credential headers (Case 38 C2):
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
// closed credential header list (Case 38 C2).
func IsCredentialHeader(headerName string) bool {
	return credentialHeaders[strings.ToLower(strings.TrimSpace(headerName))]
}

// MatchValue reports whether recVal and liveVal (non-empty and distinct)
// belong to the SAME closed per-run dynamic class: structured ID, prefixed
// structured ID, high-entropy opaque token (>= 20 chars, not seen in clear
// elsewhere), or timestamp near RecordedAt and Now.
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
	if IsUUID(recVal) && IsUUID(liveVal) {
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
	if IsPrefixedStructuredID(recVal, liveVal) {
		return KindPrefixedID, true
	}
	// Never downgrade a structured ID (or prefixed structured ID with a
	// different prefix, e.g. ord_<id> vs inv_<id>, or UUID vs ObjectID) into
	// a generic high-entropy opaque token.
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

// MatchHeader checks a header value pair (case-insensitive headerName):
//   - "date" requires MatchTimestamp.
//   - Standard correlation/tracing headers accept MatchIDOrToken or W3C/AWS/B3
//     trace formats.
//   - Any other header falls through to MatchValue.
//
// Callers implementing Case 38 C2 (credential headers) check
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
// timestamp format (RFC3339/Nano, HTTP-date, 10-digit Unix seconds, or
// 13-digit Unix milliseconds) AND recVal lies within ClockWindow of
// opts.RecordedAt AND liveVal lies within ClockWindow of opts.Now.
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
	window := opts.ClockWindow
	if window <= 0 {
		window = DefaultClockWindow
	}
	recTime, recFmt := parseTimestamp(recVal)
	liveTime, liveFmt := parseTimestamp(liveVal)
	if recFmt == tsFormatNone || recFmt != liveFmt {
		return false
	}
	return absDuration(recTime.Sub(opts.RecordedAt)) <= window &&
		absDuration(liveTime.Sub(now)) <= window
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
	if len(s) != 24 {
		return false
	}
	hasDigit, hasHexAlpha := false, false
	first := s[0]
	allSame := true
	for i := 0; i < 24; i++ {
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

// IsPrefixedStructuredID reports whether recVal and liveVal share an identical
// non-empty prefix ending in '-' or '_' followed by the SAME structured ID
// class (UUID, ULID, ObjectID, or KSUID).
func IsPrefixedStructuredID(recVal, liveVal string) bool {
	for _, sep := range []byte{'-', '_'} {
		ri := strings.IndexByte(recVal, sep)
		li := strings.IndexByte(liveVal, sep)
		if ri <= 0 || ri != li || recVal[:ri+1] != liveVal[:li+1] {
			continue
		}
		rs, ls := recVal[ri+1:], liveVal[li+1:]
		if (IsUUID(rs) && IsUUID(ls)) ||
			(IsULID(rs) && IsULID(ls)) ||
			(IsObjectID(rs) && IsObjectID(ls)) ||
			(IsKSUID(rs) && IsKSUID(ls)) {
			return true
		}
	}
	return false
}

func isAnyStructuredID(s string) bool {
	if IsUUID(s) || IsULID(s) || IsObjectID(s) || IsKSUID(s) {
		return true
	}
	for _, sep := range []byte{'-', '_'} {
		idx := strings.IndexByte(s, sep)
		if idx <= 0 {
			continue
		}
		suf := s[idx+1:]
		if IsUUID(suf) || IsULID(suf) || IsObjectID(suf) || IsKSUID(suf) {
			return true
		}
	}
	return false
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
	tsFormatUnixSec
	tsFormatUnixMilli
)

func parseTimestamp(s string) (time.Time, tsFormat) {
	if s == "" {
		return time.Time{}, tsFormatNone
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
	if len(s) == 10 && isAllDigits(s) {
		sec, err := strconv.ParseInt(s, 10, 64)
		if err == nil && sec >= 946684800 && sec <= 4102444800 {
			return time.Unix(sec, 0).UTC(), tsFormatUnixSec
		}
	}
	if len(s) == 13 && isAllDigits(s) {
		ms, err := strconv.ParseInt(s, 10, 64)
		if err == nil && ms >= 946684800000 && ms <= 4102444800000 {
			return time.UnixMilli(ms).UTC(), tsFormatUnixMilli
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
