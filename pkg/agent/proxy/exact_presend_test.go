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
