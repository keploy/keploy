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
	if matchRoundedTimeBucket(recName, liveName, opts) || MatchDelimitedRoundedTimeBucket(recName, liveName, opts, false) {
		return VerdictAppMinted, "rounded_time_bucket"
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
	if matchRoundedTimeBucket(recMid, liveMid, opts) {
		return VerdictAppMinted, "rounded_time_bucket"
	}

	// Case 2a: whole differing rest is one app-made token on both sides
	// (UUID, ULID, CUID, 21-char NanoID, or compact 10..19-char NanoID with
	// '_' / '-'), guarded against differing plain word edges such as
	// cart_<nanoid> vs room_<nanoid> (never applied to bare UUIDs like v6/v7).
	if (IsUUID(recMid) && IsUUID(liveMid)) || !hasDifferingLowerWordEdge(recMid, liveMid) {
		if mv, _, mr := MatchFieldValueVerdict("session_id", recMid, liveMid, opts); mv == VerdictAppMinted {
			return VerdictAppMinted, mr
		}
		if isCompactNanoIDPair(recMid, liveMid) {
			return VerdictAppMinted, "nanoid"
		}
	}

	// Case 2b (coarse): when either side has ':' or '/', split at ':' / '/'
	// first so dashed UUIDs or YYYY_MM segments stay intact inside their
	// namespace segment.
	if depth < 2 && (strings.ContainsAny(recMid, ":/") || strings.ContainsAny(liveMid, ":/")) {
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
	if matchRoundedTimeBucket(rp, lp, opts) {
		return VerdictAppMinted, "rounded_time_bucket"
	}
	if mv, _, mr := MatchFieldValueVerdict("session_id", rp, lp, opts); mv == VerdictAppMinted {
		return VerdictAppMinted, mr
	}
	if isCompactNanoIDPair(rp, lp) {
		return VerdictAppMinted, "nanoid"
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
		return VerdictDifferent, "table_name_segment_diff"
	}
	if isHexWithAlphaAndDigit(rp) && isHexWithAlphaAndDigit(lp) {
		return VerdictUnclear, "table_name_hex_part"
	}
	return VerdictDifferent, "table_name_diff"
}

// isCompactNanoIDPair recognizes shorter NanoIDs (10..19 chars of
// [A-Za-z0-9_-], e.g. nanoid(12) like "V1_tGXR8Z5jd" vs "K8PqM2W9_4kc") that
// sit below MinOpaqueTokenLen (20) by requiring all three character classes
// (upper + lower + digit), non-word-phrase shape, and pairwise independence.
func isCompactNanoIDPair(a, b string) bool {
	if !isCompactNanoID(a) || !isCompactNanoID(b) {
		return false
	}
	return tokensPairwiseIndependent(a, b)
}

func isCompactNanoID(s string) bool {
	if len(s) < 10 || len(s) >= MinOpaqueTokenLen {
		return false
	}
	if isVersionLike(s) || isWordPhrase(s) {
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
	return hasLower && hasUpper && hasDigit
}

// hasDifferingLowerWordEdge reports whether a and b both begin (or both end)
// with different plain word segments (all-lowercase len>=1 such as "a"/"b",
// "cart"/"room", "us"/"eu", TitleCase len>=3, or shared-prefix camelCase like
// "tenantA"/"tenantB") delimited by '_', '-', '.', ':', or '/'. Such pairs
// represent different named entities and must be judged part-by-part rather
// than as one whole opaque token.
func hasDifferingLowerWordEdge(a, b string) bool {
	isSep := func(c byte) bool {
		return c == '_' || c == '-' || c == '.' || c == ':' || c == '/'
	}
	firstSeg := func(s string) (string, bool) {
		for i := 0; i < len(s); i++ {
			if isSep(s[i]) {
				return s[:i], true
			}
		}
		return "", false
	}
	lastSeg := func(s string) (string, bool) {
		for i := len(s) - 1; i >= 0; i-- {
			if isSep(s[i]) {
				return s[i+1:], true
			}
		}
		return "", false
	}
	isWordEdgePair := func(x, y string) bool {
		if x == "" || y == "" || x == y {
			return false
		}
		if isPlainLowerOrTitleWord(x) && isPlainLowerOrTitleWord(y) {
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
	if fa, okA := firstSeg(a); okA {
		if fb, okB := firstSeg(b); okB && isWordEdgePair(fa, fb) {
			return true
		}
	}
	if la, okA := lastSeg(a); okA {
		if lb, okB := lastSeg(b); okB && isWordEdgePair(la, lb) {
			return true
		}
	}
	return false
}

func isPlainLowerOrTitleWord(s string) bool {
	if len(s) == 0 {
		return false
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
	if allLower || (allUpper && len(s) >= 2) {
		return true
	}
	if len(s) >= 3 && s[0] >= 'A' && s[0] <= 'Z' {
		for i := 1; i < len(s); i++ {
			if s[i] < 'a' || s[i] > 'z' {
				return false
			}
		}
		return true
	}
	return false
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
// valid rounded date/hour/minute/month/year bucket matching (RecordedAt, Now).
func MatchDelimitedRoundedTimeBucket(a, b string, opts Options, isIdent bool) bool {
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
			if matchRoundedTimeBucket(rMid, lMid, opts) {
				return true
			}
		}
	}
	return false
}

func matchRoundedTimeBucket(recMid, liveMid string, opts Options) bool {
	if recMid == "" || liveMid == "" || recMid == liveMid || len(recMid) != len(liveMid) || len(recMid) > 32 {
		return false
	}
	if opts.IndexIncomplete || opts.RecordedAt.IsZero() {
		return false
	}
	if tablePairIsKnown(opts, recMid, liveMid) {
		return false
	}
	normRec := strings.ReplaceAll(recMid, "_", "-")
	normLive := strings.ReplaceAll(liveMid, "_", "-")
	if MatchTimestamp(normRec, normLive, opts) {
		return true
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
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
	}
	for _, bl := range layouts {
		if len(recMid) != len(bl.layout) || len(liveMid) != len(bl.layout) {
			continue
		}
		if _, err := time.ParseInLocation(bl.layout, recMid, time.UTC); err != nil {
			continue
		}
		if _, err := time.ParseInLocation(bl.layout, liveMid, time.UTC); err != nil {
			continue
		}
		for _, loc := range commonTableUTCOffsets {
			rt, err1 := time.ParseInLocation(bl.layout, recMid, loc)
			lt, err2 := time.ParseInLocation(bl.layout, liveMid, loc)
			if err1 != nil || err2 != nil {
				continue
			}
			if absDur(rt.Sub(opts.RecordedAt)) <= bl.window && absDur(lt.Sub(now)) <= bl.window {
				return true
			}
		}
		return false
	}
	for _, layout := range []string{"200601", "2006_01", "2006-01"} {
		if len(recMid) != len(layout) || len(liveMid) != len(layout) {
			continue
		}
		rt, err1 := time.ParseInLocation(layout, recMid, time.UTC)
		lt, err2 := time.ParseInLocation(layout, liveMid, time.UTC)
		if err1 != nil || err2 != nil {
			continue
		}
		for _, loc := range commonTableUTCOffsets {
			recAt := opts.RecordedAt.In(loc)
			liveAt := now.In(loc)
			if rt.Year() == recAt.Year() && rt.Month() == recAt.Month() &&
				lt.Year() == liveAt.Year() && lt.Month() == liveAt.Month() {
				return true
			}
		}
		return false
	}
	if len(recMid) == 4 && len(liveMid) == 4 && isPlainASCIIDigits(recMid) && isPlainASCIIDigits(liveMid) {
		rt, err1 := time.ParseInLocation("2006", recMid, time.UTC)
		lt, err2 := time.ParseInLocation("2006", liveMid, time.UTC)
		if err1 == nil && err2 == nil {
			for _, loc := range commonTableUTCOffsets {
				if rt.Year() == opts.RecordedAt.In(loc).Year() && lt.Year() == now.In(loc).Year() {
					return true
				}
			}
		}
		return false
	}
	return false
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
	return hasAlpha && hasDigit
}

func absDur(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}
