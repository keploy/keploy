package grpc

import (
	"reflect"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// As for HTTP: a gRPC test case judged by its assertions names each
// assertion that failed (Result.FailedAssertions), and fails its body row
// only when an assertion that reads the message (json_equal, json_contains)
// failed.
func TestAssertionMatch_NamesTheFailedAssertionsAndFailsTheBodyOnlyOnABodyAssertion(t *testing.T) {
	answer := func() *models.GrpcResp {
		r := newTestGrpcResp(`{"n":1,"s":"a"}`, "0")
		r.Headers.OrdinaryHeaders["x-request-id"] = "abc"
		return r
	}
	for _, c := range []struct {
		name           string
		assertions     map[models.AssertionType]interface{}
		answer         func() *models.GrpcResp
		wantPass       bool
		wantStatusOK   bool
		wantBodyOK     bool
		wantFailed     []models.FailedAssertion
		wantStatusText string
	}{
		{
			name: "only status_code failed",
			assertions: map[models.AssertionType]interface{}{
				models.StatusCode:   5,
				models.JsonContains: map[string]interface{}{"n": 1},
				models.HeaderEqual:  map[string]interface{}{"content-type": "application/grpc"},
			},
			answer:         answer,
			wantStatusOK:   false,
			wantBodyOK:     true,
			wantFailed:     []models.FailedAssertion{{Type: models.StatusCode}},
			wantStatusText: "5",
		},
		{
			name: "only header_equal failed, on one of two headers",
			assertions: map[models.AssertionType]interface{}{
				models.HeaderEqual: map[string]interface{}{"content-type": "application/grpc", "X-Request-ID": "xyz"},
			},
			answer:       answer,
			wantStatusOK: true,
			wantBodyOK:   true,
			wantFailed:   []models.FailedAssertion{{Type: models.HeaderEqual, Key: "X-Request-ID"}},
		},
		{
			name: "only json_contains failed",
			assertions: map[models.AssertionType]interface{}{
				models.StatusCode:   0,
				models.JsonContains: map[string]interface{}{"n": 2},
			},
			answer:       answer,
			wantStatusOK: true,
			wantBodyOK:   false,
			wantFailed:   []models.FailedAssertion{{Type: models.JsonContains}},
		},
		{
			name: "only json_equal failed",
			assertions: map[models.AssertionType]interface{}{
				models.JsonEqual: true,
			},
			answer: func() *models.GrpcResp {
				r := answer()
				r.Body.DecodedData = `{"n":2,"s":"a"}`
				return r
			},
			wantStatusOK: true,
			wantBodyOK:   false,
			wantFailed:   []models.FailedAssertion{{Type: models.JsonEqual}},
		},
		{
			name: "every assertion passed",
			assertions: map[models.AssertionType]interface{}{
				models.StatusCode:     0,
				models.StatusCodeIn:   []interface{}{0, 5},
				models.HeaderExists:   []interface{}{"x-request-id"},
				models.HeaderMatches:  map[string]interface{}{"x-request-id": "^a"},
				models.HeaderContains: map[string]interface{}{"content-type": "grpc"},
				models.JsonContains:   map[string]interface{}{"s": "a"},
				models.JsonEqual:      true,
			},
			answer:       answer,
			wantPass:     true,
			wantStatusOK: true,
			wantBodyOK:   true,
		},
		{
			name: "an assertion this keploy does not support",
			assertions: map[models.AssertionType]interface{}{
				models.StatusCode: 0,
				"json_path":       "$.n",
			},
			answer:       answer,
			wantStatusOK: true,
			wantBodyOK:   true,
			wantFailed:   []models.FailedAssertion{{Type: "json_path"}},
		},
		{
			name: "status_code_class, which a gRPC status does not have",
			assertions: map[models.AssertionType]interface{}{
				models.StatusCodeClass: "2xx",
			},
			answer:         answer,
			wantStatusOK:   false,
			wantBodyOK:     true,
			wantFailed:     []models.FailedAssertion{{Type: models.StatusCodeClass}},
			wantStatusText: "a status_code_class, which a gRPC status does not have",
		},
		{
			name: "several failed, in a fixed order: by type, then header ignoring case",
			assertions: map[models.AssertionType]interface{}{
				models.StatusCodeIn:  []interface{}{7},
				models.HeaderExists:  []interface{}{"X-Zeta", "x-alpha", "x-request-id"},
				models.HeaderMatches: map[string]interface{}{"x-missing": ".*", "Content-Type": "^text/"},
				models.JsonEqual:     true,
			},
			answer: func() *models.GrpcResp {
				r := answer()
				r.Body.DecodedData = `{"n":2}`
				return r
			},
			wantStatusOK: false,
			wantBodyOK:   false,
			wantFailed: []models.FailedAssertion{
				{Type: models.HeaderExists, Key: "x-alpha"},
				{Type: models.HeaderExists, Key: "X-Zeta"},
				{Type: models.HeaderMatches, Key: "Content-Type"},
				{Type: models.HeaderMatches, Key: "x-missing"},
				{Type: models.JsonEqual},
				{Type: models.StatusCodeIn},
			},
			wantStatusText: "one of 7",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			tc := &models.TestCase{Name: "a", GrpcResp: *newTestGrpcResp(`{"n":1,"s":"a"}`, "0"), Assertions: c.assertions}
			for i := 0; i < 30; i++ {
				pass, res := AssertionMatch(tc, c.answer(), zap.NewNop())
				if pass != c.wantPass {
					t.Fatalf("run %d: pass = %v, want %v", i, pass, c.wantPass)
				}
				if res.StatusCode.Normal != c.wantStatusOK {
					t.Fatalf("run %d: StatusCode.Normal = %v, want %v", i, res.StatusCode.Normal, c.wantStatusOK)
				}
				if res.StatusCode.ExpectedText != c.wantStatusText {
					t.Fatalf("run %d: StatusCode.ExpectedText = %q, want %q", i, res.StatusCode.ExpectedText, c.wantStatusText)
				}
				if len(res.BodyResult) != 1 || res.BodyResult[0].Normal != c.wantBodyOK || !res.BodyResult[0].NotCompared {
					t.Fatalf("run %d: BodyResult = %+v, want one NotCompared row with Normal %v", i, res.BodyResult, c.wantBodyOK)
				}
				if !reflect.DeepEqual(res.FailedAssertions, c.wantFailed) {
					t.Fatalf("run %d: FailedAssertions = %+v, want %+v", i, res.FailedAssertions, c.wantFailed)
				}
			}
		})
	}
}
