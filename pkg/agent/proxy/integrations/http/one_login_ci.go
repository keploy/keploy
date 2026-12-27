package http

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	nethttp "net/http"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"sync"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/authid"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

type oneLoginCISlot struct{}

// oneLoginCITracker holds per-replay state for the "one login in CI" rule:
//   - seenLogins: normalized login identities actually sent by the app during
//     this replay (app start, between-test calls, and inside tests), compared
//     as a login (readable user identity or normalized token digest), never as
//     a raw header string.
//   - seenCookies: raw cookie header strings sent by the app per host, kept in
//     memory only for LoginWallIndex.SameCookieLogin chain checks (never logged).
//   - servedByLiveLogin: per-live-login ledger of open-test mock names served
//     without consuming them from mockDb while the recording's own login has
//     not been seen live yet, so the recording remains unused for its own login.
//   - ruleAServed: non-consuming per-set mark for outside second look outside-of-test second
//     look polling sequences (serves 1, 2, 3, 3, 3 without consuming from mockDb).
type oneLoginCITracker struct {
	mu                     sync.RWMutex
	lastEpoch              uint64
	seenLogins             map[string]struct{}
	seenCookies            map[string][]string
	servedByLiveLogin      map[string]map[string]struct{}
	servedOrderByLiveLogin map[string][]string
	keptForOwnLogin        map[string]*models.Mock
	ruleAServed            map[string]struct{}
	seenBodyPrincipals     map[string]map[string]struct{}
	hooked                 bool
}

func (h *HTTP) oneLoginCITrackerFor(mockDb integrations.MockMemDb) *oneLoginCITracker {
	if mockDb == nil {
		return nil
	}
	epoch, hasEpoch := integrations.StagingEpochOf(mockDb)
	if v, kept := integrations.Keep(mockDb, oneLoginCISlot{}, func() any {
		return &oneLoginCITracker{}
	}); kept {
		if tr, ok := v.(*oneLoginCITracker); ok && tr != nil {
			if hasEpoch && epoch != 0 && integrations.KeptGeneration(epoch) {
				tr.mu.Lock()
				if epoch < tr.lastEpoch {
					tr.mu.Unlock()
					return nil
				}
				if epoch > tr.lastEpoch {
					tr.lastEpoch = epoch
					tr.seenLogins = nil
					tr.seenCookies = nil
					tr.servedByLiveLogin = nil
					tr.servedOrderByLiveLogin = nil
					tr.keptForOwnLogin = nil
					tr.ruleAServed = nil
					tr.seenBodyPrincipals = nil
				}
				needHook := !tr.hooked
				if needHook {
					tr.hooked = true
				}
				tr.mu.Unlock()
				if needHook {
					integrations.WhenRestaged(mockDb, oneLoginCISlot{}, func() {
						tr.mu.Lock()
						tr.lastEpoch = 0
						tr.seenLogins = nil
						tr.seenCookies = nil
						tr.servedByLiveLogin = nil
						tr.servedOrderByLiveLogin = nil
						tr.keptForOwnLogin = nil
						tr.ruleAServed = nil
						tr.seenBodyPrincipals = nil
						tr.hooked = false
						tr.mu.Unlock()
					})
				}
			}
			return tr
		}
	}
	// Fallback for unit-test MockMemDb implementations that do not support Keep.
	// Only pointer receivers are guaranteed hashable as sync.Map keys (a struct
	// wrapping an interface with a non-comparable dynamic value still panics on
	// sync.Map.Load even when reflect.Type.Comparable() is true).
	rv := reflect.ValueOf(mockDb)
	if !rv.IsValid() || rv.Kind() != reflect.Pointer || rv.IsNil() {
		return nil
	}
	if v, ok := h.oneLoginFallback.Load(mockDb); ok {
		return v.(*oneLoginCITracker)
	}
	tr := &oneLoginCITracker{}
	actual, _ := h.oneLoginFallback.LoadOrStore(mockDb, tr)
	return actual.(*oneLoginCITracker)
}

func oneLoginHostKey(host string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	if i := strings.LastIndex(h, ":"); i > 0 && !strings.Contains(h, "]") {
		h = h[:i]
	}
	return h
}

// isRecordedHeaderMasked reports whether a recorded header value was masked
// by secret obfuscation (placeholder/stars, [REDACTED], or covered by the
// recording's noise.value obfuscation regexes).
func isRecordedHeaderMasked(recMock *models.Mock, rv string) bool {
	if authid.IsMasked(rv) || strings.Contains(rv, "[REDACTED]") {
		return true
	}
	if recMock != nil && len(recMock.Noise) > 0 {
		if nc := util.NewNoiseChecker(recMock.Noise); nc != nil && (nc.IsNoisy(rv) || nc.IsNoisyWithin(rv)) {
			return true
		}
	}
	return false
}

func oneLoginIdentityKey(hostKey, lk, rawVal string, recorded bool) (string, bool) {
	if !models.IsLoginWallHeader(lk) {
		return "", false
	}
	if strings.TrimSpace(rawVal) == "" {
		return "", false
	}
	if recorded && (authid.IsMasked(rawVal) || strings.Contains(rawVal, "[REDACTED]")) {
		return "", false
	}
	var (
		id   string
		kind authid.Kind
	)
	if recorded {
		id, kind = authid.IdentityRecorded(rawVal, nil)
	} else {
		id, kind = authid.Identity(rawVal)
	}
	if kind != authid.KindUnknown && kind != authid.KindOpaque && id != "" {
		return hostKey + "|" + lk + "|" + string(kind) + ":" + id, true
	}
	norm := models.NormalizeLoginWallValue(lk, rawVal)
	if norm == "" {
		return "", false
	}
	sum := sha256.Sum256([]byte(norm))
	return hostKey + "|" + lk + "|h:" + hex.EncodeToString(sum[:16]), true
}

func (h *HTTP) recordLiveLoginForCI(ctx context.Context, input *req, live destination, mockDb integrations.MockMemDb, headerNoise map[string][]string) {
	if input == nil || mockDb == nil || isDryMatch(ctx) || len(input.header) == 0 {
		return
	}
	tr := h.oneLoginCITrackerFor(mockDb)
	if tr == nil {
		return
	}
	host := live.host
	if host == "" {
		host = liveHost(input)
	}
	hostKey := oneLoginHostKey(host)
	liveH := buildLiveHeaderLower(input.header)
	var keys []string
	var cookieRaw string
	for lk, lv := range liveH {
		if !models.IsLoginWallHeader(lk) {
			continue
		}
		if _, noisy := headerNoise[lk]; noisy {
			continue
		}
		if k, ok := oneLoginIdentityKey(hostKey, lk, lv, false); ok {
			keys = append(keys, k)
		}
		if lk == "cookie" && strings.TrimSpace(lv) != "" {
			cookieRaw = lv
		}
	}
	if len(keys) == 0 && cookieRaw == "" {
		return
	}
	tr.mu.Lock()
	if tr.seenLogins == nil {
		tr.seenLogins = make(map[string]struct{}, 8)
	}
	for _, k := range keys {
		tr.seenLogins[k] = struct{}{}
	}
	if cookieRaw != "" {
		if tr.seenCookies == nil {
			tr.seenCookies = make(map[string][]string, 4)
		}
		existing := tr.seenCookies[hostKey]
		found := false
		for _, c := range existing {
			if c == cookieRaw {
				found = true
				break
			}
		}
		if !found && len(existing) < 32 {
			tr.seenCookies[hostKey] = append(existing, cookieRaw)
		}
	}
	tr.mu.Unlock()
}

// recordServedLoginResponseCookies records non-LB, non-analytics session
// cookies issued in a served sign-in response (Set-Cookie) as seen live in
// this replay, so when two users sign in during startup both sessions are
// known before the first test opens (while an absent user who never signed
// in remains unseen). Skipped if the request carried a differing login header
// from stub so an unseen-login cross-serve never marks the recorded user seen.
func (h *HTTP) recordServedLoginResponseCookies(ctx context.Context, input *req, live destination, mockDb integrations.MockMemDb, stub *models.Mock, headerNoise map[string][]string) {
	if input == nil || mockDb == nil || stub == nil || !hasHTTPResponseOrSpilled(stub) || isDryMatch(ctx) {
		return
	}
	if _, noisy := headerNoise["cookie"]; noisy {
		return
	}
	resp := httpRespOf(stub)
	if resp == nil || len(resp.Header) == 0 {
		return
	}
	var setCookies []string
	for k, v := range resp.Header {
		if strings.EqualFold(strings.TrimSpace(k), "set-cookie") && strings.TrimSpace(v) != "" {
			setCookies = append(setCookies, v)
		}
	}
	if len(setCookies) == 0 {
		return
	}
	// Do not record response cookies from a cross-login serve.
	if stub.Spec.HTTPReq != nil && len(stub.Spec.HTTPReq.Header) > 0 && !hasExactLoginMatch(input, stub) {
		return
	}
	tr := h.oneLoginCITrackerFor(mockDb)
	if tr == nil {
		return
	}
	host := live.host
	if host == "" {
		host = liveHost(input)
	}
	hostKey := oneLoginHostKey(host)
	var keys []string
	var rawPairs []string
	for _, rawSC := range setCookies {
		for _, line := range strings.Split(rawSC, "\n") {
			pair := strings.TrimSpace(line)
			if semi := strings.IndexByte(pair, ';'); semi >= 0 {
				pair = strings.TrimSpace(pair[:semi])
			}
			eq := strings.IndexByte(pair, '=')
			if eq <= 0 {
				continue
			}
			cname := strings.TrimSpace(pair[:eq])
			cval := strings.TrimSpace(pair[eq+1:])
			if cname == "" || cval == "" || strings.EqualFold(cval, "deleted") {
				continue
			}
			if models.IsLoadBalancerCookieName(cname) || models.IsAnalyticsCookieName(cname) {
				continue
			}
			cookiePair := cname + "=" + cval
			if k, ok := oneLoginIdentityKey(hostKey, "cookie", cookiePair, false); ok {
				keys = append(keys, k)
				rawPairs = append(rawPairs, cookiePair)
			}
		}
	}
	if len(keys) == 0 {
		return
	}
	tr.mu.Lock()
	if tr.seenLogins == nil {
		tr.seenLogins = make(map[string]struct{}, 8)
	}
	for _, k := range keys {
		tr.seenLogins[k] = struct{}{}
	}
	if tr.seenCookies == nil {
		tr.seenCookies = make(map[string][]string, 4)
	}
	existing := tr.seenCookies[hostKey]
	for _, cp := range rawPairs {
		found := false
		for _, c := range existing {
			if c == cp {
				found = true
				break
			}
		}
		if !found && len(existing) < 32 {
			existing = append(existing, cp)
		}
	}
	tr.seenCookies[hostKey] = existing
	tr.mu.Unlock()
}

// recordServedOwnLogin records a served mock's login identity as seen live
// when it was served normally (exact match or same-user renewal, NOT via the
// unseen-login cross-serve ledger), covering renewed opaque tokens.
func (tr *oneLoginCITracker) recordServedOwnLogin(host string, m *models.Mock, isNoise func(string) bool) {
	if tr == nil || m == nil || m.Spec.HTTPReq == nil {
		return
	}
	hostKey := oneLoginHostKey(host)
	var keys []string
	for hk, rv := range m.Spec.HTTPReq.Header {
		lk := strings.ToLower(hk)
		if !models.IsLoginWallHeader(lk) {
			continue
		}
		if isNoise != nil && isNoise(lk) {
			continue
		}
		if isRecordedHeaderMasked(m, rv) {
			continue
		}
		if k, ok := oneLoginIdentityKey(hostKey, lk, rv, true); ok {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return
	}
	tr.mu.Lock()
	if tr.seenLogins == nil {
		tr.seenLogins = make(map[string]struct{}, 8)
	}
	for _, k := range keys {
		tr.seenLogins[k] = struct{}{}
	}
	tr.mu.Unlock()
}

// hasSeenRecordedLoginLive reports whether any differing non-tenant login
// header on recMock has already been seen live from the app in this replay.
func (tr *oneLoginCITracker) hasSeenRecordedLoginLive(host string, liveH map[string]string, recMock *models.Mock, idx *models.LoginWallIndex, isNoise func(string) bool) bool {
	if tr == nil || recMock == nil || recMock.Spec.HTTPReq == nil {
		return false
	}
	hostKey := oneLoginHostKey(host)
	tr.mu.RLock()
	defer tr.mu.RUnlock()
	if len(tr.seenLogins) == 0 && len(tr.seenCookies) == 0 {
		return false
	}
	for hk, rv := range recMock.Spec.HTTPReq.Header {
		lk := strings.ToLower(hk)
		if !models.IsLoginWallHeader(lk) {
			continue
		}
		if isNoise != nil && isNoise(lk) {
			continue
		}
		if isRecordedHeaderMasked(recMock, rv) {
			continue
		}
		recKey, okRec := oneLoginIdentityKey(hostKey, lk, rv, true)
		if !okRec {
			continue
		}
		if liveRaw, hasLive := liveH[lk]; hasLive {
			if liveKey, okLive := oneLoginIdentityKey(hostKey, lk, liveRaw, false); okLive && liveKey == recKey {
				continue
			}
			if lk == "cookie" && idx != nil && idx.SameCookieLogin(host, liveRaw, rv) {
				continue
			}
			if idx != nil && idx.AreStrictlySequential(host, lk, liveRaw, rv) {
				continue
			}
		}
		if _, seen := tr.seenLogins[recKey]; seen {
			return true
		}
		if lk == "cookie" && idx != nil {
			for _, seenCookie := range tr.seenCookies[hostKey] {
				if idx.SameCookieLogin(host, seenCookie, rv) {
					return true
				}
			}
		}
	}
	return false
}

func liveLoginLedgerKey(host string, liveH map[string]string, isNoise func(string) bool) string {
	hostKey := oneLoginHostKey(host)
	var parts []string
	for lk, lv := range liveH {
		if !models.IsLoginWallHeader(lk) {
			continue
		}
		if isNoise != nil && isNoise(lk) {
			continue
		}
		if k, ok := oneLoginIdentityKey(hostKey, lk, lv, false); ok {
			parts = append(parts, k)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	sort.Strings(parts)
	return strings.Join(parts, "&")
}

func (tr *oneLoginCITracker) wasServedForLiveLogin(liveKey, mockName string) bool {
	if tr == nil || liveKey == "" || mockName == "" {
		return false
	}
	tr.mu.RLock()
	defer tr.mu.RUnlock()
	m := tr.servedByLiveLogin[liveKey]
	if m == nil {
		return false
	}
	_, ok := m[mockName]
	return ok
}

func (tr *oneLoginCITracker) tryClaimForLiveLogin(liveKey, mockName string, allowRepeat bool) bool {
	if tr == nil || liveKey == "" || mockName == "" {
		return true
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.servedByLiveLogin == nil {
		tr.servedByLiveLogin = make(map[string]map[string]struct{}, 4)
	}
	m := tr.servedByLiveLogin[liveKey]
	if m == nil {
		m = make(map[string]struct{}, 8)
		tr.servedByLiveLogin[liveKey] = m
	}
	if _, already := m[mockName]; already {
		return allowRepeat
	}
	m[mockName] = struct{}{}
	if tr.servedOrderByLiveLogin == nil {
		tr.servedOrderByLiveLogin = make(map[string][]string, 4)
	}
	tr.servedOrderByLiveLogin[liveKey] = append(tr.servedOrderByLiveLogin[liveKey], mockName)
	return true
}

func (tr *oneLoginCITracker) markServedForLiveLogin(liveKey, mockName string) {
	if tr == nil || liveKey == "" || mockName == "" {
		return
	}
	tr.mu.Lock()
	if tr.servedByLiveLogin == nil {
		tr.servedByLiveLogin = make(map[string]map[string]struct{}, 4)
	}
	m := tr.servedByLiveLogin[liveKey]
	if m == nil {
		m = make(map[string]struct{}, 8)
		tr.servedByLiveLogin[liveKey] = m
	}
	if _, already := m[mockName]; !already {
		m[mockName] = struct{}{}
		if tr.servedOrderByLiveLogin == nil {
			tr.servedOrderByLiveLogin = make(map[string][]string, 4)
		}
		tr.servedOrderByLiveLogin[liveKey] = append(tr.servedOrderByLiveLogin[liveKey], mockName)
	}
	tr.mu.Unlock()
}

// lastServedReadForLiveLogin returns the most recently cross-served read-only
// recording in fits for liveKey so repeated reads (cold cache / retry) under
// one CI login saturate on the last read while extra writes stay refused.
func (tr *oneLoginCITracker) lastServedReadForLiveLogin(liveKey string, fits []*models.Mock) *models.Mock {
	if tr == nil || liveKey == "" || len(fits) == 0 {
		return nil
	}
	tr.mu.RLock()
	order := tr.servedOrderByLiveLogin[liveKey]
	if len(order) == 0 {
		tr.mu.RUnlock()
		return nil
	}
	orderCopy := make([]string, len(order))
	copy(orderCopy, order)
	tr.mu.RUnlock()
	for i := len(orderCopy) - 1; i >= 0; i-- {
		wantName := orderCopy[i]
		for _, m := range fits {
			if m != nil && m.Name == wantName && isReadOnlyHTTPMock(m) {
				return m
			}
		}
	}
	return nil
}

func (tr *oneLoginCITracker) wasRuleAServed(mockName string) bool {
	if tr == nil || mockName == "" {
		return false
	}
	tr.mu.RLock()
	_, ok := tr.ruleAServed[mockName]
	tr.mu.RUnlock()
	return ok
}

func (tr *oneLoginCITracker) markRuleAServed(mockName string) {
	if tr == nil || mockName == "" {
		return
	}
	tr.mu.Lock()
	if tr.ruleAServed == nil {
		tr.ruleAServed = make(map[string]struct{}, 8)
	}
	tr.ruleAServed[mockName] = struct{}{}
	tr.mu.Unlock()
}

func (tr *oneLoginCITracker) noteBodyLoginPrincipal(routeKey, principal string) {
	if tr == nil || routeKey == "" || principal == "" {
		return
	}
	p := strings.ToLower(strings.TrimSpace(principal))
	if p == "" {
		return
	}
	tr.mu.Lock()
	if tr.seenBodyPrincipals == nil {
		tr.seenBodyPrincipals = make(map[string]map[string]struct{}, 4)
	}
	if tr.seenBodyPrincipals[routeKey] == nil {
		tr.seenBodyPrincipals[routeKey] = make(map[string]struct{}, 4)
	}
	tr.seenBodyPrincipals[routeKey][p] = struct{}{}
	tr.mu.Unlock()
}

func (tr *oneLoginCITracker) hasSeenBodyLoginPrincipal(routeKey, principal string) bool {
	if tr == nil || routeKey == "" || principal == "" {
		return false
	}
	p := strings.ToLower(strings.TrimSpace(principal))
	if p == "" {
		return false
	}
	tr.mu.RLock()
	m := tr.seenBodyPrincipals[routeKey]
	_, ok := m[p]
	tr.mu.RUnlock()
	return ok
}

func loginBodyRouteKey(input *req) string {
	if input == nil || input.url == nil {
		return ""
	}
	return input.method + "|" + oneLoginHostKey(liveHost(input)) + "|" + normalizeExactPath(input.url.Path)
}

func extractLoginBodyPrincipal(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	if looksLikeFormEncoded(string(raw)) {
		if f, err := url.ParseQuery(string(raw)); err == nil && len(f) > 0 {
			for _, k := range []string{"username", "user", "email", "client_id", "role_id"} {
				if v := strings.TrimSpace(f.Get(k)); v != "" {
					return strings.ToLower(k + "=" + v)
				}
			}
		}
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err == nil && len(obj) > 0 {
		for _, k := range []string{"username", "user", "email", "client_id", "clientId", "role_id", "roleId"} {
			if rawV, ok := obj[k]; ok {
				if s, ok := rawV.(string); ok && strings.TrimSpace(s) != "" {
					return strings.ToLower(k + "=" + strings.TrimSpace(s))
				}
			}
		}
	}
	return ""
}

func isOutsideLoginBodyRoute(input *req) bool {
	if input == nil {
		return false
	}
	if input.url != nil {
		p := strings.ToLower(normalizeExactPath(input.url.Path))
		if p == "/token" || strings.HasSuffix(p, "/token") ||
			strings.Contains(p, "/oauth/token") ||
			strings.Contains(p, "/oauth2/token") ||
			strings.HasSuffix(p, "/login") ||
			strings.HasSuffix(p, "/signin") ||
			strings.HasSuffix(p, "/sign-in") ||
			strings.HasSuffix(p, "/authenticate") {
			return true
		}
	}
	if len(input.body) > 0 && bodyHasLoginOrSTSContext(input.body) {
		return true
	}
	return false
}

func isOutsideCISignInBodyField(diffPath string) bool {
	if strings.HasPrefix(strings.ToLower(diffPath), "header.") {
		return true
	}
	leaf := strings.ToLower(strings.TrimPrefix(diffPath, "body."))
	if dot := strings.LastIndexByte(leaf, '.'); dot >= 0 {
		leaf = leaf[dot+1:]
	}
	switch leaf {
	case "username", "user", "email", "login",
		"password", "passwd", "pass",
		"client_id", "clientid", "client_secret", "clientsecret",
		"role_id", "roleid", "secret_id", "secretid",
		"scope", "audience", "grant_type",
		"nonce", "state", "code", "code_verifier",
		"refresh_token", "access_token":
		return true
	}
	return false
}

func countDistinctLoginRecordingsAtRoute(pool []*models.Mock, input *req) int {
	if len(pool) == 0 || input == nil || input.url == nil {
		return 0
	}
	livePath := normalizeExactPath(input.url.Path)
	seen := make(map[string]struct{}, 4)
	for _, m := range pool {
		if m == nil || m.Spec.HTTPReq == nil || string(m.Spec.HTTPReq.Method) != input.method {
			continue
		}
		mp, ok := recordedURLPath(m.Spec.HTTPReq.URL)
		if !ok || normalizeExactPath(mp) != livePath {
			continue
		}
		recBody := recordedBody(m.Spec.HTTPReq)
		if p := extractLoginBodyPrincipal(recBody); p != "" {
			seen[p] = struct{}{}
		} else {
			seen[string(recBody)] = struct{}{}
		}
		if len(seen) > 1 {
			return len(seen)
		}
	}
	return len(seen)
}

func hasSeenRecordedBodyPrincipalLive(mockDb integrations.MockMemDb, input *req, m *models.Mock) bool {
	if mockDb == nil || input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	recP := extractLoginBodyPrincipal(recordedBody(m.Spec.HTTPReq))
	if recP == "" {
		return false
	}
	liveP := extractLoginBodyPrincipal(input.body)
	if liveP != "" && liveP == recP {
		return false
	}
	if v, ok := integrations.Keep(mockDb, oneLoginCISlot{}, func() any { return &oneLoginCITracker{} }); ok {
		if tr, ok := v.(*oneLoginCITracker); ok && tr != nil {
			return tr.hasSeenBodyLoginPrincipal(loginBodyRouteKey(input), recP)
		}
	}
	return false
}

func (h *HTTP) outsideCISignInFallbackAllowed(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	live destination,
	m *models.Mock,
	n strictNoise,
	pool []*models.Mock,
) (string, bool) {
	return h.outsideCISignInFallbackAllowedWithCount(ctx, mockDb, input, live, m, n, countDistinctLoginRecordingsAtRoute(pool, input))
}

func (h *HTTP) outsideCISignInFallbackAllowedWithCount(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	live destination,
	m *models.Mock,
	n strictNoise,
	distinctLoginCount int,
) (string, bool) {
	if input == nil || m == nil || m.Spec.HTTPReq == nil || !isOutsideLoginBodyRoute(input) {
		return "", false
	}
	if distinctLoginCount > 1 {
		return "", false
	}
	if hasSeenRecordedBodyPrincipalLive(mockDb, input, m) {
		return "", false
	}
	diffs := strictDiff(ctx, input, live, m, n)
	if len(diffs) == 0 {
		return "", false
	}
	firstField := ""
	for _, d := range diffs {
		if !isOutsideCISignInBodyField(d.diff.Path) {
			return "", false
		}
		if firstField == "" && strings.HasPrefix(d.diff.Path, "body.") {
			firstField = d.diff.Path
		}
	}
	if firstField == "" {
		firstField = diffs[0].diff.Path
	}
	return firstField, true
}

// oneLoginCICrossServeKey reports whether serving picked to input is an
// unseen-login cross-serve under the "one login in CI" rule: picked belongs to
// the open test, carries a non-tenant login header whose recorded login Y
// differs from live login X, and Y has NOT yet been seen live in this replay.
// When true, the caller serves picked on X's own ledger without consuming
// picked from mockDb so picked stays unused if Y arrives later.
func (h *HTTP) oneLoginCICrossServeKey(
	ctx context.Context,
	input *req,
	live destination,
	picked *models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
) (string, bool) {
	if provenswitch.On() || integrations.MockReplaySession(mockDb) || isDryMatch(ctx) {
		return "", false
	}
	if n.noiseEngine != nil && n.noiseEngine.DetectionEnabled() {
		return "", false
	}
	if outsideCall, ok := outsideTestPinned(ctx); ok && outsideCall {
		return "", false
	}
	if input == nil || picked == nil || picked.Spec.HTTPReq == nil || own == nil || !own(picked) || picked.TestModeInfo.Concurrent {
		return "", false
	}
	if isSameScopeTempSigV4Rotation(input, picked) {
		return "", false
	}
	liveH := buildLiveHeaderLower(input.header)
	if len(liveH) == 0 {
		return "", false
	}
	isNoise := func(lk string) bool {
		return n.header[lk] || len(n.headerPats[lk]) > 0
	}
	host := live.host
	if host == "" {
		host = liveHost(input)
	}
	hostKey := oneLoginHostKey(host)
	var idx *models.LoginWallIndex
	idxLoaded := false
	differsLogin := false
	for hk, rv := range picked.Spec.HTTPReq.Header {
		lk := strings.ToLower(hk)
		if !models.IsLoginWallHeader(lk) || isNoise(lk) {
			continue
		}
		lv, hasLive := liveH[lk]
		if !hasLive {
			continue
		}
		if isRecordedHeaderMasked(picked, rv) {
			continue
		}
		if lk == "cookie" {
			if !idxLoaded {
				idx = integrations.LoginWallIndexFor(mockDb, models.HTTP, []*models.Mock{picked})
				idxLoaded = true
			}
			if idx != nil && idx.SameCookieLogin(host, lv, rv) {
				continue
			}
		}
		rk, okR := oneLoginIdentityKey(hostKey, lk, rv, true)
		lkKey, okL := oneLoginIdentityKey(hostKey, lk, lv, false)
		if okR && okL && rk != lkKey {
			differsLogin = true
			break
		}
	}
	if !differsLogin {
		return "", false
	}
	tr := h.oneLoginCITrackerFor(mockDb)
	if tr == nil {
		return "", false
	}
	if tr.hasSeenRecordedLoginLive(host, liveH, picked, idx, isNoise) {
		return "", false
	}
	liveKey := liveLoginLedgerKey(host, liveH, isNoise)
	if liveKey == "" {
		return "", false
	}
	return liveKey, true
}

func emitOneLoginCINoticeOnce(logger *zap.Logger, pairs *models.HeaderPreferencePairs, input *req, served *models.Mock, n strictNoise) {
	if logger == nil || pairs == nil || input == nil || served == nil || served.Spec.HTTPReq == nil {
		return
	}
	if cls, recLbl, liveLbl := classifyLoginForMock(input, served, n); cls == loginOtherKnown {
		emitCrossLoginNoticeOnce(logger, pairs, input, served, recLbl, liveLbl)
		return
	}
	// Never log raw token values; report only route + differing login header names.
	liveH := buildLiveHeaderLower(input.header)
	var hdrNames []string
	for hk := range served.Spec.HTTPReq.Header {
		lk := strings.ToLower(hk)
		if !models.IsLoginWallHeader(lk) || n.header[lk] || len(n.headerPats[lk]) > 0 {
			continue
		}
		if _, ok := liveH[lk]; ok {
			hdrNames = append(hdrNames, lk)
		}
	}
	sort.Strings(hdrNames)
	route := noticeRouteKey(input, served)
	key := "one_login_ci:" + route + ":" + strings.Join(hdrNames, ",")
	if pairs.EmitNoticeOnce(key) {
		logger.Info("http: serving open test's own recording under another login (recorded login not yet seen live in this replay; recording kept unused for its own login; values omitted)",
			zap.String("route", route),
			zap.Strings("headers", hdrNames))
	}
}

// mockQueryParamMarkedNoise reports whether mockReqNoise (m.Spec.ReqBodyNoise)
// explicitly marks query parameter key (url.query.<key> or url.query).
func mockQueryParamMarkedNoise(mockReqNoise map[string][]string, key string) bool {
	if len(mockReqNoise) == 0 || key == "" {
		return false
	}
	if _, ok := mockReqNoise["url.query."+key]; ok {
		return true
	}
	if _, ok := mockReqNoise["url.query"]; ok {
		return true
	}
	return false
}

// rawQueryDiffCount counts how many query parameters differ in raw (unmasked)
// value between live input and recorded mock m (marked ones included).
func rawQueryDiffCount(input *req, m *models.Mock) int {
	if input == nil || input.url == nil || m == nil || m.Spec.HTTPReq == nil {
		return 0
	}
	liveQ := input.url.Query()
	_, recQ := recordedStrictURL(m)
	diffs := 0
	seen := make(map[string]struct{}, len(liveQ)+len(recQ))
	for k := range liveQ {
		if strings.HasPrefix(strings.ToLower(k), "keploy") {
			continue
		}
		seen[k] = struct{}{}
	}
	for k := range recQ {
		if strings.HasPrefix(strings.ToLower(k), "keploy") {
			continue
		}
		seen[k] = struct{}{}
	}
	for k := range seen {
		lv := liveQ[k]
		rv := recQ[k]
		if !sameMembers(rv, lv) {
			diffs++
		}
	}
	return diffs
}

// preferFewestRawQueryDiffsAndOverlap ranks candidates sharing the same top
// ownership/host/login tier by fewest raw (unmasked) differing query values
// first (marked values included), breaking ties by highest query/body text
// word overlap.
func preferFewestRawQueryDiffsAndOverlap(input *req, fits []*models.Mock) []*models.Mock {
	if len(fits) <= 1 || input == nil || input.url == nil || input.url.RawQuery == "" {
		return fits
	}
	minDiffs := -1
	diffCounts := make([]int, len(fits))
	for i, m := range fits {
		d := rawQueryDiffCount(input, m)
		diffCounts[i] = d
		if minDiffs < 0 || d < minDiffs {
			minDiffs = d
		}
	}
	best := make([]*models.Mock, 0, len(fits))
	for i, m := range fits {
		if diffCounts[i] == minDiffs {
			best = append(best, m)
		}
	}
	if len(best) <= 1 {
		return best
	}
	return preferHigherTextOverlapMocks(input, best)
}

func anyMockHasQueryReqBodyNoise(mocks []*models.Mock) bool {
	for _, m := range mocks {
		if m == nil || len(m.Spec.ReqBodyNoise) == 0 {
			continue
		}
		for k := range m.Spec.ReqBodyNoise {
			if k == "url.query" || strings.HasPrefix(k, "url.query.") {
				return true
			}
		}
	}
	return false
}

// pickOutsideReadNoStale selects an outside-of-test READ candidate for an
// equal request without ever stepping backward to an older recording (used or
// unused leftover from an earlier test):
//  1. Never pick a recording older than the newest recording already given for
//     this call (by recordedBefore).
//  2. Prefer the earliest unused recording strictly newer than that newest
//     already-given recording.
//  3. If none exists, repeat the newest already-given recording.
//
// The returned commit marks the picked recording as served by the outside
// second look once the caller actually claims/serves it.
func (h *HTTP) pickOutsideReadNoStale(mockDb integrations.MockMemDb, pool []*models.Mock, outsidePool *outsidePoolEntry) (*models.Mock, func()) {
	if len(pool) == 0 {
		return nil, nil
	}
	tr := h.oneLoginCITrackerFor(mockDb)
	makeCommit := func(m *models.Mock) func() {
		if m == nil || tr == nil {
			return nil
		}
		name := m.Name
		return func() {
			tr.markRuleAServed(name)
		}
	}
	if len(pool) == 1 {
		return pool[0], makeCommit(pool[0])
	}
	servedTracker := servedInReplayFor(mockDb)
	isGiven := func(m *models.Mock) bool {
		if m == nil || m.Name == "" {
			return false
		}
		if tr != nil && tr.wasRuleAServed(m.Name) {
			return true
		}
		if integrations.OutsideUsedBetween(mockDb, m.Name) {
			return true
		}
		if servedTracker != nil && servedTracker.wasServedInReplay(m.Name) {
			return true
		}
		if outsidePool != nil && outsidePool.wasKeptServed(m.Name) {
			return true
		}
		return false
	}
	var newestGiven *models.Mock
	for _, m := range pool {
		if m == nil || !isGiven(m) {
			continue
		}
		if newestGiven == nil || recordedBefore(newestGiven, m) {
			newestGiven = m
		}
	}
	var picked *models.Mock
	if newestGiven == nil {
		for _, m := range pool {
			if m == nil {
				continue
			}
			if picked == nil || recordedBefore(m, picked) {
				picked = m
			}
		}
	} else {
		for _, m := range pool {
			if m == nil || isGiven(m) {
				continue
			}
			if !recordedBefore(newestGiven, m) {
				continue
			}
			if picked == nil || recordedBefore(m, picked) {
				picked = m
			}
		}
		if picked == nil {
			picked = newestGiven
		}
	}
	return picked, makeCommit(picked)
}

// ruleAPickWithNonConsumingMark selects among equally-good outside second look
// read candidates using pickOutsideReadNoStale and commits the non-consuming
// mark immediately (startup polling advances 1, 2, 3, 3, 3; gap polls never
// step backward to an older leftover recording).
func (h *HTTP) ruleAPickWithNonConsumingMark(mockDb integrations.MockMemDb, pool []*models.Mock) *models.Mock {
	filtered := pool
	for _, m := range pool {
		if m != nil && models.IsMessageDelivery(m) {
			filtered = make([]*models.Mock, 0, len(pool))
			for _, cand := range pool {
				if cand != nil && !models.IsMessageDelivery(cand) {
					filtered = append(filtered, cand)
				}
			}
			break
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	picked, commit := h.pickOutsideReadNoStale(mockDb, filtered, nil)
	if commit != nil {
		commit()
	}
	return picked
}

// filterSameLoginNonOwnFits returns non-own candidates from allFits whose
// login wall headers match the live call's own login (used when the open
// test's own recording carried a different login that has already been seen
// live in this replay, so a background call still gets its own recording).
func (h *HTTP) filterSameLoginNonOwnFits(
	ctx context.Context,
	input *req,
	live destination,
	allFits []*models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
) []*models.Mock {
	if own == nil || len(allFits) == 0 || input == nil {
		return nil
	}
	liveH := buildLiveHeaderLower(input.header)
	if len(liveH) == 0 {
		return nil
	}
	isNoise := func(lk string) bool {
		return n.header[lk] || len(n.headerPats[lk]) > 0
	}
	host := live.host
	if host == "" {
		host = liveHost(input)
	}
	hostKey := oneLoginHostKey(host)
	idx := integrations.LoginWallIndexFor(mockDb, models.HTTP, allFits)
	var out []*models.Mock
	for _, m := range allFits {
		if m == nil || m.Spec.HTTPReq == nil || own(m) {
			continue
		}
		hasLogin := false
		sameAll := true
		for hk, rv := range m.Spec.HTTPReq.Header {
			lk := strings.ToLower(hk)
			if !models.IsLoginWallHeader(lk) || isNoise(lk) {
				continue
			}
			hasLogin = true
			lv, okL := liveH[lk]
			if !okL {
				sameAll = false
				break
			}
			if lk == "cookie" && idx != nil && idx.SameCookieLogin(host, lv, rv) {
				continue
			}
			rk, okR := oneLoginIdentityKey(hostKey, lk, rv, true)
			lkKey, okLk := oneLoginIdentityKey(hostKey, lk, lv, false)
			if !okR || !okLk || rk != lkKey {
				sameAll = false
				break
			}
		}
		if hasLogin && sameAll {
			out = append(out, m)
		}
	}
	return out
}

// isHTTPOutsideSafeExactMock reports whether exactMock (found via exact-in-set
// lookup for an outside-of-test call) can be served safely without stealing an
// unstarted future test's recording. Recordings belonging to no test, already
// used/served in this replay, or owned by a test that has already begun are
// safe to serve non-consumingly.
func isHTTPOutsideSafeExactMock(mockDb integrations.MockMemDb, exactMock *models.Mock) bool {
	if exactMock == nil || mockDb == nil {
		return false
	}
	if br, ok := mockDb.(integrations.BegunOwnerReader); ok && exactMock.Name != "" && br.StagedOwnerBegun(exactMock.Name) {
		return true
	}
	windows, _ := mockDb.(integrations.TestWindows)
	pools, _ := mockDb.(integrations.PoolMembership)
	owner, _ := mockDb.(integrations.TestOwnership)
	servedTracker := servedInReplayFor(mockDb)
	return outsideMockBelongsToNoTest(exactMock, owner, pools, windows) ||
		integrations.OutsideUsedBetween(mockDb, exactMock.Name) ||
		(servedTracker != nil && servedTracker.wasServedInReplay(exactMock.Name))
}

// unused helpers guard
var _ = nethttp.MethodGet
