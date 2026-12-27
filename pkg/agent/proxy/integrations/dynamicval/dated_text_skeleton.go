package dynamicval

import "strings"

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
func consumeDatedAttachedTime(s string, j int) int {
	if j >= len(s) {
		return j
	}
	sep := s[j]
	if sep != 'T' && sep != 't' && sep != ' ' && sep != '-' && sep != '_' && sep != ':' {
		return j
	}
	k := j + 1
	if hh, okH := parseDatedDigits2(s, k); okH && hh <= 23 && k+2 < len(s) {
		tsep := s[k+2]
		if tsep == ':' || tsep == '-' || tsep == '_' {
			if mm, okM := parseDatedDigits2(s, k+3); okM && mm <= 59 {
				end := k + 5
				hasSec := false
				if end < len(s) && s[end] == tsep {
					if ss, okS := parseDatedDigits2(s, end+1); okS && ss <= 59 {
						end += 3
						hasSec = true
					}
				}
				if (hasSec || tsep == ':' || sep == 'T' || sep == 't' || sep == ' ') &&
					(end == len(s) || !isDatedASCIIDigit(s[end])) {
					if end < len(s) && s[end] == '.' {
						fEnd := end + 1
						for fEnd < len(s) && isDatedASCIIDigit(s[fEnd]) {
							fEnd++
						}
						if fEnd > end+1 {
							end = fEnd
						}
					}
					return consumeDatedOptionalTZ(s, end)
				}
			}
		}
	}
	// Compact 6-digit HHMMSS (e.g. "-100021" or "T100021Z").
	if hh, okH := parseDatedDigits2(s, k); okH {
		if mm, okM := parseDatedDigits2(s, k+2); okM {
			if ss, okS := parseDatedDigits2(s, k+4); okS && isDatedClockTime(hh, mm, ss) {
				end := k + 6
				if end == len(s) || !isDatedASCIIDigit(s[end]) {
					return consumeDatedOptionalTZ(s, end)
				}
			}
		}
	}
	return j
}

func isUnixEpochDigits(s string, i, end int) bool {
	dlen := end - i
	if dlen != 10 && dlen != 13 {
		return false
	}
	// Limit to modern Unix epochs (2017..2039: 1_500_000_000..2_199_999_999s
	// and corresponding millisecond values) so arbitrary 10-digit IDs such as
	// "1000000001" or "1234567890" are preserved verbatim.
	return (s[i] == '1' && s[i+1] >= '5') || (s[i] == '2' && s[i+1] <= '1')
}

// matchDatedTokenSpan reports whether s[i:] starts with a parsed calendar date
// (YYYY-MM-DD / YYYY/MM/DD / YYYY.MM.DD / YYYY_MM_DD / YYYYMMDD with any
// directly attached time and timezone), a standalone HH:MM:SS clock time, or
// a standalone 10- or 13-digit Unix epoch timestamp, returning the end index.
func matchDatedTokenSpan(s string, i int) (int, bool) {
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
						return consumeDatedAttachedTime(s, end), true
					}
				}
			}
		}
	}
	// 2. Compact 8-digit calendar date YYYYMMDD + optional attached time.
	if y, okY := parseDatedDigits4(s, i); okY && i+8 <= len(s) {
		if m, okM := parseDatedDigits2(s, i+4); okM {
			if d, okD := parseDatedDigits2(s, i+6); okD && isDatedCalendarDate(y, m, d) {
				end := i + 8
				if end == len(s) || !isDatedASCIIDigit(s[end]) {
					return consumeDatedAttachedTime(s, end), true
				}
			}
		}
	}
	// 3. Standalone 10- or 13-digit Unix epoch timestamp.
	if s[i] == '1' || s[i] == '2' {
		end := i
		for end < len(s) && isDatedASCIIDigit(s[end]) {
			end++
		}
		if isUnixEpochDigits(s, i, end) {
			return end, true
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
// It returns the canonical non-date skeleton (with a NUL marker at each removed
// date/time position) and whether at least one date/time token was removed.
//
// Examples:
//   - "snapshot-2026-12-27T10-00-21Z" and "snapshot-2026-12-28T14-30-41Z" -> same skeleton ("snapshot\x00", true)
//   - "backup-us-east-1-2026-12-27" vs "backup-us-east-2-2026-12-28"       -> distinct ("backup-us-east-1\x00" vs "backup-us-east-2\x00")
//   - "shard-01-2026-12-27" vs "shard-02-2026-12-28"                       -> distinct ("shard-01\x00" vs "shard-02\x00")
//   - "job-v1-2026-12-27" vs "job-v2-2026-12-28"                           -> distinct ("job-v1\x00" vs "job-v2\x00")
//   - "etl-20261227-x7f3a" vs "etl-20261228-q9k2x"                         -> distinct ("etl\x00x7f3a" vs "etl\x00q9k2x")
func DatedTextStaticSkeleton(s string) (string, bool) {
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
			if next, ok := matchDatedTokenSpan(s, i); ok {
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

// SameDatedTextNonDateParts reports whether a and b both contain at least one
// parsed date/time/timestamp token and are identical in all non-date text and
// non-date digits once only the date/time tokens themselves are removed.
func SameDatedTextNonDateParts(a, b string) bool {
	sa, okA := DatedTextStaticSkeleton(a)
	if !okA {
		return false
	}
	sb, okB := DatedTextStaticSkeleton(b)
	if !okB {
		return false
	}
	return sa == sb
}
