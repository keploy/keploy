package http

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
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

func TestSchemaMatch_RedactedQueryParamAndPath(t *testing.T) {
	h := &HTTP{Logger: zap.NewNop()}
	ctx := context.Background()

	t.Run("short redacted api_secret matches in Pass 1 default mode", func(t *testing.T) {
		m := recorded("ga4", "/mp/collect?measurement_id=G-ABC123&api_secret=red_ga4_sec",
			map[string]string{"Content-Type": "application/json"}, `{"events":[{"name":"view"}]}`)
		m.Noise = redactedNoiseFor("red_ga4_sec")

		live := sent("/mp/collect?measurement_id=G-ABC123&api_secret=my_ga4_sec",
			map[string]string{"Content-Type": "application/json"}, `{"events":[{"name":"view"}]}`)

		got, err := h.SchemaMatch(ctx, live, []*models.Mock{m}, nil, nil, false)
		if err != nil {
			t.Fatalf("SchemaMatch error: %v", err)
		}
		if len(got) != 1 || got[0].Name != "ga4" {
			t.Fatalf("got %d matches, want 1 (ga4)", len(got))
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
		m := recorded("multi", "/v1/events", map[string]string{"Content-Type": "application/json"}, `{}`)
		m.Spec.HTTPReq.URL = "/v1/events?tag=red_secret&tag=fixed"
		m.Spec.HTTPReq.URLParams = map[string]string{"tag": "red_secret, fixed"}
		m.Noise = redactedNoiseFor("red_secret")

		uOK, _ := url.Parse("/v1/events?tag=real_secret&tag=fixed")
		liveOK := &req{method: "POST", url: uOK, header: http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}}, body: []byte(`{}`)}
		got, err := h.SchemaMatch(ctx, liveOK, []*models.Mock{m}, nil, nil, false)
		if err != nil {
			t.Fatalf("SchemaMatch error: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("matching multi-value query got %d, want 1", len(got))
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
		m := recorded("pathseg", "/v1/red_path_tok/events", map[string]string{"Content-Type": "application/json"}, `{}`)
		m.Noise = redactedNoiseFor("red_path_tok")

		liveOK := sent("/v1/real_path_tok/events", map[string]string{"Content-Type": "application/json"}, `{}`)
		got, err := h.SchemaMatch(ctx, liveOK, []*models.Mock{m}, nil, nil, false)
		if err != nil {
			t.Fatalf("SchemaMatch error: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("redacted path segment got %d, want 1", len(got))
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
	t.Run("redacted api_secret and access_token match under KEPLOY_PROVEN", func(t *testing.T) {
		ga4 := recorded("ga4", "/mp/collect?measurement_id=G-ABC123&api_secret=red_ga4_sec",
			map[string]string{"Content-Type": "application/json"}, `{"events":[{"name":"view"}]}`)
		ga4.Noise = redactedNoiseFor("red_ga4_sec")

		live := sent("/mp/collect?measurement_id=G-ABC123&api_secret=my_ga4_sec",
			map[string]string{"Content-Type": "application/json"}, `{"events":[{"name":"view"}]}`)

		got, diag := strictMatch(t, live, nil, nil, nil, ga4)
		if got == nil || got.Name != "ga4" {
			t.Fatalf("strictMatch missed redacted api_secret: diag=%+v", diag)
		}

		// Changing non-redacted sibling query param must still miss.
		wrongID := sent("/mp/collect?measurement_id=G-DIFF&api_secret=my_ga4_sec",
			map[string]string{"Content-Type": "application/json"}, `{"events":[{"name":"view"}]}`)
		if got, _ := strictMatch(t, wrongID, nil, nil, nil, ga4); got != nil {
			t.Fatalf("strictMatch matched wrong measurement_id: %s", got.Name)
		}

		// Dropping the redacted query param must still miss.
		dropped := sent("/mp/collect?measurement_id=G-ABC123",
			map[string]string{"Content-Type": "application/json"}, `{"events":[{"name":"view"}]}`)
		if got, _ := strictMatch(t, dropped, nil, nil, nil, ga4); got != nil {
			t.Fatalf("strictMatch matched when redacted query param was dropped: %s", got.Name)
		}
	})

	t.Run("redacted multi-value query param keeps non-redacted member strict under KEPLOY_PROVEN", func(t *testing.T) {
		m := recorded("multi", "/v1/events", map[string]string{"Content-Type": "application/json"}, `{}`)
		m.Spec.HTTPReq.URL = "/v1/events?tag=red_secret&tag=fixed"
		m.Spec.HTTPReq.URLParams = map[string]string{"tag": "red_secret, fixed"}
		m.Noise = redactedNoiseFor("red_secret")

		uOK, _ := url.Parse("/v1/events?tag=real_secret&tag=fixed")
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
		m := recorded("pathseg", "/v1/red_path_tok/events", map[string]string{"Content-Type": "application/json"}, `{}`)
		m.Noise = redactedNoiseFor("red_path_tok")

		liveOK := sent("/v1/real_path_tok/events", map[string]string{"Content-Type": "application/json"}, `{}`)
		if got, diag := strictMatch(t, liveOK, nil, nil, nil, m); got == nil {
			t.Fatalf("strictMatch missed redacted path segment: diag=%+v", diag)
		}

		liveBad := sent("/v1/real_path_tok/other", map[string]string{"Content-Type": "application/json"}, `{}`)
		if got, _ := strictMatch(t, liveBad, nil, nil, nil, m); got != nil {
			t.Fatalf("strictMatch matched wrong sibling path segment: %s", got.Name)
		}
	})
}

func TestKeyedDefaultMode_RedactedPathSegmentAndPoolOrder(t *testing.T) {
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
			m := recorded("red-path", "/v1/red_path_tok/events", map[string]string{"Content-Type": "application/json"}, `{"k":1}`)
			m.Noise = redactedNoiseFor("red_path_tok")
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

	t.Run("earlier_redacted_mock_not_preempted_by_later_exact_mock_with_same_body", func(t *testing.T) {
		first := recorded("first-redacted", "/v1/red_path_tok/events", map[string]string{"Content-Type": "application/json"}, `{"same":true}`)
		first.Noise = redactedNoiseFor("red_path_tok")
		second := recorded("second-exact", "/v1/real_path_tok/events", map[string]string{"Content-Type": "application/json"}, `{"same":true}`)
		db := keyedDB(first, second)

		live := sent("/v1/real_path_tok/events", map[string]string{"Content-Type": "application/json"}, `{"same":true}`)
		ok, served, diag, err := h.match(ctx, live, db, nil, nil, nil, false, false, false, false, false)
		if err != nil {
			t.Fatalf("match error: %v", err)
		}
		if !ok || served == nil || served.Name != "first-redacted" {
			t.Fatalf("pool order violated: ok=%v served=%v diag=%+v, want first-redacted", ok, served, diag)
		}
	})
}

func TestRedactedURL_FailClosedOnEmptyLiveValues(t *testing.T) {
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
	ctx := context.Background()
	h := &HTTP{Logger: zap.NewNop()}

	t.Run("requestKeysIn_uses_learned_key_for_redacted_path_segment", func(t *testing.T) {
		m := recorded("red-rk", "/v1/red_path_tok/events", map[string]string{"Content-Type": "application/json"}, `{}`)
		m.Noise = redactedNoiseFor("red_path_tok")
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
		m := recorded("srq", "/mp/collect?measurement_id=G-ABC123&api_secret=red_ga4_sec", nil, "")
		m.Noise = redactedNoiseFor("red_ga4_sec")
		if !SameRecordedQuery(m, nil, url.Values{"measurement_id": {"G-ABC123"}, "api_secret": {"real_ga4_sec"}}) {
			t.Fatal("SameRecordedQuery returned false for matching redacted query param")
		}
		if SameRecordedQuery(m, nil, url.Values{"measurement_id": {"G-ABC123"}, "api_secret": {""}}) {
			t.Fatal("SameRecordedQuery failed open on empty live api_secret")
		}
		if SameRecordedQuery(m, nil, url.Values{"measurement_id": {"G-OTHER"}, "api_secret": {"real_ga4_sec"}}) {
			t.Fatal("SameRecordedQuery failed open on non-redacted measurement_id drift")
		}
	})

	t.Run("path_anchored_urlNoise_plus_redacted_segment_matches_in_both_modes", func(t *testing.T) {
		m := recorded("anchored", "/users/55/red_tok", map[string]string{"Content-Type": "application/json"}, `{}`)
		m.Noise = redactedNoiseFor("red_tok")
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

		m := recorded("slash-cross", "/a/b1/c1/red_tok", map[string]string{"Content-Type": "application/json"}, `{}`)
		m.Noise = redactedNoiseFor("red_tok")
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
		m := recorded("closest-red", "/v1/red_path_tok/events", map[string]string{"Content-Type": "application/json"}, `{"expected":1}`)
		m.Noise = redactedNoiseFor("red_path_tok")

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
		m := recorded("absent-hdr", "/v1/red_path_tok/events?api_secret=red_ga4_sec&measurement_id=G-ABC123",
			map[string]string{"Content-Type": "application/json", "X-Apm-Span": "1"}, `{}`)
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.Noise = redactedNoiseFor("red_path_tok", "red_ga4_sec")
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
		m := recorded("sr-var", "/v1/red_path_tok/events", nil, `{}`)
		m.Noise = redactedNoiseFor("red_path_tok")
		rec := reqView{method: "POST", segments: []string{"v1", "red_path_tok", "events"}}
		if !sameRoute(reqView{method: "POST", segments: []string{"v1", "real_path_tok", "events"}}, rec, m) {
			t.Fatal("sameRoute returned false for matching redacted path segment")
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
		{"unanchored_literal", []string{"red_sec"}},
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
}
