package memoryguard

import (
	"os"
	"strconv"
	"strings"
)

// EnvMemoryLimitBytes is the downward-API container memory limit injected into
// replay sidecars and DaemonSet agents (mirroring enterprise's
// resourceio.ApplySoftMemoryLimit). Checked before cgroupfs so hostPID pods
// whose /proc/self/cgroup resolves to the root cgroup still read their
// authoritative container limit.
const EnvMemoryLimitBytes = "KEPLOY_MEMORY_LIMIT_BYTES"

// ReadContainerMemoryLimit reads this container's effective memory limit in
// bytes, returning the limit, its source ("env-memory-limit" for
// KEPLOY_MEMORY_LIMIT_BYTES, "cgroup-v2" for memory.max, or "cgroup-v1" for
// memory.limit_in_bytes), and true when a finite positive limit is configured.
// Returns (0, "", false) when no finite limit is configured or on non-Linux
// hosts where procfs/cgroupfs is absent.
func ReadContainerMemoryLimit() (int64, string, bool) {
	return readContainerMemoryLimitWithEnv(
		os.Getenv(EnvMemoryLimitBytes),
		"/proc/mounts",
		"/proc/self/cgroup",
		"/proc/self/mountinfo",
	)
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
