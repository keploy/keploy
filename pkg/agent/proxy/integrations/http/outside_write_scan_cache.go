package http

import (
	"context"
	"errors"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

const (
	// Bounds for HTTP/1.1 outside-write shared shape scans via
	// integrations.RunSharedShapeScan: ONE scan per (store, snapshot, pause,
	// shape), shared via singleflight, bounded in count and bytes, "nothing
	// found" / errors / cancellations never shared. Any cut-off entry stays
	// marked Truncated=true (Complete=false) and NEVER proves "never recorded":
	// callers fall back to concurrency-bounded streaming.
	maxHTTPShapeScanBuckets        = 64
	maxHTTPShapeScanCachedMocks    = 512
	maxHTTPShapeScanCachedBytes    = 4 << 20 // 4 MiB per cached shape bucket
	maxHTTPShapeScanStreamConcur   = 4       // caps parallel truncated disk scans (<=4 full slices live)
	maxHTTPGiantStreamConcur       = 8       // caps parallel off-heap giant cohort streams (<=8*512 mocks live)
	maxHTTPGiantStreamChunk        = 512     // off-heap giant chunk cap under concurrency
	maxHTTPGiantHomogeneousSample  = 32      // representative sample size for homogeneous giant write cohorts
	httpShapeScanKindRuleASecondLk = 1
	httpShapeScanKindGiantCohort   = 2
)

var (
	errIncompleteHTTPShapeScan = errors.New("incomplete HTTP shape scan")
	errNoHTTPDiskRecordedSet   = errors.New("no HTTP disk recorded set")
)

func boolTag(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// buildHTTPRuleASecondLookShapeKey builds a canonical, per-call-independent
// Shape string for integrations.RunSharedShapeScan. When autoURLDynamic is on
// and skipCoarseGiant is false, the path key uses ONLY liveNorm so 200
// concurrent distinct dynamic paths (/orders/8900001..8900200) coalesce onto
// ONE shared scan key.
func buildHTTPRuleASecondLookShapeKey(
	method, liveExact, liveNorm, amzTarget string,
	autoURLDynamic, skipCoarseGiant, strictPoolOnly, provenOn, hasRedaction, urlNoiseEmpty bool,
) string {
	pathPart := liveExact + "\x01" + liveNorm
	if autoURLDynamic && !skipCoarseGiant {
		pathPart = liveNorm
	}
	return strings.Join([]string{
		method,
		pathPart,
		amzTarget,
		boolTag(autoURLDynamic),
		boolTag(skipCoarseGiant),
		boolTag(strictPoolOnly),
		boolTag(provenOn),
		boolTag(hasRedaction),
		boolTag(urlNoiseEmpty),
	}, "\x00")
}

func httpShapeScanLimits(maxItems int) integrations.ShapeScanLimits {
	return integrations.ShapeScanLimits{
		MaxItems:   maxItems,
		MaxBytes:   maxHTTPShapeScanCachedBytes,
		MaxBuckets: maxHTTPShapeScanBuckets,
		// Leave UseStructuralOutsideRevision=false (default) so per-call
		// mock-consumption advances invalidate stale outside-pause snapshots.
		UseStructuralOutsideRevision: false,
	}
}

func acquireHTTPShapeStreamSlot(ctx context.Context, db integrations.MockMemDb) (release func(), ok bool) {
	if httpCompareBypassFastPaths.Load() || db == nil {
		return func() {}, true
	}
	return integrations.AcquireShapeScanStreamSlot(ctx, db, models.HTTP, maxHTTPShapeScanStreamConcur)
}

func acquireHTTPGiantStreamSlot(ctx context.Context, db integrations.MockMemDb) (release func(), ok bool) {
	if httpCompareBypassFastPaths.Load() || db == nil {
		return func() {}, true
	}
	return integrations.AcquireShapeScanStreamSlot(ctx, db, models.HTTP, maxHTTPGiantStreamConcur)
}

func hasAnyHTTPMockMatchingMethodPath(mocks []*models.Mock, own func(*models.Mock) bool, method, livePath string) bool {
	if len(mocks) == 0 {
		return false
	}
	normLive := normalizeExactPath(livePath)
	for _, m := range mocks {
		if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
			continue
		}
		if own != nil && !own(m) {
			continue
		}
		if string(m.Spec.HTTPReq.Method) != method {
			continue
		}
		if mp, ok := recordedURLPath(m.Spec.HTTPReq.URL); ok && normalizeExactPath(mp) == normLive {
			return true
		}
	}
	return false
}

func (h *HTTP) hasAnyUnusedHTTPMock(mockDb integrations.MockMemDb, mocks []*models.Mock) bool {
	if len(mocks) == 0 {
		return false
	}
	servedTracker := servedInReplayFor(mockDb)
	oneLoginTr := h.oneLoginCITrackerFor(mockDb)
	claims := outsidePauseClaimsFor(mockDb)
	for _, m := range mocks {
		if m != nil && !httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, m) {
			return true
		}
	}
	return false
}

// compactHomogeneousEvalSample narrows a cached homogeneous cohort sample to at
// most maxKeep unused mocks when the cohort is proven to have identical single-
// field flat JSON bodies (every mock in the cohort differs on the exact same
// single field, so evaluating 4 unused representatives matches evaluating all 32).
func (h *HTTP) compactHomogeneousEvalSample(mockDb integrations.MockMemDb, input *req, sample []*models.Mock, maxKeep int) []*models.Mock {
	if len(sample) <= maxKeep || maxKeep < 2 || input == nil {
		return sample
	}
	_, _, pairCount, ok := canonicalPlainBodyHashCount(input.body)
	if !ok || pairCount != 1 {
		return sample
	}
	servedTracker := servedInReplayFor(mockDb)
	oneLoginTr := h.oneLoginCITrackerFor(mockDb)
	claims := outsidePauseClaimsFor(mockDb)
	out := make([]*models.Mock, 0, maxKeep)
	for _, m := range sample {
		if m == nil || httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, m) {
			continue
		}
		out = append(out, m)
		if len(out) >= maxKeep {
			break
		}
	}
	if len(out) < 2 {
		return sample
	}
	return out
}

// acquireHTTPGiantHomogeneousSample fetches a bounded (<=32 mock) sample of a
// homogeneous giant HTTP write cohort ONCE per (store, snapshot, pause,
// exactWinKey) via integrations.RunSharedShapeScan. Callers MUST still verify
// via httpGiantPlainWriteBodyAbsentInHomogeneousCohort (100% complete ingest
// meta) and hasAnyUnusedHTTPMock before short-circuiting a refusal; a cut-off
// sample never proves "never recorded" on its own.
func (h *HTTP) acquireHTTPGiantHomogeneousSample(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	exactWinKey string,
	openOnly bool,
	method, livePath, host string,
	filterFn func([]*models.Mock) []*models.Mock,
) ([]*models.Mock, bool) {
	if exactWinKey == "" || mockDb == nil || httpCompareBypassFastPaths.Load() {
		return nil, false
	}
	shapeStr := strings.Join([]string{
		method,
		normalizeExactPath(livePath),
		exactWinKey,
		host,
		boolTag(provenswitch.On()),
		boolTag(httpSetMayHaveRedactedURL(mockDb)),
		boolTag(openOnly),
	}, "\x00")
	res, _, err := integrations.RunSharedShapeScan[*models.Mock](
		ctx,
		mockDb,
		integrations.ShapeScanKey{
			Kind:    models.HTTP,
			SubKind: httpShapeScanKindGiantCohort,
			Shape:   shapeStr,
		},
		httpShapeScanLimits(maxHTTPGiantHomogeneousSample),
		func(bctx context.Context, emit func(*models.Mock, int64) bool) error {
			// maxHTTPGiantHomogeneousSample (32) <= maxHTTPGiantStreamChunk (512),
			// so mergeHTTPGiantChunks never acquires a nested stream slot inside
			// RunSharedShapeScan.
			return mergeHTTPGiantChunksCtx(bctx, mockDb, nil, []string{exactWinKey}, maxHTTPGiantHomogeneousSample, func(raw []*models.Mock) bool {
				if bctx != nil && bctx.Err() != nil {
					return false
				}
				ch := raw
				if filterFn != nil {
					ch = filterFn(raw)
				}
				for _, m := range ch {
					if m == nil {
						continue
					}
					if !emit(m, integrations.ApproxMockBytes(m)) {
						return false
					}
				}
				return true
			})
		},
	)
	if err != nil || (ctx != nil && ctx.Err() != nil) || len(res.Items) == 0 {
		return nil, false
	}
	return res.Items, true
}

// tryGiantHomogeneousGapWriteRefusal evaluates a never-recorded plain write on
// a 100%-complete homogeneous giant cohort using the exact memory-path pause
// judge (filterOutsideChangedWriteCandidatesWithPause + receipt/Rule A checks)
// over a singleflight bounded sample.
func (h *HTTP) tryGiantHomogeneousGapWriteRefusal(
	ctx context.Context,
	input *req,
	live destination,
	mockDb integrations.MockMemDb,
	exactWinKey string,
	openOnly bool,
	sameHostOnly bool,
	sawOtherHost *bool,
	headerNoise map[string][]string,
	userBodyNoise map[string][]string,
	urlNoise []string,
	filterChunk func(raw []*models.Mock, sameHostOnly bool, sawOtherHost *bool) []*models.Mock,
) (refused bool, err error) {
	hostKey := ""
	if sameHostOnly {
		hostKey = live.key
		if hostKey == "" {
			hostKey = live.host
		}
	}
	sample, ok := h.acquireHTTPGiantHomogeneousSample(
		ctx, mockDb, exactWinKey, openOnly, input.method, input.url.Path, hostKey,
		func(raw []*models.Mock) []*models.Mock {
			return filterChunk(raw, sameHostOnly, sawOtherHost)
		},
	)
	if !ok || len(sample) < 2 || !h.hasAnyUnusedHTTPMock(mockDb, sample) {
		return false, nil
	}
	evalSample := h.compactHomogeneousEvalSample(mockDb, input, sample, 4)
	sm, mErr := h.SchemaMatch(ctx, input, evalSample, headerNoise, urlNoise, false)
	if mErr != nil {
		return false, mErr
	}
	if len(sm) < 2 || isHTTPShapeDataFreeFromAnswers(input, sm) {
		return false, nil
	}
	windows, _ := mockDb.(integrations.TestWindows)
	pools, _ := mockDb.(integrations.PoolMembership)
	owner, _ := mockDb.(integrations.TestOwnership)
	servedTracker := servedInReplayFor(mockDb)
	oneLoginTr := h.oneLoginCITrackerFor(mockDb)
	claims := outsidePauseClaimsFor(mockDb)
	hasEligibleUnusedOutside := false
	for _, m := range sm {
		if m == nil || httpIsOutsideWriteMockUsed(mockDb, servedTracker, oneLoginTr, claims, m) {
			continue
		}
		if !outsideMockBelongsToNoTest(m, owner, pools, windows) {
			continue
		}
		if bm, bErr := h.PerformBodyMatch(ctx, []*models.Mock{m}, input.body); bErr == nil && len(bm) > 0 {
			hasEligibleUnusedOutside = true
			break
		}
	}
	if !hasEligibleUnusedOutside {
		return false, nil
	}
	strictN := h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
	kept, hardRefuse := h.filterOutsideChangedWriteCandidatesWithPause(ctx, input, live, mockDb, strictN, sm, nil, false)
	if len(kept) > 0 {
		return false, nil
	}
	singlePause := httpCohortSpansSinglePause(mockDb, httpCohortMetaOf(mockDb, httpCoarseKeyFromWindowKey(exactWinKey)))
	if hardRefuse {
		if singlePause {
			return true, nil
		}
		return false, nil
	}
	if !singlePause && !isOutsideCallInGap(mockDb) {
		return false, nil
	}
	if r := h.selectOutsideChangedWriteReceiptFallback(ctx, input, live, mockDb, strictN, sm); r != nil {
		return false, nil
	}
	if p := h.selectOutsideRuleASecondLook(ctx, input, live, mockDb, strictN, sm, userBodyNoise); p != nil {
		return false, nil
	}
	return true, nil
}
