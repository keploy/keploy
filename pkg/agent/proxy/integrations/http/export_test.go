package http

// SetCompareBypassFastPathsForTest toggles the fast-vs-full comparison switch
// so differential tests can run the exact same call through both the full
// un-shortcutted path and the fast indexed/cached path.
func SetCompareBypassFastPathsForTest(bypass bool) {
	httpCompareBypassFastPaths.Store(bypass)
}

// StrictVisitCountForTest returns the monotonic strictVisits counter for
// external http_test verification.
func StrictVisitCountForTest() int64 {
	return strictVisits.Load()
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
