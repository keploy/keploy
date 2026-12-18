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

func makeCompactScaleUnfilteredMock(idx int, ts time.Time) *models.Mock {
	// ~671 bytes gob-encoded each -> 76,820 mocks ≈ 51.5 MB on disk.
	// Kind mix ~62% MySQL, ~30% Generic, ~8% HTTP.
	pad := strings.Repeat("a", 435)
	switch idx % 100 {
	case 0, 1, 2, 3, 4, 5, 6, 7: // 8% HTTP
		return &models.Mock{
			Version: "api.keploy.io/v1beta2",
			Name:    fmt.Sprintf("scale-unf-%05d", idx),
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
			Name:    fmt.Sprintf("scale-unf-%05d", idx),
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
			Name:    fmt.Sprintf("scale-unf-%05d", idx),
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

// TestMappingReplayUnfilteredScale76k exercises a 76,820-mock (~51.4 MB,
// ~671 B/mock) high-volume unfiltered pool under GOMAXPROCS=1 and
// GOMEMLIMIT=688MiB, timing both timestamp mode (pass 1) and mapping mode
// (pass 2) UpdateMockParams and sampling in-call peak heap.
func TestMappingReplayUnfilteredScale76k(t *testing.T) {
	if os.Getenv("KEPLOY_F1_SCALE") == "" {
		t.Skip("set KEPLOY_F1_SCALE=1 to run the 76,820-mock high-volume scale check")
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
				return makeCompactScaleUnfilteredMock(i, ts)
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
					fmt.Sprintf("scale-unf-%05d", testIdx*100),
					fmt.Sprintf("scale-unf-%05d", testIdx*100+1),
					fmt.Sprintf("scale-unf-%05d", testIdx*100+2),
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
			return makeCompactScaleUnfilteredMock(i, ts)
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
				MockMapping:       []string{fmt.Sprintf("pt-%04d", testIdx), "gen-0045", "scale-unf-00120"},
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
					fmt.Sprintf("scale-unf-%05d", 80+testIdx*5),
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

	// Only 1 LoadAll call total: 1 at BaseTime, reused from the immutable
	// decoded snapshot on the post-DeleteUnFilteredMock fallback.
	st := loadStorage(t, retAgent)
	if got := st.unfilteredDisk.LoadAllCalls(); got != 1 {
		t.Fatalf("retAgent unfilteredDisk.LoadAllCalls() = %d, want 1 (1 initial, reused on post-DeleteUnFilteredMock fallback)", got)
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
			return makeCompactScaleUnfilteredMock(i, base.Add(-10*time.Minute+time.Duration(i)*time.Millisecond))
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
			MockMapping:       []string{fmt.Sprintf("pt-%04d", i), fmt.Sprintf("scale-unf-%05d", i)},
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

	// Verify above-budget residency notice is logged at INFO (never WARN) with
	// "behaviour unchanged" when estimated decoded bytes exceed budget B.
	t.Run("above_budget_logs_info_not_warn", func(t *testing.T) {
		t.Setenv(proxyPkg.EnvMockResidentBudget, "1MiB")
		c2, l2 := observer.New(zap.InfoLevel)
		p2 := &legacyReplayProxy{retainingMgrProxy: newRetainingMgrProxy()}
		t.Cleanup(p2.mm.Close)
		a2 := &Agent{logger: zap.New(c2), Proxy: p2, config: cfg}
		t.Cleanup(func() { a2.finalizeClientMocks(ctx, &ClientMockStorage{}) })
		streamMocksViaPipe(t, a2, 4, 1100,
			func(i int) *models.Mock {
				return makeLegacyMongoDataMock(fmt.Sprintf("pt-%04d", i), i, 64, base.Add(time.Duration(i)*time.Second))
			},
			func(i int) *models.Mock {
				return makeCompactScaleUnfilteredMock(i, base.Add(-10*time.Minute+time.Duration(i)*time.Millisecond))
			},
		)
		if err := a2.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime: models.BaseTime, BeforeTime: base.Add(time.Hour), FirstRecordedTestStart: base,
			UseMappingBased: true, StrictMockWindow: true, AgentOwnsConsumed: true,
		}); err != nil {
			t.Fatalf("above-budget BaseTime: %v", err)
		}
		if warns := l2.FilterLevelExact(zap.WarnLevel).FilterMessage("mock residency decoded pool exceeds budget; retaining single LoadAll (behaviour unchanged)").All(); len(warns) != 0 {
			t.Fatalf("above-budget residency log must be INFO, not WARN; got %d WARNs", len(warns))
		}
		infos := l2.FilterLevelExact(zap.InfoLevel).FilterMessage("mock residency decoded pool exceeds budget; retaining single LoadAll (behaviour unchanged)").All()
		if len(infos) != 1 {
			t.Fatalf("expected 1 above-budget INFO line, got %d", len(infos))
		}
	})
}

func compareAll(t *testing.T, label string, refMM, retMM *proxyPkg.MockManager) {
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
	refStart, _ := refMM.GetStartupMocks()
	retStart, _ := retMM.GetStartupMocks()
	if len(refStart) != len(retStart) {
		t.Fatalf("%s startup len: ret=%d ref=%d", label, len(retStart), len(refStart))
	}
	for i := range refStart {
		if refStart[i].Name != retStart[i].Name ||
			refStart[i].TestModeInfo.IsFiltered != retStart[i].TestModeInfo.IsFiltered {
			t.Fatalf("%s startup[%d] mismatch: ret=(%q,%v) ref=(%q,%v)",
				label, i, retStart[i].Name, retStart[i].TestModeInfo.IsFiltered, refStart[i].Name, refStart[i].TestModeInfo.IsFiltered)
		}
	}
	refScoped, _ := refMM.GetSessionScopedMocks()
	retScoped, _ := retMM.GetSessionScopedMocks()
	if len(refScoped) != len(retScoped) {
		t.Fatalf("%s session-scoped len: ret=%d ref=%d", label, len(retScoped), len(refScoped))
	}
	for i := range refScoped {
		if refScoped[i].Name != retScoped[i].Name ||
			refScoped[i].TestModeInfo.IsFiltered != retScoped[i].TestModeInfo.IsFiltered {
			t.Fatalf("%s session-scoped[%d] mismatch: ret=(%q,%v) ref=(%q,%v)",
				label, i, retScoped[i].Name, retScoped[i].TestModeInfo.IsFiltered, refScoped[i].Name, refScoped[i].TestModeInfo.IsFiltered)
		}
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
					Source: "test-set-0/scale-unf-00050",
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
			if i == 1 {
				// Timed duplicate sharing the same name as the untimed boot mock:
				// must flip IsFiltered=true when explicitly mapped, and flip back
				// to IsFiltered=false on unmapped/empty-mapping fallback while the
				// untimed sibling stays IsFiltered=true.
				return &models.Mock{
					Version: "api.keploy.io/v1beta2",
					Name:    "boot-generic-untimed",
					Kind:    models.GENERIC,
					Spec: models.MockSpec{
						Metadata:         map[string]string{"type": "config", models.MetadataLifetimeKey: models.MetadataLifetimeSession},
						ReqTimestampMock: base.Add(-9 * time.Minute),
						ResTimestampMock: base.Add(-9*time.Minute + time.Millisecond),
						GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "utf-8", Data: "HELLO-TIMED"}}}},
						GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "utf-8", Data: "OK-TIMED"}}}},
					},
				}
			}
			return makeCompactScaleUnfilteredMock(i, base.Add(-10*time.Minute+time.Duration(i)*time.Millisecond))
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
			if mk.Name == "boot-generic-untimed" && mk.Spec.ReqTimestampMock.IsZero() {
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
			{"mapped-0", models.MockFilterParams{AfterTime: base, BeforeTime: base.Add(500 * time.Millisecond), UseMappingBased: true, MockMapping: []string{"pt-000", "scale-unf-00010", "boot-generic-untimed"}, StrictMockWindow: true, AgentOwnsConsumed: true}},
			{"empty-mapping-nonexact", models.MockFilterParams{AfterTime: base.Add(2 * time.Second), BeforeTime: base.Add(2500 * time.Millisecond), UseMappingBased: true, MockMapping: nil, ExactMapping: false, StrictMockWindow: true, AgentOwnsConsumed: true}},
			{"mapped-after-untimed", models.MockFilterParams{AfterTime: base.Add(3 * time.Second), BeforeTime: base.Add(3500 * time.Millisecond), UseMappingBased: true, MockMapping: []string{"pt-001", "boot-generic-untimed"}, StrictMockWindow: true, AgentOwnsConsumed: true}},
			{"empty-mapping-exact", models.MockFilterParams{AfterTime: base.Add(4 * time.Second), BeforeTime: base.Add(4500 * time.Millisecond), UseMappingBased: true, MockMapping: nil, ExactMapping: true, StrictMockWindow: true, AgentOwnsConsumed: true}},
			{"derived-replaced-test3", models.MockFilterParams{AfterTime: base.Add(6 * time.Second), BeforeTime: base.Add(6500 * time.Millisecond), UseMappingBased: true, MockMapping: []string{"pt-003", "scale-unf-00020"}, StrictMockWindow: true, AgentOwnsConsumed: true}},
			{"mapped-4-after-replaced", models.MockFilterParams{AfterTime: base.Add(8 * time.Second), BeforeTime: base.Add(8500 * time.Millisecond), UseMappingBased: true, MockMapping: []string{"pt-004", "scale-unf-00050"}, StrictMockWindow: true, AgentOwnsConsumed: true}},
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

		// LoadAll: 1 at BaseTime + 1 on derived-replaced-test3 (len(replaced)>0
		// bypasses snapshot reuse); mapped-4-after-replaced reuses the cached
		// immutable snapshot and empty-mapping transitions add ZERO extra LoadAll!
		st := loadStorage(t, retAgent)
		if got := st.unfilteredDisk.LoadAllCalls(); got != 2 {
			t.Fatalf("LoadAllCalls = %d, want 2 (1 BaseTime + 1 replaced; post-replaced reuses snapshot, 0 on empty-mapping transitions)", got)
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
			return makeCompactScaleUnfilteredMock(i, base.Add(-10*time.Minute+time.Duration(i)*time.Millisecond))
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
				MockMapping:       []string{fmt.Sprintf("pt-%03d", i), fmt.Sprintf("scale-unf-%05d", i+5)},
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
			m := makeCompactScaleUnfilteredMock(i, base.Add(-5*time.Minute+time.Duration(i)*time.Millisecond))
			switch i {
			case 0:
				// Unstated lifetime (LifetimePerTest) makes the pool unfSensitive!
				delete(m.Spec.Metadata, models.MetadataLifetimeKey)
				m.Spec.Metadata["type"] = "mocks"
			case 1:
				// Half-timed mock (!Req.IsZero() && Res.IsZero()): must match
				// full-stage reference order and IsFiltered across modes.
				m.Spec.ResTimestampMock = time.Time{}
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
				MockMapping:       []string{fmt.Sprintf("pt-%03d", i), fmt.Sprintf("scale-unf-%05d", i+5)},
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
				return makeCompactScaleUnfilteredMock(i, base.Add(-5*time.Minute+time.Duration(i)*time.Millisecond))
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
				UseMappingBased: true, MockMapping: []string{fmt.Sprintf("pt-%03d", i), fmt.Sprintf("scale-unf-%05d", i)},
				StrictMockWindow: true, AgentOwnsConsumed: true,
			})
		}
		// Following a mapped test with an empty-mapping test while KEPLOY_MOCK_WINDOW=off
		// must also fall back to full restage (never cross-mode retain).
		_ = a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime: base.Add(10 * time.Second), BeforeTime: base.Add(10500 * time.Millisecond),
			UseMappingBased: true, MockMapping: nil, ExactMapping: false,
			StrictMockWindow: true, AgentOwnsConsumed: true,
		})
		st := loadStorage(t, a)
		if got := st.unfilteredDisk.LoadAllCalls(); got != 6 {
			t.Fatalf("KEPLOY_MOCK_WINDOW=off LoadAllCalls = %d, want 6 (1 BaseTime + 4 mapped + 1 post-mapped empty-mapping restage)", got)
		}
	})

	t.Run("session_readthrough_and_unnamed_untimed_parity", func(t *testing.T) {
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

		base := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)
		// Session-lifetime HTTP GET read-through mock (non-WindowBound, LifetimeSession):
		// only m.IsReadThrough() marks the pool window-sensitive so BaseTime -> mapped
		// -> empty-mapping transitions match FilterConfigMocksTierAware vs Mapping.
		httpRT := &models.Mock{
			Version: "api.keploy.io/v1beta2",
			Name:    "http-rt-session",
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type": "HTTP_CLIENT",
				},
				ReqTimestampMock: base.Add(-9 * time.Minute),
				ResTimestampMock: base.Add(-9*time.Minute + time.Millisecond),
				HTTPReq: &models.HTTPReq{
					Method: models.Method("GET"),
					URL:    "http://config.internal/v1/flags",
					Header: map[string]string{"Host": "config.internal"},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       `{"enabled":true}`,
				},
			},
		}
		if !models.MarkReadThrough(httpRT) {
			t.Fatal("MarkReadThrough failed on synthetic session HTTP GET mock")
		}

		mkFlt := func(i int) *models.Mock {
			return makeLegacyMongoDataMock(fmt.Sprintf("pt-%03d", i), i, 64, base.Add(time.Duration(i)*2*time.Second))
		}
		mkUnfSessionRT := func(i int) *models.Mock {
			if i == 0 {
				return httpRT.DeepCopy()
			}
			return makeCompactScaleUnfilteredMock(i, base.Add(-10*time.Minute+time.Duration(i)*time.Millisecond))
		}
		streamMocksViaPipe(t, refAgent, 6, 1100, mkFlt, mkUnfSessionRT)
		streamMocksViaPipe(t, retAgent, 6, 1100, mkFlt, mkUnfSessionRT)

		steps := []struct {
			name   string
			params models.MockFilterParams
		}{
			{"BaseTime", models.MockFilterParams{AfterTime: models.BaseTime, BeforeTime: base.Add(time.Hour), FirstRecordedTestStart: base, UseMappingBased: true, StrictMockWindow: true, AgentOwnsConsumed: true}},
			{"mapped-0", models.MockFilterParams{AfterTime: base, BeforeTime: base.Add(500 * time.Millisecond), UseMappingBased: true, MockMapping: []string{"pt-000", "scale-unf-00010"}, StrictMockWindow: true, AgentOwnsConsumed: true}},
			{"mapped-1", models.MockFilterParams{AfterTime: base.Add(2 * time.Second), BeforeTime: base.Add(2500 * time.Millisecond), UseMappingBased: true, MockMapping: []string{"pt-001", "http-rt-session"}, StrictMockWindow: true, AgentOwnsConsumed: true}},
			{"empty-mapping", models.MockFilterParams{AfterTime: base.Add(4 * time.Second), BeforeTime: base.Add(4500 * time.Millisecond), UseMappingBased: true, MockMapping: nil, ExactMapping: false, StrictMockWindow: true, AgentOwnsConsumed: true}},
			{"mapped-2", models.MockFilterParams{AfterTime: base.Add(6 * time.Second), BeforeTime: base.Add(6500 * time.Millisecond), UseMappingBased: true, MockMapping: []string{"pt-002", "scale-unf-00020"}, StrictMockWindow: true, AgentOwnsConsumed: true}},
		}
		for _, s := range steps {
			if err := refAgent.UpdateMockParams(ctx, s.params); err != nil {
				t.Fatalf("session-rt %s ref: %v", s.name, err)
			}
			if err := retAgent.UpdateMockParams(ctx, s.params); err != nil {
				t.Fatalf("session-rt %s ret: %v", s.name, err)
			}
			compareAll(t, "session-rt-"+s.name, refProxy.mm, retProxy.mm)
		}

		// Unnamed untimed session mock in a !unfSensitive pool: BaseTime -> mapped-0
		// -> mapped-1 (retains mapped state!) -> empty-mapping (must flip unnamed back
		// to IsFiltered=true!) -> mapped-2.
		refProxy2 := &nonRetainingWindowedProxy{mm: proxyPkg.NewMockManager(nil, nil, zap.NewNop())}
		t.Cleanup(refProxy2.mm.Close)
		retProxy2 := &legacyReplayProxy{retainingMgrProxy: newRetainingMgrProxy()}
		t.Cleanup(retProxy2.mm.Close)
		refAgent2 := &Agent{logger: zap.NewNop(), Proxy: refProxy2, config: cfg}
		retAgent2 := &Agent{logger: zap.NewNop(), Proxy: retProxy2, config: cfg}
		t.Cleanup(func() {
			refAgent2.finalizeClientMocks(ctx, &ClientMockStorage{})
			retAgent2.finalizeClientMocks(ctx, &ClientMockStorage{})
		})
		mkUnfUnnamed := func(i int) *models.Mock {
			if i == 0 {
				return &models.Mock{
					Version: "api.keploy.io/v1beta2",
					Name:    "",
					Kind:    models.GENERIC,
					Spec: models.MockSpec{
						Metadata:         map[string]string{"type": "config", models.MetadataLifetimeKey: models.MetadataLifetimeSession},
						GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "utf-8", Data: "UNNAMED-REQ"}}}},
						GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "utf-8", Data: "UNNAMED-RESP"}}}},
					},
				}
			}
			return makeCompactScaleUnfilteredMock(i, base.Add(-10*time.Minute+time.Duration(i)*time.Millisecond))
		}
		streamMocksViaPipe(t, refAgent2, 6, 1100, mkFlt, mkUnfUnnamed)
		streamMocksViaPipe(t, retAgent2, 6, 1100, mkFlt, mkUnfUnnamed)

		for _, s := range steps {
			if err := refAgent2.UpdateMockParams(ctx, s.params); err != nil {
				t.Fatalf("unnamed-untimed %s ref: %v", s.name, err)
			}
			if err := retAgent2.UpdateMockParams(ctx, s.params); err != nil {
				t.Fatalf("unnamed-untimed %s ret: %v", s.name, err)
			}
			compareAll(t, "unnamed-untimed-"+s.name, refProxy2.mm, retProxy2.mm)
		}
	})
}

// TestPass1HalfTimedAndReadThroughUnfilteredRetain verifies that a half-timed
// session mock (ReqTimestampMock set, ResTimestampMock zero) or a session
// read-through mock in the unfiltered pool does NOT disable pass-1 (timestamp
// mode) unfiltered retention (LoadAll <= 1 over 30 tests) with
// KEPLOY_MOCK_WINDOW unset or set to "off", while still preserving exact
// mapped <-> timestamp parity via unfilteredModeSensitive.
func TestPass1HalfTimedAndReadThroughUnfilteredRetain(t *testing.T) {
	ctx := context.Background()
	prevHooks := ActiveHooks
	ActiveHooks = &captureHook{}
	t.Cleanup(func() { ActiveHooks = prevHooks })

	const (
		numTests   = 30
		perTestCnt = 120
		unfCnt     = 1100
	)
	base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)

	runPass1 := func(t *testing.T, mode string) int64 {
		t.Helper()
		refProxy := &nonRetainingWindowedProxy{mm: proxyPkg.NewMockManager(nil, nil, zap.NewNop())}
		t.Cleanup(refProxy.mm.Close)
		p := &legacyReplayProxy{retainingMgrProxy: newRetainingMgrProxy()}
		t.Cleanup(p.mm.Close)
		cfg := &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}, Test: config.Test{StrictMockWindow: true}}
		refAgent := &Agent{logger: zap.NewNop(), Proxy: refProxy, config: cfg}
		a := &Agent{logger: zap.NewNop(), Proxy: p, config: cfg}
		t.Cleanup(func() {
			refAgent.finalizeClientMocks(ctx, &ClientMockStorage{})
			a.finalizeClientMocks(ctx, &ClientMockStorage{})
		})

		var rtMock *models.Mock
		if mode == "readthrough" {
			rtMock = &models.Mock{
				Version: "api.keploy.io/v1beta2",
				Name:    "http-rt-pass1",
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "HTTP_CLIENT"},
					ReqTimestampMock: base.Add(-9 * time.Minute),
					ResTimestampMock: base.Add(-9*time.Minute + time.Millisecond),
					HTTPReq: &models.HTTPReq{
						Method: models.Method("GET"),
						URL:    "http://config.internal/v1/pass1",
						Header: map[string]string{"Host": "config.internal"},
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Content-Type": "application/json"},
						Body:       `{"ok":true}`,
					},
				},
			}
			if !models.MarkReadThrough(rtMock) {
				t.Fatal("MarkReadThrough failed on pass-1 synthetic HTTP GET mock")
			}
		}

		mkFlt := func(i int) *models.Mock {
			testIdx := i % numTests
			slot := i / numTests
			ts := base.Add(time.Duration(testIdx)*2*time.Second + time.Duration(slot)*15*time.Millisecond)
			return makeLegacyMongoDataMock(fmt.Sprintf("pt-mongo-%04d", i), i, 256, ts)
		}
		mkUnf := func(i int) *models.Mock {
			ts := base.Add(-20*time.Minute + time.Duration(i)*50*time.Millisecond)
			if mode == "readthrough" && i == unfCnt-1 {
				return rtMock.DeepCopy()
			}
			m := makeLegacySessionHTTPMock(i, 256, ts)
			if mode == "halftimed" && i == unfCnt-1 {
				m.Spec.ResTimestampMock = time.Time{}
			}
			return m
		}
		streamMocksViaPipe(t, refAgent, perTestCnt, unfCnt, mkFlt, mkUnf)
		streamMocksViaPipe(t, a, perTestCnt, unfCnt, mkFlt, mkUnf)

		st := loadStorage(t, a)
		if st.unfilteredDisk == nil {
			t.Fatal("expected unfilteredDisk")
		}
		if st.unfilteredWindowSensitive {
			t.Fatalf("mode=%s: unfilteredWindowSensitive=true, want false (pass-1 timestamp routing is window-invariant)", mode)
		}
		if mode != "plain" && !st.unfilteredModeSensitive {
			t.Fatalf("mode=%s: unfilteredModeSensitive=false, want true", mode)
		}
		initP := models.MockFilterParams{
			AfterTime: models.BaseTime, BeforeTime: base.Add(2 * time.Hour), FirstRecordedTestStart: base,
			UseMappingBased: false, StrictMockWindow: true, AgentOwnsConsumed: true,
		}
		if err := refAgent.UpdateMockParams(ctx, initP); err != nil {
			t.Fatalf("ref initial UpdateMockParams: %v", err)
		}
		if err := a.UpdateMockParams(ctx, initP); err != nil {
			t.Fatalf("initial UpdateMockParams: %v", err)
		}
		compareAll(t, mode+"-BaseTime", refProxy.mm, p.mm)
		for testIdx := 0; testIdx < numTests; testIdx++ {
			start := base.Add(time.Duration(testIdx) * 2 * time.Second)
			tp := models.MockFilterParams{
				AfterTime: start, BeforeTime: start.Add(500 * time.Millisecond),
				UseMappingBased: false, StrictMockWindow: true, AgentOwnsConsumed: true,
			}
			if err := refAgent.UpdateMockParams(ctx, tp); err != nil {
				t.Fatalf("ref test %d UpdateMockParams: %v", testIdx, err)
			}
			if err := a.UpdateMockParams(ctx, tp); err != nil {
				t.Fatalf("test %d UpdateMockParams: %v", testIdx, err)
			}
			if testIdx < 3 || testIdx == numTests-1 {
				compareAll(t, fmt.Sprintf("%s-test-%d", mode, testIdx), refProxy.mm, p.mm)
			}
		}
		return st.unfilteredDisk.LoadAllCalls()
	}

	for _, envVal := range []string{"", "off"} {
		envName := "window_on"
		if envVal == "off" {
			envName = "window_off"
		}
		t.Run(envName, func(t *testing.T) {
			t.Setenv(proxyPkg.EnvMockWindow, envVal)
			for _, mode := range []string{"plain", "halftimed", "readthrough"} {
				t.Run(mode, func(t *testing.T) {
					if got := runPass1(t, mode); got > 1 {
						t.Fatalf("env=%q mode=%s: pass-1 timestamp LoadAll over %d tests = %d, want <= 1", envVal, mode, numTests, got)
					}
				})
			}
		})
	}
}

// TestIngestUnfilteredModeSensitive verifies that every mock ingest path
// (StoreMocks, StoreMocksStream, and batched BeginStoreMocks / StoreMocksBatch /
// CommitStoreMocks) classifies a pool holding a half-timed or session
// read-through unfiltered mock as mode-sensitive (unfilteredModeSensitive=true)
// and NOT window-sensitive (unfilteredWindowSensitive=false).
func TestIngestUnfilteredModeSensitive(t *testing.T) {
	ctx := context.Background()
	prevHooks := ActiveHooks
	ActiveHooks = &captureHook{}
	t.Cleanup(func() { ActiveHooks = prevHooks })

	base := time.Date(2026, 12, 4, 16, 0, 0, 0, time.UTC)
	ts := base.Add(-10 * time.Minute)

	makePool := func(t *testing.T, kind string) []*models.Mock {
		t.Helper()
		out := make([]*models.Mock, 0, 9)
		for i := 0; i < 8; i++ {
			out = append(out, makeLegacySessionHTTPMock(i, 64, ts.Add(time.Duration(i)*time.Second)))
		}
		switch kind {
		case "half":
			m := makeLegacySessionHTTPMock(99, 64, ts)
			m.Name = "sess-half-timed"
			m.Spec.ResTimestampMock = time.Time{}
			out = append(out, m)
		case "rt":
			rt := &models.Mock{
				Version: "api.keploy.io/v1beta2",
				Name:    "http-rt-ingest",
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "HTTP_CLIENT"},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
					HTTPReq: &models.HTTPReq{
						Method: models.Method("GET"),
						URL:    "http://config.internal/v1/ingest",
						Header: map[string]string{"Host": "config.internal"},
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Content-Type": "application/json"},
						Body:       `{"ok":true}`,
					},
				},
			}
			if !models.MarkReadThrough(rt) {
				t.Fatal("MarkReadThrough failed on ingest synthetic HTTP GET mock")
			}
			out = append(out, rt)
		}
		return out
	}

	newAgent := func(t *testing.T) *Agent {
		t.Helper()
		p := &legacyReplayProxy{retainingMgrProxy: newRetainingMgrProxy()}
		t.Cleanup(p.mm.Close)
		cfg := &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}, Test: config.Test{StrictMockWindow: true}}
		a := &Agent{logger: zap.NewNop(), Proxy: p, config: cfg}
		t.Cleanup(func() { a.finalizeClientMocks(ctx, &ClientMockStorage{}) })
		return a
	}

	checkFlags := func(t *testing.T, path, kind string, st *ClientMockStorage) {
		t.Helper()
		if st.unfilteredWindowSensitive {
			t.Fatalf("%s/%s: unfilteredWindowSensitive=true, want false", path, kind)
		}
		if want := kind != "plain"; st.unfilteredModeSensitive != want {
			t.Fatalf("%s/%s: unfilteredModeSensitive=%v, want %v", path, kind, st.unfilteredModeSensitive, want)
		}
	}

	for _, kind := range []string{"plain", "half", "rt"} {
		t.Run("StoreMocks/"+kind, func(t *testing.T) {
			a := newAgent(t)
			if err := a.StoreMocks(ctx, nil, makePool(t, kind)); err != nil {
				t.Fatalf("StoreMocks: %v", err)
			}
			checkFlags(t, "StoreMocks", kind, loadStorage(t, a))
		})
		t.Run("StoreMocksStream/"+kind, func(t *testing.T) {
			a := newAgent(t)
			pool := makePool(t, kind)
			streamMocksViaPipe(t, a, 1, len(pool),
				func(i int) *models.Mock {
					return makeLegacyMongoDataMock(fmt.Sprintf("pt-%03d", i), i, 64, base)
				},
				func(i int) *models.Mock { return pool[i].DeepCopy() },
			)
			checkFlags(t, "StoreMocksStream", kind, loadStorage(t, a))
		})
		t.Run("Staged/"+kind, func(t *testing.T) {
			a := newAgent(t)
			pool := makePool(t, kind)
			id, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{FilteredCount: 0, UnfilteredCount: len(pool)})
			if err != nil {
				t.Fatalf("BeginStoreMocks: %v", err)
			}
			hdr, dec := encodeBatch(t, 0, pool)
			if _, err := a.StoreMocksBatch(ctx, id, 0, hdr, dec); err != nil {
				t.Fatalf("StoreMocksBatch: %v", err)
			}
			if err := a.CommitStoreMocks(ctx, id); err != nil {
				t.Fatalf("CommitStoreMocks: %v", err)
			}
			checkFlags(t, "Staged", kind, loadStorage(t, a))
		})
	}
}

// TestRetainingStagingEndsStartupPhase pins that a retaining mapped staging
// after BaseTime ends the pre-first-test startup phase (emitting the
// startupEndTest summary line immediately and preventing test-phase serves
// from being counted into startup).
func TestRetainingStagingEndsStartupPhase(t *testing.T) {
	ctx := context.Background()
	prevHooks := ActiveHooks
	ActiveHooks = &captureHook{}
	t.Cleanup(func() { ActiveHooks = prevHooks })

	core, logs := observer.New(zap.InfoLevel)
	mm := proxyPkg.NewMockManager(nil, nil, zap.New(core))
	t.Cleanup(mm.Close)
	p := &legacyReplayProxy{retainingMgrProxy: &retainingMgrProxy{mm: mm}}
	cfg := &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}, Test: config.Test{StrictMockWindow: true}}
	a := &Agent{logger: zap.NewNop(), Proxy: p, config: cfg}
	t.Cleanup(func() { a.finalizeClientMocks(ctx, &ClientMockStorage{}) })

	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	streamMocksViaPipe(t, a, 10, 1100,
		func(i int) *models.Mock {
			return makeLegacyMongoDataMock(fmt.Sprintf("pt-%03d", i), i, 64, base.Add(time.Duration(i)*2*time.Second))
		},
		func(i int) *models.Mock {
			return makeCompactScaleUnfilteredMock(i, base.Add(-5*time.Minute+time.Duration(i)*time.Millisecond))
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
		t.Fatalf("BaseTime UpdateMockParams: %v", err)
	}

	unf, err := mm.GetUnFilteredMocks()
	if err != nil || len(unf) < 2 {
		t.Fatalf("GetUnFilteredMocks: len=%d err=%v", len(unf), err)
	}
	var bootMock, testMock *models.Mock
	for _, m := range unf {
		if m.Kind == models.HTTP {
			continue
		}
		if bootMock == nil {
			bootMock = m
		} else {
			testMock = m
			break
		}
	}
	if bootMock == nil || testMock == nil {
		t.Fatal("expected at least two non-HTTP unfiltered mocks for startup serve tracking")
	}
	for i := 0; i < 2; i++ {
		if !mm.MarkMockAsUsed(*bootMock) {
			t.Fatalf("failed to record boot-phase startup serve %d", i+1)
		}
	}

	startupLines := func() []string {
		var out []string
		for _, e := range logs.FilterLevelExact(zap.InfoLevel).All() {
			if served, ok := e.ContextMap()["served"]; ok {
				out = append(out, fmt.Sprintf("%s [served=%v]", e.Message, served))
			}
		}
		return out
	}
	if got := startupLines(); len(got) != 0 {
		t.Fatalf("startup summary written before first test: %v", got)
	}

	// First mapped test retains the unfiltered tier in place and MUST end the startup phase.
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:         base,
		BeforeTime:        base.Add(500 * time.Millisecond),
		UseMappingBased:   true,
		MockMapping:       []string{"pt-000", bootMock.Name},
		StrictMockWindow:  true,
		AgentOwnsConsumed: true,
	}); err != nil {
		t.Fatalf("mapped-0 UpdateMockParams: %v", err)
	}
	st := loadStorage(t, a)
	if got := st.unfilteredDisk.LoadAllCalls(); got != 1 {
		t.Fatalf("LoadAllCalls = %d, want 1 (retaining path not exercised)", got)
	}

	want := "startup: 2 calls were answered from the recording before the first test [served=2]"
	if got := startupLines(); len(got) != 1 || got[0] != want {
		t.Fatalf("startup lines after retaining mapped-0 = %v, want [%s]", got, want)
	}

	// Test-phase serves and run-end summary must not add to or rewrite the closed startup summary.
	if !mm.MarkMockAsUsed(*testMock) {
		t.Fatal("failed to record test-phase serve")
	}
	mm.LogStartupServeSummary()
	if got := startupLines(); len(got) != 1 || got[0] != want {
		t.Fatalf("startup lines after test-phase serve + LogStartupServeSummary = %v, want [%s]", got, want)
	}
}

// TestMappingRetainTimestampFastPathDuplicateNames pins that when a mapped
// test's mapping contains exactly the pool's untimed names and one of those
// names also has a timed duplicate in the pool, a subsequent timestamp test's
// delta fast path still resets the timed duplicate's IsFiltered flag instead of
// leaking IsFiltered=true from the mapped test.
func TestMappingRetainTimestampFastPathDuplicateNames(t *testing.T) {
	ctx := context.Background()
	prevHooks := ActiveHooks
	ActiveHooks = &captureHook{}
	t.Cleanup(func() { ActiveHooks = prevHooks })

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

	base := time.Date(2026, 12, 5, 11, 0, 0, 0, time.UTC)
	mkFlt := func(i int) *models.Mock {
		return makeLegacyMongoDataMock(fmt.Sprintf("pt-%04d", i), i, 64, base.Add(time.Duration(i)*2*time.Second))
	}
	mkUnf := func(i int) *models.Mock {
		m := makeCompactScaleUnfilteredMock(i, base.Add(-10*time.Minute+time.Duration(i)*time.Millisecond))
		switch i {
		case 10:
			// Untimed entry sharing a name with a timed duplicate (i=312).
			m.Name = "gen-dupU"
			m.Spec.ReqTimestampMock = time.Time{}
			m.Spec.ResTimestampMock = time.Time{}
		case 312:
			// Timed duplicate of "gen-dupU": mapped tests set IsFiltered=true
			// via name match; timestamp tests must reset it to false.
			m.Name = "gen-dupU"
		case 11, 12, 13:
			// Additional untimed entries so the mapping matches all untimed names.
			m.Name = fmt.Sprintf("gen-untimed-%d", i)
			m.Spec.ReqTimestampMock = time.Time{}
			m.Spec.ResTimestampMock = time.Time{}
		}
		return m
	}
	streamMocksViaPipe(t, refAgent, 20, 1300, mkFlt, mkUnf)
	streamMocksViaPipe(t, retAgent, 20, 1300, mkFlt, mkUnf)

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
	compareAll(t, "dupfast-BaseTime", refProxy.mm, retProxy.mm)

	unf, err := refProxy.mm.GetUnFilteredMocks()
	if err != nil {
		t.Fatalf("GetUnFilteredMocks: %v", err)
	}
	seen := map[string]bool{}
	var untimedNames []string
	for _, mk := range unf {
		if (mk.Spec.ReqTimestampMock.IsZero() || mk.Spec.ResTimestampMock.IsZero()) && !seen[mk.Name] {
			seen[mk.Name] = true
			untimedNames = append(untimedNames, mk.Name)
		}
	}
	if !seen["gen-dupU"] {
		t.Fatalf("pool missing untimed gen-dupU entry: %v", untimedNames)
	}

	for i := 0; i < 4; i++ {
		s := base.Add(time.Duration(i) * 2 * time.Second)
		params := models.MockFilterParams{
			AfterTime:         s,
			BeforeTime:        s.Add(500 * time.Millisecond),
			UseMappingBased:   true,
			StrictMockWindow:  true,
			AgentOwnsConsumed: true,
		}
		if i%2 == 0 {
			params.MockMapping = append([]string{fmt.Sprintf("pt-%04d", i)}, untimedNames...)
		} else {
			params.UseMappingBased = false
		}
		step := fmt.Sprintf("t%d(mapped=%v)", i, i%2 == 0)
		if err := refAgent.UpdateMockParams(ctx, params); err != nil {
			t.Fatalf("ref %s: %v", step, err)
		}
		if err := retAgent.UpdateMockParams(ctx, params); err != nil {
			t.Fatalf("ret %s: %v", step, err)
		}
		compareAll(t, step, refProxy.mm, retProxy.mm)
	}
	st := loadStorage(t, retAgent)
	if got := st.unfilteredDisk.LoadAllCalls(); got != 1 {
		t.Fatalf("LoadAllCalls = %d, want 1 (retaining path not exercised across mapped<->timestamp transitions)", got)
	}
}
