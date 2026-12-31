package proxy

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestStartHerdMiss_WithRealMockManager_LoadPhaseGiveBackAndNextSet(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)

	mStartup := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.Mongo,
		Name:    "m-start-1",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(1 * time.Second),
			ResTimestampMock: base.Add(1*time.Second + time.Millisecond),
			Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimeSession},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
	mTest0 := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.Mongo,
		Name:    "m-t0-1",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(12 * time.Second),
			ResTimestampMock: base.Add(12*time.Second + time.Millisecond),
			Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
	}
	mm.SetMocksWithWindow([]*models.Mock{mTest0}, []*models.Mock{mStartup}, models.BaseTime, base.Add(time.Hour))
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
	})
	mm.ServeExactPool(models.PoolKeyNone, []string{mStartup.Name})

	shape := "cmd=find|db=app|user=u1|coll=absent"
	var probes atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	const callers = 200
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			miss, err := integrations.RunStartHerdMiss(context.Background(), mm, integrations.StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, func(context.Context) (integrations.StartHerdProbeResult, error) {
				probes.Add(1)
				time.Sleep(10 * time.Millisecond)
				return integrations.StartHerdNothingThere, nil
			})
			if err != nil {
				errs <- err
				return
			}
			if !miss {
				errs <- context.DeadlineExceeded
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("200-caller real MockManager miss failed: %v", err)
	}
	if got := probes.Load(); got != 1 {
		t.Fatalf("200 equal callers on real MockManager must probe ONCE, got %d", got)
	}

	// Phase move into test-0 -> NO sharing inside a test (2 direct probes).
	mm.ServeExactTest("test-0", []*models.Mock{mTest0})
	for i := 0; i < 2; i++ {
		missInTest, err := integrations.RunStartHerdMiss(context.Background(), mm, integrations.StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, func(context.Context) (integrations.StartHerdProbeResult, error) {
			probes.Add(1)
			return integrations.StartHerdNothingThere, nil
		})
		if err != nil || !missInTest {
			t.Fatalf("test-0 phase call %d failed: miss=%v err=%v", i, missInTest, err)
		}
	}
	if got := probes.Load(); got != 3 {
		t.Fatalf("test-0 must never share (want 3 total probes), got %d", got)
	}

	// Phase move to gap pause 1 -> must NOT reuse app-start miss; coalesces within pause 1.
	mm.ServeExactPoolWithTrailing("p1", []string{mStartup.Name}, nil, nil)
	for i := 0; i < 2; i++ {
		missInGap, err := integrations.RunStartHerdMiss(context.Background(), mm, integrations.StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, func(context.Context) (integrations.StartHerdProbeResult, error) {
			probes.Add(1)
			return integrations.StartHerdNothingThere, nil
		})
		if err != nil || !missInGap {
			t.Fatalf("pause-1 gap phase call %d failed: miss=%v err=%v", i, missInGap, err)
		}
	}
	if got := probes.Load(); got != 4 {
		t.Fatalf("pause-1 gap phase must probe once then hit cache (want 4 total), got %d", got)
	}

	// Load next set via SetMocksWithWindow -> WhenRestaged empties cache and next call sees new recording.
	mm.SetMocksWithWindow([]*models.Mock{mTest0}, []*models.Mock{mStartup}, models.BaseTime, base.Add(2*time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{mStartup.Name})
	missNextSet, err := integrations.RunStartHerdMiss(context.Background(), mm, integrations.StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, func(context.Context) (integrations.StartHerdProbeResult, error) {
		probes.Add(1)
		return integrations.StartHerdFound, nil
	})
	if err != nil || missNextSet || probes.Load() != 5 {
		t.Fatalf("next set must empty cache and find newly loaded recording: miss=%v err=%v probes=%d", missNextSet, err, probes.Load())
	}
}

func makeStartHerdTestMock(name string, ts time.Time, lifetime models.Lifetime, reqKey string, pii bool) *models.Mock {
	meta := map[string]string{
		"req_key": reqKey,
	}
	if lifetime == models.LifetimePerTest {
		meta[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
	} else {
		meta[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
	}
	if pii {
		meta[models.PIIFieldsMetadataKey] = "email"
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    name,
		Spec: models.MockSpec{
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			Metadata:         meta,
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:   lifetime,
			IsFiltered: lifetime == models.LifetimePerTest,
		},
	}
}

// runRealStoreMatch performs a real full-path read and consume against db.
// When DeliveredPIIMaskedFakes(db) is non-nil (after a masked answer is served
// inside the open test while exact matching stays armed), calls with key
// "relaxed-hit" match the open test's own unused fallback recording "m-t0-relax".
func runRealStoreMatch(db integrations.MockMemDb, reqKey string) (mockName string, matched bool) {
	hasDeliveredFakes := integrations.DeliveredPIIMaskedFakes(db) != nil
	if integrations.OutsideTestView(db) {
		startup, err := db.GetStartupMocks()
		if err != nil {
			return "", false
		}
		sess, err := db.GetSessionScopedMocks()
		if err != nil {
			return "", false
		}
		mocks := append(append([]*models.Mock{}, startup...), sess...)
		for _, m := range mocks {
			if m == nil {
				continue
			}
			if m.Spec.Metadata["req_key"] == reqKey {
				if db.DeleteUnFilteredMock(*m) {
					return m.Name, true
				}
			}
		}
		return "", false
	}

	mocks, err := db.GetPerTestMocksInWindow()
	if err != nil {
		return "", false
	}
	for _, m := range mocks {
		if m == nil {
			continue
		}
		mk := m.Spec.Metadata["req_key"]
		if mk == reqKey || (hasDeliveredFakes && reqKey == "relaxed-hit" && mk == "relaxed-target") {
			if db.DeleteFilteredMock(*m) {
				return m.Name, true
			}
		}
	}
	return "", false
}

// TestStartHerdMiss_RealMockManager_FastPathEqualsFullPath_SeededDifferential
// runs deterministic seeded calls across two identical real MockManagers
// (one using RunStartHerdMiss, one running direct full-path matching) starting
// in the REAL app-start phase (before ServeExactTest sets fired), then through
// test-0 (with PII-masked ExactMatchingSuppressed and A/A/B), gap pause 1,
// test-1, held views (HoldToRound), and next-set restaging, asserting 100%
// parity on matched mock name, miss verdict, and consumed set at every step.
func TestStartHerdMiss_RealMockManager_FastPathEqualsFullPath_SeededDifferential(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "test-1", Start: base.Add(25 * time.Second), End: base.Add(30 * time.Second)},
	}

	buildStore := func() (*MockManager, []*models.Mock, []*models.Mock, []*models.Mock) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		pool := []*models.Mock{
			makeStartHerdTestMock("m-start-a", base.Add(1*time.Second), models.LifetimeSession, "start-a", false),
			makeStartHerdTestMock("m-start-b", base.Add(2*time.Second), models.LifetimeSession, "start-b", false),
			makeStartHerdTestMock("m-gap-c", base.Add(18*time.Second), models.LifetimeSession, "gap-c", false),
		}
		t0 := []*models.Mock{
			makeStartHerdTestMock("m-t0-pii", base.Add(11*time.Second), models.LifetimePerTest, "t0-pii", true),
			makeStartHerdTestMock("m-t0-relax", base.Add(12*time.Second), models.LifetimePerTest, "relaxed-target", false),
			makeStartHerdTestMock("m-t0-d1", base.Add(13*time.Second), models.LifetimePerTest, "d1", false),
			makeStartHerdTestMock("m-t0-d2", base.Add(14*time.Second), models.LifetimePerTest, "d2", false),
		}
		t1 := []*models.Mock{
			makeStartHerdTestMock("m-t1-a", base.Add(26*time.Second), models.LifetimePerTest, "t1-a", false),
			makeStartHerdTestMock("m-t1-b", base.Add(27*time.Second), models.LifetimePerTest, "t1-b", false),
		}
		filtered := append(append([]*models.Mock{}, t0...), t1...)
		mm.SetMocksWithWindow(filtered, pool, models.BaseTime, base.Add(time.Hour))
		mm.SeedRecordedWindows(windows)
		poolNames := []string{pool[0].Name, pool[1].Name, pool[2].Name}
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		return mm, pool, t0, t1
	}

	mmFull, poolFull, t0Full, t1Full := buildStore()
	mmFast, _, t0Fast, t1Fast := buildStore()
	usedFull := make(map[string]int)
	usedFast := make(map[string]int)
	var fastProbes, fullCalls int

	step := func(label string, reqKey string, useHeld bool) {
		t.Helper()
		fullCalls++

		var dbFull, dbFast integrations.MockMemDb = mmFull, mmFast
		if useHeld {
			dbFull, _ = integrations.HoldToRound(mmFull, integrations.MarkCallRound(mmFull))
			dbFast, _ = integrations.HoldToRound(mmFast, integrations.MarkCallRound(mmFast))
		}

		fullName, fullMatched := runRealStoreMatch(dbFull, reqKey)
		if fullMatched {
			usedFull[fullName]++
		}

		var fastName string
		var fastMatched bool
		sharedMiss, err := integrations.RunStartHerdMiss(
			context.Background(),
			dbFast,
			integrations.StartHerdMissKey{Kind: models.HTTP, CallShape: "GET|/" + reqKey},
			func(context.Context) (integrations.StartHerdProbeResult, error) {
				fastProbes++
				n, ok := runRealStoreMatch(dbFast, reqKey)
				fastName, fastMatched = n, ok
				if ok {
					return integrations.StartHerdFound, nil
				}
				return integrations.StartHerdNothingThere, nil
			},
		)
		if err != nil {
			t.Fatalf("%s (%s): unexpected err=%v", label, reqKey, err)
		}
		if fastMatched {
			usedFast[fastName]++
		}
		if sharedMiss == fastMatched {
			t.Fatalf("%s (%s): inconsistent sharedMiss=%v fastMatched=%v", label, reqKey, sharedMiss, fastMatched)
		}
		if fullMatched != fastMatched || fullName != fastName {
			t.Fatalf("%s (%s): fast vs full mismatch: full=(%v,%q) fast=(%v,%q)", label, reqKey, fullMatched, fullName, fastMatched, fastName)
		}
		if !reflect.DeepEqual(usedFull, usedFast) {
			t.Fatalf("%s (%s): consumed sets diverged: full=%v fast=%v", label, reqKey, usedFull, usedFast)
		}
	}

	rngState := uint64(0x20261227a5a5c3c3)
	nextRand := func(n int) int {
		rngState ^= rngState << 13
		rngState ^= rngState >> 7
		rngState ^= rngState << 17
		return int(rngState % uint64(n))
	}

	// 1) REAL app-start phase BEFORE ServeExactTest("test-0") sets fired:
	// explicit A, A, B (start-a, start-a, start-b) plus 60 seeded steps.
	if mmFast.HasFirstTestFired() || mmFull.HasFirstTestFired() {
		t.Fatalf("precondition: first test must not have fired yet")
	}
	step("appstart-aab-a1", "start-a", false)
	step("appstart-aab-a2-misses", "start-a", false)
	step("appstart-aab-b1", "start-b", false)
	appStartKeys := []string{"start-a", "start-b", "absent-1", "absent-2", "absent-3", "absent-4"}
	for i := 0; i < 60; i++ {
		step(fmt.Sprintf("appstart-seed-%d", i), appStartKeys[nextRand(len(appStartKeys))], nextRand(3) == 0)
	}
	if fastProbes >= fullCalls/2 {
		t.Fatalf("expected strong coalescing in app-start phase: fastProbes=%d fullCalls=%d", fastProbes, fullCalls)
	}

	// 2) Inside test-0: masked answer populates DeliveredPIIMaskedFakes while
	// ExactMatching stays armed, and A, A, B (d1, d1, d2).
	mmFull.ServeExactTest("test-0", t0Full)
	mmFast.ServeExactTest("test-0", t0Fast)
	step("t0-before-pii-miss-1", "relaxed-hit", false)
	step("t0-before-pii-miss-2", "relaxed-hit", true)
	if integrations.DeliveredPIIMaskedFakes(mmFast) != nil {
		t.Fatalf("expected DeliveredPIIMaskedFakes=nil before masked answer")
	}
	step("t0-serve-pii-masked", "t0-pii", false)
	if mmFast.ExactMatchingSuppressed() || !mmFast.ExactMatchingArmed() || mmFull.ExactMatchingSuppressed() || !mmFull.ExactMatchingArmed() {
		t.Fatalf("masked answer must keep ExactMatchingArmed=true and ExactMatchingSuppressed=false")
	}
	if integrations.DeliveredPIIMaskedFakes(mmFast) == nil || integrations.DeliveredPIIMaskedFakes(mmFull) == nil {
		t.Fatalf("expected DeliveredPIIMaskedFakes!=nil after serving masked mock")
	}
	step("t0-after-pii-must-match-relaxed", "relaxed-hit", false)
	if usedFast["m-t0-relax"] != 1 {
		t.Fatalf("expected m-t0-relax to be served after DeliveredPIIMaskedFakes populated, usedFast=%v", usedFast)
	}
	step("aab-d1-first", "d1", false)
	step("aab-d1-second-misses", "d1", false)
	step("aab-d2-hits", "d2", false)

	// 3) Seeded walk across gap pause 1, test-1, pause 2, and a restaged next set (200 steps).
	keys := []string{"start-a", "start-b", "gap-c", "t1-a", "t1-b", "absent-1", "absent-2", "absent-3", "absent-4"}
	poolNames := []string{poolFull[0].Name, poolFull[1].Name, poolFull[2].Name}

	mmFull.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)
	mmFast.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)

	for i := 0; i < 200; i++ {
		switch i {
		case 50:
			mmFull.ServeExactTest("test-1", t1Full)
			mmFast.ServeExactTest("test-1", t1Fast)
		case 100:
			mmFull.ServeExactPoolWithTrailing("p2", poolNames, nil, nil)
			mmFast.ServeExactPoolWithTrailing("p2", poolNames, nil, nil)
		case 150:
			nextPoolFull := []*models.Mock{
				makeStartHerdTestMock("m-set2-a", base.Add(40*time.Second), models.LifetimeSession, "absent-1", false),
			}
			nextPoolFast := []*models.Mock{
				makeStartHerdTestMock("m-set2-a", base.Add(40*time.Second), models.LifetimeSession, "absent-1", false),
			}
			mmFull.SetMocksWithWindow(t1Full, nextPoolFull, models.BaseTime, base.Add(2*time.Hour))
			mmFast.SetMocksWithWindow(t1Fast, nextPoolFast, models.BaseTime, base.Add(2*time.Hour))
			mmFull.ServeExactPool(models.PoolKeyNone, []string{"m-set2-a"})
			mmFast.ServeExactPool(models.PoolKeyNone, []string{"m-set2-a"})
		}
		k := keys[nextRand(len(keys))]
		useHeld := nextRand(3) == 0
		step(fmt.Sprintf("seed-op-%d", i), k, useHeld)
	}

	if fastProbes >= fullCalls {
		t.Fatalf("expected RunStartHerdMiss to coalesce repeated misses: fastProbes=%d fullCalls=%d", fastProbes, fullCalls)
	}
	var fullNames, fastNames []string
	for k := range usedFull {
		fullNames = append(fullNames, k)
	}
	for k := range usedFast {
		fastNames = append(fastNames, k)
	}
	sort.Strings(fullNames)
	sort.Strings(fastNames)
	if !reflect.DeepEqual(fullNames, fastNames) {
		t.Fatalf("final used mock names differ: full=%v fast=%v", fullNames, fastNames)
	}
}

// TestStartHerdMiss_RealScopedWorkers_NeverCrossShare verifies that two real
// scopedMockDb worker views on the same root MockManager never share a miss
// across worker scopes.
func TestStartHerdMiss_RealScopedWorkers_NeverCrossShare(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	mWorkerA := makeStartHerdTestMock("m-wa-other", base.Add(1*time.Second), models.LifetimePerTest, "other-op", false)
	mWorkerB := makeStartHerdTestMock("m-wb-1", base.Add(2*time.Second), models.LifetimePerTest, "shared-op", false)
	mm.SetMocksWithWindow([]*models.Mock{mWorkerA, mWorkerB}, nil, models.BaseTime, base.Add(time.Hour))

	p := &Proxy{logger: zap.NewNop()}
	p.SetMappedUniverse([]string{mWorkerA.Name, mWorkerB.Name})
	p.SetWorkerScope(1001, []string{mWorkerA.Name})
	p.SetWorkerScope(1002, []string{mWorkerB.Name})

	workerA := &scopedMockDb{MockMemDb: mm, src: p, chain: []uint32{1001}}
	workerB := &scopedMockDb{MockMemDb: mm, src: p, chain: []uint32{1002}}

	key := integrations.StartHerdMissKey{Kind: models.HTTP, CallShape: "GET|/shared-op"}
	hasSharedOp := func(db integrations.MockMemDb) (integrations.StartHerdProbeResult, error) {
		startup, err := db.GetStartupMocks()
		if err != nil {
			return integrations.StartHerdNothingThereDoNotShare, err
		}
		filtered, err := db.GetPerTestMocksInWindow()
		if err != nil {
			return integrations.StartHerdNothingThereDoNotShare, err
		}
		for _, m := range append(startup, filtered...) {
			if m != nil && m.Spec.Metadata["req_key"] == "shared-op" {
				return integrations.StartHerdFound, nil
			}
		}
		return integrations.StartHerdNothingThere, nil
	}
	var probesA, probesB atomic.Int32
	missA, errA := integrations.RunStartHerdMiss(context.Background(), workerA, key, func(context.Context) (integrations.StartHerdProbeResult, error) {
		probesA.Add(1)
		return hasSharedOp(workerA)
	})
	if errA != nil || !missA || probesA.Load() != 1 {
		t.Fatalf("workerA expected miss with 1 probe, got miss=%v err=%v probes=%d", missA, errA, probesA.Load())
	}

	missB, errB := integrations.RunStartHerdMiss(context.Background(), workerB, key, func(context.Context) (integrations.StartHerdProbeResult, error) {
		probesB.Add(1)
		return hasSharedOp(workerB)
	})
	if errB != nil || missB || probesB.Load() != 1 {
		t.Fatalf("workerB must NOT share workerA's miss: got miss=%v err=%v probes=%d", missB, errB, probesB.Load())
	}
}

// TestStartHerdMiss_RealMockManager_R4Cures proves all three final-review R4
// cures on a real MockManager and real DecideOutsideChangedCall:
//   - F1: two pauses (R1 in pause 1, R2 in pause 2), two equal changed calls in
//     pause 2: call 1 ticks off R1 and returns StartHerdNothingThereDoNotShare,
//     and call 2 receives R2.
//   - F2: inside an open test (no sharing), B misses before A binds parser
//     state, A binds it, and a second equal B runs its probe and hits.
//   - F3b: 200 concurrent connections at app start while another start-up
//     consume moves StagingGenerationByKind mid-probe -> leader probes once,
//     total scans across all 200 callers <= 2.
//   - F3a: N equal recordings at app start consumed via DeleteStartupMock
//     (moving StagingGenerationByKind on each hit) -> parked waiters release in
//     parallel and overlap concurrently instead of serializing 1-by-1.
func TestStartHerdMiss_RealMockManager_R4Cures(t *testing.T) {
	t.Run("F1_real_pause_tickoff_two_pauses_second_gets_R2", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
			{TestCase: "test-1", Start: base.Add(25 * time.Second), End: base.Add(30 * time.Second)},
		}
		r1 := makeStartHerdTestMock("r1-pause1", base.Add(18*time.Second), models.LifetimeSession, "poll", false)
		r2 := makeStartHerdTestMock("r2-pause2", base.Add(35*time.Second), models.LifetimeSession, "poll", false)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(nil, []*models.Mock{r1, r2}, models.BaseTime, base.Add(time.Hour))
		mm.SeedRecordedWindows(windows)
		mm.ServeExactTest("test-0", nil)
		mm.ServeExactTest("test-1", nil)
		mm.ServeExactPoolWithTrailing("p2", []string{r1.Name, r2.Name}, nil, nil)

		cohort := []*models.Mock{r1, r2}
		used := map[string]bool{}
		req := integrations.OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:   "http:POST:/jobs/claim",
			Diffs:      []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindUUID}},
			MockOf:     func(m *models.Mock) *models.Mock { return m },
			IsUsed:     func(m *models.Mock) bool { return used[m.Name] },
			Fits:       func(*models.Mock) bool { return true },
			AnswerKind: integrations.OutsideAnswerKindHTTP,
			AnswerFields: func(m *models.Mock) map[string]any {
				return map[string]any{"job_id": m.Name}
			},
		}

		callOnce := func() *models.Mock {
			var picked *models.Mock
			_, err := integrations.RunStartHerdMiss(
				context.Background(),
				mm,
				integrations.StartHerdMissKey{Kind: models.HTTP, CallShape: "POST|/jobs/claim|worker=pod-new"},
				func(context.Context) (integrations.StartHerdProbeResult, error) {
					dec := integrations.DecideOutsideChangedCall(mm, req, cohort)
					if dec.Action == integrations.OutsidePauseServe && dec.Mock != nil {
						used[dec.Mock.Name] = true
						picked = dec.Mock
					}
					return integrations.StartHerdProbeResultFromPauseDecision(dec), nil
				},
			)
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			return picked
		}

		if got1 := callOnce(); got1 != nil {
			t.Fatalf("call 1 expected refuse+tick-off of R1, got %s", got1.Name)
		}
		got2 := callOnce()
		if got2 == nil || got2.Name != r2.Name {
			t.Fatalf("call 2 expected %s after R1 tick-off, got %v", r2.Name, got2)
		}
	})

	t.Run("F2_no_sharing_inside_test_B_A_B_second_B_hits", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		mA := makeStartHerdTestMock("m-t0-a", base.Add(11*time.Second), models.LifetimePerTest, "bind-a", false)
		mB := makeStartHerdTestMock("m-t0-b", base.Add(12*time.Second), models.LifetimePerTest, "use-b", false)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow([]*models.Mock{mA, mB}, nil, models.BaseTime, base.Add(time.Hour))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		})
		mm.ServeExactTest("test-0", []*models.Mock{mA, mB})

		var bound atomic.Bool
		keyB := integrations.StartHerdMissKey{Kind: models.HTTP, CallShape: "GET|/use-b|id=new-1"}
		probeB := func(context.Context) (integrations.StartHerdProbeResult, error) {
			if bound.Load() {
				return integrations.StartHerdFound, nil
			}
			return integrations.StartHerdNothingThere, nil
		}

		// First B arrives before A binds parser-local variable -> misses.
		miss1, err1 := integrations.RunStartHerdMiss(context.Background(), mm, keyB, probeB)
		if err1 != nil || !miss1 {
			t.Fatalf("first B expected miss, got miss=%v err=%v", miss1, err1)
		}
		// A runs and binds parser-local variable without moving any store counter.
		bound.Store(true)
		// Second B with identical bytes MUST run probe and hit (never cached inside a test).
		miss2, err2 := integrations.RunStartHerdMiss(context.Background(), mm, keyB, probeB)
		if err2 != nil || miss2 {
			t.Fatalf("second B after bind must hit (miss=false), got miss=%v err=%v", miss2, err2)
		}
	})

	t.Run("F3b_200_conns_app_start_moving_gen_scans_le_2", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		m1 := makeStartHerdTestMock("m-start-other-1", base.Add(1*time.Second), models.LifetimePerTest, "other-1", false)
		m1.Kind = models.Mongo
		m2 := makeStartHerdTestMock("m-start-other-2", base.Add(2*time.Second), models.LifetimePerTest, "other-2", false)
		m2.Kind = models.Mongo
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow([]*models.Mock{m1, m2}, nil, models.BaseTime, base.Add(time.Hour))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		})
		mm.ServeExactPool(models.PoolKeyNone, []string{m1.Name, m2.Name})
		genBefore := mm.StagingGenerationByKind(models.Mongo)

		const callers = 200
		var probes atomic.Int32
		leaderIn := make(chan struct{}, 1)
		releaseLeader := make(chan struct{})
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make(chan error, callers)
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				miss, err := integrations.RunStartHerdMiss(
					context.Background(),
					mm,
					integrations.StartHerdMissKey{Kind: models.Mongo, CallShape: "db=app|col=absent|op=find"},
					func(context.Context) (integrations.StartHerdProbeResult, error) {
						n := probes.Add(1)
						if n == 1 {
							select {
							case leaderIn <- struct{}{}:
							default:
							}
							<-releaseLeader
							// Another start-up call consumes m1 while leader 1 scans,
							// moving Mongo's StagingGenerationByKind once.
							_ = mm.DeleteStartupMock(*m1)
						} else {
							time.Sleep(10 * time.Millisecond)
						}
						return integrations.StartHerdNothingThere, nil
					},
				)
				if err != nil {
					errs <- err
					return
				}
				if !miss {
					errs <- fmt.Errorf("expected miss=true")
				}
			}()
		}
		close(start)
		<-leaderIn
		time.Sleep(15 * time.Millisecond)
		close(releaseLeader)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		if genAfter := mm.StagingGenerationByKind(models.Mongo); genAfter == genBefore {
			t.Fatalf("precondition failed: DeleteStartupMock(Mongo) did not move StagingGenerationByKind (%d)", genBefore)
		}
		if got := probes.Load(); got > 2 {
			t.Fatalf("200 connections at app start with 1 concurrent gen move must scan <= 2 times, got %d", got)
		}
	})

	t.Run("F3a_moving_gen_hit_releases_waiters_in_parallel", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		const nRecs = 8
		recs := make([]*models.Mock, nRecs)
		names := make([]string, nRecs)
		for i := 0; i < nRecs; i++ {
			recs[i] = makeStartHerdTestMock(fmt.Sprintf("m-par-%d", i), base.Add(time.Duration(i+1)*time.Millisecond), models.LifetimePerTest, "par-op", false)
			recs[i].Kind = models.Mongo
			names[i] = recs[i].Name
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(recs, nil, models.BaseTime, base.Add(time.Hour))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		})
		mm.ServeExactPool(models.PoolKeyNone, names)
		genBefore := mm.StagingGenerationByKind(models.Mongo)

		var nextIdx atomic.Int32
		var active atomic.Int32
		var maxActive atomic.Int32
		leaderIn := make(chan struct{}, 1)
		releaseLeader := make(chan struct{})
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make(chan error, nRecs)
		for i := 0; i < nRecs; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				miss, err := integrations.RunStartHerdMiss(
					context.Background(),
					mm,
					integrations.StartHerdMissKey{Kind: models.Mongo, CallShape: "db=app|col=par|op=find"},
					func(context.Context) (integrations.StartHerdProbeResult, error) {
						cur := active.Add(1)
						for {
							prev := maxActive.Load()
							if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
								break
							}
						}
						defer active.Add(-1)

						idx := int(nextIdx.Add(1)) - 1
						if idx == 0 {
							select {
							case leaderIn <- struct{}{}:
							default:
							}
							<-releaseLeader
						} else {
							time.Sleep(25 * time.Millisecond)
						}
						if idx >= 0 && idx < len(recs) {
							_ = mm.DeleteStartupMock(*recs[idx])
							return integrations.StartHerdFound, nil
						}
						return integrations.StartHerdNothingThere, nil
					},
				)
				if err != nil {
					errs <- err
					return
				}
				if miss {
					errs <- fmt.Errorf("expected hit (miss=false)")
				}
			}()
		}
		close(start)
		<-leaderIn
		time.Sleep(15 * time.Millisecond)
		close(releaseLeader)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		if genAfter := mm.StagingGenerationByKind(models.Mongo); genAfter == genBefore {
			t.Fatalf("precondition failed: DeleteStartupMock(Mongo) did not move StagingGenerationByKind (%d)", genBefore)
		}
		if got := maxActive.Load(); got < 2 {
			t.Fatalf("moving-gen hit must release parked waiters in parallel (maxActive >= 2), got %d", got)
		}
	})
}

// TestStartHerdMiss_RealMockManager_R5Cures proves the R5 cures on a real
// MockManager:
//   - Slow scan over 1s cap with 200 concurrent callers triggers leader
//     takeover (not 200 simultaneous scans), and all 200 return cleanly.
//   - Wrong / unstaged Kind (PostgresV2 when PostgresV3 is staged, or a kind
//     that departed in the next set) never shares misses.
//   - OutsidePauseRefuseEarlierUnused with empty TickedOff maps via
//     StartHerdProbeResultFromPauseDecision to DoNotShare and is never cached.
//   - Real-store claim rollbacks (OutsidePauseClaimSet.Release, failed
//     ClaimAppStartDiskMock, and failed unscoped MarkMockAsUsed) invalidate
//     cached misses cleanly outside locks.
func TestStartHerdMiss_RealMockManager_R5Cures(t *testing.T) {
	t.Run("200_conns_slow_scan_over_cap_takeover_no_thundering_herd", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		m := makeStartHerdTestMock("m-mongo-slow", base.Add(1*time.Second), models.LifetimeSession, "slow", false)
		m.Kind = models.Mongo
		mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, base.Add(time.Hour))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		})
		mm.ServeExactPool(models.PoolKeyNone, []string{m.Name})

		const callers = 200
		var probes atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make(chan error, callers)
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				miss, err := integrations.RunStartHerdMiss(
					context.Background(),
					mm,
					integrations.StartHerdMissKey{Kind: models.Mongo, CallShape: "db=shop|col=absent30k|find"},
					func(context.Context) (integrations.StartHerdProbeResult, error) {
						n := probes.Add(1)
						if n == 1 {
							time.Sleep(1150 * time.Millisecond)
						} else {
							time.Sleep(250 * time.Millisecond)
						}
						return integrations.StartHerdNothingThere, nil
					},
				)
				if err != nil {
					errs <- err
					return
				}
				if !miss {
					errs <- fmt.Errorf("expected miss=true")
				}
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		if got := probes.Load(); got < 2 || got > 3 {
			t.Fatalf("200 callers behind 620ms scan must coalesce via leader takeover (2..3 probes), got %d", got)
		}
	})

	t.Run("unstaged_and_departed_kind_never_share", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mPG := makeStartHerdTestMock("m-pg3-1", base.Add(1*time.Second), models.LifetimeSession, "pg3", false)
		mPG.Kind = models.PostgresV3
		mm.SetMocksWithWindow(nil, []*models.Mock{mPG}, models.BaseTime, base.Add(time.Hour))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		})
		mm.ServeExactPool(models.PoolKeyNone, []string{mPG.Name})

		// Wrong kind PostgresV2 (not staged) must NOT share.
		var wrongProbes atomic.Int32
		for i := 0; i < 2; i++ {
			miss, err := integrations.RunStartHerdMiss(
				context.Background(),
				mm,
				integrations.StartHerdMissKey{Kind: models.PostgresV2, CallShape: "db=shop|SELECT 1"},
				func(context.Context) (integrations.StartHerdProbeResult, error) {
					wrongProbes.Add(1)
					return integrations.StartHerdNothingThere, nil
				},
			)
			if err != nil || !miss {
				t.Fatalf("wrong-kind call %d failed: miss=%v err=%v", i, miss, err)
			}
		}
		if wrongProbes.Load() != 2 {
			t.Fatalf("unstaged PostgresV2 must never share, got %d probes", wrongProbes.Load())
		}

		// Right kind PostgresV3 coalesces cleanly.
		var rightProbes atomic.Int32
		for i := 0; i < 2; i++ {
			miss, err := integrations.RunStartHerdMiss(
				context.Background(),
				mm,
				integrations.StartHerdMissKey{Kind: models.PostgresV3, CallShape: "db=shop|SELECT 1"},
				func(context.Context) (integrations.StartHerdProbeResult, error) {
					rightProbes.Add(1)
					return integrations.StartHerdNothingThere, nil
				},
			)
			if err != nil || !miss {
				t.Fatalf("right-kind call %d failed: miss=%v err=%v", i, miss, err)
			}
		}
		if rightProbes.Load() != 1 {
			t.Fatalf("staged PostgresV3 must coalesce to 1 probe, got %d", rightProbes.Load())
		}

		// Restage Set 2 with only Mongo (PostgresV3 departed): PostgresV3 must
		// no longer share even though its monotonic counter is > 0 from Set 1.
		mMongo := makeStartHerdTestMock("m-mongo-set2", base.Add(40*time.Second), models.LifetimeSession, "m2", false)
		mMongo.Kind = models.Mongo
		mm.SetMocksWithWindow(nil, []*models.Mock{mMongo}, models.BaseTime, base.Add(2*time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{mMongo.Name})
		var departedProbes atomic.Int32
		for i := 0; i < 2; i++ {
			miss, err := integrations.RunStartHerdMiss(
				context.Background(),
				mm,
				integrations.StartHerdMissKey{Kind: models.PostgresV3, CallShape: "db=shop|SELECT 1"},
				func(context.Context) (integrations.StartHerdProbeResult, error) {
					departedProbes.Add(1)
					return integrations.StartHerdNothingThere, nil
				},
			)
			if err != nil || !miss {
				t.Fatalf("departed-kind call %d failed: miss=%v err=%v", i, miss, err)
			}
		}
		if departedProbes.Load() != 2 {
			t.Fatalf("departed PostgresV3 in Set 2 must not share, got %d probes", departedProbes.Load())
		}
	})

	t.Run("real_store_failed_claims_and_release_invalidate_cached_miss", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		m := makeStartHerdTestMock("m-claim-real", base.Add(1*time.Second), models.LifetimeSession, "claim-1", false)
		m.Kind = models.Mongo
		mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, base.Add(time.Hour))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		})
		mm.ServeExactPool(models.PoolKeyNone, []string{m.Name})

		key := integrations.StartHerdMissKey{Kind: models.Mongo, CallShape: "db=shop|col=claims|find"}
		var probes atomic.Int32

		// 1) OutsidePauseClaimSet.Release on real MockManager invalidates miss.
		type realClaimSlot struct{}
		claims := integrations.NewOutsidePauseClaimSet(realClaimSlot{})
		if !claims.TryClaim(mm, m.Name) {
			t.Fatal("expected TryClaim to succeed on real MockManager")
		}
		miss1, err1 := integrations.RunStartHerdMiss(context.Background(), mm, key, func(context.Context) (integrations.StartHerdProbeResult, error) {
			probes.Add(1)
			return integrations.StartHerdNothingThere, nil
		})
		if err1 != nil || !miss1 || probes.Load() != 1 {
			t.Fatalf("seed miss 1 failed: miss=%v err=%v probes=%d", miss1, err1, probes.Load())
		}
		claims.Release(mm, m.Name)
		miss2, err2 := integrations.RunStartHerdMiss(context.Background(), mm, key, func(context.Context) (integrations.StartHerdProbeResult, error) {
			probes.Add(1)
			return integrations.StartHerdNothingThere, nil
		})
		if err2 != nil || !miss2 || probes.Load() != 2 {
			t.Fatalf("after Release on real store, next call must re-probe (want 2), got miss=%v err=%v probes=%d", miss2, err2, probes.Load())
		}

		// 2) Failed ClaimAppStartDiskMock invalidates cached miss on real store.
		ok, _, refused := mm.claimAppStartDiskMock(m, true, mm, func(models.Mock) bool { return false })
		if ok || !refused {
			t.Fatalf("expected failed ClaimAppStartDiskMock, got ok=%v refused=%v", ok, refused)
		}
		miss3, err3 := integrations.RunStartHerdMiss(context.Background(), mm, key, func(context.Context) (integrations.StartHerdProbeResult, error) {
			probes.Add(1)
			return integrations.StartHerdFound, nil
		})
		if err3 != nil || miss3 || probes.Load() != 3 {
			t.Fatalf("after failed ClaimAppStartDiskMock, next call must re-probe and find recording: miss=%v err=%v probes=%d", miss3, err3, probes.Load())
		}

		// 3) Failed unscoped UpdateUnFilteredMock (rollback of
		// unmarkUnscopedSpent when old is absent from unfiltered tree)
		// invalidates cached miss on real store outside locks.
		unreg := models.RegisterMessageDelivery(models.Mongo, func(mk *models.Mock) bool {
			return mk != nil && mk.Name == "m-unscoped-del"
		})
		t.Cleanup(unreg)
		mmUnscoped := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmUnscoped.Close)
		mmUnscoped.SetExactMatching(true)
		mDel := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.Mongo,
			Name:    "m-unscoped-del",
			Spec: models.MockSpec{
				ReqTimestampMock: base.Add(1 * time.Second),
				ResTimestampMock: base.Add(1*time.Second + time.Millisecond),
				Metadata: map[string]string{
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
		}
		mmUnscoped.SetMocksWithWindow([]*models.Mock{mDel}, nil, models.BaseTime, base.Add(time.Hour))
		mmUnscoped.exact.scopedSuite.Store(true)
		keyUnscoped := integrations.StartHerdMissKey{Kind: models.Mongo, CallShape: "db=shop|col=unscoped|find"}
		var uProbes atomic.Int32
		uMiss1, uErr1 := integrations.RunStartHerdMiss(context.Background(), mmUnscoped, keyUnscoped, func(context.Context) (integrations.StartHerdProbeResult, error) {
			uProbes.Add(1)
			return integrations.StartHerdNothingThere, nil
		})
		if uErr1 != nil || !uMiss1 || uProbes.Load() != 1 {
			t.Fatalf("seed unscoped miss failed: miss=%v err=%v probes=%d", uMiss1, uErr1, uProbes.Load())
		}
		// mDel is in filtered, not unfiltered, so UpdateUnFilteredMock claims
		// unscoped spent, fails to update global unfiltered, rolls back
		// unmarkUnscopedSpent, and invalidates the start-herd miss cache.
		if mmUnscoped.UpdateUnFilteredMock(mDel, mDel) {
			t.Fatal("expected UpdateUnFilteredMock on filtered-only mock to fail and roll back")
		}
		uMiss2, uErr2 := integrations.RunStartHerdMiss(context.Background(), mmUnscoped, keyUnscoped, func(context.Context) (integrations.StartHerdProbeResult, error) {
			uProbes.Add(1)
			return integrations.StartHerdFound, nil
		})
		if uErr2 != nil || uMiss2 || uProbes.Load() != 2 {
			t.Fatalf("after failed unscoped UpdateUnFilteredMock rollback, next call must re-probe: miss=%v err=%v probes=%d", uMiss2, uErr2, uProbes.Load())
		}
	})
}
