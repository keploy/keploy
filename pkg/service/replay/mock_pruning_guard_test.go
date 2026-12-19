package replay

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

// connRefusedResult builds a TestResult shaped exactly like CreateFailedTestResult
// produces for a request the app never answered: synthetic status_code 0 plus the
// AppConnectionError category on the TOP-LEVEL FailureInfo.
func connRefusedResult(name string) models.TestResult {
	return models.TestResult{
		Name:   name,
		Status: models.TestStatusFailed,
		FailureInfo: models.FailureInfo{
			Risk:     models.High,
			Category: []models.FailureCategory{models.AppConnectionError},
		},
	}
}

func mockDiffResult(name string) models.TestResult {
	return models.TestResult{
		Name:   name,
		Status: models.TestStatusFailed,
		FailureInfo: models.FailureInfo{
			Risk:     models.High,
			Category: []models.FailureCategory{models.StatusCodeChanged},
		},
	}
}

func passedResult(name string) models.TestResult {
	return models.TestResult{Name: name, Status: models.TestStatusPassed}
}

// TestAnyAppConnectionError verifies detection reads the top-level FailureInfo —
// Result.FailureInfo is tagged json:"-" and is empty after a report-DB round-trip,
// so keying off it would silently never fire.
func TestAnyAppConnectionError(t *testing.T) {
	if !anyAppConnectionError([]models.TestResult{passedResult("a"), connRefusedResult("b")}) {
		t.Fatal("expected AppConnectionError to be detected on the top-level FailureInfo")
	}
	if anyAppConnectionError([]models.TestResult{passedResult("a"), mockDiffResult("b")}) {
		t.Fatal("a genuine mock-diff failure must not be reported as an app connection error")
	}
	if anyAppConnectionError(nil) {
		t.Fatal("no results must not report an app connection error")
	}

	// Category set ONLY on the non-serialized Result.FailureInfo must NOT count:
	// this pins the field-path choice so a refactor can't silently regress it.
	buried := models.TestResult{Name: "x", Status: models.TestStatusFailed}
	buried.Result.FailureInfo.Category = []models.FailureCategory{models.AppConnectionError}
	if anyAppConnectionError([]models.TestResult{buried}) {
		t.Fatal("must read TestResult.FailureInfo, not the json:\"-\" Result.FailureInfo")
	}
}
