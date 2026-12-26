package http

import (
	"bytes"
	"context"
	"net/url"
	"sort"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// filterSameRecordedBody returns the subset of fits whose recorded request body
// is byte-equal to chosen's recorded request body, preserving slice order.
func filterSameRecordedBody(fits []*models.Mock, chosen *models.Mock) []*models.Mock {
	if len(fits) <= 1 || chosen == nil || chosen.Spec.HTTPReq == nil {
		return fits
	}
	want := recordedBody(chosen.Spec.HTTPReq)
	out := make([]*models.Mock, 0, len(fits))
	for _, m := range fits {
		if m != nil && m.Spec.HTTPReq != nil && bytes.Equal(recordedBody(m.Spec.HTTPReq), want) {
			out = append(out, m)
		}
	}
	if len(out) == 0 {
		return []*models.Mock{chosen}
	}
	return out
}

// byteEqualBodyMatches returns all mocks in schemaMatched whose recorded body
// is byte-equal to body, preserving candidate order.
func (h *HTTP) byteEqualBodyMatches(body []byte, schemaMatched []*models.Mock) []*models.Mock {
	var out []*models.Mock
	for _, mock := range schemaMatched {
		if mock == nil || mock.Spec.HTTPReq == nil {
			continue
		}
		if bytes.Equal(recordedBody(mock.Spec.HTTPReq), body) {
			out = append(out, mock)
		}
	}
	return out
}

// isHTTPOutsideTestAnyMode reports whether db is outside every open test
// regardless of KEPLOY_PROVEN so Rule A's non-consuming second look applies in
// both shipped-default and KEPLOY_PROVEN=1 modes.
func (h *HTTP) isHTTPOutsideTestAnyMode(db, base integrations.MockMemDb) bool {
	if db == nil {
		return false
	}
	if t, ok := db.(integrations.TrackerAheadTeller); ok && t.TrackerAhead() {
		return false
	}
	if v, ok := db.(integrations.OutsideTestViewer); ok {
		if outside, decided := v.OutsideTestView(); decided {
			return outside
		}
	}
	if sv, exact := integrations.SequenceViewOf(db); exact {
		return sv.Test == ""
	}
	if entry := h.outsidePoolIx.lookup(base, db); entry != nil {
		return entry.ok
	}
	return false
}

// findExactHTTPMatchInRecordedSet scans the full immutable recorded set for an
// exact byte-equal HTTP recording (same method, path, query, compatible host,
// and byte-equal body). Used by Row 118 so a post-answer call whose own exact
// recording exists in the recorded set never receives an unrelated outside mock.
func findExactHTTPMatchInRecordedSet(mockDb integrations.MockMemDb, input *req, live destination) (bool, *models.Mock) {
	if mockDb == nil || input == nil || input.url == nil {
		return false, nil
	}
	livePath := normalizeExactPath(input.url.Path)
	liveQuery := input.url.Query()
	var (
		found   bool
		matched *models.Mock
	)
	check := func(_ string, load func() (*models.Mock, error)) bool {
		rm, err := load()
		if err != nil || rm == nil || rm.Kind != models.HTTP || rm.Spec.HTTPReq == nil || rm.Spec.HTTPResp == nil {
			return true
		}
		if string(rm.Spec.HTTPReq.Method) != input.method {
			return true
		}
		rmPath, okP := recordedURLPath(rm.Spec.HTTPReq.URL)
		if !okP || normalizeExactPath(rmPath) != livePath {
			return true
		}
		if outsideWriteHostTier(live, rm, true) > 1 {
			return true
		}
		if !bytes.Equal(recordedBody(rm.Spec.HTTPReq), input.body) {
			return true
		}
		if !recordedQueryEqual(rm.Spec.HTTPReq.URL, rm.Spec.HTTPReq.URLParams, liveQuery) {
			return true
		}
		found = true
		if matched == nil || recordedBefore(rm, matched) {
			matched = rm
		}
		return false
	}
	if okAll, errAll := integrations.RangeAllRecordedSet(mockDb, check); errAll != nil || !okAll {
		_, _ = integrations.RangeRecordedSet(mockDb, models.HTTP, check)
	}
	return found, matched
}

func recordedQueryEqual(rawURL string, urlParams map[string]string, liveQuery url.Values) bool {
	if len(urlParams) == 0 && len(liveQuery) == 0 {
		if u, err := url.Parse(rawURL); err == nil && len(u.Query()) == 0 {
			return true
		}
	}
	recQ := url.Values{}
	if len(urlParams) > 0 {
		for k, v := range urlParams {
			if strings.HasPrefix(strings.ToLower(k), "keploy") {
				continue
			}
			recQ.Set(k, v)
		}
	} else if u, err := url.Parse(rawURL); err == nil {
		for k, vs := range u.Query() {
			if strings.HasPrefix(strings.ToLower(k), "keploy") {
				continue
			}
			recQ[k] = vs
		}
	}
	liveClean := url.Values{}
	for k, vs := range liveQuery {
		if strings.HasPrefix(strings.ToLower(k), "keploy") {
			continue
		}
		liveClean[k] = vs
	}
	if len(recQ) != len(liveClean) {
		return false
	}
	for k, lv := range liveClean {
		rv, ok := recQ[k]
		if !ok || strings.Join(rv, ", ") != strings.Join(lv, ", ") {
			return false
		}
	}
	return true
}

// outsideRuleAQueryValuesOK enforces INBOX 12:59 (1) on outside-of-test
// Rule A second-look candidates: query parameter keys must match, and each
// differing query value is accepted only when it is a date/time token,
// same-class dynamic/app-made value, OR the "ONLY ONE VALUE" exception holds
// (the full recorded set on this method+path template holds only one distinct
// recorded value at that query key AND the live value is not known elsewhere).
func outsideRuleAQueryValuesOK(mockDb integrations.MockMemDb, input *req, m *models.Mock, allCands []*models.Mock) bool {
	if input == nil || input.url == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	liveQ := cleanNonKeployQuery(input.url.Query())
	recQ := recordedCleanQuery(m.Spec.HTTPReq.URL, m.Spec.HTTPReq.URLParams)
	if len(recQ) != len(liveQ) {
		return false
	}
	var differingKeys []string
	for k, lvs := range liveQ {
		rvs, ok := recQ[k]
		if !ok {
			return false
		}
		rv := strings.Join(rvs, ", ")
		lv := strings.Join(lvs, ", ")
		if rv == lv {
			continue
		}
		if isClockDateOrTimeToken(rv) && isClockDateOrTimeToken(lv) {
			continue
		}
		if v, isCal := matchHTTPDatedPathSegment(rv, lv, dynamicval.Options{
			RecordedAt: recordedTimestampOf(m),
			Now:        integrations.AppClockNow(mockDb, time.Now()),
		}); isCal && v != dynamicval.VerdictDifferent {
			continue
		}
		if rc := queryValueTypeClass(rv); rc != "" && rc == queryValueTypeClass(lv) {
			continue
		}
		differingKeys = append(differingKeys, k)
	}
	if len(differingKeys) == 0 {
		return true
	}
	// Exception "ONLY ONE VALUE": for each differing query key, scan the full
	// recorded set (plus allCands) on this (method, path template) to verify
	// only 1 distinct value was recorded at that key AND the live value does
	// not appear as a known value in any other recording on this route/set.
	liveNormPath := idKey(input.method, input.url.Path)
	distinctByKey := make(map[string]map[string]struct{}, len(differingKeys))
	liveKnown := make(map[string]bool, len(differingKeys))
	for _, k := range differingKeys {
		distinctByKey[k] = make(map[string]struct{}, 2)
	}
	inspect := func(rm *models.Mock) {
		if rm == nil || rm.Kind != models.HTTP || rm.Spec.HTTPReq == nil {
			return
		}
		if string(rm.Spec.HTTPReq.Method) != input.method {
			return
		}
		mp, okP := recordedURLPath(rm.Spec.HTTPReq.URL)
		if !okP || idKey(input.method, mp) != liveNormPath {
			return
		}
		rq := recordedCleanQuery(rm.Spec.HTTPReq.URL, rm.Spec.HTTPReq.URLParams)
		for _, k := range differingKeys {
			if vs, ok := rq[k]; ok {
				joined := strings.Join(vs, ", ")
				distinctByKey[k][joined] = struct{}{}
				if joined == strings.Join(liveQ[k], ", ") {
					liveKnown[k] = true
				}
			}
		}
	}
	for _, cm := range allCands {
		inspect(cm)
	}
	if mockDb != nil {
		visit := func(_ string, load func() (*models.Mock, error)) bool {
			if rm, err := load(); err == nil {
				inspect(rm)
			}
			return true
		}
		if okAll, errAll := integrations.RangeAllRecordedSet(mockDb, visit); errAll != nil || !okAll {
			_, _ = integrations.RangeRecordedSet(mockDb, models.HTTP, visit)
		}
	}
	for _, k := range differingKeys {
		if liveKnown[k] || len(distinctByKey[k]) != 1 {
			return false
		}
	}
	return true
}

func cleanNonKeployQuery(q url.Values) url.Values {
	out := make(url.Values, len(q))
	for k, vs := range q {
		if strings.HasPrefix(strings.ToLower(k), "keploy") {
			continue
		}
		out[k] = vs
	}
	return out
}

func recordedCleanQuery(rawURL string, urlParams map[string]string) url.Values {
	out := url.Values{}
	if len(urlParams) > 0 {
		for k, v := range urlParams {
			if strings.HasPrefix(strings.ToLower(k), "keploy") {
				continue
			}
			out.Set(k, v)
		}
		return out
	}
	if u, err := url.Parse(rawURL); err == nil {
		for k, vs := range u.Query() {
			if strings.HasPrefix(strings.ToLower(k), "keploy") {
				continue
			}
			out[k] = vs
		}
	}
	return out
}

func hasAnyHeaderURLUserinfoMismatch(input *req, m *models.Mock, n strictNoise) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	var (
		k     strictKnown
		kInit bool
	)
	for hk, rv := range m.Spec.HTTPReq.Header {
		if !hasHeaderURLUserinfo(rv) {
			continue
		}
		lvs := input.header.Values(hk)
		if len(lvs) == 0 {
			for lk, vs := range input.header {
				if strings.EqualFold(lk, hk) {
					lvs = vs
					break
				}
			}
		}
		if len(lvs) == 0 {
			return true
		}
		lv := strings.Join(lvs, ",")
		if rv == lv {
			continue
		}
		if !kInit {
			k = newStrictKnown(m, n, nil)
			kInit = true
		}
		if k.headerURLUserinfoMismatch(rv, lv) {
			return true
		}
	}
	return false
}

func outsideRuleAProtectedBodyDiff(ctx context.Context, input *req, live destination, m *models.Mock, n strictNoise) bool {
	if input == nil || m == nil || len(input.body) == 0 {
		return false
	}
	diffs := strictDiff(ctx, input, live, m, n)
	for _, d := range diffs {
		if isOutsideWriteProtectedBodyKey(d.diff.Path) {
			return true
		}
	}
	return false
}

// selectOutsideRuleASecondLook implements Rule A outside every open test:
// after the strict outside choice finds nothing, take a second look using
// 3.13.23's own selection over visible recordings, enforcing only Rule A's
// known-other-host/tenant/user wall and Row 118's exact-in-set guard.
// Candidates already used or belonging to no test are preferred ahead of
// unspent recordings belonging to a test still to come, and the caller MUST
// serve the returned mock as a ShallowCopy WITHOUT marking it used or moving
// any cursor.
func (h *HTTP) selectOutsideRuleASecondLook(
	ctx context.Context,
	input *req,
	live destination,
	mockDb integrations.MockMemDb,
	n strictNoise,
	cands []*models.Mock,
	userBodyNoise map[string][]string,
) *models.Mock {
	if input == nil || integrations.MockReplaySession(mockDb) {
		return nil
	}
	if len(models.EnvRewritesOf(ctx)) > 0 && !envrewrite.Active(ctx) {
		return nil
	}
	windows, _ := mockDb.(integrations.TestWindows)
	pools, _ := mockDb.(integrations.PoolMembership)
	owner, _ := mockDb.(integrations.TestOwnership)
	servedTracker := servedInReplayFor(mockDb)
	liveHostOnly := destHostnameOnly(live)
	liveHostKnown := recordedSetHasHostname(mockDb, cands, liveHostOnly)
	liveH := buildLiveHeaderLower(input.header)
	liveLoginKnownInCands := anyFitHasExactLogin(cands, liveH)
	livePerson := models.RequestPersonIdentity(liveH, string(input.body))
	livePersonKnownInCands := false

	passesWall := func(m *models.Mock) bool {
		if m == nil || m.Spec.HTTPReq == nil || m.Spec.HTTPResp == nil {
			return false
		}
		if string(m.Spec.HTTPReq.Method) != input.method {
			return false
		}
		// Rule A guard (c) + INBOX 12:59 (1): same path (modulo dated or
		// dynamic ID segments; never another static word in the path), and
		// query values equal apart from dates, app-made tokens, or "ONLY ONE
		// VALUE" exception (1 distinct recorded value at that query key and
		// live value not known elsewhere).
		if input.url != nil {
			mp, okP := recordedURLPath(m.Spec.HTTPReq.URL)
			if !okP {
				return false
			}
			if normalizeExactPath(mp) != normalizeExactPath(input.url.Path) &&
				!pathMatchesModuloDynamicSegmentsWithOpts(mp, input.url.Path, dynamicval.Options{
					RecordedAt: recordedTimestampOf(m),
					Now:        integrations.AppClockNow(mockDb, time.Now()),
				}) {
				return false
			}
			if !outsideRuleAQueryValuesOK(mockDb, input, m, cands) {
				return false
			}
		}
		if outsideWriteHostTier(live, m, liveHostKnown) < 0 {
			return false
		}
		if !outsideWriteTenantHeadersMatch(input, m, n) {
			return false
		}
		lr, _ := outsideWriteLoginRank(input, m, n)
		if lr >= 2 {
			return false
		}
		if liveLoginKnownInCands && lr > 0 && !anyFitHasExactLogin([]*models.Mock{m}, liveH) && !outsideWriteCredentialMasked(m, n) {
			return false
		}
		if outsideRuleAProtectedBodyDiff(ctx, input, live, m, n) {
			return false
		}
		if hasAnyHeaderURLUserinfoMismatch(input, m, n) {
			return false
		}
		return true
	}

	if livePerson != "" {
		for _, m := range cands {
			if m == nil || m.Spec.HTTPReq == nil || m.Spec.HTTPResp == nil {
				continue
			}
			if string(m.Spec.HTTPReq.Method) != input.method {
				continue
			}
			if outsideWriteHostTier(live, m, liveHostKnown) < 0 {
				continue
			}
			if !outsideWriteTenantHeadersMatch(input, m, n) {
				continue
			}
			if h.cachedMockPerson(m) == livePerson {
				livePersonKnownInCands = true
				break
			}
		}
	}

	// Row 118: if an exact byte-equal recording exists anywhere in the full
	// recorded set (e.g. a call arriving in the gap just after its test closed),
	// serve that exact recording non-consumingly (if wall permits) rather than
	// guessing an unrelated outside recording.
	if len(input.body) > 0 {
		if exactInSet, exactMock := findExactHTTPMatchInRecordedSet(mockDb, input, live); exactInSet {
			if exactMock != nil && passesWall(exactMock) {
				if livePerson != "" && livePersonKnownInCands {
					if cp := h.cachedMockPerson(exactMock); cp != "" && cp != livePerson {
						return nil
					}
				}
				h.emitRuleAOutsideNotice(mockDb, input, exactMock)
				return exactMock
			}
			return nil
		}
	}

	var safeTier []*models.Mock
	var testTier []*models.Mock
	for _, m := range cands {
		if !passesWall(m) {
			continue
		}
		if livePerson != "" && livePersonKnownInCands {
			if cp := h.cachedMockPerson(m); cp != "" && cp != livePerson {
				continue
			}
		}
		usedOrUnowned := outsideMockBelongsToNoTest(m, owner, pools, windows) ||
			integrations.OutsideUsedBetween(mockDb, m.Name) ||
			(servedTracker != nil && servedTracker.wasServedInReplay(m.Name))
		if usedOrUnowned {
			safeTier = append(safeTier, m)
		} else {
			testTier = append(testTier, m)
		}
	}

	chosenTier := safeTier
	if len(chosenTier) == 0 {
		chosenTier = testTier
	}
	if len(chosenTier) == 0 {
		return nil
	}

	// Sort by host compatibility, person/login preference, then recorded order.
	sort.SliceStable(chosenTier, func(i, j int) bool {
		hi := outsideWriteHostTier(live, chosenTier[i], liveHostKnown)
		hj := outsideWriteHostTier(live, chosenTier[j], liveHostKnown)
		if hi != hj {
			return hi < hj
		}
		li, _ := outsideWriteLoginRank(input, chosenTier[i], n)
		lj, _ := outsideWriteLoginRank(input, chosenTier[j], n)
		if li != lj {
			return li < lj
		}
		return recordedBefore(chosenTier[i], chosenTier[j])
	})

	// 3.13.23 selection within the winning tier.
	var picked *models.Mock
	if byteEq := h.byteEqualBodyMatches(input.body, chosenTier); len(byteEq) > 0 {
		picked = byteEq[0]
	} else {
		callBody := callBodyRead{raw: input.body}
		if sameCall := h.sameCallBodies(chosenTier, callBody.get(), userBodyNoise); len(sameCall) > 0 {
			picked = sameCall[0]
		} else if len(chosenTier) == 1 {
			picked = chosenTier[0]
		} else {
			pool := chosenTier
			if pkg.IsJSON(input.body) {
				if bm, err := h.PerformBodyMatch(ctx, chosenTier, input.body); err == nil && len(bm) > 0 {
					pool = bm
				}
			}
			if len(pool) == 1 {
				picked = pool[0]
			} else if okF, fuzzyBest, errF := h.performFuzzyMatch(ctx, pool, input.body); errF == nil && okF && fuzzyBest != nil {
				picked = fuzzyBest
			} else {
				picked = pool[0]
			}
		}
	}
	if picked == nil {
		return nil
	}
	h.emitRuleAOutsideNotice(mockDb, input, picked)
	return picked
}

func (h *HTTP) emitRuleAOutsideNotice(mockDb integrations.MockMemDb, input *req, picked *models.Mock) {
	if pairsTracker := h.headerPreferencePairsFor(mockDb); pairsTracker != nil && h.Logger != nil {
		shapeKey := "outside_rule_a:" + noticeRouteKey(input, picked)
		if pairsTracker.EmitNoticeOnce(shapeKey) {
			h.Logger.Info("HTTP replay notice: outside-of-test call answered by non-consuming second look (reported once per call shape; values omitted)",
				zap.String("route", noticeRouteKey(input, picked)))
		}
	}
}

// selectOutsideRuleASecondLookFromStore gathers 3.13.23-visible HTTP mocks
// from db after a strict miss outside every open test (e.g. under
// KEPLOY_PROVEN=1) and runs selectOutsideRuleASecondLook without consuming
// any recording or moving any cursor.
func (h *HTTP) selectOutsideRuleASecondLookFromStore(
	ctx context.Context,
	input *req,
	live destination,
	db integrations.MockMemDb,
	n strictNoise,
	headerNoise map[string][]string,
	userBodyNoise map[string][]string,
	urlNoise []string,
	autoURLDynamic bool,
) *models.Mock {
	if db == nil || input == nil || input.url == nil || integrations.MockReplaySession(db) {
		return nil
	}
	var raw []*models.Mock
	seen := make(map[string]struct{}, 32)
	addMock := func(m *models.Mock) {
		if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil || m.Spec.HTTPResp == nil {
			return
		}
		if string(m.Spec.HTTPReq.Method) != input.method {
			return
		}
		if m.Name != "" {
			if _, dup := seen[m.Name]; dup {
				return
			}
			seen[m.Name] = struct{}{}
		}
		raw = append(raw, m)
	}
	if pool, _, okOT := integrations.OutsideTestPool(db, models.HTTP); okOT {
		for _, m := range pool {
			addMock(m)
		}
	}
	if sess, err := db.GetSessionMocks(); err == nil {
		for _, m := range sess {
			addMock(m)
		}
	}
	if pt, err := db.GetFilteredMocks(); err == nil {
		for _, m := range pt {
			addMock(m)
		}
	}
	if len(raw) == 0 {
		_, _ = integrations.RangeRecordedSet(db, models.HTTP, func(_ string, load func() (*models.Mock, error)) bool {
			if m, err := load(); err == nil {
				addMock(m)
			}
			return true
		})
	}
	if len(raw) == 0 {
		return nil
	}
	laxCtx := withExactMatching(withOutsideTest(context.WithValue(ctx, storeKey{}, db), true), false)
	cands, err := h.SchemaMatch(laxCtx, input, raw, headerNoise, urlNoise, false)
	if err != nil {
		return nil
	}
	if len(cands) == 0 && autoURLDynamic {
		cands, err = h.SchemaMatch(laxCtx, input, raw, headerNoise, urlNoise, true)
		if err != nil {
			return nil
		}
	}
	// If SchemaMatch found no dated/id match (e.g. a dated path with empty clock
	// or extra query param drift), still allow Row 118 exact check via empty cands.
	if len(cands) == 0 {
		// Include same-path (exact or dated/id-normalized) candidates so
		// Rule A's "ONLY ONE VALUE" query exception (e.g. GET /settings?env=ci
		// when only env=prod was recorded) and dated paths are evaluated by
		// selectOutsideRuleASecondLook's strict path/query/wall checks.
		liveNorm := idKey(input.method, input.url.Path)
		liveExact := normalizeExactPath(input.url.Path)
		for _, m := range raw {
			if mp, okP := recordedURLPath(m.Spec.HTTPReq.URL); okP {
				if normalizeExactPath(mp) == liveExact || (autoURLDynamic && idKey(input.method, mp) == liveNorm) {
					cands = append(cands, m)
				}
			}
		}
	}
	_ = dynamicval.VerdictAppMinted
	_ = time.Now
	return h.selectOutsideRuleASecondLook(laxCtx, input, live, db, n, cands, userBodyNoise)
}
