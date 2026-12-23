package memoryguard

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func isolateGuardGlobals(t *testing.T, overheadMB int64) {
	t.Helper()
	origOverhead := fixedOverheadBytes.Swap(mib(overheadMB))
	origBudget := goMemoryBudget.Load()
	t.Cleanup(func() {
		resetAllPressure()
		fixedOverheadBytes.Store(origOverhead)
		goMemoryBudget.Store(origBudget)
		syncMock.SetStartupPressureBudgetForLimit(0)
	})
}

// TestStartupActiveFilePageCacheDoesNotPauseRecording verifies Condition (A):
// on a 1024 MiB sidecar with 500 MiB of cold active_file page cache (e.g.
// GoTLS ELF reads or spill files, workingset_refault_file flat) and 0 mocks,
// the guard must NOT pause recording even when raw working_set reaches >= 95%
// of the effective limit.
func TestStartupActiveFilePageCacheDoesNotPauseRecording(t *testing.T) {
	const (
		limitMB    = 1024
		overheadMB = 64
	)
	isolateGuardGlobals(t, overheadMB)

	// Raw working_set = 980 MiB (effCurrent = 916 MiB >= ceiling 912 MiB),
	// of which 500 MiB is cold active_file page cache (refaultFile flat at 0).
	// Real non-reclaimable memory is only 480 MiB (eff 416 MiB << pause 768 MiB).
	cs := cgroupSample{
		workingSet:  mib(980),
		activeFile:  mib(500),
		refaultFile: 0,
		statOK:      true,
		refaultOK:   true,
		limit:       mib(limitMB),
	}
	m := goMemory{
		objects: mib(60),
		free:    mib(10),
		live:    mib(50),
		goal:    mib(120),
		cycles:  5,
		mapped:  mib(90),
		ok:      true,
	}

	g := &guard{
		logger:       zap.NewNop(),
		limitBytes:   mib(limitMB),
		readCgroup:   func() (cgroupSample, error) { return cs, nil },
		readGoMemory: func() goMemory { return m },
		reclaim:      func() {},
		setMemoryLimit: func(b int64) int64 {
			return b
		},
		clock: func() time.Time { return time.Unix(1_700_000_000, 0) },
	}

	// Multiple samples with flat workingset_refault_file: must never pause.
	for i := 0; i < 3; i++ {
		_, _ = g.sample()
		if g.underPressure {
			held, nextGC := heldAndNext(cs.workingSet, cs.activeFile, m)
			t.Fatalf("sample %d paused on 500 MiB cold active_file page cache (ws=%dMiB activeFile=%dMiB nonReclaimable=%dMiB held=%dMiB next=%dMiB)",
				i, cs.workingSet>>20, cs.activeFile>>20, (cs.workingSet-cs.activeFile)>>20, held>>20, nextGC>>20)
		}
	}
}

// TestHotRefaultingActiveFilePausesAtCeiling verifies Condition (A) and B2
// resume hysteresis: when raw working_set reaches the ceiling AND
// workingset_refault_file rises between samples (hot executable/file pages
// thrashing), the refault-gated backstop pauses recording, holds the pause
// across brief flat-refault ticks (< reclaimCooldown) without flapping or
// calling FreeOSMemory repeatedly, and resumes once refaults stay flat for
// reclaimCooldown.
func TestHotRefaultingActiveFilePausesAtCeiling(t *testing.T) {
	const (
		limitMB    = 1024
		overheadMB = 64
	)
	isolateGuardGlobals(t, overheadMB)

	now := time.Unix(1_700_000_000, 0)
	curRefault := int64(100)
	reclaims := 0
	m := goMemory{objects: mib(60), free: mib(10), live: mib(50), goal: mib(120), cycles: 5, mapped: mib(90), ok: true}

	core, logs := observer.New(zapcore.InfoLevel)
	g := &guard{
		logger:     zap.New(core),
		limitBytes: mib(limitMB),
		readCgroup: func() (cgroupSample, error) {
			return cgroupSample{
				workingSet:  mib(980),
				activeFile:  mib(500),
				refaultFile: curRefault,
				statOK:      true,
				refaultOK:   true,
				limit:       mib(limitMB),
			}, nil
		},
		readGoMemory:   func() goMemory { return m },
		reclaim:        func() { reclaims++ },
		setMemoryLimit: func(b int64) int64 { return b },
		clock:          func() time.Time { return now },
	}

	// Sample 1 establishes baseline refaultFile=100 -> must NOT pause yet.
	_, _ = g.sample()
	if g.underPressure {
		t.Fatalf("sample 1 paused before workingset_refault_file delta was observed")
	}
	// Sample 2 sees refaultFile rise 100 -> 145 at ceiling -> MUST pause.
	now = now.Add(500 * time.Millisecond)
	curRefault = 145
	_, _ = g.sample()
	if !g.underPressure {
		t.Fatalf("sample 2 did not pause when hot active_file refaulted at ceiling")
	}
	pauseLogs := logs.FilterMessageSnippet("Pausing keploy-agent recording due to memory pressure").All()
	if len(pauseLogs) != 1 {
		t.Fatalf("expected 1 pause log, got %d", len(pauseLogs))
	}
	ctx := pauseLogs[0].ContextMap()
	if ctx["backstop_reason"] != "refault_at_ceiling" {
		t.Fatalf("backstop_reason=%v, want refault_at_ceiling", ctx["backstop_reason"])
	}
	if ctx["active_file_bytes"] != mib(500) {
		t.Fatalf("active_file_bytes=%v, want %d", ctx["active_file_bytes"], mib(500))
	}
	if reclaims != 1 {
		t.Fatalf("expected 1 reclaim on entering pause, got %d", reclaims)
	}

	// Flat refaults for < reclaimCooldown (500 ms, 1 s, 4.5 s): must STAY paused
	// without flapping or invoking extra FreeOSMemory calls.
	for _, dt := range []time.Duration{500 * time.Millisecond, 500 * time.Millisecond, 3500 * time.Millisecond} {
		now = now.Add(dt)
		_, _ = g.sample()
		if !g.underPressure {
			t.Fatalf("refault_at_ceiling pause resumed prematurely before reclaimCooldown (elapsed=%v)", now.Sub(g.lastRefaultAt))
		}
	}
	if reclaims != 1 {
		t.Fatalf("expected no extra FreeOSMemory during flat-refault hold, got %d", reclaims)
	}

	// Once reclaimCooldown (5 s) elapses with flat refaults, resume cleanly.
	now = now.Add(500 * time.Millisecond)
	_, _ = g.sample()
	if g.underPressure {
		t.Fatalf("expected refault_at_ceiling pause to resume after reclaimCooldown of flat refaults")
	}
}

// TestMissingRefaultStatFallsBackToRawCeilingBackstop verifies Condition (A)
// and B2 resume hysteresis: on cgroup v1 / kernels without
// workingset_refault_file, the guard keeps the raw working_set >= ceiling
// backstop, holds paused if usage drops only 1 byte below ceiling (above
// resumeThreshold), and resumes only once effCurrent <= resumeThreshold.
func TestMissingRefaultStatFallsBackToRawCeilingBackstop(t *testing.T) {
	isolateGuardGlobals(t, 64)

	ws := mib(980) // effCurrent = 916 MiB >= ceiling 912 MiB
	m := goMemory{objects: mib(60), free: mib(10), live: mib(50), goal: mib(120), cycles: 5, mapped: mib(90), ok: true}

	core, logs := observer.New(zapcore.InfoLevel)
	g := &guard{
		logger:     zap.New(core),
		limitBytes: mib(1024),
		readCgroup: func() (cgroupSample, error) {
			return cgroupSample{
				workingSet: ws,
				activeFile: mib(500),
				statOK:     true,
				refaultOK:  false,
				limit:      mib(1024),
			}, nil
		},
		readGoMemory:   func() goMemory { return m },
		reclaim:        func() {},
		setMemoryLimit: func(b int64) int64 { return b },
		clock:          func() time.Time { return time.Unix(1_700_000_000, 0) },
	}

	_, _ = g.sample()
	if !g.underPressure {
		t.Fatalf("expected raw ceiling backstop pause when workingset_refault_file is unavailable")
	}
	pauseLogs := logs.FilterMessageSnippet("Pausing keploy-agent recording due to memory pressure").All()
	if len(pauseLogs) != 1 || pauseLogs[0].ContextMap()["backstop_reason"] != "raw_ceiling_no_refault_stat" {
		t.Fatalf("expected backstop_reason=raw_ceiling_no_refault_stat, got %v", pauseLogs)
	}

	// Dropping 1 byte below ceiling (still well above resumeThreshold 672 MiB)
	// must NOT resume or flap.
	dec := evaluateMemory(ws, mib(1024), mib(64))
	ws = dec.ceiling + dec.overhead - 1
	_, _ = g.sample()
	if !g.underPressure {
		t.Fatalf("raw_ceiling_no_refault_stat resumed 1 byte below ceiling instead of waiting for resumeThreshold")
	}

	// Dropping to resumeThreshold resumes cleanly.
	ws = dec.resumeThreshold + dec.overhead
	_, _ = g.sample()
	if g.underPressure {
		t.Fatalf("raw_ceiling_no_refault_stat stayed paused after dropping to resumeThreshold")
	}
}

// TestReadCgroupSampleParsesWorkingsetRefaultFile verifies cgroup v2 memory.stat
// parsing for workingset_refault_file (present, malformed, and absent on v1).
func TestReadCgroupSampleParsesWorkingsetRefaultFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	curPath := filepath.Join(dir, "memory.current")
	limPath := filepath.Join(dir, "memory.max")
	if err := os.WriteFile(curPath, []byte("500\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(limPath, []byte("1073741824\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "memory.stat"),
		[]byte("inactive_file 30\nactive_file 20\nworkingset_refault_file 77\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cs, err := readCgroupSample(curPath, limPath)
	if err != nil {
		t.Fatalf("readCgroupSample: %v", err)
	}
	if !cs.refaultOK || cs.refaultFile != 77 || cs.activeFile != 20 || cs.workingSet != 470 {
		t.Fatalf("got %+v, want ws=470 activeFile=20 refaultFile=77 refaultOK=true", cs)
	}

	// Malformed workingset_refault_file must keep refaultOK=false (fail conservative).
	if err := os.WriteFile(filepath.Join(dir, "memory.stat"),
		[]byte("inactive_file 30\nactive_file 20\nworkingset_refault_file bogus\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	csBad, err := readCgroupSample(curPath, limPath)
	if err != nil {
		t.Fatalf("readCgroupSample malformed: %v", err)
	}
	if csBad.refaultOK || csBad.refaultFile != 0 {
		t.Fatalf("got %+v, want refaultOK=false refaultFile=0 on malformed stat", csBad)
	}

	// Without workingset_refault_file (e.g. cgroup v1): refaultOK must be false.
	if err := os.WriteFile(filepath.Join(dir, "memory.stat"),
		[]byte("inactive_file 30\nactive_file 20\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cs2, err := readCgroupSample(curPath, limPath)
	if err != nil {
		t.Fatalf("readCgroupSample v1: %v", err)
	}
	if cs2.refaultOK || cs2.refaultFile != 0 {
		t.Fatalf("got %+v, want refaultOK=false refaultFile=0", cs2)
	}
}

// TestStartupGoMemLimitBelowPauseThreshold verifies Condition (C):
// GOMEMLIMIT (both derived and fallback goMemTarget) stays strictly below the
// pause threshold across 512 MiB, 1024 MiB, and 4096 MiB limits so Go collects
// garbage before crossing pauseThreshold.
func TestStartupGoMemLimitBelowPauseThreshold(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		limitMB    int64
		overheadMB int64
		nonGoMB    int64
	}{
		{name: "512 MiB low-latency 64 MiB ring", limitMB: 512, overheadMB: 64, nonGoMB: 120},
		{name: "1024 MiB low-latency 64 MiB ring", limitMB: 1024, overheadMB: 64, nonGoMB: 250},
		{name: "1024 MiB low-latency 256 MiB ring", limitMB: 1024, overheadMB: 256, nonGoMB: 453},
		{name: "4096 MiB proxy", limitMB: 4096, overheadMB: 0, nonGoMB: 50},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dec := evaluateMemory(mib(tc.nonGoMB+80), mib(tc.limitMB), mib(tc.overheadMB))
			if dec.goMemTarget >= dec.pauseThreshold {
				t.Fatalf("fallback goMemTarget (%d MiB) >= pauseThreshold (%d MiB)", dec.goMemTarget>>20, dec.pauseThreshold>>20)
			}
			cs := cgroupSample{
				workingSet: mib(tc.nonGoMB + 90),
				activeFile: mib(10),
				statOK:     true,
				limit:      mib(tc.limitMB),
			}
			m := goMemory{objects: mib(50), free: mib(10), live: mib(40), goal: mib(100), cycles: 3, mapped: mib(80), ok: true}
			sl := deriveSoftLimit(dec, cs, m)
			rawPause := dec.pauseThreshold + dec.overhead
			if sl.nonGo+sl.bytes > rawPause {
				t.Fatalf("derived GOMEMLIMIT (%d MiB) + nonGo (%d MiB) = %d MiB > rawPause (%d MiB)",
					sl.bytes>>20, sl.nonGo>>20, (sl.nonGo+sl.bytes)>>20, rawPause>>20)
			}
		})
	}
}

// TestRealOOMBoundPausesBeforeKillAt512And1024MiB verifies Condition (A):
// even with active_file excluded from held, a real live-memory ramp inside a
// 512 MiB or 1024 MiB container MUST pause recording strictly BEFORE reaching
// the container memory limit (preventing kernel OOM-kill).
func TestRealOOMBoundPausesBeforeKillAt512And1024MiB(t *testing.T) {
	for _, limitMB := range []int64{512, 1024} {
		t.Run(fmt.Sprintf("%dMiB", limitMB), func(t *testing.T) {
			isolateGuardGlobals(t, 64)

			// Simulate a real container with 120 MiB non-Go (incl. 64 MiB ring)
			// plus 100 MiB cold active_file cache, while live Go heap grows
			// monotonically toward limitMB.
			const nonGoMB = 120
			const coldCacheMB = 100
			liveMB := int64(40)
			dec := evaluateMemory(0, mib(limitMB), mib(64))
			if !dec.viable {
				t.Fatalf("limit %d MiB must be viable", limitMB)
			}
			g := &guard{
				logger:     zap.NewNop(),
				limitBytes: mib(limitMB),
				readCgroup: func() (cgroupSample, error) {
					ws := mib(nonGoMB + coldCacheMB + liveMB)
					return cgroupSample{
						workingSet:  ws,
						activeFile:  mib(coldCacheMB),
						refaultFile: 0,
						statOK:      true,
						refaultOK:   true,
						limit:       mib(limitMB),
					}, nil
				},
				readGoMemory: func() goMemory {
					return goMemory{
						objects: mib(liveMB),
						free:    0,
						live:    mib(liveMB),
						goal:    mib(liveMB * 2),
						cycles:  5,
						mapped:  mib(liveMB + 10),
						ok:      true,
					}
				},
				reclaim:        func() {},
				setMemoryLimit: func(b int64) int64 { return b },
				clock:          func() time.Time { return time.Unix(1_700_000_000, 0) },
			}

			var pausedAtNonReclaimable int64
			for step := int64(40); step <= limitMB; step += 16 {
				liveMB = step
				_, _ = g.sample()
				if g.underPressure {
					pausedAtNonReclaimable = nonGoMB + liveMB
					break
				}
			}
			if pausedAtNonReclaimable == 0 {
				t.Fatalf("limit %d MiB: guard failed to pause before reaching OOM limit", limitMB)
			}
			if pausedAtNonReclaimable >= limitMB {
				t.Fatalf("limit %d MiB: guard paused only at %d MiB (>= limit, too late to prevent OOM)", limitMB, pausedAtNonReclaimable)
			}
			// Verify startup pressure budget was propagated from dec.effLimit.
			wantStartupCap := syncMock.StartupPressureBudgetForLimit(dec.effLimit)
			if got := syncMock.StartupPressureBudgetBytes(); got != wantStartupCap {
				t.Fatalf("startup pressure budget = %d, want %d for effLimit %d", got, wantStartupCap, dec.effLimit)
			}
		})
	}
}

// TestBackstopPausedLatchedAcrossTransientNormalPauseTick verifies that once a
// raw-ceiling refault backstop pause is active, a transient normalPause tick
// cannot clobber g.backstopPaused and cause premature resume before
// reclaimCooldown elapses.
func TestBackstopPausedLatchedAcrossTransientNormalPauseTick(t *testing.T) {
	isolateGuardGlobals(t, 64)

	now := time.Unix(1_700_000_000, 0)
	ws := mib(980) // effCurrent = 916 MiB >= ceiling 912 MiB
	activeFile := mib(500)
	refaults := int64(100)
	m := goMemory{objects: mib(60), free: mib(10), live: mib(50), goal: mib(120), cycles: 5, mapped: mib(90), ok: true}

	g := &guard{
		logger:     zap.NewNop(),
		limitBytes: mib(1024),
		readCgroup: func() (cgroupSample, error) {
			return cgroupSample{
				workingSet:  ws,
				activeFile:  activeFile,
				refaultFile: refaults,
				statOK:      true,
				refaultOK:   true,
				limit:       mib(1024),
			}, nil
		},
		readGoMemory:   func() goMemory { return m },
		reclaim:        func() {},
		setMemoryLimit: func(b int64) int64 { return b },
		clock:          func() time.Time { return now },
	}

	// Baseline tick sets prevRefaultFile=100; rising refault triggers refault_at_ceiling backstop.
	_, _ = g.sample()
	now = now.Add(500 * time.Millisecond)
	refaults = 150
	_, _ = g.sample()
	if !g.underPressure || !g.backstopPaused {
		t.Fatalf("expected backstop pause active, got underPressure=%v backstopPaused=%v", g.underPressure, g.backstopPaused)
	}

	// Transient normalPause tick (activeFile drops to 0 -> heldEff >= pauseThreshold)
	// must NOT clear backstopPaused.
	now = now.Add(500 * time.Millisecond)
	activeFile = 0
	_, _ = g.sample()
	if !g.underPressure || !g.backstopPaused {
		t.Fatalf("transient normalPause tick clobbered backstopPaused: underPressure=%v backstopPaused=%v", g.underPressure, g.backstopPaused)
	}

	// Immediately afterward (1s < reclaimCooldown 5s), activeFile returns and ws
	// drops 1 byte under ceiling: guard must STAY paused until reclaimCooldown.
	dec := evaluateMemory(ws, mib(1024), mib(64))
	now = now.Add(500 * time.Millisecond)
	activeFile = mib(500)
	ws = dec.ceiling + dec.overhead - 1
	_, _ = g.sample()
	if !g.underPressure {
		t.Fatalf("guard resumed prematurely before reclaimCooldown after transient normalPause tick")
	}

	// After reclaimCooldown (5s) with flat refaults, guard resumes cleanly and clears backstopPaused.
	now = now.Add(reclaimCooldown)
	_, _ = g.sample()
	if g.underPressure || g.backstopPaused {
		t.Fatalf("expected clean resume after reclaimCooldown, got underPressure=%v backstopPaused=%v", g.underPressure, g.backstopPaused)
	}
}
