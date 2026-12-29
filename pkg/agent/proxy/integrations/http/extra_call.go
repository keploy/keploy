package http

import (
	"bytes"
	"context"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/variables"
)

// extraCall tells, for a request no mock answered under exact serving (the
// proven switch), whether it is one call more than the open test recorded:
// identical, as the matcher judges it, to a call the test's own mocks already
// answered. It returns how many times that call was recorded for the test,
// 0 when the request is not such a call or exact serving is off, and the
// earliest request time of those recordings (notOwnedRecordingBefore's
// before): zero when none has one, so keploy cannot place them. It returns
// -1 when the call's view moved (integrations.ConsumedInCallView): its miss
// and the test's answered list may be of two views, so it is told neither
// one call more than recorded nor not one, which would pair it or name a
// recording made elsewhere for it; it misses plainly.
//
// The test's answered mocks are matched as the live pool would be, on a view
// that holds only them and that no match can consume, so one definition of
// "the same call" serves both the answer and this verdict.
func (h *HTTP) extraCall(ctx context.Context, input *req, mockDb integrations.MockMemDb, headerNoise, bodyNoise map[string][]string, urlNoise []string, autoURLDynamic, schemaNoiseDetection, schemaNoiseStrict, mockCorrelation bool) (int, time.Time) {
	n, first, _ := h.extraCallOf(ctx, input, mockDb, headerNoise, bodyNoise, urlNoise, autoURLDynamic, schemaNoiseDetection, schemaNoiseStrict, mockCorrelation)
	return n, first
}

// extraCallOf is extraCall, and the test's answered mocks the request
// matches each on its own (matched): the recordings of the call it is one
// more of, which a repeated read is answered again from
// (integrations.AnswerRepeatRead). matched may be empty where n is not 0:
// the request matches the answered mocks together and none alone. It is
// empty where n is -1 (the call's view moved): no recording of a list that
// may be of another view answers the call again.
func (h *HTTP) extraCallOf(ctx context.Context, input *req, mockDb integrations.MockMemDb, headerNoise, bodyNoise map[string][]string, urlNoise []string, autoURLDynamic, schemaNoiseDetection, schemaNoiseStrict, mockCorrelation bool) (int, time.Time, []*models.Mock) {
	consumed, oneView := integrations.ConsumedInCallView(mockDb)
	if !oneView {
		return -1, time.Time{}, nil
	}
	answered := FilterHTTPMocks(consumed)
	if len(answered) == 0 {
		return 0, time.Time{}, nil
	}
	if exactMatchingForCtx(ctx, mockDb) {
		if bindingStore, testStamp, _ := dynamicValBindingsFor(mockDb); bindingStore != nil && testStamp != 0 {
			filtered := make([]*models.Mock, 0, len(answered))
			for _, a := range answered {
				if a != nil && bindingStore.wasLookalikeClaim(testStamp, a.Name) {
					continue
				}
				filtered = append(filtered, a)
			}
			if len(filtered) == 0 {
				return 0, time.Time{}, nil
			}
			answered = filtered
		}
	}
	if livePairs := integrations.HeaderPreferencePairsFor(mockDb); livePairs != nil && exactMatchingForCtx(ctx, mockDb) {
		n := h.newStrictNoiseFor(ctx, input, headerNoise, bodyNoise, urlNoise).withSources(mockDb)
		liveDest := liveDestination(ctx, input)
		filtered := make([]*models.Mock, 0, len(answered))
		for _, a := range answered {
			if isLoginHeaderTakenByOther(input, liveDest, a, livePairs, n) {
				continue
			}
			filtered = append(filtered, a)
		}
		if len(filtered) > 0 {
			answered = filtered
		} else {
			return 0, time.Time{}, nil
		}
	}
	dry := h.answeredMatch(ctx, input, mockDb, headerNoise, bodyNoise, urlNoise, autoURLDynamic, schemaNoiseDetection, schemaNoiseStrict, mockCorrelation)
	if !dry(answered) {
		return 0, time.Time{}, nil
	}
	// How often the test recorded the call: each answered mock the call
	// matches on its own (recordings of one call may differ where its
	// variables sit), and the earliest of them.
	var matched []*models.Mock
	var first time.Time
	for _, a := range answered {
		if !dry([]*models.Mock{a}) {
			continue
		}
		matched = append(matched, a)
		if at := a.Spec.ReqTimestampMock; !at.IsZero() && (first.IsZero() || at.Before(first)) {
			first = at
		}
	}
	return max(len(matched), 1), first, matched
}

// skippedReadsOf names, for a request one more than the open test recorded
// (extraCall), the reads of tests the replay's gate skips that answered the
// same call in the test's window (integrations.ExactSkippedReadsReader), in
// the order they did: each matched on its own, as the matcher judges it
// (answeredMatch). The test made those calls too, which its recordings do
// not count, so its extra-call line counts them (MockMismatchReport.
// SkippedReads). None when the store keeps none, as with no gate skip, and
// none when the call's view moved (integrations.SkippedReadsInCallView): the
// list may then be another test's.
func (h *HTTP) skippedReadsOf(ctx context.Context, input *req, mockDb integrations.MockMemDb, headerNoise, bodyNoise map[string][]string, urlNoise []string, autoURLDynamic, schemaNoiseDetection, schemaNoiseStrict, mockCorrelation bool) []string {
	reads := FilterHTTPMocks(integrations.SkippedReadsInCallView(mockDb))
	if len(reads) == 0 {
		return nil
	}
	if livePairs := integrations.HeaderPreferencePairsFor(mockDb); livePairs != nil && exactMatchingForCtx(ctx, mockDb) {
		n := h.newStrictNoiseFor(ctx, input, headerNoise, bodyNoise, urlNoise).withSources(mockDb)
		liveDest := liveDestination(ctx, input)
		filtered := make([]*models.Mock, 0, len(reads))
		for _, a := range reads {
			if isLoginHeaderTakenByOther(input, liveDest, a, livePairs, n) {
				continue
			}
			filtered = append(filtered, a)
		}
		if len(filtered) > 0 {
			reads = filtered
		} else {
			return nil
		}
	}
	dry := h.answeredMatch(ctx, input, mockDb, headerNoise, bodyNoise, urlNoise, autoURLDynamic, schemaNoiseDetection, schemaNoiseStrict, mockCorrelation)
	var names []string
	for _, a := range reads {
		if dry([]*models.Mock{a}) {
			names = append(names, a.Name)
		}
	}
	return names
}

// ownCall reports whether the request is one of the open test's own calls
// (integrations.OwnRepeatRead): whether it matches one of the test's own HTTP
// recordings, answered or not, as the matcher judges it (answeredMatch). It
// reads only the recordings the strict pass's index of the test's own files
// for the request (strictOwned.at: those of its method and masked path, those
// of its method that learned a place of their URL, and those that declare
// variables), the only ones the variable and strict passes, which decide
// every call under the proven switch, may answer it with: never every
// recording the test owns. db is the call's held store, base the store it is
// held from, whose index the strict pass keeps too.
func (h *HTTP) ownCall(ctx context.Context, input *req, db, base integrations.MockMemDb, headerNoise, bodyNoise map[string][]string, urlNoise []string, autoURLDynamic, schemaNoiseStrict bool) bool {
	sr, ok := db.(integrations.SharedReads)
	if !ok {
		return false
	}
	n := h.newStrictNoiseFor(ctx, input, headerNoise, bodyNoise, urlNoise).withSources(db)
	ix, _, owned, ok := h.strictIx.owned.of(ctx, base, sr, urlNoiseKey(n.url), func(owned []*models.Mock) *strictOwned { return buildStrictOwned(owned, n) })
	if !ok {
		return false
	}
	at := ix.at(newStrictSieve(input, n))
	if len(at) == 0 {
		return false
	}
	mocks := make([]*models.Mock, 0, len(at))
	for _, p := range at {
		mocks = append(mocks, owned[p])
	}
	if len(mocks) == 0 {
		return false
	}
	if !h.answeredMatch(ctx, input, db, headerNoise, bodyNoise, urlNoise, autoURLDynamic, false, schemaNoiseStrict, true)(mocks) {
		return false
	}
	// Do not hide a strictly more specific (literal) background/session
	// recording when the open test's own recordings only match via URL
	// redaction (covering both plain strict fits and Spec.Variables mocks).
	if httpSetMayHaveRedactedURL(db) {
		anyOwnNoise := false
		for _, m := range mocks {
			if m != nil && len(m.Noise) > 0 {
				anyOwnNoise = true
				break
			}
		}
		if !anyOwnNoise {
			return true
		}
		live := liveDestination(ctx, input)
		minPoolSlots := func(pool []*models.Mock) int {
			minSlots := -1
			withVars, plain := splitVariableMocks(pool)
			if len(plain) > 0 {
				if fits, err := strictFits(ctx, input, live, plain, n, h.verifying()); err == nil && len(fits) > 0 {
					_, s := preferFewerRedactedURLFits(input, fits, n.url)
					if minSlots < 0 || s < minSlots {
						minSlots = s
					}
				}
			}
			if len(withVars) > 0 && minSlots != 0 {
				if vHits, _, vErr := h.variablePass(ctx, input, withVars, readVarScope(db), headerNoise, bodyNoise, urlNoise); vErr == nil && len(vHits) > 0 {
					for _, vh := range vHits {
						s := httpURLRedactedSlots(input, vh.mock, n.url)
						if minSlots < 0 || s < minSlots {
							minSlots = s
						}
					}
				}
			}
			return minSlots
		}
		if ownMinSlots := minPoolSlots(filterHTTPPrimary(mocks)); ownMinSlots > 0 {
			//nolint:staticcheck // SA1019: union of startup + session is the intended reusable background pool.
			if session, sErr := db.GetSessionMocks(); sErr == nil && len(session) > 0 {
				bgPool := filterHTTPPrimary(integrations.WithoutSpent(db, session))
				if len(bgPool) > 0 {
					if bgMinSlots := minPoolSlots(bgPool); bgMinSlots >= 0 && bgMinSlots < ownMinSlots {
						return false
					}
				}
			}
		}
	}
	// Do not hide a background/worker recording whose real fixed words match
	// the live request strictly better than every noise-marked own recording
	// (e.g., scheduler "heartbeat" vs open test's noise-marked "order placed").
	if !schemaNoiseStrict && len(input.body) > 0 && len(input.body) <= maxWordSkeletonBodyBytes && !envrewrite.Active(ctx) {
		rawLiveSkel := prepareWordSkeleton(input.body)
		if rawLiveSkel.kind != wordSkelKindNone && len(rawLiveSkel.fields) > 0 {
			liveSkel := rawLiveSkel
			if snap := getOrBuildWordSkelRouteSnap(ctx, db); snap != nil && input.url != nil {
				rk := input.method + "\x00" + normalizeExactPath(input.url.Path)
				if elig, found := snap.byRoute[rk]; found {
					effSkel, _ := filterLiveWordSkeletonEligible(&rawLiveSkel, elig)
					if effSkel == nil {
						return true
					}
					liveSkel = *effSkel
				}
			}
			live := liveDestination(ctx, input)
			unmaskedN := unmaskedStrictNoise(n)
			minWordDiffs := func(pool []*models.Mock, requireMarkedDiff bool) int {
				_, plain := splitVariableMocks(pool)
				if len(plain) == 0 {
					return -1
				}
				fits, err := strictFits(ctx, input, live, plain, n, h.verifying())
				if err != nil || len(fits) == 0 {
					return -1
				}
				minD := -1
				for i, fm := range fits {
					if i&15 == 0 && ctx.Err() != nil {
						return -1
					}
					if fm == nil || fm.Spec.HTTPReq == nil {
						continue
					}
					if requireMarkedDiff && (!hasAnyNoiseMarks(fm, n) || strictFitsMock(ctx, input, live, fm, unmaskedN)) {
						return 0
					}
					sc := wordScoreForMock(&liveSkel, fm, nil)
					if sc.compared == 0 {
						if requireMarkedDiff {
							return 0
						}
						continue
					}
					if minD < 0 || sc.diffs < minD {
						minD = sc.diffs
						if minD == 0 {
							return 0
						}
					}
				}
				return minD
			}
			ownedNames := make(map[string]struct{}, len(mocks))
			unspentOwn := make([]*models.Mock, 0, len(mocks))
			for _, m := range filterHTTPPrimary(mocks) {
				if m == nil {
					continue
				}
				if m.Name != "" {
					ownedNames[m.Name] = struct{}{}
				}
				if !sr.MockSpent(m.Name) {
					unspentOwn = append(unspentOwn, m)
				}
			}
			if ownMinD := minWordDiffs(unspentOwn, true); ownMinD > 0 {
				seenBg := make(map[string]struct{})
				var bgPool []*models.Mock
				addBg := func(list []*models.Mock) {
					for _, m := range filterHTTPPrimary(list) {
						if m == nil {
							continue
						}
						if _, isOwn := ownedNames[m.Name]; isOwn {
							continue
						}
						if sr.MockSpent(m.Name) {
							continue
						}
						if m.Name != "" {
							if _, dup := seenBg[m.Name]; dup {
								continue
							}
							seenBg[m.Name] = struct{}{}
						}
						bgPool = append(bgPool, m)
					}
				}
				//nolint:staticcheck // SA1019: union of startup + session is the intended reusable background pool.
				if session, sErr := db.GetSessionMocks(); sErr == nil && len(session) > 0 {
					addBg(integrations.WithoutSpent(db, session))
				}
				//nolint:staticcheck // SA1019: view-scoped unfiltered snapshot includes worker mocks with lifetime perTest.
				if unfiltered, uErr := db.GetUnFilteredMocks(); uErr == nil && len(unfiltered) > 0 {
					addBg(integrations.WithoutSpent(db, unfiltered))
				}
				if len(bgPool) > 0 {
					if bgMinD := minWordDiffs(bgPool, false); bgMinD >= 0 && bgMinD < ownMinD {
						return false
					}
				}
			}
		}
	}
	// Do not hide a background/worker recording that literally owns the live
	// call's identity when every matching open-test own recording only fit
	// because per-mock ReqBodyNoise erased a differing non-date/non-unsafe
	// body field.
	if !schemaNoiseStrict && len(input.body) > 0 && !envrewrite.Active(ctx) {
		live := liveDestination(ctx, input)
		ownedNames := make(map[string]struct{}, len(mocks))
		ownCheck := make([]*models.Mock, 0, len(mocks))
		for _, m := range filterHTTPPrimary(mocks) {
			if m == nil {
				continue
			}
			if m.Name != "" {
				ownedNames[m.Name] = struct{}{}
			}
			if !sr.MockSpent(m.Name) {
				ownCheck = append(ownCheck, m)
			}
		}
		if len(ownCheck) == 0 {
			ownCheck = filterHTTPPrimary(mocks)
		}
		_, plainOwn := splitVariableMocks(ownCheck)
		if ownFits, fErr := strictFits(ctx, input, live, plainOwn, n, h.verifying()); fErr == nil && len(ownFits) > 0 {
			allOwnNeededIDMark := true
			for _, om := range ownFits {
				if !httpMockNeedsNonDateLearnedBodyMark(om, input.body, bodyNoise) {
					allOwnNeededIDMark = false
					break
				}
			}
			if allOwnNeededIDMark {
				// On large/windowed sets (>256 HTTP mocks), the real owner may
				// reside off-heap on disk; allow the shape-bucket path to check
				// the full set (falling back to own rows if unrecorded).
				if integrations.WindowTotalByKind(db, models.HTTP) > httpShapeBucketRAMMinMocks {
					return false
				}
				seenBg := make(map[string]struct{})
				var bgPool []*models.Mock
				addBg := func(list []*models.Mock) {
					for _, m := range filterHTTPPrimary(list) {
						if m == nil {
							continue
						}
						if _, isOwn := ownedNames[m.Name]; isOwn {
							continue
						}
						if sr.MockSpent(m.Name) {
							continue
						}
						if m.Name != "" {
							if _, dup := seenBg[m.Name]; dup {
								continue
							}
							seenBg[m.Name] = struct{}{}
						}
						bgPool = append(bgPool, m)
					}
				}
				if startup, sErr := db.GetStartupMocks(); sErr == nil && len(startup) > 0 {
					addBg(integrations.WithoutSpent(db, startup))
				}
				if sess, sErr := db.GetSessionScopedMocks(); sErr == nil && len(sess) > 0 {
					addBg(integrations.WithoutSpent(db, sess))
				}
				if len(bgPool) > 0 {
					_, plainBg := splitVariableMocks(bgPool)
					if bgFits, bgErr := strictFits(ctx, input, live, plainBg, n, h.verifying()); bgErr == nil {
						for _, bm := range bgFits {
							if !httpMockNeedsNonDateLearnedBodyMark(bm, input.body, bodyNoise) {
								return false
							}
						}
					}
				}
			}
		}
	}
	return true
}

// httpMockNeedsNonDateLearnedBodyMark reports whether m carries per-mock
// ReqBodyNoise and differs from liveBody on at least one non-date, non-weekday,
// non-unsafe body field when learned noise is ignored.
func httpMockNeedsNonDateLearnedBodyMark(m *models.Mock, liveBody []byte, userBodyNoise map[string][]string) bool {
	if m == nil || m.Spec.HTTPReq == nil || len(m.Spec.ReqBodyNoise) == 0 || len(liveBody) == 0 {
		return false
	}
	recBody := recordedBody(m.Spec.HTTPReq)
	if len(recBody) == 0 {
		return false
	}
	if bytes.Equal(bytes.TrimSpace(recBody), bytes.TrimSpace(liveBody)) {
		return false
	}
	noMark := *m
	noMark.Spec.ReqBodyNoise = nil
	diffs, comparable := (httpNoiseAdapter{}).Diff(&noMark, recBody, liveBody, userBodyNoise, nil, false, nil)
	if !comparable || len(diffs) == 0 {
		return false
	}
	bodyVals, _, _, _ := flattenHTTPBucketJSON(liveBody)
	for field := range diffs {
		if isHTTPBucketWeekdayField(field) || isHTTPBucketUnsafeFieldName(field) {
			continue
		}
		rawKey := strings.TrimPrefix(field, "body.")
		if v, ok := bodyVals[rawKey]; ok && (httpBucketValueLooksLikeDate(v) || isHTTPBucketWeekdayToken(v)) {
			continue
		}
		return true
	}
	return false
}

// dryMatchKey marks dry-match calls from ownCall and extraCallOf on
// answeredOnly so they evaluate exact/variable equality only and never match
// look-alikes via dynamic-value or other non-exact fallback stages.
type dryMatchKey struct{}

func isDryMatch(ctx context.Context) bool {
	v, _ := ctx.Value(dryMatchKey{}).(bool)
	return v
}

// answeredMatch is the dry match extraCall and ownCall read a request
// against some of the open test's own mocks with: whether the request
// matches one of mocks, as the matcher judges it, on a view that holds only
// them and that no match can consume, with the test's bindings on a copy (a
// mock that declares a variable is matched as it was answered, and the dry
// match binds nothing).
func (h *HTTP) answeredMatch(ctx context.Context, input *req, mockDb integrations.MockMemDb, headerNoise, bodyNoise map[string][]string, urlNoise []string, autoURLDynamic, schemaNoiseDetection, schemaNoiseStrict, mockCorrelation bool) func(mocks []*models.Mock) bool {
	vars := variableTable(mockDb)
	return func(mocks []*models.Mock) bool {
		v := vars
		if v != nil {
			v = v.Clone()
		}
		// Dry-match calls invoked from OwnRepeatRead while an outer heavy call
		// may already hold a heavyTurns() slot must never re-enter admit().
		dryCtx := context.WithValue(ctx, admittedKey{}, true)
		dryCtx = context.WithValue(dryCtx, dryMatchKey{}, true)
		matched, mk, _, err := h.match(dryCtx, input, answeredOnly{MockMemDb: mockDb, mocks: mocks, vars: v}, headerNoise, bodyNoise, urlNoise, autoURLDynamic, schemaNoiseDetection, schemaNoiseStrict, false, mockCorrelation)
		return err == nil && matched && mk != nil && mk.Spec.HTTPReq != nil
	}
}

// answeredDiag widens the diagnosis of a miss, under exact serving (the
// proven switch), to the open test's answered mocks. Each test mock answers
// once and is then in no read, so a call a test makes after the recording
// it most resembles answered finds that recording nowhere: the miss would
// name no closest recording ("no_mocks"), or a farther one, although the
// test recorded one to say what differs from. The answered mocks compete
// with the live pool's closest recording by the same rule (closerThan), the
// live pool's first on a tie, and the diagnosis takes the closer. As in the
// live pool, a mock that declares variable places is not compared strictly
// (the variable pass's evidence reports those). They are only compared,
// never served: the match already failed. diag is returned as it is when
// exact serving is off, when the test has no answered mock, when the call's
// view moved (integrations.ConsumedInCallView tells none: the list may be of
// another view than the miss), for a miss whose recording fit but whose
// variables did not hold, and for a stateful walk's (matchDiag.answered):
// that is what each reports. The caller leaves an extra call's diagnosis as
// the match found it.
func (h *HTTP) answeredDiag(ctx context.Context, input *req, mockDb integrations.MockMemDb, diag *matchDiag, headerNoise, bodyNoise map[string][]string, urlNoise []string) *matchDiag {
	if !exactMatchingForCtx(ctx, mockDb) || (diag != nil && (diag.variable != nil || diag.answered != nil)) {
		return diag
	}
	consumed, _ := integrations.ConsumedInCallView(mockDb)
	_, answered := splitVariableMocks(FilterHTTPMocks(consumed))
	if len(answered) == 0 {
		return diag
	}
	live := liveDestination(ctx, input)
	_, near, err := strictCompare(ctx, input, live, answered, h.newStrictNoiseFor(ctx, input, headerNoise, bodyNoise, urlNoise).withSources(mockDb))
	if err != nil {
		return diag
	}
	var out matchDiag
	if diag != nil {
		out = *diag
	}
	if !near.closerThan(nearest{mock: out.closest, diffs: out.differs, route: out.closest != nil && out.phase == models.MatchPhaseStrict}) {
		return diag
	}
	out.phase = models.MatchPhaseSchema
	out.schemaMatched = nil
	if near.route {
		out.phase = models.MatchPhaseStrict
		out.schemaMatched = []*models.Mock{near.mock}
	}
	out.pool = append(append(make([]*models.Mock, 0, len(out.pool)+len(answered)), out.pool...), answered...)
	out.candidates = len(out.pool)
	out.live = &live
	out.closest, out.differs = near.mock, near.diffs
	return &out
}

// answeredOnly is a read-only view of a test's answered mocks, for extraCall:
// it shows them as per-test mocks and nothing else, and every consume
// "succeeds" without touching anything, so a match on it changes no state.
// Its variable table (integrations.VariableStore) is a copy of the test's,
// for the same reason: a match that follows a variable may bind it.
type answeredOnly struct {
	integrations.MockMemDb
	mocks []*models.Mock
	vars  *variables.Table
}

var _ integrations.AbsentNamesMatcher = answeredOnly{}

// Variables implements integrations.VariableStore: the copy of the test's
// bindings (nil when the store keeps none).
func (a answeredOnly) Variables() *variables.Table { return a.vars }

// AbsentOK implements integrations.AbsentPropagatedMatcher: forwards the
// underlying store's absent-header excusal check so ownCall and extraCall
// evaluate repeated calls under the same header rules as live matching.
func (a answeredOnly) AbsentOK(m *models.Mock) func(key, recVal string) bool {
	return integrations.AbsentOKFor(a.MockMemDb, m)
}

// RecordServedAbsentExcused implements integrations.AbsentPropagatedMatcher as
// a no-op so dry matching on answeredOnly never mutates served state.
func (answeredOnly) RecordServedAbsentExcused(*models.Mock, []string) {}

// AbsentVerdict implements integrations.AbsentVerdictMatcher: forwards the
// underlying store's three-state Rule 1 verdict so dry matching evaluates under
// the same finality rules as live matching.
func (a answeredOnly) AbsentVerdict(m *models.Mock) func(key, recVal string) integrations.AbsentHeaderVerdict {
	return integrations.AbsentVerdictFor(a.MockMemDb, m)
}

// HasAbsentNames implements integrations.AbsentNamesMatcher: forwards the
// underlying store's cheap active-list check.
func (a answeredOnly) HasAbsentNames() bool {
	if am, ok := a.MockMemDb.(integrations.AbsentNamesMatcher); ok {
		return am.HasAbsentNames()
	}
	return false
}

// AbsentNameOK implements integrations.AbsentNamesMatcher: forwards the
// underlying store's per-test excused-absent-header-name check.
func (a answeredOnly) AbsentNameOK(key string) bool {
	if fn := integrations.AbsentNamesFor(a.MockMemDb); fn != nil {
		return fn(key)
	}
	return false
}

// RecordExcusedAbsentHeaderNames implements integrations.AbsentNamesMatcher as
// a no-op so dry matching on answeredOnly never mutates per-test attribution.
func (answeredOnly) RecordExcusedAbsentHeaderNames(*models.Mock, []models.ExcusedAbsentHeader) {}

// RecordUncertainAnswer implements integrations.UncertainAnswerRecorder as a
// no-op so dry matching on answeredOnly never mutates per-test attribution.
func (answeredOnly) RecordUncertainAnswer(models.UncertainAnswerNotice) {}

// RecordUncertainAnswerWithRefTimes implements
// integrations.UncertainAnswerRecorderWithRefTimes as a no-op on answeredOnly.
func (answeredOnly) RecordUncertainAnswerWithRefTimes(models.UncertainAnswerNotice, []time.Time) {}

// TolerateAbsentHeaderKeys implements integrations.Pass1AbsentTolerator as
// fail-closed false so dry matching on answeredOnly never enters the Pass-1
// lenient absent-header-key fallback tier.
func (answeredOnly) TolerateAbsentHeaderKeys() bool { return false }

// IsExplicitWorkerOrStartup implements integrations.Pass1AbsentTolerator as
// fail-closed false on answeredOnly.
func (answeredOnly) IsExplicitWorkerOrStartup(string) bool { return false }

// ExactServing forwards integrations.ExactServingReader so dry matches see
// the real store's exact-serving state instead of degrading origin lookups.
func (a answeredOnly) ExactServing() bool {
	return integrations.ExactServing(a.MockMemDb)
}

// ExactMatchingArmed forwards integrations.ExactMatchingReader so dry matches
// see the real store's exact-matching state and origin index.
func (a answeredOnly) ExactMatchingArmed() bool {
	return httpStoreExactMatching(a.MockMemDb)
}

// MockReplaySession forwards integrations.MockReplaySessionReader so dry
// matches see the real store's mock-replay session state.
func (a answeredOnly) MockReplaySession() bool {
	return integrations.MockReplaySession(a.MockMemDb)
}

// Keep forwards integrations.ParserKeep so dry matches reuse the real store's
// cached origin index rather than marking the index incomplete.
func (a answeredOnly) Keep(slot any, mk func() any) (any, bool) {
	return integrations.Keep(a.MockMemDb, slot, mk)
}

// HeaderPreferencePairs implements integrations.HeaderPreferencePairStore
// returning nil so dry matches on answeredOnly never mutate live set-scoped
// pairings or emit notices.
func (answeredOnly) HeaderPreferencePairs() *models.HeaderPreferencePairs { return nil }

var (
	_ integrations.AbsentPropagatedMatcher   = answeredOnly{}
	_ integrations.AbsentVerdictMatcher      = answeredOnly{}
	_ integrations.AbsentNamesMatcher        = answeredOnly{}
	_ integrations.UncertainAnswerRecorder   = answeredOnly{}
	_ integrations.Pass1AbsentTolerator      = answeredOnly{}
	_ integrations.HeaderPreferencePairStore = answeredOnly{}
	_ integrations.ExactServingReader        = answeredOnly{}
	_ integrations.ExactMatchingReader       = answeredOnly{}
	_ integrations.MockReplaySessionReader   = answeredOnly{}
	_ integrations.ParserKeep                = answeredOnly{}
)

func (a answeredOnly) GetPerTestMocksInWindow() ([]*models.Mock, error) { return a.mocks, nil }
func (a answeredOnly) GetFilteredMocksInWindow() ([]*models.Mock, error) {
	return a.mocks, nil
}
func (a answeredOnly) GetFilteredMocks() ([]*models.Mock, error)    { return a.mocks, nil }
func (answeredOnly) GetSessionMocks() ([]*models.Mock, error)       { return nil, nil }
func (answeredOnly) GetUnFilteredMocks() ([]*models.Mock, error)    { return nil, nil }
func (answeredOnly) GetStartupMocks() ([]*models.Mock, error)       { return nil, nil }
func (answeredOnly) GetSessionScopedMocks() ([]*models.Mock, error) { return nil, nil }
func (answeredOnly) GetSessionMocksInWindow(time.Time, time.Time) ([]*models.Mock, error) {
	return nil, nil
}
func (answeredOnly) UpdateUnFilteredMock(*models.Mock, *models.Mock) bool { return true }
func (answeredOnly) DeleteFilteredMock(models.Mock) bool                  { return true }
func (answeredOnly) DeleteUnFilteredMock(models.Mock) bool                { return true }
func (answeredOnly) DeleteStartupMock(models.Mock) bool                   { return true }
func (answeredOnly) MarkMockAsUsed(models.Mock) bool                      { return true }
