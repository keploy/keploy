package diff

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/reportdb"
	"go.uber.org/zap"
)

type streamingDiffReportDB struct {
	reports      map[string]map[string]*models.TestReport
	streamCalled int
	getCalled    int
}

func (s *streamingDiffReportDB) GetReport(context.Context, string, string) (*models.TestReport, error) {
	s.getCalled++
	return nil, errors.New("GetReport should not be called when StreamReport is available")
}

func (s *streamingDiffReportDB) StreamReport(_ context.Context, runID string, testSetID string, onTest func(*models.TestResult) error) (*models.TestReport, error) {
	s.streamCalled++
	rep := s.reports[runID][testSetID]
	if rep == nil {
		return nil, errors.New("report not found")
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

func TestDiffStreamsStatusesWithoutBodies(t *testing.T) {
	ctx := context.Background()

	if _, ok := any(reportdb.New(zap.NewNop(), t.TempDir())).(reportStreamer); !ok {
		t.Fatalf("*reportdb.TestReport does not implement reportStreamer")
	}

	r1 := &models.TestReport{
		Tests: []models.TestResult{
			{TestCaseID: "test-1", Status: models.TestStatusPassed, Res: models.HTTPResp{Body: "huge-body-1"}},
			{TestCaseID: "test-2", Status: models.TestStatusFailed, Res: models.HTTPResp{Body: "huge-body-2"}},
			{TestCaseID: "test-3", Status: models.TestStatusPassed, Res: models.HTTPResp{Body: "huge-body-3"}},
		},
	}
	r2 := &models.TestReport{
		Tests: []models.TestResult{
			{TestCaseID: "test-1", Status: models.TestStatusFailed, Res: models.HTTPResp{Body: "huge-body-4"}},
			{TestCaseID: "test-2", Status: models.TestStatusPassed, Res: models.HTTPResp{Body: "huge-body-5"}},
			{TestCaseID: "test-4", Status: models.TestStatusPassed, Res: models.HTTPResp{Body: "huge-body-6"}},
		},
	}

	db := &streamingDiffReportDB{
		reports: map[string]map[string]*models.TestReport{
			"test-run-1": {"test-set-0": r1},
			"test-run-2": {"test-set-0": r2},
		},
	}

	d := New(zap.NewNop(), db, nil)
	got1, err := d.loadReportStatuses(ctx, "test-run-1", "test-set-0")
	if err != nil {
		t.Fatalf("loadReportStatuses(run1): %v", err)
	}
	got2, err := d.loadReportStatuses(ctx, "test-run-2", "test-set-0")
	if err != nil {
		t.Fatalf("loadReportStatuses(run2): %v", err)
	}
	if db.streamCalled != 2 || db.getCalled != 0 {
		t.Fatalf("streamCalled=%d getCalled=%d, want 2 and 0", db.streamCalled, db.getCalled)
	}
	for _, tr := range append(got1.Tests, got2.Tests...) {
		if tr.Res.Body != "" {
			t.Fatalf("loadReportStatuses retained body for %q", tr.TestCaseID)
		}
	}

	gotDiff := ComputeDiff(got1, got2)
	wantDiff := ComputeDiff(r1, r2)
	if !reflect.DeepEqual(gotDiff, wantDiff) {
		t.Fatalf("ComputeDiff mismatch:\ngot:  %+v\nwant: %+v", gotDiff, wantDiff)
	}
}
