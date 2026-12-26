//go:build !linux

package proxy

import "os"

// CreateRealDiskTempFile creates a temporary file in os.TempDir() on non-Linux platforms.
func CreateRealDiskTempFile(pattern string) (*os.File, error) {
	return os.CreateTemp("", pattern)
}

// CreateRealDiskTempFileNoFloor creates a temporary file in os.TempDir() on non-Linux platforms.
func CreateRealDiskTempFileNoFloor(pattern string) (*os.File, error) {
	return os.CreateTemp("", pattern)
}

func (d *DiskMocks) checkDiskFreeSpaceLocked(_, _ int64) error { return nil }

func (d *DiskMocks) noteFileWrittenLocked(fileOff, length int64) {}

func containerMemorySampleBytes() (totalBytes, workingSetBytes int64, ok bool) {
	return 0, 0, false
}
