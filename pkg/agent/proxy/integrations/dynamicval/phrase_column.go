package dynamicval

import (
	"encoding/json"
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
	// empty field names and known business-enum/status/event field names stay
	// refused so 6-19 fixed status phrases ("Order Created".."Refund Issued")
	// are never promoted to VerdictUnclear.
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
	skipWhole := !isInbound && isKnownSetSkippedDate(trimmed)

	s.mu.Lock()
	if !s.frozen.Load() {
		if wholeOK && !skipWhole {
			s.addPhraseWordHashLocked(wholeH, bit)
			if isAnswer || isRequest {
				s.addRecordedPhraseHashLocked(wholeH)
			}
		}
		visitUnicodeLetterRuns(trimmed, MinGeneratedPhraseKnownWordLetters, func(w string) {
			if !isInbound && isKnownSetSkippedDate(w) {
				return
			}
			if wh, ok := hashUnicodeLower(w); ok {
				s.addPhraseWordHashLocked(wh, bit)
			}
		})
	}
	s.mu.Unlock()
}

func walkPhraseJSONLeaves(dec *json.Decoder, depth int, emit func(val string) bool) bool {
	if depth > maxInboundFieldJSONDepth {
		return skipInboundJSONValue(dec)
	}
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			for dec.More() {
				// Skip JSON object keys so schema field names (e.g. "table",
				// "title", "chair") never poison phrase words.
				if _, kerr := dec.Token(); kerr != nil {
					return false
				}
				if !walkPhraseJSONLeaves(dec, depth+1, emit) {
					return false
				}
			}
			if _, err := dec.Token(); err != nil {
				return false
			}
		case '[':
			for dec.More() {
				if !walkPhraseJSONLeaves(dec, depth+1, emit) {
					return false
				}
			}
			if _, err := dec.Token(); err != nil {
				return false
			}
		}
	case string:
		if t != "" {
			if !emit(t) {
				return false
			}
		}
	}
	return true
}

func (s *KnownSet) addPhraseLeavesFromText(text string, isInbound, isAnswer, isRequest bool) {
	if s == nil || s.frozen.Load() || text == "" {
		return
	}
	if len(text) > maxPhraseTextScanBytes {
		text = text[:maxPhraseTextScanBytes]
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

	// 1. JSON objects or arrays (including top-level string arrays and MongoDB
	// JSON/BSON documents): walk string values only, skipping JSON keys.
	trimmed := trimASCIIWhitespace(text)
	if len(trimmed) >= 2 &&
		((trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}') ||
			(trimmed[0] == '[' && trimmed[len(trimmed)-1] == ']')) {
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		if walkPhraseJSONLeaves(dec, 0, emitLeaf) && emitted > 0 {
			return
		}
	}

	// 2. URL query strings / form-encoded / key=value text: extract values only.
	if strings.IndexByte(text, '=') >= 0 {
		foundKV := false
		extractInboundKVFieldValues(text, func(_, val string) bool {
			foundKV = true
			if unesc, err := url.QueryUnescape(val); err == nil && unesc != "" {
				val = unesc
			}
			return emitLeaf(val)
		})
		if foundKV {
			return
		}
	}

	// 3. Raw plain text fallback: index bounded Unicode letter runs (>= 3
	// letters) and whole trimmed text if short.
	if len(trimmed) <= MaxGeneratedPhraseLen {
		emitLeaf(trimmed)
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
		visitUnicodeLetterRuns(text, MinGeneratedPhraseKnownWordLetters, func(w string) {
			if wordsAdded >= maxPhraseLeavesPerText {
				return
			}
			if !isInbound && isKnownSetSkippedDate(w) {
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

func (s *KnownSet) mergeOutsidePhraseWordsFrom(other *KnownSet) {
	if s == nil || s.frozen.Load() || other == nil {
		return
	}
	var src []uint64
	if other.frozen.Load() {
		src = other.outsidePhraseWordHashes
	} else {
		other.mu.RLock()
		if other.frozen.Load() {
			src = other.outsidePhraseWordHashes
		} else if len(other.phraseWordFlags) > 0 {
			src = make([]uint64, 0, len(other.phraseWordFlags))
			for h := range other.phraseWordFlags {
				if other.isPhraseWordOutsideMutableLocked(h) {
					src = append(src, h)
				}
			}
		}
		other.mu.RUnlock()
	}
	if len(src) == 0 {
		return
	}
	s.mu.Lock()
	if !s.frozen.Load() {
		if s.phraseWordFlags == nil {
			s.phraseWordFlags = make(map[uint64]uint8, len(src))
		}
		for _, h := range src {
			s.phraseWordFlags[h] |= originBitOutside | originBitInbound
		}
	}
	s.mu.Unlock()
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
// including token-indexed protocols such as MongoDB). Zero heap allocations.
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
	if last == "" {
		return false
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
// each internal letter run (when >= 3 letters). Note: isPlainAlphaWord rejects
// combining marks (matching main). Zero heap allocations.
func visitPhraseWordTokens(word string, onWord func(tok string) bool) (maxSubLetters int, ok bool) {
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
		if segLetters > maxSubLetters {
			maxSubLetters = segLetters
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
	if totalLetters > maxSubLetters {
		maxSubLetters = totalLetters
	}
	return maxSubLetters, totalLetters > 0
}

// visitGeneratedPhraseWords validates that s is a 2-to-4-word plain alphabetic
// phrase (no leading/trailing/double spaces, no control chars, no digits, no
// punctuation other than internal hyphen or ASCII/typographic apostrophe inside
// a word, at least one word with >= 3 Unicode letters) and invokes onWord for
// every word/subword with >= 3 Unicode letters. Returns false as soon as s is
// invalid or onWord returns false. Performs zero heap allocations.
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
		maxLetters, ok := visitPhraseWordTokens(s[wordStart:i], onWord)
		if !ok {
			return false
		}
		if maxLetters >= MinGeneratedPhraseKnownWordLetters {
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
	return isKnownRec(opts, word) || isInboundFieldVal(opts, word)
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
	if isKnownLive(opts, live) || isInboundFieldVal(opts, live) {
		return true
	}
	if opts.LiveClearCount != nil && opts.LiveClearCount(live) > 1 {
		return true
	}
	return !visitGeneratedPhraseWords(live, func(tok string) bool {
		return !isKnownPhraseWordFromOutside(opts, tok)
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
//     this call; for 6..19 recordings, opts.FieldName must be non-empty and
//     not a business-enum/status/event field name (status, state, event,
//     action, type, category, stage, step, reason, role, etc.).
//  4. At least 90% of the recorded values are distinct (repeats <= len/10;
//     0 repeats for 6..9 recordings) and at least 6 are case-insensitively
//     distinct.
//  5. Every recorded value AND live are valid 2-to-4-word plain alphabetic
//     phrases (length 4..256, zero digits, single-space separated, at least
//     one word with >= 3 Unicode letters).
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
	var seen map[string]struct{}
	if len(recordedValues) > 16 || maxRepeats > 0 {
		seen = make(map[string]struct{}, len(recordedValues))
	}
	var fold foldDistinctCounter

	for i, r := range recordedValues {
		if r == live {
			return VerdictDifferent, ""
		}
		if rh, ok := hashUnicodeLower(r); ok && rh == liveFoldH {
			return VerdictDifferent, ""
		}
		if seen != nil {
			if _, dup := seen[r]; dup {
				repeats++
				if repeats > maxRepeats {
					return VerdictDifferent, ""
				}
				continue
			}
			if isDisqualifiedRecordedPhrase(opts, r) {
				return VerdictDifferent, ""
			}
			seen[r] = struct{}{}
		} else {
			for j := 0; j < i; j++ {
				if recordedValues[j] == r {
					return VerdictDifferent, ""
				}
			}
			if isDisqualifiedRecordedPhrase(opts, r) {
				return VerdictDifferent, ""
			}
		}
		fold.add(r)
	}

	if fold.count < MinGeneratedPhraseColumnRecordings {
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
	valid              bool
	recCount           int
	recordedFolded     map[uint64]struct{}
	outsideCheckHashes []uint64
	recorded           []string
	prepFieldName      string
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
	seen := make(map[string]struct{}, len(recordedValues))
	folded := make(map[uint64]struct{}, len(recordedValues))
	hashSet := make(map[uint64]struct{}, len(recordedValues)*2)
	uniqueRec := make([]string, 0, len(recordedValues))
	var fold foldDistinctCounter

	for _, r := range recordedValues {
		if _, dup := seen[r]; dup {
			repeats++
			if repeats > maxRepeats {
				return GeneratedPhraseColumn{}
			}
			continue
		}
		if isDisqualifiedRecordedPhrase(opts, r) {
			return GeneratedPhraseColumn{}
		}
		seen[r] = struct{}{}
		uniqueRec = append(uniqueRec, r)
		if rh, ok := hashUnicodeLower(r); ok {
			folded[rh] = struct{}{}
			hashSet[rh] = struct{}{}
		}
		visitGeneratedPhraseWords(r, func(tok string) bool {
			if wh, ok := hashUnicodeLower(tok); ok {
				hashSet[wh] = struct{}{}
			}
			return true
		})
		fold.add(r)
	}

	if fold.count < MinGeneratedPhraseColumnRecordings {
		return GeneratedPhraseColumn{}
	}

	outsideHashes := make([]uint64, 0, len(hashSet))
	for h := range hashSet {
		outsideHashes = append(outsideHashes, h)
	}
	slices.Sort(outsideHashes)

	return GeneratedPhraseColumn{
		valid:              true,
		recCount:           len(recordedValues),
		recordedFolded:     folded,
		outsideCheckHashes: outsideHashes,
		recorded:           uniqueRec,
		prepFieldName:      opts.FieldName,
	}
}

// Valid reports whether the recorded column satisfied all recorded-side
// preconditions for generated-phrase matching.
func (c GeneratedPhraseColumn) Valid() bool {
	return c.valid
}

// ForTest specializes a set-wide prepared GeneratedPhraseColumn for one open
// test's Options. When testOpts.AnyKnownWordOrPhraseIn is wired (default in
// DynamicValOptions), it checks all recorded phrases and >=3-letter words
// against the open test's inbound index in O(min(|inbound|, |recorded|)) with
// zero allocations, avoiding O(T*N) re-preparation across thousands of tests.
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
				if isInboundFieldVal(testOpts, r) {
					return GeneratedPhraseColumn{}
				}
				disq := !visitGeneratedPhraseWords(r, func(tok string) bool {
					return !isInboundFieldVal(testOpts, tok)
				})
				if disq {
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
		return out
	}
	for _, r := range c.recorded {
		if isDisqualifiedRecordedPhrase(testOpts, r) {
			return GeneratedPhraseColumn{}
		}
	}
	out := c
	out.prepFieldName = testOpts.FieldName
	return out
}

// MatchLive checks a single live value against a prepared
// GeneratedPhraseColumn. It enforces identical semantics to
// MatchGeneratedPhraseColumnVerdict for the open test opts it was prepared
// (or specialized via ForTest) with, and is safe for concurrent use from
// multiple goroutines.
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
	return VerdictUnclear, GeneratedPhraseColumnReason
}
