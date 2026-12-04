package memoryguard

import (
	"os"
	"strconv"
	"strings"
)

// ReadContainerMemoryLimit reads this container's effective cgroup memory limit
// in bytes, returning the limit, its source ("cgroup-v2" for memory.max or
// "cgroup-v1" for memory.limit_in_bytes), and true when a finite positive limit
// is configured. Returns (0, "", false) when running outside a memory-limited
// cgroup, when the cgroup is unlimited ("max" or >= unlimitedCgroupBytes), or
// on non-Linux hosts where procfs/cgroupfs is absent.
func ReadContainerMemoryLimit() (int64, string, bool) {
	return readContainerMemoryLimitFrom("/proc/mounts", "/proc/self/cgroup", "/proc/self/mountinfo")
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
	raw := strings.TrimSpace(string(data))
	if raw == "" || raw == "max" {
		return 0, false
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 || n >= unlimitedCgroupBytes {
		return 0, false
	}
	return n, true
}
