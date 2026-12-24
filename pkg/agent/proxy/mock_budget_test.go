package proxy

import (
	"math"
	"os"
	"strings"
	"testing"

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
		if bPlain.BudgetBytes != 104857600 || !bPlain.Bounded {
			t.Fatalf("env plain bytes got %d bounded=%v, want 104857600 true", bPlain.BudgetBytes, bPlain.Bounded)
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
	sizesMiB := []int64{512, 513, 600, 768, 1024, 1536, 2400}
	noGoMem := func() int64 { return math.MaxInt64 }

	t.Run("cgroup only without GOMEMLIMIT is strictly monotonic with no 513MiB cliff", func(t *testing.T) {
		var prev int64
		for _, mib := range sizesMiB {
			lim := mib << 20
			b := resolveMockMemoryBudgetWith(
				"",
				func() (int64, string, bool) { return lim, "cgroup-v2", true },
				noGoMem,
				nil,
			)
			hard := b.HardResidentBudgetBytes()
			want := scalePercent(scalePercent(lim, 70), 85)
			if hard != want {
				t.Fatalf("%dMiB (no GOMEMLIMIT): HardResidentBudgetBytes=%d (%s), want %d (%s)",
					mib, hard, FormatMiB(hard), want, FormatMiB(want))
			}
			if prev > 0 && hard <= prev {
				t.Fatalf("hard resident ceiling dropped/stalled from %d to %d at %dMiB", prev, hard, mib)
			}
			prev = hard
		}
	})

	t.Run("cgroup with explicit GOMEMLIMIT=460MiB is monotonic and never drops at 513-768MiB", func(t *testing.T) {
		goMem := int64(460) << 20
		want := scalePercent(goMem, 85) // 391.0 MiB at every container size >= 512 MiB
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
			if hard != want {
				t.Fatalf("%dMiB (GOMEMLIMIT=460MiB): HardResidentBudgetBytes=%d (%s), want %d (%s)",
					mib, hard, FormatMiB(hard), want, FormatMiB(want))
			}
			if prev > 0 && hard < prev {
				t.Fatalf("hard resident ceiling dropped from %d to %d at %dMiB", prev, hard, mib)
			}
			prev = hard
		}
	})

	t.Run("cgroup with over-high GOMEMLIMIT=1000MiB caps smoothly at 90% container and stays monotonic", func(t *testing.T) {
		goMem := int64(1000) << 20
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
			base := goMem
			if cap90 := scalePercent(lim, 90); cap90 < base {
				base = cap90
			}
			want := scalePercent(base, 85)
			if hard != want {
				t.Fatalf("%dMiB (GOMEMLIMIT=1000MiB): HardResidentBudgetBytes=%d (%s), want %d (%s)",
					mib, hard, FormatMiB(hard), want, FormatMiB(want))
			}
			if prev > 0 && hard < prev {
				t.Fatalf("hard resident ceiling dropped from %d to %d at %dMiB", prev, hard, mib)
			}
			prev = hard
		}
	})

	t.Run("unbounded host returns 0 and explicit env override returns BudgetBytes verbatim", func(t *testing.T) {
		noCgroup := func() (int64, string, bool) { return 0, "", false }
		unbounded := resolveMockMemoryBudgetWith("", noCgroup, noGoMem, nil)
		if unbounded.Bounded || unbounded.HardResidentBudgetBytes() != 0 {
			t.Fatalf("unbounded host got bounded=%v hard=%d, want false 0", unbounded.Bounded, unbounded.HardResidentBudgetBytes())
		}
		envBytes := resolveMockMemoryBudgetWith("128MiB", func() (int64, string, bool) { return 513 << 20, "cgroup-v2", true }, noGoMem, nil)
		if !envBytes.FromEnv || envBytes.HardResidentBudgetBytes() != 128<<20 {
			t.Fatalf("env-bytes got fromEnv=%v hard=%d, want true %d", envBytes.FromEnv, envBytes.HardResidentBudgetBytes(), int64(128<<20))
		}
	})
}
