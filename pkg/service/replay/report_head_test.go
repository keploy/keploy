package replay

import (
	"context"
	"errors"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/reportdb"
	"go.uber.org/zap"
)

type headOnlyReportDB struct {
	headCalled int
	getCalled  int
	headReport *models.TestReport
	headErr    error
}

func (f *headOnlyReportDB) GetAllTestRunIDs(context.Context) ([]string, error) { return nil, nil }
func (f *headOnlyReportDB) GetTestCaseResults(context.Context, string, string) ([]models.TestResult, error) {
	return nil, nil
}
func (f *headOnlyReportDB) GetReport(context.Context, string, string) (*models.TestReport, error) {
	f.getCalled++
	return nil, errors.New("GetReport should not be called when GetReportHead is available")
}
func (f *headOnlyReportDB) GetReportHead(context.Context, string, string) (*models.TestReport, error) {
	f.headCalled++
	return f.headReport, f.headErr
}
func (f *headOnlyReportDB) ClearTestCaseResults(context.Context, string, string) {}
func (f *headOnlyReportDB) InsertTestCaseResult(context.Context, string, string, *models.TestResult) error {
	return nil
}
func (f *headOnlyReportDB) InsertReport(context.Context, string, string, *models.TestReport) error {
	return nil
}
func (f *headOnlyReportDB) UpdateReport(context.Context, string, any) error { return nil }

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

func TestGetTestSetStatusUsesGetReportHead(t *testing.T) {
	ctx := context.Background()

	t.Run("prefers_GetReportHead", func(t *testing.T) {
		db := &headOnlyReportDB{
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
		if db.headCalled != 1 || db.getCalled != 0 {
			t.Fatalf("headCalled=%d getCalled=%d, want 1 and 0", db.headCalled, db.getCalled)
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

	t.Run("real_reportdb_implements_head_reader", func(t *testing.T) {
		dir := t.TempDir()
		realDB := reportdb.New(zap.NewNop(), dir)
		if _, ok := any(realDB).(reportHeadReader); !ok {
			t.Fatalf("*reportdb.TestReport does not implement reportHeadReader")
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
	})
}
