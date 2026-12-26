package dynamicval

import "time"

const (
	maxCrossZoneClockLen     = 4096
	maxCrossZoneEmbeddedSpan = 40
	maxCrossZoneDays         = 400
	maxCrossZoneMonths       = 24
	maxBareHourOffset        = 3
)

var crossZoneNamedDateLayouts = [4]string{
	"Jan 02, 2006",
	"Jan 2, 2006",
	"02 Jan 2006",
	"2 Jan 2006",
}

// SameClockDistanceAcrossZones reports whether recorded (recorded at recordedAt)
// and live (replayed at now) sit at the same calendar day, hour, minute, or
// date+time second distance from their respective clocks under the real zone
// pairings from recordedAt.Location() and now.Location():
//  1. UTC -> UTC (both clocks in UTC),
//  2. local -> local (both clocks in now.Location() or recordedAt.Location()),
//  3. third distance: recordedAt in UTC -> now in now.Location()
//     (recorded in CI/container UTC, replayed natively on a non-UTC laptop),
//  4. mirror image: recordedAt in its recorded local zone -> now in UTC
//     (recorded natively on a non-UTC laptop, replayed in CI UTC; uses
//     recordedAt.Location() when recordedAt carries a non-UTC offset).
//
// When both clocks share the same non-UTC zone, only pairings 1 and 2 run so
// zone offsets cannot make a wrong hour or day appear at the same distance.
//
// Caller duties:
//   - Use beside SameClockDistance, never instead of it.
//   - Never treat false as a refusal veto; this helper only ranks/matches
//     moved-clock candidates.
//   - Skip this helper when the live value is already known from the inbound
//     request or a prior recorded answer, and prefer whole-value exact matches
//     when ClockDayMoved(recordedAt, now) is false.
//   - Pass recordedAt (e.g. mock.Spec.ReqTimestampMock) and now without
//     calling .UTC() so recorded offsets such as +05:30 stay intact.
//
// Both standalone tokens and single date/time spans embedded inside a shared
// key, path, or table-name prefix/suffix are supported. Bare two-digit numbers
// are matched as hours only when preceded by an explicit hour label prefix.
// Returns false when recorded == live, inputs are empty/zero, values exceed
// length limits, or distances disagree / exceed the 400-day horizon.
func SameClockDistanceAcrossZones(recorded string, recordedAt time.Time, live string, now time.Time) bool {
	if recorded == "" || live == "" || recorded == live {
		return false
	}
	if len(recorded) > maxCrossZoneClockLen || len(live) > maxCrossZoneClockLen {
		return false
	}
	if recordedAt.IsZero() {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}

	// Fast path: standalone date, year-month, date-hour, date-hour-minute, or HH:MM(:SS).
	// Standalone bare 2-digit numbers are NOT matched without an hour label.
	if len(recorded) <= maxCrossZoneEmbeddedSpan && len(live) <= maxCrossZoneEmbeddedSpan {
		if matched, parsed := matchCrossZoneClockToken(recorded, live, recordedAt, now, false, true, true); parsed {
			return matched
		}
	}

	return matchEmbeddedCrossZoneClock(recorded, live, recordedAt, now)
}

// ClockMonthMoved reports whether the calendar year-month changed between
// recordedAt and now in UTC, recordedAt.Location(), or now.Location(). Callers
// use this to decide whether an equal literal year-month (such as "2026-12"
// replayed a month later in January 2027) stands at another clock distance from
// when it was recorded.
func ClockMonthMoved(recordedAt, now time.Time) bool {
	if recordedAt.IsZero() {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	sameMonth := func(a, b time.Time) bool {
		return a.Year() == b.Year() && a.Month() == b.Month()
	}
	if !sameMonth(recordedAt.UTC(), now.UTC()) {
		return true
	}
	if recLoc := recordedAt.Location(); recLoc != nil {
		if !sameMonth(recordedAt.In(recLoc), now.In(recLoc)) {
			return true
		}
	}
	if nowLoc := now.Location(); nowLoc != nil {
		if !sameMonth(recordedAt.In(nowLoc), now.In(nowLoc)) {
			return true
		}
	}
	return false
}

// ParseYearMonthToken parses a delimited 7-byte calendar year-month token
// (YYYY-MM, YYYY/MM, YYYY.MM, or YYYY_MM) with year in [1970, 2100] and month
// in [1, 12]. Shared by HTTP and SQL protocols so month-distance matching and
// token detection stay identical across protocols.
func ParseYearMonthToken(s string) (year, month int, sep byte, ok bool) {
	if len(s) != 7 {
		return 0, 0, 0, false
	}
	sep = s[4]
	if !isYearMonthSep(sep) {
		return 0, 0, 0, false
	}
	if !isASCIIDigitByte(s[0]) || !isASCIIDigitByte(s[1]) || !isASCIIDigitByte(s[2]) || !isASCIIDigitByte(s[3]) {
		return 0, 0, 0, false
	}
	y := int(s[0]-'0')*1000 + int(s[1]-'0')*100 + int(s[2]-'0')*10 + int(s[3]-'0')
	mo, okMo := parseTwoDigits(s[5], s[6], 12)
	if !okMo || mo < 1 || y < 1970 || y > 2100 {
		return 0, 0, 0, false
	}
	return y, mo, sep, true
}

func isYearMonthSep(b byte) bool {
	return b == '-' || b == '/' || b == '.' || b == '_'
}

// isYearMonthDatePrefix reports whether s[start:end] is a 7-byte delimited
// YYYY<sep>MM immediately followed by <sep><digit> (such as 2026-12-01 or
// 2026/12/01), so full calendar dates are never shrunk to year-months while
// path/SQL contexts like /v1/2026-12, /ledger/2026-12/123, or t1_2026_12 stay
// eligible.
func isYearMonthDatePrefix(s string, start, end int) bool {
	if end-start != 7 || end+1 >= len(s) {
		return false
	}
	sep := s[start+4]
	return isYearMonthSep(sep) && s[end] == sep && isASCIIDigitByte(s[end+1])
}

// ClockDayMoved reports whether the calendar day changed between recordedAt
// and now in UTC, recordedAt.Location(), or now.Location(). When false (e.g.
// same-day replay shortly after local midnight), callers keep whole-value
// exact equality first. When true, shifted and equal candidates stand at the
// same door and recorded order decides.
func ClockDayMoved(recordedAt, now time.Time) bool {
	if recordedAt.IsZero() {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	sameDay := func(a, b time.Time) bool {
		return a.Year() == b.Year() && a.Month() == b.Month() && a.Day() == b.Day()
	}
	if !sameDay(recordedAt.UTC(), now.UTC()) {
		return true
	}
	if recLoc := recordedAt.Location(); recLoc != nil {
		if !sameDay(recordedAt.In(recLoc), now.In(recLoc)) {
			return true
		}
	}
	if nowLoc := now.Location(); nowLoc != nil {
		if !sameDay(recordedAt.In(nowLoc), now.In(nowLoc)) {
			return true
		}
	}
	return false
}

// forEachCrossZoneClockPair evaluates fn across the four equal zone pairings:
//   - Pair 1: UTC -> UTC
//   - Pair 2: local -> local (now's zone and recordedAt's zone when non-UTC)
//   - Pair 3: UTC -> now's local zone (CI UTC -> non-UTC laptop)
//   - Pair 4: recordedAt's local zone -> UTC (and -> now's local zone when both non-UTC).
func forEachCrossZoneClockPair(recordedAt, now time.Time, fn func(recT, liveT time.Time) bool) bool {
	recUTC := recordedAt.UTC()
	nowUTC := now.UTC()

	// Pair 1: UTC -> UTC.
	if fn(recUTC, nowUTC) {
		return true
	}

	recLoc := recordedAt.Location()
	_, recOff := recordedAt.Zone()
	nowLoc := now.Location()
	_, nowOff := now.Zone()

	var recInNowOff int
	if nowLoc != nil {
		_, recInNowOff = recordedAt.In(nowLoc).Zone()
	}

	// Pair 2: local -> local (also run when recordedAt had a non-zero offset in
	// nowLoc, e.g. Europe/London summer BST +01:00 replayed in winter GMT +00:00).
	if nowLoc != nil && (nowOff != 0 || recInNowOff != 0) {
		if fn(recordedAt.In(nowLoc), now.In(nowLoc)) {
			return true
		}
	}
	if recLoc != nil && recOff != 0 && recOff != nowOff {
		if fn(recordedAt.In(recLoc), now.In(recLoc)) {
			return true
		}
	}

	// Same non-UTC zone on both sides: only Pairs 1 and 2 are real clock
	// pairings; running Pairs 3/4 would shift by the zone offset and match
	// wrong hours or days (e.g. 1h ago in +01:00 or yesterday at 02:20 +05:30).
	if nowLoc != nil && recOff != 0 && recInNowOff == recOff {
		return false
	}

	// Pair 3: third distance (CI UTC -> non-UTC replay zone).
	if nowLoc != nil && nowOff != 0 {
		if fn(recUTC, now.In(nowLoc)) {
			return true
		}
	}

	// Pair 4: mirror image (non-UTC record zone -> CI UTC, or cross non-UTC zones).
	if recLoc != nil && recOff != 0 {
		if fn(recordedAt.In(recLoc), nowUTC) {
			return true
		}
		if nowLoc != nil && nowOff != 0 && nowOff != recOff {
			if fn(recordedAt.In(recLoc), now.In(nowLoc)) {
				return true
			}
		}
	}
	return false
}

func matchEmbeddedCrossZoneClock(recorded, live string, recordedAt, now time.Time) bool {
	minLen := len(recorded)
	if len(live) < minLen {
		minLen = len(live)
	}
	p := 0
	for p < minLen && recorded[p] == live[p] {
		p++
	}
	maxSuf := minLen - p
	s := 0
	for s < maxSuf && recorded[len(recorded)-1-s] == live[len(live)-1-s] {
		s++
	}

	minStart := p - maxCrossZoneEmbeddedSpan
	if minStart < 0 {
		minStart = 0
	}

	maxStrLen := len(recorded)
	if len(live) > maxStrLen {
		maxStrLen = len(live)
	}

	// Scan from widest valid bounded span to narrowest so a full date-hour or
	// date-hour-minute token is never silently shrunk to a coarser day token
	// after failing its hour/minute distance check.
	for start := minStart; start <= p; start++ {
		if start > 0 && isASCIIAlnumByte(recorded[start-1]) {
			continue
		}
		minSuf := maxStrLen - (start + maxCrossZoneEmbeddedSpan)
		if minSuf < 0 {
			minSuf = 0
		}
		for sufLen := minSuf; sufLen <= s; sufLen++ {
			endR := len(recorded) - sufLen
			endL := len(live) - sufLen
			if endR <= start || endL <= start {
				break
			}
			if endR-start > maxCrossZoneEmbeddedSpan || endL-start > maxCrossZoneEmbeddedSpan {
				continue
			}
			if endR < len(recorded) && isASCIIAlnumByte(recorded[endR]) {
				continue
			}
			rSpan := recorded[start:endR]
			lSpan := live[start:endL]
			if rSpan == lSpan {
				continue
			}
			allowBareHour := start > 0 && hasHourLabelPrefix(recorded[:start])
			allowYearMonth := !isYearMonthDatePrefix(recorded, start, endR) && !isYearMonthDatePrefix(live, start, endL)
			if matched, parsed := matchCrossZoneClockToken(rSpan, lSpan, recordedAt, now, allowBareHour, allowYearMonth, false); parsed {
				return matched
			}
		}
	}
	return false
}

func matchCrossZoneClockToken(rec, live string, recordedAt, now time.Time, allowBareHour, allowYearMonth, allowCompactYM bool) (matched, parsed bool) {
	// 1. Minute-precision full date-time (YYYYMMDDHHMM, YYYY-MM-DDTHH:MM, etc.).
	if rt, rSig, ok1 := parseCrossZoneDateHourMinute(rec); ok1 {
		if lt, lSig, ok2 := parseCrossZoneDateHourMinute(live); ok2 && rSig == lSig {
			return matchCrossZoneMinuteInstant(rt, lt, recordedAt, now), true
		}
		return false, false
	}

	// 2. Full date+time with seconds/zone (RFC3339, naive ISO-T, SQL timestamp,
	//    AmzDate, compact YYYYMMDDHHMMSS). Exact midnight on both sides compares
	//    calendar-day distance; non-midnight compares wall/instant second distance
	//    so same-day cross-zone pairs (e.g. 14:30 +05:30 -> 21:12 UTC) win over
	//    equal-date pairs whose time-of-day disagrees.
	if rTime, lTime, rFmt, lFmt, ok := parseCrossZoneFullDateTimePair(rec, live); ok {
		return matchCrossZoneFullDateTime(rTime, lTime, rFmt, lFmt, recordedAt, now), true
	}

	// 3. Time-of-day HH:MM:SS or HH:MM.
	if rSec, ok1 := parseCrossZoneHourMinSec(rec); ok1 {
		if lSec, ok2 := parseCrossZoneHourMinSec(live); ok2 {
			return matchCrossZoneSecondOfDay(rSec, lSec, recordedAt, now), true
		}
		return false, false
	}
	if rh, rmi, ok1 := parseCrossZoneHourMinute(rec); ok1 {
		if lh, lmi, ok2 := parseCrossZoneHourMinute(live); ok2 {
			return matchCrossZoneMinuteOfDay(rh*60+rmi, lh*60+lmi, recordedAt, now), true
		}
		return false, false
	}

	// 4. Hour-precision full date-hour (YYYYMMDDHH, YYYY-MM-DD:HH, YYYY/MM/DD/HH, etc.).
	if isInvalidExtraDateFormHour(rec) || isInvalidExtraDateFormHour(live) {
		return false, true
	}
	if rt, rSig, ok1 := parseCrossZoneDateHour(rec); ok1 {
		if lt, lSig, ok2 := parseCrossZoneDateHour(live); ok2 && rSig == lSig {
			return matchCrossZoneHourInstant(rt, lt, recordedAt, now), true
		}
		return false, false
	}

	// 5. Plain calendar dates (ISO, compact, slash/dot, named-month).
	if matched, parsed := matchCrossZoneCalendarDatePair(rec, live, recordedAt, now); parsed {
		return matched, true
	}

	// 5b. Calendar year-months (YYYY-MM, YYYY/MM, YYYY.MM, YYYY_MM, and
	//     standalone compact YYYYMM).
	if allowYearMonth {
		if matched, parsed := matchCrossZoneYearMonthPair(rec, live, recordedAt, now, allowCompactYM); parsed {
			return matched, true
		}
	}

	// 6. Bare 2-digit hour (00..23), standalone or under an explicit hour label prefix.
	if allowBareHour {
		if rh, ok1 := parseBareTwoDigitHour(rec); ok1 {
			if lh, ok2 := parseBareTwoDigitHour(live); ok2 {
				return matchCrossZoneHourOfDay(rh, lh, recordedAt, now), true
			}
		}
	}

	return false, false
}

func isSameCrossZoneDateTimeFamily(a, b tsFormat) bool {
	if a == b {
		return true
	}
	if (a == tsFormatNaiveISOT && b == tsFormatRFC3339) || (a == tsFormatRFC3339 && b == tsFormatNaiveISOT) {
		return true
	}
	if (a == tsFormatNaiveDateTime && b == tsFormatSQLWithTZ) || (a == tsFormatSQLWithTZ && b == tsFormatNaiveDateTime) {
		return true
	}
	return false
}

func hasExplicitDateTimeZone(f tsFormat) bool {
	return f == tsFormatRFC3339 || f == tsFormatSQLWithTZ || f == tsFormatAmzDate
}

func parseCrossZoneFullDateTimePair(rec, live string) (time.Time, time.Time, tsFormat, tsFormat, bool) {
	if len(rec) < 14 || len(live) < 14 {
		return time.Time{}, time.Time{}, tsFormatNone, tsFormatNone, false
	}
	rTime, rFmt := parseTimestamp(rec, time.UTC)
	if !isISODateTimeFormat(rFmt) {
		return time.Time{}, time.Time{}, tsFormatNone, tsFormatNone, false
	}
	lTime, lFmt := parseTimestamp(live, time.UTC)
	if !isISODateTimeFormat(lFmt) || !isSameCrossZoneDateTimeFamily(rFmt, lFmt) {
		return time.Time{}, time.Time{}, tsFormatNone, tsFormatNone, false
	}
	return rTime, lTime, rFmt, lFmt, true
}

func isEndOfDayTime(t time.Time) bool {
	return t.Hour() == 23 && t.Minute() == 59 && t.Second() == 59
}

func matchCrossZoneFullDateTime(rTime, lTime time.Time, rFmt, lFmt tsFormat, recordedAt, now time.Time) bool {
	if matchCrossZoneFullDateTimeFixed(rTime, lTime, rFmt, lFmt, recordedAt, now) {
		return true
	}
	if !hasExplicitDateTimeZone(rFmt) && !hasExplicitDateTimeZone(lFmt) {
		rWall := time.Date(rTime.Year(), rTime.Month(), rTime.Day(), rTime.Hour(), rTime.Minute(), rTime.Second(), rTime.Nanosecond(), time.UTC)
		lWall := time.Date(lTime.Year(), lTime.Month(), lTime.Day(), lTime.Hour(), lTime.Minute(), lTime.Second(), lTime.Nanosecond(), time.UTC)
		return matchNaiveDSTTransitionWithTol(rWall, lWall, recordedAt, now, DefaultOffsetTolerance)
	}
	return false
}

func matchCrossZoneFullDateTimeFixed(rTime, lTime time.Time, rFmt, lFmt tsFormat, recordedAt, now time.Time) bool {
	// Exact start-of-day (00:00:00) or end-of-day (23:59:59) on both sides
	// represents a calendar day bound rather than a sub-day instant.
	if (isMidnightTime(rTime) && isMidnightTime(lTime)) || (isEndOfDayTime(rTime) && isEndOfDayTime(lTime)) {
		rDate := time.Date(rTime.Year(), rTime.Month(), rTime.Day(), 0, 0, 0, 0, time.UTC)
		lDate := time.Date(lTime.Year(), lTime.Month(), lTime.Day(), 0, 0, 0, 0, time.UTC)
		if matchCrossZoneCalendarDay(rDate, lDate, recordedAt, now) {
			return true
		}
		if hasExplicitDateTimeZone(rFmt) && hasExplicitDateTimeZone(lFmt) {
			rOff := rTime.Sub(recordedAt)
			lOff := lTime.Sub(now)
			return withinDuration(rOff, MaxRelativeTimeOffset) &&
				withinDuration(lOff, MaxRelativeTimeOffset) &&
				withinDuration(lOff-rOff, DefaultOffsetTolerance)
		}
		return false
	}

	// Explicit-TZ date+time (including Z-suffixed instants): check whether both
	// instants are local day boundaries (e.g. 18:30:00Z = 00:00:00+05:30), then
	// compare true instant offsets (never wall-clock across unrelated zones).
	if hasExplicitDateTimeZone(rFmt) && hasExplicitDateTimeZone(lFmt) {
		if forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
			rIn := rTime.In(recT.Location())
			lIn := lTime.In(liveT.Location())
			bothMidnight := isMidnightTime(rIn) && isMidnightTime(lIn)
			bothEndOfDay := isEndOfDayTime(rIn) && isEndOfDayTime(lIn)
			if !bothMidnight && !bothEndOfDay {
				return false
			}
			rClockDay := time.Date(recT.Year(), recT.Month(), recT.Day(), 0, 0, 0, 0, time.UTC)
			lClockDay := time.Date(liveT.Year(), liveT.Month(), liveT.Day(), 0, 0, 0, 0, time.UTC)
			rValDay := time.Date(rIn.Year(), rIn.Month(), rIn.Day(), 0, 0, 0, 0, time.UTC)
			lValDay := time.Date(lIn.Year(), lIn.Month(), lIn.Day(), 0, 0, 0, 0, time.UTC)
			rDays := int(rValDay.Sub(rClockDay) / (24 * time.Hour))
			lDays := int(lValDay.Sub(lClockDay) / (24 * time.Hour))
			return rDays == lDays && rDays >= -maxCrossZoneDays && rDays <= maxCrossZoneDays
		}) {
			return true
		}
		rOff := rTime.Sub(recordedAt)
		lOff := lTime.Sub(now)
		return withinDuration(rOff, MaxRelativeTimeOffset) &&
			withinDuration(lOff, MaxRelativeTimeOffset) &&
			withinDuration(lOff-rOff, DefaultOffsetTolerance)
	}

	// Naive date+time strings without an explicit zone: when both sides are
	// rounded to whole hours (MM=00, SS=00, e.g. truncatedTo(HOURS)) within
	// +/-3h of each clock, compare whole-hour distance first.
	rWall := time.Date(rTime.Year(), rTime.Month(), rTime.Day(), rTime.Hour(), rTime.Minute(), rTime.Second(), rTime.Nanosecond(), time.UTC)
	lWall := time.Date(lTime.Year(), lTime.Month(), lTime.Day(), lTime.Hour(), lTime.Minute(), lTime.Second(), lTime.Nanosecond(), time.UTC)
	if rWall.Minute() == 0 && rWall.Second() == 0 && rWall.Nanosecond() == 0 &&
		lWall.Minute() == 0 && lWall.Second() == 0 && lWall.Nanosecond() == 0 {
		maxHourDur := time.Duration(maxBareHourOffset) * time.Hour
		if forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
			rClock := clockTruncHourUTC(recT)
			lClock := clockTruncHourUTC(liveT)
			if rClock.Equal(lClock) {
				return false
			}
			rOff := rWall.Sub(rClock)
			lOff := lWall.Sub(lClock)
			return rOff == lOff && withinDuration(rOff, maxHourDur)
		}) {
			return true
		}
	}
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rClock := time.Date(recT.Year(), recT.Month(), recT.Day(), recT.Hour(), recT.Minute(), recT.Second(), recT.Nanosecond(), time.UTC)
		lClock := time.Date(liveT.Year(), liveT.Month(), liveT.Day(), liveT.Hour(), liveT.Minute(), liveT.Second(), liveT.Nanosecond(), time.UTC)
		rOff := rWall.Sub(rClock)
		lOff := lWall.Sub(lClock)
		if !withinDuration(rOff, MaxRelativeTimeOffset) || !withinDuration(lOff, MaxRelativeTimeOffset) {
			return false
		}
		return withinDuration(lOff-rOff, DefaultOffsetTolerance)
	})
}

func matchCrossZoneSecondOfDay(recSec, liveSec int, recordedAt, now time.Time) bool {
	tolSec := int(DefaultOffsetTolerance / time.Second)
	maxSec := maxBareHourOffset * 3600
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rClock := recT.Hour()*3600 + recT.Minute()*60 + recT.Second()
		lClock := liveT.Hour()*3600 + liveT.Minute()*60 + liveT.Second()
		if rClock == lClock {
			return false
		}
		rDiff := circularModDiff(recSec, rClock, 86400)
		lDiff := circularModDiff(liveSec, lClock, 86400)
		if rDiff < -maxSec || rDiff > maxSec || lDiff < -maxSec || lDiff > maxSec {
			return false
		}
		delta := lDiff - rDiff
		return delta >= -tolSec && delta <= tolSec
	})
}

func parseCrossZoneHourMinSec(s string) (int, bool) {
	if len(s) != 8 || s[2] != ':' || s[5] != ':' {
		return 0, false
	}
	h, ok1 := parseTwoDigits(s[0], s[1], 23)
	mi, ok2 := parseTwoDigits(s[3], s[4], 59)
	sec, ok3 := parseTwoDigits(s[6], s[7], 59)
	if !ok1 || !ok2 || !ok3 {
		return 0, false
	}
	return h*3600 + mi*60 + sec, true
}

func matchCrossZoneCalendarDay(recDate, liveDate, recordedAt, now time.Time) bool {
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rClockDay := time.Date(recT.Year(), recT.Month(), recT.Day(), 0, 0, 0, 0, time.UTC)
		lClockDay := time.Date(liveT.Year(), liveT.Month(), liveT.Day(), 0, 0, 0, 0, time.UTC)
		if rClockDay.Equal(lClockDay) {
			return false
		}
		rDays := int(recDate.Sub(rClockDay) / (24 * time.Hour))
		lDays := int(liveDate.Sub(lClockDay) / (24 * time.Hour))
		if rDays != lDays {
			return false
		}
		return rDays >= -maxCrossZoneDays && rDays <= maxCrossZoneDays
	})
}

func matchCrossZoneYearMonthPair(rec, live string, recordedAt, now time.Time, allowCompact bool) (matched, parsed bool) {
	if ry, rm, rSep, ok1 := ParseYearMonthToken(rec); ok1 {
		if ly, lm, lSep, ok2 := ParseYearMonthToken(live); ok2 && rSep == lSep {
			return matchCrossZoneYearMonth(ry, rm, ly, lm, recordedAt, now), true
		}
		return false, false
	}
	if allowCompact && len(rec) == 6 && len(live) == 6 {
		if ry, rm, ok1 := parseCompactYearMonth(rec); ok1 && ry >= 1970 && ry <= 2100 {
			if ly, lm, ok2 := parseCompactYearMonth(live); ok2 && ly >= 1970 && ly <= 2100 {
				return matchCrossZoneYearMonth(ry, rm, ly, lm, recordedAt, now), true
			}
		}
	}
	return false, false
}

func matchCrossZoneYearMonth(ry, rm, ly, lm int, recordedAt, now time.Time) bool {
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rClockYM := recT.Year()*12 + (int(recT.Month()) - 1)
		lClockYM := liveT.Year()*12 + (int(liveT.Month()) - 1)
		if rClockYM == lClockYM {
			return false
		}
		rOff := (ry*12 + rm - 1) - rClockYM
		lOff := (ly*12 + lm - 1) - lClockYM
		return rOff == lOff && rOff >= -maxCrossZoneMonths && rOff <= maxCrossZoneMonths
	})
}

func matchCrossZoneHourInstant(recHour, liveHour, recordedAt, now time.Time) bool {
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rClock := clockTruncHourUTC(recT)
		lClock := clockTruncHourUTC(liveT)
		if rClock.Equal(lClock) {
			return false
		}
		rOff := recHour.Sub(rClock)
		lOff := liveHour.Sub(lClock)
		if rOff != lOff {
			return false
		}
		return withinDuration(rOff, MaxRelativeTimeOffset)
	})
}

func matchCrossZoneMinuteInstant(recMin, liveMin, recordedAt, now time.Time) bool {
	if (recMin.Hour() == 0 && recMin.Minute() == 0 && liveMin.Hour() == 0 && liveMin.Minute() == 0) ||
		(recMin.Hour() == 23 && recMin.Minute() == 59 && liveMin.Hour() == 23 && liveMin.Minute() == 59) {
		rDate := time.Date(recMin.Year(), recMin.Month(), recMin.Day(), 0, 0, 0, 0, time.UTC)
		lDate := time.Date(liveMin.Year(), liveMin.Month(), liveMin.Day(), 0, 0, 0, 0, time.UTC)
		if matchCrossZoneCalendarDay(rDate, lDate, recordedAt, now) {
			return true
		}
	}
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rClock := time.Date(recT.Year(), recT.Month(), recT.Day(), recT.Hour(), recT.Minute(), 0, 0, time.UTC)
		lClock := time.Date(liveT.Year(), liveT.Month(), liveT.Day(), liveT.Hour(), liveT.Minute(), 0, 0, time.UTC)
		if rClock.Equal(lClock) {
			return false
		}
		rOff := recMin.Sub(rClock)
		lOff := liveMin.Sub(lClock)
		if rOff != lOff {
			return false
		}
		return withinDuration(rOff, MaxRelativeTimeOffset)
	})
}

func matchCrossZoneHourOfDay(recH, liveH int, recordedAt, now time.Time) bool {
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rClock := recT.Hour()
		lClock := liveT.Hour()
		if rClock == lClock {
			return false
		}
		rDiff := circularModDiff(recH, rClock, 24)
		lDiff := circularModDiff(liveH, lClock, 24)
		if rDiff != lDiff {
			return false
		}
		return rDiff >= -maxBareHourOffset && rDiff <= maxBareHourOffset
	})
}

func matchCrossZoneMinuteOfDay(recMin, liveMin int, recordedAt, now time.Time) bool {
	maxMin := maxBareHourOffset * 60
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rClock := recT.Hour()*60 + recT.Minute()
		lClock := liveT.Hour()*60 + liveT.Minute()
		if rClock == lClock {
			return false
		}
		rDiff := circularModDiff(recMin, rClock, 1440)
		lDiff := circularModDiff(liveMin, lClock, 1440)
		if rDiff != lDiff {
			return false
		}
		return rDiff >= -maxMin && rDiff <= maxMin
	})
}

// circularModDiff returns the signed shortest distance (val - ref) mod period
// in [-period/2, period/2).
func circularModDiff(val, ref, period int) int {
	d := (val - ref) % period
	if d < -period/2 {
		d += period
	} else if d >= period/2 {
		d -= period
	}
	return d
}

func parseCrossZoneDateHourMinute(s string) (time.Time, uint32, bool) {
	switch len(s) {
	case 12:
		if y, mo, d, h, mi, ok := parseCompactDateHourMinute(s); ok && y >= 1970 && y <= 2100 {
			return time.Date(y, time.Month(mo), d, h, mi, 0, 0, time.UTC), 1, true
		}
	case 14:
		// YYYYMMDD<sep1>HH<sep2>MM
		sep1, sep2 := s[8], s[11]
		if !isDateHourSep(sep1) || !isHourMinSep(sep2) {
			return time.Time{}, 0, false
		}
		dt, ok := parseCompactCalendarDate(s[:8])
		if !ok || dt.Year() < 1970 || dt.Year() > 2100 {
			return time.Time{}, 0, false
		}
		h, ok1 := parseTwoDigits(s[9], s[10], 23)
		mi, ok2 := parseTwoDigits(s[12], s[13], 59)
		if !ok1 || !ok2 {
			return time.Time{}, 0, false
		}
		sig := (uint32(1) << 24) | (uint32(sep1) << 8) | uint32(sep2)
		return time.Date(dt.Year(), dt.Month(), dt.Day(), h, mi, 0, 0, time.UTC), sig, true
	case 16:
		// YYYY-MM-DD<sep1>HH<sep2>MM or YYYY/MM/DD<sep1>HH<sep2>MM
		dateSep := s[4]
		if (dateSep != '-' && dateSep != '/') || s[7] != dateSep {
			return time.Time{}, 0, false
		}
		sep1, sep2 := s[10], s[13]
		if !isDateHourSep(sep1) || !isHourMinSep(sep2) {
			return time.Time{}, 0, false
		}
		y, mo, d, ok := parseDelimitedYMD(s[:10])
		if !ok {
			return time.Time{}, 0, false
		}
		h, ok1 := parseTwoDigits(s[11], s[12], 23)
		mi, ok2 := parseTwoDigits(s[14], s[15], 59)
		if !ok1 || !ok2 {
			return time.Time{}, 0, false
		}
		sig := (uint32(dateSep) << 16) | (uint32(sep1) << 8) | uint32(sep2)
		return time.Date(y, time.Month(mo), d, h, mi, 0, 0, time.UTC), sig, true
	}
	return time.Time{}, 0, false
}

func parseCrossZoneHourMinute(s string) (int, int, bool) {
	if len(s) != 5 || s[2] != ':' {
		return 0, 0, false
	}
	h, ok1 := parseTwoDigits(s[0], s[1], 23)
	mi, ok2 := parseTwoDigits(s[3], s[4], 59)
	if !ok1 || !ok2 {
		return 0, 0, false
	}
	return h, mi, true
}

func parseCrossZoneDateHour(s string) (time.Time, uint32, bool) {
	switch len(s) {
	case 10:
		if t, ok := parseCompactDateHour(s); ok {
			return t, 1, true
		}
	case 11:
		// YYYYMMDD<sep>HH
		sep := s[8]
		if !isDateHourSep(sep) {
			return time.Time{}, 0, false
		}
		dt, ok := parseCompactCalendarDate(s[:8])
		if !ok || dt.Year() < 1970 || dt.Year() > 2100 {
			return time.Time{}, 0, false
		}
		h, ok1 := parseTwoDigits(s[9], s[10], 23)
		if !ok1 {
			return time.Time{}, 0, false
		}
		return time.Date(dt.Year(), dt.Month(), dt.Day(), h, 0, 0, 0, time.UTC), (uint32(1) << 16) | uint32(sep), true
	case 13:
		// YYYY-MM-DD<sep>HH or YYYY/MM/DD<sep>HH
		dateSep := s[4]
		if (dateSep != '-' && dateSep != '/') || s[7] != dateSep {
			return time.Time{}, 0, false
		}
		sep := s[10]
		if !isDateHourSep(sep) {
			return time.Time{}, 0, false
		}
		y, mo, d, ok := parseDelimitedYMD(s[:10])
		if !ok {
			return time.Time{}, 0, false
		}
		h, ok1 := parseTwoDigits(s[11], s[12], 23)
		if !ok1 {
			return time.Time{}, 0, false
		}
		return time.Date(y, time.Month(mo), d, h, 0, 0, 0, time.UTC), (uint32(dateSep) << 8) | uint32(sep), true
	}
	return parseExtraDateFormHour(s)
}

func matchCrossZoneCalendarDatePair(rec, live string, recordedAt, now time.Time) (matched, parsed bool) {
	recDK := plainDateKind(rec)
	liveDK := plainDateKind(live)
	if recDK != plainDateNone && recDK == liveDK {
		layout := recDK.layout()
		if rDate, err1 := time.Parse(layout, rec); err1 == nil {
			if lDate, err2 := time.Parse(layout, live); err2 == nil {
				parsed = true
				if matchCrossZoneCalendarDay(rDate, lDate, recordedAt, now) {
					return true, true
				}
			}
		}
	}

	if len(rec) >= 10 && len(rec) <= 12 && len(live) >= 10 && len(live) <= 12 {
		for _, layout := range crossZoneNamedDateLayouts {
			rDate, err1 := time.Parse(layout, rec)
			lDate, err2 := time.Parse(layout, live)
			if err1 == nil && err2 == nil &&
				rDate.Format(layout) == rec && lDate.Format(layout) == live {
				parsed = true
				if matchCrossZoneCalendarDay(rDate, lDate, recordedAt, now) {
					return true, true
				}
			}
		}
	}

	if isAdditionalNumericDate(rec) && isAdditionalNumericDate(live) {
		for _, layout := range additionalNumericDateLayouts {
			rDate, err1 := time.Parse(layout, rec)
			lDate, err2 := time.Parse(layout, live)
			if err1 == nil && err2 == nil &&
				rDate.Format(layout) == rec && lDate.Format(layout) == live {
				parsed = true
				if matchCrossZoneCalendarDay(rDate, lDate, recordedAt, now) {
					return true, true
				}
			}
		}
	}

	if !parsed {
		if rDate, lDate, ok := parseExtraDateFormDayPair(rec, live); ok {
			return matchCrossZoneCalendarDay(rDate, lDate, recordedAt, now), true
		}
	}

	return false, parsed
}

func parseBareTwoDigitHour(s string) (int, bool) {
	if len(s) != 2 {
		return 0, false
	}
	return parseTwoDigits(s[0], s[1], 23)
}

func parseTwoDigits(a, b byte, maxVal int) (int, bool) {
	if !isASCIIDigitByte(a) || !isASCIIDigitByte(b) {
		return 0, false
	}
	v := int(a-'0')*10 + int(b-'0')
	if v > maxVal {
		return 0, false
	}
	return v, true
}

func parseDelimitedYMD(s string) (int, int, int, bool) {
	if len(s) != 10 {
		return 0, 0, 0, false
	}
	if !isASCIIDigitByte(s[0]) || !isASCIIDigitByte(s[1]) || !isASCIIDigitByte(s[2]) || !isASCIIDigitByte(s[3]) {
		return 0, 0, 0, false
	}
	y := int(s[0]-'0')*1000 + int(s[1]-'0')*100 + int(s[2]-'0')*10 + int(s[3]-'0')
	mo, ok1 := parseTwoDigits(s[5], s[6], 12)
	d, ok2 := parseTwoDigits(s[8], s[9], 31)
	if !ok1 || !ok2 || y < 1970 || y > 2100 || !isValidCalendarYMD(y, mo, d) {
		return 0, 0, 0, false
	}
	return y, mo, d, true
}

func isDateHourSep(b byte) bool {
	switch b {
	case 'T', ' ', ':', '/', '_', '-':
		return true
	}
	return false
}

func isHourMinSep(b byte) bool {
	switch b {
	case ':', '/', '_', '-':
		return true
	}
	return false
}

// hasHourLabelPrefix reports whether prefix ends with an explicit hour label
// followed by a delimiter (e.g. "/h/", "hour:", "utc_hr_", "hours-").
func hasHourLabelPrefix(prefix string) bool {
	if len(prefix) < 2 {
		return false
	}
	switch prefix[len(prefix)-1] {
	case ':', '/', '_', '-', '=', '.', ' ':
	default:
		return false
	}
	end := len(prefix) - 1
	start := end
	for start > 0 && isASCIIAlpha(prefix[start-1]) {
		start--
	}
	if start == end {
		return false
	}
	if start > 0 && isASCIIAlnumByte(prefix[start-1]) {
		return false
	}
	label := prefix[start:end]
	switch len(label) {
	case 1:
		return label[0] == 'h' || label[0] == 'H'
	case 2:
		return (label[0] == 'h' || label[0] == 'H') && (label[1] == 'r' || label[1] == 'R')
	case 3:
		return (label[0] == 'h' || label[0] == 'H') &&
			(label[1] == 'r' || label[1] == 'R') &&
			(label[2] == 's' || label[2] == 'S')
	case 4:
		return (label[0] == 'h' || label[0] == 'H') &&
			(label[1] == 'o' || label[1] == 'O') &&
			(label[2] == 'u' || label[2] == 'U') &&
			(label[3] == 'r' || label[3] == 'R')
	case 5:
		return (label[0] == 'h' || label[0] == 'H') &&
			(label[1] == 'o' || label[1] == 'O') &&
			(label[2] == 'u' || label[2] == 'U') &&
			(label[3] == 'r' || label[3] == 'R') &&
			(label[4] == 's' || label[4] == 'S')
	}
	return false
}
