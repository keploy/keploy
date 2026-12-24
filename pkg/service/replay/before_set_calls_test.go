package replay

import (
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// A call the application makes as it starts, before its set's first test,
// that no mock answered is reported in TestReport.OutsideTestMisses with ONE
// clear Info notice and charges no test; it never fails a set whose tests
// passed on their own calls.

// beforeFirst is the first test's read: the write the application made as it
// started, which no mock answered, handed over as the set's.
func beforeFirst() ([]models.UnmatchedCall, error) {
	return []models.UnmatchedCall{{Protocol: "Mongo", ActualSummary: "insert on events", Destination: "mongo:27017",
		Kind: models.MissOutsideTest, BeforeSet: true}}, nil
}

func TestRunTestSet_ACallBeforeTheFirstTestThatNoMockAnsweredIsNoticeOnly(t *testing.T) {
	provenOn(t, true)
	h := newPartialRunHarness(t, 2, 0)
	core, logs := observer.New(zap.InfoLevel)
	h.replayer.logger = zap.New(core)
	var reads atomic.Int32
	h.instr.mockErrorsFor = counted(&reads, misses(beforeFirst))

	status := h.run(t)

	rep := h.report.report
	for _, r := range rep.Tests {
		if r.Status != models.TestStatusPassed {
			t.Fatalf("test %s is %s; the call before the first test is no test's", r.TestCaseID, r.Status)
		}
		if len(r.FailureInfo.UnmatchedCalls) != 0 {
			t.Fatalf("the call before the first test was charged to %s: %+v", r.TestCaseID, r.FailureInfo.UnmatchedCalls)
		}
	}
	if reads.Load() != 3 {
		t.Fatalf("%d reads of the agent's misses; want one per test and one after the last, no more", reads.Load())
	}
	if status != models.TestSetStatusPassed || rep.Status != string(models.TestSetStatusPassed) {
		t.Fatalf("status %s (report %s); a call before the first test must not fail a set whose tests passed", status, rep.Status)
	}
	if len(rep.UnclaimedCalls) != 0 {
		t.Fatalf("unclaimed calls %+v; want none for outside-of-test startup call", rep.UnclaimedCalls)
	}
	if len(rep.OutsideTestMisses) != 1 || rep.OutsideTestMisses[0].Call != "insert on events" || rep.OutsideTestMisses[0].When != models.OutsideBeforeFirstTest {
		t.Fatalf("outsideTestMisses %+v; want the insert named before_first_test", rep.OutsideTestMisses)
	}
	if n := logs.FilterMessageSnippet("outside every test got no recorded answer (fail nothing)").Len(); n != 1 {
		t.Fatalf("got %d Info outside-test summary lines, want 1", n)
	}
	if h.replayer.notJudged("test-set-0") {
		t.Fatal("the set is marked not judged; it was judged, PASSED")
	}
}

// Made before the first test and after the last, both are named in
// OutsideTestMisses and neither fails a set whose tests passed.
func TestRunTestSet_CallsBeforeTheFirstTestAndAfterTheLastAreBothNamed(t *testing.T) {
	provenOn(t, true)
	h := newPartialRunHarness(t, 2, 0)
	h.instr.mockErrorsFor = misses(beforeFirst, nil, afterLast)

	if status := h.run(t); status != models.TestSetStatusPassed {
		t.Fatalf("status %s, want PASSED", status)
	}
	rep := h.report.report
	if len(rep.UnclaimedCalls) != 0 {
		t.Fatalf("unclaimed calls %+v; want none", rep.UnclaimedCalls)
	}
	if len(rep.OutsideTestMisses) != 2 {
		t.Fatalf("outsideTestMisses %+v; want both the before_first_test insert and after_last_test publish", rep.OutsideTestMisses)
	}
	if rep.OutsideTestMisses[0].When != models.OutsideBeforeFirstTest || rep.OutsideTestMisses[0].Call != "insert on events" {
		t.Fatalf("first outside miss %+v; want before_first_test insert on events", rep.OutsideTestMisses[0])
	}
	if rep.OutsideTestMisses[1].When != models.OutsideAfterLastTest || rep.OutsideTestMisses[1].Protocol != "HTTP" {
		t.Fatalf("second outside miss %+v; want after_last_test HTTP publish", rep.OutsideTestMisses[1])
	}
}

// A DNS miss, or a connection that sent no request, made as the application
// started counts against no set either.
func TestRunTestSet_AControlPlaneMissBeforeTheFirstTestLeavesTheSetGreen(t *testing.T) {
	provenOn(t, true)
	h := newPartialRunHarness(t, 2, 0)
	h.instr.mockErrorsFor = misses(func() ([]models.UnmatchedCall, error) {
		return []models.UnmatchedCall{
			{Protocol: "DNS", ActualSummary: "A mongo.", BeforeSet: true, Kind: models.MissOutsideTest},
			{Protocol: "TCP", MatchPhase: models.MatchPhaseNoRequest, BeforeSet: true, Kind: models.MissOutsideTest},
		}, nil
	})
	if status := h.run(t); status != models.TestSetStatusPassed {
		t.Fatalf("status %s; a control-plane miss before the first test counts against no set", status)
	}
	if calls := h.report.report.UnclaimedCalls; len(calls) != 0 {
		t.Fatalf("unclaimed calls %+v; want none", calls)
	}
}

// What one set's application missed before its first test is not the next
// set's.
func TestBeforeSetCallsAreTheSetsOwn(t *testing.T) {
	var b setCalls
	calls, _ := beforeFirst()
	own := models.UnmatchedCall{Protocol: "HTTP", ActualSummary: "GET /own"}
	rest := b.take(append(calls, own))
	if len(rest) != 1 || rest[0].ActualSummary != "GET /own" {
		t.Fatalf("the test keeps %+v; want only its own call", rest)
	}
	if got := b.failing(); len(got) != 0 {
		t.Fatalf("before-set call must not be in failing(): %+v", got)
	}
	if got := b.outside(true); len(got) != 1 || got[0].ActualSummary != "insert on events" {
		t.Fatalf("the set outside list holds %+v; want the insert", got)
	}
	b.reset()
	if got := b.outside(true); len(got) != 0 {
		t.Fatalf("after the reset the set holds %+v; want nothing", got)
	}
}

// A set run again (as a run's next set is) starts with none of the previous
// run's calls made before its first test.
func TestRunTestSet_ACallBeforeTheFirstTestIsNotTheNextSetsToo(t *testing.T) {
	provenOn(t, true)
	h := newPartialRunHarness(t, 2, 0)
	h.instr.mockErrorsFor = misses(beforeFirst)
	if status := h.runServing(t); status != models.TestSetStatusPassed {
		t.Fatalf("status %s, want PASSED", status)
	}
	if len(h.report.report.OutsideTestMisses) != 1 {
		t.Fatalf("first run outsideTestMisses %+v; want 1", h.report.report.OutsideTestMisses)
	}
	h.instr.mockErrorsFor = misses()
	if status := h.runServing(t); status != models.TestSetStatusPassed {
		t.Fatalf("the next run of the set is %s (reason %q)", status, h.report.report.FailureReason)
	}
	if len(h.report.report.OutsideTestMisses) != 0 {
		t.Fatalf("next run outsideTestMisses %+v; the previous run's call before its first test is not its", h.report.report.OutsideTestMisses)
	}
}
