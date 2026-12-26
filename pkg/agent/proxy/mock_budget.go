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

	// hardResidentContainerCapPercent and hardResidentMaxMarginBytes define the
	// hard HTTP 507 resident-mock ceiling whenever a container memory limit is
	// known: max(90% of containerBytes, containerBytes - 256 MiB). Decoupled
	// from soft GOMEMLIMIT so GOMEMLIMIT alone never refuses a set and larger
	// containers (>= 4 GiB) do not refuse while > 256 MiB of headroom remains.
	hardResidentContainerCapPercent       = 90
	hardResidentMaxMarginBytes      int64 = 256 << 20

	// laxSpillContainerWithGoMemPercent is the fraction of the container limit
	// at which lazy in-place response spilling starts for small containers
	// (< 1 GiB) when GOMEMLIMIT is set (50% = 256 MiB at 512 MiB), so sets that
	// main safely holds in RAM under GOMEMLIMIT pay zero disk I/O cost.
	laxSpillContainerWithGoMemPercent = 50

	// laxSpillLargeContainerBytes and laxSpillLargeContainerWithGoMemPercent
	// raise the lazy spill trigger to 70% for containers >= 1 GiB with
	// GOMEMLIMIT set (716.8 MiB at 1 GiB, 1,680 MiB at 2,400 MiB) so workloads
	// that fit comfortably in RAM (e.g. 700 MiB in 1 GiB, 1.25 GiB in 2,400 MiB)
	// stay in memory at <= 1.10x of main.
	laxSpillLargeContainerBytes            int64 = 1 << 30
	laxSpillLargeContainerWithGoMemPercent       = 70

	// laxSpillContainerNoGoMemPercent is the fraction of the container limit at
	// which lazy in-place response spilling starts when GOMEMLIMIT is unset or
	// above laxSpillMaxEffectiveGoMemPercent (90%) of the container limit
	// (35% = 179.2 MiB at 512 MiB), spilling before GOGC=100's 2x heap growth
	// can OOM-kill the container.
	laxSpillContainerNoGoMemPercent = 35

	// laxSpillMaxEffectiveGoMemPercent is the maximum ratio of GOMEMLIMIT to
	// container memory limit above which GOMEMLIMIT is treated as unset for
	// lazy spill triggering, because GC will not bound the heap before OOM.
	laxSpillMaxEffectiveGoMemPercent = 90

	// laxSpillNonGoHeapCapPercent bounds the lazy spill trigger against memory
	// already in use outside the Go runtime when loading begins (for example
	// eBPF maps in a 1,536 MiB replay pod):
	//   trigger = min(baseTrigger, max(1, 75% of container - nonGoHeapBytes)).
	laxSpillNonGoHeapCapPercent = 75

	// laxSpillGoMemOnlyPercent is the fraction of explicit GOMEMLIMIT at which
	// lazy in-place response spilling starts when no container limit is known.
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
	BudgetBytes        int64
	LimitBytes         int64 // effective GOMEMLIMIT basis for cache sizing (bytes)
	ContainerBytes     int64 // raw container cgroup limit if known (0 otherwise)
	InitialCgroupBytes int64 // live cgroup limit observed at session start (for in-place resize detection)
	NonGoHeapBytes     int64 // cgroup working-set bytes outside Go runtime memory observed at load start
	GoMemLimitBytes    int64 // raw explicit GOMEMLIMIT if set (0 otherwise)
	HardLimitBytes     int64 // monotonic hard HTTP 507 resident ceiling (0 when unbounded)
	Source             string
	IndexBudgetBytes   int64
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
// GOMEMLIMIT:
//   - when containerBytes > 0: max(90% of containerBytes, containerBytes - 256 MiB)
//     (immune to soft GOMEMLIMIT cliffs and avoids refusing large
//     containers that still have > 256 MiB headroom);
//   - when containerBytes <= 0: 0 (GOMEMLIMIT alone is a soft GC target and
//     never refuses a set with HTTP 507).
func deriveHardResidentLimit(_ int64, containerBytes int64) int64 {
	if containerBytes <= 0 {
		return 0
	}
	pctLimit := scalePercent(containerBytes, hardResidentContainerCapPercent)
	if containerBytes > hardResidentMaxMarginBytes {
		if marginLimit := containerBytes - hardResidentMaxMarginBytes; marginLimit > pctLimit {
			return marginLimit
		}
	}
	return pctLimit
}

// ReadCurrentHardResidentLimit re-reads the live container memory limit right
// before a hard HTTP 507 refusal so an in-place container limit resize or
// removal is honoured instead of refusing against a stale value read at
// session begin. When initialCgroupBytes > 0, it also reads cgroupfs directly
// so an in-place pod vertical resize (or removal to "max") overrides a static
// KEPLOY_MEMORY_LIMIT_BYTES injected at container launch.
func ReadCurrentHardResidentLimit(initialCgroupBytes int64) (int64, bool) {
	return readCurrentHardResidentLimitWith(
		initialCgroupBytes,
		memoryguard.ReadContainerMemoryLimit,
		memoryguard.ReadCgroupMemoryLimit,
	)
}

func readCurrentHardResidentLimitWith(
	initialCgroupBytes int64,
	containerReader func() (int64, string, bool),
	cgroupReader func() (int64, string, bool),
) (int64, bool) {
	var cur int64
	var curOK bool
	if containerReader != nil {
		cur, _, curOK = containerReader()
		if cur <= 0 {
			curOK = false
		}
	}
	if initialCgroupBytes > 0 && cgroupReader != nil {
		cgNow, _, cgOK := cgroupReader()
		if !cgOK || cgNow <= 0 {
			// Live cgroup limit was removed to unlimited ("max").
			return 0, false
		}
		if cgNow > initialCgroupBytes {
			best := cgNow
			if curOK && cur > best {
				best = cur
			}
			return deriveHardResidentLimit(0, best), true
		}
	}
	if !curOK {
		return 0, false
	}
	return deriveHardResidentLimit(0, cur), true
}

// HardResidentBudgetBytes returns the enforced HTTP 507 resident-mock ceiling:
//   - 0 (unbounded) when no container memory limit is known (!Bounded or
//     ContainerBytes <= 0), even if GOMEMLIMIT or KEPLOY_MOCK_RESIDENT_BUDGET
//     is set (those size caches/windows and lazy spill thresholds only);
//   - otherwise max(90% of ContainerBytes, ContainerBytes - 256 MiB).
func (b MockMemoryBudget) HardResidentBudgetBytes() int64 {
	if !b.Bounded || b.ContainerBytes <= 0 {
		return 0
	}
	if b.HardLimitBytes > 0 {
		return b.HardLimitBytes
	}
	return deriveHardResidentLimit(b.GoMemLimitBytes, b.ContainerBytes)
}

// HasEffectiveGoMemLimit reports whether an explicit GOMEMLIMIT is configured
// and low enough (<= 90% of ContainerBytes when a container limit is known)
// to hold Go heap growth below the container OOM boundary.
func (b MockMemoryBudget) HasEffectiveGoMemLimit() bool {
	if b.GoMemLimitBytes <= 0 {
		return false
	}
	if b.ContainerBytes > 0 {
		maxEffective := scalePercent(b.ContainerBytes, laxSpillMaxEffectiveGoMemPercent)
		if b.GoMemLimitBytes > maxEffective {
			return false
		}
	}
	return true
}

// LaxSpillTriggerBytes returns the resident-response byte threshold at which
// lazy in-place response spilling opens DiskMocks (if not already open) and
// parks non-EligibleForDisk HTTP and Mongo responses on disk:
//   - when KEPLOY_MOCK_RESIDENT_BUDGET is explicitly set (FromEnv): BudgetBytes/2;
//   - when unbounded (!Bounded): 0 (never lazily spills on unlimited hosts);
//   - when a container memory limit is known:
//     base = 70% of ContainerBytes for containers >= 1 GiB with effective
//     GOMEMLIMIT (<= 90% of ContainerBytes), 50% for containers < 1 GiB with
//     effective GOMEMLIMIT, or 35% when GOMEMLIMIT is unset or > 90%;
//     capped to max(1, 75% of ContainerBytes - NonGoHeapBytes) when non-Go
//     container working-set memory (e.g. eBPF maps) is present at load start;
//   - when only explicit GOMEMLIMIT is set: 55% of GoMemLimitBytes.
func (b MockMemoryBudget) LaxSpillTriggerBytes() int64 {
	if b.FromEnv {
		return b.BudgetBytes / 2
	}
	if !b.Bounded {
		return 0
	}
	if b.ContainerBytes > 0 {
		var base int64
		if b.HasEffectiveGoMemLimit() {
			if b.ContainerBytes >= laxSpillLargeContainerBytes {
				base = scalePercent(b.ContainerBytes, laxSpillLargeContainerWithGoMemPercent)
			} else {
				base = scalePercent(b.ContainerBytes, laxSpillContainerWithGoMemPercent)
			}
		} else {
			base = scalePercent(b.ContainerBytes, laxSpillContainerNoGoMemPercent)
		}
		if b.NonGoHeapBytes > 0 {
			offHeapCap := scalePercent(b.ContainerBytes, laxSpillNonGoHeapCapPercent) - b.NonGoHeapBytes
			if offHeapCap < 1 {
				offHeapCap = 1
			}
			if offHeapCap < base {
				base = offHeapCap
			}
		}
		return base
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
	if cgBytes, _, ok := memoryguard.ReadCgroupMemoryLimit(); ok && cgBytes > 0 {
		b.InitialCgroupBytes = cgBytes
	}
	// Only sample cgroup working-set memory outside the Go runtime when the
	// live cgroup itself enforces a finite limit at or below ContainerBytes.
	// On hosts or hostPID pods where KEPLOY_MEMORY_LIMIT_BYTES is set inside
	// an unbounded or larger parent cgroup, memory.current reflects unrelated
	// processes and must not artificially collapse the spill trigger.
	if b.Bounded && b.ContainerBytes > 0 && b.InitialCgroupBytes > 0 && b.InitialCgroupBytes <= b.ContainerBytes {
		b.NonGoHeapBytes = measureNonGoHeapMemoryBytes()
	}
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
				zap.Int64("nonGoHeapBytes", b.NonGoHeapBytes),
				zap.String("nonGoHeap", FormatMiB(b.NonGoHeapBytes)),
				zap.String("budgetSource", b.Source),
				zap.Int64("indexBudgetBytes", b.IndexBudgetBytes),
				zap.String("indexBudget", FormatMiB(b.IndexBudgetBytes)),
			)
		})
	}
	return b
}

// measureNonGoHeapMemoryBytes estimates container working-set memory currently
// held outside the Go runtime (for example kernel eBPF maps) as:
//
//	max(0, (memory.current - inactive_file) - goRuntimeResidentBytes)
//
// where goRuntimeResidentBytes is /memory/classes/total:bytes minus
// /memory/classes/heap/released:bytes (lock-free, no STW pause). Returns 0 on
// non-Linux platforms or when cgroup working-set memory is unavailable.
func measureNonGoHeapMemoryBytes() int64 {
	_, wsBytes, ok := containerMemorySampleBytes()
	if !ok || wsBytes <= 0 {
		return 0
	}
	return computeNonGoHeapBytes(wsBytes, readGoRuntimeResidentBytes())
}

func readGoRuntimeResidentBytes() int64 {
	samples := [2]metrics.Sample{
		{Name: "/memory/classes/total:bytes"},
		{Name: "/memory/classes/heap/released:bytes"},
	}
	metrics.Read(samples[:])
	var total, released uint64
	if samples[0].Value.Kind() == metrics.KindUint64 {
		total = samples[0].Value.Uint64()
	}
	if samples[1].Value.Kind() == metrics.KindUint64 {
		released = samples[1].Value.Uint64()
	}
	if total <= released {
		return 0
	}
	diff := total - released
	if diff > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(diff)
}

func computeNonGoHeapBytes(workingSetBytes, goResidentBytes int64) int64 {
	if workingSetBytes <= 0 {
		return 0
	}
	if goResidentBytes < 0 {
		goResidentBytes = 0
	}
	if workingSetBytes <= goResidentBytes {
		return 0
	}
	return workingSetBytes - goResidentBytes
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
