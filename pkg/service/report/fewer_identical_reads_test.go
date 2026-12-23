package report

import (
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

func TestFewerIdenticalReadsBlock_EmptyIsByteIdentical(t *testing.T) {
	reports := map[string]*models.TestReport{
		"test-set-0": {TestSet: "test-set-0", Status: "PASSED"},
	}
	if got := fewerIdenticalReadsBlock([]string{"test-set-0"}, reports); got != "" {
		t.Fatalf("expected empty block when no notices, got %q", got)
	}
}

func TestFewerIdenticalReadsBlock_RendersNamedCallAndCounts(t *testing.T) {
	reports := map[string]*models.TestReport{
		"test-set-0": {
			TestSet: "test-set-0",
			Status:  "PASSED",
			FewerIdenticalReads: []models.FewerIdenticalReadNotice{{
				TestCase:      "get-double-read-1",
				Protocol:      "HTTP",
				Call:          "GET http://127.0.0.1:19102/item/42",
				RecordedCount: 2,
				ActualCount:   1,
				UnusedMocks:   []string{"mock-3"},
			}},
		},
	}
	got := fewerIdenticalReadsBlock([]string{"test-set-0"}, reports)
	for _, want := range []string{
		"FEWER IDENTICAL READS (PASSED):",
		"test-set-0:",
		"get-double-read-1: 1/2 identical read-only call(s) to HTTP GET http://127.0.0.1:19102/item/42 (unused: mock-3)",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("fewerIdenticalReadsBlock missing %q\ngot:\n%s", want, got)
		}
	}
}
