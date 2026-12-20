package replay

import (
	"context"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type fakeLearnReportDB struct {
	ReportDB
	reports map[string]*models.TestReport
}

func (f *fakeLearnReportDB) GetReport(_ context.Context, testRunID, testSetID string) (*models.TestReport, error) {
	return f.reports[testRunID+"/"+testSetID], nil
}

type fakeLearnTestDB struct {
	TestDB
	cases   map[string][]*models.TestCase
	updated []*models.TestCase
}

func (f *fakeLearnTestDB) GetTestCases(_ context.Context, testSetID string) ([]*models.TestCase, error) {
	return f.cases[testSetID], nil
}

func (f *fakeLearnTestDB) UpdateTestCase(_ context.Context, tc *models.TestCase, _ string, _ bool) error {
	f.updated = append(f.updated, tc)
	return nil
}

func TestLearnResponseNoise_IDKeysHeadersAndGuards(t *testing.T) {
	u1 := "11111111-1111-4111-8111-111111111111"
	u2 := "22222222-2222-4222-8222-222222222222"
	u3 := "33333333-3333-4333-8333-333333333333"

	tcOptions := &models.TestCase{Name: "get-options-1", Kind: models.HTTP}
	tcHolds := &models.TestCase{Name: "get-holds-1", Kind: models.HTTP}
	tcSlots := &models.TestCase{Name: "get-slots-1", Kind: models.HTTP}
	tcSeen := &models.TestCase{Name: "get-seen-1", Kind: models.HTTP}
	tcRooms := &models.TestCase{Name: "get-rooms-1", Kind: models.HTTP}
	tcStatusErr := &models.TestCase{Name: "get-err-1", Kind: models.HTTP}
	tcHeader := &models.TestCase{Name: "get-hdr-1", Kind: models.HTTP}

	rep := &models.TestReport{
		Tests: []models.TestResult{
			{
				TestCaseID: "get-options-1",
				Kind:       models.HTTP,
				Status:     models.TestStatusFailed,
				Result: models.Result{
					StatusCode: models.IntResult{Normal: true, Expected: 200, Actual: 200},
					BodyResult: []models.BodyResult{{
						Normal:   false,
						Type:     models.JSON,
						Expected: `{"options":{"` + u1 + `":{"departAt":"2026-12-20T10:00:00Z","label":"fixed"},"` + u2 + `":{"departAt":"2026-12-20T10:00:00Z","label":"fixed"}}}`,
						Actual:   `{"options":{"` + u1 + `":{"departAt":"2026-12-20T10:00:05Z","label":"fixed"},"` + u2 + `":{"departAt":"2026-12-20T10:00:05Z","label":"fixed"}}}`,
					}},
				},
			},
			{
				TestCaseID: "get-holds-1",
				Kind:       models.HTTP,
				Status:     models.TestStatusFailed,
				Result: models.Result{
					StatusCode: models.IntResult{Normal: true, Expected: 200, Actual: 200},
					BodyResult: []models.BodyResult{{
						Normal:   false,
						Type:     models.JSON,
						Expected: `{"options":{"` + u1 + `":{"hold":"2026-12-20T10:00:00Z"},"` + u2 + `":{"holdReason":"fixed"}}}`,
						Actual:   `{"options":{"` + u1 + `":{"hold":"2026-12-20T10:00:05Z"},"` + u2 + `":{"holdReason":"fixed"}}}`,
					}},
				},
			},
			{
				TestCaseID: "get-slots-1",
				Kind:       models.HTTP,
				Status:     models.TestStatusFailed,
				Result: models.Result{
					StatusCode: models.IntResult{Normal: true, Expected: 200, Actual: 200},
					BodyResult: []models.BodyResult{{
						Normal:   false,
						Type:     models.JSON,
						Expected: `{"options":{"` + u1 + `":{"hold":"2026-12-20T10:00:00Z"},"` + u2 + `":{"hold":"2026-12-20T10:00:00Z"},"` + u3 + `":{"price":10}}}`,
						Actual:   `{"options":{"` + u1 + `":{"hold":"2026-12-20T10:00:05Z"},"` + u2 + `":{"hold":"2026-12-20T10:00:05Z"},"` + u3 + `":{"price":10}}}`,
					}},
				},
			},
			{
				TestCaseID: "get-seen-1",
				Kind:       models.HTTP,
				Status:     models.TestStatusFailed,
				Result: models.Result{
					StatusCode: models.IntResult{Normal: true, Expected: 200, Actual: 200},
					BodyResult: []models.BodyResult{{
						Normal:   false,
						Type:     models.JSON,
						Expected: `{"lastSeen":{"` + u1 + `":"2026-12-20T10:00:00Z","` + u2 + `":"2026-12-20T10:00:00Z"}}`,
						Actual:   `{"lastSeen":{"` + u1 + `":"2026-12-20T10:00:05Z","` + u2 + `":"2026-12-20T10:00:05Z"}}`,
					}},
				},
			},
			{
				// Passed test must learn nothing.
				TestCaseID: "get-rooms-1",
				Kind:       models.HTTP,
				Status:     models.TestStatusPassed,
				Result: models.Result{
					StatusCode: models.IntResult{Normal: true, Expected: 200, Actual: 200},
				},
			},
			{
				// Status code changed (200 -> 500): MUST NOT learn noise from error body.
				TestCaseID: "get-err-1",
				Kind:       models.HTTP,
				Status:     models.TestStatusFailed,
				Result: models.Result{
					StatusCode: models.IntResult{Normal: false, Expected: 200, Actual: 500},
					BodyResult: []models.BodyResult{{
						Normal:   false,
						Type:     models.JSON,
						Expected: `{"ok":true}`,
						Actual:   `{"ok":false}`,
					}},
				},
			},
			{
				// Dynamic response header learned; Content-Length skipped; missing header skipped.
				TestCaseID: "get-hdr-1",
				Kind:       models.HTTP,
				Status:     models.TestStatusFailed,
				Result: models.Result{
					StatusCode: models.IntResult{Normal: true, Expected: 200, Actual: 200},
					HeadersResult: []models.HeaderResult{
						{Normal: false, Expected: models.Header{Key: "X-Request-Id", Value: []string{"a"}}, Actual: models.Header{Key: "X-Request-Id", Value: []string{"b"}}},
						{Normal: false, Expected: models.Header{Key: "Content-Length", Value: []string{"10"}}, Actual: models.Header{Key: "Content-Length", Value: []string{"12"}}},
						{Normal: false, Expected: models.Header{Key: "X-Missing", Value: []string{"a"}}, Actual: models.Header{Key: "X-Missing", Value: nil}},
					},
				},
			},
		},
	}

	rdb := &fakeLearnReportDB{reports: map[string]*models.TestReport{"test-run-0/test-set-0": rep}}
	tdb := &fakeLearnTestDB{cases: map[string][]*models.TestCase{
		"test-set-0": {tcOptions, tcHolds, tcSlots, tcSeen, tcRooms, tcStatusErr, tcHeader},
	}}
	r := &Replayer{logger: zap.NewNop(), reportDB: rdb, testDB: tdb}

	if err := r.LearnResponseNoise(context.Background(), "test-run-0", []string{"test-set-0"}); err != nil {
		t.Fatalf("LearnResponseNoise: %v", err)
	}

	if _, ok := tcOptions.Noise["body.options.{id}.departAt"]; !ok || len(tcOptions.Noise) != 1 {
		t.Fatalf("/options noise = %v, want only body.options.{id}.departAt", tcOptions.Noise)
	}
	wantHoldKey := "body.options." + u1 + ".hold"
	if _, ok := tcHolds.Noise[wantHoldKey]; !ok || len(tcHolds.Noise) != 1 {
		t.Fatalf("/holds noise = %v, want only %s (no {id})", tcHolds.Noise, wantHoldKey)
	}
	if _, ok := tcSlots.Noise["body.options.{id}.hold"]; !ok || len(tcSlots.Noise) != 1 {
		t.Fatalf("/slots noise = %v, want only body.options.{id}.hold", tcSlots.Noise)
	}
	if _, ok := tcSeen.Noise["body.lastSeen.{id}"]; !ok || len(tcSeen.Noise) != 1 {
		t.Fatalf("/seen noise = %v, want only body.lastSeen.{id}", tcSeen.Noise)
	}
	if len(tcRooms.Noise) != 0 {
		t.Fatalf("/rooms passed test learned unexpected noise: %v", tcRooms.Noise)
	}
	if len(tcStatusErr.Noise) != 0 {
		t.Fatalf("status-code-mismatch test learned unexpected noise: %v", tcStatusErr.Noise)
	}
	if _, ok := tcHeader.Noise["header.X-Request-Id"]; !ok || len(tcHeader.Noise) != 1 {
		t.Fatalf("header test noise = %v, want only header.X-Request-Id (no Content-Length or missing header)", tcHeader.Noise)
	}

	// Second call is idempotent: no additional updates written.
	prevUpdates := len(tdb.updated)
	if err := r.LearnResponseNoise(context.Background(), "test-run-0", []string{"test-set-0"}); err != nil {
		t.Fatalf("second LearnResponseNoise: %v", err)
	}
	if len(tdb.updated) != prevUpdates {
		t.Fatalf("second call wrote %d redundant updates", len(tdb.updated)-prevUpdates)
	}
}
