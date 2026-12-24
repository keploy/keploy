package generic

import (
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
)

func isMaskedAlnum(b byte) bool {
	return ('a' <= b && b <= 'z') || ('A' <= b && b <= 'Z') || ('0' <= b && b <= '9')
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
// recorded piece by byte length and, for text pieces, character-class and
// separator shape at every byte.
func maskedPieceChunksMatch(p models.Payload, chunks [][]byte) bool {
	if len(p.Message) != 1 {
		return false
	}
	msg := p.Message[0]
	switch msg.Type {
	case models.String:
		if msg.Data == "[REDACTED]" {
			return totalBytes(chunks) > 0
		}
		recLen := len(msg.Data)
		if totalBytes(chunks) != recLen {
			return false
		}
		pos := 0
		for _, ch := range chunks {
			for _, b := range ch {
				if pos >= len(msg.Data) || !sameMaskedByte(msg.Data[pos], b) {
					return false
				}
				pos++
			}
		}
		return pos == len(msg.Data)
	case binaryPayload:
		dec, err := util.DecodeBase64(msg.Data)
		if err != nil {
			return false
		}
		return len(dec) == totalBytes(chunks)
	default:
		return false
	}
}

// isRecordedMasked reports whether r matches recorded under exact matching when
// some recorded pieces were masked by the obfuscator (nc.IsNoisy): every
// non-masked piece must match byte-for-byte literally, and every masked piece
// must match by byte length and character-class/separator shape.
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
		return isRecordedBytesChunks(p, chunks, ensureScratch, &scratch)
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
	if aligned || sum != r.total {
		return false
	}

	ci, co := 0, 0
	var span [][]byte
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
				return false
			}
			avail := r.pieces[ci][co:]
			take := min(rem, len(avail))
			span = append(span, avail[:take])
			rem -= take
			co += take
		}
		if !matchPiece(p, span) {
			return false
		}
	}
	return true
}

// isExactOrMaskedMatch reports whether matched answered reqBuff either
// byte-for-byte literally or via a valid masked-piece match (so outside-test
// exact or masked serves do not burn the relaxed-fallback Info notice).
func isExactOrMaskedMatch(matched *models.Mock, reqBuff [][]byte) bool {
	if sentAsRecorded(matched, reqBuff) {
		return true
	}
	if matched == nil || len(matched.Noise) == 0 {
		return false
	}
	return newSentRequest(reqBuff).isRecordedMasked(matched.Spec.GenericRequests, util.NewNoiseChecker(matched.Noise))
}
