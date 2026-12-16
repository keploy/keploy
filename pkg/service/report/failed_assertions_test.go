package report

import (
	"context"
	"strings"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// headerAssertionFailure is a test case whose assertions judged its answer
// (httpMatcher.AssertionMatch) and failed on one header_equal alone: its
// status and body rows are normal, as no status or body assertion failed,
// and the matcher names the assertion in FailedAssertions.
func headerAssertionFailure() models.TestResult {
	return models.TestResult{
		Kind:       models.HTTP,
		Name:       "test-set-0",
		TestCaseID: "test-3",
		Status:     models.TestStatusFailed,
		Result: models.Result{
			StatusCode:       models.IntResult{Normal: true, Expected: 200, Actual: 200},
			HeadersResult:    []models.HeaderResult{},
			BodyResult:       []models.BodyResult{{Normal: true, Expected: `{"n":1}`, Actual: `{"n":1}`}},
			FailedAssertions: []models.FailedAssertion{{Type: models.HeaderEqual, Key: "X-Request-Id"}, {Type: models.StatusCodeClass}},
		},
	}
}

// A test case its assertions failed says which ones, in both report forms
// and in JUnit: its status, header and body rows may all be normal (a header
// assertion compares no header row), and the report would otherwise give no
// reason at all.
func TestReports_NameTheAssertionsThatFailed(t *testing.T) {
	r := New(zap.NewNop(), &config.Config{DisableANSI: true}, nil, nil)
	wantLines := []string{
		"=== ASSERTIONS THAT FAILED ===",
		"  header_equal on header X-Request-Id",
		"  status_code_class",
	}

	var compact strings.Builder
	if err := r.renderSingleFailedTest(context.Background(), &compact, headerAssertionFailure()); err != nil {
		t.Fatalf("renderSingleFailedTest: %v", err)
	}
	var full strings.Builder
	if err := r.renderSingleFullBodyFailedTest(context.Background(), &full, headerAssertionFailure()); err != nil {
		t.Fatalf("renderSingleFullBodyFailedTest: %v", err)
	}
	for name, out := range map[string]string{"compact": compact.String(), "full": full.String()} {
		for _, want := range wantLines {
			if !strings.Contains(out, want+"\n") {
				t.Errorf("%s report does not say %q:\n%s", name, want, out)
			}
		}
	}

	f := failureOf(headerAssertionFailure(), false)
	for _, want := range []string{"assertion failed: header_equal on header X-Request-Id", "assertion failed: status_code_class"} {
		if !strings.Contains(f.Text, want) {
			t.Errorf("the JUnit failure does not say %q: %q", want, f.Text)
		}
	}

	// A test case the comparison judged names no assertion.
	var compared strings.Builder
	plain := headerAssertionFailure()
	plain.Result.FailedAssertions = nil
	plain.Result.BodyResult[0].Normal = false
	if err := r.renderSingleFailedTest(context.Background(), &compared, plain); err != nil {
		t.Fatalf("renderSingleFailedTest: %v", err)
	}
	if strings.Contains(compared.String(), "ASSERTIONS THAT FAILED") || strings.Contains(failureOf(plain, false).Text, "assertion failed") {
		t.Errorf("a compared test case names assertions:\n%s", compared.String())
	}
}

// A test case its template variable places and an assertion both failed is
// not said to have no difference: every row of its comparison is normal, but
// an assertion failed it too.
func TestRenderSingleFailedTest_AFailedAssertionIsADifference(t *testing.T) {
	r := New(zap.NewNop(), &config.Config{DisableANSI: true}, nil, nil)
	tc := headerAssertionFailure()
	tc.TemplateFailures = templateOnlyFailure().TemplateFailures
	var sb strings.Builder
	if err := r.renderSingleFailedTest(context.Background(), &sb, tc); err != nil {
		t.Fatalf("renderSingleFailedTest: %v", err)
	}
	out := sb.String()
	if strings.Contains(out, "found no difference") {
		t.Errorf("a test case an assertion failed is said to have no difference:\n%s", out)
	}
	if !strings.Contains(out, "  header_equal on header X-Request-Id\n") {
		t.Errorf("the failed assertion is not named:\n%s", out)
	}
}
