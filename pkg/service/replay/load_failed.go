package replay

import (
	"context"
	"fmt"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// selectedLoadFailures narrows load failures from GetTestCases to those
// relevant to this run: every failed file when the run selects no subset of the
// test set, or only the failed files whose name is in selected.
func selectedLoadFailures(selected []string, failed []models.TestCaseLoadFailure) []models.TestCaseLoadFailure {
	if len(failed) == 0 || len(selected) == 0 {
		return failed
	}
	chosen := make(map[string]bool, len(selected))
	for _, name := range selected {
		chosen[name] = true
	}
	var out []models.TestCaseLoadFailure
	for _, f := range failed {
		if chosen[f.Name] {
			out = append(out, f)
		}
	}
	return out
}

// excludeFailedFromMissing drops names that failed to decode from missing so a
// corrupt file on disk is reported once under TEST_CASE_DECODE_ERROR instead of
// being double-counted as TEST_CASE_NOT_FOUND.
func excludeFailedFromMissing(missing []string, failed []models.TestCaseLoadFailure) []string {
	if len(missing) == 0 || len(failed) == 0 {
		return missing
	}
	bad := make(map[string]bool, len(failed))
	for _, f := range failed {
		bad[f.Name] = true
	}
	out := make([]string, 0, len(missing))
	for _, name := range missing {
		if !bad[name] {
			out = append(out, name)
		}
	}
	return out
}

// loadFailedReason is why an undecodable test case file fails.
func loadFailedReason(testSetID string, f models.TestCaseLoadFailure) string {
	if f.Path != "" {
		return fmt.Sprintf("test case %s (%s) in %s failed to decode: %v", f.Name, f.Path, testSetID, f.Err)
	}
	return fmt.Sprintf("test case %s in %s failed to decode: %v", f.Name, testSetID, f.Err)
}

// loadFailedSetReason is the set-level failure reason naming every test case
// file that failed to decode while loading testSetID.
func loadFailedSetReason(testSetID string, failed []models.TestCaseLoadFailure) string {
	if len(failed) == 0 {
		return ""
	}
	if len(failed) == 1 {
		return loadFailedReason(testSetID, failed[0])
	}
	names := make([]string, len(failed))
	for i, f := range failed {
		names[i] = f.Name
	}
	return fmt.Sprintf("test cases %s in %s failed to decode", firstNames(names, 10), testSetID)
}

// preRunSetReason joins non-empty pre-run failure reasons (undecodable files,
// missing selected test cases) into one set-level reason string.
func preRunSetReason(reasons ...string) string {
	var nonEmpty []string
	for _, r := range reasons {
		if r != "" {
			nonEmpty = append(nonEmpty, r)
		}
	}
	return strings.Join(nonEmpty, "; ")
}

// loadFailedResult is the FAILED row of a test case file that could not be
// unmarshaled or decoded when its test set loaded. It was never sent: it has no
// request and no answer, only why (FailureInfo.DecodeError), filed under
// TEST_CASE_DECODE_ERROR and graded HIGH.
func (r *Replayer) loadFailedResult(testSetID string, f models.TestCaseLoadFailure) *models.TestResult {
	return r.preRunFailedResult(testSetID, f.Name, models.TestCaseDecodeError, func(fi *models.FailureInfo) {
		fi.DecodeError = loadFailedReason(testSetID, f)
	})
}

// failLoadFailures writes the FAILED row of each undecodable test case file in
// the set so it is counted and reported while the valid test cases still run.
func (r *Replayer) failLoadFailures(ctx context.Context, testRunID, testSetID string, failed []models.TestCaseLoadFailure) ([]models.TestResult, error) {
	names := make([]string, len(failed))
	results := make([]*models.TestResult, len(failed))
	for i, f := range failed {
		names[i] = f.Name
		results[i] = r.loadFailedResult(testSetID, f)
	}
	utils.LogError(r.logger, nil, "test case files in this test set failed to decode: each fails, unsent, while the valid test cases still run",
		zap.String("testSet", testSetID),
		zap.Strings("failedTestCases", names),
		zap.String("next_step", "fix or re-record the invalid test case file(s) named in the error log above"))
	return r.insertPreRunFailedResults(ctx, testRunID, testSetID, "failed to insert test case result for an undecodable test case", results)
}

// loadFailedUnsent reports whether res is a test case file that failed to
// decode when its set loaded: it was never sent, and --must-pass must not
// silently delete it.
func loadFailedUnsent(res models.TestResult) bool {
	return res.FailureInfo.DecodeError != ""
}
