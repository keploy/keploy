package http

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
)

// bgEnvTestDb models a store that exposes background mocks through both
// BackgroundCursor (S12Background) and ExactBackground so tests can exercise
// strict background serving (tryExactBackground) in KEPLOY_PROVEN unset and
// session/background serving in KEPLOY_PROVEN=1.
type bgEnvTestDb struct {
	mockMemDb
	bgCursor *mockMemDb
	bgMocks  []*models.Mock
}

func (d *bgEnvTestDb) MockCursorIndex(string, int) int    { return 0 }
func (d *bgEnvTestDb) AdvanceMockCursor(string, int, int) {}
func (d *bgEnvTestDb) BackgroundCursor() (integrations.MockCursor, bool) {
	return d.bgCursor, true
}
func (d *bgEnvTestDb) Background(kind models.Kind) []*models.Mock {
	if kind != models.HTTP {
		return nil
	}
	return d.bgMocks
}
func (d *bgEnvTestDb) SpentBackground(models.Kind) []*models.Mock { return nil }

var (
	_ integrations.BackgroundCursor = (*bgEnvTestDb)(nil)
	_ integrations.ExactBackground  = (*bgEnvTestDb)(nil)
)

func assertNoSecretValues(t *testing.T, r *models.MockMismatchReport, secrets []string) {
	t.Helper()
	for _, secret := range secrets {
		if strings.Contains(r.Diff, secret) {
			t.Fatalf("raw value %q leaked into Diff: %q", secret, r.Diff)
		}
		for _, d := range r.Differs {
			if strings.Contains(d, secret) {
				t.Fatalf("raw value %q leaked into Differs: %q", secret, d)
			}
		}
		for _, fr := range r.FieldReasons {
			if strings.Contains(fr.Field, secret) || strings.Contains(fr.Why, secret) {
				t.Fatalf("raw value %q leaked into FieldReason: %+v", secret, fr)
			}
		}
	}
}

func fieldReasonMap(r *models.MockMismatchReport) map[string]string {
	m := make(map[string]string, len(r.FieldReasons))
	for _, fr := range r.FieldReasons {
		m[fr.Field] = fr.Why
	}
	return m
}

// stubFieldExcusalMatcher extends stubOutgoingHeaderExcusalMatcher with a
// structural JSON MatchJSONBody supporting key-order independence, scalar env
// substitutions, and omitted emptied fields (matching the real enterprise
// RequestMatcher contract).
type stubFieldExcusalMatcher struct {
	stubOutgoingHeaderExcusalMatcher
}

func (s stubFieldExcusalMatcher) MatchJSONBody(recorded, live []byte, rewrites []models.EnvRewrite) bool {
	rv, rok := decodeJSONDoc(recorded)
	lv, lok := decodeJSONDoc(live)
	if !rok || !lok {
		return false
	}
	return s.matchJSONVal(rv, lv, rewrites)
}

func (s stubFieldExcusalMatcher) matchJSONVal(r, l interface{}, rewrites []models.EnvRewrite) bool {
	if jsonKind(r) != jsonKind(l) {
		if l == nil {
			if rs, ok := r.(string); ok {
				_, emp := s.MatchEmptied(rs, rewrites)
				return emp
			}
		}
		return false
	}
	switch rv := r.(type) {
	case map[string]interface{}:
		lv := l.(map[string]interface{})
		for k, rc := range rv {
			lc, inLive := lv[k]
			if !inLive {
				if rs, ok := rc.(string); ok {
					if _, emp := s.MatchEmptied(rs, rewrites); emp {
						continue
					}
				}
				return false
			}
			if !s.matchJSONVal(rc, lc, rewrites) {
				return false
			}
		}
		for k := range lv {
			if _, inRec := rv[k]; !inRec {
				return false
			}
		}
		return true
	case []interface{}:
		lv := l.([]interface{})
		if len(rv) != len(lv) {
			return false
		}
		for i := range rv {
			if !s.matchJSONVal(rv[i], lv[i], rewrites) {
				return false
			}
		}
		return true
	case string:
		ls := l.(string)
		if rv == ls {
			return true
		}
		_, ok := s.MatchValue(rv, ls, rewrites)
		return ok
	default:
		return r == l
	}
}

// TestHTTP_NonHeaderFieldExcusalReporting_BothModes verifies that HTTP/1
// env-rewrite excusals on path, query (substituted and emptied), body (JSON,
// text, form), combined header+path+query+body, and background serves are
// reported ONCE on the winning mock without raw values, and that losing
// candidates never leak excusals, in both KEPLOY_PROVEN unset and =1 modes.
func TestHTTP_NonHeaderFieldExcusalReporting_BothModes(t *testing.T) {
	envrewrite.Register(stubFieldExcusalMatcher{}, nil)
	t.Cleanup(func() { envrewrite.Register(nil, nil) })

	rewrites := []models.EnvRewrite{
		{Key: "POD_NAME", Recorded: "pod-rec-alpha-91", Replayed: "pod-rep-beta-42", Kind: models.EnvRewriteKindPod},
		{Key: "CLOUD_VPC", Recorded: "vpc-rec-west-11", Replayed: "vpc-rep-east-22", Kind: models.EnvRewriteKindEnv},
		{Key: "APP_HINT", Recorded: "hint-rec-empty-33", Replayed: "", Kind: models.EnvRewriteKindEnv},
	}
	secrets := []string{
		"pod-rec-alpha-91", "pod-rep-beta-42",
		"vpc-rec-west-11", "vpc-rep-east-22",
		"hint-rec-empty-33",
	}

	for _, proven := range []bool{false, true} {
		mode := "proven_off"
		if proven {
			mode = "proven_on"
		}
		t.Run(mode, func(t *testing.T) {
			setProven(t, proven)

			t.Run("path_excusal_reported_without_raw_values", func(t *testing.T) {
				h := newHTTP()
				recRaw := "GET /v1/nodes/pod-rec-alpha-91/status HTTP/1.1\r\n" +
					"Host: nodes.local\r\n\r\n"
				winMock := recordedAs(t, h, "mock-path-win", 1, recRaw, jsonAnswer(200, `{"ok":"path"}`), nil)
				db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{winMock}}

				liveRaw := "GET /v1/nodes/pod-rep-beta-42/status HTTP/1.1\r\n" +
					"Host: nodes.local\r\n\r\n"

				got := serveReportedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, liveRaw)
				if got.status != 200 || got.body != `{"ok":"path"}` {
					t.Fatalf("got status=%d body=%q, want 200 path", got.status, got.body)
				}
				ans := headerExcusedAnswers(got)
				if len(ans) != 1 {
					t.Fatalf("got %d excusal reports (%+v), want 1", len(ans), ans)
				}
				r := ans[0]
				if r.ClosestMock != "mock-path-win" {
					t.Fatalf("ClosestMock = %q, want mock-path-win", r.ClosestMock)
				}
				if !slices.Equal(r.Differs, []string{"path"}) {
					t.Fatalf("Differs = %v, want [path]", r.Differs)
				}
				reasons := fieldReasonMap(r)
				if !strings.Contains(reasons["path"], "pod_identity_value") || !strings.Contains(reasons["path"], "POD_NAME") {
					t.Fatalf("path FieldReason = %q, want pod_identity_value + POD_NAME", reasons["path"])
				}
				assertNoSecretValues(t, r, secrets)
			})

			t.Run("query_substituted_and_emptied_excusals_reported", func(t *testing.T) {
				h := newHTTP()
				recRaw := "GET /v1/config?vpc=vpc-rec-west-11&app=hint-rec-empty-33&fixed=ok HTTP/1.1\r\n" +
					"Host: config.local\r\n\r\n"
				winMock := recordedAs(t, h, "mock-query-win", 1, recRaw, jsonAnswer(200, `{"ok":"query"}`), nil)
				db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{winMock}}

				liveRaw := "GET /v1/config?vpc=vpc-rep-east-22&fixed=ok HTTP/1.1\r\n" +
					"Host: config.local\r\n\r\n"

				got := serveReportedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, liveRaw)
				if got.status != 200 || got.body != `{"ok":"query"}` {
					t.Fatalf("got status=%d body=%q, want 200 query", got.status, got.body)
				}
				ans := headerExcusedAnswers(got)
				if len(ans) != 1 {
					t.Fatalf("got %d excusal reports (%+v), want 1", len(ans), ans)
				}
				r := ans[0]
				if r.ClosestMock != "mock-query-win" {
					t.Fatalf("ClosestMock = %q, want mock-query-win", r.ClosestMock)
				}
				if !slices.Equal(r.Differs, []string{"query.app", "query.vpc"}) {
					t.Fatalf("Differs = %v, want [query.app query.vpc]", r.Differs)
				}
				reasons := fieldReasonMap(r)
				if !strings.Contains(reasons["query.app"], "pod_identity_value") || !strings.Contains(reasons["query.app"], "APP_HINT") {
					t.Fatalf("query.app FieldReason = %q, want pod_identity_value + APP_HINT", reasons["query.app"])
				}
				if !strings.Contains(reasons["query.vpc"], "pod_identity_value") || !strings.Contains(reasons["query.vpc"], "CLOUD_VPC") {
					t.Fatalf("query.vpc FieldReason = %q, want pod_identity_value + CLOUD_VPC", reasons["query.vpc"])
				}
				assertNoSecretValues(t, r, secrets)
			})

			t.Run("json_body_excusal_reported", func(t *testing.T) {
				h := newHTTP()
				recBody := `{"host":"pod-rec-alpha-91","op":"sync"}`
				liveBody := `{"host":"pod-rep-beta-42","op":"sync"}`
				recRaw := fmt.Sprintf("POST /v1/sync HTTP/1.1\r\nHost: sync.local\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(recBody), recBody)
				liveRaw := fmt.Sprintf("POST /v1/sync HTTP/1.1\r\nHost: sync.local\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(liveBody), liveBody)

				winMock := recordedAs(t, h, "mock-json-body-win", 1, recRaw, jsonAnswer(200, `{"ok":"json"}`), nil)
				db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{winMock}}

				got := serveReportedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, liveRaw)
				if got.status != 200 || got.body != `{"ok":"json"}` {
					t.Fatalf("got status=%d body=%q, want 200 json", got.status, got.body)
				}
				ans := headerExcusedAnswers(got)
				if len(ans) != 1 {
					t.Fatalf("got %d excusal reports (%+v), want 1", len(ans), ans)
				}
				r := ans[0]
				if r.ClosestMock != "mock-json-body-win" {
					t.Fatalf("ClosestMock = %q, want mock-json-body-win", r.ClosestMock)
				}
				if !slices.Equal(r.Differs, []string{"body"}) {
					t.Fatalf("Differs = %v, want [body]", r.Differs)
				}
				reasons := fieldReasonMap(r)
				if !strings.Contains(reasons["body"], "pod_identity_value") || !strings.Contains(reasons["body"], "POD_NAME") {
					t.Fatalf("body FieldReason = %q, want pod_identity_value + POD_NAME", reasons["body"])
				}
				assertNoSecretValues(t, r, secrets)
			})

			t.Run("text_body_excusal_reported", func(t *testing.T) {
				h := newHTTP()
				recBody := "node=pod-rec-alpha-91"
				liveBody := "node=pod-rep-beta-42"
				recRaw := fmt.Sprintf("POST /v1/heartbeat HTTP/1.1\r\nHost: hb.local\r\nContent-Type: text/plain\r\nContent-Length: %d\r\n\r\n%s", len(recBody), recBody)
				liveRaw := fmt.Sprintf("POST /v1/heartbeat HTTP/1.1\r\nHost: hb.local\r\nContent-Type: text/plain\r\nContent-Length: %d\r\n\r\n%s", len(liveBody), liveBody)

				winMock := recordedAs(t, h, "mock-text-body-win", 1, recRaw, jsonAnswer(200, `{"ok":"text"}`), nil)
				db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{winMock}}

				got := serveReportedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, liveRaw)
				if got.status != 200 || got.body != `{"ok":"text"}` {
					t.Fatalf("got status=%d body=%q, want 200 text", got.status, got.body)
				}
				ans := headerExcusedAnswers(got)
				if len(ans) != 1 {
					t.Fatalf("got %d excusal reports (%+v), want 1", len(ans), ans)
				}
				r := ans[0]
				if !slices.Equal(r.Differs, []string{"body"}) {
					t.Fatalf("Differs = %v, want [body]", r.Differs)
				}
				reasons := fieldReasonMap(r)
				if !strings.Contains(reasons["body"], "pod_identity_value") || !strings.Contains(reasons["body"], "POD_NAME") {
					t.Fatalf("body FieldReason = %q, want pod_identity_value + POD_NAME", reasons["body"])
				}
				assertNoSecretValues(t, r, secrets)
			})

			t.Run("form_body_excusal_reported", func(t *testing.T) {
				h := newHTTP()
				recBody := "host=pod-rec-alpha-91&op=register"
				liveBody := "host=pod-rep-beta-42&op=register"
				recRaw := fmt.Sprintf("POST /v1/register HTTP/1.1\r\nHost: reg.local\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: %d\r\n\r\n%s", len(recBody), recBody)
				liveRaw := fmt.Sprintf("POST /v1/register HTTP/1.1\r\nHost: reg.local\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: %d\r\n\r\n%s", len(liveBody), liveBody)

				winMock := recordedAs(t, h, "mock-form-body-win", 1, recRaw, jsonAnswer(200, `{"ok":"form"}`), nil)
				db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{winMock}}

				got := serveReportedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, liveRaw)
				if got.status != 200 || got.body != `{"ok":"form"}` {
					t.Fatalf("got status=%d body=%q, want 200 form", got.status, got.body)
				}
				ans := headerExcusedAnswers(got)
				if len(ans) != 1 {
					t.Fatalf("got %d excusal reports (%+v), want 1", len(ans), ans)
				}
				r := ans[0]
				if !slices.Equal(r.Differs, []string{"body"}) {
					t.Fatalf("Differs = %v, want [body]", r.Differs)
				}
				reasons := fieldReasonMap(r)
				if !strings.Contains(reasons["body"], "pod_identity_value") || !strings.Contains(reasons["body"], "POD_NAME") {
					t.Fatalf("body FieldReason = %q, want pod_identity_value + POD_NAME", reasons["body"])
				}
				assertNoSecretValues(t, r, secrets)
			})

			t.Run("combined_header_path_query_body_in_single_winning_report", func(t *testing.T) {
				h := newHTTP()
				recBody := `{"vpc":"vpc-rec-west-11","item":"1"}`
				liveBody := `{"vpc":"vpc-rep-east-22","item":"1"}`
				recRaw := fmt.Sprintf(
					"POST /v1/pods/pod-rec-alpha-91/submit?vpc=vpc-rec-west-11&app=hint-rec-empty-33 HTTP/1.1\r\n"+
						"Host: submit.local\r\n"+
						"Content-Type: application/json\r\n"+
						"X-App-Hint: hint-rec-empty-33\r\n"+
						"Content-Length: %d\r\n\r\n%s",
					len(recBody), recBody,
				)
				liveRaw := fmt.Sprintf(
					"POST /v1/pods/pod-rep-beta-42/submit?vpc=vpc-rep-east-22 HTTP/1.1\r\n"+
						"Host: submit.local\r\n"+
						"Content-Type: application/json\r\n"+
						"Content-Length: %d\r\n\r\n%s",
					len(liveBody), liveBody,
				)

				winMock := recordedAs(t, h, "mock-combined", 1, recRaw, jsonAnswer(200, `{"ok":"combined"}`), nil)
				db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{winMock}}

				got := serveReportedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, liveRaw)
				if got.status != 200 || got.body != `{"ok":"combined"}` {
					t.Fatalf("got status=%d body=%q, want 200 combined", got.status, got.body)
				}
				ans := headerExcusedAnswers(got)
				if len(ans) != 1 {
					t.Fatalf("got %d excusal reports (%+v), want 1", len(ans), ans)
				}
				r := ans[0]
				if r.ClosestMock != "mock-combined" {
					t.Fatalf("ClosestMock = %q, want mock-combined", r.ClosestMock)
				}
				wantDiffers := []string{"body", "header.x-app-hint", "path", "query.app", "query.vpc"}
				if !slices.Equal(r.Differs, wantDiffers) {
					t.Fatalf("Differs = %v, want %v", r.Differs, wantDiffers)
				}
				reasons := fieldReasonMap(r)
				if !strings.Contains(reasons["body"], "CLOUD_VPC") ||
					!strings.Contains(reasons["header.x-app-hint"], "APP_HINT") ||
					!strings.Contains(reasons["path"], "POD_NAME") ||
					!strings.Contains(reasons["query.app"], "APP_HINT") ||
					!strings.Contains(reasons["query.vpc"], "CLOUD_VPC") {
					t.Fatalf("unexpected FieldReasons: %+v", r.FieldReasons)
				}
				assertNoSecretValues(t, r, secrets)
			})

			t.Run("losing_candidate_excusals_never_leak", func(t *testing.T) {
				h := newHTTP()
				// Losing candidate matches path + query via env rewrite, but fails on body.
				rejBody := `{"kind":"wrong"}`
				rejRaw := fmt.Sprintf(
					"POST /v1/nodes/pod-rec-alpha-91/work?vpc=vpc-rec-west-11 HTTP/1.1\r\n"+
						"Host: work.local\r\n"+
						"Content-Type: application/json\r\n"+
						"Content-Length: %d\r\n\r\n%s",
					len(rejBody), rejBody,
				)
				rejMock := recordedAs(t, h, "mock-loser", 1, rejRaw, jsonAnswer(200, `{"ok":"loser"}`), nil)

				// Winning mock matches byte-exact (no env rewrite needed).
				exactBody := `{"kind":"right"}`
				exactRaw := fmt.Sprintf(
					"POST /v1/nodes/pod-rep-beta-42/work?vpc=vpc-rep-east-22 HTTP/1.1\r\n"+
						"Host: work.local\r\n"+
						"Content-Type: application/json\r\n"+
						"Content-Length: %d\r\n\r\n%s",
					len(exactBody), exactBody,
				)
				winMock := recordedAs(t, h, "mock-exact-winner", 2, exactRaw, jsonAnswer(200, `{"ok":"exact"}`), nil)

				db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{rejMock, winMock}}
				got := serveReportedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, exactRaw)
				if got.status != 200 || got.body != `{"ok":"exact"}` {
					t.Fatalf("got status=%d body=%q, want 200 exact", got.status, got.body)
				}
				if ans := headerExcusedAnswers(got); len(ans) != 0 {
					t.Fatalf("losing candidate leaked excusal report: %+v", ans)
				}

				// Second case: winning mock needs ONLY body excusal, while losing
				// candidate would have needed path + query excusals. Report must
				// list ONLY "body" from the winner.
				winBodyRec := `{"host":"pod-rec-alpha-91","kind":"right"}`
				winBodyLive := `{"host":"pod-rep-beta-42","kind":"right"}`
				winBodyRecRaw := fmt.Sprintf(
					"POST /v1/nodes/pod-rep-beta-42/work?vpc=vpc-rep-east-22 HTTP/1.1\r\n"+
						"Host: work.local\r\n"+
						"Content-Type: application/json\r\n"+
						"Content-Length: %d\r\n\r\n%s",
					len(winBodyRec), winBodyRec,
				)
				winBodyLiveRaw := fmt.Sprintf(
					"POST /v1/nodes/pod-rep-beta-42/work?vpc=vpc-rep-east-22 HTTP/1.1\r\n"+
						"Host: work.local\r\n"+
						"Content-Type: application/json\r\n"+
						"Content-Length: %d\r\n\r\n%s",
					len(winBodyLive), winBodyLive,
				)
				rejMock2 := recordedAs(t, h, "mock-loser-2", 1, rejRaw, jsonAnswer(200, `{"ok":"loser2"}`), nil)
				winBodyMock := recordedAs(t, h, "mock-body-winner", 2, winBodyRecRaw, jsonAnswer(200, `{"ok":"bodywin"}`), nil)
				db2 := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{rejMock2, winBodyMock}}

				got2 := serveReportedWithRewrites(t, h, db2, models.OutgoingOptions{}, rewrites, winBodyLiveRaw)
				if got2.status != 200 || got2.body != `{"ok":"bodywin"}` {
					t.Fatalf("got status=%d body=%q, want 200 bodywin", got2.status, got2.body)
				}
				ans2 := headerExcusedAnswers(got2)
				if len(ans2) != 1 {
					t.Fatalf("got %d excusal reports (%+v), want 1", len(ans2), ans2)
				}
				if ans2[0].ClosestMock != "mock-body-winner" || !slices.Equal(ans2[0].Differs, []string{"body"}) {
					t.Fatalf("got ClosestMock=%q Differs=%v, want mock-body-winner [body]", ans2[0].ClosestMock, ans2[0].Differs)
				}
				assertNoSecretValues(t, ans2[0], secrets)
			})

			t.Run("background_serve_reports_winning_excusals", func(t *testing.T) {
				h := newHTTP()
				recBody := `{"host":"pod-rec-alpha-91","role":"poller"}`
				liveBody := `{"host":"pod-rep-beta-42","role":"poller"}`
				recRaw := fmt.Sprintf(
					"POST /v1/bg/pod-rec-alpha-91/poll?vpc=vpc-rec-west-11 HTTP/1.1\r\n"+
						"Host: bg.local\r\n"+
						"Content-Type: application/json\r\n"+
						"X-Pod-Name: pod-rec-alpha-91\r\n"+
						"Content-Length: %d\r\n\r\n%s",
					len(recBody), recBody,
				)
				liveRaw := fmt.Sprintf(
					"POST /v1/bg/pod-rep-beta-42/poll?vpc=vpc-rep-east-22 HTTP/1.1\r\n"+
						"Host: bg.local\r\n"+
						"Content-Type: application/json\r\n"+
						"X-Pod-Name: pod-rep-beta-42\r\n"+
						"Content-Length: %d\r\n\r\n%s",
					len(liveBody), liveBody,
				)

				bgMock := recordedAs(t, h, "mock-bg-win", 1, recRaw, jsonAnswer(200, `{"ok":"bg"}`), nil)
				bgMock.TestModeInfo.Lifetime = models.LifetimeSession

				// In proven_off, the per-test/session pool is empty so matchServing
				// falls through to tryExactBackground (setting how.strictBg=true).
				// In proven_on, the background mock lives in the session pool with
				// BackgroundCursor active and is served by strictServe.
				db := &bgEnvTestDb{
					mockMemDb: mockMemDb{updateUnFilteredReturn: true},
					bgCursor:  &mockMemDb{},
					bgMocks:   []*models.Mock{bgMock},
				}
				if proven {
					db.mocks = []*models.Mock{bgMock}
				}

				got := serveCombinedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, liveRaw)
				if got.status != 200 || got.body != `{"ok":"bg"}` {
					t.Fatalf("got status=%d body=%q, want 200 bg", got.status, got.body)
				}
				ans := headerExcusedAnswers(got)
				if len(ans) != 1 {
					t.Fatalf("got %d background excusal reports (%+v), want 1", len(ans), ans)
				}
				r := ans[0]
				if r.ClosestMock != "mock-bg-win" {
					t.Fatalf("ClosestMock = %q, want mock-bg-win", r.ClosestMock)
				}
				wantDiffers := []string{"body", "header.x-pod-name", "path", "query.vpc"}
				if !slices.Equal(r.Differs, wantDiffers) {
					t.Fatalf("Differs = %v, want %v", r.Differs, wantDiffers)
				}
				assertNoSecretValues(t, r, secrets)
			})

			t.Run("emptied_json_body_field_reported", func(t *testing.T) {
				h := newHTTP()
				recBody := `{"hint":"hint-rec-empty-33","op":"sync"}`
				liveBody := `{"op":"sync"}`
				recRaw := fmt.Sprintf("POST /v1/sync HTTP/1.1\r\nHost: sync.local\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(recBody), recBody)
				liveRaw := fmt.Sprintf("POST /v1/sync HTTP/1.1\r\nHost: sync.local\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(liveBody), liveBody)

				winMock := recordedAs(t, h, "mock-json-emptied", 1, recRaw, jsonAnswer(200, `{"ok":"emptied-json"}`), nil)
				db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{winMock}}

				got := serveReportedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, liveRaw)
				if got.status != 200 || got.body != `{"ok":"emptied-json"}` {
					t.Fatalf("got status=%d body=%q, want 200 emptied-json", got.status, got.body)
				}
				ans := headerExcusedAnswers(got)
				if len(ans) != 1 {
					t.Fatalf("got %d excusal reports (%+v), want 1", len(ans), ans)
				}
				r := ans[0]
				if !slices.Equal(r.Differs, []string{"body"}) {
					t.Fatalf("Differs = %v, want [body]", r.Differs)
				}
				reasons := fieldReasonMap(r)
				if !strings.Contains(reasons["body"], "recorded value emptied on replay (APP_HINT)") {
					t.Fatalf("body FieldReason = %q, want recorded value emptied on replay (APP_HINT)", reasons["body"])
				}
				assertNoSecretValues(t, r, secrets)
			})

			t.Run("emptied_form_body_field_reported_in_strict", func(t *testing.T) {
				if !proven {
					return
				}
				h := newHTTP()
				recBody := "hint=hint-rec-empty-33&op=register"
				liveBody := "op=register"
				recRaw := fmt.Sprintf("POST /v1/register HTTP/1.1\r\nHost: reg.local\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: %d\r\n\r\n%s", len(recBody), recBody)
				liveRaw := fmt.Sprintf("POST /v1/register HTTP/1.1\r\nHost: reg.local\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: %d\r\n\r\n%s", len(liveBody), liveBody)

				winMock := recordedAs(t, h, "mock-form-emptied", 1, recRaw, jsonAnswer(200, `{"ok":"emptied-form"}`), nil)
				db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{winMock}}

				got := serveReportedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, liveRaw)
				if got.status != 200 || got.body != `{"ok":"emptied-form"}` {
					t.Fatalf("got status=%d body=%q, want 200 emptied-form", got.status, got.body)
				}
				ans := headerExcusedAnswers(got)
				if len(ans) != 1 {
					t.Fatalf("got %d excusal reports (%+v), want 1", len(ans), ans)
				}
				r := ans[0]
				if !slices.Equal(r.Differs, []string{"body"}) {
					t.Fatalf("Differs = %v, want [body]", r.Differs)
				}
				reasons := fieldReasonMap(r)
				if !strings.Contains(reasons["body"], "recorded value emptied on replay (APP_HINT)") {
					t.Fatalf("body FieldReason = %q, want recorded value emptied on replay (APP_HINT)", reasons["body"])
				}
				assertNoSecretValues(t, r, secrets)
			})

			t.Run("mixed_substituted_and_emptied_json_body_reports_both_reasons", func(t *testing.T) {
				h := newHTTP()
				recBody := `{"hint":"hint-rec-empty-33","host":"pod-rec-alpha-91","op":"sync"}`
				liveBody := `{"host":"pod-rep-beta-42","op":"sync"}`
				recRaw := fmt.Sprintf("POST /v1/sync HTTP/1.1\r\nHost: sync.local\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(recBody), recBody)
				liveRaw := fmt.Sprintf("POST /v1/sync HTTP/1.1\r\nHost: sync.local\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(liveBody), liveBody)

				winMock := recordedAs(t, h, "mock-json-mixed", 1, recRaw, jsonAnswer(200, `{"ok":"mixed"}`), nil)
				db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{winMock}}

				got := serveReportedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, liveRaw)
				if got.status != 200 || got.body != `{"ok":"mixed"}` {
					t.Fatalf("got status=%d body=%q, want 200 mixed", got.status, got.body)
				}
				ans := headerExcusedAnswers(got)
				if len(ans) != 1 {
					t.Fatalf("got %d excusal reports (%+v), want 1", len(ans), ans)
				}
				r := ans[0]
				if !slices.Equal(r.Differs, []string{"body"}) {
					t.Fatalf("Differs = %v, want [body]", r.Differs)
				}
				reasons := fieldReasonMap(r)
				if !strings.Contains(reasons["body"], "substituted by POD_NAME") ||
					!strings.Contains(reasons["body"], "recorded value emptied on replay (APP_HINT)") {
					t.Fatalf("body FieldReason = %q, want both substituted by POD_NAME and recorded value emptied on replay (APP_HINT)", reasons["body"])
				}
				assertNoSecretValues(t, r, secrets)
			})

			t.Run("multivalued_query_param_excused_by_env_rewrite_in_lax", func(t *testing.T) {
				if proven {
					return
				}
				h := newHTTP()
				// Recorded and live carry the multi-valued param in opposite
				// order so the whole-string MatchValue shortcut does not match
				// and the sorted member-wise loop must report query.tag.
				recRaw := "GET /v1/items?tag=z-fixed&tag=pod-rec-alpha-91 HTTP/1.1\r\n" +
					"Host: items.local\r\n\r\n"
				liveRaw := "GET /v1/items?tag=pod-rep-beta-42&tag=z-fixed HTTP/1.1\r\n" +
					"Host: items.local\r\n\r\n"

				winMock := recordedAs(t, h, "mock-mv-query", 1, recRaw, jsonAnswer(200, `{"ok":"mv-query"}`), nil)
				db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{winMock}}

				got := serveReportedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, liveRaw)
				if got.status != 200 || got.body != `{"ok":"mv-query"}` {
					t.Fatalf("got status=%d body=%q, want 200 mv-query", got.status, got.body)
				}
				ans := headerExcusedAnswers(got)
				if len(ans) != 1 {
					t.Fatalf("got %d excusal reports (%+v), want 1", len(ans), ans)
				}
				r := ans[0]
				if !slices.Equal(r.Differs, []string{"query.tag"}) {
					t.Fatalf("Differs = %v, want [query.tag]", r.Differs)
				}
				reasons := fieldReasonMap(r)
				if !strings.Contains(reasons["query.tag"], "POD_NAME") {
					t.Fatalf("query.tag FieldReason = %q, want POD_NAME", reasons["query.tag"])
				}
				assertNoSecretValues(t, r, secrets)
			})

			t.Run("semantically_identical_reordered_json_body_not_falsely_reported", func(t *testing.T) {
				h := newHTTP()
				recBody := `{"a":1,"b":2}`
				liveBody := `{"b":2,"a":1}`
				recRaw := fmt.Sprintf("POST /v1/order HTTP/1.1\r\nHost: order.local\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(recBody), recBody)
				liveRaw := fmt.Sprintf("POST /v1/order HTTP/1.1\r\nHost: order.local\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(liveBody), liveBody)

				winMock := recordedAs(t, h, "mock-reordered-json", 1, recRaw, jsonAnswer(200, `{"ok":"reordered"}`), nil)
				db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{winMock}}

				got := serveReportedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, liveRaw)
				if got.status != 200 || got.body != `{"ok":"reordered"}` {
					t.Fatalf("got status=%d body=%q, want 200 reordered", got.status, got.body)
				}
				if ans := headerExcusedAnswers(got); len(ans) != 0 {
					t.Fatalf("semantically identical reordered JSON MUST NOT be attributed to env rewrites, got %+v", ans)
				}
			})

			t.Run("path_excused_by_url_noise_not_attributed_to_env_rewrite", func(t *testing.T) {
				h := newHTTP()
				recRaw := "GET /v1/nodes/pod-rec-alpha-91/status HTTP/1.1\r\n" +
					"Host: nodes.local\r\n\r\n"
				liveRaw := "GET /v1/nodes/pod-rep-beta-42/status HTTP/1.1\r\n" +
					"Host: nodes.local\r\n\r\n"

				winMock := recordedAs(t, h, "mock-url-noise-path", 1, recRaw, jsonAnswer(200, `{"ok":"url-noise"}`), nil)
				db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{winMock}}
				opts := models.OutgoingOptions{
					NoiseConfig: map[string]map[string][]string{
						"url": {`pod-(rec|rep)-[a-z]+-[0-9]+`: nil},
					},
				}

				got := serveReportedWithRewrites(t, h, db, opts, rewrites, liveRaw)
				if got.status != 200 || got.body != `{"ok":"url-noise"}` {
					t.Fatalf("got status=%d body=%q, want 200 url-noise", got.status, got.body)
				}
				if ans := headerExcusedAnswers(got); len(ans) != 0 {
					t.Fatalf("path already excused by URL noise MUST NOT be attributed to env rewrites, got %+v", ans)
				}
			})
		})
	}
}
