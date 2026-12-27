package dynamicval

import (
	"strconv"
	"strings"
	"time"
)

const datedBareNumberMaxDelta = 48 * time.Hour

func isDatedASCIIDigit(b byte) bool { return b >= '0' && b <= '9' }

func parseDatedDigits2(s string, i int) (int, bool) {
	if i+2 > len(s) || !isDatedASCIIDigit(s[i]) || !isDatedASCIIDigit(s[i+1]) {
		return 0, false
	}
	return int(s[i]-'0')*10 + int(s[i+1]-'0'), true
}

func parseDatedDigits4(s string, i int) (int, bool) {
	if i+4 > len(s) ||
		!isDatedASCIIDigit(s[i]) || !isDatedASCIIDigit(s[i+1]) ||
		!isDatedASCIIDigit(s[i+2]) || !isDatedASCIIDigit(s[i+3]) {
		return 0, false
	}
	return int(s[i]-'0')*1000 + int(s[i+1]-'0')*100 + int(s[i+2]-'0')*10 + int(s[i+3]-'0'), true
}

func isDatedCalendarDate(y, m, d int) bool {
	return y >= 1900 && y <= 2199 && m >= 1 && m <= 12 && d >= 1 && d <= 31
}

func isDatedClockTime(hh, mm, ss int) bool {
	return hh >= 0 && hh <= 23 && mm >= 0 && mm <= 59 && ss >= 0 && ss <= 59
}

func isDatedASCIIAlpha(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

// withinDatedRef48h reports whether t lies within 48 hours of ref using
// overflow-safe time bounds (never subtracting durations across centuries).
// A zero ref always returns false so bare numbers are never cut without a
// reference clock.
func withinDatedRef48h(t, ref time.Time) bool {
	if ref.IsZero() {
		return false
	}
	return !t.Before(ref.Add(-datedBareNumberMaxDelta)) && !t.After(ref.Add(datedBareNumberMaxDelta))
}

// consumeDatedOptionalTZ advances past an attached timezone suffix ("Z",
// "+HH:MM", "-HHMM", "UTC", or "GMT") immediately after a time token.
func consumeDatedOptionalTZ(s string, j int) int {
	if j >= len(s) {
		return j
	}
	if (s[j] == 'Z' || s[j] == 'z') &&
		(j+1 == len(s) || (!isDatedASCIIDigit(s[j+1]) && !isDatedASCIIAlpha(s[j+1]))) {
		return j + 1
	}
	if s[j] == '+' || s[j] == '-' {
		if hh, ok := parseDatedDigits2(s, j+1); ok && hh <= 23 {
			k := j + 3
			if k < len(s) && (s[k] == ':' || s[k] == '-') {
				k++
			}
			if mm, okM := parseDatedDigits2(s, k); okM && mm <= 59 {
				if k+2 == len(s) || !isDatedASCIIDigit(s[k+2]) {
					return k + 2
				}
			}
		}
	}
	if j+3 <= len(s) && (strings.EqualFold(s[j:j+3], "UTC") || strings.EqualFold(s[j:j+3], "GMT")) {
		if j+3 == len(s) || !isDatedASCIIAlpha(s[j+3]) {
			return j + 3
		}
	}
	return j
}

// consumeDatedAttachedTime advances past a clock time directly attached to a
// calendar date (e.g. "T10-00-01Z", "T10:00:01.123+05:30", " 10:00:01",
// "-100021"). When attached via '-' or '_', it requires either colon time
// (HH:MM[:SS]) or all three parts (HH-MM-SS / HH_MM_SS) so a two-number suffix
// like "-01-02" is never treated as a clock time.
func consumeDatedAttachedTime(s string, j int) (end int, hh, mm, ss int, hasTime bool) {
	if j >= len(s) {
		return j, 0, 0, 0, false
	}
	sep := s[j]
	if sep != 'T' && sep != 't' && sep != ' ' && sep != '-' && sep != '_' && sep != ':' {
		return j, 0, 0, 0, false
	}
	k := j + 1
	if h, okH := parseDatedDigits2(s, k); okH && h <= 23 && k+2 < len(s) {
		tsep := s[k+2]
		if tsep == ':' || tsep == '-' || tsep == '_' {
			if m, okM := parseDatedDigits2(s, k+3); okM && m <= 59 {
				e := k + 5
				sec := 0
				hasSec := false
				if e < len(s) && s[e] == tsep {
					if sc, okS := parseDatedDigits2(s, e+1); okS && sc <= 59 {
						e += 3
						sec = sc
						hasSec = true
					}
				}
				if (hasSec || tsep == ':' || sep == 'T' || sep == 't' || sep == ' ') &&
					(e == len(s) || !isDatedASCIIDigit(s[e])) {
					if e < len(s) && s[e] == '.' {
						fEnd := e + 1
						for fEnd < len(s) && isDatedASCIIDigit(s[fEnd]) {
							fEnd++
						}
						if fEnd > e+1 {
							e = fEnd
						}
					}
					return consumeDatedOptionalTZ(s, e), h, m, sec, true
				}
			}
		}
	}
	// Compact 6-digit HHMMSS (e.g. "-100021" or "T100021Z").
	if h, okH := parseDatedDigits2(s, k); okH {
		if m, okM := parseDatedDigits2(s, k+2); okM {
			if sc, okS := parseDatedDigits2(s, k+4); okS && isDatedClockTime(h, m, sc) {
				e := k + 6
				if e == len(s) || !isDatedASCIIDigit(s[e]) {
					return consumeDatedOptionalTZ(s, e), h, m, sc, true
				}
			}
		}
	}
	return j, 0, 0, 0, false
}

// matchDatedTokenSpan reports whether s[i:] starts with a parsed date/time
// token, returning its end index:
//   - Separated calendar dates (YYYY-MM-DD / YYYY/MM/DD / YYYY.MM.DD /
//     YYYY_MM_DD + optional attached time and timezone) and standalone
//     HH:MM:SS clock times are always matched.
//   - Bare numeric tokens (compact 8-digit YYYYMMDD, 10-digit Unix seconds,
//     and 13-digit Unix milliseconds) are matched ONLY when ref is non-zero
//     and the parsed date/instant lies within 48 hours of ref.
func matchDatedTokenSpan(s string, i int, ref time.Time) (int, bool) {
	if i > 0 && isDatedASCIIDigit(s[i-1]) {
		return i, false
	}
	// 1. Separated calendar date YYYY<sep>MM<sep>DD + optional attached time.
	if y, okY := parseDatedDigits4(s, i); okY && i+10 <= len(s) {
		sep := s[i+4]
		if (sep == '-' || sep == '/' || sep == '.' || sep == '_') && s[i+7] == sep {
			if m, okM := parseDatedDigits2(s, i+5); okM {
				if d, okD := parseDatedDigits2(s, i+8); okD && isDatedCalendarDate(y, m, d) {
					end := i + 10
					if end == len(s) || !isDatedASCIIDigit(s[end]) {
						tEnd, _, _, _, _ := consumeDatedAttachedTime(s, end)
						return tEnd, true
					}
				}
			}
		}
	}
	// 2. Compact 8-digit calendar date YYYYMMDD + optional attached time:
	// bare number, so cut ONLY when within 48h of ref.
	if !ref.IsZero() {
		if y, okY := parseDatedDigits4(s, i); okY && i+8 <= len(s) {
			if m, okM := parseDatedDigits2(s, i+4); okM {
				if d, okD := parseDatedDigits2(s, i+6); okD && isDatedCalendarDate(y, m, d) {
					end := i + 8
					if end == len(s) || !isDatedASCIIDigit(s[end]) {
						tEnd, hh, mm, ss, hasTime := consumeDatedAttachedTime(s, end)
						var tokTime time.Time
						if hasTime {
							tokTime = time.Date(y, time.Month(m), d, hh, mm, ss, 0, time.UTC)
						} else {
							tokTime = time.Date(y, time.Month(m), d, 12, 0, 0, 0, time.UTC)
						}
						if withinDatedRef48h(tokTime, ref) {
							return tEnd, true
						}
					}
				}
			}
		}
	}
	// 3. Bare 10-digit Unix seconds or 13-digit Unix milliseconds: cut ONLY
	// when within 48h of ref.
	if !ref.IsZero() {
		end := i
		for end < len(s) && isDatedASCIIDigit(s[end]) {
			end++
		}
		switch end - i {
		case 10:
			if sec, err := strconv.ParseInt(s[i:end], 10, 64); err == nil {
				if withinDatedRef48h(time.Unix(sec, 0).UTC(), ref) {
					return end, true
				}
			}
		case 13:
			if ms, err := strconv.ParseInt(s[i:end], 10, 64); err == nil {
				if withinDatedRef48h(time.UnixMilli(ms).UTC(), ref) {
					return end, true
				}
			}
		}
	}
	// 4. Standalone HH:MM:SS clock time + optional fractional seconds + TZ.
	if hh, okH := parseDatedDigits2(s, i); okH && i+8 <= len(s) && s[i+2] == ':' && s[i+5] == ':' {
		if mm, okM := parseDatedDigits2(s, i+3); okM {
			if ss, okS := parseDatedDigits2(s, i+6); okS && isDatedClockTime(hh, mm, ss) {
				end := i + 8
				if end == len(s) || !isDatedASCIIDigit(s[end]) {
					if end < len(s) && s[end] == '.' {
						fEnd := end + 1
						for fEnd < len(s) && isDatedASCIIDigit(s[fEnd]) {
							fEnd++
						}
						if fEnd > end+1 {
							end = fEnd
						}
					}
					return consumeDatedOptionalTZ(s, end), true
				}
			}
		}
	}
	return i, false
}

func isDatedSkeletonSep(b byte) bool {
	return b == '-' || b == '_' || b == '/' || b == '.' || b == ':' || b == ' ' || b == '\t'
}

// DatedTextStaticSkeleton strips ONLY parsed date, time, and timestamp tokens
// from s while keeping every other character and every non-date digit verbatim.
// Bare numeric tokens (compact 8-digit YYYYMMDD, 10-digit Unix seconds, and
// 13-digit Unix milliseconds) are cut ONLY when ref is non-zero and the token
// lies within 48 hours of ref; otherwise they stay in the skeleton and are
// compared as ordinary numbers. Dates with separators (YYYY-MM-DD, HH:MM:SS,
// whole YYYY-MM, extra date forms) are always cut.
func DatedTextStaticSkeleton(s string, ref time.Time) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false
	}
	// Whole-string YYYY-MM year-month token (e.g. "2026-12").
	if len(s) == 7 && (s[4] == '-' || s[4] == '/' || s[4] == '_') {
		if y, okY := parseDatedDigits4(s, 0); okY && y >= 1900 && y <= 2199 {
			if m, okM := parseDatedDigits2(s, 5); okM && m >= 1 && m <= 12 {
				return "\x00", true
			}
		}
	}
	// Whole-string extra date forms (e.g. "Dec 26, 2026", "year=2026/month=12/day=26").
	if _, ok := parseExtraDateForm(s); ok {
		return "\x00", true
	}

	var stack [64]byte
	out := stack[:0]
	found := false
	for i := 0; i < len(s); {
		if isDatedASCIIDigit(s[i]) {
			if next, ok := matchDatedTokenSpan(s, i, ref); ok {
				found = true
				for len(out) > 0 && isDatedSkeletonSep(out[len(out)-1]) {
					out = out[:len(out)-1]
				}
				i = next
				for i < len(s) && isDatedSkeletonSep(s[i]) {
					i++
				}
				out = append(out, 0)
				continue
			}
		}
		out = append(out, s[i])
		i++
	}
	if !found {
		return s, false
	}
	for len(out) > 0 && isDatedSkeletonSep(out[len(out)-1]) {
		out = out[:len(out)-1]
	}
	return string(out), true
}

// SameDatedTextNonDateParts reports whether a (evaluated against refA, e.g.
// recording time) and b (evaluated against refB, e.g. live call time) both
// contain at least one parsed date/time/timestamp token and are identical in
// all non-date text and non-date digits once only the date/time tokens
// themselves are removed.
func SameDatedTextNonDateParts(a string, refA time.Time, b string, refB time.Time) bool {
	sa, okA := DatedTextStaticSkeleton(a, refA)
	if !okA {
		return false
	}
	sb, okB := DatedTextStaticSkeleton(b, refB)
	if !okB {
		return false
	}
	return sa == sb
}
