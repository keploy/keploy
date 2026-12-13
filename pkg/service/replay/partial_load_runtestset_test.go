package replay

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

type partialLoadTestDB struct {
	*prTestDB
	err error
}

func (d *partialLoadTestDB) GetTestCases(context.Context, string) ([]*models.TestCase, error) {
	return d.cases, d.err
}

func TestRunTestSet_PartialLoadRunsValidTestsAndFailsSet(t *testing.T) {
	h := newPartialRunHarness(t, 2, 0)
	h.replayer.config.Test.RemoveUnusedMocks = true
	h.replayer.testDB = &partialLoadTestDB{
		prTestDB: &prTestDB{cases: h.cases},
		err: &models.PartialTestLoadError{
			TestSetID: "test-set-0",
			Files: []models.UnreadableTestCase{{
				Name: "test-bad",
				File: "test-bad.yaml",
				Err:  errors.New("yaml: map merge requires map or sequence of maps"),
			}},
		},
	}

	status, err := h.replayer.RunTestSet(context.Background(), "test-set-0", "test-run-partial", false)
	if err != nil {
		t.Fatalf("RunTestSet returned unexpected error: %v", err)
	}
	if status != models.TestSetStatusFailed {
		t.Fatalf("status = %s, want %s (must not report false PASSED on partial load)", status, models.TestSetStatusFailed)
	}

	h.report.mu.Lock()
	rep := h.report.report
	h.report.mu.Unlock()
	if rep == nil {
		t.Fatal("expected test report to be written")
	}
	if rep.Status != string(models.TestSetStatusFailed) {
		t.Errorf("report.Status = %q, want %q", rep.Status, models.TestSetStatusFailed)
	}
	// Both valid tests must have run and passed (not hidden by test-bad.yaml),
	// while test-bad.yaml is counted as a failure.
	if rep.Total != 3 || rep.Success != 2 || rep.Failure != 1 {
		t.Errorf("report counts = (total=%d success=%d failure=%d), want (3, 2, 1)", rep.Total, rep.Success, rep.Failure)
	}
	if !strings.Contains(rep.FailureReason, "test-bad.yaml") {
		t.Errorf("report.FailureReason = %q, want mention of test-bad.yaml", rep.FailureReason)
	}

	var foundValid1, foundValid2, foundUnreadable bool
	for _, r := range rep.Tests {
		switch {
		case r.TestCaseID == "test-1" && r.Status == models.TestStatusPassed:
			foundValid1 = true
		case r.TestCaseID == "test-2" && r.Status == models.TestStatusPassed:
			foundValid2 = true
		case r.TestCaseID == "test-bad" && r.Status == models.TestStatusFailed:
			foundUnreadable = true
		}
	}
	if !foundValid1 || !foundValid2 || !foundUnreadable {
		t.Fatalf("expected [test-1 PASSED, test-2 PASSED, test-bad FAILED] in report.Tests; got valid1=%v valid2=%v unreadable=%v (%+v)",
			foundValid1, foundValid2, foundUnreadable, rep.Tests)
	}

	// Mock pruning must be held so mocks owned by unreadable tests are never deleted.
	h.mocks.mu.Lock()
	pruneCalls := h.mocks.updateCalls
	h.mocks.mu.Unlock()
	if pruneCalls != 0 {
		t.Fatalf("UpdateMocks called %d times on partial load; must hold mocks", pruneCalls)
	}
}

func TestRunTestSet_PartialLoadWithAllValidTestsIgnoredStillFailsSet(t *testing.T) {
	h := newPartialRunHarness(t, 1, 0)
	h.replayer.config.Test.IgnoredTests = map[string][]string{"test-set-0": {"test-1"}}
	h.replayer.testDB = &partialLoadTestDB{
		prTestDB: &prTestDB{cases: h.cases},
		err: &models.PartialTestLoadError{
			TestSetID: "test-set-0",
			Files: []models.UnreadableTestCase{{
				Name: "test-bad",
				File: "test-bad.yaml",
				Err:  errors.New("yaml: invalid syntax"),
			}},
		},
	}

	status, err := h.replayer.RunTestSet(context.Background(), "test-set-0", "test-run-partial-ign", false)
	if err != nil {
		t.Fatalf("RunTestSet returned unexpected error: %v", err)
	}
	if status != models.TestSetStatusFailed {
		t.Fatalf("status = %s, want %s (must not report IGNORED when unreadable files exist)", status, models.TestSetStatusFailed)
	}
}
