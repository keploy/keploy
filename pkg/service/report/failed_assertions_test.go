package report

import (
	"context"
	"strings"
	"testing"

	"go.keploy.io/server/v3/config"
	grpcMatcher "go.keploy.io/server/v3/pkg/matcher/grpc"
	httpMatcher "go.keploy.io/server/v3/pkg/matcher/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// headerAssertionFailure is a test case whose assertions judged its answer
// and failed on one header_equal alone, as httpMatcher.AssertionMatch writes
// it: its status and body rows are normal, as no status or body assertion
// failed, and only FailedAssertions names the header assertion.
func headerAssertionFailure() models.TestResult {
	recorded := models.HTTPResp{StatusCode: 200, Body: `{"n":1}`}
	tc := &models.TestCase{Name: "test-3", HTTPResp: recorded, Assertions: map[models.AssertionType]interface{}{
		models.StatusCodeClass: "2xx",
		models.HeaderEqual:     map[string]interface{}{"X-Request-Id": "xyz"},
	}}
	answer := &models.HTTPResp{StatusCode: 200, Header: map[string]string{"X-Request-Id": "abc"}, Body: `{"n":1}`}
	pass, res := httpMatcher.AssertionMatch(tc, answer, zap.NewNop())
	if pass {
		panic("header_equal X-Request-Id: xyz passed on abc")
	}
	return models.TestResult{Kind: models.HTTP, Name: "test-set-0", TestCaseID: "test-3", Status: models.TestStatusFailed, Result: *res}
}

// grpcHeaderAssertionFailure is headerAssertionFailure for gRPC, as
// grpcMatcher.AssertionMatch writes it.
func grpcHeaderAssertionFailure() models.TestResult {
	resp := func(requestID string) *models.GrpcResp {
		return &models.GrpcResp{
			Body: models.GrpcLengthPrefixedMessage{DecodedData: `{"n":1}`, MessageLength: 7},
			Headers: models.GrpcHeaders{
				PseudoHeaders:   map[string]string{":status": "200"},
				OrdinaryHeaders: map[string]string{"content-type": "application/grpc", "x-request-id": requestID},
			},
			Trailers: models.GrpcHeaders{PseudoHeaders: map[string]string{}, OrdinaryHeaders: map[string]string{"grpc-status": "0"}},
		}
	}
	tc := &models.TestCase{Name: "grpc-3", GrpcResp: *resp("abc"), Assertions: map[models.AssertionType]interface{}{
		models.HeaderEqual: map[string]interface{}{"x-request-id": "xyz"},
	}}
	pass, res := grpcMatcher.AssertionMatch(tc, resp("abc"), zap.NewNop())
	if pass {
		panic("header_equal x-request-id: xyz passed on abc")
	}
	return models.TestResult{Kind: models.GRPC_EXPORT, Name: "test-set-0", TestCaseID: "grpc-3", Status: models.TestStatusFailed, Result: *res}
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
		assertionsAloneLine[:len(assertionsAloneLine)-1],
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
	for _, want := range []string{"assertion failed: header_equal on header X-Request-Id"} {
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

// A test case only its assertions failed, HTTP or gRPC, is never said to have
// "No differences found in status or headers", nor given an empty body
// section: the report says its assertions judged the answer, and which
// failed.
func TestRenderSingleFailedTest_OnlyAssertionsFailedSaysSo(t *testing.T) {
	r := New(zap.NewNop(), &config.Config{DisableANSI: true}, nil, nil)
	for name, tc := range map[string]models.TestResult{"http": headerAssertionFailure(), "grpc": grpcHeaderAssertionFailure()} {
		var compact, full strings.Builder
		if err := r.renderSingleFailedTest(context.Background(), &compact, tc); err != nil {
			t.Fatalf("%s: renderSingleFailedTest: %v", name, err)
		}
		if err := r.renderSingleFullBodyFailedTest(context.Background(), &full, tc); err != nil {
			t.Fatalf("%s: renderSingleFullBodyFailedTest: %v", name, err)
		}
		for form, out := range map[string]string{"compact": compact.String(), "full": full.String()} {
			if !strings.Contains(out, "=== ASSERTIONS THAT FAILED ===\n") || !strings.Contains(out, assertionsAloneLine) {
				t.Errorf("%s %s: the assertions are not said to have failed it alone:\n%s", name, form, out)
			}
			for _, wrong := range []string{"No differences found", "=== CHANGES WITHIN THE RESPONSE BODY ==="} {
				if strings.Contains(out, wrong) {
					t.Errorf("%s %s: says %q:\n%s", name, form, wrong, out)
				}
			}
		}
	}

	// One whose status assertion failed shows its status row as before.
	withStatus := headerAssertionFailure()
	withStatus.Result.StatusCode.Normal = false
	var sb strings.Builder
	if err := r.renderSingleFailedTest(context.Background(), &sb, withStatus); err != nil {
		t.Fatalf("renderSingleFailedTest: %v", err)
	}
	if strings.Contains(sb.String(), assertionsAloneLine) || !strings.Contains(sb.String(), "=== CHANGES IN STATUS AND HEADERS ===") {
		t.Errorf("a failed status row is not shown:\n%s", sb.String())
	}
}
