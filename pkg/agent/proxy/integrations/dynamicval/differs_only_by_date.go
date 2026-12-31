package dynamicval

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

func isRealCalendarDate(y, m, d int) bool {
	if !isDatedCalendarDate(y, m, d) {
		return false
	}
	t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	return t.Year() == y && int(t.Month()) == m && t.Day() == d
}

// extractExactDateTimeTail returns any fractional-seconds and timezone suffix
// inside s[timeStart:timeEnd] so canonical date+time keys distinguish
// millisecond/timezone differences while ignoring delimiter-only changes
// (such as "2026-12-30 10:00:01" vs "2026-12-30T10:00:01").
func extractExactDateTimeTail(s string, timeStart, timeEnd int) string {
	if timeEnd <= timeStart {
		return ""
	}
	sub := s[timeStart:timeEnd]
	if dot := strings.IndexByte(sub, '.'); dot >= 0 {
		return sub[dot:]
	}
	n := len(sub)
	if n >= 1 && (sub[n-1] == 'Z' || sub[n-1] == 'z') {
		return sub[n-1:]
	}
	if n >= 3 && (strings.EqualFold(sub[n-3:], "UTC") || strings.EqualFold(sub[n-3:], "GMT")) {
		return sub[n-3:]
	}
	if n >= 6 && (sub[n-6] == '+' || sub[n-6] == '-') && (sub[n-3] == ':' || sub[n-3] == '-') &&
		isAllDatedASCIIDigits(sub[n-5:n-3]) && isAllDatedASCIIDigits(sub[n-2:]) {
		// Distinguish "+05:30" / "-05:30" / "+05-30" TZ from hyphenated time "10-00-01" (n == 8).
		if sub[n-6] == '+' || sub[n-3] == ':' || n > 8 {
			return sub[n-6:]
		}
	}
	if n >= 5 && (sub[n-5] == '+' || sub[n-5] == '-') && isAllDatedASCIIDigits(sub[n-4:]) {
		return sub[n-5:]
	}
	return ""
}

// matchExactDateTokenSpan matches a single valid calendar date (with optional
// valid attached clock time), near-clock compact YYYYMMDD / Unix epoch, or
// standalone HH:MM:SS clock time starting at s[i:], returning its end index
// and canonical token key. Non-time trailing digits (such as a 5-digit running
// number "-00017") are never consumed.
func matchExactDateTokenSpan(s string, i int, ref time.Time) (int, string, bool) {
	if i > 0 && isDatedASCIIDigit(s[i-1]) {
		return i, "", false
	}
	// 1. Separated calendar date YYYY<sep>MM<sep>DD + optional valid attached time.
	if y, okY := parseDatedDigits4(s, i); okY && i+10 <= len(s) {
		sep := s[i+4]
		if (sep == '-' || sep == '/' || sep == '.' || sep == '_') && s[i+7] == sep {
			if m, okM := parseDatedDigits2(s, i+5); okM {
				if d, okD := parseDatedDigits2(s, i+8); okD && isRealCalendarDate(y, m, d) {
					end := i + 10
					if end == len(s) || !isDatedASCIIDigit(s[end]) {
						tEnd, hh, mm, ss, hasTime := consumeDatedAttachedTime(s, end)
						if hasTime {
							tail := extractExactDateTimeTail(s, end+1, tEnd)
							return tEnd, fmt.Sprintf("%04d-%02d-%02dT%02d:%02d:%02d%s", y, m, d, hh, mm, ss, tail), true
						}
						return end, fmt.Sprintf("%04d-%02d-%02d", y, m, d), true
					}
				}
			}
		}
	}
	// 2. Compact 8-digit calendar date YYYYMMDD (+ optional separated time) or
	// compact 14-digit date-time YYYYMMDDHHMMSS: bare number, so cut ONLY when
	// ref is non-zero and within 48h of ref.
	if !ref.IsZero() {
		if y, okY := parseDatedDigits4(s, i); okY && i+8 <= len(s) {
			if m, okM := parseDatedDigits2(s, i+4); okM {
				if d, okD := parseDatedDigits2(s, i+6); okD && isRealCalendarDate(y, m, d) {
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
							if hasTime {
								tail := extractExactDateTimeTail(s, end+1, tEnd)
								return tEnd, fmt.Sprintf("%04d-%02d-%02dT%02d:%02d:%02d%s", y, m, d, hh, mm, ss, tail), true
							}
							return end, fmt.Sprintf("%04d-%02d-%02d", y, m, d), true
						}
					} else if i+14 <= len(s) && (i+14 == len(s) || !isDatedASCIIDigit(s[i+14])) {
						if hh, okH := parseDatedDigits2(s, i+8); okH {
							if mm, okMin := parseDatedDigits2(s, i+10); okMin {
								if ss, okS := parseDatedDigits2(s, i+12); okS && isDatedClockTime(hh, mm, ss) {
									tokTime := time.Date(y, time.Month(m), d, hh, mm, ss, 0, time.UTC)
									if withinDatedRef48h(tokTime, ref) {
										return i + 14, fmt.Sprintf("%04d-%02d-%02dT%02d:%02d:%02d", y, m, d, hh, mm, ss), true
									}
								}
							}
						}
					}
				}
			}
		}
	}
	// 3. Bare 10-digit Unix seconds (with optional fractional seconds) or
	// 13-digit Unix milliseconds: cut ONLY when within 48h of ref.
	if !ref.IsZero() {
		end := i
		for end < len(s) && isDatedASCIIDigit(s[end]) {
			end++
		}
		switch end - i {
		case 10:
			if sec, err := strconv.ParseInt(s[i:end], 10, 64); err == nil {
				if withinDatedRef48h(time.Unix(sec, 0).UTC(), ref) {
					fullEnd := end
					if fullEnd < len(s) && s[fullEnd] == '.' {
						fEnd := fullEnd + 1
						for fEnd < len(s) && isDatedASCIIDigit(s[fEnd]) {
							fEnd++
						}
						if fEnd > fullEnd+1 {
							fullEnd = fEnd
						}
					}
					return fullEnd, s[i:fullEnd], true
				}
			}
		case 13:
			if ms, err := strconv.ParseInt(s[i:end], 10, 64); err == nil {
				if withinDatedRef48h(time.UnixMilli(ms).UTC(), ref) {
					return end, s[i:end], true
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
					fullEnd := consumeDatedOptionalTZ(s, end)
					return fullEnd, s[i:fullEnd], true
				}
			}
		}
	}
	return i, "", false
}

// stripExactDateTokens replaces ONLY parsed date or date+valid-time spans in s
// with a single NUL placeholder while keeping every non-date character,
// delimiter, and non-date digit verbatim. It also returns the canonicalized
// extracted date/time tokens so callers can verify at least one date/time
// token actually changed.
func stripExactDateTokens(s string, ref time.Time) (string, []string, bool) {
	if s == "" || strings.IndexByte(s, 0) >= 0 {
		return "", nil, false
	}
	// Whole-string YYYY-MM year-month token (e.g. "2026-12").
	if len(s) == 7 && (s[4] == '-' || s[4] == '/' || s[4] == '_') {
		if y, okY := parseDatedDigits4(s, 0); okY && y >= 1900 && y <= 2199 {
			if m, okM := parseDatedDigits2(s, 5); okM && m >= 1 && m <= 12 {
				return "\x00", []string{fmt.Sprintf("%04d-%02d", y, m)}, true
			}
		}
	}
	// Whole-string extra date forms (e.g. "Dec 26, 2026", "year=2026/month=12/day=26").
	if f, ok := parseExtraDateForm(s); ok {
		return "\x00", []string{fmt.Sprintf("%d:%s", f.kind, f.t.UTC().Format(time.RFC3339))}, true
	}

	var stack [64]byte
	out := stack[:0]
	var tokBuf [4]string
	tokens := tokBuf[:0]
	found := false
	for i := 0; i < len(s); {
		if isDatedASCIIDigit(s[i]) {
			if next, tok, ok := matchExactDateTokenSpan(s, i, ref); ok {
				found = true
				tokens = append(tokens, tok)
				out = append(out, 0)
				i = next
				continue
			}
		}
		out = append(out, s[i])
		i++
	}
	if !found {
		return s, nil, false
	}
	return string(out), tokens, true
}

// DiffersOnlyByDate reports whether recVal (evaluated against opts.RecordedAt)
// and liveVal (evaluated against opts.Now) differ solely in a parsed date or
// date+valid-time token while keeping every non-date character, separator, and
// non-date digit identical.
//
// Equal strings and two differing values that carry the same date never differ
// "by date" and return false. Non-time trailing numbers (such as 5-digit
// running numbers in "cust-20261230-00017" vs "cust-20261230-00018" or order
// suffixes in "ORD-20261220-4821" vs "ORD-20261230-7302") remain part of the
// non-date rest, so DiffersOnlyByDate returns false and leaves them to the
// caller's ordinary unclear / Rule 5 decision.
func DiffersOnlyByDate(recVal, liveVal string, opts Options) bool {
	if opts.MockReplay || recVal == "" || liveVal == "" || recVal == liveVal {
		return false
	}
	if len(recVal) > maxVerdictScanLen || len(liveVal) > maxVerdictScanLen {
		return false
	}
	recRest, recTokens, okR := stripExactDateTokens(recVal, opts.RecordedAt)
	liveRest, liveTokens, okL := stripExactDateTokens(liveVal, opts.Now)
	if okR && okL {
		if recRest != liveRest {
			return false
		}
		return !slices.Equal(recTokens, liveTokens)
	}
	return MatchTimestamp(recVal, liveVal, opts)
}

// HasExactDateToken reports whether val contains a date or clock token
// recognized by DiffersOnlyByDate relative to ref.
func HasExactDateToken(val string, ref time.Time) bool {
	if val == "" || len(val) > maxVerdictScanLen {
		return false
	}
	_, _, ok := stripExactDateTokens(val, ref)
	return ok
}
