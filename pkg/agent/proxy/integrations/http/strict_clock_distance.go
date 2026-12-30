package http

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// selectClockPreferredDynamicCandidates ranks dynamic candidates by Date Rule
// V3: prefer candidates without a clock-distance mismatch ahead of mismatched
// ones while preserving non-date equal-leaf count and recorded order across
// both equal-date and same-clock-distance fits.
func selectClockPreferredDynamicCandidates(
	appCands []dynamicMatchCandidate,
	unclearCands []dynamicMatchCandidate,
	chooseOwn func([]dynamicMatchCandidate) []dynamicMatchCandidate,
	deferExactTZFilter bool,
) (chosen []dynamicMatchCandidate, isUnclear bool) {
	filter := func(in []dynamicMatchCandidate, pred func(dynamicMatchCandidate) bool) []dynamicMatchCandidate {
		var out []dynamicMatchCandidate
		for _, c := range in {
			if pred(c) {
				out = append(out, c)
			}
		}
		return out
	}

	sortByRecordedOrder := func(in []dynamicMatchCandidate) []dynamicMatchCandidate {
		if len(in) <= 1 {
			return in
		}
		out := append([]dynamicMatchCandidate(nil), in...)
		for i := 0; i < len(out); {
			j := i + 1
			for j < len(out) && out[j].equalLeaves == out[i].equalLeaves {
				j++
			}
			if j-i > 1 {
				sub := out[i:j]
				sort.SliceStable(sub, func(a, b int) bool {
					return servedBefore(sub[a].mock, sub[b].mock)
				})
			}
			i = j
		}
		return out
	}

	if len(appCands) > 0 {
		if noMismatch := filter(appCands, func(c dynamicMatchCandidate) bool {
			return !c.hasClockMismatch
		}); len(noMismatch) > 0 {
			if !deferExactTZFilter {
				if exact := filter(noMismatch, func(c dynamicMatchCandidate) bool {
					return !c.hasTimeDiff || c.allTimeDiffsExactTZ
				}); len(exact) > 0 {
					return chooseOwn(sortByRecordedOrder(exact)), false
				}
			}
			return chooseOwn(sortByRecordedOrder(noMismatch)), false
		}
		return chooseOwn(appCands), false
	}
	if len(unclearCands) > 0 {
		if noMismatch := filter(unclearCands, func(c dynamicMatchCandidate) bool {
			return !c.hasClockMismatch
		}); len(noMismatch) > 0 {
			if !deferExactTZFilter {
				if exact := filter(noMismatch, func(c dynamicMatchCandidate) bool {
					return !c.hasTimeDiff || c.allTimeDiffsExactTZ
				}); len(exact) > 0 {
					noMismatch = exact
				}
			}
			hasClockDate := false
			for _, c := range noMismatch {
				if c.hasTimeDiff || c.equalClockDateWrongDist {
					hasClockDate = true
					break
				}
			}
			if hasClockDate {
				return chooseOwn(sortByRecordedOrder(noMismatch)), true
			}
			return chooseOwn(noMismatch), true
		}
		return chooseOwn(unclearCands), true
	}
	return nil, false
}

// prevRepeatDateConflicts reports whether prevRec and candMock were recorded
// within two minutes of each other with two distinct plain calendar dates in
// the same URL segment or query parameter (for example today vs yesterday
// recorded in the same test). A repeated write of today must never consume
// yesterday's recording even when a replay time-of-day shift crosses midnight in
// an unrelated UTC offset.
func prevRepeatDateConflicts(prevRec, candMock *models.Mock) bool {
	if prevRec == nil || candMock == nil || prevRec == candMock {
		return false
	}
	if prevRec.Spec.HTTPReq == nil || candMock.Spec.HTTPReq == nil {
		return false
	}
	t1 := recordedTimestampOf(prevRec)
	t2 := recordedTimestampOf(candMock)
	if !t1.IsZero() && !t2.IsZero() {
		d := t2.Sub(t1)
		if d < 0 {
			d = -d
		}
		if d > 2*time.Minute {
			return false
		}
	}
	p1, q1 := recordedStrictURL(prevRec)
	p2, q2 := recordedStrictURL(candMock)
	if p1 != p2 {
		s1 := strings.Split(p1, "/")
		s2 := strings.Split(p2, "/")
		if len(s1) == len(s2) {
			for i := range s1 {
				if s1[i] == s2[i] {
					continue
				}
				if isPlainDateOrYearMonthHTTP(s1[i]) && isPlainDateOrYearMonthHTTP(s2[i]) {
					return true
				}
			}
		}
	}
	for k, v1 := range q1 {
		v2 := q2[k]
		if len(v1) != 1 || len(v2) != 1 || v1[0] == v2[0] {
			continue
		}
		if isPlainDateOrYearMonthHTTP(v1[0]) && isPlainDateOrYearMonthHTTP(v2[0]) {
			return true
		}
	}
	b1 := recordedBody(prevRec.Spec.HTTPReq)
	b2 := recordedBody(candMock.Spec.HTTPReq)
	if len(b1) > 0 && len(b2) > 0 && !bytes.Equal(b1, b2) && len(b1) <= 64<<10 && len(b2) <= 64<<10 {
		if jsonBodyPlainDateConflicts(b1, b2) {
			return true
		}
	}
	return false
}

func jsonBodyPlainDateConflicts(b1, b2 []byte) bool {
	var v1, v2 any
	if json.Unmarshal(b1, &v1) != nil || json.Unmarshal(b2, &v2) != nil {
		return false
	}
	return jsonValuesPlainDateConflict(v1, v2)
}

func jsonValuesPlainDateConflict(a, b any) bool {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok {
			return false
		}
		for k, xv := range x {
			if yv, exists := y[k]; exists && jsonValuesPlainDateConflict(xv, yv) {
				return true
			}
		}
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if jsonValuesPlainDateConflict(x[i], y[i]) {
				return true
			}
		}
	case string:
		y, ok := b.(string)
		if !ok || x == y {
			return false
		}
		if isPlainDateOrYearMonthHTTP(x) && isPlainDateOrYearMonthHTTP(y) {
			return true
		}
	}
	return false
}

func urlPathHasClockDateOrTime(path string) bool {
	if path == "" || (strings.IndexByte(path, '2') < 0 && strings.IndexByte(path, '1') < 0) {
		return false
	}
	segs := strings.Split(path, "/")
	for i, seg := range segs {
		if isClockDateOrTimeToken(seg) || normalizeDatedPathSegment(seg) != "" {
			return true
		}
		if partitionedDatePathRunLen(segs, i) > 0 {
			return true
		}
		if i+2 < len(segs) && len(seg) == 4 && isAllASCIIDigits(seg) && len(segs[i+1]) <= 2 && len(segs[i+2]) <= 2 {
			if _, ok := parseDateFolderUint(seg, 4, 4, 1970, 2100); ok {
				if _, ok2 := parseDateFolderUint(segs[i+1], 1, 2, 1, 12); ok2 {
					if _, ok3 := parseDateFolderUint(segs[i+2], 1, 2, 1, 31); ok3 {
						return true
					}
				}
			}
		}
	}
	return false
}

func urlHasClockDateOrTime(input *req) bool {
	if input == nil || input.url == nil {
		return false
	}
	if urlPathHasClockDateOrTime(input.url.Path) {
		return true
	}
	if input.url.RawQuery != "" && (strings.IndexByte(input.url.RawQuery, '2') >= 0 || strings.IndexByte(input.url.RawQuery, '1') >= 0) {
		q := input.url.Query()
		if _, _, ok := extractPartitionedDateTuple(q); ok {
			return true
		}
		for _, vals := range q {
			for _, v := range vals {
				if isClockDateOrTimeToken(v) {
					return true
				}
			}
		}
	}
	return false
}

// requestHasClockDateOrTime performs a fast check for whether the live HTTP
// request carries a date or timestamp literal in its URL path, query, or small
// request body so non-date requests pay zero clock-override overhead.
func requestHasClockDateOrTime(input *req) bool {
	if input == nil {
		return false
	}
	if urlHasClockDateOrTime(input) {
		return true
	}
	if len(input.body) > 0 && len(input.body) <= 64<<10 &&
		(bytes.IndexByte(input.body, '2') >= 0 || bytes.IndexByte(input.body, '1') >= 0) {
		if bodyHasClockDateOrTimeToken(input.body, mediaTypeKey(input.header.Get("Content-Type"))) {
			return true
		}
	}
	return false
}

func parseHTTPYearMonth(s string) (year, month int, sep byte, ok bool) {
	if len(s) == 8 && (s[7] == '%' || s[7] == '*') {
		s = s[:7]
	}
	return dynamicval.ParseYearMonthToken(s)
}

func isPlainDateOrYearMonthHTTP(s string) bool {
	if _, ok := parseHTTPPlainDate(s); ok {
		return true
	}
	_, _, _, ok := parseHTTPYearMonth(s)
	return ok
}

func isNearClockYearMonth(year, month int, recAt, now time.Time, maxMonths int) bool {
	valYM := year*12 + (month - 1)
	within := func(anchor time.Time) bool {
		if anchor.IsZero() {
			return false
		}
		d := valYM - (anchor.Year()*12 + (int(anchor.Month()) - 1))
		if d < 0 {
			d = -d
		}
		return d <= maxMonths
	}
	return within(recAt) || within(now)
}

func isClockDateOrTimeToken(s string) bool {
	if len(s) < 7 || len(s) > 128 {
		return false
	}
	if len(s) <= 48 {
		if _, _, _, ok := parseHTTPYearMonth(s); ok {
			return true
		}
		if _, ok := parseHTTPPlainDate(s); ok {
			return true
		}
		if _, _, ok := dynamicval.ParseExtraDateForm(s); ok {
			return true
		}
		if isTimestampLikeString(s) {
			return true
		}
		if len(s) == 11 && (s[10] == '%' || s[10] == '*') {
			if _, ok := parseHTTPPlainDate(s[:10]); ok {
				return true
			}
		}
	}
	if _, _, _, ok := parseDelimitedEmbeddedDateKey(s); ok {
		return true
	}
	if _, _, _, ok := parseDelimitedEmbeddedTimestampKey(s); ok {
		return true
	}
	return false
}

// isPureWholeClockDateOrTimeToken reports whether s is a standalone non-numeric
// calendar date or timestamp token with no surrounding non-date text (excluding
// all-digit bare numbers, which must go through DatedTextStaticSkeleton's 48h
// reference check, and excluding colon-delimited composite keys).
func isPureWholeClockDateOrTimeToken(s string) bool {
	if len(s) < 7 || len(s) > 48 || isAllASCIIDigits(s) {
		return false
	}
	if _, _, _, ok := parseHTTPYearMonth(s); ok {
		return true
	}
	if _, ok := parseHTTPPlainDate(s); ok {
		return true
	}
	if _, _, ok := dynamicval.ParseExtraDateForm(s); ok {
		return true
	}
	if isTimestampLikeString(s) {
		return true
	}
	if len(s) == 11 && (s[10] == '%' || s[10] == '*') {
		if _, ok := parseHTTPPlainDate(s[:10]); ok {
			return true
		}
	}
	return false
}

// isClockDateOrTimePair reports whether recVal (evaluated against recAt) and
// liveVal (evaluated against liveNow) both carry date/time tokens whose
// non-date text and non-date digits are identical once ONLY parsed date/time
// tokens are cut out via dynamicval.SameDatedTextNonDateParts. Bare 8-, 10-,
// and 13-digit numeric tokens are cut ONLY within 48h of their own reference
// clock (recAt for recorded, liveNow for live).
// isNearUnixMinutesPair reports whether recVal (at recAt) and liveVal (at
// liveNow) share an equal prefix+delimiter followed by an 8-digit Unix
// minutes epoch within 48h of their respective reference clocks (e.g.
// Kubernetes CronJob names like "nightly-backup-29973240").
func isNearUnixMinutesPair(recVal string, recAt time.Time, liveVal string, liveNow time.Time) bool {
	if recAt.IsZero() || liveNow.IsZero() {
		return false
	}
	parseMin := func(s string, ref time.Time) (string, byte, bool) {
		sep := strings.LastIndexAny(s, "-_:")
		if sep <= 0 || sep >= len(s)-1 {
			return "", 0, false
		}
		suf := s[sep+1:]
		if len(suf) != 8 || !isAllASCIIDigits(suf) {
			return "", 0, false
		}
		mins, err := strconv.ParseInt(suf, 10, 64)
		if err != nil {
			return "", 0, false
		}
		t := time.Unix(mins*60, 0).UTC()
		if t.Before(ref.Add(-48*time.Hour)) || t.After(ref.Add(48*time.Hour)) {
			return "", 0, false
		}
		return s[:sep], s[sep], true
	}
	preR, sepR, okR := parseMin(recVal, recAt)
	preL, sepL, okL := parseMin(liveVal, liveNow)
	return okR && okL && preR == preL && sepR == sepL
}

func isClockDateOrTimePair(recVal string, recAt time.Time, liveVal string, liveNow time.Time) bool {
	if len(recVal) < 7 && len(liveVal) < 7 {
		return false
	}
	if isNearUnixMinutesPair(recVal, recAt, liveVal, liveNow) {
		return true
	}
	sa, hasA := dynamicval.DatedTextStaticSkeleton(recVal, recAt)
	sb, hasB := dynamicval.DatedTextStaticSkeleton(liveVal, liveNow)
	if hasA || hasB {
		if hasA && hasB && sa == sb {
			return true
		}
		if hasA && hasB && isPureFractionalEpochValue(recVal, sa) && isPureFractionalEpochValue(liveVal, sb) {
			return true
		}
		return false
	}
	return isPureWholeClockDateOrTimeToken(recVal) && isPureWholeClockDateOrTimeToken(liveVal)
}

// isPureFractionalEpochSkeleton reports whether skel is solely a parsed epoch
// placeholder followed by fractional digits (e.g. "\x00123" or "\x00.123" from
// "1798394564.123", since DatedTextStaticSkeleton strips the adjacent dot).
func isPureFractionalEpochSkeleton(skel string) bool {
	if len(skel) < 2 || skel[0] != 0 {
		return false
	}
	rest := skel[1:]
	if len(rest) > 0 && rest[0] == '.' {
		rest = rest[1:]
	}
	return len(rest) > 0 && isAllASCIIDigits(rest)
}

// isPureFractionalEpochValue reports whether val is a bare 10-digit Unix epoch
// with a dot-separated fractional part (e.g. "1798394564.123") whose skeleton
// is a pure fractional epoch placeholder.
func isPureFractionalEpochValue(val, skel string) bool {
	if !isPureFractionalEpochSkeleton(skel) {
		return false
	}
	s := strings.TrimSpace(val)
	dot := strings.IndexByte(s, '.')
	return dot == 10 && dot+1 < len(s) && isAllASCIIDigits(s[:dot]) && isAllASCIIDigits(s[dot+1:])
}

// isMovedFractionalEpochPair reports whether recVal (at recAt) and liveVal (at
// liveNow) are bare 10-digit fractional Unix seconds (e.g. "1798394564.123")
// standing at the same clock distance (within 5 minutes) from their respective
// clocks.
func isMovedFractionalEpochPair(recVal string, recAt time.Time, liveVal string, liveNow time.Time) bool {
	if recAt.IsZero() || liveNow.IsZero() {
		return false
	}
	sa, okA := dynamicval.DatedTextStaticSkeleton(recVal, recAt)
	if !okA || !isPureFractionalEpochValue(recVal, sa) {
		return false
	}
	sb, okB := dynamicval.DatedTextStaticSkeleton(liveVal, liveNow)
	if !okB || !isPureFractionalEpochValue(liveVal, sb) {
		return false
	}
	rSec, errR := strconv.ParseInt(strings.TrimSpace(recVal)[:10], 10, 64)
	lSec, errL := strconv.ParseInt(strings.TrimSpace(liveVal)[:10], 10, 64)
	if errR != nil || errL != nil {
		return false
	}
	recDelta := time.Unix(rSec, 0).UTC().Sub(recAt)
	liveDelta := time.Unix(lSec, 0).UTC().Sub(liveNow)
	diff := recDelta - liveDelta
	if diff < 0 {
		diff = -diff
	}
	return diff <= 5*time.Minute
}

// isDatedTextAllowedPair reports whether recVal (at recAt) and liveVal (at
// liveNow) are dated text values accepted (VerdictAppMinted or VerdictUnclear)
// by dynamicval.MatchDatedTextVerdict.
func isDatedTextAllowedPair(recVal string, recAt time.Time, liveVal string, liveNow time.Time) bool {
	if recVal == liveVal {
		return false
	}
	v, isDated, _ := dynamicval.MatchDatedTextVerdict(recVal, liveVal, dynamicval.Options{
		RecordedAt: recAt,
		Now:        liveNow,
	})
	return isDated && v != dynamicval.VerdictDifferent
}

// hasDatedTextNonDateMismatch delegates dated-text evaluation to
// dynamicval.MatchDatedTextVerdict, returning true only when both sides carry
// parsed date/time tokens and the shared judge returns VerdictDifferent.
func hasDatedTextNonDateMismatch(recVal string, recAt time.Time, liveVal string, liveNow time.Time) bool {
	if recVal == liveVal {
		return false
	}
	v, isDated, _ := dynamicval.MatchDatedTextVerdict(recVal, liveVal, dynamicval.Options{
		RecordedAt: recAt,
		Now:        liveNow,
	})
	return isDated && v == dynamicval.VerdictDifferent
}

// hasDatedTextDiffsList reports whether any value diff in diffs on path,
// query, or body is rejected (VerdictDifferent) by
// dynamicval.MatchDatedTextVerdict.
func hasDatedTextDiffsList(
	input *req,
	m *models.Mock,
	diffs []strictField,
	recAt, liveNow time.Time,
) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil || len(diffs) == 0 {
		return false
	}
	for _, d := range diffs {
		if d.diff.Kind != models.DiffKindValueChanged {
			continue
		}
		p := strings.ToLower(strings.TrimSpace(d.diff.Path))
		if p == "path" || strings.HasPrefix(p, "path.") || strings.HasPrefix(p, "url.path") {
			if input.url == nil {
				continue
			}
			recPath, ok := recordedURLPath(m.Spec.HTTPReq.URL)
			if !ok {
				continue
			}
			rSegs := strings.Split(strings.Trim(recPath, "/"), "/")
			lSegs := strings.Split(strings.Trim(input.url.Path, "/"), "/")
			if len(rSegs) != len(lSegs) {
				continue
			}
			for i := range rSegs {
				if rSegs[i] == lSegs[i] {
					continue
				}
				if hasDatedTextNonDateMismatch(rSegs[i], recAt, lSegs[i], liveNow) {
					return true
				}
			}
			continue
		}
		if strings.HasPrefix(p, "query.") || p == "body" || strings.HasPrefix(p, "body.") {
			recVal := unquoteStrictDiffVal(d.diff.Expected)
			liveVal := unquoteStrictDiffVal(d.diff.Actual)
			if hasDatedTextNonDateMismatch(recVal, recAt, liveVal, liveNow) {
				return true
			}
		}
	}
	return false
}

// hasDatedTextDiffMismatch reports whether any unmasked path, query, or body
// value diff between input and m is rejected (VerdictDifferent) by
// dynamicval.MatchDatedTextVerdict while honoring marked noise fields.
func hasDatedTextDiffMismatch(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	live destination,
	m *models.Mock,
	n strictNoise,
) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	hasDateHint := bytes.IndexByte(input.body, '1') >= 0 ||
		bytes.IndexByte(input.body, '2') >= 0 ||
		bytes.IndexByte(input.body, ':') >= 0
	if !hasDateHint && input.url != nil {
		hasDateHint = strings.IndexByte(input.url.Path, '1') >= 0 ||
			strings.IndexByte(input.url.Path, '2') >= 0 ||
			strings.IndexByte(input.url.Path, ':') >= 0 ||
			strings.IndexByte(input.url.RawQuery, '1') >= 0 ||
			strings.IndexByte(input.url.RawQuery, '2') >= 0 ||
			strings.IndexByte(input.url.RawQuery, ':') >= 0
	}
	if !hasDateHint {
		return false
	}
	diffs := strictDiff(ctx, input, live, m, n)
	return hasDatedTextDiffsList(input, m, diffs, recordedTimestampOf(m), integrations.AppClockNow(mockDb, time.Now()))
}

// isOutsidePlainNumberedID reports whether s has the form "<label><sep><digits>"
// where <digits> is an 8-, 10-, or 13-digit bare number (such as
// "tenant-1712345678", "account_20231105", or "ord-1712345678123"). When its
// digits are NOT within 48h of its reference clock (so isClockDateOrTimePair
// returned false), such an identifier must stay a plain numbered ID outside
// tests rather than being collapsed as an opaque random "token".
func isOutsidePlainNumberedID(s string) bool {
	if len(s) < 10 {
		return false
	}
	sep := strings.LastIndexAny(s, "-_:")
	if sep <= 0 || sep >= len(s)-1 {
		return false
	}
	suffix := s[sep+1:]
	if (len(suffix) != 8 && len(suffix) != 10 && len(suffix) != 13) || !isAllASCIIDigits(suffix) {
		return false
	}
	if cls := queryValueTypeClass(s); cls == "uuid" || cls == "hex" {
		return false
	}
	prefix := s[:sep]
	if isUUID36(prefix) {
		return false
	}
	hasAlpha := false
	for i := 0; i < len(prefix); i++ {
		c := prefix[i]
		switch {
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
			hasAlpha = true
		case (c >= '0' && c <= '9') || c == '-' || c == '_' || c == ':':
		default:
			return false
		}
	}
	return hasAlpha
}

// isNearClockDateOrInstant reports whether val represents a calendar date or
// timestamp within maxDist of either recAt or now. Fixed dates more than 31
// days away from both clocks (such as 2027-02-01..07 recorded in Dec 2026)
// return false so they earn no clock-distance credit over an unused exact
// recording.
func isNearClockDateOrInstant(val string, recAt, now time.Time, maxDist time.Duration) bool {
	if val == "" || maxDist <= 0 {
		return true
	}
	if _, dateISO, _, ok := parseDelimitedEmbeddedDateKey(val); ok {
		val = dateISO
	} else if _, tsVal, _, ok := parseDelimitedEmbeddedTimestampKey(val); ok {
		val = tsVal
	}
	if y, mo, _, ok := parseHTTPYearMonth(val); ok {
		maxMonths := int(maxDist/(28*24*time.Hour)) + 1
		if maxMonths < 2 {
			maxMonths = 2
		}
		return isNearClockYearMonth(y, mo, recAt, now, maxMonths)
	}
	var t time.Time
	switch {
	case func() bool {
		var ok bool
		t, ok = parseHTTPInstant(val)
		return ok
	}():
	case func() bool {
		var ok bool
		t, _, ok = parseHTTPEpochPair(val, val)
		return ok
	}():
	case func() bool {
		var ok bool
		t, ok = parseHTTPPlainDate(val)
		return ok
	}():
	case func() bool {
		var ok bool
		t, _, ok = dynamicval.ParseExtraDateForm(val)
		return ok
	}():
	default:
		return true
	}
	within := func(anchor time.Time) bool {
		if anchor.IsZero() {
			return false
		}
		d := t.Sub(anchor)
		if d < 0 {
			d = -d
		}
		return d <= maxDist
	}
	return within(recAt) || within(now)
}

func daysInMonthHTTP(year, month int) int {
	return time.Date(year, time.Month(month)+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// sameBucketStepDistanceHTTP reports whether recVal and liveVal are distinct
// rounded sub-day bucket timestamps (on 60, 30, 15, 10, 5, or 1 minute
// boundaries) standing at the exact same whole-step offset relative to recAt
// and now. UTC matches return exactUTC=true so direct UTC bucket steps always
// beat fractional-offset timezone promotions (such as +05:30).
func sameBucketStepDistanceHTTP(recVal, liveVal string, recAt, now time.Time) (same bool, exactUTC bool) {
	if recVal == liveVal || recAt.IsZero() || now.IsZero() {
		return false, false
	}
	shift := now.Sub(recAt)
	if shift < 0 {
		shift = -shift
	}
	if shift == 0 {
		return false, false
	}
	rt, okR := parseHTTPInstant(recVal)
	lt, okL := parseHTTPInstant(liveVal)
	if !okR || !okL {
		var okE bool
		rt, lt, okE = parseHTTPEpochPair(recVal, liveVal)
		if !okE {
			return false, false
		}
	}
	if isHTTPMidnight(rt) && isHTTPMidnight(lt) {
		return false, false
	}
	// Only near-clock bucket timestamps (within 48h of their own clock).
	if d := rt.Sub(recAt); d < -48*time.Hour || d > 48*time.Hour {
		return false, false
	}
	if d := lt.Sub(now); d < -48*time.Hour || d > 48*time.Hour {
		return false, false
	}
	if rt.Second() != 0 || rt.Nanosecond() != 0 || lt.Second() != 0 || lt.Nanosecond() != 0 {
		return false, false
	}
	rUnix := rt.UTC().Unix()
	lUnix := lt.UTC().Unix()
	rClk := recAt.UTC().Unix()
	lClk := now.UTC().Unix()

	checkAtOffset := func(offSec int64) bool {
		rLoc := rUnix + offSec
		lLoc := lUnix + offSec
		rNowLoc := rClk + offSec
		lNowLoc := lClk + offSec
		for _, stepMin := range []int64{60, 30, 15, 10, 5, 1} {
			stepSec := stepMin * 60
			if rLoc%stepSec != 0 || lLoc%stepSec != 0 {
				continue
			}
			rNowStep := floorDiv64HTTP(rNowLoc, stepSec)
			lNowStep := floorDiv64HTTP(lNowLoc, stepSec)
			if rNowStep == lNowStep {
				continue
			}
			rStep := floorDiv64HTTP(rLoc, stepSec) - rNowStep
			lStep := floorDiv64HTTP(lLoc, stepSec) - lNowStep
			if rStep == lStep && rStep >= -48 && rStep <= 2 {
				return true
			}
		}
		return false
	}

	if checkAtOffset(0) {
		return true, true
	}
	// If both timestamps carry the same explicit numeric zone offset, test it as exact.
	_, rOff := rt.Zone()
	_, lOff := lt.Zone()
	if rOff != 0 && rOff == lOff && checkAtOffset(int64(rOff)) {
		return true, true
	}
	// Fractional-offset fallback (e.g. +05:30 IST hourly buckets) with lower priority.
	for _, offMin := range []int64{330, 345, -210, 570, 630, 210, 270, 390} {
		if checkAtOffset(offMin * 60) {
			return true, false
		}
	}
	return false, false
}

// hasEqualNearClockDateAtWrongDistance reports whether input and m share a
// raw-equal near-clock (<=31d) date or sub-day timestamp that was NOT in the
// candidate's diffs, is NOT known from the inbound request or earlier answers,
// and stands at a different distance from recAt than from now. When another
// candidate matches at the exact moved clock/period/bucket distance, that
// candidate wins ahead of m (curing months/monthsi/weeks/buckets with a new ID
// while leaving far fixed dates >31d such as nightsfixpar untouched).
func hasEqualNearClockDateAtWrongDistance(
	input *req,
	m *models.Mock,
	recAt, now time.Time,
	baseOpts dynamicval.Options,
	inboundIdx *dynamicval.KnownSet,
) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil || recAt.IsZero() || now.IsZero() {
		return false
	}
	shift := now.Sub(recAt)
	if shift < 0 {
		shift = -shift
	}
	if shift < time.Minute {
		return false
	}
	const maxNearClockDist = 31 * 24 * time.Hour
	checkEqualVal := func(v string) bool {
		if !isClockDateOrTimeToken(v) {
			return false
		}
		if isKnownDateOrTimeForHTTP(v, baseOpts, inboundIdx) {
			return false
		}
		if !isNearClockDateOrInstant(v, recAt, now, maxNearClockDist) {
			return false
		}
		return !equalValueAtSameClockDistance(v, recAt, now)
	}

	recPath, recQuery := recordedStrictURL(m)
	if input.url != nil {
		if input.url.Path != "" && recPath != "" && urlPathHasClockDateOrTime(input.url.Path) {
			lSegs := strings.Split(input.url.Path, "/")
			rSegs := strings.Split(recPath, "/")
			if len(lSegs) == len(rSegs) {
				for i := 0; i < len(lSegs); i++ {
					if runLen := partitionedDatePathRunLen(lSegs, i); runLen > 0 && partitionedDatePathRunLen(rSegs, i) == runLen {
						sameRun := true
						for j := 0; j < runLen; j++ {
							if lSegs[i+j] != rSegs[i+j] {
								sameRun = false
								break
							}
						}
						if sameRun {
							joined := strings.Join(lSegs[i:i+runLen], "/")
							if runLen == 2 {
								if y, mo, okYM := parsePartitionedYearMonthPair(lSegs, i); okYM {
									joined = fmt.Sprintf("%04d-%02d", y, mo)
								}
							}
							if checkEqualVal(joined) {
								return true
							}
						}
						i += runLen - 1
						continue
					}
					if lSegs[i] == rSegs[i] && checkEqualVal(lSegs[i]) {
						return true
					}
				}
			}
		}
		if input.url.RawQuery != "" && len(recQuery) > 0 {
			liveQuery := input.url.Query()
			if lPart, lKeys, lOK := extractPartitionedDateTuple(liveQuery); lOK {
				if rPart, rKeys, rOK := extractPartitionedDateTuple(recQuery); rOK && sameStringBoolSet(lKeys, rKeys) && lPart == rPart && checkEqualVal(lPart) {
					return true
				}
			}
			for k, lvs := range liveQuery {
				rvs := recQuery[k]
				if len(lvs) != 1 || len(rvs) != 1 || lvs[0] != rvs[0] {
					continue
				}
				if checkEqualVal(lvs[0]) {
					return true
				}
			}
		}
	}
	if len(input.body) > 0 && len(input.body) <= 64<<10 && m.Spec.HTTPReq.Body != "" {
		mt := mediaTypeKey(input.header.Get("Content-Type"))
		if mt == "application/x-www-form-urlencoded" {
			lv, lerr := url.ParseQuery(string(input.body))
			rv, rerr := url.ParseQuery(m.Spec.HTTPReq.Body)
			if lerr == nil && rerr == nil {
				if lPart, lKeys, lOK := extractPartitionedDateTuple(lv); lOK {
					if rPart, rKeys, rOK := extractPartitionedDateTuple(rv); rOK && sameStringBoolSet(lKeys, rKeys) && lPart == rPart && checkEqualVal(lPart) {
						return true
					}
				}
				for k, lvs := range lv {
					rvs := rv[k]
					if len(lvs) != 1 || len(rvs) != 1 || lvs[0] != rvs[0] {
						continue
					}
					if checkEqualVal(lvs[0]) {
						return true
					}
				}
			}
		} else if bodyHasClockDateOrTimeToken(input.body, mt) {
			if ldoc, lok := decodeJSONDoc(input.body); lok {
				if rdoc, rok := decodeJSONDoc([]byte(m.Spec.HTTPReq.Body)); rok {
					if jsonHasEqualNearClockDate(ldoc, rdoc, 0, checkEqualVal) {
						return true
					}
				}
			}
		}
	}
	return false
}

func jsonHasEqualNearClockDate(live, rec any, depth int, checkEqualVal func(string) bool) bool {
	if depth > 16 {
		return false
	}
	switch lv := live.(type) {
	case map[string]any:
		rv, ok := rec.(map[string]any)
		if !ok {
			return false
		}
		for k, lChild := range lv {
			if rChild, exists := rv[k]; exists && jsonHasEqualNearClockDate(lChild, rChild, depth+1, checkEqualVal) {
				return true
			}
		}
	case []any:
		rv, ok := rec.([]any)
		if !ok || len(lv) != len(rv) {
			return false
		}
		for i := range lv {
			if jsonHasEqualNearClockDate(lv[i], rv[i], depth+1, checkEqualVal) {
				return true
			}
		}
	case string:
		if rs, ok := rec.(string); ok && lv == rs {
			return checkEqualVal(lv)
		}
	}
	return false
}

func parsePeriodBoundaryDateHTTP(raw string) (year int, month time.Month, day int, todKey string, ok bool) {
	if _, dateISO, _, okEmb := parseDelimitedEmbeddedDateKey(raw); okEmb {
		raw = dateISO
	}
	if len(raw) < 10 || len(raw) > 40 {
		return 0, 0, 0, "", false
	}
	if len(raw) == 10 && raw[4] == '-' && raw[7] == '-' {
		t, err := time.Parse("2006-01-02", raw)
		if err != nil {
			return 0, 0, 0, "", false
		}
		return t.Year(), t.Month(), t.Day(), "date", true
	}
	if t, okT := parseHTTPInstant(raw); okT {
		u := t.UTC()
		h, m, s := u.Clock()
		ns := u.Nanosecond()
		if h == 0 && m == 0 && s == 0 && ns == 0 {
			return u.Year(), u.Month(), u.Day(), "bod", true
		}
		if h == 23 && m == 59 && s == 59 && (ns == 0 || ns == 999_000_000 || ns == 999_999_000 || ns == 999_999_999) {
			return u.Year(), u.Month(), u.Day(), "eod", true
		}
	}
	return 0, 0, 0, "", false
}

func floorDiv64HTTP(a, b int64) int64 {
	q := a / b
	if a%b != 0 && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

// isSamePeriodStartDateHTTP reports whether recVal and liveVal are distinct
// calendar or billing week/month start or end dates (or start/end-of-day
// timestamps) standing at the exact same whole-week or whole-month offset
// relative to recAt and now in a single common timezone.
func isSamePeriodStartDateHTTP(recVal, liveVal string, recAt, now time.Time) bool {
	matched, _ := isSamePeriodStartDateHTTPInZones(recVal, liveVal, recAt, now)
	return matched
}

// isSamePeriodStartDateHTTPInZones reports whether recVal and liveVal match
// a whole-week or whole-month period boundary shift, and whether the match
// holds in UTC or the clock's own location (exactTZ=true) vs only in another
// timezone offset from the standard offset list (exactTZ=false).
func isSamePeriodStartDateHTTPInZones(recVal, liveVal string, recAt, now time.Time) (matched, exactTZ bool) {
	if recVal == liveVal || recAt.IsZero() || now.IsZero() {
		return false, false
	}
	rY, rMo, rD, rKind, okR := parsePeriodBoundaryDateHTTP(recVal)
	if !okR {
		return false, false
	}
	lY, lMo, lD, lKind, okL := parsePeriodBoundaryDateHTTP(liveVal)
	if !okL || rKind != lKind || (rY == lY && rMo == lMo && rD == lD) {
		return false, false
	}
	rDate := time.Date(rY, rMo, rD, 0, 0, 0, 0, time.UTC)
	lDate := time.Date(lY, lMo, lD, 0, 0, 0, 0, time.UTC)
	rClk := recAt.UTC().Unix()
	lClk := now.UTC().Unix()
	rWD := rDate.Weekday()
	stdWeekBoundary := rWD == time.Monday || rWD == time.Sunday || rWD == time.Saturday
	sameWeekBoundary := rWD == lDate.Weekday() &&
		int64(lDate.Sub(rDate)/(24*time.Hour))%7 == 0
	sameMonthStart := rD == lD && rD >= 1 && rD <= 28
	sameMonthEnd := rD == daysInMonthHTTP(rY, int(rMo)) && lD == daysInMonthHTTP(lY, int(lMo))
	if !sameWeekBoundary && !sameMonthStart && !sameMonthEnd {
		return false, false
	}
	rDayNum := floorDiv64HTTP(rDate.Unix(), 86400)
	lDayNum := floorDiv64HTTP(lDate.Unix(), 86400)
	checkOffset := func(offSec int64) bool {
		rNowDay := floorDiv64HTTP(rClk+offSec, 86400)
		lNowDay := floorDiv64HTTP(lClk+offSec, 86400)
		if sameWeekBoundary && (stdWeekBoundary || (offSec == 0 && recAt.Sub(now).Abs() >= 48*time.Hour)) {
			startShift := int64((4 - int(rWD) + 7) % 7)
			shifts := [2]int64{startShift}
			nShifts := 1
			if rWD == time.Saturday || rWD == time.Sunday {
				endShift := int64((4 - int((rWD+1)%7) + 7) % 7)
				if endShift != startShift {
					shifts[1] = endShift
					nShifts = 2
				}
			}
			for s := 0; s < nShifts; s++ {
				wShift := shifts[s]
				rNowW := floorDiv64HTTP(rNowDay+wShift, 7)
				lNowW := floorDiv64HTTP(lNowDay+wShift, 7)
				if rNowW != lNowW {
					rW := floorDiv64HTTP(rDayNum+wShift, 7) - rNowW
					lW := floorDiv64HTTP(lDayNum+wShift, 7) - lNowW
					if rW == lW && rW >= -16 && rW <= 1 {
						return true
					}
				}
			}
		}
		if sameMonthStart {
			rNowT := time.Unix(rClk+offSec, 0).UTC()
			lNowT := time.Unix(lClk+offSec, 0).UTC()
			anchor := rD
			rNowM := rNowT.Year()*12 + int(rNowT.Month()) - 1
			if rNowT.Day() < anchor {
				rNowM--
			}
			lNowM := lNowT.Year()*12 + int(lNowT.Month()) - 1
			if lNowT.Day() < anchor {
				lNowM--
			}
			if rNowM != lNowM {
				rM := rY*12 + int(rMo) - 1 - rNowM
				lM := lY*12 + int(lMo) - 1 - lNowM
				if rM == lM && rM >= -24 && rM <= 1 {
					return true
				}
			}
		}
		if sameMonthEnd {
			rNowT := time.Unix(rClk+offSec, 0).UTC()
			lNowT := time.Unix(lClk+offSec, 0).UTC()
			rNowM := rNowT.Year()*12 + int(rNowT.Month())
			lNowM := lNowT.Year()*12 + int(lNowT.Month())
			if rNowM != lNowM {
				rM := rY*12 + int(rMo) - rNowM
				lM := lY*12 + int(lMo) - lNowM
				if rM == lM && rM >= -24 && rM <= 1 {
					return true
				}
			}
		}
		return false
	}
	if checkOffset(0) {
		return true, true
	}
	for _, loc := range []*time.Location{time.Local, recAt.Location(), now.Location()} {
		if loc == nil || loc == time.UTC {
			continue
		}
		_, offR := recAt.In(loc).Zone()
		_, offL := now.In(loc).Zone()
		if offR == offL && offR != 0 && checkOffset(int64(offR)) {
			return true, true
		}
	}
	for offMin := int64(-12 * 60); offMin <= 14*60; offMin += 30 {
		if offMin == 0 {
			continue
		}
		if checkOffset(offMin * 60) {
			return true, false
		}
	}
	return false, false
}

func allTimePairsNearClock(cand dynamicMatchCandidate, recAt, now time.Time, maxDist time.Duration) bool {
	if len(cand.timePairs) == 0 {
		return false
	}
	for _, tp := range cand.timePairs {
		if !isNearClockDateOrInstant(tp[0], recAt, now, maxDist) || !isNearClockDateOrInstant(tp[1], recAt, now, maxDist) {
			return false
		}
	}
	return true
}

func bodyHasClockDateOrTimeToken(body []byte, mt string) bool {
	if mt == "application/x-www-form-urlencoded" {
		if vals, err := url.ParseQuery(string(body)); err == nil {
			if _, _, ok := extractPartitionedDateTuple(vals); ok {
				return true
			}
			for _, vs := range vals {
				for _, v := range vs {
					if isClockDateOrTimeToken(v) {
						return true
					}
				}
			}
		}
		return false
	}
	// Quick scan for quoted date/timestamp tokens or 10/13/16/19-digit epochs in JSON/text.
	for i := 0; i < len(body); i++ {
		if body[i] == '"' {
			start := i + 1
			end := start
			for end < len(body) && end-start <= 128 && body[end] != '"' && body[end] != '\\' {
				end++
			}
			if end < len(body) && body[end] == '"' && end-start >= 7 {
				if isClockDateOrTimeToken(string(body[start:end])) {
					return true
				}
			}
			i = end
			continue
		}
		if body[i] == '1' || body[i] == '2' {
			if i > 0 && ((body[i-1] >= '0' && body[i-1] <= '9') || body[i-1] == '.') {
				continue
			}
			end := i + 1
			for end < len(body) && body[end] >= '0' && body[end] <= '9' && end-i <= 20 {
				end++
			}
			n := end - i
			if n == 10 || n == 13 || n == 16 || n == 19 {
				if isTimestampLikeString(string(body[i:end])) {
					return true
				}
			}
			i = end - 1
		}
	}
	return false
}

func clockOrZoneMoved(recAt, now time.Time) bool {
	if recAt.IsZero() {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	shift := now.Sub(recAt)
	if shift < 0 {
		shift = -shift
	}
	if shift >= time.Minute {
		return true
	}
	_, recOff := recAt.Zone()
	_, nowOff := now.Zone()
	return recOff != nowOff
}

func isNearClockCrossZoneValue(val string, recAt, now time.Time, maxDist time.Duration) bool {
	if y, mo, _, ok := parseHTTPYearMonth(val); ok {
		maxMonths := int(maxDist/(28*24*time.Hour)) + 1
		if maxMonths < 2 {
			maxMonths = 2
		}
		return isNearClockYearMonth(y, mo, recAt, now, maxMonths)
	}
	if _, ok := parseHTTPPlainDate(val); ok {
		return isNearClockDateOrInstant(val, recAt, now, maxDist)
	}
	if _, _, ok := dynamicval.ParseExtraDateForm(val); ok {
		return isNearClockDateOrInstant(val, recAt, now, maxDist)
	}
	if _, iso, _, ok := parseDelimitedEmbeddedDateKey(val); ok {
		return isNearClockDateOrInstant(iso, recAt, now, maxDist)
	}
	if _, ok := parseHTTPInstant(val); ok {
		return isNearClockDateOrInstant(val, recAt, now, maxDist)
	}
	// Hourly path folders (YYYY/MM/DD/HH) carry a 10-byte calendar date prefix.
	if len(val) == 13 && val[4] == '/' && val[7] == '/' && val[10] == '/' {
		iso := val[0:4] + "-" + val[5:7] + "-" + val[8:10]
		if _, ok := parseHTTPPlainDate(iso); ok {
			return isNearClockDateOrInstant(iso, recAt, now, maxDist)
		}
	}
	return true
}

func sameClockDistanceAcrossZonesHTTP(recVal string, recAt time.Time, liveVal string, now time.Time) bool {
	if recVal == "" || liveVal == "" || recVal == liveVal || recAt.IsZero() {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	const maxNearClockDateDist = 31 * 24 * time.Hour
	if !isNearClockCrossZoneValue(recVal, recAt, now, maxNearClockDateDist) ||
		!isNearClockCrossZoneValue(liveVal, recAt, now, maxNearClockDateDist) {
		return false
	}
	return dynamicval.SameClockDistanceAcrossZones(recVal, recAt, liveVal, now)
}

func liveClockTokenKnownFromOutside(liveVal string, opts dynamicval.Options) bool {
	if liveVal == "" {
		return false
	}
	if dynamicval.HasInboundLiveDate(liveVal, opts) {
		return true
	}
	if opts.IsKnownValue == nil {
		return false
	}
	if opts.IsKnownValue(liveVal) {
		return true
	}
	if y, mo, _, ok := parseHTTPYearMonth(liveVal); ok {
		iso := formatYearMonthISO(y, mo)
		compact := formatYearMonthCompact(y, mo)
		if opts.IsKnownValue(iso) || opts.IsKnownValue(compact) {
			return true
		}
	}
	if _, lISO, _, ok := parseDelimitedEmbeddedDateKey(liveVal); ok && lISO != "" && opts.IsKnownValue(lISO) {
		return true
	}
	return false
}

func formatYearMonthISO(y, mo int) string {
	return time.Date(y, time.Month(mo), 1, 0, 0, 0, 0, time.UTC).Format("2006-01")
}

func formatYearMonthCompact(y, mo int) string {
	return time.Date(y, time.Month(mo), 1, 0, 0, 0, 0, time.UTC).Format("200601")
}

func clockMovedFromFits(fits []*models.Mock, mockDb integrations.MockMemDb) bool {
	if len(fits) == 0 || fits[0] == nil {
		return false
	}
	recAt := recordedTimestampOf(fits[0])
	if recAt.IsZero() {
		return false
	}
	now := integrations.AppClockNow(mockDb, time.Now())
	return clockOrZoneMoved(recAt, now)
}

// requestHasNearNowClockToken reports whether a request carrying a date/time
// token has at least one token within 31 days of the replay clock now (or
// cannot be quickly proved far-past), so far-past fixed timestamps (e.g.
// multi-year-old fixtures) keep their keyed fast path.
func requestHasNearNowClockToken(input *req, mockDb integrations.MockMemDb) bool {
	if input == nil {
		return false
	}
	now := integrations.AppClockNow(mockDb, time.Now())
	const maxNear = 31 * 24 * time.Hour
	checkToken := func(tok string) bool {
		if !isClockDateOrTimeToken(tok) {
			return false
		}
		if t, ok := parseHTTPInstant(tok); ok {
			d := now.Sub(t)
			if d < 0 {
				d = -d
			}
			return d <= maxNear
		}
		if t, _, ok := parseHTTPEpochPair(tok, tok); ok {
			d := now.Sub(t)
			if d < 0 {
				d = -d
			}
			return d <= maxNear
		}
		if y, mo, _, ok := parseHTTPYearMonth(tok); ok {
			return isNearClockYearMonth(y, mo, time.Time{}, now, 2)
		}
		if t, ok := parseHTTPPlainDate(tok); ok {
			d := now.Sub(t)
			if d < 0 {
				d = -d
			}
			return d <= maxNear
		}
		return true
	}
	if input.url != nil {
		segs := strings.Split(strings.Trim(input.url.Path, "/"), "/")
		for _, seg := range segs {
			if checkToken(seg) {
				return true
			}
		}
		for i := 0; i+2 < len(segs); i++ {
			if len(segs[i]) == 4 && len(segs[i+1]) >= 1 && len(segs[i+1]) <= 2 && len(segs[i+2]) >= 1 && len(segs[i+2]) <= 2 {
				if checkToken(segs[i] + "-" + segs[i+1] + "-" + segs[i+2]) {
					return true
				}
			}
		}
		if input.url.RawQuery != "" {
			for _, vals := range input.url.Query() {
				for _, v := range vals {
					if checkToken(v) {
						return true
					}
				}
			}
		}
	}
	if len(input.body) > 0 && len(input.body) <= 64<<10 &&
		(bytes.IndexByte(input.body, '2') >= 0 || bytes.IndexByte(input.body, '1') >= 0) &&
		bodyHasClockDateOrTimeToken(input.body, mediaTypeKey(input.header.Get("Content-Type"))) {
		return true
	}
	return false
}

func httpDynamicValOptions(mockDb integrations.MockMemDb) (dynamicval.Options, *dynamicval.KnownSet, *dynamicval.KnownSet) {
	opts := integrations.DynamicValOptions(mockDb, time.Time{})
	setIdx, inboundIdx, _ := integrations.DynamicValOriginIndex(mockDb)
	return opts, setIdx, inboundIdx
}

func isKnownDateOrTimeForHTTP(val string, opts dynamicval.Options, inboundIdx *dynamicval.KnownSet) bool {
	if isInboundKnownDateOrTime(inboundIdx, val) {
		return true
	}
	if dynamicval.HasInboundLiveDate(val, opts) {
		return true
	}
	if opts.IsKnownDate != nil && val != "" {
		if opts.IsKnownDate(val) {
			return true
		}
		if y, mo, _, ok := parseHTTPYearMonth(val); ok {
			if opts.IsKnownDate(formatYearMonthISO(y, mo)) || opts.IsKnownDate(formatYearMonthCompact(y, mo)) {
				return true
			}
		}
		if t, ok := parseHTTPPlainDate(val); ok {
			if opts.IsKnownDate(t.Format("2006-01-02")) || opts.IsKnownDate(t.Format("20060102")) {
				return true
			}
		}
		if len(val) >= 10 {
			if t, ok := parseHTTPPlainDate(val[:10]); ok {
				if opts.IsKnownDate(t.Format("2006-01-02")) || opts.IsKnownDate(t.Format("20060102")) {
					return true
				}
			}
		}
		if _, dateISO, _, ok := parseDelimitedEmbeddedDateKey(val); ok {
			if opts.IsKnownDate(dateISO) || opts.IsKnownDate(strings.ReplaceAll(dateISO, "-", "")) {
				return true
			}
		}
	}
	return false
}

func hasAnyKnownDateOrTimeLiveVal(opts dynamicval.Options, inboundIdx *dynamicval.KnownSet, liveVals []string) bool {
	if len(liveVals) == 0 || (opts.IsKnownDate == nil && inboundIdx == nil) {
		return false
	}
	for _, lv := range liveVals {
		if isKnownDateOrTimeForHTTP(lv, opts, inboundIdx) {
			return true
		}
	}
	return false
}

func isInboundKnownDateOrTime(inboundIdx *dynamicval.KnownSet, liveVal string) bool {
	if inboundIdx == nil || liveVal == "" {
		return false
	}
	if inboundIdx.FromOutside(liveVal) {
		return true
	}
	if y, mo, _, ok := parseHTTPYearMonth(liveVal); ok {
		if inboundIdx.FromOutside(formatYearMonthISO(y, mo)) || inboundIdx.FromOutside(formatYearMonthCompact(y, mo)) {
			return true
		}
	}
	if t, ok := parseHTTPPlainDate(liveVal); ok {
		if inboundIdx.FromOutside(t.Format("2006-01-02")) || inboundIdx.FromOutside(t.Format("20060102")) {
			return true
		}
	}
	if len(liveVal) >= 10 {
		if t, ok := parseHTTPPlainDate(liveVal[:10]); ok {
			if inboundIdx.FromOutside(t.Format("2006-01-02")) || inboundIdx.FromOutside(t.Format("20060102")) {
				return true
			}
		}
	}
	if _, dateISO, _, ok := parseDelimitedEmbeddedDateKey(liveVal); ok {
		if inboundIdx.FromOutside(dateISO) || inboundIdx.FromOutside(strings.ReplaceAll(dateISO, "-", "")) {
			return true
		}
	}
	return false
}

// sameCalendarDayInAllExactZones reports whether recAt and now still fall on
// the same calendar day in UTC and in local/anchor time zones. If a new day
// has begun in UTC or local time since the recording, an equal literal date
// stands at another clock distance.
func sameCalendarDayInAllExactZones(recAt, now time.Time) bool {
	if recAt.IsZero() {
		return true
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	dayNum := func(t time.Time) int {
		u := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
		return int(u.Unix() / 86400)
	}
	// If the recording and replay host calendar days differ (for example
	// recorded in UTC on Dec 26 and replayed in a zone ahead of UTC on Dec 27),
	// or if any anchor zone crossed midnight between recAt and now (for example
	// recorded in New York at 18:09 on UTC Dec 25 and replayed at 19:25 on UTC
	// Dec 26), an equal literal date stands at another clock distance in at
	// least one zone.
	if dayNum(recAt) != dayNum(now) {
		return false
	}
	for _, loc := range []*time.Location{time.UTC, time.Local, now.Location(), recAt.Location()} {
		if loc == nil {
			continue
		}
		if dayNum(recAt.In(loc)) != dayNum(now.In(loc)) {
			return false
		}
	}
	return true
}

func sameCalendarMonthInAllExactZones(recAt, now time.Time) bool {
	if recAt.IsZero() {
		return true
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if recAt.Year() != now.Year() || recAt.Month() != now.Month() {
		return false
	}
	return !dynamicval.ClockMonthMoved(recAt, now)
}

func bodyContainsDownstreamClockVal(body, tok string) bool {
	if len(tok) < 7 {
		return false
	}
	if _, _, sep, ok := parseHTTPYearMonth(tok); ok && len(tok) == 7 {
		offset := 0
		for {
			idx := strings.Index(body[offset:], tok)
			if idx < 0 {
				return false
			}
			end := offset + idx + len(tok)
			if end+1 >= len(body) || body[end] != sep || body[end+1] < '0' || body[end+1] > '9' {
				return true
			}
			offset = end
		}
	}
	if len(tok) < 8 {
		return false
	}
	return strings.Contains(body, tok)
}

// equalValueAtSameClockDistance reports whether a literal equal date or
// timestamp value stands at the same distance from recAt as from now.
func equalValueAtSameClockDistance(val string, recAt, now time.Time) bool {
	if val == "" || recAt.IsZero() {
		return true
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if rt, ok := parseHTTPInstant(val); ok {
		if !isHTTPMidnight(rt) {
			shift := now.Sub(recAt)
			if shift < 0 {
				shift = -shift
			}
			return shift <= 2*time.Minute
		}
		return sameCalendarDayInAllExactZones(recAt, now)
	}
	if rt, _, ok := parseHTTPEpochPair(val, val); ok {
		if !isHTTPMidnight(rt) {
			shift := now.Sub(recAt)
			if shift < 0 {
				shift = -shift
			}
			return shift <= 2*time.Minute
		}
		return sameCalendarDayInAllExactZones(recAt, now)
	}
	if _, _, _, ok := parseHTTPYearMonth(val); ok {
		return sameCalendarMonthInAllExactZones(recAt, now)
	}
	if _, ok := parseHTTPPlainDate(val); ok {
		return sameCalendarDayInAllExactZones(recAt, now)
	}
	if _, hasHour, ok := dynamicval.ParseExtraDateForm(val); ok {
		if hasHour {
			shift := now.Sub(recAt)
			if shift < 0 {
				shift = -shift
			}
			_, recOff := recAt.Zone()
			_, nowOff := now.Zone()
			return shift < time.Hour && recOff == nowOff && recAt.Hour() == now.Hour()
		}
		return sameCalendarDayInAllExactZones(recAt, now)
	}
	if len(val) == 13 && val[4] == '/' && val[7] == '/' && val[10] == '/' {
		if _, err := time.Parse("2006/01/02/15", val); err == nil {
			shift := now.Sub(recAt)
			if shift < 0 {
				shift = -shift
			}
			_, recOff := recAt.Zone()
			_, nowOff := now.Zone()
			return shift < time.Hour && recOff == nowOff && recAt.Hour() == now.Hour()
		}
	}
	if _, _, _, ok := parseDelimitedEmbeddedDateKey(val); ok {
		return sameCalendarDayInAllExactZones(recAt, now)
	}
	return true
}

// strictClockDistanceOverrideFits enforces Date Rule Version 3 when an equal
// recording exists for a live request carrying a date or time:
//  1. If the live value came from the open test's own inbound request, the
//     equal recording wins and the clock is never asked.
//  2. Otherwise, an equal-date recording and a same-clock-distance recording
//     both fit, and the earliest unused recording that fits wins:
//     - when the equal recording is still unused, only an unused
//     same-clock-distance recording standing earlier in recorded order
//     (servedBefore(m, eq)) can win ahead of it;
//     - when every equal recording was already served only by a look-alike
//     claim for another day, any unused same-clock-distance recording wins.
//     When a same-clock-distance recording wins, one notice per set naming the
//     clock is logged.
//  3. Otherwise, nil is returned so the caller serves the equal recording.
func (h *HTTP) strictClockDistanceOverrideFits(
	ctx context.Context,
	input *req,
	live destination,
	fits []*models.Mock,
	pool []*models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
	statefulMocks bool,
	cachedDiffs map[*models.Mock][]strictField,
) (served *models.Mock, answered *answeredSequence, retry bool, err error) {
	if len(fits) == 0 || len(pool) <= len(fits) {
		return nil, nil, false, nil
	}
	eq := fits[0]
	if eq == nil || eq.Spec.HTTPReq == nil {
		return nil, nil, false, nil
	}
	eqRecAt := recordedTimestampOf(eq)
	if eqRecAt.IsZero() {
		return nil, nil, false, nil
	}
	baseOpts, _, inboundIdx := httpDynamicValOptions(mockDb)
	baseOpts.AppZone = httpAppZoneOf(ctx)
	now := baseOpts.Now
	if now.IsZero() {
		now = time.Now()
	}
	bindingStore, testStamp, _ := dynamicValBindingsFor(mockDb)
	servedTracker := servedInReplayFor(mockDb)
	bindings := bindingStore.snapshot(testStamp)
	// Prefer the first equal recording in fits not yet served in this replay.
	// If every equal recording in fits was already served, check whether any
	// of them answered an exact match (not a look-alike claim for another day):
	// if so, serve that equal recording again and never ask the clock.
	eq = fits[0]
	eqServedInReplay := servedTracker.wasServedInReplay(eq.Name)
	if eqServedInReplay && len(fits) > 1 {
		for _, f := range fits[1:] {
			if f != nil && f.Spec.HTTPReq != nil && !servedTracker.wasServedInReplay(f.Name) {
				eq = f
				eqServedInReplay = false
				break
			}
		}
	}
	if eqServedInReplay {
		for _, f := range fits {
			if f != nil && !servedTracker.wasServedByLookalike(f.Name) {
				return nil, nil, false, nil
			}
		}
	}
	eqRecAt = recordedTimestampOf(eq)
	if eqRecAt.IsZero() {
		return nil, nil, false, nil
	}
	hasEnvRewrites := envrewrite.Active(ctx)

	var livePath, liveRawQuery string
	var liveQuery url.Values
	if input.url != nil {
		livePath = input.url.Path
		liveRawQuery = input.url.RawQuery
		liveQuery = input.url.Query()
	}

	fitSet := make(map[*models.Mock]struct{}, len(fits))
	fitNames := make(map[string]struct{}, len(fits))
	for _, f := range fits {
		if f != nil {
			fitSet[f] = struct{}{}
			if f.Name != "" {
				fitNames[f.Name] = struct{}{}
			}
		}
	}
	eqOwn := own != nil && own(eq)

	var exactClockCands []dynamicMatchCandidate
	var fallbackClockCands []dynamicMatchCandidate
	for i := 0; i < len(pool); i++ {
		m := pool[i]
		if i&63 == 0 && ctx.Err() != nil {
			return nil, nil, false, ctx.Err()
		}
		if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) {
			continue
		}
		if _, isFit := fitSet[m]; isFit {
			continue
		}
		if m.Name != "" {
			if _, isFitName := fitNames[m.Name]; isFitName {
				continue
			}
		}
		if integrations.S12Background(mockDb) && integrations.InBackground(mockDb, m.Name) {
			continue
		}
		// A recording already served in this replay never overrides an equal
		// recording by clock distance.
		if servedTracker.wasServedInReplay(m.Name) {
			continue
		}
		// Date Rule Version 3: when the equal recording is still unused, equal
		// date and same clock distance both fit, so only an unused recording
		// standing earlier in recorded order can beat eq.
		if !eqServedInReplay && !servedBefore(m, eq) {
			continue
		}
		if eqOwn && own != nil && !own(m) {
			continue
		}
		if string(m.Spec.HTTPReq.Method) != input.method {
			continue
		}
		if !sameDestination(live, recordedDestination(m)) {
			continue
		}
		if !hasEnvRewrites && !mayFitDynamicRoute(livePath, liveQuery, m, n) {
			continue
		}
		diffs, hasCached := cachedDiffs[m]
		if !hasCached {
			diffs = strictDiff(ctx, input, live, m, n)
			if cachedDiffs != nil {
				cachedDiffs[m] = diffs
			}
		}
		if len(diffs) == 0 {
			continue
		}
		onlyClockDiffs := true
		for _, f := range diffs {
			if !f.clock {
				onlyClockDiffs = false
				break
			}
		}
		if onlyClockDiffs {
			continue
		}
		opts := baseOpts
		opts.RecordedAt = recordedTimestampOf(m)
		opts.ClockZonePin = baseOpts.ClockZonePin.Clone()
		// Clear IsKnownRecordedValue here because the live date/time literally
		// equals the earlier-day recording in fits[0]; keep IsKnownValue intact
		// so inbound request values and earlier answers stay strictly protected.
		opts.IsKnownRecordedValue = nil
		cand, ok := evalCandidateDynamicDiffs(ctx, input, livePath, liveRawQuery, liveQuery, m, n, diffs, opts, bindings)
		if !ok || !cand.allTimeDiffs || cand.hasClockMismatch || len(cand.liveVals) == 0 {
			continue
		}
		if hasAnyKnownDateOrTimeLiveVal(baseOpts, inboundIdx, cand.liveVals) {
			continue
		}
		// If any earlier recording in pool carries cand's recorded date/time
		// value in its own response body (e.g. a paging chain where page 0 ->
		// "next": "2026-12-19" and page 1 -> "next": "2026-12-18"), cand is a
		// downstream continuation page and must never override eq.
		if !eqServedInReplay {
			downstreamPage := false
			for _, prev := range pool {
				if prev == nil || prev == m || !hasHTTPResponseOrSpilled(prev) || !recordedBefore(prev, m) {
					continue
				}
				prevResp := httpRespOf(prev)
				if prevResp == nil {
					continue
				}
				prevBody := prevResp.EffectiveBody()
				if prevBody == "" {
					continue
				}
				for _, rv := range cand.recVals {
					if bodyContainsDownstreamClockVal(prevBody, rv) {
						downstreamPage = true
						break
					}
				}
				if downstreamPage {
					break
				}
			}
			if downstreamPage {
				continue
			}
		}
		// A fixed date more than 31 days from both recAt and now earns no
		// clock-distance credit over an unused recording that is exactly equal, except for
		// calendar month-start/month-end pairs within 62 days (periods@cal31d).
		if !eqServedInReplay {
			const maxNearClockDateDist = 31 * 24 * time.Hour
			farFixed := false
			for i, lv := range cand.liveVals {
				rv := ""
				if i < len(cand.recVals) {
					rv = cand.recVals[i]
				}
				if rv != "" && isSamePeriodStartDateHTTP(rv, lv, opts.RecordedAt, now) {
					continue
				}
				if !isNearClockDateOrInstant(lv, eqRecAt, now, maxNearClockDateDist) {
					farFixed = true
					break
				}
				if rv != "" && !isNearClockDateOrInstant(rv, opts.RecordedAt, now, maxNearClockDateDist) {
					farFixed = true
					break
				}
			}
			if farFixed {
				continue
			}
		}
		eqDifferentDistance := eqServedInReplay
		if !eqDifferentDistance {
			for _, lv := range cand.liveVals {
				if !equalValueAtSameClockDistance(lv, eqRecAt, now) {
					eqDifferentDistance = true
					break
				}
			}
		}
		if !eqDifferentDistance {
			continue
		}
		if cand.exactTZTimeDiffs {
			exactClockCands = append(exactClockCands, cand)
		} else {
			fallbackClockCands = append(fallbackClockCands, cand)
		}
	}

	chosen := exactClockCands
	if len(chosen) == 0 {
		chosen = fallbackClockCands
	}
	if len(chosen) == 0 {
		return nil, nil, false, nil
	}

	if own != nil && len(chosen) > 1 {
		var owned []dynamicMatchCandidate
		for _, c := range chosen {
			if own(c.mock) {
				owned = append(owned, c)
			}
		}
		if len(owned) > 0 {
			chosen = owned
		}
	}

	candByMock := make(map[*models.Mock]dynamicMatchCandidate, len(chosen))
	candMocks := make([]*models.Mock, 0, len(chosen))
	for _, c := range chosen {
		candByMock[c.mock] = c
		candMocks = append(candMocks, c.mock)
	}
	candMocks = filterHTTPMayServeCandidates(ctx, mockDb, input, candMocks, pool)
	if len(candMocks) == 0 {
		return nil, nil, false, nil
	}
	candMocks, _ = preferFewerRedactedURLFits(input, candMocks, n.url)
	candMocks = preferLatestStartupBoot(candMocks, own, integrations.StartupCutoffOf(mockDb))
	if len(candMocks) == 0 {
		return nil, nil, false, nil
	}
	candMocks, rollbackHeader, emitHeaderNotice := h.rankFitsWithLoginPolicy(input, live, candMocks, own, mockDb, n)
	if len(candMocks) == 0 {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, false, nil
	}

	member := func(m *models.Mock) bool {
		_, ok := candByMock[m]
		return ok
	}
	picked, commit, answered := h.strictCursorPickURL(candMocks, own, mockDb, statefulMocks, n.url, member)
	if answered != nil {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, answered, false, nil
	}
	if picked == nil {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, false, nil
	}

	claimCtx := ctx
	if !provenswitch.On() && !integrations.ExactServing(mockDb) && (input.method == http.MethodGet || input.method == http.MethodHead) {
		claimCtx = context.WithValue(ctx, keepForRepeatsKey{}, true)
	}
	served, claimed, err := h.claim(claimCtx, picked, mockDb, nil, nil)
	if err != nil {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, false, err
	}
	if !claimed {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, true, nil
	}
	if n.absent != nil {
		if absentOK := n.absent.AbsentOK(picked); absentOK != nil {
			if keys := excusedAbsentHeadersForStrict(picked, input.header, n.header, n.headerPats, absentOK); len(keys) > 0 {
				n.absent.RecordServedAbsentExcused(picked, keys)
			}
		}
	}
	if n.absentNames != nil {
		if exc := excusedAbsentHeaderNamesForStrict(ctx, picked, input.header, liveHost(input), n.header, n.headerPats, n.absentVerdictFor(picked), n.absentNameOK(), n.effectiveAbsentBucket(ctx)); len(exc) > 0 {
			n.absentNames.RecordExcusedAbsentHeaderNames(picked, exc)
		}
	}
	if commit != nil {
		commit()
	}
	if servedTracker != nil {
		servedTracker.recordServedByLookalikeWithDateSig(picked.Name, liveReadDateSignature(input))
	}
	if emitHeaderNotice != nil {
		emitHeaderNotice(served)
	}

	cand := candByMock[picked]
	baseOpts.ClockZonePin.CommitFrom(cand.clockZonePin)
	if bindingStore != nil && len(cand.pairs) > 0 {
		bindingStore.record(testStamp, cand.pairs)
	}
	if len(cand.pairs) > 0 {
		served, _ = applyDynamicEchoes(h.Logger, served, cand.pairs)
	}
	if served != nil {
		lk, hasLK := liveCallRepeatKey(input, live)
		bindingStore.recordLookalikeAnswer(testStamp, picked.Name, lk, hasLK, picked, served, cand.pairs)
		recordHTTPUncertainAnswer(
			mockDb,
			served.Name,
			cand,
			"date_choice",
			"clock distance matched another recording instead of an equal date or time from an earlier day",
		)
	}
	recordHTTPMarkedBodyFieldDiffs(mockDb, input, served, n)
	pairsTracker := h.headerPreferencePairsFor(mockDb)
	if h.Logger != nil && pairsTracker != nil && pairsTracker.EmitNoticeOnce("dynamicval_clock_distance") {
		h.Logger.Info("HTTP replay notice: clock distance matched another recording instead of an equal date or time from an earlier day (reported once per set; values omitted)",
			zap.String("route", noticeRouteKey(input, served)),
			zap.String("mock", served.Name),
			zap.Strings("fields", cand.fields))
	}
	return served, nil, false, nil
}
