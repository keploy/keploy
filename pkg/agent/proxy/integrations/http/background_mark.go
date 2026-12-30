package http

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/variables"
)

// A MISS THE APPLICATION'S BACKGROUND WORK MADE (models.MockMismatchReport.
// Background).
//
// A call no recording answered is still a miss, answered with keploy's 502
// miss response. When it is the same request as one of the set's background
// recordings (its mappings.yaml worker: and startup: mocks, of the set the
// call was marked in, as the store hands them:
// integrations.BackgroundRecordingsAt), it is one more run of the
// application's own background work, such as a health poll on a timer, made
// once more than a recording was left to answer. Its miss is marked
// Background: listed with the test's misses, it counts against no test
// (models.UnmatchedCall.CountsAgainstTest).
//
// The same request is read three ways, and no other:
//   - strictDiff: equal to the recording in method, destination, path,
//     query, headers, and body apart from learned noise, keploy.yml's noise,
//     static flaky headers, and learned/declared clock reads checked against
//     the call's clock (using learn.CallSpansOf when an intervening serve
//     narrowed ClockSpanOf);
//   - or equal to it so but at named text leaves where the recording holds
//     the recorded value of a variable the call's own test bound before the
//     call (variables.Table.Own), or the trailed ended test's own calls bound
//     (variables.Table.EndedOf at its own recordings), and the call holds
//     the value bound to it (bgBoundOnly);
//   - or equal to it so but at named text or number leaves where both hold a
//     bare epoch timestamp that tracks the set's background recordings' own
//     moments (learn.EpochTrack) and holds on one of the call's own
//     background spans (learn.EpochOffset.HoldsIn, learn.CallSpansOf).

type bgEnvMatch struct {
	mock           *models.Mock
	headerExcusals []envrewrite.HeaderExcusal
	fieldExcusals  []envrewrite.FieldExcusal
}

func collectStrictExcusals(ctx context.Context, input *req, m *models.Mock, n strictNoise, but map[string]bool) ([]envrewrite.HeaderExcusal, []envrewrite.FieldExcusal) {
	if !envrewrite.Active(ctx) || input == nil || m == nil || m.Spec.HTTPReq == nil {
		return nil, nil
	}
	k := newStrictKnown(m, n, but)
	k.envCtx = ctx
	recPath, recQuery := recordedStrictURL(m)
	livePath := ""
	var liveQuery url.Values
	if input.url != nil {
		livePath, liveQuery = input.url.Path, input.url.Query()
	}
	_, pathExc := k.pathDiffsWithExcusals(recPath, livePath)
	_, queryExc := k.queryDiffsWithExcusals(recQuery, liveQuery)
	_, hdrExc := k.headerDiffsWithExcusalsVerdict(m.Spec.HTTPReq.Header, input.header, input.sentBody(), k.n.absentVerdictFor(m), liveHost(input))
	_, bodyExc := k.bodyDiffsWithExcusals(m.Spec.HTTPReq, input)
	var fieldExc []envrewrite.FieldExcusal
	fieldExc = append(fieldExc, pathExc...)
	fieldExc = append(fieldExc, queryExc...)
	fieldExc = append(fieldExc, bodyExc...)
	return hdrExc, fieldExc
}

// isHTTPLockRenewalCall classifies distributed lock/lease renewal writes using
// the shared two-tier ClassifyLockShape helper (zero false positives on
// non-lock routes carrying generic "owner_id" or "holder" fields).
func isHTTPLockRenewalCall(input *req) bool {
	if input == nil || input.url == nil || isReadOnlyHTTPInput(input) {
		return false
	}
	bodyHint := ""
	if len(input.body) > 0 {
		bodyHint = unsafe.String(unsafe.SliceData(input.body), len(input.body))
	}
	if integrations.ClassifyLockShape(input.url.Path, bodyHint) {
		return true
	}
	return input.url.RawQuery != "" && integrations.ClassifyLockShape(input.url.Path, input.url.RawQuery)
}

type httpLockRenewalWrapSlot struct{ scopeRev uint64 }

type httpLockRenewalWrapKey struct {
	method   string
	path     string
	destHost string
	destKey  string
	lockName string
}

// httpLockRenewalWrapCache remembers the last verified outside-every-test
// bare-receipt lock renewal mock served per exact (method, path, destination,
// lockName) key within a staging so renewal N+1 can wrap cleanly once all N
// unused outside lock renewals have been consumed once each in order.
type httpLockRenewalWrapCache struct {
	mu      sync.RWMutex
	root    integrations.MockMemDb
	slotKey httpLockRenewalWrapSlot
	armed   bool
	byKey   map[httpLockRenewalWrapKey]*models.Mock
}

func httpLockRenewalWrapCacheFor(db integrations.MockMemDb) *httpLockRenewalWrapCache {
	if db == nil {
		return nil
	}
	root := unwrapHTTPCacheKeyDb(db)
	if root == nil {
		root = db
	}
	slot := httpLockRenewalWrapSlot{scopeRev: httpScopedKeepRev(db)}
	v, ok := integrations.Keep(root, slot, func() any {
		return &httpLockRenewalWrapCache{root: root, slotKey: slot}
	})
	if !ok {
		return nil
	}
	c, _ := v.(*httpLockRenewalWrapCache)
	return c
}

func (c *httpLockRenewalWrapCache) record(key httpLockRenewalWrapKey, m *models.Mock) {
	if c == nil || m == nil {
		return
	}
	c.mu.Lock()
	if c.byKey == nil {
		c.byKey = make(map[httpLockRenewalWrapKey]*models.Mock, 4)
	}
	c.byKey[key] = m
	needArm := !c.armed && c.root != nil
	if needArm {
		c.armed = true
	}
	root := c.root
	c.mu.Unlock()
	if needArm {
		integrations.WhenRestaged(root, c.slotKey, func() {
			c.mu.Lock()
			c.byKey = nil
			c.armed = false
			c.mu.Unlock()
		})
	}
}

func (c *httpLockRenewalWrapCache) lookup(key httpLockRenewalWrapKey) *models.Mock {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	m := c.byKey[key]
	c.mu.RUnlock()
	return m
}

func httpLockRenewalWrapKeyFor(input *req, live destination) httpLockRenewalWrapKey {
	if input == nil || input.url == nil {
		return httpLockRenewalWrapKey{}
	}
	return httpLockRenewalWrapKey{
		method:   input.method,
		path:     input.url.Path,
		destHost: live.host,
		destKey:  live.key,
		lockName: extractHTTPLockNameIdentity(input),
	}
}

func extractHTTPLockNameIdentity(input *req) string {
	if input == nil {
		return ""
	}
	var parts []string
	if input.url != nil && input.url.RawQuery != "" {
		q := input.url.Query()
		keys := slices.Sorted(maps.Keys(q))
		for _, k := range keys {
			if integrations.IsLockNameField(k) {
				parts = append(parts, "q:"+k+"="+strings.Join(q[k], ","))
			}
		}
	}
	if len(input.body) > 0 && len(input.body) <= 16384 && input.body[0] == '{' {
		var obj map[string]any
		if json.Unmarshal(input.body, &obj) == nil && len(obj) > 0 {
			keys := slices.Sorted(maps.Keys(obj))
			for _, k := range keys {
				if integrations.IsLockNameField(k) {
					parts = append(parts, "b:"+k+"="+fmt.Sprint(obj[k]))
				}
			}
		}
	}
	return strings.Join(parts, "|")
}

// tryHTTPOutsideLockRenewalWrap serves renewal N+1 from the staging-scoped
// wrap cache ONLY after all open-test own and unused outside lock renewals
// have been consumed once each in order, re-validating every live diff via
// dynamicval.AdmitBareReceiptWriteDiffWithOptions.
func (h *HTTP) tryHTTPOutsideLockRenewalWrap(
	ctx context.Context,
	input *req,
	mockDb integrations.MockMemDb,
	exactMatch bool,
	strict strictNoise,
	headerNoise, userBodyNoise map[string][]string,
	urlNoise []string,
) (*models.Mock, bool) {
	if isDryMatch(ctx) || !isHTTPLockRenewalCall(input) {
		return nil, false
	}
	liveDest := liveDestination(ctx, input)
	wrapKey := httpLockRenewalWrapKeyFor(input, liveDest)
	wrapMock := httpLockRenewalWrapCacheFor(mockDb).lookup(wrapKey)
	if wrapMock == nil {
		return nil, false
	}
	checkStrict := strict
	if !exactMatch {
		checkStrict = h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
	}
	if !httpLockRenewalWrapFitsLive(ctx, mockDb, input, liveDest, wrapMock, checkStrict) {
		return nil, false
	}
	if !httpFinalMayServe(ctx, mockDb, input, wrapMock, nil) {
		return nil, false
	}
	wrapped, err := withResponse(wrapMock)
	if err != nil || wrapped == nil {
		return nil, false
	}
	if dbUsed := integrations.ServingIn(ctx, mockDb); dbUsed != nil {
		_ = dbUsed.MarkMockAsUsed(*wrapMock)
	}
	return wrapped, true
}

// httpLockRenewalWrapFitsLive re-validates that every differing body leaf
// between input and a previously verified outside lock renewal mock m is
// strictly admitted by the shared dynamicval bare-receipt admit list (never
// admitting URL/header/lock-name/data-field drift).
func httpLockRenewalWrapFitsLive(ctx context.Context, mockDb integrations.MockMemDb, input *req, live destination, m *models.Mock, n strictNoise) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	diffs := strictDiff(ctx, input, live, m, n)
	if len(diffs) == 0 {
		return true
	}
	opts := integrations.DynamicValOptions(mockDb, recordedTimestampOf(m))
	if opts.Now.IsZero() {
		opts.Now = integrations.AppClockNow(mockDb, time.Now())
	}
	opts.AppZone = httpAppZoneOf(ctx)
	for _, d := range diffs {
		if d.clock || d.pattern != nil || d.why != "" {
			return false
		}
		if !strings.HasPrefix(d.diff.Path, "body.") {
			return false
		}
		field := strings.TrimPrefix(d.diff.Path, "body.")
		if idx := strings.LastIndexByte(field, '.'); idx >= 0 {
			if integrations.IsLockNameField(field[idx+1:]) {
				return false
			}
		}
		if integrations.IsLockNameField(field) {
			return false
		}
		recVal := strings.TrimSpace(unquoteStrictDiffVal(d.diff.Expected))
		liveVal := strings.TrimSpace(unquoteStrictDiffVal(d.diff.Actual))
		admitField := httpWriteAdmitFieldName(input, d.diff.Path)
		fieldOpts := opts
		fieldOpts.FieldName = admitField
		if !dynamicval.AdmitBareReceiptWriteDiffWithOptions(admitField, recVal, liveVal, fieldOpts) {
			return false
		}
	}
	return true
}

// httpCallHasBoundValues reports whether the round carries any bound test
// values that could rewrite a live token onto a recorded background call.
func httpCallHasBoundValues(mockDb integrations.MockMemDb, mark integrations.CallRound) bool {
	bv := integrations.BoundValuesAt(mockDb, mark)
	return bv != nil && len(bv.Own()) > 0
}

// isBareEpochDigitString reports whether s could parse as a bare integer Unix
// epoch in learn.EpochTrack (10, 13, 16, or 19 ASCII digits), avoiding O(N^2)
// epoch-group scans over non-epoch IDs such as "order-999999".
func isBareEpochDigitString(s string) bool {
	switch len(s) {
	case 10, 13, 16, 19:
	default:
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// markBackground marks report Background when the call (input) is the same
// request as one of the HTTP background recordings of the set it was marked
// in (mark: integrations.BackgroundRecordingsAt). heldDb is the call's held
// store (for round-scoped declared clock rules when !restaged), and mockDb is
// the underlying store that serves round-scoped background recordings and
// bound values. When the match relies on admission env rewrites, the matching
// recording's excusals are attached so the classification is explicitly visible;
// otherwise nothing else of the report is changed.
func (h *HTTP) markBackground(ctx context.Context, report *models.MockMismatchReport, input *req, heldDb, mockDb integrations.MockMemDb, mark integrations.CallRound, restaged bool, headerNoise, bodyNoise map[string][]string, urlNoise []string) {
	if report == nil || input == nil {
		return
	}
	ok, bound, envMatch := h.backgroundCall(ctx, input, heldDb, mockDb, mark, restaged, headerNoise, bodyNoise, urlNoise)
	if !ok {
		return
	}
	report.Background, report.BackgroundBound = true, bound
	if envMatch == nil || envMatch.mock == nil {
		return
	}
	exc := envrewrite.BuildFieldExcusalReport(mismatch.ProtocolHTTP, report.ActualSummary, report.Destination, envMatch.mock.Name, envMatch.headerExcusals, envMatch.fieldExcusals)
	if exc == nil {
		return
	}
	report.ClosestMock = envMatch.mock.Name
	report.FieldDiffs = nil
	report.Differs = exc.Differs
	report.FieldReasons = exc.FieldReasons
	report.Diff = exc.Diff
	if envMatch.mock.Name != "" {
		report.NextSteps = "Matched background recording " + envMatch.mock.Name + " modulo env rewrites; counts against no test."
	} else {
		report.NextSteps = "Matched a background recording modulo env rewrites; counts against no test."
	}
}

const bgKeyedStreamChunkSize = 256

func httpBackgroundLookupKeys(input *req) []string {
	if input == nil || input.url == nil {
		return nil
	}
	if len(input.body) > 0 {
		raw := httpWindowKeysForWithBodyBytes(input.method, input.url.Path, input.body)
		// Prefer the narrowest body-hashed key first so giant-cohort routes
		// hit exact-body matches in the first streamed chunk.
		exactK, coarseK, bodyK := splitHTTPWindowKeys(raw)
		var keys []string
		if bodyK != "" {
			keys = append(keys, bodyK)
		}
		if exactK != "" {
			keys = append(keys, exactK)
		}
		if coarseK != "" && coarseK != exactK {
			keys = append(keys, coarseK)
		}
		return keys
	}
	return httpWindowKeysFor(input.method, input.url.Path)
}

type bgEpochGroup struct {
	key       string
	places    []string
	but       map[string]bool
	reads     map[string][]learn.EpochRead
	firstMock *models.Mock // retained only when envActive
	dead      bool
}

func (g *bgEpochGroup) addRecording(m *models.Mock, from time.Time, leaves bgLeaves) {
	if g.dead {
		return
	}
	for _, p := range g.places {
		qv, ok := bgRecordedLeafValue(m, leaves, p, bgLeafTextOrNumber)
		if !ok {
			g.dead = true
			return
		}
		g.reads[p] = append(g.reads[p], learn.EpochRead{
			Value: qv,
			Span:  learn.Span{From: from, To: m.Spec.ReqTimestampMock},
		})
	}
}

// backgroundCall reports whether input is the same request as one of the HTTP
// background recordings of the set it was marked in (mark), read any way the
// comment above says, and, when it is so only by values its test bound, the
// places that differ by them; when env rewrites are active, a recording that
// matches without env rewrites is preferred, and otherwise envMatch carries
// the matching recording's excusals. Returns false where the store hands none.
func (h *HTTP) backgroundCall(ctx context.Context, input *req, heldDb, mockDb integrations.MockMemDb, mark integrations.CallRound, restaged bool, headerNoise, bodyNoise map[string][]string, urlNoise []string) (bool, []models.BackgroundBinding, *bgEnvMatch) {
	recs := integrations.BackgroundRecordingsAt(mockDb, mark, models.HTTP)
	envActive := envrewrite.Active(ctx)
	streamAllKind := len(urlNoise) > 0 || envActive
	var keys []string
	if !streamAllKind {
		keys = httpBackgroundLookupKeys(input)
	}
	if len(recs) == 0 && len(keys) == 0 && !streamAllKind {
		return false, nil, nil
	}
	live := liveDestination(ctx, input)
	n := h.newStrictNoiseFor(ctx, input, headerNoise, bodyNoise, urlNoise)
	// Declared clock rules belong to the call's round: do not apply a newly
	// restaged set's sources (whose mock names restart) to an earlier set's
	// recordings. Every recording returned by BackgroundRecordingsAt is a
	// background recording (worker:/startup:), whether the call landed inside
	// a test window or between tests.
	if !restaged {
		n = n.withSources(heldDb)
		// Do not excuse absent propagated, agent, or per-test excused headers
		// when classifying background misses, keeping HTTP/1 fail-closed and
		// aligned with HTTP/2.
		n.absent = nil
		n.absentVerdict = nil
		n.absentNames = nil
		n.background = func(*models.Mock) bool { return true }
	}
	spans, spansKnown := learn.CallSpansOf(ctx, input.arrived)
	var bgSpans []learn.Span
	if spansKnown {
		bgSpans = spans
	}

	var (
		matchedExact   bool
		matchedBound   []models.BackgroundBinding
		envStrict      *bgEnvMatch
		envBound       *bgEnvMatch
		envBoundPlaces []models.BackgroundBinding
		liveLeaves     bgLeaves
		liveLeavesInit bool
		bv             integrations.BoundValues
		ownHeld        []bgHeldBinding
		bvInit         bool
		seenNames      map[string]struct{}
		epochGroups    []*bgEpochGroup
		epochGroupByK  map[string]*bgEpochGroup
	)
	ensureLiveLeaves := func() bgLeaves {
		if !liveLeavesInit {
			liveLeaves = bgLeavesOf(liveParts(ctx, input), n)
			liveLeavesInit = true
		}
		return liveLeaves
	}
	ensureBoundValues := func() (integrations.BoundValues, []bgHeldBinding) {
		if !bvInit {
			bv = integrations.BoundValuesAt(mockDb, mark)
			if bv != nil {
				ownHeld = bgHeldBy(bv.Own(), "")
			}
			bvInit = true
		}
		return bv, ownHeld
	}

	evalBatch := func(batch []models.BackgroundRecording, dedupe bool) bool {
		if len(batch) == 0 {
			return true
		}
		filtered := batch
		if dedupe && len(seenNames) > 0 {
			filtered = make([]models.BackgroundRecording, 0, len(batch))
			for _, r := range batch {
				if r.Mock != nil && r.Mock.Name != "" {
					if _, dup := seenNames[r.Mock.Name]; dup {
						continue
					}
					seenNames[r.Mock.Name] = struct{}{}
				}
				filtered = append(filtered, r)
			}
			if len(filtered) == 0 {
				return true
			}
		} else if !dedupe {
			for _, r := range batch {
				if r.Mock != nil && r.Mock.Name != "" {
					if seenNames == nil {
						seenNames = make(map[string]struct{}, len(batch))
					}
					seenNames[r.Mock.Name] = struct{}{}
				}
			}
		}

		firstDiffs := make([][]strictField, len(filtered))
		anyCandidate := false
		for i, r := range filtered {
			if !bgSameShape(input, live, r.Mock, n) {
				continue
			}
			diffs := strictDiff(ctx, input, live, r.Mock, n)
			matched := len(diffs) == 0
			if !matched && bgSpans != nil && allClockDiffs(diffs) && len(strictDiffWith(ctx, input, live, r.Mock, n, nil, bgSpans)) == 0 {
				matched = true
			}
			if matched {
				if !envActive {
					matchedExact = true
					return false
				}
				he, fe := collectStrictExcusals(ctx, input, r.Mock, n, nil)
				if len(he) == 0 && len(fe) == 0 {
					matchedExact = true
					return false
				}
				if envStrict == nil {
					envStrict = &bgEnvMatch{
						mock:           r.Mock,
						headerExcusals: he,
						fieldExcusals:  fe,
					}
				}
				continue
			}
			firstDiffs[i] = diffs
			anyCandidate = true
		}
		if !anyCandidate || input.url == nil || envStrict != nil {
			return true
		}

		ll := ensureLiveLeaves()
		cachedRecLeaves := make([]*bgLeaves, len(filtered))
		leavesOf := func(i int) bgLeaves {
			if cachedRecLeaves[i] == nil {
				l := bgLeavesOf(recordedParts(filtered[i].Mock), n)
				cachedRecLeaves[i] = &l
			}
			return *cachedRecLeaves[i]
		}

		if curBV, own := ensureBoundValues(); curBV != nil {
			for i, r := range filtered {
				if len(firstDiffs[i]) == 0 {
					continue
				}
				held := own
				if tr := curBV.TrailOf(r.Mock.Name); tr.Test != "" && tr.Test != mark.Test() {
					held = append(own[:len(own):len(own)], bgHeldBy(bgMadeAt(curBV.EndedOf(tr.Test), tr.Mocks), tr.Test)...)
				}
				if len(held) == 0 {
					continue
				}
				if bound, but, ok := bgBoundOnly(ctx, r.Mock, input, live, n, firstDiffs[i], leavesOf(i), ll, held, bgSpans); ok {
					if !envActive {
						matchedExact = true
						matchedBound = bound
						return false
					}
					he, fe := collectStrictExcusals(ctx, input, r.Mock, n, but)
					if len(he) == 0 && len(fe) == 0 {
						matchedExact = true
						matchedBound = bound
						return false
					}
					if envBound == nil {
						envBoundPlaces = bound
						envBound = &bgEnvMatch{
							mock:           r.Mock,
							headerExcusals: he,
							fieldExcusals:  fe,
						}
					}
				}
			}
		}

		if bgSpans == nil || envBound != nil {
			return true
		}
		// Feed every candidate in this batch into already-discovered epoch
		// groups first, then discover any new candidate place sets in this
		// batch and seed them across all matching candidates in this batch.
		prevGroupCount := len(epochGroups)
		for i, r := range filtered {
			if len(firstDiffs[i]) == 0 {
				continue
			}
			for _, g := range epochGroups[:prevGroupCount] {
				if g.dead {
					continue
				}
				if len(strictDiffWith(ctx, input, live, r.Mock, n, g.but, bgSpans)) == 0 {
					g.addRecording(r.Mock, r.From, leavesOf(i))
				}
			}
		}
		for i, r := range filtered {
			if len(firstDiffs[i]) == 0 {
				continue
			}
			places, ok := differingHTTPPlaces(r.Mock, input, firstDiffs[i], leavesOf(i), ll, n, bgLeafTextOrNumber)
			if !ok {
				continue
			}
			// EpochTrack only matches bare integer Unix epochs (10/13/16/19
			// digits); skip building O(N^2) epoch groups when any differing
			// live leaf is not a bare epoch digit string.
			allLiveEpoch := true
			for _, p := range places {
				if !isBareEpochDigitString(ll.leaves[p].Value) {
					allLiveEpoch = false
					break
				}
			}
			if !allLiveEpoch {
				continue
			}
			key := strings.Join(places, "\x00")
			if epochGroupByK != nil && epochGroupByK[key] != nil {
				continue
			}
			but := make(map[string]bool, len(places))
			for _, p := range places {
				but[p] = true
			}
			if len(strictDiffWith(ctx, input, live, r.Mock, n, but, bgSpans)) != 0 {
				continue
			}
			g := &bgEpochGroup{
				key:    key,
				places: places,
				but:    but,
				reads:  make(map[string][]learn.EpochRead, len(places)),
			}
			if envActive {
				g.firstMock = r.Mock
			}
			if epochGroupByK == nil {
				epochGroupByK = make(map[string]*bgEpochGroup)
			}
			epochGroupByK[key] = g
			epochGroups = append(epochGroups, g)
			for j, q := range filtered {
				if j != i && !bgSameShape(input, live, q.Mock, n) {
					continue
				}
				if j == i || len(strictDiffWith(ctx, input, live, q.Mock, n, but, bgSpans)) == 0 {
					g.addRecording(q.Mock, q.From, leavesOf(j))
					if g.dead {
						break
					}
				}
			}
		}
		return true
	}

	if !evalBatch(recs, false) {
		return matchedExact, matchedBound, nil
	}
	if len(keys) > 0 || streamAllKind {
		integrations.StreamBackgroundRecordingsForKeysAt(ctx, mockDb, mark, models.HTTP, keys, bgKeyedStreamChunkSize, func(chunk []models.BackgroundRecording) bool {
			return evalBatch(chunk, true)
		})
		if matchedExact {
			return true, matchedBound, nil
		}
	}
	if envStrict != nil {
		return true, nil, envStrict
	}
	if envBound != nil {
		return true, envBoundPlaces, envBound
	}
	if len(epochGroups) == 0 || bgSpans == nil {
		return false, nil, nil
	}
	ll := ensureLiveLeaves()
	var envEpoch *bgEnvMatch
	for _, g := range epochGroups {
		if g.dead {
			continue
		}
		allOK := true
		for _, p := range g.places {
			lv := ll.leaves[p]
			off, ok := learn.EpochTrack(g.reads[p])
			if !ok || !off.HoldsIn(lv.Value, bgSpans) {
				allOK = false
				break
			}
		}
		if !allOK {
			continue
		}
		if !envActive {
			return true, nil, nil
		}
		he, fe := collectStrictExcusals(ctx, input, g.firstMock, n, g.but)
		if len(he) == 0 && len(fe) == 0 {
			return true, nil, nil
		}
		if envEpoch == nil {
			envEpoch = &bgEnvMatch{
				mock:           g.firstMock,
				headerExcusals: he,
				fieldExcusals:  fe,
			}
		}
	}
	if envEpoch != nil {
		return true, nil, envEpoch
	}
	return false, nil, nil
}

// bgSameShape is a cheap O(1) pre-filter before strictDiff: m must be a valid
// HTTP recording with the same method, destination, and (when no url noise
// regex may cross "/") path segment count as input.
func bgSameShape(input *req, live destination, m *models.Mock, n strictNoise) bool {
	if m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	if string(m.Spec.HTTPReq.Method) != input.method {
		return false
	}
	if !sameDestination(live, recordedDestination(m)) {
		return false
	}
	if len(n.url) == 0 && input.url != nil {
		recPath, _ := recordedStrictURL(m)
		if strings.Count(strings.TrimPrefix(recPath, "/"), "/") != strings.Count(strings.TrimPrefix(input.url.Path, "/"), "/") {
			return false
		}
	}
	return true
}

// allClockDiffs reports whether every difference in non-empty diffs is a
// refused learned/declared clock read.
func allClockDiffs(diffs []strictField) bool {
	for _, f := range diffs {
		if !f.clock {
			return false
		}
	}
	return true
}

// bgLeaves holds a request's extracted leaves together with every JSON path
// that traversed a key containing ".", "[" or "]" (unnamed). Tracking unnamed
// paths separately closes the map-order collision where {"a.b":...} and
// {"a":{"b":...}} share the exact path "body.a.b".
type bgLeaves struct {
	leaves  map[string]learn.Leaf
	unnamed map[string]bool
}

// bgLeavesOf extracts the request's leaves using the same path/query/header/
// body naming dialect that strictKnown checks, plus every unnamed JSON path.
func bgLeavesOf(p httpParts, n strictNoise) bgLeaves {
	s := learnNoise{url: n.url}.shape(p, "")
	var unnamed map[string]bool
	if s.Body != nil {
		unnamed = map[string]bool{}
		markUnnamedJSONPaths("body", false, s.Body, unnamed)
	}
	return bgLeaves{leaves: s.Leaves, unnamed: unnamed}
}

// markUnnamedJSONPaths records in out every JSON path that traverses an
// object key containing ".", "[" or "]". Because both {"a.b":...} and
// {"a":{"b":...}} map to "body.a.b", marking every such path deterministically
// prevents Go's random map iteration from letting a nested leaf hide a
// dotted-key collision.
func markUnnamedJSONPaths(path string, hasUnnamed bool, v interface{}, out map[string]bool) {
	switch t := v.(type) {
	case map[string]interface{}:
		if len(t) == 0 && hasUnnamed {
			out[path] = true
			return
		}
		for k, child := range t {
			markUnnamedJSONPaths(path+"."+k, hasUnnamed || strings.ContainsAny(k, ".[]"), child, out)
		}
	case []interface{}:
		if len(t) == 0 && hasUnnamed {
			out[path] = true
			return
		}
		for i, child := range t {
			markUnnamedJSONPaths(path+"["+strconv.Itoa(i)+"]", hasUnnamed, child, out)
		}
	default:
		if hasUnnamed {
			out[path] = true
		}
	}
}

type bgLeafKind uint8

const (
	// bgLeafTextOnly admits only named text (learn.String) leaves. Bound-value
	// matching uses this so numeric JSON fields (such as counters or batch
	// sizes) never match an unrelated numeric binding.
	bgLeafTextOnly bgLeafKind = iota
	// bgLeafTextOrNumber also admits bare JSON numbers (learn.Number) for
	// epoch tracking.
	bgLeafTextOrNumber
)

// bgLeafOK reports whether l is a single, named leaf permitted by kind.
func bgLeafOK(l learn.Leaf, kind bgLeafKind) bool {
	if l.Unnamed || strings.Contains(l.Value, "\x00") {
		return false
	}
	if l.Type == learn.String {
		return true
	}
	return kind == bgLeafTextOrNumber && l.Type == learn.Number
}

// leafAt returns the leaf at p from b when it exists, satisfies bgLeafOK,
// and does not collide with any unnamed JSON key path.
func (b bgLeaves) leafAt(p string, kind bgLeafKind) (learn.Leaf, bool) {
	if b.unnamed[p] {
		return learn.Leaf{}, false
	}
	l, ok := b.leaves[p]
	if !ok || !bgLeafOK(l, kind) {
		return learn.Leaf{}, false
	}
	return l, true
}

// bgRecordedHeaderValue returns the recorded value of lowerName from m's
// headers using sorted key order (matching strictKnown.headerDiffs), so
// duplicate-cased recorded headers resolve identically in both places.
func bgRecordedHeaderValue(m *models.Mock, lowerName string) (string, bool) {
	for _, name := range sortedStringKeys(m.Spec.HTTPReq.Header) {
		if strings.ToLower(name) == lowerName {
			return m.Spec.HTTPReq.Header[name], true
		}
	}
	return "", false
}

// bgRecordedLeafValue reads a leaf's text value from b at p; for a recorded
// header it resolves duplicate-cased header keys in sorted order matching
// headerDiffs while still requiring learnNoise.shape to have admitted p.
func bgRecordedLeafValue(m *models.Mock, b bgLeaves, p string, kind bgLeafKind) (string, bool) {
	if lowerName, isHdr := strings.CutPrefix(p, "header."); isHdr {
		l, ok := b.leaves[p]
		if !ok || l.Unnamed || l.Type != learn.String {
			return "", false
		}
		v, ok := bgRecordedHeaderValue(m, lowerName)
		if !ok || strings.Contains(v, "\x00") {
			return "", false
		}
		return v, true
	}
	l, ok := b.leafAt(p, kind)
	if !ok {
		return "", false
	}
	return l.Value, true
}

// differingHTTPPlaces maps strictDiff's unexcused differences between m and
// input onto exact named leaf places in recLeaves/liveLeaves. Bound-value
// matching passes bgLeafTextOnly (learn.String only); epoch tracking passes
// bgLeafTextOrNumber (also admitting bare JSON numbers). It returns ok=false
// if any non-clock difference is structural (method, destination,
// missing/extra field, type change, pattern-guarded refusal, array length,
// multi-valued query, raw body, unnamed/colliding JSON key, or disallowed
// leaf type).
func differingHTTPPlaces(m *models.Mock, input *req, diffs []strictField, recLeaves, liveLeaves bgLeaves, n strictNoise, kind bgLeafKind) ([]string, bool) {
	k := newStrictKnown(m, n, nil)
	placeSet := map[string]bool{}
	for _, f := range diffs {
		if f.clock {
			continue
		}
		if f.diff.Kind != models.DiffKindValueChanged || f.pattern != nil {
			return nil, false
		}
		p := f.diff.Path
		switch {
		case p == "path":
			recPath, _ := recordedStrictURL(m)
			rPath, lPath := k.urlPathOf(recPath), k.urlPathOf(input.url.Path)
			if len(rPath.segs) != len(lPath.segs) {
				return nil, false
			}
			read := k.pathReadings(rPath)
			for i := range rPath.segs {
				if rPath.segs[i] != lPath.segs[i] && !k.segmentMayDiffer(i, rPath, lPath, read) {
					segPlace := "url.path." + strconv.Itoa(i)
					if _, rok := recLeaves.leafAt(segPlace, bgLeafTextOnly); !rok {
						return nil, false
					}
					if _, lok := liveLeaves.leafAt(segPlace, bgLeafTextOnly); !lok {
						return nil, false
					}
					placeSet[segPlace] = true
				}
			}
		case strings.HasPrefix(p, "query."):
			qPlace := "url." + p
			rl, rok := recLeaves.leafAt(qPlace, bgLeafTextOnly)
			ll, lok := liveLeaves.leafAt(qPlace, bgLeafTextOnly)
			if !rok || !lok || rl.Value == ll.Value {
				return nil, false
			}
			placeSet[qPlace] = true
		case strings.HasPrefix(p, "header."):
			rv, rok := bgRecordedLeafValue(m, recLeaves, p, bgLeafTextOnly)
			ll, lok := liveLeaves.leafAt(p, bgLeafTextOnly)
			if !rok || !lok || rv == ll.Value {
				return nil, false
			}
			placeSet[p] = true
		case strings.HasPrefix(p, "body."):
			added := false
			for exact, rl := range recLeaves.leaves {
				if rl.Noise != p {
					continue
				}
				ll, lok := liveLeaves.leaves[exact]
				if !lok || rl.Type != ll.Type || rl.Value == ll.Value {
					continue
				}
				if k.learnedAt(exact, rl.Noise) || k.redacted(rl.Value) {
					continue
				}
				if _, ok := recLeaves.leafAt(exact, kind); !ok {
					return nil, false
				}
				if _, ok := liveLeaves.leafAt(exact, kind); !ok {
					return nil, false
				}
				placeSet[exact] = true
				added = true
			}
			if !added {
				return nil, false
			}
		default:
			// method, container, host, whole body, or non-leaf diff.
			return nil, false
		}
	}
	if len(placeSet) == 0 {
		return nil, false
	}
	return slices.Sorted(maps.Keys(placeSet)), true
}

// bgHeldBinding is a binding bgBoundOnly reads, with the test that bound it
// when that is not the call's own (test, BackgroundBinding.BoundTest): the
// ended test the recording trails.
type bgHeldBinding struct {
	variables.Binding
	test string
}

// bgHeldBy wraps each binding in bs with test ("" for the call's own test).
func bgHeldBy(bs []variables.Binding, test string) []bgHeldBinding {
	out := make([]bgHeldBinding, 0, len(bs))
	for _, b := range bs {
		out = append(out, bgHeldBinding{Binding: b, test: test})
	}
	return out
}

// bgMadeAt filters ended (a trailed test's own ended-scope bindings) to those
// bound at one of mocks (the recordings the trailed test's own list names).
func bgMadeAt(ended []variables.Binding, mocks []string) []variables.Binding {
	if len(ended) == 0 || len(mocks) == 0 {
		return nil
	}
	of := make(map[string]bool, len(mocks))
	for _, m := range mocks {
		of[m] = true
	}
	var out []variables.Binding
	for _, b := range ended {
		if of[b.Mock] {
			out = append(out, b)
		}
	}
	return out
}

// bgBoundOnly reports whether input is equal to m, as strictDiff reads it,
// but at named text leaves where m holds the recorded value of one of held
// and input holds that binding's live value; returning each such place and
// its binding.
func bgBoundOnly(ctx context.Context, m *models.Mock, input *req, live destination, n strictNoise, diffs []strictField, recLeaves, liveLeaves bgLeaves, held []bgHeldBinding, bgSpans []learn.Span) ([]models.BackgroundBinding, map[string]bool, bool) {
	places, ok := differingHTTPPlaces(m, input, diffs, recLeaves, liveLeaves, n, bgLeafTextOnly)
	if !ok {
		return nil, nil, false
	}
	but := make(map[string]bool, len(places))
	bound := make([]models.BackgroundBinding, 0, len(places))
	for _, p := range places {
		recorded, rok := bgRecordedLeafValue(m, recLeaves, p, bgLeafTextOnly)
		ll, lok := liveLeaves.leafAt(p, bgLeafTextOnly)
		if !rok || !lok {
			return nil, nil, false
		}
		b, ok := bgBoundTo(held, recorded, ll.Value)
		if !ok {
			b, ok = bgWordsBoundTo(held, recorded, ll.Value)
		}
		if !ok {
			return nil, nil, false
		}
		but[p] = true
		bound = append(bound, models.BackgroundBinding{
			Recording:  m.Name,
			Place:      p,
			Variable:   b.Name,
			BoundMock:  b.Mock,
			BoundPlace: b.Place,
			BoundTest:  b.test,
		})
	}
	if len(strictDiffWith(ctx, input, live, m, n, but, bgSpans)) != 0 {
		return nil, nil, false
	}
	return bound, but, true
}

// bgBoundTo returns the first whole-value binding in held whose Recorded
// equals recorded and whose Value equals value. It returns false when none
// exists, or when any counted binding (whole or word) in held maps recorded
// to a different live value.
func bgBoundTo(held []bgHeldBinding, recorded, value string) (bgHeldBinding, bool) {
	var found bgHeldBinding
	ok := false
	for _, b := range held {
		if b.Recorded != recorded {
			continue
		}
		whole := bgWholeBinding(b)
		_, _, isWord := bgWordAt(b)
		if !whole && !isWord {
			continue
		}
		if b.Value != value {
			return bgHeldBinding{}, false
		}
		if whole && !ok {
			found, ok = b, true
		}
	}
	return found, ok
}

// bgWholeBinding reports whether b is a named, non-clock binding of a whole
// value (no word address and no word run).
func bgWholeBinding(b bgHeldBinding) bool {
	return b.Mock != "" && len(b.Clock) == 0 && b.WordRun == "" && !strings.Contains(b.Place, "#")
}

// bgWordAt parses a named, non-clock word-level binding address (<place>#<n>,
// with no decode step) into its whole place and word index.
func bgWordAt(b bgHeldBinding) (place string, n int, ok bool) {
	if b.Mock == "" || len(b.Clock) > 0 {
		return "", 0, false
	}
	a, err := variables.ParseAddress(b.Place)
	if err != nil || a.Word < 0 || len(a.Steps) > 0 {
		return "", 0, false
	}
	return a.Place.String(), a.Word, true
}

// bgWordOf returns the word index of a word-level binding parsed by bgWordAt.
func bgWordOf(b bgHeldBinding) int {
	_, n, _ := bgWordAt(b)
	return n
}

// bgWordsBoundTo matches recorded against value when one test bound a value
// word by word at one place of one recording (for example, a UUID's five
// words bound as <place>#0..#4) and the background call carries the value
// whole. Both texts must have identical word count and separators
// (bgWordsAlike), one place's bound words in order at their relative offsets
// must cover every differing word (bgHoldsPlace), and no counted binding in
// held may map any of those recorded words to another live value.
func bgWordsBoundTo(held []bgHeldBinding, recorded, value string) (bgHeldBinding, bool) {
	rec, live, ok := bgWordsAlike(recorded, value)
	if !ok {
		return bgHeldBinding{}, false
	}
	lives := map[string]map[string]bool{}
	type place struct {
		at    string
		first bgHeldBinding
		words map[int]bgHeldBinding
		torn  bool
	}
	var places []*place
	byKey := map[string]*place{}
	for _, b := range held {
		if bgWholeBinding(b) && b.Recorded == recorded {
			return bgHeldBinding{}, false
		}
		at, n, isWord := bgWordAt(b)
		if !bgWholeBinding(b) && !isWord {
			continue
		}
		if lives[b.Recorded] == nil {
			lives[b.Recorded] = map[string]bool{}
		}
		lives[b.Recorded][b.Value] = true
		if !isWord {
			continue
		}
		key := b.test + "\x00" + b.Mock + "\x00" + at
		p := byKey[key]
		if p == nil {
			p = &place{at: at, words: map[int]bgHeldBinding{}}
			byKey[key] = p
			places = append(places, p)
		}
		if w, seen := p.words[n]; seen {
			p.torn = p.torn || w.Recorded != b.Recorded
			continue
		}
		p.words[n] = b
		if len(p.words) == 1 || n < bgWordOf(p.first) {
			p.first = b
		}
	}
	for _, p := range places {
		if p.torn {
			continue
		}
		ns := slices.Sorted(maps.Keys(p.words))
		for s := 0; s+ns[len(ns)-1]-ns[0] < len(rec); s++ {
			if !bgHoldsPlace(rec, live, s, ns, p.words) {
				continue
			}
			for _, n := range ns {
				if len(lives[p.words[n].Recorded]) != 1 {
					return bgHeldBinding{}, false
				}
			}
			found := p.first
			found.Place = p.at
			return found, true
		}
	}
	return bgHeldBinding{}, false
}

// bgHoldsPlace reports whether placing words (at sorted indices ns) starting
// at offset s in rec/live matches every bound word and leaves no other word
// differing between rec and live.
func bgHoldsPlace(rec, live []string, s int, ns []int, words map[int]bgHeldBinding) bool {
	at := make(map[int]bool, len(ns))
	for _, n := range ns {
		i := s + n - ns[0]
		if rec[i] != words[n].Recorded || live[i] != words[n].Value {
			return false
		}
		at[i] = true
	}
	for i := range rec {
		if rec[i] != live[i] && !at[i] {
			return false
		}
	}
	return true
}

// bgWordsAlike splits recorded and value via variables.Words and reports
// whether they have the same number of words and identical text before,
// between, and after every word.
func bgWordsAlike(recorded, value string) (rec, live []string, ok bool) {
	rw, lw := variables.Words(recorded), variables.Words(value)
	if len(rw) != len(lw) {
		return nil, nil, false
	}
	rec, live = make([]string, len(rw)), make([]string, len(lw))
	r, l := 0, 0
	for i := range rw {
		if recorded[r:rw[i][0]] != value[l:lw[i][0]] {
			return nil, nil, false
		}
		rec[i], live[i] = recorded[rw[i][0]:rw[i][1]], value[lw[i][0]:lw[i][1]]
		r, l = rw[i][1], lw[i][1]
	}
	return rec, live, recorded[r:] == value[l:]
}
