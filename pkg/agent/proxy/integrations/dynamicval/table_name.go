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
	if recName == liveName {
		return VerdictAppMinted, ""
	}
	if opts.MockReplay {
		return VerdictDifferent, "mock_replay_exact"
	}
	if recName == "" || liveName == "" {
		return VerdictDifferent, "table_name_diff"
	}
	if tablePairIsKnown(opts, recName, liveName) {
		return VerdictDifferent, "known_value"
	}
	if opts.SQLName {
		if sRec, sLive, stripped := stripSharedSQLSchemaPrefix(recName, liveName); stripped {
			recName, liveName = sRec, sLive
		}
	}
	return matchTableNameVerdictDepth(recName, liveName, opts, 0, "")
}

// unquoteSQLIdent unwraps a single matching SQL identifier quote pair
// (`...`, "...", or [...]) with standard doubled-delimiter unescaping.
func unquoteSQLIdent(s string) (string, bool) {
	if len(s) < 3 {
		return s, false
	}
	var closeCh byte
	switch s[0] {
	case '`':
		closeCh = '`'
	case '"':
		closeCh = '"'
	case '[':
		closeCh = ']'
	default:
		return s, false
	}
	if s[len(s)-1] != closeCh {
		return s, false
	}
	var b strings.Builder
	b.Grow(len(s) - 2)
	for i := 1; i < len(s)-1; i++ {
		if s[i] == closeCh {
			if i+1 < len(s)-1 && s[i+1] == closeCh {
				b.WriteByte(closeCh)
				i++
				continue
			}
			return s, false
		}
		b.WriteByte(s[i])
	}
	if b.Len() == 0 {
		return s, false
	}
	return b.String(), true
}

func isSQLIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isSQLIdentChar(c byte) bool {
	return isSQLIdentStart(c) || (c >= '0' && c <= '9') || c == '$'
}

// splitLeadingSQLQualifier extracts a leading SQL catalog/schema qualifier
// before a dot separator, handling quoted (`s`., "s"., [s].) and unquoted
// (s.) identifiers.
func splitLeadingSQLQualifier(s string) (qual, rest string, quoted, ok bool) {
	if len(s) < 3 {
		return "", "", false, false
	}
	switch s[0] {
	case '`', '"', '[':
		closeCh := s[0]
		if closeCh == '[' {
			closeCh = ']'
		}
		var b strings.Builder
		for i := 1; i < len(s); i++ {
			if s[i] == closeCh {
				if i+1 < len(s) && s[i+1] == closeCh {
					b.WriteByte(closeCh)
					i++
					continue
				}
				if i+1 < len(s) && s[i+1] == '.' && i+2 < len(s) && b.Len() > 0 {
					return b.String(), s[i+2:], true, true
				}
				return "", "", false, false
			}
			b.WriteByte(s[i])
		}
		return "", "", false, false
	}
	if !isSQLIdentStart(s[0]) {
		return "", "", false, false
	}
	dot := strings.IndexByte(s, '.')
	if dot <= 0 || dot >= len(s)-1 {
		return "", "", false, false
	}
	prefix := s[:dot]
	for i := 1; i < len(prefix); i++ {
		if !isSQLIdentChar(prefix[i]) {
			return "", "", false, false
		}
	}
	return prefix, s[dot+1:], false, true
}

func isDottedMonthTail(s string) bool {
	if len(s) >= 2 && isPlainASCIIDigits(s[:2]) && s[:2] >= "01" && s[:2] <= "12" {
		if len(s) == 2 || !isASCIIAlnumByte(s[2]) {
			if len(s) >= 5 && s[2] == '.' && isPlainASCIIDigits(s[3:5]) && s[3:5] >= "01" && s[3:5] <= "31" {
				return len(s) == 5 || !isASCIIAlnumByte(s[5])
			}
			return true
		}
	}
	if len(s) >= 3 && (len(s) == 3 || !isASCIIAlnumByte(s[3])) {
		switch strings.ToLower(s[:3]) {
		case "jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec":
			return true
		}
	}
	return false
}

func isDottedMonthYearTail(s string) bool {
	if len(s) < 7 || s[2] != '.' {
		return false
	}
	if !isPlainASCIIDigits(s[:2]) || s[:2] < "01" || s[:2] > "12" {
		return false
	}
	if !isPlainASCIIDigits(s[3:7]) || s[3:7] < "1970" || s[3:7] > "2100" {
		return false
	}
	return len(s) == 7 || !isASCIIAlnumByte(s[7])
}

// isDottedCalendarSplit reports whether an unquoted dot boundary sits inside a
// dotted calendar date/month bucket (e.g. events_2026.11, logs_2026.11.30,
// events_2026.Nov, logs_30.11.2026) rather than a SQL schema qualifier.
func isDottedCalendarSplit(qual, rRest, lRest string) bool {
	n := len(qual)
	if n >= 4 && isPlainASCIIDigits(qual[n-4:]) && qual[n-4:] >= "1970" && qual[n-4:] <= "2100" &&
		(n == 4 || qual[n-5] < '0' || qual[n-5] > '9') {
		if isDottedMonthTail(rRest) && isDottedMonthTail(lRest) {
			return true
		}
	}
	if n >= 2 && isPlainASCIIDigits(qual[n-2:]) && qual[n-2:] >= "01" && qual[n-2:] <= "31" &&
		(n == 2 || qual[n-3] < '0' || qual[n-3] > '9') {
		if isDottedMonthYearTail(rRest) && isDottedMonthYearTail(lRest) {
			return true
		}
	}
	return false
}

// stripSharedSQLSchemaPrefix strips any equal leading SQL catalog/schema
// qualifiers (unquoted, backtick-, double-, or bracket-quoted, single- or
// multi-level such as cat.s.A vs cat.s.B) and unquotes a matching outer SQL
// quote pair on the remaining table names so a shared "<schema>." qualifier
// never acts as an affix/prefix during table-name classification.
func stripSharedSQLSchemaPrefix(recName, liveName string) (string, string, bool) {
	r, l := recName, liveName
	changed := false
	for !looksLikeJWT(r) || !looksLikeJWT(l) {
		rq, rRest, rQuoted, okR := splitLeadingSQLQualifier(r)
		lq, lRest, lQuoted, okL := splitLeadingSQLQualifier(l)
		if !okR || !okL || rq != lq {
			break
		}
		if !rQuoted && !lQuoted && isDottedCalendarSplit(rq, rRest, lRest) {
			break
		}
		r, l = rRest, lRest
		changed = true
	}
	if ur, ok := unquoteSQLIdent(r); ok {
		r = ur
		changed = true
	}
	if ul, ok := unquoteSQLIdent(l); ok {
		l = ul
		changed = true
	}
	return r, l, changed
}

func combineTableCtx(outer, inner string) string {
	if outer == "" {
		return inner
	}
	if inner == "" {
		return outer
	}
	return outer + ":" + inner
}

func matchTableNameVerdictDepth(recName, liveName string, opts Options, depth int, parentCtx string) (Verdict, string) {
	if recName == liveName {
		return VerdictAppMinted, ""
	}
	if recName == "" || liveName == "" {
		return VerdictDifferent, "table_name_diff"
	}
	if tablePairIsKnown(opts, recName, liveName) {
		return VerdictDifferent, "known_value"
	}
	if v, r := matchRoundedTimeBucketVerdictWithCtx(recName, liveName, opts, parentCtx); v != VerdictDifferent || r == "static_calendar_stamp" {
		return v, r
	}
	if v, r := matchDelimitedRoundedTimeBucketVerdictWithCtx(recName, liveName, opts, false, parentCtx); v != VerdictDifferent || r == "static_calendar_stamp" {
		return v, r
	}
	// B3a: check whole-token JWT and standard base64 BEFORE trimTableDelimAffixes
	// (because '.' and '/' are table delimiters that would slice off a shared
	// JWT header like "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9." or base64 prefix).
	// Strip only a matching coarse namespace prefix up to ':', '|', '#', ',', '@'.
	if rTok, lTok, ok := extractWholeTokenAfterCoarsePrefix(recName, liveName); ok {
		if (!strings.ContainsAny(rTok, ":|#,@") && !strings.ContainsAny(lTok, ":|#,@") && looksLikeJWT(rTok) && looksLikeJWT(lTok)) ||
			(isStdBase64WithSpecial(rTok) && isStdBase64WithSpecial(lTok)) {
			cutOpts := opts
			cutOpts.CutPiece = true
			mv, _, mr := MatchFieldValueVerdict("token", rTok, lTok, cutOpts)
			if mv == VerdictAppMinted || mv == VerdictUnclear {
				return mv, mr
			}
			return VerdictDifferent, mr
		}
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
	if v, r := matchRoundedTimeBucketVerdictWithCtx(recMid, liveMid, opts, combineTableCtx(parentCtx, prefix)); v != VerdictDifferent || r == "static_calendar_stamp" {
		return v, r
	}

	// B3a fallback on trimmed rest (e.g. underscore/dash-prefixed JWT or base64).
	if (looksLikeJWT(recMid) && looksLikeJWT(liveMid)) ||
		(isStdBase64WithSpecial(recMid) && isStdBase64WithSpecial(liveMid)) {
		cutOpts := opts
		cutOpts.CutPiece = true
		mv, _, mr := MatchFieldValueVerdict("token", recMid, liveMid, cutOpts)
		if mv == VerdictAppMinted || mv == VerdictUnclear {
			return mv, mr
		}
		return VerdictDifferent, mr
	}

	// Case 2a: whole differing rest is one app-made token on both sides
	// (UUID, ULID, CUID, 21/32/43/64-char NanoID/base64url, or compact
	// 10..19-char NanoID with '_' / '-'), guarded against differing plain word
	// edges such as cart_<nanoid> vs room_<nanoid> (never applied to bare
	// UUIDs like v6/v7) and against structured mixed-case word identifiers
	// (Point 27 / T1, e.g. tblOrderItem / tblCustomerOrderDetails). Skip Case
	// 2a for dot/colon/slash/secondary-delim-qualified names or true composite
	// '_' names carrying a UUID or calendar segment so Case 2b inspects every
	// segment individually.
	if isUnderscoreUUID(recMid) && isUnderscoreUUID(liveMid) {
		mv, _, mr := MatchFieldValueVerdict("session_id", strings.ReplaceAll(recMid, "_", "-"), strings.ReplaceAll(liveMid, "_", "-"), opts)
		if mv == VerdictAppMinted || mv == VerdictUnclear {
			return mv, mr
		}
		return VerdictDifferent, mr
	}

	// Unwrap a matching single outer brace pair (e.g. Redis Cluster hash-tag
	// keys like cart:{<uuidv7>}) when neither side contains nested braces.
	if len(recMid) >= 3 && len(liveMid) >= 3 &&
		recMid[0] == '{' && recMid[len(recMid)-1] == '}' &&
		liveMid[0] == '{' && liveMid[len(liveMid)-1] == '}' &&
		!strings.ContainsAny(recMid[1:len(recMid)-1], "{}") &&
		!strings.ContainsAny(liveMid[1:len(liveMid)-1], "{}") {
		recMid = recMid[1 : len(recMid)-1]
		liveMid = liveMid[1 : len(liveMid)-1]
		if tablePairIsKnown(opts, recMid, liveMid) {
			return VerdictDifferent, "known_value"
		}
		if v, r := matchRoundedTimeBucketVerdictWithCtx(recMid, liveMid, opts, combineTableCtx(parentCtx, prefix)); v != VerdictDifferent || r == "static_calendar_stamp" {
			return v, r
		}
	}

	hasPrefixOrSuffix := prefix != "" || suffix != "" || depth > 0
	skipWholeToken := strings.ContainsAny(recMid, ".:/|#,@") || strings.ContainsAny(liveMid, ".:/|#,@") ||
		isCompositeMidTable(recMid) || isCompositeMidTable(liveMid) ||
		isStructuredAlphaOrEdgeDigits(recMid) || isStructuredAlphaOrEdgeDigits(liveMid) ||
		hasAlignedMiddleWordSubpart(recMid, liveMid)
	if !skipWholeToken && (IsUUID(recMid) && IsUUID(liveMid)) {
		if isSequentialSameVersionUUIDPair(recMid, liveMid) {
			return VerdictDifferent, "table_name_uuid_diff"
		}
		if mv, _, mr := MatchFieldValueVerdict("session_id", recMid, liveMid, opts); mv == VerdictAppMinted {
			return VerdictAppMinted, mr
		} else if mv == VerdictUnclear {
			return VerdictUnclear, mr
		}
		return VerdictDifferent, "table_name_uuid_diff"
	}
	if isPrefixedSingleTitleWord(recMid) && isPrefixedSingleTitleWord(liveMid) {
		return VerdictDifferent, "table_name_diff"
	}
	if !skipWholeToken && !hasDifferingLowerWordEdge(recMid, liveMid) {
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
		if isCompactAlnumDashTokenPair(recMid, liveMid) {
			return VerdictUnclear, "compact_random_token"
		}
		if isShortRandomTokenPair(recMid, liveMid) {
			return VerdictUnclear, "table_name_short_random_token"
		}
	}

	fullPrefix := combineTableCtx(parentCtx, prefix)
	// B1: short random codes (5..12 alnum after equal prefix, same length or
	// lowercase base36 diff <= 1, at least one side mixes letters & digits) -> Unclear.
	// Evaluated AFTER Case 2a so 10..12-char NanoIDs stay VerdictAppMinted (zero notice).
	if isShortCodeRestPairWithAffix(recMid, liveMid, hasPrefixOrSuffix, fullPrefix, opts.SQLName) {
		return VerdictUnclear, "short_random_code"
	}

	// B3b: when both sides contain the same secondary delimiter ('|', '#',
	// ',', '@'), split there and judge piece by piece with the same rules so
	// "42|1766554800123" vs "42|1766641200456" serves while "42|..." vs
	// "99|..." and "alice@example.com" vs "bob@example.com" stay Different.
	if depth < 3 {
		for _, sep := range []byte{'|', '#', ',', '@'} {
			if strings.IndexByte(recMid, sep) >= 0 && strings.IndexByte(liveMid, sep) >= 0 {
				rParts := strings.Split(recMid, string(sep))
				lParts := strings.Split(liveMid, string(sep))
				if len(rParts) != len(lParts) {
					return VerdictDifferent, "table_name_segment_diff"
				}
				overall := VerdictAppMinted
				reason := ""
				for i := range rParts {
					if rParts[i] == lParts[i] {
						continue
					}
					segCtx := fullPrefix
					if i > 0 {
						segCtx = combineTableCtx(fullPrefix, strings.Join(rParts[:i], ":"))
					}
					v, r := matchTableNameVerdictDepth(rParts[i], lParts[i], opts, depth+1, segCtx)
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
			segCtx := fullPrefix
			if i > 0 {
				segCtx = combineTableCtx(fullPrefix, strings.Join(recSegs[:i], ":"))
			}
			v, r := matchTableNameVerdictDepth(recSegs[i], liveSegs[i], opts, depth+1, segCtx)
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
			segCtx := fullPrefix
			if i > 0 {
				segCtx = combineTableCtx(fullPrefix, strings.Join(recSegs[:i], ":"))
			}
			v, r := matchTableNameVerdictDepth(recSegs[i], liveSegs[i], opts, depth+1, segCtx)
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

	// Case 2b (fine): split on '.', '_', '-' while keeping 36-char UUID spans
	// intact so compound keys like upload:<uuidv7>-<epoch> or <uuidv6>-<uuidv6>
	// judge each UUID and epoch independently instead of shattering UUID hyphens.
	recParts, recDelims := splitByFineDelimsPreservingUUIDs(recMid)
	liveParts, liveDelims := splitByFineDelimsPreservingUUIDs(liveMid)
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
		partCtx := fullPrefix
		if i > 0 {
			partCtx = combineTableCtx(fullPrefix, strings.Join(recParts[:i], ":"))
		}
		v, r := classifySingleTablePart(rp, lp, opts, hasPrefixOrSuffix || len(recParts) > 1, partCtx)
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

func classifySingleTablePart(rp, lp string, opts Options, hasAffix bool, keyCtx string) (Verdict, string) {
	if rp == "" || lp == "" {
		return VerdictDifferent, "table_name_segment_diff"
	}
	if tablePairIsKnown(opts, rp, lp) {
		return VerdictDifferent, "known_value"
	}
	if len(rp) >= 3 && len(lp) >= 3 &&
		rp[0] == '{' && rp[len(rp)-1] == '}' &&
		lp[0] == '{' && lp[len(lp)-1] == '}' &&
		!strings.ContainsAny(rp[1:len(rp)-1], "{}") &&
		!strings.ContainsAny(lp[1:len(lp)-1], "{}") {
		rp = rp[1 : len(rp)-1]
		lp = lp[1 : len(lp)-1]
		if tablePairIsKnown(opts, rp, lp) {
			return VerdictDifferent, "known_value"
		}
	}
	if v, r := matchRoundedTimeBucketVerdictWithCtx(rp, lp, opts, keyCtx); v != VerdictDifferent || r == "static_calendar_stamp" {
		return v, r
	}
	if isPrefixedSingleTitleWord(rp) && isPrefixedSingleTitleWord(lp) {
		return VerdictDifferent, "table_name_diff"
	}
	if isStructuredAlphaOrEdgeDigits(rp) || isStructuredAlphaOrEdgeDigits(lp) {
		if isShortCodeRestPairWithAffix(rp, lp, hasAffix, keyCtx, opts.SQLName) {
			return VerdictUnclear, "short_random_code"
		}
		return VerdictDifferent, "table_name_diff"
	}
	if IsUUID(rp) && IsUUID(lp) {
		if isSequentialSameVersionUUIDPair(rp, lp) {
			return VerdictDifferent, "table_name_uuid_diff"
		}
		if mv, _, mr := MatchFieldValueVerdict("session_id", rp, lp, opts); mv == VerdictAppMinted {
			return VerdictAppMinted, mr
		} else if mv == VerdictUnclear {
			return VerdictUnclear, mr
		}
		return VerdictDifferent, "table_name_uuid_diff"
	}
	if mv, _, mr := MatchFieldValueVerdict("session_id", rp, lp, opts); mv == VerdictAppMinted {
		return VerdictAppMinted, mr
	} else if !opts.IndexIncomplete && isCompactNanoIDPair(rp, lp) {
		return VerdictAppMinted, "nanoid"
	} else if mv == VerdictUnclear && !isLetterMarkedCalendarLike(rp) && !isLetterMarkedCalendarLike(lp) &&
		isUnclearRandomTablePartPair(rp, lp) {
		return VerdictUnclear, mr
	}
	if isCompactNanoIDPair(rp, lp) {
		return VerdictUnclear, "incomplete_origin_index"
	}
	if isShortRandomTokenPair(rp, lp) {
		return VerdictUnclear, "table_name_short_random_token"
	}
	if isShortCodeRestPairWithAffix(rp, lp, hasAffix, keyCtx, opts.SQLName) {
		return VerdictUnclear, "short_random_code"
	}
	recNum := isPlainASCIIDigits(rp)
	liveNum := isPlainASCIIDigits(lp)
	if recNum || liveNum {
		// B2: 1- or 2-digit clock unit (minute, hour, day, month, or ISO week)
		// matching BOTH RecordedAt and Now on the same unit in one common zone.
		if recNum && liveNum && len(rp) <= 2 && len(lp) <= 2 && isBothSidesClockUnit(rp, lp, keyCtx, opts) {
			return VerdictUnclear, "clock_unit_part"
		}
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

// isStructuredAlphaOrEdgeDigits extends isStructuredAlphaPiece to also catch
// structured mixed-case names carrying trailing/leading/interior digits (e.g.
// tblOrderItemQueue123, OrderV2Item, OAuth2Token, Base64Value, Sha256Table,
// Order2020Log, tblOrderItemV2Archive, K8sPodEntry, S3BktStore) so real
// mixed-case names never slip into random token rules.
func isStructuredAlphaOrEdgeDigits(s string) bool {
	if isStructuredAlphaPiece(s) {
		return true
	}
	if len(s) < 6 {
		return false
	}
	// Strip a leading known tech acronym / compound prefix (OAuth, HTTPS,
	// OAUTH, Web3, Http2, Base64, Sha256, Gzip, Kafka, K8s, S3, etc.) followed
	// by a TitleCase/structured rest.
	for _, pref := range []string{"OAuth2", "OAuth", "OAUTH", "HTTPS", "Http2", "Web3", "Base64", "Sha256", "SHA256", "Gzip", "Kafka", "K8s", "k8s", "S3", "s3", "E2e", "e2e", "B2b", "B2c", "V1", "V2", "V3", "v1", "v2", "v3"} {
		if strings.HasPrefix(s, pref) && len(s)-len(pref) >= 3 {
			rest := s[len(pref):]
			if isStructuredAlphaOrEdgeDigits(rest) || isCamelOrTitleIdentifier(rest) {
				return true
			}
		}
	}
	// Strip a leading 1..3 lowercase prefix (tb, vw, t, v, tmp, dim, etc.) or
	// 1..4 uppercase acronym prefix (T, V, GL, AP, AR, HR, PO, ERP, etc.) when the
	// remainder is at least two TitleCase words passing isStructuredAlphaPiece
	// (e.g. tbOrderItem, vwOrderSummary, tOrderItem, TOrderItem, GLJournalEntry).
	if hasTwoTitleWordsAfterPrefix(s) {
		return true
	}
	// Trailing digits on a >=8-char structured alpha stem (e.g. tblOrderItemQueue123)
	// or a prefixed two-title-word table stem (e.g. tOrderItem1, TOrderItem1).
	end := len(s)
	for end > 0 && s[end-1] >= '0' && s[end-1] <= '9' {
		end--
	}
	if end < len(s) && ((end >= 8 && isStructuredAlphaPiece(s[:end])) || hasTwoTitleWordsAfterPrefix(s[:end])) {
		return true
	}
	// Interior version marker (V1..V9, e.g. OrderV2Item, UserV2Profile,
	// tblOrderItemV2Archive) or 4-digit calendar year (1970..2100, e.g.
	// Order2020Log, Event2021Map) flanked by structured alpha words.
	for i := 3; i < len(s)-3; i++ {
		if s[i] < '0' || s[i] > '9' {
			continue
		}
		j := i
		for j < len(s) && s[j] >= '0' && s[j] <= '9' {
			j++
		}
		dLen := j - i
		isVerDigit := i >= 4 && dLen == 1 && (s[i-1] == 'V' || s[i-1] == 'v')
		isYearDigits := dLen == 4 && s[i:j] >= "1970" && s[i:j] <= "2100"
		if (isVerDigit || isYearDigits) && j+2 < len(s) && s[j] >= 'A' && s[j] <= 'Z' && s[j+1] >= 'a' && s[j+1] <= 'z' {
			left := s[:i]
			if isVerDigit {
				left = s[:i-1]
			}
			right := s[j:]
			if len(left) >= 3 && isStructuredAlphaPiece(left) && isStructuredAlphaPiece(right) {
				return true
			}
		}
		i = j
	}
	return false
}

// hasTwoTitleWordsAfterPrefix reports whether s is ASCII letters starting with
// a 1..3 lowercase table/view prefix (e.g. tb, vw, t, v) or a 1..4 uppercase
// acronym prefix (e.g. T, V, GL, AP, HR, PO) followed by at least two TitleCase words
// ([A-Z][a-z]{2,}) that pass isStructuredAlphaPiece.
func hasTwoTitleWordsAfterPrefix(s string) bool {
	if len(s) < 7 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	restStart := -1
	if s[0] >= 'a' && s[0] <= 'z' {
		k := 0
		for k < len(s) && k < 4 && s[k] >= 'a' && s[k] <= 'z' {
			k++
		}
		if k >= 1 && k <= 3 && k+5 < len(s) && s[k] >= 'A' && s[k] <= 'Z' && s[k+1] >= 'a' && s[k+1] <= 'z' {
			restStart = k
		}
	} else {
		u := 0
		for u < len(s) && u < 6 && s[u] >= 'A' && s[u] <= 'Z' {
			u++
		}
		if u >= 2 && u <= 5 && u < len(s) && s[u] >= 'a' && s[u] <= 'z' {
			restStart = u - 1
		}
	}
	if restStart < 0 {
		return false
	}
	rest := s[restStart:]
	if len(rest) < 6 {
		return false
	}
	words := 0
	for i := 0; i < len(rest); {
		if rest[i] < 'A' || rest[i] > 'Z' {
			return false
		}
		j := i + 1
		for j < len(rest) && rest[j] >= 'a' && rest[j] <= 'z' {
			j++
		}
		if j-i < 3 {
			return false
		}
		words++
		i = j
	}
	return words >= 2 && isStructuredAlphaPiece(rest)
}

// isPrefixedSingleTitleWord reports whether s is a 1..3 lowercase or 1..4
// uppercase table/view prefix followed by a single TitleCase word (4+ letters
// with a vowel and no impossible consonant bigram) plus optional trailing
// digits (e.g. tbCustomer1, tbCustomer, tProduct, TCustomer, vwInvoice,
// GLAccount, HREmployee, tbOrder2024). Used as a pair-level guard so two
// prefixed single-word table names are always refused without affecting random
// NanoIDs.
func isPrefixedSingleTitleWord(s string) bool {
	end := len(s)
	for end > 0 && s[end-1] >= '0' && s[end-1] <= '9' {
		end--
	}
	if len(s)-end > 4 {
		return false
	}
	stem := s[:end]
	if len(stem) < 5 {
		return false
	}
	for i := 0; i < len(stem); i++ {
		c := stem[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	restStart := -1
	if stem[0] >= 'a' && stem[0] <= 'z' {
		k := 0
		for k < len(stem) && k < 4 && stem[k] >= 'a' && stem[k] <= 'z' {
			k++
		}
		if k >= 1 && k <= 3 && k+3 < len(stem) && stem[k] >= 'A' && stem[k] <= 'Z' && stem[k+1] >= 'a' && stem[k+1] <= 'z' {
			restStart = k
		}
	} else {
		u := 0
		for u < len(stem) && u < 6 && stem[u] >= 'A' && stem[u] <= 'Z' {
			u++
		}
		if u >= 2 && u <= 5 && u < len(stem) && stem[u] >= 'a' && stem[u] <= 'z' {
			restStart = u - 1
		}
	}
	if restStart < 0 {
		return false
	}
	word := stem[restStart:]
	if len(word) < 4 || word[0] < 'A' || word[0] > 'Z' {
		return false
	}
	for i := 1; i < len(word); i++ {
		if word[i] < 'a' || word[i] > 'z' {
			return false
		}
	}
	low := strings.ToLower(word)
	return isCleanEnglishLikeStem(low)
}

// extractWholeTokenAfterCoarsePrefix strips an identical coarse namespace
// prefix and/or suffix bounded by ':', '|', '#', ',', or '@' (never '.' or '/')
// so a whole JWT ("refresh:eyJ...header.payload.sig" or "refresh:<jwt>:meta")
// or standard base64 token is inspected intact before trimTableDelimAffixes
// slices on '.' or '/'.
func extractWholeTokenAfterCoarsePrefix(a, b string) (string, string, bool) {
	maxPref := len(a)
	if len(b) < maxPref {
		maxPref = len(b)
	}
	prefEnd := 0
	for i := 0; i < maxPref && a[i] == b[i]; i++ {
		switch a[i] {
		case ':', '|', '#', ',', '@':
			prefEnd = i + 1
		}
	}
	rRest, lRest := a[prefEnd:], b[prefEnd:]
	maxSuf := len(rRest)
	if len(lRest) < maxSuf {
		maxSuf = len(lRest)
	}
	sufLen := 0
	for i := 0; i < maxSuf && rRest[len(rRest)-1-i] == lRest[len(lRest)-1-i]; i++ {
		switch rRest[len(rRest)-1-i] {
		case ':', '|', '#', ',', '@':
			sufLen = i + 1
		}
	}
	rRest = rRest[:len(rRest)-sufLen]
	lRest = lRest[:len(lRest)-sufLen]
	if rRest == "" || lRest == "" {
		return "", "", false
	}
	return rRest, lRest, true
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
	s = collapseEmbeddedUUIDs(s)
	if !strings.ContainsAny(s, "_-") {
		return false
	}
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == '_' || s[i] == '-' {
			if i > start {
				p := s[start:i]
				if isStructuredAlphaPiece(p) || isShortVersionPiece(p) ||
					isStaticRegionCode(strings.ToLower(p)) ||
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
		isNonRandomWordOrBusinessValue(s) || isHexWithAlphaAndDigit(s) ||
		isStructuredAlphaOrEdgeDigits(s) {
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
		if isKnownShortTableAbbrev(p) || isShortConnectorOrTechWord(p) {
			return true
		}
		if hasImpossibleWordBigram(p) {
			return false
		}
		if !hasWordVowel(p) {
			return false
		}
		return true
	}
	if allUpper {
		if len(p) > 6 {
			return false
		}
		low := strings.ToLower(p)
		if isKnownShortTableAbbrev(low) || isShortConnectorOrTechWord(low) {
			return true
		}
		if hasImpossibleWordBigram(low) {
			return false
		}
		if !hasWordVowel(low) {
			return false
		}
		return true
	}
	// Mixed-case identifier: walk word-by-word. First word must have >=2
	// lowercase letters (after optional leading uppercase); every subsequent
	// uppercase starts either a >=2-lowercase word, a known short acronym/
	// connector, or a final single/two-letter tag. To keep random consonant-
	// soup NanoIDs (e.g. "fjlMyjhnQxaQmlWwkZlgC") from ever matching, every
	// word chunk of >=4 letters must contain a vowel (a/e/i/o/u/y), at most
	// two 3-letter chunks may be known vowel-less abbreviations (tbl, stg,
	// fct, msg, txn, qty, cfg, dtl, trx, pmt, mgmt), and at most one unknown
	// 3..4-letter TitleCase vowel-less abbreviation is allowed when another
	// chunk is a >=4-letter vowel-bearing word.
	noVowel3 := 0
	unknownNoVowel := 0
	hasLongVowelWord := false
	hasKnownLeadingAbbrev := false
	checkChunk := func(seg string) bool {
		low := strings.ToLower(seg)
		if isKnownShortTableAbbrev(low) || isShortConnectorOrTechWord(low) {
			if !hasWordVowel(seg) && len(seg) <= 4 {
				noVowel3++
				return noVowel3 <= 2
			}
			if hasWordVowel(seg) && len(seg) >= 4 {
				hasLongVowelWord = true
			}
			return true
		}
		if !hasWordVowel(seg) {
			// Allow at most one unknown 3..4-letter TitleCase abbreviation
			// (e.g. Dtl, Trx, Pmt, Mgmt, Dept, Ctrl, Rcpt, Wms, Srvr, Vndr)
			// provided it has no impossible bigram and another chunk is a
			// >=4-letter vowel-bearing word.
			if len(seg) >= 3 && len(seg) <= 4 && seg[0] >= 'A' && seg[0] <= 'Z' &&
				unknownNoVowel == 0 && !hasImpossibleWordBigram(low) && low[0] != low[1] {
				unknownNoVowel++
				return true
			}
			return false
		}
		if hasImpossibleWordBigram(low) {
			return false
		}
		// Reject chunks with 5+ consecutive non-vowel consonants (matching
		// dynamicval.go:isValidCamelSegment so 4-consonant English words like
		// Workflow, Workspace, Background, Subscription, Transcript stay recognized).
		consRun := 0
		maxConsRun := 0
		for k := 0; k < len(low); k++ {
			if isWordVowel(low[k]) {
				consRun = 0
			} else {
				consRun++
				if consRun > maxConsRun {
					maxConsRun = consRun
				}
				if consRun >= 5 {
					return false
				}
			}
		}
		if len(low) >= 4 && !isWordVowel(low[0]) && !isWordVowel(low[1]) && low[0] != low[1] {
			switch low[:2] {
			case "bl", "br", "ch", "cl", "cr", "dr", "dw", "fl", "fr", "gh", "gl", "gr",
				"kn", "ph", "pl", "pr", "ps", "sc", "sh", "sk", "sl", "sm", "sn", "sp",
				"sq", "st", "sw", "th", "tr", "tw", "wh", "wr", "db", "fk", "pk", "tx",
				"tz", "ht", "js", "xm", "ss", "tl", "dn", "cs", "pd", "cd", "cf", "ct",
				"mg", "sv", "sr", "ds", "tm", "us", "pw", "bt", "lb", "hd", "ft", "pt",
				"rp", "fm", "lk", "mk", "mn", "cn", "nf", "rt", "bk", "qt",
				"ld", "rb", "ng", "mq", "sf", "jd", "dh", "gd", "vl", "xl", "ws", "mt", "nt", "pg":
			default:
				return false
			}
		}
		if len(seg) >= 4 && (maxConsRun <= 3 || hasKnownLeadingAbbrev) {
			hasLongVowelWord = true
		}
		return true
	}

	i := 0
	if p[0] >= 'A' && p[0] <= 'Z' && len(p) >= 3 && p[1] >= 'A' && p[1] <= 'Z' {
		// Allow a leading 2..4-letter known ALL-CAPS acronym followed by a
		// TitleCase word (e.g. "SQLQueryLog", "JWTAuthLog", "APIKeyTable").
		upEnd := 0
		for upEnd < len(p) && p[upEnd] >= 'A' && p[upEnd] <= 'Z' {
			upEnd++
		}
		if upEnd == len(p) {
			return false
		}
		acroLen := upEnd - 1
		if acroLen < 2 || acroLen > 4 || !isShortConnectorOrTechWord(strings.ToLower(p[:acroLen])) {
			return false
		}
		i = acroLen // next loop iteration starts at the TitleCase word
	} else {
		if p[0] >= 'A' && p[0] <= 'Z' {
			i = 1
		}
		firstStart := 0
		firstLow := 0
		for i < len(p) && p[i] >= 'a' && p[i] <= 'z' {
			firstLow++
			i++
		}
		firstChunk := p[firstStart:i]
		if isKnownShortTableAbbrev(strings.ToLower(firstChunk)) {
			hasKnownLeadingAbbrev = true
		}
		if firstLow == 1 && len(firstChunk) == 2 {
			switch strings.ToLower(firstChunk) {
			case "my", "pg", "id", "db", "ip", "ui", "ux", "os", "vm", "io", "qa", "ci", "cd", "pr", "tx", "pk", "fk":
				// Leading 2-letter known tech prefix (e.g. "MySQLTable", "PgSqlLog", "IdMappingTbl", "DbConfigTbl").
			default:
				return false
			}
		} else if firstLow < 2 || !checkChunk(firstChunk) {
			return false
		}
	}
	for i < len(p) {
		if p[i] < 'A' || p[i] > 'Z' {
			return false
		}
		// Allow a final 1-letter tag (e.g. "tenantA", "OrderV") or a final
		// 2-letter known ALL-CAPS acronym (e.g. "UserID", "ItemNO", "OrderDB").
		if i == len(p)-1 || (i == len(p)-2 && p[i+1] >= 'A' && p[i+1] <= 'Z' && isShortConnectorOrTechWord(strings.ToLower(p[i:]))) {
			return true
		}
		// Allow an interior 2- or 3-letter known uppercase acronym followed by
		// a TitleCase word (e.g. "UserIDMapping", "OrderXMLDetail").
		upStart := i
		for i < len(p) && p[i] >= 'A' && p[i] <= 'Z' {
			i++
		}
		upLen := i - upStart
		if upLen >= 2 {
			if i == len(p) {
				return upLen <= 4 && isShortConnectorOrTechWord(strings.ToLower(p[upStart:i]))
			}
			// Last uppercase letter starts the following TitleCase word (e.g. "ID" + "Mapping").
			acronym := strings.ToLower(p[upStart : i-1])
			if upLen-1 < 2 || upLen-1 > 4 || !isShortConnectorOrTechWord(acronym) {
				return false
			}
			i-- // rewind to start of TitleCase word
			upStart = i
			i++ // consume its leading uppercase letter
		}
		lowRun := 0
		for i < len(p) && p[i] >= 'a' && p[i] <= 'z' {
			lowRun++
			i++
		}
		// Allow a final 2-letter TitleCase tail word (e.g. "UserId", "ItemNo",
		// "OrderDb") or an interior 2-letter known connector/tech word (e.g.
		// "OrderByIdCache", "UserInDbCache") after an initial >=2-lowercase
		// word; other 1-lowercase chunks stay false so random mixed-case tokens
		// are never misread as words.
		if lowRun == 0 {
			return false
		}
		if lowRun == 1 {
			word2 := strings.ToLower(p[i-2 : i])
			if i < len(p) {
				if !isShortConnectorOrTechWord(word2) {
					return false
				}
			} else if unknownNoVowel > 0 && !isShortConnectorOrTechWord(word2) {
				return false
			}
			continue
		}
		if !checkChunk(p[upStart:i]) {
			return false
		}
	}
	if unknownNoVowel > 0 && !hasLongVowelWord {
		return false
	}
	return true
}

func hasWordVowel(seg string) bool {
	for k := 0; k < len(seg); k++ {
		if isWordVowel(seg[k]) {
			return true
		}
	}
	return false
}

func hasImpossibleWordBigram(low string) bool {
	// Reject 'q' not followed by 'u' unless it is a known tech abbreviation/word.
	for i := 0; i < len(low); i++ {
		if low[i] == 'q' && (i+1 >= len(low) || low[i+1] != 'u') {
			switch low {
			case "qty", "sql", "faq", "seq", "req", "qtr", "mq", "sqs", "mysql", "pgsql", "graphql", "ql":
			default:
				return true
			}
		}
	}
	// Keep only genuinely impossible English/tech bigrams so real words like
	// Type/Crypto (yp), Workflow/Backfill (kf), Object/Subject (bj), Endpoint
	// (dp), Adjust (dj), Keyword (yw), Hybrid (yb), Background (kg), Checkbox
	// (kb), Upgrade/PgSql (pg), Subgroup/Subfolder/Subkey/Subpage (bg/bf/bk/bp)
	// are never falsely rejected as random tokens.
	for i := 0; i+1 < len(low); i++ {
		a, b := low[i], low[i+1]
		switch {
		case a == 'j' && (b == 'x' || b == 'z' || b == 'f' || b == 'y' || b == 'k' || b == 'v' || b == 'w' || b == 'b' || b == 'c' || b == 'g' || b == 'h' || b == 'm' || b == 'n' || b == 'p' || b == 'r' || b == 's' || b == 't'):
			return true
		case a == 'v' && (b == 'x' || b == 'z' || b == 'w' || b == 'f' || b == 'k' || b == 'p' || b == 'g' || b == 'h' || b == 'm' || b == 'b'):
			return true
		case a == 'x' && (b == 'z' || b == 'j' || b == 'v' || b == 'w' || b == 'k' || b == 'g' || b == 'h' || b == 'f' || b == 'b'):
			return true
		case a == 'z' && (b == 'x' || b == 'j' || b == 'v' || b == 'f' || b == 'k' || b == 'g' || b == 'p' || b == 'b'):
			return true
		case a == 'f' && (b == 'v' || b == 'z' || b == 'j' || b == 'x' || b == 'w' || b == 'b' || b == 'p'):
			return true
		case a == 'h' && (b == 'x' || b == 'z' || b == 'j' || b == 'v' || b == 'g' || b == 'p'):
			return true
		case a == 'k' && (b == 'x' || b == 'z' || b == 'j' || b == 'v'):
			return true
		case a == 'p' && (b == 'x' || b == 'z' || b == 'j' || b == 'v' || b == 'b'):
			return true
		case a == 'w' && (b == 'x' || b == 'z' || b == 'j' || b == 'v' || b == 'g' || b == 'k' || b == 'p' || b == 'f'):
			return true
		case a == 'g' && (b == 'x' || b == 'z' || b == 'j' || b == 'v' || b == 'k' || b == 'p' || b == 'f'):
			return true
		case a == 'b' && (b == 'x' || b == 'z' || b == 'v'):
			return true
		case a == 'm' && (b == 'x' || b == 'z' || b == 'j' || b == 'v' || b == 'k'):
			return true
		case a == 'c' && (b == 'x' || b == 'z' || b == 'j' || b == 'v' || b == 'g' || b == 'b'):
			return true
		case a == 'd' && (b == 'z' || b == 'k'):
			return true
		case a == 'y' && (b == 'x' || b == 'j' || b == 'v' || b == 'k' || b == 'g' || b == 'f'):
			return true
		}
	}
	return false
}

// isCompactAlnumDashTokenPair catches 10..19-char random NanoID/base64url
// tokens that drew only single-case + digits (with or without '_'/'-'), e.g.
// "4JID4BZLWU" or "-H56Z_NW70" or "6_t87pb23w", as VerdictUnclear while still
// refusing plain words, structured identifiers, word+edge-digits, versions,
// and hex.
func isCompactAlnumDashTokenPair(a, b string) bool {
	if !isCompactAlnumDashToken(a) || !isCompactAlnumDashToken(b) {
		return false
	}
	return tokensPairwiseIndependent(a, b)
}

func isCompactAlnumDashToken(s string) bool {
	if len(s) < 10 || len(s) >= MinOpaqueTokenLen {
		return false
	}
	if isVersionLike(s) || isWordPhrase(s) || isPlainAlphaWord(s) ||
		isNonRandomWordOrBusinessValue(s) || isHexWithAlphaAndDigit(s) ||
		isStructuredAlphaOrEdgeDigits(s) || isWordWithEdgeDigits(s) ||
		isLetterMarkedCalendarLike(s) || isNumericCalendarStamp(s) ||
		hasMiddleWordSubpart(s) {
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
	if strings.ContainsAny(s, "_-") && isAllStructuredWordPieces(s) {
		return false
	}
	if !hasDigit && isCamelOrTitleIdentifier(s) {
		return false
	}
	return shannonEntropy(s) >= 2.2
}

func isStaticRegionCode(low string) bool {
	switch low {
	case "sg", "hk", "jp", "uk", "eu", "kr", "tw", "cn", "de", "fr", "nl", "br",
		"mx", "ch", "pl", "cz", "tr", "vn", "th", "ph", "nz", "dk", "gr", "pt":
		return true
	}
	return false
}

func isStaticMiddleTableSubpart(mid string) bool {
	return isShortVersionPiece(mid) || isShortVersionTag(mid) ||
		isStaticRegionCode(strings.ToLower(mid)) ||
		isStructuredAlphaPiece(mid) || (isPlainASCIIDigits(mid) && len(mid) < 5)
}

func collapseEmbeddedUUIDs(s string) string {
	if len(s) < 36 || strings.IndexByte(s, '-') < 0 {
		return s
	}
	var b strings.Builder
	copied := 0
	for i := 0; i+36 <= len(s); {
		if (i == 0 || !isHexByte(s[i-1])) &&
			(i+36 == len(s) || !isHexByte(s[i+36])) &&
			isAnyUUIDSyntax(s[i:i+36]) {
			if b.Len() == 0 {
				b.Grow(len(s))
			}
			b.WriteString(s[copied:i])
			b.WriteString("00000000000000000000000000000000")
			i += 36
			copied = i
			continue
		}
		i++
	}
	if copied == 0 {
		return s
	}
	b.WriteString(s[copied:])
	return b.String()
}

// hasAlignedMiddleWordSubpart reports whether a and b share the exact same
// '_'/'-' delimiter skeleton (>=3 segments) and have a differing interior
// segment that is a static word/version/short-number on BOTH sides (e.g.
// "a1B2c3d4-v1-e5F6g7h8" vs "12A3b4c5-v2-98D7e6f5"). Embedded 8-4-4-4-12 UUIDs
// (any version, including braced cluster hash tags cart:{<uuid>} and compound
// keys upload:<uuid>-<epoch> / sess:<uuid>-<uuid>) are collapsed to a single
// hex atom before splitting so UUID groups are never cut into 4-hex chunks.
func hasAlignedMiddleWordSubpart(a, b string) bool {
	if !strings.ContainsAny(a, "_-") || !strings.ContainsAny(b, "_-") {
		return false
	}
	a = collapseEmbeddedUUIDs(a)
	b = collapseEmbeddedUUIDs(b)
	if !strings.ContainsAny(a, "_-") || !strings.ContainsAny(b, "_-") {
		return false
	}
	rParts, rDelims := splitByDelims(a, func(c byte) bool { return c == '_' || c == '-' })
	lParts, lDelims := splitByDelims(b, func(c byte) bool { return c == '_' || c == '-' })
	if len(rParts) < 3 || len(rParts) != len(lParts) || !equalByteSlice(rDelims, lDelims) {
		return false
	}
	for i := 1; i < len(rParts)-1; i++ {
		if rParts[i] != lParts[i] && isStaticMiddleTableSubpart(rParts[i]) && isStaticMiddleTableSubpart(lParts[i]) {
			return true
		}
	}
	return false
}

func hasMiddleWordSubpart(s string) bool {
	if !strings.ContainsAny(s, "_-") {
		return false
	}
	s = collapseEmbeddedUUIDs(s)
	if !strings.ContainsAny(s, "_-") {
		return false
	}
	parts := strings.FieldsFunc(s, func(r rune) bool { return r == '_' || r == '-' })
	if len(parts) < 3 {
		return false
	}
	for _, mid := range parts[1 : len(parts)-1] {
		if isShortVersionPiece(mid) || isShortVersionTag(mid) ||
			isStaticRegionCode(strings.ToLower(mid)) ||
			isStructuredAlphaPiece(mid) || (isPlainASCIIDigits(mid) && len(mid) < 5) {
			return true
		}
	}
	return false
}

func isKnownShortTableAbbrev(low string) bool {
	switch low {
	case "tbl", "dim", "fct", "stg", "rel", "msg", "txn", "qty", "cfg", "inv",
		"mgr", "svc", "src", "dst", "tmp", "usr", "pwd", "seq", "idx", "cnt",
		"str", "btn", "lbl", "hdr", "ftr", "pkg", "ctx", "ptr", "rpt", "fmt",
		"chk", "drv", "srv", "cls", "wrk", "grp", "lst", "tsk", "sch", "mnt",
		"cnf", "ctl", "cmd", "trk", "prx", "nfy", "rtr", "bkt", "qtr", "yr",
		"xml", "sql", "jwt", "ssl", "tls", "dns", "csv", "pdf", "ssh", "cdn",
		"rpc", "sdk", "cli", "sqs", "sns", "k8s", "pg",
		"dtl", "trx", "pmt", "mgmt", "ctrl", "dept", "rcpt", "addr", "acct":
		return true
	}
	return false
}

func isShortVersionTag(s string) bool {
	if len(s) < 4 || (s[0] != 'v' && s[0] != 'V') || s[1] < '0' || s[1] > '9' {
		return false
	}
	i := 1
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if len(s)-i < 2 {
		return false
	}
	for ; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}

func isStdBase64WithSpecial(s string) bool {
	if len(s) < 20 || len(s) > MaxOpaqueTokenLen {
		return false
	}
	hasSpecial := false
	hasUpper, hasLower, hasDigit := false, false, false
	padCount := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '=' {
			padCount++
			hasSpecial = true
			if padCount > 2 {
				return false
			}
			continue
		}
		if padCount > 0 {
			return false
		}
		switch {
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= '0' && c <= '9':
			hasDigit = true
		case c == '+' || c == '/':
			hasSpecial = true
		default:
			return false
		}
	}
	if !hasSpecial {
		return false
	}
	if padCount > 0 && len(s)%4 != 0 {
		return false
	}
	// Never classify an all-lowercase slash-delimited word path (e.g.
	// "users/profile/settings" or "api/v1/users/profile/settings") as base64.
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
	// When '/' is the only special char, require all three classes (upper,
	// lower, digit — matching tryDecodeBase64Candidate) so plain slash paths
	// like "cache:/api/customers/orders/recent" or "Users/Profile/Settings"
	// never bypass the delimiter split.
	if classes < 2 || (!strings.ContainsAny(s, "+=") && classes < 3) {
		return false
	}
	if strings.ContainsRune(s, '/') && !strings.ContainsAny(s, "+=") {
		segs := strings.Split(strings.Trim(s, "/"), "/")
		if len(segs) >= 2 {
			allWordLike := true
			for _, seg := range segs {
				if seg == "" {
					allWordLike = false
					break
				}
				if !isPlainAlphaWord(seg) && !isWordWithEdgeDigits(seg) &&
					!isStructuredAlphaOrEdgeDigits(seg) && !isShortVersionTag(seg) &&
					!isShortVersionPiece(seg) && !isPlainASCIIDigits(seg) {
					allWordLike = false
					break
				}
			}
			if allWordLike {
				return false
			}
		}
	}
	return shannonEntropy(s) >= 2.8
}

// isLettersWithOptionalTrailingDigits reports whether s consists solely of
// uniform-case ASCII letters once any trailing ASCII digits are trimmed (at
// least 1 letter, e.g. "keyauth", "oauth2", "scope1", "PA0001" -- never mixed-
// case random NanoIDs like "gopyAsykk1", interleaved digits like "m4r8t1" or
// "k3j9x2a", or pure digits like "104829").
func isLettersWithOptionalTrailingDigits(s string) bool {
	end := len(s)
	for end > 0 && s[end-1] >= '0' && s[end-1] <= '9' {
		end--
	}
	if end == 0 {
		return false
	}
	hasLower, hasUpper := false, false
	for i := 0; i < end; i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			hasLower = true
		} else if c >= 'A' && c <= 'Z' {
			hasUpper = true
		} else {
			return false
		}
		if hasLower && hasUpper {
			return false
		}
	}
	return true
}

// isShortCodeRestPairWithAffix implements B1: after an equal prefix/suffix, both rests
// are 5..12 ASCII letters/digits of the same length (or lowercase base36
// differing by at most 1 in length, e.g. Math.random().toString(36).slice(2)),
// and at least one side mixes letters and digits. Plain words, static calendar
// stamps, versions, structured mixed-case identifiers, and shared-alpha-prefix
// numbered entities (tenant1/tenant2, id1001/id1002) stay VerdictDifferent.
func isShortCodeRestPairWithAffix(a, b string, hasAffix bool, prefix string, sqlName bool) bool {
	if !hasAffix {
		return false
	}
	la, lb := len(a), len(b)
	if la < 5 || la > 12 || lb < 5 || lb > 12 {
		return false
	}
	// SQL table-name pieces consisting solely of letters (after trimming
	// trailing digits) are never random short codes; two differing pieces
	// always stay VerdictDifferent.
	if sqlName && isLettersWithOptionalTrailingDigits(a) && isLettersWithOptionalTrailingDigits(b) {
		return false
	}
	isAlnum := func(s string) (ok, lowerOnly, hasAlpha, hasDigit bool) {
		lowerOnly = true
		for i := 0; i < len(s); i++ {
			c := s[i]
			switch {
			case c >= 'a' && c <= 'z':
				hasAlpha = true
			case c >= 'A' && c <= 'Z':
				hasAlpha = true
				lowerOnly = false
			case c >= '0' && c <= '9':
				hasDigit = true
			default:
				return false, false, false, false
			}
		}
		return true, lowerOnly, hasAlpha, hasDigit
	}
	okA, lowA, alphaA, digA := isAlnum(a)
	okB, lowB, alphaB, digB := isAlnum(b)
	if !okA || !okB {
		return false
	}
	minLen := la
	if lb < minLen {
		minLen = lb
	}
	if la != lb {
		diff := la - lb
		if diff < 0 {
			diff = -diff
		}
		// Base36 Math.random().toString(36) ids (5..12 chars) may differ by 1
		// in length (e.g. session:3k9fq vs session:x7m2pa).
		if diff != 1 || !lowA || !lowB {
			return false
		}
	}
	// Never treat numbered word+digit pairs (equal or diff-by-1 length, e.g.
	// alpha1/beta2, alpha1/gamma2, user1/admin2, tenant1/region2,
	// customers1/inventory2, orders2020/events2021, ORDER10001/EVENT20002) or
	// word+digit vs plain real word (alice1/robert) as short random codes.
	if isSequentialWordPlusDigitPair(a, b) || isWordPlusDigitVsPlainWord(a, b) {
		return false
	}
	// At least one side must mix letters and digits.
	if (!alphaA || !digA) && (!alphaB || !digB) {
		return false
	}
	// Never treat structured mixed-case names, versions, or calendar stamps as
	// short random codes. All-lowercase or all-uppercase 5..12 char codes ARE
	// allowed here when the OTHER side mixes letters and digits (B1: e.g.
	// job:mxprtw vs job:m4r8t1, room:K7P2QX vs room:ABCDEF, tok:deadbe vs
	// tok:3fa9c1).
	if (!isUniformCaseASCII(a) && isStructuredAlphaOrEdgeDigits(a)) ||
		(!isUniformCaseASCII(b) && isStructuredAlphaOrEdgeDigits(b)) ||
		(isPrefixedSingleTitleWord(a) && (isPrefixedSingleTitleWord(b) || isStructuredAlphaOrEdgeDigits(b) || isWordWithEdgeDigits(b) || isPlainAlphaWord(b))) ||
		(isPrefixedSingleTitleWord(b) && (isStructuredAlphaOrEdgeDigits(a) || isWordWithEdgeDigits(a) || isPlainAlphaWord(a))) ||
		isVersionLike(a) || isVersionLike(b) ||
		(isShortVersionTag(a) && isShortVersionTag(b)) ||
		isNumericCalendarStamp(a) || isNumericCalendarStamp(b) ||
		isLetterMarkedCalendarLike(a) || isLetterMarkedCalendarLike(b) {
		return false
	}
	if (la >= 8 && shannonEntropy(a) < 1.2) || (lb >= 8 && shannonEntropy(b) < 1.2) {
		return false
	}
	// Never treat schema-qualified SQL word+digit table names (e.g.
	// "public.customers1" vs "public.inventory2") as short random codes.
	if sqlName && strings.HasSuffix(prefix, ".") && isWordWithEdgeDigits(a) && isWordWithEdgeDigits(b) {
		return false
	}
	// Reject shared-alpha-prefix numbered entities such as "tenant1"/"tenant2",
	// "order100"/"order101", and 1..2-letter sequential IDs ("id1001"/"id1002",
	// "p00001"/"p00002", "u0001"/"u0002", "us1001"/"us1002") without falsely
	// refusing unrelated 6-char random hex draws like "a68556" vs "a35122".
	sharedAlpha := 0
	for sharedAlpha < minLen && a[sharedAlpha] == b[sharedAlpha] &&
		((a[sharedAlpha] >= 'a' && a[sharedAlpha] <= 'z') || (a[sharedAlpha] >= 'A' && a[sharedAlpha] <= 'Z')) {
		sharedAlpha++
	}
	if sharedAlpha >= 1 && sharedAlpha < la && sharedAlpha < lb &&
		isPlainASCIIDigits(a[sharedAlpha:]) && isPlainASCIIDigits(b[sharedAlpha:]) {
		if sharedAlpha >= 3 {
			return false
		}
		da, db := a[sharedAlpha:], b[sharedAlpha:]
		sharedDigits := 0
		for sharedDigits < len(da) && sharedDigits < len(db) && da[sharedDigits] == db[sharedDigits] {
			sharedDigits++
		}
		if sharedDigits >= 2 {
			return false
		}
	}
	return true
}

func lastTableContextToken(ctx string) string {
	end := len(ctx)
	for end > 0 {
		c := ctx[end-1]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			break
		}
		end--
	}
	start := end
	for start > 0 {
		c := ctx[start-1]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			break
		}
		start--
	}
	return strings.ToLower(ctx[start:end])
}

func isCleanEnglishLikeStem(stem string) bool {
	if len(stem) < 3 || !strings.ContainsAny(stem, "aeiou") || hasImpossibleWordBigram(stem) {
		return false
	}
	if len(stem) >= 3 && !isWordVowel(stem[0]) && !isWordVowel(stem[1]) && !isWordVowel(stem[2]) {
		switch stem[:3] {
		case "str", "scr", "spl", "spr", "shr", "thr", "sch", "chr":
		default:
			return false
		}
	}
	// Reject rare/consonant-soup 2-letter onsets when stem is short.
	if len(stem) >= 4 && !isWordVowel(stem[0]) && !isWordVowel(stem[1]) && stem[0] != stem[1] {
		switch stem[:2] {
		case "bl", "br", "ch", "cl", "cr", "dr", "dw", "fl", "fr", "gh", "gl", "gr",
			"kn", "ph", "pl", "pr", "ps", "sc", "sh", "sk", "sl", "sm", "sn", "sp",
			"sq", "st", "sw", "th", "tr", "tw", "wh", "wr":
		default:
			return false
		}
	}
	return true
}

func isSequentialWordPlusDigitPair(a, b string) bool {
	splitStemNum := func(s string) (string, int, int, bool) {
		low := strings.ToLower(s)
		i := 0
		for i < len(low) && low[i] >= 'a' && low[i] <= 'z' {
			i++
		}
		dLen := len(low) - i
		if i < 3 || dLen < 1 || dLen > 5 {
			return "", 0, 0, false
		}
		n := 0
		for j := i; j < len(low); j++ {
			if low[j] < '0' || low[j] > '9' {
				return "", 0, 0, false
			}
			n = n*10 + int(low[j]-'0')
		}
		stem := low[:i]
		if !isCleanEnglishLikeStem(stem) {
			return "", 0, 0, false
		}
		return stem, n, dLen, true
	}
	stemA, na, dA, okA := splitStemNum(a)
	stemB, nb, dB, okB := splitStemNum(b)
	if !okA || !okB {
		return false
	}
	// Long (>=5-letter) real-word stems with trailing sequential/year/numbered
	// digits (e.g. customers1/inventory2, orders2020/events2021, ORDER10001/EVENT20002).
	if len(stemA) >= 5 && len(stemB) >= 5 && (len(a) >= 8 || len(b) >= 8) {
		d := na - nb
		if d < 0 {
			d = -d
		}
		if d <= 2 || (na >= 1970 && na <= 2100 && nb >= 1970 && nb <= 2100) || (na%1000 <= 2 && nb%1000 <= 2) {
			return true
		}
	}
	if dA > 2 || dB > 2 {
		return false
	}
	d := na - nb
	if d < 0 {
		d = -d
	}
	return na <= 20 && nb <= 20 && d <= 2
}

func isWordPlusDigitVsPlainWord(a, b string) bool {
	check := func(wd, plain string) bool {
		diff := len(plain) - len(wd)
		if len(plain) < 5 || len(wd) < 5 || diff < -1 || diff > 1 {
			return false
		}
		for i := 0; i < len(plain); i++ {
			if plain[i] < 'a' || plain[i] > 'z' {
				return false
			}
		}
		if !isCleanEnglishLikeStem(plain) {
			return false
		}
		i := 0
		for i < len(wd) && wd[i] >= 'a' && wd[i] <= 'z' {
			i++
		}
		if i < 4 || i != len(wd)-1 || (wd[i] != '1' && wd[i] != '2' && wd[i] != '0') {
			return false
		}
		stem := wd[:i]
		return isCleanEnglishLikeStem(stem)
	}
	return check(a, b) || check(b, a)
}

func hasRateLimitKeyHint(ctx string) bool {
	low := strings.ToLower(ctx)
	for _, kw := range []string{"ratelimit", "rate_limit", "rate-limit", "throttle", "quota"} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	for _, tok := range strings.FieldsFunc(low, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	}) {
		if tok == "rate" || tok == "rl" || tok == "limit" || tok == "limiter" {
			return true
		}
	}
	return false
}

func isEntityIDKeyContext(ctx string) bool {
	if hasRateLimitKeyHint(ctx) {
		return false
	}
	switch lastTableContextToken(ctx) {
	case "user", "users", "item", "items", "shard", "shards", "tenant", "tenants",
		"order", "orders", "acct", "account", "accounts", "cust", "customer", "customers",
		"prod", "product", "products", "sku", "node", "nodes", "pod", "pods",
		"worker", "workers", "part", "partition", "chunk", "page", "row", "col",
		"step", "stage", "tier", "level", "ver", "version", "v", "id", "uid", "pid", "cid":
		return true
	}
	return false
}

func hasHourKeyHint(ctx string) bool {
	tok := lastTableContextToken(ctx)
	switch tok {
	case "hour", "hours", "hr", "hrs", "hh", "h", "hourly":
		return true
	}
	low := strings.ToLower(ctx)
	return strings.Contains(low, "hour") || strings.Contains(low, "hourly") ||
		strings.Contains(low, ":hr:") || strings.Contains(low, "_hr_") ||
		strings.Contains(low, ":h:") || strings.Contains(low, "_h_")
}

func hasDistantCalendarYearInCtx(ctx string, recYear, liveYear int) bool {
	if hasRateLimitKeyHint(ctx) {
		return false
	}
	// Only treat a 4-digit year in ctx as a historical calendar date when it
	// is followed by a delimited 2-digit month and day (YYYY-MM-DD / YYYY_MM_DD
	// / YYYY:MM:DD / YYYY/MM/DD), never a bare 4-digit user/entity ID like
	// "usage:2001:14" or "rl:2001:37".
	for i := 0; i+10 <= len(ctx); i++ {
		if i > 0 && ctx[i-1] >= '0' && ctx[i-1] <= '9' {
			continue
		}
		sep := ctx[i+4]
		if (sep != '-' && sep != '_' && sep != ':' && sep != '/' && sep != '.') || ctx[i+7] != sep {
			continue
		}
		if i+10 < len(ctx) && ctx[i+10] >= '0' && ctx[i+10] <= '9' {
			continue
		}
		if !isPlainASCIIDigits(ctx[i:i+4]) || !isPlainASCIIDigits(ctx[i+5:i+7]) || !isPlainASCIIDigits(ctx[i+8:i+10]) {
			continue
		}
		if ctx[i+5:i+7] < "01" || ctx[i+5:i+7] > "12" || ctx[i+8:i+10] < "01" || ctx[i+8:i+10] > "31" {
			continue
		}
		y := int(ctx[i]-'0')*1000 + int(ctx[i+1]-'0')*100 + int(ctx[i+2]-'0')*10 + int(ctx[i+3]-'0')
		if y >= 1970 && y <= 2100 {
			dr := y - recYear
			if dr < 0 {
				dr = -dr
			}
			dl := y - liveYear
			if dl < 0 {
				dl = -dl
			}
			if dr > 1 && dl > 1 {
				return true
			}
		}
	}
	return false
}

// isBothSidesClockUnit implements B2 for 1- or 2-digit numeric key parts:
// returns true ONLY when recPart equals RecordedAt's minute, hour, day, month,
// or ISO week AND livePart equals Now's SAME unit in ONE common timezone.
// Entity/shard prefixes (user:12, item:5, shard_0, tenant_20) and contexts
// carrying a distant historical calendar year (2020) are never matched as clock
// units, and 24-offset Hour() matching requires an hour hint so a delta of +1h
// never swallows unrelated 0..23 numbers.
func isBothSidesClockUnit(rp, lp, keyCtx string, opts Options) bool {
	if opts.RecordedAt.IsZero() || rp == lp || len(rp) == 0 || len(rp) > 2 || len(lp) == 0 || len(lp) > 2 {
		return false
	}
	if isEntityIDKeyContext(keyCtx) {
		return false
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if hasDistantCalendarYearInCtx(keyCtx, opts.RecordedAt.UTC().Year(), now.UTC().Year()) {
		return false
	}
	parse2 := func(s string) (int, bool) {
		v := 0
		for i := 0; i < len(s); i++ {
			if s[i] < '0' || s[i] > '9' {
				return 0, false
			}
			v = v*10 + int(s[i]-'0')
		}
		return v, true
	}
	rv, okR := parse2(rp)
	lv, okL := parse2(lp)
	if !okR || !okL || rv == lv {
		return false
	}
	allowAllHourZones := hasHourKeyHint(keyCtx) || hasRateLimitKeyHint(keyCtx)
	if !allowAllHourZones {
		for _, loc := range []*time.Location{time.UTC, opts.RecordedAt.Location()} {
			if loc == nil {
				continue
			}
			if rv == opts.RecordedAt.In(loc).Hour() && lv == now.In(loc).Hour() {
				return true
			}
		}
	}
	for _, loc := range commonTableUTCOffsets {
		recAt := opts.RecordedAt.In(loc)
		liveAt := now.In(loc)
		if rv == recAt.Minute() && lv == liveAt.Minute() {
			return true
		}
		if allowAllHourZones && rv == recAt.Hour() && lv == liveAt.Hour() {
			return true
		}
		if rv == recAt.Day() && lv == liveAt.Day() {
			return true
		}
		if rv == int(recAt.Month()) && lv == int(liveAt.Month()) {
			return true
		}
		_, rw := recAt.ISOWeek()
		_, lw := liveAt.ISOWeek()
		if rv == rw && lv == lw {
			return true
		}
	}
	return false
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
			if prevUpper {
				return false
			}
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
		if (isPrefixedSingleTitleWord(x) && (isPrefixedSingleTitleWord(y) || isStructuredAlphaOrEdgeDigits(y) || isWordWithEdgeDigits(y) || isPlainAlphaWord(y))) ||
			(isPrefixedSingleTitleWord(y) && (isStructuredAlphaOrEdgeDigits(x) || isWordWithEdgeDigits(x) || isPlainAlphaWord(x))) {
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
					(sepA == '_' && ((isPrefixedSingleTitleWord(fa) && (isPrefixedSingleTitleWord(fb) || wordEdgeCaseStyle(fb) != 0)) || (isPrefixedSingleTitleWord(fb) && wordEdgeCaseStyle(fa) != 0)) && len(fa) >= 6 && len(fb) >= 6 && hasASCIIVowel(fa) && hasASCIIVowel(fb)) ||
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
					(sepA == '_' && ((isPrefixedSingleTitleWord(la) && (isPrefixedSingleTitleWord(lb) || wordEdgeCaseStyle(lb) != 0)) || (isPrefixedSingleTitleWord(lb) && wordEdgeCaseStyle(la) != 0)) && len(la) >= 6 && len(lb) >= 6 && hasASCIIVowel(la) && hasASCIIVowel(lb)) ||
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
	if opts.MockReplay {
		return false
	}
	v, _ := matchDelimitedRoundedTimeBucketVerdict(a, b, opts, isIdent)
	return v == VerdictAppMinted
}

func matchDelimitedRoundedTimeBucketVerdict(a, b string, opts Options, isIdent bool) (Verdict, string) {
	return matchDelimitedRoundedTimeBucketVerdictWithCtx(a, b, opts, isIdent, "")
}

func matchDelimitedRoundedTimeBucketVerdictWithCtx(a, b string, opts Options, isIdent bool, parentCtx string) (Verdict, string) {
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
	seenHistorical := false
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
			v, r := matchRoundedTimeBucketVerdictWithCtx(rMid, lMid, opts, combineTableCtx(parentCtx, a[:p]))
			if v == VerdictAppMinted {
				return v, r
			}
			if v == VerdictUnclear && bestV == VerdictDifferent {
				bestV, bestR = v, r
			}
			if v == VerdictDifferent && r == "static_calendar_stamp" {
				seenHistorical = true
			}
		}
	}
	if bestV == VerdictDifferent && seenHistorical {
		return VerdictDifferent, "static_calendar_stamp"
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
	// Accept YYYYwWW, YYYY_wWW, YYYY-wWW (case-insensitive 'w'), or YYYY:WW
	// (B2 ISO week bucket such as leaderboard:2026:52 -> leaderboard:2027:01).
	var yStr, wStr string
	switch {
	case len(s) == 7 && (s[4] == 'w' || s[4] == 'W'):
		yStr, wStr = s[:4], s[5:]
	case len(s) == 8 && (s[4] == '_' || s[4] == '-') && (s[5] == 'w' || s[5] == 'W'):
		yStr, wStr = s[:4], s[6:]
	case (len(s) == 6 || len(s) == 7) && s[4] == ':':
		yStr, wStr = s[:4], s[5:]
	default:
		return 0, 0, false
	}
	if !isPlainASCIIDigits(yStr) || !isPlainASCIIDigits(wStr) {
		return 0, 0, false
	}
	y := int(yStr[0]-'0')*1000 + int(yStr[1]-'0')*100 + int(yStr[2]-'0')*10 + int(yStr[3]-'0')
	w := 0
	for i := 0; i < len(wStr); i++ {
		w = w*10 + int(wStr[i]-'0')
	}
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

func isColonIDPlusClockUnit(recMid, liveMid, keyCtx string, opts Options) bool {
	if len(recMid) < 6 || len(recMid) > 7 || len(liveMid) < 6 || len(liveMid) > 7 || recMid[4] != ':' || liveMid[4] != ':' {
		return false
	}
	if recMid[:4] != liveMid[:4] {
		return false
	}
	return isBothSidesClockUnit(recMid[5:], liveMid[5:], combineTableCtx(keyCtx, recMid[:4]), opts)
}

func matchRoundedTimeBucketVerdictWithCtx(recMid, liveMid string, opts Options, keyCtx string) (Verdict, string) {
	if recMid == "" || liveMid == "" || recMid == liveMid || len(recMid) > 32 || len(liveMid) > 32 {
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

	// ISO week partitions (YYYYwWW, pYYYYwWW, YYYY_wWW, YYYY-wWW, YYYY:WW / YYYY:W).
	// For YYYY:XX where both XX are 01..12, evaluate the YYYY:MM month bucket
	// FIRST so "hits:2026:11" vs "hits:2026:12" returns VerdictAppMinted
	// ("rounded_time_bucket") rather than a relative ISO week offset.
	if ry, rw, okR := parseISOWeekBucket(recMid); okR {
		if ly, lw, okL := parseISOWeekBucket(liveMid); okL {
			if strings.ContainsRune(recMid, ':') && strings.ContainsRune(liveMid, ':') &&
				len(recMid) == 7 && len(liveMid) == 7 && rw >= 1 && rw <= 12 && lw >= 1 && lw <= 12 {
				if rt, err1 := time.ParseInLocation("2006:01", recMid, time.UTC); err1 == nil {
					if lt, err2 := time.ParseInLocation("2006:01", liveMid, time.UTC); err2 == nil {
						for _, loc := range commonTableUTCOffsets {
							recAt := opts.RecordedAt.In(loc)
							liveAt := now.In(loc)
							recOff := (rt.Year()*12 + int(rt.Month())) - (recAt.Year()*12 + int(recAt.Month()))
							liveOff := (lt.Year()*12 + int(lt.Month())) - (liveAt.Year()*12 + int(liveAt.Month()))
							if recOff == 0 && liveOff == 0 {
								return finalizeCalendarVerdict(VerdictAppMinted, "rounded_time_bucket", opts)
							}
						}
					}
				}
			}
			rMon, okRM := isoWeekMondayDayNum(ry, rw)
			lMon, okLM := isoWeekMondayDayNum(ly, lw)
			if okRM && okLM {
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
			}
			if (!strings.ContainsRune(recMid, ':') || rw > 12 || lw > 12) &&
				ry >= 1970 && ry <= 2100 && ly >= 1970 && ly <= 2100 &&
				!isColonIDPlusClockUnit(recMid, liveMid, keyCtx, opts) {
				return VerdictDifferent, "static_calendar_stamp"
			}
		}
	}
	if len(recMid) != len(liveMid) {
		return VerdictDifferent, ""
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
		{"2006-01-02_15_04", time.Hour},
		{"2006-01-02T15:04", time.Hour},
		{"2006-01-02:15:04", time.Hour},
		{"2006:01:02:15:04", time.Hour},
		{"2006/01/02/15/04", time.Hour},
		{"20060102_15", 2 * time.Hour},
		{"2006010215", 2 * time.Hour},
		{"2006-01-02:15", 2 * time.Hour},
		{"2006-01-02_15", 2 * time.Hour},
		{"2006-01-02-15", 2 * time.Hour},
		{"2006_01_02_15", 2 * time.Hour},
		{"2006/01/02/15", 2 * time.Hour},
		{"2006:01:02:15", 2 * time.Hour},
	}
	for _, bl := range layouts {
		if len(recNorm) != len(bl.layout) || len(liveNorm) != len(bl.layout) {
			continue
		}
		rtUTC, err1 := time.ParseInLocation(bl.layout, recNorm, time.UTC)
		if err1 != nil {
			continue
		}
		ltUTC, err2 := time.ParseInLocation(bl.layout, liveNorm, time.UTC)
		if err2 != nil {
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
		if rtUTC.Year() >= 1970 && rtUTC.Year() <= 2100 && ltUTC.Year() >= 1970 && ltUTC.Year() <= 2100 {
			return VerdictDifferent, "static_calendar_stamp"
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
	for _, layout := range []string{"2006-01-02", "2006_01_02", "2006.01.02", "2006/01/02", "2006:01:02", "20060102", "02-01-2006", "02_01_2006", "02.01.2006", "02/01/2006", "02-Jan-2006", "02_Jan_2006"} {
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
		if rt.Year() >= 1970 && rt.Year() <= 2100 && lt.Year() >= 1970 && lt.Year() <= 2100 &&
			!isColonIDPlusClockUnit(recMid, liveMid, keyCtx, opts) {
			return VerdictDifferent, "static_calendar_stamp"
		}
		return VerdictDifferent, ""
	}
	// Month buckets (including dot-separated 2026.12, month-name 2026_Dec, and
	// letter-marked pYYYY_MM / pYYYYMM / yYYYYmMM): current month ->
	// VerdictAppMinted (UNCLEAR if IndexIncomplete); same bounded relative month
	// distance to own clock (up to +/-24 months, e.g. last/next month's period
	// or 2 years ahead) -> VerdictUnclear; another distance or older static
	// month (e.g. 2020_01 vs 2020_02, p2020_01 vs p2020_02) -> VerdictDifferent.
	for _, layout := range []string{"200601", "2006_01", "2006-01", "2006.01", "2006/01", "2006:01", "2006_Jan", "2006-Jan", "2006.Jan"} {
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
		if rt.Year() >= 1970 && rt.Year() <= 2100 && lt.Year() >= 1970 && lt.Year() <= 2100 &&
			!isColonIDPlusClockUnit(recMid, liveMid, keyCtx, opts) {
			return VerdictDifferent, "static_calendar_stamp"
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

// isSequentialSameVersionUUIDPair reports whether two dynamic RFC 4122/9562
// UUIDs share the same version yet fail pairwise independence (e.g. sequential
// or 1-char-mutated test fixtures). Different versions (v4 -> v7 migration) or
// older process-startup UUIDs (>1h old) are NOT refused here and instead fall
// through to MatchFieldValueVerdict (VerdictUnclear with notice).
func isSequentialSameVersionUUIDPair(a, b string) bool {
	if !IsUUID(a) || !IsUUID(b) {
		return false
	}
	return a[14] == b[14] && !matchUUIDPair(a, b)
}

// isISODate10 reports whether s is a 10-byte YYYY-MM-DD calendar date in 1970..2100.
func isISODate10(s string) bool {
	if len(s) != 10 || s[4] != '-' || s[7] != '-' {
		return false
	}
	for _, i := range []int{0, 1, 2, 3, 5, 6, 8, 9} {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	yr := s[0:4]
	mo := s[5:7]
	dy := s[8:10]
	return yr >= "1970" && yr <= "2100" && mo >= "01" && mo <= "12" && dy >= "01" && dy <= "31"
}

// splitByFineDelimsPreservingUUIDs splits s on '.', '_', '-' without splitting
// on the internal hyphens of 36-char embedded UUID spans or 10-char YYYY-MM-DD
// calendar date spans.
func splitByFineDelimsPreservingUUIDs(s string) ([]string, []byte) {
	if len(s) < 10 || strings.IndexByte(s, '-') < 0 {
		return splitByDelims(s, isFineTableDelim)
	}
	var parts []string
	var delims []byte
	start := 0
	for i := 0; i < len(s); {
		if i+36 <= len(s) &&
			(i == 0 || !isHexByte(s[i-1])) &&
			(i+36 == len(s) || !isHexByte(s[i+36])) &&
			isAnyUUIDSyntax(s[i:i+36]) {
			i += 36
			continue
		}
		if i+10 <= len(s) &&
			(i == 0 || s[i-1] < '0' || s[i-1] > '9') &&
			(i+10 == len(s) || s[i+10] < '0' || s[i+10] > '9') &&
			isISODate10(s[i:i+10]) {
			i += 10
			continue
		}
		if isFineTableDelim(s[i]) {
			parts = append(parts, s[start:i])
			delims = append(delims, s[i])
			start = i + 1
		}
		i++
	}
	parts = append(parts, s[start:])
	return parts, delims
}

// backOffUUIDAffixBounds ensures prefix/suffix delimiter trims never slice
// inside any 36-char embedded UUID (e.g. same-minute UUIDv7 sharing <8hex>- or
// same-host UUIDv1/v6 sharing -<12hex> MAC node) or any 10-char YYYY-MM-DD
// calendar date (e.g. date ranges sales:2026-12-17_2026-12-24). Prefix backoff
// scans spans right-to-left and suffix backoff scans left-to-right so backing
// out of one span cannot land inside an adjacent span separated by a non-table
// delimiter.
func backOffUUIDAffixBounds(s string, prefEnd, sufStart int, isIdent bool) (int, int) {
	if len(s) < 10 || strings.IndexByte(s, '-') < 0 {
		return prefEnd, sufStart
	}
	var spans [][2]int
	for i := 0; i < len(s); {
		if i+36 <= len(s) &&
			(i == 0 || !isHexByte(s[i-1])) &&
			(i+36 == len(s) || !isHexByte(s[i+36])) &&
			isAnyUUIDSyntax(s[i:i+36]) {
			spans = append(spans, [2]int{i, i + 36})
			i += 36
			continue
		}
		if i+10 <= len(s) &&
			(i == 0 || s[i-1] < '0' || s[i-1] > '9') &&
			(i+10 == len(s) || s[i+10] < '0' || s[i+10] > '9') &&
			isISODate10(s[i:i+10]) {
			spans = append(spans, [2]int{i, i + 10})
			i += 10
			continue
		}
		i++
	}
	for k := len(spans) - 1; k >= 0; k-- {
		uStart, uEnd := spans[k][0], spans[k][1]
		if prefEnd > uStart && prefEnd < uEnd {
			newPref := 0
			for j := uStart - 1; j >= 0; j-- {
				if isTableDelim(s[j], isIdent) {
					newPref = j + 1
					break
				}
			}
			prefEnd = newPref
		}
	}
	for k := 0; k < len(spans); k++ {
		uStart, uEnd := spans[k][0], spans[k][1]
		if sufStart > uStart && sufStart < uEnd {
			newSuf := len(s)
			for j := uEnd; j < len(s); j++ {
				if isTableDelim(s[j], isIdent) {
					newSuf = j
					break
				}
			}
			sufStart = newSuf
		}
	}
	return prefEnd, sufStart
}

func trimTableDelimAffixes(a, b string, isIdent bool) (prefix, recMid, liveMid, suffix string) {
	maxPref := len(a)
	if len(b) < maxPref {
		maxPref = len(b)
	}
	prefEnd := 0
	for i := 0; i < maxPref && a[i] == b[i]; i++ {
		if i > 0 && isTableDelim(a[i], isIdent) {
			prefEnd = i + 1
		}
	}
	prefA, _ := backOffUUIDAffixBounds(a, prefEnd, len(a), isIdent)
	prefB, _ := backOffUUIDAffixBounds(b, prefEnd, len(b), isIdent)
	if prefA < prefEnd {
		prefEnd = prefA
	}
	if prefB < prefEnd {
		prefEnd = prefB
	}
	aRest, bRest := a[prefEnd:], b[prefEnd:]
	maxSuf := len(aRest)
	if len(bRest) < maxSuf {
		maxSuf = len(bRest)
	}
	sufLen := 0
	for i := 0; i < maxSuf && aRest[len(aRest)-1-i] == bRest[len(bRest)-1-i]; i++ {
		if i > 0 && isTableDelim(aRest[len(aRest)-1-i], isIdent) {
			sufLen = i + 1
		}
	}
	if sufLen > 0 {
		_, sufStartA := backOffUUIDAffixBounds(a, prefEnd, len(a)-sufLen, isIdent)
		_, sufStartB := backOffUUIDAffixBounds(b, prefEnd, len(b)-sufLen, isIdent)
		if len(a)-sufStartA < sufLen {
			sufLen = len(a) - sufStartA
		}
		if len(b)-sufStartB < sufLen {
			sufLen = len(b) - sufStartB
		}
		if sufLen > maxSuf {
			sufLen = maxSuf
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
