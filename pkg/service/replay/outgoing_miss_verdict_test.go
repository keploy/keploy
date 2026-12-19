package replay

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

func TestOutgoingMockMissesReportedWithoutFailingTestVerdict(t *testing.T) {
	miss := models.UnmatchedCall{
		Protocol:      "HTTP",
		ActualSummary: "GET /external/status",
		MatchPhase:    models.MatchPhaseExhausted,
	}
	results := []models.TestResult{{
		TestCaseID: "test-1",
		Status:     models.TestStatusPassed,
		FailureInfo: models.FailureInfo{
			UnmatchedCalls: []models.UnmatchedCall{miss},
		},
	}}

	if failed := failTestsWithMisses(results); len(failed) != 0 {
		t.Fatalf("failTestsWithMisses failed %v, want nil", failed)
	}
	if results[0].Status != models.TestStatusPassed {
		t.Fatalf("test status = %s, want PASSED", results[0].Status)
	}
	if len(results[0].FailureInfo.UnmatchedCalls) != 1 {
		t.Fatalf("outgoing mock miss was lost from FailureInfo.UnmatchedCalls: %+v", results[0].FailureInfo.UnmatchedCalls)
	}

	// Set verdict counts and tally must keep the test PASSED while preserving
	// the reported outgoing miss in FailureInfo.UnmatchedCalls.
	passed, failedCount, obsolete, ignored := verdictCounts(results)
	if passed != 1 || failedCount != 0 || obsolete != 0 || ignored != 0 {
		t.Fatalf("verdictCounts = (%d,%d,%d,%d), want (1,0,0,0)", passed, failedCount, obsolete, ignored)
	}
	tally := tallyFromVerdicts(setTally{success: 1, status: models.TestSetStatusPassed}, results, true)
	if tally.status != models.TestSetStatusPassed || tally.success != 1 || tally.failure != 0 {
		t.Fatalf("tallyFromVerdicts = %+v, want PASSED with 1 success and 0 failure", tally)
	}
	if len(results[0].FailureInfo.UnmatchedCalls) != 1 {
		t.Fatalf("reported outgoing miss was lost, got %+v", results[0].FailureInfo.UnmatchedCalls)
	}
}
