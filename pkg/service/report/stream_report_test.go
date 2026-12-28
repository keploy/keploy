package report

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/reportdb"
	"go.uber.org/zap"
)

type streamingReportDB struct {
	runs         []string
	reports      map[string]*models.TestReport
	streamCalled int
	getCalled    int
}

func (s *streamingReportDB) GetAllTestRunIDs(context.Context) ([]string, error) {
	return s.runs, nil
}

func (s *streamingReportDB) GetReport(context.Context, string, string) (*models.TestReport, error) {
	s.getCalled++
	return nil, errors.New("GetReport should not be called when StreamReport is available")
}

func (s *streamingReportDB) StreamReport(_ context.Context, _ string, testSetID string, onTest func(*models.TestResult) error) (*models.TestReport, error) {
	s.streamCalled++
	rep, ok := s.reports[testSetID]
	if !ok {
		return nil, errors.New("not found")
	}
	head := *rep
	head.Tests = nil
	for i := range rep.Tests {
		tc := rep.Tests[i]
		if err := onTest(&tc); err != nil {
			return nil, err
		}
	}
	return &head, nil
}

type legacyGetReportDB struct {
	runs    []string
	reports map[string]*models.TestReport
}

func (l *legacyGetReportDB) GetAllTestRunIDs(context.Context) ([]string, error) { return l.runs, nil }
func (l *legacyGetReportDB) GetReport(_ context.Context, _ string, testSetID string) (*models.TestReport, error) {
	rep, ok := l.reports[testSetID]
	if !ok {
		return nil, errors.New("not found")
	}
	cp := *rep
	cp.Tests = append([]models.TestResult(nil), rep.Tests...)
	return &cp, nil
}

type stubTestDB struct {
	sets []string
}

func (s stubTestDB) GetReportTestSets(context.Context, string) ([]string, error) { return s.sets, nil }

func richFixtureReport() *models.TestReport {
	return &models.TestReport{
		Version:   "api.keploy.io/v1beta1",
		Name:      "test-set-0-report",
		Status:    "FAILED",
		Total:     4,
		Success:   1,
		Failure:   1,
		Obsolete:  1,
		Ignored:   1,
		TimeTaken: "2.5s",
		TestSet:   "test-set-0",
		Tests: []models.TestResult{
			{
				Kind:       models.HTTP,
				Name:       "test-set-0",
				TestCaseID: "test-pass",
				Status:     models.TestStatusPassed,
				TimeTaken:  "0.5s",
				Res:        models.HTTPResp{StatusCode: 200, Body: "large-pass-body"},
			},
			{
				Kind:       models.HTTP,
				Name:       "test-set-0",
				TestCaseID: "test-fail",
				Status:     models.TestStatusFailed,
				TimeTaken:  "1.0s",
				Res:        models.HTTPResp{StatusCode: 500, Body: "boom"},
				FailureInfo: models.FailureInfo{
					Risk:     models.High,
					Category: []models.FailureCategory{models.StatusCodeChanged},
				},
				Result: models.Result{
					StatusCode: models.IntResult{Normal: false, Expected: 200, Actual: 500},
				},
			},
			{
				Kind:       models.HTTP,
				Name:       "test-set-0",
				TestCaseID: "test-obs",
				Status:     models.TestStatusObsolete,
				TimeTaken:  "0.5s",
				FailureInfo: models.FailureInfo{
					Category: []models.FailureCategory{models.DependencyMissing},
				},
				Result: models.Result{
					DepResult: []models.DepResult{{
						Name: "mock-1",
						Type: "http",
						Meta: []models.DepMetaResult{{Normal: false, Key: "mock", Expected: "mock-1", Actual: "MISSING"}},
					}},
				},
			},
			{
				Kind:       models.HTTP,
				Name:       "test-set-0",
				TestCaseID: "test-skip",
				Status:     models.TestStatusIgnored,
				SkipKind:   models.SkipQuarantined,
				SkipReason: "flaky upstream",
			},
		},
	}
}

func TestReportStreamingParityAndNoGetReport(t *testing.T) {
	ctx := context.Background()
	fixture := map[string]*models.TestReport{"test-set-0": richFixtureReport()}

	if _, ok := any(reportdb.New(zap.NewNop(), t.TempDir())).(reportStreamer); !ok {
		t.Fatalf("*reportdb.TestReport does not implement reportStreamer")
	}

	t.Run("summary_streaming_matches_legacy_byte_for_byte", func(t *testing.T) {
		streamDB := &streamingReportDB{runs: []string{"test-run-0"}, reports: fixture}
		legacyDB := &legacyGetReportDB{runs: []string{"test-run-0"}, reports: fixture}

		cfg := config.New()
		cfg.DisableANSI = true
		cfg.Report.Summary = true

		var streamBuf, legacyBuf bytes.Buffer
		rs := New(zap.NewNop(), cfg, streamDB, stubTestDB{sets: []string{"test-set-0"}})
		rs.out = bufio.NewWriter(&streamBuf)
		if err := rs.GenerateReport(ctx); err != nil {
			t.Fatalf("streaming summary GenerateReport: %v", err)
		}
		if streamDB.streamCalled != 1 || streamDB.getCalled != 0 {
			t.Fatalf("summary streamCalled=%d getCalled=%d, want 1 and 0", streamDB.streamCalled, streamDB.getCalled)
		}

		rl := New(zap.NewNop(), cfg, legacyDB, stubTestDB{sets: []string{"test-set-0"}})
		rl.out = bufio.NewWriter(&legacyBuf)
		if err := rl.GenerateReport(ctx); err != nil {
			t.Fatalf("legacy summary GenerateReport: %v", err)
		}
		if streamBuf.String() != legacyBuf.String() {
			t.Fatalf("summary output mismatch:\n--- stream ---\n%s\n--- legacy ---\n%s", streamBuf.String(), legacyBuf.String())
		}
	})

	t.Run("failed_tests_streaming_matches_legacy", func(t *testing.T) {
		streamDB := &streamingReportDB{runs: []string{"test-run-0"}, reports: fixture}
		legacyDB := &legacyGetReportDB{runs: []string{"test-run-0"}, reports: fixture}

		cfg := config.New()
		cfg.DisableANSI = true

		rs := New(zap.NewNop(), cfg, streamDB, stubTestDB{sets: []string{"test-set-0"}})
		gotStream, err := rs.collectFailedTests(ctx, "test-run-0", []string{"test-set-0"})
		if err != nil {
			t.Fatalf("streaming collectFailedTests: %v", err)
		}
		if streamDB.streamCalled != 1 || streamDB.getCalled != 0 {
			t.Fatalf("collectFailedTests streamCalled=%d getCalled=%d, want 1 and 0", streamDB.streamCalled, streamDB.getCalled)
		}

		rl := New(zap.NewNop(), cfg, legacyDB, stubTestDB{sets: []string{"test-set-0"}})
		gotLegacy, err := rl.collectFailedTests(ctx, "test-run-0", []string{"test-set-0"})
		if err != nil {
			t.Fatalf("legacy collectFailedTests: %v", err)
		}
		if len(gotStream) != len(gotLegacy) || len(gotStream) != 2 {
			t.Fatalf("got %d streamed vs %d legacy failed/dep-notice tests, want 2", len(gotStream), len(gotLegacy))
		}
		for i := range gotStream {
			if gotStream[i].TestCaseID != gotLegacy[i].TestCaseID {
				t.Fatalf("test[%d] id=%q, want %q", i, gotStream[i].TestCaseID, gotLegacy[i].TestCaseID)
			}
		}
	})

	t.Run("specific_test_cases_streaming_matches_legacy_byte_for_byte", func(t *testing.T) {
		streamDB := &streamingReportDB{runs: []string{"test-run-0"}, reports: fixture}
		legacyDB := &legacyGetReportDB{runs: []string{"test-run-0"}, reports: fixture}

		cfg := config.New()
		cfg.DisableANSI = true
		cfg.Report.TestCaseIDs = []string{"test-pass", "test-fail"}

		var streamBuf, legacyBuf bytes.Buffer
		rs := New(zap.NewNop(), cfg, streamDB, stubTestDB{sets: []string{"test-set-0"}})
		rs.out = bufio.NewWriter(&streamBuf)
		if err := rs.GenerateReport(ctx); err != nil {
			t.Fatalf("streaming specific GenerateReport: %v", err)
		}
		if streamDB.streamCalled != 1 || streamDB.getCalled != 0 {
			t.Fatalf("specific streamCalled=%d getCalled=%d, want 1 and 0", streamDB.streamCalled, streamDB.getCalled)
		}

		rl := New(zap.NewNop(), cfg, legacyDB, stubTestDB{sets: []string{"test-set-0"}})
		rl.out = bufio.NewWriter(&legacyBuf)
		if err := rl.GenerateReport(ctx); err != nil {
			t.Fatalf("legacy specific GenerateReport: %v", err)
		}
		if streamBuf.String() != legacyBuf.String() {
			t.Fatalf("specific output mismatch:\n--- stream ---\n%s\n--- legacy ---\n%s", streamBuf.String(), legacyBuf.String())
		}
	})
}
