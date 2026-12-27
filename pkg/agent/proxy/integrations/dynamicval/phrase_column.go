package dynamicval

import (
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"time"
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

	maxPhraseTextScanBytes    = 64 * 1024
	maxPhraseLeavesPerText    = 512
	maxPhraseWordsPerText     = 2048
	maxPhraseDecodeInputBytes = maxDecodeInputBytes + len("Authorization: Bearer ")

	phraseCutReasonTextSize    = "text exceeded 64 KiB"
	phraseCutReasonLeafLimit   = "more than 512 strings in text"
	phraseCutReasonWordLimit   = "more than 2048 words in long text"
	phraseCutReasonJSONDepth   = "JSON depth exceeded 8"
	phraseCutReasonJSONSyntax  = "invalid JSON syntax"
	phraseCutReasonFormEscape  = "malformed form escape"
	phraseCutReasonSkippedBody = "skipped or undecodable body"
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

func hasASCIIDigit(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			return true
		}
	}
	return false
}

func isSkippedAnswerDateScalar(s string) bool {
	if len(s) > maxTimestampLen {
		return false
	}
	if isSkippedAnswerDateWord(s) {
		return true
	}
	if !hasASCIIDigit(s) {
		return false
	}
	return isDateOrTimestampOnlyScalar(s)
}

func isSkippedAnswerDateWord(w string) bool {
	n := len(w)
	if n < 3 || n > 9 {
		return false
	}
	var buf [9]byte
	for i := 0; i < n; i++ {
		c := w[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		} else if c < 'a' || c > 'z' {
			return false
		}
		buf[i] = c
	}
	switch string(buf[:n]) {
	case "jan", "feb", "mar", "apr", "may", "jun",
		"jul", "aug", "sep", "oct", "nov", "dec",
		"january", "february", "march", "april", "june", "july",
		"august", "september", "october", "november", "december",
		"sun", "mon", "tue", "wed", "thu", "fri", "sat",
		"sunday", "monday", "tuesday", "wednesday", "thursday", "friday", "saturday":
		return true
	}
	return false
}

// -- KnownSet short-word & whole-phrase index (isolated from FromOutside) --

func (s *KnownSet) addPhraseWordHashLocked(h uint64, bit uint8) {
	if s.phraseWordFlags == nil {
		s.phraseWordFlags = make(map[uint64]uint8)
	}
	s.phraseWordFlags[h] |= bit
}

func phraseOriginBit(isInbound, isAnswer, isRequest bool) uint8 {
	switch {
	case isInbound:
		return originBitOutside | originBitInbound
	case isAnswer:
		return originBitOutside | originBitRecorded
	case isRequest:
		return originBitRecorded
	default:
		return 0
	}
}

type phraseHashBatch struct {
	words  [32]uint64
	recs   [8]uint64
	seen   [32]uint64
	nw     int
	nr     int
	bit    uint8
	locked bool
}

func (b *phraseHashBatch) flushLocked(s *KnownSet) {
	if b.nw == 0 && b.nr == 0 {
		return
	}
	if !s.frozen.Load() {
		if b.nw > 0 {
			if s.phraseWordFlags == nil {
				s.phraseWordFlags = make(map[uint64]uint8, b.nw)
			}
			for i := 0; i < b.nw; i++ {
				s.phraseWordFlags[b.words[i]] |= b.bit
			}
		}
		if b.nr > 0 {
			if s.recordedPhrases == nil {
				s.recordedPhrases = make(map[uint64]struct{}, b.nr)
			}
			for i := 0; i < b.nr; i++ {
				s.recordedPhrases[b.recs[i]] = struct{}{}
			}
		}
	}
	b.nw = 0
	b.nr = 0
}

func (b *phraseHashBatch) flush(s *KnownSet) {
	if b.nw == 0 && b.nr == 0 {
		return
	}
	if b.locked {
		b.flushLocked(s)
		return
	}
	s.mu.Lock()
	b.flushLocked(s)
	s.mu.Unlock()
}

func (b *phraseHashBatch) addWord(s *KnownSet, h uint64) {
	if h != 0 {
		slot := h & 31
		if b.seen[slot] == h {
			return
		}
		b.seen[slot] = h
	}
	b.words[b.nw] = h
	b.nw++
	if b.nw == len(b.words) {
		b.flush(s)
	}
}

func (b *phraseHashBatch) addRec(s *KnownSet, h uint64) {
	b.recs[b.nr] = h
	b.nr++
	if b.nr == len(b.recs) {
		b.flush(s)
	}
}

// isWholePhraseCandidate reports whether trimmed can ever be queried as a
// whole generated phrase: 4..256 bytes, contains at least one ASCII space,
// zero ASCII digits, valid UTF-8, and 2..4 plain alphabetic words.
func isWholePhraseCandidate(trimmed string) bool {
	if len(trimmed) < 4 || len(trimmed) > MaxGeneratedPhraseLen {
		return false
	}
	if strings.IndexByte(trimmed, ' ') < 0 {
		return false
	}
	return visitGeneratedPhraseWords(trimmed, nil)
}

func isShortCompoundPhraseWord(trimmed string) bool {
	if len(trimmed) < 4 || len(trimmed) > 48 || strings.IndexByte(trimmed, ' ') >= 0 {
		return false
	}
	if strings.IndexByte(trimmed, '-') < 0 && strings.IndexByte(trimmed, '\'') < 0 && !strings.ContainsRune(trimmed, '\u2019') {
		return false
	}
	maxContig, ok := visitPhraseWordTokens(trimmed, nil)
	return ok && maxContig < MinGeneratedPhraseKnownWordLetters
}

// isRandomTokenOrHexChunk reports whether an ASCII alphanumeric chunk that
// mixes letters and digits looks like a hex ID / UUID segment (>= 6 hex chars)
// or a long mixed alphanumeric token (>= 12 chars with >= 2 digits, such as
// ULID, KSUID, NanoID, or Base64/JWT signature) rather than a human word.
func isRandomTokenOrHexChunk(s string, wordStart, wordEnd int) bool {
	n := len(s)
	lo := wordStart
	for lo > 0 && isASCIIAlnumByte(s[lo-1]) {
		lo--
	}
	hi := wordEnd
	for hi < n && isASCIIAlnumByte(s[hi]) {
		hi++
	}
	chunkLen := hi - lo
	if chunkLen < 6 {
		return false
	}
	digits := 0
	allHex := true
	for i := lo; i < hi; i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			digits++
		} else if (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			allHex = false
		}
	}
	if digits == 0 {
		return false
	}
	return allHex || (chunkLen >= 12 && digits >= 2)
}

// indexPhraseScalarIntoBatch hashes a trimmed <=MaxGeneratedPhraseLen scalar's
// >=3-letter words and (only for whole-phrase candidates: 4..256 bytes, space,
// zero digits, 2..4 alphabetic words) its whole-string digest into batch. On
// pure ASCII strings it runs in a single zero-allocation pass. Falls back to
// Unicode rune decoding on any byte >= 0x80.
func (s *KnownSet) indexPhraseScalarIntoBatch(trimmed string, isInbound, isAnswer, isRequest bool, batch *phraseHashBatch) {
	if !isInbound && isSkippedAnswerDateScalar(trimmed) {
		return
	}
	wholeH := fnvOffset64
	wordH := fnvOffset64
	wordStart := -1
	wordLen := 0
	hasSpace := false
	hasDigit := false
	emittedWords := 0
	n := len(trimmed)
	for i := 0; i < n; i++ {
		c := trimmed[i]
		if c >= utf8.RuneSelf {
			s.indexPhraseScalarUnicodeIntoBatch(trimmed, isInbound, isAnswer, isRequest, batch)
			return
		}
		if c == ' ' {
			hasSpace = true
		} else if c >= '0' && c <= '9' {
			hasDigit = true
		}
		lc := c
		if lc >= 'A' && lc <= 'Z' {
			lc += 'a' - 'A'
		}
		wholeH ^= uint64(lc)
		wholeH *= fnvPrime64
		if lc >= 'a' && lc <= 'z' {
			if wordStart < 0 {
				wordStart = i
				wordH = fnvOffset64
				wordLen = 0
			}
			wordH ^= uint64(lc)
			wordH *= fnvPrime64
			wordLen++
		} else if wordStart >= 0 {
			if wordLen >= MinGeneratedPhraseKnownWordLetters {
				skipRandom := !isInbound &&
					((wordStart > 0 && trimmed[wordStart-1] >= '0' && trimmed[wordStart-1] <= '9') || (c >= '0' && c <= '9')) &&
					isRandomTokenOrHexChunk(trimmed, wordStart, i)
				if !skipRandom && (isInbound || !isSkippedAnswerDateWord(trimmed[wordStart:i])) {
					batch.addWord(s, wordH)
					emittedWords++
				}
			}
			wordStart = -1
			wordLen = 0
		}
	}
	if wordStart >= 0 && wordLen >= MinGeneratedPhraseKnownWordLetters {
		skipRandom := !isInbound &&
			wordStart > 0 && trimmed[wordStart-1] >= '0' && trimmed[wordStart-1] <= '9' &&
			isRandomTokenOrHexChunk(trimmed, wordStart, n)
		if !skipRandom && (isInbound || !isSkippedAnswerDateWord(trimmed[wordStart:])) {
			batch.addWord(s, wordH)
			emittedWords++
		}
	}
	if !hasDigit {
		if hasSpace && isWholePhraseCandidate(trimmed) {
			// Inbound requests are tiny per test, so keep whole-phrase hashes.
			// For set-wide answers, store the 16-byte answer whole-phrase entry
			// when <= 1 non-date word was emitted (e.g. "Al Smith" or "May
			// Smith", where the lone emitted word could be echoed in the same
			// mock's request); normal 2..4-word names with >= 2 emitted words
			// keep set-wide memory bounded even with 100,000+ distinct names.
			if isInbound || emittedWords <= 1 {
				batch.addWord(s, wholeH)
			}
			if isAnswer || isRequest {
				batch.addRec(s, wholeH)
			}
		} else if !hasSpace && isShortCompoundPhraseWord(trimmed) {
			batch.addWord(s, wholeH)
		}
	}
}

func (s *KnownSet) indexPhraseScalarUnicodeIntoBatch(trimmed string, isInbound, isAnswer, isRequest bool, batch *phraseHashBatch) {
	emittedWords := 0
	visitUnicodeLetterRuns(trimmed, MinGeneratedPhraseKnownWordLetters, func(w string) {
		if !isInbound && isSkippedAnswerDateWord(w) {
			return
		}
		if wh, ok := hashUnicodeLower(w); ok {
			batch.addWord(s, wh)
			emittedWords++
		}
	})
	if isWholePhraseCandidate(trimmed) {
		if wholeH, ok := hashUnicodeLower(trimmed); ok {
			if isInbound || emittedWords <= 1 {
				batch.addWord(s, wholeH)
			}
			if isAnswer || isRequest {
				batch.addRec(s, wholeH)
			}
		}
	} else if isShortCompoundPhraseWord(trimmed) {
		if wholeH, ok := hashUnicodeLower(trimmed); ok {
			batch.addWord(s, wholeH)
		}
	}
}

// decodeJWTOrBase64JSONPayload performs a single depth-1 decode of a JWT
// payload ("a.b.c", "Bearer a.b.c", or "Authorization: Bearer a.b.c") or a
// base64/base64url token that decodes to a JSON object or array (capped at
// maxDecodePayloadBytes).
func decodeJWTOrBase64JSONPayload(s string) ([]byte, bool) {
	tok := trimASCIIWhitespace(s)
	if len(tok) > len("Authorization:") && strings.EqualFold(tok[:len("Authorization:")], "Authorization:") {
		tok = trimASCIIWhitespace(tok[len("Authorization:"):])
	}
	if len(tok) > len("Bearer ") && strings.EqualFold(tok[:len("Bearer ")], "Bearer ") {
		tok = trimASCIIWhitespace(tok[len("Bearer "):])
	}
	if len(tok) < 8 || len(tok) > maxDecodeInputBytes || strings.ContainsAny(tok, " \t\r\n") {
		return nil, false
	}
	if dot1 := strings.IndexByte(tok, '.'); dot1 >= 4 {
		rest := tok[dot1+1:]
		if dot2 := strings.IndexByte(rest, '.'); dot2 >= 4 && strings.IndexByte(rest[dot2+1:], '.') < 0 {
			payload := rest[:dot2]
			if dec, ok := decodeBase64SegmentBounded(payload); ok && looksLikeJSONObjectOrArray(dec) && json.Valid(dec) {
				return dec, true
			}
		}
		return nil, false
	}
	switch tok[0] {
	case 'e', 'W', 'I', 'C', 'D':
	default:
		return nil, false
	}
	if dec, ok := decodeBase64SegmentBounded(tok); ok && looksLikeJSONObjectOrArray(dec) && json.Valid(dec) {
		return dec, true
	}
	return nil, false
}

func (s *KnownSet) markPhraseCutReason(isInbound, isAnswer, isRequest bool, reason string) {
	if s == nil || s.frozen.Load() {
		return
	}
	s.mu.Lock()
	if !s.frozen.Load() {
		if isInbound || isAnswer {
			s.phraseIndexCut = true
		}
		if isRequest {
			s.recordedPhraseCut = true
		}
		if s.phraseCutReason == "" && reason != "" {
			s.phraseCutReason = reason
		}
	}
	s.mu.Unlock()
}

// MarkPhraseCut marks the generated-phrase index on s as incomplete with a
// fixed constant reason (never user payload data) so generated-phrase
// promotion fails closed for this set.
func (s *KnownSet) MarkPhraseCut(reason string) {
	if reason == "" {
		reason = phraseCutReasonSkippedBody
	}
	s.markPhraseCutReason(true, true, true, reason)
}

// PhraseCutReason returns the first fixed constant limit reason that cut the
// phrase index on s, or "" if the phrase index is complete.
func (s *KnownSet) PhraseCutReason() string {
	if s == nil {
		return ""
	}
	if s.frozen.Load() {
		return s.frozenPhraseCutReason
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		return s.frozenPhraseCutReason
	}
	return s.phraseCutReason
}

func (s *KnownSet) addLongTextWords(text string, isInbound, isAnswer, isRequest bool, wordsUsed *int) bool {
	if s == nil || s.frozen.Load() || text == "" {
		return false
	}
	if !isInbound && isSkippedAnswerDateScalar(text) {
		return false
	}
	cut := false
	cutReason := ""
	if len(text) > maxPhraseTextScanBytes {
		text = text[:maxPhraseTextScanBytes]
		cut = true
		cutReason = phraseCutReasonTextSize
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
		return false
	}
	s.mu.Lock()
	if !s.frozen.Load() {
		visitUnicodeLetterRuns(text, MinGeneratedPhraseKnownWordLetters, func(w string) {
			if !isInbound && isSkippedAnswerDateWord(w) {
				return
			}
			if *wordsUsed >= maxPhraseWordsPerText {
				cut = true
				if cutReason == "" {
					cutReason = phraseCutReasonWordLimit
				}
				return
			}
			if wh, ok := hashUnicodeLower(w); ok {
				s.addPhraseWordHashLocked(wh, bit)
				*wordsUsed++
			}
		})
		if cut {
			if isInbound || isAnswer {
				s.phraseIndexCut = true
			}
			if isRequest {
				s.recordedPhraseCut = true
			}
			if s.phraseCutReason == "" && cutReason != "" {
				s.phraseCutReason = cutReason
			}
		}
	}
	s.mu.Unlock()
	return cut
}

func (s *KnownSet) addPhraseAndWords(v string, isInbound, isAnswer, isRequest bool) {
	s.addPhraseAndWordsDepth(v, isInbound, isAnswer, isRequest, 0)
}

func (s *KnownSet) addPhraseAndWordsDepthBatch(v string, isInbound, isAnswer, isRequest bool, depth int, batch *phraseHashBatch) {
	if s == nil || s.frozen.Load() {
		return
	}
	trimmed := trimASCIIWhitespace(v)
	if len(trimmed) == 0 {
		return
	}
	if depth == 0 && len(trimmed) <= maxPhraseDecodeInputBytes {
		if dec, ok := decodeJWTOrBase64JSONPayload(trimmed); ok {
			emitted := 0
			wordsUsed := 0
			_, decCutReason, _ := decodePhraseJSONLeaves(string(dec), func(leaf string) bool {
				if emitted >= maxPhraseLeavesPerText {
					s.markPhraseCutReason(isInbound, isAnswer, isRequest, phraseCutReasonLeafLimit)
					return false
				}
				t := trimASCIIWhitespace(leaf)
				if len(t) == 0 {
					return true
				}
				emitted++
				if len(t) > MaxGeneratedPhraseLen {
					return !s.addLongTextWords(t, isInbound, isAnswer, isRequest, &wordsUsed)
				}
				s.addPhraseAndWordsDepthBatch(t, isInbound, isAnswer, isRequest, 1, batch)
				return true
			})
			if decCutReason != "" {
				s.markPhraseCutReason(isInbound, isAnswer, isRequest, decCutReason)
			}
			return
		}
	}
	if len(trimmed) > MaxGeneratedPhraseLen {
		wordsUsed := 0
		s.addLongTextWords(trimmed, isInbound, isAnswer, isRequest, &wordsUsed)
		return
	}
	s.indexPhraseScalarIntoBatch(trimmed, isInbound, isAnswer, isRequest, batch)
}

func (s *KnownSet) addPhraseAndWordsDepth(v string, isInbound, isAnswer, isRequest bool, depth int) {
	bit := phraseOriginBit(isInbound, isAnswer, isRequest)
	if bit == 0 {
		return
	}
	batch := phraseHashBatch{bit: bit}
	s.addPhraseAndWordsDepthBatch(v, isInbound, isAnswer, isRequest, depth, &batch)
	batch.flush(s)
}

// addPhraseTextOrScalar routes raw structured payloads (JSON objects/arrays,
// Keploy Mongo OP_MSG SectionSingle/SectionSequence envelopes, URLs,
// query/form strings, or SQL queries with single-quoted literals) through
// addPhraseLeavesFromText so schema/query keys are never indexed as known
// words, while plain scalar values go straight to addPhraseAndWords.
func (s *KnownSet) addPhraseTextOrScalar(v string, isInbound, isAnswer, isRequest bool) {
	if s == nil || s.frozen.Load() {
		return
	}
	trimmed := trimASCIIWhitespace(v)
	if trimmed == "" {
		return
	}
	if trimmed[0] == '{' || trimmed[0] == '[' || strings.IndexByte(trimmed, '=') >= 0 || looksLikeURLOrForm(trimmed) || looksLikeSQLWithQuotedLiterals(trimmed) {
		s.addPhraseLeavesFromText(trimmed, isInbound, isAnswer, isRequest)
		return
	}
	s.addPhraseAndWords(trimmed, isInbound, isAnswer, isRequest)
}

const (
	jsonFrameObjExpectKeyOrEnd byte = iota + 1
	jsonFrameObjExpectColon
	jsonFrameObjExpectValue
	jsonFrameObjExpectCommaOrEnd
	jsonFrameArrExpectValOrEnd
	jsonFrameArrExpectCommaOrEnd
)

func isJSONDelimOrWS(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == ',' || b == '}' || b == ']'
}

// scanJSONStringToken scans a JSON string starting at s[pos] == '"'. For
// unescaped strings (and for all object keys where needVal is false) it performs
// zero heap allocations. Only escaped string values allocate via json.Unmarshal.
func scanJSONStringToken(s string, pos int, needVal bool) (val string, next int, ok bool, hitLimit bool) {
	n := len(s)
	hasEscape := false
	for i := pos + 1; i < n; {
		b := s[i]
		if b == '"' {
			if !hasEscape {
				if needVal {
					return s[pos+1 : i], i + 1, true, false
				}
				return "", i + 1, true, false
			}
			if !needVal {
				return "", i + 1, true, false
			}
			var out string
			if err := json.Unmarshal([]byte(s[pos:i+1]), &out); err != nil {
				return "", pos, false, false
			}
			return out, i + 1, true, false
		}
		if b == '\\' {
			hasEscape = true
			if i+1 >= n {
				return "", pos, false, true
			}
			i += 2
			continue
		}
		if b < 0x20 {
			return "", pos, false, false
		}
		i++
	}
	return "", pos, false, true
}

func skipJSONKeyword(s string, pos int, kw string) (next int, ok bool, hitLimit bool) {
	rem := len(s) - pos
	if rem < len(kw) {
		if s[pos:] == kw[:rem] {
			return pos, false, true
		}
		return pos, false, false
	}
	if s[pos:pos+len(kw)] != kw {
		return pos, false, false
	}
	end := pos + len(kw)
	if end < len(s) && !isJSONDelimOrWS(s[end]) {
		return pos, false, false
	}
	return end, true, false
}

func skipJSONPrimitiveToken(s string, pos int) (next int, ok bool, hitLimit bool) {
	switch s[pos] {
	case 't':
		return skipJSONKeyword(s, pos, "true")
	case 'f':
		return skipJSONKeyword(s, pos, "false")
	case 'n':
		return skipJSONKeyword(s, pos, "null")
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		n := len(s)
		i := pos
		if s[i] == '-' {
			i++
			if i >= n {
				return pos, false, true
			}
		}
		if s[i] == '0' {
			i++
		} else if s[i] >= '1' && s[i] <= '9' {
			for i < n && s[i] >= '0' && s[i] <= '9' {
				i++
			}
		} else {
			return pos, false, false
		}
		if i < n && s[i] == '.' {
			i++
			if i >= n {
				return pos, false, true
			}
			if s[i] < '0' || s[i] > '9' {
				return pos, false, false
			}
			for i < n && s[i] >= '0' && s[i] <= '9' {
				i++
			}
		}
		if i < n && (s[i] == 'e' || s[i] == 'E') {
			i++
			if i >= n {
				return pos, false, true
			}
			if s[i] == '+' || s[i] == '-' {
				i++
				if i >= n {
					return pos, false, true
				}
			}
			if s[i] < '0' || s[i] > '9' {
				return pos, false, false
			}
			for i < n && s[i] >= '0' && s[i] <= '9' {
				i++
			}
		}
		if i < n && !isJSONDelimOrWS(s[i]) {
			return pos, false, false
		}
		return i, true, false
	default:
		return pos, false, false
	}
}

func finishJSONValue(stack *[maxInboundFieldJSONDepth + 2]byte, depth int, parsedAny *bool) {
	if depth == 0 {
		*parsedAny = true
		return
	}
	switch stack[depth-1] {
	case jsonFrameObjExpectValue:
		stack[depth-1] = jsonFrameObjExpectCommaOrEnd
	case jsonFrameArrExpectValOrEnd:
		stack[depth-1] = jsonFrameArrExpectCommaOrEnd
	}
}

// scanJSONKeyIfHasSpace scans a JSON object key starting at s[pos] == '"'.
// Schema keys without spaces (e.g. "garden_id", "table") return val="" with
// zero heap allocations. Keys containing a space (e.g. "Alice Smith" in a
// name-keyed map) are returned so they are indexed just like values.
func scanJSONKeyIfHasSpace(s string, pos int) (val string, next int, ok bool, hitLimit bool) {
	n := len(s)
	hasEscape := false
	hasSpace := false
	hasUnicodeEsc := false
	for i := pos + 1; i < n; {
		b := s[i]
		if b == '"' {
			if !hasEscape {
				if hasSpace {
					return s[pos+1 : i], i + 1, true, false
				}
				return "", i + 1, true, false
			}
			if !hasSpace && !hasUnicodeEsc {
				return "", i + 1, true, false
			}
			var out string
			if err := json.Unmarshal([]byte(s[pos:i+1]), &out); err != nil {
				return "", pos, false, false
			}
			if strings.IndexByte(out, ' ') >= 0 {
				return out, i + 1, true, false
			}
			return "", i + 1, true, false
		}
		if b == ' ' {
			hasSpace = true
			i++
			continue
		}
		if b == '\\' {
			hasEscape = true
			if i+1 >= n {
				return "", pos, false, true
			}
			if s[i+1] == 'u' {
				hasUnicodeEsc = true
			}
			i += 2
			continue
		}
		if b < 0x20 {
			return "", pos, false, false
		}
		i++
	}
	return "", pos, false, true
}

// decodePhraseJSONLeaves scans one or more top-level JSON objects/arrays
// (including NDJSON) up to maxPhraseTextScanBytes with zero heap allocations
// on unescaped JSON strings, skipping space-less object keys while emitting
// string values and object keys containing spaces (e.g. name-keyed maps).
// It reports (isJSON, cutReason, syntaxErr). Whenever a work limit (64 KiB cap,
// leaf cap, depth > 8) or a syntax error mid-JSON (e.g. NaN) cuts a JSON
// stream, cutReason is non-empty so top-level callers fail closed.
func decodePhraseJSONLeaves(jsonText string, emit func(val string) bool) (isJSON bool, cutReason string, syntaxErr bool) {
	limit := len(jsonText)
	truncated := false
	if limit > maxPhraseTextScanBytes {
		limit = maxPhraseTextScanBytes
		truncated = true
	}
	s := jsonText[:limit]

	var stack [maxInboundFieldJSONDepth + 2]byte
	depth := 0
	startedValid := false
	parsedAny := false
	pos := 0

	for {
		for pos < limit && isASCIIWhitespaceByte(s[pos]) {
			pos++
		}
		if depth == 0 {
			if pos >= limit {
				if parsedAny && truncated {
					return true, phraseCutReasonTextSize, false
				}
				return parsedAny, "", false
			}
			switch s[pos] {
			case '{':
				stack[0] = jsonFrameObjExpectKeyOrEnd
				depth = 1
				pos++
			case '[':
				stack[0] = jsonFrameArrExpectValOrEnd
				depth = 1
				pos++
			default:
				if parsedAny {
					return true, phraseCutReasonJSONSyntax, true
				}
				return false, "", true
			}
			continue
		}

		if pos >= limit {
			if truncated && (startedValid || parsedAny) {
				return true, phraseCutReasonTextSize, false
			}
			if startedValid || parsedAny {
				return true, phraseCutReasonJSONSyntax, true
			}
			return false, "", true
		}

		switch stack[depth-1] {
		case jsonFrameObjExpectKeyOrEnd:
			if s[pos] == '}' {
				depth--
				pos++
				finishJSONValue(&stack, depth, &parsedAny)
				continue
			}
			if s[pos] != '"' {
				if parsedAny || startedValid {
					return true, phraseCutReasonJSONSyntax, true
				}
				return false, "", true
			}
			keyVal, next, ok, hitLim := scanJSONKeyIfHasSpace(s, pos)
			if !ok {
				if truncated && hitLim && (startedValid || parsedAny || depth == 1) {
					return true, phraseCutReasonTextSize, false
				}
				if parsedAny || startedValid {
					return true, phraseCutReasonJSONSyntax, true
				}
				return false, "", true
			}
			startedValid = true
			pos = next
			if keyVal != "" && !emit(keyVal) {
				return true, phraseCutReasonLeafLimit, false
			}
			stack[depth-1] = jsonFrameObjExpectColon

		case jsonFrameObjExpectColon:
			if s[pos] != ':' {
				if parsedAny || startedValid {
					return true, phraseCutReasonJSONSyntax, true
				}
				return false, "", true
			}
			pos++
			stack[depth-1] = jsonFrameObjExpectValue

		case jsonFrameObjExpectValue, jsonFrameArrExpectValOrEnd:
			if stack[depth-1] == jsonFrameArrExpectValOrEnd && s[pos] == ']' {
				depth--
				pos++
				finishJSONValue(&stack, depth, &parsedAny)
				continue
			}
			switch s[pos] {
			case '{':
				if depth > maxInboundFieldJSONDepth {
					return true, phraseCutReasonJSONDepth, false
				}
				startedValid = true
				stack[depth] = jsonFrameObjExpectKeyOrEnd
				depth++
				pos++
			case '[':
				if depth > maxInboundFieldJSONDepth {
					return true, phraseCutReasonJSONDepth, false
				}
				startedValid = true
				stack[depth] = jsonFrameArrExpectValOrEnd
				depth++
				pos++
			case '"':
				val, next, ok, hitLim := scanJSONStringToken(s, pos, true)
				if !ok {
					if truncated && hitLim && (startedValid || parsedAny) {
						return true, phraseCutReasonTextSize, false
					}
					if parsedAny || startedValid {
						return true, phraseCutReasonJSONSyntax, true
					}
					return false, "", true
				}
				startedValid = true
				pos = next
				if val != "" && !emit(val) {
					return true, phraseCutReasonLeafLimit, false
				}
				finishJSONValue(&stack, depth, &parsedAny)
			default:
				next, ok, hitLim := skipJSONPrimitiveToken(s, pos)
				if !ok {
					if truncated && hitLim && (startedValid || parsedAny) {
						return true, phraseCutReasonTextSize, false
					}
					if parsedAny || startedValid {
						return true, phraseCutReasonJSONSyntax, true
					}
					return false, "", true
				}
				startedValid = true
				pos = next
				finishJSONValue(&stack, depth, &parsedAny)
			}

		case jsonFrameObjExpectCommaOrEnd:
			if s[pos] == ',' {
				pos++
				for pos < limit && isASCIIWhitespaceByte(s[pos]) {
					pos++
				}
				if pos >= limit {
					if truncated {
						return true, phraseCutReasonTextSize, false
					}
					return true, phraseCutReasonJSONSyntax, true
				}
				if s[pos] != '"' {
					return true, phraseCutReasonJSONSyntax, true
				}
				stack[depth-1] = jsonFrameObjExpectKeyOrEnd
				continue
			}
			if s[pos] == '}' {
				depth--
				pos++
				finishJSONValue(&stack, depth, &parsedAny)
				continue
			}
			return true, phraseCutReasonJSONSyntax, true

		case jsonFrameArrExpectCommaOrEnd:
			if s[pos] == ',' {
				pos++
				for pos < limit && isASCIIWhitespaceByte(s[pos]) {
					pos++
				}
				if pos >= limit {
					if truncated {
						return true, phraseCutReasonTextSize, false
					}
					return true, phraseCutReasonJSONSyntax, true
				}
				if s[pos] == ']' {
					return true, phraseCutReasonJSONSyntax, true
				}
				stack[depth-1] = jsonFrameArrExpectValOrEnd
				continue
			}
			if s[pos] == ']' {
				depth--
				pos++
				finishJSONValue(&stack, depth, &parsedAny)
				continue
			}
			return true, phraseCutReasonJSONSyntax, true
		}
	}
}

// unwrapMongoSectionJSON extracts the embedded extended JSON object or array
// from Keploy's MongoDB OP_MSG text formats:
//   - `{ SectionSingle msg: <JSON> }`
//   - `{ SectionSingle identifier: <id> , msgs: [ <JSON>, ... ] }`
//   - `{ SectionSequence identifier: <id> , objs: [ <JSON>, ... ] }`
func unwrapMongoSectionJSON(trimmed string) (string, bool) {
	if !strings.HasSuffix(trimmed, "}") {
		return "", false
	}
	if strings.HasPrefix(trimmed, "{ SectionSingle msg:") {
		rest := strings.TrimSpace(trimmed[len("{ SectionSingle msg:") : len(trimmed)-1])
		if strings.HasPrefix(rest, "{") || strings.HasPrefix(rest, "[") {
			return rest, true
		}
		return "", false
	}
	var restPrefix string
	switch {
	case strings.HasPrefix(trimmed, "{ SectionSingle identifier:"):
		restPrefix = trimmed[len("{ SectionSingle identifier:") : len(trimmed)-1]
	case strings.HasPrefix(trimmed, "{ SectionSequence identifier:"):
		restPrefix = trimmed[len("{ SectionSequence identifier:") : len(trimmed)-1]
	default:
		return "", false
	}
	// Search for "msgs:" or "objs:" strictly in the section header before the
	// first '{' or '[' so payload string values containing "msgs:" / "objs:"
	// can never hijack unwrapping.
	headerEnd := strings.IndexAny(restPrefix, "{[")
	if headerEnd < 0 {
		return "", false
	}
	header := restPrefix[:headerEnd]
	for _, marker := range [2]string{"msgs:", "objs:"} {
		if idx := strings.Index(header, marker); idx >= 0 {
			after := strings.TrimSpace(restPrefix[idx+len(marker):])
			if strings.HasPrefix(after, "[") || strings.HasPrefix(after, "{") {
				return after, true
			}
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
	// Never classify XML/HTML, pipe-delimited records, or parenthesized/quoted
	// prose as a form-urlencoded body.
	if strings.ContainsAny(trimmed, "<>|()\"") {
		return false
	}
	if eq := strings.IndexByte(trimmed, '='); eq > 0 && !strings.ContainsAny(trimmed, " \t\r\n") {
		// Reject trailing base64 padding ("...=" or "...==") before
		// JWT/base64-JSON decoding can run, while accepting any form key
		// characters (including '+', '$', '%', and non-ASCII).
		if eq+1 < len(trimmed) && trimmed[eq+1] != '=' {
			return true
		}
	}
	// Multi-field form body whose keys contain spaces (e.g.
	// "First Name=Alice&Last Name=Smith"): require no line breaks, no spaces
	// immediately around '=', and every '&'-separated part must have '=' with
	// a non-empty key.
	if !strings.ContainsAny(trimmed, "\r\n") && strings.IndexByte(trimmed, '&') > 0 {
		rest := trimmed
		parts := 0
		for len(rest) > 0 {
			var part string
			if amp := strings.IndexByte(rest, '&'); amp >= 0 {
				part = rest[:amp]
				rest = rest[amp+1:]
			} else {
				part = rest
				rest = ""
			}
			eq := strings.IndexByte(part, '=')
			if eq <= 0 || part[eq-1] == ' ' || (eq+1 < len(part) && part[eq+1] == ' ') {
				return false
			}
			parts++
		}
		return parts >= 2
	}
	return false
}

// indexFormOrQueryValues splits a URL query string or form body on '&',
// unescapes every value regardless of what characters appear in its key
// ('+', '$', spaces, non-ASCII, >128 bytes), and indexes it. When a key is
// not a plain schema key (!isValidInboundKVKey), the unescaped key is also
// indexed so names inside unusual keys (or key-bearing encodings) are never
// silently dropped. If any percent escape cannot be unescaped (e.g. "%ZZ"),
// onCut is called so the index fails closed.
func indexFormOrQueryValues(s string, emit func(val string) bool, onCut func(reason string)) {
	for len(s) > 0 {
		var part string
		if amp := strings.IndexByte(s, '&'); amp >= 0 {
			part = s[:amp]
			s = s[amp+1:]
		} else {
			part = s
			s = ""
		}
		if part == "" {
			continue
		}
		rawVal := part
		if eq := strings.IndexByte(part, '='); eq >= 0 {
			key := part[:eq]
			if key != "" && !isValidInboundKVKey(key) {
				uk, kerr := url.QueryUnescape(key)
				if kerr != nil {
					if onCut != nil {
						onCut(phraseCutReasonFormEscape)
					}
					uk = key
				}
				if uk != "" && !emit(uk) {
					return
				}
			}
			rawVal = part[eq+1:]
		}
		if rawVal == "" {
			continue
		}
		val, err := url.QueryUnescape(rawVal)
		if err != nil {
			if onCut != nil {
				onCut(phraseCutReasonFormEscape)
			}
			val = rawVal
		}
		if val != "" && !emit(val) {
			return
		}
	}
}

func indexURLPathSegments(urlStr string, emit func(val string) bool, onCut func(reason string)) {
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
			if unesc, err := url.PathUnescape(seg); err != nil {
				if onCut != nil {
					onCut(phraseCutReasonFormEscape)
				}
			} else if unesc != "" {
				seg = unesc
			}
			if !emit(seg) {
				return
			}
		}
		start = end + 1
	}
}

func isASCIIWhitespaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

func isASCIILetterByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isASCIIIdentByte(b byte) bool {
	return isASCIILetterByte(b) || (b >= '0' && b <= '9') || b == '_'
}

func skipLeadingSQLComments(s string) string {
	for {
		s = trimASCIIWhitespace(s)
		if strings.HasPrefix(s, "/*") {
			end := strings.Index(s[2:], "*/")
			if end < 0 {
				return s
			}
			s = s[2+end+2:]
			continue
		}
		if strings.HasPrefix(s, "--") {
			nl := strings.IndexByte(s, '\n')
			if nl < 0 {
				return ""
			}
			s = s[nl+1:]
			continue
		}
		return s
	}
}

func hasSQLWordClause(s, keyword string) bool {
	klen := len(keyword)
	for i := 0; i+klen+1 < len(s); i++ {
		if !isASCIIWhitespaceByte(s[i]) {
			continue
		}
		if i+1+klen >= len(s) || !isASCIIWhitespaceByte(s[i+1+klen]) {
			continue
		}
		if strings.EqualFold(s[i+1:i+1+klen], keyword) {
			return true
		}
	}
	return false
}

func looksLikeSQLWithQuotedLiterals(trimmed string) bool {
	body := skipLeadingSQLComments(trimmed)
	if len(body) < 12 || strings.IndexByte(body, '\'') < 0 {
		return false
	}
	hasPrefix := func(kw string) bool {
		return len(body) > len(kw) &&
			strings.EqualFold(body[:len(kw)], kw) &&
			isASCIIWhitespaceByte(body[len(kw)])
	}
	switch {
	case hasPrefix("INSERT"):
		return hasSQLWordClause(body[len("INSERT"):], "INTO")
	case hasPrefix("REPLACE"):
		return hasSQLWordClause(body[len("REPLACE"):], "INTO")
	case hasPrefix("DELETE"):
		return hasSQLWordClause(body[len("DELETE"):], "FROM")
	case hasPrefix("UPDATE"):
		return hasSQLWordClause(body[len("UPDATE"):], "SET")
	case hasPrefix("SELECT"):
		return hasSQLWordClause(body[len("SELECT"):], "FROM")
	default:
		return false
	}
}

func extractSQLSingleQuotedLiterals(text string, emit func(val string) bool) bool {
	text = skipLeadingSQLComments(text)
	found := false
	for i := 0; i < len(text); i++ {
		if text[i] != '\'' {
			continue
		}
		// Reject English apostrophes immediately preceded by an ASCII letter
		// (e.g. "Alice's", "Bob's"), allowing only standalone SQL typed
		// literal prefixes E'...', N'...', X'...', B'...'.
		if i > 0 && isASCIILetterByte(text[i-1]) {
			prev := text[i-1]
			isSQLPrefix := (prev == 'E' || prev == 'e' || prev == 'N' || prev == 'n' ||
				prev == 'X' || prev == 'x' || prev == 'B' || prev == 'b') &&
				(i == 1 || !isASCIIIdentByte(text[i-2]))
			if !isSQLPrefix {
				continue
			}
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
	bit := phraseOriginBit(isInbound, isAnswer, isRequest)
	if bit == 0 {
		return
	}
	batch := phraseHashBatch{bit: bit}
	defer batch.flush(s)
	emitted := 0
	wordsUsed := 0
	var emitLeafDepth func(v string, depth int) bool
	emitLeafDepth = func(v string, depth int) bool {
		if emitted >= maxPhraseLeavesPerText {
			s.markPhraseCutReason(isInbound, isAnswer, isRequest, phraseCutReasonLeafLimit)
			return false
		}
		trimmed := trimASCIIWhitespace(v)
		if len(trimmed) == 0 {
			return true
		}
		// Walk embedded JSON inside a JSON string leaf (e.g. SQS/SNS Body)
		// at depth 1 so nested object keys are skipped while nested string
		// values (including >256-byte envelopes) are indexed. Plain text
		// leaves that merely begin with a bracketed prefix (such as
		// "[10423] Alice Smith") report nestedSyntaxErr and fall through to
		// normal word indexing instead of being dropped or falsely cut.
		if depth == 0 && len(trimmed) >= 2 && (trimmed[0] == '{' || trimmed[0] == '[') {
			nestedOK, nestedCutReason, nestedSyntaxErr := decodePhraseJSONLeaves(trimmed, func(inner string) bool {
				return emitLeafDepth(inner, 1)
			})
			if nestedOK && !nestedSyntaxErr {
				if nestedCutReason != "" {
					s.markPhraseCutReason(isInbound, isAnswer, isRequest, nestedCutReason)
					return false
				}
				return true
			}
			if nestedCutReason != "" && !nestedSyntaxErr {
				s.markPhraseCutReason(isInbound, isAnswer, isRequest, nestedCutReason)
				return false
			}
		}
		emitted++
		if len(trimmed) > MaxGeneratedPhraseLen {
			if depth == 0 && len(trimmed) <= maxPhraseDecodeInputBytes {
				if dec, ok := decodeJWTOrBase64JSONPayload(trimmed); ok {
					_, decCutReason, _ := decodePhraseJSONLeaves(string(dec), func(inner string) bool {
						return emitLeafDepth(inner, 1)
					})
					if decCutReason != "" {
						s.markPhraseCutReason(isInbound, isAnswer, isRequest, decCutReason)
						return false
					}
					return true
				}
			}
			return !s.addLongTextWords(trimmed, isInbound, isAnswer, isRequest, &wordsUsed)
		}
		s.addPhraseAndWordsDepthBatch(trimmed, isInbound, isAnswer, isRequest, depth, &batch)
		return true
	}
	emitLeaf := func(v string) bool {
		return emitLeafDepth(v, 0)
	}
	markCut := func(reason string) {
		s.markPhraseCutReason(isInbound, isAnswer, isRequest, reason)
	}

	trimmed := trimASCIIWhitespace(text)
	if trimmed == "" {
		return
	}

	// 1. Keploy MongoDB OP_MSG SectionSingle / SectionSequence envelopes:
	// unwrap the embedded JSON object/array and decode string leaves only
	// (never indexing "SectionSingle", "SectionSequence", "identifier",
	// "documents", "cursor", "firstBatch", or document keys).
	if mongoJSON, ok := unwrapMongoSectionJSON(trimmed); ok {
		if isJSON, cutReason, _ := decodePhraseJSONLeaves(mongoJSON, emitLeaf); isJSON {
			if cutReason != "" {
				markCut(cutReason)
			}
			return
		}
	}

	// 2. JSON objects or arrays (including NDJSON, > 64 KiB JSON, and
	// 0-string-leaf JSON like {"table":1,"chair":2}): walk string values and
	// keys with spaces, skipping space-less JSON object keys, and NEVER fall
	// through to KV or raw text on valid JSON. If any limit or syntax error
	// mid-JSON (e.g. NaN) cuts the stream, mark the phrase index cut so
	// promotion fails closed.
	if len(trimmed) >= 2 && (trimmed[0] == '{' || trimmed[0] == '[') {
		if isJSON, cutReason, _ := decodePhraseJSONLeaves(trimmed, emitLeaf); isJSON {
			if cutReason != "" {
				markCut(cutReason)
			}
			return
		}
	}

	if len(trimmed) > maxPhraseTextScanBytes {
		trimmed = trimmed[:maxPhraseTextScanBytes]
		markCut(phraseCutReasonTextSize)
	}

	// 3. URLs and form-urlencoded / query strings: index URL path segments
	// before '?' AND every unescaped query/form value regardless of key
	// characters ('+', '$', spaces, non-ASCII, >128 bytes).
	if looksLikeURLOrForm(trimmed) {
		urlRest, hasMethod := stripOptionalHTTPMethodPrefix(trimmed)
		isURL := hasMethod || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://")
		if isURL {
			indexURLPathSegments(trimmed, emitLeaf, markCut)
			var fragPart string
			if frag := strings.IndexByte(urlRest, '#'); frag >= 0 {
				fragPart = urlRest[frag+1:]
				urlRest = urlRest[:frag]
			}
			if q := strings.IndexByte(urlRest, '?'); q >= 0 {
				indexFormOrQueryValues(urlRest[q+1:], emitLeaf, markCut)
			}
			if fragPart != "" {
				if unesc, err := url.QueryUnescape(fragPart); err != nil {
					markCut(phraseCutReasonFormEscape)
					emitLeaf(fragPart)
				} else if unesc != "" {
					emitLeaf(unesc)
				}
			}
			return
		}
		indexFormOrQueryValues(trimmed, emitLeaf, markCut)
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

	// 6. Raw plain text fallback: decode JWT/base64-JSON tokens when present,
	// and index bounded Unicode letter runs (>= 3 letters) or whole trimmed
	// text if short.
	if len(trimmed) <= MaxGeneratedPhraseLen {
		emitLeaf(trimmed)
		return
	}
	if len(trimmed) <= maxPhraseDecodeInputBytes {
		if dec, ok := decodeJWTOrBase64JSONPayload(trimmed); ok {
			_, decCutReason, _ := decodePhraseJSONLeaves(string(dec), func(inner string) bool {
				return emitLeafDepth(inner, 1)
			})
			if decCutReason != "" {
				markCut(decCutReason)
			}
			return
		}
	}
	s.addLongTextWords(trimmed, isInbound, isAnswer, isRequest, &wordsUsed)
}

func (s *KnownSet) isPhraseWordOutsideMutableLocked(h uint64, beforeNanos int64) bool {
	if s.phraseWordFlags[h]&originBitOutside != 0 {
		return true
	}
	startOrd, hasResp := s.phraseWordFirstResp[h]
	if !hasResp {
		return false
	}
	return beforeNanos <= 0 || startOrd <= 0 || startOrd <= beforeNanos
}

func (s *KnownSet) mergePhraseWordsLocked(reqSet, respSet *KnownSet, reqOrder, respOrder int64, isStream bool) {
	var reqPW map[uint64]uint8
	if reqSet != nil {
		if reqSet.recordedPhraseCut || reqSet.phraseIndexCut {
			s.recordedPhraseCut = true
			if s.phraseCutReason == "" && reqSet.phraseCutReason != "" {
				s.phraseCutReason = reqSet.phraseCutReason
			}
		}
		reqPW = reqSet.phraseWordFlags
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
		if respSet.phraseIndexCut {
			s.phraseIndexCut = true
			if s.phraseCutReason == "" && respSet.phraseCutReason != "" {
				s.phraseCutReason = respSet.phraseCutReason
			}
		}
		if len(respSet.recordedPhrases) > 0 {
			if s.recordedPhrases == nil {
				s.recordedPhrases = make(map[uint64]struct{}, len(respSet.recordedPhrases))
			}
			for h := range respSet.recordedPhrases {
				s.recordedPhrases[h] = struct{}{}
			}
		}
		if len(respSet.phraseWordFlags) > 0 {
			var startOrd int64
			if isStream {
				if reqOrder > 0 {
					startOrd = reqOrder
				}
			} else if respOrder > 0 {
				startOrd = respOrder
			}
			for h, f := range respSet.phraseWordFlags {
				if _, echoed := reqPW[h]; echoed {
					continue
				}
				if f&originBitOutside != 0 {
					if s.phraseWordFirstResp == nil {
						s.phraseWordFirstResp = make(map[uint64]int64, len(respSet.phraseWordFlags))
					}
					if prev, exists := s.phraseWordFirstResp[h]; !exists {
						s.phraseWordFirstResp[h] = startOrd
					} else if startOrd <= 0 {
						s.phraseWordFirstResp[h] = 0
					} else if prev > 0 && startOrd < prev {
						s.phraseWordFirstResp[h] = startOrd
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
		for h, f := range s.phraseWordFlags {
			if f&originBitOutside != 0 {
				outsidePW = append(outsidePW, h)
			}
		}
	}
	type phraseRespEntry struct {
		h     uint64
		start int64
	}
	var respEntries []phraseRespEntry
	if len(s.phraseWordFirstResp) > 0 {
		respEntries = make([]phraseRespEntry, 0, len(s.phraseWordFirstResp))
		for h, start := range s.phraseWordFirstResp {
			respEntries = append(respEntries, phraseRespEntry{h: h, start: start})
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
	s.phraseWordFirstResp = nil
	s.recordedPhrases = nil
	s.frozenPhraseCut = s.phraseIndexCut
	s.frozenRecPhraseCut = s.recordedPhraseCut
	s.frozenPhraseCutReason = s.phraseCutReason
	s.phraseIndexCut = false
	s.recordedPhraseCut = false
	s.phraseCutReason = ""

	slices.Sort(outsidePW)
	slices.Sort(recPhrases)
	s.outsidePhraseWordHashes = outsidePW
	s.recordedPhraseHashes = recPhrases

	if len(respEntries) > 0 {
		slices.SortFunc(respEntries, func(a, b phraseRespEntry) int {
			if a.h < b.h {
				return -1
			}
			if a.h > b.h {
				return 1
			}
			return 0
		})
		s.phraseRespKeys = make([]uint64, len(respEntries))
		s.phraseRespStartNanos = make([]int64, len(respEntries))
		for i, e := range respEntries {
			s.phraseRespKeys[i] = e.h
			s.phraseRespStartNanos[i] = e.start
		}
	}
}

func (s *KnownSet) hasFrozenPhraseRespBefore(h uint64, beforeNanos int64) bool {
	if len(s.phraseRespKeys) == 0 {
		return false
	}
	idx, found := slices.BinarySearch(s.phraseRespKeys, h)
	if !found {
		return false
	}
	return beforeNanos <= 0 || s.phraseRespStartNanos[idx] <= 0 || s.phraseRespStartNanos[idx] <= beforeNanos
}

func (s *KnownSet) anyFrozenPhraseRespBefore(sortedHashes []uint64, beforeNanos int64) bool {
	keys := s.phraseRespKeys
	starts := s.phraseRespStartNanos
	if len(keys) == 0 || len(sortedHashes) == 0 {
		return false
	}
	if len(sortedHashes)*8 < len(keys) {
		for _, h := range sortedHashes {
			if idx, found := slices.BinarySearch(keys, h); found {
				if beforeNanos <= 0 || starts[idx] <= 0 || starts[idx] <= beforeNanos {
					return true
				}
			}
		}
		return false
	}
	i, j := 0, 0
	for i < len(sortedHashes) && j < len(keys) {
		switch {
		case sortedHashes[i] < keys[j]:
			i++
		case keys[j] < sortedHashes[i]:
			j++
		default:
			if beforeNanos <= 0 || starts[j] <= 0 || starts[j] <= beforeNanos {
				return true
			}
			i++
			j++
		}
	}
	return false
}

// HasOutsideWordOrPhrase reports whether v (trimmed and Unicode-lowercased)
// appeared as a whole candidate phrase or as a 3+-letter word in the open
// test's inbound request or in any non-echoed recorded answer. Fails closed
// (returns true) when a work limit cut any inbound or answer text during
// indexing. Zero heap allocations on both ASCII and Unicode inputs.
func (s *KnownSet) HasOutsideWordOrPhrase(v string) bool {
	return s.HasOutsideWordOrPhraseAt(v, time.Time{})
}

// HasOutsideWordOrPhraseAt reports whether v (trimmed and Unicode-lowercased)
// appeared in the open test's inbound request or in a non-echoed recorded
// answer whose delivery started at or before at (stream START time for streams,
// response end time for single-piece answers). When at is zero or the answer
// had no timestamp, fails closed (returns true if answered at any time). Fails
// closed when a work limit cut any inbound or answer text. Zero allocations.
func (s *KnownSet) HasOutsideWordOrPhraseAt(v string, at time.Time) bool {
	if s == nil {
		return false
	}
	h, ok := hashUnicodeLower(v)
	if !ok {
		return false
	}
	var beforeNanos int64
	if !at.IsZero() {
		beforeNanos = at.UnixNano()
	}
	if s.frozen.Load() {
		return s.frozenPhraseCut ||
			containsSortedUint64(s.outsidePhraseWordHashes, h) ||
			s.hasFrozenPhraseRespBefore(h, beforeNanos)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		return s.frozenPhraseCut ||
			containsSortedUint64(s.outsidePhraseWordHashes, h) ||
			s.hasFrozenPhraseRespBefore(h, beforeNanos)
	}
	return s.phraseIndexCut || s.isPhraseWordOutsideMutableLocked(h, beforeNanos)
}

// HasRecordedPhrase reports whether v (trimmed and Unicode-lowercased)
// appeared as a whole candidate phrase in any recorded mock (request or answer,
// including token-indexed protocols such as MongoDB and SQL). Fails closed
// (returns true) when a work limit cut any recorded text during indexing.
// Zero heap allocations.
func (s *KnownSet) HasRecordedPhrase(v string) bool {
	if s == nil {
		return false
	}
	h, ok := hashUnicodeLower(v)
	if !ok {
		return false
	}
	if s.frozen.Load() {
		return s.frozenRecPhraseCut || s.frozenPhraseCut || containsSortedUint64(s.recordedPhraseHashes, h)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		return s.frozenRecPhraseCut || s.frozenPhraseCut || containsSortedUint64(s.recordedPhraseHashes, h)
	}
	if s.recordedPhraseCut || s.phraseIndexCut {
		return true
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
// in s, or whether a work limit cut any inbound/answer text in s (fail closed).
// Runs in O(min(|s|, |sortedHashes|) * log max) with zero allocations when s
// is frozen.
func (s *KnownSet) AnyOutsideWordOrPhraseIn(sortedHashes []uint64) bool {
	return s.AnyOutsideWordOrPhraseInAt(sortedHashes, time.Time{})
}

// AnyOutsideWordOrPhraseInAt reports whether any hash in sortedHashes matches
// an inbound word/phrase or a non-echoed recorded answer word/phrase whose
// delivery started at or before at (failing closed when at is zero, an answer
// is untimed, or any work limit cut the index). Runs in
// O(min(|s|, |sortedHashes|) * log max) with zero allocations when s is frozen.
func (s *KnownSet) AnyOutsideWordOrPhraseInAt(sortedHashes []uint64, at time.Time) bool {
	if s == nil || len(sortedHashes) == 0 {
		return false
	}
	var beforeNanos int64
	if !at.IsZero() {
		beforeNanos = at.UnixNano()
	}
	if s.frozen.Load() {
		return s.frozenPhraseCut ||
			sortedUint64SlicesIntersect(s.outsidePhraseWordHashes, sortedHashes) ||
			s.anyFrozenPhraseRespBefore(sortedHashes, beforeNanos)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		return s.frozenPhraseCut ||
			sortedUint64SlicesIntersect(s.outsidePhraseWordHashes, sortedHashes) ||
			s.anyFrozenPhraseRespBefore(sortedHashes, beforeNanos)
	}
	if s.phraseIndexCut {
		return true
	}
	for _, h := range sortedHashes {
		if s.isPhraseWordOutsideMutableLocked(h, beforeNanos) {
			return true
		}
	}
	return false
}

// -- Phrase validation & business-enum field guard --

func isPhraseEnumWord(w string) bool {
	switch {
	case strings.EqualFold(w, "status"),
		strings.EqualFold(w, "state"),
		strings.EqualFold(w, "event"),
		strings.EqualFold(w, "action"),
		strings.EqualFold(w, "type"),
		strings.EqualFold(w, "category"),
		strings.EqualFold(w, "stage"),
		strings.EqualFold(w, "step"),
		strings.EqualFold(w, "reason"),
		strings.EqualFold(w, "role"),
		strings.EqualFold(w, "mode"),
		strings.EqualFold(w, "kind"),
		strings.EqualFold(w, "level"),
		strings.EqualFold(w, "priority"),
		strings.EqualFold(w, "phase"),
		strings.EqualFold(w, "outcome"),
		strings.EqualFold(w, "result"),
		strings.EqualFold(w, "decision"),
		strings.EqualFold(w, "error"),
		strings.EqualFold(w, "currency"),
		strings.EqualFold(w, "country"),
		strings.EqualFold(w, "region"),
		strings.EqualFold(w, "tier"),
		strings.EqualFold(w, "plan"),
		strings.EqualFold(w, "grade"),
		strings.EqualFold(w, "severity"),
		strings.EqualFold(w, "city"),
		strings.EqualFold(w, "location"),
		strings.EqualFold(w, "destination"),
		strings.EqualFold(w, "message"),
		strings.EqualFold(w, "subject"),
		strings.EqualFold(w, "note"),
		strings.EqualFold(w, "label"),
		strings.EqualFold(w, "department"),
		strings.EqualFold(w, "job"),
		strings.EqualFold(w, "nationality"),
		strings.EqualFold(w, "language"):
		return true
	default:
		return false
	}
}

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
	// Check every identifier word in the leaf (split on non-alphanumeric
	// separators and camelCase boundaries) so names like "event_name",
	// "eventName", "status_text", and "event_title" are all guarded.
	n := len(leaf)
	for i := 0; i < n; {
		for i < n && !isASCIIAlnumByte(leaf[i]) {
			i++
		}
		if i >= n {
			break
		}
		start := i
		i++
		for i < n && isASCIIAlnumByte(leaf[i]) {
			prev := leaf[i-1]
			cur := leaf[i]
			if cur >= 'A' && cur <= 'Z' && ((prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9')) {
				break
			}
			if cur >= 'A' && cur <= 'Z' && prev >= 'A' && prev <= 'Z' && i+1 < n && leaf[i+1] >= 'a' && leaf[i+1] <= 'z' {
				break
			}
			i++
		}
		if isPhraseEnumWord(leaf[start:i]) {
			return true
		}
	}
	return false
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
// internal hyphen, ASCII apostrophe, or typographic U+2019 apostrophe such as
// "Eco-Friendly" or "O'Brien") and invokes onWord for the whole word (when >= 3
// letters) and each internal letter run (when >= 3 letters). Returns the longest
// contiguous letter run (so "A-B-C" returns 1, not 3). Note: isPlainAlphaWord
// rejects combining marks (matching main). Zero heap allocations.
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
	return opts.IsKnownWordOrPhrase != nil && opts.IsKnownWordOrPhrase(word)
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
	if callKnownFn(opts.IsKnownRecordedValue, live) || callKnownFn(opts.SeenClear, live) {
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
//     earlier non-echoed answer (opts.IsKnownWordOrPhrase, backed by KnownSet's
//     isolated phrase-word index which also covers AddInboundFieldValue and
//     decoded JWT/base64-JSON claims without leaking JSON keys or answer
//     dates). One known recorded value or word disables the rule for the
//     entire column.
//  7. live does not match any recorded value (case-insensitively), is not
//     known as a whole value (opts.IsKnownWordOrPhrase,
//     opts.IsKnownRecordedPhrase, opts.IsKnownRecordedValue, opts.SeenClear),
//     and none of its words/subwords with >= 3 Unicode letters is known from
//     the open test's request or an earlier answer.
//
// Otherwise it returns (VerdictDifferent, "").
//
// For hot loops across many writes or many tests, prefer
// PrepareGeneratedPhraseColumn once per staging set (with set-wide options),
// GeneratedPhraseColumn.ForTest per open test, and MatchLive per live write.
func MatchGeneratedPhraseColumnVerdict(isWrite bool, recordedValues []string, live string, opts Options) (Verdict, string) {
	if !isWrite || opts.SetWidePhraseOnly || opts.IndexIncomplete || len(opts.SkippedBodies) > 0 || opts.IsKnownWordOrPhrase == nil || isDeniedRandomCodeFieldName(opts.FieldName) {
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
	valid                 bool
	specializedForTest    bool
	specializedRecordedAt time.Time
	specializedOwner      *KnownSet
	recCount              int
	recordedFolded        map[uint64]struct{}
	outsideCheckHashes    []uint64
	recorded              []string
	checkedRecClearCount  bool
	prepFieldName         string
}

// PrepareGeneratedPhraseColumn validates recordedValues once against all
// recorded-side rules of MatchGeneratedPhraseColumnVerdict and returns an
// immutable GeneratedPhraseColumn.
//
// Pass opts.FieldName and opts.IsKnownWordOrPhrase (e.g. from
// DynamicValSetPhraseOptions for set-wide preparation reused across tests via
// ForTest, or the open test's combined DynamicValOptions for single-test use).
// Fails closed (Valid()==false) when opts.IsKnownWordOrPhrase is nil,
// opts.IndexIncomplete is true, or len(opts.SkippedBodies) > 0.
func PrepareGeneratedPhraseColumn(recordedValues []string, opts Options) GeneratedPhraseColumn {
	if opts.IndexIncomplete || len(opts.SkippedBodies) > 0 || opts.IsKnownWordOrPhrase == nil || isDeniedRandomCodeFieldName(opts.FieldName) {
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
	exactSeen := make(map[string]struct{}, len(recordedValues))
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
			if _, seenExact := exactSeen[r]; !seenExact {
				exactSeen[r] = struct{}{}
				uniqueRec = append(uniqueRec, r)
			}
			continue
		}
		if isDisqualifiedRecordedPhrase(opts, r) {
			return GeneratedPhraseColumn{}
		}
		folded[rh] = struct{}{}
		exactSeen[r] = struct{}{}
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
// DynamicValOptions, covering KnownSet's isolated outsidePhraseWordHashes from
// inbound requests, inbound field values, decoded JWT/base64-JSON claims, and
// earlier non-echoed answers), it checks all recorded phrases and >=3-letter
// words against the open test's inbound index in O(min(|inbound|, |recorded|))
// with zero allocations, avoiding O(T*N) re-preparation across thousands of
// tests.
func (c GeneratedPhraseColumn) ForTest(testOpts Options) GeneratedPhraseColumn {
	if !c.valid || testOpts.SetWidePhraseOnly || testOpts.IndexIncomplete || len(testOpts.SkippedBodies) > 0 || testOpts.IsKnownWordOrPhrase == nil {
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
		if testOpts.RecClearCount != nil {
			for _, r := range c.recorded {
				if testOpts.RecClearCount(r) > 1 {
					return GeneratedPhraseColumn{}
				}
			}
		}
		out := c
		out.specializedForTest = true
		out.specializedRecordedAt = testOpts.RecordedAt
		out.specializedOwner = testOpts.PhraseScopeOwner
		out.prepFieldName = testOpts.FieldName
		out.checkedRecClearCount = testOpts.RecClearCount != nil
		return out
	}
	for _, r := range c.recorded {
		if isDisqualifiedRecordedPhrase(testOpts, r) {
			return GeneratedPhraseColumn{}
		}
	}
	out := c
	out.specializedForTest = true
	out.specializedRecordedAt = testOpts.RecordedAt
	out.specializedOwner = testOpts.PhraseScopeOwner
	out.prepFieldName = testOpts.FieldName
	out.checkedRecClearCount = testOpts.RecClearCount != nil
	return out
}

// MatchLive checks a single live value against a prepared
// GeneratedPhraseColumn. It enforces identical semantics to
// MatchGeneratedPhraseColumnVerdict for the open test opts it was prepared
// (or specialized via ForTest) with, and is safe for concurrent use from
// multiple goroutines. If called on a column that was NOT passed through
// ForTest, or passed options belonging to another test or a later/zero
// RecordedAt where newer answers may be visible, MatchLive also re-checks all
// recorded phrases and words against opts so it never diverges from one-shot.
// If RecClearCount was omitted at Prepare/ForTest time and supplied late at
// MatchLive time, MatchLive checks every exact recorded value (including case
// variants) against it rather than silently skipping it.
func (c GeneratedPhraseColumn) MatchLive(isWrite bool, live string, opts Options) (Verdict, string) {
	if !c.valid || !isWrite || opts.SetWidePhraseOnly || opts.IndexIncomplete || len(opts.SkippedBodies) > 0 || opts.IsKnownWordOrPhrase == nil {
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
	needRecordedCheck := !c.specializedForTest ||
		c.specializedOwner == nil ||
		c.specializedOwner != opts.PhraseScopeOwner ||
		(!c.specializedRecordedAt.IsZero() && (opts.RecordedAt.IsZero() || opts.RecordedAt.After(c.specializedRecordedAt)))
	if needRecordedCheck {
		if opts.AnyKnownWordOrPhraseIn != nil {
			if opts.AnyKnownWordOrPhraseIn(c.outsideCheckHashes) {
				return VerdictDifferent, ""
			}
		} else {
			for _, r := range c.recorded {
				if isDisqualifiedRecordedPhrase(opts, r) {
					return VerdictDifferent, ""
				}
			}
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

	if (!c.checkedRecClearCount || needRecordedCheck) && opts.RecClearCount != nil {
		for _, r := range c.recorded {
			if opts.RecClearCount(r) > 1 {
				return VerdictDifferent, ""
			}
		}
	}

	return VerdictUnclear, GeneratedPhraseColumnReason
}
