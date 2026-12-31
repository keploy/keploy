package integrations

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/authid"
	"go.keploy.io/server/v3/pkg/models"
)

// LoginTokenRenewalResult classifies a differing login-token value pair in a
// token or sign-in request under the shared login-token renewal rule.
type LoginTokenRenewalResult uint8

const (
	// LoginTokenRefuse means the pair must be refused (different identity or
	// non-volatile JWT claim, malformed/short non-token, or unreadable token
	// with more than one recorded login candidate).
	LoginTokenRefuse LoginTokenRenewalResult = iota
	// LoginTokenServeWithNotice means the pair is an allowed login-token
	// renewal and must be served with one uncertain-answer notice.
	LoginTokenServeWithNotice
)

// IsLoginTokenField reports whether a lower-cased request field leaf name
// identifies a login/sign-in token or assertion field.
func IsLoginTokenField(lowerLeaf string) bool {
	switch lowerLeaf {
	case "jwt", "webidentitytoken", "web_identity_token",
		"subject_token", "subjecttoken",
		"client_assertion", "clientassertion",
		"id_token", "idtoken", "assertion",
		"token", "access_token", "accesstoken",
		"refresh_token", "refreshtoken",
		"session_token", "sessiontoken",
		"auth_token", "authtoken",
		"credential",
		"client_secret", "clientsecret":
		return true
	}
	return false
}

// IsLoginEphemeralSessionField reports whether a lower-cased request field
// leaf name identifies a per-attempt login session or correlation parameter
// (such as AWS STS RoleSessionName, nonce, state, jti, or request_id).
func IsLoginEphemeralSessionField(lowerLeaf string) bool {
	switch lowerLeaf {
	case "rolesessionname", "role_session_name",
		"session_name", "sessionname",
		"nonce", "state", "jti", "request_id", "requestid":
		return true
	}
	return false
}

// EvalLoginTokenRenewal evaluates a differing (recTok, liveTok) pair in a
// token/sign-in request under one shared rule across protocols:
//   - If both tokens are readable 3-segment JWTs:
//   - If header and all payload claims outside {iat, exp, nbf, jti} match
//     (only iat, exp, nbf, jti and signature differ), returns
//     LoginTokenServeWithNotice.
//   - Otherwise, if models.BothWorkloadTokens(recTok, liveTok) is true
//     (two Kubernetes workload service-account tokens), returns
//     LoginTokenServeWithNotice.
//   - Otherwise (different sub, iss, aud, or other non-volatile claim),
//     returns LoginTokenRefuse.
//   - If either token cannot be read as a JWT (opaque or masked token):
//   - Returns LoginTokenServeWithNotice only when soleRecordedLogin is true
//     (and the caller verified every non-token field in the request matches),
//     otherwise LoginTokenRefuse.
func EvalLoginTokenRenewal(recTok, liveTok string, soleRecordedLogin bool) LoginTokenRenewalResult {
	liveTok = strings.TrimSpace(liveTok)
	recTok = strings.TrimSpace(recTok)
	if liveTok == "" {
		return LoginTokenRefuse
	}
	if recTok == liveTok {
		return LoginTokenServeWithNotice
	}
	recHdr, recPay, recOK := decodeReadableJWT(recTok)
	liveHdr, livePay, liveOK := decodeReadableJWT(liveTok)
	if recOK && liveOK {
		if readableJWTsEqualExceptVolatile(recHdr, recPay, liveHdr, livePay) {
			return LoginTokenServeWithNotice
		}
		if models.BothWorkloadTokens(recTok, liveTok) {
			return LoginTokenServeWithNotice
		}
		return LoginTokenRefuse
	}
	// Never downgrade a valid recorded JWT or a malformed 3-part JWT (such as
	// an invalid base64url signature or non-numeric exp/iat/nbf claim) into
	// the unreadable opaque/masked fallback.
	if recOK || looksLikeJWTStructure(recTok) || (!liveOK && looksLikeJWTStructure(liveTok)) {
		return LoginTokenRefuse
	}
	if !soleRecordedLogin {
		return LoginTokenRefuse
	}
	if strings.Contains(recTok, "[REDACTED]") || authid.IsMasked(recTok) {
		if len(liveTok) >= 16 || liveOK {
			return LoginTokenServeWithNotice
		}
		return LoginTokenRefuse
	}
	if len(liveTok) < 16 {
		return LoginTokenRefuse
	}
	if !recOK && len(recTok) < 16 {
		return LoginTokenRefuse
	}
	return LoginTokenServeWithNotice
}

func stripBearerPrefix(tok string) string {
	if len(tok) > 7 && strings.EqualFold(tok[:7], "Bearer ") {
		return strings.TrimSpace(tok[7:])
	}
	return tok
}

// looksLikeJWTStructure reports whether tok has 3 dot-separated segments whose
// first segment decodes as a JSON object header (e.g. "eyJ..."). Used to keep
// malformed JWTs from being accepted as opaque tokens.
func looksLikeJWTStructure(tok string) bool {
	tok = stripBearerPrefix(tok)
	parts := strings.Split(tok, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" {
		return false
	}
	hdrRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return false
	}
	_, ok := decodeJSONObjectUseNumber(hdrRaw)
	return ok
}

func decodeReadableJWT(tok string) (hdr, pay map[string]any, ok bool) {
	tok = stripBearerPrefix(tok)
	parts := strings.Split(tok, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return nil, nil, false
	}
	if _, err := base64.RawURLEncoding.DecodeString(parts[2]); err != nil {
		return nil, nil, false
	}
	hdrRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, nil, false
	}
	payRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, nil, false
	}
	hdr, ok = decodeJSONObjectUseNumber(hdrRaw)
	if !ok {
		return nil, nil, false
	}
	pay, ok = decodeJSONObjectUseNumber(payRaw)
	if !ok {
		return nil, nil, false
	}
	for _, tc := range []string{"iat", "exp", "nbf"} {
		if v, exists := pay[tc]; exists {
			num, isNum := v.(json.Number)
			if !isNum {
				return nil, nil, false
			}
			if _, err := num.Float64(); err != nil {
				return nil, nil, false
			}
		}
	}
	return hdr, pay, true
}

func decodeJSONObjectUseNumber(raw []byte) (map[string]any, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, false
	}
	return m, true
}

func isLoginJWTVolatileClaim(claim string) bool {
	switch claim {
	case "iat", "exp", "nbf", "jti", "sid", "auth_time", "at_hash":
		return true
	}
	return false
}

func isLoginJWTVolatileHeader(key string) bool {
	switch key {
	case "kid", "x5t", "x5t#S256":
		return true
	}
	return false
}

func jsonMapsEqualExcept(a, b map[string]any, ignore func(string) bool) bool {
	for k, av := range a {
		if ignore(k) {
			continue
		}
		bv, exists := b[k]
		if !exists {
			return false
		}
		ab, e1 := json.Marshal(av)
		bb, e2 := json.Marshal(bv)
		if e1 != nil || e2 != nil || string(ab) != string(bb) {
			return false
		}
	}
	for k := range b {
		if ignore(k) {
			continue
		}
		if _, exists := a[k]; !exists {
			return false
		}
	}
	return true
}

func readableJWTsEqualExceptVolatile(recHdr, recPay, liveHdr, livePay map[string]any) bool {
	if !jsonMapsEqualExcept(recHdr, liveHdr, isLoginJWTVolatileHeader) {
		return false
	}
	return jsonMapsEqualExcept(recPay, livePay, isLoginJWTVolatileClaim)
}
