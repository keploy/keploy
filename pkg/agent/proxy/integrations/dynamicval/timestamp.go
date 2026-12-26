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
	if opts.MockReplay || recVal == "" || liveVal == "" || recVal == liveVal {
		return false
	}
	if len(recVal) > maxTimestampLen || len(liveVal) > maxTimestampLen {
		return false
	}
	if opts.IndexIncomplete || opts.RecordedAt.IsZero() {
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
	if isNaiveDateTimeCandidate(recVal) && isNaiveDateTimeCandidate(liveVal) {
		tol := DefaultOffsetTolerance
		if opts.ClockWindow > 0 && opts.ClockWindow < tol {
			tol = opts.ClockWindow
		}
		return matchNaiveTimestampWithZonePin(recVal, liveVal, opts.RecordedAt, now, origNowLoc, opts.AppZone, tol, opts.FieldName, opts.ClockZonePin, opts.ClockZonePinReadOnly)
	}
	return matchTimestampFixedOffset(recVal, liveVal, opts)
}

func matchTimestampFixedOffset(recVal, liveVal string, opts Options) bool {
	if opts.MockReplay || recVal == "" || liveVal == "" || recVal == liveVal {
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
		if isPlainDateTodayConsistent(recVal, liveVal, recDK, opts.RecordedAt, now, origNowLoc) {
			return true
		}
		if opts.AppZone != nil {
			return isPlainDateTodayConsistent(recVal, liveVal, recDK, opts.RecordedAt, now, opts.AppZone)
		}
		return false
	}
	if matched, handled := matchExtraDateFormTimestamp(recVal, liveVal, opts.RecordedAt, now, origNowLoc); handled {
		return matched
	}

	// Compact YYYYMMDDHH hour numbers (e.g. 2026122310 vs 2026122511) matching
	// the recording and live clock hour in one consistent timezone/offset.
	// Checked before 10-digit Unix-epoch parsing because YYYYMMDDHH falls inside
	// the 2033-2035 Unix-seconds range.
	if len(recVal) == 10 && len(liveVal) == 10 && !isNonCalendarFieldName(opts.FieldName) {
		if isCompactDateHourCurrentConsistent(recVal, liveVal, opts.RecordedAt, now, origNowLoc) {
			return true
		}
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
			if recFmt == tsFormatCompactDateTime {
				if matchParsedTimestamps(recTime, liveTime, recFmt, opts.RecordedAt, now, tol, opts.FieldName) {
					return true
				}
				continue
			}
			if matchParsedTimestampsInZonePair(recTime, liveTime, recFmt, opts.RecordedAt, now, tol, opts.FieldName) {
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
	if isSameExtraDateFormPair(recVal, liveVal) {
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

	// 16-digit (microseconds) and 19-digit (nanoseconds) bare integers overlap
	// the 17..19-digit Snowflake ID space: treat them as timestamps ONLY when
	// recorded lies within 5 minutes of recAt and live lies within 5 minutes of
	// now, and reject sequential IDs one unit apart across moved clocks.
	if fmtKind == tsFormatUnixMicro || fmtKind == tsFormatUnixNano {
		if exceedsDuration(recOffset, 5*time.Minute) || exceedsDuration(liveOffset, 5*time.Minute) {
			return false
		}
		unit := time.Microsecond
		if fmtKind == tsFormatUnixNano {
			unit = time.Nanosecond
		}
		if absDuration(liveTime.Sub(recTime)) <= unit && absDuration(now.Sub(recAt)) >= time.Millisecond {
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
	return isNonCompactPlainDate(s) || isAdditionalNumericDate(s) || isExtraDateForm(s)
}

func matchConsistentClock(recAt, now time.Time, extraLoc *time.Location, pred func(recT, liveT time.Time) bool) bool {
	if pred(recAt.UTC(), now.UTC()) {
		return true
	}
	recLoc := recAt.Location()
	if recLoc != nil && recLoc != time.UTC {
		if pred(recAt.In(recLoc), now.In(recLoc)) {
			return true
		}
	}
	if extraLoc != nil && extraLoc != time.UTC && extraLoc != recLoc {
		if pred(recAt.In(extraLoc), now.In(extraLoc)) {
			return true
		}
	}
	for _, loc := range commonUTCOffsets {
		if loc == time.UTC {
			continue
		}
		if pred(recAt.In(loc), now.In(loc)) {
			return true
		}
	}
	if recLoc != now.Location() && pred(recAt, now) {
		return true
	}
	return false
}

// matchOneCommonZone evaluates pred(recAt.In(loc), now.In(loc)) using the same
// single location on both clocks across UTC, recAt.Location(), extraLoc, and
// all standard IANA UTC offsets (-12:00..+14:00, including fractional offsets).
func matchOneCommonZone(recAt, now time.Time, extraLoc *time.Location, pred func(recT, liveT time.Time) bool) bool {
	if pred(recAt.UTC(), now.UTC()) {
		return true
	}
	recLoc := recAt.Location()
	if recLoc != nil && recLoc != time.UTC {
		if pred(recAt.In(recLoc), now.In(recLoc)) {
			return true
		}
	}
	if extraLoc != nil && extraLoc != time.UTC && extraLoc != recLoc {
		if pred(recAt.In(extraLoc), now.In(extraLoc)) {
			return true
		}
	}
	for _, loc := range commonUTCOffsets {
		if loc == time.UTC {
			continue
		}
		if pred(recAt.In(loc), now.In(loc)) {
			return true
		}
	}
	return false
}

func isPlainDateTodayConsistent(recDate, liveDate string, kind plainDateFmt, recAt, now time.Time, extraLoc *time.Location) bool {
	layout := kind.layout()
	if layout == "" {
		return false
	}
	return matchConsistentClock(recAt, now, extraLoc, func(recT, liveT time.Time) bool {
		return strings.EqualFold(recDate, recT.Format(layout)) && strings.EqualFold(liveDate, liveT.Format(layout))
	})
}

var additionalNumericDateLayouts = [9]string{
	"1/2/2006",
	"01/02/2006",
	"2/1/2006",
	"2-1-2006",
	"02-01-2006",
	"2006/01/02",
	"2006/1/2",
	"2.1.2006",
	"2006.1.2",
}

type calendarYMD struct {
	y int
	m time.Month
	d int
}

type calendarYMDPair struct {
	rec  calendarYMD
	live calendarYMD
}

// collectConsistentClockDayPairs returns the deduplicated set of
// (recDay, liveDay) calendar dates observed across UTC, recAt's zone,
// extraLoc, and all commonUTCOffsets (at most a handful of distinct pairs).
func collectConsistentClockDayPairs(recAt, now time.Time, extraLoc *time.Location) []calendarYMDPair {
	if recAt.IsZero() || now.IsZero() {
		return nil
	}
	var pairs [8]calendarYMDPair
	n := 0
	add := func(recT, liveT time.Time) {
		p := calendarYMDPair{
			rec:  calendarYMD{recT.Year(), recT.Month(), recT.Day()},
			live: calendarYMD{liveT.Year(), liveT.Month(), liveT.Day()},
		}
		for i := 0; i < n; i++ {
			if pairs[i] == p {
				return
			}
		}
		if n < len(pairs) {
			pairs[n] = p
			n++
		}
	}
	add(recAt.UTC(), now.UTC())
	recLoc := recAt.Location()
	if recLoc != nil && recLoc != time.UTC {
		add(recAt.In(recLoc), now.In(recLoc))
	}
	if extraLoc != nil && extraLoc != time.UTC && extraLoc != recLoc {
		add(recAt.In(extraLoc), now.In(extraLoc))
	}
	for _, loc := range commonUTCOffsets {
		if loc == time.UTC {
			continue
		}
		add(recAt.In(loc), now.In(loc))
	}
	if recLoc != now.Location() {
		add(recAt, now)
	}
	out := make([]calendarYMDPair, n)
	copy(out, pairs[:n])
	return out
}

type todayDatePairKey struct {
	rec  string
	live string
}

type todayDatePairCache struct {
	ready     bool
	recAt     time.Time
	now       time.Time
	extraLoc  *time.Location
	fieldName string
	dayPairs  []calendarYMDPair
	pairs     map[todayDatePairKey]struct{}
	recToLive map[string][]string
}

var plainDateTodayLayouts = [6]string{
	"2006-01-02",
	"02/01/2006",
	"2006.01.02",
	"02.01.2006",
	"02-Jan-2006",
	"2006-Jan-02",
}

func (c *todayDatePairCache) init() {
	c.ready = true
	dayPairs := collectConsistentClockDayPairs(c.recAt, c.now, c.extraLoc)
	if len(dayPairs) == 0 {
		return
	}
	c.dayPairs = dayPairs
	allowCompact := !isNonCalendarFieldName(c.fieldName)
	c.pairs = make(map[todayDatePairKey]struct{}, len(dayPairs)*16)
	c.recToLive = make(map[string][]string, len(dayPairs)*16)
	addPair := func(rs, ls string) {
		k := todayDatePairKey{rec: rs, live: ls}
		if _, dup := c.pairs[k]; dup {
			return
		}
		c.pairs[k] = struct{}{}
		c.recToLive[rs] = append(c.recToLive[rs], ls)
	}
	for _, dp := range dayPairs {
		rt := time.Date(dp.rec.y, dp.rec.m, dp.rec.d, 0, 0, 0, 0, time.UTC)
		lt := time.Date(dp.live.y, dp.live.m, dp.live.d, 0, 0, 0, 0, time.UTC)
		for _, layout := range plainDateTodayLayouts {
			addPair(strings.ToLower(rt.Format(layout)), strings.ToLower(lt.Format(layout)))
		}
		if allowCompact {
			addPair(rt.Format("20060102"), lt.Format("20060102"))
		}
		for _, layout := range additionalNumericDateLayouts {
			addPair(rt.Format(layout), lt.Format(layout))
		}
	}
}

func (c *todayDatePairCache) matchPair(recVal, liveVal string) bool {
	if c.recAt.IsZero() || c.now.IsZero() || len(recVal) < 8 || len(liveVal) < 8 || len(recVal) > maxExtraDateFormLen || len(liveVal) > maxExtraDateFormLen {
		return false
	}
	if !c.ready {
		c.init()
	}
	if len(c.dayPairs) == 0 {
		return false
	}
	if matchExtraDateFormTodayPair(recVal, liveVal, c.dayPairs) ||
		matchExtraDateFormCurrentHourPair(recVal, liveVal, c.recAt, c.now, c.extraLoc) {
		return true
	}
	if len(recVal) > 11 || len(liveVal) > 11 || !isASCIIDigitByte(recVal[0]) || !isASCIIDigitByte(liveVal[0]) {
		return false
	}
	if len(c.pairs) == 0 {
		return false
	}
	_, ok := c.pairs[todayDatePairKey{rec: strings.ToLower(recVal), live: strings.ToLower(liveVal)}]
	return ok
}

func (c *todayDatePairCache) matchEmbedded(sub, otherVal string) bool {
	if c.recAt.IsZero() || c.now.IsZero() || len(sub) < 8 || len(sub) > maxExtraDateFormLen {
		return false
	}
	if !c.ready {
		c.init()
	}
	if len(c.dayPairs) == 0 {
		return false
	}
	if isExtraDateForm(sub) {
		return matchExtraDateFormEmbeddedToday(sub, otherVal, c.dayPairs, c.recAt, c.now, c.extraLoc)
	}
	if len(sub) > 11 || !isASCIIDigitByte(sub[0]) {
		return false
	}
	lives := c.recToLive[strings.ToLower(sub)]
	for _, lv := range lives {
		if containsBoundedDateToken(otherVal, lv, true) {
			return true
		}
	}
	return false
}

// isBothNearOwnClockTimestampPair reports whether recVal and liveVal parse as
// timestamps of the exact same format (excluding plain calendar dates and
// midnight-only dates) that are BOTH within the 10 s clock tolerance
// (DefaultOffsetTolerance, or opts.ClockWindow if tighter) of their own clocks
// (opts.RecordedAt and opts.Now). Fixed past/future timestamps and booking
// dates are outside the 10 s window and stay refused.
func isBothNearOwnClockTimestampPair(recVal, liveVal string, opts Options) bool {
	if opts.RecordedAt.IsZero() || recVal == "" || liveVal == "" || recVal == liveVal {
		return false
	}
	if len(recVal) > maxTimestampLen || len(liveVal) > maxTimestampLen {
		return false
	}
	if plainDateKind(recVal) != plainDateNone || plainDateKind(liveVal) != plainDateNone {
		return false
	}
	origNowLoc := time.Local
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		origNowLoc = now.Location()
	}
	tol := DefaultOffsetTolerance
	if opts.ClockWindow > 0 && opts.ClockWindow < tol {
		tol = opts.ClockWindow
	}
	bothNear := func(rt, lt time.Time) bool {
		if isMidnightTime(rt) || isMidnightTime(lt) {
			return false
		}
		return withinDuration(rt.Sub(opts.RecordedAt), tol) && withinDuration(lt.Sub(now), tol)
	}
	if isNaiveDateTimeCandidate(recVal) && isNaiveDateTimeCandidate(liveVal) {
		for _, loc := range candidateTimezonesWithOffsets(opts.RecordedAt.Location(), origNowLoc) {
			rt, rfmt := parseTimestamp(recVal, loc)
			lt, lfmt := parseTimestamp(liveVal, loc)
			if rfmt == tsFormatNone || rfmt != lfmt {
				continue
			}
			if bothNear(rt, lt) {
				return true
			}
		}
		return false
	}
	rt, rfmt := parseTimestamp(recVal, time.UTC)
	lt, lfmt := parseTimestamp(liveVal, time.UTC)
	if rfmt == tsFormatNone || rfmt != lfmt {
		return false
	}
	return bothNear(rt, lt)
}

// isBothTodayPlainDatePair reports whether recVal and liveVal share a valid
// plain calendar date format and equal today of opts.RecordedAt and now under
// one consistent timezone. Compact YYYYMMDD dates are excluded for non-calendar
// field names.
func isBothTodayPlainDatePair(recVal, liveVal string, opts Options) bool {
	if opts.RecordedAt.IsZero() || len(recVal) < 8 || len(liveVal) < 8 || len(recVal) > maxExtraDateFormLen || len(liveVal) > maxExtraDateFormLen {
		return false
	}
	origNowLoc := time.Local
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		origNowLoc = now.Location()
	}
	dayPairs := collectConsistentClockDayPairs(opts.RecordedAt, now, origNowLoc)
	if len(dayPairs) == 0 {
		return false
	}
	if matchExtraDateFormTodayPair(recVal, liveVal, dayPairs) ||
		matchExtraDateFormCurrentHourPair(recVal, liveVal, opts.RecordedAt, now, origNowLoc) {
		return true
	}
	if len(recVal) > 11 || len(liveVal) > 11 {
		return false
	}
	recDK := plainDateKind(recVal)
	liveDK := plainDateKind(liveVal)
	if recDK != plainDateNone && recDK == liveDK {
		if recDK == plainDateCompact && isNonCalendarFieldName(opts.FieldName) {
			return false
		}
		if layout := recDK.layout(); layout != "" {
			for _, dp := range dayPairs {
				rt := time.Date(dp.rec.y, dp.rec.m, dp.rec.d, 0, 0, 0, 0, time.UTC)
				lt := time.Date(dp.live.y, dp.live.m, dp.live.d, 0, 0, 0, 0, time.UTC)
				if strings.EqualFold(recVal, rt.Format(layout)) && strings.EqualFold(liveVal, lt.Format(layout)) {
					return true
				}
			}
		}
		// Only 02/01/2006 (plainDateDMY) overlaps with additionalNumericDateLayouts
		// (US 01/02/2006 when day <= 12).
		if recDK != plainDateDMY {
			return false
		}
	}
	if !isAdditionalNumericDate(recVal) || !isAdditionalNumericDate(liveVal) {
		return false
	}
	for _, dp := range dayPairs {
		rt := time.Date(dp.rec.y, dp.rec.m, dp.rec.d, 0, 0, 0, 0, time.UTC)
		lt := time.Date(dp.live.y, dp.live.m, dp.live.d, 0, 0, 0, 0, time.UTC)
		for _, layout := range additionalNumericDateLayouts {
			if recVal == rt.Format(layout) && liveVal == lt.Format(layout) {
				return true
			}
		}
	}
	return false
}

func parseCompactCalendarDate(s string) (time.Time, bool) {
	if len(s) != 8 || !isAllDigits(s) {
		return time.Time{}, false
	}
	y := int(s[0]-'0')*1000 + int(s[1]-'0')*100 + int(s[2]-'0')*10 + int(s[3]-'0')
	m := int(s[4]-'0')*10 + int(s[5]-'0')
	d := int(s[6]-'0')*10 + int(s[7]-'0')
	if !isValidCalendarYMD(y, m, d) {
		return time.Time{}, false
	}
	return time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC), true
}

func parseCompactDateHour(s string) (time.Time, bool) {
	if len(s) != 10 || !isAllDigits(s) {
		return time.Time{}, false
	}
	y := int(s[0]-'0')*1000 + int(s[1]-'0')*100 + int(s[2]-'0')*10 + int(s[3]-'0')
	m := int(s[4]-'0')*10 + int(s[5]-'0')
	d := int(s[6]-'0')*10 + int(s[7]-'0')
	h := int(s[8]-'0')*10 + int(s[9]-'0')
	if y < 1970 || y > 2100 || m < 1 || m > 12 || d < 1 || d > daysInCalendarMonth(y, m) || h < 0 || h > 23 {
		return time.Time{}, false
	}
	return time.Date(y, time.Month(m), d, h, 0, 0, 0, time.UTC), true
}

func isCompactDateHourWithinWindow(s string, clock time.Time, maxWindow time.Duration) bool {
	if clock.IsZero() {
		return false
	}
	dt, ok := parseCompactDateHour(s)
	if !ok {
		return false
	}
	cu := clock.UTC()
	clockHour := time.Date(cu.Year(), cu.Month(), cu.Day(), cu.Hour(), 0, 0, 0, time.UTC)
	return withinDuration(dt.Sub(clockHour), maxWindow)
}

func clockTruncHourUTC(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), 0, 0, 0, time.UTC)
}

func isCompactDateHourCurrentConsistent(recVal, liveVal string, recAt, now time.Time, extraLoc *time.Location) bool {
	recH, ok1 := parseCompactDateHour(recVal)
	liveH, ok2 := parseCompactDateHour(liveVal)
	if !ok1 || !ok2 || recAt.IsZero() || now.IsZero() {
		return false
	}
	return matchConsistentClock(recAt, now, extraLoc, func(recT, liveT time.Time) bool {
		return clockTruncHourUTC(recT).Equal(recH) && clockTruncHourUTC(liveT).Equal(liveH)
	})
}

func isCompactDateHourSameOffsetConsistent(recVal, liveVal string, recAt, now time.Time, extraLoc *time.Location) bool {
	recH, ok1 := parseCompactDateHour(recVal)
	liveH, ok2 := parseCompactDateHour(liveVal)
	if !ok1 || !ok2 || recAt.IsZero() || now.IsZero() {
		return false
	}
	return matchConsistentClock(recAt, now, extraLoc, func(recT, liveT time.Time) bool {
		rClockH := clockTruncHourUTC(recT)
		lClockH := clockTruncHourUTC(liveT)
		if rClockH.Equal(lClockH) {
			return false
		}
		rOff := recH.Sub(rClockH)
		lOff := liveH.Sub(lClockH)
		return rOff == lOff && withinDuration(rOff, MaxRelativeTimeOffset)
	})
}

func isCompactDateWithinWindow(s string, clock time.Time, maxWindow time.Duration) bool {
	if clock.IsZero() {
		return false
	}
	dt, ok := parseCompactCalendarDate(s)
	if !ok {
		return false
	}
	cu := clock.UTC()
	clockDay := time.Date(cu.Year(), cu.Month(), cu.Day(), 0, 0, 0, 0, time.UTC)
	return withinDuration(dt.Sub(clockDay), maxWindow)
}

func isCompactYearMonthWithinWindow(s string, clock time.Time, maxMonths int) bool {
	if clock.IsZero() {
		return false
	}
	y, m, ok := parseCompactYearMonth(s)
	if !ok {
		return false
	}
	cu := clock.UTC()
	diff := (y*12 + m - 1) - (cu.Year()*12 + int(cu.Month()) - 1)
	return diff >= -maxMonths && diff <= maxMonths
}

// isRecentCompactDatePair reports whether recVal and liveVal are two valid
// YYYYMMDD calendar dates each within 400 days of their own clock (RecordedAt
// and Now), for every field name not excluded as a non-calendar field.
func isRecentCompactDatePair(recVal, liveVal string, opts Options) bool {
	if len(recVal) != 8 || len(liveVal) != 8 || opts.RecordedAt.IsZero() {
		return false
	}
	if !isAllDigits(recVal) || !isAllDigits(liveVal) {
		return false
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if !isCompactDateWithinWindow(recVal, opts.RecordedAt, MaxRelativeTimeOffset) ||
		!isCompactDateWithinWindow(liveVal, now, MaxRelativeTimeOffset) {
		return false
	}
	return !isNonCalendarFieldName(opts.FieldName)
}

// isRecentCompactDateHourPair reports whether recVal and liveVal are two valid
// YYYYMMDDHH calendar hour numbers each within 400 days of their own clock
// (RecordedAt and Now), for every field name not excluded as a non-calendar field.
func isRecentCompactDateHourPair(recVal, liveVal string, opts Options) bool {
	if len(recVal) != 10 || len(liveVal) != 10 || opts.RecordedAt.IsZero() {
		return false
	}
	if !isAllDigits(recVal) || !isAllDigits(liveVal) {
		return false
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if !isCompactDateHourWithinWindow(recVal, opts.RecordedAt, MaxRelativeTimeOffset) ||
		!isCompactDateHourWithinWindow(liveVal, now, MaxRelativeTimeOffset) {
		return false
	}
	return !isNonCalendarFieldName(opts.FieldName)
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
	y := int(s[0]-'0')*1000 + int(s[1]-'0')*100 + int(s[2]-'0')*10 + int(s[3]-'0')
	if y < 1900 || y > 2150 {
		return 0, false
	}
	return y, true
}

func parseCompactYearMonth(s string) (year, month int, ok bool) {
	if len(s) != 6 || !isAllDigits(s) {
		return 0, 0, false
	}
	y := int(s[0]-'0')*1000 + int(s[1]-'0')*100 + int(s[2]-'0')*10 + int(s[3]-'0')
	m := int(s[4]-'0')*10 + int(s[5]-'0')
	if y < 1900 || y > 2150 || m < 1 || m > 12 {
		return 0, 0, false
	}
	return y, m, true
}

func parseCompactYearWeek(s string) (year, week int, ok bool) {
	if len(s) != 6 || !isAllDigits(s) {
		return 0, 0, false
	}
	y := int(s[0]-'0')*1000 + int(s[1]-'0')*100 + int(s[2]-'0')*10 + int(s[3]-'0')
	w := int(s[4]-'0')*10 + int(s[5]-'0')
	if y < 1900 || y > 2150 || w < 0 || w > 53 {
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
	y := int(s[0]-'0')*1000 + int(s[1]-'0')*100 + int(s[2]-'0')*10 + int(s[3]-'0')
	if y < 1900 || y > 2150 {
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
	y := int(s[0]-'0')*1000 + int(s[1]-'0')*100 + int(s[2]-'0')*10 + int(s[3]-'0')
	w := int(s[wPos+1]-'0')*10 + int(s[wPos+2]-'0')
	if y < 1900 || y > 2150 || w < 0 || w > 53 {
		return 0, 0, 0, 0, false
	}
	return y, w, sep, wChar, true
}

func parseBareCalendarInt(s string, minVal, maxVal int) (int, bool) {
	if len(s) < 1 || len(s) > 2 || !isAllDigits(s) {
		return 0, false
	}
	v := 0
	for i := 0; i < len(s); i++ {
		v = v*10 + int(s[i]-'0')
	}
	if v < minVal || v > maxVal {
		return 0, false
	}
	return v, true
}

type bareQuarterStyle uint8

const (
	bareQuarterNone bareQuarterStyle = iota
	bareQuarterDigit
	bareQuarterUpperQ
	bareQuarterLowerQ
)

func parseBareQuarter(s string) (int, bareQuarterStyle) {
	if len(s) == 1 && s[0] >= '1' && s[0] <= '4' {
		return int(s[0] - '0'), bareQuarterDigit
	}
	if len(s) == 2 && s[1] >= '1' && s[1] <= '4' {
		if s[0] == 'Q' {
			return int(s[1] - '0'), bareQuarterUpperQ
		}
		if s[0] == 'q' {
			return int(s[1] - '0'), bareQuarterLowerQ
		}
	}
	return 0, bareQuarterNone
}

type monthNameStyle uint8

const (
	monthStyleNone monthNameStyle = iota
	monthStyleFull
	monthStyleAbbrev
	monthStyleMayBoth
)

type monthCaseStyle uint8

const (
	monthCaseNone monthCaseStyle = iota
	monthCaseTitle
	monthCaseLower
	monthCaseUpper
)

// parseEnglishMonthName parses a full or 3-letter English month name with zero
// allocations and reports its month (1..12), length style, and casing style.
func parseEnglishMonthName(s string) (int, monthNameStyle, monthCaseStyle, bool) {
	n := len(s)
	if n < 3 || n > 9 {
		return 0, monthStyleNone, monthCaseNone, false
	}
	allLower, allUpper := true, true
	titleCase := s[0] >= 'A' && s[0] <= 'Z'
	var low [9]byte
	for i := 0; i < n; i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			allUpper = false
			low[i] = c
		} else if c >= 'A' && c <= 'Z' {
			allLower = false
			if i > 0 {
				titleCase = false
			}
			low[i] = c + ('a' - 'A')
		} else {
			return 0, monthStyleNone, monthCaseNone, false
		}
	}
	var cs monthCaseStyle
	switch {
	case allLower:
		cs = monthCaseLower
	case allUpper:
		cs = monthCaseUpper
	case titleCase:
		cs = monthCaseTitle
	default:
		return 0, monthStyleNone, monthCaseNone, false
	}
	switch string(low[:n]) {
	case "jan":
		return 1, monthStyleAbbrev, cs, true
	case "feb":
		return 2, monthStyleAbbrev, cs, true
	case "mar":
		return 3, monthStyleAbbrev, cs, true
	case "apr":
		return 4, monthStyleAbbrev, cs, true
	case "may":
		return 5, monthStyleMayBoth, cs, true
	case "jun":
		return 6, monthStyleAbbrev, cs, true
	case "jul":
		return 7, monthStyleAbbrev, cs, true
	case "aug":
		return 8, monthStyleAbbrev, cs, true
	case "sep":
		return 9, monthStyleAbbrev, cs, true
	case "oct":
		return 10, monthStyleAbbrev, cs, true
	case "nov":
		return 11, monthStyleAbbrev, cs, true
	case "dec":
		return 12, monthStyleAbbrev, cs, true
	case "january":
		return 1, monthStyleFull, cs, true
	case "february":
		return 2, monthStyleFull, cs, true
	case "march":
		return 3, monthStyleFull, cs, true
	case "april":
		return 4, monthStyleFull, cs, true
	case "june":
		return 6, monthStyleFull, cs, true
	case "july":
		return 7, monthStyleFull, cs, true
	case "august":
		return 8, monthStyleFull, cs, true
	case "september":
		return 9, monthStyleFull, cs, true
	case "october":
		return 10, monthStyleFull, cs, true
	case "november":
		return 11, monthStyleFull, cs, true
	case "december":
		return 12, monthStyleFull, cs, true
	default:
		return 0, monthStyleNone, monthCaseNone, false
	}
}

type weekdayNameStyle uint8

const (
	weekdayStyleNone weekdayNameStyle = iota
	weekdayStyleFull
	weekdayStyleAbbrev
)

// parseEnglishWeekdayName parses a full or 3-letter English weekday name with
// zero allocations and reports its time.Weekday, length style, and casing style.
func parseEnglishWeekdayName(s string) (time.Weekday, weekdayNameStyle, monthCaseStyle, bool) {
	n := len(s)
	if n < 3 || n > 9 {
		return 0, weekdayStyleNone, monthCaseNone, false
	}
	allLower, allUpper := true, true
	titleCase := s[0] >= 'A' && s[0] <= 'Z'
	var low [9]byte
	for i := 0; i < n; i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			allUpper = false
			low[i] = c
		} else if c >= 'A' && c <= 'Z' {
			allLower = false
			if i > 0 {
				titleCase = false
			}
			low[i] = c + ('a' - 'A')
		} else {
			return 0, weekdayStyleNone, monthCaseNone, false
		}
	}
	var cs monthCaseStyle
	switch {
	case allLower:
		cs = monthCaseLower
	case allUpper:
		cs = monthCaseUpper
	case titleCase:
		cs = monthCaseTitle
	default:
		return 0, weekdayStyleNone, monthCaseNone, false
	}
	switch string(low[:n]) {
	case "sun":
		return time.Sunday, weekdayStyleAbbrev, cs, true
	case "mon":
		return time.Monday, weekdayStyleAbbrev, cs, true
	case "tue":
		return time.Tuesday, weekdayStyleAbbrev, cs, true
	case "wed":
		return time.Wednesday, weekdayStyleAbbrev, cs, true
	case "thu":
		return time.Thursday, weekdayStyleAbbrev, cs, true
	case "fri":
		return time.Friday, weekdayStyleAbbrev, cs, true
	case "sat":
		return time.Saturday, weekdayStyleAbbrev, cs, true
	case "sunday":
		return time.Sunday, weekdayStyleFull, cs, true
	case "monday":
		return time.Monday, weekdayStyleFull, cs, true
	case "tuesday":
		return time.Tuesday, weekdayStyleFull, cs, true
	case "wednesday":
		return time.Wednesday, weekdayStyleFull, cs, true
	case "thursday":
		return time.Thursday, weekdayStyleFull, cs, true
	case "friday":
		return time.Friday, weekdayStyleFull, cs, true
	case "saturday":
		return time.Saturday, weekdayStyleFull, cs, true
	default:
		return 0, weekdayStyleNone, monthCaseNone, false
	}
}

func matchWeekdayNumberPair(recWD, liveWD time.Weekday, rw, lw int) bool {
	if recWD == liveWD {
		return false
	}
	rSun0, lSun0 := int(recWD), int(liveWD)
	// 0..6, Sunday = 0 .. Saturday = 6 (Go, JS, PG EXTRACT(DOW), SQLite %w).
	if rw == rSun0 && lw == lSun0 {
		return true
	}
	// 1..7, Sunday = 1 .. Saturday = 7 (MySQL DAYOFWEEK, Oracle, SQL Server).
	if rw == rSun0+1 && lw == lSun0+1 {
		return true
	}
	rMon0, lMon0 := (rSun0+6)%7, (lSun0+6)%7
	// 0..6, Monday = 0 .. Sunday = 6 (Python weekday(), MySQL WEEKDAY()).
	if rw == rMon0 && lw == lMon0 {
		return true
	}
	// 1..7, Monday = 1 .. Sunday = 7 (ISO-8601, Java DayOfWeek, PG ISODOW).
	if rw == rMon0+1 && lw == lMon0+1 {
		return true
	}
	return false
}

func isCalendarUnitWord(w string) bool {
	switch w {
	case "year", "quarter", "qtr", "month", "mm", "week", "day", "dd", "mday", "date", "period":
		return true
	}
	return false
}

func isClockSubUnitWord(w string) bool {
	switch w {
	case "weekday", "dayofweek", "dow", "isodow", "wday",
		"hour", "hourofday", "minute", "minuteofhour":
		return true
	}
	return false
}

func isClockSubUnitDisqualifier(w string) bool {
	switch w {
	case "price", "cost", "amount", "total", "limit", "count", "rate", "qty", "max", "min",
		"avg", "average", "sum", "mean", "median", "std", "stddev", "per",
		"duration", "elapsed", "latency", "timeout", "ttl", "delay", "wait",
		"backoff", "interval", "retry", "cooldown", "lease", "lock", "keepalive",
		"work", "worked", "billable", "billed", "overtime", "labor", "labour",
		"credit", "paid", "unpaid", "free", "remaining", "left", "used", "spent":
		return true
	}
	return false
}

func hasClockSubUnitDisqualifier(words []string, prefixEnd int) bool {
	for _, w := range words[:prefixEnd] {
		if isClockSubUnitDisqualifier(w) {
			return true
		}
	}
	return false
}

func isHourShortPrefix(w string) bool {
	if isCalendarShortUnitPrefix(w) {
		return true
	}
	switch w {
	case "clock", "extract", "stat", "stats", "hit", "hits", "metric",
		"log", "req", "request", "call", "query", "ts", "time", "record", "recorded":
		return true
	}
	return false
}

func stripBalancedOuterParens(s string) string {
	s = strings.TrimSpace(s)
	for len(s) >= 2 && s[0] == '(' && s[len(s)-1] == ')' {
		depth := 1
		var quote byte
		balanced := true
		for i := 1; i < len(s)-1; i++ {
			c := s[i]
			if quote != 0 {
				if c == '\\' && i+1 < len(s)-1 {
					i++
					continue
				}
				if c == quote {
					quote = 0
				}
				continue
			}
			switch c {
			case '\'', '"', '`':
				quote = c
			case '(':
				depth++
			case ')':
				depth--
				if depth <= 0 {
					balanced = false
				}
			}
			if !balanced {
				break
			}
		}
		if !balanced || quote != 0 || depth != 1 {
			break
		}
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

func isSQLFuncNameByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '.'
}

func isBalancedSingleSQLCall(s string, open int) bool {
	if open <= 0 || !strings.HasSuffix(s, ")") {
		return false
	}
	fn := strings.TrimSpace(s[:open])
	if fn == "" {
		return false
	}
	for i := 0; i < len(fn); i++ {
		if !isSQLFuncNameByte(fn[i]) {
			return false
		}
	}
	depth := 1
	var quote byte
	for i := open + 1; i < len(s)-1; i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(s)-1 {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"', '`':
			quote = c
		case '(':
			depth++
		case ')':
			depth--
			if depth <= 0 {
				return false
			}
		}
	}
	return quote == 0 && depth == 1
}

func extractSQLCalendarUnit(fieldName string) (bareCalendarUnit, bool) {
	s := stripBalancedOuterParens(fieldName)
	open := strings.IndexByte(s, '(')
	if !isBalancedSingleSQLCall(s, open) {
		return bareCalendarUnitNone, false
	}
	fn := strings.ToLower(strings.TrimSpace(s[:open]))
	inner := strings.TrimSpace(s[open+1 : len(s)-1])
	if inner == "" {
		return bareCalendarUnitNone, false
	}
	mapUnit := func(u string) (bareCalendarUnit, bool) {
		switch strings.ToLower(strings.Trim(strings.TrimSpace(u), "'\"`")) {
		case "month", "mon":
			return bareCalendarUnitMonth, true
		case "day", "dayofmonth":
			return bareCalendarUnitDay, true
		case "week", "weekofyear":
			return bareCalendarUnitWeek, true
		case "quarter":
			return bareCalendarUnitQuarter, true
		case "dow", "isodow", "weekday", "dayofweek", "wday":
			return bareCalendarUnitWeekday, true
		case "hour":
			return bareCalendarUnitHour, true
		case "minute":
			return bareCalendarUnitMinute, true
		}
		return bareCalendarUnitNone, false
	}
	switch fn {
	case "extract":
		fields := strings.Fields(inner)
		if len(fields) >= 3 && strings.EqualFold(fields[1], "from") {
			return mapUnit(fields[0])
		}
		return bareCalendarUnitNone, false
	case "date_part", "datepart":
		if arg, _, ok := strings.Cut(inner, ","); ok {
			return mapUnit(arg)
		}
		return bareCalendarUnitNone, false
	case "month":
		return bareCalendarUnitMonth, true
	case "day", "dayofmonth":
		return bareCalendarUnitDay, true
	case "week", "weekofyear":
		return bareCalendarUnitWeek, true
	case "quarter":
		return bareCalendarUnitQuarter, true
	case "dayofweek", "weekday":
		return bareCalendarUnitWeekday, true
	case "hour":
		return bareCalendarUnitHour, true
	case "minute":
		return bareCalendarUnitMinute, true
	}
	return bareCalendarUnitNone, false
}

// isNonCalendarFieldName reports whether fieldName denotes a price, cost,
// amount, total, limit, max, min, count, rate, qty, "per" before a calendar
// unit, or an identifier ending in id, no, or number, where calendar period
// and compact-date rules do not apply. A calendar unit directly before
// "id"/"no"/"number" (e.g. month_id, period_id, monthNumber, week_no), a clock
// sub-unit directly before "no"/"number" (e.g. hour_no, weekday_number), or a
// calendar unit as the last word after a metric qualifier (e.g. maxYear,
// minMonth, rate_month, price_month, cost_month) remains a calendar field
// unless another disqualifier such as "per" before a calendar unit applies.
func isNonCalendarFieldName(fieldName string) bool {
	if strings.ContainsAny(fieldName, "()") {
		if _, ok := extractSQLCalendarUnit(fieldName); ok {
			return false
		}
	}
	leaf := leafFieldName(fieldName)
	if leaf == "" {
		return false
	}
	words := splitIdentifierWords(leaf)
	if len(words) == 0 {
		return false
	}
	last := words[len(words)-1]
	switch last {
	case "id":
		if len(words) < 2 || !isCalendarUnitWord(words[len(words)-2]) {
			return true
		}
	case "no", "number":
		if len(words) < 2 || (!isCalendarUnitWord(words[len(words)-2]) && !isClockSubUnitWord(words[len(words)-2])) {
			return true
		}
	}
	for i, w := range words {
		switch w {
		case "price", "cost", "amount", "total", "limit", "count", "rate", "qty", "max", "min":
			if !isCalendarUnitWord(last) {
				return true
			}
		case "per":
			if i+1 < len(words) && isCalendarUnitWord(words[i+1]) {
				return true
			}
		}
	}
	return false
}

type bareCalendarUnit uint8

const (
	bareCalendarUnitNone bareCalendarUnit = iota
	bareCalendarUnitMonth
	bareCalendarUnitDay
	bareCalendarUnitWeek
	bareCalendarUnitQuarter
	bareCalendarUnitWeekday
	bareCalendarUnitHour
	bareCalendarUnitMinute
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
	if strings.ContainsAny(fieldName, "()") {
		if u, ok := extractSQLCalendarUnit(fieldName); ok {
			return u
		}
		stripped := stripBalancedOuterParens(fieldName)
		if !strings.ContainsAny(stripped, "()") {
			return bareCalendarUnitFromWords(stripped)
		}
		open := strings.IndexByte(stripped, '(')
		if !isBalancedSingleSQLCall(stripped, open) {
			return bareCalendarUnitNone
		}
		// Unknown single SQL function calls (e.g. MAX(month)) fall back to the
		// legacy month/day/week/quarter word rules only, never matching clock
		// sub-units (weekday/hour/minute) or multi-expression SQL arithmetic.
		u := bareCalendarUnitFromWords(fieldName)
		switch u {
		case bareCalendarUnitMonth, bareCalendarUnitDay, bareCalendarUnitWeek, bareCalendarUnitQuarter:
			return u
		}
		return bareCalendarUnitNone
	}
	return bareCalendarUnitFromWords(fieldName)
}

func bareCalendarUnitFromWords(fieldName string) bareCalendarUnit {
	if isNonCalendarFieldName(fieldName) {
		return bareCalendarUnitNone
	}
	leaf := leafFieldName(fieldName)
	if leaf == "" {
		return bareCalendarUnitNone
	}
	words := splitIdentifierWords(leaf)
	if len(words) == 0 {
		return bareCalendarUnitNone
	}
	n := len(words)
	effLen := n
	if effLen >= 2 && isCalendarIndexSuffix(words[effLen-1]) {
		effLen--
	}
	// Strip trailing "iso" qualifier on weekday names (e.g. dayOfWeekIso,
	// day_of_week_iso, weekday_iso, dow_iso).
	if effLen >= 2 && words[effLen-1] == "iso" {
		prev := words[effLen-2]
		if prev == "weekday" || prev == "dayofweek" || prev == "dow" ||
			(effLen >= 4 && words[effLen-4] == "day" && words[effLen-3] == "of" && prev == "week") {
			effLen--
		}
	}
	if effLen >= 3 && words[effLen-2] == "of" {
		switch {
		case words[effLen-3] == "day" && words[effLen-1] == "month":
			return bareCalendarUnitDay
		case words[effLen-3] == "day" && words[effLen-1] == "week":
			if hasClockSubUnitDisqualifier(words, effLen-3) {
				return bareCalendarUnitNone
			}
			return bareCalendarUnitWeekday
		case words[effLen-3] == "day" && words[effLen-1] == "year":
			return bareCalendarUnitNone
		case words[effLen-3] == "month" && words[effLen-1] == "year":
			return bareCalendarUnitMonth
		case words[effLen-3] == "week" && words[effLen-1] == "year":
			return bareCalendarUnitWeek
		case (words[effLen-3] == "quarter" || words[effLen-3] == "qtr") && words[effLen-1] == "year":
			return bareCalendarUnitQuarter
		case (words[effLen-3] == "hour" || words[effLen-3] == "hr") && words[effLen-1] == "day":
			if words[effLen-3] == "hr" && effLen > 3 && !isHourShortPrefix(words[effLen-4]) {
				return bareCalendarUnitNone
			}
			if hasClockSubUnitDisqualifier(words, effLen-3) {
				return bareCalendarUnitNone
			}
			return bareCalendarUnitHour
		case words[effLen-3] == "minute" && words[effLen-1] == "hour":
			if hasClockSubUnitDisqualifier(words, effLen-3) {
				return bareCalendarUnitNone
			}
			return bareCalendarUnitMinute
		default:
			return bareCalendarUnitNone
		}
	}
	if effLen >= 2 && words[effLen-2] == "week" && words[effLen-1] == "day" {
		if hasClockSubUnitDisqualifier(words, effLen-2) {
			return bareCalendarUnitNone
		}
		return bareCalendarUnitWeekday
	}
	// Reject weekday compounds in non-trailing positions (e.g. "weekday_flag",
	// "weekday_day") so they never fall through to bareCalendarUnitDay.
	for i, w := range words[:effLen-1] {
		if w == "weekday" || w == "weekdays" {
			return bareCalendarUnitNone
		}
		if w == "week" && i+1 < effLen-1 && words[i+1] == "day" {
			return bareCalendarUnitNone
		}
	}
	unitIdx := effLen - 1
	if effLen >= 2 {
		switch words[effLen-1] {
		case "bucket", "slot":
			if words[effLen-2] == "hour" || words[effLen-2] == "minute" {
				unitIdx = effLen - 2
			}
		case "window":
			if words[effLen-2] == "minute" {
				unitIdx = effLen - 2
			}
		case "start", "utc":
			if words[effLen-2] == "hour" {
				unitIdx = effLen - 2
			}
		}
	}
	last := words[unitIdx]
	switch last {
	case "month":
		return bareCalendarUnitMonth
	case "day", "mday":
		return bareCalendarUnitDay
	case "week":
		return bareCalendarUnitWeek
	case "quarter", "qtr":
		return bareCalendarUnitQuarter
	case "weekday", "dayofweek", "dow", "isodow", "wday":
		if hasClockSubUnitDisqualifier(words, unitIdx) {
			return bareCalendarUnitNone
		}
		return bareCalendarUnitWeekday
	case "hour", "hourofday":
		if hasClockSubUnitDisqualifier(words, unitIdx) {
			return bareCalendarUnitNone
		}
		return bareCalendarUnitHour
	case "hr":
		if effLen == n && (n == 1 || isHourShortPrefix(words[n-2])) {
			if hasClockSubUnitDisqualifier(words, unitIdx) {
				return bareCalendarUnitNone
			}
			return bareCalendarUnitHour
		}
	case "minute", "minuteofhour":
		if hasClockSubUnitDisqualifier(words, unitIdx) {
			return bareCalendarUnitNone
		}
		return bareCalendarUnitMinute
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

func calendarYearWeek(t time.Time) (int, int) {
	jan1 := time.Date(t.Year(), time.January, 1, 0, 0, 0, 0, time.UTC)
	return t.Year(), (t.YearDay()+int(jan1.Weekday())-1)/7 + 1
}

type weekConvention uint8

const (
	weekConvISO weekConvention = iota
	weekConvJan1Sunday
	weekConvStrftimeU  // first Sunday starts week 1, days before are week 0
	weekConvMySQLMode0 // YEARWEEK(d, 0): week 0 rolls to previous year's last week
	weekConvStrftimeW  // first Monday starts week 1, days before are week 0
)

var allWeekConventions = [5]weekConvention{
	weekConvISO,
	weekConvJan1Sunday,
	weekConvStrftimeU,
	weekConvMySQLMode0,
	weekConvStrftimeW,
}

func yearWeekInConvention(t time.Time, conv weekConvention) (int, int) {
	switch conv {
	case weekConvISO:
		return t.ISOWeek()
	case weekConvJan1Sunday:
		return calendarYearWeek(t)
	case weekConvStrftimeU:
		return t.Year(), (t.YearDay() + 6 - int(t.Weekday())) / 7
	case weekConvMySQLMode0:
		w := (t.YearDay() + 6 - int(t.Weekday())) / 7
		if w == 0 {
			prevDec31 := time.Date(t.Year()-1, time.December, 31, 0, 0, 0, 0, time.UTC)
			return prevDec31.Year(), (prevDec31.YearDay() + 6 - int(prevDec31.Weekday())) / 7
		}
		return t.Year(), w
	case weekConvStrftimeW:
		monIdx := (int(t.Weekday()) + 6) % 7
		return t.Year(), (t.YearDay() + 6 - monIdx) / 7
	}
	return 0, 0
}

func isFirstWeekOfYear(y, w, clockYear int, conv weekConvention) bool {
	if y != clockYear {
		return false
	}
	if w == 1 {
		return true
	}
	if w == 0 && (conv == weekConvStrftimeU || conv == weekConvStrftimeW) {
		jan1 := time.Date(clockYear, time.January, 1, 0, 0, 0, 0, time.UTC)
		jy, jw := yearWeekInConvention(jan1, conv)
		return jy == clockYear && jw == 0
	}
	return false
}

func isLastWeekOfYear(y, w, clockYear int, conv weekConvention) bool {
	if y != clockYear {
		return false
	}
	if conv == weekConvISO {
		dec28 := time.Date(clockYear, time.December, 28, 0, 0, 0, 0, time.UTC)
		ly, lw := dec28.ISOWeek()
		return ly == y && lw == w
	}
	dec31 := time.Date(clockYear, time.December, 31, 0, 0, 0, 0, time.UTC)
	ly, lw := yearWeekInConvention(dec31, conv)
	return ly == y && lw == w
}

func isCompactYearWeekWithinWindow(s string, clock time.Time, maxWeeks int) bool {
	if clock.IsZero() {
		return false
	}
	y, w, ok := parseCompactYearWeek(s)
	if !ok {
		return false
	}
	cu := clock.UTC()
	for _, conv := range allWeekConventions {
		if w == 0 && (conv == weekConvStrftimeU || conv == weekConvStrftimeW) {
			jan1 := time.Date(y, time.January, 1, 0, 0, 0, 0, time.UTC)
			if withinDuration(jan1.Sub(cu), time.Duration(maxWeeks)*7*24*time.Hour) {
				if sy, sw := yearWeekInConvention(jan1, conv); sy == y && sw == 0 {
					return true
				}
			}
			continue
		}
		curY, curW := yearWeekInConvention(cu, conv)
		est := (y-curY)*52 + (w - curW)
		lo, hi := est-4, est+4
		if lo < -maxWeeks {
			lo = -maxWeeks
		}
		if hi > maxWeeks {
			hi = maxWeeks
		}
		for d := lo; d <= hi; d++ {
			sy, sw := yearWeekInConvention(cu.AddDate(0, 0, d*7), conv)
			if sy == y && sw == w {
				return true
			}
		}
	}
	return false
}

func matchYearWeekPairInConv(recT, liveT time.Time, ry, rw, ly, lw int, conv weekConvention) bool {
	const maxWeekOffset = 60
	rcY, rcW := yearWeekInConvention(recT, conv)
	lcY, lcW := yearWeekInConvention(liveT, conv)
	if rcY == lcY && rcW == lcW {
		return false
	}
	// Rule 1(b): both are the first week or both are the last week of their own clock's year.
	if recT.Year() != liveT.Year() {
		if (isFirstWeekOfYear(ry, rw, recT.Year(), conv) && isFirstWeekOfYear(ly, lw, liveT.Year(), conv)) ||
			(isLastWeekOfYear(ry, rw, recT.Year(), conv) && isLastWeekOfYear(ly, lw, liveT.Year(), conv)) {
			return true
		}
	}
	// Rule 1(a): same week offset within [-60..+60] relative to their own clock.
	est := (ry-rcY)*52 + (rw - rcW)
	lo, hi := est-4, est+4
	if lo < -maxWeekOffset {
		lo = -maxWeekOffset
	}
	if hi > maxWeekOffset {
		hi = maxWeekOffset
	}
	for d := lo; d <= hi; d++ {
		rSy, rSw := yearWeekInConvention(recT.AddDate(0, 0, d*7), conv)
		if rSy != ry || rSw != rw {
			continue
		}
		lSy, lSw := yearWeekInConvention(liveT.AddDate(0, 0, d*7), conv)
		if lSy == ly && lSw == lw {
			return true
		}
	}
	return false
}

func matchBareWeekPairInConv(recT, liveT time.Time, rw, lw int, conv weekConvention) bool {
	const maxWeekOffset = 60
	rcY, rcW := yearWeekInConvention(recT, conv)
	lcY, lcW := yearWeekInConvention(liveT, conv)
	if rcY == lcY && rcW == lcW {
		return false
	}
	// Fast path for offset 0, -1, +1.
	for _, d := range [3]int{0, -1, 1} {
		_, rSw := yearWeekInConvention(recT.AddDate(0, 0, d*7), conv)
		if rSw != rw {
			continue
		}
		_, lSw := yearWeekInConvention(liveT.AddDate(0, 0, d*7), conv)
		if lSw == lw {
			return true
		}
	}
	// Check offsets around rw-rcW, rw-rcW-52, and rw-rcW+52 within [-60..+60].
	base := rw - rcW
	for _, shift := range [3]int{0, -52, 52} {
		est := base + shift
		lo, hi := est-4, est+4
		if lo < -maxWeekOffset {
			lo = -maxWeekOffset
		}
		if hi > maxWeekOffset {
			hi = maxWeekOffset
		}
		for d := lo; d <= hi; d++ {
			if d >= -1 && d <= 1 {
				continue
			}
			_, rSw := yearWeekInConvention(recT.AddDate(0, 0, d*7), conv)
			if rSw != rw {
				continue
			}
			_, lSw := yearWeekInConvention(liveT.AddDate(0, 0, d*7), conv)
			if lSw == lw {
				return true
			}
		}
	}
	// Rule 1(b) for variable-length final week across years (e.g. 52 vs 53).
	if recT.Year() != liveT.Year() {
		if isLastWeekOfYear(recT.Year(), rw, recT.Year(), conv) && isLastWeekOfYear(liveT.Year(), lw, liveT.Year(), conv) {
			return true
		}
	}
	return false
}

// isCalendarPeriodClockPair checks the unified calendar-period rule across
// years, compact/delimited year-months, quarters, weeks (ISO, Jan-1 Sunday,
// MySQL mode 0, Python %U/%W including week 0), English month and weekday
// names, and bare calendar/clock units, respecting non-calendar field
// exclusions and the same-period guard.
func isCalendarPeriodClockPair(recVal, liveVal string, opts Options) bool {
	return matchCalendarPeriodClockPair(recVal, liveVal, opts, true)
}

func hasMixedSingleDigitPadding(recVal, liveVal string, rv, lv int) bool {
	return rv < 10 && lv < 10 && len(recVal) != len(liveVal)
}

func matchWeekdayNumberWithOffset(recT, liveT time.Time, rw, lw int) bool {
	for _, d := range [3]int{0, -1, 1} {
		if matchWeekdayNumberPair(recT.AddDate(0, 0, d).Weekday(), liveT.AddDate(0, 0, d).Weekday(), rw, lw) {
			return true
		}
	}
	return false
}

func isBareDayColumnFieldName(fieldName string) bool {
	s := stripBalancedOuterParens(strings.TrimSpace(fieldName))
	if s == "" || strings.ContainsAny(s, "()") {
		return false
	}
	leaf := leafFieldName(s)
	if leaf == "" {
		return false
	}
	if idx := strings.LastIndexByte(leaf, ':'); idx >= 0 && idx+1 < len(leaf) {
		leaf = leaf[idx+1:]
	}
	words := splitIdentifierWords(leaf)
	return len(words) == 1 && words[0] == "day"
}

func isMinuteBucketFieldName(fieldName string) bool {
	leaf := leafFieldName(fieldName)
	if leaf == "" {
		return false
	}
	for _, w := range splitIdentifierWords(leaf) {
		switch w {
		case "bucket", "slot", "window":
			return true
		}
	}
	return false
}

func matchCalendarPeriodClockPair(recVal, liveVal string, opts Options, includeMinutes bool) bool {
	if opts.RecordedAt.IsZero() {
		return false
	}
	rLen, lLen := len(recVal), len(liveVal)
	if rLen == 0 || lLen == 0 || rLen > 10 || lLen > 10 {
		return false
	}

	origNowLoc := time.Local
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		origNowLoc = now.Location()
	}

	// 0. Compact YYYYMMDDHH hour number (e.g. 2026122310 vs 2026122511) at the
	//    same hour offset (including current hour) in one consistent timezone.
	if rLen == 10 && lLen == 10 && isAllDigits(recVal) && isAllDigits(liveVal) {
		if isNonCalendarFieldName(opts.FieldName) {
			return false
		}
		return isCompactDateHourCurrentConsistent(recVal, liveVal, opts.RecordedAt, now, origNowLoc) ||
			isCompactDateHourSameOffsetConsistent(recVal, liveVal, opts.RecordedAt, now, origNowLoc)
	}

	// 1. 4-digit year ("2026" vs "2027", offset in [-10..+10]).
	if rLen == 4 && lLen == 4 {
		if ry, ok1 := parseCalendarYear(recVal); ok1 {
			if ly, ok2 := parseCalendarYear(liveVal); ok2 {
				if isNonCalendarFieldName(opts.FieldName) {
					return false
				}
				return matchConsistentClock(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
					if recT.Year() == liveT.Year() {
						return false
					}
					off := ry - recT.Year()
					return off >= -10 && off <= 10 && ly-liveT.Year() == off
				})
			}
			return false
		}
	}

	// 2. Compact YYYYMM (offset in [-24..+24] or first/last month of clock year)
	//    and compact YYYYWW (offset in [-60..+60] or first/last week of clock year).
	if rLen == 6 && lLen == 6 && isAllDigits(recVal) && isAllDigits(liveVal) {
		if isNonCalendarFieldName(opts.FieldName) {
			return false
		}
		if ry, rm, ok1 := parseCompactYearMonth(recVal); ok1 {
			if ly, lm, ok2 := parseCompactYearMonth(liveVal); ok2 {
				if matchConsistentClock(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
					rClockYM := recT.Year()*12 + (int(recT.Month()) - 1)
					lClockYM := liveT.Year()*12 + (int(liveT.Month()) - 1)
					if rClockYM == lClockYM {
						return false
					}
					rOff := (ry*12 + rm - 1) - rClockYM
					lOff := (ly*12 + lm - 1) - lClockYM
					if rOff == lOff && rOff >= -24 && rOff <= 24 {
						return true
					}
					if recT.Year() != liveT.Year() {
						if (ry == recT.Year() && rm == 1 && ly == liveT.Year() && lm == 1) ||
							(ry == recT.Year() && rm == 12 && ly == liveT.Year() && lm == 12) {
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
				return matchConsistentClock(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
					for _, conv := range allWeekConventions {
						if matchYearWeekPairInConv(recT, liveT, ry, rw, ly, lw, conv) {
							return true
						}
					}
					return false
				})
			}
		}
		return false
	}

	// 2b. Delimited YYYY-MM / YYYY/MM / YYYY.MM (same offset within 24 months or
	//     first/last month of clock year).
	if rLen == 7 && lLen == 7 {
		if ry, rm, rSep, ok1 := parseYearMonth(recVal); ok1 {
			if ly, lm, lSep, ok2 := parseYearMonth(liveVal); ok2 && rSep == lSep {
				if isNonCalendarFieldName(opts.FieldName) {
					return false
				}
				return matchConsistentClock(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
					rClockYM := recT.Year()*12 + (int(recT.Month()) - 1)
					lClockYM := liveT.Year()*12 + (int(liveT.Month()) - 1)
					if rClockYM == lClockYM {
						return false
					}
					rOff := (ry*12 + rm - 1) - rClockYM
					lOff := (ly*12 + lm - 1) - lClockYM
					if rOff == lOff && rOff >= -24 && rOff <= 24 {
						return true
					}
					if recT.Year() != liveT.Year() {
						if (ry == recT.Year() && rm == 1 && ly == liveT.Year() && lm == 1) ||
							(ry == recT.Year() && rm == 12 && ly == liveT.Year() && lm == 12) {
							return true
						}
					}
					return false
				})
			}
		}
	}

	// 3. Year-quarter ("2026Q4" vs "2027Q1", "2026-Q4" vs "2027-Q1", offset in [-8..+8]
	//    or first/last quarter of clock year).
	if (rLen == 6 || rLen == 7) && rLen == lLen {
		if ry, rq, rSep, rQ, ok1 := parseYearQuarter(recVal); ok1 {
			if ly, lq, lSep, lQ, ok2 := parseYearQuarter(liveVal); ok2 && rSep == lSep && rQ == lQ {
				if isNonCalendarFieldName(opts.FieldName) {
					return false
				}
				return matchConsistentClock(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
					rClockQ := recT.Year()*4 + (int(recT.Month())-1)/3
					lClockQ := liveT.Year()*4 + (int(liveT.Month())-1)/3
					if rClockQ == lClockQ {
						return false
					}
					rOff := (ry*4 + rq - 1) - rClockQ
					lOff := (ly*4 + lq - 1) - lClockQ
					if rOff == lOff && rOff >= -8 && rOff <= 8 {
						return true
					}
					if recT.Year() != liveT.Year() {
						if (ry == recT.Year() && rq == 1 && ly == liveT.Year() && lq == 1) ||
							(ry == recT.Year() && rq == 4 && ly == liveT.Year() && lq == 4) {
							return true
						}
					}
					return false
				})
			}
			return false
		}
	}

	// 3b. Bare labeled quarter ("Q4" vs "Q1", "q4" vs "q1") for any
	//     non-excluded field name (including "period" or ""), matching case
	//     and clock quarter offset when the quarter clock moved.
	if rLen == 2 && lLen == 2 {
		rq, rStyle := parseBareQuarter(recVal)
		lq, lStyle := parseBareQuarter(liveVal)
		if (rStyle == bareQuarterUpperQ || rStyle == bareQuarterLowerQ) && rStyle == lStyle && rq != lq {
			if isNonCalendarFieldName(opts.FieldName) {
				return false
			}
			return matchConsistentClock(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
				rClockQ := recT.Year()*4 + (int(recT.Month())-1)/3
				lClockQ := liveT.Year()*4 + (int(liveT.Month())-1)/3
				if rClockQ == lClockQ {
					return false
				}
				rQ := (int(recT.Month())-1)/3 + 1
				lQ := (int(liveT.Month())-1)/3 + 1
				rMod := ((rq-rQ)%4 + 4) % 4
				lMod := ((lq-lQ)%4 + 4) % 4
				return rMod == lMod
			})
		}
	}

	// 4. Year-week ("2026W52" vs "2027W01", "2026-W52" vs "2027-W01", offset in [-60..+60]
	//    or first/last week of clock year).
	if (rLen == 7 || rLen == 8) && rLen == lLen {
		if ry, rw, rSep, rW, ok1 := parseYearISOWeek(recVal); ok1 {
			if ly, lw, lSep, lW, ok2 := parseYearISOWeek(liveVal); ok2 && rSep == lSep && rW == lW {
				if isNonCalendarFieldName(opts.FieldName) {
					return false
				}
				return matchConsistentClock(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
					for _, conv := range allWeekConventions {
						if matchYearWeekPairInConv(recT, liveT, ry, rw, ly, lw, conv) {
							return true
						}
					}
					return false
				})
			}
			return false
		}
	}

	// 5. English month names in the same style and casing ("December" -> "January",
	//    "Dec" -> "Jan", "december" -> "january", "DEC" -> "JAN").
	if rLen >= 3 && lLen >= 3 && isASCIIAlpha(recVal[0]) && isASCIIAlpha(liveVal[0]) {
		if rm, rStyle, rCase, ok1 := parseEnglishMonthName(recVal); ok1 {
			if lm, lStyle, lCase, ok2 := parseEnglishMonthName(liveVal); ok2 {
				if rCase != lCase || (rStyle != lStyle && rStyle != monthStyleMayBoth && lStyle != monthStyleMayBoth) {
					return false
				}
				if rm == lm || isNonCalendarFieldName(opts.FieldName) {
					return false
				}
				return matchConsistentClock(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
					rClockYM := recT.Year()*12 + (int(recT.Month()) - 1)
					lClockYM := liveT.Year()*12 + (int(liveT.Month()) - 1)
					if rClockYM == lClockYM {
						return false
					}
					rMod := ((rm-int(recT.Month()))%12 + 12) % 12
					lMod := ((lm-int(liveT.Month()))%12 + 12) % 12
					return rMod == lMod
				})
			}
			return false
		}
		// 5b. English weekday names in the same style and casing ("FRIDAY" ->
		//     "SATURDAY", "Friday" -> "Saturday", "friday" -> "saturday",
		//     "Fri" -> "Sat", "FRI" -> "SAT", "fri" -> "sat") matching the
		//     same day distance (-1, 0, or +1) from each clock in one common zone.
		if rLen <= 9 && lLen <= 9 {
			if rw, rStyle, rCase, ok1 := parseEnglishWeekdayName(recVal); ok1 {
				if lw, lStyle, lCase, ok2 := parseEnglishWeekdayName(liveVal); ok2 {
					if rStyle != lStyle || rCase != lCase || rw == lw || isNonCalendarFieldName(opts.FieldName) {
						return false
					}
					return matchOneCommonZone(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
						for _, d := range [3]int{0, -1, 1} {
							if recT.AddDate(0, 0, d).Weekday() == rw && liveT.AddDate(0, 0, d).Weekday() == lw {
								return true
							}
						}
						return false
					})
				}
				return false
			}
		}
	}

	// 6. Bare month, day, week, quarter, weekday, hour, or minute number ONLY
	//    when field name explicitly says so (and is not a non-calendar field).
	if rLen > 2 || lLen > 2 || opts.FieldName == "" {
		return false
	}
	switch bareCalendarUnitFromFieldName(opts.FieldName) {
	case bareCalendarUnitMonth:
		rm, ok1 := parseBareCalendarInt(recVal, 1, 12)
		lm, ok2 := parseBareCalendarInt(liveVal, 1, 12)
		if !ok1 || !ok2 {
			return false
		}
		return matchConsistentClock(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
			rClockYM := recT.Year()*12 + (int(recT.Month()) - 1)
			lClockYM := liveT.Year()*12 + (int(liveT.Month()) - 1)
			if rClockYM == lClockYM {
				return false
			}
			rMod := ((rm-int(recT.Month()))%12 + 12) % 12
			lMod := ((lm-int(liveT.Month()))%12 + 12) % 12
			return rMod == lMod
		})
	case bareCalendarUnitQuarter:
		rq, rStyle := parseBareQuarter(recVal)
		lq, lStyle := parseBareQuarter(liveVal)
		if rStyle == bareQuarterNone || rStyle != lStyle || rq == lq {
			return false
		}
		return matchConsistentClock(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
			rClockQ := recT.Year()*4 + (int(recT.Month())-1)/3
			lClockQ := liveT.Year()*4 + (int(liveT.Month())-1)/3
			if rClockQ == lClockQ {
				return false
			}
			rQ := (int(recT.Month())-1)/3 + 1
			lQ := (int(liveT.Month())-1)/3 + 1
			rMod := ((rq-rQ)%4 + 4) % 4
			lMod := ((lq-lQ)%4 + 4) % 4
			return rMod == lMod
		})
	case bareCalendarUnitDay:
		rd, ok1 := parseBareCalendarInt(recVal, 1, 31)
		ld, ok2 := parseBareCalendarInt(liveVal, 1, 31)
		if ok1 && ok2 {
			if matchConsistentClock(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
				if recT.Year() == liveT.Year() && recT.YearDay() == liveT.YearDay() {
					return false
				}
				for _, d := range [15]int{0, -1, 1, -2, 2, -3, 3, -4, 4, -5, 5, -6, 6, -7, 7} {
					if recT.AddDate(0, 0, d).Day() == rd && liveT.AddDate(0, 0, d).Day() == ld {
						return true
					}
				}
				// Month-end boundary across different months (e.g. 31 -> 28 or 30 -> 28).
				if recT.Year() != liveT.Year() || recT.Month() != liveT.Month() {
					if rd == daysInCalendarMonth(recT.Year(), int(recT.Month())) &&
						ld == daysInCalendarMonth(liveT.Year(), int(liveT.Month())) {
						return true
					}
					rPrev := time.Date(recT.Year(), recT.Month()-1, 1, 0, 0, 0, 0, time.UTC)
					lPrev := time.Date(liveT.Year(), liveT.Month()-1, 1, 0, 0, 0, 0, time.UTC)
					if rd == daysInCalendarMonth(rPrev.Year(), int(rPrev.Month())) &&
						ld == daysInCalendarMonth(lPrev.Year(), int(lPrev.Month())) {
						return true
					}
				}
				return false
			}) {
				return true
			}
		}
		// Fallback for a bare column named "day" (e.g. "day", "t.day",
		// "opening_hours.day", "(day)") holding a weekday number (0..7) when
		// the month-day check did not match. Explicit day-of-month and
		// business-prefixed day fields (day_of_month, DAYOFMONTH(...), mday,
		// billing_day, due_day, created_day) stay month-day only.
		if isBareDayColumnFieldName(opts.FieldName) {
			if rw, okW1 := parseBareCalendarInt(recVal, 0, 7); okW1 {
				if lw, okW2 := parseBareCalendarInt(liveVal, 0, 7); okW2 && rw != lw &&
					!hasMixedSingleDigitPadding(recVal, liveVal, rw, lw) {
					return matchOneCommonZone(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
						return matchWeekdayNumberWithOffset(recT, liveT, rw, lw)
					})
				}
			}
		}
		return false
	case bareCalendarUnitWeek:
		rw, ok1 := parseBareCalendarInt(recVal, 0, 53)
		lw, ok2 := parseBareCalendarInt(liveVal, 0, 53)
		if !ok1 || !ok2 {
			return false
		}
		return matchConsistentClock(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
			for _, conv := range allWeekConventions {
				if matchBareWeekPairInConv(recT, liveT, rw, lw, conv) {
					return true
				}
			}
			return false
		})
	case bareCalendarUnitWeekday:
		rw, ok1 := parseBareCalendarInt(recVal, 0, 7)
		lw, ok2 := parseBareCalendarInt(liveVal, 0, 7)
		if !ok1 || !ok2 || rw == lw || hasMixedSingleDigitPadding(recVal, liveVal, rw, lw) {
			return false
		}
		return matchOneCommonZone(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
			return matchWeekdayNumberWithOffset(recT, liveT, rw, lw)
		})
	case bareCalendarUnitHour:
		rh, ok1 := parseBareCalendarInt(recVal, 0, 23)
		lh, ok2 := parseBareCalendarInt(liveVal, 0, 23)
		if !ok1 || !ok2 || rh == lh || hasMixedSingleDigitPadding(recVal, liveVal, rh, lh) {
			return false
		}
		return matchOneCommonZone(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
			return recT.Hour() == rh && liveT.Hour() == lh
		})
	case bareCalendarUnitMinute:
		if !includeMinutes {
			return false
		}
		rmin, ok1 := parseBareCalendarInt(recVal, 0, 59)
		lmin, ok2 := parseBareCalendarInt(liveVal, 0, 59)
		if !ok1 || !ok2 || rmin == lmin || hasMixedSingleDigitPadding(recVal, liveVal, rmin, lmin) {
			return false
		}
		allowBucketSteps := isMinuteBucketFieldName(opts.FieldName)
		return matchOneCommonZone(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
			matchMin := func(t time.Time, target int) bool {
				if t.Minute() == target {
					return true
				}
				return t.Second() < 10 && t.Add(-10*time.Second).Minute() == target
			}
			if matchMin(recT, rmin) && matchMin(liveT, lmin) {
				return true
			}
			if allowBucketSteps {
				for _, step := range [4]int{5, 10, 15, 30} {
					if rmin%step == 0 && lmin%step == 0 &&
						(recT.Minute()/step)*step == rmin && (liveT.Minute()/step)*step == lmin {
						return true
					}
				}
			}
			return false
		})
	}
	return false
}

func sameCalendarDayDistanceInClock(recDate, liveDate, recT, liveT time.Time, maxDays int) bool {
	if recT.Year() == liveT.Year() && recT.YearDay() == liveT.YearDay() {
		return false
	}
	rClockDay := time.Date(recT.Year(), recT.Month(), recT.Day(), 0, 0, 0, 0, time.UTC)
	lClockDay := time.Date(liveT.Year(), liveT.Month(), liveT.Day(), 0, 0, 0, 0, time.UTC)
	rDays := int(recDate.Sub(rClockDay) / (24 * time.Hour))
	lDays := int(liveDate.Sub(lClockDay) / (24 * time.Hour))
	if rDays == lDays && rDays >= -maxDays && rDays <= maxDays {
		return true
	}
	if recT.Year() != liveT.Year() || recT.Month() != liveT.Month() {
		if recDate.Year() == recT.Year() && recDate.Month() == recT.Month() && recDate.Day() == 1 &&
			liveDate.Year() == liveT.Year() && liveDate.Month() == liveT.Month() && liveDate.Day() == 1 {
			return true
		}
		if recDate.Year() == recT.Year() && recDate.Month() == recT.Month() && recDate.Day() == daysInCalendarMonth(recT.Year(), int(recT.Month())) &&
			liveDate.Year() == liveT.Year() && liveDate.Month() == liveT.Month() && liveDate.Day() == daysInCalendarMonth(liveT.Year(), int(liveT.Month())) {
			return true
		}
	}
	if recT.Year() != liveT.Year() {
		if recDate.Year() == recT.Year() && recDate.Month() == time.January && recDate.Day() == 1 &&
			liveDate.Year() == liveT.Year() && liveDate.Month() == time.January && liveDate.Day() == 1 {
			return true
		}
		if recDate.Year() == recT.Year() && recDate.Month() == time.December && recDate.Day() == 31 &&
			liveDate.Year() == liveT.Year() && liveDate.Month() == time.December && liveDate.Day() == 31 {
			return true
		}
	}
	return false
}

func sameCalendarDayDistance(recDate, liveDate, recAt, now time.Time, extraLoc *time.Location, maxDays int) bool {
	return matchConsistentClock(recAt, now, extraLoc, func(recT, liveT time.Time) bool {
		return sameCalendarDayDistanceInClock(recDate, liveDate, recT, liveT, maxDays)
	})
}

func isISODateTimeFormat(f tsFormat) bool {
	switch f {
	case tsFormatRFC3339, tsFormatSQLWithTZ, tsFormatNaiveDateTime, tsFormatNaiveISOT, tsFormatAmzDate, tsFormatCompactDateTime:
		return true
	}
	return false
}

// SameClockDistance reports whether recorded and live are distinct valid
// calendar values of the same form (calendar period for year/quarter/month/
// week/day/weekday/hour/compact YYYYMMDDHH, compact YYYYMMDD, plain ISO/slash/
// dot/named date, or ISO/SQL date-time cut to the calendar day) that stand the
// exact same distance (or both first/last period of their clock's year/month)
// from opts.RecordedAt and replay now under one consistent timezone, when the
// clock moved by at least one period/day/hour and live is not known in this
// test. Weekday names/numbers and hours are included so parallel
// today/tomorrow and this-hour/next-hour queries match their own clock
// distance; minutes are excluded here so parallel minute queries cannot swap
// rows. Non-calendar field-name exclusions apply only to calendar-period and
// compact YYYYMMDD forms, never to ISO/slash/dot/named dates or ISO/SQL
// date-times.
func SameClockDistance(recorded, live string, opts Options) bool {
	if opts.MockReplay || recorded == "" || live == "" || recorded == live {
		return false
	}
	if len(recorded) > maxTimestampLen || len(live) > maxTimestampLen {
		return false
	}
	if opts.RecordedAt.IsZero() {
		return false
	}
	if (opts.IsKnownValue != nil && opts.IsKnownValue(live)) ||
		(opts.IsKnownDate != nil && opts.IsKnownDate(live)) ||
		(opts.WasAnsweredBefore != nil && opts.WasAnsweredBefore(live, opts.RecordedAt)) {
		return false
	}

	origNowLoc := time.Local
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		origNowLoc = now.Location()
	}

	// 1. Calendar-period forms (YYYY, YYYYMM, delimited YYYY-MM/YYYY/MM/
	//    YYYY.MM, YYYYMMDDHH, YYYYQn, bare quarter/month/day/week/weekday/hour
	//    under matching field names, YYYYWW / YYYYW##, and same-style English
	//    month/weekday names); minutes are excluded (includeMinutes=false).
	if matchCalendarPeriodClockPair(recorded, live, opts, false) {
		return true
	}

	// 2. Plain dates including ISO (YYYY-MM-DD), compact YYYYMMDD, slash/dot
	//    dates, and named-month dates: compare exact day distance within 400 days.
	recDK := plainDateKind(recorded)
	liveDK := plainDateKind(live)
	if recDK != plainDateNone && recDK == liveDK {
		if recDK == plainDateCompact && isNonCalendarFieldName(opts.FieldName) {
			return false
		}
		layout := recDK.layout()
		if recDate, err1 := time.Parse(layout, recorded); err1 == nil {
			if liveDate, err2 := time.Parse(layout, live); err2 == nil {
				if sameCalendarDayDistance(recDate, liveDate, opts.RecordedAt, now, origNowLoc, 400) {
					return true
				}
				if opts.AppZone != nil && sameCalendarDayDistance(recDate, liveDate, opts.RecordedAt, now, opts.AppZone, 400) {
					return true
				}
			}
		}
	}
	if isAdditionalNumericDate(recorded) && isAdditionalNumericDate(live) {
		for _, layout := range additionalNumericDateLayouts {
			recDate, err1 := time.Parse(layout, recorded)
			liveDate, err2 := time.Parse(layout, live)
			if err1 == nil && err2 == nil &&
				recDate.Format(layout) == recorded && liveDate.Format(layout) == live {
				if sameCalendarDayDistance(recDate, liveDate, opts.RecordedAt, now, origNowLoc, 400) {
					return true
				}
			}
		}
		return false
	}
	if matchExtraDateFormClockDistance(recorded, live, opts.RecordedAt, now, origNowLoc) {
		return true
	}

	// 3. ISO / SQL date-times cut to the calendar day (same day distance within
	//    400 days under a consistent timezone, tolerating a 1-hour DST shift).
	recTime, recFmt := parseTimestamp(recorded, time.UTC)
	liveTime, liveFmt := parseTimestamp(live, time.UTC)
	if !isISODateTimeFormat(recFmt) || recFmt != liveFmt {
		return false
	}
	_, recZoneOff := recTime.Zone()
	_, liveZoneOff := liveTime.Zone()
	offDiff := recZoneOff - liveZoneOff
	if offDiff < 0 {
		offDiff = -offDiff
	}
	if offDiff > 3600 {
		return false
	}
	recDate := time.Date(recTime.Year(), recTime.Month(), recTime.Day(), 0, 0, 0, 0, time.UTC)
	liveDate := time.Date(liveTime.Year(), liveTime.Month(), liveTime.Day(), 0, 0, 0, 0, time.UTC)
	if recFmt == tsFormatRFC3339 || recFmt == tsFormatSQLWithTZ || recFmt == tsFormatAmzDate {
		if recZoneOff != 0 || liveZoneOff != 0 {
			rT := opts.RecordedAt.In(recTime.Location())
			lT := now.In(liveTime.Location())
			return sameCalendarDayDistanceInClock(recDate, liveDate, rT, lT, 400)
		}
	}
	if sameCalendarDayDistance(recDate, liveDate, opts.RecordedAt, now, origNowLoc, 400) {
		return true
	}
	if opts.AppZone != nil && sameCalendarDayDistance(recDate, liveDate, opts.RecordedAt, now, opts.AppZone, 400) {
		return true
	}
	if !hasExplicitDateTimeZone(recFmt) && !hasExplicitDateTimeZone(liveFmt) {
		tol := DefaultOffsetTolerance
		if opts.ClockWindow > 0 && opts.ClockWindow < tol {
			tol = opts.ClockWindow
		}
		if matchNaiveTimestampWithZonePin(recorded, live, opts.RecordedAt, now, origNowLoc, opts.AppZone, tol, opts.FieldName, opts.ClockZonePin, opts.ClockZonePinReadOnly) {
			return true
		}
		if pz1, pz2, pinned := opts.ClockZonePin.Pair(); pinned {
			rT := opts.RecordedAt.In(fixedQuarterHourZone(pz1))
			lT := now.In(fixedQuarterHourZone(pz2))
			return sameCalendarDayDistanceInClock(recDate, liveDate, rT, lT, 400)
		}
	}
	return false
}

// isLiquibaseDeploymentIDPair reports whether recVal and liveVal are 10-digit
// Liquibase DEPLOYMENT_ID values (System.currentTimeMillis() % 10^10) matching
// each side's own clock in milliseconds within a 30-minute window.
func isLiquibaseDeploymentIDPair(recVal, liveVal string, opts Options) bool {
	if opts.RecordedAt.IsZero() || len(recVal) != 10 || len(liveVal) != 10 {
		return false
	}
	if !isAllDigits(recVal) || !isAllDigits(liveVal) {
		return false
	}
	if isRecentEpoch10Or13Pair(recVal, liveVal, opts) {
		return false
	}
	rv, err1 := strconv.ParseInt(recVal, 10, 64)
	lv, err2 := strconv.ParseInt(liveVal, 10, 64)
	if err1 != nil || err2 != nil {
		return false
	}
	const mod int64 = 10_000_000_000
	const windowMs int64 = 30 * 60 * 1000
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	recMod := opts.RecordedAt.UnixMilli() % mod
	if recMod < 0 {
		recMod += mod
	}
	liveMod := now.UnixMilli() % mod
	if liveMod < 0 {
		liveMod += mod
	}
	modDist := func(a, b int64) int64 {
		d := a - b
		if d < 0 {
			d = -d
		}
		if mod-d < d {
			return mod - d
		}
		return d
	}
	return modDist(rv, recMod) <= windowMs && modDist(lv, liveMod) <= windowMs
}

func parseCompactDateHourMinute(s string) (y, mo, d, h, mi int, ok bool) {
	if len(s) != 12 || !isAllDigits(s) {
		return 0, 0, 0, 0, 0, false
	}
	dt, validDate := parseCompactCalendarDate(s[:8])
	if !validDate {
		return 0, 0, 0, 0, 0, false
	}
	h = int(s[8]-'0')*10 + int(s[9]-'0')
	mi = int(s[10]-'0')*10 + int(s[11]-'0')
	if h > 23 || mi > 59 {
		return 0, 0, 0, 0, 0, false
	}
	return dt.Year(), int(dt.Month()), dt.Day(), h, mi, true
}

// isCompactDateHourMinutePair reports whether recVal and liveVal are 12-digit
// yyyyMMddHHmm values whose calendar date is the day of its own clock on each
// side in one common zone (requiring exact HHmm clock match when the two dates
// are equal so date+counter values on the same day stay VerdictDifferent).
func isCompactDateHourMinutePair(recVal, liveVal string, opts Options) bool {
	if opts.RecordedAt.IsZero() || len(recVal) != 12 || len(liveVal) != 12 {
		return false
	}
	ry, rmo, rd, rh, rmi, ok1 := parseCompactDateHourMinute(recVal)
	ly, lmo, ld, lh, lmi, ok2 := parseCompactDateHourMinute(liveVal)
	if !ok1 || !ok2 {
		return false
	}
	if isNonCalendarFieldName(opts.FieldName) {
		return false
	}
	origNowLoc := time.Local
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		origNowLoc = now.Location()
	}
	sameDate := ry == ly && rmo == lmo && rd == ld
	return matchOneCommonZone(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
		if recT.Year() != ry || int(recT.Month()) != rmo || recT.Day() != rd {
			return false
		}
		if liveT.Year() != ly || int(liveT.Month()) != lmo || liveT.Day() != ld {
			return false
		}
		if sameDate {
			return recT.Hour() == rh && recT.Minute() == rmi &&
				liveT.Hour() == lh && liveT.Minute() == lmi
		}
		return true
	})
}

// isDatePrefixedCounterPair reports whether recVal and liveVal are equal-length
// 11- to 14-digit strings starting with yyyyMMdd or yyMMdd followed by a
// counter, where each prefix is the calendar day of its own clock in one common
// zone and the two dates differ (equal dates with only a moved counter stay
// VerdictDifferent).
func isDatePrefixedCounterPair(recVal, liveVal string, opts Options) bool {
	if opts.RecordedAt.IsZero() || len(recVal) != len(liveVal) || len(recVal) < 11 || len(recVal) > 14 {
		return false
	}
	if !isAllDigits(recVal) || !isAllDigits(liveVal) {
		return false
	}
	origNowLoc := time.Local
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		origNowLoc = now.Location()
	}
	// yyyyMMdd + 3..6 digit counter.
	if recVal[:8] != liveVal[:8] {
		if rdt, ok1 := parseCompactCalendarDate(recVal[:8]); ok1 {
			if ldt, ok2 := parseCompactCalendarDate(liveVal[:8]); ok2 {
				if matchOneCommonZone(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
					return recT.Year() == rdt.Year() && recT.Month() == rdt.Month() && recT.Day() == rdt.Day() &&
						liveT.Year() == ldt.Year() && liveT.Month() == ldt.Month() && liveT.Day() == ldt.Day()
				}) {
					return true
				}
			}
		}
	}
	// yyMMdd + 5..8 digit counter.
	if recVal[:6] != liveVal[:6] {
		parseYYMMDD := func(s string) (yy, mo, d int, ok bool) {
			yy = int(s[0]-'0')*10 + int(s[1]-'0')
			mo = int(s[2]-'0')*10 + int(s[3]-'0')
			d = int(s[4]-'0')*10 + int(s[5]-'0')
			if mo < 1 || mo > 12 || d < 1 || d > 31 {
				return 0, 0, 0, false
			}
			return yy, mo, d, true
		}
		if ryy, rmo, rd, ok1 := parseYYMMDD(recVal[:6]); ok1 {
			if lyy, lmo, ld, ok2 := parseYYMMDD(liveVal[:6]); ok2 {
				if matchOneCommonZone(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
					return recT.Year()%100 == ryy && int(recT.Month()) == rmo && recT.Day() == rd &&
						liveT.Year()%100 == lyy && int(liveT.Month()) == lmo && liveT.Day() == ld
				}) {
					return true
				}
			}
		}
	}
	return false
}

// isTimeOrDateWordFieldName reports whether fieldName carries a time or date
// word (and no business/aggregate disqualifier) for HHmmss, day_of_year, and
// epoch-day matching.
func isTimeOrDateWordFieldName(fieldName string) bool {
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
	case "id", "ids", "code", "status", "state", "type", "kind", "name", "email", "phone":
		return false
	}
	hasTimeWord := false
	for _, w := range words {
		switch w {
		case "amount", "price", "cost", "balance", "qty", "quantity", "count",
			"limit", "max", "min", "avg", "sum", "rate", "per", "timeout",
			"ttl", "duration", "age", "fee", "tax", "discount", "score",
			"weight", "size", "offset", "page", "retries", "retry":
			return false
		case "time", "date", "day", "days", "doy", "yday", "yearday",
			"dayofyear", "julian", "epoch", "ts", "timestamp", "clock",
			"hhmmss", "datetime", "localtime", "txntime", "eventtime",
			"createdat", "updatedat", "startedat", "endedat":
			hasTimeWord = true
		}
	}
	if !hasTimeWord && last == "at" && len(words) >= 2 {
		hasTimeWord = true
	}
	return hasTimeWord
}

func fieldNameHasClockUnitWord(fieldName string, targets ...string) bool {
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
	case "id", "ids", "code", "status", "state", "type", "kind", "name", "email", "phone":
		return false
	}
	matched := false
	for _, w := range words {
		switch w {
		case "amount", "price", "cost", "balance", "qty", "quantity", "count",
			"limit", "max", "min", "avg", "sum", "rate", "per", "timeout",
			"ttl", "duration", "age", "fee", "tax", "discount", "score",
			"weight", "size", "offset", "page", "retries", "retry":
			return false
		}
		for _, t := range targets {
			if w == t {
				matched = true
			}
		}
	}
	return matched
}

func calendarEpochDay(t time.Time) int {
	return int(time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC).Unix() / 86400)
}

// clockRelativeDaysSign classifies a field name as a calendar-day count
// computed relative to today:
//   - +1 (grows as live clock advances): contains "days"/"day" + "overdue"/"since"
//   - -1 (shrinks as live clock advances): contains "days"/"day" + "left"/"until"/"remaining"
//   - 0: not a clock-relative day counter (or carries a config/limit disqualifier)
func clockRelativeDaysSign(fieldName string) int {
	if fieldName == "" {
		return 0
	}
	leaf := leafFieldName(fieldName)
	if leaf == "" {
		return 0
	}
	if idx := strings.LastIndexByte(leaf, ':'); idx >= 0 && idx+1 < len(leaf) {
		leaf = leaf[idx+1:]
	}
	words := splitIdentifierWords(leaf)
	if len(words) < 2 {
		return 0
	}
	hasDayWord := false
	dir := 0
	for _, w := range words {
		switch w {
		case "max", "min", "limit", "threshold", "budget", "quota", "window", "retention", "default", "timeout", "ttl", "interval", "period", "step", "cap", "policy":
			return 0
		case "day", "days":
			hasDayWord = true
		case "overdue", "since":
			if dir < 0 {
				return 0
			}
			dir = 1
		case "left", "until", "remaining":
			if dir > 0 {
				return 0
			}
			dir = -1
		}
	}
	if !hasDayWord {
		return 0
	}
	return dir
}

// isExactClockRelativeDaysPair reports whether fieldName names a day count
// relative to today (days_overdue, days_left, days_until, days_since,
// days_remaining) whose numeric difference between recVal and liveVal matches
// the exact calendar-day delta between RecordedAt and Now in a shared zone.
// Any other delta (including same-day changes or wrong-sign shifts) returns
// false so plain-number refusal keeps it VerdictDifferent.
func isExactClockRelativeDaysPair(recVal, liveVal string, opts Options) bool {
	if opts.RecordedAt.IsZero() || opts.FieldName == "" {
		return false
	}
	sign := clockRelativeDaysSign(opts.FieldName)
	if sign == 0 {
		return false
	}
	parsePlainInt := func(s string) (int64, bool) {
		if len(s) == 0 || len(s) > 7 {
			return 0, false
		}
		start := 0
		if s[0] == '-' {
			if len(s) == 1 {
				return 0, false
			}
			start = 1
		}
		if !isAllDigits(s[start:]) {
			return 0, false
		}
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil || v < -100000 || v > 100000 {
			return 0, false
		}
		return v, true
	}
	recN, okR := parsePlainInt(recVal)
	liveN, okL := parsePlainInt(liveVal)
	if !okR || !okL || recN == liveN {
		return false
	}
	origNowLoc := time.Local
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		origNowLoc = now.Location()
	}
	valDiff := liveN - recN
	locs := []*time.Location{time.UTC}
	addLoc := func(loc *time.Location) {
		if loc == nil {
			return
		}
		for _, existing := range locs {
			if existing == loc {
				return
			}
		}
		locs = append(locs, loc)
	}
	addLoc(origNowLoc)
	addLoc(opts.RecordedAt.Location())
	for _, loc := range locs {
		recT := opts.RecordedAt.In(loc)
		liveT := now.In(loc)
		recDay := time.Date(recT.Year(), recT.Month(), recT.Day(), 0, 0, 0, 0, time.UTC)
		liveDay := time.Date(liveT.Year(), liveT.Month(), liveT.Day(), 0, 0, 0, 0, time.UTC)
		dayDelta := int64(liveDay.Sub(recDay) / (24 * time.Hour))
		if dayDelta != 0 && valDiff == int64(sign)*dayDelta {
			return true
		}
	}
	return false
}

// isExactClockShortTimePair matches HHmmss (6 digits), day_of_year (1..3
// digits, 1..366), epoch day (5 digits, days since 1970-01-01), epoch hour
// (6 digits under an "hour"/"hours" field name), and epoch minute (8 digits
// under a "minute"/"minutes" field name) ONLY when both sides match their own
// clocks (or share the exact same distance from their clocks for epoch
// hour/minute) AND fieldName carries the matching time word.
func isExactClockShortTimePair(recVal, liveVal string, opts Options) bool {
	if opts.RecordedAt.IsZero() || opts.FieldName == "" {
		return false
	}
	rl, ll := len(recVal), len(liveVal)
	validLen := (rl == 8 && ll == 8) || (rl == 6 && ll == 6) || (rl == 5 && ll == 5) ||
		(rl >= 1 && rl <= 3 && ll >= 1 && ll <= 3)
	if !validLen || !isAllDigits(recVal) || !isAllDigits(liveVal) {
		return false
	}
	hasTimeName := isTimeOrDateWordFieldName(opts.FieldName)
	hasHourName := rl == 6 && ll == 6 && fieldNameHasClockUnitWord(opts.FieldName, "hour", "hours")
	hasMinuteName := rl == 8 && ll == 8 && fieldNameHasClockUnitWord(opts.FieldName, "minute", "minutes")
	if !hasTimeName && !hasHourName && !hasMinuteName {
		return false
	}
	origNowLoc := time.Local
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		origNowLoc = now.Location()
	}
	// 1. 6 digits: HHmmss (under a time/date name) or epoch hour since 1970
	//    (under an "hour"/"hours" name, own clock or same distance within 1y).
	if rl == 6 && ll == 6 {
		if hasTimeName {
			parseHMS := func(s string) (h, m, sec int, ok bool) {
				h = int(s[0]-'0')*10 + int(s[1]-'0')
				m = int(s[2]-'0')*10 + int(s[3]-'0')
				sec = int(s[4]-'0')*10 + int(s[5]-'0')
				if h > 23 || m > 59 || sec > 59 {
					return 0, 0, 0, false
				}
				return h, m, sec, true
			}
			if rh, rm, rs, ok1 := parseHMS(recVal); ok1 {
				if lh, lm, ls, ok2 := parseHMS(liveVal); ok2 {
					if matchOneCommonZone(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
						return recT.Hour() == rh && recT.Minute() == rm && recT.Second() == rs &&
							liveT.Hour() == lh && liveT.Minute() == lm && liveT.Second() == ls
					}) {
						return true
					}
				}
			}
		}
		if hasHourName {
			rv, err1 := strconv.ParseInt(recVal, 10, 64)
			lv, err2 := strconv.ParseInt(liveVal, 10, 64)
			if err1 == nil && err2 == nil && rv >= 262800 && rv <= 999999 && lv >= 262800 && lv <= 999999 && rv != lv {
				recHour := opts.RecordedAt.UTC().Unix() / 3600
				liveHour := now.UTC().Unix() / 3600
				if rv == recHour && lv == liveHour {
					return true
				}
				const maxHourDist = 24 * 366
				rd, ld := rv-recHour, lv-liveHour
				if rd == ld && rd >= -maxHourDist && rd <= maxHourDist {
					return true
				}
			}
		}
		return false
	}
	// 1b. 8 digits: epoch minute since 1970 (under a "minute"/"minutes" name,
	//     own clock or same distance within 1y).
	if rl == 8 && ll == 8 {
		if hasMinuteName {
			rv, err1 := strconv.ParseInt(recVal, 10, 64)
			lv, err2 := strconv.ParseInt(liveVal, 10, 64)
			if err1 == nil && err2 == nil && rv >= 15768000 && rv <= 60000000 && lv >= 15768000 && lv <= 60000000 && rv != lv {
				recMin := opts.RecordedAt.UTC().Unix() / 60
				liveMin := now.UTC().Unix() / 60
				if rv == recMin && lv == liveMin {
					return true
				}
				const maxMinDist = 60 * 24 * 366
				rd, ld := rv-recMin, lv-liveMin
				if rd == ld && rd >= -maxMinDist && rd <= maxMinDist {
					return true
				}
			}
		}
		return false
	}
	// 2. epoch day (5 digits, 10000..50000).
	if hasTimeName && rl == 5 && ll == 5 {
		rv, err1 := strconv.Atoi(recVal)
		lv, err2 := strconv.Atoi(liveVal)
		if err1 == nil && err2 == nil && rv >= 10000 && rv <= 50000 && lv >= 10000 && lv <= 50000 && rv != lv {
			return matchOneCommonZone(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
				return calendarEpochDay(recT) == rv && calendarEpochDay(liveT) == lv
			})
		}
		return false
	}
	// 3. day_of_year (1..3 digits, 1..366).
	if hasTimeName && rl >= 1 && rl <= 3 && ll >= 1 && ll <= 3 {
		if rl != ll && (recVal[0] == '0' || liveVal[0] == '0') {
			return false
		}
		rv, err1 := strconv.Atoi(recVal)
		lv, err2 := strconv.Atoi(liveVal)
		if err1 == nil && err2 == nil && rv >= 1 && rv <= 366 && lv >= 1 && lv <= 366 && rv != lv {
			return matchOneCommonZone(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
				return recT.YearDay() == rv && liveT.YearDay() == lv
			})
		}
	}
	return false
}

// isPlainTextDifferingOnlyInClockWeekdayOrMonth reports whether recVal and
// liveVal are plain texts (<= 2048 bytes) that are byte-identical outside
// English weekday or month names whose values match the recording and live
// clocks in one common zone (same style/case, -1/0/+1 distance).
func isPlainTextDifferingOnlyInClockWeekdayOrMonth(recVal, liveVal string, opts Options) bool {
	if opts.RecordedAt.IsZero() {
		return false
	}
	if len(recVal) < 4 || len(liveVal) < 4 || len(recVal) > 2048 || len(liveVal) > 2048 {
		return false
	}
	origNowLoc := time.Local
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		origNowLoc = now.Location()
	}
	ri, li := 0, 0
	rLen, lLen := len(recVal), len(liveVal)
	runCount := 0
	diffCount := 0
	checkedField := false
	for ri < rLen && li < lLen {
		rAlpha := isASCIIAlpha(recVal[ri])
		lAlpha := isASCIIAlpha(liveVal[li])
		if rAlpha != lAlpha {
			return false
		}
		runCount++
		rStart, lStart := ri, li
		ri++
		li++
		for ri < rLen && isASCIIAlpha(recVal[ri]) == rAlpha {
			ri++
		}
		for li < lLen && isASCIIAlpha(liveVal[li]) == lAlpha {
			li++
		}
		rp, lp := recVal[rStart:ri], liveVal[lStart:li]
		if rp == lp {
			continue
		}
		if !rAlpha {
			return false
		}
		if len(rp) < 3 || len(rp) > 9 || len(lp) < 3 || len(lp) > 9 {
			return false
		}
		if !checkedField {
			checkedField = true
			if isNonCalendarFieldName(opts.FieldName) {
				return false
			}
		}
		diffCount++
		matched := false
		if rw, rStyle, rCase, ok1 := parseEnglishWeekdayName(rp); ok1 {
			if lw, lStyle, lCase, ok2 := parseEnglishWeekdayName(lp); ok2 && rStyle == lStyle && rCase == lCase && rw != lw {
				matched = matchOneCommonZone(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
					for _, d := range [3]int{0, -1, 1} {
						if recT.AddDate(0, 0, d).Weekday() == rw && liveT.AddDate(0, 0, d).Weekday() == lw {
							return true
						}
					}
					return false
				})
			}
		}
		if !matched {
			if rm, rStyle, rCase, ok1 := parseEnglishMonthName(rp); ok1 {
				if lm, lStyle, lCase, ok2 := parseEnglishMonthName(lp); ok2 &&
					rCase == lCase && (rStyle == lStyle || rStyle == monthStyleMayBoth || lStyle == monthStyleMayBoth) && rm != lm {
					matched = matchConsistentClock(opts.RecordedAt, now, origNowLoc, func(recT, liveT time.Time) bool {
						rClockYM := recT.Year()*12 + (int(recT.Month()) - 1)
						lClockYM := liveT.Year()*12 + (int(liveT.Month()) - 1)
						if rClockYM == lClockYM {
							return false
						}
						for _, d := range [3]int{0, -1, 1} {
							rTarget := ((int(recT.Month())-1+d)%12+12)%12 + 1
							lTarget := ((int(liveT.Month())-1+d)%12+12)%12 + 1
							if rm == rTarget && lm == lTarget {
								return true
							}
						}
						return false
					})
				}
			}
		}
		if !matched {
			return false
		}
	}
	return ri == rLen && li == lLen && runCount >= 2 && diffCount > 0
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

// hasWeekdayDatePrefix reports whether s begins with a case-insensitive English
// weekday prefix followed by ',' or ' ' (3-letter abbreviation) or a full
// weekday name followed by ',' (RFC850). Every alpha-starting layout in
// parseTimestamp section 4 requires such a prefix and a ':' time separator.
func hasWeekdayDatePrefix(s string) bool {
	if len(s) < 5 {
		return false
	}
	c0 := s[0] | 0x20
	c1 := s[1] | 0x20
	c2 := s[2] | 0x20
	var rest string
	switch {
	case c0 == 'm' && c1 == 'o' && c2 == 'n':
		rest = "day,"
	case c0 == 't' && c1 == 'u' && c2 == 'e':
		rest = "sday,"
	case c0 == 'w' && c1 == 'e' && c2 == 'd':
		rest = "nesday,"
	case c0 == 't' && c1 == 'h' && c2 == 'u':
		rest = "rsday,"
	case c0 == 'f' && c1 == 'r' && c2 == 'i':
		rest = "day,"
	case c0 == 's' && c1 == 'a' && c2 == 't':
		rest = "urday,"
	case c0 == 's' && c1 == 'u' && c2 == 'n':
		rest = "day,"
	default:
		return false
	}
	if s[3] == ',' || s[3] == ' ' {
		return true
	}
	if len(s) < 3+len(rest) {
		return false
	}
	for i := 0; i < len(rest); i++ {
		b := s[3+i]
		if b >= 'A' && b <= 'Z' {
			b |= 0x20
		}
		if b != rest[i] {
			return false
		}
	}
	return true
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
	// Every reachable layout here starts with an English weekday and contains
	// a ':' time separator; guard before invoking time.Parse so plain English
	// sentences do not allocate 13 ParseErrors per call.
	if len(s) >= 20 && isASCIIAlpha(s[0]) && hasWeekdayDatePrefix(s) && strings.IndexByte(s, ':') >= 0 {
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
