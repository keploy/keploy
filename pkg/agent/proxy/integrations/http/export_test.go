package http

import "go.keploy.io/server/v3/pkg/agent/proxy/integrations"

// SetCompareBypassFastPathsForTest toggles the fast-vs-full comparison switch
// so differential tests can run the exact same call through both the full
// un-shortcutted path and the fast indexed/cached path.
func SetCompareBypassFastPathsForTest(bypass bool) {
	httpCompareBypassFastPaths.Store(bypass)
}

// IsRaceOnForTest reports whether the test binary was built with -race.
func IsRaceOnForTest() bool {
	return raceOn
}

// StrictVisitCountForTest returns the monotonic strictVisits counter for
// external http_test verification.
func StrictVisitCountForTest() int64 {
	return strictVisits.Load()
}

// SetAfterOwnedExactPeekForTest installs an optional synchronization hook
// fired right after peekNextOwnedExact and before fit checks.
func SetAfterOwnedExactPeekForTest(fn func(pos int)) {
	if fn == nil {
		testAfterOwnedExactPeek.Store(nil)
		return
	}
	testAfterOwnedExactPeek.Store(&fn)
}

// SetBeforeOwnedExactClaimForTest installs an optional synchronization hook
// fired after fit checks pass and right before claimOwnedInFlight.
func SetBeforeOwnedExactClaimForTest(fn func(pos int)) {
	if fn == nil {
		testBeforeOwnedExactClaim.Store(nil)
		return
	}
	testBeforeOwnedExactClaim.Store(&fn)
}

// OwnedExactFastHitsForTest returns how many calls were served by
// tryPickOwnedExactUnbeatable.
func OwnedExactFastHitsForTest() int64 {
	return ownedExactFastHits.Load()
}

// HTTPArrayRouteIndexStatsForTest returns cumulative build, hit, and miss counts
// for the HTTP/1.1 array route index.
func HTTPArrayRouteIndexStatsForTest() (builds, hits, misses int64) {
	return httpArrayRouteIndexBuilds.Load(), httpArrayRouteIndexHits.Load(), httpArrayRouteIndexMisses.Load()
}

// ResetHTTPArrayRouteIndexStatsForTest zeroes the array route index counters.
func ResetHTTPArrayRouteIndexStatsForTest() {
	httpArrayRouteIndexBuilds.Store(0)
	httpArrayRouteIndexHits.Store(0)
	httpArrayRouteIndexMisses.Store(0)
}

// HTTPArrayRouteIndexCacheLenForTest returns the number of route-index entries
// currently retained in db's cache.
func HTTPArrayRouteIndexCacheLenForTest(db integrations.MockMemDb) int {
	c := httpArrayIndexCacheFor(db)
	if c == nil {
		return 0
	}
	c.mu.Lock()
	n := len(c.entries)
	c.mu.Unlock()
	return n
}

// HTTPFallbackBodyBudgetStatsForTest returns current in-use and peak body bytes
// held under the shared 32 MiB HTTP fallback read budget.
func HTTPFallbackBodyBudgetStatsForTest() (inUse, peak int64) {
	return httpFallbackBodyBudget.stats()
}

// ResetHTTPFallbackBodyBudgetPeakForTest resets the peak watermark of the
// shared HTTP fallback body read budget.
func ResetHTTPFallbackBodyBudgetPeakForTest() {
	httpFallbackBodyBudget.resetPeak()
}

// PruneHTTPArrayRouteIndexCacheForTest simulates inserting a synthetic entry at
// the given structural epoch so unit tests can assert bounded <=2 epoch eviction.
func PruneHTTPArrayRouteIndexCacheForTest(db integrations.MockMemDb, path string, epoch uint64) int {
	c := httpArrayIndexCacheFor(db)
	if c == nil {
		return 0
	}
	c.mu.Lock()
	c.pruneEpochsLocked(epoch)
	k := httpArrayRouteKey{method: "POST", path: path, epoch: epoch}
	c.entries[k] = &httpArrayRouteBuildEntry{done: make(chan struct{}), idx: &httpArrayRouteIndex{}}
	close(c.entries[k].done)
	n := len(c.entries)
	c.mu.Unlock()
	return n
}
