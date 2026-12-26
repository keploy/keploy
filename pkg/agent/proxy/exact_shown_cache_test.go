package proxy

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

func http2DataMock(name string, at time.Duration, lifetime models.Lifetime) *models.Mock {
	mk := exactMock(name, at, lifetime)
	mk.Kind = models.HTTP2
	mk.Spec.Metadata = map[string]string{
		models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
	}
	return mk
}

func http2PhaseMock(name string, at time.Duration) *models.Mock {
	mk := configMock(name, at)
	mk.Kind = models.HTTP2
	mk.Spec.Metadata = map[string]string{
		"type":                     "config",
		models.MetadataLifetimeKey: models.MetadataLifetimeSession,
	}
	return mk
}

func grpcDataMock(name string, at time.Duration, lifetime models.Lifetime) *models.Mock {
	mk := exactMock(name, at, lifetime)
	mk.Kind = models.GRPC_EXPORT
	mk.Spec.Metadata = map[string]string{"type": "mocks"}
	return mk
}

func rangePerTestAll(mm *MockManager) ([]*models.Mock, error) {
	var out []*models.Mock
	err := mm.RangePerTestMocksInWindow(func(mk *models.Mock) bool {
		out = append(out, mk)
		return true
	})
	return out, err
}

func rangePerTestKeyed(mm *MockManager, ix *integrations.MockIndex, key string) ([]*models.Mock, error) {
	var out []*models.Mock
	err := mm.RangePerTestMocksWithKey(ix, key, func(mk *models.Mock) bool {
		out = append(out, mk)
		return true
	})
	return out, err
}

func extendedTierReads(mm *MockManager) ([]string, map[string]func() ([]*models.Mock, error)) {
	order, reads := tierReads(mm)
	byKindIdx := &integrations.MockIndex{Keys: func(mk *models.Mock) []string {
		if mk == nil {
			return nil
		}
		return []string{string(mk.Kind)}
	}}
	extra := map[string]func() ([]*models.Mock, error){
		"filtered-by-kind http2":   func() ([]*models.Mock, error) { return mm.GetFilteredMocksByKind(models.HTTP2) },
		"unfiltered-by-kind http2": func() ([]*models.Mock, error) { return mm.GetUnFilteredMocksByKind(models.HTTP2) },
		"startup-by-kind http2":    func() ([]*models.Mock, error) { return mm.GetStartupMocksByKind(models.HTTP2) },
		"filtered-by-kind grpc":    func() ([]*models.Mock, error) { return mm.GetFilteredMocksByKind(models.GRPC_EXPORT) },
		"unfiltered-by-kind grpc":  func() ([]*models.Mock, error) { return mm.GetUnFilteredMocksByKind(models.GRPC_EXPORT) },
		"startup-by-kind grpc":     func() ([]*models.Mock, error) { return mm.GetStartupMocksByKind(models.GRPC_EXPORT) },
		"range-per-test-in-window": func() ([]*models.Mock, error) { return rangePerTestAll(mm) },
		"range-per-test-keyed h2":  func() ([]*models.Mock, error) { return rangePerTestKeyed(mm, byKindIdx, string(models.HTTP2)) },
		"range-per-test-keyed grp": func() ([]*models.Mock, error) { return rangePerTestKeyed(mm, byKindIdx, string(models.GRPC_EXPORT)) },
		"shared-mocks": func() ([]*models.Mock, error) {
			pt, ses, ok := mm.SharedMocks()
			if !ok {
				return nil, nil
			}
			out := make([]*models.Mock, 0, len(pt)+1+len(ses))
			out = append(out, pt...)
			out = append(out, nil)
			out = append(out, ses...)
			return out, nil
		},
		"outside-pool http2": func() ([]*models.Mock, error) {
			pool, ahead, ok := mm.OutsideTestPool(models.HTTP2)
			if !ok {
				return nil, nil
			}
			out := make([]*models.Mock, 0, len(pool)+1+len(ahead))
			out = append(out, pool...)
			out = append(out, nil)
			out = append(out, ahead...)
			return out, nil
		},
	}
	for name, fn := range extra {
		reads[name] = fn
		order = append(order, name)
	}
	slices.Sort(order)
	return order, reads
}

// TestExactPerTestShownCache_MatchesWalkUnderRandomUsesGiveBackAndRestage
// verifies that cached per-generation startup/tier shown lists produce the
// exact same mocks in the exact same order as the full-tree walk oracle across
// random test switches, worker updates, background rules, held/replaced mocks,
// consumes (uses), give-backs (RestartExactKey, ReleaseExactTest, retries),
// and restages.
func TestExactPerTestShownCache_MatchesWalkUnderRandomUsesGiveBackAndRestage(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	if !exactViewVerify.Load() {
		t.Fatal("precondition: tests run with exactViewVerify enabled")
	}

	rng := rand.New(rand.NewSource(20261227))
	const tests, perTest = 6, 4
	var staged []*models.Mock
	byTest := make([][]*models.Mock, tests)
	at := time.Duration(0)
	for k := 0; k < tests; k++ {
		for j := 0; j < perTest; j++ {
			at += time.Millisecond
			var mk *models.Mock
			switch j {
			case 0:
				mk = http2DataMock(fmt.Sprintf("t%d-%d", k, j), at, models.LifetimePerTest)
			case 1:
				mk = grpcDataMock(fmt.Sprintf("t%d-%d", k, j), at, models.LifetimePerTest)
			case 2:
				mk = exactMock(fmt.Sprintf("t%d-%d", k, j), at, models.LifetimePerTest)
				mk.Kind = models.MySQL
			default:
				mk = exactMock(fmt.Sprintf("t%d-%d", k, j), at, models.LifetimePerTest)
			}
			byTest[k] = append(byTest[k], mk)
			staged = append(staged, mk)
		}
	}

	var session []*models.Mock
	for i := 0; i < 4; i++ {
		at += time.Millisecond
		session = append(session, http2PhaseMock(fmt.Sprintf("h2-cfg-%d", i), at))
	}
	for i := 0; i < 3; i++ {
		at += time.Millisecond
		session = append(session, configMock(fmt.Sprintf("cfg-%d", i), at))
	}
	poolNames := []string{"p0", "p1", "p2", "p3", "p4"}
	for i, name := range poolNames {
		at += time.Millisecond
		switch i % 3 {
		case 0:
			session = append(session, http2DataMock(name, at, models.LifetimeSession))
		case 1:
			session = append(session, grpcDataMock(name, at, models.LifetimeSession))
		default:
			session = append(session, httpCall(name, at, "/"+name))
		}
	}
	workerNames := []string{"w0", "w1", "w2", "w3"}
	for i, name := range workerNames {
		at += time.Millisecond
		switch i % 2 {
		case 0:
			session = append(session, http2DataMock(name, at, models.LifetimePerTest))
		default:
			session = append(session, grpcDataMock(name, at, models.LifetimePerTest))
		}
	}
	at += time.Second
	session = append(session, http2DataMock("teardown-h2", at, models.LifetimePerTest))
	at += time.Millisecond
	session = append(session, exactMock("teardown-http", at, models.LifetimePerTest))

	mm := stagedManager(t, staged, session)
	mm.ServeExactPool("k", poolNames)

	order, reads := extendedTierReads(mm)
	subset := func(names []string) []string {
		var out []string
		for _, n := range names {
			if rng.Intn(2) == 0 {
				out = append(out, n)
			}
		}
		return out
	}

	const steps = 600
	var uses, giveBacks, restages, bgToggles int
	bgOn := false
	for step := 0; step < steps; step++ {
		what := ""
		switch r := rng.Intn(24); {
		case r == 0:
			what = "restage"
			mm.SetMocksWithWindow(staged, session, models.BaseTime, time.Now())
			restages++
		case r == 1:
			what = "toggle-background"
			bgOn = !bgOn
			if bgOn {
				mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, workerNames)
			} else {
				mm.ServeExactBackground("", nil, nil)
			}
			bgToggles++
		case r == 2:
			what = "give-back-restart-key"
			mm.RestartExactKey("k", append(slices.Clone(poolNames), workerNames...))
			giveBacks++
		case r == 3:
			k := rng.Intn(tests)
			what = fmt.Sprintf("open-presend-and-release t%d", k)
			mm.ServeExactWorker(subset(workerNames))
			mm.ServeExactTestPreSend(fmt.Sprintf("T%d", k), byTest[k], nil, false, nil, nil)
			mm.ReleaseExactTest(fmt.Sprintf("T%d", k), time.Now().Add(time.Millisecond))
			giveBacks++
		case r <= 7:
			k := rng.Intn(tests)
			what = fmt.Sprintf("open t%d", k)
			ws := subset(workerNames)
			if rng.Intn(3) == 0 {
				mm.ServeExactWorkerReusable(ws, subset(ws))
			} else {
				mm.ServeExactWorker(ws)
			}
			owned := slices.Clone(byTest[k])
			// Occasionally overlap a worker mock as the test's own held mock,
			// or mark a derived mock replacing a worker/pool mock.
			if rng.Intn(4) == 0 {
				owned = append(owned, http2DataMock("w0", time.Millisecond, models.LifetimePerTest))
			}
			if rng.Intn(4) == 0 {
				derived := http2DataMock(fmt.Sprintf("derived-%d", k), 2*time.Millisecond, models.LifetimePerTest)
				derived.Spec.Authored = &models.Authored{How: models.AuthoredDerived, Source: "t0/w1"}
				owned = append(owned, derived)
			}
			mm.ServeExactTest(fmt.Sprintf("T%d", k), owned)
		case r <= 10:
			what = "pool-view"
			var ahead, trailing []*models.Mock
			if rng.Intn(2) == 0 {
				ahead = byTest[rng.Intn(tests)][:1+rng.Intn(perTest)]
			}
			if rng.Intn(3) == 0 {
				trailing = byTest[rng.Intn(tests)][:1]
			}
			p := subset(append(slices.Clone(poolNames), "teardown-h2", "teardown-http"))
			mm.ServeExactPoolWithTrailing("k", p, ahead, trailing)
		default:
			var shown []*models.Mock
			for _, name := range []string{"filtered-by-kind http2", "filtered-by-kind grpc", "unfiltered-by-kind http2", "startup-by-kind http2", "filtered"} {
				for _, mk := range freshMocks(t, reads[name]) {
					if mk != nil {
						shown = append(shown, mk)
					}
				}
			}
			if len(shown) == 0 {
				what = "nothing-to-use"
				break
			}
			mk := shown[rng.Intn(len(shown))]
			var ok bool
			switch rng.Intn(4) {
			case 0:
				what = "delete-filtered " + mk.Name
				ok = mm.DeleteFilteredMock(*mk)
			case 1:
				what = "delete-unfiltered " + mk.Name
				ok = mm.DeleteUnFilteredMock(*mk)
			case 2:
				what = "delete-startup " + mk.Name
				ok = mm.DeleteStartupMock(*mk)
			default:
				what = "re-stamp " + mk.Name
				re := mk.ShallowCopy()
				re.TestModeInfo.SortOrder++
				ok = mm.UpdateUnFilteredMock(mk, re)
			}
			if ok {
				uses++
			}
		}

		for _, r := range order {
			want := walkedRead(t, reads[r])
			got := freshMocks(t, reads[r])
			if !sameMocks(got, want) {
				t.Fatalf("step %d (%s): read %q got %v; walked oracle gave %v",
					step, what, r, verifyNames(got), verifyNames(want))
			}
		}
	}

	if uses == 0 || giveBacks == 0 || restages == 0 || bgToggles == 0 {
		t.Fatalf("insufficient coverage: uses=%d giveBacks=%d restages=%d bgToggles=%d",
			uses, giveBacks, restages, bgToggles)
	}
	t.Logf("verified %d random steps: uses=%d giveBacks=%d restages=%d bgToggles=%d",
		steps, uses, giveBacks, restages, bgToggles)
}

// TestExactPerTestShownCache_TestToTestAt10000 pins the test-to-test read cost
// at 10,000 recordings staged in the startup tree (with worker + protocol-phase
// + background pool recordings) to <= 1 ms per test without rebuilding the
// per-generation shown lists across test views.
func TestExactPerTestShownCache_TestToTestAt10000(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")

	const (
		totalStartup = 10000
		numTests     = 40
	)

	// Build 10,000 startup recordings: a realistic mix of HTTP/2 and gRPC
	// data-plane worker/pool mocks and protocol-phase mocks.
	at := time.Duration(0)
	var session, perTest []*models.Mock
	var workerNames, poolNames []string
	ownedByTest := make([][]*models.Mock, numTests)

	for i := 0; i < totalStartup; i++ {
		at += time.Microsecond * 100
		name := fmt.Sprintf("rec-%05d", i)
		switch i % 4 {
		case 0:
			mk := http2DataMock(name, at, models.LifetimePerTest)
			session = append(session, mk)
			workerNames = append(workerNames, name)
		case 1:
			mk := http2PhaseMock(name, at)
			session = append(session, mk)
		case 2:
			mk := grpcDataMock(name, at, models.LifetimeSession)
			session = append(session, mk)
			poolNames = append(poolNames, name)
		default:
			mk := http2DataMock(name, at, models.LifetimeSession)
			session = append(session, mk)
			poolNames = append(poolNames, name)
		}
	}
	for k := 0; k < numTests; k++ {
		at += time.Millisecond
		mk := http2DataMock(fmt.Sprintf("own-%03d", k), at, models.LifetimePerTest)
		ownedByTest[k] = []*models.Mock{mk}
		perTest = append(perTest, mk)
	}

	mm := stagedManager(t, perTest, session)
	mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, workerNames)
	mm.ServeExactWorker(workerNames)
	mm.ServeExactPool("k", poolNames)

	// Warm test 0 with verify mode on first to prove exact equivalence.
	mm.ServeExactTest("T0", ownedByTest[0])
	for _, fn := range []func() ([]*models.Mock, error){
		func() ([]*models.Mock, error) { return mm.GetFilteredMocksByKind(models.HTTP2) },
		func() ([]*models.Mock, error) { return mm.GetUnFilteredMocksByKind(models.HTTP2) },
		func() ([]*models.Mock, error) { return mm.GetStartupMocksByKind(models.HTTP2) },
		func() ([]*models.Mock, error) { return mm.GetFilteredMocksByKind(models.GRPC_EXPORT) },
	} {
		want := walkedRead(t, fn)
		got := freshMocks(t, fn)
		if !sameMocks(got, want) {
			t.Fatalf("warm T0 mismatch: got %d mocks, want %d mocks", len(got), len(want))
		}
	}

	// Disable test-only exactViewVerify for production-equivalent timing.
	prevVerify := exactViewVerify.Swap(false)
	defer exactViewVerify.Store(prevVerify)

	// Warm test 1 once so tree-generation caches are hot before measuring
	// steady-state test-to-test transitions.
	mm.ServeExactTest("T1", ownedByTest[1])
	freshMocks(t, func() ([]*models.Mock, error) { return mm.GetFilteredMocksByKind(models.HTTP2) })
	freshMocks(t, func() ([]*models.Mock, error) { return mm.GetFilteredMocksByKind(models.GRPC_EXPORT) })

	buildsBefore := shownBuilds.Load()
	start := time.Now()
	for k := 2; k < numTests; k++ {
		mm.ServeExactTest(fmt.Sprintf("T%d", k), ownedByTest[k])
		gotH2 := freshMocks(t, func() ([]*models.Mock, error) { return mm.GetFilteredMocksByKind(models.HTTP2) })
		if len(gotH2) == 0 {
			t.Fatalf("T%d: expected HTTP/2 mocks", k)
		}
		gotGRPC := freshMocks(t, func() ([]*models.Mock, error) { return mm.GetFilteredMocksByKind(models.GRPC_EXPORT) })
		if gotGRPC == nil && len(workerNames) == 0 {
			t.Fatalf("unexpected nil")
		}
	}
	elapsed := time.Since(start)
	buildsDelta := shownBuilds.Load() - buildsBefore
	perTestDur := elapsed / time.Duration(numTests-2)
	t.Logf("N=%d test-to-test (HTTP2+gRPC GetFilteredMocksByKind): avg=%v/test total=%v buildsDelta=%d",
		totalStartup, perTestDur, elapsed, buildsDelta)

	if buildsDelta != 0 {
		t.Fatalf("test-to-test rebuilt per-view shown %d times at unchanged tree generation; want 0", buildsDelta)
	}
	if !raceOn && perTestDur > time.Millisecond {
		t.Fatalf("test-to-test latency at N=%d is %v (> 1ms bar)", totalStartup, perTestDur)
	}

	// Also verify progressive pause growth (10 pauses x 1,200 = 12,000 gap
	// recordings, with unchanged ServeExactWorker dedup, keyed per-test reads,
	// between-tests reads, and per-test reads staying <= 1ms on Test 10).
	t.Run("progressive_12000_pauses_test1_vs_test10", func(t *testing.T) {
		const pauses, perPause = 10, 1200
		atP := time.Duration(0)
		var sesP, ptP []*models.Mock
		allWorkers := make([]string, 0, pauses*perPause)
		ownP := make([][]*models.Mock, pauses)
		for p := 0; p < pauses; p++ {
			for j := 0; j < perPause; j++ {
				atP += time.Microsecond * 50
				name := fmt.Sprintf("gap-p%02d-%04d", p, j)
				mk := grpcDataMock(name, atP, models.LifetimePerTest)
				sesP = append(sesP, mk)
				allWorkers = append(allWorkers, name)
			}
			atP += time.Millisecond
			own := grpcDataMock(fmt.Sprintf("own-p%02d", p), atP, models.LifetimePerTest)
			ownP[p] = []*models.Mock{own}
			ptP = append(ptP, own)
		}
		mmP := stagedManager(t, ptP, sesP)
		mmP.ServeExactPool("k", nil)
		nameIdx := &integrations.MockIndex{Keys: func(mk *models.Mock) []string {
			if mk == nil {
				return nil
			}
			return []string{mk.Name}
		}}

		var test1Dur, test10Dur, keyed10Dur, between10Dur time.Duration
		for p := 0; p < pauses; p++ {
			ws := allWorkers[:(p+1)*perPause]
			mmP.ServeExactWorker(ws)
			mmP.ServeExactTest(fmt.Sprintf("P%d", p), ownP[p])
			// Warm once for the new worker set, then measure steady reads in
			// this test (plus unchanged worker re-install on a sibling test).
			freshMocks(t, func() ([]*models.Mock, error) { return mmP.GetFilteredMocksByKind(models.GRPC_EXPORT) })
			freshMocks(t, func() ([]*models.Mock, error) { return mmP.GetUnFilteredMocksByKind(models.GRPC_EXPORT) })
			_, _ = rangePerTestKeyed(mmP, nameIdx, fmt.Sprintf("gap-p%02d-0000", p))

			tStart := time.Now()
			mmP.ServeExactWorker(ws) // same worker list -> pointer reused
			mmP.ServeExactTest(fmt.Sprintf("P%d-b", p), ownP[p])
			_ = freshMocks(t, func() ([]*models.Mock, error) { return mmP.GetFilteredMocksByKind(models.GRPC_EXPORT) })
			_ = freshMocks(t, func() ([]*models.Mock, error) { return mmP.GetUnFilteredMocksByKind(models.GRPC_EXPORT) })
			d := time.Since(tStart)
			if p == 0 {
				test1Dur = d
			}
			if p == pauses-1 {
				test10Dur = d
				kStart := time.Now()
				gotKeyed, err := rangePerTestKeyed(mmP, nameIdx, fmt.Sprintf("gap-p%02d-0000", p))
				if err != nil || len(gotKeyed) != 1 {
					t.Fatalf("keyed lookup got %d mocks (err=%v); want 1", len(gotKeyed), err)
				}
				keyed10Dur = time.Since(kStart)

				mmP.ServeExactPool("k", nil)
				freshMocks(t, func() ([]*models.Mock, error) { return mmP.GetFilteredMocksByKind(models.GRPC_EXPORT) })
				bStart := time.Now()
				_ = freshMocks(t, func() ([]*models.Mock, error) { return mmP.GetFilteredMocksByKind(models.GRPC_EXPORT) })
				between10Dur = time.Since(bStart)
			}
		}
		t.Logf("12,000 progressive pauses: test1=%v test10=%v keyed10=%v between10=%v",
			test1Dur, test10Dur, keyed10Dur, between10Dur)
		if !raceOn && test10Dur > time.Millisecond {
			t.Fatalf("test 10 latency at 12,000 = %v (> 1ms bar; test1=%v)", test10Dur, test1Dur)
		}
		if !raceOn && keyed10Dur > time.Millisecond {
			t.Fatalf("keyed lookup latency at 12,000 = %v (> 1ms bar)", keyed10Dur)
		}
		if !raceOn && between10Dur > time.Millisecond {
			t.Fatalf("between-tests latency at 12,000 = %v (> 1ms bar)", between10Dur)
		}
		// Verify superseded worker scopes are evicted from TreeDb.sharedShown
		// so progressive pause growth never pins older reachedWorker snapshots.
		st := mmP.startupTree()
		st.mu.RLock()
		retained := len(st.sharedShown)
		st.mu.RUnlock()
		if retained > 4 {
			t.Fatalf("startupTree.sharedShown retained %d entries after %d worker updates; want <= 4", retained, pauses)
		}
	})
}

func TestSameWorkerSet_RejectsDuplicateShortList(t *testing.T) {
	order := map[string]int{"a": 0, "b": 1}
	prev := map[string]struct{}{"a": {}, "b": {}}
	if sameWorkerSetStore(prev, []string{"a", "a"}, order, 2) {
		t.Fatal("sameWorkerSetStore matched duplicate [a, a] against {a, b}")
	}
	if !sameWorkerSetStore(prev, []string{"a", "b", "a"}, order, 2) {
		t.Fatal("sameWorkerSetStore rejected [a, b, a] against {a, b}")
	}
}
