package http

import (
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
)

func isCalendarBoundaryByte(b byte) bool {
	return !((b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9'))
}

func isValidCalYear(y int) bool  { return y >= 1900 && y <= 2100 }
func isValidCalMonth(m int) bool { return m >= 1 && m <= 12 }
func isValidCalDay(d int) bool   { return d >= 1 && d <= 31 }

func parse4Digits(s string) (int, bool) {
	if len(s) < 4 {
		return 0, false
	}
	v := 0
	for i := 0; i < 4; i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int(c-'0')
	}
	return v, true
}

func parse2Digits(s string) (int, bool) {
	if len(s) < 2 {
		return 0, false
	}
	c0, c1 := s[0], s[1]
	if c0 < '0' || c0 > '9' || c1 < '0' || c1 > '9' {
		return 0, false
	}
	return int(c0-'0')*10 + int(c1-'0'), true
}

// matchISOTimestampAt attempts to match an ISO-8601 timestamp token
// (YYYY-MM-DD[T ]HH:MM:SS(.frac)?(Z|[+-]HH:?MM)?) starting at seg[i] on a
// non-alphanumeric boundary. Returns (tokenLen, ok).
func matchISOTimestampAt(seg string, i int) (int, bool) {
	rem := seg[i:]
	if len(rem) < 19 || rem[4] != '-' || rem[7] != '-' || (rem[10] != 'T' && rem[10] != 't' && rem[10] != ' ') || rem[13] != ':' || rem[16] != ':' {
		return 0, false
	}
	y, okY := parse4Digits(rem)
	m, okM := parse2Digits(rem[5:])
	d, okD := parse2Digits(rem[8:])
	hh, okH := parse2Digits(rem[11:])
	mm, okMin := parse2Digits(rem[14:])
	ss, okS := parse2Digits(rem[17:])
	if !okY || !isValidCalYear(y) || !okM || !isValidCalMonth(m) || !okD || !isValidCalDay(d) ||
		!okH || hh > 23 || !okMin || mm > 59 || !okS || ss > 60 {
		return 0, false
	}
	pos := 19
	if pos < len(rem) && rem[pos] == '.' {
		fracStart := pos + 1
		fracEnd := fracStart
		for fracEnd < len(rem) && fracEnd-fracStart < 9 && rem[fracEnd] >= '0' && rem[fracEnd] <= '9' {
			fracEnd++
		}
		if fracEnd == fracStart {
			return 0, false
		}
		pos = fracEnd
	}
	if pos < len(rem) {
		switch rem[pos] {
		case 'Z', 'z':
			pos++
		case '+', '-':
			if pos+5 < len(rem) && rem[pos+3] == ':' {
				zh, okZH := parse2Digits(rem[pos+1:])
				zm, okZM := parse2Digits(rem[pos+4:])
				if okZH && zh <= 23 && okZM && zm <= 59 {
					pos += 6
				}
			} else if pos+4 < len(rem) {
				zh, okZH := parse2Digits(rem[pos+1:])
				zm, okZM := parse2Digits(rem[pos+3:])
				if okZH && zh <= 23 && okZM && zm <= 59 {
					pos += 5
				}
			}
		}
	}
	if pos < len(rem) && !isCalendarBoundaryByte(rem[pos]) {
		return 0, false
	}
	return pos, true
}

// matchDatedTokenAt attempts to match an ISO-8601 timestamp, delimited or
// compact calendar date (YYYY-MM-DD, YYYY_MM_DD, YYYY.MM.DD, YYYYMMDD), or
// year-month (YYYY-MM, YYYY_MM, YYYY.MM, YYYYMM) starting at seg[i] on a
// non-alphanumeric boundary. Returns (tokenLen, placeholder, ok).
func matchDatedTokenAt(seg string, i int) (int, string, bool) {
	if i > 0 && !isCalendarBoundaryByte(seg[i-1]) {
		return 0, "", false
	}
	if n, ok := matchISOTimestampAt(seg, i); ok {
		return n, "\x00ts", true
	}
	rem := seg[i:]
	y, ok := parse4Digits(rem)
	if !ok || !isValidCalYear(y) {
		return 0, "", false
	}
	// Delimited YYYY<sep>MM<sep>DD or YYYY<sep>MM
	if len(rem) >= 7 && (rem[4] == '-' || rem[4] == '_' || rem[4] == '.') {
		sep := rem[4]
		m, okM := parse2Digits(rem[5:])
		if okM && isValidCalMonth(m) {
			if len(rem) >= 10 && rem[7] == sep {
				d, okD := parse2Digits(rem[8:])
				if okD && isValidCalDay(d) {
					if len(rem) == 10 || isCalendarBoundaryByte(rem[10]) {
						return 10, "\x00cal", true
					}
					// Do not fold only the YYYY-MM prefix of an unparsed
					// YYYY-MM-DD<suffix> token, which would leave the day and
					// suffix literal in idKey.
					return 0, "", false
				}
			}
			if len(rem) == 7 || isCalendarBoundaryByte(rem[7]) {
				return 7, "\x00ym", true
			}
		}
	}
	// Compact YYYYMMDD
	if len(rem) >= 8 {
		m, okM := parse2Digits(rem[4:])
		d, okD := parse2Digits(rem[6:])
		if okM && okD && isValidCalMonth(m) && isValidCalDay(d) &&
			(len(rem) == 8 || isCalendarBoundaryByte(rem[8])) {
			return 8, "\x00cal", true
		}
	}
	// Compact YYYYMM
	if len(rem) >= 6 {
		m, okM := parse2Digits(rem[4:])
		if okM && isValidCalMonth(m) && (len(rem) == 6 || isCalendarBoundaryByte(rem[6])) {
			return 6, "\x00ym", true
		}
	}
	return 0, "", false
}

// normalizeDatedPathSegment replaces delimited or compact calendar date/month
// tokens inside a URL path segment with stable placeholders ("\x00cal" or
// "\x00ym") while preserving all surrounding prefix/suffix literals. Returns ""
// when seg contains no calendar date or year-month token.
func normalizeDatedPathSegment(seg string) string {
	if len(seg) < 6 {
		return ""
	}
	var b strings.Builder
	matched := false
	for i := 0; i < len(seg); {
		if n, ph, ok := matchDatedTokenAt(seg, i); ok {
			if !matched {
				b.Grow(len(seg))
				b.WriteString(seg[:i])
				matched = true
			}
			b.WriteString(ph)
			i += n
			continue
		}
		if matched {
			b.WriteByte(seg[i])
		}
		i++
	}
	if !matched {
		return ""
	}
	return b.String()
}

// matchHTTPDatedPathSegment delegates calendar-dated HTTP path segments
// (such as /v1/events/2026-12-24, /logs_2026_12_24/doc,
// /indices/events-2026.12.24/_doc, /reports/events_2026_12/write) to the
// shared dynamicval.MatchTableNameVerdict classifier so daily/monthly path
// rollovers and wrong-day refusals follow one shared rule across all parsers.
func matchHTTPDatedPathSegment(recSeg, liveSeg string, opts dynamicval.Options) (dynamicval.Verdict, bool) {
	if recSeg == liveSeg {
		return dynamicval.VerdictAppMinted, false
	}
	normRec := normalizeDatedPathSegment(recSeg)
	if normRec == "" || normRec != normalizeDatedPathSegment(liveSeg) {
		return dynamicval.VerdictDifferent, false
	}
	tableOpts := opts
	tableOpts.SQLName = false
	v, reason := dynamicval.MatchTableNameVerdict(recSeg, liveSeg, tableOpts)
	switch {
	case v == dynamicval.VerdictAppMinted && reason == "rounded_time_bucket":
		return dynamicval.VerdictAppMinted, true
	case v == dynamicval.VerdictUnclear && reason == "rounded_time_bucket":
		return dynamicval.VerdictUnclear, true
	case v == dynamicval.VerdictDifferent && reason == "static_calendar_stamp":
		return dynamicval.VerdictDifferent, true
	default:
		return dynamicval.VerdictDifferent, false
	}
}
