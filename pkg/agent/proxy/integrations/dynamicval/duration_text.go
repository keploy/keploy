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
	durationTextMeasuredUnit
	durationTextSetting
)

type measuredUnitKind uint8

const (
	measuredUnitNone measuredUnitKind = iota
	measuredUnitDuration
	measuredUnitSize
	measuredUnitCount
)

// classifyDurationTextDiff reports whether two distinct texts (len <= 4096)
// are byte-identical outside 1..8 non-negative measured numeric spans carrying
// a unit:
//   - time duration units (ms, us, ns, µs, μs, s, sec/secs/second/seconds,
//     millisecond(s), microsecond(s), nanosecond(s); case-insensitive except
//     short "us"/"ns" which require lowercase). It returns durationTextSetting
//     so the difference is refused rather than treated as a measured runtime
//     value when:
//     - a single whole-value bare duration span has no decimal fraction and
//       sits in a setting column (not a duration field), or
//     - any differing duration span immediately follows a setting prefix
//       ("limit", "threshold", or "timeout", excluding alert phrasing such as
//       "over limit", "over_limit:", "exceeded threshold",
//       "exceeded-threshold:", or "exceeded timeout:").
//   - non-zero size units (byte(s), KB/KiB/MB/MiB/GB/GiB/TB/TiB, kilobyte(s),
//     megabyte(s), gigabyte(s)) or data-volume count units (row(s), line(s),
//     record(s), entry/entries, event(s), message(s), file(s), etc.) in
//     multi-word prose sentences (>= 4 tokens, >= 2 alphabetic prose words
//     outside unit spans). Size/count spans never return durationTextSetting;
//     any disqualifier falls back to durationTextNone.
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
	fieldIsDurSetting := false
	sawDurSetting := false
	sawSizeOrCount := false
	sawNonMeasuredSizeCount := false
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
			if sawSizeOrCount {
				// Size/count spans never introduce new hard refusals vs 3.13.23:
				// any setting/limit/pagination/commerce/zero-mismatch disqualifier
				// falls back to durationTextNone (VerdictUnclear, KindNone).
				if sawNonMeasuredSizeCount || sawDurSetting || hasUnguardedBareIntS {
					return durationTextNone
				}
				if isQueryOrPathFieldName(fieldName) ||
					isCommerceOrOrderFieldName(fieldName) ||
					hasCommerceOrOrderWord(rec) || hasCommerceOrOrderWord(live) ||
					hasCapacityProvisioningWord(rec) || hasCapacityProvisioningWord(live) ||
					!hasProseSentenceContext(rec) || !hasProseSentenceContext(live) {
					return durationTextNone
				}
				return durationTextMeasuredUnit
			}
			if sawDurSetting {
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
		// unit token. First handle a mismatch inside a shared unit prefix
		// (e.g. "done in 10 sec" vs "done in 10 seconds" or "1 entry" vs
		// "1 entries"), then step back across an optional single space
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

		rSpanLen, rKind, rNoun, rBareIntS, rHasDot, rZero, okR := parseMeasuredUnitSpanPrefix(rec[startR:])
		lSpanLen, lKind, lNoun, lBareIntS, lHasDot, lZero, okL := parseMeasuredUnitSpanPrefix(live[startL:])
		if !okR || !okL || rKind != lKind {
			return durationTextNone
		}
		if rKind == measuredUnitCount && rNoun != lNoun {
			return durationTextNone
		}
		spanHasDot := rHasDot || lHasDot
		if !fieldChecked {
			fieldChecked = true
			fieldIsDuration = isDurationTextFieldName(fieldName)
			fieldIsDurSetting = !fieldIsDuration && isDurationSettingFieldName(fieldName)
		}
		if rKind == measuredUnitDuration {
			wholeValueBare := spans == 1 && startR == 0 && rSpanLen == len(rec) && startL == 0 && lSpanLen == len(live)
			if wholeValueBare && !spanHasDot && fieldIsDurSetting {
				sawDurSetting = true
			}
			if !sawDurSetting && (hasDurationSettingPrefix(rec, startR) || hasDurationSettingPrefix(live, startL)) {
				sawDurSetting = true
			}
			if (rBareIntS || lBareIntS) && !fieldIsDuration &&
				!hasDurationPhrasingPrefix(rec, startR) && !hasDurationPhrasingPrefix(live, startL) {
				hasUnguardedBareIntS = true
			}
		} else {
			sawSizeOrCount = true
			if rZero || lZero ||
				hasDisallowedCountSizePrefixByte(rec, startR) ||
				hasDisallowedCountSizePrefixByte(live, startL) ||
				fieldIsDurSetting ||
				isCountSizeSettingFieldName(fieldName) ||
				hasCountSizeNonMeasuredContext(rec, startR) ||
				hasCountSizeNonMeasuredContext(live, startL) {
				sawNonMeasuredSizeCount = true
			}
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

func hasDisallowedCountSizePrefixByte(s string, pos int) bool {
	if pos <= 0 {
		return false
	}
	b := s[pos-1]
	return b == '+' || b == '/'
}

// parseMeasuredUnitSpanPrefix parses a non-negative integer or decimal number
// (requiring at least one integer digit and digits after any decimal point),
// an optional single space, and one of the allowed duration, size, or count
// units followed by end-of-string or a non-alphanumeric (and non-underscore)
// boundary. Count units require an integer with a separating space and return
// their singular canonical noun so singular/plural variants match while
// distinct count nouns do not. It also reports bareIntS when the number has
// no decimal point and the unit is the single letter "s" (case-insensitive),
// hasDot when the number has a decimal fraction, and isZero when all numeric
// digits are '0'.
func parseMeasuredUnitSpanPrefix(s string) (spanLen int, kind measuredUnitKind, canonicalNoun string, bareIntS bool, hasDot bool, isZero bool, ok bool) {
	i := 0
	intDigits := 0
	allZero := true
	for i < len(s) && isASCIIDigitByte(s[i]) {
		if s[i] != '0' {
			allZero = false
		}
		intDigits++
		i++
		if i > maxDurationNumLen {
			return 0, measuredUnitNone, "", false, false, false, false
		}
	}
	if intDigits == 0 {
		return 0, measuredUnitNone, "", false, false, false, false
	}
	if i < len(s) && s[i] == '.' {
		hasDot = true
		i++
		fracDigits := 0
		for i < len(s) && isASCIIDigitByte(s[i]) {
			if s[i] != '0' {
				allZero = false
			}
			fracDigits++
			i++
			if i > maxDurationNumLen {
				return 0, measuredUnitNone, "", false, false, false, false
			}
		}
		if fracDigits == 0 {
			return 0, measuredUnitNone, "", false, false, false, false
		}
	}
	hasSpace := false
	if i < len(s) && s[i] == ' ' {
		hasSpace = true
		i++
	}
	rest := s[i:]
	if (strings.HasPrefix(rest, "\u00b5") || strings.HasPrefix(rest, "\u03bc")) &&
		len(rest) >= 3 && (rest[2] == 's' || rest[2] == 'S') {
		after := i + 3
		if after == len(s) || (!isASCIIAlnumByte(s[after]) && s[after] != '_') {
			return after, measuredUnitDuration, "", false, hasDot, allZero, true
		}
		return 0, measuredUnitNone, "", false, false, false, false
	}
	var buf [16]byte
	uLen := 0
	uEnd := i
	for uEnd < len(s) && isASCIIAlpha(s[uEnd]) {
		if uLen >= len(buf) {
			return 0, measuredUnitNone, "", false, false, false, false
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
		return 0, measuredUnitNone, "", false, false, false, false
	}
	if uEnd < len(s) && (isASCIIAlnumByte(s[uEnd]) || s[uEnd] == '_') {
		return 0, measuredUnitNone, "", false, false, false, false
	}
	unit := string(buf[:uLen])
	if isDurationUnitToken(unit) {
		if (unit == "us" || unit == "ns") && s[i:uEnd] != unit {
			return 0, measuredUnitNone, "", false, false, false, false
		}
		return uEnd, measuredUnitDuration, "", !hasDot && unit == "s", hasDot, allZero, true
	}
	if isSizeUnitToken(unit) {
		return uEnd, measuredUnitSize, "", false, hasDot, allZero, true
	}
	if !hasDot && hasSpace {
		if noun, isCount := canonicalCountUnitToken(unit); isCount {
			return uEnd, measuredUnitCount, noun, false, false, allZero, true
		}
	}
	return 0, measuredUnitNone, "", false, false, false, false
}

func isSizeUnitToken(low string) bool {
	switch low {
	case "byte", "bytes",
		"kb", "kib", "mb", "mib", "gb", "gib", "tb", "tib",
		"kilobyte", "kilobytes",
		"megabyte", "megabytes",
		"gigabyte", "gigabytes":
		return true
	}
	return false
}

// canonicalCountUnitToken maps telemetry/batch data-volume count nouns to
// their singular canonical form. High-collision business, outcome, pagination,
// and infrastructure nouns (items, errors, warnings, pages, keys, blocks,
// calls, nodes, workers, results, attempts, retries, requests, queries, jobs,
// tasks) are intentionally excluded.
func canonicalCountUnitToken(low string) (string, bool) {
	switch low {
	case "row", "rows":
		return "row", true
	case "line", "lines":
		return "line", true
	case "record", "records":
		return "record", true
	case "entry", "entries":
		return "entry", true
	case "event", "events":
		return "event", true
	case "message", "messages", "msg", "msgs":
		return "message", true
	case "file", "files":
		return "file", true
	case "chunk", "chunks":
		return "chunk", true
	case "batch", "batches":
		return "batch", true
	case "doc", "docs", "document", "documents":
		return "document", true
	case "object", "objects":
		return "object", true
	case "packet", "packets":
		return "packet", true
	case "metric", "metrics":
		return "metric", true
	case "span", "spans":
		return "span", true
	case "sample", "samples":
		return "sample", true
	case "tick", "ticks":
		return "tick", true
	case "frame", "frames":
		return "frame", true
	}
	return "", false
}

// hasProseSentenceContext reports whether s has at least 4 alphanumeric tokens
// AND at least 2 real alphabetic prose words (>= 2 ASCII letters) outside all
// measured unit spans (duration, size, and count). Bare punctuation tokens
// ("[", "]", "/", "-") and bare unit pairs ("3 rows 10 ms") do not count as
// prose context. Both classifyDurationTextDiff and IsMeasuredEqualValue call
// this exact function so their sentence-context decisions never diverge.
func hasProseSentenceContext(s string) bool {
	totalTokens := 0
	proseWords := 0
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
			i++
		}
		if i >= len(s) {
			break
		}
		// Check if a measured unit span starts at i, after leading open
		// punctuation ("(", "[", "{", "\"", "'"), or after "=" / ":" inside
		// the current token (e.g. "a=3 rows" or "(100 bytes)").
		spanStart := -1
		if isASCIIDigitByte(s[i]) && !hasDisallowedDurationPrefixByte(s, i) {
			spanStart = i
		} else if (s[i] == '(' || s[i] == '[' || s[i] == '{' || s[i] == '"' || s[i] == '\'') &&
			i+1 < len(s) && isASCIIDigitByte(s[i+1]) && !hasDisallowedDurationPrefixByte(s, i+1) {
			spanStart = i + 1
		}
		if spanStart >= 0 {
			if spanLen, _, _, _, _, _, ok := parseMeasuredUnitSpanPrefix(s[spanStart:]); ok {
				inPart := false
				for k := spanStart; k < spanStart+spanLen; k++ {
					if s[k] == ' ' || s[k] == '\t' {
						inPart = false
					} else if !inPart {
						inPart = true
						totalTokens++
					}
				}
				i = spanStart + spanLen
				for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != '\r' && s[i] != '\n' {
					i++
				}
				continue
			}
		}
		j := i
		for j < len(s) && s[j] != ' ' && s[j] != '\t' && s[j] != '\r' && s[j] != '\n' {
			j++
		}
		tok := s[i:j]
		if sep := strings.IndexAny(tok, "=:"); sep > 0 && sep+1 < len(tok) && isASCIIDigitByte(tok[sep+1]) {
			kvStart := i + sep + 1
			if spanLen, _, _, _, _, _, ok := parseMeasuredUnitSpanPrefix(s[kvStart:]); ok {
				inPart := false
				for k := i; k < kvStart+spanLen; k++ {
					if s[k] == ' ' || s[k] == '\t' {
						inPart = false
					} else if !inPart {
						inPart = true
						totalTokens++
					}
				}
				i = kvStart + spanLen
				for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != '\r' && s[i] != '\n' {
					i++
				}
				continue
			}
		}
		letters := 0
		hasAlnum := false
		for k := 0; k < len(tok); k++ {
			if isASCIIAlpha(tok[k]) {
				letters++
				hasAlnum = true
			} else if isASCIIDigitByte(tok[k]) {
				hasAlnum = true
			}
		}
		if hasAlnum {
			totalTokens++
			if letters >= 2 {
				proseWords++
			}
		}
		i = j
	}
	return totalTokens >= 4 && proseWords >= 2
}

func isQueryOrPathFieldName(fieldName string) bool {
	return strings.HasPrefix(fieldName, "query.") || strings.HasPrefix(fieldName, "path.") ||
		fieldName == "query" || fieldName == "path"
}

// visitLowerIdentWords walks identifier words in s (split on non-alphanumeric
// and camelCase boundaries) using a stack buffer with zero heap allocations.
func visitLowerIdentWords(s string, fn func(word string) bool) bool {
	var buf [32]byte
	start := -1
	flush := func(end int) bool {
		if start < 0 || end <= start {
			start = -1
			return false
		}
		n := end - start
		if n > len(buf) {
			n = len(buf)
		}
		for k := 0; k < n; k++ {
			c := s[start+k]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			buf[k] = c
		}
		start = -1
		return fn(string(buf[:n]))
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit {
			if flush(i) {
				return true
			}
			continue
		}
		if start >= 0 && c >= 'A' && c <= 'Z' && i > start {
			prev := s[i-1]
			nextLower := i+1 < len(s) && s[i+1] >= 'a' && s[i+1] <= 'z'
			if (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9') || (prev >= 'A' && prev <= 'Z' && nextLower) {
				if flush(i) {
					return true
				}
			}
		}
		if start < 0 {
			start = i
		}
	}
	return flush(len(s))
}

func leafIdentSlice(fieldName string) string {
	leaf := leafFieldName(fieldName)
	if leaf == "" {
		return ""
	}
	if idx := strings.LastIndexByte(leaf, ':'); idx >= 0 && idx+1 < len(leaf) {
		leaf = leaf[idx+1:]
	}
	return leaf
}

func isCountSizeSettingFieldName(fieldName string) bool {
	leaf := leafIdentSlice(fieldName)
	if leaf == "" {
		return false
	}
	return visitLowerIdentWords(leaf, func(w string) bool {
		switch w {
		case "max", "maximum", "min", "minimum", "cap", "capacity",
			"offset", "limit", "quota", "threshold", "size", "per":
			return true
		}
		return false
	})
}

func isCountSizeNonMeasuredPrefixWord(w string) bool {
	switch w {
	case "limit", "limited", "threshold",
		"max", "maximum", "min", "minimum", "cap", "capped", "quota",
		"first", "last", "top", "next", "offset", "skip", "take",
		"page", "size", "every", "per",
		"allow", "allowed", "require", "required",
		"expect", "expected", "need", "needed", "want", "wanted",
		"target", "most", "least",
		"show", "showing", "fetch", "fetching", "select", "selecting",
		"rate", "budget", "retention", "window", "timeout":
		return true
	}
	return false
}

func isCountSizeConnectorWord(w string) bool {
	switch w {
	case "to", "at", "of", "is", "in", "for", "by", "under", "over",
		"within", "than", "with", "a", "an", "the", "up":
		return true
	}
	return false
}

// hasCountSizeNonMeasuredContext reports whether the text immediately before a
// size/count span carries a comparison operator (<, >, <=, >=) or a
// limit/pagination/quota keyword within the preceding phrase (scanning up to 3
// words across connector prepositions like "limited to", "capped at", "limit of").
func hasCountSizeNonMeasuredContext(s string, pos int) bool {
	i := pos
	for i > 0 {
		c := s[i-1]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ':' || c == '=' ||
			c == '"' || c == '\'' || c == '(' || c == '[' || c == '{' || c == ',' || c == ';' {
			i--
			continue
		}
		if c == '<' || c == '>' {
			return true
		}
		break
	}
	cur := pos
	for step := 0; step < 3 && cur > 0; step++ {
		tok, nextPos, sawCmp := readPrevWordForCountSize(s, cur)
		if sawCmp {
			return true
		}
		if tok == "" {
			return false
		}
		hit := false
		allConnector := true
		visitLowerIdentWords(tok, func(w string) bool {
			if isCountSizeNonMeasuredPrefixWord(w) {
				hit = true
				return true
			}
			if !isCountSizeConnectorWord(w) {
				allConnector = false
			}
			return false
		})
		if hit {
			return true
		}
		if !allConnector {
			return false
		}
		cur = nextPos
	}
	return false
}

func readPrevWordForCountSize(s string, pos int) (tok string, nextPos int, sawCmp bool) {
	i := pos
	for i > 0 {
		switch s[i-1] {
		case ' ', '\t', '\r', '\n', ':', '=', '"', '\'', '(', '[', '{', ',', ';':
			i--
		case '<', '>':
			return "", i - 1, true
		default:
			goto scanWord
		}
	}
scanWord:
	end := i
	for i > 0 && (isASCIIAlnumByte(s[i-1]) || s[i-1] == '_' || s[i-1] == '-') {
		i--
	}
	return s[i:end], i, false
}

func isCommerceOrOrderWord(w string) bool {
	switch w {
	case "order", "orders", "cart", "basket", "checkout",
		"purchase", "purchased", "buy", "bought", "sell", "sold",
		"price", "prices", "cost", "costs", "amount", "amounts",
		"qty", "quantity", "stock", "inventory",
		"seat", "seats", "ticket", "tickets",
		"invoice", "invoices", "payment", "payments", "billing",
		"refund", "refunds", "credit", "debit", "balance",
		"charge", "charged", "paid", "settled",
		"subtotal", "discount", "tax", "shipping",
		"sku", "product", "products",
		"customer", "shipment", "store", "wishlist":
		return true
	}
	return false
}

func isCapacityProvisioningWord(w string) bool {
	switch w {
	case "ram", "memory", "disk", "vcpu", "cpu",
		"instance", "tier", "plan", "provisioned", "allocated",
		"volume", "ssd", "hdd":
		return true
	}
	return false
}

func isCommerceOrOrderFieldName(fieldName string) bool {
	leaf := leafIdentSlice(fieldName)
	if leaf == "" {
		return false
	}
	return visitLowerIdentWords(leaf, isCommerceOrOrderWord)
}

func hasCommerceOrOrderWord(s string) bool {
	return scanLowerAlphaWords(s, isCommerceOrOrderWord)
}

func hasCapacityProvisioningWord(s string) bool {
	return scanLowerAlphaWords(s, isCapacityProvisioningWord)
}

func scanLowerAlphaWords(s string, match func(string) bool) bool {
	pos := 0
	for pos < len(s) {
		for pos < len(s) && !isASCIIAlpha(s[pos]) {
			pos++
		}
		start := pos
		for pos < len(s) && isASCIIAlpha(s[pos]) {
			pos++
		}
		if pos > start && pos-start <= 16 {
			var buf [16]byte
			for k := 0; k < pos-start; k++ {
				c := s[start+k]
				if c >= 'A' && c <= 'Z' {
					c += 'a' - 'A'
				}
				buf[k] = c
			}
			if match(string(buf[:pos-start])) {
				return true
			}
		}
	}
	return false
}

// IsMeasuredEqualValue reports whether a single value (whose recorded and live
// spellings are byte-equal) represents a measured runtime value: either a
// scalar measured runtime field (e.g. duration_ms="12", latency="5s") or a
// non-setting text containing a measured duration, size, or non-zero count
// with a unit (e.g. "done in 12 ms", "Import finished, 3 rows written to the
// archive", "Backup exported 45.2 MB to remote archive").
//
// Parsers use this when ranking equal leaves across fitting candidates so a
// coincidental equal measurement in a later recording does not beat an earlier
// fitting unused recording in recorded order. Plain numbers without a unit,
// IDs, setting/limit/pagination values, zero counts/sizes, bare non-duration
// unit strings ("5 items", "45.2 MB"), and commerce/capacity sentences always
// return false.
func IsMeasuredEqualValue(fieldName, val string) bool {
	if len(val) == 0 || len(val) > maxDurationTextLen || hasJSONContainerPrefix(val) {
		return false
	}
	hasDigit := false
	hasUnitChar := false
	for i := 0; i < len(val); i++ {
		c := val[i]
		if c >= '0' && c <= '9' {
			hasDigit = true
		} else if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == 0xc2 || c == 0xce {
			hasUnitChar = true
		}
	}
	if !hasDigit {
		return false
	}
	if !hasUnitChar {
		return fieldName != "" && isMeasuredNumberValue(val) && isMeasuredNumberFieldName(fieldName, val, val)
	}
	if fieldName != "" && isMeasuredNumberValue(val) && isMeasuredNumberFieldName(fieldName, val, val) {
		return true
	}

	fieldChecked := false
	fieldIsDuration := false
	fieldIsDurSetting := false
	fieldIsCountSizeDisallowed := false

	hasMeasuredSizeCount := false

	for i := 0; i < len(val); i++ {
		if !isASCIIDigitByte(val[i]) {
			continue
		}
		if (i == 0 || !isASCIIDigitByte(val[i-1])) && !hasDisallowedDurationPrefixByte(val, i) {
			if spanLen, kind, _, bareIntS, hasDot, isZero, ok := parseMeasuredUnitSpanPrefix(val[i:]); ok {
				if !fieldChecked {
					fieldChecked = true
					fieldIsDuration = isDurationTextFieldName(fieldName)
					fieldIsDurSetting = !fieldIsDuration && isDurationSettingFieldName(fieldName)
					fieldIsCountSizeDisallowed = fieldIsDurSetting ||
						isQueryOrPathFieldName(fieldName) ||
						isCountSizeSettingFieldName(fieldName) ||
						isCommerceOrOrderFieldName(fieldName)
				}
				if kind == measuredUnitDuration {
					wholeValueBare := i == 0 && spanLen == len(val)
					isSettingWhole := wholeValueBare && !hasDot && fieldIsDurSetting
					if !isSettingWhole && !hasDurationSettingPrefix(val, i) &&
						(!bareIntS || fieldIsDuration || hasDurationPhrasingPrefix(val, i)) {
						return true
					}
				} else if !isZero && !hasDisallowedCountSizePrefixByte(val, i) &&
					!fieldIsCountSizeDisallowed &&
					!hasCountSizeNonMeasuredContext(val, i) {
					hasMeasuredSizeCount = true
				}
				i += spanLen - 1
				continue
			}
		}
		for i+1 < len(val) && isASCIIDigitByte(val[i+1]) {
			i++
		}
	}
	if hasMeasuredSizeCount &&
		hasProseSentenceContext(val) &&
		!hasCommerceOrOrderWord(val) &&
		!hasCapacityProvisioningWord(val) {
		return true
	}
	return false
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
			if spanLen, kind, _, bareIntS, _, _, ok := parseMeasuredUnitSpanPrefix(s[i:]); ok {
				if kind == measuredUnitDuration && (!bareIntS || hasDurationPhrasingPrefix(s, i)) {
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
