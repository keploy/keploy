package proxy

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestDecideOutsideChangedCall_RealMockManagerCrossPathAndRestage(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	mk := func(name string, at time.Time, resp string) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.REDIS,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericResponses: []models.Payload{
					{Message: []models.OutputBinary{{Type: "utf-8", Data: resp}}},
				},
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:   models.LifetimeSession,
				IsFiltered: false,
			},
		}
	}

	t0s, t0e := base.Add(10*time.Second), base.Add(15*time.Second)
	t1s, t1e := base.Add(25*time.Second), base.Add(30*time.Second)
	windows := []models.TestWindow{
		{TestCase: "test-0", Start: t0s, End: t0e},
		{TestCase: "test-1", Start: t1s, End: t1e},
	}

	mBoot := mk("boot-1", base.Add(2*time.Second), `{"id":1}`)
	mT0 := mk("t0-own", t0s.Add(time.Second), `{"id":10}`)
	mP1a := mk("p1-a", base.Add(18*time.Second), `{"id":2}`)
	mP1b := mk("p1-b", base.Add(20*time.Second), `{"id":3}`)
	mT1 := mk("t1-own", t1s.Add(time.Second), `{"id":11}`)
	mP2a := mk("p2-a", base.Add(35*time.Second), `{"id":4}`)

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(
		[]*models.Mock{mT0, mT1},
		[]*models.Mock{mBoot, mP1a, mP1b, mP2a},
		models.BaseTime,
		base.Add(time.Hour),
	)
	mm.SeedRecordedWindows(windows)

	poolNames := []string{mBoot.Name, mP1a.Name, mP1b.Name, mP2a.Name}
	allPool := []*models.Mock{mBoot, mP1a, mP1b, mP2a}
	req := integrations.OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: "redis:POST:/jobs",
		Diffs:    []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindUUID}},
		MockOf:   func(m *models.Mock) *models.Mock { return m },
	}

	// 1. Run test-0 and move into Pause 1 while boot-1 is still unused.
	mm.ServeExactPool(models.PoolKeyNone, poolNames)
	mm.ServeExactTest("test-0", []*models.Mock{mT0})
	mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)

	p1Held, _ := mm.HoldToRound(mm.MarkCallRound())
	p1Scoped := &scopedMockDb{MockMemDb: p1Held}

	// Path A (heldScope): startup boot-1 still unused -> refuse and tick off boot-1.
	dec1 := integrations.DecideOutsideChangedCall(p1Held, req, allPool)
	if dec1.Action != integrations.OutsidePauseRefuse ||
		dec1.Reason != integrations.OutsidePauseRefuseEarlierUnused ||
		dec1.TickedOff != "boot-1" {
		t.Fatalf("path A pause 1 call 1 got %+v, want Refuse(EarlierUnused, boot-1)", dec1)
	}

	// Cross-path proof: Path B (scopedMockDb) MUST immediately see
	// boot-1 ticked off on the shared MockManager root, so it serves p1-a!
	dec2 := integrations.DecideOutsideChangedCall(p1Scoped, req, allPool)
	if dec2.Action != integrations.OutsidePauseServe || dec2.Mock != mP1a {
		t.Fatalf("path B (scopedMockDb) pause 1 call 2 got %+v, want Serve(p1-a)", dec2)
	}
	if !p1Held.MarkMockAsUsed(*mP1a) {
		t.Fatal("MarkMockAsUsed(p1-a) failed")
	}

	// Path C (raw MockManager) MUST immediately see p1-a used via IsRecordingUsed,
	// so it never gives p1-a again and serves p1-b instead!
	dec3 := integrations.DecideOutsideChangedCall(mm, req, allPool)
	if dec3.Action != integrations.OutsidePauseServe || dec3.Mock != mP1b {
		t.Fatalf("path C (MockManager) pause 1 call 3 got %+v, want Serve(p1-b)", dec3)
	}
	if !mm.MarkMockAsUsed(*mP1b) {
		t.Fatal("MarkMockAsUsed(p1-b) failed")
	}

	// 2. Open test-1: a late Pause 1 call arriving while test-1 is open sees
	// curPause == 1 (the pause just before test-1). Pause 1 is exhausted, so
	// it MUST refuse and NEVER steal Pause 2's mP2a!
	mm.ServeExactTest("test-1", []*models.Mock{mT1})
	in1Held, _ := mm.HoldToRound(mm.MarkCallRound())
	decLate := integrations.DecideOutsideChangedCall(in1Held, req, allPool)
	if decLate.Action != integrations.OutsidePauseRefuse || decLate.CurrentPause != 1 {
		t.Fatalf("late call during test-1 got %+v, want Refuse at pause 1", decLate)
	}

	// 3. End test-1 -> Pause 2: mP2a is served!
	mm.ServeExactPoolWithTrailing("p2", poolNames, nil, nil)
	p2Held, _ := mm.HoldToRound(mm.MarkCallRound())
	decP2 := integrations.DecideOutsideChangedCall(p2Held, req, allPool)
	if decP2.Action != integrations.OutsidePauseServe || decP2.Mock != mP2a {
		t.Fatalf("pause 2 call got %+v, want Serve(p2-a)", decP2)
	}

	// 4. Restage a new test set: WhenRestaged must clear ticked-off state.
	mm.SetMocksWithWindow(
		[]*models.Mock{mT0, mT1},
		[]*models.Mock{mBoot, mP1a, mP1b, mP2a},
		models.BaseTime,
		base.Add(time.Hour),
	)
	if integrations.IsTickedOffForChangedOutsideCalls(mm, nil, "boot-1") {
		t.Fatal("new set staging must clear ticked-off state via WhenRestaged")
	}
}

func TestDecideOutsideChangedCall_MockReplayWithoutWindowSchedule(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	mk := func(name string, at time.Time, resp string) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.REDIS,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericResponses: []models.Payload{
					{Message: []models.OutputBinary{{Type: "utf-8", Data: resp}}},
				},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		}
	}

	m1 := mk("mr-1", base.Add(time.Second), `{"id":1}`)
	m2 := mk("mr-2", base.Add(2*time.Second), `{"id":2}`)
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2}, models.BaseTime, base.Add(time.Hour))
	// No SeedRecordedWindows (keploy mock replay): Rule 1 (no reuse of used
	// data-bearing writes) still holds.
	req := integrations.OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: "redis:POST:/mr",
		Diffs:    []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}},
		MockOf:   func(m *models.Mock) *models.Mock { return m },
	}
	cands := []*models.Mock{m1, m2}

	d1 := integrations.DecideOutsideChangedCall(mm, req, cands)
	if d1.Action != integrations.OutsidePauseServe || d1.Mock != m1 {
		t.Fatalf("mock replay call 1 got %+v, want Serve(mr-1)", d1)
	}
	mm.MarkMockAsUsed(*m1)

	d2 := integrations.DecideOutsideChangedCall(mm, req, cands)
	if d2.Action != integrations.OutsidePauseServe || d2.Mock != m2 {
		t.Fatalf("mock replay call 2 got %+v, want Serve(mr-2)", d2)
	}
	mm.MarkMockAsUsed(*m2)

	d3 := integrations.DecideOutsideChangedCall(mm, req, cands)
	if d3.Action != integrations.OutsidePauseRefuse || d3.Reason != integrations.OutsidePauseRefuseAllUsed {
		t.Fatalf("mock replay call 3 got %+v, want Refuse(AllUsed)", d3)
	}
}

// TestDecideOutsideChangedCall_AnnouncedNotOpenWindowAndNoFutureSteal pins
// present-pause-only and announced-not-open rules on a real MockManager:
//
//	(a) A changed or time-only call with data gets unused recordings ONLY of
//	    the present pause (never an earlier pause and never a later pause);
//	    asked more often than recorded is refused.
//	(b) While a test is announced but not open yet (both openTestErrorCapture /
//	    TrackerAhead==true before ServeExactTest AND ServeExactTestPreSend
//	    before ReleaseExactTest), CurrentPauseIndex / CurrentPauseWindow and
//	    DecideOutsideChangedCall resolve to the pause just before that test
//	    (never "inside the test", never restarting at entry 1, and never
//	    stealing the next pause's recordings).
func TestDecideOutsideChangedCall_AnnouncedNotOpenWindowAndNoFutureSteal(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	mk := func(name string, at time.Time, resp string) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP2,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				HTTP2Resp: &models.HTTP2Resp{
					StatusCode: 201,
					Body:       resp,
				},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		}
	}

	t0s, t0e := base.Add(10*time.Second), base.Add(15*time.Second)
	t1s, t1e := base.Add(25*time.Second), base.Add(30*time.Second)
	t2s, t2e := base.Add(40*time.Second), base.Add(45*time.Second)
	windows := []models.TestWindow{
		{TestCase: "test-0", Start: t0s, End: t0e},
		{TestCase: "test-1", Start: t1s, End: t1e},
		{TestCase: "test-2", Start: t2s, End: t2e},
	}

	mBoot := mk("boot-1", base.Add(2*time.Second), `{"id":1,"ts":"2026-12-27T10:00:02Z"}`)
	mT0 := mk("t0-own", t0s.Add(time.Second), `{"id":10}`)
	mP1a := mk("p1-a", base.Add(18*time.Second), `{"id":2,"ts":"2026-12-27T10:00:18Z"}`)
	mP1b := mk("p1-b", base.Add(20*time.Second), `{"id":3,"ts":"2026-12-27T10:00:20Z"}`)
	mT1 := mk("t1-own", t1s.Add(time.Second), `{"id":11}`)
	mP2a := mk("p2-a", base.Add(35*time.Second), `{"id":4,"ts":"2026-12-27T10:00:35Z"}`)
	mT2 := mk("t2-own", t2s.Add(time.Second), `{"id":12}`)

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(
		[]*models.Mock{mT0, mT1, mT2},
		[]*models.Mock{mBoot, mP1a, mP1b, mP2a},
		models.BaseTime,
		base.Add(time.Hour),
	)
	mm.SeedRecordedWindows(windows)

	poolNames := []string{mBoot.Name, mP1a.Name, mP1b.Name, mP2a.Name}
	allPool := []*models.Mock{mBoot, mP1a, mP1b, mP2a}
	reqUUID := integrations.OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: "h2:POST:/items",
		Diffs:    []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindUUID}},
		MockOf:   func(m *models.Mock) *models.Mock { return m },
	}
	reqTimeOnly := reqUUID
	reqTimeOnly.Diffs = []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}}

	// (a) Startup (Pause 0): serve boot-1; asking a second time MUST refuse
	// (never steal Pause 1's p1-a or Pause 2's p2-a), for both UUID and
	// time-only writes with data.
	mm.ServeExactPool(models.PoolKeyNone, poolNames)
	bootHeld, _ := mm.HoldToRound(mm.MarkCallRound())
	if dec := integrations.DecideOutsideChangedCall(bootHeld, reqUUID, allPool); dec.Action != integrations.OutsidePauseServe || dec.Mock != mBoot {
		t.Fatalf("startup call 1 got %+v, want Serve(boot-1)", dec)
	}
	mm.MarkMockAsUsed(*mBoot)
	for _, tc := range []struct {
		label string
		req   integrations.OutsideChangedCallRequest[*models.Mock]
	}{
		{"uuid", reqUUID},
		{"time_only", reqTimeOnly},
	} {
		dec := integrations.DecideOutsideChangedCall(bootHeld, tc.req, allPool)
		if dec.Action != integrations.OutsidePauseRefuse || dec.Reason != integrations.OutsidePauseRefuseNoPresentPause {
			t.Fatalf("startup extra %s call stole later pause: got %+v, want Refuse(NoPresentPause)", tc.label, dec)
		}
	}

	// Run test-0 and move to Pause 1 (15s, 25s). Serve p1-a and mark it used.
	mm.ServeExactTest("test-0", []*models.Mock{mT0})
	mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)
	p1Held, _ := mm.HoldToRound(mm.MarkCallRound())
	if dec := integrations.DecideOutsideChangedCall(p1Held, reqUUID, allPool); dec.Action != integrations.OutsidePauseServe || dec.Mock != mP1a {
		t.Fatalf("pause 1 call 1 got %+v, want Serve(p1-a)", dec)
	}
	mm.MarkMockAsUsed(*mP1a)

	// (b1) Test-1 announced via openTestErrorCapture (TrackerAhead==true) BEFORE
	// ServeExactTest("test-1"): OutsideTestView is false, yet RunPlace is still
	// RunEnd(0) -> present pause MUST be Pause 1 (the pause just before test-1),
	// never "inside the test", never restarting at entry 1 (p1-a).
	announcedCall := mm.MarkCallRound().WithTrackerAhead(true)
	announcedHeld, _ := mm.HoldToRound(announcedCall)
	if ta, ok := announcedHeld.(integrations.TrackerAheadTeller); !ok || !ta.TrackerAhead() {
		t.Fatal("expected TrackerAhead==true in announced-not-open window")
	}
	if integrations.OutsideTestView(announcedHeld) {
		t.Fatal("expected OutsideTestView==false while TrackerAhead==true")
	}
	pauseIdx, _, ok := integrations.CurrentPauseIndex(announcedHeld)
	if !ok || pauseIdx != 1 {
		t.Fatalf("announced-not-open CurrentPauseIndex got (%d, %v), want (1, true)", pauseIdx, ok)
	}
	s, e, ok := integrations.CurrentPauseWindow(announcedHeld)
	if !ok || !s.Equal(t0e) || !e.Equal(t1s) {
		t.Fatalf("announced-not-open CurrentPauseWindow got (%v, %v, %v), want (%v, %v, true)", s, e, ok, t0e, t1s)
	}
	// Time-only call in announced-not-open window serves p1-b (NOT p1-a!).
	decB1 := integrations.DecideOutsideChangedCall(announcedHeld, reqTimeOnly, allPool)
	if decB1.Action != integrations.OutsidePauseServe || decB1.Mock != mP1b || decB1.CurrentPause != 1 {
		t.Fatalf("announced-not-open call got %+v, want Serve(p1-b) at pause 1", decB1)
	}
	mm.MarkMockAsUsed(*mP1b)

	// Extra call in the same announced-not-open window MUST refuse (asked >
	// recorded in Pause 1, never restarting at p1-a and never stealing p2-a).
	decB1Extra := integrations.DecideOutsideChangedCall(announcedHeld, reqUUID, allPool)
	if decB1Extra.Action != integrations.OutsidePauseRefuse || decB1Extra.Reason != integrations.OutsidePauseRefuseNoPresentPause {
		t.Fatalf("announced-not-open extra call got %+v, want Refuse(NoPresentPause)", decB1Extra)
	}

	// (b2) ServeExactTestPreSend("test-1") before ReleaseExactTest("test-1"):
	// RunPlace.Reached == RunOpen(1) == 3 -> STILL Pause 1 (pause just before test-1).
	mm.ServeExactTestPreSend("test-1", []*models.Mock{mT1}, nil, false, nil, nil)
	preHeld, _ := mm.HoldToRound(mm.MarkCallRound())
	if pauseIdx, _, ok := integrations.CurrentPauseIndex(preHeld); !ok || pauseIdx != 1 {
		t.Fatalf("PreSend test-1 CurrentPauseIndex got (%d, %v), want (1, true)", pauseIdx, ok)
	}
	decPre := integrations.DecideOutsideChangedCall(preHeld, reqTimeOnly, allPool)
	if decPre.Action != integrations.OutsidePauseRefuse || decPre.Reason != integrations.OutsidePauseRefuseNoPresentPause || decPre.CurrentPause != 1 {
		t.Fatalf("PreSend test-1 extra call got %+v, want Refuse(NoPresentPause) at pause 1", decPre)
	}
}

func TestOutsideWriteGuard_NonExactCloseAnnounceOpenThreeMoments(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	mk := func(name string, at time.Time, resp string) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP2,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				HTTP2Resp: &models.HTTP2Resp{
					StatusCode: 201,
					Body:       resp,
				},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		}
	}

	t0s, t0e := base.Add(10*time.Second), base.Add(15*time.Second)
	t1s, t1e := base.Add(25*time.Second), base.Add(30*time.Second)
	windows := []models.TestWindow{
		{TestCase: "test-0", Start: t0s, End: t0e},
		{TestCase: "test-1", Start: t1s, End: t1e},
	}

	mBoot := mk("boot-1", base.Add(2*time.Second), `{"id":1}`)
	mT0 := mk("t0-own", t0s.Add(time.Second), `{"id":10}`)
	mP1a := mk("p1-a", base.Add(18*time.Second), `{"id":2}`)
	mP1b := mk("p1-b", base.Add(20*time.Second), `{"id":3}`)
	mT1 := mk("t1-own", t1s.Add(time.Second), `{"id":11}`)
	mP2a := mk("p2-a", base.Add(35*time.Second), `{"id":4}`)

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SeedRecordedWindows(windows)
	allPool := []*models.Mock{mBoot, mP1a, mP1b, mP2a}
	reqUUID := integrations.OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: "h2:POST:/nonexact",
		Diffs:    []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindUUID}},
		MockOf:   func(m *models.Mock) *models.Mock { return m },
	}

	// Open test-0 in non-exact mode: Reached == RunOpen(0) == 1, window active -> Pause 0.
	mm.SetMocksWithWindow([]*models.Mock{mT0}, allPool, t0s, t0e)
	if !mm.IsTestWindowActive() {
		t.Fatal("expected IsTestWindowActive()==true while test-0 window is open")
	}
	if p, _, ok := integrations.CurrentPauseIndex(mm); !ok || p != 0 {
		t.Fatalf("during test-0 CurrentPauseIndex got (%d, %v), want (0, true)", p, ok)
	}
	// Mark boot-1 used during startup/test-0.
	mm.MarkMockAsUsed(*mBoot)

	// Moment 1: CloseActiveTestWindow() before EndRunTest -> Reached stays odd
	// (RunOpen(0)==1), IsTestWindowActive()==false -> Pause 1!
	mm.CloseActiveTestWindow()
	if mm.IsTestWindowActive() {
		t.Fatal("expected IsTestWindowActive()==false after CloseActiveTestWindow")
	}
	if p, _, ok := integrations.CurrentPauseIndex(mm); !ok || p != 1 {
		t.Fatalf("after CloseActiveTestWindow CurrentPauseIndex got (%d, %v), want (1, true)", p, ok)
	}
	dec1 := integrations.DecideOutsideChangedCall(mm, reqUUID, allPool)
	if dec1.Action != integrations.OutsidePauseServe || dec1.Mock != mP1a || dec1.CurrentPause != 1 {
		t.Fatalf("pause 1 call 1 got %+v, want Serve(p1-a) at pause 1", dec1)
	}
	mm.MarkMockAsUsed(*mP1a)

	// Moment 2: Test-1 announced (TrackerAhead==true) BEFORE SetMocksWithWindow
	// for test-1. OutsideTestView is false, Reached is still odd (1), and
	// IsTestWindowActive() is still false -> MUST stay at Pause 1 (NEVER jump
	// backwards to Pause 0!).
	announcedHeld, _ := mm.HoldToRound(mm.MarkCallRound().WithTrackerAhead(true))
	if integrations.OutsideTestView(announcedHeld) {
		t.Fatal("expected OutsideTestView==false while TrackerAhead==true in non-exact mode")
	}
	if p, _, ok := integrations.CurrentPauseIndex(announcedHeld); !ok || p != 1 {
		t.Fatalf("non-exact announced-not-open CurrentPauseIndex got (%d, %v), want (1, true)", p, ok)
	}
	dec2 := integrations.DecideOutsideChangedCall(announcedHeld, reqUUID, allPool)
	if dec2.Action != integrations.OutsidePauseServe || dec2.Mock != mP1b || dec2.CurrentPause != 1 {
		t.Fatalf("non-exact announced-not-open call got %+v, want Serve(p1-b) at pause 1", dec2)
	}
	mm.MarkMockAsUsed(*mP1b)
	dec2Extra := integrations.DecideOutsideChangedCall(announcedHeld, reqUUID, allPool)
	if dec2Extra.Action != integrations.OutsidePauseRefuse || dec2Extra.Reason != integrations.OutsidePauseRefuseNoPresentPause || dec2Extra.CurrentPause != 1 {
		t.Fatalf("non-exact announced-not-open extra call got %+v, want Refuse(NoPresentPause) at pause 1", dec2Extra)
	}

	// Moment 2b: Brief window-opening gap in SetMocksWithWindow where the new
	// test-1 window is already active (SetCurrentTestWindow sets [t1s, t1e])
	// BEFORE placeWindowAt(t1s) advances RunPlace.Reached from RunOpen(0)==1 to
	// RunOpen(1)==3 -> CurrentPauseIndex MUST stay at Pause 1 (from active
	// window start), NEVER jumping backwards to Pause 0!
	mm.SetCurrentTestWindow(t1s, t1e)
	if !mm.IsTestWindowActive() {
		t.Fatal("expected IsTestWindowActive()==true during test-1 window-opening gap")
	}
	if p, _, ok := integrations.CurrentPauseIndex(mm); !ok || p != 1 {
		t.Fatalf("window-opening gap CurrentPauseIndex got (%d, %v), want (1, true)", p, ok)
	}

	// Moment 3: Open test-1 -> Reached == RunOpen(1) == 3, IsTestWindowActive()==true
	// -> STILL Pause 1 (the pause just before test-1).
	mm.SetMocksWithWindow([]*models.Mock{mT1}, allPool, t1s, t1e)
	if p, _, ok := integrations.CurrentPauseIndex(mm); !ok || p != 1 {
		t.Fatalf("during test-1 CurrentPauseIndex got (%d, %v), want (1, true)", p, ok)
	}

	// Close test-1 -> Pause 2, serves p2-a.
	mm.CloseActiveTestWindow()
	if p, _, ok := integrations.CurrentPauseIndex(mm); !ok || p != 2 {
		t.Fatalf("after closing test-1 CurrentPauseIndex got (%d, %v), want (2, true)", p, ok)
	}
	dec3 := integrations.DecideOutsideChangedCall(mm, reqUUID, allPool)
	if dec3.Action != integrations.OutsidePauseServe || dec3.Mock != mP2a || dec3.CurrentPause != 2 {
		t.Fatalf("pause 2 call got %+v, want Serve(p2-a) at pause 2", dec3)
	}
}
