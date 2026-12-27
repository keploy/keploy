package http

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
