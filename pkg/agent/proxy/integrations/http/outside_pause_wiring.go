package http

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func isTrackerAheadStore(db integrations.MockMemDb) bool {
	if db == nil {
		return false
	}
	t, ok := db.(integrations.TrackerAheadTeller)
	return ok && t.TrackerAhead()
}

type httpOutsidePauseClaimSlot struct{ scopeRev uint64 }

// httpOutsidePauseClaims atomically reserves a keeping-door outside-of-test
// recording across concurrent replay goroutines so two simultaneous calls
// never receive the same recording before MarkMockAsUsed settles.
// Stored on the store root via ParserKeep; re-arms one-shot WhenRestaged
// outside c.mu after every restage so reused mock names across sets never stick.
type httpOutsidePauseClaims struct {
	mu       sync.Mutex
	root     integrations.MockMemDb
	slotKey  any
	armed    bool
	reserved map[string]struct{}
}

func outsidePauseClaimsFor(db integrations.MockMemDb) *httpOutsidePauseClaims {
	if db == nil {
		return nil
	}
	root := unwrapHTTPCacheKeyDb(db)
	if root == nil {
		root = db
	}
	slot := httpOutsidePauseClaimSlot{scopeRev: httpScopedKeepRev(db)}
	raw, ok := integrations.Keep(root, slot, func() any {
		return &httpOutsidePauseClaims{root: root, slotKey: slot}
	})
	if !ok {
		return nil
	}
	c, _ := raw.(*httpOutsidePauseClaims)
	return c
}

func (c *httpOutsidePauseClaims) isReserved(name string) bool {
	if c == nil || name == "" {
		return false
	}
	c.mu.Lock()
	_, ok := c.reserved[name]
	c.mu.Unlock()
	return ok
}

func (c *httpOutsidePauseClaims) tryReserve(name string) bool {
	if c == nil || name == "" {
		return true
	}
	c.mu.Lock()
	if c.reserved == nil {
		c.reserved = make(map[string]struct{}, 16)
	}
	if _, exists := c.reserved[name]; exists {
		c.mu.Unlock()
		return false
	}
	c.reserved[name] = struct{}{}
	needArm := !c.armed && c.root != nil
	if needArm {
		c.armed = true
	}
	root := c.root
	c.mu.Unlock()
	if needArm {
		key := c.slotKey
		if key == nil {
			key = httpOutsidePauseClaimSlot{}
		}
		integrations.WhenRestaged(root, key, func() {
			c.mu.Lock()
			c.reserved = nil
			c.armed = false
			c.mu.Unlock()
		})
	}
	return true
}

func (c *httpOutsidePauseClaims) unreserve(name string) {
	if c == nil || name == "" {
		return
	}
	c.mu.Lock()
	delete(c.reserved, name)
	c.mu.Unlock()
}

// httpOutsideWriteShapeKey returns a value-free shape key for an outside-of-test
// HTTP call so DecideOutsideChangedCall caches its once-per-shape
// AnswersHasData verdict per staging without leaking live request values.
func httpOutsideWriteShapeKey(input *req, live destination, idVaried bool) string {
	if input == nil || input.url == nil {
		return ""
	}
	host := strings.ToLower(strings.TrimSpace(live.host))
	if host == "" {
		host = strings.ToLower(strings.TrimSpace(live.key))
	}
	path := normalizeExactPath(input.url.Path)
	if idVaried {
		path = idKey(input.method, input.url.Path)
	}
	var b strings.Builder
	b.Grow(len(host) + len(path) + 32)
	b.WriteString("http:")
	b.WriteString(input.method)
	b.WriteByte(':')
	b.WriteString(host)
	b.WriteByte(':')
	b.WriteString(path)
	if q := cleanNonKeployQuery(input.url.Query()); len(q) > 0 {
		keys := make([]string, 0, len(q))
		for k := range q {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteByte('?')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte('&')
			}
			b.WriteString(k)
		}
	}
	if len(input.body) > 0 && len(input.body) <= maxDynamicBodyBytes {
		if doc, ok := input.decodedJSON(); ok {
			if obj, isObj := doc.(map[string]any); isObj && len(obj) > 0 {
				keys := make([]string, 0, len(obj))
				for k := range obj {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				b.WriteByte('#')
				limit := min(len(keys), 64)
				for i := 0; i < limit; i++ {
					if i > 0 {
						b.WriteByte(',')
					}
					b.WriteString(keys[i])
				}
			}
		}
	}
	return b.String()
}

func httpIsOutsideWriteMockUsed(
	mockDb integrations.MockMemDb,
	servedTracker *servedInReplayTracker,
	oneLoginTr *oneLoginCITracker,
	claims *httpOutsidePauseClaims,
	m *models.Mock,
) bool {
	if m == nil || m.Name == "" {
		return true
	}
	if claims != nil && claims.isReserved(m.Name) {
		return true
	}
	if integrations.IsRecordingUsed(mockDb, m) {
		return true
	}
	if servedTracker != nil && servedTracker.wasServedInReplay(m.Name) {
		return true
	}
	if oneLoginTr != nil && oneLoginTr.wasRuleAServed(m.Name) {
		return true
	}
	return false
}

// httpOutsideMockRepeatableInStore reports whether m can still be claimed again
// from mockDb after all unused recordings in its eligible slice are spent.
// Spend-once recordings (plain LifetimePerTest without ConsumeCursorSaturate,
// message deliveries, or evicted mocks) are refused by the store on a second
// claim; returning them into a retry-on-!claimed loop would spin forever.
// Recorder-emitted per-test recordings with ConsumeCursorSaturate (not the
// open test's own) and LifetimeSession recordings remain repeatable via
// MarkMockAsUsed / UpdateUnFilteredMock (matching match.go:8533-8541).
func httpOutsideMockRepeatableInStore(
	mockDb integrations.MockMemDb,
	m *models.Mock,
	liveSet map[*models.Mock]bool,
) bool {
	if m == nil || m.Name == "" {
		return false
	}
	if models.IsMessageDelivery(m) {
		return false
	}
	rawConfig := m.Spec.Metadata != nil && m.Spec.Metadata["type"] == "config"
	cursorKept := m.TestModeInfo.Consume == models.ConsumeCursorSaturate && m.StatesLifetime() && !integrations.OwnedByOpenTest(mockDb, m)
	if m.TestModeInfo.Lifetime == models.LifetimePerTest && !rawConfig && !isOpenAtStop(m) && !cursorKept {
		if integrations.IsRecordingUsed(mockDb, m) {
			return false
		}
		if liveSet != nil && !liveSet[m] {
			return false
		}
	}
	if liveSet != nil && !liveSet[m] && !cursorKept && integrations.IsRecordingUsed(mockDb, m) {
		return false
	}
	return true
}

// pickHTTPOutsideRepeatOrUnspent finishes a repeat-last outside-pause step
// without ever returning a recording the store has already spent and will
// refuse to re-consume. Unused recordings in eligible are always reserved
// first before falling back to repeat-last. When allowBroadUnspent is true
// (receipt-only shape where every strong-owner survivor is store-spent), it
// falls through to the earliest unused recording in broader up to curPause
// (matching the released version) and returns nil only when no unspent or repeatable
// recording exists.
func pickHTTPOutsideRepeatOrUnspent(
	mockDb integrations.MockMemDb,
	servedTracker *servedInReplayTracker,
	oneLoginTr *oneLoginCITracker,
	claims *httpOutsidePauseClaims,
	eligible []*models.Mock,
	broader []*models.Mock,
	liveSet map[*models.Mock]bool,
	allowBroadUnspent bool,
) *models.Mock {
	for _, m := range eligible {
		if !httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, m) {
			if claims == nil || claims.tryReserve(m.Name) {
				return m
			}
		}
	}
	for i := len(eligible) - 1; i >= 0; i-- {
		if (liveSet == nil || liveSet[eligible[i]]) && httpOutsideMockRepeatableInStore(mockDb, eligible[i], liveSet) {
			return eligible[i]
		}
	}
	for i := len(eligible) - 1; i >= 0; i-- {
		if httpOutsideMockRepeatableInStore(mockDb, eligible[i], liveSet) {
			return eligible[i]
		}
	}
	if allowBroadUnspent && len(broader) > 0 {
		curPause, sched, hasSched := integrations.CurrentPauseIndex(mockDb)
		var broadUpToCur []*models.Mock
		for _, m := range broader {
			if hasSched {
				if recPause, placed := integrations.RecordingPauseIndex(sched, m); placed && recPause > curPause {
					continue
				}
			}
			broadUpToCur = append(broadUpToCur, m)
		}
		if u := pickHTTPEarliestUnusedInPresentPause(mockDb, servedTracker, oneLoginTr, claims, broadUpToCur); u != nil {
			return u
		}
		for _, m := range broadUpToCur {
			if !httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, m) {
				if claims == nil || claims.tryReserve(m.Name) {
					return m
				}
			}
		}
		for i := len(broadUpToCur) - 1; i >= 0; i-- {
			if (liveSet == nil || liveSet[broadUpToCur[i]]) && httpOutsideMockRepeatableInStore(mockDb, broadUpToCur[i], liveSet) {
				return broadUpToCur[i]
			}
		}
		for i := len(broadUpToCur) - 1; i >= 0; i-- {
			if httpOutsideMockRepeatableInStore(mockDb, broadUpToCur[i], liveSet) {
				return broadUpToCur[i]
			}
		}
	}
	return nil
}

// isOutsideLoginTokenRouteOrBody reports whether input + candidates represent
// an auth/login/token exchange (e.g. /token, /oauth/token, client_assertion,
// client_secret, refresh_token, Vault/STS login) which must NEVER go through
// DecideOutsideChangedCall: it takes equal-in-everything first, then earliest
// unused of the present pause in recorded order, and once exhausted repeats
// the last recorded token with one notice per shape.
func (h *HTTP) isOutsideLoginTokenRouteOrBody(input *req, cands []*models.Mock) bool {
	if input == nil || len(cands) == 0 {
		return false
	}
	if h.isMaskedBodySignInIndistinguishable(input, cands) {
		return true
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
	if len(input.body) > 0 {
		low := strings.ToLower(string(input.body))
		if strings.Contains(low, "client_assertion=") ||
			strings.Contains(low, "grant_type=") ||
			strings.Contains(low, "refresh_token=") ||
			strings.Contains(low, "subject_token=") ||
			strings.Contains(low, "webidentitytoken=") {
			return true
		}
	}
	return false
}

func sortMocksRecordedOrder(cands []*models.Mock) []*models.Mock {
	ordered := make([]*models.Mock, 0, len(cands))
	for _, m := range cands {
		if m != nil {
			ordered = append(ordered, m)
		}
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		return recordedBefore(ordered[i], ordered[j])
	})
	return ordered
}

// outsideLoginTokenCandidateAllowed reports whether candidate m is eligible
// for an outside-of-test login/token request: either all diffs are empty/marked
// noise, or every diff is a valid login token renewal approved by
// integrations.EvalLoginTokenRenewal (same principal/claims, differing only in
// volatile token fields or masked credentials).
func (h *HTTP) outsideLoginTokenCandidateAllowed(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	live destination,
	m *models.Mock,
	n strictNoise,
	soleRecordedLogin bool,
) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	diffM := m
	if len(m.Spec.ReqBodyNoise) > 0 {
		lctx := h.newHTTPLearnedMarkContext(ctx, input, live, mockDb, nil, nil)
		effNoise := h.filterLearnedNoiseMapForCandidate(m, m.Spec.ReqBodyNoise, n, lctx)
		diffM = mockWithEffectiveReqBodyNoise(m, effNoise)
	}
	diffs := strictDiff(ctx, input, live, diffM, n)
	if len(diffs) == 0 {
		return true
	}
	return outsideWriteIsLoginOnlyRepeatWithCount(input, m, diffs, soleRecordedLogin, integrations.AppClockNow(mockDb, time.Now()))
}

// pickHTTPLoginTokenOutsidePause selects the recording for an outside-of-test
// login/token call without fuzzy likeness jumping order or re-picking a used
// recording while an unused one remains:
//  1. Earliest UNUSED recording of the present pause in recorded order (or of
//     the cohort when no window schedule is seeded), atomically claimed.
//  2. Once all recordings of the present pause (and cohort) are used: repeat
//     the last recorded token (of present pause if any exist, else cohort)
//     and emit one replay notice per call shape.
func (h *HTTP) pickHTTPLoginTokenOutsidePause(
	input *req,
	mockDb integrations.MockMemDb,
	cands []*models.Mock,
) *models.Mock {
	if len(cands) == 0 {
		return nil
	}
	ordered := sortMocksRecordedOrder(cands)
	if len(ordered) == 0 {
		return nil
	}
	servedTracker := servedInReplayFor(mockDb)
	oneLoginTr := h.oneLoginCITrackerFor(mockDb)
	claims := outsidePauseClaimsFor(mockDb)
	if isReadOnlyHTTPInput(input) {
		// Repeatable reads never single-reserve in outsidePauseClaims.
		claims = nil
	}
	curPause, sched, hasSched := integrations.CurrentPauseIndex(mockDb)

	presentPause := make([]*models.Mock, 0, len(ordered))
	upToPresent := make([]*models.Mock, 0, len(ordered))
	if hasSched {
		for _, m := range ordered {
			if recPause, placed := integrations.RecordingPauseIndex(sched, m); placed {
				if recPause > curPause {
					// Never steal a recording from a later pause (start is
					// pause 0: a call at startup never gets a pause 1+ token).
					continue
				}
				upToPresent = append(upToPresent, m)
				if recPause == curPause {
					presentPause = append(presentPause, m)
				}
			} else {
				upToPresent = append(upToPresent, m)
			}
		}
	} else {
		upToPresent = ordered
	}
	pool := presentPause
	if len(pool) == 0 {
		// Pause 0 (startup) never falls back to later pauses; if pause 0 has
		// no recorded tokens at all, upToPresent is empty and we refuse.
		pool = upToPresent
	}
	if len(pool) == 0 {
		return nil
	}

	// Pass 1: earliest UNUSED recording in recorded order, atomically reserved.
	for _, m := range pool {
		if httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, m) {
			continue
		}
		if claims != nil && !claims.tryReserve(m.Name) {
			continue
		}
		return m
	}

	// Pass 2: all recordings used -> repeat the LAST token again with one
	// notice per call shape.
	last := pool[len(pool)-1]
	if pairsTracker := h.headerPreferencePairsFor(mockDb); pairsTracker != nil && h.Logger != nil {
		shapeKey := "outside_login_repeat:" + noticeRouteKey(input, last)
		if pairsTracker.EmitNoticeOnce(shapeKey) {
			h.Logger.Info("HTTP replay notice: outside-of-test login token request exceeded recorded count; repeating the last recorded token (reported once per call shape; values omitted)",
				zap.String("route", noticeRouteKey(input, last)),
				zap.String("mock", last.Name))
		}
	}
	return last
}

// httpOutsideWriteDiffsForMock classifies the request differences between input
// and candidate m WITHOUT rejecting already-used recordings so
// DecideOutsideChangedCall always receives the full shape cohort (both used and
// unused) to classify AnswersHasData and enforce no-reuse / pause windows.
func (h *HTTP) httpOutsideWriteDiffsForMock(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	live destination,
	m *models.Mock,
	n strictNoise,
	cands []*models.Mock,
	inGap bool,
	shapeDataFree bool,
	now time.Time,
	fullOpts *dynamicval.Options,
	fullOptsReady *bool,
	readMemo *outsideReadPoolMemo,
) (diffs []integrations.OutsideWriteDiff, diffCount int, eligible bool) {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return nil, 0, false
	}
	if outsideGapPlainTextWriteBodyChanged(ctx, mockDb, input, m) {
		return nil, 0, false
	}
	maskedDiffs := strictDiff(ctx, input, live, m, n)
	if (provenswitch.On() || hasURLRedaction()) && len(maskedDiffs) > 0 && mockHasRedactedURLSlot(m) {
		return nil, 0, false
	}
	hasMarks := httpMockHasRequestNoise(m) || len(m.Spec.ReqBodyNoise) > 0 || hasGlobalNoiseMarkings(n)
	if hasMarks {
		unmaskedDiffs := strictDiff(ctx, input, live, m, unmaskedStrictNoise(n))
		if len(unmaskedDiffs) == 0 {
			return nil, 0, true
		}
		if len(maskedDiffs) == 0 {
			if !integrations.MockReplaySession(mockDb) && !isBucketNarrowed(ctx) && h.hasOtherUnmarkedSameShapeFitInSet(ctx, input, live, mockDb, n, map[string]struct{}{m.Name: {}}) {
				return nil, 0, false
			}
			return []integrations.OutsideWriteDiff{{
				Verdict:        dynamicval.VerdictAppMinted,
				MarkedOrMasked: true,
			}}, len(unmaskedDiffs), true
		}
		// Marked recording whose only remaining unmarked diffs are moved
		// calendar dates/timestamps (e.g. app-start or pause-3 read marked on
		// body.ids[] replayed one day later): verify clock distance so wrong-day
		// dates stay refused, step aside if another unmarked recording fits,
		// else accept as clock+marked.
		allDateMoved := true
		recAt := recordedTimestampOf(m)
		for _, md := range maskedDiffs {
			if strings.HasPrefix(md.diff.Path, "header.") {
				continue
			}
			rv := unquoteStrictDiffVal(md.diff.Expected)
			lv := unquoteStrictDiffVal(md.diff.Actual)
			if !isDateOrTimestampLikePair(rv, lv) {
				allDateMoved = false
				break
			}
			if !now.IsZero() && !recAt.IsZero() && !sameClockDistanceAcrossZonesHTTP(rv, recAt, lv, now) {
				allDateMoved = false
				break
			}
		}
		if allDateMoved {
			if !integrations.MockReplaySession(mockDb) && !isBucketNarrowed(ctx) && h.hasOtherUnmarkedSameShapeFitInSet(ctx, input, live, mockDb, n, map[string]struct{}{m.Name: {}}) {
				return nil, 0, false
			}
			return []integrations.OutsideWriteDiff{{
				Verdict:        dynamicval.VerdictAppMinted,
				Kind:           dynamicval.KindTimestamp,
				MarkedOrMasked: true,
			}}, len(unmaskedDiffs), true
		}
	} else if len(maskedDiffs) == 0 {
		return nil, 0, true
	}
	if skipLaterPauseConcurrentHTTPWrite(mockDb, input, m) {
		return nil, 0, false
	}
	if allDiffsAreNonEntityEphemeralAllowedByRule5(ctx, mockDb, cands, input, m, maskedDiffs) {
		if !isReadOnlyHTTPInput(input) && !integrations.OutsideTestView(mockDb) && !isTrackerAheadStore(mockDb) && hasOpenExactTest(mockDb) && integrations.InBackground(mockDb, m.Name) && !isHTTPDataFreeResp(m) {
			return nil, 0, false
		}
		return nil, 0, true
	}
	if httpArrayBodyOnlyClockOrEphemeralDiff(mockDb, input, m, maskedDiffs, false) {
		return []integrations.OutsideWriteDiff{{
			Verdict: dynamicval.VerdictAppMinted,
			Kind:    dynamicval.KindTimestamp,
		}}, len(maskedDiffs), true
	}
	for _, d := range maskedDiffs {
		if isOutsideWriteEnvOrServiceBodyKey(d.diff.Path) && outsideEnvOrServiceDiffBlocked(mockDb, m, cands, d) {
			return nil, 0, false
		}
		if isOutsideWriteTenantBodyKey(d.diff.Path) && outsideIdentityBodyDiffBlocked(mockDb, m, d) {
			return nil, 0, false
		}
	}
	if !isReadOnlyHTTPInput(input) && httpWriteDiffDisallowed(ctx, mockDb, input, m, maskedDiffs, shapeDataFree) {
		return nil, 0, false
	}
	// Answers without data (plain ack, empty 200) on writes are answered before
	// any clock check (preserving tenant/env/login isolation checked above).
	// Reads must stay on the read path so masked-URL / entity-ID rules run.
	if !isReadOnlyHTTPInput(input) && (isHTTPDataFreeWrite(input, m) || shapeDataFree) && !hasLoginTokenDiff(input, maskedDiffs) {
		return []integrations.OutsideWriteDiff{{
			Verdict: dynamicval.VerdictAppMinted,
			Kind:    dynamicval.KindTimestamp,
		}}, len(maskedDiffs), true
	}
	if len(input.body) > 0 && bytes.Contains(input.body, []byte{'['}) {
		if aoFits, _, aoOK, aoErr := strictArrayOrderUniqueFits(ctx, input, live, []*models.Mock{m}, nil, n, mockDb); aoErr == nil && aoOK && len(aoFits) == 1 {
			return []integrations.OutsideWriteDiff{{ListOrderOnly: true}}, len(maskedDiffs), true
		}
	}

	var livePath, liveRawQuery string
	var liveQuery url.Values
	if input.url != nil {
		livePath = input.url.Path
		liveRawQuery = input.url.RawQuery
		liveQuery = input.url.Query()
	}
	recAt := recordedTimestampOf(m)
	cheapOpts := dynamicval.Options{
		RecordedAt:   recAt,
		Now:          now,
		MockReplay:   integrations.MockReplaySession(mockDb),
		ClockZonePin: integrations.DynamicValClockZonePin(mockDb),
	}
	if ocp, ok := mockDb.(integrations.DynamicValObservedChangingProvider); ok {
		cheapOpts.IsObservedChanging = ocp.DynamicValObservedChanging
	}
	cheapCand, ok := evalCandidateDynamicDiffs(ctx, input, livePath, liveRawQuery, liveQuery, m, n, maskedDiffs, cheapOpts, dynamicBindingSnapshot{})
	if !cheapCand.hasClockMismatch && allStrictDiffsEmbeddedDatedTextSameNonDate(input, m, maskedDiffs, recAt, now) {
		return []integrations.OutsideWriteDiff{{
			Verdict: dynamicval.VerdictAppMinted,
			Kind:    dynamicval.KindTimestamp,
		}}, 0, true
	}
	if !ok || cheapCand.hasClockMismatch {
		if cheapCand.hasClockMismatch {
			return nil, 0, false
		}
		// Refuse tenant/org body isolation drift even on empty-object/data-free
		// receipts so another tenant's write never receives tenant alpha's mock.
		for _, d := range maskedDiffs {
			if isOutsideWriteTenantBodyKey(d.diff.Path) && outsideIdentityBodyDiffBlocked(mockDb, m, d) {
				return nil, 0, false
			}
		}
		if hasDatedTextDiffsList(input, m, maskedDiffs, recAt, now) {
			return nil, 0, false
		}
		if isHTTPDataFreeWrite(input, m) || shapeDataFree {
			return []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictUnclear}}, len(maskedDiffs), true
		}
		// Refuse remaining explicit identity body keys (e.g. user_id, owner)
		// on data-bearing shapes (never blocking app-made UUIDs, idempotency_key,
		// dedup_key, Kafka key, ?api_key=, or data-free heartbeats).
		for _, d := range maskedDiffs {
			if outsideIdentityBodyDiffBlocked(mockDb, m, d) {
				return nil, 0, false
			}
		}
		// Outside an open test, allow a plain unclear diff (e.g. seq 41->43,
		// host pod-a->pod-b, holderIdentity pod-a->pod-b, or single-rec path
		// /orders/7->/orders/9) to reach DecideOutsideChangedCall unless:
		//   - multi-recording response echoes each recording's differing ID
		//     (e.g. id:7->res:7, id:9->res:9 vs never-recorded id:90210), or
		//   - it's a multi-recording timestamped startup cohort (startup nums qty=90219).
		inOpenTest := !integrations.OutsideTestView(mockDb) && !isTrackerAheadStore(mockDb) && hasOpenExactTest(mockDb)
		if !inOpenTest && !isReadOnlyHTTPInput(input) && !hasLoginTokenDiff(input, maskedDiffs) {
			if !inGap && len(cands) > 1 && requestHasClockDateOrTime(input) && !allNonClockDiffsAreSeqCounterAllowedByRule5(ctx, mockDb, cands, input, m, maskedDiffs) {
				return nil, 0, false
			}
			if len(cands) > 1 && (responseEchoesNonClockRecordedDiffValue(mockDb, m, maskedDiffs) || anyDiffIsPlainEntityIDField(maskedDiffs) ||
				(anyDiffIsStructuredID(maskedDiffs) && !allNonClockDiffsAreSeqCounterOrHostPodOrLockOwner(maskedDiffs))) {
				return nil, 0, false
			}
			return []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictUnclear}}, len(maskedDiffs), true
		}
		if isReadOnlyHTTPInput(input) && h.outsideDiffsAllowedForReadInGapWithMemo(ctx, mockDb, input, live, m, n, cands, readMemo) {
			return []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictUnclear}}, len(maskedDiffs), true
		}
		return nil, 0, false
	}
	if !*fullOptsReady {
		*fullOpts = integrations.DynamicValOptions(mockDb, time.Time{})
		*fullOptsReady = true
	}
	evalOpts := *fullOpts
	evalOpts.RecordedAt = recAt
	if evalOpts.Now.IsZero() {
		evalOpts.Now = now
	}
	cand, ok := evalCandidateDynamicDiffs(ctx, input, livePath, liveRawQuery, liveQuery, m, n, maskedDiffs, evalOpts, dynamicBindingSnapshot{})
	if !ok || cand.hasClockMismatch {
		if !cand.hasClockMismatch && isReadOnlyHTTPInput(input) && h.outsideDiffsAllowedForReadInGapWithMemo(ctx, mockDb, input, live, m, n, cands, readMemo) {
			return []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictUnclear}}, len(maskedDiffs), true
		}
		return nil, 0, false
	}
	if cand.anyUnclear && (!cand.allUnclearIndexIncomp || cheapCand.anyUnclear) {
		if cand.allMaskedURLUnclear && !provenswitch.On() {
			return []integrations.OutsideWriteDiff{{
				Verdict:        dynamicval.VerdictAppMinted,
				MarkedOrMasked: true,
			}}, len(maskedDiffs), true
		}
		dataFree := isHTTPDataFreeWrite(input, m) || shapeDataFree
		if dataFree {
			return []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictUnclear}}, len(maskedDiffs), true
		}
		if isReadOnlyHTTPInput(input) {
			if h.outsideDiffsAllowedForReadInGapWithMemo(ctx, mockDb, input, live, m, n, cands, readMemo) {
				return []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictUnclear}}, len(maskedDiffs), true
			}
			return nil, 0, false
		}
		if !integrations.OutsideTestView(mockDb) && !isTrackerAheadStore(mockDb) {
			return nil, 0, false
		}
		// At startup (before the first test), a multi-recording timestamped
		// data-carrying cohort where live sends an unrecorded plain value
		// alongside a moved timestamp (e.g. startup nums qty=90219) defers to
		// non-consuming Rule A second look so recorded startup calls still find
		// their own recordings; pure sequence/counter diffs stay on the pause guard.
		if !inGap && len(cands) > 1 && cand.hasTimeDiff && !allNonClockDiffsAreSeqCounterAllowedByRule5(ctx, mockDb, cands, input, m, maskedDiffs) {
			return nil, 0, false
		}
		if !isReadOnlyHTTPInput(input) && len(m.Spec.Correlations) == 0 {
			if ((inGap || len(cands) > 1) && responseEchoesNonClockRecordedDiffValue(mockDb, m, maskedDiffs)) || responseEchoesAppMintedDiffValue(mockDb, m, maskedDiffs) {
				return nil, 0, false
			}
		}
		// Do not drop unused/unclear write recordings before
		// DecideOutsideChangedCall; let the shared pause function decide
		// unused-in-present-pause vs exhausted refusal vs single-recording
		// released choice.
		return []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictUnclear}}, len(maskedDiffs), true
	}
	if isReadOnlyHTTPInput(input) {
		if liveDateSig := liveReadDateSignature(input); liveDateSig != "" {
			if st := servedInReplayFor(mockDb); st != nil {
				if prevSig, okSig := st.servedDateSigOf(m.Name); okSig && prevSig != "" && prevSig != liveDateSig {
					if !st.wasServedByLookalike(m.Name) || cand.hasClockMismatch || !cand.exactTZTimeDiffs ||
						!allTimePairsNearClock(cand, recAt, now, 31*24*time.Hour) {
						return nil, 0, false
					}
				}
			}
		}
		if hasClockDateDiff(mockDb, m, maskedDiffs) && hasNonClockNonEphemeralReadDiff(mockDb, m, maskedDiffs) {
			return nil, 0, false
		}
		for _, d := range maskedDiffs {
			if strings.HasPrefix(d.diff.Path, "body.") && isOutsideWriteProtectedBodyKey(d.diff.Path) {
				if !outsideReadAppMintedEntityIDAllowed(ctx, mockDb, cands, input, m, d, readMemo) {
					return nil, 0, false
				}
			}
			if strings.HasPrefix(d.diff.Path, "query.") && isOutsideWriteEntityQueryKey(d.diff.Path) {
				if !outsideReadAppMintedEntityIDAllowed(ctx, mockDb, cands, input, m, d, readMemo) {
					return nil, 0, false
				}
			}
		}
	}
	if (cand.allTimeDiffs || cand.exactTZTimeDiffs) && !cand.hasNonDateOrTimeDiff ||
		(cand.allUnclearIndexIncomp && (cheapCand.allTimeDiffs || cheapCand.exactTZTimeDiffs) && !cheapCand.hasNonDateOrTimeDiff) {
		return []integrations.OutsideWriteDiff{{
			Verdict: dynamicval.VerdictAppMinted,
			Kind:    dynamicval.KindTimestamp,
		}}, len(maskedDiffs), true
	}
	// If the recorded write answer repeats/echoes a differing non-clock
	// request value (e.g. "wrote-<rec-uuid>"), never hand back another
	// request's echoed ID.
	if !isReadOnlyHTTPInput(input) && len(m.Spec.Correlations) == 0 && responseEchoesNonClockRecordedDiffValue(mockDb, m, maskedDiffs) {
		return nil, 0, false
	}
	return []integrations.OutsideWriteDiff{{
		Verdict: dynamicval.VerdictAppMinted,
		Kind:    dynamicval.KindUUID,
	}}, len(maskedDiffs), true
}

func httpOutsidePauseLogRefusal[T any](logger *zap.Logger, input *req, dec integrations.OutsidePauseDecision[T]) {
	if logger == nil || input == nil {
		return
	}
	path := ""
	if input.url != nil {
		path = input.url.Path
	}
	logger.Debug("HTTP outside-of-test changed call refused by shared pause guard",
		zap.String("method", input.method),
		zap.String("path", path),
		zap.String("reason", string(dec.Reason)),
		zap.Int("pause", dec.CurrentPause),
		zap.String("tickedOff", dec.TickedOff))
}

func pickHTTPEarliestUnusedInPresentPause(
	mockDb integrations.MockMemDb,
	servedTracker *servedInReplayTracker,
	oneLoginTr *oneLoginCITracker,
	claims *httpOutsidePauseClaims,
	ordered []*models.Mock,
) *models.Mock {
	curPause, sched, hasSched := integrations.CurrentPauseIndex(mockDb)
	for _, m := range ordered {
		if httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, m) {
			continue
		}
		if hasSched {
			if recPause, placed := integrations.RecordingPauseIndex(sched, m); !placed || recPause != curPause {
				continue
			}
		}
		if claims != nil && !claims.tryReserve(m.Name) {
			continue
		}
		return m
	}
	return nil
}

// selectOutsideLoginForPause narrows outside-of-test login/token candidates by
// host, person identity, workload SA, and EvalLoginTokenRenewal before picking
// the earliest unused recording of the present pause (start-up is pause 0).
//
// It returns hardRefuse=true ONLY when:
//   - a pause window schedule exists and the present pause (e.g. pause 0) has
//     zero recordings while later pauses exist (never steal a later pause), or
//   - a different readable non-workload identity (e.g. JWT sub / person) is
//     proven across every host-matching candidate.
//
// When no candidate passes EvalLoginTokenRenewal without a proven different
// identity (e.g. multi-scope opaque client_secret or /login with changed
// timestamp/otp), it returns handled=false so the base the released version path answers.
func (h *HTTP) selectOutsideLoginForPause(
	ctx context.Context,
	input *req,
	live destination,
	mockDb integrations.MockMemDb,
	n strictNoise,
	ordered []*models.Mock,
	dryCheck bool,
) (picked *models.Mock, hardRefuse bool, handled bool) {
	if len(ordered) == 0 {
		return nil, false, false
	}

	// 1. Pause-window check: start-up is pause 0; if pause 0 has zero
	// recordings while only later pauses exist, hard-refuse (never steal).
	curPause, sched, hasSched := integrations.CurrentPauseIndex(mockDb)
	if hasSched {
		anyUpToPresent := false
		for _, m := range ordered {
			if recPause, placed := integrations.RecordingPauseIndex(sched, m); !placed || recPause <= curPause {
				anyUpToPresent = true
				break
			}
		}
		if !anyUpToPresent {
			return nil, true, true
		}
	}

	// 2. Same-host-first invariant: keep the best valid destination tier.
	liveHostKnown := recordedSetHasDestination(mockDb, ordered, live)
	bestHostTier := -1
	hostCands := make([]*models.Mock, 0, len(ordered))
	for _, m := range ordered {
		ht := outsideWriteHostTier(live, m, liveHostKnown)
		if ht < 0 {
			continue
		}
		if bestHostTier < 0 || ht < bestHostTier {
			bestHostTier = ht
			hostCands = hostCands[:0]
			hostCands = append(hostCands, m)
		} else if ht == bestHostTier {
			hostCands = append(hostCands, m)
		}
	}
	if len(hostCands) == 0 {
		return nil, false, false
	}

	// 3. Indistinguishable scrambled-mask sign-ins (where obfuscation replaced
	// the body token with distinct unreadable text so recordings cannot tell
	// users apart) keep the released earliest-recording behavior.
	if h.isMaskedBodySignInIndistinguishable(input, hostCands) {
		return nil, false, false
	}

	// 4. Narrow by person identity and workload service account first so
	// multi-user and multi-SA startups never cross-serve credentials.
	liveH := buildLiveHeaderLower(input.header)
	livePerson := models.RequestPersonIdentity(liveH, string(input.body))
	_, liveIsWorkload := extractLiveWorkloadToken(input)

	cands := hostCands
	if livePerson != "" {
		var samePerson []*models.Mock
		for _, m := range cands {
			if h.cachedMockPerson(m) == livePerson {
				samePerson = append(samePerson, m)
			}
		}
		if len(samePerson) > 0 {
			cands = samePerson
		}
	}
	if len(cands) > 1 {
		cands = narrowMocksByWorkloadSA(input, cands)
	}

	// 5. Filter by EvalLoginTokenRenewal using distinct unreadable login count
	// (not raw recording count), keeping the minimum-diff identity tier (e.g.
	// exact matching AWS RoleArn with differing RoleSessionName).
	soleLogin := countDistinctUnreadableLoginsAtRoute(ordered, input) <= 1
	distinctLoginCount := 0
	if isOutsideLoginBodyRoute(input) {
		distinctLoginCount = countDistinctLoginRecordingsAtRoute(ordered, input)
	}
	type scoredLogin struct {
		mock         *models.Mock
		workloadRank int
		diffCount    int
		ciField      string
	}
	var allowed []scoredLogin
	minWorkload := -1
	minDiffs := -1
	for _, m := range cands {
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		diffM := m
		if len(m.Spec.ReqBodyNoise) > 0 {
			lctx := h.newHTTPLearnedMarkContext(ctx, input, live, mockDb, cands, nil)
			effNoise := h.filterLearnedNoiseMapForCandidate(m, m.Spec.ReqBodyNoise, n, lctx)
			diffM = mockWithEffectiveReqBodyNoise(m, effNoise)
		}
		diffs := strictDiff(ctx, input, live, diffM, n)
		ciField := ""
		if len(diffs) > 0 && !outsideWriteIsLoginOnlyRepeatWithCount(input, m, diffs, soleLogin, integrations.AppClockNow(mockDb, time.Now())) {
			lf, okCI := h.outsideCISignInFallbackAllowedWithCount(ctx, mockDb, input, live, m, n, distinctLoginCount)
			if !okCI {
				continue
			}
			ciField = lf
		}
		wr := outsideWorkloadBodyClaimDiffs(input, m)
		dc := len(diffs)
		if minWorkload < 0 || wr < minWorkload || (wr == minWorkload && dc < minDiffs) {
			minWorkload = wr
			minDiffs = dc
			allowed = allowed[:0]
			allowed = append(allowed, scoredLogin{mock: m, workloadRank: wr, diffCount: dc, ciField: ciField})
		} else if wr == minWorkload && dc == minDiffs {
			allowed = append(allowed, scoredLogin{mock: m, workloadRank: wr, diffCount: dc, ciField: ciField})
		}
	}

	if len(allowed) == 0 {
		// Only hard-refuse when a different non-workload identity (e.g. a
		// readable JWT sub/person) is proven across every host candidate AND
		// either strict proven mode is active or we are in a between-test gap
		// (preserving startup single-user CI account fallback in default mode).
		if livePerson != "" && !liveIsWorkload && (provenswitch.On() || isOutsideCallInGap(mockDb)) {
			allDiffReadablePerson := true
			for _, m := range hostCands {
				cp := h.cachedMockPerson(m)
				if cp == "" || cp == livePerson {
					allDiffReadablePerson = false
					break
				}
			}
			if allDiffReadablePerson {
				return nil, true, true
			}
		}
		return nil, false, false
	}

	bestMocks := make([]*models.Mock, len(allowed))
	ciNoticeByMock := make(map[*models.Mock]string, len(allowed))
	for i, s := range allowed {
		bestMocks[i] = s.mock
		if s.ciField != "" {
			ciNoticeByMock[s.mock] = s.ciField
		}
	}
	if dryCheck {
		// Refusal-only probe: check whether any eligible mock exists in
		// <= curPause without consuming a claims reservation.
		if hasSched {
			for _, m := range bestMocks {
				if recPause, placed := integrations.RecordingPauseIndex(sched, m); !placed || recPause <= curPause {
					return nil, false, false
				}
			}
			return nil, true, true
		}
		return nil, false, false
	}

	pickedLogin := h.pickHTTPLoginTokenOutsidePause(input, mockDb, bestMocks)
	if pickedLogin != nil {
		if liveP := extractLoginBodyPrincipal(input.body); liveP != "" {
			if tr := h.oneLoginCITrackerFor(mockDb); tr != nil {
				tr.noteBodyLoginPrincipal(loginBodyRouteKey(input), liveP)
			}
		}
		if lf := ciNoticeByMock[pickedLogin]; lf != "" {
			integrations.RecordUncertainAnswer(mockDb, models.UncertainAnswerNotice{
				Protocol: "http",
				Kind:     integrations.UncertainKindChangedValue,
				MockName: pickedLogin.Name,
				Field:    lf,
				Reason:   "single recorded login with CI credentials",
			})
		}
		return pickedLogin, false, true
	}
	return nil, true, true
}

// resolveOutsideBeforeFuzzy enforces the unified outside-of-test ordering,
// heartbeat, and login-token renewal rules BEFORE laxPasses falls through to
// sameCall / performFuzzyMatch (http/fuzzy.go:330).
//
// Between tests, text likeness (Levenshtein / Jaccard) must NEVER pick a used
// recording and must NEVER jump recorded order:
//  1. Exact equal-in-everything first (preferring earliest unused of present pause).
//  2. Login/token calls bypass DecideOutsideChangedCall: narrow by host, person,
//     workload SA, and EvalLoginTokenRenewal, then earliest unused of
//     present pause in recorded order, then the last token again with one notice.
//  3. All other calls with diffs delegate to DecideOutsideChangedCall (with
//     AnswerBytes=httpOutsidePauseAnswerBytes so the shared comparator ignores
//     receipt headers such as X-Request-Id while treating differing bodies as
//     carrying data):
//     - Data-carrying: earliest unused of present pause, refused when exhausted.
//     - Data-free heartbeat: earliest unused of present pause first, then as today.
func (h *HTTP) resolveOutsideBeforeFuzzy(
	ctx context.Context,
	input *req,
	live destination,
	mockDb integrations.MockMemDb,
	n strictNoise,
	shortListed []*models.Mock,
	outsidePool *outsidePoolEntry,
	idVaried bool,
	alreadyDecided bool,
	dryCheck bool,
) (picked *models.Mock, hardRefuse bool, handled bool) {
	if len(shortListed) == 0 || !hasOutsideGuardPhaseInfo(mockDb) {
		return nil, false, false
	}
	ctx = withLazyHTTPRule5ForStore(ctx, mockDb, shortListed, input)
	if alreadyDecided {
		// Already selected deterministically by filterOutsideChangedWriteCandidatesWithPause.
		return shortListed[0], false, true
	}

	// Gather full outside-every-test cohort (including used mocks still held in
	// outsidePool's immutable bucket so AnswersHasData sees every recorded answer
	// of the shape).
	liveShortSet := make(map[*models.Mock]bool, len(shortListed))
	for _, m := range shortListed {
		if m != nil {
			liveShortSet[m] = true
		}
	}
	allCands := shortListed
	if !isBucketNarrowed(ctx) && outsidePool != nil && input.url != nil {
		var rawBucket []*models.Mock
		if idVaried {
			rawBucket = outsidePool.idBucket(input.method, input.url.Path)
		} else {
			rawBucket = outsidePool.pathBucket(input.method, input.url.Path)
		}
		if len(rawBucket) > len(shortListed) {
			seen := make(map[*models.Mock]struct{}, len(rawBucket))
			merged := make([]*models.Mock, 0, len(rawBucket))
			for _, m := range shortListed {
				if m != nil {
					seen[m] = struct{}{}
					merged = append(merged, m)
				}
			}
			windows, _ := mockDb.(integrations.TestWindows)
			pools, _ := mockDb.(integrations.PoolMembership)
			owner, _ := mockDb.(integrations.TestOwnership)
			for _, m := range rawBucket {
				if m == nil || m.Spec.HTTPReq == nil {
					continue
				}
				if _, dup := seen[m]; dup {
					continue
				}
				if !outsideMockBelongsToNoTest(m, owner, pools, windows) {
					continue
				}
				seen[m] = struct{}{}
				merged = append(merged, m)
			}
			allCands = merged
		}
	}

	ordered := sortMocksRecordedOrder(allCands)
	if len(ordered) == 0 {
		return nil, false, false
	}
	servedTracker := servedInReplayFor(mockDb)
	oneLoginTr := h.oneLoginCITrackerFor(mockDb)
	claims := outsidePauseClaimsFor(mockDb)
	if isReadOnlyHTTPInput(input) {
		// Repeatable reads never single-reserve in outsidePauseClaims.
		claims = nil
	}
	unmaskedN := unmaskedStrictNoise(n)

	// Step 1: Equal in everything first (0 unmasked diffs).
	var exactAll []*models.Mock
	for _, m := range ordered {
		if len(strictDiff(ctx, input, live, m, unmaskedN)) == 0 {
			exactAll = append(exactAll, m)
		}
	}
	if len(exactAll) > 0 {
		exactAll = preferLatestStartupBoot(exactAll, nil, integrations.StartupCutoffOf(mockDb))
		if dryCheck {
			return nil, false, false
		}
		if isReadOnlyHTTPInput(input) {
			// Repeatable equal reads never single-reserve in claims or
			// hard-refuse concurrent callers:
			// prefer the earliest unused in present pause, else
			// earliest unused overall, else repeat the first matching row.
			if u := pickHTTPEarliestUnusedInPresentPause(mockDb, servedTracker, oneLoginTr, nil, exactAll); u != nil {
				return u, false, true
			}
			for _, m := range exactAll {
				if !httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, nil, m) {
					return m, false, true
				}
			}
			return exactAll[0], false, true
		}
		if u := pickHTTPEarliestUnusedInPresentPause(mockDb, servedTracker, oneLoginTr, claims, exactAll); u != nil {
			return u, false, true
		}
		for _, m := range exactAll {
			if !httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, m) {
				if claims == nil || claims.tryReserve(m.Name) {
					return m, false, true
				}
			}
		}
		if rep := pickHTTPOutsideRepeatOrUnspent(mockDb, servedTracker, oneLoginTr, claims, exactAll, nil, liveShortSet, false); rep != nil {
			return rep, false, true
		}
		return nil, true, true
	}

	// Step 2: Login / token routes NEVER go through DecideOutsideChangedCall.
	if h.isOutsideLoginTokenRouteOrBody(input, ordered) {
		return h.selectOutsideLoginForPause(ctx, input, live, mockDb, n, ordered, dryCheck)
	}

	// Read-only calls without a recorded pause schedule (startup-only setups
	// with no TestWindows) stay on the released path.
	if isReadOnlyHTTPInput(input) {
		if _, _, hasSched := integrations.CurrentPauseIndex(mockDb); !hasSched {
			return nil, false, false
		}
	}

	// Step 3: Narrow to same login/person (and same operation/channel when
	// unscheduled) before classifying differences and delegating to
	// DecideOutsideChangedCall.
	if !isReadOnlyOrLookupHTTPInput(input) && isOutsideCallInGap(mockDb) && !isHTTPBeforeFirstTest(mockDb) {
		kept := make([]*models.Mock, 0, len(ordered))
		for _, m := range ordered {
			if outsideGapPlainTextWriteBodyChanged(ctx, mockDb, input, m) {
				continue
			}
			kept = append(kept, m)
		}
		if len(kept) == 0 {
			return nil, true, true
		}
		ordered = kept
	}
	ordered = h.narrowHTTPOutsideShapeCohort(ctx, mockDb, input, live, n, ordered)
	if len(ordered) == 0 {
		return nil, false, false
	}
	inGap := isOutsideCallInGap(mockDb)
	now := integrations.AppClockNow(mockDb, time.Now())
	shapeDataFree := isHTTPShapeDataFreeFromAnswers(input, ordered)
	var fullOpts dynamicval.Options
	var fullOptsReady bool
	type eligEntry struct {
		mock      *models.Mock
		diffs     []integrations.OutsideWriteDiff
		diffCount int
		clean     bool
	}
	var elig []eligEntry
	curPause, sched, hasSched := integrations.CurrentPauseIndex(mockDb)
	minDiffCount := -1
	curPauseMinDiff := -1
	orderedReadMemo := newOutsideReadPoolMemo(ctx)
	for _, m := range ordered {
		wDiffs, dCount, ok := h.httpOutsideWriteDiffsForMock(ctx, mockDb, input, live, m, n, ordered, inGap, shapeDataFree, now, &fullOpts, &fullOptsReady, orderedReadMemo)
		if !ok {
			continue
		}
		if minDiffCount < 0 || dCount < minDiffCount {
			minDiffCount = dCount
		}
		if hasSched {
			if recPause, placed := integrations.RecordingPauseIndex(sched, m); placed && recPause == curPause {
				if curPauseMinDiff < 0 || dCount < curPauseMinDiff {
					curPauseMinDiff = dCount
				}
			}
		}
		elig = append(elig, eligEntry{
			mock:      m,
			diffs:     wDiffs,
			diffCount: dCount,
			clean:     !outsideWriteDiffsHaveUnclear(wDiffs),
		})
	}
	eligMocks := make([]*models.Mock, len(elig))
	for i, e := range elig {
		eligMocks[i] = e.mock
	}
	inOpenTest := !integrations.OutsideTestView(mockDb) && !isTrackerAheadStore(mockDb) && hasOpenExactTest(mockDb)
	blockedByExactOwner := outsideFilterByExactFieldOwners(mockDb, input, n, eligMocks, servedTracker, oneLoginTr, claims, inOpenTest)
	var combinedDiffs []integrations.OutsideWriteDiff
	baseFittingSet := make(map[*models.Mock]bool, len(elig))
	cleanBaseFittingSet := make(map[*models.Mock]bool, len(elig))
	fittingSet := make(map[*models.Mock]bool, len(elig))
	cleanFittingSet := make(map[*models.Mock]bool, len(elig))
	var cleanCombinedDiffs []integrations.OutsideWriteDiff
	buildFittingSets := func() {
		clear(baseFittingSet)
		clear(cleanBaseFittingSet)
		clear(fittingSet)
		clear(cleanFittingSet)
		combinedDiffs = combinedDiffs[:0]
		cleanCombinedDiffs = cleanCombinedDiffs[:0]
		servableMinDiff := -1
		for _, e := range elig {
			if blockedByExactOwner[e.mock] {
				continue
			}
			if isHTTPOutsideServableMock(mockDb, servedTracker, oneLoginTr, claims, inOpenTest, curPause, sched, hasSched, e.mock) {
				if servableMinDiff < 0 || e.diffCount < servableMinDiff {
					servableMinDiff = e.diffCount
				}
			}
		}
		targetDiff := minDiffCount
		if servableMinDiff >= 0 {
			targetDiff = servableMinDiff
		} else if curPauseMinDiff >= 0 {
			targetDiff = curPauseMinDiff
		}
		fittingHasServable := false
		cleanHasServable := false
		for _, e := range elig {
			if e.diffCount > targetDiff {
				continue
			}
			baseFittingSet[e.mock] = true
			if e.clean {
				cleanBaseFittingSet[e.mock] = true
			}
			if blockedByExactOwner[e.mock] {
				continue
			}
			isServ := isHTTPOutsideServableMock(mockDb, servedTracker, oneLoginTr, claims, inOpenTest, curPause, sched, hasSched, e.mock)
			fittingSet[e.mock] = true
			if isServ {
				fittingHasServable = true
			}
			combinedDiffs = mergeHTTPOutsideWriteDiffs(combinedDiffs, e.diffs)
			if e.clean {
				cleanFittingSet[e.mock] = true
				if isServ {
					cleanHasServable = true
				}
				cleanCombinedDiffs = mergeHTTPOutsideWriteDiffs(cleanCombinedDiffs, e.diffs)
			}
		}
		if len(cleanFittingSet) > 0 && len(cleanFittingSet) < len(fittingSet) && (cleanHasServable || !fittingHasServable) {
			clear(baseFittingSet)
			for m := range cleanBaseFittingSet {
				baseFittingSet[m] = true
			}
			clear(fittingSet)
			for m := range cleanFittingSet {
				fittingSet[m] = true
			}
			combinedDiffs = append(combinedDiffs[:0], cleanCombinedDiffs...)
		}
	}
	buildFittingSets()
	if len(fittingSet) == 0 {
		if !integrations.OutsideTestView(mockDb) && !isTrackerAheadStore(mockDb) && isNarrowOutsideHTTPWrite(input) {
			return nil, true, true
		}
		// No candidate matched the dynamic/marked/list-order rules; do not
		// fabricate a diff or block released Rule A checks on unrelated shapes.
		return nil, false, false
	}
	if len(combinedDiffs) == 0 {
		// Only non-entity ephemeral diffs (e.g. request headers) existed --
		// classify as changed so data-carrying shapes enforce no-reuse /
		// present-pause while data-free heartbeats stay OutsidePauseAsToday.
		combinedDiffs = []integrations.OutsideWriteDiff{{
			Verdict: dynamicval.VerdictAppMinted,
			Kind:    dynamicval.KindTimestamp,
		}}
	}

	dateRankByMock := make(map[*models.Mock]uint8)
	req := integrations.OutsideChangedCallRequest[*models.Mock]{
		ShapeKey:    httpOutsideWriteShapeKey(input, live, idVaried),
		Diffs:       combinedDiffs,
		MockOf:      func(m *models.Mock) *models.Mock { return m },
		AnswerBytes: httpOutsidePauseAnswerBytes,
		Fits: func(m *models.Mock) bool {
			return baseFittingSet[m] && !blockedByExactOwner[m]
		},
		IsUsed: func(m *models.Mock) bool {
			return httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, m)
		},
		CandidateDiffs: func(m *models.Mock) []integrations.OutsideWriteDiff {
			if !requestHasClockDateOrTime(input) {
				return nil
			}
			r, ok := dateRankByMock[m]
			if !ok {
				r = h.httpMockDateZoneRank(ctx, mockDb, input, live, m, n, now)
				dateRankByMock[m] = r
			}
			return httpOutsideWriteDiffsWithDateRank(combinedDiffs, r)
		},
	}
	fittingOrdered := make([]*models.Mock, 0, len(fittingSet))
	for _, m := range ordered {
		if fittingSet[m] {
			fittingOrdered = append(fittingOrdered, m)
		}
	}
	for attempt := 0; attempt <= len(ordered); attempt++ {
		if attempt > 0 {
			// Lost claim: recompute owner filter and servable diff tier with
			// fresh live servable state.
			blockedByExactOwner = outsideFilterByExactFieldOwners(mockDb, input, n, eligMocks, servedTracker, oneLoginTr, claims, inOpenTest)
			buildFittingSets()
		}
		var dec integrations.OutsidePauseDecision[*models.Mock]
		if inOpenTest {
			dec = integrations.DecideInOpenTestOutsideChangedCall(mockDb, req, ordered)
		} else {
			dec = integrations.DecideOutsideChangedCall(mockDb, req, ordered)
		}
		switch dec.Action {
		case integrations.OutsidePauseServe:
			if dryCheck {
				return nil, false, false
			}
			if !claims.tryReserve(dec.Mock.Name) {
				continue
			}
			return dec.Mock, false, true
		case integrations.OutsidePauseRefuse:
			if !inGap && !isReadOnlyOrLookupHTTPInput(input) && dec.Reason == integrations.OutsidePauseRefuseAllUsed && !outsideWriteDiffsHaveAppMinted(combinedDiffs) {
				return nil, false, false
			}
			if isReadOnlyOrLookupHTTPInput(input) && allOutsideDiffsAppMadeOrUnclear(combinedDiffs) {
				if exactInSet, _ := findExactHTTPMatchInRecordedSet(mockDb, input, live); !exactInSet {
					if fb := h.pickHTTPOutsideChangedReadFallback(mockDb, input, fittingOrdered, servedTracker, oneLoginTr, claims, dryCheck); fb != nil {
						return fb, false, true
					}
					if dryCheck {
						return nil, false, false
					}
				}
			}
			httpOutsidePauseLogRefusal(h.Logger, input, dec)
			return nil, true, true
		case integrations.OutsidePauseAsToday:
			// Data-free heartbeat (e.g. {"ok":true} with changing X-Request-Id):
			// take earliest unused of present pause in recorded order first,
			// never stealing a later pause; once exhausted, repeat the last
			// eligible fitting recording as today.
			curPause, sched, hasSched := integrations.CurrentPauseIndex(mockDb)
			var eligible []*models.Mock
			for _, m := range ordered {
				if !fittingSet[m] {
					continue
				}
				if hasSched {
					if recPause, placed := integrations.RecordingPauseIndex(sched, m); placed && recPause > curPause {
						continue
					}
				}
				eligible = append(eligible, m)
			}
			if len(eligible) == 0 {
				return nil, true, true
			}
			if dryCheck {
				return nil, false, false
			}
			if u := pickHTTPEarliestUnusedInPresentPause(mockDb, servedTracker, oneLoginTr, claims, eligible); u != nil {
				return u, false, true
			}
			for _, m := range eligible {
				if !httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, m) {
					if claims == nil || claims.tryReserve(m.Name) {
						return m, false, true
					}
				}
			}
			if rep := pickHTTPOutsideRepeatOrUnspent(mockDb, servedTracker, oneLoginTr, claims, eligible, ordered, liveShortSet, true); rep != nil {
				return rep, false, true
			}
			return nil, true, true
		case integrations.OutsidePauseFallbackReleased:
			if len(ordered) == 1 {
				m := ordered[0]
				if inGap && isNarrowOutsideHTTPWrite(input) {
					if curPause, sched, hasSched := integrations.CurrentPauseIndex(mockDb); hasSched {
						if recPause, placed := integrations.RecordingPauseIndex(sched, m); placed && recPause != curPause && !isHTTPDataFreeWrite(input, m) && !outsideMockInCurrentOpenWindow(inOpenTest, curPause, sched, m) {
							return nil, true, true
						}
					}
					if !isHTTPDataFreeWrite(input, m) {
						if httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, m) {
							return nil, true, true
						}
						if dryCheck {
							return nil, false, false
						}
						if !claims.tryReserve(m.Name) {
							return nil, true, true
						}
						return m, false, true
					}
				} else if !dryCheck && !httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, m) {
					if claims.tryReserve(m.Name) {
						return m, false, true
					}
				}
				if dryCheck {
					return nil, false, false
				}
				if !httpOutsideMockRepeatableInStore(mockDb, m, liveShortSet) {
					return nil, true, true
				}
				return m, false, true
			}
			if dryCheck {
				return nil, false, false
			}
			fallbackCands := ordered
			if len(fittingOrdered) > 0 {
				fallbackCands = fittingOrdered
			}
			if curP, sch, hasS := integrations.CurrentPauseIndex(mockDb); hasS {
				var eligible []*models.Mock
				for _, m := range fallbackCands {
					if recP, placed := integrations.RecordingPauseIndex(sch, m); !placed || recP <= curP {
						eligible = append(eligible, m)
					}
				}
				if len(eligible) == 0 {
					return nil, true, true
				}
				fallbackCands = eligible
			}
			if u := pickHTTPEarliestUnusedInPresentPause(mockDb, servedTracker, oneLoginTr, claims, fallbackCands); u != nil {
				return u, false, true
			}
			if rep := pickHTTPOutsideRepeatOrUnspent(mockDb, servedTracker, oneLoginTr, claims, fallbackCands, ordered, liveShortSet, shapeDataFree); rep != nil {
				return rep, false, true
			}
			return nil, true, true
		}
	}
	return nil, true, true
}

// filterOutsideChangedWriteCandidatesWithPause wires
// integrations.DecideOutsideChangedCall into HTTP/1.1's released outside-test
// changed-write path (match.go:4192 and :4519). When hardRefuse is true,
// callers must refuse immediately without falling through to receipt fallback
// or Rule A second look.
func (h *HTTP) filterOutsideChangedWriteCandidatesWithPause(
	ctx context.Context,
	input *req,
	live destination,
	mockDb integrations.MockMemDb,
	n strictNoise,
	cands []*models.Mock,
	outsidePool *outsidePoolEntry,
	idVaried bool,
) ([]*models.Mock, bool) {
	if len(cands) == 0 {
		return nil, false
	}
	// Preserve bare unit-test stubs that carry no replay-phase metadata.
	if !hasOutsideGuardPhaseInfo(mockDb) {
		return h.filterOutsideChangedWriteCandidates(ctx, input, live, mockDb, n, cands), false
	}
	// Row 118: if an exact byte-equal recording exists anywhere in the full
	// recorded set while none of cands is byte-equal, refuse unrelated outside
	// recordings.
	if !isBucketNarrowed(ctx) && (len(h.byteEqualBodyMatches(input.body, cands)) == 0 || len(input.body) == 0) {
		if exactInSet, _ := findExactHTTPMatchInRecordedSet(mockDb, input, live); exactInSet {
			hasExactInCands := false
			livePath := normalizeExactPath(input.url.Path)
			liveQuery := input.url.Query()
			for _, m := range cands {
				if m == nil || m.Spec.HTTPReq == nil {
					continue
				}
				if mp, okP := recordedURLPath(m.Spec.HTTPReq.URL); okP && normalizeExactPath(mp) == livePath &&
					bytes.Equal(recordedBody(m.Spec.HTTPReq), input.body) &&
					recordedQueryEqual(m.Spec.HTTPReq.URL, m.Spec.HTTPReq.URLParams, liveQuery) {
					hasExactInCands = true
					break
				}
			}
			if !hasExactInCands {
				return nil, false
			}
		}
	}

	// Build full shape cohort including any delete-door-spent mocks still
	// retained in outsidePool's immutable bucket so AnswersHasData is accurate
	// even if the first recording of a shape was consumed by an equal call.
	allCands := cands
	if !isBucketNarrowed(ctx) && outsidePool != nil && input.url != nil {
		var rawBucket []*models.Mock
		if idVaried {
			rawBucket = outsidePool.idBucket(input.method, input.url.Path)
		} else {
			rawBucket = outsidePool.pathBucket(input.method, input.url.Path)
		}
		if len(rawBucket) > len(cands) {
			seen := make(map[*models.Mock]struct{}, len(rawBucket))
			merged := make([]*models.Mock, 0, len(rawBucket))
			for _, m := range cands {
				if m != nil {
					seen[m] = struct{}{}
					merged = append(merged, m)
				}
			}
			for _, m := range rawBucket {
				if m == nil {
					continue
				}
				if _, dup := seen[m]; dup {
					continue
				}
				seen[m] = struct{}{}
				merged = append(merged, m)
			}
			allCands = merged
		}
	}

	windows, _ := mockDb.(integrations.TestWindows)
	pools, _ := mockDb.(integrations.PoolMembership)
	owner, _ := mockDb.(integrations.TestOwnership)
	servedTracker := servedInReplayFor(mockDb)
	oneLoginTr := h.oneLoginCITrackerFor(mockDb)
	claims := outsidePauseClaimsFor(mockDb)
	if isReadOnlyHTTPInput(input) {
		// Repeatable reads never single-reserve in outsidePauseClaims.
		claims = nil
	}
	liveHostKnown := recordedSetHasDestination(mockDb, allCands, live)
	liveH := buildLiveHeaderLower(input.header)
	liveLoginKnownInCands := anyFitHasExactLogin(allCands, liveH)
	livePerson := models.RequestPersonIdentity(liveH, string(input.body))
	namelessPersonPref := livePerson == "" && h.namelessPersonPreferred(input, allCands)
	livePersonKnownInCands := false
	var readableLoginGuard *outsideWriteReadableLoginGuard
	ensureLoginGuard := func() *outsideWriteReadableLoginGuard {
		if readableLoginGuard == nil {
			readableLoginGuard = h.newOutsideWriteReadableLoginGuard(input, live, mockDb, n, allCands, liveH, nil, nil)
		}
		return readableLoginGuard
	}

	var structEligible []*models.Mock
	for _, m := range allCands {
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		if !outsideMockBelongsToNoTest(m, owner, pools, windows) {
			continue
		}
		if outsideWriteHostTier(live, m, liveHostKnown) < 0 {
			continue
		}
		if !outsideWriteTenantHeadersMatch(input, m, n) && ensureLoginGuard().blocksDiffTenant(input, m, n) {
			continue
		}
		structEligible = append(structEligible, m)
		if livePerson != "" && h.cachedMockPerson(m) == livePerson {
			livePersonKnownInCands = true
		}
	}
	if len(structEligible) > 0 && h.isOutsideLoginTokenRouteOrBody(input, structEligible) {
		picked, hardRefuse, handled := h.selectOutsideLoginForPause(ctx, input, live, mockDb, n, sortMocksRecordedOrder(structEligible), false)
		if handled {
			if hardRefuse || picked == nil {
				return nil, true
			}
			return []*models.Mock{picked}, false
		}
		return h.filterOutsideChangedWriteCandidates(ctx, input, live, mockDb, n, cands), false
	}

	inGap := isOutsideCallInGap(mockDb)
	now := integrations.AppClockNow(mockDb, time.Now())
	var fullOpts dynamicval.Options
	var fullOptsReady bool
	isJSONBody := len(input.body) > 0 && pkg.IsJSON(input.body)

	type rankedOutsideCand struct {
		mock         *models.Mock
		hostTier     int
		loginRank    int
		personRank   int
		workloadRank int
		diffCount    int
		diffs        []integrations.OutsideWriteDiff
		noticeFields []string
	}
	shapeDataFree := isHTTPShapeDataFreeFromAnswers(input, allCands)
	ranked := make([]rankedOutsideCand, 0, len(structEligible))
	readMemo := newOutsideReadPoolMemo(ctx)
	for _, m := range structEligible {
		ht := outsideWriteHostTier(live, m, liveHostKnown)
		lr, changedLogins := outsideWriteLoginRank(input, m, n)
		if lr >= 2 && ensureLoginGuard().blocksDiffReadable(m) {
			continue
		}
		if liveLoginKnownInCands && lr > 0 && !anyFitHasExactLogin([]*models.Mock{m}, liveH) && !outsideWriteCredentialMasked(m, n) {
			continue
		}
		pr := 0
		cp := h.cachedMockPerson(m)
		if livePerson != "" {
			if livePersonKnownInCands && cp != "" && cp != livePerson {
				continue
			}
			if cp != livePerson {
				pr = 1
			}
		} else if namelessPersonPref && cp != "" {
			pr = 1
		}
		if isJSONBody {
			if bm, bErr := h.PerformBodyMatch(ctx, []*models.Mock{m}, input.body); bErr != nil || len(bm) == 0 {
				continue
			}
		}
		wDiffs, dCount, ok := h.httpOutsideWriteDiffsForMock(ctx, mockDb, input, live, m, n, allCands, inGap, shapeDataFree, now, &fullOpts, &fullOptsReady, readMemo)
		if !ok {
			continue
		}
		var notices []string
		if ht == 2 {
			notices = append(notices, "host")
		}
		if lr > 0 || len(changedLogins) > 0 {
			notices = append(notices, changedLogins...)
		}
		ranked = append(ranked, rankedOutsideCand{
			mock:         m,
			hostTier:     ht,
			loginRank:    lr,
			personRank:   pr,
			workloadRank: outsideWorkloadBodyClaimDiffs(input, m),
			diffCount:    dCount,
			diffs:        wDiffs,
			noticeFields: notices,
		})
	}
	if len(ranked) == 0 {
		return nil, false
	}

	// Keep the winning (hostTier, personRank, workloadRank, loginRank) group,
	// computing the diffCount ceiling over UNUSED candidates first so a used
	// recording that happens to have fewer diffs never hides unused recordings
	// of the same shape (while retaining both used and unused <= maxDiffCount
	// so DecideOutsideChangedCall always receives the full shape cohort).
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].hostTier != ranked[j].hostTier {
			return ranked[i].hostTier < ranked[j].hostTier
		}
		if ranked[i].personRank != ranked[j].personRank {
			return ranked[i].personRank < ranked[j].personRank
		}
		if ranked[i].workloadRank != ranked[j].workloadRank {
			return ranked[i].workloadRank < ranked[j].workloadRank
		}
		if ranked[i].loginRank != ranked[j].loginRank {
			return ranked[i].loginRank < ranked[j].loginRank
		}
		if ranked[i].diffCount != ranked[j].diffCount {
			return ranked[i].diffCount < ranked[j].diffCount
		}
		return recordedBefore(ranked[i].mock, ranked[j].mock)
	})
	top := ranked[0]
	minUnusedDiff := -1
	for _, r := range ranked {
		if r.hostTier != top.hostTier || r.personRank != top.personRank ||
			r.workloadRank != top.workloadRank || r.loginRank != top.loginRank {
			continue
		}
		if !httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, r.mock) {
			if minUnusedDiff < 0 || r.diffCount < minUnusedDiff {
				minUnusedDiff = r.diffCount
			}
		}
	}
	maxDiff := top.diffCount
	if minUnusedDiff > maxDiff {
		maxDiff = minUnusedDiff
	}
	// Keep the winning (hostTier, personRank, workloadRank, loginRank) group in
	// wholeShape so DecideOutsideChangedCall sees the full shape cohort, while
	// computing the fewest-difference Fits tier over the present pause when it
	// has any candidates (falling back to all pauses otherwise) so a used
	// recording from an earlier pause never hides the present pause's unused
	// recording (Q16), while within one pause a second A never steals B (Q20).
	curPause, sched, hasSched := integrations.CurrentPauseIndex(mockDb)
	var wholeTier []rankedOutsideCand
	curPauseMinDiff := -1
	for _, r := range ranked {
		if r.hostTier == top.hostTier && r.personRank == top.personRank &&
			r.workloadRank == top.workloadRank && r.loginRank == top.loginRank &&
			r.diffCount <= maxDiff {
			wholeTier = append(wholeTier, r)
			if hasSched {
				if recPause, placed := integrations.RecordingPauseIndex(sched, r.mock); placed && recPause == curPause {
					if curPauseMinDiff < 0 || r.diffCount < curPauseMinDiff {
						curPauseMinDiff = r.diffCount
					}
				}
			}
		}
	}
	wholeTierMocks := make([]*models.Mock, 0, len(wholeTier))
	for _, r := range wholeTier {
		wholeTierMocks = append(wholeTierMocks, r.mock)
	}
	inOpenTest := !integrations.OutsideTestView(mockDb) && !isTrackerAheadStore(mockDb) && hasOpenExactTest(mockDb)
	blockedByExactOwner := outsideFilterByExactFieldOwners(mockDb, input, n, wholeTierMocks, servedTracker, oneLoginTr, claims, inOpenTest)
	var fitTier []rankedOutsideCand
	baseTierSet := make(map[*models.Mock]bool, len(wholeTier))
	servableMinDiff := -1
	for _, r := range wholeTier {
		if blockedByExactOwner[r.mock] {
			continue
		}
		if isHTTPOutsideServableMock(mockDb, servedTracker, oneLoginTr, claims, inOpenTest, curPause, sched, hasSched, r.mock) {
			if servableMinDiff < 0 || r.diffCount < servableMinDiff {
				servableMinDiff = r.diffCount
			}
		}
	}
	targetDiff := top.diffCount
	if servableMinDiff >= 0 {
		targetDiff = servableMinDiff
	} else if curPauseMinDiff >= 0 {
		targetDiff = curPauseMinDiff
	}
	for _, r := range wholeTier {
		if r.diffCount <= targetDiff {
			baseTierSet[r.mock] = true
			if !blockedByExactOwner[r.mock] {
				fitTier = append(fitTier, r)
			}
		}
	}
	if !n.noiseStrict && len(fitTier) > 1 && len(input.body) > 0 {
		fitMocks := make([]*models.Mock, len(fitTier))
		for i, r := range fitTier {
			fitMocks[i] = r.mock
		}
		if narrowed := narrowFitsByWordSkeleton(ctx, mockDb, input, live, n, fitMocks, nil, nil); len(narrowed) > 0 && len(narrowed) < len(fitTier) {
			keep := make(map[*models.Mock]bool, len(narrowed))
			for _, nm := range narrowed {
				keep[nm] = true
			}
			filtered := make([]rankedOutsideCand, 0, len(narrowed))
			for _, r := range fitTier {
				if keep[r.mock] {
					filtered = append(filtered, r)
				}
			}
			if len(filtered) > 0 {
				fitTier = filtered
				baseTierSet = keep
			}
		}
	}

	shapeCands := make([]*models.Mock, len(wholeTier))
	for i, r := range wholeTier {
		shapeCands[i] = r.mock
	}
	fittingCands := make([]*models.Mock, len(fitTier))
	noticesByMock := make(map[*models.Mock][]string, len(fitTier))
	var combinedDiffs []integrations.OutsideWriteDiff
	for i, r := range fitTier {
		fittingCands[i] = r.mock
		if len(r.noticeFields) > 0 {
			noticesByMock[r.mock] = r.noticeFields
		}
		combinedDiffs = mergeHTTPOutsideWriteDiffs(combinedDiffs, r.diffs)
	}
	if len(combinedDiffs) == 0 {
		// Equal / non-entity-only request: stay strictly within the winning
		// fittingCands tier (never fall back to unrelated operations in cands).
		return h.filterOutsideChangedWriteCandidates(ctx, input, live, mockDb, n, fittingCands), false
	}

	// Hand the winning call-shape cohort in recorded order to
	// DecideOutsideChangedCall, reporting per-recording fit via Fits.
	wholeShape := sortMocksRecordedOrder(shapeCands)
	fittingOrdered := sortMocksRecordedOrder(fittingCands)

	dateRankByMock := make(map[*models.Mock]uint8)
	req := integrations.OutsideChangedCallRequest[*models.Mock]{
		ShapeKey:    httpOutsideWriteShapeKey(input, live, idVaried),
		Diffs:       combinedDiffs,
		MockOf:      func(m *models.Mock) *models.Mock { return m },
		AnswerBytes: httpOutsidePauseAnswerBytes,
		Fits: func(m *models.Mock) bool {
			return baseTierSet[m] && !blockedByExactOwner[m]
		},
		IsUsed: func(m *models.Mock) bool {
			return httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, m)
		},
		CandidateDiffs: func(m *models.Mock) []integrations.OutsideWriteDiff {
			if !requestHasClockDateOrTime(input) {
				return nil
			}
			r, ok := dateRankByMock[m]
			if !ok {
				r = h.httpMockDateZoneRank(ctx, mockDb, input, live, m, n, now)
				dateRankByMock[m] = r
			}
			return httpOutsideWriteDiffsWithDateRank(combinedDiffs, r)
		},
	}
	for attempt := 0; attempt <= len(wholeShape); attempt++ {
		if attempt > 0 {
			// Lost claim: recompute owner filter with fresh live servable state.
			blockedByExactOwner = outsideFilterByExactFieldOwners(mockDb, input, n, wholeTierMocks, servedTracker, oneLoginTr, claims, inOpenTest)
		}
		var dec integrations.OutsidePauseDecision[*models.Mock]
		if inOpenTest {
			dec = integrations.DecideInOpenTestOutsideChangedCall(mockDb, req, wholeShape)
		} else {
			dec = integrations.DecideOutsideChangedCall(mockDb, req, wholeShape)
		}
		switch dec.Action {
		case integrations.OutsidePauseServe:
			picked := dec.Mock
			if !claims.tryReserve(picked.Name) {
				continue
			}
			if pairsTracker := h.headerPreferencePairsFor(mockDb); pairsTracker != nil && h.Logger != nil {
				if nf := noticesByMock[picked]; len(nf) > 0 {
					sort.Strings(nf)
					uniq := slices.Compact(nf)
					shapeKey := "outside_write_hdr:" + noticeRouteKey(input, picked) + ":" + strings.Join(uniq, ",")
					if pairsTracker.EmitNoticeOnce(shapeKey) {
						h.Logger.Info("HTTP replay notice: outside-of-test changed write answered with changed login or host header (reported once per call shape; values omitted)",
							zap.String("route", noticeRouteKey(input, picked)),
							zap.Strings("headers", uniq))
					}
				}
			}
			return []*models.Mock{picked}, false

		case integrations.OutsidePauseRefuse:
			if !inGap && dec.Reason == integrations.OutsidePauseRefuseAllUsed && !outsideWriteDiffsHaveAppMinted(combinedDiffs) {
				return nil, false
			}
			if isReadOnlyOrLookupHTTPInput(input) && allOutsideDiffsAppMadeOrUnclear(combinedDiffs) {
				if exactInSet, _ := findExactHTTPMatchInRecordedSet(mockDb, input, live); !exactInSet {
					if fb := h.pickHTTPOutsideChangedReadFallback(mockDb, input, fittingOrdered, servedTracker, oneLoginTr, claims, false); fb != nil {
						return []*models.Mock{fb}, false
					}
				}
			}
			httpOutsidePauseLogRefusal(h.Logger, input, dec)
			return nil, true

		case integrations.OutsidePauseFallbackReleased:
			if len(fittingOrdered) == 1 {
				m := fittingOrdered[0]
				if inGap {
					if curPause, sched, hasSched := integrations.CurrentPauseIndex(mockDb); hasSched {
						if recPause, placed := integrations.RecordingPauseIndex(sched, m); placed && recPause != curPause && !isHTTPDataFreeWrite(input, m) && !outsideMockInCurrentOpenWindow(inOpenTest, curPause, sched, m) {
							return nil, true
						}
					}
					if !isHTTPDataFreeWrite(input, m) {
						if httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, m) || !claims.tryReserve(m.Name) {
							return nil, true
						}
						return []*models.Mock{m}, false
					}
				} else if !httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, m) {
					if claims.tryReserve(m.Name) {
						return []*models.Mock{m}, false
					}
				}
			}
			releasedCands := fittingOrdered
			if curP, sch, hasS := integrations.CurrentPauseIndex(mockDb); hasS {
				var eligible []*models.Mock
				for _, m := range releasedCands {
					if recP, placed := integrations.RecordingPauseIndex(sch, m); !placed || recP <= curP {
						eligible = append(eligible, m)
					}
				}
				if len(eligible) == 0 {
					return nil, true
				}
				releasedCands = eligible
			}
			return h.filterOutsideChangedWriteCandidates(ctx, input, live, mockDb, n, releasedCands), false

		default: // OutsidePauseAsToday (data-free heartbeat / plain ack)
			if u := pickHTTPEarliestUnusedInPresentPause(mockDb, servedTracker, oneLoginTr, claims, fittingOrdered); u != nil {
				return []*models.Mock{u}, false
			}
			if unused := h.filterOutsideChangedWriteCandidates(ctx, input, live, mockDb, n, fittingOrdered); len(unused) > 0 {
				return unused, false
			}
			liveCandsSet := make(map[*models.Mock]bool, len(cands))
			for _, m := range cands {
				if m != nil {
					liveCandsSet[m] = true
				}
			}
			if rep := pickHTTPOutsideRepeatOrUnspent(mockDb, servedTracker, oneLoginTr, claims, fittingOrdered, wholeShape, liveCandsSet, true); rep != nil {
				return []*models.Mock{rep}, false
			}
			return nil, true
		}
	}
	return nil, true
}

// shouldEnforceHTTPOutsidePauseInStrict reports whether strictDynamicValServe
// should delegate candidate selection to integrations.DecideOutsideChangedCall
// (outside-test calls, announced-not-open TrackerAhead window, or late
// background writes whose candidates are all outside-every-test recordings).
func (h *HTTP) shouldEnforceHTTPOutsidePauseInStrict(
	mockDb integrations.MockMemDb,
	input *req,
	own func(*models.Mock) bool,
	fits []*models.Mock,
	pool []*models.Mock,
) bool {
	if mockDb == nil || input == nil || !hasOutsideGuardPhaseInfo(mockDb) {
		return false
	}
	isOutside := integrations.OutsideTestView(mockDb) || isTrackerAheadStore(mockDb)
	if !isNarrowOutsideHTTPWrite(input) {
		// Also enforce for ALL outside-of-test calls (login/token renewal,
		// GET/POST heartbeats hbhead/hbbody) under KEPLOY_PROVEN=1 so strict
		// never jumps recorded order or steals a later pause, and for open-test
		// read/lookup calls when strict dynamicval found no direct fits but a
		// noise-marked outside recording exists in pool.
		if isOutside {
			return true
		}
		if len(fits) == 0 && isReadOnlyOrLookupHTTPInput(input) {
			if _, _, hasSched := integrations.CurrentPauseIndex(mockDb); hasSched {
				for _, pm := range pool {
					if pm != nil && (own == nil || !own(pm)) && !integrations.OwnedByOpenTest(mockDb, pm) &&
						(len(pm.Spec.ReqBodyNoise) > 0 || httpMockHasRequestNoise(pm)) {
						return true
					}
				}
			}
		}
		return false
	}
	if isOutside {
		return true
	}
	if len(fits) == 0 {
		_, _, ok := integrations.CurrentPauseIndex(mockDb)
		return ok
	}
	for _, m := range fits {
		if m == nil {
			continue
		}
		if (own != nil && own(m)) || !integrations.IsOutsideEveryTestRecording(mockDb, m) {
			return false
		}
	}
	return true
}

// allFitsNonWorkerOutside reports whether fits is non-empty and none of its
// candidates is a ServeExactWorker background heartbeat (which legitimately
// shares a route with an open test's own recordings).
func allFitsNonWorkerOutside(mockDb integrations.MockMemDb, fits []*models.Mock) bool {
	if len(fits) == 0 || mockDb == nil {
		return false
	}
	for _, m := range fits {
		if m == nil || integrations.InBackground(mockDb, m.Name) {
			return false
		}
	}
	return true
}

func shouldSkipUnbeatableStopForOutsidePause(
	mockDb integrations.MockMemDb,
	input *req,
	own func(*models.Mock) bool,
	m *models.Mock,
) bool {
	if m == nil || mockDb == nil || input == nil || !hasOutsideGuardPhaseInfo(mockDb) || !isNarrowOutsideHTTPWrite(input) {
		return false
	}
	if own != nil && own(m) {
		return false
	}
	if !integrations.OutsideTestView(mockDb) && !isTrackerAheadStore(mockDb) && !integrations.IsOutsideEveryTestRecording(mockDb, m) {
		return false
	}
	_, _, hasSched := integrations.CurrentPauseIndex(mockDb)
	return hasSched
}

// decideHTTPOutsidePauseForStrict runs DecideOutsideChangedCall on the full
// outside-every-test cohort of input's shape in strictDynamicValServeModeCore
// (covering KEPLOY_PROVEN=1, announced-not-open TrackerAhead windows, and late
// background writes arriving right after the next test opened).
func (h *HTTP) decideHTTPOutsidePauseForStrict(
	ctx context.Context,
	input *req,
	live destination,
	pool []*models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
	fits []*models.Mock,
) (action integrations.OutsidePauseAction, picked *models.Mock, handled bool) {
	if !h.shouldEnforceHTTPOutsidePauseInStrict(mockDb, input, own, fits, pool) {
		return integrations.OutsidePauseAsToday, nil, false
	}

	seen := make(map[*models.Mock]struct{}, len(pool)+len(fits))
	raw := make([]*models.Mock, 0, len(pool)+len(fits))
	addCand := func(m *models.Mock) {
		if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil || !hasHTTPResponseOrSpilled(m) || hasVariables(m) {
			return
		}
		if string(m.Spec.HTTPReq.Method) != input.method {
			return
		}
		if own != nil && own(m) {
			return
		}
		if !integrations.IsOutsideEveryTestRecording(mockDb, m) {
			return
		}
		if _, dup := seen[m]; dup {
			return
		}
		seen[m] = struct{}{}
		raw = append(raw, m)
	}
	for _, m := range fits {
		addCand(m)
	}
	for _, m := range pool {
		addCand(m)
	}
	if !isBucketNarrowed(ctx) || len(raw) == 0 {
		if otPool, _, okOT := integrations.OutsideTestPool(mockDb, models.HTTP); okOT {
			for _, m := range otPool {
				addCand(m)
			}
		}
	}
	if len(raw) == 0 {
		return integrations.OutsidePauseAsToday, nil, false
	}

	var livePath string
	var liveQuery url.Values
	if input.url != nil {
		livePath = input.url.Path
		liveQuery = input.url.Query()
	}
	idVaried := false
	exactRoute := make([]*models.Mock, 0, len(raw))
	dynRoute := make([]*models.Mock, 0, len(raw))
	for _, m := range raw {
		if mockMatchesExactPathAndQuery(input, m) {
			exactRoute = append(exactRoute, m)
		} else if mayFitDynamicRoute(livePath, liveQuery, m, n) || isBucketNarrowed(ctx) {
			dynRoute = append(dynRoute, m)
		}
	}
	routeCands := exactRoute
	if len(routeCands) == 0 {
		routeCands = dynRoute
		idVaried = true
	}
	if len(routeCands) == 0 {
		return integrations.OutsidePauseAsToday, nil, false
	}
	hasOwnRouteCand := false
	if own != nil {
		for _, m := range pool {
			if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil ||
				string(m.Spec.HTTPReq.Method) != input.method || !own(m) {
				continue
			}
			if len(exactRoute) > 0 {
				if mockMatchesExactPathAndQuery(input, m) {
					hasOwnRouteCand = true
					break
				}
			} else if mockMatchesExactPathAndQuery(input, m) || mayFitDynamicRoute(livePath, liveQuery, m, n) {
				hasOwnRouteCand = true
				break
			}
		}
	}

	// Step 1: Equal in everything first (0 unmasked diffs) -> let strict serve
	// the exact match normally.
	unmaskedN := unmaskedStrictNoise(n)
	for _, m := range routeCands {
		if len(strictDiff(ctx, input, live, m, unmaskedN)) == 0 {
			return integrations.OutsidePauseAsToday, nil, false
		}
	}
	// Row 118: if an exact recording for this call exists elsewhere in the
	// full recorded set (e.g. an ended test's mock), never serve an unrelated
	// outside recording in its place -- except when strictDynamicValServe already
	// verified an exact clock-distance shift (e.g. 2026-11 + 1 month == 2026-12).
	if !isBucketNarrowed(ctx) && (len(fits) == 0 || !requestHasClockDateOrTime(input)) {
		if exactInSet, _ := findExactHTTPMatchInRecordedSet(mockDb, input, live); exactInSet {
			return integrations.OutsidePauseRefuse, nil, true
		}
	}
	// When no recorded pause schedule exists and strictDynamicValServe already
	// selected clock-distance fits for a date/time request (e.g. +1d 7-night
	// shift or +1mo year-month shift), preserve strictDynamicValServe's exact
	// clock-distance ranking instead of collapsing by raw diffCount.
	if len(fits) > 0 && requestHasClockDateOrTime(input) {
		if _, _, hasSched := integrations.CurrentPauseIndex(mockDb); !hasSched {
			return integrations.OutsidePauseAsToday, nil, false
		}
	}

	if h.isOutsideLoginTokenRouteOrBody(input, routeCands) {
		pickedLogin, hardRefuse, handled := h.selectOutsideLoginForPause(ctx, input, live, mockDb, n, sortMocksRecordedOrder(routeCands), false)
		if handled {
			if hardRefuse || pickedLogin == nil {
				return integrations.OutsidePauseRefuse, nil, true
			}
			return integrations.OutsidePauseServe, pickedLogin, true
		}
		return integrations.OutsidePauseAsToday, nil, false
	}

	// Read-only calls without a recorded pause schedule stay on the released
	// strict path when strict dynamicval already found fits; when len(fits)==0
	// outside a test (e.g. startup/gap fresh customer_id query), still evaluate
	// DecideOutsideChangedCall / outsideDiffsAllowedForReadInGap.
	if isReadOnlyHTTPInput(input) {
		if _, _, hasSched := integrations.CurrentPauseIndex(mockDb); !hasSched &&
			(len(fits) > 0 || (!integrations.OutsideTestView(mockDb) && !isTrackerAheadStore(mockDb))) {
			return integrations.OutsidePauseAsToday, nil, false
		}
	}
	if !isNarrowOutsideHTTPWrite(input) && len(fits) == 0 {
		hasMarkedRouteCand := false
		for _, rc := range routeCands {
			if rc != nil && (len(rc.Spec.ReqBodyNoise) > 0 || httpMockHasRequestNoise(rc)) {
				hasMarkedRouteCand = true
				break
			}
		}
		allowOutsideReadOrDataFree := (isReadOnlyHTTPInput(input) && (integrations.OutsideTestView(mockDb) || isTrackerAheadStore(mockDb) || hasMarkedRouteCand)) ||
			isHTTPShapeDataFreeFromAnswers(input, routeCands)
		if allowOutsideReadOrDataFree && isReadOnlyHTTPInput(input) {
			for _, rc := range routeCands {
				if ((provenswitch.On() || hasURLRedaction()) && mockHasRedactedURLSlot(rc)) || (!hasMarkedRouteCand && mockMayHaveMaskedURL(rc)) {
					allowOutsideReadOrDataFree = false
					break
				}
			}
		}
		if !allowOutsideReadOrDataFree {
			return integrations.OutsidePauseAsToday, nil, false
		}
	}

	servedTracker := servedInReplayFor(mockDb)
	oneLoginTr := h.oneLoginCITrackerFor(mockDb)
	claims := outsidePauseClaimsFor(mockDb)
	if isReadOnlyHTTPInput(input) {
		// Repeatable reads never single-reserve in outsidePauseClaims.
		claims = nil
	}
	liveHostKnown := recordedSetHasDestination(mockDb, routeCands, live)
	inGap := isOutsideCallInGap(mockDb) || !integrations.OutsideTestView(mockDb)
	now := integrations.AppClockNow(mockDb, time.Now())
	var fullOpts dynamicval.Options
	var fullOptsReady bool
	isJSONBody := len(input.body) > 0 && pkg.IsJSON(input.body)

	routeCands = h.narrowHTTPOutsideShapeCohort(ctx, mockDb, input, live, n, routeCands)
	if len(routeCands) == 0 {
		return integrations.OutsidePauseAsToday, nil, false
	}
	shapeDataFree := isHTTPShapeDataFreeFromAnswers(input, routeCands)
	type strictElig struct {
		mock      *models.Mock
		diffs     []integrations.OutsideWriteDiff
		diffCount int
		clean     bool
		allMarked bool
	}
	var elig []strictElig
	curPause, sched, hasSched := integrations.CurrentPauseIndex(mockDb)
	minDiffCount := -1
	curPauseMinDiff := -1
	readMemo := newOutsideReadPoolMemo(ctx)
	for _, m := range routeCands {
		if outsideWriteHostTier(live, m, liveHostKnown) < 0 {
			continue
		}
		if isJSONBody {
			if bm, bErr := h.PerformBodyMatch(ctx, []*models.Mock{m}, input.body); bErr != nil || len(bm) == 0 {
				continue
			}
		}
		wDiffs, dCount, ok := h.httpOutsideWriteDiffsForMock(ctx, mockDb, input, live, m, n, routeCands, inGap, shapeDataFree, now, &fullOpts, &fullOptsReady, readMemo)
		if !ok {
			continue
		}
		if minDiffCount < 0 || dCount < minDiffCount {
			minDiffCount = dCount
		}
		if hasSched {
			if recPause, placed := integrations.RecordingPauseIndex(sched, m); placed && recPause == curPause {
				if curPauseMinDiff < 0 || dCount < curPauseMinDiff {
					curPauseMinDiff = dCount
				}
			}
		}
		isAllMarked := len(wDiffs) > 0 && (len(m.Spec.ReqBodyNoise) > 0 || httpMockHasRequestNoise(m))
		if isAllMarked {
			for _, wd := range wDiffs {
				if !wd.MarkedOrMasked {
					isAllMarked = false
					break
				}
			}
		}
		elig = append(elig, strictElig{
			mock:      m,
			diffs:     wDiffs,
			diffCount: dCount,
			clean:     !outsideWriteDiffsHaveUnclear(wDiffs),
			allMarked: isAllMarked,
		})
	}
	eligMocks := make([]*models.Mock, len(elig))
	for i, e := range elig {
		eligMocks[i] = e.mock
	}
	inOpenTest := !integrations.OutsideTestView(mockDb) && !isTrackerAheadStore(mockDb) && hasOpenExactTest(mockDb)
	blockedByExactOwner := outsideFilterByExactFieldOwners(mockDb, input, n, eligMocks, servedTracker, oneLoginTr, claims, inOpenTest)
	shapeCands := make([]*models.Mock, 0, len(elig))
	baseFittingSet := make(map[*models.Mock]bool, len(elig))
	cleanBaseFittingSet := make(map[*models.Mock]bool, len(elig))
	fittingSet := make(map[*models.Mock]bool, len(elig))
	cleanShapeCands := make([]*models.Mock, 0, len(elig))
	cleanFittingSet := make(map[*models.Mock]bool, len(elig))
	var combinedDiffs []integrations.OutsideWriteDiff
	var cleanCombinedDiffs []integrations.OutsideWriteDiff
	buildFittingSets := func() {
		shapeCands = shapeCands[:0]
		clear(baseFittingSet)
		clear(cleanBaseFittingSet)
		clear(fittingSet)
		cleanShapeCands = cleanShapeCands[:0]
		clear(cleanFittingSet)
		combinedDiffs = combinedDiffs[:0]
		cleanCombinedDiffs = cleanCombinedDiffs[:0]
		servableMinDiff := -1
		for _, e := range elig {
			if blockedByExactOwner[e.mock] {
				continue
			}
			if isHTTPOutsideServableMock(mockDb, servedTracker, oneLoginTr, claims, inOpenTest, curPause, sched, hasSched, e.mock) {
				if servableMinDiff < 0 || e.diffCount < servableMinDiff {
					servableMinDiff = e.diffCount
				}
			}
		}
		targetDiff := minDiffCount
		if servableMinDiff >= 0 {
			targetDiff = servableMinDiff
		} else if curPauseMinDiff >= 0 {
			targetDiff = curPauseMinDiff
		}
		fittingHasServable := false
		cleanHasServable := false
		for _, e := range elig {
			if e.diffCount > targetDiff {
				continue
			}
			baseFittingSet[e.mock] = true
			if e.clean {
				cleanBaseFittingSet[e.mock] = true
			}
			if blockedByExactOwner[e.mock] {
				continue
			}
			isServ := isHTTPOutsideServableMock(mockDb, servedTracker, oneLoginTr, claims, inOpenTest, curPause, sched, hasSched, e.mock)
			shapeCands = append(shapeCands, e.mock)
			fittingSet[e.mock] = true
			if isServ {
				fittingHasServable = true
			}
			combinedDiffs = mergeHTTPOutsideWriteDiffs(combinedDiffs, e.diffs)
			if e.clean {
				cleanShapeCands = append(cleanShapeCands, e.mock)
				cleanFittingSet[e.mock] = true
				if isServ {
					cleanHasServable = true
				}
				cleanCombinedDiffs = mergeHTTPOutsideWriteDiffs(cleanCombinedDiffs, e.diffs)
			}
		}
		if len(cleanFittingSet) > 0 && len(cleanFittingSet) < len(fittingSet) && (cleanHasServable || !fittingHasServable) {
			shapeCands = append(shapeCands[:0], cleanShapeCands...)
			clear(baseFittingSet)
			for m := range cleanBaseFittingSet {
				baseFittingSet[m] = true
			}
			combinedDiffs = append(combinedDiffs[:0], cleanCombinedDiffs...)
		}
	}
	buildFittingSets()
	if len(shapeCands) == 0 {
		if integrations.ExactServing(mockDb) && integrations.RecordedWindowScheduleOf(mockDb) != nil &&
			!integrations.OutsideTestView(mockDb) && !isTrackerAheadStore(mockDb) &&
			isNarrowOutsideHTTPWrite(input) && len(routeCands) > 0 &&
			(!hasOwnRouteCand || allFitsNonWorkerOutside(mockDb, fits)) {
			return integrations.OutsidePauseRefuse, nil, true
		}
		return integrations.OutsidePauseAsToday, nil, false
	}
	if len(combinedDiffs) == 0 {
		// Fits with no differences to judge (equal from outside): take the
		// earliest unused recording of the present pause (or current open
		// window) rather than refusing.
		orderedShape := sortMocksRecordedOrder(shapeCands)
		if u := pickHTTPEarliestUnusedInPresentPause(mockDb, servedTracker, oneLoginTr, claims, orderedShape); u != nil {
			return integrations.OutsidePauseServe, u, true
		}
		if inOpenTest {
			if curPause, sched, hasSched := integrations.CurrentPauseIndex(mockDb); hasSched {
				for _, m := range orderedShape {
					if outsideMockInCurrentOpenWindow(true, curPause, sched, m) &&
						!httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, m) &&
						claims.tryReserve(m.Name) {
						return integrations.OutsidePauseServe, m, true
					}
				}
			}
			if isReadOnlyHTTPInput(input) && len(orderedShape) > 0 {
				if fb := h.pickHTTPOutsideChangedReadFallback(mockDb, input, orderedShape, servedTracker, oneLoginTr, nil, false); fb != nil {
					return integrations.OutsidePauseServe, fb, true
				}
			}
		}
		return integrations.OutsidePauseAsToday, nil, false
	}

	wholeShape := sortMocksRecordedOrder(routeCands)

	dateRankByMock := make(map[*models.Mock]uint8)
	req := integrations.OutsideChangedCallRequest[*models.Mock]{
		ShapeKey:    httpOutsideWriteShapeKey(input, live, idVaried),
		Diffs:       combinedDiffs,
		MockOf:      func(m *models.Mock) *models.Mock { return m },
		AnswerBytes: httpOutsidePauseAnswerBytes,
		Fits: func(m *models.Mock) bool {
			return baseFittingSet[m] && !blockedByExactOwner[m]
		},
		IsUsed: func(m *models.Mock) bool {
			return httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, m)
		},
		CandidateDiffs: func(m *models.Mock) []integrations.OutsideWriteDiff {
			if !requestHasClockDateOrTime(input) {
				return nil
			}
			r, ok := dateRankByMock[m]
			if !ok {
				r = h.httpMockDateZoneRank(ctx, mockDb, input, live, m, n, now)
				dateRankByMock[m] = r
			}
			return httpOutsideWriteDiffsWithDateRank(combinedDiffs, r)
		},
	}
	markedOutsideSet := make(map[*models.Mock]bool)
	var markedOutsideElig []*models.Mock
	for _, e := range elig {
		if e.allMarked && e.mock != nil && !blockedByExactOwner[e.mock] && !integrations.OwnedByOpenTest(mockDb, e.mock) {
			markedOutsideSet[e.mock] = true
			markedOutsideElig = append(markedOutsideElig, e.mock)
		}
	}
	for attempt := 0; attempt <= len(wholeShape); attempt++ {
		if attempt > 0 {
			// Lost claim: recompute owner filter and servable diff tier with
			// fresh live servable state.
			blockedByExactOwner = outsideFilterByExactFieldOwners(mockDb, input, n, eligMocks, servedTracker, oneLoginTr, claims, inOpenTest)
			buildFittingSets()
		}
		var dec integrations.OutsidePauseDecision[*models.Mock]
		if inOpenTest {
			dec = integrations.DecideInOpenTestOutsideChangedCall(mockDb, req, wholeShape)
		} else {
			dec = integrations.DecideOutsideChangedCall(mockDb, req, wholeShape)
		}
		allMarkedLookupRead := (isReadOnlyOrLookupHTTPInput(input) || (len(shapeCands) > 0 && isHTTPDataFreeWrite(input, shapeCands[0]))) && len(combinedDiffs) > 0
		if allMarkedLookupRead {
			for _, d := range combinedDiffs {
				if !d.MarkedOrMasked {
					allMarkedLookupRead = false
					break
				}
			}
		}
		hasMarkedOutsideRepeatable := len(markedOutsideElig) > 0 && (isReadOnlyOrLookupHTTPInput(input) || isHTTPDataFreeWrite(input, markedOutsideElig[0]))
		switch dec.Action {
		case integrations.OutsidePauseServe:
			if !integrations.OwnedByOpenTest(mockDb, dec.Mock) &&
				((allMarkedLookupRead) || (markedOutsideSet[dec.Mock] && (isReadOnlyOrLookupHTTPInput(input) || isHTTPDataFreeWrite(input, dec.Mock)))) {
				return integrations.OutsidePauseServe, dec.Mock, true
			}
			if claims != nil && !claims.tryReserve(dec.Mock.Name) {
				continue
			}
			if isHTTPLockRenewalCall(input) && !integrations.OwnedByOpenTest(mockDb, dec.Mock) &&
				integrations.IsOutsideEveryTestRecording(mockDb, dec.Mock) &&
				isHTTPDataFreeWrite(input, dec.Mock) {
				httpLockRenewalWrapCacheFor(mockDb).record(httpLockRenewalWrapKeyFor(input, live), dec.Mock)
			}
			return integrations.OutsidePauseServe, dec.Mock, true
		case integrations.OutsidePauseRefuse:
			if allMarkedLookupRead || hasMarkedOutsideRepeatable {
				hasUnusedOwn := false
				if inOpenTest {
					for _, sm := range wholeShape {
						if sm != nil && integrations.OwnedByOpenTest(mockDb, sm) && !req.IsUsed(sm) {
							hasUnusedOwn = true
							break
						}
					}
				}
				if !inOpenTest || !hasUnusedOwn {
					candPool := shapeCands
					if hasMarkedOutsideRepeatable {
						candPool = markedOutsideElig
					}
					var bestEarlier *models.Mock
					for _, sm := range sortMocksRecordedOrder(candPool) {
						if sm == nil || blockedByExactOwner[sm] || integrations.RefusesAnswer(mockDb, sm) || integrations.OwnedByOpenTest(mockDb, sm) {
							continue
						}
						if len(sm.Spec.ReqBodyNoise) == 0 && !httpMockHasRequestNoise(sm) {
							continue
						}
						if !hasSched {
							return integrations.OutsidePauseServe, sm, true
						}
						if rp, placed := integrations.RecordingPauseIndex(sched, sm); placed {
							if rp == curPause {
								return integrations.OutsidePauseServe, sm, true
							}
							if (rp == 0 || rp < curPause) && bestEarlier == nil {
								bestEarlier = sm
							}
						} else if bestEarlier == nil {
							bestEarlier = sm
						}
					}
					if bestEarlier != nil {
						return integrations.OutsidePauseServe, bestEarlier, true
					}
				}
			}
			if !allMarkedLookupRead && !hasMarkedOutsideRepeatable && (isReadOnlyHTTPInput(input) || !isNarrowOutsideHTTPWrite(input)) && allOutsideDiffsAppMadeOrUnclear(combinedDiffs) {
				if fb := h.pickHTTPOutsideChangedReadFallback(mockDb, input, sortMocksRecordedOrder(shapeCands), servedTracker, oneLoginTr, claims, false); fb != nil {
					return integrations.OutsidePauseServe, fb, true
				}
				// Repeatable equal-answer ephemeral-only read inside an open
				// test (e.g. GET /own/settings?request_id=<uuid> with 1 narrowed
				// candidate already served once): repeat the same recording
				// instead of refusing.
				if isReadOnlyHTTPInput(input) && len(shapeCands) > 0 && allDiffsAreNonEntityEphemeral(strictDiff(ctx, input, live, shapeCands[0], n)) {
					return integrations.OutsidePauseServe, shapeCands[0], true
				}
			}
			httpOutsidePauseLogRefusal(h.Logger, input, dec)
			return integrations.OutsidePauseRefuse, nil, true
		case integrations.OutsidePauseFallbackReleased:
			if allMarkedLookupRead || hasMarkedOutsideRepeatable {
				hasUnusedOwn := false
				if inOpenTest {
					for _, sm := range wholeShape {
						if sm != nil && integrations.OwnedByOpenTest(mockDb, sm) && !req.IsUsed(sm) {
							hasUnusedOwn = true
							break
						}
					}
				}
				if !inOpenTest || !hasUnusedOwn {
					candPool := shapeCands
					if hasMarkedOutsideRepeatable {
						candPool = markedOutsideElig
					}
					var bestEarlier *models.Mock
					for _, sm := range sortMocksRecordedOrder(candPool) {
						if sm == nil || blockedByExactOwner[sm] || integrations.RefusesAnswer(mockDb, sm) || integrations.OwnedByOpenTest(mockDb, sm) {
							continue
						}
						if len(sm.Spec.ReqBodyNoise) == 0 && !httpMockHasRequestNoise(sm) {
							continue
						}
						if !hasSched {
							return integrations.OutsidePauseServe, sm, true
						}
						if rp, placed := integrations.RecordingPauseIndex(sched, sm); placed {
							if rp == curPause {
								return integrations.OutsidePauseServe, sm, true
							}
							if (rp == 0 || rp < curPause) && bestEarlier == nil {
								bestEarlier = sm
							}
						} else if bestEarlier == nil {
							bestEarlier = sm
						}
					}
					if bestEarlier != nil {
						return integrations.OutsidePauseServe, bestEarlier, true
					}
				}
			}
			if len(shapeCands) == 1 {
				m := shapeCands[0]
				if isReadOnlyHTTPInput(input) && (inGap || integrations.OutsideTestView(mockDb)) && allOutsideDiffsAppMadeOrUnclear(combinedDiffs) {
					if fb := h.pickHTTPOutsideChangedReadFallback(mockDb, input, shapeCands, servedTracker, oneLoginTr, claims, false); fb != nil {
						return integrations.OutsidePauseServe, fb, true
					}
				}
				if inGap && isNarrowOutsideHTTPWrite(input) {
					if curPause, sched, hasSched := integrations.CurrentPauseIndex(mockDb); hasSched {
						if recPause, placed := integrations.RecordingPauseIndex(sched, m); placed && recPause != curPause && !isHTTPDataFreeWrite(input, m) && !outsideMockInCurrentOpenWindow(inOpenTest, curPause, sched, m) {
							return integrations.OutsidePauseRefuse, nil, true
						}
					}
					if httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, m) || !claims.tryReserve(m.Name) {
						return integrations.OutsidePauseRefuse, nil, true
					}
					return integrations.OutsidePauseServe, m, true
				}
			}
			return integrations.OutsidePauseFallbackReleased, nil, false
		default: // OutsidePauseAsToday (data-free heartbeat / plain ack)
			// Never override a strict dynamicval miss on a data-carrying call
			// (e.g. an unlearned plain-word body diff in retry/kept-learning
			// tests) by turning OutsidePauseAsToday into OutsidePauseServe.
			// Data-free writes (plain ack / empty 200) are answered even when
			// strictDynamicValServe skipped them on a clock check.
			if len(fits) == 0 && !shapeDataFree && (len(shapeCands) == 0 || !isHTTPDataFreeWrite(input, shapeCands[0])) {
				return integrations.OutsidePauseAsToday, nil, false
			}
			orderedShape := sortMocksRecordedOrder(shapeCands)
			if u := pickHTTPEarliestUnusedInPresentPause(mockDb, servedTracker, oneLoginTr, claims, orderedShape); u != nil {
				return integrations.OutsidePauseServe, u, true
			}
			curPause, sched, hasSched := integrations.CurrentPauseIndex(mockDb)
			var eligible []*models.Mock
			for _, m := range orderedShape {
				if hasSched {
					if recPause, placed := integrations.RecordingPauseIndex(sched, m); placed && recPause > curPause {
						continue
					}
				}
				eligible = append(eligible, m)
			}
			if len(eligible) == 0 && (httpInputIsLockRenewal(input) || integrations.HasLockOwnerOrTimeField(string(input.body))) && len(orderedShape) > 0 {
				eligible = orderedShape
			}
			if len(eligible) == 0 {
				return integrations.OutsidePauseRefuse, nil, true
			}
			if rep := pickHTTPOutsideRepeatOrUnspent(mockDb, servedTracker, oneLoginTr, claims, eligible, wholeShape, nil, true); rep != nil {
				return integrations.OutsidePauseServe, rep, true
			}
			return integrations.OutsidePauseRefuse, nil, true
		}
	}
	return integrations.OutsidePauseRefuse, nil, true
}

// matchGiantOutsidePause evaluates an outside-of-test changed HTTP write over
// an off-heap giant cohort (>4,096 recordings) in O(1) memory using
// integrations.NewOutsidePauseCollector / DecideOutsideChangedCallStream,
// matching the resident memory path's exact refusal/fallback semantics and
// atomically reserving+claiming via claimOne so concurrent callers never
// receive the same recording.
func (h *HTTP) matchGiantOutsidePause(
	ctx context.Context,
	input *req,
	live destination,
	mockDb integrations.MockMemDb,
	perTestMocks []*models.Mock,
	streamKeys []string,
	filterChunk func([]*models.Mock) []*models.Mock,
	headerNoise map[string][]string,
	userBodyNoise map[string][]string,
	urlNoise []string,
	n strictNoise,
	dynID bool,
	claimOne func(*models.Mock) (*models.Mock, bool, error),
) (integrations.OutsidePauseAction, *models.Mock, bool, error) {
	if !hasOutsideGuardPhaseInfo(mockDb) || !isNarrowOutsideHTTPWrite(input) {
		return integrations.OutsidePauseAsToday, nil, false, nil
	}
	windows, _ := mockDb.(integrations.TestWindows)
	pools, _ := mockDb.(integrations.PoolMembership)
	owner, _ := mockDb.(integrations.TestOwnership)
	servedTracker := servedInReplayFor(mockDb)
	oneLoginTr := h.oneLoginCITrackerFor(mockDb)
	claims := outsidePauseClaimsFor(mockDb)
	if isReadOnlyHTTPInput(input) {
		// Repeatable reads never single-reserve in outsidePauseClaims.
		claims = nil
	}
	inGap := isOutsideCallInGap(mockDb)
	curPause, sched, hasSched := integrations.CurrentPauseIndex(mockDb)
	now := integrations.AppClockNow(mockDb, time.Now())
	var fullOpts dynamicval.Options
	var fullOptsReady bool
	isJSONBody := len(input.body) > 0 && pkg.IsJSON(input.body)
	liveH := buildLiveHeaderLower(input.header)
	livePerson := models.RequestPersonIdentity(liveH, string(input.body))
	unmaskedN := unmaskedStrictNoise(n)
	liveFields, _, liveFieldsOverLimit := extractHTTPOutsideLiveFields(input, n, now, maxHTTPOutsideOwnerFields)

	var fieldLookup *httpGiantMockFieldLookup
	if !liveFieldsOverLimit && len(liveFields) > 0 {
		fieldLookup = newHTTPGiantMockFieldLookup(ctx, mockDb, input, live, dynID, streamKeys, liveFields)
	}
	giantMockFieldValue := func(m *models.Mock, fieldPath string) (string, bool) {
		if fieldLookup == nil {
			return "", false
		}
		return fieldLookup.Value(m, fieldPath)
	}

	const (
		maxUnusedBuffer = 256
		maxRuleASample  = 64
	)

	tryClaimFromList := func(first *models.Mock, list []*models.Mock) (*models.Mock, bool, error) {
		if first != nil {
			sv, ok, err := claimOne(first)
			if err != nil || ok {
				return sv, ok, err
			}
		}
		for _, cand := range list {
			if cand == nil || cand == first {
				continue
			}
			if httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, cand) {
				continue
			}
			sv, ok, err := claimOne(cand)
			if err != nil || ok {
				return sv, ok, err
			}
		}
		return nil, false, nil
	}

	var strongFields, weakFields []integrations.OutsideOwnerField
	if !liveFieldsOverLimit && len(liveFields) > 0 {
		nonEmptyLive := make(map[string]string, len(liveFields))
		for fk, lv := range liveFields {
			if fk != "" && lv != "" {
				nonEmptyLive[fk] = lv
			}
		}
		strongFields, weakFields = integrations.SplitOutsideOwnerFields(nonEmptyLive, nil)
	}
	inOpenTest := !integrations.OutsideTestView(mockDb) && !isTrackerAheadStore(mockDb) && hasOpenExactTest(mockDb)
	isGiantServable := func(m *models.Mock) bool {
		return isHTTPOutsideServableMock(mockDb, servedTracker, oneLoginTr, claims, inOpenTest, curPause, sched, hasSched, m)
	}
	matchesOwnerFields := func(m *models.Mock, reqs []integrations.OutsideOwnerField) bool {
		for _, f := range reqs {
			if mv, okV := giantMockFieldValue(m, f.Path); !okV || mv != f.Val {
				return false
			}
		}
		return true
	}

	strongPhaseDone := false
	weakPhaseDone := false
	requireLoginRank0 := false
	servableTargetDiff := -1
	var requiredStrong []integrations.OutsideOwnerField
	var requiredWeak []integrations.OutsideOwnerField

	for attempt := 0; attempt < 16; attempt++ {
		type giantPauseCand struct {
			mk       *models.Mock
			fits     bool
			dateRank uint8
		}
		var strongStream *integrations.OutsideOwnerTierStream
		var weakStream *integrations.OutsideOwnerTierStream
		if !strongPhaseDone && len(strongFields) > 0 {
			strongStream = integrations.NewOutsideOwnerTierStream(strongFields)
		}
		if !weakPhaseDone && len(weakFields) > 0 {
			weakStream = integrations.NewOutsideOwnerTierStream(weakFields)
		}
		var (
			col              *integrations.OutsidePauseCollector[giantPauseCand]
			combinedDiffs    []integrations.OutsideWriteDiff
			sawAnyOutside    bool
			sawExactEqual    bool
			sawLoginRank0    bool
			sawLoginRank1    bool
			shapeAllDataFree = true
			shapeRefAns      []byte
			shapeRefAnsSet   bool
			preColSample     []*models.Mock
			allPureReceipt   = true
			refReceiptResp   *models.HTTPResp
			receiptCand      *models.Mock
			unusedCurPause   []*models.Mock
			unusedEligible   []*models.Mock
			lastFitMock      *models.Mock
			ruleASample      []*models.Mock
			servableMinDiff  = -1
			servableMaxDiff  = -1
			streamErr        error
		)
		if sErr := mergeHTTPGiantChunks(mockDb, perTestMocks, streamKeys, 2048, func(raw []*models.Mock) bool {
			ch := filterChunk(raw)
			if len(ch) == 0 {
				return true
			}
			sm, mErr := h.SchemaMatch(ctx, input, ch, headerNoise, urlNoise, dynID)
			if mErr != nil {
				streamErr = mErr
				return false
			}
			if len(sm) == 0 {
				return true
			}
			chunkDataFree := isHTTPShapeDataFreeFromAnswers(input, sm)
			if !chunkDataFree {
				shapeAllDataFree = false
			}
			chunkReadMemo := newOutsideReadPoolMemo(ctx)
			chunkCands := make([]giantPauseCand, 0, len(sm))
			for _, m := range sm {
				if m == nil || m.Spec.HTTPReq == nil {
					continue
				}
				if !outsideMockBelongsToNoTest(m, owner, pools, windows) {
					continue
				}
				if outsideWriteHostTier(live, m, false) < 0 {
					continue
				}
				if !outsideWriteTenantHeadersMatch(input, m, n) {
					continue
				}
				lr, _ := outsideWriteLoginRank(input, m, n)
				if lr >= 2 {
					continue
				}
				if requireLoginRank0 && lr > 0 {
					continue
				}
				if livePerson != "" {
					if cp := h.cachedMockPerson(m); cp != "" && cp != livePerson {
						continue
					}
				}
				if isJSONBody {
					if bm, bErr := h.PerformBodyMatch(ctx, []*models.Mock{m}, input.body); bErr != nil || len(bm) == 0 {
						continue
					}
				}
				sawAnyOutside = true
				if shapeAllDataFree {
					ansBytes := httpOutsidePauseAnswerBytes(m)
					if !isHTTPDataFreeWrite(input, m) {
						if !shapeRefAnsSet {
							shapeRefAns = ansBytes
							shapeRefAnsSet = true
						} else if !bytes.Equal(shapeRefAns, ansBytes) {
							shapeAllDataFree = false
						}
					}
				}
				if allPureReceipt {
					resp := httpRespOf(m)
					if m.HasSpilledResponse() || !isHTTPPureReceiptResponse(resp) {
						allPureReceipt = false
						receiptCand = nil
					} else if refReceiptResp == nil {
						refReceiptResp = resp
						receiptCand = m
					} else if !httpOutsideResponsesEqualIgnoringReceiptHeaders(refReceiptResp, resp) {
						allPureReceipt = false
						receiptCand = nil
					}
				}
				wDiffs, dCount, ok := h.httpOutsideWriteDiffsForMock(ctx, mockDb, input, live, m, n, sm, inGap, chunkDataFree, now, &fullOpts, &fullOptsReady, chunkReadMemo)
				fits := ok
				if fits && len(wDiffs) == 0 {
					// If unmasked diffs exist (e.g. ephemeral headers like
					// X-Request-Id on a data-carrying POST), classify as changed
					// so DecideOutsideChangedCall still enforces pause/no-reuse.
					if len(strictDiff(ctx, input, live, m, unmaskedN)) == 0 {
						sawExactEqual = true
						continue
					}
					wDiffs = []integrations.OutsideWriteDiff{{
						Verdict: dynamicval.VerdictAppMinted,
						Kind:    dynamicval.KindTimestamp,
					}}
				}
				ownerBlocked := false
				if fits {
					if lr == 0 {
						sawLoginRank0 = true
					} else {
						sawLoginRank1 = true
					}
					if len(requiredStrong) > 0 && !matchesOwnerFields(m, requiredStrong) {
						fits = false
						ownerBlocked = true
					}
					if fits {
						serv := isGiantServable(m)
						if len(requiredWeak) > 0 && serv && !matchesOwnerFields(m, requiredWeak) {
							fits = false
							ownerBlocked = true
						}
						if fits && servableTargetDiff >= 0 && serv && dCount > servableTargetDiff {
							fits = false
							ownerBlocked = true
						}
						if fits {
							if strongStream != nil || (weakStream != nil && serv) {
								valFn := func(path string) (string, bool) {
									return giantMockFieldValue(m, path)
								}
								if strongStream != nil {
									strongStream.Observe(valFn)
								}
								if weakStream != nil && serv {
									weakStream.Observe(valFn)
								}
							}
							if serv && servableTargetDiff < 0 {
								if servableMinDiff < 0 || dCount < servableMinDiff {
									servableMinDiff = dCount
								}
								if dCount > servableMaxDiff {
									servableMaxDiff = dCount
								}
							}
						}
					}
				}
				if fits {
					combinedDiffs = mergeHTTPOutsideWriteDiffs(combinedDiffs, wDiffs)
					recPause, placed := 0, false
					if hasSched {
						recPause, placed = integrations.RecordingPauseIndex(sched, m)
					}
					eligiblePause := !hasSched || !placed || recPause <= curPause
					inCurPause := !hasSched || (placed && recPause == curPause)
					if eligiblePause {
						lastFitMock = m
					}
					if !httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, m) {
						if inCurPause && len(unusedCurPause) < maxUnusedBuffer {
							unusedCurPause = append(unusedCurPause, m)
						}
						if eligiblePause && len(unusedEligible) < maxUnusedBuffer {
							unusedEligible = append(unusedEligible, m)
						}
					}
					if col == nil {
						gReq := integrations.OutsideChangedCallRequest[giantPauseCand]{
							ShapeKey:    httpOutsideWriteShapeKey(input, live, dynID),
							Diffs:       wDiffs,
							MockOf:      func(x giantPauseCand) *models.Mock { return x.mk },
							AnswerBytes: func(x giantPauseCand) []byte { return httpOutsidePauseAnswerBytes(x.mk) },
							Fits: func(x giantPauseCand) bool {
								return x.fits
							},
							IsUsed: func(x giantPauseCand) bool {
								return httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, x.mk)
							},
							CandidateDiffs: func(x giantPauseCand) []integrations.OutsideWriteDiff {
								if x.dateRank == integrations.OutsideDateZoneKnown {
									return nil
								}
								return []integrations.OutsideWriteDiff{{DateZoneRank: x.dateRank}}
							},
						}
						if !integrations.OutsideTestView(mockDb) && !isTrackerAheadStore(mockDb) {
							col = integrations.NewInOpenTestOutsidePauseCollector(mockDb, gReq)
						} else {
							col = integrations.NewOutsidePauseCollector(mockDb, gReq)
						}
						for _, prev := range preColSample {
							col.Add(giantPauseCand{mk: prev, fits: false})
						}
						preColSample = nil
					}
				} else {
					if col == nil && len(preColSample) < 2 {
						if len(preColSample) == 0 || !bytes.Equal(httpOutsidePauseAnswerBytes(preColSample[0]), httpOutsidePauseAnswerBytes(m)) {
							preColSample = append(preColSample, m)
						}
					}
					if !ownerBlocked && col == nil && len(ruleASample) < maxRuleASample {
						if !hasDatedTextDiffMismatch(ctx, mockDb, input, live, m, n) {
							enforceSingle := !mockMatchesExactPathAndQuery(input, m)
							if (shapeAllDataFree || !httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, m)) &&
								h.allowOutsideChangedValueForMockWithPoolAndDataFree(ctx, mockDb, input, live, m, n, servedTracker, enforceSingle, sm, chunkDataFree, chunkReadMemo) {
								ruleASample = append(ruleASample, m)
							}
						}
					}
				}
				var cDateRank uint8
				if fits && requestHasClockDateOrTime(input) {
					cDateRank = h.httpMockDateZoneRank(ctx, mockDb, input, live, m, n, now)
				}
				chunkCands = append(chunkCands, giantPauseCand{mk: m, fits: fits, dateRank: cDateRank})
			}
			if col != nil {
				for _, gc := range chunkCands {
					col.Add(gc)
				}
			}
			return true
		}); sErr != nil {
			return integrations.OutsidePauseAsToday, nil, false, sErr
		}
		if streamErr != nil {
			return integrations.OutsidePauseAsToday, nil, false, streamErr
		}
		if !strongPhaseDone && col != nil {
			if !requireLoginRank0 && sawLoginRank0 && sawLoginRank1 {
				// Exact same login stands before owner/date-zone ordering
				// (matches in-memory loginRank == top.loginRank).
				requireLoginRank0 = true
				attempt--
				continue
			}
			strongPhaseDone = true
			if strongStream != nil && strongStream.Contradicted() {
				// Two strong owners contradicted each other: undecided, skip
				// weak tier too (matches FilterOutsideFieldOwners).
				weakPhaseDone = true
			} else if reqStrong, strongDecided := strongStream.RequiredFields(); strongDecided {
				// Strong narrowed: re-run with requiredStrong and compute weak
				// only over strong-surviving servable candidates.
				requiredStrong = reqStrong
				weakPhaseDone = len(weakFields) == 0
				attempt--
				continue
			} else {
				// Strong did not narrow; weakStream already observed every
				// servable candidate during this pass.
				weakPhaseDone = true
				if reqWeak, weakDecided := weakStream.RequiredFields(); weakDecided {
					requiredWeak = reqWeak
					attempt--
					continue
				}
				if servableTargetDiff < 0 && servableMinDiff >= 0 && servableMaxDiff > servableMinDiff {
					servableTargetDiff = servableMinDiff
					attempt--
					continue
				}
			}
		} else if !weakPhaseDone && col != nil {
			weakPhaseDone = true
			if reqWeak, weakDecided := weakStream.RequiredFields(); weakDecided {
				requiredWeak = reqWeak
				attempt--
				continue
			}
			if servableTargetDiff < 0 && servableMinDiff >= 0 && servableMaxDiff > servableMinDiff {
				servableTargetDiff = servableMinDiff
				attempt--
				continue
			}
		} else if servableTargetDiff < 0 && col != nil {
			if servableMinDiff >= 0 && servableMaxDiff > servableMinDiff {
				servableTargetDiff = servableMinDiff
				attempt--
				continue
			}
		}

		tryMemoryFallbacks := func() (integrations.OutsidePauseAction, *models.Mock, bool, bool, error) {
			if allPureReceipt && receiptCand != nil {
				if r := h.selectOutsideChangedWriteReceiptFallback(ctx, input, live, mockDb, n, []*models.Mock{receiptCand}); r != nil {
					return integrations.OutsidePauseServe, h.renderOutsidePickedMock(input, r), false, false, nil
				}
			}
			if len(ruleASample) > 0 {
				if picked := h.selectOutsideRuleASecondLookOpt(ctx, input, live, mockDb, n, ruleASample, userBodyNoise, false); picked != nil {
					nonConsuming := !inGap && len(ruleASample) > 1 && requestHasClockDateOrTime(input) && !isHTTPDataFreeWrite(input, picked)
					if nonConsuming || isHTTPDataFreeWrite(input, picked) {
						return integrations.OutsidePauseServe, picked, nonConsuming, false, nil
					}
					sv, ok, err := tryClaimFromList(picked, ruleASample)
					if err != nil {
						return integrations.OutsidePauseAsToday, nil, false, false, err
					}
					if ok {
						return integrations.OutsidePauseServe, h.renderOutsidePickedMock(input, sv), false, false, nil
					}
					if len(ruleASample) >= maxRuleASample {
						return integrations.OutsidePauseAsToday, nil, false, true, nil
					}
				}
			}
			return integrations.OutsidePauseRefuse, nil, false, false, nil
		}

		if col == nil {
			if !sawAnyOutside || sawExactEqual {
				return integrations.OutsidePauseAsToday, nil, false, nil
			}
			act, sv, nc, retryAttempt, err := tryMemoryFallbacks()
			if err != nil {
				return act, sv, nc, err
			}
			if retryAttempt {
				continue
			}
			return act, sv, nc, nil
		}

		dec := col.Decide()
		switch dec.Action {
		case integrations.OutsidePauseServe:
			sv, ok, err := tryClaimFromList(dec.Mock, unusedCurPause)
			if err != nil {
				return integrations.OutsidePauseAsToday, nil, false, err
			}
			if ok {
				return integrations.OutsidePauseServe, sv, false, nil
			}
			// Lost claim: recompute weak ordering and servable diff tier with
			// fresh live servable state on the next attempt.
			weakPhaseDone = len(weakFields) == 0
			requiredWeak = nil
			servableTargetDiff = -1
			continue

		case integrations.OutsidePauseRefuse:
			if !inGap && dec.Reason == integrations.OutsidePauseRefuseAllUsed && !outsideWriteDiffsHaveAppMinted(combinedDiffs) {
				act, sv, nc, retryAttempt, err := tryMemoryFallbacks()
				if err != nil {
					return act, sv, nc, err
				}
				if retryAttempt {
					continue
				}
				return act, sv, nc, nil
			}
			if isReadOnlyOrLookupHTTPInput(input) && allOutsideDiffsAppMadeOrUnclear(combinedDiffs) && lastFitMock != nil {
				if exactInSet, _ := findExactHTTPMatchInRecordedSet(mockDb, input, live); !exactInSet {
					return integrations.OutsidePauseServe, h.renderOutsidePickedMock(input, lastFitMock), false, nil
				}
			}
			httpOutsidePauseLogRefusal(h.Logger, input, dec)
			return integrations.OutsidePauseRefuse, nil, false, nil

		case integrations.OutsidePauseFallbackReleased:
			if inGap && !shapeAllDataFree {
				sv, ok, err := tryClaimFromList(nil, unusedCurPause)
				if err != nil {
					return integrations.OutsidePauseAsToday, nil, false, err
				}
				if ok {
					return integrations.OutsidePauseServe, sv, false, nil
				}
				if len(unusedCurPause) >= maxUnusedBuffer {
					continue
				}
				return integrations.OutsidePauseRefuse, nil, false, nil
			}
			sv, ok, err := tryClaimFromList(nil, unusedEligible)
			if err != nil {
				return integrations.OutsidePauseAsToday, nil, false, err
			}
			if ok {
				return integrations.OutsidePauseServe, sv, false, nil
			}
			if len(unusedEligible) >= maxUnusedBuffer {
				continue
			}
			if shapeAllDataFree && lastFitMock != nil {
				return integrations.OutsidePauseServe, h.renderOutsidePickedMock(input, lastFitMock), false, nil
			}
			act, sv2, nc, retryAttempt, err := tryMemoryFallbacks()
			if err != nil {
				return act, sv2, nc, err
			}
			if retryAttempt {
				continue
			}
			return act, sv2, nc, nil

		default: // OutsidePauseAsToday (data-free heartbeat / plain ack)
			sv, ok, err := tryClaimFromList(nil, unusedCurPause)
			if err != nil {
				return integrations.OutsidePauseAsToday, nil, false, err
			}
			if ok {
				return integrations.OutsidePauseServe, sv, false, nil
			}
			sv, ok, err = tryClaimFromList(nil, unusedEligible)
			if err != nil {
				return integrations.OutsidePauseAsToday, nil, false, err
			}
			if ok {
				return integrations.OutsidePauseServe, sv, false, nil
			}
			if shapeAllDataFree && lastFitMock != nil {
				return integrations.OutsidePauseServe, h.renderOutsidePickedMock(input, lastFitMock), false, nil
			}
			if len(unusedCurPause) >= maxUnusedBuffer || len(unusedEligible) >= maxUnusedBuffer {
				continue
			}
			return integrations.OutsidePauseRefuse, nil, false, nil
		}
	}
	return integrations.OutsidePauseRefuse, nil, false, nil
}

// outsideDiffsAllowedForReadInGap checks whether an outside-of-test READ
// between tests may match candidate m: allows moved times, marked noise,
// app-made IDs (such as UUIDs), and UNCLEAR values (such as a new counter),
// while refusing values proven Different, clock mismatches, another login or
// tenant, or a known value recorded elsewhere in the set.
type outsideReadQueryCacheCtxKey struct{}

// outsideRecordedSetQueryCache caches whole-set query-value lookups (and the
// empty-pool soleAPIKey check) across a single live call. It never caches
// per-candidate-list owner tables, and never caches a canceled lookup.
type outsideRecordedSetQueryCache struct {
	byKey               map[string]bool
	emptySoleAPIKeyDone bool
	emptySoleAPIKeyOK   bool
}

func withOutsideReadQueryCache(ctx context.Context, cache *outsideRecordedSetQueryCache) context.Context {
	if ctx == nil || cache == nil {
		return ctx
	}
	return context.WithValue(ctx, outsideReadQueryCacheCtxKey{}, cache)
}

func outsideReadQueryCacheFrom(ctx context.Context) *outsideRecordedSetQueryCache {
	if ctx != nil {
		if c, ok := ctx.Value(outsideReadQueryCacheCtxKey{}).(*outsideRecordedSetQueryCache); ok && c != nil {
			return c
		}
	}
	return nil
}

func newOutsideReadPoolMemo(ctx context.Context) *outsideReadPoolMemo {
	return &outsideReadPoolMemo{
		setQueryCache: outsideReadQueryCacheFrom(ctx),
	}
}

// outsideReadPoolMemo caches per-candidate-list lookups (sole recorded API key
// and known entity-ID values per field) so evaluating outside reads across a
// cohort stays O(N) instead of O(N^2), while sharing only whole-set query
// lookups across the call via setQueryCache. Tables are bound to the exact
// non-empty candidate slice and are never populated from an empty or nil list.
type outsideReadPoolMemo struct {
	poolElem0      **models.Mock
	poolLen        int
	soleAPIKeyDone bool
	soleAPIKeyOK   bool
	exactInSetDone bool
	exactInSet     bool
	queryValOwners map[string]map[string]*models.Mock
	bodyValOwners  map[string]map[string]*models.Mock
	setQueryCache  *outsideRecordedSetQueryCache
}

func (memo *outsideReadPoolMemo) exactMatchInRecordedSet(mockDb integrations.MockMemDb, input *req, live destination) bool {
	if memo != nil && memo.exactInSetDone {
		return memo.exactInSet
	}
	found, _ := findExactHTTPMatchInRecordedSet(mockDb, input, live)
	if memo != nil {
		memo.exactInSetDone = true
		memo.exactInSet = found
	}
	return found
}

func (memo *outsideReadPoolMemo) bindPool(pool []*models.Mock) bool {
	if memo == nil || len(pool) == 0 {
		return false
	}
	elem0 := &pool[0]
	if memo.poolLen != len(pool) || memo.poolElem0 != elem0 {
		memo.poolElem0 = elem0
		memo.poolLen = len(pool)
		memo.soleAPIKeyDone = false
		memo.soleAPIKeyOK = false
		memo.queryValOwners = nil
		memo.bodyValOwners = nil
	}
	return true
}

func (memo *outsideReadPoolMemo) queryValInRecordedSet(ctx context.Context, mockDb integrations.MockMemDb, method, livePath, key, liveVal string) bool {
	if mockDb == nil || key == "" || liveVal == "" {
		return false
	}
	normLive := normalizeExactPath(livePath)
	cacheKey := method + "\x00" + normLive + "\x00" + key + "\x00" + liveVal
	var sc *outsideRecordedSetQueryCache
	if memo != nil {
		sc = memo.setQueryCache
	}
	if sc != nil && sc.byKey != nil {
		if found, ok := sc.byKey[cacheKey]; ok {
			return found
		}
	}
	found, cacheable := hasQueryParamValueInRecordedSetOnly(ctx, mockDb, method, livePath, key, liveVal)
	if sc != nil && (found || cacheable) {
		if sc.byKey == nil {
			sc.byKey = make(map[string]bool, 2)
		}
		sc.byKey[cacheKey] = found
	}
	return found
}

func (memo *outsideReadPoolMemo) soleAPIKey(mockDb integrations.MockMemDb, pool []*models.Mock, input *req) bool {
	if !memo.bindPool(pool) {
		if memo != nil && memo.setQueryCache != nil && len(pool) == 0 {
			if !memo.setQueryCache.emptySoleAPIKeyDone {
				memo.setQueryCache.emptySoleAPIKeyOK = soleAPIKeyRecordedAtRoute(mockDb, nil, input)
				memo.setQueryCache.emptySoleAPIKeyDone = true
			}
			return memo.setQueryCache.emptySoleAPIKeyOK
		}
		return soleAPIKeyRecordedAtRoute(mockDb, pool, input)
	}
	if !memo.soleAPIKeyDone {
		memo.soleAPIKeyOK = soleAPIKeyRecordedAtRoute(mockDb, pool, input)
		memo.soleAPIKeyDone = true
	}
	return memo.soleAPIKeyOK
}

func (memo *outsideReadPoolMemo) otherMockHasQueryValue(pool []*models.Mock, self *models.Mock, key, liveVal string) bool {
	if !memo.bindPool(pool) {
		for _, cm := range pool {
			if cm == nil || cm == self || cm.Spec.HTTPReq == nil {
				continue
			}
			cq := recordedCleanQuery(cm.Spec.HTTPReq.URL, cm.Spec.HTTPReq.URLParams)
			if vs := cq[key]; len(vs) > 0 && strings.Join(vs, ", ") == liveVal {
				return true
			}
		}
		return false
	}
	if memo.queryValOwners == nil {
		memo.queryValOwners = make(map[string]map[string]*models.Mock, 2)
	}
	byVal, ok := memo.queryValOwners[key]
	if !ok {
		byVal = make(map[string]*models.Mock, len(pool))
		for _, cm := range pool {
			if cm == nil || cm.Spec.HTTPReq == nil {
				continue
			}
			cq := recordedCleanQuery(cm.Spec.HTTPReq.URL, cm.Spec.HTTPReq.URLParams)
			if vs := cq[key]; len(vs) > 0 {
				v := strings.Join(vs, ", ")
				if prev, exists := byVal[v]; !exists {
					byVal[v] = cm
				} else if prev != cm {
					// nil sentinel indicates >=2 distinct mocks carry v.
					byVal[v] = nil
				}
			}
		}
		memo.queryValOwners[key] = byVal
	}
	owner, exists := byVal[liveVal]
	return exists && owner != self
}

func (memo *outsideReadPoolMemo) otherMockHasBodyValue(pool []*models.Mock, self *models.Mock, bodyPath, liveVal string) bool {
	if !memo.bindPool(pool) {
		for _, cm := range pool {
			if cm == nil || cm == self || cm.Spec.HTTPReq == nil {
				continue
			}
			if cv, ok := jsonBodyFieldScalar(recordedBody(cm.Spec.HTTPReq), bodyPath); ok && cv == liveVal {
				return true
			}
		}
		return false
	}
	if memo.bodyValOwners == nil {
		memo.bodyValOwners = make(map[string]map[string]*models.Mock, 2)
	}
	byVal, ok := memo.bodyValOwners[bodyPath]
	if !ok {
		byVal = make(map[string]*models.Mock, len(pool))
		for _, cm := range pool {
			if cm == nil || cm.Spec.HTTPReq == nil {
				continue
			}
			if cv, okS := jsonBodyFieldScalar(recordedBody(cm.Spec.HTTPReq), bodyPath); okS {
				if prev, exists := byVal[cv]; !exists {
					byVal[cv] = cm
				} else if prev != cm {
					byVal[cv] = nil
				}
			}
		}
		memo.bodyValOwners[bodyPath] = byVal
	}
	owner, exists := byVal[liveVal]
	return exists && owner != self
}

func (h *HTTP) outsideDiffsAllowedForReadInGapWithMemo(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	live destination,
	m *models.Mock,
	n strictNoise,
	pool []*models.Mock,
	memo *outsideReadPoolMemo,
) bool {
	return h.outsideDiffsAllowedForReadInGapWithMemoOpt(ctx, mockDb, input, live, m, n, pool, memo, false)
}

func (h *HTTP) outsideDiffsAllowedForReadInGapWithMemoOpt(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	live destination,
	m *models.Mock,
	n strictNoise,
	pool []*models.Mock,
	memo *outsideReadPoolMemo,
	solePathValue bool,
) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	if !outsideWriteTenantHeadersMatch(input, m, n) {
		return false
	}
	if lr, _ := outsideWriteLoginRank(input, m, n); lr >= 2 {
		return false
	}
	diffM := m
	if len(m.Spec.ReqBodyNoise) > 0 {
		lctx := h.newHTTPLearnedMarkContext(ctx, input, live, mockDb, pool, nil)
		effNoise := h.filterLearnedNoiseMapForCandidate(m, m.Spec.ReqBodyNoise, n, lctx)
		diffM = mockWithEffectiveReqBodyNoise(m, effNoise)
	}
	diffs := strictDiff(ctx, input, live, diffM, n)
	if len(diffs) == 0 || allDiffsAreNonEntityEphemeralAllowedByRule5(ctx, mockDb, pool, input, m, diffs) {
		return true
	}
	if mockMayHaveMaskedURL(m) && strictMaskedPathMatchesMockWithStore(ctx, input, live, m, false, mockDb, n) {
		return true
	}
	for _, d := range diffs {
		if strings.HasPrefix(d.diff.Path, "body.") && isOutsideWriteProtectedBodyKey(d.diff.Path) {
			if !outsideReadAppMintedEntityIDAllowed(ctx, mockDb, pool, input, m, d, memo) {
				return false
			}
		}
		if strings.HasPrefix(d.diff.Path, "query.") && isOutsideWriteEntityQueryKey(d.diff.Path) {
			if !outsideReadAppMintedEntityIDAllowed(ctx, mockDb, pool, input, m, d, memo) {
				return false
			}
		}
		if isOutsideWriteEnvOrServiceBodyKey(d.diff.Path) && outsideEnvOrServiceDiffBlocked(mockDb, m, pool, d) {
			return false
		}
	}
	if hasLoginTokenDiff(input, diffs) {
		return false
	}
	var livePath, liveRawQuery string
	var liveQuery url.Values
	if input.url != nil {
		livePath = input.url.Path
		liveRawQuery = input.url.RawQuery
		liveQuery = input.url.Query()
	}
	recAt := recordedTimestampOf(m)
	opts := integrations.DynamicValOptions(mockDb, recAt)
	if opts.Now.IsZero() {
		opts.Now = integrations.AppClockNow(mockDb, time.Now())
	}
	cand, ok := evalCandidateDynamicDiffs(ctx, input, livePath, liveRawQuery, liveQuery, m, n, diffs, opts, dynamicBindingSnapshot{})
	if cand.hasClockMismatch {
		return false
	}
	if liveDateSig := liveReadDateSignature(input); liveDateSig != "" {
		if st := servedInReplayFor(mockDb); st != nil {
			if prevSig, okSig := st.servedDateSigOf(m.Name); okSig && prevSig != "" && prevSig != liveDateSig {
				if !st.wasServedByLookalike(m.Name) || cand.hasClockMismatch || !cand.exactTZTimeDiffs ||
					!allTimePairsNearClock(cand, recAt, opts.Now, 31*24*time.Hour) {
					return false
				}
			}
		}
	}
	// A read carrying BOTH a changed date/time AND a changed non-clock,
	// non-ephemeral value (e.g. a new UUID alongside a new date) must be
	// refused to match baseline (UUID-only reads and clock-date + ephemeral/
	// counter reads stay answered).
	if hasClockDateDiff(mockDb, m, diffs) && hasNonClockNonEphemeralReadDiff(mockDb, m, diffs) {
		return false
	}
	if hasDatedTextDiffsList(input, m, diffs, recAt, opts.Now) {
		return false
	}
	if ok && cand.allMaskedURLUnclear && !provenswitch.On() {
		return true
	}
	if provenswitch.On() && len(m.Noise) > 0 {
		for _, d := range diffs {
			p := strings.ToLower(strings.TrimSpace(d.diff.Path))
			if qName, isQ := strings.CutPrefix(p, "query."); isQ {
				if noiseHasURLLiteral(m.Noise, d.diff.Expected) &&
					!redactedURLValueMatches(m.Noise, URLRedactionSite{Kind: URLRedactionQueryParam, Name: qName}, d.diff.Expected, d.diff.Actual) {
					return false
				}
			} else if p == "path" || strings.HasPrefix(p, "path.") || strings.HasPrefix(p, "url.path") {
				if noiseHasURLLiteral(m.Noise, d.diff.Expected) &&
					!redactedURLValueMatches(m.Noise, URLRedactionSite{Kind: URLRedactionPathSegment}, d.diff.Expected, d.diff.Actual) {
					return false
				}
			}
		}
	}
	if !ok || (!cand.allTimeDiffs && !cand.exactTZTimeDiffs) {
		for _, d := range diffs {
			if !outsideReadDiffValueAllowed(ctx, mockDb, pool, input, m, d, ok && !cand.anyUnclear, memo) {
				p := strings.ToLower(strings.TrimSpace(d.diff.Path))
				allowSolePath := solePathValue &&
					(p == "path" || strings.HasPrefix(p, "path.") || strings.HasPrefix(p, "url.path")) &&
					soleOutsideCandidateForSingleValue(mockDb, m, true) &&
					integrations.AllowSingleRecordedOutsideValue(mockDb, m)
				if !allowSolePath {
					return false
				}
			}
		}
	}
	if memo.exactMatchInRecordedSet(mockDb, input, live) {
		return false
	}
	if h.Logger != nil {
		if pairs := h.headerPreferencePairsFor(mockDb); pairs != nil {
			route := noticeRouteKey(input, m)
			if pairs.EmitNoticeOnce("outside_read_fallback:" + route) {
				h.Logger.Info("HTTP replay notice: outside-of-test changed read answered as released (reported once per call shape; values omitted)",
					zap.String("route", route))
			}
		}
	}
	return true
}

// outsideReadAppMintedEntityIDAllowed reports whether a read between tests
// with a differing entity-ID field (e.g. customer_id, user_id, userId,
// account_id) carries a fresh ID (UUID/hex/token or plain numeric ID) on both
// sides that is neither (a) known from another recording nor (b) replacing a
// recording whose own ID was already asked live in this replay.
func outsideReadAppMintedEntityIDAllowed(ctx context.Context, mockDb integrations.MockMemDb, pool []*models.Mock, input *req, m *models.Mock, d strictField, memo *outsideReadPoolMemo) bool {
	p := strings.ToLower(strings.TrimSpace(d.diff.Path))
	var leaf string
	var isQuery, isBody bool
	switch {
	case strings.HasPrefix(p, "query."):
		isQuery = true
		leaf = strings.TrimPrefix(p, "query.")
	case strings.HasPrefix(p, "body."):
		isBody = true
		leaf = strings.TrimPrefix(p, "body.")
	default:
		return false
	}
	if dot := strings.LastIndexByte(leaf, '.'); dot >= 0 {
		leaf = leaf[dot+1:]
	}
	if br := strings.IndexByte(leaf, '['); br >= 0 {
		leaf = leaf[:br]
	}
	switch leaf {
	case "user", "user_id", "userid",
		"customer", "customer_id", "customerid",
		"account", "account_id", "accountid",
		"owner":
	default:
		return false
	}
	recVal := strings.TrimSpace(unquoteStrictDiffVal(d.diff.Expected))
	liveVal := strings.TrimSpace(unquoteStrictDiffVal(d.diff.Actual))
	if isQuery && input != nil && input.url != nil && m != nil && m.Spec.HTTPReq != nil {
		key := strings.TrimPrefix(d.diff.Path, "query.")
		recQ := recordedCleanQuery(m.Spec.HTTPReq.URL, m.Spec.HTTPReq.URLParams)
		liveQ := cleanNonKeployQuery(input.url.Query())
		if vs := recQ[key]; len(vs) > 0 {
			recVal = strings.Join(vs, ", ")
		}
		if vs := liveQ[key]; len(vs) > 0 {
			liveVal = strings.Join(vs, ", ")
		}
	}
	recAt := recordedTimestampOf(m)
	liveNow := integrations.AppClockNow(mockDb, time.Now())
	if hasDatedTextNonDateMismatch(recVal, recAt, liveVal, liveNow) {
		return false
	}
	rc := queryValueTypeClass(recVal)
	lc := queryValueTypeClass(liveVal)
	if rc == "" || rc != lc || (rc != "uuid" && rc != "hex" && rc != "token" && rc != "digits") {
		return false
	}
	// (b) Refuse when the recording's own ID was itself asked live in this replay.
	if st := servedInReplayFor(mockDb); st != nil && m != nil && st.wasServedOwnExact(m.Name) {
		return false
	}
	// (a) Never cross-serve a live ID that is already known from another recording.
	if isQuery {
		key := strings.TrimPrefix(d.diff.Path, "query.")
		if memo.otherMockHasQueryValue(pool, m, key, liveVal) {
			return false
		}
		if mockDb != nil && input != nil && input.url != nil &&
			memo.queryValInRecordedSet(ctx, mockDb, input.method, input.url.Path, key, liveVal) {
			return false
		}
	} else if isBody {
		if memo.otherMockHasBodyValue(pool, m, d.diff.Path, liveVal) {
			return false
		}
	}
	return true
}

func outsideReadDiffValueAllowed(ctx context.Context, mockDb integrations.MockMemDb, pool []*models.Mock, input *req, m *models.Mock, d strictField, allAppMinted bool, memo *outsideReadPoolMemo) bool {
	p := strings.ToLower(strings.TrimSpace(d.diff.Path))
	if strings.HasPrefix(p, "header.") {
		return true
	}
	if allDiffsAreNonEntityEphemeral([]strictField{d}) {
		return true
	}
	if strings.HasPrefix(p, "query.") {
		recVal := unquoteStrictDiffVal(d.diff.Expected)
		liveVal := unquoteStrictDiffVal(d.diff.Actual)
		if isOutsideWriteEntityQueryKey(p) {
			if st := servedInReplayFor(mockDb); st != nil && m != nil && st.wasServedOwnExact(m.Name) {
				return false
			}
			key := strings.TrimPrefix(d.diff.Path, "query.")
			if memo.otherMockHasQueryValue(pool, m, key, liveVal) {
				return false
			}
			if mockDb != nil && input != nil && input.url != nil &&
				memo.queryValInRecordedSet(ctx, mockDb, input.method, input.url.Path, key, liveVal) {
				return false
			}
		}
		recAt := recordedTimestampOf(m)
		liveNow := integrations.AppClockNow(mockDb, time.Now())
		if isClockDateOrTimePair(recVal, recAt, liveVal, liveNow) ||
			isDatedTextAllowedPair(recVal, recAt, liveVal, liveNow) {
			return true
		}
		if isHTTPBucketWeekdayField(p) {
			return httpInputMovedDateMatchesWeekday(input, m, liveVal)
		}
		if hasDatedTextNonDateMismatch(recVal, recAt, liveVal, liveNow) ||
			(isOutsidePlainNumberedID(recVal) && isOutsidePlainNumberedID(liveVal)) {
			return false
		}
		if c := queryValueTypeClass(recVal); c != "" && c == queryValueTypeClass(liveVal) {
			return true
		}
		if strong, _ := isAPIKeyQueryParamName(p); strong || p == "query.key" {
			return isKnownAPIKeyQueryParamValues(p, recVal, liveVal) && memo.soleAPIKey(mockDb, pool, input)
		}
	}
	if strings.HasPrefix(p, "path") || strings.HasPrefix(p, "url.path") {
		if input == nil || input.url == nil || m == nil || m.Spec.HTTPReq == nil {
			return false
		}
		recPath, ok := recordedURLPath(m.Spec.HTTPReq.URL)
		if !ok {
			return false
		}
		rSegs := strings.Split(strings.Trim(recPath, "/"), "/")
		lSegs := strings.Split(strings.Trim(input.url.Path, "/"), "/")
		if len(rSegs) != len(lSegs) {
			return false
		}
		recAt := recordedTimestampOf(m)
		liveNow := integrations.AppClockNow(mockDb, time.Now())
		anyDiff := false
		for i := range rSegs {
			if rSegs[i] == lSegs[i] {
				continue
			}
			anyDiff = true
			if compositeFixedWordMismatch(rSegs[i], lSegs[i]) {
				return false
			}
			if isClockDateOrTimePair(rSegs[i], recAt, lSegs[i], liveNow) ||
				isDatedTextAllowedPair(rSegs[i], recAt, lSegs[i], liveNow) {
				continue
			}
			if hasDatedTextNonDateMismatch(rSegs[i], recAt, lSegs[i], liveNow) ||
				(isOutsidePlainNumberedID(rSegs[i]) && isOutsidePlainNumberedID(lSegs[i])) {
				return false
			}
			rc := urlSegmentTypeClass(rSegs[i])
			lc := urlSegmentTypeClass(lSegs[i])
			if rc == "" || rc != lc {
				return false
			}
			if rc == "digits" {
				return false
			}
		}
		return anyDiff
	}
	if strings.HasPrefix(p, "query.") {
		if input == nil || input.url == nil || m == nil || m.Spec.HTTPReq == nil {
			return false
		}
		key := strings.TrimPrefix(d.diff.Path, "query.")
		recQ := recordedCleanQuery(m.Spec.HTTPReq.URL, m.Spec.HTTPReq.URLParams)
		liveQ := cleanNonKeployQuery(input.url.Query())
		rvs := recQ[key]
		lvs := liveQ[key]
		if len(rvs) == 0 || len(lvs) == 0 {
			for rk, rv := range recQ {
				if strings.EqualFold(rk, key) {
					rvs = rv
					break
				}
			}
			for lk, lv := range liveQ {
				if strings.EqualFold(lk, key) {
					lvs = lv
					break
				}
			}
		}
		recS := strings.Join(rvs, ", ")
		liveS := strings.Join(lvs, ", ")
		recAt := recordedTimestampOf(m)
		liveNow := integrations.AppClockNow(mockDb, time.Now())
		if isClockDateOrTimePair(recS, recAt, liveS, liveNow) ||
			isDatedTextAllowedPair(recS, recAt, liveS, liveNow) {
			return true
		}
		if hasDatedTextNonDateMismatch(recS, recAt, liveS, liveNow) ||
			(isOutsidePlainNumberedID(recS) && isOutsidePlainNumberedID(liveS)) {
			return false
		}
		rc := queryValueTypeClass(recS)
		lc := queryValueTypeClass(liveS)
		return rc != "" && rc == lc
	}
	if strings.HasPrefix(p, "body.") {
		if allAppMinted {
			return true
		}
		if input != nil && m != nil && m.Spec.HTTPReq != nil {
			return outsideBodyLeafValueAllowed(input.body, m.Spec.HTTPReq.Body, strings.TrimPrefix(d.diff.Path, "body."), recordedTimestampOf(m), integrations.AppClockNow(mockDb, time.Now()))
		}
		return false
	}
	return false
}

func outsideWriteDiffsHaveUnclear(diffs []integrations.OutsideWriteDiff) bool {
	for _, d := range diffs {
		if d.Verdict == dynamicval.VerdictUnclear {
			return true
		}
	}
	return false
}

func outsideWriteDiffsHaveAppMinted(diffs []integrations.OutsideWriteDiff) bool {
	for _, d := range diffs {
		if d.Verdict == dynamicval.VerdictAppMinted || d.MarkedOrMasked || d.ListOrderOnly {
			return true
		}
	}
	return false
}

// narrowHTTPOutsideShapeCohort keeps only recordings that share the live
// call's authenticated identity/person (when the live identity/person already
// has its own recording in cands) and, when no pause schedule is present,
// narrows to the live call's word-skeleton operation/channel so distinct RPC
// methods or channels on the same URL never cross over.
func (h *HTTP) narrowHTTPOutsideShapeCohort(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	live destination,
	n strictNoise,
	cands []*models.Mock,
) []*models.Mock {
	if len(cands) <= 1 || input == nil {
		return cands
	}
	liveH := buildLiveHeaderLower(input.header)
	liveLoginKnown := anyFitHasExactLogin(cands, liveH)
	livePerson := models.RequestPersonIdentity(liveH, string(input.body))
	livePersonKnown := false
	if livePerson != "" {
		for _, m := range cands {
			if h.cachedMockPerson(m) == livePerson {
				livePersonKnown = true
				break
			}
		}
	}
	out := make([]*models.Mock, 0, len(cands))
	for _, m := range cands {
		if m == nil {
			continue
		}
		if liveLoginKnown {
			if lr, _ := outsideWriteLoginRank(input, m, n); lr > 0 && !anyFitHasExactLogin([]*models.Mock{m}, liveH) && !outsideWriteCredentialMasked(m, n) {
				continue
			}
		}
		if livePersonKnown {
			if cp := h.cachedMockPerson(m); cp != "" && cp != livePerson {
				continue
			}
		}
		out = append(out, m)
	}
	if len(out) == 0 {
		out = cands
	}
	if len(out) > 1 && len(input.body) > 0 && pkg.IsJSON(input.body) {
		if narrowed := narrowHTTPOutsideByJSONOperationOrChannel(input.body, out); len(narrowed) > 0 && len(narrowed) < len(out) {
			out = narrowed
		}
	}
	_, _, hasSched := integrations.CurrentPauseIndex(mockDb)
	if !hasSched && len(out) > 1 {
		if narrowed := narrowFitsByWordSkeleton(ctx, mockDb, input, live, n, out, nil, nil); len(narrowed) > 0 && len(narrowed) < len(out) {
			out = narrowed
		}
	}
	return out
}

func narrowHTTPOutsideByJSONOperationOrChannel(liveBody []byte, cands []*models.Mock) []*models.Mock {
	var liveObj map[string]any
	if json.Unmarshal(liveBody, &liveObj) != nil || len(liveObj) == 0 {
		return cands
	}
	opKeys := []string{"method", "channel", "topic", "queue", "action", "op", "operation", "event"}
	out := cands
	for _, k := range opKeys {
		rawLive, ok := liveObj[k]
		if !ok {
			continue
		}
		liveVal, ok := rawLive.(string)
		if !ok || strings.TrimSpace(liveVal) == "" {
			continue
		}
		var matched []*models.Mock
		for _, m := range out {
			if m == nil || m.Spec.HTTPReq == nil || strings.TrimSpace(m.Spec.HTTPReq.Body) == "" {
				continue
			}
			var recObj map[string]any
			if json.Unmarshal([]byte(m.Spec.HTTPReq.Body), &recObj) != nil {
				continue
			}
			if rv, ok := recObj[k].(string); ok && rv == liveVal {
				matched = append(matched, m)
			}
		}
		if len(matched) > 0 && len(matched) < len(out) {
			out = matched
		}
	}
	return out
}

func hasOpenExactTest(mockDb integrations.MockMemDb) bool {
	sv, ok := integrations.SequenceViewOf(mockDb)
	return ok && sv.Test != ""
}

func outsideMockInCurrentOpenWindow(inOpenTest bool, curPause int, sched *models.WindowSchedule, m *models.Mock) bool {
	if !inOpenTest || sched == nil || m == nil || curPause < 0 || curPause >= sched.Len() {
		return false
	}
	win := sched.Window(curPause)
	at := models.PlaceOf(m)
	return !win.Start.IsZero() && !win.End.IsZero() && !at.Before(win.Start) && !at.After(win.End)
}

func isHTTPOutsideServableMock(
	mockDb integrations.MockMemDb,
	servedTracker *servedInReplayTracker,
	oneLoginTr *oneLoginCITracker,
	claims *httpOutsidePauseClaims,
	inOpenTest bool,
	curPause int,
	sched *models.WindowSchedule,
	hasSched bool,
	m *models.Mock,
) bool {
	if m == nil {
		return false
	}
	if httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, m) {
		return false
	}
	if hasSched {
		if recPause, placed := integrations.RecordingPauseIndex(sched, m); placed && recPause != curPause &&
			!outsideMockInCurrentOpenWindow(inOpenTest, curPause, sched, m) {
			return false
		}
	}
	return true
}

// outsideFilterByExactFieldOwners delegates HTTP/1.1's outside-pause owner
// check to the shared integrations.FilterOutsideFieldOwners helper.
// Only parser-fit candidates (cands) are passed in; liveFields are extracted
// once from the live request (non-timestamp query params and JSON body leaves)
// and each candidate's JSON body / query is parsed lazily at most once.
const maxHTTPOutsideOwnerFields = 512

func outsideFilterByExactFieldOwners(
	mockDb integrations.MockMemDb,
	input *req,
	n strictNoise,
	cands []*models.Mock,
	servedTracker *servedInReplayTracker,
	oneLoginTr *oneLoginCITracker,
	claims *httpOutsidePauseClaims,
	inOpenTest bool,
) map[*models.Mock]bool {
	if len(cands) <= 1 || input == nil {
		return nil
	}
	liveRefTime := integrations.AppClockNow(mockDb, time.Now())
	liveFields, liveDropped, liveOverLimit := extractHTTPOutsideLiveFields(input, n, liveRefTime, maxHTTPOutsideOwnerFields)
	if liveOverLimit {
		return nil
	}

	type indexedCand struct {
		idx  int
		mock *models.Mock
	}
	indexed := make([]indexedCand, len(cands))
	for i, m := range cands {
		indexed[i] = indexedCand{idx: i, mock: m}
	}

	parsedBodies := make([]any, len(cands))
	bodyDone := make([]bool, len(cands))
	parsedQueries := make([]url.Values, len(cands))
	queryDone := make([]bool, len(cands))
	parsedPathSegs := make([][]string, len(cands))
	pathDone := make([]bool, len(cands))
	ensureCandParsed := func(idx int, m *models.Mock) {
		if m == nil || m.Spec.HTTPReq == nil {
			return
		}
		if !pathDone[idx] {
			pathDone[idx] = true
			if rp, ok := recordedURLPath(m.Spec.HTTPReq.URL); ok {
				trimmed := strings.Trim(rp, "/")
				if trimmed != "" {
					parsedPathSegs[idx] = strings.Split(trimmed, "/")
				}
			}
		}
		if !queryDone[idx] {
			queryDone[idx] = true
			if u, err := url.Parse(m.Spec.HTTPReq.URL); err == nil && u != nil {
				parsedQueries[idx] = u.Query()
			}
		}
		if !bodyDone[idx] {
			bodyDone[idx] = true
			rb := recordedBody(m.Spec.HTTPReq)
			if len(rb) > 0 && pkg.IsJSON(rb) {
				dec := json.NewDecoder(bytes.NewReader(rb))
				dec.UseNumber()
				var doc any
				if dec.Decode(&doc) == nil {
					parsedBodies[idx] = doc
				}
			}
		}
	}

	// Also consider scalar paths that a fitting recording carries and the live
	// call omitted (e.g. omitempty zero/false/empty fields); absent = zero,
	// weak only (empty string is never strong in FilterOutsideFieldOwners).
	// Walk every candidate's query/body fields in fixed sorted path order; if
	// any recording (or the combined field set) exceeds maxHTTPOutsideOwnerFields,
	// leave the call undecided (never drop a field at random).
	var absentInLive map[string]bool
	overLimit := false
	addAbsentCandidatePath := func(path, val string, recAt time.Time) bool {
		if liveFields != nil {
			if _, ok := liveFields[path]; ok {
				return true
			}
		}
		if liveDropped != nil && liveDropped[path] {
			return true
		}
		if absentInLive != nil && absentInLive[path] {
			return true
		}
		if _, skip := normalizeOutsideOwnerFieldValue(val, recAt); skip {
			return true
		}
		if len(liveFields) >= maxHTTPOutsideOwnerFields {
			overLimit = true
			return false
		}
		if liveFields == nil {
			liveFields = make(map[string]string, 4)
		}
		if absentInLive == nil {
			absentInLive = make(map[string]bool, 4)
		}
		liveFields[path] = ""
		absentInLive[path] = true
		return true
	}
	for i, m := range cands {
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		ensureCandParsed(i, m)
		recAt := recordedTimestampOf(m)
		candCount := 0
		if q := parsedQueries[i]; q != nil {
			qKeys := make([]string, 0, len(q))
			for k := range q {
				qKeys = append(qKeys, k)
			}
			slices.Sort(qKeys)
			for _, k := range qKeys {
				vs := q[k]
				if len(vs) == 0 {
					continue
				}
				candCount++
				if candCount > maxHTTPOutsideOwnerFields {
					return nil
				}
				p := "query." + k
				val := strings.Join(vs, ",")
				if isURLQueryMarkedNoise(k, val, n.url) {
					continue
				}
				if allDiffsAreNonEntityEphemeral([]strictField{{diff: models.MockFieldDiff{Path: p}}}) {
					continue
				}
				if !addAbsentCandidatePath(p, val, recAt) {
					return nil
				}
			}
		}
		if m.Spec.HTTPReq.URLParams != nil {
			uKeys := make([]string, 0, len(m.Spec.HTTPReq.URLParams))
			for k := range m.Spec.HTTPReq.URLParams {
				uKeys = append(uKeys, k)
			}
			slices.Sort(uKeys)
			for _, k := range uKeys {
				val := m.Spec.HTTPReq.URLParams[k]
				if parsedQueries[i] != nil {
					if _, dup := parsedQueries[i][k]; dup {
						continue
					}
				}
				candCount++
				if candCount > maxHTTPOutsideOwnerFields {
					return nil
				}
				p := "query." + k
				if isURLQueryMarkedNoise(k, val, n.url) {
					continue
				}
				if allDiffsAreNonEntityEphemeral([]strictField{{diff: models.MockFieldDiff{Path: p}}}) {
					continue
				}
				if !addAbsentCandidatePath(p, val, recAt) {
					return nil
				}
			}
		}
		if doc := parsedBodies[i]; doc != nil {
			if !flattenOutsideJSONFieldsBounded("", doc, n, maxHTTPOutsideOwnerFields, &candCount, func(p, val string) bool {
				return addAbsentCandidatePath(p, val, recAt)
			}, nil) {
				return nil
			}
		}
		if overLimit {
			return nil
		}
	}
	if len(liveFields) == 0 {
		return nil
	}

	rawValueAt := func(c indexedCand, path string) (string, bool) {
		m := c.mock
		if m == nil || m.Spec.HTTPReq == nil {
			return "", false
		}
		ensureCandParsed(c.idx, m)
		if strings.HasPrefix(path, "path.") {
			idxStr := strings.TrimPrefix(path, "path.")
			segIdx, err := strconv.Atoi(idxStr)
			segs := parsedPathSegs[c.idx]
			if err != nil || segIdx < 0 || segIdx >= len(segs) {
				return "", false
			}
			return segs[segIdx], true
		}
		if strings.HasPrefix(path, "query.") {
			key := strings.TrimPrefix(path, "query.")
			if q := parsedQueries[c.idx]; q != nil {
				if vs, ok := q[key]; ok && len(vs) > 0 {
					return strings.Join(vs, ","), true
				}
			}
			if m.Spec.HTTPReq.URLParams != nil {
				if v, ok := m.Spec.HTTPReq.URLParams[key]; ok {
					return v, true
				}
			}
			return "", false
		}
		if strings.HasPrefix(path, "body.") {
			dotPath := strings.TrimPrefix(path, "body.")
			doc := parsedBodies[c.idx]
			if doc == nil {
				return "", false
			}
			v, ok := lookupJSONDotPath(doc, dotPath)
			if !ok {
				return "", false
			}
			return formatOutsideJSONScalar(v)
		}
		return "", false
	}

	valueAt := func(c indexedCand, path string) (string, bool) {
		recVal, ok := rawValueAt(c, path)
		if ok {
			norm, skip := normalizeOutsideOwnerFieldValue(recVal, recordedTimestampOf(c.mock))
			if skip {
				return "", false
			}
			recVal = norm
		}
		if absentInLive != nil && absentInLive[path] {
			if !ok || recVal == "" || recVal == "0" || recVal == "false" {
				return "", true
			}
			return recVal, true
		}
		return recVal, ok
	}

	curPause, sched, hasSched := integrations.CurrentPauseIndex(mockDb)
	servable := func(c indexedCand) bool {
		return isHTTPOutsideServableMock(mockDb, servedTracker, oneLoginTr, claims, inOpenTest, curPause, sched, hasSched, c.mock)
	}

	fits, decided := integrations.FilterOutsideFieldOwners(indexed, valueAt, servable, liveFields, nil)
	if !decided {
		return nil
	}
	blocked := make(map[*models.Mock]bool)
	for i, ok := range fits {
		if !ok && cands[i] != nil {
			blocked[cands[i]] = true
		}
	}
	if len(blocked) == 0 {
		return nil
	}
	return blocked
}

func extractHTTPOutsideLiveFields(input *req, n strictNoise, refTime time.Time, maxFields int) (fields map[string]string, dropped map[string]bool, overLimit bool) {
	if input == nil {
		return nil, nil, false
	}
	seenCount := 0
	markDropped := func(path string) {
		if dropped == nil {
			dropped = make(map[string]bool, 4)
		}
		dropped[path] = true
	}
	isLockInput := httpInputIsLockRenewal(input) || integrations.HasLockOwnerOrTimeField(string(input.body))
	setField := func(path, val string) bool {
		if isLockInput && isHTTPBucketLockOwnerFieldName(path) {
			markDropped(path)
			return true
		}
		norm, skip := normalizeOutsideOwnerFieldValue(val, refTime)
		if skip {
			markDropped(path)
			return true
		}
		if fields == nil {
			fields = make(map[string]string, 8)
		}
		fields[path] = norm
		return true
	}
	if input.url != nil {
		trimmed := strings.Trim(input.url.Path, "/")
		if trimmed != "" {
			segs := strings.Split(trimmed, "/")
			for i, seg := range segs {
				if seg == "" {
					continue
				}
				seenCount++
				if maxFields > 0 && seenCount > maxFields {
					return nil, nil, true
				}
				p := "path." + strconv.Itoa(i)
				if isURLPathSegMarkedNoise(seg, n.url) {
					markDropped(p)
					continue
				}
				if !setField(p, seg) {
					return nil, nil, true
				}
			}
		}
	}
	if input.url != nil && input.url.RawQuery != "" {
		q := input.url.Query()
		qKeys := make([]string, 0, len(q))
		for k := range q {
			qKeys = append(qKeys, k)
		}
		slices.Sort(qKeys)
		for _, k := range qKeys {
			vs := q[k]
			if len(vs) == 0 {
				continue
			}
			seenCount++
			if maxFields > 0 && seenCount > maxFields {
				return nil, nil, true
			}
			p := "query." + k
			val := strings.Join(vs, ",")
			if isURLQueryMarkedNoise(k, val, n.url) {
				markDropped(p)
				continue
			}
			if allDiffsAreNonEntityEphemeral([]strictField{{diff: models.MockFieldDiff{Path: p}}}) {
				markDropped(p)
				continue
			}
			if !setField(p, val) {
				return nil, nil, true
			}
		}
	}
	if len(input.body) > 0 && pkg.IsJSON(input.body) {
		dec := json.NewDecoder(bytes.NewReader(input.body))
		dec.UseNumber()
		var doc any
		if dec.Decode(&doc) == nil {
			if !flattenOutsideJSONFieldsBounded("", doc, n, maxFields, &seenCount, setField, markDropped) {
				return nil, nil, true
			}
		}
	}
	return fields, dropped, false
}

func isURLQueryMarkedNoise(key, val string, urlNoise []*regexp.Regexp) bool {
	if len(urlNoise) == 0 {
		return false
	}
	pair := key + "=" + val
	for _, re := range urlNoise {
		if re != nil && (re.MatchString(val) || re.MatchString(pair)) {
			return true
		}
	}
	return false
}

func flattenOutsideJSONFieldsBounded(prefix string, v any, n strictNoise, maxFields int, count *int, emit func(path, val string) bool, markDropped func(path string)) bool {
	switch cur := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(cur))
		for k := range cur {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			next := k
			if prefix != "" {
				next = prefix + "." + k
			}
			if !flattenOutsideJSONFieldsBounded(next, cur[k], n, maxFields, count, emit, markDropped) {
				return false
			}
		}
		return true
	default:
		if prefix == "" {
			return true
		}
		s, ok := formatOutsideJSONScalar(cur)
		if !ok {
			return true
		}
		if count != nil {
			*count++
			if maxFields > 0 && *count > maxFields {
				return false
			}
		}
		p := "body." + prefix
		if !n.body.Empty() && (n.body.Covers(p, s, true) || n.body.Covers(prefix, s, true)) {
			if markDropped != nil {
				markDropped(p)
			}
			return true
		}
		if allDiffsAreNonEntityEphemeral([]strictField{{diff: models.MockFieldDiff{Path: p}}}) {
			if markDropped != nil {
				markDropped(p)
			}
			return true
		}
		return emit(p, s)
	}
}

func formatOutsideJSONScalar(v any) (string, bool) {
	switch val := v.(type) {
	case string:
		return val, true
	case json.Number:
		return val.String(), true
	case bool:
		if val {
			return "true", true
		}
		return "false", true
	default:
		return "", false
	}
}

func isOutsideCounterFieldPath(path string) bool {
	leaf := strings.ToLower(strings.TrimSpace(path))
	if dot := strings.LastIndexByte(leaf, '.'); dot >= 0 {
		leaf = leaf[dot+1:]
	}
	if br := strings.IndexByte(leaf, '['); br >= 0 {
		leaf = leaf[:br]
	}
	switch leaf {
	case "count", "seq", "sequence", "attempt", "retry", "retries", "jobs",
		"total", "size", "length", "len", "offset", "cursor":
		return true
	}
	return false
}

func allNonClockDiffsAreSeqCounter(diffs []strictField) bool {
	hasCounter := false
	for _, d := range diffs {
		if d.clock || isDateOrTimestampLikePair(unquoteStrictDiffVal(d.diff.Expected), unquoteStrictDiffVal(d.diff.Actual)) {
			continue
		}
		if allDiffsAreNonEntityEphemeral([]strictField{d}) {
			continue
		}
		if strings.HasPrefix(strings.ToLower(d.diff.Path), "header.") {
			continue
		}
		if !isOutsideCounterFieldPath(d.diff.Path) {
			return false
		}
		hasCounter = true
	}
	return hasCounter
}

func anyDiffIsStructuredID(diffs []strictField) bool {
	for _, d := range diffs {
		rv := unquoteStrictDiffVal(d.diff.Expected)
		lv := unquoteStrictDiffVal(d.diff.Actual)
		if (dynamicval.IsUUID(rv) && dynamicval.IsUUID(lv)) ||
			(dynamicval.IsUUIDNoDash(rv) && dynamicval.IsUUIDNoDash(lv)) ||
			(dynamicval.IsULID(rv) && dynamicval.IsULID(lv)) ||
			(dynamicval.IsObjectID(rv) && dynamicval.IsObjectID(lv)) ||
			(dynamicval.IsKSUID(rv) && dynamicval.IsKSUID(lv)) {
			return true
		}
	}
	return false
}

func allNonClockDiffsAreSeqCounterOrHostPodOrLockOwner(diffs []strictField) bool {
	hasAllowed := false
	for _, d := range diffs {
		if d.clock || isDateOrTimestampLikePair(unquoteStrictDiffVal(d.diff.Expected), unquoteStrictDiffVal(d.diff.Actual)) {
			continue
		}
		if isOutsideCounterFieldPath(d.diff.Path) || allDiffsAreNonEntityEphemeral([]strictField{d}) {
			hasAllowed = true
			continue
		}
		if strings.HasPrefix(strings.ToLower(d.diff.Path), "header.") {
			continue
		}
		rv := unquoteStrictDiffVal(d.diff.Expected)
		lv := unquoteStrictDiffVal(d.diff.Actual)
		if (dynamicval.IsUUID(rv) && dynamicval.IsUUID(lv)) ||
			(dynamicval.IsUUIDNoDash(rv) && dynamicval.IsUUIDNoDash(lv)) ||
			(dynamicval.IsULID(rv) && dynamicval.IsULID(lv)) ||
			(dynamicval.IsObjectID(rv) && dynamicval.IsObjectID(lv)) ||
			(dynamicval.IsKSUID(rv) && dynamicval.IsKSUID(lv)) {
			continue
		}
		if isHTTPBucketHostOrPodFieldName(d.diff.Path) || isHTTPBucketLockOwnerFieldName(d.diff.Path) ||
			httpValuesMatchAfterStrippingSharedIDs(rv, lv) {
			hasAllowed = true
			continue
		}
		return false
	}
	return hasAllowed
}

func allHTTPMocksOutsideEveryTest(mockDb integrations.MockMemDb, own func(*models.Mock) bool, cands []*models.Mock) bool {
	if len(cands) == 0 {
		return false
	}
	for _, m := range cands {
		if m == nil {
			continue
		}
		if (own != nil && own(m)) || !integrations.IsOutsideEveryTestRecording(mockDb, m) {
			return false
		}
	}
	return true
}

func isURLPathSegMarkedNoise(seg string, urlNoise []*regexp.Regexp) bool {
	if len(urlNoise) == 0 {
		return false
	}
	for _, re := range urlNoise {
		if re != nil && re.MatchString(seg) {
			return true
		}
	}
	return false
}

func normalizeOutsideOwnerFieldValue(val string, ref time.Time) (string, bool) {
	if integrations.IsOutsideOwnerClockValue(val, ref) {
		return "", true
	}
	if skel, hasDate := dynamicval.DatedTextStaticSkeleton(val, ref); hasDate {
		if skel == "\x00" {
			return "", true
		}
		return skel, false
	}
	return val, false
}

func isEmbeddedDatedTextSameNonDatePair(rv string, recAt time.Time, lv string, liveNow time.Time) bool {
	sa, okA := dynamicval.DatedTextStaticSkeleton(rv, recAt)
	if !okA || sa == "\x00" {
		return false
	}
	sb, okB := dynamicval.DatedTextStaticSkeleton(lv, liveNow)
	if !okB || sb == "\x00" {
		return false
	}
	return sa == sb
}

func allStrictDiffsEmbeddedDatedTextSameNonDate(input *req, m *models.Mock, diffs []strictField, recAt, liveNow time.Time) bool {
	if len(diffs) == 0 || input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	for _, d := range diffs {
		if d.diff.Kind != models.DiffKindValueChanged {
			return false
		}
		if d.diff.Path == "path" {
			if input.url == nil {
				return false
			}
			recPath, ok := recordedURLPath(m.Spec.HTTPReq.URL)
			if !ok {
				return false
			}
			rSegs := strings.Split(strings.Trim(recPath, "/"), "/")
			lSegs := strings.Split(strings.Trim(input.url.Path, "/"), "/")
			if len(rSegs) != len(lSegs) {
				return false
			}
			anyDiff := false
			for i := range rSegs {
				if rSegs[i] == lSegs[i] {
					continue
				}
				anyDiff = true
				if !isEmbeddedDatedTextSameNonDatePair(rSegs[i], recAt, lSegs[i], liveNow) {
					return false
				}
			}
			if !anyDiff {
				return false
			}
			continue
		}
		if strings.HasPrefix(d.diff.Path, "query.") && input.url != nil {
			key := strings.TrimPrefix(d.diff.Path, "query.")
			recQ := recordedCleanQuery(m.Spec.HTTPReq.URL, m.Spec.HTTPReq.URLParams)
			liveQ := cleanNonKeployQuery(input.url.Query())
			rv := strings.Join(recQ[key], ", ")
			lv := strings.Join(liveQ[key], ", ")
			if rv == "" || lv == "" || !isEmbeddedDatedTextSameNonDatePair(rv, recAt, lv, liveNow) {
				return false
			}
			continue
		}
		rv := strings.TrimSpace(unquoteStrictDiffVal(d.diff.Expected))
		lv := strings.TrimSpace(unquoteStrictDiffVal(d.diff.Actual))
		if rv == "" || lv == "" || !isEmbeddedDatedTextSameNonDatePair(rv, recAt, lv, liveNow) {
			return false
		}
	}
	return true
}

func outsideBodyLeafValueAllowed(liveBody []byte, recBody, dotPath string, recAt, liveNow time.Time) bool {
	if len(liveBody) == 0 || strings.TrimSpace(recBody) == "" || dotPath == "" {
		return false
	}
	var liveDoc, recDoc any
	if json.Unmarshal(liveBody, &liveDoc) != nil || json.Unmarshal([]byte(recBody), &recDoc) != nil {
		return false
	}
	lv, lok := lookupJSONDotPath(liveDoc, dotPath)
	rv, rok := lookupJSONDotPath(recDoc, dotPath)
	if !lok || !rok {
		return false
	}
	ls, lstr := lv.(string)
	rs, rstr := rv.(string)
	if !lstr || !rstr {
		return false
	}
	if isClockDateOrTimePair(rs, recAt, ls, liveNow) ||
		isDatedTextAllowedPair(rs, recAt, ls, liveNow) {
		return true
	}
	if hasDatedTextNonDateMismatch(rs, recAt, ls, liveNow) ||
		(isOutsidePlainNumberedID(rs) && isOutsidePlainNumberedID(ls)) {
		return false
	}
	rc := queryValueTypeClass(rs)
	lc := queryValueTypeClass(ls)
	return rc != "" && rc == lc
}

func lookupJSONDotPath(doc any, dotPath string) (any, bool) {
	cur := doc
	for _, seg := range strings.Split(dotPath, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := m[seg]
		if !exists {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

// httpOutsidePauseAnswerBytes produces valid JSON canonical response bytes for
// DecideOutsideChangedCall's once-per-shape "carries data" comparison,
// stripping server receipt and proxy transport/timing headers so
// AnswersEqualApartFromTimes still walks JSON timestamps while ignoring
// proxy timing/receipt headers regardless of response text.
func httpOutsidePauseAnswerBytes(m *models.Mock) []byte {
	resp := httpRespOf(m)
	if resp == nil {
		return nil
	}
	hdrs := make(map[string]string, len(resp.Header))
	for k, v := range resp.Header {
		lk := strings.ToLower(strings.TrimSpace(k))
		if isHTTPOutsideReceiptIgnoredHeader(lk) {
			continue
		}
		hdrs[lk] = strings.TrimSpace(v)
	}
	bodyTrim := strings.TrimSpace(resp.EffectiveBody())
	if len(bodyTrim) > 0 && (bodyTrim[0] == '{' || bodyTrim[0] == '[') && json.Valid([]byte(bodyTrim)) {
		env := struct {
			Status  int               `json:"status"`
			Headers map[string]string `json:"headers,omitempty"`
			Body    json.RawMessage   `json:"body"`
		}{
			Status:  resp.StatusCode,
			Headers: hdrs,
			Body:    json.RawMessage(bodyTrim),
		}
		if out, err := json.Marshal(env); err == nil {
			return out
		}
	}
	env := struct {
		Status  int               `json:"status"`
		Headers map[string]string `json:"headers,omitempty"`
		Text    string            `json:"text"`
	}{
		Status:  resp.StatusCode,
		Headers: hdrs,
		Text:    bodyTrim,
	}
	out, err := json.Marshal(env)
	if err != nil {
		return []byte(bodyTrim)
	}
	return out
}

func anyDiffIsPlainEntityIDField(diffs []strictField) bool {
	for _, d := range diffs {
		p := strings.ToLower(strings.TrimSpace(d.diff.Path))
		if !strings.HasPrefix(p, "body.") {
			continue
		}
		leaf := strings.TrimPrefix(p, "body.")
		if dot := strings.LastIndexByte(leaf, '.'); dot >= 0 {
			leaf = leaf[dot+1:]
		}
		if leaf == "id" {
			return true
		}
	}
	return false
}

func mergeHTTPOutsideWriteDiffs(dst, add []integrations.OutsideWriteDiff) []integrations.OutsideWriteDiff {
	if len(add) == 0 {
		return dst
	}
	if len(dst) == 0 {
		return append([]integrations.OutsideWriteDiff(nil), add...)
	}
	// Preserve the strictest verdict across all fitting candidates:
	// never let an earlier AppMinted candidate mask an Unclear/Different diff.
	hasUnclear := false
	for _, d := range dst {
		if d.Verdict == dynamicval.VerdictUnclear || d.Verdict == dynamicval.VerdictDifferent {
			hasUnclear = true
			break
		}
	}
	if !hasUnclear {
		for _, d := range add {
			if d.Verdict == dynamicval.VerdictUnclear || d.Verdict == dynamicval.VerdictDifferent {
				return append(dst, d)
			}
		}
	}
	return dst
}

func allOutsideDiffsAppMadeOrUnclear(diffs []integrations.OutsideWriteDiff) bool {
	if len(diffs) == 0 {
		return false
	}
	for _, d := range diffs {
		if d.MarkedOrMasked || d.ListOrderOnly {
			continue
		}
		if d.Verdict != dynamicval.VerdictAppMinted && d.Verdict != dynamicval.VerdictUnclear {
			return false
		}
	}
	return true
}

// pickHTTPOutsideChangedReadFallback answers a changed outside-of-test READ
// as the released version does (with one notice per call shape) when DecideOutsideChangedCall
// refuses due to pause/exhaustion and all differences are app-made or UNCLEAR.
func (h *HTTP) pickHTTPOutsideChangedReadFallback(
	mockDb integrations.MockMemDb,
	input *req,
	ordered []*models.Mock,
	servedTracker *servedInReplayTracker,
	oneLoginTr *oneLoginCITracker,
	claims *httpOutsidePauseClaims,
	dryCheck bool,
) *models.Mock {
	curPause, sched, hasSched := integrations.CurrentPauseIndex(mockDb)
	var eligible []*models.Mock
	for _, m := range ordered {
		if m == nil {
			continue
		}
		if hasSched {
			if recPause, placed := integrations.RecordingPauseIndex(sched, m); placed && recPause > curPause {
				continue
			}
		}
		eligible = append(eligible, m)
	}
	if len(eligible) == 0 {
		for _, m := range ordered {
			if m != nil {
				eligible = append(eligible, m)
			}
		}
		if len(eligible) == 0 {
			return nil
		}
	}
	if dryCheck {
		return nil
	}
	var picked *models.Mock
	if u := pickHTTPEarliestUnusedInPresentPause(mockDb, servedTracker, oneLoginTr, claims, eligible); u != nil {
		picked = u
	} else {
		for _, m := range eligible {
			if !httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, m) {
				if claims == nil || claims.tryReserve(m.Name) {
					picked = m
					break
				}
			}
		}
		if picked == nil {
			for i := len(eligible) - 1; i >= 0; i-- {
				if isReadOnlyOrLookupHTTPInput(input) || httpOutsideMockRepeatableInStore(mockDb, eligible[i], nil) {
					picked = eligible[i]
					break
				}
			}
		}
	}
	if picked != nil && h.Logger != nil {
		if pairs := h.headerPreferencePairsFor(mockDb); pairs != nil {
			route := noticeRouteKey(input, picked)
			if pairs.EmitNoticeOnce("outside_read_fallback:" + route) {
				h.Logger.Info("HTTP replay notice: outside-of-test changed read answered as released (reported once per call shape; values omitted)",
					zap.String("route", route))
			}
		}
	}
	return picked
}
