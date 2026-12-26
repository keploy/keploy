package dynamicval

import "time"

const maxExtraDateFormLen = 40

type extraDateFormKind uint8

const (
	extraDateFormNone extraDateFormKind = iota
	extraDateFormPartitionDay
	extraDateFormPartitionHour
	extraDateFormNamedMonthDay
)

type extraDateForm struct {
	kind       extraDateFormKind
	sig        uint32
	monthStyle monthNameStyle
	caseStyle  monthCaseStyle
	t          time.Time
}

// ParseExtraDateForm parses the closed list of partitioned calendar dates
// (year=/month=/day=[/hour=], y=/m=/d=[/h=], separated consistently by '/' or
// '&') and English month-day-year dates ("Dec 26, 2026", "December 26, 2026").
// It returns the parsed UTC date (or date+hour), whether an hour component is
// present, and ok.
func ParseExtraDateForm(s string) (t time.Time, hasHour bool, ok bool) {
	f, ok := parseExtraDateForm(s)
	if !ok {
		return time.Time{}, false, false
	}
	return f.t, f.kind == extraDateFormPartitionHour, true
}

// parseExtraDateForm recognizes the closed list of additional calendar date
// spellings:
//  1. Partitioned key-value dates: year=YYYY/month=M(M)/day=D(D) and
//     y=YYYY/m=M(M)/d=D(D), separated consistently by '/' or '&', with or
//     without leading zeros, and with an optional trailing hour=H(H) or h=H(H)
//     using the same separator.
//  2. English month-day-year dates: "<Month> <D|DD>, <YYYY>" with full or
//     3-letter English month names (e.g. "Dec 26, 2026", "December 26, 2026").
//
// Partial fragments (month=12, day=26, year=2026/month=12), picture sizes
// (y=1080), versions (1.2.3, v2.1.0), mixed separators, mixed key families,
// and invalid calendar dates/hours return false.
func parseExtraDateForm(s string) (extraDateForm, bool) {
	n := len(s)
	if n < 11 || n > maxExtraDateFormLen {
		return extraDateForm{}, false
	}
	c0 := s[0]
	if c0 == 'y' {
		if f, end, ok := parsePartitionedDateFormPrefix(s, 0); ok && end == n {
			return f, true
		}
		return extraDateForm{}, false
	}
	if (c0 >= 'A' && c0 <= 'Z') || (c0 >= 'a' && c0 <= 'z') {
		if f, end, ok := parseNamedMonthDayYearPrefix(s, 0); ok && end == n {
			return f, true
		}
	}
	return extraDateForm{}, false
}

// parsePartitionedDateFormPrefix parses a partitioned calendar date (or
// date+hour) starting at s[start:]. It returns the parsed form, the byte index
// right after the parsed span, and ok. When an explicit hour= or invalid
// path/non-height h= follows day=, the entire span is rejected so invalid
// hours such as hour=24 never shrink back to a day.
func parsePartitionedDateFormPrefix(s string, start int) (extraDateForm, int, bool) {
	y, mo, d, sep, longForm, dayEnd, ok := parsePartitionedYMDPrefix(s, start)
	if !ok {
		return extraDateForm{}, 0, false
	}
	n := len(s)
	if dayEnd < n && s[dayEnd] == sep {
		hPos := dayEnd + 1
		var hourKey uint32
		switch {
		case hPos+5 <= n && s[hPos:hPos+5] == "hour=":
			hourKey = 2
			hPos += 5
		case hPos+2 <= n && s[hPos:hPos+2] == "h=":
			hourKey = 1
			hPos += 2
		}
		if hourKey != 0 {
			h, hrEnd, hOK := parseOneOrTwoDigitsInRange(s, hPos, 0, 23)
			if hOK && (hrEnd == n || !isASCIIAlnumByte(s[hrEnd])) {
				return extraDateForm{
					kind: extraDateFormPartitionHour,
					sig:  makePartitionSig(sep, longForm, hourKey),
					t:    time.Date(y, time.Month(mo), d, h, 0, 0, 0, time.UTC),
				}, hrEnd, true
			}
			// Reject invalid hour= everywhere and invalid /h= in path partitions;
			// only allow query &h=<3..4 digit non-leading-zero picture height>
			// (e.g. &h=720 or &h=1080) to stay outside the date span.
			if hourKey == 2 || sep == '/' || !isQueryPictureDimensionDigits(s, hPos) {
				return extraDateForm{}, 0, false
			}
		}
	}

	return extraDateForm{
		kind: extraDateFormPartitionDay,
		sig:  makePartitionSig(sep, longForm, 0),
		t:    time.Date(y, time.Month(mo), d, 0, 0, 0, 0, time.UTC),
	}, dayEnd, true
}

func parsePartitionedYMDPrefix(s string, start int) (y, mo, d int, sep byte, longForm bool, dayEnd int, ok bool) {
	n := len(s)
	if start >= n || s[start] != 'y' {
		return 0, 0, 0, 0, false, 0, false
	}
	pos := start
	switch {
	case pos+5 <= n && s[pos:pos+5] == "year=":
		longForm = true
		pos += 5
	case pos+2 <= n && s[pos:pos+2] == "y=":
		pos += 2
	default:
		return 0, 0, 0, 0, false, 0, false
	}

	if pos+4 >= n || !isAllDigits(s[pos:pos+4]) {
		return 0, 0, 0, 0, false, 0, false
	}
	y = int(s[pos]-'0')*1000 + int(s[pos+1]-'0')*100 + int(s[pos+2]-'0')*10 + int(s[pos+3]-'0')
	if y < 1900 || y > 2100 {
		return 0, 0, 0, 0, false, 0, false
	}
	pos += 4

	sep = s[pos]
	if sep != '/' && sep != '&' {
		return 0, 0, 0, 0, false, 0, false
	}
	pos++

	if longForm {
		if pos+6 > n || s[pos:pos+6] != "month=" {
			return 0, 0, 0, 0, false, 0, false
		}
		pos += 6
	} else {
		if pos+2 > n || s[pos:pos+2] != "m=" {
			return 0, 0, 0, 0, false, 0, false
		}
		pos += 2
	}
	mo, nextPos, ok := parseOneOrTwoDigitsInRange(s, pos, 1, 12)
	if !ok || nextPos >= n || s[nextPos] != sep {
		return 0, 0, 0, 0, false, 0, false
	}
	pos = nextPos + 1

	if longForm {
		if pos+4 > n || s[pos:pos+4] != "day=" {
			return 0, 0, 0, 0, false, 0, false
		}
		pos += 4
	} else {
		if pos+2 > n || s[pos:pos+2] != "d=" {
			return 0, 0, 0, 0, false, 0, false
		}
		pos += 2
	}
	d, dayEnd, ok = parseOneOrTwoDigitsInRange(s, pos, 1, 31)
	if !ok || !isValidCalendarYMD(y, mo, d) {
		return 0, 0, 0, 0, false, 0, false
	}
	if dayEnd < n && isASCIIAlnumByte(s[dayEnd]) {
		return 0, 0, 0, 0, false, 0, false
	}
	return y, mo, d, sep, longForm, dayEnd, true
}

// isQueryPictureDimensionDigits reports whether s[pos:] starts with a 3- or
// 4-digit unsigned non-leading-zero integer (e.g. 720, 1080) terminated by a
// non-alphanumeric boundary, distinguishing &h=1080 picture heights from
// invalid hours like &h=24 or &h=023.
func isQueryPictureDimensionDigits(s string, pos int) bool {
	n := len(s)
	if pos >= n || s[pos] < '1' || s[pos] > '9' {
		return false
	}
	end := pos
	for end < n && isASCIIDigitByte(s[end]) {
		end++
	}
	digits := end - pos
	if digits < 3 || digits > 4 {
		return false
	}
	return end == n || !isASCIIAlnumByte(s[end])
}

// isInvalidExtraDateFormHour reports whether s is a partitioned date prefix
// followed by an explicit hour= or non-height h= whose value is invalid (such
// as hour=24 or hour=023). Used by matchCrossZoneClockToken so invalid hours
// are rejected immediately instead of shrinking back to the day prefix.
func isInvalidExtraDateFormHour(s string) bool {
	if len(s) < 17 || len(s) > maxExtraDateFormLen || s[0] != 'y' {
		return false
	}
	_, _, _, sep, _, dayEnd, ok := parsePartitionedYMDPrefix(s, 0)
	if !ok || dayEnd >= len(s) || s[dayEnd] != sep {
		return false
	}
	hPos := dayEnd + 1
	var hourKey uint32
	switch {
	case hPos+5 <= len(s) && s[hPos:hPos+5] == "hour=":
		hourKey = 2
		hPos += 5
	case hPos+2 <= len(s) && s[hPos:hPos+2] == "h=":
		hourKey = 1
		hPos += 2
	default:
		return false
	}
	if _, hrEnd, hOK := parseOneOrTwoDigitsInRange(s, hPos, 0, 23); hOK && (hrEnd == len(s) || !isASCIIAlnumByte(s[hrEnd])) {
		return false
	}
	if hourKey == 1 && sep == '&' && isQueryPictureDimensionDigits(s, hPos) {
		return false
	}
	return true
}

func parseOneOrTwoDigitsInRange(s string, pos, minVal, maxVal int) (val, nextPos int, ok bool) {
	n := len(s)
	if pos >= n || !isASCIIDigitByte(s[pos]) {
		return 0, 0, false
	}
	end := pos + 1
	if end < n && isASCIIDigitByte(s[end]) {
		end++
	}
	if end < n && isASCIIDigitByte(s[end]) {
		return 0, 0, false
	}
	v := int(s[pos] - '0')
	if end == pos+2 {
		v = v*10 + int(s[pos+1]-'0')
	}
	if v < minVal || v > maxVal {
		return 0, 0, false
	}
	return v, end, true
}

func makePartitionSig(sep byte, longForm bool, hourKey uint32) uint32 {
	var sig uint32 = uint32(sep) << 8
	if longForm {
		sig |= 1 << 16
	}
	sig |= hourKey
	return sig
}

func parseNamedMonthDayYearPrefix(s string, start int) (extraDateForm, int, bool) {
	n := len(s)
	if start+11 > n {
		return extraDateForm{}, 0, false
	}
	mEnd := start
	for mEnd < n && mEnd-start < 9 && ((s[mEnd] >= 'a' && s[mEnd] <= 'z') || (s[mEnd] >= 'A' && s[mEnd] <= 'Z')) {
		mEnd++
	}
	if mEnd-start < 3 || mEnd >= n || s[mEnd] != ' ' {
		return extraDateForm{}, 0, false
	}
	mo, mStyle, cStyle, ok := parseEnglishMonthName(s[start:mEnd])
	if !ok {
		return extraDateForm{}, 0, false
	}
	d, afterDay, ok := parseOneOrTwoDigitsInRange(s, mEnd+1, 1, 31)
	if !ok || afterDay+6 > n || s[afterDay] != ',' || s[afterDay+1] != ' ' {
		return extraDateForm{}, 0, false
	}
	yStart := afterDay + 2
	yEnd := yStart + 4
	if !isAllDigits(s[yStart:yEnd]) || (yEnd < n && isASCIIAlnumByte(s[yEnd])) {
		return extraDateForm{}, 0, false
	}
	y := int(s[yStart]-'0')*1000 + int(s[yStart+1]-'0')*100 + int(s[yStart+2]-'0')*10 + int(s[yStart+3]-'0')
	if !isValidCalendarYMD(y, mo, d) {
		return extraDateForm{}, 0, false
	}
	return extraDateForm{
		kind:       extraDateFormNamedMonthDay,
		monthStyle: mStyle,
		caseStyle:  cStyle,
		t:          time.Date(y, time.Month(mo), d, 0, 0, 0, 0, time.UTC),
	}, yEnd, true
}

func extraDateFormsCompatible(a, b extraDateForm) bool {
	if a.kind == extraDateFormNone || a.kind != b.kind {
		return false
	}
	if a.kind == extraDateFormNamedMonthDay {
		if a.caseStyle != b.caseStyle {
			return false
		}
		return a.monthStyle == b.monthStyle || a.monthStyle == monthStyleMayBoth || b.monthStyle == monthStyleMayBoth
	}
	return a.sig == b.sig
}

func isExtraDateForm(s string) bool {
	_, ok := parseExtraDateForm(s)
	return ok
}

func isSameExtraDateFormPair(rec, live string) bool {
	rf, ok1 := parseExtraDateForm(rec)
	if !ok1 {
		return false
	}
	lf, ok2 := parseExtraDateForm(live)
	return ok2 && extraDateFormsCompatible(rf, lf)
}

func parseExtraDateFormDayPair(rec, live string) (rDate, lDate time.Time, ok bool) {
	rf, ok1 := parseExtraDateForm(rec)
	if !ok1 || rf.kind == extraDateFormPartitionHour {
		return time.Time{}, time.Time{}, false
	}
	lf, ok2 := parseExtraDateForm(live)
	if !ok2 || !extraDateFormsCompatible(rf, lf) {
		return time.Time{}, time.Time{}, false
	}
	return rf.t, lf.t, true
}

func parseExtraDateFormHour(s string) (time.Time, uint32, bool) {
	f, ok := parseExtraDateForm(s)
	if !ok || f.kind != extraDateFormPartitionHour || f.t.Year() < 1970 {
		return time.Time{}, 0, false
	}
	return f.t, (uint32(2) << 24) | f.sig, true
}

// matchExtraDateFormTimestamp applies the existing MatchTimestamp today /
// current-hour clock rule to compatible partitioned and English-month date
// forms. It returns handled=true whenever either side parses as an extra date
// form so incompatible cross-form pairs never fall through to unrelated
// parsers.
func matchExtraDateFormTimestamp(rec, live string, recAt, now time.Time, extraLoc *time.Location) (matched, handled bool) {
	rf, ok1 := parseExtraDateForm(rec)
	lf, ok2 := parseExtraDateForm(live)
	if !ok1 && !ok2 {
		return false, false
	}
	if !ok1 || !ok2 || !extraDateFormsCompatible(rf, lf) {
		return false, true
	}
	if rf.kind == extraDateFormPartitionHour {
		return matchConsistentClock(recAt, now, extraLoc, func(recT, liveT time.Time) bool {
			return clockTruncHourUTC(recT).Equal(rf.t) && clockTruncHourUTC(liveT).Equal(lf.t)
		}), true
	}
	return matchConsistentClock(recAt, now, extraLoc, func(recT, liveT time.Time) bool {
		return recT.Year() == rf.t.Year() && recT.Month() == rf.t.Month() && recT.Day() == rf.t.Day() &&
			liveT.Year() == lf.t.Year() && liveT.Month() == lf.t.Month() && liveT.Day() == lf.t.Day()
	}), true
}

// matchExtraDateFormTodayPair applies the existing isBothTodayPlainDatePair
// check using precomputed consistent-clock day pairs.
func matchExtraDateFormTodayPair(rec, live string, dayPairs []calendarYMDPair) bool {
	rDate, lDate, ok := parseExtraDateFormDayPair(rec, live)
	if !ok {
		return false
	}
	for _, dp := range dayPairs {
		if dp.rec.y == rDate.Year() && dp.rec.m == rDate.Month() && dp.rec.d == rDate.Day() &&
			dp.live.y == lDate.Year() && dp.live.m == lDate.Month() && dp.live.d == lDate.Day() {
			return true
		}
	}
	return false
}

// matchExtraDateFormCurrentHourPair reports whether rec and live are
// compatible partitioned date+hour forms matching the recording and replay
// clock hours under one consistent timezone or UTC offset.
func matchExtraDateFormCurrentHourPair(rec, live string, recAt, now time.Time, extraLoc *time.Location) bool {
	rf, ok1 := parseExtraDateForm(rec)
	if !ok1 || rf.kind != extraDateFormPartitionHour {
		return false
	}
	lf, ok2 := parseExtraDateForm(live)
	if !ok2 || !extraDateFormsCompatible(rf, lf) {
		return false
	}
	return matchConsistentClock(recAt, now, extraLoc, func(recT, liveT time.Time) bool {
		return clockTruncHourUTC(recT).Equal(rf.t) && clockTruncHourUTC(liveT).Equal(lf.t)
	})
}

// matchExtraDateFormEmbeddedToday reports whether pure extra-date-form token
// sub (from one side) has a compatible today/current-hour partner embedded in
// otherVal under the same consistent clock.
func matchExtraDateFormEmbeddedToday(sub, otherVal string, dayPairs []calendarYMDPair, recAt, now time.Time, extraLoc *time.Location) bool {
	sf, ok := parseExtraDateForm(sub)
	if !ok || len(otherVal) < 11 {
		return false
	}
	n := len(otherVal)
	for i := 0; i+11 <= n; i++ {
		if i > 0 && isASCIIAlnumByte(otherVal[i-1]) {
			continue
		}
		var of extraDateForm
		var end int
		var parsed bool
		if sf.kind == extraDateFormNamedMonthDay {
			if (otherVal[i] >= 'A' && otherVal[i] <= 'Z') || (otherVal[i] >= 'a' && otherVal[i] <= 'z') {
				of, end, parsed = parseNamedMonthDayYearPrefix(otherVal, i)
			}
		} else if otherVal[i] == 'y' {
			of, end, parsed = parsePartitionedDateFormPrefix(otherVal, i)
		}
		if !parsed || (end < n && isASCIIAlnumByte(otherVal[end])) {
			continue
		}
		if !extraDateFormsCompatible(sf, of) {
			if !(sf.kind == extraDateFormPartitionDay && of.kind == extraDateFormPartitionHour && sf.sig == (of.sig&^3)) {
				continue
			}
		}
		if sf.kind == extraDateFormPartitionHour {
			if matchConsistentClock(recAt, now, extraLoc, func(recT, liveT time.Time) bool {
				return clockTruncHourUTC(recT).Equal(sf.t) && clockTruncHourUTC(liveT).Equal(of.t)
			}) {
				return true
			}
		} else {
			for _, dp := range dayPairs {
				if dp.rec.y == sf.t.Year() && dp.rec.m == sf.t.Month() && dp.rec.d == sf.t.Day() &&
					dp.live.y == of.t.Year() && dp.live.m == of.t.Month() && dp.live.d == of.t.Day() {
					return true
				}
			}
		}
	}
	return false
}

// matchExtraDateFormClockDistance applies the existing SameClockDistance rule
// (sameCalendarDayDistance for days, consistent hour offset for date+hours).
func matchExtraDateFormClockDistance(rec, live string, recAt, now time.Time, extraLoc *time.Location) bool {
	rf, ok1 := parseExtraDateForm(rec)
	if !ok1 {
		return false
	}
	lf, ok2 := parseExtraDateForm(live)
	if !ok2 || !extraDateFormsCompatible(rf, lf) {
		return false
	}
	if rf.kind == extraDateFormPartitionHour {
		return matchConsistentClock(recAt, now, extraLoc, func(recT, liveT time.Time) bool {
			rClockH := clockTruncHourUTC(recT)
			lClockH := clockTruncHourUTC(liveT)
			if rClockH.Equal(lClockH) {
				return false
			}
			rOff := rf.t.Sub(rClockH)
			lOff := lf.t.Sub(lClockH)
			return rOff == lOff && withinDuration(rOff, MaxRelativeTimeOffset)
		})
	}
	return sameCalendarDayDistance(rf.t, lf.t, recAt, now, extraLoc, 400)
}

// findExtraDateFormSpanInToken checks whether a token text[start:tokEnd]
// scanned up to '=' or ' ' ends with the start of a partitioned date (year=/y=)
// or English month-day-year date (Dec 26, 2026 / December 26, 2026) in text.
// Used by KnownSet text extraction so dates are kept intact (recorded in
// answerDates and never shredded into fragments like "2026/month" or "12/day").
func findExtraDateFormSpanInToken(text string, start, tokEnd int) (subStart, spanLen int) {
	if tokEnd <= start || tokEnd >= len(text) {
		return 0, 0
	}
	next := text[tokEnd]
	if next != '=' && next != ' ' {
		return 0, 0
	}
	// Walk back to the start of the trailing ASCII-letter segment of text[start:tokEnd].
	segStart := tokEnd
	for segStart > start && ((text[segStart-1] >= 'a' && text[segStart-1] <= 'z') || (text[segStart-1] >= 'A' && text[segStart-1] <= 'Z')) {
		segStart--
	}
	if segStart == tokEnd {
		return 0, 0
	}
	if segStart > 0 && isASCIIAlnumByte(text[segStart-1]) {
		return 0, 0
	}
	if next == '=' {
		seg := text[segStart:tokEnd]
		if seg != "year" && seg != "y" {
			return 0, 0
		}
		if _, end, ok := parsePartitionedDateFormPrefix(text, segStart); ok {
			return segStart, end - segStart
		}
		return 0, 0
	}
	if _, end, ok := parseNamedMonthDayYearPrefix(text, segStart); ok {
		return segStart, end - segStart
	}
	return 0, 0
}

// embeddedExtraDateFormAt scans for an embedded partitioned date (or
// date+hour) starting at s[i:]. It returns the matched byte length and a
// form-specific placeholder so different partition schemas never mask to the
// same template.
func embeddedExtraDateFormAt(s string, i int) (int, string) {
	if i >= len(s) || s[i] != 'y' {
		return 0, ""
	}
	f, end, ok := parsePartitionedDateFormPrefix(s, i)
	if !ok {
		return 0, ""
	}
	return end - i, extraDateFormMaskPlaceholder(f)
}

func extraDateFormMaskPlaceholder(f extraDateForm) string {
	switch f.sig {
	case makePartitionSig('/', true, 0):
		return "\x00PDAY_L/\x00"
	case makePartitionSig('&', true, 0):
		return "\x00PDAY_L&\x00"
	case makePartitionSig('/', false, 0):
		return "\x00PDAY_S/\x00"
	case makePartitionSig('&', false, 0):
		return "\x00PDAY_S&\x00"
	case makePartitionSig('/', true, 1):
		return "\x00PHR_L/h\x00"
	case makePartitionSig('&', true, 1):
		return "\x00PHR_L&h\x00"
	case makePartitionSig('/', false, 1):
		return "\x00PHR_S/h\x00"
	case makePartitionSig('&', false, 1):
		return "\x00PHR_S&h\x00"
	case makePartitionSig('/', true, 2):
		return "\x00PHR_L/H\x00"
	case makePartitionSig('&', true, 2):
		return "\x00PHR_L&H\x00"
	case makePartitionSig('/', false, 2):
		return "\x00PHR_S/H\x00"
	case makePartitionSig('&', false, 2):
		return "\x00PHR_S&H\x00"
	default:
		return dateMaskPlaceholder
	}
}

func isExtraDateFormMaskPlaceholder(s string) bool {
	return len(s) == 9 && s[0] == 0 && s[1] == 'P' && s[8] == 0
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
