package proxy

import (
	"context"
	"math"
	"net"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestResolveReplayMemoryBudgetAllTiersAndOverrides(t *testing.T) {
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
				got := resolveReplayMemoryBudgetWith("", "", "", nil, cg, noHost, gm, nil)
				if got.Limit.EffectiveBytes != tc.wantEffMB<<20 {
					t.Fatalf("EffectiveBytes = %d MiB, want %d MiB", got.Limit.EffectiveBytes>>20, tc.wantEffMB)
				}
				if got.InFlightBytes != tc.wantBMB<<20 {
					t.Fatalf("InFlightBytes = %d MiB, want %d MiB", got.InFlightBytes>>20, tc.wantBMB)
				}
				if got.SpillThresholdBytes != DefaultReplaySpillThresholdBytes {
					t.Fatalf("SpillThresholdBytes = %d, want %d", got.SpillThresholdBytes, DefaultReplaySpillThresholdBytes)
				}
			})
		}
	})

	t.Run("native host uses real host RAM instead of synthetic 1GiB default", func(t *testing.T) {
		host16G := func() (int64, bool) { return 16 << 30, true }
		got := resolveReplayMemoryBudgetWith("", "", "", nil, noCgroup, host16G, noGoMem, nil)
		if got.Limit.Source != "host-meminfo" {
			t.Fatalf("Source = %q, want host-meminfo", got.Limit.Source)
		}
		if got.Limit.EffectiveBytes != 16<<30 {
			t.Fatalf("EffectiveBytes = %d, want 16GiB", got.Limit.EffectiveBytes)
		}
		if got.InFlightBytes != DefaultReplayInFlightMaxBytes {
			t.Fatalf("InFlightBytes = %d, want 128MiB cap", got.InFlightBytes)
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
		got := resolveReplayMemoryBudgetWith("", "", "", provider, noCgroup, host16G, noGoMem, nil)
		if got.Limit.Source != "enterprise-unified" || got.InFlightBytes != 64<<20 {
			t.Fatalf("provider got %+v, want source=enterprise-unified B=64MiB", got)
		}
	})

	t.Run("env overrides and spill threshold boundaries", func(t *testing.T) {
		got := resolveReplayMemoryBudgetWith("256MiB", "10%", "8MiB", nil, noCgroup, noHost, noGoMem, nil)
		if got.Limit.EffectiveBytes != 256<<20 {
			t.Fatalf("EffectiveBytes = %d, want 256MiB", got.Limit.EffectiveBytes)
		}
		wantPct := int64(math.Floor(float64(256<<20) * 0.10))
		if got.InFlightBytes != wantPct {
			t.Fatalf("InFlightBytes = %d, want %d", got.InFlightBytes, wantPct)
		}
		if got.SpillThresholdBytes != 8<<20 {
			t.Fatalf("SpillThresholdBytes = %d, want 8MiB", got.SpillThresholdBytes)
		}

		// Spill threshold at exact floor (64 KiB) accepted; one byte below rejected with warn.
		atFloor := resolveReplayMemoryBudgetWith("", "", "64KiB", nil, noCgroup, noHost, noGoMem, nil)
		if atFloor.SpillThresholdBytes != 64<<10 {
			t.Fatalf("64KiB spill got %d, want 65536", atFloor.SpillThresholdBytes)
		}
		core, logs := observer.New(zap.WarnLevel)
		logger := zap.New(core)
		belowFloor := resolveReplayMemoryBudgetWith("bad", "200%", "65535", nil, noCgroup, noHost, noGoMem, logger)
		if belowFloor.SpillThresholdBytes != DefaultReplaySpillThresholdBytes {
			t.Fatalf("below-floor spill got %d, want default 4MiB", belowFloor.SpillThresholdBytes)
		}
		if logs.Len() != 3 {
			t.Fatalf("expected 3 warning logs for 3 invalid env knobs, got %d", logs.Len())
		}
	})
}

func TestApplyReplaySoftMemoryLimitSafetyNet(t *testing.T) {
	resolved512 := ResolvedReplayBudget{
		Limit: ReplayMemoryLimitInfo{
			EffectiveBytes: 512 << 20,
			Source:         "cgroup-v2",
			Bounded:        true,
		},
	}

	t.Run("respects GOMEMLIMIT=off opt-out", func(t *testing.T) {
		var setCalled bool
		got := applyReplaySoftMemoryLimitWith(
			func(k string) (string, bool) { return "off", k == "GOMEMLIMIT" },
			resolved512,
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

	t.Run("installs 90 percent when unset", func(t *testing.T) {
		var installed int64
		got := applyReplaySoftMemoryLimitWith(
			func(string) (string, bool) { return "", false },
			resolved512,
			func(n int64) int64 {
				if n > 0 {
					installed = n
				}
				return math.MaxInt64
			},
			nil,
		)
		want := (int64(512<<20) * 90) / 100
		if got != want || installed != want {
			t.Fatalf("got=%d installed=%d, want %d", got, installed, want)
		}
	})

	t.Run("preserves existing tighter GOMEMLIMIT", func(t *testing.T) {
		var setCalled bool
		got := applyReplaySoftMemoryLimitWith(
			func(string) (string, bool) { return "", false },
			resolved512,
			func(n int64) int64 {
				if n > 0 {
					setCalled = true
				}
				return 300 << 20
			},
			nil,
		)
		if got != 0 || setCalled {
			t.Fatalf("tighter existing GOMEMLIMIT should not be raised: got=%d setCalled=%v", got, setCalled)
		}
	})

	t.Run("skips sub-128MiB target and default-1GiB fallback", func(t *testing.T) {
		tiny := ResolvedReplayBudget{Limit: ReplayMemoryLimitInfo{EffectiveBytes: 128 << 20, Source: "cgroup-v2"}}
		if got := applyReplaySoftMemoryLimitWith(nil, tiny, func(int64) int64 { return math.MaxInt64 }, nil); got != 0 {
			t.Fatalf("sub-128MiB target installed %d, want 0", got)
		}
		fallback := ResolvedReplayBudget{Limit: ReplayMemoryLimitInfo{EffectiveBytes: 512 << 20, Source: "default-1GiB"}}
		if got := applyReplaySoftMemoryLimitWith(nil, fallback, func(int64) int64 { return math.MaxInt64 }, nil); got != 0 {
			t.Fatalf("default-1GiB fallback installed %d, want 0", got)
		}
	})
}

func TestResolveMockMemoryBudgetUnifiedPrecedence(t *testing.T) {
	noCgroup := func() (int64, string, bool) { return 0, "", false }
	noHost := func() (int64, bool) { return 0, false }
	noGoMem := func() int64 { return math.MaxInt64 }
	cg1200 := func() (int64, string, bool) { return 1200 << 20, "cgroup-v2", true }
	host16G := func() (int64, bool) { return 16 << 30, true }
	provider := func() (ReplayMemoryLimitInfo, bool) {
		return ReplayMemoryLimitInfo{
			EffectiveBytes: 1000 << 20,
			ContainerBytes: 2000 << 20,
			Source:         "enterprise-unified",
			Bounded:        true,
		}, true
	}

	t.Run("KEPLOY_REPLAY_MEMORY_LIMIT overrides provider, cgroup, GOMEMLIMIT, and host", func(t *testing.T) {
		got := resolveMockMemoryBudgetFull("", "512MiB", provider, cg1200, host16G, func() int64 { return 688 << 20 }, nil)
		wantB := (int64(512<<20) * DefaultMockResidencyPercent) / 100
		if got.LimitBytes != 512<<20 || got.BudgetBytes != wantB || !strings.HasPrefix(got.Source, "env-replay-limit(512MiB)") {
			t.Fatalf("got %+v, want eff=512MiB B=%d source=env-replay-limit(512MiB)...", got, wantB)
		}
	})

	t.Run("registered provider overrides cgroup, GOMEMLIMIT, and host", func(t *testing.T) {
		got := resolveMockMemoryBudgetFull("", "", provider, cg1200, host16G, func() int64 { return 688 << 20 }, nil)
		wantB := (int64(1000<<20) * DefaultMockResidencyPercent) / 100
		if got.LimitBytes != 1000<<20 || got.ContainerBytes != 2000<<20 || got.BudgetBytes != wantB || got.Source != "enterprise-unified(30%)" {
			t.Fatalf("got %+v, want eff=1000MiB container=2000MiB B=%d source=enterprise-unified(30%%)", got, wantB)
		}
	})

	t.Run("cgroup overrides host RAM when no env override or provider", func(t *testing.T) {
		got := resolveMockMemoryBudgetFull("", "", nil, cg1200, host16G, noGoMem, nil)
		if got.LimitBytes != 688<<20 || got.Source != "cgroup-v2(30%)" {
			t.Fatalf("got %+v, want eff=688MiB source=cgroup-v2(30%%)", got)
		}
	})

	t.Run("host RAM overrides default-1GiB fallback on native hosts", func(t *testing.T) {
		got := resolveMockMemoryBudgetFull("", "", nil, noCgroup, host16G, noGoMem, nil)
		wantEff := deriveEffectiveGoMemLimit(16 << 30)
		if got.LimitBytes != wantEff || got.Source != "host-meminfo(30%)" {
			t.Fatalf("got %+v, want eff=%d source=host-meminfo(30%%)", got, wantEff)
		}
	})

	t.Run("live ResolveMockMemoryBudget honors KEPLOY_REPLAY_MEMORY_LIMIT and SetReplayMemoryLimitProvider", func(t *testing.T) {
		t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", "1200000000")
		t.Setenv(EnvMockResidentBudget, "")
		t.Setenv(EnvReplayMemoryLimit, "")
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

		t.Setenv(EnvReplayMemoryLimit, "400MiB")
		bEnv := ResolveMockMemoryBudget(nil)
		if bEnv.LimitBytes != 400<<20 || !strings.HasPrefix(bEnv.Source, "env-replay-limit(400MiB)") {
			t.Fatalf("live KEPLOY_REPLAY_MEMORY_LIMIT got %+v, want eff=400MiB", bEnv)
		}
	})

	t.Run("invalid KEPLOY_REPLAY_MEMORY_LIMIT logs warning and falls through", func(t *testing.T) {
		core, logs := observer.New(zap.WarnLevel)
		logger := zap.New(core)
		got := resolveMockMemoryBudgetFull("", "not-a-limit", provider, noCgroup, noHost, noGoMem, logger)
		if got.LimitBytes != 1000<<20 || logs.Len() != 1 {
			t.Fatalf("got %+v logs=%d, want provider fallback and 1 warn", got, logs.Len())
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
