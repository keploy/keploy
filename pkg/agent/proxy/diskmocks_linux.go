//go:build linux

package proxy

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

const (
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
)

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
