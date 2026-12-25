package dynamicval

import (
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// commonUTCOffsets matches the fixed UTC offsets (-12..+14h plus half/quarter
// hour zones) used for date/month/year/hour/minute bucket matching across SQL
// parsers.
var commonTableUTCOffsets = func() []*time.Location {
	mins := []int{
		0, 330, 345, 570, 630, -210, 210, 270, 390, 525, 765,
	}
	for h := -12; h <= 14; h++ {
		if h != 0 {
			mins = append(mins, h*60)
		}
	}
	locs := make([]*time.Location, 0, len(mins))
	for _, m := range mins {
		locs = append(locs, time.FixedZone("", m*60))
	}
	return locs
}()

// TableNamePairMemory records dynamic (recorded <-> live) table/schema name
// pairs established during a session/test so a later call in the same session
// prefers the candidate whose recorded table matches the already-known pair.
type TableNamePairMemory struct {
	hasAny    atomic.Bool
	mu        sync.Mutex
	recToLive map[string]string
	liveToRec map[string]string
}

// HasAny reports in O(1) without locking whether any dynamic table pair has
// been recorded in this session.
func (m *TableNamePairMemory) HasAny() bool {
	return m != nil && m.hasAny.Load()
}

// Clear drops all remembered session pairs (e.g. on restage / session reset).
func (m *TableNamePairMemory) Clear() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.recToLive = nil
	m.liveToRec = nil
	m.hasAny.Store(false)
	m.mu.Unlock()
}

// Record remembers that recorded table recName corresponded to live table
// liveName in the current session. Equal or empty names are ignored.
func (m *TableNamePairMemory) Record(recName, liveName string) {
	if m == nil || recName == "" || liveName == "" || recName == liveName {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.recToLive == nil {
		m.recToLive = make(map[string]string, 8)
		m.liveToRec = make(map[string]string, 8)
	}
	if len(m.recToLive) >= 512 {
		return
	}
	if prevLive, ok := m.recToLive[recName]; ok && prevLive != liveName {
		if m.liveToRec[prevLive] == recName {
			delete(m.liveToRec, prevLive)
		}
	}
	if prevRec, ok := m.liveToRec[liveName]; ok && prevRec != recName {
		if m.recToLive[prevRec] == liveName {
			delete(m.recToLive, prevRec)
		}
	}
	m.recToLive[recName] = liveName
	m.liveToRec[liveName] = recName
	m.hasAny.Store(true)
}

// Matches reports whether (recName, liveName) matches a pair already observed
// in this session without conflicting with another mapping.
func (m *TableNamePairMemory) Matches(recName, liveName string) bool {
	if m == nil || recName == "" || liveName == "" || recName == liveName {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.recToLive) == 0 {
		return false
	}
	if mappedLive, ok := m.recToLive[recName]; ok && mappedLive == liveName && m.liveToRec[liveName] == recName {
		return true
	}
	return false
}

// Conflicts reports whether recName is already bound to a different live name
// or liveName is already bound to a different recorded name in this session.
func (m *TableNamePairMemory) Conflicts(recName, liveName string) bool {
	if m == nil || recName == "" || liveName == "" || recName == liveName {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.recToLive) == 0 {
		return false
	}
	if mappedLive, ok := m.recToLive[recName]; ok && mappedLive != liveName {
		return true
	}
	if mappedRec, ok := m.liveToRec[liveName]; ok && mappedRec != recName {
		return true
	}
	return false
}

// IsPlainWordVsDynamicListPair reports whether one side of an unordered list
// pair check is a plain word/word-phrase (e.g. "pending", "shipped",
// "in_progress") while the other side is not (e.g. a UUID, token, timestamp,
// hex ID, or number). A plain word must never pair with a dynamic ID/token/time
// inside a bipartite list search.
func IsPlainWordVsDynamicListPair(a, b string) bool {
	if a == "" || b == "" || a == b {
		return false
	}
	wordA := isPlainAlphaWord(a) || isWordPhrase(a)
	wordB := isPlainAlphaWord(b) || isWordPhrase(b)
	return wordA != wordB
}

// MatchTableNameVerdict is the shared SQL table/schema name and Redis key/field
// classifier for exact serving:
//   - identical names -> VerdictAppMinted;
//   - known value (from an earlier response or inbound request) -> VerdictDifferent;
//   - delimited rounded time bucket (date, hour, minute, YYYYMM / YYYY_MM /
//     YYYY-MM matching RecordedAt vs Now month, or 4-digit YYYY matching
//     RecordedAt vs Now year) -> VerdictAppMinted (historical/static dates such
//     as 2020_01 vs 2020_02 or 20200101 vs 20200102 stay VerdictDifferent);
//   - after trimming equal delimiter-bounded prefix/suffix (at . _ - : /):
//   - Case 2a: whole differing rest is one app-made token on both sides
//     (UUID, ULID, CUID, 21-char or compact 10..19-char NanoID which may
//     contain '_' and '-', timestamp) without differing lowercase word edges
//     -> VerdictAppMinted;
//   - Case 2b: else part by part (same number of parts and same delimiters):
//     each differing part must be app-made, a current rounded time bucket,
//     a 5+ digit non-calendar temp-table number (VerdictUnclear), or a >=8
//     char hex token with both letters and digits (VerdictUnclear); two
//     different words, word vs token, short numbers (<5 digits), static
//     calendar stamps, or version parts stay VerdictDifferent.
func MatchTableNameVerdict(recName, liveName string, opts Options) (Verdict, string) {
	return matchTableNameVerdictDepth(recName, liveName, opts, 0)
}

func matchTableNameVerdictDepth(recName, liveName string, opts Options, depth int) (Verdict, string) {
	if recName == liveName {
		return VerdictAppMinted, ""
	}
	if recName == "" || liveName == "" {
		return VerdictDifferent, "table_name_diff"
	}
	if tablePairIsKnown(opts, recName, liveName) {
		return VerdictDifferent, "known_value"
	}
	if v, r := matchRoundedTimeBucketVerdict(recName, liveName, opts); v != VerdictDifferent {
		return v, r
	}
	if v, r := matchDelimitedRoundedTimeBucketVerdict(recName, liveName, opts, false); v != VerdictDifferent {
		return v, r
	}
	prefix, recMid, liveMid, suffix := trimTableDelimAffixes(recName, liveName, false)
	if prefix == "" && suffix == "" {
		recMid, liveMid = recName, liveName
	}
	if recMid == "" || liveMid == "" {
		return VerdictDifferent, "table_name_diff"
	}
	if tablePairIsKnown(opts, recMid, liveMid) {
		return VerdictDifferent, "known_value"
	}
	if v, r := matchRoundedTimeBucketVerdict(recMid, liveMid, opts); v != VerdictDifferent {
		return v, r
	}

	// Case 2a: whole differing rest is one app-made token on both sides
	// (UUID, ULID, CUID, 21/32/43/64-char NanoID/base64url, or compact
	// 10..19-char NanoID with '_' / '-'), guarded against differing plain word
	// edges such as cart_<nanoid> vs room_<nanoid> (never applied to bare
	// UUIDs like v6/v7). Skip Case 2a for dot/colon/slash-qualified names or
	// true composite '_' names carrying a UUID or calendar segment (e.g.
	// sess_<uuid>_item_<uuid>, events_<uuid>_2020-01) so Case 2b inspects
	// every segment individually.
	if isUnderscoreUUID(recMid) && isUnderscoreUUID(liveMid) {
		mv, _, mr := MatchFieldValueVerdict("session_id", strings.ReplaceAll(recMid, "_", "-"), strings.ReplaceAll(liveMid, "_", "-"), opts)
		if mv == VerdictAppMinted || mv == VerdictUnclear {
			return mv, mr
		}
		return VerdictDifferent, mr
	}

	skipWholeToken := strings.ContainsAny(recMid, ".:/") || strings.ContainsAny(liveMid, ".:/") ||
		isCompositeMidTable(recMid) || isCompositeMidTable(liveMid)
	if !skipWholeToken && ((IsUUID(recMid) && IsUUID(liveMid)) || !hasDifferingLowerWordEdge(recMid, liveMid)) {
		if mv, _, mr := MatchFieldValueVerdict("session_id", recMid, liveMid, opts); mv == VerdictAppMinted {
			return VerdictAppMinted, mr
		} else if !opts.IndexIncomplete && isCompactNanoIDPair(recMid, liveMid) {
			return VerdictAppMinted, "nanoid"
		} else if mv == VerdictUnclear && !isLetterMarkedCalendarLike(recMid) && !isLetterMarkedCalendarLike(liveMid) &&
			((isNamedRandomOpaqueToken(recMid) && isNamedRandomOpaqueToken(liveMid) && tokensPairwiseIndependent(recMid, liveMid)) ||
				(!hasStructuredTableSubpart(recMid) && !hasStructuredTableSubpart(liveMid) && isUnclearRandomTablePartPair(recMid, liveMid))) {
			return VerdictUnclear, mr
		}
		if isCompactNanoIDPair(recMid, liveMid) {
			return VerdictUnclear, "incomplete_origin_index"
		}
		if isShortRandomTokenPair(recMid, liveMid) {
			return VerdictUnclear, "table_name_short_random_token"
		}
	}

	// Case 2b (coarse): when either side has ':' or '/', split at ':' / '/'
	// first so dashed UUIDs or YYYY_MM segments stay intact inside their
	// namespace segment.
	if depth < 3 && (strings.ContainsAny(recMid, ":/") || strings.ContainsAny(liveMid, ":/")) {
		recSegs, recDelims := splitByDelims(recMid, isCoarseTableDelim)
		liveSegs, liveDelims := splitByDelims(liveMid, isCoarseTableDelim)
		if len(recSegs) != len(liveSegs) || !equalByteSlice(recDelims, liveDelims) {
			return VerdictDifferent, "table_name_segment_diff"
		}
		overall := VerdictAppMinted
		reason := ""
		for i := range recSegs {
			if recSegs[i] == liveSegs[i] {
				continue
			}
			v, r := matchTableNameVerdictDepth(recSegs[i], liveSegs[i], opts, depth+1)
			if v == VerdictDifferent {
				return VerdictDifferent, r
			}
			if v == VerdictUnclear && overall != VerdictUnclear {
				overall = VerdictUnclear
				reason = r
			}
		}
		return overall, reason
	}

	// Case 2b (mid): when either side mixes '_' or '.' with '-', split at
	// '_' / '.' first so dashed UUIDs (sess_<u1>_item_<u2>) and YYYY-MM
	// segments (events_<u1>_2026-11) stay intact instead of shattering on '-'.
	if depth < 3 && (strings.ContainsAny(recMid, "_.") || strings.ContainsAny(liveMid, "_.")) &&
		(strings.ContainsRune(recMid, '-') || strings.ContainsRune(liveMid, '-')) {
		recSegs, recDelims := splitByDelims(recMid, isMidTableDelim)
		liveSegs, liveDelims := splitByDelims(liveMid, isMidTableDelim)
		if len(recSegs) != len(liveSegs) || !equalByteSlice(recDelims, liveDelims) {
			return VerdictDifferent, "table_name_segment_diff"
		}
		overall := VerdictAppMinted
		reason := ""
		for i := range recSegs {
			if recSegs[i] == liveSegs[i] {
				continue
			}
			v, r := matchTableNameVerdictDepth(recSegs[i], liveSegs[i], opts, depth+1)
			if v == VerdictDifferent {
				return VerdictDifferent, r
			}
			if v == VerdictUnclear && overall != VerdictUnclear {
				overall = VerdictUnclear
				reason = r
			}
		}
		return overall, reason
	}

	// Case 2b (fine): split on '.', '_', '-' and judge each differing part.
	recParts, recDelims := splitByDelims(recMid, isFineTableDelim)
	liveParts, liveDelims := splitByDelims(liveMid, isFineTableDelim)
	if len(recParts) != len(liveParts) || !equalByteSlice(recDelims, liveDelims) {
		return VerdictDifferent, "table_name_segment_diff"
	}
	overall := VerdictAppMinted
	reason := ""
	for i := range recParts {
		rp, lp := recParts[i], liveParts[i]
		if rp == lp {
			continue
		}
		v, r := classifySingleTablePart(rp, lp, opts)
		if v == VerdictDifferent {
			return VerdictDifferent, r
		}
		if v == VerdictUnclear && overall != VerdictUnclear {
			overall = VerdictUnclear
			reason = r
		}
	}
	return overall, reason
}

func classifySingleTablePart(rp, lp string, opts Options) (Verdict, string) {
	if rp == "" || lp == "" {
		return VerdictDifferent, "table_name_segment_diff"
	}
	if tablePairIsKnown(opts, rp, lp) {
		return VerdictDifferent, "known_value"
	}
	if v, r := matchRoundedTimeBucketVerdict(rp, lp, opts); v != VerdictDifferent {
		return v, r
	}
	if mv, _, mr := MatchFieldValueVerdict("session_id", rp, lp, opts); mv == VerdictAppMinted {
		return VerdictAppMinted, mr
	} else if !opts.IndexIncomplete && isCompactNanoIDPair(rp, lp) {
		return VerdictAppMinted, "nanoid"
	} else if mv == VerdictUnclear && !isLetterMarkedCalendarLike(rp) && !isLetterMarkedCalendarLike(lp) && isUnclearRandomTablePartPair(rp, lp) {
		return VerdictUnclear, mr
	}
	if isCompactNanoIDPair(rp, lp) {
		return VerdictUnclear, "incomplete_origin_index"
	}
	if isShortRandomTokenPair(rp, lp) {
		return VerdictUnclear, "table_name_short_random_token"
	}
	recNum := isPlainASCIIDigits(rp)
	liveNum := isPlainASCIIDigits(lp)
	if recNum || liveNum {
		if recNum && liveNum && len(rp) >= 5 && len(lp) >= 5 {
			// Static historical calendar stamps (e.g. 20200101 vs 20200102,
			// 202001 vs 202002) that did not match RecordedAt/Now above stay
			// refused rather than falling through to temp-table numeric IDs.
			if isNumericCalendarStamp(rp) && isNumericCalendarStamp(lp) {
				return VerdictDifferent, "static_calendar_stamp"
			}
			return VerdictUnclear, "table_name_numeric_temp_id"
		}
		// An 8+ char random hex token draws only digits 0-9 in ~2.3% of draws
		// (~1 in 22 pairs); when the other side is a same-length mixed hex
		// token and the digits are not a calendar stamp, keep it UNCLEAR.
		if len(rp) == len(lp) && len(rp) >= 8 &&
			((recNum && !isNumericCalendarStamp(rp) && isHexWithAlphaAndDigit(lp)) ||
				(liveNum && !isNumericCalendarStamp(lp) && isHexWithAlphaAndDigit(rp))) {
			return VerdictUnclear, "table_name_hex_part"
		}
		return VerdictDifferent, "table_name_segment_diff"
	}
	if isHexWithAlphaAndDigit(rp) && isHexWithAlphaAndDigit(lp) {
		return VerdictUnclear, "table_name_hex_part"
	}
	return VerdictDifferent, "table_name_diff"
}

// isCompactNanoIDPair recognizes shorter NanoIDs (10..19 chars of
// [A-Za-z0-9_-], e.g. nanoid(12) like "V1_tGXR8Z5jd" vs "K8PqM2W9_4kc" or
// digit-less mixed-case random NanoIDs) below MinOpaqueTokenLen (20) by
// requiring >=2 character classes (matching isNamedRandomOpaqueToken),
// non-plain-word / non-word-phrase shape, and pairwise independence.
func isCompactNanoIDPair(a, b string) bool {
	if !isCompactNanoID(a) || !isCompactNanoID(b) {
		return false
	}
	return tokensPairwiseIndependent(a, b)
}

func isUnderscoreUUID(s string) bool {
	if len(s) != 36 || s[8] != '_' || s[13] != '_' || s[18] != '_' || s[23] != '_' {
		return false
	}
	return IsUUID(strings.ReplaceAll(s, "_", "-"))
}

func isUniformCaseASCII(s string) bool {
	hasLower, hasUpper := false, false
	for i := 0; i < len(s); i++ {
		if s[i] >= 'a' && s[i] <= 'z' {
			hasLower = true
		} else if s[i] >= 'A' && s[i] <= 'Z' {
			hasUpper = true
		}
		if hasLower && hasUpper {
			return false
		}
	}
	return true
}

func isCompositeMidTable(s string) bool {
	if strings.ContainsRune(s, '_') {
		segs := strings.Split(s, "_")
		for i, seg := range segs {
			if IsUUID(seg) ||
				(isUniformCaseASCII(seg) && (IsUUIDNoDash(seg) || IsULID(seg) || IsObjectID(seg) || isHexWithAlphaAndDigit(seg))) ||
				isLetterMarkedCalendarLike(seg) ||
				isHyphenCalendarSegment(seg) || isNumericCalendarStamp(seg) {
				return true
			}
			// Catch underscore-only static YYYY_MM / YYYY_MM_DD trailing/embedded segments
			// (e.g. "V1StGXR8_2020_01").
			if len(seg) == 4 && isPlainASCIIDigits(seg) && seg >= "1970" && seg <= "2100" &&
				i+1 < len(segs) && len(segs[i+1]) == 2 && isPlainASCIIDigits(segs[i+1]) &&
				segs[i+1] >= "01" && segs[i+1] <= "12" {
				return true
			}
		}
	}
	return false
}

func isLetterMarkedCalendarLike(s string) bool {
	if _, _, ok := parseISOWeekBucket(s); ok {
		return true
	}
	if len(s) >= 5 && (s[0] == 'p' || s[0] == 'P') && s[1] >= '0' && s[1] <= '9' {
		if isNumericCalendarStamp(s[1:]) {
			return true
		}
	}
	if len(s) == 8 && (s[0] == 'y' || s[0] == 'Y') && (s[5] == 'm' || s[5] == 'M') &&
		isPlainASCIIDigits(s[1:5]) && isPlainASCIIDigits(s[6:8]) {
		return true
	}
	if len(s) == 11 && (s[0] == 'y' || s[0] == 'Y') && (s[5] == 'm' || s[5] == 'M') && (s[8] == 'd' || s[8] == 'D') &&
		isPlainASCIIDigits(s[1:5]) && isPlainASCIIDigits(s[6:8]) && isPlainASCIIDigits(s[9:11]) {
		return true
	}
	return false
}

func isHyphenCalendarSegment(seg string) bool {
	if len(seg) == 7 && seg[4] == '-' && isPlainASCIIDigits(seg[:4]) && isPlainASCIIDigits(seg[5:]) {
		return true
	}
	if len(seg) == 10 && seg[4] == '-' && seg[7] == '-' &&
		isPlainASCIIDigits(seg[:4]) && isPlainASCIIDigits(seg[5:7]) && isPlainASCIIDigits(seg[8:]) {
		return true
	}
	return false
}

func isShortVersionPiece(p string) bool {
	if len(p) < 2 || len(p) > 4 {
		return false
	}
	return (p[0] == 'v' || p[0] == 'V') && isPlainASCIIDigits(p[1:])
}

// hasStructuredTableSubpart reports whether a '_'/'-'-delimited token contains
// any structured static part (plain word, version like v1/v2, short number <5
// digits, or word+edge-digit identifier) so Case 2a falls through to Case 2b
// instead of swallowing multi-segment diffs like "api-v1-a1b2c3d4" vs
// "api-v2-e5f60789" or "tmp_a1b2c3_US" vs "tmp_d4e5f6_EU".
func hasStructuredTableSubpart(s string) bool {
	if !strings.ContainsAny(s, "_-") {
		return false
	}
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == '_' || s[i] == '-' {
			if i > start {
				p := s[start:i]
				if isStructuredAlphaPiece(p) || isShortVersionPiece(p) ||
					isWordWithEdgeDigits(p) || (isPlainASCIIDigits(p) && len(p) < 5) {
					return true
				}
			}
			start = i + 1
		}
	}
	return false
}

// isUnclearRandomTablePartPair gates VerdictUnclear passthrough from
// MatchFieldValueVerdict for single table/key parts (e.g. 6..9-char base36,
// 6-hex, digit-less mixed-case nanoid(7)) while refusing short (<6), plain
// words, versions, numbers, and structured word+digit identifiers.
func isUnclearRandomTablePartPair(a, b string) bool {
	if len(a) < 6 || len(b) < 6 || !tokensPairwiseIndependent(a, b) {
		return false
	}
	for _, s := range []string{a, b} {
		if isPlainASCIIDigits(s) || isPlainAlphaWord(s) || isWordPhrase(s) ||
			isVersionLike(s) || isNonRandomWordOrBusinessValue(s) ||
			isWordWithEdgeDigits(s) || isStructuredAlphaPiece(s) {
			return false
		}
		if strings.ContainsAny(s, "_-") && isAllStructuredWordPieces(s) {
			return false
		}
		if shannonEntropy(s) < 2.0 {
			return false
		}
	}
	return true
}

func isCompactNanoID(s string) bool {
	if len(s) < 10 || len(s) >= MinOpaqueTokenLen {
		return false
	}
	if isVersionLike(s) || isWordPhrase(s) || isPlainAlphaWord(s) ||
		isNonRandomWordOrBusinessValue(s) || isHexWithAlphaAndDigit(s) {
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
		case c == '_' || c == '-':
		default:
			return false
		}
	}
	// Require both upper and lower case so plain lowercase/uppercase word+digit
	// suffixes (customers1, orders2020, ORDER10001) and lowercase hex stay out
	// while >99% of random 10..19-char NanoIDs (with or without digits) pass.
	if !hasLower || !hasUpper {
		return false
	}
	if shannonEntropy(s) < 2.3 || charClassTransitions(s) < 2 {
		return false
	}
	if isWordWithEdgeDigits(s) {
		return false
	}
	if strings.ContainsAny(s, "_-") && isAllStructuredWordPieces(s) {
		return false
	}
	if !hasDigit && isCamelOrTitleIdentifier(s) {
		return false
	}
	return true
}

func charClassTransitions(s string) int {
	classOf := func(c byte) int {
		switch {
		case c >= 'a' && c <= 'z':
			return 1
		case c >= 'A' && c <= 'Z':
			return 2
		case c >= '0' && c <= '9':
			return 3
		default:
			return 4
		}
	}
	transitions := 0
	prev := 0
	for i := 0; i < len(s); i++ {
		cl := classOf(s[i])
		if i > 0 && cl != prev {
			transitions++
		}
		prev = cl
	}
	return transitions
}

// isWordWithEdgeDigits reports whether s is a structured alpha identifier with
// digits only at the end (e.g. "tenantA1234", "OrderV1", "Admin1", "User1001"),
// only at the start (e.g. "2020Prod"), or a version-prefixed word ("v1Beta").
func isWordWithEdgeDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	// Pattern 1: [A-Za-z]+[0-9]+
	i := 0
	for i < len(s) && ((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z')) {
		i++
	}
	if i > 0 && i < len(s) {
		j := i
		for j < len(s) && s[j] >= '0' && s[j] <= '9' {
			j++
		}
		if j == len(s) && isStructuredAlphaPiece(s[:i]) {
			return true
		}
	}
	// Pattern 2: [0-9]+[A-Za-z]+
	i = 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i > 0 && i < len(s) && isStructuredAlphaPiece(s[i:]) {
		return true
	}
	// Pattern 3: [vV][0-9]+[A-Za-z]+ (e.g. "v1Beta", "v2Prod")
	if len(s) >= 3 && (s[0] == 'v' || s[0] == 'V') && s[1] >= '0' && s[1] <= '9' {
		k := 1
		for k < len(s) && s[k] >= '0' && s[k] <= '9' {
			k++
		}
		if k < len(s) && isStructuredAlphaPiece(s[k:]) {
			return true
		}
	}
	return false
}

// isAllStructuredWordPieces reports whether s split on '_'/'-' consists solely
// of structured alpha words, short versions, word+edge-digit tokens, or plain
// numeric pieces, with at least one structured word piece (e.g. "OrderItem_US",
// "OrderItems_2020", "OrderItems_v1", "UserId_1", "tenantA_2020").
func isAllStructuredWordPieces(s string) bool {
	start := 0
	pieces := 0
	hasWord := false
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == '_' || s[i] == '-' {
			if i > start {
				p := s[start:i]
				pieces++
				switch {
				case isStructuredAlphaPiece(p), isWordWithEdgeDigits(p):
					hasWord = true
				case isPlainASCIIDigits(p), isShortVersionPiece(p):
				default:
					return false
				}
			}
			start = i + 1
		}
	}
	return pieces > 0 && hasWord
}

// isStructuredAlphaPiece reports whether p is a real identifier word in plain
// lowercase (len>=2), short ALL-CAPS acronym (len 2..6), TitleCase (1 upper +
// >=2 lower), or clean camelCase/PascalCase (initial >=2-letter word followed
// by TitleCase words or a single trailing uppercase tag like "tenantA" /
// "OrderV"). Random mixed-case chunks like "mzuqAUMMCSY", "qMzsu", "lE",
// "rUOJpr", or single letters return false.
func isStructuredAlphaPiece(p string) bool {
	if len(p) < 2 {
		return false
	}
	allLower, allUpper := true, true
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c >= 'a' && c <= 'z' {
			allUpper = false
		} else if c >= 'A' && c <= 'Z' {
			allLower = false
		} else {
			return false
		}
	}
	if allLower {
		return true
	}
	if allUpper {
		return len(p) <= 6
	}
	// Mixed-case identifier: walk word-by-word. First word must have >=2
	// lowercase letters (after optional leading uppercase); every subsequent
	// uppercase starts either a >=2-lowercase word or a final single-letter tag.
	i := 0
	if p[0] >= 'A' && p[0] <= 'Z' {
		i = 1
	}
	firstLow := 0
	for i < len(p) && p[i] >= 'a' && p[i] <= 'z' {
		firstLow++
		i++
	}
	if firstLow < 2 {
		return false
	}
	for i < len(p) {
		if p[i] < 'A' || p[i] > 'Z' {
			return false
		}
		// Allow a final 1- or 2-letter ALL-CAPS tail tag/acronym (e.g.
		// "tenantA", "OrderV", "UserID", "ItemNO").
		if i == len(p)-1 || (i == len(p)-2 && p[i+1] >= 'A' && p[i+1] <= 'Z') {
			return true
		}
		i++
		lowRun := 0
		for i < len(p) && p[i] >= 'a' && p[i] <= 'z' {
			lowRun++
			i++
		}
		// Allow a final 2-letter TitleCase tail word (e.g. "UserId", "ItemNo",
		// "OrderDb") after an initial >=2-lowercase word; interior chunks still
		// require >=2 lowercase letters so random mixed-case tokens stay false.
		if lowRun == 0 || (lowRun == 1 && i < len(p)) {
			return false
		}
	}
	return true
}

// isCamelOrTitleIdentifier reports whether an ASCII-letter-only string has
// simple TitleCase or single-boundary camelCase shape (e.g. "OrderStatus")
// rather than random mixed case.
func isCamelOrTitleIdentifier(s string) bool {
	if len(s) == 0 {
		return false
	}
	upperCount := 0
	transitions := 0
	prevUpper := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
		isUp := c >= 'A' && c <= 'Z'
		if isUp {
			upperCount++
		}
		if i > 0 && isUp != prevUpper {
			transitions++
		}
		prevUpper = isUp
	}
	return transitions <= 2 || upperCount <= 1
}

// isShortRandomTokenPair recognizes compact 6..9-char mixed-case+digit random
// tokens (e.g. "aB3xY9z" vs "kM8pQ2w") as VerdictUnclear while refusing plain
// words, versions, and simple word+digit suffixes like "Admin1" / "OrderV1".
func isShortRandomTokenPair(a, b string) bool {
	if !isShortRandomToken(a) || !isShortRandomToken(b) {
		return false
	}
	return tokensPairwiseIndependent(a, b)
}

func isShortRandomToken(s string) bool {
	if len(s) < 6 || len(s) > 9 {
		return false
	}
	if isVersionLike(s) || isWordPhrase(s) || isPlainAlphaWord(s) ||
		isNonRandomWordOrBusinessValue(s) || isHexWithAlphaAndDigit(s) {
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
		case c == '_' || c == '-':
		default:
			return false
		}
	}
	if strings.ContainsAny(s, "_-") && isAllStructuredWordPieces(s) {
		return false
	}
	if !hasLower || !hasUpper {
		return false
	}
	if !hasDigit {
		// Accept digit-less mixed-case random 6..9-char tokens (e.g. nanoid(7)
		// "AbCdEfG") when entropy and case transitions rule out structured words.
		return !isStructuredAlphaPiece(s) && !isCamelOrTitleIdentifier(s) &&
			shannonEntropy(s) >= 2.2 && charClassTransitions(s) >= 4
	}
	if shannonEntropy(s) < 2.2 || charClassTransitions(s) < 3 || isWordWithEdgeDigits(s) {
		return false
	}
	return true
}

// hasDifferingLowerWordEdge reports whether a and b both begin or end with
// different static segments delimited by the SAME separator ('_', '-', '.',
// ':', '/') -- matching-case words (e.g. "cart_<nanoid>" vs "room_<nanoid>",
// "US_<nanoid>" vs "EU_<nanoid>", "a_<nanoid>" vs "b_<nanoid>",
// "<nanoid>_prod" vs "<nanoid>_staging"), shared-prefix entities ("tenantA" vs
// "tenantB"), or (for non-standard-length tokens) versions ("v1" vs "v2") and
// short numbers ("1" vs "2"). For exact standard random token lengths (21, 32,
// 43, 64) with no '.' where both sides satisfy isNamedRandomOpaqueToken, short
// (<=3-char) accidental edge chunks before/after non-hex/non-ULID rests are
// exempted so random NanoID/base64url draws are not falsely refused.
func hasDifferingLowerWordEdge(a, b string) bool {
	stdOpaque := len(a) == len(b) && (len(a) == 21 || len(a) == 32 || len(a) == 43 || len(a) == 64) &&
		!strings.ContainsRune(a, '.') && !strings.ContainsRune(b, '.') &&
		isNamedRandomOpaqueToken(a) && isNamedRandomOpaqueToken(b)
	isSep := func(c byte) bool {
		return c == '_' || c == '-' || c == '.' || c == ':' || c == '/'
	}
	firstSeg := func(s string) (string, byte, string, bool) {
		for i := 0; i < len(s); i++ {
			if isSep(s[i]) {
				return s[:i], s[i], s[i+1:], true
			}
		}
		return "", 0, "", false
	}
	lastSeg := func(s string) (string, byte, string, bool) {
		for i := len(s) - 1; i >= 0; i-- {
			if isSep(s[i]) {
				return s[i+1:], s[i], s[:i], true
			}
		}
		return "", 0, "", false
	}
	isWordEdgePair := func(x, y string) bool {
		if x == "" || y == "" || x == y {
			return false
		}
		cx, cy := wordEdgeCaseStyle(x), wordEdgeCaseStyle(y)
		if cx != 0 && cx == cy {
			return true
		}
		// Shared-prefix named entity edge (e.g. "tenantA" vs "tenantB",
		// "shard1" vs "shard2") where both sides are alpha+optional-suffix
		// sharing >=3 leading ASCII letters (never hex/epoch digit prefixes).
		if isAlphaNumOnly(x) && isAlphaNumOnly(y) && commonASCIIAlphaPrefixLen(x, y) >= 3 {
			return true
		}
		return false
	}
	isStaticEdgePair := func(x, y string) bool {
		if isWordEdgePair(x, y) {
			return true
		}
		if x == "" || y == "" || x == y {
			return false
		}
		if isShortVersionPiece(x) && isShortVersionPiece(y) {
			return true
		}
		if isPlainASCIIDigits(x) && isPlainASCIIDigits(y) && len(x) < 5 && len(y) < 5 {
			return true
		}
		return false
	}
	isStructuredIDRest := func(s string) bool {
		if IsUUID(s) || IsUUIDNoDash(s) || IsULID(s) || IsObjectID(s) ||
			isHexDigestLen(s) || isHexWithAlphaAndDigit(s) {
			return true
		}
		if len(s) < 16 {
			return false
		}
		for i := 0; i < len(s); i++ {
			if !isHexByte(s[i]) {
				return false
			}
		}
		return true
	}
	hasASCIIVowel := func(s string) bool {
		for i := 0; i < len(s); i++ {
			switch s[i] | 0x20 {
			case 'a', 'e', 'i', 'o', 'u', 'y':
				return true
			}
		}
		return false
	}
	if fa, sepA, restA, okA := firstSeg(a); okA {
		if fb, sepB, restB, okB := firstSeg(b); okB && sepA == sepB {
			if stdOpaque && sepA != '.' {
				if isWordEdgePair(fa, fb) && ((wordEdgeCaseStyle(fa) != 0 && len(fa) >= 4 && len(fb) >= 4 && hasASCIIVowel(fa) && hasASCIIVowel(fb)) ||
					(isStructuredIDRest(restA) && isStructuredIDRest(restB))) {
					return true
				}
			} else if isStaticEdgePair(fa, fb) && (sepA != '-' || (len(fa) >= 2 && len(fb) >= 2)) {
				return true
			}
		}
	}
	if la, sepA, restA, okA := lastSeg(a); okA {
		if lb, sepB, restB, okB := lastSeg(b); okB && sepA == sepB {
			if stdOpaque && sepA != '.' {
				if isWordEdgePair(la, lb) && ((wordEdgeCaseStyle(la) != 0 && len(la) >= 4 && len(lb) >= 4 && hasASCIIVowel(la) && hasASCIIVowel(lb)) ||
					(isStructuredIDRest(restA) && isStructuredIDRest(restB))) {
					return true
				}
			} else if (sepA == '.' && isStaticEdgePair(la, lb)) ||
				(len(la) >= 2 && len(lb) >= 2 && isWordEdgePair(la, lb)) ||
				(la != lb && isShortVersionPiece(la) && isShortVersionPiece(lb)) ||
				(la != lb && isPlainASCIIDigits(la) && isPlainASCIIDigits(lb) && len(la) < 5 && len(lb) < 5) {
				return true
			}
		}
	}
	return false
}

// wordEdgeCaseStyle classifies a pure-ASCII word edge as:
// 1 = all-lowercase, 2 = all-uppercase (len>=2), 3 = TitleCase (len>=3), 0 = none.
func wordEdgeCaseStyle(s string) int {
	if len(s) == 0 {
		return 0
	}
	allLower, allUpper := true, true
	for i := 0; i < len(s); i++ {
		if s[i] < 'a' || s[i] > 'z' {
			allLower = false
		}
		if s[i] < 'A' || s[i] > 'Z' {
			allUpper = false
		}
	}
	if allLower {
		return 1
	}
	if allUpper && len(s) >= 2 {
		return 2
	}
	if len(s) >= 3 && s[0] >= 'A' && s[0] <= 'Z' {
		for i := 1; i < len(s); i++ {
			if s[i] < 'a' || s[i] > 'z' {
				return 0
			}
		}
		return 3
	}
	return 0
}

func commonASCIIAlphaPrefixLen(a, b string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	i := 0
	for i < n && a[i] == b[i] && ((a[i] >= 'a' && a[i] <= 'z') || (a[i] >= 'A' && a[i] <= 'Z')) {
		i++
	}
	return i
}

func isAlphaNumOnly(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// isNumericCalendarStamp reports whether a pure-digit token is a valid compact
// calendar stamp (YYYYMM, YYYYMMDD, YYYYMMDDHH, YYYYMMDDHHMM) in 1970..2100.
func isNumericCalendarStamp(s string) bool {
	var layout string
	switch len(s) {
	case 6:
		layout = "200601"
	case 8:
		layout = "20060102"
	case 10:
		layout = "2006010215"
	case 12:
		layout = "200601021504"
	default:
		return false
	}
	t, err := time.ParseInLocation(layout, s, time.UTC)
	if err != nil {
		return false
	}
	y := t.Year()
	return y >= 1970 && y <= 2100
}

func isCoarseTableDelim(c byte) bool {
	return c == ':' || c == '/'
}

func isMidTableDelim(c byte) bool {
	return c == '_' || c == '.'
}

func isFineTableDelim(c byte) bool {
	return c == '_' || c == '-' || c == '.'
}

func splitByDelims(s string, isDelim func(byte) bool) ([]string, []byte) {
	var parts []string
	var delims []byte
	start := 0
	for i := 0; i < len(s); i++ {
		if isDelim(s[i]) {
			parts = append(parts, s[start:i])
			delims = append(delims, s[i])
			start = i + 1
		}
	}
	parts = append(parts, s[start:])
	return parts, delims
}

func equalByteSlice(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// MatchDelimitedRoundedTimeBucket checks whether a and b share a non-empty
// delimiter-bounded prefix and/or suffix whose remaining differing middle is a
// valid current rounded date/hour/minute/month/year bucket matching (RecordedAt, Now).
func MatchDelimitedRoundedTimeBucket(a, b string, opts Options, isIdent bool) bool {
	v, _ := matchDelimitedRoundedTimeBucketVerdict(a, b, opts, isIdent)
	return v == VerdictAppMinted
}

func matchDelimitedRoundedTimeBucketVerdict(a, b string, opts Options, isIdent bool) (Verdict, string) {
	maxPref := len(a)
	if len(b) < maxPref {
		maxPref = len(b)
	}
	prefBounds := make([]int, 0, 8)
	prefBounds = append(prefBounds, 0)
	for i := 0; i < maxPref && a[i] == b[i]; i++ {
		if isTableDelim(a[i], isIdent) {
			prefBounds = append(prefBounds, i+1)
		}
	}
	bestV, bestR := VerdictDifferent, ""
	for pi := len(prefBounds) - 1; pi >= 0; pi-- {
		p := prefBounds[pi]
		aRest, bRest := a[p:], b[p:]
		maxSuf := len(aRest)
		if len(bRest) < maxSuf {
			maxSuf = len(bRest)
		}
		sufBounds := make([]int, 0, 8)
		sufBounds = append(sufBounds, 0)
		for i := 0; i < maxSuf && aRest[len(aRest)-1-i] == bRest[len(bRest)-1-i]; i++ {
			if isTableDelim(aRest[len(aRest)-1-i], isIdent) {
				sufBounds = append(sufBounds, i+1)
			}
		}
		for si := 0; si < len(sufBounds); si++ {
			s := sufBounds[si]
			if p == 0 && s == 0 {
				continue
			}
			rMid := aRest[:len(aRest)-s]
			lMid := bRest[:len(bRest)-s]
			v, r := matchRoundedTimeBucketVerdict(rMid, lMid, opts)
			if v == VerdictAppMinted {
				return v, r
			}
			if v == VerdictUnclear && bestV == VerdictDifferent {
				bestV, bestR = v, r
			}
		}
	}
	return bestV, bestR
}

func utcCalendarDayNum(t time.Time) int {
	return int(time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC).Unix() / 86400)
}

func isoWeekStartDayNum(t time.Time) int {
	wd := int(t.Weekday())
	if wd == 0 {
		wd = 7 // Sunday -> 7 so Monday is 1
	}
	return utcCalendarDayNum(t) - (wd - 1)
}

func parseISOWeekBucket(s string) (year, week int, ok bool) {
	if len(s) > 0 && (s[0] == 'p' || s[0] == 'P') {
		s = s[1:]
	}
	// Accept YYYYwWW, YYYY_wWW, YYYY-wWW (case-insensitive 'w').
	var yStr, wStr string
	switch {
	case len(s) == 7 && (s[4] == 'w' || s[4] == 'W'):
		yStr, wStr = s[:4], s[5:]
	case len(s) == 8 && (s[4] == '_' || s[4] == '-') && (s[5] == 'w' || s[5] == 'W'):
		yStr, wStr = s[:4], s[6:]
	default:
		return 0, 0, false
	}
	if !isPlainASCIIDigits(yStr) || !isPlainASCIIDigits(wStr) {
		return 0, 0, false
	}
	y := int(yStr[0]-'0')*1000 + int(yStr[1]-'0')*100 + int(yStr[2]-'0')*10 + int(yStr[3]-'0')
	w := int(wStr[0]-'0')*10 + int(wStr[1]-'0')
	if y < 1970 || y > 2100 || w < 1 || w > 53 {
		return 0, 0, false
	}
	return y, w, true
}

func isoWeekMondayDayNum(year, week int) (int, bool) {
	// Jan 4 is always in ISO week 1.
	jan4 := time.Date(year, time.January, 4, 0, 0, 0, 0, time.UTC)
	mon1 := isoWeekStartDayNum(jan4)
	targetMon := mon1 + (week-1)*7
	targetDate := time.Unix(int64(targetMon)*86400, 0).UTC()
	iy, iw := targetDate.ISOWeek()
	if iy != year || iw != week {
		return 0, false
	}
	return targetMon, true
}

// normalizePartitionDatePair strips a matching leading 'p'/'P' partition
// prefix (e.g. p2026_11 -> 2026_11, p20261130 -> 20261130, p2026_11_30 ->
// 2026_11_30) or converts matching PostgreSQL yYYYYmMM / yYYYYmMMdDD markers
// into YYYY-MM / YYYY-MM-DD so all letter-marked partition names share the
// exact same calendar clock checks.
func normalizePartitionDatePair(a, b string) (na, nb string) {
	if len(a) >= 5 && len(b) >= 5 &&
		((a[0] == 'p' && b[0] == 'p') || (a[0] == 'P' && b[0] == 'P')) &&
		a[1] >= '0' && a[1] <= '9' && b[1] >= '0' && b[1] <= '9' {
		return a[1:], b[1:]
	}
	convYM := func(s string) (string, bool) {
		if len(s) == 8 && (s[0] == 'y' || s[0] == 'Y') && (s[5] == 'm' || s[5] == 'M') &&
			isPlainASCIIDigits(s[1:5]) && isPlainASCIIDigits(s[6:8]) {
			return s[1:5] + "-" + s[6:8], true
		}
		if len(s) == 11 && (s[0] == 'y' || s[0] == 'Y') && (s[5] == 'm' || s[5] == 'M') && (s[8] == 'd' || s[8] == 'D') &&
			isPlainASCIIDigits(s[1:5]) && isPlainASCIIDigits(s[6:8]) && isPlainASCIIDigits(s[9:11]) {
			return s[1:5] + "-" + s[6:8] + "-" + s[9:11], true
		}
		return "", false
	}
	if ca, okA := convYM(a); okA {
		if cb, okB := convYM(b); okB && len(ca) == len(cb) {
			return ca, cb
		}
	}
	return a, b
}

func finalizeCalendarVerdict(v Verdict, reason string, opts Options) (Verdict, string) {
	if v == VerdictAppMinted && opts.IndexIncomplete {
		return VerdictUnclear, "incomplete_origin_index"
	}
	return v, reason
}

func matchRoundedTimeBucketVerdict(recMid, liveMid string, opts Options) (Verdict, string) {
	if recMid == "" || liveMid == "" || recMid == liveMid || len(recMid) != len(liveMid) || len(recMid) > 32 {
		return VerdictDifferent, ""
	}
	if opts.RecordedAt.IsZero() {
		return VerdictDifferent, ""
	}
	if tablePairIsKnown(opts, recMid, liveMid) {
		return VerdictDifferent, ""
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	// ISO week partitions (YYYYwWW, pYYYYwWW, YYYY_wWW, YYYY-wWW).
	if ry, rw, okR := parseISOWeekBucket(recMid); okR {
		if ly, lw, okL := parseISOWeekBucket(liveMid); okL {
			rMon, okRM := isoWeekMondayDayNum(ry, rw)
			lMon, okLM := isoWeekMondayDayNum(ly, lw)
			if !okRM || !okLM {
				return VerdictDifferent, ""
			}
			sameRelWeek := false
			for _, loc := range commonTableUTCOffsets {
				recOff := (rMon - isoWeekStartDayNum(opts.RecordedAt.In(loc))) / 7
				liveOff := (lMon - isoWeekStartDayNum(now.In(loc))) / 7
				if recOff == 0 && liveOff == 0 {
					return finalizeCalendarVerdict(VerdictAppMinted, "rounded_time_bucket", opts)
				}
				if recOff == liveOff && recOff >= -104 && recOff <= 104 {
					sameRelWeek = true
				}
			}
			if sameRelWeek {
				return VerdictUnclear, "relative_week_bucket"
			}
			return VerdictDifferent, ""
		}
	}

	recNorm, liveNorm := normalizePartitionDatePair(recMid, liveMid)
	if !opts.IndexIncomplete {
		normRec := strings.ReplaceAll(strings.ReplaceAll(recNorm, "_", "-"), ".", "-")
		normLive := strings.ReplaceAll(strings.ReplaceAll(liveNorm, "_", "-"), ".", "-")
		if MatchTimestamp(normRec, normLive, opts) {
			return VerdictAppMinted, "rounded_time_bucket"
		}
	}
	type bucketLayout struct {
		layout string
		window time.Duration
	}
	layouts := []bucketLayout{
		{"20060102_1504", time.Hour},
		{"200601021504", time.Hour},
		{"2006-01-02:1504", time.Hour},
		{"2006-01-02_1504", time.Hour},
		{"2006-01-02_15-04", time.Hour},
		{"2006_01_02_15_04", time.Hour},
		{"2006-01-02T15:04", time.Hour},
		{"2006-01-02:15:04", time.Hour},
		{"20060102_15", 2 * time.Hour},
		{"2006010215", 2 * time.Hour},
		{"2006-01-02:15", 2 * time.Hour},
		{"2006-01-02_15", 2 * time.Hour},
		{"2006_01_02_15", 2 * time.Hour},
		{"2006/01/02/15", 2 * time.Hour},
	}
	for _, bl := range layouts {
		if len(recNorm) != len(bl.layout) || len(liveNorm) != len(bl.layout) {
			continue
		}
		if _, err := time.ParseInLocation(bl.layout, recNorm, time.UTC); err != nil {
			continue
		}
		if _, err := time.ParseInLocation(bl.layout, liveNorm, time.UTC); err != nil {
			continue
		}
		for _, loc := range commonTableUTCOffsets {
			rt, err1 := time.ParseInLocation(bl.layout, recNorm, loc)
			lt, err2 := time.ParseInLocation(bl.layout, liveNorm, loc)
			if err1 != nil || err2 != nil {
				continue
			}
			if absDur(rt.Sub(opts.RecordedAt)) <= bl.window && absDur(lt.Sub(now)) <= bl.window {
				return finalizeCalendarVerdict(VerdictAppMinted, "rounded_time_bucket", opts)
			}
		}
		return VerdictDifferent, ""
	}
	// Calendar day formats (including dot-separated 2026.12.24, month-name
	// 24-Dec-2026, and letter-marked pYYYYMMDD / pYYYY_MM_DD / yYYYYmMMdDD):
	//   - current day, or pg_partman 5 first-day-of-current-month /
	//     first-day-of-current-week -> VerdictAppMinted (UNCLEAR if IndexIncomplete);
	//   - same bounded relative day/month/week distance to own clock (up to 2
	//     years ahead or behind) -> VerdictUnclear;
	//   - another distance or older static date -> VerdictDifferent.
	for _, layout := range []string{"2006-01-02", "2006_01_02", "2006.01.02", "2006/01/02", "20060102", "02-Jan-2006", "02_Jan_2006"} {
		if len(recNorm) != len(layout) || len(liveNorm) != len(layout) {
			continue
		}
		rt, err1 := time.ParseInLocation(layout, recNorm, time.UTC)
		lt, err2 := time.ParseInLocation(layout, liveNorm, time.UTC)
		if err1 != nil || err2 != nil {
			continue
		}
		sameRel := false
		for _, loc := range commonTableUTCOffsets {
			recAt := opts.RecordedAt.In(loc)
			liveAt := now.In(loc)
			recOff := utcCalendarDayNum(rt) - utcCalendarDayNum(recAt)
			liveOff := utcCalendarDayNum(lt) - utcCalendarDayNum(liveAt)
			if recOff == 0 && liveOff == 0 {
				return finalizeCalendarVerdict(VerdictAppMinted, "rounded_time_bucket", opts)
			}
			if recOff == liveOff && recOff >= -732 && recOff <= 732 {
				sameRel = true
			}
			// pg_partman 5 monthly child named by 1st day of month (e.g. p20261101 -> p20261201).
			if rt.Day() == 1 && lt.Day() == 1 {
				recMOff := (rt.Year()*12 + int(rt.Month())) - (recAt.Year()*12 + int(recAt.Month()))
				liveMOff := (lt.Year()*12 + int(lt.Month())) - (liveAt.Year()*12 + int(liveAt.Month()))
				if recMOff == 0 && liveMOff == 0 {
					return finalizeCalendarVerdict(VerdictAppMinted, "rounded_time_bucket", opts)
				}
				if recMOff == liveMOff && recMOff >= -24 && recMOff <= 24 {
					sameRel = true
				}
			}
			// pg_partman 5 weekly child named by week start day (Monday or Sunday).
			if (rt.Weekday() == time.Monday && lt.Weekday() == time.Monday) ||
				(rt.Weekday() == time.Sunday && lt.Weekday() == time.Sunday) {
				recWBase := isoWeekStartDayNum(recAt)
				liveWBase := isoWeekStartDayNum(liveAt)
				if rt.Weekday() == time.Sunday {
					recWBase = utcCalendarDayNum(recAt) - int(recAt.Weekday())
					liveWBase = utcCalendarDayNum(liveAt) - int(liveAt.Weekday())
				}
				recWOff := (utcCalendarDayNum(rt) - recWBase) / 7
				liveWOff := (utcCalendarDayNum(lt) - liveWBase) / 7
				if (utcCalendarDayNum(rt)-recWBase)%7 == 0 && (utcCalendarDayNum(lt)-liveWBase)%7 == 0 {
					if recWOff == 0 && liveWOff == 0 {
						return finalizeCalendarVerdict(VerdictAppMinted, "rounded_time_bucket", opts)
					}
					if recWOff == liveWOff && recWOff >= -104 && recWOff <= 104 {
						sameRel = true
					}
				}
			}
		}
		if sameRel {
			return VerdictUnclear, "relative_date_bucket"
		}
		return VerdictDifferent, ""
	}
	// Month buckets (including dot-separated 2026.12, month-name 2026_Dec, and
	// letter-marked pYYYY_MM / pYYYYMM / yYYYYmMM): current month ->
	// VerdictAppMinted (UNCLEAR if IndexIncomplete); same bounded relative month
	// distance to own clock (up to +/-24 months, e.g. last/next month's period
	// or 2 years ahead) -> VerdictUnclear; another distance or older static
	// month (e.g. 2020_01 vs 2020_02, p2020_01 vs p2020_02) -> VerdictDifferent.
	for _, layout := range []string{"200601", "2006_01", "2006-01", "2006.01", "2006/01", "2006_Jan", "2006-Jan", "2006.Jan"} {
		if len(recNorm) != len(layout) || len(liveNorm) != len(layout) {
			continue
		}
		rt, err1 := time.ParseInLocation(layout, recNorm, time.UTC)
		lt, err2 := time.ParseInLocation(layout, liveNorm, time.UTC)
		if err1 != nil || err2 != nil {
			continue
		}
		sameRelMonth := false
		for _, loc := range commonTableUTCOffsets {
			recAt := opts.RecordedAt.In(loc)
			liveAt := now.In(loc)
			recOff := (rt.Year()*12 + int(rt.Month())) - (recAt.Year()*12 + int(recAt.Month()))
			liveOff := (lt.Year()*12 + int(lt.Month())) - (liveAt.Year()*12 + int(liveAt.Month()))
			if recOff == 0 && liveOff == 0 {
				return finalizeCalendarVerdict(VerdictAppMinted, "rounded_time_bucket", opts)
			}
			if recOff == liveOff && recOff >= -24 && recOff <= 24 {
				sameRelMonth = true
			}
		}
		if sameRelMonth {
			return VerdictUnclear, "relative_month_bucket"
		}
		return VerdictDifferent, ""
	}
	if len(recNorm) == 4 && len(liveNorm) == 4 && isPlainASCIIDigits(recNorm) && isPlainASCIIDigits(liveNorm) {
		rt, err1 := time.ParseInLocation("2006", recNorm, time.UTC)
		lt, err2 := time.ParseInLocation("2006", liveNorm, time.UTC)
		if err1 == nil && err2 == nil {
			sameRelYear := false
			for _, loc := range commonTableUTCOffsets {
				recOff := rt.Year() - opts.RecordedAt.In(loc).Year()
				liveOff := lt.Year() - now.In(loc).Year()
				if recOff == 0 && liveOff == 0 {
					return finalizeCalendarVerdict(VerdictAppMinted, "rounded_time_bucket", opts)
				}
				if recOff == liveOff && recOff >= -2 && recOff <= 2 {
					sameRelYear = true
				}
			}
			if sameRelYear {
				return VerdictUnclear, "relative_year_bucket"
			}
		}
		return VerdictDifferent, ""
	}
	return VerdictDifferent, ""
}

func tablePairIsKnown(opts Options, recVal, liveVal string) bool {
	if opts.IsKnownValue != nil && (opts.IsKnownValue(recVal) || opts.IsKnownValue(liveVal)) {
		return true
	}
	if opts.IsKnownRecordedValue != nil && opts.IsKnownRecordedValue(liveVal) {
		return true
	}
	return false
}

func isTableDelim(c byte, isIdent bool) bool {
	if c == '_' || c == '-' || c == '.' {
		return true
	}
	return !isIdent && (c == ':' || c == '/')
}

func trimTableDelimAffixes(a, b string, isIdent bool) (prefix, recMid, liveMid, suffix string) {
	maxPref := len(a)
	if len(b) < maxPref {
		maxPref = len(b)
	}
	prefEnd := 0
	for i := 0; i < maxPref && a[i] == b[i]; i++ {
		if isTableDelim(a[i], isIdent) {
			prefEnd = i + 1
		}
	}
	aRest, bRest := a[prefEnd:], b[prefEnd:]
	maxSuf := len(aRest)
	if len(bRest) < maxSuf {
		maxSuf = len(bRest)
	}
	sufLen := 0
	for i := 0; i < maxSuf && aRest[len(aRest)-1-i] == bRest[len(bRest)-1-i]; i++ {
		if isTableDelim(aRest[len(aRest)-1-i], isIdent) {
			sufLen = i + 1
		}
	}
	return a[:prefEnd], aRest[:len(aRest)-sufLen], bRest[:len(bRest)-sufLen], aRest[len(aRest)-sufLen:]
}

func isPlainASCIIDigits(s string) bool {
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

func isHexWithAlphaAndDigit(s string) bool {
	if len(s) < 8 {
		return false
	}
	hasAlpha, hasDigit := false, false
	var seen [128]bool
	distinct := 0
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
		if !seen[c] {
			seen[c] = true
			distinct++
		}
	}
	return hasAlpha && hasDigit && distinct >= 4
}

func absDur(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}
