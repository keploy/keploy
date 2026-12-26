package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/reportdb"
	"go.uber.org/zap"
)

// Compile-time assertions that *reportdb.TestReport implements all optional
// streaming/slim reportdb capabilities.
var (
	_ TestCaseResultRanger           = (*reportdb.TestReport)(nil)
	_ TestCaseVerdictIDsReader       = (*reportdb.TestReport)(nil)
	_ TestCaseMustPassVerdictsReader = (*reportdb.TestReport)(nil)
	_ TestCaseResultStager           = (*reportdb.TestReport)(nil)
	_ TestCaseResultShallowReader    = (*reportdb.TestReport)(nil)
	_ TestCaseResultStager           = (*spillCheckReportDB)(nil)
	_ TestCaseResultShallowReader    = (*spillCheckReportDB)(nil)
)

type spyVerdictReportDB struct {
	*reportdb.TestReport
	mu               sync.Mutex
	verdictCalls     int
	mustPassCalls    int
	rangeCalls       int
	getResultsCalls  int
	inStartPhase     bool
	getResultsInLoop int
	sawSpilled       bool
}

func (s *spyVerdictReportDB) InsertReport(ctx context.Context, testRunID, testSetID string, testReport *models.TestReport) error {
	spilled := s.IsTestSetSpilled(testRunID, testSetID)
	err := s.TestReport.InsertReport(ctx, testRunID, testSetID, testReport)
	// Final report write ends RunTestSet; subsequent reads are from Start.
	if testReport != nil && testReport.Status != string(models.TestStatusRunning) {
		s.mu.Lock()
		s.inStartPhase = true
		s.sawSpilled = s.sawSpilled || spilled
		s.mu.Unlock()
	}
	return err
}

func (s *spyVerdictReportDB) GetTestCaseResults(ctx context.Context, testRunID, testSetID string) ([]models.TestResult, error) {
	s.mu.Lock()
	s.getResultsCalls++
	if s.inStartPhase {
		s.getResultsInLoop++
	}
	s.mu.Unlock()
	return s.TestReport.GetTestCaseResults(ctx, testRunID, testSetID)
}

func (s *spyVerdictReportDB) GetTestCaseVerdictIDs(ctx context.Context, testRunID, testSetID string) ([]string, []string, error) {
	s.mu.Lock()
	s.verdictCalls++
	s.mu.Unlock()
	return s.TestReport.GetTestCaseVerdictIDs(ctx, testRunID, testSetID)
}

func (s *spyVerdictReportDB) GetTestCaseMustPassVerdicts(ctx context.Context, testRunID, testSetID string) ([]string, []string, []string, []string, error) {
	s.mu.Lock()
	s.mustPassCalls++
	s.mu.Unlock()
	return s.TestReport.GetTestCaseMustPassVerdicts(ctx, testRunID, testSetID)
}

func (s *spyVerdictReportDB) RangeTestCaseResults(ctx context.Context, testRunID, testSetID string, fn func(*models.TestResult) error) error {
	s.mu.Lock()
	s.rangeCalls++
	s.mu.Unlock()
	return s.TestReport.RangeTestCaseResults(ctx, testRunID, testSetID, fn)
}

// TestStartUsesSlimVerdictReaders verifies that Replayer.Start uses
// GetTestCaseVerdictIDs (when --must-pass is off) and
// GetTestCaseMustPassVerdicts (when --must-pass is on) rather than calling
// GetTestCaseResults again after RunTestSet finishes.
func TestStartUsesSlimVerdictReaders(t *testing.T) {
	for _, mustPass := range []bool{false, true} {
		name := "default"
		if mustPass {
			name = "must_pass"
		}
		t.Run(name, func(t *testing.T) {
			provenOn(t, false)
			t.Setenv("TMPDIR", t.TempDir())

			h := newPartialRunHarness(t, 2, 0)
			h.replayer.config.Test.APITimeout = 5
			for i, tc := range h.cases {
				tc.HTTPReq.Method = models.Method("POST")
				tc.HTTPReq.ProtoMajor = 1
				tc.HTTPReq.ProtoMinor = 1
				tc.HTTPReq.Body = fmt.Sprintf("slim-req-%d-%s", i+1, strings.Repeat("s", 2048))
				tc.Noise = models.Noise{"header": []string{}}
			}
			reportsDir := filepath.Join(t.TempDir(), "keploy", "reports")
			realDB := reportdb.New(zap.NewNop(), reportsDir)
			realDB.SpillThresholdBytes = 1024 // exercise spilled path end-to-end
			defer func() { _ = realDB.Close() }()

			spy := &spyVerdictReportDB{TestReport: realDB}
			h.replayer.reportDB = spy
			h.replayer.testDB = namedSetsDB{prTestDB: &prTestDB{cases: h.cases}, ids: []string{"test-set-0"}}
			h.replayer.config.Test.MaxFlakyChecks = 1
			h.replayer.config.Test.MustPass = mustPass
			h.replayer.config.Test.MaxFailAttempts = 1
			h.replayer.config.DisableANSI = true
			h.replayer.hookImpl = NewHooks(prLogger(), h.replayer.config, h.instr)

			if err := h.replayer.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}

			spy.mu.Lock()
			defer spy.mu.Unlock()

			if !spy.sawSpilled {
				t.Fatalf("expected spilled test set during Start with default *Hooks")
			}
			if spy.getResultsInLoop != 0 {
				t.Fatalf("Start called GetTestCaseResults %d time(s) after RunTestSet; want 0", spy.getResultsInLoop)
			}
			if !mustPass && spy.verdictCalls != 1 {
				t.Fatalf("Start called GetTestCaseVerdictIDs %d time(s); want 1", spy.verdictCalls)
			}
			if mustPass && spy.mustPassCalls != 1 {
				t.Fatalf("Start(--must-pass) called GetTestCaseMustPassVerdicts %d time(s); want 1", spy.mustPassCalls)
			}
			if len(h.replayer.passedTCsBySetID["test-set-0"]) != 2 {
				t.Fatalf("passedTCsBySetID = %v, want 2 passed tests", h.replayer.passedTCsBySetID["test-set-0"])
			}
		})
	}
}

// rangerOnlyReportDB exposes ReportDB + TestCaseResultRanger without
// TestCaseMustPassVerdictsReader so tests can verify the RangeTestCaseResults
// fallback path under --must-pass also sees synced post-hook verdicts.
type rangerOnlyReportDB struct {
	db *reportdb.TestReport
}

func (r *rangerOnlyReportDB) GetAllTestRunIDs(ctx context.Context) ([]string, error) {
	return r.db.GetAllTestRunIDs(ctx)
}

func (r *rangerOnlyReportDB) GetTestCaseResults(ctx context.Context, testRunID, testSetID string) ([]models.TestResult, error) {
	return r.db.GetTestCaseResults(ctx, testRunID, testSetID)
}

func (r *rangerOnlyReportDB) GetReport(ctx context.Context, testRunID, testSetID string) (*models.TestReport, error) {
	return r.db.GetReport(ctx, testRunID, testSetID)
}

func (r *rangerOnlyReportDB) ClearTestCaseResults(ctx context.Context, testRunID, testSetID string) {
	r.db.ClearTestCaseResults(ctx, testRunID, testSetID)
}

func (r *rangerOnlyReportDB) InsertTestCaseResult(ctx context.Context, testRunID, testSetID string, result *models.TestResult) error {
	return r.db.InsertTestCaseResult(ctx, testRunID, testSetID, result)
}

func (r *rangerOnlyReportDB) InsertReport(ctx context.Context, testRunID, testSetID string, testReport *models.TestReport) error {
	return r.db.InsertReport(ctx, testRunID, testSetID, testReport)
}

func (r *rangerOnlyReportDB) UpdateReport(ctx context.Context, testRunID string, testCoverage any) error {
	return r.db.UpdateReport(ctx, testRunID, testCoverage)
}

func (r *rangerOnlyReportDB) RangeTestCaseResults(ctx context.Context, testRunID, testSetID string, fn func(*models.TestResult) error) error {
	return r.db.RangeTestCaseResults(ctx, testRunID, testSetID, fn)
}

type flippingMustPassHooks struct {
	prHooks
	flips map[string]models.TestStatus
}

func (h *flippingMustPassHooks) BeforeTestResult(_ context.Context, _, _ string, results []models.TestResult) error {
	for i := range results {
		if st, ok := h.flips[results[i].TestCaseID]; ok {
			results[i].Status = st
		}
	}
	return nil
}

type recordingDeleteTestDB struct {
	namedSetsDB
	mu      sync.Mutex
	deleted []string
}

func (d *recordingDeleteTestDB) DeleteTests(_ context.Context, _ string, ids []string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deleted = append(d.deleted, ids...)
	gone := make(map[string]bool, len(ids))
	for _, id := range ids {
		gone[id] = true
	}
	kept := d.cases[:0]
	for _, tc := range d.cases {
		if !gone[tc.Name] {
			kept = append(kept, tc)
		}
	}
	d.cases = kept
	return nil
}

// TestStartMustPassPostHookFlipsCustomHooksStayInMemory verifies that custom
// BeforeTestResult hooks (which inspect/mutate the full result slice) stay in
// memory even past SpillThresholdBytes and produce identical --must-pass
// delete decisions and failed/passed sets across TestCaseMustPassVerdictsReader
// and the TestCaseResultRanger fallback.
func TestStartMustPassPostHookFlipsCustomHooksStayInMemory(t *testing.T) {
	type outcome struct {
		deleted []string
		failed  []string
		passed  []string
	}

	runArm := func(t *testing.T, threshold int64, rangerOnly bool) outcome {
		t.Helper()
		provenOn(t, false)
		t.Setenv("TMPDIR", t.TempDir())

		h := newPartialRunHarness(t, 4, 0)
		pad := strings.Repeat("x", 2048)
		for _, tc := range h.cases {
			tc.HTTPReq.Body = pad
		}

		reportsDir := filepath.Join(t.TempDir(), "keploy", "reports")
		realDB := reportdb.New(zap.NewNop(), reportsDir)
		realDB.SpillThresholdBytes = threshold
		defer func() { _ = realDB.Close() }()

		var sawSpilled bool
		tdb := &recordingDeleteTestDB{
			namedSetsDB: namedSetsDB{prTestDB: &prTestDB{cases: h.cases}, ids: []string{"test-set-0"}},
		}
		if rangerOnly {
			h.replayer.reportDB = &rangerOnlyReportDB{db: realDB}
		} else {
			h.replayer.reportDB = realDB
		}
		h.replayer.testDB = tdb
		h.replayer.config.Test.MaxFlakyChecks = 1
		h.replayer.config.Test.MustPass = true
		h.replayer.config.Test.MaxFailAttempts = 1
		h.replayer.config.DisableANSI = true
		h.replayer.hookImpl = &flippingMustPassHooks{
			prHooks: prHooks{
				// test-1 and test-2 fail pre-hook; test-3 and test-4 pass pre-hook.
				wrongBody: map[string]bool{
					"test-1": true,
					"test-2": true,
				},
			},
			flips: map[string]models.TestStatus{
				"test-1": models.TestStatusPassed,  // FAILED -> PASSED (rescued)
				"test-2": models.TestStatusIgnored, // FAILED -> IGNORED (quarantined)
				"test-3": models.TestStatusFailed,  // PASSED -> FAILED (flipped)
			},
		}

		origDB := h.replayer.reportDB
		if rangerOnly {
			h.replayer.reportDB = &spillCheckRangerReportDB{
				spillCheckReportDB: spillCheckReportDB{
					ReportDB: origDB,
					realDB:   realDB,
					onInsert: func(spilled bool) { sawSpilled = sawSpilled || spilled },
				},
				ranger: origDB.(TestCaseResultRanger),
			}
		} else {
			h.replayer.reportDB = &spillCheckMustPassReportDB{
				spillCheckReportDB: spillCheckReportDB{
					ReportDB: origDB,
					realDB:   realDB,
					onInsert: func(spilled bool) { sawSpilled = sawSpilled || spilled },
				},
				mustPass: realDB,
			}
		}

		if err := h.replayer.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if sawSpilled {
			t.Fatalf("custom BeforeTestResult hook unexpectedly spilled (threshold=%d)", threshold)
		}

		tdb.mu.Lock()
		deleted := append([]string(nil), tdb.deleted...)
		tdb.mu.Unlock()
		return outcome{
			deleted: deleted,
			failed:  append([]string(nil), h.replayer.failedTCsBySetID["test-set-0"]...),
			passed:  append([]string(nil), h.replayer.passedTCsBySetID["test-set-0"]...),
		}
	}

	inMem := runArm(t, -1, false)
	lowThreshMP := runArm(t, 1024, false)
	lowThreshRanger := runArm(t, 1024, true)

	join := func(ss []string) string { return strings.Join(ss, ",") }
	if join(inMem.deleted) != "test-3" {
		t.Fatalf("in_memory deleted = %v, want [test-3]", inMem.deleted)
	}
	for name, got := range map[string]outcome{
		"low_threshold_must_pass_reader": lowThreshMP,
		"low_threshold_ranger_fallback":  lowThreshRanger,
	} {
		if join(got.deleted) != join(inMem.deleted) {
			t.Fatalf("%s deleted = %v, want %v (must match in-memory)", name, got.deleted, inMem.deleted)
		}
		if join(got.failed) != join(inMem.failed) {
			t.Fatalf("%s failed = %v, want %v (must match in-memory)", name, got.failed, inMem.failed)
		}
		if join(got.passed) != join(inMem.passed) {
			t.Fatalf("%s passed = %v, want %v (must match in-memory)", name, got.passed, inMem.passed)
		}
	}
}

// TestStartMustPassSpilledMatchesInMemory verifies that on a spilled test set
// under default *Hooks and --must-pass, delete decisions and failed/passed
// sets match the non-spilled in-memory path across both
// TestCaseMustPassVerdictsReader and the TestCaseResultRanger fallback.
func TestStartMustPassSpilledMatchesInMemory(t *testing.T) {
	type outcome struct {
		deleted []string
		failed  []string
		passed  []string
	}

	runArm := func(t *testing.T, threshold int64, rangerOnly bool) outcome {
		t.Helper()
		provenOn(t, false)
		t.Setenv("TMPDIR", t.TempDir())

		h := newPartialRunHarness(t, 4, 0)
		h.replayer.config.Test.APITimeout = 5
		for i, tc := range h.cases {
			tc.HTTPReq.Method = models.Method("POST")
			tc.HTTPReq.ProtoMajor = 1
			tc.HTTPReq.ProtoMinor = 1
			tc.HTTPReq.Body = fmt.Sprintf("mustpass-req-%d-%s", i+1, strings.Repeat("m", 2048))
			tc.Noise = models.Noise{"header": []string{}}
			if tc.Name == "test-3" {
				// Harness server always replies {"ok":true}, so test-3 fails.
				tc.HTTPResp.Body = `{"wrong":true}`
			}
		}

		reportsDir := filepath.Join(t.TempDir(), "keploy", "reports")
		realDB := reportdb.New(zap.NewNop(), reportsDir)
		realDB.SpillThresholdBytes = threshold
		defer func() { _ = realDB.Close() }()

		var sawSpilled bool
		tdb := &recordingDeleteTestDB{
			namedSetsDB: namedSetsDB{prTestDB: &prTestDB{cases: h.cases}, ids: []string{"test-set-0"}},
		}
		if rangerOnly {
			h.replayer.reportDB = &rangerOnlyReportDB{db: realDB}
		} else {
			h.replayer.reportDB = realDB
		}
		h.replayer.testDB = tdb
		h.replayer.config.Test.MaxFlakyChecks = 1
		h.replayer.config.Test.MustPass = true
		h.replayer.config.Test.MaxFailAttempts = 1
		h.replayer.config.DisableANSI = true
		h.replayer.hookImpl = NewHooks(prLogger(), h.replayer.config, h.instr)

		origDB := h.replayer.reportDB
		if rangerOnly {
			h.replayer.reportDB = &spillCheckRangerReportDB{
				spillCheckReportDB: spillCheckReportDB{
					ReportDB: origDB,
					realDB:   realDB,
					onInsert: func(spilled bool) { sawSpilled = sawSpilled || spilled },
				},
				ranger: origDB.(TestCaseResultRanger),
			}
		} else {
			h.replayer.reportDB = &spillCheckMustPassReportDB{
				spillCheckReportDB: spillCheckReportDB{
					ReportDB: origDB,
					realDB:   realDB,
					onInsert: func(spilled bool) { sawSpilled = sawSpilled || spilled },
				},
				mustPass: realDB,
			}
		}

		if err := h.replayer.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		wantSpilled := threshold > 0
		if sawSpilled != wantSpilled {
			t.Fatalf("sawSpilled = %v, want %v", sawSpilled, wantSpilled)
		}

		tdb.mu.Lock()
		deleted := append([]string(nil), tdb.deleted...)
		tdb.mu.Unlock()
		return outcome{
			deleted: deleted,
			failed:  append([]string(nil), h.replayer.failedTCsBySetID["test-set-0"]...),
			passed:  append([]string(nil), h.replayer.passedTCsBySetID["test-set-0"]...),
		}
	}

	inMem := runArm(t, -1, false)
	spilledMP := runArm(t, 1024, false)
	spilledRanger := runArm(t, 1024, true)

	join := func(ss []string) string { return strings.Join(ss, ",") }
	if join(inMem.deleted) != "test-3" {
		t.Fatalf("in_memory deleted = %v, want [test-3]", inMem.deleted)
	}
	for name, got := range map[string]outcome{
		"spilled_must_pass_reader": spilledMP,
		"spilled_ranger_fallback":  spilledRanger,
	} {
		if join(got.deleted) != join(inMem.deleted) {
			t.Fatalf("%s deleted = %v, want %v (must match in-memory)", name, got.deleted, inMem.deleted)
		}
		if join(got.failed) != join(inMem.failed) {
			t.Fatalf("%s failed = %v, want %v (must match in-memory)", name, got.failed, inMem.failed)
		}
		if join(got.passed) != join(inMem.passed) {
			t.Fatalf("%s passed = %v, want %v (must match in-memory)", name, got.passed, inMem.passed)
		}
	}
}

type spillCheckReportDB struct {
	ReportDB
	realDB   *reportdb.TestReport
	onInsert func(spilled bool)
}

func (s *spillCheckReportDB) InsertReport(ctx context.Context, testRunID, testSetID string, testReport *models.TestReport) error {
	if s.onInsert != nil {
		s.onInsert(s.realDB.IsTestSetSpilled(testRunID, testSetID))
	}
	return s.ReportDB.InsertReport(ctx, testRunID, testSetID, testReport)
}

func (s *spillCheckReportDB) EnableResultSpill(testRunID, testSetID string) {
	s.realDB.EnableResultSpill(testRunID, testSetID)
}

func (s *spillCheckReportDB) StageJudgedTestCaseResult(ctx context.Context, testRunID, testSetID string, result *models.TestResult) error {
	return s.realDB.StageJudgedTestCaseResult(ctx, testRunID, testSetID, result)
}

func (s *spillCheckReportDB) TakeStagedTestCaseResult(ctx context.Context, testRunID, testSetID, testCaseID string) error {
	return s.realDB.TakeStagedTestCaseResult(ctx, testRunID, testSetID, testCaseID)
}

func (s *spillCheckReportDB) FlushStagedTestCaseResults(ctx context.Context, testRunID, testSetID string) error {
	return s.realDB.FlushStagedTestCaseResults(ctx, testRunID, testSetID)
}

func (s *spillCheckReportDB) FlushStagedTestCaseResultsInOrder(ctx context.Context, testRunID, testSetID string, rank map[string]int) error {
	return s.realDB.FlushStagedTestCaseResultsInOrder(ctx, testRunID, testSetID, rank)
}

func (s *spillCheckReportDB) SyncTestCaseVerdicts(testRunID, testSetID string, results []models.TestResult) {
	s.realDB.SyncTestCaseVerdicts(testRunID, testSetID, results)
}

func (s *spillCheckReportDB) GetTestCaseResultsShallow(ctx context.Context, testRunID, testSetID string) ([]models.TestResult, func(context.Context) context.Context, func(), error) {
	return s.realDB.GetTestCaseResultsShallow(ctx, testRunID, testSetID)
}

type spillCheckRangerReportDB struct {
	spillCheckReportDB
	ranger TestCaseResultRanger
}

func (s *spillCheckRangerReportDB) RangeTestCaseResults(ctx context.Context, testRunID, testSetID string, fn func(*models.TestResult) error) error {
	return s.ranger.RangeTestCaseResults(ctx, testRunID, testSetID, fn)
}

type spillCheckMustPassReportDB struct {
	spillCheckReportDB
	mustPass TestCaseMustPassVerdictsReader
}

func (s *spillCheckMustPassReportDB) GetTestCaseMustPassVerdicts(ctx context.Context, testRunID, testSetID string) ([]string, []string, []string, []string, error) {
	return s.mustPass.GetTestCaseMustPassVerdicts(ctx, testRunID, testSetID)
}

func (s *spillCheckMustPassReportDB) HasCallUnmatchedFailure(ctx context.Context, testRunID, testSetID string) (bool, error) {
	return s.realDB.HasCallUnmatchedFailure(ctx, testRunID, testSetID)
}

// TestRunTestSetSpilledMidSetAppExitReadsAllRows verifies that when the app
// exits mid-set (cancelling runTestSetCtx) after earlier tests have spilled to
// disk, RunTestSet still reads back every spilled row in run order, keeps the
// "application stopped during replay" failure reason, and writes all rows with
// hydrated bodies into the persisted report.
func TestRunTestSetSpilledMidSetAppExitReadsAllRows(t *testing.T) {
	provenOn(t, false)
	t.Setenv("TMPDIR", t.TempDir())

	h := newPartialRunHarness(t, 5, 0)
	h.replayer.config.Test.APITimeout = 5
	wantReq := make(map[string]string, len(h.cases))
	for i, tc := range h.cases {
		reqBody := fmt.Sprintf("req-%d-%s", i+1, strings.Repeat("r", 2048))
		tc.HTTPReq.Method = models.Method("POST")
		tc.HTTPReq.ProtoMajor = 1
		tc.HTTPReq.ProtoMinor = 1
		tc.HTTPReq.Body = reqBody
		tc.Noise = models.Noise{"header": []string{}}
		wantReq[tc.Name] = reqBody
	}
	// Let test-1 and test-2 complete and spill, then crash the app on test-3.
	h.instr.stopAppAfterNUpdates = 4

	reportsDir := filepath.Join(t.TempDir(), "keploy", "reports")
	realDB := reportdb.New(zap.NewNop(), reportsDir)
	realDB.SpillThresholdBytes = 1024
	defer func() { _ = realDB.Close() }()
	h.replayer.reportDB = realDB
	h.replayer.hookImpl = NewHooks(prLogger(), h.replayer.config, h.instr)

	_ = h.run(t)

	if !realDB.IsTestSetSpilled("test-run-0", "test-set-0") {
		t.Fatal("expected test set to spill before mid-set app exit")
	}

	rep, err := realDB.GetReport(context.Background(), "test-run-0", "test-set-0")
	if err != nil {
		t.Fatalf("GetReport: %v", err)
	}
	if !strings.Contains(rep.FailureReason, "application stopped during replay") {
		t.Fatalf("FailureReason = %q, want substring %q", rep.FailureReason, "application stopped during replay")
	}
	if len(rep.Tests) < 2 {
		t.Fatalf("len(rep.Tests) = %d, want at least 2 spilled rows persisted", len(rep.Tests))
	}
	for i, tr := range rep.Tests {
		wantID := fmt.Sprintf("test-%d", i+1)
		if tr.TestCaseID != wantID {
			t.Fatalf("rep.Tests[%d].TestCaseID = %q, want %q (run order)", i, tr.TestCaseID, wantID)
		}
		if tr.Req.Body != wantReq[wantID] {
			t.Fatalf("rep.Tests[%d] Req.Body mismatch (got len=%d want len=%d)", i, len(tr.Req.Body), len(wantReq[wantID]))
		}
		if tr.Status == models.TestStatusPassed && tr.Res.Body != `{"ok":true}` {
			t.Fatalf("rep.Tests[%d] Res.Body = %q, want %q", i, tr.Res.Body, `{"ok":true}`)
		}
	}
}

type cancelAfterStageDB struct {
	*reportdb.TestReport
	mu          sync.Mutex
	staged      int
	cancelAfter int
	cancel      context.CancelFunc
}

func (c *cancelAfterStageDB) StageJudgedTestCaseResult(ctx context.Context, testRunID, testSetID string, result *models.TestResult) error {
	err := c.TestReport.StageJudgedTestCaseResult(ctx, testRunID, testSetID, result)
	c.mu.Lock()
	c.staged++
	shouldCancel := c.staged == c.cancelAfter && c.cancel != nil
	c.mu.Unlock()
	if shouldCancel {
		c.cancel()
	}
	return err
}

// TestRunTestSetSpilledParentCtxCancelReadsAllRows verifies that cancelling
// the parent context mid-set (Ctrl+C) after earlier rows have spilled still
// reads back every spilled row in run order and persists all of them into the
// report.
func TestRunTestSetSpilledParentCtxCancelReadsAllRows(t *testing.T) {
	provenOn(t, false)
	t.Setenv("TMPDIR", t.TempDir())

	h := newPartialRunHarness(t, 4, 0)
	h.replayer.config.Test.APITimeout = 5
	wantReq := make(map[string]string, len(h.cases))
	for i, tc := range h.cases {
		reqBody := fmt.Sprintf("cancel-req-%d-%s", i+1, strings.Repeat("c", 2048))
		tc.HTTPReq.Method = models.Method("POST")
		tc.HTTPReq.ProtoMajor = 1
		tc.HTTPReq.ProtoMinor = 1
		tc.HTTPReq.Body = reqBody
		tc.Noise = models.Noise{"header": []string{}}
		wantReq[tc.Name] = reqBody
	}

	reportsDir := filepath.Join(t.TempDir(), "keploy", "reports")
	realDB := reportdb.New(zap.NewNop(), reportsDir)
	realDB.SpillThresholdBytes = 1024
	defer func() { _ = realDB.Close() }()

	parentCtx, cancelParent := context.WithTimeout(context.Background(), prTimeout)
	defer cancelParent()
	h.replayer.reportDB = &cancelAfterStageDB{
		TestReport:  realDB,
		cancelAfter: 2,
		cancel:      cancelParent,
	}
	h.replayer.hookImpl = NewHooks(prLogger(), h.replayer.config, h.instr)

	_, err := h.replayer.RunTestSet(parentCtx, "test-set-0", "test-run-0", false)
	if err != nil {
		t.Fatalf("RunTestSet returned unexpected error: %v", err)
	}
	if !realDB.IsTestSetSpilled("test-run-0", "test-set-0") {
		t.Fatal("expected test set to spill before parent context cancellation")
	}

	rep, err := realDB.GetReport(context.Background(), "test-run-0", "test-set-0")
	if err != nil {
		t.Fatalf("GetReport: %v", err)
	}
	if len(rep.Tests) < 2 {
		t.Fatalf("len(rep.Tests) = %d, want at least 2 spilled rows persisted", len(rep.Tests))
	}
	for i, tr := range rep.Tests {
		wantID := fmt.Sprintf("test-%d", i+1)
		if tr.TestCaseID != wantID {
			t.Fatalf("rep.Tests[%d].TestCaseID = %q, want %q (run order)", i, tr.TestCaseID, wantID)
		}
		if tr.Req.Body != wantReq[wantID] {
			t.Fatalf("rep.Tests[%d] Req.Body mismatch (got len=%d want len=%d)", i, len(tr.Req.Body), len(wantReq[wantID]))
		}
		if tr.Status == models.TestStatusPassed && tr.Res.Body != `{"ok":true}` {
			t.Fatalf("rep.Tests[%d] Res.Body = %q, want %q", i, tr.Res.Body, `{"ok":true}`)
		}
	}
}

type spyShallowReportDB struct {
	*reportdb.TestReport
	mu               sync.Mutex
	stageCalls       int
	flushCalls       int
	shallowCalls     int
	fullGetCalls     int
	insertReportSeen bool
}

func (s *spyShallowReportDB) StageJudgedTestCaseResult(ctx context.Context, testRunID, testSetID string, result *models.TestResult) error {
	s.mu.Lock()
	s.stageCalls++
	s.mu.Unlock()
	return s.TestReport.StageJudgedTestCaseResult(ctx, testRunID, testSetID, result)
}

func (s *spyShallowReportDB) FlushStagedTestCaseResults(ctx context.Context, testRunID, testSetID string) error {
	s.mu.Lock()
	s.flushCalls++
	s.mu.Unlock()
	return s.TestReport.FlushStagedTestCaseResults(ctx, testRunID, testSetID)
}

func (s *spyShallowReportDB) FlushStagedTestCaseResultsInOrder(ctx context.Context, testRunID, testSetID string, rank map[string]int) error {
	s.mu.Lock()
	s.flushCalls++
	s.mu.Unlock()
	return s.TestReport.FlushStagedTestCaseResultsInOrder(ctx, testRunID, testSetID, rank)
}

func (s *spyShallowReportDB) GetTestCaseResultsShallow(ctx context.Context, testRunID, testSetID string) ([]models.TestResult, func(context.Context) context.Context, func(), error) {
	s.mu.Lock()
	s.shallowCalls++
	s.mu.Unlock()
	return s.TestReport.GetTestCaseResultsShallow(ctx, testRunID, testSetID)
}

func (s *spyShallowReportDB) GetTestCaseResults(ctx context.Context, testRunID, testSetID string) ([]models.TestResult, error) {
	s.mu.Lock()
	s.fullGetCalls++
	s.mu.Unlock()
	return s.TestReport.GetTestCaseResults(ctx, testRunID, testSetID)
}

func (s *spyShallowReportDB) InsertReport(ctx context.Context, testRunID, testSetID string, testReport *models.TestReport) error {
	if testReport != nil && testReport.Status != string(models.TestStatusRunning) {
		s.mu.Lock()
		s.insertReportSeen = true
		s.mu.Unlock()
	}
	return s.TestReport.InsertReport(ctx, testRunID, testSetID, testReport)
}

// TestRunTestSetDefaultHooksUsesShallowReadAndStreamingInsertReport verifies
// that when hookImpl is the default OSS *Hooks, RunTestSet stages judged rows
// directly in reportDB, reads shallow metadata post-loop without materializing
// spilled bodies, and streams full hydrated bodies into the persisted report.
func TestRunTestSetDefaultHooksUsesShallowReadAndStreamingInsertReport(t *testing.T) {
	provenOn(t, false)
	t.Setenv("TMPDIR", t.TempDir())

	h := newPartialRunHarness(t, 3, 0)
	h.replayer.config.Test.APITimeout = 5
	wantReq := make(map[string]string, len(h.cases))
	for i, tc := range h.cases {
		body := fmt.Sprintf("default-hooks-req-%d-%s", i+1, strings.Repeat("h", 2048))
		tc.HTTPReq.Method = models.Method("POST")
		tc.HTTPReq.ProtoMajor = 1
		tc.HTTPReq.ProtoMinor = 1
		tc.HTTPReq.Body = body
		tc.Noise = models.Noise{"header": []string{}}
		wantReq[tc.Name] = body
	}

	reportsDir := filepath.Join(t.TempDir(), "keploy", "reports")
	realDB := reportdb.New(zap.NewNop(), reportsDir)
	realDB.SpillThresholdBytes = 1024
	defer func() { _ = realDB.Close() }()

	spy := &spyShallowReportDB{TestReport: realDB}
	h.replayer.reportDB = spy
	h.replayer.hookImpl = NewHooks(prLogger(), h.replayer.config, h.instr)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	status, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", false)
	if err != nil {
		t.Fatalf("RunTestSet: %v", err)
	}
	if status != models.TestSetStatusPassed {
		t.Fatalf("status = %q, want PASSED", status)
	}

	spy.mu.Lock()
	stageCalls := spy.stageCalls
	flushCalls := spy.flushCalls
	shallowCalls := spy.shallowCalls
	fullGetCalls := spy.fullGetCalls
	spy.mu.Unlock()

	if stageCalls != 3 || flushCalls != 1 {
		t.Fatalf("stager calls: stage=%d flush=%d, want stage=3 flush=1", stageCalls, flushCalls)
	}
	if shallowCalls != 1 || fullGetCalls != 0 {
		t.Fatalf("post-loop reads: shallow=%d full=%d, want shallow=1 full=0", shallowCalls, fullGetCalls)
	}

	rep, err := realDB.GetReport(context.Background(), "test-run-0", "test-set-0")
	if err != nil {
		t.Fatalf("GetReport: %v", err)
	}
	if len(rep.Tests) != 3 {
		t.Fatalf("len(rep.Tests) = %d, want 3", len(rep.Tests))
	}
	for i, tr := range rep.Tests {
		wantID := fmt.Sprintf("test-%d", i+1)
		if tr.TestCaseID != wantID {
			t.Fatalf("rep.Tests[%d].TestCaseID = %q, want %q", i, tr.TestCaseID, wantID)
		}
		if tr.Req.Body != wantReq[wantID] {
			t.Fatalf("rep.Tests[%d] Req.Body mismatch (got len=%d want len=%d)", i, len(tr.Req.Body), len(wantReq[wantID]))
		}
		if tr.Res.Body != `{"ok":true}` {
			t.Fatalf("rep.Tests[%d] Res.Body = %q, want %q", i, tr.Res.Body, `{"ok":true}`)
		}
	}
}

// TestRunTestSetSpilledJSONOutputPreservesHydratedBodies verifies that
// `keploy test --json` (config.JSONOutput == true) under default *Hooks emits
// full hydrated request, response, expected, and actual bodies on stdout
// instead of empty strings from a shallow read.
func TestRunTestSetSpilledJSONOutputPreservesHydratedBodies(t *testing.T) {
	provenOn(t, false)
	t.Setenv("TMPDIR", t.TempDir())

	h := newPartialRunHarness(t, 3, 0)
	h.replayer.config.Test.APITimeout = 5
	h.replayer.config.JSONOutput = true
	var outBuf bytes.Buffer
	h.replayer.console = &outBuf

	wantReq := make(map[string]string, len(h.cases))
	for i, tc := range h.cases {
		body := fmt.Sprintf("json-out-req-%d-%s", i+1, strings.Repeat("j", 2048))
		tc.HTTPReq.Method = models.Method("POST")
		tc.HTTPReq.ProtoMajor = 1
		tc.HTTPReq.ProtoMinor = 1
		tc.HTTPReq.Body = body
		tc.Noise = models.Noise{"header": []string{}}
		wantReq[tc.Name] = body
	}

	reportsDir := filepath.Join(t.TempDir(), "keploy", "reports")
	realDB := reportdb.New(zap.NewNop(), reportsDir)
	realDB.SpillThresholdBytes = 1024
	defer func() { _ = realDB.Close() }()

	spy := &spyShallowReportDB{TestReport: realDB}
	h.replayer.reportDB = spy
	h.replayer.hookImpl = NewHooks(prLogger(), h.replayer.config, h.instr)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	status, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", false)
	if err != nil {
		t.Fatalf("RunTestSet: %v", err)
	}
	if status != models.TestSetStatusPassed {
		t.Fatalf("status = %q, want PASSED", status)
	}

	spy.mu.Lock()
	stageCalls := spy.stageCalls
	shallowCalls := spy.shallowCalls
	fullGetCalls := spy.fullGetCalls
	spy.mu.Unlock()
	if stageCalls != 0 || shallowCalls != 0 || fullGetCalls != 1 {
		t.Fatalf("JSONOutput calls: stage=%d shallow=%d full=%d, want stage=0 shallow=0 full=1", stageCalls, shallowCalls, fullGetCalls)
	}
	if realDB.IsTestSetSpilled("test-run-0", "test-set-0") {
		t.Fatal("JSONOutput run must not spill when full slice will be read back")
	}

	// RunTestSet writes per-test status lines to console before emitting the
	// trailing JSON report line when JSONOutput is enabled; extract that line.
	var jsonLine []byte
	for _, line := range bytes.Split(bytes.TrimSpace(outBuf.Bytes()), []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if bytes.HasPrefix(trimmed, []byte("{")) {
			jsonLine = trimmed
		}
	}
	if len(jsonLine) == 0 {
		t.Fatalf("no JSON report line found on --json console output (raw=%q)", outBuf.String())
	}
	var decoded models.TestReport
	if err := json.Unmarshal(jsonLine, &decoded); err != nil {
		t.Fatalf("unmarshal --json stdout: %v (line=%q)", err, string(jsonLine))
	}
	if len(decoded.Tests) != 3 {
		t.Fatalf("decoded --json report has %d tests, want 3", len(decoded.Tests))
	}
	for i, tr := range decoded.Tests {
		wantID := fmt.Sprintf("test-%d", i+1)
		if tr.TestCaseID != wantID {
			t.Fatalf("decoded.Tests[%d].TestCaseID = %q, want %q", i, tr.TestCaseID, wantID)
		}
		if tr.Req.Body != wantReq[wantID] {
			t.Fatalf("decoded.Tests[%d].Req.Body len=%d, want %d", i, len(tr.Req.Body), len(wantReq[wantID]))
		}
		if tr.Res.Body != `{"ok":true}` {
			t.Fatalf("decoded.Tests[%d].Res.Body = %q, want %q", i, tr.Res.Body, `{"ok":true}`)
		}
		if len(tr.Result.BodyResult) == 0 || tr.Result.BodyResult[0].Expected != `{"ok":true}` || tr.Result.BodyResult[0].Actual != `{"ok":true}` {
			t.Fatalf("decoded.Tests[%d].Result.BodyResult = %+v, want hydrated expected/actual", i, tr.Result.BodyResult)
		}
	}
}

// TestRunTestSetCustomHooksDoNotSpill verifies that custom hooks skip result
// staging and spilling so GetTestCaseResults never allocates duplicate string
// copies on read-back.
func TestRunTestSetCustomHooksDoNotSpill(t *testing.T) {
	provenOn(t, false)
	t.Setenv("TMPDIR", t.TempDir())

	h := newPartialRunHarness(t, 3, 0)
	wantReq := make(map[string]string, len(h.cases))
	for i, tc := range h.cases {
		body := fmt.Sprintf("custom-hooks-req-%d-%s", i+1, strings.Repeat("e", 2048))
		tc.HTTPReq.Body = body
		wantReq[tc.Name] = body
	}

	reportsDir := filepath.Join(t.TempDir(), "keploy", "reports")
	realDB := reportdb.New(zap.NewNop(), reportsDir)
	realDB.SpillThresholdBytes = 1024
	defer func() { _ = realDB.Close() }()

	spy := &spyShallowReportDB{TestReport: realDB}
	h.replayer.reportDB = spy
	// prHooks is a custom non-*Hooks TestHooks implementation.
	h.replayer.hookImpl = prHooks{}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", false); err != nil {
		t.Fatalf("RunTestSet: %v", err)
	}

	spy.mu.Lock()
	stageCalls := spy.stageCalls
	shallowCalls := spy.shallowCalls
	fullGetCalls := spy.fullGetCalls
	spy.mu.Unlock()
	if stageCalls != 0 || shallowCalls != 0 || fullGetCalls != 1 {
		t.Fatalf("custom hooks calls: stage=%d shallow=%d full=%d, want stage=0 shallow=0 full=1", stageCalls, shallowCalls, fullGetCalls)
	}
	if realDB.IsTestSetSpilled("test-run-0", "test-set-0") {
		t.Fatal("custom hooks run must not spill when full slice will be read back")
	}
	got, err := realDB.GetTestCaseResults(context.Background(), "test-run-0", "test-set-0")
	if err != nil {
		t.Fatalf("GetTestCaseResults: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("len(got) = %d, want 3", len(got))
	}
	for i, tr := range got {
		wantID := fmt.Sprintf("test-%d", i+1)
		if tr.TestCaseID != wantID {
			t.Fatalf("got[%d].TestCaseID = %q, want %q", i, tr.TestCaseID, wantID)
		}
		if tr.Req.Body != wantReq[wantID] {
			t.Fatalf("got[%d].Req.Body len=%d, want %d", i, len(tr.Req.Body), len(wantReq[wantID]))
		}
	}
}

// interfaceOnlyReportDB embeds only the ReportDB interface (hiding optional
// spill/staging methods on the underlying *reportdb.TestReport), matching
// external wrappers that read back full rows via GetTestCaseResults.
type interfaceOnlyReportDB struct {
	ReportDB
}

// TestRunTestSetInterfaceOnlyReportDBWrapperDoesNotSpill verifies that a
// ReportDB wrapper exposing only the ReportDB interface never opts into
// spilling during RunTestSet, even when default hooks and YAML output are
// active and body bytes exceed SpillThresholdBytes.
func TestRunTestSetInterfaceOnlyReportDBWrapperDoesNotSpill(t *testing.T) {
	provenOn(t, false)
	t.Setenv("TMPDIR", t.TempDir())

	h := newPartialRunHarness(t, 4, 0)
	wantReq := make(map[string]string, len(h.cases))
	for i, tc := range h.cases {
		body := fmt.Sprintf("iface-wrapper-req-%d-%s", i+1, strings.Repeat("w", 2048))
		tc.HTTPReq.Body = body
		wantReq[tc.Name] = body
	}

	reportsDir := filepath.Join(t.TempDir(), "keploy", "reports")
	realDB := reportdb.New(zap.NewNop(), reportsDir)
	realDB.SpillThresholdBytes = 1024
	defer func() { _ = realDB.Close() }()

	h.replayer.reportDB = &interfaceOnlyReportDB{ReportDB: realDB}
	h.replayer.hookImpl = NewHooks(prLogger(), h.replayer.config, h.instr)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", false); err != nil {
		t.Fatalf("RunTestSet: %v", err)
	}

	if realDB.IsTestSetSpilled("test-run-0", "test-set-0") {
		t.Fatal("interface-only ReportDB wrapper must not initiate a spill")
	}
	got, err := realDB.GetTestCaseResults(context.Background(), "test-run-0", "test-set-0")
	if err != nil {
		t.Fatalf("GetTestCaseResults: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("len(got) = %d, want 4", len(got))
	}
	for i, tr := range got {
		wantID := fmt.Sprintf("test-%d", i+1)
		if tr.TestCaseID != wantID {
			t.Fatalf("got[%d].TestCaseID = %q, want %q", i, tr.TestCaseID, wantID)
		}
		if tr.Req.Body != wantReq[wantID] {
			t.Fatalf("got[%d].Req.Body len=%d, want %d", i, len(tr.Req.Body), len(wantReq[wantID]))
		}
	}
}
