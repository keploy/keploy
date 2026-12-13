package replay

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/configdb/testset"
	"go.uber.org/zap"
)

type partialLoadTestDB struct {
	prTestDB
	loadErr error
}

func (f *partialLoadTestDB) GetTestCases(context.Context, string) ([]*models.TestCase, error) {
	return f.cases, f.loadErr
}

// TestBadTestFileDoesNotHideValidTests verifies that when one test case file in
// a set fails to decode, replay still runs every valid test case in the set AND
// records the undecodable file as FAILED (TEST_CASE_DECODE_ERROR, HIGH risk,
// naming file and line) so the set fails loudly — never silent.
func TestBadTestFileDoesNotHideValidTests(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(switchName(on), func(t *testing.T) {
			setSwitch(t, on)
			h := newPartialRunHarness(t, 2, 0)
			h.replayer.testDB = &partialLoadTestDB{
				prTestDB: prTestDB{cases: h.cases},
				loadErr: &models.PartialTestCasesLoadError{
					TestSetID: "test-set-0",
					Failed: []models.TestCaseLoadFailure{{
						Name: "test-bad",
						Path: "/keploy/test-set-0/tests/test-bad.yaml",
						Err:  errors.New(`yaml: unmarshal errors: line 10: mapping key "Accept-Encoding" already defined at line 9`),
					}},
				},
			}

			status := h.run(t)
			if status != models.TestSetStatusFailed {
				t.Fatalf("status = %q, want FAILED", status)
			}
			rep := h.report.report
			addsUp(t, rep)
			if rep.Total != 3 || rep.Success != 2 || rep.Failure != 1 || rep.HighRisk != 1 {
				t.Fatalf("Total=%d Success=%d Failure=%d HighRisk=%d; want 3, 2, 1, 1",
					rep.Total, rep.Success, rep.Failure, rep.HighRisk)
			}
			if !strings.Contains(rep.FailureReason, "/keploy/test-set-0/tests/test-bad.yaml") || !strings.Contains(rep.FailureReason, "line 10") {
				t.Fatalf("FailureReason must name file and line; got %q", rep.FailureReason)
			}
			rows := rowsOf(rep.Tests)
			for _, okName := range []string{"test-1", "test-2"} {
				if rows[okName].Status != models.TestStatusPassed {
					t.Fatalf("%s status = %q, want PASSED (bad file must not hide valid tests)", okName, rows[okName].Status)
				}
			}
			badRow, ok := rows["test-bad"]
			if !ok {
				t.Fatalf("undecodable test-bad has no row in report: %+v", rows)
			}
			if badRow.Status != models.TestStatusFailed || badRow.FailureInfo.Risk != models.High || !hasCategory(badRow, models.TestCaseDecodeError) {
				t.Fatalf("bad row = %+v; want FAILED / HIGH / TEST_CASE_DECODE_ERROR", badRow)
			}
			if !strings.Contains(badRow.FailureInfo.DecodeError, "/keploy/test-set-0/tests/test-bad.yaml") || !strings.Contains(badRow.FailureInfo.DecodeError, "line 10") {
				t.Fatalf("bad row DecodeError = %q, want file path and line", badRow.FailureInfo.DecodeError)
			}

			// --must-pass must not silently delete an undecodable test case file.
			del, kept := mustPassDeletions(rep.Tests)
			if len(del) != 0 || len(kept) != 1 || kept[0] != "test-bad" {
				t.Fatalf("mustPassDeletions = (del=%v, kept=%v); want ([], [test-bad])", del, kept)
			}
		})
	}
}

// TestAllBadTestFilesFailSetUnrun verifies that a set whose every file failed
// to decode fails loudly without reporting NO_TESTS_TO_RUN.
func TestAllBadTestFilesFailSetUnrun(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(switchName(on), func(t *testing.T) {
			setSwitch(t, on)
			h := newPartialRunHarness(t, 0, 0)
			h.replayer.testDB = &partialLoadTestDB{
				prTestDB: prTestDB{cases: nil},
				loadErr: &models.PartialTestCasesLoadError{
					TestSetID: "test-set-0",
					Failed: []models.TestCaseLoadFailure{{
						Name: "test-1",
						Path: "/keploy/test-set-0/tests/test-1.yaml",
						Err:  errors.New("yaml: map merge requires map or sequence of maps as the value"),
					}},
				},
			}

			status := h.run(t)
			if status != models.TestSetStatusFailed {
				t.Fatalf("status = %q, want FAILED (not NO_TESTS_TO_RUN)", status)
			}
			rep := h.report.report
			addsUp(t, rep)
			if rep.Total != 1 || rep.Failure != 1 || rep.HighRisk != 1 {
				t.Fatalf("Total=%d Failure=%d HighRisk=%d; want 1, 1, 1", rep.Total, rep.Failure, rep.HighRisk)
			}
			rows := rowsOf(rep.Tests)
			if !hasCategory(rows["test-1"], models.TestCaseDecodeError) {
				t.Fatalf("row = %+v; want TEST_CASE_DECODE_ERROR", rows["test-1"])
			}
		})
	}
}

// TestSelectedTestsWithDecodeFailureAndMissingDoesNotDoubleCount verifies that
// selecting a valid case, an undecodable case, and a missing case reports each
// once with the right category and exact totals.
func TestSelectedTestsWithDecodeFailureAndMissingDoesNotDoubleCount(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(switchName(on), func(t *testing.T) {
			setSwitch(t, on)
			h := newPartialRunHarness(t, 2, 0)
			h.replayer.config.Test.SelectedTests = map[string][]string{
				"test-set-0": {"test-1", "test-bad", "test-missing"},
			}
			h.replayer.testDB = &partialLoadTestDB{
				prTestDB: prTestDB{cases: h.cases},
				loadErr: &models.PartialTestCasesLoadError{
					TestSetID: "test-set-0",
					Failed: []models.TestCaseLoadFailure{
						{Name: "test-bad", Path: "/keploy/test-set-0/tests/test-bad.yaml", Err: errors.New("line 7: bad yaml")},
						{Name: "test-unselected-bad", Path: "/keploy/test-set-0/tests/test-unselected-bad.yaml", Err: errors.New("line 3: bad yaml")},
					},
				},
			}

			status := h.run(t)
			if status != models.TestSetStatusFailed {
				t.Fatalf("status = %q, want FAILED", status)
			}
			rep := h.report.report
			addsUp(t, rep)
			if rep.Total != 3 || rep.Success != 1 || rep.Failure != 2 || rep.HighRisk != 2 {
				t.Fatalf("Total=%d Success=%d Failure=%d HighRisk=%d; want 3, 1, 2, 2",
					rep.Total, rep.Success, rep.Failure, rep.HighRisk)
			}
			rows := rowsOf(rep.Tests)
			if rows["test-1"].Status != models.TestStatusPassed {
				t.Fatalf("test-1 = %+v, want PASSED", rows["test-1"])
			}
			if !hasCategory(rows["test-bad"], models.TestCaseDecodeError) || hasCategory(rows["test-bad"], models.TestCaseNotFound) {
				t.Fatalf("test-bad must be TEST_CASE_DECODE_ERROR only: %+v", rows["test-bad"])
			}
			if !hasCategory(rows["test-missing"], models.TestCaseNotFound) {
				t.Fatalf("test-missing must be TEST_CASE_NOT_FOUND: %+v", rows["test-missing"])
			}
			if _, present := rows["test-unselected-bad"]; present {
				t.Fatal("unselected bad file must not appear in selected run rows")
			}
		})
	}
}

// TestMalformedTestSetConfigFailsTestSetLoudly verifies that a config.yaml that
// fails to parse (such as duplicate mapping keys) fails its test set via
// failSetUnrun (persisting a FAILED report naming file path and line number,
// preserving any pre-run decode failure rows) without returning a run-aborting
// error so subsequent test sets still run.
func TestMalformedTestSetConfigFailsTestSetLoudly(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(switchName(on), func(t *testing.T) {
			setSwitch(t, on)
			root := t.TempDir()
			cfgPath := filepath.Join(root, "test-set-0", "config.yaml")
			if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
				t.Fatal(err)
			}
			badCfg := "template:\n  cid: \"\"\n  cid: \"\"\n"
			if err := os.WriteFile(cfgPath, []byte(badCfg), 0o644); err != nil {
				t.Fatal(err)
			}

			h := newPartialRunHarness(t, 1, 0)
			h.replayer.testSetConf = testset.New[*models.TestSet](zap.NewNop(), root)
			h.replayer.testDB = &partialLoadTestDB{
				prTestDB: prTestDB{cases: h.cases},
				loadErr: &models.PartialTestCasesLoadError{
					TestSetID: "test-set-0",
					Failed: []models.TestCaseLoadFailure{{
						Name: "test-bad",
						Path: filepath.Join(root, "test-set-0", "tests", "test-bad.yaml"),
						Err:  errors.New("yaml: line 7: bad"),
					}},
				},
			}

			status, err := h.replayer.RunTestSet(context.Background(), "test-set-0", "test-run-0", false)
			if status != models.TestSetStatusFailed {
				t.Fatalf("status = %q, want FAILED", status)
			}
			if err != nil {
				t.Fatalf("malformed config.yaml must isolate via failSetUnrun (nil err so other sets still run); got err: %v", err)
			}
			rep := h.report.report
			if rep == nil {
				t.Fatal("expected persisted FAILED report for malformed config.yaml")
			}
			if rep.Status != string(models.TestSetStatusFailed) {
				t.Fatalf("report.Status = %q, want FAILED", rep.Status)
			}
			if !strings.Contains(rep.FailureReason, cfgPath) || !strings.Contains(rep.FailureReason, "line 3") {
				t.Fatalf("report.FailureReason = %q; want config.yaml path and line 3", rep.FailureReason)
			}
			if len(rep.Tests) != 1 || rep.Tests[0].TestCaseID != "test-bad" {
				t.Fatalf("expected pre-run decode failure row preserved in report; got %+v", rep.Tests)
			}
			wantDir := filepath.Join(h.replayer.config.Path, "test-set-0")
			if rep.Tests[0].TestCasePath != wantDir {
				t.Fatalf("DecodeError row TestCasePath = %q, want set dir %q", rep.Tests[0].TestCasePath, wantDir)
			}
		})
	}
}

// TestUndecodableTestKeepsItsMocksUnderPrune verifies that a test set with an
// undecodable test file refuses mock pruning (even with RemoveUnusedMocks=true
// and PreserveFailedMocks=false, and even when SelectedTests selects only the
// valid tests) so fixing the corrupt file never leaves its mocks deleted.
func TestUndecodableTestKeepsItsMocksUnderPrune(t *testing.T) {
	for _, on := range []bool{false, true} {
		for _, selectedOnlyValid := range []bool{false, true} {
			name := switchName(on) + "/all"
			if selectedOnlyValid {
				name = switchName(on) + "/selected-valid-only"
			}
			t.Run(name, func(t *testing.T) {
				setSwitch(t, on)
				h, set, _, _ := noAnswerHoldRun(t, "yaml")
				h.replayer.config.Test.PreserveFailedMocks = false
				h.replayer.instrumentation = sayingInstr{
					prInstr: h.instr,
					said:    models.MockWindowsSaid{Strict: true, Lookahead: true},
					ok:      true,
				}
				var kept []*models.TestCase
				var validNames []string
				for _, tc := range h.cases {
					if tc.Name != "test-7" {
						kept = append(kept, tc)
						validNames = append(validNames, tc.Name)
					}
				}
				if selectedOnlyValid {
					h.replayer.config.Test.SelectedTests = map[string][]string{"test-set-0": validNames}
				}
				h.replayer.testDB = &partialLoadTestDB{
					prTestDB: prTestDB{cases: kept},
					loadErr: &models.PartialTestCasesLoadError{
						TestSetID: "test-set-0",
						Failed: []models.TestCaseLoadFailure{{
							Name: "test-7",
							Path: "/keploy/test-set-0/tests/test-7.yaml",
							Err:  errors.New("yaml: map merge requires map or sequence of maps as the value"),
						}},
					},
				}

				_ = h.run(t)
				rep := h.report.report
				if selectedOnlyValid {
					if rep == nil || rep.Success != 7 || rep.Failure != 0 {
						t.Fatalf("precondition (selected): want 7 passes + 0 failures, got %+v", rep)
					}
				} else {
					if rep == nil || rep.Success != 7 || rep.Failure != 1 {
						t.Fatalf("precondition (all): want 7 passes + test-7 decode failure, got %+v", rep)
					}
				}
				left := storedMockNames(t, h)
				for what, m := range map[string]*models.Mock{
					"test-7's window's session-pool mock":               set.inWindowSession,
					"test-7's window's per-test mock":                   set.inWindowPerTest,
					"the mock test-7's mapping entry lists (no window)": set.mapped,
					"the call in flight when test-7's window began":     set.inFlight,
					"the carry-over call test-7's window releases":      set.carriedOver,
				} {
					if !left[m.Name] {
						t.Errorf("%s (%s) was PRUNED although test-7's file failed to decode; remaining=%v", what, m.Name, sortedNames(left))
					}
				}
			})
		}
	}
}

func TestShouldPruneRefusesLoadFailedSet(t *testing.T) {
	prune, reason := shouldPrune(true, true, pruneRun{
		allTestsGotAVerdict: true,
		loadFailed:          true,
		resultsComplete:     true,
		success:             5,
		failure:             1,
	})
	if prune || reason != "test_case_undecodable" {
		t.Fatalf("shouldPrune(loadFailed=true) = (%v, %q), want (false, test_case_undecodable)", prune, reason)
	}
}

func TestPartialTestCasesLoadErrorCapsOutput(t *testing.T) {
	failed := make([]models.TestCaseLoadFailure, 25)
	for i := range failed {
		failed[i] = models.TestCaseLoadFailure{
			Name: "test-" + string(rune('a'+i)),
			Path: "/tmp/t.yaml",
			Err:  errors.New("bad yaml"),
		}
	}
	errStr := (&models.PartialTestCasesLoadError{TestSetID: "ts-0", Failed: failed}).Error()
	if !strings.Contains(errStr, "failed to decode 25 test case file(s) in ts-0") {
		t.Fatalf("missing count header in %q", errStr)
	}
	if !strings.Contains(errStr, "... and 15 more") {
		t.Fatalf("expected capped summary '... and 15 more', got %q", errStr)
	}
	if !strings.Contains(errStr, "test-j") {
		t.Fatalf("expected 10th entry test-j to be included, got %q", errStr)
	}
	if strings.Contains(errStr, "test-k") || strings.Contains(errStr, "test-y") {
		t.Fatalf("expected entries past cap (test-k..test-y) to be omitted, got %q", errStr)
	}
}
