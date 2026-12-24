//go:build windows

package reportdb

import "os"

// openSpillFile creates a temporary file in os.TempDir() (%TEMP%) and returns
// its path so Close removes it after closing the handle (Windows cannot unlink
// an open file).
func openSpillFile() (*os.File, string, error) {
	f, err := os.CreateTemp("", "keploy-report-results-*.spill")
	if err != nil {
		return nil, "", err
	}
	return f, f.Name(), nil
}
