//go:build linux

package proxy

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

const (
	// diskMocksMinFreeSpaceBytes is the minimum available disk space floor
	// required before creating or continuing to write an on-disk mock spill
	// file so spilling never exhausts the filesystem.
	diskMocksMinFreeSpaceBytes int64 = 64 << 20

	// diskMocksFreeSpaceCheckStep throttles mid-stream fstatfs free-space
	// checks to once per 4 MiB written so steady-state writes pay negligible
	// syscall overhead.
	diskMocksFreeSpaceCheckStep int64 = 4 << 20

	// pageCacheWritebackStep starts non-blocking async writeback every 8 MiB
	// from byte 0 when running inside a memory-limited Linux container so
	// dirty pages stream out continuously instead of piling up until direct
	// reclaim stalls on disk I/O.
	pageCacheWritebackStep int64 = 8 << 20

	// pageCacheHotTail keeps the newest 32 MiB of spill file pages resident in
	// the Linux page cache when evicting older ranges.
	pageCacheHotTail int64 = 32 << 20

	// pageCacheEvictRetryBacktrack re-hints up to 64 MiB before the prior
	// evicted offset on FADV_DONTNEED so pages that were still under async
	// writeback during an earlier call are dropped once writeback completes.
	pageCacheEvictRetryBacktrack int64 = 64 << 20

	// pageCacheEvictNum / pageCacheEvictDen sets the combined resident + file
	// page threshold (75% of the container memory limit) above which
	// already-written-out pages are hinted with FADV_DONTNEED.
	pageCacheEvictNum int64 = 3
	pageCacheEvictDen int64 = 4
)

var (
	linuxPageSize = int64(os.Getpagesize())

	cgroupMemCurOnce sync.Once
	cgroupMemCurPath string

	diskMocksStatfsHookMu   sync.RWMutex
	diskMocksStatfsDirHook  func(dir string) (isTmpfs bool, availBytes int64, ok bool)
	diskMocksStatfsFileHook func(f *os.File) (availBytes int64, ok bool)
)

// SetDiskMocksStatfsForTest overrides Linux statfs/fstatfs checks for unit
// tests (simulating tmpfs temp dirs and low free-space floors) and returns a
// restore function.
func SetDiskMocksStatfsForTest(
	dirFn func(dir string) (isTmpfs bool, availBytes int64, ok bool),
	fileFn func(f *os.File) (availBytes int64, ok bool),
) func() {
	diskMocksStatfsHookMu.Lock()
	prevDir, prevFile := diskMocksStatfsDirHook, diskMocksStatfsFileHook
	diskMocksStatfsDirHook, diskMocksStatfsFileHook = dirFn, fileFn
	diskMocksStatfsHookMu.Unlock()
	return func() {
		diskMocksStatfsHookMu.Lock()
		diskMocksStatfsDirHook, diskMocksStatfsFileHook = prevDir, prevFile
		diskMocksStatfsHookMu.Unlock()
	}
}

func statfsAvailBytes(bavail uint64, bsize int64) int64 {
	if bsize <= 0 || bavail == 0 {
		return 0
	}
	ub := uint64(bsize)
	if bavail > uint64(math.MaxInt64)/ub {
		return math.MaxInt64
	}
	return int64(bavail * ub)
}

func statfsDirInfo(dir string) (isTmpfs bool, availBytes int64, ok bool) {
	diskMocksStatfsHookMu.RLock()
	hook := diskMocksStatfsDirHook
	diskMocksStatfsHookMu.RUnlock()
	if hook != nil {
		return hook(dir)
	}
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return false, 0, false
	}
	return st.Type == unix.TMPFS_MAGIC || st.Type == unix.RAMFS_MAGIC, statfsAvailBytes(st.Bavail, int64(st.Bsize)), true
}

func statfsFileAvail(f *os.File) (availBytes int64, ok bool) {
	diskMocksStatfsHookMu.RLock()
	hook := diskMocksStatfsFileHook
	diskMocksStatfsHookMu.RUnlock()
	if hook != nil {
		return hook(f)
	}
	if f == nil {
		return 0, false
	}
	rawConn, err := f.SyscallConn()
	if err != nil {
		return 0, false
	}
	var st unix.Statfs_t
	var serr error
	if ctrlErr := rawConn.Control(func(fd uintptr) {
		serr = unix.Fstatfs(int(fd), &st)
	}); ctrlErr != nil || serr != nil {
		return 0, false
	}
	return statfsAvailBytes(st.Bavail, int64(st.Bsize)), true
}

func isWritableRealDiskDir(dir string) (isTmpfs bool, lowSpace bool, ok bool) {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false, false, false
	}
	tmpfs, avail, statOK := statfsDirInfo(dir)
	if !statOK {
		return false, false, false
	}
	if tmpfs {
		return true, false, false
	}
	if avail < diskMocksMinFreeSpaceBytes {
		return false, true, false
	}
	return false, false, true
}

// CreateRealDiskTempFile creates a temporary file matching pattern in a
// disk-backed directory that is NOT on tmpfs and has at least
// diskMocksMinFreeSpaceBytes (64 MiB) free. If os.TempDir() is on tmpfs
// (memory-backed), it tries disk-backed fallbacks (/var/tmp, then current
// working directory) and skips unwritable fallback directories; if no real-disk
// directory with sufficient free space is available, it returns
// ErrDiskMocksTmpfsUnavailable or ErrDiskMocksLowDiskSpace so callers keep
// mocks in memory rather than spilling into RAM-backed tmpfs or filling a disk.
func CreateRealDiskTempFile(pattern string) (*os.File, error) {
	primary := os.TempDir()
	tmpfs, avail, statOK := statfsDirInfo(primary)
	if !statOK {
		// Let os.CreateTemp report the exact OS error (e.g. ENOTDIR/ENOENT)
		// when TMPDIR itself is broken or non-existent.
		return os.CreateTemp(primary, pattern)
	}
	if !tmpfs {
		if avail < diskMocksMinFreeSpaceBytes {
			return nil, fmt.Errorf("%w: %s has %d bytes free (floor %d bytes)", ErrDiskMocksLowDiskSpace, primary, avail, diskMocksMinFreeSpaceBytes)
		}
		return os.CreateTemp(primary, pattern)
	}
	// Primary temp dir is tmpfs: never use tmpfs as "disk"; try disk-backed fallbacks.
	sawLowSpace := false
	var lastCreateErr error
	for _, cand := range []string{"/var/tmp", "."} {
		if filepath.Clean(cand) == filepath.Clean(primary) {
			continue
		}
		cTmpfs, cLow, cOK := isWritableRealDiskDir(cand)
		if cOK {
			f, err := os.CreateTemp(cand, pattern)
			if err == nil {
				return f, nil
			}
			lastCreateErr = err
			continue
		}
		if !cTmpfs && cLow {
			sawLowSpace = true
		}
	}
	if sawLowSpace {
		return nil, fmt.Errorf("%w: tmpfs primary %s and fallback disk below %d bytes floor", ErrDiskMocksLowDiskSpace, primary, diskMocksMinFreeSpaceBytes)
	}
	if lastCreateErr != nil {
		return nil, fmt.Errorf("%w: %s is tmpfs (fallback create failed: %v)", ErrDiskMocksTmpfsUnavailable, primary, lastCreateErr)
	}
	return nil, fmt.Errorf("%w: %s is tmpfs", ErrDiskMocksTmpfsUnavailable, primary)
}

func (d *DiskMocks) checkDiskFreeSpaceLocked(fileOff, writeLen int64) error {
	if d.f == nil || writeLen <= 0 {
		return nil
	}
	endOff := fileOff + writeLen
	if d.freeSpaceCheckedOff > 0 && endOff-d.freeSpaceCheckedOff < diskMocksFreeSpaceCheckStep {
		return nil
	}
	avail, ok := statfsFileAvail(d.f)
	if !ok {
		return nil
	}
	if avail-writeLen < diskMocksMinFreeSpaceBytes {
		return fmt.Errorf("%w: %d bytes available after write (floor %d bytes)", ErrDiskMocksLowDiskSpace, avail-writeLen, diskMocksMinFreeSpaceBytes)
	}
	d.freeSpaceCheckedOff = endOff
	return nil
}

func resolveCgroupMemoryCurrentPath() string {
	cgroupMemCurOnce.Do(func() {
		if raw, err := os.ReadFile("/proc/self/cgroup"); err == nil {
			var v1MemRel string
			for _, line := range strings.Split(string(raw), "\n") {
				if strings.HasPrefix(line, "0::") {
					rel := strings.TrimSpace(strings.TrimPrefix(line, "0::"))
					cand := filepath.Join("/sys/fs/cgroup", rel, "memory.current")
					if _, serr := os.Stat(cand); serr == nil {
						cgroupMemCurPath = cand
						return
					}
				} else if parts := strings.SplitN(line, ":", 3); len(parts) == 3 {
					for _, sub := range strings.Split(parts[1], ",") {
						if sub == "memory" {
							v1MemRel = strings.TrimSpace(parts[2])
						}
					}
				}
			}
			if v1MemRel != "" {
				cand := filepath.Join("/sys/fs/cgroup/memory", v1MemRel, "memory.usage_in_bytes")
				if _, serr := os.Stat(cand); serr == nil {
					cgroupMemCurPath = cand
					return
				}
			}
		}
		for _, cand := range []string{
			"/sys/fs/cgroup/memory.current",
			"/sys/fs/cgroup/memory/memory.usage_in_bytes",
		} {
			if _, serr := os.Stat(cand); serr == nil {
				cgroupMemCurPath = cand
				return
			}
		}
	})
	return cgroupMemCurPath
}

// containerMemoryCurrentBytes reads the live cgroup memory usage (anon + file
// page cache combined) directly from the kernel. Returns (bytes, true) when
// available, or (0, false) outside a readable cgroup.
func containerMemoryCurrentBytes() (int64, bool) {
	p := resolveCgroupMemoryCurrentPath()
	if p == "" {
		return 0, false
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil || v <= 0 {
		return 0, false
	}
	return v, true
}

// processRSSBytes returns the current process resident set size from
// /proc/self/statm as a fallback when cgroup memory.current is unavailable.
func processRSSBytes(fallbackBytes int64) int64 {
	raw, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return fallbackBytes
	}
	fields := strings.Fields(string(raw))
	if len(fields) < 2 {
		return fallbackBytes
	}
	rssPages, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || rssPages <= 0 {
		return fallbackBytes
	}
	ps := linuxPageSize
	if ps <= 0 {
		ps = 4096
	}
	return rssPages * ps
}

type pageCacheHintPlan struct {
	syncStart     int64
	syncLen       int64
	evictStart    int64
	evictLen      int64
	newEvictedOff int64
}

// planPageCacheHints decides non-blocking writeback and page-cache eviction
// ranges for a spill file write ending at endOff inside a container limited to
// containerLimit bytes. totalMemBytes is the combined resident + file page
// memory currently used in the container.
func planPageCacheHints(endOff, prevSynced, prevEvicted, containerLimit, totalMemBytes int64) pageCacheHintPlan {
	if containerLimit <= 0 || endOff <= 0 || endOff-prevSynced < pageCacheWritebackStep {
		return pageCacheHintPlan{}
	}
	plan := pageCacheHintPlan{
		syncStart:     prevSynced,
		syncLen:       endOff - prevSynced,
		newEvictedOff: prevEvicted,
	}

	evictTrigger := (containerLimit / pageCacheEvictDen) * pageCacheEvictNum
	if totalMemBytes <= evictTrigger {
		return plan
	}

	excess := totalMemBytes - evictTrigger
	// Evict only ranges already submitted to SYNC_FILE_RANGE_WRITE in a prior
	// step, while keeping at least the newest pageCacheHotTail (32 MiB) hot.
	maxEvictEnd := endOff - pageCacheHotTail
	if prevSynced < maxEvictEnd {
		maxEvictEnd = prevSynced
	}
	if maxEvictEnd <= 0 {
		return plan
	}
	var evictEnd int64
	if prevEvicted >= maxEvictEnd || excess > maxEvictEnd-prevEvicted {
		evictEnd = maxEvictEnd
	} else {
		evictEnd = prevEvicted + excess
	}
	// Align down to OS page boundary (at least 4 KiB) for FADV_DONTNEED.
	align := linuxPageSize
	if align < 4096 || (align&(align-1)) != 0 {
		align = 4096
	}
	evictEnd &^= align - 1
	if evictEnd <= 0 {
		return plan
	}
	// Re-cover a bounded window before prevEvicted so pages that were still
	// under async writeback on the prior FADV_DONTNEED call get dropped once
	// writeback finishes; already-evicted holes are a fast kernel no-op.
	evictStart := prevEvicted - pageCacheEvictRetryBacktrack
	if evictStart < 0 {
		evictStart = 0
	}
	if evictEnd > evictStart {
		plan.evictStart = evictStart
		plan.evictLen = evictEnd - evictStart
		if evictEnd > plan.newEvictedOff {
			plan.newEvictedOff = evictEnd
		}
	}
	return plan
}

// noteFileWrittenLocked starts best-effort non-blocking writeback from the
// first 8 MiB written inside a memory-limited Linux container and evicts older
// already-written-out ranges (keeping the newest 32 MiB hot) once container
// resident + file memory passes 75% of the container limit. Never calls fsync
// or blocking sync flags. Caller holds d.mu.
func (d *DiskMocks) noteFileWrittenLocked(fileOff, length int64) {
	if d.f == nil || length <= 0 || d.pageCacheContainerLimit <= 0 {
		return
	}
	endOff := fileOff + length
	if endOff-d.pageCacheSyncedOff < pageCacheWritebackStep {
		return
	}
	totalMem, ok := containerMemoryCurrentBytes()
	if !ok {
		unEvicted := endOff - d.pageCacheEvictedOff
		if unEvicted < 0 {
			unEvicted = 0
		}
		totalMem = processRSSBytes(d.memEnd+d.budget) + unEvicted
	}
	plan := planPageCacheHints(endOff, d.pageCacheSyncedOff, d.pageCacheEvictedOff, d.pageCacheContainerLimit, totalMem)
	if plan.syncLen <= 0 && plan.evictLen <= 0 {
		return
	}
	rawConn, err := d.f.SyscallConn()
	if err != nil {
		return
	}
	_ = rawConn.Control(func(fd uintptr) {
		if plan.syncLen > 0 {
			_ = unix.SyncFileRange(int(fd), plan.syncStart, plan.syncLen, unix.SYNC_FILE_RANGE_WRITE)
			d.pageCacheSyncedOff = plan.syncStart + plan.syncLen
		}
		if plan.evictLen > 0 {
			_ = unix.Fadvise(int(fd), plan.evictStart, plan.evictLen, unix.FADV_DONTNEED)
			d.pageCacheEvictedOff = plan.newEvictedOff
		}
	})
}
