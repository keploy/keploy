package proxy

import (
	"fmt"
	"math"
	"os"
	"runtime/debug"
	"runtime/metrics"
	"strconv"
	"strings"
	"sync"

	"go.keploy.io/server/v3/pkg/agent/memoryguard"
	"go.uber.org/zap"
)

const (
	// DefaultMockMemoryLimitBytes is the fallback container memory limit (1 GiB)
	// used when neither cgroup memory limits nor GOMEMLIMIT are set.
	DefaultMockMemoryLimitBytes int64 = 1 << 30

	// replayOffHeapReserveBytes and replayGoMemLimitPercent mirror k8s-proxy's
	// GOMEMLIMIT derivation (min(70% of container limit, limit - 512 MiB)):
	// 688 MiB at 1200 MiB and 1680 MiB at 2400 MiB.
	replayOffHeapReserveBytes int64 = 512 << 20
	replayGoMemLimitPercent         = 70

	// DefaultMockResidencyPercent is the share of effective GOMEMLIMIT
	// allocated to mock residency (index + resident decoded mocks): 30% of
	// 688 MiB ≈ 206.4 MiB at 1200 MiB, 30% of 1680 MiB = 504 MiB at 2400 MiB.
	DefaultMockResidencyPercent = 30

	// EnvMockResidentBudget overrides the mock residency budget B with either an
	// explicit byte count (e.g. "300MiB", "314572800") or a percentage of the
	// effective GOMEMLIMIT (e.g. "30%", "40%").
	EnvMockResidentBudget = "KEPLOY_MOCK_RESIDENT_BUDGET"

	// EnvMockWindow is the kill switch for delta retain and window paths.
	// Setting KEPLOY_MOCK_WINDOW=off (or 0/false/no) restores today's full
	// per-test restage path.
	EnvMockWindow = "KEPLOY_MOCK_WINDOW"

	// failSafeGoMemLimitPercent is the fraction of GOMEMLIMIT at which the
	// mock residency fail-safe shrinks caches/windows to protect against OOM.
	failSafeGoMemLimitPercent = 85
)

// MockWindowDisabled reports whether KEPLOY_MOCK_WINDOW is explicitly set to
// off/0/false/no, restoring today's unretained restage path.
func MockWindowDisabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvMockWindow))) {
	case "off", "0", "false", "no":
		return true
	}
	return false
}

// MockMemoryBudget describes the resolved mock residency budget B and its
// provenance.
type MockMemoryBudget struct {
	BudgetBytes      int64
	LimitBytes       int64 // effective GOMEMLIMIT basis (bytes)
	ContainerBytes   int64 // raw container cgroup limit if known (0 otherwise)
	Source           string
	IndexBudgetBytes int64
}

// WindowBudgetBytes returns the decoded-mock residency budget remaining after
// subtracting the compact disk index footprint (at least 0).
func (b MockMemoryBudget) WindowBudgetBytes(indexBytes int64) int64 {
	if indexBytes < 0 {
		indexBytes = 0
	}
	rem := b.BudgetBytes - indexBytes
	if rem < 0 {
		return 0
	}
	return rem
}

var budgetLogOnce sync.Once

// deriveEffectiveGoMemLimit mirrors k8s-proxy's replay Go heap cap from a
// container memory limit: min(70% of limit, limit - 512 MiB), falling back to
// 70% when limit <= 512 MiB.
func deriveEffectiveGoMemLimit(containerLimit int64) int64 {
	if containerLimit <= 0 {
		return 0
	}
	frac := (containerLimit * replayGoMemLimitPercent) / 100
	if containerLimit > replayOffHeapReserveBytes {
		minusOffHeap := containerLimit - replayOffHeapReserveBytes
		if minusOffHeap < frac {
			return minusOffHeap
		}
	}
	return frac
}

// FormatMiB formats a byte count in binary MiB (1<<20) with one decimal place
// so every residency/window log reports consistent MiB units (never "MB").
func FormatMiB(bytes int64) string {
	return fmt.Sprintf("%.1f MiB", float64(bytes)/(1<<20))
}

// ResolveMockMemoryBudget resolves the mock residency budget B as 30% of
// the effective memory limit using the same 5-tier limit precedence as
// ResolveReplayMemoryBudget:
//  1. Explicit KEPLOY_REPLAY_MEMORY_LIMIT override
//  2. Registered SetReplayMemoryLimitProvider hook
//  3. Runtime GOMEMLIMIT clamped by derived container cgroup limit
//     (KEPLOY_MEMORY_LIMIT_BYTES, cgroup v2 memory.max, or cgroup v1
//     memory.limit_in_bytes)
//  4. Native host physical RAM (/proc/meminfo MemTotal)
//  5. 1 GiB fallback (-> 512 MiB effective)
//
// Optional KEPLOY_MOCK_RESIDENT_BUDGET overrides B (bytes or percentage).
// Logs B and its source once at INFO via logger when non-nil.
func ResolveMockMemoryBudget(logger *zap.Logger) MockMemoryBudget {
	b := resolveMockMemoryBudgetFull(
		os.Getenv(EnvMockResidentBudget),
		os.Getenv(EnvReplayMemoryLimit),
		currentReplayLimitProvider(),
		memoryguard.ReadContainerMemoryLimit,
		memoryguard.ReadHostMemoryBytes,
		func() int64 { return debug.SetMemoryLimit(-1) },
		logger,
	)
	if logger != nil {
		budgetLogOnce.Do(func() {
			logger.Info("mock residency budget resolved",
				zap.Int64("budgetBytes", b.BudgetBytes),
				zap.String("budget", FormatMiB(b.BudgetBytes)),
				zap.Float64("budgetMiB", float64(b.BudgetBytes)/(1<<20)),
				zap.Int64("effectiveGoMemLimitBytes", b.LimitBytes),
				zap.String("effectiveGoMemLimit", FormatMiB(b.LimitBytes)),
				zap.Int64("containerLimitBytes", b.ContainerBytes),
				zap.String("containerLimit", FormatMiB(b.ContainerBytes)),
				zap.String("budgetSource", b.Source),
				zap.Int64("indexBudgetBytes", b.IndexBudgetBytes),
				zap.String("indexBudget", FormatMiB(b.IndexBudgetBytes)),
			)
		})
	}
	return b
}

func resolveMockMemoryBudgetWith(
	envVal string,
	cgroupReader func() (int64, string, bool),
	goMemLimit func() int64,
	logger *zap.Logger,
) MockMemoryBudget {
	return resolveMockMemoryBudgetFull(envVal, "", nil, cgroupReader, nil, goMemLimit, logger)
}

func resolveMockMemoryBudgetFull(
	envVal string,
	envReplayLimitRaw string,
	provider ReplayMemoryLimitProvider,
	cgroupReader func() (int64, string, bool),
	hostReader func() (int64, bool),
	goMemLimit func() int64,
	logger *zap.Logger,
) MockMemoryBudget {
	var containerBytes int64
	var effLimit int64
	var limitSource string

	// 1. Explicit KEPLOY_REPLAY_MEMORY_LIMIT override.
	if raw := strings.TrimSpace(envReplayLimitRaw); raw != "" {
		if parsed, err := parseBudgetBytes(raw); err == nil && parsed > 0 {
			effLimit = parsed
			containerBytes = parsed
			limitSource = fmt.Sprintf("env-replay-limit(%s)", raw)
		} else if logger != nil {
			logger.Warn("ignoring invalid KEPLOY_REPLAY_MEMORY_LIMIT value",
				zap.String("value", raw),
			)
		}
	}

	// 2. Registered external limit provider (e.g. unified cgroup/capture budget).
	if effLimit <= 0 && provider != nil {
		if info, ok := provider(); ok && info.EffectiveBytes > 0 {
			effLimit = info.EffectiveBytes
			containerBytes = info.ContainerBytes
			limitSource = info.Source
			if limitSource == "" {
				limitSource = "provider"
			}
		}
	}

	// 3. Runtime GOMEMLIMIT and container cgroup limit.
	if effLimit <= 0 {
		var cgroupSource string
		if cgroupReader != nil {
			if n, src, ok := cgroupReader(); ok && n > 0 {
				containerBytes = n
				cgroupSource = src
			}
		}

		var goMemBytes int64
		if goMemLimit != nil {
			if n := goMemLimit(); n > 0 && n < math.MaxInt64 {
				goMemBytes = n
			}
		}

		switch {
		case goMemBytes > 0:
			effLimit = goMemBytes
			limitSource = "gomemlimit"
			// If cgroup limit is even tighter than GOMEMLIMIT, cap to derived cgroup limit.
			if containerBytes > 0 {
				if cgEff := deriveEffectiveGoMemLimit(containerBytes); cgEff > 0 && cgEff < effLimit {
					effLimit = cgEff
					limitSource = cgroupSource
				}
			}
		case containerBytes > 0:
			effLimit = deriveEffectiveGoMemLimit(containerBytes)
			limitSource = cgroupSource
		}
	}

	// 4. Native host physical RAM (/proc/meminfo MemTotal).
	if effLimit <= 0 && hostReader != nil {
		if hostBytes, ok := hostReader(); ok && hostBytes > 0 {
			containerBytes = hostBytes
			effLimit = deriveEffectiveGoMemLimit(hostBytes)
			limitSource = "host-meminfo"
		}
	}

	// 5. Fallback when no limit or host RAM can be read (e.g. non-Linux host).
	if effLimit <= 0 {
		containerBytes = DefaultMockMemoryLimitBytes
		effLimit = deriveEffectiveGoMemLimit(DefaultMockMemoryLimitBytes)
		limitSource = "default-1GiB"
	}

	budgetBytes := (effLimit * DefaultMockResidencyPercent) / 100
	source := fmt.Sprintf("%s(%d%%)", limitSource, DefaultMockResidencyPercent)

	raw := strings.TrimSpace(envVal)
	if raw != "" {
		if strings.HasSuffix(raw, "%") {
			pctStr := strings.TrimSpace(strings.TrimSuffix(raw, "%"))
			pct, err := strconv.ParseFloat(pctStr, 64)
			if err == nil && !math.IsNaN(pct) && !math.IsInf(pct, 0) && pct > 0 && pct <= 100 {
				computed := int64(math.Floor(float64(effLimit) * pct / 100.0))
				if computed > 0 {
					budgetBytes = computed
					source = fmt.Sprintf("env-percent(%s of %s)", raw, limitSource)
				}
			} else if logger != nil {
				logger.Warn("ignoring invalid KEPLOY_MOCK_RESIDENT_BUDGET percentage",
					zap.String("value", raw),
					zap.String("fallbackSource", source),
					zap.Int64("fallbackBudgetBytes", budgetBytes),
				)
			}
		} else if parsed, err := parseBudgetBytes(raw); err == nil && parsed > 0 {
			budgetBytes = parsed
			source = fmt.Sprintf("env-bytes(%s)", raw)
		} else if logger != nil {
			logger.Warn("ignoring invalid KEPLOY_MOCK_RESIDENT_BUDGET value",
				zap.String("value", raw),
				zap.String("fallbackSource", source),
				zap.Int64("fallbackBudgetBytes", budgetBytes),
			)
		}
	}

	if budgetBytes <= 0 {
		budgetBytes = deriveEffectiveGoMemLimit(DefaultMockMemoryLimitBytes) * DefaultMockResidencyPercent / 100
	}

	return MockMemoryBudget{
		BudgetBytes:      budgetBytes,
		LimitBytes:       effLimit,
		ContainerBytes:   containerBytes,
		Source:           source,
		IndexBudgetBytes: budgetBytes / 2,
	}
}

// parseBudgetBytes parses a positive byte size string with optional IEC or SI
// suffix (e.g. "314572800", "300Mi", "300MiB", "300M", "300MB", "1GiB").
func parseBudgetBytes(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("empty budget size")
	}
	i := 0
	for i < len(s) && ((s[i] >= '0' && s[i] <= '9') || s[i] == '.') {
		i++
	}
	if i == 0 {
		return 0, fmt.Errorf("invalid budget size %q", raw)
	}
	numStr := s[:i]
	unit := strings.ToLower(strings.TrimSpace(s[i:]))

	var mult float64
	switch unit {
	case "", "b":
		mult = 1
	case "k", "kb":
		mult = 1000
	case "ki", "kib":
		mult = 1024
	case "m", "mb":
		mult = 1000 * 1000
	case "mi", "mib":
		mult = 1024 * 1024
	case "g", "gb":
		mult = 1000 * 1000 * 1000
	case "gi", "gib":
		mult = 1024 * 1024 * 1024
	case "t", "tb":
		mult = 1000 * 1000 * 1000 * 1000
	case "ti", "tib":
		mult = 1024 * 1024 * 1024 * 1024
	default:
		return 0, fmt.Errorf("unknown byte unit %q in %q", unit, raw)
	}

	if unit == "" && !strings.Contains(numStr, ".") {
		n, err := strconv.ParseInt(numStr, 10, 64)
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("invalid integer budget %q", raw)
		}
		return n, nil
	}
	f, err := strconv.ParseFloat(numStr, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return 0, fmt.Errorf("invalid numeric budget %q", raw)
	}
	val := f * mult
	if val <= 0 || val >= float64(math.MaxInt64) {
		return 0, fmt.Errorf("budget %q out of range", raw)
	}
	return int64(math.Floor(val)), nil
}

// CheckGoMemLimitPressure reports whether current Go heap live bytes
// (/memory/classes/heap/objects:bytes, lock-free with no STW pause) are at or
// above failSafeGoMemLimitPercent (85%) of GOMEMLIMIT. When GOMEMLIMIT is unset
// (<= 0 or MaxInt64), returns triggered=false.
func CheckGoMemLimitPressure() (heapAlloc uint64, goMemLimit int64, triggered bool) {
	limit := debug.SetMemoryLimit(-1)
	if limit <= 0 || limit == math.MaxInt64 {
		return 0, 0, false
	}
	sample := [1]metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(sample[:])
	var live uint64
	if sample[0].Value.Kind() == metrics.KindUint64 {
		live = sample[0].Value.Uint64()
	}
	return checkHeapAgainstLimit(live, limit)
}

func checkHeapAgainstLimit(heapAlloc uint64, limit int64) (uint64, int64, bool) {
	if limit <= 0 || limit == math.MaxInt64 {
		return heapAlloc, 0, false
	}
	threshold := uint64((limit * failSafeGoMemLimitPercent) / 100)
	return heapAlloc, limit, heapAlloc >= threshold
}
