package report

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func gitHubFixtureReports() map[string]*models.TestReport {
	return map[string]*models.TestReport{
		"test-set-0": {
			TestSet: "test-set-0", Total: 2, Success: 1, Failure: 1, TimeTaken: "1.5s",
			Tests: []models.TestResult{
				{
					Kind: models.HTTP, TestCaseID: "test-1", Status: models.TestStatusFailed,
					TestCasePath: "keploy/test-set-0",
					Result: models.Result{
						StatusCode: models.IntResult{Normal: true},
						BodyResult: []models.BodyResult{{Normal: false, Type: models.JSON}},
					},
				},
				{Kind: models.HTTP, TestCaseID: "test-2", Status: models.TestStatusPassed},
			},
		},
		"weird|suite": {
			TestSet: "weird|suite", Total: 1, Success: 1, TimeTaken: "0.5s",
			Tests: []models.TestResult{{Kind: models.HTTP, TestCaseID: "test-9", Status: models.TestStatusPassed}},
		},
	}
}

func TestBuildGitHubSummary(t *testing.T) {
	summary := buildGitHubSummary("test-run-1", gitHubFixtureReports())

	for _, want := range []string{
		"## Keploy test report — test-run-1 (FAILED)",
		"| test-set-0 | 2 | 1 | 1 | 0 | 0 | 1.5s |",
		"weird\\|suite", // pipe in a suite name cannot break the table
		"**Total:** 3 tests · 2 passed (66.7%) · 1 failed · 0 obsolete · 0 ignored · took 2s",
		"- test-set-0/test-1 — FAILED:",
		"body mismatch (JSON)",
	} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary missing %q:\n%s", want, summary)
		}
	}
}

func TestBuildGitHubSummaryEmpty(t *testing.T) {
	summary := buildGitHubSummary("test-run-0", map[string]*models.TestReport{})
	if !strings.Contains(summary, "## Keploy test report — test-run-0 (PASSED)") ||
		!strings.Contains(summary, "_No test results in this run._") {
		t.Fatalf("empty summary wrong:\n%s", summary)
	}
}

func TestBuildGitHubAnnotations(t *testing.T) {
	reports := map[string]*models.TestReport{
		"test-set-0": {
			TestSet: "test-set-0", Total: 3,
			Tests: []models.TestResult{
				{
					Kind: models.HTTP, TestCaseID: "test-1", Status: models.TestStatusFailed,
					TestCasePath: "keploy/test-set-0",
					Result: models.Result{
						StatusCode: models.IntResult{Normal: true},
						BodyResult: []models.BodyResult{{Normal: false, Type: models.JSON}},
					},
				},
				{
					Kind: models.HTTP, TestCaseID: "test,2", Status: models.TestStatusFailed,
					FailureInfo: models.FailureInfo{AnswerStalled: "no answer within timeout"},
				},
				{Kind: models.HTTP, TestCaseID: "test-3", Status: models.TestStatusObsolete},
				{Kind: models.HTTP, TestCaseID: "test-4", Status: models.TestStatusPassed},
			},
		},
	}

	lines := buildGitHubAnnotations(reports)
	if len(lines) != 3 {
		t.Fatalf("expected 3 annotations (failed, not-judged, obsolete), got %d: %v", len(lines), lines)
	}
	if !strings.HasPrefix(lines[0], "::error file=keploy/test-set-0/tests/test-1.yaml,title=test-set-0/test-1 FAILED::") ||
		!strings.Contains(lines[0], "body mismatch (JSON)") {
		t.Errorf("failed annotation wrong: %s", lines[0])
	}
	if !strings.HasPrefix(lines[1], "::error title=test-set-0/test%2C2 NOT JUDGED::") {
		t.Errorf("not-judged annotation wrong (comma must be property-escaped): %s", lines[1])
	}
	if !strings.HasPrefix(lines[2], "::warning title=test-set-0/test-3 OBSOLETE::") {
		t.Errorf("obsolete annotation wrong: %s", lines[2])
	}
}

func TestBuildGitHubAnnotationsCap(t *testing.T) {
	var tests []models.TestResult
	for i := 0; i < maxGitHubAnnotations+2; i++ {
		tests = append(tests, models.TestResult{
			Kind: models.HTTP, TestCaseID: fmt.Sprintf("test-%d", i), Status: models.TestStatusFailed,
		})
	}
	reports := map[string]*models.TestReport{"test-set-0": {TestSet: "test-set-0", Total: len(tests), Tests: tests}}
	if got := len(buildGitHubAnnotations(reports)); got != maxGitHubAnnotations {
		t.Fatalf("annotations = %d, want cap %d", got, maxGitHubAnnotations)
	}
}

// --format github writes the summary to the configured step-summary file
// (append) and annotations to stdout, and does so even when the global
// --json flag is also set: the explicit format wins, like NDJSON.
func TestGenerateReport_FormatGitHub(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  *config.Config
	}{
		{name: "format github alone", cfg: &config.Config{Report: config.Report{Format: "github"}}},
		{name: "format github beats the global --json blob", cfg: &config.Config{
			JSONOutput: true, Report: config.Report{Format: "github"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			summaryPath := filepath.Join(t.TempDir(), "summary.md")
			if err := os.WriteFile(summaryPath, []byte("PREVIOUS\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			tc.cfg.Report.GitHubSummaryPath = summaryPath

			rdb := &fakeReportDB{runIDs: []string{"test-run-1"}, reports: gitHubFixtureReports()}
			tdb := &fakeTestDB{testSets: []string{"test-set-0", "weird|suite"}}
			r := New(zap.NewNop(), tc.cfg, rdb, tdb)
			var buf bytes.Buffer
			r.out = bufio.NewWriter(&buf)
			if err := r.GenerateReport(context.Background()); err != nil {
				t.Fatalf("GenerateReport: %v", err)
			}
			if err := r.out.Flush(); err != nil {
				t.Fatal(err)
			}

			if !strings.Contains(buf.String(), "::error ") {
				t.Errorf("annotations expected on stdout:\n%s", buf.String())
			}
			if strings.Contains(buf.String(), "## Keploy test report") {
				t.Errorf("summary must go to the step-summary file, not stdout:\n%s", buf.String())
			}
			onDisk, err := os.ReadFile(summaryPath)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(string(onDisk), "PREVIOUS\n## Keploy test report") {
				t.Errorf("summary must append to the step-summary file:\n%s", onDisk)
			}
		})
	}
}
