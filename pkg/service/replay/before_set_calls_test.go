package replay

import (
	"strings"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// A call the application makes as it starts, before its set's first test,
// that no mock answered fails the set under KEPLOY_PROVEN=1 (charging no test)
// and is reported in TestReport.OutsideTestMisses with ONE clear Info notice
// without failing the set when KEPLOY_PROVEN is unset.

// beforeFirst is the first test's read: the write the application made as it
// started, which no mock answered, handed over as the set's.
func beforeFirst() ([]models.UnmatchedCall, error) {
	return []models.UnmatchedCall{{Protocol: "Mongo", ActualSummary: "insert on events", Destination: "mongo:27017",
		Kind: models.MissOutsideTest, BeforeSet: true}}, nil
}

func TestRunTestSet_ACallBeforeTheFirstTestThatNoMockAnsweredFailsTheSetUnderProven(t *testing.T) {
	provenOn(t, true)
	h := newPartialRunHarness(t, 2, 0)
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
	if status != models.TestSetStatusFailed || rep.Status != string(models.TestSetStatusFailed) {
		t.Fatalf("status %s (report %s); a call before the first test must fail the set under KEPLOY_PROVEN=1", status, rep.Status)
	}
	if len(rep.UnclaimedCalls) != 1 || rep.UnclaimedCalls[0].ActualSummary != "insert on events" || !rep.UnclaimedCalls[0].BeforeSet {
		t.Fatalf("unclaimed calls %+v; want the BeforeSet insert", rep.UnclaimedCalls)
	}
	if !strings.Contains(rep.FailureReason, "the application made 1 call(s) before the set's first test that no mock answered") {
		t.Fatalf("failure reason %q does not name the before-first-test call", rep.FailureReason)
	}
	if len(rep.OutsideTestMisses) != 0 {
		t.Fatalf("outsideTestMisses %+v; want none when BeforeSet already failed the set", rep.OutsideTestMisses)
	}
	if h.replayer.notJudged("test-set-0") {
		t.Fatal("the set is marked not judged; it was judged, FAILED")
	}
}

// Made before the first test and after the last: under KEPLOY_PROVEN=1 the
// before-first-test call fails the set in UnclaimedCalls while the
// after-last-test call is named in OutsideTestMisses.
func TestRunTestSet_CallsBeforeTheFirstTestAndAfterTheLastAreBothNamed(t *testing.T) {
	provenOn(t, true)
	h := newPartialRunHarness(t, 2, 0)
	h.instr.mockErrorsFor = misses(beforeFirst, nil, afterLast)

	if status := h.run(t); status != models.TestSetStatusFailed {
		t.Fatalf("status %s, want FAILED under KEPLOY_PROVEN=1", status)
	}
	rep := h.report.report
	if len(rep.UnclaimedCalls) != 1 || !rep.UnclaimedCalls[0].BeforeSet || rep.UnclaimedCalls[0].ActualSummary != "insert on events" {
		t.Fatalf("unclaimed calls %+v; want the BeforeSet insert", rep.UnclaimedCalls)
	}
	if len(rep.OutsideTestMisses) != 1 || rep.OutsideTestMisses[0].When != models.OutsideAfterLastTest || rep.OutsideTestMisses[0].Protocol != "HTTP" {
		t.Fatalf("outsideTestMisses %+v; want only after_last_test HTTP publish", rep.OutsideTestMisses)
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
	provenOn(t, false)
	var b setCalls
	calls, _ := beforeFirst()
	own := models.UnmatchedCall{Protocol: "HTTP", ActualSummary: "GET /own"}
	rest := b.take(append(calls, own))
	if len(rest) != 1 || rest[0].ActualSummary != "GET /own" {
		t.Fatalf("the test keeps %+v; want only its own call", rest)
	}
	if got := b.failing(); len(got) != 0 {
		t.Fatalf("with KEPLOY_PROVEN off, before-set call must not be in failing(): %+v", got)
	}
	if got := b.outside(false); len(got) != 1 || got[0].ActualSummary != "insert on events" {
		t.Fatalf("with KEPLOY_PROVEN off, outside(false) holds %+v; want the insert", got)
	}
	provenOn(t, true)
	if got := b.failing(); len(got) != 1 || got[0].ActualSummary != "insert on events" {
		t.Fatalf("with KEPLOY_PROVEN=1, failing() holds %+v; want the insert", got)
	}
	if got := b.outside(true); len(got) != 0 {
		t.Fatalf("with KEPLOY_PROVEN=1, outside(true) holds %+v; want empty", got)
	}
	b.reset()
	if got := b.failing(); len(got) != 0 {
		t.Fatalf("after the reset failing() holds %+v; want nothing", got)
	}
	if got := b.outside(false); len(got) != 0 {
		t.Fatalf("after the reset outside(false) holds %+v; want nothing", got)
	}
}

// A set run again (as a run's next set is) starts with none of the previous
// run's calls made before its first test.
func TestRunTestSet_ACallBeforeTheFirstTestIsNotTheNextSetsToo(t *testing.T) {
	provenOn(t, true)
	h := newPartialRunHarness(t, 2, 0)
	h.instr.mockErrorsFor = misses(beforeFirst)
	if status := h.runServing(t); status != models.TestSetStatusFailed {
		t.Fatalf("status %s, want FAILED under KEPLOY_PROVEN=1", status)
	}
	if len(h.report.report.UnclaimedCalls) != 1 {
		t.Fatalf("first run UnclaimedCalls %+v; want 1", h.report.report.UnclaimedCalls)
	}
	h.instr.mockErrorsFor = misses()
	if status := h.runServing(t); status != models.TestSetStatusPassed {
		t.Fatalf("the next run of the set is %s (reason %q)", status, h.report.report.FailureReason)
	}
	if len(h.report.report.UnclaimedCalls) != 0 || len(h.report.report.OutsideTestMisses) != 0 {
		t.Fatalf("next run unclaimed=%+v outside=%+v; previous run's BeforeSet call must not leak", h.report.report.UnclaimedCalls, h.report.report.OutsideTestMisses)
	}
}

func TestSetCalls_BeforeSetSwitchProvenVsDefault(t *testing.T) {
	t.Run("proven_on_fails_set_and_omits_from_outside", func(t *testing.T) {
		provenOn(t, true)
		var sc setCalls
		calls, _ := beforeFirst()
		sc.take(calls)
		if got := sc.failing(); len(got) != 1 || !got[0].BeforeSet || got[0].ActualSummary != "insert on events" {
			t.Fatalf("KEPLOY_PROVEN=1: failing() = %+v; want BeforeSet call", got)
		}
		if got := sc.outside(true); len(got) != 0 {
			t.Fatalf("KEPLOY_PROVEN=1: outside(true) = %+v; want empty (reported via failing/UnclaimedCalls)", got)
		}
		h := newPartialRunHarness(t, 2, 0)
		h.instr.mockErrorsFor = misses(beforeFirst)
		status := h.run(t)
		rep := h.report.report
		if status != models.TestSetStatusFailed || rep.Status != string(models.TestSetStatusFailed) {
			t.Fatalf("KEPLOY_PROVEN=1: status=%s report=%s; want FAILED", status, rep.Status)
		}
		if len(rep.UnclaimedCalls) != 1 || !rep.UnclaimedCalls[0].BeforeSet {
			t.Fatalf("KEPLOY_PROVEN=1: UnclaimedCalls=%+v; want 1 BeforeSet call", rep.UnclaimedCalls)
		}
		if !strings.Contains(rep.FailureReason, "the application made 1 call(s) before the set's first test that no mock answered") {
			t.Fatalf("KEPLOY_PROVEN=1: FailureReason=%q; want before-first-test wording", rep.FailureReason)
		}
		if len(rep.OutsideTestMisses) != 0 {
			t.Fatalf("KEPLOY_PROVEN=1: OutsideTestMisses=%+v; want none (already in UnclaimedCalls)", rep.OutsideTestMisses)
		}
	})

	t.Run("proven_off_keeps_before_set_report_only", func(t *testing.T) {
		provenOn(t, false)
		var sc setCalls
		calls, _ := beforeFirst()
		sc.take(calls)
		if got := sc.failing(); len(got) != 0 {
			t.Fatalf("KEPLOY_PROVEN=0: failing() = %+v; want empty", got)
		}
		if got := sc.outside(false); len(got) != 1 || !got[0].BeforeSet {
			t.Fatalf("KEPLOY_PROVEN=0: outside(false) = %+v; want 1 BeforeSet notice", got)
		}
		h := newPartialRunHarness(t, 2, 0)
		core, logs := observer.New(zap.InfoLevel)
		h.replayer.logger = zap.New(core)
		h.instr.mockErrorsFor = misses(beforeFirst)
		status := h.run(t)
		rep := h.report.report
		if status != models.TestSetStatusPassed || rep.Status != string(models.TestSetStatusPassed) {
			t.Fatalf("KEPLOY_PROVEN=0: status=%s report=%s; want PASSED", status, rep.Status)
		}
		if len(rep.UnclaimedCalls) != 0 {
			t.Fatalf("KEPLOY_PROVEN=0: UnclaimedCalls=%+v; want empty", rep.UnclaimedCalls)
		}
		if len(rep.OutsideTestMisses) != 1 || rep.OutsideTestMisses[0].When != models.OutsideBeforeFirstTest {
			t.Fatalf("KEPLOY_PROVEN=0: OutsideTestMisses=%+v; want 1 before_first_test notice", rep.OutsideTestMisses)
		}
		if n := logs.FilterMessageSnippet("outside every test got no recorded answer (fail nothing)").Len(); n != 1 {
			t.Fatalf("KEPLOY_PROVEN=0: got %d Info outside-test summary lines, want 1", n)
		}
	})
}
