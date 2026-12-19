package tools

import (
	"context"
	"errors"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/reportdb"
	"go.uber.org/zap"
)

type streamNormaliseReportDB struct {
	rep          *models.TestReport
	streamCalled int
	getCalled    int
}

func (s *streamNormaliseReportDB) GetAllTestRunIDs(context.Context) ([]string, error) {
	return []string{"test-run-0"}, nil
}
func (s *streamNormaliseReportDB) GetReport(context.Context, string, string) (*models.TestReport, error) {
	s.getCalled++
	return nil, errors.New("GetReport should not be called for selected tests when StreamReport is available")
}
func (s *streamNormaliseReportDB) StreamReport(_ context.Context, _, _ string, onTest func(*models.TestResult) error) (*models.TestReport, error) {
	s.streamCalled++
	head := *s.rep
	head.Tests = nil
	for i := range s.rep.Tests {
		tc := s.rep.Tests[i]
		if err := onTest(&tc); err != nil {
			return nil, err
		}
	}
	return &head, nil
}

type streamNormaliseTestDB struct {
	cases   []*models.TestCase
	updated []*models.TestCase
}

func (s *streamNormaliseTestDB) GetAllTestSetIDs(context.Context) ([]string, error) { return nil, nil }
func (s *streamNormaliseTestDB) GetTestCases(context.Context, string) ([]*models.TestCase, error) {
	return s.cases, nil
}
func (s *streamNormaliseTestDB) UpdateTestCase(_ context.Context, tc *models.TestCase, _ string, _ bool) error {
	cp := *tc
	s.updated = append(s.updated, &cp)
	return nil
}
func (s *streamNormaliseTestDB) DeleteTests(context.Context, string, []string) error { return nil }
func (s *streamNormaliseTestDB) DeleteTestSet(context.Context, string) error         { return nil }

func TestNormalizeTestCasesStreamsSelectedTests(t *testing.T) {
	ctx := context.Background()

	if _, ok := any(reportdb.New(zap.NewNop(), t.TempDir())).(reportStreamer); !ok {
		t.Fatalf("*reportdb.TestReport does not implement reportStreamer")
	}

	rdb := &streamNormaliseReportDB{
		rep: &models.TestReport{
			Tests: []models.TestResult{
				{
					TestCaseID: "test-1",
					Status:     models.TestStatusFailed,
					Res:        models.HTTPResp{StatusCode: 201, Body: `{"updated":true}`},
				},
				{
					TestCaseID: "test-2",
					Status:     models.TestStatusFailed,
					Res:        models.HTTPResp{StatusCode: 500, Body: `{"ignored":true}`},
				},
			},
		},
	}
	tdb := &streamNormaliseTestDB{
		cases: []*models.TestCase{
			{Name: "test-1", Kind: models.HTTP, HTTPResp: models.HTTPResp{StatusCode: 200, Body: `{"updated":false}`}},
			{Name: "test-2", Kind: models.HTTP, HTTPResp: models.HTTPResp{StatusCode: 200, Body: `{"ignored":false}`}},
		},
	}

	toolSvc := NewTools(zap.NewNop(), nil, tdb, rdb, nil, config.New())
	if err := toolSvc.NormalizeTestCases(ctx, "test-run-0", "test-set-0", []string{"test-1"}, nil); err != nil {
		t.Fatalf("NormalizeTestCases: %v", err)
	}
	if rdb.streamCalled != 1 || rdb.getCalled != 0 {
		t.Fatalf("streamCalled=%d getCalled=%d, want 1 and 0", rdb.streamCalled, rdb.getCalled)
	}
	if len(tdb.updated) != 1 || tdb.updated[0].Name != "test-1" || tdb.updated[0].HTTPResp.StatusCode != 201 {
		t.Fatalf("updated = %+v, want only test-1 updated to 201", tdb.updated)
	}
}
