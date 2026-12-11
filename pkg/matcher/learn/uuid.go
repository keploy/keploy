package learn

import (
	"slices"
	"strings"
)

// isHexByte reports whether c is an ASCII hexadecimal digit.
func isHexByte(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func lowerHexByte(c byte) byte {
	if c >= 'A' && c <= 'F' {
		return c + ('a' - 'A')
	}
	return c
}

// isCanonicalUUID reports whether s is one canonical 36-byte UUID text:
// 32 ASCII hex digits in groups of 8, 4, 4, 4 and 12 joined by '-'.
func isCanonicalUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if s[i] != '-' {
				return false
			}
			continue
		}
		if !isHexByte(s[i]) {
			return false
		}
	}
	return true
}

// isOpaqueRFC4122UUID reports whether s is a canonical non-time-ordered
// RFC 4122 / RFC 9562 UUID: version nibble in {3, 4, 5, 8} (excluding
// time-ordered versions 1, 6 and 7, which stay on the instant/word path,
// and nil/max 0/f) and RFC 4122 variant nibble in {8, 9, a, b, A, B}.
func isOpaqueRFC4122UUID(s string) bool {
	if !isCanonicalUUID(s) {
		return false
	}
	switch s[14] {
	case '3', '4', '5', '8':
	default:
		return false
	}
	switch s[19] {
	case '8', '9', 'a', 'b', 'A', 'B':
		return true
	default:
		return false
	}
}

// uuidDiffBits returns the changed entropy in bits (4 bits per differing hex
// nibble, case-insensitive) between two canonical 36-byte UUID strings.
func uuidDiffBits(rec, live string) float64 {
	diff := 0
	for i := 0; i < 36; i++ {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		if lowerHexByte(rec[i]) != lowerHexByte(live[i]) {
			diff++
		}
	}
	return float64(diff * 4)
}

// uuidDiffMinBits is the minimum changed hex entropy (in bits, 4 per differing
// hex nibble) required for two canonical RFC 4122/9562 UUIDs to be treated as
// one atomic opaque token rather than split into hyphen-separated words.
const uuidDiffMinBits = 64

// uuidEqualShortGroups returns how many of the three 16-bit groups (groups
// 1, 2 and 3) of rec and live are equal, case-insensitively.
func uuidEqualShortGroups(rec, live string) int {
	eq := 0
	if strings.EqualFold(rec[9:13], live[9:13]) {
		eq++
	}
	if strings.EqualFold(rec[14:18], live[14:18]) {
		eq++
	}
	if strings.EqualFold(rec[19:23], live[19:23]) {
		eq++
	}
	return eq
}

// opaqueUUIDPair reports whether rec and live are two opaque RFC 4122/9562
// UUIDs of the same version carrying at least uuidDiffMinBits (64) bits of
// changed hex entropy between them, with both long groups (32-bit group 0 and
// 48-bit group 4) differing across runs and at most one 16-bit short group
// coinciding across runs.
//
// Rejects time-ordered UUIDs (v1, v6, v7), non-RFC-variant UUIDs (nil, max,
// non-8/9/a/b variant), structured IDs that keep a 32-bit prefix, a 48-bit
// suffix, or two or more 16-bit middle groups constant across runs, and
// low-entropy counter-style fake UUIDs.
// Accepts lowercase and uppercase v3/v4/v5/v8 UUIDs, including the 1-in-4096
// case where R and F accidentally share 16-bit word #2.
func opaqueUUIDPair(rec, live string) bool {
	return isOpaqueRFC4122UUID(rec) && isOpaqueRFC4122UUID(live) &&
		rec[14] == live[14] &&
		!strings.EqualFold(rec[0:8], live[0:8]) &&
		!strings.EqualFold(rec[24:36], live[24:36]) &&
		uuidEqualShortGroups(rec, live) <= 1 &&
		uuidDiffBits(rec, live) >= uuidDiffMinBits
}

// uuidAllGroups returns all five hyphen-separated hex groups of a canonical UUID.
func uuidAllGroups(u string) [5]string {
	return [5]string{u[0:8], u[9:13], u[14:18], u[19:23], u[24:36]}
}

// holdsUUIDPartialEvidence reports whether a place carries >= 32 bits of
// partial evidence for whole without holding whole itself: any long group
// (group 0 or 4, via holdsLong), or two or more distinct 16-bit short groups
// standing outside any canonical UUID at that place (pre-filtered by
// holdsLong, then confirmed by holdsShort).
func holdsUUIDPartialEvidence(holdsLong, holdsShort func(string) bool, whole string) bool {
	if holdsLong(whole) {
		return false
	}
	for _, w := range uuidLongWords(whole) {
		if holdsLong(w) {
			return true
		}
	}
	shorts := uuidShortWords(whole)
	var cand [3]string
	nCand := 0
	for i, sw := range shorts {
		dup := false
		for j := 0; j < i; j++ {
			if shorts[j] == sw {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		if holdsLong(sw) {
			cand[nCand] = sw
			nCand++
		}
	}
	if nCand < 2 {
		return false
	}
	matched := 0
	for i := 0; i < nCand; i++ {
		if holdsShort(cand[i]) {
			matched++
			if matched >= 2 {
				return true
			}
		}
	}
	return false
}

// heldOutsideCanonicalUUID reports whether w appears as a word of s (in any of
// readings 0..2: isWord, wordByte, idByte) inside an idByte token that is NOT
// a canonical RFC 4122/9562 UUID. Unrelated canonical UUIDs elsewhere in a
// recording therefore never trip the multi-short-group guard, while standalone
// short words and non-UUID tokens containing short words still fail closed.
func heldOutsideCanonicalUUID(s, w string) bool {
	if w == "" {
		return false
	}
	const allReadings = (1 << 0) | (1 << 1) | (1 << 2)
	by := uint8(allReadings)
	for i := 0; i < len(w); i++ {
		by &= wordMask[w[i]]
	}
	if by == 0 {
		return false
	}
	for off := 0; off <= len(s)-len(w); {
		i := strings.Index(s[off:], w)
		if i < 0 {
			return false
		}
		i += off
		var around uint8
		if i > 0 {
			around = wordMask[s[i-1]]
		}
		if e := i + len(w); e < len(s) {
			around |= wordMask[s[e]]
		}
		if by&^around != 0 {
			lo, hi := i, i+len(w)
			for lo > 0 && idByte(s[lo-1]) {
				lo--
			}
			for hi < len(s) && idByte(s[hi]) {
				hi++
			}
			if !isCanonicalUUID(s[lo:hi]) {
				return true
			}
		}
		off = i + 1
	}
	return false
}

// holdsShortOutsideUUID reports whether t holds short word w outside any
// canonical UUID token in its text or derived forms.
func (t *readerText) holdsShortOutsideUUID(w string) bool {
	if t == nil || t.ruledOut(w) {
		return false
	}
	var text string
	var held bool
	forms, scanned, ok := indexOnce(t, func(e *readerEntry) *answer[string] { return &e.forms },
		uncapped(func(s string, _ []rawField) string { text = s; return t.formsOf(s) }), textBytes,
		func(s string, _ []rawField) {
			held = slices.ContainsFunc(textForms(s), func(f string) bool {
				return heldOutsideCanonicalUUID(f, w)
			})
		})
	if scanned || !ok {
		return held
	}
	if t.e.forms.ok {
		text = t.e.text
	}
	return heldOutsideCanonicalUUID(text, w) || heldOutsideCanonicalUUID(forms, w)
}

// answerListsHoldTwoShortsOutsideUUID reports whether l holds at least two
// distinct 16-bit short groups of whole inside non-UUID idByte tokens.
func answerListsHoldTwoShortsOutsideUUID(l answerLists, whole string) bool {
	shorts := uuidShortWords(whole)
	var distinct [3]string
	nDistinct := 0
	for i, sw := range shorts {
		dup := false
		for j := 0; j < i; j++ {
			if shorts[j] == sw {
				dup = true
				break
			}
		}
		if !dup {
			distinct[nDistinct] = sw
			nDistinct++
		}
	}
	if nDistinct < 2 {
		return false
	}
	matched := 0
	for i := 0; i < nDistinct; i++ {
		sw := distinct[i]
		found := false
		for _, lists := range [][][]string{l.words, l.stamped} {
			if len(lists) <= 2 {
				continue
			}
			for _, tok := range lists[2] {
				if heldOutsideCanonicalUUID(tok, sw) {
					found = true
					break
				}
			}
			if found {
				break
			}
		}
		if found {
			matched++
			if matched >= 2 {
				return true
			}
		}
	}
	return false
}

// uuidLongWords returns the >= 32-bit hex groups of a canonical UUID:
// group 0 (8 hex, 32 bits) and group 4 (12 hex, 48 bits).
func uuidLongWords(u string) [2]string {
	return [2]string{u[0:8], u[24:36]}
}

// uuidShortWords returns the three 16-bit hex groups of a canonical UUID:
// group 1, group 2 (version), and group 3 (variant).
func uuidShortWords(u string) [3]string {
	return [3]string{u[9:13], u[14:18], u[19:23]}
}

// pruneOpaqueUUIDShortWords drops the 16-bit sub-words (groups 1..3) of
// opaque RFC 4122/9562 UUID pairs from the finer word readings (isWord,
// wordByte) and pieces of d so unrelated earlier UUIDs sharing a 4-hex group
// cannot trigger false refusals in ClassifyFollowing / ClassifyGiven. The whole
// 36-byte UUID stays in readings[2] (idByte), and the >= 32-bit groups
// (groups 0 and 4) stay in readings[0..1] and pieces to preserve fail-closed
// behavior.
func (d *valueDrift) pruneOpaqueUUIDShortWords(forms [][2]string) {
	if len(d.lost) < 2 || len(d.gained) < 2 {
		return
	}
	var inside, outside [2]map[string]bool
	for _, f := range forms {
		rIDs, lIDs := wordsBy(f[0], idByte), wordsBy(f[1], idByte)
		aligned := len(rIDs) == len(lIDs)
		opaqueIdx := map[int]bool{}
		if aligned {
			for j := range rIDs {
				if opaqueUUIDPair(rIDs[j], lIDs[j]) {
					opaqueIdx[j] = true
					for side, u := range [2]string{rIDs[j], lIDs[j]} {
						if inside[side] == nil {
							inside[side] = map[string]bool{}
						}
						for _, sw := range uuidShortWords(u) {
							inside[side][sw] = true
						}
					}
				}
			}
		}
		for side, ids := range [2][]string{rIDs, lIDs} {
			for j, id := range ids {
				if opaqueIdx[j] {
					continue
				}
				if outside[side] == nil {
					outside[side] = map[string]bool{}
				}
				for _, word := range []func(byte) bool{isWord, wordByte} {
					for _, w := range wordsBy(id, word) {
						outside[side][w] = true
					}
				}
			}
		}
	}
	if len(inside[0]) == 0 && len(inside[1]) == 0 {
		return
	}
	for w := range inside[0] {
		if !outside[0][w] {
			if d.prunedShort[0] == nil {
				d.prunedShort[0] = map[string]bool{}
			}
			d.prunedShort[0][w] = true
			for r := 0; r < 2; r++ {
				delete(d.lost[r], w)
				delete(d.movedRec[r], w)
			}
		}
	}
	for w := range inside[1] {
		if !outside[1][w] {
			if d.prunedShort[1] == nil {
				d.prunedShort[1] = map[string]bool{}
			}
			d.prunedShort[1][w] = true
			for r := 0; r < 2; r++ {
				delete(d.gained[r], w)
				delete(d.movedLive[r], w)
			}
		}
	}
	if len(d.pieces) > 0 {
		keptPieces := d.pieces[:0]
		keptWords := d.pieceWords[:0]
		for i, p := range d.pieces {
			if d.prunedShort[0][p.rec] && d.prunedShort[1][p.live] {
				continue
			}
			keptPieces = append(keptPieces, p)
			keptWords = append(keptWords, d.pieceWords[i])
		}
		d.pieces = keptPieces
		d.pieceWords = keptWords
	}
}
