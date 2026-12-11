package http

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/textbody"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

type stubTextBodyComparator struct {
	fn func(textbody.Input) textbody.Outcome
}

func (s stubTextBodyComparator) Compare(in textbody.Input) textbody.Outcome {
	return s.fn(in)
}

func TestMatch_TextBodyHook(t *testing.T) {
	t.Cleanup(func() { textbody.Register(nil) })
	logger := zap.NewNop()

	mkHTML := func(body, etag string) (*models.TestCase, *models.HTTPResp) {
		tc := &models.TestCase{
			Name: "test-html",
			Kind: models.HTTP,
			HTTPReq: models.HTTPReq{
				Method: "GET",
				URL:    "http://app.local/page",
			},
			HTTPResp: models.HTTPResp{
				StatusCode: 200,
				Header: map[string]string{
					"Content-Type": "text/html; charset=utf-8",
					"ETag":         `"etag-rec"`,
				},
				Body: body,
			},
			Noise: map[string][]string{},
		}
		act := &models.HTTPResp{
			StatusCode: 200,
			Header: map[string]string{
				"Content-Type": "text/html; charset=utf-8",
				"ETag":         etag,
			},
			Body: body,
		}
		return tc, act
	}

	t.Run("unregistered_hook_keeps_default_and_omitempty", func(t *testing.T) {
		textbody.Register(nil)
		tc, act := mkHTML("<html>Total: $120.00</html>", `"etag-rec"`)
		act.Body = "<html>Something went wrong</html>"
		pass, res := Match(tc, act, map[string]map[string][]string{}, false, false, logger, true)
		if !pass || res.TextBody != nil {
			t.Fatalf("unregistered default: pass=%v TextBody=%+v, want pass=true TextBody=nil", pass, res.TextBody)
		}
		jBytes, err := json.Marshal(res)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		if strings.Contains(string(jBytes), "text_body") {
			t.Fatalf("omitempty failed for JSON Result.TextBody=nil: %s", jBytes)
		}
		yBytes, err := yaml.Marshal(res)
		if err != nil {
			t.Fatalf("yaml.Marshal: %v", err)
		}
		if strings.Contains(string(yBytes), "text_body") {
			t.Fatalf("omitempty failed for YAML Result.TextBody=nil: %s", yBytes)
		}
	})

	t.Run("unmarked_falls_through_unchanged_in_default_and_strict", func(t *testing.T) {
		textbody.Register(stubTextBodyComparator{fn: func(in textbody.Input) textbody.Outcome {
			return textbody.Outcome{
				Handled: false,
				Result: &models.TextBodyResult{
					Status:  models.TextBodyNotCompared,
					Changed: in.TestCase.HTTPResp.Body != in.ActualResp.Body,
					Reason:  "unmarked",
				},
			}
		}})
		// Default mode with differing ETag: unmarked body is NOT compared, so
		// autoHeaderNoise must NOT forgive ETag.
		tc, act := mkHTML("<html>Total: $120.00</html>", `"etag-live"`)
		act.Body = "<html>Something went wrong</html>"
		pass, res := Match(tc, act, map[string]map[string][]string{}, false, false, logger, true, WithAutoHeaderNoise(true))
		if pass {
			t.Fatal("unmarked text body with differing ETag must still fail on ETag")
		}
		if res.TextBody == nil || res.TextBody.Status != models.TextBodyNotCompared || !res.TextBody.Changed {
			t.Fatalf("TextBody = %+v, want not_compared + changed=true", res.TextBody)
		}

		// Strict compareAll=true: falls through to exact byte compare -> SCHEMA_BROKEN.
		tc2, act2 := mkHTML("<html>Total: $120.00</html>", `"etag-rec"`)
		act2.Body = "<html>Something went wrong</html>"
		pass2, res2 := Match(tc2, act2, map[string]map[string][]string{}, false, true, logger, true)
		if pass2 || !slices.Contains(res2.FailureInfo.Category, models.SchemaBroken) {
			t.Fatalf("strict unmarked: pass=%v categories=%v, want fail + SCHEMA_BROKEN", pass2, res2.FailureInfo.Category)
		}

		// Strict KEPLOY_PROVEN=1: falls through to exact byte compare -> SCHEMA_BROKEN.
		t.Setenv(provenswitch.Env, "1")
		tc3, act3 := mkHTML("<html>Total: $120.00</html>", `"etag-rec"`)
		act3.Body = "<html>Something went wrong</html>"
		pass3, res3 := Match(tc3, act3, map[string]map[string][]string{}, false, false, logger, true)
		if pass3 || !slices.Contains(res3.FailureInfo.Category, models.SchemaBroken) {
			t.Fatalf("proven unmarked: pass=%v categories=%v, want fail + SCHEMA_BROKEN", pass3, res3.FailureInfo.Category)
		}
	})

	t.Run("marked_match_passes_and_forgives_etag_when_autoHeaderNoise_on", func(t *testing.T) {
		var sawGlobal map[string][]string
		textbody.Register(stubTextBodyComparator{fn: func(in textbody.Input) textbody.Outcome {
			sawGlobal = in.GlobalTextNoise
			return textbody.Outcome{
				Handled:  true,
				Compared: true,
				Matched:  true,
				Result:   &models.TextBodyResult{Status: models.TextBodyMatched, Compared: true, IgnoredRanges: 1},
			}
		}})
		tc, act := mkHTML(`<input name="csrf" value="abc123">`, `"etag-live"`)
		act.Body = `<input name="csrf" value="xyz789">`
		noiseCfg := map[string]map[string][]string{
			"text": {"build-sha": []string{"[0-9a-f]{8}"}},
		}
		pass, res := Match(tc, act, noiseCfg, false, false, logger, true, WithAutoHeaderNoise(true))
		if !pass {
			t.Fatalf("marked match with differing ETag failed: %+v", res)
		}
		if res.TextBody == nil || res.TextBody.Status != models.TextBodyMatched || !res.TextBody.Compared {
			t.Fatalf("TextBody = %+v, want matched + compared=true", res.TextBody)
		}
		if len(sawGlobal["build-sha"]) != 1 {
			t.Fatalf("GlobalTextNoise not forwarded: %+v", sawGlobal)
		}
	})

	t.Run("marked_warn_keeps_pass_and_never_forgives_etag", func(t *testing.T) {
		textbody.Register(stubTextBodyComparator{fn: func(in textbody.Input) textbody.Outcome {
			return textbody.Outcome{
				Handled:  true,
				Compared: true,
				Matched:  false,
				WarnOnly: true,
				Result:   &models.TextBodyResult{Status: models.TextBodyWarn, Compared: true, Changed: true},
			}
		}})
		// Matching ETag: warn keeps test passing.
		tc, act := mkHTML("<html>Total: $120.00</html>", `"etag-rec"`)
		act.Body = "<html>Total: $0.00</html>"
		pass, res := Match(tc, act, map[string]map[string][]string{}, false, false, logger, true, WithAutoHeaderNoise(true))
		if !pass || res.TextBody == nil || res.TextBody.Status != models.TextBodyWarn || !res.TextBody.Changed {
			t.Fatalf("warn with same ETag: pass=%v TextBody=%+v, want pass=true warn+changed", pass, res.TextBody)
		}
		// Differing ETag: warn must NOT forgive ETag!
		tc2, act2 := mkHTML("<html>Total: $120.00</html>", `"etag-live"`)
		act2.Body = "<html>Total: $0.00</html>"
		pass2, _ := Match(tc2, act2, map[string]map[string][]string{}, false, false, logger, true, WithAutoHeaderNoise(true))
		if pass2 {
			t.Fatal("warn-only text mismatch must NOT forgive differing ETag")
		}
	})

	t.Run("marked_fail_reports_TEXT_CHANGED_not_SCHEMA_BROKEN", func(t *testing.T) {
		textbody.Register(stubTextBodyComparator{fn: func(in textbody.Input) textbody.Outcome {
			return textbody.Outcome{
				Handled:  true,
				Compared: true,
				Matched:  false,
				WarnOnly: false,
				Result:   &models.TextBodyResult{Status: models.TextBodyFailed, Compared: true, Changed: true},
			}
		}})
		tc, act := mkHTML("<html>Total: $120.00</html>", `"etag-rec"`)
		act.Body = "<html>Total: $0.00</html>"
		pass, res := Match(tc, act, map[string]map[string][]string{}, false, false, logger, true)
		if pass {
			t.Fatal("marked text fail unexpectedly passed")
		}
		if res.BodyResult[0].Normal {
			t.Fatal("BodyResult[0].Normal = true on marked text fail")
		}
		if !slices.Contains(res.FailureInfo.Category, models.TextChanged) {
			t.Fatalf("categories = %v, want TEXT_CHANGED", res.FailureInfo.Category)
		}
		if slices.Contains(res.FailureInfo.Category, models.SchemaBroken) {
			t.Fatalf("categories = %v, must not include SCHEMA_BROKEN on TEXT_CHANGED", res.FailureInfo.Category)
		}
	})

	t.Run("kindDiffers_streaming_and_skipBody_bypass_hook", func(t *testing.T) {
		called := 0
		textbody.Register(stubTextBodyComparator{fn: func(in textbody.Input) textbody.Outcome {
			called++
			return textbody.Outcome{Handled: true, Matched: true}
		}})

		// HTML -> JSON (kindDiffers): hook bypassed, fails as SCHEMA_BROKEN.
		tc, act := mkHTML("<html>ok</html>", `"etag-rec"`)
		act.Body = `{"error":"boom"}`
		pass, res := Match(tc, act, map[string]map[string][]string{}, false, false, logger, true)
		if pass || !slices.Contains(res.FailureInfo.Category, models.SchemaBroken) || called != 0 {
			t.Fatalf("kindDiffers: pass=%v cats=%v called=%d, want fail+SCHEMA_BROKEN+called=0", pass, res.FailureInfo.Category, called)
		}

		// Streaming text test case (StreamBody present): hook bypassed.
		tcStream, actStream := mkHTML("data: one\n\n", `"etag-rec"`)
		tcStream.HTTPResp.Header["Content-Type"] = "text/event-stream"
		tcStream.HTTPResp.StreamBody = []models.HTTPStreamChunk{{Data: []models.HTTPStreamDataField{{Key: "data", Value: "one"}}}}
		actStream.Header["Content-Type"] = "text/event-stream"
		actStream.Body = "data: two\n\n"
		_, _ = Match(tcStream, actStream, map[string]map[string][]string{}, false, false, logger, true)
		if called != 0 {
			t.Fatalf("streaming test case called textbody hook %d times, want 0", called)
		}

		// skipBody ("body": []): hook bypassed.
		tcSkip, actSkip := mkHTML("<html>ok</html>", `"etag-rec"`)
		tcSkip.Noise = map[string][]string{"body": {}}
		actSkip.Body = "<html>changed</html>"
		passSkip, _ := Match(tcSkip, actSkip, map[string]map[string][]string{}, false, false, logger, true)
		if !passSkip || called != 0 {
			t.Fatalf("skipBody: pass=%v called=%d, want pass=true called=0", passSkip, called)
		}

		// BodySkipped (>1 MB): hook bypassed.
		tcBig, actBig := mkHTML("", `"etag-rec"`)
		tcBig.HTTPResp.BodySkipped = true
		tcBig.HTTPResp.BodySize = 2 << 20
		actBig.Body = strings.Repeat("a", 10)
		_, _ = Match(tcBig, actBig, map[string]map[string][]string{}, false, false, logger, true)
		if called != 0 {
			t.Fatalf("BodySkipped (>1MB) called textbody hook %d times, want 0", called)
		}
	})
}
