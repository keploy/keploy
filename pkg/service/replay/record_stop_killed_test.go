package replay

import (
	"context"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

// cutRecordingConf is a test-set config that says its recording's stop had to
// kill the app (models.TestSet.RecordStopKilled).
type cutRecordingConf struct {
	prTestSetConf
	why string
}

func (c cutRecordingConf) Read(context.Context, string) (*models.TestSet, error) {
	return &models.TestSet{RecordStopKilled: c.why}, nil
}

const recordingKill = "keploy stopped the application at the recording's end and a process of it had not exited 3s later (the grace keploy's stop gives each of its process groups), so keploy killed it"

// An outside-of-test call after the set's last test (even when the recording's
// stop had to kill the app) is reported in TestReport.OutsideTestMisses and
// never fails or marks unjudged a set whose tests passed on their own calls.
func TestRunTestSet_ACallAfterTheLastTestOfARecordingItsStopCutIsNotJudged(t *testing.T) {
	provenOn(t, true)
	h := newPartialRunHarness(t, 2, 0)
	h.replayer.testSetConf = cutRecordingConf{why: recordingKill}
	var reads atomic.Int32
	h.instr.mockErrorsFor = counted(&reads, misses(nil, nil, afterLast))

	status := h.run(t)

	rep := h.report.report
	if status != models.TestSetStatusPassed || rep.Status != string(models.TestSetStatusPassed) {
		t.Fatalf("status %s (report %s); an outside-of-test call after the last test must not fail or unjudge a set whose tests passed", status, rep.Status)
	}
	if h.replayer.notJudged("test-set-0") {
		t.Fatal("the set is marked not judged; it was judged, PASSED")
	}
	if len(rep.UnclaimedCalls) != 0 {
		t.Fatalf("unclaimed calls %+v; want none", rep.UnclaimedCalls)
	}
	if len(rep.OutsideTestMisses) != 1 || rep.OutsideTestMisses[0].When != models.OutsideAfterLastTest {
		t.Fatalf("outsideTestMisses %+v; want the publish named after_last_test", rep.OutsideTestMisses)
	}

	h = newPartialRunHarness(t, 2, 0)
	h.replayer.testSetConf = cutRecordingConf{why: recordingKill}
	h.instr.mockErrorsFor = misses(nil, nil, nil)
	if status := h.run(t); status != models.TestSetStatusPassed || h.replayer.notJudged("test-set-0") {
		t.Fatalf("no call after the last test: status %s, not judged %v; want PASSED, judged", status, h.replayer.notJudged("test-set-0"))
	}
}
