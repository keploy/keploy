package dynamicval

import (
	"strings"
	"time"
)

const (
	embeddedDateMaxLen     = 4096
	embeddedDateMinYear    = 1970
	embeddedDateMaxYear    = 2100
	embeddedDateMaskString = "<DATE>"
)

type embeddedDateKind uint8

const (
	edKindNone         embeddedDateKind = iota
	edKindHiveLongYMD                   // year=YYYY/month=M(M)/day=D(D)
	edKindHiveShortYMD                  // y=YYYY/m=M(M)/d=D(D)
	edKindHiveLongYM                    // year=YYYY/month=M(M)
	edKindHiveShortYM                   // y=YYYY/m=M(M)
	edKindDateTime                      // ISO/SQL datetime or AWS SigV4 timestamp
	edKindISODate                       // YYYY-MM-DD, YYYY/MM/DD, YYYY.MM.DD
	edKindYearMonth                     // YYYY-MM, YYYY/MM
	edKindProseDate                     // English prose dates (Dec 23, 2026; 24 Dec 2026; Thu Dec 24 2026; etc.)
	edKindSlashDate                     // Padded or unpadded M(M)/D(D)/YYYY or D(D)/M(M)/YYYY
	edKindCompactDate                   // Prefixed/suffixed textkey compact YYYYMMDD
)

type padStyle uint8

const (
	padNeutral  padStyle = 0 // 2 digits >= 10 (compatible with both %02d and %d)
	padZero     padStyle = 1 // 2 digits with leading '0' (01..09)
	padUnpadded padStyle = 2 // 1 digit (1..9)
)

func padStylesCompatible(a, b padStyle) bool {
	return a == padNeutral || b == padNeutral || a == b
}

func proseMonthStylesCompatible(a, b monthNameStyle) bool {
	return a == monthStyleMayBoth || b == monthStyleMayBoth || a == b
}

const (
	proseStyleDayFirst  uint8 = 1 << 0
	proseStyleYearComma uint8 = 1 << 1
	proseStyleWeekday   uint8 = 1 << 2
	proseStyleFullWD    uint8 = 1 << 3
	proseStyleWDComma   uint8 = 1 << 4
)

const (
	dtStyleISO uint8 = 1
	dtStyleAmz uint8 = 2
)

type embeddedDateSpan struct {
	start      int
	end        int
	kind       embeddedDateKind
	sep        byte // separator for ISODate / YearMonth / DateTime
	style      uint8
	padA       padStyle       // month padding (Hive) or first slash number padding
	padB       padStyle       // day padding (Hive/Prose) or second slash number padding
	monthStyle monthNameStyle // abbrev / full / mayBoth for ProseDate
	year       int
	month      int
	day        int
	slashA     int  // first number in A/B/YYYY
	slashB     int  // second number in A/B/YYYY
	mdyValid   bool // A=month, B=day is valid calendar date
	dmyValid   bool // A=day, B=month is valid calendar date
}

// ContainsEmbeddedDate reports whether s contains at least one validated
// embedded date span recognized by MaskEmbeddedDatesForTemplate and
// DiffersOnlyInEmbeddedDate.
//
// When rec == live, callers can check ContainsEmbeddedDate(live) so an equal
// date-bearing text key records EqualDateMatches in CandidateRank and stands
// level with a clock-moved key instead of losing to SameClockTemplateDates.
func ContainsEmbeddedDate(s string) bool {
	if len(s) < 6 || len(s) > embeddedDateMaxLen {
		return false
	}
	var buf [8]embeddedDateSpan
	return len(scanEmbeddedDateSpans(s, true, buf[:0])) > 0
}

// MaskEmbeddedDatesForTemplate replaces all validated embedded date spans in s
// with a canonical placeholder so callers can compare surrounding templates
// byte-for-byte. Returns (s, 0) when no embedded date spans are found.
//
// Bare numeric IDs (10/12/15-digit epochs or counters), bare 8-digit numbers,
// and compact 8-digit numbers following non-calendar entity prefixes (such as
// "invoice:20261224") are never masked.
func MaskEmbeddedDatesForTemplate(s string) (string, int) {
	if len(s) < 6 || len(s) > embeddedDateMaxLen {
		return s, 0
	}
	var buf [8]embeddedDateSpan
	spans := scanEmbeddedDateSpans(s, true, buf[:0])
	if len(spans) == 0 {
		return s, 0
	}
	var b strings.Builder
	b.Grow(len(s))
	prev := 0
	for _, sp := range spans {
		b.WriteString(s[prev:sp.start])
		b.WriteString(embeddedDateMaskString)
		prev = sp.end
	}
	b.WriteString(s[prev:])
	return b.String(), len(spans)
}

// DiffersOnlyInEmbeddedDate reports whether rec and live are distinct strings
// that share the exact same non-date template byte-for-byte and differ only in
// validated embedded date/datetime spans, together with whether every differing
// date span stands at the same clock distance under EvaluateMovingTime /
// SameClockDistance.
//
// Supported shapes:
//  1. Hive partition paths: year=YYYY/month=M(M)/day=D(D), y=YYYY/m=M(M)/d=D(D),
//     year=YYYY/month=M(M), y=YYYY/m=M(M), and dt=YYYY-MM-DD.
//  2. Year-month: YYYY-MM and YYYY/MM (year 1970..2100, month 01..12).
//  3. English prose dates: "Dec 23, 2026", "24 Dec 2026", "Thu Dec 24 2026",
//     "December 24, 2026", "24 December 2026" (strictly calendar-validated).
//  4. Padded and unpadded slash dates (12/9/2026, 9/12/2026, 12/24/2026,
//     24/12/2026) using ONE consistent day/month order across both sides;
//     ambiguous pairs where both orders validly fit both sides return
//     matched=true, sameClock=false (never guessing).
//  5. Prefixed/suffixed textkey strings (visits:2026-12-24, stats:20261224,
//     visits:user-7:2026-12-24, report_2026-12-24_v1) with strict non-calendar
//     prefix and field-name guards on compact 8-digit numbers.
//
// Callers should populate opts via integrations.ApplySharedDateOrderOptions so
// IsKnownDate, IsKnownValue, WasAnsweredBefore, IndexIncomplete, RecordedAt,
// and Now are wired consistently. When rec == live, callers can check
// ContainsEmbeddedDate(live) so an equal text holding a date records
// EqualDateMatches and is not beaten by a moved key.
//
// This helper never mutates IsKnownValue and never returns VerdictDifferent.
func DiffersOnlyInEmbeddedDate(rec, live string, opts Options) (matched bool, sameClock bool) {
	if rec == "" || live == "" || rec == live {
		return false, false
	}
	if len(rec) > embeddedDateMaxLen || len(live) > embeddedDateMaxLen {
		return false, false
	}

	allowCompact := !isNonCalendarFieldName(opts.FieldName)
	var rBuf [8]embeddedDateSpan
	var lBuf [8]embeddedDateSpan
	rSpans := scanEmbeddedDateSpans(rec, allowCompact, rBuf[:0])
	if len(rSpans) == 0 {
		return false, false
	}
	lSpans := scanEmbeddedDateSpans(live, allowCompact, lBuf[:0])
	if len(rSpans) != len(lSpans) {
		return false, false
	}

	// Pass 1: Verify exact non-date template byte-for-byte, span-kind
	// compatibility, and single consistent day/month order for any slash dates.
	rPrev, lPrev := 0, 0
	anyDiff := false
	hasSlash := false
	allSlashMDY := true
	allSlashDMY := true
	for i := range rSpans {
		rs := &rSpans[i]
		ls := &lSpans[i]
		if rec[rPrev:rs.start] != live[lPrev:ls.start] {
			return false, false
		}
		if rs.kind != ls.kind || rs.sep != ls.sep || rs.style != ls.style {
			return false, false
		}
		if !padStylesCompatible(rs.padA, ls.padA) || !padStylesCompatible(rs.padB, ls.padB) {
			return false, false
		}
		if rs.kind == edKindProseDate && !proseMonthStylesCompatible(rs.monthStyle, ls.monthStyle) {
			return false, false
		}
		if rs.kind == edKindSlashDate {
			hasSlash = true
			if !rs.mdyValid || !ls.mdyValid {
				allSlashMDY = false
			}
			if !rs.dmyValid || !ls.dmyValid {
				allSlashDMY = false
			}
		}
		rRaw := rec[rs.start:rs.end]
		lRaw := live[ls.start:ls.end]
		if rRaw != lRaw {
			anyDiff = true
		}
		rPrev = rs.end
		lPrev = ls.end
	}
	if rec[rPrev:] != live[lPrev:] {
		return false, false
	}
	if !anyDiff {
		return false, false
	}
	if hasSlash && !allSlashMDY && !allSlashDMY {
		// Inconsistent day/month order across rec and live (e.g. 12/24/2026 vs 25/12/2026).
		return false, false
	}

	// Template matched! Now evaluate clock distance without guessing.
	if opts.IndexIncomplete {
		return true, false
	}
	if opts.RecordedAt.IsZero() {
		return true, false
	}
	if opts.IsKnownValue != nil && opts.IsKnownValue(live) {
		return true, false
	}
	if opts.IsKnownDate != nil && opts.IsKnownDate(live) {
		return true, false
	}
	if opts.WasAnsweredBefore != nil && opts.WasAnsweredBefore(live, opts.RecordedAt) {
		return true, false
	}

	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	// If slash dates are present and BOTH MDY and DMY validly parse every slash
	// span on both sides, order is ambiguous -> Unclear (sameClock=false).
	if hasSlash && allSlashMDY && allSlashDMY {
		return true, false
	}

	for i := range rSpans {
		rs := &rSpans[i]
		ls := &lSpans[i]
		rRaw := rec[rs.start:rs.end]
		lRaw := live[ls.start:ls.end]
		if rRaw == lRaw {
			continue
		}
		if !embeddedDateSpanSameClock(rs, ls, rRaw, lRaw, opts.RecordedAt, now, allSlashMDY, opts) {
			return true, false
		}
	}
	return true, true
}

func embeddedDateSpanSameClock(rs, ls *embeddedDateSpan, rRaw, lRaw string, recAt, now time.Time, slashUseMDY bool, opts Options) bool {
	if (opts.IsKnownValue != nil && opts.IsKnownValue(lRaw)) ||
		(opts.IsKnownDate != nil && opts.IsKnownDate(lRaw)) ||
		(opts.WasAnsweredBefore != nil && opts.WasAnsweredBefore(lRaw, recAt)) {
		return false
	}

	switch rs.kind {
	case edKindDateTime:
		res := EvaluateMovingTime(rRaw, lRaw, recAt, now, opts)
		return res.Confirmed

	case edKindHiveLongYM, edKindHiveShortYM, edKindYearMonth:
		recYM := formatYYYYMM(rs.year, rs.month)
		liveYM := formatYYYYMM(ls.year, ls.month)
		if recYM == liveYM {
			if (opts.IsKnownValue != nil && opts.IsKnownValue(liveYM)) ||
				(opts.IsKnownDate != nil && opts.IsKnownDate(liveYM)) ||
				(opts.WasAnsweredBefore != nil && opts.WasAnsweredBefore(liveYM, recAt)) {
				return false
			}
			rUTC, nUTC := recAt.UTC(), now.UTC()
			return rUTC.Year() == nUTC.Year() && rUTC.Month() == nUTC.Month()
		}
		scdOpts := opts
		scdOpts.RecordedAt = recAt
		scdOpts.Now = now
		return SameClockDistance(recYM, liveYM, scdOpts)

	case edKindSlashDate:
		var recISO, liveISO string
		if slashUseMDY {
			recISO = formatYYYYMMDD(rs.year, rs.slashA, rs.slashB)
			liveISO = formatYYYYMMDD(ls.year, ls.slashA, ls.slashB)
		} else {
			recISO = formatYYYYMMDD(rs.year, rs.slashB, rs.slashA)
			liveISO = formatYYYYMMDD(ls.year, ls.slashB, ls.slashA)
		}
		res := EvaluateMovingTime(recISO, liveISO, recAt, now, opts)
		return res.Confirmed

	case edKindHiveLongYMD, edKindHiveShortYMD, edKindISODate, edKindProseDate, edKindCompactDate:
		recISO := formatYYYYMMDD(rs.year, rs.month, rs.day)
		liveISO := formatYYYYMMDD(ls.year, ls.month, ls.day)
		res := EvaluateMovingTime(recISO, liveISO, recAt, now, opts)
		return res.Confirmed
	}
	return false
}

func formatYYYYMMDD(y, m, d int) string {
	var b [10]byte
	b[0] = byte('0' + (y/1000)%10)
	b[1] = byte('0' + (y/100)%10)
	b[2] = byte('0' + (y/10)%10)
	b[3] = byte('0' + y%10)
	b[4] = '-'
	b[5] = byte('0' + (m/10)%10)
	b[6] = byte('0' + m%10)
	b[7] = '-'
	b[8] = byte('0' + (d/10)%10)
	b[9] = byte('0' + d%10)
	return string(b[:])
}

func formatYYYYMM(y, m int) string {
	var b [7]byte
	b[0] = byte('0' + (y/1000)%10)
	b[1] = byte('0' + (y/100)%10)
	b[2] = byte('0' + (y/10)%10)
	b[3] = byte('0' + y%10)
	b[4] = '-'
	b[5] = byte('0' + (m/10)%10)
	b[6] = byte('0' + m%10)
	return string(b[:])
}

func scanEmbeddedDateSpans(s string, allowCompact bool, dst []embeddedDateSpan) []embeddedDateSpan {
	n := len(s)
	for i := 0; i < n; {
		if sp, ok := scanEmbeddedDateAt(s, i, allowCompact); ok {
			dst = append(dst, sp)
			i = sp.end
			continue
		}
		i++
	}
	return dst
}

func scanEmbeddedDateAt(s string, pos int, allowCompact bool) (embeddedDateSpan, bool) {
	if pos >= len(s) || !isDateSpanStartBoundary(s, pos) {
		return embeddedDateSpan{}, false
	}
	c := s[pos]

	// 1. Hive partition paths: year=YYYY/month=M(M)[/day=D(D)] or y=YYYY/m=M(M)[/d=D(D)].
	if c == 'y' {
		if sp, ok := scanHivePartitionAt(s, pos); ok {
			return sp, true
		}
	}

	// 2. Digit-starting forms (ISO/SQL datetime, SigV4, ISO date, Year-Month,
	//    unpadded/padded slash date, day-first prose date, prefixed compact YYYYMMDD).
	if c >= '0' && c <= '9' {
		if sp, ok := scanDigitEmbeddedDateAt(s, pos, allowCompact); ok {
			return sp, true
		}
	}

	// 3. Letter-starting English prose dates (Month Day, Year or Weekday Month Day Year).
	if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') {
		if sp, ok := scanProseEmbeddedDateAt(s, pos); ok {
			return sp, true
		}
	}

	return embeddedDateSpan{}, false
}

func parseEmbeddedYear(s string, pos int) (int, bool) {
	if pos+4 > len(s) {
		return 0, false
	}
	y, ok := parse4Digits(s, pos)
	if !ok || y < embeddedDateMinYear || y > embeddedDateMaxYear {
		return 0, false
	}
	return y, true
}

func parse1Or2DigitsWithPad(s string, pos int) (val int, end int, pad padStyle, ok bool) {
	if pos >= len(s) || !isASCIIDigitByte(s[pos]) {
		return 0, pos, padNeutral, false
	}
	if pos+1 < len(s) && isASCIIDigitByte(s[pos+1]) {
		if pos+2 < len(s) && isASCIIDigitByte(s[pos+2]) {
			return 0, pos, padNeutral, false
		}
		v := int(s[pos]-'0')*10 + int(s[pos+1]-'0')
		p := padNeutral
		if s[pos] == '0' {
			p = padZero
		}
		return v, pos + 2, p, true
	}
	return int(s[pos] - '0'), pos + 1, padUnpadded, true
}

func scanHivePartitionAt(s string, pos int) (embeddedDateSpan, bool) {
	rem := s[pos:]
	var (
		longKeys bool
		yPrefix  string
		mPrefix  string
		dPrefix  string
	)
	switch {
	case strings.HasPrefix(rem, "year="):
		longKeys = true
		yPrefix = "year="
		mPrefix = "/month="
		dPrefix = "/day="
	case strings.HasPrefix(rem, "y="):
		longKeys = false
		yPrefix = "y="
		mPrefix = "/m="
		dPrefix = "/d="
	default:
		return embeddedDateSpan{}, false
	}

	cur := pos + len(yPrefix)
	year, ok := parseEmbeddedYear(s, cur)
	if !ok {
		return embeddedDateSpan{}, false
	}
	cur += 4
	if !strings.HasPrefix(s[cur:], mPrefix) {
		return embeddedDateSpan{}, false
	}
	cur += len(mPrefix)
	month, nextPos, mPad, ok := parse1Or2DigitsWithPad(s, cur)
	if !ok || month < 1 || month > 12 {
		return embeddedDateSpan{}, false
	}
	cur = nextPos

	// Check for optional /day= or /d=. If the prefix is present, day MUST be valid
	// (never silently match only year/month when /day=99 follows).
	if strings.HasPrefix(s[cur:], dPrefix) {
		cur += len(dPrefix)
		day, dayEnd, dPad, ok := parse1Or2DigitsWithPad(s, cur)
		if !ok || !isValidCalendarYMD(year, month, day) || !isDateSpanBoundary(s, dayEnd) {
			return embeddedDateSpan{}, false
		}
		kind := edKindHiveShortYMD
		if longKeys {
			kind = edKindHiveLongYMD
		}
		return embeddedDateSpan{
			start: pos,
			end:   dayEnd,
			kind:  kind,
			padA:  mPad,
			padB:  dPad,
			year:  year,
			month: month,
			day:   day,
		}, true
	}

	if !isDateSpanBoundary(s, cur) {
		return embeddedDateSpan{}, false
	}
	kind := edKindHiveShortYM
	if longKeys {
		kind = edKindHiveLongYM
	}
	return embeddedDateSpan{
		start: pos,
		end:   cur,
		kind:  kind,
		padA:  mPad,
		year:  year,
		month: month,
	}, true
}

func scanDigitEmbeddedDateAt(s string, pos int, allowCompact bool) (embeddedDateSpan, bool) {
	rem := s[pos:]

	// 1. ISO-8601 / SQL datetime: YYYY-MM-DD[T|t| ]HH:MM...
	if len(rem) >= 16 && rem[4] == '-' && rem[7] == '-' && (rem[10] == 'T' || rem[10] == 't' || rem[10] == ' ') && rem[13] == ':' {
		end := 16
		if end+3 <= len(rem) && rem[end] == ':' && isASCIIDigitByte(rem[end+1]) && isASCIIDigitByte(rem[end+2]) {
			end += 3
			if end < len(rem) && rem[end] == '.' {
				fEnd := end + 1
				for fEnd < len(rem) && isASCIIDigitByte(rem[fEnd]) {
					fEnd++
				}
				if fEnd > end+1 {
					end = fEnd
				}
			}
		}
		if end < len(rem) {
			if rem[end] == 'Z' || rem[end] == 'z' {
				end++
			} else if rem[end] == '+' || rem[end] == '-' {
				if end+6 <= len(rem) && rem[end+3] == ':' && isAllDigits(rem[end+1:end+3]) && isAllDigits(rem[end+4:end+6]) {
					end += 6
				} else if end+5 <= len(rem) && isAllDigits(rem[end+1:end+5]) {
					end += 5
				} else if end+3 <= len(rem) && isAllDigits(rem[end+1:end+3]) {
					end += 3
				}
			}
		}
		if isDateSpanBoundary(s, pos+end) {
			if p := parseFastISOOrSQLDateTime(rem[:end]); p.ok && p.t.Year() >= embeddedDateMinYear && p.t.Year() <= embeddedDateMaxYear {
				return embeddedDateSpan{start: pos, end: pos + end, kind: edKindDateTime, sep: rem[10], style: dtStyleISO}, true
			}
		}
	}

	// 2. AWS SigV4 timestamp: YYYYMMDDTHHMMSSZ (16 chars)
	if len(rem) >= 16 && rem[8] == 'T' && rem[15] == 'Z' && isDateSpanBoundary(s, pos+16) {
		if t, fmtKind := parseTimestamp(rem[:16], time.UTC); fmtKind == tsFormatAmzDate && t.Year() >= embeddedDateMinYear && t.Year() <= embeddedDateMaxYear {
			return embeddedDateSpan{start: pos, end: pos + 16, kind: edKindDateTime, style: dtStyleAmz}, true
		}
	}

	// 3. ISO / delimited YYYY-MM-DD, YYYY/MM/DD, YYYY.MM.DD (10 chars)
	if len(rem) >= 10 && (rem[4] == '-' || rem[4] == '/' || rem[4] == '.') && rem[7] == rem[4] && isDateSpanBoundary(s, pos+10) {
		sep := rem[4]
		if year, ok := parseEmbeddedYear(s, pos); ok {
			if month, okM := parse2Digits(s, pos+5); okM {
				if day, okD := parse2Digits(s, pos+8); okD && isValidCalendarYMD(year, month, day) {
					return embeddedDateSpan{
						start: pos,
						end:   pos + 10,
						kind:  edKindISODate,
						sep:   sep,
						year:  year,
						month: month,
						day:   day,
					}, true
				}
			}
		}
	}

	// 4. Day-first English prose date: "24 Dec 2026" / "24 December 2026" / "9 Dec, 2026".
	if sp, ok := scanDayFirstProseDateAt(s, pos); ok {
		return sp, true
	}

	// 5. Padded or unpadded slash date: A/B/YYYY (e.g. 12/9/2026, 9/12/2026, 12/24/2026, 24/12/2026).
	if sp, ok := scanSlashDateAt(s, pos); ok {
		return sp, true
	}

	// 6. Year-Month: YYYY-MM or YYYY/MM (7 chars), not followed by sep+digit
	//    and never following a non-calendar entity prefix (e.g. "INV-2026-11").
	if len(rem) >= 7 && (rem[4] == '-' || rem[4] == '/') && isDateSpanBoundary(s, pos+7) {
		sep := rem[4]
		if !(pos+8 < len(s) && s[pos+7] == sep && isASCIIDigitByte(s[pos+8])) && !isNonCalendarEntityPrefix(s, pos) {
			if year, ok := parseEmbeddedYear(s, pos); ok {
				if month, okM := parse2Digits(s, pos+5); okM && month >= 1 && month <= 12 {
					return embeddedDateSpan{
						start: pos,
						end:   pos + 7,
						kind:  edKindYearMonth,
						sep:   sep,
						year:  year,
						month: month,
					}, true
				}
			}
		}
	}

	// 7. Prefixed/suffixed textkey compact YYYYMMDD (8 digits) - NEVER bare
	//    standalone and NEVER after a non-calendar entity/ID prefix.
	if allowCompact && len(rem) >= 8 && (pos > 0 || pos+8 < len(s)) && isDateSpanBoundary(s, pos+8) {
		if isAllDigits(rem[:8]) && !isNonCalendarEntityPrefix(s, pos) {
			if year, ok := parseEmbeddedYear(s, pos); ok {
				if month, okM := parse2Digits(s, pos+4); okM {
					if day, okD := parse2Digits(s, pos+6); okD && isValidCalendarYMD(year, month, day) {
						return embeddedDateSpan{
							start: pos,
							end:   pos + 8,
							kind:  edKindCompactDate,
							year:  year,
							month: month,
							day:   day,
						}, true
					}
				}
			}
		}
	}

	return embeddedDateSpan{}, false
}

func scanSlashDateAt(s string, pos int) (embeddedDateSpan, bool) {
	if pos > 0 && s[pos-1] == '/' {
		return embeddedDateSpan{}, false
	}
	a, cur, padA, ok := parse1Or2DigitsWithPad(s, pos)
	if !ok || cur >= len(s) || s[cur] != '/' {
		return embeddedDateSpan{}, false
	}
	cur++
	b, cur, padB, ok := parse1Or2DigitsWithPad(s, cur)
	if !ok || cur >= len(s) || s[cur] != '/' {
		return embeddedDateSpan{}, false
	}
	cur++
	year, ok := parseEmbeddedYear(s, cur)
	if !ok {
		return embeddedDateSpan{}, false
	}
	end := cur + 4
	if !isDateSpanBoundary(s, end) || (end < len(s) && s[end] == '/') {
		return embeddedDateSpan{}, false
	}
	mdyValid := a >= 1 && a <= 12 && isValidCalendarYMD(year, a, b)
	dmyValid := b >= 1 && b <= 12 && isValidCalendarYMD(year, b, a)
	if !mdyValid && !dmyValid {
		return embeddedDateSpan{}, false
	}
	return embeddedDateSpan{
		start:    pos,
		end:      end,
		kind:     edKindSlashDate,
		padA:     padA,
		padB:     padB,
		year:     year,
		slashA:   a,
		slashB:   b,
		mdyValid: mdyValid,
		dmyValid: dmyValid,
	}, true
}

func scanDayFirstProseDateAt(s string, pos int) (embeddedDateSpan, bool) {
	day, cur, dPad, ok := parse1Or2DigitsWithPad(s, pos)
	if !ok || day < 1 || day > 31 {
		return embeddedDateSpan{}, false
	}
	if cur >= len(s) || s[cur] != ' ' {
		return embeddedDateSpan{}, false
	}
	cur++
	month, mStyle, mEnd, ok := parseProseMonthWordAt(s, cur)
	if !ok {
		return embeddedDateSpan{}, false
	}
	cur = mEnd
	style := proseStyleDayFirst
	if cur < len(s) && s[cur] == ',' {
		style |= proseStyleYearComma
		cur++
	}
	if cur >= len(s) || s[cur] != ' ' {
		return embeddedDateSpan{}, false
	}
	cur++
	year, ok := parseEmbeddedYear(s, cur)
	if !ok || !isValidCalendarYMD(year, month, day) {
		return embeddedDateSpan{}, false
	}
	end := cur + 4
	if !isDateSpanBoundary(s, end) {
		return embeddedDateSpan{}, false
	}
	return embeddedDateSpan{
		start:      pos,
		end:        end,
		kind:       edKindProseDate,
		style:      style,
		padB:       dPad,
		monthStyle: mStyle,
		year:       year,
		month:      month,
		day:        day,
	}, true
}

func scanProseEmbeddedDateAt(s string, pos int) (embeddedDateSpan, bool) {
	// Optional weekday prefix: "Thu Dec 24 2026", "Thu, Dec 24, 2026", "Thu, 24 Dec 2026".
	if wd, wdStyle, wdEnd, ok := parseProseWeekdayWordAt(s, pos); ok {
		cur := wdEnd
		wdFlags := proseStyleWeekday
		if wdStyle == weekdayStyleFull {
			wdFlags |= proseStyleFullWD
		}
		if cur < len(s) && s[cur] == ',' {
			wdFlags |= proseStyleWDComma
			cur++
		}
		if cur < len(s) && s[cur] == ' ' {
			cur++
			if sp, ok2 := scanMonthFirstProseDateAt(s, cur); ok2 {
				if time.Date(sp.year, time.Month(sp.month), sp.day, 0, 0, 0, 0, time.UTC).Weekday() == wd {
					sp.start = pos
					sp.style |= wdFlags
					return sp, true
				}
			}
			if sp, ok2 := scanDayFirstProseDateAt(s, cur); ok2 {
				if time.Date(sp.year, time.Month(sp.month), sp.day, 0, 0, 0, 0, time.UTC).Weekday() == wd {
					sp.start = pos
					sp.style |= wdFlags
					return sp, true
				}
			}
		}
	}
	return scanMonthFirstProseDateAt(s, pos)
}

func scanMonthFirstProseDateAt(s string, pos int) (embeddedDateSpan, bool) {
	month, mStyle, cur, ok := parseProseMonthWordAt(s, pos)
	if !ok {
		return embeddedDateSpan{}, false
	}
	if cur >= len(s) || s[cur] != ' ' {
		return embeddedDateSpan{}, false
	}
	cur++
	day, cur, dPad, ok := parse1Or2DigitsWithPad(s, cur)
	if !ok || day < 1 || day > 31 {
		return embeddedDateSpan{}, false
	}
	var style uint8
	if cur < len(s) && s[cur] == ',' {
		style |= proseStyleYearComma
		cur++
	}
	if cur >= len(s) || s[cur] != ' ' {
		return embeddedDateSpan{}, false
	}
	cur++
	year, ok := parseEmbeddedYear(s, cur)
	if !ok || !isValidCalendarYMD(year, month, day) {
		return embeddedDateSpan{}, false
	}
	end := cur + 4
	if !isDateSpanBoundary(s, end) {
		return embeddedDateSpan{}, false
	}
	return embeddedDateSpan{
		start:      pos,
		end:        end,
		kind:       edKindProseDate,
		style:      style,
		padB:       dPad,
		monthStyle: mStyle,
		year:       year,
		month:      month,
		day:        day,
	}, true
}

func scanAlphaWordAt(s string, pos int) (word string, end int) {
	end = pos
	for end < len(s) && ((s[end] >= 'A' && s[end] <= 'Z') || (s[end] >= 'a' && s[end] <= 'z')) {
		end++
	}
	return s[pos:end], end
}

func parseProseMonthWordAt(s string, pos int) (month int, style monthNameStyle, end int, ok bool) {
	word, end := scanAlphaWordAt(s, pos)
	if len(word) < 3 || len(word) > 9 {
		return 0, monthStyleNone, pos, false
	}
	if end < len(s) && isASCIIDigitByte(s[end]) {
		return 0, monthStyleNone, pos, false
	}
	m, ms, _, valid := parseEnglishMonthName(word)
	if !valid {
		return 0, monthStyleNone, pos, false
	}
	return m, ms, end, true
}

func parseProseWeekdayWordAt(s string, pos int) (time.Weekday, weekdayNameStyle, int, bool) {
	word, end := scanAlphaWordAt(s, pos)
	if len(word) < 3 || len(word) > 9 {
		return 0, weekdayStyleNone, pos, false
	}
	if end < len(s) && isASCIIDigitByte(s[end]) {
		return 0, weekdayStyleNone, pos, false
	}
	wd, ws, _, valid := parseEnglishWeekdayName(word)
	if !valid {
		return 0, weekdayStyleNone, pos, false
	}
	return wd, ws, end, true
}

// isNonCalendarEntityPrefix reports whether the immediately preceding prefix
// token before a compact YYYYMMDD or YYYY-MM token denotes an entity or
// business identifier rather than a date-keyed bucket (e.g. "invoice:20261224",
// "invoice#20261224", "order:20261224", "INV-2026-11").
//
// When an ID already stands between the entity word and the date separator
// (e.g. "rl:user-7:20261224"), the immediate token ends in a digit and is NOT
// treated as a non-calendar entity prefix.
func isNonCalendarEntityPrefix(s string, pos int) bool {
	if pos == 0 {
		return false
	}
	// Walk back across immediate separator(s) (':', '_', '-', '/', '=', '.', '#').
	end := pos
	for end > 0 {
		b := s[end-1]
		if b == ':' || b == '_' || b == '-' || b == '/' || b == '=' || b == '.' || b == '#' {
			end--
			continue
		}
		break
	}
	if end == pos || end == 0 {
		return false
	}
	// Only inspect the immediate trailing word right before the separator. If
	// the segment ends in a digit (e.g. "user-7" in "rl:user-7:20261224"), an
	// entity ID already separates the entity word from the date.
	if !isASCIIAlphaByte(s[end-1]) {
		return false
	}
	wStart := end
	for wStart > 0 && isASCIIAlphaByte(s[wStart-1]) {
		wStart--
	}
	return isNonCalendarEntityWord(strings.ToLower(s[wStart:end]))
}

func isNonCalendarEntityWord(word string) bool {
	switch word {
	case "invoice", "inv", "order", "ord", "user", "usr", "account", "acct",
		"customer", "cust", "ticket", "tkt", "item", "sku", "product", "prod",
		"payment", "pay", "txn", "tx", "transaction", "receipt", "rcpt",
		"member", "client", "tenant", "org", "project", "doc", "case", "claim",
		"policy", "contract", "shipment", "parcel", "tracking", "voucher",
		"coupon", "card", "phone", "tel", "zip", "postal", "ssn", "iban",
		"pin", "code", "id", "no", "num", "number", "seq", "ref", "serial",
		"price", "cost", "amount", "qty":
		return true
	}
	return false
}

func isASCIIAlphaByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}
