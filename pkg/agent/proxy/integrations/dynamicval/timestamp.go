package dynamicval

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

// maxTimestampLen caps timestamp parsing so multi-megabyte strings fail in O(1)
// with zero allocations or time.Parse error-string copies.
const maxTimestampLen = 96

// signDeadZone skips the strict same-sign check when BOTH recorded and live
// timestamps sit within 2 seconds of their respective clock anchors (e.g.
// Math.round(Date.now()/1000) producing +0.3s on record and -0.2s on replay).
const signDeadZone = 2 * time.Second

// idCreationWindow bounds how far a time-bearing structured ID's embedded
// creation timestamp (ObjectID, ULID, KSUID, UUID v1/v6/v7) may sit from
// RecordedAt (recorded side) or Now (live side) when RecordedAt is provided.
const idCreationWindow = time.Hour

// commonUTCOffsets lists all standard IANA UTC offsets from -12:00 to +14:00
// (whole hours plus real fractional offsets such as IST +05:30 and NPT +05:45)
// so plain dates, midnights, and naive local timestamps emitted by an app in a
// different zone than the UTC agent pod still match symmetrically under ONE
// consistent offset.
var commonUTCOffsets = func() []*time.Location {
	mins := []int{
		-12 * 60, -11 * 60, -10 * 60, -(9*60 + 30), -9 * 60, -8 * 60, -7 * 60,
		-6 * 60, -5 * 60, -4 * 60, -(3*60 + 30), -3 * 60, -2 * 60, -1 * 60,
		0,
		1 * 60, 2 * 60, 3 * 60, 3*60 + 30, 4 * 60, 4*60 + 30,
		5 * 60, 5*60 + 30, 5*60 + 45, 6 * 60, 6*60 + 30, 7 * 60,
		8 * 60, 8*60 + 45, 9 * 60, 9*60 + 30, 10 * 60, 10*60 + 30,
		11 * 60, 12 * 60, 12*60 + 45, 13 * 60, 13*60 + 45, 14 * 60,
	}
	locs := make([]*time.Location, 0, len(mins))
	for _, m := range mins {
		if m == 0 {
			locs = append(locs, time.UTC)
			continue
		}
		locs = append(locs, time.FixedZone("", m*60))
	}
	return locs
}()

// MatchTimestamp reports whether recVal and liveVal parse as the SAME
// timestamp format and satisfy Rule 5:
// - Size guard (<= maxTimestampLen) and Rule 1 known-value check.
// - Plain dates ("2006-01-02", "20060102", "02/01/2006", "2006.01.02",
// "02.01.2006", "02-Jan-2006", "2006-Jan-02") AND date-times at exact
// midnight (00:00:00) count as dates and pass ONLY as "today" on both
// sides under one consistent timezone / UTC offset (-12..+14h).
// - Otherwise, both timestamps must have:
// 1) at most MaxRelativeTimeOffset (400 days) from their clock anchor
// (overflow-safe: never negates math.MinInt64),
// 2) the same sign relative to their clock anchor, except inside the 2 s
// dead zone around zero when BOTH offsets are within ±2 s (or liveOffset is
// in [0, 2 s] when recOffset < 0), and
// 3) for recOffset >= 0 (present/future times such as expiry/TTLs), the same
// distance from the clock within DefaultOffsetTolerance (10 s); for
// recOffset < 0 (time captured before a slow recorded call finished), any
// liveOffset in [recOffset - tol, +tol] (replay is faster than recording,
// never slower).
// - Bare numeric epochs (10/13/16/19 digits) keep a 5-minute proximity guard
// when |now - recordedAt| < 1 minute for unnamed/non-time fields, lifted
// when opts.FieldName names a time/expiry field.
func MatchTimestamp(recVal, liveVal string, opts Options) bool {
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return false
	}
	if len(recVal) > maxTimestampLen || len(liveVal) > maxTimestampLen {
		return false
	}
	if opts.IndexIncomplete {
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

	// Plain dates (ISO, compact, slash DMY, dot YMD/DMY, and named-month
	// DMY/YMD): must share the same format and both equal "today" in ONE
	// consistent timezone or UTC offset.
	recDK := plainDateKind(recVal)
	liveDK := plainDateKind(liveVal)
	if recDK != plainDateNone || liveDK != plainDateNone {
		if recDK != liveDK {
			return false
		}
		return isPlainDateTodayConsistent(recVal, liveVal, recDK, opts.RecordedAt, now, origNowLoc)
	}

	tol := DefaultOffsetTolerance
	if opts.ClockWindow > 0 && opts.ClockWindow < tol {
		tol = opts.ClockWindow
	}

	// Check naive date-time formats symmetrically across candidate zones AND
	// common UTC offsets (-12..+14h) so UTC RecordedAt + app-local naive
	// timestamps match under one consistent offset.
	if isNaiveDateTimeCandidate(recVal) && isNaiveDateTimeCandidate(liveVal) {
		for _, loc := range candidateTimezonesWithOffsets(opts.RecordedAt.Location(), origNowLoc) {
			recTime, recFmt := parseTimestamp(recVal, loc)
			liveTime, liveFmt := parseTimestamp(liveVal, loc)
			if recFmt == tsFormatNone || recFmt != liveFmt {
				continue
			}
			if matchParsedTimestamps(recTime, liveTime, recFmt, opts.RecordedAt, now, tol, opts.FieldName) {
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
	return matchParsedTimestamps(recTime, liveTime, recFmt, opts.RecordedAt, now, tol, opts.FieldName)
}

func looksLikeTimestampPair(recVal, liveVal string) bool {
	if len(recVal) == 0 || len(liveVal) == 0 || len(recVal) > maxTimestampLen || len(liveVal) > maxTimestampLen {
		return false
	}
	rdk := plainDateKind(recVal)
	ldk := plainDateKind(liveVal)
	if rdk != plainDateNone && rdk == ldk {
		return true
	}
	_, rf := parseTimestamp(recVal, time.UTC)
	_, lf := parseTimestamp(liveVal, time.UTC)
	return rf != tsFormatNone && rf == lf
}

func matchParsedTimestamps(recTime, liveTime time.Time, fmtKind tsFormat, recAt, now time.Time, tol time.Duration, fieldName string) bool {
	// Rule 5: a date with midnight (00:00:00.000000000) as its time counts as
	// a date and passes ONLY as "today" in both, using a consistent UTC offset.
	if (isMidnightTime(recTime) && isMidnightTime(liveTime)) ||
		((isMidnightTime(recTime) || isMidnightTime(liveTime)) && exceedsDuration(recTime.Sub(recAt), tol)) {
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
		if recDate == recAt.In(recTime.Location()).Format("2006-01-02") &&
			liveDate == now.In(liveTime.Location()).Format("2006-01-02") {
			return true
		}
		// Allow one common UTC offset (-12..+14h) ONLY when the recorded
		// timestamp is midnight UTC (recZoneOff == 0) — e.g. an IST app running
		// on a UTC pod that formats its local "today" date as midnight UTC.
		if recZoneOff == 0 {
			for _, loc := range commonUTCOffsets {
				if recDate == recAt.In(loc).Format("2006-01-02") &&
					liveDate == now.In(loc).Format("2006-01-02") {
					return true
				}
			}
		}
		return false
	}

	recOffset := recTime.Sub(recAt)
	liveOffset := liveTime.Sub(now)

	// Rule 5 (overflow-safe): at most 400 days from the clock anchor on BOTH
	// sides. Never negate math.MinInt64 for >292-year-old sentinels.
	if exceedsDuration(recOffset, MaxRelativeTimeOffset) || exceedsDuration(liveOffset, MaxRelativeTimeOffset) {
		return false
	}

	// Rule 5: same sign relative to the clock anchor, with a 2-second dead
	// zone around zero when BOTH offsets are within ±2 s (handles rounded
	// second epochs like Math.round(Date.now()/1000) across the half-second
	// boundary while keeping -4s vs +4s refused). When recOffset < 0 (time
	// taken before a slow recorded call), also allow liveOffset in [0, 2 s]
	// for clock rounding at replay time.
	if !withinDuration(recOffset, signDeadZone) || !withinDuration(liveOffset, signDeadZone) {
		if !sameOffsetSign(recOffset, liveOffset) {
			if recOffset >= 0 || liveOffset < 0 || liveOffset > signDeadZone {
				return false
			}
		}
	}

	// When recOffset < 0 (recorded timestamp was captured
	// before a slow recorded call finished, e.g. LiteLLM startTime 25 s before
	// INSERT), replay is faster than the recording (mocked calls take ms), so
	// accept any liveOffset in [recOffset - tol, +tol] (never slower than
	// recording beyond tol). For recOffset >= 0 (future times / expiry / TTLs),
	// keep strict |liveOffset - recOffset| <= tol (10 s) so a changed lifetime
	// stays refused. Because recOffset and liveOffset are bounded to ±400 days,
	// liveOffset-recOffset and recOffset-tol cannot overflow int64.
	if recOffset < 0 {
		if liveOffset < recOffset-tol || liveOffset > tol {
			return false
		}
	} else {
		if exceedsDuration(liveOffset-recOffset, tol) {
			return false
		}
	}

	// Numeric epoch short-replay guard: when replay runs within
	// 1 minute of recording, bare 10/13/16/19-digit numbers far from the clock
	// are numeric IDs/EANs unless the field name explicitly says time/expiry.
	if isNumericEpochFormat(fmtKind) && withinDuration(now.Sub(recAt), time.Minute) && !isTimeFieldName(fieldName) {
		if exceedsDuration(recOffset, 5*time.Minute) || exceedsDuration(liveOffset, 5*time.Minute) {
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

// exceedsDuration reports whether |d| > max without negating d, avoiding
// int64 overflow when d == math.MinInt64 (times > 292 years apart).
func exceedsDuration(d, max time.Duration) bool {
	return d > max || d < -max
}

// withinDuration reports whether |d| <= max without negating d.
func withinDuration(d, max time.Duration) bool {
	return d >= -max && d <= max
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

func candidateTimezonesWithOffsets(recLoc, nowLoc *time.Location) []*time.Location {
	base := candidateTimezones(recLoc, nowLoc)
	out := make([]*time.Location, 0, len(base)+len(commonUTCOffsets))
	out = append(out, base...)
	out = append(out, commonUTCOffsets...)
	return out
}

type plainDateFmt uint8

const (
	plainDateNone     plainDateFmt = iota
	plainDateISO                   // 2006-01-02
	plainDateCompact               // 20060102
	plainDateDMY                   // 02/01/2006
	plainDateDotYMD                // 2006.01.02
	plainDateDotDMY                // 02.01.2006
	plainDateNamedDMY              // 02-Jan-2006
	plainDateNamedYMD              // 2006-Jan-02
)

func (f plainDateFmt) layout() string {
	switch f {
	case plainDateISO:
		return "2006-01-02"
	case plainDateCompact:
		return "20060102"
	case plainDateDMY:
		return "02/01/2006"
	case plainDateDotYMD:
		return "2006.01.02"
	case plainDateDotDMY:
		return "02.01.2006"
	case plainDateNamedDMY:
		return "02-Jan-2006"
	case plainDateNamedYMD:
		return "2006-Jan-02"
	default:
		return ""
	}
}

func plainDateKind(s string) plainDateFmt {
	switch len(s) {
	case 11:
		if s[2] == '-' && s[6] == '-' {
			if _, err := time.Parse("02-Jan-2006", s); err == nil {
				return plainDateNamedDMY
			}
		}
		if s[4] == '-' && s[8] == '-' {
			if _, err := time.Parse("2006-Jan-02", s); err == nil {
				return plainDateNamedYMD
			}
		}
	case 10:
		if s[4] == '-' && s[7] == '-' {
			if _, err := time.Parse("2006-01-02", s); err == nil {
				return plainDateISO
			}
		}
		if s[2] == '/' && s[5] == '/' {
			if _, err := time.Parse("02/01/2006", s); err == nil {
				return plainDateDMY
			}
		}
		if s[4] == '.' && s[7] == '.' {
			if _, err := time.Parse("2006.01.02", s); err == nil {
				return plainDateDotYMD
			}
		}
		if s[2] == '.' && s[5] == '.' {
			if _, err := time.Parse("02.01.2006", s); err == nil {
				return plainDateDotDMY
			}
		}
	case 8:
		if isAllDigits(s) {
			if t, err := time.Parse("20060102", s); err == nil && t.Year() >= 2000 && t.Year() <= 2100 {
				return plainDateCompact
			}
		}
	}
	return plainDateNone
}

func isNonCompactPlainDate(s string) bool {
	dk := plainDateKind(s)
	return dk != plainDateNone && dk != plainDateCompact
}

func daysInCalendarMonth(y, m int) int {
	switch m {
	case 1, 3, 5, 7, 8, 10, 12:
		return 31
	case 4, 6, 9, 11:
		return 30
	case 2:
		if (y%4 == 0 && y%100 != 0) || y%400 == 0 {
			return 29
		}
		return 28
	default:
		return 0
	}
}

func isValidCalendarYMD(y, m, d int) bool {
	return y >= 1900 && y <= 2100 && m >= 1 && m <= 12 && d >= 1 && d <= daysInCalendarMonth(y, m)
}

func parseSmallASCIIInt(s string) (int, bool) {
	if len(s) == 0 || len(s) > 4 {
		return 0, false
	}
	v := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int(c-'0')
	}
	return v, true
}

// isAdditionalNumericDate recognizes slash/dash/dot numeric calendar dates
// (padded or unpadded, e.g. 1/2/2027, 12/25/2026, 25-12-2026, 2026/12/25,
// 1.2.2027) with strict calendar bounds so recorded KnownSet skips them
// without changing MatchTimestamp.
func isAdditionalNumericDate(s string) bool {
	if len(s) < 8 || len(s) > 10 {
		return false
	}
	var sep byte
	idx1, idx2 := -1, -1
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '/' || c == '-' || c == '.' {
			if idx1 < 0 {
				sep = c
				idx1 = i
			} else if idx2 < 0 {
				if c != sep {
					return false
				}
				idx2 = i
			} else {
				return false
			}
		} else if c < '0' || c > '9' {
			return false
		}
	}
	if idx1 <= 0 || idx2 <= idx1+1 || idx2 >= len(s)-1 {
		return false
	}
	p0, p1, p2 := s[:idx1], s[idx1+1:idx2], s[idx2+1:]
	n0, ok0 := parseSmallASCIIInt(p0)
	n1, ok1 := parseSmallASCIIInt(p1)
	n2, ok2 := parseSmallASCIIInt(p2)
	if !ok0 || !ok1 || !ok2 {
		return false
	}
	if len(p0) == 4 && (len(p1) == 1 || len(p1) == 2) && (len(p2) == 1 || len(p2) == 2) {
		return isValidCalendarYMD(n0, n1, n2)
	}
	if (len(p0) == 1 || len(p0) == 2) && (len(p1) == 1 || len(p1) == 2) && len(p2) == 4 {
		return isValidCalendarYMD(n2, n0, n1) || isValidCalendarYMD(n2, n1, n0)
	}
	return false
}

func isKnownSetSkippedDate(s string) bool {
	return isNonCompactPlainDate(s) || isAdditionalNumericDate(s)
}

func isPlainDateTodayConsistent(recDate, liveDate string, kind plainDateFmt, recAt, now time.Time, extraLoc *time.Location) bool {
	layout := kind.layout()
	if layout == "" {
		return false
	}
	for _, loc := range candidateTimezonesWithOffsets(recAt.Location(), extraLoc) {
		if strings.EqualFold(recDate, recAt.In(loc).Format(layout)) && strings.EqualFold(liveDate, now.In(loc).Format(layout)) {
			return true
		}
	}
	return false
}

func parseYearMonth(s string) (year, month int, sep byte, ok bool) {
	if len(s) != 7 {
		return 0, 0, 0, false
	}
	sep = s[4]
	if sep != '-' && sep != '.' && sep != '/' {
		return 0, 0, 0, false
	}
	if !isAllDigits(s[:4]) || !isAllDigits(s[5:]) {
		return 0, 0, 0, false
	}
	y, err1 := strconv.Atoi(s[:4])
	m, err2 := strconv.Atoi(s[5:])
	if err1 != nil || err2 != nil || y < 1900 || y > 2150 || m < 1 || m > 12 {
		return 0, 0, 0, false
	}
	return y, m, sep, true
}

func isYearMonthPair(recVal, liveVal string) bool {
	_, _, rSep, ok1 := parseYearMonth(recVal)
	_, _, lSep, ok2 := parseYearMonth(liveVal)
	return ok1 && ok2 && rSep == lSep
}

func parseCalendarYear(s string) (int, bool) {
	if len(s) != 4 || !isAllDigits(s) {
		return 0, false
	}
	y, err := strconv.Atoi(s)
	if err != nil || y < 1900 || y > 2150 {
		return 0, false
	}
	return y, true
}

func parseCompactYearMonth(s string) (year, month int, ok bool) {
	if len(s) != 6 || !isAllDigits(s) {
		return 0, 0, false
	}
	y, err1 := strconv.Atoi(s[:4])
	m, err2 := strconv.Atoi(s[4:])
	if err1 != nil || err2 != nil || y < 1900 || y > 2150 || m < 1 || m > 12 {
		return 0, 0, false
	}
	return y, m, true
}

func parseCompactYearWeek(s string) (year, week int, ok bool) {
	if len(s) != 6 || !isAllDigits(s) {
		return 0, 0, false
	}
	y, err1 := strconv.Atoi(s[:4])
	w, err2 := strconv.Atoi(s[4:])
	if err1 != nil || err2 != nil || y < 1900 || y > 2150 || w < 1 || w > 53 {
		return 0, 0, false
	}
	return y, w, true
}

func parseYearQuarter(s string) (year, quarter int, sep, qChar byte, ok bool) {
	var qPos int
	switch len(s) {
	case 6:
		sep = 0
		qPos = 4
	case 7:
		sep = s[4]
		if sep != '-' && sep != '/' && sep != '_' {
			return 0, 0, 0, 0, false
		}
		qPos = 5
	default:
		return 0, 0, 0, 0, false
	}
	if !isAllDigits(s[:4]) {
		return 0, 0, 0, 0, false
	}
	qChar = s[qPos]
	if qChar != 'Q' && qChar != 'q' {
		return 0, 0, 0, 0, false
	}
	qd := s[qPos+1]
	if qd < '1' || qd > '4' {
		return 0, 0, 0, 0, false
	}
	y, err := strconv.Atoi(s[:4])
	if err != nil || y < 1900 || y > 2150 {
		return 0, 0, 0, 0, false
	}
	return y, int(qd - '0'), sep, qChar, true
}

func parseYearISOWeek(s string) (year, week int, sep, wChar byte, ok bool) {
	var wPos int
	switch len(s) {
	case 7:
		sep = 0
		wPos = 4
	case 8:
		sep = s[4]
		if sep != '-' && sep != '/' && sep != '_' {
			return 0, 0, 0, 0, false
		}
		wPos = 5
	default:
		return 0, 0, 0, 0, false
	}
	if !isAllDigits(s[:4]) || !isAllDigits(s[wPos+1:]) {
		return 0, 0, 0, 0, false
	}
	wChar = s[wPos]
	if wChar != 'W' && wChar != 'w' {
		return 0, 0, 0, 0, false
	}
	y, err1 := strconv.Atoi(s[:4])
	w, err2 := strconv.Atoi(s[wPos+1:])
	if err1 != nil || err2 != nil || y < 1900 || y > 2150 || w < 1 || w > 53 {
		return 0, 0, 0, 0, false
	}
	return y, w, sep, wChar, true
}

func parseBareCalendarInt(s string, minVal, maxVal int) (int, bool) {
	if len(s) < 1 || len(s) > 2 || !isAllDigits(s) {
		return 0, false
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < minVal || v > maxVal {
		return 0, false
	}
	return v, true
}

type bareCalendarUnit uint8

const (
	bareCalendarUnitNone bareCalendarUnit = iota
	bareCalendarUnitMonth
	bareCalendarUnitDay
	bareCalendarUnitWeek
)

func isCalendarIndexSuffix(w string) bool {
	switch w {
	case "num", "number", "no", "idx", "index":
		return true
	}
	return false
}

func isCalendarShortUnitPrefix(w string) bool {
	switch w {
	case "date", "cal", "calendar", "birth", "dob", "exp", "expiry", "expiration",
		"start", "end", "from", "to", "begin", "due", "bill", "billing", "invoice",
		"report", "period", "fiscal", "tax", "pay", "payment", "issue", "issued",
		"valid", "effective", "created", "updated", "event", "order", "ship",
		"delivery", "run", "current", "target", "next", "prev", "previous", "last",
		"local", "utc", "iso", "card", "month", "day", "year":
		return true
	}
	return false
}

func bareCalendarUnitFromFieldName(fieldName string) bareCalendarUnit {
	leaf := leafFieldName(fieldName)
	if leaf == "" {
		return bareCalendarUnitNone
	}
	words := splitIdentifierWords(leaf)
	if len(words) == 0 {
		return bareCalendarUnitNone
	}
	// Reject weekday compounds ("week_day", "weekDay", "week-day", "weekday").
	for i, w := range words {
		if w == "weekday" || w == "weekdays" {
			return bareCalendarUnitNone
		}
		if w == "week" && i+1 < len(words) && words[i+1] == "day" {
			return bareCalendarUnitNone
		}
	}
	n := len(words)
	effLen := n
	if effLen >= 2 && isCalendarIndexSuffix(words[effLen-1]) {
		effLen--
	}
	if effLen >= 3 && words[effLen-2] == "of" {
		switch {
		case words[effLen-3] == "day" && words[effLen-1] == "month":
			return bareCalendarUnitDay
		case words[effLen-3] == "day" && (words[effLen-1] == "week" || words[effLen-1] == "year"):
			return bareCalendarUnitNone
		case words[effLen-3] == "month" && words[effLen-1] == "year":
			return bareCalendarUnitMonth
		case words[effLen-3] == "week" && words[effLen-1] == "year":
			return bareCalendarUnitWeek
		}
	}
	last := words[effLen-1]
	switch last {
	case "month":
		return bareCalendarUnitMonth
	case "day", "mday":
		return bareCalendarUnitDay
	case "week":
		return bareCalendarUnitWeek
	case "mm":
		if effLen == n && (n == 1 || isCalendarShortUnitPrefix(words[n-2])) {
			return bareCalendarUnitMonth
		}
	case "dd":
		if effLen == n && (n == 1 || isCalendarShortUnitPrefix(words[n-2])) {
			return bareCalendarUnitDay
		}
	}
	return bareCalendarUnitNone
}

func shiftYearMonth(y, m, delta int) (int, int) {
	total := y*12 + (m - 1) + delta
	return total / 12, total%12 + 1
}

func shiftYearQuarter(y, q, delta int) (int, int) {
	total := y*4 + (q - 1) + delta
	return total / 4, total%4 + 1
}

func calendarYearWeek(t time.Time) (int, int) {
	jan1 := time.Date(t.Year(), time.January, 1, 0, 0, 0, 0, time.UTC)
	return t.Year(), (t.YearDay()+int(jan1.Weekday())-1)/7 + 1
}

// isCalendarPeriodClockPair reports whether recVal and liveVal are the same
// calendar period format (4-digit year, compact YYYYMM, compact YYYYWW,
// quarter YYYYQ#/YYYY-Q#, week YYYYW##/YYYY-W##, or bare month/day/week under
// an explicit field name) and match the SAME offset (-1, 0, or +1) relative to
// opts.RecordedAt and now under one consistent timezone (or their declared
// locations when different).
func isCalendarPeriodClockPair(recVal, liveVal string, opts Options) bool {
	if opts.RecordedAt.IsZero() {
		return false
	}
	origNowLoc := time.Local
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		origNowLoc = now.Location()
	}
	var locs []*time.Location
	getZones := func() []*time.Location {
		if locs == nil {
			locs = candidateTimezonesWithOffsets(opts.RecordedAt.Location(), origNowLoc)
		}
		return locs
	}
	checkDifferentDeclared := opts.RecordedAt.Location() != now.Location()
	deltas := [3]int{0, -1, 1}

	matchConsistentClock := func(pred func(recT, liveT time.Time) bool) bool {
		for _, loc := range getZones() {
			if pred(opts.RecordedAt.In(loc), now.In(loc)) {
				return true
			}
		}
		if checkDifferentDeclared && pred(opts.RecordedAt, now) {
			return true
		}
		return false
	}

	// 1. 4-digit year ("2026" vs "2027").
	if ry, ok1 := parseCalendarYear(recVal); ok1 {
		if ly, ok2 := parseCalendarYear(liveVal); ok2 {
			return matchConsistentClock(func(recT, liveT time.Time) bool {
				for _, d := range deltas {
					if recT.Year()+d == ry && liveT.Year()+d == ly {
						return true
					}
				}
				return false
			})
		}
		return false
	}

	// 2. Compact year-month ("202612" vs "202701") and 6-digit MySQL YEARWEEK
	//    ("202652" vs "202701"). Check YYYYMM first, then fall through to
	//    YYYYWW so cross-year pairs like "202701" vs "202652" match both ways.
	if ry, rm, ok1 := parseCompactYearMonth(recVal); ok1 {
		if ly, lm, ok2 := parseCompactYearMonth(liveVal); ok2 {
			if matchConsistentClock(func(recT, liveT time.Time) bool {
				for _, d := range deltas {
					rsy, rsm := shiftYearMonth(recT.Year(), int(recT.Month()), d)
					lsy, lsm := shiftYearMonth(liveT.Year(), int(liveT.Month()), d)
					if rsy == ry && rsm == rm && lsy == ly && lsm == lm {
						return true
					}
				}
				return false
			}) {
				return true
			}
		}
	}
	if ry, rw, ok1 := parseCompactYearWeek(recVal); ok1 {
		if ly, lw, ok2 := parseCompactYearWeek(liveVal); ok2 {
			return matchConsistentClock(func(recT, liveT time.Time) bool {
				for _, d := range deltas {
					rShifted := recT.AddDate(0, 0, d*7)
					lShifted := liveT.AddDate(0, 0, d*7)
					riY, riW := rShifted.ISOWeek()
					liY, liW := lShifted.ISOWeek()
					if riY == ry && riW == rw && liY == ly && liW == lw {
						return true
					}
					rcY, rcW := calendarYearWeek(rShifted)
					lcY, lcW := calendarYearWeek(lShifted)
					if rcY == ry && rcW == rw && lcY == ly && lcW == lw {
						return true
					}
				}
				return false
			})
		}
		return false
	}

	// 3. Quarter ("2026Q4" vs "2027Q1", "2026-Q4" vs "2027-Q1", etc.).
	if ry, rq, rSep, rQ, ok1 := parseYearQuarter(recVal); ok1 {
		if ly, lq, lSep, lQ, ok2 := parseYearQuarter(liveVal); ok2 && rSep == lSep && rQ == lQ {
			return matchConsistentClock(func(recT, liveT time.Time) bool {
				for _, d := range deltas {
					rsy, rsq := shiftYearQuarter(recT.Year(), (int(recT.Month())-1)/3+1, d)
					lsy, lsq := shiftYearQuarter(liveT.Year(), (int(liveT.Month())-1)/3+1, d)
					if rsy == ry && rsq == rq && lsy == ly && lsq == lq {
						return true
					}
				}
				return false
			})
		}
		return false
	}

	// 4. Week ("2026W52" vs "2027W01", "2026-W52" vs "2027-W01", etc.).
	if ry, rw, rSep, rW, ok1 := parseYearISOWeek(recVal); ok1 {
		if ly, lw, lSep, lW, ok2 := parseYearISOWeek(liveVal); ok2 && rSep == lSep && rW == lW {
			return matchConsistentClock(func(recT, liveT time.Time) bool {
				for _, d := range deltas {
					rShifted := recT.AddDate(0, 0, d*7)
					lShifted := liveT.AddDate(0, 0, d*7)
					riY, riW := rShifted.ISOWeek()
					liY, liW := lShifted.ISOWeek()
					if riY == ry && riW == rw && liY == ly && liW == lw {
						return true
					}
					rcY, rcW := calendarYearWeek(rShifted)
					lcY, lcW := calendarYearWeek(lShifted)
					if rcY == ry && rcW == rw && lcY == ly && lcW == lw {
						return true
					}
				}
				return false
			})
		}
		return false
	}

	// 5. Bare month, day, or week number ONLY when field name explicitly says so.
	switch bareCalendarUnitFromFieldName(opts.FieldName) {
	case bareCalendarUnitMonth:
		rm, ok1 := parseBareCalendarInt(recVal, 1, 12)
		lm, ok2 := parseBareCalendarInt(liveVal, 1, 12)
		if !ok1 || !ok2 {
			return false
		}
		return matchConsistentClock(func(recT, liveT time.Time) bool {
			for _, d := range deltas {
				_, rsm := shiftYearMonth(recT.Year(), int(recT.Month()), d)
				_, lsm := shiftYearMonth(liveT.Year(), int(liveT.Month()), d)
				if rsm == rm && lsm == lm {
					return true
				}
			}
			return false
		})
	case bareCalendarUnitDay:
		rd, ok1 := parseBareCalendarInt(recVal, 1, 31)
		ld, ok2 := parseBareCalendarInt(liveVal, 1, 31)
		if !ok1 || !ok2 {
			return false
		}
		return matchConsistentClock(func(recT, liveT time.Time) bool {
			for _, d := range deltas {
				if recT.AddDate(0, 0, d).Day() == rd && liveT.AddDate(0, 0, d).Day() == ld {
					return true
				}
			}
			return false
		})
	case bareCalendarUnitWeek:
		rw, ok1 := parseBareCalendarInt(recVal, 1, 53)
		lw, ok2 := parseBareCalendarInt(liveVal, 1, 53)
		if !ok1 || !ok2 {
			return false
		}
		return matchConsistentClock(func(recT, liveT time.Time) bool {
			for _, d := range deltas {
				rShifted := recT.AddDate(0, 0, d*7)
				lShifted := liveT.AddDate(0, 0, d*7)
				_, riW := rShifted.ISOWeek()
				_, liW := lShifted.ISOWeek()
				if riW == rw && liW == lw {
					return true
				}
				_, rcW := calendarYearWeek(rShifted)
				_, lcW := calendarYearWeek(lShifted)
				if rcW == rw && lcW == lw {
					return true
				}
			}
			return false
		})
	}
	return false
}

// isTimeFieldName reports whether fieldName explicitly denotes a timestamp or
// expiry field (lifting the 1-minute/5-minute numeric epoch short-replay guard).
func isTimeFieldName(fieldName string) bool {
	leaf := leafFieldName(fieldName)
	if leaf == "" {
		return false
	}
	low := strings.ToLower(leaf)
	switch low {
	case "exp", "expires", "expiry", "expiration", "until", "nbf", "iat",
		"ts", "timestamp", "time", "date", "now", "epoch",
		"x-slack-request-timestamp", "webhook-timestamp", "x-amz-date", "x-ms-date":
		return true
	}
	words := splitIdentifierWords(leaf)
	if len(words) == 0 {
		return false
	}
	last := words[len(words)-1]
	switch last {
	case "at", "time", "ts", "timestamp", "date", "epoch", "ms", "sec", "seconds",
		"until", "exp", "expires", "expiry", "expiration":
		return true
	}
	return false
}

// ── Timestamp parsing ─────────────────────────────────────────────

type tsFormat uint8

const (
	tsFormatNone tsFormat = iota
	tsFormatRFC3339
	tsFormatSQLWithTZ
	tsFormatHTTPDate
	tsFormatUnixDate
	tsFormatANSIC
	tsFormatRubyDate
	tsFormatAmzDate
	tsFormatCompactDateTime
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

func isNaiveDateTimeCandidate(s string) bool {
	if len(s) == 0 || len(s) > maxTimestampLen {
		return false
	}
	// Compact yyyyMMddHHmmss(.SSS)
	if (len(s) == 14 && isAllDigits(s)) || (len(s) == 18 && s[14] == '.' && isAllDigits(s[:14]) && isAllDigits(s[15:])) {
		return true
	}
	// ANSIC: "Wed Dec 23 10:00:00 2026" (24 chars, starts with alpha, ends with 4-digit year, no zone)
	if len(s) == 24 && isASCIIAlpha(s[0]) && isAllDigits(s[20:]) && s[19] == ' ' {
		return true
	}
	// Naive ISO without seconds: "2026-12-23T10:00"
	if len(s) == 16 && s[4] == '-' && s[7] == '-' && (s[10] == 'T' || s[10] == 't') && s[13] == ':' {
		return true
	}
	if len(s) < 19 || s[4] != '-' || s[7] != '-' || s[13] != ':' || s[16] != ':' {
		return false
	}
	if s[10] != ' ' && s[10] != 'T' && s[10] != 't' {
		return false
	}
	tail := s[19:]
	return !strings.ContainsAny(tail, "Zz+- ")
}

func isASCIIAlpha(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

func parseTimestamp(s string, loc *time.Location) (time.Time, tsFormat) {
	if s == "" || len(s) > maxTimestampLen {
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

	// 2. ISO-8601 / RFC3339 / Java ZonedDateTime / no-colon or 2-digit offset,
	// including Java's seconds-omitted form ("2026-12-23T10:00Z").
	if len(s) >= 16 && s[4] == '-' && s[7] == '-' && (s[10] == 'T' || s[10] == 't') {
		iso := s
		if s[10] == 't' {
			iso = s[:10] + "T" + s[11:]
		}
		if strings.HasSuffix(iso, "z") {
			iso = iso[:len(iso)-1] + "Z"
		}
		// Java ZonedDateTime: strip trailing "[Region/Zone]".
		if br := strings.IndexByte(iso, '['); br >= 16 && strings.HasSuffix(iso, "]") {
			iso = iso[:br]
		}
		if len(iso) >= 20 {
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
		// Seconds-omitted ISO-8601 with zone: "2026-12-23T10:00Z", "2026-12-23T10:00+05:30".
		// Java OffsetDateTime/LocalDateTime omit :00 only when seconds == 0, so share
		// tsFormatRFC3339 with seconds-present forms.
		if len(iso) >= 17 && iso[13] == ':' && (iso[16] == 'Z' || iso[16] == '+' || iso[16] == '-') {
			for _, layout := range []string{
				"2006-01-02T15:04Z07:00",
				"2006-01-02T15:04-0700",
				"2006-01-02T15:04-07",
			} {
				if t, err := time.Parse(layout, iso); err == nil {
					return t, tsFormatRFC3339
				}
			}
		}
		// Naive ISO-8601 with 'T' (with or without seconds — share tsFormatNaiveISOT).
		if len(iso) == 16 && iso[13] == ':' {
			if t, err := time.ParseInLocation("2006-01-02T15:04", iso, loc); err == nil {
				return t, tsFormatNaiveISOT
			}
		}
		if len(iso) >= 19 && iso[13] == ':' && iso[16] == ':' {
			for _, layout := range []string{"2006-01-02T15:04:05.999999999", "2006-01-02T15:04:05"} {
				if t, err := time.ParseInLocation(layout, iso, loc); err == nil {
					return t, tsFormatNaiveISOT
				}
			}
		}
	}

	// 3. SQL / PostgreSQL timestamptz / Ruby Time#to_s / BigQuery / Go time.String().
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
			"2006-01-02 15:04:05.999999999 -0700",
			"2006-01-02 15:04:05 -0700",
			"2006-01-02 15:04:05.999999999 -07:00",
			"2006-01-02 15:04:05 -07:00",
			"2006-01-02 15:04:05.999999999 MST",
			"2006-01-02 15:04:05 MST",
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

	// 4. Alpha-starting dates: HTTP-date / RFC1123 / RFC2822 / RFC850 / JS /
	// Java Date.toString() (UnixDate) / RubyDate / ANSIC.
	if len(s) >= 20 && isASCIIAlpha(s[0]) {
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
		if t, err := time.Parse(time.UnixDate, clean); err == nil {
			return t, tsFormatUnixDate
		}
		if t, err := time.Parse(time.RubyDate, clean); err == nil {
			return t, tsFormatRubyDate
		}
		if t, err := time.ParseInLocation(time.ANSIC, clean, loc); err == nil {
			return t, tsFormatANSIC
		}
	}

	// 5. Compact yyyyMMddHHmmss (+ optional .SSS) used by payment gateways.
	if len(s) == 14 && isAllDigits(s) {
		if t, err := time.ParseInLocation("20060102150405", s, loc); err == nil && t.Year() >= 2000 && t.Year() <= 2100 {
			return t, tsFormatCompactDateTime
		}
	}
	if len(s) == 18 && s[14] == '.' && isAllDigits(s[:14]) && isAllDigits(s[15:]) {
		if t, err := time.ParseInLocation("20060102150405.000", s, loc); err == nil && t.Year() >= 2000 && t.Year() <= 2100 {
			return t, tsFormatCompactDateTime
		}
	}

	// 6. Fractional Unix seconds (Python time.time(): 10 digits + "." + frac)
	// and fractional Unix milliseconds (13 digits + "." + frac).
	if dot := strings.IndexByte(s, '.'); (dot == 10 || dot == 13) && len(s) > dot+1 && len(s) <= 30 {
		intPart, fracPart := s[:dot], s[dot+1:]
		if isAllDigits(intPart) && isAllDigits(fracPart) {
			if dot == 10 {
				sec, err := strconv.ParseInt(intPart, 10, 64)
				if err == nil && sec >= 946684800 && sec <= 4102444800 {
					if len(fracPart) > 9 {
						fracPart = fracPart[:9]
					}
					padded := fracPart + strings.Repeat("0", 9-len(fracPart))
					if nsec, nerr := strconv.ParseInt(padded, 10, 64); nerr == nil {
						return time.Unix(sec, nsec).UTC(), tsFormatUnixSec
					}
				}
			} else {
				ms, err := strconv.ParseInt(intPart, 10, 64)
				if err == nil && ms >= 946684800000 && ms <= 4102444800000 {
					if len(fracPart) > 6 {
						fracPart = fracPart[:6]
					}
					padded := fracPart + strings.Repeat("0", 6-len(fracPart))
					if subMsNs, nerr := strconv.ParseInt(padded, 10, 64); nerr == nil {
						return time.Unix(ms/1000, (ms%1000)*1e6+subMsNs).UTC(), tsFormatUnixMilli
					}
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

// ── Embedded creation-time verification for time-bearing IDs ─────────

// checkEmbeddedIDTimestamps checks that time-bearing IDs (ObjectID, ULID,
// KSUID, UUID v1/v6/v7) were actually created near RecordedAt (recorded side)
// and Now (live side) whenever opts.RecordedAt is non-zero. Random UUID v4 and
// non-time-bearing IDs have no embedded time and return true.
func checkEmbeddedIDTimestamps(kind Kind, recVal, liveVal string, opts Options) bool {
	recT, has1, valid1 := extractEmbeddedIDTime(kind, recVal)
	liveT, has2, valid2 := extractEmbeddedIDTime(kind, liveVal)
	if (has1 && !valid1) || (has2 && !valid2) {
		return false
	}
	if opts.RecordedAt.IsZero() {
		return true
	}
	if !has1 || !has2 {
		return true
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return withinDuration(recT.Sub(opts.RecordedAt), idCreationWindow) &&
		withinDuration(liveT.Sub(now), idCreationWindow)
}

// isObjectIDNearClockOnEitherSide reports whether at least one side of a
// 24-hex pair has an embedded 32-bit Unix timestamp within idCreationWindow of
// its clock anchor (RecordedAt for recVal, Now for liveVal). Returns false
// when opts.RecordedAt is zero.
func isObjectIDNearClockOnEitherSide(recVal, liveVal string, opts Options) bool {
	if opts.RecordedAt.IsZero() {
		return false
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	recT, has1, valid1 := extractEmbeddedIDTime(KindObjectID, recVal)
	liveT, has2, valid2 := extractEmbeddedIDTime(KindObjectID, liveVal)
	if has1 && valid1 && withinDuration(recT.Sub(opts.RecordedAt), idCreationWindow) {
		return true
	}
	if has2 && valid2 && withinDuration(liveT.Sub(now), idCreationWindow) {
		return true
	}
	return false
}

func extractEmbeddedIDTime(kind Kind, s string) (t time.Time, hasTime bool, valid bool) {
	switch kind {
	case KindObjectID:
		if len(s) != 24 {
			return time.Time{}, true, false
		}
		sec, err := strconv.ParseUint(s[:8], 16, 32)
		if err != nil {
			return time.Time{}, true, false
		}
		return time.Unix(int64(sec), 0).UTC(), true, true

	case KindULID:
		if len(s) != 26 {
			return time.Time{}, true, false
		}
		var ms uint64
		for i := 0; i < 10; i++ {
			v, ok := crockfordBase32Value(s[i])
			if !ok {
				return time.Time{}, true, false
			}
			ms = (ms << 5) | uint64(v)
		}
		return time.UnixMilli(int64(ms)).UTC(), true, true

	case KindKSUID:
		if len(s) != 27 {
			return time.Time{}, true, false
		}
		kt, ok := extractKSUIDTime(s)
		return kt, true, ok

	case KindUUID:
		var h string
		if len(s) == 36 {
			h = stripDashesLower32(s)
		} else if len(s) == 32 {
			h = strings.ToLower(s)
		} else {
			return time.Time{}, false, true
		}
		switch h[12] {
		case '7':
			ms, err := strconv.ParseUint(h[:12], 16, 64)
			if err != nil {
				return time.Time{}, true, false
			}
			return time.UnixMilli(int64(ms)).UTC(), true, true
		case '6':
			hi, err1 := strconv.ParseUint(h[:8], 16, 64)
			mid, err2 := strconv.ParseUint(h[8:12], 16, 64)
			lo, err3 := strconv.ParseUint(h[13:16], 16, 64)
			if err1 != nil || err2 != nil || err3 != nil {
				return time.Time{}, true, false
			}
			ticks := (hi << 28) | (mid << 12) | lo
			gt, ok := gregorianTicksToTime(ticks)
			return gt, true, ok
		case '1':
			lo, err1 := strconv.ParseUint(h[:8], 16, 64)
			mid, err2 := strconv.ParseUint(h[8:12], 16, 64)
			hi, err3 := strconv.ParseUint(h[13:16], 16, 64)
			if err1 != nil || err2 != nil || err3 != nil {
				return time.Time{}, true, false
			}
			ticks := (hi << 48) | (mid << 32) | lo
			gt, ok := gregorianTicksToTime(ticks)
			return gt, true, ok
		default:
			// UUID v4 has no embedded timestamp.
			return time.Time{}, false, true
		}
	}
	return time.Time{}, false, true
}

func gregorianTicksToTime(ticks uint64) (time.Time, bool) {
	// 100-nanosecond intervals between 1582-10-15T00:00:00Z and 1970-01-01T00:00:00Z.
	const gregorianToUnixTicks uint64 = 122192928000000000
	if ticks < gregorianToUnixTicks {
		return time.Time{}, false
	}
	unixTicks := ticks - gregorianToUnixTicks
	sec := int64(unixTicks / 1e7)
	nsec := int64((unixTicks % 1e7) * 100)
	return time.Unix(sec, nsec).UTC(), true
}

func crockfordBase32Value(c byte) (byte, bool) {
	if c >= '0' && c <= '9' {
		return c - '0', true
	}
	if c >= 'a' && c <= 'z' {
		c -= 'a' - 'A'
	}
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	idx := strings.IndexByte(alphabet, c)
	if idx < 0 {
		return 0, false
	}
	return byte(idx), true
}

func extractKSUIDTime(s string) (time.Time, bool) {
	// Decode 27 base62 chars into big-endian 20-byte buffer.
	var buf [20]byte
	for i := 0; i < 27; i++ {
		val, ok := base62Value(s[i])
		if !ok {
			return time.Time{}, false
		}
		carry := uint32(val)
		for j := len(buf) - 1; j >= 0; j-- {
			carry += uint32(buf[j]) * 62
			buf[j] = byte(carry & 0xff)
			carry >>= 8
		}
		if carry != 0 {
			return time.Time{}, false
		}
	}
	ts := uint32(buf[0])<<24 | uint32(buf[1])<<16 | uint32(buf[2])<<8 | uint32(buf[3])
	const ksuidEpoch int64 = 1400000000
	return time.Unix(int64(ts)+ksuidEpoch, 0).UTC(), true
}

func base62Value(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'A' && c <= 'Z':
		return 10 + (c - 'A'), true
	case c >= 'a' && c <= 'z':
		return 36 + (c - 'a'), true
	default:
		return 0, false
	}
}
