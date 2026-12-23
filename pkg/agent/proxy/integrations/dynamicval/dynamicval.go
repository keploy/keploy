// Package dynamicval provides the single shared closed-allowlist matcher for
// per-run dynamic values across all Keploy protocol parsers (HTTP/1.1, HTTP/2,
// gRPC, MongoDB, SQL, Redis, Kafka, generic).
//
// Design rules:
//  1. One place, inside this package: a value known from the recorded set or
//     from the test's own inbound request is NEVER "changing by nature", for
//     every kind, including inner IDs inside prefixed/suffixed wrappers and
//     correlation/credential tokens.
//  2. Headers: allow-list ONLY (known date, correlation/tracing, and credential
//     headers). Any other header (X-Amz-Target, Host, X-Tenant-Id, etc.) is
//     compared strictly/exactly. Credentials enforce same scheme, Basic keeps
//     its user, JWTs enforce identical non-temporal claims, and Cookies are
//     compared per-name where only session/token cookie names may change.
//  3. No guessing by "looks random" in free text: an opaque token (generic
//     high-entropy token, base64 token, long JWT, Snowflake, or wrapped
//     NanoID/CUID/Stripe) passes ONLY in a field or header whose name says so
//     (token, nonce, signature, state, csrf, idempotency key, request/trace/
//     span/correlation/session id, jti, etag) OR where two recordings of the
//     set already showed that it changes.
//  4. git SHAs, digests (SHA-1/SHA-256/MD5), all-zero or counting UUIDs,
//     deterministic UUID v3/v5, words, versions, and numbers are always exact.
//  5. Times: a date with midnight as its time counts as a date and passes only
//     as "today" in both (consistent timezone); otherwise the same distance
//     from the clock (10 s tolerance), at most 400 days, and the same sign.
package dynamicval

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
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

	// MaxJWTLen bounds JWT and long base64 credential token scanning (e.g.
	// RS256/ES256 JWTs and AWS X-Amz-Security-Token).
	MaxJWTLen = 16384

	// MinOpaqueTokenEntropy is the minimum Shannon entropy (bits/char) for a
	// generic opaque token.
	MinOpaqueTokenEntropy = 3.5

	// MinHexIDLen is the minimum length for a hex span ID / 8-byte nonce.
	MinHexIDLen = 16

	// MaxHexIDLen bounds hex ID matching to 32 hex chars (128-bit trace ID /
	// dashless UUID). 40-char git SHAs and 64-char SHA-256 digests are exact.
	MaxHexIDLen = 32

	// DefaultClockWindow is retained for Options compatibility. Timestamp
	// matching enforces DefaultOffsetTolerance (10 s), same sign, and
	// MaxRelativeTimeOffset (400 days).
	DefaultClockWindow = 10 * time.Second

	// DefaultOffsetTolerance is the allowed drift between (liveTime - Now) and
	// (recTime - RecordedAt) so relative-offset timestamps like "expires in 24h"
	// or "since 30 days" match while fixed dates or changed TTLs stay rejected.
	DefaultOffsetTolerance = 10 * time.Second

	// MaxRelativeTimeOffset caps how far any timestamp may sit from its clock
	// anchor (RecordedAt / Now), preventing birthdates and multi-year static
	// dates from ever matching.
	MaxRelativeTimeOffset = 400 * 24 * time.Hour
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
	KindBase64Token       Kind = "base64_token"
	KindJWT               Kind = "jwt"
	KindSnowflake         Kind = "snowflake"
	KindTimestamp         Kind = "timestamp"
	KindCorrelationHeader Kind = "correlation_header"
	KindCredentialHeader  Kind = "credential_header"
)

// Options supplies the per-call context required for known-value refusal,
// field-name gating, observed-change context, and timestamp proximity.
type Options struct {
	// RecordedAt is the recording's timestamp (e.g. mock.Spec.ReqTimestampMock).
	// If zero, MatchTimestamp / timestamp matching always returns false so a
	// plain number or static date can never match without a recording anchor.
	RecordedAt time.Time

	// Now is the replay clock. If zero, time.Now() is used with symmetric
	// UTC/local evaluation for naive timestamps and plain dates.
	Now time.Time

	// ClockWindow optionally tightens the offset tolerance when set in
	// (0, DefaultOffsetTolerance). Values >= DefaultOffsetTolerance do NOT
	// widen timestamp matching beyond DefaultOffsetTolerance (10 s).
	ClockWindow time.Duration

	// FieldName names the JSON/protobuf/query/SQL field or header being
	// compared. Used for Rule 3 (field-name gating of opaque tokens, base64
	// tokens, JWTs, Snowflake IDs, and wrapped NanoID/CUID/Stripe IDs) and
	// user-facing refusal diagnostics.
	FieldName string

	// IsKnownValue, when non-nil, reports whether v is a known entity/input
	// value (from the open test's inbound request or shared across the recorded
	// set). Checked in ONE place for EVERY kind on both recVal and liveVal
	// (and inner IDs inside prefixed/suffixed wrappers).
	IsKnownValue func(v string) bool

	// IsKnownRecordedValue, when non-nil, reports whether v appears anywhere in
	// the recorded set of mocks (any mock, count >= 1). Checked on liveVal (and
	// inner liveMid) so another mock's entity ID can never match dynamically
	// without rejecting a genuinely per-run recVal that appeared once in the
	// candidate mock itself.
	IsKnownRecordedValue func(v string) bool

	// ObservedChanging, when true, indicates that two or more recordings of the
	// staged set already showed this field taking different values (Rule 3).
	ObservedChanging bool

	// IsObservedChanging, when non-nil, reports whether two or more recordings
	// of the staged set already showed fieldName taking different values.
	IsObservedChanging func(fieldName string) bool

	// SeenClear, when non-nil, reports whether liveVal was already observed in
	// clear elsewhere in the replay run. Enforced across ALL kinds (Rule 1).
	SeenClear func(liveVal string) bool

	// RecClearCount, when non-nil, returns how many times recVal appeared in
	// clear across the recorded request. A count > 1 refuses generic tokens.
	RecClearCount func(recVal string) int

	// LiveClearCount, when non-nil, returns how many times liveVal appeared in
	// clear across the live request. A count > 1 refuses generic tokens.
	LiveClearCount func(liveVal string) int
}

// correlationHeaders is the closed allowlist of standard request-ID,
// distributed-tracing, idempotency, CSRF, and handshake headers (Rule 2).
var correlationHeaders = map[string]bool{
	"x-request-id":          true,
	"x-correlation-id":      true,
	"x-trace-id":            true,
	"x-span-id":             true,
	"traceparent":           true,
	"tracestate":            true,
	"x-amzn-trace-id":       true,
	"b3":                    true,
	"x-b3-traceid":          true,
	"x-b3-spanid":           true,
	"x-b3-parentspanid":     true,
	"sentry-trace":          true,
	"x-datadog-trace-id":    true,
	"x-datadog-parent-id":   true,
	"x-cloud-trace-context": true,
	"uber-trace-id":         true,
	"idempotency-key":       true,
	"x-idempotency-key":     true,
	"x-csrf-token":          true,
	"x-xsrf-token":          true,
	"sec-websocket-key":     true,
}

// credentialHeaders is the closed allowlist of credential headers (Rule 2).
// Note: "cookie" is intentionally NOT in IsCredentialHeader so callers using
// IsCredentialHeader alone cannot blindly ignore non-session cookies; cookies
// are handled per-name in MatchHeader and MatchCredentialHeader.
var credentialHeaders = map[string]bool{
	"authorization":             true,
	"proxy-authorization":       true,
	"x-api-key":                 true,
	"api-key":                   true,
	"x-auth-token":              true,
	"x-amz-security-token":      true,
	"x-id-token":                true,
	"x-access-token":            true,
	"x-refresh-token":           true,
	"x-vault-token":             true,
	"x-goog-api-key":            true,
	"ocp-apim-subscription-key": true,
	"private-token":             true,
}

// dateHeaders is the closed allowlist of HTTP/AWS date headers (Rule 2).
var dateHeaders = map[string]bool{
	"date":       true,
	"x-amz-date": true,
}

// deniedDigestLabels blocks deterministic content hashes and commit digests
// followed by any wrapper delimiter (':', '-', '_', '/', '.') from ever
// matching as wrapped IDs (Rule 4).
var deniedDigestLabels = []string{
	"sha256", "sha1", "sha384", "sha512", "md5", "blake2b", "blake2s",
	"commit", "git", "digest",
}

// IsCorrelationHeader reports whether headerName (case-insensitive) is in the
// closed correlation/tracing header allowlist.
func IsCorrelationHeader(headerName string) bool {
	return correlationHeaders[strings.ToLower(strings.TrimSpace(headerName))]
}

// IsCredentialHeader reports whether headerName (case-insensitive) is in the
// closed credential header allowlist (Rule 2). Call MatchCredentialHeader (or
// MatchHeader) to enforce scheme, Basic user, JWT identity, Cookie per-name,
// and known-value rules.
func IsCredentialHeader(headerName string) bool {
	return credentialHeaders[strings.ToLower(strings.TrimSpace(headerName))]
}

// MatchValue reports whether recVal and liveVal (non-empty and distinct)
// belong to the SAME closed per-run dynamic class under Rules 1–5.
func MatchValue(recVal, liveVal string, opts Options) (Kind, bool) {
	k, ok, _ := MatchValueWithReason(recVal, liveVal, opts)
	return k, ok
}

// MatchFieldValue is a convenience wrapper setting opts.FieldName = fieldName
// before calling MatchValue.
func MatchFieldValue(fieldName, recVal, liveVal string, opts Options) (Kind, bool) {
	opts.FieldName = fieldName
	return MatchValue(recVal, liveVal, opts)
}

// MatchValueWithReason behaves like MatchValue and also returns a user-facing
// refusal reason naming opts.FieldName and how to mark it as changing when ok
// is false.
func MatchValueWithReason(recVal, liveVal string, opts Options) (Kind, bool, string) {
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return KindNone, false, RefusalMessage(opts.FieldName)
	}
	if isKnownPair(opts, recVal, liveVal) {
		return KindNone, false, knownRefusalMessage(opts.FieldName)
	}
	if kind, ok := MatchIDOrToken(recVal, liveVal, opts); ok {
		return kind, true, ""
	}
	if MatchTimestamp(recVal, liveVal, opts) {
		return KindTimestamp, true, ""
	}
	return KindNone, false, RefusalMessage(opts.FieldName)
}

func knownRefusalMessage(field string) string {
	field = strings.TrimSpace(field)
	if field == "" {
		return "value matches a known value from the recorded set or inbound request and is treated as exact; if it intentionally changes on every run, add the field under noise in keploy.yml"
	}
	return fmt.Sprintf("field %q matches a known value from the recorded set or inbound request and is treated as exact; if it intentionally changes on every run, add %q under noise in keploy.yml", field, field)
}

// MatchIDOrToken checks only ID and token forms (no timestamps), enforcing
// Rule 1 (known-value refusal for every kind, including inner wrapped IDs),
// Rule 3 (field-name or observed-changing gating for opaque/base64/JWT/
// Snowflake/wrapped-NanoID), and Rule 4 (exact SHAs, digests, counting/v3/v5
// UUIDs, words, versions, numbers).
func MatchIDOrToken(recVal, liveVal string, opts Options) (Kind, bool) {
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return KindNone, false
	}
	// Rule 1: known value is NEVER changing by nature, for EVERY kind.
	if isKnownPair(opts, recVal, liveVal) {
		return KindNone, false
	}

	// 1. Bare structured dynamic IDs (UUID v1/v4/v6/v7, ULID, ObjectID, KSUID,
	//    16..32-char high-entropy HexID).
	if kind, ok := matchBareStructuredID(recVal, liveVal); ok {
		return kind, true
	}

	// 2. Wrapped / prefixed / suffixed structured IDs (with delimiter backoff
	//    for UUID v7/v1 and braced {uuid}). Enforce Rule 1 on the full string,
	//    every intermediate wrapper segment, AND the extracted inner IDs.
	if recMid, liveMid, _, ok := extractPrefixedStructuredID(recVal, liveVal); ok {
		if isKnownPair(opts, recMid, liveMid) || hasKnownWrappedSegment(opts, recVal, liveVal) {
			return KindNone, false
		}
		return KindPrefixedID, true
	}

	// Never downgrade a structured ID (or wrapped structured ID with a
	// different prefix/suffix, or deterministic digest/SHA/v3/v5 UUID) into a
	// generic opaque token. Check Rule 3 context FIRST so large free-text
	// fields fail fast in O(1) without scanning.
	opaqueAllowed := allowsOpaqueByContext(opts)
	if !opaqueAllowed && !IsCredentialFieldName(opts.FieldName) {
		return KindNone, false
	}

	if isAnyStructuredOrDigest(recVal) || isAnyStructuredOrDigest(liveVal) {
		return KindNone, false
	}

	// Clear-count guards for generic tokens.
	if opts.LiveClearCount != nil && opts.LiveClearCount(liveVal) > 1 {
		return KindNone, false
	}
	if opts.RecClearCount != nil && opts.RecClearCount(recVal) > 1 {
		return KindNone, false
	}

	// 3. Long JWTs (in credential or token fields, or observed-changing).
	//    If either value looks like a JWT (even if oversized), never fall
	//    through to generic token matching.
	if looksLikeJWT(recVal) || looksLikeJWT(liveVal) {
		if IsJWT(recVal) && IsJWT(liveVal) && matchJWT(recVal, liveVal, opts) {
			return KindJWT, true
		}
		return KindNone, false
	}

	// 4. Snowflake IDs — ONLY by dynamic field name or ObservedChanging (Rule 3).
	if opaqueAllowed && IsSnowflake(recVal) && IsSnowflake(liveVal) {
		return KindSnowflake, true
	}

	// 5. Standard / unpadded Base64 tokens (including '+', '/', '='; also
	//    handles pairs where one unpadded Base64 token drew '+'/'/' and the
	//    other drew only [A-Za-z0-9]).
	if (IsBase64Token(recVal) || IsBase64Token(liveVal)) &&
		isBase64LikeToken(recVal) && isBase64LikeToken(liveVal) &&
		tokensPairwiseIndependent(recVal, liveVal) &&
		!hasKnownWrappedSegment(opts, recVal, liveVal) {
		return KindBase64Token, true
	}

	// 6. Generic high-entropy opaque tokens (strictly excluding versions,
	//    English words, shared-prefix/suffix business identifiers, and wrapped
	//    known tokens such as "tok_<known>").
	if IsHighEntropyOpaqueToken(recVal) && IsHighEntropyOpaqueToken(liveVal) &&
		tokensPairwiseIndependent(recVal, liveVal) &&
		!hasKnownWrappedSegment(opts, recVal, liveVal) {
		return KindOpaqueToken, true
	}

	// 7. Wrapped NanoID / CUID / CUID2 / Stripe IDs — ONLY by dynamic field
	//    name or ObservedChanging (Rule 3), with inner known-value check.
	if opaqueAllowed && !hasKnownWrappedSegment(opts, recVal, liveVal) {
		if recMid, liveMid, ok := extractWrappedOpaqueToken(recVal, liveVal); ok {
			if !isKnownPair(opts, recMid, liveMid) {
				return KindOpaqueToken, true
			}
		}
	}

	return KindNone, false
}

// MatchHeader checks a header value pair strictly by allow-list (Rule 2):
//   - "date" and "x-amz-date" require MatchTimestamp.
//   - Standard correlation/tracing headers accept known trace formats or
//     MatchIDOrToken (with FieldName set to the header name), enforcing Rule 1
//     on both full values and inner trace/prefixed segments.
//   - Credential headers and "cookie" are checked via MatchCredentialHeader
//     (same scheme, Basic keeps its user, cookies per-name session/token only,
//     JWT identity claims, and Rule 1 known-value refusal).
//   - ANY OTHER HEADER (X-Amz-Target, Host, X-Tenant-Id, Content-Type, etc.)
//     is compared strictly/exactly and returns (KindNone, false).
func MatchHeader(headerName, recVal, liveVal string, opts Options) (Kind, bool) {
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return KindNone, false
	}
	hdrLower := strings.ToLower(strings.TrimSpace(headerName))
	if hdrLower == "" {
		return KindNone, false
	}

	// Date headers (Date, X-Amz-Date).
	if dateHeaders[hdrLower] {
		if isKnownPair(opts, recVal, liveVal) {
			return KindNone, false
		}
		if MatchTimestamp(recVal, liveVal, opts) {
			return KindTimestamp, true
		}
		return KindNone, false
	}

	// Allow-listed correlation / tracing / idempotency / CSRF / WS-key headers.
	if correlationHeaders[hdrLower] {
		if isKnownPair(opts, recVal, liveVal) {
			return KindNone, false
		}
		if isCorrelationTraceValue(hdrLower, recVal, liveVal) {
			if hasKnownTraceSegment(opts, recVal, liveVal) || hasKnownWrappedSegment(opts, recVal, liveVal) {
				return KindNone, false
			}
			return KindCorrelationHeader, true
		}
		hOpts := opts
		hOpts.FieldName = hdrLower
		if kind, ok := MatchIDOrToken(recVal, liveVal, hOpts); ok {
			return kind, true
		}
		// Short random request/correlation/idempotency/CSRF IDs (e.g.
		// "req-a8f3k2p9", "a1b2c3d4") are allowed ONLY on these explicit
		// correlation headers when not known, not structured/digest, and not
		// plain counting numbers.
		if isShortCorrelationID(hdrLower, recVal, liveVal, opts) {
			return KindCorrelationHeader, true
		}
		return KindNone, false
	}

	// Allow-listed credential headers and per-name Cookie matching.
	if credentialHeaders[hdrLower] || hdrLower == "cookie" {
		if MatchCredentialHeader(hdrLower, recVal, liveVal, opts) {
			return KindCredentialHeader, true
		}
		return KindNone, false
	}

	// Rule 2: Any other header (X-Amz-Target, Host, X-Tenant-Id, etc.) is exact.
	return KindNone, false
}

// MatchCredentialHeader implements Rule 2 for credential headers and Cookie:
//   - Rule 1 known-value check on full values, bare tokens, and cookie values.
//   - Authorization / Proxy-Authorization: same auth scheme required; Basic
//     keeps its username (different user is refused); Bearer/token checks ALL
//     non-temporal JWT claims when JWTs are present (never bypassing on length);
//     AWS4-HMAC-SHA256 preserves region, service, and SignedHeaders.
//   - Cookie: parsed per name=value pair; exact same cookie names required;
//     non-session/non-token cookies must match literally; only session/token/
//     csrf/nonce/state cookie names may change (and must not be known values).
//   - Other allow-listed credential headers (x-api-key, x-amz-security-token,
//     x-id-token, etc.): allowed when not known, with JWT check if JWT.
func MatchCredentialHeader(headerName, recVal, liveVal string, opts Options) bool {
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return false
	}
	hdrLower := strings.ToLower(strings.TrimSpace(headerName))
	if hdrLower != "cookie" && !credentialHeaders[hdrLower] {
		return false
	}
	if isKnownPair(opts, recVal, liveVal) {
		return false
	}
	if hdrLower == "cookie" {
		return matchCookieHeader(recVal, liveVal, opts)
	}
	if hdrLower == "authorization" || hdrLower == "proxy-authorization" {
		return matchAuthorizationHeader(recVal, liveVal, opts)
	}
	if hasKnownWrappedSegment(opts, recVal, liveVal) {
		return false
	}
	// API key / security token / id-token / vault-token headers.
	if looksLikeJWT(recVal) || looksLikeJWT(liveVal) {
		return IsJWT(recVal) && IsJWT(liveVal) && matchJWT(recVal, liveVal, opts)
	}
	return true
}

func matchAuthorizationHeader(recVal, liveVal string, opts Options) bool {
	recScheme, recCred, recHasScheme := splitAuthScheme(recVal)
	liveScheme, liveCred, liveHasScheme := splitAuthScheme(liveVal)
	if recHasScheme != liveHasScheme {
		return false
	}
	if !recHasScheme {
		if hasKnownWrappedSegment(opts, recVal, liveVal) {
			return false
		}
		// Bare token without scheme.
		if looksLikeJWT(recVal) || looksLikeJWT(liveVal) {
			return IsJWT(recVal) && IsJWT(liveVal) && matchJWT(recVal, liveVal, opts)
		}
		return true
	}
	// Same scheme required (e.g. Bearer != Basic).
	if !strings.EqualFold(recScheme, liveScheme) {
		return false
	}
	if recCred == "" || liveCred == "" || recCred == liveCred {
		return false
	}
	// Rule 1 on the bare credential payload (e.g. User B's Bearer token).
	if isKnownPair(opts, recCred, liveCred) {
		return false
	}

	schemeLower := strings.ToLower(recScheme)
	switch schemeLower {
	case "basic":
		recUser, recPass, ok1 := decodeBasicAuth(recCred)
		liveUser, livePass, ok2 := decodeBasicAuth(liveCred)
		if !ok1 || !ok2 {
			return false
		}
		// Rule 2: Basic keeps its user!
		if recUser != liveUser {
			return false
		}
		if recPass == livePass {
			return false
		}
		if isKnownPair(opts, recPass, livePass) || hasKnownWrappedSegment(opts, recPass, livePass) {
			return false
		}
		return true

	case "aws4-hmac-sha256":
		return matchAWSSigV4Auth(recCred, liveCred, opts)

	default:
		if hasKnownWrappedSegment(opts, recCred, liveCred) {
			return false
		}
		if looksLikeJWT(recCred) || looksLikeJWT(liveCred) {
			return IsJWT(recCred) && IsJWT(liveCred) && matchJWT(recCred, liveCred, opts)
		}
		return true
	}
}

func splitAuthScheme(v string) (scheme, cred string, hasScheme bool) {
	v = strings.TrimSpace(v)
	idx := strings.IndexAny(v, " \t")
	if idx <= 0 {
		return "", v, false
	}
	return strings.TrimSpace(v[:idx]), strings.TrimSpace(v[idx+1:]), true
}

func decodeBasicAuth(encoded string) (user, pass string, ok bool) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(strings.TrimSpace(encoded))
		if err != nil {
			return "", "", false
		}
	}
	s := string(raw)
	colon := strings.IndexByte(s, ':')
	if colon < 0 {
		return "", "", false
	}
	return s[:colon], s[colon+1:], true
}

func matchAWSSigV4Auth(recCred, liveCred string, opts Options) bool {
	recKey, recScope, recHeaders, recSig, ok1 := parseSigV4Parts(recCred)
	liveKey, liveScope, liveHeaders, liveSig, ok2 := parseSigV4Parts(liveCred)
	if !ok1 || !ok2 {
		return false
	}
	if recScope != liveScope || recHeaders != liveHeaders {
		return false
	}
	if recKey != liveKey && isKnownPair(opts, recKey, liveKey) {
		return false
	}
	if recSig != "" && liveSig != "" && recSig != liveSig && isKnownPair(opts, recSig, liveSig) {
		return false
	}
	return true
}

func parseSigV4Parts(cred string) (accessKey, regionService, signedHeaders, signature string, ok bool) {
	for _, part := range strings.Split(cred, ",") {
		p := strings.TrimSpace(part)
		if val, cut := strings.CutPrefix(p, "Credential="); cut {
			segs := strings.Split(val, "/")
			if len(segs) != 5 || segs[4] != "aws4_request" {
				return "", "", "", "", false
			}
			accessKey = segs[0]
			regionService = segs[2] + "/" + segs[3]
		} else if val, cut := strings.CutPrefix(p, "SignedHeaders="); cut {
			signedHeaders = strings.ToLower(strings.TrimSpace(val))
		} else if val, cut := strings.CutPrefix(p, "Signature="); cut {
			signature = strings.TrimSpace(val)
		}
	}
	if regionService == "" || signature == "" {
		return "", "", "", "", false
	}
	return accessKey, regionService, signedHeaders, signature, true
}

func matchCookieHeader(recVal, liveVal string, opts Options) bool {
	recPairs, ok1 := parseCookiePairs(recVal)
	livePairs, ok2 := parseCookiePairs(liveVal)
	if !ok1 || !ok2 || len(recPairs) == 0 || len(recPairs) != len(livePairs) {
		return false
	}
	changed := false
	for name, recV := range recPairs {
		liveV, exists := livePairs[name]
		if !exists {
			return false
		}
		if recV == liveV {
			continue
		}
		// Rule 2: only session/token cookie names may change.
		if !isSessionOrTokenCookieName(name) {
			return false
		}
		if recV == "" || liveV == "" {
			return false
		}
		// Rule 1: known values (full or prefixed inner token) refuse.
		if isKnownPair(opts, recV, liveV) || hasKnownWrappedSegment(opts, recV, liveV) {
			return false
		}
		if looksLikeJWT(recV) || looksLikeJWT(liveV) {
			if !IsJWT(recV) || !IsJWT(liveV) || !matchJWT(recV, liveV, opts) {
				return false
			}
		}
		changed = true
	}
	return changed
}

func parseCookiePairs(raw string) (map[string]string, bool) {
	out := make(map[string]string)
	for _, part := range strings.Split(raw, ";") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		eq := strings.IndexByte(p, '=')
		if eq <= 0 {
			return nil, false
		}
		name := strings.TrimSpace(p[:eq])
		val := strings.TrimSpace(p[eq+1:])
		// RFC 6265 §4.1.1 allows DQUOTE-wrapped cookie values ("...").
		// Unquote matching outer quotes so JWT claim checks and KnownSet
		// lookups cannot be bypassed by quoting.
		if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
			val = val[1 : len(val)-1]
		}
		if name == "" {
			return nil, false
		}
		// Duplicate cookie names with conflicting values: refuse conservatively.
		if prev, dup := out[name]; dup && prev != val {
			return nil, false
		}
		out[name] = val
	}
	return out, len(out) > 0
}

// isSessionOrTokenCookieName allows ONLY session/token/csrf/jwt/nonce/state
// cookie names (exact match or strict suffix). App-state cookies whose prefix
// happens to contain "session" or "token" (e.g. session_role, session_user,
// session_timeout, token_balance) return false.
func isSessionOrTokenCookieName(name string) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return false
	}
	low := strings.ToLower(trimmed)
	if strings.HasPrefix(low, "__host-") {
		trimmed = trimmed[len("__host-"):]
		low = low[len("__host-"):]
	} else if strings.HasPrefix(low, "__secure-") {
		trimmed = trimmed[len("__secure-"):]
		low = low[len("__secure-"):]
	}

	switch low {
	case "session", "sessionid", "session_id", "session-id", "sid",
		"jsessionid", "phpsessid", "aspsessionid", "asp.net_sessionid",
		"connect.sid", "rack.session", "express.sid", "laravel_session",
		"csrf", "csrftoken", "csrf_token", "csrf-token", "_csrf",
		"xsrf", "xsrftoken", "xsrf_token", "xsrf-token", "_xsrf",
		"token", "auth_token", "auth-token", "access_token", "access-token",
		"refresh_token", "refresh-token", "id_token", "id-token",
		"session_token", "session-token", "remember_token", "jwt",
		"nonce", "state", "oauth_state", "auth_state":
		return true
	}
	// Split preserving original case so camelCase names (authToken, sessionToken)
	// tokenize cleanly.
	words := splitIdentifierWords(trimmed)
	if len(words) == 0 {
		return false
	}
	last := words[len(words)-1]
	switch last {
	case "session", "sessionid", "jsessionid", "phpsessid", "sid",
		"token", "csrf", "xsrf", "jwt", "nonce":
		return true
	case "id":
		if len(words) >= 2 && (words[len(words)-2] == "session" || words[len(words)-2] == "sess") {
			return true
		}
	case "state":
		if len(words) >= 2 {
			prev := words[len(words)-2]
			if prev == "oauth" || prev == "auth" || prev == "csrf" || prev == "pkce" {
				return true
			}
		}
	}
	return false
}

// MatchTimestamp reports whether recVal and liveVal parse as the SAME
// timestamp format and satisfy Rule 5:
//   - Rule 1 known-value check refuses known dates/timestamps.
//   - Plain dates ("2006-01-02") AND date-times at exact midnight (00:00:00)
//     count as dates and pass ONLY as "today" on both sides (consistent zone).
//   - Otherwise, both timestamps must have:
//     1) the same distance from their clock anchor within DefaultOffsetTolerance
//     (10 s): |(liveTime - now) - (recTime - recordedAt)| <= tol,
//     2) at most MaxRelativeTimeOffset (400 days) from their clock anchor, and
//     3) the same sign relative to their clock anchor.
//   - Bare numeric epochs (10/13/16/19 digits) also require near-clock
//     proximity (<= 5 min) when |now - recordedAt| < 1 min so 10/13-digit
//     numeric IDs never match on immediate replays.
func MatchTimestamp(recVal, liveVal string, opts Options) bool {
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return false
	}
	if opts.RecordedAt.IsZero() {
		return false
	}
	if isKnownPair(opts, recVal, liveVal) {
		return false
	}

	origNowLoc := time.Local
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		origNowLoc = now.Location()
	}

	// Plain date ("2006-01-02"): passes ONLY when both are today in the SAME
	// timezone (never local on one side and UTC on the other).
	if isPlainDate(recVal) && isPlainDate(liveVal) {
		return isPlainDateTodayConsistent(recVal, liveVal, opts.RecordedAt, now, origNowLoc)
	}

	tol := DefaultOffsetTolerance
	if opts.ClockWindow > 0 && opts.ClockWindow < tol {
		tol = opts.ClockWindow
	}

	// Check naive date-time formats symmetrically across candidate zones so
	// UTC RecordedAt + non-UTC host time.Now() works cleanly.
	if isNaiveDateTimeCandidate(recVal) && isNaiveDateTimeCandidate(liveVal) {
		zones := candidateTimezones(opts.RecordedAt.Location(), origNowLoc)
		for _, loc := range zones {
			recTime, recFmt := parseTimestamp(recVal, loc)
			liveTime, liveFmt := parseTimestamp(liveVal, loc)
			if recFmt == tsFormatNone || recFmt != liveFmt {
				continue
			}
			if matchParsedTimestamps(recTime, liveTime, recFmt, opts.RecordedAt, now, tol) {
				return true
			}
		}
		return false
	}

	recTime, recFmt := parseTimestamp(recVal, time.UTC)
	liveTime, liveFmt := parseTimestamp(liveVal, time.UTC)
	if recFmt == tsFormatNone || recFmt != liveFmt {
		return false
	}
	return matchParsedTimestamps(recTime, liveTime, recFmt, opts.RecordedAt, now, tol)
}

func matchParsedTimestamps(recTime, liveTime time.Time, fmtKind tsFormat, recAt, now time.Time, tol time.Duration) bool {
	// Rule 5: a date with midnight (00:00:00.000000000) as its time counts as
	// a date and passes ONLY as "today" in both, using the timestamps' own
	// consistent UTC offset (never falling back to another timezone when
	// explicit offsets were supplied).
	if (isMidnightTime(recTime) && isMidnightTime(liveTime)) ||
		((isMidnightTime(recTime) || isMidnightTime(liveTime)) && absDuration(recTime.Sub(recAt)) > tol) {
		if !isMidnightTime(recTime) || !isMidnightTime(liveTime) {
			return false
		}
		_, recZoneOff := recTime.Zone()
		_, liveZoneOff := liveTime.Zone()
		if recZoneOff != liveZoneOff {
			return false
		}
		recDate := recTime.Format("2006-01-02")
		liveDate := liveTime.Format("2006-01-02")
		return recDate == recAt.In(recTime.Location()).Format("2006-01-02") &&
			liveDate == now.In(liveTime.Location()).Format("2006-01-02")
	}

	recOffset := recTime.Sub(recAt)
	liveOffset := liveTime.Sub(now)

	// Rule 5: at most 400 days from the clock anchor on BOTH sides.
	if absDuration(recOffset) > MaxRelativeTimeOffset || absDuration(liveOffset) > MaxRelativeTimeOffset {
		return false
	}

	// Rule 5: same sign relative to the clock anchor.
	if !sameOffsetSign(recOffset, liveOffset) {
		return false
	}

	// Rule 5: same distance from the clock within tolerance (10 s).
	if absDuration(liveOffset-recOffset) > tol {
		return false
	}

	// Numeric epoch short-replay guard (Rule 4): when replay runs within
	// 1 minute of recording, bare 10/13/16/19-digit numbers far from the clock
	// are numeric IDs/EANs, not timestamps.
	if isNumericEpochFormat(fmtKind) && absDuration(now.Sub(recAt)) < time.Minute {
		if absDuration(recOffset) > 5*time.Minute || absDuration(liveOffset) > 5*time.Minute {
			return false
		}
	}

	return true
}

func isMidnightTime(t time.Time) bool {
	return t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 && t.Nanosecond() == 0
}

func sameOffsetSign(a, b time.Duration) bool {
	return (a >= 0 && b >= 0) || (a <= 0 && b <= 0)
}

func candidateTimezones(recLoc, nowLoc *time.Location) []*time.Location {
	zones := make([]*time.Location, 0, 3)
	add := func(l *time.Location) {
		if l == nil {
			return
		}
		for _, existing := range zones {
			if existing == l || (l.String() != "" && existing.String() == l.String()) {
				return
			}
		}
		zones = append(zones, l)
	}
	add(time.UTC)
	add(recLoc)
	add(nowLoc)
	return zones
}

func isPlainDateTodayConsistent(recDate, liveDate string, recAt, now time.Time, extraLoc *time.Location) bool {
	for _, loc := range candidateTimezones(recAt.Location(), extraLoc) {
		if recDate == recAt.In(loc).Format("2006-01-02") && liveDate == now.In(loc).Format("2006-01-02") {
			return true
		}
	}
	return false
}

// ── Known-value and field-name helpers (Rules 1 & 3) ───────────────────────

func callKnownFn(fn func(string) bool, v string) bool {
	if fn == nil || v == "" {
		return false
	}
	if fn(v) {
		return true
	}
	if low := strings.ToLower(v); low != v && fn(low) {
		return true
	}
	return false
}

func isKnownRec(opts Options, v string) bool {
	return callKnownFn(opts.IsKnownValue, v)
}

func isKnownLive(opts Options, v string) bool {
	if callKnownFn(opts.IsKnownValue, v) {
		return true
	}
	if callKnownFn(opts.IsKnownRecordedValue, v) {
		return true
	}
	if callKnownFn(opts.SeenClear, v) {
		return true
	}
	return false
}

func isKnownPair(opts Options, recVal, liveVal string) bool {
	return isKnownRec(opts, recVal) || isKnownLive(opts, liveVal)
}

// hasKnownWrappedSegment checks whether any delimiter-bounded inner substring
// overlapping the CHANGED span of recVal or liveVal (e.g. "tok_<known>",
// "v2_<known>", "a-req-<known>-1", "files/<known>/download") is known (Rule 1).
// Unchanged static wrapper segments identical on both sides (such as "orders",
// "avatar", "payments", "download", "payment") are NEVER falsely checked,
// while differing prefixes ("live_" vs "test_", "v1_" vs "v2_") still overlap
// the changed span and are enforced.
func hasKnownWrappedSegment(opts Options, recVal, liveVal string) bool {
	if opts.IsKnownValue == nil && opts.IsKnownRecordedValue == nil && opts.SeenClear == nil {
		return false
	}
	lcp := commonPrefixLen(recVal, liveVal)
	lcs := commonSuffixLen(recVal[lcp:], liveVal[lcp:])
	recLo, recHi := lcp, len(recVal)-lcs
	liveLo, liveHi := lcp, len(liveVal)-lcs
	return hasKnownDelimitedInner(recVal, recLo, recHi, func(sub string) bool { return isKnownRec(opts, sub) }) ||
		hasKnownDelimitedInner(liveVal, liveLo, liveHi, func(sub string) bool { return isKnownLive(opts, sub) })
}

func hasKnownDelimitedInner(val string, diffLo, diffHi int, check func(string) bool) bool {
	if diffLo >= diffHi {
		return false
	}
	// Include up to 8 delimiters immediately preceding diffLo so intermediate
	// wrapped segments (e.g. "a-req-b7e4m1q20y-1" -> "req-b7e4m1q20y") are
	// always checked while long unchanged prefixes with >32 delimiters never
	// saturate the 32-slot buffer.
	scanStart := 0
	backDelims := 0
	for i := diffLo - 1; i >= 0; i-- {
		if isWrapperDelim(val[i]) {
			scanStart = i
			backDelims++
			if backDelims >= 8 {
				break
			}
		}
	}
	var delims [32]int
	n := 0
	for i := scanStart; i < len(val) && n < len(delims); i++ {
		if isWrapperDelim(val[i]) {
			delims[n] = i
			n++
		}
	}
	if n == 0 {
		return false
	}
	overlapsDiff := func(lo, hi int) bool {
		return hi > diffLo && lo < diffHi
	}
	for a := 0; a < n; a++ {
		idx := delims[a]
		if idx >= 6 && overlapsDiff(0, idx) && check(val[:idx]) {
			return true
		}
		if len(val)-(idx+1) >= 6 && overlapsDiff(idx+1, len(val)) && check(val[idx+1:]) {
			return true
		}
		for b := a + 1; b < n; b++ {
			lo, hi := idx+1, delims[b]
			if hi-lo >= 6 && overlapsDiff(lo, hi) && check(val[lo:hi]) {
				return true
			}
		}
	}
	return false
}

// hasKnownTraceSegment enforces Rule 1 on CHANGED sub-segments of compound
// tracing headers (traceparent, b3, sentry-trace, x-cloud-trace-context,
// uber-trace-id, x-amzn-trace-id, tracestate). For matching key=value members
// (e.g. tracestate "vendor=payment_a8f3k2p9,dd=s:1" vs "vendor=payment_b7e4m1q2,dd=s:1"),
// delegates to hasKnownWrappedSegment so unchanged static wrapper prefixes
// ("payment_") never cause false reds while wrapped known IDs ("tok_<uuid>")
// are refused.
func hasKnownTraceSegment(opts Options, recVal, liveVal string) bool {
	if opts.IsKnownValue == nil && opts.IsKnownRecordedValue == nil && opts.SeenClear == nil {
		return false
	}
	parseMembers := func(val string) map[string]string {
		out := make(map[string]string)
		for _, item := range strings.FieldsFunc(val, func(r rune) bool { return r == ';' || r == ',' }) {
			item = strings.TrimSpace(item)
			if eq := strings.IndexByte(item, '='); eq > 0 && eq < len(item)-1 {
				k := strings.TrimSpace(item[:eq])
				v := strings.TrimSpace(item[eq+1:])
				if k != "" && v != "" {
					out[k] = v
				}
			}
		}
		return out
	}
	recKV := parseMembers(recVal)
	liveKV := parseMembers(liveVal)
	for k, rv := range recKV {
		lv, exists := liveKV[k]
		if !exists {
			if len(rv) >= 6 && (isKnownRec(opts, rv) || hasKnownDelimitedInner(rv, 0, len(rv), func(sub string) bool { return isKnownRec(opts, sub) })) {
				return true
			}
			continue
		}
		if rv == lv {
			continue
		}
		if isKnownPair(opts, rv, lv) || hasKnownWrappedSegment(opts, rv, lv) {
			return true
		}
	}
	for k, lv := range liveKV {
		if _, exists := recKV[k]; !exists {
			if len(lv) >= 6 && (isKnownLive(opts, lv) || hasKnownDelimitedInner(lv, 0, len(lv), func(sub string) bool { return isKnownLive(opts, sub) })) {
				return true
			}
		}
	}

	extractSegs := func(val string) map[string]struct{} {
		out := make(map[string]struct{})
		segs := strings.FieldsFunc(val, func(r rune) bool {
			return r == '-' || r == '_' || r == '/' || r == ':' || r == ';' || r == ',' || r == '='
		})
		for _, seg := range segs {
			seg = strings.TrimSpace(seg)
			if len(seg) >= 6 {
				out[seg] = struct{}{}
			}
		}
		return out
	}
	recSegs := extractSegs(recVal)
	liveSegs := extractSegs(liveVal)
	for s := range recSegs {
		if _, same := liveSegs[s]; same {
			continue
		}
		if isKnownRec(opts, s) {
			return true
		}
	}
	for s := range liveSegs {
		if _, same := recSegs[s]; same {
			continue
		}
		if isKnownLive(opts, s) {
			return true
		}
	}
	return false
}

func allowsOpaqueByContext(opts Options) bool {
	if opts.ObservedChanging {
		return true
	}
	if opts.FieldName != "" && opts.IsObservedChanging != nil && opts.IsObservedChanging(opts.FieldName) {
		return true
	}
	if opts.FieldName != "" && IsOpaqueTokenFieldName(opts.FieldName) {
		return true
	}
	return false
}

// IsOpaqueTokenFieldName reports whether fieldName's leaf identifier explicitly
// denotes a per-run opaque token/nonce/signature/state/csrf/idempotency/
// correlation/session/jti/etag/snowflake field (Rule 3).
func IsOpaqueTokenFieldName(fieldName string) bool {
	leaf := leafFieldName(fieldName)
	if leaf == "" {
		return false
	}
	low := strings.ToLower(leaf)
	if correlationHeaders[low] || credentialHeaders[low] {
		return true
	}
	switch low {
	case "token", "nonce", "signature", "sig", "state", "csrf", "xsrf",
		"jti", "etag", "jwt", "hmac", "snowflake", "snowflake_id",
		"api_key", "apikey",
		"idempotency_key", "idempotency-key", "idempotencykey",
		"request_id", "request-id", "requestid", "req_id", "reqid",
		"trace_id", "trace-id", "traceid", "span_id", "span-id", "spanid",
		"correlation_id", "correlation-id", "correlationid",
		"session_id", "session-id", "sessionid", "sid",
		"oauth_state", "auth_state", "pkce_state",
		"code_verifier", "code_challenge":
		return true
	}

	words := splitIdentifierWords(leaf)
	if len(words) == 0 {
		return false
	}
	last := words[len(words)-1]
	// Suffix match for "token" prevents false positives on "token_balance",
	// "token_count", "token_price", "token_symbol", "token_type".
	if last == "token" || last == "nonce" || last == "signature" || last == "jwt" || last == "hmac" || last == "etag" || last == "jti" || last == "verifier" || last == "challenge" {
		return true
	}
	for i, w := range words {
		switch w {
		case "csrf", "xsrf", "idempotency", "snowflake":
			return true
		case "state":
			// Only oauth/auth/pkce/csrf state — never order_state, payment_state,
			// billing_state, us_state, account_state.
			if i > 0 {
				prev := words[i-1]
				if prev == "oauth" || prev == "auth" || prev == "pkce" || prev == "csrf" {
					return true
				}
			}
		case "id":
			if i > 0 {
				switch words[i-1] {
				case "request", "req", "trace", "span", "correlation", "session",
					"invocation", "execution", "snowflake":
					return true
				}
			}
		}
	}
	return false
}

// IsCredentialFieldName reports whether fieldName denotes a credential/JWT
// field (e.g. authorization, access_token, id_token, refresh_token, jwt,
// assertion, credential, api_key, security_token).
func IsCredentialFieldName(fieldName string) bool {
	leaf := leafFieldName(fieldName)
	if leaf == "" {
		return false
	}
	low := strings.ToLower(leaf)
	if credentialHeaders[low] || low == "api_key" || low == "apikey" {
		return true
	}
	words := splitIdentifierWords(leaf)
	if len(words) == 0 {
		return false
	}
	last := words[len(words)-1]
	switch last {
	case "token", "jwt", "bearer", "credential", "credentials", "assertion", "authorization":
		return true
	}
	return false
}

func leafFieldName(fieldName string) string {
	s := strings.TrimSpace(fieldName)
	if s == "" {
		return ""
	}
	if idx := strings.LastIndexAny(s, "./"); idx >= 0 && idx+1 < len(s) {
		s = s[idx+1:]
	}
	if idx := strings.IndexByte(s, '['); idx > 0 {
		s = s[:idx]
	}
	return strings.TrimSpace(s)
}

func splitIdentifierWords(s string) []string {
	var words []string
	var cur []byte
	flush := func() {
		if len(cur) > 0 {
			words = append(words, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '_' || c == '-' || c == '.' || c == ':' || c == '/' || c == ' ':
			flush()
		case c >= 'A' && c <= 'Z':
			if len(cur) > 0 {
				prev := cur[len(cur)-1]
				nextLower := i+1 < len(s) && s[i+1] >= 'a' && s[i+1] <= 'z'
				if (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9') || (prev >= 'A' && prev <= 'Z' && nextLower) {
					flush()
				}
			}
			cur = append(cur, c)
		case (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9'):
			cur = append(cur, c)
		default:
			flush()
		}
	}
	flush()
	return words
}

// ── Structured ID matchers (Rule 4) ────────────────────────────────────────

func matchBareStructuredID(recVal, liveVal string) (Kind, bool) {
	if IsUUID(recVal) && IsUUID(liveVal) {
		if matchUUIDPair(recVal, liveVal) {
			return KindUUID, true
		}
		return KindNone, false
	}
	if IsUUIDNoDash(recVal) && IsUUIDNoDash(liveVal) {
		if matchUUIDNoDashPair(recVal, liveVal) {
			return KindUUID, true
		}
		return KindNone, false
	}
	if IsULID(recVal) && IsULID(liveVal) {
		if commonPrefixLen(recVal, liveVal)+commonSuffixLen(recVal, liveVal) < 18 {
			return KindULID, true
		}
		return KindNone, false
	}
	if IsObjectID(recVal) && IsObjectID(liveVal) {
		if commonPrefixLen(recVal, liveVal)+commonSuffixLen(recVal, liveVal) < 20 {
			return KindObjectID, true
		}
		return KindNone, false
	}
	if IsKSUID(recVal) && IsKSUID(liveVal) {
		if commonPrefixLen(recVal, liveVal)+commonSuffixLen(recVal, liveVal) < 14 {
			return KindKSUID, true
		}
		return KindNone, false
	}
	if len(recVal) == len(liveVal) && IsHexID(recVal) && IsHexID(liveVal) {
		// Reject counting/sequential hex IDs sharing >= half their chars.
		if commonPrefixLen(recVal, liveVal)+commonSuffixLen(recVal, liveVal) < len(recVal)/2 {
			return KindHexID, true
		}
		return KindNone, false
	}
	return KindNone, false
}

// IsUUID reports whether s is a genuine per-run dynamic RFC 4122/9562 UUID
// (version 1, 4, 6, or 7; RFC variant 8/9/a/b; non-zero/non-fixture entropy).
// Nil/max UUIDs, counting/low-entropy fixtures, and deterministic v3/v5 UUIDs
// return false (Rule 4).
func IsUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	var hexBuf [32]byte
	hi := 0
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
			hexBuf[hi] = toLowerASCII(s[i])
			hi++
		}
	}
	return isDynamicUUIDHex(hexBuf[:])
}

// IsUUIDNoDash reports whether s is a 32-hex-character dynamic RFC 4122/9562
// UUID without dashes (version 1/4/6/7, RFC variant, non-fixture entropy).
func IsUUIDNoDash(s string) bool {
	if len(s) != 32 {
		return false
	}
	var hexBuf [32]byte
	for i := 0; i < 32; i++ {
		if !isHexByte(s[i]) {
			return false
		}
		hexBuf[i] = toLowerASCII(s[i])
	}
	return isDynamicUUIDHex(hexBuf[:])
}

func isDynamicUUIDHex(hex32 []byte) bool {
	// Version nibble at hex index 12 (string index 14 with dashes):
	// allow ONLY dynamic versions 1 (time), 4 (random), 6 (reordered time),
	// and 7 (unix-ms time+random). Reject 0 (nil), 2, 3 (MD5), 5 (SHA-1), f.
	ver := hex32[12]
	if ver != '1' && ver != '4' && ver != '6' && ver != '7' {
		return false
	}
	// RFC 4122/9562 variant nibble at hex index 16 (string index 19 with dashes).
	v := hex32[16]
	if v != '8' && v != '9' && v != 'a' && v != 'b' {
		return false
	}
	return hasHighHexEntropy(hex32, 2.8, 7, 12)
}

func matchUUIDPair(recVal, liveVal string) bool {
	if recVal[14] != liveVal[14] {
		return false
	}
	recHex := stripDashesLower32(recVal)
	liveHex := stripDashesLower32(liveVal)
	return matchUUIDHexPair(recHex, liveHex)
}

func matchUUIDNoDashPair(recVal, liveVal string) bool {
	if toLowerASCII(recVal[12]) != toLowerASCII(liveVal[12]) {
		return false
	}
	return matchUUIDHexPair(strings.ToLower(recVal), strings.ToLower(liveVal))
}

func matchUUIDHexPair(recHex, liveHex string) bool {
	ver := recHex[12]
	switch ver {
	case '4':
		// Two independent v4 UUIDs never share >= 20 of 32 hex chars
		// (blocks counting fixture UUIDs like 550e8400-...-446655440001 vs 0002).
		return commonPrefixLen(recHex, liveHex)+commonSuffixLen(recHex, liveHex) < 20
	case '7', '6':
		// First 12 hex chars are the timestamp (may be identical within same ms/s).
		// Check independence on the random 16-hex tail (indices 16..32).
		recTail, liveTail := recHex[16:], liveHex[16:]
		return commonPrefixLen(recTail, liveTail)+commonSuffixLen(recTail, liveTail) < 12
	case '1':
		// Last 20 hex chars (time_mid + time_hi + clock-seq + MAC node) may be
		// identical on the same host within the same window; the 8-hex time_low
		// prefix changes every 100ns and must not be a 1-digit counter.
		recLow, liveLow := recHex[:8], liveHex[:8]
		return recLow != liveLow && commonPrefixLen(recLow, liveLow)+commonSuffixLen(recLow, liveLow) < 6
	default:
		return false
	}
}

func stripDashesLower32(uuid string) string {
	var b [32]byte
	j := 0
	for i := 0; i < len(uuid); i++ {
		if uuid[i] == '-' {
			continue
		}
		b[j] = toLowerASCII(uuid[i])
		j++
	}
	return string(b[:])
}

// IsULID reports whether s is a 26-character Crockford base32 ULID.
func IsULID(s string) bool {
	if len(s) != 26 || s[0] != '0' {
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

// IsObjectID reports whether s is a non-trivial 24-hex MongoDB ObjectID
// (rejecting all-zero / low-entropy fixture ObjectIDs per Rule 4).
func IsObjectID(s string) bool {
	if len(s) != 24 || !isMixedHex(s) {
		return false
	}
	return hasHighHexEntropy([]byte(strings.ToLower(s)), 2.8, 7, 10)
}

// IsHexID reports whether s is a high-entropy hex identifier (span ID, 8-byte
// nonce, 128-bit trace ID) of length 16..32 containing BOTH digits and hex
// letters. 40-char git SHAs, 64-char SHA-256 digests, pure decimal numbers,
// pure alphabetic words, and low-entropy/fixture hex strings return false.
func IsHexID(s string) bool {
	if len(s) < MinHexIDLen || len(s) > MaxHexIDLen {
		return false
	}
	if !isMixedHex(s) {
		return false
	}
	minEnt := 2.6
	minDistinct := 6
	if len(s) >= 24 {
		minEnt = 2.8
		minDistinct = 7
	}
	return hasHighHexEntropy([]byte(strings.ToLower(s)), minEnt, minDistinct, len(s)/2)
}

func hasHighHexEntropy(lowerHex []byte, minEnt float64, minDistinct, maxZeros int) bool {
	var seen [256]bool
	distinct := 0
	zeros := 0
	for _, c := range lowerHex {
		if c == '0' {
			zeros++
		}
		if !seen[c] {
			seen[c] = true
			distinct++
		}
	}
	if zeros > maxZeros || distinct < minDistinct {
		return false
	}
	return shannonEntropy(string(lowerHex)) >= minEnt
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

// IsKSUID reports whether s is a 27-character base62 KSUID. Real KSUIDs from
// 2014..2050 start with '0'..'4', contain digits, and have high entropy —
// rejecting 27-char PascalCase English words like CustomerAccountSubscription.
func IsKSUID(s string) bool {
	if len(s) != 27 {
		return false
	}
	if s[0] < '0' || s[0] > '4' {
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
	return hasDigit && (hasLower || hasUpper) && shannonEntropy(s) >= 3.2
}

// ── Wrapped / prefixed structured IDs (with delimiter backoff for v7/v1) ───

func isWrapperDelim(c byte) bool {
	return c == '-' || c == '_' || c == '/' || c == '.' || c == ':'
}

func isPrefixDelim(c byte) bool {
	return isWrapperDelim(c) || c == '{'
}

func isSuffixDelim(c byte) bool {
	return isWrapperDelim(c) || c == '}'
}

func isDeniedDigestPrefix(prefix string) bool {
	if len(prefix) < 4 || !isWrapperDelim(prefix[len(prefix)-1]) {
		return false
	}
	// Reject if ANY delimiter-separated label in prefix is a denied digest
	// label (blocks both "md5:" and sub-prefixed "md5:v1:", "digest/v1/").
	tokens := strings.FieldsFunc(strings.ToLower(prefix), func(r rune) bool {
		return r < 128 && (isWrapperDelim(byte(r)) || r == ' ')
	})
	for _, tok := range tokens {
		for _, label := range deniedDigestLabels {
			if tok == label {
				return true
			}
		}
	}
	return false
}

func isDeniedDigestSuffix(suffix string) bool {
	if len(suffix) < 4 || !isWrapperDelim(suffix[0]) {
		return false
	}
	tokens := strings.FieldsFunc(strings.ToLower(suffix), func(r rune) bool {
		return r < 128 && (isWrapperDelim(byte(r)) || r == ' ')
	})
	for _, tok := range tokens {
		for _, label := range deniedDigestLabels {
			if tok == label {
				return true
			}
		}
	}
	return false
}

func hasLeadingDeniedDigestPrefix(s string) bool {
	low := strings.ToLower(s)
	for _, label := range deniedDigestLabels {
		if len(low) > len(label) && strings.HasPrefix(low, label) && isWrapperDelim(low[len(label)]) {
			return true
		}
	}
	return false
}

// IsPrefixedStructuredID reports whether recVal and liveVal wrap a structured
// ID (UUID v1/v4/v6/v7, dashless UUID, ULID, ObjectID, KSUID, or 16..32-char
// HexID) with an identical static prefix, suffix, or both (e.g. "req-<uuid>",
// "<uuid>.json", "user/<oid>/avatar", "{<uuid>}"). Backs off across delimiter
// boundaries so prefixed UUID v7 (shared timestamp prefix) and UUID v1 (shared
// MAC suffix) match reliably, while digest prefixes ("sha256:", "md5:",
// "md5_", "etag:md5:", etc.) are refused.
func IsPrefixedStructuredID(recVal, liveVal string) bool {
	_, _, _, ok := extractPrefixedStructuredID(recVal, liveVal)
	return ok
}

func extractPrefixedStructuredID(recVal, liveVal string) (recMid, liveMid string, kind Kind, ok bool) {
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return "", "", KindNone, false
	}
	// Bare structured IDs have length in [MinHexIDLen (16), 36 (UUID)].
	// If length difference exceeds 20, no identical prefix+suffix can wrap two
	// bare structured IDs; also bound scanning for very large payloads.
	if len(recVal) > MaxJWTLen || len(liveVal) > MaxJWTLen {
		return "", "", KindNone, false
	}
	diffLen := len(recVal) - len(liveVal)
	if diffLen < -20 || diffLen > 20 {
		return "", "", KindNone, false
	}
	lcp := commonPrefixLen(recVal, liveVal)
	lcpDelim := lcp
	for lcpDelim > 0 && !isPrefixDelim(recVal[lcpDelim-1]) {
		lcpDelim--
	}
	if lcpDelim > 0 && isDeniedDigestPrefix(recVal[:lcpDelim]) {
		return "", "", KindNone, false
	}
	fullLCS := commonSuffixLen(recVal[lcp:], liveVal[lcp:])
	lcsDelim := fullLCS
	for lcsDelim > 0 && !isSuffixDelim(recVal[len(recVal)-lcsDelim]) {
		lcsDelim--
	}
	if lcsDelim > 0 && isDeniedDigestSuffix(recVal[len(recVal)-lcsDelim:]) {
		return "", "", KindNone, false
	}
	// Because max bare structured ID length is 36, the inner ID cannot start
	// earlier than lcp-36 (otherwise recVal[p:] and liveVal[p:] would still
	// share >36 chars before diverging — impossible for a 36-char UUID).
	minP := lcp - 36
	if minP < 0 {
		minP = 0
	}
	for p := lcp; p >= minP; p-- {
		if p > 0 && !isPrefixDelim(recVal[p-1]) {
			continue
		}
		recRem, liveRem := recVal[p:], liveVal[p:]
		lcs := fullLCS
		if lcp == len(recVal) || lcp == len(liveVal) {
			lcs = commonSuffixLen(recRem, liveRem)
		}
		minS := lcs - 36
		if minS < 0 {
			minS = 0
		}
		for s := lcs; s >= minS; s-- {
			if s > 0 && !isSuffixDelim(recRem[len(recRem)-s]) {
				continue
			}
			if p == 0 && s == 0 {
				continue
			}
			rLen := len(recRem) - s
			lLen := len(liveRem) - s
			if rLen < MinHexIDLen || lLen < MinHexIDLen || rLen > 36 || lLen > 36 {
				continue
			}
			openBrace := p > 0 && recVal[p-1] == '{'
			closeBrace := s > 0 && recRem[len(recRem)-s] == '}'
			if openBrace != closeBrace {
				continue
			}
			rMid := recRem[:rLen]
			lMid := liveRem[:lLen]
			if rMid == lMid {
				continue
			}
			if k, matched := matchBareStructuredID(rMid, lMid); matched {
				return rMid, lMid, k, true
			}
		}
	}
	return "", "", KindNone, false
}

// extractWrappedOpaqueToken extracts an inner opaque/NanoID/CUID/Stripe token
// wrapped in identical prefix/suffix (e.g. "files/V1StGXR8_Z5jdHi6B-myT/download",
// "payments/pi_3N8xK2LkdIwHu7ix0aB1cD2e/confirm", "cus_NffrFeUfNV2Hib") ONLY
// when called from a dynamic field name or ObservedChanging context (Rule 3).
// Bounded to O(N) time and O(1) per-iteration allocations even on large inputs.
func extractWrappedOpaqueToken(recVal, liveVal string) (recMid, liveMid string, ok bool) {
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return "", "", false
	}
	if len(recVal) > MaxJWTLen || len(liveVal) > MaxJWTLen {
		return "", "", false
	}
	diffLen := len(recVal) - len(liveVal)
	if diffLen < -(MaxOpaqueTokenLen-12) || diffLen > (MaxOpaqueTokenLen-12) {
		return "", "", false
	}
	lcp := commonPrefixLen(recVal, liveVal)
	// Back lcp/fullLCS down to wrapper delimiters ONCE before the loops so
	// digest labels (e.g. "etag:md5:a8ef..." vs "etag:md5:a91b..." sharing 'a')
	// are refused in O(N) with zero inner-loop allocations.
	lcpDelim := lcp
	for lcpDelim > 0 && !isWrapperDelim(recVal[lcpDelim-1]) {
		lcpDelim--
	}
	if lcpDelim > 0 && isDeniedDigestPrefix(recVal[:lcpDelim]) {
		return "", "", false
	}
	fullLCS := commonSuffixLen(recVal[lcp:], liveVal[lcp:])
	lcsDelim := fullLCS
	for lcsDelim > 0 && !isWrapperDelim(recVal[len(recVal)-lcsDelim]) {
		lcsDelim--
	}
	if lcsDelim > 0 && isDeniedDigestSuffix(recVal[len(recVal)-lcsDelim:]) {
		return "", "", false
	}
	// If the differing middle alone exceeds MaxOpaqueTokenLen, no valid
	// wrapped opaque token can fit regardless of prefix/suffix trim.
	if len(recVal)-lcp-fullLCS > MaxOpaqueTokenLen || len(liveVal)-lcp-fullLCS > MaxOpaqueTokenLen {
		return "", "", false
	}
	minP := lcp - MaxOpaqueTokenLen
	if minP < 0 {
		minP = 0
	}
	for p := lcp; p >= minP; p-- {
		if p > 0 && !isWrapperDelim(recVal[p-1]) {
			continue
		}
		recRem, liveRem := recVal[p:], liveVal[p:]
		lcs := fullLCS
		if len(recRem)-lcs > MaxOpaqueTokenLen || len(liveRem)-lcs > MaxOpaqueTokenLen {
			break
		}
		minS := lcs - MaxOpaqueTokenLen
		if minS < 0 {
			minS = 0
		}
		for s := lcs; s >= minS; s-- {
			if s > 0 && !isWrapperDelim(recRem[len(recRem)-s]) {
				continue
			}
			if p == 0 && s == 0 {
				continue
			}
			rLen := len(recRem) - s
			lLen := len(liveRem) - s
			if rLen < 12 || lLen < 12 || rLen > MaxOpaqueTokenLen || lLen > MaxOpaqueTokenLen {
				continue
			}
			rMid := recRem[:rLen]
			lMid := liveRem[:lLen]
			if rMid == lMid {
				continue
			}
			if isVersionLike(rMid) || isVersionLike(lMid) || isHexDigestLen(rMid) || isHexDigestLen(lMid) || isAnyUUIDSyntax(rMid) || isAnyUUIDSyntax(lMid) {
				continue
			}
			if isNamedOpaqueTokenInner(rMid) && isNamedOpaqueTokenInner(lMid) && tokensPairwiseIndependent(rMid, lMid) {
				if isAnyStructuredOrDigest(rMid) || isAnyStructuredOrDigest(lMid) {
					return "", "", false
				}
				return rMid, lMid, true
			}
		}
	}
	return "", "", false
}

func isNamedOpaqueTokenInner(s string) bool {
	if len(s) < 12 || len(s) > MaxOpaqueTokenLen {
		return false
	}
	var hasLower, hasUpper, hasDigit bool
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			hasDigit = true
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		case c == '-' || c == '_':
		default:
			return false
		}
	}
	if !hasDigit || (!hasLower && !hasUpper) {
		return false
	}
	return shannonEntropy(s) >= 3.2
}

func isStructuredOrDigestSegment(sub string) bool {
	return isBareStructuredID(sub) || isAnyUUIDSyntax(sub) || isHexDigestLen(sub)
}

func containsDeniedDigestLabel(s string) bool {
	tokens := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return r < 128 && (isWrapperDelim(byte(r)) || r == ' ')
	})
	if len(tokens) < 2 {
		return false
	}
	for _, tok := range tokens {
		for _, label := range deniedDigestLabels {
			if tok == label {
				return true
			}
		}
	}
	return false
}

func isAnyStructuredOrDigest(s string) bool {
	if isStructuredOrDigestSegment(s) || hasLeadingDeniedDigestPrefix(s) {
		return true
	}
	// Bound substring scanning: oversized base64/JWT tokens (> MaxOpaqueTokenLen)
	// cannot be wrapped structured IDs or git/SHA-256 digests, and the inner
	// window is capped at 128 bytes (max SHA-512 hex length) so runtime is O(N).
	if len(s) > MaxOpaqueTokenLen {
		return false
	}
	if containsDeniedDigestLabel(s) {
		return true
	}
	for i := 0; i < len(s); i++ {
		if !isWrapperDelim(s[i]) {
			continue
		}
		if i > 0 && i <= 128 && isStructuredOrDigestSegment(s[:i]) {
			return true
		}
		if i+1 < len(s) && len(s)-(i+1) <= 128 && isStructuredOrDigestSegment(s[i+1:]) {
			return true
		}
		limit := i + 1 + 129
		if limit > len(s) {
			limit = len(s)
		}
		for j := i + 1; j < limit; j++ {
			if isWrapperDelim(s[j]) && j > i+1 && isStructuredOrDigestSegment(s[i+1:j]) {
				return true
			}
		}
	}
	return false
}

// isAnyUUIDSyntax matches ANY 8-4-4-4-12 hex UUID (including nil, max, v3, v5,
// fixture UUIDs) so a rejected UUID can NEVER fall through to KindOpaqueToken.
func isAnyUUIDSyntax(s string) bool {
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

// isHexDigestLen reports whether s is a 40-char (SHA-1 / git SHA), 64-char
// (SHA-256), 96-char (SHA-384), or 128-char (SHA-512) pure hex digest.
func isHexDigestLen(s string) bool {
	switch len(s) {
	case 40, 64, 96, 128:
		for i := 0; i < len(s); i++ {
			if !isHexByte(s[i]) {
				return false
			}
		}
		return true
	}
	return false
}

func isBareStructuredID(s string) bool {
	return IsUUID(s) || IsUUIDNoDash(s) || IsULID(s) || IsObjectID(s) || IsKSUID(s) || IsHexID(s)
}

// ── Opaque tokens, Base64 tokens, JWTs, Snowflakes (Rules 3 & 4) ───────────

// IsHighEntropyOpaqueToken reports whether s satisfies the strict generic
// opaque token predicate: length in [20, 256], digits AND letters (never
// pure-letter CamelCase words like OrderPaymentCancelled), not a git SHA or
// hex digest, not a SemVer/version string, and Shannon entropy >= 3.5 bits/char.
// Note: MatchIDOrToken only accepts this class under Rule 3 (explicit dynamic
// field/header name OR ObservedChanging).
func IsHighEntropyOpaqueToken(s string) bool {
	if len(s) < MinOpaqueTokenLen || len(s) > MaxOpaqueTokenLen {
		return false
	}
	if isHexDigestLen(s) || isVersionLike(s) {
		return false
	}
	var hasLower, hasUpper, hasDigit bool
	var symCount int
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
			symCount++
		default:
			return false
		}
	}
	if !hasDigit || (!hasLower && !hasUpper) {
		return false
	}
	if symCount >= 3 && strings.ContainsAny(s, ".-") {
		return false
	}
	return shannonEntropy(s) >= MinOpaqueTokenEntropy
}

// IsBase64Token reports whether s is a standard or URL-safe Base64 token
// (containing '+', '/', or '=') decoding to >= 16 high-entropy bytes.
func IsBase64Token(s string) bool {
	if len(s) < 22 || len(s) > MaxJWTLen {
		return false
	}
	if isHexDigestLen(s) || isVersionLike(s) {
		return false
	}
	var hasPlus, hasSlash, hasEq bool
	var hasUpper, hasLower, hasDigit bool
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= '0' && c <= '9':
			hasDigit = true
		case c == '+':
			hasPlus = true
		case c == '/':
			hasSlash = true
		case c == '=':
			hasEq = true
		case c == '-' || c == '_':
		default:
			return false
		}
	}
	if !hasPlus && !hasSlash && !hasEq {
		return false
	}
	if hasSlash {
		slashOnly := !hasPlus && !hasEq
		if slashOnly && (!hasUpper || !hasLower || !hasDigit) {
			return false
		}
		if !base64SlashSegmentsAllowed(s, slashOnly) {
			return false
		}
	}
	decoded, ok := decodeBase64Flexible(s)
	if !ok || len(decoded) < 16 {
		return false
	}
	return shannonEntropy(string(decoded)) >= 3.0
}

// base64SlashSegmentsAllowed rejects URL/commit paths masquerading as unpadded
// standard Base64 (e.g. "orgs/acme/invoices/10042", "Orgs/Acme/Invoices/10042",
// or >256 B ".../commit/<40hex>") in a single O(N) zero-allocation pass.
func base64SlashSegmentsAllowed(s string, slashOnly bool) bool {
	hasMixedAlphaDigitSeg := false
	hasInternalUpper := false
	for start := 0; start <= len(s); {
		end := start
		for end < len(s) && s[end] != '/' {
			end++
		}
		seg := s[start:end]
		if len(seg) > 0 {
			if isHexDigestLen(seg) || isAnyUUIDSyntax(seg) {
				return false
			}
			if slashOnly {
				for _, label := range deniedDigestLabels {
					if strings.EqualFold(seg, label) {
						return false
					}
				}
				var segLetter, segDigit bool
				for j := 0; j < len(seg); j++ {
					c := seg[j]
					switch {
					case c >= 'A' && c <= 'Z':
						segLetter = true
						if j > 0 {
							hasInternalUpper = true
						}
					case c >= 'a' && c <= 'z':
						segLetter = true
					case c >= '0' && c <= '9':
						segDigit = true
					}
				}
				if segLetter && segDigit {
					hasMixedAlphaDigitSeg = true
				}
			}
		}
		if end == len(s) {
			break
		}
		start = end + 1
	}
	if slashOnly && (!hasMixedAlphaDigitSeg || !hasInternalUpper) {
		return false
	}
	return true
}

// isBase64LikeToken accepts either an explicit IsBase64Token (with '+', '/',
// '=') OR an unpadded high-entropy [A-Za-z0-9_-] Base64 token decoding to
// >= 15 high-entropy bytes so pairs where one random unpadded Base64 token
// contains '+'/'/' and the other contains only alphanumerics still match.
func isBase64LikeToken(s string) bool {
	if IsBase64Token(s) {
		return true
	}
	if !IsHighEntropyOpaqueToken(s) || strings.ContainsRune(s, '.') {
		return false
	}
	decoded, ok := decodeBase64Flexible(s)
	return ok && len(decoded) >= 15 && shannonEntropy(string(decoded)) >= 3.0
}

func decodeBase64Flexible(s string) ([]byte, bool) {
	var decoded []byte
	var err error
	if strings.ContainsAny(s, "+/") {
		if strings.HasSuffix(s, "=") {
			decoded, err = base64.StdEncoding.DecodeString(s)
		} else {
			decoded, err = base64.RawStdEncoding.DecodeString(s)
		}
	} else {
		if strings.HasSuffix(s, "=") {
			decoded, err = base64.StdEncoding.DecodeString(s)
			if err != nil {
				decoded, err = base64.URLEncoding.DecodeString(s)
			}
		} else {
			decoded, err = base64.RawURLEncoding.DecodeString(s)
			if err != nil {
				decoded, err = base64.RawStdEncoding.DecodeString(s)
			}
		}
	}
	return decoded, err == nil
}

// looksLikeJWT detects any 3-segment JWS/JWT regardless of length or signature
// length (including RFC 7519 alg:"none" unsecured JWTs and oversized JWTs) so
// they NEVER bypass claim verification in credential headers or cookies.
func looksLikeJWT(s string) bool {
	if len(s) < 16 {
		return false
	}
	d1 := strings.IndexByte(s, '.')
	if d1 < 8 {
		return false
	}
	d2 := strings.IndexByte(s[d1+1:], '.')
	if d2 < 2 {
		return false
	}
	d2 += d1 + 1
	if strings.IndexByte(s[d2+1:], '.') >= 0 {
		return false
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(s[:d1])
	if err != nil {
		return false
	}
	var hdr map[string]any
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		return false
	}
	alg, ok := hdr["alg"].(string)
	return ok && alg != ""
}

// IsJWT reports whether s is a well-formed signed 3-segment JWS/JWT
// (<base64url-header>.<base64url-payload>.<base64url-sig>) up to MaxJWTLen
// whose header JSON contains a non-"none" "alg", payload is a JSON object,
// and signature is >= 16 base64url chars.
func IsJWT(s string) bool {
	if len(s) < 30 || len(s) > MaxJWTLen {
		return false
	}
	if !looksLikeJWT(s) {
		return false
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 || len(parts[2]) < 16 {
		return false
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return false
	}
	var hdr map[string]any
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		return false
	}
	if alg, ok := hdr["alg"].(string); !ok || alg == "" || strings.EqualFold(alg, "none") {
		return false
	}
	payBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	var pay map[string]any
	if err := json.Unmarshal(payBytes, &pay); err != nil || pay == nil {
		return false
	}
	if _, err := base64.RawURLEncoding.DecodeString(parts[2]); err != nil {
		return false
	}
	return true
}

// jwtVolatileClaims is the closed set of per-run temporal/nonce JWT claims
// permitted to change across record and replay. Every other claim (sub, iss,
// aud, user_id, is_admin, oid, tid, groups, permissions, roles, tenant, etc.)
// MUST match identically so another user's or role's JWT is always refused.
var jwtVolatileClaims = map[string]bool{
	"iat":        true,
	"exp":        true,
	"nbf":        true,
	"jti":        true,
	"auth_time":  true,
	"nonce":      true,
	"sid":        true,
	"updated_at": true,
	"c_hash":     true,
	"at_hash":    true,
	"s_hash":     true,
}

func matchJWT(recJWT, liveJWT string, opts Options) bool {
	if isKnownPair(opts, recJWT, liveJWT) {
		return false
	}
	recPay, ok1 := decodeJWTPayload(recJWT)
	livePay, ok2 := decodeJWTPayload(liveJWT)
	if !ok1 || !ok2 {
		return false
	}
	for k, rv := range recPay {
		if jwtVolatileClaims[k] {
			continue
		}
		lv, exists := livePay[k]
		if !exists {
			return false
		}
		rb, err1 := json.Marshal(rv)
		lb, err2 := json.Marshal(lv)
		if err1 != nil || err2 != nil || string(rb) != string(lb) {
			return false
		}
	}
	for k := range livePay {
		if jwtVolatileClaims[k] {
			continue
		}
		if _, exists := recPay[k]; !exists {
			return false
		}
	}
	return true
}

func decodeJWTPayload(jwt string) (map[string]any, bool) {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var pay map[string]any
	if err := dec.Decode(&pay); err != nil || pay == nil {
		return nil, false
	}
	return pay, true
}

// IsSnowflake reports whether s is an 18–19 digit 64-bit Snowflake ID
// (e.g. Twitter/Discord/Instagram). Only accepted by MatchIDOrToken when
// opts.FieldName is an explicit dynamic field name or ObservedChanging (Rule 3).
func IsSnowflake(s string) bool {
	if len(s) != 18 && len(s) != 19 {
		return false
	}
	if s[0] == '0' || !isAllDigits(s) {
		return false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v < (1<<22) {
		return false
	}
	return true
}

func tokensPairwiseIndependent(recVal, liveVal string) bool {
	minLen := len(recVal)
	if len(liveVal) < minLen {
		minLen = len(liveVal)
	}
	if minLen == 0 {
		return false
	}
	shared := commonPrefixLen(recVal, liveVal) + commonSuffixLen(recVal, liveVal)
	return shared*4 <= minLen
}

func isVersionLike(s string) bool {
	t := s
	if len(t) > 1 && (t[0] == 'v' || t[0] == 'V') && t[1] >= '0' && t[1] <= '9' {
		t = t[1:]
	}
	parts := strings.SplitN(t, ".", 3)
	if len(parts) < 3 {
		return false
	}
	if !isAllDigits(parts[0]) || !isAllDigits(parts[1]) {
		return false
	}
	p2 := parts[2]
	if len(p2) == 0 || p2[0] < '0' || p2[0] > '9' {
		return false
	}
	return true
}

// ── Correlation / tracing header validators (Rule 2) ───────────────────────

func isCorrelationTraceValue(hdrLower, recVal, liveVal string) bool {
	switch hdrLower {
	case "traceparent":
		return isW3CTraceparent(recVal) && isW3CTraceparent(liveVal)
	case "x-amzn-trace-id":
		return isAmznTraceID(recVal) && isAmznTraceID(liveVal)
	case "b3":
		return isSingleHeaderB3(recVal) && isSingleHeaderB3(liveVal)
	case "x-b3-traceid", "x-b3-spanid", "x-b3-parentspanid":
		return isNonZeroHexToken(recVal, 16, 32) && isNonZeroHexToken(liveVal, 16, 32)
	case "sentry-trace":
		return isSentryTrace(recVal) && isSentryTrace(liveVal)
	case "x-datadog-trace-id", "x-datadog-parent-id":
		return isDatadogTraceID(recVal) && isDatadogTraceID(liveVal)
	case "x-cloud-trace-context":
		return isCloudTraceContext(recVal) && isCloudTraceContext(liveVal)
	case "uber-trace-id":
		return isUberTraceID(recVal) && isUberTraceID(liveVal)
	case "tracestate":
		return isW3CTracestate(recVal) && isW3CTracestate(liveVal)
	case "sec-websocket-key":
		return isWebSocketKey(recVal) && isWebSocketKey(liveVal)
	}
	return false
}

func isShortCorrelationID(hdrLower, recVal, liveVal string, opts Options) bool {
	switch hdrLower {
	case "x-request-id", "x-correlation-id", "x-trace-id", "x-span-id",
		"idempotency-key", "x-idempotency-key", "x-csrf-token", "x-xsrf-token":
	default:
		return false
	}
	// Only handle short IDs where at least one side is < MinOpaqueTokenLen
	// (longer values are handled strictly by MatchIDOrToken).
	if len(recVal) >= MinOpaqueTokenLen && len(liveVal) >= MinOpaqueTokenLen {
		return false
	}
	if len(recVal) > 32 || len(liveVal) > 32 {
		return false
	}
	if isAnyStructuredOrDigest(recVal) || isAnyStructuredOrDigest(liveVal) {
		return false
	}
	if isVersionLike(recVal) || isVersionLike(liveVal) {
		return false
	}
	if !isShortAlnumID(recVal) || !isShortAlnumID(liveVal) {
		return false
	}
	// Strip BOTH identical prefix AND identical suffix on wrapper delimiters
	// (e.g. "req-a8f3k2p90x-1" -> "a8f3k2p90x") so Rule 1 known-value and
	// pairwise independence apply cleanly to the varying inner token.
	lcp := commonPrefixLen(recVal, liveVal)
	for lcp > 0 && !isWrapperDelim(recVal[lcp-1]) {
		lcp--
	}
	rRem, lRem := recVal[lcp:], liveVal[lcp:]
	lcs := commonSuffixLen(rRem, lRem)
	for lcs > 0 && !isWrapperDelim(rRem[len(rRem)-lcs]) {
		lcs--
	}
	rInner, lInner := rRem[:len(rRem)-lcs], lRem[:len(lRem)-lcs]
	if len(rInner) < 6 || len(lInner) < 6 {
		return false
	}
	if isKnownPair(opts, rInner, lInner) || hasKnownWrappedSegment(opts, recVal, liveVal) {
		return false
	}
	return tokensPairwiseIndependent(rInner, lInner)
}

func isShortAlnumID(s string) bool {
	if len(s) < 8 || len(s) > 32 {
		return false
	}
	var hasDigit, hasAlpha bool
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			hasDigit = true
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
			hasAlpha = true
		case c == '-' || c == '_' || c == '.' || c == '+' || c == '/' || c == '=':
		default:
			return false
		}
	}
	return hasDigit && hasAlpha && shannonEntropy(s) >= 2.5
}

func isW3CTraceparent(s string) bool {
	parts := strings.Split(s, "-")
	return len(parts) == 4 &&
		isHexToken(parts[0], 2, 2) &&
		isNonZeroHexToken(parts[1], 32, 32) &&
		isNonZeroHexToken(parts[2], 16, 16) &&
		isHexToken(parts[3], 2, 2)
}

func isW3CTracestate(s string) bool {
	if s == "" || strings.ContainsAny(s, " \t\r\n") {
		return false
	}
	members := strings.Split(s, ",")
	if len(members) == 0 {
		return false
	}
	for _, m := range members {
		eq := strings.IndexByte(m, '=')
		if eq <= 0 || eq == len(m)-1 {
			return false
		}
	}
	return true
}

func isAmznTraceID(s string) bool {
	for _, part := range strings.Split(s, ";") {
		p := strings.TrimSpace(part)
		rest, ok := strings.CutPrefix(p, "Root=1-")
		if !ok {
			continue
		}
		segs := strings.Split(rest, "-")
		if len(segs) == 2 && isHexToken(segs[0], 8, 8) && isHexToken(segs[1], 24, 24) {
			return true
		}
	}
	return false
}

func isSingleHeaderB3(s string) bool {
	parts := strings.Split(s, "-")
	if len(parts) < 2 || len(parts) > 4 {
		return false
	}
	if !isNonZeroHexToken(parts[0], 16, 32) || (len(parts[0]) != 16 && len(parts[0]) != 32) {
		return false
	}
	if !isNonZeroHexToken(parts[1], 16, 16) {
		return false
	}
	if len(parts) >= 3 && parts[2] != "0" && parts[2] != "1" && parts[2] != "d" && parts[2] != "" {
		return false
	}
	if len(parts) == 4 && !isNonZeroHexToken(parts[3], 16, 16) {
		return false
	}
	return true
}

func isSentryTrace(s string) bool {
	parts := strings.Split(s, "-")
	if len(parts) != 2 && len(parts) != 3 {
		return false
	}
	if !isNonZeroHexToken(parts[0], 32, 32) || !isNonZeroHexToken(parts[1], 16, 16) {
		return false
	}
	if len(parts) == 3 && parts[2] != "0" && parts[2] != "1" {
		return false
	}
	return true
}

func isDatadogTraceID(s string) bool {
	if s == "" || s == "0" {
		return false
	}
	if isAllDigits(s) && len(s) >= 6 && len(s) <= 20 {
		_, err := strconv.ParseUint(s, 10, 64)
		return err == nil
	}
	return isNonZeroHexToken(s, 16, 32)
}

func isCloudTraceContext(s string) bool {
	slash := strings.IndexByte(s, '/')
	if slash != 32 || !isNonZeroHexToken(s[:32], 32, 32) {
		return false
	}
	rest := s[33:]
	if semi := strings.IndexByte(rest, ';'); semi >= 0 {
		rest = rest[:semi]
	}
	if rest == "" || !isAllDigits(rest) {
		return false
	}
	_, err := strconv.ParseUint(rest, 10, 64)
	return err == nil
}

func isUberTraceID(s string) bool {
	parts := strings.Split(s, ":")
	if len(parts) != 4 {
		return false
	}
	return isNonZeroHexToken(parts[0], 8, 32) &&
		isNonZeroHexToken(parts[1], 8, 16) &&
		isHexToken(parts[2], 1, 16) &&
		isHexToken(parts[3], 1, 2)
}

func isWebSocketKey(s string) bool {
	if len(s) != 24 || !strings.HasSuffix(s, "==") {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	return err == nil && len(raw) == 16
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

func isNonZeroHexToken(s string, minLen, maxLen int) bool {
	if !isHexToken(s, minLen, maxLen) {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] != '0' {
			return true
		}
	}
	return false
}

// ── Timestamp parsing (Rule 5) ─────────────────────────────────────────────

type tsFormat uint8

const (
	tsFormatNone tsFormat = iota
	tsFormatRFC3339
	tsFormatSQLWithTZ
	tsFormatHTTPDate
	tsFormatAmzDate
	tsFormatNaiveDateTime
	tsFormatNaiveISOT
	tsFormatUnixSec
	tsFormatUnixMilli
	tsFormatUnixMicro
	tsFormatUnixNano
)

func isNumericEpochFormat(f tsFormat) bool {
	switch f {
	case tsFormatUnixSec, tsFormatUnixMilli, tsFormatUnixMicro, tsFormatUnixNano:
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

func isNaiveDateTimeCandidate(s string) bool {
	if len(s) < 19 || s[4] != '-' || s[7] != '-' || s[13] != ':' || s[16] != ':' {
		return false
	}
	if s[10] != ' ' && s[10] != 'T' && s[10] != 't' {
		return false
	}
	tail := s[19:]
	return !strings.ContainsAny(tail, "Zz+- ")
}

func parseTimestamp(s string, loc *time.Location) (time.Time, tsFormat) {
	if s == "" {
		return time.Time{}, tsFormatNone
	}
	if loc == nil {
		loc = time.UTC
	}

	// 1. AWS SigV4 X-Amz-Date: "20060102T150405Z"
	if len(s) == 16 && s[8] == 'T' && s[15] == 'Z' {
		if t, err := time.Parse("20060102T150405Z", s); err == nil {
			return t, tsFormatAmzDate
		}
	}

	// 2. ISO-8601 / RFC3339 / Java ZonedDateTime / no-colon or 2-digit offset.
	if len(s) >= 20 && s[4] == '-' && s[7] == '-' && (s[10] == 'T' || s[10] == 't') {
		iso := s
		if s[10] == 't' {
			iso = s[:10] + "T" + s[11:]
		}
		if strings.HasSuffix(iso, "z") {
			iso = iso[:len(iso)-1] + "Z"
		}
		// Java ZonedDateTime: strip trailing "[Region/Zone]".
		if br := strings.IndexByte(iso, '['); br > 19 && strings.HasSuffix(iso, "]") {
			iso = iso[:br]
		}
		for _, layout := range []string{
			time.RFC3339Nano,
			time.RFC3339,
			"2006-01-02T15:04:05.999999999-0700",
			"2006-01-02T15:04:05-0700",
			"2006-01-02T15:04:05.999999999-07",
			"2006-01-02T15:04:05-07",
		} {
			if t, err := time.Parse(layout, iso); err == nil {
				return t, tsFormatRFC3339
			}
		}
	}

	// 3. Naive ISO-8601 with 'T' (Java LocalDateTime / Python naive isoformat).
	if len(s) >= 19 && s[4] == '-' && s[7] == '-' && (s[10] == 'T' || s[10] == 't') && s[13] == ':' && s[16] == ':' {
		iso := s
		if s[10] == 't' {
			iso = s[:10] + "T" + s[11:]
		}
		for _, layout := range []string{"2006-01-02T15:04:05.999999999", "2006-01-02T15:04:05"} {
			if t, err := time.ParseInLocation(layout, iso, loc); err == nil {
				return t, tsFormatNaiveISOT
			}
		}
	}

	// 4. SQL / PostgreSQL timestamptz / Python str(datetime(UTC)) / Go time.String().
	if len(s) >= 19 && s[4] == '-' && s[7] == '-' && s[10] == ' ' && s[13] == ':' && s[16] == ':' {
		clean := s
		if mIdx := strings.Index(clean, " m="); mIdx > 19 {
			clean = clean[:mIdx]
		}
		for _, layout := range []string{
			"2006-01-02 15:04:05.999999999-07:00",
			"2006-01-02 15:04:05-07:00",
			"2006-01-02 15:04:05.999999999-0700",
			"2006-01-02 15:04:05-0700",
			"2006-01-02 15:04:05.999999999-07",
			"2006-01-02 15:04:05-07",
			"2006-01-02 15:04:05.999999999Z07:00",
			"2006-01-02 15:04:05.999999999 -0700 MST",
			"2006-01-02 15:04:05 -0700 MST",
			"2006-01-02 15:04:05.999999999 -0700 -0700",
			"2006-01-02 15:04:05 -0700 -0700",
		} {
			if t, err := time.Parse(layout, clean); err == nil {
				return t, tsFormatSQLWithTZ
			}
		}
		for _, layout := range []string{"2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05"} {
			if t, err := time.ParseInLocation(layout, s, loc); err == nil {
				return t, tsFormatNaiveDateTime
			}
		}
	}

	// 5. HTTP-date / RFC 1123 / RFC 2822 / RFC 850 / JS Date.toString().
	if len(s) >= 20 && ((s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= 'a' && s[0] <= 'z')) {
		clean := s
		if paren := strings.Index(clean, " ("); paren > 20 && strings.HasSuffix(clean, ")") {
			clean = clean[:paren]
		}
		for _, layout := range []string{
			http.TimeFormat,
			time.RFC1123,
			time.RFC1123Z,
			"Mon, 2 Jan 2006 15:04:05 -0700",
			"Mon, 2 Jan 2006 15:04:05 MST",
			time.RFC850,
			time.RFC822,
			time.RFC822Z,
			"Mon Jan 02 2006 15:04:05 GMT-0700",
			"Mon Jan 2 2006 15:04:05 GMT-0700",
		} {
			if t, err := time.Parse(layout, clean); err == nil {
				return t, tsFormatHTTPDate
			}
		}
	}

	// 6. Decimal Unix seconds (Python time.time()): 10 digits + "." + >=1 digits.
	if dot := strings.IndexByte(s, '.'); dot == 10 && len(s) > 11 && len(s) <= 30 {
		intPart, fracPart := s[:dot], s[dot+1:]
		if isAllDigits(intPart) && isAllDigits(fracPart) {
			sec, err := strconv.ParseInt(intPart, 10, 64)
			if err == nil && sec >= 946684800 && sec <= 4102444800 {
				if len(fracPart) > 9 {
					fracPart = fracPart[:9]
				}
				padded := fracPart + strings.Repeat("0", 9-len(fracPart))
				nsec, nerr := strconv.ParseInt(padded, 10, 64)
				if nerr == nil {
					return time.Unix(sec, nsec).UTC(), tsFormatUnixSec
				}
			}
		}
	}

	// 7. Bare integer Unix epochs (sec/ms/us/ns).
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

// ── Small pure helpers ─────────────────────────────────────────────────────

func commonPrefixLen(a, b string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

func commonSuffixLen(a, b string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	i := 0
	for i < n && a[len(a)-1-i] == b[len(b)-1-i] {
		i++
	}
	return i
}

func toLowerASCII(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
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
