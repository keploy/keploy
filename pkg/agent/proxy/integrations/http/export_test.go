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
