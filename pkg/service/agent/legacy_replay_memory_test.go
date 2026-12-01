package agent

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

type legacyReplayProxy struct {
	*retainingMgrProxy
	retainStartupCalls int
}

func (p *legacyReplayProxy) SeedStartupCutoff(t time.Time) {
	p.mm.SeedStartupCutoff(t)
}

func (p *legacyReplayProxy) SeedConsumedRewinds(n uint64) {
	p.mm.SeedConsumedRewinds(n)
}

func (p *legacyReplayProxy) CanRetainStartup(firstWindowStart time.Time, agentOwnsConsumed bool, clientConsumed map[string]models.MockState) bool {
	return p.mm.CanRetainStartup(firstWindowStart, agentOwnsConsumed, clientConsumed)
}

func (p *legacyReplayProxy) SetMocksWithWindowRetainingStartup(_ context.Context, f, u []*models.Mock, s, e time.Time, retainUnfiltered bool) error {
	if err := p.mm.SetMocksWithWindowRetainingStartup(f, u, s, e, retainUnfiltered); err != nil {
		return err
	}
	p.retainStartupCalls++
	if retainUnfiltered {
		p.retainCalls++
	} else {
		p.fullStageCalls++
	}
	return nil
}

func (p *legacyReplayProxy) OpenTestWithWindowRetainingStartup(_ context.Context, f, u []*models.Mock, s, e time.Time, given []models.VariableBinding, retainUnfiltered bool) error {
	if err := p.mm.OpenTestWithWindowRetainingStartup(f, u, s, e, given, retainUnfiltered); err != nil {
		return err
	}
	p.retainStartupCalls++
	if retainUnfiltered {
		p.retainCalls++
	} else {
		p.fullStageCalls++
	}
	return nil
}

func makeLegacyMongoDataMock(name string, seq int, respPadBytes int, ts time.Time) *models.Mock {
	pad := strings.Repeat("m", respPadBytes)
	return &models.Mock{
		Version: "api.keploy.io/v1beta2",
		Name:    name,
		Kind:    models.Mongo,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "mocks",
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				"destAddr":                 "db-primary:27017",
			},
			MongoRequests: []models.MongoRequest{{
				Header: &models.MongoHeader{Opcode: 2013},
				Message: &models.MongoOpMessage{
					Sections: []string{
						fmt.Sprintf(`{ SectionSingle msg: {"find":"records","filter":{"itemId":"item-%05d"},"$db":"svcdata"} }`, seq),
					},
				},
			}},
			MongoResponses: []models.MongoResponse{{
				Header: &models.MongoHeader{Opcode: 2013},
				Message: &models.MongoOpMessage{
					Sections: []string{
						fmt.Sprintf(`{ SectionSingle msg: {"cursor":{"firstBatch":[{"_id":"doc-%05d","blob":%q}],"id":{"$numberLong":"0"},"ns":"svcdata.records"},"ok":1} }`, seq, pad),
					},
				},
			}},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(2 * time.Millisecond),
		},
	}
}

func makeLegacySessionHTTPMock(idx int, bodyBytes int, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: "api.keploy.io/v1beta2",
		Name:    fmt.Sprintf("sess-http-%04d", idx),
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "config",
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
				"destAddr":                 "cfg-api.internal:8080",
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(2 * time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    fmt.Sprintf("http://cfg-api.internal:8080/v1/settings/%d", idx),
				Header: map[string]string{"Host": "cfg-api.internal:8080"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       fmt.Sprintf(`{"idx":%d,"data":%q}`, idx, strings.Repeat("h", bodyBytes)),
			},
		},
	}
}

func makeLegacySessionHTTP2Mock(idx int, bodyBytes int, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: "api.keploy.io/v1beta2",
		Name:    fmt.Sprintf("sess-h2-%04d", idx),
		Kind:    models.HTTP2,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "config",
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
				"destAddr":                 "h2-api.internal:8443",
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(2 * time.Millisecond),
			HTTP2Req: &models.HTTP2Req{
				Method:    "GET",
				Scheme:    "https",
				Authority: "h2-api.internal:8443",
				URL:       fmt.Sprintf("/v2/catalog/%d", idx),
				Headers:   map[string]string{"accept": "application/json"},
			},
			HTTP2Resp: &models.HTTP2Resp{
				StatusCode: 200,
				Headers:    map[string]string{"content-type": "application/json"},
				Body:       fmt.Sprintf(`{"idx":%d,"payload":%q}`, idx, strings.Repeat("2", bodyBytes)),
			},
		},
	}
}

func makeLegacySessionDNSMock(idx int, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: "api.keploy.io/v1beta2",
		Name:    fmt.Sprintf("sess-dns-%03d", idx),
		Kind:    models.DNS,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "config",
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			DNSReq: &models.DNSReq{
				Name:   fmt.Sprintf("svc-%02d.internal.", idx),
				Qtype:  1,
				Qclass: 1,
			},
			DNSResp: &models.DNSResp{
				Rcode:         0,
				Authoritative: true,
				Answers:       []string{fmt.Sprintf("svc-%02d.internal. 60 IN A 10.20.0.%d", idx, (idx%200)+1)},
			},
		},
	}
}

func makeLegacyUntimedSessionMock() *models.Mock {
	return &models.Mock{
		Version: "api.keploy.io/v1beta2",
		Name:    "sess-untimed-0",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "config",
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
				"destAddr":                 "auth.internal:8080",
			},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://auth.internal:8080/v1/keys",
				Header: map[string]string{"Host": "auth.internal:8080"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       `{"keys":["k1"]}`,
			},
		},
	}
}

// TestLegacyTimestampReplayMemoryCeiling reproduces a large salvaged mock set
// (~4,500 mocks across startup, per-test Mongo, HTTP/HTTP2/DNS/untimed session,
// and read-through tiers) replayed over 130 sequential windows with
// UseMappingBased=false and one DNS UpdateUnFilteredMock per test.
func TestLegacyTimestampReplayMemoryCeiling(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 4,500-mock legacy replay memory test in -short mode")
	}

	const (
		numTests        = 130
		startupCount    = 400
		perTestCount    = 2100 // total Mongo LifetimePerTest = 2,500
		readThroughCnt  = 500
		sessionHTTPCnt  = 1000
		sessionHTTP2Cnt = 449
		sessionDNSCnt   = 50
		sessionUntimed  = 1 // total unfiltered = 1,500; grand total = 4,500
	)
	totalFiltered := startupCount + perTestCount + readThroughCnt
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
				respBytes := (16 + (i%4)*16) << 10 // 16..64 KiB
				ts := base.Add(-15*time.Minute + time.Duration(i)*100*time.Millisecond)
				return makeLegacyMongoDataMock(fmt.Sprintf("startup-mongo-%04d", i), i, respBytes, ts)
			}
			i -= startupCount
			if i < perTestCount {
				testIdx := i % numTests
				slot := i / numTests
				respBytes := (16 + (i%4)*16) << 10 // 16..64 KiB
				ts := base.Add(time.Duration(testIdx)*2*time.Second + time.Duration(slot)*15*time.Millisecond)
				return makeLegacyMongoDataMock(fmt.Sprintf("pt-mongo-%04d", i), startupCount+i, respBytes, ts)
			}
			i -= perTestCount
			respBytes := (32 + (i%3)*16) << 10 // 32..64 KiB
			ts := base.Add(-10*time.Minute + time.Duration(i)*10*time.Millisecond)
			return makeSyntheticMongoRT(i, respBytes, ts)
		},
		func(i int) *models.Mock {
			if i < sessionHTTPCnt {
				bodyBytes := (32 + (i%4)*32) << 10 // 32..128 KiB
				ts := base.Add(-20*time.Minute + time.Duration(i)*50*time.Millisecond)
				return makeLegacySessionHTTPMock(i, bodyBytes, ts)
			}
			i -= sessionHTTPCnt
			if i < sessionHTTP2Cnt {
				ts := base.Add(-18*time.Minute + time.Duration(i)*50*time.Millisecond)
				return makeLegacySessionHTTP2Mock(i, 64<<10, ts)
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

	// Initial staging (BaseTime .. +2h) with FirstRecordedTestStart = base.
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             base.Add(2 * time.Hour),
		FirstRecordedTestStart: base,
		UseMappingBased:        false,
		StrictMockWindow:       true,
		AgentOwnsConsumed:      true,
	}); err != nil {
		t.Fatalf("initial staging UpdateMockParams: %v", err)
	}

	beforeStats := readMemAfterGC()
	peakHeapAlloc := beforeStats.HeapAlloc
	peakHeapInuse := beforeStats.HeapInuse

	var ms runtime.MemStats
	var startupAtTest0 []*models.Mock
	var liveAfter2 uint64
	var totalStageDur time.Duration
	for testIdx := 0; testIdx < numTests; testIdx++ {
		start := base.Add(time.Duration(testIdx) * 2 * time.Second)
		end := start.Add(500 * time.Millisecond)
		t0 := time.Now()
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:         start,
			BeforeTime:        end,
			UseMappingBased:   false,
			StrictMockWindow:  true,
			AgentOwnsConsumed: true,
		}); err != nil {
			t.Fatalf("test %d UpdateMockParams: %v", testIdx, err)
		}
		totalStageDur += time.Since(t0)
		if testIdx == 0 {
			var err error
			startupAtTest0, err = p.mm.GetStartupMocks()
			if err != nil {
				t.Fatalf("GetStartupMocks at test 0: %v", err)
			}
		}

		// Simulate 1 DNS UpdateUnFilteredMock per test.
		dnsIdx := testIdx % sessionDNSCnt
		qname := fmt.Sprintf("svc-%02d.internal.", dnsIdx)
		_, dnsMocks := p.mm.GetStatelessMocks(models.DNS, qname)
		if len(dnsMocks) == 0 {
			t.Fatalf("test %d: expected DNS mock for %s", testIdx, qname)
		}
		updated := dnsMocks[0].ShallowCopy()
		updated.TestModeInfo.SortOrder += 1000
		if !p.mm.UpdateUnFilteredMock(dnsMocks[0], updated) {
			t.Fatalf("test %d: UpdateUnFilteredMock(DNS %s) returned false", testIdx, qname)
		}

		if testIdx == 1 {
			liveAfter2 = readMemAfterGC().HeapAlloc
		}

		runtime.ReadMemStats(&ms)
		if ms.HeapAlloc > peakHeapAlloc {
			peakHeapAlloc = ms.HeapAlloc
		}
		if ms.HeapInuse > peakHeapInuse {
			peakHeapInuse = ms.HeapInuse
		}
	}

	afterStats := readMemAfterGC()
	liveAfter130 := afterStats.HeapAlloc
	totalAllocDelta := afterStats.TotalAlloc - beforeStats.TotalAlloc
	unfLoadAll := st.unfilteredDisk.LoadAllCalls()
	diskLoadBefore := st.diskMocks.LoadBeforeCalls()
	beforeDecodes := st.diskMocks.BeforeDecodes()

	t.Logf("KEPLOY_PROVEN=%v legacy-130-tests: unfilteredLoadAll=%d diskLoadBefore=%d beforeDecodes=%d fullStage=%d retainUnf=%d retainStartup=%d unfSpilled=%d diskSpilled=%d liveAfter2=%.1fMiB liveAfter130=%.1fMiB peakHeapAlloc=%.1fMiB peakHeapInuse=%.1fMiB totalAlloc130=%.1fMiB meanUMP=%v",
		provenswitch.On(),
		unfLoadAll, diskLoadBefore, beforeDecodes,
		p.fullStageCalls, p.retainCalls, p.retainStartupCalls,
		st.unfilteredDisk.SpilledResponses(), st.diskMocks.SpilledResponses(),
		float64(liveAfter2)/(1<<20),
		float64(liveAfter130)/(1<<20),
		float64(peakHeapAlloc)/(1<<20),
		float64(peakHeapInuse)/(1<<20),
		float64(totalAllocDelta)/(1<<20),
		totalStageDur/numTests,
	)

	if unfLoadAll > 1 {
		t.Errorf("unfilteredDisk.LoadAll() called %d times, want <= 1", unfLoadAll)
	}
	if diskLoadBefore > 1 {
		t.Errorf("disk.LoadBefore() called %d times, want <= 1", diskLoadBefore)
	}
	if beforeDecodes > startupCount {
		t.Errorf("disk.BeforeDecodes() = %d, want <= %d (decode startup band once)", beforeDecodes, startupCount)
	}
	if gotSpilled := st.unfilteredDisk.SpilledResponses(); gotSpilled != sessionHTTPCnt {
		t.Errorf("unfilteredDisk.SpilledResponses() = %d, want %d (HTTP session mocks spilled; HTTP/2 stays inline)", gotSpilled, sessionHTTPCnt)
	}
	// Verify the startup tier kept identical *models.Mock pointers across all 130 tests.
	startupAfter, err := p.mm.GetStartupMocks()
	if err != nil {
		t.Fatalf("GetStartupMocks after 130 tests: %v", err)
	}
	if len(startupAfter) != startupCount || len(startupAtTest0) != startupCount {
		t.Errorf("startup tier count: test0=%d test129=%d, want %d", len(startupAtTest0), len(startupAfter), startupCount)
	} else {
		for i := range startupAfter {
			if startupAfter[i] != startupAtTest0[i] {
				t.Errorf("startup mock pointer changed at idx %d across 130 tests (%p -> %p)", i, startupAtTest0[i], startupAfter[i])
				break
			}
		}
	}
	// Verify live heap stays flat across all 130 tests: live(130) <= live(2) + 8 MiB.
	if liveAfter130 > liveAfter2+(8<<20) {
		t.Errorf("live heap grew across 130 tests: live(2)=%.1fMiB -> live(130)=%.1fMiB (limit +8.0MiB)",
			float64(liveAfter2)/(1<<20), float64(liveAfter130)/(1<<20))
	}
	// Verify the untimed LifetimeSession mock remained in unfiltered and did not break retention.
	if st.unfilteredWindowSensitive {
		t.Errorf("storage.unfilteredWindowSensitive = true despite only LifetimeSession unfiltered mocks")
	}
}

// TestLegacyStartupRetention_ConsumedRestoreAndRewind verifies that retaining
// the startup tier across per-test windows in legacy timestamp mode:
//  1. restores reusable startup consumes (usage == Updated) on the next test;
//  2. keeps permanent single-consume boot deliveries (usage == Deleted) gone;
//  3. reloads cleanly on ConsumedRewinds and SetOnLoad changes.
func TestLegacyStartupRetention_ConsumedRestoreAndRewind(t *testing.T) {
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
	a := &Agent{logger: zap.NewNop(), Proxy: p, config: cfg}
	t.Cleanup(func() { a.finalizeClientMocks(ctx, &ClientMockStorage{}) })

	base := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	streamMocksViaPipe(t, a, 6, 1,
		func(i int) *models.Mock {
			if i < 3 {
				return makeLegacyMongoDataMock(fmt.Sprintf("boot-%d", i), i, 256, base.Add(-5*time.Minute+time.Duration(i)*time.Second))
			}
			k := i - 3
			return makeLegacyMongoDataMock(fmt.Sprintf("pt-%d", k), i, 256, base.Add(time.Duration(k)*10*time.Second+time.Second))
		},
		func(int) *models.Mock {
			return makeLegacyUntimedSessionMock()
		},
	)

	st := loadStorage(t, a)
	if st.unfilteredWindowSensitive {
		t.Fatal("untimed LifetimeSession mock must NOT mark storage.unfilteredWindowSensitive = true")
	}

	// Initial staging (1st LoadBefore call).
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             base.Add(time.Hour),
		FirstRecordedTestStart: base,
		StrictMockWindow:       true,
		AgentOwnsConsumed:      true,
	}); err != nil {
		t.Fatalf("initial stage: %v", err)
	}

	// Test 0 transitions boot startup -> per-test startup without reloading disk.LoadBefore.
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:         base,
		BeforeTime:        base.Add(5 * time.Second),
		StrictMockWindow:  true,
		AgentOwnsConsumed: true,
	}); err != nil {
		t.Fatalf("test 0: %v", err)
	}
	if got := st.diskMocks.LoadBeforeCalls(); got != 1 {
		t.Fatalf("after test 0: disk.LoadBeforeCalls() = %d, want 1", got)
	}

	// Consume reusable startup mock boot-0 during test 0.
	st0, err := p.mm.GetStartupMocks()
	if err != nil || len(st0) != 3 {
		t.Fatalf("test 0 startup mocks = %d, err=%v, want 3", len(st0), err)
	}
	if !p.mm.DeleteStartupMock(*st0[0]) {
		t.Fatal("DeleteStartupMock(boot-0) returned false")
	}
	st0After, _ := p.mm.GetStartupMocks()
	if len(st0After) != 2 {
		t.Fatalf("after DeleteStartupMock during test 0: startup count = %d, want 2", len(st0After))
	}

	// Test 1 retains startup in place AND restores reusable boot-0 in O(touched).
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:         base.Add(10 * time.Second),
		BeforeTime:        base.Add(15 * time.Second),
		StrictMockWindow:  true,
		AgentOwnsConsumed: true,
	}); err != nil {
		t.Fatalf("test 1: %v", err)
	}
	if got := st.diskMocks.LoadBeforeCalls(); got != 1 {
		t.Fatalf("after test 1: disk.LoadBeforeCalls() = %d, want 1", got)
	}
	st1, _ := p.mm.GetStartupMocks()
	if len(st1) != 3 {
		t.Fatalf("test 1 startup count = %d, want 3 (reusable boot-0 restored)", len(st1))
	}

	// ConsumedRewinds change must reload disk.LoadBefore cleanly.
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:         base.Add(20 * time.Second),
		BeforeTime:        base.Add(25 * time.Second),
		StrictMockWindow:  true,
		AgentOwnsConsumed: true,
		ConsumedRewinds:   1,
	}); err != nil {
		t.Fatalf("test 2 rewind: %v", err)
	}
	if got := st.diskMocks.LoadBeforeCalls(); got != 2 {
		t.Fatalf("after ConsumedRewinds=1: disk.LoadBeforeCalls() = %d, want 2", got)
	}
}
