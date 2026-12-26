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
// a time unit (ms, us, ns, µs, μs, s, sec/secs/second/seconds,
// millisecond(s), microsecond(s), nanosecond(s); case-insensitive except short
// "us"/"ns" which require lowercase). It returns durationTextSetting so the
// difference is refused rather than treated as a measured runtime value when:
//   - a single whole-value bare duration span has no decimal fraction and sits
//     in a setting column (not a duration field), or
//   - any differing span immediately follows a setting prefix ("limit",
//     "threshold", or "timeout", excluding alert phrasing such as "over limit",
//     "over_limit:", "exceeded threshold", "exceeded-threshold:", or
//     "exceeded timeout:").
//
// Decimal checks are scoped per span: a fractional duration in one span never
// suppresses a setting prefix on another span in the same text.
// Bare integer+single-letter "s" spans (such as "5s" or "1980s") are only
// classified as measured when the field name or immediately preceding phrasing
// indicates a duration.
func classifyDurationTextDiff(fieldName, rec, live string) durationTextClass {
	if rec == live || len(rec) == 0 || len(live) == 0 ||
		len(rec) > maxDurationTextLen || len(live) > maxDurationTextLen {
		return durationTextNone
	}
	fieldChecked := false
	fieldIsDuration := false
	sawSetting := false
	hasUnguardedBareIntS := false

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
			if hasUnguardedBareIntS {
				return durationTextNone
			}
			return durationTextMeasured
		}
		spans++
		if spans > maxDurationTextSpans {
			return durationTextNone
		}

		// Back up within the current matched slice to the start of the numeric
		// duration token. First handle a mismatch inside a shared unit prefix
		// (e.g. "done in 10 sec" vs "done in 10 seconds" or "10 ms" vs
		// "10 milliseconds"), then step back across an optional single space
		// preceded by a digit and across the numeric digits/decimal point.
		startR, startL := r, l
		letterBack := startR
		for letterBack > matchStartR && isASCIIAlpha(rec[letterBack-1]) {
			letterBack--
		}
		if letterBack < startR {
			cand := letterBack
			if cand > matchStartR && rec[cand-1] == ' ' {
				cand--
			}
			if cand > matchStartR && isASCIIDigitByte(rec[cand-1]) {
				delta := startR - letterBack
				startR -= delta
				startL -= delta
			}
		}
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

		rSpanLen, rBareIntS, rHasDot, okR := parseDurationSpanPrefix(rec[startR:])
		lSpanLen, lBareIntS, lHasDot, okL := parseDurationSpanPrefix(live[startL:])
		if !okR || !okL {
			return durationTextNone
		}
		spanHasDot := rHasDot || lHasDot
		if !fieldChecked {
			fieldChecked = true
			fieldIsDuration = isDurationTextFieldName(fieldName)
			wholeValueBare := spans == 1 && startR == 0 && rSpanLen == len(rec) && startL == 0 && lSpanLen == len(live)
			if wholeValueBare && !spanHasDot && !fieldIsDuration && isDurationSettingFieldName(fieldName) {
				sawSetting = true
			}
		}
		if !sawSetting && (hasDurationSettingPrefix(rec, startR) || hasDurationSettingPrefix(live, startL)) {
			sawSetting = true
		}
		if (rBareIntS || lBareIntS) && !fieldIsDuration &&
			!hasDurationPhrasingPrefix(rec, startR) && !hasDurationPhrasingPrefix(live, startL) {
			hasUnguardedBareIntS = true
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
// an optional single space, and one of the allowed duration units followed by
// end-of-string or a non-alphanumeric (and non-underscore) boundary. It also
// reports bareIntS when the number has no decimal point and the unit is the
// single letter "s" (case-insensitive), and hasDot when the number has a
// decimal fraction.
func parseDurationSpanPrefix(s string) (spanLen int, bareIntS bool, hasDot bool, ok bool) {
	i := 0
	intDigits := 0
	for i < len(s) && isASCIIDigitByte(s[i]) {
		intDigits++
		i++
		if i > maxDurationNumLen {
			return 0, false, false, false
		}
	}
	if intDigits == 0 {
		return 0, false, false, false
	}
	if i < len(s) && s[i] == '.' {
		hasDot = true
		i++
		fracDigits := 0
		for i < len(s) && isASCIIDigitByte(s[i]) {
			fracDigits++
			i++
			if i > maxDurationNumLen {
				return 0, false, false, false
			}
		}
		if fracDigits == 0 {
			return 0, false, false, false
		}
	}
	if i < len(s) && s[i] == ' ' {
		i++
	}
	rest := s[i:]
	if (strings.HasPrefix(rest, "\u00b5") || strings.HasPrefix(rest, "\u03bc")) &&
		len(rest) >= 3 && (rest[2] == 's' || rest[2] == 'S') {
		after := i + 3
		if after == len(s) || (!isASCIIAlnumByte(s[after]) && s[after] != '_') {
			return after, false, hasDot, true
		}
		return 0, false, false, false
	}
	var buf [12]byte
	uLen := 0
	uEnd := i
	for uEnd < len(s) && isASCIIAlpha(s[uEnd]) {
		if uLen >= len(buf) {
			return 0, false, false, false
		}
		c := s[uEnd]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		buf[uLen] = c
		uLen++
		uEnd++
	}
	if uLen == 0 {
		return 0, false, false, false
	}
	if uEnd < len(s) && (isASCIIAlnumByte(s[uEnd]) || s[uEnd] == '_') {
		return 0, false, false, false
	}
	unit := string(buf[:uLen])
	if !isDurationUnitToken(unit) {
		return 0, false, false, false
	}
	if (unit == "us" || unit == "ns") && s[i:uEnd] != unit {
		return 0, false, false, false
	}
	return uEnd, !hasDot && unit == "s", hasDot, true
}

func isDurationUnitToken(low string) bool {
	switch low {
	case "ms", "us", "ns", "s",
		"sec", "secs", "second", "seconds",
		"millis", "millisecond", "milliseconds",
		"micros", "microsecond", "microseconds",
		"nanos", "nanosecond", "nanoseconds":
		return true
	}
	return false
}

func isDurationTextFieldName(fieldName string) bool {
	leaf := leafFieldName(fieldName)
	if leaf == "" {
		return false
	}
	if idx := strings.LastIndexByte(leaf, ':'); idx >= 0 && idx+1 < len(leaf) {
		leaf = leaf[idx+1:]
	}
	words := splitIdentifierWords(leaf)
	if len(words) == 0 {
		return false
	}
	n := len(words)
	last := words[n-1]
	for _, w := range words {
		if w == "max" || w == "min" || w == "default" {
			return false
		}
	}
	if last == "wait" || last == "ttl" || last == "backoff" ||
		(n >= 2 && words[n-2] == "expires" && last == "in") {
		return true
	}
	for _, w := range words {
		if isMeasuredDisqualifierWord(w) {
			return false
		}
	}
	if isMeasuredTimeBaseWord(last) || isMeasuredOneWordTimeName(last) ||
		last == "timing" || last == "dur" {
		return true
	}
	if last == "time" && n >= 2 {
		return true
	}
	if last == "taken" && (n == 1 || isTakenTimePrefixWord(words[n-2])) {
		return true
	}
	if n >= 2 && isMeasuredTimeUnitWord(last) {
		prev := words[n-2]
		if isMeasuredTimeBaseWord(prev) || isMeasuredOneWordTimeName(prev) || prev == "time" {
			return true
		}
	}
	return false
}

func isDurationPhrasingWord(w string) bool {
	switch w {
	case "took", "in", "after", "elapsed", "duration", "dur", "latency",
		"runtime", "completed", "finished", "started", "ran", "taking",
		"takes", "spent", "time", "rtt", "uptime", "timing",
		"ttl", "backoff", "wait":
		return true
	}
	return false
}

func hasDurationPhrasingPrefix(s string, pos int) bool {
	tok, _ := readPrevIdentToken(s, pos)
	if tok == "" {
		return false
	}
	for _, w := range splitIdentifierWords(tok) {
		if isDurationPhrasingWord(w) {
			return true
		}
	}
	return false
}

func isDurationSettingFieldWord(w string) bool {
	switch w {
	case "setting", "settings", "config", "configuration", "policy",
		"limit", "timeout", "threshold", "deadline", "sla",
		"interval", "debounce", "throttle",
		"window", "budget", "quota",
		"retention", "keepalive":
		return true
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
	words := splitIdentifierWords(leaf)
	hasBound := false
	hasWaitTTLBackoff := false
	for i, w := range words {
		if isDurationSettingFieldWord(w) {
			return true
		}
		if w == "keep" && i+1 < len(words) && words[i+1] == "alive" {
			return true
		}
		if w == "time" && i+1 < len(words) && words[i+1] == "out" {
			return true
		}
		if w == "retry" && i+1 < len(words) && words[i+1] == "delay" {
			return true
		}
		if w == "max" || w == "min" || w == "default" {
			hasBound = true
		}
		if w == "wait" || w == "ttl" || w == "backoff" ||
			(w == "expires" && i+1 < len(words) && words[i+1] == "in") {
			hasWaitTTLBackoff = true
		}
	}
	return hasBound && hasWaitTTLBackoff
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

// hasDurationSettingPrefix reports whether the last identifier word immediately
// preceding a differing duration span is an explicit setting keyword ("limit",
// "threshold", or "timeout"), excluding threshold-exceeded alerts such as
// "over limit: N", "over_limit: N", "exceeded threshold (N)",
// "exceeded-threshold: N", or "exceeded timeout: N".
func hasDurationSettingPrefix(s string, pos int) bool {
	tok, nextPos := readPrevIdentToken(s, pos)
	if tok == "" {
		return false
	}
	words := splitIdentifierWords(tok)
	if len(words) == 0 {
		return false
	}
	last := words[len(words)-1]
	if last != "limit" && last != "threshold" && last != "timeout" {
		return false
	}
	if len(words) >= 2 {
		switch words[len(words)-2] {
		case "over", "exceeded", "exceeds", "above", "beyond":
			return false
		}
	}
	prevTok, _ := readPrevIdentToken(s, nextPos)
	if prevTok != "" {
		prevWords := splitIdentifierWords(prevTok)
		if len(prevWords) > 0 {
			switch prevWords[len(prevWords)-1] {
			case "over", "exceeded", "exceeds", "above", "beyond":
				return false
			}
		}
	}
	return true
}

func isCurrencyNumber(s string) bool {
	if len(s) == 0 || len(s) > 24 {
		return false
	}
	if strings.IndexByte(s, ',') < 0 {
		return isPlainNumber(s)
	}
	i := 0
	if s[i] == '+' || s[i] == '-' {
		i++
	}
	groupDigits := 0
	for i < len(s) && isASCIIDigitByte(s[i]) {
		groupDigits++
		i++
	}
	if groupDigits < 1 || groupDigits > 3 || i >= len(s) || s[i] != ',' {
		return false
	}
	for i < len(s) && s[i] == ',' {
		i++
		if i+3 > len(s) || !isASCIIDigitByte(s[i]) || !isASCIIDigitByte(s[i+1]) || !isASCIIDigitByte(s[i+2]) {
			return false
		}
		i += 3
	}
	if i == len(s) {
		return true
	}
	if s[i] != '.' {
		return false
	}
	i++
	frac := 0
	for i < len(s) && isASCIIDigitByte(s[i]) {
		frac++
		i++
	}
	return frac > 0 && i == len(s)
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

func isCurrencyAmountToken(s string) bool {
	if len(s) < 2 || len(s) > 28 {
		return false
	}
	i := 0
	for i < len(s) && i < 3 && s[i] >= 'A' && s[i] <= 'Z' {
		i++
	}
	if i >= len(s) {
		return false
	}
	rest := s[i:]
	switch {
	case strings.HasPrefix(rest, "$"):
		rest = rest[1:]
	case strings.HasPrefix(rest, "\u20ac"):
		rest = rest[len("\u20ac"):]
	case strings.HasPrefix(rest, "\u00a3"):
		rest = rest[len("\u00a3"):]
	case strings.HasPrefix(rest, "\u00a5"):
		rest = rest[len("\u00a5"):]
	case strings.HasPrefix(rest, "\u20b9"):
		rest = rest[len("\u20b9"):]
	default:
		return false
	}
	return isCurrencyNumber(rest)
}

// isStandaloneCurrencyAmount reports whether s is a standalone currency amount
// (with currency symbol, optional comma thousands separators, or 3-letter
// uppercase ISO currency code such as "10 USD", "EUR 100", or "$1,000.00").
func isStandaloneCurrencyAmount(s string) bool {
	if len(s) < 2 || len(s) > 32 {
		return false
	}
	if isCurrencyAmountToken(s) {
		return true
	}
	if sp := strings.IndexByte(s, ' '); sp > 0 && sp+1 < len(s) && strings.IndexByte(s[sp+1:], ' ') < 0 {
		left, right := s[:sp], s[sp+1:]
		if (isCurrencyNumber(left) && isISOCurrencyCode(right)) ||
			(isISOCurrencyCode(left) && isCurrencyNumber(right)) {
			return true
		}
	}
	if len(s) >= 4 && isISOCurrencyCode(s[len(s)-3:]) && isCurrencyNumber(s[:len(s)-3]) {
		return true
	}
	return false
}

func hasCurrencyMarker(s string) bool {
	upperRun := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '$' || c == 0xc2 || c == 0xe2 {
			return true
		}
		if c >= 'A' && c <= 'Z' {
			upperRun++
			if upperRun >= 3 {
				return true
			}
		} else {
			upperRun = 0
		}
	}
	return false
}

func containsDurationSpan(s string) bool {
	for i := 0; i < len(s); i++ {
		if !isASCIIDigitByte(s[i]) {
			continue
		}
		if (i == 0 || !isASCIIDigitByte(s[i-1])) && !hasDisallowedDurationPrefixByte(s, i) {
			if spanLen, bareIntS, _, ok := parseDurationSpanPrefix(s[i:]); ok {
				if !bareIntS || hasDurationPhrasingPrefix(s, i) {
					return true
				}
				i += spanLen - 1
				continue
			}
		}
		for i+1 < len(s) && isASCIIDigitByte(s[i+1]) {
			i++
		}
	}
	return false
}

// hasDifferingEmbeddedCurrencyAmount reports whether two short non-JSON texts
// both contain a duration span and currency amounts (e.g. "$10.00", "$1,000",
// "€42.50", "100 USD", "USD 40") whose sorted multiset differs between rec and
// live (so an amount next to a duration decides when the amount changes while
// unrelated or reordered price lists are left alone).
func hasDifferingEmbeddedCurrencyAmount(rec, live string) bool {
	if len(rec) == 0 || len(live) == 0 || len(rec) > maxDurationTextLen || len(live) > maxDurationTextLen {
		return false
	}
	if !hasCurrencyMarker(rec) || !hasCurrencyMarker(live) {
		return false
	}
	if !containsDurationSpan(rec) || !containsDurationSpan(live) {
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
	slices.Sort(recAmts)
	slices.Sort(liveAmts)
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
		if isCurrencyAmountToken(tok) {
			out = append(out, strings.ReplaceAll(tok, ",", ""))
			continue
		}
		if isCurrencyNumber(tok) && i+1 < len(fields) {
			nextTok := strings.Trim(fields[i+1], ".,;:!?()[]{}\"'")
			if isISOCurrencyCode(nextTok) {
				out = append(out, strings.ReplaceAll(tok, ",", "")+" "+nextTok)
				i++
				continue
			}
		}
		if isISOCurrencyCode(tok) && i+1 < len(fields) {
			nextTok := strings.Trim(fields[i+1], ".,;:!?()[]{}\"'")
			if isCurrencyNumber(nextTok) {
				out = append(out, tok+" "+strings.ReplaceAll(nextTok, ",", ""))
				i++
				continue
			}
		}
	}
	return out
}
