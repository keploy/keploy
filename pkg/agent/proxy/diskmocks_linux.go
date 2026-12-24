//go:build linux

package proxy

import "golang.org/x/sys/unix"

// pageCacheEvictStep batches best-effort async writeback and lagging eviction
// once the spill file exceeds d.pageCacheSoftCap (e.g. half the container
// memory limit).
const pageCacheEvictStep int64 = 32 << 20

// noteFileWrittenLocked initiates best-effort non-blocking writeback and
// lagging page-cache eviction on Linux ONLY once written file bytes exceed
// d.pageCacheSoftCap. Smaller sets stay warm in the Linux page cache for
// zero-overhead serve latency, while multi-hundred-MiB spills in small
// containers avoid cgroup direct-reclaim stalls. Caller holds d.mu.
func (d *DiskMocks) noteFileWrittenLocked(fileOff, length int64) {
	if d.f == nil || length <= 0 || d.pageCacheSoftCap <= 0 {
		return
	}
	endOff := fileOff + length
	if endOff <= d.pageCacheSoftCap || endOff-d.pageCacheSyncedOff < pageCacheEvictStep {
		return
	}
	rawConn, err := d.f.SyscallConn()
	if err != nil {
		return
	}
	curOff := d.pageCacheSyncedOff
	curLen := endOff - curOff
	_ = rawConn.Control(func(fd uintptr) {
		_ = unix.SyncFileRange(int(fd), curOff, curLen, unix.SYNC_FILE_RANGE_WRITE)
		d.pageCacheSyncedOff = endOff

		if evictEnd := endOff - d.pageCacheSoftCap; evictEnd > d.pageCacheEvictedOff {
			prevOff := d.pageCacheEvictedOff
			_ = unix.Fadvise(int(fd), prevOff, evictEnd-prevOff, unix.FADV_DONTNEED)
			d.pageCacheEvictedOff = evictEnd
		}
	})
}
