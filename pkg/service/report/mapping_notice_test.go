package report

import (
	"bufio"
	"bytes"
	"context"
	"strings"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

func TestMappingNotice_RenderedInReportSummaryAndYAMLWithoutNewVerdict(t *testing.T) {
	const wantLine = "test-4 is not in mappings.yaml: answered from the whole test set"

	tr := models.TestResult{
		Kind:          models.HTTP,
		Name:          "test-set-0",
		TestCaseID:    "test-4",
		Status:        models.TestStatusPassed,
		TimeTaken:     "12ms",
		MappingNotice: wantLine,
	}

	// 1. YAML serialization carries the exact notice and keeps Status=PASSED (no new verdict).
	raw, err := yaml.Marshal(tr)
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}
	if !strings.Contains(string(raw), "mapping_notice:") || !strings.Contains(string(raw), wantLine) {
		t.Fatalf("YAML missing mapping_notice line:\n%s", string(raw))
	}
	var decoded models.TestResult
	if err := yaml.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	if decoded.MappingNotice != wantLine || decoded.Status != models.TestStatusPassed {
		t.Fatalf("decoded YAML = (%q, %s), want (%q, PASSED)", decoded.MappingNotice, decoded.Status, wantLine)
	}

	// 2. Text report (passed path) prints the exact notice line.
	var buf bytes.Buffer
	r := &Report{
		config: &config.Config{},
		logger: zap.NewNop(),
		out:    bufio.NewWriter(&buf),
	}
	if err := r.printTests(context.Background(), []models.TestResult{tr}); err != nil {
		t.Fatalf("printTests: %v", err)
	}
	if !strings.Contains(buf.String(), wantLine) {
		t.Fatalf("text report missing notice %q:\n%s", wantLine, buf.String())
	}

	// 3. Default `keploy report` (all-passed run) admits notice-only results
	// without printing a failure diff block.
	buf.Reset()
	admitted := r.extractFailedTestsFromResults([]models.TestResult{
		{TestCaseID: "t1", Status: models.TestStatusPassed},
		tr,
	})
	if len(admitted) != 1 || admitted[0].TestCaseID != "test-4" {
		t.Fatalf("extractFailedTestsFromResults = %+v, want only test-4", admitted)
	}
	if err := r.printFailedTestReports(context.Background(), admitted); err != nil {
		t.Fatalf("printFailedTestReports: %v", err)
	}
	if !strings.Contains(buf.String(), wantLine) {
		t.Fatalf("default report output missing notice %q:\n%s", wantLine, buf.String())
	}
	if strings.Contains(buf.String(), "CHANGES IN") {
		t.Fatalf("default report unexpectedly rendered diff block for passed test:\n%s", buf.String())
	}

	// 4. Summary block prints the exact notice line and preserves empty output when absent.
	rep := &models.TestReport{
		Name:  "test-set-0",
		Tests: []models.TestResult{summaryTestResult(&tr)},
	}
	got := mappingNoticesBlock([]string{"test-set-0"}, map[string]*models.TestReport{"test-set-0": rep})
	if !strings.Contains(got, wantLine) {
		t.Fatalf("summary block missing notice %q:\n%s", wantLine, got)
	}
	empty := mappingNoticesBlock([]string{"test-set-0"}, map[string]*models.TestReport{
		"test-set-0": {Name: "test-set-0", Tests: []models.TestResult{{TestCaseID: "t1", Status: models.TestStatusPassed}}},
	})
	if empty != "" {
		t.Fatalf("expected empty summary block when no MappingNotice is set, got %q", empty)
	}
}
