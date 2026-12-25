package dynamicval

import (
	"encoding/json"
	"io"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// MinGeneratedPhraseColumnRecordings is the minimum number of recordings
	// of the same call required before a column of 2-to-4-word phrases can be
	// judged as app-generated names.
	MinGeneratedPhraseColumnRecordings = 6

	// minUncheckedEnumPhraseRecordings is the recording threshold below which
	// empty/positional field names and known business-enum/status/event field
	// names stay refused so 6-19 fixed status phrases ("Order Created".."Refund
	// Issued") are never promoted to VerdictUnclear.
	minUncheckedEnumPhraseRecordings = 20

	// MinGeneratedPhraseWords is the minimum number of space-separated words
	// in a generated-phrase column value.
	MinGeneratedPhraseWords = 2

	// MaxGeneratedPhraseWords is the maximum number of space-separated words
	// in a generated-phrase column value.
	MaxGeneratedPhraseWords = 4

	// MaxGeneratedPhraseLen bounds per-value scanning to avoid unbounded work
	// on long prose or blob columns.
	MaxGeneratedPhraseLen = MaxOpaqueTokenLen

	// MinGeneratedPhraseKnownWordLetters is the minimum Unicode letter count
	// (runes satisfying unicode.IsLetter) for an individual word inside a
	// phrase to be checked against known values from the open test's inbound
	// request or earlier non-echoed answers.
	MinGeneratedPhraseKnownWordLetters = 3

	// GeneratedPhraseColumnReason is the non-empty notice reason returned
	// alongside VerdictUnclear when a write matches an app-generated phrase
	// column.
	GeneratedPhraseColumnReason = "generated phrase column"

	maxPhraseTextScanBytes = 64 * 1024
	maxPhraseLeavesPerText = 512
)

func maxGeneratedPhraseRepeats(n int) int {
	if n < MinGeneratedPhraseColumnRecordings {
		return 0
	}
	return n / 10
}

// hashUnicodeLower trims ASCII whitespace and hashes the Unicode-lowercased
// UTF-8 encoding of s into a 64-bit FNV-1a digest with zero heap allocations.
func hashUnicodeLower(s string) (uint64, bool) {
	s = trimASCIIWhitespace(s)
	if len(s) == 0 {
		return 0, false
	}
	h := fnvOffset64
	var buf [utf8.UTFMax]byte
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			h ^= uint64(b)
			h *= fnvPrime64
			i++
			continue
		}
		r, sz := utf8.DecodeRuneInString(s[i:])
		lr := unicode.ToLower(r)
		n := utf8.EncodeRune(buf[:], lr)
		for k := 0; k < n; k++ {
			h ^= uint64(buf[k])
			h *= fnvPrime64
		}
		i += sz
	}
	return h, true
}

// visitUnicodeLetterRuns invokes fn for every maximal run of Unicode letters
// in s whose letter (rune) count is at least minLetters. Zero heap allocations.
func visitUnicodeLetterRuns(s string, minLetters int, fn func(word string)) {
	runStart := -1
	letters := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') {
				if runStart < 0 {
					runStart = i
				}
				letters++
			} else if runStart >= 0 {
				if letters >= minLetters {
					fn(s[runStart:i])
				}
				runStart = -1
				letters = 0
			}
			i++
			continue
		}
		r, sz := utf8.DecodeRuneInString(s[i:])
		if unicode.IsLetter(r) {
			if runStart < 0 {
				runStart = i
			}
			letters++
		} else if runStart >= 0 {
			if letters >= minLetters {
				fn(s[runStart:i])
			}
			runStart = -1
			letters = 0
		}
		i += sz
	}
	if runStart >= 0 && letters >= minLetters {
		fn(s[runStart:])
	}
}

func isSkippedAnswerDateScalar(s string) bool {
	return isDateOrTimestampOnlyScalar(s) ||
		isTimestampOrDateToken(s) ||
		isKnownSetSkippedDate(s) ||
		isEnglishMonthName(s) ||
		isEnglishWeekdayName(s)
}

func isSkippedAnswerDateWord(w string) bool {
	return isEnglishMonthName(w) || isEnglishWeekdayName(w)
}

// -- KnownSet short-word & whole-phrase index (isolated from FromOutside) --

func (s *KnownSet) addPhraseWordHashLocked(h uint64, bit uint8) {
	if s.phraseWordFlags == nil {
		s.phraseWordFlags = make(map[uint64]uint8)
	}
	s.phraseWordFlags[h] |= bit
}

func (s *KnownSet) addRecordedPhraseHashLocked(h uint64) {
	if s.recordedPhrases == nil {
		s.recordedPhrases = make(map[uint64]struct{})
	}
	s.recordedPhrases[h] = struct{}{}
}

func (s *KnownSet) addPhraseAndWords(v string, isInbound, isAnswer, isRequest bool) {
	if s == nil || s.frozen.Load() {
		return
	}
	trimmed := trimASCIIWhitespace(v)
	if len(trimmed) == 0 || len(trimmed) > MaxGeneratedPhraseLen || !utf8.ValidString(trimmed) {
		return
	}
	if !isInbound && isSkippedAnswerDateScalar(trimmed) {
		return
	}
	var bit uint8
	switch {
	case isInbound:
		bit = originBitOutside | originBitInbound
	case isAnswer:
		bit = originBitOutside | originBitRecorded
	case isRequest:
		bit = originBitRecorded
	default:
		return
	}

	wholeH, wholeOK := hashUnicodeLower(trimmed)

	s.mu.Lock()
	if !s.frozen.Load() {
		if wholeOK {
			s.addPhraseWordHashLocked(wholeH, bit)
			if isAnswer || isRequest {
				s.addRecordedPhraseHashLocked(wholeH)
			}
		}
		visitUnicodeLetterRuns(trimmed, MinGeneratedPhraseKnownWordLetters, func(w string) {
			if !isInbound && isSkippedAnswerDateWord(w) {
				return
			}
			if wh, ok := hashUnicodeLower(w); ok {
				s.addPhraseWordHashLocked(wh, bit)
			}
		})
	}
	s.mu.Unlock()
}

// addPhraseTextOrScalar routes raw structured payloads (JSON objects/arrays,
// Keploy Mongo OP_MSG SectionSingle envelopes, URLs, query/form strings, or
// SQL queries with single-quoted literals) through addPhraseLeavesFromText so
// schema/query keys are never indexed as known words, while plain scalar values
// go straight to addPhraseAndWords.
func (s *KnownSet) addPhraseTextOrScalar(v string, isInbound, isAnswer, isRequest bool) {
	if s == nil || s.frozen.Load() {
		return
	}
	trimmed := trimASCIIWhitespace(v)
	if trimmed == "" {
		return
	}
	if trimmed[0] == '{' || trimmed[0] == '[' || looksLikeURLOrForm(trimmed) || looksLikeSQLWithQuotedLiterals(trimmed) {
		s.addPhraseLeavesFromText(trimmed, isInbound, isAnswer, isRequest)
		return
	}
	s.addPhraseAndWords(trimmed, isInbound, isAnswer, isRequest)
}

func walkPhraseJSONLeaves(dec *json.Decoder, depth int, emit func(val string) bool) (ok bool, hitCap bool) {
	if depth > maxInboundFieldJSONDepth {
		return skipInboundJSONValue(dec), false
	}
	tok, err := dec.Token()
	if err != nil {
		return false, false
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			for dec.More() {
				// Skip JSON object keys so schema field names (e.g. "table",
				// "title", "chair", "garden_id") never poison phrase words.
				if _, kerr := dec.Token(); kerr != nil {
					return false, false
				}
				childOK, childCap := walkPhraseJSONLeaves(dec, depth+1, emit)
				if childCap {
					return false, true
				}
				if !childOK {
					return false, false
				}
			}
			if _, err := dec.Token(); err != nil {
				return false, false
			}
		case '[':
			for dec.More() {
				childOK, childCap := walkPhraseJSONLeaves(dec, depth+1, emit)
				if childCap {
					return false, true
				}
				if !childOK {
					return false, false
				}
			}
			if _, err := dec.Token(); err != nil {
				return false, false
			}
		}
	case string:
		if t != "" {
			if !emit(t) {
				return false, true
			}
		}
	}
	return true, false
}

func decodePhraseJSONLeaves(jsonText string, emit func(val string) bool) bool {
	emitted := 0
	wrapped := func(v string) bool {
		emitted++
		return emit(v)
	}
	dec := json.NewDecoder(io.LimitReader(strings.NewReader(jsonText), maxPhraseTextScanBytes))
	dec.UseNumber()
	ok, hitCap := walkPhraseJSONLeaves(dec, 0, wrapped)
	return ok || hitCap || emitted > 0
}

// unwrapMongoSectionJSON extracts the embedded extended JSON object or array
// from Keploy's MongoDB OP_MSG text formats:
//   - `{ SectionSingle msg: <JSON> }`
//   - `{ SectionSingle identifier: <id> , msgs: [ <JSON>, ... ] }`
func unwrapMongoSectionJSON(trimmed string) (string, bool) {
	if !strings.HasPrefix(trimmed, "{ SectionSingle ") || !strings.HasSuffix(trimmed, "}") {
		return "", false
	}
	inner := strings.TrimSpace(trimmed[len("{ SectionSingle ") : len(trimmed)-1])
	if idx := strings.Index(inner, "msgs:"); idx >= 0 {
		rest := strings.TrimSpace(inner[idx+len("msgs:"):])
		if strings.HasPrefix(rest, "[") {
			return rest, true
		}
	}
	if idx := strings.Index(inner, "msg:"); idx >= 0 {
		rest := strings.TrimSpace(inner[idx+len("msg:"):])
		if strings.HasPrefix(rest, "{") || strings.HasPrefix(rest, "[") {
			return rest, true
		}
	}
	return "", false
}

func stripOptionalHTTPMethodPrefix(s string) (rest string, hasMethod bool) {
	for _, m := range [7]string{"GET ", "POST ", "PUT ", "PATCH ", "DELETE ", "HEAD ", "OPTIONS "} {
		if strings.HasPrefix(s, m) {
			return strings.TrimSpace(s[len(m):]), true
		}
	}
	return s, false
}

func looksLikeURLOrForm(trimmed string) bool {
	if trimmed == "" {
		return false
	}
	s, hasMethod := stripOptionalHTTPMethodPrefix(trimmed)
	if hasMethod {
		return strings.HasPrefix(s, "/") || strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
	}
	if strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
		return !strings.ContainsAny(trimmed, " \t\r\n")
	}
	if strings.IndexByte(trimmed, '=') > 0 && !strings.ContainsAny(trimmed, " \t\r\n") {
		eq := strings.IndexByte(trimmed, '=')
		return isValidInboundKVKey(trimmed[:eq])
	}
	return false
}

func indexURLPathSegments(urlStr string, emit func(val string) bool) {
	s, _ := stripOptionalHTTPMethodPrefix(urlStr)
	if q := strings.IndexByte(s, '?'); q >= 0 {
		s = s[:q]
	}
	if frag := strings.IndexByte(s, '#'); frag >= 0 {
		s = s[:frag]
	}
	if strings.HasPrefix(s, "http://") {
		s = s[len("http://"):]
		if slash := strings.IndexByte(s, '/'); slash >= 0 {
			s = s[slash:]
		} else {
			return
		}
	} else if strings.HasPrefix(s, "https://") {
		s = s[len("https://"):]
		if slash := strings.IndexByte(s, '/'); slash >= 0 {
			s = s[slash:]
		} else {
			return
		}
	}
	if !strings.HasPrefix(s, "/") {
		return
	}
	for start := 1; start < len(s); {
		end := start
		for end < len(s) && s[end] != '/' {
			end++
		}
		if end > start {
			seg := s[start:end]
			if unesc, err := url.PathUnescape(seg); err == nil && unesc != "" {
				seg = unesc
			}
			if !emit(seg) {
				return
			}
		}
		start = end + 1
	}
}

func looksLikeSQLWithQuotedLiterals(trimmed string) bool {
	if strings.IndexByte(trimmed, '\'') < 0 {
		return false
	}
	up := trimmed
	if len(up) > 16 {
		up = up[:16]
	}
	for _, kw := range [5]string{"INSERT ", "UPDATE ", "SELECT ", "DELETE ", "REPLACE "} {
		if len(up) >= len(kw) && strings.EqualFold(up[:len(kw)], kw) {
			return true
		}
	}
	return false
}

func extractSQLSingleQuotedLiterals(text string, emit func(val string) bool) bool {
	found := false
	for i := 0; i < len(text); i++ {
		if text[i] != '\'' {
			continue
		}
		j := i + 1
		hasEscaped := false
		for j < len(text) {
			if text[j] == '\'' {
				if j+1 < len(text) && text[j+1] == '\'' {
					hasEscaped = true
					j += 2
					continue
				}
				break
			}
			j++
		}
		if j >= len(text) {
			break
		}
		lit := text[i+1 : j]
		if hasEscaped {
			lit = strings.ReplaceAll(lit, "''", "'")
		}
		found = true
		if !emit(lit) {
			return true
		}
		i = j
	}
	return found
}

func (s *KnownSet) addPhraseLeavesFromText(text string, isInbound, isAnswer, isRequest bool) {
	if s == nil || s.frozen.Load() || text == "" {
		return
	}
	emitted := 0
	emitLeaf := func(v string) bool {
		if emitted >= maxPhraseLeavesPerText {
			return false
		}
		trimmed := trimASCIIWhitespace(v)
		if len(trimmed) == 0 || len(trimmed) > MaxGeneratedPhraseLen {
			return true
		}
		emitted++
		s.addPhraseAndWords(trimmed, isInbound, isAnswer, isRequest)
		return emitted < maxPhraseLeavesPerText
	}

	trimmed := trimASCIIWhitespace(text)
	if trimmed == "" {
		return
	}

	// 1. Keploy MongoDB OP_MSG SectionSingle envelopes: unwrap the embedded
	// JSON object/array and decode string leaves only (never indexing
	// "SectionSingle", "cursor", "firstBatch", or document keys).
	if mongoJSON, ok := unwrapMongoSectionJSON(trimmed); ok {
		if decodePhraseJSONLeaves(mongoJSON, emitLeaf) {
			return
		}
	}

	// 2. JSON objects or arrays (including > 64 KiB JSON via bounded
	// io.LimitReader and 0-string-leaf JSON like {"table":1,"chair":2}): walk
	// string values only, skipping JSON object keys, and NEVER fall through to
	// KV or raw text on valid JSON.
	if len(trimmed) >= 2 && (trimmed[0] == '{' || trimmed[0] == '[') {
		if decodePhraseJSONLeaves(trimmed, emitLeaf) {
			return
		}
	}

	if len(trimmed) > maxPhraseTextScanBytes {
		trimmed = trimmed[:maxPhraseTextScanBytes]
	}

	// 3. URLs and pure form-urlencoded / query strings: index URL path
	// segments before '?' AND unescaped query/form values (never keys).
	if looksLikeURLOrForm(trimmed) {
		indexURLPathSegments(trimmed, emitLeaf)
		if strings.IndexByte(trimmed, '=') >= 0 {
			extractInboundKVFieldValues(trimmed, func(_, val string) bool {
				if unesc, err := url.QueryUnescape(val); err == nil && unesc != "" {
					val = unesc
				}
				return emitLeaf(val)
			})
		}
		return
	}

	// 4. Raw SQL statements with single-quoted literals (e.g. MySQL COM_QUERY
	// INSERT INTO t(name) VALUES ('Other Desk Lamp')): extract literal values
	// only so SQL keywords/table names do not poison phrase words.
	if looksLikeSQLWithQuotedLiterals(trimmed) && extractSQLSingleQuotedLiterals(trimmed, emitLeaf) {
		return
	}

	// 5. Prose or mixed text containing '=' (e.g. "User Alice Smith (id=42)"):
	// extract KV values without discarding surrounding text words.
	if strings.IndexByte(trimmed, '=') >= 0 {
		extractInboundKVFieldValues(trimmed, func(_, val string) bool {
			if unesc, err := url.QueryUnescape(val); err == nil && unesc != "" {
				val = unesc
			}
			return emitLeaf(val)
		})
	}

	// 6. Raw plain text fallback: index bounded Unicode letter runs (>= 3
	// letters) and whole trimmed text if short.
	if len(trimmed) <= MaxGeneratedPhraseLen {
		emitLeaf(trimmed)
		return
	}
	if !isInbound && isSkippedAnswerDateScalar(trimmed) {
		return
	}
	var bit uint8
	switch {
	case isInbound:
		bit = originBitOutside | originBitInbound
	case isAnswer:
		bit = originBitOutside | originBitRecorded
	case isRequest:
		bit = originBitRecorded
	default:
		return
	}
	wordsAdded := 0
	s.mu.Lock()
	if !s.frozen.Load() {
		visitUnicodeLetterRuns(trimmed, MinGeneratedPhraseKnownWordLetters, func(w string) {
			if wordsAdded >= maxPhraseLeavesPerText {
				return
			}
			if !isInbound && isSkippedAnswerDateWord(w) {
				return
			}
			if wh, ok := hashUnicodeLower(w); ok {
				s.addPhraseWordHashLocked(wh, bit)
				wordsAdded++
			}
		})
	}
	s.mu.Unlock()
}

func (s *KnownSet) isPhraseWordOutsideMutableLocked(h uint64) bool {
	if s.phraseWordFlags[h]&originBitOutside != 0 {
		return true
	}
	respOrd, hasResp := s.phraseWordFirstResp[h]
	if !hasResp {
		return false
	}
	reqOrd, hasReq := s.phraseWordFirstReq[h]
	return !hasReq || respOrd < reqOrd
}

func (s *KnownSet) mergePhraseWordsLocked(reqSet, respSet *KnownSet, reqOrder, respOrder int64) {
	var reqPW map[uint64]uint8
	if reqSet != nil {
		reqPW = reqSet.phraseWordFlags
		if len(reqPW) > 0 {
			if s.phraseWordFlags == nil {
				s.phraseWordFlags = make(map[uint64]uint8, len(reqPW))
			}
			if s.phraseWordFirstReq == nil {
				s.phraseWordFirstReq = make(map[uint64]int64, len(reqPW))
			}
			for h := range reqPW {
				s.phraseWordFlags[h] |= originBitRecorded
				if prev, exists := s.phraseWordFirstReq[h]; !exists || reqOrder < prev {
					s.phraseWordFirstReq[h] = reqOrder
				}
			}
		}
		if len(reqSet.recordedPhrases) > 0 {
			if s.recordedPhrases == nil {
				s.recordedPhrases = make(map[uint64]struct{}, len(reqSet.recordedPhrases))
			}
			for h := range reqSet.recordedPhrases {
				s.recordedPhrases[h] = struct{}{}
			}
		}
	}
	if respSet != nil {
		if len(respSet.recordedPhrases) > 0 {
			if s.recordedPhrases == nil {
				s.recordedPhrases = make(map[uint64]struct{}, len(respSet.recordedPhrases))
			}
			for h := range respSet.recordedPhrases {
				s.recordedPhrases[h] = struct{}{}
			}
		}
		if len(respSet.phraseWordFlags) > 0 {
			if s.phraseWordFlags == nil {
				s.phraseWordFlags = make(map[uint64]uint8, len(respSet.phraseWordFlags))
			}
			for h, f := range respSet.phraseWordFlags {
				s.phraseWordFlags[h] |= originBitRecorded
				if _, echoed := reqPW[h]; echoed {
					continue
				}
				if f&originBitOutside != 0 {
					if s.phraseWordFirstResp == nil {
						s.phraseWordFirstResp = make(map[uint64]int64, len(respSet.phraseWordFlags))
					}
					if prev, exists := s.phraseWordFirstResp[h]; !exists || respOrder < prev {
						s.phraseWordFirstResp[h] = respOrder
					}
				}
			}
		}
	}
}

func (s *KnownSet) freezePhraseWordsLocked() {
	var outsidePW []uint64
	if len(s.phraseWordFlags) > 0 {
		outsidePW = make([]uint64, 0, len(s.phraseWordFlags))
		for h := range s.phraseWordFlags {
			if s.isPhraseWordOutsideMutableLocked(h) {
				outsidePW = append(outsidePW, h)
			}
		}
	}
	var recPhrases []uint64
	if len(s.recordedPhrases) > 0 {
		recPhrases = make([]uint64, 0, len(s.recordedPhrases))
		for h := range s.recordedPhrases {
			recPhrases = append(recPhrases, h)
		}
	}
	s.phraseWordFlags = nil
	s.phraseWordFirstReq = nil
	s.phraseWordFirstResp = nil
	s.recordedPhrases = nil
	slices.Sort(outsidePW)
	slices.Sort(recPhrases)
	s.outsidePhraseWordHashes = outsidePW
	s.recordedPhraseHashes = recPhrases
}

// HasOutsideWordOrPhrase reports whether v (trimmed and Unicode-lowercased)
// appeared as a whole leaf value or as a 3+-letter word in the open test's
// inbound request or in an earlier non-echoed recorded answer. Zero heap
// allocations on both ASCII and Unicode inputs.
func (s *KnownSet) HasOutsideWordOrPhrase(v string) bool {
	if s == nil {
		return false
	}
	h, ok := hashUnicodeLower(v)
	if !ok {
		return false
	}
	if s.frozen.Load() {
		return containsSortedUint64(s.outsidePhraseWordHashes, h)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		return containsSortedUint64(s.outsidePhraseWordHashes, h)
	}
	return s.isPhraseWordOutsideMutableLocked(h)
}

// HasRecordedPhrase reports whether v (trimmed and Unicode-lowercased)
// appeared as a whole leaf value in any recorded mock (request or answer,
// including token-indexed protocols such as MongoDB and SQL). Zero heap
// allocations.
func (s *KnownSet) HasRecordedPhrase(v string) bool {
	if s == nil {
		return false
	}
	h, ok := hashUnicodeLower(v)
	if !ok {
		return false
	}
	if s.frozen.Load() {
		return containsSortedUint64(s.recordedPhraseHashes, h)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		return containsSortedUint64(s.recordedPhraseHashes, h)
	}
	_, exists := s.recordedPhrases[h]
	return exists
}

func sortedUint64SlicesIntersect(a, b []uint64) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	// When one slice is much smaller than the other (e.g. 8 inbound words vs
	// 2,000 recorded phrase hashes), binary search the larger slice for each
	// element of the smaller slice: O(min(|a|,|b|) * log max(|a|,|b|)).
	if len(a) > len(b) {
		a, b = b, a
	}
	if len(a)*8 < len(b) {
		for _, h := range a {
			if containsSortedUint64(b, h) {
				return true
			}
		}
		return false
	}
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] < b[j]:
			i++
		case b[j] < a[i]:
			j++
		default:
			return true
		}
	}
	return false
}

// AnyOutsideWordOrPhraseIn reports whether any hash in sortedHashes (produced
// by hashUnicodeLower and sorted ascending) matches an outside word or phrase
// in s. Runs in O(min(|s|, |sortedHashes|) * log max) with zero allocations
// when s is frozen.
func (s *KnownSet) AnyOutsideWordOrPhraseIn(sortedHashes []uint64) bool {
	if s == nil || len(sortedHashes) == 0 {
		return false
	}
	if s.frozen.Load() {
		return sortedUint64SlicesIntersect(s.outsidePhraseWordHashes, sortedHashes)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		return sortedUint64SlicesIntersect(s.outsidePhraseWordHashes, sortedHashes)
	}
	for _, h := range sortedHashes {
		if s.isPhraseWordOutsideMutableLocked(h) {
			return true
		}
	}
	return false
}

// -- Phrase validation & business-enum field guard --

func isDisallowedPhraseEnumFieldName(fieldName string) bool {
	s := strings.TrimSpace(fieldName)
	if s == "" {
		return true
	}
	leaf, ok := extractNumericCodeLeaf(s)
	if !ok || leaf == "" {
		leaf = leafFieldName(s)
	}
	last := lastIdentifierWord(leaf)
	if last == "" || isASCIIAllDigits(last) {
		return true
	}
	switch {
	case strings.EqualFold(last, "status"),
		strings.EqualFold(last, "state"),
		strings.EqualFold(last, "event"),
		strings.EqualFold(last, "action"),
		strings.EqualFold(last, "type"),
		strings.EqualFold(last, "category"),
		strings.EqualFold(last, "stage"),
		strings.EqualFold(last, "step"),
		strings.EqualFold(last, "reason"),
		strings.EqualFold(last, "role"),
		strings.EqualFold(last, "mode"),
		strings.EqualFold(last, "kind"),
		strings.EqualFold(last, "level"),
		strings.EqualFold(last, "priority"),
		strings.EqualFold(last, "phase"),
		strings.EqualFold(last, "outcome"),
		strings.EqualFold(last, "result"),
		strings.EqualFold(last, "decision"),
		strings.EqualFold(last, "error"),
		strings.EqualFold(last, "currency"),
		strings.EqualFold(last, "country"),
		strings.EqualFold(last, "region"),
		strings.EqualFold(last, "tier"),
		strings.EqualFold(last, "plan"),
		strings.EqualFold(last, "grade"),
		strings.EqualFold(last, "severity"):
		return true
	default:
		return false
	}
}

func countWordLetters(s string) (int, bool) {
	letters := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') {
				letters++
				i++
				continue
			}
			return 0, false
		}
		r, sz := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && sz == 1 {
			return 0, false
		}
		if !unicode.IsLetter(r) {
			return 0, false
		}
		letters++
		i += sz
	}
	return letters, letters > 0
}

// visitPhraseWordTokens validates a single space-delimited word of a generated
// phrase (either one plain alphabetic word or letter runs joined by single
// internal '-', '\'', or typographic '\u2019' characters such as "Eco-Friendly"
// or "O'Brien") and invokes onWord for the whole word (when >= 3 letters) and
// each internal letter run (when >= 3 letters). Returns the longest contiguous
// letter run (so "A-B-C" returns 1, not 3). Note: isPlainAlphaWord rejects
// combining marks (matching main). Zero heap allocations.
func visitPhraseWordTokens(word string, onWord func(tok string) bool) (maxContigLetters int, ok bool) {
	if len(word) == 0 {
		return 0, false
	}
	hasSep := false
	totalLetters := 0
	segStart := 0
	for i := 0; i <= len(word); {
		isEnd := i == len(word)
		sepLen := 0
		if !isEnd {
			if word[i] == '-' || word[i] == '\'' {
				sepLen = 1
			} else if word[i] >= utf8.RuneSelf {
				r, sz := utf8.DecodeRuneInString(word[i:])
				if r == '\u2019' {
					sepLen = sz
				} else {
					i += sz
					continue
				}
			} else {
				i++
				continue
			}
		}
		if sepLen > 0 {
			hasSep = true
		}
		seg := word[segStart:i]
		if len(seg) == 0 || !isPlainAlphaWord(seg) {
			return 0, false
		}
		segLetters, valid := countWordLetters(seg)
		if !valid {
			return 0, false
		}
		totalLetters += segLetters
		if segLetters > maxContigLetters {
			maxContigLetters = segLetters
		}
		if hasSep && segLetters >= MinGeneratedPhraseKnownWordLetters && onWord != nil {
			if !onWord(seg) {
				return 0, false
			}
		}
		if isEnd {
			break
		}
		i += sepLen
		segStart = i
	}
	if totalLetters >= MinGeneratedPhraseKnownWordLetters && onWord != nil {
		if !onWord(word) {
			return 0, false
		}
	}
	return maxContigLetters, totalLetters > 0
}

// visitGeneratedPhraseWords validates that s is a 2-to-4-word plain alphabetic
// phrase (no leading/trailing/double spaces, no control chars, no digits, no
// punctuation other than internal hyphen or ASCII/typographic apostrophe inside
// a word, at least one contiguous letter run of >= 3 Unicode letters) and
// invokes onWord for every word/subword with >= 3 Unicode letters. Returns
// false as soon as s is invalid or onWord returns false. Zero heap allocations.
func visitGeneratedPhraseWords(s string, onWord func(tok string) bool) bool {
	if len(s) < 4 || len(s) > MaxGeneratedPhraseLen || !utf8.ValidString(s) {
		return false
	}
	if s[0] == ' ' || s[len(s)-1] == ' ' {
		return false
	}

	wordCount := 0
	hasThreeLetterWord := false
	wordStart := 0
	for i := 0; i <= len(s); i++ {
		if i < len(s) {
			b := s[i]
			if b < 0x20 || b == 0x7f {
				return false
			}
			if b != ' ' {
				continue
			}
			if i == wordStart {
				return false
			}
		}
		wordCount++
		if wordCount > MaxGeneratedPhraseWords {
			return false
		}
		maxContig, ok := visitPhraseWordTokens(s[wordStart:i], onWord)
		if !ok {
			return false
		}
		if maxContig >= MinGeneratedPhraseKnownWordLetters {
			hasThreeLetterWord = true
		}
		wordStart = i + 1
	}
	return wordCount >= MinGeneratedPhraseWords && wordCount <= MaxGeneratedPhraseWords && hasThreeLetterWord
}

func isKnownPhraseWordFromOutside(opts Options, word string) bool {
	if opts.IsKnownWordOrPhrase != nil && opts.IsKnownWordOrPhrase(word) {
		return true
	}
	return isInboundFieldVal(opts, word)
}

func isDisqualifiedRecordedPhrase(opts Options, r string) bool {
	if isKnownPhraseWordFromOutside(opts, r) {
		return true
	}
	if opts.RecClearCount != nil && opts.RecClearCount(r) > 1 {
		return true
	}
	return !visitGeneratedPhraseWords(r, func(tok string) bool {
		return !isKnownPhraseWordFromOutside(opts, tok)
	})
}

func isDisqualifiedLivePhrase(opts Options, live string) bool {
	if opts.IsKnownWordOrPhrase != nil && opts.IsKnownWordOrPhrase(live) {
		return true
	}
	if opts.IsKnownRecordedPhrase != nil && opts.IsKnownRecordedPhrase(live) {
		return true
	}
	if callKnownFn(opts.IsKnownRecordedValue, live) || callKnownFn(opts.SeenClear, live) || isInboundFieldVal(opts, live) {
		return true
	}
	if opts.LiveClearCount != nil && opts.LiveClearCount(live) > 1 {
		return true
	}
	return !visitGeneratedPhraseWords(live, func(tok string) bool {
		return !isKnownPhraseWordFromOutside(opts, tok)
	})
}

func recordedPhraseLateHookHit(opts Options, r string, needInboundField bool) bool {
	if needInboundField && isInboundFieldVal(opts, r) {
		return true
	}
	return !visitGeneratedPhraseWords(r, func(tok string) bool {
		if needInboundField && isInboundFieldVal(opts, tok) {
			return false
		}
		return true
	})
}

// MatchGeneratedPhraseColumnVerdict evaluates whether a differing 2-to-4-word
// phrase in its own column on a write call qualifies as an app-generated name
// (e.g. "Blue Garden Chair") and therefore returns VerdictUnclear instead of
// VerdictDifferent.
//
// It returns (VerdictUnclear, GeneratedPhraseColumnReason) ONLY when ALL of
// the following hold:
//  1. isWrite is true (reads always return VerdictDifferent).
//  2. The origin index is complete (!opts.IndexIncomplete),
//     opts.IsKnownWordOrPhrase is non-nil (fails closed when nil so 3..5-char
//     and Unicode words from the request/answers are never skipped), and
//     opts.FieldName is not a denied digest/hash/IBAN field name.
//  3. There are at least MinGeneratedPhraseColumnRecordings (6) recordings of
//     this call; for 6..19 recordings, opts.FieldName must be non-empty,
//     non-positional, and not a business-enum/status/event field name (status,
//     state, event, action, type, category, stage, step, reason, role, etc.).
//  4. At least 90% of the recorded values are case-insensitively distinct
//     (repeats <= len/10; 0 repeats for 6..9 recordings).
//  5. Every recorded value AND live are valid 2-to-4-word plain alphabetic
//     phrases (length 4..256, zero digits, single-space separated, at least
//     one contiguous word of >= 3 Unicode letters).
//  6. None of the recorded values AND none of their words/subwords with >= 3
//     Unicode letters is known from the open test's inbound request or an
//     earlier non-echoed answer (opts.IsKnownWordOrPhrase, opts.IsKnownValue,
//     opts.IsInboundFieldValue). One known recorded value or word disables the
//     rule for the entire column.
//  7. live does not match any recorded value (case-insensitively), is not
//     known as a whole value (opts.IsKnownWordOrPhrase,
//     opts.IsKnownRecordedPhrase, opts.IsKnownValue,
//     opts.IsKnownRecordedValue, opts.SeenClear, opts.IsInboundFieldValue),
//     and none of its words/subwords with >= 3 Unicode letters is known from
//     the open test's request or an earlier answer.
//
// Otherwise it returns (VerdictDifferent, "").
//
// For hot loops across many writes or many tests, prefer
// PrepareGeneratedPhraseColumn once per staging set (with set-wide options),
// GeneratedPhraseColumn.ForTest per open test, and MatchLive per live write.
func MatchGeneratedPhraseColumnVerdict(isWrite bool, recordedValues []string, live string, opts Options) (Verdict, string) {
	if !isWrite || opts.IndexIncomplete || opts.IsKnownWordOrPhrase == nil || isDeniedRandomCodeFieldName(opts.FieldName) {
		return VerdictDifferent, ""
	}
	if len(recordedValues) < MinGeneratedPhraseColumnRecordings {
		return VerdictDifferent, ""
	}
	if len(recordedValues) < minUncheckedEnumPhraseRecordings && isDisallowedPhraseEnumFieldName(opts.FieldName) {
		return VerdictDifferent, ""
	}
	liveFoldH, liveFoldOK := hashUnicodeLower(live)
	if !liveFoldOK || isDisqualifiedLivePhrase(opts, live) {
		return VerdictDifferent, ""
	}

	maxRepeats := maxGeneratedPhraseRepeats(len(recordedValues))
	repeats := 0
	seenFolded := make(map[uint64]struct{}, len(recordedValues))

	for _, r := range recordedValues {
		rh, ok := hashUnicodeLower(r)
		if !ok || rh == liveFoldH {
			return VerdictDifferent, ""
		}
		if _, dup := seenFolded[rh]; dup {
			repeats++
			if repeats > maxRepeats {
				return VerdictDifferent, ""
			}
			// Even on a case-variant repeat, validate shape and exact hooks.
			if !visitGeneratedPhraseWords(r, nil) || (opts.RecClearCount != nil && opts.RecClearCount(r) > 1) {
				return VerdictDifferent, ""
			}
			continue
		}
		if isDisqualifiedRecordedPhrase(opts, r) {
			return VerdictDifferent, ""
		}
		seenFolded[rh] = struct{}{}
	}

	if len(seenFolded) < MinGeneratedPhraseColumnRecordings {
		return VerdictDifferent, ""
	}
	return VerdictUnclear, GeneratedPhraseColumnReason
}

// GeneratedPhraseColumn is an immutable, pre-validated summary of a single
// column's recorded 2-to-4-word phrases across all recordings of one call.
// Building it once via PrepareGeneratedPhraseColumn (set-wide) and specializing
// per open test via ForTest lets callers judge each live write via MatchLive
// in O(1) time and O(min(|inbound|, |recorded|)) per test across 2,000+ tests
// and 2,000+ recordings, with safe concurrent access across goroutines.
type GeneratedPhraseColumn struct {
	valid                bool
	recCount             int
	recordedFolded       map[uint64]struct{}
	outsideCheckHashes   []uint64
	recorded             []string
	checkedInboundField  bool
	checkedRecClearCount bool
	prepFieldName        string
}

// PrepareGeneratedPhraseColumn validates recordedValues once against all
// recorded-side rules of MatchGeneratedPhraseColumnVerdict and returns an
// immutable GeneratedPhraseColumn.
//
// Pass opts.FieldName and opts.IsKnownWordOrPhrase (e.g. setIdx.HasOutsideWordOrPhrase
// for set-wide preparation reused across tests via ForTest, or the open test's
// combined DynamicValOptions for single-test use). Fails closed (Valid()==false)
// when opts.IsKnownWordOrPhrase is nil or opts.IndexIncomplete is true.
func PrepareGeneratedPhraseColumn(recordedValues []string, opts Options) GeneratedPhraseColumn {
	if opts.IndexIncomplete || opts.IsKnownWordOrPhrase == nil || isDeniedRandomCodeFieldName(opts.FieldName) {
		return GeneratedPhraseColumn{}
	}
	if len(recordedValues) < MinGeneratedPhraseColumnRecordings {
		return GeneratedPhraseColumn{}
	}
	if len(recordedValues) < minUncheckedEnumPhraseRecordings && isDisallowedPhraseEnumFieldName(opts.FieldName) {
		return GeneratedPhraseColumn{}
	}
	if !visitGeneratedPhraseWords(recordedValues[0], nil) {
		return GeneratedPhraseColumn{}
	}

	maxRepeats := maxGeneratedPhraseRepeats(len(recordedValues))
	repeats := 0
	folded := make(map[uint64]struct{}, len(recordedValues))
	hashSet := make(map[uint64]struct{}, len(recordedValues)*2)
	uniqueRec := make([]string, 0, len(recordedValues))

	for _, r := range recordedValues {
		rh, ok := hashUnicodeLower(r)
		if !ok {
			return GeneratedPhraseColumn{}
		}
		if _, dup := folded[rh]; dup {
			repeats++
			if repeats > maxRepeats {
				return GeneratedPhraseColumn{}
			}
			if !visitGeneratedPhraseWords(r, nil) || (opts.RecClearCount != nil && opts.RecClearCount(r) > 1) {
				return GeneratedPhraseColumn{}
			}
			continue
		}
		if isDisqualifiedRecordedPhrase(opts, r) {
			return GeneratedPhraseColumn{}
		}
		folded[rh] = struct{}{}
		hashSet[rh] = struct{}{}
		uniqueRec = append(uniqueRec, r)
		visitGeneratedPhraseWords(r, func(tok string) bool {
			if wh, ok := hashUnicodeLower(tok); ok {
				hashSet[wh] = struct{}{}
			}
			return true
		})
	}

	if len(folded) < MinGeneratedPhraseColumnRecordings {
		return GeneratedPhraseColumn{}
	}

	outsideHashes := make([]uint64, 0, len(hashSet))
	for h := range hashSet {
		outsideHashes = append(outsideHashes, h)
	}
	slices.Sort(outsideHashes)

	return GeneratedPhraseColumn{
		valid:                true,
		recCount:             len(recordedValues),
		recordedFolded:       folded,
		outsideCheckHashes:   outsideHashes,
		recorded:             uniqueRec,
		checkedInboundField:  opts.FieldName != "" && opts.IsInboundFieldValue != nil,
		checkedRecClearCount: opts.RecClearCount != nil,
		prepFieldName:        opts.FieldName,
	}
}

// Valid reports whether the recorded column satisfied all recorded-side
// preconditions for generated-phrase matching.
func (c GeneratedPhraseColumn) Valid() bool {
	return c.valid
}

// ForTest specializes a set-wide prepared GeneratedPhraseColumn for one open
// test's Options. When testOpts.AnyKnownWordOrPhraseIn is wired (default in
// DynamicValOptions, covering both outsidePhraseWordHashes and outsideHashes),
// it checks all recorded phrases and >=3-letter words against the open test's
// inbound index in O(min(|inbound|, |recorded|)) with zero allocations,
// avoiding O(T*N) re-preparation across thousands of tests.
func (c GeneratedPhraseColumn) ForTest(testOpts Options) GeneratedPhraseColumn {
	if !c.valid || testOpts.IndexIncomplete || testOpts.IsKnownWordOrPhrase == nil {
		return GeneratedPhraseColumn{}
	}
	if testOpts.FieldName != c.prepFieldName {
		if testOpts.FieldName != "" && isDeniedRandomCodeFieldName(testOpts.FieldName) {
			return GeneratedPhraseColumn{}
		}
		if c.recCount < minUncheckedEnumPhraseRecordings && isDisallowedPhraseEnumFieldName(testOpts.FieldName) {
			return GeneratedPhraseColumn{}
		}
	}
	if testOpts.AnyKnownWordOrPhraseIn != nil {
		if testOpts.AnyKnownWordOrPhraseIn(c.outsideCheckHashes) {
			return GeneratedPhraseColumn{}
		}
		if testOpts.FieldName != "" && testOpts.IsInboundFieldValue != nil {
			for _, r := range c.recorded {
				if recordedPhraseLateHookHit(testOpts, r, true) {
					return GeneratedPhraseColumn{}
				}
			}
		}
		if testOpts.RecClearCount != nil {
			for _, r := range c.recorded {
				if testOpts.RecClearCount(r) > 1 {
					return GeneratedPhraseColumn{}
				}
			}
		}
		out := c
		out.prepFieldName = testOpts.FieldName
		out.checkedInboundField = testOpts.FieldName != "" && testOpts.IsInboundFieldValue != nil
		out.checkedRecClearCount = testOpts.RecClearCount != nil
		return out
	}
	for _, r := range c.recorded {
		if isDisqualifiedRecordedPhrase(testOpts, r) {
			return GeneratedPhraseColumn{}
		}
	}
	out := c
	out.prepFieldName = testOpts.FieldName
	out.checkedInboundField = testOpts.FieldName != "" && testOpts.IsInboundFieldValue != nil
	out.checkedRecClearCount = testOpts.RecClearCount != nil
	return out
}

// MatchLive checks a single live value against a prepared
// GeneratedPhraseColumn. It enforces identical semantics to
// MatchGeneratedPhraseColumnVerdict for the open test opts it was prepared
// (or specialized via ForTest) with, and is safe for concurrent use from
// multiple goroutines. If late hooks (IsKnownValue, IsInboundFieldValue, or
// RecClearCount) were omitted at Prepare time and supplied at MatchLive time,
// MatchLive verifies both whole recorded phrases and >=3-letter words against
// them rather than silently skipping the check.
func (c GeneratedPhraseColumn) MatchLive(isWrite bool, live string, opts Options) (Verdict, string) {
	if !c.valid || !isWrite || opts.IndexIncomplete || opts.IsKnownWordOrPhrase == nil {
		return VerdictDifferent, ""
	}
	if opts.FieldName != c.prepFieldName {
		if opts.FieldName != "" && isDeniedRandomCodeFieldName(opts.FieldName) {
			return VerdictDifferent, ""
		}
		if c.recCount < minUncheckedEnumPhraseRecordings && isDisallowedPhraseEnumFieldName(opts.FieldName) {
			return VerdictDifferent, ""
		}
	}
	liveFoldH, liveFoldOK := hashUnicodeLower(live)
	if !liveFoldOK {
		return VerdictDifferent, ""
	}
	if _, inRecorded := c.recordedFolded[liveFoldH]; inRecorded {
		return VerdictDifferent, ""
	}
	if isDisqualifiedLivePhrase(opts, live) {
		return VerdictDifferent, ""
	}

	needInboundField := opts.FieldName != "" && opts.IsInboundFieldValue != nil &&
		(!c.checkedInboundField || opts.FieldName != c.prepFieldName)
	needRecClear := !c.checkedRecClearCount && opts.RecClearCount != nil
	if needInboundField || needRecClear {
		for _, r := range c.recorded {
			if needInboundField && recordedPhraseLateHookHit(opts, r, true) {
				return VerdictDifferent, ""
			}
			if needRecClear && opts.RecClearCount(r) > 1 {
				return VerdictDifferent, ""
			}
		}
	}

	return VerdictUnclear, GeneratedPhraseColumnReason
}
