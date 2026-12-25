package http

import (
	"math/bits"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
)

const (
	// maxTextRankScanBytes bounds word-overlap scanning on very large unclear
	// text values (matching dynamicval's 256 KiB verdict scan cap).
	maxTextRankScanBytes = 256 * 1024

	// maxIndexedTextWordsPerLeaf bounds distinct text words indexed from any
	// single leaf so an early large system prompt cannot starve later fields
	// such as user prompt messages.
	maxIndexedTextWordsPerLeaf = 512

	// maxIndexedTextWordsPerRec bounds total distinct text word hashes stored
	// per recording in equalLeafBucket.textPostings so index memory stays
	// bounded while preserving exact total word counts for Dice/F1.
	maxIndexedTextWordsPerRec = 2048

	// maxTextPostingSteps bounds total posting entries inspected per call when
	// ranking text-word overlap in equalLeafBucket.proposeWithText.
	maxTextPostingSteps = 1024

	// maxLowOverlapTextProbes bounds candidate evaluations in large (>16)
	// indexed buckets once the top proposals returned by proposeWithText all
	// show low (<50%) text overlap, keeping 2,000-write random prose/English/
	// lorem pools near O(1) while preserving full ranking for matching prompts.
	maxLowOverlapTextProbes = 2
)

// equalLeafProposalMeta carries bucket-level text-word match metadata returned
// by equalLeafBucket.proposeWithText so both strictDynamicValServe and
// strictIndexedDynamicOrBinaryFast share one fast-stop decision.
type equalLeafProposalMeta struct {
	fromTextIndex       bool
	maxTextWordHits     int
	liveHadUbiqTextWord bool
	bucketTextLenVaries bool
}

func isTextRankSpace(c byte) bool {
	return c == ' ' || (c <= '\r' && (c == '\t' || c == '\n' || c == '\r'))
}

func isTextRankTrimPunct(c byte) bool {
	switch c {
	case '.', ',', '!', '?', ';', ':', '\'', '"', '(', ')', '[', ']':
		return true
	}
	return false
}

// nextTextRankWord scans the next whitespace-delimited token in s from pos,
// trimming outer sentence punctuation identically to dynamicval's free-text
// tokenizer.
func nextTextRankWord(s string, pos int) (lo, hi, nextPos int, ok bool) {
	n := len(s)
	for pos < n {
		for pos < n && isTextRankSpace(s[pos]) {
			pos++
		}
		if pos >= n {
			return 0, 0, n, false
		}
		start := pos
		for pos < n {
			c := s[pos]
			if c <= ' ' && isTextRankSpace(c) {
				break
			}
			pos++
		}
		end := pos
		for start < end && isTextRankTrimPunct(s[start]) {
			start++
		}
		for end > start && isTextRankTrimPunct(s[end-1]) {
			end--
		}
		if start < end {
			return start, end, pos, true
		}
	}
	return 0, 0, n, false
}

func hasAtLeastTextWords(s string, need int) bool {
	pos := 0
	count := 0
	for count < need {
		_, _, nextPos, ok := nextTextRankWord(s, pos)
		if !ok {
			return false
		}
		count++
		pos = nextPos
	}
	return true
}

func isTextRankDateOrTimeToken(s string) bool {
	n := len(s)
	if n < 5 || n > 40 {
		return false
	}
	isDig := func(c byte) bool { return c >= '0' && c <= '9' }
	isAllDig := func(t string) bool {
		for i := 0; i < len(t); i++ {
			if !isDig(t[i]) {
				return false
			}
		}
		return len(t) > 0
	}
	isTimeSuffix := func(t string) bool {
		if len(t) == 0 {
			return true
		}
		i := 0
		if t[i] == '.' {
			i++
			start := i
			for i < len(t) && isDig(t[i]) {
				i++
			}
			if i == start {
				return false
			}
		}
		if i == len(t) {
			return true
		}
		if (t[i] == 'Z' || t[i] == 'z') && i+1 == len(t) {
			return true
		}
		if (t[i] == '+' || t[i] == '-') && (len(t)-i == 6 || len(t)-i == 5) {
			rest := t[i+1:]
			if len(rest) == 5 && isDig(rest[0]) && isDig(rest[1]) && rest[2] == ':' && isDig(rest[3]) && isDig(rest[4]) {
				return true
			}
			if len(rest) == 4 && isAllDig(rest) {
				return true
			}
		}
		return false
	}
	// HH:MM (5 bytes, valid 24-hour clock).
	if n == 5 && isDig(s[0]) && isDig(s[1]) && s[2] == ':' && isDig(s[3]) && isDig(s[4]) {
		hh := (s[0]-'0')*10 + (s[1] - '0')
		mm := (s[3]-'0')*10 + (s[4] - '0')
		return hh <= 23 && mm <= 59
	}
	// Compact YYYYMMDD (8 digits in 1900..2199).
	if n == 8 && isAllDig(s) && ((s[0] == '1' && s[1] == '9') || (s[0] == '2' && (s[1] == '0' || s[1] == '1'))) {
		mm := (s[4]-'0')*10 + (s[5] - '0')
		dd := (s[6]-'0')*10 + (s[7] - '0')
		return mm >= 1 && mm <= 12 && dd >= 1 && dd <= 31
	}
	// HH:MM:SS with optional fractional seconds or Z/offset suffix.
	if n >= 8 && isDig(s[0]) && isDig(s[1]) && s[2] == ':' && isDig(s[3]) && isDig(s[4]) && s[5] == ':' && isDig(s[6]) && isDig(s[7]) {
		hh := (s[0]-'0')*10 + (s[1] - '0')
		mm := (s[3]-'0')*10 + (s[4] - '0')
		ss := (s[6]-'0')*10 + (s[7] - '0')
		return hh <= 23 && mm <= 59 && ss <= 60 && isTimeSuffix(s[8:])
	}
	// YYYY-MM-DD, YYYY/MM/DD, YYYY.MM.DD, or RFC3339/ISO timestamp starting with YYYY-MM-DDT...
	if n >= 10 && isDig(s[0]) && isDig(s[1]) && isDig(s[2]) && isDig(s[3]) &&
		(s[4] == '-' || s[4] == '/' || s[4] == '.') && s[7] == s[4] &&
		isDig(s[5]) && isDig(s[6]) && isDig(s[8]) && isDig(s[9]) {
		return n == 10 || ((s[10] == 'T' || s[10] == 't') && n >= 16)
	}
	// DD/MM/YYYY, DD.MM.YYYY, DD-MM-YYYY.
	if n == 10 && isDig(s[0]) && isDig(s[1]) &&
		(s[2] == '-' || s[2] == '/' || s[2] == '.') && s[5] == s[2] &&
		isDig(s[3]) && isDig(s[4]) && isDig(s[6]) && isDig(s[7]) && isDig(s[8]) && isDig(s[9]) {
		return true
	}
	// DD-Mon-YYYY or YYYY-Mon-DD (11 bytes, ASCII month letters).
	if n == 11 {
		isAlpha := func(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }
		if s[2] == '-' && s[6] == '-' && isDig(s[0]) && isDig(s[1]) && isAlpha(s[3]) && isAlpha(s[4]) && isAlpha(s[5]) && isAllDig(s[7:11]) {
			return true
		}
		if s[4] == '-' && s[8] == '-' && isAllDig(s[0:4]) && isAlpha(s[5]) && isAlpha(s[6]) && isAlpha(s[7]) && isDig(s[9]) && isDig(s[10]) {
			return true
		}
	}
	return false
}

func hashTextRankWordLowerFNV64(s string, lo, hi int) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	var h uint64 = offset64
	for i := lo; i < hi; i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		h ^= uint64(c)
		h *= prime64
	}
	if h == 0 {
		h = 1
	}
	return h
}

// orderedTextWordOverlap returns the case-insensitive ordered word overlap
// (longest common subsequence length of lowercased words) and total word counts
// for recVal and liveVal so callers can compare normalized Dice/F1 similarity
// 2*common/(recWords+liveWords) with exact integer arithmetic.
func orderedTextWordOverlap(recVal, liveVal string) (common, recWords, liveWords int) {
	if len(recVal) > maxTextRankScanBytes {
		recVal = recVal[:maxTextRankScanBytes]
	}
	if len(liveVal) > maxTextRankScanBytes {
		liveVal = liveVal[:maxTextRankScanBytes]
	}
	const (
		stackWords     = 1024
		exactLCSMax    = 1024
		stackTableSize = 4096
	)
	var recBuf [stackWords]uint64
	var liveBuf [stackWords]uint64
	recHashes := recBuf[:0]
	liveHashes := liveBuf[:0]

	pos := 0
	for {
		lo, hi, nextPos, ok := nextTextRankWord(recVal, pos)
		if !ok {
			break
		}
		pos = nextPos
		if isTextRankDateOrTimeToken(recVal[lo:hi]) {
			continue
		}
		recHashes = append(recHashes, hashTextRankWordLowerFNV64(recVal, lo, hi))
	}
	pos = 0
	for {
		lo, hi, nextPos, ok := nextTextRankWord(liveVal, pos)
		if !ok {
			break
		}
		pos = nextPos
		if isTextRankDateOrTimeToken(liveVal[lo:hi]) {
			continue
		}
		liveHashes = append(liveHashes, hashTextRankWordLowerFNV64(liveVal, lo, hi))
	}

	recWords = len(recHashes)
	liveWords = len(liveHashes)
	if recWords == 0 || liveWords == 0 {
		return 0, recWords, liveWords
	}

	// Trim equal words at start and end.
	prefix := 0
	for prefix < recWords && prefix < liveWords && recHashes[prefix] == liveHashes[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < recWords-prefix && suffix < liveWords-prefix &&
		recHashes[recWords-1-suffix] == liveHashes[liveWords-1-suffix] {
		suffix++
	}
	baseMatched := prefix + suffix
	a := recHashes[prefix : recWords-suffix]
	b := liveHashes[prefix : liveWords-suffix]
	if len(a) == 0 || len(b) == 0 {
		return baseMatched, recWords, liveWords
	}

	// Filter both remaining sequences to only words present in both sides
	// (preserving exact LCS).
	var stackKeys [stackTableSize]uint64
	var stackFlags [stackTableSize]uint8
	var keys []uint64
	var flags []uint8
	var tableMask uint64

	totalRem := len(a) + len(b)
	if totalRem*2 <= stackTableSize {
		keys = stackKeys[:]
		flags = stackFlags[:]
		tableMask = stackTableSize - 1
	} else {
		sz := stackTableSize
		need := totalRem * 2
		for sz < need {
			sz <<= 1
		}
		keys = make([]uint64, sz)
		flags = make([]uint8, sz)
		tableMask = uint64(sz - 1)
	}

	for _, h := range b {
		slot := h & tableMask
		for keys[slot] != 0 && keys[slot] != h {
			slot = (slot + 1) & tableMask
		}
		keys[slot] = h
		flags[slot] |= 1
	}
	aKeep := 0
	for _, h := range a {
		slot := h & tableMask
		for keys[slot] != 0 && keys[slot] != h {
			slot = (slot + 1) & tableMask
		}
		if keys[slot] == h && (flags[slot]&1) != 0 {
			flags[slot] |= 2
			a[aKeep] = h
			aKeep++
		}
	}
	if aKeep == 0 {
		return baseMatched, recWords, liveWords
	}
	bKeep := 0
	for _, h := range b {
		slot := h & tableMask
		for keys[slot] != 0 && keys[slot] != h {
			slot = (slot + 1) & tableMask
		}
		if keys[slot] == h && (flags[slot]&2) != 0 {
			b[bKeep] = h
			bKeep++
		}
	}
	if bKeep == 0 {
		return baseMatched, recWords, liveWords
	}

	outer, inner := a[:aKeep], b[:bKeep]
	if len(outer) < len(inner) {
		outer, inner = inner, outer
	}
	var midMatched int
	if len(inner) <= exactLCSMax {
		midMatched = textRankBitParallelLCS1024(outer, inner)
	} else {
		// Rare > 1,024 filtered common words after prefix/suffix trim: fall
		// back to linear-time multiset overlap bounded by len(inner).
		counts := make(map[uint64]int, len(inner))
		for _, h := range inner {
			counts[h]++
		}
		for _, h := range outer {
			if c := counts[h]; c > 0 {
				counts[h] = c - 1
				midMatched++
			}
		}
	}
	return baseMatched + midMatched, recWords, liveWords
}

func textRankBitParallelLCS256(outer, inner []uint64) int {
	const (
		maxWords      = 4
		maskTableSize = 512
		maskTableMask = maskTableSize - 1
	)
	n := len(inner)
	if n == 0 || len(outer) == 0 {
		return 0
	}
	nWords := (n + 63) / 64

	var mKeys [maskTableSize]uint64
	var mID [maskTableSize]uint16
	var innerIDs [256]uint16
	uniq := 0
	for j, h := range inner {
		slot := h & maskTableMask
		for mKeys[slot] != 0 && mKeys[slot] != h {
			slot = (slot + 1) & maskTableMask
		}
		if mKeys[slot] == 0 {
			mKeys[slot] = h
			uniq++
			mID[slot] = uint16(uniq)
		}
		innerIDs[j] = mID[slot] - 1
	}

	var mBits [256 * maxWords]uint64
	for j := 0; j < n; j++ {
		mBits[int(innerIDs[j])*nWords+(j>>6)] |= uint64(1) << (uint(j) & 63)
	}

	var v [maxWords]uint64
	for w := 0; w < nWords; w++ {
		v[w] = ^uint64(0)
	}
	for _, h := range outer {
		slot := h & maskTableMask
		for mKeys[slot] != 0 && mKeys[slot] != h {
			slot = (slot + 1) & maskTableMask
		}
		id1 := mID[slot]
		if id1 == 0 {
			continue
		}
		base := int(id1-1) * nWords
		mask := mBits[base : base+nWords]
		var carry uint64
		for w := 0; w < nWords; w++ {
			vw := v[w]
			mw := mask[w]
			u := vw & mw
			var sum uint64
			sum, carry = bits.Add64(vw, u, carry)
			v[w] = sum | (vw &^ mw)
		}
	}

	zeros := 0
	for w := 0; w < nWords; w++ {
		vw := v[w]
		if w == nWords-1 {
			rem := n - w*64
			if rem < 64 {
				vw |= ^((uint64(1) << uint(rem)) - 1)
			}
		}
		zeros += bits.OnesCount64(^vw)
	}
	return zeros
}

func textRankBitParallelLCS1024(outer, inner []uint64) int {
	const (
		maxWords      = 16
		maskTableSize = 2048
		maskTableMask = maskTableSize - 1
	)
	n := len(inner)
	if n == 0 || len(outer) == 0 {
		return 0
	}
	if n <= 256 {
		return textRankBitParallelLCS256(outer, inner)
	}
	nWords := (n + 63) / 64

	var mKeys [maskTableSize]uint64
	var mID [maskTableSize]uint16
	var innerIDs [1024]uint16
	uniq := 0
	for j, h := range inner {
		slot := h & maskTableMask
		for mKeys[slot] != 0 && mKeys[slot] != h {
			slot = (slot + 1) & maskTableMask
		}
		if mKeys[slot] == 0 {
			mKeys[slot] = h
			uniq++
			mID[slot] = uint16(uniq)
		}
		innerIDs[j] = mID[slot] - 1
	}

	var mBits [1024 * maxWords]uint64
	for j := 0; j < n; j++ {
		mBits[int(innerIDs[j])*nWords+(j>>6)] |= uint64(1) << (uint(j) & 63)
	}

	var v [maxWords]uint64
	for w := 0; w < nWords; w++ {
		v[w] = ^uint64(0)
	}
	for _, h := range outer {
		slot := h & maskTableMask
		for mKeys[slot] != 0 && mKeys[slot] != h {
			slot = (slot + 1) & maskTableMask
		}
		id1 := mID[slot]
		if id1 == 0 {
			continue
		}
		base := int(id1-1) * nWords
		mask := mBits[base : base+nWords]
		var carry uint64
		for w := 0; w < nWords; w++ {
			vw := v[w]
			mw := mask[w]
			u := vw & mw
			var sum uint64
			sum, carry = bits.Add64(vw, u, carry)
			v[w] = sum | (vw &^ mw)
		}
	}

	zeros := 0
	for w := 0; w < nWords; w++ {
		vw := v[w]
		if w == nWords-1 {
			rem := n - w*64
			if rem < 64 {
				vw |= ^((uint64(1) << uint(rem)) - 1)
			}
		}
		zeros += bits.OnesCount64(^vw)
	}
	return zeros
}

// noteUnclearTextComparison records multi-word text similarity and reason
// signals for an unclear field comparison so both strictDynamicValServe and
// strictIndexedDynamicOrBinaryFast rank same-template and higher-overlap texts
// ahead of mostly different texts under both complete and incomplete indexes.
func (s *dynamicEvalState) noteUnclearTextComparison(recVal, liveVal, reason string) {
	switch reason {
	case dynamicval.ReasonMostlyDifferentText:
		s.mostlyDifferentTextCount++
	case dynamicval.ReasonSameTemplateDifferentEmbeddedDates:
		s.sameTemplateDatesCount++
	}
	if !hasAtLeastTextWords(recVal, 2) && !hasAtLeastTextWords(liveVal, 2) {
		return
	}
	s.hasMultiWordTextUnclear = true
	common, recW, liveW := orderedTextWordOverlap(recVal, liveVal)
	s.textOverlapNum += 2 * common
	s.textOverlapDen += recW + liveW
}

// compareUnclearCandidates returns > 0 if a ranks strictly better than b, < 0
// if b ranks strictly better than a, and 0 if they tie (preserving recorded
// order). Shared by both strictDynamicValServe and strictIndexedDynamicOrBinaryFast.
func compareUnclearCandidates(a, b dynamicMatchCandidate) int {
	if a.unclearCount != b.unclearCount {
		if a.unclearCount < b.unclearCount {
			return 1
		}
		return -1
	}
	if a.equalLeaves != b.equalLeaves {
		if a.equalLeaves > b.equalLeaves {
			return 1
		}
		return -1
	}
	if a.mostlyDifferentTextCount != b.mostlyDifferentTextCount {
		if a.mostlyDifferentTextCount < b.mostlyDifferentTextCount {
			return 1
		}
		return -1
	}
	if a.sameTemplateDatesCount != b.sameTemplateDatesCount {
		if a.sameTemplateDatesCount > b.sameTemplateDatesCount {
			return 1
		}
		return -1
	}
	if a.hasMultiWordTextUnclear != b.hasMultiWordTextUnclear {
		if !a.hasMultiWordTextUnclear {
			return 1
		}
		return -1
	}
	if a.hasMultiWordTextUnclear {
		aDen := a.textOverlapDen
		if aDen <= 0 {
			aDen = 1
		}
		bDen := b.textOverlapDen
		if bDen <= 0 {
			bDen = 1
		}
		lhs := int64(a.textOverlapNum) * int64(bDen)
		rhs := int64(b.textOverlapNum) * int64(aDen)
		if lhs != rhs {
			if lhs > rhs {
				return 1
			}
			return -1
		}
	}
	return 0
}

// filterBestUnclearCandidates returns the subset of cands tied for best under
// compareUnclearCandidates, ordered deterministically by recorded order.
func filterBestUnclearCandidates(cands []dynamicMatchCandidate) []dynamicMatchCandidate {
	if len(cands) <= 1 {
		return cands
	}
	best := cands[0]
	for _, c := range cands[1:] {
		if compareUnclearCandidates(c, best) > 0 {
			best = c
		}
	}
	out := make([]dynamicMatchCandidate, 0, len(cands))
	for _, c := range cands {
		if compareUnclearCandidates(c, best) == 0 {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return cands
	}
	if len(out) > 1 {
		// Restore recorded order among tied winners regardless of proposal order.
		for i := 1; i < len(out); i++ {
			for j := i; j > 0 && recordedBefore(out[j].mock, out[j-1].mock); j-- {
				out[j], out[j-1] = out[j-1], out[j]
			}
		}
	}
	return out
}

// isLowOverlapMostlyDifferentText reports whether cand's unclear fields are all
// low-overlap (<50% Dice/F1) differing multi-word texts with zero same-template
// embedded-date matches.
func isLowOverlapMostlyDifferentText(cand dynamicMatchCandidate) bool {
	if !cand.hasMultiWordTextUnclear || cand.sameTemplateDatesCount > 0 || cand.hasClockMismatch {
		return false
	}
	if cand.mostlyDifferentTextCount > 0 && cand.mostlyDifferentTextCount == cand.unclearCount {
		return true
	}
	return cand.allUnclearIndexIncomp && cand.textOverlapDen > 0 && cand.textOverlapNum*2 < cand.textOverlapDen
}

// canFastStopUnclearProposal reports whether the first evaluated unclear
// proposal can safely stop candidate scanning immediately without missing a
// closer text or equal-leaf recording later in the bucket. Shared by both
// strictDynamicValServe and strictIndexedDynamicOrBinaryFast.
func canFastStopUnclearProposal(
	baseOpts dynamicval.Options,
	cand dynamicMatchCandidate,
	maxEqual int,
	meta equalLeafProposalMeta,
) bool {
	if cand.hasMultiWordTextUnclear {
		// Hold back fast stops whenever multi-word text similarity could still
		// distinguish candidates. Fast-stop ONLY when the equal-leaf index
		// indexed both live and bucket text without truncation, found zero
		// exact-leaf hits, zero non-ubiquitous word hits, and either zero
		// ubiquitous word hits OR uniform recording text lengths (so ubiquitous
		// words cannot distinguish lengths).
		if !meta.fromTextIndex || maxEqual != 0 || meta.maxTextWordHits != 0 || (meta.liveHadUbiqTextWord && meta.bucketTextLenVaries) || cand.hasClockMismatch {
			return false
		}
		return isLowOverlapMostlyDifferentText(cand) ||
			cand.unclearAllPlainOpaque ||
			(baseOpts.IndexIncomplete && cand.allUnclearIndexIncomp)
	}
	return (baseOpts.IndexIncomplete && cand.allUnclearIndexIncomp && (!cand.hasClockMismatch || maxEqual == 0)) ||
		(maxEqual == 0 && !cand.hasClockMismatch && cand.unclearAllPlainOpaque)
}

// canStopIndexedTextScan reports whether a large (>16) indexed bucket scan has
// already established the optimal text candidate and can safely stop early:
//  1. Every evaluated proposal (at least maxLowOverlapTextProbes) had <50%
//     overlap (random prose / English / lorem write pools), with no length-
//     varying ubiquitous-word ambiguity; OR
//  2. All recordings in the bucket have uniform text length (!bucketTextLenVaries),
//     the top proposals already evaluated at maxTextWordHits tied without
//     finding a same-template embedded-date match (one-template mail/log pools),
//     or the next proposal has strictly fewer text-word hits than the current
//     best candidate.
func canStopIndexedTextScan(
	meta equalLeafProposalMeta,
	maxEqual int,
	lowOverlapProbes int,
	allLowOverlap bool,
	topHitTies int,
	bestSameTemplate bool,
	nextPropTextHits int,
	bestPropTextHits int,
) bool {
	if !meta.fromTextIndex || maxEqual != 0 {
		return false
	}
	if meta.liveHadUbiqTextWord && meta.bucketTextLenVaries {
		return false
	}
	if lowOverlapProbes >= maxLowOverlapTextProbes && allLowOverlap {
		return true
	}
	if !meta.bucketTextLenVaries && bestPropTextHits > 0 {
		if nextPropTextHits < bestPropTextHits {
			return true
		}
		if !bestSameTemplate && topHitTies >= maxLowOverlapTextProbes {
			return true
		}
	}
	return false
}
