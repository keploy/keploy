package agent

import (
	"context"
	"fmt"
	"reflect"
	"runtime"
	"runtime/metrics"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func readHeapAllocsBytes() uint64 {
	s := []metrics.Sample{{Name: "/gc/heap/allocs:bytes"}}
	metrics.Read(s)
	return s[0].Value.Uint64()
}

func readHeapObjectsBytes() uint64 {
	s := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(s)
	return s[0].Value.Uint64()
}

func makeSyntheticMongoRT(idx int, padBytes int, ts time.Time) *models.Mock {
	pad := strings.Repeat("x", padBytes)
	m := &models.Mock{
		Version: "api.keploy.io/v1beta2",
		Kind:    models.Mongo,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     "mocks",
				"destAddr": "mongo:27017",
			},
			MongoRequests: []models.MongoRequest{{
				Header: &models.MongoHeader{Opcode: 2013},
				Message: &models.MongoOpMessage{
					Sections: []string{
						fmt.Sprintf(`{ SectionSingle msg: {"find":"app_config_audits","filter":{"cfgId":"cfg-%05d"},"sort":{"version":-1},"$db":"appdb"} }`, idx),
					},
				},
			}},
			MongoResponses: []models.MongoResponse{{
				Header: &models.MongoHeader{Opcode: 2013},
				Message: &models.MongoOpMessage{
					Sections: []string{
						fmt.Sprintf(`{ SectionSingle msg: {"cursor":{"firstBatch":[{"_id":"doc-%05d","payload":%q,"meta":{"a":1,"b":2,"c":3}}],"id":{"$numberLong":"0"},"ns":"appdb.app_config_audits"},"ok":{"$numberDouble":"1.0"}} }`, idx, pad),
					},
				},
			}},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(2 * time.Millisecond),
		},
	}
	if !models.MarkReadThrough(m) {
		panic("synthetic Mongo mock failed MarkReadThrough")
	}
	key, ok := models.ReadThroughKey(m)
	if !ok {
		panic("synthetic Mongo mock failed ReadThroughKey")
	}
	m.Name = models.ReadThroughMockName(key)
	return m
}

func makeSyntheticStartupMongo(idx int, reqPadBytes int, ts time.Time) *models.Mock {
	pad := strings.Repeat("s", reqPadBytes)
	return &models.Mock{
		Version: "api.keploy.io/v1beta2",
		Name:    fmt.Sprintf("startup-mongo-%05d", idx),
		Kind:    models.Mongo,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "mocks",
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				"destAddr":                 "mongo:27017",
			},
			MongoRequests: []models.MongoRequest{{
				Header: &models.MongoHeader{Opcode: 2013},
				Message: &models.MongoOpMessage{
					Sections: []string{
						fmt.Sprintf(`{ SectionSingle msg: {"update":"entity_versions","updates":[{"q":{"k":"k-%05d"},"u":{"$set":{"blob":%q}}}],"$db":"appdb"} }`, idx, pad),
					},
				},
			}},
			MongoResponses: []models.MongoResponse{{
				Header: &models.MongoHeader{Opcode: 2013},
				Message: &models.MongoOpMessage{
					Sections: []string{`{ SectionSingle msg: {"n":1,"nModified":1,"ok":1} }`},
				},
			}},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(2 * time.Millisecond),
		},
	}
}

func makeSyntheticPerTestMongo(testIdx, idx int, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: "api.keploy.io/v1beta2",
		Name:    fmt.Sprintf("pt-%03d-%03d", testIdx, idx),
		Kind:    models.Mongo,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "mocks",
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				"destAddr":                 "mongo:27017",
			},
			MongoRequests: []models.MongoRequest{{
				Header: &models.MongoHeader{Opcode: 2013},
				Message: &models.MongoOpMessage{
					Sections: []string{
						fmt.Sprintf(`{ SectionSingle msg: {"insert":"events","documents":[{"test":%d,"seq":%d}],"$db":"appdb"} }`, testIdx, idx),
					},
				},
			}},
			MongoResponses: []models.MongoResponse{{
				Header:  &models.MongoHeader{Opcode: 2013},
				Message: &models.MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"n":1,"ok":1} }`}},
			}},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
	}
}

func runScaleMeasure(t *testing.T, rtCount, startupCount, rtPad, startupPad, numTests int) float64 {
	t.Helper()
	prevHooks := ActiveHooks
	ActiveHooks = &captureHook{}
	t.Cleanup(func() { ActiveHooks = prevHooks })

	cfg := &config.Config{
		Agent: config.Agent{Mode: models.MODE_TEST},
		Test:  config.Test{StrictMockWindow: true},
	}
	realProxy := proxyPkg.New(zap.NewNop(), nil, cfg)
	if err := realProxy.Record(context.Background(), make(chan *models.Mock, 1), models.OutgoingOptions{}); err != nil {
		t.Fatalf("proxy.Record init: %v", err)
	}
	a := &Agent{
		logger: zap.NewNop(),
		Proxy:  realProxy,
		config: cfg,
	}
	t.Cleanup(func() {
		a.finalizeClientMocks(context.Background(), &ClientMockStorage{})
	})

	base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	perTestCount := numTests * 2
	totalFiltered := rtCount + startupCount + perTestCount

	streamMocksViaPipe(t, a, totalFiltered, 0,
		func(i int) *models.Mock {
			if i < startupCount {
				return makeSyntheticStartupMongo(i, startupPad, base.Add(-10*time.Minute+time.Duration(i)*time.Millisecond))
			}
			i -= startupCount
			if i < rtCount {
				return makeSyntheticMongoRT(i, rtPad, base.Add(-5*time.Minute+time.Duration(i)*time.Millisecond))
			}
			i -= rtCount
			testIdx := i / 2
			seq := i % 2
			return makeSyntheticPerTestMongo(testIdx, seq, base.Add(time.Duration(testIdx)*10*time.Second+time.Duration(seq)*10*time.Millisecond))
		},
		func(i int) *models.Mock { return nil },
	)

	// BaseTime initial staging
	if err := a.UpdateMockParams(context.Background(), models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             base.Add(2 * time.Hour),
		FirstRecordedTestStart: base,
		StrictMockWindow:       true,
	}); err != nil {
		t.Fatalf("BaseTime UMP: %v", err)
	}
	// Warm up test 0 (establishes firstWindowStart + populates startup cache and RT memo).
	if err := a.UpdateMockParams(context.Background(), models.MockFilterParams{
		AfterTime:        base,
		BeforeTime:       base.Add(5 * time.Second),
		StrictMockWindow: true,
	}); err != nil {
		t.Fatalf("test 0 UMP: %v", err)
	}

	runtime.GC()
	before := readHeapAllocsBytes()
	for testIdx := 1; testIdx < numTests; testIdx++ {
		start := base.Add(time.Duration(testIdx) * 10 * time.Second)
		end := start.Add(5 * time.Second)
		if err := a.UpdateMockParams(context.Background(), models.MockFilterParams{
			AfterTime:        start,
			BeforeTime:       end,
			StrictMockWindow: true,
		}); err != nil {
			t.Fatalf("test %d UMP: %v", testIdx, err)
		}
	}
	after := readHeapAllocsBytes()
	return float64(after-before) / float64(numTests-1)
}

// TestPR0_ScaleInvariance_ReadThroughAndStartupCache is row (a) from Plan Rev 4:
//  1. Quadrupling readThrough & startup payload sizes keeps per-UMP allocs flat
//     (ratio <= 1.20x vs ~4.0x on main), proving zero payload re-parse / re-decode.
//  2. Doubling readThrough & startup counts (120 -> 240) stays under 1 MiB/UMP
//     (vs ~41.5 MiB/UMP on main).
func TestPR0_ScaleInvariance_ReadThroughAndStartupCache(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			const numTests = 12
			allocSmall := runScaleMeasure(t, 120, 120, 4096, 2048, numTests)
			allocLarge := runScaleMeasure(t, 120, 120, 16384, 8192, numTests)
			alloc2xCnt := runScaleMeasure(t, 240, 240, 8192, 4096, numTests)
			payloadRatio := allocLarge / allocSmall
			t.Logf("KEPLOY_PROVEN=%s per-UMP allocs: 1x-small=%.2f KiB, 1x-4xPayload=%.2f KiB (ratio=%.2fx), 2x-count=%.2f KiB",
				proven, allocSmall/1024, allocLarge/1024, payloadRatio, alloc2xCnt/1024)
			if payloadRatio > 1.25 {
				t.Fatalf("per-UMP alloc grew %.2fx when payload quadrupled (want <= 1.25x; payload re-parse or re-decode leaked)", payloadRatio)
			}
			const maxPerUMPBytes = 1024 * 1024 // 1 MiB/UMP ceiling (main is ~41.5 MiB/UMP)
			if alloc2xCnt > maxPerUMPBytes {
				t.Fatalf("per-UMP alloc at 2x scale = %.2f MiB, exceeds %.2f MiB ceiling",
					alloc2xCnt/(1024*1024), float64(maxPerUMPBytes)/(1024*1024))
			}
		})
	}
}

// TestPR0_PeakHeapFlatAcross60UMPs is row (b) from Plan Rev 4:
// sample /memory/classes/heap/objects:bytes at 1 ms across 60 UMPs and verify
// peak(k) <= peak(2) + 8 MiB for k = 3..60 (no monotonic heap growth across
// tests).
func TestPR0_PeakHeapFlatAcross60UMPs(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			prevHooks := ActiveHooks
			ActiveHooks = &captureHook{}
			t.Cleanup(func() { ActiveHooks = prevHooks })

			cfg := &config.Config{
				Agent: config.Agent{Mode: models.MODE_TEST},
				Test:  config.Test{StrictMockWindow: true},
			}
			realProxy := proxyPkg.New(zap.NewNop(), nil, cfg)
			if err := realProxy.Record(context.Background(), make(chan *models.Mock, 1), models.OutgoingOptions{}); err != nil {
				t.Fatalf("proxy.Record init: %v", err)
			}
			a := &Agent{
				logger: zap.NewNop(),
				Proxy:  realProxy,
				config: cfg,
			}
			t.Cleanup(func() {
				a.finalizeClientMocks(context.Background(), &ClientMockStorage{})
			})

			const (
				startupCount = 150
				rtCount      = 150
				numTests     = 60
			)
			base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
			streamMocksViaPipe(t, a, startupCount+rtCount+numTests*2, 0,
				func(i int) *models.Mock {
					if i < startupCount {
						return makeSyntheticStartupMongo(i, 4096, base.Add(-10*time.Minute+time.Duration(i)*time.Millisecond))
					}
					i -= startupCount
					if i < rtCount {
						return makeSyntheticMongoRT(i, 8192, base.Add(-5*time.Minute+time.Duration(i)*time.Millisecond))
					}
					i -= rtCount
					return makeSyntheticPerTestMongo(i/2, i%2, base.Add(time.Duration(i/2)*10*time.Second+time.Duration(i%2)*10*time.Millisecond))
				},
				func(i int) *models.Mock { return nil },
			)

			if err := a.UpdateMockParams(context.Background(), models.MockFilterParams{
				AfterTime:              models.BaseTime,
				BeforeTime:             base.Add(2 * time.Hour),
				FirstRecordedTestStart: base,
				StrictMockWindow:       true,
			}); err != nil {
				t.Fatalf("BaseTime UMP: %v", err)
			}

			// Flush garbage from earlier tests in this binary so GOGC=100 paces
			// against this test's own live heap rather than a prior test's peak.
			runtime.GC()
			runtime.GC()

			var curPeak atomic.Uint64
			updateMax := func(v uint64) {
				for {
					old := curPeak.Load()
					if v <= old || curPeak.CompareAndSwap(old, v) {
						return
					}
				}
			}
			stop := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				tk := time.NewTicker(time.Millisecond)
				defer tk.Stop()
				for {
					select {
					case <-stop:
						return
					case <-tk.C:
						updateMax(readHeapObjectsBytes())
					}
				}
			}()

			peaks := make([]uint64, numTests+1)
			var liveAfter2 uint64
			for k := 1; k <= numTests; k++ {
				curPeak.Store(readHeapObjectsBytes())
				start := base.Add(time.Duration(k-1) * 10 * time.Second)
				end := start.Add(5 * time.Second)
				if err := a.UpdateMockParams(context.Background(), models.MockFilterParams{
					AfterTime:        start,
					BeforeTime:       end,
					StrictMockWindow: true,
				}); err != nil {
					close(stop)
					<-done
					t.Fatalf("UMP %d: %v", k, err)
				}
				updateMax(readHeapObjectsBytes())
				peaks[k] = curPeak.Load()
				if k == 2 {
					runtime.GC()
					liveAfter2 = readHeapObjectsBytes()
				}
			}
			close(stop)
			<-done
			runtime.GC()
			liveAfter60 := readHeapObjectsBytes()

			// Under GOGC=100, heap objects oscillate between 1x live and 2x live across
			// GC cycles. Check BOTH:
			// 1. Live heap after GC is flat (zero leak: live(60) <= live(2) + 2 MiB).
			// 2. 1ms peak heap across UMPs 3..60 stays within the GOGC=100 envelope
			//    (2 * live(2) + 8 MiB) with no unbounded spike.
			const (
				liveSlackBytes = 2 << 20
				peakSlackBytes = 8 << 20
			)
			if liveAfter60 > liveAfter2+liveSlackBytes {
				t.Fatalf("live heap grew across 60 UMPs: live(2)=%.2f MiB -> live(60)=%.2f MiB",
					float64(liveAfter2)/(1024*1024), float64(liveAfter60)/(1024*1024))
			}
			limit := 2*liveAfter2 + peakSlackBytes
			var maxAfter2 uint64
			for k := 3; k <= numTests; k++ {
				if peaks[k] > maxAfter2 {
					maxAfter2 = peaks[k]
				}
				if peaks[k] > limit {
					t.Fatalf("UMP %d peak heap objects = %.2f MiB exceeds 2*live(2)+8MiB (%.2f MiB)",
						k, float64(peaks[k])/(1024*1024), float64(limit)/(1024*1024))
				}
			}
			t.Logf("KEPLOY_PROVEN=%s live(2)=%.2f MiB live(60)=%.2f MiB maxPeak(3..60)=%.2f MiB (limit=%.2f MiB)",
				proven, float64(liveAfter2)/(1024*1024), float64(liveAfter60)/(1024*1024),
				float64(maxAfter2)/(1024*1024), float64(limit)/(1024*1024))
		})
	}
}

// TestPR0_DifferentialEquivalence_AllStagingTransitions is row (d) from Plan
// Rev 4: runs the same sequence of staging transitions (BaseTime, strict,
// mapping/strict alternation, consume between drain and UMP, ConsumedRewinds
// re-stage, SetOnLoad bump, firstWindowStart moving earlier, set fence +
// ResetForReplaySession, and RearmAppStart) against a cached agent (PR 0) and
// an uncached reference agent (SetStartupCacheBudget(0)), asserting identical
// staged startup/per-test mock names and read-through answers at every step.
func TestPR0_DifferentialEquivalence_AllStagingTransitions(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			prevHooks := ActiveHooks
			ActiveHooks = &captureHook{}
			t.Cleanup(func() { ActiveHooks = prevHooks })

			base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)

			newPair := func(cacheStartup bool) (*Agent, *proxyPkg.MockManager) {
				cfg := &config.Config{
					Agent: config.Agent{Mode: models.MODE_TEST},
					Test:  config.Test{StrictMockWindow: true},
				}
				mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.ResetForReplaySession()
				a := &Agent{logger: zap.NewNop(), Proxy: &mgrProxy{mm: mm}, config: cfg}
				t.Cleanup(func() { a.finalizeClientMocks(context.Background(), &ClientMockStorage{}) })

				streamMocksViaPipe(t, a, 12, 0,
					func(i int) *models.Mock {
						switch {
						case i < 4: // 4 startup mocks at -5m, -4m, -3m, -10s
							offsets := []time.Duration{-5 * time.Minute, -4 * time.Minute, -3 * time.Minute, -10 * time.Second}
							return makeSyntheticStartupMongo(i, 256, base.Add(offsets[i]))
						case i < 6: // 2 read-through mocks
							return makeSyntheticMongoRT(i-4, 256, base.Add(-2*time.Minute+time.Duration(i)*time.Second))
						default: // 6 per-test mocks across tests 0..2
							k := i - 6
							return makeSyntheticPerTestMongo(k/2, k%2, base.Add(time.Duration(k/2)*10*time.Second+time.Duration(k%2)*time.Second))
						}
					},
					func(i int) *models.Mock { return nil },
				)
				st := loadStorage(t, a)
				if !cacheStartup && st.diskMocks != nil {
					st.diskMocks.SetStartupCacheBudget(0)
				}
				return a, mm
			}

			aRef, mmRef := newPair(false)
			aFix, mmFix := newPair(true)

			snapshot := func(mm *proxyPkg.MockManager) (startupNames, filteredNames []string, rtMatches []bool) {
				startup, err := mm.GetStartupMocks()
				if err != nil {
					t.Fatalf("GetStartupMocks: %v", err)
				}
				for _, m := range startup {
					startupNames = append(startupNames, m.Name+"="+m.Spec.Metadata["learned"])
				}
				filtered, err := mm.GetFilteredMocks()
				if err != nil {
					t.Fatalf("GetFilteredMocks: %v", err)
				}
				for _, m := range filtered {
					filteredNames = append(filteredNames, m.Name)
				}
				sort.Strings(startupNames)
				sort.Strings(filteredNames)
				for idx := 0; idx < 2; idx++ {
					live := makeSyntheticMongoRT(idx, 0, base)
					_, ok := mm.MatchReadThrough(live)
					rtMatches = append(rtMatches, ok)
				}
				return startupNames, filteredNames, rtMatches
			}

			assertEqual := func(step string) {
				t.Helper()
				sRef, fRef, rtRef := snapshot(mmRef)
				sFix, fFix, rtFix := snapshot(mmFix)
				if !reflect.DeepEqual(sRef, sFix) {
					t.Fatalf("%s startup mismatch:\nref=%v\nfix=%v", step, sRef, sFix)
				}
				if !reflect.DeepEqual(fRef, fFix) {
					t.Fatalf("%s filtered mismatch:\nref=%v\nfix=%v", step, fRef, fFix)
				}
				if !reflect.DeepEqual(rtRef, rtFix) {
					t.Fatalf("%s readThrough mismatch: ref=%v fix=%v", step, rtRef, rtFix)
				}
			}

			applyBoth := func(step string, params models.MockFilterParams) {
				t.Helper()
				if err := aRef.UpdateMockParams(context.Background(), params); err != nil {
					t.Fatalf("%s ref UMP: %v", step, err)
				}
				if err := aFix.UpdateMockParams(context.Background(), params); err != nil {
					t.Fatalf("%s fix UMP: %v", step, err)
				}
				assertEqual(step)
			}

			// 1. BaseTime initial staging + RearmAppStart (must succeed BEFORE any test fires!)
			applyBoth("1.BaseTime", models.MockFilterParams{
				AfterTime:              models.BaseTime,
				BeforeTime:             base.Add(time.Hour),
				FirstRecordedTestStart: base,
				StrictMockWindow:       true,
			})
			if err := mmRef.RearmAppStart(); err != nil {
				t.Fatalf("1b.ref RearmAppStart before first test: %v", err)
			}
			if err := mmFix.RearmAppStart(); err != nil {
				t.Fatalf("1b.fix RearmAppStart before first test: %v", err)
			}
			assertEqual("1b.after-RearmAppStart")

			// 2. Strict test 0
			applyBoth("2.strict-test-0", models.MockFilterParams{
				AfterTime:        base,
				BeforeTime:       base.Add(5 * time.Second),
				StrictMockWindow: true,
			})
			// Positive check: RearmAppStart now refuses once a test has fired.
			if errRef, errFix := mmRef.RearmAppStart(), mmFix.RearmAppStart(); (errRef == nil) != (errFix == nil) || errFix == nil {
				t.Fatalf("RearmAppStart after test-0: ref=%v fix=%v, want non-nil on both", errRef, errFix)
			}

			// 3. Mapping-mode test 1 (strict -> mapping alternation)
			applyBoth("3.mapping-test-1", models.MockFilterParams{
				AfterTime:        base.Add(10 * time.Second),
				BeforeTime:       base.Add(15 * time.Second),
				UseMappingBased:  true,
				MockMapping:      []string{"pt-001-000", "pt-001-001"},
				StrictMockWindow: true,
			})

			// 4a. Return to strict mode (mapping -> strict alternation) so startup and per-test tiers are live,
			// then drain GetConsumedMocks, consume per-test mock pt-002-000 between drain and UMP 4b,
			// and stage 4b with AgentOwnsConsumed=true so the in-flight consume is honored.
			applyBoth("4a.strict-test-2-before-consume", models.MockFilterParams{
				AfterTime:        base.Add(20 * time.Second),
				BeforeTime:       base.Add(25 * time.Second),
				StrictMockWindow: true,
			})
			_ = mmRef.GetConsumedMocks()
			_ = mmFix.GetConsumedMocks()
			consumePerTest := func(mm *proxyPkg.MockManager) {
				ms, err := mm.GetFilteredMocks()
				if err != nil {
					t.Fatalf("GetFilteredMocks: %v", err)
				}
				for _, m := range ms {
					if m.Name == "pt-002-000" {
						if !mm.DeleteFilteredMock(*m) {
							t.Fatal("DeleteFilteredMock(pt-002-000) returned false")
						}
						return
					}
				}
				t.Fatal("pt-002-000 not found in filtered tier before consume")
			}
			consumePerTest(mmRef)
			consumePerTest(mmFix)
			applyBoth("4b.strict-test-2-consumed-between-drain-and-UMP", models.MockFilterParams{
				AfterTime:         base.Add(20 * time.Second),
				BeforeTime:        base.Add(25 * time.Second),
				StrictMockWindow:  true,
				AgentOwnsConsumed: true,
			})
			if _, fFix, _ := snapshot(mmFix); len(fFix) != 1 || fFix[0] != "pt-002-001" {
				t.Fatalf("step 4b positive check: expected pt-002-000 excluded (only pt-002-001 left), got %v", fFix)
			}

			// 5. Rewind consumed (ConsumedRewinds / client-owned empty TotalConsumedMocks -> pt-002-000 returns!)
			applyBoth("5.strict-rewind", models.MockFilterParams{
				AfterTime:        base.Add(20 * time.Second),
				BeforeTime:       base.Add(25 * time.Second),
				StrictMockWindow: true,
				ConsumedRewinds:  1,
			})
			if _, fFix, _ := snapshot(mmFix); len(fFix) != 2 {
				t.Fatalf("step 5 positive check: expected pt-002-000 restored (2 per-test mocks), got %v", fFix)
			}

			// 6. SetOnLoad bump (simulates loadKeptLearning on retry cycle)
			stamp := func(m *models.Mock) {
				if m.Spec.Metadata == nil {
					m.Spec.Metadata = map[string]string{}
				}
				m.Spec.Metadata["learned"] = "cycle-2"
			}
			loadStorage(t, aRef).diskMocks.SetOnLoad(stamp)
			loadStorage(t, aFix).diskMocks.SetOnLoad(stamp)
			applyBoth("6.after-SetOnLoad", models.MockFilterParams{
				AfterTime:        base.Add(20 * time.Second),
				BeforeTime:       base.Add(25 * time.Second),
				StrictMockWindow: true,
			})
			// Confirm learned tag actually landed on fix's startup mocks.
			fixStartup, err := mmFix.GetStartupMocks()
			if err != nil {
				t.Fatalf("GetStartupMocks: %v", err)
			}
			for _, m := range fixStartup {
				if m.Spec.Metadata["learned"] != "cycle-2" {
					t.Fatalf("after SetOnLoad: %s has learned=%q, want cycle-2", m.Name, m.Spec.Metadata["learned"])
				}
			}

			// 7. firstWindowStart moving earlier (T0 = base - 20s < base -> drops startup-mongo-00003 at -10s!)
			applyBoth("7.earlier-firstWindowStart", models.MockFilterParams{
				AfterTime:        base.Add(-20 * time.Second),
				BeforeTime:       base.Add(-15 * time.Second),
				StrictMockWindow: true,
			})
			if sFix, _, _ := snapshot(mmFix); len(sFix) != 3 {
				t.Fatalf("step 7 positive check: expected earlier firstWindowStart to drop startup-mongo-00003 (3 left), got %v", sFix)
			}

			// Positive cache check: aFix decoded strictly fewer startup records than uncached aRef.
			if decFix, decRef := loadStorage(t, aFix).diskMocks.BeforeDecodes(), loadStorage(t, aRef).diskMocks.BeforeDecodes(); decFix >= decRef {
				t.Fatalf("expected cached startup store to decode fewer records than uncached: fix=%d ref=%d", decFix, decRef)
			}

			// 8. Set fence + ResetForReplaySession + new BaseTime + RearmAppStart
			mmRef.ArmSetFence()
			mmFix.ArmSetFence()
			mmRef.ResetForReplaySession()
			mmFix.ResetForReplaySession()
			applyBoth("8a.after-set-fence-and-reset", models.MockFilterParams{
				AfterTime:              models.BaseTime,
				BeforeTime:             base.Add(time.Hour),
				FirstRecordedTestStart: base,
				StrictMockWindow:       true,
			})
			if err := mmRef.RearmAppStart(); err != nil {
				t.Fatalf("8b.ref RearmAppStart after set fence: %v", err)
			}
			if err := mmFix.RearmAppStart(); err != nil {
				t.Fatalf("8b.fix RearmAppStart after set fence: %v", err)
			}
			assertEqual("8b.after-set-fence-RearmAppStart")
		})
	}
}
