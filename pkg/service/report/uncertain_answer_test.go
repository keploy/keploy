package report

import (
	"bufio"
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/platform/yaml/reportdb"
	"go.uber.org/zap"
)

func TestUncertainAnswerReportRoundTripAndRendering(t *testing.T) {
	tmp := t.TempDir()
	reportDir := filepath.Join(tmp, "reports")
	db := reportdb.NewWithFormat(zap.NewNop(), reportDir, yaml.FormatYAML)

	// Build sanitized notices matching real runtime flow:
	// - email, phone, OTP, PIN, person name, birth-date MUST NEVER appear in YAML or text.
	// - 50 calls on body.ref collapse into ONE grouped line ("body.ref differed in 50 calls").
	var grouped []models.UncertainAnswerNotice
	for i := 0; i < 50; i++ {
		n := integrations.SanitizeUncertainAnswerNotice(models.UncertainAnswerNotice{
			Protocol: "http",
			Kind:     "unclear_value",
			MockName: "mock-ref",
			Field:    "body.recipients.jane.doe@acme.com.ref",
			Recorded: "user1@example.com",
			Live:     "user2@example.com",
			Reason:   "origin index is incomplete",
		})
		grouped = models.AppendUncertainAnswerCapped(grouped, n, 0)
	}
	for _, pii := range []struct {
		field, rec, live string
	}{
		{"body.phone", "+1-555-019-2834", "+1-555-019-9999"},
		{"body.otp", "483920", "128374"},
		{"body.pin", "1234", "9876"},
		{"body.full_name", "Jane Doe", "John Smith"},
		{"body.dob", "1990-05-14", "1991-06-15"},
	} {
		n := integrations.SanitizeUncertainAnswerNotice(models.UncertainAnswerNotice{
			Protocol: "http",
			Kind:     "unclear_value",
			Field:    pii.field,
			Recorded: pii.rec,
			Live:     pii.live,
			Reason:   "unordered_limit_exceeded",
		})
		grouped = models.AppendUncertainAnswerCapped(grouped, n, 0)
	}

	recentPrev := time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02")
	recentNow := time.Now().UTC().Format("2006-01-02")
	dateNotice := integrations.SanitizeUncertainAnswerNotice(models.UncertainAnswerNotice{
		Protocol: "http",
		Kind:     integrations.UncertainKindDateChoice,
		MockName: "mock-date",
		Field:    "query.date",
		Recorded: recentPrev,
		Live:     recentNow,
		Reason:   "clock distance matched another recording",
	})

	orig := &models.TestReport{
		Version:              models.GetVersion(),
		Name:                 "test-set-0-report",
		Status:               string(models.TestSetStatusPassed),
		Success:              2,
		Total:                2,
		TestSet:              "test-set-0",
		TimeTaken:            "120ms",
		UncertainAnswerCount: 56,
		Tests: []models.TestResult{
			{
				Kind:                 models.HTTP,
				Name:                 "test-set-0",
				TestCaseID:           "test-1",
				Status:               models.TestStatusPassed,
				TimeTaken:            "50ms",
				UncertainAnswerCount: 55,
				UncertainAnswers:     grouped,
			},
			{
				Kind:                 models.HTTP,
				Name:                 "test-set-0",
				TestCaseID:           "test-2",
				Status:               models.TestStatusPassed,
				TimeTaken:            "70ms",
				UncertainAnswerCount: 1,
				UncertainAnswers:     []models.UncertainAnswerNotice{dateNotice},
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
	if loaded.UncertainAnswerCount != 56 {
		t.Fatalf("loaded.UncertainAnswerCount = %d, want 56", loaded.UncertainAnswerCount)
	}
	if len(loaded.Tests[0].UncertainAnswers) != 6 || loaded.Tests[0].UncertainAnswers[0].Count != 50 {
		t.Fatalf("expected grouped count=50 on YAML round-trip, got %+v", loaded.Tests[0].UncertainAnswers)
	}

	// Verify keploy report summary (56 answers weren't certain).
	var sumBuf bytes.Buffer
	rep := &Report{
		logger: zap.NewNop(),
		config: config.New(),
		out:    bufio.NewWriter(&sumBuf),
	}
	if err := rep.printSummary(map[string]*models.TestReport{"test-set-0": loaded}); err != nil {
		t.Fatalf("printSummary failed: %v", err)
	}
	if !strings.Contains(sumBuf.String(), "56 answers weren't certain") {
		t.Fatalf("summary missing uncertain count:\n%s", sumBuf.String())
	}

	// Verify singular wording ("1 answer wasn't certain").
	oneRep := &models.TestReport{
		Name:                 "test-set-1-report",
		Status:               string(models.TestSetStatusPassed),
		Success:              1,
		Total:                1,
		TestSet:              "test-set-1",
		UncertainAnswerCount: 1,
		Tests:                loaded.Tests[1:],
	}
	var oneBuf bytes.Buffer
	rep.out = bufio.NewWriter(&oneBuf)
	if err := rep.printSummary(map[string]*models.TestReport{"test-set-1": oneRep}); err != nil {
		t.Fatalf("printSummary (1) failed: %v", err)
	}
	if !strings.Contains(oneBuf.String(), "1 answer wasn't certain") {
		t.Fatalf("summary missing singular uncertain wording:\n%s", oneBuf.String())
	}

	// Verify 0-notice suite stays completely clean and default keploy report admits none.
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
	if got := rep.extractFailedTestsFromResults(cleanRep.Tests); len(got) != 0 {
		t.Fatalf("clean passed suite should admit 0 tests to default report, got %d", len(got))
	}

	// Fix 4: default `keploy report` MUST admit passed tests that carry notices
	// and head them as "Testrun passed (with notices)", NOT "Testrun failed".
	admitted := rep.extractFailedTestsFromResults(loaded.Tests)
	if len(admitted) != 2 {
		t.Fatalf("default report must admit both passed tests with notices, got %d", len(admitted))
	}
	var defBuf bytes.Buffer
	rep.out = bufio.NewWriter(&defBuf)
	if err := rep.printFailedTestReports(context.Background(), admitted); err != nil {
		t.Fatalf("printFailedTestReports failed: %v", err)
	}
	defOut := defBuf.String()
	for _, want := range []string{
		"Testrun passed (with notices) for test-set-0/test-1",
		"body.recipients.<key>.ref differed in 50 calls",
		"query.date differed in 1 call (recorded " + recentPrev + ", live " + recentNow + ")",
		"Check this field;",
	} {
		if !strings.Contains(defOut, want) {
			t.Fatalf("default report output missing %q:\n%s", want, defOut)
		}
	}
	for _, forbidden := range []string{
		"Testrun failed",
		"user1@example.com", "user2@example.com",
		"jane.doe@acme.com",
		"+1-555-019-2834", "483920", "128374", "1234", "9876",
		"Jane Doe", "John Smith", "1990-05-14", "1991-06-15",
		"origin index", "unordered_limit", "unclear", "presigned", "reordered",
	} {
		if strings.Contains(defOut, forbidden) {
			t.Fatalf("default report leaked forbidden string %q:\n%s", forbidden, defOut)
		}
	}
}

func TestUncertainAnswerHeadingNotJudgedWhenVerdictUnknown(t *testing.T) {
	unjudged := models.TestResult{
		Kind:       models.HTTP,
		Name:       "test-set-0",
		TestCaseID: "test-unjudged",
		Status:     models.TestStatusPassed,
		FailureInfo: models.FailureInfo{
			CaptureUnread: true,
		},
		UncertainAnswerCount: 1,
		UncertainAnswers: []models.UncertainAnswerNotice{
			integrations.SanitizeUncertainAnswerNotice(models.UncertainAnswerNotice{
				Protocol: "http",
				Kind:     integrations.UncertainKindChangedValue,
				Field:    "body.ref",
				Reason:   integrations.UncertainReasonChangingValue,
				Count:    1,
			}),
		},
	}
	if len(unjudged.VerdictUnknown()) == 0 {
		t.Fatalf("expected VerdictUnknown() to be non-empty when CaptureUnread=true")
	}

	var buf bytes.Buffer
	rep := &Report{
		logger: zap.NewNop(),
		config: config.New(),
		out:    bufio.NewWriter(&buf),
	}
	admitted := rep.extractFailedTestsFromResults([]models.TestResult{unjudged})
	if len(admitted) != 1 {
		t.Fatalf("expected 1 admitted test, got %d", len(admitted))
	}
	if err := rep.printFailedTestReports(context.Background(), admitted); err != nil {
		t.Fatalf("printFailedTestReports failed: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "Testrun not judged (with notices) for test-set-0/test-unjudged") {
		t.Fatalf("unjudged test with notices must be headed 'Testrun not judged (with notices)':\n%s", out)
	}
	if strings.Contains(out, "Testrun passed (with notices)") {
		t.Fatalf("unjudged test must NEVER be headed 'Testrun passed (with notices)':\n%s", out)
	}
}
