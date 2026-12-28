package report

import (
	"bufio"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/k0kubun/pp/v3"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func protobufResult(id string, status models.TestStatus, normal bool, d *models.FieldDiff) models.TestResult {
	return models.TestResult{TestCaseID: id, Name: id, Status: status, Result: models.Result{
		StatusCode: models.IntResult{Normal: true, Expected: 200, Actual: 200},
		BodyResult: []models.BodyResult{{Normal: normal, Type: models.Protobuf, Expected: "\x10\xc8\x01", Actual: "\x10\xc9\x01", FieldDiff: d}}}}
}

func reportOf(t *testing.T, full bool, tests ...models.TestResult) string {
	t.Helper()
	var sb strings.Builder
	r := &Report{logger: zap.NewNop(), printer: pp.New(), config: &config.Config{DisableANSI: true}, out: bufio.NewWriter(&sb)}
	r.config.Report.ShowFullBody = full
	if err := r.printFailedTestReports(context.Background(), r.extractFailedTestsFromResults(tests)); err != nil {
		t.Fatal(err)
	}
	return sb.String()
}

// A passing test whose protobuf response changed is named with its fields; one
// that did not change is not.
func TestReportNamesAPassingTestWhoseProtobufChanged(t *testing.T) {
	for _, full := range []bool{false, true} {
		out := reportOf(t, full,
			protobufResult("changed", models.TestStatusPassed, true, &models.FieldDiff{Changed: []string{"2.2", "3"}, Added: []string{"6"}}),
			protobufResult("damaged", models.TestStatusPassed, true, &models.FieldDiff{RecordingDamaged: true}),
			protobufResult("same", models.TestStatusPassed, true, nil))
		for _, want := range []string{"2 test(s) passed", "changed: field 2.2, 3 changed; field 6 added", "damaged: the recorded body lost bytes"} {
			if !strings.Contains(out, want) {
				t.Errorf("full %v: no %q in:\n%s", full, want, out)
			}
		}
		if strings.Contains(out, "same") || strings.Contains(out, "Testrun failed") {
			t.Errorf("full %v: a passing test read as another:\n%s", full, out)
		}
	}
}

func TestReportBoundsThePassingTestsItNames(t *testing.T) {
	var tests []models.TestResult
	for i := range maxFieldDiffTests + 3 {
		tests = append(tests, protobufResult(fmt.Sprintf("t-%02d", i), models.TestStatusPassed, true, &models.FieldDiff{Changed: []string{"1"}}))
	}
	if out := reportOf(t, false, tests...); !strings.Contains(out, "23 test(s)") || !strings.Contains(out, "... and 3 more") || strings.Contains(out, "t-20") {
		t.Errorf("got:\n%s", out)
	}
}

// A failed one shows the fields and values, not its raw bytes, and is not
// listed as passing.
func TestReportShowsAFailedProtobufAsFields(t *testing.T) {
	for _, full := range []bool{false, true} {
		out := reportOf(t, full, protobufResult("bad", models.TestStatusFailed, false, &models.FieldDiff{Changed: []string{"2"}}))
		if !strings.Contains(out, "2: 200") || !strings.Contains(out, "2: 201") || strings.Contains(out, "\xc8") || strings.Contains(out, "passed with") {
			t.Errorf("full %v:\n%s", full, out)
		}
	}
}

// The text the replay wrote is what a report shows, as its other pages do: its
// fields in one order, a line each. A body it has none for is still decoded.
func TestReportShowsTheReplaysProtobufText(t *testing.T) {
	r := protobufResult("bad", models.TestStatusFailed, false, &models.FieldDiff{Changed: []string{"2"}})
	r.Result.ProtobufText = &models.ProtobufText{Expected: "1: {\n  2: 200\n}"}
	for _, full := range []bool{false, true} {
		out := reportOf(t, full, r)
		if !strings.Contains(out, "  2: 200") || !strings.Contains(out, "1: {") || !strings.Contains(out, "2: 201") {
			t.Errorf("full %v:\n%s", full, out)
		}
	}
	if r.Result.BodyResult[0].Expected != "\x10\xc8\x01" {
		t.Error("the report changed the result it shows")
	}
}

func TestReportOfOneTestSaysItsProtobufDifference(t *testing.T) {
	var sb strings.Builder
	r := &Report{logger: zap.NewNop(), printer: pp.New(), config: &config.Config{DisableANSI: true}, out: bufio.NewWriter(&sb)}
	if err := r.printTests(context.Background(), []models.TestResult{protobufResult("one", models.TestStatusPassed, true, &models.FieldDiff{Reordered: true})}); err != nil {
		t.Fatal(err)
	}
	if out := sb.String(); !strings.Contains(out, "protobuf response: a repeated field's elements in another order") {
		t.Errorf("got:\n%s", out)
	}
}

// Only a test that passed is listed as one, and noise is no advice for a
// damaged recording.
func TestReportListsOnlyPassedTestsAsPassed(t *testing.T) {
	d := &models.FieldDiff{Changed: []string{"2"}}
	if out := reportOf(t, false, protobufResult("old", models.TestStatusObsolete, true, d), protobufResult("skip", models.TestStatusIgnored, true, d)); out != "" {
		t.Errorf("listed a test that did not pass:\n%s", out)
	}
	if out := reportOf(t, false, protobufResult("damaged", models.TestStatusPassed, true, &models.FieldDiff{RecordingDamaged: true})); !strings.Contains(out, "damaged") || strings.Contains(out, "noise") {
		t.Errorf("got:\n%s", out)
	}
}

// A test that failed on something else says its protobuf difference too.
func TestReportOfATestFailedElsewhereSaysItsProtobufDifference(t *testing.T) {
	for _, full := range []bool{false, true} {
		tc := protobufResult("status", models.TestStatusFailed, true, &models.FieldDiff{Changed: []string{"2"}})
		tc.Result.StatusCode = models.IntResult{Expected: 200, Actual: 500}
		if out := reportOf(t, full, tc); !strings.Contains(out, "protobuf response: field 2 changed") {
			t.Errorf("full %v:\n%s", full, out)
		}
	}
}

func TestReportJUnitSaysAPassingTestsProtobufDifference(t *testing.T) {
	suite := buildJUnitSuite("set", &models.TestReport{Total: 1, Tests: []models.TestResult{
		protobufResult("one", models.TestStatusPassed, true, &models.FieldDiff{Changed: []string{"2"}})}})
	if c := suite.Cases[0]; !strings.Contains(c.SystemOut, "field 2 changed") || c.Failure != nil || suite.Failures != 0 {
		t.Errorf("got %+v", c)
	}
}
