// Package dynamicval provides the single shared closed-allowlist matcher for
// per-run dynamic values across all Keploy protocol parsers (HTTP/1.1, HTTP/2,
// gRPC, MongoDB, SQL, Redis, Kafka, generic).
//
// Origin and type rules:
// 1. Origin decides first: a value seen "from outside" (the open test's own
// inbound request or any recorded answer) is NEVER changing by nature, for
// every kind, including inner IDs inside wrappers and headers. The sole
// exception is credential rotation when both recorded and live credentials
// come from answers of the same token call (opts.IsCredentialRotation).
// 2. Headers: allow-list ONLY (date, correlation/tracing/webhook-signature,
// and credential headers). Any other header is exact. Credentials enforce
// same scheme, Basic keeps its user, Digest/SharedKey/OAuth/Signature keep
// their identity fields, unknown parameterized schemes are refused, JWTs
// enforce identical non-temporal claims, Cookies are per-name session/token
// only, and non-JWT credentials/cookies require token shape (never words).
// 3. No guessing in free text: bare 16..32-char hex IDs, opaque/Base64/NanoID
// tokens, long hex tokens (32..512 hex), JWTs, and Snowflakes pass ONLY in
// fields/headers whose name explicitly says so (or ObservedChanging).
// Digest/hash/IBAN/entity-token field names (md5, sha*, hash, checksum,
// digest, fingerprint, etag, commit, iban, payment_token, card_token,
// device_token, customer_token, order.state) are always exact.
// 4. Valid IBANs, bare MD5, dashed/dashless UUID v3/v5, Base64 of printable
// text or differing JSON claims, git SHAs, counting/zero UUIDs, old entity
// IDs whose embedded timestamp predates the run, words, versions, and
// plain numbers are always exact.
// 5. Times: plain dates and midnights pass only as "today" under one common
// UTC offset (-12..+14h); otherwise same clock offset within 10 s, at most
// 400 days (overflow-safe), same sign with a 2 s dead zone around zero.
package dynamicval

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"math"
	"math/bits"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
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

	// ReasonMostlyDifferentText is the VerdictUnclear reason returned when two
	// multi-word free texts (5+ words each) differ in more than half of their
	// words in order, allowing callers to rank it below specific unclear rules
	// such as ReasonSameTemplateDifferentEmbeddedDates.
	ReasonMostlyDifferentText = "mostly different text"

	// ReasonSameTemplateDifferentEmbeddedDates is the VerdictUnclear reason
	// returned when two non-scalar strings are byte-identical after masking
	// embedded dates or datetimes, allowing callers to rank exact-template date
	// fits ahead of other unclear fits.
	ReasonSameTemplateDifferentEmbeddedDates = "same template with different embedded dates"

	// MinOpaqueTokenEntropy is the minimum Shannon entropy (bits/char) for a
	// generic opaque token.
	MinOpaqueTokenEntropy = 3.5

	// MinHexIDLen is the minimum length for a hex span ID / 8-byte nonce.
	MinHexIDLen = 16

	// MaxHexIDLen bounds bare hex ID matching to 32 hex chars (128-bit trace ID
	// / dashless UUID). 40-char git SHAs and 64-char SHA-256 digests are exact
	// outside explicitly allowed token/signature fields.
	MaxHexIDLen = 32

	// DefaultClockWindow is retained for Options compatibility. Timestamp
	// matching enforces DefaultOffsetTolerance (10 s), same sign (with a 2 s
	// dead zone around zero), and MaxRelativeTimeOffset (400 days).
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

// Verdict is the three-way outcome of a dynamicval check.
type Verdict uint8

const (
	// VerdictDifferent means the live value is genuinely different from the
	// recorded value (plain word, plain number, known value from an earlier
	// answer / inbound test request / another recording, or failed class rule).
	// The parser MUST refuse.
	VerdictDifferent Verdict = iota

	// VerdictAppMinted means the live value was minted by the app itself
	// (origin check passed AND a recognized dynamic class matched).
	// Legacy MatchValue / MatchFieldValue return ok=true ONLY for this verdict.
	VerdictAppMinted

	// VerdictUnclear means nothing proves the value is known or genuinely
	// different AND no recognized class fits — OR the origin index is missing
	// or incomplete, OR the recording has no request time when needed.
	// Plain words, plain numbers, and known values NEVER return VerdictUnclear.
	VerdictUnclear
)

// String returns the canonical lowercase label for a Verdict.
func (v Verdict) String() string {
	switch v {
	case VerdictAppMinted:
		return "app_minted"
	case VerdictUnclear:
		return "unclear"
	default:
		return "different"
	}
}

// Kind identifies which closed-allowlist class matched both recorded and live
// values.
type Kind string

const (
	KindNone              Kind = ""
	KindID                Kind = "id"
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
	KindMeasured          Kind = "measured"
)

// Options supplies the per-call context required for known-value refusal,
// field-name gating, observed-change context, and timestamp proximity.
type Options struct {
	// RecordedAt is the recording's timestamp (e.g. mock.Spec.ReqTimestampMock).
	// If zero, MatchTimestamp / timestamp matching always returns false so a
	// plain number or static date can never match without a recording anchor.
	RecordedAt time.Time

	// Now is the replay clock (the app's own clock at call arrival when known).
	// If zero, time.Now() is used with symmetric UTC/local/offset evaluation.
	Now time.Time

	// ClockWindow optionally tightens the offset tolerance when set in
	// (0, DefaultOffsetTolerance). Values >= DefaultOffsetTolerance do NOT
	// widen timestamp matching beyond DefaultOffsetTolerance (10 s).
	ClockWindow time.Duration

	// FieldName names the JSON/protobuf/query/SQL field or header being
	// compared. Used for Rule 3 (field-name gating), digest/entity exclusions,
	// time-field epoch handling, and user-facing refusal diagnostics.
	FieldName string

	// JSONRPCRootID, when true, marks the top-level "id" field of a JSON-RPC
	// request object whose recorded and live envelopes both carry a top-level
	// "jsonrpc" key so differing numeric request IDs return VerdictUnclear
	// after known-value and mock-replay checks.
	JSONRPCRootID bool

	// SQLName, when true, tells MatchTableNameVerdict that the two values are
	// SQL table or schema identifiers rather than Redis/cache keys: equal
	// leading SQL schema qualifiers ("s.A" vs "s.B") are stripped first and
	// uniform-case letter-only pieces (with optional trailing digits) stay
	// VerdictDifferent. Leave false for Redis keys so colon-less keys such as
	// "room.K7P2QX" or "otp_xkqd42" keep B1 short-code matching.
	SQLName bool

	// MockReplay, when true, marks a `keploy mock replay` session (set from
	// the session via integrations.MockReplaySession, never from an env var).
	// Under MockReplay every differing value is refused (no app-minted
	// acceptance, no unclear verdict, no rotated credential/header, no
	// clock-distance or table-name relaxation), leaving exact equality plus
	// learned/marked noise handled by callers.
	MockReplay, BeforeFirstTest  bool
	IsWHOField, IsWHOValuePrefix func(string) bool

	// IsKnownValue, when non-nil, reports whether v came "from outside" (the
	// open test's own inbound request or any recorded answer). Checked in ONE
	// place for EVERY kind on both recVal and liveVal (and inner wrapped IDs).
	IsKnownValue func(v string) bool

	// IsKnownRecordedValue, when non-nil, reports whether v appears anywhere in
	// the recorded set of mocks (any mock, including outgoing requests and
	// other tenants' credentials). Checked on liveVal so another mock's value
	// can never be swapped in without rejecting an app-minted recVal repeated
	// across two outgoing calls.
	IsKnownRecordedValue func(v string) bool

	// IsDeliveredFake, when non-nil, reports whether a difference between
	// recorded and live is explained by a fake personal-data value delivered
	// by a masked dependency answer earlier in the currently open test (plain,
	// lower-cased, SHA-256 hex, URL-unescaped, or boundary-preserving embedded
	// fake without confusing two distinct delivered fakes). Nil when no masked
	// answer was served in the open test (zero overhead).
	IsDeliveredFake func(recorded, live string) bool

	// IsCredentialRotation, when non-nil, reports whether recVal and liveVal
	// are both credentials issued by answers of the SAME token call in the
	// staged set (e.g. rotated OAuth/STS tokens). Checked ONLY in credential
	// matching to permit rotation while keeping cross-tenant swaps refused.
	IsCredentialRotation func(recVal, liveVal string) bool

	// HasTokenAnswerOrigins, when non-nil, reports whether the backing origin
	// index holds any token-endpoint answer origins at all (so callers can
	// prove IsCredentialRotation cannot match any candidate without scanning).
	HasTokenAnswerOrigins func() bool

	// ObservedChanging, when true, indicates that two recordings of the same
	// call already showed this field taking different values.
	ObservedChanging bool

	// CutPiece reports that recVal and liveVal were cut out of a longer value
	// (such as a URL host, URL path segment, URL fragment piece,
	// delimiter-split part, or word inside a sentence) rather than being a
	// whole field value. When true, the single-case word vs contiguous
	// alphanumeric code rule decides nothing, while known-value, plain-word,
	// and domain refusals stay unchanged.
	CutPiece bool

	// IsObservedChanging, when non-nil, reports whether two recordings of the
	// same call already showed fieldName taking different values.
	IsObservedChanging func(fieldName string) bool

	// SeenClear, when non-nil, reports whether liveVal was already observed in
	// clear elsewhere in the replay run. Enforced across ALL kinds.
	SeenClear func(liveVal string) bool

	// RecClearCount, when non-nil, returns how many times recVal appeared in
	// clear across the recorded request. A count > 1 refuses generic tokens.
	RecClearCount func(recVal string) int

	// LiveClearCount, when non-nil, returns how many times liveVal appeared in
	// clear across the live request. A count > 1 refuses generic tokens.
	LiveClearCount func(liveVal string) int

	// IndexIncomplete is true when the set-wide origin index could not be built
	// (missing source, load error, or unread inbound request). When true,
	// MatchValueVerdict returns VerdictUnclear for unknown non-word/non-number
	// values while plain words, plain numbers, and known values still return
	// VerdictDifferent.
	IndexIncomplete bool

	// SkippedBodies lists mock names whose single body could not be decoded
	// during origin-index construction (the rest of the set stays indexed; the
	// parser emits one report line per set naming these).
	SkippedBodies []string

	// WasAnsweredBefore, when non-nil and RecordedAt is non-zero, reports
	// whether recVal appeared in a non-echoed recorded answer whose request
	// started at or before RecordedAt (covering both Create-List-Use and
	// in-flight stream overlap). When true, a match that would otherwise be
	// VerdictAppMinted is downgraded to VerdictUnclear (and legacy MatchValue
	// returns false).
	WasAnsweredBefore func(recVal string, recordedAt time.Time) bool

	// IsKnownValueAt, when non-nil and RecordedAt is non-zero, reports whether
	// recVal came from the open test's inbound request, an untimed recorded
	// answer, or a timed recorded answer whose request started at or before
	// RecordedAt. Consulted by Rule 5 Step 1 so an app-minted ID sent at t=0
	// and echoed in a response at t+1s is not treated as known at t=0.
	IsKnownValueAt func(recVal string, recordedAt time.Time) bool

	// IsKnownDate, when non-nil, reports whether v is a calendar date, period,
	// or timestamp seen in a non-echoed recorded answer (typically
	// KnownSet.IsAnswerDate). Consulted only by SameClockDistance, never by
	// MatchValueVerdict.
	IsKnownDate func(v string) bool

	// IsInboundPair, when non-nil, reports whether (recVal, liveVal) is a
	// directed (recorded, sent) pair from the open test's templatized inbound
	// request (typically KnownSet.HasInboundPair). Matching inbound pairs are
	// accepted before the known-value check so templatized request IDs pass
	// while unrelated IDs stay refused.
	IsInboundPair func(rec, live string) bool

	// IsInboundFieldPair, when non-nil, reports whether (recVal, liveVal) was
	// learned from a request field with the same leaf name as fieldName
	// (typically KnownSet.HasInboundFieldPair).
	IsInboundFieldPair func(fieldName, rec, live string) bool

	// IsInboundFieldValue, when non-nil, reports whether val appeared under a
	// field with the same leaf name as fieldName in the open test's own
	// inbound request (typically KnownSet.HasInboundFieldValue).
	IsInboundFieldValue func(fieldName, val string) bool

	// LookupInboundLiveHashes and LookupInboundRecHashes, when non-nil, return
	// the SHA-256 partner digests for a single token in O(log P) (typically
	// KnownSet.LookupInboundLiveHashes / LookupInboundRecHashes), enabling
	// O(R+L) paired-token search inside long texts.
	LookupInboundLiveHashes func(rec string) [][32]byte
	LookupInboundRecHashes  func(live string) [][32]byte

	// LiveContainsInboundLive, when non-nil, reports whether live (raw,
	// lower-cased, or URL-decoded) matches any inbound pair live half exactly
	// or contains any non-weak inbound pair live half as a plain substring
	// (failing closed when the bounded cap of 256 live halves is exceeded).
	LiveContainsInboundLive func(live string) bool

	// InboundLiveCount, when non-nil, reports the count of distinct non-weak
	// inbound pair live halves and whether the 256-entry cap was exceeded.
	InboundLiveCount func() (int, bool)

	// IsKnownWordOrPhrase, when non-nil, reports whether a whole phrase or a
	// word of 3+ Unicode letters came from the open test's inbound request or
	// an earlier non-echoed answer (including short 3..5-char and non-ASCII
	// words skipped by IsKnownValue). Required by generated-phrase matching
	// (fails closed when nil).
	IsKnownWordOrPhrase func(v string) bool

	// WasAnsweredWordBefore, when non-nil, reports whether a short word or whole
	// phrase (3+ Unicode letters, including 3..5-char words skipped by
	// IsKnownValue) came from an earlier non-echoed recorded answer delivered at
	// or before at. Populated even when no open-test inbound index is present so
	// pause-time learning guards catch short answered words without relaxing
	// IsKnownWordOrPhrase's fail-closed contract for generated-phrase columns.
	WasAnsweredWordBefore func(v string, at time.Time) bool

	// IsKnownRecordedPhrase, when non-nil, reports whether a whole phrase
	// appeared anywhere in the recorded set (including token-indexed protocols
	// such as MongoDB).
	IsKnownRecordedPhrase func(v string) bool

	// AnyKnownWordOrPhraseIn, when non-nil, reports whether any sorted
	// Unicode-lowercased phrase/word digest in sortedHashes belongs to the
	// open test's inbound request or an earlier non-echoed answer.
	AnyKnownWordOrPhraseIn func(sortedHashes []uint64) bool

	// SetWidePhraseOnly marks options built exclusively for set-wide
	// PrepareGeneratedPhraseColumn (e.g. DynamicValSetPhraseOptions, which
	// carries no open test's inbound request). MatchGeneratedPhraseColumnVerdict,
	// ForTest, and MatchLive always fail closed when SetWidePhraseOnly is true.
	SetWidePhraseOnly bool

	// PhraseScopeOwner identifies the open test's inbound origin index (set by
	// DynamicValOptions when an inbound index is present) so MatchLive detects
	// a column specialized for another test and re-checks recorded phrases.
	PhraseScopeOwner *KnownSet

	// HasInboundDay, when non-nil, reports whether the calendar date
	// (year, month, day) appeared in the open test's own inbound request
	// (typically KnownSet.HasInboundDay). Consulted only on live values so
	// outside recordings are refused when the live call asks for a day
	// originating from the test's own request.
	HasInboundDay func(year, month, day int) bool

	// IsNoisedField, when non-nil, reports whether the field at fieldPath
	// (dotted JSON path such as "body.builtAt" or "builtAt", bare leaf key,
	// or positional/SQL column key) is explicitly marked as noise and must
	// not be refused by the outside-to-inside clock door.
	IsNoisedField func(fieldPath string) bool

	// IsNoisedFieldPair, when non-nil, reports whether the field at fieldPath
	// with recorded/live values (recVal, liveVal) is covered by an explicit
	// noise rule (including patterned keploy.yml entries where both values
	// match) and must not be refused by the outside-to-inside clock door.
	IsNoisedFieldPair func(fieldPath, recVal, liveVal string) bool

	// AppZone, when non-nil, holds the application process's timezone location
	// (e.g. from learn.ProcZoneOf(ctx)) so plain calendar dates and same-zone
	// local timestamps are compared in the application's zone even when the
	// proxy agent runs in UTC.
	AppZone *time.Location

	// ClockZonePin, when non-nil, holds the per-test-set pinned naive-datetime
	// quarter-hour zone pair (z1, z2) shared across all protocols for a test
	// set (wired automatically by integrations.DynamicValOptions).
	ClockZonePin *ClockZonePin

	// ClockZonePinReadOnly allows a call to use an already-pinned
	// ClockZonePin pair (and same-zone or DST fallback) without creating a new
	// cross-zone pin (e.g. SQL WHERE / BETWEEN filter predicates whose column
	// name is created_at).
	ClockZonePinReadOnly bool

	// IndexBudgetCapped reports that the set-wide origin index stopped early
	// at its build-table memory cap and holds only a frozen partial prefix.
	// Outside every test, DynamicValOptions leaves IndexIncomplete false so
	// parsers judge as if complete while still treating values found in the
	// partial prefix as known; inside a test, IndexIncomplete stays true.
	IndexBudgetCapped bool
}

// OriginIndexComplete reports whether the set-wide origin index backing o
// holds every recorded value in the set.
func (o Options) OriginIndexComplete() bool {
	return !o.IndexIncomplete && !o.IndexBudgetCapped
}

type inboundPairMatchKind uint8

const (
	inboundPairNone inboundPairMatchKind = iota
	inboundPairStrong
	inboundPairWeak
)

func isWeakInboundToken(v string) bool {
	s := trimASCIIWhitespace(v)
	if len(s) < 6 {
		return true
	}
	if isPlainNumber(s) {
		digits := 0
		for i := 0; i < len(s); i++ {
			if s[i] >= '0' && s[i] <= '9' {
				digits++
			}
		}
		if digits < 6 {
			return true
		}
	}
	return isStrictPlainWords(s)
}

func isDisallowedWeakInboundPairFieldName(fieldName string) bool {
	leaf := leafFieldName(fieldName)
	if leaf == "" {
		return false
	}
	if idx := strings.LastIndexByte(leaf, ':'); idx >= 0 && idx+1 < len(leaf) {
		leaf = leaf[idx+1:]
	}
	words := splitIdentifierWords(leaf)
	if len(words) == 0 {
		return false
	}
	lowLeaf := strings.ToLower(leaf)
	switch lowLeaf {
	case "per_page", "page_size", "pagesize", "perpage":
		return true
	}
	last := words[len(words)-1]
	switch last {
	case "quantity", "qty", "amount", "amt", "price", "cost", "total",
		"subtotal", "balance", "tax", "fee", "discount", "page", "limit",
		"offset", "size", "count", "status", "state", "currency", "type",
		"kind", "mode", "role", "level", "priority", "retries", "retry",
		"score", "weight", "rate", "ratio", "percent", "pct", "remaining",
		"available", "stock", "inventory", "version", "ver", "port",
		"timeout", "ttl":
		return true
	}
	return false
}

func isIDLikeFieldName(fieldName string) bool {
	if isDisallowedWeakInboundPairFieldName(fieldName) {
		return false
	}
	leaf := leafFieldName(fieldName)
	if leaf == "" {
		return false
	}
	if idx := strings.LastIndexByte(leaf, ':'); idx >= 0 && idx+1 < len(leaf) {
		leaf = leaf[idx+1:]
	}
	words := splitIdentifierWords(leaf)
	if len(words) == 0 {
		return false
	}
	last := words[len(words)-1]
	switch last {
	case "id", "ids", "uid", "uuid", "guid", "oid", "key", "ref", "reference",
		"pk", "fk", "handle", "slug", "cursor", "token",
		"userid", "orderid", "invoiceid", "accountid", "customerid", "tenantid",
		"itemid", "productid", "sessionid", "clientid", "memberid", "orgid",
		"projectid", "entityid", "recordid", "objectid", "externalid",
		"requestid", "traceid", "correlationid", "paymentid":
		return true
	}
	return false
}

// IsInboundPairMatch reports whether (rec, live) matches a strong inbound
// templatized pair directly or as a composite value that becomes identical when
// its aligned inbound pair token(s) are replaced (e.g. "order:<recUUID>" vs
// "order:<sentUUID>" or "/api/orders/<recUUID>" vs "/api/orders/<sentUUID>").
// Weak pairs (plain numbers < 6 digits, plain words, or tokens < 6 chars)
// return false here and are scoped separately inside MatchFieldValueVerdict.
func (o Options) IsInboundPairMatch(rec, live string) bool {
	return o.classifyInboundPairMatch(rec, live) == inboundPairStrong
}

func (o Options) classifyInboundPairMatch(rec, live string) inboundPairMatchKind {
	if o.MockReplay || o.IsInboundPair == nil || rec == "" || live == "" || rec == live {
		return inboundPairNone
	}
	// Size guard BEFORE hashing so multi-MB values never reach SHA-256.
	if len(rec) > MaxJWTLen || len(live) > MaxJWTLen {
		return inboundPairNone
	}
	if o.IsInboundPair(rec, live) {
		if isWeakInboundToken(rec) || isWeakInboundToken(live) {
			return inboundPairWeak
		}
		return inboundPairStrong
	}
	if isPlainNumber(rec) && isPlainNumber(live) {
		return inboundPairNone
	}
	// Never run delimiter/composite splitting on JSON objects or arrays:
	// let Step (9) inspect every JSON leaf under its real field name.
	if isJSONPayload([]byte(rec)) || isJSONPayload([]byte(live)) {
		return inboundPairNone
	}
	if k := o.classifySingleDiffInboundPairMatch(rec, live); k != inboundPairNone {
		return k
	}
	// Multi-occurrence composite values (e.g. "/orders/<id1>/copy/<id1>" vs
	// "/orders/<id2>/copy/<id2>" or "a=<id1>&b=<id1>" vs "a=<id2>&b=<id2>"):
	// split on top-level structural delimiters and require equal delimiter
	// structure with every differing piece paired.
	for _, sep := range [4]byte{'/', ':', ';', '&'} {
		if strings.IndexByte(rec, sep) < 0 || strings.IndexByte(live, sep) < 0 {
			continue
		}
		rParts := strings.Split(rec, string(sep))
		lParts := strings.Split(live, string(sep))
		if len(rParts) < 2 || len(rParts) != len(lParts) {
			continue
		}
		diffCount := 0
		allPaired := true
		anyWeak := false
		for i := range rParts {
			if rParts[i] == lParts[i] {
				continue
			}
			diffCount++
			rp, lp := rParts[i], lParts[i]
			kvKey := ""
			if sep == '&' || sep == ';' {
				if rk, rv, ok1 := strings.Cut(rp, "="); ok1 {
					if lk, lv, ok2 := strings.Cut(lp, "="); ok2 && strings.TrimSpace(rk) == strings.TrimSpace(lk) {
						kvKey = strings.TrimSpace(rk)
						rp, lp = strings.TrimSpace(rv), strings.TrimSpace(lv)
					}
				}
			}
			pk := o.classifySingleDiffInboundPairMatch(rp, lp)
			if pk == inboundPairNone {
				allPaired = false
				break
			}
			if pk == inboundPairWeak {
				if kvKey != "" {
					if isDisallowedWeakInboundPairFieldName(kvKey) ||
						(!isIDLikeFieldName(kvKey) && (o.IsInboundFieldPair == nil || !o.IsInboundFieldPair(kvKey, rp, lp))) {
						allPaired = false
						break
					}
				} else if sep == '/' && i > 0 && rParts[i-1] == lParts[i-1] && isDisallowedWeakInboundPairFieldName(rParts[i-1]) {
					allPaired = false
					break
				}
				anyWeak = true
			}
		}
		if diffCount >= 2 && allPaired {
			if anyWeak {
				return inboundPairWeak
			}
			return inboundPairStrong
		}
	}
	return inboundPairNone
}

func isKVKeyStopByte(c byte) bool {
	if isASCIIWhitespace(c) {
		return true
	}
	switch c {
	case '=', ':', '&', ';', '?', ',', '{', '}', '[', ']', '(', ')', '"', '\'', '/', '<', '>', '|', '#', '@':
		return true
	}
	return false
}

// compositePrecedingKey extracts the key immediately preceding position p in s
// when separated by '=' (always strict KV) or ':' (strict KV when the key is
// quoted, e.g. JSON `"order_id": 1`, and non-strict prefix when unquoted, e.g.
// Redis key `order:100`).
func compositePrecedingKey(s string, p int) (key string, isStrictKV bool) {
	i := p - 1
	for i >= 0 && isASCIIWhitespace(s[i]) {
		i--
	}
	if i >= 0 && (s[i] == '"' || s[i] == '\'') {
		i--
		for i >= 0 && isASCIIWhitespace(s[i]) {
			i--
		}
	}
	if i < 0 || (s[i] != '=' && s[i] != ':') {
		return "", false
	}
	sep := s[i]
	i--
	for i >= 0 && isASCIIWhitespace(s[i]) {
		i--
	}
	quoted := false
	if i >= 0 && (s[i] == '"' || s[i] == '\'') {
		quoted = true
		i--
	}
	end := i + 1
	for i >= 0 && !isKVKeyStopByte(s[i]) {
		i--
	}
	k := s[i+1 : end]
	if k == "" {
		return "", false
	}
	return k, sep == '=' || quoted
}

func compositePrecedingPathSeg(s string, p int) string {
	if p <= 0 || s[p-1] != '/' {
		return ""
	}
	end := p - 1
	i := end - 1
	for i >= 0 && s[i] != '/' && s[i] != '?' && s[i] != '#' {
		i--
	}
	return s[i+1 : end]
}

// isCompositeURLOrPathWeakPair reports whether (rec, live) is a non-weak
// path/URL composite string (len >= 6, contains '/', not a plain number/word
// or slash-formatted calendar date) such as "/orders/1" -> "/orders/2" or
// "http://svc/orders/1" -> "http://svc/orders/2".
func isCompositeURLOrPathWeakPair(rec, live string) bool {
	if len(rec) < 6 || len(live) < 6 {
		return false
	}
	if isWeakInboundToken(rec) || isWeakInboundToken(live) {
		return false
	}
	if strings.IndexByte(rec, '/') < 0 || strings.IndexByte(live, '/') < 0 {
		return false
	}
	if plainDateKind(rec) != plainDateNone || plainDateKind(live) != plainDateNone ||
		isAdditionalNumericDate(rec) || isAdditionalNumericDate(live) ||
		isExtraDateForm(rec) || isExtraDateForm(live) {
		return false
	}
	isPathLike := func(s string) bool {
		if s[0] == '/' || strings.Contains(s, "://") {
			return true
		}
		return ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z')) &&
			!strings.ContainsAny(s, " \t\r\n")
	}
	return isPathLike(rec) && isPathLike(live)
}

func (o Options) classifySingleDiffInboundPairMatch(rec, live string) inboundPairMatchKind {
	if rec == "" || live == "" || rec == live {
		return inboundPairNone
	}
	if o.IsInboundPair(rec, live) {
		if isWeakInboundToken(rec) || isWeakInboundToken(live) {
			return inboundPairWeak
		}
		return inboundPairStrong
	}
	if isPlainNumber(rec) && isPlainNumber(live) {
		return inboundPairNone
	}
	pLen := commonPrefixLen(rec, live)
	sLen := commonSuffixLen(rec[pLen:], live[pLen:])
	if pLen == 0 && sLen == 0 {
		return inboundPairNone
	}
	// Collect delimiter-aligned prefix boundaries <= pLen (closest first).
	var pCands [10]int
	pN := 0
	addP := func(pos int) {
		for i := 0; i < pN; i++ {
			if pCands[i] == pos {
				return
			}
		}
		if pN < len(pCands) {
			pCands[pN] = pos
			pN++
		}
	}
	if pLen == 0 || isInboundCompositeDelim(rec[pLen-1]) {
		addP(pLen)
	}
	for i := pLen - 1; i >= 0 && pN < len(pCands)-1; i-- {
		if isInboundCompositeDelim(rec[i]) {
			addP(i + 1)
		}
	}
	addP(0)

	// Collect delimiter-aligned suffix lengths <= sLen (closest first).
	var sCands [10]int
	sN := 0
	addS := func(sl int) {
		for i := 0; i < sN; i++ {
			if sCands[i] == sl {
				return
			}
		}
		if sN < len(sCands) {
			sCands[sN] = sl
			sN++
		}
	}
	if sLen == 0 || isInboundCompositeDelim(rec[len(rec)-sLen]) {
		addS(sLen)
	}
	for i := len(rec) - sLen; i < len(rec) && sN < len(sCands)-1; i++ {
		if isInboundCompositeDelim(rec[i]) {
			addS(len(rec) - i)
		}
	}
	addS(0)

	matchedWeak := false
	for pi := 0; pi < pN; pi++ {
		p := pCands[pi]
		for si := 0; si < sN; si++ {
			s := sCands[si]
			if p == 0 && s == 0 {
				continue
			}
			if p+s >= len(rec) || p+s >= len(live) {
				continue
			}
			rEnd := len(rec) - s
			lEnd := len(live) - s
			rMid := rec[p:rEnd]
			lMid := live[p:lEnd]
			if rMid == "" || lMid == "" {
				continue
			}
			// Skip candidates with leading/trailing ASCII whitespace (matching
			// hashInboundPair's trimASCIIWhitespace) so tighter delimiter
			// boundaries govern numeric/sign/dot checks cleanly.
			if isASCIIWhitespace(rMid[0]) || isASCIIWhitespace(rMid[len(rMid)-1]) ||
				isASCIIWhitespace(lMid[0]) || isASCIIWhitespace(lMid[len(lMid)-1]) {
				continue
			}
			if isUnsignedNumber(rMid) && isUnsignedNumber(lMid) {
				// Never split on a decimal dot between digits (e.g.
				// {"amount":1.99} vs 2.99, 10.1 vs 10.2, 10.0.0.1 vs 10.0.0.2,
				// 1.0.0 vs 2.0.0) while preserving /orders/100.json and item.100.
				if p > 0 && rec[p-1] == '.' && p >= 2 && isASCIIDigitByte(rec[p-2]) {
					continue
				}
				if s > 0 && rec[rEnd] == '.' && rEnd+1 < len(rec) && isASCIIDigitByte(rec[rEnd+1]) {
					continue
				}
				// Never split after a unary sign before digits (e.g.
				// {"balance":-1} vs -2, delta=-1 vs -2) while preserving
				// order-100 vs order-200.
				if p > 0 && (rec[p-1] == '-' || rec[p-1] == '+') && (p == 1 || !isASCIIAlnumByte(rec[p-2])) {
					continue
				}
			}
			if o.IsInboundPair(rMid, lMid) {
				if isWeakInboundToken(rMid) || isWeakInboundToken(lMid) {
					if kvKey, isStrictKV := compositePrecedingKey(rec, p); kvKey != "" {
						if isDisallowedWeakInboundPairFieldName(kvKey) {
							continue
						}
						if isStrictKV && !isIDLikeFieldName(kvKey) &&
							(o.IsInboundFieldPair == nil || !o.IsInboundFieldPair(kvKey, rMid, lMid)) {
							continue
						}
					} else if prevPath := compositePrecedingPathSeg(rec, p); prevPath != "" && isDisallowedWeakInboundPairFieldName(prevPath) {
						continue
					}
					matchedWeak = true
					continue
				}
				return inboundPairStrong
			}
		}
	}
	if matchedWeak {
		return inboundPairWeak
	}
	return inboundPairNone
}

func isInboundCompositeDelim(c byte) bool {
	switch c {
	case ':', '/', '_', '-', '.', '=', ' ', '\t', '\r', '\n', '?', '&', ';', ',', '"', '\'', '{', '}', '[', ']', '(', ')', '<', '>', '|', '#', '@':
		return true
	}
	return false
}

// correlationHeaders is the closed allowlist of standard request-ID,
// distributed-tracing, SDK-invocation, idempotency, CSRF, webhook-signature,
// and handshake headers (Rule 2, aligned with models.FlakyHeaders).
var correlationHeaders = map[string]bool{
	"x-request-id":           true,
	"request-id":             true,
	"x-correlation-id":       true,
	"x-trace-id":             true,
	"x-span-id":              true,
	"traceparent":            true,
	"tracestate":             true,
	"baggage":                true,
	"x-amzn-trace-id":        true,
	"amz-sdk-invocation-id":  true,
	"amz-sdk-request":        true,
	"amz-sdk-retry":          true,
	"x-ms-client-request-id": true,
	"b3":                     true,
	"x-b3-traceid":           true,
	"x-b3-spanid":            true,
	"x-b3-parentspanid":      true,
	"sentry-trace":           true,
	"x-datadog-trace-id":     true,
	"x-datadog-parent-id":    true,
	"x-datadog-tags":         true,
	"x-cloud-trace-context":  true,
	"uber-trace-id":          true,
	"idempotency-key":        true,
	"x-idempotency-key":      true,
	"x-csrf-token":           true,
	"x-xsrf-token":           true,
	"sec-websocket-key":      true,
	"webhook-id":             true,
	"stripe-signature":       true,
	"x-hub-signature-256":    true,
	"x-hub-signature":        true,
	"x-twilio-signature":     true,
	"x-shopify-hmac-sha256":  true,
	"x-slack-signature":      true,
	"webhook-signature":      true,
	"x-amz-signature":        true,
	"x-amz-credential":       true,

	// Elastic APM distributed trace header.
	"elastic-apm-traceparent": true,
}

// credentialHeaders is the closed allowlist of credential headers.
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

// dateHeaders is the closed allowlist of HTTP/cloud/webhook date headers
// (Rule 2, aligned with models.FlakyHeaders).
var dateHeaders = map[string]bool{
	"date":                      true,
	"x-amz-date":                true,
	"x-ms-date":                 true,
	"x-slack-request-timestamp": true,
	"webhook-timestamp":         true,
}

// deniedDigestLabels blocks deterministic content hashes and commit digests
// followed by any wrapper delimiter (':', '-', '_', '/', '.') from ever
// matching as wrapped IDs.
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
// closed credential header allowlist. Call MatchCredentialHeader (or
// MatchHeader) to enforce scheme, Basic/Digest/SharedKey/OAuth/Signature
// identity, JWT identity, Cookie per-name, token shape, and known-value rules.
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

// MatchValueVerdict returns the three-way Verdict (VerdictDifferent,
// VerdictAppMinted, or VerdictUnclear) along with the matched Kind (non-empty
// only for VerdictAppMinted) and a clear non-secret diagnostic reason.
//
// Legacy MatchValue and MatchFieldValue return ok=true ONLY when
// MatchValueVerdict returns VerdictAppMinted.
func MatchValueVerdict(recorded, live string, opts Options) (Verdict, Kind, string) {
	if opts.IsDeliveredFake != nil && recorded != "" && live != "" && recorded != live && opts.IsDeliveredFake(recorded, live) {
		return VerdictAppMinted, KindID, ""
	}
	return matchValueVerdictDepth(recorded, live, opts, 0)
}

// MatchFieldValueVerdict is a convenience wrapper setting
// opts.FieldName = fieldName before calling MatchValueVerdict.
func MatchFieldValueVerdict(fieldName, recorded, live string, opts Options) (Verdict, Kind, string) {
	opts.FieldName = fieldName
	return MatchValueVerdict(recorded, live, opts)
}

// MatchValueWithReason behaves like MatchValue and also returns a user-facing
// refusal reason naming opts.FieldName, both values, and how to mark the field
// as changing when ok is false.
func MatchValueWithReason(recVal, liveVal string, opts Options) (Kind, bool, string) {
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return KindNone, false, RefusalMessageWithValues(opts.FieldName, recVal, liveVal)
	}
	if opts.IsDeliveredFake != nil && opts.IsDeliveredFake(recVal, liveVal) {
		return KindID, true, ""
	}
	if opts.MockReplay {
		return KindNone, false, RefusalMessageWithValues(opts.FieldName, recVal, liveVal)
	}
	// Constant-time size guard at the very top: no dynamic class accepts values
	// over MaxJWTLen (16 KiB), so multi-MB fields never trigger lower-casing,
	// KnownSet lookups, or time.Parse error-string copies.
	if len(recVal) > MaxJWTLen || len(liveVal) > MaxJWTLen {
		return KindNone, false, RefusalMessageWithValues(opts.FieldName, recVal, liveVal)
	}
	if opts.classifyInboundPairMatch(recVal, liveVal) == inboundPairStrong {
		return KindID, true, ""
	}
	rotated := IsCredentialFieldName(opts.FieldName) && isCredentialRotationAllowed(opts, recVal, liveVal)
	if !rotated && isKnownPair(opts, recVal, liveVal) {
		return KindNone, false, knownRefusalMessageWithValues(opts.FieldName, recVal, liveVal)
	}
	if opts.IndexIncomplete {
		return KindNone, false, "origin index is incomplete"
	}
	if !rotated && isAnsweredBeforeRec(opts, recVal) {
		return KindNone, false, "recorded value appeared in an earlier or overlapping answer"
	}
	if kind, ok := MatchIDOrToken(recVal, liveVal, opts); ok {
		return kind, true, ""
	}
	if len(recVal) >= 2 && len(liveVal) >= 2 &&
		(recVal[0] == '-' || recVal[0] == '+') && recVal[0] == liveVal[0] &&
		isUnsignedNumber(recVal[1:]) && isUnsignedNumber(liveVal[1:]) {
		if isRecentEpoch10Or13Pair(recVal[1:], liveVal[1:], opts) && opts.IsInboundPairMatch(recVal[1:], liveVal[1:]) {
			return KindTimestamp, true, ""
		}
		if opts.RecordedAt.IsZero() && looksLikeTimestampPair(recVal[1:], liveVal[1:]) {
			return KindNone, false, "this recording has no time, record it again"
		}
		if !rotated && isKnownPair(opts, recVal[1:], liveVal[1:]) {
			return KindNone, false, knownRefusalMessageWithValues(opts.FieldName, recVal, liveVal)
		}
		if MatchTimestamp(recVal[1:], liveVal[1:], opts) {
			if !rotated && isAnsweredBeforeRec(opts, recVal[1:]) {
				return KindNone, false, "recorded value appeared in an earlier or overlapping answer"
			}
			return KindTimestamp, true, ""
		}
	}
	if opts.RecordedAt.IsZero() && looksLikeTimestampPair(recVal, liveVal) {
		return KindNone, false, "this recording has no time, record it again"
	}
	if MatchTimestamp(recVal, liveVal, opts) {
		return KindTimestamp, true, ""
	}
	return KindNone, false, RefusalMessageWithValues(opts.FieldName, recVal, liveVal)
}

// MatchIDOrToken checks only ID, token, and presigned-URL forms (no bare
// timestamps), enforcing Rule 1 (known-value refusal for every kind), Rule 3
// (field-name / ObservedChanging gating for hex IDs, opaque/Base64/NanoID
// tokens, long hex tokens, JWTs, Snowflakes), and Rule 4 (exact IBANs, MD5s,
// digests, SHAs, counting/v3/v5 UUIDs, old entity IDs, words, versions).
func MatchIDOrToken(recVal, liveVal string, opts Options) (Kind, bool) {
	if opts.MockReplay || recVal == "" || liveVal == "" || recVal == liveVal {
		return KindNone, false
	}
	if len(recVal) > MaxJWTLen || len(liveVal) > MaxJWTLen {
		return KindNone, false
	}
	if opts.classifyInboundPairMatch(recVal, liveVal) == inboundPairStrong {
		return KindID, true
	}
	if opts.IndexIncomplete {
		return KindNone, false
	}
	// Rule 1: known value is NEVER changing by nature, for EVERY kind
	// (with the credential-rotation exception for credential fields when both
	// values came from answers of the same token call).
	rotated := IsCredentialFieldName(opts.FieldName) && isCredentialRotationAllowed(opts, recVal, liveVal)
	if !rotated && !(len(recVal) > 128 && len(liveVal) > 128 && isMultiWordFreeTextValue(recVal) && isMultiWordFreeTextValue(liveVal)) && isKnownPair(opts, recVal, liveVal) {
		return KindNone, false
	}
	if !rotated && isAnsweredBeforeRec(opts, recVal) {
		return KindNone, false
	}
	// Denied digest/hash/IBAN field names are always exact.
	if isDeniedDigestFieldName(opts.FieldName) {
		return KindNone, false
	}
	// Valid ISO 13616 IBANs (e.g. German/Belgian/UAE 16-32 hex-looking IBANs)
	// are always exact in every field.
	if isValidIBAN(recVal) || isValidIBAN(liveVal) {
		return KindNone, false
	}
	// Deterministic dashless UUID v3/v5 (or any non-dynamic dashed UUID) MUST
	// stop here and never fall through to hex ID or opaque token matching.
	if bothDeterministicUUIDNoDash(recVal, liveVal) ||
		((isDeterministicUUIDNoDash(recVal) || isDeterministicUUIDNoDash(liveVal)) && !allowsHexIDByContext(opts)) {
		return KindNone, false
	}
	if (isAnyUUIDSyntax(recVal) && !IsUUID(recVal)) || (isAnyUUIDSyntax(liveVal) && !IsUUID(liveVal)) {
		return KindNone, false
	}

	// 1. Bare structured dynamic IDs (UUID v1/v4/v6/v7, ULID, ObjectID, KSUID;
	// and 16..32-char HexID ONLY when field/header context allows it).
	if kind, ok := matchBareStructuredIDWithOpts(recVal, liveVal, opts); ok {
		if checkEmbeddedIDTimestamps(kind, recVal, liveVal, opts) {
			return kind, true
		}
		// A random 32-hex W3C trace_id in a hex-ID-allowed field (~0.22% of
		// random pairs) can land on both sides having nibble[12] in {1,6,7}
		// and nibble[16] in {8,9,a,b}. Only treat that as a failed UUID
		// timestamp when it is dashed or outside hex-ID fields.
		if kind == KindUUID && len(recVal) == 32 && len(liveVal) == 32 && allowsHexIDByContext(opts) &&
			isHexIDPairAllowed(recVal, liveVal) && diffHexPositions(recVal, liveVal) >= 6 {
			return KindHexID, true
		}
		// When the embedded time of a 24-hex value is NOT near the clock on
		// either side (e.g. Sidekiq jid SecureRandom.hex(12) or AES-GCM
		// 12-byte hex nonce), it is not a fresh ObjectID: evaluate as a plain
		// hex token instead of stopping immediately.
		if kind == KindObjectID && !isObjectIDNearClockOnEitherSide(recVal, liveVal, opts) &&
			allowsHexIDByContext(opts) && isHexIDPairAllowed(recVal, liveVal) &&
			commonPrefixLen(recVal, liveVal)+commonSuffixLen(recVal, liveVal) < len(recVal)/2 {
			return KindHexID, true
		}
		return KindNone, false
	}

	// 2. Wrapped / prefixed / suffixed structured IDs (with delimiter backoff
	// for UUID v7/v1 and braced {uuid}). Enforce Rule 1 on full string,
	// intermediate wrapper segments, and inner IDs, plus embedded timestamps and
	// Rule 3 context gating when the inner ID is KindHexID.
	if recMid, liveMid, innerKind, ok := extractPrefixedStructuredID(recVal, liveVal); ok {
		if innerKind == KindHexID && !allowsHexIDByContext(opts) {
			return KindNone, false
		}
		if !checkEmbeddedIDTimestamps(innerKind, recMid, liveMid, opts) {
			if innerKind != KindObjectID || isObjectIDNearClockOnEitherSide(recMid, liveMid, opts) ||
				!allowsHexIDByContext(opts) || !isHexIDPairAllowed(recMid, liveMid) ||
				commonPrefixLen(recMid, liveMid)+commonSuffixLen(recMid, liveMid) >= len(recMid)/2 {
				return KindNone, false
			}
		}
		if !rotated && (isKnownPair(opts, recMid, liveMid) || hasKnownWrappedSegment(opts, recVal, liveVal) || isAnsweredBeforeRec(opts, recMid)) {
			return KindNone, false
		}
		return KindPrefixedID, true
	}

	// 3. Whole presigned URLs (AWS SigV4, GCS V4, Azure SAS) and standalone
	// SigV4 / GCS credential scope strings.
	if hasHTTPURLScheme(recVal) && hasHTTPURLScheme(liveVal) {
		if kind, ok := MatchURL(recVal, liveVal, opts); ok {
			return kind, true
		}
		return KindNone, false
	}
	if isCredentialScopeFieldName(opts.FieldName) {
		if matchSigV4CredentialParam(recVal, liveVal, opts) || matchGCSCredentialParam(recVal, liveVal, opts) {
			return KindCredentialHeader, true
		}
		if strings.ContainsRune(recVal, '/') || strings.ContainsRune(liveVal, '/') ||
			!strings.EqualFold(leafFieldName(opts.FieldName), "credential") {
			return KindNone, false
		}
	}

	// Multi-word (> 128 B) free texts cannot be standalone JWTs, hex tokens,
	// snowflakes, or opaque tokens.
	if len(recVal) > 128 && len(liveVal) > 128 && isMultiWordFreeTextValue(recVal) && isMultiWordFreeTextValue(liveVal) {
		return KindNone, false
	}

	// Check Rule 3 context FIRST so large free-text fields fail fast in O(1).
	opaqueAllowed := allowsOpaqueByContext(opts)
	credField := IsCredentialFieldName(opts.FieldName)
	if !opaqueAllowed && !credField {
		return KindNone, false
	}

	// Refuse snake_case/kebab-case dictionary word phrases (e.g.
	// "awaiting_payment_step2" vs "refund_blocked_by_risk1", even with trailing
	// Base64-like '=' padding) in every field.
	if isWordPhrase(strings.TrimRight(recVal, "=")) || isWordPhrase(strings.TrimRight(liveVal, "=")) {
		return KindNone, false
	}

	// Clear-count guards for generic tokens.
	if opts.LiveClearCount != nil && opts.LiveClearCount(liveVal) > 1 {
		return KindNone, false
	}
	if opts.RecClearCount != nil && opts.RecClearCount(recVal) > 1 {
		return KindNone, false
	}

	// 4. Long JWTs (in credential or token fields, or observed-changing).
	// If either value looks like a JWT (even if oversized), never fall
	// through to generic token matching.
	if looksLikeJWT(recVal) || looksLikeJWT(liveVal) {
		if IsJWT(recVal) && IsJWT(liveVal) && matchJWTAllowRotation(recVal, liveVal, opts, rotated) {
			return KindJWT, true
		}
		return KindNone, false
	}

	// 5. Long pure-hex tokens (32..512 hex, e.g. randomBytes(20/32).hex,
	// X-Amz-Signature, X-Goog-Signature, HMAC) ONLY in explicitly allowed
	// token/nonce/signature/hmac/idempotency/request-id fields (never in
	// etag/sha/digest/checksum/commit/md5/hash/fingerprint, blocked above).
	if isTokenOrSignatureHexFieldName(opts.FieldName) || opts.ObservedChanging {
		if isHexToken(recVal, 32, 1024) && isHexToken(liveVal, 32, 1024) && len(recVal) == len(liveVal) {
			if hasEnoughHexDistinct(recVal, 6) && hasEnoughHexDistinct(liveVal, 6) && diffHexPositions(recVal, liveVal) >= 6 {
				return KindHexID, true
			}
			return KindNone, false
		}
	}

	// Never downgrade a structured ID or digest/SHA/v3/v5 UUID into a generic
	// opaque token.
	if isAnyStructuredOrDigest(recVal) || isAnyStructuredOrDigest(liveVal) {
		return KindNone, false
	}

	// 6. Snowflake IDs — ONLY by dynamic field name or ObservedChanging.
	if opaqueAllowed && IsSnowflake(recVal) && IsSnowflake(liveVal) {
		return KindSnowflake, true
	}

	// 7. <epoch>-<random> correlation/idempotency IDs (e.g.
	// "1798020000123-k3j5h2g9x1q" vs "1798020300456-p8w2m6n4z7r").
	if opaqueAllowed && isEpochPrefixedRandomID(recVal, liveVal, opts) {
		return KindOpaqueToken, true
	}

	// 8. Base64 & unpadded Base64URL tokens (decode JSON and compare
	// non-volatile claims like JWT; refuse readable UTF-8 text and signed
	// dot-delimited JSON/text payloads; accept non-text random bytes >= 15
	// bytes with 0% random refusal).
	if kind, handled, ok := matchBase64OrURLTokenRaw(recVal, liveVal, opts, rotated); handled {
		if ok {
			return kind, true
		}
		return KindNone, false
	}

	// 9. NanoID & high-entropy URL-safe opaque tokens (including 21-char NanoID
	// where len%4 == 1; no >=3 '-'/'_' cap and no mandatory digit when mixed
	// case is present, while rejecting versions, words, and shared business
	// prefixes/suffixes).
	if isNamedRandomOpaqueToken(recVal) && isNamedRandomOpaqueToken(liveVal) &&
		tokensPairwiseIndependent(recVal, liveVal) &&
		(rotated || !hasKnownWrappedSegment(opts, recVal, liveVal)) {
		return KindOpaqueToken, true
	}

	// 10. Wrapped NanoID / CUID / CUID2 / Stripe IDs — ONLY by dynamic field
	// name or ObservedChanging, with inner known-value check.
	if opaqueAllowed && (rotated || !hasKnownWrappedSegment(opts, recVal, liveVal)) {
		if recMid, liveMid, ok := extractWrappedOpaqueToken(recVal, liveVal); ok {
			if rotated || (!isKnownPair(opts, recMid, liveMid) && !isAnsweredBeforeRec(opts, recMid)) {
				return KindOpaqueToken, true
			}
		}
	}

	return KindNone, false
}

// MatchHeader checks a header value pair strictly by allow-list:
// - Allow-listed date headers (date, x-amz-date, x-ms-date,
// x-slack-request-timestamp, webhook-timestamp) require MatchTimestamp.
// - Allow-listed correlation / tracing / SDK / webhook-signature headers
// accept known formats, MatchIDOrToken, <epoch>-<random>, or short random
// IDs (including 8-hex request IDs), enforcing Rule 1 on full and inner
// segments.
// - Credential headers and "cookie" are checked via MatchCredentialHeader.
// - ANY OTHER HEADER (X-Amz-Target, Host, X-Tenant-Id, X-Amz-Content-Sha256,
// X-Goog-Request-Params, etc.) is exact and returns (KindNone, false).
func MatchHeader(headerName, recVal, liveVal string, opts Options) (Kind, bool) {
	if opts.MockReplay || recVal == "" || liveVal == "" || recVal == liveVal {
		return KindNone, false
	}
	if len(recVal) > MaxJWTLen || len(liveVal) > MaxJWTLen {
		return KindNone, false
	}
	hdrLower := strings.ToLower(strings.TrimSpace(headerName))
	if hdrLower == "" {
		return KindNone, false
	}
	if opts.classifyInboundPairMatch(recVal, liveVal) == inboundPairStrong {
		return KindID, true
	}
	if opts.IndexIncomplete {
		return KindNone, false
	}

	// Date headers (Date, X-Amz-Date, X-Ms-Date, webhook/Slack timestamps).
	if dateHeaders[hdrLower] {
		if isKnownPair(opts, recVal, liveVal) {
			return KindNone, false
		}
		hOpts := opts
		hOpts.FieldName = hdrLower
		if MatchTimestamp(recVal, liveVal, hOpts) {
			return KindTimestamp, true
		}
		return KindNone, false
	}

	// Allow-listed correlation / tracing / SDK / webhook-signature headers.
	if correlationHeaders[hdrLower] {
		if (hdrLower != "x-amz-credential" || !isCredentialRotationAllowed(opts, recVal, liveVal)) && isKnownPair(opts, recVal, liveVal) {
			return KindNone, false
		}
		if hasDedicatedCorrelationValidator(hdrLower) {
			if isCorrelationTraceValue(hdrLower, recVal, liveVal, opts) {
				if hdrLower != "x-amz-credential" && (hasKnownTraceSegment(opts, recVal, liveVal) || hasKnownWrappedSegment(opts, recVal, liveVal)) {
					return KindNone, false
				}
				return KindCorrelationHeader, true
			}
			return KindNone, false
		}
		hOpts := opts
		hOpts.FieldName = hdrLower
		if kind, ok := MatchIDOrToken(recVal, liveVal, hOpts); ok {
			return kind, true
		}
		if isEpochPrefixedRandomID(recVal, liveVal, hOpts) {
			return KindCorrelationHeader, true
		}
		// Short random request/correlation/idempotency/CSRF IDs (including
		// 8-hex uuid[:8] like "a1b2c3d4" vs "3f3a9f33" without entropy refusal)
		// are allowed ONLY on explicit request/correlation ID headers.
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

	// Rule 2: Any other header is exact.
	return KindNone, false
}

// MatchCredentialHeader implements Rule 2 for credential headers and Cookie:
// - Rule 1 known-value check (with optional IsCredentialRotation exception
// when both values come from answers of the same token call).
// - Authorization / Proxy-Authorization: same auth scheme required; Basic
// keeps its user; Digest keeps username/realm/uri/algorithm/opaque;
// SharedKey/SharedKeyLite keeps account; OAuth 1.0 keeps consumer_key/
// token/method; Signature keeps keyId/algorithm/headers; Hawk keeps id;
// AWS4-HMAC-SHA256 keeps region/service/SignedHeaders; unknown
// parameterized schemes are refused; JWTs keep all non-temporal claims;
// opaque credentials require token shape (never plain words like "admin").
// - Cookie: exact same cookie names required; non-session/non-token cookies
// must match literally; only session/token/csrf/nonce/state cookie names may
// change, and BOTH values MUST have token shape (refusing state=CA vs NY).
// - Other credential headers (x-api-key, x-auth-token, etc.): require token
// shape (refusing viewer vs admin) or valid matching JWT.
func MatchCredentialHeader(headerName, recVal, liveVal string, opts Options) bool {
	if opts.MockReplay || recVal == "" || liveVal == "" || recVal == liveVal {
		return false
	}
	if len(recVal) > MaxJWTLen || len(liveVal) > MaxJWTLen {
		return false
	}
	if opts.IndexIncomplete {
		return false
	}
	hdrLower := strings.ToLower(strings.TrimSpace(headerName))
	if hdrLower != "cookie" && !credentialHeaders[hdrLower] {
		return false
	}
	if hdrLower == "cookie" {
		if !isCredentialRotationAllowed(opts, recVal, liveVal) && !cookieHeaderHasRotation(recVal, liveVal, opts) && isKnownPair(opts, recVal, liveVal) {
			return false
		}
		return matchCookieHeader(recVal, liveVal, opts)
	}
	if hdrLower == "authorization" || hdrLower == "proxy-authorization" {
		return matchAuthorizationHeader(recVal, liveVal, opts)
	}
	return matchCredentialTokenPair(recVal, liveVal, opts)
}

func isCredentialRotationAllowed(opts Options, recVal, liveVal string) bool {
	if opts.IsCredentialRotation == nil || recVal == "" || liveVal == "" {
		return false
	}
	return opts.IsCredentialRotation(recVal, liveVal)
}

func cookieHeaderHasRotation(recVal, liveVal string, opts Options) bool {
	if opts.IsCredentialRotation == nil {
		return false
	}
	recCookies, okR := parseCookiePairs(recVal)
	liveCookies, okL := parseCookiePairs(liveVal)
	if !okR || !okL || len(recCookies) != len(liveCookies) {
		return false
	}
	for name, rVal := range recCookies {
		lVal, exists := liveCookies[name]
		if !exists {
			return false
		}
		if rVal != lVal && isSessionOrTokenCookieName(name) && isCredentialRotationAllowed(opts, rVal, lVal) {
			return true
		}
	}
	return false
}

func unescapeIfPercentEncoded(s string) string {
	if !strings.ContainsRune(s, '%') {
		return s
	}
	u, err := url.PathUnescape(s)
	if err != nil {
		return s
	}
	return u
}

func matchCredentialTokenPair(recVal, liveVal string, opts Options) bool {
	return matchCredentialTokenPairWithRotation(recVal, liveVal, opts, false)
}

func matchCredentialTokenPairWithRotation(recVal, liveVal string, opts Options, parentRotated bool) bool {
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return false
	}
	if opts.classifyInboundPairMatch(recVal, liveVal) == inboundPairStrong {
		return true
	}
	rotated := parentRotated || isCredentialRotationAllowed(opts, recVal, liveVal)
	if !rotated && (isKnownPair(opts, recVal, liveVal) || hasKnownWrappedSegment(opts, recVal, liveVal)) {
		return false
	}
	// Percent-unescape cookie/credential values (e.g. Express "s%3A..." or
	// RFC 6265 "%3D"-padded Base64) before structured/Base64/colon checks.
	uRec := unescapeIfPercentEncoded(recVal)
	uLive := unescapeIfPercentEncoded(liveVal)
	if uRec != recVal || uLive != liveVal {
		if opts.classifyInboundPairMatch(uRec, uLive) == inboundPairStrong {
			return true
		}
		rotated = rotated || isCredentialRotationAllowed(opts, uRec, uLive)
		if !rotated && (isKnownPair(opts, uRec, uLive) || hasKnownWrappedSegment(opts, uRec, uLive)) {
			return false
		}
		recVal, liveVal = uRec, uLive
	}
	if isValidIBAN(recVal) || isValidIBAN(liveVal) {
		return false
	}
	if isDeterministicUUIDNoDash(recVal) || isDeterministicUUIDNoDash(liveVal) {
		return false
	}
	// Dashed non-dynamic UUIDs (v3/v5) are always refused, and dashed dynamic
	// UUIDs (v1/v4/v6/v7) must pass matchUUIDPair (rejecting counting UUIDs).
	if (isAnyUUIDSyntax(recVal) && !IsUUID(recVal)) || (isAnyUUIDSyntax(liveVal) && !IsUUID(liveVal)) {
		return false
	}
	if IsUUID(recVal) && IsUUID(liveVal) {
		if !matchUUIDPair(recVal, liveVal) {
			return false
		}
		return checkEmbeddedIDTimestamps(KindUUID, recVal, liveVal, opts)
	}
	if looksLikeJWT(recVal) || looksLikeJWT(liveVal) {
		return IsJWT(recVal) && IsJWT(liveVal) && matchJWTAllowRotation(recVal, liveVal, opts, rotated)
	}
	// Express signed cookies ("s:<payload>.<sig>") and dot/Rails "--" Base64-JSON
	// payloads must be checked before generic colon-separated <account>:<sig>
	// so Express "s%3AeyJ...%3D.<sig>" never skips Base64-JSON verification.
	if b64Kind, handled, ok := matchBase64OrURLTokenRaw(recVal, liveVal, opts, rotated); handled {
		return ok && b64Kind != KindNone
	}
	// Colon-separated <account>:<sig> tokens must keep the account prefix exact.
	if strings.ContainsRune(recVal, ':') || strings.ContainsRune(liveVal, ':') {
		return matchSharedKeyAuthWithRotation(recVal, liveVal, opts, rotated)
	}
	// require genuine token shape on BOTH sides (refuses plain words like
	// "viewer" vs "admin", "CA" vs "NY", "AdminUser1", "role_admin_v1",
	// "user_1001", "ORD-100042", credit cards) AND pairwise independence on the
	// varying inner portion (refuses 1-char sequential counters).
	if !isCredentialTokenShape(recVal) || !isCredentialTokenShape(liveVal) {
		return false
	}
	rVary, lVary := stripSharedDelimPrefixSuffix(recVal, liveVal)
	if tokensPairwiseIndependent(rVary, lVary) {
		return true
	}
	// Allow a short undelimited pure-alpha prefix (e.g. "sess" in
	// "sess9f2K7pQxV3" vs "sess4tR8mWzL0c") when the differing tails are
	// >= 10 chars, independently token-shaped, and pairwise independent.
	lcp := commonPrefixLen(recVal, liveVal)
	if lcp >= 2 && lcp <= 6 && isAllASCIIAlpha(recVal[:lcp]) {
		rTail, lTail := recVal[lcp:], liveVal[lcp:]
		if len(rTail) >= 10 && len(lTail) >= 10 &&
			isCredentialTokenShape(rTail) && isCredentialTokenShape(lTail) &&
			tokensPairwiseIndependent(rTail, lTail) {
			return true
		}
	}
	return false
}

func isAllASCIIAlpha(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}

func stripSharedDelimPrefixSuffix(a, b string) (string, string) {
	lcp := commonPrefixLen(a, b)
	for lcp > 0 && !isWrapperDelim(a[lcp-1]) {
		lcp--
	}
	ra, rb := a[lcp:], b[lcp:]
	lcs := commonSuffixLen(ra, rb)
	for lcs > 0 && !isWrapperDelim(ra[len(ra)-lcs]) {
		lcs--
	}
	ra, rb = ra[:len(ra)-lcs], rb[:len(rb)-lcs]
	if len(ra) < 6 || len(rb) < 6 {
		return a, b
	}
	return ra, rb
}

func matchAuthorizationHeader(recVal, liveVal string, opts Options) bool {
	recScheme, recCred, recHasScheme := splitAuthScheme(recVal)
	liveScheme, liveCred, liveHasScheme := splitAuthScheme(liveVal)
	if recHasScheme != liveHasScheme {
		return false
	}
	if !recHasScheme {
		return matchCredentialTokenPair(recVal, liveVal, opts)
	}
	// Same scheme required (e.g. Bearer != Basic).
	if !strings.EqualFold(recScheme, liveScheme) {
		return false
	}
	if recCred == "" || liveCred == "" || recCred == liveCred {
		return false
	}
	rotated := isCredentialRotationAllowed(opts, recVal, liveVal) || isCredentialRotationAllowed(opts, recCred, liveCred)
	// Rule 1 on BOTH full header and bare credential payload (e.g. User B's Bearer token).
	if !rotated && (isKnownPair(opts, recVal, liveVal) || isKnownPair(opts, recCred, liveCred)) {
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
		// Rule 2: Basic keeps its user, and both passwords must be non-empty.
		if recUser != liveUser || recPass == "" || livePass == "" || recPass == livePass {
			return false
		}
		if !rotated && !isCredentialRotationAllowed(opts, recPass, livePass) &&
			(isKnownPair(opts, recPass, livePass) || hasKnownWrappedSegment(opts, recPass, livePass)) {
			return false
		}
		return true

	case "aws4-hmac-sha256":
		return matchAWSSigV4Auth(recCred, liveCred, opts)

	case "digest":
		return matchDigestAuth(recCred, liveCred, opts)

	case "sharedkey", "sharedkeylite", "aws":
		return matchSharedKeyAuthWithRotation(recCred, liveCred, opts, rotated)

	case "oauth":
		return matchOAuth1Auth(recCred, liveCred, opts)

	case "signature":
		return matchSignatureAuth(recCred, liveCred, opts)

	case "hawk":
		return matchHawkAuth(recCred, liveCred, opts)

	case "bearer", "token", "bot", "apikey", "api-key", "jwt":
		if looksLikeParameterizedAuth(recCred) || looksLikeParameterizedAuth(liveCred) {
			return false
		}
		return matchCredentialTokenPairWithRotation(recCred, liveCred, opts, rotated)

	default:
		// refuse any unknown parameterized scheme (contains key=value).
		if looksLikeParameterizedAuth(recCred) || looksLikeParameterizedAuth(liveCred) {
			return false
		}
		// Colon-separated <account>:<sig> custom schemes (e.g. HMAC acct:sig)
		// must keep the prefix before ':' identical.
		if strings.ContainsRune(recCred, ':') || strings.ContainsRune(liveCred, ':') {
			return matchSharedKeyAuthWithRotation(recCred, liveCred, opts, rotated)
		}
		return matchCredentialTokenPairWithRotation(recCred, liveCred, opts, rotated)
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
	recCredParam, recHeaders, recSig, ok1 := parseSigV4Parts(recCred)
	liveCredParam, liveHeaders, liveSig, ok2 := parseSigV4Parts(liveCred)
	if !ok1 || !ok2 {
		return false
	}
	if recHeaders == "" || recHeaders != liveHeaders {
		return false
	}
	if recCredParam != liveCredParam {
		if !matchSigV4CredentialParam(recCredParam, liveCredParam, opts) {
			return false
		}
	}
	if !isHexToken(recSig, 64, 128) || !isHexToken(liveSig, 64, 128) || len(recSig) != len(liveSig) {
		return false
	}
	if recSig != liveSig {
		if diffHexPositions(recSig, liveSig) < 6 || isKnownPair(opts, recSig, liveSig) {
			return false
		}
	}
	return recCredParam != liveCredParam || recSig != liveSig
}

func parseSigV4Parts(cred string) (credential, signedHeaders, signature string, ok bool) {
	seenCred, seenHeaders, seenSig := false, false, false
	for _, part := range strings.Split(cred, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			return "", "", "", false
		}
		if val, cut := strings.CutPrefix(p, "Credential="); cut {
			if seenCred {
				return "", "", "", false
			}
			segs := strings.Split(strings.TrimSpace(val), "/")
			if len(segs) != 5 || segs[0] == "" || segs[2] == "" || segs[3] == "" || segs[4] != "aws4_request" || plainDateKind(segs[1]) != plainDateCompact {
				return "", "", "", false
			}
			credential = strings.TrimSpace(val)
			seenCred = true
		} else if val, cut := strings.CutPrefix(p, "SignedHeaders="); cut {
			if seenHeaders {
				return "", "", "", false
			}
			signedHeaders = strings.ToLower(strings.TrimSpace(val))
			seenHeaders = true
		} else if val, cut := strings.CutPrefix(p, "Signature="); cut {
			if seenSig {
				return "", "", "", false
			}
			signature = strings.TrimSpace(val)
			seenSig = true
		} else {
			// Refuse unknown comma-separated SigV4 parameters.
			return "", "", "", false
		}
	}
	if !seenCred || !seenHeaders || !seenSig || signedHeaders == "" || signature == "" {
		return "", "", "", false
	}
	return credential, signedHeaders, signature, true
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
		// Rule 1 + known values, plain words (e.g. state=CA vs NY),
		// and mismatched JWTs/Base64-JSON are refused.
		if !matchCredentialTokenPair(recV, liveV, opts) {
			return false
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
		if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
			val = val[1 : len(val)-1]
		}
		if name == "" {
			return nil, false
		}
		if prev, dup := out[name]; dup && prev != val {
			return nil, false
		}
		out[name] = val
	}
	return out, len(out) > 0
}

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
	words := splitIdentifierWords(trimmed)
	if len(words) == 0 {
		return false
	}
	if isStoredEntityTokenField(words) {
		return false
	}
	last := words[len(words)-1]
	switch last {
	case "session", "sessionid", "jsessionid", "phpsessid", "sid",
		"csrf", "xsrf", "jwt", "nonce":
		return true
	case "token":
		// Allowlist explicit auth/session/csrf/oauth/jwt *_token cookie names
		// rather than wildcard matching any business entity *_token cookie
		// (e.g. order_token, cart_token, booking_token, invoice_token).
		if len(words) == 1 {
			return true
		}
		prev := words[len(words)-2]
		switch prev {
		case "auth", "access", "refresh", "id", "session", "sess",
			"csrf", "xsrf", "antiforgery", "anti", "forgery",
			"oauth", "oidc", "jwt", "bearer", "sso", "login", "remember",
			"security", "api", "app", "service", "vault", "consul", "gitlab":
			return true
		}
		return false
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

// isNonRandomWordOrBusinessValue is the single shared guard blocking English
// PascalCase/CamelCase words, delimited word phrases (snake_case, kebab-case,
// Title_Case, word+digit entity IDs), and word+trailing-digit identifiers
// across matchBase64OrURLTokenRaw, isNamedRandomOpaqueToken,
// isCredentialTokenShape, and isShortCorrelationID.
func isNonRandomWordOrBusinessValue(s string) bool {
	return isWordPhrase(s) || isPascalOrCamelWordWithTrailingDigits(s)
}

// isCreditCardPANShape reports whether s is a 13..19-digit bare or dash-grouped
// payment card / account number (always exact, never a random credential).
func isCreditCardPANShape(s string) bool {
	digits := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			digits++
		} else if c != '-' {
			return false
		}
	}
	return digits >= 13 && digits <= 19
}

// isCredentialTokenShape enforces a credential header or session/state
// cookie value must look like a random/cryptographic token (UUID, hex, Base64,
// or mixed letters+digits >= 8 chars), NEVER a plain word such as "CA", "NY",
// "viewer", "admin", "true", a snake_case/TitleCase status word phrase, a
// word+digit entity ID ("user_1001", "ORD-100042", "Admin123"), a credit card
// PAN, an IBAN, or a non-dynamic UUID v3/v5.
func isCredentialTokenShape(s string) bool {
	if len(s) < 8 || len(s) > MaxJWTLen {
		return false
	}
	if isNonRandomWordOrBusinessValue(s) || isVersionLike(s) || isValidIBAN(s) || isDeterministicUUIDNoDash(s) || isCreditCardPANShape(s) {
		return false
	}
	if isAnyUUIDSyntax(s) && !IsUUID(s) {
		return false
	}
	if isBareStructuredID(s) || IsUUID(s) || IsUUIDNoDash(s) {
		return true
	}
	if isHexToken(s, 16, 1024) && hasEnoughHexDistinct(s, 5) {
		return true
	}
	// Allow URL-encoded cookie prefixes like Express "s%3A..." and standard
	// token characters [A-Za-z0-9._~+/=-%] (bare ':' is routed via matchSharedKeyAuth).
	var hasUpper, hasLower, hasDigit, hasSym bool
	var digits, transitions int
	prevClass := 0 // 1=letter, 2=digit, 3=other
	for i := 0; i < len(s); i++ {
		c := s[i]
		cls := 0
		switch {
		case c >= 'A' && c <= 'Z':
			hasUpper = true
			cls = 1
		case c >= 'a' && c <= 'z':
			hasLower = true
			cls = 1
		case c >= '0' && c <= '9':
			hasDigit = true
			digits++
			cls = 2
		case c == '-' || c == '_' || c == '.' || c == '~' || c == '+' || c == '/' || c == '=' || c == '%':
			hasSym = true
			cls = 3
		default:
			return false
		}
		if prevClass != 0 && cls != prevClass && cls != 3 && prevClass != 3 {
			transitions++
		}
		if cls != 3 {
			prevClass = cls
		}
	}
	if !hasUpper && !hasLower {
		// Pure digits / symbols only: require >= 20 chars (blocks 13..19-digit
		// card/account numbers and small numeric IDs).
		return len(s) >= 20 && digits >= 16 && shannonEntropy(s) >= 2.5
	}
	// Pure letters with no digits (e.g. "viewer", "admin", "administrator"):
	// refuse unless >= 20 chars with BOTH uppercase & lowercase AND high entropy
	// (e.g. a 22-char Base64URL random token that happened to draw zero digits).
	if !hasDigit {
		return len(s) >= 20 && hasUpper && hasLower && shannonEntropy(s) >= 3.3
	}
	// Reject single-transition "word + digits" / "PREFIX-digits" IDs regardless
	// of capitalization (e.g. "Admin123", "Customer1001", "user_1001", "ORD-100042").
	if transitions <= 1 && (!hasUpper || !hasLower) {
		return false
	}
	// Short 8..11 char tokens (e.g. "a8f3k2p9", "sk_9f2K7"): require >= 2
	// digit/letter transitions and >= 2 digits, blocking plain words + digits.
	if len(s) < 12 {
		return transitions >= 2 && digits >= 2
	}
	if transitions <= 1 && !hasSym {
		return false
	}
	return shannonEntropy(s) >= 2.6
}

func isSinglePlainWord(s string) bool {
	if len(s) < 3 {
		return false
	}
	allLower, allUpper := true, true
	titleCase := s[0] >= 'A' && s[0] <= 'Z'
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			allUpper = false
		} else if c >= 'A' && c <= 'Z' {
			allLower = false
			if i > 0 {
				titleCase = false
			}
		} else {
			return false
		}
	}
	return allLower || allUpper || titleCase
}

// isPascalOrCamelWordWithTrailingDigits detects plain CamelCase/PascalCase
// words or single plain words optionally ending with [Vv] and/or digits
// (e.g. "CustomerOrderPending", "AdminUser1", "Admin123", "OrderV20",
// "OrderItemV12", "Customer1001", "AwaitingPaymentStep01") so they are never
// accepted as random opaque tokens or credentials.
func isPascalOrCamelWordWithTrailingDigits(s string) bool {
	if strings.ContainsAny(s, "-_./+=") {
		return false
	}
	end := len(s)
	trailingDigits := 0
	for end > 0 && s[end-1] >= '0' && s[end-1] <= '9' {
		end--
		trailingDigits++
	}
	if end < 3 {
		return false
	}
	stem := s[:end]
	if trailingDigits == 0 {
		return isPascalOrCamelWord(stem)
	}
	if isSinglePlainWord(stem) || isPascalOrCamelWord(stem) {
		return true
	}
	// Catch "<Word>V<digits>" / "<PascalWord>V<digits>" (e.g. "OrderV20", "OrderItemV12").
	if len(stem) >= 4 && (stem[len(stem)-1] == 'V' || stem[len(stem)-1] == 'v') {
		base := stem[:len(stem)-1]
		return isSinglePlainWord(base) || isPascalOrCamelWord(base)
	}
	return false
}

// ── Known-value and field-name helpers (Rules 1 & 3) ───────────────────────

func hasNonPrintableByte(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] >= 0x7f {
			return true
		}
	}
	return false
}

func formatUUID16Bytes(b []byte) string {
	const hexDigits = "0123456789abcdef"
	var buf [36]byte
	dst := 0
	for i := 0; i < 16; i++ {
		if i == 4 || i == 6 || i == 8 || i == 10 {
			buf[dst] = '-'
			dst++
		}
		buf[dst] = hexDigits[b[i]>>4]
		buf[dst+1] = hexDigits[b[i]&0x0f]
		dst += 2
	}
	return string(buf[:])
}

func decodeBase64Exact16Val(s string) ([]byte, bool) {
	if len(s) < 22 || len(s) > 24 {
		return nil, false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isB64 := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/' || c == '-' || c == '_' || c == '='
		if !isB64 {
			return nil, false
		}
	}
	var dec []byte
	var err error
	if strings.ContainsAny(s, "-_") {
		if strings.ContainsRune(s, '=') {
			dec, err = base64.URLEncoding.DecodeString(s)
		} else {
			dec, err = base64.RawURLEncoding.DecodeString(s)
		}
	} else {
		if strings.ContainsRune(s, '=') {
			dec, err = base64.StdEncoding.DecodeString(s)
		} else {
			dec, err = base64.RawStdEncoding.DecodeString(s)
		}
	}
	if err != nil || len(dec) != 16 {
		return nil, false
	}
	return dec, true
}

func callKnownUUID16(fn func(string) bool, raw []byte) bool {
	if len(raw) != 16 {
		return false
	}
	// RFC 4122 big-endian order.
	if u := formatUUID16Bytes(raw); fn(u) || fn(stripDashesLower32(u)) {
		return true
	}
	// C#/.NET legacy UUID byte order.
	var cs [16]byte
	cs[0], cs[1], cs[2], cs[3] = raw[3], raw[2], raw[1], raw[0]
	cs[4], cs[5] = raw[5], raw[4]
	cs[6], cs[7] = raw[7], raw[6]
	copy(cs[8:], raw[8:])
	if u := formatUUID16Bytes(cs[:]); fn(u) || fn(stripDashesLower32(u)) {
		return true
	}
	// Java legacy UUID byte order.
	var jv [16]byte
	for i := 0; i < 8; i++ {
		jv[i] = raw[7-i]
		jv[8+i] = raw[15-i]
	}
	if u := formatUUID16Bytes(jv[:]); fn(u) || fn(stripDashesLower32(u)) {
		return true
	}
	return false
}

func hasUpperOrNonASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || c >= 0x80 {
			return true
		}
	}
	return false
}

func callKnownFn(fn func(string) bool, v string) bool {
	if fn == nil || v == "" || len(v) > MaxJWTLen {
		return false
	}
	if fn(v) {
		return true
	}
	if len(v) <= 256 && hasUpperOrNonASCII(v) {
		if low := strings.ToLower(v); low != v && fn(low) {
			return true
		}
	}
	// Also probe canonical dashless form when v is a dashed UUID.
	if isAnyUUIDSyntax(v) {
		if fn(stripDashesLower32(v)) {
			return true
		}
	}
	// Probe 16-byte raw non-printable binary strings (MySQL BINARY(16) rows)
	// and base64-encoded 16-byte values (MySQL COM_STMT_EXECUTE parameters).
	if len(v) == 16 && hasNonPrintableByte(v) {
		if callKnownUUID16(fn, []byte(v)) {
			return true
		}
	} else if raw, ok := decodeBase64Exact16Val(v); ok {
		if callKnownUUID16(fn, raw) {
			return true
		}
	}
	return false
}

const ReasonAppStartCollidingValue = "app-start colliding recorded value"

func relaxAppStartColliding(opts Options, recVal, liveVal string, inboundFieldRec, inboundFieldLive bool, depth int) bool {
	fn := strings.TrimSpace(opts.FieldName)
	if leaf := strings.ToLower(strings.Trim(fn[strings.LastIndexAny(fn, "./:[")+1:], "`\"'[] ")); !opts.BeforeFirstTest || opts.MockReplay || opts.IndexIncomplete || opts.IsWHOField == nil || opts.IsWHOValuePrefix == nil || fn == "" || leaf == "" || hasJSONContainerPrefix(recVal) || hasJSONContainerPrefix(liveVal) || strings.Contains("|id|key|table|path|url|uri|topic|queue|collection|bucket|schema|db|database|op|cmd|method|action|type|kind|name|status|state|", "|"+leaf+"|") || inboundFieldRec || inboundFieldLive || isKnownRec(opts, recVal) || callKnownFn(opts.IsKnownValue, liveVal) || callKnownFn(opts.SeenClear, liveVal) || isAnsweredBeforeRec(opts, recVal) || opts.IsWHOField(fn) || opts.IsWHOValuePrefix(recVal) || opts.IsWHOValuePrefix(liveVal) || IsCredentialFieldName(fn) || IsCredentialHeader(fn) || isCredentialScopeFieldName(fn) || isQueryOrPathFieldName(fn) || isHostIdentityFieldName(fn) || isFinancialAmountFieldName(fn) || IsDeniedDigestFieldName(fn) || isCommerceOrOrderFieldName(fn) {
		return false
	}
	opts.IsKnownRecordedValue, opts.BeforeFirstTest = nil, false
	v, _, _ := matchValueVerdictDepth(recVal, liveVal, opts, depth+1)
	return v != VerdictDifferent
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

func hasKnownWrappedSegment(opts Options, recVal, liveVal string) bool {
	if opts.IsKnownValue == nil && opts.IsKnownRecordedValue == nil && opts.SeenClear == nil {
		return false
	}
	lcp := commonPrefixLen(recVal, liveVal)
	lcs := commonSuffixLen(recVal[lcp:], liveVal[lcp:])
	recLo, recHi := lcp, len(recVal)-lcs
	liveLo, liveHi := lcp, len(liveVal)-lcs
	origNowLoc := time.Local
	now := opts.Now
	if now.IsZero() && !opts.RecordedAt.IsZero() {
		now = time.Now().UTC()
	} else if !now.IsZero() {
		origNowLoc = now.Location()
	}
	allowCompact := !opts.RecordedAt.IsZero() && !isNonCalendarFieldName(opts.FieldName)
	var recPairMatch, livePairMatch func(string) bool
	if opts.IsInboundPair != nil {
		var pairSearch *inboundPairTextSearch
		ensureSearch := func() *inboundPairTextSearch {
			if pairSearch == nil {
				pairSearch = newInboundPairTextSearch(recVal, liveVal, nil, nil, opts)
			}
			return pairSearch
		}
		recPairMatch = func(sub string) bool {
			if isWeakInboundToken(sub) {
				if kvKey, isStrictKV := compositePrecedingKey(recVal, recLo); kvKey != "" {
					if isDisallowedWeakInboundPairFieldName(kvKey) {
						return false
					}
					if isStrictKV && !isIDLikeFieldName(kvKey) && opts.IsInboundFieldPair == nil {
						return false
					}
				} else if prevPath := compositePrecedingPathSeg(recVal, recLo); prevPath != "" && isDisallowedWeakInboundPairFieldName(prevPath) {
					return false
				} else if isDisallowedWeakInboundPairFieldName(opts.FieldName) {
					return false
				}
			}
			return ensureSearch().matchRecToken(sub)
		}
		livePairMatch = func(sub string) bool {
			if isWeakInboundToken(sub) {
				if kvKey, isStrictKV := compositePrecedingKey(liveVal, liveLo); kvKey != "" {
					if isDisallowedWeakInboundPairFieldName(kvKey) {
						return false
					}
					if isStrictKV && !isIDLikeFieldName(kvKey) && opts.IsInboundFieldPair == nil {
						return false
					}
				} else if prevPath := compositePrecedingPathSeg(liveVal, liveLo); prevPath != "" && isDisallowedWeakInboundPairFieldName(prevPath) {
					return false
				} else if isDisallowedWeakInboundPairFieldName(opts.FieldName) {
					return false
				}
			}
			return ensureSearch().matchLiveToken(sub)
		}
	}
	skipRecLettersOnly := otherSideHas12HexContainerID(liveVal, liveLo, liveHi)
	skipLiveLettersOnly := otherSideHas12HexContainerID(recVal, recLo, recHi)
	multiWord5 := hasAtLeastFreeTextWords(recVal, 5) && hasAtLeastFreeTextWords(liveVal, 5)
	return hasKnownDelimitedInner(recVal, liveVal, recLo, recHi, opts.RecordedAt, now, origNowLoc, allowCompact, opts.FieldName, skipRecLettersOnly, multiWord5, func(sub string) bool {
		if multiWord5 {
			return isKnownInMultiWordText(opts, sub, false)
		}
		return isKnownRec(opts, sub)
	}, recPairMatch) ||
		hasKnownDelimitedInner(liveVal, recVal, liveLo, liveHi, now, opts.RecordedAt, origNowLoc, allowCompact, opts.FieldName, skipLiveLettersOnly, multiWord5, func(sub string) bool {
			if multiWord5 {
				return isKnownInMultiWordText(opts, sub, true)
			}
			return isKnownLive(opts, sub)
		}, livePairMatch)
}

func isTokenSubSplitByte(c byte) bool {
	switch c {
	case ':', '/', '=', '&', ';', ',', '(', ')', '[', ']', '{', '}', '?', '#', '@', '|':
		return true
	}
	return false
}

// visitNonNumericDotStems calls fn once per unique mixed alphanumeric
// dot-delimited stem or segment of length >= 6 containing at least one digit
// within tok (e.g. trailing dots, multi-dot extensions like ".tar.gz", or
// leading dot prefixes like "orders.ORD-..."). Pure numeric decimals,
// fractional Unix epochs, and letters-only plain words (e.g. "order.created"
// or "internal" in host names) are skipped.
func visitNonNumericDotStems(tok string, fn func(string)) {
	trimmed := strings.TrimRight(tok, ".")
	if trimmed == "" || isPlainNumber(trimmed) || isUnsignedNumber(trimmed) {
		return
	}
	isMixedIDStem := func(s string) bool {
		if len(s) < 6 || isPlainNumber(s) || isUnsignedNumber(s) {
			return false
		}
		for i := 0; i < len(s); i++ {
			if s[i] >= '0' && s[i] <= '9' {
				return true
			}
		}
		return false
	}
	if trimmed != tok && isMixedIDStem(trimmed) {
		fn(trimmed)
	}
	firstDot := strings.IndexByte(trimmed, '.')
	if firstDot < 0 {
		return
	}
	const maxDotStems = 32
	emitted := 0
	cur := trimmed
	for emitted < maxDotStems {
		dot := strings.LastIndexByte(cur, '.')
		if dot < 6 {
			break
		}
		cur = cur[:dot]
		if isMixedIDStem(cur) {
			fn(cur)
			emitted++
		}
	}
	// Emit remaining dot-separated segments after the first dot (the first
	// segment was already emitted above when firstDot >= 6).
	start := firstDot + 1
	for start < len(trimmed) && emitted < maxDotStems {
		rel := strings.IndexByte(trimmed[start:], '.')
		end := len(trimmed)
		if rel >= 0 {
			end = start + rel
		}
		seg := trimmed[start:end]
		if isMixedIDStem(seg) {
			fn(seg)
			emitted++
		}
		if rel < 0 {
			break
		}
		start = end + 1
	}
}

// countTokensOnePass counts bounded occurrences of every token and
// delimiter-split sub-token (plus embedded 36-char UUIDs) in a single linear
// pass over text, replacing repeated O(len(text)) scans per token.
func countTokensOnePass(text string) map[string]int {
	counts := make(map[string]int, 16)
	i := 0
	n := len(text)
	for i < n {
		for i < n {
			if step, esc := isJSONEscapeSplit(text, i); esc {
				i += step
				continue
			}
			if isTokenSplitByte(text[i]) {
				i++
				continue
			}
			break
		}
		start := i
		for i < n && !isTokenSplitByte(text[i]) && text[i] != '\\' {
			i++
		}
		if i <= start {
			continue
		}
		span := strings.TrimLeft(text[start:i], ":")
		if span == "" {
			continue
		}
		counts[strings.ToLower(span)]++
		hasSubDelim := false
		for j := 0; j < len(span); j++ {
			if isTokenSubSplitByte(span[j]) {
				hasSubDelim = true
				break
			}
		}
		if hasSubDelim {
			j := 0
			for j < len(span) {
				for j < len(span) && isTokenSubSplitByte(span[j]) {
					j++
				}
				sStart := j
				for j < len(span) && !isTokenSubSplitByte(span[j]) {
					j++
				}
				if j > sStart {
					sub := span[sStart:j]
					if sub != span {
						counts[strings.ToLower(sub)]++
					}
					visitNonNumericDotStems(sub, func(stem string) {
						counts[strings.ToLower(stem)]++
					})
					if len(sub) > 36 {
						scanEmbeddedUUIDs(sub, func(u string) {
							counts[strings.ToLower(u)]++
						})
					}
				}
			}
		} else {
			visitNonNumericDotStems(span, func(stem string) {
				counts[strings.ToLower(stem)]++
			})
			if len(span) > 36 {
				scanEmbeddedUUIDs(span, func(u string) {
					counts[strings.ToLower(u)]++
				})
			}
		}
	}
	return counts
}

// inboundPairTextSearch performs O(R + L) paired-token lookup between recVal
// and liveVal using one pass per text and one hash map per call.
type inboundPairTextSearch struct {
	recVal     string
	liveVal    string
	opts       Options
	recToks    map[string]string
	liveToks   map[string]string
	recCounts  map[string]int
	liveCounts map[string]int
	liveByHash map[[32]byte][]string
	recByHash  map[[32]byte][]string
}

func newInboundPairTextSearch(recVal, liveVal string, recToks, liveToks map[string]string, opts Options) *inboundPairTextSearch {
	s := &inboundPairTextSearch{
		recVal:     recVal,
		liveVal:    liveVal,
		opts:       opts,
		recToks:    recToks,
		liveToks:   liveToks,
		recCounts:  countTokensOnePass(recVal),
		liveCounts: countTokensOnePass(liveVal),
	}
	if s.recToks == nil {
		s.recToks = collectWrappedPairTokens(recVal)
	}
	if s.liveToks == nil {
		s.liveToks = collectWrappedPairTokens(liveVal)
	}
	return s
}

func collectWrappedPairTokens(text string) map[string]string {
	toks := make(map[string]string, 16)
	add := func(tok string) {
		if tok == "" {
			return
		}
		k := strings.ToLower(tok)
		if _, exists := toks[k]; !exists {
			toks[k] = tok
		}
	}
	extractKnownTokens(text, false, add)
	for i := 0; i < len(text); {
		for i < len(text) && isWrapperDelim(text[i]) {
			i++
		}
		start := i
		for i < len(text) && !isWrapperDelim(text[i]) {
			i++
		}
		if i > start {
			add(text[start:i])
		}
	}
	return toks
}

func buildInboundTokenHashIndex(toks map[string]string) map[[32]byte][]string {
	idx := make(map[[32]byte][]string, len(toks))
	for k, raw := range toks {
		h, canon, hasCanon, ok := hashInboundToken(raw)
		if !ok {
			continue
		}
		idx[h] = append(idx[h], k)
		if hasCanon {
			idx[canon] = append(idx[canon], k)
		}
	}
	return idx
}

func (s *inboundPairTextSearch) ensureLiveHashIndex() {
	if s.liveByHash == nil {
		s.liveByHash = buildInboundTokenHashIndex(s.liveToks)
	}
}

func (s *inboundPairTextSearch) ensureRecHashIndex() {
	if s.recByHash == nil {
		s.recByHash = buildInboundTokenHashIndex(s.recToks)
	}
}

func (s *inboundPairTextSearch) countIn(m map[string]int, fullText, tok string) int {
	k := strings.ToLower(tok)
	if c, ok := m[k]; ok {
		return c
	}
	if tok == fullText {
		return 1
	}
	return 0
}

func isWeakInboundFieldAllowed(field, rt, lt string, opts Options) bool {
	if isDisallowedWeakInboundPairFieldName(field) {
		return false
	}
	return isIDLikeFieldName(field) ||
		(opts.IsInboundFieldPair != nil && opts.IsInboundFieldPair(field, rt, lt))
}

// countAllowedWeakOccurrences counts bounded occurrences of tok in text that
// stand in an allowed weak-inbound-pair context (id-like or learned KV key,
// composite URL/path segment whose preceding segment is not disallowed, or
// id-like/learned field name), rejecting disallowed business KV keys such as
// status=active, quantity=1, page=1, or JSON "quantity":2.
func countAllowedWeakOccurrences(text, otherText, tok, rt, lt string, opts Options) int {
	if tok == "" || text == "" {
		return 0
	}
	pathOK := !isDisallowedWeakInboundPairFieldName(opts.FieldName) && isCompositeURLOrPathWeakPair(text, otherText)
	fieldOK := isWeakInboundFieldAllowed(opts.FieldName, rt, lt, opts)
	foundAny := false
	allowed := 0
	for i := 0; i+len(tok) <= len(text); i++ {
		if i > 0 && !isInboundCompositeDelim(text[i-1]) {
			continue
		}
		end := i + len(tok)
		if end < len(text) && !isInboundCompositeDelim(text[end]) {
			continue
		}
		if !strings.EqualFold(text[i:end], tok) {
			continue
		}
		foundAny = true
		if kvKey, isStrictKV := compositePrecedingKey(text, i); kvKey != "" {
			if isDisallowedWeakInboundPairFieldName(kvKey) {
				continue
			}
			if isWeakInboundFieldAllowed(kvKey, rt, lt, opts) || (!isStrictKV && fieldOK) {
				allowed++
			}
		} else if i > 0 && text[i-1] == '/' {
			prevPath := compositePrecedingPathSeg(text, i)
			if prevPath != "" && isDisallowedWeakInboundPairFieldName(prevPath) {
				continue
			}
			if pathOK || fieldOK {
				allowed++
			}
		} else if fieldOK {
			allowed++
		}
	}
	if !foundAny && fieldOK {
		return 1
	}
	return allowed
}

func (s *inboundPairTextSearch) matchRecToken(tok string) bool {
	if s.opts.IsInboundPair == nil || tok == "" || s.liveVal == "" {
		return false
	}
	need := s.countIn(s.recCounts, s.recVal, tok) - s.countIn(s.liveCounts, s.liveVal, tok)
	reqRec := need
	if reqRec < 1 {
		reqRec = 1
	}
	if len(tok) <= MaxJWTLen && len(s.liveVal) <= MaxJWTLen && s.opts.IsInboundPair(tok, s.liveVal) {
		if isWeakInboundToken(tok) || isWeakInboundToken(s.liveVal) {
			if countAllowedWeakOccurrences(s.recVal, s.liveVal, tok, tok, s.liveVal, s.opts) < reqRec ||
				!isWeakInboundFieldAllowed(s.opts.FieldName, tok, s.liveVal, s.opts) {
				return false
			}
		}
		return need <= 1
	}
	have := 0
	anyPaired := false
	tokWeak := isWeakInboundToken(tok)
	if s.opts.LookupInboundLiveHashes != nil {
		partners := s.opts.LookupInboundLiveHashes(tok)
		if len(partners) == 0 {
			return false
		}
		s.ensureLiveHashIndex()
		seenL := make(map[string]struct{}, len(partners))
		for _, pHash := range partners {
			for _, lkey := range s.liveByHash[pHash] {
				if _, dup := seenL[lkey]; dup {
					continue
				}
				seenL[lkey] = struct{}{}
				lt := s.liveToks[lkey]
				maxAllowedLive := -1
				if tokWeak || isWeakInboundToken(lt) {
					if countAllowedWeakOccurrences(s.recVal, s.liveVal, tok, tok, lt, s.opts) < reqRec {
						continue
					}
					maxAllowedLive = countAllowedWeakOccurrences(s.liveVal, s.recVal, lt, tok, lt, s.opts)
					if maxAllowedLive < 1 {
						continue
					}
				}
				anyPaired = true
				chained := false
				for _, p2 := range s.opts.LookupInboundLiveHashes(lt) {
					for _, lkey2 := range s.liveByHash[p2] {
						if lkey2 != lkey {
							chained = true
							break
						}
					}
					if chained {
						break
					}
				}
				c := s.liveCounts[lkey]
				if !chained {
					c -= s.recCounts[lkey]
				}
				if maxAllowedLive >= 0 && c > maxAllowedLive {
					c = maxAllowedLive
				}
				if c > 0 {
					have += c
				}
			}
		}
	} else {
		for lkey, lt := range s.liveToks {
			if !s.opts.IsInboundPair(tok, lt) {
				continue
			}
			maxAllowedLive := -1
			if tokWeak || isWeakInboundToken(lt) {
				if countAllowedWeakOccurrences(s.recVal, s.liveVal, tok, tok, lt, s.opts) < reqRec {
					continue
				}
				maxAllowedLive = countAllowedWeakOccurrences(s.liveVal, s.recVal, lt, tok, lt, s.opts)
				if maxAllowedLive < 1 {
					continue
				}
			}
			anyPaired = true
			chained := false
			for lkey2, lt2 := range s.liveToks {
				if lkey2 != lkey && s.opts.IsInboundPair(lt, lt2) {
					chained = true
					break
				}
			}
			c := s.liveCounts[lkey]
			if !chained {
				c -= s.recCounts[lkey]
			}
			if maxAllowedLive >= 0 && c > maxAllowedLive {
				c = maxAllowedLive
			}
			if c > 0 {
				have += c
			}
		}
	}
	return anyPaired && (need <= 0 || have >= need)
}

func (s *inboundPairTextSearch) matchLiveToken(tok string) bool {
	if s.opts.IsInboundPair == nil || tok == "" || s.recVal == "" {
		return false
	}
	need := s.countIn(s.liveCounts, s.liveVal, tok) - s.countIn(s.recCounts, s.recVal, tok)
	reqLive := need
	if reqLive < 1 {
		reqLive = 1
	}
	if len(s.recVal) <= MaxJWTLen && len(tok) <= MaxJWTLen && s.opts.IsInboundPair(s.recVal, tok) {
		if isWeakInboundToken(s.recVal) || isWeakInboundToken(tok) {
			if countAllowedWeakOccurrences(s.liveVal, s.recVal, tok, s.recVal, tok, s.opts) < reqLive ||
				!isWeakInboundFieldAllowed(s.opts.FieldName, s.recVal, tok, s.opts) {
				return false
			}
		}
		return need <= 1
	}
	have := 0
	anyPaired := false
	tokWeak := isWeakInboundToken(tok)
	if s.opts.LookupInboundRecHashes != nil {
		partners := s.opts.LookupInboundRecHashes(tok)
		if len(partners) == 0 {
			return false
		}
		s.ensureRecHashIndex()
		seenR := make(map[string]struct{}, len(partners))
		for _, pHash := range partners {
			for _, rkey := range s.recByHash[pHash] {
				if _, dup := seenR[rkey]; dup {
					continue
				}
				seenR[rkey] = struct{}{}
				rt := s.recToks[rkey]
				maxAllowedRec := -1
				if tokWeak || isWeakInboundToken(rt) {
					if countAllowedWeakOccurrences(s.liveVal, s.recVal, tok, rt, tok, s.opts) < reqLive {
						continue
					}
					maxAllowedRec = countAllowedWeakOccurrences(s.recVal, s.liveVal, rt, rt, tok, s.opts)
					if maxAllowedRec < 1 {
						continue
					}
				}
				anyPaired = true
				chained := false
				for _, p0 := range s.opts.LookupInboundRecHashes(rt) {
					for _, rkey0 := range s.recByHash[p0] {
						if rkey0 != rkey {
							chained = true
							break
						}
					}
					if chained {
						break
					}
				}
				c := s.recCounts[rkey]
				if !chained {
					c -= s.liveCounts[rkey]
				}
				if maxAllowedRec >= 0 && c > maxAllowedRec {
					c = maxAllowedRec
				}
				if c > 0 {
					have += c
				}
			}
		}
	} else {
		for rkey, rt := range s.recToks {
			if !s.opts.IsInboundPair(rt, tok) {
				continue
			}
			maxAllowedRec := -1
			if tokWeak || isWeakInboundToken(rt) {
				if countAllowedWeakOccurrences(s.liveVal, s.recVal, tok, rt, tok, s.opts) < reqLive {
					continue
				}
				maxAllowedRec = countAllowedWeakOccurrences(s.recVal, s.liveVal, rt, rt, tok, s.opts)
				if maxAllowedRec < 1 {
					continue
				}
			}
			anyPaired = true
			chained := false
			for rkey0, rt0 := range s.recToks {
				if rkey0 != rkey && s.opts.IsInboundPair(rt0, rt) {
					chained = true
					break
				}
			}
			c := s.recCounts[rkey]
			if !chained {
				c -= s.liveCounts[rkey]
			}
			if maxAllowedRec >= 0 && c > maxAllowedRec {
				c = maxAllowedRec
			}
			if c > 0 {
				have += c
			}
		}
	}
	return anyPaired && (need <= 0 || have >= need)
}

func containsBoundedDateToken(s, tok string, fold bool) bool {
	if tok == "" || len(tok) > len(s) {
		return false
	}
	for i := 0; i+len(tok) <= len(s); i++ {
		if i > 0 && isASCIIAlnumByte(s[i-1]) {
			continue
		}
		end := i + len(tok)
		if end < len(s) && isASCIIAlnumByte(s[end]) {
			continue
		}
		cand := s[i:end]
		if cand == tok || (fold && strings.EqualFold(cand, tok)) {
			return true
		}
	}
	return false
}

// isDockerContainerID12Hex reports whether s is a 12-char mixed-hex Docker
// container ID (all ASCII hex digits with at least one digit and one letter).
func isDockerContainerID12Hex(s string) bool {
	if len(s) != 12 {
		return false
	}
	hasDigit, hasAlpha := false, false
	for i := 0; i < 12; i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			hasDigit = true
		case (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F'):
			hasAlpha = true
		default:
			return false
		}
	}
	return hasDigit && hasAlpha
}

func otherSideHas12HexContainerID(otherVal string, otherLo, otherHi int) bool {
	if otherLo >= otherHi || otherHi > len(otherVal) {
		return false
	}
	lo := otherLo
	for lo > 0 && !isKnownTokenBoundaryByte(otherVal[lo-1]) {
		lo--
	}
	hi := otherHi
	for hi < len(otherVal) && !isKnownTokenBoundaryByte(otherVal[hi]) {
		hi++
	}
	return isDockerContainerID12Hex(otherVal[lo:hi])
}

func isLettersOrHostSeparators(s string) bool {
	hasLetter := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
			hasLetter = true
		case c == '-' || c == '_' || c == '.':
		default:
			return false
		}
	}
	return hasLetter
}

func extractDifferingPodDeployment(val string, diffLo, diffHi int) string {
	if diffLo >= diffHi || diffHi > len(val) {
		return ""
	}
	lo := diffLo
	for lo > 0 && !isKnownTokenBoundaryByte(val[lo-1]) {
		lo--
	}
	hi := diffHi
	for hi < len(val) && !isKnownTokenBoundaryByte(val[hi]) {
		hi++
	}
	if kind, group, _, valid := parseEphemeralContainerHostPort(val[lo:hi], false); valid && kind == ephemeralAddrPodName {
		name, _, _ := strings.Cut(group, "|")
		return name
	}
	return ""
}

func containsFreeTextSpace(s string) bool {
	for i := 0; i < len(s); i++ {
		if isFreeTextSpace(s[i]) {
			return true
		}
	}
	return false
}

func hasKnownDelimitedInner(val, otherVal string, diffLo, diffHi int, valClock, otherClock time.Time, extraLoc *time.Location, allowCompact bool, fieldName string, skipLettersOnly, noWhitespace bool, check func(string) bool, pairMatch func(string) bool) bool {
	if diffLo >= diffHi {
		return false
	}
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
	var wsSeg [32]uint32
	n := 0
	var seg uint32
	for i := scanStart; i < len(val) && n < len(delims); i++ {
		c := val[i]
		if c >= 'a' && c <= 'z' {
			continue
		}
		if noWhitespace && isFreeTextSpace(c) {
			seg++
			continue
		}
		if isWrapperDelim(c) {
			delims[n] = i
			wsSeg[n] = seg
			n++
		}
	}
	if n == 0 {
		return false
	}
	noWSBeforeScanStart := !noWhitespace || !containsFreeTextSpace(val[:scanStart])
	noWSTail := !noWhitespace || !containsFreeTextSpace(val[delims[n-1]+1:])
	overlapsDiff := func(lo, hi int) bool {
		return hi > diffLo && lo < diffHi
	}
	var maskedOtherDelim string
	var maskedOtherDelimCnt int
	maskedOtherDelimReady := false
	var maskedOther string
	var maskedOtherCnt int
	var maskedOtherHours []string
	maskedOtherReady := false
	todayCache := todayDatePairCache{
		recAt:     valClock,
		now:       otherClock,
		extraLoc:  extraLoc,
		fieldName: fieldName,
	}
	podDeploy := ""
	if skipLettersOnly {
		podDeploy = extractDifferingPodDeployment(val, diffLo, diffHi)
	}
	differs := func(sub string) bool {
		if skipLettersOnly && (isLettersOrHostSeparators(sub) || (podDeploy != "" && strings.Contains(podDeploy, sub))) {
			return false
		}
		if len(sub) > MaxJWTLen || !check(sub) || strings.Contains(otherVal, sub) {
			return false
		}
		if pairMatch != nil && pairMatch(sub) {
			return false
		}
		// Do not refuse on a known piece when the other side carries the same
		// piece after date masking (e.g. exports/orders-2026-12-24/<uuid>.csv),
		// or when a pure date sub-piece is today of its own clock on both sides.
		if maskedSub, cnt := maskEmbeddedDates(sub, time.Time{}, false, false); cnt > 0 && !isPureDateMask(maskedSub) {
			if !maskedOtherDelimReady {
				maskedOtherDelim, maskedOtherDelimCnt = maskEmbeddedDates(otherVal, time.Time{}, false, false)
				maskedOtherDelimReady = true
			}
			if maskedOtherDelimCnt > 0 && strings.Contains(maskedOtherDelim, maskedSub) {
				return false
			}
		}
		if maskedSub, cnt, subHours := maskEmbeddedDatesWithHours(sub, valClock, true, allowCompact); cnt > 0 {
			if isPureDateMask(maskedSub) {
				if len(subHours) > 0 {
					if !maskedOtherReady {
						maskedOther, maskedOtherCnt, maskedOtherHours = maskEmbeddedDatesWithHours(otherVal, otherClock, true, allowCompact)
						maskedOtherReady = true
					}
					for _, oh := range maskedOtherHours {
						if isCompactDateHourCurrentConsistent(subHours[0], oh, valClock, otherClock, extraLoc) {
							return false
						}
					}
				} else if todayCache.matchEmbedded(sub, otherVal) {
					return false
				}
			} else {
				if !maskedOtherReady {
					maskedOther, maskedOtherCnt, maskedOtherHours = maskEmbeddedDatesWithHours(otherVal, otherClock, true, allowCompact)
					maskedOtherReady = true
				}
				if maskedOtherCnt > 0 && maskedSubstringMatchesWithCurrentHours(maskedOther, maskedSub, subHours, maskedOtherHours, valClock, otherClock, extraLoc) {
					return false
				}
			}
		}
		return true
	}
	for a := 0; a < n; a++ {
		idx := delims[a]
		if idx >= 4 && (!noWhitespace || (noWSBeforeScanStart && wsSeg[a] == 0)) && overlapsDiff(0, idx) && differs(val[:idx]) {
			return true
		}
		if len(val)-(idx+1) >= 4 && (!noWhitespace || (wsSeg[a] == wsSeg[n-1] && noWSTail)) && overlapsDiff(idx+1, len(val)) && differs(val[idx+1:]) {
			return true
		}
		for b := a + 1; b < n; b++ {
			if noWhitespace && wsSeg[b] != wsSeg[a] {
				break
			}
			lo, hi := idx+1, delims[b]
			if hi-lo >= 4 && overlapsDiff(lo, hi) && differs(val[lo:hi]) {
				return true
			}
		}
	}
	return false
}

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
			if len(rv) >= 6 && (isKnownRec(opts, rv) || hasKnownDelimitedInner(rv, liveVal, 0, len(rv), time.Time{}, time.Time{}, nil, false, "", false, false, func(sub string) bool { return isKnownRec(opts, sub) }, nil)) {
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
			if len(lv) >= 6 && (isKnownLive(opts, lv) || hasKnownDelimitedInner(lv, recVal, 0, len(lv), time.Time{}, time.Time{}, nil, false, "", false, false, func(sub string) bool { return isKnownLive(opts, sub) }, nil)) {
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

// allowsHexIDByContext enforces Rule 3 on bare/wrapped 16..32-char hex IDs
// : plain hex without a name saying request/trace/span/nonce/token/
// idempotency/signature/session ID (or ObservedChanging) is exact.
func allowsHexIDByContext(opts Options) bool {
	if opts.ObservedChanging {
		return true
	}
	if opts.FieldName != "" && opts.IsObservedChanging != nil && opts.IsObservedChanging(opts.FieldName) {
		return true
	}
	if opts.FieldName == "" || isDeniedDigestFieldName(opts.FieldName) {
		return false
	}
	return IsOpaqueTokenFieldName(opts.FieldName) || IsCredentialFieldName(opts.FieldName)
}

// IsDeniedDigestFieldName reports whether fieldName denotes a deterministic
// content hash, checksum, commit, ETag, or financial-account identifier that
// must always stay exact.
func IsDeniedDigestFieldName(fieldName string) bool {
	return isDeniedDigestFieldName(fieldName)
}

// isDeniedDigestFieldName refuses content-hash, checksum, commit, ETag, and
// financial-account field names from ever matching dynamically.
func isDeniedDigestFieldName(fieldName string) bool {
	leaf := leafFieldName(fieldName)
	if leaf == "" {
		return false
	}
	low := strings.ToLower(leaf)
	// Explicit allow-listed webhook HMAC headers contain "sha256" in their name
	// ("x-hub-signature-256", "x-shopify-hmac-sha256") and are signatures, not
	// content hashes.
	if correlationHeaders[low] {
		return false
	}
	for _, w := range splitIdentifierWords(leaf) {
		switch w {
		case "md5", "sha", "sha1", "sha256", "sha384", "sha512",
			"hash", "checksum", "digest", "fingerprint", "etag",
			"commit", "blake2", "blake2b", "blake2s", "crc", "crc32",
			"iban", "swift", "bic":
			return true
		}
	}
	return false
}

// isStoredEntityTokenField reports whether words describe a stored customer/
// payment/card/device/pagination token rather than a per-run auth/nonce token
// .
func isStoredEntityTokenField(words []string) bool {
	for _, w := range words {
		switch w {
		case "payment", "card", "device", "customer", "bank", "source",
			"instrument", "wallet", "billing", "merchant",
			"order", "cart", "checkout", "booking", "invoice", "account",
			"subscription", "coupon", "promo", "referral",
			"push", "fcm", "apns",
			"page", "cursor", "continuation":
			return true
		}
	}
	return false
}

func isAuthParentPath(fieldName string) bool {
	s := strings.TrimSpace(fieldName)
	idx := strings.LastIndexAny(s, "./")
	if idx <= 0 {
		// Bare "state" (no parent path): allowed only with token shape.
		return true
	}
	parent := s[:idx]
	for _, w := range splitIdentifierWords(parent) {
		switch w {
		case "oauth", "oauth2", "auth", "oidc", "pkce", "sso", "login", "authorize", "authorization", "csrf":
			return true
		}
	}
	return false
}

func isCredentialScopeFieldName(fieldName string) bool {
	leaf := strings.ToLower(leafFieldName(fieldName))
	return leaf == "x-amz-credential" || leaf == "x-goog-credential" || leaf == "credential"
}

func isTokenOrSignatureHexFieldName(fieldName string) bool {
	if fieldName == "" || isDeniedDigestFieldName(fieldName) {
		return false
	}
	leaf := leafFieldName(fieldName)
	low := strings.ToLower(leaf)
	if low == "x-amz-signature" || low == "x-goog-signature" {
		return true
	}
	return IsOpaqueTokenFieldName(fieldName) || IsCredentialFieldName(fieldName)
}

// IsOpaqueTokenFieldName reports whether fieldName explicitly denotes a per-run
// opaque token/nonce/signature/auth-state/csrf/idempotency/correlation/session/
// jti/snowflake field, excluding digests/ETags, stored
// payment/card/device/customer/page tokens, and non-auth nested "state"
// fields such as "order.state".
func IsOpaqueTokenFieldName(fieldName string) bool {
	if isDeniedDigestFieldName(fieldName) {
		return false
	}
	leaf := leafFieldName(fieldName)
	if leaf == "" {
		return false
	}
	low := strings.ToLower(leaf)
	if correlationHeaders[low] || credentialHeaders[low] {
		return true
	}
	if low == "state" {
		return isAuthParentPath(fieldName)
	}
	switch low {
	case "token", "nonce", "signature", "sign", "sig", "csrf", "xsrf",
		"jti", "jwt", "hmac", "mac", "snowflake", "snowflake_id",
		"api_key", "apikey",
		"idempotency_key", "idempotency-key", "idempotencykey",
		"request_id", "request-id", "requestid", "req_id", "reqid",
		"trace_id", "trace-id", "traceid", "span_id", "span-id", "spanid",
		"correlation_id", "correlation-id", "correlationid",
		"session_id", "session-id", "sessionid", "sid",
		"oauth_state", "auth_state", "pkce_state",
		"code_verifier", "code_challenge",
		"x-goog-signature":
		return true
	}

	words := splitIdentifierWords(leaf)
	if len(words) == 0 {
		return false
	}
	last := words[len(words)-1]
	if last == "token" {
		return !isStoredEntityTokenField(words)
	}
	if last == "nonce" || last == "signature" || last == "jwt" || last == "hmac" || last == "jti" || last == "verifier" || last == "challenge" {
		return true
	}
	for i, w := range words {
		switch w {
		case "csrf", "xsrf", "idempotency", "snowflake":
			return true
		case "state":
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
// field (excluding stored payment/card/device/customer/page tokens ).
func IsCredentialFieldName(fieldName string) bool {
	if isDeniedDigestFieldName(fieldName) {
		return false
	}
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
	if last == "token" && isStoredEntityTokenField(words) {
		return false
	}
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
	if s == "" {
		return nil
	}
	simpleLower := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
			simpleLower = false
			break
		}
	}
	if simpleLower {
		return []string{s}
	}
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

// ── IBAN & deterministic UUID v3/v5 guards ───────────────────────

// ibanCountryLength maps every ISO 13616 IBAN country code to its exact
// required character length so random hex trace/span IDs (e.g. "bc48...") are
// never mistaken for IBANs while every real IBAN in the world is refused.
var ibanCountryLength = map[string]int{
	"AD": 24, "AE": 23, "AL": 28, "AT": 20, "AZ": 28, "BA": 20, "BE": 16,
	"BG": 22, "BH": 22, "BI": 27, "BR": 29, "BY": 28, "CH": 21, "CR": 22,
	"CY": 28, "CZ": 24, "DE": 22, "DJ": 27, "DK": 18, "DO": 28, "EE": 20,
	"EG": 29, "ES": 24, "FI": 18, "FK": 18, "FO": 18, "FR": 27, "GB": 22,
	"GE": 22, "GI": 23, "GL": 18, "GR": 27, "GT": 28, "HR": 21, "HU": 28,
	"IE": 22, "IL": 23, "IQ": 23, "IS": 26, "IT": 27, "JO": 30, "KW": 30,
	"KZ": 20, "LB": 28, "LC": 32, "LI": 21, "LT": 20, "LU": 20, "LV": 21,
	"LY": 25, "MC": 27, "MD": 24, "ME": 22, "MK": 19, "MN": 20, "MR": 27,
	"MT": 31, "MU": 30, "NI": 28, "NL": 18, "NO": 15, "OM": 23, "PK": 24,
	"PL": 28, "PS": 29, "PT": 25, "QA": 29, "RO": 24, "RS": 22, "RU": 33,
	"SA": 24, "SC": 31, "SD": 18, "SE": 24, "SI": 19, "SK": 24, "SM": 27,
	"SO": 23, "ST": 25, "SV": 28, "TL": 23, "TN": 24, "TR": 26, "UA": 29,
	"VA": 22, "VG": 24, "XK": 20,
}

// isValidIBAN checks ISO 13616 structure (valid country code + exact country
// length + 2 check digits + uniform/title-case BBAN) and ISO 7064 Mod-97-10
// check digits (mod 97 == 1).
func isValidIBAN(s string) bool {
	if len(s) < 15 || len(s) > 34 {
		return false
	}
	if !isASCIIAlpha(s[0]) || !isASCIIAlpha(s[1]) {
		return false
	}
	cc := [2]byte{toUpperASCII(s[0]), toUpperASCII(s[1])}
	if wantLen, ok := ibanCountryLength[string(cc[:])]; !ok || len(s) != wantLen {
		return false
	}
	if s[2] < '0' || s[2] > '9' || s[3] < '0' || s[3] > '9' {
		return false
	}
	var bbanUpper, bbanLower bool
	for i := 4; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z':
			bbanUpper = true
		case c >= 'a' && c <= 'z':
			bbanLower = true
		case c >= '0' && c <= '9':
		default:
			return false
		}
	}
	// Reject random mixed-case Base64URL/NanoID strings while still catching
	// uppercase, lowercase, and title-case-country IBANs (e.g. "De8937...").
	if bbanUpper && bbanLower {
		return false
	}
	c0Upper := s[0] >= 'A' && s[0] <= 'Z'
	c1Upper := s[1] >= 'A' && s[1] <= 'Z'
	if !c0Upper && c1Upper {
		return false
	}
	if c0Upper && !c1Upper && bbanUpper {
		return false
	}
	if !c0Upper && !c1Upper && bbanUpper {
		return false
	}
	if c0Upper && c1Upper && bbanLower {
		return false
	}
	rem := 0
	for k := 0; k < len(s); k++ {
		c := s[(k+4)%len(s)]
		if c >= '0' && c <= '9' {
			rem = (rem*10 + int(c-'0')) % 97
		} else {
			if c >= 'a' && c <= 'z' {
				c -= 'a' - 'A'
			}
			v := int(c-'A') + 10
			rem = (rem*100 + v) % 97
		}
	}
	return rem == 1
}

// isDeterministicUUIDNoDash reports whether s is a 32-hex dashless RFC 4122
// version 3 (MD5) or version 5 (SHA-1) UUID.
func isDeterministicUUIDNoDash(s string) bool {
	return deterministicUUIDNoDashVersion(s) != 0
}

func deterministicUUIDNoDashVersion(s string) byte {
	if len(s) != 32 {
		return 0
	}
	for i := 0; i < 32; i++ {
		if !isHexByte(s[i]) {
			return 0
		}
	}
	ver := toLowerASCII(s[12])
	variant := toLowerASCII(s[16])
	if (ver == '3' || ver == '5') && (variant == '8' || variant == '9' || variant == 'a' || variant == 'b') {
		return ver
	}
	return 0
}

func bothDeterministicUUIDNoDash(a, b string) bool {
	return deterministicUUIDNoDashVersion(a) != 0 && deterministicUUIDNoDashVersion(b) != 0
}

// isWordPhrase reports whether s is a human/enum/business phrase or
// word+digit entity ID separated by '_', '-', or '.' (e.g.
// "awaiting_payment_step2", "AWAITING_PAYMENT_STEP_1", "AWAITING_PAYMENT_2026",
// "ORDER_1001_CONFIRMED", "Order_Payment_Pending", "Order_Pending_V1",
// "role_admin_v1", "order-v12", "user_1001", "ORD-100042").
func isWordPhrase(s string) bool {
	if len(s) < 6 {
		return false
	}
	sepCount := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' || c == '-' || c == '.' {
			sepCount++
		} else if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	if sepCount < 1 {
		return false
	}
	parts := strings.FieldsFunc(s, func(r rune) bool { return r == '_' || r == '-' || r == '.' })
	if len(parts) < 2 || len(parts) > 8 {
		return false
	}
	wordParts := 0
	digitOrVerParts := 0
	for _, p := range parts {
		if len(p) == 0 {
			return false
		}
		if isAllDigits(p) {
			digitOrVerParts++
			continue
		}
		// Match uniform-case or TitleCase word + optional trailing digits,
		// or short version segment like "v1", "V12", "s2".
		letters := 0
		digits := 0
		allLower, allUpper := true, true
		titleCase := p[0] >= 'A' && p[0] <= 'Z'
		for j := 0; j < len(p); j++ {
			c := p[j]
			if c >= 'a' && c <= 'z' {
				if digits > 0 {
					return false
				}
				allUpper = false
				letters++
			} else if c >= 'A' && c <= 'Z' {
				if digits > 0 {
					return false
				}
				allLower = false
				if j > 0 {
					titleCase = false
				}
				letters++
			} else if c >= '0' && c <= '9' {
				digits++
			} else {
				return false
			}
		}
		if !allLower && !allUpper && !titleCase {
			return false
		}
		if letters == 1 && digits >= 1 && digits <= 3 && (p[0] == 'v' || p[0] == 'V' || p[0] == 's' || p[0] == 'S') {
			digitOrVerParts++
			continue
		}
		if letters < 2 {
			return false
		}
		if letters >= 3 {
			wordParts++
		}
	}
	return wordParts >= 2 || (wordParts >= 1 && digitOrVerParts >= 1)
}

// ── Structured ID matchers ────────────────────────────────────────

func matchBareStructuredID(recVal, liveVal string) (Kind, bool) {
	return matchBareStructuredIDInner(recVal, liveVal, true)
}

func matchBareStructuredIDWithOpts(recVal, liveVal string, opts Options) (Kind, bool) {
	return matchBareStructuredIDInner(recVal, liveVal, allowsHexIDByContext(opts))
}

func matchBareStructuredIDInner(recVal, liveVal string, allowHex bool) (Kind, bool) {
	if isValidIBAN(recVal) || isValidIBAN(liveVal) {
		return KindNone, false
	}
	if bothDeterministicUUIDNoDash(recVal, liveVal) || (!allowHex && (isDeterministicUUIDNoDash(recVal) || isDeterministicUUIDNoDash(liveVal))) {
		return KindNone, false
	}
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
	if allowHex && len(recVal) == len(liveVal) && isHexIDPairAllowed(recVal, liveVal) {
		if len(recVal) == 32 {
			// Hibernate uuid.hex shares IP + start-time + counter across
			// ~17 of 32 chars; require >= 6 differing hex digits instead of
			// prefix+suffix < half.
			if diffHexPositions(recVal, liveVal) >= 6 {
				return KindHexID, true
			}
			return KindNone, false
		}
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
// return false.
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
	ver := hex32[12]
	if ver != '1' && ver != '4' && ver != '6' && ver != '7' {
		return false
	}
	v := hex32[16]
	if v != '8' && v != '9' && v != 'a' && v != 'b' {
		return false
	}
	return hasHighHexEntropy(hex32, 2.4, 6, 14)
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
		return commonPrefixLen(recHex, liveHex)+commonSuffixLen(recHex, liveHex) < 20
	case '7':
		// First 12 hex chars are unix-ms timestamp (may be identical within 1ms).
		// Check independence on the 16-hex random tail (indices 16..32).
		recTail, liveTail := recHex[16:], liveHex[16:]
		return commonPrefixLen(recTail, liveTail)+commonSuffixLen(recTail, liveTail) < 12
	case '6':
		// RFC 9562 UUID v6 places the 12-hex MAC/node at indices 20..32
		// (constant on the same host). Judge on time + clock-seq (indices 0..20)
		// just like v1 ignores its constant node.
		recTC, liveTC := recHex[:20], liveHex[:20]
		return recTC != liveTC && commonPrefixLen(recTC, liveTC)+commonSuffixLen(recTC, liveTC) < 16
	case '1':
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
// (rejecting all-zero / low-entropy fixture ObjectIDs and valid IBANs).
func IsObjectID(s string) bool {
	if len(s) != 24 || !isMixedHex(s) || isValidIBAN(s) {
		return false
	}
	return hasHighHexEntropy([]byte(strings.ToLower(s)), 2.4, 6, 12)
}

// IsHexID reports whether s is a high-entropy hex identifier (span ID, 8-byte
// nonce, 128-bit trace ID) of length 16..32 containing BOTH digits and hex
// letters, excluding valid ISO 13616 IBANs and deterministic dashless
// UUID v3/v5. Note: MatchIDOrToken additionally gates KindHexID by
// field/header context.
func IsHexID(s string) bool {
	return isHexIDBase(s) && !isDeterministicUUIDNoDash(s)
}

func toUpperASCII(c byte) byte {
	if c >= 'a' && c <= 'z' {
		return c - ('a' - 'A')
	}
	return c
}

func isHexIDBase(s string) bool {
	if len(s) < MinHexIDLen || len(s) > MaxHexIDLen {
		return false
	}
	if !isMixedHex(s) || isValidIBAN(s) {
		return false
	}
	// Do not apply a high Shannon-entropy floor on 16-char OpenTelemetry span IDs
	// (~1% of genuine random 16-hex draws fall below 2.6 bits). Requiring mixed
	// hex (digits + a..f), >= 4 distinct nibbles, and <= len/2 zeros blocks
	// counting/fixture/all-zero strings while keeping random refusal ~0%.
	return hasEnoughHexDistinct(s, 4)
}

func isHexIDPairAllowed(a, b string) bool {
	if !isHexIDBase(a) || !isHexIDBase(b) {
		return false
	}
	return !bothDeterministicUUIDNoDash(a, b)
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

func hasEnoughHexDistinct(s string, minDistinct int) bool {
	var seen [256]bool
	distinct := 0
	zeros := 0
	for i := 0; i < len(s); i++ {
		c := toLowerASCII(s[i])
		if c == '0' {
			zeros++
		}
		if !seen[c] {
			seen[c] = true
			distinct++
		}
	}
	return distinct >= minDistinct && zeros <= len(s)/2
}

func diffHexPositions(a, b string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	diff := 0
	for i := 0; i < n; i++ {
		if toLowerASCII(a[i]) != toLowerASCII(b[i]) {
			diff++
		}
	}
	if len(a) != len(b) {
		if len(a) > len(b) {
			diff += len(a) - len(b)
		} else {
			diff += len(b) - len(a)
		}
	}
	return diff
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
		if len(low) > len(label)+1 && strings.HasPrefix(low, label) && isWrapperDelim(low[len(label)]) {
			delim := low[len(label)]
			if isNonB64URLDelim(delim) {
				return true
			}
			// For '-'/'_' delimiters, require the following segment to be hex
			// so "md5_d41d8cd98f..." is refused while a random Base64URL token
			// starting with "md5_a-XEMG..." is not falsely treated as a digest.
			rest := low[len(label)+1:]
			if idx := strings.IndexAny(rest, "-_/:."); idx >= 0 {
				rest = rest[:idx]
			}
			if isHexToken(rest, 8, 128) {
				return true
			}
		}
	}
	return false
}

// IsPrefixedStructuredID reports whether recVal and liveVal wrap a structured
// ID (UUID v1/v4/v6/v7, dashless UUID, ULID, ObjectID, KSUID, or 16..32-char
// HexID) with an identical static prefix, suffix, or both.
func IsPrefixedStructuredID(recVal, liveVal string) bool {
	_, _, _, ok := extractPrefixedStructuredID(recVal, liveVal)
	return ok
}

func extractPrefixedStructuredID(recVal, liveVal string) (recMid, liveMid string, kind Kind, ok bool) {
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return "", "", KindNone, false
	}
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
			if isVersionLike(rMid) || isVersionLike(lMid) || isHexDigestLen(rMid) || isHexDigestLen(lMid) || isAnyUUIDSyntax(rMid) || isAnyUUIDSyntax(lMid) || isNonRandomWordOrBusinessValue(rMid) || isNonRandomWordOrBusinessValue(lMid) {
				continue
			}
			// Never treat a prefixed Base64-JSON or Base64-text payload (e.g.
			// tok_eyJ1c2VyIjoiYWxpY2UifQ) as a generic wrapped opaque token.
			if dec, ok := tryDecodeBase64Segment(rMid); ok && (isJSONPayload(dec) || isPrintableASCIIText(dec) || (len(dec) >= 8 && isPrintableUTF8Text(dec))) {
				return "", "", false
			}
			if dec, ok := tryDecodeBase64Segment(lMid); ok && (isJSONPayload(dec) || isPrintableASCIIText(dec) || (len(dec) >= 8 && isPrintableUTF8Text(dec))) {
				return "", "", false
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
	classes := 0
	if hasLower {
		classes++
	}
	if hasUpper {
		classes++
	}
	if hasDigit {
		classes++
	}
	return classes >= 2 && shannonEntropy(s) >= 2.8
}

func isRejectedDigestOrUUIDSegment(sub string) bool {
	return isAnyUUIDSyntax(sub) || isDeterministicUUIDNoDash(sub) || isHexDigestLen(sub) || isValidIBAN(sub)
}

func isNonB64URLDelim(c byte) bool {
	return c == '/' || c == ':' || c == '.'
}

func containsDeniedDigestLabel(s string) bool {
	// Split on wrapper delimiters and check whether a denied digest label
	// (md5, sha256, commit, digest, git, etc.) appears either alongside a
	// non-Base64URL delimiter (':', '/', '.') OR adjacent to a >=8-char hex
	// token (so "foo_md5_a8ef25c7e312" is refused while random Base64URL bytes
	// containing "_gIt_" by chance are never falsely refused).
	hasNonB64Delim := strings.ContainsAny(s, ":/ .")
	tokens := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return r < 128 && (isWrapperDelim(byte(r)) || r == ' ')
	})
	if len(tokens) < 2 {
		return false
	}
	for i, tok := range tokens {
		for _, label := range deniedDigestLabels {
			if tok != label {
				continue
			}
			if hasNonB64Delim {
				return true
			}
			if (i+1 < len(tokens) && isHexToken(tokens[i+1], 8, 128)) ||
				(i > 0 && isHexToken(tokens[i-1], 8, 128)) {
				return true
			}
		}
	}
	return false
}

func isAnyStructuredOrDigest(s string) bool {
	if isBareStructuredID(s) || isRejectedDigestOrUUIDSegment(s) || hasLeadingDeniedDigestPrefix(s) {
		return true
	}
	if len(s) > MaxOpaqueTokenLen {
		return false
	}
	if containsDeniedDigestLabel(s) {
		return true
	}
	// Pure standard Base64 signatures (no '_', '-', ':', '.') containing '/'
	// can occasionally have a 27-char random slice before '/' that matches
	// IsKSUID; never reject verified binary Base64 bytes on '/' slices.
	if _, hasStd, ok := isStrictStdBase64BinaryCandidate(s); ok && hasStd {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isWrapperDelim(s[i]) {
			continue
		}
		nonB64 := isNonB64URLDelim(s[i])
		checkSeg := func(sub string) bool {
			sub = strings.TrimRight(sub, "=")
			if sub == "" {
				return false
			}
			if isRejectedDigestOrUUIDSegment(sub) {
				return true
			}
			// Only reject wrapped ObjectID/ULID/KSUID/UUID on path/colon/dot
			// boundaries or short prefix_<objectid> (never arbitrary '-'/'_'
			// slices inside random 32B/64B Base64URL or NanoID tokens).
			if nonB64 {
				return isBareStructuredID(sub)
			}
			return IsObjectID(sub) && i <= 12
		}
		if i > 0 && i <= 128 && checkSeg(s[:i]) {
			return true
		}
		if i+1 < len(s) && len(s)-(i+1) <= 128 && checkSeg(s[i+1:]) {
			return true
		}
		limit := i + 1 + 129
		if limit > len(s) {
			limit = len(s)
		}
		for j := i + 1; j < limit; j++ {
			if isWrapperDelim(s[j]) && j > i+1 {
				sub := s[i+1 : j]
				if isRejectedDigestOrUUIDSegment(sub) || ((nonB64 || isNonB64URLDelim(s[j])) && isBareStructuredID(sub)) {
					return true
				}
			}
		}
	}
	return false
}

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

// ── Opaque tokens, Base64 / Base64URL, JWTs, Snowflakes ────

// IsHighEntropyOpaqueToken reports whether s satisfies the strict generic
// opaque token predicate: length in [20, 256], digits AND letters (never
// pure-letter CamelCase words like OrderPaymentCancelled), not a git SHA or
// hex digest, not a SemVer/version string, not a word phrase, and Shannon
// entropy >= 3.5 bits/char.
func IsHighEntropyOpaqueToken(s string) bool {
	if len(s) < MinOpaqueTokenLen || len(s) > MaxOpaqueTokenLen {
		return false
	}
	if isHexDigestLen(s) || isVersionLike(s) || isWordPhrase(s) {
		return false
	}
	var hasLower, hasUpper, hasDigit bool
	var dotCount int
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
		case c == '.':
			dotCount++
		default:
			return false
		}
	}
	if !hasDigit || (!hasLower && !hasUpper) {
		return false
	}
	if dotCount >= 3 {
		return false
	}
	return shannonEntropy(s) >= MinOpaqueTokenEntropy
}

// isNamedRandomOpaqueToken accepts NanoID (21 chars of [A-Za-z0-9_-]) and
// random opaque tokens inside Rule-3 named token/nonce/id fields without
// randomly refusing tokens that drew >= 3 '-'/'_' or zero digits, while
// still refusing pure-lowercase/pure-uppercase words, word phrases,
// versions, and hex digests.
func isNamedRandomOpaqueToken(s string) bool {
	if len(s) < MinOpaqueTokenLen || len(s) > MaxOpaqueTokenLen {
		return false
	}
	if isHexDigestLen(s) || isVersionLike(s) || isWordPhrase(s) {
		return false
	}
	var hasLower, hasUpper, hasDigit bool
	var dotCount int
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
		case c == '.':
			dotCount++
		default:
			return false
		}
	}
	if dotCount >= 3 {
		return false
	}
	// Require at least 2 character classes (upper+lower, upper+digit, or
	// lower+digit) so pure-lowercase/pure-uppercase words stay refused while
	// random NanoIDs (21 chars of 64-char alphabet) have 0% random refusal.
	classes := 0
	if hasLower {
		classes++
	}
	if hasUpper {
		classes++
	}
	if hasDigit {
		classes++
	}
	if classes < 2 {
		return false
	}
	// Reject PascalCase/camelCase English words (with or without trailing digits)
	// and delimited word phrases while never rejecting genuine random NanoIDs
	// or Base64URL tokens (Point 27 / T1).
	if isNonRandomWordOrBusinessValue(s) || isStructuredAlphaOrEdgeDigits(s) {
		return false
	}
	return shannonEntropy(s) >= 2.5
}

func isWordVowel(c byte) bool {
	switch c {
	case 'a', 'e', 'i', 'o', 'u', 'y', 'A', 'E', 'I', 'O', 'U', 'Y':
		return true
	}
	return false
}

func isShortConnectorOrTechWord(low string) bool {
	switch low {
	case "id", "is", "to", "by", "no", "ok", "in", "on", "of", "at", "or", "as",
		"up", "go", "do", "my", "me", "us", "we", "it", "he", "be", "db", "ip",
		"os", "vm", "io", "ui", "ux", "qa", "ci", "cd", "pr", "mr", "pk", "fk",
		"tx", "tz", "pg", "ql", "v1", "v2", "v3", "v4", "v5", "s3",
		"jwt", "http", "https", "html", "rpc", "grpc", "sql", "ssl", "tls", "mtls", "dns",
		"xml", "json", "csv", "css", "pdf", "ssh", "sso", "mfa", "otp", "url", "uri", "cdn",
		"sdk", "cli", "api", "aws", "gcp", "kms", "sts", "iam", "arn", "sqs",
		"sns", "ecs", "eks", "rds", "vpc", "acl", "ttl", "qps", "rps", "cpu",
		"ram", "k8s", "csrf", "xsrf", "hmac", "sha", "md5", "oauth", "oidc",
		"saml", "ldap", "ntlm", "smtp", "sftp", "ftps", "imap", "mqtt", "amqp",
		"snmp", "bgp", "dhcp", "hsm", "pki", "crm", "erp", "rbac", "abac",
		"gdpr", "pii", "iban", "sepa", "ach", "sku", "pan", "cvv", "pin",
		"sms", "mms", "usd", "eur", "gbp", "jpy", "inr", "aud", "cad", "chf", "cny",
		"utc", "gmt", "pst", "est", "ist", "cet":
		return true
	}
	return false
}

func isValidCamelSegment(seg string, isFirst bool) bool {
	if len(seg) == 0 {
		return false
	}
	// Strip at most 4 trailing digits (e.g. "V2", "OAuth2", "Key2", "Order2026").
	letterEnd := len(seg)
	for letterEnd > 0 && seg[letterEnd-1] >= '0' && seg[letterEnd-1] <= '9' {
		letterEnd--
	}
	if len(seg)-letterEnd > 4 || letterEnd == 0 {
		return false
	}
	letters := seg[:letterEnd]
	// Reject internal digits inside the letter stem.
	for i := 0; i < len(letters); i++ {
		c := letters[i]
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') {
			return false
		}
	}
	low := strings.ToLower(seg)
	lowLetters := strings.ToLower(letters)
	if isShortConnectorOrTechWord(low) || isShortConnectorOrTechWord(lowLetters) {
		return true
	}
	if len(letters) < 3 {
		return false
	}
	// Non-acronym segments must be strictly TitleCase (Upper followed by all
	// lower) or, for segment 0 only, all lowercase (camelCase). This prevents
	// random ALL-UPPERCASE chunks in Base64/NanoID tokens ("VUCE", "SIQ",
	// "EAN", "KCUOR2") from being misclassified as words.
	firstUpper := letters[0] >= 'A' && letters[0] <= 'Z'
	if !firstUpper && !isFirst {
		return false
	}
	for i := 1; i < len(letters); i++ {
		if letters[i] < 'a' || letters[i] > 'z' {
			return false
		}
	}
	hasVowel := false
	consRun := 0
	for i := 0; i < len(lowLetters); i++ {
		if isWordVowel(lowLetters[i]) {
			hasVowel = true
			consRun = 0
		} else {
			consRun++
			if consRun > 4 {
				// Allow 5-consonant English clusters only for real "-ngth-"/"-ghts"
				// words (e.g. "Strengths", "Lengths"), never random gibberish.
				if consRun > 5 || (!strings.Contains(lowLetters, "ngth") && !strings.Contains(lowLetters, "ghts")) {
					return false
				}
			}
		}
	}
	return hasVowel
}

func isPascalOrCamelWord(s string) bool {
	if len(s) < 5 || strings.ContainsAny(s, "-_./+=") {
		return false
	}
	// Real CamelCase / PascalCase identifiers always start with an ASCII letter.
	if (s[0] < 'A' || s[0] > 'Z') && (s[0] < 'a' || s[0] > 'z') {
		return false
	}
	// Split into CamelCase/PascalCase segments: a new segment begins at an
	// uppercase letter when preceded by a lowercase letter or digit (or before
	// an acronym-to-word boundary such as "OAuth2" -> "OAuth2" + "Access", or
	// "HTTPStatus" -> "HTTP" + "Status").
	var segs []string
	start := 0
	for i := 1; i < len(s); i++ {
		c := s[i]
		prev := s[i-1]
		isUpper := c >= 'A' && c <= 'Z'
		prevLower := prev >= 'a' && prev <= 'z'
		prevDigit := prev >= '0' && prev <= '9'
		prevUpper := prev >= 'A' && prev <= 'Z'
		nextLower := i+1 < len(s) && s[i+1] >= 'a' && s[i+1] <= 'z'
		// Split on lower->Upper, digit->Upper, or Upper->Upper+lower (except "OAuth").
		if isUpper && (prevLower || prevDigit || (prevUpper && nextLower && (i != 1 || prev != 'O' || c != 'A'))) {
			segs = append(segs, s[start:i])
			start = i
		}
	}
	segs = append(segs, s[start:])
	if len(segs) < 2 || len(segs) > 8 {
		return false
	}
	// Every segment must be a valid word/acronym/connector, at most 2 segments
	// may carry trailing digits, and at least one segment must be a multi-letter
	// word with a vowel (not just acronyms). At most one unlisted 3-4 letter
	// acronym segment (ALL-CAPS e.g. "SGD"/"TCP" or TitleCase e.g. "Rdp"/"Vnc")
	// is allowed structurally when accompanied by real multi-letter vowel words
	// totaling >= 11 chars with at least one >= 7-char word and no >3-consonant
	// gibberish in any other segment.
	hasSubstantiveWord := false
	vowelWordChars := 0
	maxVowelWordLen := 0
	hasHeavyConsCluster := false
	acronymSegs := 0
	digitSegs := 0
	for idx, seg := range segs {
		if seg[len(seg)-1] >= '0' && seg[len(seg)-1] <= '9' {
			digitSegs++
			if digitSegs > 2 {
				return false
			}
		}
		if isValidCamelSegment(seg, idx == 0) {
			wordLen, maxCons, hasV := camelSegmentWordStats(seg)
			if hasV && wordLen >= 3 {
				vowelWordChars += wordLen
				if wordLen > maxVowelWordLen {
					maxVowelWordLen = wordLen
				}
				if wordLen >= 4 {
					hasSubstantiveWord = true
				}
			}
			if maxCons > 3 {
				hasHeavyConsCluster = true
			}
			continue
		}
		if isStructuralCamelAcronym(seg) && acronymSegs == 0 {
			acronymSegs++
			continue
		}
		return false
	}
	if acronymSegs > 0 && (hasHeavyConsCluster || vowelWordChars < 11 || maxVowelWordLen < 7) {
		return false
	}
	return hasSubstantiveWord
}

func isStructuralCamelAcronym(seg string) bool {
	if len(seg) < 3 || len(seg) > 4 {
		return false
	}
	if seg[0] < 'A' || seg[0] > 'Z' {
		return false
	}
	allUpper := true
	allLowerTail := true
	for i := 1; i < len(seg); i++ {
		if seg[i] < 'A' || seg[i] > 'Z' {
			allUpper = false
		}
		if seg[i] < 'a' || seg[i] > 'z' {
			allLowerTail = false
		}
	}
	return allUpper || allLowerTail
}

func camelSegmentWordStats(seg string) (letterLen, maxCons int, hasVowel bool) {
	end := len(seg)
	for end > 0 && seg[end-1] >= '0' && seg[end-1] <= '9' {
		end--
	}
	letters := seg[:end]
	curCons := 0
	for i := 0; i < len(letters); i++ {
		c := toLowerASCII(letters[i])
		if isWordVowel(c) {
			hasVowel = true
			curCons = 0
		} else {
			curCons++
			if curCons > maxCons {
				maxCons = curCons
			}
		}
	}
	return len(letters), maxCons, hasVowel
}

// IsBase64Token reports whether s is a standard or URL-safe Base64 token
// (containing '+', '/', or '=') decoding to >= 16 non-text random bytes (// printable UTF-8 text and JSON payloads return false).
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
	if isJSONPayload(decoded) || isPrintableUTF8Text(decoded) {
		return false
	}
	return hasDistinctBytes(decoded, 4) && shannonEntropy(string(decoded)) >= 3.0
}

// matchBase64OrURLTokenRaw evaluates standard Base64 AND unpadded Base64URL pairs
// inside Rule-3 named token fields:
// - If EITHER decodes to JSON: compare both JSON objects like JWT claims
// (refusing differing user/role/tenant/last_id, accepting identical
// non-volatile claims).
// - If EITHER decodes to readable printable UTF-8 text: REFUSE.
// - If BOTH decode to >= 15 non-text random bytes: ACCEPT as KindBase64Token
// with zero entropy-driven random refusals on 16B/32B/64B Base64URL.
func matchBase64OrURLTokenRaw(recVal, liveVal string, opts Options, rotated bool) (Kind, bool, bool) {
	// Percent-unescape (e.g. Express "s%3A..." or RFC 6265 "%3D"-padded Base64)
	// before word/Base64/JSON classification.
	recVal = unescapeIfPercentEncoded(recVal)
	liveVal = unescapeIfPercentEncoded(liveVal)
	// Never treat word phrases, PascalCase/CamelCase words, or word+digit
	// entity IDs (e.g. CustomerOrderPending, AWAITING_PAYMENT_STEP2,
	// Order_Payment_Pending, AwaitingPaymentStep1) as random Base64URL bytes.
	if isNonRandomWordOrBusinessValue(recVal) || isNonRandomWordOrBusinessValue(liveVal) {
		return KindNone, true, false
	}
	// Guard 2-part / multi-part signed dot-delimited, Rails "--"-delimited,
	// Express "s:<payload>.<sig>", or short-prefix "tok_<base64_json>" payloads
	// so differing JSON claims or readable text never slip past JWT/Base64
	// checks into generic opaque token matching.
	if handled, ok := matchDotSegmentedBase64(recVal, liveVal, opts, rotated); handled {
		if ok {
			return KindBase64Token, true, true
		}
		return KindNone, true, false
	}
	if handled, ok := matchPrefixedBase64JSONOrText(recVal, liveVal, opts, rotated); handled {
		if ok {
			return KindBase64Token, true, true
		}
		return KindNone, true, false
	}
	// Guard short Base64 strings (len 8..15) that decode to JSON or readable
	// ASCII words (e.g. "YWRtaW4=" = "admin" vs "dmlld2Vy" = "viewer", or
	// "eyJ1IjoiYSJ9" = {"u":"a"} vs "eyJ1IjoiYiJ9" = {"u":"b"}).
	if handled, ok := matchShortBase64JSONOrText(recVal, liveVal, opts, rotated); handled {
		if ok {
			return KindBase64Token, true, true
		}
		return KindNone, true, false
	}
	if looksLikeSlashPathPair(recVal, liveVal) {
		return KindNone, false, false
	}
	rDec, rStd, rOk := tryDecodeBase64Candidate(recVal)
	lDec, lStd, lOk := tryDecodeBase64Candidate(liveVal)
	if !rOk && !lOk {
		return KindNone, false, false
	}
	// If EITHER side decodes to JSON, handle strictly as Base64-JSON and
	// NEVER fall through to generic opaque token matching!
	if (rOk && isJSONPayload(rDec)) || (lOk && isJSONPayload(lDec)) {
		if !rOk || !lOk || !isJSONPayload(rDec) || !isJSONPayload(lDec) {
			return KindNone, true, false
		}
		if matchDecodedJSONBytes(rDec, lDec, opts, rotated) {
			return KindBase64Token, true, true
		}
		return KindNone, true, false
	}
	// If EITHER side decodes to readable UTF-8 text (e.g. "user=alice" or
	// "role:admin"), refuse and NEVER fall through to opaque token!
	if (rOk && len(rDec) >= 8 && isPrintableUTF8Text(rDec)) || (lOk && len(lDec) >= 8 && isPrintableUTF8Text(lDec)) {
		return KindNone, true, false
	}
	// Both decoded to >= 15 non-text random bytes (standard Base64 or unpadded
	// Base64URL): accept cleanly with 0% random refusal!
	if rOk && lOk && len(rDec) >= 15 && len(lDec) >= 15 {
		if (strings.ContainsRune(recVal, '+') && !hasRandomBase64SlashTransitions(recVal)) ||
			(strings.ContainsRune(liveVal, '+') && !hasRandomBase64SlashTransitions(liveVal)) {
			return KindNone, true, false
		}
		// Require mixed case or digits/symbols on unpadded URL-safe strings so
		// pure-lowercase English words never decode as "random bytes".
		if (!rStd && !hasMixedTokenCharset(recVal)) || (!lStd && !hasMixedTokenCharset(liveVal)) {
			return KindNone, false, false
		}
		if !hasDistinctBytes(rDec, 4) || !hasDistinctBytes(lDec, 4) {
			return KindNone, true, false
		}
		if !tokensPairwiseIndependent(recVal, liveVal) {
			if !rStd && !lStd {
				// Let prefixed/wrapped tokens (e.g. tok_rot_<rand>) fall through to
				// extractWrappedOpaqueToken when no standard Base64 markers are present.
				return KindNone, false, false
			}
			return KindNone, true, false
		}
		if !rotated && hasKnownWrappedSegment(opts, recVal, liveVal) {
			return KindNone, true, false
		}
		if rStd || lStd {
			return KindBase64Token, true, true
		}
		return KindOpaqueToken, true, true
	}
	// If either had explicit standard Base64 markers (+, /, =), don't fall
	// through to opaque token.
	if rStd || lStd {
		return KindNone, true, false
	}
	return KindNone, false, false
}

// isPlainSlashPathWordSeg reports whether seg looks like a plain human path
// segment (lowercase word, TitleCase word, short version tag vN, or digits).
func isPlainSlashPathWordSeg(seg string, minAlphaLen int) bool {
	if seg == "" {
		return false
	}
	if isAllDigits(seg) {
		return true
	}
	// Short version tag such as v1, v2, v10.
	if len(seg) >= 2 && len(seg) <= 4 && (seg[0] == 'v' || seg[0] == 'V') && isAllDigits(seg[1:]) {
		return true
	}
	if len(seg) < minAlphaLen {
		return false
	}
	// Pure lowercase ASCII word (e.g. users, alice, bobby, admin, guest) or
	// TitleCase word (e.g. Users, Alice, Admin).
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if i == 0 {
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
				continue
			}
			return false
		}
		if c < 'a' || c > 'z' {
			return false
		}
	}
	return true
}

// isPlainAlphaPathWord reports whether seg is a plain lowercase or TitleCase
// alphabetic word of at least minLen characters (never digits).
func isPlainAlphaPathWord(seg string, minLen int) bool {
	if len(seg) < minLen {
		return false
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if i == 0 {
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
				continue
			}
			return false
		}
		if c < 'a' || c > 'z' {
			return false
		}
	}
	return true
}

// isAllUpperAlpha reports whether seg is a pure uppercase ASCII word of at
// least minLen characters, excluding long repeated-letter sequences such as
// zero-padded Base64 ("AAAAAAAAAAAA") while still matching short codes ("AAA").
func isAllUpperAlpha(seg string, minLen int) bool {
	if len(seg) < minLen {
		return false
	}
	first := seg[0]
	distinct := false
	for i := 0; i < len(seg); i++ {
		if seg[i] < 'A' || seg[i] > 'Z' {
			return false
		}
		if seg[i] != first {
			distinct = true
		}
	}
	return len(seg) <= 4 || distinct
}

// isShortAlphaDigitTag reports whether seg is a prefix tag of 1-2 ASCII
// letters followed by digits (e.g. "v1", "v2", "u1", "u10000", "id20000").
func isShortAlphaDigitTag(seg string) bool {
	if len(seg) < 2 || len(seg) > 16 {
		return false
	}
	letters := 0
	for letters < len(seg) && ((seg[letters] >= 'a' && seg[letters] <= 'z') || (seg[letters] >= 'A' && seg[letters] <= 'Z')) {
		letters++
	}
	digits := len(seg) - letters
	if letters < 1 || letters > 2 || digits < 1 {
		return false
	}
	return isAllDigits(seg[letters:])
}

// isHumanWordWithSuffix reports whether seg is a CamelCase/PascalCase word or
// a plain word with a human suffix such as a single uppercase variant letter
// ("TenantA", "RegionB", "UserX") or trailing digits ("user1", "order12",
// "org10000", "OrderV20"), excluding degenerate repeated-letter prefixes such
// as zero-padded Base64 ("AAAAAAAAAAAA1234567").
func isHumanWordWithSuffix(seg string) bool {
	if len(seg) < 3 || strings.ContainsAny(seg, "-_./+=") {
		return false
	}
	// "<PlainWord><SingleUpper>" (e.g. "TenantA", "RegionB", "UserX", "teamX").
	last := seg[len(seg)-1]
	if last >= 'A' && last <= 'Z' && isPlainAlphaPathWord(seg[:len(seg)-1], 3) {
		return true
	}
	end := len(seg)
	trailingDigits := 0
	for end > 0 && seg[end-1] >= '0' && seg[end-1] <= '9' {
		end--
		trailingDigits++
	}
	if end < 3 {
		return false
	}
	stem := seg[:end]
	if trailingDigits == 0 {
		return isPascalOrCamelWord(stem)
	}
	if isPlainAlphaPathWord(stem, 3) || isAllUpperAlpha(stem, 3) || isPascalOrCamelWord(stem) {
		return true
	}
	if len(stem) >= 4 && (stem[len(stem)-1] == 'V' || stem[len(stem)-1] == 'v') {
		base := stem[:len(stem)-1]
		return isPlainAlphaPathWord(base, 3) || isAllUpperAlpha(base, 3) || isPascalOrCamelWord(base)
	}
	return false
}

// isHumanPathSeg reports whether seg looks like a human path segment (plain
// word, ALL-CAPS label, digits, short alpha+digit tag, word phrase, or
// CamelCase/word+suffix identifier) rather than a random Base64 slice.
func isHumanPathSeg(seg string) bool {
	if seg == "" {
		return false
	}
	return isAllDigits(seg) ||
		isShortAlphaDigitTag(seg) ||
		isPlainAlphaPathWord(seg, 2) ||
		isAllUpperAlpha(seg, 2) ||
		isWordPhrase(seg) ||
		isHumanWordWithSuffix(seg)
}

// slashOnlyHasHumanPathPrefix reports whether a slash-only string (no '+', no
// '=') looks like a slash-delimited path containing human word segments
// (e.g. "users/alice/<token>", "/v1/admin/<token>", "billing/invoices/<tok>").
func slashOnlyHasHumanPathPrefix(s string) bool {
	if !strings.Contains(s, "/") || strings.ContainsAny(s, "+=") {
		return false
	}
	segs := strings.Split(s, "/")
	humanSegs := 0
	for i := 0; i < len(segs)-1; i++ {
		seg := segs[i]
		if seg == "" {
			continue
		}
		if isPlainAlphaPathWord(seg, 4) || isAllUpperAlpha(seg, 4) || isWordPhrase(seg) || isPascalOrCamelWordWithTrailingDigits(seg) {
			return true
		}
		if isPlainSlashPathWordSeg(seg, 2) || isAllUpperAlpha(seg, 2) || isShortAlphaDigitTag(seg) {
			humanSegs++
			if humanSegs >= 2 {
				return true
			}
		}
	}
	return false
}

// hasASCIIVowel reports whether s contains an ASCII vowel (a, e, i, o, u, y).
func hasASCIIVowel(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case 'a', 'e', 'i', 'o', 'u', 'y', 'A', 'E', 'I', 'O', 'U', 'Y':
			return true
		}
	}
	return false
}

// hasLeadingHumanPathPrefix reports whether s (after trimming leading '/')
// starts with at least two consecutive human path segments before a trailing
// segment, where at least one of those leading segments is a >=3-letter plain
// alphabetic word containing an ASCII vowel (e.g. "users/alice/<sig>").
func hasLeadingHumanPathPrefix(s string) bool {
	trimmed := strings.TrimLeft(s, "/")
	if !strings.Contains(trimmed, "/") {
		return false
	}
	segs := strings.Split(trimmed, "/")
	if len(segs) < 3 {
		return false
	}
	s0, s1 := segs[0], segs[1]
	if !isHumanPathSeg(s0) || !isHumanPathSeg(s1) {
		return false
	}
	isVowelWord := func(seg string) bool {
		return (isPlainAlphaPathWord(seg, 3) || isAllUpperAlpha(seg, 3)) && hasASCIIVowel(seg)
	}
	return isVowelWord(s0) || isVowelWord(s1)
}

// looksLikeSlashPathPair reports whether two slash-bearing strings behave like
// slash-delimited paths (a multi-segment human path prefix on either side,
// paired human path segments at a shared prefix or trailing index after
// trimming leading '/' and trailing '=', or slash-only paths with human word
// prefixes) that must be compared segment-by-segment rather than treated as
// one Base64 token.
func looksLikeSlashPathPair(uRec, uLive string) bool {
	if hasLeadingHumanPathPrefix(uRec) || hasLeadingHumanPathPrefix(uLive) {
		return true
	}
	rTrim := strings.TrimLeft(uRec, "/")
	lTrim := strings.TrimLeft(uLive, "/")
	if !strings.Contains(rTrim, "/") || !strings.Contains(lTrim, "/") {
		return false
	}
	rSegs := strings.Split(rTrim, "/")
	lSegs := strings.Split(lTrim, "/")
	minPrefix := len(rSegs) - 1
	if len(lSegs)-1 < minPrefix {
		minPrefix = len(lSegs) - 1
	}
	for i := 0; i < minPrefix; i++ {
		rs, ls := rSegs[i], lSegs[i]
		if rs == "" || ls == "" {
			continue
		}
		if isHumanPathSeg(rs) && isHumanPathSeg(ls) {
			return true
		}
	}
	// Check trailing segment regardless of slash count (e.g. "<sig>/users=" vs
	// "<sig>/items=", even when the signatures have different slash counts).
	// Require a >=3-letter vowel-bearing word or word phrase so short random
	// Base64 tail chunks (e.g. ".../XY=" vs ".../12=") never falsely collide.
	rLast := strings.TrimRight(rSegs[len(rSegs)-1], "=")
	lLast := strings.TrimRight(lSegs[len(lSegs)-1], "=")
	isTrailingHumanWord := func(seg string) bool {
		if seg == "" {
			return false
		}
		if isWordPhrase(seg) {
			return true
		}
		return (isPlainAlphaPathWord(seg, 3) || isAllUpperAlpha(seg, 3) || isHumanWordWithSuffix(seg)) && hasASCIIVowel(seg)
	}
	if isTrailingHumanWord(rLast) && isTrailingHumanWord(lLast) {
		return true
	}
	// Even with unequal slash counts, if both sides are slash-only (no '+', no '=')
	// and both have human path word prefixes, treat as paths, not Base64 tokens.
	if !strings.ContainsAny(uRec, "+=") && !strings.ContainsAny(uLive, "+=") {
		if slashOnlyHasHumanPathPrefix(uRec) && slashOnlyHasHumanPathPrefix(uLive) {
			return true
		}
	}
	return false
}

// hasRandomBase64SlashTransitions reports whether s has the rapid mixed-class
// character transitions of random Base64 bytes rather than human slash paths,
// plus-joined words, or PascalCase/word+digit identifiers (e.g.
// "/v1/TenantA/orders12", "alice+Bob+Carol/item", "UserA+UserB/orders/1").
func hasRandomBase64SlashTransitions(s string) bool {
	return hasRandomBase64SlashTransitionsWithPad(s, strings.HasSuffix(s, "="))
}

func hasRandomBase64SlashTransitionsWithPad(s string, hasPad bool) bool {
	payload := strings.TrimRight(s, "=")
	totalTrans := 0
	hasRandomSeg := false
	nonHumanMixedSegs := 0
	charClass := func(c byte) int {
		switch {
		case c >= 'A' && c <= 'Z':
			return 1
		case c >= 'a' && c <= 'z':
			return 2
		case c >= '0' && c <= '9':
			return 3
		default:
			return 0
		}
	}
	for start := 0; start <= len(payload); {
		end := start
		for end < len(payload) && payload[end] != '/' && payload[end] != '+' {
			end++
		}
		seg := payload[start:end]
		if len(seg) > 0 {
			segTrans := 0
			upperToUpper := 0
			hasUpper := false
			hasLower := false
			hasDigit := false
			prev := 0
			for j := 0; j < len(seg); j++ {
				cls := charClass(seg[j])
				if cls == 1 {
					hasUpper = true
					if prev == 1 {
						upperToUpper++
					}
				} else if cls == 2 {
					hasLower = true
				} else if cls == 3 {
					hasDigit = true
				}
				if prev != 0 && cls != prev {
					segTrans++
				}
				prev = cls
			}
			totalTrans += segTrans
			humanLike := isAllDigits(seg) || isPlainAlphaPathWord(seg, 1) ||
				isAllUpperAlpha(seg, 2) ||
				isWordPhrase(seg) || isPascalOrCamelWordWithTrailingDigits(seg) ||
				(upperToUpper == 0 && segTrans <= 3 && (!hasUpper || !hasLower || !hasDigit))
			if !humanLike {
				if segTrans >= 6 ||
					(segTrans >= 4 && (upperToUpper > 0 || (hasUpper && hasLower && hasDigit))) ||
					(hasPad && ((upperToUpper > 0 && (hasLower || hasDigit)) || segTrans >= 3)) {
					hasRandomSeg = true
				}
				if segTrans >= 3 && hasUpper && (hasLower || hasDigit) {
					nonHumanMixedSegs++
				}
			}
		}
		if end == len(payload) {
			break
		}
		start = end + 1
	}
	if totalTrans < 5 {
		return false
	}
	return hasRandomSeg || (totalTrans >= 7 && nonHumanMixedSegs >= 2)
}

// isStrictStdBase64BinaryCandidate checks whether s is a strictly canonical
// standard Base64 value (alphabet [A-Za-z0-9+/] with optional trailing '=' or
// '==', no '-'/'_' URL-safe chars) with mixed upper+lower case, random
// transition density (rejecting human slash paths and plus-joined word
// expressions), and strict decoding to >= 15 non-JSON, non-printable-UTF8
// random bytes. hasStdMarker reports whether s contains '+', '/', or '='.
func isStrictStdBase64BinaryCandidate(s string) (dec []byte, hasStdMarker bool, ok bool) {
	return isStrictStdBase64BinaryCandidateWithPad(s, strings.HasSuffix(s, "="))
}

func isStrictStdBase64BinaryCandidateWithPad(s string, treatPadded bool) (dec []byte, hasStdMarker bool, ok bool) {
	if len(s) < 16 || len(s) > MaxJWTLen || len(s)%4 == 1 {
		return nil, false, false
	}
	var hasPlus, hasSlash, hasUpper, hasLower bool
	eqCount := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if eqCount > 0 {
			if c != '=' {
				return nil, false, false
			}
			eqCount++
			continue
		}
		switch {
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= '0' && c <= '9':
		case c == '+':
			hasPlus = true
		case c == '/':
			hasSlash = true
		case c == '=':
			eqCount = 1
		default:
			return nil, false, false
		}
	}
	if eqCount > 2 || !hasUpper || !hasLower {
		return nil, false, false
	}
	if isNonRandomWordOrBusinessValue(s) || !hasRandomBase64SlashTransitionsWithPad(s, treatPadded || eqCount > 0) {
		return nil, false, false
	}
	if hasSlash {
		slashOnly := !hasPlus && eqCount == 0
		if slashOnly && slashOnlyHasHumanPathPrefix(s) {
			return nil, false, false
		}
		if !base64SlashSegmentsAllowed(s, slashOnly) {
			return nil, false, false
		}
	}
	var err error
	if eqCount > 0 {
		if len(s)%4 != 0 {
			return nil, false, false
		}
		dec, err = base64.StdEncoding.Strict().DecodeString(s)
	} else {
		dec, err = base64.RawStdEncoding.Strict().DecodeString(s)
	}
	if err != nil || len(dec) < 15 {
		return nil, false, false
	}
	if isJSONPayload(dec) || isPrintableUTF8Text(dec) || !hasDistinctBytes(dec, 4) {
		return nil, false, false
	}
	return dec, hasPlus || hasSlash || eqCount > 0, true
}

// stripEqualHumanPathEdge strips matching leading '/' and equal leading or
// trailing human path segments (e.g. "bobby/" == "bobby/", "/bobby/" ==
// "/bobby/", "users/alice/" == "users/alice/", "/items=" == "/items=",
// "/staging==" == "/staging==") from uRec and uLive. If only one side begins
// with '/', no edge is stripped so asymmetric paths are never collapsed.
func stripEqualHumanPathEdge(uRec, uLive string) (recRem, liveRem string, stripped bool) {
	if strings.HasPrefix(uRec, "/") != strings.HasPrefix(uLive, "/") {
		return uRec, uLive, false
	}
	r, l := uRec, uLive
	for strings.HasPrefix(r, "/") && strings.HasPrefix(l, "/") {
		r = r[1:]
		l = l[1:]
	}
	for {
		ri := strings.IndexByte(r, '/')
		li := strings.IndexByte(l, '/')
		if ri <= 0 || li <= 0 {
			break
		}
		rSeg, lSeg := r[:ri], l[:li]
		if rSeg != lSeg || !isHumanPathSeg(rSeg) {
			break
		}
		r = r[ri+1:]
		l = l[li+1:]
		stripped = true
	}
	for {
		ri := strings.LastIndexByte(r, '/')
		li := strings.LastIndexByte(l, '/')
		if ri < 0 || li < 0 {
			break
		}
		rSeg, lSeg := r[ri+1:], l[li+1:]
		rTrim := strings.TrimRight(rSeg, "=")
		if rSeg == "" || rSeg != lSeg || !isHumanPathSeg(rTrim) {
			break
		}
		r = r[:ri]
		l = l[:li]
		stripped = true
	}
	return r, l, stripped
}

// hasResidualHumanEdgeSeg reports whether a stripped signature remainder still
// begins or ends with a readable human path segment separated by '/' (for
// example "bob/<sig>", "TenantB/<sig>", "org10000/<sig>", "1001/<sig>", or
// "v1/<sig>" after stripping an equal "users/alice/" prefix).
func hasResidualHumanEdgeSeg(s string) bool {
	isResidualHuman := func(seg string, leading bool) bool {
		if (isPlainAlphaPathWord(seg, 3) || isAllUpperAlpha(seg, 3)) && hasASCIIVowel(seg) {
			return true
		}
		if isWordPhrase(seg) || (isHumanWordWithSuffix(seg) && hasASCIIVowel(seg)) {
			return true
		}
		if len(seg) >= 3 && isAllDigits(seg) {
			return true
		}
		if leading && len(seg) >= 2 && len(seg) <= 16 &&
			((seg[0] == 'v' || seg[0] == 'V' || seg[0] == 'u' || seg[0] == 'U') && isAllDigits(seg[1:]) ||
				(len(seg) >= 3 && strings.EqualFold(seg[:2], "id") && isAllDigits(seg[2:]))) {
			return true
		}
		return false
	}
	if i := strings.IndexByte(s, '/'); i > 0 && isResidualHuman(s[:i], true) {
		return true
	}
	if i := strings.LastIndexByte(s, '/'); i >= 0 && i+1 < len(s) {
		if isResidualHuman(strings.TrimRight(s[i+1:], "="), false) {
			return true
		}
	}
	return false
}

// isStrippedBase64SigRemainder reports whether rem (obtained by stripping an
// equal human path prefix/suffix from full) is a canonical standard Base64
// signature remainder: either rem itself decodes strictly as >= 15 random
// bytes, or full decodes strictly as >= 15 random bytes and rem is a >=16-char
// random Base64 payload slice carrying '+', '/', or '='.
func isStrippedBase64SigRemainder(full, rem string) (hasStd bool, ok bool) {
	if len(rem) < 16 || len(rem) > MaxJWTLen {
		return false, false
	}
	fullPadded := strings.HasSuffix(full, "=")
	if _, rStd, rOk := isStrictStdBase64BinaryCandidateWithPad(rem, fullPadded); rOk {
		return rStd, true
	}
	// Fail closed if the stripped remainder itself decodes as Base64 JSON,
	// printable UTF-8/ASCII text (e.g. Basic credentials), or low-entropy bytes
	// so decoding the surrounding equal path prefix can never mask them.
	if len(rem)%4 != 1 {
		if dec, ok := decodeBase64Flexible(rem); ok {
			if isJSONPayload(dec) || (len(dec) >= 8 && isPrintableUTF8Text(dec)) || isPrintableASCIIText(dec) || !hasDistinctBytes(dec, 4) {
				return false, false
			}
		}
	}
	if _, fullStd, fullOk := isStrictStdBase64BinaryCandidate(full); !fullOk || !fullStd {
		return false, false
	}
	var hasPlus, hasSlash, hasUpper, hasLower bool
	eqCount := 0
	for i := 0; i < len(rem); i++ {
		c := rem[i]
		if eqCount > 0 {
			if c != '=' {
				return false, false
			}
			eqCount++
			continue
		}
		switch {
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= '0' && c <= '9':
		case c == '+':
			hasPlus = true
		case c == '/':
			hasSlash = true
		case c == '=':
			eqCount = 1
		default:
			return false, false
		}
	}
	if eqCount > 2 || !hasUpper || !hasLower || (!hasPlus && !hasSlash && eqCount == 0) {
		return false, false
	}
	if isNonRandomWordOrBusinessValue(rem) || isAnyStructuredOrDigest(rem) {
		return false, false
	}
	if !hasRandomBase64SlashTransitionsWithPad(rem, fullPadded || eqCount > 0) {
		return false, false
	}
	if hasSlash {
		slashOnly := !hasPlus && eqCount == 0
		if slashOnly && slashOnlyHasHumanPathPrefix(rem) {
			return false, false
		}
		if !base64SlashSegmentsAllowed(rem, slashOnly) {
			return false, false
		}
	}
	return true, true
}

// matchBase64BinaryTokenCore evaluates whether uRec and uLive are either whole
// standard Base64 binary tokens or share an identical human path prefix/suffix
// whose remaining signature parts are distinct standard Base64 binary tokens.
// Returns the core signature slices to check for pairwise independence.
func matchBase64BinaryTokenCore(uRec, uLive string) (recCore, liveCore string, ok bool) {
	if recRem, liveRem, stripped := stripEqualHumanPathEdge(uRec, uLive); stripped {
		if recRem == "" || liveRem == "" || recRem == liveRem {
			return "", "", false
		}
		if looksLikeSlashPathPair(recRem, liveRem) || hasResidualHumanEdgeSeg(recRem) || hasResidualHumanEdgeSeg(liveRem) {
			return "", "", false
		}
		rStd, rOk := isStrippedBase64SigRemainder(uRec, recRem)
		if !rOk {
			return "", "", false
		}
		lStd, lOk := isStrippedBase64SigRemainder(uLive, liveRem)
		if !lOk || (!rStd && !lStd) {
			return "", "", false
		}
		return recRem, liveRem, true
	}
	if looksLikeSlashPathPair(uRec, uLive) {
		return "", "", false
	}
	_, rStd, rOk := isStrictStdBase64BinaryCandidate(uRec)
	if !rOk {
		return "", "", false
	}
	_, lStd, lOk := isStrictStdBase64BinaryCandidate(uLive)
	if !lOk || (!rStd && !lStd) {
		return "", "", false
	}
	return uRec, uLive, true
}

// IsBase64BinaryTokenShape reports whether recVal and liveVal are structurally
// distinct canonical standard Base64 binary tokens (whole or after stripping an
// identical leading/trailing human path edge, with at least one signature part
// carrying '+', '/', or '='), independent of field name or policy guards.
func IsBase64BinaryTokenShape(recVal, liveVal string) bool {
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return false
	}
	if len(recVal) > MaxJWTLen || len(liveVal) > MaxJWTLen {
		return false
	}
	uRec := unescapeIfPercentEncoded(recVal)
	uLive := unescapeIfPercentEncoded(liveVal)
	if uRec == uLive {
		return false
	}
	_, _, ok := matchBase64BinaryTokenCore(uRec, uLive)
	return ok
}

// IsBase64BinaryTokenPair reports whether recVal and liveVal are distinct
// standard Base64 values (whole or after stripping an equal human path edge,
// with at least one signature part carrying '+', '/', or '=') decoding to
// >= 15 non-JSON, non-printable-UTF8 random bytes, independent of field name.
// It fails closed on MockReplay, denied digest field names, known values,
// earlier answers, repeated clear-count values, shared-prefix/correlated
// values, IBANs, JWTs, structured IDs, and wrapped known segments.
func IsBase64BinaryTokenPair(recVal, liveVal string, opts Options) bool {
	if opts.MockReplay || recVal == "" || liveVal == "" || recVal == liveVal {
		return false
	}
	if len(recVal) > MaxJWTLen || len(liveVal) > MaxJWTLen {
		return false
	}
	if isDeniedDigestFieldName(opts.FieldName) {
		return false
	}
	uRec := unescapeIfPercentEncoded(recVal)
	uLive := unescapeIfPercentEncoded(liveVal)
	if uRec == uLive {
		return false
	}
	recCore, liveCore, ok := matchBase64BinaryTokenCore(uRec, uLive)
	if !ok {
		return false
	}
	if !tokensPairwiseIndependent(recCore, liveCore) {
		return false
	}
	if isKnownPair(opts, recVal, liveVal) || isAnsweredBeforeRec(opts, recVal) {
		return false
	}
	if (uRec != recVal || uLive != liveVal) && (isKnownPair(opts, uRec, uLive) || isAnsweredBeforeRec(opts, uRec)) {
		return false
	}
	if (recCore != uRec || liveCore != uLive) && (isKnownPair(opts, recCore, liveCore) || isAnsweredBeforeRec(opts, recCore)) {
		return false
	}
	if (opts.RecClearCount != nil && (opts.RecClearCount(recVal) > 1 || (uRec != recVal && opts.RecClearCount(uRec) > 1) || (recCore != uRec && opts.RecClearCount(recCore) > 1))) ||
		(opts.LiveClearCount != nil && (opts.LiveClearCount(liveVal) > 1 || (uLive != liveVal && opts.LiveClearCount(uLive) > 1) || (liveCore != uLive && opts.LiveClearCount(liveCore) > 1))) {
		return false
	}
	if isValidIBAN(uRec) || isValidIBAN(uLive) ||
		looksLikeJWT(uRec) || looksLikeJWT(uLive) ||
		hasLeadingDeniedDigestPrefix(uRec) || hasLeadingDeniedDigestPrefix(uLive) ||
		containsDeniedDigestLabel(uRec) || containsDeniedDigestLabel(uLive) ||
		isAnyStructuredOrDigest(recCore) || isAnyStructuredOrDigest(liveCore) {
		return false
	}
	if hasKnownWrappedSegment(opts, uRec, uLive) {
		return false
	}
	if (recCore != uRec || liveCore != uLive) && hasKnownWrappedSegment(opts, recCore, liveCore) {
		return false
	}
	if i := strings.IndexByte(recCore, '/'); i > 0 && i <= 4 {
		if j := strings.IndexByte(liveCore, '/'); j > 0 && j <= 4 && recCore[:i] != liveCore[:j] {
			if isKnownPair(opts, recCore[:i], liveCore[:j]) {
				return false
			}
		}
	}
	if recCore != uRec || liveCore != uLive {
		return true
	}
	kind, handled, ok := matchBase64OrURLTokenRaw(uRec, uLive, opts, false)
	return handled && ok && kind == KindBase64Token
}

// IsBase64JSONOrTextPair reports whether either recVal or liveVal (whole or
// after stripping an equal leading/trailing human path edge) decodes as Base64
// to JSON or printable ASCII/UTF-8 text so callers judge it whole and refuse
// it instead of splitting on '/' or accepting it as an opaque token.
func IsBase64JSONOrTextPair(recVal, liveVal string) bool {
	check := func(raw string) bool {
		if raw == "" || len(raw) > MaxJWTLen {
			return false
		}
		u := unescapeIfPercentEncoded(raw)
		if dec, _, ok := tryDecodeBase64Candidate(u); ok {
			return isJSONPayload(dec) || (len(dec) >= 8 && isPrintableUTF8Text(dec))
		}
		if dec, ok := tryDecodeShortBase64(u); ok {
			return isJSONPayload(dec) || isPrintableASCIIText(dec)
		}
		return false
	}
	if check(recVal) || check(liveVal) {
		return true
	}
	uRec := unescapeIfPercentEncoded(recVal)
	uLive := unescapeIfPercentEncoded(liveVal)
	if recRem, liveRem, stripped := stripEqualHumanPathEdge(uRec, uLive); stripped {
		checkStripped := func(rem string) bool {
			if check(rem) {
				return true
			}
			if len(rem) >= 8 && len(rem) <= MaxJWTLen && len(rem)%4 != 1 {
				if dec, ok := decodeBase64Flexible(rem); ok {
					return isJSONPayload(dec) || (len(dec) >= 8 && isPrintableUTF8Text(dec)) || isPrintableASCIIText(dec)
				}
			}
			return false
		}
		return checkStripped(recRem) || checkStripped(liveRem)
	}
	return false
}

// tryDecodeBase64Candidate checks whether s is a syntactically valid standard
// or URL-safe Base64 string (len >= 16, valid alphabet, not a slash-only URL
// path) and returns its decoded bytes and whether it used standard markers.
func tryDecodeBase64Candidate(s string) (decoded []byte, hasStdMarker bool, ok bool) {
	if len(s) < 16 || len(s) > MaxJWTLen {
		return nil, false, false
	}
	// Base64 strings cannot have len%4 == 1 (e.g. 21-char NanoIDs go to step 9).
	if len(s)%4 == 1 {
		return nil, false, false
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
			return nil, false, false
		}
	}
	if hasSlash {
		slashOnly := !hasPlus && !hasEq
		if slashOnly && (slashOnlyHasHumanPathPrefix(s) || !hasUpper || !hasLower || (!hasDigit && !hasRandomBase64SlashTransitions(s))) {
			return nil, false, false
		}
		if !base64SlashSegmentsAllowed(s, slashOnly) {
			return nil, false, false
		}
	}
	raw, decOK := decodeBase64Flexible(s)
	if !decOK {
		return nil, false, false
	}
	return raw, hasPlus || hasSlash || hasEq, true
}

func tryDecodeShortBase64(s string) ([]byte, bool) {
	if len(s) < 8 || len(s) >= 16 || len(s)%4 == 1 {
		return nil, false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isB64 := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '+' || c == '/' || c == '=' || c == '-' || c == '_'
		if !isB64 {
			return nil, false
		}
	}
	return decodeBase64Flexible(s)
}

func isPrintableASCIIText(b []byte) bool {
	if len(b) < 4 {
		return false
	}
	letters := 0
	hasKVDelim := false
	for _, c := range b {
		if c < 0x20 || c > 0x7e {
			return false
		}
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') {
			letters++
		} else if c == '=' || c == ':' {
			hasKVDelim = true
		}
	}
	return letters*2 >= len(b) || (letters >= 1 && hasKVDelim)
}

func matchShortBase64JSONOrText(recVal, liveVal string, opts Options, rotated bool) (handled bool, matched bool) {
	rDec, rOk := tryDecodeShortBase64(recVal)
	lDec, lOk := tryDecodeShortBase64(liveVal)
	if !rOk && !lOk {
		return false, false
	}
	if (rOk && isJSONPayload(rDec)) || (lOk && isJSONPayload(lDec)) {
		if !rOk || !lOk || !isJSONPayload(rDec) || !isJSONPayload(lDec) {
			return true, false
		}
		return true, matchDecodedJSONBytes(rDec, lDec, opts, rotated)
	}
	if (rOk && isPrintableASCIIText(rDec)) || (lOk && isPrintableASCIIText(lDec)) {
		return true, false
	}
	return false, false
}

func tryDecodeBase64Segment(seg string) ([]byte, bool) {
	if len(seg) < 8 || len(seg) > MaxJWTLen || len(seg)%4 == 1 {
		return nil, false
	}
	if len(seg) < 16 {
		return tryDecodeShortBase64(seg)
	}
	raw, _, ok := tryDecodeBase64Candidate(seg)
	return raw, ok
}

// matchPrefixedBase64JSONOrText catches wrapped Base64-JSON or Base64-text
// tokens such as "tok_eyJ1c2VyIjoiYWxpY2UifQ" where a 1..16-char prefix ending
// in '_' or '-' would otherwise decode as invalid UTF-8 bytes and bypass
// isJSONPayload on the full string.
func matchPrefixedBase64JSONOrText(recVal, liveVal string, opts Options, rotated bool) (handled bool, matched bool) {
	splitPrefix := func(s string) (pfx, rest string, ok bool) {
		idx := strings.IndexAny(s, "_-")
		if idx <= 0 || idx > 16 || idx+8 > len(s) {
			return "", "", false
		}
		return s[:idx+1], s[idx+1:], true
	}
	rPfx, rRest, rHas := splitPrefix(recVal)
	lPfx, lRest, lHas := splitPrefix(liveVal)
	rDec, rDecOk := []byte(nil), false
	if rHas {
		rDec, rDecOk = tryDecodeBase64Segment(rRest)
	}
	lDec, lDecOk := []byte(nil), false
	if lHas {
		lDec, lDecOk = tryDecodeBase64Segment(lRest)
	}
	rIsJSON := rDecOk && isJSONPayload(rDec)
	lIsJSON := lDecOk && isJSONPayload(lDec)
	// Always guard prefixed Base64-JSON (e.g. "tok_eyJ...") even if only one
	// side has it; for plain printable ASCII/UTF-8 text after '-'/'_', require
	// BOTH sides to share the same prefix so random Base64URL/NanoID tokens
	// that happen to contain '-'/'_' never false-positive.
	samePrefix := rHas && lHas && rPfx == lPfx
	rIsText := samePrefix && rDecOk && ((len(rDec) >= 4 && isPrintableASCIIText(rDec)) || (len(rDec) >= 8 && isPrintableUTF8Text(rDec)))
	lIsText := samePrefix && lDecOk && ((len(lDec) >= 4 && isPrintableASCIIText(lDec)) || (len(lDec) >= 8 && isPrintableUTF8Text(lDec)))
	if !rIsJSON && !lIsJSON && !rIsText && !lIsText {
		return false, false
	}
	if !samePrefix || !rDecOk || !lDecOk {
		return true, false
	}
	if rIsJSON && lIsJSON {
		return true, matchDecodedJSONBytes(rDec, lDec, opts, rotated)
	}
	return true, false
}

// matchDotSegmentedBase64 handles dot-delimited signed tokens such as
// "<base64url_json>.<sig>", Express signed cookies ("s:<base64url_json>.<sig>"),
// "v1.<base64url_json>.<sig>", and Rails MessageVerifier ("<base64_json>--<sig>").
// If ANY segment decodes to JSON or readable UTF-8/ASCII text, it handles the
// pair strictly (never falling through to opaque token matching).
func matchDotSegmentedBase64(recVal, liveVal string, opts Options, rotated bool) (handled bool, matched bool) {
	// Strip Express signed-cookie "s:" prefix if present on either side.
	rExpress := strings.HasPrefix(recVal, "s:")
	lExpress := strings.HasPrefix(liveVal, "s:")
	rWork, lWork := recVal, liveVal
	if rExpress {
		rWork = recVal[2:]
	}
	if lExpress {
		lWork = liveVal[2:]
	}
	sep := "."
	if strings.Contains(rWork, "--") || strings.Contains(lWork, "--") {
		// Rails MessageVerifier / MessageEncryptor cookies use 2-part or 3-part
		// "--"-delimited tokens ("<base64_payload>--<sig>" or
		// "<base64_payload>--<iv>--<tag>"). Treat "--" as a cookie separator when:
		//  - either side has 2..3 parts with a Base64-JSON payload or 32..128-hex
		//    HMAC digest, OR
		//  - BOTH sides have the same 2..3 "--" part count and part[0] decodes
		//    to readable ASCII/UTF-8 text (e.g. "dXNlcl9pZD0x--<b64sig>").
		// Random Base64URL/NanoID tokens with an incidental single-side "--"
		// never trigger this.
		isRailsSingle := func(s string) bool {
			parts := strings.Split(s, "--")
			if (len(parts) != 2 && len(parts) != 3) || len(parts[0]) < 8 {
				return false
			}
			if len(parts) == 2 && isHexToken(parts[1], 32, 128) {
				return true
			}
			dec, ok := tryDecodeBase64Segment(parts[0])
			return ok && isJSONPayload(dec)
		}
		isRailsPairedText := func(a, b string) bool {
			if !strings.Contains(a, "--") || !strings.Contains(b, "--") {
				return false
			}
			pa, pb := strings.Split(a, "--"), strings.Split(b, "--")
			if len(pa) != len(pb) || (len(pa) != 2 && len(pa) != 3) {
				return false
			}
			for _, p0 := range [2]string{pa[0], pb[0]} {
				if dec, ok := tryDecodeBase64Segment(p0); ok &&
					(isJSONPayload(dec) || (len(dec) >= 4 && isPrintableASCIIText(dec)) || (len(dec) >= 8 && isPrintableUTF8Text(dec))) {
					return true
				}
			}
			return false
		}
		if !isRailsSingle(rWork) && !isRailsSingle(lWork) && !isRailsPairedText(rWork, lWork) {
			if !strings.ContainsRune(rWork, '.') && !strings.ContainsRune(lWork, '.') {
				return false, false
			}
		} else {
			sep = "--"
		}
	} else if !strings.ContainsRune(rWork, '.') && !strings.ContainsRune(lWork, '.') {
		return false, false
	}
	rParts := strings.Split(rWork, sep)
	lParts := strings.Split(lWork, sep)
	hasJSONOrText := false
	for _, p := range rParts {
		if dec, ok := tryDecodeBase64Segment(p); ok && (isJSONPayload(dec) || (len(dec) >= 4 && isPrintableASCIIText(dec)) || (len(dec) >= 8 && isPrintableUTF8Text(dec))) {
			hasJSONOrText = true
			break
		}
	}
	if !hasJSONOrText {
		for _, p := range lParts {
			if dec, ok := tryDecodeBase64Segment(p); ok && (isJSONPayload(dec) || (len(dec) >= 4 && isPrintableASCIIText(dec)) || (len(dec) >= 8 && isPrintableUTF8Text(dec))) {
				hasJSONOrText = true
				break
			}
		}
	}
	if !hasJSONOrText {
		return false, false
	}
	if rExpress != lExpress || len(rParts) != len(lParts) {
		return true, false
	}
	for i := range rParts {
		rp, lp := rParts[i], lParts[i]
		if rp == lp {
			continue
		}
		rDec, rOk := tryDecodeBase64Segment(rp)
		lDec, lOk := tryDecodeBase64Segment(lp)
		if (rOk && isJSONPayload(rDec)) || (lOk && isJSONPayload(lDec)) {
			if !rOk || !lOk || !isJSONPayload(rDec) || !isJSONPayload(lDec) {
				return true, false
			}
			if !matchDecodedJSONBytes(rDec, lDec, opts, rotated) {
				return true, false
			}
			continue
		}
		if (rOk && ((len(rDec) >= 4 && isPrintableASCIIText(rDec)) || (len(rDec) >= 8 && isPrintableUTF8Text(rDec)))) ||
			(lOk && ((len(lDec) >= 4 && isPrintableASCIIText(lDec)) || (len(lDec) >= 8 && isPrintableUTF8Text(lDec)))) {
			return true, false
		}
		// Non-JSON signature segment must be non-known random token shape.
		if !rotated && isKnownPair(opts, rp, lp) {
			return true, false
		}
		if !isCredentialTokenShape(rp) || !isCredentialTokenShape(lp) {
			return true, false
		}
	}
	return true, true
}

func hasMixedTokenCharset(s string) bool {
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
		}
	}
	classes := 0
	if hasUpper {
		classes++
	}
	if hasLower {
		classes++
	}
	if hasDigit {
		classes++
	}
	return classes >= 2
}

func hasDistinctBytes(b []byte, minDistinct int) bool {
	var seen [256]bool
	d := 0
	for _, x := range b {
		if !seen[x] {
			seen[x] = true
			d++
			if d >= minDistinct {
				return true
			}
		}
	}
	return false
}

func isJSONPayload(b []byte) bool {
	t := bytes.TrimSpace(b)
	if len(t) < 2 {
		return false
	}
	if (t[0] == '{' && t[len(t)-1] == '}') || (t[0] == '[' && t[len(t)-1] == ']') {
		return json.Valid(t)
	}
	return false
}

// isPrintableUTF8Text reports whether b is valid UTF-8 where every rune is
// printable or ASCII whitespace (catching Base64-encoded text/KV/XML/SQL
// tokens while having ~2e-7 collision probability on >=16 random binary bytes).
func isPrintableUTF8Text(b []byte) bool {
	if len(b) == 0 || !utf8.Valid(b) {
		return false
	}
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		if r == utf8.RuneError && size == 1 {
			return false
		}
		if !unicode.IsPrint(r) && r != '\n' && r != '\r' && r != '\t' {
			return false
		}
		b = b[size:]
	}
	return true
}

func matchDecodedJSONBytes(recBytes, liveBytes []byte, opts Options, rotated bool) bool {
	var recObj, liveObj map[string]any
	rDec := json.NewDecoder(bytes.NewReader(recBytes))
	rDec.UseNumber()
	if err := rDec.Decode(&recObj); err != nil || recObj == nil {
		return false
	}
	lDec := json.NewDecoder(bytes.NewReader(liveBytes))
	lDec.UseNumber()
	if err := lDec.Decode(&liveObj); err != nil || liveObj == nil {
		return false
	}
	changed := false
	for k, rv := range recObj {
		lv, exists := liveObj[k]
		if !exists {
			if jwtVolatileClaims[k] {
				changed = true
				continue
			}
			return false
		}
		rb, err1 := json.Marshal(rv)
		lb, err2 := json.Marshal(lv)
		if err1 != nil || err2 != nil {
			return false
		}
		if string(rb) == string(lb) {
			continue
		}
		if !jwtVolatileClaims[k] {
			return false
		}
		if !rotated {
			rs, rOK := rv.(string)
			ls, lOK := lv.(string)
			if rOK && lOK && isKnownPair(opts, rs, ls) {
				return false
			}
		}
		changed = true
	}
	for k := range liveObj {
		if _, exists := recObj[k]; !exists {
			if jwtVolatileClaims[k] {
				changed = true
				continue
			}
			return false
		}
	}
	return changed
}

func base64SlashSegmentsAllowed(s string, slashOnly bool) bool {
	s = strings.TrimRight(s, "=")
	hasMixedAlphaDigitSeg := false
	hasInternalUpper := false
	for start := 0; start <= len(s); {
		end := start
		for end < len(s) && s[end] != '/' {
			end++
		}
		seg := s[start:end]
		if len(seg) > 0 {
			if isHexDigestLen(seg) || isAnyUUIDSyntax(seg) || isHexToken(seg, 32, 32) || IsObjectID(seg) || isValidIBAN(seg) {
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
	if slashOnly && (!hasInternalUpper || (!hasMixedAlphaDigitSeg && !hasRandomBase64SlashTransitions(s))) {
		return false
	}
	return true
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

// IsJWT reports whether s is a well-formed signed 3-segment JWS/JWT.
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

// jwtVolatileClaims is the closed set of per-run temporal/nonce/session JWT
// claims permitted to change across record and replay, including Entra ID
// (uti, aio, rh), Keycloak (session_state), and Cognito (origin_jti, event_id)
// . Every other claim (sub, iss, aud, oid, tid, roles, groups, etc.)
// MUST match identically.
var jwtVolatileClaims = map[string]bool{
	"iat":           true,
	"exp":           true,
	"nbf":           true,
	"jti":           true,
	"auth_time":     true,
	"rat":           true,
	"nonce":         true,
	"sid":           true,
	"updated_at":    true,
	"c_hash":        true,
	"at_hash":       true,
	"s_hash":        true,
	"uti":           true,
	"aio":           true,
	"rh":            true,
	"session_state": true,
	"origin_jti":    true,
	"event_id":      true,
}

// IsJWTVolatileClaim reports whether claimName is in the closed set of
// per-call temporal, nonce, or session JWT claims permitted to rotate.
func IsJWTVolatileClaim(claimName string) bool {
	return jwtVolatileClaims[claimName]
}

func matchJWTAllowRotation(recJWT, liveJWT string, opts Options, rotated bool) bool {
	if !rotated && isKnownPair(opts, recJWT, liveJWT) {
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

// IsSnowflake reports whether s is an 18–19 digit 64-bit Snowflake ID.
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

// ── Correlation, SDK, and webhook header validators ────

func hasDedicatedCorrelationValidator(hdrLower string) bool {
	switch hdrLower {
	case "traceparent", "elastic-apm-traceparent", "x-amzn-trace-id", "b3",
		"x-b3-traceid", "x-b3-spanid", "x-b3-parentspanid",
		"sentry-trace", "x-datadog-trace-id", "x-datadog-parent-id",
		"x-datadog-tags", "x-cloud-trace-context", "uber-trace-id",
		"tracestate", "baggage", "sec-websocket-key",
		"amz-sdk-request", "amz-sdk-retry",
		"x-amz-credential", "x-amz-signature",
		"stripe-signature", "x-hub-signature-256", "x-hub-signature",
		"x-slack-signature", "x-twilio-signature", "x-shopify-hmac-sha256",
		"webhook-signature":
		return true
	}
	return false
}

func isCorrelationTraceValue(hdrLower, recVal, liveVal string, opts Options) bool {
	switch hdrLower {
	case "traceparent", "elastic-apm-traceparent":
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
	case "x-datadog-tags":
		return matchDatadogTags(recVal, liveVal)
	case "x-cloud-trace-context":
		return isCloudTraceContext(recVal) && isCloudTraceContext(liveVal)
	case "uber-trace-id":
		return isUberTraceID(recVal) && isUberTraceID(liveVal)
	case "tracestate":
		return isW3CTracestate(recVal) && isW3CTracestate(liveVal)
	case "baggage":
		return matchTracingBaggage(recVal, liveVal)
	case "sec-websocket-key":
		return isWebSocketKey(recVal) && isWebSocketKey(liveVal)
	case "amz-sdk-request":
		return isAmzSDKRequest(recVal) && isAmzSDKRequest(liveVal)
	case "amz-sdk-retry":
		return isAmzSDKRetry(recVal) && isAmzSDKRetry(liveVal)
	case "x-amz-credential":
		return matchSigV4CredentialParam(recVal, liveVal, opts)
	case "x-amz-signature":
		return len(recVal) == len(liveVal) && isHexToken(recVal, 64, 128) && isHexToken(liveVal, 64, 128) && diffHexPositions(recVal, liveVal) >= 6
	case "stripe-signature":
		return matchStripeSignature(recVal, liveVal, opts)
	case "x-hub-signature-256":
		return matchPrefixedHexSig(recVal, liveVal, "sha256=", 64)
	case "x-hub-signature":
		return matchPrefixedHexSig(recVal, liveVal, "sha1=", 40)
	case "x-slack-signature":
		return matchPrefixedHexSig(recVal, liveVal, "v0=", 64)
	case "x-twilio-signature", "x-shopify-hmac-sha256":
		return isBase64HMAC(recVal) && isBase64HMAC(liveVal)
	case "webhook-signature":
		return isStandardWebhookSignature(recVal) && isStandardWebhookSignature(liveVal)
	}
	return false
}

// isEpochPrefixedRandomID handles "<epoch_s_or_ms>-<random>" IDs (e.g.
// "1798020000123-k3j5h2g9x1q" vs "1798020300456-p8w2m6n4z7r" in x-request-id
// ) whose shared timestamp prefix would otherwise trip pairwise
// independence.
func isEpochPrefixedRandomID(recVal, liveVal string, opts Options) bool {
	rSep := strings.IndexAny(recVal, "-_")
	lSep := strings.IndexAny(liveVal, "-_")
	if rSep <= 0 || lSep != rSep || recVal[rSep] != liveVal[lSep] {
		return false
	}
	rTS, rRand := recVal[:rSep], recVal[rSep+1:]
	lTS, lRand := liveVal[:lSep], liveVal[lSep+1:]
	if len(rTS) != 10 && len(rTS) != 13 {
		return false
	}
	if !isAllDigits(rTS) || !isAllDigits(lTS) {
		return false
	}
	if len(rRand) < 6 || len(lRand) < 6 || rRand == lRand {
		return false
	}
	if isKnownPair(opts, rRand, lRand) || hasKnownWrappedSegment(opts, recVal, liveVal) {
		return false
	}
	// Verify timestamp prefix against clock (refuse zero RecordedAt when timestamp changed).
	if rTS != lTS {
		if opts.RecordedAt.IsZero() {
			return false
		}
		tOpts := opts
		tOpts.FieldName = "timestamp"
		if !MatchTimestamp(rTS, lTS, tOpts) {
			return false
		}
	}
	return isShortRandomSuffix(rRand) && isShortRandomSuffix(lRand) && tokensPairwiseIndependent(rRand, lRand)
}

func isShortRandomSuffix(s string) bool {
	if len(s) < 6 || len(s) > 64 {
		return false
	}
	var hasAlpha, hasDigit bool
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			hasDigit = true
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
			hasAlpha = true
		case c == '-' || c == '_':
		default:
			return false
		}
	}
	return hasAlpha && hasDigit
}

func isShortCorrelationID(hdrLower, recVal, liveVal string, opts Options) bool {
	switch hdrLower {
	case "x-request-id", "request-id", "x-correlation-id", "x-trace-id", "x-span-id",
		"x-ms-client-request-id", "amz-sdk-invocation-id", "webhook-id",
		"idempotency-key", "x-idempotency-key", "x-csrf-token", "x-xsrf-token":
	default:
		return false
	}
	if len(recVal) > 64 || len(liveVal) > 64 {
		return false
	}
	if isAnyStructuredOrDigest(recVal) || isAnyStructuredOrDigest(liveVal) {
		return false
	}
	if isVersionLike(recVal) || isVersionLike(liveVal) {
		return false
	}

	// Allow 8..32-hex request/correlation IDs (e.g. uuid[:8] "a1b2c3d4" vs
	// "3f3a9f33") BEFORE word+digit filtering so random hex IDs like "ddc22690"
	// are never misclassified as "<word><digits>", while still refusing credit
	// card PANs, all-zero, all-same, low-entropy 16-hex, and small counting
	// counters (|a - b| <= 100).
	if len(recVal) == len(liveVal) && isHexToken(recVal, 8, 32) && isHexToken(liveVal, 8, 32) {
		if isCreditCardPANShape(recVal) || isCreditCardPANShape(liveVal) {
			return false
		}
		if !isNonZeroHexToken(recVal, 8, 32) || !isNonZeroHexToken(liveVal, 8, 32) {
			return false
		}
		if isAllSameChar(recVal) || isAllSameChar(liveVal) {
			return false
		}
		if len(recVal) >= 12 {
			if !hasEnoughHexDistinct(recVal, 4) || !hasEnoughHexDistinct(liveVal, 4) {
				return false
			}
			if diffHexPositions(recVal, liveVal) < 3 {
				return false
			}
		}
		if len(recVal) <= 16 {
			v1, err1 := strconv.ParseUint(recVal, 16, 64)
			v2, err2 := strconv.ParseUint(liveVal, 16, 64)
			if err1 == nil && err2 == nil {
				var diff uint64
				if v1 > v2 {
					diff = v1 - v2
				} else {
					diff = v2 - v1
				}
				if diff <= 100 {
					return false
				}
			}
		} else if diffHexPositions(recVal, liveVal) < 4 {
			return false
		}
		return true
	}

	if isNonRandomWordOrBusinessValue(recVal) || isNonRandomWordOrBusinessValue(liveVal) {
		return false
	}
	if handled, ok := matchShortBase64JSONOrText(recVal, liveVal, opts, false); handled {
		return ok
	}

	if len(recVal) >= MinOpaqueTokenLen && len(liveVal) >= MinOpaqueTokenLen {
		return false
	}
	if !isShortAlnumID(recVal) || !isShortAlnumID(liveVal) {
		return false
	}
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

func isAllSameChar(s string) bool {
	if len(s) == 0 {
		return true
	}
	c := toLowerASCII(s[0])
	for i := 1; i < len(s); i++ {
		if toLowerASCII(s[i]) != c {
			return false
		}
	}
	return true
}

func isShortAlnumID(s string) bool {
	if len(s) < 8 || len(s) > 32 {
		return false
	}
	var digits, alphas, transitions int
	prevKind := 0 // 1=digit, 2=alpha
	for i := 0; i < len(s); i++ {
		c := s[i]
		kind := 0
		switch {
		case c >= '0' && c <= '9':
			digits++
			kind = 1
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
			alphas++
			kind = 2
		case c == '-' || c == '_' || c == '.' || c == '+' || c == '/' || c == '=':
		default:
			return false
		}
		if kind != 0 {
			if prevKind != 0 && prevKind != kind {
				transitions++
			}
			prevKind = kind
		}
	}
	return digits >= 2 && alphas >= 2 && transitions >= 3 && !isAllSameChar(s)
}

func isAmzSDKRequest(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	hasAttempt := false
	for _, part := range strings.Split(s, ";") {
		p := strings.TrimSpace(part)
		if p == "" {
			return false
		}
		k, v, ok := strings.Cut(p, "=")
		if !ok {
			return false
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		switch k {
		case "attempt":
			if !isAllDigits(v) || len(v) == 0 || len(v) > 4 {
				return false
			}
			hasAttempt = true
		case "max", "retries":
			if !isAllDigits(v) || len(v) == 0 || len(v) > 4 {
				return false
			}
		case "ttl":
			if len(v) != 16 || v[8] != 'T' || v[15] != 'Z' {
				return false
			}
			if _, err := time.Parse("20060102T150405Z", v); err != nil {
				return false
			}
		default:
			return false
		}
	}
	return hasAttempt
}

func isTracingBaggageKey(k string) bool {
	low := strings.ToLower(strings.TrimSpace(k))
	for _, pfx := range []string{"sentry-", "otel.", "otel-", "dd.", "trace", "correlation", "request_id", "request-id", "span_id", "span-id"} {
		if strings.HasPrefix(low, pfx) {
			return true
		}
	}
	return false
}

// matchTracingBaggage enforces that W3C baggage headers have identical keys and
// identical business baggage values (e.g. tenant/user/env), allowing ONLY
// tracing/telemetry keys (sentry-*, otel*, dd.*, trace*, correlation*, request*)
// to differ.
func matchTracingBaggage(recVal, liveVal string) bool {
	parse := func(s string) (map[string]string, bool) {
		if s == "" || strings.ContainsAny(s, " \t\r\n") {
			return nil, false
		}
		out := make(map[string]string)
		for _, m := range strings.Split(s, ",") {
			k, v, ok := strings.Cut(m, "=")
			if !ok || k == "" || v == "" {
				return nil, false
			}
			out[k] = v
		}
		return out, len(out) > 0
	}
	rp, ok1 := parse(recVal)
	lp, ok2 := parse(liveVal)
	if !ok1 || !ok2 || len(rp) != len(lp) {
		return false
	}
	changed := false
	for k, rv := range rp {
		lv, exists := lp[k]
		if !exists {
			return false
		}
		if rv == lv {
			continue
		}
		if !isTracingBaggageKey(k) {
			return false
		}
		changed = true
	}
	return changed
}

func isAmzSDKRetry(s string) bool {
	parts := strings.Split(strings.TrimSpace(s), "/")
	if len(parts) != 3 {
		return false
	}
	return isAllDigits(parts[0]) && isAllDigits(parts[1]) && isAllDigits(parts[2])
}

func matchDatadogTags(recVal, liveVal string) bool {
	parse := func(s string) (map[string]string, bool) {
		if s == "" || strings.ContainsAny(s, " \t\r\n") {
			return nil, false
		}
		out := make(map[string]string)
		for _, m := range strings.Split(s, ",") {
			k, v, ok := strings.Cut(m, "=")
			if !ok || k == "" || v == "" {
				return nil, false
			}
			if prev, dup := out[k]; dup && prev != v {
				return nil, false
			}
			out[k] = v
		}
		return out, len(out) > 0
	}
	rp, ok1 := parse(recVal)
	lp, ok2 := parse(liveVal)
	if !ok1 || !ok2 || len(rp) != len(lp) {
		return false
	}
	changedDD := false
	for k, rv := range rp {
		lv, exists := lp[k]
		if !exists {
			return false
		}
		if rv == lv {
			continue
		}
		if !strings.HasPrefix(k, "_dd.") {
			return false
		}
		changedDD = true
	}
	return changedDD
}

func matchStripeSignature(recVal, liveVal string, opts Options) bool {
	parse := func(v string) (ts, sig string, ok bool) {
		seenTS, seenSig := false, false
		for _, part := range strings.Split(v, ",") {
			p := strings.TrimSpace(part)
			if p == "" {
				return "", "", false
			}
			k, val, hasEq := strings.Cut(p, "=")
			if !hasEq || val == "" {
				return "", "", false
			}
			switch k {
			case "t":
				if seenTS || !isAllDigits(val) || (len(val) != 10 && len(val) != 13) {
					return "", "", false
				}
				seenTS = true
				ts = val
			case "v1", "v0":
				if !isHexToken(val, 64, 64) {
					return "", "", false
				}
				if k == "v1" {
					if seenSig {
						return "", "", false
					}
					seenSig = true
					sig = val
				}
			default:
				return "", "", false
			}
		}
		return ts, sig, seenTS && seenSig
	}
	rTS, rSig, ok1 := parse(recVal)
	lTS, lSig, ok2 := parse(liveVal)
	if !ok1 || !ok2 {
		return false
	}
	if rTS == lTS && rSig == lSig {
		return false
	}
	if rTS != lTS {
		if opts.RecordedAt.IsZero() {
			return false
		}
		tOpts := opts
		tOpts.FieldName = "timestamp"
		if !MatchTimestamp(rTS, lTS, tOpts) {
			return false
		}
	}
	return rSig == lSig || diffHexPositions(rSig, lSig) >= 6
}

func matchPrefixedHexSig(recVal, liveVal, prefix string, hexLen int) bool {
	r, ok1 := strings.CutPrefix(strings.TrimSpace(recVal), prefix)
	l, ok2 := strings.CutPrefix(strings.TrimSpace(liveVal), prefix)
	if !ok1 || !ok2 {
		return false
	}
	return isHexToken(r, hexLen, hexLen) && isHexToken(l, hexLen, hexLen) && diffHexPositions(r, l) >= 6
}

func isBase64HMAC(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) < 20 || len(s) > 128 {
		return false
	}
	if isNonRandomWordOrBusinessValue(s) {
		return false
	}
	raw, ok := decodeBase64Flexible(s)
	if !ok || len(raw) < 16 {
		return false
	}
	if isJSONPayload(raw) || isPrintableUTF8Text(raw) {
		return false
	}
	return hasDistinctBytes(raw, 4)
}

func isStandardWebhookSignature(s string) bool {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return false
	}
	for _, f := range fields {
		ver, b64, ok := strings.Cut(f, ",")
		if !ok || len(ver) < 2 || ver[0] != 'v' || !isBase64HMAC(b64) {
			return false
		}
	}
	return true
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

// ── Three-way Verdict (VerdictDifferent / VerdictAppMinted / VerdictUnclear) ──

const maxVerdictScanLen = 256 * 1024

func isAnsweredBeforeRec(opts Options, v string) bool {
	if opts.WasAnsweredBefore == nil || opts.RecordedAt.IsZero() || v == "" {
		return false
	}
	return opts.WasAnsweredBefore(v, opts.RecordedAt)
}

func matchValueVerdictDepth(recVal, liveVal string, opts Options, depth int) (Verdict, Kind, string) {
	// (1) Equal or empty values always stay VerdictDifferent.
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return VerdictDifferent, KindNone, ""
	}
	if opts.MockReplay {
		return VerdictDifferent, KindNone, RefusalMessageWithValues(opts.FieldName, recVal, liveVal)
	}
	// (1a) Templatized inbound request pair (whole or composite): strong pairs
	// (UUIDs, tokens, long IDs >= 6 chars) stay VerdictAppMinted / KindID;
	// weak pairs (plain number < 6 digits, plain word, or < 6 chars) return
	// VerdictUnclear / KindNone (no echo, no binding) ONLY in an id-like field
	// or the field the pair came from, while business fields (quantity, amount,
	// price, page, limit, ...) stay VerdictDifferent.
	switch opts.classifyInboundPairMatch(recVal, liveVal) {
	case inboundPairStrong:
		return VerdictAppMinted, KindID, ""
	case inboundPairWeak:
		if !isDisallowedWeakInboundPairFieldName(opts.FieldName) &&
			(isIDLikeFieldName(opts.FieldName) ||
				(opts.IsInboundFieldPair != nil && opts.IsInboundFieldPair(opts.FieldName, recVal, liveVal)) ||
				isCompositeURLOrPathWeakPair(recVal, liveVal)) {
			return VerdictUnclear, KindNone, "same change as in the test's own request"
		}
	}
	// (1b) Pure reordering of a comma-separated list of short numbers carries
	// the exact same multiset of IDs with nothing swapped in from elsewhere, so
	// keep it VerdictUnclear before both whole-value and piece-by-piece known
	// checks.
	if isCommaSeparatedShortNumbersPermutation(recVal, liveVal) {
		return VerdictUnclear, KindNone, "reordered comma-separated number list"
	}
	// (1b2) Request's own field values: when recVal appeared under the same
	// field name in the open test's own inbound request (and was not matched
	// as a templatized inbound pair in Step 1a), it is NEVER treated as
	// measured, process id, client port, one-time code, numeric nonce, or
	// clock part — Step (2) known check decides with its two clock exceptions
	// (isBothTodayPlainDatePair incl. compact dates, and
	// isBothNearOwnClockTimestampPair).
	inboundFieldRec := opts.FieldName != "" && opts.IsInboundFieldValue != nil &&
		len(recVal) <= maxVerdictScanLen && opts.IsInboundFieldValue(opts.FieldName, recVal)
	inboundFieldLive := opts.FieldName != "" && opts.IsInboundFieldValue != nil &&
		len(liveVal) <= maxVerdictScanLen && opts.IsInboundFieldValue(opts.FieldName, liveVal)
	// (1c) Ephemeral container/pod addresses (same Deployment/IP -> Unclear;
	// different Deployment pod prefix -> Different only when the live
	// Deployment name is known from recorded answers and the index is complete)
	// and identical templates differing only in embedded dates/datetimes
	// (delimited or near-clock compact dates, skipping credential scope fields
	// so X-Amz-Credential stays VerdictAppMinted).
	if !inboundFieldRec {
		epClass, recPodGroup, livePodGroup := classifyEphemeralContainerAddressPair(recVal, liveVal)
		switch epClass {
		case ephemeralPairSame:
			if opts.IndexIncomplete {
				return VerdictUnclear, KindNone, "origin index is incomplete"
			}
			return VerdictUnclear, KindNone, "ephemeral container or pod address"
		case ephemeralPairDifferentPodDeployment:
			if !opts.IndexIncomplete && isKnownPodDeployment(opts, recPodGroup, livePodGroup) {
				return VerdictDifferent, KindNone, RefusalMessageWithValues(opts.FieldName, recVal, liveVal)
			}
		}
		if !isCredentialScopeFieldName(opts.FieldName) && isSameTemplateWithDifferentDatesPair(recVal, liveVal, opts) {
			if opts.IndexIncomplete {
				return VerdictUnclear, KindNone, "origin index is incomplete"
			}
			return VerdictUnclear, KindNone, ReasonSameTemplateDifferentEmbeddedDates
		}
		// (1d) Unified calendar-period rule and near-clock YYYYMMDD rule run
		// BEFORE the known check (excluding non-calendar field names). The 10-digit
		// YYYYMMDDHH hour rule does NOT apply to a KNOWN value that is not the
		// current hour of its own clock. Non-known both-today YYYYMMDD and
		// current-hour YYYYMMDDHH values pass through to Step (3) MatchTimestamp so
		// they stay VerdictAppMinted like ISO dates today.
		skipKnownNonCurrentHour := false
		if len(recVal) == 10 && len(liveVal) == 10 && isAllDigits(recVal) && isAllDigits(liveVal) && isKnownPair(opts, recVal, liveVal) {
			origNowLoc := time.Local
			now := opts.Now
			if now.IsZero() && !opts.RecordedAt.IsZero() {
				now = time.Now().UTC()
			} else if !now.IsZero() {
				origNowLoc = now.Location()
			}
			if !isCompactDateHourCurrentConsistent(recVal, liveVal, opts.RecordedAt, now, origNowLoc) {
				skipKnownNonCurrentHour = true
			}
		}
		if !skipKnownNonCurrentHour && isCalendarPeriodClockPair(recVal, liveVal, opts) {
			if opts.IndexIncomplete {
				return VerdictUnclear, KindNone, "origin index is incomplete"
			}
			if len(recVal) == 10 && len(liveVal) == 10 && !isKnownPair(opts, recVal, liveVal) {
				origNowLoc := time.Local
				now := opts.Now
				if now.IsZero() {
					now = time.Now().UTC()
				} else {
					origNowLoc = now.Location()
				}
				if isCompactDateHourCurrentConsistent(recVal, liveVal, opts.RecordedAt, now, origNowLoc) {
					goto afterCompactDateCheck
				}
			}
			return VerdictUnclear, KindNone, "calendar period matches recording and live clocks"
		}
		if isRecentCompactDatePair(recVal, liveVal, opts) {
			if opts.IndexIncomplete {
				return VerdictUnclear, KindNone, "origin index is incomplete"
			}
			if isKnownPair(opts, recVal, liveVal) || !isBothTodayPlainDatePair(recVal, liveVal, opts) {
				return VerdictUnclear, KindNone, "compact calendar date within 400 days of clock"
			}
		}
		if !skipKnownNonCurrentHour && isRecentCompactDateHourPair(recVal, liveVal, opts) {
			if opts.IndexIncomplete {
				return VerdictUnclear, KindNone, "origin index is incomplete"
			}
			return VerdictUnclear, KindNone, "compact calendar date-hour within 400 days of clock"
		}
	}
afterCompactDateCheck:
	// (1e) Liquibase DEPLOYMENT_ID (10 digits equal to own clock in ms mod 10^10)
	// runs BEFORE the known-value check since every DATABASECHANGELOG row of one
	// startup shares the same DEPLOYMENT_ID. Measured runtime numbers and OS
	// process/thread IDs bypass Step (2) known-value refusal so small numbers
	// matching request headers (e.g. Content-Length: 47, Upgrade-Insecure-Requests: 1)
	// are not refused while Step (3) MatchTimestamp still preserves AppMinted
	// for real timestamps.
	if !inboundFieldRec && isLiquibaseDeploymentIDPair(recVal, liveVal, opts) {
		if opts.IndexIncomplete {
			return VerdictUnclear, KindNone, "origin index is incomplete"
		}
		return VerdictUnclear, KindNone, "liquibase deployment id value"
	}
	isMeasuredPair := !inboundFieldRec && isMeasuredNumberValue(recVal) && isMeasuredNumberValue(liveVal) &&
		!isRecentEpoch10Or13Pair(recVal, liveVal, opts) &&
		isMeasuredNumberFieldName(opts.FieldName, recVal, liveVal)
	bothJSONText := depth < 4 && len(recVal) <= maxVerdictScanLen && len(liveVal) <= maxVerdictScanLen &&
		hasJSONContainerPrefix(recVal) && hasJSONContainerPrefix(liveVal) &&
		isJSONPayload([]byte(recVal)) && isJSONPayload([]byte(liveVal))
	durTextClass := durationTextNone
	if !inboundFieldRec && !isMeasuredPair && !bothJSONText {
		durTextClass = classifyDurationTextDiff(opts.FieldName, recVal, liveVal)
	}
	isMeasuredDurationText := false
	if durTextClass == durationTextMeasured || durTextClass == durationTextMeasuredUnit {
		isKnownOutside := len(recVal) <= maxVerdictScanLen && len(liveVal) <= maxVerdictScanLen &&
			(callKnownFn(opts.IsKnownValue, recVal) || callKnownFn(opts.IsKnownValue, liveVal))
		isMeasuredDurationText = !inboundFieldLive && !isKnownOutside
	}
	durTextCanBypassKnown := isMeasuredDurationText && !opts.IndexIncomplete
	isProcessIDPair := !inboundFieldRec && len(recVal) >= 1 && len(recVal) <= 10 &&
		len(liveVal) >= 1 && len(liveVal) <= 10 &&
		(len(recVal) == 1 || recVal[0] != '0') &&
		(len(liveVal) == 1 || liveVal[0] != '0') &&
		isAllDigits(recVal) && isAllDigits(liveVal) &&
		isProcessIDFieldName(opts.FieldName)
	isClientPortPair := !inboundFieldRec && isValidClientPort(recVal) && isValidClientPort(liveVal) &&
		isClientPortFieldName(opts.FieldName)
	bypassProcessIDKnown := isProcessIDPair && len(recVal) < 6
	isThreadPoolPair := !inboundFieldRec &&
		isThreadWorkerFieldName(opts.FieldName) &&
		isThreadWorkerPoolLabelPair(recVal, liveVal)
	bypassThreadPoolRecordedOnly := isThreadPoolPair &&
		!inboundFieldLive &&
		!callKnownFn(opts.IsKnownValue, recVal) &&
		!callKnownFn(opts.IsKnownValue, liveVal) &&
		!callKnownFn(opts.SeenClear, liveVal)
	// (2) Top-level KNOWN values stay VerdictDifferent, except credential
	// rotation (passes through recognized matching below), both-today plain
	// dates (recorded and live are each TODAY of their own clock ->
	// VerdictUnclear), near-clock own timestamps, measured runtime numbers,
	// duration-only text diffs (only for recorded-set/clear-count when the
	// origin index is complete and neither side came from IsKnownValue),
	// short (< 6 digits) OS process/thread IDs, ephemeral client ports,
	// thread/worker pool labels seen only in other recorded outgoing calls,
	// and multi-word (>= 5 words) free texts (never known as a whole; only
	// their pieces are checked in Step 4).
	rotated := opts.IsCredentialRotation != nil && IsCredentialFieldName(opts.FieldName) && isCredentialRotationAllowed(opts, recVal, liveVal)
	inboundFieldLiveBlock := inboundFieldLive && !isMeasuredPair && !bypassProcessIDKnown && !isClientPortPair
	if len(recVal) <= maxVerdictScanLen && len(liveVal) <= maxVerdictScanLen {
		if !rotated && (inboundFieldRec || inboundFieldLiveBlock || (!isMeasuredPair && !durTextCanBypassKnown && !bypassProcessIDKnown && !isClientPortPair && !bypassThreadPoolRecordedOnly && !(isMultiWordFreeTextValue(recVal) && isMultiWordFreeTextValue(liveVal)) && isKnownPair(opts, recVal, liveVal))) {
			if isBothTodayPlainDatePair(recVal, liveVal, opts) {
				if opts.IndexIncomplete {
					return VerdictUnclear, KindNone, "origin index is incomplete"
				}
				return VerdictUnclear, KindNone, "both dates match today of their own clock"
			}
			if isBothNearOwnClockTimestampPair(recVal, liveVal, opts) {
				if opts.IndexIncomplete {
					return VerdictUnclear, KindNone, "origin index is incomplete"
				}
				return VerdictUnclear, KindNone, "both timestamps match their own clock"
			}
			if relaxAppStartColliding(opts, recVal, liveVal, inboundFieldRec, inboundFieldLive, depth) {
				return VerdictUnclear, KindNone, ReasonAppStartCollidingValue
			}
			return VerdictDifferent, KindNone, knownRefusalMessageWithValues(opts.FieldName, recVal, liveVal)
		}
	}
	if bypassThreadPoolRecordedOnly {
		if opts.IndexIncomplete {
			return VerdictUnclear, KindNone, "origin index is incomplete"
		}
		return VerdictUnclear, KindNone, "thread or worker pool label"
	}

	// (2a) Signed 15 to 19 digit numbers stay VerdictDifferent under financial
	// fields (amount, balance, price, total, value, delta), e.g. wei debits.
	if (isSigned15To19Digits(recVal) || isSigned15To19Digits(liveVal)) &&
		isFinancialAmountFieldName(opts.FieldName) {
		return VerdictDifferent, KindNone, RefusalMessageWithValues(opts.FieldName, recVal, liveVal)
	}

	// (2b) Equal leading signs ('-' on both or '+' on both) on numeric values:
	// strip the equal sign and judge the unsigned pair through the normal judge
	// (after checking Step 2 known status on the original signed values). Clear
	// IsInboundPair on the unsigned delegation so an unsigned pair ("1","2")
	// cannot bypass plain-number refusal for signed ("-1","-2"). Skip for
	// timezone offset fields and clock-relative day counters so signed values
	// ("-330", "-0500", "-3" -> "-4") keep their sign.
	if len(recVal) >= 2 && len(liveVal) >= 2 &&
		(recVal[0] == '-' || recVal[0] == '+') && recVal[0] == liveVal[0] &&
		isUnsignedNumber(recVal[1:]) && isUnsignedNumber(liveVal[1:]) &&
		!isTimezoneFieldName(opts.FieldName) &&
		clockRelativeDaysSign(opts.FieldName) == 0 {
		subOpts := opts
		subOpts.IsInboundFieldValue = nil
		recentEpoch := isRecentEpoch10Or13Pair(recVal[1:], liveVal[1:], opts)
		if !recentEpoch {
			subOpts.IsInboundPair = nil
			subOpts.IsInboundFieldPair = nil
			subOpts.LookupInboundLiveHashes = nil
			subOpts.LookupInboundRecHashes = nil
			subOpts.LiveContainsInboundLive = nil
			subOpts.InboundLiveCount = nil
		}
		if isProcessIDFieldName(opts.FieldName) || isClientPortFieldName(opts.FieldName) ||
			isMeasuredNumberFieldName(opts.FieldName, recVal[1:], liveVal[1:]) ||
			isCountdownSecondsFieldName(opts.FieldName) {
			subOpts.FieldName = ""
		}
		v, k, msg := matchValueVerdictDepth(recVal[1:], liveVal[1:], subOpts, depth)
		if v == VerdictAppMinted && recentEpoch && k == KindID {
			k = KindTimestamp
		}
		if v == VerdictAppMinted && !rotated && isAnsweredBeforeRec(opts, recVal) {
			return VerdictUnclear, KindNone, "recorded value appeared in an earlier or overlapping answer"
		}
		if v != VerdictAppMinted {
			if (opts.RecClearCount != nil && opts.RecClearCount(recVal) > 1) ||
				(opts.LiveClearCount != nil && opts.LiveClearCount(liveVal) > 1) {
				return VerdictDifferent, KindNone, RefusalMessageWithValues(opts.FieldName, recVal, liveVal)
			}
		}
		return v, k, msg
	}

	// (2c) Fast-path long (> 128 byte) multi-word free texts differing in more
	// than half their words before Step (3) MatchIDOrToken (after Step 2 whole-
	// value known check and clear-count check), avoiding redundant field-name
	// parsing and token extraction on multi-kilobyte differing texts. Skip when
	// either side looks like JSON or both sides contain '=' or "://" so Step
	// (3c) caller-addr checks and Step (4) format-mismatch checks still run.
	checkedDifferingFreeText := false
	if !isMeasuredDurationText && (len(recVal) > 128 || len(liveVal) > 128) &&
		!(hasJSONContainerPrefix(recVal) || hasJSONContainerPrefix(liveVal)) &&
		!(strings.IndexByte(recVal, '=') >= 0 && strings.IndexByte(liveVal, '=') >= 0) &&
		!(strings.Contains(recVal, "://") && strings.Contains(liveVal, "://")) {
		checkedDifferingFreeText = true
		if isDifferingMultiWordFreeText(recVal, liveVal) {
			if !isMeasuredPair && !isProcessIDPair && !isClientPortPair && len(recVal) <= MaxJWTLen && len(liveVal) <= MaxJWTLen {
				if (opts.RecClearCount != nil && opts.RecClearCount(recVal) > 1) ||
					(opts.LiveClearCount != nil && opts.LiveClearCount(liveVal) > 1) {
					return VerdictDifferent, KindNone, RefusalMessageWithValues(opts.FieldName, recVal, liveVal)
				}
			}
			if opts.IndexIncomplete {
				return VerdictUnclear, KindNone, "origin index is incomplete"
			}
			return VerdictUnclear, KindNone, ReasonMostlyDifferentText
		}
	}

	// (3) Recognized dynamic class matching when the origin index is complete.
	// If a value would otherwise match as VerdictAppMinted but appeared in an
	// earlier answer (or overlapping stream answer), downgrade it to
	// VerdictUnclear.
	if !opts.IndexIncomplete && len(recVal) <= MaxJWTLen && len(liveVal) <= MaxJWTLen {
		if kind, ok := MatchIDOrToken(recVal, liveVal, opts); ok {
			return VerdictAppMinted, kind, ""
		}
		if MatchTimestamp(recVal, liveVal, opts) {
			if !rotated && isAnsweredBeforeRec(opts, recVal) {
				return VerdictUnclear, KindNone, "recorded value appeared in an earlier or overlapping answer"
			}
			return VerdictAppMinted, KindTimestamp, ""
		}
		if !rotated && opts.WasAnsweredBefore != nil && !opts.RecordedAt.IsZero() {
			optsNoAns := opts
			optsNoAns.WasAnsweredBefore = nil
			if _, ok := MatchIDOrToken(recVal, liveVal, optsNoAns); ok {
				return VerdictUnclear, KindNone, "recorded value appeared in an earlier or overlapping answer"
			}
		}
	}

	// (3b) Repeated clear-count values (checked after recognized UUID/token
	// matching so a freshly minted ID repeated inside one request stays
	// VerdictAppMinted). Measured runtime numbers, duration-only text diffs,
	// process IDs, and ephemeral client ports skip clear-count refusal so small
	// values matching another number in the request still serve.
	if !isMeasuredPair && !durTextCanBypassKnown && !isProcessIDPair && !isClientPortPair && len(recVal) <= MaxJWTLen && len(liveVal) <= MaxJWTLen {
		if (opts.RecClearCount != nil && opts.RecClearCount(recVal) > 1) ||
			(opts.LiveClearCount != nil && opts.LiveClearCount(liveVal) > 1) {
			return VerdictDifferent, KindNone, RefusalMessageWithValues(opts.FieldName, recVal, liveVal)
		}
	}

	// (3c) Caller IP addresses (bare IPv4/IPv6/IPv4-mapped IPv6 with optional
	// port, URL / slash-delimited paths, and key=value text), with known-value
	// checks (including bare host / unmapped IP) IN FRONT and public IPs,
	// CIDRs, and dotted numeric versions refused. Checked before Step (4) so
	// IPv6 loopback ("::1") is not split into "1" by embedded token scanning.
	if v, ok := MatchCallerAddrVerdict(recVal, liveVal); ok {
		if !rotated && isKnownCallerAddr(opts, recVal, liveVal) {
			return VerdictDifferent, KindNone, knownRefusalMessageWithValues(opts.FieldName, recVal, liveVal)
		}
		if v == VerdictDifferent {
			return VerdictDifferent, KindNone, RefusalMessageWithValues(opts.FieldName, recVal, liveVal)
		}
		if opts.IndexIncomplete {
			return VerdictUnclear, KindNone, "origin index is incomplete"
		}
		return VerdictUnclear, KindNone, "caller address value"
	}
	if !bothJSONText {
		if v, ok := matchURLOrPathCallerAddr(recVal, liveVal, opts, rotated); ok {
			if v == VerdictDifferent {
				return VerdictDifferent, KindNone, RefusalMessageWithValues(opts.FieldName, recVal, liveVal)
			}
			if opts.IndexIncomplete {
				return VerdictUnclear, KindNone, "origin index is incomplete"
			}
			return VerdictUnclear, KindNone, "caller address value"
		}
		if v, ok := matchKeyValueCallerAddrText(recVal, liveVal, opts, rotated); ok {
			if v == VerdictDifferent {
				return VerdictDifferent, KindNone, RefusalMessageWithValues(opts.FieldName, recVal, liveVal)
			}
			if opts.IndexIncomplete {
				return VerdictUnclear, KindNone, "origin index is incomplete"
			}
			return VerdictUnclear, KindNone, "caller address value"
		}
	}

	// (3d) Multi-word free texts (5+ whitespace-separated words on both sides)
	// that differ in more than half of their words return VerdictUnclear as a
	// whole, skipping embedded known-token scans, plain-word refusal, and
	// base64/JWT decoding. Shared templates differing in at most half their
	// words, short phrases (< 5 words), and JSON-vs-prose format mismatches
	// continue through Steps (4)-(9).
	eitherJSONText := bothJSONText ||
		(hasJSONContainerPrefix(recVal) && len(recVal) <= maxVerdictScanLen && isJSONPayload([]byte(recVal))) ||
		(hasJSONContainerPrefix(liveVal) && len(liveVal) <= maxVerdictScanLen && isJSONPayload([]byte(liveVal)))
	if !isMeasuredDurationText && !checkedDifferingFreeText && !eitherJSONText && isDifferingMultiWordFreeText(recVal, liveVal) {
		if opts.IndexIncomplete {
			return VerdictUnclear, KindNone, "origin index is incomplete"
		}
		return VerdictUnclear, KindNone, ReasonMostlyDifferentText
	}

	// (4) Embedded KNOWN values inside wrappers, URLs, HTML mails (including
	// repeated links and > 16 KiB mail HTML up to 256 KiB), base64 JSON, and
	// JWT payloads stay VerdictDifferent ONLY when a known token appears on
	// one side and not the other (comparing like-with-like sets). When BOTH
	// sides are valid JSON text within the Step (9) depth/size bounds, skip
	// whole-string embedded refusal and let Step (9) judge every JSON leaf
	// field-by-field (including known values and near-clock timestamps).
	if len(recVal) <= maxVerdictScanLen && len(liveVal) <= maxVerdictScanLen {
		durOnlyBypassEmbedded := durTextCanBypassKnown && durTextClass == durationTextMeasured
		if !rotated && !isMeasuredPair && !durOnlyBypassEmbedded && !bypassProcessIDKnown && !isClientPortPair && !bothJSONText &&
			(hasKnownWrappedSegment(opts, recVal, liveVal) || hasKnownEmbeddedDiffToken(recVal, liveVal, opts)) {
			if relaxAppStartColliding(opts, recVal, liveVal, inboundFieldRec, inboundFieldLive, depth) {
				return VerdictUnclear, KindNone, ReasonAppStartCollidingValue
			}
			return VerdictDifferent, KindNone, knownRefusalMessageWithValues(opts.FieldName, recVal, liveVal)
		}
	}

	// (5) Valid ISO 13616 IBANs stay VerdictDifferent.
	if isValidIBAN(recVal) || isValidIBAN(liveVal) {
		return VerdictDifferent, KindNone, RefusalMessageWithValues(opts.FieldName, recVal, liveVal)
	}

	// (6) Any non-known date, year-month, or timestamp pair (including
	// 10-digit or 13-digit epoch numbers within 400 days of their own clock
	// regardless of field name) that did not fit MatchTimestamp returns
	// VerdictUnclear.
	if isYearMonthPair(recVal, liveVal) {
		if opts.RecordedAt.IsZero() {
			return VerdictUnclear, KindNone, "recording has no request time"
		}
		if opts.IndexIncomplete {
			return VerdictUnclear, KindNone, "origin index is incomplete"
		}
		return VerdictUnclear, KindNone, "unrecognized date or time value"
	}
	if isRecentEpoch10Or13Pair(recVal, liveVal, opts) {
		if opts.IndexIncomplete {
			return VerdictUnclear, KindNone, "origin index is incomplete"
		}
		return VerdictUnclear, KindNone, "unrecognized epoch timestamp value"
	}
	if looksLikeTimestampPair(recVal, liveVal) {
		if opts.RecordedAt.IsZero() {
			return VerdictUnclear, KindNone, "recording has no request time"
		}
		if !isPlainNumber(recVal) || isTimeFieldName(opts.FieldName) {
			if opts.IndexIncomplete {
				return VerdictUnclear, KindNone, "origin index is incomplete"
			}
			return VerdictUnclear, KindNone, "unrecognized date or time value"
		}
	}

	// (6b) Numeric one-time / verification / trace codes (allow-listed names,
	// equal length 4..8 digits), numeric nonce / random / msg_random (1..14
	// digits, any length), compact yyyyMMddHHmm / date-prefixed counter
	// (11..14 digits) / exact-clock short time values (HHmmss, day_of_year,
	// epoch day with a time/date word), and timezone / UTC offset fields
	// return VerdictUnclear after Step (2) known checks and Step (3b) repeated
	// clear-count checks, before Step (7) plain-number and Step (8) plain-word
	// refusals.
	if isMeasuredPair {
		if opts.IndexIncomplete {
			return VerdictUnclear, KindMeasured, "origin index is incomplete"
		}
		return VerdictUnclear, KindMeasured, "measured runtime value"
	}
	if isMeasuredDurationText {
		if opts.IndexIncomplete {
			return VerdictUnclear, KindMeasured, "origin index is incomplete"
		}
		if durTextClass == durationTextMeasuredUnit {
			return VerdictUnclear, KindMeasured, "measured count or size in text"
		}
		return VerdictUnclear, KindMeasured, "measured duration in text"
	}
	if isProcessIDPair {
		if opts.IndexIncomplete {
			return VerdictUnclear, KindNone, "origin index is incomplete"
		}
		return VerdictUnclear, KindNone, "process id value"
	}
	if isClientPortPair {
		if opts.IndexIncomplete {
			return VerdictUnclear, KindNone, "origin index is incomplete"
		}
		return VerdictUnclear, KindNone, "client port value"
	}
	if len(recVal) == len(liveVal) && len(recVal) >= 4 && len(recVal) <= 8 &&
		isAllDigits(recVal) && isAllDigits(liveVal) &&
		isNumericCodeFieldName(opts.FieldName) {
		if opts.IndexIncomplete {
			return VerdictUnclear, KindNone, "origin index is incomplete"
		}
		return VerdictUnclear, KindNone, "numeric code value"
	}
	if len(recVal) >= 1 && len(recVal) <= 14 &&
		len(liveVal) >= 1 && len(liveVal) <= 14 &&
		isAllDigits(recVal) && isAllDigits(liveVal) &&
		isNumericNonceFieldName(opts.FieldName) {
		if opts.IndexIncomplete {
			return VerdictUnclear, KindNone, "origin index is incomplete"
		}
		return VerdictUnclear, KindNone, "numeric code value"
	}
	if opts.JSONRPCRootID &&
		len(recVal) >= 1 && len(recVal) <= 19 &&
		len(liveVal) >= 1 && len(liveVal) <= 19 &&
		isAllDigits(recVal) && isAllDigits(liveVal) {
		if opts.IndexIncomplete {
			return VerdictUnclear, KindNone, "origin index is incomplete"
		}
		return VerdictUnclear, KindNone, "json-rpc request id"
	}
	if isCompactDateHourMinutePair(recVal, liveVal, opts) ||
		isDatePrefixedCounterPair(recVal, liveVal, opts) ||
		isExactClockShortTimePair(recVal, liveVal, opts) ||
		isExactClockRelativeDaysPair(recVal, liveVal, opts) {
		if opts.IndexIncomplete {
			return VerdictUnclear, KindNone, "origin index is incomplete"
		}
		return VerdictUnclear, KindNone, "calendar period matches recording and live clocks"
	}
	if opts.FieldName != "" &&
		isValidTimezoneOrOffset(recVal) && isValidTimezoneOrOffset(liveVal) &&
		isTimezoneFieldName(opts.FieldName) {
		if opts.IndexIncomplete {
			return VerdictUnclear, KindNone, "origin index is incomplete"
		}
		return VerdictUnclear, KindNone, "timezone or utc offset value"
	}

	if isCountdownSecondsFieldName(opts.FieldName) && isCountdownSecondsPair(recVal, liveVal) {
		if opts.IndexIncomplete {
			return VerdictUnclear, KindNone, "origin index is incomplete"
		}
		return VerdictUnclear, KindNone, "remaining countdown seconds"
	}

	// (7) Plain numbers stay VerdictDifferent, except when one side is an
	// unsigned ASCII digit string paired with an equal-length hex ID/code
	// containing at least one hex letter (>= 4 chars in any field).
	if (isPlainNumber(recVal) || isPlainNumber(liveVal)) &&
		!isHexIDDigitsOnlyPair(recVal, liveVal) {
		return VerdictDifferent, KindNone, RefusalMessageWithValues(opts.FieldName, recVal, liveVal)
	}

	// (7b) Plain texts differing only in clock-matching English weekday or
	// month names (e.g. "Daily report for Friday" -> "Daily report for
	// Saturday") return VerdictUnclear before Step (8) plain-word refusal.
	if isPlainTextDifferingOnlyInClockWeekdayOrMonth(recVal, liveVal, opts) {
		if opts.IndexIncomplete {
			return VerdictUnclear, KindNone, "origin index is incomplete"
		}
		return VerdictUnclear, KindNone, "calendar period matches recording and live clocks"
	}

	// (7c) Sort, filter, and field lists (plain words joined by ':', ',', '|'
	// or with leading '+'/'-') and comparison operator changes ('price>10' ->
	// 'price<10', '>=' -> '<='): same words+signs in another order ->
	// VerdictUnclear; another word, another sign, or changed comparison
	// operator -> VerdictDifferent.
	if listV, listOK := classifySortFilterFieldListPair(recVal, liveVal); listOK {
		if listV == VerdictDifferent {
			return VerdictDifferent, KindNone, RefusalMessageWithValues(opts.FieldName, recVal, liveVal)
		}
		if opts.IndexIncomplete {
			return VerdictUnclear, KindNone, "origin index is incomplete"
		}
		return VerdictUnclear, KindNone, "reordered sort or field list"
	}

	// (8) Plain words, dotted events, plain emails, setting/limit duration
	// diffs, differing embedded currency amounts next to durations, and static
	// non-app-made values (currency, cloud regions, versions, quarters,
	// tenantA/B, delimited word-vs-number, short number lists) stay
	// VerdictDifferent; numbered identifiers stay VerdictUnclear.
	isSingleTokenHostPair := isHostIdentityFieldName(opts.FieldName) &&
		!strings.ContainsAny(recVal, " \t\r\n.,!?;:'\"()") &&
		!strings.ContainsAny(liveVal, " \t\r\n.,!?;:'\"()")
	if durTextClass == durationTextSetting ||
		(!bothJSONText && hasDifferingEmbeddedCurrencyAmount(recVal, liveVal)) ||
		(isStrictPlainWords(recVal) && isStrictPlainWords(liveVal) && !isSingleTokenHostPair) ||
		(!opts.CutPiece && isCodeReplacedBySingleCaseWordPair(recVal, liveVal)) ||
		isDottedEventPair(recVal, liveVal) ||
		isStrictPlainWordEmailPair(recVal, liveVal) ||
		isStaticEntityOrCodePair(recVal, liveVal) {
		return VerdictDifferent, KindNone, RefusalMessageWithValues(opts.FieldName, recVal, liveVal)
	}

	// (9) Structured embedded payloads (JSON text, JWT, Base64 JSON / text):
	// return VerdictDifferent ONLY when an embedded leaf is VerdictDifferent
	// (known value, plain word, plain number, valid IBAN, or key/schema diff).
	// A new unknown ID inside nested JSON, Base64 JSON, or JWT sub returns
	// VerdictUnclear.
	if depth < 4 && len(recVal) <= maxVerdictScanLen && len(liveVal) <= maxVerdictScanLen {
		if bothJSONText {
			if jsonTextHasDifferentLeaf(recVal, liveVal, opts, false, false, depth+1) {
				return VerdictDifferent, KindNone, RefusalMessageWithValues(opts.FieldName, recVal, liveVal)
			}
		} else if looksLikeJWT(recVal) && looksLikeJWT(liveVal) {
			if jwtPairHasDifferentClaim(recVal, liveVal, opts, rotated, depth+1) {
				return VerdictDifferent, KindNone, RefusalMessageWithValues(opts.FieldName, recVal, liveVal)
			}
		} else if len(recVal) <= MaxJWTLen && len(liveVal) <= MaxJWTLen {
			if base64PayloadHasDifferentLeaf(recVal, liveVal, opts, rotated, depth+1) {
				return VerdictDifferent, KindNone, RefusalMessageWithValues(opts.FieldName, recVal, liveVal)
			}
		}
	}

	// (10) Incomplete origin index (after ruling out known, IBAN, plain
	// numbers, and plain words).
	if opts.IndexIncomplete {
		return VerdictUnclear, KindNone, "origin index is incomplete"
	}

	// (11) Fallback is ALWAYS VerdictUnclear (never VerdictDifferent).
	return VerdictUnclear, KindNone, "unrecognized changing value"
}

// singleCaseASCIIWord reports whether s is 2..128 ASCII letters all in one
// case, returning 1 for all-lowercase or 2 for all-uppercase.
func singleCaseASCIIWord(s string) (uint8, bool) {
	if len(s) < 2 || len(s) > 128 {
		return 0, false
	}
	allLower, allUpper := true, true
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z':
			allUpper = false
		case c >= 'A' && c <= 'Z':
			allLower = false
		default:
			return 0, false
		}
	}
	if allLower {
		return 1, true
	}
	if allUpper {
		return 2, true
	}
	return 0, false
}

// isHexContainerID12Or64 reports whether s is a 12- or 64-character hex
// container ID (either case, containing at least one digit and one hex letter).
func isHexContainerID12Or64(s string) bool {
	if len(s) != 12 && len(s) != 64 {
		return false
	}
	hasDigit, hasAlpha := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			hasDigit = true
		case (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F'):
			hasAlpha = true
		default:
			return false
		}
	}
	return hasDigit && hasAlpha
}

// codeToSingleCaseWordDiffers reports whether a single contiguous alphanumeric
// code token ([A-Za-z0-9], length 2..128, no separators and not a 12- or
// 64-character hex container ID) was replaced by a pure single-case ASCII word
// where either (a) the code contains letters and never uses the word's letter
// case, or (b) the two tokens differ in length by more than 2 characters.
func codeToSingleCaseWordDiffers(code, word string) bool {
	wCase, ok := singleCaseASCIIWord(word)
	if !ok || len(code) < 2 || len(code) > 128 {
		return false
	}
	if _, wordAlso := singleCaseASCIIWord(code); wordAlso {
		return false
	}
	var hasUpper, hasLower, hasDigit bool
	for i := 0; i < len(code); i++ {
		c := code[i]
		switch {
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= '0' && c <= '9':
			hasDigit = true
		default:
			return false
		}
	}
	if !hasUpper && !hasLower && !hasDigit {
		return false
	}
	if isHexContainerID12Or64(code) {
		return false
	}
	condA := (hasUpper || hasLower) &&
		((wCase == 1 && !hasLower) || (wCase == 2 && !hasUpper))
	diff := len(code) - len(word)
	if diff < 0 {
		diff = -diff
	}
	condB := diff > 2
	return condA || condB
}

func isCodeReplacedBySingleCaseWordPair(recVal, liveVal string) bool {
	return codeToSingleCaseWordDiffers(recVal, liveVal) ||
		codeToSingleCaseWordDiffers(liveVal, recVal)
}

func isUnsignedNumber(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	digits := 0
	dots := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			digits++
		} else if c == '.' {
			dots++
			if dots > 1 {
				return false
			}
		} else {
			return false
		}
	}
	return digits > 0
}

func isPlainNumber(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	i := 0
	hasSign := false
	if s[0] == '+' || s[0] == '-' {
		hasSign = true
		i = 1
	}
	if i >= len(s) {
		return false
	}
	firstDigit := s[i]
	digits := 0
	dots := 0
	for ; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			digits++
		} else if c == '.' {
			dots++
			if dots > 1 {
				return false
			}
		} else {
			return false
		}
	}
	if digits == 0 {
		return false
	}
	if dots == 0 && digits >= 15 && digits <= 19 && firstDigit != '0' {
		return false
	}
	return digits <= 14 || hasSign || dots == 1 || firstDigit == '0'
}

func isMeasuredNumberValue(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	if s[0] == '+' || s[0] == '-' {
		return false
	}
	digits := 0
	dots := 0
	i := 0
	for ; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			digits++
		} else if c == '.' {
			dots++
			if dots > 1 {
				return false
			}
		} else if c == 'e' || c == 'E' {
			break
		} else {
			return false
		}
	}
	if digits == 0 {
		return false
	}
	if i == len(s) {
		return true
	}
	// Exponent part: e/E [+-] digits
	i++
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		i++
	}
	expDigits := 0
	for ; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
		expDigits++
	}
	return expDigits > 0 && expDigits <= 4
}

func isFinancialAmountFieldName(fieldName string) bool {
	leaf := leafFieldName(fieldName)
	if leaf == "" {
		return false
	}
	if idx := strings.LastIndexByte(leaf, ':'); idx >= 0 && idx+1 < len(leaf) {
		leaf = leaf[idx+1:]
	}
	words := splitIdentifierWords(leaf)
	if len(words) == 0 {
		return false
	}
	last := words[len(words)-1]
	if last == "id" || last == "ids" || last == "uuid" || last == "guid" {
		return false
	}
	for _, w := range words {
		switch w {
		case "amount", "balance", "price", "total", "value", "delta":
			return true
		}
	}
	return false
}

func isSigned15To19Digits(s string) bool {
	if len(s) < 16 || len(s) > 20 {
		return false
	}
	if s[0] != '-' && s[0] != '+' {
		return false
	}
	if s[1] == '0' {
		return false
	}
	return isAllDigits(s[1:])
}

func isAllowedCodeQualifierWord(w string) bool {
	switch w {
	case "otp", "verification", "verify", "auth", "authentication", "login", "security",
		"confirm", "confirmation", "sms", "email", "mfa", "2fa", "totp", "twofactor",
		"access", "pass", "reset", "recovery", "activation", "invite", "captcha":
		return true
	}
	return false
}

func isAllowedCodeQualifierTail(words []string) bool {
	n := len(words)
	if n == 0 {
		return false
	}
	if isAllowedCodeQualifierWord(words[n-1]) {
		return true
	}
	if n >= 2 && words[n-2] == "one" && words[n-1] == "time" {
		return true
	}
	if n >= 2 && words[n-2] == "two" && words[n-1] == "factor" {
		return true
	}
	if n >= 2 && words[n-1] == "password" && (words[n-2] == "reset" || words[n-2] == "forgot") {
		return true
	}
	return n >= 2 && words[n-2] == "2" && words[n-1] == "fa"
}

func isAllowedBareCodeDotPrefix(prevWords []string) bool {
	if len(prevWords) == 0 {
		return false
	}
	last := prevWords[len(prevWords)-1]
	// Single-letter SQL table aliases (e.g. t.code, u.code) and short letter+digit
	// table aliases (e.g. t1.code, u0.code).
	if len(last) >= 1 && len(last) <= 3 && last[0] >= 'a' && last[0] <= 'z' &&
		(len(last) == 1 || isAllDigits(last[1:])) {
		return true
	}
	switch last {
	case "body", "data", "payload", "req", "request", "params", "param",
		"query", "form", "input", "args", "arg", "user", "users",
		"member", "session", "challenge", "token",
		"record", "row", "entry", "msg", "message",
		"json", "xml", "doc", "root", "obj", "object",
		"fields", "field", "values", "value", "meta", "context", "ctx",
		"details", "info":
		return true
	}
	return false
}

func splitCodeFieldSegments(fieldName string) (leafSeg, prevSeg string, dotQualified, ok bool) {
	s := strings.TrimSpace(stripArraySubscripts(fieldName))
	if s == "" {
		return "", "", false, false
	}
	if strings.ContainsAny(s, ":/") {
		rawSegs := strings.FieldsFunc(s, func(r rune) bool { return r == ':' || r == '/' })
		kept := make([]string, 0, len(rawSegs))
		for _, seg := range rawSegs {
			seg = strings.TrimSpace(seg)
			if seg == "" {
				continue
			}
			kept = append(kept, seg)
		}
		for len(kept) > 0 && isDelimitedKeyIDSegment(kept[len(kept)-1]) {
			kept = kept[:len(kept)-1]
		}
		if len(kept) == 0 {
			return "", "", false, false
		}
		leafSeg = kept[len(kept)-1]
		if len(kept) >= 2 {
			prevSeg = kept[len(kept)-2]
		}
		if dot := strings.LastIndexByte(leafSeg, '.'); dot >= 0 && dot+1 < len(leafSeg) {
			prevSeg = leafSeg[:dot]
			leafSeg = leafSeg[dot+1:]
			dotQualified = true
		}
		return leafSeg, prevSeg, dotQualified, true
	}
	leafSeg = s
	if dot := strings.LastIndexByte(s, '.'); dot >= 0 && dot+1 < len(s) {
		prevSeg = s[:dot]
		leafSeg = s[dot+1:]
		dotQualified = true
	}
	return leafSeg, prevSeg, dotQualified, true
}

func stripArraySubscripts(s string) string {
	if strings.IndexByte(s, '[') < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	inBracket := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '[':
			inBracket = true
		case ']':
			inBracket = false
		default:
			if !inBracket {
				b.WriteByte(s[i])
			}
		}
	}
	return b.String()
}

func isDelimitedKeyIDSegment(seg string) bool {
	if seg == "" {
		return true
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if c == '@' || c == '+' || (c >= '0' && c <= '9') {
			return true
		}
	}
	return false
}

// isNumericCodeFieldName reports whether fieldName names an allow-listed
// one-time / verification / captcha / auth / trace code field. Bare "code" or
// "code" immediately preceded by an allow-listed auth/OTP qualifier matches,
// while postal, pin, sort, hsn, merchant, company, result, status, country,
// currency, product, error, zip, area, promo, coupon, and discount codes stay
// refused.
func isNumericCodeFieldName(fieldName string) bool {
	leafSeg, prevSeg, dotQualified, ok := splitCodeFieldSegments(fieldName)
	if !ok {
		return false
	}
	leafWords := splitIdentifierWords(leafSeg)
	if len(leafWords) == 0 {
		return false
	}
	last := leafWords[len(leafWords)-1]
	switch last {
	case "otp", "totp", "passcode", "captcha", "vcode", "smscode",
		"verifycode", "authcode", "verification", "verify", "stan", "trace":
		return true
	case "password":
		return len(leafWords) >= 3 && leafWords[len(leafWords)-3] == "one" && leafWords[len(leafWords)-2] == "time"
	case "codes":
		return len(leafWords) >= 2 && leafWords[len(leafWords)-2] == "captcha"
	case "token":
		if isStoredEntityTokenField(leafWords) {
			return false
		}
		if len(leafWords) == 1 && prevSeg != "" {
			prevWords := splitIdentifierWords(prevSeg)
			if len(prevWords) > 0 && isStoredEntityTokenField(prevWords[len(prevWords)-1:]) {
				return false
			}
		}
		return true
	case "code":
		if len(leafWords) == 1 {
			if prevSeg == "" {
				return true
			}
			prevWords := splitIdentifierWords(prevSeg)
			return isAllowedCodeQualifierTail(prevWords) ||
				(dotQualified && isAllowedBareCodeDotPrefix(prevWords))
		}
		return isAllowedCodeQualifierTail(leafWords[:len(leafWords)-1])
	}
	return false
}

// isNumericNonceFieldName reports whether fieldName names a numeric nonce or
// random field (nonce, random, msg_random, MsgRandom, etc.) accepting 1..14
// digits of any length.
func isNumericNonceFieldName(fieldName string) bool {
	leafSeg, _, _, ok := splitCodeFieldSegments(fieldName)
	if !ok {
		return false
	}
	leafWords := splitIdentifierWords(leafSeg)
	if len(leafWords) == 0 {
		return false
	}
	last := leafWords[len(leafWords)-1]
	if last != "nonce" && last != "random" && strings.ToLower(leafSeg) != "msgrandom" {
		return false
	}
	for _, w := range leafWords[:len(leafWords)-1] {
		switch w {
		case "min", "max", "limit", "count", "size", "len", "length":
			return false
		}
	}
	return true
}

func isMeasuredDisqualifierWord(w string) bool {
	switch w {
	case "max", "min", "limit", "target", "threshold", "budget", "quota",
		"allowed", "default", "booking", "meeting", "video", "audio",
		"trial", "loan", "session", "lock", "ban", "course", "subscription":
		return true
	}
	return false
}

func isMeasuredGenericUnitDisqualifierWord(w string) bool {
	if isMeasuredDisqualifierWord(w) {
		return true
	}
	switch w {
	case "timeout", "ttl", "interval", "delay", "backoff", "retry", "retries",
		"window", "expire", "expiry", "expiration", "sleep", "keepalive",
		"debounce", "throttle", "poll", "heartbeat", "price", "amount":
		return true
	}
	return false
}

func isMeasuredExternalQualifierWord(w string) bool {
	switch w {
	case "memory", "mem", "heap", "v8", "node", "process", "rss", "runtime":
		return true
	}
	return false
}

func isMeasuredMemoryQualifierWord(w string) bool {
	switch w {
	case "used", "free", "rss", "heap", "resident", "process", "runtime",
		"node", "jvm", "go", "sys", "system", "alloc", "allocated":
		return true
	}
	return false
}

func isMeasuredLoadQualifierWord(w string) bool {
	switch w {
	case "cpu", "system", "sys", "os", "host", "node", "server", "avg", "average":
		return true
	}
	return false
}

func isMeasuredTimeBaseWord(w string) bool {
	switch w {
	case "duration", "elapsed", "latency", "took", "rtt", "uptime":
		return true
	}
	return false
}

func hasUnder10IntegerDigits(s string) bool {
	i := 0
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		i++
	}
	digits := 0
	for ; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			break
		}
		digits++
	}
	return digits > 0 && digits < 10
}

func isMeasuredTimeUnitWord(w string) bool {
	switch w {
	case "ms", "millis", "millisecond", "milliseconds",
		"ns", "nanos", "nanosecond", "nanoseconds",
		"us", "micros", "microsecond", "microseconds",
		"s", "sec", "secs", "second", "seconds":
		return true
	}
	return false
}

func isMeasuredSizeUnitWord(w string) bool {
	switch w {
	case "bytes", "kb", "mb":
		return true
	}
	return false
}

func isMeasuredMemoryBaseWord(w string) bool {
	switch w {
	case "rss", "heap", "memory", "mem", "external":
		return true
	}
	return false
}

func isMeasuredOneWordTimeName(w string) bool {
	switch w {
	case "responsetime", "costtime", "executiontime", "processingtime",
		"processtime", "elapsedtime", "runtime", "querytime":
		return true
	}
	return false
}

func isMeasuredOneWordMemoryName(w string) bool {
	switch w {
	case "heapused", "heaptotal", "heapalloc", "heapinuse", "arraybuffers",
		"memoryused", "memoryusage", "memused", "memusage", "memoryrss", "memrss":
		return true
	}
	return false
}

func isMeasuredOneWordLoadName(w string) bool {
	switch w {
	case "loadavg", "loadaverage", "cpuload", "systemload", "sysload",
		"load1", "load5", "load15", "load1m", "load5m", "load15m",
		"loadavg1", "loadavg5", "loadavg15":
		return true
	}
	return false
}

func isMeasuredLoadWindowWord(w string) bool {
	switch w {
	case "1", "5", "15", "1m", "5m", "15m":
		return true
	}
	return false
}

func isTakenTimePrefixWord(w string) bool {
	switch w {
	case "time", "ms", "ns", "us", "sec", "secs", "second", "seconds",
		"millis", "millisecond", "milliseconds",
		"micros", "microsecond", "microseconds",
		"nanos", "nanosecond", "nanoseconds",
		"min", "mins", "minute", "minutes", "hour", "hours":
		return true
	}
	return false
}

// isMeasuredNumberFieldName reports whether fieldName denotes a measured
// runtime duration, latency, elapsed/execution/response/cost time, *_ms/*_ns/
// *_us timing metric, memory usage, or system/CPU load metric, rejecting
// threshold/config/domain qualifiers and requiring a fractional/exponent value
// for AWS-style camelCase DurationSeconds.
func isMeasuredNumberFieldName(fieldName, recVal, liveVal string) bool {
	leaf := leafFieldName(fieldName)
	if leaf == "" {
		return false
	}
	if idx := strings.LastIndexByte(leaf, ':'); idx >= 0 && idx+1 < len(leaf) {
		leaf = leaf[idx+1:]
	}
	// AWS STS DurationSeconds (camelCase/PascalCase without separator) is
	// measured ONLY when at least one side has a fractional or exponent form.
	if strings.EqualFold(leaf, "durationseconds") {
		return strings.ContainsAny(recVal, ".eE") || strings.ContainsAny(liveVal, ".eE")
	}
	words := splitIdentifierWords(leaf)
	if len(words) == 0 {
		return false
	}
	n := len(words)
	last := words[n-1]
	// Two timestamps (10/13/16/19-digit epochs, fractional epochs, compact
	// dates) go to the clock and known rules first, never to measured numbers,
	// except 10-digit nanosecond durations (~1s Go time.Duration) under
	// *_time_ns / *_time_nanos fields (which caller already screened against
	// recent 10/13-digit epochs).
	if len(recVal) >= 8 && len(liveVal) >= 8 && looksLikeTimestampPair(recVal, liveVal) {
		isNano10Duration := len(recVal) == 10 && len(liveVal) == 10 && n >= 3 && words[n-2] == "time" &&
			(last == "ns" || last == "nanos" || last == "nanosecond" || last == "nanoseconds")
		if !isNano10Duration {
			return false
		}
	}
	// Any plain non-timestamp number in a field ending in _time / Time, or
	// "taken" as the whole name or directly after "time" or a time unit, is
	// treated as a measured duration (handling Go time.Duration nanoseconds
	// >= 1 s while leaving epoch timestamp pairs to clock/known rules). Bare
	// "time" requires a decimal point or exponent under 10 integer digits so
	// integer "time" stays refused.
	isAllowedTaken := last == "taken" && (n == 1 || isTakenTimePrefixWord(words[n-2]))
	if isAllowedTaken || (last == "time" && n >= 2) {
		return true
	} else if last == "time" && n == 1 {
		if hasUnder10IntegerDigits(recVal) && hasUnder10IntegerDigits(liveVal) {
			return strings.ContainsAny(recVal, ".eE") || strings.ContainsAny(liveVal, ".eE")
		}
	}
	coreStart := -1
	switch {
	case isMeasuredTimeBaseWord(last) || last == "rss" ||
		isMeasuredOneWordTimeName(last) || isMeasuredOneWordMemoryName(last) ||
		isMeasuredOneWordLoadName(last):
		coreStart = n - 1
	case last == "external":
		if n == 1 {
			coreStart = 0
		} else if isMeasuredExternalQualifierWord(words[n-2]) {
			coreStart = n - 2
		}
	case last == "memory":
		if n == 1 {
			coreStart = 0
		} else if isMeasuredMemoryQualifierWord(words[n-2]) {
			coreStart = n - 2
		}
	case last == "load":
		if n == 1 {
			coreStart = 0
		} else if isMeasuredLoadQualifierWord(words[n-2]) {
			coreStart = n - 2
		}
	case n >= 2 && words[n-2] == "load" && (last == "avg" || last == "average" || isMeasuredLoadWindowWord(last)):
		coreStart = n - 2
	case n >= 3 && words[n-3] == "load" && (words[n-2] == "avg" || words[n-2] == "average") && isMeasuredLoadWindowWord(last):
		coreStart = n - 3
	case n >= 2 && (words[n-2] == "memory" || words[n-2] == "mem") && (last == "used" || last == "usage" || last == "rss"):
		coreStart = n - 2
	case n >= 2 && words[n-2] == "heap" && (last == "used" || last == "total" || last == "alloc" || last == "inuse"):
		coreStart = n - 2
	case n >= 3 && words[n-3] == "heap" && words[n-2] == "in" && last == "use":
		coreStart = n - 3
	case n >= 2 && words[n-2] == "array" && last == "buffers":
		coreStart = n - 2
	case n >= 2 && isMeasuredTimeUnitWord(last):
		if last == "us" {
			switch words[n-2] {
			case "duration", "latency", "rtt", "time", "elapsed":
				coreStart = n - 2
			default:
				if isMeasuredOneWordTimeName(words[n-2]) {
					coreStart = n - 2
				}
			}
		} else if isMeasuredTimeBaseWord(words[n-2]) || isMeasuredOneWordTimeName(words[n-2]) {
			coreStart = n - 2
		} else if n >= 3 && words[n-2] == "time" {
			return true
		} else if last == "ms" || last == "ns" {
			if words[n-2] == "quantity" || words[n-2] == "page" || words[n-2] == "offset" {
				return false
			}
			for i := 0; i < n-1; i++ {
				if isMeasuredGenericUnitDisqualifierWord(words[i]) {
					return false
				}
				if words[i] == "keep" && i+1 < n-1 && words[i+1] == "alive" {
					return false
				}
			}
			return true
		}
	case n >= 2 && isMeasuredSizeUnitWord(last):
		if isMeasuredMemoryBaseWord(words[n-2]) || isMeasuredOneWordMemoryName(words[n-2]) {
			if words[n-2] == "external" && n >= 3 && !isMeasuredExternalQualifierWord(words[n-3]) {
				return false
			}
			coreStart = n - 2
		} else if n >= 3 && (((words[n-3] == "memory" || words[n-3] == "mem") && (words[n-2] == "used" || words[n-2] == "usage" || words[n-2] == "rss")) ||
			(words[n-3] == "heap" && (words[n-2] == "used" || words[n-2] == "total" || words[n-2] == "alloc" || words[n-2] == "inuse")) ||
			(words[n-3] == "array" && words[n-2] == "buffers")) {
			coreStart = n - 3
		}
	}
	if coreStart < 0 {
		// One-word glued form with a unit suffix (e.g. responsetimems, costtimems).
		low := strings.ToLower(leaf)
		for _, suf := range []string{"milliseconds", "microseconds", "nanoseconds", "seconds", "millis", "micros", "nanos", "secs", "sec", "ms", "us", "ns"} {
			if strings.HasSuffix(low, suf) {
				stem := low[:len(low)-len(suf)]
				if isMeasuredOneWordTimeName(stem) {
					return true
				}
			}
		}
		for _, suf := range []string{"bytes", "kb", "mb"} {
			if strings.HasSuffix(low, suf) {
				stem := low[:len(low)-len(suf)]
				if isMeasuredOneWordMemoryName(stem) {
					return true
				}
			}
		}
		return false
	}
	for i := 0; i < coreStart; i++ {
		if isMeasuredDisqualifierWord(words[i]) {
			return false
		}
	}
	return true
}

func exactLeafFieldName(fieldName string) string {
	s := strings.TrimSpace(fieldName)
	if s == "" {
		return ""
	}
	if strings.HasSuffix(s, "]") {
		if open := strings.LastIndexByte(s, '['); open >= 0 {
			inner := strings.TrimSpace(s[open+1 : len(s)-1])
			if inner == "" || isAllDigits(inner) {
				s = strings.TrimSpace(s[:open])
				if idx := strings.LastIndexAny(s, "./:"); idx >= 0 {
					s = s[idx+1:]
				}
			} else {
				s = inner
			}
		}
	} else if idx := strings.LastIndexAny(s, "./:"); idx >= 0 {
		s = s[idx+1:]
	}
	s = strings.TrimSpace(s)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') ||
		(s[0] == '\'' && s[len(s)-1] == '\'') ||
		(s[0] == '`' && s[len(s)-1] == '`')) {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

// isProcessIDFieldName reports whether the leaf field or key name of fieldName
// is an exact OS process or thread identifier name ("pid", "processid",
// "process_id", "process-id", "threadid", "thread_id", "thread-id",
// "ppid", "parentpid", "parent_pid", or "parent-pid", case-insensitive),
// stripping dot/slash/colon/bracket prefixes and surrounding quotes.
func isProcessIDFieldName(fieldName string) bool {
	s := exactLeafFieldName(fieldName)
	if len(s) < 3 || len(s) > 10 {
		return false
	}
	switch strings.ToLower(s) {
	case "pid", "processid", "process_id", "process-id",
		"threadid", "thread_id", "thread-id",
		"ppid", "parentpid", "parent_pid", "parent-pid":
		return true
	}
	return false
}

// isClientPortFieldName reports whether the leaf field or key name of
// fieldName is an exact ephemeral client/peer/source/local port name
// (remote_port, remotePort, client_port, clientPort, peer_port, peerPort,
// src_port, srcPort, source_port, sourcePort, local_port, localPort, and
// hyphen variants, case-insensitive). Bare "port", "server_port",
// "listen_port", and "db_port" stay false.
func isClientPortFieldName(fieldName string) bool {
	s := exactLeafFieldName(fieldName)
	if len(s) < 7 || len(s) > 12 {
		return false
	}
	switch strings.ToLower(s) {
	case "remote_port", "remoteport", "remote-port",
		"client_port", "clientport", "client-port",
		"peer_port", "peerport", "peer-port",
		"src_port", "srcport", "src-port",
		"source_port", "sourceport", "source-port",
		"local_port", "localport", "local-port":
		return true
	}
	return false
}

// isValidClientPort reports whether s is a plain unpadded integer in the
// non-well-known TCP/UDP port range 1024..65535.
func isValidClientPort(s string) bool {
	if len(s) < 4 || len(s) > 5 || s[0] == '0' || !isAllDigits(s) {
		return false
	}
	n, err := strconv.Atoi(s)
	return err == nil && n >= 1024 && n <= 65535
}

// isHostIdentityFieldName reports whether the leaf field name is an explicit
// host, node, or instance identity field whose plain-letter machine names
// (e.g. "devbox" -> "builder") should be judged as VerdictUnclear when neither
// value is known or inbound.
func isHostIdentityFieldName(fieldName string) bool {
	s := exactLeafFieldName(fieldName)
	if len(s) < 4 || len(s) > 13 {
		return false
	}
	switch strings.ToLower(s) {
	case "host", "hostname", "host_name", "host-name",
		"node", "nodename", "node_name", "node-name",
		"instance", "instancename", "instance_name", "instance-name":
		return true
	}
	return false
}

// isThreadWorkerFieldName reports whether the leaf field name is an explicit
// thread or worker pool label field.
func isThreadWorkerFieldName(fieldName string) bool {
	s := exactLeafFieldName(fieldName)
	if len(s) < 6 || len(s) > 11 {
		return false
	}
	switch strings.ToLower(s) {
	case "thread", "threadname", "thread_name", "thread-name",
		"worker", "workername", "worker_name", "worker-name",
		"workerid", "worker_id", "worker-id":
		return true
	}
	return false
}

// isThreadWorkerPoolLabelPair reports whether recVal and liveVal share the
// exact same non-numeric prefix (>= 3 chars containing at least one ASCII
// letter and ending in a non-digit) and differ only in a short trailing
// unsigned integer (1..5 ASCII digits), e.g. "http-nio-8080-exec-1" vs
// "http-nio-8080-exec-2".
func isThreadWorkerPoolLabelPair(recVal, liveVal string) bool {
	if recVal == liveVal || len(recVal) < 4 || len(liveVal) < 4 ||
		len(recVal) > 128 || len(liveVal) > 128 {
		return false
	}
	rCut := len(recVal)
	for rCut > 0 && recVal[rCut-1] >= '0' && recVal[rCut-1] <= '9' {
		rCut--
	}
	lCut := len(liveVal)
	for lCut > 0 && liveVal[lCut-1] >= '0' && liveVal[lCut-1] <= '9' {
		lCut--
	}
	rDigits := len(recVal) - rCut
	lDigits := len(liveVal) - lCut
	if rDigits < 1 || rDigits > 5 || lDigits < 1 || lDigits > 5 {
		return false
	}
	if rCut != lCut || rCut < 3 || recVal[:rCut] != liveVal[:lCut] {
		return false
	}
	hasLetter := false
	for i := 0; i < rCut; i++ {
		c := recVal[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			hasLetter = true
			break
		}
	}
	return hasLetter
}

// isCountdownSecondsFieldName reports whether the leaf field name is an
// explicit remaining-time countdown field in seconds (such as expires_in,
// ttl, remaining_seconds, seconds_left, *_expires_in, *_ttl_seconds),
// excluding configuration/limit names (max_*, default_*, config_*, etc.).
func isCountdownSecondsFieldName(fieldName string) bool {
	s := exactLeafFieldName(fieldName)
	if len(s) < 3 {
		return false
	}
	switch strings.ToLower(s) {
	case "expires_in", "expiresin", "expires-in",
		"ttl",
		"remaining_seconds", "remainingseconds", "remaining-seconds",
		"remaining_sec", "remainingsec", "remaining-sec",
		"seconds_left", "secondsleft", "seconds-left",
		"secs_left", "secsleft", "secs-left":
		return true
	}
	words := splitIdentifierWords(s)
	n := len(words)
	if n == 0 {
		return false
	}
	for _, w := range words {
		switch w {
		case "max", "min", "limit", "default", "configured", "config", "policy", "target", "threshold", "budget", "quota", "cap":
			return false
		}
	}
	switch {
	case n >= 2 && words[n-2] == "expires" && words[n-1] == "in":
		return true
	case n >= 3 && words[n-3] == "expires" && words[n-2] == "in" &&
		(words[n-1] == "sec" || words[n-1] == "secs" || words[n-1] == "second" || words[n-1] == "seconds"):
		return true
	case n >= 2 && words[n-2] == "ttl" &&
		(words[n-1] == "sec" || words[n-1] == "secs" || words[n-1] == "second" || words[n-1] == "seconds"):
		return true
	}
	return false
}

// isCountdownSecondsPair reports whether recVal and liveVal are positive
// integer countdown values within 60 seconds and at most 20% of the larger
// value apart, excluding round 15-second / minute configuration multiples
// (such as 30 -> 60, 30 -> 45, 90 -> 120, 300 -> 360, or 3600 -> 7200).
func isCountdownSecondsPair(recVal, liveVal string) bool {
	if len(recVal) < 1 || len(recVal) > 10 || len(liveVal) < 1 || len(liveVal) > 10 {
		return false
	}
	if recVal[0] == '0' || liveVal[0] == '0' || !isAllDigits(recVal) || !isAllDigits(liveVal) {
		return false
	}
	r, err1 := strconv.ParseInt(recVal, 10, 64)
	l, err2 := strconv.ParseInt(liveVal, 10, 64)
	if err1 != nil || err2 != nil || r < 1 || l < 1 {
		return false
	}
	if r%15 == 0 && l%15 == 0 {
		return false
	}
	diff := r - l
	maxVal := r
	if diff < 0 {
		diff = -diff
		maxVal = l
	}
	return diff >= 1 && diff <= 60 && diff*5 <= maxVal
}

// isTimezoneFieldName reports whether fieldName denotes a timezone or UTC
// offset field (tz, timezone, time_zone, utc_offset, timezone_offset,
// time_zone_offset, tz_offset, gmt_offset). A bare "offset" stays false.
func isTimezoneFieldName(fieldName string) bool {
	leaf := leafFieldName(fieldName)
	if leaf == "" {
		return false
	}
	if idx := strings.LastIndexByte(leaf, ':'); idx >= 0 && idx+1 < len(leaf) {
		leaf = leaf[idx+1:]
	}
	switch strings.ToLower(leaf) {
	case "utcoffset", "timezoneoffset", "tzoffset", "gmtoffset":
		return true
	}
	words := splitIdentifierWords(leaf)
	n := len(words)
	if n == 0 {
		return false
	}
	last := words[n-1]
	if last == "tz" || last == "timezone" {
		return true
	}
	if n >= 2 && words[n-2] == "time" && last == "zone" {
		return true
	}
	if last == "offset" {
		if n >= 2 && (words[n-2] == "utc" || words[n-2] == "gmt" || words[n-2] == "tz" || words[n-2] == "timezone") {
			return true
		}
		if n >= 3 && words[n-3] == "time" && words[n-2] == "zone" {
			return true
		}
	}
	return false
}

var validTimezoneAbbrevs = map[string]bool{
	"UTC": true, "GMT": true, "EST": true, "EDT": true, "CST": true, "CDT": true,
	"MST": true, "MDT": true, "PST": true, "PDT": true, "AKST": true, "AKDT": true,
	"HST": true, "AST": true, "ADT": true, "NST": true, "NDT": true, "IST": true,
	"CET": true, "CEST": true, "EET": true, "EEST": true, "WET": true, "WEST": true,
	"BST": true, "JST": true, "KST": true, "AEST": true, "AEDT": true, "ACST": true,
	"ACDT": true, "AWST": true, "SGT": true, "HKT": true, "PHT": true, "MSK": true,
	"BRT": true, "ART": true, "NZST": true, "NZDT": true, "WAT": true, "CAT": true,
	"EAT": true, "SAST": true, "PKT": true, "WIB": true, "WITA": true, "WIT": true,
	"ICT": true, "TRT": true, "GST": true, "KSA": true, "IRST": true, "AFT": true,
	"NPT": true, "BDT": true, "MMT": true, "COT": true, "PET": true, "CLT": true,
	"CLST": true, "VET": true, "BOT": true, "PYT": true, "UYT": true,
}

func isValidUTCOffsetClockStr(s string) bool {
	if len(s) < 2 || (s[0] != '+' && s[0] != '-') {
		return false
	}
	rest := s[1:]
	switch len(rest) {
	case 1:
		return isASCIIDigitByte(rest[0])
	case 2:
		if !isAllDigits(rest) {
			return false
		}
		hh := int(rest[0]-'0')*10 + int(rest[1]-'0')
		return hh <= 14
	case 4:
		if !isAllDigits(rest) {
			return false
		}
		hh := int(rest[0]-'0')*10 + int(rest[1]-'0')
		mm := int(rest[2]-'0')*10 + int(rest[3]-'0')
		return hh <= 14 && mm <= 59 && (hh < 14 || mm == 0)
	case 5:
		if rest[2] != ':' || !isAllDigits(rest[:2]) || !isAllDigits(rest[3:]) {
			return false
		}
		hh := int(rest[0]-'0')*10 + int(rest[1]-'0')
		mm := int(rest[3]-'0')*10 + int(rest[4]-'0')
		return hh <= 14 && mm <= 59 && (hh < 14 || mm == 0)
	}
	return false
}

func isValidIANAZoneName(s string) bool {
	slash := strings.IndexByte(s, '/')
	if slash <= 0 || slash+1 >= len(s) {
		return false
	}
	area := s[:slash]
	loc := s[slash+1:]
	switch area {
	case "Africa", "America", "Antarctica", "Arctic", "Asia", "Atlantic",
		"Australia", "Europe", "Indian", "Pacific", "Etc", "US", "Canada":
	default:
		return false
	}
	if len(loc) == 0 || loc[0] < 'A' || loc[0] > 'Z' {
		return false
	}
	if strings.HasSuffix(loc, "/") || strings.Contains(loc, "//") {
		return false
	}
	for i := 0; i < len(loc); i++ {
		c := loc[i]
		if !isASCIIAlnumByte(c) && c != '_' && c != '-' && c != '+' && c != '/' {
			return false
		}
	}
	return true
}

func isValidTimezoneOrOffset(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	if s == "Z" || s == "z" || validTimezoneAbbrevs[s] {
		return true
	}
	if isValidUTCOffsetClockStr(s) {
		return true
	}
	if len(s) >= 4 && (strings.HasPrefix(s, "UTC") || strings.HasPrefix(s, "GMT") ||
		strings.HasPrefix(s, "utc") || strings.HasPrefix(s, "gmt")) {
		if isValidUTCOffsetClockStr(s[3:]) {
			return true
		}
	}
	if isValidIANAZoneName(s) {
		return true
	}
	// Numeric minute offsets (-840..840, e.g. JS Date.getTimezoneOffset() -330, 0, 300, 240)
	// or 15-minute-aligned second offsets (-50400..50400).
	body := s
	if body[0] == '+' || body[0] == '-' {
		body = body[1:]
	}
	if len(body) >= 1 && len(body) <= 5 && isAllDigits(body) {
		if n, err := strconv.Atoi(s); err == nil {
			if n >= -840 && n <= 840 {
				return true
			}
			if n >= -50400 && n <= 50400 && n%900 == 0 {
				return true
			}
		}
	}
	return false
}

func dateArrayInt(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case int32:
		return int64(x), true
	case int16:
		return int64(x), true
	case int8:
		return int64(x), true
	case uint:
		if uint64(x) > math.MaxInt64 {
			return 0, false
		}
		return int64(x), true
	case uint64:
		if x > math.MaxInt64 {
			return 0, false
		}
		return int64(x), true
	case uint32:
		return int64(x), true
	case uint16:
		return int64(x), true
	case uint8:
		return int64(x), true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || math.Trunc(x) != x || x < -1e15 || x > 1e15 {
			return 0, false
		}
		return int64(x), true
	case float32:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f || f < -1e15 || f > 1e15 {
			return 0, false
		}
		return int64(f), true
	case json.Number:
		n, err := strconv.ParseInt(x.String(), 10, 64)
		if err != nil {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}

func parseDateArrayParts(arr []any) (y, mo, d, h, mi, sec, nsec, n int, ok bool) {
	n = len(arr)
	if n < 3 || n > 7 {
		return 0, 0, 0, 0, 0, 0, 0, 0, false
	}
	var vals [7]int64
	for i := 0; i < n; i++ {
		v, valid := dateArrayInt(arr[i])
		if !valid {
			return 0, 0, 0, 0, 0, 0, 0, 0, false
		}
		vals[i] = v
	}
	if vals[0] < 1970 || vals[0] > 2100 || vals[1] < 1 || vals[1] > 12 {
		return 0, 0, 0, 0, 0, 0, 0, 0, false
	}
	y, mo = int(vals[0]), int(vals[1])
	if vals[2] < 1 || vals[2] > int64(daysInCalendarMonth(y, mo)) {
		return 0, 0, 0, 0, 0, 0, 0, 0, false
	}
	d = int(vals[2])
	if n >= 4 {
		if vals[3] < 0 || vals[3] > 23 {
			return 0, 0, 0, 0, 0, 0, 0, 0, false
		}
		h = int(vals[3])
	}
	if n >= 5 {
		if vals[4] < 0 || vals[4] > 59 {
			return 0, 0, 0, 0, 0, 0, 0, 0, false
		}
		mi = int(vals[4])
	}
	if n >= 6 {
		if vals[5] < 0 || vals[5] > 59 {
			return 0, 0, 0, 0, 0, 0, 0, 0, false
		}
		sec = int(vals[5])
	}
	if n >= 7 {
		if vals[6] < 0 || vals[6] > 999999999 {
			return 0, 0, 0, 0, 0, 0, 0, 0, false
		}
		nsec = int(vals[6])
	}
	return y, mo, d, h, mi, sec, nsec, n, true
}

func formatDatePartsISO(y, mo, d, h, mi, sec, nsec int, withTime bool) string {
	var buf [29]byte
	buf[0] = byte('0' + (y/1000)%10)
	buf[1] = byte('0' + (y/100)%10)
	buf[2] = byte('0' + (y/10)%10)
	buf[3] = byte('0' + y%10)
	buf[4] = '-'
	buf[5] = byte('0' + mo/10)
	buf[6] = byte('0' + mo%10)
	buf[7] = '-'
	buf[8] = byte('0' + d/10)
	buf[9] = byte('0' + d%10)
	if !withTime {
		return string(buf[:10])
	}
	buf[10] = 'T'
	buf[11] = byte('0' + h/10)
	buf[12] = byte('0' + h%10)
	buf[13] = ':'
	buf[14] = byte('0' + mi/10)
	buf[15] = byte('0' + mi%10)
	buf[16] = ':'
	buf[17] = byte('0' + sec/10)
	buf[18] = byte('0' + sec%10)
	buf[19] = '.'
	v := nsec
	for i := 28; i >= 20; i-- {
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[:])
}

// FormatDateArray formats a Jackson-style integer date/datetime array
// ([Y, M, D] or [Y, M, D, h, m, s, ns], 3 to 7 valid Gregorian calendar
// integers with year in 1970..2100 and missing trailing parts defaulted to 0)
// as an ISO-8601 date ("2006-01-02") or naive ISO-8601 datetime
// ("2006-01-02T15:04:05.000000000").
func FormatDateArray(arr []any) (string, bool) {
	y, mo, d, h, mi, sec, nsec, n, ok := parseDateArrayParts(arr)
	if !ok {
		return "", false
	}
	return formatDatePartsISO(y, mo, d, h, mi, sec, nsec, n >= 4), true
}

// MatchDateArrayVerdict compares two Jackson-style integer date/datetime arrays
// (3 to 7 integers each, year in 1970..2100). When both sides are valid date
// arrays, both are normalized to the same ISO format ("2006-01-02" when both
// have length 3, or "2006-01-02T15:04:05.000000000" when either side has
// length >= 4) and judged once via MatchFieldValueVerdict. Returns
// matched=false when either side is not a valid date array.
func MatchDateArrayVerdict(rec, live []any, opts Options) (Verdict, Kind, string, bool) {
	if opts.MockReplay {
		return VerdictDifferent, KindNone, "", false
	}
	ry, rmo, rd, rh, rmi, rsec, rnsec, rn, ok1 := parseDateArrayParts(rec)
	if !ok1 {
		return VerdictDifferent, KindNone, "", false
	}
	ly, lmo, ld, lh, lmi, lsec, lnsec, ln, ok2 := parseDateArrayParts(live)
	if !ok2 {
		return VerdictDifferent, KindNone, "", false
	}
	withTime := rn >= 4 || ln >= 4
	recISO := formatDatePartsISO(ry, rmo, rd, rh, rmi, rsec, rnsec, withTime)
	liveISO := formatDatePartsISO(ly, lmo, ld, lh, lmi, lsec, lnsec, withTime)
	if recISO == liveISO {
		return VerdictAppMinted, KindTimestamp, "", true
	}
	v, k, msg := MatchFieldValueVerdict(opts.FieldName, recISO, liveISO, opts)
	return v, k, msg, true
}

// isHexIDDigitsOnlyPair reports whether one side is an unsigned ASCII digit
// string of length >= 4 and the other side has the exact same length and is
// valid ASCII hex containing at least one hex letter (a-f or A-F).
func isHexIDDigitsOnlyPair(a, b string) bool {
	return isHexDigitsOnlyPairMinLen(a, b, 4)
}

func isHexDigitsOnlyPairMinLen(a, b string, minLen int) bool {
	if len(a) < minLen || len(a) != len(b) {
		return false
	}
	isHexWithLetter := func(s string) bool {
		hasLetter := false
		for i := 0; i < len(s); i++ {
			c := s[i]
			if c >= '0' && c <= '9' {
				continue
			}
			if (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
				hasLetter = true
				continue
			}
			return false
		}
		return hasLetter
	}
	return (isAllDigits(a) && isHexWithLetter(b)) || (isAllDigits(b) && isHexWithLetter(a))
}

func isPlainAlphaWord(s string) bool {
	if len(s) == 0 {
		return false
	}
	hasNonASCII := false
	allLower, allUpper := true, true
	titleCase := s[0] >= 'A' && s[0] <= 'Z'
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 {
			hasNonASCII = true
			break
		}
		if c >= 'a' && c <= 'z' {
			allUpper = false
		} else if c >= 'A' && c <= 'Z' {
			allLower = false
			if i > 0 {
				titleCase = false
			}
		} else {
			return false
		}
	}
	if !hasNonASCII {
		return allLower || allUpper || titleCase || isPascalOrCamelWord(s)
	}
	if !utf8.ValidString(s) {
		return false
	}
	allLower, allUpper, titleCase = true, true, true
	idx := 0
	for _, r := range s {
		if !unicode.IsLetter(r) {
			return false
		}
		if unicode.IsUpper(r) {
			allLower = false
			if idx > 0 {
				titleCase = false
			}
		} else if unicode.IsLower(r) {
			allUpper = false
			if idx == 0 {
				titleCase = false
			}
		}
		idx++
	}
	return idx > 0 && (allLower || allUpper || titleCase)
}

func parseRecentEpoch10Or13(s string) (time.Time, int, bool) {
	intPart, fracPart, hasDot := strings.Cut(s, ".")
	if hasDot {
		if len(fracPart) == 0 || len(fracPart) > 9 || !isAllDigits(fracPart) {
			return time.Time{}, 0, false
		}
	}
	if len(intPart) != 10 && len(intPart) != 13 {
		return time.Time{}, 0, false
	}
	if !isAllDigits(intPart) {
		return time.Time{}, 0, false
	}
	num, err := strconv.ParseInt(intPart, 10, 64)
	if err != nil {
		return time.Time{}, 0, false
	}
	if len(intPart) == 10 {
		return time.Unix(num, 0).UTC(), 10, true
	}
	return time.UnixMilli(num).UTC(), 13, true
}

func isRecentEpoch10Or13Pair(recVal, liveVal string, opts Options) bool {
	if opts.RecordedAt.IsZero() {
		return false
	}
	rTime, rKind, ok1 := parseRecentEpoch10Or13(recVal)
	lTime, lKind, ok2 := parseRecentEpoch10Or13(liveVal)
	if !ok1 || !ok2 || rKind != lKind {
		return false
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	const maxWindow = 400 * 24 * time.Hour
	return !exceedsDuration(rTime.Sub(opts.RecordedAt), maxWindow) &&
		!exceedsDuration(lTime.Sub(now), maxWindow)
}

func isDottedEventPair(recVal, liveVal string) bool {
	if strings.IndexByte(recVal, '.') < 0 || strings.IndexByte(liveVal, '.') < 0 {
		return false
	}
	rRest, lRest := recVal, liveVal
	for i := 0; ; i++ {
		rDot := strings.IndexByte(rRest, '.')
		lDot := strings.IndexByte(lRest, '.')
		if (rDot < 0) != (lDot < 0) {
			return false
		}
		var rp, lp string
		if rDot < 0 {
			rp, lp = rRest, lRest
		} else {
			rp, lp = rRest[:rDot], lRest[:lDot]
		}
		if i == 0 && rp != lp {
			return false
		}
		if (!isPlainAlphaWord(rp) && !isStrictDelimitedAlphaPhrase(rp)) ||
			(!isPlainAlphaWord(lp) && !isStrictDelimitedAlphaPhrase(lp)) {
			return false
		}
		if rDot < 0 {
			return i >= 1
		}
		rRest = rRest[rDot+1:]
		lRest = lRest[lDot+1:]
	}
}

func hasJSONContainerPrefix(s string) bool {
	for i := 0; i < len(s); i++ {
		if !isFreeTextSpace(s[i]) {
			return s[i] == '{' || s[i] == '['
		}
	}
	return false
}

func isFreeTextSpace(c byte) bool {
	return c == ' ' || (c <= '\r' && (c == '\t' || c == '\n' || c == '\r'))
}

func isFreeTextTrimPunct(c byte) bool {
	switch c {
	case '.', ',', '!', '?', ';', ':', '\'', '"', '(', ')':
		return true
	}
	return false
}

func nextFreeTextWord(s string, pos int) (lo, hi int, hasEq bool, nextPos int, ok bool) {
	n := len(s)
	for pos < n {
		for pos < n && isFreeTextSpace(s[pos]) {
			pos++
		}
		if pos >= n {
			return 0, 0, false, n, false
		}
		start := pos
		eq := false
		for pos < n {
			c := s[pos]
			if c <= ' ' && isFreeTextSpace(c) {
				break
			}
			if c == '=' {
				eq = true
			}
			pos++
		}
		end := pos
		for start < end && isFreeTextTrimPunct(s[start]) {
			start++
		}
		for end > start && isFreeTextTrimPunct(s[end-1]) {
			end--
		}
		if start < end {
			return start, end, eq, pos, true
		}
	}
	return 0, 0, false, n, false
}

func hasAtLeastFreeTextWords(s string, need int) bool {
	pos := 0
	count := 0
	for count < need {
		_, _, _, nextPos, ok := nextFreeTextWord(s, pos)
		if !ok {
			return false
		}
		count++
		pos = nextPos
	}
	return true
}

func isTextTokenTrimPunct(c byte) bool {
	switch c {
	case '.', ',', '!', '?', ';', '\'', '"', '(', ')':
		return true
	}
	return false
}

func trimTextTokenPunct(s string) string {
	lo := 0
	hi := len(s)
	for lo < hi && isTextTokenTrimPunct(s[lo]) {
		lo++
	}
	for hi > lo && isTextTokenTrimPunct(s[hi-1]) {
		hi--
	}
	return s[lo:hi]
}

// isLettersOnlyTextToken reports whether s (after trimming outer sentence
// punctuation) consists strictly of letters with optional internal ASCII
// hyphens or apostrophes flanked by letters (e.g. "cost-effective",
// "well-known", "don't"), with no digits, '@', '/', ':', '_', or '.'
// characters. Inside a >= 5-word text, letters-only words are never treated as
// known values regardless of length, whereas digit-bearing IDs, emails, URLs,
// and UUIDs still are.
func isLettersOnlyTextToken(s string) bool {
	s = trimTextTokenPunct(s)
	if s == "" {
		return false
	}
	hasASCII := false
	hasNonASCII := false
	prevSep := true // disallow leading '-' or '\''
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 {
			hasNonASCII = true
			break
		}
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			hasASCII = true
			prevSep = false
			continue
		}
		if (c == '-' || c == '\'') && !prevSep {
			prevSep = true
			continue
		}
		return false
	}
	if !hasNonASCII {
		return hasASCII && !prevSep
	}
	if !utf8.ValidString(s) {
		return false
	}
	hasLetter := false
	prevSep = true
	for _, r := range s {
		if unicode.IsLetter(r) {
			hasLetter = true
			prevSep = false
			continue
		}
		if (r == '-' || r == '\'') && !prevSep {
			prevSep = true
			continue
		}
		return false
	}
	return hasLetter && !prevSep
}

// isTimeOfDayWithSecondsToken reports whether s is a clock time-of-day token
// such as "14:02:11", "14:02:11.120", or "14:02:11.120Z".
func isTimeOfDayWithSecondsToken(s string) bool {
	if len(s) < 8 || len(s) > 20 || s[2] != ':' || s[5] != ':' {
		return false
	}
	hh, okH := parseSmallASCIIInt(s[0:2])
	mm, okM := parseSmallASCIIInt(s[3:5])
	ss, okS := parseSmallASCIIInt(s[6:8])
	if !okH || !okM || !okS || hh > 23 || mm > 59 || ss > 60 {
		return false
	}
	rest := s[8:]
	if len(rest) > 0 && (rest[len(rest)-1] == 'Z' || rest[len(rest)-1] == 'z') {
		rest = rest[:len(rest)-1]
	}
	if rest == "" {
		return true
	}
	return rest[0] == '.' && len(rest) >= 2 && len(rest) <= 10 && isAllDigits(rest[1:])
}

// isDateTokenForTextKnown reports whether tok (trimmed of outer punctuation)
// is a calendar date, datetime, calendar period (YYYY-MM, YYYY-Qn, YYYY-Wnn,
// YYYYMMDD, YYYYMMDDHH), time-of-day, weekday, or month name. Dates and
// calendar periods are never treated as known values inside >= 5-word texts
// (clock-independent), whereas 12-digit date+counter order numbers, bare Unix
// epochs, and phone numbers return false.
func isDateTokenForTextKnown(tok string) bool {
	s := strings.Trim(tok, ".,!?;:'\"()")
	if s == "" {
		return false
	}
	if isKnownSetSkippedDate(s) || isEnglishMonthName(s) || isEnglishWeekdayName(s) ||
		isBareCalendarYear(s) || isTimeOfDayWithSecondsToken(s) {
		return true
	}
	if _, ok := parseCompactCalendarDate(s); ok {
		return true
	}
	if _, ok := parseCompactDateHour(s); ok {
		return true
	}
	if _, _, _, ok := parseYearMonth(s); ok {
		return true
	}
	if _, _, _, _, ok := parseYearQuarter(s); ok {
		return true
	}
	if _, _, _, _, ok := parseYearISOWeek(s); ok {
		return true
	}
	if len(s) >= 14 && len(s) <= maxTimestampLen && isASCIIDigitByte(s[0]) {
		if _, fmtKind := parseTimestamp(s, time.UTC); isISODateTimeFormat(fmtKind) {
			return true
		}
	}
	for idx := 8; idx <= 11 && idx+5 <= len(s); idx++ {
		if (s[idx] == ' ' || s[idx] == 'T') && isKnownSetSkippedDate(s[:idx]) &&
			timeOfDaySuffixLen(s[idx+1:]) == len(s)-(idx+1) {
			return true
		}
	}
	return false
}

// isLongOrContactTextToken reports whether a non-alpha, non-date token inside
// a >= 5-word text qualifies for recorded-set / seen-clear lookup (>= 10 chars
// such as long IDs, UUIDs, phone numbers, URLs; or an e-mail address / URL).
func isLongOrContactTextToken(tok string) bool {
	s := strings.Trim(tok, ".,!?;:'\"()")
	if len(s) >= 10 {
		return true
	}
	return strings.IndexByte(s, '@') >= 0 || strings.Contains(s, "://")
}

// isKnownInMultiWordText applies the >= 5-word text known-value rules:
//   - pieces < 6 bytes, letters-only words, and dates are never known;
//   - tokens <= 9 chars (not e-mail/URL) are known ONLY from opts.IsKnownValue
//     (the open test's own request or an earlier answer in this test);
//   - tokens >= 10 chars, e-mail addresses, URLs, UUIDs, and phone numbers are
//     known from anywhere (IsKnownValue on rec; IsKnownValue/IsKnownRecordedValue/
//     SeenClear on live).
func isKnownInMultiWordText(opts Options, tok string, liveSide bool) bool {
	s := strings.Trim(tok, ".,!?;:'\"()")
	if len(s) < 6 || len(s) > MaxJWTLen || strings.ContainsAny(s, " \t\r\n") {
		return false
	}
	if isLettersOnlyTextToken(s) {
		return false
	}
	known := isKnownRec(opts, tok) || (s != tok && isKnownRec(opts, s))
	if !known && liveSide && isLongOrContactTextToken(s) {
		known = callKnownFn(opts.IsKnownRecordedValue, tok) || callKnownFn(opts.SeenClear, tok)
		if !known && s != tok {
			known = callKnownFn(opts.IsKnownRecordedValue, s) || callKnownFn(opts.SeenClear, s)
		}
	}
	if !known {
		return false
	}
	return !isDateTokenForTextKnown(s)
}

// isMultiWordFreeTextValue reports whether s is a multi-word free text of at
// least 5 whitespace-separated words (excluding HTML/XML markup, JSON
// containers, and predominantly key=value lists).
func isMultiWordFreeTextValue(s string) bool {
	if len(s) < 9 || !strings.ContainsAny(s, " \t\r\n") || strings.Contains(s, "</") || hasJSONContainerPrefix(s) {
		return false
	}
	if strings.IndexByte(s, '=') < 0 {
		return hasAtLeastFreeTextWords(s, 5)
	}
	words := 0
	kv := 0
	pos := 0
	for {
		_, _, hasEq, nextPos, ok := nextFreeTextWord(s, pos)
		if !ok {
			break
		}
		pos = nextPos
		words++
		if hasEq {
			kv++
		}
	}
	return words >= 5 && kv*2 < words
}

// OrderedCommonWordCount computes the exact number of equal words in order
// (longest common subsequence) between two multi-word free texts a and b
// (at least 5 whitespace-separated words each, excluding HTML/XML markup,
// JSON containers, and predominantly key=value lists) and returns
// (common, maxWords, true).
//
// It returns (0, 0, false) when either side is not a multi-word free text or
// when more than 1,024 filtered common words remain after trimming equal
// prefix/suffix words.
func OrderedCommonWordCount(a, b string) (common int, maxWords int, ok bool) {
	if len(a) < 9 || len(b) < 9 ||
		!strings.ContainsAny(a, " \t\r\n") || !strings.ContainsAny(b, " \t\r\n") ||
		strings.Contains(a, "</") || strings.Contains(b, "</") ||
		hasJSONContainerPrefix(a) || hasJSONContainerPrefix(b) {
		return 0, 0, false
	}
	const minWords = 5
	if !hasAtLeastFreeTextWords(a, minWords) || !hasAtLeastFreeTextWords(b, minWords) {
		return 0, 0, false
	}
	common, maxWords, _, ok = orderedCommonWordCountCore(a, b, false)
	return common, maxWords, ok
}

// isDifferingMultiWordFreeText reports whether both recVal and liveVal are
// multi-word free texts (at least 5 whitespace-separated words on each side,
// excluding HTML/XML markup and predominantly key=value lists) whose ordered
// word overlap is less than half of max(recWords, liveWords).
func isDifferingMultiWordFreeText(recVal, liveVal string) bool {
	if !strings.ContainsAny(recVal, " \t\r\n") || !strings.ContainsAny(liveVal, " \t\r\n") {
		return false
	}
	if strings.Contains(recVal, "</") || strings.Contains(liveVal, "</") {
		return false
	}
	const minWords = 5
	if !hasAtLeastFreeTextWords(recVal, minWords) || !hasAtLeastFreeTextWords(liveVal, minWords) {
		return false
	}
	_, _, differing, ok := orderedCommonWordCountCore(recVal, liveVal, true)
	return ok && differing
}

func appendFreeTextWordHashes(s string, dst []uint64) (hashes []uint64, kvCount int) {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	hashes = dst
	n := len(s)
	pos := 0
	for pos < n {
		for pos < n && isFreeTextSpace(s[pos]) {
			pos++
		}
		if pos >= n {
			break
		}
		start := pos
		hasEq := false
		var h uint64 = offset64
		for pos < n {
			c := s[pos]
			if c <= ' ' && isFreeTextSpace(c) {
				break
			}
			if c == '=' {
				hasEq = true
			}
			lc := c
			if lc >= 'A' && lc <= 'Z' {
				lc += 'a' - 'A'
			}
			h ^= uint64(lc)
			h *= prime64
			pos++
		}
		end := pos
		if isFreeTextTrimPunct(s[start]) || isFreeTextTrimPunct(s[end-1]) {
			for start < end && isFreeTextTrimPunct(s[start]) {
				start++
			}
			for end > start && isFreeTextTrimPunct(s[end-1]) {
				end--
			}
			if start >= end {
				continue
			}
			h = offset64
			for i := start; i < end; i++ {
				lc := s[i]
				if lc >= 'A' && lc <= 'Z' {
					lc += 'a' - 'A'
				}
				h ^= uint64(lc)
				h *= prime64
			}
		}
		if h == 0 {
			h = 1
		}
		hashes = append(hashes, h)
		if hasEq {
			kvCount++
		}
	}
	return hashes, kvCount
}

func countFreeTextWords(s string) (words, kvCount int) {
	n := len(s)
	pos := 0
	for pos < n {
		for pos < n && s[pos] <= ' ' && isFreeTextSpace(s[pos]) {
			pos++
		}
		if pos >= n {
			break
		}
		start := pos
		hasEq := false
		for pos < n {
			c := s[pos]
			if c <= ' ' && isFreeTextSpace(c) {
				break
			}
			if c == '=' {
				hasEq = true
			}
			pos++
		}
		end := pos
		if isFreeTextTrimPunct(s[start]) || isFreeTextTrimPunct(s[end-1]) {
			for start < end && isFreeTextTrimPunct(s[start]) {
				start++
			}
			for end > start && isFreeTextTrimPunct(s[end-1]) {
				end--
			}
			if start >= end {
				continue
			}
		}
		words++
		if hasEq {
			kvCount++
		}
	}
	return words, kvCount
}

func orderedCommonWordCountCore(recVal, liveVal string, stopEarlyHalf bool) (common int, maxWords int, differing bool, ok bool) {
	if stopEarlyHalf && len(recVal) > 4096 && len(liveVal) > 4096 {
		minLen := len(recVal)
		if len(liveVal) < minLen {
			minLen = len(liveVal)
		}
		commonPfx := 0
		for commonPfx < minLen && recVal[commonPfx] == liveVal[commonPfx] {
			commonPfx++
		}
		if commonPfx == len(recVal) && commonPfx == len(liveVal) {
			pw, pkv := countFreeTextWords(recVal)
			if pw < 5 || pkv*2 >= pw {
				return 0, 0, false, false
			}
			return pw, pw, false, true
		}
		for commonPfx > 0 && !isFreeTextSpace(recVal[commonPfx-1]) {
			commonPfx--
		}
		maxSfx := len(recVal) - commonPfx
		if lRem := len(liveVal) - commonPfx; lRem < maxSfx {
			maxSfx = lRem
		}
		commonSfx := 0
		for commonSfx < maxSfx && recVal[len(recVal)-1-commonSfx] == liveVal[len(liveVal)-1-commonSfx] {
			commonSfx++
		}
		for commonSfx > 0 && !isFreeTextSpace(recVal[len(recVal)-commonSfx]) {
			commonSfx--
		}
		if commonPfx > 0 || commonSfx > 0 {
			pw, pkv := countFreeTextWords(recVal[:commonPfx])
			sw, skv := countFreeTextWords(recVal[len(recVal)-commonSfx:])
			mrw, mrkv := countFreeTextWords(recVal[commonPfx : len(recVal)-commonSfx])
			mlw, mlkv := countFreeTextWords(liveVal[commonPfx : len(liveVal)-commonSfx])
			recWords := pw + mrw + sw
			liveWords := pw + mlw + sw
			recKV := pkv + mrkv + skv
			liveKV := pkv + mlkv + skv
			if recWords < 5 || liveWords < 5 || recKV*2 >= recWords || liveKV*2 >= liveWords {
				return 0, 0, false, false
			}
			maxWords = recWords
			if liveWords > maxWords {
				maxWords = liveWords
			}
			baseMatched := pw + sw
			if baseMatched*2 >= maxWords {
				return baseMatched, maxWords, false, true
			}
			minRem := mrw
			if mlw < minRem {
				minRem = mlw
			}
			if (baseMatched+minRem)*2 < maxWords {
				return baseMatched, maxWords, true, true
			}
		}
	}
	const (
		stackWords     = 2048
		exactLCSMax    = 1024
		stackTableSize = 8192
	)
	var recBuf [stackWords]uint64
	var liveBuf [stackWords]uint64
	recHashes, recKV := appendFreeTextWordHashes(recVal, recBuf[:0])
	liveHashes, liveKV := appendFreeTextWordHashes(liveVal, liveBuf[:0])

	recWords := len(recHashes)
	liveWords := len(liveHashes)
	if recWords < 5 || liveWords < 5 || recKV*2 >= recWords || liveKV*2 >= liveWords {
		return 0, 0, false, false
	}
	maxWords = recWords
	if liveWords > maxWords {
		maxWords = liveWords
	}

	// Trim equal words at the start and end.
	prefix := 0
	for prefix < recWords && prefix < liveWords && recHashes[prefix] == liveHashes[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < recWords-prefix && suffix < liveWords-prefix &&
		recHashes[recWords-1-suffix] == liveHashes[liveWords-1-suffix] {
		suffix++
	}
	baseMatched := prefix + suffix
	if stopEarlyHalf && baseMatched*2 >= maxWords {
		return baseMatched, maxWords, false, true
	}
	a := recHashes[prefix : recWords-suffix]
	b := liveHashes[prefix : liveWords-suffix]
	if len(a) == 0 || len(b) == 0 {
		return baseMatched, maxWords, baseMatched*2 < maxWords, true
	}
	m, n := len(a), len(b)
	minRem := m
	if n < minRem {
		minRem = n
	}
	if stopEarlyHalf {
		if (baseMatched+minRem)*2 < maxWords {
			return baseMatched, maxWords, true, true
		}
		// Positional equal words form a valid ordered common subsequence, so
		// baseMatched+posMatches <= exact LCS. If that lower bound already
		// reaches half of maxWords (common for shared templates whose start and
		// end words differ), return false immediately without building the
		// filter table or running bit-parallel LCS.
		needPos := (maxWords+1)/2 - baseMatched
		if needPos <= minRem {
			posMatches := 0
			for i := 0; i < minRem; i++ {
				if a[i] == b[i] {
					posMatches++
					if posMatches >= needPos {
						return baseMatched + posMatches, maxWords, false, true
					}
				}
			}
		}
	}

	// Filter both remaining sequences to ONLY words appearing on both sides
	// (preserving the exact LCS). bit 0 = present in b, bit 1 = present in a.
	var stackKeys [stackTableSize]uint64
	var stackFlags [stackTableSize]uint8
	var keys []uint64
	var flags []uint8
	var tableMask uint64

	totalRem := m + n
	if totalRem*2 <= stackTableSize {
		keys = stackKeys[:]
		flags = stackFlags[:]
		tableMask = stackTableSize - 1
	} else {
		sz := stackTableSize
		need := totalRem * 2
		for sz < need {
			sz <<= 1
		}
		keys = make([]uint64, sz)
		flags = make([]uint8, sz)
		tableMask = uint64(sz - 1)
	}

	for _, h := range b {
		slot := h & tableMask
		for keys[slot] != 0 && keys[slot] != h {
			slot = (slot + 1) & tableMask
		}
		keys[slot] = h
		flags[slot] |= 1
	}
	aKeep := 0
	for _, h := range a {
		slot := h & tableMask
		for keys[slot] != 0 && keys[slot] != h {
			slot = (slot + 1) & tableMask
		}
		if keys[slot] == h && (flags[slot]&1) != 0 {
			flags[slot] |= 2
			a[aKeep] = h
			aKeep++
		}
	}
	if aKeep == 0 {
		return baseMatched, maxWords, baseMatched*2 < maxWords, true
	}
	if stopEarlyHalf && (baseMatched+aKeep)*2 < maxWords {
		return baseMatched, maxWords, true, true
	}
	bKeep := 0
	for _, h := range b {
		slot := h & tableMask
		for keys[slot] != 0 && keys[slot] != h {
			slot = (slot + 1) & tableMask
		}
		if keys[slot] == h && (flags[slot]&2) != 0 {
			b[bKeep] = h
			bKeep++
		}
	}
	if bKeep == 0 {
		return baseMatched, maxWords, baseMatched*2 < maxWords, true
	}
	if stopEarlyHalf && (baseMatched+bKeep)*2 < maxWords {
		return baseMatched, maxWords, true, true
	}

	// Above exactLCSMax common words remaining on either side, return ok=false
	// so callers fall through safely without using an upper bound.
	if aKeep > exactLCSMax || bKeep > exactLCSMax {
		return 0, 0, false, false
	}

	// Exact bit-parallel Allison-Dix/CIPR LCS on the filtered common words
	// (shorter slice as the <= 1024-bit word vector).
	outer, inner := a[:aKeep], b[:bKeep]
	if len(outer) < len(inner) {
		outer, inner = inner, outer
	}
	midMatched := bitParallelLCS1024(outer, inner)
	total := baseMatched + midMatched
	return total, maxWords, total*2 < maxWords, true
}

// bitParallelLCS256 computes the exact longest common subsequence length of
// outer and inner (with 1 <= len(inner) <= 256, non-zero hashes) using a small
// stack frame with zero heap allocations.
func bitParallelLCS256(outer, inner []uint64) int {
	const (
		maxWords      = 4 // 4 * 64 = 256
		maskTableSize = 512
		maskTableMask = maskTableSize - 1
	)
	n := len(inner)
	if n == 0 || len(outer) == 0 {
		return 0
	}
	nWords := (n + 63) / 64

	var mKeys [maskTableSize]uint64
	var mID [maskTableSize]uint16
	var innerIDs [256]uint16
	uniq := 0
	for j, h := range inner {
		slot := h & maskTableMask
		for mKeys[slot] != 0 && mKeys[slot] != h {
			slot = (slot + 1) & maskTableMask
		}
		if mKeys[slot] == 0 {
			mKeys[slot] = h
			uniq++
			mID[slot] = uint16(uniq)
		}
		innerIDs[j] = mID[slot] - 1
	}

	var mBits [256 * maxWords]uint64
	for j := 0; j < n; j++ {
		mBits[int(innerIDs[j])*nWords+(j>>6)] |= uint64(1) << (uint(j) & 63)
	}

	var v [maxWords]uint64
	for w := 0; w < nWords; w++ {
		v[w] = ^uint64(0)
	}
	for _, h := range outer {
		slot := h & maskTableMask
		for mKeys[slot] != 0 && mKeys[slot] != h {
			slot = (slot + 1) & maskTableMask
		}
		id1 := mID[slot]
		if id1 == 0 {
			continue
		}
		base := int(id1-1) * nWords
		mask := mBits[base : base+nWords]
		var carry uint64
		for w := 0; w < nWords; w++ {
			vw := v[w]
			mw := mask[w]
			u := vw & mw
			var sum uint64
			sum, carry = bits.Add64(vw, u, carry)
			v[w] = sum | (vw &^ mw)
		}
	}

	zeros := 0
	for w := 0; w < nWords; w++ {
		vw := v[w]
		if w == nWords-1 {
			rem := n - w*64
			if rem < 64 {
				vw |= ^((uint64(1) << uint(rem)) - 1)
			}
		}
		zeros += bits.OnesCount64(^vw)
	}
	return zeros
}

// bitParallelLCS1024 computes the exact longest common subsequence length of
// outer and inner (with 1 <= len(inner) <= 1024, non-zero hashes) using the
// Allison-Dix/CIPR bit-parallel recurrence in O(len(outer) * ceil(len(inner)/64))
// time with zero heap allocations up to 4096 word-bits on the stack.
func bitParallelLCS1024(outer, inner []uint64) int {
	const (
		maxWords      = 16 // 16 * 64 = 1024
		maskTableSize = 2048
		maskTableMask = maskTableSize - 1
	)
	n := len(inner)
	if n == 0 || len(outer) == 0 {
		return 0
	}
	if n <= 256 {
		return bitParallelLCS256(outer, inner)
	}
	nWords := (n + 63) / 64

	var mKeys [maskTableSize]uint64
	var mID [maskTableSize]uint16
	var innerIDs [1024]uint16
	uniq := 0
	for j, h := range inner {
		slot := h & maskTableMask
		for mKeys[slot] != 0 && mKeys[slot] != h {
			slot = (slot + 1) & maskTableMask
		}
		if mKeys[slot] == 0 {
			mKeys[slot] = h
			uniq++
			mID[slot] = uint16(uniq)
		}
		innerIDs[j] = mID[slot] - 1
	}

	var stackBits [4096]uint64
	needBits := uniq * nWords
	var mBits []uint64
	if needBits <= len(stackBits) {
		mBits = stackBits[:needBits]
	} else {
		mBits = make([]uint64, needBits)
	}
	for j := 0; j < n; j++ {
		mBits[int(innerIDs[j])*nWords+(j>>6)] |= uint64(1) << (uint(j) & 63)
	}

	var v [maxWords]uint64
	for w := 0; w < nWords; w++ {
		v[w] = ^uint64(0)
	}
	for _, h := range outer {
		slot := h & maskTableMask
		for mKeys[slot] != 0 && mKeys[slot] != h {
			slot = (slot + 1) & maskTableMask
		}
		id1 := mID[slot]
		if id1 == 0 {
			continue
		}
		base := int(id1-1) * nWords
		mask := mBits[base : base+nWords]
		var carry uint64
		for w := 0; w < nWords; w++ {
			vw := v[w]
			mw := mask[w]
			u := vw & mw
			var sum uint64
			sum, carry = bits.Add64(vw, u, carry)
			v[w] = sum | (vw &^ mw)
		}
	}

	zeros := 0
	for w := 0; w < nWords; w++ {
		vw := v[w]
		if w == nWords-1 {
			rem := n - w*64
			if rem < 64 {
				vw |= ^((uint64(1) << uint(rem)) - 1)
			}
		}
		zeros += bits.OnesCount64(^vw)
	}
	return zeros
}

// isStrictPlainWords reports whether s consists strictly of plain alphabetic
// words separated by spaces, '_' or '-' (with zero digits anywhere). For
// space-separated prose sentences, basic punctuation around words is allowed.
func isStrictPlainWords(s string) bool {
	if len(s) == 0 || len(s) > 1024 || !utf8.ValidString(s) {
		return false
	}
	if isPlainAlphaWord(s) {
		return true
	}
	hasSpace := strings.ContainsRune(s, ' ')
	if hasSpace {
		if strings.ContainsAny(s, "<>{}[]=`@#$%^&*\\|/~") {
			return false
		}
		fields := strings.Fields(s)
		if len(fields) < 2 {
			return false
		}
		words := 0
		for _, f := range fields {
			w := strings.Trim(f, ".,!?;:'\"()")
			if w == "" {
				continue
			}
			if strings.ContainsAny(w, "_-") {
				if !isStrictDelimitedAlphaPhrase(w) {
					return false
				}
			} else if !isPlainAlphaWord(w) {
				return false
			}
			words++
		}
		return words >= 2
	}
	return isStrictDelimitedAlphaPhrase(s)
}

func isStrictDelimitedAlphaPhrase(s string) bool {
	if len(s) < 3 || len(s) > 128 {
		return false
	}
	hasSep := false
	for i := 0; i < len(s); i++ {
		if s[i] == '_' || s[i] == '-' {
			hasSep = true
		}
	}
	if !hasSep {
		return false
	}
	parts := strings.FieldsFunc(s, func(r rune) bool { return r == '_' || r == '-' })
	if len(parts) < 2 || len(parts) > 8 {
		return false
	}
	// Reject leading/trailing or consecutive separators.
	if s[0] == '_' || s[0] == '-' || s[len(s)-1] == '_' || s[len(s)-1] == '-' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if (s[i] == '_' || s[i] == '-') && (s[i-1] == '_' || s[i-1] == '-') {
			return false
		}
	}
	for i, p := range parts {
		if !isPlainAlphaWord(p) {
			return false
		}
		if i == len(parts)-1 && isK8sDaemonSetAlphaSuffix(p) {
			return false
		}
	}
	return true
}

// isK8sDaemonSetAlphaSuffix reports whether s is a 5-byte lowercase
// Kubernetes SafeEncodeString letter-only suffix (bcdfghjklmnpqrstvwxz),
// excluding known short technical words such as "https".
func isK8sDaemonSetAlphaSuffix(s string) bool {
	if len(s) != 5 || isShortConnectorOrTechWord(s) {
		return false
	}
	for i := 0; i < 5; i++ {
		c := s[i]
		if c < 'a' || c > 'z' || isWordVowel(c) {
			return false
		}
	}
	return true
}

func isStrictPlainWordEmailPair(recVal, liveVal string) bool {
	if strings.ContainsAny(recVal, " \t\r\n") || strings.ContainsAny(liveVal, " \t\r\n") {
		return false
	}
	isPlainEmail := func(s string) bool {
		if len(s) > 128 || strings.Count(s, "@") != 1 {
			return false
		}
		local, domain, ok := strings.Cut(s, "@")
		if !ok || local == "" || !strings.ContainsRune(domain, '.') {
			return false
		}
		localParts := strings.FieldsFunc(local, func(r rune) bool { return r == '.' || r == '_' || r == '-' })
		if len(localParts) == 0 {
			return false
		}
		for _, p := range localParts {
			if !isPlainAlphaWord(p) {
				return false
			}
		}
		domParts := strings.Split(domain, ".")
		if len(domParts) < 2 {
			return false
		}
		for _, p := range domParts {
			if !isStrictPlainWords(p) {
				return false
			}
		}
		return true
	}
	return isPlainEmail(recVal) && isPlainEmail(liveVal)
}

var keyPieceSepTable = [256]bool{
	':':  true,
	'/':  true,
	';':  true,
	',':  true,
	'|':  true,
	' ':  true,
	'\t': true,
	'\r': true,
	'\n': true,
	'?':  true,
	'&':  true,
}

func countKeyPieces(s string) int {
	count := 0
	i := 0
	n := len(s)
	for i < n {
		for i < n && keyPieceSepTable[s[i]] {
			i++
		}
		if i >= n {
			break
		}
		count++
		for i < n && !keyPieceSepTable[s[i]] {
			i++
		}
	}
	return count
}

func nextKeyPiece(s string, pos int) (string, int, bool) {
	n := len(s)
	for pos < n && keyPieceSepTable[s[pos]] {
		pos++
	}
	if pos >= n {
		return "", n, false
	}
	start := pos
	for pos < n && !keyPieceSepTable[s[pos]] {
		pos++
	}
	return s[start:pos], pos, true
}

func isASCIIDigitByte(c byte) bool {
	return c >= '0' && c <= '9'
}

func isShortDigits(s string, maxLen int) bool {
	if len(s) == 0 || len(s) > maxLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isASCIIDigitByte(s[i]) {
			return false
		}
	}
	return true
}

func isAllLowerASCII(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 'a' || s[i] > 'z' {
			return false
		}
	}
	return true
}

// isVersionToken matches API/schema version tokens such as "v1", "v2",
// "v1beta1", "v1alpha2", "v2rc1" (2-digit cap so numbered IDs like "v1001"
// or "user1" stay VerdictUnclear).
func isVersionToken(s string) bool {
	if len(s) < 2 || len(s) > 16 || (s[0] != 'v' && s[0] != 'V') {
		return false
	}
	i := 1
	for i < len(s) && isASCIIDigitByte(s[i]) {
		i++
	}
	if i == 1 || i-1 > 2 {
		return false
	}
	if i == len(s) {
		return true
	}
	rest := strings.ToLower(s[i:])
	for _, tag := range []string{"alpha", "beta", "rc"} {
		if strings.HasPrefix(rest, tag) {
			return isShortDigits(rest[len(tag):], 2)
		}
	}
	return false
}

// isRegionTrailingSuffix accepts a 1-letter availability zone (e.g. "a", "b")
// or a vowel-bearing lowercase env word (e.g. "prod", "stage", "dev") while
// rejecting random vowel-less or pure-hex trailing tokens.
func isRegionTrailingSuffix(s string) bool {
	if len(s) == 1 {
		return s[0] >= 'a' && s[0] <= 'z'
	}
	if len(s) < 2 || len(s) > 12 || !isAllLowerASCII(s) {
		return false
	}
	return isStaticDelimitedWord(s)
}

// cloudRegionBase extracts the normalized cloud region core ("<geo>-<dir><num>"
// or "<geo>-<dir>-<num>", e.g. "us-east1" or "us-east-1") without any
// availability-zone letter or trailing suffix.
func cloudRegionBase(s string) (string, bool) {
	if len(s) < 7 || len(s) > 32 {
		return "", false
	}
	low := strings.ToLower(s)
	parts := strings.Split(low, "-")
	if len(parts) < 2 || len(parts) > 4 {
		return "", false
	}
	switch parts[0] {
	case "us", "eu", "ap", "sa", "ca", "me", "af", "il", "cn",
		"europe", "asia", "australia", "northamerica", "southamerica":
	default:
		return "", false
	}
	dir := parts[1]
	// Strip optional trailing digit (e.g. "east1" -> "east" + "1").
	dEnd := len(dir)
	for dEnd > 0 && isASCIIDigitByte(dir[dEnd-1]) {
		dEnd--
	}
	dirWord, dirNum := dir[:dEnd], dir[dEnd:]
	switch dirWord {
	case "east", "west", "north", "south", "central",
		"northeast", "northwest", "southeast", "southwest":
	default:
		return "", false
	}
	if dirNum != "" {
		if !isShortDigits(dirNum, 2) {
			return "", false
		}
		base := parts[0] + "-" + dir
		if len(parts) == 2 {
			return base, true
		}
		// Optional trailing zone letter or env suffix (e.g. us-east1-b, us-east1-prod).
		if len(parts) == 3 && isRegionTrailingSuffix(parts[2]) {
			return base, true
		}
		return "", false
	}
	// Format "<geo>-<dir>-<num>" (e.g. us-east-1, ap-south-1, us-east-1a).
	if len(parts) < 3 {
		return "", false
	}
	numPart := parts[2]
	if len(numPart) == 2 && isASCIIDigitByte(numPart[0]) && numPart[1] >= 'a' && numPart[1] <= 'z' {
		if len(parts) == 3 {
			return parts[0] + "-" + dirWord + "-" + numPart[:1], true
		}
		return "", false
	}
	if !isShortDigits(numPart, 2) {
		return "", false
	}
	base := parts[0] + "-" + dirWord + "-" + numPart
	if len(parts) == 3 || (len(parts) == 4 && isRegionTrailingSuffix(parts[3])) {
		return base, true
	}
	return "", false
}

func isFiscalQuarter(s string) bool {
	return len(s) == 6 && (s[0] == '1' || s[0] == '2') && isShortDigits(s[:4], 4) &&
		(s[4] == 'Q' || s[4] == 'q') && s[5] >= '1' && s[5] <= '4'
}

type ephemeralAddrKind uint8

const (
	ephemeralAddrNone ephemeralAddrKind = iota
	ephemeralAddrIP
	ephemeralAddrPodName
	ephemeralAddrPodDNS
)

func isValidTCPPortStr(p string) bool {
	if len(p) == 0 || len(p) > 5 || p[0] == '0' {
		return false
	}
	v := 0
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c < '0' || c > '9' {
			return false
		}
		v = v*10 + int(c-'0')
	}
	return v >= 1 && v <= 65535
}

func splitOptionalHostPort(s string) (host string, hasPort bool, ok bool) {
	if s == "" || len(s) > 255 || strings.ContainsAny(s, " \t\r\n/@?#\\") {
		return "", false, false
	}
	if s[0] == '[' {
		end := strings.IndexByte(s, ']')
		if end < 2 {
			return "", false, false
		}
		host = s[1:end]
		rest := s[end+1:]
		if rest == "" {
			return host, false, true
		}
		if rest[0] != ':' || !isValidTCPPortStr(rest[1:]) {
			return "", false, false
		}
		return host, true, true
	}
	if strings.Count(s, ":") == 1 {
		idx := strings.IndexByte(s, ':')
		if idx == 0 || !isValidTCPPortStr(s[idx+1:]) {
			return "", false, false
		}
		return s[:idx], true, true
	}
	return s, false, true
}

func isPrivateContainerAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	if addr.Is4() {
		b := addr.As4()
		return b[0] == 10 ||
			(b[0] == 172 && b[1] >= 16 && b[1] <= 31) ||
			(b[0] == 192 && b[1] == 168) ||
			(b[0] == 100 && b[1] >= 64 && b[1] <= 127)
	}
	if addr.Is6() {
		b := addr.As16()
		return b[0] == 0xfd
	}
	return false
}

func parseIPWithOptionalPort(s string) (addr netip.Addr, host string, hasPort bool, ok bool) {
	if s == "" || len(s) > 64 || (strings.IndexByte(s, '.') < 0 && strings.IndexByte(s, ':') < 0) {
		return netip.Addr{}, "", false, false
	}
	h, hp, valid := splitOptionalHostPort(s)
	if !valid {
		return netip.Addr{}, "", false, false
	}
	a, err := netip.ParseAddr(h)
	if err != nil {
		return netip.Addr{}, "", false, false
	}
	if s[0] == '[' && !a.Is6() {
		return netip.Addr{}, "", false, false
	}
	return a, h, hp, true
}

func isLocalOrPrivateCallerAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() {
		return true
	}
	if addr.Is4() {
		b := addr.As4()
		return b[0] == 100 && b[1] >= 64 && b[1] <= 127
	}
	return false
}

// MatchCallerAddrVerdict judges a pair of IP addresses (IPv4, IPv6, or
// IPv4-mapped IPv6, each with or without a TCP port). When both sides are valid
// IP addresses:
//   - if the live address is loopback, private (RFC 1918), CGNAT (RFC 6598),
//     ULA (fc00::/7), or link-local (169.254.0.0/16, fe80::/10), it returns
//     (VerdictUnclear, true) regardless of the recorded address;
//   - otherwise (live address is public/global), when rec != live it returns
//     (VerdictDifferent, true).
//
// Non-IP values (including version numbers such as "10.2.1" and CIDRs such as
// "10.244.1.0/24") return (VerdictDifferent, false).
func MatchCallerAddrVerdict(rec, live string) (Verdict, bool) {
	if _, _, _, ok := parseIPWithOptionalPort(rec); !ok {
		return VerdictDifferent, false
	}
	liveAddr, _, _, ok := parseIPWithOptionalPort(live)
	if !ok {
		return VerdictDifferent, false
	}
	if isLocalOrPrivateCallerAddr(liveAddr) {
		return VerdictUnclear, true
	}
	if rec == live {
		return VerdictUnclear, false
	}
	return VerdictDifferent, true
}

func isKnownCallerAddr(opts Options, rec, live string) bool {
	if isKnownPair(opts, rec, live) {
		return true
	}
	if rAddr, rHost, _, ok := parseIPWithOptionalPort(rec); ok {
		if rHost != rec && isKnownRec(opts, rHost) {
			return true
		}
		if u := rAddr.Unmap().String(); u != rec && u != rHost && isKnownRec(opts, u) {
			return true
		}
	}
	if lAddr, lHost, _, ok := parseIPWithOptionalPort(live); ok {
		if lHost != live && isKnownLive(opts, lHost) {
			return true
		}
		if u := lAddr.Unmap().String(); u != live && u != lHost && isKnownLive(opts, u) {
			return true
		}
	}
	return false
}

func isCIDRToken(s string) bool {
	if len(s) < 4 || len(s) > 64 || strings.IndexByte(s, '/') < 0 {
		return false
	}
	_, err := netip.ParsePrefix(s)
	return err == nil
}

// isDottedNumericVersion reports whether s is a 3-part dotted numeric version
// (e.g. "10.2.1", "1.0.0"), guarding against calendar dates such as
// "24.12.2026", "2026.12.24", "12.24.2026", and "2.1.2026".
func isDottedNumericVersion(s string) bool {
	if len(s) < 5 || len(s) > 24 {
		return false
	}
	d1 := strings.IndexByte(s, '.')
	if d1 <= 0 || d1 > 4 {
		return false
	}
	rest := s[d1+1:]
	d2Rel := strings.IndexByte(rest, '.')
	if d2Rel <= 0 || d2Rel > 4 {
		return false
	}
	p0 := s[:d1]
	p1 := rest[:d2Rel]
	p2 := rest[d2Rel+1:]
	if len(p2) == 0 || len(p2) > 4 || strings.IndexByte(p2, '.') >= 0 {
		return false
	}
	if !isAllDigits(p0) || !isAllDigits(p1) || !isAllDigits(p2) {
		return false
	}
	if plainDateKind(s) != plainDateNone || isAdditionalNumericDate(s) {
		return false
	}
	if len(p0) == 4 && (p0[0] == '1' || p0[0] == '2') {
		y, _ := strconv.Atoi(p0)
		a, _ := strconv.Atoi(p1)
		b, _ := strconv.Atoi(p2)
		if y >= 1900 && y <= 2150 && ((a >= 1 && a <= 12 && b >= 1 && b <= 31) || (b >= 1 && b <= 12 && a >= 1 && a <= 31)) {
			return false
		}
	}
	if len(p2) == 4 && (p2[0] == '1' || p2[0] == '2') {
		y, _ := strconv.Atoi(p2)
		a, _ := strconv.Atoi(p0)
		b, _ := strconv.Atoi(p1)
		if y >= 1900 && y <= 2150 && ((a >= 1 && a <= 31 && b >= 1 && b <= 12) || (a >= 1 && a <= 12 && b >= 1 && b <= 31)) {
			return false
		}
	}
	return true
}

func isKVCallerSep(c byte) bool {
	switch c {
	case ' ', '\t', '\r', '\n', ';', ',', '&', '?', '|':
		return true
	}
	return false
}

func splitKVCallerTokensAndSeps(s string) (tokens, seps []string) {
	i := 0
	n := len(s)
	start := i
	for i < n && isKVCallerSep(s[i]) {
		i++
	}
	seps = append(seps, s[start:i])
	for i < n {
		tStart := i
		for i < n && !isKVCallerSep(s[i]) {
			i++
		}
		tokens = append(tokens, s[tStart:i])
		sStart := i
		for i < n && isKVCallerSep(s[i]) {
			i++
		}
		seps = append(seps, s[sStart:i])
	}
	return tokens, seps
}

func stripMatchingOuterQuotes(a, b string) (string, string, bool) {
	if len(a) >= 2 && (a[0] == '"' || a[0] == '\'') && a[len(a)-1] == a[0] {
		if len(b) >= 2 && b[0] == a[0] && b[len(b)-1] == a[0] {
			return a[1 : len(a)-1], b[1 : len(b)-1], true
		}
		return a, b, false
	}
	if len(b) >= 2 && (b[0] == '"' || b[0] == '\'') && b[len(b)-1] == b[0] {
		return a, b, false
	}
	return a, b, true
}

// judgeEmbeddedCallerToken judges a differing embedded token pair (rv, lv)
// inside key=value text, URL host/path/query, or slash-delimited paths.
// Returns (VerdictDifferent, true) for known caller IPs, public caller IPs,
// CIDRs, or dotted numeric versions; (VerdictUnclear, true) for allowed
// non-known loopback/private/CGNAT/ULA/link-local caller IPs; and
// (VerdictDifferent, false) when the diff is not a caller-IP/CIDR/version.
func judgeEmbeddedCallerToken(fieldKey, rv, lv string, opts Options, rotated bool) (Verdict, bool) {
	if v, ok := MatchCallerAddrVerdict(rv, lv); ok {
		strongPair := opts.classifyInboundPairMatch(rv, lv) == inboundPairStrong
		if !rotated && !strongPair {
			if isKnownCallerAddr(opts, rv, lv) {
				return VerdictDifferent, true
			}
			if fieldKey != "" && opts.IsInboundFieldValue != nil && opts.IsInboundFieldValue(fieldKey, rv) {
				return VerdictDifferent, true
			}
		}
		if v == VerdictDifferent {
			return VerdictDifferent, true
		}
		return VerdictUnclear, true
	}
	if (isCIDRToken(rv) && isCIDRToken(lv)) || (isDottedNumericVersion(rv) && isDottedNumericVersion(lv)) {
		return VerdictDifferent, true
	}
	return VerdictDifferent, false
}

func matchKeyValueCallerAddrText(recVal, liveVal string, opts Options, rotated bool) (Verdict, bool) {
	if len(recVal) > maxVerdictScanLen || len(liveVal) > maxVerdictScanLen {
		return VerdictDifferent, false
	}
	if strings.IndexByte(recVal, '=') < 0 || strings.IndexByte(liveVal, '=') < 0 {
		return VerdictDifferent, false
	}
	rToks, rSeps := splitKVCallerTokensAndSeps(recVal)
	lToks, lSeps := splitKVCallerTokensAndSeps(liveVal)
	if len(rToks) == 0 || len(rToks) != len(lToks) || len(rSeps) != len(lSeps) {
		return VerdictDifferent, false
	}
	sepsMatch := true
	for i := range rSeps {
		if rSeps[i] != lSeps[i] {
			sepsMatch = false
			break
		}
	}
	callerIPDiffs := 0
	allCallerIP := sepsMatch
	for i := range rToks {
		rt, lt := rToks[i], lToks[i]
		if rt == lt {
			continue
		}
		rk, rv, ok1 := strings.Cut(rt, "=")
		lk, lv, ok2 := strings.Cut(lt, "=")
		if !ok1 || !ok2 || rk == "" || rk != lk || rv == "" || lv == "" {
			allCallerIP = false
			continue
		}
		rv, lv, qOK := stripMatchingOuterQuotes(rv, lv)
		if !qOK || rv == "" || lv == "" {
			allCallerIP = false
			continue
		}
		v, decided := judgeEmbeddedCallerToken(rk, rv, lv, opts, rotated)
		if !decided {
			allCallerIP = false
			continue
		}
		if v == VerdictDifferent {
			return VerdictDifferent, true
		}
		callerIPDiffs++
	}
	if callerIPDiffs > 0 && allCallerIP {
		return VerdictUnclear, true
	}
	return VerdictDifferent, false
}

func unescapeURLSegment(s string, query bool) string {
	if strings.IndexByte(s, '%') < 0 && (!query || strings.IndexByte(s, '+') < 0) {
		return s
	}
	if query {
		if u, err := url.QueryUnescape(s); err == nil {
			return u
		}
		return s
	}
	if u, err := url.PathUnescape(s); err == nil {
		return u
	}
	return s
}

func judgePathSegmentsCallerAddr(rPath, lPath string, opts Options, rotated bool) (callerIPDiffs int, allCallerIP bool, refused bool) {
	if rPath == lPath {
		return 0, true, false
	}
	rSegs := strings.Split(rPath, "/")
	lSegs := strings.Split(lPath, "/")
	if len(rSegs) != len(lSegs) {
		return 0, false, false
	}
	allCallerIP = true
	for i := 0; i < len(rSegs); i++ {
		rs, ls := rSegs[i], lSegs[i]
		if rs == ls {
			continue
		}
		// Check adjacent CIDR segments like /net/10.244.1.0/24 vs /net/10.244.2.0/24
		// before treating the IP segment as a standalone caller IP.
		if i+1 < len(rSegs) && isCIDRToken(rs+"/"+rSegs[i+1]) && isCIDRToken(ls+"/"+lSegs[i+1]) {
			return 0, false, true
		}
		urs := unescapeURLSegment(rs, false)
		uls := unescapeURLSegment(ls, false)
		v, decided := judgeEmbeddedCallerToken("", urs, uls, opts, rotated)
		if !decided {
			allCallerIP = false
			continue
		}
		if v == VerdictDifferent {
			return 0, false, true
		}
		if (urs != rs || uls != ls) && !rotated && opts.classifyInboundPairMatch(rs, ls) != inboundPairStrong && isKnownPair(opts, rs, ls) {
			return 0, false, true
		}
		callerIPDiffs++
	}
	return callerIPDiffs, allCallerIP, false
}

func judgeQueryParamsCallerAddr(rQuery, lQuery string, opts Options, rotated bool) (callerIPDiffs int, allCallerIP bool, refused bool) {
	if rQuery == lQuery {
		return 0, true, false
	}
	rParams := strings.Split(rQuery, "&")
	lParams := strings.Split(lQuery, "&")
	if len(rParams) != len(lParams) {
		return 0, false, false
	}
	allCallerIP = true
	for i := range rParams {
		rp, lp := rParams[i], lParams[i]
		if rp == lp {
			continue
		}
		rk, rv, ok1 := strings.Cut(rp, "=")
		lk, lv, ok2 := strings.Cut(lp, "=")
		if !ok1 || !ok2 || rk == "" || rk != lk || rv == "" || lv == "" {
			allCallerIP = false
			continue
		}
		urv := unescapeURLSegment(rv, true)
		ulv := unescapeURLSegment(lv, true)
		v, decided := judgeEmbeddedCallerToken(rk, urv, ulv, opts, rotated)
		if !decided {
			allCallerIP = false
			continue
		}
		if v == VerdictDifferent {
			return 0, false, true
		}
		if (urv != rv || ulv != lv) && !rotated && opts.classifyInboundPairMatch(rv, lv) != inboundPairStrong && isKnownPair(opts, rv, lv) {
			return 0, false, true
		}
		callerIPDiffs++
	}
	return callerIPDiffs, allCallerIP, false
}

func matchURLOrPathCallerAddr(recVal, liveVal string, opts Options, rotated bool) (Verdict, bool) {
	if len(recVal) > 4096 || len(liveVal) > 4096 {
		return VerdictDifferent, false
	}
	if strings.IndexByte(recVal, '/') < 0 || strings.IndexByte(liveVal, '/') < 0 {
		return VerdictDifferent, false
	}
	if isCIDRToken(recVal) && isCIDRToken(liveVal) {
		return VerdictDifferent, true
	}
	if strings.Contains(recVal, "://") && strings.Contains(liveVal, "://") {
		ru, err1 := url.Parse(recVal)
		lu, err2 := url.Parse(liveVal)
		if err1 != nil || err2 != nil || ru.Scheme == "" || lu.Scheme == "" || ru.Host == "" || lu.Host == "" {
			return VerdictDifferent, false
		}
		callerIPDiffs := 0
		allCallerIP := strings.EqualFold(ru.Scheme, lu.Scheme) &&
			ru.User.String() == lu.User.String() &&
			ru.Fragment == lu.Fragment
		if ru.Host != lu.Host {
			v, decided := judgeEmbeddedCallerToken("", ru.Host, lu.Host, opts, rotated)
			if decided {
				if v == VerdictDifferent {
					return VerdictDifferent, true
				}
				callerIPDiffs++
			} else {
				allCallerIP = false
			}
		}
		pDiffs, pAll, pRefused := judgePathSegmentsCallerAddr(ru.Path, lu.Path, opts, rotated)
		if pRefused {
			return VerdictDifferent, true
		}
		callerIPDiffs += pDiffs
		if !pAll {
			allCallerIP = false
		}
		qDiffs, qAll, qRefused := judgeQueryParamsCallerAddr(ru.RawQuery, lu.RawQuery, opts, rotated)
		if qRefused {
			return VerdictDifferent, true
		}
		callerIPDiffs += qDiffs
		if !qAll {
			allCallerIP = false
		}
		if callerIPDiffs > 0 && allCallerIP {
			return VerdictUnclear, true
		}
		return VerdictDifferent, false
	}
	// Non-URL slash-delimited path (e.g. /rl/10.244.1.5/hit -> /rl/127.0.0.1/hit),
	// skipping whitespace-separated prose / key=value lines.
	if strings.ContainsAny(recVal, " \t\r\n") || strings.ContainsAny(liveVal, " \t\r\n") {
		return VerdictDifferent, false
	}
	rPath, rQuery, rHasQ := strings.Cut(recVal, "?")
	lPath, lQuery, lHasQ := strings.Cut(liveVal, "?")
	if rHasQ != lHasQ {
		return VerdictDifferent, false
	}
	pDiffs, pAll, pRefused := judgePathSegmentsCallerAddr(rPath, lPath, opts, rotated)
	if pRefused {
		return VerdictDifferent, true
	}
	qDiffs, qAll, qRefused := 0, true, false
	if rHasQ {
		qDiffs, qAll, qRefused = judgeQueryParamsCallerAddr(rQuery, lQuery, opts, rotated)
		if qRefused {
			return VerdictDifferent, true
		}
	}
	if pDiffs+qDiffs > 0 && pAll && qAll {
		return VerdictUnclear, true
	}
	return VerdictDifferent, false
}

func isLowerDNSLabel(s string) bool {
	if len(s) == 0 || len(s) > 63 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

func hasUpperASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			return true
		}
	}
	return false
}

// isK8sSafeEncodeByte reports whether c belongs to Kubernetes's SafeEncodeString
// alphabet ("bcdfghjklmnpqrstvwxz2456789" - no vowels a/e/i/o/u/y, no 0/1/3).
func isK8sSafeEncodeByte(c byte) bool {
	switch c {
	case 'b', 'c', 'd', 'f', 'g', 'h', 'j', 'k', 'l', 'm',
		'n', 'p', 'q', 'r', 's', 't', 'v', 'w', 'x', 'z',
		'2', '4', '5', '6', '7', '8', '9':
		return true
	default:
		return false
	}
}

func isK8sSafeEncodeTail(s string) bool {
	if len(s) != 5 {
		return false
	}
	hasLetter := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !isK8sSafeEncodeByte(c) {
			return false
		}
		if c >= 'a' && c <= 'z' {
			hasLetter = true
		}
	}
	return hasLetter
}

func isK8sSafeEncodeHash(s string) bool {
	if len(s) < 6 || len(s) > 10 {
		return false
	}
	hasLetter, hasDigit := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !isK8sSafeEncodeByte(c) {
			return false
		}
		if c >= 'a' && c <= 'z' {
			hasLetter = true
		} else {
			hasDigit = true
		}
	}
	return hasLetter && hasDigit
}

func parseEphemeralContainerHostPort(s string, inURL bool) (kind ephemeralAddrKind, group string, hasPort bool, ok bool) {
	if s == "" || len(s) > 260 {
		return ephemeralAddrNone, "", false, false
	}
	host, hp, valid := splitOptionalHostPort(s)
	if !valid {
		return ephemeralAddrNone, "", false, false
	}
	if len(host) <= 64 {
		if addr, err := netip.ParseAddr(host); err == nil {
			if isPrivateContainerAddr(addr) {
				return ephemeralAddrIP, "", hp, true
			}
			return ephemeralAddrNone, "", false, false
		}
	}
	h := strings.ToLower(host)
	// Form A: *.pod.cluster.local (e.g. 10-244-1-15.default.pod.cluster.local).
	const podClusterSuffix = ".pod.cluster.local"
	if strings.HasSuffix(h, podClusterSuffix) && len(h) > len(podClusterSuffix) {
		labels := strings.Split(h, ".")
		for _, lbl := range labels {
			if !isLowerDNSLabel(lbl) {
				return ephemeralAddrNone, "", false, false
			}
		}
		dot := strings.IndexByte(h, '.')
		return ephemeralAddrPodDNS, h[dot+1:], hp, true
	}
	// Form B: Kubernetes Deployment/ReplicaSet pod hostname
	// <name>-<hash>-<5char> (bare or under .cluster.local).
	// Bare pod names are strictly lowercase RFC 1123 labels.
	if !inURL && hasUpperASCII(host) {
		return ephemeralAddrNone, "", false, false
	}
	label0 := h
	domain := ""
	if dot := strings.IndexByte(h, '.'); dot >= 0 {
		if !strings.HasSuffix(h, ".cluster.local") {
			return ephemeralAddrNone, "", false, false
		}
		label0 = h[:dot]
		domain = h[dot+1:]
		for _, lbl := range strings.Split(domain, ".") {
			if !isLowerDNSLabel(lbl) {
				return ephemeralAddrNone, "", false, false
			}
		}
	}
	if !isLowerDNSLabel(label0) {
		return ephemeralAddrNone, "", false, false
	}
	idx2 := strings.LastIndexByte(label0, '-')
	if idx2 <= 0 {
		return ephemeralAddrNone, "", false, false
	}
	tail := label0[idx2+1:]
	if !isK8sSafeEncodeTail(tail) {
		return ephemeralAddrNone, "", false, false
	}
	rest := label0[:idx2]
	idx1 := strings.LastIndexByte(rest, '-')
	if idx1 <= 0 {
		return ephemeralAddrNone, "", false, false
	}
	mid := rest[idx1+1:]
	if !isK8sSafeEncodeHash(mid) {
		return ephemeralAddrNone, "", false, false
	}
	name := rest[:idx1]
	if !isLowerDNSLabel(name) {
		return ephemeralAddrNone, "", false, false
	}
	return ephemeralAddrPodName, name + "|" + domain, hp, true
}

func ephemeralPodDeploymentKeys(s string) (primary, bare string, ok bool) {
	extract := func(group string) (string, string, bool) {
		name, domain, _ := strings.Cut(group, "|")
		if name == "" {
			return "", "", false
		}
		if domain == "" {
			return "pod:" + name, "", true
		}
		return "pod:" + name + "|" + domain, "pod:" + name, true
	}
	if kind, group, _, valid := parseEphemeralContainerHostPort(s, false); valid && kind == ephemeralAddrPodName {
		return extract(group)
	}
	if strings.Contains(s, "://") && len(s) <= 2048 {
		if u, err := url.Parse(s); err == nil && u.Scheme != "" && u.Host != "" {
			if kind, group, _, valid := parseEphemeralContainerHostPort(u.Host, true); valid && kind == ephemeralAddrPodName {
				return extract(group)
			}
		}
	}
	return "", "", false
}

func isKnownPodDeployment(opts Options, recGroup, liveGroup string) bool {
	if opts.IsKnownValue == nil || liveGroup == "" {
		return false
	}
	recName, _, _ := strings.Cut(recGroup, "|")
	liveName, liveDomain, _ := strings.Cut(liveGroup, "|")
	if liveName == "" {
		return false
	}
	if liveDomain == "" {
		return opts.IsKnownValue("pod:" + liveName)
	}
	if opts.IsKnownValue("pod:" + liveName + "|" + liveDomain) {
		return true
	}
	return recName != liveName && opts.IsKnownValue("pod:"+liveName)
}

func isEphemeralContainerAddressToken(s string) bool {
	// Every ephemeral address form (IPv4 '.', IPv6 ':', *.pod.cluster.local '.',
	// k8s deployment pod <name>-<hash>-<5char> '-', or scheme:// URL ':')
	// contains at least one of '-', '.', or ':'. Reject plain tokens immediately
	// without allocating strings.ToLower or running netip.ParseAddr.
	hasSep := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '-' || c == '.' || c == ':' {
			hasSep = true
			break
		}
	}
	if !hasSep {
		return false
	}
	if _, _, _, ok := parseEphemeralContainerHostPort(s, false); ok {
		return true
	}
	if strings.Contains(s, "://") && len(s) <= 2048 {
		if u, err := url.Parse(s); err == nil && u.Scheme != "" && u.Host != "" {
			if _, _, _, ok := parseEphemeralContainerHostPort(u.Host, true); ok {
				return true
			}
		}
	}
	return false
}

type ephemeralPairClass uint8

const (
	ephemeralPairNone ephemeralPairClass = iota
	ephemeralPairSame
	ephemeralPairDifferentPodDeployment
)

func splitOptionalHostAndPort(s string) (host, port string, ok bool) {
	host, hasPort, valid := splitOptionalHostPort(s)
	if !valid {
		return "", "", false
	}
	if hasPort {
		port = s[strings.LastIndexByte(s, ':')+1:]
	}
	return host, port, true
}

func matchesPodDeploymentBareHostPort(podVal, podGroup, bareVal string) bool {
	if bareVal == "" || bareVal[0] == '[' {
		return false
	}
	podName, podDomain, _ := strings.Cut(podGroup, "|")
	if podName == "" {
		return false
	}
	_, podPort, ok1 := splitOptionalHostAndPort(podVal)
	bareHost, barePort, ok2 := splitOptionalHostAndPort(bareVal)
	if !ok1 || !ok2 || podPort != barePort {
		return false
	}
	expectedHost := podName
	if podDomain != "" {
		expectedHost = podName + "." + podDomain
	}
	return strings.EqualFold(bareHost, expectedHost)
}

func classifyEphemeralContainerAddressPair(recVal, liveVal string) (ephemeralPairClass, string, string) {
	if rk, rg, rPort, ok1 := parseEphemeralContainerHostPort(recVal, false); ok1 {
		if lk, lg, lPort, ok2 := parseEphemeralContainerHostPort(liveVal, false); ok2 {
			if rk == lk && rg == lg && rPort == lPort {
				return ephemeralPairSame, rg, lg
			}
			if rk == ephemeralAddrPodName && lk == ephemeralAddrPodName && rg != lg {
				return ephemeralPairDifferentPodDeployment, rg, lg
			}
		}
		if rk == ephemeralAddrPodName && matchesPodDeploymentBareHostPort(recVal, rg, liveVal) {
			return ephemeralPairSame, rg, rg
		}
		return ephemeralPairNone, "", ""
	}
	if lk, lg, _, ok2 := parseEphemeralContainerHostPort(liveVal, false); ok2 {
		if lk == ephemeralAddrPodName && matchesPodDeploymentBareHostPort(liveVal, lg, recVal) {
			return ephemeralPairSame, lg, lg
		}
		return ephemeralPairNone, "", ""
	}
	if !strings.Contains(recVal, "://") || !strings.Contains(liveVal, "://") {
		return ephemeralPairNone, "", ""
	}
	if len(recVal) > 2048 || len(liveVal) > 2048 {
		return ephemeralPairNone, "", ""
	}
	ru, err1 := url.Parse(recVal)
	lu, err2 := url.Parse(liveVal)
	if err1 != nil || err2 != nil || ru.Scheme == "" || lu.Scheme == "" || ru.Host == "" || lu.Host == "" {
		return ephemeralPairNone, "", ""
	}
	if !strings.EqualFold(ru.Scheme, lu.Scheme) ||
		ru.User.String() != lu.User.String() ||
		ru.Path != lu.Path ||
		ru.RawPath != lu.RawPath ||
		ru.RawQuery != lu.RawQuery ||
		ru.Fragment != lu.Fragment ||
		ru.Host == lu.Host {
		return ephemeralPairNone, "", ""
	}
	rk, rg, rPort, ok1 := parseEphemeralContainerHostPort(ru.Host, true)
	lk, lg, lPort, ok2 := parseEphemeralContainerHostPort(lu.Host, true)
	if ok1 && ok2 {
		if rk == lk && rg == lg && rPort == lPort {
			return ephemeralPairSame, rg, lg
		}
		if rk == ephemeralAddrPodName && lk == ephemeralAddrPodName && rg != lg {
			return ephemeralPairDifferentPodDeployment, rg, lg
		}
		return ephemeralPairNone, "", ""
	}
	if ok1 && rk == ephemeralAddrPodName && matchesPodDeploymentBareHostPort(ru.Host, rg, lu.Host) {
		return ephemeralPairSame, rg, rg
	}
	if ok2 && lk == ephemeralAddrPodName && matchesPodDeploymentBareHostPort(lu.Host, lg, ru.Host) {
		return ephemeralPairSame, lg, lg
	}
	return ephemeralPairNone, "", ""
}

const (
	dateMaskPlaceholder        = "\x00<DATE>\x00"
	compactDateMaskPlaceholder = "\x00<CDATE>\x00"
	compactDateHourPlaceholder = "\x00<CDH>\x00"
	compactYMMaskPlaceholder   = "\x00<CYM>\x00"
)

func isPureDateMask(s string) bool {
	return s == dateMaskPlaceholder || s == compactDateMaskPlaceholder || s == compactDateHourPlaceholder || s == compactYMMaskPlaceholder || isExtraDateFormMaskPlaceholder(s)
}

func isASCIIAlnumByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func parseNumericTZOffsetLen(s string) int {
	if len(s) < 3 || (s[0] != '+' && s[0] != '-') {
		return 0
	}
	if len(s) >= 6 && isASCIIDigitByte(s[1]) && isASCIIDigitByte(s[2]) &&
		s[3] == ':' && isASCIIDigitByte(s[4]) && isASCIIDigitByte(s[5]) {
		tzHH := int(s[1]-'0')*10 + int(s[2]-'0')
		tzMM := int(s[4]-'0')*10 + int(s[5]-'0')
		if tzHH <= 14 && tzMM <= 59 {
			return 6
		}
	} else if len(s) >= 5 && isASCIIDigitByte(s[1]) && isASCIIDigitByte(s[2]) &&
		isASCIIDigitByte(s[3]) && isASCIIDigitByte(s[4]) {
		tzHH := int(s[1]-'0')*10 + int(s[2]-'0')
		tzMM := int(s[3]-'0')*10 + int(s[4]-'0')
		if tzHH <= 14 && tzMM <= 59 {
			return 5
		}
	} else if isASCIIDigitByte(s[1]) && isASCIIDigitByte(s[2]) {
		tzHH := int(s[1]-'0')*10 + int(s[2]-'0')
		if tzHH <= 14 {
			return 3
		}
	}
	return 0
}

func isShortClockTZAbbr(s string) bool {
	switch s {
	case "UTC", "GMT",
		"EST", "EDT", "CST", "CDT", "MST", "MDT", "PST", "PDT", "AKST", "AKDT",
		"CET", "CEST", "EET", "EEST", "BST", "IST", "JST", "KST", "SGT", "HKT",
		"AEST", "AEDT", "ACST", "ACDT", "AWST", "NZST", "NZDT", "MSK", "PKT",
		"ICT", "PHT", "SAST":
		return true
	}
	return false
}

// parenClockTZNameLen matches an optional parenthesized timezone label emitted
// by JS Date.prototype.toString() immediately after GMT/UTC offsets, e.g.
// " (Coordinated Universal Time)" or " (India Standard Time)" or " (UTC)".
func parenClockTZNameLen(s string) int {
	if len(s) < 6 || s[0] != ' ' || s[1] != '(' {
		return 0
	}
	maxEnd := len(s)
	if maxEnd > 54 {
		maxEnd = 54
	}
	closeIdx := strings.IndexByte(s[2:maxEnd], ')')
	if closeIdx <= 0 {
		return 0
	}
	inner := s[2 : 2+closeIdx]
	if inner == "UTC" || inner == "GMT" || strings.HasPrefix(inner, "GMT+") || strings.HasPrefix(inner, "GMT-") ||
		strings.HasPrefix(inner, "UTC+") || strings.HasPrefix(inner, "UTC-") {
		return 2 + closeIdx + 1
	}
	if !strings.HasSuffix(inner, " Time") {
		return 0
	}
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == ' ' || c == '-') {
			return 0
		}
	}
	return 2 + closeIdx + 1
}

// timeOfDaySuffixLen returns the length of a leading H:MM[:SS][.frac][ AM|PM][tz]
// or HH:MM[:SS][.frac][ AM|PM][tz] suffix at the start of s (0 if none).
// Requires a non-alphanumeric boundary immediately after the matched suffix.
func timeOfDaySuffixLen(s string) int {
	var hh, mm, pos int
	if len(s) >= 5 && isASCIIDigitByte(s[0]) && isASCIIDigitByte(s[1]) && s[2] == ':' &&
		isASCIIDigitByte(s[3]) && isASCIIDigitByte(s[4]) {
		hh = int(s[0]-'0')*10 + int(s[1]-'0')
		mm = int(s[3]-'0')*10 + int(s[4]-'0')
		pos = 5
	} else if len(s) >= 4 && isASCIIDigitByte(s[0]) && s[1] == ':' &&
		isASCIIDigitByte(s[2]) && isASCIIDigitByte(s[3]) {
		hh = int(s[0] - '0')
		mm = int(s[2]-'0')*10 + int(s[3]-'0')
		pos = 4
	} else {
		return 0
	}
	if hh > 23 || mm > 59 {
		return 0
	}
	if pos+3 <= len(s) && s[pos] == ':' && isASCIIDigitByte(s[pos+1]) && isASCIIDigitByte(s[pos+2]) {
		ss := int(s[pos+1]-'0')*10 + int(s[pos+2]-'0')
		if ss > 60 {
			return 0
		}
		pos += 3
		if pos+2 <= len(s) && s[pos] == '.' && isASCIIDigitByte(s[pos+1]) {
			fracStart := pos + 1
			fracEnd := fracStart
			for fracEnd < len(s) && isASCIIDigitByte(s[fracEnd]) && fracEnd-fracStart < 9 {
				fracEnd++
			}
			pos = fracEnd
		}
	}
	// Optional 12-hour AM/PM suffix (e.g. "10:32:11 AM", "2:05:09 pm").
	if hh >= 1 && hh <= 12 && pos+3 <= len(s) && s[pos] == ' ' {
		c1 := s[pos+1] | 0x20
		c2 := s[pos+2] | 0x20
		if (c1 == 'a' || c1 == 'p') && c2 == 'm' && (pos+3 == len(s) || !isASCIIAlnumByte(s[pos+3])) {
			pos += 3
		}
	}
	if pos < len(s) {
		switch s[pos] {
		case 'Z', 'z':
			pos++
		case '+', '-':
			pos += parseNumericTZOffsetLen(s[pos:])
		case ' ':
			tzStart := pos + 1
			tzEnd := tzStart
			for tzEnd < len(s) && tzEnd-tzStart < 4 && s[tzEnd] >= 'A' && s[tzEnd] <= 'Z' {
				tzEnd++
			}
			if tzEnd-tzStart >= 3 {
				tzCode := s[tzStart:tzEnd]
				if (tzCode == "GMT" || tzCode == "UTC") && tzEnd < len(s) && (s[tzEnd] == '+' || s[tzEnd] == '-') {
					if offLen := parseNumericTZOffsetLen(s[tzEnd:]); offLen > 0 {
						candEnd := tzEnd + offLen
						if candEnd == len(s) || !isASCIIAlnumByte(s[candEnd]) {
							pos = candEnd
							pos += parenClockTZNameLen(s[pos:])
						}
					}
				} else if isShortClockTZAbbr(tzCode) && (tzEnd == len(s) || !isASCIIAlnumByte(s[tzEnd])) {
					pos = tzEnd
					if tzCode == "GMT" || tzCode == "UTC" {
						pos += parenClockTZNameLen(s[pos:])
					}
				}
			}
		}
	}
	if pos < len(s) && isASCIIAlnumByte(s[pos]) {
		return 0
	}
	return pos
}

func embeddedDelimitedDateLenAt(s string, i, candLen int, includeTime bool) int {
	end := i + candLen
	if end > len(s) {
		return 0
	}
	sub := s[i:end]
	valid := false
	if candLen == 11 {
		if (sub[2] == '-' && sub[6] == '-') || (sub[4] == '-' && sub[8] == '-') {
			valid = isNonCompactPlainDate(sub)
		}
	} else {
		valid = isAdditionalNumericDate(sub)
	}
	if !valid {
		return 0
	}
	// If includeTime is enabled and the date is followed by T/t, space, or
	// ", " + time-of-day, mask date and time together.
	if includeTime && end < len(s) {
		if s[end] == 'T' || s[end] == 't' || s[end] == ' ' {
			if tLen := timeOfDaySuffixLen(s[end+1:]); tLen > 0 {
				return candLen + 1 + tLen
			}
		} else if end+1 < len(s) && s[end] == ',' && s[end+1] == ' ' {
			if tLen := timeOfDaySuffixLen(s[end+2:]); tLen > 0 {
				return candLen + 2 + tLen
			}
		}
	}
	if end < len(s) && isASCIIAlnumByte(s[end]) {
		return 0
	}
	return candLen
}

// embeddedProseDateCoreLenAt parses an embedded English prose calendar date
// starting at s[i:] in either "<Month> <D|DD>[,] <YYYY>" (e.g. "December 24, 2026",
// "Dec 24, 2026") or "<D|DD> <Month>[,] <YYYY>" (e.g. "24 Dec 2026",
// "24 December 2026"), with optional time-of-day when includeTime is true.
func embeddedProseDateCoreLenAt(s string, i int, includeTime bool) int {
	n := len(s)
	if i+10 > n {
		return 0
	}
	var month, day, pos int
	if isASCIIDigitByte(s[i]) {
		// "<D|DD> <Month>[,] <YYYY>"
		dEnd := i + 1
		if dEnd < n && isASCIIDigitByte(s[dEnd]) {
			dEnd++
		}
		if dEnd >= n || s[dEnd] != ' ' {
			return 0
		}
		var ok bool
		day, ok = parseSmallASCIIInt(s[i:dEnd])
		if !ok || day < 1 || day > 31 {
			return 0
		}
		mStart := dEnd + 1
		mEnd := mStart
		for mEnd < n && mEnd-mStart < 9 && ((s[mEnd] >= 'a' && s[mEnd] <= 'z') || (s[mEnd] >= 'A' && s[mEnd] <= 'Z')) {
			mEnd++
		}
		month, _, _, ok = parseEnglishMonthName(s[mStart:mEnd])
		if !ok {
			return 0
		}
		pos = mEnd
		if pos < n && s[pos] == ',' {
			pos++
		}
		if pos >= n || s[pos] != ' ' {
			return 0
		}
		pos++
	} else {
		// "<Month> <D|DD>[,] <YYYY>"
		mEnd := i
		for mEnd < n && mEnd-i < 9 && ((s[mEnd] >= 'a' && s[mEnd] <= 'z') || (s[mEnd] >= 'A' && s[mEnd] <= 'Z')) {
			mEnd++
		}
		dStart := mEnd + 1
		if mEnd-i < 3 || dStart >= n || s[mEnd] != ' ' || !isASCIIDigitByte(s[dStart]) {
			return 0
		}
		var ok bool
		month, _, _, ok = parseEnglishMonthName(s[i:mEnd])
		if !ok {
			return 0
		}
		dEnd := dStart + 1
		if dEnd < n && isASCIIDigitByte(s[dEnd]) {
			dEnd++
		}
		day, ok = parseSmallASCIIInt(s[dStart:dEnd])
		if !ok || day < 1 || day > 31 {
			return 0
		}
		pos = dEnd
		if pos < n && s[pos] == ',' {
			pos++
		}
		if pos >= n || s[pos] != ' ' {
			return 0
		}
		pos++
	}
	if pos+4 > n || !isAllDigits(s[pos:pos+4]) {
		return 0
	}
	year, ok := parseCalendarYear(s[pos : pos+4])
	if !ok || !isValidCalendarYMD(year, month, day) {
		return 0
	}
	end := pos + 4
	if includeTime && end < n {
		if s[end] == ' ' {
			if tLen := timeOfDaySuffixLen(s[end+1:]); tLen > 0 {
				return (end + 1 + tLen) - i
			}
		} else if end+1 < n && s[end] == ',' && s[end+1] == ' ' {
			if tLen := timeOfDaySuffixLen(s[end+2:]); tLen > 0 {
				return (end + 2 + tLen) - i
			}
		}
	}
	if end < n && isASCIIAlnumByte(s[end]) {
		return 0
	}
	return end - i
}

func embeddedProseDateLenAt(s string, i int, includeTime bool) int {
	c := s[i]
	if isASCIIDigitByte(c) {
		return embeddedProseDateCoreLenAt(s, i, includeTime)
	}
	low := c | 0x20
	switch low {
	case 'j', 'f', 'm', 'a', 's', 'o', 'n', 'd', 't', 'w':
	default:
		return 0
	}
	// Check optional leading "<Weekday>[,] " prefix before a prose date.
	wEnd := i
	for wEnd < len(s) && wEnd-i < 9 && ((s[wEnd] >= 'a' && s[wEnd] <= 'z') || (s[wEnd] >= 'A' && s[wEnd] <= 'Z')) {
		wEnd++
	}
	if wEnd-i < 3 || wEnd >= len(s) {
		return 0
	}
	delim := s[wEnd]
	if delim != ' ' && delim != ',' {
		return 0
	}
	if low == 's' || low == 'm' || low == 't' || low == 'w' || low == 'f' {
		next := wEnd
		if s[next] == ',' {
			next++
		}
		if next+1 < len(s) && s[next] == ' ' {
			nc := s[next+1]
			nlow := nc | 0x20
			if isASCIIDigitByte(nc) || nlow == 'j' || nlow == 'f' || nlow == 'm' || nlow == 'a' || nlow == 's' || nlow == 'o' || nlow == 'n' || nlow == 'd' {
				if isEnglishWeekdayName(s[i:wEnd]) {
					if subLen := embeddedProseDateCoreLenAt(s, next+1, includeTime); subLen > 0 {
						return (next + 1 - i) + subLen
					}
				}
			}
		}
	}
	if delim != ' ' {
		return 0
	}
	return embeddedProseDateCoreLenAt(s, i, includeTime)
}

// hasCalendarYearDigits reports whether s contains 4 consecutive ASCII digits
// representing a calendar year in 1900..2100. Every delimited, prose, or
// compact date recognized by maskEmbeddedDatesWithHours contains such a year.
func hasCalendarYearDigits(s string) bool {
	n := len(s)
	for i := 0; i+4 <= n; i++ {
		c0 := s[i]
		if c0 == '2' {
			c1 := s[i+1]
			if c1 == '0' && isASCIIDigitByte(s[i+2]) && isASCIIDigitByte(s[i+3]) {
				return true
			}
			if c1 == '1' && s[i+2] == '0' && s[i+3] == '0' {
				return true
			}
		} else if c0 == '1' && s[i+1] == '9' && isASCIIDigitByte(s[i+2]) && isASCIIDigitByte(s[i+3]) {
			return true
		}
	}
	return false
}

func maskEmbeddedDates(s string, clock time.Time, includeTime, allowCompact bool) (string, int) {
	masked, count, _ := maskEmbeddedDatesWithHours(s, clock, includeTime, allowCompact)
	return masked, count
}

func maskEmbeddedDatesWithHours(s string, clock time.Time, includeTime, allowCompact bool) (string, int, []string) {
	if len(s) < 6 || len(s) > maxVerdictScanLen || strings.IndexByte(s, 0) >= 0 || !hasCalendarYearDigits(s) {
		return "", 0, nil
	}
	var b strings.Builder
	var compactHours []string
	count := 0
	last := 0
	for i := 0; i+6 <= len(s); {
		if i > 0 && isASCIIAlnumByte(s[i-1]) {
			i++
			continue
		}
		matchedLen := 0
		placeholder := dateMaskPlaceholder
		if isASCIIDigitByte(s[i]) {
			if i+8 <= len(s) {
				for _, candLen := range [4]int{11, 10, 9, 8} {
					if ml := embeddedDelimitedDateLenAt(s, i, candLen, includeTime); ml > 0 {
						matchedLen = ml
						break
					}
				}
			}
			if matchedLen == 0 {
				matchedLen = embeddedProseDateLenAt(s, i, includeTime)
			}
			// Mask compact YYYYMMDDHH (within 400 days), YYYYMMDD (within 400 days),
			// and YYYYMM (within 24 months) near clock inside filenames/paths/keys
			// while leaving far-from-clock numeric IDs untouched.
			if matchedLen == 0 && allowCompact && !clock.IsZero() {
				if i+10 <= len(s) && (i+10 == len(s) || !isASCIIAlnumByte(s[i+10])) &&
					isCompactDateHourWithinWindow(s[i:i+10], clock, MaxRelativeTimeOffset) {
					matchedLen = 10
					placeholder = compactDateHourPlaceholder
					compactHours = append(compactHours, s[i:i+10])
				} else if i+8 <= len(s) && (i+8 == len(s) || !isASCIIAlnumByte(s[i+8])) &&
					isCompactDateWithinWindow(s[i:i+8], clock, MaxRelativeTimeOffset) {
					matchedLen = 8
					placeholder = compactDateMaskPlaceholder
				} else if i+6 <= len(s) && (i+6 == len(s) || !isASCIIAlnumByte(s[i+6])) &&
					isCompactYearMonthWithinWindow(s[i:i+6], clock, 24) {
					matchedLen = 6
					placeholder = compactYMMaskPlaceholder
				}
			}
		} else if (s[i] >= 'A' && s[i] <= 'Z') || (s[i] >= 'a' && s[i] <= 'z') {
			if ml, ph := embeddedExtraDateFormAt(s, i); ml > 0 {
				matchedLen = ml
				placeholder = ph
			} else {
				matchedLen = embeddedProseDateLenAt(s, i, includeTime)
			}
		}
		if matchedLen > 0 {
			if count == 0 {
				b.Grow(len(s))
			}
			b.WriteString(s[last:i])
			b.WriteString(placeholder)
			count++
			i += matchedLen
			last = i
			continue
		}
		i++
	}
	if count == 0 {
		return "", 0, nil
	}
	b.WriteString(s[last:])
	return b.String(), count, compactHours
}

func compactHoursAllCurrentConsistent(recHours, liveHours []string, recClock, liveClock time.Time, extraLoc *time.Location) bool {
	if len(recHours) != len(liveHours) {
		return false
	}
	for i := range recHours {
		if recHours[i] == liveHours[i] {
			continue
		}
		if !isCompactDateHourCurrentConsistent(recHours[i], liveHours[i], recClock, liveClock, extraLoc) {
			return false
		}
	}
	return true
}

func maskedSubstringMatchesWithCurrentHours(maskedOther, maskedSub string, subHours, otherHours []string, valClock, otherClock time.Time, extraLoc *time.Location) bool {
	if len(subHours) == 0 {
		return strings.Contains(maskedOther, maskedSub)
	}
	offset := 0
	for {
		idx := strings.Index(maskedOther[offset:], maskedSub)
		if idx < 0 {
			return false
		}
		pos := offset + idx
		hourIdx := strings.Count(maskedOther[:pos], compactDateHourPlaceholder)
		if hourIdx+len(subHours) <= len(otherHours) &&
			compactHoursAllCurrentConsistent(subHours, otherHours[hourIdx:hourIdx+len(subHours)], valClock, otherClock, extraLoc) {
			return true
		}
		offset = pos + 1
		if offset >= len(maskedOther) {
			return false
		}
	}
}

func isKnownTokenBoundaryByte(b byte) bool {
	if b <= ' ' {
		return true
	}
	switch b {
	case '"', '\'', '`', '=', '&', ';', '?', '#', '/', ':', ',', '{', '}', '[', ']', '(', ')', '<', '>', '|', '\\':
		return true
	}
	return false
}

func isKnownEnclosingWrapperToken(opts Options, text, hourStr string, recSide bool) bool {
	offset := 0
	for {
		idx := strings.Index(text[offset:], hourStr)
		if idx < 0 {
			return false
		}
		pos := offset + idx
		lo := pos
		for lo > 0 && !isKnownTokenBoundaryByte(text[lo-1]) {
			lo--
		}
		hi := pos + len(hourStr)
		for hi < len(text) && !isKnownTokenBoundaryByte(text[hi]) {
			hi++
		}
		checkKnown := func(cand string) bool {
			if cand == "" || len(cand) > MaxJWTLen {
				return false
			}
			if recSide {
				return isKnownRec(opts, cand)
			}
			return isKnownLive(opts, cand)
		}
		hiTrim := hi
		for hiTrim > pos+len(hourStr) && text[hiTrim-1] == '.' {
			hiTrim--
		}
		if checkKnown(text[lo:hiTrim]) {
			return true
		}
		if !isPlainNumber(text[lo:hiTrim]) && !isUnsignedNumber(text[lo:hiTrim]) {
			segLo := lo
			if dot := strings.LastIndexByte(text[lo:pos], '.'); dot >= 0 {
				segLo = lo + dot + 1
			}
			segHi := hiTrim
			if dot := strings.IndexByte(text[pos+len(hourStr):hiTrim], '.'); dot >= 0 {
				segHi = pos + len(hourStr) + dot
			}
			if (segHi < hiTrim && checkKnown(text[lo:segHi])) ||
				(segLo > lo && checkKnown(text[segLo:hiTrim])) ||
				(segLo > lo && segHi < hiTrim && checkKnown(text[segLo:segHi])) {
				return true
			}
		}
		offset = pos + len(hourStr)
		if offset >= len(text) {
			return false
		}
	}
}

// hasEmbeddedDateCoveringOffset reports whether s contains any embedded date
// (delimited, prose, or compact near clock) whose span [start, start+matchedLen]
// reaches offset (start <= offset <= start+matchedLen). Scanning only the small
// window ending at offset avoids allocating or masking multi-kilobyte strings
// whose first difference is already outside any date.
func hasEmbeddedDateCoveringOffset(s string, offset int, clock time.Time, allowCompact bool) bool {
	if offset < 0 || offset > len(s) {
		return false
	}
	const maxDateSpan = 128
	start := 0
	if offset > maxDateSpan {
		start = offset - maxDateSpan
		for start > 0 && isASCIIAlnumByte(s[start-1]) {
			start--
		}
	}
	limit := offset
	if limit >= len(s) {
		limit = len(s) - 1
	}
	for i := start; i <= limit && i+6 <= len(s); i++ {
		if i > 0 && isASCIIAlnumByte(s[i-1]) {
			continue
		}
		matchedLen := 0
		if isASCIIDigitByte(s[i]) {
			if i+8 <= len(s) {
				for _, candLen := range [4]int{11, 10, 9, 8} {
					if ml := embeddedDelimitedDateLenAt(s, i, candLen, true); ml > 0 {
						matchedLen = ml
						break
					}
				}
			}
			if matchedLen == 0 {
				matchedLen = embeddedProseDateLenAt(s, i, true)
			}
			if matchedLen == 0 && allowCompact && !clock.IsZero() {
				if i+10 <= len(s) && (i+10 == len(s) || !isASCIIAlnumByte(s[i+10])) &&
					isCompactDateHourWithinWindow(s[i:i+10], clock, MaxRelativeTimeOffset) {
					matchedLen = 10
				} else if i+8 <= len(s) && (i+8 == len(s) || !isASCIIAlnumByte(s[i+8])) &&
					isCompactDateWithinWindow(s[i:i+8], clock, MaxRelativeTimeOffset) {
					matchedLen = 8
				} else if i+6 <= len(s) && (i+6 == len(s) || !isASCIIAlnumByte(s[i+6])) &&
					isCompactYearMonthWithinWindow(s[i:i+6], clock, 24) {
					matchedLen = 6
				}
			}
		} else if (s[i] >= 'A' && s[i] <= 'Z') || (s[i] >= 'a' && s[i] <= 'z') {
			if ml, _ := embeddedExtraDateFormAt(s, i); ml > 0 {
				matchedLen = ml
			} else {
				matchedLen = embeddedProseDateLenAt(s, i, true)
			}
		}
		if matchedLen > 0 && i+matchedLen >= offset {
			return true
		}
	}
	return false
}

// isSameTemplateWithDifferentDatesPair reports whether recVal and liveVal are
// non-date-scalar strings that each contain at least one bounded delimited
// calendar date/datetime (or near-clock compact date/month), are byte-identical
// after masking those dates, and differ only in the replaced date values
// (e.g. report-2026-12-23 vs report-2026-12-24, sales_20261224.csv vs
// sales_20270102.csv, created:>=2026-12-23T00:00:00Z vs
// created:>=2026-12-24T00:00:00Z, or private-address URLs with dated paths).
// Compact YYYYMMDDHH hour masking does NOT apply to a KNOWN value or token
// that is not the current hour of its own clock.
func isSameTemplateWithDifferentDatesPair(recVal, liveVal string, opts Options) bool {
	if recVal == liveVal || len(recVal) < 7 || len(liveVal) < 7 || len(recVal) > maxVerdictScanLen || len(liveVal) > maxVerdictScanLen {
		return false
	}
	// Date-only check without ephemeral container-address check so
	// private-address URLs with dated paths are handled by the template rule.
	if isTemplateExcludedDateScalar(recVal) || isTemplateExcludedDateScalar(liveVal) {
		return false
	}
	origNowLoc := time.Local
	now := opts.Now
	if now.IsZero() && !opts.RecordedAt.IsZero() {
		now = time.Now().UTC()
	} else if !now.IsZero() {
		origNowLoc = now.Location()
	}
	allowCompact := !opts.RecordedAt.IsZero() && !isNonCalendarFieldName(opts.FieldName)
	// For long (> 256 B) strings, verify that an embedded date actually covers
	// the first differing byte lcp and narrow scanning to a 128-byte margin
	// around [lcp, len-lcs) so identical multi-kilobyte prefixes/suffixes (e.g.
	// LLM document prompts) and non-date-differing mails are handled in O(1).
	recSub, liveSub := recVal, liveVal
	windowed := false
	if len(recVal) > 256 && len(liveVal) > 256 {
		const dateContextMargin = 128
		lcp := commonPrefixLen(recVal, liveVal)
		if !hasEmbeddedDateCoveringOffset(recVal, lcp, opts.RecordedAt, allowCompact) ||
			!hasEmbeddedDateCoveringOffset(liveVal, lcp, now, allowCompact) {
			return false
		}
		lcs := commonSuffixLen(recVal[lcp:], liveVal[lcp:])
		lo := 0
		if lcp > dateContextMargin {
			lo = lcp - dateContextMargin
			for lo > 0 && isASCIIAlnumByte(recVal[lo-1]) {
				lo--
			}
		}
		tailKeep := 0
		if lcs > dateContextMargin {
			tailKeep = lcs - dateContextMargin
			for tailKeep > 0 && isASCIIAlnumByte(recVal[len(recVal)-tailKeep]) {
				tailKeep--
			}
		}
		if lo > 0 || tailKeep > 0 {
			recSub = recVal[lo : len(recVal)-tailKeep]
			liveSub = liveVal[lo : len(liveVal)-tailKeep]
			windowed = true
		}
	}
	// First try delimited-dates-only masking (leaving time-of-day and compact
	// numbers as literal text) so "2026-12-25 09:00" and constant numbers at
	// the compact-month window edge match directly.
	if recMasked, recCount := maskEmbeddedDates(recSub, time.Time{}, false, false); recCount > 0 && (windowed || !isPureDateMask(recMasked)) {
		if liveMasked, liveCount := maskEmbeddedDates(liveSub, time.Time{}, false, false); liveCount == recCount && recMasked == liveMasked {
			return true
		}
	}
	recMasked, recCount, recHours := maskEmbeddedDatesWithHours(recSub, opts.RecordedAt, true, allowCompact)
	if recCount == 0 || (!windowed && isPureDateMask(recMasked)) {
		return false
	}
	liveMasked, liveCount, liveHours := maskEmbeddedDatesWithHours(liveSub, now, true, allowCompact)
	if liveCount != recCount || recMasked != liveMasked {
		return false
	}
	if len(recHours) > 0 && len(recHours) == len(liveHours) {
		wholeKnown := isKnownPair(opts, recVal, liveVal)
		for i := range recHours {
			if recHours[i] == liveHours[i] {
				continue
			}
			if !isCompactDateHourCurrentConsistent(recHours[i], liveHours[i], opts.RecordedAt, now, origNowLoc) {
				if wholeKnown || isKnownPair(opts, recHours[i], liveHours[i]) ||
					isKnownEnclosingWrapperToken(opts, recVal, recHours[i], true) ||
					isKnownEnclosingWrapperToken(opts, liveVal, liveHours[i], false) {
					return false
				}
			}
		}
	}
	return true
}

func isCurrencyAmount(s string) bool {
	if len(s) < 2 || len(s) > 24 {
		return false
	}
	i := 0
	for i < len(s) && i < 3 && s[i] >= 'A' && s[i] <= 'Z' {
		i++
	}
	if i >= len(s) {
		return false
	}
	rest := s[i:]
	switch {
	case strings.HasPrefix(rest, "$"):
		rest = rest[1:]
	case strings.HasPrefix(rest, "\u20ac"):
		rest = rest[len("\u20ac"):]
	case strings.HasPrefix(rest, "\u00a3"):
		rest = rest[len("\u00a3"):]
	case strings.HasPrefix(rest, "\u00a5"):
		rest = rest[len("\u00a5"):]
	case strings.HasPrefix(rest, "\u20b9"):
		rest = rest[len("\u20b9"):]
	default:
		return false
	}
	return isPlainNumber(rest)
}

func isCommaSeparatedShortNumbers(s string) bool {
	if len(s) < 3 || len(s) > 64 || !strings.ContainsRune(s, ',') {
		return false
	}
	parts := strings.Split(s, ",")
	if len(parts) < 2 || len(parts) > 16 {
		return false
	}
	for _, p := range parts {
		if !isShortDigits(p, 9) {
			return false
		}
	}
	return true
}

func isCommaSeparatedShortNumbersPermutation(a, b string) bool {
	if !isCommaSeparatedShortNumbers(a) || !isCommaSeparatedShortNumbers(b) {
		return false
	}
	aParts := strings.Split(a, ",")
	bParts := strings.Split(b, ",")
	if len(aParts) != len(bParts) {
		return false
	}
	slices.Sort(aParts)
	slices.Sort(bParts)
	return slices.Equal(aParts, bParts)
}

func isDifferentCommaSeparatedShortNumbersPair(a, b string) bool {
	if !isCommaSeparatedShortNumbers(a) || !isCommaSeparatedShortNumbers(b) {
		return false
	}
	return !isCommaSeparatedShortNumbersPermutation(a, b)
}

// isStaticDelimitedWord matches a real vowel-bearing ASCII word (2..24
// letters, uniform lower/upper or TitleCase, consonant cluster <= 4) while
// rejecting vowel-less random base36/nanoid strings (e.g. "xkmpqr", "xkpmr")
// and pure-hex random strings >= 4 chars in either case (e.g. "abcdef",
// "cafe", "ABCDEF", "CAFE").
func isStaticDelimitedWord(s string) bool {
	if len(s) < 2 || len(s) > 24 || !isPlainAlphaWord(s) {
		return false
	}
	// Reject pure-hex strings of length >= 4 in either case (short hex IDs
	// such as "req_123456" vs "req_abcdef", "REQ_123456" vs "REQ_ABCDEF",
	// "job-4821" vs "job-cafe", or "JOB-4821" vs "JOB-CAFE").
	if len(s) >= 4 {
		allHexLetters := true
		for i := 0; i < len(s); i++ {
			c := s[i]
			if (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
				allHexLetters = false
				break
			}
		}
		if allHexLetters {
			return false
		}
	}
	hasVowel := false
	consRun := 0
	for i := 0; i < len(s); i++ {
		if isWordVowel(s[i]) {
			hasVowel = true
			consRun = 0
		} else {
			consRun++
			if consRun > 4 {
				return false
			}
		}
	}
	return hasVowel
}

func startsWithUUID36(s string) bool {
	if len(s) < 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	for i := 0; i < 36; i++ {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		c := s[i]
		if !isASCIIDigitByte(c) && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return len(s) == 36 || s[36] == '.' || s[36] == '/' || s[36] == '_' || s[36] == '-' || s[36] == ':'
}

// isWordWithSingleUpperSuffix matches short static tenant/plan/tier identifiers
// consisting of a lowercase vowel word (3..16 letters) followed by a single
// uppercase label (e.g. "tenantA"/"tenantB", "planA"/"planB", "acctA"/"custB").
// Kept strictly outside isPascalOrCamelWord so random 21-22 char tokens in
// MatchIDOrToken are unaffected.
func isWordWithSingleUpperSuffix(s string) bool {
	if len(s) < 4 || len(s) > 17 {
		return false
	}
	last := s[len(s)-1]
	if last < 'A' || last > 'Z' {
		return false
	}
	stem := s[:len(s)-1]
	if !isAllLowerASCII(stem) {
		return false
	}
	for i := 0; i < len(stem); i++ {
		if isWordVowel(stem[i]) {
			return true
		}
	}
	return false
}

// isPlainWordWithUUIDSuffixPair catches cross-tenant keys such as
// "tenantA_<uuid>" vs "tenantB_<uuid>" or "tenantA_<uuid>.txt" vs
// "tenantB_<uuid>.txt" where a differing plain-word prefix (including
// tenantA/tenantB) sits immediately before a delimiter + UUID.
func isPlainWordWithUUIDSuffixPair(a, b string) bool {
	if len(a) < 38 || len(b) < 38 || len(a) > 128 || len(b) > 128 {
		return false
	}
	if strings.ContainsAny(a, " \t\r\n") || strings.ContainsAny(b, " \t\r\n") {
		return false
	}
	cutAtUUID := func(s string) (prefix string, sep byte, tail string, ok bool) {
		for i := 1; i+37 <= len(s); i++ {
			c := s[i]
			if c != '_' && c != '-' && c != ':' && c != '/' {
				continue
			}
			if startsWithUUID36(s[i+1:]) {
				return s[:i], c, s[i+1+36:], true
			}
		}
		return "", 0, "", false
	}
	rp, rSep, rTail, rok := cutAtUUID(a)
	lp, lSep, lTail, lok := cutAtUUID(b)
	if !rok || !lok || rSep != lSep || rTail != lTail || rp == lp {
		return false
	}
	isWord := func(s string) bool {
		return isStrictPlainWords(s) || isWordWithSingleUpperSuffix(s)
	}
	return isWord(rp) && isWord(lp)
}

// isDelimitedWordVsNumberPair matches hyphen/underscore delimited codes where
// one position is a real vowel-bearing word against a short number while all
// other positions are equal (e.g. "SKU-0119" vs "SKU-WRONG", "SKU-0000" vs
// "SKU-DIFF", "SKU-0119" vs "SKU-BAD").
//
// Pairs differing in numbers ("order-1001" vs "order-1002", "acct_100" vs
// "acct_200"), named-month dates ("31-Dec-2026" vs "01-Jan-2027"), prefixed
// random hex/base36 IDs ("req_123456" vs "req_abcdef", "job-4821" vs
// "job-cafe", "ord_049281" vs "ord_xkmpqr"), and multi-segment word diffs
// ("happy-tiger-4821" vs "calm-fox-9103", "SKU-100-A" vs "SKU-200-B") stay
// VerdictUnclear.
func isDelimitedWordVsNumberPair(a, b string) bool {
	if len(a) < 3 || len(b) < 3 || len(a) > 64 || len(b) > 64 {
		return false
	}
	if strings.ContainsAny(a, " \t\r\n./:@?&=+;,{}[]\"'") || strings.ContainsAny(b, " \t\r\n./:@?&=+;,{}[]\"'") {
		return false
	}
	if !strings.ContainsAny(a, "-_") || !strings.ContainsAny(b, "-_") {
		return false
	}
	splitExact := func(s string) ([]string, []byte) {
		var parts []string
		var seps []byte
		start := 0
		for i := 0; i < len(s); i++ {
			if s[i] == '-' || s[i] == '_' {
				parts = append(parts, s[start:i])
				seps = append(seps, s[i])
				start = i + 1
			}
		}
		parts = append(parts, s[start:])
		return parts, seps
	}
	rParts, rSeps := splitExact(a)
	lParts, lSeps := splitExact(b)
	if len(rParts) < 2 || len(rParts) > 6 || len(rParts) != len(lParts) || len(rSeps) != len(lSeps) {
		return false
	}
	for i := range rSeps {
		if rSeps[i] != lSeps[i] {
			return false
		}
	}
	hasWordVsNum := false
	for i := range rParts {
		rp, lp := rParts[i], lParts[i]
		if rp == lp {
			if len(rp) == 0 {
				return false
			}
			continue
		}
		rWord, lWord := isStaticDelimitedWord(rp), isStaticDelimitedWord(lp)
		rNum, lNum := isShortDigits(rp, 9), isShortDigits(lp, 9)
		if (rWord && lNum) || (lWord && rNum) {
			if len(rp) == len(lp) && len(rp) >= 5 {
				return false
			}
			hasWordVsNum = true
			continue
		}
		return false
	}
	return hasWordVsNum
}

func splitFirstComparisonOp(s string) (left, op, right string, ok bool) {
	if len(s) < 2 || len(s) > 256 || strings.Contains(s, "://") {
		return "", "", "", false
	}
	if s[0] == '<' && s[len(s)-1] == '>' {
		return "", "", "", false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '>' || c == '<' {
			end := i + 1
			if end < len(s) && (s[end] == '=' || (c == '<' && s[end] == '>')) {
				end++
			}
			r := s[end:]
			if r == "" || strings.ContainsAny(r, "<>") {
				return "", "", "", false
			}
			return s[:i], s[i:end], r, true
		}
		if (c == '!' || c == '=') && i+1 < len(s) && s[i+1] == '=' {
			r := s[i+2:]
			if r == "" || strings.ContainsAny(r, "<>") {
				return "", "", "", false
			}
			return s[:i], s[i : i+2], r, true
		}
	}
	return "", "", "", false
}

func isPlainListWord(s string) bool {
	if len(s) == 0 || !isASCIIAlpha(s[0]) || !isASCIIAlpha(s[len(s)-1]) {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !isASCIIAlpha(c) && c != '_' && c != '-' {
			return false
		}
	}
	return isPlainAlphaWord(s) || isStrictDelimitedAlphaPhrase(s)
}

func isPlainSignedWord(s string) (hasSign bool, ok bool) {
	if len(s) == 0 {
		return false, false
	}
	if s[0] == '+' || s[0] == '-' {
		return true, isPlainListWord(s[1:])
	}
	return false, isPlainListWord(s)
}

func isSortFilterListCharset(s string) bool {
	if len(s) == 0 || len(s) > 256 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !isASCIIAlpha(c) && c != '_' && c != '-' && c != '+' && c != ':' && c != ',' && c != '|' {
			return false
		}
	}
	return true
}

func classifySortFilterFieldListPair(recVal, liveVal string) (Verdict, bool) {
	if rl, rop, rr, ok1 := splitFirstComparisonOp(recVal); ok1 {
		if ll, lop, lr, ok2 := splitFirstComparisonOp(liveVal); ok2 {
			if rop != lop && rl == ll && rr == lr {
				return VerdictDifferent, true
			}
		}
	}
	if !isSortFilterListCharset(recVal) || !isSortFilterListCharset(liveVal) {
		return VerdictDifferent, false
	}
	var sep byte
	switch {
	case strings.ContainsRune(recVal, ',') || strings.ContainsRune(liveVal, ','):
		sep = ','
	case strings.ContainsRune(recVal, '|') || strings.ContainsRune(liveVal, '|'):
		sep = '|'
	case strings.ContainsRune(recVal, ':') || strings.ContainsRune(liveVal, ':'):
		sep = ':'
	}
	if sep == 0 {
		rSign, rOK := isPlainSignedWord(recVal)
		lSign, lOK := isPlainSignedWord(liveVal)
		if rOK && lOK && (rSign || lSign) {
			return VerdictDifferent, true
		}
		return VerdictDifferent, false
	}
	validItem := func(item string) bool {
		if sep == ':' {
			_, ok := isPlainSignedWord(item)
			return ok
		}
		if strings.ContainsRune(item, ':') {
			sub := strings.Split(item, ":")
			for _, p := range sub {
				if _, ok := isPlainSignedWord(p); !ok {
					return false
				}
			}
			return true
		}
		_, ok := isPlainSignedWord(item)
		return ok
	}
	rItems := strings.Split(recVal, string(sep))
	lItems := strings.Split(liveVal, string(sep))
	if len(rItems) < 2 && len(lItems) < 2 {
		return VerdictDifferent, false
	}
	for _, it := range rItems {
		if !validItem(it) {
			return VerdictDifferent, false
		}
	}
	for _, it := range lItems {
		if !validItem(it) {
			return VerdictDifferent, false
		}
	}
	if len(rItems) == len(lItems) {
		slices.Sort(rItems)
		slices.Sort(lItems)
		if slices.Equal(rItems, lItems) {
			return VerdictUnclear, true
		}
	}
	return VerdictDifferent, true
}

func isStaticEntityOrCodePair(recVal, liveVal string) bool {
	if isWordWithSingleUpperSuffix(recVal) && isWordWithSingleUpperSuffix(liveVal) {
		return true
	}
	if isCurrencyAmount(recVal) && isCurrencyAmount(liveVal) {
		return true
	}
	if isStandaloneCurrencyAmount(recVal) && isStandaloneCurrencyAmount(liveVal) {
		return true
	}
	if recRegion, ok1 := cloudRegionBase(recVal); ok1 {
		if liveRegion, ok2 := cloudRegionBase(liveVal); ok2 && recRegion != liveRegion {
			return true
		}
	}
	if isVersionToken(recVal) && isVersionToken(liveVal) {
		return true
	}
	if isCIDRToken(recVal) && isCIDRToken(liveVal) {
		return true
	}
	if isDottedNumericVersion(recVal) && isDottedNumericVersion(liveVal) {
		return true
	}
	if isFiscalQuarter(recVal) && isFiscalQuarter(liveVal) {
		return true
	}
	if isDifferentCommaSeparatedShortNumbersPair(recVal, liveVal) {
		return true
	}
	if isPlainWordWithUUIDSuffixPair(recVal, liveVal) {
		return true
	}
	return isDelimitedWordVsNumberPair(recVal, liveVal)
}

func hasKnownEmbeddedDiffToken(recVal, liveVal string, opts Options) bool {
	if opts.IsKnownValue == nil && opts.IsKnownRecordedValue == nil && opts.SeenClear == nil {
		return false
	}
	var clockReady bool
	var origNowLoc *time.Location
	var now time.Time
	var allowCompact bool
	var recTodayCache todayDatePairCache
	var liveTodayCache todayDatePairCache
	initClock := func() {
		if clockReady {
			return
		}
		clockReady = true
		origNowLoc = time.Local
		now = opts.Now
		if now.IsZero() && !opts.RecordedAt.IsZero() {
			now = time.Now().UTC()
		} else if !now.IsZero() {
			origNowLoc = now.Location()
		}
		allowCompact = !opts.RecordedAt.IsZero() && !isNonCalendarFieldName(opts.FieldName)
		recTodayCache = todayDatePairCache{
			recAt:     opts.RecordedAt,
			now:       now,
			extraLoc:  origNowLoc,
			fieldName: opts.FieldName,
		}
		liveTodayCache = todayDatePairCache{
			recAt:     now,
			now:       opts.RecordedAt,
			extraLoc:  origNowLoc,
			fieldName: opts.FieldName,
		}
	}
	// When both values split into the same number of delimited pieces, compare
	// piece by piece so swapped known IDs (e.g. follow:A:B vs follow:B:A) are
	// detected even when both token sets are equal. Check the cheap known-set
	// lookup FIRST and run date masking / today checks only when a piece is
	// actually known.
	hasWhitespace := strings.ContainsAny(recVal, " \t\r\n") && strings.ContainsAny(liveVal, " \t\r\n")
	multiWord5 := hasWhitespace && hasAtLeastFreeTextWords(recVal, 5) && hasAtLeastFreeTextWords(liveVal, 5)
	{
		rPos, lPos := 0, 0
		prevRecPiece, prevLivePiece := "", ""
		pieceIdx := 0
		sameRun := 0
		diffPieces := 0
		verifiedEqualCount := false
		foundPieceRefusal := false
		for {
			if sameRun >= 2 && opts.IsInboundPair == nil && rPos < len(recVal) && lPos < len(liveVal) && recVal[rPos] == liveVal[lPos] {
				if eqLen := commonPrefixLen(recVal[rPos:], liveVal[lPos:]); eqLen > 32 {
					skip := eqLen
					if rPos+skip < len(recVal) || lPos+skip < len(liveVal) {
						for skip > 0 && !keyPieceSepTable[recVal[rPos+skip-1]] {
							skip--
						}
					}
					if skip > 0 {
						rPos += skip
						lPos += skip
						sameRun = 0
						continue
					}
				}
			}
			rawRP, nextR, okR := nextKeyPiece(recVal, rPos)
			rawLP, nextL, okL := nextKeyPiece(liveVal, lPos)
			if !okR || !okL {
				if !okR && !okL && pieceIdx >= 2 && foundPieceRefusal {
					return true
				}
				break
			}
			rPos, lPos = nextR, nextL
			pieceIdx++
			if foundPieceRefusal {
				if verifiedEqualCount || recVal[rPos:] == liveVal[lPos:] {
					if pieceIdx >= 2 {
						return true
					}
					if _, _, more := nextKeyPiece(recVal, rPos); more {
						return true
					}
					break
				}
				continue
			}
			rp, lp := rawRP, rawLP
			if rp == lp {
				sameRun++
				prevRecPiece, prevLivePiece = rawRP, rawLP
				continue
			}
			sameRun = 0
			diffPieces++
			if diffPieces == 16 && !verifiedEqualCount {
				if countKeyPieces(recVal[rPos:]) != countKeyPieces(liveVal[lPos:]) {
					break
				}
				verifiedEqualCount = true
			}
			kvKey := ""
			if rk, rv, ok1 := strings.Cut(rp, "="); ok1 && rk != "" && rv != "" {
				if lk, lv, ok2 := strings.Cut(lp, "="); ok2 && rk == lk && lv != "" {
					kvKey = strings.TrimSpace(rk)
					rp, lp = rv, lv
				}
			}
			var knownR, knownL bool
			if multiWord5 {
				knownR = isKnownInMultiWordText(opts, rp, false)
				knownL = !knownR && isKnownInMultiWordText(opts, lp, true)
			} else {
				knownR = len(rp) <= MaxJWTLen && isKnownRec(opts, rp)
				if !knownR || ((kvKey != "" || hasWhitespace) && len(rp) < 6) {
					knownL = len(lp) <= MaxJWTLen && isKnownLive(opts, lp)
				}
			}
			if !knownR && !knownL {
				prevRecPiece, prevLivePiece = rawRP, rawLP
				continue
			}
			pairKind := opts.classifyInboundPairMatch(rp, lp)
			switch pairKind {
			case inboundPairStrong:
				prevRecPiece, prevLivePiece = rawRP, rawLP
				continue
			case inboundPairWeak:
				if kvKey != "" {
					if !isDisallowedWeakInboundPairFieldName(kvKey) &&
						(isIDLikeFieldName(kvKey) ||
							(opts.IsInboundFieldPair != nil && opts.IsInboundFieldPair(kvKey, rp, lp))) {
						prevRecPiece, prevLivePiece = rawRP, rawLP
						continue
					}
					foundPieceRefusal = true
					continue
				}
				keyName := opts.FieldName
				if pieceIdx > 1 && prevRecPiece == prevLivePiece {
					keyName = prevRecPiece
				}
				if !isDisallowedWeakInboundPairFieldName(keyName) &&
					!isDisallowedWeakInboundPairFieldName(opts.FieldName) &&
					(isIDLikeFieldName(keyName) ||
						(opts.IsInboundFieldPair != nil && opts.IsInboundFieldPair(keyName, rp, lp)) ||
						isCompositeURLOrPathWeakPair(recVal, liveVal)) {
					prevRecPiece, prevLivePiece = rawRP, rawLP
					continue
				}
				foundPieceRefusal = true
				continue
			}
			// Do not refuse a short (< 6 bytes) known piece inside a whitespace-
			// separated text or key=value pair simply because its value matches
			// a short header/request token (e.g. "1" under Cf-Ray: 1, took=1->
			// took=3 under Upgrade-Insecure-Requests: 1, or took=12->47 under
			// Content-Length: 47). Check length ONLY on the known side(s) so a
			// >= 6-byte known value paired against a short unknown word ("bob"
			// or "99") still refuses. Disallowed weak learned pairs already
			// flagged foundPieceRefusal above.
			if (kvKey != "" || hasWhitespace) && (!knownR || len(rp) < 6) && (!knownL || len(lp) < 6) {
				prevRecPiece, prevLivePiece = rawRP, rawLP
				continue
			}
			initClock()
			if isSameTemplateWithDifferentDatesPair(rp, lp, opts) || recTodayCache.matchPair(rp, lp) {
				prevRecPiece, prevLivePiece = rawRP, rawLP
				continue
			}
			foundPieceRefusal = true
		}
	}
	// Compare like with like: extract token sets from BOTH sides with the exact
	// same extractKnownTokens function (which decodes percent-encoding, base64
	// JSON, and JWT payloads identically on both sides). Preserve original-case
	// token text for callKnownFn (base64 16B UUID probes are case-sensitive)
	// while comparing set membership case-insensitively.
	filterMultiWordAlpha := multiWord5 && opts.IsInboundPair == nil
	addTokWithDotStems := func(dst *map[string]string, full, tok string) {
		add := func(cand string) {
			if cand == "" || cand == full {
				return
			}
			if filterMultiWordAlpha {
				trimmed := trimTextTokenPunct(cand)
				if len(trimmed) < 6 || isLettersOnlyTextToken(trimmed) {
					return
				}
			}
			if *dst == nil {
				*dst = make(map[string]string, 8)
			}
			key := strings.ToLower(cand)
			if _, exists := (*dst)[key]; !exists {
				(*dst)[key] = cand
			}
		}
		add(tok)
		if !filterMultiWordAlpha || !isLettersOnlyTextToken(tok) {
			visitNonNumericDotStems(tok, add)
		}
	}
	var recToks map[string]string
	var liveToks map[string]string
	if filterMultiWordAlpha {
		extractKnownTokensForMultiWordText(recVal, func(tok string) {
			addTokWithDotStems(&recToks, recVal, tok)
		})
		extractKnownTokensForMultiWordText(liveVal, func(tok string) {
			addTokWithDotStems(&liveToks, liveVal, tok)
		})
	} else {
		extractKnownTokens(recVal, false, func(tok string) {
			addTokWithDotStems(&recToks, recVal, tok)
		})
		extractKnownTokens(liveVal, false, func(tok string) {
			addTokWithDotStems(&liveToks, liveVal, tok)
		})
	}
	if len(recToks) == 0 && len(liveToks) == 0 {
		return false
	}
	var liveMaskedDelimSet map[string]struct{}
	var liveMaskedSet map[string][][]string
	hasMaskedMatchInLive := func(tok string) bool {
		initClock()
		if m, cnt := maskEmbeddedDates(tok, time.Time{}, false, false); cnt > 0 && !isPureDateMask(m) {
			if liveMaskedDelimSet == nil {
				liveMaskedDelimSet = make(map[string]struct{}, len(liveToks))
				for _, lt := range liveToks {
					if lm, lcnt := maskEmbeddedDates(lt, time.Time{}, false, false); lcnt > 0 && !isPureDateMask(lm) {
						liveMaskedDelimSet[strings.ToLower(lm)] = struct{}{}
					}
				}
			}
			if _, ok := liveMaskedDelimSet[strings.ToLower(m)]; ok {
				return true
			}
		}
		m, cnt, recHours := maskEmbeddedDatesWithHours(tok, opts.RecordedAt, true, allowCompact)
		if cnt == 0 {
			return false
		}
		if isPureDateMask(m) {
			if len(recHours) > 0 {
				for _, lt := range liveToks {
					if isCompactDateHourCurrentConsistent(recHours[0], lt, opts.RecordedAt, now, origNowLoc) {
						return true
					}
				}
				return false
			}
			return recTodayCache.matchEmbedded(tok, liveVal)
		}
		if liveMaskedSet == nil {
			liveMaskedSet = make(map[string][][]string, len(liveToks))
			for _, lt := range liveToks {
				if lm, lcnt, lHours := maskEmbeddedDatesWithHours(lt, now, true, allowCompact); lcnt > 0 && !isPureDateMask(lm) {
					lk := strings.ToLower(lm)
					liveMaskedSet[lk] = append(liveMaskedSet[lk], lHours)
				}
			}
		}
		for _, lHours := range liveMaskedSet[strings.ToLower(m)] {
			if compactHoursAllCurrentConsistent(recHours, lHours, opts.RecordedAt, now, origNowLoc) {
				return true
			}
		}
		return false
	}
	var recMaskedDelimSet map[string]struct{}
	var recMaskedSet map[string][][]string
	hasMaskedMatchInRec := func(tok string) bool {
		initClock()
		if m, cnt := maskEmbeddedDates(tok, time.Time{}, false, false); cnt > 0 && !isPureDateMask(m) {
			if recMaskedDelimSet == nil {
				recMaskedDelimSet = make(map[string]struct{}, len(recToks))
				for _, rt := range recToks {
					if rm, rcnt := maskEmbeddedDates(rt, time.Time{}, false, false); rcnt > 0 && !isPureDateMask(rm) {
						recMaskedDelimSet[strings.ToLower(rm)] = struct{}{}
					}
				}
			}
			if _, ok := recMaskedDelimSet[strings.ToLower(m)]; ok {
				return true
			}
		}
		m, cnt, liveHours := maskEmbeddedDatesWithHours(tok, now, true, allowCompact)
		if cnt == 0 {
			return false
		}
		if isPureDateMask(m) {
			if len(liveHours) > 0 {
				for _, rt := range recToks {
					if isCompactDateHourCurrentConsistent(rt, liveHours[0], opts.RecordedAt, now, origNowLoc) {
						return true
					}
				}
				return false
			}
			return liveTodayCache.matchEmbedded(tok, recVal)
		}
		if recMaskedSet == nil {
			recMaskedSet = make(map[string][][]string, len(recToks))
			for _, rt := range recToks {
				if rm, rcnt, rHours := maskEmbeddedDatesWithHours(rt, opts.RecordedAt, true, allowCompact); rcnt > 0 && !isPureDateMask(rm) {
					rk := strings.ToLower(rm)
					recMaskedSet[rk] = append(recMaskedSet[rk], rHours)
				}
			}
		}
		for _, rHours := range recMaskedSet[strings.ToLower(m)] {
			if compactHoursAllCurrentConsistent(rHours, liveHours, opts.RecordedAt, now, origNowLoc) {
				return true
			}
		}
		return false
	}
	var pairSearch *inboundPairTextSearch
	ensurePairSearch := func() *inboundPairTextSearch {
		if pairSearch == nil {
			pairSearch = newInboundPairTextSearch(recVal, liveVal, recToks, liveToks, opts)
		}
		return pairSearch
	}
	for key, tok := range recToks {
		if _, same := liveToks[key]; same {
			continue
		}
		var known bool
		if multiWord5 {
			known = isKnownInMultiWordText(opts, tok, false)
		} else {
			known = isKnownRec(opts, tok)
		}
		if known {
			if opts.IsInboundPair != nil && ensurePairSearch().matchRecToken(tok) {
				continue
			}
			if hasMaskedMatchInLive(tok) {
				continue
			}
			return true
		}
	}
	for key, tok := range liveToks {
		if _, same := recToks[key]; same {
			continue
		}
		var known bool
		if multiWord5 {
			known = isKnownInMultiWordText(opts, tok, true)
		} else {
			known = isKnownLive(opts, tok)
		}
		if known {
			if opts.IsInboundPair != nil && ensurePairSearch().matchLiveToken(tok) {
				continue
			}
			if hasMaskedMatchInRec(tok) {
				continue
			}
			return true
		}
	}
	return false
}

func jsonTextHasDifferentLeaf(recVal, liveVal string, opts Options, isTokenClaims, skipVolatileKnown bool, depth int) bool {
	var recAny, liveAny any
	rDec := json.NewDecoder(strings.NewReader(recVal))
	rDec.UseNumber()
	if err := rDec.Decode(&recAny); err != nil || recAny == nil {
		return false
	}
	lDec := json.NewDecoder(strings.NewReader(liveVal))
	lDec.UseNumber()
	if err := lDec.Decode(&liveAny); err != nil || liveAny == nil {
		return false
	}
	return jsonValuesHaveDifferentLeaf(recAny, liveAny, opts.FieldName, opts, isTokenClaims, skipVolatileKnown, depth)
}

func jsonValuesHaveDifferentLeaf(rv, lv any, fieldName string, opts Options, isTokenClaims, skipVolatileKnown bool, depth int) bool {
	if depth > 32 {
		return false
	}
	switch r := rv.(type) {
	case map[string]any:
		l, ok := lv.(map[string]any)
		if !ok {
			return true
		}
		if len(r) > 4096 || len(l) > 4096 {
			return false
		}
		for k, rChild := range r {
			lChild, exists := l[k]
			if !exists {
				if isTokenClaims && jwtVolatileClaims[k] {
					continue
				}
				return true
			}
			if isTokenClaims && jwtVolatileClaims[k] {
				if !skipVolatileKnown {
					if rs, ok1 := jsonScalarToString(rChild); ok1 {
						if ls, ok2 := jsonScalarToString(lChild); ok2 && rs != ls && isKnownPair(opts, rs, ls) {
							return true
						}
					}
				}
				continue
			}
			if jsonValuesHaveDifferentLeaf(rChild, lChild, k, opts, isTokenClaims, skipVolatileKnown, depth+1) {
				return true
			}
		}
		for k := range l {
			if _, exists := r[k]; !exists {
				if isTokenClaims && jwtVolatileClaims[k] {
					continue
				}
				return true
			}
		}
		return false
	case []any:
		l, ok := lv.([]any)
		if !ok {
			return true
		}
		subOpts := opts
		subOpts.FieldName = fieldName
		if v, _, _, matched := MatchDateArrayVerdict(r, l, subOpts); matched {
			return v == VerdictDifferent
		}
		if len(r) != len(l) {
			return true
		}
		for i := range r {
			if jsonValuesHaveDifferentLeaf(r[i], l[i], fieldName, opts, isTokenClaims, skipVolatileKnown, depth+1) {
				return true
			}
		}
		return false
	case bool:
		l, ok := lv.(bool)
		return !ok || r != l
	case nil:
		return lv != nil
	default:
		rs, ok1 := jsonScalarToString(rv)
		ls, ok2 := jsonScalarToString(lv)
		if !ok1 || !ok2 {
			return true
		}
		if rs == ls {
			return false
		}
		subOpts := opts
		subOpts.FieldName = fieldName
		subOpts.CutPiece = false
		v, _, _ := matchValueVerdictDepth(rs, ls, subOpts, depth+1)
		return v == VerdictDifferent
	}
}

func decodeJWTHeader(jwt string) (map[string]any, bool) {
	d1 := strings.IndexByte(jwt, '.')
	if d1 < 4 {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(jwt[:d1])
	if err != nil {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var hdr map[string]any
	if err := dec.Decode(&hdr); err != nil || hdr == nil {
		return nil, false
	}
	return hdr, true
}

func jwtPairHasDifferentClaim(recVal, liveVal string, opts Options, rotated bool, depth int) bool {
	recHdr, okH1 := decodeJWTHeader(recVal)
	liveHdr, okH2 := decodeJWTHeader(liveVal)
	if okH1 && okH2 {
		// Any JWT header algorithm change (e.g. HS256 -> none or RS256 -> HS256)
		// is always a real difference.
		if rAlg, _ := recHdr["alg"].(string); rAlg != "" {
			if lAlg, _ := liveHdr["alg"].(string); lAlg != rAlg {
				return true
			}
		}
		if jsonValuesHaveDifferentLeaf(recHdr, liveHdr, opts.FieldName, opts, false, false, depth) {
			return true
		}
	}
	recPay, ok1 := decodeJWTPayload(recVal)
	livePay, ok2 := decodeJWTPayload(liveVal)
	if !ok1 || !ok2 {
		return false
	}
	// Preserve IsKnownValue and IsKnownRecordedValue on identity claims (sub,
	// tid, oid, tenant_id, etc.) even when rotated is true; only volatile JWT
	// claims (iat, exp, nbf, jti, sid) skip known-value checks on rotation.
	return jsonValuesHaveDifferentLeaf(recPay, livePay, opts.FieldName, opts, true, rotated, depth)
}

func tryDecodeShortBase64JSON(s string) ([]byte, bool) {
	if len(s) < 8 || len(s) >= 16 || len(s)%4 == 1 {
		return nil, false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isB64 := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/' || c == '-' || c == '_' || c == '='
		if !isB64 {
			return nil, false
		}
	}
	var dec []byte
	var err error
	if strings.ContainsAny(s, "-_") {
		if strings.ContainsRune(s, '=') {
			dec, err = base64.URLEncoding.DecodeString(s)
		} else {
			dec, err = base64.RawURLEncoding.DecodeString(s)
		}
	} else {
		if strings.ContainsRune(s, '=') {
			dec, err = base64.StdEncoding.DecodeString(s)
		} else {
			dec, err = base64.RawStdEncoding.DecodeString(s)
		}
	}
	if err != nil || !isJSONPayload(dec) {
		return nil, false
	}
	return dec, true
}

func base64PayloadHasDifferentLeaf(recVal, liveVal string, opts Options, rotated bool, depth int) bool {
	uRec := unescapeIfPercentEncoded(recVal)
	uLive := unescapeIfPercentEncoded(liveVal)
	rDec, _, rOk := tryDecodeBase64Candidate(uRec)
	rShort := false
	if !rOk {
		rDec, rOk = tryDecodeShortBase64JSON(uRec)
		rShort = rOk
	}
	lDec, _, lOk := tryDecodeBase64Candidate(uLive)
	lShort := false
	if !lOk {
		lDec, lOk = tryDecodeShortBase64JSON(uLive)
		lShort = lOk
	}
	if !rOk || !lOk {
		return false
	}
	if isJSONPayload(rDec) && isJSONPayload(lDec) {
		return jsonTextHasDifferentLeaf(string(rDec), string(lDec), opts, true, rotated, depth)
	}
	if !rShort && !lShort && len(rDec) >= 4 && len(lDec) >= 4 && isPrintableUTF8Text(rDec) && isPrintableUTF8Text(lDec) {
		v, _, _ := matchValueVerdictDepth(string(rDec), string(lDec), opts, depth)
		return v == VerdictDifferent
	}
	return false
}

func jsonScalarToString(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case json.Number:
		return x.String(), true
	default:
		return "", false
	}
}
