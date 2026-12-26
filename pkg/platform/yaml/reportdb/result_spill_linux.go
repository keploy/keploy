//go:build linux

package reportdb

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"go.keploy.io/server/v3/pkg/agent/memoryguard"
	"golang.org/x/sys/unix"
)

const (
	// spillMinFreeFloorBytes is the minimum free-space floor (64 MiB) kept on
	// the spill filesystem on small containers; on larger disks the floor is
	// 5% of total capacity capped at spillMaxFreeFloorBytes (1 GiB).
	spillMinFreeFloorBytes int64 = 64 << 20
	spillMaxFreeFloorBytes int64 = 1 << 30
	spillFreeCheckStep     int64 = 4 << 20
	spillPageEvictStep     int64 = 8 << 20
	spillPageEvictMinBytes int64 = 128 << 20
	spillReadAheadWindow   int64 = 8 << 20
	spillReadAheadStep     int64 = 4 << 20
)

var (
	// ErrSpillTmpfsUnavailable indicates no real-disk directory (neither
	// os.TempDir nor the reports folder) was available for spilling.
	ErrSpillTmpfsUnavailable = errors.New("report spill: temp directory is memory-backed (tmpfs/ramfs) and no disk fallback is available")
	// ErrSpillLowDiskSpace indicates available disk space is below the safety
	// floor required for spilling test results.
	ErrSpillLowDiskSpace = errors.New("report spill: available disk space below safety floor")

	spillStatfsHookMu     sync.RWMutex
	spillStatfsDirHook    func(dir string) (isTmpfs bool, availBytes, totalBytes int64, ok bool)
	spillStatfsFileHook   func(f *os.File) (availBytes, totalBytes int64, ok bool)
	spillPressureHookMu   sync.RWMutex
	spillPressureHook     func() bool
	spillCgroupCurOnce    sync.Once
	spillCgroupCurPath    string
	spillCgroupLimitOnce  sync.Once
	spillCgroupLimitBytes int64
	spillCgroupLimitOK    bool
)

// SetSpillStatfsForTest overrides Linux statfs/fstatfs queries in unit tests
// and returns a restore function.
func SetSpillStatfsForTest(
	dirFn func(dir string) (isTmpfs bool, availBytes, totalBytes int64, ok bool),
	fileFn func(f *os.File) (availBytes, totalBytes int64, ok bool),
) func() {
	spillStatfsHookMu.Lock()
	prevDir, prevFile := spillStatfsDirHook, spillStatfsFileHook
	spillStatfsDirHook, spillStatfsFileHook = dirFn, fileFn
	spillStatfsHookMu.Unlock()
	return func() {
		spillStatfsHookMu.Lock()
		spillStatfsDirHook, spillStatfsFileHook = prevDir, prevFile
		spillStatfsHookMu.Unlock()
	}
}

func spillFreeSpaceFloor(totalBytes int64) int64 {
	floor := spillMinFreeFloorBytes
	if totalBytes > 0 {
		if pct := (totalBytes / 100) * 5; pct > floor {
			floor = pct
		}
		if floor > spillMaxFreeFloorBytes {
			floor = spillMaxFreeFloorBytes
		}
	}
	return floor
}

func statfsBytes(blocks uint64, bsize int64) int64 {
	if bsize <= 0 || blocks == 0 {
		return 0
	}
	maxBlocks := uint64((1<<63 - 1) / bsize)
	if blocks >= maxBlocks {
		return 1<<63 - 1
	}
	return int64(blocks) * bsize
}

func statfsDirInfo(dir string) (isTmpfs bool, availBytes, totalBytes int64, ok bool) {
	spillStatfsHookMu.RLock()
	hook := spillStatfsDirHook
	spillStatfsHookMu.RUnlock()
	if hook != nil {
		return hook(dir)
	}
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return false, 0, 0, false
	}
	isMem := int64(st.Type) == unix.TMPFS_MAGIC || uint64(uint32(st.Type)) == uint64(unix.RAMFS_MAGIC)
	return isMem, statfsBytes(st.Bavail, int64(st.Bsize)), statfsBytes(st.Blocks, int64(st.Bsize)), true
}

func statfsFileInfo(f *os.File) (availBytes, totalBytes int64, ok bool) {
	spillStatfsHookMu.RLock()
	hook := spillStatfsFileHook
	spillStatfsHookMu.RUnlock()
	if hook != nil {
		return hook(f)
	}
	if f == nil {
		return 0, 0, false
	}
	rawConn, err := f.SyscallConn()
	if err != nil {
		return 0, 0, false
	}
	var st unix.Statfs_t
	var serr error
	if ctrlErr := rawConn.Control(func(fd uintptr) {
		serr = unix.Fstatfs(int(fd), &st)
	}); ctrlErr != nil || serr != nil {
		return 0, 0, false
	}
	return statfsBytes(st.Bavail, int64(st.Bsize)), statfsBytes(st.Blocks, int64(st.Bsize)), true
}

func existingFallbackDir(reportDir string) string {
	if reportDir == "" {
		return ""
	}
	if info, err := os.Stat(reportDir); err == nil && info.IsDir() {
		return reportDir
	}
	parent := filepath.Dir(reportDir)
	if parent != "" && parent != reportDir {
		if info, err := os.Stat(parent); err == nil && info.IsDir() {
			return parent
		}
	}
	return ""
}

// openSpillFile creates a 0600 temporary file on a real disk (never on tmpfs or
// ramfs) with at least spillFreeSpaceFloor free, and unlinks it immediately so
// an abrupt exit never leaves customer bodies behind. When os.TempDir() is
// memory-backed (tmpfs/ramfs) or below the free-space floor, it falls back to
// the disk holding reportDir; if no disk-backed directory with sufficient free
// space is available, it returns an error so the caller stays in memory.
func openSpillFile(reportDir string) (*os.File, string, error) {
	primary := os.TempDir()
	tryCreateUnlinked := func(dir, pattern string) (*os.File, error) {
		f, err := os.CreateTemp(dir, pattern)
		if err != nil {
			return nil, err
		}
		if err := os.Remove(f.Name()); err != nil {
			_ = f.Close()
			return nil, err
		}
		return f, nil
	}

	tmpfs, avail, total, statOK := statfsDirInfo(primary)
	if !statOK {
		f, err := tryCreateUnlinked(primary, "keploy-report-results-*.spill")
		return f, "", err
	}
	if !tmpfs {
		floor := spillFreeSpaceFloor(total)
		if avail >= floor {
			f, err := tryCreateUnlinked(primary, "keploy-report-results-*.spill")
			return f, "", err
		}
	}

	// Primary temp dir is tmpfs/ramfs or below the free-space floor: try the
	// disk of the keploy reports folder using a hidden dot-file (unlinked
	// immediately so directory listings never see it).
	if fb := existingFallbackDir(reportDir); fb != "" && filepath.Clean(fb) != filepath.Clean(primary) {
		fbTmpfs, fbAvail, fbTotal, fbOK := statfsDirInfo(fb)
		if fbOK && !fbTmpfs {
			if fbAvail >= spillFreeSpaceFloor(fbTotal) {
				if f, err := tryCreateUnlinked(fb, ".keploy-report-results-*.spill"); err == nil {
					return f, "", nil
				}
			} else {
				return nil, "", fmt.Errorf("%w: %s has %d bytes free", ErrSpillLowDiskSpace, fb, fbAvail)
			}
		}
	}

	if tmpfs {
		return nil, "", fmt.Errorf("%w: %s is memory-backed", ErrSpillTmpfsUnavailable, primary)
	}
	return nil, "", fmt.Errorf("%w: %s has %d bytes free (floor %d bytes)", ErrSpillLowDiskSpace, primary, avail, spillFreeSpaceFloor(total))
}

func checkSpillFileFreeSpace(f *os.File, fileOff, writeLen int64, checkedOff *int64) error {
	if f == nil || writeLen <= 0 {
		return nil
	}
	endOff := fileOff + writeLen
	if checkedOff != nil && *checkedOff > 0 && endOff-*checkedOff < spillFreeCheckStep && writeLen < spillFreeCheckStep {
		return nil
	}
	avail, total, ok := statfsFileInfo(f)
	if !ok {
		return nil
	}
	floor := spillFreeSpaceFloor(total)
	if avail-writeLen < floor {
		return fmt.Errorf("%w: %d bytes remaining after write (floor %d bytes)", ErrSpillLowDiskSpace, avail-writeLen, floor)
	}
	if checkedOff != nil {
		*checkedOff = endOff
	}
	return nil
}

func resolveSpillCgroupCurrentPath() string {
	spillCgroupCurOnce.Do(func() {
		if raw, err := os.ReadFile("/proc/self/cgroup"); err == nil {
			var v1MemRel string
			for _, line := range strings.Split(string(raw), "\n") {
				if strings.HasPrefix(line, "0::") {
					rel := strings.TrimSpace(strings.TrimPrefix(line, "0::"))
					cand := filepath.Join("/sys/fs/cgroup", rel, "memory.current")
					if _, serr := os.Stat(cand); serr == nil {
						spillCgroupCurPath = cand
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
					spillCgroupCurPath = cand
					return
				}
			}
		}
		for _, cand := range []string{
			"/sys/fs/cgroup/memory.current",
			"/sys/fs/cgroup/memory/memory.usage_in_bytes",
		} {
			if _, serr := os.Stat(cand); serr == nil {
				spillCgroupCurPath = cand
				return
			}
		}
	})
	return spillCgroupCurPath
}

func resolveSpillCgroupLimit() (int64, bool) {
	if raw := strings.TrimSpace(os.Getenv(memoryguard.EnvMemoryLimitBytes)); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			return n, true
		}
	}
	spillCgroupLimitOnce.Do(func() {
		spillCgroupLimitBytes, _, spillCgroupLimitOK = memoryguard.ReadContainerMemoryLimit()
	})
	return spillCgroupLimitBytes, spillCgroupLimitOK
}

// spillCgroupPressureHigh reports whether the current container cgroup is at
// or above 75% of its memory limit, so paceSpillPageCache only blocks on
// SYNC_FILE_RANGE_WAIT_BEFORE when memory headroom is tight.
func spillCgroupPressureHigh() bool {
	spillPressureHookMu.RLock()
	hook := spillPressureHook
	spillPressureHookMu.RUnlock()
	if hook != nil {
		return hook()
	}
	limit, ok := resolveSpillCgroupLimit()
	if !ok || limit <= 0 {
		return false
	}
	curPath := resolveSpillCgroupCurrentPath()
	if curPath == "" {
		return false
	}
	raw, err := os.ReadFile(curPath)
	if err != nil {
		return false
	}
	cur, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil || cur <= 0 {
		return false
	}
	return cur >= (limit/4)*3
}

// paceSpillPageCache bounds unevicted spill-file page cache when a container is
// under memory pressure (>= 75% of its cgroup limit) or the spill file grows
// past spillPageEvictMinBytes (128 MiB). Below that size with ample headroom,
// letting the short-lived unlinked spill file stay in RAM page cache avoids
// forcing physical disk writeback and cold read-back on busy disks before the
// file is closed at set end. pressureCheckedOff throttles cgroup pressure
// checks to at most once per spillPageEvictStep without advancing evictedOff,
// so any later eviction still drains from offset 0.
func paceSpillPageCache(f *os.File, writtenEnd int64, evictedOff, pressureCheckedOff *int64) {
	if f == nil || evictedOff == nil || writtenEnd-*evictedOff < spillPageEvictStep {
		return
	}
	if writtenEnd < spillPageEvictMinBytes && pressureCheckedOff != nil && writtenEnd-*pressureCheckedOff < spillPageEvictStep {
		return
	}
	pressureHigh := spillCgroupPressureHigh()
	if pressureCheckedOff != nil {
		*pressureCheckedOff = writtenEnd
	}
	if !pressureHigh && writtenEnd < spillPageEvictMinBytes {
		return
	}
	prev := *evictedOff
	length := writtenEnd - prev
	drainEnd := writtenEnd - 2*spillPageEvictStep
	drainStart := prev - 2*spillPageEvictStep
	if drainStart < 0 {
		drainStart = 0
	}
	waitDirty := drainEnd > drainStart && pressureHigh
	rawConn, err := f.SyscallConn()
	if err != nil {
		return
	}
	_ = rawConn.Control(func(fd uintptr) {
		_ = unix.SyncFileRange(int(fd), prev, length, unix.SYNC_FILE_RANGE_WRITE)
		if drainEnd > drainStart {
			drainLen := drainEnd - drainStart
			if waitDirty {
				_ = unix.SyncFileRange(int(fd), drainStart, drainLen, unix.SYNC_FILE_RANGE_WAIT_BEFORE)
			}
			_ = unix.Fadvise(int(fd), drainStart, drainLen, unix.FADV_DONTNEED)
		}
	})
	*evictedOff = writtenEnd
}

// evictSpillReadPages drops already-read clean spill-file pages behind a
// sequential read cursor (every spillPageEvictStep bytes, or immediately when
// force is true) so reading back the spill file during InsertReport does not
// re-populate Linux page cache on top of the output report file.
func evictSpillReadPages(f *os.File, readEnd int64, evictedOff *int64, force bool) {
	if f == nil || evictedOff == nil || readEnd <= *evictedOff {
		return
	}
	if !force && readEnd-*evictedOff < spillPageEvictStep {
		return
	}
	start := *evictedOff
	length := readEnd - start
	rawConn, err := f.SyscallConn()
	if err != nil {
		return
	}
	_ = rawConn.Control(func(fd uintptr) {
		_ = unix.Fadvise(int(fd), start, length, unix.FADV_DONTNEED)
	})
	*evictedOff = readEnd
}

// adviseSpillReadStart hints sequential access and, when the spill file was
// large enough or under cgroup pressure to have had pages evicted during
// writes, prefetches the initial spillReadAheadWindow asynchronously.
func adviseSpillReadStart(f *os.File, fileSize int64, aheadOff *int64) {
	if f == nil || aheadOff == nil {
		return
	}
	if fileSize < spillPageEvictMinBytes && !spillCgroupPressureHigh() {
		*aheadOff = fileSize
		return
	}
	win := spillReadAheadWindow
	if fileSize > 0 && fileSize < win {
		win = fileSize
	}
	rawConn, err := f.SyscallConn()
	if err != nil {
		return
	}
	_ = rawConn.Control(func(fd uintptr) {
		_ = unix.Fadvise(int(fd), 0, 0, unix.FADV_SEQUENTIAL)
		if win > 0 {
			_ = unix.Fadvise(int(fd), 0, win, unix.FADV_WILLNEED)
		}
	})
	*aheadOff = win
}

// adviseSpillReadAhead slides an asynchronous FADV_WILLNEED window ahead of
// readPos whenever fewer than spillReadAheadStep bytes remain prefetched.
func adviseSpillReadAhead(f *os.File, readPos, fileSize int64, aheadOff *int64) {
	if f == nil || aheadOff == nil {
		return
	}
	if fileSize > 0 && *aheadOff >= fileSize {
		return
	}
	if *aheadOff-readPos > spillReadAheadStep {
		return
	}
	start := *aheadOff
	if readPos > start {
		start = readPos
	}
	length := spillReadAheadWindow
	if fileSize > 0 && start+length > fileSize {
		length = fileSize - start
	}
	if length <= 0 {
		return
	}
	rawConn, err := f.SyscallConn()
	if err != nil {
		return
	}
	_ = rawConn.Control(func(fd uintptr) {
		_ = unix.Fadvise(int(fd), start, length, unix.FADV_WILLNEED)
	})
	*aheadOff = start + length
}
