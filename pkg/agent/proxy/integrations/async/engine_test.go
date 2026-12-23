package async

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func asyncMock(lane string, seq, anchorPos int, respBody string) *models.Mock {
	return &models.Mock{
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Async:    &models.AsyncMeta{Lane: lane, Seq: seq, AnchorPos: anchorPos},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: respBody},
		},
	}
}

func newTestEngine(p AsyncParser, laneName ...string) *Engine {
	name := "L"
	if len(laneName) > 0 {
		name = laneName[0]
	}
	lane := models.AsyncLane{Name: name, Type: "fake"}
	return NewEngine(zap.NewNop(), []models.AsyncLane{lane}, map[string]AsyncParser{"fake": p})
}

func TestServesCurrentEpochByCompleted(t *testing.T) {
	e := newTestEngine(&fakeParser{matches: true, shapeOK: true, empty: []byte("KA")})
	// epoch V0 at pos 0 (boot), epoch V1 at pos 2 (received after test-2).
	e.Load([]*models.Mock{
		asyncMock("L", 1, 0, "V0"),
		asyncMock("L", 2, 2, "V1"),
	})
	lane := models.AsyncLane{Name: "L", Type: "fake", ThrottleMs: 10} // keep the suite fast; default is 1s

	// completed=0 (boot) -> V0
	if rec, _, _, _ := e.Decide(context.Background(), lane, &models.Mock{}); rec == nil || rec.Spec.HTTPResp.Body != "V0" {
		t.Fatalf("boot: want V0, got %v", rec)
	}
	e.AdvanceWindow() // windowSeen, completed=0
	e.AdvanceWindow() // completed=1 (after test-1)
	if rec, _, _, _ := e.Decide(context.Background(), lane, &models.Mock{}); rec == nil || rec.Spec.HTTPResp.Body != "V0" {
		t.Fatalf("after test-1: want V0 (change not received), got %v", rec)
	}
	e.AdvanceWindow() // completed=2 (after test-2)
	if rec, _, _, _ := e.Decide(context.Background(), lane, &models.Mock{}); rec == nil || rec.Spec.HTTPResp.Body != "V1" {
		t.Fatalf("after test-2: want V1, got %v", rec)
	}
}

func TestEpochIsReselectableNotConsumed(t *testing.T) {
	e := newTestEngine(&fakeParser{matches: true, shapeOK: true, empty: []byte("KA")})
	e.Load([]*models.Mock{asyncMock("L", 1, 0, "V0")})
	lane := models.AsyncLane{Name: "L", Type: "fake", ThrottleMs: 10} // keep the suite fast; default is 1s
	for i := 0; i < 3; i++ {
		if rec, _, _, _ := e.Decide(context.Background(), lane, &models.Mock{}); rec == nil || rec.Spec.HTTPResp.Body != "V0" {
			t.Fatalf("poll %d: epoch must be re-selectable, got %v", i, rec)
		}
	}
}

func TestNotHandledWhenNoEpochEffective(t *testing.T) {
	e := newTestEngine(&fakeParser{matches: true, shapeOK: true, empty: []byte("KA")})
	e.Load([]*models.Mock{asyncMock("L", 1, 5, "late")})                                     // first epoch at pos 5
	lane := models.AsyncLane{Name: "L", Type: "fake", ThrottleMs: 10}                        // keep the suite fast; default is 1s
	rec, handled, streamPresent, err := e.Decide(context.Background(), lane, &models.Mock{}) // completed=0 < 5
	if err != nil || rec != nil || handled || !streamPresent {
		t.Fatalf("no epoch effective yet: want not-handled with streamPresent=true, got rec=%v handled=%v streamPresent=%v err=%v",
			rec, handled, streamPresent, err)
	}
}

func TestGatedByAnchorPosition(t *testing.T) {
	e := newTestEngine(&fakeParser{matches: true, shapeOK: true, empty: []byte("KA")})
	e.Load([]*models.Mock{asyncMock("L", 1, 1, "after-T1")})          // anchorPos=1
	lane := models.AsyncLane{Name: "L", Type: "fake", ThrottleMs: 10} // keep the suite fast; default is 1s

	rec, handled, streamPresent, err := e.Decide(context.Background(), lane, &models.Mock{}) // completed=0 -> not armed
	if err != nil || rec != nil || handled || !streamPresent {
		t.Fatalf("before anchor: want not-handled with streamPresent=true, got rec=%v handled=%v streamPresent=%v err=%v",
			rec, handled, streamPresent, err)
	}
	e.OnTestComplete() // completed=1
	rec, handled, streamPresent, err = e.Decide(context.Background(), lane, &models.Mock{})
	if err != nil || !handled || !streamPresent || rec == nil || rec.Spec.HTTPResp.Body != "after-T1" {
		t.Fatalf("after anchor: want the mock, got rec=%v handled=%v streamPresent=%v err=%v",
			rec, handled, streamPresent, err)
	}
}

func TestStartupArmedImmediately(t *testing.T) {
	e := newTestEngine(&fakeParser{matches: true, shapeOK: true, empty: []byte("KA")})
	e.Load([]*models.Mock{asyncMock("L", 1, 0, "boot")})                                                                      // anchorPos=0 (startup)
	rec, _, _, _ := e.Decide(context.Background(), models.AsyncLane{Name: "L", Type: "fake", ThrottleMs: 10}, &models.Mock{}) // small throttle: keep the suite fast
	if rec == nil || rec.Spec.HTTPResp.Body != "boot" {
		t.Fatalf("startup mock should be armed immediately, got %v", rec)
	}
}

func TestShapeMismatchServesAndFlags(t *testing.T) {
	e := newTestEngine(&fakeParser{matches: true, shapeOK: false, empty: []byte("KA")})
	e.Load([]*models.Mock{asyncMock("L", 1, 0, "a")})
	rec, _, _, _ := e.Decide(context.Background(), models.AsyncLane{Name: "L", Type: "fake", ThrottleMs: 10}, &models.Mock{}) // small throttle: keep the suite fast
	if rec == nil {
		t.Fatal("mismatch must still serve the recorded mock")
	}
	if snap := e.Report(); snap.Flag != 1 || snap.Pass != 0 {
		t.Fatalf("want 1 flag 0 pass, got %+v", snap)
	}
}

// Pluggability proof: a SECOND, different fake parser drives the same engine
// with zero engine changes.
type otherFake struct{ fakeParser }

func TestPluggableSecondTransport(t *testing.T) {
	lane := models.AsyncLane{Name: "K", Type: "other", ThrottleMs: 10} // keep the suite fast; default is 1s
	e := NewEngine(zap.NewNop(), []models.AsyncLane{lane},
		map[string]AsyncParser{"other": &otherFake{fakeParser{matches: true, shapeOK: true, empty: []byte("EK")}}})
	e.Load([]*models.Mock{asyncMock("K", 1, 0, "kafka-ish")})
	rec, _, _, _ := e.Decide(context.Background(), lane, &models.Mock{})
	if rec == nil || rec.Spec.HTTPResp.Body != "kafka-ish" {
		t.Fatalf("engine must serve any transport unchanged, got %v", rec)
	}
}

// TestLaneForFirstDeclaredWins proves LaneFor is deterministic when more than
// one lane's parser could match the same live request: the FIRST lane passed
// to NewEngine must always win, regardless of Go's randomized map iteration
// order over e.lanes.
func TestLaneForFirstDeclaredWins(t *testing.T) {
	first := models.AsyncLane{Name: "first", Type: "fake"}
	second := models.AsyncLane{Name: "second", Type: "fake2"}
	e := NewEngine(zap.NewNop(), []models.AsyncLane{first, second}, map[string]AsyncParser{
		"fake":  &fakeParser{matches: true, shapeOK: true, empty: []byte("KA1")},
		"fake2": &fakeParser{matches: true, shapeOK: true, empty: []byte("KA2")},
	})
	for i := 0; i < 20; i++ {
		got, ok := e.LaneFor(&models.Mock{})
		if !ok || got.Name != "first" {
			t.Fatalf("iteration %d: want first-declared lane %q, got %+v (ok=%v)", i, first.Name, got, ok)
		}
	}
}

type holdStub struct{}

func (holdStub) MatchesLane(*models.Mock, models.AsyncLane) bool { return true }
func (holdStub) MatchRequestShape(_ context.Context, _, _ *models.Mock, _ models.AsyncLane) (bool, string) {
	return true, ""
}
func (holdStub) ResponseValueKey(*models.Mock, models.AsyncLane) string { return "" }

// TestLaneForResolvesByBaseType proves LaneFor routes a "httpPoll" lane's live
// request to the parser registered under its base type "http" — without a
// parser separately registered under the raw "httpPoll" key. Without this,
// LaneFor would never match a poll lane and the hold in Decide could never
// engage.
func TestLaneForResolvesByBaseType(t *testing.T) {
	lane := models.AsyncLane{Name: "L", Type: "httpPoll"}
	e := NewEngine(zap.NewNop(), []models.AsyncLane{lane}, map[string]AsyncParser{"http": holdStub{}})
	got, ok := e.LaneFor(&models.Mock{})
	if !ok || got.Name != "L" {
		t.Fatalf("want LaneFor to resolve httpPoll lane via base type %q, got ok=%v lane=%+v", "http", ok, got)
	}
}

// TestNonPollServesReselectableCurrentEpoch pins the intended NON-poll lane
// behavior after the value-epoch change (see Decide's scope note): a non-poll
// lane (IsPoll() == false) serves the current epoch — last with AnchorPos <=
// completed — RE-SELECTABLY, so repeated requests re-serve it rather than
// consuming each entry once and keep-aliving on drain (the old cursor model).
// This guards Decide's all-lanes selection scope so a later change can't
// silently revert non-poll lanes to one-shot ordered delivery.
func TestNonPollServesReselectableCurrentEpoch(t *testing.T) {
	e := newTestEngine(&fakeParser{matches: true, shapeOK: true, empty: []byte("KA")})
	lane := models.AsyncLane{Name: "L", Type: "fake"} // non-poll: IsPoll() == false
	e.Load([]*models.Mock{
		asyncMock("L", 1, 0, "A"), // epoch effective from pos 0
		asyncMock("L", 2, 1, "B"), // epoch effective from pos 1
	})
	// completed=0: current epoch is A, served on EVERY request (re-selectable,
	// never consumed, never keep-alived on "drain").
	for i := 0; i < 3; i++ {
		rec, handled, _, _ := e.Decide(context.Background(), lane, &models.Mock{})
		if !handled || rec == nil || rec.Spec.HTTPResp.Body != "A" {
			t.Fatalf("req %d @completed=0: want re-selectable A, got rec=%v handled=%v", i, rec, handled)
		}
	}
	// advance to completed=1: current epoch becomes B, also re-selectable.
	e.AdvanceWindow() // windowSeen; completed stays 0
	e.AdvanceWindow() // completed=1
	for i := 0; i < 3; i++ {
		rec, _, _, _ := e.Decide(context.Background(), lane, &models.Mock{})
		if rec == nil || rec.Spec.HTTPResp.Body != "B" {
			t.Fatalf("req %d @completed=1: want re-selectable B, got %v", i, rec)
		}
	}
}

// One Engine serves a whole replay run, but StoreMocks — the only thing that
// feeds it — runs once per TEST-SET. Load therefore has to REPLACE.
//
// The corpus must be replaced, not merged: a surviving set-A epoch stays in the
// same lane timeline and, because currentEpoch takes the last entry effective
// at the cursor, can silently answer for set B. Set B here deliberately has NO
// epoch effective at boot, so an inherited set-A epoch is observable.
func TestLoadReplacesThePreviousTestSetsCorpus(t *testing.T) {
	e := newTestEngine(&fakeParser{matches: true, shapeOK: true, empty: []byte("KA")})
	lane := models.AsyncLane{Name: "L", Type: "fake", ThrottleMs: 10}

	e.Load([]*models.Mock{asyncMock("L", 1, 0, "SET-A")})
	if rec, _, _, _ := e.Decide(context.Background(), lane, &models.Mock{}); rec == nil || rec.Spec.HTTPResp.Body != "SET-A" {
		t.Fatalf("precondition: set A must serve SET-A, got %v", rec)
	}

	// Set B's timeline starts at position 2 — nothing is effective at boot.
	e.Load([]*models.Mock{asyncMock("L", 2, 2, "SET-B")})

	rec, handled, streamPresent, err := e.Decide(context.Background(), lane, &models.Mock{})
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if rec != nil || handled || !streamPresent {
		t.Fatalf("set B boot served rec=%v handled=%v streamPresent=%v, want not-handled with streamPresent=true: set A's corpus survived "+
			"the new set's Load and is answering for it", rec, handled, streamPresent)
	}
}

// AnchorPos is recorded per test-set and always starts at 0, but `completed`
// counts test windows for the WHOLE RUN. Entering set B with a carried count
// makes currentEpoch open mid-timeline, so set B's boot value is never served.
func TestLoadRewindsTheEpochCursor(t *testing.T) {
	e := newTestEngine(&fakeParser{matches: true, shapeOK: true, empty: []byte("KA")})
	lane := models.AsyncLane{Name: "L", Type: "fake", ThrottleMs: 10}

	e.Load([]*models.Mock{asyncMock("L", 1, 0, "A0")})
	e.AdvanceWindow() // first window: windowSeen, completed stays 0
	e.AdvanceWindow() // completed=1
	e.AdvanceWindow() // completed=2

	e.Load([]*models.Mock{
		asyncMock("L", 1, 0, "B0"),
		asyncMock("L", 2, 1, "B1"),
	})
	e.AdvanceWindow() // set B's FIRST window must not count as a completed test

	rec, _, _, _ := e.Decide(context.Background(), lane, &models.Mock{})
	if rec == nil {
		t.Fatal("set B: nothing served at boot")
	}
	if got := rec.Spec.HTTPResp.Body; got != "B0" {
		// B1 sits at pos 1, so an off-by-one is observable here: carrying
		// windowSeen makes set B's first window count as a completed test and
		// every epoch in the set fires one test early.
		t.Fatalf("set B boot served %q, want B0: the completed counter carried %d "+
			"tests over from the previous set, so the cursor started mid-timeline",
			got, e.CompletedForTest())
	}
}

// A poll parked in holdThrottle captured its *laneStream before releasing e.mu.
// The next test-set's Load replaces e.streams and broadcasts, waking it — and
// the captured pointer would serve the PREVIOUS set's boot value against the
// rewound cursor. Decide must re-read the stream after the hold.
func TestPollParkedAcrossLoadDoesNotServeThePreviousCorpus(t *testing.T) {
	e := newTestEngine(&fakeParser{matches: true, shapeOK: true, empty: []byte("KA")})
	// A long throttle so the poll is genuinely parked when Load lands.
	lane := models.AsyncLane{Name: "L", Type: "fakePoll", ThrottleMs: 5000}

	e.Load([]*models.Mock{asyncMock("L", 1, 0, "SET-A-BOOT")})

	type res struct {
		rec           *models.Mock
		handled       bool
		streamPresent bool
		err           error
	}
	done := make(chan res, 1)
	go func() {
		rec, handled, streamPresent, err := e.Decide(context.Background(), lane, &models.Mock{})
		done <- res{rec, handled, streamPresent, err}
	}()

	// Let the poll reach the hold, then swap in a set with nothing at boot.
	time.Sleep(50 * time.Millisecond)
	swapped := time.Now()
	e.Load([]*models.Mock{asyncMock("L", 2, 2, "SET-B")})

	select {
	case r := <-done:
		// The poll must be woken BY the Load, not merely outlive the 5s
		// throttle — otherwise this test passes even with Load's Broadcast
		// removed, and equally if the goroutine parked after the swap.
		if waited := time.Since(swapped); waited > time.Second {
			t.Fatalf("poll took %v to return: it timed out on the throttle rather than "+
				"being woken by Load's broadcast, so this test proved nothing", waited)
		}
		if r.err != nil || r.rec != nil || r.handled || !r.streamPresent {
			t.Fatalf("parked poll returned rec=%v handled=%v streamPresent=%v err=%v from the previous test-set's stream after "+
				"Load replaced it; want not-handled with streamPresent=true", r.rec, r.handled, r.streamPresent, r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("parked poll never returned; the Load broadcast did not wake it")
	}
}

// A lane with no recorded stream NEVER fabricates an answer: Decide returns
// handled=false, streamPresent=false (pacing poll lanes with holdThrottle so
// tight retry loops cannot flood the fallback path) and lets the caller fall
// through to standard mock matching / open-at-stop hold / 502 miss.
func TestNotHandledWhenNoStream(t *testing.T) {
	t.Run("non-poll lane returns immediately with not-handled and streamPresent=false", func(t *testing.T) {
		lane := models.AsyncLane{Name: "L", Type: "fake", ThrottleMs: 5000}
		e := NewEngine(zap.NewNop(), []models.AsyncLane{lane},
			map[string]AsyncParser{"fake": &fakeParser{matches: true, shapeOK: true}})

		start := time.Now()
		rec, handled, streamPresent, err := e.Decide(context.Background(), lane, &models.Mock{})
		elapsed := time.Since(start)
		if err != nil || rec != nil || handled || streamPresent {
			t.Fatalf("Decide with no stream: got rec=%v handled=%v streamPresent=%v err=%v; want nil, false, false, nil",
				rec, handled, streamPresent, err)
		}
		if elapsed >= 500*time.Millisecond {
			t.Fatalf("non-poll lane with no stream should not wait on throttle, took %v", elapsed)
		}
	})

	t.Run("httpPoll lane paces via holdThrottle then returns not-handled and streamPresent=false", func(t *testing.T) {
		lane := models.AsyncLane{Name: "config-watch", Type: "httpPoll", ThrottleMs: 80}
		e := NewEngine(zap.NewNop(), []models.AsyncLane{lane},
			map[string]AsyncParser{"http": &fakeParser{matches: true, shapeOK: true}})

		start := time.Now()
		rec, handled, streamPresent, err := e.Decide(context.Background(), lane, &models.Mock{})
		elapsed := time.Since(start)
		if err != nil || rec != nil || handled || streamPresent {
			t.Fatalf("Decide with no stream: got rec=%v handled=%v streamPresent=%v err=%v; want nil, false, false, nil",
				rec, handled, streamPresent, err)
		}
		if elapsed < 60*time.Millisecond {
			t.Fatalf("httpPoll lane with no stream must be paced by holdThrottle (~80ms), returned in %v", elapsed)
		}
	})
}

// A poll parked in holdThrottle whose next test-set's Load swaps in an empty
// corpus (no stream for the lane) wakes promptly and returns handled=false,
// streamPresent=false instead of serving the previous set's epoch or making up
// a synthetic 204.
func TestPollParkedAcrossLoadWithEmptyCorpusReturnsNotHandled(t *testing.T) {
	e := newTestEngine(&fakeParser{matches: true, shapeOK: true})
	lane := models.AsyncLane{Name: "L", Type: "fakePoll", ThrottleMs: 5000}

	e.Load([]*models.Mock{asyncMock("L", 1, 0, "SET-A-BOOT")})

	type res struct {
		rec           *models.Mock
		handled       bool
		streamPresent bool
		err           error
	}
	done := make(chan res, 1)
	go func() {
		rec, handled, streamPresent, err := e.Decide(context.Background(), lane, &models.Mock{})
		done <- res{rec, handled, streamPresent, err}
	}()

	time.Sleep(50 * time.Millisecond)
	swapped := time.Now()
	e.Load(nil)

	select {
	case r := <-done:
		if waited := time.Since(swapped); waited > time.Second {
			t.Fatalf("poll took %v to return after empty Load; expected prompt wake", waited)
		}
		if r.err != nil || r.rec != nil || r.handled || r.streamPresent {
			t.Fatalf("parked poll after empty Load: got rec=%v handled=%v streamPresent=%v err=%v; want nil, false, false, nil",
				r.rec, r.handled, r.streamPresent, r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("parked poll never returned; empty Load did not wake it")
	}
}
