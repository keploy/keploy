package generic

import (
	"bytes"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
)

func isMaskedAlnum(b byte) bool {
	return ('a' <= b && b <= 'z') || ('A' <= b && b <= 'Z') || ('0' <= b && b <= '9')
}

func isMaskedInnerChar(b byte) bool {
	if isMaskedAlnum(b) {
		return true
	}
	switch b {
	case '_', '-', '.', '+', '[', ']':
		return true
	}
	return false
}

func isMaskedTokenChar(b byte) bool {
	if isMaskedInnerChar(b) {
		return true
	}
	switch b {
	case ':', '/', '=':
		return true
	}
	return false
}

func hasASCIIWhitespace(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
			return true
		}
	}
	return false
}

func chunksHaveASCIIWhitespace(chunks [][]byte) bool {
	for _, ch := range chunks {
		for _, b := range ch {
			switch b {
			case ' ', '\t', '\r', '\n':
				return true
			}
		}
	}
	return false
}

// sameMaskedByte reports whether a live byte matches a masked recorded text
// byte: format-preserving redaction replaces alphanumeric bytes with
// alphanumeric bytes and preserves separator/punctuation/whitespace bytes.
func sameMaskedByte(rec, live byte) bool {
	if isMaskedAlnum(rec) {
		return isMaskedAlnum(live)
	}
	return live == rec
}

func maskedBytesMatch(rec, live []byte, binary bool) bool {
	if len(rec) != len(live) {
		return false
	}
	if binary {
		return true
	}
	for i := range rec {
		if !sameMaskedByte(rec[i], live[i]) {
			return false
		}
	}
	return true
}

// maskedPieceChunksMatch reports whether live chunks match a masked (obfuscated)
// recorded piece. A masked login user, tag, or secret may differ in length
// without causing a refusal; a single-token masked piece rejects multi-word
// commands (whitespace) and a whitespace-bearing masked piece keeps command
// verb alignment when lengths differ.
func maskedPieceChunksMatch(p models.Payload, chunks [][]byte) bool {
	if len(p.Message) != 1 {
		return false
	}
	msg := p.Message[0]
	total := totalBytes(chunks)
	if msg.Type == models.String && msg.Data == "" {
		return total == 0
	}
	if total == 0 {
		return false
	}
	switch msg.Type {
	case models.String:
		if msg.Data == "[REDACTED]" {
			return true
		}
		if !hasASCIIWhitespace(msg.Data) {
			return !chunksHaveASCIIWhitespace(chunks)
		}
		if total == len(msg.Data) {
			pos := 0
			same := true
			for _, ch := range chunks {
				for _, b := range ch {
					if pos >= len(msg.Data) || !sameMaskedByte(msg.Data[pos], b) {
						same = false
						break
					}
					pos++
				}
				if !same {
					break
				}
			}
			if same && pos == len(msg.Data) {
				return true
			}
		}
		// Variable-length masked piece containing whitespace (e.g.
		// "AUTH KEY_abc12345" vs "AUTH SHORT_KEY"): require the leading command
		// token (when it is a plain command verb) to match.
		if total > maxGenericDynamicValBytes {
			return false
		}
		recFields := strings.Fields(msg.Data)
		liveFields := strings.Fields(string(joinChunksBounded(chunks, total)))
		if len(recFields) == 0 || len(liveFields) == 0 {
			return false
		}
		if isPlainCommandVerb(recFields[0]) && isPlainCommandVerb(liveFields[0]) && recFields[0] != liveFields[0] {
			return false
		}
		return len(recFields) == len(liveFields)
	case binaryPayload:
		if _, err := util.DecodeBase64(msg.Data); err != nil {
			return false
		}
		return true
	default:
		return false
	}
}

// inlineMaskedBytesMatch reports whether rec and live differ ONLY in a single
// inline value masked by nc (possibly with a different length), while all
// surrounding unmasked bytes match literally.
func inlineMaskedBytesMatch(rec, live []byte, nc *util.NoiseChecker) bool {
	if len(rec) == 0 || len(live) == 0 || nc == nil {
		return false
	}
	if !nc.IsNoisyWithin(string(rec)) {
		return false
	}
	minLen := min(len(rec), len(live))
	p := 0
	for p < minLen && rec[p] == live[p] {
		p++
	}
	s := 0
	for s < len(rec)-p && s < len(live)-p && rec[len(rec)-1-s] == live[len(live)-1-s] {
		s++
	}
	lo := p
	hi := len(rec) - s
	if lo > hi {
		return false
	}
	if !nc.IsNoisy(string(rec[lo:hi])) {
		// Expand first with inner token chars excluding structural delimiters
		// ('=', ':', '/'), so shared prefixes/suffixes inside key=secret,
		// user:secret, or /path/secret never cross into unmasked delimiters.
		loIn, hiIn := lo, hi
		for loIn > 0 && isMaskedInnerChar(rec[loIn-1]) {
			loIn--
		}
		for hiIn < len(rec) && isMaskedInnerChar(rec[hiIn]) {
			hiIn++
		}
		if nc.IsNoisy(string(rec[loIn:hiIn])) {
			lo, hi = loIn, hiIn
		} else {
			// Also allow trailing '=' base64 padding after inner token chars.
			hiPad := hiIn
			for hiPad < len(rec) && rec[hiPad] == '=' {
				hiPad++
			}
			if hiPad > hiIn && nc.IsNoisy(string(rec[loIn:hiPad])) {
				lo, hi = loIn, hiPad
			} else {
				for lo > 0 && isMaskedTokenChar(rec[lo-1]) {
					lo--
				}
				for hi < len(rec) && isMaskedTokenChar(rec[hi]) {
					hi++
				}
				if !nc.IsNoisy(string(rec[lo:hi])) {
					return false
				}
			}
		}
	}
	recSuffixLen := len(rec) - hi
	if lo+recSuffixLen > len(live) {
		return false
	}
	if !bytes.Equal(rec[:lo], live[:lo]) || !bytes.Equal(rec[hi:], live[len(live)-recSuffixLen:]) {
		return false
	}
	rTok := rec[lo:hi]
	lTok := live[lo : len(live)-recSuffixLen]
	if len(lTok) == 0 {
		return false
	}
	if lo > 0 && rec[lo-1] == '"' && hi < len(rec) && rec[hi] == '"' {
		if bytes.ContainsAny(lTok, "\"\r\n") {
			return false
		}
	} else if string(rTok) == "[REDACTED]" {
		if bytes.ContainsAny(lTok, "\r\n") {
			return false
		}
	} else if !hasASCIIWhitespace(string(rTok)) && hasASCIIWhitespace(string(lTok)) {
		return false
	}
	return true
}

// hasWholeMaskedBinaryPiece reports whether recorded contains any whole binary
// piece (Type == binaryPayload) marked noisy by nc (fail-closed binary secret
// whole-payload redaction). Such recordings are never matched eagerly at Pass 2;
// they are treated as Unclear and ranked last in Door (d).
func hasWholeMaskedBinaryPiece(recorded []models.Payload, nc *util.NoiseChecker) bool {
	if len(recorded) == 0 || nc == nil {
		return false
	}
	for _, p := range recorded {
		if len(p.Message) != 1 {
			continue
		}
		msg := p.Message[0]
		if msg.Type == binaryPayload && nc.IsNoisy(msg.Data) {
			return true
		}
	}
	return false
}

// isRecordedMasked reports whether r matches recorded under exact matching when
// some recorded pieces (or inline values) were masked by secret masking
// (nc.IsNoisy / nc.IsNoisyWithin): every non-masked piece matches byte-for-byte
// literally, and masked pieces/values may differ in length.
func (r *sentRequest) isRecordedMasked(recorded []models.Payload, nc *util.NoiseChecker) bool {
	if len(recorded) == 0 || nc == nil {
		return false
	}
	var scratch []byte
	ensureScratch := func() {
		if scratch == nil {
			scratch = make([]byte, streamScratchSize)
		}
	}
	matchPiece := func(p models.Payload, chunks [][]byte) bool {
		if len(p.Message) != 1 {
			return false
		}
		if nc.IsNoisy(p.Message[0].Data) {
			return maskedPieceChunksMatch(p, chunks)
		}
		if isRecordedBytesChunks(p, chunks, ensureScratch, &scratch) {
			return true
		}
		if p.Message[0].Type == models.String && nc.IsNoisyWithin(p.Message[0].Data) {
			total := totalBytes(chunks)
			if total > maxGenericDynamicValBytes {
				return false
			}
			return inlineMaskedBytesMatch([]byte(p.Message[0].Data), joinChunksBounded(chunks, total), nc)
		}
		return false
	}

	if len(recorded) == len(r.pieces) {
		ok := true
		for i, piece := range r.pieces {
			if !matchPiece(recorded[i], [][]byte{piece}) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}

	sum, aligned := 0, len(recorded) == len(r.pieces)
	for i, p := range recorded {
		n := recordedPieceLen(p)
		if n < 0 {
			return false
		}
		sum += n
		aligned = aligned && n == len(r.pieces[i])
	}
	if !aligned && sum == r.total {
		ci, co := 0, 0
		var span [][]byte
		matchedFixed := true
		for _, p := range recorded {
			n := recordedPieceLen(p)
			span = span[:0]
			rem := n
			for rem > 0 {
				for ci < len(r.pieces) && co >= len(r.pieces[ci]) {
					ci++
					co = 0
				}
				if ci >= len(r.pieces) {
					matchedFixed = false
					break
				}
				avail := r.pieces[ci][co:]
				take := min(rem, len(avail))
				span = append(span, avail[:take])
				rem -= take
				co += take
			}
			if !matchedFixed || !matchPiece(p, span) {
				matchedFixed = false
				break
			}
		}
		if matchedFixed {
			return true
		}
	}

	// Variable-length masked piece or inline-masked coalesced exchange: match
	// literal non-masked prefix and suffix pieces around a single masked piece,
	// or compare an inline-masked single-piece recording against flattened live.
	if r.total > maxGenericDynamicValBytes {
		return false
	}
	liveFlat := joinChunksBounded(r.pieces, r.total)
	if len(recorded) == 1 && len(recorded[0].Message) == 1 {
		msg := recorded[0].Message[0]
		if nc.IsNoisy(msg.Data) {
			return maskedPieceChunksMatch(recorded[0], [][]byte{liveFlat})
		}
		if msg.Type == models.String && nc.IsNoisyWithin(msg.Data) {
			return inlineMaskedBytesMatch([]byte(msg.Data), liveFlat, nc)
		}
		return false
	}
	firstNoisy, lastNoisy := -1, -1
	for i, p := range recorded {
		if len(p.Message) != 1 {
			return false
		}
		if nc.IsNoisy(p.Message[0].Data) {
			if firstNoisy == -1 {
				firstNoisy = i
			}
			lastNoisy = i
		}
	}
	if firstNoisy == -1 || firstNoisy != lastNoisy {
		return false
	}
	lo := 0
	for i := 0; i < firstNoisy; i++ {
		b, ok := decodeGenericPayloadPiece(recorded[i], maxGenericDynamicValBytes)
		if !ok || lo+len(b) > len(liveFlat) || !bytes.Equal(liveFlat[lo:lo+len(b)], b) {
			return false
		}
		lo += len(b)
	}
	hi := len(liveFlat)
	for i := len(recorded) - 1; i > lastNoisy; i-- {
		b, ok := decodeGenericPayloadPiece(recorded[i], maxGenericDynamicValBytes)
		if !ok || hi-len(b) < lo || !bytes.Equal(liveFlat[hi-len(b):hi], b) {
			return false
		}
		hi -= len(b)
	}
	if lo >= hi {
		return false
	}
	return maskedPieceChunksMatch(recorded[firstNoisy], [][]byte{liveFlat[lo:hi]})
}

// isExactOrMaskedMatch reports whether matched answered reqBuff either
// byte-for-byte literally or via a valid masked-piece match (so outside-test
// exact or masked serves do not burn the relaxed-fallback Info notice).
func isExactOrMaskedMatch(matched *models.Mock, reqBuff [][]byte) bool {
	if sentAsRecorded(matched, reqBuff) {
		return true
	}
	if matched == nil || !genericMockHasRequestMask(matched) || len(matched.Noise) == 0 {
		return false
	}
	return newSentRequest(reqBuff).isRecordedMasked(matched.Spec.GenericRequests, util.NewNoiseChecker(matched.Noise))
}
