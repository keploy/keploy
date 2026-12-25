//go:build !windows && !linux

package reportdb

import "os"

// openSpillFile creates a 0600 temporary file in os.TempDir() ($TMPDIR) and
// unlinks it immediately while keeping the open file descriptor. That way an
// abrupt process exit (SIGKILL, OOM kill) never leaves test payloads behind on
// disk, while the descriptor remains readable and writable until Close.
func openSpillFile(_ string) (*os.File, string, error) {
	f, err := os.CreateTemp("", "keploy-report-results-*.spill")
	if err != nil {
		return nil, "", err
	}
	if err := os.Remove(f.Name()); err != nil {
		_ = f.Close()
		return nil, "", err
	}
	return f, "", nil
}

func checkSpillFileFreeSpace(_ *os.File, _, _ int64, _ *int64) error { return nil }

func paceSpillPageCache(_ *os.File, _ int64, _, _ *int64) {}

func evictSpillReadPages(_ *os.File, _ int64, _ *int64, _ bool) {}

func adviseSpillReadStart(_ *os.File, _ int64, _ *int64) {}

func adviseSpillReadAhead(_ *os.File, _, _ int64, _ *int64) {}
