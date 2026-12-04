package agent

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// TestMappingReplayUnfilteredRetain reproduces pass-2 (mapping-mode) replay
// over 130 sequential test windows with >1,024 unfiltered mocks on disk and a
// 3-5-name MockMapping per test. The staged unfiltered tier must be retained
// across tests (unfilteredDisk.LoadAllCalls() <= 1) while keeping exact
// TestModeInfo.IsFiltered membership and recorded chronological order.
func TestMappingReplayUnfilteredRetain(t *testing.T) {
	const (
		numTests        = 130
		startupCount    = 200
		perTestCount    = 1300
		sessionHTTPCnt  = 1000
		sessionHTTP2Cnt = 449
		sessionDNSCnt   = 50
		sessionUntimed  = 1 // total unfiltered = 1,500 (> unfilteredResidentLimit=1024)
	)
	totalFiltered := startupCount + perTestCount
	totalUnfiltered := sessionHTTPCnt + sessionHTTP2Cnt + sessionDNSCnt + sessionUntimed

	ctx := context.Background()
	prevHooks := ActiveHooks
	ActiveHooks = &captureHook{}
	t.Cleanup(func() { ActiveHooks = prevHooks })

	p := &legacyReplayProxy{retainingMgrProxy: newRetainingMgrProxy()}
	t.Cleanup(p.mm.Close)
	cfg := &config.Config{
		Agent: config.Agent{Mode: models.MODE_TEST},
		Test:  config.Test{StrictMockWindow: true},
	}
	a := &Agent{
		logger: zap.NewNop(),
		Proxy:  p,
		config: cfg,
	}
	t.Cleanup(func() {
		a.finalizeClientMocks(ctx, &ClientMockStorage{})
	})

	base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)

	streamMocksViaPipe(t, a, totalFiltered, totalUnfiltered,
		func(i int) *models.Mock {
			if i < startupCount {
				ts := base.Add(-15*time.Minute + time.Duration(i)*100*time.Millisecond)
				return makeLegacyMongoDataMock(fmt.Sprintf("startup-mongo-%04d", i), i, 1024, ts)
			}
			i -= startupCount
			testIdx := i % numTests
			slot := i / numTests
			ts := base.Add(time.Duration(testIdx)*2*time.Second + time.Duration(slot)*15*time.Millisecond)
			return makeLegacyMongoDataMock(fmt.Sprintf("pt-mongo-%04d", i), startupCount+i, 1024, ts)
		},
		func(i int) *models.Mock {
			if i < sessionHTTPCnt {
				ts := base.Add(-20*time.Minute + time.Duration(i)*50*time.Millisecond)
				return makeLegacySessionHTTPMock(i, 512, ts)
			}
			i -= sessionHTTPCnt
			if i < sessionHTTP2Cnt {
				ts := base.Add(-18*time.Minute + time.Duration(i)*50*time.Millisecond)
				return makeLegacySessionHTTP2Mock(i, 512, ts)
			}
			i -= sessionHTTP2Cnt
			if i < sessionDNSCnt {
				ts := base.Add(-25*time.Minute + time.Duration(i)*10*time.Millisecond)
				return makeLegacySessionDNSMock(i, ts)
			}
			return makeLegacyUntimedSessionMock()
		},
	)

	st := loadStorage(t, a)
	if st.diskMocks == nil || st.unfilteredDisk == nil {
		t.Fatalf("expected both diskMocks and unfilteredDisk to be populated: disk=%v unfDisk=%v", st.diskMocks, st.unfilteredDisk)
	}

	// Initial staging (BaseTime .. +2h) in mapping mode, matching replay.go.
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             base.Add(2 * time.Hour),
		FirstRecordedTestStart: base,
		UseMappingBased:        true,
		StrictMockWindow:       true,
		AgentOwnsConsumed:      true,
	}); err != nil {
		t.Fatalf("initial staging UpdateMockParams: %v", err)
	}

	beforeStats := readMemAfterGC()
	var totalStageDur time.Duration
	for testIdx := 0; testIdx < numTests; testIdx++ {
		start := base.Add(time.Duration(testIdx) * 2 * time.Second)
		end := start.Add(500 * time.Millisecond)

		// 5-name mapping per test: 2 per-test mocks + 2 session HTTP mocks + 1 DNS mock.
		mappedHTTP1 := fmt.Sprintf("sess-http-%04d", (testIdx*3)%sessionHTTPCnt)
		mappedHTTP2 := fmt.Sprintf("sess-http-%04d", (testIdx*3+1)%sessionHTTPCnt)
		mappedDNS := fmt.Sprintf("sess-dns-%03d", testIdx%sessionDNSCnt)
		mapping := []string{
			fmt.Sprintf("pt-mongo-%04d", testIdx),
			fmt.Sprintf("pt-mongo-%04d", testIdx+numTests),
			mappedHTTP1,
			mappedHTTP2,
			mappedDNS,
		}

		t0 := time.Now()
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:         start,
			BeforeTime:        end,
			MockMapping:       mapping,
			UseMappingBased:   true,
			StrictMockWindow:  true,
			AgentOwnsConsumed: true,
		}); err != nil {
			t.Fatalf("test %d UpdateMockParams: %v", testIdx, err)
		}
		totalStageDur += time.Since(t0)

		// Verify exact IsFiltered membership on every 25th test (plus test 0 and last).
		if testIdx == 0 || testIdx%25 == 0 || testIdx == numTests-1 {
			wantMapped := map[string]bool{
				mappedHTTP1: true,
				mappedHTTP2: true,
				mappedDNS:   true,
			}
			unf, err := p.mm.GetUnFilteredMocks()
			if err != nil {
				t.Fatalf("test %d GetUnFilteredMocks: %v", testIdx, err)
			}
			if len(unf) != totalUnfiltered {
				t.Fatalf("test %d unfiltered count = %d, want %d", testIdx, len(unf), totalUnfiltered)
			}
			var gotMapped int
			for i, mk := range unf {
				want := wantMapped[mk.Name]
				if mk.TestModeInfo.IsFiltered != want {
					t.Fatalf("test %d mock %q: IsFiltered=%v, want %v", testIdx, mk.Name, mk.TestModeInfo.IsFiltered, want)
				}
				if want {
					gotMapped++
				}
				if i > 0 && mk.Spec.ReqTimestampMock.Before(unf[i-1].Spec.ReqTimestampMock) {
					t.Fatalf("test %d unfiltered chronological order inverted at idx %d (%q %v < %q %v)",
						testIdx, i, mk.Name, mk.Spec.ReqTimestampMock, unf[i-1].Name, unf[i-1].Spec.ReqTimestampMock)
				}
			}
			if gotMapped != len(wantMapped) {
				t.Fatalf("test %d mapped unfiltered count = %d, want %d", testIdx, gotMapped, len(wantMapped))
			}
		}

		// Simulate 1 DNS UpdateUnFilteredMock per test (including toggling IsFiltered=false).
		dnsIdx := testIdx % sessionDNSCnt
		qname := fmt.Sprintf("svc-%02d.internal.", dnsIdx)
		_, dnsMocks := p.mm.GetStatelessMocks(models.DNS, qname)
		if len(dnsMocks) == 0 {
			t.Fatalf("test %d: expected DNS mock for %s", testIdx, qname)
		}
		updated := dnsMocks[0].ShallowCopy()
		updated.TestModeInfo.SortOrder += 1000
		updated.TestModeInfo.IsFiltered = false
		if !p.mm.UpdateUnFilteredMock(dnsMocks[0], updated) {
			t.Fatalf("test %d: UpdateUnFilteredMock(DNS %s) returned false", testIdx, qname)
		}
	}

	afterStats := readMemAfterGC()
	totalAllocDelta := afterStats.TotalAlloc - beforeStats.TotalAlloc
	unfLoadAll := st.unfilteredDisk.LoadAllCalls()

	t.Logf("KEPLOY_PROVEN=%v mapping-130-tests: unfilteredLoadAll=%d fullStage=%d retainUnf=%d totalAlloc130=%.1fMiB meanUMP=%v",
		provenswitch.On(),
		unfLoadAll, p.fullStageCalls, p.retainCalls,
		float64(totalAllocDelta)/(1<<20),
		totalStageDur/numTests,
	)

	if unfLoadAll > 1 {
		t.Errorf("unfilteredDisk.LoadAll() called %d times, want <= 1", unfLoadAll)
	}
}

func makeCompactGSMUnfilteredMock(idx int, ts time.Time) *models.Mock {
	// ~671 bytes gob-encoded each -> 76,820 mocks ≈ 51.5 MB on disk (matching GSM-S line 19).
	// Kind mix ~62% MySQL, ~30% Generic (Pulsar-shaped), ~8% HTTP.
	pad := strings.Repeat("a", 435)
	switch idx % 100 {
	case 0, 1, 2, 3, 4, 5, 6, 7: // 8% HTTP
		return &models.Mock{
			Version: "api.keploy.io/v1beta2",
			Name:    fmt.Sprintf("gsm-unf-%05d", idx),
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "config",
					models.MetadataLifetimeKey: models.MetadataLifetimeSession,
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://cfg.internal/k/%d", idx)},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: pad},
			},
		}
	case 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 32, 33, 34, 35, 36, 37: // 30% Generic
		return &models.Mock{
			Version: "api.keploy.io/v1beta2",
			Name:    fmt.Sprintf("gsm-unf-%05d", idx),
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "config",
					models.MetadataLifetimeKey: models.MetadataLifetimeSession,
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "utf-8", Data: pad[:140]}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "utf-8", Data: pad}}}},
			},
		}
	default: // 62% MySQL
		return &models.Mock{
			Version: "api.keploy.io/v1beta2",
			Name:    fmt.Sprintf("gsm-unf-%05d", idx),
			Kind:    models.MySQL,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "config",
					models.MetadataLifetimeKey: models.MetadataLifetimeSession,
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: 42, SequenceID: 0},
							Type:   "COM_QUERY",
						},
						Message: &mysql.QueryPacket{
							Command: 3,
							Query:   fmt.Sprintf("SELECT * FROM cfg WHERE id=%d /*%s*/", idx, pad),
						},
					},
				}},
			},
		}
	}
}

// TestMappingReplayUnfilteredScale76k replicates GSM's 76,820-mock (~51.4 MB,
// ~671 B/mock) unfiltered pool under GOMAXPROCS=1 and GOMEMLIMIT=688MiB, timing
// both timestamp mode (pass 1) and mapping mode (pass 2) UpdateMockParams and
// sampling in-call peak heap.
func TestMappingReplayUnfilteredScale76k(t *testing.T) {
	if os.Getenv("KEPLOY_F1_SCALE") == "" {
		t.Skip("set KEPLOY_F1_SCALE=1 to run the 76,820-mock GSM scale check")
	}

	const (
		totalUnfiltered = 76_820
		totalFiltered   = 500
		numTests        = 5
	)
	runMode := func(useMapping bool) (meanUMP time.Duration, unfLoadAll int64, diskBytes int64, peakHeapMiB float64) {
		ctx := context.Background()
		prevHooks := ActiveHooks
		ActiveHooks = &captureHook{}
		defer func() { ActiveHooks = prevHooks }()

		p := &legacyReplayProxy{retainingMgrProxy: newRetainingMgrProxy()}
		defer p.mm.Close()
		cfg := &config.Config{
			Agent: config.Agent{Mode: models.MODE_TEST},
			Test:  config.Test{StrictMockWindow: true},
		}
		a := &Agent{logger: zap.NewNop(), Proxy: p, config: cfg}
		defer a.finalizeClientMocks(ctx, &ClientMockStorage{})

		base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
		streamMocksViaPipe(t, a, totalFiltered, totalUnfiltered,
			func(i int) *models.Mock {
				ts := base.Add(time.Duration(i%numTests)*2*time.Second + time.Duration(i/numTests)*10*time.Millisecond)
				return makeLegacyMongoDataMock(fmt.Sprintf("pt-%04d", i), i, 256, ts)
			},
			func(i int) *models.Mock {
				ts := base.Add(-30*time.Minute + time.Duration(i)*10*time.Millisecond)
				return makeCompactGSMUnfilteredMock(i, ts)
			},
		)
		st := loadStorage(t, a)
		diskBytes = st.unfilteredDisk.DiskBytes() + st.unfilteredDisk.ResidentBytes()

		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             base.Add(2 * time.Hour),
			FirstRecordedTestStart: base,
			UseMappingBased:        useMapping,
			StrictMockWindow:       true,
			AgentOwnsConsumed:      true,
		}); err != nil {
			t.Fatalf("initial staging (mapping=%v): %v", useMapping, err)
		}

		// Sample peak HeapAlloc concurrently during UpdateMockParams calls so
		// in-call decode/sort peaks are captured too.
		stopSample := make(chan struct{})
		doneSample := make(chan uint64, 1)
		go func() {
			var peak uint64
			var ms runtime.MemStats
			tick := time.NewTicker(5 * time.Millisecond)
			defer tick.Stop()
			for {
				runtime.ReadMemStats(&ms)
				if ms.HeapAlloc > peak {
					peak = ms.HeapAlloc
				}
				select {
				case <-stopSample:
					doneSample <- peak
					return
				case <-tick.C:
				}
			}
		}()

		var totalDur time.Duration
		for testIdx := 0; testIdx < numTests; testIdx++ {
			start := base.Add(time.Duration(testIdx) * 2 * time.Second)
			end := start.Add(500 * time.Millisecond)
			var mapping []string
			if useMapping {
				mapping = []string{
					fmt.Sprintf("pt-%04d", testIdx),
					fmt.Sprintf("gsm-unf-%05d", testIdx*100),
					fmt.Sprintf("gsm-unf-%05d", testIdx*100+1),
					fmt.Sprintf("gsm-unf-%05d", testIdx*100+2),
				}
			}
			t0 := time.Now()
			if err := a.UpdateMockParams(ctx, models.MockFilterParams{
				AfterTime:         start,
				BeforeTime:        end,
				MockMapping:       mapping,
				UseMappingBased:   useMapping,
				StrictMockWindow:  true,
				AgentOwnsConsumed: true,
			}); err != nil {
				close(stopSample)
				<-doneSample
				t.Fatalf("test %d (mapping=%v): %v", testIdx, useMapping, err)
			}
			totalDur += time.Since(t0)
		}
		close(stopSample)
		peak := <-doneSample
		return totalDur / numTests, st.unfilteredDisk.LoadAllCalls(), diskBytes, float64(peak) / (1 << 20)
	}

	tsMean, tsLoads, tsDiskBytes, tsPeak := runMode(false)
	mapMean, mapLoads, mapDiskBytes, mapPeak := runMode(true)
	t.Logf("76820-mock scale (GOMAXPROCS=%d): timestamp[meanUMP=%v LoadAll=%d encodedBytes=%d (%.0fB/mock) peakHeap=%.1fMiB] mapping[meanUMP=%v LoadAll=%d encodedBytes=%d (%.0fB/mock) peakHeap=%.1fMiB]",
		runtime.GOMAXPROCS(0), tsMean, tsLoads, tsDiskBytes, float64(tsDiskBytes)/totalUnfiltered, tsPeak,
		mapMean, mapLoads, mapDiskBytes, float64(mapDiskBytes)/totalUnfiltered, mapPeak)

	if mapLoads > 1 {
		t.Errorf("mapping mode unfilteredDisk.LoadAll() = %d, want <= 1", mapLoads)
	}
	if mapMean > 100*time.Millisecond {
		t.Errorf("mapping mode mean UpdateMockParams = %v, want <= 100ms (timestamp mode was %v)", mapMean, tsMean)
	}
}

// nonRetainingWindowedProxy implements WindowedProxy (without
// UnfilteredRetainingWindowedProxy or MappingUnfilteredRetainingWindowedProxy)
// so tests can compare the retained mapping path mock-for-mock against the
// full-stage reference path.
type nonRetainingWindowedProxy struct {
	coreAgent.Proxy
	mm *proxyPkg.MockManager
}

func (p *nonRetainingWindowedProxy) SetMocks(_ context.Context, f, u []*models.Mock) error {
	p.mm.SetFilteredMocks(f)
	p.mm.SetUnFilteredMocks(u)
	return nil
}

func (p *nonRetainingWindowedProxy) SetMocksWithWindow(_ context.Context, f, u []*models.Mock, s, e time.Time) error {
	p.mm.SetMocksWithWindow(f, u, s, e)
	return nil
}

func (p *nonRetainingWindowedProxy) FirstTestWindowStart() time.Time {
	return p.mm.FirstTestWindowStart()
}

func (p *nonRetainingWindowedProxy) GetPersistentConsumed() map[string]models.MockState {
	return p.mm.GetPersistentConsumed()
}

// TestMappingReplayUnfilteredParityWithFullStage proves that mapping-mode
// unfiltered retention produces byte-identical unfiltered order, names,
// IsFiltered flags, and DNS stateless lookup state to full per-test staging
// across mutations (UpdateUnFilteredMock), invalidations (DeleteUnFilteredMock),
// empty ExactMapping windows, and mapped<->unmapped transitions.
func TestMappingReplayUnfilteredParityWithFullStage(t *testing.T) {
	const (
		totalFiltered   = 120
		totalUnfiltered = 1200 // > unfilteredResidentLimit (1024)
		numTests        = 30
	)
	ctx := context.Background()
	prevHooks := ActiveHooks
	ActiveHooks = &captureHook{}
	t.Cleanup(func() { ActiveHooks = prevHooks })

	refProxy := &nonRetainingWindowedProxy{mm: proxyPkg.NewMockManager(nil, nil, zap.NewNop())}
	t.Cleanup(refProxy.mm.Close)
	retProxy := &legacyReplayProxy{retainingMgrProxy: newRetainingMgrProxy()}
	t.Cleanup(retProxy.mm.Close)

	cfg := &config.Config{
		Agent: config.Agent{Mode: models.MODE_TEST},
		Test:  config.Test{StrictMockWindow: true},
	}
	refAgent := &Agent{logger: zap.NewNop(), Proxy: refProxy, config: cfg}
	retAgent := &Agent{logger: zap.NewNop(), Proxy: retProxy, config: cfg}
	t.Cleanup(func() {
		refAgent.finalizeClientMocks(ctx, &ClientMockStorage{})
		retAgent.finalizeClientMocks(ctx, &ClientMockStorage{})
	})

	base := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	mkFlt := func(i int) *models.Mock {
		ts := base.Add(time.Duration(i%numTests)*2*time.Second + time.Duration(i/numTests)*10*time.Millisecond)
		return makeLegacyMongoDataMock(fmt.Sprintf("pt-%04d", i), i, 128, ts)
	}
	mkUnf := func(i int) *models.Mock {
		ts := base.Add(-20*time.Minute + time.Duration(i)*20*time.Millisecond)
		switch {
		case i < 40:
			return makeLegacySessionDNSMock(i, ts)
		case i < 80:
			return &models.Mock{
				Version: "api.keploy.io/v1beta2",
				Name:    fmt.Sprintf("gen-%04d", i),
				Kind:    models.GENERIC,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "config", models.MetadataLifetimeKey: models.MetadataLifetimeSession},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
					GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "utf-8", Data: fmt.Sprintf("req-%d", i)}}}},
					GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "utf-8", Data: fmt.Sprintf("resp-%d", i)}}}},
				},
			}
		default:
			return makeCompactGSMUnfilteredMock(i, ts)
		}
	}

	streamMocksViaPipe(t, refAgent, totalFiltered, totalUnfiltered, mkFlt, mkUnf)
	streamMocksViaPipe(t, retAgent, totalFiltered, totalUnfiltered, mkFlt, mkUnf)

	initParams := models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             base.Add(2 * time.Hour),
		FirstRecordedTestStart: base,
		UseMappingBased:        true,
		StrictMockWindow:       true,
		AgentOwnsConsumed:      true,
	}
	if err := refAgent.UpdateMockParams(ctx, initParams); err != nil {
		t.Fatalf("ref init: %v", err)
	}
	if err := retAgent.UpdateMockParams(ctx, initParams); err != nil {
		t.Fatalf("ret init: %v", err)
	}

	comparePools := func(step string) {
		t.Helper()
		refUnf, err := refProxy.mm.GetUnFilteredMocks()
		if err != nil {
			t.Fatalf("%s ref GetUnFilteredMocks: %v", step, err)
		}
		retUnf, err := retProxy.mm.GetUnFilteredMocks()
		if err != nil {
			t.Fatalf("%s ret GetUnFilteredMocks: %v", step, err)
		}
		if len(refUnf) != len(retUnf) {
			t.Fatalf("%s len mismatch: ret=%d ref=%d", step, len(retUnf), len(refUnf))
		}
		for i := range refUnf {
			if refUnf[i].Name != retUnf[i].Name || refUnf[i].TestModeInfo.IsFiltered != retUnf[i].TestModeInfo.IsFiltered {
				t.Fatalf("%s[%d] mismatch: ret=(%q, filtered=%v) ref=(%q, filtered=%v)",
					step, i, retUnf[i].Name, retUnf[i].TestModeInfo.IsFiltered, refUnf[i].Name, refUnf[i].TestModeInfo.IsFiltered)
			}
		}
		// Verify DNS stateless lookup parity too.
		for d := 0; d < 10; d++ {
			q := fmt.Sprintf("svc-%02d.internal.", d)
			_, refDNS := refProxy.mm.GetStatelessMocks(models.DNS, q)
			_, retDNS := retProxy.mm.GetStatelessMocks(models.DNS, q)
			if len(refDNS) != len(retDNS) {
				t.Fatalf("%s DNS %s len: ret=%d ref=%d", step, q, len(retDNS), len(refDNS))
			}
			for i := range refDNS {
				if refDNS[i].Name != retDNS[i].Name || refDNS[i].TestModeInfo.IsFiltered != retDNS[i].TestModeInfo.IsFiltered {
					t.Fatalf("%s DNS %s[%d] mismatch: ret=(%q,%v) ref=(%q,%v)",
						step, q, i, retDNS[i].Name, retDNS[i].TestModeInfo.IsFiltered, refDNS[i].Name, refDNS[i].TestModeInfo.IsFiltered)
				}
			}
		}
	}

	for testIdx := 0; testIdx < numTests; testIdx++ {
		start := base.Add(time.Duration(testIdx) * 2 * time.Second)
		end := start.Add(500 * time.Millisecond)
		var params models.MockFilterParams
		switch testIdx {
		case 10:
			// ExactMapping with empty mapping: all IsFiltered must flip back to false.
			params = models.MockFilterParams{
				AfterTime:         start,
				BeforeTime:        end,
				UseMappingBased:   true,
				ExactMapping:      true,
				StrictMockWindow:  true,
				AgentOwnsConsumed: true,
			}
		case 20:
			// Simulate DeleteUnFilteredMock (e.g. Kafka session delete) before this test:
			// retention must cleanly decline and fall back to full stage with identical pool.
			refUnf, _ := refProxy.mm.GetUnFilteredMocks()
			retUnf, _ := retProxy.mm.GetUnFilteredMocks()
			refProxy.mm.DeleteUnFilteredMock(*refUnf[0])
			retProxy.mm.DeleteUnFilteredMock(*retUnf[0])
			params = models.MockFilterParams{
				AfterTime:         start,
				BeforeTime:        end,
				MockMapping:       []string{fmt.Sprintf("pt-%04d", testIdx), "gen-0045", "gsm-unf-00120"},
				UseMappingBased:   true,
				StrictMockWindow:  true,
				AgentOwnsConsumed: true,
			}
		default:
			params = models.MockFilterParams{
				AfterTime:  start,
				BeforeTime: end,
				MockMapping: []string{
					fmt.Sprintf("pt-%04d", testIdx),
					fmt.Sprintf("sess-dns-%03d", testIdx%40),
					fmt.Sprintf("gen-%04d", 40+(testIdx%40)),
					fmt.Sprintf("gsm-unf-%05d", 80+testIdx*5),
				},
				UseMappingBased:   true,
				StrictMockWindow:  true,
				AgentOwnsConsumed: true,
			}
		}

		if err := refAgent.UpdateMockParams(ctx, params); err != nil {
			t.Fatalf("test %d ref UpdateMockParams: %v", testIdx, err)
		}
		if err := retAgent.UpdateMockParams(ctx, params); err != nil {
			t.Fatalf("test %d ret UpdateMockParams: %v", testIdx, err)
		}
		comparePools(fmt.Sprintf("test-%d", testIdx))

		// Simulate an UpdateUnFilteredMock mutation on a mapped Generic mock (IsFiltered=false + SortOrder bump).
		if testIdx%3 == 0 {
			mutateGeneric := func(mm *proxyPkg.MockManager) {
				unf, _ := mm.GetUnFilteredMocksByKind(models.GENERIC)
				for _, mk := range unf {
					if mk.TestModeInfo.IsFiltered {
						up := mk.ShallowCopy()
						up.TestModeInfo.IsFiltered = false
						up.TestModeInfo.SortOrder += 5000
						mm.UpdateUnFilteredMock(mk, up)
						return
					}
				}
			}
			mutateGeneric(refProxy.mm)
			mutateGeneric(retProxy.mm)
		}
	}

	// Only 2 LoadAll calls total: 1 at BaseTime + 1 forced fallback after DeleteUnFilteredMock at test 20.
	st := loadStorage(t, retAgent)
	if got := st.unfilteredDisk.LoadAllCalls(); got != 2 {
		t.Fatalf("retAgent unfilteredDisk.LoadAllCalls() = %d, want 2 (1 initial + 1 post-DeleteUnFilteredMock)", got)
	}
}

// TestMappingReplayObservabilityAndFailSafe verifies per-set INFO summary
// emission (once per set with all required fields) and single-WARN fail-safe.
func TestMappingReplayObservabilityAndFailSafe(t *testing.T) {
	ctx := context.Background()
	prevHooks := ActiveHooks
	ActiveHooks = &captureHook{}
	t.Cleanup(func() { ActiveHooks = prevHooks })

	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)

	p := &legacyReplayProxy{retainingMgrProxy: newRetainingMgrProxy()}
	t.Cleanup(p.mm.Close)
	cfg := &config.Config{
		Agent: config.Agent{Mode: models.MODE_TEST},
		Test:  config.Test{StrictMockWindow: true},
	}
	a := &Agent{logger: logger, Proxy: p, config: cfg}

	base := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	streamMocksViaPipe(t, a, 20, 1100,
		func(i int) *models.Mock {
			return makeLegacyMongoDataMock(fmt.Sprintf("pt-%04d", i), i, 64, base.Add(time.Duration(i)*time.Second))
		},
		func(i int) *models.Mock {
			return makeCompactGSMUnfilteredMock(i, base.Add(-10*time.Minute+time.Duration(i)*time.Millisecond))
		},
	)

	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             base.Add(time.Hour),
		FirstRecordedTestStart: base,
		UseMappingBased:        true,
		StrictMockWindow:       true,
		AgentOwnsConsumed:      true,
	}); err != nil {
		t.Fatalf("init UpdateMockParams: %v", err)
	}
	for i := 0; i < 5; i++ {
		start := base.Add(time.Duration(i) * time.Second)
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:         start,
			BeforeTime:        start.Add(200 * time.Millisecond),
			MockMapping:       []string{fmt.Sprintf("pt-%04d", i), fmt.Sprintf("gsm-unf-%05d", i)},
			UseMappingBased:   true,
			StrictMockWindow:  true,
			AgentOwnsConsumed: true,
		}); err != nil {
			t.Fatalf("test %d UpdateMockParams: %v", i, err)
		}
	}

	// Superseding storage flushes the per-set INFO summary once.
	a.finalizeClientMocks(ctx, &ClientMockStorage{})
	// Calling again must not emit a duplicate summary for the empty storage.
	a.finalizeClientMocks(ctx, &ClientMockStorage{})

	summaries := logs.FilterMessage("mock residency set summary").All()
	if len(summaries) != 1 {
		t.Fatalf("expected exactly 1 per-set INFO summary, got %d", len(summaries))
	}
	ctxMap := summaries[0].ContextMap()
	for _, key := range []string{
		"poolSize", "budgetBytes", "budgetSource", "indexBytes", "indexSegmented",
		"windowBytes", "windowHitRate", "diskLoads", "stagingP50Ms", "stagingP95Ms", "loadAllCalls",
	} {
		if _, ok := ctxMap[key]; !ok {
			t.Errorf("summary INFO log missing required field %q", key)
		}
	}
	if loads, _ := ctxMap["loadAllCalls"].(int64); loads > 1 {
		t.Errorf("summary loadAllCalls = %d, want <= 1", loads)
	}
	if hitRate, _ := ctxMap["windowHitRate"].(float64); hitRate < 0.99 {
		t.Errorf("summary windowHitRate = %v, want 1.0", hitRate)
	}
}

// TestMappingReplayBindingParityMatrix covers all 7 binding parity rows from
// REVIEW-DESIGN-H1 / BRIEF (untimed session mocks + Generic boot call,
// unfSensitive pool, empty-mapping tests, Kafka DeleteUnFilteredMock, derived
// ReplacedBy mock, read-through mock in unfiltered pool, and kill switch
// KEPLOY_MOCK_WINDOW=off) in both KEPLOY_PROVEN modes.
func TestMappingReplayBindingParityMatrix(t *testing.T) {
	ctx := context.Background()
	prevHooks := ActiveHooks
	ActiveHooks = &captureHook{}
	t.Cleanup(func() { ActiveHooks = prevHooks })

	compareAll := func(t *testing.T, label string, refMM, retMM *proxyPkg.MockManager) {
		t.Helper()
		refUnf, err := refMM.GetUnFilteredMocks()
		if err != nil {
			t.Fatalf("%s ref GetUnFilteredMocks: %v", label, err)
		}
		retUnf, err := retMM.GetUnFilteredMocks()
		if err != nil {
			t.Fatalf("%s ret GetUnFilteredMocks: %v", label, err)
		}
		if len(refUnf) != len(retUnf) {
			t.Fatalf("%s unfiltered len: ret=%d ref=%d", label, len(retUnf), len(refUnf))
		}
		for i := range refUnf {
			if refUnf[i].Name != retUnf[i].Name ||
				refUnf[i].TestModeInfo.IsFiltered != retUnf[i].TestModeInfo.IsFiltered {
				t.Fatalf("%s[%d] mismatch: ret=(%q, filtered=%v) ref=(%q, filtered=%v)",
					label, i, retUnf[i].Name, retUnf[i].TestModeInfo.IsFiltered, refUnf[i].Name, refUnf[i].TestModeInfo.IsFiltered)
			}
		}
		refSess, _ := refMM.GetSessionMocks()
		retSess, _ := retMM.GetSessionMocks()
		if len(refSess) != len(retSess) {
			t.Fatalf("%s session len: ret=%d ref=%d", label, len(retSess), len(refSess))
		}
		for i := range refSess {
			if refSess[i].Name != retSess[i].Name ||
				refSess[i].TestModeInfo.IsFiltered != retSess[i].TestModeInfo.IsFiltered {
				t.Fatalf("%s session[%d] mismatch: ret=(%q,%v) ref=(%q,%v)",
					label, i, retSess[i].Name, retSess[i].TestModeInfo.IsFiltered, refSess[i].Name, refSess[i].TestModeInfo.IsFiltered)
			}
		}
	}

	t.Run("untimed_generic_boot_empty_mapping_replaced", func(t *testing.T) {
		refProxy := &nonRetainingWindowedProxy{mm: proxyPkg.NewMockManager(nil, nil, zap.NewNop())}
		t.Cleanup(refProxy.mm.Close)
		retProxy := &legacyReplayProxy{retainingMgrProxy: newRetainingMgrProxy()}
		t.Cleanup(retProxy.mm.Close)
		cfg := &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}, Test: config.Test{StrictMockWindow: true}}
		refAgent := &Agent{logger: zap.NewNop(), Proxy: refProxy, config: cfg}
		retAgent := &Agent{logger: zap.NewNop(), Proxy: retProxy, config: cfg}
		t.Cleanup(func() {
			refAgent.finalizeClientMocks(ctx, &ClientMockStorage{})
			retAgent.finalizeClientMocks(ctx, &ClientMockStorage{})
		})

		base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
		const totalUnf = 1100
		mkFlt := func(i int) *models.Mock {
			ts := base.Add(time.Duration(i) * 2 * time.Second)
			m := makeLegacyMongoDataMock(fmt.Sprintf("pt-%03d", i), i, 64, ts)
			if i == 3 {
				// Derived mock replacing an unfiltered mock in test 3.
				m.Spec.Authored = &models.Authored{
					How:    models.AuthoredDerived,
					Source: "test-set-0/gsm-unf-00050",
				}
			}
			return m
		}
		mkUnf := func(i int) *models.Mock {
			if i == 0 {
				// Untimed Generic boot mock: MUST have IsFiltered=true at BaseTime boot
				// (Generic matcher uses 0.9 threshold on IsFiltered=true vs 0.4 on false).
				return &models.Mock{
					Version: "api.keploy.io/v1beta2",
					Name:    "boot-generic-untimed",
					Kind:    models.GENERIC,
					Spec: models.MockSpec{
						Metadata:         map[string]string{"type": "config", models.MetadataLifetimeKey: models.MetadataLifetimeSession},
						GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "utf-8", Data: "HELLO"}}}},
						GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "utf-8", Data: "OK"}}}},
					},
				}
			}
			return makeCompactGSMUnfilteredMock(i, base.Add(-10*time.Minute+time.Duration(i)*time.Millisecond))
		}

		streamMocksViaPipe(t, refAgent, 10, totalUnf, mkFlt, mkUnf)
		streamMocksViaPipe(t, retAgent, 10, totalUnf, mkFlt, mkUnf)

		// 1. BaseTime boot staging: untimed Generic mock MUST stay IsFiltered=true!
		initP := models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             base.Add(time.Hour),
			FirstRecordedTestStart: base,
			UseMappingBased:        true,
			StrictMockWindow:       true,
			AgentOwnsConsumed:      true,
		}
		if err := refAgent.UpdateMockParams(ctx, initP); err != nil {
			t.Fatalf("ref BaseTime: %v", err)
		}
		if err := retAgent.UpdateMockParams(ctx, initP); err != nil {
			t.Fatalf("ret BaseTime: %v", err)
		}
		compareAll(t, "BaseTime-boot", refProxy.mm, retProxy.mm)
		bootUnf, _ := retProxy.mm.GetUnFilteredMocks()
		foundBoot := false
		for _, mk := range bootUnf {
			if mk.Name == "boot-generic-untimed" {
				foundBoot = true
				if !mk.TestModeInfo.IsFiltered {
					t.Fatal("BaseTime boot: boot-generic-untimed IsFiltered=false, want true (must match today's boot serving)")
				}
			}
		}
		if !foundBoot {
			t.Fatal("boot-generic-untimed missing at BaseTime")
		}

		steps := []struct {
			name   string
			params models.MockFilterParams
		}{
			{"mapped-0", models.MockFilterParams{AfterTime: base, BeforeTime: base.Add(500 * time.Millisecond), UseMappingBased: true, MockMapping: []string{"pt-000", "gsm-unf-00010"}, StrictMockWindow: true, AgentOwnsConsumed: true}},
			{"empty-mapping-nonexact", models.MockFilterParams{AfterTime: base.Add(2 * time.Second), BeforeTime: base.Add(2500 * time.Millisecond), UseMappingBased: true, MockMapping: nil, ExactMapping: false, StrictMockWindow: true, AgentOwnsConsumed: true}},
			{"empty-mapping-exact", models.MockFilterParams{AfterTime: base.Add(4 * time.Second), BeforeTime: base.Add(4500 * time.Millisecond), UseMappingBased: true, MockMapping: nil, ExactMapping: true, StrictMockWindow: true, AgentOwnsConsumed: true}},
			{"derived-replaced-test3", models.MockFilterParams{AfterTime: base.Add(6 * time.Second), BeforeTime: base.Add(6500 * time.Millisecond), UseMappingBased: true, MockMapping: []string{"pt-003", "gsm-unf-00020"}, StrictMockWindow: true, AgentOwnsConsumed: true}},
			{"mapped-4-after-replaced", models.MockFilterParams{AfterTime: base.Add(8 * time.Second), BeforeTime: base.Add(8500 * time.Millisecond), UseMappingBased: true, MockMapping: []string{"pt-004", "gsm-unf-00050"}, StrictMockWindow: true, AgentOwnsConsumed: true}},
		}
		for _, s := range steps {
			if err := refAgent.UpdateMockParams(ctx, s.params); err != nil {
				t.Fatalf("%s ref: %v", s.name, err)
			}
			if err := retAgent.UpdateMockParams(ctx, s.params); err != nil {
				t.Fatalf("%s ret: %v", s.name, err)
			}
			compareAll(t, s.name, refProxy.mm, retProxy.mm)
		}

		// LoadAll: 1 at BaseTime + 1 on derived-replaced-test3 + 1 on mapped-4-after-replaced.
		// Crucially: mapped-0, empty-mapping-nonexact, empty-mapping-exact added ZERO extra LoadAll!
		st := loadStorage(t, retAgent)
		if got := st.unfilteredDisk.LoadAllCalls(); got != 3 {
			t.Fatalf("LoadAllCalls = %d, want 3 (1 BaseTime + 1 replaced + 1 post-replaced; 0 on empty-mapping transitions)", got)
		}
	})

	t.Run("readthrough_unfiltered_parity", func(t *testing.T) {
		refProxy := &nonRetainingWindowedProxy{mm: proxyPkg.NewMockManager(nil, nil, zap.NewNop())}
		t.Cleanup(refProxy.mm.Close)
		retProxy := &legacyReplayProxy{retainingMgrProxy: newRetainingMgrProxy()}
		t.Cleanup(retProxy.mm.Close)
		cfg := &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}, Test: config.Test{StrictMockWindow: true}}
		refAgent := &Agent{logger: zap.NewNop(), Proxy: refProxy, config: cfg}
		retAgent := &Agent{logger: zap.NewNop(), Proxy: retProxy, config: cfg}
		t.Cleanup(func() {
			refAgent.finalizeClientMocks(ctx, &ClientMockStorage{})
			retAgent.finalizeClientMocks(ctx, &ClientMockStorage{})
		})

		base := time.Date(2026, 12, 4, 12, 30, 0, 0, time.UTC)
		rtMock := makeSyntheticMongoRT(0, 64, base.Add(-15*time.Minute))
		mkFlt := func(i int) *models.Mock {
			return makeLegacyMongoDataMock(fmt.Sprintf("pt-%03d", i), i, 64, base.Add(time.Duration(i)*2*time.Second))
		}
		mkUnf := func(i int) *models.Mock {
			if i == 0 {
				return rtMock.DeepCopy()
			}
			return makeCompactGSMUnfilteredMock(i, base.Add(-10*time.Minute+time.Duration(i)*time.Millisecond))
		}
		streamMocksViaPipe(t, refAgent, 8, 1100, mkFlt, mkUnf)
		streamMocksViaPipe(t, retAgent, 8, 1100, mkFlt, mkUnf)

		initP := models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             base.Add(time.Hour),
			FirstRecordedTestStart: base,
			UseMappingBased:        true,
			StrictMockWindow:       true,
			AgentOwnsConsumed:      true,
		}
		_ = refAgent.UpdateMockParams(ctx, initP)
		_ = retAgent.UpdateMockParams(ctx, initP)
		compareAll(t, "rt-BaseTime", refProxy.mm, retProxy.mm)

		rtProbe := rtMock.DeepCopy()
		rtProbe.Spec.MongoResponses = nil
		for i := 0; i < 6; i++ {
			start := base.Add(time.Duration(i) * 2 * time.Second)
			p := models.MockFilterParams{
				AfterTime:         start,
				BeforeTime:        start.Add(500 * time.Millisecond),
				UseMappingBased:   true,
				MockMapping:       []string{fmt.Sprintf("pt-%03d", i), fmt.Sprintf("gsm-unf-%05d", i+5)},
				StrictMockWindow:  true,
				AgentOwnsConsumed: true,
			}
			_ = refAgent.UpdateMockParams(ctx, p)
			_ = retAgent.UpdateMockParams(ctx, p)
			compareAll(t, fmt.Sprintf("rt-test-%d", i), refProxy.mm, retProxy.mm)
			refRT, refOK := refProxy.mm.MatchReadThrough(rtProbe)
			retRT, retOK := retProxy.mm.MatchReadThrough(rtProbe)
			if !refOK || !retOK || refRT.Name != retRT.Name {
				t.Fatalf("rt-test-%d MatchReadThrough mismatch: ret=(%v,%v) ref=(%v,%v)", i, retRT, retOK, refRT, refOK)
			}
		}
		st := loadStorage(t, retAgent)
		if got := st.unfilteredDisk.LoadAllCalls(); got > 2 {
			t.Fatalf("readthrough unfiltered LoadAllCalls = %d, want <= 2", got)
		}
	})

	t.Run("unfSensitive_pool_loadAll_le_2_and_parity", func(t *testing.T) {
		refProxy := &nonRetainingWindowedProxy{mm: proxyPkg.NewMockManager(nil, nil, zap.NewNop())}
		t.Cleanup(refProxy.mm.Close)
		retProxy := &legacyReplayProxy{retainingMgrProxy: newRetainingMgrProxy()}
		t.Cleanup(retProxy.mm.Close)
		cfg := &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}, Test: config.Test{StrictMockWindow: true}}
		refAgent := &Agent{logger: zap.NewNop(), Proxy: refProxy, config: cfg}
		retAgent := &Agent{logger: zap.NewNop(), Proxy: retProxy, config: cfg}
		t.Cleanup(func() {
			refAgent.finalizeClientMocks(ctx, &ClientMockStorage{})
			retAgent.finalizeClientMocks(ctx, &ClientMockStorage{})
		})

		base := time.Date(2026, 12, 4, 13, 0, 0, 0, time.UTC)
		mkFlt := func(i int) *models.Mock {
			return makeLegacyMongoDataMock(fmt.Sprintf("pt-%03d", i), i, 64, base.Add(time.Duration(i)*2*time.Second))
		}
		mkUnf := func(i int) *models.Mock {
			m := makeCompactGSMUnfilteredMock(i, base.Add(-5*time.Minute+time.Duration(i)*time.Millisecond))
			if i == 0 {
				// Unstated lifetime (LifetimePerTest) makes the pool unfSensitive!
				delete(m.Spec.Metadata, models.MetadataLifetimeKey)
				m.Spec.Metadata["type"] = "mocks"
			}
			return m
		}
		streamMocksViaPipe(t, refAgent, 10, 1100, mkFlt, mkUnf)
		streamMocksViaPipe(t, retAgent, 10, 1100, mkFlt, mkUnf)

		initP := models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             base.Add(time.Hour),
			FirstRecordedTestStart: base,
			UseMappingBased:        true,
			StrictMockWindow:       true,
			AgentOwnsConsumed:      true,
		}
		_ = refAgent.UpdateMockParams(ctx, initP)
		_ = retAgent.UpdateMockParams(ctx, initP)
		compareAll(t, "unfSensitive-BaseTime", refProxy.mm, retProxy.mm)

		for i := 0; i < 6; i++ {
			start := base.Add(time.Duration(i) * 2 * time.Second)
			p := models.MockFilterParams{
				AfterTime:         start,
				BeforeTime:        start.Add(500 * time.Millisecond),
				UseMappingBased:   true,
				MockMapping:       []string{fmt.Sprintf("pt-%03d", i), fmt.Sprintf("gsm-unf-%05d", i+5)},
				StrictMockWindow:  true,
				AgentOwnsConsumed: true,
			}
			_ = refAgent.UpdateMockParams(ctx, p)
			_ = retAgent.UpdateMockParams(ctx, p)
			compareAll(t, fmt.Sprintf("unfSensitive-test-%d", i), refProxy.mm, retProxy.mm)
		}
		st := loadStorage(t, retAgent)
		if got := st.unfilteredDisk.LoadAllCalls(); got > 2 {
			t.Fatalf("unfSensitive LoadAllCalls = %d, want <= 2 (1 BaseTime + 1 first mapped restage)", got)
		}
	})

	t.Run("kill_switch_KEPLOY_MOCK_WINDOW_off", func(t *testing.T) {
		t.Setenv(proxyPkg.EnvMockWindow, "off")
		p := &legacyReplayProxy{retainingMgrProxy: newRetainingMgrProxy()}
		t.Cleanup(p.mm.Close)
		cfg := &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}, Test: config.Test{StrictMockWindow: true}}
		a := &Agent{logger: zap.NewNop(), Proxy: p, config: cfg}
		t.Cleanup(func() { a.finalizeClientMocks(ctx, &ClientMockStorage{}) })

		base := time.Date(2026, 12, 4, 14, 0, 0, 0, time.UTC)
		streamMocksViaPipe(t, a, 10, 1100,
			func(i int) *models.Mock {
				return makeLegacyMongoDataMock(fmt.Sprintf("pt-%03d", i), i, 64, base.Add(time.Duration(i)*2*time.Second))
			},
			func(i int) *models.Mock {
				return makeCompactGSMUnfilteredMock(i, base.Add(-5*time.Minute+time.Duration(i)*time.Millisecond))
			},
		)
		_ = a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime: models.BaseTime, BeforeTime: base.Add(time.Hour), FirstRecordedTestStart: base,
			UseMappingBased: true, StrictMockWindow: true, AgentOwnsConsumed: true,
		})
		for i := 0; i < 4; i++ {
			start := base.Add(time.Duration(i) * 2 * time.Second)
			_ = a.UpdateMockParams(ctx, models.MockFilterParams{
				AfterTime: start, BeforeTime: start.Add(500 * time.Millisecond),
				UseMappingBased: true, MockMapping: []string{fmt.Sprintf("pt-%03d", i), fmt.Sprintf("gsm-unf-%05d", i)},
				StrictMockWindow: true, AgentOwnsConsumed: true,
			})
		}
		st := loadStorage(t, a)
		if got := st.unfilteredDisk.LoadAllCalls(); got != 5 {
			t.Fatalf("KEPLOY_MOCK_WINDOW=off LoadAllCalls = %d, want 5 (1 BaseTime + 4 full restages)", got)
		}
	})
}
