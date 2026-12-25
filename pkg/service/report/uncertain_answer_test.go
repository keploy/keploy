package report

import (
	"bufio"
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/platform/yaml/reportdb"
	"go.uber.org/zap"
)

func TestUncertainAnswerReportRoundTripAndRendering(t *testing.T) {
	tmp := t.TempDir()
	reportDir := filepath.Join(tmp, "reports")
	db := reportdb.NewWithFormat(zap.NewNop(), reportDir, yaml.FormatYAML)

	orig := &models.TestReport{
		Version:              models.GetVersion(),
		Name:                 "test-set-0-report",
		Status:               string(models.TestSetStatusPassed),
		Success:              2,
		Total:                2,
		TestSet:              "test-set-0",
		TimeTaken:            "120ms",
		UncertainAnswerCount: 2,
		Tests: []models.TestResult{
			{
				Kind:       models.HTTP,
				Name:       "test-set-0",
				TestCaseID: "test-1",
				Status:     models.TestStatusPassed,
				TimeTaken:  "50ms",
				UncertainAnswers: []models.UncertainAnswerNotice{
					{
						Protocol: "http",
						Kind:     "unclear_value",
						MockName: "mock-keepword",
						Field:    "body.keepword",
						Recorded: "mailorderold",
						Live:     "mailordernew",
						Reason:   "unclear dynamic request value",
					},
				},
			},
			{
				Kind:       models.HTTP,
				Name:       "test-set-0",
				TestCaseID: "test-2",
				Status:     models.TestStatusPassed,
				TimeTaken:  "70ms",
				UncertainAnswers: []models.UncertainAnswerNotice{
					{
						Protocol: "http",
						Kind:     "date_choice",
						MockName: "mock-date",
						Field:    "query.date",
						Recorded: "2026-12-24",
						Live:     "2026-12-25",
						Reason:   "clock distance matched another recording instead of an equal date or time from an earlier day",
					},
				},
			},
		},
	}

	if err := db.InsertReport(context.Background(), "test-run-0", "test-set-0", orig); err != nil {
		t.Fatalf("InsertReport failed: %v", err)
	}
	loaded, err := db.GetReport(context.Background(), "test-run-0", "test-set-0")
	if err != nil {
		t.Fatalf("GetReport failed: %v", err)
	}
	if loaded.UncertainAnswerCount != 2 {
		t.Fatalf("loaded.UncertainAnswerCount = %d, want 2", loaded.UncertainAnswerCount)
	}
	if len(loaded.Tests) != 2 || len(loaded.Tests[0].UncertainAnswers) != 1 || len(loaded.Tests[1].UncertainAnswers) != 1 {
		t.Fatalf("loaded per-test UncertainAnswers lost on YAML round-trip: %+v", loaded.Tests)
	}
	got0 := loaded.Tests[0].UncertainAnswers[0]
	if got0.Field != "body.keepword" || got0.Recorded != "mailorderold" || got0.Live != "mailordernew" || got0.Reason != "unclear dynamic request value" {
		t.Fatalf("loaded notice mismatch: %+v", got0)
	}

	// Verify keploy report summary (2 answers weren't certain).
	var sumBuf bytes.Buffer
	rep := &Report{
		logger: zap.NewNop(),
		config: config.New(),
		out:    bufio.NewWriter(&sumBuf),
	}
	if err := rep.printSummary(map[string]*models.TestReport{"test-set-0": loaded}); err != nil {
		t.Fatalf("printSummary failed: %v", err)
	}
	sumOut := sumBuf.String()
	if !strings.Contains(sumOut, "2 answers weren't certain") {
		t.Fatalf("summary missing uncertain count:\n%s", sumOut)
	}

	// Verify singular wording ("1 answer wasn't certain").
	oneRep := &models.TestReport{
		Name:                 "test-set-1-report",
		Status:               string(models.TestSetStatusPassed),
		Success:              1,
		Total:                1,
		TestSet:              "test-set-1",
		UncertainAnswerCount: 1,
		Tests:                loaded.Tests[:1],
	}
	var oneBuf bytes.Buffer
	rep.out = bufio.NewWriter(&oneBuf)
	if err := rep.printSummary(map[string]*models.TestReport{"test-set-1": oneRep}); err != nil {
		t.Fatalf("printSummary (1) failed: %v", err)
	}
	if !strings.Contains(oneBuf.String(), "1 answer wasn't certain") {
		t.Fatalf("summary missing singular uncertain wording:\n%s", oneBuf.String())
	}

	// Verify 0-notice suite stays completely clean.
	cleanRep := &models.TestReport{
		Name:    "test-set-clean-report",
		Status:  string(models.TestSetStatusPassed),
		Success: 1,
		Total:   1,
		TestSet: "test-set-clean",
		Tests: []models.TestResult{
			{Kind: models.HTTP, Name: "test-set-clean", TestCaseID: "test-1", Status: models.TestStatusPassed},
		},
	}
	var cleanBuf bytes.Buffer
	rep.out = bufio.NewWriter(&cleanBuf)
	if err := rep.printSummary(map[string]*models.TestReport{"test-set-clean": cleanRep}); err != nil {
		t.Fatalf("printSummary (0) failed: %v", err)
	}
	if strings.Contains(cleanBuf.String(), "certain") {
		t.Fatalf("clean summary should not mention uncertain answers:\n%s", cleanBuf.String())
	}

	// Verify per-test output (even for PASSED tests) includes field, recorded, live, reason,
	// and honors TestResult.UncertainAnswerCount when capped above 64.
	capped := models.TestResult{
		Kind:                 models.HTTP,
		Name:                 "test-set-0",
		TestCaseID:           "test-capped",
		Status:               models.TestStatusPassed,
		UncertainAnswerCount: 200,
		UncertainAnswers:     loaded.Tests[0].UncertainAnswers,
	}
	if line := uncertainAnswerLines(capped); !strings.Contains(line, "200 answers weren't certain") {
		t.Fatalf("per-test capped count mismatch: %s", line)
	}
	var testsBuf bytes.Buffer
	rep.out = bufio.NewWriter(&testsBuf)
	if err := rep.printTests(context.Background(), loaded.Tests); err != nil {
		t.Fatalf("printTests failed: %v", err)
	}
	testsOut := testsBuf.String()
	for _, want := range []string{
		"1 answer wasn't certain",
		"field=body.keepword",
		"recorded=mailorderold",
		"live=mailordernew",
		"reason=unclear dynamic request value",
		"field=query.date",
		"recorded=2026-12-24",
		"live=2026-12-25",
	} {
		if !strings.Contains(testsOut, want) {
			t.Fatalf("per-test output missing %q:\n%s", want, testsOut)
		}
	}
}
