package proxy

import (
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func makeSpentBgTestMock(name string, kind models.Kind, ts time.Time, sortOrder int64, id int, meta map[string]string) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    kind,
		Spec: models.MockSpec{
			Metadata:         meta,
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			SortOrder: sortOrder,
			ID:        id,
		},
	}
}

func spentBgMockNames(mocks []*models.Mock) []string {
	out := make([]string, len(mocks))
	for i, m := range mocks {
		if m != nil {
			out[i] = m.Name
		}
	}
	return out
}

func assertSameMockSlice(t *testing.T, label string, got, want []*models.Mock) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: len=%d (%v), want len=%d (%v)", label, len(got), spentBgMockNames(got), len(want), spentBgMockNames(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s: idx=%d got=%q (%p), want=%q (%p)", label, i, got[i].Name, got[i], want[i].Name, want[i])
		}
	}
}

func ensureOutsideStateForTest(v *exactView) *outsideState {
	e := v.epoch.Load()
	if st := v.outside.cur.Load(); st != nil && st.epoch == e {
		return st
	}
	st := &outsideState{epoch: e}
	v.outside.cur.Store(st)
	return st
}

// TestSpentBackgroundTo_RandomFastEqualsFullParity proves that the O(K) by-name
// fast path matches main's full stagedOfKind scan and time-only stable sort
// (invoked via the test fast-off switch) across 60 deterministic randomized
// states covering all 3 tiers (filtered, unfiltered, startup), all 6 spend maps
// (v.spent, st.spent, st.inTests, st.between, st.trailUsed, st.deliveryUsed),
// windowed true/false, startupOwned, sourcesReplaced, duplicate mock names
// across trees, protocol-phase/async exclusions, multi-kind filtering, equal
// timestamps across tiers with lower SortOrder in later tiers, and !trackByName
// fallback.
func TestSpentBackgroundTo_RandomFastEqualsFullParity(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	t.Cleanup(func() { spentBgFastPathOffForTest.Store(false) })

	logger := zap.NewNop()
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	kinds := []models.Kind{models.GENERIC, models.MySQL, models.HTTP}
	rng := rand.New(rand.NewSource(20261230))

	for trial := 0; trial < 60; trial++ {
		mm := NewMockManager(nil, nil, logger)
		mm.SetExactMatching(true)

		var filtered, unfiltered, startup []*models.Mock
		var poolNames, workerNames []string
		var allNames []string
		startupOwnedSet := make(map[string]bool)
		trailMap := make(map[string]string)

		nMocks := 18 + rng.Intn(12)
		for i := 0; i < nMocks; i++ {
			name := fmt.Sprintf("m-%02d", i)
			allNames = append(allNames, name)
			kind := kinds[rng.Intn(len(kinds))]
			// Deliberately collide timestamps across tiers and give later tiers
			// lower SortOrder values (as production restarts SortOrder per tier)
			// so tie-breaking must match main's tier -> SortOrder -> ID order.
			ts := base.Add(time.Duration(rng.Intn(4)) * time.Second)
			sortOrder := int64(rng.Intn(6))
			var meta map[string]string
			switch rng.Intn(10) {
			case 0:
				meta = map[string]string{"protocol_phase": "handshake"}
			case 1:
				meta = map[string]string{"lane": "async"}
			case 2:
				meta = map[string]string{"rule": "worker-rule:1"}
			}
			switch i % 4 {
			case 0:
				mk := makeSpentBgTestMock(name, kind, ts, sortOrder+10, i+1, meta)
				filtered = append(filtered, mk)
			case 1, 2:
				mk := makeSpentBgTestMock(name, kind, ts, sortOrder, i+1, meta)
				unfiltered = append(unfiltered, mk)
			default:
				mk := makeSpentBgTestMock(name, kind, ts, sortOrder, i+1, meta)
				startup = append(startup, mk)
			}
			// Inject a cross-tree duplicate name with different pointer/kind in some trials.
			if i == 2 && trial%3 == 0 {
				dupKind := kinds[(rng.Intn(len(kinds))+1)%len(kinds)]
				unfiltered = append(unfiltered, makeSpentBgTestMock(name, dupKind, ts.Add(time.Second), sortOrder+100, i+1000, nil))
			}

			switch rng.Intn(4) {
			case 0, 1:
				poolNames = append(poolNames, name)
			case 2:
				workerNames = append(workerNames, name)
			}
			if rng.Intn(5) == 0 {
				startupOwnedSet[name] = true
			}
			if rng.Intn(6) == 0 {
				trailMap[name] = fmt.Sprintf("trail-%d", i%3)
			}
		}

		mm.SetMocksWithWindow(filtered, unfiltered, models.BaseTime, base.Add(time.Hour))
		mm.treesMu.RLock()
		stTree := mm.startup
		mm.treesMu.RUnlock()
		stTree.enableNameIndex()
		for _, sm := range startup {
			stTree.insert(sm.TestModeInfo, sm)
		}
		mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, workerNames)
		mm.ServeExactPool("gap-rand", poolNames)

		v := mm.exactView()
		if v == nil || v.bg == nil || v.outside == nil {
			mm.Close()
			t.Fatalf("trial %d: missing exactView/bg/outside", trial)
		}
		v.bg.ownedInTest = func(_ uint64, name string) bool {
			return startupOwnedSet[name]
		}
		v.trails.Store(&trailMap)
		replaced := make(map[string]struct{})
		for _, name := range allNames {
			if rng.Intn(8) == 0 {
				replaced[name] = struct{}{}
			}
		}
		v.sourcesReplaced = replaced

		st := ensureOutsideStateForTest(v)
		// Populate all 6 spend maps randomly (including unknown/missing names).
		candPool := append(append([]string(nil), allNames...), "missing-ghost-1", "missing-ghost-2")
		for _, name := range candPool {
			if rng.Intn(4) == 0 {
				v.spent.Store(name, true)
			}
			if rng.Intn(4) == 0 {
				st.spent.Store(name, struct{}{})
				st.spentN.Add(1)
			}
			if rng.Intn(4) == 0 {
				st.inTests.Store(name, struct{}{})
				st.inTestsN.Add(1)
			}
			if rng.Intn(4) == 0 {
				st.between.Store(name, struct{}{})
				st.betweenN.Add(1)
			}
			if rng.Intn(5) == 0 {
				st.trailUsed.Store(name, struct{}{})
				st.trailUsedN.Add(1)
			}
			if rng.Intn(5) == 0 {
				st.deliveryUsed.Store(name, struct{}{})
				st.deliveryUsedN.Add(1)
			}
		}

		// Optionally disable trackByName on one tree in 1/6 of trials to exercise fallback parity.
		expectFallback := false
		if trial%6 == 5 {
			mm.treesMu.RLock()
			unfTree := mm.unfiltered
			mm.treesMu.RUnlock()
			unfTree.mu.Lock()
			unfTree.trackByName = false
			unfTree.mu.Unlock()
			expectFallback = true
		}

		for _, windowed := range []bool{false, true} {
			for _, kind := range []models.Kind{models.GENERIC, models.MySQL, models.HTTP, ""} {
				spentBgFastPathOffForTest.Store(false)
				scansBefore := spentBgFullScans.Load()
				got := mm.spentBackgroundTo(v, windowed, kind)
				scansDelta := spentBgFullScans.Load() - scansBefore
				if !expectFallback && scansDelta != 0 {
					mm.Close()
					t.Fatalf("trial %d windowed=%v kind=%q: fast path ran %d full scans, want 0", trial, windowed, kind, scansDelta)
				}

				spentBgFastPathOffForTest.Store(true)
				want := mm.spentBackgroundTo(v, windowed, kind)
				spentBgFastPathOffForTest.Store(false)

				assertSameMockSlice(t, fmt.Sprintf("trial=%d windowed=%v kind=%q fallback=%v", trial, windowed, kind, expectFallback), got, want)
			}
		}
		mm.Close()
	}
}

// TestSpentBackground_30kStaged_200ConcurrentCallers_O_K proves that at 30,000
// staged background recordings with 200 concurrent callers, SpentBackground
// performs 0 full tree scans and O(K) name lookups across K=0, K=60, and large
// K=2000 spent recordings under -race.
func TestSpentBackground_30kStaged_200ConcurrentCallers_O_K(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	t.Cleanup(func() { spentBgFastPathOffForTest.Store(false) })

	logger := zap.NewNop()
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	const (
		totalMocks = 30000
		nCallers   = 200
	)

	unfiltered := make([]*models.Mock, totalMocks)
	poolNames := make([]string, totalMocks)
	for i := 0; i < totalMocks; i++ {
		name := fmt.Sprintf("bg-30k-%05d", i)
		unfiltered[i] = makeSpentBgTestMock(name, models.GENERIC, base.Add(time.Duration(i)*time.Millisecond), int64(i+1), i+1, nil)
		poolNames[i] = name
	}

	mm := NewMockManager(nil, nil, logger)
	defer mm.Close()
	mm.SetExactMatching(true)
	mm.SetMocksWithWindow(nil, unfiltered, models.BaseTime, base.Add(time.Hour))
	mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
	mm.ServeExactPool("gap-30k", poolNames)

	runPhase := func(label string, targetK, callers int) {
		t.Helper()
		v := mm.exactView()
		st := ensureOutsideStateForTest(v)
		for i := 0; i < targetK; i++ {
			idx := (i * 13) % totalMocks
			if _, loaded := st.spent.LoadOrStore(poolNames[idx], struct{}{}); !loaded {
				st.spentN.Add(1)
			}
		}

		spentBgFastPathOffForTest.Store(true)
		tFull1 := time.Now()
		want := mm.SpentBackground(models.GENERIC)
		full1Dur := time.Since(tFull1)
		tFullC := time.Now()
		var wgFull sync.WaitGroup
		startFull := make(chan struct{})
		for g := 0; g < callers; g++ {
			wgFull.Add(1)
			go func() {
				defer wgFull.Done()
				<-startFull
				got := mm.SpentBackground(models.GENERIC)
				if len(got) != targetK {
					t.Errorf("%s full: got len=%d, want %d", label, len(got), targetK)
				}
			}()
		}
		close(startFull)
		wgFull.Wait()
		fullCDur := time.Since(tFullC)
		spentBgFastPathOffForTest.Store(false)
		if len(want) != targetK {
			t.Fatalf("%s: reference len=%d, want %d", label, len(want), targetK)
		}

		tFast1 := time.Now()
		got1 := mm.SpentBackground(models.GENERIC)
		fast1Dur := time.Since(tFast1)
		if len(got1) != targetK {
			t.Fatalf("%s fast 1c: got len=%d, want %d", label, len(got1), targetK)
		}

		scansBefore := spentBgFullScans.Load()
		lookupsBefore := spentBgNameLookups.Load()
		tFastC := time.Now()
		var wg sync.WaitGroup
		startCh := make(chan struct{})
		for g := 0; g < callers; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startCh
				got := mm.SpentBackground(models.GENERIC)
				if len(got) != targetK {
					t.Errorf("%s: got len=%d, want %d", label, len(got), targetK)
					return
				}
				for i := range want {
					if got[i] != want[i] {
						t.Errorf("%s: idx=%d got=%q want=%q", label, i, got[i].Name, want[i].Name)
						return
					}
				}
			}()
		}
		close(startCh)
		wg.Wait()
		fastCDur := time.Since(tFastC)

		gotScans := spentBgFullScans.Load() - scansBefore
		gotLookups := spentBgNameLookups.Load() - lookupsBefore
		t.Logf("%s (30k staged, K=%d, %dc): 1c fast=%s full=%s | %dc fast=%s full=%s | fullScans=%d lookups=%d (%.1f/call)",
			label, targetK, callers, fast1Dur.Round(time.Microsecond), full1Dur.Round(time.Microsecond),
			callers, fastCDur.Round(time.Millisecond), fullCDur.Round(time.Millisecond),
			gotScans, gotLookups, float64(gotLookups)/float64(callers))
		if targetK < 4096 && gotScans != 0 {
			t.Fatalf("%s: full scans = %d, want 0", label, gotScans)
		}
		if targetK == 0 && gotLookups != 0 {
			t.Fatalf("%s: lookups = %d, want 0", label, gotLookups)
		}
		if targetK > 0 && gotLookups > int64(callers*targetK*3) {
			t.Fatalf("%s: lookups = %d, want <= %d (3*K per call)", label, gotLookups, int64(callers*targetK*3))
		}
	}

	runPhase("K0", 0, nCallers)
	runPhase("K60", 60, nCallers)
	runPhase("K2000", 2000, nCallers)
	runPhase("K30000", totalMocks, 20)
}

// TestSpentBackgroundTo_CrossTierEqualTimestampTieOrderMatchesMain proves that
// equal-timestamp spent background recordings across filtered, unfiltered, and
// startup tiers preserve main's exact tier order (filtered -> unfiltered ->
// startup) even when later tiers carry lower SortOrder values.
func TestSpentBackgroundTo_CrossTierEqualTimestampTieOrderMatchesMain(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	t.Cleanup(func() { spentBgFastPathOffForTest.Store(false) })

	ts := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	f1 := makeSpentBgTestMock("z-filtered", models.GENERIC, ts, 50, 10, nil)
	u1 := makeSpentBgTestMock("m-unfiltered", models.GENERIC, ts, 5, 5, nil)
	s1 := makeSpentBgTestMock("a-startup", models.GENERIC, ts, 1, 1, nil)

	mm := NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetExactMatching(true)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, ts.Add(time.Hour))

	poolNames := []string{f1.Name, u1.Name, s1.Name}
	mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
	mm.ServeExactPool("gap-tie", poolNames)

	mm.treesMu.RLock()
	filtTree, unfTree, stTree := mm.filtered, mm.unfiltered, mm.startup
	mm.treesMu.RUnlock()
	filtTree.enableNameIndex()
	filtTree.insert(f1.TestModeInfo, f1)
	unfTree.enableNameIndex()
	unfTree.insert(u1.TestModeInfo, u1)
	stTree.enableNameIndex()
	stTree.insert(s1.TestModeInfo, s1)

	v := mm.exactView()
	st := ensureOutsideStateForTest(v)
	for _, name := range poolNames {
		st.spent.Store(name, struct{}{})
		st.spentN.Add(1)
	}

	spentBgFastPathOffForTest.Store(true)
	want := mm.spentBackgroundTo(v, false, models.GENERIC)
	spentBgFastPathOffForTest.Store(false)
	got := mm.spentBackgroundTo(v, false, models.GENERIC)

	assertSameMockSlice(t, "cross-tier equal-timestamp tie order", got, want)
	if len(got) != 3 || got[0].Name != f1.Name || got[1].Name != u1.Name || got[2].Name != s1.Name {
		t.Fatalf("got order %v, want [%s %s %s]", spentBgMockNames(got), f1.Name, u1.Name, s1.Name)
	}
}

// TestSpentBackgroundTo_StartupTreeKeyDivergesFromMockFieldsMatchesMain proves
// that when the startup tree key diverges from mk.TestModeInfo (multi-boot
// populateStartupTree ranking boot 2 ahead of boot 1 while leaving
// mk.TestModeInfo untouched, or out-of-order duplicate-name inserts), the fast
// path returns the exact same order as stagedOfKind / the released version.
func TestSpentBackgroundTo_StartupTreeKeyDivergesFromMockFieldsMatchesMain(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	t.Cleanup(func() { spentBgFastPathOffForTest.Store(false) })

	ts := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	t.Run("multi_boot_startup_tree_key_order", func(t *testing.T) {
		sBoot1 := makeSpentBgTestMock("boot1-low-sort", models.GENERIC, ts, 5, 5, map[string]string{
			models.MetadataLifetimeKey:  models.MetadataLifetimeSession,
			models.BootEpochMetadataKey: "1",
		})
		sBoot2 := makeSpentBgTestMock("boot2-high-sort", models.GENERIC, ts, 20, 20, map[string]string{
			models.MetadataLifetimeKey:  models.MetadataLifetimeSession,
			models.BootEpochMetadataKey: "2",
		})

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, ts.Add(time.Hour))

		poolNames := []string{sBoot1.Name, sBoot2.Name}
		mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
		mm.ServeExactPool("gap-multiboot", poolNames)

		mm.treesMu.RLock()
		stTree := mm.startup
		mm.treesMu.RUnlock()
		stTree.enableNameIndex()
		populateStartupTree(stTree, make(map[*models.Mock]models.TestModeInfo), []startupEntry{
			{mk: sBoot1, id: 1, baseSortOrder: sBoot1.TestModeInfo.SortOrder},
			{mk: sBoot2, id: 2, baseSortOrder: sBoot2.TestModeInfo.SortOrder},
		})

		v := mm.exactView()
		st := ensureOutsideStateForTest(v)
		for _, name := range poolNames {
			st.spent.Store(name, struct{}{})
			st.spentN.Add(1)
		}

		spentBgFastPathOffForTest.Store(true)
		want := mm.spentBackgroundTo(v, false, models.GENERIC)
		spentBgFastPathOffForTest.Store(false)
		got := mm.spentBackgroundTo(v, false, models.GENERIC)

		assertSameMockSlice(t, "multi-boot startup equal-timestamp tie order", got, want)
		if len(got) != 2 || got[0].Name != sBoot2.Name || got[1].Name != sBoot1.Name {
			t.Fatalf("got order %v, want [%s %s] (latest boot first per populateStartupTree)", spentBgMockNames(got), sBoot2.Name, sBoot1.Name)
		}
	})

	t.Run("duplicate_name_earliest_tree_key_wins", func(t *testing.T) {
		lateKey := models.TestModeInfo{SortOrder: 50, ID: 50}
		earlyKey := models.TestModeInfo{SortOrder: 5, ID: 5}
		mLate := makeSpentBgTestMock("dup-bg", models.GENERIC, ts, 50, 50, nil)
		mEarly := makeSpentBgTestMock("dup-bg", models.GENERIC, ts, 5, 5, nil)

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, ts.Add(time.Hour))

		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{"dup-bg"}, nil)
		mm.ServeExactPool("gap-dup", []string{"dup-bg"})

		mm.treesMu.RLock()
		unfTree := mm.unfiltered
		mm.treesMu.RUnlock()
		unfTree.enableNameIndex()
		// Insert late key FIRST so db.byName holds lateKey and db.byNameDup holds earlyKey.
		unfTree.insert(lateKey, mLate)
		unfTree.insert(earlyKey, mEarly)

		v := mm.exactView()
		st := ensureOutsideStateForTest(v)
		st.spent.Store("dup-bg", struct{}{})
		st.spentN.Add(1)

		spentBgFastPathOffForTest.Store(true)
		want := mm.spentBackgroundTo(v, false, models.GENERIC)
		spentBgFastPathOffForTest.Store(false)
		got := mm.spentBackgroundTo(v, false, models.GENERIC)

		assertSameMockSlice(t, "duplicate-name earliest tree key", got, want)
		if len(got) != 1 || got[0] != mEarly {
			t.Fatalf("got %v, want earliest tree-key mock %p", got, mEarly)
		}
	})
}
