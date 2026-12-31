package http

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/envrewrite"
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
		if isOutsideCounterFieldPath(f.diff.Path) {
			continue
		}
		if f.diff.Path == "path" {
			rSegs := strings.Split(strings.Trim(strings.TrimSpace(unquoteStrictDiffVal(f.diff.Expected)), "/"), "/")
			lSegs := strings.Split(strings.Trim(strings.TrimSpace(unquoteStrictDiffVal(f.diff.Actual)), "/"), "/")
			for i := 0; i < len(rSegs); i++ {
				seg := strings.TrimSpace(rSegs[i])
				if len(seg) < 2 {
					continue
				}
				if i < len(lSegs) && seg == strings.TrimSpace(lSegs[i]) {
					continue
				}
				if strings.Contains(body, seg) {
					return true
				}
			}
			continue
		}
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

// responseEchoesNonClockRecordedDiffValue reports whether m's recorded
// response body repeats any differing non-clock request value in diffs,
// skipping counter fields, non-entity ephemeral fields, and clock-shifted
// date/time diffs (dynamicval.SameClockDistance / isClockDateOrTimePair).
// Used so a mixed date+UUID write whose response echoes ONLY the clock-shifted
// date stays served while a response echoing a differing UUID/ID is refused.
func responseEchoesNonClockRecordedDiffValue(mockDb integrations.MockMemDb, m *models.Mock, diffs []strictField) bool {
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
	recAt := recordedTimestampOf(m)
	opts := integrations.DynamicValOptions(mockDb, recAt)
	liveNow := opts.Now
	if liveNow.IsZero() {
		liveNow = integrations.AppClockNow(mockDb, time.Now())
		opts.Now = liveNow
	}
	for _, f := range diffs {
		single := []strictField{f}
		if isOutsideCounterFieldPath(f.diff.Path) || allDiffsAreNonEntityEphemeral(single) ||
			(strings.EqualFold(f.diff.Path, "body.id") && m.Spec.HTTPReq != nil && strings.Contains(m.Spec.HTTPReq.Body, `"jsonrpc"`)) {
			continue
		}
		fieldOpts := opts
		fieldOpts.FieldName = f.diff.Path
		if f.diff.Path == "path" {
			rSegs := strings.Split(strings.Trim(strings.TrimSpace(unquoteStrictDiffVal(f.diff.Expected)), "/"), "/")
			lSegs := strings.Split(strings.Trim(strings.TrimSpace(unquoteStrictDiffVal(f.diff.Actual)), "/"), "/")
			for i := 0; i < len(rSegs); i++ {
				rSeg := strings.TrimSpace(rSegs[i])
				if len(rSeg) < 2 {
					continue
				}
				lSeg := ""
				if i < len(lSegs) {
					lSeg = strings.TrimSpace(lSegs[i])
				}
				if rSeg == lSeg {
					continue
				}
				if lSeg != "" && (dynamicval.SameClockDistance(rSeg, lSeg, fieldOpts) || isClockDateOrTimePair(rSeg, recAt, lSeg, liveNow)) {
					continue
				}
				if strings.Contains(body, rSeg) {
					return true
				}
			}
			continue
		}
		rec := strings.TrimSpace(unquoteStrictDiffVal(f.diff.Expected))
		if len(rec) < 2 {
			continue
		}
		live := strings.TrimSpace(unquoteStrictDiffVal(f.diff.Actual))
		if live != "" && (dynamicval.SameClockDistance(rec, live, fieldOpts) || isClockDateOrTimePair(rec, recAt, live, liveNow)) {
			continue
		}
		if strings.Contains(body, rec) {
			return true
		}
	}
	return false
}

// responseEchoesAppMintedDiffValue reports whether m's recorded response body
// repeats any differing non-clock app-minted ID (UUID, ULID, ObjectID, or
// 16+/32-hex identifier) in diffs. Used on single startup recordings so
// non-correlated echoed-UUID writes stay refused while plain business words or
// amounts on single startup recordings remain answered on restart.
func responseEchoesAppMintedDiffValue(mockDb integrations.MockMemDb, m *models.Mock, diffs []strictField) bool {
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
	isEchoedID := func(v string) bool {
		return isUUID36(v) || isAppMintedIDToken(v) || segmentHasEmbeddedAppMintedID(v)
	}
	for _, f := range diffs {
		single := []strictField{f}
		if isOutsideCounterFieldPath(f.diff.Path) || allDiffsAreNonEntityEphemeral(single) {
			continue
		}
		if f.diff.Path == "path" {
			rSegs := strings.Split(strings.Trim(strings.TrimSpace(unquoteStrictDiffVal(f.diff.Expected)), "/"), "/")
			lSegs := strings.Split(strings.Trim(strings.TrimSpace(unquoteStrictDiffVal(f.diff.Actual)), "/"), "/")
			for i := 0; i < len(rSegs); i++ {
				rSeg := strings.TrimSpace(rSegs[i])
				if len(rSeg) < 16 {
					continue
				}
				lSeg := ""
				if i < len(lSegs) {
					lSeg = strings.TrimSpace(lSegs[i])
				}
				if rSeg == lSeg {
					continue
				}
				if isEchoedID(rSeg) && strings.Contains(body, rSeg) {
					return true
				}
			}
			continue
		}
		rec := strings.TrimSpace(unquoteStrictDiffVal(f.diff.Expected))
		if len(rec) < 16 {
			continue
		}
		if isEchoedID(rec) && strings.Contains(body, rec) {
			return true
		}
	}
	return false
}

// hasNonClockNonEphemeralReadDiff reports whether diffs contain at least one
// differing non-clock, non-counter, non-ephemeral value (checking URL path
// segment-by-segment so a moved date segment beside an ephemeral header or
// counter is not treated as an identity mismatch).
func hasNonClockNonEphemeralReadDiff(mockDb integrations.MockMemDb, m *models.Mock, diffs []strictField) bool {
	if m == nil || len(diffs) == 0 {
		return false
	}
	recAt := recordedTimestampOf(m)
	opts := integrations.DynamicValOptions(mockDb, recAt)
	liveNow := opts.Now
	if liveNow.IsZero() {
		liveNow = integrations.AppClockNow(mockDb, time.Now())
		opts.Now = liveNow
	}
	for _, f := range diffs {
		single := []strictField{f}
		if isOutsideCounterFieldPath(f.diff.Path) || allDiffsAreNonEntityEphemeral(single) ||
			(strings.EqualFold(f.diff.Path, "body.id") && m.Spec.HTTPReq != nil && strings.Contains(m.Spec.HTTPReq.Body, `"jsonrpc"`)) {
			continue
		}
		fieldOpts := opts
		fieldOpts.FieldName = f.diff.Path
		if f.diff.Path == "path" {
			rSegs := strings.Split(strings.Trim(strings.TrimSpace(unquoteStrictDiffVal(f.diff.Expected)), "/"), "/")
			lSegs := strings.Split(strings.Trim(strings.TrimSpace(unquoteStrictDiffVal(f.diff.Actual)), "/"), "/")
			if len(rSegs) != len(lSegs) {
				return true
			}
			for i := range rSegs {
				rSeg := strings.TrimSpace(rSegs[i])
				lSeg := strings.TrimSpace(lSegs[i])
				if rSeg == lSeg {
					continue
				}
				if rSeg != "" && lSeg != "" && (dynamicval.SameClockDistance(rSeg, lSeg, fieldOpts) || isClockDateOrTimePair(rSeg, recAt, lSeg, liveNow)) {
					continue
				}
				return true
			}
			continue
		}
		rec := strings.TrimSpace(unquoteStrictDiffVal(f.diff.Expected))
		live := strings.TrimSpace(unquoteStrictDiffVal(f.diff.Actual))
		if rec != "" && live != "" && (dynamicval.SameClockDistance(rec, live, fieldOpts) || isClockDateOrTimePair(rec, recAt, live, liveNow)) {
			continue
		}
		if isHTTPBucketWeekdayField(f.diff.Path) {
			if movedDate, okDate := httpMovedCalendarDateFromDiffs(diffs); okDate && httpBucketWeekdayMatchesTime(live, movedDate, nil) {
				continue
			}
		}
		return true
	}
	return false
}

// hasClockDateDiff reports whether diffs contain at least one differing clock
// date or timestamp value (in query, body, or a URL path segment), independent
// of whether evalCandidateDynamicDiffs succeeded.
func hasClockDateDiff(mockDb integrations.MockMemDb, m *models.Mock, diffs []strictField) bool {
	if m == nil || len(diffs) == 0 {
		return false
	}
	recAt := recordedTimestampOf(m)
	opts := integrations.DynamicValOptions(mockDb, recAt)
	liveNow := opts.Now
	if liveNow.IsZero() {
		liveNow = integrations.AppClockNow(mockDb, time.Now())
		opts.Now = liveNow
	}
	for _, f := range diffs {
		fieldOpts := opts
		fieldOpts.FieldName = f.diff.Path
		if f.diff.Path == "path" {
			rSegs := strings.Split(strings.Trim(strings.TrimSpace(unquoteStrictDiffVal(f.diff.Expected)), "/"), "/")
			lSegs := strings.Split(strings.Trim(strings.TrimSpace(unquoteStrictDiffVal(f.diff.Actual)), "/"), "/")
			if len(rSegs) == len(lSegs) {
				for i := range rSegs {
					rSeg := strings.TrimSpace(rSegs[i])
					lSeg := strings.TrimSpace(lSegs[i])
					if rSeg == lSeg || rSeg == "" || lSeg == "" {
						continue
					}
					if dynamicval.SameClockDistance(rSeg, lSeg, fieldOpts) || isClockDateOrTimePair(rSeg, recAt, lSeg, liveNow) {
						return true
					}
				}
			}
			continue
		}
		rec := strings.TrimSpace(unquoteStrictDiffVal(f.diff.Expected))
		live := strings.TrimSpace(unquoteStrictDiffVal(f.diff.Actual))
		if rec != "" && live != "" && (dynamicval.SameClockDistance(rec, live, fieldOpts) || isClockDateOrTimePair(rec, recAt, live, liveNow)) {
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
//   - Inside an open test against an outside recording, only moved clock
//     timestamps, noise-marked fields, non-entity ephemeral headers/nonces,
//     data-free writes, rotated credential secrets, single-login query API keys,
//     or identical worker message templates stay allowed.
//   - Outside a test (startup or between-test gaps), read-only calls allow
//     moved clocks, app-made IDs/pod names, and single-key API credentials via
//     outsideReadDiffValueAllowed while data-bearing writes defer to
//     DecideOutsideChangedCall.
func allowHTTPChangedDiffInPhase(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	m *models.Mock,
	isOwn bool,
	diffs []strictField,
	cand dynamicMatchCandidate,
	candMarks markedFieldChecker,
	wordTemplateOK bool,
	multiExactURLWrite bool,
	readMemo *outsideReadPoolMemo,
) bool {
	if mockDb == nil || input == nil || m == nil || !hasOutsideGuardPhaseInfo(mockDb) {
		return true
	}
	if !isReadOnlyOrLookupHTTPInput(input) && !isReadOnlyHTTPMock(m) && integrations.RefuseLaterPauseConcurrentChangedWrite(mockDb, m) {
		return false
	}
	if isHTTPBeforeFirstTest(mockDb) && !isReadOnlyOrLookupHTTPInput(input) && !isReadOnlyHTTPMock(m) &&
		!isHTTPDataFreeWrite(input, m) &&
		!allDiffsMarkedAsNoise(diffs, candMarks) &&
		!cand.allTimeDiffs && !cand.exactTZTimeDiffs &&
		len(m.Spec.Correlations) == 0 &&
		responseEchoesNonClockRecordedDiffValue(mockDb, m, diffs) {
		return false
	}
	if !integrations.OutsideTestView(mockDb) && !integrations.IsOutsideEveryTestRecording(mockDb, m) {
		if isOwn || (!integrations.ExactServing(mockDb) && m.TestModeInfo.IsFiltered) {
			return true
		}
	}
	markedNoise := allDiffsMarkedAsNoise(diffs, candMarks) ||
		(!cand.hasClockMismatch && allDiffsMarkedOrMovedDate(diffs, candMarks))
	clockOnly := (cand.allTimeDiffs || cand.exactTZTimeDiffs) && !cand.hasClockMismatch && !cand.hasNonDateOrTimeDiff
	clockMoved := (cand.allTimeDiffs || cand.exactTZTimeDiffs) && !cand.hasClockMismatch
	nonEntity := allDiffsAreNonEntityEphemeralAllowedByRule5(ctx, mockDb, nil, input, m, diffs) ||
		(!cand.hasClockMismatch && allDiffsAreNonEntityEphemeralOrMovedDate(diffs) &&
			(!httpDiffsNeedNameOnlyRule5(diffs) || !httpDiffsAnyNameOnlyRefusedByRule5(httpRule5ForStore(ctx, mockDb, nil, input), m, diffs)))
	dataFreeWrite := isHTTPDataFreeWrite(input, m)
	lockPolicy := httpLockWritePolicyForDiffs(httpInputIsLockRenewal(input), diffs)
	// Outside/non-own read carrying BOTH a changed date/time AND a changed
	// non-clock, non-ephemeral value (e.g. a new UUID alongside a new date)
	// must be refused in both gap and open-test states, matching baseline
	// (UUID-only reads and open-test own GETs remain answered).
	if isReadOnlyHTTPInput(input) && !markedNoise && hasClockDateDiff(mockDb, m, diffs) && hasNonClockNonEphemeralReadDiff(mockDb, m, diffs) {
		return false
	}
	if !isReadOnlyHTTPInput(input) && !markedNoise && httpWriteDiffDisallowed(ctx, mockDb, input, m, diffs, false) {
		return false
	}

	if cand.hasClockMismatch && isOutsideCallInGap(mockDb) && !markedNoise && !dataFreeWrite {
		return false
	}
	if !markedNoise && !allDiffsAreRotatedCredentialSecretAllowedByRule5(ctx, mockDb, nil, input, m, diffs) && hasLoginTokenDiff(input, diffs) {
		return false
	}
	if !markedNoise && (integrations.OutsideTestView(mockDb) || isTrackerAheadStore(mockDb)) &&
		hasOutsideURLDatedOrPlainNumberedMismatch(mockDb, input, m, diffs) {
		return false
	}

	if !cand.anyUnclear {
		if isReadOnlyHTTPInput(input) && (integrations.OutsideTestView(mockDb) || isTrackerAheadStore(mockDb)) {
			if st := servedInReplayFor(mockDb); st != nil && st.wasServedOwnExact(m.Name) {
				for _, d := range diffs {
					p := strings.ToLower(strings.TrimSpace(d.diff.Path))
					if (strings.HasPrefix(p, "query.") && isOutsideWriteEntityQueryKey(p)) ||
						(strings.HasPrefix(p, "body.") && isOutsideWriteProtectedBodyKey(p)) {
						return false
					}
				}
			}
		}
		kind := dynamicval.KindID
		if clockOnly {
			kind = dynamicval.KindTimestamp
		}
		if !integrations.OutsideTestView(mockDb) && integrations.IsOutsideEveryTestRecording(mockDb, m) &&
			allDiffsKnownAPIKeyQueryOnly(diffs) && soleAPIKeyRecordedAtRoute(mockDb, nil, input) {
			emitAPIKeyQueryNotice(mockDb, m, diffs)
			return true
		}
		if isReadOnlyHTTPInput(input) && nonEntity && !cand.hasClockMismatch {
			return true
		}
		isMutatingWrite := !isReadOnlyOrLookupHTTPInput(input) && !isReadOnlyHTTPMock(m)
		allowWrite := dataFreeWrite
		if isMutatingWrite && !dataFreeWrite {
			if !markedNoise && !nonEntity && !clockOnly && len(m.Spec.Correlations) == 0 && responseEchoesNonClockRecordedDiffValue(mockDb, m, diffs) {
				return false
			}
			if isOutsideCallInGap(mockDb) && !markedNoise && !nonEntity && !clockOnly {
				st := servedInReplayFor(mockDb)
				if integrations.IsRecordingUsed(mockDb, m) || (st != nil && st.wasServedInReplay(m.Name)) {
					return false
				}
			}
			allowWrite = true
		}
		if !isReadOnlyHTTPInput(input) && dataFreeWrite && httpInputIsLockRenewal(input) &&
			lockPolicy != integrations.OutsideRecordingWriteRefuseLockName &&
			integrations.IsOutsideEveryTestRecording(mockDb, m) &&
			!httpWriteDiffDisallowedForOutsideBare(ctx, mockDb, input, m, diffs) {
			return true
		}
		return integrations.AllowOutsideRecordingChangedValueWithKind(
			mockDb,
			m,
			dynamicval.VerdictAppMinted,
			kind,
			markedNoise || nonEntity,
			allowWrite,
			lockPolicy,
		)
	}
	if !integrations.OutsideTestView(mockDb) && integrations.IsOutsideEveryTestRecording(mockDb, m) &&
		allDiffsKnownAPIKeyQueryOnly(diffs) && soleAPIKeyRecordedAtRoute(mockDb, nil, input) {
		emitAPIKeyQueryNotice(mockDb, m, diffs)
		return true
	}
	wordTemplateAllowed := wordTemplateOK
	if wordTemplateAllowed && !integrations.OutsideTestView(mockDb) &&
		integrations.IsOutsideEveryTestRecording(mockDb, m) &&
		isReadOnlyOrLookupHTTPInput(input) &&
		!dataFreeWrite &&
		httpCandHasNonEphemeralUUIDDiff(cand) {
		wordTemplateAllowed = false
	}
	if markedNoise || nonEntity || clockMoved || allDiffsAreRotatedCredentialSecretAllowedByRule5(ctx, mockDb, nil, input, m, diffs) || wordTemplateAllowed || (cand.allMaskedURLUnclear && !provenswitch.On()) {
		return true
	}
	if isReadOnlyHTTPInput(input) && (integrations.OutsideTestView(mockDb) || isTrackerAheadStore(mockDb)) {
		allReadOK := len(diffs) > 0
		for _, d := range diffs {
			if !outsideReadDiffValueAllowed(ctx, mockDb, nil, input, m, d, !cand.anyUnclear, readMemo) {
				allReadOK = false
				break
			}
		}
		if allReadOK {
			return true
		}
	}
	if lockPolicy != integrations.OutsideRecordingWriteRefuseLockName {
		if multiExactURLWrite && !cand.unclearInURL && !cand.unclearInPath && !cand.unclearInQuery &&
			isOutsideCallInGap(mockDb) && !responseEchoesNonClockRecordedDiffValue(mockDb, m, diffs) {
			return true
		}
		if isOutsideCallInGap(mockDb) {
			return dataFreeWrite
		}
		// Bare-receipt outside writes (e.g. lock renewal with new pod name and
		// as-recorded clocks in an open test) pass only when m is an
		// outside-every-test recording and every differing field is admitted by
		// dynamicval.AdmitBareReceiptWriteDiffWithOptions.
		if !isReadOnlyHTTPInput(input) && dataFreeWrite && (!cand.hasClockMismatch || httpInputIsLockRenewal(input)) &&
			integrations.IsOutsideEveryTestRecording(mockDb, m) &&
			!httpWriteDiffDisallowedForOutsideBare(ctx, mockDb, input, m, diffs) {
			return true
		}
	}
	return integrations.AllowOutsideRecordingChangedValueWithKind(
		mockDb,
		m,
		dynamicval.VerdictUnclear,
		dynamicval.KindNone,
		false,
		isHTTPStatusOnlyWrite(input, m),
		lockPolicy,
	)
}

// hasOutsideURLDatedOrPlainNumberedMismatch reports whether any URL path
// segment or query parameter diff on an outside-of-test call carries a
// non-date text mismatch around a parsed date/time token, or pairs two bare
// 8-/10-/13-digit plain numbered IDs outside the 48h clock window.
func hasOutsideURLDatedOrPlainNumberedMismatch(
	mockDb integrations.MockMemDb,
	input *req,
	m *models.Mock,
	diffs []strictField,
) bool {
	if mockDb == nil || input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	recAt := recordedTimestampOf(m)
	liveNow := integrations.AppClockNow(mockDb, time.Now())
	for _, d := range diffs {
		p := strings.ToLower(strings.TrimSpace(d.diff.Path))
		if strings.HasPrefix(p, "path") || strings.HasPrefix(p, "url.path") {
			if input.url == nil {
				continue
			}
			recPath, ok := recordedURLPath(m.Spec.HTTPReq.URL)
			if !ok {
				continue
			}
			rSegs := strings.Split(strings.Trim(recPath, "/"), "/")
			lSegs := strings.Split(strings.Trim(input.url.Path, "/"), "/")
			if len(rSegs) != len(lSegs) {
				continue
			}
			for i := range rSegs {
				if rSegs[i] == lSegs[i] {
					continue
				}
				if hasDatedTextNonDateMismatch(rSegs[i], recAt, lSegs[i], liveNow) {
					return true
				}
				if !isClockDateOrTimePair(rSegs[i], recAt, lSegs[i], liveNow) &&
					((isOutsidePlainNumberedID(rSegs[i]) && isOutsidePlainNumberedID(lSegs[i])) ||
						(isReadOnlyHTTPInput(input) && isAllASCIIDigits(rSegs[i]) && isAllASCIIDigits(lSegs[i]))) {
					return true
				}
			}
		} else if strings.HasPrefix(p, "query.") {
			recVal := unquoteStrictDiffVal(d.diff.Expected)
			liveVal := unquoteStrictDiffVal(d.diff.Actual)
			if hasDatedTextNonDateMismatch(recVal, recAt, liveVal, liveNow) {
				return true
			}
			if !isClockDateOrTimePair(recVal, recAt, liveVal, liveNow) &&
				isOutsidePlainNumberedID(recVal) && isOutsidePlainNumberedID(liveVal) {
				return true
			}
		}
	}
	return false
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

func skipLaterPauseConcurrentHTTPWrite(mockDb integrations.MockMemDb, input *req, m *models.Mock) bool {
	return mockDb != nil && input != nil && m != nil && m.TestModeInfo.Concurrent &&
		!isReadOnlyOrLookupHTTPInput(input) && !isReadOnlyHTTPMock(m) &&
		integrations.RefuseLaterPauseConcurrentChangedWrite(mockDb, m)
}

func httpReqLiterallyEqualForVar(input *req, m *models.Mock) bool {
	if input == nil || input.url == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	r := m.Spec.HTTPReq
	if r.BodyUndecoded || !bytes.Equal(recordedBody(r), input.body) {
		return false
	}
	recPath, okPath := recordedURLPath(r.URL)
	if !okPath || normalizeExactPath(recPath) != normalizeExactPath(input.url.Path) {
		return false
	}
	return recordedQueryEqual(r.URL, r.URLParams, input.url.Query())
}

func httpLockWritePolicyForDiffs(isLockCall bool, diffs []strictField) integrations.OutsideRecordingWritePolicy {
	if !isLockCall {
		return integrations.OutsideRecordingWriteRefuse
	}
	for _, d := range diffs {
		if integrations.LockNameRefusalPolicy(true, d.diff.Path) == integrations.OutsideRecordingWriteRefuseLockName {
			return integrations.OutsideRecordingWriteRefuseLockName
		}
		p := strings.ToLower(strings.TrimSpace(d.diff.Path))
		if p == "path" || strings.HasPrefix(p, "path.") || strings.HasPrefix(p, "url.path") {
			return integrations.LockNameRefusalPolicy(true, "path.locks")
		}
	}
	return integrations.OutsideRecordingWriteRefuse
}

func allowHTTPOutsideRecordingChangedValueMarked(mockDb integrations.MockMemDb, input *req, m *models.Mock, markedNoise bool) bool {
	if !hasOutsideGuardPhaseInfo(mockDb) {
		return true
	}
	if skipLaterPauseConcurrentHTTPWrite(mockDb, input, m) {
		return false
	}
	lockField := ""
	isLockCall := httpInputIsLockRenewal(input)
	if isLockCall && input != nil && input.url != nil && m != nil && m.Spec.HTTPReq != nil {
		if recPath, ok := recordedURLPath(m.Spec.HTTPReq.URL); ok && normalizeExactPath(recPath) != normalizeExactPath(input.url.Path) {
			lockField = "path.locks"
		}
	}
	return integrations.AllowOutsideRecordingChangedValueWithKind(
		mockDb,
		m,
		dynamicval.VerdictUnclear,
		dynamicval.KindNone,
		markedNoise,
		isHTTPStatusOnlyWrite(input, m),
		integrations.LockNameRefusalPolicy(isLockCall, lockField),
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

func allDiffsMarkedOrMovedDate(diffs []strictField, marks markedFieldChecker) bool {
	if len(diffs) == 0 || marks.isEmpty() {
		return false
	}
	anyMarked := false
	for _, f := range diffs {
		exp := unquoteStrictDiffVal(f.diff.Expected)
		act := unquoteStrictDiffVal(f.diff.Actual)
		if marks.allowsDiff(f.diff.Path, exp, act) {
			anyMarked = true
			continue
		}
		if strings.HasPrefix(strings.ToLower(f.diff.Path), "header.") {
			continue
		}
		if isDateOrTimestampLikePair(exp, act) {
			continue
		}
		if !strings.Contains(f.diff.Path, "[") && allDiffsAreNonEntityEphemeral([]strictField{f}) {
			continue
		}
		return false
	}
	return anyMarked
}

func allDiffsAreNonEntityEphemeral(diffs []strictField) bool {
	return allDiffsAreNonEntityEphemeralImpl(diffs, false)
}

func allDiffsAreNonEntityEphemeralOrMovedDate(diffs []strictField) bool {
	return allDiffsAreNonEntityEphemeralImpl(diffs, true)
}

func allDiffsAreNonEntityEphemeralImpl(diffs []strictField, allowMovedDate bool) bool {
	if len(diffs) == 0 {
		return false
	}
	anyEphemeral := false
	for _, f := range diffs {
		p := strings.ToLower(f.diff.Path)
		if strings.HasPrefix(p, "header.") {
			anyEphemeral = true
			continue
		}
		if f.diff.Kind != models.DiffKindValueChanged {
			return false
		}
		if allowMovedDate {
			exp := unquoteStrictDiffVal(f.diff.Expected)
			act := unquoteStrictDiffVal(f.diff.Actual)
			if isDateOrTimestampLikePair(exp, act) {
				continue
			}
			if strings.Contains(p, "[") {
				return false
			}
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
			anyEphemeral = true
			continue
		default:
			return false
		}
	}
	return anyEphemeral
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
	diffM := m
	if len(m.Spec.ReqBodyNoise) > 0 {
		lctx := h.newHTTPLearnedMarkContext(ctx, input, live, mockDb, nil, nil)
		effNoise := h.filterLearnedNoiseMapForCandidate(m, m.Spec.ReqBodyNoise, n, lctx)
		diffM = mockWithEffectiveReqBodyNoise(m, effNoise)
	}
	diffs := strictDiff(ctx, input, live, diffM, n)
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
		if cand.hasClockMismatch {
			return true
		}
		// VerdictDifferent on a multi-recording poll body (e.g. changing short
		// poll nonce "aaaa" -> "yyyy" with non-echoed {"ack":2} response) is
		// not an entity/customer ID lookup; reject if a diff carries a URL
		// change, structured ID (UUID/ObjectId/ULID), clock timestamp jump, or
		// an entity-ID field.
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
				dynamicval.IsULID(rec) || dynamicval.IsULID(liveV) ||
				isClockDateOrTimePair(rec, baseOpts.RecordedAt, liveV, baseOpts.Now) ||
				hasDatedTextNonDateMismatch(rec, baseOpts.RecordedAt, liveV, baseOpts.Now) {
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

// isHTTPDataFreeResp reports whether m's recorded HTTP response carries no
// entity/customer data (2xx with empty body, "{}", "true", or trivial ok/status/
// success acks, and no spilled response). Shared by isHTTPDataFreeWrite and
// httpWindowMetaAccumulator so the gap-body shortcut and base matching use the
// exact same definition.
func isHTTPDataFreeResp(m *models.Mock) bool {
	if m == nil || m.HasSpilledResponse() || m.Spec.HTTPResp == nil {
		return false
	}
	if isHTTPPureReceiptResponse(m.Spec.HTTPResp) {
		return true
	}
	resp := m.Spec.HTTPResp
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false
	}
	b := strings.TrimSpace(resp.EffectiveBody())
	switch b {
	case "", "{}", "true", "ok", "OK", "pong", "PONG",
		`{"ok":true}`, `{"ok": true}`, `{"status":"ok"}`, `{"status": "ok"}`,
		`{"status":"UP"}`, `{"status": "UP"}`, `{"status":"up"}`, `{"status": "up"}`,
		`{"code":0}`, `{"code": 0}`,
		`{"partialSuccess":{}}`, `{"partialSuccess": {}}`,
		`{"success":true}`, `{"success": true}`,
		`{"accepted":true}`, `{"accepted": true}`:
		return true
	}
	if len(b) > 0 && len(b) <= 64 && b[0] == '{' {
		compact := strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(b, " ", ""), "\t", ""), "\n", "")
		switch compact {
		case "{}", `{"ok":true}`, `{"status":"ok"}`, `{"status":"UP"}`, `{"status":"up"}`,
			`{"code":0}`, `{"partialSuccess":{}}`, `{"success":true}`, `{"accepted":true}`:
			return true
		}
	}
	return false
}

// isHTTPDataFreeWrite reports whether (input, m) is a mutating HTTP write
// whose recorded answer carries no entity/customer data (empty, "{}", "true",
// or trivial {"ok":true} acks without returned ids, balances, or rows).
func isHTTPDataFreeWrite(input *req, m *models.Mock) bool {
	if isHTTPStatusOnlyWrite(input, m) {
		return true
	}
	if input == nil || m == nil {
		return false
	}
	if input.method == http.MethodGet || input.method == http.MethodHead || isReadOnlyHTTPInput(input) || isReadOnlyHTTPMock(m) {
		return false
	}
	return isHTTPDataFreeResp(m)
}

// isHTTPShapeDataFreeFromAnswers judges whether a write shape carries no
// entity/customer data directly from its recorded responses: when >=2
// recordings exist and all answers are equal apart from times, server receipts,
// and transport headers, the shape carries no data (the closed text list in
// isHTTPDataFreeWrite is only a fast-path shortcut).
func isHTTPShapeDataFreeFromAnswers(input *req, shapeCands []*models.Mock) bool {
	if input == nil || len(shapeCands) == 0 {
		return false
	}
	if input.method == http.MethodGet || input.method == http.MethodHead || isReadOnlyHTTPInput(input) {
		return false
	}
	var (
		first    *models.Mock
		ref      *models.HTTPResp
		seenName map[string]struct{}
		seenPtr  map[*models.Mock]struct{}
		distinct int
	)
	for _, m := range shapeCands {
		if m == nil {
			continue
		}
		if m.Name != "" {
			if seenName == nil {
				seenName = make(map[string]struct{}, len(shapeCands))
			}
			if _, dup := seenName[m.Name]; dup {
				continue
			}
			seenName[m.Name] = struct{}{}
		} else {
			if seenPtr == nil {
				seenPtr = make(map[*models.Mock]struct{}, len(shapeCands))
			}
			if _, dup := seenPtr[m]; dup {
				continue
			}
			seenPtr[m] = struct{}{}
		}
		distinct++
		if first == nil {
			first = m
			ref = httpRespOf(m)
			continue
		}
		if isReadOnlyHTTPMock(m) || ref == nil || ref.StatusCode < 200 || ref.StatusCode >= 300 {
			return false
		}
		resp := httpRespOf(m)
		if resp == nil || !httpOutsideResponsesEqualIgnoringReceiptHeaders(ref, resp) {
			return false
		}
	}
	if distinct == 0 {
		return false
	}
	if distinct == 1 {
		return isHTTPDataFreeWrite(input, first)
	}
	return true
}

// isHTTPShapeDataFreeInPool checks isHTTPShapeDataFreeFromAnswers over the
// subset of pool mocks sharing input's method and exact path+query.
func isHTTPShapeDataFreeInPool(input *req, pool []*models.Mock) bool {
	if input == nil || len(pool) == 0 || isReadOnlyHTTPInput(input) {
		return false
	}
	var same []*models.Mock
	for _, pm := range pool {
		if pm == nil || pm.Spec.HTTPReq == nil || string(pm.Spec.HTTPReq.Method) != input.method {
			continue
		}
		if mockMatchesExactPathAndQuery(input, pm) {
			same = append(same, pm)
		}
	}
	return isHTTPShapeDataFreeFromAnswers(input, same)
}

func isAPIKeyQueryParamName(fieldPath string) (strong bool, ambiguous bool) {
	low := strings.ToLower(strings.TrimSpace(fieldPath))
	if !strings.HasPrefix(low, "query.") {
		return false, false
	}
	param := strings.TrimPrefix(low, "query.")
	switch param {
	case "api_key", "apikey", "api-key",
		"access_key", "accesskey", "app_key", "appkey",
		"subscription-key", "subscription_key", "x-api-key",
		"access_token", "auth_token":
		return true, false
	case "key", "token", "app_id", "appid":
		return false, true
	}
	return false, false
}

func looksLikeAPIKeyCredentialValue(v string) bool {
	v = strings.TrimSpace(v)
	if len(v) < 8 {
		return false
	}
	if queryValueTypeClass(v) != "" {
		return true
	}
	hasDigit := false
	hasSep := false
	hasUpper := false
	hasLower := false
	hasOther := false
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c >= '0' && c <= '9':
			hasDigit = true
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		case c == '-' || c == '_' || c == '.' || c == ':':
			hasSep = true
		default:
			hasOther = true
		}
	}
	// Plain words (only ASCII letters, e.g. "alice", "bob", "administrator")
	// are identifiers/usernames, never API keys.
	if !hasDigit && !hasSep && !hasOther && (!hasUpper || !hasLower) {
		return false
	}
	if len(v) >= 12 && (hasDigit || hasOther || (hasSep && (hasUpper || hasLower))) {
		return true
	}
	return len(v) >= 16 && hasUpper && hasLower
}

// looksLikeBareKeyAPIKey reports whether a query parameter named bare "key"
// holds an API-key-shaped value: ordinary values (such as "alice",
// "JIRAUSER10100", or "invoices/alice.pdf") are NOT API keys; bare "key"
// counts as an API key ONLY when the value proves it:
//   - "AIza" followed by 35 characters (39 chars total), or
//   - at least 24 characters containing both ASCII letters and digits with no
//     '/', '.', or spaces.
func looksLikeBareKeyAPIKey(v string) bool {
	v = strings.TrimSpace(v)
	if len(v) == 39 && strings.HasPrefix(v, "AIza") {
		for i := 0; i < len(v); i++ {
			c := v[i]
			if c == '/' || c == '.' || c == ' ' || c == '\t' || c == '\r' || c == '\n' {
				return false
			}
		}
		return true
	}
	if len(v) < 24 {
		return false
	}
	hasLetter := false
	hasDigit := false
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c == '/' || c == '.' || c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			return false
		}
		switch {
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
			hasLetter = true
		case c >= '0' && c <= '9':
			hasDigit = true
		}
	}
	return hasLetter && hasDigit
}

func isKnownAPIKeyQueryParamValues(fieldPath, recVal, liveVal string) bool {
	strong, ambig := isAPIKeyQueryParamName(fieldPath)
	if !strong && !ambig {
		return false
	}
	recVal = strings.TrimSpace(recVal)
	liveVal = strings.TrimSpace(liveVal)
	if recVal == "" || liveVal == "" {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(fieldPath))
	if low == "query.key" {
		return looksLikeBareKeyAPIKey(recVal) && looksLikeBareKeyAPIKey(liveVal)
	}
	if c := queryValueTypeClass(recVal); c != "" && c == queryValueTypeClass(liveVal) {
		return true
	}
	if !strong {
		return false
	}
	return looksLikeAPIKeyCredentialValue(recVal) && looksLikeAPIKeyCredentialValue(liveVal)
}

func allDiffsKnownAPIKeyQueryOnly(diffs []strictField) bool {
	if len(diffs) == 0 {
		return false
	}
	sawKey := false
	for _, d := range diffs {
		p := strings.ToLower(d.diff.Path)
		if strings.HasPrefix(p, "header.") {
			continue
		}
		if d.diff.Kind != models.DiffKindValueChanged {
			return false
		}
		recVal := unquoteStrictDiffVal(d.diff.Expected)
		liveVal := unquoteStrictDiffVal(d.diff.Actual)
		if isKnownAPIKeyQueryParamValues(p, recVal, liveVal) {
			sawKey = true
			continue
		}
		if allDiffsAreNonEntityEphemeral([]strictField{d}) {
			continue
		}
		return false
	}
	return sawKey
}

func soleAPIKeyRecordedAtRoute(mockDb integrations.MockMemDb, pool []*models.Mock, input *req) bool {
	if input == nil || input.url == nil {
		return false
	}
	livePath := normalizeExactPath(input.url.Path)
	cands := pool
	if len(cands) == 0 && mockDb != nil {
		if st, err := mockDb.GetStartupMocks(); err == nil {
			cands = append(cands, st...)
		}
		if ss, err := mockDb.GetSessionScopedMocks(); err == nil {
			cands = append(cands, ss...)
		}
	}
	seenKeys := make(map[string]struct{}, 2)
	for _, m := range cands {
		if m == nil || m.Spec.HTTPReq == nil || string(m.Spec.HTTPReq.Method) != input.method {
			continue
		}
		mp, ok := recordedURLPath(m.Spec.HTTPReq.URL)
		if !ok || normalizeExactPath(mp) != livePath {
			continue
		}
		recQ := recordedCleanQuery(m.Spec.HTTPReq.URL, m.Spec.HTTPReq.URLParams)
		var sig strings.Builder
		for k, vs := range recQ {
			strong, ambig := isAPIKeyQueryParamName("query." + k)
			if strong || ambig {
				sig.WriteString(strings.ToLower(k))
				sig.WriteByte('=')
				sig.WriteString(strings.Join(vs, ","))
				sig.WriteByte(';')
			}
		}
		if sig.Len() > 0 {
			seenKeys[sig.String()] = struct{}{}
			if len(seenKeys) > 1 {
				return false
			}
		}
	}
	return len(seenKeys) <= 1
}

func emitAPIKeyQueryNotice(mockDb integrations.MockMemDb, m *models.Mock, diffs []strictField) {
	if mockDb == nil || m == nil {
		return
	}
	field := "query.key"
	for _, d := range diffs {
		strong, ambig := isAPIKeyQueryParamName(d.diff.Path)
		if strong || ambig {
			field = d.diff.Path
			break
		}
	}
	integrations.RecordUncertainAnswer(mockDb, models.UncertainAnswerNotice{
		Protocol: "http",
		Kind:     integrations.UncertainKindChangedValue,
		MockName: m.Name,
		Field:    field,
		Reason:   "single recorded API key in query",
	})
}

// countDistinctUnreadableLoginsAtRoute counts distinct recorded login requests
// at input's method+path that do not carry a readable JWT identity (opaque or
// masked login credentials). Identical repeated login recordings for the same
// client (e.g. three OAuth refreshes with the same client_id/client_secret)
// count as one distinct login; readable JWT logins for other named users are
// excluded because they are already disambiguated by JWT claims.
func countDistinctUnreadableLoginsAtRoute(pool []*models.Mock, input *req) int {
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
		if models.RequestPersonIdentity(m.Spec.HTTPReq.Header, string(recBody)) != "" {
			continue
		}
		var sig strings.Builder
		sig.Write(recBody)
		sig.WriteByte(0)
		for k, v := range m.Spec.HTTPReq.Header {
			lk := strings.ToLower(strings.TrimSpace(k))
			if models.IsLoginWallHeader(lk) || isOutsideWriteCredentialHeader(lk) {
				sig.WriteString(lk)
				sig.WriteByte('=')
				sig.WriteString(v)
				sig.WriteByte(0)
			}
		}
		seen[sig.String()] = struct{}{}
		if len(seen) > 1 {
			return len(seen)
		}
	}
	return len(seen)
}

func hasLoginTokenDiff(input *req, diffs []strictField) bool {
	loginCtx := input != nil && bodyHasLoginOrSTSContext(input.body)
	for _, f := range diffs {
		p := f.diff.Path
		if strings.HasPrefix(p, "header.") {
			hk := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(p, "header.")))
			if models.IsLoginWallHeader(hk) || isOutsideWriteCredentialHeader(hk) {
				return true
			}
			continue
		}
		if leaf, ok := outsideLoginLeafKey(p); ok {
			if isOutsideLoginTokenKey(leaf) || (loginCtx && isOutsideLoginEphemeralSessionKey(leaf)) {
				return true
			}
		}
	}
	return false
}

func firstLoginDiffField(diffs []strictField) string {
	for _, d := range diffs {
		if d.diff.Path != "" {
			return d.diff.Path
		}
	}
	return "body"
}

// httpLoginRenewalAllowed reports whether diffs between input and outside
// recording m satisfy the shared login-token renewal rule (including single-
// recorded-login gating for opaque/masked tokens and RoleSessionName-only STS
// renewals). Returns the differing field name and true when allowed; always
// returns false under MockReplay, on explicit learned clock rules, or on a
// per-test owned recording inside an open test.
func httpLoginRenewalAllowed(mockDb integrations.MockMemDb, input *req, m *models.Mock, diffs []strictField, pool []*models.Mock) (string, bool) {
	if mockDb == nil || input == nil || m == nil || len(diffs) == 0 || integrations.MockReplaySession(mockDb) {
		return "", false
	}
	// Never override explicit learned JWT clock rules in m.Spec.Clocks.
	for _, d := range diffs {
		if d.clock {
			return "", false
		}
		if len(m.Spec.Clocks) > 0 && d.diff.Path != "" {
			if _, hasClock := m.Spec.Clocks[d.diff.Path]; hasClock {
				return "", false
			}
			if _, hasClock := m.Spec.Clocks[strings.TrimPrefix(d.diff.Path, "body.")]; hasClock {
				return "", false
			}
		}
	}
	// Inside an open test, login-token renewal applies to outside/session
	// recordings, never bypassing strict per-test JWT validation on an own
	// LifetimePerTest recording.
	if !integrations.OutsideTestView(mockDb) &&
		!integrations.IsOutsideEveryTestRecording(mockDb, m) &&
		m.TestModeInfo.Lifetime == models.LifetimePerTest &&
		len(m.Spec.Clocks) > 0 {
		return "", false
	}
	now := integrations.AppClockNow(mockDb, time.Now())
	// Check whether diffs could possibly qualify as a login-only repeat BEFORE
	// scanning the route pool for distinct unreadable logins (avoids O(N^2)
	// pool walks on non-login misses).
	if !outsideWriteIsLoginOnlyRepeatWithCount(input, m, diffs, true, now) {
		return "", false
	}
	if pool != nil && (len(m.Noise) == 0 || !mockNoiseCoversLoginField(m, diffs)) {
		if !outsideWriteIsLoginOnlyRepeatWithCount(input, m, diffs, false, now) {
			if countDistinctUnreadableLoginsAtRoute(pool, input) > 1 {
				return "", false
			}
		}
	}
	return firstLoginDiffField(diffs), true
}

func mockNoiseCoversLoginField(m *models.Mock, diffs []strictField) bool {
	if m == nil || len(m.Noise) == 0 {
		return false
	}
	for _, d := range diffs {
		leaf, ok := outsideLoginLeafKey(d.diff.Path)
		if !ok || !isOutsideLoginTokenKey(leaf) {
			continue
		}
		for _, pat := range m.Noise {
			if strings.Contains(strings.ToLower(pat), leaf) {
				return true
			}
		}
	}
	return false
}

// isReadOnlyOrLookupHTTPInput reports whether input is an HTTP read or a
// POST lookup/search/query endpoint (such as POST /accounts/find) where a
// differing customer/entity UUID must still be refused in gaps between tests.
func isReadOnlyOrLookupHTTPInput(input *req) bool {
	if input == nil {
		return false
	}
	if input.method == http.MethodGet || input.method == http.MethodHead || isReadOnlyHTTPInput(input) {
		return true
	}
	if input.method != http.MethodPost || input.url == nil {
		return false
	}
	segs := pathSegments(input.url.Path)
	if len(segs) == 0 {
		return false
	}
	last := strings.ToLower(segs[len(segs)-1])
	switch last {
	case "find", "search", "lookup", "query", "fetch", "get", "list", "read", "count", "mget", "msearch":
		return true
	}
	return false
}

// isReadOnlyOrLookupHTTPMock is the mock-side counterpart of
// isReadOnlyOrLookupHTTPInput for GET/HEAD reads and POST lookup/search/find
// recordings.
func isReadOnlyOrLookupHTTPMock(m *models.Mock) bool {
	if m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	if isReadOnlyHTTPMock(m) {
		return true
	}
	if string(m.Spec.HTTPReq.Method) != http.MethodPost {
		return false
	}
	rawURL := m.Spec.HTTPReq.URL
	if parsed, err := url.Parse(rawURL); err == nil && parsed.Path != "" {
		rawURL = parsed.Path
	}
	segs := pathSegments(rawURL)
	if len(segs) == 0 {
		return false
	}
	switch strings.ToLower(segs[len(segs)-1]) {
	case "find", "search", "lookup", "query", "fetch", "get", "list", "read", "count", "mget", "msearch":
		return true
	}
	return false
}

func isHex32ID(tok string) bool {
	if len(tok) != 32 {
		return false
	}
	hasAlpha := false
	hasDigit := false
	for i := 0; i < 32; i++ {
		c := tok[i]
		switch {
		case c >= '0' && c <= '9':
			hasDigit = true
		case (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F'):
			hasAlpha = true
		default:
			return false
		}
	}
	return hasAlpha && hasDigit
}

// isUUIDShapedHex36 reports whether tok has canonical 8-4-4-4-12 ASCII hex UUID
// syntax, regardless of Shannon entropy. Fast-reject skip gates use it alongside
// isAppMintedIDToken so low-entropy synthetic UUIDs (which outsideRuleAQueryValuesOK
// and outsideReadDiffValueAllowed accept via queryValueTypeClass/urlSegmentTypeClass)
// are never prematurely fast-rejected in a between-tests gap.
func isUUIDShapedHex36(tok string) bool {
	if !isUUIDShaped36(tok) {
		return false
	}
	for i := 0; i < 36; i++ {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		c := tok[i]
		switch {
		case (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F'):
		default:
			return false
		}
	}
	return true
}

func isAppMintedIDToken(tok string) bool {
	n := len(tok)
	if n != 36 && n != 32 && n != 24 && n != 26 {
		return false
	}
	return dynamicval.IsUUID(tok) || dynamicval.IsObjectID(tok) || dynamicval.IsULID(tok) || isHex32ID(tok)
}

// bodyHasAppMintedIDToken reports in O(len(body)) whether body contains a
// UUID, ObjectId, ULID, or 32-hex token so fast-rejects skip only plain
// non-ID payloads.
func bodyHasAppMintedIDToken(body []byte) bool {
	if len(body) < 24 {
		return false
	}
	for i := 0; i < len(body); i++ {
		c := body[i]
		if c == '"' || c == '=' || c == '&' {
			start := i + 1
			end := start
			for end < len(body) && body[end] != '"' && body[end] != '&' && body[end] != ' ' && end-start <= 40 {
				end++
			}
			n := end - start
			if n == 36 || n == 32 || n == 24 || n == 26 {
				if isAppMintedIDToken(string(body[start:end])) {
					return true
				}
			}
			i = end - 1
		}
	}
	return false
}

func queryHasAppMintedIDValue(rawQuery string) bool {
	if len(rawQuery) < 24 {
		return false
	}
	for rawQuery != "" {
		part := rawQuery
		if i := strings.IndexByte(rawQuery, '&'); i >= 0 {
			part = rawQuery[:i]
			rawQuery = rawQuery[i+1:]
		} else {
			rawQuery = ""
		}
		eq := strings.IndexByte(part, '=')
		if eq < 0 {
			continue
		}
		val := part[eq+1:]
		if strings.IndexByte(val, '%') >= 0 {
			if unesc, err := url.QueryUnescape(val); err == nil {
				val = unesc
			}
		}
		if isAppMintedIDToken(val) || isUUIDShapedHex36(val) {
			return true
		}
	}
	return false
}

// requestHasAppMintedIDToken reports whether input carries a UUID, ObjectId,
// ULID, or 32-hex ID in its URL path, query string, or body.
func requestHasAppMintedIDToken(input *req) bool {
	if input == nil {
		return false
	}
	if input.url != nil {
		if pathHasAppMintedIDSegment(input.url.Path) || queryHasAppMintedIDValue(input.url.RawQuery) {
			return true
		}
	}
	return bodyHasAppMintedIDToken(input.body)
}

func requestHasOutsideLoginOrEphemeralKey(input *req) bool {
	if input == nil {
		return false
	}
	if bodyHasLoginOrSTSContext(input.body) {
		return true
	}
	hasEphemeralNeedle := func(s string) bool {
		if len(s) == 0 {
			return false
		}
		low := strings.ToLower(s)
		for _, needle := range []string{
			"nonce", "request_id", "requestid", "req_id", "reqid",
			"trace_id", "traceid", "correlation_id", "correlationid",
			"csrf", "rolesessionname", "role_session_name", "session_name",
			"token", "secret", "credential", "assertion",
		} {
			if strings.Contains(low, needle) {
				return true
			}
		}
		return false
	}
	if len(input.body) > 0 && hasEphemeralNeedle(string(input.body)) {
		return true
	}
	if input.url != nil && len(input.url.RawQuery) > 0 && hasEphemeralNeedle(input.url.RawQuery) {
		return true
	}
	if input.url != nil && input.url.RawQuery != "" {
		lowQ := strings.ToLower(input.url.RawQuery)
		for _, needle := range []string{
			"nonce", "request_id", "requestid", "req_id", "reqid",
			"trace_id", "traceid", "correlation_id", "correlationid",
			"csrf", "token", "secret", "credential",
		} {
			if strings.Contains(lowQ, needle) {
				return true
			}
		}
	}
	for k := range input.header {
		lk := strings.ToLower(k)
		if models.IsLoginWallHeader(lk) || isOutsideWriteCredentialHeader(lk) {
			return true
		}
	}
	return false
}

// plainBodyCannotMatchExact reports in O(len) with zero allocations whether
// recBody and liveBody are provably semantically unequal under exact comparison
// (with zero noise marks, clocks, or env rewrites). Returns false on any
// ambiguous case (key-order permutation, float/escape formatting, or nested
// JSON) so full strictDiff remains authoritative.
func plainBodyCannotMatchExact(recBody, liveBody []byte) bool {
	if bytes.Equal(recBody, liveBody) {
		return false
	}
	if len(recBody) == 0 || len(liveBody) == 0 {
		return true
	}
	rTrim := bytes.TrimSpace(recBody)
	lTrim := bytes.TrimSpace(liveBody)
	if bytes.Equal(rTrim, lTrim) {
		return false
	}
	if rTrim[0] == '{' && lTrim[0] == '{' {
		return plainFlatJSONObjectDiffers(rTrim, lTrim)
	}
	return false
}

// plainFlatJSONObjectDiffers returns true only when both a and b are flat JSON
// objects (no nested objects/arrays, no escapes, no floats) with the same keys
// in the same order and at least one differing plain scalar value.
func plainFlatJSONObjectDiffers(a, b []byte) bool {
	_, differs := plainFlatJSONFirstDiffKey(a, b)
	return differs
}

// plainFlatJSONFirstDiffKey compares two flat JSON objects with zero
// allocations. When both are flat JSON objects (no nested objects/arrays, no
// escapes, no floats) with the same keys in the same order and at least one
// differing plain scalar value, it returns the first differing unquoted key
// name and true. On any ambiguous structure it returns ("", false).
func plainFlatJSONFirstDiffKey(a, b []byte) (string, bool) {
	a = bytes.TrimSpace(a)
	b = bytes.TrimSpace(b)
	if len(a) < 2 || len(b) < 2 || a[0] != '{' || b[0] != '{' || a[len(a)-1] != '}' || b[len(b)-1] != '}' {
		return "", false
	}
	ia, ib := 1, 1
	skipWS := func(s []byte, i int) int {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
			i++
		}
		return i
	}
	readQuoted := func(s []byte, i int) (tok []byte, next int, ok bool) {
		if i >= len(s) || s[i] != '"' {
			return nil, i, false
		}
		start := i
		i++
		for i < len(s) {
			if s[i] == '\\' {
				return nil, i, false
			}
			if s[i] == '"' {
				return s[start : i+1], i + 1, true
			}
			i++
		}
		return nil, i, false
	}
	readPlainScalar := func(s []byte, i int) (tok []byte, next int, ok bool) {
		if i >= len(s) {
			return nil, i, false
		}
		if s[i] == '"' {
			return readQuoted(s, i)
		}
		if s[i] == '{' || s[i] == '[' {
			return nil, i, false
		}
		start := i
		for i < len(s) && s[i] != ',' && s[i] != '}' && s[i] != ' ' && s[i] != '\t' && s[i] != '\r' && s[i] != '\n' {
			if s[i] == '.' || s[i] == 'e' || s[i] == 'E' {
				return nil, i, false
			}
			i++
		}
		if i == start {
			return nil, i, false
		}
		return s[start:i], i, true
	}
	var firstDiffKey []byte
	differed := false
	for {
		ia = skipWS(a, ia)
		ib = skipWS(b, ib)
		if ia >= len(a) || ib >= len(b) {
			return "", false
		}
		if a[ia] == '}' && b[ib] == '}' {
			if !differed {
				return "", false
			}
			if len(firstDiffKey) >= 2 {
				return string(firstDiffKey[1 : len(firstDiffKey)-1]), true
			}
			return "", true
		}
		if a[ia] == '}' || b[ib] == '}' {
			return "", true
		}
		ka, na, oka := readQuoted(a, ia)
		kb, nb, okb := readQuoted(b, ib)
		if !oka || !okb || !bytes.Equal(ka, kb) {
			return "", false
		}
		ia, ib = skipWS(a, na), skipWS(b, nb)
		if ia >= len(a) || ib >= len(b) || a[ia] != ':' || b[ib] != ':' {
			return "", false
		}
		ia, ib = skipWS(a, ia+1), skipWS(b, ib+1)
		va, na, oka := readPlainScalar(a, ia)
		vb, nb, okb := readPlainScalar(b, ib)
		if !oka || !okb {
			return "", false
		}
		if !bytes.Equal(va, vb) {
			if !differed {
				firstDiffKey = ka
			}
			differed = true
		}
		ia, ib = skipWS(a, na), skipWS(b, nb)
		if ia >= len(a) || ib >= len(b) {
			return "", false
		}
		if a[ia] == ',' && b[ib] == ',' {
			ia++
			ib++
			continue
		}
		if a[ia] == '}' && b[ib] == '}' {
			if !differed {
				return "", false
			}
			if len(firstDiffKey) >= 2 {
				return string(firstDiffKey[1 : len(firstDiffKey)-1]), true
			}
			return "", true
		}
		return "", false
	}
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
	return h.outsideDiffsAllowedWithPolicyAndPool(ctx, mockDb, input, live, m, n, clockOnly, nil)
}

func (h *HTTP) outsideDiffsAllowedWithPolicyAndPool(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	live destination,
	m *models.Mock,
	n strictNoise,
	clockOnly bool,
	pool []*models.Mock,
) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	// Fast-reject O(1) when only moved clocks are allowed (or when the request
	// carries no UUID/ObjectId/ULID/32-hex token in path, query, or body), no
	// env rewrite or noise/masked/login/clock markers are present, and either
	// the path/query or a flat plain-scalar JSON body already differs. Header
	// noise maps only govern headers and can never excuse a differing path,
	// query, or body.
	fastRejectAllowed := clockOnly || !requestHasAppMintedIDToken(input)
	if fastRejectAllowed && !envrewrite.Active(ctx) &&
		!httpMockHasRequestNoise(m) && len(m.Spec.ReqBodyNoise) == 0 && len(m.Spec.Clocks) == 0 && !mockMayHaveMaskedURL(m) &&
		len(n.url) == 0 && n.body.Empty() &&
		!requestHasClockDateOrTime(input) && !requestHasOutsideLoginOrEphemeralKey(input) {
		if !mockMatchesExactPathAndQuery(input, m) {
			return false
		}
		if len(input.body) > 0 && plainBodyCannotMatchExact(recordedBody(m.Spec.HTTPReq), input.body) {
			return false
		}
	}
	diffM := m
	if len(m.Spec.ReqBodyNoise) > 0 {
		lctx := h.newHTTPLearnedMarkContext(ctx, input, live, mockDb, pool, nil)
		effNoise := h.filterLearnedNoiseMapForCandidate(m, m.Spec.ReqBodyNoise, n, lctx)
		diffM = mockWithEffectiveReqBodyNoise(m, effNoise)
	}
	diffs := strictDiff(ctx, input, live, diffM, n)
	if len(diffs) == 0 {
		return true
	}
	if allDiffsAreNonEntityEphemeralAllowedByRule5(ctx, mockDb, pool, input, m, diffs) {
		return true
	}
	if httpArrayBodyOnlyClockOrEphemeralDiff(mockDb, input, m, diffs, clockOnly) {
		return true
	}
	if !integrations.OutsideTestView(mockDb) && integrations.IsOutsideEveryTestRecording(mockDb, m) &&
		allDiffsKnownAPIKeyQueryOnly(diffs) && soleAPIKeyRecordedAtRoute(mockDb, pool, input) {
		emitAPIKeyQueryNotice(mockDb, m, diffs)
		return true
	}
	if _, okLogin := httpLoginRenewalAllowed(mockDb, input, m, diffs, pool); okLogin {
		return true
	}
	if mockMayHaveMaskedURL(m) && strictMaskedPathMatchesMockWithStore(ctx, input, live, m, false, mockDb, n) {
		return true
	}
	if isReadOnlyHTTPInput(input) && hasClockDateDiff(mockDb, m, diffs) && hasNonClockNonEphemeralReadDiff(mockDb, m, diffs) {
		return false
	}
	if !isReadOnlyHTTPInput(input) && httpWriteDiffDisallowed(ctx, mockDb, input, m, diffs, false) {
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
	evalAllowed := func(opts dynamicval.Options) bool {
		if opts.Now.IsZero() {
			opts.Now = integrations.AppClockNow(mockDb, time.Now())
		}
		if allStrictDiffsEmbeddedDatedTextSameNonDate(input, m, diffs, recAt, opts.Now) {
			return true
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

func httpArrayBodyOnlyClockOrEphemeralDiff(
	mockDb integrations.MockMemDb,
	input *req,
	m *models.Mock,
	diffs []strictField,
	clockOnly bool,
) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil || len(diffs) == 0 || len(input.body) == 0 {
		return false
	}
	if !bytes.Contains(input.body, []byte{'['}) {
		return false
	}
	hasCollapsedArrDiff := false
	for _, d := range diffs {
		p := strings.ToLower(strings.TrimSpace(d.diff.Path))
		if strings.HasPrefix(p, "header.") {
			continue
		}
		if !strings.HasPrefix(p, "body.") {
			return false
		}
		if strings.Contains(p, "[]") && d.diff.Expected == "" && d.diff.Actual == "" {
			hasCollapsedArrDiff = true
		}
	}
	if !hasCollapsedArrDiff {
		return false
	}
	recBody := strings.TrimSpace(string(recordedBody(m.Spec.HTTPReq)))
	liveBody := strings.TrimSpace(string(input.body))
	if recBody == "" || liveBody == "" {
		return false
	}
	recSum, okR := summarizeHTTPArrayBodyCached(recBody)
	liveSum, okL := summarizeHTTPArrayBodyCached(liveBody)
	if !okR || !okL || recSum.nonDynHash != liveSum.nonDynHash ||
		len(recSum.uuids) != len(liveSum.uuids) || len(recSum.dates) != len(liveSum.dates) {
		return false
	}
	if clockOnly && len(liveSum.dates) == 0 {
		return false
	}
	bareWrite := !clockOnly && !isReadOnlyHTTPInput(input) &&
		(isOutsideCallInGap(mockDb) || integrations.OutsideTestView(mockDb)) &&
		isHTTPDataFreeWrite(input, m)
	recAt := recordedTimestampOf(m)
	liveNow := integrations.AppClockNow(mockDb, time.Now())
	var bareOpts dynamicval.Options
	bareOptsReady := false
	for k, lv := range liveSum.uuids {
		rv, ok := recSum.uuids[k]
		if !ok {
			return false
		}
		if rv == lv {
			continue
		}
		if !bareWrite {
			return false
		}
		if !bareOptsReady {
			bareOpts = integrations.DynamicValOptions(mockDb, recAt)
			if bareOpts.Now.IsZero() {
				bareOpts.Now = liveNow
			}
			bareOptsReady = true
		}
		fieldOpts := bareOpts
		fieldName := httpWriteAdmitFieldName(input, "body."+k)
		fieldOpts.FieldName = fieldName
		if isOutsideCallInGap(mockDb) && !httpIsLockRenewalWrite(input, m) && isUUID36(rv) && isUUID36(lv) {
			fieldOpts.IsKnownRecordedValue = nil
		}
		if !dynamicval.AdmitBareReceiptWriteDiffWithOptions(fieldName, rv, lv, fieldOpts) {
			return false
		}
	}
	if clockOnly && !isReadOnlyOrLookupHTTPInput(input) {
		return false
	}
	anyDateDiff := false
	for k, lv := range liveSum.dates {
		rv, ok := recSum.dates[k]
		if !ok {
			return false
		}
		if rv == lv {
			continue
		}
		anyDateDiff = true
		if !liveNow.IsZero() && !recAt.IsZero() && !sameClockDistanceAcrossZonesHTTP(rv, recAt, lv, liveNow) {
			return false
		}
	}
	if clockOnly {
		return anyDateDiff
	}
	return true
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
func (h *HTTP) allowOutsideChangedValueForMockWithPoolAndDataFree(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	live destination,
	m *models.Mock,
	n strictNoise,
	servedTracker *servedInReplayTracker,
	enforceSingleValueRule bool,
	pool []*models.Mock,
	shapeDataFree bool,
	readMemo *outsideReadPoolMemo,
) bool {
	if !hasOutsideGuardPhaseInfo(mockDb) {
		return true
	}
	dataFree := isHTTPDataFreeWrite(input, m) || shapeDataFree
	inGap := isOutsideCallInGap(mockDb)
	if isReadOnlyHTTPInput(input) || isReadOnlyHTTPMock(m) {
		if inGap {
			return h.outsideDiffsAllowedForReadInGapWithMemo(ctx, mockDb, input, live, m, n, pool, readMemo)
		}
		if diffs := strictDiff(ctx, input, live, m, n); hasClockDateDiff(mockDb, m, diffs) && hasNonClockNonEphemeralReadDiff(mockDb, m, diffs) {
			return false
		}
		if h.outsideDiffsAllowedForReadInGapWithMemo(ctx, mockDb, input, live, m, n, pool, readMemo) {
			return true
		}
		return h.allowOutsideChangedValueForMockPrechecked(
			ctx, mockDb, input, live, m, n, servedTracker, h.oneLoginCITrackerFor(mockDb),
			inGap, enforceSingleValueRule, false, false, readMemo,
		)
	}
	if diffs := strictDiff(ctx, input, live, m, n); httpWriteDiffDisallowed(ctx, mockDb, input, m, diffs, shapeDataFree) {
		return false
	}
	if inGap && !dataFree {
		clockOnly := integrations.IsRecordingUsed(mockDb, m) ||
			(servedTracker != nil && (servedTracker.wasServedInReplay(m.Name) || servedTracker.wasServedOwnExact(m.Name)))
		return h.outsideDiffsAllowedWithPolicyAndPool(ctx, mockDb, input, live, m, n, clockOnly, pool)
	}
	return h.allowOutsideChangedValueForMockPrechecked(
		ctx, mockDb, input, live, m, n, servedTracker, h.oneLoginCITrackerFor(mockDb),
		inGap, enforceSingleValueRule, false, false, readMemo,
	)
}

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
		isOutsideCallInGap(mockDb), enforceSingleValueRule, false, false, nil,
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
	readMemo *outsideReadPoolMemo,
) bool {
	if !hasOutsideGuardPhaseInfo(mockDb) {
		return true
	}
	dataFree := isHTTPDataFreeWrite(input, m)
	if isReadOnlyHTTPInput(input) || isReadOnlyHTTPMock(m) {
		if h.outsideDiffsAllowedForReadInGapWithMemo(ctx, mockDb, input, live, m, n, nil, readMemo) {
			return true
		}
	}
	// In the gap between tests, already-used data-bearing writes allow moved
	// clock timestamps and marked noise only; unused mutating writes are
	// decided by DecideOutsideChangedCall.
	if inGap && !dataFree {
		clockOnly := integrations.IsRecordingUsed(mockDb, m) ||
			(servedTracker != nil && (servedTracker.wasServedInReplay(m.Name) || servedTracker.wasServedOwnExact(m.Name)))
		return h.outsideDiffsAllowedWithPolicy(ctx, mockDb, input, live, m, n, clockOnly)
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
	if soleOutsideCandidateForSingleValue(mockDb, m, enforceSingleValueRule) &&
		integrations.IsOutsideEveryTestRecording(mockDb, m) &&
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

// soleOutsideCandidateForSingleValue checks whether candidate m recorded before
// startupCutoff (when a startup cutoff is known) so a future between-tests
// recording is never borrowed by a never-recorded start-up call before the
// first test.
func soleOutsideCandidateForSingleValue(mockDb integrations.MockMemDb, m *models.Mock, enforceSingleValueRule bool) bool {
	if !enforceSingleValueRule || m == nil {
		return true
	}
	if cutoff := integrations.StartupCutoffOf(mockDb); !cutoff.IsZero() && cutoff.After(models.BaseTime) {
		if ts := recordedTimestampOf(m); !ts.IsZero() && ts.After(cutoff) {
			return false
		}
	}
	return true
}

// segmentHasEmbeddedAppMintedID reports whether seg is or embeds a structured
// app-minted identifier (UUID, ObjectId, ULID, or 32-hex ID). Plain numeric
// entity IDs (e.g. /own/2000000) return false.
func segmentHasEmbeddedAppMintedID(seg string) bool {
	if isAppMintedIDToken(seg) {
		return true
	}
	n := len(seg)
	if n < 24 {
		return false
	}
	for i := 0; i < n; i++ {
		if i > 0 && isASCIIAlnum(rune(seg[i-1])) {
			continue
		}
		if i+36 <= n && (i+36 == n || !isASCIIAlnum(rune(seg[i+36]))) && dynamicval.IsUUID(seg[i:i+36]) {
			return true
		}
		for _, l := range []int{32, 26, 24} {
			if i+l <= n && (i+l == n || !isASCIIAlnum(rune(seg[i+l]))) && isAppMintedIDToken(seg[i:i+l]) {
				return true
			}
		}
	}
	return false
}

// normalizeEmbeddedAppMintedIDSegment replaces any embedded UUID, ObjectId,
// ULID, or 32-hex ID inside a compound path segment (e.g. "idx_<uuid>") with
// "\x00id" while keeping the surrounding prefix/suffix intact. Returns "" when
// seg carries no embedded app-made ID (standalone ID segments are handled by
// urlSegmentTypeClass).
func normalizeEmbeddedAppMintedIDSegment(seg string) string {
	n := len(seg)
	if n <= 36 && isAppMintedIDToken(seg) {
		return ""
	}
	if n < 25 {
		return ""
	}
	var b strings.Builder
	last := 0
	for i := 0; i < n; {
		if i > 0 && isASCIIAlnum(rune(seg[i-1])) {
			i++
			continue
		}
		matchedLen := 0
		if i+36 <= n && (i+36 == n || !isASCIIAlnum(rune(seg[i+36]))) && dynamicval.IsUUID(seg[i:i+36]) {
			matchedLen = 36
		} else {
			for _, l := range []int{32, 26, 24} {
				if i+l <= n && (i+l == n || !isASCIIAlnum(rune(seg[i+l]))) && isAppMintedIDToken(seg[i:i+l]) {
					matchedLen = l
					break
				}
			}
		}
		if matchedLen > 0 {
			b.WriteString(seg[last:i])
			b.WriteString("\x00id")
			i += matchedLen
			last = i
			continue
		}
		i++
	}
	if last == 0 {
		return ""
	}
	b.WriteString(seg[last:])
	return b.String()
}

// extractCompositeDynamicParts scans a compound path segment once left-to-right,
// replacing each delimiter-bounded embedded app-minted ID (UUID/ObjectId/ULID/
// 32-hex), calendar date/month (matchDatedTokenAt), or 10/13-digit epoch
// timestamp with a typed placeholder ("\x00id", "\x00cal", "\x00ym", "\x00ts")
// and returning the normalized template alongside the extracted raw tokens.
// Returns ("", nil) for standalone app-minted IDs, standalone numbers, or plain
// segments with no embedded dynamic token.
func extractCompositeDynamicParts(seg string) (string, []string) {
	n := len(seg)
	if n < 6 {
		return "", nil
	}
	if n <= 36 && isAppMintedIDToken(seg) {
		return "", nil
	}
	var b strings.Builder
	var parts []string
	last := 0
	for i := 0; i < n; {
		if i > 0 && isASCIIAlnum(rune(seg[i-1])) {
			i++
			continue
		}
		matchedLen := 0
		placeholder := ""
		if i+36 <= n && (i+36 == n || !isASCIIAlnum(rune(seg[i+36]))) && dynamicval.IsUUID(seg[i:i+36]) {
			matchedLen = 36
			placeholder = "\x00id"
		} else {
			for _, l := range []int{32, 26, 24} {
				if i+l <= n && (i+l == n || !isASCIIAlnum(rune(seg[i+l]))) && isAppMintedIDToken(seg[i:i+l]) {
					matchedLen = l
					placeholder = "\x00id"
					break
				}
			}
		}
		if matchedLen == 0 {
			if dn, ph, ok := matchDatedTokenAt(seg, i); ok {
				matchedLen = dn
				placeholder = ph
			}
		}
		if matchedLen == 0 {
			for _, l := range []int{13, 10} {
				if l < n && i+l <= n && (i+l == n || !isASCIIAlnum(rune(seg[i+l]))) && seg[i] >= '1' && seg[i] <= '9' {
					allDig := true
					for j := 0; j < l; j++ {
						if seg[i+j] < '0' || seg[i+j] > '9' {
							allDig = false
							break
						}
					}
					if allDig {
						matchedLen = l
						placeholder = "\x00ts"
						break
					}
				}
			}
		}
		if matchedLen > 0 {
			if last == 0 {
				b.Grow(n)
			}
			b.WriteString(seg[last:i])
			b.WriteString(placeholder)
			parts = append(parts, seg[i:i+matchedLen])
			i += matchedLen
			last = i
			continue
		}
		i++
	}
	if len(parts) == 0 {
		return "", nil
	}
	b.WriteString(seg[last:])
	return b.String(), parts
}

// normalizeCompositeDynamicSegment folds embedded app-minted IDs, calendar
// dates/months, and embedded 10/13-digit epoch timestamps within a single
// path segment while preserving fixed literal words and delimiters (so
// "quota:<uuid>:2026-12-24" becomes "quota:\x00id:\x00cal" and
// "1735214400123-<uuid>.jpg" becomes "\x00ts-\x00id.jpg"). Returns "" when no
// embedded dynamic token is present.
func normalizeCompositeDynamicSegment(seg string) string {
	tmpl, _ := extractCompositeDynamicParts(seg)
	return tmpl
}

// compositeLeadingLabelWords extracts delimiter-bounded pure-ASCII-letter words
// (length >= 2) appearing BEFORE the first dynamic placeholder ("\x00id",
// "\x00cal", "\x00ym", "\x00ts") in a normalized composite segment. Trailing
// file extensions (e.g. ".txt" vs ".png" in "<uuid>.txt") sit after the
// placeholder and are intentionally excluded so dynamicval handles extension
// changes normally.
func compositeLeadingLabelWords(norm string) []string {
	cut := strings.IndexByte(norm, 0)
	if cut <= 0 {
		return nil
	}
	prefix := norm[:cut]
	var words []string
	n := len(prefix)
	for i := 0; i < n; {
		if !isASCIIAlnum(rune(prefix[i])) {
			i++
			continue
		}
		start := i
		allAlpha := true
		for i < n && isASCIIAlnum(rune(prefix[i])) {
			if !isASCIIAlpha(rune(prefix[i])) {
				allAlpha = false
			}
			i++
		}
		if allAlpha && i-start >= 2 {
			words = append(words, strings.ToLower(prefix[start:i]))
		}
	}
	return words
}

// compositeFixedWordMismatch reports whether recSeg and liveSeg involve an
// embedded app-minted ID inside a named segment whose leading fixed alphabetic
// resource-name prefixes both exist and differ (for example "idx_<uuid>" vs
// "other_<uuid>", or "audit_2026-12-26" vs "other_<uuid>"). Segments without
// leading prefixes (such as "<uuid>.txt" vs "<uuid>.png" or "<ms>-<uuid>.jpg")
// and segments with matching prefixes (such as "quota:<uuid>:2026-12-24" vs
// "quota:<uuid>:2026-12-25") return false so dynamicval judges them normally.
func compositeFixedWordMismatch(recSeg, liveSeg string) bool {
	recEmb := normalizeEmbeddedAppMintedIDSegment(recSeg)
	liveEmb := normalizeEmbeddedAppMintedIDSegment(liveSeg)
	if recEmb == "" && liveEmb == "" {
		return false
	}
	recNorm := normalizeCompositeDynamicSegment(recSeg)
	if recNorm == "" {
		recNorm = recSeg
	}
	liveNorm := normalizeCompositeDynamicSegment(liveSeg)
	if liveNorm == "" {
		liveNorm = liveSeg
	}
	if recNorm == liveNorm {
		return false
	}
	rw := compositeLeadingLabelWords(recNorm)
	lw := compositeLeadingLabelWords(liveNorm)
	if len(rw) == 0 || len(lw) == 0 {
		return false
	}
	if len(rw) != len(lw) {
		return true
	}
	for i := range rw {
		if rw[i] != lw[i] {
			return true
		}
	}
	return false
}

// pathHasAppMintedIDSegment reports whether any segment of path is or embeds
// a structured app-minted identifier (UUID, ObjectId, ULID, or 32-hex ID).
// Plain numeric entity IDs (e.g. /own/2000000) return false.
func pathHasAppMintedIDSegment(p string) bool {
	for _, seg := range pathSegments(p) {
		if segmentHasEmbeddedAppMintedID(seg) || isUUIDShapedHex36(seg) {
			return true
		}
	}
	return false
}

// distinctRecordedPathsAtMostOne reports in O(2) whether cands holds at most
// one distinct normalized request path. A route with >=2 distinct recorded
// paths (such as /own/2000000 and /own/2000001) is a multi-entity route, never
// a single-recorded start-up value.
func distinctRecordedPathsAtMostOne(cands []*models.Mock) bool {
	first := ""
	hasFirst := false
	for _, m := range cands {
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		p, ok := recordedURLPath(m.Spec.HTTPReq.URL)
		if !ok {
			return true
		}
		np := normalizeExactPath(p)
		if !hasFirst {
			first = np
			hasFirst = true
			continue
		}
		if np != first {
			return false
		}
	}
	return true
}

// outsideReadCannotMatchDifferentPath reports whether an outside-of-test read
// call whose exact path had zero recorded matches can provably never match any
// different-path recording in a multi-recording coarse bucket (no clock
// timestamps, no UUID/ObjectId/ULID segment, no env rewrite, no URL noise, and
// no URL redaction). Used to skip O(N) resident scans and >4,096 off-heap disk
// cohort streams on never-recorded calls in O(1) with 0 disk decodes.
func outsideReadCannotMatchDifferentPath(ctx context.Context, mockDb integrations.MockMemDb, input *req, urlNoise []string) bool {
	if input == nil || input.url == nil || !hasOutsideGuardPhaseInfo(mockDb) || httpCompareBypassFastPaths.Load() {
		return false
	}
	if input.method != http.MethodGet && input.method != http.MethodHead && !isReadOnlyHTTPInput(input) {
		return false
	}
	if envrewrite.Active(ctx) || len(urlNoise) > 0 || httpSetMayHaveRedactedURL(mockDb) {
		return false
	}
	if requestHasClockDateOrTime(input) || requestHasOutsideLoginOrEphemeralKey(input) || queryHasAppMintedIDValue(input.url.RawQuery) {
		return false
	}
	if pathHasAppMintedIDSegment(input.url.Path) {
		cm := httpCohortMetaOf(mockDb, httpWindowCoarseKey(input.method, input.url.Path))
		if cm == nil {
			return false
		}
		// In gaps between tests, outside reads still allow app-minted path
		// segments (UUID/ObjectId/ULID/32-hex/long token), clocks,
		// noise-marked/redacted URLs, or login/receipt markers.
		if isOutsideCallInGap(mockDb) {
			return (cm.flags & (httpCohortHasAppMintedPath | httpCohortHasClock | httpCohortHasNoiseOrRedacted | httpCohortHasDataFreeOrLogin)) == 0
		}
		// Before the first test, if the coarse cohort holds >=2 distinct
		// paths and zero recordings carry app-minted ID segments, clocks,
		// noise/redacted URLs, or login/receipt markers (e.g. plain numeric
		// IDs /items/100001..130000), a live UUID/ULID/ObjectId cannot match
		// any different-path recording in that cohort.
		if cm.distinctExactPaths >= 2 &&
			(cm.flags&(httpCohortHasAppMintedPath|httpCohortHasClock|httpCohortHasNoiseOrRedacted|httpCohortHasDataFreeOrLogin)) == 0 {
			return true
		}
		return false
	}
	for _, seg := range pathSegments(input.url.Path) {
		if c := urlSegmentTypeClass(seg); c == "uuid" || c == "token" || c == "hex" || (c == "digits" && len(seg) >= 10) {
			return false
		}
	}
	return true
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

const appStartHTTPExactIneligibleKey = "\x00http1-ineligible"

func writeCanonicalAppStartHTTPQuery(hasher hash.Hash, rawQuery map[string][]string) {
	if len(rawQuery) == 0 {
		return
	}
	qKeys := make([]string, 0, len(rawQuery))
	for k := range rawQuery {
		if strings.HasPrefix(strings.ToLower(k), "keploy") {
			continue
		}
		qKeys = append(qKeys, k)
	}
	sort.Strings(qKeys)
	for _, k := range qKeys {
		vals := splitSortedQueryVals(rawQuery[k], true)
		_, _ = hasher.Write([]byte(k))
		_, _ = hasher.Write([]byte{'='})
		for i, v := range vals {
			if i > 0 {
				_, _ = hasher.Write([]byte{','})
			}
			_, _ = hasher.Write([]byte(v))
		}
		_, _ = hasher.Write([]byte{0})
	}
}

func appStartHTTPExactIndexKeyParts(method, normalizedPath string, query map[string][]string, body []byte) string {
	hasher := sha256.New()
	_, _ = hasher.Write([]byte(method))
	_, _ = hasher.Write([]byte{0})
	_, _ = hasher.Write([]byte(normalizedPath))
	_, _ = hasher.Write([]byte{0})
	writeCanonicalAppStartHTTPQuery(hasher, query)
	_, _ = hasher.Write([]byte{1})
	_, _ = hasher.Write(body)
	return "http1:" + hex.EncodeToString(hasher.Sum(nil))
}

func appStartHTTPExactLiveIndexKey(input *req, livePath string, liveQuery url.Values) string {
	if input == nil || input.url == nil {
		return ""
	}
	return appStartHTTPExactIndexKeyParts(input.method, livePath, liveQuery, input.body)
}

// appStartHTTPExactCandidateKey extracts the canonical exact-match index key
// for FindExactAppStartDiskMock in the same key space as
// appStartHTTPExactLiveIndexKey. Ineligible recordings map to a sentinel key
// that never matches a live key and stays out of the unindexed tail.
func appStartHTTPExactCandidateKey(cand *models.Mock) (string, bool) {
	if cand == nil || cand.Kind != models.HTTP || cand.Spec.HTTPReq == nil || !hasHTTPResponseOrSpilled(cand) {
		return appStartHTTPExactIneligibleKey, true
	}
	if models.IsMessageDelivery(cand) || hasVariables(cand) || isOpenAtStop(cand) || isExpectContinueRefused(cand) {
		return appStartHTTPExactIneligibleKey, true
	}
	rmPath, okP := recordedURLPath(cand.Spec.HTTPReq.URL)
	if !okP {
		return appStartHTTPExactIneligibleKey, true
	}
	var recQ map[string][]string
	if len(cand.Spec.HTTPReq.URLParams) > 0 {
		recQ = make(map[string][]string, len(cand.Spec.HTTPReq.URLParams))
		for k, v := range cand.Spec.HTTPReq.URLParams {
			if strings.HasPrefix(strings.ToLower(k), "keploy") {
				continue
			}
			recQ[k] = []string{v}
		}
	} else if u, err := url.Parse(cand.Spec.HTTPReq.URL); err == nil && len(u.Query()) > 0 {
		recQ = u.Query()
	}
	return appStartHTTPExactIndexKeyParts(
		string(cand.Spec.HTTPReq.Method),
		normalizeExactPath(rmPath),
		recQ,
		recordedBody(cand.Spec.HTTPReq),
	), true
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
	indexKey := appStartHTTPExactLiveIndexKey(input, livePath, liveQuery)

	hit, err := integrations.FindExactAppStartDiskMock(mockDb, integrations.AppStartDiskLookup{
		Kind:               models.HTTP,
		Keys:               reqKeys,
		RequestKey:         reqKey,
		IndexKey:           indexKey,
		IndexScope:         "http1",
		CandidateKey:       appStartHTTPExactCandidateKey,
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
		st.recordServedOwnExact(hit.Name)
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

// httpArrayBodyNonClockDiffsAdmitted checks whether a mutating JSON array
// write differs from m only on dates and bare-receipt-admitted UUIDs (same
// non-dynamic skeleton), without skipping unverified list UUID changes.
func httpArrayBodyNonClockDiffsAdmitted(input *req, m *models.Mock, fieldOpts dynamicval.Options) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil || len(input.body) == 0 {
		return false
	}
	recSum, okRec := summarizeHTTPArrayBodyCached(strings.TrimSpace(string(recordedBody(m.Spec.HTTPReq))))
	liveSum, okLive := summarizeHTTPArrayBodyCached(strings.TrimSpace(string(input.body)))
	if !okRec || !okLive || recSum.stableUnorderedHash != liveSum.stableUnorderedHash {
		return false
	}
	for k, lv := range liveSum.uuids {
		rv := recSum.uuids[k]
		if rv == lv {
			continue
		}
		if !dynamicval.AdmitBareReceiptWriteDiffWithOptions(k, rv, lv, fieldOpts) {
			return false
		}
	}
	for k, lv := range liveSum.listUUIDs {
		rv := recSum.listUUIDs[k]
		if rv == lv {
			continue
		}
		if !dynamicval.AdmitBareReceiptWriteDiffWithOptions(k, rv, lv, fieldOpts) {
			return false
		}
	}
	return true
}

// httpCandHasNonEphemeralUUIDDiff reports whether any differing field in cand
// carries a UUID-shaped value on a non-ephemeral field (so wordTemplateOK does
// not bypass outside-recording lookup guards when an entity/list UUID differs).
func httpCandHasNonEphemeralUUIDDiff(cand dynamicMatchCandidate) bool {
	n := len(cand.fields)
	if len(cand.recVals) < n {
		n = len(cand.recVals)
	}
	for i := 0; i < n; i++ {
		fp := strings.TrimSpace(cand.fields[i])
		trimmedPath := strings.TrimPrefix(fp, "body.")
		if httpArrayFieldIsUnsafe(trimmedPath) || isHTTPBucketUnsafeFieldName(trimmedPath) {
			continue
		}
		rv := strings.TrimSpace(cand.recVals[i])
		if isUUID36(rv) || dynamicval.IsUUID(rv) || dynamicval.IsUUIDNoDash(rv) {
			return true
		}
		if i < len(cand.liveVals) {
			lv := strings.TrimSpace(cand.liveVals[i])
			if isUUID36(lv) || dynamicval.IsUUID(lv) || dynamicval.IsUUIDNoDash(lv) {
				return true
			}
		}
	}
	return false
}
