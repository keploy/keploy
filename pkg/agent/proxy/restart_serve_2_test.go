package proxy

import (
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestAppStartGRPCRepeatedReadServesR1ThenR2ThenRepeatsR2 verifies that two
// sequential equal unary gRPC start reads (such as /config.Config/GetConfig)
// without s12-routing read through GetStartupMocksByKind + DeleteFilteredMock
// and serve r1 first, then r2, and only on call 3 repeat r2 (never repeating
// r1 while r2 is still unused, and never leaking Pause 1).
func TestAppStartGRPCRepeatedReadServesR1ThenR2ThenRepeatsR2(t *testing.T) {
	r1 := startAgainMock("grpc-cfg-r1", models.GRPC_EXPORT, 100*time.Millisecond, models.LifetimePerTest, map[string]string{
		models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
	})
	r2 := startAgainMock("grpc-cfg-r2", models.GRPC_EXPORT, 150*time.Millisecond, models.LifetimePerTest, map[string]string{
		models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
	})
	rB := startAgainMock("grpc-other-b", models.GRPC_EXPORT, 200*time.Millisecond, models.LifetimePerTest, map[string]string{
		models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
	})
	p1 := startAgainMock("grpc-pause1", models.GRPC_EXPORT, 1700*time.Millisecond, models.LifetimePerTest, map[string]string{
		models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
	})

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(exactT0.Add(time.Second))
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
	})
	mm.SetMocksWithWindow([]*models.Mock{r1, r2, rB, p1}, nil, models.BaseTime, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, []string{r1.Name, r2.Name, rB.Name, p1.Name})

	pickConfig := func(step string) *models.Mock {
		t.Helper()
		list, err := mm.GetStartupMocksByKind(models.GRPC_EXPORT)
		if err != nil {
			t.Fatalf("%s: GetStartupMocksByKind: %v", step, err)
		}
		assertExcludesMock(t, step, list, p1.Name)
		for _, mk := range list {
			if mk.Name == r1.Name || mk.Name == r2.Name {
				return mk
			}
		}
		t.Fatalf("%s: no grpc config mock found in %v", step, mockNamesOf(list))
		return nil
	}

	// Call 1: must pick and claim r1.
	c1 := pickConfig("call1")
	if c1.Name != r1.Name {
		t.Fatalf("call1 picked %q, want %q", c1.Name, r1.Name)
	}
	if !mm.DeleteFilteredMock(*c1) {
		t.Fatalf("call1 DeleteFilteredMock(%q) refused", c1.Name)
	}

	// Call 2: must advance to unused r2 (NOT repeat r1 while r2 is unused!).
	c2 := pickConfig("call2")
	if c2.Name != r2.Name {
		t.Fatalf("call2 picked %q, want %q (r1 must move behind unused r2)", c2.Name, r2.Name)
	}
	if !mm.DeleteFilteredMock(*c2) {
		t.Fatalf("call2 DeleteFilteredMock(%q) refused", c2.Name)
	}

	// Call 3: both r1 and r2 used; must repeat r2 (latest kept Pause 0 answer).
	c3 := pickConfig("call3")
	if c3.Name != r2.Name {
		t.Fatalf("call3 picked %q, want %q (repeat latest kept start answer)", c3.Name, r2.Name)
	}
	if !mm.DeleteFilteredMock(*c3) {
		t.Fatalf("call3 DeleteFilteredMock(%q) refused", c3.Name)
	}

	// Distinct start read B (A, A, B): B stays servable unaffected.
	listB, err := mm.GetStartupMocksByKind(models.GRPC_EXPORT)
	if err != nil {
		t.Fatalf("callB GetStartupMocksByKind: %v", err)
	}
	assertContainsMock(t, "callB", listB, rB.Name)
	if !mm.DeleteFilteredMock(*rB) {
		t.Fatalf("callB DeleteFilteredMock(%q) refused", rB.Name)
	}
}

// TestAppStartShortcuts_1000RandomDifferential exercises 1,000 randomized
// app-start sequences with SeedRecordedWindows, an exempt carry-over recording,
// a Pause-0 LifetimeSession recording, OpenAtStop, and Pause-1 recordings,
// proving on every step that:
//  1. orderUsedLastWithCursorHint matches a direct full split + band-order
//     reference (catching any shortcut misordering of exempt later mocks
//     preceding session-tier start mocks);
//  2. TreeDb sharedShown caching at app start matches exact uncached walks
//     (exactViewVerify=true) across both app-start and post-test-1 views.
func TestAppStartShortcuts_1000RandomDifferential(t *testing.T) {
	const carryKind = models.Kind("startagain-carry-diff-test")
	unregisterCarry := models.RegisterCarryOver(carryKind, func(m *models.Mock) bool {
		return m != nil && m.Spec.Metadata["carry"] == "true"
	})
	t.Cleanup(unregisterCarry)

	prevVerify := exactViewVerify.Swap(true)
	t.Cleanup(func() { exactViewVerify.Store(prevVerify) })

	fullRefOrder := func(v *exactView, in []*models.Mock, includeKept bool) []*models.Mock {
		if len(in) < 2 || v.epoch == nil {
			return in
		}
		if v.atAppStart && v.startSchedule.Len() > 0 {
			var pause0, later []*models.Mock
			for _, mk := range in {
				if v.isPostStartAtAppStart(mk) {
					later = append(later, mk)
				} else {
					pause0 = append(pause0, mk)
				}
			}
			if len(pause0) > 0 && len(later) > 0 {
				p0 := v.orderUsedLastBand(pause0, includeKept, true)
				l1 := v.orderUsedLastBand(later, includeKept, true)
				out := make([]*models.Mock, 0, len(p0)+len(l1))
				out = append(out, p0...)
				out = append(out, l1...)
				return out
			}
		}
		return v.orderUsedLastBand(in, includeKept, true)
	}

	rng := rand.New(rand.NewSource(20261227))
	cutoff := exactT0.Add(time.Second)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: cutoff, End: cutoff.Add(500 * time.Millisecond)},
		{TestCase: "test-2", Start: cutoff.Add(time.Second), End: cutoff.Add(1500 * time.Millisecond)},
	}

	for seq := 0; seq < 1000; seq++ {
		p0a := startAgainMock("p0-a", carryKind, 100*time.Millisecond, models.LifetimePerTest, nil)
		p0b := startAgainMock("p0-b", carryKind, 180*time.Millisecond, models.LifetimePerTest, nil)
		// Exempt later carry-over mock placed in startup/filtered BEFORE boot-sess (unfiltered)!
		carryLater := startAgainMock("carry-later", carryKind, 1800*time.Millisecond, models.LifetimePerTest, map[string]string{"carry": "true"})
		watchLater := startAgainMock("watch-later", carryKind, 1900*time.Millisecond, models.LifetimePerTest, nil)
		watchLater.Spec.Fault = &models.Fault{Kind: models.FaultTimeout, OpenAtStop: true}
		bootSess := startAgainMock("boot-sess", carryKind, 150*time.Millisecond, models.LifetimeSession, nil)
		p1Hidden := startAgainMock("p1-hidden", carryKind, 1700*time.Millisecond, models.LifetimePerTest, nil)

		mm := NewMockManager(nil, nil, zap.NewNop())
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(cutoff)
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow([]*models.Mock{p0a, p0b, carryLater, watchLater, p1Hidden}, []*models.Mock{bootSess}, models.BaseTime, time.Now())
		mm.ServeExactPool(models.PoolKeyNone, []string{p0a.Name, p0b.Name, carryLater.Name, watchLater.Name, bootSess.Name, p1Hidden.Name})

		v := mm.exactView()
		if v == nil || !v.atAppStart {
			mm.Close()
			t.Fatalf("seq=%d: expected atAppStart view", seq)
		}

		// Explicitly check input where exempt later carry-over precedes boot-sess
		// BEFORE any mock has been used (!hasUsed shortcut path).
		rawMix := []*models.Mock{carryLater, bootSess}
		if seq%2 == 1 {
			rawMix = []*models.Mock{p0a, carryLater, watchLater, bootSess, p0b}
		}
		for _, includeKept := range []bool{false, true} {
			got := v.orderUsedLastWithCursorHint(rawMix, includeKept, true)
			want := fullRefOrder(v, rawMix, includeKept)
			if fmt.Sprint(mockNamesOf(got)) != fmt.Sprint(mockNamesOf(want)) {
				mm.Close()
				t.Fatalf("seq=%d initial includeKept=%v shortcut order=%v != fullRef=%v",
					seq, includeKept, mockNamesOf(got), mockNamesOf(want))
			}
		}

		// Random sequence of reads (exercising sharedShown cache with exactViewVerify=true)
		// and consumes/keeps, checking orderUsedLastWithCursorHint == fullRef on every step.
		candidates := []*models.Mock{p0a, p0b, carryLater, watchLater, bootSess}
		for step := 0; step < 5; step++ {
			pool, _, ok := integrations.OutsideTestPool(mm, carryKind)
			if !ok {
				mm.Close()
				t.Fatalf("seq=%d step=%d: OutsideTestPool returned !ok", seq, step)
			}
			assertExcludesMock(t, fmt.Sprintf("seq=%d step=%d", seq, step), pool, p1Hidden.Name)
			// Verify startup/session shownOf with exactViewVerify=true (asserts cache == uncached walk).
			if _, err := mm.GetStartupMocksByKind(carryKind); err != nil {
				mm.Close()
				t.Fatalf("seq=%d step=%d: GetStartupMocksByKind: %v", seq, step, err)
			}
			// Permute rawMix and compare shortcut vs full reference at current used state.
			perm := make([]*models.Mock, len(candidates))
			for i, idx := range rng.Perm(len(candidates)) {
				perm[i] = candidates[idx]
			}
			for _, includeKept := range []bool{false, true} {
				got := v.orderUsedLastWithCursorHint(perm, includeKept, true)
				want := fullRefOrder(v, perm, includeKept)
				if fmt.Sprint(mockNamesOf(got)) != fmt.Sprint(mockNamesOf(want)) {
					mm.Close()
					t.Fatalf("seq=%d step=%d includeKept=%v shortcut order=%v != fullRef=%v",
						seq, step, includeKept, mockNamesOf(got), mockNamesOf(want))
				}
			}
			target := candidates[rng.Intn(len(candidates))]
			if rng.Intn(2) == 0 {
				mm.DeleteFilteredMock(*target)
			} else {
				mm.UpdateUnFilteredMock(target, target)
			}
		}

		// Transition into Pause 1 (atAppStart == false) and verify sharedShown cache
		// returns p1Hidden cleanly under exactViewVerify=true.
		mm.ServeExactTest("test-1", nil)
		mm.ReleaseExactTest("test-1", time.Now())
		mm.ServeExactPool(models.PoolKeyNone, []string{p0a.Name, p0b.Name, carryLater.Name, watchLater.Name, bootSess.Name, p1Hidden.Name})
		p1List, _, _ := integrations.OutsideTestPool(mm, carryKind)
		assertContainsMock(t, fmt.Sprintf("seq=%d pause1", seq), p1List, p1Hidden.Name)
		mm.Close()
	}
}

// TestAppStartHeldScopeRevisionReadDoesNotRefreshStalePickSeq verifies that
// reading metadata/revisions (StagingGeneration, StagingGenerationByKind,
// Revision, OutsidePoolRevision) on a heldScope after reading the pool does
// NOT overwrite the caller's startKeepSeq, so a stale pick made before another
// caller claimed r1 is still refused (forcing a fresh pool read to claim r2).
func TestAppStartHeldScopeRevisionReadDoesNotRefreshStalePickSeq(t *testing.T) {
	r1 := startAgainMock("rev-r1", models.HTTP, 100*time.Millisecond, models.LifetimePerTest, nil)
	r1.Spec.HTTPReq = &models.HTTPReq{Method: "GET", URL: "http://svc/cfg"}
	r1.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: "v1"}
	r2 := startAgainMock("rev-r2", models.HTTP, 150*time.Millisecond, models.LifetimePerTest, nil)
	r2.Spec.HTTPReq = &models.HTTPReq{Method: "GET", URL: "http://svc/cfg"}
	r2.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: "v2"}

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(exactT0.Add(time.Second))
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
	})
	mm.SetMocksWithWindow([]*models.Mock{r1, r2}, nil, models.BaseTime, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, []string{r1.Name, r2.Name})

	callA, relA := mm.HoldToRound(mm.MarkCallRound())
	defer relA()
	callB, relB := mm.HoldToRound(mm.MarkCallRound())
	defer relB()

	// Both A and B read the pool before either claims (both see r1 first).
	poolA, _, okA := integrations.OutsideTestPool(callA, models.HTTP)
	poolB, _, okB := integrations.OutsideTestPool(callB, models.HTTP)
	if !okA || !okB || len(poolA) < 2 || len(poolB) < 2 {
		t.Fatalf("initial reads failed: okA=%v lenA=%d okB=%v lenB=%d", okA, len(poolA), okB, len(poolB))
	}

	// B claims r1 first (advances startKeepSeq).
	if !callB.DeleteFilteredMock(*r1) {
		t.Fatalf("caller B claim of r1 refused")
	}

	// A reads generation/revision metadata (e.g. cached-pool revision check)
	// WITHOUT re-reading the pool, then tries to claim its stale pick r1.
	if hs, ok := callA.(*heldScope); ok {
		_ = hs.StagingGeneration()
		_ = hs.StagingGenerationByKind(models.HTTP)
		_ = hs.Revision()
	}
	if rr, ok := callA.(integrations.OutsidePoolRevisionReader); ok {
		_ = rr.OutsidePoolRevision(models.HTTP)
	}
	if sr, ok := callA.(integrations.OutsidePoolStructuralRevisionReader); ok {
		_ = sr.OutsidePoolStructuralRevision(models.HTTP)
	}

	if callA.DeleteFilteredMock(*r1) {
		t.Fatalf("caller A's stale pick of r1 succeeded after metadata revision read; must be refused so A re-reads and claims r2")
	}

	// Once A actually re-reads the pool, A sees r2 ahead of r1 and claims r2.
	poolA2, _, _ := integrations.OutsideTestPool(callA, models.HTTP)
	if len(poolA2) == 0 || poolA2[0].Name != r2.Name {
		t.Fatalf("caller A re-read pool=%v, want r2 first", mockNamesOf(poolA2))
	}
	if !callA.DeleteFilteredMock(*r2) {
		t.Fatalf("caller A claim of r2 refused")
	}
}

// TestAppStartRangeRecordedSetReturnsWholeFalseWhenHidden verifies check 160:
// when RangeRecordedSet / RangeRecordedSetRequestsOnly hides Test 1 or Pause 1
// recordings at app start, whole MUST be false so set-wide index builders (such
// as HTTP cold_cache_read.go and MySQL own_test_index.go) never mark a partial
// app-start scan as covering the whole disk set, and fall back cleanly to
// RangeAllRecordedSet instead.
func TestAppStartRangeRecordedSetReturnsWholeFalseWhenHidden(t *testing.T) {
	p0 := startAgainMock("rs-p0", models.HTTP, 100*time.Millisecond, models.LifetimePerTest, nil)
	t1 := startAgainMock("rs-t1", models.HTTP, 1200*time.Millisecond, models.LifetimePerTest, nil)
	t2Disk := startAgainMock("rs-t2-disk", models.HTTP, 2200*time.Millisecond, models.LifetimePerTest, nil)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(exactT0.Add(time.Second))
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
		{TestCase: "test-2", Start: exactT0.Add(2 * time.Second), End: exactT0.Add(2500 * time.Millisecond)},
	})
	mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
		if kind != models.HTTP {
			return nil
		}
		return func() error {
			visit(t2Disk.Name, func() (*models.Mock, error) { return t2Disk, nil })
			return nil
		}()
	})
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, mk := range []*models.Mock{p0, t1, t2Disk} {
			m := mk
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				break
			}
		}
		return nil
	})
	mm.SetMocksWithWindow([]*models.Mock{p0, t1}, nil, models.BaseTime, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, []string{p0.Name})

	var visited []*models.Mock
	whole, err := mm.RangeRecordedSet(models.HTTP, func(_ string, load func() (*models.Mock, error)) bool {
		mk, lerr := load()
		if lerr != nil {
			t.Errorf("load err: %v", lerr)
			return false
		}
		if mk != nil {
			visited = append(visited, mk)
		}
		return true
	})
	if err != nil {
		t.Fatalf("RangeRecordedSet: %v", err)
	}
	assertContainsMock(t, "RangeRecordedSet(atAppStart)", visited, p0.Name)
	assertExcludesMock(t, "RangeRecordedSet(atAppStart)", visited, t1.Name)
	assertExcludesMock(t, "RangeRecordedSet(atAppStart)", visited, t2Disk.Name)
	if whole {
		t.Fatalf("RangeRecordedSet(atAppStart) returned whole=true even though Test 1 & Test 2 recordings were hidden; must return whole=false so set-wide indexes do not cache a partial set")
	}

	// RangeAllRecordedSet remains unfiltered and returns whole=true with t2Disk included.
	var allVisited []*models.Mock
	wholeAll, allErr := mm.RangeAllRecordedSet(func(_ string, load func() (*models.Mock, error)) bool {
		mk, lerr := load()
		if lerr == nil && mk != nil {
			allVisited = append(allVisited, mk)
		}
		return true
	})
	if allErr != nil || !wholeAll {
		t.Fatalf("RangeAllRecordedSet: whole=%v err=%v", wholeAll, allErr)
	}
	assertContainsMock(t, "RangeAllRecordedSet", allVisited, t2Disk.Name)
}

// TestAppStartStartKeepSeqMonotonicOutOfOrderThreeCallers deterministically
// reproduces the 3-caller out-of-order publication race (rA paused before
// bumpGapOrder while rB and rC publish 1 and 2, then rA resumes) and verifies:
//  1. While rA's bumpGapOrder is still in flight, a caller reading the latest
//     startKeepSeq (2) cannot prematurely repeat rA (keptAtSeq["rA"] == 0).
//  2. When rA resumes and publishes, startKeepSeq advances monotonically to 3
//     (never regressing 2 -> 1).
//  3. Subsequent callers can repeat rC, rB, and rA cleanly.
func TestAppStartStartKeepSeqMonotonicOutOfOrderThreeCallers(t *testing.T) {
	t.Cleanup(func() { startKeepBeforeBumpHook.Store(nil) })

	rA := startAgainMock("seq-rA", models.HTTP, 100*time.Millisecond, models.LifetimePerTest, nil)
	rA.Spec.HTTPReq = &models.HTTPReq{Method: "GET", URL: "http://svc/a"}
	rA.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: "a"}
	rB := startAgainMock("seq-rB", models.HTTP, 120*time.Millisecond, models.LifetimePerTest, nil)
	rB.Spec.HTTPReq = &models.HTTPReq{Method: "GET", URL: "http://svc/b"}
	rB.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: "b"}
	rC := startAgainMock("seq-rC", models.HTTP, 140*time.Millisecond, models.LifetimePerTest, nil)
	rC.Spec.HTTPReq = &models.HTTPReq{Method: "GET", URL: "http://svc/c"}
	rC.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: "c"}

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(exactT0.Add(time.Second))
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
	})
	mm.SetMocksWithWindow([]*models.Mock{rA, rB, rC}, nil, models.BaseTime, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, []string{rA.Name, rB.Name, rC.Name})

	rAPaused := make(chan struct{})
	releaseRA := make(chan struct{})
	hook := func(name string) {
		if name == rA.Name {
			close(rAPaused)
			<-releaseRA
		}
	}
	startKeepBeforeBumpHook.Store(&hook)

	// G1 claims rA and pauses right before bumpGapOrder + publication.
	var g1WG sync.WaitGroup
	g1OK := false
	g1WG.Add(1)
	go func() {
		defer g1WG.Done()
		c1, rel1 := mm.HoldToRound(mm.MarkCallRound())
		defer rel1()
		_, _, _ = integrations.OutsideTestPool(c1, models.HTTP)
		g1OK = c1.DeleteFilteredMock(*rA)
	}()
	<-rAPaused

	// G2 claims and publishes rB (startKeepSeq -> 1).
	c2, rel2 := mm.HoldToRound(mm.MarkCallRound())
	_, _, _ = integrations.OutsideTestPool(c2, models.HTTP)
	if !c2.DeleteFilteredMock(*rB) {
		close(releaseRA)
		g1WG.Wait()
		rel2()
		t.Fatalf("G2 claim of rB refused")
	}
	rel2()

	// G3 claims and publishes rC (startKeepSeq -> 2).
	c3, rel3 := mm.HoldToRound(mm.MarkCallRound())
	_, _, _ = integrations.OutsideTestPool(c3, models.HTTP)
	if !c3.DeleteFilteredMock(*rC) {
		close(releaseRA)
		g1WG.Wait()
		rel3()
		t.Fatalf("G3 claim of rC refused")
	}
	rel3()
	seqBeforeResume := mm.exact.startKeepSeq.Load()
	if seqBeforeResume < 2 {
		close(releaseRA)
		g1WG.Wait()
		t.Fatalf("startKeepSeq after rB+rC = %d, want >= 2", seqBeforeResume)
	}

	// While G1 is still paused before bumpGapOrder(rA), G0 reading seq=2 MUST
	// be refused on rA so it cannot repeat rA before rA's gap order is bumped.
	c0, rel0 := mm.HoldToRound(mm.MarkCallRound())
	_, _, _ = integrations.OutsideTestPool(c0, models.HTTP)
	if c0.DeleteFilteredMock(*rA) {
		close(releaseRA)
		g1WG.Wait()
		rel0()
		t.Fatalf("G0 repeated rA while G1 had not yet published bumpGapOrder(rA)")
	}
	rel0()

	// Release G1 -> startKeepSeq MUST advance monotonically (>= 3), NEVER regress!
	close(releaseRA)
	g1WG.Wait()
	if !g1OK {
		t.Fatalf("G1 claim of rA failed")
	}
	seqAfterResume := mm.exact.startKeepSeq.Load()
	if seqAfterResume <= seqBeforeResume {
		t.Fatalf("startKeepSeq regressed or stalled after G1 resumed: before=%d after=%d", seqBeforeResume, seqAfterResume)
	}

	// G4 reads fresh startKeepSeq and must cleanly repeat rC, rB, and rA.
	for _, mk := range []*models.Mock{rC, rB, rA} {
		c4, rel4 := mm.HoldToRound(mm.MarkCallRound())
		_, _, _ = integrations.OutsideTestPool(c4, models.HTTP)
		ok := c4.DeleteFilteredMock(*mk)
		rel4()
		if !ok {
			t.Fatalf("G4 repeat of %q refused after out-of-order publication (startKeepSeq=%d)", mk.Name, seqAfterResume)
		}
	}
}
