package dynamicval

import (
	"bytes"
	"encoding/json"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxOutsideClockLen       = 65536
	maxOutsideClockSliceLen  = 256
	maxOutsideClockJSONDepth = 16
	maxOutsideClockTokens    = 256
	// outsideClockTimeTolerance allows small pre-call capture lags and poller
	// drifts (e.g. a slow 25s startup call or 30s-95s heartbeat/since drift)
	// while still refusing >=1h and >=1d clock mismatches.
	outsideClockTimeTolerance = 5 * time.Minute
	maxProcessStartLiveAge    = 30 * time.Minute
	maxOutsideYearMonths      = 13
	maxOutsideISOWeeks        = 54
)

type processStartKind uint8

const (
	processStartNone processStartKind = iota
	processStartAmbiguous
	processStartUnambiguous
)

var outsideClockSubHourGridSteps = [6]time.Duration{
	time.Hour,
	30 * time.Minute,
	15 * time.Minute,
	10 * time.Minute,
	5 * time.Minute,
	time.Minute,
}

var outsideClockGridSteps = [12]time.Duration{
	12 * time.Hour,
	8 * time.Hour,
	6 * time.Hour,
	4 * time.Hour,
	3 * time.Hour,
	2 * time.Hour,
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
// year-month, ISO week, date-hour, date-hour-minute, full date+time,
// clock-near Unix epoch, time-of-day, or explicitly labelled hour whose
// distance from the replay clock does NOT match the recorded value's distance
// from the recording clock.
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
//   - Standalone clock tokens (dates, year-months, ISO weeks, date-hours,
//     date-hour-minutes, RFC3339, naive ISO-T, SQL timestamps, AmzDate,
//     compact timestamps, 10/13-digit clock-near Unix epochs, HH:MM, HH:MM:SS).
//   - Single embedded clock spans inside shared prefixes/suffixes (Redis keys
//     such as "visits:2026-12-26", "log:2026-12-26:14", "[2026-12-26 00:05:07~",
//     "[ts:2026-12-26 00:05:07~", URL paths/queries including %XX and '+'
//     form-escaped forms, single-difference SQL queries and JSON payloads).
//   - Multi-field JSON objects/arrays (reordered keys, date-bearing keys,
//     ordered rolling date arrays and unordered equal-date sets, sibling
//     UUIDs, numeric epochs, 8-digit compact date numbers, and numeric hour
//     fields) and multi-token / compound SQL, path, key, range, and query
//     strings.
func OutsideToInsideClockMismatch(recorded string, recordedAt time.Time, live string, now time.Time) bool {
	return OutsideToInsideClockMismatchWithOptions(recorded, recordedAt, live, now, Options{})
}

// OutsideToInsideClockMismatchWithOptions extends OutsideToInsideClockMismatch
// with per-call options. When opts.HasInboundDay is non-nil and recorded !=
// live:
//   - Plain calendar dates whose live calendar day came from the open test's
//     own inbound request are refused (true), except rolling lists or maps of
//     >=2 plain dates that all shift consistently by the clock and include at
//     least one non-inbound live date.
//   - Timed values (date-hour, date-hour-minute, full datetimes, and Unix
//     epochs) whose live day differs from recorded and matches an inbound day
//     are refused when the live value is a day boundary (00:00:00/23:59:59), a
//     literal known inbound value (opts.IsKnownValue), or neither near now /
//     sub-hour rounding grid nor at a matching clock-relative offset from
//     recordedAt/now within tolerance.
//   - Only the live value is checked against opts.HasInboundDay, so a recorded
//     date that happened to match the inbound day never trips a next-day
//     clock-shifted call.
func OutsideToInsideClockMismatchWithOptions(recorded string, recordedAt time.Time, live string, now time.Time, opts Options) bool {
	if recorded == "" || live == "" || recorded == live {
		return false
	}
	if recordedAt.IsZero() {
		return false
	}
	if len(recorded) > maxOutsideClockLen || len(live) > maxOutsideClockLen {
		return false
	}
	if opts.FieldName != "" && isOutsideClockFieldPairNoised(opts, opts.FieldName, leafFieldName(opts.FieldName), recorded, live) {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	scratchOpts := opts
	if opts.ClockZonePin != nil {
		scratchOpts.ClockZonePin = opts.ClockZonePin.Clone()
	}
	if outsideToInsideClockMismatchOne(recorded, recordedAt, live, now, scratchOpts) {
		return true
	}
	if opts.ClockZonePin != nil && !opts.ClockZonePin.CommitFrom(scratchOpts.ClockZonePin) {
		return true
	}
	return false
}

func outsideToInsideClockMismatchOne(recorded string, recordedAt time.Time, live string, now time.Time, opts Options) bool {
	if recorded == "" || live == "" || recorded == live {
		return false
	}
	if recordedAt.IsZero() {
		return false
	}
	if len(recorded) > maxOutsideClockLen || len(live) > maxOutsideClockLen {
		return false
	}
	if opts.FieldName != "" && isOutsideClockFieldPairNoised(opts, opts.FieldName, leafFieldName(opts.FieldName), recorded, live) {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}

	// Path 1: JSON object or array decoded from raw input (before URL percent
	// unescaping so literal "%22"/"%0A" inside JSON strings never corrupts
	// JSON syntax, and reordered keys or date arrays are handled before raw
	// prefix/suffix scanning).
	recTrim := strings.TrimSpace(recorded)
	liveTrim := strings.TrimSpace(live)
	if len(recTrim) >= 2 && len(liveTrim) >= 2 &&
		((recTrim[0] == '{' && recTrim[len(recTrim)-1] == '}' && liveTrim[0] == '{' && liveTrim[len(liveTrim)-1] == '}') ||
			(recTrim[0] == '[' && recTrim[len(recTrim)-1] == ']' && liveTrim[0] == '[' && liveTrim[len(liveTrim)-1] == ']')) {
		if mismatch, ok := matchOutsideClockJSON(recTrim, recordedAt, liveTrim, now, opts); ok {
			return mismatch
		}
	}

	recNorm := unescapeOutsideClockPercent(recorded)
	liveNorm := unescapeOutsideClockPercent(live)
	if recNorm == liveNorm {
		return false
	}

	// Path 2: standalone clock token or single embedded clock span.
	leafKey := leafFieldName(opts.FieldName)
	allowBareHour := isNumericHourFieldKey(leafKey)
	startKind := processStartKeyKind(leafKey)
	skipDuration := isDurationFieldKey(leafKey)
	if mismatch, parsed := matchOutsideClockLeaf(recNorm, recordedAt, liveNorm, now, allowBareHour, startKind, skipDuration, opts.FieldName, opts); parsed {
		return mismatch
	}

	// Path 3: multi-token SQL / query / compound path / key / range text where
	// multiple clock spans or sibling dynamic tokens (such as UUIDs) differ.
	return matchOutsideClockMultiToken(recNorm, recordedAt, liveNorm, now, opts)
}

func isOutsideClockFieldNoised(opts Options, fieldPath, leafKey string) bool {
	if opts.IsNoisedField == nil {
		return false
	}
	if fieldPath != "" {
		if opts.IsNoisedField(fieldPath) {
			return true
		}
		if !strings.HasPrefix(fieldPath, "body.") && opts.IsNoisedField("body."+fieldPath) {
			return true
		}
		return false
	}
	if leafKey != "" && opts.IsNoisedField(leafKey) {
		return true
	}
	return false
}

func isOutsideClockFieldPairNoised(opts Options, fieldPath, leafKey, recVal, liveVal string) bool {
	if isOutsideClockFieldNoised(opts, fieldPath, leafKey) {
		return true
	}
	if opts.IsNoisedFieldPair == nil || (recVal == "" && liveVal == "") {
		return false
	}
	if fieldPath != "" {
		if opts.IsNoisedFieldPair(fieldPath, recVal, liveVal) {
			return true
		}
		if !strings.HasPrefix(fieldPath, "body.") && opts.IsNoisedFieldPair("body."+fieldPath, recVal, liveVal) {
			return true
		}
		return false
	}
	if leafKey != "" && opts.IsNoisedFieldPair(leafKey, recVal, liveVal) {
		return true
	}
	return false
}

func outsideClockJSONScalarPair(rChild, lChild any) (string, string, bool) {
	switch rv := rChild.(type) {
	case string:
		lv, ok := lChild.(string)
		return rv, lv, ok
	case json.Number:
		lv, ok := lChild.(json.Number)
		if !ok {
			return "", "", false
		}
		return rv.String(), lv.String(), true
	}
	return "", "", false
}

// OutsideToInsideClockMismatchAny reports whether any aligned positional
// element pair (recordedVals[i], liveVals[i]) fails
// OutsideToInsideClockMismatch. Positional alignment is preserved for ordered
// parameter lists such as SQL from/to bind values or Redis RESP arguments.
// Returns false if lengths differ, either slice is empty, or recordedAt is zero.
func OutsideToInsideClockMismatchAny(recordedVals []string, recordedAt time.Time, liveVals []string, now time.Time) bool {
	return OutsideToInsideClockMismatchAnyWithOptions(recordedVals, recordedAt, liveVals, now, Options{})
}

// OutsideToInsideClockMismatchAnyWithOptions extends
// OutsideToInsideClockMismatchAny with per-call options.
func OutsideToInsideClockMismatchAnyWithOptions(recordedVals []string, recordedAt time.Time, liveVals []string, now time.Time, opts Options) bool {
	if len(recordedVals) == 0 || len(recordedVals) != len(liveVals) || recordedAt.IsZero() {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	scratchOpts := opts
	if opts.ClockZonePin != nil {
		scratchOpts.ClockZonePin = opts.ClockZonePin.Clone()
	}
	limit := len(recordedVals)
	if limit > maxOutsideClockSliceLen {
		limit = maxOutsideClockSliceLen
	}
	for i := 0; i < limit; i++ {
		if outsideToInsideClockMismatchOne(recordedVals[i], recordedAt, liveVals[i], now, scratchOpts) {
			return true
		}
	}
	if opts.ClockZonePin != nil && !opts.ClockZonePin.CommitFrom(scratchOpts.ClockZonePin) {
		return true
	}
	return false
}

// HasInboundLiveDate reports whether live carries a calendar day matching
// opts.HasInboundDay (in plain ISO, compact, slash, dot, named, datetime,
// embedded key/path/JSON, or standalone clock-near Unix epoch form).
func HasInboundLiveDate(live string, opts Options) bool {
	if opts.HasInboundDay == nil || live == "" || len(live) > maxOutsideClockLen {
		return false
	}
	found := false
	extractCalendarDaysFromString(live, func(packed uint32) {
		if found || packed == 0 {
			return
		}
		y := int(packed / 10000)
		m := int((packed / 100) % 100)
		d := int(packed % 100)
		if opts.HasInboundDay(y, m, d) {
			found = true
		}
	})
	if found {
		return true
	}
	trimmed := trimASCIIWhitespace(live)
	if (len(trimmed) == 10 || len(trimmed) == 13 || len(trimmed) == 16 || len(trimmed) == 19) && isAllOutsideClockDigits(trimmed) {
		if v, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
			var t time.Time
			maxOff := MaxRelativeTimeOffset
			switch len(trimmed) {
			case 10:
				t = time.Unix(v, 0).UTC()
			case 13:
				t = time.UnixMilli(v).UTC()
			case 16:
				t = time.UnixMicro(v).UTC()
				maxOff = outsideClockTimeTolerance
			case 19:
				t = time.Unix(0, v).UTC()
				maxOff = outsideClockTimeTolerance
			}
			now := opts.Now
			if now.IsZero() {
				now = time.Now()
			}
			if withinDuration(t.Sub(now), maxOff) && isInboundEpochDay(t, now, opts) {
				return true
			}
		}
	}
	return false
}

func isInboundEpochDay(lEpoch, now time.Time, opts Options) bool {
	if opts.HasInboundDay == nil {
		return false
	}
	loc := now.Location()
	if loc == nil {
		loc = time.UTC
	}
	lIn := lEpoch.In(loc)
	if opts.HasInboundDay(lIn.Year(), int(lIn.Month()), lIn.Day()) {
		return true
	}
	if loc != time.UTC && (isMidnightTime(lEpoch) || isEndOfDayTime(lEpoch)) {
		lUTC := lEpoch.UTC()
		if opts.HasInboundDay(lUTC.Year(), int(lUTC.Month()), lUTC.Day()) {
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
	return normalizeQueryPlusNamedDate(normalizeQueryPlusDateTime(s))
}

// normalizeQueryPlusNamedDate replaces form-encoded '+' inside English
// month-day-year query values (e.g. "Dec+26,+2026" or "December+26,+2026"
// produced by url.Values.Encode after '%2C' unescaping) with spaces without
// altering timezone offsets or arithmetic expressions.
func normalizeQueryPlusNamedDate(s string) string {
	if strings.IndexByte(s, '+') < 0 || strings.IndexByte(s, ',') < 0 {
		return s
	}
	n := len(s)
	var b strings.Builder
	last := 0
	for i := 0; i+11 <= n; i++ {
		c := s[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')) {
			continue
		}
		if i > 0 && isASCIIAlnumByte(s[i-1]) {
			continue
		}
		mEnd := i
		for mEnd < n && mEnd-i < 9 && ((s[mEnd] >= 'a' && s[mEnd] <= 'z') || (s[mEnd] >= 'A' && s[mEnd] <= 'Z')) {
			mEnd++
		}
		if mEnd-i < 3 || mEnd >= n || s[mEnd] != '+' {
			continue
		}
		mo, _, _, ok := parseEnglishMonthName(s[i:mEnd])
		if !ok {
			continue
		}
		d, afterDay, ok := parseOneOrTwoDigitsInRange(s, mEnd+1, 1, 31)
		if !ok || afterDay+6 > n || s[afterDay] != ',' || s[afterDay+1] != '+' {
			continue
		}
		yStart := afterDay + 2
		yEnd := yStart + 4
		if !isAllDigits(s[yStart:yEnd]) || (yEnd < n && isASCIIAlnumByte(s[yEnd])) {
			continue
		}
		y := int(s[yStart]-'0')*1000 + int(s[yStart+1]-'0')*100 + int(s[yStart+2]-'0')*10 + int(s[yStart+3]-'0')
		if !isValidCalendarYMD(y, mo, d) {
			continue
		}
		if b.Len() == 0 {
			b.Grow(n)
		}
		b.WriteString(s[last:mEnd])
		b.WriteByte(' ')
		b.WriteString(s[mEnd+1 : afterDay+1])
		b.WriteByte(' ')
		b.WriteString(s[yStart:yEnd])
		last = yEnd
		i = yEnd - 1
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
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

func matchOutsideClockLeaf(rec string, recordedAt time.Time, live string, now time.Time, allowBareHour bool, startKind processStartKind, skipDuration bool, fieldKey string, opts Options) (mismatch, parsed bool) {
	if rec == "" || live == "" || rec == live {
		return false, false
	}
	if len(rec) <= maxCrossZoneEmbeddedSpan && len(live) <= maxCrossZoneEmbeddedSpan {
		if m, p := checkOutsideClockTokenPair(rec, live, recordedAt, now, allowBareHour, startKind, skipDuration, fieldKey, opts, true); p {
			return m, true
		}
	}
	if len(rec) <= maxOutsideClockLen && len(live) <= maxOutsideClockLen {
		return matchEmbeddedOutsideClock(rec, recordedAt, live, now, opts)
	}
	return false, false
}

func matchEmbeddedOutsideClock(recorded string, recordedAt time.Time, live string, now time.Time, opts Options) (mismatch, parsed bool) {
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
		if isInvalidExtraDateFormHourAt(recorded, start) || isInvalidExtraDateFormHourAt(live, start) {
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
			startKind := processStartNone
			skipDuration := false
			fieldKey := ""
			if start > 0 {
				startKind = processStartTimePrefixKind(recorded[:start])
				skipDuration = hasDurationPrefix(recorded[:start])
				fieldKey, _ = extractPrefixFieldKey(recorded[:start])
			}
			allowUnpinned := sufLen == 0 && start > 0 && recorded[start-1] == '=' && fieldKey != "" && start == len(fieldKey)+1
			if m, ok := checkOutsideClockTokenPair(rSpan, lSpan, recordedAt, now, allowBareHour, startKind, skipDuration, fieldKey, opts, allowUnpinned); ok {
				return m, true
			}
		}
	}
	return false, false
}

func isInvalidExtraDateFormHourAt(s string, start int) bool {
	if start >= len(s) || s[start] != 'y' {
		return false
	}
	end := start + maxExtraDateFormLen
	if end > len(s) {
		end = len(s)
	}
	return isInvalidExtraDateFormHour(s[start:end])
}

func checkOutsideClockTokenPair(rec, live string, recordedAt, now time.Time, allowBareHour bool, startKind processStartKind, skipDuration bool, fieldKey string, opts Options, allowUnpinnedZonePin bool) (mismatch, parsed bool) {
	if fieldKey != "" && isOutsideClockFieldPairNoised(opts, fieldKey, leafFieldName(fieldKey), rec, live) {
		return false, true
	}
	// 1. Minute-precision date-hour-minute.
	if rt, rSig, ok1 := parseCrossZoneDateHourMinute(rec); ok1 {
		if lt, lSig, ok2 := parseCrossZoneDateHourMinute(live); ok2 && rSig == lSig {
			if shouldVetoInboundWallTime(live, rt, lt, recordedAt, now, true, false, opts) {
				return true, true
			}
			if !isWallTimeClockNear(rt, lt, recordedAt, now) {
				return false, true
			}
			return !matchOutsideMinuteInstant(rt, lt, recordedAt, now), true
		}
		return false, false
	}

	// 2. Full date+time (RFC3339, naive ISO-T, SQL timestamp, AmzDate, compact).
	if rTime, lTime, rFmt, lFmt, ok := parseCrossZoneFullDateTimePair(rec, live); ok {
		if startKind != processStartNone && isPastProcessStartFullDateTime(rTime, lTime, rFmt, lFmt, recordedAt, now, startKind) {
			return false, true
		}
		if shouldVetoInboundFullDateTime(live, rTime, lTime, rFmt, lFmt, recordedAt, now, fieldKey, opts) {
			return true, true
		}
		if !isFullDateTimeClockNear(rTime, lTime, rFmt, lFmt, recordedAt, now) {
			return false, true
		}
		return !matchOutsideFullDateTime(rTime, lTime, rFmt, lFmt, recordedAt, now, fieldKey, opts, allowUnpinnedZonePin), true
	}

	// 3. Time-of-day HH:MM:SS or HH:MM.
	if rSec, ok1 := parseCrossZoneHourMinSec(rec); ok1 {
		if lSec, ok2 := parseCrossZoneHourMinSec(live); ok2 {
			if skipDuration || !isSecondOfDayClockNear(rSec, lSec, recordedAt, now) {
				return false, true
			}
			return !matchOutsideSecondOfDay(rSec, lSec, recordedAt, now), true
		}
		return false, false
	}
	if rh, rmi, ok1 := parseCrossZoneHourMinute(rec); ok1 {
		if lh, lmi, ok2 := parseCrossZoneHourMinute(live); ok2 {
			if skipDuration {
				return false, true
			}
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
			if shouldVetoInboundWallTime(live, rt, lt, recordedAt, now, false, true, opts) {
				return true, true
			}
			if !isWallTimeClockNear(rt, lt, recordedAt, now) {
				return false, true
			}
			return !matchOutsideHourInstant(rt, lt, recordedAt, now), true
		}
		return false, false
	}

	// 5. 10-digit (s), 13-digit (ms), 16-digit (us), or 19-digit (ns) clock-near Unix epochs.
	if rEpoch, lEpoch, ok := parseOutsideClockEpochPair(rec, live, recordedAt, now); ok {
		if startKind != processStartNone && isPastProcessStartEpoch(rEpoch, lEpoch, recordedAt, now, startKind) {
			return false, true
		}
		if shouldVetoInboundEpoch(live, rEpoch, lEpoch, recordedAt, now, opts) {
			return true, true
		}
		return !matchOutsideClockEpoch(rEpoch, lEpoch, recordedAt, now), true
	}

	// 6. Plain calendar dates (all layouts supported by clock_cross_zone.go).
	if m, p := checkOutsideCalendarDatePair(rec, live, recordedAt, now, opts); p {
		return m, true
	}

	// 7. Year-month (YYYY-MM, YYYY.MM, YYYY/MM, or partitioned
	//    year=YYYY/month=M(M), y=YYYY&m=M(M)) within +/-13 months.
	if ry, rm, rSep, ok1 := parseYearMonth(rec); ok1 {
		if ly, lm, lSep, ok2 := parseYearMonth(live); ok2 && rSep == lSep {
			if !isYearMonthClockNear(ry, rm, ly, lm, recordedAt, now) {
				return false, true
			}
			return !matchOutsideYearMonth(ry, rm, ly, lm, recordedAt, now), true
		}
		return false, false
	}
	if ry, rm, rSig, ok1 := parsePartitionedYearMonth(rec); ok1 {
		if ly, lm, lSig, ok2 := parsePartitionedYearMonth(live); ok2 && rSig == lSig {
			return !matchOutsideYearMonth(ry, rm, ly, lm, recordedAt, now), true
		}
		return false, false
	}

	// 8. ISO year-week (YYYY-Www, YYYYWww) within +/-54 weeks.
	if ry, rw, rSep, rW, ok1 := parseYearISOWeek(rec); ok1 && rw >= 1 {
		if ly, lw, lSep, lW, ok2 := parseYearISOWeek(live); ok2 && lw >= 1 && rSep == lSep && rW == lW {
			rMon, okR := isoWeekMondayUTC(ry, rw)
			lMon, okL := isoWeekMondayUTC(ly, lw)
			if okR && okL {
				if !isISOWeekClockNear(rMon, lMon, recordedAt, now) {
					return false, true
				}
				return !matchOutsideISOWeek(rMon, lMon, recordedAt, now), true
			}
		}
		return false, false
	}

	// 9. Bare 2-digit hour (00..23) only under an explicit hour label.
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

	// 10. Static non-day fragments and picture dimensions (e.g. y=1080 vs y=720,
	//     day=25 vs day=26, month=11 vs month=12, x=1920&y=1080 vs x=1280&y=720)
	//     recorded outside a test must never answer a differing live value.
	if isStaticNonDayFragmentPair(rec, live) {
		return true, true
	}

	return false, false
}

func parsePartitionedYearMonth(s string) (y, mo int, sig uint32, ok bool) {
	y, mo, sig, end, ok := parsePartitionedYearMonthPrefix(s, 0)
	if !ok || end != len(s) {
		return 0, 0, 0, false
	}
	return y, mo, sig, true
}

func parsePartitionedYearMonthPrefix(s string, start int) (y, mo int, sig uint32, end int, ok bool) {
	n := len(s)
	if start >= n || s[start] != 'y' {
		return 0, 0, 0, 0, false
	}
	pos := start
	longForm := false
	switch {
	case pos+5 <= n && s[pos:pos+5] == "year=":
		longForm = true
		pos += 5
	case pos+2 <= n && s[pos:pos+2] == "y=":
		pos += 2
	default:
		return 0, 0, 0, 0, false
	}
	if pos+4 >= n || !isAllDigits(s[pos:pos+4]) {
		return 0, 0, 0, 0, false
	}
	y = int(s[pos]-'0')*1000 + int(s[pos+1]-'0')*100 + int(s[pos+2]-'0')*10 + int(s[pos+3]-'0')
	if y < 1970 || y > 2100 {
		return 0, 0, 0, 0, false
	}
	pos += 4
	sep := s[pos]
	if sep != '/' && sep != '&' {
		return 0, 0, 0, 0, false
	}
	pos++
	if longForm {
		if pos+6 > n || s[pos:pos+6] != "month=" {
			return 0, 0, 0, 0, false
		}
		pos += 6
	} else {
		if pos+2 > n || s[pos:pos+2] != "m=" {
			return 0, 0, 0, 0, false
		}
		pos += 2
	}
	mo, end, ok = parseOneOrTwoDigitsInRange(s, pos, 1, 12)
	if !ok || (end < n && isASCIIAlnumByte(s[end])) {
		return 0, 0, 0, 0, false
	}
	// Do not match a year/month prefix when a day= or d= segment follows.
	if end < n && s[end] == sep {
		rest := s[end+1:]
		if (longForm && strings.HasPrefix(rest, "day=")) || (!longForm && strings.HasPrefix(rest, "d=")) {
			return 0, 0, 0, 0, false
		}
	}
	return y, mo, makePartitionSig(sep, longForm, 0), end, true
}

// isStaticNonDayFragmentPair reports whether recVal and liveVal are differing
// non-day calendar fragments or static picture dimensions written as closed-list
// key=unsigned-integer tokens (e.g. "day=25" vs "day=26", "month=11" vs
// "month=12", "year=2025" vs "year=2026", "year=2026/month=11" vs
// "year=2026/month=12", "y=1080" vs "y=720", "x=1920&y=1080" vs "x=1280&y=720").
// It intentionally does NOT match arbitrary key=number tokens such as seq=,
// attempt=, retry=, hour=, ttl=, order=, or signed/decimal metrics.
func isStaticNonDayFragmentPair(recVal, liveVal string) bool {
	if len(recVal) < 3 || len(liveVal) < 3 || len(recVal) > 40 || len(liveVal) > 40 {
		return false
	}
	if isExtraDateForm(recVal) || isExtraDateForm(liveVal) {
		return false
	}
	sep := byte(0)
	for i := 0; i < len(recVal); i++ {
		c := recVal[i]
		if c == '&' || c == '/' {
			if sep == 0 {
				sep = c
			} else if sep != c {
				return false
			}
		}
	}
	if sep == 0 {
		rk, rv, ok1 := parseStaticNonDayKV(recVal)
		if !ok1 {
			return false
		}
		lk, lv, ok2 := parseStaticNonDayKV(liveVal)
		return ok2 && rk == lk && rv != lv
	}
	return matchStaticNonDayKVList(recVal, liveVal, sep)
}

func matchStaticNonDayKVList(recVal, liveVal string, sep byte) bool {
	rPos, lPos := 0, 0
	parts := 0
	diff := false
	for {
		rEnd := rPos
		for rEnd < len(recVal) && recVal[rEnd] != sep {
			rEnd++
		}
		lEnd := lPos
		for lEnd < len(liveVal) && liveVal[lEnd] != sep {
			lEnd++
		}
		rk, rv, ok1 := parseStaticNonDayKV(recVal[rPos:rEnd])
		lk, lv, ok2 := parseStaticNonDayKV(liveVal[lPos:lEnd])
		if !ok1 || !ok2 || rk != lk {
			return false
		}
		if rv != lv {
			diff = true
		}
		parts++
		if parts > 3 {
			return false
		}
		rDone := rEnd == len(recVal)
		lDone := lEnd == len(liveVal)
		if rDone != lDone {
			return false
		}
		if rDone {
			return parts >= 2 && diff
		}
		rPos = rEnd + 1
		lPos = lEnd + 1
	}
}

func parseStaticNonDayKV(s string) (key, val string, ok bool) {
	eq := -1
	for i := 0; i < len(s); i++ {
		if s[i] == '=' {
			if eq >= 0 {
				return "", "", false
			}
			eq = i
		}
	}
	if eq <= 0 || eq+1 >= len(s) {
		return "", "", false
	}
	key = s[:eq]
	val = s[eq+1:]
	if len(val) == 0 || len(val) > 6 || !isAllDigits(val) {
		return "", "", false
	}
	switch key {
	case "year", "month", "day", "y", "m", "d", "x", "w", "width", "height":
		return key, val, true
	case "h":
		// Only picture height (e.g. h=720, h=1080), never 0..23 hours.
		if isQueryPictureDimensionDigits(val, 0) {
			return key, val, true
		}
	}
	return "", "", false
}

func sameTimeOfDay(a, b time.Time) bool {
	return a.Hour() == b.Hour() &&
		a.Minute() == b.Minute() &&
		a.Second() == b.Second() &&
		a.Nanosecond() == b.Nanosecond()
}

func wallUTCClock(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.UTC)
}

func wallUTCClockWithNano(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

func isWallCloserToLocalThanUTC(rWall, recordedAt time.Time) bool {
	recLocalClock := wallUTCClock(recordedAt)
	recUTCClock := wallUTCClock(recordedAt.UTC())
	return absDuration(rWall.Sub(recLocalClock)) < absDuration(rWall.Sub(recUTCClock))
}

func isLiveWallTimeDayBound(t time.Time, minuteOnly bool) bool {
	if minuteOnly {
		return (t.Hour() == 0 && t.Minute() == 0) || (t.Hour() == 23 && t.Minute() == 59)
	}
	return isMidnightTime(t) || isEndOfDayTime(t)
}

func isLiveInstantDayBound(t, now time.Time) bool {
	if isMidnightTime(t) || isEndOfDayTime(t) {
		return true
	}
	u := t.UTC()
	if isMidnightTime(u) || isEndOfDayTime(u) {
		return true
	}
	if loc := now.Location(); loc != nil && loc != time.UTC {
		l := t.In(loc)
		if isMidnightTime(l) || isEndOfDayTime(l) {
			return true
		}
	}
	return false
}

func isWallTimeOnClockGrid(lWall, clockWall time.Time) bool {
	if withinDuration(lWall.Sub(clockWall), outsideClockTimeTolerance) {
		return true
	}
	clockSec := wallUTCClock(clockWall)
	for _, step := range outsideClockSubHourGridSteps {
		if lWall.Equal(clockSec.Truncate(step)) {
			return true
		}
	}
	return false
}

func isLiveWallNearNowOrGrid(lWall, now time.Time) bool {
	if isWallTimeOnClockGrid(lWall, wallUTCClockWithNano(now.UTC())) {
		return true
	}
	if loc := now.Location(); loc != nil && loc != time.UTC {
		if isWallTimeOnClockGrid(lWall, wallUTCClockWithNano(now.In(loc))) {
			return true
		}
	}
	return false
}

func isLiveInstantNearNowOrGrid(lTime, now time.Time) bool {
	if withinDuration(lTime.Sub(now), outsideClockTimeTolerance) {
		return true
	}
	if isWallTimeOnClockGrid(wallUTCClockWithNano(lTime.UTC()), wallUTCClockWithNano(now.UTC())) {
		return true
	}
	if loc := now.Location(); loc != nil && loc != time.UTC {
		if isWallTimeOnClockGrid(wallUTCClockWithNano(lTime.In(loc)), wallUTCClockWithNano(now.In(loc))) {
			return true
		}
	}
	if _, lOff := lTime.Zone(); lOff != 0 {
		if loc := lTime.Location(); loc != nil && loc != now.Location() {
			if isWallTimeOnClockGrid(wallUTCClockWithNano(lTime), wallUTCClockWithNano(now.In(loc))) {
				return true
			}
		}
	}
	return false
}

func hasMatchingInstantClockOffset(rTime, lTime, recordedAt, now time.Time) bool {
	rOff := rTime.Sub(recordedAt)
	lOff := lTime.Sub(now)
	if withinDuration(rOff, MaxRelativeTimeOffset) &&
		withinDuration(lOff, MaxRelativeTimeOffset) &&
		withinDuration(lOff-rOff, outsideClockTimeTolerance) {
		return true
	}
	return matchOutsideInstantGridAcrossZones(rTime, lTime, recordedAt, now)
}

func hasMatchingWallClockOffset(rWall, lWall, recordedAt, now time.Time, minuteOnly, hourOnly bool, fieldKey string, opts Options) bool {
	if hourOnly {
		return matchOutsideHourOffset(rWall, lWall, recordedAt, now)
	}
	if matchOutsideWallGrid(rWall, lWall, recordedAt, now) {
		return true
	}
	if forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		var rClock, lClock time.Time
		if minuteOnly {
			rClock = time.Date(recT.Year(), recT.Month(), recT.Day(), recT.Hour(), recT.Minute(), 0, 0, time.UTC)
			lClock = time.Date(liveT.Year(), liveT.Month(), liveT.Day(), liveT.Hour(), liveT.Minute(), 0, 0, time.UTC)
		} else {
			rClock = wallUTCClockWithNano(recT)
			lClock = wallUTCClockWithNano(liveT)
		}
		rOff := rWall.Sub(rClock)
		lOff := lWall.Sub(lClock)
		return withinDuration(rOff, MaxRelativeTimeOffset) &&
			withinDuration(lOff, MaxRelativeTimeOffset) &&
			withinDuration(lOff-rOff, outsideClockTimeTolerance)
	}) {
		return true
	}
	if !minuteOnly {
		if pz1, pz2, pinned := opts.ClockZonePin.Pair(); pinned {
			return matchOutsideNaiveClockZonePinned(rWall, lWall, recordedAt, now, pz1, pz2, outsideClockTimeTolerance)
		}
		return matchNaiveDSTTransitionWithTol(rWall, lWall, recordedAt, now, outsideClockTimeTolerance)
	}
	return false
}

func shouldVetoInboundWallTime(live string, rWall, lWall, recordedAt, now time.Time, minuteOnly, hourOnly bool, opts Options) bool {
	return shouldVetoInboundWallTimeWithKey(live, rWall, lWall, recordedAt, now, minuteOnly, hourOnly, "", opts)
}

func shouldVetoInboundWallTimeWithKey(live string, rWall, lWall, recordedAt, now time.Time, minuteOnly, hourOnly bool, fieldKey string, opts Options) bool {
	if opts.HasInboundDay == nil {
		return false
	}
	if rWall.Year() == lWall.Year() && rWall.Month() == lWall.Month() && rWall.Day() == lWall.Day() {
		return false
	}
	if !opts.HasInboundDay(lWall.Year(), int(lWall.Month()), lWall.Day()) {
		return false
	}
	if isLiveWallTimeDayBound(lWall, minuteOnly) {
		return true
	}
	if opts.IsKnownValue != nil && opts.IsKnownValue(live) {
		return true
	}
	if isLiveWallNearNowOrGrid(lWall, now) {
		return false
	}
	return !hasMatchingWallClockOffset(rWall, lWall, recordedAt, now, minuteOnly, hourOnly, fieldKey, opts)
}

func shouldVetoInboundFullDateTime(live string, rTime, lTime time.Time, rFmt, lFmt tsFormat, recordedAt, now time.Time, fieldKey string, opts Options) bool {
	if opts.HasInboundDay == nil {
		return false
	}
	if !hasExplicitDateTimeZone(rFmt) || !hasExplicitDateTimeZone(lFmt) {
		return shouldVetoInboundWallTimeWithKey(live, wallUTCClockWithNano(rTime), wallUTCClockWithNano(lTime), recordedAt, now, false, false, fieldKey, opts)
	}
	dayDiffInbound := (rTime.Year() != lTime.Year() || rTime.Month() != lTime.Month() || rTime.Day() != lTime.Day()) &&
		opts.HasInboundDay(lTime.Year(), int(lTime.Month()), lTime.Day())
	if !dayDiffInbound {
		loc := now.Location()
		if loc == nil {
			loc = time.UTC
		}
		rIn := rTime.In(loc)
		lIn := lTime.In(loc)
		dayDiffInbound = (rIn.Year() != lIn.Year() || rIn.Month() != lIn.Month() || rIn.Day() != lIn.Day()) &&
			opts.HasInboundDay(lIn.Year(), int(lIn.Month()), lIn.Day())
	}
	if !dayDiffInbound {
		rUTC := rTime.UTC()
		lUTC := lTime.UTC()
		dayDiffInbound = (rUTC.Year() != lUTC.Year() || rUTC.Month() != lUTC.Month() || rUTC.Day() != lUTC.Day()) &&
			opts.HasInboundDay(lUTC.Year(), int(lUTC.Month()), lUTC.Day())
	}
	if !dayDiffInbound {
		return false
	}
	if isLiveInstantDayBound(lTime, now) {
		return true
	}
	if opts.IsKnownValue != nil && opts.IsKnownValue(live) {
		return true
	}
	if isLiveInstantNearNowOrGrid(lTime, now) {
		return false
	}
	return !hasMatchingInstantClockOffset(rTime, lTime, recordedAt, now)
}

func shouldVetoInboundEpoch(live string, rEpoch, lEpoch, recordedAt, now time.Time, opts Options) bool {
	if opts.HasInboundDay == nil {
		return false
	}
	loc := now.Location()
	if loc == nil {
		loc = time.UTC
	}
	rIn := rEpoch.In(loc)
	lIn := lEpoch.In(loc)
	dayDiffInbound := (rIn.Year() != lIn.Year() || rIn.Month() != lIn.Month() || rIn.Day() != lIn.Day()) &&
		opts.HasInboundDay(lIn.Year(), int(lIn.Month()), lIn.Day())
	if !dayDiffInbound && loc != time.UTC {
		rUTC := rEpoch.UTC()
		lUTC := lEpoch.UTC()
		dayDiffInbound = (rUTC.Year() != lUTC.Year() || rUTC.Month() != lUTC.Month() || rUTC.Day() != lUTC.Day()) &&
			opts.HasInboundDay(lUTC.Year(), int(lUTC.Month()), lUTC.Day())
	}
	if !dayDiffInbound {
		return false
	}
	if isLiveInstantDayBound(lEpoch, now) {
		return true
	}
	if opts.IsKnownValue != nil && opts.IsKnownValue(live) {
		return true
	}
	if isLiveInstantNearNowOrGrid(lEpoch, now) {
		return false
	}
	return !hasMatchingInstantClockOffset(rEpoch, lEpoch, recordedAt, now)
}

func isPastProcessStartEpoch(rEpoch, lEpoch, recordedAt, now time.Time, kind processStartKind) bool {
	if kind == processStartNone || rEpoch.After(recordedAt) || lEpoch.After(now) {
		return false
	}
	if kind == processStartUnambiguous {
		return true
	}
	if now.Sub(lEpoch) > maxProcessStartLiveAge {
		return false
	}
	rU := rEpoch.UTC()
	lU := lEpoch.UTC()
	return rU.Hour() != lU.Hour() || rU.Minute() != lU.Minute() || rU.Second() != lU.Second()
}

func isPastProcessStartFullDateTime(rTime, lTime time.Time, rFmt, lFmt tsFormat, recordedAt, now time.Time, kind processStartKind) bool {
	if kind == processStartNone {
		return false
	}
	if hasExplicitDateTimeZone(rFmt) && hasExplicitDateTimeZone(lFmt) {
		return isPastProcessStartEpoch(rTime, lTime, recordedAt, now, kind)
	}
	if kind != processStartUnambiguous &&
		rTime.Hour() == lTime.Hour() && rTime.Minute() == lTime.Minute() && rTime.Second() == lTime.Second() {
		return false
	}
	rWall := wallUTCClockWithNano(rTime)
	lWall := wallUTCClockWithNano(lTime)
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rClock := wallUTCClockWithNano(recT)
		lClock := wallUTCClockWithNano(liveT)
		if rWall.After(rClock) || lWall.After(lClock) {
			return false
		}
		return kind == processStartUnambiguous || lClock.Sub(lWall) <= maxProcessStartLiveAge
	})
}

func matchOutsideFullDateTime(rTime, lTime time.Time, rFmt, lFmt tsFormat, recordedAt, now time.Time, fieldKey string, opts Options, allowUnpinnedZonePin bool) bool {
	if (isMidnightTime(rTime) && isMidnightTime(lTime)) ||
		(isEndOfDayTime(rTime) && isEndOfDayTime(lTime)) ||
		sameTimeOfDay(rTime, lTime) {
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
			if !((isMidnightTime(rIn) && isMidnightTime(lIn)) ||
				(isEndOfDayTime(rIn) && isEndOfDayTime(lIn)) ||
				sameTimeOfDay(rIn, lIn)) {
				return false
			}
			rValDay := time.Date(rIn.Year(), rIn.Month(), rIn.Day(), 0, 0, 0, 0, time.UTC)
			lValDay := time.Date(lIn.Year(), lIn.Month(), lIn.Day(), 0, 0, 0, 0, time.UTC)
			return matchOutsideCalendarDayInClock(rValDay, lValDay, recT, liveT)
		}) {
			return true
		}
		if matchOutsideInstantGridAcrossZones(rTime, lTime, recordedAt, now) {
			return true
		}
		if matchOutsideMonthOffsetInstant(rTime, lTime, recordedAt, now) {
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
	blockNegativeUTCFallback := false
	if opts.AppZone != nil && !hasExplicitDateTimeZone(rFmt) && !hasExplicitDateTimeZone(lFmt) {
		rInApp := time.Date(rWall.Year(), rWall.Month(), rWall.Day(), rWall.Hour(), rWall.Minute(), rWall.Second(), rWall.Nanosecond(), opts.AppZone)
		lInApp := time.Date(lWall.Year(), lWall.Month(), lWall.Day(), lWall.Hour(), lWall.Minute(), lWall.Second(), lWall.Nanosecond(), opts.AppZone)
		rOffApp := rInApp.Sub(recordedAt)
		lOffApp := lInApp.Sub(now)
		if withinDuration(rOffApp, MaxRelativeTimeOffset) &&
			withinDuration(lOffApp, MaxRelativeTimeOffset) &&
			withinDuration(lOffApp-rOffApp, outsideClockTimeTolerance) {
			return true
		}
		if isExpiryOrFutureClockFieldName(fieldKey) && rOffApp > 0 && lOffApp > 0 {
			blockNegativeUTCFallback = true
		}
	}
	if forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rClock := time.Date(recT.Year(), recT.Month(), recT.Day(), recT.Hour(), recT.Minute(), recT.Second(), recT.Nanosecond(), time.UTC)
		lClock := time.Date(liveT.Year(), liveT.Month(), liveT.Day(), liveT.Hour(), liveT.Minute(), liveT.Second(), liveT.Nanosecond(), time.UTC)
		if matchOutsideMonthOffsetTime(rWall, lWall, rClock, lClock) {
			return true
		}
		rOff := rWall.Sub(rClock)
		lOff := lWall.Sub(lClock)
		if blockNegativeUTCFallback && (rOff < -outsideClockTimeTolerance || lOff < -outsideClockTimeTolerance) {
			return false
		}
		if !withinDuration(rOff, MaxRelativeTimeOffset) || !withinDuration(lOff, MaxRelativeTimeOffset) {
			return false
		}
		return withinDuration(lOff-rOff, outsideClockTimeTolerance)
	}) {
		return true
	}
	if !hasExplicitDateTimeZone(rFmt) && !hasExplicitDateTimeZone(lFmt) {
		if pz1, pz2, pinned := opts.ClockZonePin.Pair(); pinned {
			return matchOutsideNaiveClockZonePinned(rWall, lWall, recordedAt, now, pz1, pz2, outsideClockTimeTolerance)
		}
		if allowUnpinnedZonePin && opts.ClockZonePin != nil {
			return matchOutsideNaiveClockZoneUnpinned(rWall, lWall, recordedAt, now, fieldKey, opts.ClockZonePin, opts.AppZone, outsideClockTimeTolerance, opts.ClockZonePinReadOnly)
		}
		if appZoneOffsetUnchanged(opts.AppZone, recordedAt, now) {
			return matchNaiveDSTTransitionRelative(rWall, lWall, recordedAt, now, outsideClockTimeTolerance, fieldKey)
		}
	}
	return false
}

var (
	outsideNaiveDSTZonesOnce sync.Once
	outsideNaiveDSTZones     []*time.Location
)

var outsideNaiveDSTZoneNames = []string{
	"Europe/London",
	"Europe/Berlin",
	"Europe/Helsinki",
	"Asia/Jerusalem",
	"America/St_Johns",
	"America/Halifax",
	"America/New_York",
	"America/Chicago",
	"America/Denver",
	"America/Los_Angeles",
	"America/Anchorage",
	"America/Santiago",
	"America/Asuncion",
	"America/Sao_Paulo",
	"Australia/Adelaide",
	"Australia/Sydney",
	"Pacific/Auckland",
}

func loadOutsideNaiveDSTZones() []*time.Location {
	outsideNaiveDSTZonesOnce.Do(func() {
		locs := make([]*time.Location, 0, len(outsideNaiveDSTZoneNames))
		for _, name := range outsideNaiveDSTZoneNames {
			if loc, err := time.LoadLocation(name); err == nil && loc != nil {
				locs = append(locs, loc)
			}
		}
		outsideNaiveDSTZones = locs
	})
	return outsideNaiveDSTZones
}

// matchNaiveDSTTransitionWithTol reports whether zone-less wall datetimes
// rWall and lWall represent current-clock timestamps in the same real IANA
// timezone across an actual +/-1h DST transition between recordedAt and now.
// Requires both a real 1-hour offset change (|offNow - offRec| == 3600s) in
// that zone and that both timestamps fit their clocks in that zone within tol.
func matchNaiveDSTTransitionWithTol(rWall, lWall, recordedAt, now time.Time, tol time.Duration) bool {
	for _, loc := range loadOutsideNaiveDSTZones() {
		_, offRec := recordedAt.In(loc).Zone()
		_, offNow := now.In(loc).Zone()
		diff := offNow - offRec
		if diff != 3600 && diff != -3600 {
			continue
		}
		rInLoc := time.Date(rWall.Year(), rWall.Month(), rWall.Day(), rWall.Hour(), rWall.Minute(), rWall.Second(), rWall.Nanosecond(), loc)
		lInLoc := time.Date(lWall.Year(), lWall.Month(), lWall.Day(), lWall.Hour(), lWall.Minute(), lWall.Second(), lWall.Nanosecond(), loc)
		rOff := rInLoc.Sub(recordedAt)
		lOff := lInLoc.Sub(now)
		if withinDuration(rOff, tol) &&
			withinDuration(lOff, tol) &&
			withinDuration(lOff-rOff, tol) {
			return true
		}
	}
	return false
}

// matchNaiveDSTTransitionRelative reports whether zone-less wall datetimes
// rWall and lWall sit at the same relative clock offset (within tol, up to
// MaxRelativeTimeOffset) in a real IANA timezone across an actual +/-1h DST
// transition between recordedAt and now (e.g. lone expiresAt=+1h or
// from=now-24h across EDT->EST). For expiry/future fields, pairs that already
// look like a positive future UTC expiry with a changed TTL (rOffUTC > 0 &&
// lOffUTC > 0) stay refused so UTC expiry extensions across winter->summer
// never alias a European DST zone.
func matchNaiveDSTTransitionRelative(rWall, lWall, recordedAt, now time.Time, tol time.Duration, fieldKey string) bool {
	if isExpiryOrFutureClockFieldName(fieldKey) {
		rOffUTC := rWall.Sub(wallUTCClockWithNano(recordedAt.UTC()))
		lOffUTC := lWall.Sub(wallUTCClockWithNano(now.UTC()))
		if rOffUTC > 0 && lOffUTC > 0 {
			return false
		}
	}
	for _, loc := range loadOutsideNaiveDSTZones() {
		_, offRec := recordedAt.In(loc).Zone()
		_, offNow := now.In(loc).Zone()
		diff := offNow - offRec
		if diff != 3600 && diff != -3600 {
			continue
		}
		rInLoc := time.Date(rWall.Year(), rWall.Month(), rWall.Day(), rWall.Hour(), rWall.Minute(), rWall.Second(), rWall.Nanosecond(), loc)
		lInLoc := time.Date(lWall.Year(), lWall.Month(), lWall.Day(), lWall.Hour(), lWall.Minute(), lWall.Second(), lWall.Nanosecond(), loc)
		rOff := rInLoc.Sub(recordedAt)
		lOff := lInLoc.Sub(now)
		if !withinDuration(rOff, MaxRelativeTimeOffset) || !withinDuration(lOff, MaxRelativeTimeOffset) {
			continue
		}
		if isExpiryOrFutureClockFieldName(fieldKey) && (rOff <= 0 || lOff <= 0) {
			continue
		}
		if withinDuration(lOff-rOff, tol) {
			return true
		}
	}
	return false
}

// ClockDistanceTier classifies how a recorded date or timestamp compares
// against a live value relative to opts.RecordedAt and opts.Now.
type ClockDistanceTier uint8

const (
	ClockDistanceNone ClockDistanceTier = iota
	// ClockDistanceEqual indicates recorded == live.
	ClockDistanceEqual
	// ClockDistanceSame indicates recorded and live sit at the exact same
	// clock distance under a single consistent timezone or UTC offset.
	ClockDistanceSame
	// ClockDistanceNaiveDST indicates recorded and live are zone-less local
	// datetimes whose +/-1h wall-clock difference matches an actual DST
	// transition between opts.RecordedAt and opts.Now in a real IANA zone
	// that fits both offsets. Callers selecting among multiple recordings
	// must prefer ClockDistanceEqual and ClockDistanceSame over this tier,
	// and accept ClockDistanceNaiveDST only when exactly one recording fits.
	ClockDistanceNaiveDST
)

// MatchNaiveDSTTimestamp reports whether zone-less local datetime strings
// recVal and liveVal parse in the same format and fit the same real IANA
// timezone across an actual +/-1h DST transition between opts.RecordedAt and
// opts.Now. Explicit-zone timestamps, non-DST date pairs, values that are
// more than 1 hour off, and timestamps whose offsets do not fit a real DST
// zone return false.
func MatchNaiveDSTTimestamp(recVal, liveVal string, opts Options) bool {
	if opts.MockReplay || opts.IndexIncomplete || opts.RecordedAt.IsZero() {
		return false
	}
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return false
	}
	if len(recVal) > maxTimestampLen || len(liveVal) > maxTimestampLen {
		return false
	}
	if isKnownPair(opts, recVal, liveVal) {
		return false
	}
	if !isNaiveDateTimeCandidate(recVal) || !isNaiveDateTimeCandidate(liveVal) {
		return false
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	tol := DefaultOffsetTolerance
	if opts.ClockWindow > 0 && opts.ClockWindow < tol {
		tol = opts.ClockWindow
	}
	return matchNaiveDSTParsedTimestamp(recVal, liveVal, opts.RecordedAt, now, tol, opts.FieldName)
}

func matchNaiveDSTParsedTimestamp(recVal, liveVal string, recAt, now time.Time, tol time.Duration, fieldName string) bool {
	for _, loc := range loadOutsideNaiveDSTZones() {
		_, offRec := recAt.In(loc).Zone()
		_, offNow := now.In(loc).Zone()
		diff := offNow - offRec
		if diff != 3600 && diff != -3600 {
			continue
		}
		recTime, recFmt := parseTimestamp(recVal, loc)
		liveTime, liveFmt := parseTimestamp(liveVal, loc)
		if recFmt == tsFormatNone || recFmt != liveFmt || hasExplicitDateTimeZone(recFmt) {
			continue
		}
		rOff := recTime.Sub(recAt)
		lOff := liveTime.Sub(now)
		if !withinDuration(rOff, outsideClockTimeTolerance) || !withinDuration(lOff, outsideClockTimeTolerance) {
			continue
		}
		if matchParsedTimestamps(recTime, liveTime, recFmt, recAt, now, tol, fieldName) {
			return true
		}
	}
	return false
}

// ClassifyClockDistance returns the ClockDistanceTier for (recorded, live)
// against opts.RecordedAt and opts.Now:
//  1. ClockDistanceEqual when recorded == live,
//  2. ClockDistanceSame when recorded and live match at the exact same clock
//     distance without a DST shift,
//  3. ClockDistanceNaiveDST when zone-less local datetimes match across an
//     actual +/-1h IANA DST transition between opts.RecordedAt and opts.Now,
//  4. ClockDistanceNone otherwise.
func ClassifyClockDistance(recorded, live string, opts Options) ClockDistanceTier {
	if recorded == "" || live == "" {
		return ClockDistanceNone
	}
	if recorded == live {
		return ClockDistanceEqual
	}
	if opts.MockReplay || opts.RecordedAt.IsZero() {
		return ClockDistanceNone
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if rTime, lTime, rFmt, lFmt, isFull := parseCrossZoneFullDateTimePair(recorded, live); isFull {
		if matchTimestampFixedOffset(recorded, live, opts) {
			return ClockDistanceSame
		}
		if matchCrossZoneFullDateTimeFixed(rTime, lTime, rFmt, lFmt, opts.RecordedAt, now) {
			return ClockDistanceSame
		}
		if MatchNaiveDSTTimestamp(recorded, live, opts) {
			return ClockDistanceNaiveDST
		}
		return ClockDistanceNone
	}
	if matchTimestampFixedOffset(recorded, live, opts) ||
		SameClockDistance(recorded, live, opts) ||
		SameClockDistanceAcrossZones(recorded, opts.RecordedAt, live, now) {
		return ClockDistanceSame
	}
	return ClockDistanceNone
}

// PickClockDistanceCandidate selects the winning candidate index from per-mock
// ClockDistanceTier classifications:
//  1. ClockDistanceEqual (first match),
//  2. ClockDistanceSame (first match),
//  3. ClockDistanceNaiveDST ONLY when exactly one candidate fits at this tier
//     (multiple DST-only candidates are treated as ambiguous and refused).
func PickClockDistanceCandidate(tiers []ClockDistanceTier) (idx int, tier ClockDistanceTier, ok bool) {
	sameIdx := -1
	dstIdx := -1
	dstCount := 0
	for i, t := range tiers {
		switch t {
		case ClockDistanceEqual:
			return i, ClockDistanceEqual, true
		case ClockDistanceSame:
			if sameIdx < 0 {
				sameIdx = i
			}
		case ClockDistanceNaiveDST:
			if dstIdx < 0 {
				dstIdx = i
			}
			dstCount++
		}
	}
	if sameIdx >= 0 {
		return sameIdx, ClockDistanceSame, true
	}
	if dstCount == 1 {
		return dstIdx, ClockDistanceNaiveDST, true
	}
	return -1, ClockDistanceNone, false
}

func matchOutsideInstantGridAcrossZones(rTime, lTime, recordedAt, now time.Time) bool {
	if matchOutsideInstantGrid(rTime.UTC(), lTime.UTC(), recordedAt.UTC(), now.UTC()) {
		return true
	}
	_, rZoneOff := rTime.Zone()
	_, lZoneOff := lTime.Zone()
	if rZoneOff != 0 && rZoneOff == lZoneOff {
		valLoc := rTime.Location()
		recIn := recordedAt.In(valLoc)
		nowIn := now.In(valLoc)
		if matchOutsideInstantGrid(wallUTCClockWithNano(rTime), wallUTCClockWithNano(lTime), wallUTCClock(recIn), wallUTCClock(nowIn)) {
			return true
		}
	}
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rIn := rTime.In(recT.Location())
		lIn := lTime.In(liveT.Location())
		rW := time.Date(rIn.Year(), rIn.Month(), rIn.Day(), rIn.Hour(), rIn.Minute(), rIn.Second(), rIn.Nanosecond(), time.UTC)
		lW := time.Date(lIn.Year(), lIn.Month(), lIn.Day(), lIn.Hour(), lIn.Minute(), lIn.Second(), lIn.Nanosecond(), time.UTC)
		rC := time.Date(recT.Year(), recT.Month(), recT.Day(), recT.Hour(), recT.Minute(), recT.Second(), 0, time.UTC)
		lC := time.Date(liveT.Year(), liveT.Month(), liveT.Day(), liveT.Hour(), liveT.Minute(), liveT.Second(), 0, time.UTC)
		return matchOutsideInstantGrid(rW, lW, rC, lC)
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
	_, recOff := recordedAt.Zone()
	_, nowOff := now.Zone()
	sameNonUTC := recOff != 0 && recOff == nowOff
	closerToLocal := sameNonUTC && isWallCloserToLocalThanUTC(rWall, recordedAt)
	for _, step := range outsideClockSubHourGridSteps {
		if !rWall.Truncate(step).Equal(rWall) || !lWall.Truncate(step).Equal(lWall) {
			continue
		}
		stepSec := int(step / time.Second)
		skipUTC := closerToLocal && stepSec > 0 && recOff%stepSec != 0
		if forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
			if skipUTC && recT.Location() == time.UTC && liveT.Location() == time.UTC {
				return false
			}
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

func matchOutsideHourInstant(recHour, liveHour, recordedAt, now time.Time) bool {
	if recHour.Hour() == liveHour.Hour() {
		rDate := time.Date(recHour.Year(), recHour.Month(), recHour.Day(), 0, 0, 0, 0, time.UTC)
		lDate := time.Date(liveHour.Year(), liveHour.Month(), liveHour.Day(), 0, 0, 0, 0, time.UTC)
		if matchOutsideCalendarDay(rDate, lDate, recordedAt, now) {
			return true
		}
	}
	return matchOutsideHourOffset(recHour, liveHour, recordedAt, now)
}

func matchOutsideHourOffset(recHour, liveHour, recordedAt, now time.Time) bool {
	_, recOff := recordedAt.Zone()
	_, nowOff := now.Zone()
	skipUTC := recOff != 0 && recOff == nowOff && recOff%3600 != 0 && isWallCloserToLocalThanUTC(recHour, recordedAt)
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		if skipUTC && recT.Location() == time.UTC && liveT.Location() == time.UTC {
			return false
		}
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

func matchOutsideMinuteInstant(recMin, liveMin, recordedAt, now time.Time) bool {
	if (recMin.Hour() == 0 && recMin.Minute() == 0 && liveMin.Hour() == 0 && liveMin.Minute() == 0) ||
		(recMin.Hour() == 23 && recMin.Minute() == 59 && liveMin.Hour() == 23 && liveMin.Minute() == 59) ||
		(recMin.Hour() == liveMin.Hour() && recMin.Minute() == liveMin.Minute()) {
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
		if rDiff >= -maxMin && rDiff <= maxMin && lDiff >= -maxMin && lDiff <= maxMin {
			delta := lDiff - rDiff
			if delta >= -1 && delta <= 1 {
				return true
			}
		}
		for _, step := range outsideClockSubHourGridSteps {
			stepMin := int(step / time.Minute)
			if recMin%stepMin != 0 || liveMin%stepMin != 0 {
				continue
			}
			rGrid := rClock - rClock%stepMin
			lGrid := lClock - lClock%stepMin
			if rGrid == lGrid {
				continue
			}
			rgDiff := circularModDiff(recMin, rGrid, 1440)
			lgDiff := circularModDiff(liveMin, lGrid, 1440)
			if rgDiff == lgDiff && rgDiff >= -maxMin && rgDiff <= maxMin {
				return true
			}
		}
		return false
	})
}

// addCalendarMonths adds months to d while clamping the day-of-month to the
// target month's last valid day (matching Java/Python calendar-month math,
// e.g. Dec 31 minus 1 month = Nov 30).
func addCalendarMonths(d time.Time, months int) time.Time {
	totalMonths := d.Year()*12 + int(d.Month()-1) + months
	y := totalMonths / 12
	rem := totalMonths % 12
	if rem < 0 {
		rem += 12
		y--
	}
	m := rem + 1
	day := d.Day()
	maxDay := daysInCalendarMonth(y, m)
	if day > maxDay {
		day = maxDay
	}
	return time.Date(y, time.Month(m), day, d.Hour(), d.Minute(), d.Second(), d.Nanosecond(), d.Location())
}

func matchOutsideMonthOffsetTime(rTime, lTime, recClock, liveClock time.Time) bool {
	if recClock.Year() == liveClock.Year() && recClock.Month() == liveClock.Month() && recClock.Day() == liveClock.Day() {
		return false
	}
	for _, mOff := range outsideClockMonthOffsets {
		rExp := addCalendarMonths(recClock, mOff)
		lExp := addCalendarMonths(liveClock, mOff)
		rDiff := rTime.Sub(rExp)
		lDiff := lTime.Sub(lExp)
		if withinDuration(rDiff, outsideClockTimeTolerance) &&
			withinDuration(lDiff, outsideClockTimeTolerance) &&
			withinDuration(lDiff-rDiff, outsideClockTimeTolerance) {
			return true
		}
	}
	return false
}

func matchOutsideMonthOffsetInstant(rTime, lTime, recordedAt, now time.Time) bool {
	if matchOutsideMonthOffsetTime(rTime.UTC(), lTime.UTC(), recordedAt.UTC(), now.UTC()) {
		return true
	}
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rIn := rTime.In(recT.Location())
		lIn := lTime.In(liveT.Location())
		rW := time.Date(rIn.Year(), rIn.Month(), rIn.Day(), rIn.Hour(), rIn.Minute(), rIn.Second(), rIn.Nanosecond(), time.UTC)
		lW := time.Date(lIn.Year(), lIn.Month(), lIn.Day(), lIn.Hour(), lIn.Minute(), lIn.Second(), lIn.Nanosecond(), time.UTC)
		rC := time.Date(recT.Year(), recT.Month(), recT.Day(), recT.Hour(), recT.Minute(), recT.Second(), recT.Nanosecond(), time.UTC)
		lC := time.Date(liveT.Year(), liveT.Month(), liveT.Day(), liveT.Hour(), liveT.Minute(), liveT.Second(), liveT.Nanosecond(), time.UTC)
		return matchOutsideMonthOffsetTime(rW, lW, rC, lC)
	})
}

func matchOutsideCalendarDay(recDate, liveDate, recordedAt, now time.Time) bool {
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		return matchOutsideCalendarDayInClock(recDate, liveDate, recT, liveT)
	})
}

func isQuarterStartDate(d time.Time) bool {
	if d.Day() != 1 {
		return false
	}
	switch d.Month() {
	case time.January, time.April, time.July, time.October:
		return true
	}
	return false
}

func isQuarterEndDate(d time.Time) bool {
	switch d.Month() {
	case time.March, time.December:
		return d.Day() == 31
	case time.June, time.September:
		return d.Day() == 30
	}
	return false
}

func prevBusinessDayUTC(d time.Time) time.Time {
	switch d.Weekday() {
	case time.Monday:
		return d.AddDate(0, 0, -3)
	case time.Sunday:
		return d.AddDate(0, 0, -2)
	default:
		return d.AddDate(0, 0, -1)
	}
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

	// Previous Mon-Fri business day before each clock.
	if recDate.Equal(prevBusinessDayUTC(rClockDay)) && liveDate.Equal(prevBusinessDayUTC(lClockDay)) {
		return true
	}

	// Clamped calendar-month offsets (e.g. Dec 29 - 1m = Nov 29, Dec 31 - 1m = Nov 30).
	for _, mOff := range outsideClockMonthOffsets {
		if recDate.Equal(addCalendarMonths(rClockDay, mOff)) && liveDate.Equal(addCalendarMonths(lClockDay, mOff)) {
			return true
		}
	}

	// Relative month boundaries when the clock crossed into a different month.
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
	}

	// Quarter start and quarter end at the same quarter offset when the clock
	// crossed into a different calendar quarter.
	rClockQ := recT.Year()*4 + int(recT.Month()-1)/3
	lClockQ := liveT.Year()*4 + int(liveT.Month()-1)/3
	if rClockQ != lClockQ {
		rQOff := (recDate.Year()*4 + int(recDate.Month()-1)/3) - rClockQ
		lQOff := (liveDate.Year()*4 + int(liveDate.Month()-1)/3) - lClockQ
		if rQOff == lQOff && rQOff >= -4 && rQOff <= 4 {
			if (isQuarterStartDate(recDate) && isQuarterStartDate(liveDate)) ||
				(isQuarterEndDate(recDate) && isQuarterEndDate(liveDate)) {
				return true
			}
		}
	}

	// Week-start rollover ONLY for ISO Monday-start weeks or US Sunday-start
	// weeks (never Tue-Sat, so yesterday->today stays refused on other weekdays).
	if recDate.Weekday() == time.Monday && liveDate.Weekday() == time.Monday {
		rClockMon := mondayOfISOWeekUTC(rClockDay)
		lClockMon := mondayOfISOWeekUTC(lClockDay)
		if !rClockMon.Equal(lClockMon) {
			rWeeks := int(recDate.Sub(rClockMon) / (7 * 24 * time.Hour))
			lWeeks := int(liveDate.Sub(lClockMon) / (7 * 24 * time.Hour))
			if rWeeks == lWeeks && rWeeks >= -52 && rWeeks <= 52 {
				return true
			}
		}
	}
	if recDate.Weekday() == time.Sunday && liveDate.Weekday() == time.Sunday {
		rClockSun := sundayOfUSWeekUTC(rClockDay)
		lClockSun := sundayOfUSWeekUTC(lClockDay)
		if !rClockSun.Equal(lClockSun) {
			rWeeks := int(recDate.Sub(rClockSun) / (7 * 24 * time.Hour))
			lWeeks := int(liveDate.Sub(lClockSun) / (7 * 24 * time.Hour))
			if rWeeks == lWeeks && rWeeks >= -52 && rWeeks <= 52 {
				return true
			}
		}
	}
	// Week-end rollover for Saturday (Sun-Sat week) or Friday (Mon-Fri
	// workweek) at the same week offset, ONLY when both dates are on or after
	// their own clock day so yesterday->today stays refused.
	if recDate.Weekday() == time.Saturday && liveDate.Weekday() == time.Saturday &&
		!recDate.Before(rClockDay) && !liveDate.Before(lClockDay) {
		rClockSat := sundayOfUSWeekUTC(rClockDay).AddDate(0, 0, 6)
		lClockSat := sundayOfUSWeekUTC(lClockDay).AddDate(0, 0, 6)
		if !rClockSat.Equal(lClockSat) {
			rWeeks := int(recDate.Sub(rClockSat) / (7 * 24 * time.Hour))
			lWeeks := int(liveDate.Sub(lClockSat) / (7 * 24 * time.Hour))
			if rWeeks == lWeeks && rWeeks >= -52 && rWeeks <= 52 {
				return true
			}
		}
	}
	if recDate.Weekday() == time.Friday && liveDate.Weekday() == time.Friday &&
		!recDate.Before(rClockDay) && !liveDate.Before(lClockDay) {
		rClockFri := mondayOfISOWeekUTC(rClockDay).AddDate(0, 0, 4)
		lClockFri := mondayOfISOWeekUTC(lClockDay).AddDate(0, 0, 4)
		if !rClockFri.Equal(lClockFri) {
			rWeeks := int(recDate.Sub(rClockFri) / (7 * 24 * time.Hour))
			lWeeks := int(liveDate.Sub(lClockFri) / (7 * 24 * time.Hour))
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

func sundayOfUSWeekUTC(d time.Time) time.Time {
	return d.AddDate(0, 0, -int(d.Weekday()))
}

func isoWeekMondayUTC(year, week int) (time.Time, bool) {
	if year < 1970 || year > 2100 || week < 1 || week > 53 {
		return time.Time{}, false
	}
	jan4 := time.Date(year, time.January, 4, 0, 0, 0, 0, time.UTC)
	mon := mondayOfISOWeekUTC(jan4).AddDate(0, 0, (week-1)*7)
	iy, iw := mon.ISOWeek()
	if iy != year || iw != week {
		return time.Time{}, false
	}
	return mon, true
}

func isYearMonthClockNear(ry, rm, ly, lm int, recordedAt, now time.Time) bool {
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rOff := (ry-recT.Year())*12 + (rm - int(recT.Month()))
		lOff := (ly-liveT.Year())*12 + (lm - int(liveT.Month()))
		return (rOff >= -maxOutsideYearMonths && rOff <= maxOutsideYearMonths) ||
			(lOff >= -maxOutsideYearMonths && lOff <= maxOutsideYearMonths)
	})
}

func matchOutsideYearMonth(ry, rm, ly, lm int, recordedAt, now time.Time) bool {
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		if recT.Year() == liveT.Year() && recT.Month() == liveT.Month() {
			return false
		}
		rOff := (ry-recT.Year())*12 + (rm - int(recT.Month()))
		lOff := (ly-liveT.Year())*12 + (lm - int(liveT.Month()))
		return rOff == lOff && rOff >= -maxOutsideYearMonths && rOff <= maxOutsideYearMonths
	})
}

func isISOWeekClockNear(rMon, lMon, recordedAt, now time.Time) bool {
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rClockMon := mondayOfISOWeekUTC(time.Date(recT.Year(), recT.Month(), recT.Day(), 0, 0, 0, 0, time.UTC))
		lClockMon := mondayOfISOWeekUTC(time.Date(liveT.Year(), liveT.Month(), liveT.Day(), 0, 0, 0, 0, time.UTC))
		rWeeks := int(rMon.Sub(rClockMon) / (7 * 24 * time.Hour))
		lWeeks := int(lMon.Sub(lClockMon) / (7 * 24 * time.Hour))
		return (rWeeks >= -maxOutsideISOWeeks && rWeeks <= maxOutsideISOWeeks) ||
			(lWeeks >= -maxOutsideISOWeeks && lWeeks <= maxOutsideISOWeeks)
	})
}

func matchOutsideISOWeek(rMon, lMon, recordedAt, now time.Time) bool {
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rClockMon := mondayOfISOWeekUTC(time.Date(recT.Year(), recT.Month(), recT.Day(), 0, 0, 0, 0, time.UTC))
		lClockMon := mondayOfISOWeekUTC(time.Date(liveT.Year(), liveT.Month(), liveT.Day(), 0, 0, 0, 0, time.UTC))
		if rClockMon.Equal(lClockMon) {
			return false
		}
		rWeeks := int(rMon.Sub(rClockMon) / (7 * 24 * time.Hour))
		lWeeks := int(lMon.Sub(lClockMon) / (7 * 24 * time.Hour))
		return rWeeks == lWeeks && rWeeks >= -maxOutsideISOWeeks && rWeeks <= maxOutsideISOWeeks
	})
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

func isSecondOfDayOnClockOrGrid(valSec int, clockT time.Time) bool {
	clockSec := clockT.Hour()*3600 + clockT.Minute()*60 + clockT.Second()
	tolSec := int(outsideClockTimeTolerance / time.Second)
	d := circularModDiff(valSec, clockSec, 86400)
	if d >= -tolSec && d <= tolSec {
		return true
	}
	for _, step := range outsideClockSubHourGridSteps {
		stepSec := int(step / time.Second)
		if valSec == clockSec-clockSec%stepSec {
			return true
		}
	}
	return false
}

func isSecondOfDayClockNear(recSec, liveSec int, recordedAt, now time.Time) bool {
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		return isSecondOfDayOnClockOrGrid(recSec, recT) || isSecondOfDayOnClockOrGrid(liveSec, liveT)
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
		if rDiff >= -maxSec && rDiff <= maxSec && lDiff >= -maxSec && lDiff <= maxSec {
			delta := lDiff - rDiff
			if delta >= -tolSec && delta <= tolSec {
				return true
			}
		}
		for _, step := range outsideClockSubHourGridSteps {
			stepSec := int(step / time.Second)
			if recSec%stepSec != 0 || liveSec%stepSec != 0 {
				continue
			}
			rGrid := rClock - rClock%stepSec
			lGrid := lClock - lClock%stepSec
			if rGrid == lGrid {
				continue
			}
			rgDiff := circularModDiff(recSec, rGrid, 86400)
			lgDiff := circularModDiff(liveSec, lGrid, 86400)
			if rgDiff == lgDiff && rgDiff >= -maxSec && rgDiff <= maxSec {
				return true
			}
		}
		return false
	})
}

func isMinuteOfDayOnClockOrGrid(valMin int, clockT time.Time) bool {
	clockMin := clockT.Hour()*60 + clockT.Minute()
	tolMin := int(outsideClockTimeTolerance / time.Minute)
	d := circularModDiff(valMin, clockMin, 1440)
	if d >= -tolMin && d <= tolMin {
		return true
	}
	for _, step := range outsideClockSubHourGridSteps {
		stepMin := int(step / time.Minute)
		if valMin == clockMin-clockMin%stepMin {
			return true
		}
	}
	return false
}

func isMinuteOfDayClockNear(recMin, liveMin int, recordedAt, now time.Time) bool {
	return forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		return isMinuteOfDayOnClockOrGrid(recMin, recT) || isMinuteOfDayOnClockOrGrid(liveMin, liveT)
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
	n := len(rec)
	if n != len(live) || (n != 10 && n != 13 && n != 16 && n != 19) {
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
	maxOff := MaxRelativeTimeOffset
	switch n {
	case 10:
		rTime = time.Unix(rv, 0).UTC()
		lTime = time.Unix(lv, 0).UTC()
	case 13:
		rTime = time.UnixMilli(rv).UTC()
		lTime = time.UnixMilli(lv).UTC()
	case 16:
		rTime = time.UnixMicro(rv).UTC()
		lTime = time.UnixMicro(lv).UTC()
		maxOff = outsideClockTimeTolerance
	case 19:
		rTime = time.Unix(0, rv).UTC()
		lTime = time.Unix(0, lv).UTC()
		maxOff = outsideClockTimeTolerance
	}
	// Require BOTH epochs to lie within their proximity bound of their own
	// clock (+/-400 days for 10/13-digit s/ms; +/-5 minutes for 16/19-digit
	// us/ns so 17..19-digit Snowflake IDs stay IDs). Also reject sequential
	// 16/19-digit integers one apart when the recording and replay clocks moved.
	if !withinDuration(rTime.Sub(recordedAt), maxOff) ||
		!withinDuration(lTime.Sub(now), maxOff) {
		return time.Time{}, time.Time{}, false
	}
	if (n == 16 || n == 19) && (lv-rv == 1 || rv-lv == 1) && absDuration(now.Sub(recordedAt)) >= time.Millisecond {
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
	if (isMidnightTime(rTime) && isMidnightTime(lTime)) ||
		(isEndOfDayTime(rTime) && isEndOfDayTime(lTime)) ||
		sameTimeOfDay(rTime, lTime) {
		rDate := time.Date(rTime.Year(), rTime.Month(), rTime.Day(), 0, 0, 0, 0, time.UTC)
		lDate := time.Date(lTime.Year(), lTime.Month(), lTime.Day(), 0, 0, 0, 0, time.UTC)
		if matchOutsideCalendarDay(rDate, lDate, recordedAt, now) {
			return true
		}
	}
	if forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rIn := rTime.In(recT.Location())
		lIn := lTime.In(liveT.Location())
		if !((isMidnightTime(rIn) && isMidnightTime(lIn)) ||
			(isEndOfDayTime(rIn) && isEndOfDayTime(lIn)) ||
			sameTimeOfDay(rIn, lIn)) {
			return false
		}
		rValDay := time.Date(rIn.Year(), rIn.Month(), rIn.Day(), 0, 0, 0, 0, time.UTC)
		lValDay := time.Date(lIn.Year(), lIn.Month(), lIn.Day(), 0, 0, 0, 0, time.UTC)
		return matchOutsideCalendarDayInClock(rValDay, lValDay, recT, liveT)
	}) {
		return true
	}
	if matchOutsideInstantGridAcrossZones(rTime, lTime, recordedAt, now) {
		return true
	}
	if matchOutsideMonthOffsetInstant(rTime, lTime, recordedAt, now) {
		return true
	}
	rOff := rTime.Sub(recordedAt)
	lOff := lTime.Sub(now)
	return withinDuration(lOff-rOff, outsideClockTimeTolerance)
}

func matchOutsideCalendarDayWithOpts(rDate, lDate, recordedAt, now time.Time, opts Options) bool {
	if matchOutsideCalendarDay(rDate, lDate, recordedAt, now) {
		return true
	}
	if opts.AppZone != nil {
		if matchOutsideCalendarDay(rDate, lDate, recordedAt.In(opts.AppZone), now.In(opts.AppZone)) {
			return true
		}
	}
	if pz1, pz2, pinned := opts.ClockZonePin.Pair(); pinned {
		if matchOutsideCalendarDay(rDate, lDate, recordedAt.In(fixedQuarterHourZone(pz1)), now.In(fixedQuarterHourZone(pz2))) {
			return true
		}
	}
	return false
}

func checkOutsideCalendarDatePair(rec, live string, recordedAt, now time.Time, opts Options) (mismatch, parsed bool) {
	anyClockNear := false

	recDK := plainDateKind(rec)
	liveDK := plainDateKind(live)
	if recDK != plainDateNone && recDK == liveDK {
		layout := recDK.layout()
		if rDate, err1 := time.Parse(layout, rec); err1 == nil {
			if lDate, err2 := time.Parse(layout, live); err2 == nil {
				parsed = true
				if opts.HasInboundDay != nil && opts.HasInboundDay(lDate.Year(), int(lDate.Month()), lDate.Day()) {
					return true, true
				}
				if matchOutsideCalendarDayWithOpts(rDate, lDate, recordedAt, now, opts) {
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
				if opts.HasInboundDay != nil && opts.HasInboundDay(lDate.Year(), int(lDate.Month()), lDate.Day()) {
					return true, true
				}
				if matchOutsideCalendarDayWithOpts(rDate, lDate, recordedAt, now, opts) {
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
				if opts.HasInboundDay != nil && opts.HasInboundDay(lDate.Year(), int(lDate.Month()), lDate.Day()) {
					return true, true
				}
				if matchOutsideCalendarDayWithOpts(rDate, lDate, recordedAt, now, opts) {
					return false, true
				}
				if isCalendarDayClockNear(rDate, lDate, recordedAt, now) {
					anyClockNear = true
				}
			}
		}
	}

	if !parsed {
		if rDate, lDate, ok := parseExtraDateFormDayPair(rec, live); ok {
			parsed = true
			if opts.HasInboundDay != nil && opts.HasInboundDay(lDate.Year(), int(lDate.Month()), lDate.Day()) {
				return true, true
			}
			if matchOutsideCalendarDayWithOpts(rDate, lDate, recordedAt, now, opts) {
				return false, true
			}
			if isCalendarDayClockNear(rDate, lDate, recordedAt, now) {
				anyClockNear = true
			}
		}
	}

	if !parsed {
		return false, false
	}
	return anyClockNear, true
}

func matchOutsideClockJSON(recJSON string, recordedAt time.Time, liveJSON string, now time.Time, opts Options) (mismatch, ok bool) {
	recVal, ok1 := decodeOutsideClockJSON(recJSON)
	if !ok1 {
		return false, false
	}
	liveVal, ok2 := decodeOutsideClockJSON(liveJSON)
	if !ok2 {
		return false, false
	}
	if opts.ClockZonePin != nil {
		if _, _, pinned := opts.ClockZonePin.Pair(); !pinned {
			preScanOutsideClockJSONZonePin(recVal, liveVal, recordedAt, now, "", "", 0, opts)
		}
	}
	return walkOutsideClockJSON(recVal, liveVal, recordedAt, now, "", "", 0, opts), true
}

func preScanOutsideClockJSONZonePin(recVal, liveVal any, recordedAt, now time.Time, key, jsonPath string, depth int, opts Options) bool {
	if depth > maxOutsideClockJSONDepth || opts.ClockZonePin == nil || opts.ClockZonePinReadOnly {
		return false
	}
	if _, _, pinned := opts.ClockZonePin.Pair(); pinned {
		return true
	}
	if isOutsideClockFieldNoised(opts, jsonPath, key) {
		return false
	}
	switch rv := recVal.(type) {
	case map[string]any:
		lv, ok := liveVal.(map[string]any)
		if !ok {
			return false
		}
		sharedKeys := make([]string, 0, len(rv))
		for k := range rv {
			if _, exists := lv[k]; exists {
				sharedKeys = append(sharedKeys, k)
			}
		}
		slices.Sort(sharedKeys)
		for _, k := range sharedKeys {
			if isWindowOrFilterClockFieldName(k) {
				continue
			}
			childPath := k
			if jsonPath != "" {
				childPath = jsonPath + "." + k
			}
			if isOutsideClockFieldNoised(opts, childPath, k) {
				continue
			}
			if preScanOutsideClockJSONZonePin(rv[k], lv[k], recordedAt, now, k, childPath, depth+1, opts) {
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
		elemPath := jsonPath
		if elemPath != "" {
			elemPath += "[]"
		}
		for i := 0; i < limit; i++ {
			if preScanOutsideClockJSONZonePin(rv[i], lv[i], recordedAt, now, key, elemPath, depth+1, opts) {
				return true
			}
		}
	case string:
		lv, ok := liveVal.(string)
		if !ok || rv == lv {
			return false
		}
		fieldKey := jsonPath
		if fieldKey == "" {
			fieldKey = key
		}
		if isOutsideClockFieldPairNoised(opts, fieldKey, key, rv, lv) {
			return false
		}
		rNorm := unescapeOutsideClockPercent(rv)
		lNorm := unescapeOutsideClockPercent(lv)
		if rNorm == lNorm {
			return false
		}
		return tryPreScanOutsideNaiveClockZonePin(rNorm, lNorm, recordedAt, now, fieldKey, opts.ClockZonePin, opts.AppZone, opts.ClockZonePinReadOnly)
	}
	return false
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

func walkOutsideClockJSON(recVal, liveVal any, recordedAt, now time.Time, key, jsonPath string, depth int, opts Options) bool {
	if depth > maxOutsideClockJSONDepth {
		return false
	}
	if isOutsideClockFieldNoised(opts, jsonPath, key) {
		return false
	}
	switch rv := recVal.(type) {
	case map[string]any:
		lv, ok := liveVal.(map[string]any)
		if !ok {
			return false
		}
		var rollingBoundKeys map[string]struct{}
		if opts.HasInboundDay != nil && len(rv) >= 2 && len(lv) >= 2 {
			rollingBoundKeys = rollingObjectDateBoundKeys(rv, lv, recordedAt, now, jsonPath, depth, opts)
		}
		sharedKeys := make([]string, 0, len(rv))
		for k := range rv {
			if _, exists := lv[k]; exists {
				sharedKeys = append(sharedKeys, k)
			}
		}
		slices.Sort(sharedKeys)
		for _, k := range sharedKeys {
			rChild := rv[k]
			lChild := lv[k]
			childPath := k
			if jsonPath != "" {
				childPath = jsonPath + "." + k
			}
			if isOutsideClockFieldNoised(opts, childPath, k) {
				continue
			}
			childOpts := opts
			if _, ok := rollingBoundKeys[k]; ok {
				childOpts.HasInboundDay = nil
			}
			if walkOutsideClockJSON(rChild, lChild, recordedAt, now, k, childPath, depth+1, childOpts) {
				return true
			}
		}
		if len(rv) == len(lv) && len(rv) <= maxOutsideClockSliceLen {
			var recOnly []string
			for k := range rv {
				if _, exists := lv[k]; !exists {
					recOnly = append(recOnly, k)
				}
			}
			if len(recOnly) > 0 {
				liveOnly := make([]string, 0, len(recOnly))
				for k := range lv {
					if _, exists := rv[k]; !exists {
						liveOnly = append(liveOnly, k)
					}
				}
				if len(liveOnly) == len(recOnly) {
					recAll := make([]string, 0, len(rv))
					for k := range rv {
						recAll = append(recAll, k)
					}
					liveAll := make([]string, 0, len(lv))
					for k := range lv {
						liveAll = append(liveAll, k)
					}
					recDates, liveDates, allDateKeys := parseAllPlainDateKeys(recAll, liveAll)
					if allDateKeys {
						sortStringsByDate(recAll, recDates)
						sortStringsByDate(liveAll, liveDates)
					} else {
						slices.Sort(recAll)
						slices.Sort(liveAll)
					}
					keyOpts := opts
					if opts.HasInboundDay != nil && allDateKeys && len(recAll) >= 2 &&
						hasNonInboundDate(liveDates, opts) && !hasAnyKnownValue(liveAll, opts) {
						keyOpts.HasInboundDay = nil
					}
					allMismatch := false
					for i := range recAll {
						if outsideToInsideClockMismatchOne(recAll[i], recordedAt, liveAll[i], now, keyOpts) {
							allMismatch = true
							break
						}
					}
					if allMismatch {
						if rOnlyDates, lOnlyDates, onlyDatesOK := parseAllPlainDateKeys(recOnly, liveOnly); onlyDatesOK {
							sortStringsByDate(recOnly, rOnlyDates)
							sortStringsByDate(liveOnly, lOnlyDates)
						} else {
							slices.Sort(recOnly)
							slices.Sort(liveOnly)
						}
						for i := range recOnly {
							if outsideToInsideClockMismatchOne(recOnly[i], recordedAt, liveOnly[i], now, opts) {
								return true
							}
						}
					}
				}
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
		if opts.HasInboundDay != nil && limit >= 2 && isRollingPlainDateArrayMatch(rv[:limit], lv[:limit], recordedAt, now, opts) {
			return false
		}
		// Compare by position first so ordered rolling date windows (such as
		// [yesterday, today] or last 7 days replayed the next day) pass
		// without cancelling overlapping elements.
		elemPath := jsonPath
		if elemPath != "" {
			elemPath += "[]"
		}
		posMismatch := false
		for i := 0; i < limit; i++ {
			if walkOutsideClockJSON(rv[i], lv[i], recordedAt, now, key, elemPath, depth+1, opts) {
				posMismatch = true
				break
			}
		}
		if !posMismatch {
			return false
		}
		// Positional alignment found a mismatch: cancel equal elements to
		// allow reordered date sets. If anything was cancelled, refuse only
		// when the remaining elements also mismatch.
		recRem, liveRem := cancelEqualJSONElements(rv[:limit], lv[:limit])
		if len(recRem) == limit {
			return true
		}
		for i := 0; i < len(recRem) && i < len(liveRem); i++ {
			if walkOutsideClockJSON(recRem[i], liveRem[i], recordedAt, now, key, elemPath, depth+1, opts) {
				return true
			}
		}
		return false
	case string:
		lv, ok := liveVal.(string)
		if !ok || rv == lv {
			return false
		}
		fieldKey := jsonPath
		if fieldKey == "" {
			fieldKey = key
		}
		if isOutsideClockFieldPairNoised(opts, fieldKey, key, rv, lv) {
			return false
		}
		rNorm := unescapeOutsideClockPercent(rv)
		lNorm := unescapeOutsideClockPercent(lv)
		if rNorm == lNorm {
			return false
		}
		allowBareHour := isNumericHourFieldKey(key)
		startKind := processStartKeyKind(key)
		skipDuration := isDurationFieldKey(key)
		if m, parsed := matchOutsideClockLeaf(rNorm, recordedAt, lNorm, now, allowBareHour, startKind, skipDuration, fieldKey, opts); parsed {
			return m
		}
		return matchOutsideClockMultiToken(rNorm, recordedAt, lNorm, now, opts)
	case json.Number:
		lv, ok := liveVal.(json.Number)
		if !ok {
			return false
		}
		rs, ls := rv.String(), lv.String()
		if rs == ls {
			return false
		}
		fieldKey := jsonPath
		if fieldKey == "" {
			fieldKey = key
		}
		if isOutsideClockFieldPairNoised(opts, fieldKey, key, rs, ls) {
			return false
		}
		if isNumericHourFieldKey(key) {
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
			if startKind := processStartKeyKind(key); startKind != processStartNone && isPastProcessStartEpoch(rEpoch, lEpoch, recordedAt, now, startKind) {
				return false
			}
			if shouldVetoInboundEpoch(ls, rEpoch, lEpoch, recordedAt, now, opts) {
				return true
			}
			return !matchOutsideClockEpoch(rEpoch, lEpoch, recordedAt, now)
		}
		if len(rs) == 8 && len(ls) == 8 && plainDateKind(rs) == plainDateCompact && plainDateKind(ls) == plainDateCompact {
			if m, parsed := checkOutsideCalendarDatePair(rs, ls, recordedAt, now, opts); parsed {
				return m
			}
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

// isNumericHourFieldKey matches JSON keys whose leaf identifier word is
// specifically "hour" or "hr" (excluding durations such as "hours",
// "uptime_hours", "hrs", rates such as "requests_per_hour" or "rate_per_hr",
// or single-letter dimensions such as "h").
func isNumericHourFieldKey(key string) bool {
	if key == "" {
		return false
	}
	words := splitIdentifierWords(leafFieldName(key))
	if len(words) == 0 {
		return false
	}
	last := words[len(words)-1]
	if last != "hour" && last != "hr" {
		return false
	}
	if len(words) >= 2 && words[len(words)-2] == "per" {
		return false
	}
	return true
}

func parseAllPlainDateKeys(recKeys, liveKeys []string) ([]time.Time, []time.Time, bool) {
	if len(recKeys) == 0 || len(recKeys) != len(liveKeys) {
		return nil, nil, false
	}
	tryLayout := func(layout string) ([]time.Time, []time.Time, bool) {
		rDates := make([]time.Time, len(recKeys))
		for i, k := range recKeys {
			t, err := time.Parse(layout, k)
			if err != nil || t.Format(layout) != k {
				return nil, nil, false
			}
			rDates[i] = t
		}
		lDates := make([]time.Time, len(liveKeys))
		for i, k := range liveKeys {
			t, err := time.Parse(layout, k)
			if err != nil || t.Format(layout) != k {
				return nil, nil, false
			}
			lDates[i] = t
		}
		return rDates, lDates, true
	}
	if dk := plainDateKind(recKeys[0]); dk != plainDateNone {
		if r, l, ok := tryLayout(dk.layout()); ok {
			return r, l, true
		}
	}
	if len(recKeys[0]) >= 10 && len(recKeys[0]) <= 12 {
		for _, layout := range crossZoneNamedDateLayouts {
			if r, l, ok := tryLayout(layout); ok {
				return r, l, true
			}
		}
	}
	if isAdditionalNumericDate(recKeys[0]) {
		for _, layout := range additionalNumericDateLayouts {
			if r, l, ok := tryLayout(layout); ok {
				return r, l, true
			}
		}
	}
	if base, ok := parseExtraDateForm(recKeys[0]); ok && base.kind != extraDateFormPartitionHour {
		rDates := make([]time.Time, len(recKeys))
		rDates[0] = base.t
		allOK := true
		for i := 1; i < len(recKeys); i++ {
			f, ok := parseExtraDateForm(recKeys[i])
			if !ok || !extraDateFormsCompatible(base, f) {
				allOK = false
				break
			}
			if base.kind == extraDateFormNamedMonthDay && base.monthStyle == monthStyleMayBoth && f.monthStyle != monthStyleMayBoth {
				base.monthStyle = f.monthStyle
			}
			rDates[i] = f.t
		}
		if allOK {
			lDates := make([]time.Time, len(liveKeys))
			for i, k := range liveKeys {
				f, ok := parseExtraDateForm(k)
				if !ok || !extraDateFormsCompatible(base, f) {
					allOK = false
					break
				}
				if base.kind == extraDateFormNamedMonthDay && base.monthStyle == monthStyleMayBoth && f.monthStyle != monthStyleMayBoth {
					base.monthStyle = f.monthStyle
				}
				lDates[i] = f.t
			}
			if allOK {
				return rDates, lDates, true
			}
		}
	}
	return nil, nil, false
}

func sortStringsByDate(keys []string, dates []time.Time) {
	type pair struct {
		k string
		d time.Time
	}
	items := make([]pair, len(keys))
	for i := range keys {
		items[i] = pair{k: keys[i], d: dates[i]}
	}
	slices.SortFunc(items, func(a, b pair) int {
		if a.d.Before(b.d) {
			return -1
		}
		if a.d.After(b.d) {
			return 1
		}
		return strings.Compare(a.k, b.k)
	})
	for i := range items {
		keys[i] = items[i].k
		dates[i] = items[i].d
	}
}

func hasNonInboundDate(dates []time.Time, opts Options) bool {
	if opts.HasInboundDay == nil {
		return true
	}
	for _, d := range dates {
		if !opts.HasInboundDay(d.Year(), int(d.Month()), d.Day()) {
			return true
		}
	}
	return false
}

func hasAnyKnownValue(vals []string, opts Options) bool {
	if opts.IsKnownValue == nil {
		return false
	}
	for _, v := range vals {
		if opts.IsKnownValue(v) {
			return true
		}
	}
	return false
}

func isInboundInstantDay(t, now time.Time, explicitZone bool, opts Options) bool {
	if opts.HasInboundDay == nil {
		return false
	}
	if opts.HasInboundDay(t.Year(), int(t.Month()), t.Day()) {
		return true
	}
	if !explicitZone {
		return false
	}
	loc := now.Location()
	if loc == nil {
		loc = time.UTC
	}
	tIn := t.In(loc)
	if opts.HasInboundDay(tIn.Year(), int(tIn.Month()), tIn.Day()) {
		return true
	}
	tUTC := t.UTC()
	return opts.HasInboundDay(tUTC.Year(), int(tUTC.Month()), tUTC.Day())
}

// parseObjectDateBoundField checks whether (rVal, lVal) is a compatible plain
// calendar date, day-bound datetime (00:00:00 or 23:59:59), or day-bound Unix
// epoch pair. It returns the raw live string, whether the live day is NOT in
// opts.HasInboundDay, and whether both sides were equal. Equal bounds are only
// counted when they lie within 400 days of recordedAt/now so historical dates
// (such as birth dates) never count as rolling window bounds.
func parseObjectDateBoundField(rVal, lVal any, recordedAt, now time.Time, opts Options) (liveRaw string, liveNonInbound, equal, ok bool) {
	switch rv := rVal.(type) {
	case string:
		lv, isStr := lVal.(string)
		if !isStr {
			return "", false, false, false
		}
		rNorm := unescapeOutsideClockPercent(rv)
		lNorm := unescapeOutsideClockPercent(lv)
		isEqual := rNorm == lNorm
		if isEqual {
			// Equal plain date or day-bound value still counts as a member of
			// a rolling window (e.g. an unchanged start bound) only when near
			// the clock (<= 400 days).
			if dk := plainDateKind(lNorm); dk != plainDateNone {
				if dt, err := time.Parse(dk.layout(), lNorm); err == nil {
					if !isCalendarDayClockNear(dt, dt, recordedAt, now) {
						return "", false, false, false
					}
					return lv, !opts.HasInboundDay(dt.Year(), int(dt.Month()), dt.Day()), true, true
				}
			}
			if ef, ok := parseExtraDateForm(lNorm); ok && ef.kind != extraDateFormPartitionHour {
				if !isCalendarDayClockNear(ef.t, ef.t, recordedAt, now) {
					return "", false, false, false
				}
				return lv, !opts.HasInboundDay(ef.t.Year(), int(ef.t.Month()), ef.t.Day()), true, true
			}
		}
		if rTime, lTime, rFmt, lFmt, parsed := parseCrossZoneFullDateTimePair(rNorm, lNorm); parsed {
			explicit := hasExplicitDateTimeZone(rFmt) && hasExplicitDateTimeZone(lFmt)
			var rBound, lBound bool
			if explicit {
				rBound = isLiveInstantDayBound(rTime, recordedAt)
				lBound = isLiveInstantDayBound(lTime, now)
			} else {
				rBound = isLiveWallTimeDayBound(rTime, false)
				lBound = isLiveWallTimeDayBound(lTime, false)
			}
			if rBound && lBound {
				if !isFullDateTimeClockNear(rTime, lTime, rFmt, lFmt, recordedAt, now) {
					return "", false, false, false
				}
				return lv, !isInboundInstantDay(lTime, now, explicit, opts), isEqual, true
			}
			return "", false, false, false
		}
		if rEp, lEp, parsed := parseOutsideClockEpochPair(rNorm, lNorm, recordedAt, now); parsed {
			if isLiveInstantDayBound(rEp, recordedAt) && isLiveInstantDayBound(lEp, now) {
				return lv, !isInboundInstantDay(lEp, now, true, opts), isEqual, true
			}
			return "", false, false, false
		}
		if rDates, lDates, parsed := parseAllPlainDateKeys([]string{rNorm}, []string{lNorm}); parsed {
			rDt, lDt := rDates[0], lDates[0]
			if !isCalendarDayClockNear(rDt, lDt, recordedAt, now) {
				return "", false, false, false
			}
			return lv, !opts.HasInboundDay(lDt.Year(), int(lDt.Month()), lDt.Day()), isEqual, true
		}
		return "", false, false, false
	case json.Number:
		lv, isNum := lVal.(json.Number)
		if !isNum {
			return "", false, false, false
		}
		rs, ls := rv.String(), lv.String()
		isEqual := rs == ls
		if len(rs) == 8 && len(ls) == 8 && plainDateKind(rs) == plainDateCompact && plainDateKind(ls) == plainDateCompact {
			if rDt, err1 := time.Parse("20060102", rs); err1 == nil {
				if lDt, err2 := time.Parse("20060102", ls); err2 == nil {
					if !isCalendarDayClockNear(rDt, lDt, recordedAt, now) {
						return "", false, false, false
					}
					return ls, !opts.HasInboundDay(lDt.Year(), int(lDt.Month()), lDt.Day()), isEqual, true
				}
			}
		}
		if rEp, lEp, parsed := parseOutsideClockEpochPair(rs, ls, recordedAt, now); parsed {
			if isLiveInstantDayBound(rEp, recordedAt) && isLiveInstantDayBound(lEp, now) {
				return ls, !isInboundInstantDay(lEp, now, true, opts), isEqual, true
			}
		}
		return "", false, false, false
	}
	return "", false, false, false
}

// rollingObjectDateBoundKeys identifies direct date or day-bound fields in a
// JSON object that form a >=2-field rolling window shifting consistently with
// the clock, with at least one non-inbound live day and no moving live value
// literally present in the inbound request.
func rollingObjectDateBoundKeys(rv, lv map[string]any, recordedAt, now time.Time, jsonPath string, depth int, opts Options) map[string]struct{} {
	if opts.HasInboundDay == nil {
		return nil
	}
	var keys []string
	hasNonInbound := false
	for k, rChild := range rv {
		lChild, exists := lv[k]
		if !exists {
			continue
		}
		childPath := k
		if jsonPath != "" {
			childPath = jsonPath + "." + k
		}
		if isOutsideClockFieldNoised(opts, childPath, k) {
			continue
		}
		if rStr, lStr, ok := outsideClockJSONScalarPair(rChild, lChild); ok && isOutsideClockFieldPairNoised(opts, childPath, k, rStr, lStr) {
			continue
		}
		liveRaw, nonInbound, equal, ok := parseObjectDateBoundField(rChild, lChild, recordedAt, now, opts)
		if !ok {
			continue
		}
		if opts.IsKnownValue != nil && opts.IsKnownValue(liveRaw) {
			if equal {
				continue
			}
			return nil
		}
		keys = append(keys, k)
		if nonInbound {
			hasNonInbound = true
		}
	}
	if len(keys) < 2 || !hasNonInbound {
		return nil
	}
	slices.Sort(keys)
	noInboundOpts := opts
	noInboundOpts.HasInboundDay = nil
	if opts.ClockZonePin != nil {
		noInboundOpts.ClockZonePin = opts.ClockZonePin.Clone()
	}
	for _, k := range keys {
		childPath := k
		if jsonPath != "" {
			childPath = jsonPath + "." + k
		}
		if walkOutsideClockJSON(rv[k], lv[k], recordedAt, now, k, childPath, depth+1, noInboundOpts) {
			return nil
		}
	}
	out := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		out[k] = struct{}{}
	}
	return out
}

func isRollingPlainDateArrayMatch(rv, lv []any, recordedAt, now time.Time, opts Options) bool {
	recStrs := make([]string, len(rv))
	liveStrs := make([]string, len(lv))
	for i := range rv {
		rs, ok1 := rv[i].(string)
		ls, ok2 := lv[i].(string)
		if !ok1 || !ok2 {
			return false
		}
		recStrs[i] = rs
		liveStrs[i] = ls
	}
	_, liveDates, ok := parseAllPlainDateKeys(recStrs, liveStrs)
	if !ok || !hasNonInboundDate(liveDates, opts) || hasAnyKnownValue(liveStrs, opts) {
		return false
	}
	noInboundOpts := opts
	noInboundOpts.HasInboundDay = nil
	for i := range recStrs {
		if recStrs[i] == liveStrs[i] {
			continue
		}
		mismatch, parsed := checkOutsideCalendarDatePair(recStrs[i], liveStrs[i], recordedAt, now, noInboundOpts)
		if !parsed || mismatch {
			return false
		}
	}
	return true
}

func normalizeOutsideClockFieldKey(key string) (string, bool) {
	if key == "" {
		return "", false
	}
	s := strings.TrimSpace(key)
	if idx := strings.LastIndexAny(s, ".:/?&="); idx >= 0 {
		s = s[idx+1:]
	}
	s = strings.Trim(s, " \t\"'`")
	if len(s) == 0 || len(s) > 64 {
		return "", false
	}
	var b [64]byte
	n := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' || c == '-' {
			continue
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b[n] = c
		n++
	}
	if n == 0 {
		return "", false
	}
	return string(b[:n]), true
}

func processStartKeyKind(key string) processStartKind {
	norm, ok := normalizeOutsideClockFieldKey(key)
	if !ok {
		return processStartNone
	}
	switch norm {
	case "startup", "boottime", "boottimestamp", "lastdirtytimestamp",
		"processstarttimeseconds", "upsince",
		"builtat", "deployedat", "acquiretime", "bootedat",
		"startuptime", "starttimeunixnano":
		return processStartUnambiguous
	case "startedat", "starttime":
		return processStartAmbiguous
	}
	return processStartNone
}

func isDurationFieldKey(key string) bool {
	norm, ok := normalizeOutsideClockFieldKey(key)
	if !ok {
		return false
	}
	switch norm {
	case "duration", "elapsed", "latency", "took", "runtime",
		"processingtime", "exectime", "elapsedtime", "walltime", "cputime":
		return true
	}
	words := splitIdentifierWords(leafFieldName(key))
	if len(words) > 0 {
		switch words[len(words)-1] {
		case "duration", "elapsed", "latency", "took", "runtime":
			return true
		}
	}
	return false
}

func stripPrometheusMetricLabels(tok string) string {
	if idx := strings.IndexByte(tok, '{'); idx > 0 {
		return tok[:idx]
	}
	return tok
}

func extractPrefixFieldKey(prefix string) (key string, hasAssign bool) {
	i := len(prefix) - 1
	for i >= 0 && (prefix[i] == ' ' || prefix[i] == '\t' || prefix[i] == '"' || prefix[i] == '\'') {
		i--
	}
	if i < 0 {
		return "", false
	}
	if prefix[i] == '=' || prefix[i] == ':' {
		hasAssign = true
		i--
		for i >= 0 && (prefix[i] == ' ' || prefix[i] == '\t' || prefix[i] == '"' || prefix[i] == '\'') {
			i--
		}
		end := i + 1
		for i >= 0 && (isASCIIAlnumByte(prefix[i]) || prefix[i] == '_' || prefix[i] == '-') {
			i--
		}
		if end <= i+1 {
			return "", false
		}
		return prefix[i+1 : end], true
	}
	// Space-separated prefix (e.g. Prometheus "process_start_time_seconds 1766657700"
	// or "process_start_time_seconds{job=\"api\"} 1766657700").
	if prefix[len(prefix)-1] != ' ' && prefix[len(prefix)-1] != '\t' {
		return "", false
	}
	end := i + 1
	if prefix[i] == '}' {
		for i >= 0 && prefix[i] != '{' {
			i--
		}
		if i < 0 {
			return "", false
		}
		end = i
		i--
	}
	for i >= 0 && (isASCIIAlnumByte(prefix[i]) || prefix[i] == '_' || prefix[i] == '-') {
		i--
	}
	if end <= i+1 {
		return "", false
	}
	return prefix[i+1 : end], false
}

func processStartTimePrefixKind(prefix string) processStartKind {
	key, hasAssign := extractPrefixFieldKey(prefix)
	if key == "" {
		return processStartNone
	}
	kind := processStartKeyKind(key)
	if !hasAssign && kind != processStartUnambiguous {
		return processStartNone
	}
	return kind
}

func hasDurationPrefix(prefix string) bool {
	key, hasAssign := extractPrefixFieldKey(prefix)
	return hasAssign && isDurationFieldKey(key)
}

func multiTokenProcessStartKind(recToks, liveToks []string, i int) processStartKind {
	if i <= 0 || recToks[i-1] != liveToks[i-1] {
		return processStartNone
	}
	prev := recToks[i-1]
	if prev == "=" && i >= 2 && recToks[i-2] == liveToks[i-2] {
		return processStartKeyKind(recToks[i-2])
	}
	if kind := processStartKeyKind(stripPrometheusMetricLabels(prev)); kind == processStartUnambiguous {
		return kind
	}
	return processStartNone
}

func multiTokenDurationContext(recToks, liveToks []string, i int) bool {
	if i >= 2 && recToks[i-1] == "=" && liveToks[i-1] == "=" && recToks[i-2] == liveToks[i-2] {
		return isDurationFieldKey(recToks[i-2])
	}
	return false
}

func matchOutsideClockMultiToken(rec string, recordedAt time.Time, live string, now time.Time, opts Options) bool {
	recToks := tokenizeOutsideClockText(rec)
	liveToks := tokenizeOutsideClockText(live)
	if len(recToks) == 0 || len(recToks) != len(liveToks) {
		return false
	}
	for i := range recToks {
		rt := recToks[i]
		lt := liveToks[i]
		if rt == lt {
			continue
		}
		if len(recToks) > 1 {
			startKind := multiTokenProcessStartKind(recToks, liveToks, i)
			skipDuration := multiTokenDurationContext(recToks, liveToks, i)
			fieldKey := ""
			if i >= 2 && recToks[i-1] == "=" && liveToks[i-1] == "=" && recToks[i-2] == liveToks[i-2] {
				fieldKey = recToks[i-2]
			}
			if m, parsed := matchOutsideClockLeaf(rt, recordedAt, lt, now, false, startKind, skipDuration, fieldKey, opts); parsed {
				if m {
					return true
				}
				continue
			}
		}
		if matchOutsideClockCompoundToken(rt, recordedAt, lt, now, 0, opts) {
			return true
		}
	}
	return false
}

func matchOutsideClockCompoundToken(rec string, recordedAt time.Time, live string, now time.Time, depth int, opts Options) bool {
	if depth > 2 || rec == "" || live == "" || rec == live {
		return false
	}
	if strings.Contains(rec, "..") && strings.Contains(live, "..") {
		rParts := strings.Split(rec, "..")
		lParts := strings.Split(live, "..")
		if len(rParts) >= 2 && len(rParts) == len(lParts) && len(rParts) <= maxOutsideClockTokens {
			for i := range rParts {
				if rParts[i] == lParts[i] {
					continue
				}
				if m, parsed := matchOutsideClockLeaf(rParts[i], recordedAt, lParts[i], now, false, processStartNone, false, "", opts); parsed {
					if m {
						return true
					}
					continue
				}
				if matchOutsideClockCompoundToken(rParts[i], recordedAt, lParts[i], now, depth+1, opts) {
					return true
				}
			}
			return false
		}
	}
	if strings.IndexByte(rec, '/') >= 0 && strings.IndexByte(live, '/') >= 0 {
		rParts := splitOutsideClockSlash(rec)
		lParts := splitOutsideClockSlash(live)
		if len(rParts) >= 2 && len(rParts) == len(lParts) && len(rParts) <= maxOutsideClockTokens {
			for i := range rParts {
				if rParts[i] == lParts[i] {
					continue
				}
				allowBareHour := i > 0 && rParts[i-1] == lParts[i-1] && hasHourLabelPrefix(rParts[i-1]+"/")
				if m, parsed := matchOutsideClockLeaf(rParts[i], recordedAt, lParts[i], now, allowBareHour, processStartNone, false, "", opts); parsed {
					if m {
						return true
					}
					continue
				}
				if matchOutsideClockCompoundToken(rParts[i], recordedAt, lParts[i], now, depth+1, opts) {
					return true
				}
			}
			return false
		}
	}
	if strings.IndexByte(rec, ':') >= 0 && strings.IndexByte(live, ':') >= 0 {
		rParts := splitOutsideClockColon(rec)
		lParts := splitOutsideClockColon(live)
		if len(rParts) >= 2 && len(rParts) == len(lParts) && len(rParts) <= maxOutsideClockTokens {
			for i := range rParts {
				if rParts[i] == lParts[i] {
					continue
				}
				allowBareHour := i > 0 && rParts[i-1] == lParts[i-1] && hasHourLabelPrefix(rParts[i-1]+":")
				startKind := processStartNone
				skipDuration := false
				fieldKey := ""
				if i > 0 && rParts[i-1] == lParts[i-1] {
					startKind = processStartKeyKind(rParts[i-1])
					skipDuration = isDurationFieldKey(rParts[i-1])
					fieldKey = rParts[i-1]
				}
				if m, parsed := matchOutsideClockLeaf(rParts[i], recordedAt, lParts[i], now, allowBareHour, startKind, skipDuration, fieldKey, opts); parsed {
					if m {
						return true
					}
					continue
				}
				if matchOutsideClockCompoundToken(rParts[i], recordedAt, lParts[i], now, depth+1, opts) {
					return true
				}
			}
			return false
		}
	}
	return false
}

// extendPartitionedDateEnd checks whether s[segStart:sepPos] ends with a
// partitioned date key prefix ("year=YYYY" or "y=YYYY") followed by sep
// ('/' or '&') and a complete partitioned date (or date+hour) form in s.
// Returns the byte index right after the parsed span, or 0 if none matches.
func extendPartitionedDateEnd(s string, segStart, sepPos int, sep byte) int {
	if sepPos >= len(s) || s[sepPos] != sep {
		return 0
	}
	yStart := -1
	if sepPos-segStart >= 9 && s[sepPos-9:sepPos-4] == "year=" && (sepPos-9 == 0 || !isASCIIAlnumByte(s[sepPos-10])) {
		yStart = sepPos - 9
	} else if sepPos-segStart >= 6 && s[sepPos-6:sepPos-4] == "y=" && (sepPos-6 == 0 || !isASCIIAlnumByte(s[sepPos-7])) {
		yStart = sepPos - 6
	}
	if yStart < 0 {
		return 0
	}
	if _, end, ok := parsePartitionedDateFormPrefix(s, yStart); ok && end > sepPos {
		return end
	}
	if _, _, _, end, ok := parsePartitionedYearMonthPrefix(s, yStart); ok && end > sepPos {
		return end
	}
	return 0
}

// splitOutsideClockSlash splits s on '/' while keeping slash-formatted
// calendar dates (YYYY/MM/DD, DD/MM/YYYY, MM/DD/YYYY), date-hours
// (YYYY/MM/DD/HH), and partitioned dates (year=YYYY/month=M/day=D[/hour=H],
// y=YYYY/m=M/d=D[/h=H]) intact as single segments.
func splitOutsideClockSlash(s string) []string {
	var parts []string
	n := len(s)
	segStart := 0
	for segStart <= n && len(parts) < maxOutsideClockTokens {
		i := segStart
		if segStart+13 <= n && s[segStart+4] == '/' && s[segStart+7] == '/' && s[segStart+10] == '/' &&
			(segStart+13 == n || !isASCIIAlnumByte(s[segStart+13])) {
			if _, _, ok := parseCrossZoneDateHour(s[segStart : segStart+13]); ok {
				i = segStart + 13
			}
		} else if segStart+10 <= n && (segStart+10 == n || !isASCIIAlnumByte(s[segStart+10])) {
			sub := s[segStart : segStart+10]
			if (sub[4] == '/' && sub[7] == '/') || (sub[2] == '/' && sub[5] == '/') {
				if plainDateKind(sub) != plainDateNone || isAdditionalNumericDate(sub) {
					i = segStart + 10
				}
			}
		}
		for i < n && s[i] != '/' {
			i++
		}
		if i < n && s[i] == '/' {
			if end := extendPartitionedDateEnd(s, segStart, i, '/'); end > i {
				i = end
				for i < n && s[i] != '/' {
					i++
				}
			}
		}
		parts = append(parts, s[segStart:i])
		if i >= n {
			break
		}
		segStart = i + 1
	}
	return parts
}

// splitOutsideClockColon splits s on ':' while keeping RFC3339, SQL
// datetimes, YYYY-MM-DD:HH(:MM), HH:MM:SS, and HH:MM intact as single
// segments.
func splitOutsideClockColon(s string) []string {
	var parts []string
	n := len(s)
	segStart := 0
	for segStart <= n && len(parts) < maxOutsideClockTokens {
		i := segStart
		// Full ISO / SQL datetime starting at segStart (e.g. 2026-12-25T10:00:00+05:30).
		if segStart+16 <= n && s[segStart+4] == '-' && s[segStart+7] == '-' &&
			(s[segStart+10] == 'T' || s[segStart+10] == 't' || s[segStart+10] == ' ') && s[segStart+13] == ':' {
			maxEnd := segStart + maxCrossZoneEmbeddedSpan
			if maxEnd > n {
				maxEnd = n
			}
			for end := maxEnd; end >= segStart+16; end-- {
				if end < n && isASCIIAlnumByte(s[end]) {
					continue
				}
				sub := s[segStart:end]
				if _, fk := parseTimestamp(sub, time.UTC); isISODateTimeFormat(fk) {
					i = end
					break
				}
				if _, _, ok := parseCrossZoneDateHourMinute(sub); ok {
					i = end
					break
				}
			}
		} else if segStart+16 <= n && s[segStart+4] == '-' && s[segStart+7] == '-' &&
			s[segStart+10] == ':' && s[segStart+13] == ':' &&
			(segStart+16 == n || !isASCIIAlnumByte(s[segStart+16])) {
			if _, _, ok := parseCrossZoneDateHourMinute(s[segStart : segStart+16]); ok {
				i = segStart + 16
			}
		} else if segStart+13 <= n && s[segStart+4] == '-' && s[segStart+7] == '-' &&
			s[segStart+10] == ':' && (segStart+13 == n || !isASCIIAlnumByte(s[segStart+13])) {
			if _, _, ok := parseCrossZoneDateHour(s[segStart : segStart+13]); ok {
				i = segStart + 13
			}
		} else if segStart+8 <= n && s[segStart+2] == ':' && s[segStart+5] == ':' &&
			(segStart+8 == n || !isASCIIAlnumByte(s[segStart+8])) {
			if _, ok := parseCrossZoneHourMinSec(s[segStart : segStart+8]); ok {
				i = segStart + 8
			}
		} else if segStart+5 <= n && s[segStart+2] == ':' &&
			(segStart+5 == n || !isASCIIAlnumByte(s[segStart+5])) {
			if _, _, ok := parseCrossZoneHourMinute(s[segStart : segStart+5]); ok {
				i = segStart + 5
			}
		}
		for i < n && s[i] != ':' {
			i++
		}
		parts = append(parts, s[segStart:i])
		if i >= n {
			break
		}
		segStart = i + 1
	}
	return parts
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
		if i < n && s[i] == ' ' {
			if subStart, spanLen := findExtraDateFormSpanInToken(s, start, i); spanLen > 0 {
				i = subStart + spanLen
			}
		} else if i < n && s[i] == '&' {
			if end := extendPartitionedDateEnd(s, start, i, '&'); end > i {
				i = end
			}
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
