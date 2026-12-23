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

// sawtoothSim drives guard.sample() with real cgroup files, a virtual clock,
// and a real Go heap GC sawtooth (objects growing to goal=2*live, GC freeing
// garbage into free heap, FreeOSMemory returning free heap).
type sawtoothSim struct {
	limit, ring, nonGo, live, active float64 // MiB; nonGo excludes the ring
	pausedLive                       float64 // share of live left while paused
	refaultOK                        bool
	refaultEvery                     time.Duration
	allocRec, allocPaused            float64 // MiB/s
	hook                             func(at time.Duration, s *sawtoothSim, dir string) (skipWrite bool)
	refault                          int64
}

type sawtoothRes struct {
	pausedPct       float64
	pauses, resumes int
	pausedAtEnd     bool
	fastPolls       int
	totalPolls      int
	reason          any
}

func (s *sawtoothSim) run(t *testing.T, d time.Duration) sawtoothRes {
	t.Helper()
	orig := fixedOverheadBytes.Swap(int64(s.ring) << 20)
	origB := goMemoryBudget.Load()
	defer func() {
		resetAllPressure()
		syncMock.ResetStartupPressureLimits()
		fixedOverheadBytes.Store(orig)
		goMemoryBudget.Store(origB)
	}()

	dir := t.TempDir()
	cur, lim := filepath.Join(dir, "memory.current"), filepath.Join(dir, "memory.max")
	w := func(p, v string) {
		if err := os.WriteFile(p, []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	b := func(m float64) int64 { return int64(m * (1 << 20)) }
	w(lim, fmt.Sprint(b(s.limit)))

	core, logs := observer.New(zapcore.InfoLevel)
	t0 := time.Unix(1_700_000_000, 0)
	at := time.Duration(0)
	objects, free, live, cycles := s.live, 0.0, s.live, uint64(5)
	gc := func(l float64) { free += max(objects-l, 0); objects = l; live = l; cycles++ }

	g := &guard{
		logger:            zap.New(core),
		limitBytes:        b(s.limit),
		memoryCurrentPath: cur,
		limitPath:         lim,
		setMemoryLimit:    func(v int64) int64 { return v },
		clock:             func() time.Time { return t0.Add(at) },
	}
	curLive := func() float64 {
		if g.underPressure {
			return s.live * s.pausedLive
		}
		return s.live
	}
	g.reclaim = func() { gc(curLive()); free = 0 }
	g.readGoMemory = func() goMemory {
		return goMemory{
			objects: b(objects),
			free:    b(free),
			live:    b(live),
			goal:    b(2 * live),
			cycles:  cycles,
			mapped:  b(objects + free),
			ok:      true,
		}
	}

	var r sawtoothRes
	var paused time.Duration
	lastRef := time.Duration(0)
	for at < d {
		total := s.ring + s.nonGo + objects + free + s.active
		if total > s.limit {
			s.active = max(s.active-(total-s.limit), 0)
			total = s.ring + s.nonGo + objects + free + s.active
		}
		if s.refaultEvery > 0 && at-lastRef >= s.refaultEvery {
			s.refault++
			lastRef = at
		}
		skip := false
		if s.hook != nil {
			skip = s.hook(at, s, dir)
		}
		if !skip {
			w(cur, fmt.Sprint(b(total)))
			st := fmt.Sprintf("inactive_file 0\nactive_file %d\n", b(s.active))
			if s.refaultOK {
				st += fmt.Sprintf("workingset_refault_file %d\n", s.refault)
			}
			w(filepath.Join(dir, "memory.stat"), st)
		}
		next, more := g.sample()
		if !more {
			break
		}
		r.totalPolls++
		if next == bandCheckInterval {
			r.fastPolls++
		}
		if g.underPressure {
			paused += next
		}
		at += next
		rate := s.allocRec
		if g.underPressure {
			rate = s.allocPaused
		}
		grow := rate * next.Seconds()
		objects += grow
		free = max(free-grow, 0)
		if objects >= 2*live {
			gc(curLive())
		}
	}
	r.pausedPct = 100 * paused.Seconds() / d.Seconds()
	p := logs.FilterMessageSnippet("Pausing keploy-agent recording").All()
	r.pauses, r.resumes = len(p), logs.FilterMessageSnippet("Cleared keploy-agent memory pressure").Len()
	if len(p) > 0 {
		r.reason = p[0].ContextMap()["backstop_reason"]
	}
	r.pausedAtEnd = g.underPressure
	return r
}

func baseSawtooth() sawtoothSim {
	return sawtoothSim{
		limit: 1024, ring: 64, nonGo: 200, live: 220, active: 300,
		pausedLive: 1, allocRec: 40, allocPaused: 2,
	}
}

// TestMemoryGuardSawtoothAndRefaultLatchParity verifies that ordinary Go GC
// garbage sawtooths pushing raw working_set over the ceiling NEVER falsely
// pause or latch recording (whether the kernel reports workingset_refault_file
// or not), that below-ceiling refault trickles never keep a backstop pause
// latched forever, and that idle cold cache does not spin at 20 Hz.
func TestMemoryGuardSawtoothAndRefaultLatchParity(t *testing.T) {
	t.Run("ordinary_gc_sawtooth_zero_pauses_with_and_without_refault_counter", func(t *testing.T) {
		cases := []struct {
			name string
			mod  func(*sawtoothSim)
		}{
			{"no_refault_counter", func(s *sawtoothSim) {}},
			{"with_counter_flat", func(s *sawtoothSim) { s.refaultOK = true }},
			{"with_counter_page_every_4s", func(s *sawtoothSim) { s.refaultOK = true; s.refaultEvery = 4 * time.Second }},
			{"with_counter_page_every_30s", func(s *sawtoothSim) { s.refaultOK = true; s.refaultEvery = 30 * time.Second }},
			{"with_counter_10s_burst_then_flat", func(s *sawtoothSim) {
				s.refaultOK = true
				s.hook = func(at time.Duration, s *sawtoothSim, _ string) bool {
					if at > 60*time.Second && at < 70*time.Second {
						s.refault++
					}
					return false
				}
			}},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				s := baseSawtooth()
				c.mod(&s)
				res := s.run(t, 10*time.Minute)
				if res.pausedPct != 0 || res.pauses != 0 || res.resumes != 0 || res.pausedAtEnd {
					t.Fatalf("%s: paused=%.2f%% pauses=%d resumes=%d pausedAtEnd=%v reason=%v, want 0%% / 0 / 0 / false",
						c.name, res.pausedPct, res.pauses, res.resumes, res.pausedAtEnd, res.reason)
				}
				// Non-file working set stays below pauseThreshold (768 MiB) on
				// average; cold active_file alone must not force 20 Hz polling.
				if res.fastPolls > res.totalPolls/2 {
					t.Fatalf("%s: excessive 20 Hz polling on cold cache: fast=%d total=%d", c.name, res.fastPolls, res.totalPolls)
				}
			})
		}
	})

	t.Run("below_ceiling_refault_trickle_resumes_after_cooldown", func(t *testing.T) {
		isolateGuardGlobals(t, 64)
		now := time.Unix(1_700_000_000, 0)
		ws := mib(980) // effCurrent = 916 >= ceiling 912; rawHeldEff = 906 >= pause 768
		refault := int64(100)
		m := goMemory{objects: mib(60), free: mib(10), live: mib(50), goal: mib(120), cycles: 5, mapped: mib(90), ok: true}

		g := &guard{
			logger:     zap.NewNop(),
			limitBytes: mib(1024),
			readCgroup: func() (cgroupSample, error) {
				return cgroupSample{
					workingSet:  ws,
					activeFile:  mib(500),
					refaultFile: refault,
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

		// Baseline + ceiling refault -> pauses.
		_, _ = g.sample()
		now = now.Add(500 * time.Millisecond)
		refault = 120
		_, _ = g.sample()
		if !g.underPressure || !g.backstopPaused {
			t.Fatalf("expected refault_at_ceiling pause, got underPressure=%v backstopPaused=%v", g.underPressure, g.backstopPaused)
		}

		// Usage drops well below ceiling (780 MiB total -> effCurrent 716 MiB < 912 ceiling),
		// while 1 file page refaults every 2 s (< reclaimCooldown 5 s). Because
		// lastRefaultAt updates ONLY at/over ceiling, the guard MUST resume once
		// reclaimCooldown elapses instead of staying latched forever.
		ws = mib(780)
		for i := 0; i < 6; i++ {
			now = now.Add(1 * time.Second)
			if i%2 == 0 {
				refault++
			}
			_, _ = g.sample()
		}
		if g.underPressure {
			t.Fatalf("below-ceiling refault trickle kept backstopPaused latched past reclaimCooldown")
		}
	})

	t.Run("genuine_ceiling_thrashing_stays_paused_without_flapping", func(t *testing.T) {
		isolateGuardGlobals(t, 64)
		now := time.Unix(1_700_000_000, 0)
		ws := mib(980)
		refault := int64(100)
		m := goMemory{objects: mib(60), free: mib(10), live: mib(50), goal: mib(120), cycles: 5, mapped: mib(90), ok: true}

		g := &guard{
			logger:     zap.NewNop(),
			limitBytes: mib(1024),
			readCgroup: func() (cgroupSample, error) {
				return cgroupSample{
					workingSet:  ws,
					activeFile:  mib(500),
					refaultFile: refault,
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

		_, _ = g.sample()
		for i := 0; i < 12; i++ {
			now = now.Add(1 * time.Second)
			refault += 50
			_, _ = g.sample()
			if !g.underPressure {
				t.Fatalf("tick %d: resumed while active file pages were still thrashing at ceiling", i)
			}
		}
	})

	t.Run("cold_cache_does_not_spin_at_20Hz", func(t *testing.T) {
		isolateGuardGlobals(t, 64)
		// 1 GiB sidecar, 64 MiB ring, 500 MiB cold active_file, 360 MiB non-file:
		// effCurrent = 796 MiB >= pauseThreshold (768 MiB), but nonFileEff = 296 MiB << 768 MiB.
		m := goMemory{objects: mib(100), free: mib(10), live: mib(90), goal: mib(180), cycles: 5, mapped: mib(120), ok: true}
		g := &guard{
			logger:     zap.NewNop(),
			limitBytes: mib(1024),
			readCgroup: func() (cgroupSample, error) {
				return cgroupSample{
					workingSet:  mib(860),
					activeFile:  mib(500),
					refaultFile: 0,
					statOK:      true,
					refaultOK:   true,
					limit:       mib(1024),
				}, nil
			},
			readGoMemory:   func() goMemory { return m },
			reclaim:        func() {},
			setMemoryLimit: func(b int64) int64 { return b },
			clock:          func() time.Time { return time.Unix(1_700_000_000, 0) },
		}
		interval, more := g.sample()
		if !more || g.underPressure {
			t.Fatalf("expected active recording, got more=%v underPressure=%v", more, g.underPressure)
		}
		if interval != defaultCheckInterval {
			t.Fatalf("cold cache above pauseThreshold returned interval=%v, want defaultCheckInterval (%v)", interval, defaultCheckInterval)
		}
	})

	t.Run("parity_sweep_never_worse_than_main", func(t *testing.T) {
		// Full (nostat, v2-4s) x (pausedLive 1.0, 0.6) x (live 100..340) x (active 40..480)
		// sweep comparing guard.sample() against origin/main's decision rule
		// (held includes active_file, no rawCeilingBackstop). Every cell must
		// pause <= main's paused%.
		runMainBaseline := func(sim sawtoothSim, d time.Duration) float64 {
			b := func(m float64) int64 { return int64(m * (1 << 20)) }
			overhead := b(sim.ring)
			limit := b(sim.limit)
			at := time.Duration(0)
			objects, free, live, cycles := sim.live, 0.0, sim.live, uint64(5)
			underPressure := false
			lastReclaim := time.Time{}
			t0 := time.Unix(1_700_000_000, 0)
			curLive := func() float64 {
				if underPressure {
					return sim.live * sim.pausedLive
				}
				return sim.live
			}
			gc := func(l float64) { free += max(objects-l, 0); objects = l; live = l; cycles++ }
			var paused time.Duration
			for at < d {
				total := sim.ring + sim.nonGo + objects + free + sim.active
				if total > sim.limit {
					sim.active = max(sim.active-(total-sim.limit), 0)
					total = sim.ring + sim.nonGo + objects + free + sim.active
				}
				now := t0.Add(at)
				ws := b(total)
				act := b(sim.active)
				m := goMemory{objects: b(objects), free: b(free), live: b(live), goal: b(2 * live), cycles: cycles, mapped: b(objects + free), ok: true}
				dec := evaluateMemory(ws, limit, overhead)
				// origin/main: held did NOT subtract active_file; nextGC did.
				mainHeld, _ := heldAndNext(ws, 0, m)
				_, nextGC := heldAndNext(ws, act, m)
				heldEff, nextEff := max(mainHeld-dec.overhead, 0), max(nextGC-dec.overhead, 0)
				next := defaultCheckInterval
				if heldEff >= dec.pauseThreshold || (dec.effCurrent >= dec.pauseThreshold && nextEff >= dec.ceiling) {
					if !underPressure || now.Sub(lastReclaim) >= reclaimCooldown {
						gc(curLive())
						free = 0
						lastReclaim = now
					}
					underPressure = true
				} else {
					if underPressure && heldEff <= dec.resumeThreshold &&
						(dec.effCurrent <= dec.resumeThreshold || nextEff < dec.ceiling) {
						underPressure = false
					}
					if dec.effCurrent >= dec.pauseThreshold && !underPressure {
						next = bandCheckInterval
					}
				}
				if underPressure {
					paused += next
				}
				at += next
				rate := sim.allocRec
				if underPressure {
					rate = sim.allocPaused
				}
				grow := rate * next.Seconds()
				objects += grow
				free = max(free-grow, 0)
				if objects >= 2*live {
					gc(curLive())
				}
			}
			return 100 * paused.Seconds() / d.Seconds()
		}

		runGuardFast := func(sim sawtoothSim, d time.Duration) float64 {
			orig := fixedOverheadBytes.Swap(int64(sim.ring) << 20)
			origB := goMemoryBudget.Load()
			defer func() {
				resetAllPressure()
				syncMock.ResetStartupPressureLimits()
				fixedOverheadBytes.Store(orig)
				goMemoryBudget.Store(origB)
			}()
			b := func(m float64) int64 { return int64(m * (1 << 20)) }
			t0 := time.Unix(1_700_000_000, 0)
			at := time.Duration(0)
			objects, free, live, cycles := sim.live, 0.0, sim.live, uint64(5)
			gc := func(l float64) { free += max(objects-l, 0); objects = l; live = l; cycles++ }
			var sample cgroupSample
			g := &guard{
				logger:         zap.NewNop(),
				limitBytes:     b(sim.limit),
				setMemoryLimit: func(v int64) int64 { return v },
				clock:          func() time.Time { return t0.Add(at) },
				readCgroup:     func() (cgroupSample, error) { return sample, nil },
			}
			curLive := func() float64 {
				if g.underPressure {
					return sim.live * sim.pausedLive
				}
				return sim.live
			}
			g.reclaim = func() { gc(curLive()); free = 0 }
			g.readGoMemory = func() goMemory {
				return goMemory{objects: b(objects), free: b(free), live: b(live), goal: b(2 * live), cycles: cycles, mapped: b(objects + free), ok: true}
			}
			var paused time.Duration
			lastRef := time.Duration(0)
			for at < d {
				total := sim.ring + sim.nonGo + objects + free + sim.active
				if total > sim.limit {
					sim.active = max(sim.active-(total-sim.limit), 0)
					total = sim.ring + sim.nonGo + objects + free + sim.active
				}
				if sim.refaultEvery > 0 && at-lastRef >= sim.refaultEvery {
					sim.refault++
					lastRef = at
				}
				sample = cgroupSample{
					workingSet:  b(total),
					activeFile:  b(sim.active),
					refaultFile: sim.refault,
					statOK:      true,
					refaultOK:   sim.refaultOK,
					limit:       b(sim.limit),
				}
				next, more := g.sample()
				if !more {
					break
				}
				if g.underPressure {
					paused += next
				}
				at += next
				rate := sim.allocRec
				if g.underPressure {
					rate = sim.allocPaused
				}
				grow := rate * next.Seconds()
				objects += grow
				free = max(free-grow, 0)
				if objects >= 2*live {
					gc(curLive())
				}
			}
			return 100 * paused.Seconds() / d.Seconds()
		}

		for _, mode := range []string{"nostat", "v2-4s"} {
			for _, pl := range []float64{1.0, 0.6} {
				for live := 100.0; live <= 340; live += 40 {
					for active := 40.0; active <= 480; active += 40 {
						s := baseSawtooth()
						s.live, s.active, s.pausedLive = live, active, pl
						if mode == "v2-4s" {
							s.refaultOK = true
							s.refaultEvery = 4 * time.Second
						}
						mainPct := runMainBaseline(s, time.Minute)
						guardPct := runGuardFast(s, time.Minute)
						if guardPct > mainPct+0.01 {
							t.Fatalf("parity regression mode=%s pausedLive=%.1f live=%.0f active=%.0f: guard=%.2f%% > main=%.2f%%",
								mode, pl, live, active, guardPct, mainPct)
						}
					}
				}
			}
		}
	})
}

// TestStartupPressureStopsAtMemoryGuardCeiling verifies the memoryguard ->
// syncMock ceiling cutoff and exact literal headroom-derived startup-pressure
// caps across 256 MiB, 512 MiB, 1 GiB, and 2 GiB limits (proxy and low-latency).
func TestStartupPressureStopsAtMemoryGuardCeiling(t *testing.T) {
	t.Run("literal_headroom_caps_table", func(t *testing.T) {
		type row struct {
			name        string
			limitMB     int64
			overheadMB  int64
			wantViable  bool
			wantProcCap int64
			wantDestCap int64
		}
		rows := []row{
			// 256 MiB proxy: eff=256M, pause=floor(256M*0.8)=214748364, headroom=53687092, /8=6710886, dest=3355443
			{name: "256MiB_proxy", limitMB: 256, overheadMB: 0, wantViable: true, wantProcCap: 6710886, wantDestCap: 3355443},
			// 256 MiB low-latency (32M ring): non-viable -> 0/0
			{name: "256MiB_ll_nonviable", limitMB: 256, overheadMB: 32, wantViable: false, wantProcCap: 0, wantDestCap: 0},
			// 512 MiB proxy: eff=512M, headroom=107374183, /8=13421772, dest=6710886
			{name: "512MiB_proxy", limitMB: 512, overheadMB: 0, wantViable: true, wantProcCap: 13421772, wantDestCap: 6710886},
			// 512 MiB low-latency (64M ring): headroom=128 MiB -> proc=16 MiB, dest=8 MiB
			{name: "512MiB_ll_64ring", limitMB: 512, overheadMB: 64, wantViable: true, wantProcCap: 16 << 20, wantDestCap: 8 << 20},
			// 1 GiB proxy: headroom=204.8 MiB (214748365), /8=26843545, dest=8 MiB
			{name: "1GiB_proxy", limitMB: 1024, overheadMB: 0, wantViable: true, wantProcCap: 26843545, wantDestCap: 8 << 20},
			// 1 GiB low-latency/DS (64M ring): headroom=192 MiB -> proc=24 MiB, dest=8 MiB
			{name: "1GiB_ll_ds_64ring", limitMB: 1024, overheadMB: 64, wantViable: true, wantProcCap: 24 << 20, wantDestCap: 8 << 20},
			// 2 GiB low-latency/DS (64M ring): headroom=396.8 MiB -> clamped to 32 MiB, dest=8 MiB
			{name: "2GiB_ll_ds_64ring", limitMB: 2048, overheadMB: 64, wantViable: true, wantProcCap: 32 << 20, wantDestCap: 8 << 20},
		}
		for _, r := range rows {
			t.Run(r.name, func(t *testing.T) {
				dec := evaluateMemory(0, mib(r.limitMB), mib(r.overheadMB))
				if dec.viable != r.wantViable {
					t.Fatalf("viable=%v, want %v", dec.viable, r.wantViable)
				}
				var procCap int64
				if dec.viable {
					procCap = syncMock.StartupPressureProcessCapForHeadroom(dec.effLimit - dec.pauseThreshold)
				}
				destCap := syncMock.StartupPressurePerDestCapForProcess(procCap)
				if procCap != r.wantProcCap || destCap != r.wantDestCap {
					t.Fatalf("%s: got procCap=%d destCap=%d, want procCap=%d destCap=%d",
						r.name, procCap, destCap, r.wantProcCap, r.wantDestCap)
				}
			})
		}
	})

	t.Run("ceiling_cutoff_signals_syncMock_atomically", func(t *testing.T) {
		isolateGuardGlobals(t, 64)
		t.Cleanup(syncMock.ResetStartupPressureLimits)

		now := time.Unix(1_700_000_000, 0)
		var ws, activeFile, refault int64
		m := goMemory{objects: mib(100), free: 0, live: mib(100), goal: mib(120), cycles: 5, mapped: mib(110), ok: true}
		refaultOK := true
		g := &guard{
			logger:     zap.NewNop(),
			limitBytes: mib(1024),
			readCgroup: func() (cgroupSample, error) {
				return cgroupSample{
					workingSet:  ws,
					activeFile:  activeFile,
					refaultFile: refault,
					statOK:      refaultOK,
					refaultOK:   refaultOK,
					limit:       mib(1024),
				}, nil
			},
			readGoMemory:   func() goMemory { return m },
			reclaim:        func() {},
			setMemoryLimit: func(b int64) int64 { return b },
			clock:          func() time.Time { return now },
		}

		// 1. Normal 80% pause (non-file 840 MiB -> heldEff = 776 MiB >= 768 pause, < 912 ceiling):
		// protection MUST remain ON (ceilingExceeded == false) with 24 MiB cap.
		ws = mib(840)
		activeFile = 0
		_, _ = g.sample()
		if !g.underPressure {
			t.Fatalf("expected normal pause at 840 MiB")
		}
		if syncMock.MemoryCeilingExceeded() {
			t.Fatalf("normal 80%% pause must NOT trigger ceiling cutoff")
		}
		if got := syncMock.StartupPressureProcessLimitBytes(); got != 24<<20 {
			t.Fatalf("1 GiB DS limit=%d, want 24 MiB", got)
		}

		// 2. Non-file crosses ceiling (980 MiB -> heldEff=916 >= 912 ceiling):
		// ceiling cutoff MUST fire.
		now = now.Add(500 * time.Millisecond)
		ws = mib(980)
		_, _ = g.sample()
		if !syncMock.MemoryCeilingExceeded() {
			t.Fatalf("expected ceiling cutoff when non-file memory reaches ceiling")
		}

		// 3. Cold active_file at ceiling (ws=980 MiB, activeFile=500 MiB, refault flat):
		// nonFileEff=416 << 912, rawCeilingBackstop=false -> ceiling cutoff MUST clear.
		now = now.Add(500 * time.Millisecond)
		activeFile = mib(500)
		_, _ = g.sample()
		if syncMock.MemoryCeilingExceeded() {
			t.Fatalf("cold active_file at ceiling with flat refaults must NOT trigger ceiling cutoff")
		}

		// 4. Hot refaulting active_file at ceiling (refault rises):
		// rawCeilingBackstop=true -> ceiling cutoff MUST fire.
		now = now.Add(500 * time.Millisecond)
		refault = 50
		_, _ = g.sample()
		if !syncMock.MemoryCeilingExceeded() {
			t.Fatalf("hot refaulting active_file at ceiling MUST trigger ceiling cutoff")
		}

		// 4b. Flat-refault tick during active backstopPaused cooldown while
		// still at/above ceiling: ceiling cutoff MUST stay true so AddMock
		// cannot admit new startup mocks mid-pause.
		now = now.Add(500 * time.Millisecond)
		_, _ = g.sample()
		if !g.underPressure || !g.backstopPaused {
			t.Fatalf("expected backstop pause to hold during cooldown: underPressure=%v backstopPaused=%v", g.underPressure, g.backstopPaused)
		}
		if !syncMock.MemoryCeilingExceeded() {
			t.Fatalf("flat-refault cooldown tick while backstopPaused at ceiling MUST keep ceiling cutoff true")
		}

		// 4c. Recovery then simultaneous normalPause + rawCeilingBackstop:
		// heldEff=nonFileEff=816 MiB (in [768, 912) -> normalPause=true) while
		// 100 MiB hot refaulting active_file pushes ws=980 MiB (>=912 ceiling ->
		// rawCeilingBackstop=true). g.backstopPaused MUST latch so the next
		// flat-refault tick at ws=980 MiB keeps ceiling cutoff true.
		now = now.Add(reclaimCooldown + time.Second)
		ws = mib(500)
		activeFile = 0
		_, _ = g.sample()
		if g.underPressure || g.backstopPaused || syncMock.MemoryCeilingExceeded() {
			t.Fatalf("pre-4c reset failed: underPressure=%v backstopPaused=%v ceil=%v", g.underPressure, g.backstopPaused, syncMock.MemoryCeilingExceeded())
		}
		now = now.Add(500 * time.Millisecond)
		ws = mib(980)
		activeFile = mib(100)
		refault = 100
		_, _ = g.sample()
		if !g.underPressure || !g.backstopPaused || !syncMock.MemoryCeilingExceeded() {
			t.Fatalf("simultaneous normalPause+rawCeilingBackstop must latch backstopPaused and ceiling cutoff: underPressure=%v backstopPaused=%v ceil=%v",
				g.underPressure, g.backstopPaused, syncMock.MemoryCeilingExceeded())
		}
		now = now.Add(500 * time.Millisecond)
		_, _ = g.sample()
		if !syncMock.MemoryCeilingExceeded() {
			t.Fatalf("flat-refault tick after simultaneous normalPause+rawCeilingBackstop MUST keep ceiling cutoff true")
		}

		// 5. Recovery clears ceiling cutoff.
		now = now.Add(reclaimCooldown + time.Second)
		ws = mib(500)
		activeFile = 0
		_, _ = g.sample()
		if syncMock.MemoryCeilingExceeded() || g.underPressure {
			t.Fatalf("recovery must clear ceilingExceeded=%v and underPressure=%v", syncMock.MemoryCeilingExceeded(), g.underPressure)
		}

		// 6. Transient unreadable memory.stat at ceiling sets lastRefaultAt so
		// once memory.stat is readable and flat again, reclaimCooldown resumes
		// cleanly instead of staying paused forever.
		now = now.Add(time.Second)
		ws = mib(980)
		activeFile = mib(600)
		refaultOK = false
		_, _ = g.sample()
		if !g.underPressure || !g.backstopPaused || g.lastRefaultAt.IsZero() {
			t.Fatalf("unreadable memory.stat at ceiling must pause with backstopPaused=true and non-zero lastRefaultAt: underPressure=%v backstopPaused=%v lastRefaultAt=%v",
				g.underPressure, g.backstopPaused, g.lastRefaultAt)
		}
		// memory.stat becomes readable again with flat refaults below ceiling.
		refaultOK = true
		ws = mib(880)
		activeFile = mib(600)
		now = now.Add(reclaimCooldown + time.Second)
		_, _ = g.sample()
		if g.underPressure || g.backstopPaused {
			t.Fatalf("recovery after transient unreadable memory.stat failed: underPressure=%v backstopPaused=%v", g.underPressure, g.backstopPaused)
		}
	})
}
