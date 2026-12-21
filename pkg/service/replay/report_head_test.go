package replay

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/reportdb"
	"go.uber.org/zap"
)

type streamOnlyReportDB struct {
	streamCalled int
	getCalled    int
	headReport   *models.TestReport
	streamErr    error
}

func (f *streamOnlyReportDB) GetAllTestRunIDs(context.Context) ([]string, error) { return nil, nil }
func (f *streamOnlyReportDB) GetTestCaseResults(context.Context, string, string) ([]models.TestResult, error) {
	return nil, nil
}
func (f *streamOnlyReportDB) GetReport(context.Context, string, string) (*models.TestReport, error) {
	f.getCalled++
	return nil, errors.New("GetReport should not be called when StreamReport is available")
}
func (f *streamOnlyReportDB) StreamReport(context.Context, string, string, func(*models.TestResult) error) (*models.TestReport, error) {
	f.streamCalled++
	return f.headReport, f.streamErr
}
func (f *streamOnlyReportDB) ClearTestCaseResults(context.Context, string, string) {}
func (f *streamOnlyReportDB) InsertTestCaseResult(context.Context, string, string, *models.TestResult) error {
	return nil
}
func (f *streamOnlyReportDB) InsertReport(context.Context, string, string, *models.TestReport) error {
	return nil
}
func (f *streamOnlyReportDB) UpdateReport(context.Context, string, any) error { return nil }

type legacyOnlyReportDB struct {
	getCalled int
	rep       *models.TestReport
}

func (f *legacyOnlyReportDB) GetAllTestRunIDs(context.Context) ([]string, error) { return nil, nil }
func (f *legacyOnlyReportDB) GetTestCaseResults(context.Context, string, string) ([]models.TestResult, error) {
	return nil, nil
}
func (f *legacyOnlyReportDB) GetReport(context.Context, string, string) (*models.TestReport, error) {
	f.getCalled++
	return f.rep, nil
}
func (f *legacyOnlyReportDB) ClearTestCaseResults(context.Context, string, string) {}
func (f *legacyOnlyReportDB) InsertTestCaseResult(context.Context, string, string, *models.TestResult) error {
	return nil
}
func (f *legacyOnlyReportDB) InsertReport(context.Context, string, string, *models.TestReport) error {
	return nil
}
func (f *legacyOnlyReportDB) UpdateReport(context.Context, string, any) error { return nil }

func TestGetTestSetStatusUsesStreamReport(t *testing.T) {
	ctx := context.Background()

	t.Run("prefers_StreamReport", func(t *testing.T) {
		db := &streamOnlyReportDB{
			headReport: &models.TestReport{Status: string(models.TestSetStatusPassed)},
		}
		r := &Replayer{reportDB: db}
		got, err := r.GetTestSetStatus(ctx, "test-run-0", "test-set-0")
		if err != nil {
			t.Fatalf("GetTestSetStatus: %v", err)
		}
		if got != models.TestSetStatusPassed {
			t.Fatalf("status = %v, want PASSED", got)
		}
		if db.streamCalled != 1 || db.getCalled != 0 {
			t.Fatalf("streamCalled=%d getCalled=%d, want 1 and 0", db.streamCalled, db.getCalled)
		}
	})

	t.Run("falls_back_to_GetReport", func(t *testing.T) {
		db := &legacyOnlyReportDB{
			rep: &models.TestReport{Status: string(models.TestSetStatusFailed)},
		}
		r := &Replayer{reportDB: db}
		got, err := r.GetTestSetStatus(ctx, "test-run-0", "test-set-0")
		if err != nil {
			t.Fatalf("GetTestSetStatus fallback: %v", err)
		}
		if got != models.TestSetStatusFailed {
			t.Fatalf("status = %v, want FAILED", got)
		}
		if db.getCalled != 1 {
			t.Fatalf("getCalled=%d, want 1", db.getCalled)
		}
	})

	t.Run("real_reportdb_validates_items_while_streaming", func(t *testing.T) {
		dir := t.TempDir()
		realDB := reportdb.New(zap.NewNop(), dir)
		if _, ok := any(realDB).(reportStreamReader); !ok {
			t.Fatalf("*reportdb.TestReport does not implement reportStreamReader")
		}
		rep := &models.TestReport{
			Version: "api.keploy.io/v1beta1",
			Status:  string(models.TestSetStatusPassed),
			TestSet: "test-set-0",
			Total:   1,
			Success: 1,
			Tests: []models.TestResult{
				{TestCaseID: "test-1", Status: models.TestStatusPassed},
			},
		}
		if err := realDB.InsertReport(ctx, "test-run-0", "test-set-0", rep); err != nil {
			t.Fatal(err)
		}
		r := &Replayer{reportDB: realDB}
		got, err := r.GetTestSetStatus(ctx, "test-run-0", "test-set-0")
		if err != nil {
			t.Fatalf("GetTestSetStatus(realDB): %v", err)
		}
		if got != models.TestSetStatusPassed {
			t.Fatalf("status = %v, want PASSED", got)
		}

		// Malformed test item inside tests: must fail GetTestSetStatus.
		badPath := filepath.Join(dir, "test-run-bad", "test-set-bad-report.yaml")
		if err := os.MkdirAll(filepath.Dir(badPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(badPath, []byte("status: PASSED\ntests:\n  - test_case_id: t1\n    started: notanumber\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err = r.GetTestSetStatus(ctx, "test-run-bad", "test-set-bad")
		if err == nil || got != models.TestSetStatusFailed {
			t.Fatalf("GetTestSetStatus(invalid item) = (%v, %v), want (FAILED, error)", got, err)
		}
	})
}
