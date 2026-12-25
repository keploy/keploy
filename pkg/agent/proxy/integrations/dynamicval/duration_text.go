package dynamicval

import (
	"slices"
	"strings"
)

const (
	maxDurationTextLen   = 4096
	maxDurationTextSpans = 8
	maxDurationNumLen    = 16
)

type durationTextClass uint8

const (
	durationTextNone durationTextClass = iota
	durationTextMeasured
	durationTextSetting
)

// classifyDurationTextDiff reports whether two distinct texts (len <= 4096)
// are byte-identical outside 1..8 non-negative numeric duration spans carrying
// a time unit (ms, us, ns, µs, μs, s). If the field name or the word preceding
// a differing duration span denotes a configuration/limit/policy setting, it
// returns durationTextSetting so the difference is refused rather than treated
// as a measured runtime value.
func classifyDurationTextDiff(fieldName, rec, live string) durationTextClass {
	if rec == live || len(rec) == 0 || len(live) == 0 ||
		len(rec) > maxDurationTextLen || len(live) > maxDurationTextLen {
		return durationTextNone
	}
	fieldIsSetting := isDurationSettingFieldName(fieldName)
	sawSetting := fieldIsSetting

	r, l := 0, 0
	spans := 0
	for {
		matchStartR := r
		for r < len(rec) && l < len(live) && rec[r] == live[l] {
			r++
			l++
		}
		if r == len(rec) && l == len(live) {
			if spans == 0 {
				return durationTextNone
			}
			if sawSetting {
				return durationTextSetting
			}
			return durationTextMeasured
		}
		spans++
		if spans > maxDurationTextSpans {
			return durationTextNone
		}

		// Back up within the current matched slice to the start of the numeric
		// duration token. If the mismatch is right after a space preceded by a
		// digit (e.g. "done in 10 ms" vs "done in 10 s"), step back across that
		// single space first.
		startR, startL := r, l
		if startR > matchStartR && rec[startR-1] == ' ' &&
			startR-2 >= matchStartR && isASCIIDigitByte(rec[startR-2]) {
			startR--
			startL--
		}
		for startR > matchStartR && (isASCIIDigitByte(rec[startR-1]) || rec[startR-1] == '.') {
			startR--
			startL--
		}

		if hasDisallowedDurationPrefixByte(rec, startR) || hasDisallowedDurationPrefixByte(live, startL) {
			return durationTextNone
		}

		rSpanLen, okR := parseDurationSpanPrefix(rec[startR:])
		lSpanLen, okL := parseDurationSpanPrefix(live[startL:])
		if !okR || !okL {
			return durationTextNone
		}
		if !sawSetting && (hasDurationSettingPrefix(rec, startR) || hasDurationSettingPrefix(live, startL)) {
			sawSetting = true
		}
		r = startR + rSpanLen
		l = startL + lSpanLen
	}
}

func hasDisallowedDurationPrefixByte(s string, pos int) bool {
	if pos <= 0 {
		return false
	}
	b := s[pos-1]
	if isASCIIAlnumByte(b) || b == '_' || b == '-' || b == '.' || b == '$' || b == '#' || b == '@' {
		return true
	}
	prefix := s[:pos]
	return strings.HasSuffix(prefix, "\u20ac") ||
		strings.HasSuffix(prefix, "\u00a3") ||
		strings.HasSuffix(prefix, "\u00a5") ||
		strings.HasSuffix(prefix, "\u20b9")
}

// parseDurationSpanPrefix parses a non-negative integer or decimal number
// (requiring at least one integer digit and digits after any decimal point),
// an optional single space, and one of the allowed duration units
// (ms, us, ns, µs, μs, s) followed by end-of-string or a non-alphanumeric
// (and non-underscore) boundary.
func parseDurationSpanPrefix(s string) (int, bool) {
	i := 0
	intDigits := 0
	for i < len(s) && isASCIIDigitByte(s[i]) {
		intDigits++
		i++
		if i > maxDurationNumLen {
			return 0, false
		}
	}
	if intDigits == 0 {
		return 0, false
	}
	if i < len(s) && s[i] == '.' {
		i++
		fracDigits := 0
		for i < len(s) && isASCIIDigitByte(s[i]) {
			fracDigits++
			i++
			if i > maxDurationNumLen {
				return 0, false
			}
		}
		if fracDigits == 0 {
			return 0, false
		}
	}
	if i < len(s) && s[i] == ' ' {
		i++
	}
	rest := s[i:]
	for _, u := range [...]string{"ms", "us", "ns", "\u00b5s", "\u03bcs", "s"} {
		if strings.HasPrefix(rest, u) {
			after := i + len(u)
			if after == len(s) || (!isASCIIAlnumByte(s[after]) && s[after] != '_') {
				return after, true
			}
		}
	}
	return 0, false
}

func isDurationUnitToken(u string) bool {
	switch u {
	case "ms", "us", "ns", "\u00b5s", "\u03bcs", "s":
		return true
	}
	return false
}

func isDurationSettingWord(w string) bool {
	switch w {
	case "limit", "timeout", "ttl", "delay", "interval", "backoff",
		"threshold", "deadline", "sla", "window", "budget", "quota",
		"debounce", "throttle", "retry", "retries", "wait", "sleep",
		"expire", "expires", "expiry", "expiration", "retention",
		"keepalive", "cooldown", "poll", "heartbeat", "lease", "grace",
		"setting", "settings", "config", "configuration", "policy",
		"max", "min", "target", "allowed", "default", "cap", "maxage":
		return true
	}
	return false
}

func isDurationSettingWords(words []string) bool {
	for i, w := range words {
		if isDurationSettingWord(w) {
			return true
		}
		if w == "keep" && i+1 < len(words) && words[i+1] == "alive" {
			return true
		}
		if w == "time" && i+1 < len(words) && words[i+1] == "out" {
			return true
		}
		if w == "back" && i+1 < len(words) && words[i+1] == "off" {
			return true
		}
	}
	return false
}

func isDurationSettingFieldName(fieldName string) bool {
	leaf := leafFieldName(fieldName)
	if leaf == "" {
		return false
	}
	if idx := strings.LastIndexByte(leaf, ':'); idx >= 0 && idx+1 < len(leaf) {
		leaf = leaf[idx+1:]
	}
	return isDurationSettingWords(splitIdentifierWords(leaf))
}

func isDurationSettingConnector(w string) bool {
	switch w {
	case "in", "of", "is", "to", "at", "for", "after", "by", "as", "within", "every", "per":
		return true
	}
	return false
}

func readPrevIdentToken(s string, pos int) (tok string, nextPos int) {
	i := pos
	for i > 0 {
		switch s[i-1] {
		case ' ', '\t', '\r', '\n', ':', '=', '"', '\'', '(', '[', '{':
			i--
		default:
			goto scanWord
		}
	}
scanWord:
	end := i
	for i > 0 && (isASCIIAlnumByte(s[i-1]) || s[i-1] == '_' || s[i-1] == '-') {
		i--
	}
	return s[i:end], i
}

// hasDurationSettingPrefix reports whether the word immediately preceding a
// differing duration span (allowing one short connector preposition such as
// "expires in 10 s" or "retry after 10 ms") is a setting/limit word.
func hasDurationSettingPrefix(s string, pos int) bool {
	tok, nextPos := readPrevIdentToken(s, pos)
	if tok == "" {
		return false
	}
	words := splitIdentifierWords(tok)
	if isDurationSettingWords(words) {
		return true
	}
	if len(words) == 1 && isDurationSettingConnector(words[0]) {
		prevTok, _ := readPrevIdentToken(s, nextPos)
		if prevTok != "" && isDurationSettingWords(splitIdentifierWords(prevTok)) {
			return true
		}
	}
	return false
}

// isQuantityWithSameUnitWordPair reports whether rec and live are both
// non-negative numbers paired with the same non-duration unit word
// (e.g. "5 items" -> "7 items", "10 USD" -> "12 USD", "3 retries" ->
// "5 retries", "100 px" -> "200 px", "20 kg" -> "25 kg").
func isQuantityWithSameUnitWordPair(rec, live string) bool {
	rNum, rUnit, okR := splitPlainNumberAndUnit(rec)
	if !okR {
		return false
	}
	lNum, lUnit, okL := splitPlainNumberAndUnit(live)
	if !okL {
		return false
	}
	return rNum != lNum && rUnit == lUnit
}

func splitPlainNumberAndUnit(s string) (num, unit string, ok bool) {
	if len(s) < 3 || len(s) > 48 {
		return "", "", false
	}
	i := 0
	intDigits := 0
	for i < len(s) && isASCIIDigitByte(s[i]) {
		intDigits++
		i++
		if i > maxDurationNumLen {
			return "", "", false
		}
	}
	if intDigits == 0 {
		return "", "", false
	}
	if i < len(s) && s[i] == '.' {
		i++
		fracDigits := 0
		for i < len(s) && isASCIIDigitByte(s[i]) {
			fracDigits++
			i++
			if i > maxDurationNumLen {
				return "", "", false
			}
		}
		if fracDigits == 0 {
			return "", "", false
		}
	}
	num = s[:i]
	hasSpace := false
	if i < len(s) && s[i] == ' ' {
		hasSpace = true
		i++
	}
	unit = s[i:]
	if len(unit) < 2 || !isAllASCIIAlpha(unit) || isDurationUnitToken(unit) {
		return "", "", false
	}
	if hasSpace {
		if isCalendarMonthOrWeekdayWord(unit) {
			return "", "", false
		}
		return num, unit, true
	}
	if isKnownNonDurationSuffixUnit(strings.ToLower(unit)) {
		return num, unit, true
	}
	return "", "", false
}

func isCalendarMonthOrWeekdayWord(w string) bool {
	switch strings.ToLower(w) {
	case "jan", "january", "feb", "february", "mar", "march",
		"apr", "april", "may", "jun", "june", "jul", "july",
		"aug", "august", "sep", "sept", "september", "oct", "october",
		"nov", "november", "dec", "december",
		"mon", "monday", "tue", "tues", "tuesday", "wed", "wednesday",
		"thu", "thur", "thurs", "thursday", "fri", "friday",
		"sat", "saturday", "sun", "sunday":
		return true
	}
	return false
}

func isKnownNonDurationSuffixUnit(low string) bool {
	switch low {
	case "px", "em", "rem", "pt", "vw", "vh",
		"kg", "mg", "lb", "lbs", "oz",
		"km", "cm", "mm", "mi", "ft",
		"kb", "mb", "gb", "tb",
		"hz", "khz", "mhz", "ghz",
		"usd", "eur", "gbp", "inr", "jpy", "cad", "aud", "chf", "cny":
		return true
	}
	return false
}

func isISOCurrencyCode(tok string) bool {
	if len(tok) != 3 {
		return false
	}
	switch tok {
	case "USD", "EUR", "GBP", "INR", "JPY", "CAD", "AUD", "CHF", "CNY", "SGD", "HKD", "MXN", "BRL":
		return true
	}
	return false
}

// hasDifferingEmbeddedCurrencyAmount reports whether two short non-JSON texts
// both contain currency amounts (e.g. "$10.00", "€42.50", "100 USD", "USD 40")
// and the currency amounts differ between rec and live (so e.g. an amount next
// to a duration in the same text is refused when the amount changes).
func hasDifferingEmbeddedCurrencyAmount(rec, live string) bool {
	if len(rec) == 0 || len(live) == 0 || len(rec) > maxDurationTextLen || len(live) > maxDurationTextLen {
		return false
	}
	recAmts := extractEmbeddedCurrencyAmounts(rec)
	if len(recAmts) == 0 {
		return false
	}
	liveAmts := extractEmbeddedCurrencyAmounts(live)
	if len(liveAmts) == 0 {
		return false
	}
	return !slices.Equal(recAmts, liveAmts)
}

func extractEmbeddedCurrencyAmounts(s string) []string {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return nil
	}
	var out []string
	for i := 0; i < len(fields); i++ {
		tok := strings.Trim(fields[i], ".,;:!?()[]{}\"'")
		if idx := strings.LastIndexAny(tok, "=:"); idx > 0 && idx+1 < len(tok) {
			tok = strings.Trim(tok[idx+1:], ".,;:!?()[]{}\"'")
		}
		if tok == "" {
			continue
		}
		if isCurrencyAmount(tok) {
			out = append(out, tok)
			continue
		}
		if isPlainNumber(tok) && i+1 < len(fields) {
			nextTok := strings.Trim(fields[i+1], ".,;:!?()[]{}\"'")
			if isISOCurrencyCode(nextTok) {
				out = append(out, tok+" "+nextTok)
				i++
				continue
			}
		}
		if isISOCurrencyCode(tok) && i+1 < len(fields) {
			nextTok := strings.Trim(fields[i+1], ".,;:!?()[]{}\"'")
			if isPlainNumber(nextTok) {
				out = append(out, tok+" "+nextTok)
				i++
				continue
			}
		}
	}
	return out
}
