package http

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestCompareAllDefaultFalsePassesNonJSONWithNoticeAndTrueFails(t *testing.T) {
	tc := &models.TestCase{
		Name: "get-plain-404",
		Kind: models.HTTP,
		HTTPResp: models.HTTPResp{
			StatusCode: 404,
			Header:     map[string]string{"Content-Type": "text/plain; charset=utf-8"},
			Body:       "404 jydg not found",
		},
	}
	actual := &models.HTTPResp{
		StatusCode: 404,
		Header:     map[string]string{"Content-Type": "text/plain; charset=utf-8"},
		Body:       "404 page not found",
	}

	t.Run("compareAll=false passes non-JSON diff with notice naming body", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		pass, res := Match(tc, actual, nil, false, false, zap.New(core), false)
		if !pass {
			t.Fatalf("expected non-JSON diff to pass when compareAll=false, got fail (res=%+v)", res)
		}
		warns := logs.FilterMessage("non-JSON response body differed, passing because --compare-all is false (pass --compare-all=true to compare non-JSON bodies)").All()
		if len(warns) != 1 {
			t.Fatalf("expected 1 notice for non-JSON diff, got %d (%+v)", len(warns), logs.All())
		}
		if warns[0].ContextMap()["field"] != "body" {
			t.Fatalf("expected notice field=body, got %+v", warns[0].ContextMap())
		}
		if warns[0].ContextMap()["testcase"] != tc.Name {
			t.Fatalf("expected notice testcase=%s, got %+v", tc.Name, warns[0].ContextMap())
		}
	})

	t.Run("compareAll=true fails non-JSON diff", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		pass, _ := Match(tc, actual, nil, false, true, zap.New(core), false)
		if pass {
			t.Fatal("expected non-JSON diff to fail when compareAll=true")
		}
		if logs.FilterMessage("non-JSON response body differed, passing because --compare-all is false (pass --compare-all=true to compare non-JSON bodies)").Len() != 0 {
			t.Fatalf("unexpected compareAll=false notice when compareAll=true: %+v", logs.All())
		}
	})

	t.Run("kind mismatch JSON vs plain text still fails when compareAll=false", func(t *testing.T) {
		jsonTC := &models.TestCase{
			Name: "json-vs-plain",
			Kind: models.HTTP,
			HTTPResp: models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       `{"ok":true}`,
			},
		}
		plainAct := &models.HTTPResp{
			StatusCode: 200,
			Header:     map[string]string{"Content-Type": "text/plain"},
			Body:       "no matching mock",
		}
		if pass, _ := Match(jsonTC, plainAct, nil, false, false, zap.NewNop(), false); pass {
			t.Fatal("expected JSON vs non-JSON kind mismatch to fail even when compareAll=false")
		}
	})
}
