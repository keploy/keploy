package models

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"sort"
	"strings"
	"time"
)

// RequestTenantHeaders is the shared list of lowercased tenant and user
// identity headers guarded by the cross-recording login wall across HTTP/1.1,
// HTTP/2, and gRPC.
var RequestTenantHeaders = []string{
	"x-tenant",
	"x-tenant-id",
	"x-org-id",
	"x-account-id",
	"x-workspace-id",
	"x-customer-id",
	"x-company-id",
	"x-project-id",
	"x-namespace",
	"x-forwarded-user",
	"x-user-id",
}

var requestTenantHeaderSet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(RequestTenantHeaders))
	for _, h := range RequestTenantHeaders {
		m[h] = struct{}{}
	}
	return m
}()

// IsTenantWallHeader reports whether name (case-insensitive, trimmed) is a
// tenant or user identity header guarded by the shared login wall.
func IsTenantWallHeader(name string) bool {
	_, ok := requestTenantHeaderSet[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

// IsLoginWallHeader reports whether name (case-insensitive, trimmed) is a
// login, cookie, or tenant header guarded by the shared login wall.
// Rotating AWS session tokens (x-amz-security-token) are excluded.
func IsLoginWallHeader(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" || n == "x-amz-security-token" {
		return false
	}
	return IsRequestLoginHeader(n) || n == "cookie" || IsTenantWallHeader(n)
}

// LoadBalancerCookieNames is the closed list of lowercased load-balancer
// stickiness cookies excluded from login-wall cookie comparisons.
var LoadBalancerCookieNames = []string{
	"awsalb",
	"awsalbcors",
	"awsalbtg",
	"awsalbtgcors",
	"gclb",
	"arraffinity",
	"arraffinitysamesite",
	"serverid",
	"routeid",
	"ingresscookie",
	"jsessionid_lb",
	"cf_clearance",
	"__cf_bm",
}

var loadBalancerCookieSet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(LoadBalancerCookieNames))
	for _, c := range LoadBalancerCookieNames {
		m[c] = struct{}{}
	}
	return m
}()

// IsLoadBalancerCookieName reports whether cookieName (case-insensitive,
// trimmed) is on the closed load-balancer cookie exclusion list.
func IsLoadBalancerCookieName(cookieName string) bool {
	n := strings.ToLower(strings.TrimSpace(cookieName))
	if _, ok := loadBalancerCookieSet[n]; ok {
		return true
	}
	return strings.HasPrefix(n, "bigipserver")
}

// AnalyticsCookieNames is the closed list of well-known analytics, telemetry,
// and consent cookies excluded from login-wall cookie comparisons so a changed
// analytics cookie never makes a request look like another user.
var AnalyticsCookieNames = []string{
	"_ga",
	"_gid",
	"_gat",
	"_gcl_au",
	"_gcl_aw",
	"_fbp",
	"_fbc",
	"ajs_anonymous_id",
	"ajs_user_id",
	"optimizelyenduserid",
	"_clck",
	"_clsk",
	"hubspotutk",
	"__hstc",
	"__hssc",
	"__hsfp",
	"optanonconsent",
	"cookieconsent",
	"_pin_unauth",
	"_tt_enable_cookie",
	"_ttp",
	"_mkto_trk",
	"mbox",
	"s_cc",
	"s_sq",
}

var analyticsCookieSet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(AnalyticsCookieNames))
	for _, c := range AnalyticsCookieNames {
		m[c] = struct{}{}
	}
	return m
}()

var analyticsCookiePrefixes = []string{
	"_ga_",
	"_gat_",
	"_hj",
	"amplitude_id",
	"mp_",
	"intercom-",
	"_uet",
	"ph_",
	"amcv_",
	"amcvs_",
	"analytics_",
}

// IsAnalyticsCookieName reports whether cookieName (case-insensitive, trimmed)
// is a well-known analytics, telemetry, or consent cookie excluded from
// login-wall identity comparisons.
func IsAnalyticsCookieName(cookieName string) bool {
	n := strings.ToLower(strings.TrimSpace(cookieName))
	if n == "" {
		return false
	}
	if _, ok := analyticsCookieSet[n]; ok {
		return true
	}
	for _, pfx := range analyticsCookiePrefixes {
		if strings.HasPrefix(n, pfx) {
			return true
		}
	}
	return false
}

// NormalizeLoginWallCookie strips closed-list load-balancer stickiness and
// analytics/consent cookies from a Cookie header value while keeping every
// session/auth cookie intact in canonical sorted order.
// Returns "" if no non-LB, non-analytics cookie remains.
func NormalizeLoginWallCookie(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parts := strings.Split(raw, ";")
	type kv struct {
		key string
		raw string
	}
	kept := make([]kv, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		name := p
		if eq := strings.IndexByte(p, '='); eq >= 0 {
			name = strings.TrimSpace(p[:eq])
		}
		if IsLoadBalancerCookieName(name) || IsAnalyticsCookieName(name) {
			continue
		}
		kept = append(kept, kv{key: strings.ToLower(name), raw: p})
	}
	if len(kept) == 0 {
		return ""
	}
	if len(kept) > 1 {
		sort.Slice(kept, func(i, j int) bool {
			if kept[i].key != kept[j].key {
				return kept[i].key < kept[j].key
			}
			return kept[i].raw < kept[j].raw
		})
	}
	out := make([]string, len(kept))
	for i, k := range kept {
		out[i] = k.raw
	}
	return strings.Join(out, "; ")
}

// ReadableLoginUser extracts a readable user/principal name from a structured
// login header (JWT sub/client_id/email, HTTP Basic username, or static AWS
// SigV4 access key ID). Returns "" for opaque tokens, cookies, masked values,
// or temporary STS keys (ASIA*).
func ReadableLoginUser(lowerHeader, rawVal string) string {
	v := strings.TrimSpace(rawVal)
	if v == "" || LooksMaskedLoginValue(v) {
		return ""
	}
	if lowerHeader == "cookie" || IsTenantWallHeader(lowerHeader) {
		return ""
	}
	low := strings.ToLower(v)
	if strings.HasPrefix(low, "basic ") {
		enc := strings.TrimSpace(v[6:])
		dec, err := base64.StdEncoding.DecodeString(enc)
		if err != nil {
			dec, err = base64.RawStdEncoding.DecodeString(enc)
		}
		if err == nil {
			if user, _, ok := strings.Cut(string(dec), ":"); ok && strings.TrimSpace(user) != "" {
				return "basic:" + strings.TrimSpace(user)
			}
		}
		return ""
	}
	if strings.HasPrefix(low, "aws4-hmac-sha256 ") {
		if idx := strings.Index(v, "Credential="); idx >= 0 {
			rest := v[idx+len("Credential="):]
			if slash := strings.IndexByte(rest, '/'); slash > 0 {
				akid := strings.TrimSpace(rest[:slash])
				if akid != "" && !strings.HasPrefix(akid, "ASIA") {
					return "sigv4:" + akid
				}
			}
		}
		return ""
	}
	tok := v
	if strings.HasPrefix(low, "bearer ") {
		tok = strings.TrimSpace(v[7:])
	}
	if strings.Count(tok, ".") == 2 {
		parts := strings.Split(tok, ".")
		if len(parts) == 3 && len(parts[0]) > 0 && len(parts[1]) > 0 && len(parts[2]) > 0 {
			payload, err := base64.RawURLEncoding.DecodeString(parts[1])
			if err != nil {
				payload, err = base64.URLEncoding.DecodeString(parts[1])
			}
			if err == nil && len(payload) > 2 && payload[0] == '{' {
				var claims map[string]any
				dec := json.NewDecoder(bytes.NewReader(payload))
				dec.UseNumber()
				if dec.Decode(&claims) == nil && claims != nil {
					claimStr := func(ck string) string {
						switch cv := claims[ck].(type) {
						case string:
							return strings.TrimSpace(cv)
						case json.Number:
							return strings.TrimSpace(cv.String())
						}
						return ""
					}
					var user string
					for _, ck := range []string{"sub", "uid", "user_id", "userId", "client_id", "azp", "email", "preferred_username", "upn"} {
						if s := claimStr(ck); s != "" {
							user = s
							break
						}
					}
					// Firebase custom tokens put the service account in "sub"
					// and the actual end-user in "uid". Include "uid" whenever
					// it differs from "sub" so two users never collide.
					if uid := claimStr("uid"); uid != "" && user != "" && uid != user {
						user = user + "|" + uid
					}
					if user != "" {
						iss := claimStr("iss")
						return "jwt:" + iss + ":" + user
					}
				}
			}
		}
	}
	return ""
}

// SameReadableLoginUser reports whether recRaw and liveRaw both carry readable
// user identities and name the same user.
func SameReadableLoginUser(lowerHeader, recRaw, liveRaw string) bool {
	lu := ReadableLoginUser(lowerHeader, liveRaw)
	if lu == "" {
		return false
	}
	ru := ReadableLoginUser(lowerHeader, recRaw)
	return ru != "" && lu == ru
}

// WorkloadTokenSubject returns the readable JWT "sub" claim when rawToken
// (raw compact 3-part JWS JWT or "Bearer <jwt>") is a Kubernetes workload
// token whose readable "sub" starts with "system:serviceaccount:".
func WorkloadTokenSubject(rawToken string) (string, bool) {
	v := strings.TrimSpace(rawToken)
	if v == "" || LooksMaskedLoginValue(v) {
		return "", false
	}
	if len(v) > 7 && strings.EqualFold(v[:7], "bearer ") {
		v = strings.TrimSpace(v[7:])
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		payload, err = base64.URLEncoding.DecodeString(parts[1])
	}
	if err != nil || len(payload) < 2 || payload[0] != '{' {
		return "", false
	}
	var claims struct {
		Sub string `json:"sub"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return "", false
	}
	sub := strings.TrimSpace(claims.Sub)
	if !strings.HasPrefix(sub, "system:serviceaccount:") {
		return "", false
	}
	return sub, true
}

// BothWorkloadTokens reports whether recRaw and liveRaw are both readable
// Kubernetes workload tokens (sub starts with "system:serviceaccount:").
// When true, differences in sub, iss, or aud affect candidate ordering only
// and never cause a refusal.
func BothWorkloadTokens(recRaw, liveRaw string) bool {
	if _, ok := WorkloadTokenSubject(recRaw); !ok {
		return false
	}
	_, ok := WorkloadTokenSubject(liveRaw)
	return ok
}

func isCompactThreePartJWT(s string) bool {
	v := strings.TrimSpace(s)
	if v == "" || LooksMaskedLoginValue(v) {
		return false
	}
	p1 := strings.IndexByte(v, '.')
	if p1 <= 0 {
		return false
	}
	rest := v[p1+1:]
	p2 := strings.IndexByte(rest, '.')
	if p2 <= 0 || p2+1 >= len(rest) {
		return false
	}
	return strings.IndexByte(rest[p2+1:], '.') < 0
}

// ExtractBodyTokenJWT extracts a compact 3-part JWS JWT carried in a known
// JSON (including nested objects up to depth 4) or form-urlencoded sign-in
// body field (id_token, credential, assertion, subject_token,
// client_assertion, WebIdentityToken, jwt, token, access_token).
func ExtractBodyTokenJWT(body string) (string, bool) {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" || strings.Count(trimmed, ".") < 2 {
		return "", false
	}
	const maxScan = 64 * 1024
	if len(trimmed) > maxScan {
		trimmed = trimmed[:maxScan]
	}
	lowBody := strings.ToLower(trimmed)
	tokenKeys := []string{
		"id_token", "idtoken", "credential", "assertion", "subject_token",
		"webidentitytoken", "jwt", "token", "access_token", "accesstoken", "client_assertion",
	}
	hasHint := false
	for _, want := range tokenKeys {
		if strings.Contains(lowBody, want) {
			hasHint = true
			break
		}
	}
	if !hasHint {
		return "", false
	}
	if trimmed[0] == '{' {
		var obj map[string]any
		if json.Unmarshal([]byte(trimmed), &obj) != nil || len(obj) == 0 {
			return "", false
		}
		return extractBodyTokenJWTFromJSON(obj, tokenKeys, 0)
	}
	vals, err := url.ParseQuery(trimmed)
	if err != nil || len(vals) == 0 {
		return "", false
	}
	for _, want := range tokenKeys {
		for k, vs := range vals {
			if len(vs) == 0 || !strings.EqualFold(strings.TrimSpace(k), want) {
				continue
			}
			if isCompactThreePartJWT(vs[0]) && ReadableLoginUser("authorization", vs[0]) != "" {
				return strings.TrimSpace(vs[0]), true
			}
		}
	}
	return "", false
}

func extractBodyTokenJWTFromJSON(obj map[string]any, tokenKeys []string, depth int) (string, bool) {
	if depth > 4 || len(obj) == 0 {
		return "", false
	}
	for _, want := range tokenKeys {
		for k, v := range obj {
			if !strings.EqualFold(strings.TrimSpace(k), want) {
				continue
			}
			if s, ok := v.(string); ok && isCompactThreePartJWT(s) && ReadableLoginUser("authorization", s) != "" {
				return strings.TrimSpace(s), true
			}
		}
	}
	if depth < 4 {
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if child, ok := obj[k].(map[string]any); ok {
				if tok, found := extractBodyTokenJWTFromJSON(child, tokenKeys, depth+1); found {
					return tok, true
				}
			}
		}
	}
	return "", false
}

// ReadableTokenPerson returns the canonical readable person identity for a
// raw JWT (with or without "Bearer " prefix), HTTP Basic credential, or static
// SigV4 credential. Returns "" for Kubernetes workload tokens
// ("system:serviceaccount:"), masked values, or unreadable/opaque tokens.
func ReadableTokenPerson(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" || LooksMaskedLoginValue(v) {
		return ""
	}
	if _, ok := WorkloadTokenSubject(v); ok {
		return ""
	}
	return ReadableLoginUser("authorization", v)
}

// RequestPersonIdentity extracts the readable non-workload person identity
// from a request's headers (authorization / :authorization) or sign-in body
// token (id_token, credential, assertion, subject_token, nested JSON, etc.).
// An unmasked non-Basic header person (e.g. Bearer <alice>) stays primary so a
// shared app JWT in the body never collapses distinct header users; when the
// header is absent, masked, workload-SA, or HTTP Basic (shared client app),
// a readable body token person takes precedence.
func RequestPersonIdentity(headers map[string]string, body string) string {
	var hdrPerson string
	for k, v := range headers {
		low := strings.ToLower(strings.TrimSpace(k))
		if low == "authorization" || low == ":authorization" {
			if p := ReadableTokenPerson(v); p != "" {
				hdrPerson = p
				break
			}
		}
	}
	if hdrPerson != "" && !strings.HasPrefix(hdrPerson, "basic:") {
		return hdrPerson
	}
	if tok, ok := ExtractBodyTokenJWT(body); ok {
		if bodyPerson := ReadableTokenPerson(tok); bodyPerson != "" {
			return bodyPerson
		}
	}
	return hdrPerson
}

// FilterPersonCandidates applies the shared person-identity selection rule
// across HTTP/1.1, HTTP/2, and gRPC: same person first, and whenever
// livePerson stands in at least one candidate of this call, every candidate
// carrying a different non-empty person drops out. When livePerson is "" or
// matches no candidate, all indices are returned unchanged in original order.
func FilterPersonCandidates(livePerson string, candPersons []string) (indices []int, matched bool) {
	if len(candPersons) == 0 {
		return nil, false
	}
	if livePerson != "" {
		for _, cp := range candPersons {
			if cp == livePerson {
				matched = true
				break
			}
		}
	}
	if !matched {
		out := make([]int, len(candPersons))
		for i := range candPersons {
			out[i] = i
		}
		return out, false
	}
	out := make([]int, 0, len(candPersons))
	for i, cp := range candPersons {
		if cp == livePerson {
			out = append(out, i)
		}
	}
	for i, cp := range candPersons {
		if cp == "" {
			out = append(out, i)
		}
	}
	return out, true
}

// HasDifferentReadableLoginUser reports whether recRaw and liveRaw both carry
// readable user identities (e.g. JWT sub, HTTP Basic user, static SigV4 key)
// and name DIFFERENT users. Two Kubernetes workload tokens (BothWorkloadTokens)
// are never treated as different users here; their sub/iss/aud only order.
func HasDifferentReadableLoginUser(lowerHeader, recRaw, liveRaw string) bool {
	if BothWorkloadTokens(recRaw, liveRaw) {
		return false
	}
	lu := ReadableLoginUser(lowerHeader, liveRaw)
	if lu == "" {
		return false
	}
	ru := ReadableLoginUser(lowerHeader, recRaw)
	return ru != "" && lu != ru
}

// SameLoginHeaders reports whether liveLower and recLower carry the same
// normalized login, session-cookie, API-key, and tenant header values (outside
// noise headers, LB/analytics cookies, masked credentials, and same-user
// refreshed identities).
func SameLoginHeaders(liveLower, recLower map[string]string, isNoise func(lowerHeader string) bool, isMaskedOrSameUser func(lowerHeader, recRaw, liveRaw string) bool) bool {
	for k, liveRaw := range liveLower {
		if !IsLoginWallHeader(k) {
			continue
		}
		if isNoise != nil && isNoise(k) {
			continue
		}
		liveNorm := NormalizeLoginWallValue(k, liveRaw)
		if liveNorm == "" {
			continue
		}
		recRaw, ok := recLower[k]
		if !ok {
			if isMaskedOrSameUser != nil && isMaskedOrSameUser(k, "", liveRaw) {
				continue
			}
			return false
		}
		recNorm := NormalizeLoginWallValue(k, recRaw)
		if recNorm == "" {
			if isMaskedOrSameUser != nil && isMaskedOrSameUser(k, recRaw, liveRaw) {
				continue
			}
			return false
		}
		if liveNorm == recNorm {
			continue
		}
		if isMaskedOrSameUser != nil && isMaskedOrSameUser(k, recRaw, liveRaw) {
			continue
		}
		if SameReadableLoginUser(k, recRaw, liveRaw) {
			continue
		}
		return false
	}
	for k, recRaw := range recLower {
		if !IsLoginWallHeader(k) {
			continue
		}
		if isNoise != nil && isNoise(k) {
			continue
		}
		if _, present := liveLower[k]; present {
			continue
		}
		recNorm := NormalizeLoginWallValue(k, recRaw)
		if recNorm == "" {
			continue
		}
		if isMaskedOrSameUser != nil && isMaskedOrSameUser(k, recRaw, "") {
			continue
		}
		return false
	}
	return true
}

// LooksMaskedLoginValue reports whether rawVal carries a conventional
// placeholder mask for a redacted login credential.
func LooksMaskedLoginValue(rawVal string) bool {
	if strings.Contains(rawVal, "***") {
		return true
	}
	low := strings.ToLower(rawVal)
	return strings.Contains(low, "redacted") || strings.Contains(low, "<masked>") || strings.Contains(low, "[masked]")
}

// NormalizeLoginWallValue canonicalizes a raw header value for login-wall
// indexing and comparison. Returns "" for empty, LB-only cookie, or masked
// placeholder values.
func NormalizeLoginWallValue(lowerHeader, rawVal string) string {
	v := strings.TrimSpace(rawVal)
	if v == "" || LooksMaskedLoginValue(v) {
		return ""
	}
	if lowerHeader == "cookie" {
		v = NormalizeLoginWallCookie(v)
		if v == "" || LooksMaskedLoginValue(v) {
			return ""
		}
	}
	return v
}

// NormalizeLoginWallHost canonicalizes a host/authority key for per-host
// login-wall indexing.
func NormalizeLoginWallHost(host string) string {
	s := strings.TrimSpace(host)
	if s == "" {
		return ""
	}
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if _, after, ok := strings.Cut(s, "@"); ok {
		s = after
	}
	if i := strings.IndexAny(s, "/?# \t\r\n"); i >= 0 {
		s = s[:i]
	}
	return strings.ToLower(strings.TrimSpace(s))
}

const minSequentialRenewalTests = 3

type loginWallScopeKey struct {
	host   string
	header string
}

type loginWallValueStats struct {
	minReqTime    time.Time
	maxReqTime    time.Time
	windowIndices map[int]struct{}
	outsideTest   bool
}

type cookieChainKey struct {
	host string
	name string
	hash [32]byte
}

// LoginWallIndex stores SHA-256 hashes, recorded-window statistics, and
// transitive Set-Cookie renewal equivalence chains for all non-redacted login,
// cookie, and tenant header values across a recorded set, scoped per host.
// Once Finalize is called, all read methods are lock-free and safe for
// concurrent use across HTTP/1.1, HTTP/2, and gRPC.
type LoginWallIndex struct {
	sched          *WindowSchedule
	windowOverlaps [][]int
	byScope        map[loginWallScopeKey]map[[32]byte]*loginWallValueStats
	cookieChain    map[cookieChainKey]cookieChainKey
	issuedNames    map[string]struct{}
	finalized      bool
}

// NewLoginWallIndex creates an empty login-wall index backed by sched (the
// set's recorded test windows, selected or unselected; may be nil).
func NewLoginWallIndex(sched *WindowSchedule) *LoginWallIndex {
	return &LoginWallIndex{
		sched:   sched,
		byScope: make(map[loginWallScopeKey]map[[32]byte]*loginWallValueStats, 8),
	}
}

func (idx *LoginWallIndex) matchingWindowIndices(reqTime time.Time) []int {
	if idx == nil || idx.sched == nil || idx.sched.Len() == 0 || reqTime.IsZero() {
		return nil
	}
	var out []int
	n := idx.sched.Len()
	for i := 0; i < n; i++ {
		w := idx.sched.Window(i)
		if w.Start.IsZero() {
			continue
		}
		if reqTime.Before(w.Start) {
			break
		}
		if w.End.IsZero() || !reqTime.After(w.End) {
			out = append(out, i)
		}
	}
	return out
}

// AddRecording indexes all non-redacted login, cookie, and tenant headers of a
// single recorded mock.
func (idx *LoginWallIndex) AddRecording(host string, reqTime time.Time, headers map[string]string, isRedacted func(lowerHeader, rawVal string) bool) {
	if idx == nil || len(headers) == 0 {
		return
	}
	normHost := NormalizeLoginWallHost(host)
	winIdxs := idx.matchingWindowIndices(reqTime)
	for k, rawVal := range headers {
		lk := strings.ToLower(strings.TrimSpace(k))
		if !IsLoginWallHeader(lk) {
			continue
		}
		tv := strings.TrimSpace(rawVal)
		if tv == "" {
			continue
		}
		if isRedacted != nil && isRedacted(lk, tv) {
			continue
		}
		normVal := NormalizeLoginWallValue(lk, tv)
		if normVal == "" {
			continue
		}
		idx.recordValue(normHost, lk, normVal, reqTime, winIdxs)
	}
}

// AddRecordingMulti indexes multi-valued headers (e.g. HTTP/1.1 http.Header)
// of a single recorded mock.
func (idx *LoginWallIndex) AddRecordingMulti(host string, reqTime time.Time, headers map[string][]string, isRedacted func(lowerHeader, rawVal string) bool) {
	if idx == nil || len(headers) == 0 {
		return
	}
	flat := make(map[string]string, len(headers))
	for k, vs := range headers {
		if len(vs) == 0 {
			continue
		}
		lk := strings.ToLower(strings.TrimSpace(k))
		if !IsLoginWallHeader(lk) {
			continue
		}
		if lk == "cookie" {
			flat[lk] = strings.Join(vs, "; ")
		} else {
			flat[lk] = vs[0]
		}
	}
	if len(flat) > 0 {
		idx.AddRecording(host, reqTime, flat, isRedacted)
	}
}

func isClearedCookieValue(v string) bool {
	v = strings.TrimSpace(v)
	if v == "" || v == `""` {
		return true
	}
	low := strings.ToLower(v)
	return low == "deleted" || low == "none" || low == "null"
}

func parseLoginWallCookies(raw string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ";")
	var out map[string]string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		eq := strings.IndexByte(p, '=')
		if eq <= 0 {
			continue
		}
		name := strings.TrimSpace(p[:eq])
		val := strings.TrimSpace(p[eq+1:])
		if name == "" || val == "" || LooksMaskedLoginValue(val) {
			continue
		}
		if IsLoadBalancerCookieName(name) || IsAnalyticsCookieName(name) {
			continue
		}
		if out == nil {
			out = make(map[string]string, 4)
		}
		out[strings.ToLower(name)] = val
	}
	return out
}

func isSetCookieAttrName(low string) bool {
	switch low {
	case "expires", "max-age", "domain", "path", "secure", "httponly", "samesite", "priority", "partitioned":
		return true
	}
	return false
}

// ParseSetCookiePairs extracts lowercased non-LB, non-analytics, non-cleared
// (cookie name -> value) pairs from a raw Set-Cookie header string, handling
// multiple headers joined by "\n" or ", " without splitting Expires dates.
func ParseSetCookiePairs(raw string) map[string]string {
	return parseSetCookiePairs(raw)
}

// parseSetCookiePairs extracts (lowercased cookie name -> value) pairs from a
// raw Set-Cookie header string (which may contain one Set-Cookie header or
// multiple headers joined by "\n" or ", "). Commas inside Expires=... dates
// are never misread as cookie separators.
func parseSetCookiePairs(raw string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var out map[string]string
	addOne := func(entry string) {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			return
		}
		first := entry
		if sc := strings.IndexByte(first, ';'); sc >= 0 {
			for _, attr := range strings.Split(first[sc+1:], ";") {
				a := strings.ToLower(strings.TrimSpace(attr))
				if strings.HasPrefix(a, "max-age=") {
					v := strings.TrimSpace(a[len("max-age="):])
					if v == "0" || strings.HasPrefix(v, "-") {
						return
					}
				}
			}
			first = first[:sc]
		}
		eq := strings.IndexByte(first, '=')
		if eq <= 0 {
			return
		}
		name := strings.TrimSpace(first[:eq])
		val := strings.TrimSpace(first[eq+1:])
		low := strings.ToLower(name)
		if low == "" || isSetCookieAttrName(low) || isClearedCookieValue(val) || LooksMaskedLoginValue(val) {
			return
		}
		if IsLoadBalancerCookieName(low) || IsAnalyticsCookieName(low) {
			return
		}
		if out == nil {
			out = make(map[string]string, 2)
		}
		out[low] = val
	}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		start := 0
		inExpires := false
		for i := 0; i < len(line); i++ {
			switch line[i] {
			case ';':
				rest := strings.ToLower(strings.TrimSpace(line[i+1:]))
				inExpires = strings.HasPrefix(rest, "expires=")
			case ',':
				if inExpires {
					inExpires = false
					continue
				}
				after := strings.TrimSpace(line[i+1:])
				seg := after
				if sc := strings.IndexByte(seg, ';'); sc >= 0 {
					seg = seg[:sc]
				}
				if eq := strings.IndexByte(seg, '='); eq > 0 && !strings.ContainsAny(seg[:eq], " \t") {
					addOne(line[start:i])
					start = i + 1
				}
			}
		}
		addOne(line[start:])
	}
	return out
}

func (idx *LoginWallIndex) findCookieRootMut(k cookieChainKey) cookieChainKey {
	p, ok := idx.cookieChain[k]
	if !ok {
		idx.cookieChain[k] = k
		return k
	}
	if p == k {
		return k
	}
	root := idx.findCookieRootMut(p)
	idx.cookieChain[k] = root
	return root
}

func (idx *LoginWallIndex) unionCookieChain(normHost, cookieName, v1, v2 string) {
	if idx == nil || cookieName == "" || v1 == "" || v2 == "" || v1 == v2 {
		return
	}
	if idx.cookieChain == nil {
		idx.cookieChain = make(map[cookieChainKey]cookieChainKey, 8)
	}
	k1 := cookieChainKey{host: normHost, name: cookieName, hash: sha256.Sum256([]byte(v1))}
	k2 := cookieChainKey{host: normHost, name: cookieName, hash: sha256.Sum256([]byte(v2))}
	r1 := idx.findCookieRootMut(k1)
	r2 := idx.findCookieRootMut(k2)
	if r1 != r2 {
		idx.cookieChain[r2] = r1
	}
}

// AddCookieRenewalResponse records transitive sliding-cookie links from a
// single recorded exchange: whenever the response issues Set-Cookie for cookie
// name=v2 to a request that carried name=v1 (same cookie name, non-LB,
// non-analytics, non-cleared), v1 and v2 are linked as the same login under
// host (transitively across v1 -> v2 -> ... -> vN, including background calls).
func (idx *LoginWallIndex) AddCookieRenewalResponse(host string, reqHeaders, respHeaders map[string]string, isRedacted func(lowerHeader, rawVal string) bool) {
	if idx == nil || len(reqHeaders) == 0 || len(respHeaders) == 0 {
		return
	}
	var reqCookieRaw string
	for k, v := range reqHeaders {
		if strings.EqualFold(strings.TrimSpace(k), "cookie") && strings.TrimSpace(v) != "" {
			if isRedacted != nil && isRedacted("cookie", strings.TrimSpace(v)) {
				return
			}
			reqCookieRaw = v
			break
		}
	}
	if reqCookieRaw == "" {
		return
	}
	reqCookies := parseLoginWallCookies(reqCookieRaw)
	if len(reqCookies) == 0 {
		return
	}
	normHost := NormalizeLoginWallHost(host)
	for k, v := range respHeaders {
		if !strings.EqualFold(strings.TrimSpace(k), "set-cookie") || strings.TrimSpace(v) == "" {
			continue
		}
		for name, v2 := range parseSetCookiePairs(v) {
			if v1, ok := reqCookies[name]; ok && v1 != "" && v2 != "" && v1 != v2 {
				idx.unionCookieChain(normHost, name, v1, v2)
			}
		}
	}
}

// NoteLoginIssuedCookie records that a login response under host issued
// cookieName, so SameCookieLogin treats a request missing that cookie as a
// different (e.g. logged-out) session rather than matching on an auxiliary
// cookie such as csrftoken.
func (idx *LoginWallIndex) NoteLoginIssuedCookie(host, cookieName string) {
	if idx == nil {
		return
	}
	name := strings.ToLower(strings.TrimSpace(cookieName))
	if name == "" || IsLoadBalancerCookieName(name) || IsAnalyticsCookieName(name) {
		return
	}
	if idx.issuedNames == nil {
		idx.issuedNames = make(map[string]struct{}, 4)
	}
	idx.issuedNames[NormalizeLoginWallHost(host)+"\x00"+name] = struct{}{}
}

func (idx *LoginWallIndex) isLoginIssuedCookie(host, lowName string) bool {
	if idx == nil || len(idx.issuedNames) == 0 || lowName == "" {
		return false
	}
	normHost := NormalizeLoginWallHost(host)
	if _, ok := idx.issuedNames[normHost+"\x00"+lowName]; ok {
		return true
	}
	if normHost != "" {
		if _, ok := idx.issuedNames["\x00"+lowName]; ok {
			return true
		}
	}
	return false
}

// LinkCookieValues links two non-empty, non-masked values for the same cookie
// name under host as belonging to the same login session (for example across
// same-user re-logins or multi-worker sessions).
func (idx *LoginWallIndex) LinkCookieValues(host, cookieName, v1, v2 string) {
	if idx == nil {
		return
	}
	name := strings.ToLower(strings.TrimSpace(cookieName))
	v1 = strings.TrimSpace(v1)
	v2 = strings.TrimSpace(v2)
	if name == "" || v1 == "" || v2 == "" || v1 == v2 {
		return
	}
	if IsLoadBalancerCookieName(name) || IsAnalyticsCookieName(name) || isClearedCookieValue(v1) || isClearedCookieValue(v2) || LooksMaskedLoginValue(v1) || LooksMaskedLoginValue(v2) {
		return
	}
	idx.unionCookieChain(NormalizeLoginWallHost(host), name, v1, v2)
}

// SameCookieChain reports whether v1 and v2 for cookieName under host belong
// to the same recorded Set-Cookie renewal chain (lock-free after Finalize).
func (idx *LoginWallIndex) SameCookieChain(host, cookieName, v1, v2 string) bool {
	if idx == nil || len(idx.cookieChain) == 0 || cookieName == "" || v1 == "" || v2 == "" {
		return false
	}
	if v1 == v2 {
		return true
	}
	normHost := NormalizeLoginWallHost(host)
	lowName := strings.ToLower(strings.TrimSpace(cookieName))
	h1 := sha256.Sum256([]byte(v1))
	h2 := sha256.Sum256([]byte(v2))
	findRO := func(hKey string) (cookieChainKey, bool, cookieChainKey, bool) {
		lookup := func(k cookieChainKey) (cookieChainKey, bool) {
			p, ok := idx.cookieChain[k]
			if !ok {
				return cookieChainKey{}, false
			}
			for steps := 0; steps < 64 && p != k; steps++ {
				k = p
				next, exists := idx.cookieChain[k]
				if !exists {
					break
				}
				p = next
			}
			return p, true
		}
		r1, ok1 := lookup(cookieChainKey{host: hKey, name: lowName, hash: h1})
		r2, ok2 := lookup(cookieChainKey{host: hKey, name: lowName, hash: h2})
		return r1, ok1, r2, ok2
	}
	if r1, ok1, r2, ok2 := findRO(normHost); ok1 && ok2 && r1 == r2 {
		return true
	}
	if normHost != "" {
		if r1, ok1, r2, ok2 := findRO(""); ok1 && ok2 && r1 == r2 {
			return true
		}
	}
	return false
}

// SameCookieLogin reports whether liveCookieRaw and recCookieRaw carry
// compatible non-LB, non-analytics session cookies: only cookie names present
// on both sides are compared (so adding or dropping an auxiliary cookie such
// as cart_id or XSRF-TOKEN does not split a session), at least one shared
// cookie name must be present, and every shared cookie name must either match
// or be linked by a recorded Set-Cookie renewal chain under host.
func (idx *LoginWallIndex) SameCookieLogin(host, liveCookieRaw, recCookieRaw string) bool {
	liveMap := parseLoginWallCookies(liveCookieRaw)
	recMap := parseLoginWallCookies(recCookieRaw)
	if len(liveMap) == 0 || len(recMap) == 0 {
		return false
	}
	shared := 0
	for name, lv := range liveMap {
		rv, ok := recMap[name]
		if !ok {
			if idx.isLoginIssuedCookie(host, name) {
				return false
			}
			continue
		}
		shared++
		if lv == rv {
			continue
		}
		if idx == nil || !idx.SameCookieChain(host, name, lv, rv) {
			return false
		}
	}
	for name := range recMap {
		if _, ok := liveMap[name]; !ok && idx.isLoginIssuedCookie(host, name) {
			return false
		}
	}
	return shared > 0
}

func (idx *LoginWallIndex) recordValue(normHost, lowerHeader, normVal string, reqTime time.Time, winIdxs []int) {
	sk := loginWallScopeKey{host: normHost, header: lowerHeader}
	bucket := idx.byScope[sk]
	if bucket == nil {
		bucket = make(map[[32]byte]*loginWallValueStats, 4)
		idx.byScope[sk] = bucket
	}
	h := sha256.Sum256([]byte(normVal))
	st := bucket[h]
	if st == nil {
		st = &loginWallValueStats{}
		bucket[h] = st
	}
	if !reqTime.IsZero() {
		if st.minReqTime.IsZero() || reqTime.Before(st.minReqTime) {
			st.minReqTime = reqTime
		}
		if st.maxReqTime.IsZero() || reqTime.After(st.maxReqTime) {
			st.maxReqTime = reqTime
		}
	}
	if len(winIdxs) == 0 {
		st.outsideTest = true
		return
	}
	if st.windowIndices == nil {
		st.windowIndices = make(map[int]struct{}, len(winIdxs))
	}
	for _, wi := range winIdxs {
		st.windowIndices[wi] = struct{}{}
	}
}

// Finalize precomputes window overlap adjacency from sched and flattens
// Set-Cookie renewal union-find roots so subsequent lookups are lock-free and
// O(1).
func (idx *LoginWallIndex) Finalize() {
	if idx == nil || idx.finalized {
		return
	}
	idx.finalized = true
	for k := range idx.cookieChain {
		idx.cookieChain[k] = idx.findCookieRootMut(k)
	}
	if idx.sched == nil || idx.sched.Len() <= 1 {
		return
	}
	n := idx.sched.Len()
	idx.windowOverlaps = make([][]int, n)
	for i := 0; i < n; i++ {
		wi := idx.sched.Window(i)
		if wi.Start.IsZero() || wi.End.IsZero() {
			continue
		}
		for j := i + 1; j < n; j++ {
			wj := idx.sched.Window(j)
			if wj.Start.IsZero() {
				continue
			}
			// sched is sorted by Start: once wj.Start > wi.End, no later
			// window can overlap wi.
			if wj.Start.After(wi.End) {
				break
			}
			idx.windowOverlaps[i] = append(idx.windowOverlaps[i], j)
			idx.windowOverlaps[j] = append(idx.windowOverlaps[j], i)
		}
	}
}

func (idx *LoginWallIndex) lookupStats(normHost, lowerHeader string, h [32]byte) *loginWallValueStats {
	if idx == nil || len(idx.byScope) == 0 {
		return nil
	}
	if bucket := idx.byScope[loginWallScopeKey{host: normHost, header: lowerHeader}]; len(bucket) > 0 {
		if st, ok := bucket[h]; ok {
			return st
		}
	}
	if normHost != "" {
		if bucket := idx.byScope[loginWallScopeKey{host: "", header: lowerHeader}]; len(bucket) > 0 {
			if st, ok := bucket[h]; ok {
				return st
			}
		}
	}
	return nil
}

// HasValue reports whether normVal appears word-for-word under (host,
// lowerHeader) in idx.
func (idx *LoginWallIndex) HasValue(host, lowerHeader, normVal string) bool {
	if idx == nil || normVal == "" {
		return false
	}
	normHost := NormalizeLoginWallHost(host)
	return idx.lookupStats(normHost, lowerHeader, sha256.Sum256([]byte(normVal))) != nil
}

// MatchingLiveHeaders returns the sorted non-noise login/cookie/tenant header
// names in liveLower whose normalized values appear word-for-word in idx under
// host. Returns nil when none match (fresh per-run token, masked login, or
// renamed tenant), enabling callers to skip candidate filtering in O(1).
func (idx *LoginWallIndex) MatchingLiveHeaders(host string, liveLower map[string]string, isNoise func(lowerHeader string) bool) []string {
	if idx == nil || len(idx.byScope) == 0 || len(liveLower) == 0 {
		return nil
	}
	normHost := NormalizeLoginWallHost(host)
	var matched []string
	for k, rawVal := range liveLower {
		if !IsLoginWallHeader(k) {
			continue
		}
		if isNoise != nil && isNoise(k) {
			continue
		}
		normVal := NormalizeLoginWallValue(k, rawVal)
		if normVal == "" {
			continue
		}
		if idx.lookupStats(normHost, k, sha256.Sum256([]byte(normVal))) != nil {
			matched = append(matched, k)
		}
	}
	if len(matched) > 1 {
		sort.Strings(matched)
	}
	return matched
}

// strictlySequential reports whether value hashes hA and hB under (normHost,
// lowerHeader) represent a clean sequential token renewal: each value appears
// in at least 3 distinct recorded test windows and all recorded calls of one
// value precede all recorded calls of the other with zero interleaving.
func (idx *LoginWallIndex) strictlySequential(normHost, lowerHeader string, hA, hB [32]byte) bool {
	stA := idx.lookupStats(normHost, lowerHeader, hA)
	stB := idx.lookupStats(normHost, lowerHeader, hB)
	if stA == nil || stB == nil {
		return false
	}
	if len(stA.windowIndices) < minSequentialRenewalTests || len(stB.windowIndices) < minSequentialRenewalTests {
		return false
	}
	if stA.minReqTime.IsZero() || stA.maxReqTime.IsZero() || stB.minReqTime.IsZero() || stB.maxReqTime.IsZero() {
		return false
	}
	return stA.maxReqTime.Before(stB.minReqTime) || stB.maxReqTime.Before(stA.minReqTime)
}

func (idx *LoginWallIndex) liveInOpenOrOverlappingWindow(openIdx int, liveStats *loginWallValueStats) bool {
	if idx == nil || liveStats == nil || openIdx < 0 {
		return false
	}
	if _, ok := liveStats.windowIndices[openIdx]; ok {
		return true
	}
	if openIdx < len(idx.windowOverlaps) {
		for _, peer := range idx.windowOverlaps[openIdx] {
			if _, ok := liveStats.windowIndices[peer]; ok {
				return true
			}
		}
	}
	return false
}

// LoginWallQuery carries the per-candidate inputs to LoginWallIndex.Evaluate.
type LoginWallQuery struct {
	Host                  string
	OpenTest              string
	OwnedByOpenTest       bool
	LiveLower             map[string]string
	RecLower              map[string]string
	MatchedKeys           []string
	IsNoise               func(lowerHeader string) bool
	IsMaskedOrSameUser    func(lowerHeader, recRaw, liveRaw string) bool
	LiveInOpenTestInbound func(rawVal, normVal string) bool
}

// Evaluate decides whether a candidate recording carrying q.RecLower must be
// refused for q.LiveLower under the shared login wall.
//
// Rules:
//  1. Unseen live values (fresh per-run tokens, renamed tenants) never refuse.
//  2. Masked logins and same-user refreshed identities (JWT/SigV4/Basic/HMAC)
//     never refuse.
//  3. Tenant headers whose live value stands in the set under this host always
//     refuse a candidate carrying a different tenant.
//  4. Non-owned recordings (another test's or outside-test) always refuse when
//     live stands in the set under this host and the candidate carries another
//     login.
//  5. An open test's own recording carrying another login is refused only if:
//     - the live login stands in the open test's own inbound request, OR
//     - all three hold: (a) the open test overlaps other recorded tests, (b) a
//     recording with the live login lies in the open test's window or an
//     overlapping test's window, and (c) the live and recorded values are not
//     strictly sequential (>= 3 distinct tests each, non-interleaving).
//     Otherwise the own recording stays eligible (with one header-name notice).
func (idx *LoginWallIndex) Evaluate(q LoginWallQuery) (refused bool, refusedHeaders []string) {
	if idx == nil || len(q.LiveLower) == 0 || len(q.RecLower) == 0 {
		return false, nil
	}
	keys := q.MatchedKeys
	if keys == nil {
		keys = idx.MatchingLiveHeaders(q.Host, q.LiveLower, q.IsNoise)
	}
	if len(keys) == 0 {
		return false, nil
	}
	normHost := NormalizeLoginWallHost(q.Host)
	openIdx := -1
	if q.OwnedByOpenTest && q.OpenTest != "" && idx.sched != nil {
		if wi, ok := idx.sched.IndexOfTest(q.OpenTest); ok {
			openIdx = wi
		}
	}
	openHasOverlap := openIdx >= 0 && openIdx < len(idx.windowOverlaps) && len(idx.windowOverlaps[openIdx]) > 0

	for _, k := range keys {
		if q.IsNoise != nil && q.IsNoise(k) {
			continue
		}
		recRaw, ok := q.RecLower[k]
		if !ok {
			continue
		}
		liveRaw := q.LiveLower[k]
		liveNorm := NormalizeLoginWallValue(k, liveRaw)
		recNorm := NormalizeLoginWallValue(k, recRaw)
		if liveNorm == "" || recNorm == "" || liveNorm == recNorm {
			continue
		}
		if q.IsMaskedOrSameUser != nil && q.IsMaskedOrSameUser(k, recRaw, liveRaw) {
			continue
		}
		if k == "cookie" && idx.SameCookieLogin(q.Host, liveRaw, recRaw) {
			continue
		}
		if SameReadableLoginUser(k, recRaw, liveRaw) {
			continue
		}
		if BothWorkloadTokens(recRaw, liveRaw) {
			continue
		}

		// Readable user identities that name different users (JWT sub, HTTP
		// Basic username, static SigV4 key) are never a renewal.
		if HasDifferentReadableLoginUser(k, recRaw, liveRaw) {
			refusedHeaders = append(refusedHeaders, k)
			continue
		}

		// Tenant headers with live present in the set stay a hard wall.
		if IsTenantWallHeader(k) {
			refusedHeaders = append(refusedHeaders, k)
			continue
		}

		// Never answer with another test's (or unowned) recording carrying
		// a different login when live stands in the set.
		if !q.OwnedByOpenTest {
			refusedHeaders = append(refusedHeaders, k)
			continue
		}

		// Open test's own recording: refuse if live login was passed through
		// from the open test's own inbound request.
		if q.LiveInOpenTestInbound != nil && q.LiveInOpenTestInbound(strings.TrimSpace(liveRaw), liveNorm) {
			refusedHeaders = append(refusedHeaders, k)
			continue
		}

		// Open test's own recording: refuse if live and recorded logins ran
		// concurrently in time rather than as a sequential renewal (for
		// example, a background user wrapping or overlapping foreground tests,
		// or two users alternating across non-overlapping tests).
		liveHash := sha256.Sum256([]byte(liveNorm))
		recHash := sha256.Sum256([]byte(recNorm))
		liveStats := idx.lookupStats(normHost, k, liveHash)
		recStats := idx.lookupStats(normHost, k, recHash)
		if concurrentLoginTimelines(liveStats, recStats, openHasOverlap) {
			refusedHeaders = append(refusedHeaders, k)
			continue
		}

		// Open test's own recording: refuse only if (a) open test overlaps
		// others, (b) live login appears in open or overlapping window, and
		// (c) live & recorded values are not strictly sequential (>= 3 tests).
		if openHasOverlap {
			if idx.liveInOpenOrOverlappingWindow(openIdx, liveStats) {
				if !idx.strictlySequential(normHost, k, liveHash, recHash) {
					refusedHeaders = append(refusedHeaders, k)
					continue
				}
			}
		}
	}
	if len(refusedHeaders) == 0 {
		return false, nil
	}
	return true, refusedHeaders
}

// concurrentLoginTimelines reports whether two recorded login values overlap in
// time in a way that identifies concurrent sessions rather than a sequential
// token renewal:
//  1. Their recorded [minReqTime, maxReqTime] spans strictly overlap AND one
//     ran outside test windows while the other ran inside tests (background
//     user alongside foreground tests).
//  2. One span strictly wraps the other (seen both before and after the other).
//  3. Tests do not overlap, yet both values span >= 2 distinct test windows
//     with overlapping timelines (alternating users across sequential tests).
func concurrentLoginTimelines(a, b *loginWallValueStats, openHasOverlap bool) bool {
	if a == nil || b == nil ||
		a.minReqTime.IsZero() || a.maxReqTime.IsZero() ||
		b.minReqTime.IsZero() || b.maxReqTime.IsZero() {
		return false
	}
	if !a.minReqTime.Before(b.maxReqTime) || !b.minReqTime.Before(a.maxReqTime) {
		return false
	}
	if a.outsideTest != b.outsideTest {
		return true
	}
	if (a.minReqTime.Before(b.minReqTime) && a.maxReqTime.After(b.maxReqTime)) ||
		(b.minReqTime.Before(a.minReqTime) && b.maxReqTime.After(a.maxReqTime)) {
		return true
	}
	if !openHasOverlap && len(a.windowIndices) >= 2 && len(b.windowIndices) >= 2 {
		return true
	}
	return false
}

// LoginReadTier ranks a candidate recording for a READ inside an open test:
//
//	1 = unused, own window, same login
//	2 = unused, own window, other login qualifying as a renewal (with notice)
//	3 = used, own window (or previously served to this live call), same login
//	4 = other candidate permitted by the cross-test login wall
//	0 = refused / ineligible
type LoginReadTier int

const (
	LoginReadTierRefused       LoginReadTier = 0
	LoginReadTierOwnUnusedSame LoginReadTier = 1
	LoginReadTierOwnRenewal    LoginReadTier = 2
	LoginReadTierOwnRepeatSame LoginReadTier = 3
	LoginReadTierFallbackWall  LoginReadTier = 4
)

// LoginReadQuery carries the per-candidate inputs to ClassifyLoginReadCandidate
// and IsInTestRenewal.
type LoginReadQuery struct {
	Host                     string
	OpenTest                 string
	OwnedByOpenTest          bool
	Concurrent               bool
	Used                     bool
	ServedToLiveKey          bool
	IsWrite                  bool
	LiveLower                map[string]string
	RecLower                 map[string]string
	MatchedKeys              []string
	IsNoise                  func(lowerHeader string) bool
	IsMaskedOrSameUser       func(lowerHeader, recRaw, liveRaw string) bool
	HasDifferentReadableUser func(lowerHeader, recRaw, liveRaw string) bool
	LiveInOpenTestInbound    func(rawVal, normVal string) bool
}

// IsInTestRenewal reports whether an unused, own-window recording carrying a
// different login qualifies as a renewal of q.LiveLower:
//   - never for tenant headers;
//   - never when both logins carry readable user identities that differ (e.g.
//     JWT sub, HTTP Basic user, static SigV4 key);
//   - never when the live login came straight from the open test's inbound
//     request;
//   - the candidate's login starts strictly later than the live login's last
//     recorded use (the old value never comes back in the whole recording),
//     AND either both values appeared in the open test's own window (mid-test
//     renewal in a short or long recording) or both values satisfy the
//     strictly-sequential >=3-test renewal rule.
func (idx *LoginWallIndex) IsInTestRenewal(q LoginReadQuery) bool {
	if idx == nil || !q.OwnedByOpenTest || q.Concurrent || q.Used {
		return false
	}
	if len(q.LiveLower) == 0 || len(q.RecLower) == 0 {
		return false
	}
	normHost := NormalizeLoginWallHost(q.Host)
	openIdx := -1
	if q.OpenTest != "" && idx.sched != nil {
		if wi, ok := idx.sched.IndexOfTest(q.OpenTest); ok {
			openIdx = wi
		}
	}
	keys := q.MatchedKeys
	if keys == nil {
		keys = idx.MatchingLiveHeaders(q.Host, q.LiveLower, q.IsNoise)
	}
	matchedSet := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		matchedSet[k] = struct{}{}
	}
	anyDiffering := false
	for k, liveRaw := range q.LiveLower {
		if !IsLoginWallHeader(k) {
			continue
		}
		if q.IsNoise != nil && q.IsNoise(k) {
			continue
		}
		liveNorm := NormalizeLoginWallValue(k, liveRaw)
		if liveNorm == "" {
			continue
		}
		recRaw, ok := q.RecLower[k]
		if !ok {
			return false
		}
		recNorm := NormalizeLoginWallValue(k, recRaw)
		if recNorm == "" || liveNorm == recNorm {
			continue
		}
		if q.IsMaskedOrSameUser != nil && q.IsMaskedOrSameUser(k, recRaw, liveRaw) {
			continue
		}
		if k == "cookie" && idx.SameCookieLogin(q.Host, liveRaw, recRaw) {
			anyDiffering = true
			continue
		}
		if SameReadableLoginUser(k, recRaw, liveRaw) {
			continue
		}
		if BothWorkloadTokens(recRaw, liveRaw) {
			anyDiffering = true
			continue
		}
		if HasDifferentReadableLoginUser(k, recRaw, liveRaw) ||
			(q.HasDifferentReadableUser != nil && q.HasDifferentReadableUser(k, recRaw, liveRaw)) {
			return false
		}
		if IsTenantWallHeader(k) {
			return false
		}
		anyDiffering = true
		if _, inSet := matchedSet[k]; !inSet {
			// Live login stands nowhere in the recording: fresh token at replay.
			continue
		}
		if q.LiveInOpenTestInbound != nil && q.LiveInOpenTestInbound(strings.TrimSpace(liveRaw), liveNorm) {
			return false
		}
		liveHash := sha256.Sum256([]byte(liveNorm))
		recHash := sha256.Sum256([]byte(recNorm))
		liveStats := idx.lookupStats(normHost, k, liveHash)
		recStats := idx.lookupStats(normHost, k, recHash)
		if liveStats == nil || recStats == nil {
			return false
		}
		if liveStats.maxReqTime.IsZero() || recStats.minReqTime.IsZero() || !liveStats.maxReqTime.Before(recStats.minReqTime) {
			return false
		}
		inSameOpenWindow := false
		if openIdx >= 0 {
			_, liveInOpen := liveStats.windowIndices[openIdx]
			_, recInOpen := recStats.windowIndices[openIdx]
			inSameOpenWindow = liveInOpen && recInOpen
		}
		if !inSameOpenWindow && !idx.strictlySequential(normHost, k, liveHash, recHash) {
			return false
		}
	}
	return anyDiffering
}

// ClassifyLoginReadCandidate implements the shared 4-tier login order for
// calls inside an open test across HTTP/1.1, HTTP/2, and gRPC:
//  1. Unused, own non-concurrent window, same login (Tier 1).
//  2. Unused, own non-concurrent window, other login qualifying as a renewal
//     (Tier 2, caller emits one notice).
//  3. Used, own window or previously served to this live call, same login
//     (Tier 3, reads only; writes never repeat through Tier 3).
//  4. Everything else evaluated by the cross-test login wall (Tier 4 or 0).
//
// When the live login stands nowhere in the recording (every token new at
// replay), nothing is walled and unused own recordings stay ahead of repeats.
func (idx *LoginWallIndex) ClassifyLoginReadCandidate(q LoginReadQuery) (LoginReadTier, []string) {
	isMaskedOrSame := q.IsMaskedOrSameUser
	if idx != nil && len(idx.cookieChain) > 0 {
		base := isMaskedOrSame
		isMaskedOrSame = func(lowerHeader, recRaw, liveRaw string) bool {
			if base != nil && base(lowerHeader, recRaw, liveRaw) {
				return true
			}
			return lowerHeader == "cookie" && idx.SameCookieLogin(q.Host, liveRaw, recRaw)
		}
	}
	sameLogin := SameLoginHeaders(q.LiveLower, q.RecLower, q.IsNoise, isMaskedOrSame)
	ownExclusive := q.OwnedByOpenTest && !q.Concurrent

	// Never treat two different readable users (JWT sub, Basic user, static
	// SigV4 key) as the same user or a renewal, even when the live token is fresh.
	for k, liveRaw := range q.LiveLower {
		if !IsLoginWallHeader(k) || (q.IsNoise != nil && q.IsNoise(k)) {
			continue
		}
		recRaw, ok := q.RecLower[k]
		if !ok {
			continue
		}
		if q.IsMaskedOrSameUser != nil && q.IsMaskedOrSameUser(k, recRaw, liveRaw) {
			continue
		}
		if BothWorkloadTokens(recRaw, liveRaw) {
			continue
		}
		if HasDifferentReadableLoginUser(k, recRaw, liveRaw) ||
			(q.HasDifferentReadableUser != nil && q.HasDifferentReadableUser(k, recRaw, liveRaw)) {
			return LoginReadTierRefused, []string{k}
		}
	}

	if !q.Used {
		if ownExclusive && sameLogin {
			return LoginReadTierOwnUnusedSame, nil
		}
		keys := q.MatchedKeys
		if keys == nil && idx != nil {
			keys = idx.MatchingLiveHeaders(q.Host, q.LiveLower, q.IsNoise)
		}
		if ownExclusive && len(keys) == 0 {
			// Live login stands nowhere in the recording: preserve normal
			// own-unused precedence before any repeat.
			return LoginReadTierOwnUnusedSame, nil
		}
		if ownExclusive && idx != nil {
			qCopy := q
			qCopy.MatchedKeys = keys
			if idx.IsInTestRenewal(qCopy) {
				return LoginReadTierOwnRenewal, nil
			}
		}
		if idx != nil {
			refused, hdrs := idx.Evaluate(LoginWallQuery{
				Host:                  q.Host,
				OpenTest:              q.OpenTest,
				OwnedByOpenTest:       ownExclusive,
				LiveLower:             q.LiveLower,
				RecLower:              q.RecLower,
				MatchedKeys:           keys,
				IsNoise:               q.IsNoise,
				IsMaskedOrSameUser:    q.IsMaskedOrSameUser,
				LiveInOpenTestInbound: q.LiveInOpenTestInbound,
			})
			if refused {
				return LoginReadTierRefused, hdrs
			}
		}
		return LoginReadTierFallbackWall, nil
	}

	// Used candidate: repeat allowed ONLY for reads with the same login on the
	// open test's own (or previously served to this exact live call) recording.
	if q.IsWrite {
		return LoginReadTierRefused, nil
	}
	sameOrWorkload := sameLogin || SameLoginHeaders(q.LiveLower, q.RecLower, q.IsNoise, func(lh, rr, lr string) bool {
		if isMaskedOrSame != nil && isMaskedOrSame(lh, rr, lr) {
			return true
		}
		return BothWorkloadTokens(rr, lr)
	})
	if sameOrWorkload && (ownExclusive || q.ServedToLiveKey) {
		return LoginReadTierOwnRepeatSame, nil
	}
	return LoginReadTierRefused, nil
}

// FormatLoginWallRefusalReason returns a secret-safe refusal message naming
// only the header names that triggered the login wall (never their values).
func FormatLoginWallRefusalReason(headers []string) string {
	if len(headers) == 0 {
		return "recording refused: login header differs"
	}
	seen := make(map[string]struct{}, len(headers))
	uniq := make([]string, 0, len(headers))
	for _, h := range headers {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			continue
		}
		if _, ok := seen[h]; ok {
			continue
		}
		seen[h] = struct{}{}
		uniq = append(uniq, h)
	}
	if len(uniq) == 0 {
		return "recording refused: login header differs"
	}
	sort.Strings(uniq)
	return "recording refused: login header " + strings.Join(uniq, ", ") + " differs"
}
