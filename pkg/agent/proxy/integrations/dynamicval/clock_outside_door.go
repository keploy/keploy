package dynamicval

import (
	"bytes"
	"encoding/json"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	maxOutsideClockLen       = 16384
	maxOutsideClockSliceLen  = 256
	maxOutsideClockJSONDepth = 16
	maxOutsideClockTokens    = 256
	// outsideClockTimeTolerance allows small pre-call capture lags and poller
	// drifts (e.g. a slow 25s startup call or 30s-95s heartbeat/since drift)
	// while still refusing >=1h and >=1d clock mismatches.
	outsideClockTimeTolerance = 5 * time.Minute
)

var outsideClockGridSteps = [6]time.Duration{
	time.Hour,
	30 * time.Minute,
	15 * time.Minute,
	10 * time.Minute,
	5 * time.Minute,
	time.Minute,
}

var outsideClockMonthOffsets = [10]int{-1, 1, -2, 2, -3, 3, -6, 6, -12, 12}

// OutsideToInsideClockMismatch reports whether recorded (captured at
// recordedAt) and live (replayed at now) differ at a clock-near calendar date,
// date-hour, date-hour-minute, full date+time, clock-near Unix epoch,
// time-of-day, or explicitly labelled hour whose distance from the replay
// clock does NOT match the recorded value's distance from the recording clock.
//
// Unlike SameClockDistanceAcrossZones (a non-veto ranking helper), this is a
// dedicated outside-to-inside refusal guard reusing forEachCrossZoneClockPair
// directly across real zone pairings without guessing arbitrary UTC offsets.
//
// Intended use (outside-to-inside door guard):
//   - Call when a candidate recorded outside every test window is being
//     considered for a live call inside a test (reads and writes alike, even
//     when it is the only recording).
//   - Returns true to VETO (refuse) the candidate.
//   - Never treat false as a softening or allow signal; false means only that
//     no clock-distance mismatch was found (e.g. recorded == live, non-clock
//     strings, historical dates such as birthdays or old invoices outside the
//     400-day horizon, zero recordedAt, or a matching same-zone / cross-zone
//     clock distance including grid-rounded timestamps and period boundaries).
//   - Pass recordedAt (e.g. mock.Spec.ReqTimestampMock) and now without
//     calling .UTC() so recorded offsets such as +05:30 or +01:00 stay intact.
//
// Supported shapes:
//   - Standalone clock tokens (dates, date-hours, date-hour-minutes, RFC3339,
//     naive ISO-T, SQL timestamps, AmzDate, compact timestamps, 10/13-digit
//     clock-near Unix epochs, HH:MM, HH:MM:SS).
//   - Single embedded clock spans inside shared prefixes/suffixes (Redis keys
//     such as "visits:2026-12-26", "log:2026-12-26:14", "[2026-12-26 00:05:07~",
//     "[ts:2026-12-26 00:05:07~", URL paths/queries including %XX and '+'
//     form-escaped forms, single-difference SQL queries and JSON payloads).
//   - Multi-field JSON objects/arrays (reordered keys, unordered sets of equal
//     dates cancelled before comparison, sibling UUIDs, numeric epochs and
//     numeric hour fields) and multi-token SQL / query strings.
func OutsideToInsideClockMismatch(recorded string, recordedAt time.Time, live string, now time.Time) bool {
	if recorded == "" || live == "" || recorded == live {
		return false
	}
	if recordedAt.IsZero() {
		return false
	}
	if len(recorded) > maxOutsideClockLen || len(live) > maxOutsideClockLen {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}

	// Path 1: JSON object or array decoded from raw input (before URL percent
	// unescaping so literal "%22"/"%0A" inside JSON strings never corrupts
	// JSON syntax, and reordered keys or unordered date arrays are handled
	// before raw prefix/suffix scanning).
	recTrim := strings.TrimSpace(recorded)
	liveTrim := strings.TrimSpace(live)
	if len(recTrim) >= 2 && len(liveTrim) >= 2 &&
		((recTrim[0] == '{' && recTrim[len(recTrim)-1] == '}' && liveTrim[0] == '{' && liveTrim[len(liveTrim)-1] == '}') ||
			(recTrim[0] == '[' && recTrim[len(recTrim)-1] == ']' && liveTrim[0] == '[' && liveTrim[len(liveTrim)-1] == ']')) {
		if mismatch, ok := matchOutsideClockJSON(recTrim, recordedAt, liveTrim, now); ok {
			return mismatch
		}
	}

	recNorm := unescapeOutsideClockPercent(recorded)
	liveNorm := unescapeOutsideClockPercent(live)
	if recNorm == liveNorm {
		return false
	}

	// Path 2: standalone clock token or single embedded clock span.
	if mismatch, parsed := matchOutsideClockLeaf(recNorm, recordedAt, liveNorm, now, false); parsed {
		return mismatch
	}

	// Path 3: multi-token SQL / query / delimited text where another token
	// (e.g. a generated request ID) also differs alongside a clock token.
	return matchOutsideClockMultiToken(recNorm, recordedAt, liveNorm, now)
}

// OutsideToInsideClockMismatchAny reports whether any aligned positional
// element pair (recordedVals[i], liveVals[i]) fails
// OutsideToInsideClockMismatch. Positional alignment is preserved for ordered
// parameter lists such as SQL from/to bind values or Redis RESP arguments.
// Returns false if lengths differ, either slice is empty, or recordedAt is zero.
func OutsideToInsideClockMismatchAny(recordedVals []string, recordedAt time.Time, liveVals []string, now time.Time) bool {
	if len(recordedVals) == 0 || len(recordedVals) != len(liveVals) || recordedAt.IsZero() {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	limit := len(recordedVals)
	if limit > maxOutsideClockSliceLen {
		limit = maxOutsideClockSliceLen
	}
	for i := 0; i < limit; i++ {
		if OutsideToInsideClockMismatch(recordedVals[i], recordedAt, liveVals[i], now) {
			return true
		}
	}
	return false
}

func unescapeOutsideClockPercent(s string) string {
	if strings.IndexByte(s, '%') >= 0 {
		if u, err := url.PathUnescape(s); err == nil {
			s = u
		}
	}
	if strings.IndexByte(s, '+') < 0 {
		return s
	}
	return normalizeQueryPlusDateTime(s)
}

// normalizeQueryPlusDateTime replaces form-encoded '+' between YYYY-MM-DD and
// HH:MM:SS (e.g. Go url.Values.Encode producing "2026-12-26+00:05:07") with a
// space without altering timezone offsets such as "+05:30".
func normalizeQueryPlusDateTime(s string) string {
	var b strings.Builder
	last := 0
	for i := 10; i+9 <= len(s); i++ {
		if s[i] != '+' {
			continue
		}
		if s[i-6] != '-' || s[i-3] != '-' {
			continue
		}
		if _, _, _, ok := parseDelimitedYMD(s[i-10 : i]); !ok {
			continue
		}
		if _, ok := parseCrossZoneHourMinSec(s[i+1 : i+9]); !ok {
			continue
		}
		if b.Len() == 0 {
			b.Grow(len(s))
		}
		b.WriteString(s[last:i])
		b.WriteByte(' ')
		last = i + 1
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

func matchOutsideClockLeaf(rec string, recordedAt time.Time, live string, now time.Time, allowBareHour bool) (mismatch, parsed bool) {
	if rec == "" || live == "" || rec == live {
		return false, false
	}
	if len(rec) <= maxCrossZoneEmbeddedSpan && len(live) <= maxCrossZoneEmbeddedSpan {
		if m, p := checkOutsideClockTokenPair(rec, live, recordedAt, now, allowBareHour); p {
			return m, true
		}
	}
	if len(rec) <= maxCrossZoneClockLen && len(live) <= maxCrossZoneClockLen {
		return matchEmbeddedOutsideClock(rec, recordedAt, live, now)
	}
	return false, false
}

func matchEmbeddedOutsideClock(recorded string, recordedAt time.Time, live string, now time.Time) (mismatch, parsed bool) {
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
			if m, ok := checkOutsideClockTokenPair(rSpan, lSpan, recordedAt, now, allowBareHour); ok {
				return m, true
			}
		}
	}
	return false, false
}

func checkOutsideClockTokenPair(rec, live string, recordedAt, now time.Time, allowBareHour bool) (mismatch, parsed bool) {
	// 1. Minute-precision date-hour-minute.
	if rt, rSig, ok1 := parseCrossZoneDateHourMinute(rec); ok1 {
		if lt, lSig, ok2 := parseCrossZoneDateHourMinute(live); ok2 && rSig == lSig {
			if !isWallTimeClockNear(rt, lt, recordedAt, now) {
				return false, true
			}
			return !matchOutsideMinuteInstant(rt, lt, recordedAt, now), true
		}
		return false, false
	}

	// 2. Full date+time (RFC3339, naive ISO-T, SQL timestamp, AmzDate, compact).
	if rTime, lTime, rFmt, lFmt, ok := parseCrossZoneFullDateTimePair(rec, live); ok {
		if !isFullDateTimeClockNear(rTime, lTime, rFmt, lFmt, recordedAt, now) {
			return false, true
		}
		return !matchOutsideFullDateTime(rTime, lTime, rFmt, lFmt, recordedAt, now), true
	}

	// 3. Time-of-day HH:MM:SS or HH:MM.
	if rSec, ok1 := parseCrossZoneHourMinSec(rec); ok1 {
		if lSec, ok2 := parseCrossZoneHourMinSec(live); ok2 {
			if !isSecondOfDayClockNear(rSec, lSec, recordedAt, now) {
				return false, true
			}
			return !matchOutsideSecondOfDay(rSec, lSec, recordedAt, now), true
		}
		return false, false
	}
	if rh, rmi, ok1 := parseCrossZoneHourMinute(rec); ok1 {
		if lh, lmi, ok2 := parseCrossZoneHourMinute(live); ok2 {
			rMin := rh*60 + rmi
			lMin := lh*60 + lmi
			if !isMinuteOfDayClockNear(rMin, lMin, recordedAt, now) {
				return false, true
			}
			return !matchOutsideMinuteOfDay(rMin, lMin, recordedAt, now), true
		}
		return false, false
	}

	// 4. Hour-precision date-hour (checked before 10-digit Unix epoch so
	//    YYYYMMDDHH is never misclassified as epoch seconds).
	if rt, rSig, ok1 := parseCrossZoneDateHour(rec); ok1 {
		if lt, lSig, ok2 := parseCrossZoneDateHour(live); ok2 && rSig == lSig {
			if !isWallTimeClockNear(rt, lt, recordedAt, now) {
				return false, true
			}
			return !matchCrossZoneHourInstant(rt, lt, recordedAt, now), true
		}
		return false, false
	}

	// 5. 10-digit (seconds) or 13-digit (milliseconds) clock-near Unix epochs.
	if rEpoch, lEpoch, ok := parseOutsideClockEpochPair(rec, live, recordedAt, now); ok {
		return !matchOutsideClockEpoch(rEpoch, lEpoch, recordedAt, now), true
	}

	// 6. Plain calendar dates (all layouts supported by clock_cross_zone.go).
	if m, p := checkOutsideCalendarDatePair(rec, live, recordedAt, now); p {
		return m, true
	}

	// 7. Bare 2-digit hour (00..23) only under an explicit hour label.
	if allowBareHour {
		if rh, ok1 := parseBareTwoDigitHour(rec); ok1 {
			if lh, ok2 := parseBareTwoDigitHour(live); ok2 {
				if !isHourOfDayClockNear(rh, lh, recordedAt, now) {
					return false, true
				}
				return !matchCrossZoneHourOfDay(rh, lh, recordedAt, now), true
			}
		}
	}

	return false, false
}

func matchOutsideFullDateTime(rTime, lTime time.Time, rFmt, lFmt tsFormat, recordedAt, now time.Time) bool {
	if (isMidnightTime(rTime) && isMidnightTime(lTime)) || (isEndOfDayTime(rTime) && isEndOfDayTime(lTime)) {
		rDate := time.Date(rTime.Year(), rTime.Month(), rTime.Day(), 0, 0, 0, 0, time.UTC)
		lDate := time.Date(lTime.Year(), lTime.Month(), lTime.Day(), 0, 0, 0, 0, time.UTC)
		if matchOutsideCalendarDay(rDate, lDate, recordedAt, now) {
			return true
		}
	}

	if hasExplicitDateTimeZone(rFmt) && hasExplicitDateTimeZone(lFmt) {
		if forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
			rIn := rTime.In(recT.Location())
			lIn := lTime.In(liveT.Location())
			if !((isMidnightTime(rIn) && isMidnightTime(lIn)) || (isEndOfDayTime(rIn) && isEndOfDayTime(lIn))) {
				return false
			}
			rValDay := time.Date(rIn.Year(), rIn.Month(), rIn.Day(), 0, 0, 0, 0, time.UTC)
			lValDay := time.Date(lIn.Year(), lIn.Month(), lIn.Day(), 0, 0, 0, 0, time.UTC)
			return matchOutsideCalendarDayInClock(rValDay, lValDay, recT, liveT)
		}) {
			return true
		}
		if matchOutsideInstantGrid(rTime.UTC(), lTime.UTC(), recordedAt.UTC(), now.UTC()) {
			return true
		}
		if forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
			rIn := rTime.In(recT.Location())
			lIn := lTime.In(liveT.Location())
			rW := time.Date(rIn.Year(), rIn.Month(), rIn.Day(), rIn.Hour(), rIn.Minute(), rIn.Second(), rIn.Nanosecond(), time.UTC)
			lW := time.Date(lIn.Year(), lIn.Month(), lIn.Day(), lIn.Hour(), lIn.Minute(), lIn.Second(), lIn.Nanosecond(), time.UTC)
			rC := time.Date(recT.Year(), recT.Month(), recT.Day(), recT.Hour(), recT.Minute(), recT.Second(), 0, time.UTC)
			lC := time.Date(liveT.Year(), liveT.Month(), liveT.Day(), liveT.Hour(), liveT.Minute(), liveT.Second(), 0, time.UTC)
			return matchOutsideInstantGrid(rW, lW, rC, lC)
		}) {
			return true
		}
		rOff := rTime.Sub(recordedAt)
		lOff := lTime.Sub(now)
		return withinDuration(rOff, MaxRelativeTimeOffset) &&
			withinDuration(lOff, MaxRelativeTimeOffset) &&
			withinDuration(lOff-rOff, outsideClockTimeTolerance)
	}

	rWall := time.Date(rTime.Year(), rTime.Month(), rTime.Day(), rTime.Hour(), rTime.Minute(), rTime.Second(), rTime.Nanosecond(), time.UTC)
	lWall := time.Date(lTime.Year(), lTime.Month(), lTime.Day(), lTime.Hour(), lTime.Minute(), lTime.Second(), lTime.Nanosecond(), time.UTC)
	if matchOutsideWallGrid(rWall, lWall, recordedAt, now) {
		return true
	}
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rClock := time.Date(recT.Year(), recT.Month(), recT.Day(), recT.Hour(), recT.Minute(), recT.Second(), recT.Nanosecond(), time.UTC)
		lClock := time.Date(liveT.Year(), liveT.Month(), liveT.Day(), liveT.Hour(), liveT.Minute(), liveT.Second(), liveT.Nanosecond(), time.UTC)
		rOff := rWall.Sub(rClock)
		lOff := lWall.Sub(lClock)
		if !withinDuration(rOff, MaxRelativeTimeOffset) || !withinDuration(lOff, MaxRelativeTimeOffset) {
			return false
		}
		return withinDuration(lOff-rOff, outsideClockTimeTolerance)
	})
}

func matchOutsideInstantGrid(rUTC, lUTC, recClockUTC, nowClockUTC time.Time) bool {
	for _, step := range outsideClockGridSteps {
		if !rUTC.Truncate(step).Equal(rUTC) || !lUTC.Truncate(step).Equal(lUTC) {
			continue
		}
		rGrid := recClockUTC.Truncate(step)
		lGrid := nowClockUTC.Truncate(step)
		rOff := rUTC.Sub(rGrid)
		lOff := lUTC.Sub(lGrid)
		if rOff == lOff && withinDuration(rOff, MaxRelativeTimeOffset) {
			return true
		}
	}
	return false
}

func matchOutsideWallGrid(rWall, lWall, recordedAt, now time.Time) bool {
	for _, step := range outsideClockGridSteps {
		if !rWall.Truncate(step).Equal(rWall) || !lWall.Truncate(step).Equal(lWall) {
			continue
		}
		if forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
			rClock := time.Date(recT.Year(), recT.Month(), recT.Day(), recT.Hour(), recT.Minute(), recT.Second(), 0, time.UTC).Truncate(step)
			lClock := time.Date(liveT.Year(), liveT.Month(), liveT.Day(), liveT.Hour(), liveT.Minute(), liveT.Second(), 0, time.UTC).Truncate(step)
			rOff := rWall.Sub(rClock)
			lOff := lWall.Sub(lClock)
			return rOff == lOff && withinDuration(rOff, MaxRelativeTimeOffset)
		}) {
			return true
		}
	}
	return false
}

func matchOutsideMinuteInstant(recMin, liveMin, recordedAt, now time.Time) bool {
	if (recMin.Hour() == 0 && recMin.Minute() == 0 && liveMin.Hour() == 0 && liveMin.Minute() == 0) ||
		(recMin.Hour() == 23 && recMin.Minute() == 59 && liveMin.Hour() == 23 && liveMin.Minute() == 59) {
		rDate := time.Date(recMin.Year(), recMin.Month(), recMin.Day(), 0, 0, 0, 0, time.UTC)
		lDate := time.Date(liveMin.Year(), liveMin.Month(), liveMin.Day(), 0, 0, 0, 0, time.UTC)
		if matchOutsideCalendarDay(rDate, lDate, recordedAt, now) {
			return true
		}
	}
	if matchOutsideWallGrid(recMin, liveMin, recordedAt, now) {
		return true
	}
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rClock := time.Date(recT.Year(), recT.Month(), recT.Day(), recT.Hour(), recT.Minute(), 0, 0, time.UTC)
		lClock := time.Date(liveT.Year(), liveT.Month(), liveT.Day(), liveT.Hour(), liveT.Minute(), 0, 0, time.UTC)
		if rClock.Equal(lClock) {
			return false
		}
		rOff := recMin.Sub(rClock)
		lOff := liveMin.Sub(lClock)
		if !withinDuration(rOff, MaxRelativeTimeOffset) || !withinDuration(lOff, MaxRelativeTimeOffset) {
			return false
		}
		return withinDuration(lOff-rOff, time.Minute)
	})
}

func matchOutsideMinuteOfDay(recMin, liveMin int, recordedAt, now time.Time) bool {
	maxMin := maxBareHourOffset * 60
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rClock := recT.Hour()*60 + recT.Minute()
		lClock := liveT.Hour()*60 + liveT.Minute()
		if rClock == lClock {
			return false
		}
		rDiff := circularModDiff(recMin, rClock, 1440)
		lDiff := circularModDiff(liveMin, lClock, 1440)
		if rDiff < -maxMin || rDiff > maxMin || lDiff < -maxMin || lDiff > maxMin {
			return false
		}
		delta := lDiff - rDiff
		return delta >= -1 && delta <= 1
	})
}

func matchOutsideCalendarDay(recDate, liveDate, recordedAt, now time.Time) bool {
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		return matchOutsideCalendarDayInClock(recDate, liveDate, recT, liveT)
	})
}

func matchOutsideCalendarDayInClock(recDate, liveDate, recT, liveT time.Time) bool {
	if sameCalendarDayDistanceInClock(recDate, liveDate, recT, liveT, maxCrossZoneDays) {
		return true
	}
	rClockDay := time.Date(recT.Year(), recT.Month(), recT.Day(), 0, 0, 0, 0, time.UTC)
	lClockDay := time.Date(liveT.Year(), liveT.Month(), liveT.Day(), 0, 0, 0, 0, time.UTC)
	if rClockDay.Equal(lClockDay) {
		return false
	}

	// Relative month boundaries and fixed calendar-month offsets when the
	// clock itself crossed into a different calendar month.
	if recT.Year() != liveT.Year() || recT.Month() != liveT.Month() {
		rMonths := (recDate.Year()-recT.Year())*12 + int(recDate.Month()-recT.Month())
		lMonths := (liveDate.Year()-liveT.Year())*12 + int(liveDate.Month()-liveT.Month())
		if rMonths == lMonths && rMonths >= -12 && rMonths <= 12 {
			if recDate.Day() == 1 && liveDate.Day() == 1 {
				return true
			}
			if recDate.Day() == daysInCalendarMonth(recDate.Year(), int(recDate.Month())) &&
				liveDate.Day() == daysInCalendarMonth(liveDate.Year(), int(liveDate.Month())) {
				return true
			}
		}
		for _, mOff := range outsideClockMonthOffsets {
			if recDate.Equal(rClockDay.AddDate(0, mOff, 0)) && liveDate.Equal(lClockDay.AddDate(0, mOff, 0)) {
				return true
			}
		}
	}

	// Same weekday within the same relative ISO week (e.g. "Monday of this
	// week" recorded on Wed and replayed on Sat of the next week).
	if recDate.Weekday() == liveDate.Weekday() {
		rClockMon := mondayOfISOWeekUTC(rClockDay)
		lClockMon := mondayOfISOWeekUTC(lClockDay)
		if !rClockMon.Equal(lClockMon) {
			rValMon := mondayOfISOWeekUTC(recDate)
			lValMon := mondayOfISOWeekUTC(liveDate)
			rWeeks := int(rValMon.Sub(rClockMon) / (7 * 24 * time.Hour))
			lWeeks := int(lValMon.Sub(lClockMon) / (7 * 24 * time.Hour))
			if rWeeks == lWeeks && rWeeks >= -52 && rWeeks <= 52 {
				return true
			}
		}
	}
	return false
}

func mondayOfISOWeekUTC(d time.Time) time.Time {
	wd := int(d.Weekday())
	if wd == 0 {
		wd = 7
	}
	return d.AddDate(0, 0, -(wd - 1))
}

func isWallTimeClockNear(rWall, lWall, recordedAt, now time.Time) bool {
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rClock := time.Date(recT.Year(), recT.Month(), recT.Day(), recT.Hour(), recT.Minute(), recT.Second(), recT.Nanosecond(), time.UTC)
		lClock := time.Date(liveT.Year(), liveT.Month(), liveT.Day(), liveT.Hour(), liveT.Minute(), liveT.Second(), liveT.Nanosecond(), time.UTC)
		return withinDuration(rWall.Sub(rClock), MaxRelativeTimeOffset) ||
			withinDuration(lWall.Sub(lClock), MaxRelativeTimeOffset)
	})
}

func isFullDateTimeClockNear(rTime, lTime time.Time, rFmt, lFmt tsFormat, recordedAt, now time.Time) bool {
	if hasExplicitDateTimeZone(rFmt) && hasExplicitDateTimeZone(lFmt) {
		return withinDuration(rTime.Sub(recordedAt), MaxRelativeTimeOffset) ||
			withinDuration(lTime.Sub(now), MaxRelativeTimeOffset)
	}
	rWall := time.Date(rTime.Year(), rTime.Month(), rTime.Day(), rTime.Hour(), rTime.Minute(), rTime.Second(), rTime.Nanosecond(), time.UTC)
	lWall := time.Date(lTime.Year(), lTime.Month(), lTime.Day(), lTime.Hour(), lTime.Minute(), lTime.Second(), lTime.Nanosecond(), time.UTC)
	return isWallTimeClockNear(rWall, lWall, recordedAt, now)
}

func isCalendarDayClockNear(recDate, liveDate, recordedAt, now time.Time) bool {
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rClockDay := time.Date(recT.Year(), recT.Month(), recT.Day(), 0, 0, 0, 0, time.UTC)
		lClockDay := time.Date(liveT.Year(), liveT.Month(), liveT.Day(), 0, 0, 0, 0, time.UTC)
		rDays := int(recDate.Sub(rClockDay) / (24 * time.Hour))
		lDays := int(liveDate.Sub(lClockDay) / (24 * time.Hour))
		return (rDays >= -maxCrossZoneDays && rDays <= maxCrossZoneDays) ||
			(lDays >= -maxCrossZoneDays && lDays <= maxCrossZoneDays)
	})
}

func isSecondOfDayClockNear(recSec, liveSec int, recordedAt, now time.Time) bool {
	maxSec := maxBareHourOffset * 3600
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rClock := recT.Hour()*3600 + recT.Minute()*60 + recT.Second()
		lClock := liveT.Hour()*3600 + liveT.Minute()*60 + liveT.Second()
		rDiff := circularModDiff(recSec, rClock, 86400)
		lDiff := circularModDiff(liveSec, lClock, 86400)
		return (rDiff >= -maxSec && rDiff <= maxSec) || (lDiff >= -maxSec && lDiff <= maxSec)
	})
}

// matchOutsideSecondOfDay mirrors matchCrossZoneSecondOfDay without rejecting
// equal clock seconds (rClock == lClock) so small within-tolerance jitter
// (e.g. "14:20:00" vs "14:20:02" at 14:20:00) is not falsely flagged as a
// mismatch while hour/day differences are refused.
func matchOutsideSecondOfDay(recSec, liveSec int, recordedAt, now time.Time) bool {
	tolSec := int(DefaultOffsetTolerance / time.Second)
	maxSec := maxBareHourOffset * 3600
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rClock := recT.Hour()*3600 + recT.Minute()*60 + recT.Second()
		lClock := liveT.Hour()*3600 + liveT.Minute()*60 + liveT.Second()
		rDiff := circularModDiff(recSec, rClock, 86400)
		lDiff := circularModDiff(liveSec, lClock, 86400)
		if rDiff < -maxSec || rDiff > maxSec || lDiff < -maxSec || lDiff > maxSec {
			return false
		}
		delta := lDiff - rDiff
		return delta >= -tolSec && delta <= tolSec
	})
}

func isMinuteOfDayClockNear(recMin, liveMin int, recordedAt, now time.Time) bool {
	maxMin := maxBareHourOffset * 60
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rClock := recT.Hour()*60 + recT.Minute()
		lClock := liveT.Hour()*60 + liveT.Minute()
		rDiff := circularModDiff(recMin, rClock, 1440)
		lDiff := circularModDiff(liveMin, lClock, 1440)
		return (rDiff >= -maxMin && rDiff <= maxMin) || (lDiff >= -maxMin && lDiff <= maxMin)
	})
}

func isHourOfDayClockNear(recH, liveH int, recordedAt, now time.Time) bool {
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rDiff := circularModDiff(recH, recT.Hour(), 24)
		lDiff := circularModDiff(liveH, liveT.Hour(), 24)
		return (rDiff >= -maxBareHourOffset && rDiff <= maxBareHourOffset) ||
			(lDiff >= -maxBareHourOffset && lDiff <= maxBareHourOffset)
	})
}

func parseOutsideClockEpochPair(rec, live string, recordedAt, now time.Time) (time.Time, time.Time, bool) {
	if len(rec) != len(live) || (len(rec) != 10 && len(rec) != 13) {
		return time.Time{}, time.Time{}, false
	}
	if !isAllOutsideClockDigits(rec) || !isAllOutsideClockDigits(live) {
		return time.Time{}, time.Time{}, false
	}
	rv, err1 := strconv.ParseInt(rec, 10, 64)
	lv, err2 := strconv.ParseInt(live, 10, 64)
	if err1 != nil || err2 != nil {
		return time.Time{}, time.Time{}, false
	}
	var rTime, lTime time.Time
	if len(rec) == 10 {
		rTime = time.Unix(rv, 0).UTC()
		lTime = time.Unix(lv, 0).UTC()
	} else {
		rTime = time.UnixMilli(rv).UTC()
		lTime = time.UnixMilli(lv).UTC()
	}
	// Require BOTH epochs to lie within +/-400 days of their clocks so random
	// 10/13-digit IDs or phone numbers are never mistaken for clock epochs.
	if !withinDuration(rTime.Sub(recordedAt), MaxRelativeTimeOffset) ||
		!withinDuration(lTime.Sub(now), MaxRelativeTimeOffset) {
		return time.Time{}, time.Time{}, false
	}
	return rTime, lTime, true
}

func isAllOutsideClockDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isASCIIDigitByte(s[i]) {
			return false
		}
	}
	return true
}

func matchOutsideClockEpoch(rTime, lTime, recordedAt, now time.Time) bool {
	if (isMidnightTime(rTime) && isMidnightTime(lTime)) || (isEndOfDayTime(rTime) && isEndOfDayTime(lTime)) {
		rDate := time.Date(rTime.Year(), rTime.Month(), rTime.Day(), 0, 0, 0, 0, time.UTC)
		lDate := time.Date(lTime.Year(), lTime.Month(), lTime.Day(), 0, 0, 0, 0, time.UTC)
		if matchOutsideCalendarDay(rDate, lDate, recordedAt, now) {
			return true
		}
	}
	if forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rIn := rTime.In(recT.Location())
		lIn := lTime.In(liveT.Location())
		if !((isMidnightTime(rIn) && isMidnightTime(lIn)) || (isEndOfDayTime(rIn) && isEndOfDayTime(lIn))) {
			return false
		}
		rValDay := time.Date(rIn.Year(), rIn.Month(), rIn.Day(), 0, 0, 0, 0, time.UTC)
		lValDay := time.Date(lIn.Year(), lIn.Month(), lIn.Day(), 0, 0, 0, 0, time.UTC)
		return matchOutsideCalendarDayInClock(rValDay, lValDay, recT, liveT)
	}) {
		return true
	}
	if matchOutsideInstantGrid(rTime.UTC(), lTime.UTC(), recordedAt.UTC(), now.UTC()) {
		return true
	}
	rOff := rTime.Sub(recordedAt)
	lOff := lTime.Sub(now)
	return withinDuration(lOff-rOff, outsideClockTimeTolerance)
}

func checkOutsideCalendarDatePair(rec, live string, recordedAt, now time.Time) (mismatch, parsed bool) {
	anyClockNear := false

	recDK := plainDateKind(rec)
	liveDK := plainDateKind(live)
	if recDK != plainDateNone && recDK == liveDK {
		layout := recDK.layout()
		if rDate, err1 := time.Parse(layout, rec); err1 == nil {
			if lDate, err2 := time.Parse(layout, live); err2 == nil {
				parsed = true
				if matchOutsideCalendarDay(rDate, lDate, recordedAt, now) {
					return false, true
				}
				if isCalendarDayClockNear(rDate, lDate, recordedAt, now) {
					anyClockNear = true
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
				if matchOutsideCalendarDay(rDate, lDate, recordedAt, now) {
					return false, true
				}
				if isCalendarDayClockNear(rDate, lDate, recordedAt, now) {
					anyClockNear = true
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
				if matchOutsideCalendarDay(rDate, lDate, recordedAt, now) {
					return false, true
				}
				if isCalendarDayClockNear(rDate, lDate, recordedAt, now) {
					anyClockNear = true
				}
			}
		}
	}

	if !parsed {
		return false, false
	}
	return anyClockNear, true
}

func matchOutsideClockJSON(recJSON string, recordedAt time.Time, liveJSON string, now time.Time) (mismatch, ok bool) {
	recVal, ok1 := decodeOutsideClockJSON(recJSON)
	if !ok1 {
		return false, false
	}
	liveVal, ok2 := decodeOutsideClockJSON(liveJSON)
	if !ok2 {
		return false, false
	}
	return walkOutsideClockJSON(recVal, liveVal, recordedAt, now, "", 0), true
}

func decodeOutsideClockJSON(s string) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader([]byte(s)))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, false
	}
	return v, true
}

func walkOutsideClockJSON(recVal, liveVal any, recordedAt, now time.Time, key string, depth int) bool {
	if depth > maxOutsideClockJSONDepth {
		return false
	}
	switch rv := recVal.(type) {
	case map[string]any:
		lv, ok := liveVal.(map[string]any)
		if !ok {
			return false
		}
		for k, rChild := range rv {
			lChild, exists := lv[k]
			if !exists {
				continue
			}
			if walkOutsideClockJSON(rChild, lChild, recordedAt, now, k, depth+1) {
				return true
			}
		}
	case []any:
		lv, ok := liveVal.([]any)
		if !ok || len(rv) != len(lv) {
			return false
		}
		limit := len(rv)
		if limit > maxOutsideClockSliceLen {
			limit = maxOutsideClockSliceLen
		}
		// Remove equal elements first so reordered date sets (e.g. Python set
		// serialization ["2026-12-26","2026-12-27"] vs ["2026-12-27","2026-12-26"])
		// are not falsely refused while genuine differences still fail.
		recRem, liveRem := cancelEqualJSONElements(rv[:limit], lv[:limit])
		for i := 0; i < len(recRem) && i < len(liveRem); i++ {
			if walkOutsideClockJSON(recRem[i], liveRem[i], recordedAt, now, key, depth+1) {
				return true
			}
		}
	case string:
		lv, ok := liveVal.(string)
		if !ok || rv == lv {
			return false
		}
		rNorm := unescapeOutsideClockPercent(rv)
		lNorm := unescapeOutsideClockPercent(lv)
		if rNorm == lNorm {
			return false
		}
		allowBareHour := isHourFieldKey(key)
		if m, parsed := matchOutsideClockLeaf(rNorm, recordedAt, lNorm, now, allowBareHour); parsed {
			return m
		}
	case json.Number:
		lv, ok := liveVal.(json.Number)
		if !ok {
			return false
		}
		rs, ls := rv.String(), lv.String()
		if rs == ls {
			return false
		}
		if isHourFieldKey(key) {
			if rh, ok1 := parseJSONHourNumber(rs); ok1 {
				if lh, ok2 := parseJSONHourNumber(ls); ok2 {
					if !isHourOfDayClockNear(rh, lh, recordedAt, now) {
						return false
					}
					return !matchCrossZoneHourOfDay(rh, lh, recordedAt, now)
				}
			}
		}
		if rEpoch, lEpoch, ok := parseOutsideClockEpochPair(rs, ls, recordedAt, now); ok {
			return !matchOutsideClockEpoch(rEpoch, lEpoch, recordedAt, now)
		}
	}
	return false
}

func cancelEqualJSONElements(recArr, liveArr []any) (recRem, liveRem []any) {
	liveKeys := make([]string, len(liveArr))
	liveCounts := make(map[string]int, len(liveArr))
	for i, el := range liveArr {
		k := canonicalOutsideClockJSONKey(el)
		liveKeys[i] = k
		liveCounts[k]++
	}
	matchedCounts := make(map[string]int, len(recArr))
	for _, el := range recArr {
		k := canonicalOutsideClockJSONKey(el)
		if liveCounts[k] > 0 {
			liveCounts[k]--
			matchedCounts[k]++
		} else {
			recRem = append(recRem, el)
		}
	}
	if len(recRem) == 0 {
		return nil, nil
	}
	for i, el := range liveArr {
		k := liveKeys[i]
		if matchedCounts[k] > 0 {
			matchedCounts[k]--
		} else {
			liveRem = append(liveRem, el)
		}
	}
	return recRem, liveRem
}

func canonicalOutsideClockJSONKey(v any) string {
	switch x := v.(type) {
	case string:
		return "s:" + x
	case json.Number:
		return "n:" + x.String()
	case bool:
		if x {
			return "b:1"
		}
		return "b:0"
	case nil:
		return "null"
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return ""
		}
		return "j:" + string(b)
	}
}

func parseJSONHourNumber(s string) (int, bool) {
	if len(s) == 0 || len(s) > 2 || !isAllOutsideClockDigits(s) {
		return 0, false
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < 0 || v > 23 {
		return 0, false
	}
	return v, true
}

func isHourFieldKey(key string) bool {
	if key == "" {
		return false
	}
	return hasHourLabelPrefix(key + ":")
}

func matchOutsideClockMultiToken(rec string, recordedAt time.Time, live string, now time.Time) bool {
	recToks := tokenizeOutsideClockText(rec)
	liveToks := tokenizeOutsideClockText(live)
	if len(recToks) <= 1 || len(recToks) != len(liveToks) {
		return false
	}
	for i := range recToks {
		rt := recToks[i]
		lt := liveToks[i]
		if rt == lt {
			continue
		}
		if m, parsed := matchOutsideClockLeaf(rt, recordedAt, lt, now, false); parsed && m {
			return true
		}
	}
	return false
}

// tokenizeOutsideClockText splits SQL, query strings, or delimited text into
// comparable tokens while keeping quoted literals ('2026-12-26 00:05:07') and
// adjacent unquoted date+time pairs intact.
func tokenizeOutsideClockText(s string) []string {
	var raw []string
	n := len(s)
	i := 0
	for i < n && len(raw) < maxOutsideClockTokens {
		for i < n && isOutsideClockTokenSep(s[i]) {
			i++
		}
		if i >= n {
			break
		}
		if s[i] == '\'' || s[i] == '"' {
			q := s[i]
			i++
			start := i
			for i < n {
				if s[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if s[i] == q {
					if q == '\'' && i+1 < n && s[i+1] == '\'' {
						i += 2
						continue
					}
					break
				}
				i++
			}
			raw = append(raw, s[start:i])
			if i < n && s[i] == q {
				i++
			}
			continue
		}
		start := i
		for i < n && !isOutsideClockTokenSep(s[i]) && s[i] != '\'' && s[i] != '"' {
			i++
		}
		raw = append(raw, s[start:i])
	}
	if len(raw) <= 1 {
		return raw
	}
	out := make([]string, 0, len(raw))
	for j := 0; j < len(raw); j++ {
		if j+1 < len(raw) && isDateTokenSuffix(raw[j]) && isTimeOfDayToken(raw[j+1]) {
			out = append(out, raw[j]+" "+raw[j+1])
			j++
			continue
		}
		out = append(out, raw[j])
	}
	return out
}

func isOutsideClockTokenSep(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', ',', ';', '(', ')', '&', '?':
		return true
	}
	return false
}

func isDateTokenSuffix(tok string) bool {
	if len(tok) < 10 {
		return false
	}
	tail := tok[len(tok)-10:]
	if tail[4] != '-' || tail[7] != '-' {
		return false
	}
	if len(tok) > 10 && isASCIIAlnumByte(tok[len(tok)-11]) {
		return false
	}
	_, _, _, ok := parseDelimitedYMD(tail)
	return ok
}

func isTimeOfDayToken(tok string) bool {
	if len(tok) < 8 {
		return false
	}
	head := tok[:8]
	if _, ok := parseCrossZoneHourMinSec(head); !ok {
		return false
	}
	if len(tok) == 8 {
		return true
	}
	// Allow trailing non-alnum boundary (e.g. Redis ZREVRANGEBYLEX '~') or
	// fractional seconds / zone suffix.
	switch tok[8] {
	case '.', 'Z', 'z', '+', '-', '~':
		return true
	}
	return false
}
