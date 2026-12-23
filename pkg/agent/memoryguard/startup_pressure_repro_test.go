package memoryguard

import (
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
		syncMock.ResetStartupPressureLimits()
		fixedOverheadBytes.Store(origOverhead)
		goMemoryBudget.Store(origBudget)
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

// TestMissingRefaultStatFallsBackToRawCeilingBackstop verifies that when the
// kernel does not report workingset_refault_file, the guard keeps the
// raw working_set >= ceiling backstop (gated on rawHeldEff >= pauseThreshold),
// holds paused if usage drops only 1 byte below ceiling (above
// resumeThreshold), and resumes once rawHeldEff <= resumeThreshold.
func TestMissingRefaultStatFallsBackToRawCeilingBackstop(t *testing.T) {
	isolateGuardGlobals(t, 64)

	ws := mib(980) // effCurrent = 916 MiB >= ceiling 912 MiB; rawHeldEff = 906 MiB >= pause 768 MiB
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

	// Dropping 1 byte below ceiling (rawHeldEff still well above resumeThreshold 672 MiB)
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

// TestReadCgroupSampleParsesWorkingsetRefaultFile verifies memory.stat parsing
// for workingset_refault_file when reported by the kernel (cgroup v2 5.9+ and
// cgroup v1 6.1+), when malformed, and when absent (older kernels).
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

	// cgroup v1 on Linux 6.1+ also reports workingset_refault_file alongside
	// v1-style keys (total_inactive_file, total_active_file, cache, rss).
	v1Dir := t.TempDir()
	v1Cur := filepath.Join(v1Dir, "memory.usage_in_bytes")
	v1Lim := filepath.Join(v1Dir, "memory.limit_in_bytes")
	if err := os.WriteFile(v1Cur, []byte("1000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v1Lim, []byte("1073741824\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v1Dir, "memory.stat"),
		[]byte("cache 300\nrss 700\ninactive_file 100\nactive_file 200\nworkingset_refault_file 42\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	csV1, err := readCgroupSample(v1Cur, v1Lim)
	if err != nil {
		t.Fatalf("readCgroupSample cgroup v1 6.1+: %v", err)
	}
	if !csV1.refaultOK || csV1.refaultFile != 42 || csV1.activeFile != 200 || csV1.workingSet != 900 {
		t.Fatalf("cgroup v1 6.1+ got %+v, want ws=900 activeFile=200 refaultFile=42 refaultOK=true", csV1)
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

	// Without workingset_refault_file (e.g. older kernel): refaultOK must be false.
	if err := os.WriteFile(filepath.Join(dir, "memory.stat"),
		[]byte("inactive_file 30\nactive_file 20\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cs2, err := readCgroupSample(curPath, limPath)
	if err != nil {
		t.Fatalf("readCgroupSample missing counter: %v", err)
	}
	if cs2.refaultOK || cs2.refaultFile != 0 {
		t.Fatalf("got %+v, want refaultOK=false refaultFile=0", cs2)
	}
}

// TestOOMBoundPausesAtExactThreshold verifies that even with active_file
// excluded from held, a live-memory ramp pauses at the EXACT literal pause
// threshold across 256 MiB (proxy), 512 MiB (low-latency), 1024 MiB
// (low-latency & proxy), 4096 MiB (low-latency), and without the refault
// counter.
func TestOOMBoundPausesAtExactThreshold(t *testing.T) {
	type tc struct {
		name              string
		limitMB           int64
		overheadMB        int64
		nonGoMB           int64
		coldCacheMB       int64
		refaultOK         bool
		wantPauseNonRecMB int64 // exact literal non-reclaimable MiB at first pause (nonGoMB + liveMB)
	}
	cases := []tc{
		// 256 MiB proxy (0 ring): effLimit=256, pauseThreshold=floor(256*0.8)=204.8 MiB -> 205 MiB non-reclaimable.
		{name: "256MiB_proxy", limitMB: 256, overheadMB: 0, nonGoMB: 40, coldCacheMB: 30, refaultOK: true, wantPauseNonRecMB: 205},
		// 512 MiB low-latency (64 MiB ring): effLimit=448, pauseThreshold=320 MiB -> 320 + 64 = 384 MiB non-reclaimable.
		{name: "512MiB_lowlatency", limitMB: 512, overheadMB: 64, nonGoMB: 120, coldCacheMB: 100, refaultOK: true, wantPauseNonRecMB: 384},
		// 1024 MiB low-latency (64 MiB ring): effLimit=960, pauseThreshold=768 MiB -> 768 + 64 = 832 MiB non-reclaimable.
		{name: "1024MiB_lowlatency", limitMB: 1024, overheadMB: 64, nonGoMB: 120, coldCacheMB: 100, refaultOK: true, wantPauseNonRecMB: 832},
		// 1024 MiB proxy (0 ring): effLimit=1024, pauseThreshold=floor(1024*0.8)=819.2 MiB -> 820 MiB non-reclaimable.
		{name: "1024MiB_proxy", limitMB: 1024, overheadMB: 0, nonGoMB: 100, coldCacheMB: 100, refaultOK: true, wantPauseNonRecMB: 820},
		// 4096 MiB low-latency (64 MiB ring): effLimit=4032, pauseThreshold=floor(4032*0.8)=3225.6 MiB -> 3226 + 64 = 3290 MiB.
		{name: "4096MiB_lowlatency", limitMB: 4096, overheadMB: 64, nonGoMB: 200, coldCacheMB: 400, refaultOK: true, wantPauseNonRecMB: 3290},
		// 1024 MiB low-latency WITHOUT refault counter (200 MiB cold cache):
		// effLimit=960, ceiling=912 MiB; raw ws hits ceiling (976 MiB) at nonRec=776 MiB,
		// where rawHeldEff = 776 - 64 + 200 = 912 >= 768 -> raw_ceiling_no_refault_stat pauses at exact 776 MiB.
		{name: "1024MiB_lowlatency_missing_refault_counter", limitMB: 1024, overheadMB: 64, nonGoMB: 120, coldCacheMB: 200, refaultOK: false, wantPauseNonRecMB: 776},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			isolateGuardGlobals(t, c.overheadMB)
			liveMB := int64(1)
			g := &guard{
				logger:     zap.NewNop(),
				limitBytes: mib(c.limitMB),
				readCgroup: func() (cgroupSample, error) {
					return cgroupSample{
						workingSet:  mib(c.nonGoMB + c.coldCacheMB + liveMB),
						activeFile:  mib(c.coldCacheMB),
						refaultFile: 0,
						statOK:      true,
						refaultOK:   c.refaultOK,
						limit:       mib(c.limitMB),
					}, nil
				},
				readGoMemory: func() goMemory {
					// Zero garbage (objects == live) and tight goal so nextEff does not fire ahead of heldEff.
					return goMemory{
						objects: mib(liveMB),
						free:    0,
						live:    mib(liveMB),
						goal:    mib(liveMB + 4),
						cycles:  5,
						mapped:  mib(liveMB + 4),
						ok:      true,
					}
				},
				reclaim:        func() {},
				setMemoryLimit: func(b int64) int64 { return b },
				clock:          func() time.Time { return time.Unix(1_700_000_000, 0) },
			}

			var pausedAt int64
			for step := int64(1); step <= c.limitMB; step++ {
				liveMB = step
				_, _ = g.sample()
				if g.underPressure {
					pausedAt = c.nonGoMB + liveMB
					break
				}
			}
			if pausedAt != c.wantPauseNonRecMB {
				t.Fatalf("%s: paused at non-reclaimable %d MiB, want exact %d MiB", c.name, pausedAt, c.wantPauseNonRecMB)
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
