package replay

import (
	"reflect"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

func TestFailTestsWithMisses_RulingC9(t *testing.T) {
	valueDiff := models.UnmatchedCall{
		Protocol:      "HTTP",
		ActualSummary: "POST /orders",
		ClosestMock:   "mock-1",
		MatchPhase:    models.MatchPhaseBody,
		Kind:          models.MissInTest,
	}
	unrecordedNoMocks := models.UnmatchedCall{
		Protocol:      "HTTP",
		ActualSummary: "POST /telemetry",
		MatchPhase:    models.MatchPhaseNoMocks,
		Kind:          models.MissInTest,
	}
	unrecordedOtherRoute := models.UnmatchedCall{
		Protocol:              "HTTP",
		ActualSummary:         "GET /metrics",
		ClosestMock:           "mock-2",
		ClosestOnAnotherRoute: true,
		MatchPhase:            models.MatchPhaseSchema,
		Kind:                  models.MissInTest,
	}
	unrecordedOutOfScope := models.UnmatchedCall{
		Protocol:         "HTTP",
		ActualSummary:    "GET /health",
		ClosestMock:      "mock-3",
		DestinationScope: models.DestinationScopeNotInComparedSet,
		MatchPhase:       models.MatchPhaseSchema,
		Kind:             models.MissInTest,
	}

	results := []models.TestResult{
		{
			TestCaseID:  "swallowed-value-diff",
			Status:      models.TestStatusPassed,
			FailureInfo: models.FailureInfo{UnmatchedCalls: []models.UnmatchedCall{valueDiff}},
		},
		{
			TestCaseID:  "swallowed-no-mocks",
			Status:      models.TestStatusPassed,
			FailureInfo: models.FailureInfo{UnmatchedCalls: []models.UnmatchedCall{unrecordedNoMocks}},
		},
		{
			TestCaseID:  "swallowed-other-route",
			Status:      models.TestStatusPassed,
			FailureInfo: models.FailureInfo{UnmatchedCalls: []models.UnmatchedCall{unrecordedOtherRoute}},
		},
		{
			TestCaseID:  "swallowed-other-dest",
			Status:      models.TestStatusPassed,
			FailureInfo: models.FailureInfo{UnmatchedCalls: []models.UnmatchedCall{unrecordedOutOfScope}},
		},
	}

	got := failTestsWithMisses(results)
	if !reflect.DeepEqual(got, []string{"swallowed-value-diff"}) {
		t.Fatalf("failTestsWithMisses = %v; want [swallowed-value-diff]", got)
	}
	if results[0].Status != models.TestStatusFailed {
		t.Fatalf("swallowed-value-diff status = %s; want FAILED", results[0].Status)
	}
	for _, idx := range []int{1, 2, 3} {
		if results[idx].Status != models.TestStatusPassed {
			t.Fatalf("%s status = %s; want PASSED (unrecorded counterpart stays as in v3.13.23)", results[idx].TestCaseID, results[idx].Status)
		}
	}
}
