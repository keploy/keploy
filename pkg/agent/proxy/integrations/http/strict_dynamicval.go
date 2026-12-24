package http

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/bodydigest"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/variables"
	"go.uber.org/zap"
)

const (
	maxDynamicBodyBytes    = 1 << 20 // 1 MiB cap for XML/multipart/large JSON dynamic diffing
	maxDynamicTextBytes    = 64 << 10
	maxDynamicBindings     = 4096
	maxBipartitePairChecks = 4096
	maxBipartiteDFSSteps   = 16384
)

type dynamicMatchCandidate struct {
	mock          *models.Mock
	fields        []string
	recVals       []string
	pairs         []dynamicEchoPair
	boundHits     int
	anyLiveBound  bool
	anyUnclear    bool
	unclearField  string
	unclearReason string
}

type dynamicEchoPair struct {
	recorded string
	live     string
	noBind   bool
}

type dynamicValBindingSlot struct{}

// dynamicValTestBindings remembers bijective (recorded -> live) dynamic value
// pairs for the currently open test so a follow-up call in the same test carrying
// the same freshly minted value finds its matching recording and rejects
// conflicting swaps. Scoped strictly to an exact-serving test stamp and cleared
// on test change and on WhenRestaged so state never bleeds across tests, sets,
// or processes in scoped mock replay.
type dynamicValTestBindings struct {
	mu        sync.RWMutex
	testStamp uint64
	recToLive map[string]string
	liveToRec map[string]string
	hooked    bool
}

type dynamicBindingSnapshot struct {
	store     *dynamicValTestBindings
	testStamp uint64
}

func (s dynamicBindingSnapshot) hasLive(liveVal string) bool {
	if s.store == nil || s.testStamp == 0 || liveVal == "" {
		return false
	}
	s.store.mu.RLock()
	defer s.store.mu.RUnlock()
	if s.store.testStamp != s.testStamp || len(s.store.liveToRec) == 0 {
		return false
	}
	_, ok := s.store.liveToRec[liveVal]
	return ok
}

func (s dynamicBindingSnapshot) lookup(recVal, liveVal string) (bound, conflict bool) {
	if s.store == nil || s.testStamp == 0 {
		return false, false
	}
	s.store.mu.RLock()
	defer s.store.mu.RUnlock()
	if s.store.testStamp != s.testStamp || (len(s.store.recToLive) == 0 && len(s.store.liveToRec) == 0) {
		return false, false
	}
	if prevLive, ok := s.store.recToLive[recVal]; ok {
		if prevLive == liveVal {
			return true, false
		}
		return false, true
	}
	if prevRec, ok := s.store.liveToRec[liveVal]; ok && prevRec != recVal {
		return false, true
	}
	return false, false
}

func dynamicValBindingsFor(mockDb integrations.MockMemDb) (*dynamicValTestBindings, uint64, bool) {
	if mockDb == nil || !integrations.ExactServing(mockDb) {
		return nil, 0, false
	}
	gen, hasGen := integrations.StagingGenerationOf(mockDb, models.HTTP)
	if !hasGen || gen == 0 || !integrations.KeptGeneration(gen) {
		return nil, 0, false
	}
	v, kept := integrations.Keep(mockDb, dynamicValBindingSlot{}, func() any {
		return &dynamicValTestBindings{}
	})
	if !kept {
		return nil, 0, false
	}
	st, ok := v.(*dynamicValTestBindings)
	if !ok || st == nil {
		return nil, 0, false
	}
	st.mu.Lock()
	needHook := !st.hooked
	if needHook {
		st.hooked = true
	}
	st.mu.Unlock()
	if needHook {
		integrations.WhenRestaged(mockDb, dynamicValBindingSlot{}, func() {
			st.mu.Lock()
			st.testStamp = 0
			st.recToLive = nil
			st.liveToRec = nil
			st.hooked = false
			st.mu.Unlock()
		})
	}
	return st, gen, true
}

func (b *dynamicValTestBindings) snapshot(testStamp uint64) dynamicBindingSnapshot {
	if b == nil || testStamp == 0 {
		return dynamicBindingSnapshot{}
	}
	b.mu.RLock()
	cur := b.testStamp
	b.mu.RUnlock()
	if testStamp < cur {
		return dynamicBindingSnapshot{}
	}
	if testStamp > cur {
		b.mu.Lock()
		if testStamp < b.testStamp {
			b.mu.Unlock()
			return dynamicBindingSnapshot{}
		}
		if testStamp > b.testStamp {
			b.testStamp = testStamp
			b.recToLive = nil
			b.liveToRec = nil
		}
		b.mu.Unlock()
	}
	return dynamicBindingSnapshot{store: b, testStamp: testStamp}
}

func (b *dynamicValTestBindings) record(testStamp uint64, pairs []dynamicEchoPair) {
	if b == nil || testStamp == 0 || len(pairs) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if testStamp < b.testStamp {
		return
	}
	if testStamp > b.testStamp {
		b.testStamp = testStamp
		b.recToLive = nil
		b.liveToRec = nil
	}
	if b.recToLive == nil {
		b.recToLive = make(map[string]string, len(pairs))
		b.liveToRec = make(map[string]string, len(pairs))
	}
	for _, p := range pairs {
		if p.noBind || p.recorded == "" || p.live == "" || p.recorded == p.live {
			continue
		}
		if len(b.recToLive) >= maxDynamicBindings {
			break
		}
		if prev, exists := b.recToLive[p.recorded]; exists && prev != p.live {
			continue
		}
		if prev, exists := b.liveToRec[p.live]; exists && prev != p.recorded {
			continue
		}
		b.recToLive[p.recorded] = p.live
		b.liveToRec[p.live] = p.recorded
	}
}

// strictDynamicValServe handles dynamic app-minted HTTP/1.1 value matching on
// an in-test strict miss (never on outside-test calls, ahead recordings, or
// failed variable bindings).
//
// Rules enforced:
//   - Options are built once per call via integrations.DynamicValOptions on the
//     held store so Now is pinned once; each candidate sets RecordedAt.
//   - All differing parts (path segments incl. embedded dynamic tokens, query
//     params incl. signed queries, and JSON/form/XML/multipart/text bodies) must
//     be excused; any single VerdictDifferent field (e.g. changed amount or
//     known value from an earlier answer) rejects the candidate.
//   - App-minted candidates (all diffs VerdictAppMinted) are served in recorded
//     order (ranked by open test and shared header rules) with one notice per
//     set.
//   - Unclear candidates (at least one VerdictUnclear, zero VerdictDifferent,
//     including undecoded or over-size-limit bodies) are also served in
//     recorded order with one notice per set naming field and reason.
//   - Remembered per-test (recorded -> live) pairs let later calls in the same
//     test win over recorded order and match the same freshly minted value;
//     matched non-credential, non-timestamp IDs are echoed into a fresh copy of
//     the served response.
func (h *HTTP) strictDynamicValServe(
	ctx context.Context,
	input *req,
	live destination,
	pool []*models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
	statefulMocks bool,
	near *nearest,
	cachedDiffs map[*models.Mock][]strictField,
) (served *models.Mock, answered *answeredSequence, retry bool, err error) {
	if len(pool) == 0 {
		return nil, nil, false, nil
	}
	hasEnvRewrites := envrewrite.Active(ctx)
	baseOpts := integrations.DynamicValOptions(mockDb, time.Time{})
	pairsTracker := h.headerPreferencePairsFor(mockDb)
	if (baseOpts.IndexIncomplete || len(baseOpts.SkippedBodies) > 0) && pairsTracker != nil &&
		pairsTracker.EmitNoticeOnce("dynamicval_index_incomplete") && h.Logger != nil {
		h.Logger.Info("HTTP replay notice: dynamic-value origin index incomplete or skipped undecodable bodies (reported once per set)",
			zap.Bool("indexIncomplete", baseOpts.IndexIncomplete),
			zap.Strings("skippedBodies", baseOpts.SkippedBodies))
	}

	bindingStore, testStamp, _ := dynamicValBindingsFor(mockDb)
	bindings := bindingStore.snapshot(testStamp)

	var livePath, liveRawQuery string
	var liveQuery url.Values
	if input.url != nil {
		livePath = input.url.Path
		liveRawQuery = input.url.RawQuery
		liveQuery = input.url.Query()
	}

	var appCands []dynamicMatchCandidate
	var unclearCands []dynamicMatchCandidate
	canBreakEarly := len(n.url) == 0 && !hasEnvRewrites && n.body.Empty()
	var seen map[*models.Mock]struct{}
	for i, m := range pool {
		if i&63 == 0 && ctx.Err() != nil {
			return nil, nil, false, ctx.Err()
		}
		if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) {
			continue
		}
		if integrations.InBackground(mockDb, m.Name) {
			continue
		}
		if i > 0 {
			if len(pool) > 32 {
				if seen == nil {
					seen = make(map[*models.Mock]struct{}, len(pool))
					for _, prev := range pool[:i] {
						seen[prev] = struct{}{}
					}
				}
				if _, dup := seen[m]; dup {
					continue
				}
				seen[m] = struct{}{}
			} else if slices.Contains(pool[:i], m) {
				continue
			}
		}
		if string(m.Spec.HTTPReq.Method) != input.method {
			continue
		}
		if !hasEnvRewrites && !mayFitDynamicRoute(livePath, liveQuery, m, n) {
			continue
		}
		diffs, hasCached := cachedDiffs[m]
		if !hasCached {
			diffs = strictDiff(ctx, input, live, m, n)
		}
		if len(diffs) == 0 {
			continue
		}
		if !hasCached && near != nil && routeMatches(diffs) {
			c := nearest{mock: m, diffs: diffs, route: true}
			if c.closerThan(*near) {
				*near = c
			}
		}
		// If a recording matched every non-clock field and was rejected solely
		// for a declared clock-rule violation, refuse the call rather than
		// letting a different recording bypass the clock check via unclear
		// matching.
		onlyClockDiffs := true
		for _, f := range diffs {
			if !f.clock {
				onlyClockDiffs = false
				break
			}
		}
		if onlyClockDiffs {
			return nil, nil, false, nil
		}
		opts := baseOpts
		opts.RecordedAt = recordedTimestampOf(m)
		cand, ok := evalCandidateDynamicDiffs(ctx, input, livePath, liveRawQuery, liveQuery, m, n, diffs, opts, bindings)
		if !ok {
			continue
		}
		if cand.anyUnclear {
			unclearCands = append(unclearCands, cand)
			// Homogeneous unclear look-alike pool fast-path: once a large pool (>16)
			// has >=2 non-live-bound unclear fits (none downgraded from an earlier
			// answer), stop scanning so the earliest unused unclear fit wins in O(1).
			if !baseOpts.IndexIncomplete && (len(pool) <= 16 || len(unclearCands) < 2 || cand.anyLiveBound || cand.unclearReason == "recorded value appeared in an earlier or overlapping answer") {
				continue
			}
		} else {
			appCands = append(appCands, cand)
		}
		// O(1) fast path for sequential app-minted calls and large homogeneous
		// unclear look-alike pools (>16 candidates): uses per-mock checks
		// (len(m.Noise) == 0, len(m.Spec.ReqBodyNoise) == 0, LifetimePerTest)
		// and checks MockCursorIndex for ConsumeCursorSaturate across all HTTP
		// methods so non-exact-view stateful POST/PUT sequences advance cleanly
		// while exact-view sequential calls stay O(1).
		cursorUnserved := !statefulMocks || m.TestModeInfo.Consume != models.ConsumeCursorSaturate
		if !cursorUnserved {
			if cs, hasCursor := mockDb.(integrations.MockCursor); hasCursor {
				cursorUnserved = cs.MockCursorIndex(servedKeyFor(m, own != nil && own(m)), 2) == 0
			} else {
				cursorUnserved = !integrations.ExactServing(mockDb) && m.TestModeInfo.Lifetime == models.LifetimePerTest
			}
		}
		if canBreakEarly &&
			(own == nil || own(m)) &&
			len(m.Noise) == 0 &&
			len(m.Spec.ReqBodyNoise) == 0 &&
			(m.TestModeInfo.Lifetime == models.LifetimePerTest || integrations.StartupCutoffOf(mockDb).IsZero()) &&
			cursorUnserved &&
			sameDestination(live, recordedDestination(m)) &&
			singleFitNoDynamicHeaderRankWork(input.header, m.Spec.HTTPReq.Header, n) {
			break
		}
	}

	// Prefer app-minted matches over unclear matches; within each class,
	// prefer open test's own recordings before shared/session recordings.
	chooseOwn := func(cands []dynamicMatchCandidate) []dynamicMatchCandidate {
		if own == nil || len(cands) <= 1 {
			return cands
		}
		var owned []dynamicMatchCandidate
		for _, c := range cands {
			if own(c.mock) {
				owned = append(owned, c)
			}
		}
		if len(owned) > 0 {
			return owned
		}
		return cands
	}

	var chosen []dynamicMatchCandidate
	isUnclear := false
	if len(appCands) > 0 {
		chosen = chooseOwn(appCands)
	} else if len(unclearCands) > 0 {
		// Look-alike rule: several unused recordings that differ only at
		// app-made or unclear places are served in recorded order with one
		// notice per set (never refused as ambiguous).
		chosen = chooseOwn(unclearCands)
		isUnclear = true
	} else {
		return nil, nil, false, nil
	}

	// A pair already remembered in this test (recorded -> live) wins over
	// recorded order so follow-up calls reuse their bound recording.
	maxBound := 0
	for _, c := range chosen {
		if c.boundHits > maxBound {
			maxBound = c.boundHits
		}
	}
	if maxBound > 0 {
		var boundChosen []dynamicMatchCandidate
		for _, c := range chosen {
			if c.boundHits == maxBound {
				boundChosen = append(boundChosen, c)
			}
		}
		if len(boundChosen) > 0 {
			chosen = boundChosen
		}
	}

	candByMock := make(map[*models.Mock]dynamicMatchCandidate, len(chosen))
	fits := make([]*models.Mock, 0, len(chosen))
	for _, c := range chosen {
		candByMock[c.mock] = c
		fits = append(fits, c.mock)
	}

	fits, _ = preferFewerRedactedURLFits(input, fits, n.url)
	fits = preferLatestStartupBoot(fits, own, integrations.StartupCutoffOf(mockDb))
	if len(fits) == 0 {
		return nil, nil, false, nil
	}

	fits, rollbackHeader, emitHeaderNotice := h.rankHeaderFits(input, live, fits, own, mockDb, n)
	if len(fits) == 0 {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, false, nil
	}

	// For stateful ConsumeCursorSaturate sequences, partition by winning
	// (destination, login-header) group just like strictServeFits so two
	// users sharing a path/body never steal each other's cursors.
	var (
		picked *models.Mock
		commit func()
	)
	if statefulMocks && fits[0].TestModeInfo.Consume == models.ConsumeCursorSaturate {
		chosenRef := fits[0]
		chosenDest := recordedDestination(chosenRef)
		sameGroup := make([]*models.Mock, 0, len(fits))
		for _, m := range fits {
			if sameDestination(recordedDestination(m), chosenDest) && sameLoginHeaderValues(m, chosenRef, n) {
				sameGroup = append(sameGroup, m)
			}
		}
		if len(sameGroup) > 0 {
			fits = sameGroup
		}
	}

	member := func(m *models.Mock) bool {
		if _, ok := candByMock[m]; ok {
			return true
		}
		if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) || string(m.Spec.HTTPReq.Method) != input.method {
			return false
		}
		if !hasEnvRewrites && !mayFitDynamicRoute(livePath, liveQuery, m, n) {
			return false
		}
		diffs := strictDiff(ctx, input, live, m, n)
		if len(diffs) == 0 {
			return false
		}
		opts := baseOpts
		opts.RecordedAt = recordedTimestampOf(m)
		c, ok := evalCandidateDynamicDiffs(ctx, input, livePath, liveRawQuery, liveQuery, m, n, diffs, opts, bindings)
		return ok && c.anyUnclear == isUnclear
	}

	picked, commit, answered = h.strictCursorPick(fits, own, mockDb, statefulMocks, member)
	if answered != nil {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, answered, false, nil
	}

	claimCtx := ctx
	if !provenswitch.On() && (input.method == "GET" || input.method == "HEAD") {
		claimCtx = context.WithValue(ctx, keepForRepeatsKey{}, true)
	}
	served, claimed, err := h.claim(claimCtx, picked, mockDb, nil, nil)
	if err != nil {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, false, err
	}
	if !claimed {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, true, nil
	}
	if n.absent != nil {
		if absentOK := n.absent.AbsentOK(picked); absentOK != nil {
			if keys := excusedAbsentHeadersForStrict(picked, input.header, n.header, n.headerPats, absentOK); len(keys) > 0 {
				n.absent.RecordServedAbsentExcused(picked, keys)
			}
		}
	}
	if n.absentNames != nil {
		if exc := excusedAbsentHeaderNamesForStrict(ctx, picked, input.header, liveHost(input), n.header, n.headerPats, n.absentVerdictFor(picked), n.absentNameOK(), n.effectiveAbsentBucket(ctx)); len(exc) > 0 {
			n.absentNames.RecordExcusedAbsentHeaderNames(picked, exc)
		}
	}
	if commit != nil {
		commit()
	}
	if emitHeaderNotice != nil {
		emitHeaderNotice(served)
	}

	cand := candByMock[picked]
	if bindingStore != nil && len(cand.pairs) > 0 {
		bindingStore.record(testStamp, cand.pairs)
	}
	echoed := 0
	if len(cand.pairs) > 0 {
		served, echoed = applyDynamicEchoes(h.Logger, served, cand.pairs)
	}

	if h.Logger != nil && pairsTracker != nil {
		if isUnclear {
			if pairsTracker.EmitNoticeOnce("dynamicval_unclear") {
				h.Logger.Info("HTTP replay notice: served recording on unclear dynamic request value (reported once per set; values omitted)",
					zap.String("mock", served.Name),
					zap.String("field", cand.unclearField),
					zap.String("reason", cand.unclearReason),
					zap.Strings("fields", cand.fields))
			}
		} else if pairsTracker.EmitNoticeOnce("dynamicval_app_minted") {
			h.Logger.Info("HTTP replay notice: served recording matching app-minted dynamic request values (reported once per set; values omitted)",
				zap.String("mock", served.Name),
				zap.Strings("fields", cand.fields),
				zap.Int("echoedValues", echoed))
		}
	}
	return served, nil, false, nil
}

// strictDynamicRepeatRead answers a repeated READ (GET/HEAD) in default strict
// mode whose request carries app-made dynamic values (e.g. GET /v1/jobs/<uuid>)
// by returning a response-echoed copy of the open test's own last matching
// consumed recording (never writes, never message deliveries, never another
// test's recordings, never when the call's view moved).
func (h *HTTP) strictDynamicRepeatRead(
	ctx context.Context,
	input *req,
	mockDb integrations.MockMemDb,
	n strictNoise,
) *models.Mock {
	if input == nil || mockDb == nil || ctx.Err() != nil {
		return nil
	}
	consumed, oneView := integrations.ConsumedInCallView(mockDb)
	if !oneView {
		return nil
	}
	answered := FilterHTTPMocks(consumed)
	if len(answered) == 0 {
		return nil
	}
	live := liveDestination(ctx, input)
	livePairs := integrations.HeaderPreferencePairsFor(mockDb)
	hasEnvRewrites := envrewrite.Active(ctx)
	baseOpts := integrations.DynamicValOptions(mockDb, time.Time{})
	bindingStore, testStamp, _ := dynamicValBindingsFor(mockDb)
	bindings := bindingStore.snapshot(testStamp)

	var livePath, liveRawQuery string
	var liveQuery url.Values
	if input.url != nil {
		livePath = input.url.Path
		liveRawQuery = input.url.RawQuery
		liveQuery = input.url.Query()
	}

	var appCands, unclearCands []dynamicMatchCandidate
	for _, m := range answered {
		if ctx.Err() != nil {
			return nil
		}
		if m == nil || m.Spec.HTTPReq == nil || m.Spec.HTTPResp == nil ||
			hasVariables(m) || models.IsMessageDelivery(m) ||
			integrations.InBackground(mockDb, m.Name) {
			continue
		}
		if string(m.Spec.HTTPReq.Method) != input.method {
			continue
		}
		if livePairs != nil && isLoginHeaderTakenByOther(input, live, m, livePairs, n) {
			continue
		}
		if !hasEnvRewrites && !mayFitDynamicRoute(livePath, liveQuery, m, n) {
			continue
		}
		diffs := strictDiff(ctx, input, live, m, n)
		if len(diffs) == 0 {
			continue
		}
		// If a recording matched every non-clock field and was rejected solely
		// for a declared clock-rule violation, refuse the call rather than
		// letting a different recording bypass the clock check via unclear
		// matching.
		onlyClockDiffs := true
		for _, f := range diffs {
			if !f.clock {
				onlyClockDiffs = false
				break
			}
		}
		if onlyClockDiffs {
			return nil
		}
		opts := baseOpts
		opts.RecordedAt = recordedTimestampOf(m)
		cand, ok := evalCandidateDynamicDiffs(ctx, input, livePath, liveRawQuery, liveQuery, m, n, diffs, opts, bindings)
		if !ok {
			continue
		}
		if cand.anyUnclear {
			unclearCands = append(unclearCands, cand)
		} else {
			appCands = append(appCands, cand)
		}
	}

	chosen := appCands
	if len(chosen) == 0 {
		chosen = unclearCands
	}
	if len(chosen) == 0 {
		return nil
	}
	maxBound := 0
	for _, c := range chosen {
		if c.boundHits > maxBound {
			maxBound = c.boundHits
		}
	}
	if maxBound > 0 {
		var boundChosen []dynamicMatchCandidate
		for _, c := range chosen {
			if c.boundHits == maxBound {
				boundChosen = append(boundChosen, c)
			}
		}
		if len(boundChosen) > 0 {
			chosen = boundChosen
		}
	}
	for _, requireSameHost := range []bool{true, false} {
		for i := len(chosen) - 1; i >= 0; i-- {
			c := chosen[i]
			sameHost := sameDestination(live, recordedDestination(c.mock))
			if requireSameHost != sameHost {
				continue
			}
			if !c.mock.StatesLifetime() && !sameHost {
				continue
			}
			served := c.mock
			echoed := 0
			if len(c.pairs) > 0 {
				served, echoed = applyDynamicEchoes(h.Logger, c.mock, c.pairs)
			}
			if h.Logger != nil && livePairs != nil {
				if c.anyUnclear {
					if livePairs.EmitNoticeOnce("dynamicval_unclear") {
						h.Logger.Info("HTTP replay notice: served recording on unclear dynamic request value (reported once per set; values omitted)",
							zap.String("mock", served.Name),
							zap.String("field", c.unclearField),
							zap.String("reason", c.unclearReason),
							zap.Strings("fields", c.fields))
					}
				} else if livePairs.EmitNoticeOnce("dynamicval_app_minted") {
					h.Logger.Info("HTTP replay notice: served recording matching app-minted dynamic request values (reported once per set; values omitted)",
						zap.String("mock", served.Name),
						zap.Strings("fields", c.fields),
						zap.Int("echoedValues", echoed))
				}
			}
			return served
		}
	}
	return nil
}

// mayFitDynamicRoute rejects off-route recordings in O(1) before invoking
// strictDiff by checking path segment count, static word/integer route
// segments, and query parameter key sets.
func mayFitDynamicRoute(livePath string, liveQuery url.Values, m *models.Mock, n strictNoise) bool {
	if learnsURL(m) || len(n.url) > 0 || (len(m.Noise) > 0 && hasURLRedaction()) {
		return true
	}
	recPath, recQuery := recordedStrictURL(m)
	if recPath != livePath {
		if strings.Count(recPath, "/") != strings.Count(livePath, "/") {
			return false
		}
		maxStaticDiffs := 0
		if mockMadeWithPIIMasking(m) {
			maxStaticDiffs = 1
		}
		staticDiffs := 0
		recSegs := strings.Split(recPath, "/")
		liveSegs := strings.Split(livePath, "/")
		for i := range recSegs {
			rs, ls := recSegs[i], liveSegs[i]
			if rs == ls {
				continue
			}
			if rs == "" || ls == "" {
				return false
			}
			if isStaticRouteSegment(rs) && isStaticRouteSegment(ls) {
				staticDiffs++
				if staticDiffs > maxStaticDiffs {
					return false
				}
			}
		}
	}
	if len(recQuery) == 0 && len(liveQuery) == 0 {
		return true
	}
	for k := range recQuery {
		if isKeployQueryKey(k) {
			continue
		}
		if _, ok := liveQuery[k]; !ok {
			return false
		}
	}
	for k := range liveQuery {
		if isKeployQueryKey(k) {
			continue
		}
		if _, ok := recQuery[k]; !ok {
			return false
		}
	}
	return true
}

func recordedTimestampOf(m *models.Mock) time.Time {
	if m == nil {
		return time.Time{}
	}
	if !m.Spec.ReqTimestampMock.IsZero() {
		return m.Spec.ReqTimestampMock
	}
	if m.Spec.HTTPReq != nil {
		return m.Spec.HTTPReq.Timestamp
	}
	return time.Time{}
}

func isStaticRouteSegment(s string) bool {
	if len(s) < 20 && isSingleCaseASCIIWord(s) {
		if len(s) >= 8 && isAllHexASCII(s) {
			return false
		}
		return true
	}
	return isShortPlainNumber(s) && !isCompactDateOrMinute(s)
}

func isAllHexASCII(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func isCompactDateOrMinute(s string) bool {
	if !isAllDigits(s) {
		return false
	}
	switch len(s) {
	case 4:
		v, err := strconv.Atoi(s)
		return err == nil && v >= 2000 && v <= 2100
	case 6:
		t, err := time.Parse("200601", s)
		return err == nil && t.Year() >= 2000 && t.Year() <= 2100
	case 8:
		if _, err := time.Parse("20060102", s); err == nil {
			return true
		}
		v, err := strconv.Atoi(s)
		return err == nil && v >= 25000000 && v <= 40000000
	default:
		return false
	}
}

// isSingleCaseASCIIWord reports whether s is a non-empty pure single-case
// ASCII word ([a-z]+ or [A-Z]+ with no digits, underscores, hyphens, or mixed
// case), which is a strict subset of dynamicval's own plain-word refusal.
func isSingleCaseASCIIWord(s string) bool {
	if len(s) == 0 {
		return false
	}
	allLower, allUpper := true, true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			allUpper = false
		} else if c >= 'A' && c <= 'Z' {
			allLower = false
		} else {
			return false
		}
	}
	return allLower || allUpper
}

// isLabelWord reports whether s is a non-empty ASCII label/key name
// ([a-zA-Z_-]+ with at least one letter), used ONLY when stripping matching
// affix labels (e.g. "app_events_", "_orders") or splitting "key=value" pairs.
func isLabelWord(s string) bool {
	if len(s) == 0 {
		return false
	}
	hasLetter := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			hasLetter = true
			continue
		}
		if c == '-' || c == '_' {
			continue
		}
		return false
	}
	return hasLetter
}

func isShortPlainNumber(s string) bool {
	if len(s) == 0 || len(s) >= 10 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// singleFitNoDynamicHeaderRankWork reports whether every non-meaning header
// (including login headers such as Authorization, Cookie, and X-Api-Key) is
// byte-equal between live and rec, so authenticated REST APIs with a steady
// token take the O(1) fast path while differing login headers still run
// rankHeaderFits.
func singleFitNoDynamicHeaderRankWork(live map[string][]string, rec map[string]string, n strictNoise) bool {
	for hk, rv := range rec {
		lk := strings.ToLower(hk)
		if lk == "host" || lk == "content-length" || strings.HasPrefix(lk, "keploy") || n.header[lk] || models.IsRequestMeaningHeader(lk) || isNonRankingHeader(lk) {
			continue
		}
		lvs := live[hk]
		if len(lvs) == 0 {
			for lhk, vs := range live {
				if strings.EqualFold(lhk, hk) {
					lvs = vs
					break
				}
			}
		}
		if len(lvs) != 1 || lvs[0] != rv {
			return false
		}
	}
	for hk := range live {
		lk := strings.ToLower(hk)
		if lk == "host" || lk == "content-length" || strings.HasPrefix(lk, "keploy") || n.header[lk] || models.IsRequestMeaningHeader(lk) || isNonRankingHeader(lk) {
			continue
		}
		if _, exact := rec[hk]; exact {
			continue
		}
		if !outsideHasHeaderKeyCI(rec, lk) {
			return false
		}
	}
	return true
}

func isPHCPasswordHash(s string) bool {
	return strings.HasPrefix(s, "$argon2") ||
		strings.HasPrefix(s, "$2a$") ||
		strings.HasPrefix(s, "$2b$") ||
		strings.HasPrefix(s, "$2y$") ||
		strings.HasPrefix(s, "$scrypt$") ||
		strings.HasPrefix(s, "$pbkdf2") ||
		(strings.HasPrefix(s, "pbkdf2_") && strings.Count(s, "$") >= 3)
}

func isJWTLike(s string) bool {
	return strings.HasPrefix(s, "eyJ") && strings.Count(s, ".") == 2
}

// isTimestampLikeString recognizes Unix epochs (integer and fractional
// seconds), ISO dates/compact timestamps, SQL space-separated timestamps, and
// HTTP/RFC3339 dates using O(1) prefix and separator guards so non-date
// strings reject without calling time.Parse.
func isTimestampLikeString(s string) bool {
	n := len(s)
	if n < 8 || n > 40 {
		return false
	}
	if isAllDigits(s) {
		// 10/13/16/19-digit Unix epochs (seconds/ms/us/ns).
		return (n == 10 || n == 13 || n == 16 || n == 19) && (s[0] == '1' || s[0] == '2')
	}
	if dot := strings.IndexByte(s, '.'); dot == 10 && (s[0] == '1' || s[0] == '2') &&
		isAllDigits(s[:dot]) && n > dot+1 && n-dot-1 <= 9 && isAllDigits(s[dot+1:]) {
		return true
	}
	if n == 10 && s[4] == '-' && s[7] == '-' {
		_, err := time.Parse("2006-01-02", s)
		return err == nil
	}
	if n == 16 && s[8] == 'T' && s[15] == 'Z' {
		_, err := time.Parse("20060102T150405Z", s)
		return err == nil
	}
	if n < 19 || !strings.ContainsRune(s, ':') || !strings.ContainsAny(s, " T") {
		return false
	}
	for _, layout := range []string{
		time.RFC3339,
		time.RFC3339Nano,
		"2006-01-02 15:04:05",
		"2006-01-02 15:04:05.999999999",
		time.RFC1123,
		time.RFC1123Z,
		time.RFC850,
		time.ANSIC,
	} {
		if _, err := time.Parse(layout, s); err == nil {
			return true
		}
	}
	return false
}

func isAllDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isRedactedPlaceholderValue reports whether recVal itself contains an
// obfuscator placeholder pattern listed in mockNoise, so redacted request
// placeholders on the differing field itself are never excused as unclear while
// an already-excused redacted header (e.g. Authorization) never disables
// unclear matching for other body fields.
func isRedactedPlaceholderValue(recVal string, mockNoise []string) bool {
	if recVal == "" || len(mockNoise) == 0 {
		return false
	}
	for _, pat := range mockNoise {
		lit := strings.TrimSuffix(strings.TrimPrefix(pat, "^"), "$")
		if lit != "" && strings.Contains(recVal, lit) {
			return true
		}
	}
	return false
}

func isKeployQueryKey(k string) bool {
	return strings.HasPrefix(strings.ToLower(k), "keploy")
}

func shouldEchoDynamicKind(fieldPath string, kind dynamicval.Kind) bool {
	switch kind {
	case dynamicval.KindNone,
		dynamicval.KindTimestamp,
		dynamicval.KindCredentialHeader,
		dynamicval.KindJWT:
		return false
	}
	return !dynamicval.IsCredentialFieldName(fieldPath)
}

type dynamicEvalState struct {
	ctx              context.Context
	allowUnclear     bool
	inPairProbe      bool
	redactedNoise    []string
	piiMaskSlotsLeft int
	inNestedText     bool
	nestedJSONDepth  int
	fields           []string
	recVals          []string
	pairs            []dynamicEchoPair
	seenPair         map[string]bool
	boundHits        int
	anyLiveBound     bool
	anyUnclear       bool
	unclearField     string
	unclearReason    string
}

func (s *dynamicEvalState) addPair(recVal, liveVal string) {
	s.addPairWithBind(recVal, liveVal, true)
}

func (s *dynamicEvalState) addEchoOnlyPair(recVal, liveVal string) {
	s.addPairWithBind(recVal, liveVal, false)
}

func (s *dynamicEvalState) addPairWithBind(recVal, liveVal string, bind bool) {
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return
	}
	if s.seenPair == nil {
		s.seenPair = make(map[string]bool, 4)
	}
	key := recVal + "\x00" + liveVal
	if !s.seenPair[key] {
		s.seenPair[key] = true
		s.pairs = append(s.pairs, dynamicEchoPair{recorded: recVal, live: liveVal, noBind: !bind})
	} else if bind {
		for i := range s.pairs {
			if s.pairs[i].recorded == recVal && s.pairs[i].live == liveVal {
				s.pairs[i].noBind = false
				break
			}
		}
	}
}

func (s *dynamicEvalState) addField(path, recVal string) {
	s.fields = append(s.fields, path)
	s.recVals = append(s.recVals, recVal)
}

func (s *dynamicEvalState) noteUnclear(field, reason string) {
	s.anyUnclear = true
	if s.unclearField == "" {
		s.unclearField = field
		s.unclearReason = reason
	}
}

// evalValuePair evaluates a single (recVal, liveVal) pair against per-test
// bindings first, then dynamicval.MatchFieldValueVerdict and MatchURL.
func (s *dynamicEvalState) evalValuePair(fieldPath, recVal, liveVal string, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return false
	}
	bound, conflict := bindings.lookup(recVal, liveVal)
	if conflict {
		return false
	}
	if bindings.hasLive(liveVal) {
		s.anyLiveBound = true
	}
	if bound {
		s.boundHits++
		if !dynamicval.IsCredentialFieldName(fieldPath) {
			s.addPair(recVal, liveVal)
		}
		s.addField(fieldPath, recVal)
		return true
	}
	if strings.HasPrefix(recVal, "http://") || strings.HasPrefix(recVal, "https://") ||
		strings.HasPrefix(liveVal, "http://") || strings.HasPrefix(liveVal, "https://") {
		return s.evalURLValue(fieldPath, recVal, liveVal, opts, bindings)
	}
	// Inside an unordered list/key pair probe, hitting dynamicval's value
	// length cap means the pair check could not complete -> no pair.
	if s.inPairProbe && (len(recVal) > dynamicval.MaxJWTLen || len(liveVal) > dynamicval.MaxJWTLen) {
		return false
	}
	switch evalCalendarDatePair(recVal, liveVal, opts) {
	case calMatched:
		if isKnownCalendarName(recVal, liveVal, opts) {
			return false
		}
		if opts.IndexIncomplete || (opts.WasAnsweredBefore != nil && !opts.RecordedAt.IsZero() && opts.WasAnsweredBefore(recVal, opts.RecordedAt)) {
			if !s.allowUnclear {
				return false
			}
			s.noteUnclear(fieldPath, "calendar date value")
		}
		s.addField(fieldPath, recVal)
		return true
	case calSameDistance:
		if !s.allowUnclear || isKnownCalendarName(recVal, liveVal, opts) {
			return false
		}
		s.noteUnclear(fieldPath, "date with same distance to clock")
		s.addField(fieldPath, recVal)
		return true
	case calMismatch:
		return false
	}
	verdict, kind, reason := dynamicval.MatchFieldValueVerdict(fieldPath, recVal, liveVal, opts)
	switch verdict {
	case dynamicval.VerdictAppMinted:
		if shouldEchoDynamicKind(fieldPath, kind) {
			s.addPair(recVal, liveVal)
		}
		s.addField(fieldPath, recVal)
		return true
	case dynamicval.VerdictUnclear:
		// Structure rule 1: JSON vs plain text is a structure mismatch and is
		// always refused; stringified JSON on BOTH sides unwraps up to depth 4
		// so object/array structure and leaf fields are validated strictly.
		trimmedRec, trimmedLive := strings.TrimSpace(recVal), strings.TrimSpace(liveVal)
		recLooksJSON := strings.HasPrefix(trimmedRec, "{") || strings.HasPrefix(trimmedRec, "[")
		liveLooksJSON := strings.HasPrefix(trimmedLive, "{") || strings.HasPrefix(trimmedLive, "[")
		if recLooksJSON || liveLooksJSON {
			if s.nestedJSONDepth < 4 {
				rv, rok := decodeJSONDoc([]byte(trimmedRec))
				lv, lok := decodeJSONDoc([]byte(trimmedLive))
				if rok != lok {
					return false
				}
				if rok && lok {
					s.nestedJSONDepth++
					matchedAny := false
					ok := s.evalJSONValues(fieldPath, "", false, rv, lv, nil, opts, bindings, &matchedAny)
					s.nestedJSONDepth--
					return ok && matchedAny
				}
			} else if s.inPairProbe {
				// Hitting the nested-JSON depth cap inside a pair check means
				// the elements were not fully compared -> no pair.
				return false
			}
		}
		// Structure rule 2: redacted placeholder on the differing field itself
		// or unclear disabled on this evaluation pass stays refused.
		if !s.allowUnclear || isRedactedPlaceholderValue(recVal, s.redactedNoise) {
			return false
		}
		// Structure rule 3: multi-token/HTML text carrying embedded URLs
		// validates each embedded URL structure (scheme/host/query params)
		// via evalTokenizedText -> evalURLValue.
		if !s.inNestedText &&
			(strings.Contains(recVal, "http://") || strings.Contains(recVal, "https://")) &&
			(strings.Contains(liveVal, "http://") || strings.Contains(liveVal, "https://")) &&
			strings.ContainsAny(recVal, " \t\r\n<>\"'") && strings.ContainsAny(liveVal, " \t\r\n<>\"'") {
			if len(recVal) > maxDynamicTextBytes || len(liveVal) > maxDynamicTextBytes {
				if s.inPairProbe {
					return false
				}
			} else {
				s.inNestedText = true
				ok := s.evalTokenizedText(fieldPath, recVal, liveVal, opts, bindings)
				s.inNestedText = false
				return ok
			}
		}
		// Trust dynamicval's VerdictUnclear directly (no custom post-dynamicval
		// value filter): serve with one per-set notice. Never record UNCLEAR
		// pairs into per-test bindings so look-alike calls (e.g. "1ms"->"2ms"
		// then "1ms"->"3ms") never conflict; only long (>=12-byte) non-secret
		// unclear tokens may echo on whole-token boundaries.
		s.noteUnclear(fieldPath, reason)
		if len(recVal) >= 12 &&
			!dynamicval.IsCredentialFieldName(fieldPath) &&
			!isTimestampLikeString(recVal) &&
			!isJWTLike(recVal) &&
			!isPHCPasswordHash(recVal) {
			s.addEchoOnlyPair(recVal, liveVal)
		}
		s.addField(fieldPath, recVal)
		return true
	default:
		// Never override dynamicval's VerdictDifferent (which catches Rule-1
		// known server-answer tokens up to 256 KiB, plain-word diffs, and
		// business number diffs).
		return false
	}
}

func evalCandidateDynamicDiffs(
	ctx context.Context,
	input *req,
	livePath, liveRawQuery string,
	liveQuery url.Values,
	m *models.Mock,
	n strictNoise,
	diffs []strictField,
	opts dynamicval.Options,
	bindings dynamicBindingSnapshot,
) (dynamicMatchCandidate, bool) {
	piiSlots := 0
	if mockMadeWithPIIMasking(m) {
		piiSlots = 1
	}
	st := dynamicEvalState{ctx: ctx, allowUnclear: true, redactedNoise: m.Noise, piiMaskSlotsLeft: piiSlots}
	var queryDiffs []strictField
	var bodyDiffs []strictField
	needRawBodyEval := false

	for _, f := range diffs {
		// Never bypass user keploy.yml pattern refusals, learned clock
		// refusals, semantic/SigV4/RequestMeaningHeader refusals, missing or
		// extra headers, or type changes. Added/removed JSON body keys route to
		// evalRawBody so equal-count dynamic object keys (e.g. map keyed by
		// fresh UUIDs) can match while missing/extra or static-renamed keys
		// remain strictly refused.
		if f.pattern != nil || f.clock || f.why != "" {
			return dynamicMatchCandidate{}, false
		}
		path := f.diff.Path
		if f.diff.Kind != models.DiffKindValueChanged {
			if (f.diff.Kind == models.DiffKindMissingInLive || f.diff.Kind == models.DiffKindMissingInMock) && strings.HasPrefix(path, "body.") {
				needRawBodyEval = true
				continue
			}
			return dynamicMatchCandidate{}, false
		}
		switch {
		case path == "method" || path == "destination" || path == "host" || path == "container":
			return dynamicMatchCandidate{}, false
		case strings.HasPrefix(path, "header."):
			// Under the shared header rule, only RequestMeaningHeaders and
			// guarded headers emit strictDiff entries; never bypass them.
			return dynamicMatchCandidate{}, false
		case path == "path":
			recPath, _ := recordedStrictURL(m)
			k := newStrictKnown(m, n, nil)
			k.envCtx = ctx
			if !st.evalPathSegmentsWithKnown(ctx, recPath, livePath, &k, opts, bindings) {
				return dynamicMatchCandidate{}, false
			}
		case strings.HasPrefix(path, "query."):
			queryDiffs = append(queryDiffs, f)
		case path == "body":
			needRawBodyEval = true
		case strings.HasPrefix(path, "body."):
			if f.diff.Expected == "" && f.diff.Actual == "" {
				needRawBodyEval = true
			} else {
				bodyDiffs = append(bodyDiffs, f)
			}
		default:
			return dynamicMatchCandidate{}, false
		}
	}

	if len(queryDiffs) > 0 {
		if !st.evalQueryDiffs(m, liveRawQuery, liveQuery, queryDiffs, n.url, opts, bindings) {
			return dynamicMatchCandidate{}, false
		}
	}

	// Always validate already-decoded bodyDiffs BEFORE any raw-body fallback
	// so a decoded business-value refusal (e.g. amount: 100 -> 999 on a > 1 MiB
	// JSON body that also has an array diff) is never discarded. When
	// needRawBodyEval is also true, pre-validate bodyDiffs on a scratch copy so
	// fields and boundHits are not double-counted when evalRawBody runs.
	if len(bodyDiffs) > 0 {
		target := &st
		var scratch dynamicEvalState
		if needRawBodyEval {
			scratch = dynamicEvalState{ctx: st.ctx, allowUnclear: st.allowUnclear, redactedNoise: st.redactedNoise}
			target = &scratch
		}
		for _, f := range bodyDiffs {
			if strings.HasSuffix(f.diff.Expected, " elements") && strings.HasSuffix(f.diff.Actual, " elements") {
				return dynamicMatchCandidate{}, false
			}
			if strings.HasSuffix(f.diff.Path, ".path") && strings.HasPrefix(f.diff.Expected, "/") && strings.HasPrefix(f.diff.Actual, "/") {
				if !target.evalPathSegments(ctx, f.diff.Expected, f.diff.Actual, opts, bindings) {
					return dynamicMatchCandidate{}, false
				}
				continue
			}
			if !target.evalValuePair(f.diff.Path, f.diff.Expected, f.diff.Actual, opts, bindings) {
				return dynamicMatchCandidate{}, false
			}
		}
	}

	if needRawBodyEval {
		k := newStrictKnown(m, n, nil)
		k.envCtx = ctx
		if !st.evalRawBody(m.Spec.HTTPReq, input, &k, opts, bindings) {
			return dynamicMatchCandidate{}, false
		}
	}

	if len(st.fields) == 0 {
		return dynamicMatchCandidate{}, false
	}
	return dynamicMatchCandidate{
		mock:          m,
		fields:        st.fields,
		recVals:       st.recVals,
		pairs:         st.pairs,
		boundHits:     st.boundHits,
		anyLiveBound:  st.anyLiveBound,
		anyUnclear:    st.anyUnclear,
		unclearField:  st.unclearField,
		unclearReason: st.unclearReason,
	}, true
}

func recordedRawQuery(r *models.HTTPReq) string {
	if r == nil {
		return ""
	}
	if u, err := parseRecordedURL(r.URL); err == nil && u.RawQuery != "" {
		return u.RawQuery
	}
	if len(r.URLParams) > 0 {
		q := make(url.Values, len(r.URLParams))
		for k, v := range r.URLParams {
			q[k] = strings.Split(v, ", ")
		}
		return q.Encode()
	}
	return ""
}

func hasPresignedQueryParams(q url.Values) bool {
	hasAmzSig, hasAmzMeta := false, false
	hasGoogSig, hasGoogMeta := false, false
	hasSasSig, hasSasMeta := false, false
	for k := range q {
		switch strings.ToLower(k) {
		case "x-amz-signature":
			hasAmzSig = true
		case "x-amz-date", "x-amz-credential":
			hasAmzMeta = true
		case "x-goog-signature":
			hasGoogSig = true
		case "x-goog-date", "x-goog-credential":
			hasGoogMeta = true
		case "sig":
			hasSasSig = true
		case "se", "st", "sv", "sp":
			hasSasMeta = true
		}
	}
	return (hasAmzSig && hasAmzMeta) || (hasGoogSig && hasGoogMeta) || (hasSasSig && hasSasMeta)
}

func isPresignedQueryParamPath(fieldPath string) bool {
	switch strings.ToLower(fieldPath) {
	case "query.x-amz-signature",
		"query.x-amz-date",
		"query.x-amz-credential",
		"query.x-amz-security-token",
		"query.x-goog-signature",
		"query.x-goog-date",
		"query.x-goog-credential",
		"query.sig",
		"query.se",
		"query.st":
		return true
	}
	return strings.HasPrefix(strings.ToLower(fieldPath), "query.x-amz-credential.")
}

func (s *dynamicEvalState) evalQueryDiffs(
	m *models.Mock,
	liveRawQuery string,
	liveQuery url.Values,
	queryDiffs []strictField,
	urlNoise []*regexp.Regexp,
	opts dynamicval.Options,
	bindings dynamicBindingSnapshot,
) bool {
	recRaw := recordedRawQuery(m.Spec.HTTPReq)
	liveRaw := liveRawQuery
	if liveRaw == "" && len(liveQuery) > 0 {
		liveRaw = liveQuery.Encode()
	}
	// Refuse a lone signing signature (AWS X-Amz-Signature, GCS X-Goog-Signature,
	// or Azure SAS sig) without accompanying signing parameters.
	hasSigParam := false
	hasSigningPair := hasPresignedQueryParams(liveQuery)
	for _, f := range queryDiffs {
		lp := strings.ToLower(f.diff.Path)
		if lp == "query.x-amz-signature" || lp == "query.x-goog-signature" || lp == "query.sig" {
			hasSigParam = true
			break
		}
	}
	if hasSigParam && !hasSigningPair {
		return false
	}
	// Invoke dynamicval.MatchQuery only when the query actually carries
	// presigned signing parameters (AWS SigV4, GCS X-Goog-*, Azure SAS).
	// When presigned parameters are present and MatchQuery rejects the query
	// (e.g. structural region/skoid/expires mismatch), refuse immediately rather
	// than falling through to per-field evaluation. Non-presigned queries go
	// through per-field evalValuePair so per-test bindings are enforced and
	// timestamps/JWTs are never echoed.
	if recRaw != "" && liveRaw != "" && hasPresignedQueryParams(liveQuery) {
		if kind, ok := dynamicval.MatchQuery(recRaw, liveRaw, opts); ok && kind != dynamicval.KindNone {
			for _, f := range queryDiffs {
				if isPresignedQueryParamPath(f.diff.Path) {
					s.addField(f.diff.Path, f.diff.Expected)
					continue
				}
				if !s.evalValuePair(f.diff.Path, f.diff.Expected, f.diff.Actual, opts, bindings) {
					return false
				}
			}
			return true
		}
		return false
	}
	_, recQuery := recordedStrictURL(m)
	for _, f := range queryDiffs {
		lp := strings.ToLower(f.diff.Path)
		if lp == "query.x-amz-signature" ||
			strings.HasPrefix(lp, "query.x-amz-credential.") ||
			lp == "query.x-amz-credential" ||
			lp == "query.x-amz-expires" ||
			lp == "query.x-amz-algorithm" ||
			lp == "query.x-amz-signedheaders" ||
			lp == "query.x-goog-signature" ||
			strings.HasPrefix(lp, "query.x-goog-credential.") ||
			lp == "query.x-goog-credential" ||
			lp == "query.x-goog-expires" ||
			lp == "query.x-goog-algorithm" ||
			lp == "query.x-goog-signedheaders" ||
			lp == "query.sig" ||
			lp == "query.skoid" ||
			lp == "query.sktid" {
			// A lone signing signature or structural presigned credential/expires
			// mismatch must never bypass signature verification.
			return false
		}
		qKey := strings.TrimPrefix(f.diff.Path, "query.")
		recVals := recQuery[qKey]
		liveVals := liveQuery[qKey]
		if len(recVals) > 0 || len(liveVals) > 0 {
			if len(recVals) != len(liveVals) {
				return false
			}
			if len(recVals) > 1 {
				if !s.evalMultiValueQueryParam(f.diff.Path, recVals, liveVals, urlNoise, opts, bindings) {
					return false
				}
				continue
			}
		}
		if urlNoiseClassMismatch(urlNoise, f.diff.Expected, f.diff.Actual) {
			return false
		}
		if !s.evalValuePair(f.diff.Path, f.diff.Expected, f.diff.Actual, opts, bindings) {
			if len(queryDiffs) == 1 && s.piiMaskSlotsLeft > 0 && !hasSigParam && f.diff.Expected != "" && f.diff.Actual != "" && len(liveQuery[qKey]) == 1 {
				s.piiMaskSlotsLeft--
				s.noteUnclear(f.diff.Path, "PII-masked query parameter differs")
				s.addField(f.diff.Path, f.diff.Expected)
				continue
			}
			return false
		}
	}
	return true
}

// urlNoiseClassMismatch reports whether any user-configured URL regex noise
// entry matches one side of a differing URL segment or query value and not the
// other (e.g. recorded ord_<hex> vs live inv_<hex> or cus_<tok>), ensuring
// dynamic matching never widens past explicit keploy.yml URL noise classes.
func urlNoiseClassMismatch(urlNoise []*regexp.Regexp, recVal, liveVal string) bool {
	if len(urlNoise) == 0 || recVal == liveVal {
		return false
	}
	for _, re := range urlNoise {
		if re == nil {
			continue
		}
		if re.MatchString(recVal) != re.MatchString(liveVal) {
			return true
		}
	}
	return false
}

// evalMultiValueQueryParam validates repeated query parameter slices strictly:
// exact multiset cancellation first (preserving duplicate counts so id=1,1,2 vs
// id=1,2,2 reduces to 1 vs 2 and is refused), then per-element dynamic check on
// the remaining unmatched values.
func (s *dynamicEvalState) evalMultiValueQueryParam(
	fieldPath string,
	recVals, liveVals []string,
	urlNoise []*regexp.Regexp,
	opts dynamicval.Options,
	bindings dynamicBindingSnapshot,
) bool {
	if len(recVals) != len(liveVals) {
		return false
	}
	liveCount := make(map[string]int, len(liveVals))
	for _, v := range liveVals {
		liveCount[v]++
	}
	recRem := make([]string, 0, len(recVals))
	for _, rv := range recVals {
		if liveCount[rv] > 0 {
			liveCount[rv]--
			continue
		}
		recRem = append(recRem, rv)
	}
	recCount := make(map[string]int, len(recVals))
	for _, v := range recVals {
		recCount[v]++
	}
	liveRem := make([]string, 0, len(liveVals))
	for _, lv := range liveVals {
		if recCount[lv] > 0 {
			recCount[lv]--
			continue
		}
		liveRem = append(liveRem, lv)
	}
	if len(recRem) == 0 || len(recRem) != len(liveRem) {
		return len(recRem) == 0 && len(liveRem) == 0
	}
	if len(recRem) == 1 {
		if urlNoiseClassMismatch(urlNoise, recRem[0], liveRem[0]) {
			return false
		}
		if sameURLNoiseClass(urlNoise, recRem[0], liveRem[0]) {
			s.addField(fieldPath, recRem[0])
			return true
		}
		if isPlainWordForListPairing(recRem[0]) || isPlainWordForListPairing(liveRem[0]) {
			return false
		}
		return s.evalValuePair(fieldPath, recRem[0], liveRem[0], opts, bindings)
	}
	canceled := func() bool { return s.ctx != nil && s.ctx.Err() != nil }
	matchedEdges, ok := matchBipartiteOutcomes(len(recRem), len(liveRem), func(ri, lj int) dynMatchOutcome {
		if urlNoiseClassMismatch(urlNoise, recRem[ri], liveRem[lj]) {
			return dynMatchOutcome{}
		}
		if sameURLNoiseClass(urlNoise, recRem[ri], liveRem[lj]) {
			return dynMatchOutcome{matched: true, liveIdx: lj, dynDiffs: 1}
		}
		if isPlainWordForListPairing(recRem[ri]) || isPlainWordForListPairing(liveRem[lj]) {
			return dynMatchOutcome{}
		}
		probe := &dynamicEvalState{
			ctx:             s.ctx,
			allowUnclear:    s.allowUnclear,
			inPairProbe:     true,
			redactedNoise:   s.redactedNoise,
			inNestedText:    s.inNestedText,
			nestedJSONDepth: s.nestedJSONDepth,
		}
		if !probe.evalValuePair(fieldPath, recRem[ri], liveRem[lj], opts, bindings) {
			return dynMatchOutcome{}
		}
		return dynMatchOutcome{
			matched:        true,
			liveIdx:        lj,
			rememberedHits: probe.boundHits,
			anyUnclear:     probe.anyUnclear,
			dynDiffs:       len(probe.fields),
		}
	}, canceled)
	if !ok {
		return false
	}
	for ri := range recRem {
		lj := matchedEdges[ri].liveIdx
		if sameURLNoiseClass(urlNoise, recRem[ri], liveRem[lj]) {
			s.addField(fieldPath, recRem[ri])
			continue
		}
		if !s.evalValuePair(fieldPath, recRem[ri], liveRem[lj], opts, bindings) {
			return false
		}
	}
	return true
}

func sameURLNoiseClass(urlNoise []*regexp.Regexp, recVal, liveVal string) bool {
	if len(urlNoise) == 0 || recVal == liveVal {
		return false
	}
	for _, re := range urlNoise {
		if re != nil && re.MatchString(recVal) && re.MatchString(liveVal) {
			return true
		}
	}
	return false
}

func (s *dynamicEvalState) evalPathSegments(ctx context.Context, recPath, livePath string, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	return s.evalPathSegmentsWithKnown(ctx, recPath, livePath, nil, opts, bindings)
}

func (s *dynamicEvalState) evalPathSegmentsWithKnown(ctx context.Context, recPath, livePath string, k *strictKnown, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	recSegs := strings.Split(recPath, "/")
	liveSegs := strings.Split(livePath, "/")
	if len(recSegs) != len(liveSegs) {
		return false
	}
	var recURLPath, liveURLPath urlPath
	var read pathReadings
	if k != nil {
		recURLPath = k.urlPathOf(recPath)
		liveURLPath = k.urlPathOf(livePath)
		read = k.pathReadings(recURLPath)
	}
	if k != nil && urlNoiseClassMismatch(k.n.url, recPath, livePath) {
		return false
	}
	// Count total differing path segments first so PII-masked single-slot
	// tolerance only ever applies when at most one path segment differs
	// (matching strict_masked_path.go's single-segment rule).
	totalPathDiffs := 0
	for i := range recSegs {
		if recSegs[i] != liveSegs[i] {
			totalPathDiffs++
		}
	}
	matchedAny := false
	segIdx := -1
	for i := range recSegs {
		if recSegs[i] != "" {
			segIdx++
		}
		if recSegs[i] == liveSegs[i] {
			continue
		}
		if recSegs[i] == "" || liveSegs[i] == "" {
			return false
		}
		if _, envOK := envrewrite.MatchValue(ctx, recSegs[i], liveSegs[i]); envOK {
			continue
		}
		if k != nil && len(k.clocks) == 0 && segIdx >= 0 && segIdx < len(recURLPath.segs) && segIdx < len(liveURLPath.segs) {
			if k.segmentMayDiffer(segIdx, recURLPath, liveURLPath, read) {
				continue
			}
		}
		if k != nil && urlNoiseClassMismatch(k.n.url, recSegs[i], liveSegs[i]) {
			return false
		}
		if !s.evalDynamicSegmentCore("path", recSegs[i], liveSegs[i], opts, bindings, k != nil) {
			if k != nil && totalPathDiffs == 1 && s.piiMaskSlotsLeft > 0 && !hasDifferingFileExtension(recSegs[i], liveSegs[i]) {
				s.piiMaskSlotsLeft--
				s.noteUnclear("path", "PII-masked path segment differs")
				s.addField("path", recSegs[i])
				matchedAny = true
				continue
			}
			return false
		}
		matchedAny = true
	}
	return matchedAny
}

// evalDynamicSegment matches a single path segment or filename, supporting both
// whole-segment dynamic values (/orders/<uuid>) and app-minted parts embedded
// with matching extension or prefix (/s3/<uuid>.txt, /sessions/sess:<token>,
// /logs/2026-12-24.json).
func (s *dynamicEvalState) evalDynamicSegment(fieldPath, recSeg, liveSeg string, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	return s.evalDynamicSegmentCore(fieldPath, recSeg, liveSeg, opts, bindings, false)
}

func (s *dynamicEvalState) evalDynamicNameSegment(fieldPath, recSeg, liveSeg string, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	return s.evalDynamicSegmentCore(fieldPath, recSeg, liveSeg, opts, bindings, true)
}

func (s *dynamicEvalState) evalDynamicSegmentCore(fieldPath, recSeg, liveSeg string, opts dynamicval.Options, bindings dynamicBindingSnapshot, strictNameDigits bool) bool {
	if bound, conflict := bindings.lookup(recSeg, liveSeg); conflict {
		return false
	} else if bound {
		s.boundHits++
		s.anyLiveBound = true
		if !dynamicval.IsCredentialFieldName(fieldPath) {
			s.addPair(recSeg, liveSeg)
		}
		s.addField(fieldPath, recSeg)
		return true
	}
	if strings.HasPrefix(recSeg, "http://") || strings.HasPrefix(recSeg, "https://") ||
		strings.HasPrefix(liveSeg, "http://") || strings.HasPrefix(liveSeg, "https://") {
		return s.evalURLValue(fieldPath, recSeg, liveSeg, opts, bindings)
	}
	if hasDifferingFileExtension(recSeg, liveSeg) {
		return false
	}
	// A static plain word segment (e.g. "x") never matches a timestamp segment
	// (e.g. "2026-10-26T15:50:36Z") in a URL path or name.
	if (isSingleCaseASCIIWord(recSeg) && isTimestampLikeString(liveSeg)) ||
		(isSingleCaseASCIIWord(liveSeg) && isTimestampLikeString(recSeg)) {
		return false
	}
	// Evaluate calendar month (YYYY_MM, YYYY-MM, YYYYMM) or year (YYYY) embedded
	// in a path segment or JSON object key: accept as app-minted ONLY when the
	// recorded token equals the recording's own month/year and the live token
	// equals the current month/year (and neither side came from an earlier server
	// answer); refuse immediately when both sides carry calendar month/year tokens
	// that do not match the recording and current calendar dates.
	switch evalCalendarMonthOrYearName(recSeg, liveSeg, opts.RecordedAt, opts.Now) {
	case calMatched:
		if isKnownCalendarName(recSeg, liveSeg, opts) {
			return false
		}
		s.addField(fieldPath, recSeg)
		return true
	case calSameDistance:
		if !s.allowUnclear || isKnownCalendarName(recSeg, liveSeg, opts) {
			return false
		}
		s.noteUnclear(fieldPath, "calendar period with same distance to clock")
		s.addField(fieldPath, recSeg)
		return true
	case calMismatch:
		return false
	}
	switch evalCalendarDatePair(recSeg, liveSeg, opts) {
	case calMatched:
		if isKnownCalendarName(recSeg, liveSeg, opts) {
			return false
		}
		if opts.IndexIncomplete || (opts.WasAnsweredBefore != nil && !opts.RecordedAt.IsZero() && opts.WasAnsweredBefore(recSeg, opts.RecordedAt)) {
			if !s.allowUnclear {
				return false
			}
			s.noteUnclear(fieldPath, "calendar date segment")
		}
		s.addField(fieldPath, recSeg)
		return true
	case calSameDistance:
		if !s.allowUnclear || isKnownCalendarName(recSeg, liveSeg, opts) {
			return false
		}
		s.noteUnclear(fieldPath, "date with same distance to clock")
		s.addField(fieldPath, recSeg)
		return true
	case calMismatch:
		return false
	}
	// Always ask dynamicval about the FULL segment first so Rule 1 known-value
	// and earlier-answer refusals apply to prefixed non-UUID tokens and plain
	// words/numbers are refused before any affix stripping. Only promote
	// VerdictUnclear -> VerdictAppMinted via matching affix stripping (e.g.
	// /s3/<uuid>.zip, /logs/2026-12-24.json, /tables/app_events_20261224),
	// never turning VerdictDifferent into a serve or VerdictUnclear into a
	// false refusal.
	fullOpts := opts
	fullOpts.FieldName = fieldPath
	fullVerdict, _, fullReason := dynamicval.MatchValueVerdict(recSeg, liveSeg, fullOpts)
	if fullVerdict == dynamicval.VerdictDifferent {
		return false
	}
	if fullVerdict == dynamicval.VerdictUnclear {
		// Check plain-word refusal on the extension-only stripped stem BEFORE
		// stripping alphabetic prefixes (so a.txt vs other-a.txt is refused
		// while tmp_123456.json vs tmp_654321.json stays unclear and serves
		// with one notice).
		recStem, liveStem, extStripped := stripMatchingFileExtensions(recSeg, liveSeg)
		if extStripped && recStem != "" && liveStem != "" && recStem != liveStem {
			if stemVerdict, _, _ := dynamicval.MatchValueVerdict(recStem, liveStem, fullOpts); stemVerdict == dynamicval.VerdictDifferent {
				return false
			}
		}
		recCore, liveCore, stripped := stripMatchingSegmentAffixes(recSeg, liveSeg)
		if stripped && recCore != "" && liveCore != "" && recCore != liveCore {
			if _, conflict := bindings.lookup(recCore, liveCore); conflict {
				return false
			}
			switch evalCalendarDatePair(recCore, liveCore, opts) {
			case calMatched:
				if isKnownCalendarName(recCore, liveCore, opts) || isKnownCalendarName(recSeg, liveSeg, opts) {
					return false
				}
				s.addField(fieldPath, recSeg)
				return true
			case calSameDistance:
				if strictNameDigits {
					// Prefixed path/key names with a non-today full date (e.g.
					// logs_2026-11-15 -> logs_2026-12-15) must not match as a
					// calendar month/date shift; fall through to name checks.
					break
				}
				if !s.allowUnclear || isKnownCalendarName(recCore, liveCore, opts) || isKnownCalendarName(recSeg, liveSeg, opts) {
					return false
				}
				s.noteUnclear(fieldPath, "date with same distance to clock")
				s.addField(fieldPath, recSeg)
				return true
			case calMismatch:
				return false
			}
			coreVerdict, _, _ := dynamicval.MatchValueVerdict(recCore, liveCore, fullOpts)
			if coreVerdict == dynamicval.VerdictAppMinted {
				pairsBefore := len(s.pairs)
				if !s.evalValuePair(fieldPath, recCore, liveCore, opts, bindings) {
					return false
				}
				if len(s.pairs) > pairsBefore && !dynamicval.IsCredentialFieldName(fieldPath) {
					s.addPair(recSeg, liveSeg)
				}
				return true
			}
		}
		if strictNameDigits &&
			fullReason != "unrecognized date or time value" &&
			fullReason != "recording has no request time" &&
			fullReason != "unrecognized epoch timestamp value" &&
			!isTimestampLikeString(recSeg) && !isTimestampLikeString(liveSeg) &&
			differOnlyInShortDigits(recSeg, liveSeg) {
			return false
		}
	}
	return s.evalValuePair(fieldPath, recSeg, liveSeg, opts, bindings)
}

// differOnlyInShortDigits reports whether two non-equal identifier names share
// the exact same non-digit skeleton and differ only in one or two short ASCII
// digit runs (fewer than 5 digits on both sides), such as "tenant_17" vs
// "tenant_42" or "events_2020_01" vs "events_2020_02". Plain numbers of 5+
// digits in a name (such as "batch_12345" vs "batch_67890"), strings with
// whitespace/clock colons, standalone plain calendar dates (e.g.
// "24-Dec-2026"), or duration units ("42ms"/"87ms") return false so they
// remain unclear and are served with one notice.
func differOnlyInShortDigits(a, b string) bool {
	if a == "" || b == "" || a == b {
		return false
	}
	if strings.ContainsAny(a, " \t\r\n:") || strings.ContainsAny(b, " \t\r\n:") {
		return false
	}
	if isPlainCalendarDate(a) || isPlainCalendarDate(b) || isDurationLiteral(a) || isDurationLiteral(b) {
		return false
	}
	ia, ib := 0, 0
	diffRuns := 0
	hasWordRun := false
	letterCount := 0
	for ia < len(a) && ib < len(b) {
		aDig := a[ia] >= '0' && a[ia] <= '9'
		bDig := b[ib] >= '0' && b[ib] <= '9'
		if aDig != bDig {
			return false
		}
		if !aDig {
			if a[ia] != b[ib] {
				return false
			}
			runLetters := 0
			for ia < len(a) && ib < len(b) && (a[ia] < '0' || a[ia] > '9') && (b[ib] < '0' || b[ib] > '9') {
				if a[ia] != b[ib] {
					return false
				}
				if (a[ia] >= 'a' && a[ia] <= 'z') || (a[ia] >= 'A' && a[ia] <= 'Z') {
					runLetters++
					letterCount++
				} else {
					if runLetters >= 2 {
						hasWordRun = true
					}
					runLetters = 0
				}
				ia++
				ib++
			}
			if runLetters >= 2 {
				hasWordRun = true
			}
			continue
		}
		sa, sb := ia, ib
		for ia < len(a) && a[ia] >= '0' && a[ia] <= '9' {
			ia++
		}
		for ib < len(b) && b[ib] >= '0' && b[ib] <= '9' {
			ib++
		}
		da, db := a[sa:ia], b[sb:ib]
		if da != db {
			if len(da) >= 5 || len(db) >= 5 {
				return false
			}
			diffRuns++
			if diffRuns > 2 {
				return false
			}
		}
	}
	if ia != len(a) || ib != len(b) || diffRuns == 0 || letterCount == 0 {
		return false
	}
	if hasWordRun {
		return true
	}
	// Single-letter version prefix (e.g. "v1" vs "v2"): allow only a single
	// leading ASCII letter followed by one differing short digit run.
	return diffRuns == 1 && letterCount == 1 && ((a[0] >= 'a' && a[0] <= 'z') || (a[0] >= 'A' && a[0] <= 'Z'))
}

func isDurationLiteral(s string) bool {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 || i == len(s) {
		return false
	}
	switch s[i:] {
	case "ns", "us", "ms", "s", "m", "h":
		return true
	}
	return false
}

func (s *dynamicEvalState) evalURLValue(fieldPath, recURL, liveURL string, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	ru, rerr := url.Parse(recURL)
	lu, lerr := url.Parse(liveURL)
	if rerr != nil || lerr != nil || ru.Scheme == "" || ru.Host == "" {
		return false
	}
	if ru.Scheme != lu.Scheme || ru.Opaque != lu.Opaque || ru.Fragment != lu.Fragment {
		return false
	}
	if (ru.User == nil) != (lu.User == nil) || (ru.User != nil && ru.User.String() != lu.User.String()) {
		return false
	}
	matchedAny := false
	if ru.Host != lu.Host {
		if !s.allowUnclear || isKnownCallbackURL(recURL, liveURL, ru.Host, lu.Host, opts) {
			return false
		}
		// Ask dynamicval on the whole URL first so known/embedded refusals apply.
		if v, _, _ := dynamicval.MatchFieldValueVerdict(fieldPath, recURL, liveURL, opts); v == dynamicval.VerdictDifferent {
			return false
		}
		rh, lh := ru.Hostname(), lu.Hostname()
		if isPrivateOrLoopbackIPv4(rh) != isPrivateOrLoopbackIPv4(lh) {
			return false
		}
		if !samePortPrivateIPv4(ru.Host, lu.Host) &&
			rh != lh &&
			!(isPrivateOrLoopbackIPv4(rh) && isPrivateOrLoopbackIPv4(lh)) {
			if hv, _, _ := dynamicval.MatchFieldValueVerdict(fieldPath+".host", rh, lh, opts); hv == dynamicval.VerdictDifferent {
				return false
			}
			if hostLabelsDifferOnlyInPlainWords(rh, lh) {
				return false
			}
		}
		s.noteUnclear(fieldPath+".host", "body URL host differs")
		s.addField(fieldPath+".host", ru.Host)
		matchedAny = true
	}
	rq, lq := ru.Query(), lu.Query()
	// Invoke dynamicval.MatchURL only when presigned query parameters are
	// present (AWS SigV4, GCS X-Goog-*, Azure SAS). Non-presigned body URLs
	// must go through per-segment and per-param evalValuePair so per-test
	// bindings are enforced and timestamps/JWTs are never bound or echoed.
	if hasPresignedQueryParams(rq) || hasPresignedQueryParams(lq) {
		if kind, ok := dynamicval.MatchURL(recURL, liveURL, opts); ok && kind != dynamicval.KindNone {
			if shouldEchoDynamicKind(fieldPath, kind) {
				s.addPair(recURL, liveURL)
			}
			s.addField(fieldPath, recURL)
			return true
		}
		return false
	}
	if hasAnySigningQueryParam(rq) || hasAnySigningQueryParam(lq) {
		return false
	}
	if ru.Path != lu.Path {
		if !s.evalPathSegments(context.Background(), ru.Path, lu.Path, opts, bindings) {
			return false
		}
		matchedAny = true
	}
	if len(rq) != len(lq) {
		return false
	}
	keys := make([]string, 0, len(rq))
	for k := range rq {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		rv := rq[k]
		lv, ok := lq[k]
		if !ok || len(rv) != len(lv) {
			return false
		}
		if slices.Equal(rv, lv) {
			continue
		}
		for i := range rv {
			if rv[i] == lv[i] {
				continue
			}
			if !s.evalValuePair(fieldPath+".query."+k, rv[i], lv[i], opts, bindings) {
				return false
			}
			matchedAny = true
		}
	}
	return matchedAny
}

func samePortPrivateIPv4(hostA, hostB string) bool {
	splitHostPort := func(h string) (ip, port string) {
		if idx := strings.LastIndexByte(h, ':'); idx >= 0 {
			return h[:idx], h[idx+1:]
		}
		return h, ""
	}
	ipA, portA := splitHostPort(hostA)
	ipB, portB := splitHostPort(hostB)
	return portA == portB && isPrivateIPv4Literal(ipA) && isPrivateIPv4Literal(ipB)
}

func isPrivateOrLoopbackIPv4(s string) bool {
	if isPrivateIPv4Literal(s) {
		return true
	}
	parts := strings.Split(s, ".")
	if len(parts) != 4 || parts[0] != "127" {
		return false
	}
	for _, p := range parts[1:] {
		if len(p) == 0 || len(p) > 3 || !isAllDigits(p) {
			return false
		}
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 || v > 255 {
			return false
		}
	}
	return true
}

// hostLabelsDifferOnlyInPlainWords reports whether two different hostnames
// consist only of plain alphabetic domain labels (e.g. acme.example.com vs
// evil.example.com) rather than dynamic container IDs or pod names containing
// hex/digits.
func hostLabelsDifferOnlyInPlainWords(rh, lh string) bool {
	if rh == "" || lh == "" || rh == lh {
		return false
	}
	rl := strings.Split(strings.ToLower(rh), ".")
	ll := strings.Split(strings.ToLower(lh), ".")
	if len(rl) != len(ll) {
		for _, p := range rl {
			if !isPlainWordForListPairing(p) {
				return false
			}
		}
		for _, p := range ll {
			if !isPlainWordForListPairing(p) {
				return false
			}
		}
		return true
	}
	sawDiff := false
	for i := range rl {
		if rl[i] == ll[i] {
			continue
		}
		sawDiff = true
		if !isPlainWordForListPairing(rl[i]) || !isPlainWordForListPairing(ll[i]) {
			return false
		}
	}
	return sawDiff
}

func isKnownCallbackURL(recURL, liveURL, recHost, liveHost string, opts dynamicval.Options) bool {
	stripPort := func(h string) string {
		if idx := strings.LastIndexByte(h, ':'); idx >= 0 {
			return h[:idx]
		}
		return h
	}
	recIP, liveIP := stripPort(recHost), stripPort(liveHost)
	if opts.IsKnownValue != nil {
		for _, v := range []string{recURL, liveURL, recHost, liveHost, recIP, liveIP} {
			if v != "" && opts.IsKnownValue(v) {
				return true
			}
		}
	}
	if opts.WasAnsweredBefore != nil && !opts.RecordedAt.IsZero() {
		for _, v := range []string{recURL, recHost, recIP} {
			if v != "" && opts.WasAnsweredBefore(v, opts.RecordedAt) {
				return true
			}
		}
	}
	return false
}

func isPrivateIPv4Literal(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) != 4 {
		return false
	}
	var oct [4]int
	for i, p := range parts {
		if len(p) == 0 || len(p) > 3 || !isAllDigits(p) {
			return false
		}
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 || v > 255 {
			return false
		}
		oct[i] = v
	}
	return oct[0] == 10 ||
		(oct[0] == 172 && oct[1] >= 16 && oct[1] <= 31) ||
		(oct[0] == 192 && oct[1] == 168)
}

func hasAnySigningQueryParam(q url.Values) bool {
	for k := range q {
		switch strings.ToLower(k) {
		case "x-amz-signature", "x-amz-credential", "x-amz-algorithm", "x-amz-expires", "x-amz-signedheaders",
			"x-goog-signature", "x-goog-credential", "x-goog-algorithm", "x-goog-expires", "x-goog-signedheaders",
			"sig", "skoid", "sktid":
			return true
		}
	}
	return false
}

func isFileExtSegment(s string, dotIdx int) bool {
	if dotIdx <= 0 || len(s)-dotIdx < 2 || len(s)-dotIdx > 6 {
		return false
	}
	if isAllDigits(s[:dotIdx]) {
		return false
	}
	ext := s[dotIdx+1:]
	switch ext {
	case "mp3", "mp4", "m4a", "3gp", "7z", "bz2", "lz4", "p12", "h264", "wma", "ogg":
		return true
	}
	if len(ext) < 2 || len(ext) > 5 {
		return false
	}
	for i := 0; i < len(ext); i++ {
		if ext[i] < 'a' || ext[i] > 'z' {
			return false
		}
	}
	return true
}

func hasDifferingFileExtension(recSeg, liveSeg string) bool {
	ri := strings.LastIndexByte(recSeg, '.')
	li := strings.LastIndexByte(liveSeg, '.')
	rHas := isFileExtSegment(recSeg, ri)
	lHas := isFileExtSegment(liveSeg, li)
	if !rHas && !lHas {
		return false
	}
	if rHas != lHas {
		return true
	}
	return recSeg[ri:] != liveSeg[li:]
}

func stripMatchingFileExtensions(recSeg, liveSeg string) (recStem, liveStem string, changed bool) {
	if strings.HasPrefix(recSeg, "http://") || strings.HasPrefix(recSeg, "https://") ||
		strings.HasPrefix(liveSeg, "http://") || strings.HasPrefix(liveSeg, "https://") {
		return recSeg, liveSeg, false
	}
	r, l := recSeg, liveSeg
	for {
		ri := strings.LastIndexByte(r, '.')
		li := strings.LastIndexByte(l, '.')
		if ri <= 0 || li <= 0 {
			break
		}
		if !isFileExtSegment(r, ri) || !isFileExtSegment(l, li) || r[ri:] != l[li:] {
			break
		}
		r, l = r[:ri], l[:li]
		changed = true
	}
	return r, l, changed
}

func stripMatchingSegmentAffixes(recSeg, liveSeg string) (recCore, liveCore string, changed bool) {
	r, l, changed := stripMatchingFileExtensions(recSeg, liveSeg)
	if strings.HasPrefix(recSeg, "http://") || strings.HasPrefix(recSeg, "https://") ||
		strings.HasPrefix(liveSeg, "http://") || strings.HasPrefix(liveSeg, "https://") {
		return recSeg, liveSeg, false
	}
	// Strip matching plain-word delimiter-started suffixes (e.g. "_orders",
	// "-daily", ":v1") so embedded dates like "rate_limit_2026-12-23_orders"
	// expose their inner date core without splitting UUIDs.
	for !dynamicval.IsUUID(r) || !dynamicval.IsUUID(l) {
		strippedOne := false
		for _, sep := range []byte{'_', ':', '-'} {
			ri := strings.LastIndexByte(r, sep)
			li := strings.LastIndexByte(l, sep)
			if ri >= 6 && li >= 6 && r[ri:] == l[li:] && isLabelWord(r[ri+1:]) {
				r, l = r[:ri], l[:li]
				changed = true
				strippedOne = true
				break
			}
		}
		if !strippedOne {
			break
		}
	}
	// Strip matching alphabetic label prefixes (e.g. "sess:", "lock_", "obj-",
	// "token=", "app_events_", "rate_limit_") without splitting UUIDs that
	// happen to share an opening hex group.
	for !dynamicval.IsUUID(r) || !dynamicval.IsUUID(l) {
		strippedOne := false
		for _, sep := range []byte{':', '_', '-', '='} {
			ri := strings.IndexByte(r, sep)
			li := strings.IndexByte(l, sep)
			if ri > 0 && ri == li && r[:ri+1] == l[:li+1] && isLabelWord(r[:ri]) && len(r)-ri-1 >= 6 && len(l)-li-1 >= 6 {
				r, l = r[ri+1:], l[li+1:]
				changed = true
				strippedOne = true
				break
			}
		}
		if !strippedOne {
			break
		}
	}
	return r, l, changed
}

func (s *dynamicEvalState) evalRawBody(r *models.HTTPReq, input *req, k *strictKnown, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	if r == nil {
		return false
	}
	if r.BodyUndecoded {
		if bytes.Equal(r.BodyRaw, input.body) {
			return true
		}
		// Unreadable / undecoded body is treated as unclear (never refused on
		// opacity alone when method, route, query, and headers already match).
		s.noteUnclear("body", "undecoded request body")
		s.addField("body", "undecoded")
		return true
	}
	recBytes := recordedBody(r)
	liveBytes := input.body
	if bytes.Equal(recBytes, liveBytes) {
		return true
	}
	recCT := headerValue(r.Header, "Content-Type")
	liveCT := input.header.Get("Content-Type")
	mt := mediaTypeKey(recCT)
	// For structured bodies (JSON, form-urlencoded, multipart), evaluate
	// structured fields strictly even when the total body exceeds 1 MiB so a
	// changed business field alongside a large attachment or pad is never
	// silently served as unclear (oversized individual multipart parts are
	// drained as unclear while sibling metadata parts stay strict).
	if mt == "application/x-www-form-urlencoded" && !variables.IsJSONDoc(string(recBytes)) && !variables.IsJSONDoc(string(liveBytes)) {
		return s.evalFormBody("body", string(recBytes), string(liveBytes), k, opts, bindings)
	}
	if isMultipartMediaType(mt) {
		return s.evalMultipartBody("body", recCT, recBytes, liveCT, liveBytes, k, opts, bindings)
	}
	if mt == "application/x-ndjson" || mt == "application/ndjson" {
		return s.evalNDJSONBody("body", recBytes, liveBytes, k, opts, bindings)
	}
	if mt == "application/json" || strings.HasSuffix(mt, "+json") ||
		(variables.IsJSONDoc(string(recBytes)) && variables.IsJSONDoc(string(liveBytes))) {
		rv, rok := decodeJSONDoc(recBytes)
		lv, lok := decodeJSONDoc(liveBytes)
		if rok && lok {
			matchedAny := false
			return s.evalJSONValues("body", "", false, rv, lv, k, opts, bindings, &matchedAny) && matchedAny
		}
		if rok != lok {
			return false
		}
	}
	if len(recBytes) > maxDynamicBodyBytes || len(liveBytes) > maxDynamicBodyBytes {
		if s.inPairProbe {
			return false
		}
		s.noteUnclear("body", "request body exceeds dynamic comparison size limit")
		s.addField("body", "oversized")
		return true
	}
	return s.evalBodyByMediaType("body", recCT, recBytes, liveCT, liveBytes, k, opts, bindings)
}

func (s *dynamicEvalState) evalBodyByMediaType(
	prefix string,
	recCT string, recBytes []byte,
	liveCT string, liveBytes []byte,
	k *strictKnown,
	opts dynamicval.Options,
	bindings dynamicBindingSnapshot,
) bool {
	if bytes.Equal(recBytes, liveBytes) {
		return true
	}
	mt := mediaTypeKey(recCT)
	switch {
	case mt == "application/x-www-form-urlencoded" && !variables.IsJSONDoc(string(recBytes)) && !variables.IsJSONDoc(string(liveBytes)):
		return s.evalFormBody(prefix, string(recBytes), string(liveBytes), k, opts, bindings)
	case isMultipartMediaType(mt):
		return s.evalMultipartBody(prefix, recCT, recBytes, liveCT, liveBytes, k, opts, bindings)
	case mt == "application/x-ndjson" || mt == "application/ndjson":
		return s.evalNDJSONBody(prefix, recBytes, liveBytes, k, opts, bindings)
	case mt == "application/json" || strings.HasSuffix(mt, "+json") || (variables.IsJSONDoc(string(recBytes)) && variables.IsJSONDoc(string(liveBytes))):
		return s.evalJSONBody(prefix, recBytes, liveBytes, k, opts, bindings)
	case isXMLMediaType(mt) || (looksLikeXML(recBytes) && looksLikeXML(liveBytes)):
		return s.evalXMLBody(prefix, recBytes, liveBytes, opts, bindings)
	case isBinaryBody(mt, recBytes) && isBinaryBody(mt, liveBytes):
		if !s.allowUnclear {
			return false
		}
		s.noteUnclear(prefix, "binary request body")
		s.addField(prefix, "binary")
		return true
	case isTextMediaType(mt) || (mt == "" && isUTF8Text(recBytes) && isUTF8Text(liveBytes)):
		return s.evalPlainTextBody(prefix, recBytes, liveBytes, opts, bindings)
	default:
		return false
	}
}

func isXMLMediaType(mt string) bool {
	return mt == "application/xml" || mt == "text/xml" || strings.HasSuffix(mt, "+xml")
}

func looksLikeXML(b []byte) bool {
	t := bytes.TrimSpace(b)
	return len(t) >= 3 && t[0] == '<' && t[len(t)-1] == '>'
}

func isTextMediaType(mt string) bool {
	return strings.HasPrefix(mt, "text/")
}

func isUTF8Text(b []byte) bool {
	return len(b) > 0 && bytes.IndexByte(b, 0) < 0 && utf8.Valid(b)
}

func (s *dynamicEvalState) evalFormBody(prefix, recBody, liveBody string, k *strictKnown, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	rf, rerr := url.ParseQuery(recBody)
	lf, lerr := url.ParseQuery(liveBody)
	if rerr != nil || lerr != nil {
		return false
	}
	var redacted map[string]bool
	if k != nil {
		redacted = k.redactedFormKeys(recBody)
	}
	names := make(map[string]bool, len(rf)+len(lf))
	for key := range rf {
		names[key] = true
	}
	for key := range lf {
		names[key] = true
	}
	matchedAny := false
	for _, key := range sortedNames(names) {
		path := prefix + "." + key
		rvals, inRec := rf[key]
		lvals, inLive := lf[key]
		if k != nil && ((inRec && k.n.body.Covers(key, "", false)) || (!inRec && k.n.body.CoversAdded(key))) {
			continue
		}
		if !inLive {
			if k != nil && len(rvals) == 1 && !k.guards(key) {
				if _, ok := envrewrite.MatchEmptied(k.envCtx, rvals[0]); ok {
					continue
				}
			}
			return false
		}
		if !inRec {
			return false
		}
		guarded := k != nil && k.guards(key)
		if sameMembers(rvals, lvals) || (k != nil && !guarded && (k.learnedAt(path, "") || redacted[key])) {
			continue
		}
		if k != nil && !guarded && len(rvals) == 1 && len(lvals) == 1 {
			if _, ok := envrewrite.MatchValue(k.envCtx, rvals[0], lvals[0]); ok {
				continue
			}
		}
		if k != nil {
			covered, refusal := k.fieldCovers(key, k.unredacted(rvals), lvals)
			if covered {
				continue
			}
			if refusal != nil {
				return false
			}
		}
		if len(rvals) != len(lvals) {
			return false
		}
		for i := range rvals {
			if rvals[i] == lvals[i] {
				continue
			}
			if !s.evalValuePair(path, rvals[i], lvals[i], opts, bindings) {
				return false
			}
			matchedAny = true
		}
	}
	return matchedAny
}

func (s *dynamicEvalState) evalNDJSONBody(prefix string, recBytes, liveBytes []byte, k *strictKnown, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	splitNonEmpty := func(b []byte) [][]byte {
		raw := bytes.Split(b, []byte{'\n'})
		out := make([][]byte, 0, len(raw))
		for _, line := range raw {
			t := bytes.TrimSpace(line)
			if len(t) > 0 {
				out = append(out, t)
			}
		}
		return out
	}
	rLines := splitNonEmpty(recBytes)
	lLines := splitNonEmpty(liveBytes)
	if len(rLines) == 0 || len(rLines) != len(lLines) {
		return false
	}
	matchedAny := false
	for i := range rLines {
		if bytes.Equal(rLines[i], lLines[i]) {
			continue
		}
		rv, rok := decodeJSONDoc(rLines[i])
		lv, lok := decodeJSONDoc(lLines[i])
		if !rok || !lok {
			return false
		}
		lineMatched := false
		if !s.evalJSONValues(prefix+"["+strconv.Itoa(i)+"]", "", false, rv, lv, k, opts, bindings, &lineMatched) {
			return false
		}
		if lineMatched {
			matchedAny = true
		}
	}
	return matchedAny
}

func (s *dynamicEvalState) evalJSONBody(prefix string, recBytes, liveBytes []byte, k *strictKnown, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	rv, rok := decodeJSONDoc(recBytes)
	lv, lok := decodeJSONDoc(liveBytes)
	if !rok || !lok {
		return false
	}
	risk := ""
	if prefix != "body" && strings.HasPrefix(prefix, "body.") {
		risk = strings.TrimPrefix(prefix, "body.")
	}
	matchedAny := false
	if !s.evalJSONValues(prefix, risk, false, rv, lv, k, opts, bindings, &matchedAny) {
		return false
	}
	return matchedAny
}

func (s *dynamicEvalState) evalJSONValues(exact, risk string, learned bool, r, l interface{}, k *strictKnown, opts dynamicval.Options, bindings dynamicBindingSnapshot, matchedAny *bool) bool {
	name := "body"
	guarded, liveOK := false, false
	if k != nil && risk != "" {
		name = "body." + risk
		recOK := k.n.body.Covers(risk, scalarText(r), isScalar(r))
		liveOK = k.n.body.Covers(risk, scalarText(l), isScalar(l))
		if recOK && liveOK {
			return true
		}
		recHeld := !isScalar(r) || !k.redacted(scalarText(r))
		if refusal := k.bodyRefusal(risk, outside(!liveOK, valueShape(l, true)), outside(!recOK && recHeld, valueShape(r, true))); refusal != nil {
			guarded = true
		}
	}
	if k != nil && isScalar(r) && k.redacted(scalarText(r)) && (!guarded || liveOK) {
		return true
	}
	if k != nil {
		learned = !guarded && !k.noiseBarred(exact) && (learned || k.learnedAt(exact, name))
	}
	if jsonKind(r) != jsonKind(l) {
		if k != nil && !guarded && !k.noiseBarred(exact) && l == nil {
			if rs, okR := r.(string); okR {
				if _, ok := envrewrite.MatchEmptied(k.envCtx, rs); ok {
					return true
				}
			}
		}
		return false
	}
	switch rv := r.(type) {
	case map[string]interface{}:
		lv, ok := l.(map[string]interface{})
		if !ok {
			return false
		}
		keys := make(map[string]bool, len(rv)+len(lv))
		for key := range rv {
			keys[key] = true
		}
		for key := range lv {
			keys[key] = true
		}
		var unmatchedRec, unmatchedLive []string
		for _, key := range sortedNames(keys) {
			childRisk := key
			if risk != "" {
				childRisk = risk + "." + key
			}
			rc, inRec := rv[key]
			lc, inLive := lv[key]
			switch {
			case inRec && inLive:
				if !s.evalJSONValues(exact+"."+key, childRisk, learned, rc, lc, k, opts, bindings, matchedAny) {
					return false
				}
			case k != nil && inRec && (k.n.body.Covers(childRisk, scalarText(rc), false) || (isScalar(rc) && k.redacted(scalarText(rc)) && !k.guards(childRisk))),
				k != nil && !inRec && k.n.body.CoversAdded(childRisk):
				continue
			case inRec && !inLive:
				if k != nil && !k.guards(childRisk) {
					if rs, okR := rc.(string); okR {
						if _, ok := envrewrite.MatchEmptied(k.envCtx, rs); ok {
							continue
						}
					}
				}
				unmatchedRec = append(unmatchedRec, key)
			case !inRec && inLive:
				unmatchedLive = append(unmatchedLive, key)
			default:
				return false
			}
		}
		if len(unmatchedRec) == 0 && len(unmatchedLive) == 0 {
			return true
		}
		if len(unmatchedRec) != len(unmatchedLive) {
			return false
		}
		// Match app-minted / unclear JSON object keys (e.g. map keyed by fresh
		// UUIDs or random IDs) 1-to-1 using bounded Kuhn bipartite matching;
		// plain-word key renames (foo -> bar) are refused by dynamicval.
		canceled := func() bool { return s.ctx != nil && s.ctx.Err() != nil }
		matchedEdges, ok := matchBipartiteOutcomes(len(unmatchedRec), len(unmatchedLive), func(ri, lj int) dynMatchOutcome {
			rk, lk := unmatchedRec[ri], unmatchedLive[lj]
			if isPlainWordForListPairing(rk) || isPlainWordForListPairing(lk) {
				return dynMatchOutcome{}
			}
			childRisk := rk
			if risk != "" {
				childRisk = risk + "." + rk
			}
			probe := &dynamicEvalState{
				ctx:             s.ctx,
				allowUnclear:    s.allowUnclear,
				inPairProbe:     true,
				redactedNoise:   s.redactedNoise,
				inNestedText:    s.inNestedText,
				nestedJSONDepth: s.nestedJSONDepth,
			}
			if !probe.evalDynamicNameSegment(exact+".<key>", rk, lk, opts, bindings) {
				return dynMatchOutcome{}
			}
			probeMatched := false
			if !probe.evalJSONValues(exact+"."+rk, childRisk, learned, rv[rk], lv[lk], k, opts, bindings, &probeMatched) {
				return dynMatchOutcome{}
			}
			return dynMatchOutcome{
				matched:        true,
				liveIdx:        lj,
				rememberedHits: probe.boundHits,
				anyUnclear:     probe.anyUnclear,
				dynDiffs:       len(probe.fields),
			}
		}, canceled)
		if !ok {
			return false
		}
		for ri, rk := range unmatchedRec {
			lk := unmatchedLive[matchedEdges[ri].liveIdx]
			childRisk := rk
			if risk != "" {
				childRisk = risk + "." + rk
			}
			if !s.evalDynamicNameSegment(exact+".<key>", rk, lk, opts, bindings) {
				return false
			}
			*matchedAny = true
			if !s.evalJSONValues(exact+"."+rk, childRisk, learned, rv[rk], lv[lk], k, opts, bindings, matchedAny) {
				return false
			}
		}
		return true
	case []interface{}:
		lv, ok := l.([]interface{})
		if !ok || len(rv) != len(lv) {
			return false
		}
		elemRisk := risk + "[]"
		// Fast path: in-order element comparison with exact rollback snapshot.
		snapFields := len(s.fields)
		snapRecVals := len(s.recVals)
		snapPairs := len(s.pairs)
		snapBound := s.boundHits
		snapUnclear := s.anyUnclear
		snapUnclearField := s.unclearField
		snapUnclearReason := s.unclearReason
		snapMatched := *matchedAny

		inOrderOK := true
		for i := range rv {
			if rs, okR := rv[i].(string); okR {
				if ls, okL := lv[i].(string); okL && rs != ls && isPlainWordForListPairing(rs) != isPlainWordForListPairing(ls) {
					inOrderOK = false
					break
				}
			}
			if !s.evalJSONValues(exact+"["+strconv.Itoa(i)+"]", elemRisk, learned, rv[i], lv[i], k, opts, bindings, matchedAny) {
				inOrderOK = false
				break
			}
		}
		if inOrderOK {
			return true
		}
		// Roll back partial in-order state before trying bounded unordered match.
		s.fields = s.fields[:snapFields]
		s.recVals = s.recVals[:snapRecVals]
		if len(s.pairs) > snapPairs {
			s.pairs = s.pairs[:snapPairs]
			if s.seenPair != nil {
				clear(s.seenPair)
				for _, p := range s.pairs {
					s.seenPair[p.recorded+"\x00"+p.live] = true
				}
			}
		}
		s.boundHits = snapBound
		s.anyUnclear = snapUnclear
		s.unclearField = snapUnclearField
		s.unclearReason = snapUnclearReason
		*matchedAny = snapMatched

		n := len(rv)
		if n < 2 {
			return false
		}
		// Cancel canonical equal elements first in O(n) so large arrays (>64
		// elements) with only a few dynamic/swapped items never hit the bounded
		// bipartite cap.
		liveBuckets := make(map[string][]int, n)
		canonOK := true
		for j := 0; j < n; j++ {
			kb, err := json.Marshal(lv[j])
			if err != nil {
				canonOK = false
				break
			}
			ks := string(kb)
			liveBuckets[ks] = append(liveBuckets[ks], j)
		}
		var unRec, unLive []int
		if canonOK {
			liveUsed := make([]bool, n)
			unRec = make([]int, 0, n)
			for i := 0; i < n; i++ {
				kb, err := json.Marshal(rv[i])
				if err != nil {
					canonOK = false
					break
				}
				ks := string(kb)
				if q := liveBuckets[ks]; len(q) > 0 {
					liveUsed[q[0]] = true
					liveBuckets[ks] = q[1:]
				} else {
					unRec = append(unRec, i)
				}
			}
			if canonOK {
				unLive = make([]int, 0, len(unRec))
				for j := 0; j < n; j++ {
					if !liveUsed[j] {
						unLive = append(unLive, j)
					}
				}
			}
		}
		if !canonOK {
			unRec = make([]int, n)
			unLive = make([]int, n)
			for i := 0; i < n; i++ {
				unRec[i] = i
				unLive[i] = i
			}
		}
		if len(unRec) == 0 {
			return true
		}
		if len(unRec) != len(unLive) {
			return false
		}
		canceled := func() bool { return s.ctx != nil && s.ctx.Err() != nil }
		matchedEdges, ok := matchBipartiteOutcomes(len(unRec), len(unLive), func(ri, lj int) dynMatchOutcome {
			rIdx, lIdx := unRec[ri], unLive[lj]
			if rs, okR := rv[rIdx].(string); okR {
				if ls, okL := lv[lIdx].(string); okL && rs != ls {
					if isPlainWordForListPairing(rs) || isPlainWordForListPairing(ls) {
						return dynMatchOutcome{}
					}
				}
			}
			probe := &dynamicEvalState{
				ctx:             s.ctx,
				allowUnclear:    s.allowUnclear,
				inPairProbe:     true,
				redactedNoise:   s.redactedNoise,
				inNestedText:    s.inNestedText,
				nestedJSONDepth: s.nestedJSONDepth,
			}
			probeMatched := false
			if !probe.evalJSONValues(exact+"["+strconv.Itoa(rIdx)+"]", elemRisk, learned, rv[rIdx], lv[lIdx], k, opts, bindings, &probeMatched) {
				return dynMatchOutcome{}
			}
			return dynMatchOutcome{
				matched:        true,
				liveIdx:        lj,
				rememberedHits: probe.boundHits,
				anyUnclear:     probe.anyUnclear,
				dynDiffs:       len(probe.fields),
			}
		}, canceled)
		if !ok {
			return false
		}
		for ri, rIdx := range unRec {
			lIdx := unLive[matchedEdges[ri].liveIdx]
			if !s.evalJSONValues(exact+"["+strconv.Itoa(rIdx)+"]", elemRisk, learned, rv[rIdx], lv[lIdx], k, opts, bindings, matchedAny) {
				return false
			}
		}
		return true
	default:
		if !isScalar(r) || !isScalar(l) {
			return false
		}
		if sameScalar(r, l) || learned {
			return true
		}
		if k != nil && !guarded && !k.noiseBarred(exact) {
			if rs, okR := r.(string); okR {
				if ls, okL := l.(string); okL {
					if _, ok := envrewrite.MatchValue(k.envCtx, rs, ls); ok {
						return true
					}
				}
			}
		}
		if guarded {
			return false
		}
		rsText, lsText := scalarText(r), scalarText(l)
		if strings.HasSuffix(exact, ".path") && strings.HasPrefix(rsText, "/") && strings.HasPrefix(lsText, "/") {
			envCtx := context.Background()
			if k != nil && k.envCtx != nil {
				envCtx = k.envCtx
			}
			if !s.evalPathSegments(envCtx, rsText, lsText, opts, bindings) {
				return false
			}
			*matchedAny = true
			return true
		}
		if !s.evalValuePair(exact, rsText, lsText, opts, bindings) {
			return false
		}
		*matchedAny = true
		return true
	}
}

func (s *dynamicEvalState) evalXMLBody(prefix string, recBytes, liveBytes []byte, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	rDec := xml.NewDecoder(bytes.NewReader(recBytes))
	lDec := xml.NewDecoder(bytes.NewReader(liveBytes))
	var stack []string
	matchedAny := false

	nextTok := func(dec *xml.Decoder) (xml.Token, error) {
		for {
			tok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.Comment, xml.ProcInst, xml.Directive:
				continue
			case xml.CharData:
				if len(bytes.TrimSpace(t)) == 0 {
					continue
				}
				return xml.CopyToken(t), nil
			default:
				return xml.CopyToken(t), nil
			}
		}
	}

	for {
		rt, rerr := nextTok(rDec)
		lt, lerr := nextTok(lDec)
		if rerr == io.EOF && lerr == io.EOF {
			return matchedAny
		}
		if rerr != nil || lerr != nil {
			return false
		}
		switch rTok := rt.(type) {
		case xml.StartElement:
			lTok, ok := lt.(xml.StartElement)
			if !ok || rTok.Name != lTok.Name || len(rTok.Attr) != len(lTok.Attr) {
				return false
			}
			stack = append(stack, rTok.Name.Local)
			rAttrs := make(map[xml.Name]string, len(rTok.Attr))
			for _, a := range rTok.Attr {
				rAttrs[a.Name] = a.Value
			}
			if len(rAttrs) != len(rTok.Attr) {
				return false
			}
			for _, la := range lTok.Attr {
				rv, exists := rAttrs[la.Name]
				if !exists {
					return false
				}
				if rv == la.Value {
					continue
				}
				attrPath := prefix + "." + strings.Join(stack, ".") + "@" + la.Name.Local
				if !s.evalValuePair(attrPath, rv, la.Value, opts, bindings) {
					return false
				}
				matchedAny = true
			}
		case xml.EndElement:
			lTok, ok := lt.(xml.EndElement)
			if !ok || rTok.Name != lTok.Name || len(stack) == 0 {
				return false
			}
			stack = stack[:len(stack)-1]
		case xml.CharData:
			lTok, ok := lt.(xml.CharData)
			if !ok {
				return false
			}
			rText := strings.TrimSpace(string(rTok))
			lText := strings.TrimSpace(string(lTok))
			if rText == lText {
				continue
			}
			elemPath := prefix
			if len(stack) > 0 {
				elemPath = prefix + "." + strings.Join(stack, ".")
			}
			if !s.evalValuePair(elemPath, rText, lText, opts, bindings) {
				return false
			}
			matchedAny = true
		default:
			return false
		}
	}
}

type parsedMultipartPart struct {
	name      string
	filename  string
	ct        string
	headers   map[string]string
	body      []byte
	oversized bool
}

func parseMultipartPartsForDynamic(ct string, body []byte) ([]parsedMultipartPart, bool) {
	_, params, err := mime.ParseMediaType(ct)
	if err != nil || params["boundary"] == "" {
		return nil, false
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	var parts []parsedMultipartPart
	for idx := 0; ; idx++ {
		p, err := mr.NextPart()
		if err == io.EOF {
			return parts, len(parts) > 0
		}
		if err != nil {
			return nil, false
		}
		data, rerr := io.ReadAll(io.LimitReader(p, maxDynamicBodyBytes+1))
		oversized := false
		if rerr == nil && len(data) > maxDynamicBodyBytes {
			oversized = true
			data = nil
			_, rerr = io.Copy(io.Discard, p)
		}
		_ = p.Close()
		if rerr != nil {
			return nil, false
		}
		hdrs := make(map[string]string, len(p.Header))
		for k, vals := range p.Header {
			lk := strings.ToLower(k)
			if lk == "content-disposition" || lk == "content-id" {
				continue
			}
			if lk == "content-type" {
				// Compare normalized media type so nested multipart parts with
				// rotating inner boundaries still match while raw ct stays
				// preserved on parsedMultipartPart for recursive parsing.
				hdrs[lk] = mediaTypeKey(strings.Join(vals, ","))
				continue
			}
			hdrs[lk] = strings.Join(vals, ",")
		}
		name := p.FormName()
		if name == "" {
			name = "part" + strconv.Itoa(idx)
		}
		parts = append(parts, parsedMultipartPart{
			name:      name,
			filename:  p.FileName(),
			ct:        p.Header.Get("Content-Type"),
			headers:   hdrs,
			body:      data,
			oversized: oversized,
		})
	}
}

func (s *dynamicEvalState) evalMultipartBody(
	prefix string,
	recCT string, recBytes []byte,
	liveCT string, liveBytes []byte,
	k *strictKnown,
	opts dynamicval.Options,
	bindings dynamicBindingSnapshot,
) bool {
	rParts, rok := parseMultipartPartsForDynamic(recCT, recBytes)
	lParts, lok := parseMultipartPartsForDynamic(liveCT, liveBytes)
	if !rok || !lok || len(rParts) != len(lParts) {
		return false
	}
	matchedAny := false
	for i := range rParts {
		rp, lp := rParts[i], lParts[i]
		if rp.name != lp.name || !maps.Equal(rp.headers, lp.headers) {
			return false
		}
		partPath := prefix + "." + rp.name
		if rp.filename != lp.filename {
			if !s.evalDynamicSegment(partPath+".filename", rp.filename, lp.filename, opts, bindings) {
				return false
			}
			matchedAny = true
		}
		if rp.oversized || lp.oversized {
			if s.inPairProbe {
				return false
			}
			s.noteUnclear(partPath, "multipart part exceeds dynamic comparison size limit")
			s.addField(partPath, "oversized_part")
			matchedAny = true
			continue
		}
		if bytes.Equal(rp.body, lp.body) {
			continue
		}
		if k != nil && rp.filename == "" {
			if k.n.body.Covers(rp.name, "", false) || (!k.guards(rp.name) && (k.learnedAt(partPath, "") || k.redacted(string(rp.body)))) {
				continue
			}
		}
		if !s.evalBodyByMediaType(partPath, rp.ct, rp.body, lp.ct, lp.body, k, opts, bindings) {
			return false
		}
		matchedAny = true
	}
	return matchedAny
}

func (s *dynamicEvalState) evalPlainTextBody(prefix string, recBytes, liveBytes []byte, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	if !isUTF8Text(recBytes) || !isUTF8Text(liveBytes) {
		return false
	}
	recText := strings.TrimSpace(string(recBytes))
	liveText := strings.TrimSpace(string(liveBytes))
	if recText == "" || liveText == "" || recText == liveText {
		return false
	}
	// Run dynamicval verdict first (scans up to 256 KiB for Rule-1 known
	// server-answer tokens) so >64 KiB plain/HTML bodies carrying a changed
	// known token are strictly refused instead of degraded to unclear.
	verdict, kind, _ := dynamicval.MatchFieldValueVerdict(prefix, recText, liveText, opts)
	switch verdict {
	case dynamicval.VerdictDifferent:
		return false
	case dynamicval.VerdictAppMinted:
		if shouldEchoDynamicKind(prefix, kind) {
			s.addPair(recText, liveText)
		}
		s.addField(prefix, recText)
		return true
	}
	if len(recBytes) > maxDynamicTextBytes || len(liveBytes) > maxDynamicTextBytes {
		if !s.allowUnclear || s.inPairProbe {
			return false
		}
		s.noteUnclear(prefix, "text request body exceeds dynamic comparison size limit")
		s.addField(prefix, "oversized_text")
		return true
	}
	if !strings.ContainsAny(recText, " \t\r\n<>\"'") && !strings.ContainsAny(liveText, " \t\r\n<>\"'") {
		return s.evalValuePair(prefix, recText, liveText, opts, bindings)
	}
	return s.evalTokenizedText(prefix, recText, liveText, opts, bindings)
}

func (s *dynamicEvalState) evalTokenizedText(prefix, recText, liveText string, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	// Token-level lockstep comparison for multi-token and HTML/markup text
	// bodies containing embedded dynamic values (e.g. email/SMS verification
	// links, HTML password-reset mails, request IDs, multi-line timestamp logs)
	// so EVERY differing span is validated individually and surrounding constant
	// words, markup, and numbers stay strict (no early 16-diff bypass).
	rToks := strings.Fields(recText)
	lToks := strings.Fields(liveText)
	if len(rToks) == 0 || len(rToks) != len(lToks) {
		return false
	}
	diffCount := 0
	for i := range rToks {
		if rToks[i] == lToks[i] {
			continue
		}
		diffCount++
		if !s.evalTextToken(prefix, rToks[i], lToks[i], opts, bindings) {
			return false
		}
	}
	return diffCount > 0
}

type dynMatchOutcome struct {
	matched        bool
	liveIdx        int
	rememberedHits int
	anyUnclear     bool
	dynDiffs       int
}

type bipartiteEdge struct {
	lIdx int
	out  dynMatchOutcome
}

// matchBipartiteOutcomes computes a complete 1-to-1 matching between nR
// recorded and nL live elements (nR == nL) by evaluating each (ri, lj) pair at
// most once, immediately refusing any partnerless element on either side, and
// running Kuhn augmenting-path DFS under separate pair-check (4,096) and
// search-step (16,384) budgets plus cancellation checks. Never turns a budget
// exhaustion or mismatch into a match.
func matchBipartiteOutcomes(
	nR, nL int,
	pairFn func(ri, lj int) dynMatchOutcome,
	canceled func() bool,
) ([]dynMatchOutcome, bool) {
	if nR != nL || nR <= 0 {
		return nil, false
	}
	adj := make([][]bipartiteEdge, nR)
	liveHasEdge := make([]bool, nL)
	pairChecks := 0
	for ri := 0; ri < nR; ri++ {
		if canceled != nil && canceled() {
			return nil, false
		}
		for lj := 0; lj < nL; lj++ {
			pairChecks++
			if pairChecks > maxBipartitePairChecks || (canceled != nil && canceled()) {
				return nil, false
			}
			sub := pairFn(ri, lj)
			if !sub.matched {
				continue
			}
			adj[ri] = append(adj[ri], bipartiteEdge{lIdx: lj, out: sub})
			liveHasEdge[lj] = true
		}
		if len(adj[ri]) == 0 {
			return nil, false
		}
		// Prefer remembered pairs, then confirmed app-made, then fewer diffs.
		for a := 1; a < len(adj[ri]); a++ {
			cur := adj[ri][a]
			b := a - 1
			for b >= 0 && bipartiteEdgeBetter(cur.out, adj[ri][b].out) {
				adj[ri][b+1] = adj[ri][b]
				b--
			}
			adj[ri][b+1] = cur
		}
	}
	for lj := 0; lj < nL; lj++ {
		if !liveHasEdge[lj] {
			return nil, false
		}
	}

	matchL := make([]int, nL)
	for lj := range matchL {
		matchL[lj] = -1
	}
	matchedR := make([]bool, nR)
	matchEdge := make([]dynMatchOutcome, nR)

	// Initial 1-pass greedy matching over free neighbors collapses all-alike
	// dense cohorts (K_{n,n}) to O(n) with zero DFS augmentations while
	// leaving any stranded items for bounded Kuhn augmenting-path DFS below.
	for ri := 0; ri < nR; ri++ {
		for _, e := range adj[ri] {
			if matchL[e.lIdx] < 0 {
				matchL[e.lIdx] = ri
				matchedR[ri] = true
				matchEdge[ri] = e.out
				break
			}
		}
	}

	visited := make([]int, nL)
	visitGen := 0
	dfsSteps := 0
	var dfs func(ri int) bool
	dfs = func(ri int) bool {
		if canceled != nil && canceled() {
			return false
		}
		for _, e := range adj[ri] {
			dfsSteps++
			if dfsSteps > maxBipartiteDFSSteps || (canceled != nil && canceled()) {
				return false
			}
			if visited[e.lIdx] == visitGen {
				continue
			}
			visited[e.lIdx] = visitGen
			if matchL[e.lIdx] < 0 || dfs(matchL[e.lIdx]) {
				matchL[e.lIdx] = ri
				matchEdge[ri] = e.out
				return true
			}
		}
		return false
	}

	for ri := 0; ri < nR; ri++ {
		if matchedR[ri] {
			continue
		}
		visitGen++
		if !dfs(ri) {
			return nil, false
		}
	}
	return matchEdge, true
}

func bipartiteEdgeBetter(a, b dynMatchOutcome) bool {
	if a.rememberedHits != b.rememberedHits {
		return a.rememberedHits > b.rememberedHits
	}
	if a.anyUnclear != b.anyUnclear {
		return !a.anyUnclear
	}
	return a.dynDiffs < b.dynDiffs
}

func (s *dynamicEvalState) evalTextToken(prefix, rTok, lTok string, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	rTok, lTok = trimMatchingPunctuation(rTok, lTok)
	if rTok == "" || lTok == "" || rTok == lTok {
		return false
	}
	// If markup/quote delimiters wrap embedded URLs or tokens (e.g. HTML
	// href="https://...?token=...">https://...</a>), split on those structural
	// delimiters and validate every differing sub-span byte-for-byte.
	if strings.ContainsAny(rTok, "<>\"'") || strings.ContainsAny(lTok, "<>\"'") {
		sepFn := func(r rune) bool { return r == '<' || r == '>' || r == '"' || r == '\'' }
		rSubs := strings.FieldsFunc(rTok, sepFn)
		lSubs := strings.FieldsFunc(lTok, sepFn)
		if len(rSubs) == len(lSubs) && len(rSubs) > 1 {
			subDiffs := 0
			for i := range rSubs {
				if rSubs[i] == lSubs[i] {
					continue
				}
				subDiffs++
				if !s.evalDynamicSegment(prefix, rSubs[i], lSubs[i], opts, bindings) {
					return false
				}
			}
			return subDiffs > 0
		}
	}
	// Split matching key=value pairs (e.g. "amount=100" vs "amount=999",
	// "token=<uuid>" vs "token=<uuid2>") regardless of value length so short
	// business values stay strict while embedded dynamic values still match.
	if ri, li := strings.IndexByte(rTok, '='), strings.IndexByte(lTok, '='); ri > 0 && ri == li &&
		rTok[:ri+1] == lTok[:li+1] && isLabelWord(rTok[:ri]) {
		return s.evalDynamicSegment(prefix+"."+rTok[:ri], rTok[ri+1:], lTok[li+1:], opts, bindings)
	}
	return s.evalDynamicSegment(prefix, rTok, lTok, opts, bindings)
}

func trimMatchingPunctuation(a, b string) (string, string) {
	for len(a) > 1 && len(b) > 1 {
		la, lb := a[len(a)-1], b[len(b)-1]
		if la == lb && strings.ContainsRune(".,;:!?)\"'}>", rune(la)) {
			a, b = a[:len(a)-1], b[:len(b)-1]
			continue
		}
		break
	}
	for len(a) > 1 && len(b) > 1 {
		fa, fb := a[0], b[0]
		if fa == fb && strings.ContainsRune("(\"'<{", rune(fa)) {
			a, b = a[1:], b[1:]
			continue
		}
		break
	}
	return a, b
}

// applyDynamicEchoes returns a fresh copy of served with any matched dynamic
// recorded values that appear in HTTPResp.Body or HTTPResp.Header substituted
// with their live counterparts. The original pooled mock is never mutated.
func applyDynamicEchoes(logger *zap.Logger, served *models.Mock, pairs []dynamicEchoPair) (*models.Mock, int) {
	if served == nil || served.Spec.HTTPResp == nil || len(pairs) == 0 {
		return served, 0
	}
	resp := served.Spec.HTTPResp
	sortedPairs := make([]dynamicEchoPair, 0, len(pairs))
	for _, p := range pairs {
		if p.recorded == "" || p.live == "" || p.recorded == p.live {
			continue
		}
		sortedPairs = append(sortedPairs, p)
	}
	if len(sortedPairs) == 0 {
		return served, 0
	}
	sort.SliceStable(sortedPairs, func(i, j int) bool {
		return len(sortedPairs[i].recorded) > len(sortedPairs[j].recorded)
	})
	var exactOldNew []string
	var boundedPairs []dynamicEchoPair
	for _, p := range sortedPairs {
		if p.noBind {
			boundedPairs = append(boundedPairs, p)
		} else {
			exactOldNew = append(exactOldNew, p.recorded, p.live)
		}
	}
	var exactReplacer *strings.Replacer
	if len(exactOldNew) > 0 {
		exactReplacer = strings.NewReplacer(exactOldNew...)
	}
	replaceAll := func(s string) string {
		if exactReplacer != nil {
			s = exactReplacer.Replace(s)
		}
		for _, p := range boundedPairs {
			s = replaceTokenBounded(s, p.recorded, p.live)
		}
		return s
	}

	newBody := replaceAll(resp.Body)
	var newHeader map[string]string
	var newLineLengths models.HeaderLineLengths
	changedHeaders := make(map[string]bool)
	for hk, hv := range resp.Header {
		replaced, updatedLens := replaceHeaderPreservingLineLengthsFn(hv, resp.HeaderLineLengths[hk], replaceAll)
		if replaced != hv {
			if newHeader == nil {
				newHeader = maps.Clone(resp.Header)
			}
			newHeader[hk] = replaced
			changedHeaders[strings.ToLower(hk)] = true
			if updatedLens != nil {
				if newLineLengths == nil {
					newLineLengths = cloneHeaderLineLengths(resp.HeaderLineLengths)
				}
				newLineLengths[hk] = updatedLens
			}
		}
	}
	echoed := 0
	for _, p := range sortedPairs {
		if p.noBind {
			if replaceTokenBounded(resp.Body, p.recorded, p.live) != resp.Body {
				echoed++
				continue
			}
			for _, hv := range resp.Header {
				if replaceTokenBounded(hv, p.recorded, p.live) != hv {
					echoed++
					break
				}
			}
			continue
		}
		if strings.Contains(resp.Body, p.recorded) {
			echoed++
			continue
		}
		for _, hv := range resp.Header {
			if strings.Contains(hv, p.recorded) {
				echoed++
				break
			}
		}
	}
	if newBody == resp.Body && len(changedHeaders) == 0 {
		return served, 0
	}

	if newHeader == nil {
		newHeader = maps.Clone(resp.Header)
	}
	note := served.Spec.Metadata[models.MetadataBodyDigestsKey]
	if newBody != resp.Body {
		for k, v := range resp.Header {
			lk := strings.ToLower(k)
			if changedHeaders[lk] || !bodydigest.IsHeader(lk) {
				continue
			}
			if of, ok := bodydigest.Form(lk, v, resp.Body); ok {
				newHeader[k] = of(newBody)
				continue
			}
			if bodydigest.Noted(note, lk) {
				continue
			}
			if logger != nil {
				logger.Debug("dynamic echo changed response body; digest header left as recorded",
					zap.String("mock", served.Name), zap.String("header", k))
			}
		}
	}

	out := served.ShallowCopy()
	rc := *resp
	rc.Body = newBody
	rc.Header = newHeader
	if newLineLengths != nil {
		rc.HeaderLineLengths = newLineLengths
	}
	out.Spec.HTTPResp = &rc
	if trimmed := bodydigest.Without(note, changedHeaders); trimmed != note {
		meta := make(map[string]string, len(served.Spec.Metadata))
		for k, v := range served.Spec.Metadata {
			meta[k] = v
		}
		if trimmed == "" {
			delete(meta, models.MetadataBodyDigestsKey)
		} else {
			meta[models.MetadataBodyDigestsKey] = trimmed
		}
		out.Spec.Metadata = meta
	}
	return out, echoed
}

func isEchoWordByte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func replaceTokenBounded(s, oldStr, newStr string) string {
	if oldStr == "" || !strings.Contains(s, oldStr) {
		return s
	}
	var sb strings.Builder
	pos := 0
	written := 0
	for {
		idx := strings.Index(s[pos:], oldStr)
		if idx < 0 {
			if written == 0 {
				return s
			}
			sb.WriteString(s[written:])
			return sb.String()
		}
		start := pos + idx
		end := start + len(oldStr)
		leftOK := start == 0 || !isEchoWordByte(s[start-1])
		rightOK := end == len(s) || !isEchoWordByte(s[end])
		if leftOK && rightOK {
			if written == 0 {
				sb.Grow(len(s))
			}
			sb.WriteString(s[written:start])
			sb.WriteString(newStr)
			written = end
			pos = end
		} else {
			pos = start + 1
		}
	}
}

func replaceHeaderPreservingLineLengthsFn(val string, lengths []int, replaceFn func(string) string) (string, []int) {
	if len(lengths) < 2 {
		return replaceFn(val), nil
	}
	lines, ok := splitRecordedHeaderLines(val, lengths)
	if !ok {
		return replaceFn(val), nil
	}
	newLens := make([]int, len(lines))
	changed := false
	for i, line := range lines {
		rep := replaceFn(line)
		if rep != line {
			changed = true
		}
		lines[i] = rep
		newLens[i] = len(rep)
	}
	if !changed {
		return val, nil
	}
	return strings.Join(lines, ","), newLens
}

func splitRecordedHeaderLines(value string, lengths []int) ([]string, bool) {
	if len(lengths) < 2 {
		return nil, false
	}
	lines := make([]string, 0, len(lengths))
	pos := 0
	for i, n := range lengths {
		if n < 0 || n > len(value)-pos {
			return nil, false
		}
		lines = append(lines, value[pos:pos+n])
		pos += n
		if i == len(lengths)-1 {
			break
		}
		if pos >= len(value) || value[pos] != ',' {
			return nil, false
		}
		pos++
	}
	if pos != len(value) {
		return nil, false
	}
	return lines, true
}

func cloneHeaderLineLengths(src models.HeaderLineLengths) models.HeaderLineLengths {
	if src == nil {
		return nil
	}
	out := make(models.HeaderLineLengths, len(src))
	for k, v := range src {
		out[k] = slices.Clone(v)
	}
	return out
}

func isKnownCalendarName(recName, liveName string, opts dynamicval.Options) bool {
	if opts.IsKnownValue != nil && (opts.IsKnownValue(recName) || opts.IsKnownValue(liveName)) {
		return true
	}
	if opts.WasAnsweredBefore != nil && !opts.RecordedAt.IsZero() && opts.WasAnsweredBefore(recName, opts.RecordedAt) {
		return true
	}
	return false
}

func isCalendarDelim(b byte) bool {
	return b == '_' || b == '-' || b == '.' || b == '/' || b == ':'
}

type calendarMatchResult uint8

const (
	calNotCalendar calendarMatchResult = iota
	calMatched
	calSameDistance
	calMismatch
)

// isPlainWordForListPairing reports whether s is a plain word or short
// delimiter-separated plain-word label (e.g. "pending", "shipped", "Active",
// "IN_PROGRESS", "in-progress") with zero digits, so an unordered list search
// never pairs a plain status/label word with an ID, token, or timestamp.
func isPlainWordForListPairing(s string) bool {
	if len(s) == 0 || len(s) > 48 {
		return false
	}
	words := 0
	inWord := false
	wordStart := 0
	checkToken := func(tok string) bool {
		if len(tok) == 0 {
			return false
		}
		allLower, allUpper, titleCase := true, true, true
		idx := 0
		for _, r := range tok {
			if !unicode.IsLetter(r) {
				return false
			}
			if unicode.IsUpper(r) {
				allLower = false
				if idx > 0 {
					titleCase = false
				}
			} else if unicode.IsLower(r) {
				allUpper = false
				if idx == 0 {
					titleCase = false
				}
			} else {
				return false
			}
			idx++
		}
		return idx > 0 && (allLower || allUpper || titleCase)
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '_' || c == '-' {
			if !inWord {
				return false
			}
			if !checkToken(s[wordStart:i]) {
				return false
			}
			words++
			if words > 4 {
				return false
			}
			inWord = false
			continue
		}
		if !inWord {
			inWord = true
			wordStart = i
		}
	}
	if !inWord || !checkToken(s[wordStart:]) {
		return false
	}
	return true
}

// evalCalendarMonthOrYearName checks whether recName and liveName are
// identical except for a delimiter-bounded (or whole-segment) calendar month
// (YYYY_MM, YYYY-MM, YYYY.MM, YYYYMM) or year (YYYY). Returns calMatched when
// the recorded token matches recAt's month/year and the live token matches
// now's current month/year, calSameDistance when both sides sit at the same
// non-zero month/year distance from their own clock within +/-3 years (e.g. last
// month's period or two years ahead), calMismatch when both sides carry
// same-format calendar month/year tokens that do not satisfy either rule, and
// calNotCalendar otherwise.
func evalCalendarMonthOrYearName(recName, liveName string, recAt, now time.Time) calendarMatchResult {
	if recAt.IsZero() || now.IsZero() || recName == "" || liveName == "" || recName == liveName {
		return calNotCalendar
	}
	sawMismatch := false
	sawSameDistance := false
	switch evalCalendarMonthOrYearPair(recName, liveName, recAt, now) {
	case calMatched:
		return calMatched
	case calSameDistance:
		sawSameDistance = true
	case calMismatch:
		sawMismatch = true
	}
	minLen := len(recName)
	if len(liveName) < minLen {
		minLen = len(liveName)
	}
	var starts []int
	starts = append(starts, 0)
	for i := 0; i < minLen && recName[i] == liveName[i]; i++ {
		if isCalendarDelim(recName[i]) {
			starts = append(starts, i+1)
		}
	}
	var ends []int
	ends = append(ends, 0)
	for q := 1; q <= minLen && recName[len(recName)-q] == liveName[len(liveName)-q]; q++ {
		if isCalendarDelim(recName[len(recName)-q]) {
			ends = append(ends, q)
		}
	}
	for _, s := range starts {
		for _, q := range ends {
			if s+q >= len(recName) || s+q >= len(liveName) {
				continue
			}
			// Never slice across a '-', '_', or '.' delimiter immediately
			// adjacent to ASCII digits on either side (which would split a
			// full YYYY-MM-DD, YYYY_MM_DD, or YYYY.MM.DD date token into a
			// partial YYYY-MM or YYYY slice).
			if isDateTokenSplit(recName, s, q) || isDateTokenSplit(liveName, s, q) {
				continue
			}
			rc := recName[s : len(recName)-q]
			lc := liveName[s : len(liveName)-q]
			if rc == lc {
				continue
			}
			switch evalCalendarMonthOrYearPair(rc, lc, recAt, now) {
			case calMatched:
				return calMatched
			case calSameDistance:
				sawSameDistance = true
			case calMismatch:
				sawMismatch = true
			}
		}
	}
	if sawSameDistance {
		return calSameDistance
	}
	if sawMismatch {
		return calMismatch
	}
	// If both names end with a delimiter-bounded calendar month token
	// (e.g. "v2_2020_01" vs "events_2020_02", or "orders_2026_11" vs
	// "users_2026_12") with DIFFERENT static/short-digit prefixes, treat as a
	// calendar table/name mismatch so one named partition never answers another,
	// while dynamic prefixes (e.g. "<uuid>_2026_12" or "batch_12345_2026_12")
	// fall through to dynamicval.
	if rp, rt, rok := splitTrailingCalendarMonth(recName); rok {
		if lp, lt, lok := splitTrailingCalendarMonth(liveName); lok && rp != lp && rt != "" && lt != "" {
			if isStaticCalendarPrefixDiff(rp, lp) {
				return calMismatch
			}
		}
	}
	return calNotCalendar
}

func isStaticCalendarPrefixDiff(rp, lp string) bool {
	if rp == "" || lp == "" || rp == lp {
		return false
	}
	if v, _, _ := dynamicval.MatchValueVerdict(rp, lp, dynamicval.Options{}); v == dynamicval.VerdictDifferent {
		return true
	}
	if differOnlyInShortDigits(rp, lp) {
		return true
	}
	// Static short version prefix vs static word prefix (e.g. "v2" vs "events").
	isShortVer := func(s string) bool {
		return len(s) >= 2 && len(s) <= 4 && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z')) && isAllASCIIDigits(s[1:])
	}
	return (isShortVer(rp) && isLabelWord(lp)) || (isShortVer(lp) && isLabelWord(rp))
}

func splitTrailingCalendarMonth(name string) (prefix, token string, ok bool) {
	for _, n := range []int{7, 6} {
		if len(name) <= n+1 {
			continue
		}
		sep := name[len(name)-n-1]
		if !isCalendarDelim(sep) {
			continue
		}
		cand := name[len(name)-n:]
		if isCalendarMonthToken(cand) {
			return name[:len(name)-n-1], cand, true
		}
	}
	return "", "", false
}

func isCalendarMonthToken(s string) bool {
	switch len(s) {
	case 6:
		if !isAllASCIIDigits(s) {
			return false
		}
		t, err := time.Parse("200601", s)
		return err == nil && t.Year() >= 2000 && t.Year() <= 2100
	case 7:
		if s[4] != '_' && s[4] != '-' && s[4] != '.' {
			return false
		}
		if !isAllASCIIDigits(s[:4]) || !isAllASCIIDigits(s[5:]) {
			return false
		}
		layout := "2006" + string(s[4]) + "01"
		t, err := time.Parse(layout, s)
		return err == nil && t.Year() >= 2000 && t.Year() <= 2100
	default:
		return false
	}
}

func isDateTokenSplit(name string, s, q int) bool {
	if s >= 2 {
		d := name[s-1]
		if (d == '-' || d == '_' || d == '.') && name[s-2] >= '0' && name[s-2] <= '9' {
			// Only treat the preceding token as part of a full date (e.g.
			// 2026-12-24 or 2026.12.24 -> do not slice 12-24 or 24) when it is
			// a pure standalone 2- or 4-digit run bounded by start or a
			// delimiter, NOT a letter-prefixed identifier like "v2_2020_01".
			p := s - 2
			for p > 0 && name[p-1] >= '0' && name[p-1] <= '9' {
				p--
			}
			runLen := (s - 1) - p
			if (p == 0 || isCalendarDelim(name[p-1])) && (runLen == 2 || runLen == 4) {
				return true
			}
		}
	}
	if q >= 2 {
		pos := len(name) - q
		d := name[pos]
		if (d == '-' || d == '_' || d == '.') && name[pos+1] >= '0' && name[pos+1] <= '9' {
			p := pos + 1
			for p < len(name) && name[p] >= '0' && name[p] <= '9' {
				p++
			}
			runLen := p - (pos + 1)
			if (p == len(name) || isCalendarDelim(name[p])) && (runLen == 2 || runLen == 4) {
				return true
			}
		}
	}
	return false
}

func evalCalendarMonthOrYearPair(recCore, liveCore string, recAt, now time.Time) calendarMatchResult {
	if len(recCore) != len(liveCore) {
		return calNotCalendar
	}
	var layout string
	var recY, liveY int
	var recM, liveM int
	isYearOnly := false
	switch len(recCore) {
	case 4:
		if !isAllASCIIDigits(recCore) || !isAllASCIIDigits(liveCore) {
			return calNotCalendar
		}
		ry, _ := strconv.Atoi(recCore)
		ly, _ := strconv.Atoi(liveCore)
		if ry < 2000 || ry > 2100 || ly < 2000 || ly > 2100 {
			return calNotCalendar
		}
		layout = "2006"
		recY, liveY = ry, ly
		isYearOnly = true
	case 6:
		if !isAllASCIIDigits(recCore) || !isAllASCIIDigits(liveCore) {
			return calNotCalendar
		}
		rt, err1 := time.Parse("200601", recCore)
		lt, err2 := time.Parse("200601", liveCore)
		if err1 != nil || err2 != nil || rt.Year() < 2000 || rt.Year() > 2100 || lt.Year() < 2000 || lt.Year() > 2100 {
			return calNotCalendar
		}
		layout = "200601"
		recY, recM = rt.Year(), int(rt.Month())
		liveY, liveM = lt.Year(), int(lt.Month())
	case 7:
		if recCore[4] != liveCore[4] {
			return calNotCalendar
		}
		switch recCore[4] {
		case '_':
			layout = "2006_01"
		case '-':
			layout = "2006-01"
		case '.':
			layout = "2006.01"
		default:
			return calNotCalendar
		}
		rt, err1 := time.Parse(layout, recCore)
		lt, err2 := time.Parse(layout, liveCore)
		if err1 != nil || err2 != nil || rt.Year() < 2000 || rt.Year() > 2100 || lt.Year() < 2000 || lt.Year() > 2100 {
			return calNotCalendar
		}
		recY, recM = rt.Year(), int(rt.Month())
		liveY, liveM = lt.Year(), int(lt.Month())
	default:
		return calNotCalendar
	}
	locs := []*time.Location{time.UTC}
	if recAt.Location() != nil && recAt.Location() != time.UTC {
		locs = append(locs, recAt.Location())
	}
	if now.Location() != nil && now.Location() != time.UTC && now.Location() != recAt.Location() {
		locs = append(locs, now.Location())
	}
	for _, loc := range locs {
		if recCore == recAt.In(loc).Format(layout) && liveCore == now.In(loc).Format(layout) {
			return calMatched
		}
	}
	for _, loc := range locs {
		ra := recAt.In(loc)
		na := now.In(loc)
		if isYearOnly {
			recOff := recY - ra.Year()
			liveOff := liveY - na.Year()
			if recOff == liveOff && recOff >= -3 && recOff <= 3 {
				return calSameDistance
			}
		} else {
			recOff := (recY*12 + recM) - (ra.Year()*12 + int(ra.Month()))
			liveOff := (liveY*12 + liveM) - (na.Year()*12 + int(na.Month()))
			if recOff == liveOff && recOff >= -36 && recOff <= 36 {
				return calSameDistance
			}
		}
	}
	return calMismatch
}

func parsePlainCalendarDate(s string) (time.Time, string, bool) {
	if len(s) < 8 || len(s) > 12 {
		return time.Time{}, "", false
	}
	var layout string
	switch {
	case len(s) == 10 && s[4] == '-' && s[7] == '-':
		layout = "2006-01-02"
	case len(s) == 10 && s[4] == '.' && s[7] == '.':
		layout = "2006.01.02"
	case len(s) == 10 && s[2] == '/' && s[5] == '/':
		layout = "02/01/2006"
	case len(s) == 8 && isAllASCIIDigits(s):
		layout = "20060102"
	case len(s) == 11 && s[2] == '-' && s[6] == '-':
		layout = "02-Jan-2006"
	case len(s) == 10 && s[1] == '-' && s[5] == '-':
		layout = "2-Jan-2006"
	default:
		return time.Time{}, "", false
	}
	t, err := time.Parse(layout, s)
	if err != nil || t.Year() < 1970 || t.Year() > 2100 {
		return time.Time{}, "", false
	}
	if layout == "20060102" && t.Year() < 2000 {
		return time.Time{}, "", false
	}
	return t, layout, true
}

func isPlainCalendarDate(s string) bool {
	_, _, ok := parsePlainCalendarDate(s)
	return ok
}

func utcCalendarDayNum(y int, m time.Month, d int) int {
	return int(time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Unix() / 86400)
}

func sameCalendarYearOffset(recDate, recAnchor, liveDate, liveAnchor time.Time) bool {
	ry := recDate.Year() - recAnchor.Year()
	ly := liveDate.Year() - liveAnchor.Year()
	if ry != ly || ry == 0 || ry < -4 || ry > 4 {
		return false
	}
	return recDate.Month() == recAnchor.Month() && recDate.Day() == recAnchor.Day() &&
		liveDate.Month() == liveAnchor.Month() && liveDate.Day() == liveAnchor.Day()
}

// evalCalendarDatePair evaluates same-format plain calendar dates (including
// dot-separated "2026.12.24" and month-name "24-Dec-2026") and old RFC3339
// timestamps against (opts.RecordedAt, opts.Now). Returns calMatched for
// extended date formats matching today on both sides, calSameDistance when
// both dates sit at the same non-zero distance from their own clock (e.g.
// two years ahead), calMismatch when an old date (>400 days in the past) has
// a different distance on the two sides, and calNotCalendar otherwise.
func evalCalendarDatePair(recVal, liveVal string, opts dynamicval.Options) calendarMatchResult {
	if opts.RecordedAt.IsZero() || recVal == "" || liveVal == "" || recVal == liveVal {
		return calNotCalendar
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	rt, rLayout, rok := parsePlainCalendarDate(recVal)
	lt, lLayout, lok := parsePlainCalendarDate(liveVal)
	if rok && lok && rLayout == lLayout {
		locs := []*time.Location{time.UTC}
		if opts.RecordedAt.Location() != nil && opts.RecordedAt.Location() != time.UTC {
			locs = append(locs, opts.RecordedAt.Location())
		}
		if now.Location() != nil && now.Location() != time.UTC && now.Location() != opts.RecordedAt.Location() {
			locs = append(locs, now.Location())
		}
		extLayout := rLayout == "2006.01.02" || rLayout == "02-Jan-2006" || rLayout == "2-Jan-2006"
		sameDist := false
		allOldDiff := true
		for _, loc := range locs {
			ra := opts.RecordedAt.In(loc)
			na := now.In(loc)
			recDays := utcCalendarDayNum(rt.Year(), rt.Month(), rt.Day()) - utcCalendarDayNum(ra.Year(), ra.Month(), ra.Day())
			liveDays := utcCalendarDayNum(lt.Year(), lt.Month(), lt.Day()) - utcCalendarDayNum(na.Year(), na.Month(), na.Day())
			if recDays == 0 && liveDays == 0 {
				if extLayout {
					return calMatched
				}
				return calNotCalendar
			}
			if (recDays == liveDays || sameCalendarYearOffset(rt, ra, lt, na)) && recDays >= -4*366 && recDays <= 4*366 {
				sameDist = true
				allOldDiff = false
				continue
			}
			if recDays >= -400 && liveDays >= -400 {
				allOldDiff = false
			}
		}
		if sameDist {
			return calSameDistance
		}
		if allOldDiff {
			return calMismatch
		}
		return calNotCalendar
	}
	// Old RFC3339 timestamps (>400 days in the past) with a different distance
	// to the clock on the two sides are refused; same-distance future
	// timestamps (e.g. 2 years ahead) return calSameDistance so they are
	// served with one notice.
	if len(recVal) >= 20 && len(recVal) <= 35 && len(liveVal) >= 20 && len(liveVal) <= 35 &&
		strings.Contains(recVal, "T") && strings.Contains(liveVal, "T") {
		rts, rerr := time.Parse(time.RFC3339Nano, recVal)
		lts, lerr := time.Parse(time.RFC3339Nano, liveVal)
		if rerr == nil && lerr == nil {
			recOff := rts.Sub(opts.RecordedAt)
			liveOff := lts.Sub(now)
			diff := liveOff - recOff
			if diff < 0 {
				diff = -diff
			}
			if diff <= 10*time.Second && recOff >= -4*366*24*time.Hour && recOff <= 4*366*24*time.Hour &&
				(recOff > 400*24*time.Hour || recOff < -400*24*time.Hour) {
				return calSameDistance
			}
			if (recOff < -400*24*time.Hour || liveOff < -400*24*time.Hour) && diff > 24*time.Hour {
				return calMismatch
			}
		}
	}
	return calNotCalendar
}

func isAllASCIIDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
