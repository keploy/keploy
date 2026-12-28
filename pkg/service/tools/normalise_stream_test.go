package tools

import (
	"context"
	"errors"
	"strings"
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

func TestNormalizeTestCasesRefusesSkippedOrOmittedBodies(t *testing.T) {
	ctx := context.Background()

	t.Run("http body skipped refuses without updating", func(t *testing.T) {
		rdb := &streamNormaliseReportDB{
			rep: &models.TestReport{
				Tests: []models.TestResult{
					{
						TestCaseID: "http-big-1",
						Status:     models.TestStatusFailed,
						Res:        models.HTTPResp{StatusCode: 200, BodySkipped: true, BodySize: 2097152},
					},
				},
			},
		}
		tdb := &streamNormaliseTestDB{
			cases: []*models.TestCase{
				{Name: "http-big-1", Kind: models.HTTP, HTTPResp: models.HTTPResp{StatusCode: 200, Body: "recorded"}},
			},
		}
		toolSvc := NewTools(zap.NewNop(), nil, tdb, rdb, nil, config.New())
		err := toolSvc.NormalizeTestCases(ctx, "test-run-0", "test-set-0", []string{"http-big-1"}, nil)
		if err == nil {
			t.Fatal("expected error refusing skipped HTTP body normalization, got nil")
		}
		for _, want := range []string{"http-big-1", "2097152"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err.Error(), want)
			}
		}
		if len(tdb.updated) != 0 {
			t.Fatalf("UpdateTestCase called %d times, want 0", len(tdb.updated))
		}
	})

	t.Run("grpc body skipped refuses without updating", func(t *testing.T) {
		rdb := &streamNormaliseReportDB{
			rep: &models.TestReport{
				Tests: []models.TestResult{
					{
						TestCaseID: "grpc-big-1",
						Status:     models.TestStatusFailed,
						GrpcRes:    models.GrpcResp{BodySkipped: true, BodySize: 4194304},
					},
				},
			},
		}
		tdb := &streamNormaliseTestDB{
			cases: []*models.TestCase{
				{Name: "grpc-big-1", Kind: models.GRPC_EXPORT},
			},
		}
		toolSvc := NewTools(zap.NewNop(), nil, tdb, rdb, nil, config.New())
		err := toolSvc.NormalizeTestCases(ctx, "test-run-0", "test-set-0", []string{"grpc-big-1"}, nil)
		if err == nil {
			t.Fatal("expected error refusing skipped gRPC body normalization, got nil")
		}
		for _, want := range []string{"grpc-big-1", "4194304"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err.Error(), want)
			}
		}
		if len(tdb.updated) != 0 {
			t.Fatalf("UpdateTestCase called %d times, want 0", len(tdb.updated))
		}
	})

	t.Run("grpc omitted excess messages refuses without updating", func(t *testing.T) {
		rdb := &streamNormaliseReportDB{
			rep: &models.TestReport{
				Tests: []models.TestResult{
					{
						TestCaseID: "grpc-omit-1",
						Status:     models.TestStatusFailed,
						GrpcRes:    models.GrpcResp{BodySize: 1500000, OmittedMessages: 7},
					},
				},
			},
		}
		tdb := &streamNormaliseTestDB{
			cases: []*models.TestCase{
				{Name: "grpc-omit-1", Kind: models.GRPC_EXPORT},
			},
		}
		toolSvc := NewTools(zap.NewNop(), nil, tdb, rdb, nil, config.New())
		err := toolSvc.NormalizeTestCases(ctx, "test-run-0", "test-set-0", []string{"grpc-omit-1"}, nil)
		if err == nil {
			t.Fatal("expected error refusing omitted gRPC messages normalization, got nil")
		}
		for _, want := range []string{"grpc-omit-1", "omitted_messages=7"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err.Error(), want)
			}
		}
		if len(tdb.updated) != 0 {
			t.Fatalf("UpdateTestCase called %d times, want 0", len(tdb.updated))
		}
	})

	t.Run("mixed batch refuses before updating earlier inline cases", func(t *testing.T) {
		rdb := &streamNormaliseReportDB{
			rep: &models.TestReport{
				Tests: []models.TestResult{
					{
						TestCaseID: "inline-1",
						Status:     models.TestStatusFailed,
						Res:        models.HTTPResp{StatusCode: 201, Body: `{"updated":true}`},
					},
					{
						TestCaseID: "skipped-2",
						Status:     models.TestStatusFailed,
						Res:        models.HTTPResp{StatusCode: 200, BodySkipped: true, BodySize: 3145728},
					},
				},
			},
		}
		tdb := &streamNormaliseTestDB{
			cases: []*models.TestCase{
				{Name: "inline-1", Kind: models.HTTP, HTTPResp: models.HTTPResp{StatusCode: 200, Body: `{"updated":false}`}},
				{Name: "skipped-2", Kind: models.HTTP, HTTPResp: models.HTTPResp{StatusCode: 200, Body: "recorded"}},
			},
		}
		toolSvc := NewTools(zap.NewNop(), nil, tdb, rdb, nil, config.New())
		err := toolSvc.NormalizeTestCases(ctx, "test-run-0", "test-set-0", []string{"inline-1", "skipped-2"}, nil)
		if err == nil {
			t.Fatal("expected error refusing mixed batch with skipped response, got nil")
		}
		for _, want := range []string{"skipped-2", "3145728"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err.Error(), want)
			}
		}
		if len(tdb.updated) != 0 {
			t.Fatalf("UpdateTestCase called %d times on mixed batch, want 0 (no partial writes)", len(tdb.updated))
		}
	})

	t.Run("http already recorded with body skipped still normalizes status and headers", func(t *testing.T) {
		rdb := &streamNormaliseReportDB{
			rep: &models.TestReport{
				Tests: []models.TestResult{
					{
						TestCaseID: "http-recorded-big-1",
						Status:     models.TestStatusFailed,
						Res: models.HTTPResp{
							StatusCode:  201,
							Header:      map[string]string{"X-Updated": "yes"},
							BodySkipped: true,
							BodySize:    2097152,
						},
					},
				},
			},
		}
		tdb := &streamNormaliseTestDB{
			cases: []*models.TestCase{
				{
					Name: "http-recorded-big-1",
					Kind: models.HTTP,
					HTTPResp: models.HTTPResp{
						StatusCode:  200,
						Header:      map[string]string{"X-Updated": "no"},
						BodySkipped: true,
						BodySize:    2097152,
					},
				},
			},
		}
		toolSvc := NewTools(zap.NewNop(), nil, tdb, rdb, nil, config.New())
		if err := toolSvc.NormalizeTestCases(ctx, "test-run-0", "test-set-0", []string{"http-recorded-big-1"}, nil); err != nil {
			t.Fatalf("NormalizeTestCases on recorded BodySkipped HTTP case: %v", err)
		}
		if len(tdb.updated) != 1 {
			t.Fatalf("UpdateTestCase called %d times, want 1", len(tdb.updated))
		}
		got := tdb.updated[0].HTTPResp
		if got.StatusCode != 201 || !got.BodySkipped || got.BodySize != 2097152 || got.Header["X-Updated"] != "yes" {
			t.Fatalf("updated HTTPResp = %+v, want status=201 BodySkipped=true BodySize=2097152 X-Updated=yes", got)
		}
	})

	t.Run("grpc inline body still updates cleanly", func(t *testing.T) {
		rdb := &streamNormaliseReportDB{
			rep: &models.TestReport{
				Tests: []models.TestResult{
					{
						TestCaseID: "grpc-inline-1",
						Status:     models.TestStatusFailed,
						GrpcRes: models.GrpcResp{
							Body: models.GrpcLengthPrefixedMessage{MessageLength: 5, DecodedData: `1: {"new"}`},
						},
					},
				},
			},
		}
		tdb := &streamNormaliseTestDB{
			cases: []*models.TestCase{
				{
					Name:     "grpc-inline-1",
					Kind:     models.GRPC_EXPORT,
					GrpcResp: models.GrpcResp{Body: models.GrpcLengthPrefixedMessage{MessageLength: 5, DecodedData: `1: {"old"}`}},
				},
			},
		}
		toolSvc := NewTools(zap.NewNop(), nil, tdb, rdb, nil, config.New())
		if err := toolSvc.NormalizeTestCases(ctx, "test-run-0", "test-set-0", []string{"grpc-inline-1"}, nil); err != nil {
			t.Fatalf("NormalizeTestCases inline grpc: %v", err)
		}
		if len(tdb.updated) != 1 || tdb.updated[0].GrpcResp.Body.DecodedData != `1: {"new"}` {
			t.Fatalf("updated = %+v, want grpc-inline-1 updated", tdb.updated)
		}
	})
}
