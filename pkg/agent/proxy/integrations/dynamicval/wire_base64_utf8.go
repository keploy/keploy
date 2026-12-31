package dynamicval

import (
	"encoding/base64"
	"unicode"
	"unicode/utf8"
)

const maxWireBase64UTF8Bytes = 1 << 20

// WireBase64UTF8Pair holds the raw and optional base64-decoded non-ASCII UTF-8
// readings of a recorded/live wire string parameter pair.
type WireBase64UTF8Pair struct {
	RawRec, RawLive string
	DecRec, DecLive string
	RecDecoded      bool
	LiveDecoded     bool
}

// DecodeStoredNonASCIIUTF8Base64 decodes a wire parameter stored as canonical
// standard base64 because it contained at least one non-ASCII byte back into
// its printable UTF-8 text. Pure-ASCII base64 strings and non-printable/binary
// blobs are left unchanged.
func DecodeStoredNonASCIIUTF8Base64(s string) (string, bool) {
	if len(s) < 4 || len(s) > maxWireBase64UTF8Bytes || len(s)%4 != 0 {
		return s, false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/' || c == '=' {
			continue
		}
		return s, false
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(raw) == 0 {
		return s, false
	}
	if base64.StdEncoding.EncodeToString(raw) != s {
		return s, false
	}
	hasNonASCII := false
	for _, b := range raw {
		if b >= 0x80 {
			hasNonASCII = true
			break
		}
	}
	if !hasNonASCII || !utf8.Valid(raw) {
		return s, false
	}
	decoded := string(raw)
	for _, r := range decoded {
		if !unicode.IsPrint(r) && r != '\t' && r != '\n' && r != '\r' {
			return s, false
		}
	}
	return decoded, true
}

// IsLikelyWireBase64UTF8 reports whether (raw, decoded), where decoded came
// from DecodeStoredNonASCIIUTF8Base64(raw), carries standard base64 wire
// punctuation ('=', '+', '/') that never appears in plain ASCII words,
// base36/base62 codes, or hex IDs.
func IsLikelyWireBase64UTF8(raw, decoded string) bool {
	if raw == "" || decoded == "" {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] == '=' || raw[i] == '+' || raw[i] == '/' {
			return true
		}
	}
	return false
}

// ResolveWireBase64UTF8Pair classifies a recorded/live wire string pair under
// the shared dual-reading rule:
//   - Equal in either reading (raw or decoded) => equal=true.
//   - Not equal and decoded on ONLY one side => oneSideOnly=true.
//   - Not equal and decoded on BOTH sides => bothDecoded=true.
//   - Decoded on NEITHER side => raw reading only.
func ResolveWireBase64UTF8Pair(rec, live string) (pair WireBase64UTF8Pair, equal bool, oneSideOnly bool, bothDecoded bool) {
	pair.RawRec = rec
	pair.RawLive = live
	if rec == live {
		pair.DecRec = rec
		pair.DecLive = live
		return pair, true, false, false
	}
	pair.DecRec, pair.RecDecoded = DecodeStoredNonASCIIUTF8Base64(rec)
	pair.DecLive, pair.LiveDecoded = DecodeStoredNonASCIIUTF8Base64(live)
	if (pair.RecDecoded || pair.LiveDecoded) && pair.DecRec == pair.DecLive {
		return pair, true, false, false
	}
	if pair.RecDecoded != pair.LiveDecoded {
		return pair, false, true, false
	}
	if pair.RecDecoded && pair.LiveDecoded {
		return pair, false, false, true
	}
	return pair, false, false, false
}

// EvaluateWireBase64UTF8Pair evaluates a recorded/live wire string pair using
// the shared dual-reading rule. Callers provide a side-effect-free (or
// snapshotted) eval(recVal, liveVal) judging a single scalar reading:
//   - Equal in either reading (raw or decoded) => VerdictAppMinted.
//   - Not equal and decoded on BOTH sides => judge BOTH decoded and raw
//     readings; refuse as soon as either returns VerdictDifferent, serve if
//     either returns VerdictAppMinted.
//   - Not equal and decoded on ONLY one side => decoded reading counts only
//     when the encoded side carries base64 wire punctuation ('=', '+', '/');
//     for unpadded alphanumeric strings, one-sided decoding decides nothing
//     and raw reading decides exclusively.
//   - Decoded on NEITHER side => raw reading only.
func EvaluateWireBase64UTF8Pair(rec, live string, eval func(recVal, liveVal string) (Verdict, string)) (Verdict, string) {
	pair, equal, oneSideOnly, bothDecoded := ResolveWireBase64UTF8Pair(rec, live)
	if equal {
		return VerdictAppMinted, ""
	}
	if eval == nil {
		return VerdictDifferent, "value_diff"
	}
	if bothDecoded {
		decV, decR := eval(pair.DecRec, pair.DecLive)
		if decV == VerdictDifferent {
			return decV, decR
		}
		rawV, rawR := eval(pair.RawRec, pair.RawLive)
		if rawV == VerdictDifferent {
			return rawV, rawR
		}
		rLikely := IsLikelyWireBase64UTF8(pair.RawRec, pair.DecRec)
		lLikely := IsLikelyWireBase64UTF8(pair.RawLive, pair.DecLive)
		if rLikely != lLikely {
			mixRec, mixLive := pair.RawRec, pair.RawLive
			if rLikely {
				mixRec = pair.DecRec
			} else {
				mixLive = pair.DecLive
			}
			if mixV, mixR := eval(mixRec, mixLive); mixV == VerdictDifferent {
				return mixV, mixR
			}
		}
		if decV == VerdictAppMinted || rawV == VerdictAppMinted {
			return VerdictAppMinted, ""
		}
		if decR != "" {
			return decV, decR
		}
		return rawV, rawR
	}
	if oneSideOnly {
		decSideLikely := (pair.RecDecoded && IsLikelyWireBase64UTF8(pair.RawRec, pair.DecRec)) ||
			(pair.LiveDecoded && IsLikelyWireBase64UTF8(pair.RawLive, pair.DecLive))
		if !decSideLikely {
			return eval(pair.RawRec, pair.RawLive)
		}
		effRec, effLive := pair.RawRec, pair.RawLive
		if pair.RecDecoded {
			effRec = pair.DecRec
		} else {
			effLive = pair.DecLive
		}
		decV, decR := eval(effRec, effLive)
		if decV == VerdictDifferent {
			return decV, decR
		}
		rawV, rawR := eval(pair.RawRec, pair.RawLive)
		if rawV == VerdictDifferent {
			return rawV, rawR
		}
		if decV == VerdictAppMinted || rawV == VerdictAppMinted {
			return VerdictAppMinted, ""
		}
		if decR != "" {
			return decV, decR
		}
		return rawV, rawR
	}
	return eval(pair.RawRec, pair.RawLive)
}

// WireBase64UTF8Display returns the decoded UTF-8 string when s is a padded or
// symbol-bearing wire base64-encoded non-ASCII UTF-8 value, and otherwise
// returns s unchanged so overlap/swap/ID checks never replace plain ASCII
// words or codes with accidental decoded bytes.
func WireBase64UTF8Display(s string) string {
	if dec, ok := DecodeStoredNonASCIIUTF8Base64(s); ok && IsLikelyWireBase64UTF8(s, dec) {
		return dec
	}
	return s
}

// WireBase64UTF8Readings returns the raw value plus its optional decoded
// non-ASCII UTF-8 reading so indexing and fail-closed guard callers inspect
// every reading and never drop either the raw ASCII word or decoded UTF-8 text.
func WireBase64UTF8Readings(v any) []any {
	if s, ok := v.(string); ok {
		if dec, decOK := DecodeStoredNonASCIIUTF8Base64(s); decOK {
			return []any{s, dec}
		}
	}
	return []any{v}
}
