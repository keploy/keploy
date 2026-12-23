package mock

import "testing"

// setPerTestModeForTest toggles per-test judged mode (recordsJudged +
// replaysJudged) for the duration of t, replacing v3.8.9's t.Setenv(KEPLOY_PROVEN, ...)
// without any environment off-switch.
func setPerTestModeForTest(t *testing.T, on bool) {
	t.Helper()
	prevRec := recordsJudged.Swap(false)
	prevRep := replaysJudged.Swap(on)
	t.Cleanup(func() {
		recordsJudged.Store(prevRec)
		replaysJudged.Store(prevRep)
	})
}

func isPerTestModeForTest() bool {
	return recordsJudged.Load() || replaysJudged.Load()
}
