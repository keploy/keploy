package http

import (
	"context"
	"net/http"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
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
//   - Strict login/tenant/host isolation: same destination host and literal
//     equality on every credential/session/tenant header (even if marked as
//     noise or masked) are required so two users or hosts never cross-serve.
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
		if !coldCacheCandidateAllowed(m) {
			return true
		}
		if !sameDestination(liveDest, recordedDestination(m)) {
			return true
		}
		if !coldCacheCredentialHeadersEqual(m.Spec.HTTPReq.Header, input.header) {
			return true
		}
		if !strictFitsMock(ctx, input, liveDest, m, n) {
			return true
		}
		winner = m.ShallowCopy()
		winnerCand = c
		return false
	})

	if loadFailed || winner == nil {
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
	return !hasVariables(m) && !models.IsMessageDelivery(m) && !isOpenAtStop(m) && !isExpectContinueRefused(m) && !mockMadeWithPIIMasking(m) && len(m.Noise) == 0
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

// coldCacheCredentialHeadersEqual requires exact byte equality on every
// credential, session, and tenant identity header present on either side so a
// cold-cache READ never serves one user's or tenant's recording to another,
// even when those headers are marked as noise or redacted.
func coldCacheCredentialHeadersEqual(rec map[string]string, live http.Header) bool {
	recNorm := make(map[string]string)
	for k, v := range rec {
		if isColdCacheIdentityHeader(k) {
			recNorm[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	liveNorm := make(map[string]string)
	for k, vals := range live {
		if isColdCacheIdentityHeader(k) {
			liveNorm[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(strings.Join(vals, ","))
		}
	}
	if len(recNorm) != len(liveNorm) {
		return false
	}
	for k, rv := range recNorm {
		if lv, ok := liveNorm[k]; !ok || lv != rv {
			return false
		}
	}
	return true
}
