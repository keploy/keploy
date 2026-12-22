package python

import (
	"strings"
	"testing"

	"go.uber.org/zap"
)

func TestMergeCoverageConfigRecognizesConfigParserOptionSyntax(t *testing.T) {
	config := "[run]\nParallel: True\nSIGTERM = False\n"
	merged := mergeCoverageConfig(config, zap.NewNop())

	if strings.Count(strings.ToLower(merged), "parallel") != 1 {
		t.Fatalf("expected one parallel option, got:\n%s", merged)
	}
	if strings.Count(strings.ToLower(merged), "sigterm") != 1 {
		t.Fatalf("expected one sigterm option, got:\n%s", merged)
	}
	if !strings.Contains(merged, "parallel = true") || !strings.Contains(merged, "sigterm = true") {
		t.Fatalf("expected Keploy values to override existing options, got:\n%s", merged)
	}
}

func TestExtractSettingNameSupportsConfigParserSyntax(t *testing.T) {
	tests := map[string]string{
		"Parallel: True":  "parallel",
		"SIGTERM = False": "sigterm",
		"data_file":       "data_file",
	}
	for input, expected := range tests {
		if got := extractSettingName(input); got != expected {
			t.Errorf("extractSettingName(%q) = %q, want %q", input, got, expected)
		}
	}
}
