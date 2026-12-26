package proxy

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/memoryguard"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestResolveMockMemoryBudgetPrecedenceAndDoubling(t *testing.T) {
	noCgroup := func() (int64, string, bool) { return 0, "", false }
	noGoMem := func() int64 { return math.MaxInt64 }

	t.Run("cgroup-v2 1200MiB -> 688MiB eff and 2400MiB -> 1680MiB eff", func(t *testing.T) {
		lim1200 := int64(1200) << 20
		b1 := resolveMockMemoryBudgetWith("", func() (int64, string, bool) { return lim1200, "cgroup-v2", true }, noGoMem, nil)
		wantEff1 := int64(688) << 20
		wantB1 := (wantEff1 * 30) / 100
		if b1.LimitBytes != wantEff1 || b1.BudgetBytes != wantB1 {
			t.Fatalf("1200MiB got eff=%d B=%d, want eff=%d B=%d", b1.LimitBytes, b1.BudgetBytes, wantEff1, wantB1)
		}
		if b1.Source != "cgroup-v2(30%)" {
			t.Fatalf("source = %q, want cgroup-v2(30%%)", b1.Source)
		}

		lim2400 := int64(2400) << 20
		b2 := resolveMockMemoryBudgetWith("", func() (int64, string, bool) { return lim2400, "cgroup-v2", true }, noGoMem, nil)
		wantEff2 := int64(1680) << 20
		wantB2 := (wantEff2 * 30) / 100
		if b2.LimitBytes != wantEff2 || b2.BudgetBytes != wantB2 {
			t.Fatalf("2400MiB got eff=%d B=%d, want eff=%d B=%d", b2.LimitBytes, b2.BudgetBytes, wantEff2, wantB2)
		}
		if b2.BudgetBytes < 2*b1.BudgetBytes {
			t.Fatalf("2400MiB budget = %d, want >= 2x 1200MiB (%d)", b2.BudgetBytes, 2*b1.BudgetBytes)
		}
	})

	t.Run("explicit GOMEMLIMIT=688MiB and doubling GOMEMLIMIT doubles B", func(t *testing.T) {
		b1 := resolveMockMemoryBudgetWith("", noCgroup, func() int64 { return 688 << 20 }, nil)
		wantB1 := (int64(688<<20) * 30) / 100
		if b1.BudgetBytes != wantB1 || b1.Source != "gomemlimit(30%)" {
			t.Fatalf("got B=%d source=%q, want %d gomemlimit(30%%)", b1.BudgetBytes, b1.Source, wantB1)
		}
		b2 := resolveMockMemoryBudgetWith("", noCgroup, func() int64 { return 1376 << 20 }, nil)
		if b2.BudgetBytes != 2*b1.BudgetBytes {
			t.Fatalf("doubling GOMEMLIMIT: B=%d, want 2x (%d)", b2.BudgetBytes, 2*b1.BudgetBytes)
		}
	})

	t.Run("cgroup-v1 fallback", func(t *testing.T) {
		b := resolveMockMemoryBudgetWith("", func() (int64, string, bool) { return 2 << 30, "cgroup-v1", true }, noGoMem, nil)
		wantEff := (int64(2<<30) * 70) / 100
		wantB := (wantEff * 30) / 100
		if b.BudgetBytes != wantB || b.Source != "cgroup-v1(30%)" || !b.Bounded {
			t.Fatalf("got budget=%d source=%q bounded=%v, want %d cgroup-v1(30%%) true", b.BudgetBytes, b.Source, b.Bounded, wantB)
		}
	})

	t.Run("1GiB default when neither cgroup nor GOMEMLIMIT", func(t *testing.T) {
		b := resolveMockMemoryBudgetWith("", noCgroup, noGoMem, nil)
		wantEff := int64(512) << 20 // min(70% of 1GiB, 1GiB - 512MiB)
		wantB := (wantEff * 30) / 100
		if b.BudgetBytes != wantB || b.LimitBytes != wantEff || b.Source != "default-1GiB(30%)" || b.Bounded {
			t.Fatalf("got %+v, want B=%d eff=%d default-1GiB(30%%) bounded=false", b, wantB, wantEff)
		}
	})

	t.Run("env override bytes and percentage", func(t *testing.T) {
		bBytes := resolveMockMemoryBudgetWith("400MiB", func() (int64, string, bool) { return 1200 << 20, "cgroup-v2", true }, noGoMem, nil)
		if bBytes.BudgetBytes != 400<<20 || !strings.HasPrefix(bBytes.Source, "env-bytes(") {
			t.Fatalf("env-bytes got %+v", bBytes)
		}
		bPlain := resolveMockMemoryBudgetWith("104857600", noCgroup, noGoMem, nil)
		if bPlain.BudgetBytes != 104857600 || !bPlain.FromEnv || bPlain.Bounded || bPlain.HardResidentBudgetBytes() != 0 {
			t.Fatalf("env plain bytes got budget=%d fromEnv=%v bounded=%v hard=%d, want 104857600 true false 0",
				bPlain.BudgetBytes, bPlain.FromEnv, bPlain.Bounded, bPlain.HardResidentBudgetBytes())
		}
		bPct := resolveMockMemoryBudgetWith("40%", noCgroup, func() int64 { return 1000 << 20 }, nil)
		if bPct.BudgetBytes != 400<<20 || !strings.HasPrefix(bPct.Source, "env-percent(40%") {
			t.Fatalf("env-percent got %+v", bPct)
		}
	})

	t.Run("invalid env logs warning and falls back", func(t *testing.T) {
		core, logs := observer.New(zap.WarnLevel)
		logger := zap.New(core)
		wantB := (int64(512<<20) * 30) / 100
		b := resolveMockMemoryBudgetWith("not-a-size", noCgroup, noGoMem, logger)
		if b.BudgetBytes != wantB || b.Source != "default-1GiB(30%)" {
			t.Fatalf("invalid env fallback got %+v", b)
		}
		if logs.Len() != 1 {
			t.Fatalf("expected 1 warning log, got %d", logs.Len())
		}

		bBadPct := resolveMockMemoryBudgetWith("150%", noCgroup, noGoMem, logger)
		if bBadPct.BudgetBytes != wantB {
			t.Fatalf("invalid pct fallback got %+v", bBadPct)
		}
		if logs.Len() != 2 {
			t.Fatalf("expected 2 warning logs, got %d", logs.Len())
		}
	})
}

func TestParseBudgetBytes(t *testing.T) {
	cases := []struct {
		in      string
		want    int64
		wantErr bool
	}{
		{"1024", 1024, false},
		{"64Ki", 64 << 10, false},
		{"64KiB", 64 << 10, false},
		{"300Mi", 300 << 20, false},
		{"300MiB", 300 << 20, false},
		{"300M", 300_000_000, false},
		{"300MB", 300_000_000, false},
		{"1.5GiB", int64(1.5 * float64(1<<30)), false},
		{"0", 0, true},
		{"-10MiB", 0, true},
		{"10XB", 0, true},
		{"", 0, true},
	}
	for _, tc := range cases {
		got, err := parseBudgetBytes(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("parseBudgetBytes(%q) err=%v, wantErr=%v", tc.in, err, tc.wantErr)
			continue
		}
		if !tc.wantErr && got != tc.want {
			t.Errorf("parseBudgetBytes(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestCheckHeapAgainstLimitFailSafe(t *testing.T) {
	limit := int64(1000 << 20)
	if _, _, trig := checkHeapAgainstLimit(800<<20, limit); trig {
		t.Fatal("80% heap should not trigger 85% fail-safe")
	}
	if _, _, trig := checkHeapAgainstLimit(850<<20, limit); !trig {
		t.Fatal("85% heap must trigger fail-safe")
	}
	if _, _, trig := checkHeapAgainstLimit(950<<20, math.MaxInt64); trig {
		t.Fatal("unlimited GOMEMLIMIT must not trigger fail-safe")
	}
}

func TestMockWindowKillSwitchAndEnvIntegration(t *testing.T) {
	t.Setenv(EnvMockWindow, "")
	if MockWindowDisabled() {
		t.Fatal("default KEPLOY_MOCK_WINDOW must be enabled")
	}
	for _, v := range []string{"off", "OFF", "0", "false", "no"} {
		t.Setenv(EnvMockWindow, v)
		if !MockWindowDisabled() {
			t.Fatalf("KEPLOY_MOCK_WINDOW=%q must disable mock window/delta retain", v)
		}
	}
	t.Setenv(EnvMockWindow, "on")
	if MockWindowDisabled() {
		t.Fatal("KEPLOY_MOCK_WINDOW=on must keep enabled")
	}

	t.Setenv(EnvMockResidentBudget, "128MiB")
	b := resolveMockMemoryBudgetWith(os.Getenv(EnvMockResidentBudget), func() (int64, string, bool) { return 0, "", false }, func() int64 { return math.MaxInt64 }, nil)
	if b.BudgetBytes != 128<<20 {
		t.Fatalf("got %d, want 128MiB", b.BudgetBytes)
	}
	if got := b.WindowBudgetBytes(200 << 20); got != 0 {
		t.Fatalf("WindowBudgetBytes over budget = %d, want 0", got)
	}
	if got := b.WindowBudgetBytes(28 << 20); got != 100<<20 {
		t.Fatalf("WindowBudgetBytes = %d, want 100MiB", got)
	}
}

func TestReadCurrentHardResidentLimit_LiveCgroupResizeOverridesFrozenEnv(t *testing.T) {
	const mib int64 = 1 << 20

	// Set up a real temporary cgroup v2 tree with memory.current + memory.max
	// and freeze KEPLOY_MEMORY_LIMIT_BYTES at 512 MiB (simulating a pod whose
	// downward-API env var was fixed at container start).
	root := t.TempDir()
	cgRoot := filepath.Join(root, "cgroup")
	cgSub := filepath.Join(cgRoot, "pod-resize")
	if err := os.MkdirAll(cgSub, 0o755); err != nil {
		t.Fatal(err)
	}
	memCur := filepath.Join(cgSub, "memory.current")
	memMax := filepath.Join(cgSub, "memory.max")
	if err := os.WriteFile(memCur, []byte("104857600\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(memMax, []byte(strconv.FormatInt(512*mib, 10)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	procMounts := filepath.Join(root, "mounts")
	procSelf := filepath.Join(root, "self_cgroup")
	procMountInfo := filepath.Join(root, "mountinfo")
	if err := os.WriteFile(procMounts, []byte("cgroup2 "+cgRoot+" cgroup2 rw 0 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(procSelf, []byte("0::/pod-resize\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(procMountInfo, []byte("1 0 0:1 / "+cgRoot+" rw - cgroup2 cgroup2 rw\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	restore := memoryguard.SetCgroupProcPathsForTest(procMounts, procSelf, procMountInfo)
	defer restore()

	// Freeze KEPLOY_MEMORY_LIMIT_BYTES at 512 MiB and never change the env var
	// for the rest of this test; all changes below happen only in memory.max.
	t.Setenv(memoryguard.EnvMemoryLimitBytes, strconv.FormatInt(512*mib, 10))

	b := ResolveMockMemoryBudget(nil)
	if b.InitialCgroupBytes != 512*mib {
		t.Fatalf("InitialCgroupBytes = %d, want %d", b.InitialCgroupBytes, 512*mib)
	}
	got, ok := ReadCurrentHardResidentLimit(b.InitialCgroupBytes)
	if !ok || got != deriveHardResidentLimit(0, 512*mib) {
		t.Fatalf("initial limit: got (%d, %v), want (%d, true)", got, ok, deriveHardResidentLimit(0, 512*mib))
	}

	// In-place pod vertical resize: update ONLY memory.max on disk from 512 MiB to 2 GiB.
	if err := os.WriteFile(memMax, []byte(strconv.FormatInt(2048*mib, 10)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, ok = ReadCurrentHardResidentLimit(b.InitialCgroupBytes)
	if !ok || got != deriveHardResidentLimit(0, 2048*mib) {
		t.Fatalf("raised cgroup file: got (%d, %v), want (%d, true)", got, ok, deriveHardResidentLimit(0, 2048*mib))
	}

	// In-place removal of cgroup limit: update ONLY memory.max on disk to "max".
	if err := os.WriteFile(memMax, []byte("max\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, ok = ReadCurrentHardResidentLimit(b.InitialCgroupBytes)
	if ok || got != 0 {
		t.Fatalf("removed cgroup file limit: got (%d, %v), want (0, false)", got, ok)
	}

	// Unchanged larger host cgroup must NOT override an explicit smaller
	// KEPLOY_MEMORY_LIMIT_BYTES (preserves hostPID/downward-API enforcement).
	if err := os.WriteFile(memMax, []byte(strconv.FormatInt(8192*mib, 10)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bHost := ResolveMockMemoryBudget(nil)
	got, ok = ReadCurrentHardResidentLimit(bHost.InitialCgroupBytes)
	if !ok || got != deriveHardResidentLimit(0, 512*mib) {
		t.Fatalf("unchanged host cgroup file: got (%d, %v), want (%d, true)", got, ok, deriveHardResidentLimit(0, 512*mib))
	}
}

func TestResolveMockMemoryBudgetEnvMemoryLimitAndFormatMiB(t *testing.T) {
	lim1200 := int64(1200) << 20
	wantEff := int64(688) << 20
	wantB := (wantEff * 30) / 100

	// Downward-API KEPLOY_MEMORY_LIMIT_BYTES clamps an over-high GOMEMLIMIT.
	b := resolveMockMemoryBudgetWith(
		"",
		func() (int64, string, bool) { return lim1200, "env-memory-limit", true },
		func() int64 { return 1000 << 20 },
		nil,
	)
	if b.LimitBytes != wantEff || b.BudgetBytes != wantB || b.Source != "env-memory-limit(30%)" {
		t.Fatalf("got %+v, want eff=%d B=%d source=env-memory-limit(30%%)", b, wantEff, wantB)
	}
	if got := FormatMiB(wantB); got != "206.4 MiB" {
		t.Fatalf("FormatMiB(%d) = %q, want 206.4 MiB", wantB, got)
	}
}

func TestHardResidentBudgetBytes_MonotonicAcrossContainerSizes(t *testing.T) {
	sizesMiB := []int64{512, 513, 575, 576, 600, 768, 1024, 1536, 2400}
	noGoMem := func() int64 { return math.MaxInt64 }

	// k8sProxyGoMemLimit mirrors k8s-proxy's replay GOMEMLIMIT derivation:
	// unset below 576 MiB (where limit - 512 MiB < 64 MiB), limit - 512 MiB for
	// 576..1706 MiB, and 70% of limit for >= 1707 MiB.
	k8sProxyGoMemLimit := func(mib int64) int64 {
		lim := mib << 20
		if mib <= 575 {
			return math.MaxInt64
		}
		minus512 := lim - (512 << 20)
		pct70 := scalePercent(lim, 70)
		if minus512 < pct70 {
			return minus512
		}
		return pct70
	}

	wantHardFor := func(lim int64) int64 {
		w := scalePercent(lim, 90)
		if lim > hardResidentMaxMarginBytes && lim-hardResidentMaxMarginBytes > w {
			w = lim - hardResidentMaxMarginBytes
		}
		return w
	}

	t.Run("cgroup only without GOMEMLIMIT is strictly monotonic at max(90%, limit-256MiB)", func(t *testing.T) {
		var prev int64
		for _, mib := range append(append([]int64(nil), sizesMiB...), 4096, 8192) {
			lim := mib << 20
			b := resolveMockMemoryBudgetWith(
				"",
				func() (int64, string, bool) { return lim, "cgroup-v2", true },
				noGoMem,
				nil,
			)
			hard := b.HardResidentBudgetBytes()
			want := wantHardFor(lim)
			if hard != want {
				t.Fatalf("%dMiB (no GOMEMLIMIT): HardResidentBudgetBytes=%d (%s), want %d (%s)",
					mib, hard, FormatMiB(hard), want, FormatMiB(want))
			}
			if prev > 0 && hard <= prev {
				t.Fatalf("hard resident ceiling dropped/stalled from %d to %d at %dMiB", prev, hard, mib)
			}
			prev = hard
		}
		// Large container (8 GiB) uses limit - 256 MiB (7936 MiB > 90% = 7372.8 MiB).
		b8g := resolveMockMemoryBudgetWith("", func() (int64, string, bool) { return 8 << 30, "cgroup-v2", true }, noGoMem, nil)
		if got, want := b8g.HardResidentBudgetBytes(), int64(8<<30)-int64(256<<20); got != want {
			t.Fatalf("8GiB HardResidentBudgetBytes=%d, want %d (limit-256MiB)", got, want)
		}
	})

	t.Run("cgroup with constant GOMEMLIMIT=460MiB is decoupled and strictly monotonic", func(t *testing.T) {
		goMem := int64(460) << 20
		var prev int64
		for _, mib := range sizesMiB {
			lim := mib << 20
			b := resolveMockMemoryBudgetWith(
				"",
				func() (int64, string, bool) { return lim, "cgroup-v2", true },
				func() int64 { return goMem },
				nil,
			)
			hard := b.HardResidentBudgetBytes()
			want := wantHardFor(lim)
			if hard != want {
				t.Fatalf("%dMiB (GOMEMLIMIT=460MiB): HardResidentBudgetBytes=%d (%s), want %d (%s)",
					mib, hard, FormatMiB(hard), want, FormatMiB(want))
			}
			if prev > 0 && hard <= prev {
				t.Fatalf("hard resident ceiling dropped/stalled from %d to %d at %dMiB", prev, hard, mib)
			}
			prev = hard
		}
	})

	t.Run("cgroup with k8s-proxy derived GOMEMLIMIT has zero drop at 576MiB or 768MiB", func(t *testing.T) {
		var prev int64
		for _, mib := range sizesMiB {
			lim := mib << 20
			gm := k8sProxyGoMemLimit(mib)
			b := resolveMockMemoryBudgetWith(
				"",
				func() (int64, string, bool) { return lim, "cgroup-v2", true },
				func() int64 { return gm },
				nil,
			)
			hard := b.HardResidentBudgetBytes()
			want := wantHardFor(lim)
			if hard != want {
				t.Fatalf("%dMiB (k8s-proxy GOMEMLIMIT=%d): HardResidentBudgetBytes=%d (%s), want %d (%s)",
					mib, gm, hard, FormatMiB(hard), want, FormatMiB(want))
			}
			if prev > 0 && hard <= prev {
				t.Fatalf("hard resident ceiling dropped/stalled from %d to %d at %dMiB (GOMEMLIMIT=%d)", prev, hard, mib, gm)
			}
			prev = hard
		}
	})

	t.Run("explicit GOMEMLIMIT without container limit never refuses (returns 0)", func(t *testing.T) {
		noCgroup := func() (int64, string, bool) { return 0, "", false }
		goMem := int64(400) << 20
		b := resolveMockMemoryBudgetWith("", noCgroup, func() int64 { return goMem }, nil)
		if got := b.HardResidentBudgetBytes(); got != 0 {
			t.Fatalf("GOMEMLIMIT-only HardResidentBudgetBytes=%d (%s), want 0 (never refuses without container limit)",
				got, FormatMiB(got))
		}
		if got, want := b.LaxSpillTriggerBytes(), scalePercent(goMem, 55); got != want {
			t.Fatalf("GOMEMLIMIT-only LaxSpillTriggerBytes=%d, want %d", got, want)
		}
	})

	t.Run("unbounded host returns 0 and KEPLOY_MOCK_RESIDENT_BUDGET keeps old cache-only meaning", func(t *testing.T) {
		noCgroup := func() (int64, string, bool) { return 0, "", false }
		unbounded := resolveMockMemoryBudgetWith("", noCgroup, noGoMem, nil)
		if unbounded.Bounded || unbounded.HardResidentBudgetBytes() != 0 {
			t.Fatalf("unbounded host got bounded=%v hard=%d, want false 0", unbounded.Bounded, unbounded.HardResidentBudgetBytes())
		}
		// Setting KEPLOY_MOCK_RESIDENT_BUDGET on an unbounded host sizes caches
		// only; it must NOT turn Bounded=true or impose a 507 refusal ceiling.
		envUnbounded := resolveMockMemoryBudgetWith("128MiB", noCgroup, noGoMem, nil)
		if !envUnbounded.FromEnv || envUnbounded.Bounded || envUnbounded.BudgetBytes != 128<<20 || envUnbounded.HardResidentBudgetBytes() != 0 {
			t.Fatalf("env-bytes unbounded got fromEnv=%v bounded=%v budget=%d hard=%d, want true false %d 0",
				envUnbounded.FromEnv, envUnbounded.Bounded, envUnbounded.BudgetBytes, envUnbounded.HardResidentBudgetBytes(), int64(128<<20))
		}
		// Setting KEPLOY_MOCK_RESIDENT_BUDGET inside a bounded container sizes
		// BudgetBytes (caches/spill threshold) without lowering the container
		// hard 507 ceiling (90% of container limit).
		lim512 := int64(512) << 20
		envBounded := resolveMockMemoryBudgetWith("128MiB", func() (int64, string, bool) { return lim512, "cgroup-v2", true }, noGoMem, nil)
		wantHard := scalePercent(lim512, 90)
		if !envBounded.FromEnv || !envBounded.Bounded || envBounded.BudgetBytes != 128<<20 || envBounded.HardResidentBudgetBytes() != wantHard {
			t.Fatalf("env-bytes bounded got fromEnv=%v bounded=%v budget=%d hard=%d, want true true %d %d",
				envBounded.FromEnv, envBounded.Bounded, envBounded.BudgetBytes, envBounded.HardResidentBudgetBytes(), int64(128<<20), wantHard)
		}
		if got := envBounded.LaxSpillTriggerBytes(); got != 64<<20 {
			t.Fatalf("env-bytes LaxSpillTriggerBytes=%d, want 64MiB", got)
		}
	})

	t.Run("LaxSpillTriggerBytes is strictly monotonic across k8s-proxy container sizes", func(t *testing.T) {
		var prev int64
		for _, mib := range sizesMiB {
			lim := mib << 20
			gm := k8sProxyGoMemLimit(mib)
			b := resolveMockMemoryBudgetWith(
				"",
				func() (int64, string, bool) { return lim, "cgroup-v2", true },
				func() int64 { return gm },
				nil,
			)
			trig := b.LaxSpillTriggerBytes()
			wantPct := int64(35)
			if gm != math.MaxInt64 {
				if lim >= laxSpillLargeContainerBytes {
					wantPct = 70
				} else {
					wantPct = 50
				}
			}
			want := scalePercent(lim, wantPct)
			if trig != want {
				t.Fatalf("%dMiB (k8s-proxy GOMEMLIMIT=%d): LaxSpillTriggerBytes=%d (%s), want %d (%s)",
					mib, gm, trig, FormatMiB(trig), want, FormatMiB(want))
			}
			if prev > 0 && trig <= prev {
				t.Fatalf("LaxSpillTriggerBytes dropped/stalled from %d to %d at %dMiB", prev, trig, mib)
			}
			prev = trig
		}
		// Unbounded host without env override never triggers lax spilling.
		unbounded := resolveMockMemoryBudgetWith("", func() (int64, string, bool) { return 0, "", false }, noGoMem, nil)
		if got := unbounded.LaxSpillTriggerBytes(); got != 0 {
			t.Fatalf("unbounded LaxSpillTriggerBytes=%d, want 0", got)
		}
	})
}
