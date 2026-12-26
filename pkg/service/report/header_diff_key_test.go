package report

import (
	"bytes"
	"strings"
	"testing"

	matcherUtils "go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
)

func TestMissingHeaderAndTrailerNamesAreShown(t *testing.T) {
	tr := models.TestResult{
		Kind:   models.GRPC_EXPORT,
		Status: models.TestStatusFailed,
		Result: models.Result{
			StatusCode: models.IntResult{Normal: true},
			HeadersResult: []models.HeaderResult{
				{
					Normal:   false,
					Expected: models.Header{Key: "X-Request-Id", Value: []string{"req-123"}},
				},
				{
					Normal: false,
					Actual: models.Header{Key: "X-Extra", Value: []string{"extra-val"}},
				},
			},
			TrailerResult: []models.HeaderResult{
				{
					Normal:   false,
					Expected: models.Header{Key: "x-checksum", Value: []string{"abc"}},
				},
				{
					Normal: false,
					Actual: models.Header{Key: "x-unexpected", Value: []string{"xyz"}},
				},
			},
		},
	}

	table := GenerateStatusAndHeadersTableDiff(tr)
	for _, want := range []string{
		"Path: header.X-Request-Id",
		"Path: header.X-Extra",
		"Path: trailer.x-checksum",
		"Path: trailer.x-unexpected",
	} {
		if !strings.Contains(table, want) {
			t.Errorf("table diff missing %q:\n%s", want, table)
		}
	}

	var buf bytes.Buffer
	printer := matcherUtils.NewDiffsPrinterOut(&buf, "t")
	if err := (&Report{}).addHeaderDiffs(tr, &printer); err != nil {
		t.Fatalf("addHeaderDiffs: %v", err)
	}
	if err := printer.Render(); err != nil {
		t.Fatalf("printer.Render: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"X-Request-Id", "X-Extra", "trailer x-checksum", "trailer x-unexpected"} {
		if !strings.Contains(out, want) {
			t.Errorf("full report header diff missing %q:\n%s", want, out)
		}
	}
}
