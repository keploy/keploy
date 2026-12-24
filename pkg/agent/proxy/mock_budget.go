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

	// hardResidentContainerCapPercent is the fraction of the container memory
	// limit used as the hard HTTP 507 resident-mock ceiling whenever a
	// container limit is known. Decoupled from soft GOMEMLIMIT so k8s-proxy's
	// min(70%, limit - 512 MiB) GOMEMLIMIT cliff at 576..768 MiB never lowers
	// the ceiling and workloads that fit inside the container are not refused.
	hardResidentContainerCapPercent = 90

	// hardResidentGoMemPercent is the fraction of explicit GOMEMLIMIT used as
	// the hard HTTP 507 resident-mock ceiling when no container limit is known.
	hardResidentGoMemPercent = 95

	// laxSpillContainerWithGoMemPercent is the fraction of the container limit
	// at which lax-mode lazy response spilling starts when GOMEMLIMIT is set
	// (50% = 256 MiB at 512 MiB, 1,200 MiB at 2,400 MiB), so sets that main
	// safely holds in RAM under GOMEMLIMIT pay zero disk I/O cost.
	laxSpillContainerWithGoMemPercent = 50

	// laxSpillContainerNoGoMemPercent is the fraction of the container limit at
	// which lax-mode lazy response spilling starts when GOMEMLIMIT is unset
	// (35% = 179.2 MiB at 512 MiB), spilling before GOGC=100's 2x heap growth
	// can OOM-kill the container.
	laxSpillContainerNoGoMemPercent = 35

	// laxSpillGoMemOnlyPercent is the fraction of explicit GOMEMLIMIT at which
	// lax-mode lazy response spilling starts when no container limit is known.
	laxSpillGoMemOnlyPercent = 55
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
	LimitBytes       int64 // effective GOMEMLIMIT basis for cache sizing (bytes)
	ContainerBytes   int64 // raw container cgroup limit if known (0 otherwise)
	GoMemLimitBytes  int64 // raw explicit GOMEMLIMIT if set (0 otherwise)
	HardLimitBytes   int64 // monotonic hard HTTP 507 resident ceiling (0 when unbounded)
	Source           string
	IndexBudgetBytes int64
	// Bounded is true when BudgetBytes was derived from a real memory limit
	// (cgroup/container limit or explicit GOMEMLIMIT). False when no real limit
	// was detected (including when only KEPLOY_MOCK_RESIDENT_BUDGET is set on an
	// unbounded host): hard HTTP 507 rejection must never fire on an unbounded
	// host where main succeeds.
	Bounded bool
	// FromEnv is true when KEPLOY_MOCK_RESIDENT_BUDGET explicitly configured
	// BudgetBytes (bytes or percentage) for cache/window sizing and lax spill
	// thresholds. It never sets or lowers HardLimitBytes.
	FromEnv bool
}

// scalePercent computes floor(v * pct / 100) without int64 overflow for v >= 0
// and 0 <= pct <= 100. Monotonically non-decreasing in v.
func scalePercent(v int64, pct int64) int64 {
	if v <= 0 || pct <= 0 {
		return 0
	}
	return (v/100)*pct + ((v%100)*pct)/100
}

// deriveHardResidentLimit computes a smooth, strictly monotonic hard HTTP 507
// resident ceiling from raw (goMemBytes, containerBytes), decoupled from soft
// GOMEMLIMIT whenever containerBytes is known:
//   - when containerBytes > 0: 90% of containerBytes (immune to k8s-proxy's
//     GOMEMLIMIT = min(70%, limit - 512 MiB) cliff at 576..768 MiB);
//   - when containerBytes == 0 && goMemBytes > 0: 95% of goMemBytes;
//   - otherwise: 0 (unbounded).
//
// Increasing containerBytes (e.g. 512 -> 513 -> 575 -> 576 -> 600 -> 768 ->
// 1024 -> 1536 -> 2400 MiB) strictly increases the returned ceiling regardless
// of how GOMEMLIMIT is set.
func deriveHardResidentLimit(goMemBytes, containerBytes int64) int64 {
	if containerBytes > 0 {
		return scalePercent(containerBytes, hardResidentContainerCapPercent)
	}
	if goMemBytes > 0 {
		return scalePercent(goMemBytes, hardResidentGoMemPercent)
	}
	return 0
}

// HardResidentBudgetBytes returns the enforced HTTP 507 resident-mock ceiling:
//   - 0 (unbounded) on unlimited hosts (!Bounded), even if
//     KEPLOY_MOCK_RESIDENT_BUDGET is set (which sizes caches/windows and lax
//     spill thresholds only, keeping its original meaning);
//   - otherwise the monotonic OOM-imminent ceiling derived from real container
//     or GOMEMLIMIT limits (90% of container limit when known, else 95% of
//     explicit GOMEMLIMIT).
func (b MockMemoryBudget) HardResidentBudgetBytes() int64 {
	if !b.Bounded {
		return 0
	}
	if b.HardLimitBytes > 0 {
		return b.HardLimitBytes
	}
	if b.GoMemLimitBytes > 0 || b.ContainerBytes > 0 {
		return deriveHardResidentLimit(b.GoMemLimitBytes, b.ContainerBytes)
	}
	if b.LimitBytes > 0 {
		return scalePercent(b.LimitBytes, hardResidentGoMemPercent)
	}
	return 0
}

// LaxSpillTriggerBytes returns the resident-response byte threshold at which
// lax mode (StrictMockWindow=false) lazily opens DiskMocks and spills HTTP and
// Mongo responses to disk:
//   - when KEPLOY_MOCK_RESIDENT_BUDGET is explicitly set (FromEnv): BudgetBytes/2;
//   - when unbounded (!Bounded): 0 (never lazily spills on unlimited hosts);
//   - when a container memory limit is known: 50% of ContainerBytes if
//     GOMEMLIMIT is set (avoiding disk I/O for sets main safely holds in RAM
//     and staying immune to k8s-proxy's GOMEMLIMIT cliff), or 35% of
//     ContainerBytes if GOMEMLIMIT is unset (spilling before GOGC=100 OOM);
//   - when only explicit GOMEMLIMIT is set: 55% of GoMemLimitBytes.
func (b MockMemoryBudget) LaxSpillTriggerBytes() int64 {
	if b.FromEnv {
		return b.BudgetBytes / 2
	}
	if !b.Bounded {
		return 0
	}
	if b.ContainerBytes > 0 {
		if b.GoMemLimitBytes > 0 {
			return scalePercent(b.ContainerBytes, laxSpillContainerWithGoMemPercent)
		}
		return scalePercent(b.ContainerBytes, laxSpillContainerNoGoMemPercent)
	}
	if b.GoMemLimitBytes > 0 {
		return scalePercent(b.GoMemLimitBytes, laxSpillGoMemOnlyPercent)
	}
	if b.LimitBytes > 0 {
		return scalePercent(b.LimitBytes, laxSpillGoMemOnlyPercent)
	}
	return 0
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
// effective GOMEMLIMIT (preferring explicit GOMEMLIMIT when set, clamped to
// min(70% of container limit, limit - 512 MiB) from KEPLOY_MEMORY_LIMIT_BYTES,
// cgroup v2 memory.max, or cgroup v1 memory.limit_in_bytes, else 1 GiB default
// -> 512 MiB), applying optional KEPLOY_MOCK_RESIDENT_BUDGET override (bytes or
// percentage). Logs B and its source once at INFO via logger when non-nil.
func ResolveMockMemoryBudget(logger *zap.Logger) MockMemoryBudget {
	b := resolveMockMemoryBudgetWith(
		os.Getenv(EnvMockResidentBudget),
		memoryguard.ReadContainerMemoryLimit,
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
	var containerBytes int64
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

	var effLimit int64
	var limitSource string
	bounded := false
	rawContainerBytes := containerBytes
	switch {
	case goMemBytes > 0:
		effLimit = goMemBytes
		limitSource = "gomemlimit"
		bounded = true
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
		bounded = true
	default:
		containerBytes = DefaultMockMemoryLimitBytes
		effLimit = deriveEffectiveGoMemLimit(DefaultMockMemoryLimitBytes)
		limitSource = "default-1GiB"
	}

	budgetBytes := (effLimit * DefaultMockResidencyPercent) / 100
	source := fmt.Sprintf("%s(%d%%)", limitSource, DefaultMockResidencyPercent)
	fromEnv := false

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
					fromEnv = true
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
			fromEnv = true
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

	var hardLimitBytes int64
	if bounded {
		hardLimitBytes = deriveHardResidentLimit(goMemBytes, rawContainerBytes)
	}

	return MockMemoryBudget{
		BudgetBytes:      budgetBytes,
		LimitBytes:       effLimit,
		ContainerBytes:   containerBytes,
		GoMemLimitBytes:  goMemBytes,
		HardLimitBytes:   hardLimitBytes,
		Source:           source,
		IndexBudgetBytes: budgetBytes / 2,
		Bounded:          bounded,
		FromEnv:          fromEnv,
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
