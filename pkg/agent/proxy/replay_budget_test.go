package proxy

import (
	"context"
	"math"
	"net"
	"runtime/debug"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestResolveReplayMemoryBudgetAllTiers(t *testing.T) {
	noCgroup := func() (int64, string, bool) { return 0, "", false }
	noHost := func() (int64, bool) { return 0, false }
	noGoMem := func() int64 { return math.MaxInt64 }

	t.Run("container tiers match unified cgroup curve", func(t *testing.T) {
		tiers := []struct {
			name        string
			containerMB int64
			goMemMB     int64
			wantEffMB   int64
			wantBMB     int64
		}{
			{"256MiB pod", 256, 0, 128, 32},
			{"512MiB pod", 512, 0, 256, 64},
			{"640MiB pod", 640, 0, 256, 64},
			{"768MiB pod", 768, 0, 256, 64},
			{"1024MiB pod", 1024, 0, 512, 128},
			{"1200MiB pod with GOMEMLIMIT 688MiB", 1200, 688, 688, 128},
			{"2048MiB pod", 2048, 0, 1536, 128},
		}
		for _, tc := range tiers {
			t.Run(tc.name, func(t *testing.T) {
				cg := func() (int64, string, bool) { return tc.containerMB << 20, "cgroup-v2", true }
				gm := noGoMem
				if tc.goMemMB > 0 {
					gm = func() int64 { return tc.goMemMB << 20 }
				}
				got := resolveReplayMemoryBudgetWith(nil, cg, noHost, gm)
				if got.Limit.EffectiveBytes != tc.wantEffMB<<20 {
					t.Fatalf("EffectiveBytes = %d MiB, want %d MiB", got.Limit.EffectiveBytes>>20, tc.wantEffMB)
				}
				if got.InFlightBytes != tc.wantBMB<<20 {
					t.Fatalf("InFlightBytes = %d MiB, want %d MiB", got.InFlightBytes>>20, tc.wantBMB)
				}
				if got.SpillThresholdBytes != DefaultReplaySpillThresholdBytes {
					t.Fatalf("SpillThresholdBytes = %d, want %d", got.SpillThresholdBytes, DefaultReplaySpillThresholdBytes)
				}
				wantPressure := (tc.containerMB << 20) * DefaultReplayPressurePercent / 100
				if got.PressureLimitBytes != wantPressure {
					t.Fatalf("PressureLimitBytes = %d MiB, want %d MiB", got.PressureLimitBytes>>20, wantPressure>>20)
				}
			})
		}
	})

	t.Run("native host caps in-flight budget at 128MiB and stays unbounded", func(t *testing.T) {
		host16G := func() (int64, bool) { return 16 << 30, true }
		got := resolveReplayMemoryBudgetWith(nil, noCgroup, host16G, noGoMem)
		if got.Limit.Source != "host-meminfo" || got.Limit.Bounded {
			t.Fatalf("got Limit=%+v, want source=host-meminfo Bounded=false", got.Limit)
		}
		if got.Limit.EffectiveBytes != 16<<30 {
			t.Fatalf("EffectiveBytes = %d, want 16GiB", got.Limit.EffectiveBytes)
		}
		if got.InFlightBytes != DefaultReplayInFlightMaxBytes {
			t.Fatalf("InFlightBytes = %d, want 128MiB cap", got.InFlightBytes)
		}
		if got.PressureLimitBytes != math.MaxInt64 {
			t.Fatalf("unbounded host PressureLimitBytes = %d, want MaxInt64", got.PressureLimitBytes)
		}
	})

	t.Run("GOMEMLIMIT without container limit does not throttle", func(t *testing.T) {
		goMem256 := func() int64 { return 256 << 20 }
		got := resolveReplayMemoryBudgetWith(nil, noCgroup, noHost, goMem256)
		if got.Limit.Source != "gomemlimit" || got.Limit.ContainerBytes != 0 {
			t.Fatalf("got Limit=%+v, want source=gomemlimit ContainerBytes=0", got.Limit)
		}
		if got.Limit.EffectiveBytes != 256<<20 {
			t.Fatalf("EffectiveBytes = %d MiB, want 256 MiB", got.Limit.EffectiveBytes>>20)
		}
		if got.InFlightBytes != 64<<20 {
			t.Fatalf("InFlightBytes = %d MiB, want 64 MiB", got.InFlightBytes>>20)
		}
		if got.PressureLimitBytes != math.MaxInt64 {
			t.Fatalf("GOMEMLIMIT with no container limit PressureLimitBytes = %d, want MaxInt64", got.PressureLimitBytes)
		}
	})

	t.Run("provider hook overrides cgroup and host readers", func(t *testing.T) {
		provider := func() (ReplayMemoryLimitInfo, bool) {
			return ReplayMemoryLimitInfo{
				EffectiveBytes: 256 << 20,
				ContainerBytes: 512 << 20,
				Source:         "enterprise-unified",
				Bounded:        true,
			}, true
		}
		host16G := func() (int64, bool) { return 16 << 30, true }
		got := resolveReplayMemoryBudgetWith(provider, noCgroup, host16G, noGoMem)
		if got.Limit.Source != "enterprise-unified" || got.InFlightBytes != 64<<20 {
			t.Fatalf("provider got %+v, want source=enterprise-unified B=64MiB", got)
		}
	})

	t.Run("fallback default-1GiB gives 128MiB in-flight budget", func(t *testing.T) {
		got := resolveReplayMemoryBudgetWith(nil, noCgroup, noHost, noGoMem)
		if got.Limit.Source != "default-1GiB" || got.Limit.Bounded {
			t.Fatalf("fallback got %+v, want source=default-1GiB Bounded=false", got)
		}
		if got.InFlightBytes != DefaultReplayInFlightMaxBytes {
			t.Fatalf("InFlightBytes = %d, want 128MiB", got.InFlightBytes)
		}
		if got.PressureLimitBytes != math.MaxInt64 {
			t.Fatalf("fallback default-1GiB PressureLimitBytes = %d, want MaxInt64", got.PressureLimitBytes)
		}
	})
}

func TestApplyReplaySoftMemoryLimitSafetyNet(t *testing.T) {
	resolved1GiBPod := ResolvedReplayBudget{
		Limit: ReplayMemoryLimitInfo{
			EffectiveBytes: 512 << 20,
			ContainerBytes: 1024 << 20,
			Source:         "cgroup-v2",
			Bounded:        true,
		},
	}

	t.Run("respects GOMEMLIMIT=off opt-out", func(t *testing.T) {
		var setCalled bool
		got := applyReplaySoftMemoryLimitWith(
			func(k string) (string, bool) { return "off", k == "GOMEMLIMIT" },
			resolved1GiBPod,
			func(n int64) int64 {
				if n > 0 {
					setCalled = true
				}
				return math.MaxInt64
			},
			nil,
		)
		if got != 0 || setCalled {
			t.Fatalf("GOMEMLIMIT=off should be no-op, got=%d setCalled=%v", got, setCalled)
		}
	})

	t.Run("installs 90 percent of container cgroup limit when unset", func(t *testing.T) {
		var installed int64
		got := applyReplaySoftMemoryLimitWith(
			func(string) (string, bool) { return "", false },
			resolved1GiBPod,
			func(n int64) int64 {
				if n > 0 {
					installed = n
				}
				return math.MaxInt64
			},
			nil,
		)
		// 90% of 1024 MiB container limit (~921.6 MiB), NOT 90% of 512 MiB effective (460.8 MiB).
		want := (int64(1024<<20) * 90) / 100
		if got != want || installed != want {
			t.Fatalf("got=%d installed=%d, want %d", got, installed, want)
		}
	})

	t.Run("preserves existing tighter GOMEMLIMIT", func(t *testing.T) {
		var setCalled bool
		got := applyReplaySoftMemoryLimitWith(
			func(string) (string, bool) { return "", false },
			resolved1GiBPod,
			func(n int64) int64 {
				if n > 0 {
					setCalled = true
				}
				return 688 << 20
			},
			nil,
		)
		if got != 0 || setCalled {
			t.Fatalf("tighter existing GOMEMLIMIT should not be raised: got=%d setCalled=%v", got, setCalled)
		}
	})

	t.Run("skips unbounded host, sub-128MiB target, and default-1GiB fallback", func(t *testing.T) {
		unboundedHost := ResolvedReplayBudget{
			Limit: ReplayMemoryLimitInfo{
				EffectiveBytes: 16 << 30,
				ContainerBytes: 0,
				Source:         "host-meminfo",
				Bounded:        false,
			},
		}
		if got := applyReplaySoftMemoryLimitWith(nil, unboundedHost, func(int64) int64 { return math.MaxInt64 }, nil); got != 0 {
			t.Fatalf("unbounded host installed %d, want 0", got)
		}

		tiny := ResolvedReplayBudget{
			Limit: ReplayMemoryLimitInfo{
				EffectiveBytes: 64 << 20,
				ContainerBytes: 128 << 20,
				Source:         "cgroup-v2",
				Bounded:        true,
			},
		}
		if got := applyReplaySoftMemoryLimitWith(nil, tiny, func(int64) int64 { return math.MaxInt64 }, nil); got != 0 {
			t.Fatalf("sub-128MiB target installed %d, want 0", got)
		}

		fallback := ResolvedReplayBudget{
			Limit: ReplayMemoryLimitInfo{
				EffectiveBytes: 512 << 20,
				ContainerBytes: 1024 << 20,
				Source:         "default-1GiB",
				Bounded:        false,
			},
		}
		if got := applyReplaySoftMemoryLimitWith(nil, fallback, func(int64) int64 { return math.MaxInt64 }, nil); got != 0 {
			t.Fatalf("default-1GiB fallback installed %d, want 0", got)
		}
	})

	t.Run("second ResolveReplayMemoryBudget ignores self-installed GOMEMLIMIT", func(t *testing.T) {
		prevLimit := debug.SetMemoryLimit(math.MaxInt64)
		prevInstalled := installedReplaySoftLimit.Swap(0)
		t.Cleanup(func() {
			debug.SetMemoryLimit(prevLimit)
			installedReplaySoftLimit.Store(prevInstalled)
		})
		t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", "536870912") // 512 MiB pod
		t.Setenv("GOMEMLIMIT", "")

		first := ResolveReplayMemoryBudget(nil)
		if first.Limit.EffectiveBytes != 256<<20 || first.InFlightBytes != 64<<20 {
			t.Fatalf("first resolve = %+v, want eff=256MiB B=64MiB", first)
		}
		installed := ApplyReplaySoftMemoryLimit(nil)
		wantInstalled := (int64(512<<20) * replaySoftLimitPercent) / 100
		if installed != wantInstalled {
			t.Fatalf("ApplyReplaySoftMemoryLimit = %d, want %d", installed, wantInstalled)
		}

		// A second resolve in the same process must ignore Keploy's own
		// installed 90% soft limit and keep the exact 512 MiB pod curve.
		second := ResolveReplayMemoryBudget(nil)
		if second.Limit.EffectiveBytes != 256<<20 || second.InFlightBytes != 64<<20 || second.PressureLimitBytes != 384<<20 {
			t.Fatalf("second resolve after ApplyReplaySoftMemoryLimit = %+v, want eff=256MiB B=64MiB pressure=384MiB", second)
		}

		// An explicit user change to GOMEMLIMIT (different from self-installed)
		// is still honored.
		debug.SetMemoryLimit(300 << 20)
		third := ResolveReplayMemoryBudget(nil)
		if third.Limit.EffectiveBytes != 300<<20 {
			t.Fatalf("third resolve with explicit user GOMEMLIMIT=300MiB got eff=%d MiB, want 300 MiB", third.Limit.EffectiveBytes>>20)
		}
	})
}

func TestResolveMockMemoryBudgetUnifiedPrecedence(t *testing.T) {
	noCgroup := func() (int64, string, bool) { return 0, "", false }
	noGoMem := func() int64 { return math.MaxInt64 }
	cg1200 := func() (int64, string, bool) { return 1200 << 20, "cgroup-v2", true }
	provider := func() (ReplayMemoryLimitInfo, bool) {
		return ReplayMemoryLimitInfo{
			EffectiveBytes: 1000 << 20,
			ContainerBytes: 2000 << 20,
			Source:         "enterprise-unified",
			Bounded:        true,
		}, true
	}

	t.Run("registered provider overrides cgroup and GOMEMLIMIT", func(t *testing.T) {
		got := resolveMockMemoryBudgetFull("", provider, cg1200, func() int64 { return 688 << 20 }, nil)
		wantB := (int64(1000<<20) * DefaultMockResidencyPercent) / 100
		if got.LimitBytes != 1000<<20 || got.ContainerBytes != 2000<<20 || got.BudgetBytes != wantB || got.Source != "enterprise-unified(30%)" {
			t.Fatalf("got %+v, want eff=1000MiB container=2000MiB B=%d source=enterprise-unified(30%%)", got, wantB)
		}
	})

	t.Run("cgroup tier applies when no provider", func(t *testing.T) {
		got := resolveMockMemoryBudgetFull("", nil, cg1200, noGoMem, nil)
		if got.LimitBytes != 688<<20 || got.Source != "cgroup-v2(30%)" {
			t.Fatalf("got %+v, want eff=688MiB source=cgroup-v2(30%%)", got)
		}
	})

	t.Run("unbounded host keeps main 1GiB default (153.6 MiB budget)", func(t *testing.T) {
		got := resolveMockMemoryBudgetFull("", nil, noCgroup, noGoMem, nil)
		wantEff := deriveEffectiveGoMemLimit(DefaultMockMemoryLimitBytes) // 512 MiB
		wantB := (wantEff * DefaultMockResidencyPercent) / 100            // 153.6 MiB
		if got.LimitBytes != wantEff || got.BudgetBytes != wantB || got.Source != "default-1GiB(30%)" {
			t.Fatalf("got %+v, want eff=%d B=%d source=default-1GiB(30%%)", got, wantEff, wantB)
		}
	})

	t.Run("1GiB pod with 90pct container GOMEMLIMIT keeps exact 153.6 MiB mock budget", func(t *testing.T) {
		cg1GiB := func() (int64, string, bool) { return 1024 << 20, "cgroup-v2", true }
		softLimit := (int64(1024<<20) * replaySoftLimitPercent) / 100 // 921.6 MiB
		got := resolveMockMemoryBudgetFull("", nil, cg1GiB, func() int64 { return softLimit }, nil)
		wantEff := deriveEffectiveGoMemLimit(1024 << 20) // 512 MiB
		wantB := (wantEff * DefaultMockResidencyPercent) / 100
		if got.LimitBytes != wantEff || got.BudgetBytes != wantB || got.Source != "cgroup-v2(30%)" {
			t.Fatalf("got %+v, want eff=%d B=%d source=cgroup-v2(30%%)", got, wantEff, wantB)
		}
	})

	t.Run("live ResolveMockMemoryBudget honors SetReplayMemoryLimitProvider", func(t *testing.T) {
		t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", "1200000000")
		t.Setenv(EnvMockResidentBudget, "")
		restore := SetReplayMemoryLimitProvider(func() (ReplayMemoryLimitInfo, bool) {
			return ReplayMemoryLimitInfo{
				EffectiveBytes: 800 << 20,
				ContainerBytes: 1600 << 20,
				Source:         "provider-live",
				Bounded:        true,
			}, true
		})
		defer restore()

		bProv := ResolveMockMemoryBudget(nil)
		if bProv.LimitBytes != 800<<20 || bProv.Source != "provider-live(30%)" {
			t.Fatalf("live provider got %+v, want eff=800MiB source=provider-live(30%%)", bProv)
		}
	})
}

type budgetCaptureParser struct {
	seen chan *integrations.ReplayBudget
}

func (p *budgetCaptureParser) MatchType(context.Context, []byte) bool { return true }
func (p *budgetCaptureParser) MockNoise() mocknoise.Adapter           { return nil }
func (p *budgetCaptureParser) RecordOutgoing(context.Context, *integrations.RecordSession) error {
	return nil
}
func (p *budgetCaptureParser) MockOutgoing(ctx context.Context, _ net.Conn, _ *models.ConditionalDstCfg, _ integrations.MockMemDb, _ models.OutgoingOptions) error {
	p.seen <- integrations.ReplayBudgetFrom(ctx)
	return nil
}

func TestProxyDispatchAttachesReplayBudget(t *testing.T) {
	cfg := config.New()
	p := New(zap.NewNop(), nil, cfg)

	gen := &budgetCaptureParser{seen: make(chan *integrations.ReplayBudget, 1)}
	p.Integrations[integrations.GENERIC] = gen
	c1, c2 := net.Pipe()
	defer func() { _ = c1.Close() }()
	defer func() { _ = c2.Close() }()

	if err := p.mockGenericOutgoing(context.Background(), c1, &models.ConditionalDstCfg{Addr: "127.0.0.1:9999"}, nil, models.OutgoingOptions{}, zap.NewNop()); err != nil {
		t.Fatalf("mockGenericOutgoing: %v", err)
	}
	genBudget := <-gen.seen
	if genBudget == nil {
		t.Fatal("mockGenericOutgoing did not attach ReplayBudget to ctx")
	}

	my := &budgetCaptureParser{seen: make(chan *integrations.ReplayBudget, 1)}
	p.Integrations[integrations.MYSQL] = my
	if err := p.mockMySQLOutgoing(context.Background(), c1, "127.0.0.1:3306", nil, models.OutgoingOptions{}); err != nil {
		t.Fatalf("mockMySQLOutgoing: %v", err)
	}
	myBudget := <-my.seen
	if myBudget == nil {
		t.Fatal("mockMySQLOutgoing did not attach ReplayBudget to ctx")
	}
	if myBudget != genBudget {
		t.Fatal("proxy did not share one ReplayBudget instance across generic and mysql parsers")
	}

	// Verify Proxy.handleConnection -> Proxy.serveConnection also attaches the
	// shared ReplayBudget to matchedParser.MockOutgoing.
	scCfg := config.New()
	scCfg.Agent.Mode = models.MODE_TEST
	rp := New(zap.NewNop(), fakeDestInfo{dest: ipv4Dest(t, "10.96.0.10:80")}, scCfg)
	rp.nsswitchData = []byte("preseeded-by-test")
	httpCap := &budgetCaptureParser{seen: make(chan *integrations.ReplayBudget, 1)}
	rp.Integrations = map[integrations.IntegrationType]integrations.Integrations{
		integrations.HTTP: httpCap,
	}
	rp.integrationsPriority = []ParserPriority{{Priority: 1, ParserType: integrations.HTTP}}
	if err := rp.Mock(context.Background(), models.OutgoingOptions{DisableMysqlAutoDetect: true, Mocking: true}); err != nil {
		t.Fatalf("rp.Mock: %v", err)
	}
	app, src := acceptedConn(t)
	done := make(chan error, 1)
	go func() { done <- rp.handleConnection(context.Background(), src) }()
	if _, err := app.Write([]byte("GET /health HTTP/1.1\r\nHost: upstream\r\n\r\n")); err != nil {
		t.Fatalf("write request: %v", err)
	}
	var scBudget *integrations.ReplayBudget
	select {
	case scBudget = <-httpCap.seen:
	case <-time.After(5 * time.Second):
		t.Fatal("serveConnection did not dispatch to matched HTTP parser")
	}
	_ = app.Close()
	<-done
	if scBudget == nil {
		t.Fatal("Proxy.serveConnection did not attach ReplayBudget to matchedParser.MockOutgoing ctx")
	}
	if scBudget != rp.getReplayBudget() {
		t.Fatal("Proxy.serveConnection attached a different ReplayBudget than rp.getReplayBudget()")
	}
}

func TestProxyMockDoesNotMutateGlobalGoMemLimitInTests(t *testing.T) {
	prev := debug.SetMemoryLimit(math.MaxInt64)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })

	cfg := config.New()
	cfg.Agent.Mode = models.MODE_TEST
	p := New(zap.NewNop(), fakeDestInfo{dest: ipv4Dest(t, "10.96.0.10:80")}, cfg)
	p.nsswitchData = []byte("preseeded-by-test")
	if err := p.Mock(context.Background(), models.OutgoingOptions{DisableMysqlAutoDetect: true, Mocking: true}); err != nil {
		t.Fatalf("Proxy.Mock: %v", err)
	}
	if got := debug.SetMemoryLimit(-1); got != math.MaxInt64 {
		t.Fatalf("Proxy.Mock mutated process-wide GOMEMLIMIT under go test: got %d, want MaxInt64", got)
	}
}
