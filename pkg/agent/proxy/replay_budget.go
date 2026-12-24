package proxy

import (
	"fmt"
	"math"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/memoryguard"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.uber.org/zap"
)

const (
	// DefaultReplayInFlightMaxBytes caps the default in-flight payload budget
	// at 128 MiB: min(128 MiB, 25% of the effective replay memory limit).
	DefaultReplayInFlightMaxBytes int64 = 128 << 20

	// DefaultReplayInFlightMinBytes floors the computed in-flight byte budget
	// at 4 MiB.
	DefaultReplayInFlightMinBytes int64 = 4 << 20

	// DefaultReplayInFlightPercent is the default share (25%) of the effective
	// replay memory limit allocated to in-flight request/response payloads.
	DefaultReplayInFlightPercent = 25

	// DefaultReplaySpillThresholdBytes is the default payload spill threshold
	// (4 MiB).
	DefaultReplaySpillThresholdBytes int64 = integrations.DefaultReplaySpillThresholdBytes

	// DefaultReplayPressurePercent is the container-limit memory watermark
	// (75%) below which concurrent replay decoding and in-flight transfers
	// run in parallel as on main without serializing onto the solo token.
	DefaultReplayPressurePercent = 75

	replaySoftLimitPercent        = 90
	minReplaySoftLimitBytes int64 = 128 << 20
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
// Limit precedence for ResolveReplayMemoryBudget:
//  1. Registered ReplayMemoryLimitProvider hook.
//  2. Runtime GOMEMLIMIT and container cgroup limit (KEPLOY_MEMORY_LIMIT_BYTES
//     or lowest finite ancestor cgroup limit).
//  3. Native host physical RAM (/proc/meminfo MemTotal).
//  4. Fallback default-1GiB when none of the above can be read.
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
// the payload spill threshold, and the container-pressure watermark (75% of the
// container limit when bounded, or math.MaxInt64 when no container limit is
// known).
type ResolvedReplayBudget struct {
	Limit               ReplayMemoryLimitInfo
	InFlightBytes       int64
	SpillThresholdBytes int64
	PressureLimitBytes  int64
	Source              string
}

var (
	replayBudgetLogOnce      sync.Once
	installedReplaySoftLimit atomic.Int64
)

func readUserGoMemLimit() int64 {
	return filterSelfInstalledGoMemLimit(debug.SetMemoryLimit(-1), installedReplaySoftLimit.Load())
}

func filterSelfInstalledGoMemLimit(cur, selfInstalled int64) int64 {
	if selfInstalled > 0 && cur == selfInstalled {
		return math.MaxInt64
	}
	return cur
}

// ResolveReplayMemoryBudget derives one replay memory budget from the real
// container/host limit, optional enterprise provider hook, and GOMEMLIMIT.
func ResolveReplayMemoryBudget(logger *zap.Logger) ResolvedReplayBudget {
	b := resolveReplayMemoryBudgetWith(
		currentReplayLimitProvider(),
		memoryguard.ReadContainerMemoryLimit,
		memoryguard.ReadHostMemoryBytes,
		readUserGoMemLimit,
	)
	if logger != nil {
		replayBudgetLogOnce.Do(func() {
			logger.Info("replay memory budget resolved",
				zap.Int64("inFlightBudgetBytes", b.InFlightBytes),
				zap.String("inFlightBudget", FormatMiB(b.InFlightBytes)),
				zap.Int64("spillThresholdBytes", b.SpillThresholdBytes),
				zap.String("spillThreshold", FormatMiB(b.SpillThresholdBytes)),
				zap.Int64("pressureLimitBytes", b.PressureLimitBytes),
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
	provider ReplayMemoryLimitProvider,
	cgroupReader func() (int64, string, bool),
	hostReader func() (int64, bool),
	goMemReader func() int64,
) ResolvedReplayBudget {
	var limitInfo ReplayMemoryLimitInfo

	// 1. Registered external limit provider (e.g. unified cgroup/capture budget).
	if provider != nil {
		if info, ok := provider(); ok && info.EffectiveBytes > 0 {
			if info.Source == "" {
				info.Source = "provider"
			}
			limitInfo = info
		}
	}

	// 2. Runtime GOMEMLIMIT and container cgroup limit.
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

	// 3. Native host physical RAM (/proc/meminfo MemTotal).
	if limitInfo.EffectiveBytes <= 0 && hostReader != nil {
		if hostBytes, ok := hostReader(); ok && hostBytes > 0 {
			limitInfo = ReplayMemoryLimitInfo{
				EffectiveBytes: hostBytes,
				Source:         "host-meminfo",
				Bounded:        false,
			}
		}
	}

	// 4. Fallback when no limit or host RAM can be read (e.g. non-Linux host).
	if limitInfo.EffectiveBytes <= 0 {
		limitInfo = ReplayMemoryLimitInfo{
			EffectiveBytes: effectiveReplayLimit(0, DefaultMockMemoryLimitBytes),
			ContainerBytes: DefaultMockMemoryLimitBytes,
			Source:         "default-1GiB",
			Bounded:        false,
		}
	}

	// In-flight payload byte budget B = min(128 MiB, 25% of effective limit),
	// floored at 4 MiB.
	inFlight := (limitInfo.EffectiveBytes * DefaultReplayInFlightPercent) / 100
	if inFlight > DefaultReplayInFlightMaxBytes {
		inFlight = DefaultReplayInFlightMaxBytes
	}
	if inFlight < DefaultReplayInFlightMinBytes {
		inFlight = DefaultReplayInFlightMinBytes
	}
	budgetSource := fmt.Sprintf("%s(%d%%)", limitInfo.Source, DefaultReplayInFlightPercent)

	// Container-pressure threshold: 75% of the container limit when bounded
	// (or 75% of an explicit user GOMEMLIMIT when no container cgroup exists).
	// When no container limit is known (unbounded host or default-1GiB), set
	// math.MaxInt64 so bodies decode and run in parallel as on main.
	pressureLimit := int64(math.MaxInt64)
	if limitInfo.Bounded {
		base := limitInfo.ContainerBytes
		if base <= 0 {
			base = limitInfo.EffectiveBytes
		}
		if base > 0 {
			pressureLimit = (base * DefaultReplayPressurePercent) / 100
		}
	}

	return ResolvedReplayBudget{
		Limit:               limitInfo,
		InFlightBytes:       inFlight,
		SpillThresholdBytes: DefaultReplaySpillThresholdBytes,
		PressureLimitBytes:  pressureLimit,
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

// ApplyReplaySoftMemoryLimit installs Go's GOMEMLIMIT at 90% of the container
// cgroup memory limit as a safety net when running inside a memory-bounded
// container with GOMEMLIMIT unset (and not explicitly disabled via
// GOMEMLIMIT=off). Unbounded hosts are left untouched so host-level defaults
// (such as ResolveMockMemoryBudget's 1 GiB default) are never inflated, and
// using 90% of the container cgroup limit (rather than 90% of the smaller
// effective heap curve) avoids GC thrashing or shrinking downstream budgets
// such as matcher/learn. Existing tighter GOMEMLIMIT values are preserved
// untouched, and targets below 128 MiB are skipped.
func ApplyReplaySoftMemoryLimit(logger *zap.Logger) int64 {
	target := applyReplaySoftMemoryLimitWith(
		os.LookupEnv,
		ResolveReplayMemoryBudget(logger),
		debug.SetMemoryLimit,
		logger,
	)
	if target > 0 {
		installedReplaySoftLimit.Store(target)
	}
	return target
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
	if setMemLimit == nil || !resolved.Limit.Bounded || resolved.Limit.ContainerBytes <= 0 {
		return 0
	}
	// Do not install a synthetic soft limit from the unreadable fallback.
	if resolved.Limit.Source == "default-1GiB" {
		return 0
	}
	target := (resolved.Limit.ContainerBytes * replaySoftLimitPercent) / 100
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
			zap.Int64("containerLimitBytes", resolved.Limit.ContainerBytes),
			zap.String("limitSource", resolved.Limit.Source),
		)
	}
	return target
}
