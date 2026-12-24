package proxy

import (
	"fmt"
	"math"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/memoryguard"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.uber.org/zap"
)

const (
	// EnvReplayMemoryLimit overrides the replay process memory limit basis
	// (e.g. "512MiB", "2GiB", "536870912").
	EnvReplayMemoryLimit = "KEPLOY_REPLAY_MEMORY_LIMIT"

	// EnvReplayInFlightBudget overrides the in-flight payload byte budget
	// across all replay connections with an explicit byte size (e.g. "64MiB")
	// or a percentage of the effective replay memory limit (e.g. "25%").
	EnvReplayInFlightBudget = "KEPLOY_REPLAY_INFLIGHT_BUDGET"

	// EnvReplaySpillThreshold overrides the payload spill threshold T in bytes
	// (default 4 MiB, floor 64 KiB).
	EnvReplaySpillThreshold = "KEPLOY_REPLAY_SPILL_THRESHOLD"

	// DefaultReplayInFlightMaxBytes caps the default in-flight payload budget
	// at 128 MiB: min(128 MiB, 25% of the effective replay memory limit).
	DefaultReplayInFlightMaxBytes int64 = 128 << 20

	// DefaultReplayInFlightMinBytes floors the computed in-flight byte budget
	// at 4 MiB unless overridden explicitly via EnvReplayInFlightBudget.
	DefaultReplayInFlightMinBytes int64 = 4 << 20

	// DefaultReplayInFlightPercent is the default share (25%) of the effective
	// replay memory limit allocated to in-flight request/response payloads.
	DefaultReplayInFlightPercent = 25

	// DefaultReplaySpillThresholdBytes is the default payload spill threshold
	// (4 MiB).
	DefaultReplaySpillThresholdBytes int64 = integrations.DefaultReplaySpillThresholdBytes

	minReplaySpillThresholdBytes int64 = 64 << 10
	replaySoftLimitPercent             = 90
	minReplaySoftLimitBytes      int64 = 128 << 20
)

// ReplayMemoryLimitInfo describes the real process memory limit and its source.
type ReplayMemoryLimitInfo struct {
	EffectiveBytes int64
	ContainerBytes int64
	Source         string
	Bounded        bool
}

// ReplayMemoryLimitProvider is an optional hook that downstream builds (such as
// enterprise builds with unified cgroup/capture budgets) install at startup to
// supply the process's real memory limit.
type ReplayMemoryLimitProvider func() (ReplayMemoryLimitInfo, bool)

var (
	replayLimitProviderMu sync.RWMutex
	replayLimitProvider   ReplayMemoryLimitProvider
)

// SetReplayMemoryLimitProvider registers fn as the process-wide replay memory
// limit provider and returns a restore function that puts the previous provider
// back.
//
// Boot order: downstream builds (such as enterprise agents with a unified
// cgroup/capture memory budget) must call SetReplayMemoryLimitProvider during
// startup before the first Proxy.Mock, ResolveReplayMemoryBudget, or
// ResolveMockMemoryBudget call, because Proxy lazily caches its ReplayBudget
// via sync.Once.
//
// Unified limit precedence shared by ResolveReplayMemoryBudget and
// ResolveMockMemoryBudget:
//  1. Explicit KEPLOY_REPLAY_MEMORY_LIMIT environment override.
//  2. Registered ReplayMemoryLimitProvider hook.
//  3. Runtime GOMEMLIMIT and container cgroup limit (KEPLOY_MEMORY_LIMIT_BYTES
//     or lowest finite ancestor cgroup limit).
//  4. Native host physical RAM (/proc/meminfo MemTotal).
//  5. Fallback default-1GiB when none of the above can be read.
func SetReplayMemoryLimitProvider(fn ReplayMemoryLimitProvider) (restore func()) {
	replayLimitProviderMu.Lock()
	prev := replayLimitProvider
	replayLimitProvider = fn
	replayLimitProviderMu.Unlock()
	return func() {
		replayLimitProviderMu.Lock()
		replayLimitProvider = prev
		replayLimitProviderMu.Unlock()
	}
}

func currentReplayLimitProvider() ReplayMemoryLimitProvider {
	replayLimitProviderMu.RLock()
	fn := replayLimitProvider
	replayLimitProviderMu.RUnlock()
	return fn
}

// ResolvedReplayBudget holds the single replay memory budget for the agent
// process: the underlying memory limit, the in-flight payload semaphore budget,
// and the payload spill threshold.
type ResolvedReplayBudget struct {
	Limit               ReplayMemoryLimitInfo
	InFlightBytes       int64
	SpillThresholdBytes int64
	Source              string
}

var replayBudgetLogOnce sync.Once

// ResolveReplayMemoryBudget derives one replay memory budget from the real
// container/host limit, optional enterprise provider hook, GOMEMLIMIT, and
// environment overrides.
func ResolveReplayMemoryBudget(logger *zap.Logger) ResolvedReplayBudget {
	b := resolveReplayMemoryBudgetWith(
		os.Getenv(EnvReplayMemoryLimit),
		os.Getenv(EnvReplayInFlightBudget),
		os.Getenv(EnvReplaySpillThreshold),
		currentReplayLimitProvider(),
		memoryguard.ReadContainerMemoryLimit,
		memoryguard.ReadHostMemoryBytes,
		func() int64 { return debug.SetMemoryLimit(-1) },
		logger,
	)
	if logger != nil {
		replayBudgetLogOnce.Do(func() {
			logger.Info("replay memory budget resolved",
				zap.Int64("inFlightBudgetBytes", b.InFlightBytes),
				zap.String("inFlightBudget", FormatMiB(b.InFlightBytes)),
				zap.Int64("spillThresholdBytes", b.SpillThresholdBytes),
				zap.String("spillThreshold", FormatMiB(b.SpillThresholdBytes)),
				zap.Int64("effectiveLimitBytes", b.Limit.EffectiveBytes),
				zap.String("effectiveLimit", FormatMiB(b.Limit.EffectiveBytes)),
				zap.Int64("containerLimitBytes", b.Limit.ContainerBytes),
				zap.String("limitSource", b.Limit.Source),
				zap.String("budgetSource", b.Source),
			)
		})
	}
	return b
}

// effectiveReplayLimit derives the Go heap budget from GOMEMLIMIT and container
// cgroup hard limit using the same monotonic curve as the capture budget:
// finite GOMEMLIMIT (clamped by containerLimit when tighter), else
// max(containerLimit - max(512 MiB, containerLimit/4), min(containerLimit/2, 256 MiB)).
func effectiveReplayLimit(goMemLimit, containerLimit int64) int64 {
	var smallFloor int64
	if containerLimit > 0 {
		smallFloor = min(containerLimit/2, int64(256)<<20)
	}
	if goMemLimit > 0 && goMemLimit < math.MaxInt64 {
		if containerLimit > 0 && containerLimit < goMemLimit {
			return containerLimit
		}
		return goMemLimit
	}
	if containerLimit > 0 {
		reserve := max(int64(512)<<20, containerLimit/4)
		if avail := containerLimit - reserve; avail > smallFloor {
			return avail
		}
		return smallFloor
	}
	return 0
}

func resolveReplayMemoryBudgetWith(
	envLimitRaw, envInFlightRaw, envSpillRaw string,
	provider ReplayMemoryLimitProvider,
	cgroupReader func() (int64, string, bool),
	hostReader func() (int64, bool),
	goMemReader func() int64,
	logger *zap.Logger,
) ResolvedReplayBudget {
	var limitInfo ReplayMemoryLimitInfo

	// 1. Explicit KEPLOY_REPLAY_MEMORY_LIMIT override.
	if raw := strings.TrimSpace(envLimitRaw); raw != "" {
		if parsed, err := parseBudgetBytes(raw); err == nil && parsed > 0 {
			limitInfo = ReplayMemoryLimitInfo{
				EffectiveBytes: parsed,
				Source:         fmt.Sprintf("env-replay-limit(%s)", raw),
				Bounded:        true,
			}
		} else if logger != nil {
			logger.Warn("ignoring invalid KEPLOY_REPLAY_MEMORY_LIMIT value",
				zap.String("value", raw),
			)
		}
	}

	// 2. Registered external limit provider (e.g. unified cgroup/capture budget).
	if limitInfo.EffectiveBytes <= 0 && provider != nil {
		if info, ok := provider(); ok && info.EffectiveBytes > 0 {
			if info.Source == "" {
				info.Source = "provider"
			}
			limitInfo = info
		}
	}

	// 3. Runtime GOMEMLIMIT and container cgroup limit.
	if limitInfo.EffectiveBytes <= 0 {
		var containerBytes int64
		var cgroupSource string
		if cgroupReader != nil {
			if n, src, ok := cgroupReader(); ok && n > 0 {
				containerBytes = n
				cgroupSource = src
			}
		}
		var goMemBytes int64
		if goMemReader != nil {
			if n := goMemReader(); n > 0 && n < math.MaxInt64 {
				goMemBytes = n
			}
		}
		if eff := effectiveReplayLimit(goMemBytes, containerBytes); eff > 0 {
			src := "gomemlimit"
			if goMemBytes <= 0 || (containerBytes > 0 && containerBytes < goMemBytes) {
				src = cgroupSource
			}
			limitInfo = ReplayMemoryLimitInfo{
				EffectiveBytes: eff,
				ContainerBytes: containerBytes,
				Source:         src,
				Bounded:        true,
			}
		}
	}

	// 4. Native host physical RAM (/proc/meminfo MemTotal).
	if limitInfo.EffectiveBytes <= 0 && hostReader != nil {
		if hostBytes, ok := hostReader(); ok && hostBytes > 0 {
			limitInfo = ReplayMemoryLimitInfo{
				EffectiveBytes: hostBytes,
				Source:         "host-meminfo",
				Bounded:        false,
			}
		}
	}

	// 5. Fallback when no limit or host RAM can be read (e.g. non-Linux host).
	if limitInfo.EffectiveBytes <= 0 {
		limitInfo = ReplayMemoryLimitInfo{
			EffectiveBytes: effectiveReplayLimit(0, DefaultMockMemoryLimitBytes),
			ContainerBytes: DefaultMockMemoryLimitBytes,
			Source:         "default-1GiB",
			Bounded:        false,
		}
	}

	// In-flight payload byte budget B = min(128 MiB, 25% of effective limit),
	// floored at 4 MiB unless explicitly overridden.
	inFlight := (limitInfo.EffectiveBytes * DefaultReplayInFlightPercent) / 100
	if inFlight > DefaultReplayInFlightMaxBytes {
		inFlight = DefaultReplayInFlightMaxBytes
	}
	if inFlight < DefaultReplayInFlightMinBytes {
		inFlight = DefaultReplayInFlightMinBytes
	}
	budgetSource := fmt.Sprintf("%s(%d%%)", limitInfo.Source, DefaultReplayInFlightPercent)

	if raw := strings.TrimSpace(envInFlightRaw); raw != "" {
		if strings.HasSuffix(raw, "%") {
			pctStr := strings.TrimSpace(strings.TrimSuffix(raw, "%"))
			pct, err := strconv.ParseFloat(pctStr, 64)
			if err == nil && !math.IsNaN(pct) && !math.IsInf(pct, 0) && pct > 0 && pct <= 100 {
				computed := int64(math.Floor(float64(limitInfo.EffectiveBytes) * pct / 100.0))
				if computed > 0 {
					inFlight = computed
					budgetSource = fmt.Sprintf("env-inflight-percent(%s of %s)", raw, limitInfo.Source)
				}
			} else if logger != nil {
				logger.Warn("ignoring invalid KEPLOY_REPLAY_INFLIGHT_BUDGET percentage",
					zap.String("value", raw),
					zap.Int64("fallbackBytes", inFlight),
				)
			}
		} else if parsed, err := parseBudgetBytes(raw); err == nil && parsed > 0 {
			inFlight = parsed
			budgetSource = fmt.Sprintf("env-inflight-bytes(%s)", raw)
		} else if logger != nil {
			logger.Warn("ignoring invalid KEPLOY_REPLAY_INFLIGHT_BUDGET value",
				zap.String("value", raw),
				zap.Int64("fallbackBytes", inFlight),
			)
		}
	}

	// Spill threshold T (default 4 MiB, floor 64 KiB).
	spill := DefaultReplaySpillThresholdBytes
	if raw := strings.TrimSpace(envSpillRaw); raw != "" {
		if parsed, err := parseBudgetBytes(raw); err == nil && parsed >= minReplaySpillThresholdBytes {
			spill = parsed
		} else if logger != nil {
			logger.Warn("ignoring invalid KEPLOY_REPLAY_SPILL_THRESHOLD value",
				zap.String("value", raw),
				zap.Int64("fallbackBytes", spill),
			)
		}
	}

	return ResolvedReplayBudget{
		Limit:               limitInfo,
		InFlightBytes:       inFlight,
		SpillThresholdBytes: spill,
		Source:              budgetSource,
	}
}

var replaySoftLimitOnce sync.Once

// applySoftMemoryLimitOnMock installs the process-wide GOMEMLIMIT safety net
// once during production replay startup. Under `go test` (testing.Testing()),
// Proxy.Mock skips mutating global GOMEMLIMIT so tests constructing temporary
// Proxy instances never pollute sibling tests' runtime memory limit.
func applySoftMemoryLimitOnMock(logger *zap.Logger) {
	if testing.Testing() {
		return
	}
	replaySoftLimitOnce.Do(func() {
		ApplyReplaySoftMemoryLimit(logger)
	})
}

// ApplyReplaySoftMemoryLimit installs Go's GOMEMLIMIT at 90% of the resolved
// replay memory limit as a safety net when GOMEMLIMIT is unset (and not
// explicitly disabled via GOMEMLIMIT=off). Existing tighter GOMEMLIMIT values
// are preserved untouched, and limits below 128 MiB are skipped to avoid GC
// thrashing.
func ApplyReplaySoftMemoryLimit(logger *zap.Logger) int64 {
	return applyReplaySoftMemoryLimitWith(
		os.LookupEnv,
		ResolveReplayMemoryBudget(logger),
		debug.SetMemoryLimit,
		logger,
	)
}

func applyReplaySoftMemoryLimitWith(
	lookupEnv func(string) (string, bool),
	resolved ResolvedReplayBudget,
	setMemLimit func(int64) int64,
	logger *zap.Logger,
) int64 {
	if lookupEnv != nil {
		if raw, ok := lookupEnv("GOMEMLIMIT"); ok && strings.TrimSpace(raw) == "off" {
			return 0
		}
	}
	if setMemLimit == nil || resolved.Limit.EffectiveBytes <= 0 {
		return 0
	}
	// Do not install a synthetic soft limit from the unreadable fallback.
	if resolved.Limit.Source == "default-1GiB" {
		return 0
	}
	target := (resolved.Limit.EffectiveBytes * replaySoftLimitPercent) / 100
	if target < minReplaySoftLimitBytes {
		return 0
	}
	cur := setMemLimit(-1)
	if cur > 0 && cur < math.MaxInt64 && cur <= target {
		return 0
	}
	setMemLimit(target)
	if logger != nil {
		logger.Info("installed replay Go soft memory limit safety net",
			zap.Int64("softLimitBytes", target),
			zap.String("softLimit", FormatMiB(target)),
			zap.Int64("effectiveLimitBytes", resolved.Limit.EffectiveBytes),
			zap.String("limitSource", resolved.Limit.Source),
		)
	}
	return target
}
