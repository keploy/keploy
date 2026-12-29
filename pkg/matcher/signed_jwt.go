package matcher

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"math"
	"strconv"
	"strings"
)

// SignedJWTNoticeText is the visible notice emitted whenever a test passes
// because a signed JWT differed only in its signature, key id, token id, or
// standard time claims.
const SignedJWTNoticeText = "same token, signed again"

const maxSignedJWTLen = 64 * 1024

// SameSignedJWTExceptTimeAndSig reports whether rec and live carry the same
// signed JWT (bare, or inside identical surrounding text such as "Bearer ...")
// except for its signature, header kid, and standard time/token-id claims
// (exp, iat, nbf, auth_time, jti).
//
// Every other header field (including alg and typ), every other payload claim,
// the presence of every claim, and every byte outside the token must match.
// Unsigned tokens (alg "none" or empty signature) and values that are not both
// readable signed JWTs return false so the caller falls back to ordinary
// byte-for-byte comparison.
func SameSignedJWTExceptTimeAndSig(rec, live string) bool {
	if !strings.Contains(rec, ".") || !strings.Contains(live, ".") {
		return false
	}
	if rec == live {
		return containsSignedJWT(rec)
	}

	ri, li := 0, 0
	matchedAny := false
	for {
		remR := len(rec) - ri
		remL := len(live) - li
		n := remR
		if remL < n {
			n = remL
		}
		p := 0
		for p < n && rec[ri+p] == live[li+p] {
			p++
		}
		if p == remR && p == remL {
			return matchedAny
		}

		// Back up over the enclosing token span so a difference inside any
		// segment of a JWT (header kid, payload claim, or signature) pulls in
		// the full token on both sides without slicing non-token bytes.
		back := p
		for back > 0 && isJWTSpanByte(rec[ri+back-1]) {
			back--
		}
		recStart := ri + back
		liveStart := li + back

		recEnd := recStart
		for recEnd < len(rec) && isJWTSpanByte(rec[recEnd]) {
			recEnd++
		}
		liveEnd := liveStart
		for liveEnd < len(live) && isJWTSpanByte(live[liveEnd]) {
			liveEnd++
		}

		recTok := rec[recStart:recEnd]
		liveTok := live[liveStart:liveEnd]
		if !sameSignedJWTCore(recTok, liveTok) {
			return false
		}
		matchedAny = true
		ri = recEnd
		li = liveEnd
	}
}

func isJWTSpanByte(b byte) bool {
	return (b >= 'A' && b <= 'Z') ||
		(b >= 'a' && b <= 'z') ||
		(b >= '0' && b <= '9') ||
		b == '-' || b == '_' || b == '.'
}

func containsSignedJWT(s string) bool {
	i := 0
	for i < len(s) {
		for i < len(s) && !isJWTSpanByte(s[i]) {
			i++
		}
		start := i
		for i < len(s) && isJWTSpanByte(s[i]) {
			i++
		}
		if i > start {
			if _, ok := parseSignedJWT(s[start:i]); ok {
				return true
			}
		}
	}
	return false
}

type parsedSignedJWT struct {
	header map[string]interface{}
	claims map[string]interface{}
}

func sameSignedJWTCore(recTok, liveTok string) bool {
	r, ok := parseSignedJWT(recTok)
	if !ok {
		return false
	}
	l, ok := parseSignedJWT(liveTok)
	if !ok {
		return false
	}
	if !sameSignedJWTHeaders(r.header, l.header) {
		return false
	}
	return sameSignedJWTClaims(r.claims, l.claims)
}

func parseSignedJWT(tok string) (*parsedSignedJWT, bool) {
	if len(tok) == 0 || len(tok) > maxSignedJWTLen {
		return nil, false
	}
	hdrB64, rest, ok := strings.Cut(tok, ".")
	if !ok || hdrB64 == "" {
		return nil, false
	}
	payB64, sigB64, ok := strings.Cut(rest, ".")
	if !ok || payB64 == "" || sigB64 == "" || strings.Contains(sigB64, ".") {
		return nil, false
	}

	enc := base64.RawURLEncoding.Strict()
	hdrBytes, err := enc.DecodeString(hdrB64)
	if err != nil {
		return nil, false
	}
	payBytes, err := enc.DecodeString(payB64)
	if err != nil {
		return nil, false
	}
	sigBytes, err := enc.DecodeString(sigB64)
	if err != nil || len(sigBytes) == 0 {
		return nil, false
	}

	hdr, ok := decodeSingleJSONObject(hdrBytes)
	if !ok {
		return nil, false
	}
	alg, ok := hdr["alg"].(string)
	if !ok || alg == "" || strings.EqualFold(alg, "none") {
		return nil, false
	}
	if typVal, hasTyp := hdr["typ"]; hasTyp {
		if _, ok := typVal.(string); !ok {
			return nil, false
		}
	}
	if kidVal, hasKid := hdr["kid"]; hasKid {
		if s, ok := kidVal.(string); !ok || s == "" {
			return nil, false
		}
	}

	claims, ok := decodeSingleJSONObject(payBytes)
	if !ok {
		return nil, false
	}
	for _, k := range [...]string{"exp", "iat", "nbf", "auth_time"} {
		if v, exists := claims[k]; exists && !isFiniteJSONNumber(v) {
			return nil, false
		}
	}
	if v, exists := claims["jti"]; exists {
		if s, ok := v.(string); !ok || s == "" {
			return nil, false
		}
	}

	return &parsedSignedJWT{header: hdr, claims: claims}, true
}

func decodeSingleJSONObject(raw []byte) (map[string]interface{}, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var obj map[string]interface{}
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return nil, false
	}
	var extra interface{}
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, false
	}
	return obj, true
}

func isFiniteJSONNumber(v interface{}) bool {
	n, ok := v.(json.Number)
	if !ok {
		return false
	}
	f, err := strconv.ParseFloat(n.String(), 64)
	return err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
}

func sameSignedJWTHeaders(rec, live map[string]interface{}) bool {
	for k, rv := range rec {
		if k == "kid" {
			continue
		}
		lv, ok := live[k]
		if !ok || !jwtJSONValuesEqual(rv, lv) {
			return false
		}
	}
	for k := range live {
		if k == "kid" {
			continue
		}
		if _, ok := rec[k]; !ok {
			return false
		}
	}
	return true
}

func sameSignedJWTClaims(rec, live map[string]interface{}) bool {
	if len(rec) != len(live) {
		return false
	}
	for k, rv := range rec {
		lv, ok := live[k]
		if !ok {
			return false
		}
		switch k {
		case "exp", "iat", "nbf", "auth_time", "jti":
			// Both sides already validated present with required type in parseSignedJWT.
			continue
		default:
			if !jwtJSONValuesEqual(rv, lv) {
				return false
			}
		}
	}
	return true
}

func jwtJSONValuesEqual(a, b interface{}) bool {
	switch av := a.(type) {
	case nil:
		return b == nil
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case json.Number, float64:
		return isJSONNumber(b) && equalJSONNumbers(a, b)
	case map[string]interface{}:
		bv, ok := b.(map[string]interface{})
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, v := range av {
			ov, exists := bv[k]
			if !exists || !jwtJSONValuesEqual(v, ov) {
				return false
			}
		}
		return true
	case []interface{}:
		bv, ok := b.([]interface{})
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !jwtJSONValuesEqual(av[i], bv[i]) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func jwtBodyFieldPath(key string) string {
	if key == "" {
		return "body"
	}
	return "body." + key
}

// sameSignedJWTMultiset reports whether e and a are equal-length scalar slices
// whose elements pair one-to-one by exact equality or SameSignedJWTExceptTimeAndSig.
func sameSignedJWTMultiset(e, a []interface{}) bool {
	if len(e) != len(a) || len(e) == 0 {
		return false
	}
	hasDot := false
	for _, v := range e {
		if s, ok := v.(string); ok && strings.Contains(s, ".") {
			hasDot = true
			break
		}
	}
	if !hasDot {
		return false
	}
	used := make([]bool, len(a))
	for _, ev := range e {
		matched := false
		for j, av := range a {
			if used[j] {
				continue
			}
			if equalJSONNumbers(ev, av) || jwtJSONValuesEqual(ev, av) {
				used[j] = true
				matched = true
				break
			}
			es, eok := ev.(string)
			as, aok := av.(string)
			if eok && aok && SameSignedJWTExceptTimeAndSig(es, as) {
				used[j] = true
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}
