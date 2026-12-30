package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func makeHTTPRespMock(name, method, host, path string, headers map[string]string, reqBody, respBody string, meta map[string]string, lifetime models.Lifetime, t0 time.Time) *models.Mock {
	hdrCopy := make(map[string]string, len(headers)+2)
	hdrCopy["Host"] = host
	if reqBody != "" {
		hdrCopy["Content-Type"] = "application/json"
	}
	for k, v := range headers {
		hdrCopy[k] = v
	}
	metaCopy := map[string]string{"type": models.HTTPClient}
	for k, v := range meta {
		metaCopy[k] = v
	}
	mk := &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: metaCopy,
			HTTPReq: &models.HTTPReq{
				Method: models.Method(method),
				URL:    "http://" + host + path,
				Header: hdrCopy,
				Body:   reqBody,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header: map[string]string{
					"Content-Type":   "application/json",
					"Content-Length": fmt.Sprintf("%d", len(respBody)),
				},
				Body: respBody,
			},
			ReqTimestampMock: t0,
			ResTimestampMock: t0.Add(time.Millisecond),
		},
	}
	mk.TestModeInfo.Lifetime = lifetime
	mk.TestModeInfo.LifetimeDerived = true
	return mk
}

// TestPass1AbsentHeaderFallback_LifecycleAndWrappers verifies:
//   - default OFF;
//   - enabled only when KEPLOY_PROVEN="" and a test window is active;
//   - cleared on CloseActiveTestWindow, staging clear, next-test-without-flag,
//     and ResetForReplaySession;
//   - forwarded through scopedMockDb and heldScope (failing closed when moved);
//   - explicit Worker/Startup set is isolated from unnamed session mocks.
func TestPass1AbsentHeaderFallback_LifecycleAndWrappers(t *testing.T) {
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)

	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)

			if mm.TolerateAbsentHeaderKeys() {
				t.Fatal("default TolerateAbsentHeaderKeys() = true, want false")
			}

			// Flag set without an active test window MUST stay false.
			mm.SetOpenTestAbsentHeaderRules("test-1", nil, nil, nil, nil, true)
			if mm.TolerateAbsentHeaderKeys() {
				t.Fatal("TolerateAbsentHeaderKeys() = true with no open test window, want false")
			}

			mk := makeHTTPRespMock("m-1", "GET", "api.local", "/v1/items", map[string]string{"X-Apm-Span": "1"}, "", `{"v":1}`, nil, models.LifetimePerTest, t0)
			mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
			mm.SetOpenTestAbsentHeaderRules("test-1", nil, nil, nil, nil, true)

			wantActive := proven == ""
			if got := mm.TolerateAbsentHeaderKeys(); got != wantActive {
				t.Fatalf("TolerateAbsentHeaderKeys() = %v, want %v", got, wantActive)
			}

			// scopedMockDb forwards both TolerateAbsentHeaderKeys and IsExplicitWorkerOrStartup.
			mm.SetExplicitWorkerStartupMocks([]string{"worker-1", "startup-1"})
			scoped := &scopedMockDb{MockMemDb: mm}
			if got := scoped.TolerateAbsentHeaderKeys(); got != wantActive {
				t.Fatalf("scopedMockDb.TolerateAbsentHeaderKeys() = %v, want %v", got, wantActive)
			}
			if !scoped.IsExplicitWorkerOrStartup("worker-1") || !scoped.IsExplicitWorkerOrStartup("startup-1") {
				t.Fatal("scopedMockDb did not forward IsExplicitWorkerOrStartup for explicit names")
			}
			if scoped.IsExplicitWorkerOrStartup("unnamed-session") {
				t.Fatal("scopedMockDb admitted unnamed session mock as explicit worker/startup")
			}

			// heldScope forwards while staging matches and fails closed once staging moves.
			call := mm.MarkCallRound()
			heldDb, _ := mm.HoldToRound(call)
			if got := integrations.TolerateAbsentHeaderKeysFor(heldDb); got != wantActive {
				t.Fatalf("heldScope.TolerateAbsentHeaderKeys() = %v, want %v", got, wantActive)
			}
			if !integrations.IsExplicitWorkerOrStartupFor(heldDb, "worker-1") {
				t.Fatal("heldScope did not forward IsExplicitWorkerOrStartup")
			}
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Second))
			mm.SetOpenTestAbsentHeaderRules("test-after-stage", nil, nil, nil, nil, true)
			if integrations.TolerateAbsentHeaderKeysFor(heldDb) {
				t.Fatal("heldScope.TolerateAbsentHeaderKeys() must fail closed after staging moves")
			}
			if integrations.IsExplicitWorkerOrStartupFor(heldDb, "worker-1") {
				t.Fatal("heldScope.IsExplicitWorkerOrStartup() must fail closed after staging moves")
			}

			// CloseActiveTestWindow clears TolerateAbsentHeaderKeys.
			mm.CloseActiveTestWindow()
			if mm.TolerateAbsentHeaderKeys() {
				t.Fatal("CloseActiveTestWindow did not clear TolerateAbsentHeaderKeys")
			}

			// Re-open with flag, then clear via staging/pool clear.
			mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
			mm.SetOpenTestAbsentHeaderRules("test-2", nil, nil, nil, nil, true)
			mm.SetOpenTestAbsentHeaderRules("", nil, nil, nil, nil, false)
			if mm.TolerateAbsentHeaderKeys() {
				t.Fatal("staging/pool clear did not clear TolerateAbsentHeaderKeys")
			}

			// Re-open with flag, then open next test WITHOUT flag -> cleared.
			mm.SetOpenTestAbsentHeaderRules("test-3", nil, nil, nil, nil, true)
			mm.SetOpenTestAbsentHeaderNames("test-4", nil, nil, nil, nil)
			if mm.TolerateAbsentHeaderKeys() {
				t.Fatal("opening next test without flag did not clear TolerateAbsentHeaderKeys")
			}

			// ResetForReplaySession clears both flag and explicit worker/startup names.
			mm.SetOpenTestAbsentHeaderRules("test-5", nil, nil, nil, nil, true)
			mm.ResetForReplaySession()
			if mm.TolerateAbsentHeaderKeys() {
				t.Fatal("ResetForReplaySession did not clear TolerateAbsentHeaderKeys")
			}
			if mm.IsExplicitWorkerOrStartup("worker-1") {
				t.Fatal("ResetForReplaySession did not clear explicit worker/startup names")
			}
		})
	}
}

// TestPass1AbsentHeaderFallback_EndToEndInvariants verifies all Pass-1 guarded
// absent-header-key fallback matching, restriction, selection, ambiguity,
// reporting, and noise-learning invariants end-to-end through Proxy +
// MockManager + HTTP decodeHTTP.
func TestPass1AbsentHeaderFallback_EndToEndInvariants(t *testing.T) {
	installTestAbsentHeaderNamePolicy(t, allowNonProtectedExceptAccessKey)
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	opts := models.OutgoingOptions{DisableAutoHeaderNoise: true}

	// Strict-first cascade MUST remain byte-identical whenever strict
	// matching finds >= 1 survivor (even a session mock!).
	t.Run("strict_first_wins_over_lenient", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		p := startedDrainProxy(t, 10)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		p.setMockManager(mm)
		t.Cleanup(func() { p.setMockManager(nil) })

		perTestMissingHdr := makeHTTPRespMock("m-pertest-lenient", "GET", "api.local", "/v1/data", map[string]string{"X-Apm-Span": "1"}, "", `{"from":"lenient"}`, nil, models.LifetimePerTest, t0)
		strictSession := makeHTTPRespMock("m-session-strict", "GET", "api.local", "/v1/data", nil, "", `{"from":"strict"}`, map[string]string{"type": "config"}, models.LifetimeSession, t0.Add(time.Millisecond))
		mm.SetMocksWithWindow([]*models.Mock{perTestMissingHdr}, []*models.Mock{strictSession}, t0.Add(-time.Second), t0.Add(time.Second))
		mm.SetOpenTestAbsentHeaderRules("test-strict-first", nil, nil, nil, nil, true)
		p.ContinueTestErrorCapture()

		req := "GET /v1/data HTTP/1.1\r\nHost: api.local\r\n\r\n"
		code, body := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, req)
		if code != http.StatusOK || body != `{"from":"strict"}` {
			t.Fatalf("strict survivor must win over lenient candidate: code=%d body=%q", code, body)
		}
		if errs, _ := p.GetMockErrors(context.Background()); len(errs) != 0 {
			t.Fatalf("strict match must emit zero AnswerHeaderAbsentTolerated reports, got %+v", errs)
		}
		if drained := mm.DrainExcusedAbsentHeaderNames("test-strict-first"); len(drained) != 0 {
			t.Fatalf("strict match must record zero pass1_tolerated excusals, got %+v", drained)
		}

		// Also exercise configured body-noise strict matching (body differs on
		// noise-configured field id; strict survivor must win over lenient).
		perTestBody := makeHTTPRespMock("m-pertest-body-lenient", "POST", "api.local", "/v1/submit", map[string]string{"X-Apm-Span": "1"}, `{"id":"live","kind":"ok"}`, `{"from":"lenient"}`, nil, models.LifetimePerTest, t0)
		strictBody := makeHTTPRespMock("m-session-body-strict", "POST", "api.local", "/v1/submit", nil, `{"id":"rec","kind":"ok"}`, `{"from":"strict"}`, map[string]string{"type": "config"}, models.LifetimeSession, t0.Add(time.Millisecond))
		mm.SetMocksWithWindow([]*models.Mock{perTestBody}, []*models.Mock{strictBody}, t0.Add(-time.Second), t0.Add(time.Second))
		mm.SetOpenTestAbsentHeaderRules("test-strict-first-lax", nil, nil, nil, nil, true)
		p.ContinueTestErrorCapture()

		liveBody := `{"id":"live","kind":"ok"}`
		reqLax := fmt.Sprintf("POST /v1/submit HTTP/1.1\r\nHost: api.local\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(liveBody), liveBody)
		noiseOpts := opts
		noiseOpts.NoiseConfig = map[string]map[string][]string{"requestbody": {"id": nil}}
		codeLax, bodyLax := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, noiseOpts, reqLax)
		if codeLax != http.StatusOK || bodyLax != `{"from":"strict"}` {
			t.Fatalf("laxPasses strict survivor must win over lenient candidate: code=%d body=%q", codeLax, bodyLax)
		}
		if errs, _ := p.GetMockErrors(context.Background()); len(errs) != 0 {
			t.Fatalf("laxPasses strict match must emit zero AnswerHeaderAbsentTolerated reports, got %+v", errs)
		}
	})

	// Lenient tier NEVER combines with autoURLDynamic AND NEVER reaches
	// fuzzy Levenshtein-body selection (both JSON multi-candidate and non-JSON).
	t.Run("never_combines_with_autoURLDynamic_or_fuzzy", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")

		t.Run("blocks_autoURLDynamic", func(t *testing.T) {
			p := startedDrainProxy(t, 10)
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			p.setMockManager(mm)
			t.Cleanup(func() { p.setMockManager(nil) })

			mk := makeHTTPRespMock("m-dyn", "GET", "api.local", "/v1/users/12345", map[string]string{"X-Apm-Span": "1"}, "", `{"user":12345}`, nil, models.LifetimePerTest, t0)
			mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
			mm.SetOpenTestAbsentHeaderRules("test-no-dyn", nil, nil, nil, nil, true)
			p.ContinueTestErrorCapture()

			// Different numeric ID segment + missing header -> MUST MISS even with autoURLDynamic ON.
			req := "GET /v1/users/99999 HTTP/1.1\r\nHost: api.local\r\n\r\n"
			code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, req)
			if code != http.StatusBadGateway {
				t.Fatalf("lenient tier combined with autoURLDynamic: got status %d, want 502", code)
			}
		})

		t.Run("blocks_fuzzy_json_selection", func(t *testing.T) {
			p := startedDrainProxy(t, 10)
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			p.setMockManager(mm)
			t.Cleanup(func() { p.setMockManager(nil) })

			mk1 := makeHTTPRespMock("m-f1", "POST", "api.local", "/v1/orders", map[string]string{"X-Apm-Span": "1"}, `{"id":1,"note":"alpha"}`, `{"ok":1}`, nil, models.LifetimePerTest, t0)
			mk2 := makeHTTPRespMock("m-f2", "POST", "api.local", "/v1/orders", map[string]string{"X-Apm-Span": "2"}, `{"id":2,"note":"bravo"}`, `{"ok":2}`, nil, models.LifetimePerTest, t0.Add(time.Millisecond))
			mm.SetMocksWithWindow([]*models.Mock{mk1, mk2}, nil, t0.Add(-time.Second), t0.Add(time.Second))
			mm.SetOpenTestAbsentHeaderRules("test-no-fuzzy", nil, nil, nil, nil, true)
			p.ContinueTestErrorCapture()

			liveBody := `{"id":999,"note":"bravo"}`
			req := fmt.Sprintf("POST /v1/orders HTTP/1.1\r\nHost: api.local\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(liveBody), liveBody)
			code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, req)
			if code != http.StatusBadGateway {
				t.Fatalf("lenient tier reached fuzzy JSON body selection: got status %d, want 502", code)
			}
		})

		t.Run("blocks_fuzzy_non_json_selection", func(t *testing.T) {
			p := startedDrainProxy(t, 10)
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			p.setMockManager(mm)
			t.Cleanup(func() { p.setMockManager(nil) })

			mk := makeHTTPRespMock("m-txt", "POST", "api.local", "/v1/raw", map[string]string{"X-Apm-Span": "1", "Content-Type": "text/plain"}, "hello world", `{"ok":1}`, nil, models.LifetimePerTest, t0)
			mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
			mm.SetOpenTestAbsentHeaderRules("test-no-raw", nil, nil, nil, nil, true)
			p.ContinueTestErrorCapture()

			req := "POST /v1/raw HTTP/1.1\r\nHost: api.local\r\nContent-Type: text/plain\r\nContent-Length: 11\r\n\r\ngoodbye all"
			code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, req)
			if code != http.StatusBadGateway {
				t.Fatalf("lenient tier reached fuzzy non-JSON body selection: got status %d, want 502", code)
			}
		})
	})

	// Presence-discriminator deny list MUST refuse lenient excusal.
	t.Run("presence_discriminator_deny_list_refused", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		for _, hdr := range []string{
			"Prefer",
			"api-version",
			"X-Api-Version",
			"X-Ms-Continuation",
			"X-Tenant-Id",
			"X-Http-Method-Override",
			"Foo-Continuation",
			"X-Tenant-Foo",
		} {
			t.Run(hdr, func(t *testing.T) {
				p := startedDrainProxy(t, 10)
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				p.setMockManager(mm)
				t.Cleanup(func() { p.setMockManager(nil) })

				mk := makeHTTPRespMock("m-disc", "GET", "api.local", "/v1/items", map[string]string{hdr: "val-1"}, "", `{"ok":true}`, nil, models.LifetimePerTest, t0)
				mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
				mm.SetOpenTestAbsentHeaderRules("test-discrim", nil, nil, nil, nil, true)
				p.ContinueTestErrorCapture()

				req := "GET /v1/items HTTP/1.1\r\nHost: api.local\r\n\r\n"
				code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, req)
				if code != http.StatusBadGateway {
					t.Fatalf("discriminator header %q was tolerated in Pass-1 fallback: status=%d, want 502", hdr, code)
				}
			})
		}
	})

	// Protected headers, Rule 1 refusals, and envrewrite-recognised headers
	// MUST NEVER be excused in the lenient tier.
	t.Run("protected_rule1_and_envrewrite_refusals_final", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")

		for _, hdr := range []string{"Authorization", "Cookie", "X-Api-Key", "X-Amz-Target", "Grpc-Status", "Grpc-Trace-Bin"} {
			t.Run("protected_"+hdr, func(t *testing.T) {
				p := startedDrainProxy(t, 10)
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				p.setMockManager(mm)
				t.Cleanup(func() { p.setMockManager(nil) })

				mk := makeHTTPRespMock("m-prot", "GET", "api.local", "/v1/secret", map[string]string{hdr: "secret-val"}, "", `{"ok":true}`, nil, models.LifetimePerTest, t0)
				mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
				mm.SetOpenTestAbsentHeaderRules("test-prot", nil, nil, nil, nil, true)
				p.ContinueTestErrorCapture()

				req := "GET /v1/secret HTTP/1.1\r\nHost: api.local\r\n\r\n"
				code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, req)
				if code != http.StatusBadGateway {
					t.Fatalf("protected header %q was tolerated in Pass-1 fallback: status=%d, want 502", hdr, code)
				}
			})
		}

		t.Run("rule1_refusal_final", func(t *testing.T) {
			p := startedDrainProxy(t, 10)
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			p.setMockManager(mm)
			t.Cleanup(func() { p.setMockManager(nil) })

			mk := makeHTTPRespMock("m-r1", "GET", "api.local", "/v1/prop", map[string]string{"X-Prop-Trace": "rec-val"}, "", `{"ok":true}`, map[string]string{models.MetadataPropagatedHeaders: "x-prop-trace"}, models.LifetimePerTest, t0)
			mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
			// Mismatched propagated value -> Rule 1 returns AbsentVerdictRefused.
			mm.SetOpenTestAbsentHeaderRules("test-prop-refusal", map[string]string{"x-prop-trace": "different-val"}, nil, nil, nil, true)
			p.ContinueTestErrorCapture()

			req := "GET /v1/prop HTTP/1.1\r\nHost: api.local\r\n\r\n"
			code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, req)
			if code != http.StatusBadGateway {
				t.Fatalf("Rule 1 refusal was overridden by Pass-1 fallback: status=%d, want 502", code)
			}
		})

		t.Run("envrewrite_recognised_final", func(t *testing.T) {
			envrewrite.Register(permissiveOutgoingHeaderMatcher{}, nil)
			t.Cleanup(func() { envrewrite.Register(nil, nil) })

			p := startedDrainProxy(t, 10)
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			p.setMockManager(mm)
			t.Cleanup(func() { p.setMockManager(nil) })

			mk := makeHTTPRespMock("m-env", "GET", "api.local", "/v1/env", map[string]string{"X-Pod-Name": "pod-rec-01"}, "", `{"ok":true}`, nil, models.LifetimePerTest, t0)
			mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
			mm.SetOpenTestAbsentHeaderRules("test-envrewrite", nil, nil, nil, nil, true)
			p.ContinueTestErrorCapture()

			ctx := models.WithEnvRewrites(context.Background(), []models.EnvRewrite{
				{Key: "POD_NAME", Recorded: "pod-rec-01", Replayed: "pod-rep-02", Kind: models.EnvRewriteKindPod},
			})
			req := "GET /v1/env HTTP/1.1\r\nHost: api.local\r\n\r\n"
			code, _ := r3SendVia(t, ctx, httpint.New(zap.NewNop()), p, mm, opts, req)
			if code != http.StatusBadGateway {
				t.Fatalf("envrewrite-recognised header was overridden by Pass-1 fallback: status=%d, want 502", code)
			}
		})
	})

	// Candidate pool restriction:
	//   - unnamed LifetimeSession / LifetimeConnection mocks MUST be refused;
	//   - out-of-window per-test mocks (beyond OSS's 100us edge allowance) MUST be refused;
	//   - explicitly named Mapping.Worker / Mapping.Startup mocks MUST be admitted.
	t.Run("candidate_pool_restriction", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")

		t.Run("refuses_unnamed_session_and_connection_mocks", func(t *testing.T) {
			p := startedDrainProxy(t, 10)
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			p.setMockManager(mm)
			t.Cleanup(func() { p.setMockManager(nil) })

			sess := makeHTTPRespMock("m-sess-unnamed", "GET", "api.local", "/v1/sess", map[string]string{"X-Apm-Span": "1"}, "", `{"ok":1}`, map[string]string{"type": "config"}, models.LifetimeSession, t0)
			conn := makeHTTPRespMock("m-conn-unnamed", "GET", "api.local", "/v1/conn", map[string]string{"X-Apm-Span": "1"}, "", `{"ok":2}`, map[string]string{"type": "connection", "connID": "c1"}, models.LifetimeConnection, t0)
			mm.SetMocksWithWindow(nil, []*models.Mock{sess, conn}, t0.Add(-time.Second), t0.Add(time.Second))
			mm.SetOpenTestAbsentHeaderRules("test-sess-refused", nil, nil, nil, nil, true)
			p.ContinueTestErrorCapture()

			for _, path := range []string{"/v1/sess", "/v1/conn"} {
				req := "GET " + path + " HTTP/1.1\r\nHost: api.local\r\n\r\n"
				code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, req)
				if code != http.StatusBadGateway {
					t.Fatalf("unnamed session/connection mock on %s was admitted to Pass-1 fallback: status=%d, want 502", path, code)
				}
			}
		})

		t.Run("respects_oss_window_with_zero_new_tolerance", func(t *testing.T) {
			p := startedDrainProxy(t, 10)
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			p.setMockManager(mm)
			t.Cleanup(func() { p.setMockManager(nil) })

			wStart := t0
			wEnd := t0.Add(50 * time.Millisecond)
			mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-w", Start: wStart, End: wEnd}})
			// 5ms past wEnd -> well outside OSS's 100us MockWindowEdgeSkew.
			outOfWindow := makeHTTPRespMock("m-out", "GET", "api.local", "/v1/win", map[string]string{"X-Apm-Span": "1"}, "", `{"ok":true}`, nil, models.LifetimePerTest, wEnd.Add(5*time.Millisecond))
			mm.SetMocksWithWindow([]*models.Mock{outOfWindow}, nil, wStart, wEnd)
			mm.SetOpenTestAbsentHeaderRules("test-w", nil, nil, nil, nil, true)
			p.ContinueTestErrorCapture()

			req := "GET /v1/win HTTP/1.1\r\nHost: api.local\r\n\r\n"
			code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, req)
			if code != http.StatusBadGateway {
				t.Fatalf("out-of-window mock was admitted to Pass-1 fallback: status=%d, want 502", code)
			}
		})

		t.Run("admits_explicit_worker_or_startup_mock", func(t *testing.T) {
			p := startedDrainProxy(t, 10)
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			p.setMockManager(mm)
			t.Cleanup(func() { p.setMockManager(nil) })

			worker := makeHTTPRespMock("m-worker-1", "GET", "api.local", "/v1/jwks", map[string]string{"X-Apm-Span": "1"}, "", `{"keys":[]}`, map[string]string{"type": "config"}, models.LifetimeSession, t0.Add(-10*time.Second))
			mm.SetExplicitWorkerStartupMocks([]string{"m-worker-1"})
			mm.SetMocksWithWindow(nil, []*models.Mock{worker}, t0.Add(-time.Second), t0.Add(time.Second))
			mm.SetOpenTestAbsentHeaderRules("test-worker-admitted", nil, nil, nil, nil, true)
			p.ContinueTestErrorCapture()

			req := "GET /v1/jwks HTTP/1.1\r\nHost: api.local\r\n\r\n"
			code, body := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, req)
			if code != http.StatusOK || body != `{"keys":[]}` {
				t.Fatalf("explicit Mapping.Worker mock was not admitted: status=%d body=%q", code, body)
			}
		})
	})

	// Record order (first unconsumed, consume-on-serve, NOT wall-clock
	// distance) AND differing absent-key set ambiguity refusal.
	t.Run("record_order_consume_and_ambiguity_refusal", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")

		t.Run("record_order_consume_on_serve", func(t *testing.T) {
			p := startedDrainProxy(t, 10)
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			p.setMockManager(mm)
			t.Cleanup(func() { p.setMockManager(nil) })

			early := makeHTTPRespMock("m-early", "GET", "api.local", "/v1/seq", map[string]string{"X-Apm-Span": "1"}, "", `{"seq":1}`, nil, models.LifetimePerTest, t0.Add(10*time.Millisecond))
			late := makeHTTPRespMock("m-late", "GET", "api.local", "/v1/seq", map[string]string{"X-Apm-Span": "2"}, "", `{"seq":2}`, nil, models.LifetimePerTest, t0.Add(50*time.Millisecond))
			// Pass late before early to verify record-order sorting too.
			mm.SetMocksWithWindow([]*models.Mock{late, early}, nil, t0, t0.Add(time.Second))
			mm.SetOpenTestAbsentHeaderRules("test-record-order", nil, nil, nil, nil, true)
			p.ContinueTestErrorCapture()

			req := "GET /v1/seq HTTP/1.1\r\nHost: api.local\r\n\r\n"
			code1, body1 := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, req)
			if code1 != http.StatusOK || body1 != `{"seq":1}` {
				t.Fatalf("call 1 = (%d, %q), want (200, seq:1 in record order)", code1, body1)
			}
			code2, body2 := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, req)
			if code2 != http.StatusOK || body2 != `{"seq":2}` {
				t.Fatalf("call 2 = (%d, %q), want (200, seq:2 after m-early consumed)", code2, body2)
			}
			code3, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, req)
			if code3 != http.StatusBadGateway {
				t.Fatalf("call 3 after both consumed = %d, want 502", code3)
			}
		})

		t.Run("differing_absent_key_sets_refused", func(t *testing.T) {
			p := startedDrainProxy(t, 10)
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			p.setMockManager(mm)
			t.Cleanup(func() { p.setMockManager(nil) })

			mA := makeHTTPRespMock("m-set-a", "GET", "api.local", "/v1/ambig", map[string]string{"X-Apm-Alpha": "1"}, "", `{"from":"a"}`, nil, models.LifetimePerTest, t0.Add(10*time.Millisecond))
			mB := makeHTTPRespMock("m-set-b", "GET", "api.local", "/v1/ambig", map[string]string{"X-Apm-Beta": "2"}, "", `{"from":"b"}`, nil, models.LifetimePerTest, t0.Add(20*time.Millisecond))
			mm.SetMocksWithWindow([]*models.Mock{mA, mB}, nil, t0, t0.Add(time.Second))
			mm.SetOpenTestAbsentHeaderRules("test-ambig", nil, nil, nil, nil, true)
			p.ContinueTestErrorCapture()

			req := "GET /v1/ambig HTTP/1.1\r\nHost: api.local\r\n\r\n"
			code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, req)
			if code != http.StatusBadGateway {
				t.Fatalf("differing absent-key sets MUST be refused, got status %d", code)
			}
			if drained := mm.DrainExcusedAbsentHeaderNames("test-ambig"); len(drained) != 0 {
				t.Fatalf("refused ambiguous call must record zero excusals, got %+v", drained)
			}
		})
	})

	// Reporting (header_absent_tolerated Answer, pass1_tolerated trail,
	// ServedWithHeaderExcusal=true) AND zero req_body_noise learned on reusable mock!
	t.Run("reporting_and_zero_req_body_noise_on_reusable_mock", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		p := startedDrainProxy(t, 10)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		p.setMockManager(mm)
		t.Cleanup(func() { p.setMockManager(nil) })

		reusable := makeHTTPRespMock(
			"m-worker-reusable", "POST", "api.local", "/v1/check",
			map[string]string{"X-Apm-Span": "1", "X-Apm-Trace": "t1"},
			`{"req_id":"rec-1","kind":"check"}`, `{"ok":true}`,
			map[string]string{"type": "config"}, models.LifetimeSession, t0,
		)
		mm.SetExplicitWorkerStartupMocks([]string{"m-worker-reusable"})
		mm.SetMocksWithWindow(nil, []*models.Mock{reusable}, t0.Add(-time.Second), t0.Add(time.Second))
		mm.SetOpenTestAbsentHeaderRules("test-reporting", nil, nil, nil, nil, true)
		p.ContinueTestErrorCapture()

		// 1. Tolerated serve with matching body (strict matching by default) and noise detection ON.
		driftedBody := `{"req_id":"rec-1","kind":"check"}`
		tolReq := fmt.Sprintf("POST /v1/check HTTP/1.1\r\nHost: api.local\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(driftedBody), driftedBody)
		detectOpts := models.OutgoingOptions{DisableAutoHeaderNoise: true, MockNoiseDetection: true}
		code, body := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, detectOpts, tolReq)
		if code != http.StatusOK || body != `{"ok":true}` {
			t.Fatalf("tolerated serve failed: code=%d body=%q", code, body)
		}

		// Verify uncounted AnswerHeaderAbsentTolerated emitted with header.<k> differs.
		errs, err := p.GetMockErrors(context.Background())
		if err != nil {
			t.Fatalf("GetMockErrors: %v", err)
		}
		var foundAns *models.UnmatchedCall
		for i := range errs {
			if errs[i].Answer == models.AnswerHeaderAbsentTolerated {
				foundAns = &errs[i]
				break
			}
		}
		if foundAns == nil {
			t.Fatalf("expected AnswerHeaderAbsentTolerated report, got %+v", errs)
		}
		wantDiffers := []string{"header.x-apm-span", "header.x-apm-trace"}
		if !slices.Equal(foundAns.Differs, wantDiffers) {
			t.Fatalf("AnswerHeaderAbsentTolerated Differs = %v, want %v", foundAns.Differs, wantDiffers)
		}
		if foundAns.ClosestMock != "m-worker-reusable" {
			t.Fatalf("AnswerHeaderAbsentTolerated ClosestMock = %q, want m-worker-reusable", foundAns.ClosestMock)
		}
		if foundAns.CountsAgainstTest() {
			t.Fatal("AnswerHeaderAbsentTolerated must not count against its test")
		}

		// Verify ExcusedAbsentHeader trail has Source=pass1_tolerated (NOT Rule 1 / list / bucket).
		drained := mm.DrainExcusedAbsentHeaderNames("test-reporting")
		wantTrail := []models.ExcusedAbsentHeader{
			{Name: "x-apm-span", Source: models.ExcusedAbsentHeaderSourcePass1Tolerated, Host: "api.local"},
			{Name: "x-apm-trace", Source: models.ExcusedAbsentHeaderSourcePass1Tolerated, Host: "api.local"},
		}
		if !slices.Equal(drained, wantTrail) {
			t.Fatalf("DrainExcusedAbsentHeaderNames = %+v, want %+v", drained, wantTrail)
		}

		// Verify ServedWithHeaderExcusal=true, zero Rule-1 ExcusedAbsentHeaders, and zero ReqBodyNoise!
		consumed := mm.GetConsumedMocks()
		var st *models.MockState
		for i := range consumed {
			if consumed[i].Name == "m-worker-reusable" {
				st = &consumed[i]
				break
			}
		}
		if st == nil {
			t.Fatalf("m-worker-reusable missing from GetConsumedMocks: %+v", consumed)
		}
		if !st.ServedWithHeaderExcusal {
			t.Fatal("tolerated serve must mark ServedWithHeaderExcusal=true")
		}
		if len(st.ExcusedAbsentHeaders) != 0 {
			t.Fatalf("tolerated serve must NOT populate Rule-1 ExcusedAbsentHeaders, got %v", st.ExcusedAbsentHeaders)
		}
		if len(st.ReqBodyNoise) != 0 {
			t.Fatalf("tolerated serve taught ReqBodyNoise: %+v, want empty", st.ReqBodyNoise)
		}

		// 2. Subsequent strict serve of the same reusable mock in a fresh drain
		// must see ZERO learned req_body_noise AND ServedWithHeaderExcusal=false
		// (per-drain only — never leaks across GetConsumedMocks drains!).
		mm.SetOpenTestAbsentHeaderRules("test-reporting-strict", nil, nil, nil, nil, false)
		strictBody := `{"req_id":"rec-1","kind":"check"}`
		strictReq := fmt.Sprintf("POST /v1/check HTTP/1.1\r\nHost: api.local\r\nContent-Type: application/json\r\nX-Apm-Span: 1\r\nX-Apm-Trace: t1\r\nContent-Length: %d\r\n\r\n%s", len(strictBody), strictBody)
		code2, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, detectOpts, strictReq)
		if code2 != http.StatusOK {
			t.Fatalf("subsequent strict serve failed: status=%d", code2)
		}
		var sawStrict bool
		for _, c := range mm.GetConsumedMocks() {
			if c.Name == "m-worker-reusable" {
				sawStrict = true
				if len(c.ReqBodyNoise) > 0 {
					t.Fatalf("tolerated serve polluted reusable recording with ReqBodyNoise: %+v", c.ReqBodyNoise)
				}
				if c.ServedWithHeaderExcusal {
					t.Fatal("ServedWithHeaderExcusal leaked across drains onto a subsequent strict serve")
				}
			}
		}
		if !sawStrict {
			t.Fatal("m-worker-reusable missing from GetConsumedMocks after subsequent strict serve")
		}
	})

	// KEPLOY_PROVEN=1 must NEVER enter the lenient fallback even if requested.
	t.Run("proven_mode_never_tolerates", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		p := startedDrainProxy(t, 10)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		p.setMockManager(mm)
		t.Cleanup(func() { p.setMockManager(nil) })

		mk := makeHTTPRespMock("m-prov", "GET", "api.local", "/v1/prov", map[string]string{"X-Apm-Span": "1"}, "", `{"ok":true}`, nil, models.LifetimePerTest, t0)
		mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
		mm.ServeExactTest("test-prov", []*models.Mock{mk})
		mm.SetOpenTestAbsentHeaderRules("test-prov", nil, nil, nil, nil, true)
		p.ContinueTestErrorCapture()

		req := "GET /v1/prov HTTP/1.1\r\nHost: api.local\r\n\r\n"
		code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, req)
		if code != http.StatusBadGateway {
			t.Fatalf("KEPLOY_PROVEN=1 tolerated absent header key: status=%d, want 502", code)
		}
	})
}

// TestPass1AbsentHeaderFallback_RealMockManagerFastPathZeroAlloc verifies that
// TolerateAbsentHeaderKeysFor and IsExplicitWorkerOrStartupFor perform zero
// allocations on both the real MockManager and scopedMockDb across every
// lifecycle state.
func TestPass1AbsentHeaderFallback_RealMockManagerFastPathZeroAlloc(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	sc := &scopedMockDb{MockMemDb: mm, live: true}
	dbs := []struct {
		name string
		db   integrations.MockMemDb
	}{{"MockManager", mm}, {"scopedMockDb", sc}}
	states := []struct {
		name string
		set  func()
		want bool
	}{
		{"no_snapshot", func() {}, false},
		{"test_id_only", func() { mm.SetOpenTestAbsentHeaderRules("t1", nil, nil, nil, nil, false) }, false},
		{"names_list_no_flag", func() { mm.SetOpenTestAbsentHeaderRules("t1", nil, nil, nil, []string{"x-apm-span"}, false) }, false},
		{"flag_on_no_window", func() { mm.SetOpenTestAbsentHeaderRules("t1", nil, nil, nil, nil, true) }, false},
		{"flag_on_window_open", func() {
			mm.SetMocksWithWindow(nil, nil, t0, t0.Add(time.Second))
			mm.SetOpenTestAbsentHeaderRules("t1", nil, nil, nil, nil, true)
		}, true},
		{"after_close", func() { mm.CloseActiveTestWindow() }, false},
	}
	for _, st := range states {
		st.set()
		for _, d := range dbs {
			got := integrations.TolerateAbsentHeaderKeysFor(d.db)
			if got != st.want {
				t.Errorf("state %s db %s: TolerateAbsentHeaderKeysFor=%v want %v", st.name, d.name, got, st.want)
			}
			a := testing.AllocsPerRun(200, func() { _ = integrations.TolerateAbsentHeaderKeysFor(d.db) })
			b := testing.AllocsPerRun(200, func() { _ = integrations.IsExplicitWorkerOrStartupFor(d.db, "w1") })
			if a != 0 || b != 0 {
				t.Errorf("state %s db %s: fast path allocates (tolerate=%v, worker=%v), want 0", st.name, d.name, a, b)
			}
		}
	}

	// Under KEPLOY_PROVEN=1, even an open window with the flag installed must
	// report false with zero allocations.
	t.Setenv(provenswitch.Env, "1")
	mm.SetMocksWithWindow(nil, nil, t0, t0.Add(time.Second))
	mm.SetOpenTestAbsentHeaderRules("t1", nil, nil, nil, nil, true)
	for _, d := range dbs {
		if integrations.TolerateAbsentHeaderKeysFor(d.db) {
			t.Errorf("proven=1 db %s: TolerateAbsentHeaderKeysFor=true, want false", d.name)
		}
		if a := testing.AllocsPerRun(200, func() { _ = integrations.TolerateAbsentHeaderKeysFor(d.db) }); a != 0 {
			t.Errorf("proven=1 db %s: fast path allocates %v, want 0", d.name, a)
		}
	}
}

type pass1RawOut struct {
	code    int
	body    string
	reports []string
	trail   []string
}

func sendPass1RawHTTP(t *testing.T, p *Proxy, db integrations.MockMemDb, mm *MockManager, testID, raw string, hold time.Duration) pass1RawOut {
	t.Helper()
	p.ContinueTestErrorCapture()
	app, agentEnd := net.Pipe()
	ctx, cancel := context.WithCancel(models.WithMockMismatchReporter(context.Background(), p.sendMockNotFoundError))
	defer cancel()
	defer func() { _ = app.Close() }()
	go func() {
		_ = httpint.New(zap.NewNop()).MockOutgoing(ctx, agentEnd, &models.ConditionalDstCfg{Addr: "api.local", Port: 80}, db, models.OutgoingOptions{})
		_ = agentEnd.Close()
	}()
	if _, err := app.Write([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	_ = app.SetReadDeadline(time.Now().Add(hold))
	var o pass1RawOut
	resp, err := http.ReadResponse(bufio.NewReader(app), nil)
	if err != nil {
		if ne, ok := err.(net.Error); (ok && ne.Timeout()) || strings.Contains(err.Error(), "timeout") {
			o.code, o.body = -1, "<held open, no answer>"
		} else {
			o.code, o.body = -2, "<err "+err.Error()+">"
		}
	} else {
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		o.code, o.body = resp.StatusCode, string(b)
	}
	errs, _ := p.GetMockErrors(context.Background())
	for _, e := range errs {
		o.reports = append(o.reports, fmt.Sprintf("%s%v", e.Answer, e.Differs))
	}
	for _, d := range mm.DrainExcusedAbsentHeaderNames(testID) {
		o.trail = append(o.trail, d.Source+":"+d.Name)
	}
	return o
}

// TestPass1AbsentHeaderFallback_ReadThroughExactMatchKeepsStrictFirst proves
// that an exact session read-through recording wins over the Pass-1 fallback
// when TolerateAbsentHeaderKeys is enabled (both plain MockManager and
// scopedMockDb).
func TestPass1AbsentHeaderFallback_ReadThroughExactMatchKeepsStrictFirst(t *testing.T) {
	installTestAbsentHeaderNamePolicy(t, allowNonProtectedExceptAccessKey)
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	run := func(flag, scoped bool) pass1RawOut {
		p := startedDrainProxy(t, 10)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		p.setMockManager(mm)
		t.Cleanup(func() { p.setMockManager(nil) })

		per := makeHTTPRespMock("pt-lenient", "GET", "api.local", "/v1/config", map[string]string{"Accept": "application/json", "X-Apm-Span": "1"}, "", `{"from":"per-test-missing-header"}`, nil, models.LifetimePerTest, t0)
		rt := makeHTTPRespMock("mock-rt-config", "GET", "api.local", "/v1/config", map[string]string{"Accept": "application/json"}, "", `{"from":"exact-read-through"}`, nil, models.LifetimeSession, t0.Add(-time.Minute))
		if !models.MarkReadThrough(rt) {
			t.Fatal("MarkReadThrough refused read-through recording")
		}
		mm.SetMocksWithWindow([]*models.Mock{per}, []*models.Mock{rt}, t0.Add(-time.Second), t0.Add(time.Second))
		mm.SetOpenTestAbsentHeaderRules("t-rt", nil, nil, nil, nil, flag)
		var db integrations.MockMemDb = mm
		if scoped {
			db = &scopedMockDb{MockMemDb: mm, live: true}
		}
		return sendPass1RawHTTP(t, p, db, mm, "t-rt", "GET /v1/config HTTP/1.1\r\nHost: api.local\r\nAccept: application/json\r\n\r\n", 5*time.Second)
	}
	for _, scoped := range []bool{false, true} {
		off := run(false, scoped)
		on := run(true, scoped)
		if off.code != 200 || off.body != `{"from":"exact-read-through"}` {
			t.Fatalf("scoped=%v flag OFF baseline = %+v, want 200 exact-read-through", scoped, off)
		}
		if on.code != off.code || on.body != off.body || len(on.trail) != 0 {
			t.Fatalf("scoped=%v flag ON altered exact read-through match: off=%+v on=%+v", scoped, off, on)
		}
	}
}

// TestPass1AbsentHeaderFallback_FlagOnPreservesTwoCallPassingTest proves that
// turning TolerateAbsentHeaderKeys ON never steals a per-test recording from a
// later call that carries the header when an earlier call matches strictly via
// session read-through.
func TestPass1AbsentHeaderFallback_FlagOnPreservesTwoCallPassingTest(t *testing.T) {
	installTestAbsentHeaderNamePolicy(t, allowNonProtectedExceptAccessKey)
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	for _, stated := range []bool{false, true} {
		run := func(flag bool) (pass1RawOut, pass1RawOut) {
			p := startedDrainProxy(t, 10)
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			p.setMockManager(mm)
			t.Cleanup(func() { p.setMockManager(nil) })

			pt := makeHTTPRespMock("pt-own", "GET", "api.local", "/v1/config", map[string]string{"Accept": "application/json", "X-Apm-Span": "1"}, "", `{"from":"per-test"}`, nil, models.LifetimePerTest, t0)
			if stated {
				pt.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
				pt.TestModeInfo.LifetimeDerived = false
				pt.TestModeInfo.Consume = models.ConsumeCursorSaturate
			}
			rt := makeHTTPRespMock("mock-rt-config", "GET", "api.local", "/v1/config", map[string]string{"Accept": "application/json"}, "", `{"from":"read-through"}`, nil, models.LifetimeSession, t0.Add(-time.Minute))
			if !models.MarkReadThrough(rt) {
				t.Fatal("MarkReadThrough refused read-through recording")
			}
			mm.SetMocksWithWindow([]*models.Mock{pt}, []*models.Mock{rt}, t0.Add(-time.Second), t0.Add(time.Second))
			mm.SetOpenTestAbsentHeaderRules("t-2", nil, nil, nil, nil, flag)
			a := sendPass1RawHTTP(t, p, mm, mm, "t-2", "GET /v1/config HTTP/1.1\r\nHost: api.local\r\nAccept: application/json\r\n\r\n", 5*time.Second)
			b := sendPass1RawHTTP(t, p, mm, mm, "t-2", "GET /v1/config HTTP/1.1\r\nHost: api.local\r\nAccept: application/json\r\nX-Apm-Span: 1\r\n\r\n", 5*time.Second)
			return a, b
		}
		a0, b0 := run(false)
		a1, b1 := run(true)
		if a0.code != 200 || b0.code != 200 {
			t.Fatalf("stated=%v flag OFF baseline failed: a=%+v b=%+v", stated, a0, b0)
		}
		if a1.code != a0.code || a1.body != a0.body || b1.code != b0.code || b1.body != b0.body {
			t.Fatalf("stated=%v flag ON altered two-call passing test: off=(%+v,%+v) on=(%+v,%+v)", stated, a0, b0, a1, b1)
		}
	}
}

// TestPass1AbsentHeaderFallback_ExpectContinueRefusedPassKeepsStrictFirst
// proves that the headers-only Expect: 100-continue refused pass never runs
// the Pass-1 absent-header fallback ahead of a strictly matching accepted upload.
func TestPass1AbsentHeaderFallback_ExpectContinueRefusedPassKeepsStrictFirst(t *testing.T) {
	installTestAbsentHeaderNamePolicy(t, allowNonProtectedExceptAccessKey)
	t.Setenv(provenswitch.Env, "")
	run := func(flag bool) (string, []string) {
		p := startedDrainProxy(t, 10)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		p.setMockManager(mm)
		t.Cleanup(func() { p.setMockManager(nil) })

		now := time.Now()
		start := now.Add(time.Second)
		ref := expectUploadMock("up-refused", start.Add(10*time.Millisecond), true)
		ref.Spec.HTTPReq.Header["X-Apm-Span"] = "1"
		ref.TestModeInfo.Lifetime = models.LifetimePerTest
		ref.TestModeInfo.LifetimeDerived = true
		acc := expectUploadMock("up-accepted", start.Add(20*time.Millisecond), false)
		acc.TestModeInfo.Lifetime = models.LifetimePerTest
		acc.TestModeInfo.LifetimeDerived = true

		mm.SetMocksWithWindow([]*models.Mock{ref, acc}, nil, start, start.Add(time.Second))
		mm.SetOpenTestAbsentHeaderRules("t-ec", nil, nil, nil, nil, flag)
		p.ContinueTestErrorCapture()
		got := sendExpectUpload(t, httpint.New(zap.NewNop()), p, mm)
		var trail []string
		for _, d := range mm.DrainExcusedAbsentHeaderNames("t-ec") {
			trail = append(trail, d.Source+":"+d.Name)
		}
		return got, trail
	}
	off, _ := run(false)
	on, trail := run(true)
	if off != "200 OK accepted" {
		t.Fatalf("flag OFF baseline = %q, want 200 OK accepted", off)
	}
	if on != off || len(trail) != 0 {
		t.Fatalf("flag ON changed Expect: 100-continue upload: off=%q on=%q trail=%v", off, on, trail)
	}
}

// TestPass1AbsentHeaderFallback_OpenAtStopKeepsStrictFirst pins today's order
// on open-at-stop recordings: open-at-stop runs before the Pass-1 fallback so
// flag ON does not alter calls answered today by an open-at-stop recording.
func TestPass1AbsentHeaderFallback_OpenAtStopKeepsStrictFirst(t *testing.T) {
	installTestAbsentHeaderNamePolicy(t, allowNonProtectedExceptAccessKey)
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	run := func(flag bool, shape string) pass1RawOut {
		p := startedDrainProxy(t, 10)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		p.setMockManager(mm)
		t.Cleanup(func() { p.setMockManager(nil) })

		var per, open *models.Mock
		var raw string
		switch shape {
		case "dynamic_id":
			per = makeHTTPRespMock("pt-lenient", "GET", "api.local", "/watch/1111", map[string]string{"X-Apm-Span": "1"}, "", `{"from":"per-test-missing-header"}`, nil, models.LifetimePerTest, t0)
			open = makeHTTPRespMock("open-watch", "GET", "api.local", "/watch/1111", nil, "", "", nil, models.LifetimePerTest, t0.Add(time.Millisecond))
			raw = "GET /watch/1111 HTTP/1.1\r\nHost: api.local\r\n\r\n"
		case "body":
			per = makeHTTPRespMock("pt-lenient", "POST", "api.local", "/poll", map[string]string{"X-Apm-Span": "1"}, `{"cursor":"a"}`, `{"from":"per-test-missing-header"}`, nil, models.LifetimePerTest, t0)
			open = makeHTTPRespMock("open-watch", "POST", "api.local", "/poll", nil, `{"cursor":"a"}`, "", nil, models.LifetimePerTest, t0.Add(time.Millisecond))
			raw = "POST /poll HTTP/1.1\r\nHost: api.local\r\nContent-Type: application/json\r\nContent-Length: 14\r\n\r\n" + `{"cursor":"a"}`
		}
		open.Spec.HTTPResp = nil
		open.Spec.Fault = &models.Fault{Kind: models.FaultTimeout, OpenAtStop: true}
		mm.SetMocksWithWindow([]*models.Mock{per, open}, nil, t0.Add(-time.Second), t0.Add(time.Second))
		mm.SetOpenTestAbsentHeaderRules("t-oas", nil, nil, nil, nil, flag)
		return sendPass1RawHTTP(t, p, mm, mm, "t-oas", raw, 800*time.Millisecond)
	}
	for _, shape := range []string{"dynamic_id", "body"} {
		off, on := run(false, shape), run(true, shape)
		if on.code != off.code || on.body != off.body || len(on.trail) != 0 {
			t.Fatalf("shape=%s flag ON altered open-at-stop order: off=%+v on=%+v", shape, off, on)
		}
	}
}

// TestPass1AbsentHeaderFallback_ExactServingLearnsAndPass2Verifies exercises
// Pass-1 absent-header tolerance and Pass-2 per-test excusal under exact
// serving (ServeExactTest) with default exact matching, proving that:
//   - Pass 1 with tolerateAbsentKeys=true answers an outgoing GET missing a
//     recorded non-protected header (X-Custom-Trace), emits
//     AnswerHeaderAbsentTolerated, and drains pass1_tolerated:x-custom-trace;
//   - Pass 2 with excusedNames=[x-custom-trace] and tolerateAbsentKeys=false
//     serves strictly and drains list:x-custom-trace;
//   - KEPLOY_PROVEN=1 refuses even when tolerateAbsentKeys=true is requested.
func TestPass1AbsentHeaderFallback_ExactServingLearnsAndPass2Verifies(t *testing.T) {
	installTestAbsentHeaderNamePolicy(t, allowNonProtectedExceptAccessKey)
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	raw := "GET /upstream/order/r1-a HTTP/1.1\r\nHost: upstream.local\r\n\r\n"

	run := func(proven string, excused []string, tolerate bool) pass1RawOut {
		t.Setenv(provenswitch.Env, proven)
		p := startedDrainProxy(t, 10)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		p.setMockManager(mm)
		t.Cleanup(func() { p.setMockManager(nil) })

		rec := makeHTTPRespMock(
			"mock-order-r1-a",
			"GET",
			"upstream.local",
			"/upstream/order/r1-a",
			map[string]string{"X-Custom-Trace": "rec-/upstream/order/r1-a"},
			"",
			`{"status":"ok"}`,
			nil,
			models.LifetimePerTest,
			t0,
		)
		mm.ServeExactTest("get-order-r1-a", []*models.Mock{rec})
		mm.SetOpenTestAbsentHeaderRules("get-order-r1-a", nil, nil, nil, excused, tolerate)
		return sendPass1RawHTTP(t, p, mm, mm, "get-order-r1-a", raw, 5*time.Second)
	}

	t.Run("pass1_tolerate_learns_under_exact_serving", func(t *testing.T) {
		out := run("", nil, true)
		if out.code != 200 || out.body != `{"status":"ok"}` {
			t.Fatalf("Pass 1 exact serving got code=%d body=%q reports=%v, want 200 ok", out.code, out.body, out.reports)
		}
		wantTrail := []string{models.ExcusedAbsentHeaderSourcePass1Tolerated + ":x-custom-trace"}
		if !slices.Equal(out.trail, wantTrail) {
			t.Fatalf("Pass 1 drained trail = %v, want %v", out.trail, wantTrail)
		}
		wantReport := models.AnswerHeaderAbsentTolerated + "[header.x-custom-trace]"
		if !slices.Contains(out.reports, wantReport) {
			t.Fatalf("Pass 1 reports = %v, want %q", out.reports, wantReport)
		}
	})

	t.Run("pass2_excused_list_verifies_under_exact_serving", func(t *testing.T) {
		out := run("", []string{"x-custom-trace"}, false)
		if out.code != 200 || out.body != `{"status":"ok"}` {
			t.Fatalf("Pass 2 exact serving got code=%d body=%q reports=%v, want 200 ok", out.code, out.body, out.reports)
		}
		wantTrail := []string{models.ExcusedAbsentHeaderSourceList + ":x-custom-trace"}
		if !slices.Equal(out.trail, wantTrail) {
			t.Fatalf("Pass 2 drained trail = %v, want %v", out.trail, wantTrail)
		}
	})

	t.Run("proven_mode_refuses_pass1_tolerate_under_exact_serving", func(t *testing.T) {
		out := run("1", nil, true)
		if out.code == 200 {
			t.Fatalf("KEPLOY_PROVEN=1 must refuse Pass-1 absent-header tolerance, got 200 body=%q trail=%v", out.body, out.trail)
		}
		if len(out.trail) != 0 {
			t.Fatalf("KEPLOY_PROVEN=1 drained unexpected trail = %v", out.trail)
		}
	})
}
