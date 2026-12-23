//go:build !windows

package tls

import "go.uber.org/zap"

// tokenElevated: only Windows tokens are read; rows swap it (tokenElevatedFn).
func tokenElevated() bool { return false }

// rootStoreCerts has no Windows store to read here: the legacy CA sweep
// of the Windows stores does nothing off Windows, and rows swap it
// (rootStoreCertsFn).
func rootStoreCerts(winRootStore) ([][]byte, error) { return nil, errNoWindowsStore }

// rootStoreDelete: the same, for a removal (rootStoreDeleteFn).
func rootStoreDelete(winRootStore, []byte) (bool, error) { return false, errNoWindowsStore }

// readWindowsStoreSnapshot returns a disabled snapshot off Windows so
// buildTrustBundle runs the Unix disk-bundle and embedded-fallback path
// unchanged.
func readWindowsStoreSnapshot(*zap.Logger) winStoreSnapshot { return winStoreSnapshot{} }

// resetWinStoreCacheForTest resets the one-per-process summary log gate in
// tests.
func resetWinStoreCacheForTest() {
	winStoreSummaryLogged.Store(false)
}
