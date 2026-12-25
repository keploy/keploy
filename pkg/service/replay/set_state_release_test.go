package replay

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/reportdb"
	"go.keploy.io/server/v3/pkg/platform/yaml/testdb"
	"go.uber.org/zap"
)

type spyAfterRunEmptyHooks struct {
	prHooks
	db               *reportdb.TestReport
	mu               sync.Mutex
	afterSetHadRows  map[string]int
	afterRunHadRows  map[string]int
	afterRunCalls    int
	seenAfterTestRun []string
}

func (h *spyAfterRunEmptyHooks) AfterTestSetRun(ctx context.Context, testSetID string, testSetStatus bool) error {
	h.mu.Lock()
	if h.afterSetHadRows == nil {
		h.afterSetHadRows = make(map[string]int)
	}
	res, err := h.db.GetTestCaseResults(ctx, "test-run-0", testSetID)
	if err == nil {
		h.afterSetHadRows[testSetID] = len(res)
	}
	h.mu.Unlock()
	return h.prHooks.AfterTestSetRun(ctx, testSetID, testSetStatus)
}

func (h *spyAfterRunEmptyHooks) AfterTestRun(ctx context.Context, testRunID string, testSetIDs []string, coverage models.TestCoverage) error {
	h.mu.Lock()
	h.afterRunCalls++
	h.seenAfterTestRun = append(h.seenAfterTestRun, testSetIDs...)
	if h.afterRunHadRows == nil {
		h.afterRunHadRows = make(map[string]int)
	}
	for _, set := range testSetIDs {
		if res, err := h.db.GetTestCaseResults(ctx, testRunID, set); err == nil {
			h.afterRunHadRows[set] = len(res)
		}
	}
	h.mu.Unlock()
	return h.prHooks.AfterTestRun(ctx, testRunID, testSetIDs, coverage)
}

// TestReportDBEmptyBeforeAfterTestRunInNativeMode verifies that each set's
// in-memory test results in reportDB are released right after its attempts loop
// finishes, so reportDB is empty before AfterTestSetRun and before AfterTestRun
// in native mode while on-disk reports remain intact.
func TestReportDBEmptyBeforeAfterTestRunInNativeMode(t *testing.T) {
	for _, on := range []bool{true, false} {
		name := "proven_on"
		if !on {
			name = "proven_off"
		}
		t.Run(name, func(t *testing.T) {
			provenOn(t, on)
			h := newPartialRunHarness(t, 2, 0)
			reportsDir := filepath.Join(t.TempDir(), "keploy", "reports")
			realDB := reportdb.New(zap.NewNop(), reportsDir)
			h.replayer.reportDB = realDB

			ids := []string{"test-set-0", "test-set-1"}
			h.replayer.testDB = namedSetsDB{prTestDB: &prTestDB{cases: h.cases}, ids: ids}
			h.replayer.config.Test.MaxFlakyChecks = 1
			h.replayer.config.DisableANSI = true

			hooks := &spyAfterRunEmptyHooks{db: realDB}
			h.replayer.hookImpl = hooks

			if err := h.replayer.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}

			hooks.mu.Lock()
			defer hooks.mu.Unlock()
			if hooks.afterRunCalls != 1 {
				t.Fatalf("AfterTestRun called %d times, want 1", hooks.afterRunCalls)
			}
			for _, set := range ids {
				if n, ok := hooks.afterSetHadRows[set]; ok {
					t.Errorf("reportDB still held %d test results for %s at AfterTestSetRun; want empty", n, set)
				}
				if n, ok := hooks.afterRunHadRows[set]; ok {
					t.Errorf("reportDB still held %d test results for %s at AfterTestRun; want empty", n, set)
				}
				rep, err := realDB.GetReport(context.Background(), "test-run-0", set)
				if err != nil {
					t.Fatalf("on-disk GetReport(%s): %v", set, err)
				}
				if rep.Status != string(models.TestSetStatusPassed) || len(rep.Tests) != 2 {
					t.Fatalf("on-disk report(%s) = status=%q tests=%d; want PASSED, 2", set, rep.Status, len(rep.Tests))
				}
			}
		})
	}
}

type cancelAfterInsertDB struct {
	*reportdb.TestReport
	mu       sync.Mutex
	cancel   context.CancelFunc
	inserted int
}

func (d *cancelAfterInsertDB) InsertTestCaseResult(ctx context.Context, testRunID, testSetID string, result *models.TestResult) error {
	err := d.TestReport.InsertTestCaseResult(ctx, testRunID, testSetID, result)
	d.mu.Lock()
	d.inserted++
	n := d.inserted
	d.mu.Unlock()
	if n == 1 && d.cancel != nil {
		// Cancel right after the first result is stored in reportDB so Start
		// takes the early-exit path (UserAbort / Canceled) with live results.
		d.cancel()
	}
	return err
}

func (d *cancelAfterInsertDB) StageJudgedTestCaseResult(ctx context.Context, testRunID, testSetID string, result *models.TestResult) error {
	err := d.TestReport.StageJudgedTestCaseResult(ctx, testRunID, testSetID, result)
	d.mu.Lock()
	d.inserted++
	n := d.inserted
	d.mu.Unlock()
	if n == 1 && d.cancel != nil {
		d.cancel()
	}
	return err
}

// TestReportDBEmptyOnEarlyExit verifies that an early return from the attempts
// loop (e.g. context cancellation / user abort after a test result was
// recorded) still clears reportDB so results do not stay live in memory.
func TestReportDBEmptyOnEarlyExit(t *testing.T) {
	for _, on := range []bool{true, false} {
		name := "proven_on"
		if !on {
			name = "proven_off"
		}
		t.Run(name, func(t *testing.T) {
			provenOn(t, on)
			h := newPartialRunHarness(t, 2, 0)
			reportsDir := filepath.Join(t.TempDir(), "keploy", "reports")
			realDB := reportdb.New(zap.NewNop(), reportsDir)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			spyDB := &cancelAfterInsertDB{TestReport: realDB, cancel: cancel}
			h.replayer.reportDB = spyDB

			ids := []string{"test-set-0"}
			h.replayer.testDB = namedSetsDB{prTestDB: &prTestDB{cases: h.cases}, ids: ids}
			h.replayer.config.Test.MaxFlakyChecks = 1
			h.replayer.config.DisableANSI = true
			h.replayer.hookImpl = &spyAfterRunEmptyHooks{db: realDB}

			_ = h.replayer.Start(ctx)

			spyDB.mu.Lock()
			inserted := spyDB.inserted
			spyDB.mu.Unlock()
			if inserted == 0 {
				t.Fatal("expected at least 1 test result to be inserted before early exit")
			}
			if res, err := realDB.GetTestCaseResults(context.Background(), "test-run-0", "test-set-0"); err == nil {
				t.Fatalf("reportDB still held %d test result(s) after early exit; want empty", len(res))
			}
		})
	}
}

type failFinalInsertReportDB struct {
	*reportdb.TestReport
	mu               sync.Mutex
	insertedResults  int
	insertReportCall int
	failErr          error
	cancelBeforeFail context.CancelFunc
}

func (d *failFinalInsertReportDB) InsertTestCaseResult(ctx context.Context, testRunID, testSetID string, result *models.TestResult) error {
	err := d.TestReport.InsertTestCaseResult(ctx, testRunID, testSetID, result)
	d.mu.Lock()
	d.insertedResults++
	d.mu.Unlock()
	return err
}

func (d *failFinalInsertReportDB) StageJudgedTestCaseResult(ctx context.Context, testRunID, testSetID string, result *models.TestResult) error {
	err := d.TestReport.StageJudgedTestCaseResult(ctx, testRunID, testSetID, result)
	d.mu.Lock()
	d.insertedResults++
	d.mu.Unlock()
	return err
}

func (d *failFinalInsertReportDB) InsertReport(ctx context.Context, testRunID, testSetID string, testReport *models.TestReport) error {
	d.mu.Lock()
	d.insertReportCall++
	call := d.insertReportCall
	cancel := d.cancelBeforeFail
	failErr := d.failErr
	d.mu.Unlock()
	// Call 1 writes the initial RUNNING report; call 2 writes the final set
	// report after all test case results have been recorded in reportDB.
	if call >= 2 {
		if cancel != nil {
			cancel()
		}
		return failErr
	}
	return d.TestReport.InsertReport(ctx, testRunID, testSetID, testReport)
}

// TestReportDBEmptyOnRunTestSetErrorPaths verifies that both error-return
// branches in Start (ctx.Canceled+err and non-cancel err from RunTestSet)
// release the set's in-memory test results from reportDB.
func TestReportDBEmptyOnRunTestSetErrorPaths(t *testing.T) {
	scenarios := []struct {
		name      string
		cancelCtx bool
	}{
		{name: "non_cancel_error", cancelCtx: false},
		{name: "canceled_ctx_with_error", cancelCtx: true},
	}

	for _, sc := range scenarios {
		for _, on := range []bool{true, false} {
			mode := "proven_on"
			if !on {
				mode = "proven_off"
			}
			t.Run(sc.name+"/"+mode, func(t *testing.T) {
				provenOn(t, on)
				h := newPartialRunHarness(t, 2, 0)
				reportsDir := filepath.Join(t.TempDir(), "keploy", "reports")
				realDB := reportdb.New(zap.NewNop(), reportsDir)

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				spyDB := &failFinalInsertReportDB{
					TestReport: realDB,
					failErr:    errors.New("injected final report write failure"),
				}
				if sc.cancelCtx {
					spyDB.cancelBeforeFail = cancel
				}
				h.replayer.reportDB = spyDB

				ids := []string{"test-set-0"}
				h.replayer.testDB = namedSetsDB{prTestDB: &prTestDB{cases: h.cases}, ids: ids}
				h.replayer.config.Test.MaxFlakyChecks = 1
				h.replayer.config.DisableANSI = true
				h.replayer.hookImpl = &spyAfterRunEmptyHooks{db: realDB}

				err := h.replayer.Start(ctx)
				if err == nil {
					t.Fatal("Start returned nil error, want RunTestSet error")
				}
				if !sc.cancelCtx && !strings.Contains(err.Error(), "failed to run test set") {
					t.Fatalf("Start error = %q, want wrapped 'failed to run test set'", err.Error())
				}
				if sc.cancelCtx && ctx.Err() != context.Canceled {
					t.Fatalf("ctx.Err() = %v, want context.Canceled", ctx.Err())
				}

				spyDB.mu.Lock()
				inserted := spyDB.insertedResults
				spyDB.mu.Unlock()
				if inserted == 0 {
					t.Fatal("expected test results to be inserted into reportDB before RunTestSet error")
				}
				if res, rerr := realDB.GetTestCaseResults(context.Background(), "test-run-0", "test-set-0"); rerr == nil {
					t.Fatalf("reportDB still held %d test result(s) after %s; want empty", len(res), sc.name)
				}
			})
		}
	}
}

type noDecodeCounterDB struct {
	*testdb.TestYaml
	t              *testing.T
	getCasesCalled bool
}

func (d *noDecodeCounterDB) GetTestCases(ctx context.Context, testSetID string) ([]*models.TestCase, error) {
	d.getCasesCalled = true
	d.t.Errorf("lastSetThatRuns called GetTestCases(%q) instead of CountTestCases", testSetID)
	return d.TestYaml.GetTestCases(ctx, testSetID)
}

// TestLastSetThatRunsCountsFilesWithoutDecoding verifies that
// lastSetThatRuns uses CountTestCases (directory + stat scan) instead of
// decoding every test case YAML in the set, while preserving empty-set,
// zero-byte-file, ignored-set, and unreadable/symlink-escape semantics.
func TestLastSetThatRunsCountsFilesWithoutDecoding(t *testing.T) {
	keployDir := filepath.Join(t.TempDir(), "keploy")
	outside := filepath.Join(t.TempDir(), "outside.yaml")
	if err := os.WriteFile(outside, []byte("version: api.keploy.io/v1beta1\nkind: Http\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	writeFile := func(rel, content string) {
		p := filepath.Join(keployDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// set-nonempty: one valid test file (not even parsed during lastSetThatRuns).
	writeFile("set-nonempty/tests/test-1.yaml", "not: [valid: test-case: yaml\n")
	// set-empty-dir: tests/ dir exists, zero files.
	if err := os.MkdirAll(filepath.Join(keployDir, "set-empty-dir", "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	// set-zero-byte: only an empty 0-byte test-1.yaml (skipped by GetTestCases).
	writeFile("set-zero-byte/tests/test-1.yaml", "")
	// set-mocks-only: only mocks.yaml inside tests/ (ignored by testCaseFiles).
	writeFile("set-mocks-only/tests/mocks.yaml", "version: api.keploy.io/v1beta1\n")
	// set-escape: symlink pointing outside the recording (must count as running
	// so RunTestSet surfaces the refusal error).
	escapeDir := filepath.Join(keployDir, "set-escape", "tests")
	if err := os.MkdirAll(escapeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(escapeDir, "test-1.yaml")); err != nil {
		t.Fatal(err)
	}

	tdb := testdb.New(zap.NewNop(), keployDir)
	spy := &noDecodeCounterDB{TestYaml: tdb, t: t}

	h := newPartialRunHarness(t, 1, 0)
	h.replayer.testDB = spy

	cases := []struct {
		name    string
		sets    []string
		ignored map[string][]string
		want    int
	}{
		{
			name: "skips trailing missing, empty-dir, zero-byte, and mocks-only sets",
			sets: []string{"set-nonempty", "set-missing", "set-empty-dir", "set-zero-byte", "set-mocks-only"},
			want: 0,
		},
		{
			name:    "skips trailing ignored set and returns previous nonempty",
			sets:    []string{"set-nonempty", "set-ignored"},
			ignored: map[string][]string{"set-ignored": {}},
			want:    0,
		},
		{
			name: "treats symlink-escape error as running",
			sets: []string{"set-nonempty", "set-escape"},
			want: 1,
		},
		{
			name: "all empty returns -1",
			sets: []string{"set-missing", "set-empty-dir", "set-zero-byte"},
			want: -1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h.replayer.config.Test.IgnoredTests = tc.ignored
			got := h.replayer.lastSetThatRuns(context.Background(), tc.sets)
			if got != tc.want {
				t.Fatalf("lastSetThatRuns(%v) = %d, want %d", tc.sets, got, tc.want)
			}
		})
	}
	if spy.getCasesCalled {
		t.Fatal("GetTestCases was called during lastSetThatRuns")
	}
}
