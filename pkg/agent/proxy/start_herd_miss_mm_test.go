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
			miss, err := integrations.RunStartHerdMiss(context.Background(), mm, integrations.StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, func(context.Context) (bool, error) {
				probes.Add(1)
				time.Sleep(10 * time.Millisecond)
				return false, nil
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

	// Phase move into test-0 -> must NOT reuse app-start miss.
	mm.ServeExactTest("test-0", []*models.Mock{mTest0})
	missInTest, err := integrations.RunStartHerdMiss(context.Background(), mm, integrations.StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, func(context.Context) (bool, error) {
		probes.Add(1)
		return false, nil
	})
	if err != nil || !missInTest || probes.Load() != 2 {
		t.Fatalf("test-0 phase must re-probe: miss=%v err=%v probes=%d", missInTest, err, probes.Load())
	}

	// Phase move to gap pause 1 -> must NOT reuse test-0 or app-start miss.
	mm.ServeExactPoolWithTrailing("p1", []string{mStartup.Name}, nil, nil)
	missInGap, err := integrations.RunStartHerdMiss(context.Background(), mm, integrations.StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, func(context.Context) (bool, error) {
		probes.Add(1)
		return false, nil
	})
	if err != nil || !missInGap || probes.Load() != 3 {
		t.Fatalf("pause-1 gap phase must re-probe: miss=%v err=%v probes=%d", missInGap, err, probes.Load())
	}

	// Load next set via SetMocksWithWindow -> WhenRestaged empties cache and next call sees new recording.
	mm.SetMocksWithWindow([]*models.Mock{mTest0}, []*models.Mock{mStartup}, models.BaseTime, base.Add(2*time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{mStartup.Name})
	missNextSet, err := integrations.RunStartHerdMiss(context.Background(), mm, integrations.StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, func(context.Context) (bool, error) {
		probes.Add(1)
		return true, nil
	})
	if err != nil || missNextSet || probes.Load() != 4 {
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
// When ExactMatching(db) is false (for example after a PII-masked answer sets
// piiMaskedServed on the test's exactView), calls with key "relaxed-hit" also
// match a fallback recording "m-t0-relax" just like HTTP's released flow.
func runRealStoreMatch(db integrations.MockMemDb, reqKey string) (mockName string, matched bool) {
	exact := integrations.ExactMatching(db)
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
		if mk == reqKey || (!exact && reqKey == "relaxed-hit" && mk == "relaxed-target") {
			if db.DeleteFilteredMock(*m) {
				return m.Name, true
			}
		}
	}
	return "", false
}

// TestStartHerdMiss_RealMockManager_FastPathEqualsFullPath_SeededDifferential
// runs 260 deterministic seeded calls across two identical real MockManagers
// (one using RunStartHerdMiss, one running direct full-path matching) over
// startup, test-0 with a real PII-masked answer flipping ExactMatchingSuppressed,
// gap pause 1, test-1 with A/A/B recordings, held views (HoldToRound), and next
// set restaging, asserting 100% parity on matched mock name, miss verdict, and
// consumed set at every single step.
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
			func(context.Context) (bool, error) {
				fastProbes++
				n, ok := runRealStoreMatch(dbFast, reqKey)
				fastName, fastMatched = n, ok
				return ok, nil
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

	// 1) Explicit regression scenario: inside test-0, "relaxed-hit" misses and
	// caches its miss while exact matching is active; then "t0-pii" serves a
	// PII-masked recording flipping ExactMatchingSuppressed() from false->true;
	// then "relaxed-hit" runs again and MUST NOT get the stale cached miss.
	mmFull.ServeExactTest("test-0", t0Full)
	mmFast.ServeExactTest("test-0", t0Fast)
	step("t0-before-pii-miss-1", "relaxed-hit", false)
	step("t0-before-pii-miss-2", "relaxed-hit", true)
	if mmFast.ExactMatchingSuppressed() {
		t.Fatalf("expected ExactMatchingSuppressed=false before masked answer")
	}
	step("t0-serve-pii-masked", "t0-pii", false)
	if !mmFast.ExactMatchingSuppressed() || !mmFull.ExactMatchingSuppressed() {
		t.Fatalf("expected ExactMatchingSuppressed=true after serving PII-masked mock (fast=%v full=%v)",
			mmFast.ExactMatchingSuppressed(), mmFull.ExactMatchingSuppressed())
	}
	step("t0-after-pii-must-match-relaxed", "relaxed-hit", false)
	if usedFast["m-t0-relax"] != 1 {
		t.Fatalf("expected m-t0-relax to be served after ExactMatchingSuppressed flipped true, usedFast=%v", usedFast)
	}

	// 2) Explicit A, A, B row (d1, d1, d2 recorded once each): d1 hits, second d1
	// misses (never steals d2), d2 hits.
	step("aab-d1-first", "d1", false)
	step("aab-d1-second-misses", "d1", false)
	step("aab-d2-hits", "d2", false)

	// 3) Seeded deterministic differential walk across startup, test-0, gap,
	// test-1, and a restaged next set (250 seeded operations).
	rngState := uint64(0x20261227a5a5c3c3)
	nextRand := func(n int) int {
		rngState ^= rngState << 13
		rngState ^= rngState >> 7
		rngState ^= rngState << 17
		return int(rngState % uint64(n))
	}
	keys := []string{"start-a", "start-b", "gap-c", "t1-a", "t1-b", "absent-1", "absent-2", "absent-3", "absent-4"}
	poolNames := []string{poolFull[0].Name, poolFull[1].Name, poolFull[2].Name}

	mmFull.ServeExactPool(models.PoolKeyNone, poolNames)
	mmFast.ServeExactPool(models.PoolKeyNone, poolNames)

	for i := 0; i < 250; i++ {
		switch i {
		case 60:
			mmFull.ServeExactTest("test-1", t1Full)
			mmFast.ServeExactTest("test-1", t1Fast)
		case 120:
			mmFull.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)
			mmFast.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)
		case 180:
			// Restage next set cleanly on both stores.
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
	// Sanity-check deterministic sorted used keys match.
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
	hasSharedOp := func(db integrations.MockMemDb) (bool, error) {
		startup, err := db.GetStartupMocks()
		if err != nil {
			return false, err
		}
		filtered, err := db.GetPerTestMocksInWindow()
		if err != nil {
			return false, err
		}
		for _, m := range append(startup, filtered...) {
			if m != nil && m.Spec.Metadata["req_key"] == "shared-op" {
				return true, nil
			}
		}
		return false, nil
	}
	var probesA, probesB atomic.Int32
	missA, errA := integrations.RunStartHerdMiss(context.Background(), workerA, key, func(context.Context) (bool, error) {
		probesA.Add(1)
		return hasSharedOp(workerA)
	})
	if errA != nil || !missA || probesA.Load() != 1 {
		t.Fatalf("workerA expected miss with 1 probe, got miss=%v err=%v probes=%d", missA, errA, probesA.Load())
	}

	missB, errB := integrations.RunStartHerdMiss(context.Background(), workerB, key, func(context.Context) (bool, error) {
		probesB.Add(1)
		return hasSharedOp(workerB)
	})
	if errB != nil || missB || probesB.Load() != 1 {
		t.Fatalf("workerB was poisoned by workerA's miss! miss=%v err=%v probes=%d", missB, errB, probesB.Load())
	}
}
