package http

import (
	"bytes"
	"context"
	"fmt"
	nethttp "net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestOutsideSecondLook_ReleasedOracleProperty200 generates 200 deterministic
// changed outside-of-test requests (varying path, method, query, JSON body
// keys added/removed/renamed/changed, missing required headers, content-type,
// and correlated echoed IDs) and compares selectOutsideRuleASecondLook against
// the released SchemaMatch -> PerformBodyMatch -> correlationMatch oracle.
//
// Invariants:
//   - Whenever the released oracle misses, our second look MUST miss too.
//   - Whenever the released oracle answers and neither (a) login/tenant proof
//     nor (b) known customer value holds, our second look MUST answer too.
//   - Whenever a correlated request field is echoed in the recorded response,
//     the served response MUST render the live value (never the stale recorded ID).
func TestOutsideSecondLook_ReleasedOracleProperty200(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	h := New(zap.NewNop()).(*HTTP)

	makeRec := func(name, method, rawURL string, hdrs map[string]string, body, resp string, corr []models.FieldCorrelation) *models.Mock {
		m := makeHTTPUnitMock(name, method, rawURL, hdrs, body, models.LifetimeSession, t0)
		m.Spec.HTTPResp.Body = resp
		m.Spec.Correlations = corr
		if u, err := url.Parse(rawURL); err == nil && len(u.Query()) > 0 {
			m.Spec.HTTPReq.URLParams = make(map[string]string, len(u.Query()))
			for k, vs := range u.Query() {
				m.Spec.HTTPReq.URLParams[k] = strings.Join(vs, ",")
			}
		}
		return m
	}

	recEvent := makeRec(
		"ev-1", nethttp.MethodPost, "http://api.local/v1/events",
		map[string]string{
			"Host":          "api.local",
			"Content-Type":  "application/json",
			"Authorization": "Bearer opaque-app-tok-111111",
		},
		`{"event":"started","version":"1.4"}`,
		`{"id":"ev-1"}`,
		nil,
	)
	recJob := makeRec(
		"job-1", nethttp.MethodPost, "http://api.local/v1/jobs",
		map[string]string{
			"Host":         "api.local",
			"Content-Type": "application/json",
		},
		`{"request_id":"11111111-1111-4111-8111-111111111111","worker":"w-1"}`,
		`{"request_id":"11111111-1111-4111-8111-111111111111","status":"ok"}`,
		[]models.FieldCorrelation{{
			RequestPath:   "body.request_id",
			ResponsePaths: []string{"body.request_id"},
			RecordedValue: "11111111-1111-4111-8111-111111111111",
		}},
	)
	recConfig := makeRec(
		"cfg-1", nethttp.MethodGet, "http://api.local/v1/config?region=us-east-1",
		map[string]string{
			"Host":      "api.local",
			"X-Api-Key": "opaque-key-999999",
		},
		"",
		`{"ok":true}`,
		nil,
	)

	type propCase struct {
		name         string
		recorded     []*models.Mock
		method       string
		rawURL       string
		headers      map[string]string
		body         string
		wantEchoLive string
	}

	cases := make([]propCase, 0, 200)

	// 1) 40 missing-key / completely-different-body JSON mutations on /v1/events (released PerformBodyMatch misses).
	for i := 0; i < 40; i++ {
		var body string
		switch i % 4 {
		case 0:
			body = fmt.Sprintf(`{"alert":"cache_cold","shard":%d}`, i)
		case 1:
			body = fmt.Sprintf(`{"event":"started","seq":%d}`, i) // missing "version"
		case 2:
			body = fmt.Sprintf(`{"version":"1.%d"}`, i) // missing "event"
		default:
			body = fmt.Sprintf(`{"other_%d":"val_%d"}`, i, i)
		}
		cases = append(cases, propCase{
			name:     fmt.Sprintf("diff_body_keys_%02d", i),
			recorded: []*models.Mock{recEvent},
			method:   nethttp.MethodPost,
			rawURL:   "http://api.local/v1/events",
			headers: map[string]string{
				"Host":          "api.local",
				"Content-Type":  "application/json",
				"Authorization": "Bearer opaque-app-tok-111111",
			},
			body: body,
		})
	}

	// 2) 30 missing required header mutations (Authorization or X-Api-Key omitted -> released SchemaMatch misses).
	for i := 0; i < 30; i++ {
		if i%2 == 0 {
			cases = append(cases, propCase{
				name:     fmt.Sprintf("missing_auth_hdr_%02d", i),
				recorded: []*models.Mock{recEvent},
				method:   nethttp.MethodPost,
				rawURL:   "http://api.local/v1/events",
				headers: map[string]string{
					"Host":         "api.local",
					"Content-Type": "application/json",
				},
				body: fmt.Sprintf(`{"event":"started","version":"2.%d"}`, i),
			})
		} else {
			cases = append(cases, propCase{
				name:     fmt.Sprintf("missing_apikey_hdr_%02d", i),
				recorded: []*models.Mock{recConfig},
				method:   nethttp.MethodGet,
				rawURL:   "http://api.local/v1/config?region=us-east-1",
				headers: map[string]string{
					"Host": "api.local",
				},
			})
		}
	}

	// 3) 30 wrong-path / wrong-method / wrong-content-type / wrong-query-key mutations (released misses).
	for i := 0; i < 30; i++ {
		switch i % 3 {
		case 0:
			cases = append(cases, propCase{
				name:     fmt.Sprintf("wrong_path_%02d", i),
				recorded: []*models.Mock{recEvent},
				method:   nethttp.MethodPost,
				rawURL:   fmt.Sprintf("http://api.local/v1/other%d", i),
				headers: map[string]string{
					"Host":          "api.local",
					"Content-Type":  "application/json",
					"Authorization": "Bearer opaque-app-tok-111111",
				},
				body: `{"event":"started","version":"1.4"}`,
			})
		case 1:
			cases = append(cases, propCase{
				name:     fmt.Sprintf("wrong_content_type_%02d", i),
				recorded: []*models.Mock{recEvent},
				method:   nethttp.MethodPost,
				rawURL:   "http://api.local/v1/events",
				headers: map[string]string{
					"Host":          "api.local",
					"Content-Type":  "text/plain",
					"Authorization": "Bearer opaque-app-tok-111111",
				},
				body: fmt.Sprintf("plain-%d", i),
			})
		default:
			cases = append(cases, propCase{
				name:     fmt.Sprintf("wrong_query_key_%02d", i),
				recorded: []*models.Mock{recConfig},
				method:   nethttp.MethodGet,
				rawURL:   fmt.Sprintf("http://api.local/v1/config?zone=z%d", i),
				headers: map[string]string{
					"Host":      "api.local",
					"X-Api-Key": "opaque-key-999999",
				},
			})
		}
	}

	// 4) 50 valid changed JSON writes (all recorded keys present, extra or changed non-protected field -> released answers, ours must answer).
	for i := 0; i < 50; i++ {
		var body string
		if i%2 == 0 {
			body = fmt.Sprintf(`{"event":"started","version":"2.%d"}`, i)
		} else {
			body = fmt.Sprintf(`{"event":"started","version":"2.%d","build":%d}`, i, 100+i)
		}
		cases = append(cases, propCase{
			name:     fmt.Sprintf("valid_changed_body_%02d", i),
			recorded: []*models.Mock{recEvent},
			method:   nethttp.MethodPost,
			rawURL:   "http://api.local/v1/events",
			headers: map[string]string{
				"Host":          "api.local",
				"Content-Type":  "application/json",
				"Authorization": "Bearer opaque-app-tok-111111",
			},
			body: body,
		})
	}

	// 5) 50 correlated echoed UUID restart writes (released answers with LIVE uuid rendered, never stale recorded uuid).
	for i := 0; i < 50; i++ {
		liveUUID := fmt.Sprintf("22222222-2222-4222-8222-%012d", i+1)
		cases = append(cases, propCase{
			name:     fmt.Sprintf("correlated_echo_restart_%02d", i),
			recorded: []*models.Mock{recJob},
			method:   nethttp.MethodPost,
			rawURL:   "http://api.local/v1/jobs",
			headers: map[string]string{
				"Host":         "api.local",
				"Content-Type": "application/json",
			},
			body:         fmt.Sprintf(`{"request_id":%q,"worker":"w-1"}`, liveUUID),
			wantEchoLive: liveUUID,
		})
	}

	if len(cases) != 200 {
		t.Fatalf("expected 200 property cases, got %d", len(cases))
	}

	releasedOracleAnswers := func(ctx context.Context, in *req, recs []*models.Mock) bool {
		laxCtx := withExactMatching(withOutsideTest(ctx, true), false)
		sm, err := h.SchemaMatch(laxCtx, in, recs, nil, nil, false)
		if err != nil {
			return false
		}
		if len(sm) == 0 {
			sm, err = h.SchemaMatch(laxCtx, in, recs, nil, nil, true)
			if err != nil || len(sm) == 0 {
				return false
			}
		}
		if len(in.body) > 0 && pkg.IsJSON(in.body) && bytes.HasPrefix(bytes.TrimSpace(in.body), []byte("{")) {
			bm, bErr := h.PerformBodyMatch(laxCtx, sm, in.body)
			if bErr != nil || len(bm) == 0 {
				return false
			}
		}
		return true
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, err := url.Parse(tc.rawURL)
			if err != nil {
				t.Fatalf("parse url: %v", err)
			}
			hdr := make(nethttp.Header, len(tc.headers))
			for k, v := range tc.headers {
				hdr.Set(k, v)
			}
			in := &req{
				method: tc.method,
				url:    u,
				header: hdr,
				body:   []byte(tc.body),
			}
			recs := make([]*models.Mock, len(tc.recorded))
			for i, m := range tc.recorded {
				recs[i] = m.ShallowCopy()
			}
			db := &outsideConsumeMockDb{
				mockMemDb: &mockMemDb{
					updateUnFilteredReturn: true,
					deleteFilteredReturn:   true,
				},
				session: recs,
			}
			// Pre-mark the recording as already served in replay (simulating
			// a second call / app restart after start 1 used the recording).
			if st := servedInReplayFor(db); st != nil {
				for _, m := range recs {
					st.recordServedWithDateSig(m.Name, "")
				}
			}
			ctx := context.Background()
			wantHit := releasedOracleAnswers(ctx, in, recs)
			strictN := h.newStrictNoiseFor(ctx, in, nil, nil, nil).withSources(db)
			got := h.selectOutsideRuleASecondLookFromStore(ctx, in, liveDestination(ctx, in), db, strictN, nil, nil, nil, true)

			if !wantHit && got != nil {
				t.Fatalf("oracle MISSED but second look answered %s (body=%q)", got.Name, got.Spec.HTTPResp.Body)
			}
			if wantHit && got == nil {
				t.Fatalf("oracle ANSWERED but second look missed")
			}
			if tc.wantEchoLive != "" && got != nil {
				if !strings.Contains(got.Spec.HTTPResp.Body, tc.wantEchoLive) {
					t.Fatalf("correlated echo response must contain live id %q, got %q", tc.wantEchoLive, got.Spec.HTTPResp.Body)
				}
			}
		})
	}
}
