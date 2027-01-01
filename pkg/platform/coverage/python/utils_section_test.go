package python

import (
	"strings"
	"testing"

	"go.uber.org/zap"
)

func TestMergeCoverageConfigRecognizesSectionHeadersWithComments(t *testing.T) {
	input := "[run] # existing run settings\nparallel = false\n[report] ; report settings\nshow_missing = true\n"
	got := mergeCoverageConfig(input, zap.NewNop())
	if strings.Count(got, "[run]") != 1 {
		t.Fatalf("expected one run section, got:\n%s", got)
	}
	if !strings.Contains(got, "parallel = true\n") || strings.Index(got, "parallel = true") > strings.Index(got, "[report]") {
		t.Fatalf("expected run setting replaced before report section, got:\n%s", got)
	}
	if !strings.Contains(got, "[report] ; report settings\nshow_missing = true") {
		t.Fatalf("expected report section unchanged, got:\n%s", got)
	}
}

func TestMergeCoverageConfigPreservesBracketedOmitPattern(t *testing.T) {
	const settings = "omit =\n    [!_]*_pb2.py\n    tests/*\nbranch = true\n"
	got := mergeCoverageConfig("[run]\n"+settings, zap.NewNop())
	if !strings.Contains(got, settings) {
		t.Fatalf("omit list was split during merge:\n%s", got)
	}
}
