package dynamicval

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// KnownSet tracks values known from the staged recorded mock set and/or the
// open test's inbound request so dynamicval refuses to treat entity IDs,
// inputs, or fixture values as "changing by nature".
//
// Origin model:
// - Values seen in the test's own inbound request or in any recorded answer
// ("from outside") are stored in outside and refuse both recVal and liveVal.
// - Values seen only in outgoing recorded requests ("made by the app") are
// stored in recordedOnly and refuse liveVal (preventing cross-mock or
// cross-tenant swaps) without blocking an app-minted ID repeated across two
// outgoing calls on the recorded side.
//
// Concurrency: KnownSet is safe for concurrent Add* and Contains* calls via an
// internal sync.RWMutex; callers that build a per-staging immutable snapshot
// still benefit from lock-free contention under RLock.
//
// Lookups are case-folded, whitespace-trimmed, and UUID-normalized (dashed and
// dashless forms share one canonical form) so uppercase/lowercase or
// dashed/dashless UUIDs, ObjectIDs, ULIDs, and hex IDs match consistently.
type KnownSet struct {
	mu sync.RWMutex
	// outside holds values seen in the open test's inbound request or in a
	// recorded answer ("from outside").
	outside map[string]struct{}
	// recOwner maps normalized value -> first mock name that contained it (via
	// legacy AddRecorded), or "" once observed in >= 2 distinct recorded mocks.
	recOwner map[string]string
	// outgoing holds values seen only in outgoing recorded requests ("made by
	// the app"): refuses liveVal swaps without refusing recVal.
	outgoing map[string]struct{}
}

// NewKnownSet returns an empty KnownSet.
func NewKnownSet() *KnownSet {
	return &KnownSet{
		outside:  make(map[string]struct{}),
		recOwner: make(map[string]string),
		outgoing: make(map[string]struct{}),
	}
}

// Add registers v as a known value (from the open test's inbound request or
// external known entity set), refusing both recVal and liveVal matches on v.
func (s *KnownSet) Add(v string) {
	s.AddInbound(v)
}

// AddInbound registers v as coming from the open test's own inbound request
// ("from outside").
func (s *KnownSet) AddInbound(v string) {
	if s == nil {
		return
	}
	nv := normalizeKnownValue(v)
	if nv == "" {
		return
	}
	s.mu.Lock()
	if s.outside == nil {
		s.outside = make(map[string]struct{})
	}
	if _, exists := s.outside[nv]; !exists {
		// Clone only on new insertion so zero-copy lowercase subslices of
		// multi-MB request/response bodies never pin backing buffers on heap.
		s.outside[strings.Clone(nv)] = struct{}{}
	}
	s.mu.Unlock()
}

// AddAnswer registers v as coming from a recorded answer ("from outside").
// Recording-clock timestamps and plain dates are skipped so answers recorded
// in the same second or calendar day do not self-poison clock matching.
func (s *KnownSet) AddAnswer(v string) {
	if s == nil {
		return
	}
	trimmed := strings.TrimSpace(v)
	if trimmed == "" || isTimestampOrDateToken(trimmed) {
		return
	}
	nv := normalizeKnownValue(trimmed)
	if nv == "" {
		return
	}
	s.mu.Lock()
	if s.outside == nil {
		s.outside = make(map[string]struct{})
	}
	if _, exists := s.outside[nv]; !exists {
		s.outside[strings.Clone(nv)] = struct{}{}
	}
	s.mu.Unlock()
}

// AddOutgoingRequest registers v as appearing in an outgoing recorded request
// ("made by the app"). It refuses liveVal matching v (so another recording's
// value cannot be swapped in) without marking recVal as "from outside" even
// when the app sent the same minted ID in two outgoing calls.
func (s *KnownSet) AddOutgoingRequest(v string) {
	if s == nil {
		return
	}
	trimmed := strings.TrimSpace(v)
	if trimmed == "" || isTimestampOrDateToken(trimmed) {
		return
	}
	nv := normalizeKnownValue(trimmed)
	if nv == "" {
		return
	}
	s.mu.Lock()
	if s.outgoing == nil {
		s.outgoing = make(map[string]struct{})
	}
	if _, exists := s.outgoing[nv]; !exists {
		s.outgoing[strings.Clone(nv)] = struct{}{}
	}
	s.mu.Unlock()
}

// AddRecorded registers v as appearing inside the recorded mock named mockName.
// Recording-clock timestamps and plain dates are filtered out here in ONE place
// so mocks recorded in the same second or calendar day (whether via body,
// URLParams, or headers) never self-poison KnownSet, while AddInbound still
// indexes inbound request dates/timestamps for Rule 1.
func (s *KnownSet) AddRecorded(mockName, v string) {
	if s == nil {
		return
	}
	trimmed := strings.TrimSpace(v)
	if trimmed == "" || isTimestampOrDateToken(trimmed) {
		return
	}
	nv := normalizeKnownValue(trimmed)
	if nv == "" {
		return
	}
	s.mu.Lock()
	if s.recOwner == nil {
		s.recOwner = make(map[string]string)
	}
	prev, exists := s.recOwner[nv]
	if !exists {
		// Clone only on new insertion so disk-streamed multi-MB mock bodies
		// can be garbage-collected immediately after indexing.
		key := strings.Clone(nv)
		if mockName == "" {
			s.recOwner[key] = ""
		} else {
			s.recOwner[key] = strings.Clone(mockName)
		}
		s.mu.Unlock()
		return
	}
	if prev != "" && prev != mockName {
		s.recOwner[nv] = ""
	}
	s.mu.Unlock()
}

// AddTokensFromText extracts candidate ID, token, date, and credential values
// from free text (URLs, JSON bodies, headers, SQL/Mongo strings) and adds them
// as inbound/external known values.
func (s *KnownSet) AddTokensFromText(text string) {
	if s == nil || text == "" {
		return
	}
	extractKnownTokens(text, false, func(tok string) {
		s.AddInbound(tok)
	})
}

// AddInboundTokensFromText extracts tokens from inbound request text and adds
// them via AddInbound.
func (s *KnownSet) AddInboundTokensFromText(text string) {
	s.AddTokensFromText(text)
}

// AddAnswerTokensFromText extracts tokens from a recorded answer's text and
// adds them via AddAnswer ("from outside").
func (s *KnownSet) AddAnswerTokensFromText(text string) {
	if s == nil || text == "" {
		return
	}
	extractKnownTokens(text, true, func(tok string) {
		s.AddAnswer(tok)
	})
}

// AddOutgoingRequestTokensFromText extracts tokens from a recorded outgoing
// request's text and adds them via AddOutgoingRequest ("made by the app").
func (s *KnownSet) AddOutgoingRequestTokensFromText(text string) {
	if s == nil || text == "" {
		return
	}
	extractKnownTokens(text, true, func(tok string) {
		s.AddOutgoingRequest(tok)
	})
}

// AddRecordedTokensFromText extracts tokens from a recorded mock's text and
// adds them via AddRecorded(mockName, tok). Recording-clock timestamps and
// plain dates are skipped here (inbound dates are still indexed by
// AddInboundTokensFromText, and non-today/non-offset dates are refused by
// Rule 5) so >=2 mocks recorded in the same wall-clock second or calendar day
// never self-poison KnownSet.
func (s *KnownSet) AddRecordedTokensFromText(mockName, text string) {
	if s == nil || text == "" {
		return
	}
	extractKnownTokens(text, true, func(tok string) {
		s.AddRecorded(mockName, tok)
	})
}

// Contains reports whether v is known (present in inbound/answer values OR any
// recorded mock in the set).
func (s *KnownSet) Contains(v string) bool {
	return s.ContainsAny(v)
}

// ContainsAny reports whether v is present in inbound/answer values OR in at
// least one recorded mock of the set (outgoing or legacy recorded). Used to
// check liveVal (which is guaranteed != recVal, so any hit in the recorded set
// means liveVal belongs to another mock or field).
func (s *KnownSet) ContainsAny(v string) bool {
	if s == nil {
		return false
	}
	nv := normalizeKnownValue(v)
	if nv == "" {
		return false
	}
	s.mu.RLock()
	if _, ok := s.outside[nv]; ok {
		s.mu.RUnlock()
		return true
	}
	if _, ok := s.outgoing[nv]; ok {
		s.mu.RUnlock()
		return true
	}
	_, ok := s.recOwner[nv]
	s.mu.RUnlock()
	return ok
}

// ContainsSharedOrInbound reports whether v is "from outside" (present in
// inbound request or recorded answers) OR appeared in >= 2 distinct recorded
// mocks via legacy AddRecorded. Values registered only via AddOutgoingRequest
// return false so an ID the app minted and sent in two calls is not refused on
// the recorded side.
func (s *KnownSet) ContainsSharedOrInbound(v string) bool {
	if s == nil {
		return false
	}
	nv := normalizeKnownValue(v)
	if nv == "" {
		return false
	}
	s.mu.RLock()
	if _, ok := s.outside[nv]; ok {
		s.mu.RUnlock()
		return true
	}
	owner, ok := s.recOwner[nv]
	s.mu.RUnlock()
	return ok && owner == ""
}

// Len returns the approximate number of distinct known values stored.
func (s *KnownSet) Len() int {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := len(s.outside)
	for k := range s.recOwner {
		if _, dup := s.outside[k]; !dup {
			n++
		}
	}
	for k := range s.outgoing {
		if _, dup1 := s.outside[k]; dup1 {
			continue
		}
		if _, dup2 := s.recOwner[k]; dup2 {
			continue
		}
		n++
	}
	return n
}

// normalizeKnownValue trims whitespace, lower-cases ASCII, and canonicalizes
// 36-char dashed UUIDs to 32-char dashless hex so dashed and dashless UUID
// representations always match each other in KnownSet.
func normalizeKnownValue(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	if isAnyUUIDSyntax(v) {
		return stripDashesLower32(v)
	}
	return strings.ToLower(v)
}

func isTokenSplitByte(c byte) bool {
	switch c {
	case ' ', '\t', '\r', '\n', '"', '\'', '\\', ',', ';', '{', '}', '[', ']', '(', ')', '?', '&', '=', '<', '>':
		return true
	}
	return false
}

// isFollowedByTimeOfDay reports whether text[pos:] begins with " HH:MM:SS"
// (e.g. a SQL/Python space-separated datetime "2026-12-23 10:00:00"), so we
// do NOT split the date prefix off as a standalone known plain date that would
// poison same-day "today" matching across multiple recorded mocks.
func isFollowedByTimeOfDay(text string, pos int) bool {
	if pos+9 > len(text) || text[pos] != ' ' {
		return false
	}
	t := text[pos+1 : pos+9]
	return t[0] >= '0' && t[0] <= '9' &&
		t[1] >= '0' && t[1] <= '9' &&
		t[2] == ':' &&
		t[3] >= '0' && t[3] <= '9' &&
		t[4] >= '0' && t[4] <= '9' &&
		t[5] == ':' &&
		t[6] >= '0' && t[6] <= '9' &&
		t[7] >= '0' && t[7] <= '9'
}

// extractKnownTokens splits the full text on structural delimiters (including
// backslashes so escaped JSON strings in Mongo/SNS/SQS payloads yield clean
// tokens) and emits full tokens plus any inner segments split by path/prefix/
// suffix delimiters ('/', ':', '_', '-', '.') so embedded UUIDs, ObjectIDs,
// ULIDs, KSUIDs, hex IDs, and plain dates are captured in one place. When
// skipTimestamps is true (for recorded-mock indexing), tokens that parse as
// timestamps or plain dates are omitted so mocks recorded in the same second
// or day never self-poison.
func extractKnownTokens(text string, skipTimestamps bool, emit func(tok string)) {
	i := 0
	for i < len(text) {
		for i < len(text) && isTokenSplitByte(text[i]) {
			i++
		}
		start := i
		for i < len(text) && !isTokenSplitByte(text[i]) {
			i++
		}
		if i <= start {
			continue
		}
		tok := strings.TrimLeft(text[start:i], ":")
		// Preserve space-separated SQL/Python datetimes as a single token so
		// recording-day timestamps don't emit bare "YYYY-MM-DD" into KnownSet,
		// while still indexing the full datetime for inbound text (!skipTimestamps).
		if isPlainDate(tok) && isFollowedByTimeOfDay(text, i) {
			i++ // consume space
			for i < len(text) && !isTokenSplitByte(text[i]) {
				i++
			}
			if !skipTimestamps {
				emit(text[start:i])
			}
			continue
		}
		if len(tok) < 6 || len(tok) > MaxJWTLen {
			continue
		}
		if skipTimestamps && isTimestampOrDateToken(tok) {
			continue
		}
		emit(tok)
		emitEmbeddedSegments(tok, skipTimestamps, emit)
	}
}

func isTimestampOrDateToken(tok string) bool {
	if plainDateKind(tok) != plainDateNone {
		return true
	}
	_, fmtKind := parseTimestamp(tok, time.UTC)
	// Never skip 19-digit Unix nanoseconds from recorded KnownSet indexing:
	// two sequential mocks never collide at the exact same nanosecond, whereas
	// 19-digit numbers collide with the entire Twitter/Discord/Instagram
	// Snowflake ID space.
	return fmtKind != tsFormatNone && fmtKind != tsFormatUnixNano
}

func emitEmbeddedSegments(tok string, skipTimestamps bool, emit func(tok string)) {
	if strings.ContainsRune(tok, '/') {
		for _, seg := range strings.Split(tok, "/") {
			if len(seg) >= 6 {
				if !skipTimestamps || !isTimestampOrDateToken(seg) {
					emit(seg)
				}
				emitPrefixSuffixInner(seg, skipTimestamps, emit)
			}
		}
		return
	}
	emitPrefixSuffixInner(tok, skipTimestamps, emit)
}

func emitPrefixSuffixInner(seg string, skipTimestamps bool, emit func(tok string)) {
	// Collect delimiter positions so we capture single-sided wrappers
	// ("cust_<uuid>", "<uuid>.json") AND two-sided wrappers without '/'
	// ("cust_<uuid>.json", "req-<oid>-v1").
	var delims [32]int
	n := 0
	for i := 0; i < len(seg) && n < len(delims); i++ {
		c := seg[i]
		if c == ':' || c == '_' || c == '-' || c == '.' {
			delims[n] = i
			n++
		}
	}
	if n == 0 {
		return
	}
	emitIfID := func(sub string) {
		if len(sub) < 10 {
			return
		}
		if isBareStructuredID(sub) || isAnyUUIDSyntax(sub) || (!skipTimestamps && plainDateKind(sub) != plainDateNone) {
			emit(sub)
		}
	}
	for a := 0; a < n; a++ {
		idx := delims[a]
		emitIfID(seg[:idx])
		emitIfID(seg[idx+1:])
		for b := a + 1; b < n; b++ {
			emitIfID(seg[idx+1 : delims[b]])
		}
	}
}

// RefusalMessage returns a standardized diagnostic naming field and telling the
// user how to mark it as changing in keploy.yml when dynamicval refuses a diff.
func RefusalMessage(field string) string {
	field = strings.TrimSpace(field)
	if field == "" {
		return "value changed and does not match any safe per-run dynamic class; if it intentionally changes on every run, add the field under noise in keploy.yml"
	}
	return fmt.Sprintf("field %q changed and does not match any safe per-run dynamic class; if it intentionally changes on every run, add %q under noise in keploy.yml", field, field)
}

func previewValue(v string) string {
	const maxLen = 64
	if len(v) <= maxLen {
		return v
	}
	return v[:maxLen-3] + "..."
}

// RefusalMessageWithValues formats a standardized refusal diagnostic naming
// field and bounded previews of both recorded and live values.
func RefusalMessageWithValues(field, recVal, liveVal string) string {
	field = strings.TrimSpace(field)
	rv := previewValue(recVal)
	lv := previewValue(liveVal)
	if field == "" {
		return fmt.Sprintf("value changed (recorded %q, live %q) and does not match any safe per-run dynamic class; if it intentionally changes on every run, add the field under noise in keploy.yml", rv, lv)
	}
	return fmt.Sprintf("field %q changed (recorded %q, live %q) and does not match any safe per-run dynamic class; if it intentionally changes on every run, add %q under noise in keploy.yml", field, rv, lv, field)
}

func knownRefusalMessageWithValues(field, recVal, liveVal string) string {
	field = strings.TrimSpace(field)
	rv := previewValue(recVal)
	lv := previewValue(liveVal)
	if field == "" {
		return fmt.Sprintf("value (recorded %q, live %q) matches a known value from the recorded set or inbound request and is treated as exact; if it intentionally changes on every run, add the field under noise in keploy.yml", rv, lv)
	}
	return fmt.Sprintf("field %q (recorded %q, live %q) matches a known value from the recorded set or inbound request and is treated as exact; if it intentionally changes on every run, add %q under noise in keploy.yml", field, rv, lv, field)
}
