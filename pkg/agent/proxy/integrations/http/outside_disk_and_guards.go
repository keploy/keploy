package http

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// isHTTPStatusOnlyWrite reports whether (input, m) is a mutating HTTP write
// whose recorded response carries no data payload (a pure 2xx empty or "{}"
// receipt). Reads and writes whose answer returns data (ids, rows, counters,
// or spilled >=8 KiB bodies) return false so shared guards treat them as
// data-bearing calls.
func isHTTPStatusOnlyWrite(input *req, m *models.Mock) bool {
	if input == nil || m == nil {
		return false
	}
	if input.method == http.MethodGet || input.method == http.MethodHead || isReadOnlyHTTPInput(input) || isReadOnlyHTTPMock(m) {
		return false
	}
	if m.HasSpilledResponse() {
		return false
	}
	return isHTTPPureReceiptResponse(m.Spec.HTTPResp)
}

// httpChangedVerdictForR1 classifies a candidate's value-judge outcome for
// integrations.BorrowedByChangedCall: equal, app-made (UUID/now()/clock-shifted
// date), and noise-marked diffs return VerdictAppMinted (never skipped under
// static dedup), while unproved diffs return VerdictUnclear so neighbour-owned
// recordings are skipped.
func httpChangedVerdictForR1(diffs []strictField, cand dynamicMatchCandidate, candMarks markedFieldChecker) dynamicval.Verdict {
	if !cand.anyUnclear {
		return dynamicval.VerdictAppMinted
	}
	if allDiffsMarkedAsNoise(diffs, candMarks) {
		return dynamicval.VerdictAppMinted
	}
	if (cand.allTimeDiffs || cand.exactTZTimeDiffs) && !cand.hasClockMismatch && !cand.hasNonDateOrTimeDiff {
		return dynamicval.VerdictAppMinted
	}
	return dynamicval.VerdictUnclear
}

// hasMultipleExactURLWritesInPool reports whether pool contains at least two
// distinct HTTP write recordings on the exact same method, path, and query as
// input (for example a periodic heartbeat/poll write recorded multiple times
// with changing nonces).
func hasMultipleExactURLWritesInPool(pool []*models.Mock, input *req) bool {
	if input == nil || input.url == nil || len(pool) < 2 {
		return false
	}
	if input.method == http.MethodGet || input.method == http.MethodHead || isReadOnlyHTTPInput(input) {
		return false
	}
	count := 0
	for _, m := range pool {
		if m == nil || m.Spec.HTTPReq == nil || string(m.Spec.HTTPReq.Method) != input.method {
			continue
		}
		if mockMatchesExactPathAndQuery(input, m) {
			count++
			if count >= 2 {
				return true
			}
		}
	}
	return false
}

// responseEchoesRecordedDiffValue reports whether m's recorded response body
// contains any non-trivial recorded request value that differed in diffs (for
// example an account lookup returning the queried customer record).
func responseEchoesRecordedDiffValue(m *models.Mock, diffs []strictField) bool {
	if m == nil || len(diffs) == 0 {
		return false
	}
	resp := httpRespOf(m)
	if resp == nil {
		return false
	}
	body := resp.EffectiveBody()
	if body == "" {
		return false
	}
	for _, f := range diffs {
		rec := strings.TrimSpace(unquoteStrictDiffVal(f.diff.Expected))
		if len(rec) < 2 {
			continue
		}
		if strings.Contains(body, rec) {
			return true
		}
	}
	return false
}

// hasOutsideGuardPhaseInfo reports whether mockDb carries real store phase
// and ownership metadata (MockManager, heldScope, scopedMockDb, roundScope).
// Bare unit-test MockMemDb stubs that implement none of these interfaces have
// no replay-phase context and bypass phase-specific outside-recording refusals.
func hasOutsideGuardPhaseInfo(mockDb integrations.MockMemDb) bool {
	if mockDb == nil {
		return false
	}
	if _, ok := mockDb.(integrations.OutsideEveryTestRecordingChecker); ok {
		return true
	}
	if _, ok := mockDb.(integrations.OpenTestChecker); ok {
		return true
	}
	if _, ok := mockDb.(integrations.BeforeFirstTestChecker); ok {
		return true
	}
	return false
}

// allowHTTPChangedDiffInPhase delegates changed-value dynamic matches (both
// app-minted and unclear) through the shared outside-recording guard:
//   - For reads and data-bearing writes against outside recordings in a gap or
//     inside an open test, only moved clock timestamps, noise-marked fields, or
//     non-entity ephemeral headers/nonces stay allowed (never changed UUIDs,
//     ObjectIds, tokens, or plain identifiers).
//   - Data-free HTTP writes keep app-minted values, while unclear diffs on any
//     outside recording inside an open test (including status-only HTTP writes)
//     are refused unless excused by a noise mark, moved clock, rotated
//     credential secret, or identical worker message template.
func allowHTTPChangedDiffInPhase(
	mockDb integrations.MockMemDb,
	input *req,
	m *models.Mock,
	isOwn bool,
	diffs []strictField,
	cand dynamicMatchCandidate,
	candMarks markedFieldChecker,
	wordTemplateOK bool,
	multiExactURLWrite bool,
) bool {
	if mockDb == nil || input == nil || m == nil || !hasOutsideGuardPhaseInfo(mockDb) {
		return true
	}
	if !integrations.OutsideTestView(mockDb) && !integrations.IsOutsideEveryTestRecording(mockDb, m) {
		if isOwn || (!integrations.ExactServing(mockDb) && m.TestModeInfo.IsFiltered) {
			return true
		}
	}
	markedNoise := allDiffsMarkedAsNoise(diffs, candMarks)
	clockOnly := (cand.allTimeDiffs || cand.exactTZTimeDiffs) && !cand.hasClockMismatch && !cand.hasNonDateOrTimeDiff
	clockMoved := (cand.allTimeDiffs || cand.exactTZTimeDiffs) && !cand.hasClockMismatch
	nonEntity := allDiffsAreNonEntityEphemeral(diffs)
	dataFreeWrite := isHTTPDataFreeWrite(input, m)

	if !cand.anyUnclear {
		kind := dynamicval.KindID
		if clockOnly {
			kind = dynamicval.KindTimestamp
		}
		return integrations.AllowOutsideRecordingChangedValueWithKind(
			mockDb,
			m,
			dynamicval.VerdictAppMinted,
			kind,
			markedNoise || nonEntity,
			dataFreeWrite,
			integrations.OutsideRecordingWriteRefuse,
		)
	}
	if markedNoise || clockMoved || allDiffsAreRotatedCredentialSecret(diffs) || wordTemplateOK || (cand.allMaskedURLUnclear && !provenswitch.On()) {
		return true
	}
	if multiExactURLWrite && !cand.unclearInURL && !cand.unclearInPath && !cand.unclearInQuery &&
		isOutsideCallInGap(mockDb) && !responseEchoesRecordedDiffValue(m, diffs) {
		return true
	}
	if isOutsideCallInGap(mockDb) && !dataFreeWrite {
		return false
	}
	return integrations.AllowOutsideRecordingChangedValueWithKind(
		mockDb,
		m,
		dynamicval.VerdictUnclear,
		dynamicval.KindNone,
		false,
		isHTTPStatusOnlyWrite(input, m),
		integrations.OutsideRecordingWriteRefuse,
	)
}

// mockHasRedactedURLSlot reports whether m carries any secret-redacted URL
// path segment or query parameter (recorded as an exact anchored literal in
// m.Noise). Outside second look must never guess across secret-redacted URLs
// when no URLRedaction verifier is installed.
func mockHasRedactedURLSlot(m *models.Mock) bool {
	if m == nil || len(m.Noise) == 0 || m.Spec.HTTPReq == nil {
		return false
	}
	if pathHasRedactedSegment(m) {
		return true
	}
	if len(m.Spec.HTTPReq.URLParams) > 0 {
		for k := range m.Spec.HTTPReq.URLParams {
			if mockParamRedacted(m.Spec.HTTPReq.URLParams, k, m.Noise) {
				return true
			}
		}
	}
	if raw := m.Spec.HTTPReq.URL; strings.Contains(raw, "?") {
		recQ := recordedCleanQuery(raw, m.Spec.HTTPReq.URLParams)
		if len(recQ) > 0 {
			flat := make(map[string]string, len(recQ))
			for k, vs := range recQ {
				flat[k] = strings.Join(vs, ", ")
			}
			for k := range flat {
				if mockParamRedacted(flat, k, m.Noise) {
					return true
				}
			}
		}
	}
	return false
}

// allowHTTPOutsideRecordingChangedValue delegates to the shared outside-
// recording guard: inside an open test, a call with an unproved changed value
// must never receive a recording from outside every test (treating reads and
// data-bearing writes as reads, and refusing status-only HTTP writes as well).
func allowHTTPOutsideRecordingChangedValue(mockDb integrations.MockMemDb, input *req, m *models.Mock) bool {
	return allowHTTPOutsideRecordingChangedValueMarked(mockDb, input, m, false)
}

func allowHTTPOutsideRecordingChangedValueMarked(mockDb integrations.MockMemDb, input *req, m *models.Mock, markedNoise bool) bool {
	if !hasOutsideGuardPhaseInfo(mockDb) {
		return true
	}
	return integrations.AllowOutsideRecordingChangedValueWithKind(
		mockDb,
		m,
		dynamicval.VerdictUnclear,
		dynamicval.KindNone,
		markedNoise,
		isHTTPStatusOnlyWrite(input, m),
		integrations.OutsideRecordingWriteRefuse,
	)
}

func allDiffsMarkedAsNoise(diffs []strictField, marks markedFieldChecker) bool {
	if len(diffs) == 0 || marks.isEmpty() {
		return false
	}
	for _, f := range diffs {
		if !marks.allowsDiff(f.diff.Path, unquoteStrictDiffVal(f.diff.Expected), unquoteStrictDiffVal(f.diff.Actual)) {
			return false
		}
	}
	return true
}

func allDiffsAreNonEntityEphemeral(diffs []strictField) bool {
	if len(diffs) == 0 {
		return false
	}
	for _, f := range diffs {
		p := strings.ToLower(f.diff.Path)
		if strings.HasPrefix(p, "header.") {
			continue
		}
		if f.diff.Kind != models.DiffKindValueChanged {
			return false
		}
		leaf := p
		if strings.HasPrefix(leaf, "body.") {
			leaf = strings.TrimPrefix(leaf, "body.")
		} else if strings.HasPrefix(leaf, "query.") {
			leaf = strings.TrimPrefix(leaf, "query.")
		} else {
			return false
		}
		if dot := strings.LastIndexByte(leaf, '.'); dot >= 0 {
			leaf = leaf[dot+1:]
		}
		switch leaf {
		case "nonce", "request_id", "requestid", "req_id", "reqid",
			"trace_id", "traceid", "correlation_id", "correlationid",
			"csrf", "csrf_token", "client_secret", "clientsecret",
			"refresh_token", "access_token":
			continue
		default:
			return false
		}
	}
	return true
}

func allDiffsAreRotatedCredentialSecret(diffs []strictField) bool {
	if len(diffs) == 0 {
		return false
	}
	for _, f := range diffs {
		if f.diff.Kind != models.DiffKindValueChanged {
			return false
		}
		p := strings.ToLower(strings.TrimPrefix(f.diff.Path, "body."))
		switch p {
		case "client_secret", "clientsecret", "refresh_token", "access_token":
			continue
		default:
			return false
		}
	}
	return true
}

func mockMatchesExactPathAndQuery(input *req, m *models.Mock) bool {
	if input == nil || input.url == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	var rmPath string
	if _, fastPath, okFast := fastIndexedRequest(m); okFast {
		rmPath = fastPath
	} else {
		var okP bool
		rmPath, okP = recordedURLPath(m.Spec.HTTPReq.URL)
		if !okP {
			return false
		}
	}
	if normalizeExactPath(rmPath) != normalizeExactPath(input.url.Path) {
		return false
	}
	if input.url.RawQuery == "" && len(m.Spec.HTTPReq.URLParams) == 0 && strings.IndexByte(m.Spec.HTTPReq.URL, '?') < 0 {
		return true
	}
	return recordedQueryEqual(m.Spec.HTTPReq.URL, m.Spec.HTTPReq.URLParams, input.url.Query())
}

// outsideDiffsHaveIDOrEcho reports whether any non-noise difference between
// input and m is an identifier (UUID, ObjectId, token, or URL change) or
// echoed back inside m's recorded response body. Used to distinguish periodic
// multi-recording poll writes (POST /poll with changing nonces and plain acks)
// from customer/entity lookups.
func (h *HTTP) outsideDiffsHaveIDOrEcho(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	live destination,
	m *models.Mock,
	n strictNoise,
) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return true
	}
	if !mockMatchesExactPathAndQuery(input, m) {
		return true
	}
	diffs := strictDiff(ctx, input, live, m, n)
	if len(diffs) == 0 {
		return false
	}
	if m.HasSpilledResponse() || responseEchoesRecordedDiffValue(m, diffs) {
		return true
	}
	baseOpts := integrations.DynamicValOptions(mockDb, recordedTimestampOf(m))
	if baseOpts.Now.IsZero() {
		baseOpts.Now = integrations.AppClockNow(mockDb, time.Now())
	}
	var livePath, liveRawQuery string
	var liveQuery url.Values
	if input.url != nil {
		livePath = input.url.Path
		liveRawQuery = input.url.RawQuery
		liveQuery = input.url.Query()
	}
	cand, ok := evalCandidateDynamicDiffs(ctx, input, livePath, liveRawQuery, liveQuery, m, n, diffs, baseOpts, dynamicBindingSnapshot{})
	if !ok {
		// VerdictDifferent on a multi-recording poll body (e.g. changing short
		// poll nonce "aaaa" -> "yyyy" with non-echoed {"ack":2} response) is
		// not an entity/customer ID lookup; reject if a diff carries a URL
		// change, structured ID (UUID/ObjectId/ULID), or an entity-ID field.
		for _, f := range diffs {
			if strings.HasPrefix(f.diff.Path, "url.") || strings.HasPrefix(f.diff.Path, "query.") {
				return true
			}
			leaf := strings.ToLower(strings.TrimPrefix(f.diff.Path, "body."))
			if dot := strings.LastIndexByte(leaf, '.'); dot >= 0 {
				leaf = leaf[dot+1:]
			}
			switch leaf {
			case "id", "user_id", "userid", "customer_id", "customerid",
				"account_id", "accountid", "order_id", "orderid", "item_id", "itemid",
				"job_id", "jobid", "tenant_id", "tenantid", "customer", "user",
				"account", "email", "key":
				return true
			}
			rec := strings.TrimSpace(unquoteStrictDiffVal(f.diff.Expected))
			liveV := strings.TrimSpace(unquoteStrictDiffVal(f.diff.Actual))
			if dynamicval.IsUUID(rec) || dynamicval.IsUUID(liveV) ||
				dynamicval.IsObjectID(rec) || dynamicval.IsObjectID(liveV) ||
				dynamicval.IsULID(rec) || dynamicval.IsULID(liveV) {
				return true
			}
		}
		return false
	}
	if !cand.anyUnclear {
		clockOnly := (cand.allTimeDiffs || cand.exactTZTimeDiffs) && !cand.hasClockMismatch && !cand.hasNonDateOrTimeDiff
		if !clockOnly && !allDiffsAreNonEntityEphemeral(diffs) {
			return true
		}
	}
	return cand.unclearInURL || cand.unclearInPath || cand.unclearInQuery
}

// isHTTPDataFreeWrite reports whether (input, m) is a mutating HTTP write
// whose recorded answer carries no entity/customer data (empty, "{}", "true",
// or trivial {"ok":true} acks without returned ids, balances, or rows).
func isHTTPDataFreeWrite(input *req, m *models.Mock) bool {
	if isHTTPStatusOnlyWrite(input, m) {
		return true
	}
	if input == nil || m == nil || m.HasSpilledResponse() {
		return false
	}
	if input.method == http.MethodGet || input.method == http.MethodHead || isReadOnlyHTTPInput(input) || isReadOnlyHTTPMock(m) {
		return false
	}
	resp := m.Spec.HTTPResp
	if resp == nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false
	}
	b := strings.TrimSpace(resp.EffectiveBody())
	switch b {
	case "", "{}", "true", `{"ok":true}`, `{"ok": true}`, `{"status":"ok"}`, `{"status": "ok"}`:
		return true
	}
	return false
}

func (h *HTTP) outsideDiffsAllowedWithPolicy(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	live destination,
	m *models.Mock,
	n strictNoise,
	clockOnly bool,
) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	// Fast-reject O(1) when only moved clocks are allowed, the live request
	// carries no clock/date value, the recording has no noise or PII masking,
	// and its path/query already differs.
	if clockOnly && len(m.Noise) == 0 && !mockMayHaveMaskedURL(m) &&
		len(n.url) == 0 && len(n.header) == 0 && len(n.headerPats) == 0 && n.body.Empty() &&
		!requestHasClockDateOrTime(input) && !mockMatchesExactPathAndQuery(input, m) {
		return false
	}
	diffs := strictDiff(ctx, input, live, m, n)
	if len(diffs) == 0 {
		return true
	}
	if allDiffsAreNonEntityEphemeral(diffs) {
		return true
	}
	if mockMayHaveMaskedURL(m) && strictMaskedPathMatchesMock(ctx, input, live, m, n) {
		return true
	}
	var livePath, liveRawQuery string
	var liveQuery url.Values
	if input.url != nil {
		livePath = input.url.Path
		liveRawQuery = input.url.RawQuery
		liveQuery = input.url.Query()
	}
	recAt := recordedTimestampOf(m)
	evalAllowed := func(opts dynamicval.Options) bool {
		if opts.Now.IsZero() {
			opts.Now = integrations.AppClockNow(mockDb, time.Now())
		}
		cand, ok := evalCandidateDynamicDiffs(ctx, input, livePath, liveRawQuery, liveQuery, m, n, diffs, opts, dynamicBindingSnapshot{})
		if !ok || cand.hasClockMismatch {
			return false
		}
		if cand.allMaskedURLUnclear && !provenswitch.On() {
			return true
		}
		if clockOnly {
			return (cand.allTimeDiffs || cand.exactTZTimeDiffs) && !cand.hasNonDateOrTimeDiff
		}
		return !cand.anyUnclear
	}
	// Outside every open test there is no inbound test request to supply
	// IsInboundPair/HasInboundDay, so the full origin index can only demote
	// candidates (never promote a plain differing ID into VerdictAppMinted).
	// Run a zero-origin-index precheck first so plain differing path/query IDs
	// never trigger a full buildOriginIndex scan or pin origin-index heap.
	if integrations.OutsideTestView(mockDb) {
		cheapOpts := dynamicval.Options{
			RecordedAt:   recAt,
			Now:          integrations.AppClockNow(mockDb, time.Now()),
			MockReplay:   integrations.MockReplaySession(mockDb),
			ClockZonePin: integrations.DynamicValClockZonePin(mockDb),
		}
		if ocp, ok := mockDb.(integrations.DynamicValObservedChangingProvider); ok {
			cheapOpts.IsObservedChanging = ocp.DynamicValObservedChanging
		}
		if !evalAllowed(cheapOpts) {
			return false
		}
	}
	return evalAllowed(integrations.DynamicValOptions(mockDb, recAt))
}

// isOutsideCallInGap reports whether mockDb is currently outside every test
// AFTER the first test in this set has started (the ordinary/held gap between
// tests, never before the first test).
func isOutsideCallInGap(mockDb integrations.MockMemDb) bool {
	if mockDb == nil || !integrations.OutsideTestView(mockDb) {
		return false
	}
	if b, ok := mockDb.(integrations.BeforeFirstTestChecker); ok {
		return !b.BeforeFirstTest()
	}
	if _, ok := mockDb.(integrations.StagedFinder); ok {
		cr := integrations.MarkCallRound(mockDb)
		if _, known := cr.Round(); known || cr.BeforeFirstTest() {
			return !cr.BeforeFirstTest()
		}
	}
	if wa, ok := mockDb.(integrations.WindowAware); ok {
		snap := wa.WindowSnapshot()
		return !snap.Active && snap.FirstTestFired
	}
	return false
}

// allowOutsideChangedValueForMock decides whether an outside-of-test call whose
// request differs from candidate m may use m.
//
//   - For reads and data-bearing writes in the gap between tests, changed IDs
//     (including UUIDs, ObjectIds, and tokens) are never excused as app-made;
//     only moved clock timestamps and noise-marked fields stay allowed.
//   - Pure data-free write receipts stay allowed (including app-minted UUIDs
//     such as event/registration ids).
//   - On URL-varied routes, reads, or gap data-bearing calls, an unproved
//     changed value is allowed ONLY before the first test AND while m is
//     unused (delegated to integrations.AllowSingleRecordedOutsideValue).
func (h *HTTP) allowOutsideChangedValueForMock(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	live destination,
	m *models.Mock,
	n strictNoise,
	servedTracker *servedInReplayTracker,
	enforceSingleValueRule bool,
) bool {
	return h.allowOutsideChangedValueForMockPrechecked(
		ctx, mockDb, input, live, m, n, servedTracker, h.oneLoginCITrackerFor(mockDb),
		isOutsideCallInGap(mockDb), enforceSingleValueRule, false, false,
	)
}

func (h *HTTP) allowOutsideChangedValueForMockPrechecked(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	live destination,
	m *models.Mock,
	n strictNoise,
	servedTracker *servedInReplayTracker,
	oneLoginTr *oneLoginCITracker,
	inGap bool,
	enforceSingleValueRule bool,
	precheckedAllow bool,
	hasPrechecked bool,
) bool {
	if !hasOutsideGuardPhaseInfo(mockDb) {
		return true
	}
	dataFree := isHTTPDataFreeWrite(input, m)
	// In the gap between tests, reads and data-bearing writes must never accept
	// a changed UUID/token/id in path, query, or body as app-made.
	if inGap && !dataFree {
		return h.outsideDiffsAllowedWithPolicy(ctx, mockDb, input, live, m, n, true)
	}
	if !enforceSingleValueRule {
		return true
	}
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	// Before the first test, check O(1) allowances first (data-free receipts
	// and unused outside recordings) before evaluating dynamic diffs so large
	// outside pools never scan or build the origin index on unused recordings.
	if dataFree {
		return true
	}
	if integrations.IsOutsideEveryTestRecording(mockDb, m) &&
		integrations.AllowSingleRecordedOutsideValue(mockDb, m) &&
		(servedTracker == nil || !servedTracker.wasServedInReplay(m.Name)) &&
		(oneLoginTr == nil || !oneLoginTr.wasRuleAServed(m.Name)) {
		return true
	}
	if hasPrechecked {
		return precheckedAllow
	}
	return h.outsideDiffsAllowedWithPolicy(ctx, mockDb, input, live, m, n, false)
}

// exactHTTPHeadersMatchWithNoise reports whether every non-ephemeral,
// non-noise-marked recorded header on m matches input.header verbatim, and
// every non-noise-marked credential/login header matches bidirectionally
// (so a live Authorization/Cookie/X-User-Id missing from m is never ignored).
func exactHTTPHeadersMatchWithNoise(input *req, m *models.Mock, headerNoise map[string][]string) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	isNoiseHdr := func(lk string) bool {
		if _, ok := headerNoise[lk]; ok {
			return true
		}
		for k := range headerNoise {
			if strings.EqualFold(k, lk) {
				return true
			}
		}
		for rn := range m.Spec.ReqBodyNoise {
			if strings.EqualFold(rn, "header."+lk) {
				return true
			}
		}
		return false
	}
	for hk, rv := range m.Spec.HTTPReq.Header {
		lk := strings.ToLower(strings.TrimSpace(hk))
		if lk == "host" || lk == "content-length" || lk == "user-agent" || lk == "accept-encoding" || lk == "connection" || isOutsideLoginEphemeralHeader(lk) || isNoiseHdr(lk) {
			continue
		}
		lvs := input.header.Values(hk)
		if len(lvs) == 0 {
			for lkIn, vs := range input.header {
				if strings.EqualFold(lkIn, hk) {
					lvs = vs
					break
				}
			}
		}
		if strings.Join(lvs, ", ") != rv {
			return false
		}
	}
	// Bidirectional login/credential header check: filter out explicitly
	// noise-marked login headers before delegating to coldCacheCredentialHeadersEqual.
	if len(headerNoise) == 0 && len(m.Spec.ReqBodyNoise) == 0 {
		return coldCacheCredentialHeadersEqual(m.Spec.HTTPReq.Header, input.header)
	}
	recCred := make(map[string]string, len(m.Spec.HTTPReq.Header))
	for k, v := range m.Spec.HTTPReq.Header {
		lk := strings.ToLower(strings.TrimSpace(k))
		if isColdCacheIdentityHeader(lk) && !isNoiseHdr(lk) {
			recCred[k] = v
		}
	}
	liveCred := make(http.Header, len(input.header))
	for k, vs := range input.header {
		lk := strings.ToLower(strings.TrimSpace(k))
		if isColdCacheIdentityHeader(lk) && !isNoiseHdr(lk) {
			liveCred[k] = vs
		}
	}
	return coldCacheCredentialHeadersEqual(recCred, liveCred)
}

// appStartExactHTTPRequestKey builds a full-request cache key (method, host,
// normalized path, sorted query, body digest, and canonical non-ephemeral
// non-noise headers) suitable for FindExactAppStartDiskMock miss memoization
// without colliding distinct requests or ports on the same route.
func appStartExactHTTPRequestKey(input *req, live destination, headerNoise map[string][]string) string {
	if input == nil || input.url == nil {
		return ""
	}
	hasher := sha256.New()
	_, _ = hasher.Write([]byte(input.method))
	_, _ = hasher.Write([]byte{0})
	_, _ = hasher.Write([]byte(strings.ToLower(live.host)))
	_, _ = hasher.Write([]byte{0})
	_, _ = hasher.Write([]byte(strings.ToLower(live.key)))
	_, _ = hasher.Write([]byte{0})
	_, _ = hasher.Write([]byte(normalizeExactPath(input.url.Path)))
	_, _ = hasher.Write([]byte{0})
	q := input.url.Query()
	if len(q) > 0 {
		qKeys := make([]string, 0, len(q))
		for k := range q {
			if strings.HasPrefix(strings.ToLower(k), "keploy") {
				continue
			}
			qKeys = append(qKeys, k)
		}
		sort.Strings(qKeys)
		for _, k := range qKeys {
			_, _ = hasher.Write([]byte(k))
			_, _ = hasher.Write([]byte{'='})
			_, _ = hasher.Write([]byte(strings.Join(q[k], ", ")))
			_, _ = hasher.Write([]byte{0})
		}
	}
	_, _ = hasher.Write([]byte{1})
	_, _ = hasher.Write(input.body)
	_, _ = hasher.Write([]byte{2})
	if len(input.header) > 0 {
		hKeys := make([]string, 0, len(input.header))
		lowerVals := make(map[string]string, len(input.header))
		for hk, vs := range input.header {
			lk := strings.ToLower(hk)
			if lk == "host" || lk == "content-length" || lk == "user-agent" || lk == "accept-encoding" || lk == "connection" || isOutsideLoginEphemeralHeader(lk) {
				continue
			}
			noiseMarked := false
			for nk := range headerNoise {
				if strings.EqualFold(nk, lk) {
					noiseMarked = true
					break
				}
			}
			if noiseMarked {
				continue
			}
			if _, seen := lowerVals[lk]; !seen {
				hKeys = append(hKeys, lk)
			}
			lowerVals[lk] = strings.Join(vs, ", ")
		}
		sort.Strings(hKeys)
		for _, lk := range hKeys {
			_, _ = hasher.Write([]byte(lk))
			_, _ = hasher.Write([]byte{':'})
			_, _ = hasher.Write([]byte(lowerVals[lk]))
			_, _ = hasher.Write([]byte{0})
		}
	}
	return "http-start:" + hex.EncodeToString(hasher.Sum(nil))
}

// tryFindExactAppStartDiskMock looks up an exact HTTP recording kept on disk
// at app start (before the first test) through the shared store door before
// any similarity or dynamic-segment pass runs. Every hit is consumed via
// MarkMockAsUsed so unused-mock pruning retains it.
func (h *HTTP) tryFindExactAppStartDiskMock(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	live destination,
	headerNoise map[string][]string,
) (*models.Mock, error) {
	if mockDb == nil || input == nil || input.url == nil || isDryMatch(ctx) {
		return nil, nil
	}
	if !integrations.ExactServing(mockDb) && integrations.RecordedWindowScheduleOf(mockDb) == nil {
		return nil, nil
	}
	if !integrations.OutsideTestView(mockDb) || !integrations.MarkCallRound(mockDb).BeforeFirstTest() {
		return nil, nil
	}
	target := strings.Join(input.header.Values(amzTargetHeader), ",")
	reqKeys := RequestKeysOf(input.method, input.url.Path, target, false)
	reqKey := appStartExactHTTPRequestKey(input, live, headerNoise)
	isRead := input.method == http.MethodGet || input.method == http.MethodHead || isReadOnlyHTTPInput(input)
	livePath := normalizeExactPath(input.url.Path)
	liveQuery := input.url.Query()

	hit, err := integrations.FindExactAppStartDiskMock(mockDb, integrations.AppStartDiskLookup{
		Kind:               models.HTTP,
		Keys:               reqKeys,
		RequestKey:         reqKey,
		IsRead:             isRead,
		RepeatWriteAtStart: true,
		RepeatWriteInGap:   true,
		Logger:             h.Logger,
		Equal: func(cand *models.Mock) bool {
			if cand == nil || cand.Kind != models.HTTP || cand.Spec.HTTPReq == nil || !hasHTTPResponseOrSpilled(cand) {
				return false
			}
			if models.IsMessageDelivery(cand) || hasVariables(cand) || isOpenAtStop(cand) || isExpectContinueRefused(cand) {
				return false
			}
			if string(cand.Spec.HTTPReq.Method) != input.method {
				return false
			}
			rmPath, okP := recordedURLPath(cand.Spec.HTTPReq.URL)
			if !okP || normalizeExactPath(rmPath) != livePath {
				return false
			}
			// Require exact destination (tier 0: same host and port); renamed
			// hosts and moved ports fall through to the second look where
			// host-tier ranking applies.
			if outsideWriteHostTier(live, cand, true) != 0 {
				return false
			}
			if !bytes.Equal(recordedBody(cand.Spec.HTTPReq), input.body) {
				return false
			}
			if !recordedQueryEqual(cand.Spec.HTTPReq.URL, cand.Spec.HTTPReq.URLParams, liveQuery) {
				return false
			}
			if !exactHTTPHeadersMatchWithNoise(input, cand, headerNoise) {
				return false
			}
			// Stated per-test recordings from unbegun future tests stay
			// off-limits; session/connection and legacy recordings without a
			// stated lifetime remain eligible at app start.
			if cand.StatesLifetime() && cand.TestModeInfo.Lifetime == models.LifetimePerTest && !isHTTPOutsideSafeExactMock(mockDb, cand) {
				return false
			}
			return true
		},
	})
	if err != nil || hit == nil {
		return nil, err
	}
	served, respErr := withResponse(hit)
	if respErr != nil {
		return nil, respErr
	}
	if st := servedInReplayFor(mockDb); st != nil && hit.Name != "" {
		st.recordServedWithDateSig(hit.Name, liveReadDateSignature(input))
	}
	h.recordServedLoginResponseCookies(ctx, input, live, mockDb, served, headerNoise)
	return served, nil
}

// recordHTTPUnmatchedRedactedURLNotice records one uncertain-answer notice
// when a lax or outside-second-look serve answers using a recording whose URL
// holds a masked literal that did not verify against the live request, or a
// one-way PII-masked URL whose path or query differed.
func recordHTTPUnmatchedRedactedURLNotice(mockDb integrations.MockMemDb, input *req, served *models.Mock, urlNoise []*regexp.Regexp) {
	if mockDb == nil || input == nil || served == nil {
		return
	}
	if len(served.Noise) > 0 {
		if _, unmatched := httpURLRedactedSlotCounts(input, served, urlNoise); unmatched > 0 {
			integrations.RecordUncertainAnswer(mockDb, models.UncertainAnswerNotice{
				Protocol: "http",
				Kind:     integrations.UncertainKindChangedValue,
				MockName: served.Name,
				Field:    "url",
				Reason:   "the recorded value is masked",
			})
			return
		}
	}
	if mockMayHaveMaskedURL(served) && served.Spec.HTTPReq != nil && input.url != nil {
		recPath, recQuery := recordedStrictURL(served)
		if recPath != input.url.Path || !equalQueryValues(recQuery, input.url.Query()) {
			integrations.RecordUncertainAnswer(mockDb, models.UncertainAnswerNotice{
				Protocol: "http",
				Kind:     integrations.UncertainKindUncomparedPayload,
				MockName: served.Name,
				Field:    "url",
				Reason:   integrations.UncertainReasonUncomparedPayload,
			})
		}
	}
}
