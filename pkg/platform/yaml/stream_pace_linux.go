//go:build linux

package yaml

import (
	"os"

	"golang.org/x/sys/unix"
)

const streamPaceStepBytes int64 = 64 << 20

// paceStreamOutputFile initiates non-blocking writeback on each completed
// streamPaceStepBytes chunk during large streaming file writes (such as
// multi-hundred-MiB test reports) and drops already-clean pages behind a
// one-chunk trailing window. Using 64 MiB steps keeps ext4/xfs allocation
// contiguous while bounding cgroup page-cache growth before tmpFile.Sync().
func paceStreamOutputFile(f *os.File, writtenEnd int64, pacedOff *int64) {
	if f == nil || pacedOff == nil || writtenEnd-*pacedOff < streamPaceStepBytes {
		return
	}
	prev := *pacedOff
	length := writtenEnd - prev
	drainEnd := writtenEnd - streamPaceStepBytes
	drainStart := prev - streamPaceStepBytes
	if drainStart < 0 {
		drainStart = 0
	}
	rawConn, err := f.SyscallConn()
	if err != nil {
		return
	}
	_ = rawConn.Control(func(fd uintptr) {
		_ = unix.SyncFileRange(int(fd), prev, length, unix.SYNC_FILE_RANGE_WRITE)
		if drainEnd > drainStart {
			_ = unix.Fadvise(int(fd), drainStart, drainEnd-drainStart, unix.FADV_DONTNEED)
		}
	})
	*pacedOff = writtenEnd
}

// dropStreamOutputPages evicts clean page-cache pages of a large freshly
// synced output file so it does not linger in the container cgroup cache.
func dropStreamOutputPages(f *os.File, writtenEnd int64) {
	if f == nil || writtenEnd < streamPaceStepBytes {
		return
	}
	rawConn, err := f.SyscallConn()
	if err != nil {
		return
	}
	_ = rawConn.Control(func(fd uintptr) {
		_ = unix.Fadvise(int(fd), 0, writtenEnd, unix.FADV_DONTNEED)
	})
}
