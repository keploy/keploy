package http

import (
	"context"
	"errors"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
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

var errIncompleteHTTPShapeScan = errors.New("incomplete HTTP shape scan")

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
