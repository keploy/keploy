package memoryguard

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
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
// When the leaf cgroup is unlimited ("max") or higher than an ancestor slice,
// it walks up to the cgroup mount root and returns the lowest finite enforcing
// limit. Returns (0, "", false) when no finite limit is configured or on
// non-Linux hosts where procfs/cgroupfs is absent.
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
	n, ok := readLowestCgroupLimit(filepath.Dir(usagePath), layout.mountPoint, layout.version)
	if !ok {
		return 0, "", false
	}
	source := "cgroup-v2"
	if layout.version == cgroupV1 {
		source = "cgroup-v1"
	}
	return n, source, true
}

// readLowestCgroupLimit walks from leafDir up to stopDir (inclusive) and
// returns the lowest finite positive memory limit across the cgroup ancestry.
func readLowestCgroupLimit(leafDir, stopDir string, version int) (int64, bool) {
	name := "memory.max"
	if version == cgroupV1 {
		name = "memory.limit_in_bytes"
	}
	cur := filepath.Clean(leafDir)
	stop := filepath.Clean(stopDir)
	var least int64
	for {
		if n, ok := readCgroupLimitFile(filepath.Join(cur, name)); ok && (least == 0 || n < least) {
			least = n
		}
		if cur == stop {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	if least <= 0 {
		return 0, false
	}
	return least, true
}

func readCgroupLimitFile(limitPath string) (int64, bool) {
	data, err := os.ReadFile(limitPath)
	if err != nil {
		return 0, false
	}
	return parseMemoryLimitBytes(string(data))
}

// ReadHostMemoryBytes returns the machine's total physical RAM in bytes read
// from /proc/meminfo (MemTotal), or (0, false) when unavailable (e.g. non-Linux
// hosts or unreadable procfs).
//
// Layering: callers must check higher-precedence process/container limits
// first (explicit replay memory limit env overrides, any registered external
// limit provider, GOMEMLIMIT, and container cgroup limits via
// ReadContainerMemoryLimit). ReadHostMemoryBytes is solely the native-host
// fallback so uncontainerized agents derive budgets from real physical RAM
// rather than a synthetic 1 GiB default, while containerized agents remain
// bound by their cgroup cap.
func ReadHostMemoryBytes() (int64, bool) {
	return readHostMemoryBytesFrom("/proc/meminfo")
}

// readHostMemoryBytesFrom parses MemTotal (in KiB) from a procfs meminfo file.
// Returning (0, false) on missing or malformed input allows callers to fall
// back cleanly on non-Linux platforms where /proc/meminfo does not exist.
func readHostMemoryBytesFrom(meminfoPath string) (int64, bool) {
	data, err := os.ReadFile(meminfoPath)
	if err != nil {
		return 0, false
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 && fields[0] == "MemTotal:" {
			kb, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil || kb <= 0 || kb > (1<<50) {
				return 0, false
			}
			return kb << 10, true
		}
	}
	return 0, false
}
