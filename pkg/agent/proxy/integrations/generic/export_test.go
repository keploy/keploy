package generic

import (
	"context"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// FuzzyMatchForTest exposes fuzzyMatch to package generic_test so tests can
// exercise real proxy.MockManager (avoiding an import cycle in package generic).
func FuzzyMatchForTest(ctx context.Context, logger *zap.Logger, reqBuff [][]byte, mockDb integrations.MockMemDb) (bool, []models.Payload, error) {
	return fuzzyMatch(ctx, logger, reqBuff, mockDb)
}

func FindDynamicValMatchIndexWithOptsForTest(ctx context.Context, tcsMocks []*models.Mock, reqBuffs [][]byte, baseOpts dynamicval.Options) int {
	return findDynamicValMatchOutcomeWithOpts(ctx, tcsMocks, reqBuffs, nil, baseOpts, zap.NewNop()).index
}

// OutsideCacheBuildsForTest returns the number of outside-pool index builds
// performed for db so tests can assert revision-keyed caching.
func OutsideCacheBuildsForTest(db integrations.MockMemDb) int64 {
	return genericOutsideCacheBuilds(db)
}

// OutsideCacheRetainedForTest returns the number of retained cache entries
// (snapshots + used/deleted/promoted markers) held in the per-set outside
// cache so tests can verify WhenRestaged drops the cache on restage and Close.
func OutsideCacheRetainedForTest(db integrations.MockMemDb) int {
	return genericOutsideCacheRetained(db)
}

// DynamicEchoBoundCountForTest reports the number of currently retained echo
// bindings in the per-set generic dynamicval cache without re-arming it, so
// tests can verify WhenRestaged drops the cache immediately upon restaging.
func DynamicEchoBoundCountForTest(db integrations.MockMemDb) int {
	if db == nil {
		return 0
	}
	kept, ok := integrations.Keep(db, genericDynamicEchoSlot{}, func() any {
		return &genericDynamicEchoState{}
	})
	if !ok {
		return 0
	}
	return kept.(*genericDynamicEchoState).boundCount()
}

// DynamicParsedCacheCountForTest reports the number of cached compiled
// candidate payloads retained in the per-set generic dynamicval cache.
func DynamicParsedCacheCountForTest(db integrations.MockMemDb) int {
	if db == nil {
		return 0
	}
	kept, ok := integrations.Keep(db, genericDynamicEchoSlot{}, func() any {
		return &genericDynamicEchoState{}
	})
	if !ok {
		return 0
	}
	return kept.(*genericDynamicEchoState).parsedCount()
}

// ResetDynamicLiveJSONDecodeCountForTest zeroes the live JSON decode counter
// used by scale tests to verify live payloads are decoded at most once per call.
func ResetDynamicLiveJSONDecodeCountForTest() {
	genericDynamicLiveJSONDecodeCount.Store(0)
}

// DynamicLiveJSONDecodeCountForTest returns the number of live JSON decodes
// performed since the last reset.
func DynamicLiveJSONDecodeCountForTest() int64 {
	return genericDynamicLiveJSONDecodeCount.Load()
}

// ResetStagedSnapCountersForTest zeroes the staged snapshot hit and leaf-index
// build counters so tests can prove they exercised the staged path and leaf index.
func ResetStagedSnapCountersForTest() {
	genericStagedSnapHits.Store(0)
	genericStagedOwnLeafBuilds.Store(0)
}

// StagedSnapHitsForTest returns the number of staged snapshot hits since reset.
func StagedSnapHitsForTest() int64 {
	return genericStagedSnapHits.Load()
}

// StagedOwnLeafBuildsForTest returns the number of staged own-leaf index builds
// since reset.
func StagedOwnLeafBuildsForTest() int64 {
	return genericStagedOwnLeafBuilds.Load()
}

// FindBinaryMatchForTest exposes the released fuzzy binary matcher for
// apples-to-apples A/B timing comparisons against exact+dynamicval matching.
func FindBinaryMatchForTest(tcsMocks []*models.Mock, reqBuffs [][]byte, mxSim float64) int {
	return findBinaryMatch(tcsMocks, reqBuffs, mxSim)
}

// MatchBipartiteForTest exposes matchBipartiteOutcomes directly so unit tests
// can exercise pair-check budget, DFS-step budget, immediate left/right
// partnerless refusal, and mid-flight cancellation without outer array caps.
func MatchBipartiteForTest(
	nR, nL int,
	pairFn func(ri, lj int) (matched bool, dynDiffs int),
	canceled func() bool,
) bool {
	_, _, st := matchBipartiteOutcomes(nR, nL, func(ri, lj int) genericBipartiteOutcome {
		m, d := pairFn(ri, lj)
		return genericBipartiteOutcome{matched: m, dynDiffs: d}
	}, canceled, nil)
	return st == bipartiteMatched
}

// JudgeGenericPairForTest runs the closed-list generic verdict judge on a
// recorded/live byte pair and returns (kind, reason, place) where kind is
// "same", "app_made", "unclear", or "different". Every "different" verdict is
// guaranteed to carry a non-empty closed-list reason and place.
func JudgeGenericPairForTest(ctx context.Context, recRaw, liveRaw []byte, opts dynamicval.Options) (kind, reason, place string) {
	v := judgeGenericPair(ctx, recRaw, liveRaw, opts)
	return v.kind.String(), string(v.reason), v.place
}

// GenericOutsideWriteShapeForTest exposes genericOutsideWriteShape so unit
// tests verify that no raw payload bytes, topics, or destinations leak into
// Info-level outside-write notices.
func GenericOutsideWriteShapeForTest(reqBuff [][]byte) string {
	return genericOutsideWriteShape(reqBuff)
}

// SetGenericDynamicTotalNodesLimitForTest overrides genericDynamicTotalNodesLimit
// for unit tests verifying fail-closed behavior at the work-limit cap.
func SetGenericDynamicTotalNodesLimitForTest(limit int) func() {
	prev := genericDynamicTotalNodesLimit
	genericDynamicTotalNodesLimit = limit
	return func() { genericDynamicTotalNodesLimit = prev }
}

// ReleasedOutsideMatchForTest runs the read-only the released version outside selection
// oracle (exact -> 0.9 filtered -> exact -> 0.4 unfiltered) without consuming
// any recording or mutating state.
func ReleasedOutsideMatchForTest(filtered, unfiltered []*models.Mock, reqBuff [][]byte) bool {
	if len(filtered) > 0 {
		if idx, _ := findExactMatchOutcome(filtered, reqBuff, false); idx != -1 {
			return true
		}
		if findBinaryMatch(filtered, reqBuff, 0.9) != -1 {
			return true
		}
	}
	if len(unfiltered) > 0 {
		if idx, _ := findExactMatchOutcome(unfiltered, reqBuff, false); idx != -1 {
			return true
		}
		if findBinaryMatch(unfiltered, reqBuff, 0.4) != -1 {
			return true
		}
	}
	return false
}

// SetOutsideRuleABypassFastPathForTest toggles the outside Rule A fast-path
// bypass so differential tests can compare the optimized path against the
// un-shortcutted full scan on identical inputs.
func SetOutsideRuleABypassFastPathForTest(bypass bool) bool {
	return outsideRuleABypassFastPathForTest.Swap(bypass)
}

// SetShapeBucketBypassForTest toggles the ShapeBucketIndex fast path so unit
// tests for the fallback shared-scan paths can exercise them directly.
func SetShapeBucketBypassForTest(bypass bool) bool {
	return shapeBucketBypassForTest.Swap(bypass)
}

// SetGenericBodyKeyBypassForTest toggles the BodyKeyIndex fast path so parity
// tests can compare BodyKeyIndex ON vs OFF directly.
func SetGenericBodyKeyBypassForTest(bypass bool) bool {
	return genericBodyKeyBypassToggle.Swap(bypass)
}

// GenericMismatchReportScanCountForTest returns the cumulative number of full
// mismatch-report scans executed by scanGenericMismatchBest.
func GenericMismatchReportScanCountForTest() int64 {
	return genericMismatchReportScanCount()
}

// GenericMismatchReportCacheHitCountForTest returns the cumulative number of
// mismatch-report cache and single-flight hits served without rescanning.
func GenericMismatchReportCacheHitCountForTest() int64 {
	return genericMismatchReportCacheHitCount()
}

// GenericMismatchCacheRetainedForTest reports the retained summary entries and
// cached session pool slice length held on db for WhenRestaged leak checks.
func GenericMismatchCacheRetainedForTest(db integrations.MockMemDb) (int, int) {
	return genericMismatchCacheRetained(db)
}

// GenericMismatchShapeKeyForTest exposes genericMismatchShapeKey for unit tests.
func GenericMismatchShapeKeyForTest(reqBuffs [][]byte) string {
	return genericMismatchShapeKey(reqBuffs)
}

// ResetSharedReadScanCountersForTest zeroes the shared SQL Server read scan
// build counters so tests can verify singleflight sharing across callers.
func ResetSharedReadScanCountersForTest() {
	resetSharedReadScanCountersForTest()
}

// SharedOutsideReadBuildsForTest returns the number of sharedOutsideReadIndex
// builds performed since reset.
func SharedOutsideReadBuildsForTest() int64 {
	return sharedOutsideReadIndexBuilds.Load()
}

// SharedTDSDynBuildsForTest returns the number of sharedTDSDynIndex builds
// performed since reset.
func SharedTDSDynBuildsForTest() int64 {
	return sharedTDSDynIndexBuilds.Load()
}

// ResetCandidateVisitCounterForTest enables/disables and zeroes the per-candidate
// visit counter used by date/UUID index red-row tests.
func ResetCandidateVisitCounterForTest(enable bool) {
	resetGenericCandidateVisitsForTest(enable)
}

// CandidateVisitCountForTest returns the candidate visits observed since reset.
func CandidateVisitCountForTest() int64 {
	return genericCandidateVisitsForTest.Load()
}

// GenericShapeBucketQueryCallsForTest returns the total number of
// ShapeBucketIndex.Query calls observed across Generic and SQL Server hooks.
func GenericShapeBucketQueryCallsForTest() int64 {
	return genericShapeBucketQueryCalls.Load()
}

// GenericRefusedKeyForTest exposes genericRefusedKey for external package tests.
func GenericRefusedKeyForTest(m *models.Mock) any {
	return genericRefusedKey(m)
}

// TryGenericShapeBucketOpenReadForTest exposes tryGenericShapeBucketOpenRead
// for unit tests verifying SkipCaller and KeepUnspent semantics.
func TryGenericShapeBucketOpenReadForTest(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	liveRaw []byte,
	bgUnf []*models.Mock,
	ownUnf []*models.Mock,
	refused map[any]struct{},
	baseOpts dynamicval.Options,
	presentOnly bool,
) (handled bool, resp []models.Payload, chosen *models.Mock, shapeKey string) {
	return tryGenericShapeBucketOpenRead(ctx, mockDb, reqBuff, liveRaw, bgUnf, ownUnf, refused, baseOpts, presentOnly)
}
