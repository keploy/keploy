package replay

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"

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
}

func (s *spyVerdictReportDB) InsertReport(ctx context.Context, testRunID, testSetID string, testReport *models.TestReport) error {
	err := s.TestReport.InsertReport(ctx, testRunID, testSetID, testReport)
	// Final report write ends RunTestSet; subsequent reads are from Start.
	if testReport != nil && testReport.Status != string(models.TestStatusRunning) {
		s.mu.Lock()
		s.inStartPhase = true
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
			h.replayer.hookImpl = &spyAfterRunEmptyHooks{db: realDB}

			if err := h.replayer.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}

			spy.mu.Lock()
			defer spy.mu.Unlock()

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

// TestStartMustPassPostHookFlipsSpilledMatchesInMemory verifies that on a
// spilled test set under --must-pass, post-hook verdict flips
// (FAILED->PASSED rescue, FAILED->IGNORED quarantine, PASSED->FAILED flip)
// produce the exact same delete decisions and failed/passed sets as the
// non-spilled in-memory path, across both TestCaseMustPassVerdictsReader and
// the TestCaseResultRanger fallback.
func TestStartMustPassPostHookFlipsSpilledMatchesInMemory(t *testing.T) {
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
		// Pad request bodies so a 1024-byte threshold reliably spills.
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
