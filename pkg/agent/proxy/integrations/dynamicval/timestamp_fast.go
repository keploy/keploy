package dynamicval

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Fixed-size table of quarter-hour UTC offsets from -12:00 to +14:00
// (105 entries, zero map, zero growth) so numeric-offset timestamp parsing
// allocates zero *time.Location structs on common real-world offsets.
const (
	tsFastMinQuarterHour = -12 * 4 // -12:00
	tsFastMaxQuarterHour = 14 * 4  // +14:00
)

var tsFastQuarterHourZones = func() [tsFastMaxQuarterHour - tsFastMinQuarterHour + 1]*time.Location {
	var zones [tsFastMaxQuarterHour - tsFastMinQuarterHour + 1]*time.Location
	for q := tsFastMinQuarterHour; q <= tsFastMaxQuarterHour; q++ {
		zones[q-tsFastMinQuarterHour] = time.FixedZone("", q*15*60)
	}
	return zones
}()

func fixedOffsetLocation(offSec int) *time.Location {
	if offSec%900 == 0 {
		q := offSec / 900
		if q >= tsFastMinQuarterHour && q <= tsFastMaxQuarterHour {
			return tsFastQuarterHourZones[q-tsFastMinQuarterHour]
		}
	}
	return time.FixedZone("", offSec)
}

func rezoneNaiveWall(wall time.Time, loc *time.Location) time.Time {
	if loc == nil || loc == time.UTC {
		return wall
	}
	return time.Date(
		wall.Year(), wall.Month(), wall.Day(),
		wall.Hour(), wall.Minute(), wall.Second(), wall.Nanosecond(),
		loc,
	)
}

func parseASCII2(s string, i int) (int, bool) {
	c0, c1 := s[i], s[i+1]
	if c0 < '0' || c0 > '9' || c1 < '0' || c1 > '9' {
		return 0, false
	}
	return int(c0-'0')*10 + int(c1-'0'), true
}

// parseASCII1Or2 mirrors Go time.getnum(value, false) for stdHour ("15"),
// consuming 2 digits if available or 1 digit otherwise.
func parseASCII1Or2(s string, i int) (int, int, bool) {
	if i >= len(s) || s[i] < '0' || s[i] > '9' {
		return 0, i, false
	}
	if i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9' {
		return int(s[i]-'0')*10 + int(s[i+1]-'0'), i + 2, true
	}
	return int(s[i] - '0'), i + 1, true
}

func parseASCII4(s string, i int) (int, bool) {
	c0, c1, c2, c3 := s[i], s[i+1], s[i+2], s[i+3]
	if c0 < '0' || c0 > '9' || c1 < '0' || c1 > '9' || c2 < '0' || c2 > '9' || c3 < '0' || c3 > '9' {
		return 0, false
	}
	return int(c0-'0')*1000 + int(c1-'0')*100 + int(c2-'0')*10 + int(c3-'0'), true
}

func validTimestampYMD(y, m, d int) bool {
	return y >= 0 && y <= 9999 && m >= 1 && m <= 12 && d >= 1 && d <= daysInCalendarMonth(y, m)
}

func validTimestampHMS(h, mi, sec int) bool {
	return h >= 0 && h <= 23 && mi >= 0 && mi <= 59 && sec >= 0 && sec <= 59
}

// parseOptionalFracSec parses an optional Go ".999999999" fractional-seconds
// component (accepting '.' or ',' followed by 1+ ASCII digits, using the first
// 9 digits just like Go's stdFracSecond9 / parseNanoseconds) starting at pos.
// Returns (nsec, nextPos, ok). If s[pos] is neither '.' nor ',', returns
// (0, pos, true).
func parseOptionalFracSec(s string, pos int) (int, int, bool) {
	if pos >= len(s) || (s[pos] != '.' && s[pos] != ',') {
		return 0, pos, true
	}
	start := pos + 1
	end := start
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	nDigits := end - start
	if nDigits < 1 {
		return 0, pos, false
	}
	limit := end
	if nDigits > 9 {
		limit = start + 9
		nDigits = 9
	}
	nsec := 0
	for i := start; i < limit; i++ {
		nsec = nsec*10 + int(s[i]-'0')
	}
	for i := nDigits; i < 9; i++ {
		nsec *= 10
	}
	return nsec, end, true
}

// dateWithParsedZone builds a time.Time matching Go stdlib time.Parse zone
// semantics: literal "Z" uses time.UTC directly; numeric offsets adopt
// time.Local when time.Local has the same offset at that instant (preserving
// Zone() names such as "UTC" on TZ=UTC or "IST" on TZ=Asia/Kolkata), and fall
// back to fixedOffsetLocation(offSec) otherwise. Zero heap allocations for all
// standard quarter-hour offsets.
func dateWithParsedZone(y, mo, d, h, mi, sec, nsec, offSec int, isUTC bool) time.Time {
	if isUTC {
		return time.Date(y, time.Month(mo), d, h, mi, sec, nsec, time.UTC)
	}
	t := time.Date(y, time.Month(mo), d, h, mi, sec, nsec, fixedOffsetLocation(offSec))
	tl := t.In(time.Local)
	if _, localOff := tl.Zone(); localOff == offSec {
		return tl
	}
	return t
}

// parseNumericZoneSuffix parses a numeric timezone offset matching Go's
// "-07:00", "-0700", "-07", or (when allowZ is true) "Z".
func parseNumericZoneSuffix(z string, allowZ, allowColon, allowCompact, allowShort bool) (offSec int, isUTC bool, ok bool) {
	if len(z) == 0 {
		return 0, false, false
	}
	if allowZ && z == "Z" {
		return 0, true, true
	}
	var sign int
	switch z[0] {
	case '+':
		sign = 1
	case '-':
		sign = -1
	default:
		return 0, false, false
	}
	switch len(z) {
	case 6:
		if !allowColon || z[3] != ':' {
			return 0, false, false
		}
		oh, ok1 := parseASCII2(z, 1)
		om, ok2 := parseASCII2(z, 4)
		// Go time.Parse allows offset hour up to 24 and minute up to 60.
		if !ok1 || !ok2 || oh > 24 || om > 60 {
			return 0, false, false
		}
		return sign * (oh*3600 + om*60), false, true
	case 5:
		if !allowCompact {
			return 0, false, false
		}
		oh, ok1 := parseASCII2(z, 1)
		om, ok2 := parseASCII2(z, 3)
		if !ok1 || !ok2 || oh > 24 || om > 60 {
			return 0, false, false
		}
		return sign * (oh*3600 + om*60), false, true
	case 3:
		if !allowShort {
			return 0, false, false
		}
		oh, ok1 := parseASCII2(z, 1)
		if !ok1 || oh > 24 {
			return 0, false, false
		}
		return sign * oh * 3600, false, true
	default:
		return 0, false, false
	}
}

func parseMonth3ASCII(s string, i int) (int, bool) {
	c0, c1, c2 := s[i], s[i+1], s[i+2]
	// Case-insensitive match matching Go time.Parse "Jan".
	if c0 >= 'A' && c0 <= 'Z' {
		c0 += 'a' - 'A'
	}
	if c1 >= 'A' && c1 <= 'Z' {
		c1 += 'a' - 'A'
	}
	if c2 >= 'A' && c2 <= 'Z' {
		c2 += 'a' - 'A'
	}
	switch uint32(c0)<<16 | uint32(c1)<<8 | uint32(c2) {
	case 'j'<<16 | 'a'<<8 | 'n':
		return 1, true
	case 'f'<<16 | 'e'<<8 | 'b':
		return 2, true
	case 'm'<<16 | 'a'<<8 | 'r':
		return 3, true
	case 'a'<<16 | 'p'<<8 | 'r':
		return 4, true
	case 'm'<<16 | 'a'<<8 | 'y':
		return 5, true
	case 'j'<<16 | 'u'<<8 | 'n':
		return 6, true
	case 'j'<<16 | 'u'<<8 | 'l':
		return 7, true
	case 'a'<<16 | 'u'<<8 | 'g':
		return 8, true
	case 's'<<16 | 'e'<<8 | 'p':
		return 9, true
	case 'o'<<16 | 'c'<<8 | 't':
		return 10, true
	case 'n'<<16 | 'o'<<8 | 'v':
		return 11, true
	case 'd'<<16 | 'e'<<8 | 'c':
		return 12, true
	default:
		return 0, false
	}
}

func plainDateKindFast(s string) plainDateFmt {
	switch len(s) {
	case 11:
		if s[2] == '-' && s[6] == '-' {
			d, ok1 := parseASCII2(s, 0)
			mo, ok2 := parseMonth3ASCII(s, 3)
			y, ok3 := parseASCII4(s, 7)
			if ok1 && ok2 && ok3 && validTimestampYMD(y, mo, d) {
				return plainDateNamedDMY
			}
		}
		if s[4] == '-' && s[8] == '-' {
			y, ok1 := parseASCII4(s, 0)
			mo, ok2 := parseMonth3ASCII(s, 5)
			d, ok3 := parseASCII2(s, 9)
			if ok1 && ok2 && ok3 && validTimestampYMD(y, mo, d) {
				return plainDateNamedYMD
			}
		}
	case 10:
		if s[4] == '-' && s[7] == '-' {
			y, ok1 := parseASCII4(s, 0)
			mo, ok2 := parseASCII2(s, 5)
			d, ok3 := parseASCII2(s, 8)
			if ok1 && ok2 && ok3 && validTimestampYMD(y, mo, d) {
				return plainDateISO
			}
		}
		if s[2] == '/' && s[5] == '/' {
			d, ok1 := parseASCII2(s, 0)
			mo, ok2 := parseASCII2(s, 3)
			y, ok3 := parseASCII4(s, 6)
			if ok1 && ok2 && ok3 && validTimestampYMD(y, mo, d) {
				return plainDateDMY
			}
		}
		if s[4] == '.' && s[7] == '.' {
			y, ok1 := parseASCII4(s, 0)
			mo, ok2 := parseASCII2(s, 5)
			d, ok3 := parseASCII2(s, 8)
			if ok1 && ok2 && ok3 && validTimestampYMD(y, mo, d) {
				return plainDateDotYMD
			}
		}
		if s[2] == '.' && s[5] == '.' {
			d, ok1 := parseASCII2(s, 0)
			mo, ok2 := parseASCII2(s, 3)
			y, ok3 := parseASCII4(s, 6)
			if ok1 && ok2 && ok3 && validTimestampYMD(y, mo, d) {
				return plainDateDotDMY
			}
		}
	case 8:
		y, ok1 := parseASCII4(s, 0)
		mo, ok2 := parseASCII2(s, 4)
		d, ok3 := parseASCII2(s, 6)
		if ok1 && ok2 && ok3 && y >= 2000 && y <= 2100 && validTimestampYMD(y, mo, d) {
			return plainDateCompact
		}
	}
	return plainDateNone
}

func parseISO8601Fast(s string, loc *time.Location) (time.Time, tsFormat) {
	// Match legacy trailing-'z' normalization (only before Java [Zone] strip)
	// without allocating a new string.
	trailingLowerZ := s[len(s)-1] == 'z'
	iso := s
	if br := strings.IndexByte(iso, '['); br >= 16 && iso[len(iso)-1] == ']' {
		iso = iso[:br]
		trailingLowerZ = false
	}
	if len(iso) < 15 {
		return time.Time{}, tsFormatNone
	}
	y, okY := parseASCII4(iso, 0)
	mo, okMo := parseASCII2(iso, 5)
	d, okD := parseASCII2(iso, 8)
	if !okY || !okMo || !okD || !validTimestampYMD(y, mo, d) {
		return time.Time{}, tsFormatNone
	}
	h, hEnd, okH := parseASCII1Or2(iso, 11)
	if !okH || h > 23 || hEnd+3 > len(iso) || iso[hEnd] != ':' {
		return time.Time{}, tsFormatNone
	}
	mi, okMi := parseASCII2(iso, hEnd+1)
	if !okMi || mi > 59 {
		return time.Time{}, tsFormatNone
	}
	afterMin := hEnd + 3

	// Naive ISO-8601 without seconds: "2006-01-02T15:04" (requires 2-digit hour)
	if afterMin == len(iso) {
		if hEnd != 13 {
			return time.Time{}, tsFormatNone
		}
		return time.Date(y, time.Month(mo), d, h, mi, 0, 0, loc), tsFormatNaiveISOT
	}

	// Seconds-omitted ISO-8601 with zone: "2006-01-02T15:04Z", "+05:30", "+0530", "+05"
	cNext := iso[afterMin]
	if cNext == 'Z' || (cNext == 'z' && trailingLowerZ && afterMin+1 == len(iso)) || cNext == '+' || cNext == '-' {
		if hEnd != 13 {
			return time.Time{}, tsFormatNone
		}
		z := iso[afterMin:]
		if cNext == 'z' {
			return time.Date(y, time.Month(mo), d, h, mi, 0, 0, time.UTC), tsFormatRFC3339
		}
		if offSec, isUTC, okZ := parseNumericZoneSuffix(z, true, true, true, true); okZ {
			return dateWithParsedZone(y, mo, d, h, mi, 0, 0, offSec, isUTC), tsFormatRFC3339
		}
		return time.Time{}, tsFormatNone
	}

	// Seconds-present forms: "2006-01-02T15:04:05[.frac][zone]"
	if cNext != ':' || afterMin+3 > len(iso) {
		return time.Time{}, tsFormatNone
	}
	sec, okSec := parseASCII2(iso, afterMin+1)
	if !okSec || sec > 59 {
		return time.Time{}, tsFormatNone
	}
	nsec, pos, okFrac := parseOptionalFracSec(iso, afterMin+3)
	if !okFrac {
		return time.Time{}, tsFormatNone
	}
	if pos == len(iso) {
		if hEnd != 13 {
			return time.Time{}, tsFormatNone
		}
		return time.Date(y, time.Month(mo), d, h, mi, sec, nsec, loc), tsFormatNaiveISOT
	}
	if len(iso) < 20 {
		return time.Time{}, tsFormatNone
	}
	z := iso[pos:]
	if len(z) == 1 && (z[0] == 'Z' || (z[0] == 'z' && trailingLowerZ)) {
		return time.Date(y, time.Month(mo), d, h, mi, sec, nsec, time.UTC), tsFormatRFC3339
	}
	if offSec, isUTC, okZ := parseNumericZoneSuffix(z, false, true, true, true); okZ {
		return dateWithParsedZone(y, mo, d, h, mi, sec, nsec, offSec, isUTC), tsFormatRFC3339
	}
	return time.Time{}, tsFormatNone
}

func parseSQLDateTimeFast(s string, loc *time.Location) (time.Time, tsFormat) {
	y, okY := parseASCII4(s, 0)
	mo, okMo := parseASCII2(s, 5)
	d, okD := parseASCII2(s, 8)
	// Outer guard enforces s[10]==' ', s[13]==':', s[16]==':', so s[11:13] is
	// either a 2-digit hour "HH" or an extra space plus 1-digit hour " H"
	// (Go time.Parse skips multiple spaces and allows 1-digit stdHour).
	var h int
	var okH bool
	if s[11] == ' ' {
		if s[12] >= '0' && s[12] <= '9' {
			h, okH = int(s[12]-'0'), true
		}
	} else {
		h, okH = parseASCII2(s, 11)
	}
	mi, okMi := parseASCII2(s, 14)
	sec, okSec := parseASCII2(s, 17)
	if !okY || !okMo || !okD || !okH || !okMi || !okSec || !validTimestampYMD(y, mo, d) || !validTimestampHMS(h, mi, sec) {
		return time.Time{}, tsFormatNone
	}

	clean := s
	strippedMono := false
	if mIdx := strings.Index(clean, " m="); mIdx > 19 {
		clean = clean[:mIdx]
		strippedMono = true
	}

	nsec, pos, okFrac := parseOptionalFracSec(clean, 19)
	if !okFrac {
		return time.Time{}, tsFormatNone
	}

	// Naive SQL date-time: "2006-01-02 15:04:05[.frac]" (never strips " m=").
	if pos == len(clean) {
		if strippedMono {
			return time.Time{}, tsFormatNone
		}
		return time.Date(y, time.Month(mo), d, h, mi, sec, nsec, loc), tsFormatNaiveDateTime
	}

	tail := clean[pos:]
	// Attached zone without leading space: "Z", "+07:00", "+0700", "+07".
	if tail[0] != ' ' {
		if offSec, isUTC, okZ := parseNumericZoneSuffix(tail, true, true, true, true); okZ {
			return dateWithParsedZone(y, mo, d, h, mi, sec, nsec, offSec, isUTC), tsFormatSQLWithTZ
		}
		return time.Time{}, tsFormatNone
	}

	rest := tail[1:]
	for len(rest) > 0 && rest[0] == ' ' {
		rest = rest[1:]
	}
	if len(rest) == 0 {
		return time.Time{}, tsFormatNone
	}

	// Space-separated numeric offset alone: " +0700" or " +07:00"
	// (2-digit " +07" falls through to Go's "MST" layout, matching legacy),
	// or Go time.String() / Ruby: " -0700 MST" or " -0700 -0700".
	if rest[0] == '+' || rest[0] == '-' {
		if sp := strings.IndexByte(rest, ' '); sp < 0 {
			if offSec, isUTC, okZ := parseNumericZoneSuffix(rest, false, true, true, false); okZ {
				return dateWithParsedZone(y, mo, d, h, mi, sec, nsec, offSec, isUTC), tsFormatSQLWithTZ
			}
			// Go's MST layout also accepts signed 0..23 hour tokens (e.g. "+05", "+3").
			if isGoMSTSignedToken(rest) {
				if t, err := time.Parse("2006-01-02 15:04:05.999999999 MST", clean); err == nil {
					return t, tsFormatSQLWithTZ
				}
			}
			return time.Time{}, tsFormatNone
		} else {
			if sp != 5 {
				return time.Time{}, tsFormatNone
			}
			secondStart := sp + 1
			for secondStart < len(rest) && rest[secondStart] == ' ' {
				secondStart++
			}
			if secondStart >= len(rest) {
				return time.Time{}, tsFormatNone
			}
			second := rest[secondStart:]
			// Fast zero-alloc path for "+0000 UTC" (Go time.UTC.String()).
			if rest[:5] == "+0000" && second == "UTC" {
				return time.Date(y, time.Month(mo), d, h, mi, sec, nsec, time.UTC), tsFormatSQLWithTZ
			}
			if second[0] == '+' || second[0] == '-' {
				// Legacy tries "-0700 MST" before "-0700 -0700"; Go's MST
				// matches signed tokens with numeric value 0..23 (e.g. "+0000").
				if isGoMSTSignedToken(second) {
					if t, err := time.Parse("2006-01-02 15:04:05.999999999 -0700 MST", clean); err == nil {
						return t, tsFormatSQLWithTZ
					}
					return time.Time{}, tsFormatNone
				}
				if t, err := time.Parse("2006-01-02 15:04:05.999999999 -0700 -0700", clean); err == nil {
					return t, tsFormatSQLWithTZ
				}
				return time.Time{}, tsFormatNone
			}
			if isGoMSTNamedToken(second) {
				if t, err := time.Parse("2006-01-02 15:04:05.999999999 -0700 MST", clean); err == nil {
					return t, tsFormatSQLWithTZ
				}
			}
			return time.Time{}, tsFormatNone
		}
	}

	// Space-separated named timezone: " UTC", " MST", etc.
	if rest == "UTC" {
		return time.Date(y, time.Month(mo), d, h, mi, sec, nsec, time.UTC), tsFormatSQLWithTZ
	}
	if isGoMSTNamedToken(rest) {
		if t, err := time.Parse("2006-01-02 15:04:05.999999999 MST", clean); err == nil {
			return t, tsFormatSQLWithTZ
		}
	}
	return time.Time{}, tsFormatNone
}

// isGoMSTSignedToken mirrors Go time.parseSignedOffset (exact full-string match)
// so non-zone suffixes reject in O(1) with zero allocations.
func isGoMSTSignedToken(s string) bool {
	if len(s) < 2 || (s[0] != '+' && s[0] != '-') {
		return false
	}
	val := 0
	for i := 1; i < len(s); i++ {
		d := s[i] - '0'
		if d > 9 {
			return false
		}
		val = val*10 + int(d)
		if val > 23 {
			return false
		}
	}
	return true
}

// isGoMSTNamedToken mirrors Go time.parseTimeZone for named zones (exact full
// string match) so lowercase/garbage suffixes never allocate a time.ParseError.
func isGoMSTNamedToken(s string) bool {
	if len(s) < 3 {
		return false
	}
	if s == "ChST" || s == "MeST" {
		return true
	}
	if len(s) >= 3 && s[:3] == "GMT" {
		return len(s) == 3 || isGoMSTSignedToken(s[3:])
	}
	if len(s) > 5 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 'A' || s[i] > 'Z' {
			return false
		}
	}
	switch len(s) {
	case 3:
		return true
	case 4:
		return s[3] == 'T' || s == "WITA"
	case 5:
		return s[4] == 'T'
	}
	return false
}

// parseAlphaDateFast dispatches alpha-starting dates (HTTP-date / RFC1123 /
// RFC850 / JS / UnixDate / RubyDate / ANSIC) directly to the single matching
// Go layout based on comma, year position, and trailing zone form.
func parseAlphaDateFast(s string, loc *time.Location) (time.Time, tsFormat) {
	clean := s
	if paren := strings.Index(clean, " ("); paren > 20 && clean[len(clean)-1] == ')' {
		clean = clean[:paren]
	}

	if comma := strings.IndexByte(clean, ','); comma >= 0 {
		// Full weekday name: RFC850 ("Monday, 02-Jan-06 15:04:05 MST").
		if comma > 3 {
			if t, err := time.Parse(time.RFC850, clean); err == nil {
				return t, tsFormatHTTPDate
			}
			return time.Time{}, tsFormatNone
		}
		if comma != 3 {
			return time.Time{}, tsFormatNone
		}
		lastSp := strings.LastIndexByte(clean, ' ')
		if lastSp < 5 || lastSp+1 >= len(clean) {
			return time.Time{}, tsFormatNone
		}
		// Determine whether the day token after ", " has 2 digits (matching
		// http.TimeFormat / time.RFC1123 "02" vs 1-digit "2").
		dayIdx := comma + 1
		for dayIdx < len(clean) && clean[dayIdx] == ' ' {
			dayIdx++
		}
		twoDigitDay := dayIdx+2 <= len(clean) &&
			clean[dayIdx] >= '0' && clean[dayIdx] <= '9' &&
			clean[dayIdx+1] >= '0' && clean[dayIdx+1] <= '9'

		zone := clean[lastSp+1:]
		if zone[0] == '+' || zone[0] == '-' {
			// Legacy tries RFC1123 (2-digit day, MST) before RFC1123Z (-0700),
			// and 1-digit-day -0700 before 1-digit-day MST.
			if twoDigitDay && isGoMSTSignedToken(zone) {
				if t, err := time.Parse(time.RFC1123, clean); err == nil {
					return t, tsFormatHTTPDate
				}
				return time.Time{}, tsFormatNone
			}
			if len(zone) == 5 {
				if t, err := time.Parse("Mon, 2 Jan 2006 15:04:05 -0700", clean); err == nil {
					return t, tsFormatHTTPDate
				}
				return time.Time{}, tsFormatNone
			}
			if isGoMSTSignedToken(zone) {
				if t, err := time.Parse("Mon, 2 Jan 2006 15:04:05 MST", clean); err == nil {
					return t, tsFormatHTTPDate
				}
			}
			return time.Time{}, tsFormatNone
		}
		// Preserve http.TimeFormat UTC location for 2-digit-day "... GMT".
		if zone == "GMT" && twoDigitDay {
			if t, err := time.Parse(http.TimeFormat, clean); err == nil {
				return t, tsFormatHTTPDate
			}
			return time.Time{}, tsFormatNone
		}
		if isGoMSTNamedToken(zone) {
			if t, err := time.Parse("Mon, 2 Jan 2006 15:04:05 MST", clean); err == nil {
				return t, tsFormatHTTPDate
			}
		}
		return time.Time{}, tsFormatNone
	}

	// No comma: JS Date ("Mon Jan 02 2006 15:04:05 GMT-0700"), UnixDate, RubyDate, ANSIC.
	if len(clean) >= 9 {
		tail := clean[len(clean)-9 : len(clean)-4]
		if tail == " GMT+" || tail == " GMT-" {
			if t, err := time.Parse("Mon Jan 2 2006 15:04:05 GMT-0700", clean); err == nil {
				return t, tsFormatHTTPDate
			}
			return time.Time{}, tsFormatNone
		}
	}

	// UnixDate / RubyDate / ANSIC all end with " YYYY" (4-digit year).
	lastSp := strings.LastIndexByte(clean, ' ')
	if lastSp < 15 || len(clean)-lastSp-1 != 4 {
		return time.Time{}, tsFormatNone
	}
	beforeYear := clean[:lastSp]
	for len(beforeYear) > 0 && beforeYear[len(beforeYear)-1] == ' ' {
		beforeYear = beforeYear[:len(beforeYear)-1]
	}
	prevSp := strings.LastIndexByte(beforeYear, ' ')
	if prevSp < 0 || prevSp+1 >= len(beforeYear) {
		return time.Time{}, tsFormatNone
	}
	mid := beforeYear[prevSp+1:]
	// If token before year contains ':' it is HH:MM:SS -> ANSIC (no zone).
	if strings.IndexByte(mid, ':') >= 0 {
		if t, err := time.ParseInLocation(time.ANSIC, clean, loc); err == nil {
			return t, tsFormatANSIC
		}
		return time.Time{}, tsFormatNone
	}
	if mid[0] == '+' || mid[0] == '-' {
		// Legacy tries UnixDate (MST) before RubyDate (-0700).
		if isGoMSTSignedToken(mid) {
			if t, err := time.Parse(time.UnixDate, clean); err == nil {
				return t, tsFormatUnixDate
			}
			return time.Time{}, tsFormatNone
		}
		if len(mid) == 5 {
			if t, err := time.Parse(time.RubyDate, clean); err == nil {
				return t, tsFormatRubyDate
			}
		}
		return time.Time{}, tsFormatNone
	}
	if isGoMSTNamedToken(mid) {
		if t, err := time.Parse(time.UnixDate, clean); err == nil {
			return t, tsFormatUnixDate
		}
	}
	return time.Time{}, tsFormatNone
}

func parseScaledDigits(s string, maxDigits int) (int64, bool) {
	if len(s) == 0 {
		return 0, false
	}
	if len(s) > maxDigits {
		s = s[:maxDigits]
	}
	var v int64
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int64(c-'0')
	}
	for i := len(s); i < maxDigits; i++ {
		v *= 10
	}
	return v, true
}

func parseTimestampFast(s string, loc *time.Location) (time.Time, tsFormat) {
	if s == "" || len(s) > maxTimestampLen {
		return time.Time{}, tsFormatNone
	}
	if loc == nil {
		loc = time.UTC
	}

	// 1. AWS SigV4 X-Amz-Date: "20060102T150405Z"
	if len(s) == 16 && s[8] == 'T' && s[15] == 'Z' {
		y, okY := parseASCII4(s, 0)
		mo, okMo := parseASCII2(s, 4)
		d, okD := parseASCII2(s, 6)
		h, okH := parseASCII2(s, 9)
		mi, okMi := parseASCII2(s, 11)
		sec, okSec := parseASCII2(s, 13)
		if okY && okMo && okD && okH && okMi && okSec && validTimestampYMD(y, mo, d) && validTimestampHMS(h, mi, sec) {
			return time.Date(y, time.Month(mo), d, h, mi, sec, 0, time.UTC), tsFormatAmzDate
		}
		return time.Time{}, tsFormatNone
	}

	// 2. ISO-8601 / RFC3339 / Java ZonedDateTime / naive ISO-T.
	if len(s) >= 16 && s[4] == '-' && s[7] == '-' && (s[10] == 'T' || s[10] == 't') {
		return parseISO8601Fast(s, loc)
	}

	// 3. SQL / PostgreSQL timestamptz / Ruby / Go time.String() / naive SQL.
	if len(s) >= 19 && s[4] == '-' && s[7] == '-' && s[10] == ' ' && s[13] == ':' && s[16] == ':' {
		return parseSQLDateTimeFast(s, loc)
	}

	// 4. Alpha-starting dates: HTTP-date / RFC1123 / RFC850 / JS / UnixDate / RubyDate / ANSIC.
	if len(s) >= 20 && isASCIIAlpha(s[0]) && hasWeekdayDatePrefix(s) && strings.IndexByte(s, ':') >= 0 {
		return parseAlphaDateFast(s, loc)
	}

	// 5. Compact yyyyMMddHHmmss (+ optional .SSS).
	if len(s) == 14 && isAllDigits(s) {
		y, okY := parseASCII4(s, 0)
		mo, okMo := parseASCII2(s, 4)
		d, okD := parseASCII2(s, 6)
		h, okH := parseASCII2(s, 8)
		mi, okMi := parseASCII2(s, 10)
		sec, okSec := parseASCII2(s, 12)
		if okY && okMo && okD && okH && okMi && okSec && y >= 2000 && y <= 2100 && validTimestampYMD(y, mo, d) && validTimestampHMS(h, mi, sec) {
			return time.Date(y, time.Month(mo), d, h, mi, sec, 0, loc), tsFormatCompactDateTime
		}
		return time.Time{}, tsFormatNone
	}
	if len(s) == 18 && s[14] == '.' && isAllDigits(s[:14]) && isAllDigits(s[15:]) {
		y, okY := parseASCII4(s, 0)
		mo, okMo := parseASCII2(s, 4)
		d, okD := parseASCII2(s, 6)
		h, okH := parseASCII2(s, 8)
		mi, okMi := parseASCII2(s, 10)
		sec, okSec := parseASCII2(s, 12)
		ms := int(s[15]-'0')*100 + int(s[16]-'0')*10 + int(s[17]-'0')
		if okY && okMo && okD && okH && okMi && okSec && y >= 2000 && y <= 2100 && validTimestampYMD(y, mo, d) && validTimestampHMS(h, mi, sec) {
			return time.Date(y, time.Month(mo), d, h, mi, sec, ms*1e6, loc), tsFormatCompactDateTime
		}
		return time.Time{}, tsFormatNone
	}

	// 6. Fractional Unix seconds (10 digits + "." + frac) and milliseconds (13 digits + "." + frac).
	if dot := strings.IndexByte(s, '.'); (dot == 10 || dot == 13) && len(s) > dot+1 && len(s) <= 30 {
		intPart, fracPart := s[:dot], s[dot+1:]
		if isAllDigits(intPart) && isAllDigits(fracPart) {
			if dot == 10 {
				sec, err := strconv.ParseInt(intPart, 10, 64)
				if err == nil && sec >= 946684800 && sec <= 4102444800 {
					if nsec, okF := parseScaledDigits(fracPart, 9); okF {
						return time.Unix(sec, nsec).UTC(), tsFormatUnixSec
					}
				}
			} else {
				ms, err := strconv.ParseInt(intPart, 10, 64)
				if err == nil && ms >= 946684800000 && ms <= 4102444800000 {
					if subMsNs, okF := parseScaledDigits(fracPart, 6); okF {
						return time.Unix(ms/1000, (ms%1000)*1e6+subMsNs).UTC(), tsFormatUnixMilli
					}
				}
			}
		}
		return time.Time{}, tsFormatNone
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
