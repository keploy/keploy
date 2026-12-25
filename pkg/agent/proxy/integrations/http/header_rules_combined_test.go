package http

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	nethttp "net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
)

// serveCombinedWithRewrites drives decodeHTTP end-to-end against any MockMemDb
// (including *absentTestDb for agent_headers) with EnvRewrites attached
// (pod_identity_value and env_name_key).
func serveCombinedWithRewrites(t *testing.T, h *HTTP, db integrations.MockMemDb, opts models.OutgoingOptions, rewrites []models.EnvRewrite, raw string) servedCall {
	t.Helper()
	var mu sync.Mutex
	var reports []*models.MockMismatchReport
	app, proxy := tcpPair(t)
	done := runDecode(t, proxy, func(ctx context.Context) error {
		if len(rewrites) > 0 {
			ctx = models.WithEnvRewrites(ctx, rewrites)
		}
		ctx = models.WithMockMismatchReporter(ctx, func(err error) {
			var withReport interface {
				MismatchReport() *models.MockMismatchReport
			}
			if errors.As(err, &withReport) {
				mu.Lock()
				reports = append(reports, withReport.MismatchReport())
				mu.Unlock()
			}
		})
		return h.decodeHTTP(ctx, []byte(raw), proxy, &models.ConditionalDstCfg{Addr: "127.0.0.1:1"}, db, opts)
	})
	_ = app.SetReadDeadline(time.Now().Add(30 * time.Second))
	resp, err := nethttp.ReadResponse(bufio.NewReader(app), nil)
	if err != nil {
		t.Fatalf("the app got no answer: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	_ = app.Close()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("decodeHTTP did not return once the app closed its connection")
	}
	mu.Lock()
	defer mu.Unlock()
	return servedCall{status: resp.StatusCode, body: string(body), reports: slices.Clone(reports)}
}

func missReports(c servedCall) []*models.MockMismatchReport {
	var out []*models.MockMismatchReport
	for _, r := range c.reports {
		if r.Answer == "" {
			out = append(out, r)
		}
	}
	return out
}

// TestHTTP_CombinedHeaderRulesMatrix_BothModes exercises the unified outgoing
// HTTP/1.1 header excusal precedence (protect list -> agent_headers ->
// pod_identity_value -> env_name_key -> fail) end-to-end through decodeHTTP in
// both KEPLOY_PROVEN unset and KEPLOY_PROVEN=1 modes.
func TestHTTP_CombinedHeaderRulesMatrix_BothModes(t *testing.T) {
	envrewrite.Register(stubOutgoingHeaderExcusalMatcher{}, nil)
	t.Cleanup(func() { envrewrite.Register(nil, nil) })

	rewrites := []models.EnvRewrite{
		{Key: "POD_NAME", Recorded: "pod-rec-val-01", Replayed: "pod-rep-val-02", Kind: models.EnvRewriteKindPod},
		{Key: "APP_HINT", Recorded: "hint-rec-val", Replayed: "", Kind: models.EnvRewriteKindEnv},
		{Key: "ROUTING_CELL", Recorded: "cell-rec-a", Replayed: "cell-rep-b", Kind: models.EnvRewriteKindEnv},
		{Key: "OVERLAP_TAG", Recorded: "overlap-rec-val", Replayed: "", Kind: models.EnvRewriteKindEnv},
		{Key: "AUTH_TOKEN", Recorded: "Bearer tok-rec-secret", Replayed: "Bearer tok-rep-secret", Kind: models.EnvRewriteKindEnv},
		{Key: "AUTH_EMPTY", Recorded: "Bearer tok-emptied-secret", Replayed: "", Kind: models.EnvRewriteKindEnv},
	}

	for _, proven := range []bool{false, true} {
		mode := "proven_off"
		if proven {
			mode = "proven_on"
		}
		t.Run(mode, func(t *testing.T) {
			setProven(t, proven)

			t.Run("agent_headers_alone_propagated_and_hop_minted", func(t *testing.T) {
				h := newHTTP()
				recRaw := "POST /v1/orders HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"X-Agent-Prop: prop-val-1\r\n" +
					"X-Agent-Hop: hop-val-1\r\n" +
					"Content-Length: 13\r\n\r\n" +
					`{"order":"1"}`
				m := recordedAs(t, h, "mock-agent-only", 1, recRaw, jsonAnswer(200, `{"ok":"agent"}`), nil)
				m.Spec.Metadata = map[string]string{
					models.MetadataPropagatedHeaders: "x-agent-prop",
					models.MetadataHopMintedHeaders:  "x-agent-hop",
				}
				db := newAbsentAgentTestDb(
					map[string]string{"x-agent-prop": "prop-val-1"},
					map[string]string{"x-agent-hop": "hop-val-1"},
					nil,
					m,
				)
				liveRaw := "POST /v1/orders HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"Content-Length: 13\r\n\r\n" +
					`{"order":"1"}`

				got := serveCombinedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, liveRaw)
				if got.status != 200 || got.body != `{"ok":"agent"}` {
					t.Fatalf("got status=%d body=%q, want 200 agent", got.status, got.body)
				}
				wantTrail := []string{"x-agent-hop", "x-agent-prop"}
				if !slices.Equal(db.excusedTrail["mock-agent-only"], wantTrail) {
					t.Fatalf("agent_headers excusedTrail = %v, want %v", db.excusedTrail["mock-agent-only"], wantTrail)
				}
				if ans := headerExcusedAnswers(got); len(ans) != 0 {
					t.Fatalf("agent_headers alone must emit zero AnswerHeaderExcused reports, got %+v", ans)
				}
			})

			t.Run("pod_identity_value_alone_substituted_and_emptied", func(t *testing.T) {
				h := newHTTP()
				recRaw := "POST /v1/orders HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"X-Pod-Name: pod-rec-val-01\r\n" +
					"X-App-Hint: hint-rec-val\r\n" +
					"Content-Length: 13\r\n\r\n" +
					`{"order":"2"}`
				m := recordedAs(t, h, "mock-pod-only", 1, recRaw, jsonAnswer(200, `{"ok":"pod"}`), nil)
				db := newAbsentAgentTestDb(nil, nil, nil, m)
				liveRaw := "POST /v1/orders HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"X-Pod-Name: pod-rep-val-02\r\n" +
					"Content-Length: 13\r\n\r\n" +
					`{"order":"2"}`

				got := serveCombinedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, liveRaw)
				if got.status != 200 || got.body != `{"ok":"pod"}` {
					t.Fatalf("got status=%d body=%q, want 200 pod", got.status, got.body)
				}
				if len(db.excusedTrail["mock-pod-only"]) != 0 {
					t.Fatalf("pod_identity_value alone must not populate agent_headers trail, got %v", db.excusedTrail["mock-pod-only"])
				}
				ans := headerExcusedAnswers(got)
				if len(ans) != 1 {
					t.Fatalf("want 1 AnswerHeaderExcused report, got %d (%+v)", len(ans), ans)
				}
				for _, fr := range ans[0].FieldReasons {
					if !strings.Contains(fr.Why, "pod_identity_value") {
						t.Fatalf("expected pod_identity_value in %+v", fr)
					}
				}
				wantDiffers := []string{"header.x-app-hint", "header.x-pod-name"}
				if !slices.Equal(ans[0].Differs, wantDiffers) {
					t.Fatalf("Differs = %v, want %v", ans[0].Differs, wantDiffers)
				}
			})

			t.Run("env_name_key_alone_recorded_only_and_replay_only", func(t *testing.T) {
				h := newHTTP()
				recRaw := "POST /v1/orders HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"X-Meta-Env: meta-rec-only\r\n" +
					"Content-Length: 13\r\n\r\n" +
					`{"order":"3"}`
				m := recordedAs(t, h, "mock-env-only", 1, recRaw, jsonAnswer(200, `{"ok":"env"}`), nil)
				m.Spec.Metadata = map[string]string{"env_header_key": "x-meta-env"}
				db := newAbsentAgentTestDb(nil, nil, nil, m)
				liveRaw := "POST /v1/orders HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"X-Routing-Cell: cell-rep-b\r\n" +
					"Content-Length: 13\r\n\r\n" +
					`{"order":"3"}`

				got := serveCombinedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, liveRaw)
				if got.status != 200 || got.body != `{"ok":"env"}` {
					t.Fatalf("got status=%d body=%q, want 200 env", got.status, got.body)
				}
				if len(db.excusedTrail["mock-env-only"]) != 0 {
					t.Fatalf("env_name_key alone must not populate agent_headers trail, got %v", db.excusedTrail["mock-env-only"])
				}
				ans := headerExcusedAnswers(got)
				if len(ans) != 1 {
					t.Fatalf("want 1 AnswerHeaderExcused report, got %d (%+v)", len(ans), ans)
				}
				for _, fr := range ans[0].FieldReasons {
					if !strings.Contains(fr.Why, "env_name_key") {
						t.Fatalf("expected env_name_key in %+v", fr)
					}
				}
				wantDiffers := []string{"header.x-meta-env", "header.x-routing-cell"}
				if !slices.Equal(ans[0].Differs, wantDiffers) {
					t.Fatalf("Differs = %v, want %v", ans[0].Differs, wantDiffers)
				}
			})

			t.Run("pair_agent_headers_and_pod_identity_value", func(t *testing.T) {
				h := newHTTP()
				recRaw := "POST /v1/orders HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"X-Agent-Prop: prop-pair-1\r\n" +
					"X-Pod-Name: pod-rec-val-01\r\n" +
					"X-App-Hint: hint-rec-val\r\n" +
					"Content-Length: 14\r\n\r\n" +
					`{"order":"p1"}`
				m := recordedAs(t, h, "mock-pair-ap", 1, recRaw, jsonAnswer(200, `{"ok":"ap"}`), nil)
				m.Spec.Metadata = map[string]string{
					models.MetadataPropagatedHeaders: "x-agent-prop",
				}
				db := newAbsentAgentTestDb(map[string]string{"x-agent-prop": "prop-pair-1"}, nil, nil, m)
				liveRaw := "POST /v1/orders HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"X-Pod-Name: pod-rep-val-02\r\n" +
					"Content-Length: 14\r\n\r\n" +
					`{"order":"p1"}`

				got := serveCombinedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, liveRaw)
				if got.status != 200 || got.body != `{"ok":"ap"}` {
					t.Fatalf("got status=%d body=%q, want 200 ap", got.status, got.body)
				}
				if !slices.Equal(db.excusedTrail["mock-pair-ap"], []string{"x-agent-prop"}) {
					t.Fatalf("agent_headers trail = %v, want [x-agent-prop]", db.excusedTrail["mock-pair-ap"])
				}
				ans := headerExcusedAnswers(got)
				if len(ans) != 1 {
					t.Fatalf("want 1 AnswerHeaderExcused report, got %d (%+v)", len(ans), ans)
				}
				wantDiffers := []string{"header.x-app-hint", "header.x-pod-name"}
				if !slices.Equal(ans[0].Differs, wantDiffers) {
					t.Fatalf("Differs = %v, want %v", ans[0].Differs, wantDiffers)
				}
			})

			t.Run("pair_agent_headers_and_env_name_key", func(t *testing.T) {
				h := newHTTP()
				recRaw := "POST /v1/orders HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"X-Agent-Hop: hop-pair-2\r\n" +
					"X-Meta-Env: meta-pair-2\r\n" +
					"Content-Length: 14\r\n\r\n" +
					`{"order":"p2"}`
				m := recordedAs(t, h, "mock-pair-ae", 1, recRaw, jsonAnswer(200, `{"ok":"ae"}`), nil)
				m.Spec.Metadata = map[string]string{
					models.MetadataHopMintedHeaders: "x-agent-hop",
					"env_header_key":                "x-meta-env",
				}
				db := newAbsentAgentTestDb(nil, map[string]string{"x-agent-hop": "hop-pair-2"}, nil, m)
				liveRaw := "POST /v1/orders HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"X-Routing-Cell: cell-rep-b\r\n" +
					"Content-Length: 14\r\n\r\n" +
					`{"order":"p2"}`

				got := serveCombinedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, liveRaw)
				if got.status != 200 || got.body != `{"ok":"ae"}` {
					t.Fatalf("got status=%d body=%q, want 200 ae", got.status, got.body)
				}
				if !slices.Equal(db.excusedTrail["mock-pair-ae"], []string{"x-agent-hop"}) {
					t.Fatalf("agent_headers trail = %v, want [x-agent-hop]", db.excusedTrail["mock-pair-ae"])
				}
				ans := headerExcusedAnswers(got)
				if len(ans) != 1 {
					t.Fatalf("want 1 AnswerHeaderExcused report, got %d (%+v)", len(ans), ans)
				}
				wantDiffers := []string{"header.x-meta-env", "header.x-routing-cell"}
				if !slices.Equal(ans[0].Differs, wantDiffers) {
					t.Fatalf("Differs = %v, want %v", ans[0].Differs, wantDiffers)
				}
			})

			t.Run("pair_pod_identity_value_and_env_name_key", func(t *testing.T) {
				h := newHTTP()
				recRaw := "POST /v1/orders HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"X-Pod-Name: pod-rec-val-01\r\n" +
					"X-App-Hint: hint-rec-val\r\n" +
					"X-Meta-Env: meta-pair-3\r\n" +
					"Content-Length: 14\r\n\r\n" +
					`{"order":"p3"}`
				m := recordedAs(t, h, "mock-pair-pe", 1, recRaw, jsonAnswer(200, `{"ok":"pe"}`), nil)
				m.Spec.Metadata = map[string]string{
					"env_header_key": "x-meta-env",
				}
				db := newAbsentAgentTestDb(nil, nil, nil, m)
				liveRaw := "POST /v1/orders HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"X-Pod-Name: pod-rep-val-02\r\n" +
					"X-Routing-Cell: cell-rep-b\r\n" +
					"Content-Length: 14\r\n\r\n" +
					`{"order":"p3"}`

				got := serveCombinedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, liveRaw)
				if got.status != 200 || got.body != `{"ok":"pe"}` {
					t.Fatalf("got status=%d body=%q, want 200 pe", got.status, got.body)
				}
				if len(db.excusedTrail["mock-pair-pe"]) != 0 {
					t.Fatalf("pod+env pair must not populate agent_headers trail, got %v", db.excusedTrail["mock-pair-pe"])
				}
				ans := headerExcusedAnswers(got)
				if len(ans) != 1 {
					t.Fatalf("want 1 AnswerHeaderExcused report, got %d (%+v)", len(ans), ans)
				}
				wantDiffers := []string{"header.x-app-hint", "header.x-meta-env", "header.x-pod-name", "header.x-routing-cell"}
				if !slices.Equal(ans[0].Differs, wantDiffers) {
					t.Fatalf("Differs = %v, want %v", ans[0].Differs, wantDiffers)
				}
			})

			t.Run("combined_agent_pod_env_on_single_winning_mock", func(t *testing.T) {
				h := newHTTP()
				recRaw := "POST /v1/orders HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"X-Agent-Prop: prop-secret-a\r\n" +
					"X-Pod-Name: pod-rec-val-01\r\n" +
					"X-App-Hint: hint-rec-val\r\n" +
					"X-Meta-Env: meta-secret-c\r\n" +
					"Content-Length: 13\r\n\r\n" +
					`{"order":"4"}`
				m := recordedAs(t, h, "mock-combined", 1, recRaw, jsonAnswer(200, `{"ok":"combined"}`), nil)
				m.Spec.Metadata = map[string]string{
					models.MetadataPropagatedHeaders: "x-agent-prop",
					"env_header_key":                 "x-meta-env",
				}
				db := newAbsentAgentTestDb(
					map[string]string{"x-agent-prop": "prop-secret-a"},
					nil,
					nil,
					m,
				)
				liveRaw := "POST /v1/orders HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"X-Pod-Name: pod-rep-val-02\r\n" +
					"X-Routing-Cell: cell-rep-b\r\n" +
					"Content-Length: 13\r\n\r\n" +
					`{"order":"4"}`

				got := serveCombinedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, liveRaw)
				if got.status != 200 || got.body != `{"ok":"combined"}` {
					t.Fatalf("got status=%d body=%q, want 200 combined", got.status, got.body)
				}
				// agent_headers trail contains ONLY x-agent-prop.
				if !slices.Equal(db.excusedTrail["mock-combined"], []string{"x-agent-prop"}) {
					t.Fatalf("agent_headers trail = %v, want [x-agent-prop]", db.excusedTrail["mock-combined"])
				}
				// pod_identity_value / env_name_key report contains their headers, NEVER x-agent-prop, and NEVER header values.
				ans := headerExcusedAnswers(got)
				if len(ans) != 1 {
					t.Fatalf("want 1 AnswerHeaderExcused report, got %d (%+v)", len(ans), ans)
				}
				wantDiffers := []string{"header.x-app-hint", "header.x-meta-env", "header.x-pod-name", "header.x-routing-cell"}
				if !slices.Equal(ans[0].Differs, wantDiffers) {
					t.Fatalf("Differs = %v, want %v", ans[0].Differs, wantDiffers)
				}
				for _, secret := range []string{"prop-secret-a", "pod-rec-val-01", "pod-rep-val-02", "hint-rec-val", "meta-secret-c", "cell-rep-b"} {
					if strings.Contains(ans[0].Diff, secret) {
						t.Fatalf("header value %q leaked into Diff: %q", secret, ans[0].Diff)
					}
					for _, fr := range ans[0].FieldReasons {
						if strings.Contains(fr.Why, secret) || strings.Contains(fr.Field, secret) {
							t.Fatalf("header value %q leaked into FieldReason: %+v", secret, fr)
						}
					}
				}
			})

			t.Run("overlap_precedence_agent_headers_wins_over_env_rewrite_without_duplication", func(t *testing.T) {
				h := newHTTP()
				// X-Overlap-Tag is claimable by agent_headers (propagated_headers + matching open-test value),
				// pod_identity_value (OVERLAP_TAG emptied env rewrite), AND env_name_key (env_header_key metadata).
				// X-App-Hint is claimable ONLY by pod_identity_value (emptied env rewrite).
				recRaw := "POST /v1/orders HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"X-Overlap-Tag: overlap-rec-val\r\n" +
					"X-App-Hint: hint-rec-val\r\n" +
					"Content-Length: 13\r\n\r\n" +
					`{"order":"5"}`
				m := recordedAs(t, h, "mock-overlap", 1, recRaw, jsonAnswer(200, `{"ok":"overlap"}`), nil)
				m.Spec.Metadata = map[string]string{
					models.MetadataPropagatedHeaders: "x-overlap-tag",
					"env_header_key":                 "x-overlap-tag",
				}
				db := newAbsentAgentTestDb(
					map[string]string{"x-overlap-tag": "overlap-rec-val"},
					nil,
					nil,
					m,
				)
				liveRaw := "POST /v1/orders HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"Content-Length: 13\r\n\r\n" +
					`{"order":"5"}`

				got := serveCombinedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, liveRaw)
				if got.status != 200 || got.body != `{"ok":"overlap"}` {
					t.Fatalf("got status=%d body=%q, want 200 overlap", got.status, got.body)
				}
				// agent_headers MUST win x-overlap-tag.
				if !slices.Equal(db.excusedTrail["mock-overlap"], []string{"x-overlap-tag"}) {
					t.Fatalf("agent_headers trail = %v, want [x-overlap-tag]", db.excusedTrail["mock-overlap"])
				}
				// AnswerHeaderExcused MUST contain ONLY x-app-hint, NEVER duplicating x-overlap-tag.
				ans := headerExcusedAnswers(got)
				if len(ans) != 1 {
					t.Fatalf("want 1 AnswerHeaderExcused report, got %d (%+v)", len(ans), ans)
				}
				if !slices.Equal(ans[0].Differs, []string{"header.x-app-hint"}) {
					t.Fatalf("overlap duplicated agent_headers header in AnswerHeaderExcused: Differs=%v, want [header.x-app-hint]", ans[0].Differs)
				}
			})

			t.Run("overlap_sole_header_agent_headers_wins_and_emits_zero_env_report", func(t *testing.T) {
				h := newHTTP()
				recRaw := "POST /v1/orders HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"X-Overlap-Tag: overlap-rec-val\r\n" +
					"Content-Length: 13\r\n\r\n" +
					`{"order":"6"}`
				m := recordedAs(t, h, "mock-overlap-sole", 1, recRaw, jsonAnswer(200, `{"ok":"sole"}`), nil)
				m.Spec.Metadata = map[string]string{
					models.MetadataPropagatedHeaders: "x-overlap-tag",
					"env_header_key":                 "x-overlap-tag",
				}
				db := newAbsentAgentTestDb(
					map[string]string{"x-overlap-tag": "overlap-rec-val"},
					nil,
					nil,
					m,
				)
				liveRaw := "POST /v1/orders HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"Content-Length: 13\r\n\r\n" +
					`{"order":"6"}`

				got := serveCombinedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, liveRaw)
				if got.status != 200 || got.body != `{"ok":"sole"}` {
					t.Fatalf("got status=%d body=%q, want 200 sole", got.status, got.body)
				}
				if !slices.Equal(db.excusedTrail["mock-overlap-sole"], []string{"x-overlap-tag"}) {
					t.Fatalf("agent_headers trail = %v, want [x-overlap-tag]", db.excusedTrail["mock-overlap-sole"])
				}
				if ans := headerExcusedAnswers(got); len(ans) != 0 {
					t.Fatalf("sole overlap header claimed by agent_headers must emit zero AnswerHeaderExcused reports, got %+v", ans)
				}
			})

			t.Run("protect_list_refuses_protected_headers_even_with_matching_rewrites", func(t *testing.T) {
				protected := []string{
					"Authorization",
					"X-Api-Key",
					"X-Auth-Token",
					"X-Session-Token",
					"X-Client-Secret",
					"Idempotency-Key",
					"Www-Authenticate",
				}
				// DisableAutoHeaderNoise ensures non-proven FlakyHeaders does not
				// ignore Authorization before the protect list is exercised.
				noAutoNoise := models.OutgoingOptions{DisableAutoHeaderNoise: true}

				for _, hdr := range protected {
					if !models.IsProtectedHeader(hdr) {
						t.Fatalf("expected models.IsProtectedHeader to deny %q", hdr)
					}
					lh := strings.ToLower(hdr)
					h := newHTTP()
					recRaw := fmt.Sprintf(
						"POST /v1/orders HTTP/1.1\r\nHost: orders.local\r\nContent-Type: application/json\r\n%s: Bearer tok-emptied-secret\r\nContent-Length: 13\r\n\r\n{\"order\":\"7\"}",
						hdr,
					)
					m := recordedAs(t, h, "mock-prot-"+lh, 1, recRaw, jsonAnswer(200, `{"ok":"auth"}`), nil)
					m.Spec.Metadata = map[string]string{
						models.MetadataPropagatedHeaders: lh,
						"env_header_key":                 lh,
					}
					db := newAbsentAgentTestDb(
						map[string]string{lh: "Bearer tok-emptied-secret"},
						nil,
						[]string{lh},
						m,
					)
					liveMissing := "POST /v1/orders HTTP/1.1\r\n" +
						"Host: orders.local\r\n" +
						"Content-Type: application/json\r\n" +
						"Content-Length: 13\r\n\r\n" +
						`{"order":"7"}`
					got := serveCombinedWithRewrites(t, h, db, noAutoNoise, rewrites, liveMissing)
					if got.status != 502 {
						t.Fatalf("protected missing %q must fail closed with 502, got %d", hdr, got.status)
					}
					if len(db.excusedTrail) != 0 {
						t.Fatalf("protected miss for %q recorded spurious agent_headers trail: %+v", hdr, db.excusedTrail)
					}
					if ans := headerExcusedAnswers(got); len(ans) != 0 {
						t.Fatalf("protected miss for %q emitted spurious AnswerHeaderExcused: %+v", hdr, ans)
					}

					if proven {
						// Under the shared header rule, changed values on non-meaning
						// protected headers rank instead of refusing, while the protect
						// list MUST still block envrewrite.MatchOutgoingHeader from
						// emitting any AnswerHeaderExcused report.
						recChanged := fmt.Sprintf(
							"POST /v1/orders HTTP/1.1\r\nHost: orders.local\r\nContent-Type: application/json\r\n%s: Bearer tok-rec-secret\r\nContent-Length: 13\r\n\r\n{\"order\":\"8\"}",
							hdr,
						)
						m2 := recordedAs(t, h, "mock-prot-val-"+lh, 1, recChanged, jsonAnswer(200, `{"ok":"auth2"}`), nil)
						db2 := newAbsentAgentTestDb(nil, nil, nil, m2)
						liveChanged := fmt.Sprintf(
							"POST /v1/orders HTTP/1.1\r\nHost: orders.local\r\nContent-Type: application/json\r\n%s: Bearer tok-rep-secret\r\nContent-Length: 13\r\n\r\n{\"order\":\"8\"}",
							hdr,
						)
						got2 := serveCombinedWithRewrites(t, h, db2, noAutoNoise, rewrites, liveChanged)
						if got2.status != 200 {
							t.Fatalf("non-meaning protected changed %q should serve 200 under shared header rule, got %d", hdr, got2.status)
						}
						if ans := headerExcusedAnswers(got2); len(ans) != 0 {
							t.Fatalf("protected changed %q must never be excused by envrewrite: %+v", hdr, ans)
						}
					}
				}
			})

			t.Run("unexplained_diff_fails_and_miss_report_excludes_excused_headers", func(t *testing.T) {
				h := newHTTP()
				recRaw := "POST /v1/orders HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"X-Agent-Prop: prop-val-1\r\n" +
					"X-App-Hint: hint-rec-val\r\n" +
					"X-Required-Unexplained: must-be-sent\r\n" +
					"Content-Length: 13\r\n\r\n" +
					`{"order":"9"}`
				m := recordedAs(t, h, "mock-miss", 1, recRaw, jsonAnswer(200, `{"ok":"miss"}`), nil)
				m.Spec.Metadata = map[string]string{
					models.MetadataPropagatedHeaders: "x-agent-prop",
				}
				db := newAbsentAgentTestDb(
					map[string]string{"x-agent-prop": "prop-val-1"},
					nil,
					nil,
					m,
				)
				liveRaw := "POST /v1/orders HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"Content-Length: 13\r\n\r\n" +
					`{"order":"9"}`

				got := serveCombinedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, liveRaw)
				if got.status != 502 {
					t.Fatalf("unexplained missing header must fail with 502, got %d", got.status)
				}
				if len(db.excusedTrail) != 0 {
					t.Fatalf("missed call must record zero agent_headers excusedTrail entries, got %+v", db.excusedTrail)
				}
				if ans := headerExcusedAnswers(got); len(ans) != 0 {
					t.Fatalf("missed call must emit zero AnswerHeaderExcused reports, got %+v", ans)
				}
				misses := missReports(got)
				if len(misses) != 1 {
					t.Fatalf("want 1 miss report, got %d (%+v)", len(misses), misses)
				}
				sawUnexplained := false
				for _, d := range misses[0].FieldDiffs {
					lp := strings.ToLower(d.Path)
					if lp == "header.x-agent-prop" || lp == "header.x-app-hint" {
						t.Fatalf("miss report must exclude excused header %q: %+v", d.Path, misses[0].FieldDiffs)
					}
					if lp == "header.x-required-unexplained" {
						sawUnexplained = true
					}
				}
				if !sawUnexplained {
					t.Fatalf("miss report must explicitly name unexcused missing header, got FieldDiffs=%+v", misses[0].FieldDiffs)
				}

				if proven {
					// Under the shared header rule, extra live-only non-meaning headers
					// rank instead of refusing (with zero excusals), while an extra
					// live-only request-meaning header (X-Amz-Target) must fail closed.
					recClean := "POST /v1/orders HTTP/1.1\r\n" +
						"Host: orders.local\r\n" +
						"Content-Type: application/json\r\n" +
						"Content-Length: 14\r\n\r\n" +
						`{"order":"10"}`
					mExtra := recordedAs(t, h, "mock-extra", 1, recClean, jsonAnswer(200, `{"ok":"extra"}`), nil)
					dbExtra := newAbsentAgentTestDb(nil, nil, nil, mExtra)
					liveExtra := "POST /v1/orders HTTP/1.1\r\n" +
						"Host: orders.local\r\n" +
						"Content-Type: application/json\r\n" +
						"X-Unexpected-Live: mystery\r\n" +
						"Content-Length: 14\r\n\r\n" +
						`{"order":"10"}`
					gotExtra := serveCombinedWithRewrites(t, h, dbExtra, models.OutgoingOptions{}, rewrites, liveExtra)
					if gotExtra.status != 200 {
						t.Fatalf("proven mode extra live non-meaning header should serve 200 under shared header rule, got %d", gotExtra.status)
					}
					if ans := headerExcusedAnswers(gotExtra); len(ans) != 0 {
						t.Fatalf("unmatched extra live header emitted spurious AnswerHeaderExcused: %+v", ans)
					}

					mExtraMeaning := recordedAs(t, h, "mock-extra-meaning", 1, recClean, jsonAnswer(200, `{"ok":"extra"}`), nil)
					dbExtraMeaning := newAbsentAgentTestDb(nil, nil, nil, mExtraMeaning)
					liveExtraMeaning := "POST /v1/orders HTTP/1.1\r\n" +
						"Host: orders.local\r\n" +
						"Content-Type: application/json\r\n" +
						"X-Amz-Target: Orders.Create\r\n" +
						"Content-Length: 14\r\n\r\n" +
						`{"order":"10"}`
					gotExtraMeaning := serveCombinedWithRewrites(t, h, dbExtraMeaning, models.OutgoingOptions{}, rewrites, liveExtraMeaning)
					if gotExtraMeaning.status != 502 {
						t.Fatalf("proven mode unexplained extra live request-meaning header must fail with 502, got %d", gotExtraMeaning.status)
					}
				}
			})

			t.Run("winning_mock_only_rejected_candidate_emits_zero_trails", func(t *testing.T) {
				h := newHTTP()
				rejRaw := "POST /v1/items HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"X-Agent-Prop: prop-val-1\r\n" +
					"X-App-Hint: hint-rec-val\r\n" +
					"Content-Length: 12\r\n\r\n" +
					`{"item":"A"}`
				rejMock := recordedAs(t, h, "mock-rejected", 1, rejRaw, jsonAnswer(200, `{"ok":"rej"}`), nil)
				rejMock.Spec.Metadata = map[string]string{
					models.MetadataPropagatedHeaders: "x-agent-prop",
				}

				cleanRaw := "POST /v1/items HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"Content-Length: 12\r\n\r\n" +
					`{"item":"B"}`
				cleanMock := recordedAs(t, h, "mock-clean", 1, cleanRaw, jsonAnswer(200, `{"ok":"clean"}`), nil)

				db := newAbsentAgentTestDb(
					map[string]string{"x-agent-prop": "prop-val-1"},
					nil,
					nil,
					rejMock,
					cleanMock,
				)

				got := serveCombinedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, cleanRaw)
				if got.status != 200 || got.body != `{"ok":"clean"}` {
					t.Fatalf("got status=%d body=%q, want 200 clean", got.status, got.body)
				}
				if len(db.excusedTrail) != 0 {
					t.Fatalf("rejected candidate leaked agent_headers excusedTrail: %+v", db.excusedTrail)
				}
				if ans := headerExcusedAnswers(got); len(ans) != 0 {
					t.Fatalf("rejected candidate leaked AnswerHeaderExcused: %+v", ans)
				}
			})
		})
	}
}
