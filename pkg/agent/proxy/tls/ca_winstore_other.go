//go:build !windows

package tls

// tokenElevated: only Windows tokens are read; rows swap it (tokenElevatedFn).
func tokenElevated() bool { return false }

// rootStoreCerts has no Windows store to read here: the legacy CA sweep
// of the Windows stores does nothing off Windows, and rows swap it
// (rootStoreCertsFn).
func rootStoreCerts(winRootStore) ([][]byte, error) { return nil, errNoWindowsStore }

// rootStoreDelete: the same, for a removal (rootStoreDeleteFn).
func rootStoreDelete(winRootStore, []byte) (bool, error) { return false, errNoWindowsStore }
