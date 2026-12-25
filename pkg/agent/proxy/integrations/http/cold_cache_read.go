package http

import (
	"context"
	"net/http"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/authid"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/sigv4"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// tryColdCacheRead answers an unmocked HTTP GET or HEAD inside an open test
// from an equal recording in another test, between-test window, or start-up
// without consuming that recording.
//
// Invariants:
//   - READ-only: strictly HTTP GET and HEAD; writes never consult the pool.
//   - Non-consuming & ephemeral: candidates are decoded lazily via c.Load(),
//     never retained, never mutated, and never passed to claim/delete/update;
//     any c.Load() error stops immediately without falling through.
//   - Strict login/tenant/host isolation: same destination host and matching
//     stable caller identity (byte equality or authid.Identity) on every
//     unmasked credential/session/tenant header so distinct users or hosts
//     never cross-serve; secret-masked login headers match when request
//     path/query/body stay unredacted and no unmasked other-user login
//     conflicts (masked/Unknown logins never count as a second user).
//   - Never masks an exhausted stateful walk, variable mismatch, or moved round.
func (h *HTTP) tryColdCacheRead(
	ctx context.Context,
	input *req,
	request *http.Request,
	db integrations.MockMemDb,
	headerNoise map[string][]string,
	bodyNoise map[string][]string,
	urlNoise []string,
	diag *matchDiag,
	lmiss *learnMiss,
	restaged func() bool,
) (*models.Mock, bool) {
	if input == nil || input.url == nil || db == nil || ctx.Err() != nil {
		return nil, false
	}
	method := strings.ToUpper(strings.TrimSpace(input.method))
	if method != http.MethodGet && method != http.MethodHead {
		return nil, false
	}
	if diag != nil && (diag.answered != nil || diag.variable != nil) {
		return nil, false
	}
	if !coldCacheMissAllowsLookup(lmiss) {
		return nil, false
	}
	n := h.newStrictNoiseFor(ctx, input, headerNoise, bodyNoise, urlNoise).withSources(db)
	target := strings.Join(input.header.Values(amzTargetHeader), ",")
	keys := RequestKeysOf(method, input.url.Path, target, n.loose())
	set, ok := integrations.ColdCacheReadPool(db, models.HTTP, keys)
	if !ok || len(set.Candidates) == 0 {
		return nil, false
	}
	liveDest := liveDestination(ctx, input)
	var winner *models.Mock
	var winnerCand integrations.ColdCacheCandidate
	var maskedWinner *models.Mock
	var maskedWinnerCand integrations.ColdCacheCandidate
	unmaskedOtherLogin := false
	loadFailed := false

	set.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
		if ctx.Err() != nil {
			loadFailed = true
			return false
		}
		m, err := c.Load()
		if err != nil {
			loadFailed = true
			return false
		}
		if m == nil || m.Spec.HTTPReq == nil || m.Spec.HTTPResp == nil {
			return true
		}
		if !sameDestination(liveDest, recordedDestination(m)) {
			return true
		}
		if coldCacheCandidateAllowed(m) {
			if coldCacheCredentialHeadersEqual(m.Spec.HTTPReq.Header, input.header) {
				if strictFitsMock(ctx, input, liveDest, m, n) {
					winner = m.ShallowCopy()
					winnerCand = c
					return false
				}
				return true
			}
			if strictFitsMock(ctx, input, liveDest, m, n) && coldCacheHasKnownOtherLogin(m.Spec.HTTPReq.Header, input.header) {
				unmaskedOtherLogin = true
			}
			return true
		}
		if maskedWinner == nil && coldCacheMaskedLoginCandidateAllowed(m, n) &&
			coldCacheCredentialHeadersMaskedMatch(m, m.Spec.HTTPReq.Header, input.header, n) &&
			strictFitsMock(ctx, input, liveDest, m, n) {
			maskedWinner = m.ShallowCopy()
			maskedWinnerCand = c
		}
		return true
	})

	if loadFailed {
		return nil, false
	}
	if winner == nil && maskedWinner != nil && !unmaskedOtherLogin {
		winner = maskedWinner
		winnerCand = maskedWinnerCand
	}
	if winner == nil {
		return nil, false
	}
	if restaged != nil && restaged() {
		return nil, false
	}
	shape := method + " " + input.url.Path
	if request != nil {
		if s := shapeSummary(request); s != "" {
			shape = s
		}
	}
	first := integrations.RecordColdCacheRead(db, models.HTTP, shape, winnerCand.OwnerTest, winnerCand.Name)
	if first && h.Logger != nil {
		h.Logger.Info("http: cold-cache READ "+integrations.FormatColdCacheReadMessage(winnerCand.OwnerTest),
			zap.String("call", shape),
			zap.String("mock", winnerCand.Name),
			zap.String("ownerTest", winnerCand.OwnerTest))
	}
	return winner, true
}

func coldCacheMissAllowsLookup(lmiss *learnMiss) bool {
	if lmiss == nil {
		return true
	}
	return !lmiss.moved && lmiss.answered == nil && lmiss.closest == nil && lmiss.res.Reason == models.MissUnmockedCall
}

func coldCacheCandidateAllowed(m *models.Mock) bool {
	if m == nil {
		return false
	}
	if hasVariables(m) || models.IsMessageDelivery(m) || isOpenAtStop(m) || isExpectContinueRefused(m) || mockMadeWithPIIMasking(m) || len(m.Noise) > 0 {
		return false
	}
	if m.Spec.HTTPReq != nil {
		for hk, hv := range m.Spec.HTTPReq.Header {
			if isColdCacheIdentityHeader(hk) && (strings.Contains(hv, "[REDACTED]") || authid.IsMasked(hv)) {
				return false
			}
		}
	}
	return true
}

// coldCacheMaskedLoginCandidateAllowed reports whether m is eligible for a
// cold-cache read when secret masking masked a login/credential header (for
// example Authorization: Bearer [REDACTED] or an obfuscated secret pattern in
// m.Noise) while leaving the request URL path, query, and body unredacted.
func coldCacheMaskedLoginCandidateAllowed(m *models.Mock, n strictNoise) bool {
	if m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	if hasVariables(m) || models.IsMessageDelivery(m) || isOpenAtStop(m) || isExpectContinueRefused(m) {
		return false
	}
	r := m.Spec.HTTPReq
	if strings.Contains(r.URL, "[REDACTED]") || strings.Contains(r.Body, "[REDACTED]") {
		return false
	}
	k := newStrictKnown(m, n, nil)
	if len(m.Noise) > 0 && (pathHasRedactedSegment(m) || (k.values != nil && (k.values.IsNoisyWithin(r.URL) || k.values.IsNoisyWithin(r.Body)))) {
		return false
	}
	for hk, hv := range r.Header {
		if isColdCacheIdentityHeader(hk) && (strings.Contains(hv, "[REDACTED]") || authid.IsMasked(hv) || k.redacted(hv) || (k.values != nil && k.values.IsNoisyWithin(hv))) {
			return true
		}
	}
	return false
}

// coldCacheCredentialHeadersMaskedMatch checks that all identity headers match
// literally except those whose recorded value was masked by secret masking,
// which match any non-empty live value for the same header.
func coldCacheCredentialHeadersMaskedMatch(m *models.Mock, rec map[string]string, live http.Header, n strictNoise) bool {
	k := newStrictKnown(m, n, nil)
	recNorm := make(map[string]string)
	for hk, v := range rec {
		if isColdCacheIdentityHeader(hk) {
			recNorm[strings.ToLower(strings.TrimSpace(hk))] = strings.TrimSpace(v)
		}
	}
	liveNorm := make(map[string]string)
	for hk, vals := range live {
		if isColdCacheIdentityHeader(hk) {
			liveNorm[strings.ToLower(strings.TrimSpace(hk))] = strings.TrimSpace(strings.Join(vals, ","))
		}
	}
	if len(recNorm) != len(liveNorm) {
		return false
	}
	anyMasked := false
	for hk, rv := range recNorm {
		lv, ok := liveNorm[hk]
		if !ok {
			return false
		}
		if rv == lv {
			continue
		}
		if strings.Contains(rv, "[REDACTED]") || authid.IsMasked(rv) || k.redacted(rv) || (k.values != nil && k.values.IsNoisyWithin(rv)) {
			if lv == "" {
				return false
			}
			anyMasked = true
			continue
		}
		return false
	}
	return anyMasked
}

func isColdCacheIdentityHeader(name string) bool {
	if dynamicval.IsCredentialHeader(name) || models.IsRequestLoginHeader(name) {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "cookie", "x-session-id", "x-session-token", "x-user-id", "x-user",
		"x-forwarded-user", "x-remote-user", "x-tenant-id", "x-tenant",
		"x-account-id", "x-org-id":
		return true
	}
	return false
}

// coldCacheCredentialHeadersEqual requires matching stable caller identity
// (byte equality first, then authid.Identity) on every credential, session,
// and tenant identity header present on either side so a cold-cache READ never
// serves one user's or tenant's recording to another, while still serving
// identical unmasked tokens and refreshed per-call signatures or JWTs of the
// same caller.
func coldCacheCredentialHeadersEqual(rec map[string]string, live http.Header) bool {
	recSigV4 := false
	for k, v := range rec {
		if strings.EqualFold(strings.TrimSpace(k), "authorization") {
			if _, kind := authid.Identity(v); kind == authid.KindSigV4 {
				recSigV4 = true
				break
			}
		}
	}
	liveSigV4 := false
	for k, vals := range live {
		if strings.EqualFold(strings.TrimSpace(k), "authorization") {
			if _, kind := authid.Identity(strings.Join(vals, ",")); kind == authid.KindSigV4 {
				liveSigV4 = true
				break
			}
		}
	}
	recRaw := make(map[string]string)
	for k, v := range rec {
		lk := strings.ToLower(strings.TrimSpace(k))
		if !isColdCacheIdentityHeader(lk) {
			continue
		}
		if recSigV4 && lk == sigv4.SecurityTokenHeader {
			continue
		}
		recRaw[lk] = strings.TrimSpace(v)
	}
	liveRaw := make(map[string]string)
	for k, vals := range live {
		lk := strings.ToLower(strings.TrimSpace(k))
		if !isColdCacheIdentityHeader(lk) {
			continue
		}
		if liveSigV4 && lk == sigv4.SecurityTokenHeader {
			continue
		}
		liveRaw[lk] = strings.TrimSpace(strings.Join(vals, ","))
	}
	if len(recRaw) != len(liveRaw) {
		return false
	}
	for k, rv := range recRaw {
		lv, ok := liveRaw[k]
		if !ok {
			return false
		}
		if rv == lv {
			if authid.IsMasked(rv) {
				return false
			}
			continue
		}
		rid, rkind := authid.Identity(rv)
		lid, lkind := authid.Identity(lv)
		if rkind == authid.KindUnknown || lkind == authid.KindUnknown || rkind != lkind || rid != lid {
			return false
		}
	}
	return true
}

// coldCacheHasKnownOtherLogin reports whether rec carries a concrete
// non-Unknown login that differs from live (so an unreadable KindUnknown
// header is never counted as a conflicting second user).
func coldCacheHasKnownOtherLogin(rec map[string]string, live http.Header) bool {
	recRaw := make(map[string]string)
	for k, v := range rec {
		lk := strings.ToLower(strings.TrimSpace(k))
		if isColdCacheIdentityHeader(lk) {
			recRaw[lk] = strings.TrimSpace(v)
		}
	}
	liveRaw := make(map[string]string)
	for k, vals := range live {
		lk := strings.ToLower(strings.TrimSpace(k))
		if isColdCacheIdentityHeader(lk) {
			liveRaw[lk] = strings.TrimSpace(strings.Join(vals, ","))
		}
	}
	for k, rv := range recRaw {
		lv, ok := liveRaw[k]
		if !ok {
			if _, rk := authid.Identity(rv); rk != authid.KindUnknown {
				return true
			}
			continue
		}
		if rv == lv {
			continue
		}
		rid, rk := authid.Identity(rv)
		lid, lk := authid.Identity(lv)
		if rk != authid.KindUnknown && lk != authid.KindUnknown && (rk != lk || rid != lid) {
			return true
		}
	}
	for k, lv := range liveRaw {
		if _, ok := recRaw[k]; !ok {
			if _, lk := authid.Identity(lv); lk != authid.KindUnknown {
				return true
			}
		}
	}
	return false
}

// hasExactReadElsewhereInSet reports whether a GET or HEAD request matches an
// exact recording anywhere in the recorded set (another test, outside a test,
// or an already-used staged recording). When true, the live value is a known
// recorded value rather than an app-minted one, so no look-alike stage may
// answer it with a different recording; the caller either serves that exact
// recording via cold-cache read (when allowed) or refuses it.
func hasExactReadElsewhereInSet(ctx context.Context, input *req, live destination, mockDb integrations.MockMemDb, n strictNoise) bool {
	if input == nil || input.url == nil || mockDb == nil || ctx.Err() != nil {
		return false
	}
	if input.method != http.MethodGet && input.method != http.MethodHead {
		return false
	}
	bindingStore, testStamp, _ := dynamicValBindingsFor(mockDb)
	matchesExact := func(m *models.Mock) bool {
		if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
			return false
		}
		if string(m.Spec.HTTPReq.Method) != input.method || hasVariables(m) || isOpenAtStop(m) || isExpectContinueRefused(m) {
			return false
		}
		if bindingStore.wasLookalikeClaim(testStamp, m.Name) {
			return false
		}
		if mockMayHaveMaskedURL(m) {
			return false
		}
		return sameDestination(live, recordedDestination(m)) && strictFitsMock(ctx, input, live, m, n)
	}
	target := strings.Join(input.header.Values(amzTargetHeader), ",")
	keys := RequestKeysOf(input.method, input.url.Path, target, n.loose())
	if set, ok := integrations.ColdCacheReadPool(mockDb, models.HTTP, keys); ok && len(set.Candidates) > 0 {
		found := false
		set.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
			if ctx.Err() != nil {
				return false
			}
			m, err := c.Load()
			if err != nil {
				return true
			}
			if matchesExact(m) {
				found = true
				return false
			}
			return true
		})
		if found {
			return true
		}
	}
	cands, ok := stagedCandidatesForExactRead(mockDb, input.method, input.url.Path, n.url)
	if !ok {
		cands = stagedOf(mockDb)
	}
	for _, m := range cands {
		if ctx.Err() != nil {
			return false
		}
		if matchesExact(m) {
			return true
		}
	}
	return false
}
