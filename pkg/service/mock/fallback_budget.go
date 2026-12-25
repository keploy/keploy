package mock

import (
	"bufio"
	"bytes"
	"math"
	"os"
	"path"
	"runtime/debug"
	"strconv"
	"strings"
)

const (
	// defaultFallbackMemoryBudget is the raw-byte budget for retaining
	// fallback-decoded mock payloads (JSON, PostgresV3, registered external
	// mappers) in memory when there is no container memory limit or GOMEMLIMIT.
	defaultFallbackMemoryBudget int64 = 1 << 30
	// minFallbackMemoryBudget and maxFallbackMemoryBudget bound the
	// container-derived fallback budget.
	minFallbackMemoryBudget int64 = 16 << 20
	maxFallbackMemoryBudget int64 = 1 << 30
)

// fallbackPayloadMemoryBudget returns the raw-byte budget for retaining
// payloads of fallback-decoded mock documents (e.g. JSON, PostgresV3,
// registered external mappers) in memory before spilling to disk.
//
// In-place decoded YAML kinds always leave payloads on disk. Fallback kinds
// stay in memory while raw bytes fit within the container-scaled budget
// (limit / 8, e.g. 64 MiB in a 512 MiB container and 300 MiB in a 2400 MiB
// container) so modest sets avoid a second decode on read-back while tight
// containers spill safely before OOM. When no container limit or GOMEMLIMIT is
// configured, it defaults to 1 GiB without reading host RAM.
func fallbackPayloadMemoryBudget() int64 {
	return fallbackBudgetAt(debug.SetMemoryLimit(-1), "/proc/self/cgroup", "/sys/fs/cgroup")
}

func fallbackBudgetAt(goLimit int64, procCgroup, cgroupRoot string) int64 {
	limit := containerMemoryLimitAt(goLimit, procCgroup, cgroupRoot)
	if limit <= 0 {
		return defaultFallbackMemoryBudget
	}
	budget := limit / 8
	if budget < minFallbackMemoryBudget {
		return minFallbackMemoryBudget
	}
	if budget > maxFallbackMemoryBudget {
		return maxFallbackMemoryBudget
	}
	return budget
}

// containerMemoryLimitAt returns the least of goLimit (when set) and the
// process's cgroup memory limit (walking parent cgroups), or 0 when neither
// sets a limit.
func containerMemoryLimitAt(goLimit int64, procCgroup, cgroupRoot string) int64 {
	limit := int64(math.MaxInt64)
	if goLimit > 0 && goLimit < math.MaxInt64 {
		limit = goLimit
	}
	if cg := cgroupMemoryLimitAt(procCgroup, cgroupRoot); cg > 0 && cg < limit {
		limit = cg
	}
	if limit == math.MaxInt64 {
		return 0
	}
	return limit
}

// cgroupMemoryLimitAt reads the smallest cgroup v2 memory.max or cgroup v1
// memory.limit_in_bytes along the process's cgroup ancestry under root,
// returning 0 when none is set or readable.
func cgroupMemoryLimitAt(procCgroup, root string) int64 {
	data, err := os.ReadFile(procCgroup)
	if err != nil {
		return 0
	}
	var least int64
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		f := strings.SplitN(sc.Text(), ":", 3)
		if len(f) != 3 {
			continue
		}
		var dir, file string
		switch {
		case f[0] == "0" && f[1] == "":
			dir, file = root, "memory.max"
		case hasCgroupController(f[1], "memory"):
			dir, file = path.Join(root, "memory"), "memory.limit_in_bytes"
		default:
			continue
		}
		for p := path.Clean("/" + f[2]); ; p = path.Dir(p) {
			if n := readCgroupLimitFile(path.Join(dir, p, file)); n > 0 && (least == 0 || n < least) {
				least = n
			}
			if p == "/" {
				break
			}
		}
	}
	return least
}

func hasCgroupController(list, name string) bool {
	for _, c := range strings.Split(list, ",") {
		if c == name {
			return true
		}
	}
	return false
}

func readCgroupLimitFile(file string) int64 {
	data, err := os.ReadFile(file)
	if err != nil {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || n <= 0 || n >= 1<<60 {
		return 0
	}
	return n
}
