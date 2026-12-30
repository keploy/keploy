package proxy

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func testPreSendMock(name string, kind models.Kind, reqAt time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    kind,
		Name:    name,
		Spec: models.MockSpec{
			ReqTimestampMock: reqAt,
			ResTimestampMock: reqAt.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimePerTest,
		},
	}
}

func TestPreSendBlocksGapCallsFromTakingOpeningTestsRecordings(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	t1Leftover := testPreSendMock("mock-t1-leftover", models.MySQL, base)
	t2Own := testPreSendMock("mock-t2-own", models.MySQL, base.Add(10*time.Second))
	poolMock := testPreSendMock("mock-pool", models.MySQL, base.Add(-10*time.Second))
	poolMock.TestModeInfo.Lifetime = models.LifetimeSession

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetFilteredMocks([]*models.Mock{t1Leftover, t2Own})
	mm.SetUnFilteredMocks([]*models.Mock{poolMock})

	// End of test-1: pool view carries test-1's unused leftover + poolMock.
	mm.ServeExactPool(models.PoolKeyNone, []string{poolMock.Name}, t1Leftover)

	// Open test-2 in PreSend mode: test-2's request has not been sent yet.
	mm.ServeExactTestPreSend("test-2", []*models.Mock{t2Own}, nil, false, nil, nil)

	// 1. Marked parser (e.g. MySQL / PG / HTTP) arriving during PreSend must
	// NOT see mock-t2-own, MUST see test-1's leftover and the pool, and must
	// be treated as outside-of-test ("between").
	call := mm.MarkCallRound()
	if call.InTest() {
		t.Fatalf("pre-send MarkCallRound.InTest() = true, want false (between)")
	}
	held, _ := mm.HoldToRound(call)
	if !integrations.OutsideTestView(held) {
		t.Fatalf("pre-send OutsideTestView = false, want true")
	}
	filtered, err := held.GetFilteredMocks()
	if err != nil {
		t.Fatalf("pre-send held.GetFilteredMocks error: %v", err)
	}
	for _, mk := range filtered {
		if mk.Name == t2Own.Name {
			t.Fatalf("pre-send call was offered test-2's own recording %s", t2Own.Name)
		}
	}
	sawLeftover := false
	for _, mk := range filtered {
		if mk.Name == t1Leftover.Name {
			sawLeftover = true
		}
	}
	if !sawLeftover {
		t.Fatalf("pre-send call did not see ended test's leftover %s; got %d mocks", t1Leftover.Name, len(filtered))
	}

	// 2. Unmarked parser (calling MockManager directly) during PreSend must
	// also NOT see mock-t2-own, must NOT be able to consume mock-t2-own, and
	// must report misses as MissOutsideTest ("between").
	directFiltered, err := mm.GetFilteredMocks()
	if err != nil {
		t.Fatalf("pre-send direct GetFilteredMocks error: %v", err)
	}
	for _, mk := range directFiltered {
		if mk.Name == t2Own.Name {
			t.Fatalf("unmarked pre-send read was offered test-2's own recording %s", t2Own.Name)
		}
	}
	if mm.DeleteFilteredMock(*t2Own) {
		t.Fatalf("unmarked pre-send DeleteFilteredMock consumed test-2's own recording %s", t2Own.Name)
	}
	if kind := mm.exactMissKind(&models.MockMismatchReport{Mark: models.RoundUnmarked}); kind != models.MissOutsideTest {
		t.Fatalf("unmarked pre-send exactMissKind = %q, want %q", kind, models.MissOutsideTest)
	}

	// 3. RoundSnapshot (HTTP/gRPC learn step) during PreSend must see
	// RoundBetween and never test-2's own recording.
	snap, ok := mm.RoundSnapshot(integrations.RoundQuery{Kind: models.MySQL})
	if !ok {
		t.Fatal("pre-send RoundSnapshot returned ok=false")
	}
	if snap.Open || snap.Test != "" || snap.Phase != integrations.RoundBetween {
		t.Fatalf("pre-send RoundSnapshot = (open=%v, test=%q, phase=%v), want (false, \"\", RoundBetween)", snap.Open, snap.Test, snap.Phase)
	}
	for _, mk := range snap.PerTest {
		if mk.Name == t2Own.Name {
			t.Fatalf("pre-send RoundSnapshot exposed test-2's own recording %s", t2Own.Name)
		}
	}

	// 4. Pre-send call CAN consume test-1's leftover (once).
	if !held.DeleteFilteredMock(*t1Leftover) {
		t.Fatalf("pre-send call could not consume ended test's leftover %s", t1Leftover.Name)
	}

	// 5. Release test-2 with a cutoff right now; test-2's own call arriving
	// after release sees and consumes mock-t2-own cleanly.
	notBefore := time.Now()
	mm.ReleaseExactTest("test-2", notBefore)
	for time.Now().Before(notBefore.Add(time.Microsecond)) {
		time.Sleep(time.Microsecond)
	}
	callAfter := mm.MarkCallRound()
	if !callAfter.InTest() {
		t.Fatalf("post-release MarkCallRound.InTest() = false, want true")
	}
	heldAfter, _ := mm.HoldToRound(callAfter)
	afterFiltered, err := heldAfter.GetFilteredMocks()
	if err != nil {
		t.Fatalf("post-release GetFilteredMocks error: %v", err)
	}
	foundOwn := false
	for _, mk := range afterFiltered {
		if mk.Name == t2Own.Name {
			foundOwn = true
		}
	}
	if !foundOwn {
		t.Fatalf("post-release test-2 call did not see its own recording %s", t2Own.Name)
	}
	if !heldAfter.DeleteFilteredMock(*t2Own) {
		t.Fatalf("post-release test-2 call could not consume its own recording %s", t2Own.Name)
	}
}

func TestPreSendNotBeforeBlocksTrackerAheadAndReclaimsPreCutoffTake(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	t2Own := testPreSendMock("mock-t2-own", models.MySQL, base.Add(10*time.Second))
	t2Bg := testPreSendMock("mock-t2-bg", models.MySQL, base.Add(9*time.Second))

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetFilteredMocks([]*models.Mock{t2Own, t2Bg})
	tr := learn.NewTracker()

	// Pool view before test-2 includes in-flight background mock t2Bg.
	mm.ServeExactPool(models.PoolKeyNone, nil, t2Bg)

	// Simulate openTestErrorCapture running LearnBoundary(Begin) BEFORE
	// serveExactTest, while a gap call arrives in that tiny window!
	mm.LearnBoundary(tr, func(l *learn.Tracker) { l.Begin() })
	gapCallDuringOpen := mm.MarkCallRound()
	if !gapCallDuringOpen.TrackerAhead() {
		t.Fatalf("expected TrackerAhead=true when call marked between LearnBoundary(Begin) and ServeExactTest")
	}

	// Now serveExactTest installs test-2 in PreSend mode with t2Bg in
	// PreSendKeep, and releases it with notBefore AFTER gapCallDuringOpen.At().
	mm.ServeExactTestPreSend("test-2", []*models.Mock{t2Own, t2Bg}, nil, false, nil, []string{t2Bg.Name})
	cutoff := time.Now().Add(5 * time.Millisecond)
	mm.ReleaseExactTest("test-2", cutoff)

	// Even after ReleaseExactTest, gapCallDuringOpen has call.At() < cutoff,
	// so its HoldToRound MUST read preSendPool (seeing t2Bg, NEVER t2Own)!
	heldGap, _ := mm.HoldToRound(gapCallDuringOpen)
	if !integrations.OutsideTestView(heldGap) {
		t.Fatalf("TrackerAhead gap call before cutoff OutsideTestView = false, want true")
	}
	gapMocks, err := heldGap.GetFilteredMocks()
	if err != nil {
		t.Fatalf("gapMocks error: %v", err)
	}
	sawBg := false
	for _, mk := range gapMocks {
		if mk.Name == t2Own.Name {
			t.Fatalf("TrackerAhead gap call before cutoff saw test-2's own mock %s", t2Own.Name)
		}
		if mk.Name == t2Bg.Name {
			sawBg = true
		}
	}
	if !sawBg {
		t.Fatalf("PreSendKeep background mock %s was not visible in preSendPool", t2Bg.Name)
	}
	if heldGap.DeleteFilteredMock(*t2Own) {
		t.Fatalf("TrackerAhead gap call before cutoff consumed test-2's own mock %s", t2Own.Name)
	}

	// Reclaim safety net: simulate a call that already took t2Own BEFORE a
	// later preemption cutoff; ReleaseExactTest(test-2, laterCutoff) MUST give
	// t2Own back so test-2's own call succeeds cleanly.
	mm.ServeExactTestPreSend("test-2", []*models.Mock{t2Own}, nil, false, nil, nil)
	mm.ReleaseExactTest("test-2", time.Now().Add(-time.Second))
	earlyCall := mm.MarkCallRound()
	earlyHeld, _ := mm.HoldToRound(earlyCall)
	if !earlyHeld.DeleteFilteredMock(*t2Own) {
		t.Fatal("setup: expected earlyCall to consume mock-t2-own")
	}
	// Now preemption reclaim runs with cutoff strictly after earlyCall.At().
	reclaimAt := time.Now().Add(time.Millisecond)
	mm.ReleaseExactTest("test-2", reclaimAt)
	for time.Now().Before(reclaimAt.Add(time.Microsecond)) {
		time.Sleep(time.Microsecond)
	}
	// mock-t2-own must no longer be flagged in GetConsumedMocks(), and test-2's
	// own call must find it unconsumed and claim it cleanly.
	for _, st := range mm.GetConsumedMocks() {
		if st.Name == t2Own.Name {
			t.Fatalf("reclaimed mock %s still present in GetConsumedMocks()", t2Own.Name)
		}
	}
	ownCall := mm.MarkCallRound()
	ownHeld, _ := mm.HoldToRound(ownCall)
	if !ownHeld.DeleteFilteredMock(*t2Own) {
		t.Fatalf("test-2's own call could not consume reclaimed mock %s", t2Own.Name)
	}
}

// A stale CLI-to-agent clock offset (for example after clock drift on macOS
// Docker Desktop or Colima) can compute a notBefore timestamp slightly in the
// future relative to the agent's own clock when POST /test-window/release
// arrives. ReleaseExactTest must cap notBefore at the agent's receipt time so
// the opening test's immediate first call is never held back to preSendPool.
func TestPreSendReleaseCapsStaleFutureNotBeforeAtAgentNow(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	t2Own := testPreSendMock("mock-t2-own", models.MySQL, base.Add(10*time.Second))

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetFilteredMocks([]*models.Mock{t2Own})
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.ServeExactTestPreSend("test-2", []*models.Mock{t2Own}, nil, false, nil, nil)

	// Simulate a 50ms stale positive clock offset from the CLI.
	staleFuture := time.Now().Add(50 * time.Millisecond)
	mm.ReleaseExactTest("test-2", staleFuture)

	// The opening test's immediate first call must see test-2's own recording
	// right away instead of being routed to preSendPool and refused.
	call := mm.MarkCallRound()
	if !call.InTest() {
		t.Fatalf("post-release call with stale future notBefore got InTest()=false; want true")
	}
	held, _ := mm.HoldToRound(call)
	if integrations.OutsideTestView(held) {
		t.Fatalf("post-release call with stale future notBefore was routed to OutsideTestView")
	}
	if !held.DeleteFilteredMock(*t2Own) {
		t.Fatalf("post-release call with stale future notBefore could not consume test-2's own mock")
	}
}

func TestOutsideTrailingPoolSeparateFromAheadAndSingleUseAcrossPreSend(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	t1Used := testPreSendMock("mock-t1-used", models.MySQL, base)
	t1TrailA := testPreSendMock("mock-t1-trail-a", models.MySQL, base.Add(time.Second))
	t1TrailB := testPreSendMock("mock-t1-trail-b", models.MySQL, base.Add(2*time.Second))
	bgAhead := testPreSendMock("mock-bg-ahead", models.MySQL, base.Add(3*time.Second))
	t2Own := testPreSendMock("mock-t2-own", models.MySQL, base.Add(10*time.Second))
	poolMock := testPreSendMock("mock-pool", models.MySQL, base.Add(-10*time.Second))
	poolMock.TestModeInfo.Lifetime = models.LifetimeSession

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetFilteredMocks([]*models.Mock{t1Used, t1TrailA, t1TrailB, bgAhead, t2Own})
	mm.SetUnFilteredMocks([]*models.Mock{poolMock})

	// Run test-1 and consume only t1Used, leaving t1TrailA and t1TrailB unused.
	mm.ServeExactTest("test-1", []*models.Mock{t1Used, t1TrailA, t1TrailB})
	if !mm.DeleteFilteredMock(*t1Used) {
		t.Fatal("setup: test-1 failed to consume t1Used")
	}

	// Gap after test-1: bgAhead is in ahead, test-1's eligible list is in trailing.
	mm.ServeExactPoolWithTrailing(models.PoolKeyNone, []string{poolMock.Name}, []*models.Mock{bgAhead}, []*models.Mock{t1Used, t1TrailA, t1TrailB})

	// 1. OutsideTestPool must expose bgAhead in ahead and poolMock in pool,
	// and NEVER expose any trailing recording in pool or ahead.
	pool, ahead, ok := integrations.OutsideTestPool(mm, models.MySQL)
	if !ok {
		t.Fatal("gap OutsideTestPool returned ok=false")
	}
	for _, mk := range append(pool, ahead...) {
		if mk.Name == t1Used.Name || mk.Name == t1TrailA.Name || mk.Name == t1TrailB.Name {
			t.Fatalf("gap OutsideTestPool leaked trailing mock %s into pool/ahead", mk.Name)
		}
	}
	if len(ahead) != 1 || ahead[0].Name != bgAhead.Name {
		t.Fatalf("gap OutsideTestPool ahead = %v, want [%s]", ahead, bgAhead.Name)
	}
	if filt, err := mm.GetFilteredMocks(); err != nil {
		t.Fatalf("GetFilteredMocks error: %v", err)
	} else {
		for _, mk := range filt {
			if mk.Name == t1TrailA.Name || mk.Name == t1TrailB.Name {
				t.Fatalf("gap GetFilteredMocks leaked trailing mock %s", mk.Name)
			}
		}
	}

	// 2. OutsideTrailingPool on MockManager and heldScope exposes ONLY
	// unconsumed trailing recordings (skipping already-consumed t1Used).
	call := mm.MarkCallRound()
	held, _ := mm.HoldToRound(call)
	trailing, ok := integrations.OutsideTrailingPool(held, models.MySQL)
	if !ok {
		t.Fatal("gap held.OutsideTrailingPool returned ok=false")
	}
	if len(trailing) != 2 || trailing[0].Name != t1TrailA.Name || trailing[1].Name != t1TrailB.Name {
		t.Fatalf("gap OutsideTrailingPool = %v, want [%s %s]", trailing, t1TrailA.Name, t1TrailB.Name)
	}

	// 3. Consuming t1TrailA (even via a raw copy with ServedIn == 0, matching
	// whole-set exact lookup) succeeds ONCE, marks MockSpent, and refuses repeat.
	rawTrailA := *t1TrailA
	rawTrailA.TestModeInfo.ServedIn = 0
	if !held.DeleteFilteredMock(rawTrailA) {
		t.Fatalf("first consume of trailing %s was refused", t1TrailA.Name)
	}
	if !mm.MockSpent(t1TrailA.Name) {
		t.Fatalf("MockSpent(%s) = false after trailing consume", t1TrailA.Name)
	}
	if held.DeleteFilteredMock(rawTrailA) {
		t.Fatalf("second consume of trailing %s must be refused", t1TrailA.Name)
	}
	if held.DeleteFilteredMock(*t1Used) {
		t.Fatalf("already-consumed test-1 mock %s must be refused in gap", t1Used.Name)
	}

	// 4. Open test-2 in PreSend mode: unconsumed t1TrailB survives ONLY in
	// preSendPool's OutsideTrailingPool (never in OutsideTestPool's ahead or
	// GetFilteredMocks), while bgAhead stays in ahead via PreSendKeep.
	mm.ServeExactTestPreSend("test-2", []*models.Mock{t2Own, bgAhead}, nil, false, nil, []string{bgAhead.Name})
	preCall := mm.MarkCallRound()
	preHeld, _ := mm.HoldToRound(preCall)
	prePool, preAhead, preOK := integrations.OutsideTestPool(preHeld, models.MySQL)
	if !preOK {
		t.Fatal("preSend OutsideTestPool returned ok=false")
	}
	for _, mk := range append(prePool, preAhead...) {
		if mk.Name == t1TrailA.Name || mk.Name == t1TrailB.Name || mk.Name == t2Own.Name {
			t.Fatalf("preSend OutsideTestPool leaked %s into pool/ahead", mk.Name)
		}
	}
	if len(preAhead) != 1 || preAhead[0].Name != bgAhead.Name {
		t.Fatalf("preSend OutsideTestPool ahead = %v, want [%s]", preAhead, bgAhead.Name)
	}
	preTrail, preTrailOK := integrations.OutsideTrailingPool(preHeld, models.MySQL)
	if !preTrailOK || len(preTrail) != 1 || preTrail[0].Name != t1TrailB.Name {
		t.Fatalf("preSend OutsideTrailingPool = (%v, %v), want ([%s], true)", preTrail, preTrailOK, t1TrailB.Name)
	}
	if !preHeld.DeleteFilteredMock(*preTrail[0]) {
		t.Fatalf("preSend call failed to consume trailing %s once", t1TrailB.Name)
	}
	if preHeld.DeleteFilteredMock(*preTrail[0]) {
		t.Fatalf("preSend call double-consumed trailing %s", t1TrailB.Name)
	}

	// 5. After ReleaseExactTest, test-2 is open: OutsideTrailingPool returns
	// ok=false, test-2 consumes its own recording cleanly, and trailing
	// recordings were never carried or charged to test-2.
	notBefore := time.Now()
	mm.ReleaseExactTest("test-2", notBefore)
	for time.Now().Before(notBefore.Add(time.Microsecond)) {
		time.Sleep(time.Microsecond)
	}
	if tr, ok := integrations.OutsideTrailingPool(mm, models.MySQL); ok || len(tr) != 0 {
		t.Fatalf("open test-2 OutsideTrailingPool = (%v, %v), want (nil, false)", tr, ok)
	}
	openCall := mm.MarkCallRound()
	openHeld, _ := mm.HoldToRound(openCall)
	if !openHeld.DeleteFilteredMock(*t2Own) {
		t.Fatalf("open test-2 could not consume its own mock %s", t2Own.Name)
	}
}

func TestPreSendKeepsOutsidePoolAndKindRevisionsUntilRelease(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	poolMock := testPreSendMock("mock-pool", models.Mongo, base.Add(-10*time.Second))
	poolMock.TestModeInfo.Lifetime = models.LifetimeSession
	t1Own := testPreSendMock("mock-t1-own", models.Mongo, base)
	t2Own := testPreSendMock("mock-t2-own", models.Mongo, base.Add(10*time.Second))

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetFilteredMocks([]*models.Mock{t1Own, t2Own})
	mm.SetUnFilteredMocks([]*models.Mock{poolMock})

	// 1. Before test-1: ServeExactTestPreSend for test-1 must keep preSendPool
	// atAppStart == true (the run has not sent test-1 yet) and expose a kept
	// OutsidePoolRevision & RevisionByKind.
	mm.ServeExactPool(models.PoolKeyNone, []string{poolMock.Name})
	revBeforeT1 := mm.OutsidePoolRevision(models.Mongo)
	if !integrations.KeptGeneration(revBeforeT1) {
		t.Fatalf("boot OutsidePoolRevision = %d, want kept generation", revBeforeT1)
	}
	mm.ServeExactTestPreSend("test-1", []*models.Mock{t1Own}, nil, false, nil, nil)
	if v := mm.exactView(); v == nil || v.preSendPool == nil || !v.preSendPool.atAppStart {
		t.Fatalf("test-1 preSendPool.atAppStart = false, want true before first test request is sent")
	}
	t1PreCall := mm.MarkCallRound()
	t1PreHeld, _ := mm.HoldToRound(t1PreCall)
	if rev, ok := integrations.OutsidePoolRevision(t1PreHeld, models.Mongo); !ok || !integrations.KeptGeneration(rev) || rev <= revBeforeT1 {
		t.Fatalf("test-1 preSend held OutsidePoolRevision = (%d, %v), want kept > %d", rev, ok, revBeforeT1)
	}
	mm.ReleaseExactTest("test-1", time.Now())

	// 2. Gap after test-1 -> ServeExactTestPreSend("test-2") (runner held
	// between UpdateMockParams and sending test-2's request):
	// OutsidePoolRevision, RevisionByKind, and StagingGeneration on BOTH
	// MockManager and heldScope MUST stay kept (KeptGeneration == true) and
	// advance strictly across the pre-send install, with RestagedGeneration
	// during the atomic swap bracket.
	mm.ServeExactPool(models.PoolKeyNone, []string{poolMock.Name})
	revGap1 := mm.OutsidePoolRevision(models.Mongo)
	revKindGap1 := mm.RevisionByKind(models.Mongo)

	var revMidSwap uint64
	mm.exact.onMidOutsideSwap = func() {
		revMidSwap = mm.OutsidePoolRevision(models.Mongo)
	}
	mm.ServeExactTestPreSend("test-2", []*models.Mock{t2Own}, nil, false, nil, nil)
	mm.exact.onMidOutsideSwap = nil

	if revMidSwap != integrations.RestagedGeneration || integrations.KeptGeneration(revMidSwap) {
		t.Fatalf("mid-swap OutsidePoolRevision = %d, want non-keepable RestagedGeneration", revMidSwap)
	}
	if v := mm.exactView(); v == nil || v.preSendPool == nil || v.preSendPool.atAppStart {
		t.Fatalf("test-2 preSendPool.atAppStart = true, want false after test-1 fired")
	}

	preCall := mm.MarkCallRound()
	preHeld, _ := mm.HoldToRound(preCall)
	preScope := preHeld.(*heldScope)
	if !integrations.OutsideTestView(preHeld) {
		t.Fatalf("test-2 preSend OutsideTestView = false, want true")
	}
	if !integrations.IsOutsideTest(preHeld) {
		t.Fatalf("test-2 preSend IsOutsideTest = false, want true")
	}
	preOutRev, preOutOK := integrations.OutsidePoolRevision(preHeld, models.Mongo)
	if !preOutOK || !integrations.KeptGeneration(preOutRev) || preOutRev <= revGap1 {
		t.Fatalf("test-2 preSend held OutsidePoolRevision = (%d, %v), want kept > %d", preOutRev, preOutOK, revGap1)
	}
	preKindRev := preScope.RevisionByKind(models.Mongo)
	if !integrations.KeptGeneration(preKindRev) || preKindRev <= revKindGap1 {
		t.Fatalf("test-2 preSend held RevisionByKind = %d, want kept > %d", preKindRev, revKindGap1)
	}
	if mmKindRev := mm.RevisionByKind(models.Mongo); !integrations.KeptGeneration(mmKindRev) || mmKindRev != preKindRev {
		t.Fatalf("test-2 preSend direct MockManager.RevisionByKind = %d, want kept == %d", mmKindRev, preKindRev)
	}
	if stgGen := preScope.StagingGeneration(); !integrations.KeptGeneration(stgGen) {
		t.Fatalf("test-2 preSend held StagingGeneration = %d, want kept", stgGen)
	}
	if preScope.CallViewMoved() {
		t.Fatalf("test-2 preSend held CallViewMoved() = true, want false")
	}

	// Verify scopedMockDb wrapping heldScope preserves the kept revision too.
	scopedPre := &scopedMockDb{MockMemDb: preHeld}
	if sRev, sOK := integrations.OutsidePoolRevision(scopedPre, models.Mongo); !sOK || !integrations.KeptGeneration(sRev) || sRev != preOutRev {
		t.Fatalf("test-2 preSend scoped OutsidePoolRevision = (%d, %v), want kept == %d", sRev, sOK, preOutRev)
	}

	// 3. ReleaseExactTest("test-2"): pre-send held scope MUST immediately flip
	// to non-kept ElsewhereGeneration (never poisoning test-2's cache), and
	// test-2's own post-release call MUST see a strictly newer kept revision.
	notBefore := time.Now()
	mm.ReleaseExactTest("test-2", notBefore)
	for time.Now().Before(notBefore.Add(time.Microsecond)) {
		time.Sleep(time.Microsecond)
	}

	stragglerOutRev, _ := integrations.OutsidePoolRevision(preHeld, models.Mongo)
	if integrations.KeptGeneration(stragglerOutRev) {
		t.Fatalf("post-release preSend straggler OutsidePoolRevision = %d, want non-kept ElsewhereGeneration", stragglerOutRev)
	}
	if stragglerKindRev := preScope.RevisionByKind(models.Mongo); integrations.KeptGeneration(stragglerKindRev) {
		t.Fatalf("post-release preSend straggler RevisionByKind = %d, want non-kept ElsewhereGeneration", stragglerKindRev)
	}

	openCall := mm.MarkCallRound()
	openHeld, _ := mm.HoldToRound(openCall)
	openScope := openHeld.(*heldScope)
	if integrations.OutsideTestView(openHeld) {
		t.Fatalf("post-release open test-2 OutsideTestView = true, want false")
	}
	openKindRev := openScope.RevisionByKind(models.Mongo)
	if !integrations.KeptGeneration(openKindRev) || openKindRev <= preKindRev {
		t.Fatalf("post-release open test-2 RevisionByKind = %d, want kept > %d", openKindRev, preKindRev)
	}
	if openOutRev, ok := integrations.OutsidePoolRevision(openHeld, models.Mongo); !ok || !integrations.KeptGeneration(openOutRev) || openOutRev <= preOutRev {
		t.Fatalf("post-release open test-2 OutsidePoolRevision = (%d, %v), want kept > %d", openOutRev, ok, preOutRev)
	}
}
