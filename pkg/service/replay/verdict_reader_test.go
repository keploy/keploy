package replay

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/reportdb"
	"go.uber.org/zap"
)

// Compile-time assertions that *reportdb.TestReport implements both optional
// streaming/slim reportdb capabilities.
var (
	_ TestCaseResultRanger     = (*reportdb.TestReport)(nil)
	_ TestCaseVerdictIDsReader = (*reportdb.TestReport)(nil)
)

type spyVerdictReportDB struct {
	*reportdb.TestReport
	mu               sync.Mutex
	verdictCalls     int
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

func (s *spyVerdictReportDB) RangeTestCaseResults(ctx context.Context, testRunID, testSetID string, fn func(*models.TestResult) error) error {
	s.mu.Lock()
	s.rangeCalls++
	s.mu.Unlock()
	return s.TestReport.RangeTestCaseResults(ctx, testRunID, testSetID, fn)
}

// TestStartUsesSlimVerdictReaders verifies that Replayer.Start uses
// GetTestCaseVerdictIDs (when --must-pass is off) and RangeTestCaseResults
// (when --must-pass is on) rather than calling GetTestCaseResults again after
// RunTestSet finishes.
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
			if mustPass && spy.rangeCalls != 1 {
				t.Fatalf("Start(--must-pass) called RangeTestCaseResults %d time(s); want 1", spy.rangeCalls)
			}
			if len(h.replayer.passedTCsBySetID["test-set-0"]) != 2 {
				t.Fatalf("passedTCsBySetID = %v, want 2 passed tests", h.replayer.passedTCsBySetID["test-set-0"])
			}
		})
	}
}
