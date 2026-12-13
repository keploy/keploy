package reportdb

import (
	"context"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// A report whose replayed body starts with a line break (Django's 500 page),
// a space or a tab reads back. yaml.v3's emitter wrote such a value, inside the
// report's tests list, under an indentation indicator that named the wrong
// column (and dropped a leading line break), so GetReport failed ("did not find
// expected key"): a cloud replay then could not judge its run, and uploaded no
// report. Fixed in keploy/yaml, which go.mod's replace points gopkg.in/yaml.v3
// at.
func TestGetReportReadsBackBodiesStartingWithABreakSpaceOrTab(t *testing.T) {
	bodies := map[string]string{
		"django 500": "\n<!doctype html>\n<html lang=\"en\">\n<head>\n  <title>Server Error (500)</title>\n</head>\n<body>\n  <h1>Server Error (500)</h1><p></p>\n</body>\n</html>\n",
		"space":      "  indented\nnext\n",
		"tab":        "\t{\n\t\t\"a\": 1\n\t}\n",
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			rep := &models.TestReport{Version: "api.keploy.io/v1beta1", Status: "FAILED", Total: 1, Failure: 1, TestSet: "test-set-0",
				Tests: []models.TestResult{{
					Kind: models.HTTP, Name: "test-set-0", Status: models.TestStatusFailed, TestCaseID: "get-orders-1",
					Res: models.HTTPResp{StatusCode: 500, Body: body, Header: map[string]string{"Content-Type": "text/html"}},
					Result: models.Result{BodyResult: []models.BodyResult{{Normal: false, Type: models.Plain,
						Expected: `{"orders":[]}`, Actual: body}}},
				}}}
			dir := t.TempDir()
			db := New(zap.NewNop(), dir)
			if err := db.InsertReport(context.Background(), "test-run-0", "test-set-0", rep); err != nil {
				t.Fatalf("InsertReport: %v", err)
			}
			got, err := db.GetReport(context.Background(), "test-run-0", "test-set-0")
			if err != nil {
				t.Fatalf("keploy cannot read back the report it wrote: %v", err)
			}
			if len(got.Tests) != 1 || got.Tests[0].Res.Body != body || got.Tests[0].Result.BodyResult[0].Actual != body {
				t.Fatalf("the body did not round-trip:\n got %q\nwant %q", got.Tests[0].Result.BodyResult[0].Actual, body)
			}
		})
	}
}

// TestGetReportReadsBackMergeKeyParamsAndBodies verifies that a report whose
// request carries a query parameter or header named "<<" (or body "<<") writes
// valid YAML without plain/!!merge << and reads back cleanly via GetReport.
func TestGetReportReadsBackMergeKeyParamsAndBodies(t *testing.T) {
	rep := &models.TestReport{
		Version: "api.keploy.io/v1beta1",
		Status:  "PASSED",
		Total:   1,
		Success: 1,
		TestSet: "test-set-0",
		Tests: []models.TestResult{{
			Kind:       models.HTTP,
			Name:       "test-set-0",
			Status:     models.TestStatusPassed,
			TestCaseID: "merge-key-1",
			Req: models.HTTPReq{
				Method:    "POST",
				URL:       "http://localhost:8080/x?%3C%3C=v",
				URLParams: map[string]string{"<<": "v", "q": "<<"},
				Header:    map[string]string{"<<": "hdr", "X-V": "<<"},
				Body:      "<<",
			},
			Res: models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"X-V": "<<"},
				Body:       "<<",
			},
		}},
	}
	dir := t.TempDir()
	db := New(zap.NewNop(), dir)
	if err := db.InsertReport(context.Background(), "test-run-0", "test-set-0", rep); err != nil {
		t.Fatalf("InsertReport: %v", err)
	}
	got, err := db.GetReport(context.Background(), "test-run-0", "test-set-0")
	if err != nil {
		t.Fatalf("GetReport failed on report with << key/value: %v", err)
	}
	if len(got.Tests) != 1 {
		t.Fatalf("got %d tests, want 1", len(got.Tests))
	}
	if got.Tests[0].Req.URLParams["<<"] != "v" || got.Tests[0].Req.URLParams["q"] != "<<" {
		t.Fatalf("URLParams did not round-trip: %#v", got.Tests[0].Req.URLParams)
	}
	if got.Tests[0].Req.Header["<<"] != "hdr" || got.Tests[0].Req.Body != "<<" || got.Tests[0].Res.Body != "<<" {
		t.Fatalf("headers/bodies did not round-trip: req=%+v res=%+v", got.Tests[0].Req, got.Tests[0].Res)
	}
}
