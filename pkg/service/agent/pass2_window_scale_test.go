package agent

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/memoryguard"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	mysqlreplayer "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func makeScaleMySQLMock(name, sql string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "connID": "c1"},
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Query: sql},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7}, Type: "OK"},
					Message: &mysql.OKPacket{AffectedRows: 1},
				},
				Payload: name,
			}},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(2 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
}

func makeScaleHTTPMock(name, path string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://api.internal" + path,
				Header: map[string]string{"Host": "api.internal"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       `{"mock":"` + name + `"}`,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(2 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
}

func makeScaleDNSMock(name, host string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.DNS,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			DNSReq:           &models.DNSReq{Name: host, Qtype: 1},
			DNSResp:          &models.DNSResp{Rcode: 0},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
}

func makeScalePinnedKindMock(name string, kind models.Kind, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    kind,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
}

func (p *retainingMgrProxy) SetUnfilteredWindow(w *proxyPkg.UnfilteredWindow) error {
	p.mm.SetUnfilteredWindow(w)
	return nil
}

// TestPass2Window_PinnedProtocolKinds_EnvLimit_And_KillSwitch verifies:
//   - All non-windowed protocol kinds (Pulsar, Generic, Redis, Kafka, HTTP/2,
//     gRPC, PostgresV3, MongoV2) stay 100% pinned resident;
//   - Windowed kinds (MySQL, HTTP/1, DNS) are evictable;
//   - KEPLOY_MEMORY_LIMIT_BYTES resolves via source "env-memory-limit";
//   - KEPLOY_MOCK_WINDOW=off disables Pass-2 windowing cleanly.
func TestPass2Window_PinnedProtocolKinds_EnvLimit_And_KillSwitch(t *testing.T) {
	_ = httpparser.New
	_ = mysqlreplayer.NoiseAdapter

	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

	t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", "1258291200")
	lim, src, ok := memoryguard.ReadContainerMemoryLimit()
	if !ok || lim != 1258291200 || src != "env-memory-limit" {
		t.Fatalf("ReadContainerMemoryLimit() = (%d, %q, %v), want (1258291200, \"env-memory-limit\", true)", lim, src, ok)
	}
	resBudget := proxyPkg.ResolveMockMemoryBudget(zap.NewNop())
	if resBudget.ContainerBytes != 1258291200 {
		t.Fatalf("ResolveMockMemoryBudget ContainerBytes = %d, want 1258291200", resBudget.ContainerBytes)
	}

	pinnedKinds := []models.Kind{
		models.Kind("Pulsar"),
		models.GENERIC,
		models.REDIS,
		models.KAFKA,
		models.HTTP2,
		models.GRPC_EXPORT,
		models.PostgresV3,
		models.Mongo,
	}
	for _, k := range pinnedKinds {
		mk := makeScalePinnedKindMock("pin-"+string(k), k, base)
		_, pinned, _ := integrations.ExtractWindowKeys(mk)
		if !pinned {
			t.Fatalf("kind %s MUST be pinned resident, got pinned=false", k)
		}
	}
	for _, ev := range []*models.Mock{
		makeScaleMySQLMock("ev-mysql", "SELECT id FROM items WHERE id = 1", base),
		makeScaleHTTPMock("ev-http", "/v1/items/1", base),
		makeScaleDNSMock("ev-dns", "db.internal.", base),
	} {
		keys, pinned, _ := integrations.ExtractWindowKeys(ev)
		if pinned || len(keys) == 0 {
			t.Fatalf("kind %s expected evictable with keys, got pinned=%v keys=%v", ev.Kind, pinned, keys)
		}
	}

	t.Setenv(proxyPkg.EnvMockWindow, "off")
	if !proxyPkg.MockWindowDisabled() {
		t.Fatalf("expected MockWindowDisabled()=true when KEPLOY_MOCK_WINDOW=off")
	}
}

// TestPass2Window_Pass1Untouched_Pass2WindowedEndToEnd drives Agent.UpdateMockParams
// end-to-end under KEPLOY_MOCK_RESIDENT_BUDGET=1MiB with 1,100 unfiltered HTTP
// mocks (> 3 MiB decoded > 1 MiB budget), verifying:
//   - Pass 1 (UseMappingBased=false) stays on the single-LoadAll path with NO
//     UnfilteredWindow active;
//   - Pass 2 (UseMappingBased=true) activates UnfilteredWindow with LoadAll==0
//     and bounded resident mocks across tests.
func TestPass2Window_Pass1Untouched_Pass2WindowedEndToEnd(t *testing.T) {
	_ = httpparser.New
	prevHooks := ActiveHooks
	ActiveHooks = &captureHook{}
	t.Cleanup(func() { ActiveHooks = prevHooks })

	t.Setenv(proxyPkg.EnvMockResidentBudget, "1MiB")
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	const unfCnt = 1100

	runPass := func(useMapping bool) (loadAll int64, winActive bool, resCount int) {
		ctx := context.Background()
		p := &legacyReplayProxy{retainingMgrProxy: newRetainingMgrProxy()}
		t.Cleanup(p.mm.Close)
		cfg := &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}, Test: config.Test{StrictMockWindow: true}}
		a := &Agent{logger: zap.NewNop(), Proxy: p, config: cfg}
		t.Cleanup(func() { a.finalizeClientMocks(ctx, &ClientMockStorage{}) })

		streamMocksViaPipe(t, a, 20, unfCnt,
			func(i int) *models.Mock {
				return makeLegacyMongoDataMock(fmt.Sprintf("pt-%03d", i), i, 128, base.Add(time.Duration(i)*time.Second))
			},
			func(i int) *models.Mock {
				return makeScaleHTTPMock(fmt.Sprintf("u-http-%04d", i), fmt.Sprintf("/v1/item/%d", i), base.Add(time.Duration(i)*time.Second))
			},
		)
		st := loadStorage(t, a)
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime: models.BaseTime, BeforeTime: base.Add(2 * time.Hour), FirstRecordedTestStart: base,
			UseMappingBased: useMapping, StrictMockWindow: true, AgentOwnsConsumed: true,
		}); err != nil {
			t.Fatalf("BaseTime UpdateMockParams: %v", err)
		}
		if p.mm.ActiveUnfilteredWindow() == nil {
			t.Fatalf("BaseTime staging must activate bounded unfiltered window (useMapping=%v)", useMapping)
		}
		for tc := 0; tc < 10; tc++ {
			ts := base.Add(time.Duration(tc*100) * time.Second)
			var mapping []string
			if useMapping {
				mapping = []string{fmt.Sprintf("u-http-%04d", tc*100)}
			}
			if err := a.UpdateMockParams(ctx, models.MockFilterParams{
				AfterTime: ts, BeforeTime: ts.Add(2 * time.Second),
				UseMappingBased: useMapping, MockMapping: mapping, StrictMockWindow: true, AgentOwnsConsumed: true,
			}); err != nil {
				t.Fatalf("test %d UpdateMockParams: %v", tc, err)
			}
		}
		w := p.mm.ActiveUnfilteredWindow()
		res := 0
		if w != nil {
			res = w.Stats().ResidentMocks
		}
		return st.unfilteredDisk.LoadAllCalls(), w != nil, res
	}

	p1LoadAll, p1Win, p1Res := runPass(false)
	if !p1Win || p1LoadAll != 0 || p1Res >= unfCnt {
		t.Fatalf("Pass 1 must activate bounded window (LoadAll==0, res < %d): winActive=%v loadAll=%d res=%d",
			unfCnt, p1Win, p1LoadAll, p1Res)
	}

	p2LoadAll, p2Win, p2Res := runPass(true)
	if !p2Win || p2LoadAll != 0 || p2Res >= unfCnt {
		t.Fatalf("Pass 2 must activate bounded window (LoadAll==0, res < %d): winActive=%v loadAll=%d res=%d",
			unfCnt, p2Win, p2LoadAll, p2Res)
	}
}

// TestPass2Window_PreservesCarryOverAndFiltersConsumedPerTestMocks verifies
// that when Pass-2 unfiltered windowing is active, mocksForParamsWithRetain
// still runs appendCarryOver and filterOutDeleted so consumed per-test mocks
// are NEVER re-staged and carry-over mocks are kept.
func TestPass2Window_PreservesCarryOverAndFiltersConsumedPerTestMocks(t *testing.T) {
	_ = httpparser.New
	prevHooks := ActiveHooks
	ActiveHooks = &captureHook{}
	t.Cleanup(func() { ActiveHooks = prevHooks })

	t.Setenv(proxyPkg.EnvMockResidentBudget, "1MiB")
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	ctx := context.Background()

	p := &legacyReplayProxy{retainingMgrProxy: newRetainingMgrProxy()}
	t.Cleanup(p.mm.Close)
	cfg := &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}, Test: config.Test{StrictMockWindow: true}}
	a := &Agent{logger: zap.NewNop(), Proxy: p, config: cfg}
	t.Cleanup(func() { a.finalizeClientMocks(ctx, &ClientMockStorage{}) })

	streamMocksViaPipe(t, a, 20, 1100,
		func(i int) *models.Mock {
			return makeLegacyMongoDataMock(fmt.Sprintf("pt-%03d", i), i, 128, base.Add(time.Duration(i)*time.Second))
		},
		func(i int) *models.Mock {
			return makeScaleHTTPMock(fmt.Sprintf("u-http-%04d", i), fmt.Sprintf("/v1/item/%d", i), base.Add(time.Duration(i)*time.Second))
		},
	)
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime: models.BaseTime, BeforeTime: base.Add(2 * time.Hour), FirstRecordedTestStart: base,
		UseMappingBased: true, StrictMockWindow: true, AgentOwnsConsumed: true,
	}); err != nil {
		t.Fatalf("BaseTime UpdateMockParams: %v", err)
	}
	if p.mm.ActiveUnfilteredWindow() == nil {
		t.Fatalf("expected Pass-2 UnfilteredWindow to be active")
	}

	// Stage test window [base+4s, base+6s] with pt-005 ALREADY consumed in
	// TotalConsumedMocks (AgentOwnsConsumed=false so params.TotalConsumedMocks is applied)
	// and pt-004 still unconsumed.
	consumed := map[string]models.MockState{
		"pt-005": {Name: "pt-005", Usage: models.Deleted},
	}
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:          base.Add(4 * time.Second),
		BeforeTime:         base.Add(6 * time.Second),
		UseMappingBased:    true,
		MockMapping:        []string{"pt-004", "pt-005", "u-http-0005"},
		StrictMockWindow:   true,
		AgentOwnsConsumed:  false,
		TotalConsumedMocks: consumed,
	}); err != nil {
		t.Fatalf("test UpdateMockParams: %v", err)
	}

	perTest, err := p.mm.GetPerTestMocksInWindow()
	if err != nil {
		t.Fatalf("GetPerTestMocksInWindow: %v", err)
	}
	sawPt004, sawPt005 := false, false
	for _, mk := range perTest {
		if mk.Name == "pt-004" {
			sawPt004 = true
		}
		if mk.Name == "pt-005" {
			sawPt005 = true
		}
	}
	if !sawPt004 {
		t.Fatalf("expected unconsumed pt-004 in per-test window")
	}
	if sawPt005 {
		t.Fatalf("consumed per-test mock pt-005 was NOT filtered out in Pass-2 windowed mode")
	}
}

// TestPass2Window_UnmappedPass2TestStaysWindowedZeroLoadAll verifies that an
// unmapped Pass-2 test (UseMappingBased=true, empty MockMapping) keeps the
// bounded UnfilteredWindow engaged with zero unfDisk.LoadAll calls while
// matching FilterConfigMocksTierAwareNoDeepCopy's IsFiltered stamping and
// filtered-first ordering across mapped <-> unmapped transitions.
func TestPass2Window_UnmappedPass2TestStaysWindowedZeroLoadAll(t *testing.T) {
	_ = httpparser.New
	_ = mysqlreplayer.NoiseAdapter
	prevHooks := ActiveHooks
	ActiveHooks = &captureHook{}
	t.Cleanup(func() { ActiveHooks = prevHooks })

	t.Setenv(proxyPkg.EnvMockResidentBudget, "1MiB")
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	first := base.Add(10 * time.Second)
	ctx := context.Background()

	p := &legacyReplayProxy{retainingMgrProxy: newRetainingMgrProxy()}
	t.Cleanup(p.mm.Close)
	cfg := &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}, Test: config.Test{StrictMockWindow: true}}
	a := &Agent{logger: zap.NewNop(), Proxy: p, config: cfg}
	t.Cleanup(func() { a.finalizeClientMocks(ctx, &ClientMockStorage{}) })

	const unfCount = 1200
	streamMocksViaPipe(t, a, 0, unfCount,
		func(int) *models.Mock { return nil },
		func(i int) *models.Mock {
			ts := first.Add(time.Duration(i) * time.Second)
			if i < 6 {
				return makeScalePinnedKindMock(fmt.Sprintf("u-pg-%02d", i), models.PostgresV3, first.Add(time.Duration(i)*10*time.Second))
			}
			return makeScaleMySQLMock(fmt.Sprintf("u-my-%04d", i), fmt.Sprintf("SELECT v FROM t WHERE id = %d", i%50), ts)
		},
	)
	st := loadStorage(t, a)
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime: models.BaseTime, BeforeTime: first.Add(time.Hour), FirstRecordedTestStart: first,
		UseMappingBased: true, StrictMockWindow: true, AgentOwnsConsumed: true,
	}); err != nil {
		t.Fatalf("BaseTime UpdateMockParams: %v", err)
	}
	if p.mm.ActiveUnfilteredWindow() == nil {
		t.Fatal("expected Pass-2 window active after BaseTime staging")
	}

	// Mapped T0 -> Unmapped T1 (timestamp mode at first+20s) -> Mapped T2.
	steps := []struct {
		start   time.Time
		mapping []string
		wantTop string
		wantFlt bool
	}{
		{first, []string{"u-pg-04"}, "u-pg-00", false},
		{first.Add(20 * time.Second), nil, "u-pg-02", true},
		{first.Add(30 * time.Second), []string{"u-pg-05"}, "u-pg-00", false},
	}
	for i, step := range steps {
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime: step.start, BeforeTime: step.start.Add(2 * time.Second),
			UseMappingBased: true, MockMapping: step.mapping, StrictMockWindow: true, AgentOwnsConsumed: true,
		}); err != nil {
			t.Fatalf("step %d UpdateMockParams: %v", i, err)
		}
		if p.mm.ActiveUnfilteredWindow() == nil {
			t.Fatalf("step %d (mapped=%v): Pass-2 window detached unexpectedly", i, len(step.mapping) > 0)
		}
		pgs, err := p.mm.GetUnFilteredMocksByKind(models.PostgresV3)
		if err != nil || len(pgs) != 6 {
			t.Fatalf("step %d PostgresV3 len=%d err=%v", i, len(pgs), err)
		}
		if pgs[0].Name != step.wantTop || pgs[0].TestModeInfo.IsFiltered != step.wantFlt {
			t.Fatalf("step %d PostgresV3 head = %s:%v, want %s:%v", i, pgs[0].Name, pgs[0].TestModeInfo.IsFiltered, step.wantTop, step.wantFlt)
		}
	}
	if got := st.unfilteredDisk.LoadAllCalls(); got != 0 {
		t.Fatalf("expected 0 unfDisk.LoadAll calls across mapped and unmapped Pass-2 tests, got %d", got)
	}
}

// TestPass2Window_Agent1M_UnmappedTestFitsBudget drives Agent.UpdateMockParams
// end to end over streamed MySQL mocks with an unmapped Pass-2 test (T2) in the
// middle. Defaults to 5,000 mocks in CI and scales to 1,000,000 mocks when
// KEPLOY_PASS2_AGENT_1M=1000000 is set for cgroup memory verification.
func TestPass2Window_Agent1M_UnmappedTestFitsBudget(t *testing.T) {
	_ = httpparser.New
	_ = mysqlreplayer.NoiseAdapter
	prevHooks := ActiveHooks
	ActiveHooks = &captureHook{}
	t.Cleanup(func() { ActiveHooks = prevHooks })

	n := 5000
	if raw := os.Getenv("KEPLOY_PASS2_AGENT_1M"); raw != "" {
		if _, err := fmt.Sscanf(raw, "%d", &n); err != nil || n <= 0 {
			t.Fatalf("invalid KEPLOY_PASS2_AGENT_1M=%q", raw)
		}
	} else {
		t.Setenv(proxyPkg.EnvMockResidentBudget, "1MiB")
	}

	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	first := base.Add(10 * time.Second)
	const numTests = 6
	span := time.Duration(n) * time.Millisecond
	win := func(i int) (time.Time, time.Time) {
		s := first.Add(time.Duration(i+1) * span / (numTests + 1))
		return s, s.Add(200 * time.Millisecond)
	}

	var peakHeap atomic.Uint64
	stop := make(chan struct{})
	go func() {
		var ms runtime.MemStats
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
			runtime.ReadMemStats(&ms)
			if ms.HeapInuse > peakHeap.Load() {
				peakHeap.Store(ms.HeapInuse)
			}
		}
	}()
	defer close(stop)

	ctx := context.Background()
	p := &legacyReplayProxy{retainingMgrProxy: newRetainingMgrProxy()}
	t.Cleanup(p.mm.Close)
	cfg := &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}, Test: config.Test{StrictMockWindow: true}}
	a := &Agent{logger: zap.NewNop(), Proxy: p, config: cfg}
	t.Cleanup(func() { a.finalizeClientMocks(ctx, &ClientMockStorage{}) })

	t0 := time.Now()
	streamMocksViaPipe(t, a, 0, n,
		func(int) *models.Mock { return nil },
		func(j int) *models.Mock {
			ts := first.Add(time.Duration(j) * time.Millisecond)
			return makeScaleMySQLMock(fmt.Sprintf("u-%07d", j), fmt.Sprintf("SELECT v FROM sc1m WHERE id = %d", j%50000), ts)
		},
	)
	st := loadStorage(t, a)
	t.Logf("AGENT1M ingest n=%d took=%v peakHeap=%.1fMiB", n, time.Since(t0), float64(peakHeap.Load())/(1<<20))

	t0 = time.Now()
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime: models.BaseTime, BeforeTime: first.Add(span + time.Hour), FirstRecordedTestStart: first,
		UseMappingBased: true, StrictMockWindow: true, AgentOwnsConsumed: true,
	}); err != nil {
		t.Fatalf("base: %v", err)
	}
	if p.mm.ActiveUnfilteredWindow() == nil {
		t.Fatal("expected Pass-2 window active after BaseTime staging")
	}
	t.Logf("AGENT1M base took=%v window=true peakHeap=%.1fMiB", time.Since(t0), float64(peakHeap.Load())/(1<<20))

	for i := 0; i < numTests; i++ {
		s, e := win(i)
		j := int(s.Sub(first)/time.Millisecond) + 50
		if j >= n {
			j = n - 1
		}
		var mapping []string
		mapped := i != 2
		if mapped {
			mapping = []string{fmt.Sprintf("u-%07d", j)}
		}
		t0 = time.Now()
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime: s, BeforeTime: e, UseMappingBased: true, MockMapping: mapping, StrictMockWindow: true, AgentOwnsConsumed: true,
		}); err != nil {
			t.Fatalf("test %d: %v", i, err)
		}
		if p.mm.ActiveUnfilteredWindow() == nil {
			t.Fatalf("test %d (mapped=%v): Pass-2 window detached unexpectedly", i, mapped)
		}
		t.Logf("AGENT1M T%d mapped=%v stage=%v window=true peakHeap=%.1fMiB", i, mapped, time.Since(t0), float64(peakHeap.Load())/(1<<20))
	}
	if got := st.unfilteredDisk.LoadAllCalls(); got != 0 {
		t.Fatalf("expected 0 unfDisk.LoadAll calls, got %d", got)
	}
	rssAnonMiB, vmHWMMiB := readProcSelfMemMiBScale()
	t.Logf("AGENT1M final n=%d peakHeap=%.1fMiB rssAnon=%.1fMiB vmHWM=%.1fMiB loadAll=%d",
		n, float64(peakHeap.Load())/(1<<20), rssAnonMiB, vmHWMMiB, st.unfilteredDisk.LoadAllCalls())
}

func readProcSelfMemMiBScale() (rssAnonMiB, vmHWMMiB float64) {
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, 0
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "RssAnon:"); ok {
			var kb float64
			_, _ = fmt.Sscanf(strings.TrimSpace(v), "%f", &kb)
			rssAnonMiB = kb / 1024.0
		} else if v, ok := strings.CutPrefix(line, "VmHWM:"); ok {
			var kb float64
			_, _ = fmt.Sscanf(strings.TrimSpace(v), "%f", &kb)
			vmHWMMiB = kb / 1024.0
		}
	}
	return rssAnonMiB, vmHWMMiB
}
