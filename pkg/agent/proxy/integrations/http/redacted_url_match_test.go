package http

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func redactedNoiseFor(vals ...string) []string {
	out := make([]string, len(vals))
	for i, v := range vals {
		out[i] = "^" + regexp.QuoteMeta(v) + "$"
	}
	return out
}

// testRedactURL is a deterministic, length-preserving redaction stand-in
// (string reversal) used by tests to verify callback-based URL matching.
func testRedactURL(v string) string {
	r := []rune(v)
	for i, j := 0, len(r)-1; i < j; i, j = i+1, j-1 {
		r[i], r[j] = r[j], r[i]
	}
	return string(r)
}

func useTestURLRedaction(t testing.TB) {
	t.Helper()
	SetURLRedaction(func(_ URLRedactionSite, live string) (string, bool) {
		return testRedactURL(live), true
	})
	t.Cleanup(func() { SetURLRedaction(nil) })
}

func TestSetURLRedaction_SiteKindAndFailClosed(t *testing.T) {
	h := &HTTP{Logger: zap.NewNop()}
	ctx := context.Background()
	ct := map[string]string{"Content-Type": "application/json"}

	const liveSec = "my_ga4_sec_99"
	redSec := testRedactURL(liveSec)
	const liveTok = "sk_live_path_tok_99"
	redTok := testRedactURL(liveTok)

	t.Run("nil callback falls back to literal compare while still matching live equal to stand-in", func(t *testing.T) {
		SetURLRedaction(nil)
		m := recorded("nil-cb", "/v1/"+redTok+"/collect?api_secret="+redSec, ct, `{}`)
		m.Noise = redactedNoiseFor(redTok, redSec)

		liveReal := sent("/v1/"+liveTok+"/collect?api_secret="+liveSec, ct, `{}`)
		if got, err := h.SchemaMatch(ctx, liveReal, []*models.Mock{m}, nil, nil, false); err != nil || len(got) != 0 {
			t.Fatalf("nil callback default mode matched live secret: got=%d err=%v", len(got), err)
		}
		if got, _ := strictMatch(t, liveReal, nil, nil, nil, m); got != nil {
			t.Fatalf("nil callback strict mode matched live secret: %s", got.Name)
		}

		// Live already equal to recorded stand-in matches literally in both modes.
		liveStandIn := sent("/v1/"+redTok+"/collect?api_secret="+redSec, ct, `{}`)
		if got, err := h.SchemaMatch(ctx, liveStandIn, []*models.Mock{m}, nil, nil, false); err != nil || len(got) != 1 {
			t.Fatalf("nil callback literal stand-in default mode: got=%d err=%v, want 1", len(got), err)
		}
		if got, diag := strictMatch(t, liveStandIn, nil, nil, nil, m); got == nil {
			t.Fatalf("nil callback literal stand-in strict mode missed: diag=%+v", diag)
		}
	})

	t.Run("callback receives exact URLRedactionSite kind and param name", func(t *testing.T) {
		SetURLRedaction(func(site URLRedactionSite, live string) (string, bool) {
			if site == (URLRedactionSite{Kind: URLRedactionQueryParam, Name: "api_secret"}) {
				return testRedactURL(live), true
			}
			if site == (URLRedactionSite{Kind: URLRedactionPathSegment}) {
				return testRedactURL(live), true
			}
			return "", false
		})
		t.Cleanup(func() { SetURLRedaction(nil) })

		mOK := recorded("site-ok", "/v1/"+redTok+"/collect?api_secret="+redSec, ct, `{}`)
		mOK.Noise = redactedNoiseFor(redTok, redSec)
		liveOK := sent("/v1/"+liveTok+"/collect?api_secret="+liveSec, ct, `{}`)
		if got, err := h.SchemaMatch(ctx, liveOK, []*models.Mock{mOK}, nil, nil, false); err != nil || len(got) != 1 {
			t.Fatalf("site-scoped default mode: got=%d err=%v, want 1", len(got), err)
		}
		if got, diag := strictMatch(t, liveOK, nil, nil, nil, mOK); got == nil {
			t.Fatalf("site-scoped strict mode missed: diag=%+v", diag)
		}

		// Different param name ("other_param") rejected by site-scoped callback fails closed.
		mWrong := recorded("site-wrong", "/v1/"+redTok+"/collect?other_param="+redSec, ct, `{}`)
		mWrong.Noise = redactedNoiseFor(redTok, redSec)
		liveWrong := sent("/v1/"+liveTok+"/collect?other_param="+liveSec, ct, `{}`)
		if got, err := h.SchemaMatch(ctx, liveWrong, []*models.Mock{mWrong}, nil, nil, false); err != nil || len(got) != 0 {
			t.Fatalf("site-rejected default mode matched %d mocks, want 0", len(got))
		}
		if got, _ := strictMatch(t, liveWrong, nil, nil, nil, mWrong); got != nil {
			t.Fatalf("site-rejected strict mode matched %s, want nil", got.Name)
		}
	})
}

func TestSchemaMatch_RedactedQueryParamAndPath(t *testing.T) {
	useTestURLRedaction(t)
	h := &HTTP{Logger: zap.NewNop()}
	ctx := context.Background()

	t.Run("short redacted api_secret matches in Pass 1 default mode", func(t *testing.T) {
		redSec := testRedactURL("my_ga4_sec")
		m := recorded("ga4", "/mp/collect?measurement_id=G-ABC123&api_secret="+redSec,
			map[string]string{"Content-Type": "application/json"}, `{"events":[{"name":"view"}]}`)
		m.Noise = redactedNoiseFor(redSec)

		live := sent("/mp/collect?measurement_id=G-ABC123&api_secret=my_ga4_sec",
			map[string]string{"Content-Type": "application/json"}, `{"events":[{"name":"view"}]}`)

		got, err := h.SchemaMatch(ctx, live, []*models.Mock{m}, nil, nil, false)
		if err != nil {
			t.Fatalf("SchemaMatch error: %v", err)
		}
		if len(got) != 1 || got[0].Name != "ga4" {
			t.Fatalf("got %d matches, want 1 (ga4)", len(got))
		}

		// Different secret must fail closed (no 'any value' rule).
		wrongSec := sent("/mp/collect?measurement_id=G-ABC123&api_secret=other_ga4_sec",
			map[string]string{"Content-Type": "application/json"}, `{"events":[{"name":"view"}]}`)
		if got, err := h.SchemaMatch(ctx, wrongSec, []*models.Mock{m}, nil, nil, false); err != nil || len(got) != 0 {
			t.Fatalf("wrong secret matched %d mocks (err=%v), want 0", len(got), err)
		}

		// Sibling non-redacted query param drift must still miss.
		wrongID := sent("/mp/collect?measurement_id=G-OTHER&api_secret=my_ga4_sec",
			map[string]string{"Content-Type": "application/json"}, `{"events":[{"name":"view"}]}`)
		got, err = h.SchemaMatch(ctx, wrongID, []*models.Mock{m}, nil, nil, false)
		if err != nil {
			t.Fatalf("SchemaMatch error: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("different measurement_id matched %d mocks, want 0", len(got))
		}
	})

	t.Run("multi-value query param with one redacted member keeps non-redacted member strict", func(t *testing.T) {
		redSec := testRedactURL("real_secret")
		m := recorded("multi", "/v1/events", map[string]string{"Content-Type": "application/json"}, `{}`)
		m.Spec.HTTPReq.URL = "/v1/events?tag=" + redSec + "&tag=fixed"
		m.Spec.HTTPReq.URLParams = map[string]string{"tag": redSec + ", fixed"}
		m.Noise = redactedNoiseFor(redSec)

		uOK, _ := url.Parse("/v1/events?tag=fixed&tag=real_secret")
		liveOK := &req{method: "POST", url: uOK, header: http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}}, body: []byte(`{}`)}
		got, err := h.SchemaMatch(ctx, liveOK, []*models.Mock{m}, nil, nil, false)
		if err != nil {
			t.Fatalf("SchemaMatch error: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("matching multi-value query got %d, want 1", len(got))
		}

		uBadSec, _ := url.Parse("/v1/events?tag=wrong_secret&tag=fixed")
		liveBadSec := &req{method: "POST", url: uBadSec, header: http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}}, body: []byte(`{}`)}
		if got, err := h.SchemaMatch(ctx, liveBadSec, []*models.Mock{m}, nil, nil, false); err != nil || len(got) != 0 {
			t.Fatalf("wrong redacted multi-value member matched %d (err=%v), want 0", len(got), err)
		}

		uBad, _ := url.Parse("/v1/events?tag=real_secret&tag=other")
		liveBad := &req{method: "POST", url: uBad, header: http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}}, body: []byte(`{}`)}
		got, err = h.SchemaMatch(ctx, liveBad, []*models.Mock{m}, nil, nil, false)
		if err != nil {
			t.Fatalf("SchemaMatch error: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("wrong non-redacted multi-value member matched %d, want 0", len(got))
		}
	})

	t.Run("redacted URL path segment matches in Pass 1 default mode", func(t *testing.T) {
		redTok := testRedactURL("real_path_tok")
		m := recorded("pathseg", "/v1/"+redTok+"/events", map[string]string{"Content-Type": "application/json"}, `{}`)
		m.Noise = redactedNoiseFor(redTok)

		liveOK := sent("/v1/real_path_tok/events", map[string]string{"Content-Type": "application/json"}, `{}`)
		got, err := h.SchemaMatch(ctx, liveOK, []*models.Mock{m}, nil, nil, false)
		if err != nil {
			t.Fatalf("SchemaMatch error: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("redacted path segment got %d, want 1", len(got))
		}

		liveWrongTok := sent("/v1/other_path_tok/events", map[string]string{"Content-Type": "application/json"}, `{}`)
		if got, err := h.SchemaMatch(ctx, liveWrongTok, []*models.Mock{m}, nil, nil, false); err != nil || len(got) != 0 {
			t.Fatalf("wrong redacted path segment matched %d (err=%v), want 0", len(got), err)
		}

		liveWrongTail := sent("/v1/real_path_tok/other", map[string]string{"Content-Type": "application/json"}, `{}`)
		got, err = h.SchemaMatch(ctx, liveWrongTail, []*models.Mock{m}, nil, nil, false)
		if err != nil {
			t.Fatalf("SchemaMatch error: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("wrong non-redacted path segment matched %d, want 0", len(got))
		}
	})
}

func TestStrictMatch_RedactedQueryParamAndPath(t *testing.T) {
	useTestURLRedaction(t)

	t.Run("redacted api_secret and access_token match under KEPLOY_PROVEN", func(t *testing.T) {
		redSec := testRedactURL("my_ga4_sec")
		ga4 := recorded("ga4", "/mp/collect?measurement_id=alpha&api_secret="+redSec,
			map[string]string{"Content-Type": "application/json"}, `{"events":[{"name":"view"}]}`)
		ga4.Noise = redactedNoiseFor(redSec)

		live := sent("/mp/collect?measurement_id=alpha&api_secret=my_ga4_sec",
			map[string]string{"Content-Type": "application/json"}, `{"events":[{"name":"view"}]}`)

		got, diag := strictMatch(t, live, nil, nil, nil, ga4)
		if got == nil || got.Name != "ga4" {
			t.Fatalf("strictMatch missed redacted api_secret: diag=%+v", diag)
		}

		// Wrong secret must fail closed under KEPLOY_PROVEN.
		wrongSec := sent("/mp/collect?measurement_id=alpha&api_secret=wrong_ga4_sec",
			map[string]string{"Content-Type": "application/json"}, `{"events":[{"name":"view"}]}`)
		if got, _ := strictMatch(t, wrongSec, nil, nil, nil, ga4); got != nil {
			t.Fatalf("strictMatch matched wrong api_secret: %s", got.Name)
		}

		// Changing non-redacted sibling query param must still miss.
		wrongID := sent("/mp/collect?measurement_id=beta&api_secret=my_ga4_sec",
			map[string]string{"Content-Type": "application/json"}, `{"events":[{"name":"view"}]}`)
		if got, _ := strictMatch(t, wrongID, nil, nil, nil, ga4); got != nil {
			t.Fatalf("strictMatch matched wrong measurement_id: %s", got.Name)
		}

		// Dropping the redacted query param must still miss.
		dropped := sent("/mp/collect?measurement_id=alpha",
			map[string]string{"Content-Type": "application/json"}, `{"events":[{"name":"view"}]}`)
		if got, _ := strictMatch(t, dropped, nil, nil, nil, ga4); got != nil {
			t.Fatalf("strictMatch matched when redacted query param was dropped: %s", got.Name)
		}
	})

	t.Run("redacted multi-value query param keeps non-redacted member strict under KEPLOY_PROVEN", func(t *testing.T) {
		redSec := testRedactURL("real_secret")
		m := recorded("multi", "/v1/events", map[string]string{"Content-Type": "application/json"}, `{}`)
		m.Spec.HTTPReq.URL = "/v1/events?tag=" + redSec + "&tag=fixed"
		m.Spec.HTTPReq.URLParams = map[string]string{"tag": redSec + ", fixed"}
		m.Noise = redactedNoiseFor(redSec)

		uOK, _ := url.Parse("/v1/events?tag=fixed&tag=real_secret")
		liveOK := &req{method: "POST", url: uOK, header: http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}}, body: []byte(`{}`)}
		if got, diag := strictMatch(t, liveOK, nil, nil, nil, m); got == nil {
			t.Fatalf("strictMatch missed matching multi-value redacted query: diag=%+v", diag)
		}

		uBad, _ := url.Parse("/v1/events?tag=real_secret&tag=other")
		liveBad := &req{method: "POST", url: uBad, header: http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}}, body: []byte(`{}`)}
		if got, _ := strictMatch(t, liveBad, nil, nil, nil, m); got != nil {
			t.Fatalf("strictMatch matched wrong non-redacted member: %s", got.Name)
		}
	})

	t.Run("redacted URL path segment matches under KEPLOY_PROVEN", func(t *testing.T) {
		redTok := testRedactURL("real_path_tok")
		m := recorded("pathseg", "/v1/"+redTok+"/events", map[string]string{"Content-Type": "application/json"}, `{}`)
		m.Noise = redactedNoiseFor(redTok)

		liveOK := sent("/v1/real_path_tok/events", map[string]string{"Content-Type": "application/json"}, `{}`)
		if got, diag := strictMatch(t, liveOK, nil, nil, nil, m); got == nil {
			t.Fatalf("strictMatch missed redacted path segment: diag=%+v", diag)
		}

		liveWrongTok := sent("/v1/other_path_tok/events", map[string]string{"Content-Type": "application/json"}, `{}`)
		if got, _ := strictMatch(t, liveWrongTok, nil, nil, nil, m); got != nil {
			t.Fatalf("strictMatch matched wrong redacted path segment: %s", got.Name)
		}

		liveBad := sent("/v1/real_path_tok/other", map[string]string{"Content-Type": "application/json"}, `{}`)
		if got, _ := strictMatch(t, liveBad, nil, nil, nil, m); got != nil {
			t.Fatalf("strictMatch matched wrong sibling path segment: %s", got.Name)
		}
	})

	t.Run("literal URL strictly outranks earlier redacted URL in strict mode", func(t *testing.T) {
		ct := map[string]string{"Content-Type": "application/json"}
		redList := testRedactURL("list")
		mRedPath := recorded("red-path", "/v1/keys/"+redList, ct, "")
		mRedPath.Spec.HTTPReq.Method = models.Method("GET")
		mRedPath.Noise = redactedNoiseFor(redList)
		mLitPath := recorded("lit-path", "/v1/keys/list", ct, "")
		mLitPath.Spec.HTTPReq.Method = models.Method("GET")

		livePath := sent("/v1/keys/list", ct, "")
		livePath.method = "GET"
		if got, diag := strictMatch(t, livePath, nil, nil, nil, mRedPath, mLitPath); got == nil || got.Name != "lit-path" {
			t.Fatalf("strict path tiering: got=%v diag=%+v, want lit-path", got, diag)
		}

		redCur := testRedactURL("page-two")
		mRedQ := recorded("red-q", "/v1/items?cursor="+redCur, ct, "")
		mRedQ.Spec.HTTPReq.Method = models.Method("GET")
		mRedQ.Noise = redactedNoiseFor(redCur)
		mLitQ := recorded("lit-q", "/v1/items?cursor=page-two", ct, "")
		mLitQ.Spec.HTTPReq.Method = models.Method("GET")

		liveQ := sent("/v1/items?cursor=page-two", ct, "")
		liveQ.method = "GET"
		if got, diag := strictMatch(t, liveQ, nil, nil, nil, mRedQ, mLitQ); got == nil || got.Name != "lit-q" {
			t.Fatalf("strict query tiering: got=%v diag=%+v, want lit-q", got, diag)
		}
	})
}

func TestKeyedDefaultMode_RedactedPathSegmentAndPoolOrder(t *testing.T) {
	useTestURLRedaction(t)
	t.Setenv(provenswitch.Env, "")
	ctx := context.Background()
	h := newHTTP()

	for _, tc := range []struct {
		name        string
		autoDynamic bool
		urlNoise    []string
	}{
		{name: "autoDynamic_off", autoDynamic: false, urlNoise: nil},
		{name: "autoDynamic_on", autoDynamic: true, urlNoise: nil},
		{name: "with_urlNoise", autoDynamic: false, urlNoise: []string{"^/unused$"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			redTok := testRedactURL("real_path_tok")
			m := recorded("red-path", "/v1/"+redTok+"/events", map[string]string{"Content-Type": "application/json"}, `{"k":1}`)
			m.Noise = redactedNoiseFor(redTok)
			db := keyedDB(m)

			live := sent("/v1/real_path_tok/events", map[string]string{"Content-Type": "application/json"}, `{"k":1}`)
			ok, served, diag, err := h.match(ctx, live, db, nil, nil, tc.urlNoise, tc.autoDynamic, false, false, false, false)
			if err != nil {
				t.Fatalf("match error: %v", err)
			}
			if !ok || served == nil || served.Name != "red-path" {
				t.Fatalf("keyed default match failed (%s): ok=%v served=%v diag=%+v", tc.name, ok, served, diag)
			}
		})
	}

	t.Run("later_exact_literal_mock_beats_earlier_redacted_mock_with_same_body", func(t *testing.T) {
		redTok := testRedactURL("real_path_tok")
		first := recorded("first-redacted", "/v1/"+redTok+"/events", map[string]string{"Content-Type": "application/json"}, `{"same":true}`)
		first.Noise = redactedNoiseFor(redTok)
		second := recorded("second-exact", "/v1/real_path_tok/events", map[string]string{"Content-Type": "application/json"}, `{"same":true}`)
		db := keyedDB(first, second)

		live := sent("/v1/real_path_tok/events", map[string]string{"Content-Type": "application/json"}, `{"same":true}`)
		ok, served, diag, err := h.match(ctx, live, db, nil, nil, nil, false, false, false, false, false)
		if err != nil {
			t.Fatalf("match error: %v", err)
		}
		if !ok || served == nil || served.Name != "second-exact" {
			t.Fatalf("literal tier must beat redacted tier: ok=%v served=%v diag=%+v, want second-exact", ok, served, diag)
		}
	})

	t.Run("distinct_redacted_tokens_disambiguate_in_opposite_order", func(t *testing.T) {
		redA := testRedactURL("real_path_tok_a")
		redB := testRedactURL("real_path_tok_b")
		first := recorded("first-redacted", "/v1/"+redA+"/events", map[string]string{"Content-Type": "application/json"}, `{"same":true}`)
		first.Noise = redactedNoiseFor(redA)
		second := recorded("second-redacted", "/v1/"+redB+"/events", map[string]string{"Content-Type": "application/json"}, `{"same":true}`)
		second.Noise = redactedNoiseFor(redB)
		db := keyedDB(first, second)

		// Call token B first -> must get second-redacted, NOT first-redacted!
		liveB := sent("/v1/real_path_tok_b/events", map[string]string{"Content-Type": "application/json"}, `{"same":true}`)
		ok, served, diag, err := h.match(ctx, liveB, db, nil, nil, nil, false, false, false, false, false)
		if err != nil || !ok || served == nil || served.Name != "second-redacted" {
			t.Fatalf("token B: ok=%v served=%v diag=%+v err=%v, want second-redacted", ok, served, diag, err)
		}
		liveA := sent("/v1/real_path_tok_a/events", map[string]string{"Content-Type": "application/json"}, `{"same":true}`)
		ok, served, diag, err = h.match(ctx, liveA, db, nil, nil, nil, false, false, false, false, false)
		if err != nil || !ok || served == nil || served.Name != "first-redacted" {
			t.Fatalf("token A: ok=%v served=%v diag=%+v err=%v, want first-redacted", ok, served, diag, err)
		}
	})

	t.Run("identical_redacted_token_preserves_pool_order", func(t *testing.T) {
		redA := testRedactURL("real_path_tok_a")
		first := recorded("first-redacted", "/v1/"+redA+"/events", map[string]string{"Content-Type": "application/json"}, `{"same":true}`)
		first.Noise = redactedNoiseFor(redA)
		second := recorded("second-redacted", "/v1/"+redA+"/events", map[string]string{"Content-Type": "application/json"}, `{"same":true}`)
		second.Noise = redactedNoiseFor(redA)
		db := keyedDB(first, second)

		live := sent("/v1/real_path_tok_a/events", map[string]string{"Content-Type": "application/json"}, `{"same":true}`)
		ok, served, diag, err := h.match(ctx, live, db, nil, nil, nil, false, false, false, false, false)
		if err != nil || !ok || served == nil || served.Name != "first-redacted" {
			t.Fatalf("pool order violated for identical redacted URL: ok=%v served=%v diag=%+v err=%v, want first-redacted", ok, served, diag, err)
		}
	})
}

func TestRedactedURL_AmbiguousFailsClosedInBothModes(t *testing.T) {
	useTestURLRedaction(t)
	h := newHTTP()
	ct := map[string]string{"Content-Type": "application/json"}
	redA := testRedactURL("alpha")
	redB := testRedactURL("bravo")

	mkPair := func() (*models.Mock, *models.Mock) {
		m1 := recorded("amb-1", "/v1/x?a="+redA+"&b=bravo", ct, "")
		m1.Spec.HTTPReq.Method = models.Method("GET")
		m1.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: `{"from":"1"}`}
		m1.Noise = redactedNoiseFor(redA)

		m2 := recorded("amb-2", "/v1/x?a=alpha&b="+redB, ct, "")
		m2.Spec.HTTPReq.Method = models.Method("GET")
		m2.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: `{"from":"2"}`}
		m2.Noise = redactedNoiseFor(redB)
		return m1, m2
	}

	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			m1, m2 := mkPair()
			db := keyedDB(m1, m2)
			live := sent("/v1/x?a=alpha&b=bravo", ct, "")
			live.method = "GET"
			ok, served, _, err := h.match(context.Background(), live, db, nil, nil, nil, false, false, false, false, false)
			if ok || served != nil || err == nil || !strings.Contains(err.Error(), "ambiguous") {
				t.Fatalf("proven=%q: ok=%v served=%v err=%v; want ambiguous miss error", proven, ok, served, err)
			}
		})
	}
}

func TestRedactedURL_FailClosedOnEmptyLiveValues(t *testing.T) {
	useTestURLRedaction(t)
	h := &HTTP{Logger: zap.NewNop()}
	ctx := context.Background()

	type emptyCase struct {
		name    string
		mock    func() *models.Mock
		liveURL string
	}
	cases := []emptyCase{
		{
			name: "empty_middle_path_segment",
			mock: func() *models.Mock {
				m := recorded("p-mid", "/v1/red_path_tok/events", map[string]string{"Content-Type": "application/json"}, `{}`)
				m.Noise = redactedNoiseFor("red_path_tok")
				return m
			},
			liveURL: "/v1//events",
		},
		{
			name: "empty_trailing_path_segment",
			mock: func() *models.Mock {
				m := recorded("p-end", "/v1/red_path_tok", map[string]string{"Content-Type": "application/json"}, `{}`)
				m.Noise = redactedNoiseFor("red_path_tok")
				return m
			},
			liveURL: "/v1/",
		},
		{
			name: "empty_single_query_value",
			mock: func() *models.Mock {
				m := recorded("q-one", "/mp/collect?measurement_id=G-ABC123&api_secret=red_ga4_sec", map[string]string{"Content-Type": "application/json"}, `{}`)
				m.Noise = redactedNoiseFor("red_ga4_sec")
				return m
			},
			liveURL: "/mp/collect?measurement_id=G-ABC123&api_secret=",
		},
		{
			name: "empty_multi_query_value_with_fixed_sibling",
			mock: func() *models.Mock {
				m := recorded("q-multi", "/v1/events", map[string]string{"Content-Type": "application/json"}, `{}`)
				m.Spec.HTTPReq.URL = "/v1/events?tag=red_secret&tag=fixed"
				m.Spec.HTTPReq.URLParams = map[string]string{"tag": "red_secret, fixed"}
				m.Noise = redactedNoiseFor("red_secret")
				return m
			},
			liveURL: "/v1/events?tag=&tag=fixed",
		},
		{
			name: "empty_multi_query_value_with_empty_sibling",
			mock: func() *models.Mock {
				m := recorded("q-multi-empty", "/v1/events", map[string]string{"Content-Type": "application/json"}, `{}`)
				m.Spec.HTTPReq.URL = "/v1/events?tag=red_secret&tag="
				m.Spec.HTTPReq.URLParams = map[string]string{"tag": "red_secret, "}
				m.Noise = redactedNoiseFor("red_secret")
				return m
			},
			liveURL: "/v1/events?tag=&tag=",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/default", func(t *testing.T) {
			u, err := url.Parse(tc.liveURL)
			if err != nil {
				t.Fatalf("parse %q: %v", tc.liveURL, err)
			}
			live := &req{method: "POST", url: u, header: http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}}, body: []byte(`{}`)}
			got, err := h.SchemaMatch(ctx, live, []*models.Mock{tc.mock()}, nil, nil, false)
			if err != nil {
				t.Fatalf("SchemaMatch error: %v", err)
			}
			if len(got) != 0 {
				t.Fatalf("default mode failed open on empty live value (%s): matched %d", tc.liveURL, len(got))
			}
		})
		t.Run(tc.name+"/strict", func(t *testing.T) {
			u, err := url.Parse(tc.liveURL)
			if err != nil {
				t.Fatalf("parse %q: %v", tc.liveURL, err)
			}
			live := &req{method: "POST", url: u, header: http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}}, body: []byte(`{}`)}
			if got, _ := strictMatch(t, live, nil, nil, nil, tc.mock()); got != nil {
				t.Fatalf("strict mode failed open on empty live value (%s): matched %s", tc.liveURL, got.Name)
			}
		})
	}
}

func TestRedactedURL_AuxiliaryPathsAndMutantGuards(t *testing.T) {
	useTestURLRedaction(t)
	ctx := context.Background()
	h := &HTTP{Logger: zap.NewNop()}

	t.Run("requestKeysIn_uses_learned_key_for_redacted_path_segment", func(t *testing.T) {
		redTok := testRedactURL("real_path_tok")
		m := recorded("red-rk", "/v1/"+redTok+"/events", map[string]string{"Content-Type": "application/json"}, `{}`)
		m.Noise = redactedNoiseFor(redTok)
		liveKeys := RequestKeysOf("POST", "/v1/real_path_tok/events", "", false)
		for _, proven := range []bool{false, true} {
			recKeys := requestKeysIn(m, proven)
			overlap := false
			for _, rk := range recKeys {
				if slices.Contains(liveKeys, rk) {
					overlap = true
					break
				}
			}
			if !overlap {
				t.Fatalf("proven=%v: requestKeysIn(%v) has no overlap with live RequestKeysOf(%v)", proven, recKeys, liveKeys)
			}
		}
	})

	t.Run("SameRecordedQuery_honors_redacted_query_and_rejects_empty_live", func(t *testing.T) {
		redSec := testRedactURL("real_ga4_sec")
		m := recorded("srq", "/mp/collect?measurement_id=G-ABC123&api_secret="+redSec, nil, "")
		m.Noise = redactedNoiseFor(redSec)
		if !SameRecordedQuery(m, nil, url.Values{"measurement_id": {"G-ABC123"}, "api_secret": {"real_ga4_sec"}}) {
			t.Fatal("SameRecordedQuery returned false for matching redacted query param")
		}
		if SameRecordedQuery(m, nil, url.Values{"measurement_id": {"G-ABC123"}, "api_secret": {"wrong_ga4_sec"}}) {
			t.Fatal("SameRecordedQuery failed open on wrong live api_secret")
		}
		if SameRecordedQuery(m, nil, url.Values{"measurement_id": {"G-ABC123"}, "api_secret": {""}}) {
			t.Fatal("SameRecordedQuery failed open on empty live api_secret")
		}
		if SameRecordedQuery(m, nil, url.Values{"measurement_id": {"G-OTHER"}, "api_secret": {"real_ga4_sec"}}) {
			t.Fatal("SameRecordedQuery failed open on non-redacted measurement_id drift")
		}
	})

	t.Run("path_anchored_urlNoise_plus_redacted_segment_matches_in_both_modes", func(t *testing.T) {
		redTok := testRedactURL("real_tok")
		m := recorded("anchored", "/users/55/"+redTok, map[string]string{"Content-Type": "application/json"}, `{}`)
		m.Noise = redactedNoiseFor(redTok)
		urlNoise := []string{"/users/[0-9]+"}
		live := sent("/users/99/real_tok", map[string]string{"Content-Type": "application/json"}, `{}`)

		got, err := h.SchemaMatch(ctx, live, []*models.Mock{m}, nil, urlNoise, false)
		if err != nil || len(got) != 1 {
			t.Fatalf("default mode path-anchored urlNoise + redacted segment: got=%d err=%v, want 1", len(got), err)
		}
		if gotStrict, diag := strictMatch(t, live, nil, nil, urlNoise, m); gotStrict == nil {
			t.Fatalf("strict mode path-anchored urlNoise + redacted segment missed: diag=%+v", diag)
		}
	})

	t.Run("slash_crossing_urlNoise_plus_redacted_segment_in_strict_mode_and_ExactViewVerify", func(t *testing.T) {
		prev := integrations.ExactViewVerify.Swap(true)
		t.Cleanup(func() { integrations.ExactViewVerify.Store(prev) })

		redTok := testRedactURL("real_tok")
		m := recorded("slash-cross", "/a/b1/c1/"+redTok, map[string]string{"Content-Type": "application/json"}, `{}`)
		m.Noise = redactedNoiseFor(redTok)
		urlNoise := []string{"/a/[^/]+/[^/]+"}
		live := sent("/a/b2/c2/real_tok", map[string]string{"Content-Type": "application/json"}, `{}`)

		if gotStrict, diag := strictMatch(t, live, nil, nil, urlNoise, m); gotStrict == nil {
			t.Fatalf("strict mode slash-crossing urlNoise + redacted segment missed: diag=%+v", diag)
		}
		liveEmpty := sent("/a/b2/c2/", map[string]string{"Content-Type": "application/json"}, `{}`)
		if gotStrict, _ := strictMatch(t, liveEmpty, nil, nil, urlNoise, m); gotStrict != nil {
			t.Fatalf("strict mode slash-crossing urlNoise failed open on empty redacted segment")
		}
	})

	t.Run("ClosestOnAnotherRoute_false_when_closest_mock_matches_modulo_redacted_path", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		redTok := testRedactURL("real_path_tok")
		m := recorded("closest-red", "/v1/"+redTok+"/events", map[string]string{"Content-Type": "application/json"}, `{"expected":1}`)
		m.Noise = redactedNoiseFor(redTok)

		reqHTTP, err := http.NewRequest("POST", "http://api.example/v1/real_path_tok/events", nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		reqHTTP.Header.Set("Content-Type", "application/json")
		report := h.buildHTTPMismatchReportRouted(ctx, reqHTTP, []byte(`{"expected":2}`), nil, []*models.Mock{m}, nil, nil, nil, false, &matchDiag{phase: models.MatchPhaseBody})
		if report == nil {
			t.Fatal("buildHTTPMismatchReportRouted returned nil")
		}
		if report.ClosestOnAnotherRoute {
			t.Fatalf("ClosestOnAnotherRoute = true for closest mock on same redacted path route, want false")
		}
	})

	t.Run("pass1_absent_header_fallback_matches_redacted_query_and_path", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		models.RegisterAbsentHeaderNamePolicy(func(name string, _ []string) bool {
			return name == "x-apm-span"
		})
		t.Cleanup(func() { models.RegisterAbsentHeaderNamePolicy(nil) })
		redTok := testRedactURL("real_path_tok")
		redSec := testRedactURL("real_ga4_sec")
		m := recorded("absent-hdr", "/v1/"+redTok+"/events?api_secret="+redSec+"&measurement_id=G-ABC123",
			map[string]string{"Content-Type": "application/json", "X-Apm-Span": "1"}, `{}`)
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.Noise = redactedNoiseFor(redTok, redSec)
		live := sent("/v1/real_path_tok/events?api_secret=real_ga4_sec&measurement_id=G-ABC123",
			map[string]string{"Content-Type": "application/json"}, `{}`)

		db := &stubPass1ToleratorDb{tolerate: true, perTest: []*models.Mock{m}}
		own := func(cand *models.Mock) bool { return cand == m }
		got, excused, err := h.schemaMatchTolerateAbsentHeaders(ctx, live, []*models.Mock{m}, own, db, nil, nil)
		if err != nil {
			t.Fatalf("schemaMatchTolerateAbsentHeaders error: %v", err)
		}
		if len(got) != 1 || got[0].Name != "absent-hdr" {
			t.Fatalf("schemaMatchTolerateAbsentHeaders got=%d excused=%v, want 1 (absent-hdr)", len(got), excused)
		}
	})

	t.Run("sameRoute_excuses_redacted_path_segment_and_rejects_empty_or_non_redacted", func(t *testing.T) {
		redTok := testRedactURL("real_path_tok")
		m := recorded("sr-var", "/v1/"+redTok+"/events", nil, `{}`)
		m.Noise = redactedNoiseFor(redTok)
		rec := reqView{method: "POST", segments: []string{"v1", redTok, "events"}}
		if !sameRoute(reqView{method: "POST", segments: []string{"v1", "real_path_tok", "events"}}, rec, m) {
			t.Fatal("sameRoute returned false for matching redacted path segment")
		}
		if sameRoute(reqView{method: "POST", segments: []string{"v1", "other_path_tok", "events"}}, rec, m) {
			t.Fatal("sameRoute failed open on non-matching live path segment")
		}
		if sameRoute(reqView{method: "POST", segments: []string{"v1", "", "events"}}, rec, m) {
			t.Fatal("sameRoute failed open on empty live path segment")
		}
		if sameRoute(reqView{method: "POST", segments: []string{"v1", "real_path_tok", "other"}}, rec, m) {
			t.Fatal("sameRoute failed open on differing non-redacted tail segment")
		}
		recFixed := reqView{method: "POST", segments: []string{"v1", "fixed", "events"}}
		if sameRoute(reqView{method: "POST", segments: []string{"v1", "changed", "events"}}, recFixed, m) {
			t.Fatal("sameRoute failed open on differing non-redacted middle segment when mock carries noise")
		}
	})
}

func TestRedactedURL_MalformedNoiseFailsClosed(t *testing.T) {
	useTestURLRedaction(t)
	ctx := context.Background()
	h := &HTTP{Logger: zap.NewNop()}
	ct := map[string]string{"Content-Type": "application/json"}

	cases := []struct {
		name  string
		noise []string
	}{
		{"empty_pattern", []string{""}},
		{"dot_star", []string{".*"}},
		{"anchored_dot_star", []string{"^.*$"}},
		{"unanchored_dot", []string{"."}},
		{"unanchored_literal", []string{testRedactURL("live_sec")}},
		{"invalid_regex", []string{"("}},
		{"anchored_empty", []string{"^$"}},
	}

	for _, tc := range cases {
		for _, mode := range []string{"default", "strict"} {
			t.Run(tc.name+"/"+mode+"/query", func(t *testing.T) {
				m := recorded("mal-q", "/mp/collect?measurement_id=G-ABC&api_secret=red_sec", ct, `{}`)
				m.Noise = tc.noise
				live := sent("/mp/collect?measurement_id=G-OTHER&api_secret=red_sec", ct, `{}`)
				if mode == "default" {
					got, err := h.SchemaMatch(ctx, live, []*models.Mock{m}, nil, nil, false)
					if err != nil {
						t.Fatalf("SchemaMatch: %v", err)
					}
					if len(got) != 0 {
						t.Fatalf("noise %q: non-secret measurement_id drift matched in default mode", tc.noise)
					}
				} else {
					if got, _ := strictMatch(t, live, nil, nil, nil, m); got != nil {
						t.Fatalf("noise %q: non-secret measurement_id drift matched in strict mode", tc.noise)
					}
				}
			})
			t.Run(tc.name+"/"+mode+"/path", func(t *testing.T) {
				m := recorded("mal-p", "/v1/alpha/events", ct, `{}`)
				m.Noise = tc.noise
				live := sent("/v1/beta/events", ct, `{}`)
				if mode == "default" {
					got, err := h.SchemaMatch(ctx, live, []*models.Mock{m}, nil, nil, false)
					if err != nil {
						t.Fatalf("SchemaMatch: %v", err)
					}
					if len(got) != 0 {
						t.Fatalf("noise %q: non-secret path segment drift matched in default mode", tc.noise)
					}
				} else {
					if got, _ := strictMatch(t, live, nil, nil, nil, m); got != nil {
						t.Fatalf("noise %q: non-secret path segment drift matched in strict mode", tc.noise)
					}
				}
			})
		}
	}

	// Unanchored literal against the SAME redacted value must NOT excuse it.
	redSec := testRedactURL("live_sec")
	for _, mode := range []string{"default", "strict"} {
		t.Run("unanchored_literal_same_value/"+mode+"/query", func(t *testing.T) {
			m := recorded("unanch-q", "/mp/collect?measurement_id=G-ABC&api_secret="+redSec, ct, `{}`)
			m.Noise = []string{redSec}
			live := sent("/mp/collect?measurement_id=G-ABC&api_secret=live_sec", ct, `{}`)
			if mode == "default" {
				got, err := h.SchemaMatch(ctx, live, []*models.Mock{m}, nil, nil, false)
				if err != nil {
					t.Fatalf("SchemaMatch: %v", err)
				}
				if len(got) != 0 {
					t.Fatalf("unanchored literal Noise excused api_secret in default mode")
				}
			} else {
				if got, _ := strictMatch(t, live, nil, nil, nil, m); got != nil {
					t.Fatalf("unanchored literal Noise excused api_secret in strict mode")
				}
			}
		})
		t.Run("unanchored_literal_same_value/"+mode+"/path", func(t *testing.T) {
			m := recorded("unanch-p", "/v1/"+redSec+"/events", ct, `{}`)
			m.Noise = []string{redSec}
			live := sent("/v1/live_sec/events", ct, `{}`)
			if mode == "default" {
				got, err := h.SchemaMatch(ctx, live, []*models.Mock{m}, nil, nil, false)
				if err != nil {
					t.Fatalf("SchemaMatch: %v", err)
				}
				if len(got) != 0 {
					t.Fatalf("unanchored literal Noise excused path segment in default mode")
				}
			} else {
				if got, _ := strictMatch(t, live, nil, nil, nil, m); got != nil {
					t.Fatalf("unanchored literal Noise excused path segment in strict mode")
				}
			}
		})
	}
}

func TestRedactedURL_SigV4PresignedScopeInDefaultMode(t *testing.T) {
	// Deterministic SigV4-aware redaction: redacts the access key ID and
	// signature while preserving the /date/region/service/aws4_request scope.
	SetURLRedaction(func(site URLRedactionSite, live string) (string, bool) {
		if site.Kind != URLRedactionQueryParam {
			return "", false
		}
		if site.Name == "X-Amz-Credential" {
			if i := strings.IndexByte(live, '/'); i > 0 {
				return "AKIA_RED_KEY_1234" + live[i:], true
			}
			return "", false
		}
		if site.Name == "X-Amz-Signature" {
			return strings.Repeat("a", 64), true
		}
		return "", false
	})
	t.Cleanup(func() { SetURLRedaction(nil) })

	ctx := context.Background()
	h := &HTTP{Logger: zap.NewNop()}
	ct := map[string]string{"Host": "s3.us-east-1.amazonaws.com"}

	recCred := "AKIA_RED_KEY_1234/20130524/us-east-1/s3/aws4_request"
	recSig := strings.Repeat("a", 64)
	recURL := "/bkt/obj?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=" + url.QueryEscape(recCred) +
		"&X-Amz-Date=20130524T000000Z&X-Amz-Expires=86400&X-Amz-SignedHeaders=host&X-Amz-Signature=" + recSig
	m := recorded("s3-red", recURL, ct, "")
	m.Spec.HTTPReq.Method = models.Method("GET")
	m.Noise = redactedNoiseFor(recCred, recSig)

	liveSig := strings.Repeat("b", 64)

	mkLive := func(region, service string) *req {
		u := "/bkt/obj?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=" +
			url.QueryEscape("AKIA_LIVE_KEY_999/20130524/"+region+"/"+service+"/aws4_request") +
			"&X-Amz-Date=20130524T000000Z&X-Amz-Expires=86400&X-Amz-SignedHeaders=host&X-Amz-Signature=" + liveSig
		r := sent(u, ct, "")
		r.method = "GET"
		r.header.Set("Host", "s3.us-east-1.amazonaws.com")
		return r
	}

	// Same region & service re-presign must match in Pass 1 default mode.
	sameScope := mkLive("us-east-1", "s3")
	if got, err := h.SchemaMatch(ctx, sameScope, []*models.Mock{m}, nil, nil, false); err != nil || len(got) != 1 {
		t.Fatalf("same-scope SigV4 pass1: got=%d err=%v, want 1", len(got), err)
	}

	// Wrong region or wrong service must MISS in both Pass 1 AND Pass 2 (autoDynamic=true).
	for _, bad := range []struct {
		name, region, service string
	}{
		{"wrong_region", "eu-west-1", "s3"},
		{"wrong_service", "us-east-1", "sqs"},
	} {
		liveBad := mkLive(bad.region, bad.service)
		for _, pass2 := range []bool{false, true} {
			got, err := h.SchemaMatch(ctx, liveBad, []*models.Mock{m}, nil, nil, pass2)
			if err != nil {
				t.Fatalf("%s pass2=%v SchemaMatch: %v", bad.name, pass2, err)
			}
			if len(got) != 0 {
				t.Fatalf("%s pass2=%v unexpectedly matched redacted SigV4 mock of another scope", bad.name, pass2)
			}
		}
	}
}

func TestRedactedURL_OpenAtStopRearmHold(t *testing.T) {
	useTestURLRedaction(t)
	ct := map[string]string{"Content-Type": "application/json"}
	const liveTok = "bot_live_tok_99"
	redTok := testRedactURL(liveTok)
	const liveSec = "live_sec_val"
	redSec := testRedactURL(liveSec)

	t.Run("redacted_path_open_at_stop_holds_rearm", func(t *testing.T) {
		ans := recorded("ans-watch", "/v1/"+redTok+"/watch?offset=10", ct, "")
		ans.Spec.HTTPReq.Method = models.Method("GET")
		ans.Noise = redactedNoiseFor(redTok)

		open := recorded("open-watch", "/v1/"+redTok+"/watch?offset=11", ct, "")
		open.Spec.HTTPReq.Method = models.Method("GET")
		open.Spec.Fault = &models.Fault{OpenAtStop: true}
		open.Noise = redactedNoiseFor(redTok)

		live := sent("/v1/"+liveTok+"/watch?offset=11", ct, "")
		live.method = "GET"

		if !shouldHoldOpenAtStopRearmFrom(live, []*models.Mock{ans, open}, nil) {
			t.Fatal("shouldHoldOpenAtStopRearmFrom = false, want true on redacted-path rearm watch")
		}

		// Identical answered twin (offset=10) must NOT hold.
		liveOld := sent("/v1/"+liveTok+"/watch?offset=10", ct, "")
		liveOld.method = "GET"
		if shouldHoldOpenAtStopRearmFrom(liveOld, []*models.Mock{ans, open}, nil) {
			t.Fatal("shouldHoldOpenAtStopRearmFrom = true, want false when live matches answered offset=10")
		}
	})

	t.Run("redacted_query_open_at_stop_holds_rearm", func(t *testing.T) {
		ans := recorded("ans-q", "/v1/watch?api_secret="+redSec+"&offset=10", ct, "")
		ans.Spec.HTTPReq.Method = models.Method("GET")
		ans.Noise = redactedNoiseFor(redSec)

		open := recorded("open-q", "/v1/watch?api_secret="+redSec+"&offset=11", ct, "")
		open.Spec.HTTPReq.Method = models.Method("GET")
		open.Spec.Fault = &models.Fault{OpenAtStop: true}
		open.Noise = redactedNoiseFor(redSec)

		live := sent("/v1/watch?api_secret="+liveSec+"&offset=11", ct, "")
		live.method = "GET"
		if !shouldHoldOpenAtStopRearmFrom(live, []*models.Mock{ans, open}, nil) {
			t.Fatal("shouldHoldOpenAtStopRearmFrom = false, want true on redacted-query rearm watch")
		}

		if !nonKeployQueryEqualWithRedacted(live.url.Query(), queryOf(open.Spec.HTTPReq), open.Noise) {
			t.Fatal("nonKeployQueryEqualWithRedacted = false, want true for matching redacted query")
		}
		if nonKeployQueryEqualWithRedacted(url.Values{"api_secret": {""}, "offset": {"11"}}, queryOf(open.Spec.HTTPReq), open.Noise) {
			t.Fatal("nonKeployQueryEqualWithRedacted = true for empty live secret, want false")
		}
	})
}

func TestRedactedURL_LearnExcusedPairRequiresQuotedLiteralsAndNonEmptyLive(t *testing.T) {
	useTestURLRedaction(t)
	qLeafRec := learn.Leaf{Path: "url.query.measurement_id", Noise: "url.query.measurement_id", Type: learn.String, Value: "G-ABC"}
	qLeafLive := learn.Leaf{Path: "url.query.measurement_id", Noise: "url.query.measurement_id", Type: learn.String, Value: "G-OTHER"}
	pLeafRec := learn.Leaf{Path: "url.path.1", Noise: "url.path.1", Type: learn.String, Value: "alpha"}
	pLeafLive := learn.Leaf{Path: "url.path.1", Noise: "url.path.1", Type: learn.String, Value: "beta"}

	for _, badNoise := range [][]string{{".*"}, {""}, {"."}, {"^.*$"}} {
		m := &models.Mock{Noise: badNoise}
		k := (learnNoise{}).known(m).(httpKnown)
		if ok, _ := k.ExcusedPair(qLeafRec, qLeafLive, true, true); ok {
			t.Fatalf("learn ExcusedPair excused url.query with malformed noise %q", badNoise)
		}
		if ok, _ := k.ExcusedPair(pLeafRec, pLeafLive, true, true); ok {
			t.Fatalf("learn ExcusedPair excused url.path with malformed noise %q", badNoise)
		}
	}

	redSec := testRedactURL("live_sec")
	m := &models.Mock{Noise: redactedNoiseFor(redSec)}
	k := (learnNoise{}).known(m).(httpKnown)
	secRec := learn.Leaf{Path: "url.query.api_secret", Noise: "url.query.api_secret", Type: learn.String, Value: redSec}
	secLive := learn.Leaf{Path: "url.query.api_secret", Noise: "url.query.api_secret", Type: learn.String, Value: "live_sec"}
	secWrong := learn.Leaf{Path: "url.query.api_secret", Noise: "url.query.api_secret", Type: learn.String, Value: "wrong_sec"}
	secEmpty := learn.Leaf{Path: "url.query.api_secret", Noise: "url.query.api_secret", Type: learn.String, Value: ""}

	if ok, _ := k.ExcusedPair(secRec, secLive, true, true); !ok {
		t.Fatal("learn ExcusedPair did not excuse callback-verified redacted url.query")
	}
	if ok, _ := k.ExcusedPair(secRec, secWrong, true, true); ok {
		t.Fatal("learn ExcusedPair excused wrong live value on redacted url.query")
	}
	if ok, _ := k.ExcusedPair(secRec, secEmpty, true, true); ok {
		t.Fatal("learn ExcusedPair excused redacted url.query when live value is empty")
	}
	if ok, _ := k.ExcusedPair(secRec, learn.Leaf{}, true, false); ok {
		t.Fatal("learn ExcusedPair excused redacted url.query when live leaf is absent")
	}
}

// Verifies multiset cardinality, urlNoise interaction, empty live segment rejection,
// off-route diff reporting, and literal-before-redacted slot tiering on HTTP/1.1 URLs.
func TestRedactedURL_EdgeGuardsAndTiering(t *testing.T) {
	useTestURLRedaction(t)

	// Multiset cardinality in queryValuesMatchModuloRedacted: duplicate literal values must not collapse to a set.
	redX := testRedactURL("x")
	noiseX := redactedNoiseFor(redX)
	if queryValuesMatchModuloRedacted("tag", []string{redX, "a", "a"}, []string{"a", "x", "y"}, nil, noiseX) {
		t.Fatal("[red(x), a, a] matched [a, x, y] (multiset collapsed to set)")
	}
	if !queryValuesMatchModuloRedacted("tag", []string{redX, "a", "a"}, []string{"a", "a", "x"}, nil, noiseX) {
		t.Fatal("[red(x), a, a] failed to match [a, a, x]")
	}
	if queryValuesMatchModuloRedacted("tag", []string{redX, "a", "a"}, []string{"a", "a", "wrong"}, nil, noiseX) {
		t.Fatal("[red(x), a, a] matched wrong secret [a, a, wrong]")
	}

	// urlNoise masking inside a redacted path segment still matches when aligned raw segment is redacted.
	redTok := testRedactURL("live_tok")
	if !pathMatchesModuloRedacted("/v1/"+redTok+"/events", "/v1/live_tok/events", []string{"kot"}, redactedNoiseFor(redTok), zap.NewNop()) {
		t.Fatal("pathMatchesModuloRedacted failed when urlNoise masked substring inside redacted segment")
	}

	// Empty live trailing segment must not match even when urlNoise rewrites '$'.
	if pathMatchesModuloRedacted("/a/"+redTok, "/a/", []string{"$"}, redactedNoiseFor(redTok), zap.NewNop()) {
		t.Fatal("pathMatchesModuloRedacted matched empty live segment masked by urlNoise '$'")
	}

	// Strict mode must also reject an empty live trailing segment masked by urlNoise '$'.
	ct := map[string]string{"Content-Type": "application/json"}
	mEmpty := recorded("strict-empty-live", "/a/"+redTok, ct, `{}`)
	mEmpty.Noise = redactedNoiseFor(redTok)
	liveEmpty := sent("/a/", ct, `{}`)
	if got, _ := strictMatch(t, liveEmpty, nil, nil, []string{"$"}, mEmpty); got != nil {
		t.Fatal("strictMatch matched empty live segment masked by urlNoise '$'")
	}

	// strictDiffOffRoute honors callback-verified redacted URLs so off-route redacted URLs report only the method diff.
	redSec := testRedactURL("live_sec")
	mOff := recorded("off-route-red", "/v1/"+redTok+"/events?api_secret="+redSec, ct, `{}`)
	mOff.Spec.HTTPReq.Method = models.Method("POST")
	mOff.Noise = redactedNoiseFor(redTok, redSec)
	liveOff := sent("/v1/live_tok/events?api_secret=live_sec", ct, `{}`)
	liveOff.method = "GET"
	diffs, ok := strictDiffOffRoute(context.Background(), liveOff, liveDestination(context.Background(), liveOff), liveOff.url.Path, liveOff.url.Query(), mOff, strictNoise{}, 0)
	if !ok {
		t.Fatal("strictDiffOffRoute returned ok=false")
	}
	for _, f := range diffs {
		if f.diff.Path != "method" {
			t.Fatalf("strictDiffOffRoute reported spurious diff on redacted URL: %+v", f.diff)
		}
	}

	// Literal-URL recordings must outrank earlier redacted-URL recordings in default mode,
	// and 1-redacted-slot recordings must outrank 2-redacted-slot recordings.
	h := &HTTP{Logger: zap.NewNop()}
	redList := testRedactURL("list")
	recRedPath := recorded("rec-red-path", "/v1/keys/"+redList, ct, "")
	recRedPath.Spec.HTTPReq.Method = models.Method("GET")
	recRedPath.Noise = redactedNoiseFor(redList)
	recLitPath := recorded("rec-lit-path", "/v1/keys/list", ct, "")
	recLitPath.Spec.HTTPReq.Method = models.Method("GET")
	liveLitPath := sent("/v1/keys/list", ct, "")
	liveLitPath.method = "GET"
	gotPath, err := h.SchemaMatch(context.Background(), liveLitPath, []*models.Mock{recRedPath, recLitPath}, nil, nil, false)
	if err != nil || len(gotPath) != 2 || gotPath[0].Name != "rec-lit-path" {
		t.Fatalf("HTTP/1.1 path tiering: got=%v err=%v, want rec-lit-path first", gotPath, err)
	}

	redPage := testRedactURL("page-two")
	recRedQ := recorded("rec-red-q", "/v1/items?cursor="+redPage, ct, "")
	recRedQ.Spec.HTTPReq.Method = models.Method("GET")
	recRedQ.Noise = redactedNoiseFor(redPage)
	recLitQ := recorded("rec-lit-q", "/v1/items?cursor=page-two", ct, "")
	recLitQ.Spec.HTTPReq.Method = models.Method("GET")
	liveLitQ := sent("/v1/items?cursor=page-two", ct, "")
	liveLitQ.method = "GET"
	gotQ, err := h.SchemaMatch(context.Background(), liveLitQ, []*models.Mock{recRedQ, recLitQ}, nil, nil, false)
	if err != nil || len(gotQ) != 2 || gotQ[0].Name != "rec-lit-q" {
		t.Fatalf("HTTP/1.1 query tiering: got=%v err=%v, want rec-lit-q first", gotQ, err)
	}

	// 1 redacted slot beats 2 redacted slots in both default and strict mode.
	redOrg := testRedactURL("org1")
	pTwo := recorded("path-2-red", "/v1/"+redOrg+"/keys/"+redList, ct, "")
	pTwo.Spec.HTTPReq.Method = models.Method("GET")
	pTwo.Noise = redactedNoiseFor(redOrg, redList)
	pOne := recorded("path-1-red", "/v1/"+redOrg+"/keys/list", ct, "")
	pOne.Spec.HTTPReq.Method = models.Method("GET")
	pOne.Noise = redactedNoiseFor(redOrg)
	livePartial := sent("/v1/org1/keys/list", ct, "")
	livePartial.method = "GET"
	gotPartial, err := h.SchemaMatch(context.Background(), livePartial, []*models.Mock{pTwo, pOne}, nil, nil, false)
	if err != nil || len(gotPartial) != 2 || gotPartial[0].Name != "path-1-red" {
		t.Fatalf("HTTP/1.1 partial slot tiering default: got=%v err=%v, want path-1-red first", gotPartial, err)
	}
	if gotStrict, diag := strictMatch(t, livePartial, nil, nil, nil, pTwo, pOne); gotStrict == nil || gotStrict.Name != "path-1-red" {
		t.Fatalf("HTTP/1.1 partial slot tiering strict: got=%v diag=%+v, want path-1-red", gotStrict, diag)
	}
}

// Verifies backwards compatibility with unredacted pre-existing recordings and
// replay matching for expanded query params and absolute URLs with userinfo.
func TestRedactedURL_PreExistingUnredactedAndUserinfoCompat(t *testing.T) {
	useTestURLRedaction(t)
	h := &HTTP{Logger: zap.NewNop()}
	ctx := context.Background()
	ct := map[string]string{"Content-Type": "application/json"}

	t.Run("unredacted recording still replays literally and rejects drift", func(t *testing.T) {
		m := recorded("legacy-unredacted", "/mp/collect?measurement_id=G-123&api_secret=plain_sec", ct, `{"ok":1}`)
		liveSame := sent("/mp/collect?measurement_id=G-123&api_secret=plain_sec", ct, `{"ok":1}`)
		liveDiff := sent("/mp/collect?measurement_id=G-123&api_secret=other_sec", ct, `{"ok":1}`)

		got, err := h.SchemaMatch(ctx, liveSame, []*models.Mock{m}, nil, nil, false)
		if err != nil || len(got) != 1 || got[0].Name != "legacy-unredacted" {
			t.Fatalf("PROVEN=0 unredacted literal: got=%v err=%v, want legacy-unredacted", got, err)
		}
		got, err = h.SchemaMatch(ctx, liveDiff, []*models.Mock{m}, nil, nil, false)
		if err != nil || len(got) != 0 {
			t.Fatalf("PROVEN=0 unredacted drift: got=%v err=%v, want 0 matches", got, err)
		}
		if mGot, diag := strictMatch(t, liveSame, nil, nil, nil, m); mGot == nil || mGot.Name != "legacy-unredacted" {
			t.Fatalf("PROVEN=1 unredacted literal missed: diag=%v", diag)
		}
		if mGot, _ := strictMatch(t, liveDiff, nil, nil, nil, m); mGot != nil {
			t.Fatalf("PROVEN=1 unredacted drift matched %s, want nil", mGot.Name)
		}
	})

	t.Run("absolute URL with redacted userinfo and expanded query params replays in both modes", func(t *testing.T) {
		redCSec := testRedactURL("real_csec")
		redXAK := testRedactURL("real_xak")
		redSTS := testRedactURL("real_sts")
		m := recorded("userinfo-abs", "https://svc_user:red_pw_99@api.example/v1/items?client_secret="+redCSec+"&x-api-key="+redXAK+"&X-Amz-Security-Token="+redSTS, ct, `{}`)
		m.Noise = redactedNoiseFor("red_pw_99", redCSec, redXAK, redSTS)

		live := sent("https://svc_user:real_pw_99@api.example/v1/items?client_secret=real_csec&x-api-key=real_xak&X-Amz-Security-Token=real_sts", ct, `{}`)
		got, err := h.SchemaMatch(ctx, live, []*models.Mock{m}, nil, nil, false)
		if err != nil || len(got) != 1 || got[0].Name != "userinfo-abs" {
			t.Fatalf("PROVEN=0 userinfo+expanded params: got=%v err=%v, want userinfo-abs", got, err)
		}
		if mGot, diag := strictMatch(t, live, nil, nil, nil, m); mGot == nil || mGot.Name != "userinfo-abs" {
			t.Fatalf("PROVEN=1 userinfo+expanded params missed: diag=%v", diag)
		}
	})

	t.Run("openAtStopOutranksAnswered_redacted_never_outranks_literal_answered", func(t *testing.T) {
		useTestURLRedaction(t)
		redVal := testRedactURL("live_val")
		ansReq := &models.HTTPReq{
			Method: models.Method("GET"),
			URL:    "http://api.example/v1/watch?api_secret=live_val",
			Header: map[string]string{"Host": "api.example"},
		}
		openReq := &models.HTTPReq{
			Method: models.Method("GET"),
			URL:    "http://api.example/v1/watch?api_secret=" + redVal,
			Header: map[string]string{"Host": "api.example"},
		}
		liveHdr := map[string]string{"host": "api.example"}
		liveQ := url.Values{"api_secret": {"live_val"}}
		if openAtStopOutranksAnswered(liveHdr, liveQ, "", openReq, ansReq, redactedNoiseFor(redVal), nil, nil, nil) {
			t.Fatalf("redacted open-at-stop query param must NOT outrank literal answered query param")
		}
	})

	t.Run("httpKnown_Excused_unredacted_url_leaf_is_false_when_callback_nil", func(t *testing.T) {
		SetURLRedaction(nil)
		t.Cleanup(func() { SetURLRedaction(nil) })
		k := httpKnown{}
		leaf := learn.Leaf{Path: "url.path.0", Value: "items"}
		if exc, _ := k.Excused(leaf); exc {
			t.Fatalf("httpKnown.Excused returned true for unredacted url.path leaf with nil callback and nil Noise")
		}
		qLeaf := learn.Leaf{Path: "url.query.k", Value: "v"}
		if exc, _ := k.Excused(qLeaf); exc {
			t.Fatalf("httpKnown.Excused returned true for unredacted url.query leaf with nil callback and nil Noise")
		}
	})
}
