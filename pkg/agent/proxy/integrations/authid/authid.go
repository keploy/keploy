// Package authid extracts stable caller identity from HTTP/gRPC/SQS
// authorization headers and AWS presigned URLs for repeat-call tracking.
//
// Per-call signatures, timestamps, nonces, and session tokens are stripped so
// repeated calls from the same caller match their next unused recording while
// distinct callers stay isolated. Masked or unreadable values return
// KindUnknown so callers never mistake a masked token for a second user.
package authid

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/sigv4"
)

// Kind identifies the authentication scheme parsed by Identity.
type Kind string

const (
	KindSigV4   Kind = "sigv4"
	KindJWT     Kind = "jwt"
	KindBasic   Kind = "basic"
	KindDigest  Kind = "digest"
	KindOAuth1  Kind = "oauth1"
	KindOpaque  Kind = "opaque"
	KindUnknown Kind = "unknown"
)

// Identity extracts a stable caller identity string and scheme kind from an
// Authorization header value or AWS SigV4 presigned URL/query string.
//
// Rules:
//   - AWS SigV4 (header or presigned URL): access key id + region + service;
//     never date, signature, signed headers, or session token.
//   - JWT (bare or with Bearer/JWT/Token/Bot/ApiKey/Api-Key scheme): iss, aud,
//     sub (or client_id / azp when sub is absent), plus tenant claims (tid,
//     org_id, tenant); never iat, exp, nbf, jti, nonce, or signature.
//   - Basic: username only (never password).
//   - Digest: username and realm (never nonce, nc, cnonce, or response).
//   - OAuth 1: consumer key, token, and realm (never nonce, timestamp, or
//     signature).
//   - Masked or unreadable values: ("", KindUnknown).
//   - Any other scheme or fixed token: (trimmed raw text, KindOpaque).
func Identity(headerValue string) (id string, kind Kind) {
	val := strings.TrimSpace(headerValue)
	if val == "" {
		return "", KindUnknown
	}
	if IsMasked(val) {
		return "", KindUnknown
	}

	// AWS SigV4 Authorization header.
	if auth, ok := sigv4.ParseAuthorization(val); ok {
		if IsMasked(auth.Scope.KeyID) || IsMasked(auth.Scope.Region) || IsMasked(auth.Scope.Service) {
			return "", KindUnknown
		}
		return formatSigV4(auth.Scope), KindSigV4
	}
	if hasPrefixFold(val, "AWS4-") {
		// Unreadable or partially redacted AWS SigV4 header.
		return "", KindUnknown
	}

	// AWS SigV4 presigned URL or query string passed directly.
	if containsFold(val, "x-amz-credential=") {
		return IdentityFromURL(val)
	}

	// Scheme-prefixed Authorization header.
	if idx := strings.IndexAny(val, " \t"); idx > 0 {
		scheme := strings.ToLower(strings.TrimSpace(val[:idx]))
		rest := strings.TrimSpace(val[idx+1:])
		switch scheme {
		case "basic":
			return parseBasic(rest)
		case "digest":
			return parseDigest(rest)
		case "oauth":
			return parseOAuth1(rest)
		case "bearer", "jwt", "token", "bot", "apikey", "api-key":
			if rest == "" {
				return "", KindUnknown
			}
			if id, kind, handled := parseJWT(rest); handled {
				return id, kind
			}
			return val, KindOpaque
		default:
			return val, KindOpaque
		}
	}

	// Bare JWT (e.g. X-Id-Token or bare Authorization header).
	if id, kind, handled := parseJWT(val); handled {
		return id, kind
	}

	return val, KindOpaque
}

// IdentityFromURL extracts AWS SigV4 caller identity from a presigned URL or
// raw query string containing X-Amz-Credential.
func IdentityFromURL(rawURL string) (id string, kind Kind) {
	val := strings.TrimSpace(rawURL)
	if val == "" || IsMasked(val) {
		return "", KindUnknown
	}
	queryStr := val
	if qIdx := strings.IndexByte(val, '?'); qIdx >= 0 {
		queryStr = val[qIdx+1:]
		if fragIdx := strings.IndexByte(queryStr, '#'); fragIdx >= 0 {
			queryStr = queryStr[:fragIdx]
		}
	}
	q, err := url.ParseQuery(queryStr)
	if err != nil {
		return "", KindUnknown
	}
	return IdentityFromQuery(q)
}

// IdentityFromQuery extracts AWS SigV4 caller identity from parsed query
// parameters containing X-Amz-Credential (access key id + region + service;
// never date, signature, signed headers, or session token).
func IdentityFromQuery(q url.Values) (id string, kind Kind) {
	if len(q) == 0 {
		return "", KindUnknown
	}
	cred := q.Get(sigv4.AmzCredential)
	if cred == "" {
		for k, vs := range q {
			if strings.EqualFold(k, sigv4.AmzCredential) && len(vs) > 0 {
				cred = vs[0]
				break
			}
		}
	}
	cred = strings.TrimSpace(cred)
	if cred == "" || IsMasked(cred) {
		return "", KindUnknown
	}
	scope, ok := sigv4.ParseScope(cred)
	if !ok {
		return "", KindUnknown
	}
	if IsMasked(scope.KeyID) || IsMasked(scope.Region) || IsMasked(scope.Service) {
		return "", KindUnknown
	}
	return formatSigV4(scope), KindSigV4
}

// IsMasked reports whether s contains a secret-masking or redaction marker.
func IsMasked(s string) bool {
	if s == "" {
		return false
	}
	if strings.Contains(s, "***") {
		return true
	}
	lower := strings.ToLower(s)
	if strings.Contains(lower, "[redacted]") || strings.Contains(lower, "<redacted>") {
		return true
	}
	for _, prefix := range []string{"REDACTED_", "REDACTED-"} {
		for off := 0; off < len(s); {
			i := strings.Index(s[off:], prefix)
			if i < 0 {
				break
			}
			pos := off + i
			if pos == 0 || isMaskDelimiter(s[pos-1]) {
				return true
			}
			off = pos + len(prefix)
		}
	}
	return false
}

func isMaskDelimiter(c byte) bool {
	switch c {
	case ' ', '\t', '=', ':', '/', '"', '\'', ',', ';', '(', '[', '{':
		return true
	}
	return false
}

func formatSigV4(scope sigv4.Scope) string {
	return "sigv4:" + scope.KeyID + "/" + scope.Region + "/" + scope.Service
}

func parseBasic(encoded string) (string, Kind) {
	encoded = strings.TrimSpace(encoded)
	if encoded == "" {
		return "", KindUnknown
	}
	raw, ok := decodeBase64Flexible(encoded)
	if !ok {
		return "", KindUnknown
	}
	decoded := string(raw)
	colon := strings.IndexByte(decoded, ':')
	if colon <= 0 {
		return "", KindUnknown
	}
	user := decoded[:colon]
	if user == "" || IsMasked(user) {
		return "", KindUnknown
	}
	return "basic:" + user, KindBasic
}

func parseDigest(rest string) (string, Kind) {
	params, ok := parseAuthParams(rest)
	if !ok {
		return "", KindUnknown
	}
	user := params["username"]
	if user == "" {
		if ext := params["username*"]; ext != "" {
			user = decodeRFC5987(ext)
		}
	}
	realm := params["realm"]
	if user == "" || IsMasked(user) || IsMasked(realm) {
		return "", KindUnknown
	}
	return fmt.Sprintf("digest:user=%q,realm=%q", user, realm), KindDigest
}

func parseOAuth1(rest string) (string, Kind) {
	params, ok := parseAuthParams(rest)
	if !ok {
		return "", KindUnknown
	}
	consumerKey := percentUnescape(params["oauth_consumer_key"])
	token := percentUnescape(params["oauth_token"])
	realm := params["realm"]
	if consumerKey == "" || IsMasked(consumerKey) || IsMasked(token) || IsMasked(realm) {
		return "", KindUnknown
	}
	return fmt.Sprintf("oauth1:key=%q,token=%q,realm=%q", consumerKey, token, realm), KindOAuth1
}

// parseJWT extracts stable identity claims from a 3-segment JWS/JWT.
// Returns handled=false when tok is not JWT-shaped so opaque Bearer tokens
// stay KindOpaque.
func parseJWT(tok string) (id string, kind Kind, handled bool) {
	if strings.ContainsAny(tok, " \t\r\n") || strings.Count(tok, ".") != 2 {
		return "", KindUnknown, false
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" {
		return "", KindUnknown, false
	}
	hdrRaw, ok := decodeBase64URL(parts[0])
	if !ok {
		if strings.HasPrefix(parts[0], "eyJ") {
			return "", KindUnknown, true
		}
		return "", KindUnknown, false
	}
	var hdr map[string]any
	if err := json.Unmarshal(hdrRaw, &hdr); err != nil || hdr == nil {
		if strings.HasPrefix(parts[0], "eyJ") {
			return "", KindUnknown, true
		}
		return "", KindUnknown, false
	}
	alg, ok := hdr["alg"].(string)
	if !ok || strings.TrimSpace(alg) == "" {
		return "", KindUnknown, false
	}
	if strings.EqualFold(strings.TrimSpace(alg), "none") {
		return "", KindUnknown, true
	}
	if parts[2] == "" {
		return "", KindUnknown, true
	}
	if _, ok := decodeBase64URL(parts[2]); !ok {
		return "", KindUnknown, true
	}
	payRaw, ok := decodeBase64URL(parts[1])
	if !ok {
		return "", KindUnknown, true
	}
	dec := json.NewDecoder(bytes.NewReader(payRaw))
	dec.UseNumber()
	var claims map[string]any
	if err := dec.Decode(&claims); err != nil || claims == nil {
		return "", KindUnknown, true
	}

	out := make(map[string]any, 6)
	addClaim := func(name string) (present bool, masked bool) {
		v, exists := claims[name]
		if !exists || v == nil {
			return false, false
		}
		if s, isStr := v.(string); isStr {
			if strings.TrimSpace(s) == "" {
				return false, false
			}
			if IsMasked(s) {
				return false, true
			}
		} else if claimContainsMasked(v) {
			return false, true
		}
		out[name] = v
		return true, false
	}

	if _, masked := addClaim("iss"); masked {
		return "", KindUnknown, true
	}
	if _, masked := addClaim("aud"); masked {
		return "", KindUnknown, true
	}
	hasSub, masked := addClaim("sub")
	if masked {
		return "", KindUnknown, true
	}
	if !hasSub {
		if _, masked := addClaim("client_id"); masked {
			return "", KindUnknown, true
		}
		if _, masked := addClaim("azp"); masked {
			return "", KindUnknown, true
		}
	}
	for _, tenantKey := range []string{"tid", "org_id", "tenant"} {
		if _, masked := addClaim(tenantKey); masked {
			return "", KindUnknown, true
		}
	}

	if len(out) == 0 {
		return "", KindUnknown, true
	}
	canon, err := json.Marshal(out)
	if err != nil {
		return "", KindUnknown, true
	}
	return "jwt:" + string(canon), KindJWT, true
}

func claimContainsMasked(v any) bool {
	switch x := v.(type) {
	case string:
		return IsMasked(x)
	case []any:
		for _, elem := range x {
			if claimContainsMasked(elem) {
				return true
			}
		}
	case map[string]any:
		for _, elem := range x {
			if claimContainsMasked(elem) {
				return true
			}
		}
	}
	return false
}

func parseAuthParams(s string) (map[string]string, bool) {
	out := make(map[string]string)
	n := len(s)
	i := 0
	for i < n {
		for i < n && (s[i] == ' ' || s[i] == '\t' || s[i] == ',') {
			i++
		}
		if i >= n {
			break
		}
		keyStart := i
		for i < n && s[i] != '=' && s[i] != ',' {
			i++
		}
		if i >= n || s[i] != '=' {
			return nil, false
		}
		key := strings.ToLower(strings.TrimSpace(s[keyStart:i]))
		i++ // skip '='
		for i < n && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= n {
			out[key] = ""
			break
		}
		var val string
		if s[i] == '"' {
			i++ // skip opening quote
			var sb strings.Builder
			closed := false
			for i < n {
				if s[i] == '\\' && i+1 < n {
					sb.WriteByte(s[i+1])
					i += 2
					continue
				}
				if s[i] == '"' {
					i++
					closed = true
					break
				}
				sb.WriteByte(s[i])
				i++
			}
			if !closed {
				return nil, false
			}
			val = sb.String()
			for i < n && (s[i] == ' ' || s[i] == '\t') {
				i++
			}
			if i < n && s[i] == ',' {
				i++
			}
		} else {
			valStart := i
			for i < n && s[i] != ',' {
				i++
			}
			val = strings.TrimSpace(s[valStart:i])
			if i < n && s[i] == ',' {
				i++
			}
		}
		if key != "" {
			out[key] = val
		}
	}
	return out, len(out) > 0
}

func decodeBase64Flexible(s string) ([]byte, bool) {
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if b, err := enc.DecodeString(s); err == nil {
			return b, true
		}
	}
	return nil, false
}

func decodeBase64URL(s string) ([]byte, bool) {
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		return b, true
	}
	if b, err := base64.URLEncoding.DecodeString(s); err == nil {
		return b, true
	}
	return nil, false
}

func decodeRFC5987(v string) string {
	// Format: charset'language'percent-encoded-value
	if p1 := strings.IndexByte(v, '\''); p1 >= 0 {
		if p2 := strings.IndexByte(v[p1+1:], '\''); p2 >= 0 {
			return percentUnescape(v[p1+1+p2+1:])
		}
	}
	return percentUnescape(v)
}

func percentUnescape(v string) string {
	if !strings.ContainsRune(v, '%') {
		return v
	}
	if u, err := url.PathUnescape(v); err == nil {
		return u
	}
	return v
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

func containsFold(s, sub string) bool {
	return strings.Contains(strings.ToLower(s), strings.ToLower(sub))
}
