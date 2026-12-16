package http

import (
	"reflect"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// A test case judged by its assertions names each assertion that failed
// (Result.FailedAssertions), and fails its body only when an assertion that
// reads the body (json_equal, json_contains) failed: a failed status or
// header assertion did not judge the body.
func TestAssertionMatch_NamesTheFailedAssertionsAndFailsTheBodyOnlyOnABodyAssertion(t *testing.T) {
	recorded := models.HTTPResp{StatusCode: 200, Body: `{"n":1,"s":"a"}`}
	answer := func() *models.HTTPResp {
		return &models.HTTPResp{
			StatusCode: 200,
			Header:     map[string]string{"Content-Type": "application/json", "X-Request-Id": "abc"},
			Body:       `{"n":1,"s":"a"}`,
		}
	}
	for _, c := range []struct {
		name           string
		assertions     map[models.AssertionType]interface{}
		answer         func() *models.HTTPResp
		wantPass       bool
		wantStatusOK   bool
		wantBodyOK     bool
		wantFailed     []models.FailedAssertion
		wantStatusText string
	}{
		{
			name: "only status_code failed",
			assertions: map[models.AssertionType]interface{}{
				models.StatusCode:   201,
				models.JsonContains: map[string]interface{}{"n": 1},
				models.HeaderEqual:  map[string]interface{}{"Content-Type": "application/json"},
			},
			answer:         answer,
			wantStatusOK:   false,
			wantBodyOK:     true,
			wantFailed:     []models.FailedAssertion{{Type: models.StatusCode}},
			wantStatusText: "201",
		},
		{
			name: "only header_equal failed, on one of two headers",
			assertions: map[models.AssertionType]interface{}{
				models.HeaderEqual: map[string]interface{}{"Content-Type": "application/json", "X-Request-ID": "xyz"},
			},
			answer:       answer,
			wantStatusOK: true,
			wantBodyOK:   true,
			wantFailed:   []models.FailedAssertion{{Type: models.HeaderEqual, Key: "X-Request-ID"}},
		},
		{
			name: "only json_contains failed",
			assertions: map[models.AssertionType]interface{}{
				models.StatusCode:   200,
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
			answer: func() *models.HTTPResp {
				a := answer()
				a.Body = `{"n":2,"s":"a"}`
				return a
			},
			wantStatusOK: true,
			wantBodyOK:   false,
			wantFailed:   []models.FailedAssertion{{Type: models.JsonEqual}},
		},
		{
			name: "every assertion passed",
			assertions: map[models.AssertionType]interface{}{
				models.StatusCode:     200,
				models.StatusCodeIn:   []interface{}{"200", "204"},
				models.HeaderExists:   []interface{}{"X-Request-Id"},
				models.HeaderMatches:  map[string]interface{}{"X-Request-Id": "^a"},
				models.HeaderContains: map[string]interface{}{"Content-Type": "json"},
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
				models.StatusCode: 200,
				"json_path":       "$.n",
			},
			answer:       answer,
			wantStatusOK: true,
			wantBodyOK:   true,
			wantFailed:   []models.FailedAssertion{{Type: "json_path"}},
		},
		{
			name: "an unreadable header assertion names no header",
			assertions: map[models.AssertionType]interface{}{
				models.HeaderContains: 7,
			},
			answer:       answer,
			wantStatusOK: true,
			wantBodyOK:   true,
			wantFailed:   []models.FailedAssertion{{Type: models.HeaderContains}},
		},
		{
			name: "several failed, in a fixed order: by type, then header ignoring case",
			assertions: map[models.AssertionType]interface{}{
				models.StatusCodeClass: "4xx",
				models.HeaderExists:    []interface{}{"X-Zeta", "x-alpha", "X-Request-Id"},
				models.HeaderMatches:   map[string]interface{}{"X-Missing": ".*", "Content-Type": "^text/"},
				models.JsonContains:    map[string]interface{}{"n": 3},
			},
			answer:       answer,
			wantStatusOK: false,
			wantBodyOK:   false,
			wantFailed: []models.FailedAssertion{
				{Type: models.HeaderExists, Key: "x-alpha"},
				{Type: models.HeaderExists, Key: "X-Zeta"},
				{Type: models.HeaderMatches, Key: "Content-Type"},
				{Type: models.HeaderMatches, Key: "X-Missing"},
				{Type: models.JsonContains},
				{Type: models.StatusCodeClass},
			},
			wantStatusText: "4xx",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			tc := &models.TestCase{Name: "a", HTTPResp: recorded, Assertions: c.assertions}
			// A map's order changes from run to run: the result must not.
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
				if len(res.BodyResult) != 1 || res.BodyResult[0].Normal != c.wantBodyOK {
					t.Fatalf("run %d: BodyResult = %+v, want one row with Normal %v", i, res.BodyResult, c.wantBodyOK)
				}
				if !reflect.DeepEqual(res.FailedAssertions, c.wantFailed) {
					t.Fatalf("run %d: FailedAssertions = %+v, want %+v", i, res.FailedAssertions, c.wantFailed)
				}
			}
		})
	}
}

// Match returns AssertionMatch's result when the assertions judge the
// answer, its failed assertions included.
func TestMatch_AnAssertionJudgedResultNamesItsFailedAssertions(t *testing.T) {
	tc := &models.TestCase{Name: "a", HTTPResp: models.HTTPResp{StatusCode: 200, Body: `{"n":1}`},
		Assertions: map[models.AssertionType]interface{}{models.HeaderEqual: map[string]interface{}{"X-Request-Id": "xyz"}}}
	pass, res := Match(tc, &models.HTTPResp{StatusCode: 200, Header: map[string]string{"X-Request-Id": "abc"}, Body: `{"n":1}`}, nil, false, false, zap.NewNop(), false)
	if pass {
		t.Fatal("a failed header_equal passed")
	}
	want := []models.FailedAssertion{{Type: models.HeaderEqual, Key: "X-Request-Id"}}
	if !reflect.DeepEqual(res.FailedAssertions, want) || !res.BodyResult[0].Normal || !res.StatusCode.Normal {
		t.Fatalf("result = %+v, want FailedAssertions %+v with the status and body normal", res, want)
	}
}
