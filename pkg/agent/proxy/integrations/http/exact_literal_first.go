package http

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
)

// literalStrictNoiseForExact returns a strictNoise that compares every
// request field literally, including fields marked in global noise config or
// per-mock noise (Mock.Noise / MockSpec.ReqBodyNoise).
func literalStrictNoiseForExact(n strictNoise) strictNoise {
	lit := unmaskedStrictNoise(n)
	lit.body = matcher.NoiseLookup{}
	lit.url = nil
	lit.noiseEngine = nil
	lit.userBodyNoiseRaw = nil
	return lit
}

// isExactLiteralIndexable reports whether m can be indexed and matched by
// literal request equality including marked fields. Unlike
// isExactLiteralRecording, it intentionally includes recordings with per-mock
// noise marks (m.Noise / m.Spec.ReqBodyNoise) so marked fields are compared
// literally first before any marked/changed fit can shift answers.
func isExactLiteralIndexable(m *models.Mock) bool {
	if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
		return false
	}
	if hasVariables(m) || isOpenAtStop(m) || isExpectContinueRefused(m) {
		return false
	}
	r := m.Spec.HTTPReq
	if mockMayHaveMaskedURL(m) || pathHasRedactedSegment(m) ||
		strings.Contains(r.URL, "[REDACTED]") || strings.Contains(r.Body, "[REDACTED]") ||
		learnsURL(m) {
		return false
	}
	return true
}

// isExactLiteralMockEligible reports whether m (an exact literal match found in
// the whole recorded set) may be served on the first pass without ever taking
// a recording from a test that has not begun yet.
func isExactLiteralMockEligible(mockDb integrations.MockMemDb, m *models.Mock) bool {
	if m == nil || m.Name == "" || mockDb == nil {
		return false
	}
	if b, ok := mockDb.(integrations.BegunOwnerReader); ok && b.StagedOwnerBegun(m.Name) {
		return true
	}
	if integrations.OutsideUsedBetween(mockDb, m.Name) {
		return true
	}
	if servedTracker := servedInReplayFor(mockDb); servedTracker != nil && servedTracker.wasServedInReplay(m.Name) {
		return true
	}
	owner, _ := mockDb.(integrations.TestOwnership)
	if owner != nil {
		if owned, known := owner.OwnedByTest(m); known && owned {
			return false
		}
	}
	windows, _ := mockDb.(integrations.TestWindows)
	if pools, ok := mockDb.(integrations.PoolMembership); ok {
		inPool, known := pools.InPool(m)
		if known && inPool {
			if windows != nil {
				if at := recordedTimestampOf(m); !at.IsZero() {
					if inside, wKnown := windows.InRecordedTestWindow(at); wKnown && inside {
						return false
					}
				}
			}
			return true
		}
		// An unowned recording whose timestamp lies strictly outside every
		// recorded test window belongs to no test (startup or gap recording).
		// Even before its gap stages into ServeExactPool (e.g. a late call
		// arriving 0.2ms after the preceding test's answer), it is eligible
		// for exact-literal matching ahead of any marked or second-look fit.
		if windows != nil && (!integrations.ExactServing(mockDb) || integrations.RecordedWindowScheduleOf(mockDb) != nil) {
			if at := recordedTimestampOf(m); !at.IsZero() {
				if inside, wKnown := windows.InRecordedTestWindow(at); wKnown && !inside {
					return true
				}
			}
		}
		return false
	}
	if windows != nil {
		if at := recordedTimestampOf(m); !at.IsZero() {
			if inside, wKnown := windows.InRecordedTestWindow(at); wKnown && !inside {
				return true
			}
		}
	}
	return false
}

// tryServeExactLiteralFromSet looks up an exact literal recording
// (equal in every field INCLUDING marked noise fields) in the whole recorded
// set via exactSetSnapshot.byExactWithMarks (zero extra full-set scans) before
// any marked or dynamic/changed fit runs.
//
// Invariants:
//   - Never takes a recording from a test that has not begun yet.
//   - Inside an open test without a marked pool fit, applies only to writes
//     (preserving exact GET refusal semantics for another test's read).
//   - If an exact literal recording exists ONLY in an unstarted future test
//     and the open test has no own marked fit (hasOwnMarkedPoolFit == false),
//     returns refuseUnstarted=true so an earlier non-own marked recording
//     cannot steal the call with the wrong answer.
//   - For writes, serves each eligible exact recording at most once unless all
//     matching recordings share a plain identical receipt answer.
func (h *HTTP) tryServeExactLiteralFromSet(
	ctx context.Context,
	input *req,
	live destination,
	mockDb integrations.MockMemDb,
	n strictNoise,
	own func(*models.Mock) bool,
	hadMarkedNonExactPoolFit bool,
	hasOwnMarkedPoolFit bool,
) (served *models.Mock, refuseUnstarted bool, err error) {
	if input == nil || input.url == nil || mockDb == nil || ctx.Err() != nil {
		return nil, false, nil
	}
	outside := isOutsideOpenTestForNoiseLearn(ctx, mockDb)
	if outside && integrations.ExactServing(mockDb) && integrations.RecordedWindowScheduleOf(mockDb) == nil {
		return nil, false, nil
	}
	isRead := input.method == "GET" || input.method == "HEAD"
	unownedGapWriteOnly := false
	if !outside && !hadMarkedNonExactPoolFit {
		if !isRead && integrations.RecordedWindowScheduleOf(mockDb) != nil {
			unownedGapWriteOnly = true
		} else {
			return nil, false, nil
		}
	}
	if len(n.url) > 0 {
		return nil, false, nil
	}

	lit := literalStrictNoiseForExact(n)
	routeKey := input.method + "\x00" + normalizeExactPath(input.url.Path)

	// Fast O(1) plain-body absent check when DiskMocks ingest metadata inspected
	// 100% of the recorded set with no URL noise/redaction and complete body
	// hashes: avoids building the full-set exactSetSnapshot (decoding 12k+
	// recordings under buildMu) on the first miss in open/gap state when no
	// recording in the set can strictly fit input.body under lit.
	if !httpCompareBypassFastPaths.Load() {
		if ep, okEp := integrations.StagingEpochOf(mockDb); okEp {
			if httpPlainBodyProvablyAbsentInSet(ctx, mockDb, input, lit) {
				if ep2, okEp2 := integrations.StagingEpochOf(mockDb); okEp2 && ep2 == ep {
					return nil, false, nil
				}
			}
		}
	}

	var matched []*models.Mock
	seenMock := make(map[string]struct{}, 4)
	consider := func(m *models.Mock) {
		if !isExactLiteralIndexable(m) || m.Name == "" || string(m.Spec.HTTPReq.Method) != input.method {
			return
		}
		if integrations.IsAppStartHidden(mockDb, m) {
			return
		}
		if _, dup := seenMock[m.Name]; dup {
			return
		}
		if !sameDestination(live, recordedDestination(m)) {
			return
		}
		if !strictFitsMock(ctx, input, live, m, lit) {
			return
		}
		seenMock[m.Name] = struct{}{}
		matched = append(matched, m)
	}

	// Fast keyed path via RangeRecordedSetByKeys when exact path cohort is
	// small or absent (<=64 recordings): avoids building a 30k exactSetSnapshot
	// on the first miss while inspecting 100% of matching resident + disk mocks.
	if !lit.loose() && httpExactPathCohortSmallOrZero(mockDb, input.method, input.url.Path) {
		target := strings.Join(input.header.Values(amzTargetHeader), ",")
		reqKeys := RequestKeysOf(input.method, input.url.Path, target, false)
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
			if m != nil {
				consider(m)
			}
			return true
		})
		if usedIdx && rErr == nil && !loadFailed {
			goto evaluateMatched
		}
		matched = matched[:0]
		clear(seenMock)
	}

	if _, snap, ok := h.getOrBuildExactSetSnapshotForNoise(mockDb, lit, ""); ok && snap != nil {
		if snap.readErr != nil || (isRead && snap.allRangeErr != nil) {
			return nil, false, nil
		}
		wantNames := make(map[string]struct{}, 2)
		if fp, fpOK := input.cachedExactFingerprint(lit); fpOK {
			for _, name := range snap.byExactWithMarks[fp] {
				if name != "" {
					wantNames[name] = struct{}{}
				}
			}
		}
		for _, name := range snap.fallbackWithMarksByRoute[routeKey] {
			if name != "" {
				wantNames[name] = struct{}{}
			}
		}
		if len(wantNames) == 0 {
			return nil, false, nil
		}

		remaining := make(map[string]struct{}, len(wantNames))
		for name := range wantNames {
			remaining[name] = struct{}{}
		}
		target := strings.Join(input.header.Values(amzTargetHeader), ",")
		reqKeys := RequestKeysOf(input.method, input.url.Path, target, lit.loose())

		if len(remaining) > 0 {
			if set, okCC := integrations.ColdCacheReadPool(mockDb, models.HTTP, reqKeys); okCC && len(set.Candidates) > 0 {
				set.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
					if ctx.Err() != nil {
						return false
					}
					if _, want := remaining[c.Name]; !want {
						return true
					}
					delete(remaining, c.Name)
					if m, loadErr := c.Load(); loadErr == nil && m != nil {
						consider(m)
					}
					return len(remaining) > 0
				})
			}
		}
		if len(remaining) > 0 {
			if r, okR := mockDb.(integrations.StagedRecordingReader); okR {
				if sErr := r.RangeStagedRecordings(models.HTTP, reqKeys, func(m *models.Mock) bool {
					if ctx.Err() != nil {
						return false
					}
					if m == nil {
						return true
					}
					if _, want := remaining[m.Name]; !want {
						return true
					}
					delete(remaining, m.Name)
					consider(m)
					return len(remaining) > 0
				}); sErr != nil {
					noteHTTPStartHerdNonShareable(ctx)
				}
			}
		}
		if len(remaining) > 0 {
			whole, rErr := integrations.RangeRecordedSetForAppStart(mockDb, models.HTTP, func(name string, load func() (*models.Mock, error)) bool {
				if ctx.Err() != nil {
					return false
				}
				if _, want := remaining[name]; !want {
					return true
				}
				delete(remaining, name)
				if m, loadErr := load(); loadErr == nil && m != nil {
					consider(m)
				} else if loadErr != nil {
					noteHTTPStartHerdNonShareable(ctx)
				}
				return len(remaining) > 0
			})
			if rErr != nil {
				noteHTTPStartHerdNonShareable(ctx)
			} else if !whole && len(remaining) > 0 {
				if _, allErr := integrations.RangeAllRecordedSet(mockDb, func(name string, load func() (*models.Mock, error)) bool {
					if ctx.Err() != nil {
						return false
					}
					if _, want := remaining[name]; !want {
						return true
					}
					delete(remaining, name)
					if m, loadErr := load(); loadErr == nil && m != nil {
						consider(m)
					} else if loadErr != nil {
						noteHTTPStartHerdNonShareable(ctx)
					}
					return len(remaining) > 0
				}); allErr != nil {
					noteHTTPStartHerdNonShareable(ctx)
				}
			}
		}
	} else {
		// Lightweight mockDb without recorded-set generation tracking (e.g. unit stubs).
		whole, rErr := integrations.RangeRecordedSetForAppStart(mockDb, models.HTTP, func(_ string, load func() (*models.Mock, error)) bool {
			if ctx.Err() != nil {
				return false
			}
			if m, loadErr := load(); loadErr == nil && m != nil {
				consider(m)
			} else if loadErr != nil {
				noteHTTPStartHerdNonShareable(ctx)
			}
			return true
		})
		if rErr != nil {
			noteHTTPStartHerdNonShareable(ctx)
		} else if !whole {
			if _, allErr := integrations.RangeAllRecordedSet(mockDb, func(_ string, load func() (*models.Mock, error)) bool {
				if ctx.Err() != nil {
					return false
				}
				if m, loadErr := load(); loadErr == nil && m != nil {
					consider(m)
				} else if loadErr != nil {
					noteHTTPStartHerdNonShareable(ctx)
				}
				return true
			}); allErr != nil {
				noteHTTPStartHerdNonShareable(ctx)
			}
		}
	}

evaluateMatched:
	if len(matched) == 0 {
		return nil, false, nil
	}

	sort.SliceStable(matched, func(i, j int) bool {
		return recordedBefore(matched[i], matched[j])
	})

	var eligible []*models.Mock
	windows, _ := mockDb.(integrations.TestWindows)
	owner, _ := mockDb.(integrations.TestOwnership)
	for _, m := range matched {
		if !outside && own != nil && own(m) {
			// An own recording already left pool because it was consumed in
			// this open test; do not re-serve it as a cross-test late call.
			continue
		}
		if unownedGapWriteOnly {
			if owner != nil {
				if owned, known := owner.OwnedByTest(m); known && owned {
					continue
				}
			}
			at := recordedTimestampOf(m)
			if windows == nil || at.IsZero() {
				continue
			}
			if inside, wKnown := windows.InRecordedTestWindow(at); !wKnown || inside {
				continue
			}
			eligible = append(eligible, m)
			continue
		}
		if isExactLiteralMockEligible(mockDb, m) {
			eligible = append(eligible, m)
		}
	}

	if len(eligible) == 0 {
		// When the current pool only had a learned-marked fit (blocked by Rule 2
		// because an exact literal recording exists in another test), serve a
		// byte-equal READ or BARE-RECEIPT WRITE non-consumingly so the owning
		// test still receives its own recording afterward.
		if hadMarkedNonExactPoolFit && (hasOwnMarkedPoolFit || outside) && len(matched) > 0 {
			cand := matched[0]
			if cand != nil && !models.IsMessageDelivery(cand) && !integrations.RefusesAnswer(mockDb, cand) &&
				(isRead || isHTTPDataFreeWrite(input, cand)) &&
				httpFinalMayServe(ctx, mockDb, input, cand, matched) {
				loaded, loadErr := withResponse(cand)
				if loadErr == nil && loaded != nil && loaded.Spec.HTTPResp != nil {
					return loaded, false, nil
				}
			}
		}
		// Never steal a recording from a test that has not begun, and never
		// hard-refuse when only a marked field differs so an eligible marked
		// background fit in pool can still serve the call.
		return nil, false, nil
	}

	servedTracker := servedInReplayFor(mockDb)
	tr := h.oneLoginCITrackerFor(mockDb)
	isReadLookup := isRead || isReadOnlyOrLookupHTTPInput(input) || isReadOnlyOrLookupHTTPMock(eligible[0])
	if isReadLookup && len(eligible) > 1 {
		eligible = preferHTTPPresentPauseExactReads(mockDb, eligible, false)
	}
	isReadOnly := isRead || isReadOnlyHTTPMock(eligible[0])

	var picked *models.Mock
	if isReadOnly {
		picked = h.ruleAPickWithNonConsumingMark(mockDb, eligible)
	} else {
		for _, m := range eligible {
			if integrations.IsRecordingUsed(mockDb, m) {
				continue
			}
			if servedTracker != nil && servedTracker.wasServedInReplay(m.Name) {
				continue
			}
			if tr != nil && tr.wasRuleAServed(m.Name) {
				continue
			}
			picked = m
			break
		}
		if picked == nil {
			if isReadLookup || (outside && isHTTPDataFreeWrite(input, eligible[len(eligible)-1]) && outsideWritePoolHasPlainReceiptAnswer(eligible)) ||
				(hadMarkedNonExactPoolFit && isHTTPDataFreeWrite(input, eligible[len(eligible)-1])) {
				picked = eligible[len(eligible)-1]
			} else {
				return nil, false, nil
			}
		}
	}

	if picked == nil || !httpFinalMayServe(ctx, mockDb, input, picked, eligible) {
		return nil, false, nil
	}
	loaded, loadErr := withResponse(picked)
	if loadErr != nil || loaded == nil || loaded.Spec.HTTPResp == nil {
		return nil, false, loadErr
	}
	if dbUsed := integrations.ServingIn(ctx, mockDb); dbUsed != nil {
		_ = dbUsed.MarkMockAsUsed(*picked)
	}
	if tr != nil {
		tr.markRuleAServed(picked.Name)
	}
	if servedTracker != nil {
		servedTracker.recordServedWithDateSig(picked.Name, liveReadDateSignature(input))
		servedTracker.recordServedOwnExact(picked.Name)
	}
	return loaded, false, nil
}

// httpMockFitsWithoutMarksClockOK reports whether m matches input on the same
// shape WITHOUT using any noise marks (every field equal, with date/timestamp
// differences allowed by the clock rule, and transport/noise headers ignored).
func httpMockFitsWithoutMarksClockOK(ctx context.Context, input *req, live destination, m *models.Mock, n strictNoise, now time.Time) bool {
	if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil || hasVariables(m) {
		return false
	}
	if string(m.Spec.HTTPReq.Method) != input.method {
		return false
	}
	if !sameDestination(live, recordedDestination(m)) {
		return false
	}
	unmasked := unmaskedStrictNoise(n)
	diffs := strictDiff(ctx, input, live, m, unmasked)
	if len(diffs) == 0 {
		return true
	}
	recAt := recordedTimestampOf(m)
	for _, d := range diffs {
		p := d.diff.Path
		if strings.HasPrefix(p, "header.") {
			continue
		}
		recVal := unquoteStrictDiffVal(d.diff.Expected)
		liveVal := unquoteStrictDiffVal(d.diff.Actual)
		if isDateOrTimestampLikePair(recVal, liveVal) {
			if !now.IsZero() && !recAt.IsZero() {
				if sameClockDistanceAcrossZonesHTTP(recVal, recAt, liveVal, now) {
					continue
				}
				return false
			}
			if httpBucketValueLooksLikeDate(recVal) && httpBucketValueLooksLikeDate(liveVal) {
				continue
			}
		}
		return false
	}
	return true
}

type httpSmallSetUnmarkedSlot struct{ scopeRev uint64 }

type httpSmallSetUnmarkedEntry struct {
	loading  bool
	done     chan struct{}
	overflow bool
	unmarked []*models.Mock
}

type httpSmallSetUnmarkedCache struct {
	mu      sync.Mutex
	epoch   uint64
	hooked  bool
	entries map[string]*httpSmallSetUnmarkedEntry
}

func (c *httpSmallSetUnmarkedCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.epoch = 0
	c.hooked = false
	c.entries = nil
	c.mu.Unlock()
}

func httpSmallSetUnmarkedCacheFor(db integrations.MockMemDb) *httpSmallSetUnmarkedCache {
	if db == nil {
		return nil
	}
	cacheDb := unwrapHTTPCacheKeyDb(db)
	if cacheDb == nil {
		cacheDb = db
	}
	slot := httpSmallSetUnmarkedSlot{scopeRev: httpScopedKeepRev(db)}
	raw, kept := integrations.Keep(cacheDb, slot, func() any {
		return &httpSmallSetUnmarkedCache{}
	})
	if !kept {
		return nil
	}
	c, _ := raw.(*httpSmallSetUnmarkedCache)
	if c == nil {
		return nil
	}
	c.mu.Lock()
	needHook := !c.hooked
	if needHook {
		c.hooked = true
	}
	c.mu.Unlock()
	if needHook {
		integrations.WhenRestaged(cacheDb, slot, func() {
			c.clear()
		})
	}
	return c
}

// hasOtherUnmarkedSameShapeFitInSet reports whether ANOTHER unmarked recording
// of the same route/shape (any pause, inside any test, or on disk) fits input
// WITHOUT needing any noise mark (every field equal, dates by the clock rule).
// Builds a per-(epoch, routeKey) cache ONCE via singleflight + WhenRestaged
// (capped at 256 mocks; larger cohorts return false in O(1) without decoding)
// so 200 concurrent callers never walk or decode disk mocks per call.
func (h *HTTP) hasOtherUnmarkedSameShapeFitInSet(
	ctx context.Context,
	input *req,
	live destination,
	mockDb integrations.MockMemDb,
	n strictNoise,
	excludeNames map[string]struct{},
) bool {
	if input == nil || input.url == nil || mockDb == nil || ctx.Err() != nil {
		return false
	}
	rootDb := unwrapHTTPRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	now := integrations.AppClockNow(mockDb, time.Now())
	target := ""
	if input.header != nil {
		target = strings.Join(input.header.Values(amzTargetHeader), ",")
	}
	reqKeys := RequestKeysOf(input.method, input.url.Path, target, len(n.url) > 0)
	routeKey := input.method + "\x00" + normalizeExactPath(input.url.Path) + "\x00" + target

	isMutatingWrite := !isReadOnlyOrLookupHTTPInput(input)
	checkSlice := func(cands []*models.Mock) bool {
		for _, m := range cands {
			if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
				continue
			}
			if _, skip := excludeNames[m.Name]; skip {
				continue
			}
			if isMutatingWrite && !integrations.OwnedByOpenTest(mockDb, m) &&
				integrations.IsOutsideEveryTestRecording(mockDb, m) &&
				integrations.IsRecordingUsed(mockDb, m) {
				continue
			}
			if httpMockFitsWithoutMarksClockOK(ctx, input, live, m, n, now) {
				return true
			}
		}
		return false
	}

	// Fast keyed path via cached singleflight per (epoch, routeKey) when the
	// route cohort is small (<=256 mocks); large (>256) routes are already
	// decided in O(1) by ShapeBucketIndex / httpArrayRouteIndex before strict.go.
	smallSet := httpExactPathCohortSmallOrZero(rootDb, input.method, input.url.Path)
	if !smallSet && !integrations.WindowKindActive(rootDb, models.HTTP) {
		st, stErr := rootDb.GetStartupMocks()
		ss, ssErr := rootDb.GetSessionScopedMocks()
		if stErr == nil && ssErr == nil && len(st)+len(ss) <= httpShapeBucketBigShapeThreshold {
			smallSet = true
		}
	}
	if !smallSet {
		return false
	}

	buildOnce := func() ([]*models.Mock, bool) {
		var unmarked []*models.Mock
		scanned := 0
		overflow := false
		collect := func(_ string, load func() (*models.Mock, error)) bool {
			if ctx.Err() != nil {
				overflow = true
				return false
			}
			scanned++
			if scanned > httpShapeBucketBigShapeThreshold {
				overflow = true
				return false
			}
			m, lErr := load()
			if lErr != nil || m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
				return true
			}
			if string(m.Spec.HTTPReq.Method) != input.method {
				return true
			}
			if hasAnyNoiseMarks(m, strictNoise{}) {
				return true
			}
			unmarked = append(unmarked, m)
			return true
		}
		usedIdx, rErr := integrations.RangeAllRecordedSetByKeys(rootDb, models.HTTP, reqKeys, collect)
		if rErr != nil {
			return nil, true
		}
		if !usedIdx {
			unmarked = unmarked[:0]
			scanned = 0
			overflow = false
			_, rErr = integrations.RangeAllRecordedSet(rootDb, collect)
			if rErr != nil {
				return nil, true
			}
		}
		return unmarked, overflow
	}

	epoch, hasEpoch := integrations.StagingEpochOf(mockDb)
	cache := httpSmallSetUnmarkedCacheFor(mockDb)
	if cache == nil || !hasEpoch || epoch == 0 || !integrations.KeptGeneration(epoch) {
		cands, overflow := buildOnce()
		if overflow {
			return false
		}
		return checkSlice(cands)
	}

	for {
		cache.mu.Lock()
		if cache.entries == nil || cache.epoch != epoch {
			cache.entries = make(map[string]*httpSmallSetUnmarkedEntry, 8)
			cache.epoch = epoch
		}
		e, exists := cache.entries[routeKey]
		if exists {
			if !e.loading {
				cands, ov := e.unmarked, e.overflow
				cache.mu.Unlock()
				if ov {
					return false
				}
				return checkSlice(cands)
			}
			done := e.done
			cache.mu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return false
			}
		}
		e = &httpSmallSetUnmarkedEntry{loading: true, done: make(chan struct{})}
		cache.entries[routeKey] = e
		cache.mu.Unlock()

		cands, ov := buildOnce()
		cache.mu.Lock()
		if ctx.Err() != nil {
			if cache.entries[routeKey] == e {
				delete(cache.entries, routeKey)
			}
			e.loading = false
			close(e.done)
			cache.mu.Unlock()
			return false
		}
		e.unmarked = cands
		e.overflow = ov
		e.loading = false
		close(e.done)
		cache.mu.Unlock()
		if ov {
			return false
		}
		return checkSlice(cands)
	}
}

// mockMatchesUserMarkedHeadersLiterally reports whether every user-marked
// header in n.header / n.headerPats matches m literally (case-insensitive key,
// exact value equality). Non-ranking / auto-flaky headers are ignored.
func mockMatchesUserMarkedHeadersLiterally(input *req, m *models.Mock, n strictNoise) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return true
	}
	liveH := buildLiveHeaderLower(input.header)
	recH := make(map[string]string, len(m.Spec.HTTPReq.Header))
	for k, v := range m.Spec.HTTPReq.Header {
		recH[strings.ToLower(k)] = v
	}
	checkKey := func(lk string) bool {
		if defaultAutoFlakyHeaders[lk] || isNonRankingHeader(lk) {
			return true
		}
		lv, lok := liveH[lk]
		rv, rok := recH[lk]
		return lok == rok && lv == rv
	}
	for k, on := range n.header {
		if on && !checkKey(k) {
			return false
		}
	}
	for k := range n.headerPats {
		if !checkKey(k) {
			return false
		}
	}
	return true
}
