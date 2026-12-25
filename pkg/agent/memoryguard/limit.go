package memoryguard

import (
	"os"
	"strconv"
	"strings"
	"sync"
)

// EnvMemoryLimitBytes is the downward-API container memory limit injected into
// replay sidecars and DaemonSet agents (mirroring enterprise's
// resourceio.ApplySoftMemoryLimit). Checked before cgroupfs so hostPID pods
// whose /proc/self/cgroup resolves to the root cgroup still read their
// authoritative container limit.
const EnvMemoryLimitBytes = "KEPLOY_MEMORY_LIMIT_BYTES"

var (
	cgroupProcPathsMu       sync.RWMutex
	cgroupProcMountsPath    = "/proc/mounts"
	cgroupProcSelfPath      = "/proc/self/cgroup"
	cgroupProcMountInfoPath = "/proc/self/mountinfo"
)

func getCgroupProcPaths() (string, string, string) {
	cgroupProcPathsMu.RLock()
	defer cgroupProcPathsMu.RUnlock()
	return cgroupProcMountsPath, cgroupProcSelfPath, cgroupProcMountInfoPath
}

// SetCgroupProcPathsForTest overrides the procfs paths used by
// ReadContainerMemoryLimit and ReadCgroupMemoryLimit so tests can mutate a
// real cgroup limit file on disk without modifying host cgroupfs.
func SetCgroupProcPathsForTest(procMounts, procSelfCgroup, procMountInfo string) func() {
	cgroupProcPathsMu.Lock()
	prevMounts, prevSelf, prevInfo := cgroupProcMountsPath, cgroupProcSelfPath, cgroupProcMountInfoPath
	cgroupProcMountsPath, cgroupProcSelfPath, cgroupProcMountInfoPath = procMounts, procSelfCgroup, procMountInfo
	cgroupProcPathsMu.Unlock()
	return func() {
		cgroupProcPathsMu.Lock()
		cgroupProcMountsPath, cgroupProcSelfPath, cgroupProcMountInfoPath = prevMounts, prevSelf, prevInfo
		cgroupProcPathsMu.Unlock()
	}
}

// ReadContainerMemoryLimit reads this container's effective memory limit in
// bytes, returning the limit, its source ("env-memory-limit" for
// KEPLOY_MEMORY_LIMIT_BYTES, "cgroup-v2" for memory.max, or "cgroup-v1" for
// memory.limit_in_bytes), and true when a finite positive limit is configured.
// Returns (0, "", false) when no finite limit is configured or on non-Linux
// hosts where procfs/cgroupfs is absent.
func ReadContainerMemoryLimit() (int64, string, bool) {
	mounts, selfCgroup, mountInfo := getCgroupProcPaths()
	return readContainerMemoryLimitWithEnv(
		os.Getenv(EnvMemoryLimitBytes),
		mounts,
		selfCgroup,
		mountInfo,
	)
}

// ReadCgroupMemoryLimit reads the live cgroup v2/v1 memory limit directly from
// cgroupfs, ignoring KEPLOY_MEMORY_LIMIT_BYTES so callers can detect an
// in-place pod memory limit resize even when KEPLOY_MEMORY_LIMIT_BYTES was
// fixed at container startup.
func ReadCgroupMemoryLimit() (int64, string, bool) {
	mounts, selfCgroup, mountInfo := getCgroupProcPaths()
	return readContainerMemoryLimitFrom(mounts, selfCgroup, mountInfo)
}

func readContainerMemoryLimitWithEnv(envVal, procMountsPath, procSelfCgroupPath, procMountInfoPath string) (int64, string, bool) {
	if n, ok := parseMemoryLimitBytes(envVal); ok {
		return n, "env-memory-limit", true
	}
	return readContainerMemoryLimitFrom(procMountsPath, procSelfCgroupPath, procMountInfoPath)
}

func parseMemoryLimitBytes(raw string) (int64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "max" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 || n >= unlimitedCgroupBytes {
		return 0, false
	}
	return n, true
}

func readContainerMemoryLimitFrom(procMountsPath, procSelfCgroupPath, procMountInfoPath string) (int64, string, bool) {
	usagePath, layout, err := resolveMemoryUsagePath(procMountsPath, procSelfCgroupPath, procMountInfoPath)
	if err != nil {
		return 0, "", false
	}
	limitPath := limitPathFor(usagePath, layout.version)
	n, ok := readCgroupLimitFile(limitPath)
	if !ok {
		return 0, "", false
	}
	source := "cgroup-v2"
	if layout.version == cgroupV1 {
		source = "cgroup-v1"
	}
	return n, source, true
}

func readCgroupLimitFile(limitPath string) (int64, bool) {
	data, err := os.ReadFile(limitPath)
	if err != nil {
		return 0, false
	}
	return parseMemoryLimitBytes(string(data))
}
