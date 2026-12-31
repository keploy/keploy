package http

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/authid"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/sigv4"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/envrewrite"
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
	liveDest := liveDestination(ctx, input)
	if coldCacheOwnCallDiffersOnPerson(input, liveDest, db, diag) {
		return nil, false
	}
	n := h.newStrictNoiseFor(ctx, input, headerNoise, bodyNoise, urlNoise).withSources(db)
	target := strings.Join(input.header.Values(amzTargetHeader), ",")
	keys := RequestKeysOf(method, input.url.Path, target, n.loose())
	set, ok := integrations.ColdCacheReadPool(db, models.HTTP, keys)
	if !ok || len(set.Candidates) == 0 {
		return nil, false
	}
	var winner *models.Mock
	var winnerCand integrations.ColdCacheCandidate
	winnerRespChecked := 0
	winnerVaryingResp := false
	var maskedWinner *models.Mock
	var maskedWinnerCand integrations.ColdCacheCandidate
	maskedRespChecked := 0
	maskedVaryingResp := false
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
		if m == nil || m.Spec.HTTPReq == nil || (m.Spec.HTTPResp == nil && !m.HasSpilledResponse()) {
			return true
		}
		if !sameDestination(liveDest, recordedDestination(m)) {
			return true
		}
		if coldCacheCandidateAllowed(m) {
			if coldCacheCredentialHeadersEqual(m.Spec.HTTPReq.Header, input.header) {
				if strictFitsMock(ctx, input, liveDest, m, n) {
					if winner == nil {
						winner = m.ShallowCopy()
						winnerCand = c
						winnerRespChecked = 1
						return true
					}
					same, rErr := coldCacheSameHTTPResponse(winner, m)
					if rErr != nil {
						loadFailed = true
						return false
					}
					if !same {
						winnerVaryingResp = true
						return false
					}
					winnerRespChecked++
					return winnerRespChecked < maxColdCacheRespAgreementChecks
				}
				return true
			}
			if strictFitsMock(ctx, input, liveDest, m, n) && coldCacheHasKnownOtherLogin(m.Spec.HTTPReq.Header, input.header) {
				unmaskedOtherLogin = true
			}
			return true
		}
		if coldCacheMaskedLoginCandidateAllowed(m, n) &&
			coldCacheCredentialHeadersMaskedMatch(m, m.Spec.HTTPReq.Header, input.header, n) &&
			strictFitsMock(ctx, input, liveDest, m, n) {
			if maskedWinner == nil {
				maskedWinner = m.ShallowCopy()
				maskedWinnerCand = c
				maskedRespChecked = 1
			} else if !maskedVaryingResp && maskedRespChecked < maxColdCacheRespAgreementChecks {
				same, rErr := coldCacheSameHTTPResponse(maskedWinner, m)
				if rErr != nil {
					loadFailed = true
					return false
				}
				if !same {
					maskedVaryingResp = true
				}
				maskedRespChecked++
			}
		}
		return true
	})

	if loadFailed {
		return nil, false
	}
	if winner != nil {
		if winnerVaryingResp {
			return nil, false
		}
	} else if maskedWinner != nil && !unmaskedOtherLogin {
		if maskedVaryingResp {
			return nil, false
		}
		winner = maskedWinner
		winnerCand = maskedWinnerCand
	}
	if winner == nil {
		return nil, false
	}
	if !httpFinalMayServe(ctx, db, input, winner, nil) {
		return nil, false
	}
	if restaged != nil && restaged() {
		return nil, false
	}
	if winner.HasSpilledResponse() {
		loaded, err := withResponse(winner)
		if err != nil || loaded == nil || loaded.Spec.HTTPResp == nil {
			if err != nil && h.Logger != nil {
				h.Logger.Warn("http: failed to hydrate spilled cold-cache response",
					zap.String("mock", winner.Name),
					zap.Error(err))
			}
			return nil, false
		}
		winner = loaded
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

const maxColdCacheRespAgreementChecks = 16

func coldCacheSameHTTPResponse(a, b *models.Mock) (bool, error) {
	if a == nil || b == nil {
		return false, nil
	}
	ar := a.Spec.HTTPResp
	if a.HasSpilledResponse() {
		loaded, err := withResponse(a)
		if err != nil {
			return false, err
		}
		if loaded != nil {
			ar = loaded.Spec.HTTPResp
		}
	}
	br := b.Spec.HTTPResp
	if b.HasSpilledResponse() {
		loaded, err := withResponse(b)
		if err != nil {
			return false, err
		}
		if loaded != nil {
			br = loaded.Spec.HTTPResp
		}
	}
	if ar == nil || br == nil {
		return ar == br, nil
	}
	return ar.StatusCode == br.StatusCode && ar.EffectiveBody() == br.EffectiveBody(), nil
}

func coldCacheMissAllowsLookup(lmiss *learnMiss) bool {
	if lmiss == nil {
		return true
	}
	return !lmiss.moved && lmiss.answered == nil && lmiss.closest == nil && lmiss.res.Reason == models.MissUnmockedCall
}

// coldCacheOwnCallDiffersOnPerson reports whether the open test already holds
// an unused recording on the same route/destination that differs from the live
// read on a person/user identity (for example "alice/db" vs "bob/db",
// "user:alice" vs "user:bob", or a person-bearing query/path parameter). In
// that case, cold-cache read must refuse rather than serve another test's
// recording, while keeping same-person cold-cache misses (e.g. "alice/5" vs
// "alice/7") and non-person value reads eligible.
func coldCacheOwnCallDiffersOnPerson(input *req, liveDest destination, db integrations.MockMemDb, diag *matchDiag) bool {
	if input == nil || input.url == nil {
		return false
	}
	owner, hasOwner := db.(integrations.TestOwner)
	if diag != nil && diag.closest != nil && (!hasOwner || owner.OwnedByOpenTest(diag.closest)) {
		if coldCacheMockDiffersOnPerson(input, liveDest, diag.closest) {
			return true
		}
	}
	if hasOwner {
		if ptm, okP := db.(interface {
			GetPerTestMocksInWindow() ([]*models.Mock, error)
		}); okP {
			if perTest, err := ptm.GetPerTestMocksInWindow(); err == nil {
				for _, m := range perTest {
					if m == nil || m.Kind != models.HTTP || !owner.OwnedByOpenTest(m) {
						continue
					}
					if coldCacheMockDiffersOnPerson(input, liveDest, m) {
						return true
					}
				}
			}
		}
	}
	return false
}

func coldCacheMockDiffersOnPerson(input *req, liveDest destination, m *models.Mock) bool {
	if input == nil || input.url == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(string(m.Spec.HTTPReq.Method)), strings.TrimSpace(input.method)) {
		return false
	}
	if !sameDestination(liveDest, recordedDestination(m)) {
		return false
	}
	recPath, recQ := recordedStrictURL(m)
	livePath := normalizeExactPath(input.url.Path)
	if normalizeExactPath(recPath) == livePath {
		liveQ := input.url.Query()
		for k, rvs := range recQ {
			lvs := liveQ[k]
			if len(rvs) != 1 || len(lvs) != 1 || rvs[0] == lvs[0] {
				continue
			}
			if coldCacheQueryDiffIsPerson(k, rvs[0], lvs[0]) {
				return true
			}
		}
		return false
	}
	recSegs := strings.Split(strings.Trim(normalizeExactPath(recPath), "/"), "/")
	liveSegs := strings.Split(strings.Trim(livePath, "/"), "/")
	if len(recSegs) != len(liveSegs) || len(recSegs) < 2 {
		return false
	}
	diffIdx := -1
	for i := range recSegs {
		if recSegs[i] != liveSegs[i] {
			if diffIdx >= 0 {
				return false
			}
			diffIdx = i
		}
	}
	if diffIdx <= 0 {
		return false
	}
	return isColdCachePersonCollectionSegment(recSegs[diffIdx-1]) &&
		coldCacheValueDiffIsPerson(recSegs[diffIdx], liveSegs[diffIdx], false)
}

func coldCacheQueryDiffIsPerson(key, recVal, liveVal string) bool {
	_ = key
	return coldCacheValueDiffIsPerson(recVal, liveVal, false)
}

func coldCacheValueDiffIsPerson(recVal, liveVal string, allowBareName bool) bool {
	if recVal == "" || liveVal == "" || strings.EqualFold(recVal, liveVal) {
		return false
	}
	if allowBareName && isColdCacheAlphaPersonName(recVal) && isColdCacheAlphaPersonName(liveVal) {
		return true
	}
	// Colon-prefixed identity token: "user:alice" vs "user:bob".
	if rPre, rRest, okR := strings.Cut(recVal, ":"); okR {
		if lPre, lRest, okL := strings.Cut(liveVal, ":"); okL &&
			strings.EqualFold(rPre, lPre) &&
			rRest != "" && lRest != "" && !strings.EqualFold(rRest, lRest) &&
			isColdCachePersonPrefix(rPre) {
			return true
		}
	}
	// Slash-scoped owner/person prefix with identical resource tail:
	// "alice/db" vs "bob/db", "judy/cache" vs "mallory/cache" (while
	// "alice/5" vs "alice/7" and "alice/db" vs "alice/cache" keep identical
	// head and stay allowed).
	if rHead, rTail, okR := strings.Cut(recVal, "/"); okR {
		if lHead, lTail, okL := strings.Cut(liveVal, "/"); okL &&
			rTail != "" && rTail == lTail &&
			!strings.EqualFold(rHead, lHead) &&
			isColdCacheAlphaPersonName(rHead) && isColdCacheAlphaPersonName(lHead) {
			return true
		}
	}
	return false
}

func isColdCacheAlphaPersonName(s string) bool {
	if len(s) < 2 {
		return false
	}
	for _, r := range s {
		if !unicode.IsLetter(r) {
			return false
		}
	}
	return true
}

func isColdCachePersonPrefix(prefix string) bool {
	switch strings.ToLower(strings.TrimSpace(prefix)) {
	case "user", "usr", "acct", "account", "cust", "customer",
		"owner", "member", "person", "tenant", "org",
		"actor", "profile", "principal", "subject":
		return true
	default:
		return false
	}
}

func isColdCachePersonCollectionSegment(seg string) bool {
	switch strings.ToLower(strings.TrimSpace(seg)) {
	case "user", "users", "customer", "customers",
		"account", "accounts", "owner", "owners",
		"member", "members", "person", "persons", "people",
		"tenant", "tenants", "org", "orgs",
		"profile", "profiles", "actor", "actors":
		return true
	default:
		return false
	}
}

func coldCacheNoiseTouchesIdentityHeader(noise []string) bool {
	for _, raw := range noise {
		lk := strings.ToLower(strings.TrimSpace(raw))
		if strings.HasPrefix(lk, "header.") {
			if isColdCacheIdentityHeader(strings.TrimPrefix(lk, "header.")) {
				return true
			}
		}
	}
	return false
}

func coldCacheCandidateAllowed(m *models.Mock) bool {
	if m == nil {
		return false
	}
	if hasVariables(m) || models.IsMessageDelivery(m) || isOpenAtStop(m) || isExpectContinueRefused(m) || mockMadeWithPIIMasking(m) || httpMockHasRequestNoise(m) || coldCacheNoiseTouchesIdentityHeader(m.Noise) {
		return false
	}
	if m.Spec.HTTPReq != nil {
		var nc *util.NoiseChecker
		if len(m.Noise) > 0 {
			nc = util.NewNoiseChecker(m.Noise)
		}
		for hk, hv := range m.Spec.HTTPReq.Header {
			if isColdCacheIdentityHeader(hk) && (strings.Contains(hv, "[REDACTED]") || authid.IsMasked(hv) || (nc != nil && nc.IsNoisyWithin(hv))) {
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

type exactSetIndexSlot struct{ scopeRev uint64 }

const maxExactDiskPathCache = 1024

type exactSetSnapshot struct {
	gen                        uint64
	stageGen                   uint64
	coversDisk                 bool
	byFP                       map[[32]byte][]string
	byExactWithMarks           map[[32]byte][]string
	fallbackWithMarksByRoute   map[string][]string
	byOutsideExactContent      map[[32]byte][]string
	outsideExactFallbackRoutes map[string]struct{}
	byRoutePath                map[string]struct{}
	residentNames              map[string]struct{}
	rawFallbackPaths           map[string]struct{}
	diskChecked                map[string]bool
	diskByFP                   map[[32]byte][]string
	diskFallback               map[string]struct{}
	readErr                    error
	allRangeErr                error
}

type exactSetHolder struct {
	mu            sync.Mutex
	buildMu       sync.Mutex
	slotKey       exactSetIndexSlot
	snap          *exactSetSnapshot
	noiseSnaps    map[string]*exactSetSnapshot
	snapGen       uint64
	hooked        bool
	readErrLogged bool
	errGen        uint64
}

func (e *exactSetHolder) clearLocked() {
	e.snap = nil
	e.noiseSnaps = nil
	e.snapGen = 0
	e.readErrLogged = false
	e.errGen = 0
}

func (e *exactSetHolder) invalidateIfStale(base integrations.MockMemDb, onRestage bool) bool {
	curGen, ok := integrations.RecordedSetGenOf(base)
	curStageGen, hasStageGen := integrations.StagingGenerationOf(base, models.HTTP)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.snap == nil && len(e.noiseSnaps) == 0 {
		return true
	}
	if !ok || curGen == 0 || curGen != e.snapGen {
		e.clearLocked()
		e.hooked = false
		return true
	}
	partialStale := func(s *exactSetSnapshot) bool {
		if s.coversDisk {
			return false
		}
		if onRestage {
			return true
		}
		return s.stageGen != 0 && (!hasStageGen || curStageGen != s.stageGen)
	}
	if e.snap != nil && partialStale(e.snap) {
		e.snap = nil
	}
	for k, s := range e.noiseSnaps {
		if partialStale(s) {
			delete(e.noiseSnaps, k)
		}
	}
	if e.snap == nil && len(e.noiseSnaps) == 0 {
		e.clearLocked()
		e.hooked = false
		return true
	}
	return false
}

func (e *exactSetHolder) armWhenRestaged(base integrations.MockMemDb) {
	for {
		var state atomic.Int32 // 0=inArm, 1=doneArm, 2=firedInArm
		integrations.WhenRestaged(base, e.slotKey, func() {
			if !e.invalidateIfStale(base, true) {
				if state.CompareAndSwap(0, 2) {
					return
				}
				e.armWhenRestaged(base)
			}
		})
		if state.CompareAndSwap(0, 1) {
			e.invalidateIfStale(base, false)
			return
		}
		if e.invalidateIfStale(base, false) {
			return
		}
	}
}

func (e *exactSetHolder) lookupSnapLocked(recGen uint64, noiseKey string, curStageGen uint64, hasStageGen bool) *exactSetSnapshot {
	if e.snapGen != recGen {
		return nil
	}
	var snap *exactSetSnapshot
	if noiseKey == "" {
		snap = e.snap
	} else {
		snap = e.noiseSnaps[noiseKey]
	}
	if snap != nil && !snap.coversDisk && snap.stageGen != 0 && (!hasStageGen || curStageGen != snap.stageGen) {
		if noiseKey == "" {
			e.snap = nil
		} else {
			delete(e.noiseSnaps, noiseKey)
		}
		return nil
	}
	return snap
}

func (e *exactSetHolder) installSnapLocked(noiseKey string, built *exactSetSnapshot) {
	prevLogged := e.readErrLogged && e.errGen == built.gen
	if e.snapGen != built.gen {
		e.snap = nil
		e.noiseSnaps = nil
		e.snapGen = built.gen
	}
	if noiseKey == "" {
		e.snap = built
	} else {
		if e.noiseSnaps == nil {
			e.noiseSnaps = make(map[string]*exactSetSnapshot, 2)
		}
		if len(e.noiseSnaps) >= maxExactSetNoiseSnapshots {
			clear(e.noiseSnaps)
		}
		e.noiseSnaps[noiseKey] = built
	}
	e.readErrLogged = prevLogged
	if prevLogged {
		e.errGen = built.gen
	} else {
		e.errGen = 0
	}
}

func isExactLiteralRecording(m *models.Mock) bool {
	if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
		return false
	}
	if hasVariables(m) || isOpenAtStop(m) || isExpectContinueRefused(m) {
		return false
	}
	r := m.Spec.HTTPReq
	if mockMayHaveMaskedURL(m) || pathHasRedactedSegment(m) ||
		strings.Contains(r.URL, "[REDACTED]") || strings.Contains(r.Body, "[REDACTED]") ||
		learnsURL(m) || httpMockHasRequestNoise(m) || len(m.Spec.ReqBodyNoise) > 0 {
		return false
	}
	return true
}

func normalizeExactPath(p string) string {
	if p == "" {
		return "/"
	}
	return p
}

func (h *HTTP) getOrBuildExactSetSnapshotForNoise(mockDb integrations.MockMemDb, n strictNoise, noiseKey string) (*exactSetHolder, *exactSetSnapshot, bool) {
	base, ok := cacheKeyBase(mockDb)
	if !ok {
		return nil, nil, false
	}
	// Read recGen from mockDb (NOT unwrapped base) so a moved heldScope sees
	// RestagedGeneration and never poisons base's cache with an empty/partial
	// scan under the next set's generation.
	recGen, hasRecGen := integrations.RecordedSetGenOf(mockDb)
	if !hasRecGen || recGen == 0 || !integrations.KeptGeneration(recGen) {
		return nil, nil, false
	}
	slot := exactSetIndexSlot{scopeRev: httpScopedKeepRev(mockDb)}
	rawHolder, kept := integrations.Keep(base, slot, func() any {
		return &exactSetHolder{slotKey: slot}
	})
	if !kept {
		return nil, nil, false
	}
	holder := rawHolder.(*exactSetHolder)

	curStageGen, hasStageGen := integrations.StagingGenerationOf(base, models.HTTP)
	holder.mu.Lock()
	if snap := holder.lookupSnapLocked(recGen, noiseKey, curStageGen, hasStageGen); snap != nil {
		needHook := !holder.hooked
		if needHook {
			holder.hooked = true
		}
		holder.mu.Unlock()
		if needHook {
			holder.armWhenRestaged(base)
		}
		return holder, snap, true
	}
	holder.mu.Unlock()

	// Singleflight per holder so concurrent first requests for a test set do
	// not duplicate full-set disk decoding.
	holder.buildMu.Lock()
	defer holder.buildMu.Unlock()

	curStageGen, hasStageGen = integrations.StagingGenerationOf(base, models.HTTP)
	holder.mu.Lock()
	if snap := holder.lookupSnapLocked(recGen, noiseKey, curStageGen, hasStageGen); snap != nil {
		needHook := !holder.hooked
		if needHook {
			holder.hooked = true
		}
		holder.mu.Unlock()
		if needHook {
			holder.armWhenRestaged(base)
		}
		return holder, snap, true
	}
	holder.mu.Unlock()

	if curGen, okCur := integrations.RecordedSetGenOf(mockDb); !okCur || curGen != recGen {
		return nil, nil, false
	}

	built := &exactSetSnapshot{
		gen:                   recGen,
		byFP:                  make(map[[32]byte][]string),
		byExactWithMarks:      make(map[[32]byte][]string),
		byOutsideExactContent: make(map[[32]byte][]string),
		residentNames:         make(map[string]struct{}),
	}
	litN := literalStrictNoiseForExact(n)
	seen := make(map[string]struct{})
	addMock := func(visitName string, m *models.Mock, trackResident bool) {
		if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
			return
		}
		nameMismatch := visitName != "" && visitName != m.Name
		if m.Name != "" && trackResident {
			built.residentNames[m.Name] = struct{}{}
		}
		if !nameMismatch && m.Name != "" {
			if _, dup := seen[m.Name]; dup {
				return
			}
			seen[m.Name] = struct{}{}
		}
		if rp, _ := recordedStrictURL(m); rp != "" {
			if built.byRoutePath == nil {
				built.byRoutePath = make(map[string]struct{})
			}
			built.byRoutePath[string(m.Spec.HTTPReq.Method)+"\x00"+normalizeExactPath(rp)] = struct{}{}
		}
		if m.Spec.HTTPResp != nil || m.HasSpilledResponse() {
			if rmPath, okP := recordedURLPath(m.Spec.HTTPReq.URL); okP {
				normRMPath := normalizeExactPath(rmPath)
				if m.Name == "" || nameMismatch {
					if built.outsideExactFallbackRoutes == nil {
						built.outsideExactFallbackRoutes = make(map[string]struct{})
					}
					built.outsideExactFallbackRoutes[string(m.Spec.HTTPReq.Method)+"\x00"+normRMPath] = struct{}{}
				} else {
					ck := outsideExactContentKeyFromMock(m, normRMPath)
					built.byOutsideExactContent[ck] = append(built.byOutsideExactContent[ck], m.Name)
				}
			}
		}
		if isExactLiteralIndexable(m) && m.Name != "" && !nameMismatch {
			if lfp, lRouteKey, lOK := recordedExactRequestFingerprintWithNoise(m, litN); lOK {
				built.byExactWithMarks[lfp] = append(built.byExactWithMarks[lfp], m.Name)
			} else if lRouteKey != "" {
				if built.fallbackWithMarksByRoute == nil {
					built.fallbackWithMarksByRoute = make(map[string][]string)
				}
				built.fallbackWithMarksByRoute[lRouteKey] = append(built.fallbackWithMarksByRoute[lRouteKey], m.Name)
			}
		}
		if !isExactLiteralRecording(m) {
			return
		}
		fp, routeKey, fpOK := recordedExactRequestFingerprintWithNoise(m, n)
		// Unnamed mocks (or mocks whose range visit name differs from m.Name)
		// cannot be verified by targeted name lookup; fall back for that route.
		if !fpOK || m.Name == "" || nameMismatch {
			if built.rawFallbackPaths == nil {
				built.rawFallbackPaths = make(map[string]struct{})
			}
			built.rawFallbackPaths[routeKey] = struct{}{}
			return
		}
		built.byFP[fp] = append(built.byFP[fp], m.Name)
	}

	// Prefer RangeRecordedSet(models.HTTP) first so non-HTTP protocols
	// (Postgres, MySQL, Redis, Mongo, Kafka, gRPC) are never decoded from disk
	// to build the HTTP exact index; fall back to RangeAllRecordedSet only when
	// the store has no per-kind ranger (e.g. legacy stores or test stubs).
	whole, rangeErr := integrations.RangeRecordedSet(mockDb, models.HTTP, func(name string, load func() (*models.Mock, error)) bool {
		m, err := load()
		if err != nil {
			built.readErr = err
			return false
		}
		addMock(name, m, false)
		return true
	})
	if rangeErr != nil && built.readErr == nil {
		built.readErr = rangeErr
	}
	if whole && built.readErr == nil {
		built.coversDisk = true
	} else if built.readErr == nil {
		wholeAll, allErr := integrations.RangeAllRecordedSet(mockDb, func(name string, load func() (*models.Mock, error)) bool {
			m, err := load()
			if err != nil {
				built.readErr = err
				return false
			}
			if m != nil && m.Kind == models.HTTP {
				addMock(name, m, false)
			}
			return true
		})
		if allErr != nil && built.readErr == nil {
			built.allRangeErr = allErr
		}
		if wholeAll && built.readErr == nil && built.allRangeErr == nil {
			built.coversDisk = true
		} else if built.readErr == nil {
			if sg, okSG := integrations.StagingGenerationOf(base, models.HTTP); okSG {
				built.stageGen = sg
			}
			for _, m := range stagedOf(mockDb) {
				addMock(m.Name, m, true)
			}
		}
	}

	reportErr := built.readErr
	if reportErr == nil {
		reportErr = built.allRangeErr
	}
	if reportErr != nil && h.Logger != nil {
		holder.mu.Lock()
		logNow := !holder.readErrLogged || holder.errGen != recGen
		if logNow {
			holder.readErrLogged = true
			holder.errGen = recGen
		}
		holder.mu.Unlock()
		if logNow {
			msg := "http: failed to read recorded set for exact-value index; failing closed"
			if built.readErr == nil && built.allRangeErr != nil {
				msg = "http: failed to read full recorded set for exact-value index; reads fail closed, writes fall back to staged recordings"
			}
			h.Logger.Warn(msg,
				zap.Int("indexedBeforeError", len(seen)),
				zap.Error(reportErr))
		}
	}

	if againGen, okGen := integrations.RecordedSetGenOf(mockDb); !okGen || againGen != recGen {
		return nil, nil, false
	}
	if !built.coversDisk && built.stageGen != 0 {
		if againSG, okSG := integrations.StagingGenerationOf(base, models.HTTP); !okSG || againSG != built.stageGen {
			return nil, nil, false
		}
	}

	holder.mu.Lock()
	if againGen, okGen := integrations.RecordedSetGenOf(mockDb); !okGen || againGen != recGen {
		holder.mu.Unlock()
		return nil, nil, false
	}
	curSG, hasSG := integrations.StagingGenerationOf(base, models.HTTP)
	if !built.coversDisk && built.stageGen != 0 && (!hasSG || curSG != built.stageGen) {
		holder.mu.Unlock()
		return nil, nil, false
	}
	if holder.snapGen < recGen || holder.lookupSnapLocked(recGen, noiseKey, curSG, hasSG) == nil {
		holder.installSnapLocked(noiseKey, built)
	}
	snap := holder.lookupSnapLocked(recGen, noiseKey, curSG, hasSG)
	if snap == nil || snap.gen != recGen {
		holder.mu.Unlock()
		return nil, nil, false
	}
	needHook := !holder.hooked
	if needHook {
		holder.hooked = true
	}
	holder.mu.Unlock()
	if needHook {
		holder.armWhenRestaged(base)
	}
	return holder, snap, true
}

// hasExactCallElsewhereInSet reports whether a live request (read or write)
// matches an exact literal recording anywhere in the recorded set (another
// test, outside a test, or an already-used staged recording). When true, the
// live value is a known recorded value rather than an app-minted one, so no
// look-alike stage may answer it with a different recording.
//
// Performance and slim-store invariants:
//   - Keyed by RecordedSetGen (not StagingGeneration), built once per test set
//     across resident trees and on-disk recordings (via RangeRecordedSet when
//     wired, with path-filtered StagedRecordingReader fallback for disk-only
//     key sources), retaining only 32-byte request fingerprints and mock names
//     (zero mock bodies retained).
//   - Dynamic misses without custom URL/body noise exit in O(1) after a single
//     map lookup with zero disk decodes and zero strictFitsMock calls, even on
//     dynamic-path routes where every call has a fresh path segment.
func (h *HTTP) hasRoutePathInRecordedSet(input *req, livePath string, mockDb integrations.MockMemDb, pool []*models.Mock) bool {
	if input == nil || livePath == "" {
		return false
	}
	normLive := normalizeExactPath(livePath)
	key := input.method + "\x00" + normLive
	if mockDb != nil {
		if httpExactPathCohortSmallOrZero(mockDb, input.method, livePath) {
			target := strings.Join(input.header.Values(amzTargetHeader), ",")
			reqKeys := RequestKeysOf(input.method, livePath, target, false)
			found := false
			loadFailed := false
			usedIdx, rErr := integrations.RangeRecordedSetByKeys(mockDb, models.HTTP, reqKeys, func(_ string, load func() (*models.Mock, error)) bool {
				m, loadErr := load()
				if loadErr != nil {
					loadFailed = true
					return false
				}
				if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
					return true
				}
				if string(m.Spec.HTTPReq.Method) != input.method {
					return true
				}
				if rp, _ := recordedStrictURL(m); normalizeExactPath(rp) == normLive {
					found = true
					return false
				}
				return true
			})
			if usedIdx && rErr == nil && !loadFailed {
				return found
			}
		}
		if _, snap, ok := h.getOrBuildExactSetSnapshotForNoise(mockDb, strictNoise{}, ""); ok && snap != nil {
			if _, exists := snap.byRoutePath[key]; exists {
				return true
			}
		}
	}
	for _, m := range pool {
		if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
			continue
		}
		if string(m.Spec.HTTPReq.Method) != input.method {
			continue
		}
		if rp, _ := recordedStrictURL(m); normalizeExactPath(rp) == normLive {
			return true
		}
	}
	return false
}

func (h *HTTP) hasExactCallElsewhereInSet(ctx context.Context, input *req, live destination, mockDb integrations.MockMemDb, n strictNoise) bool {
	return h.hasExactCallElsewhereInSetFiltered(ctx, input, live, mockDb, n, nil)
}

func (h *HTTP) hasEligibleExactCallElsewhereInSet(ctx context.Context, input *req, live destination, mockDb integrations.MockMemDb, n strictNoise, ownRef *models.Mock) bool {
	return h.hasExactCallElsewhereInSetFiltered(ctx, input, live, mockDb, n, ownRef)
}

func (h *HTTP) hasExactCallElsewhereInSetFiltered(ctx context.Context, input *req, live destination, mockDb integrations.MockMemDb, n strictNoise, skipUnstartedAfter *models.Mock) bool {
	if input == nil || input.url == nil || mockDb == nil || ctx.Err() != nil {
		return false
	}
	if isBucketNarrowed(ctx) {
		return false
	}
	matchesExact := func(m *models.Mock) bool {
		if !isExactLiteralRecording(m) {
			return false
		}
		if skipUnstartedAfter != nil && recordedBefore(skipUnstartedAfter, m) && !isExactLiteralMockEligible(mockDb, m) {
			return false
		}
		if string(m.Spec.HTTPReq.Method) != input.method {
			return false
		}
		return sameDestination(live, recordedDestination(m)) && strictFitsMock(ctx, input, live, m, n)
	}
	maskedLivePath := maskedExactPath(input.url.Path, n.url)
	routeKey := input.method + "\x00" + maskedLivePath
	target := strings.Join(input.header.Values(amzTargetHeader), ",")
	reqKeys := RequestKeysOf(input.method, input.url.Path, target, n.loose())

	// Fast O(1) plain-body absent check when DiskMocks ingest metadata inspected
	// 100% of the recorded set with no URL noise/redaction and complete body
	// hashes: avoids building the full-set exactSetSnapshot (decoding 12k+
	// recordings under buildMu) when no recording can strictly fit input under n.
	if !httpCompareBypassFastPaths.Load() {
		if ep, okEp := integrations.StagingEpochOf(mockDb); okEp {
			if httpPlainBodyProvablyAbsentInSet(ctx, mockDb, input, n) {
				if ep2, okEp2 := integrations.StagingEpochOf(mockDb); okEp2 && ep2 == ep {
					return false
				}
			}
		}
	}

	// Direct keyed lookup when exact path cohort is small/absent (<=64 mocks)
	// and envrewrite/loose URL noise are off: skips building the full-set
	// exactSetSnapshot over 30,000 recordings on the first inside-test miss.
	if !envrewrite.Active(ctx) && !n.loose() && httpExactPathCohortSmallOrZero(mockDb, input.method, input.url.Path) {
		found := false
		loadFailed := false
		usedIdx, rErr := integrations.RangeRecordedSetByKeys(mockDb, models.HTTP, reqKeys, func(_ string, load func() (*models.Mock, error)) bool {
			if ctx.Err() != nil {
				return false
			}
			m, loadErr := load()
			if loadErr != nil {
				loadFailed = true
				return false
			}
			if m != nil && m.Kind == models.HTTP && matchesExact(m) {
				found = true
				return false
			}
			return true
		})
		if ctx.Err() != nil {
			return false
		}
		if usedIdx {
			if rErr != nil || loadFailed {
				return true
			}
			return found
		}
	}

	// Fast O(1) path via the once-per-(set, noiseKey) fingerprint map (both
	// plain and custom URL/body noise). A value is known because it was
	// recorded, even if a look-alike call already claimed that recording
	// earlier in the test.
	var wantNames map[string]struct{}
	if !envrewrite.Active(ctx) {
		if noiseKey, noiseOK := strictNoiseFPKey(n); noiseOK {
			if fp, fpOK := input.cachedExactFingerprint(n); fpOK {
				if holder, snap, ok := h.getOrBuildExactSetSnapshotForNoise(mockDb, n, noiseKey); ok {
					isRead := input.method == http.MethodGet || input.method == http.MethodHead
					if snap.readErr != nil || (isRead && snap.allRangeErr != nil) {
						return true
					}
					_, routeRawFallback := snap.rawFallbackPaths[routeKey]
					if !routeRawFallback {
						names := snap.byFP[fp]
						if len(names) > 0 {
							wantNames = make(map[string]struct{}, len(names))
							for _, name := range names {
								wantNames[name] = struct{}{}
							}
						}
						if !snap.coversDisk {
							if r, okR := mockDb.(integrations.StagedRecordingReader); okR {
								// When only SetRecordingSource (DiskMocks.RangeKeys) was
								// wired without RangeAllRecordedSet/RangeRecordedSet,
								// index non-resident disk mocks matching (method, path,
								// target, loose) once per key.
								diskRouteKey := routeKey + "\x00" + target
								if n.loose() {
									diskRouteKey += "\x001"
								}
								holder.mu.Lock()
								checked := snap.diskChecked != nil && snap.diskChecked[diskRouteKey]
								if checked {
									if _, fb := snap.diskFallback[diskRouteKey]; fb {
										routeRawFallback = true
									}
									for _, name := range snap.diskByFP[fp] {
										if wantNames == nil {
											wantNames = make(map[string]struct{}, 2)
										}
										wantNames[name] = struct{}{}
									}
								}
								holder.mu.Unlock()
								if !checked {
									var pathFPs map[[32]byte][]string
									var pathFallback bool
									diskErr := r.RangeStagedRecordings(models.HTTP, reqKeys, func(m *models.Mock) bool {
										if ctx.Err() != nil {
											return false
										}
										if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
											return true
										}
										if _, inRes := snap.residentNames[m.Name]; inRes {
											return true
										}
										if string(m.Spec.HTTPReq.Method) != input.method {
											return true
										}
										mp, _ := recordedStrictURL(m)
										if maskedExactPath(mp, n.url) != maskedLivePath {
											return true
										}
										if !isExactLiteralRecording(m) {
											return true
										}
										mfp, _, mfpOK := recordedExactRequestFingerprintWithNoise(m, n)
										if !mfpOK || m.Name == "" {
											pathFallback = true
											return true
										}
										if pathFPs == nil {
											pathFPs = make(map[[32]byte][]string)
										}
										pathFPs[mfp] = append(pathFPs[mfp], m.Name)
										return true
									})
									if ctx.Err() != nil {
										return false
									}
									if diskErr != nil {
										if h.Logger != nil {
											h.Logger.Warn("http: failed to read disk recordings for exact-value index; failing closed",
												zap.String("route", routeKey),
												zap.Error(diskErr))
										}
										return true
									}
									if pathFallback {
										routeRawFallback = true
									}
									for _, name := range pathFPs[fp] {
										if wantNames == nil {
											wantNames = make(map[string]struct{}, 2)
										}
										wantNames[name] = struct{}{}
									}
									curSG, hasSG := integrations.StagingGenerationOf(mockDb, models.HTTP)
									holder.mu.Lock()
									if holder.lookupSnapLocked(snap.gen, noiseKey, curSG, hasSG) == snap {
										if snap.diskChecked == nil {
											snap.diskChecked = make(map[string]bool)
										}
										if !snap.diskChecked[diskRouteKey] && len(snap.diskChecked) < maxExactDiskPathCache {
											snap.diskChecked[diskRouteKey] = true
											if pathFallback {
												if snap.diskFallback == nil {
													snap.diskFallback = make(map[string]struct{})
												}
												snap.diskFallback[diskRouteKey] = struct{}{}
											}
											if len(pathFPs) > 0 {
												if snap.diskByFP == nil {
													snap.diskByFP = make(map[[32]byte][]string)
												}
												for k, vs := range pathFPs {
													snap.diskByFP[k] = append(snap.diskByFP[k], vs...)
												}
											}
										}
									}
									holder.mu.Unlock()
								}
							}
						}
						if !routeRawFallback && len(wantNames) == 0 {
							return false
						}
					}
				}
			} else if len(n.url) == 0 {
				// Even when the live request could not be fingerprinted, exit
				// O(1) when the complete HTTP snapshot has no recording on this
				// method+path at all.
				if _, snap, ok := h.getOrBuildExactSetSnapshotForNoise(mockDb, n, noiseKey); ok && snap != nil {
					isRead := input.method == http.MethodGet || input.method == http.MethodHead
					if snap.readErr != nil || (isRead && snap.allRangeErr != nil) {
						return true
					}
					if snap.coversDisk {
						normKey := input.method + "\x00" + normalizeExactPath(input.url.Path)
						if _, exists := snap.byRoutePath[normKey]; !exists {
							return false
						}
					}
				}
			}
		}
	}

	// Verify full strictFitsMock (destination, headers, login, clock) only on
	// the matched candidate name(s) (or full bucket when custom URL/body noise
	// or unindexed stores are active). Track remaining unverified names so
	// shipped Agent.stageMocks disk/resident stores without SetRecordingSource
	// still verify targeted names via RangeRecordedSet / RangeAllRecordedSet
	// without decoding unrelated mocks.
	var remaining map[string]struct{}
	if len(wantNames) > 0 {
		remaining = make(map[string]struct{}, len(wantNames))
		for name := range wantNames {
			remaining[name] = struct{}{}
		}
	}

	if len(remaining) > 0 && (input.method == http.MethodGet || input.method == http.MethodHead) {
		if set, ok := integrations.ColdCacheReadPool(mockDb, models.HTTP, reqKeys); ok && len(set.Candidates) > 0 {
			found := false
			set.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
				if ctx.Err() != nil {
					return false
				}
				if _, want := remaining[c.Name]; !want {
					return true
				}
				delete(remaining, c.Name)
				m, err := c.Load()
				if err != nil {
					if h.Logger != nil {
						h.Logger.Warn("http: failed to load cold-cache candidate during exact-value verification; failing closed",
							zap.String("mock", c.Name),
							zap.Error(err))
					}
					found = true
					return false
				}
				if matchesExact(m) {
					found = true
					return false
				}
				return len(remaining) > 0
			})
			if found {
				return true
			}
			if len(remaining) == 0 {
				return false
			}
		}
	}

	if ctx.Err() != nil {
		return false
	}

	hadStagedReader := false
	if r, okR := mockDb.(integrations.StagedRecordingReader); okR {
		hadStagedReader = true
		found := false
		err := r.RangeStagedRecordings(models.HTTP, reqKeys, func(m *models.Mock) bool {
			if ctx.Err() != nil {
				return false
			}
			if len(wantNames) > 0 {
				if _, want := remaining[m.Name]; !want {
					return true
				}
				delete(remaining, m.Name)
			}
			if matchesExact(m) {
				found = true
				return false
			}
			return len(wantNames) == 0 || len(remaining) > 0
		})
		if ctx.Err() != nil {
			return false
		}
		if err != nil {
			if h.Logger != nil {
				h.Logger.Warn("http: failed to read staged recordings during exact-value verification; failing closed",
					zap.Strings("keys", reqKeys),
					zap.Error(err))
			}
			return true
		}
		if found {
			return true
		}
		if len(wantNames) > 0 && len(remaining) == 0 {
			return false
		}
	}

	// Verify any remaining targeted names (or full recorded set when custom
	// noise bypassed the fingerprint index) via RangeAllRecordedSet first
	// (covers resident, disk, and hybrid lax stores), then RangeRecordedSet,
	// calling load() ONLY for names still in remaining.
	verifyViaRange := func(rangeFn func(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error), source string) (found, whole, failClosed bool) {
		w, err := rangeFn(func(name string, load func() (*models.Mock, error)) bool {
			if ctx.Err() != nil {
				return false
			}
			if len(wantNames) > 0 {
				if _, want := remaining[name]; !want {
					return true
				}
				delete(remaining, name)
			}
			m, loadErr := load()
			if loadErr != nil {
				if h.Logger != nil {
					h.Logger.Warn("http: failed to load recorded mock during exact-value verification; failing closed",
						zap.String("source", source),
						zap.String("mock", name),
						zap.Error(loadErr))
				}
				failClosed = true
				return false
			}
			if m != nil && m.Kind == models.HTTP && matchesExact(m) {
				found = true
				return false
			}
			return len(wantNames) == 0 || len(remaining) > 0
		})
		if ctx.Err() != nil {
			return false, w, false
		}
		if err != nil {
			if h.Logger != nil {
				h.Logger.Warn("http: failed to range recorded mocks during exact-value verification; failing closed",
					zap.String("source", source),
					zap.Error(err))
			}
			return false, w, true
		}
		return found, w, failClosed
	}

	if len(wantNames) == 0 || len(remaining) > 0 {
		// Prefer RangeRecordedSet(models.HTTP) first so non-HTTP protocols are
		// never decoded from disk; fall back to RangeAllRecordedSet only when
		// the store has no per-kind ranger.
		found, whole, failClosed := verifyViaRange(func(visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
			return integrations.RangeRecordedSet(mockDb, models.HTTP, visit)
		}, "RangeRecordedSet")
		if ctx.Err() != nil {
			return false
		}
		if found || failClosed {
			return true
		}
		if len(wantNames) > 0 && len(remaining) == 0 {
			return false
		}
		if whole {
			return false
		}

		isRead := input.method == http.MethodGet || input.method == http.MethodHead
		var allLoadFailed bool
		foundAll, wholeAll, allRangeFailed := func() (found, whole, rangeErr bool) {
			w, err := integrations.RangeAllRecordedSet(mockDb, func(name string, load func() (*models.Mock, error)) bool {
				if ctx.Err() != nil {
					return false
				}
				if len(wantNames) > 0 {
					if _, want := remaining[name]; !want {
						return true
					}
					delete(remaining, name)
				}
				m, loadErr := load()
				if loadErr != nil {
					if h.Logger != nil {
						h.Logger.Warn("http: failed to load recorded mock during exact-value verification; failing closed",
							zap.String("source", "RangeAllRecordedSet"),
							zap.String("mock", name),
							zap.Error(loadErr))
					}
					allLoadFailed = true
					return false
				}
				if m != nil && m.Kind == models.HTTP && matchesExact(m) {
					found = true
					return false
				}
				return len(wantNames) == 0 || len(remaining) > 0
			})
			if ctx.Err() != nil {
				return false, w, false
			}
			if err != nil {
				if h.Logger != nil {
					h.Logger.Warn("http: failed to range recorded mocks during exact-value verification; failing closed",
						zap.String("source", "RangeAllRecordedSet"),
						zap.Error(err))
				}
				return false, w, true
			}
			return found, w, false
		}()
		if ctx.Err() != nil {
			return false
		}
		if foundAll || allLoadFailed || (isRead && allRangeFailed) {
			return true
		}
		if len(wantNames) > 0 && len(remaining) == 0 {
			return false
		}
		if wholeAll && !allRangeFailed {
			return false
		}
	}

	if !hadStagedReader {
		for _, m := range stagedOf(mockDb) {
			if ctx.Err() != nil {
				return false
			}
			if len(wantNames) > 0 {
				if _, want := remaining[m.Name]; !want {
					continue
				}
				delete(remaining, m.Name)
			}
			if matchesExact(m) {
				return true
			}
		}
	}
	return false
}
