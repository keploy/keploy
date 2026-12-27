package proxy

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func makeHTTPTestMock(name, host, path string, headers map[string]string, body string, meta map[string]string, lifetime models.Lifetime, t0 time.Time) *models.Mock {
	hdrCopy := make(map[string]string, len(headers)+2)
	hdrCopy["Host"] = host
	hdrCopy["Content-Type"] = "application/json"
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
				Method: "POST",
				URL:    "http://" + host + path,
				Header: hdrCopy,
				Body:   body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header: map[string]string{
					"Content-Type":   "application/json",
					"Content-Length": "11",
				},
				Body: `{"ok":true}`,
			},
			ReqTimestampMock: t0,
			ResTimestampMock: t0.Add(time.Millisecond),
		},
	}
	mk.TestModeInfo.Lifetime = lifetime
	mk.TestModeInfo.LifetimeDerived = true
	return mk
}

func installTestAbsentHeaderNamePolicy(t *testing.T, fn models.AbsentHeaderNamePolicy) {
	t.Helper()
	models.RegisterAbsentHeaderNamePolicy(fn)
	t.Cleanup(func() { models.RegisterAbsentHeaderNamePolicy(nil) })
}

func allowNonProtectedExceptAccessKey(name string, _ []string) bool {
	return !models.IsProtectedHeader(name) && name != "x-access-key"
}

// TestHTTP_ExcusedAbsentHeaderNames_PerTestAndBucket covers:
//   - per-test list excusal & attribution by open test ID (both modes)
//   - flag-off byte-identical refusal when neither list nor bucket names the key
//   - policy-disallowed headers dropped fail-closed by MockManager
//   - Rule 1 propagated/hop-minted refusal finality (never overridden by list or bucket)
//   - envrewrite-recognised refusal finality (never overridden by list or bucket)
//   - requestheader bucket app-wide and host-scoped matching
//   - strict mode: present header value is still compared even when in list or bucket
func TestHTTP_ExcusedAbsentHeaderNames_PerTestAndBucket(t *testing.T) {
	installTestAbsentHeaderNamePolicy(t, allowNonProtectedExceptAccessKey)
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)

	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			t.Run("flag_off_refuses_missing_header", func(t *testing.T) {
				p := startedDrainProxy(t, 10)
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				p.setMockManager(mm)
				t.Cleanup(func() { p.setMockManager(nil) })

				mk := makeHTTPTestMock("m-off", "orders.local", "/v1/orders", map[string]string{"X-Vendor-Span": "span-1"}, `{"id":1}`, nil, models.LifetimePerTest, t0)
				mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
				if proven == "1" {
					mm.ServeExactTest("test-off", []*models.Mock{mk})
				}
				p.ContinueTestErrorCapture()

				liveReq := "POST /v1/orders HTTP/1.1\r\nHost: orders.local\r\nContent-Type: application/json\r\nContent-Length: 8\r\n\r\n{\"id\":1}"
				code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, models.OutgoingOptions{DisableAutoHeaderNoise: true}, liveReq)
				if code != http.StatusBadGateway {
					t.Fatalf("flag-off missing header got status %d, want 502", code)
				}
			})

			t.Run("per_test_list_excuses_and_attributes_by_test_id", func(t *testing.T) {
				p := startedDrainProxy(t, 10)
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				p.setMockManager(mm)
				t.Cleanup(func() { p.setMockManager(nil) })

				mk := makeHTTPTestMock("m-list", "orders.local", "/v1/orders", map[string]string{"X-Vendor-Span": "span-1"}, `{"id":1}`, nil, models.LifetimePerTest, t0)
				mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
				if proven == "1" {
					mm.ServeExactTest("test-1", []*models.Mock{mk})
				}
				mm.SetOpenTestAbsentHeaderNames("test-1", nil, nil, nil, []string{"X-Vendor-Span"})
				p.ContinueTestErrorCapture()

				liveReq := "POST /v1/orders HTTP/1.1\r\nHost: orders.local\r\nContent-Type: application/json\r\nContent-Length: 8\r\n\r\n{\"id\":1}"
				code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, models.OutgoingOptions{DisableAutoHeaderNoise: true}, liveReq)
				if code != http.StatusOK {
					t.Fatalf("per-test list excusal got status %d, want 200", code)
				}
				got := mm.DrainExcusedAbsentHeaderNames("test-1")
				want := []models.ExcusedAbsentHeader{{Name: "x-vendor-span", Source: models.ExcusedAbsentHeaderSourceList, Host: "orders.local"}}
				if !slices.Equal(got, want) {
					t.Fatalf("DrainExcusedAbsentHeaderNames(test-1) = %+v, want %+v", got, want)
				}
				// Draining clears test-1's entries.
				if again := mm.DrainExcusedAbsentHeaderNames("test-1"); len(again) != 0 {
					t.Fatalf("second drain returned %+v, want empty", again)
				}
			})

			t.Run("rule1_propagated_refusal_is_final", func(t *testing.T) {
				p := startedDrainProxy(t, 10)
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				p.setMockManager(mm)
				t.Cleanup(func() { p.setMockManager(nil) })

				// Mock stamps x-trace-id as propagated with recorded value "rec-val".
				// Open test has a DIFFERENT incoming value "other-val", so Rule 1 refuses.
				// Even though BOTH per-test list and requestheader bucket list x-trace-id,
				// Rule 1's refusal MUST be final.
				mk := makeHTTPTestMock("m-r1", "orders.local", "/v1/orders",
					map[string]string{"X-Trace-Id": "rec-val"},
					`{"id":1}`,
					map[string]string{models.MetadataPropagatedHeaders: "x-trace-id"},
					models.LifetimePerTest, t0)
				mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
				if proven == "1" {
					mm.ServeExactTest("test-r1", []*models.Mock{mk})
				}
				mm.SetOpenTestAbsentHeaderNames("test-r1", map[string]string{"x-trace-id": "other-val"}, nil, nil, []string{"x-trace-id"})
				p.ContinueTestErrorCapture()

				liveReq := "POST /v1/orders HTTP/1.1\r\nHost: orders.local\r\nContent-Type: application/json\r\nContent-Length: 8\r\n\r\n{\"id\":1}"
				opts := models.OutgoingOptions{
					DisableAutoHeaderNoise: true,
					NoiseConfig: map[string]map[string][]string{
						"requestheader": {"x-trace-id": {}},
					},
				}
				code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, liveReq)
				if code != http.StatusBadGateway {
					t.Fatalf("Rule 1 propagated refusal must be final (never overridden by list or bucket), got status %d", code)
				}
			})

			t.Run("rule1_hop_minted_refusal_is_final", func(t *testing.T) {
				p := startedDrainProxy(t, 10)
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				p.setMockManager(mm)
				t.Cleanup(func() { p.setMockManager(nil) })

				mk := makeHTTPTestMock("m-r1-hop", "orders.local", "/v1/orders",
					map[string]string{"X-Route-Chain": "edge-a"},
					`{"id":1}`,
					map[string]string{models.MetadataHopMintedHeaders: "x-route-chain"},
					models.LifetimePerTest, t0)
				mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
				if proven == "1" {
					mm.ServeExactTest("test-r1-hop", []*models.Mock{mk})
				}
				mm.SetOpenTestAbsentHeaderNames("test-r1-hop", nil, map[string]string{"x-route-chain": "edge-b"}, nil, []string{"x-route-chain"})
				p.ContinueTestErrorCapture()

				liveReq := "POST /v1/orders HTTP/1.1\r\nHost: orders.local\r\nContent-Type: application/json\r\nContent-Length: 8\r\n\r\n{\"id\":1}"
				opts := models.OutgoingOptions{
					DisableAutoHeaderNoise: true,
					NoiseConfig: map[string]map[string][]string{
						"requestheader": {"x-route-chain": {}},
					},
				}
				code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, liveReq)
				if code != http.StatusBadGateway {
					t.Fatalf("Rule 1 hop-minted refusal must be final, got status %d", code)
				}
			})

			t.Run("rule1_propagated_mark_final_with_list_and_no_rule1_snapshot", func(t *testing.T) {
				p := startedDrainProxy(t, 10)
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				p.setMockManager(mm)
				t.Cleanup(func() { p.setMockManager(nil) })

				// Mock marks x-trace-id propagated, open test sets ONLY per-test list
				// (no Rule 1 sets). AbsentVerdict must still refuse fail-closed.
				mk := makeHTTPTestMock("m-r1-nosnap", "orders.local", "/v1/orders",
					map[string]string{"X-Trace-Id": "trace-rec"},
					`{"id":1}`,
					map[string]string{models.MetadataPropagatedHeaders: "x-trace-id"},
					models.LifetimePerTest, t0)
				mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
				if proven == "1" {
					mm.ServeExactTest("test-r1-nosnap", []*models.Mock{mk})
				}
				mm.SetOpenTestAbsentHeaderNames("test-r1-nosnap", nil, nil, nil, []string{"x-trace-id"})
				p.ContinueTestErrorCapture()

				liveReq := "POST /v1/orders HTTP/1.1\r\nHost: orders.local\r\nContent-Type: application/json\r\nContent-Length: 8\r\n\r\n{\"id\":1}"
				code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, models.OutgoingOptions{DisableAutoHeaderNoise: true}, liveReq)
				if code != http.StatusBadGateway {
					t.Fatalf("Rule 1 propagated mark with list and no Rule 1 snapshot must be refused (502), got %d", code)
				}
			})

			t.Run("envrewrite_recognised_refusal_is_final", func(t *testing.T) {
				envrewrite.Register(permissiveOutgoingHeaderMatcher{}, nil)
				t.Cleanup(func() { envrewrite.Register(nil, nil) })

				p := startedDrainProxy(t, 10)
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				p.setMockManager(mm)
				t.Cleanup(func() { p.setMockManager(nil) })

				// POD_NAME was rewritten (NOT emptied), so envrewrite recognises
				// recorded value "pod-rec-01" and refuses excusing its absence.
				// Neither per-test list nor requestheader bucket may override it.
				mk := makeHTTPTestMock("m-env-refuse", "orders.local", "/v1/orders",
					map[string]string{"X-Pod-Name": "pod-rec-01"},
					`{"id":1}`, nil, models.LifetimePerTest, t0)
				mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
				if proven == "1" {
					mm.ServeExactTest("test-env", []*models.Mock{mk})
				}
				mm.SetOpenTestAbsentHeaderNames("test-env", nil, nil, nil, []string{"x-pod-name"})
				p.ContinueTestErrorCapture()

				ctx := models.WithEnvRewrites(context.Background(), []models.EnvRewrite{
					{Key: "POD_NAME", Recorded: "pod-rec-01", Replayed: "pod-rep-02", Kind: models.EnvRewriteKindPod},
				})
				liveReq := "POST /v1/orders HTTP/1.1\r\nHost: orders.local\r\nContent-Type: application/json\r\nContent-Length: 8\r\n\r\n{\"id\":1}"
				opts := models.OutgoingOptions{
					DisableAutoHeaderNoise: true,
					NoiseConfig: map[string]map[string][]string{
						"requestheader": {"x-pod-name": {}},
					},
				}
				code, _ := r3SendVia(t, ctx, httpint.New(zap.NewNop()), p, mm, opts, liveReq)
				if code != http.StatusBadGateway {
					t.Fatalf("envrewrite-recognised refusal must be final, got status %d", code)
				}
			})

			t.Run("bucket_host_scoped_excuses_only_matching_host", func(t *testing.T) {
				p := startedDrainProxy(t, 10)
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				p.setMockManager(mm)
				t.Cleanup(func() { p.setMockManager(nil) })

				mkA := makeHTTPTestMock("m-a", "api-a.local:8080", "/v1/items", map[string]string{"X-Vendor-Span": "span-a"}, `{"id":1}`, nil, models.LifetimePerTest, t0)
				mkB := makeHTTPTestMock("m-b", "api-b.local:8080", "/v1/items", map[string]string{"X-Vendor-Span": "span-b"}, `{"id":2}`, nil, models.LifetimePerTest, t0.Add(2*time.Millisecond))
				mm.SetMocksWithWindow([]*models.Mock{mkA, mkB}, nil, t0.Add(-time.Second), t0.Add(time.Second))
				if proven == "1" {
					mm.ServeExactTest("test-host", []*models.Mock{mkA, mkB})
				}
				mm.SetOpenTestAbsentHeaderNames("test-host", nil, nil, nil, nil)
				p.ContinueTestErrorCapture()

				opts := models.OutgoingOptions{
					DisableAutoHeaderNoise: true,
					NoiseConfig: map[string]map[string][]string{
						"requestheader": {"x-vendor-span@api-a.local:8080": {}},
					},
				}
				h := httpint.New(zap.NewNop())
				reqA := "POST /v1/items HTTP/1.1\r\nHost: api-a.local:8080\r\nContent-Type: application/json\r\nContent-Length: 8\r\n\r\n{\"id\":1}"
				if code, _ := r3SendVia(t, context.Background(), h, p, mm, opts, reqA); code != http.StatusOK {
					t.Fatalf("scoped bucket for api-a.local:8080 got %d, want 200", code)
				}
				reqB := "POST /v1/items HTTP/1.1\r\nHost: api-b.local:8080\r\nContent-Type: application/json\r\nContent-Length: 8\r\n\r\n{\"id\":2}"
				if code, _ := r3SendVia(t, context.Background(), h, p, mm, opts, reqB); code != http.StatusBadGateway {
					t.Fatalf("scoped bucket must NOT excuse api-b.local:8080, got %d want 502", code)
				}
				got := mm.DrainExcusedAbsentHeaderNames("test-host")
				want := []models.ExcusedAbsentHeader{{Name: "x-vendor-span", Source: models.ExcusedAbsentHeaderSourceBucket, Host: "api-a.local:8080"}}
				if !slices.Equal(got, want) {
					t.Fatalf("DrainExcusedAbsentHeaderNames(test-host) = %+v, want %+v", got, want)
				}
			})

			if proven == "1" {
				t.Run("strict_mode_still_compares_present_header_value", func(t *testing.T) {
					p := startedDrainProxy(t, 10)
					mm := NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					p.setMockManager(mm)
					t.Cleanup(func() { p.setMockManager(nil) })

					mk := makeHTTPTestMock("m-strict-val", "orders.local", "/v1/orders", map[string]string{"X-Vendor-Span": "span-recorded"}, `{"id":1}`, nil, models.LifetimePerTest, t0)
					mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
					mm.ServeExactTest("test-strict-val", []*models.Mock{mk})
					mm.SetOpenTestAbsentHeaderNames("test-strict-val", nil, nil, nil, []string{"x-vendor-span"})
					p.ContinueTestErrorCapture()

					opts := models.OutgoingOptions{
						DisableAutoHeaderNoise: true,
						NoiseConfig: map[string]map[string][]string{
							"requestheader": {"x-vendor-span": {}},
						},
					}
					// Under the shared header rule, a changed non-meaning header
					// (X-Vendor-Span) never refuses alone (serves 200), while a changed
					// RequestMeaningHeader (Content-Type) must still refuse with 502.
					liveMeaningDiff := "POST /v1/orders HTTP/1.1\r\nHost: orders.local\r\nContent-Type: text/plain\r\nX-Vendor-Span: span-recorded\r\nContent-Length: 8\r\n\r\n{\"id\":1}"
					if code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, liveMeaningDiff); code != http.StatusBadGateway {
						t.Fatalf("strict mode must refuse changed RequestMeaningHeader Content-Type, got %d want 502", code)
					}
					liveReq := "POST /v1/orders HTTP/1.1\r\nHost: orders.local\r\nContent-Type: application/json\r\nX-Vendor-Span: span-different\r\nContent-Length: 8\r\n\r\n{\"id\":1}"
					if code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, liveReq); code != http.StatusOK {
						t.Fatalf("changed non-meaning header X-Vendor-Span must serve 200 under the shared header rule, got %d", code)
					}
				})
			}
		})
	}
}

// TestMockManager_ReusableMockAttributionAndServedWithHeaderExcusal proves:
//  1. Attribution keyed by open test ID survives a reusable mock shared by an
//     excused test and a strict test without bleeding across tests.
//  2. ServedWithHeaderExcusal prevents learning any new req_body_noise from
//     that serve while preserving req_body_noise from prior strict serves.
func TestMockManager_ReusableMockAttributionAndServedWithHeaderExcusal(t *testing.T) {
	installTestAbsentHeaderNamePolicy(t, allowNonProtectedExceptAccessKey)
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	t.Setenv(provenswitch.Env, "")

	p := startedDrainProxy(t, 10)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	p.setMockManager(mm)
	t.Cleanup(func() { p.setMockManager(nil) })

	reusable := makeHTTPTestMock("m-session", "cfg.local", "/v1/cfg",
		map[string]string{"X-Vendor-Span": "span-1"},
		`{"ts":1,"req_id":"r1"}`,
		map[string]string{"type": "config"},
		models.LifetimeSession, t0)
	mm.SetMocksWithWindow(nil, []*models.Mock{reusable}, t0.Add(-time.Second), t0.Add(time.Second))
	p.ContinueTestErrorCapture()

	h := httpint.New(zap.NewNop())

	// Test 1 (strict serve with matching body): records NO header excusals and
	// ServedWithHeaderExcusal=false. (Under strict matching by default, un-noised
	// body drift is refused rather than served.)
	mm.SetOpenTestAbsentHeaderNames("test-strict", nil, nil, nil, nil)
	bodyStrict := `{"ts":1,"req_id":"r1"}`
	reqStrict := fmt.Sprintf("POST /v1/cfg HTTP/1.1\r\nHost: cfg.local\r\nContent-Type: application/json\r\nX-Vendor-Span: span-1\r\nContent-Length: %d\r\n\r\n%s", len(bodyStrict), bodyStrict)
	if code, _ := r3SendVia(t, context.Background(), h, p, mm, models.OutgoingOptions{DisableAutoHeaderNoise: true, MockNoiseDetection: true}, reqStrict); code != http.StatusOK {
		t.Fatalf("strict serve got %d, want 200", code)
	}
	if exc := mm.DrainExcusedAbsentHeaderNames("test-strict"); len(exc) != 0 {
		t.Fatalf("strict test got unexpected excusals: %+v", exc)
	}
	consumed1 := mm.GetConsumedMocks()
	if len(consumed1) != 1 || consumed1[0].ServedWithHeaderExcusal {
		t.Fatalf("strict serve consumed = %+v, want 1 mock with ServedWithHeaderExcusal=false", consumed1)
	}

	// Test 2 (excused serve on the SAME reusable mock with absent X-Vendor-Span):
	// MUST attribute excusal ONLY to test-excused, set ServedWithHeaderExcusal=true,
	// and MUST NOT learn body.req_id.
	mm.SetOpenTestAbsentHeaderNames("test-excused", nil, nil, nil, []string{"x-vendor-span"})
	bodyExcused := `{"ts":1,"req_id":"r1"}`
	reqExcused := fmt.Sprintf("POST /v1/cfg HTTP/1.1\r\nHost: cfg.local\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(bodyExcused), bodyExcused)
	if code, _ := r3SendVia(t, context.Background(), h, p, mm, models.OutgoingOptions{DisableAutoHeaderNoise: true, MockNoiseDetection: true}, reqExcused); code != http.StatusOK {
		t.Fatalf("excused serve got %d, want 200", code)
	}
	exc2 := mm.DrainExcusedAbsentHeaderNames("test-excused")
	want2 := []models.ExcusedAbsentHeader{{Name: "x-vendor-span", Source: models.ExcusedAbsentHeaderSourceList, Host: "cfg.local"}}
	if !slices.Equal(exc2, want2) {
		t.Fatalf("DrainExcusedAbsentHeaderNames(test-excused) = %+v, want %+v", exc2, want2)
	}
	consumed2 := mm.GetConsumedMocks()
	if len(consumed2) != 1 || !consumed2[0].ServedWithHeaderExcusal {
		t.Fatalf("excused serve consumed = %+v, want ServedWithHeaderExcusal=true", consumed2)
	}
	if _, learnedReqID := consumed2[0].ReqBodyNoise["body.req_id"]; learnedReqID {
		t.Fatalf("ServedWithHeaderExcusal must stop req_body_noise learning, but body.req_id was learned: %+v", consumed2[0].ReqBodyNoise)
	}

	// Test 3 (strict serve again on the SAME reusable mock): must NOT inherit test-excused's attribution.
	mm.SetOpenTestAbsentHeaderNames("test-pass-after", nil, nil, nil, nil)
	if code, _ := r3SendVia(t, context.Background(), h, p, mm, models.OutgoingOptions{DisableAutoHeaderNoise: true}, reqStrict); code != http.StatusOK {
		t.Fatalf("post-excusal strict serve got %d, want 200", code)
	}
	if exc3 := mm.DrainExcusedAbsentHeaderNames("test-pass-after"); len(exc3) != 0 {
		t.Fatalf("strict test after excused test on same reusable mock leaked excusals: %+v", exc3)
	}

	// Direct MockState merge check (for protocols that set ServedWithHeaderExcusal
	// directly on the consumed MockState, e.g. HTTP/2 or gRPC): prior strict
	// ReqBodyNoise is retained, new ReqBodyNoise on an excused serve is dropped,
	// and ServedWithHeaderExcusal stays sticky within a drain across a subsequent
	// strict serve on the same mock.
	if err := mm.recordConsumes([]consumeRecord{{
		state: models.MockState{
			Name:         "m-direct-excusal",
			Lifetime:     models.LifetimeSession,
			ReqBodyNoise: map[string][]string{"body.keep": {"1"}},
		},
		served: true,
	}}); err != nil {
		t.Fatalf("recordConsumes strict: %v", err)
	}
	if err := mm.recordConsumes([]consumeRecord{{
		state: models.MockState{
			Name:                    "m-direct-excusal",
			Lifetime:                models.LifetimeSession,
			ServedWithHeaderExcusal: true,
			ReqBodyNoise:            map[string][]string{"body.leaked": {"2"}},
		},
		served: true,
	}}); err != nil {
		t.Fatalf("recordConsumes excused: %v", err)
	}
	if err := mm.recordConsumes([]consumeRecord{{
		state: models.MockState{
			Name:                    "m-direct-excusal",
			Lifetime:                models.LifetimeSession,
			ServedWithHeaderExcusal: false,
			ReqBodyNoise:            map[string][]string{"body.after": {"3"}},
		},
		served: true,
	}}); err != nil {
		t.Fatalf("recordConsumes strict-after: %v", err)
	}
	var directState *models.MockState
	for _, st := range mm.GetConsumedMocks() {
		if st.Name == "m-direct-excusal" {
			cp := st
			directState = &cp
			break
		}
	}
	if directState == nil {
		t.Fatalf("missing m-direct-excusal in GetConsumedMocks")
	}
	if !directState.ServedWithHeaderExcusal {
		t.Fatalf("ServedWithHeaderExcusal must remain sticky within a drain after a later strict serve: %+v", directState)
	}
	if _, ok := directState.ReqBodyNoise["body.leaked"]; ok {
		t.Fatalf("ServedWithHeaderExcusal leaked body.leaked into ReqBodyNoise: %+v", directState.ReqBodyNoise)
	}
	if _, ok := directState.ReqBodyNoise["body.keep"]; !ok {
		t.Fatalf("ServedWithHeaderExcusal dropped prior strict body.keep: %+v", directState.ReqBodyNoise)
	}
	if _, ok := directState.ReqBodyNoise["body.after"]; !ok {
		t.Fatalf("later strict serve after excused serve lost body.after: %+v", directState.ReqBodyNoise)
	}

	// Second drain (strict serve only on the SAME mock): ServedWithHeaderExcusal
	// must NOT outlive drain 1.
	if err := mm.recordConsumes([]consumeRecord{{
		state: models.MockState{
			Name:                    "m-direct-excusal",
			Lifetime:                models.LifetimeSession,
			ServedWithHeaderExcusal: false,
		},
		served: true,
	}}); err != nil {
		t.Fatalf("recordConsumes drain 2 strict: %v", err)
	}
	var drain2State *models.MockState
	for _, st := range mm.GetConsumedMocks() {
		if st.Name == "m-direct-excusal" {
			cp := st
			drain2State = &cp
			break
		}
	}
	if drain2State == nil {
		t.Fatalf("missing m-direct-excusal in drain 2 GetConsumedMocks")
	}
	if drain2State.ServedWithHeaderExcusal {
		t.Fatalf("ServedWithHeaderExcusal outlived its drain into a later strict-only drain: %+v", drain2State)
	}
}

// TestHTTP_ExcusalFlagEndsWithItsDrain verifies through the HTTP matcher that
// an excused serve in drain A sets ServedWithHeaderExcusal=true on drain A,
// while a strict serve of the same reusable recording in drain B reports
// ServedWithHeaderExcusal=false.
func TestHTTP_ExcusalFlagEndsWithItsDrain(t *testing.T) {
	installTestAbsentHeaderNamePolicy(t, allowNonProtectedExceptAccessKey)
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			p := startedDrainProxy(t, 10)
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			p.setMockManager(mm)
			t.Cleanup(func() { p.setMockManager(nil) })

			reusable := makeHTTPTestMock("m-session", "cfg.local", "/v1/cfg",
				map[string]string{"X-Vendor-Span": "span-1"}, `{"ts":1}`,
				map[string]string{"type": "config"}, models.LifetimeSession, t0)
			mm.SetMocksWithWindow(nil, []*models.Mock{reusable}, t0.Add(-time.Second), t0.Add(time.Second))
			p.ContinueTestErrorCapture()

			h := httpint.New(zap.NewNop())
			opts := models.OutgoingOptions{DisableAutoHeaderNoise: true}
			b := `{"ts":1}`

			// Drain A: excused serve sets ServedWithHeaderExcusal=true.
			mm.SetOpenTestAbsentHeaderNames("test-A", nil, nil, nil, []string{"x-vendor-span"})
			reqA := fmt.Sprintf("POST /v1/cfg HTTP/1.1\r\nHost: cfg.local\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(b), b)
			if code, _ := r3SendVia(t, context.Background(), h, p, mm, opts, reqA); code != http.StatusOK {
				t.Fatalf("excused serve got %d, want 200", code)
			}
			var sawA bool
			for _, st := range mm.GetConsumedMocks() {
				if st.Name == "m-session" {
					sawA = true
					if !st.ServedWithHeaderExcusal {
						t.Fatalf("drain A excused serve got ServedWithHeaderExcusal=false, want true")
					}
				}
			}
			if !sawA {
				t.Fatal("m-session missing from drain A")
			}

			// Drain B: strict serve (header present, nothing excused) MUST report false.
			mm.SetOpenTestAbsentHeaderNames("test-B", nil, nil, nil, nil)
			reqB := fmt.Sprintf("POST /v1/cfg HTTP/1.1\r\nHost: cfg.local\r\nContent-Type: application/json\r\nX-Vendor-Span: span-1\r\nContent-Length: %d\r\n\r\n%s", len(b), b)
			if code, _ := r3SendVia(t, context.Background(), h, p, mm, opts, reqB); code != http.StatusOK {
				t.Fatalf("strict serve got %d, want 200", code)
			}
			var sawB bool
			for _, st := range mm.GetConsumedMocks() {
				if st.Name == "m-session" {
					sawB = true
					if st.ServedWithHeaderExcusal {
						t.Fatalf("drain B strict serve reported ServedWithHeaderExcusal=true; flag outlived drain A")
					}
				}
			}
			if !sawB {
				t.Fatal("m-session missing from drain B")
			}
		})
	}
}

// giantCohortTestDB wraps MockManager to route HTTP requests through
// matchGiantLax (via WindowKindActive + HasDeferredGiantCohort) while serving
// the mocks already loaded in MockManager's resident session pool (visited once
// by mergeHTTPGiantChunks).
type giantCohortTestDB struct {
	*MockManager
	streamCalls atomic.Int32
}

func (g *giantCohortTestDB) WindowKindActive(kind models.Kind) bool {
	return kind == models.HTTP
}

func (g *giantCohortTestDB) HasDeferredGiantCohort(kind models.Kind, _ ...string) bool {
	return kind == models.HTTP
}

func (g *giantCohortTestDB) StreamWindowOffHeapCohort(models.Kind, []string, int, func([]*models.Mock) bool) error {
	g.streamCalls.Add(1)
	return nil
}

func (g *giantCohortTestDB) StreamWindowOffHeapCohortPartitioned(
	_ models.Kind,
	_ []string,
	_ int,
	_ func(name string) bool,
	_ func(chunk []*models.Mock) bool,
	between func() bool,
	_ func(chunk []*models.Mock) bool,
) error {
	g.streamCalls.Add(1)
	if between != nil {
		between()
	}
	return nil
}

func (g *giantCohortTestDB) HoldToRound(call integrations.CallRound) (integrations.MockMemDb, func() bool) {
	_, moved := g.MockManager.HoldToRound(call)
	return g, moved
}

// TestHTTP_ExcusedServeTeachesTheRecordingNoNoise verifies across all four lax
// request-body noise detection sites (normal single-body, normal multi-candidate
// fuzzy, giant single-body, and giant multi-candidate fuzzy) that a
// header-excused serve teaches the recording no req_body_noise.
func TestHTTP_ExcusedServeTeachesTheRecordingNoNoise(t *testing.T) {
	installTestAbsentHeaderNamePolicy(t, allowNonProtectedExceptAccessKey)
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)

	assertNoBodyNoiseLearned := func(t *testing.T, mm *MockManager, db integrations.MockMemDb, p *Proxy, targetName string) {
		t.Helper()
		h := httpint.New(zap.NewNop())
		opts := models.OutgoingOptions{DisableAutoHeaderNoise: true, MockNoiseDetection: true}

		mm.SetOpenTestAbsentHeaderNames("test-excused", nil, nil, nil, []string{"x-vendor-span"})
		// Under strict matching by default, un-noised body drift is refused (502)
		// and teaches no noise; an excused serve with matching body serves 200
		// and also teaches no req_body_noise.
		bDrift := `{"ts":1,"req_id":"r1","tag":"beta"}`
		reqDrift := fmt.Sprintf("POST /v1/cfg HTTP/1.1\r\nHost: cfg.local\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(bDrift), bDrift)
		if code, _ := r3SendVia(t, context.Background(), h, p, db, opts, reqDrift); code != http.StatusBadGateway {
			t.Fatalf("un-noised body drift must be refused 502 under strict matching, got %d", code)
		}
		b := `{"ts":1,"req_id":"r1","tag":"alpha"}`
		req := fmt.Sprintf("POST /v1/cfg HTTP/1.1\r\nHost: cfg.local\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(b), b)
		if code, _ := r3SendVia(t, context.Background(), h, p, db, opts, req); code != http.StatusOK {
			t.Fatalf("excused serve got %d, want 200", code)
		}
		for _, st := range mm.GetConsumedMocks() {
			if st.Name == targetName {
				if _, learned := st.ReqBodyNoise["body.req_id"]; learned {
					t.Fatalf("excused serve immediately recorded body.req_id noise on %s: %+v", targetName, st.ReqBodyNoise)
				}
			}
		}

		mm.SetOpenTestAbsentHeaderNames("test-strict-after", nil, nil, nil, nil)
		b2 := `{"ts":1,"req_id":"r1","tag":"alpha"}`
		req2 := fmt.Sprintf("POST /v1/cfg HTTP/1.1\r\nHost: cfg.local\r\nContent-Type: application/json\r\nX-Vendor-Span: span-1\r\nContent-Length: %d\r\n\r\n%s", len(b2), b2)
		if code, _ := r3SendVia(t, context.Background(), h, p, db, models.OutgoingOptions{DisableAutoHeaderNoise: true}, req2); code != http.StatusOK {
			t.Fatalf("strict serve after got %d, want 200", code)
		}
		for _, st := range mm.GetConsumedMocks() {
			if st.Name == targetName {
				if _, learned := st.ReqBodyNoise["body.req_id"]; learned {
					t.Fatalf("header-excused serve taught %s body.req_id; later strict serve carries it: %+v", targetName, st.ReqBodyNoise)
				}
				return
			}
		}
		t.Fatalf("%s not consumed by the strict serve", targetName)
	}

	t.Run("lax_single_body_match", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		p := startedDrainProxy(t, 10)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		p.setMockManager(mm)
		t.Cleanup(func() { p.setMockManager(nil) })

		m1 := makeHTTPTestMock("m-session", "cfg.local", "/v1/cfg",
			map[string]string{"X-Vendor-Span": "span-1"}, `{"ts":1,"req_id":"r1","tag":"alpha"}`,
			map[string]string{"type": "config"}, models.LifetimeSession, t0)
		mm.SetMocksWithWindow(nil, []*models.Mock{m1}, t0.Add(-time.Second), t0.Add(time.Second))
		p.ContinueTestErrorCapture()
		assertNoBodyNoiseLearned(t, mm, mm, p, "m-session")
	})

	t.Run("lax_multi_candidate_fuzzy_match", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		p := startedDrainProxy(t, 10)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		p.setMockManager(mm)
		t.Cleanup(func() { p.setMockManager(nil) })

		m1 := makeHTTPTestMock("m-fuzzy-win", "cfg.local", "/v1/cfg",
			map[string]string{"X-Vendor-Span": "span-1"}, `{"ts":1,"req_id":"r1","tag":"alpha"}`,
			map[string]string{"type": "config"}, models.LifetimeSession, t0)
		m2 := makeHTTPTestMock("m-fuzzy-other", "cfg.local", "/v1/cfg",
			map[string]string{"X-Vendor-Span": "span-1"}, `{"ts":999,"req_id":"zzzz","tag":"omega"}`,
			map[string]string{"type": "config"}, models.LifetimeSession, t0.Add(time.Millisecond))
		mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2}, t0.Add(-time.Second), t0.Add(time.Second))
		p.ContinueTestErrorCapture()
		assertNoBodyNoiseLearned(t, mm, mm, p, "m-fuzzy-win")
	})

	t.Run("giant_lax_single_body_match", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		p := startedDrainProxy(t, 10)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		p.setMockManager(mm)
		t.Cleanup(func() { p.setMockManager(nil) })

		m1 := makeHTTPTestMock("m-giant-single", "cfg.local", "/v1/cfg",
			map[string]string{"X-Vendor-Span": "span-1"}, `{"ts":1,"req_id":"r1","tag":"alpha"}`,
			map[string]string{"type": "config"}, models.LifetimeSession, t0)
		mm.SetMocksWithWindow(nil, []*models.Mock{m1}, t0.Add(-time.Second), t0.Add(time.Second))
		p.ContinueTestErrorCapture()
		gdb := &giantCohortTestDB{MockManager: mm}
		assertNoBodyNoiseLearned(t, mm, gdb, p, "m-giant-single")
		if gdb.streamCalls.Load() == 0 {
			t.Fatal("giant_lax_single_body_match did not route through matchGiantLax")
		}
	})

	t.Run("giant_lax_multi_candidate_fuzzy_match", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		p := startedDrainProxy(t, 10)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		p.setMockManager(mm)
		t.Cleanup(func() { p.setMockManager(nil) })

		m1 := makeHTTPTestMock("m-giant-win", "cfg.local", "/v1/cfg",
			map[string]string{"X-Vendor-Span": "span-1"}, `{"ts":1,"req_id":"r1","tag":"alpha"}`,
			map[string]string{"type": "config"}, models.LifetimeSession, t0)
		m2 := makeHTTPTestMock("m-giant-other", "cfg.local", "/v1/cfg",
			map[string]string{"X-Vendor-Span": "span-1"}, `{"ts":999,"req_id":"zzzz","tag":"omega"}`,
			map[string]string{"type": "config"}, models.LifetimeSession, t0.Add(time.Millisecond))
		mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2}, t0.Add(-time.Second), t0.Add(time.Second))
		p.ContinueTestErrorCapture()
		gdb := &giantCohortTestDB{MockManager: mm}
		assertNoBodyNoiseLearned(t, mm, gdb, p, "m-giant-win")
		if gdb.streamCalls.Load() == 0 {
			t.Fatal("giant_lax_multi_candidate_fuzzy_match did not route through matchGiantLax")
		}
	})
}

// TestPerTestListRefusesGRPCTraceBin verifies grpc-trace-bin remains protected
// at all layers (IsProtectedHeader, ValidateAbsentAgentHeaders, AbsentNameOK,
// and live HTTP matching).
func TestPerTestListRefusesGRPCTraceBin(t *testing.T) {
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	if !models.IsProtectedHeader("grpc-trace-bin") {
		t.Fatal("IsProtectedHeader(grpc-trace-bin) = false, want true")
	}
	if err := (models.MockFilterParams{OpenTestID: "t-1", ExcusedAbsentHeaderNames: []string{"grpc-trace-bin"}}).ValidateAbsentAgentHeaders(); err == nil {
		t.Fatal("ValidateAbsentAgentHeaders must refuse grpc-trace-bin")
	}
	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			p := startedDrainProxy(t, 10)
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			p.setMockManager(mm)
			t.Cleanup(func() { p.setMockManager(nil) })

			mk := makeHTTPTestMock("m-gtb", "svc.local", "/v1/x",
				map[string]string{"Grpc-Trace-Bin": "AAECAwQ="}, `{"a":1}`, nil, models.LifetimePerTest, t0)
			mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
			if proven == "1" {
				mm.ServeExactTest("t-1", []*models.Mock{mk})
			}
			mm.SetOpenTestAbsentHeaderNames("t-1", nil, nil, nil, []string{"grpc-trace-bin"})
			p.ContinueTestErrorCapture()

			if mm.AbsentNameOK("grpc-trace-bin") {
				t.Fatal("AbsentNameOK(grpc-trace-bin) = true, want false")
			}
			b := `{"a":1}`
			req := fmt.Sprintf("POST /v1/x HTTP/1.1\r\nHost: svc.local\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(b), b)
			code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, models.OutgoingOptions{DisableAutoHeaderNoise: true}, req)
			if code == http.StatusOK {
				t.Fatalf("grpc-trace-bin must not be excused by per-test list, got status 200")
			}
		})
	}
}

// TestHTTP_RequestHeaderBucketPolicyHookAndFailClosed verifies:
//   - with no AbsentHeaderNamePolicy registered, even non-protected names in
//     requestheader are refused fail-closed (502)
//   - with a registered policy, allowed names return 200 and entry values are
//     forwarded to the policy (e.g. caller-defined confirmation marker)
//   - policy-denied names (including X-Access-Key, X-Api-Key, Authorization)
//     return 502 regardless of entry values
//   - Rule 1 propagated_headers mark still refuses (502) even when the policy
//     approves the header name
func TestHTTP_RequestHeaderBucketPolicyHookAndFailClosed(t *testing.T) {
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	b := `{"a":1}`
	liveReq := fmt.Sprintf("POST /v1/x HTTP/1.1\r\nHost: svc.local\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(b), b)

	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			t.Run("unregistered_policy_refuses_all_fail_closed", func(t *testing.T) {
				installTestAbsentHeaderNamePolicy(t, nil)
				p := startedDrainProxy(t, 10)
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				p.setMockManager(mm)
				t.Cleanup(func() { p.setMockManager(nil) })

				mk := makeHTTPTestMock("m-unreg", "svc.local", "/v1/x",
					map[string]string{"X-Vendor-Span": "s-1"}, b, nil, models.LifetimePerTest, t0)
				mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
				if proven == "1" {
					mm.ServeExactTest("t-unreg", []*models.Mock{mk})
				}
				p.ContinueTestErrorCapture()

				opts := models.OutgoingOptions{
					DisableAutoHeaderNoise: true,
					NoiseConfig:            map[string]map[string][]string{"requestheader": {"x-vendor-span": {}}},
				}
				code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, liveReq)
				if code != http.StatusBadGateway {
					t.Fatalf("unregistered policy must refuse requestheader x-vendor-span, got %d, want 502", code)
				}
			})

			testPolicy := func(name string, vals []string) bool {
				if name == "x-access-key" || name == "x-api-key" || name == "authorization" || name == "cookie" {
					return false
				}
				if name == "user-agent" || name == "grpc-trace-bin" {
					for _, v := range vals {
						if v == "allow" {
							return true
						}
					}
					return false
				}
				return name == "x-vendor-span"
			}

			t.Run("policy_denied_without_marker_refused", func(t *testing.T) {
				installTestAbsentHeaderNamePolicy(t, testPolicy)
				for _, tc := range []struct {
					wire string
					key  string
				}{
					{"X-Access-Key", "x-access-key"},
					{"X-Api-Key", "x-api-key"},
					{"User-Agent", "user-agent"},
					{"Cookie", "cookie"},
					{"Grpc-Trace-Bin", "grpc-trace-bin"},
				} {
					t.Run(tc.key, func(t *testing.T) {
						p := startedDrainProxy(t, 10)
						mm := NewMockManager(nil, nil, zap.NewNop())
						t.Cleanup(mm.Close)
						p.setMockManager(mm)
						t.Cleanup(func() { p.setMockManager(nil) })

						mk := makeHTTPTestMock("m-prot", "svc.local", "/v1/x",
							map[string]string{tc.wire: "v-1"}, b, nil, models.LifetimePerTest, t0)
						mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
						if proven == "1" {
							mm.ServeExactTest("t-prot", []*models.Mock{mk})
						}
						p.ContinueTestErrorCapture()

						opts := models.OutgoingOptions{
							DisableAutoHeaderNoise: true,
							NoiseConfig:            map[string]map[string][]string{"requestheader": {tc.key: {}}},
						}
						code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, liveReq)
						if code != http.StatusBadGateway {
							t.Fatalf("denied header %q in requestheader got %d, want 502", tc.key, code)
						}
					})
				}
			})

			t.Run("policy_entry_values_honored", func(t *testing.T) {
				installTestAbsentHeaderNamePolicy(t, testPolicy)
				p := startedDrainProxy(t, 10)
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				p.setMockManager(mm)
				t.Cleanup(func() { p.setMockManager(nil) })

				mk := makeHTTPTestMock("m-prot-ok", "svc.local", "/v1/x",
					map[string]string{"User-Agent": "ua-1"}, b, nil, models.LifetimePerTest, t0)
				mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
				if proven == "1" {
					mm.ServeExactTest("t-prot-ok", []*models.Mock{mk})
				}
				p.ContinueTestErrorCapture()

				opts := models.OutgoingOptions{
					DisableAutoHeaderNoise: true,
					NoiseConfig: map[string]map[string][]string{
						"requestheader": {"user-agent": {"allow"}},
					},
				}
				code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, liveReq)
				if code != http.StatusOK {
					t.Fatalf("policy-approved header with entry value got %d, want 200", code)
				}
			})

			t.Run("policy_always_denied_refused_even_with_entry_values", func(t *testing.T) {
				installTestAbsentHeaderNamePolicy(t, testPolicy)
				for _, tc := range []struct {
					wire string
					key  string
				}{
					{"X-Access-Key", "x-access-key"},
					{"X-Api-Key", "x-api-key"},
					{"Authorization", "authorization"},
				} {
					t.Run(tc.key, func(t *testing.T) {
						p := startedDrainProxy(t, 10)
						mm := NewMockManager(nil, nil, zap.NewNop())
						t.Cleanup(mm.Close)
						p.setMockManager(mm)
						t.Cleanup(func() { p.setMockManager(nil) })

						mk := makeHTTPTestMock("m-cred-refused", "svc.local", "/v1/x",
							map[string]string{tc.wire: "secret-1"}, b, nil, models.LifetimePerTest, t0)
						mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
						if proven == "1" {
							mm.ServeExactTest("t-cred-refused", []*models.Mock{mk})
						}
						p.ContinueTestErrorCapture()

						opts := models.OutgoingOptions{
							DisableAutoHeaderNoise: true,
							NoiseConfig: map[string]map[string][]string{
								"requestheader": {tc.key: {"allow"}},
							},
						}
						code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, liveReq)
						if code != http.StatusBadGateway {
							t.Fatalf("always-denied header %q must be refused even with entry value, got %d", tc.key, code)
						}
					})
				}
			})

			t.Run("policy_allowed_without_entry_values_honored", func(t *testing.T) {
				installTestAbsentHeaderNamePolicy(t, testPolicy)
				p := startedDrainProxy(t, 10)
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				p.setMockManager(mm)
				t.Cleanup(func() { p.setMockManager(nil) })

				mk := makeHTTPTestMock("m-nonprot-ok", "svc.local", "/v1/x",
					map[string]string{"X-Vendor-Span": "s-1"}, b, nil, models.LifetimePerTest, t0)
				mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
				if proven == "1" {
					mm.ServeExactTest("t-nonprot-ok", []*models.Mock{mk})
				}
				p.ContinueTestErrorCapture()

				opts := models.OutgoingOptions{
					DisableAutoHeaderNoise: true,
					NoiseConfig: map[string]map[string][]string{
						"requestheader": {"x-vendor-span": {}},
					},
				}
				code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, liveReq)
				if code != http.StatusOK {
					t.Fatalf("policy-allowed header without entry value got %d, want 200", code)
				}
			})

			t.Run("rule1_propagated_still_refuses_even_when_policy_approves", func(t *testing.T) {
				installTestAbsentHeaderNamePolicy(t, testPolicy)
				p := startedDrainProxy(t, 10)
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				p.setMockManager(mm)
				t.Cleanup(func() { p.setMockManager(nil) })

				mk := makeHTTPTestMock("m-r1-confirmed", "svc.local", "/v1/x",
					map[string]string{"User-Agent": "ua-1"}, b,
					map[string]string{models.MetadataPropagatedHeaders: "user-agent"},
					models.LifetimePerTest, t0)
				mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
				if proven == "1" {
					mm.ServeExactTest("t-r1-confirmed", []*models.Mock{mk})
				}
				p.ContinueTestErrorCapture()

				opts := models.OutgoingOptions{
					DisableAutoHeaderNoise: true,
					NoiseConfig: map[string]map[string][]string{
						"requestheader": {"user-agent": {"allow"}},
					},
				}
				code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, liveReq)
				if code != http.StatusBadGateway {
					t.Fatalf("Rule 1 propagated_headers mark must still refuse even when policy approves, got %d", code)
				}
			})
		})
	}
}

// TestMockManager_ExcusedAbsentHeaderNames_ClearedByStagingPoolAndWindowClose
// verifies that per-test ExcusedAbsentHeaderNames hold only for the currently
// open test and are cleared by staging, pool/between-test clears, and
// CloseActiveTestWindow in both KEPLOY_PROVEN modes.
func TestMockManager_ExcusedAbsentHeaderNames_ClearedByStagingPoolAndWindowClose(t *testing.T) {
	installTestAbsentHeaderNamePolicy(t, allowNonProtectedExceptAccessKey)
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)

	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			body := `{"ok":true}`
			missingHdrReq := fmt.Sprintf("POST /v1/cfg HTTP/1.1\r\nHost: cfg.local\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
			opts := models.OutgoingOptions{DisableAutoHeaderNoise: true}

			newFixture := func(t *testing.T) (*Proxy, *MockManager, integrations.Integrations) {
				t.Helper()
				p := startedDrainProxy(t, 10)
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				p.setMockManager(mm)
				t.Cleanup(func() { p.setMockManager(nil) })
				mk := makeHTTPTestMock("m-clear", "cfg.local", "/v1/cfg",
					map[string]string{"X-Vendor-Span": "span-1"}, body,
					map[string]string{"type": "config"}, models.LifetimeSession, t0)
				mm.SetMocksWithWindow(nil, []*models.Mock{mk}, t0.Add(-time.Second), t0.Add(time.Second))
				p.ContinueTestErrorCapture()
				return p, mm, httpint.New(zap.NewNop())
			}

			t.Run("cleared_by_staging_clear", func(t *testing.T) {
				p, mm, h := newFixture(t)
				mm.SetOpenTestAbsentHeaderNames("test-1", nil, nil, nil, []string{"x-vendor-span"})
				if !mm.AbsentNameOK("x-vendor-span") {
					t.Fatal("AbsentNameOK should be true while test-1 is open")
				}
				if code, _ := r3SendVia(t, context.Background(), h, p, mm, opts, missingHdrReq); code != http.StatusOK {
					t.Fatalf("open test excused call got %d, want 200", code)
				}
				// Staging reset clears open-test absent header names.
				mm.SetOpenTestAbsentHeaderNames("", nil, nil, nil, nil)
				if mm.AbsentNameOK("x-vendor-span") {
					t.Fatal("AbsentNameOK leaked x-vendor-span after staging clear")
				}
				if code, _ := r3SendVia(t, context.Background(), h, p, mm, opts, missingHdrReq); code == http.StatusOK {
					t.Fatal("call missing X-Vendor-Span matched after staging clear")
				}
			})

			t.Run("cleared_by_pool_between_test_clear", func(t *testing.T) {
				p, mm, h := newFixture(t)
				mm.SetOpenTestAbsentHeaderNames("test-1", nil, nil, nil, []string{"x-vendor-span"})
				if !mm.AbsentNameOK("x-vendor-span") {
					t.Fatal("AbsentNameOK should be true while test-1 is open")
				}
				// Pool / between-test clear via SetOpenTestAbsentAgentHeaders.
				mm.SetOpenTestAbsentAgentHeaders(nil, nil, nil)
				if mm.AbsentNameOK("x-vendor-span") {
					t.Fatal("AbsentNameOK leaked x-vendor-span after pool clear")
				}
				if code, _ := r3SendVia(t, context.Background(), h, p, mm, opts, missingHdrReq); code == http.StatusOK {
					t.Fatal("call missing X-Vendor-Span matched after pool clear")
				}
			})

			t.Run("cleared_by_CloseActiveTestWindow", func(t *testing.T) {
				p, mm, h := newFixture(t)
				mm.SetOpenTestAbsentHeaderNames("test-1", nil, nil, nil, []string{"x-vendor-span"})
				if !mm.AbsentNameOK("x-vendor-span") {
					t.Fatal("AbsentNameOK should be true while test-1 is open")
				}
				mm.CloseActiveTestWindow()
				if mm.AbsentNameOK("x-vendor-span") {
					t.Fatal("AbsentNameOK leaked x-vendor-span after CloseActiveTestWindow")
				}
				if code, _ := r3SendVia(t, context.Background(), h, p, mm, opts, missingHdrReq); code == http.StatusOK {
					t.Fatal("call missing X-Vendor-Span matched after CloseActiveTestWindow")
				}
			})
		})
	}
}

// TestMockManager_ProtectedHeadersRefusedInExcusedAbsentHeaderNames verifies
// defense-in-depth fail-closed refusal of protected headers in both
// SetOpenTestAbsentHeaderNames (normalizeAbsentHeaderKeys) and AbsentNameOK.
func TestMockManager_ProtectedHeadersRefusedInExcusedAbsentHeaderNames(t *testing.T) {
	disallowed := []string{"authorization", "cookie", "x-api-key", "x-access-key", "x-csrf-token"}
	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)

			// With no policy registered, even ordinary names are refused fail-closed.
			installTestAbsentHeaderNamePolicy(t, nil)
			mm.SetOpenTestAbsentHeaderNames("test-unreg", nil, nil, nil, []string{"x-vendor-span", "x-access-key"})
			if mm.AbsentNameOK("x-vendor-span") || mm.AbsentNameOK("x-access-key") {
				t.Fatal("unregistered policy must refuse all names in SetOpenTestAbsentHeaderNames")
			}
			mm.openTestAbsent.Store(&openTestAbsentHeaders{
				testID:       "test-unreg-direct",
				excusedNames: map[string]struct{}{"x-vendor-span": {}},
			})
			if mm.AbsentNameOK("x-vendor-span") {
				t.Fatal("unregistered policy must refuse all names in AbsentNameOK")
			}

			installTestAbsentHeaderNamePolicy(t, allowNonProtectedExceptAccessKey)
			input := append(slices.Clone(disallowed), "x-vendor-span")
			mm.SetOpenTestAbsentHeaderNames("test-prot", nil, nil, nil, input)
			if !mm.AbsentNameOK("x-vendor-span") {
				t.Fatal("allowed x-vendor-span should be accepted")
			}
			snap := mm.openTestAbsent.Load()
			for _, pName := range disallowed {
				if snap != nil {
					if _, stored := snap.excusedNames[pName]; stored {
						t.Errorf("SetOpenTestAbsentHeaderNames stored disallowed header %q in snapshot", pName)
					}
				}
				if mm.AbsentNameOK(pName) {
					t.Errorf("SetOpenTestAbsentHeaderNames accepted disallowed header %q", pName)
				}
			}

			// Even if a snapshot somehow contained disallowed keys directly,
			// AbsentNameOK must refuse them fail-closed.
			rawMap := map[string]struct{}{"x-vendor-span": {}}
			for _, pName := range disallowed {
				rawMap[pName] = struct{}{}
			}
			mm.openTestAbsent.Store(&openTestAbsentHeaders{
				testID:       "test-prot-direct",
				excusedNames: rawMap,
			})
			if !mm.AbsentNameOK("x-vendor-span") {
				t.Fatal("allowed x-vendor-span should remain true on direct snapshot")
			}
			for _, pName := range disallowed {
				if mm.AbsentNameOK(pName) {
					t.Errorf("AbsentNameOK failed open for disallowed header %q", pName)
				}
			}
		})
	}
}

// TestHeldScopeAndScopedMockDbForwardAbsentCapabilities verifies forwarding
// tables for heldScope (including fail-closed after staging moves) and scopedMockDb.
func TestHeldScopeAndScopedMockDbForwardAbsentCapabilities(t *testing.T) {
	installTestAbsentHeaderNamePolicy(t, allowNonProtectedExceptAccessKey)
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	mk := makeHTTPTestMock("m-wrap", "api.local", "/v1/x",
		map[string]string{"X-Trace": "rec-v", "X-Vendor": "v"},
		`{}`,
		map[string]string{models.MetadataPropagatedHeaders: "x-trace"},
		models.LifetimePerTest, t0)
	mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
	mm.SetOpenTestAbsentHeaderNames("test-wrap", map[string]string{"x-trace": "other-v"}, nil, nil, []string{"x-vendor"})

	// scopedMockDb forwards all absent capabilities.
	scoped := &scopedMockDb{MockMemDb: mm}
	if fn := integrations.AbsentNamesFor(scoped); fn == nil || !fn("x-vendor") || fn("x-other") {
		t.Fatal("scopedMockDb did not forward AbsentNameOK")
	}
	if vf := integrations.AbsentVerdictFor(scoped, mk); vf == nil || vf("x-trace", "rec-v") != integrations.AbsentVerdictRefused {
		t.Fatal("scopedMockDb did not forward AbsentVerdict Refused")
	}
	integrations.RecordExcusedAbsentHeaderNames(scoped, mk, []models.ExcusedAbsentHeader{{Name: "x-vendor", Source: models.ExcusedAbsentHeaderSourceList, Host: "api.local"}})
	if got := mm.DrainExcusedAbsentHeaderNames("test-wrap"); len(got) != 1 || got[0].Name != "x-vendor" {
		t.Fatalf("scopedMockDb did not forward RecordExcusedAbsentHeaderNames: %+v", got)
	}

	// heldScope forwards before staging moves, and fails closed once staging moves.
	call := mm.MarkCallRound()
	heldDb, _ := mm.HoldToRound(call)
	if fn := integrations.AbsentNamesFor(heldDb); fn == nil || !fn("x-vendor") {
		t.Fatal("heldScope did not forward AbsentNameOK before staging move")
	}
	if vf := integrations.AbsentVerdictFor(heldDb, mk); vf == nil || vf("x-trace", "rec-v") != integrations.AbsentVerdictRefused {
		t.Fatal("heldScope did not forward AbsentVerdict before staging move")
	}

	// Move staging epoch (new set staging at BaseTime) -> heldScope must fail closed.
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Second))
	mm.SetOpenTestAbsentHeaderNames("test-after-stage", nil, nil, nil, []string{"x-vendor"})
	if fn := integrations.AbsentNamesFor(heldDb); fn != nil && fn("x-vendor") {
		t.Fatal("heldScope must fail closed for AbsentNameOK after staging moves")
	}
	if vf := integrations.AbsentVerdictFor(heldDb, mk); vf != nil {
		t.Fatal("heldScope must fail closed for AbsentVerdict after staging moves")
	}
	integrations.RecordExcusedAbsentHeaderNames(heldDb, mk, []models.ExcusedAbsentHeader{{Name: "x-vendor", Source: models.ExcusedAbsentHeaderSourceList, Host: "api.local"}})
	if got := mm.DrainExcusedAbsentHeaderNames("test-after-stage"); len(got) != 0 {
		t.Fatalf("heldScope must ignore RecordExcusedAbsentHeaderNames after staging moves, got %+v", got)
	}
}

// TestBootScopeMissCarriesClosestMockAndFieldDiffs proves an outgoing HTTP call
// made outside any test (during app boot before the first test opens) that
// misses a staged boot/session mock produces an UnmatchedCall carrying
// BeforeSet=true, ClosestMock, and FieldDiffs (header.<name> missing_in_live),
// and that OutsideTestMissesOf preserves them.
func TestBootScopeMissCarriesClosestMockAndFieldDiffs(t *testing.T) {
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			p := startedDrainProxy(t, 10)
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			p.setMockManager(mm)
			t.Cleanup(func() { p.setMockManager(nil) })

			bootMock := makeHTTPTestMock("mock-boot-cfg", "cfg.local", "/v1/bootstrap",
				map[string]string{"X-Boot-Span": "boot-1"},
				`{"boot":true}`,
				map[string]string{"type": "config"},
				models.LifetimeSession, t0)
			// Stage mocks without opening any test (boot scope: activeTestErrors == nil).
			mm.SetMocksWithWindow(nil, []*models.Mock{bootMock}, models.BaseTime, t0.Add(time.Hour))

			liveReq := "POST /v1/bootstrap HTTP/1.1\r\nHost: cfg.local\r\nContent-Type: application/json\r\nContent-Length: 13\r\n\r\n{\"boot\":true}"
			code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, models.OutgoingOptions{DisableAutoHeaderNoise: true}, liveReq)
			if code != http.StatusBadGateway {
				t.Fatalf("boot miss got status %d, want 502", code)
			}

			// Boot miss happens while no test is open; opening the first test's
			// capture window carries it as BeforeSet=true with ClosestMock and
			// FieldDiffs intact.
			p.BeginTestErrorCapture()
			errs, err := p.GetMockErrors(context.Background())
			if err != nil {
				t.Fatalf("GetMockErrors failed: %v", err)
			}
			if len(errs) == 0 {
				t.Fatal("expected boot-scope UnmatchedCall from GetMockErrors, got none")
			}
			u := errs[0]
			if !u.BeforeSet {
				t.Errorf("boot miss BeforeSet = false, want true: %+v", u)
			}
			if u.ClosestMock != "mock-boot-cfg" {
				t.Errorf("boot miss ClosestMock = %q, want mock-boot-cfg", u.ClosestMock)
			}
			foundHeaderDiff := false
			for _, d := range u.FieldDiffs {
				if (d.Path == "header.X-Boot-Span" || d.Path == "header.x-boot-span") && d.Kind == models.DiffKindMissingInLive {
					foundHeaderDiff = true
				}
			}
			if !foundHeaderDiff {
				t.Fatalf("boot miss FieldDiffs = %+v, want missing_in_live diff for header X-Boot-Span", u.FieldDiffs)
			}

			outside := models.OutsideTestMissesOf(errs)
			if len(outside) != 1 || outside[0].ClosestMock != "mock-boot-cfg" || len(outside[0].FieldDiffs) == 0 {
				t.Fatalf("OutsideTestMissesOf did not preserve ClosestMock/FieldDiffs: %+v", outside)
			}
		})
	}
}

// TestProductionStoreAbsentNamesFastPath verifies that MockManager's own
// HasAbsentNames keeps AbsentNamesFor nil (0 allocs) whenever no unprotected
// name is open, including a test opened with only an ID or only Rule 1 sets,
// and a list holding only protected names.
func TestProductionStoreAbsentNamesFastPath(t *testing.T) {
	installTestAbsentHeaderNamePolicy(t, allowNonProtectedExceptAccessKey)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	check := func(label string, wantNil bool) {
		t.Helper()
		fn := integrations.AbsentNamesFor(mm)
		scoped := integrations.AbsentNamesFor(&scopedMockDb{MockMemDb: mm})
		allocs := testing.AllocsPerRun(100, func() { _ = integrations.AbsentNamesFor(mm) })
		if (fn == nil) != wantNil || (scoped == nil) != wantNil {
			t.Errorf("%s: AbsentNamesFor nil=%v scoped nil=%v, want nil=%v", label, fn == nil, scoped == nil, wantNil)
		}
		if wantNil && allocs != 0 {
			t.Errorf("%s: AbsentNamesFor allocates %v on default path", label, allocs)
		}
	}
	check("no-snapshot", true)
	mm.SetOpenTestAbsentHeaderNames("t-1", nil, nil, nil, nil)
	check("test-id-only", true)
	mm.SetOpenTestAbsentHeaderNames("t-2", map[string]string{"x-prop": "v"}, nil, []string{"x-minted"}, nil)
	check("rule1-sets-only", true)
	mm.SetOpenTestAbsentHeaderNames("t-3", nil, nil, nil, []string{"Authorization", "grpc-trace-bin", " "})
	check("protected-only-list", true)
	mm.SetOpenTestAbsentHeaderNames("t-4", nil, nil, nil, []string{"X-Vendor-Span"})
	check("unprotected-list", false)
	if fn := integrations.AbsentNamesFor(mm); fn == nil || !fn("x-vendor-span") {
		t.Errorf("list x-vendor-span not honoured")
	}
	mm.SetOpenTestAbsentHeaderNames("", nil, nil, nil, nil)
	check("cleared", true)
}

// TestHTTP_GiantStrictBucketAttribution verifies that in a giant cohort
// under strict mode, a header excused via the requestheader bucket records
// drained bucket attribution on the open test.
func TestHTTP_GiantStrictBucketAttribution(t *testing.T) {
	installTestAbsentHeaderNamePolicy(t, allowNonProtectedExceptAccessKey)
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			p := startedDrainProxy(t, 10)
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			p.setMockManager(mm)
			t.Cleanup(func() { p.setMockManager(nil) })

			m1 := makeHTTPTestMock("m-giant-strict", "svc.local", "/v1/strict",
				map[string]string{"X-Vendor-Bucket": "val-1"}, `{"k":1}`,
				nil, models.LifetimePerTest, t0)
			mm.SetMocksWithWindow([]*models.Mock{m1}, nil, t0.Add(-time.Second), t0.Add(time.Second))
			if proven == "1" {
				mm.ServeExactTest("t-giant-strict", []*models.Mock{m1})
			}
			mm.SetOpenTestAbsentHeaderNames("t-giant-strict", nil, nil, nil, nil)
			p.ContinueTestErrorCapture()

			gdb := &giantCohortTestDB{MockManager: mm}
			opts := models.OutgoingOptions{
				DisableAutoHeaderNoise: true,
				NoiseConfig: map[string]map[string][]string{
					"requestheader": {"x-vendor-bucket": {}},
				},
			}
			b := `{"k":1}`
			req := fmt.Sprintf("POST /v1/strict HTTP/1.1\r\nHost: svc.local\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(b), b)
			code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, gdb, opts, req)
			if code != http.StatusOK {
				t.Fatalf("giant strict bucket serve got %d, want 200", code)
			}
			if gdb.streamCalls.Load() == 0 {
				t.Fatal("giant strict test did not route through giant streaming matcher")
			}
			drained := mm.DrainExcusedAbsentHeaderNames("t-giant-strict")
			if len(drained) != 1 || drained[0].Name != "x-vendor-bucket" || drained[0].Source != models.ExcusedAbsentHeaderSourceBucket {
				t.Fatalf("giant strict drained attribution = %+v, want [{Name:x-vendor-bucket Source:bucket}]", drained)
			}
		})
	}
}

// TestShippedRulesStillExcuseHeadersEndingInKey verifies that shipped
// value-checked Rules 1-3 continue excusing headers whose names merely end in
// -key (such as env-derived config keys or propagated partition keys).
func TestShippedRulesStillExcuseHeadersEndingInKey(t *testing.T) {
	envrewrite.Register(permissiveOutgoingHeaderMatcher{}, nil)
	t.Cleanup(func() { envrewrite.Register(nil, nil) })

	runCall := func(t *testing.T, proven, hdr, val string, meta map[string]string, rewrites []models.EnvRewrite, open func(*MockManager)) int {
		t.Helper()
		t.Setenv(provenswitch.Env, proven)
		t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
		p := startedDrainProxy(t, 10)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		p.setMockManager(mm)
		t.Cleanup(func() { p.setMockManager(nil) })

		mk := makeHTTPTestMock("m-shipped", "svc.local", "/v1/x",
			map[string]string{hdr: val}, `{"id":1}`, meta, models.LifetimePerTest, t0)
		mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
		if proven == "1" {
			mm.ServeExactTest("t-shipped", []*models.Mock{mk})
		}
		if open != nil {
			open(mm)
		}
		p.ContinueTestErrorCapture()
		ctx := models.WithEnvRewrites(context.Background(), rewrites)
		req := "POST /v1/x HTTP/1.1\r\nHost: svc.local\r\nContent-Type: application/json\r\nContent-Length: 8\r\n\r\n" + `{"id":1}`
		code, _ := r3SendVia(t, ctx, httpint.New(zap.NewNop()), p, mm, models.OutgoingOptions{DisableAutoHeaderNoise: true}, req)
		return code
	}

	for _, proven := range []string{"", "1"} {
		for _, hdr := range []string{"X-Config-Env-Status-Flag", "X-Config-Env-Status-Key"} {
			lh := strings.ToLower(hdr)
			t.Run("proven="+proven+"/rule2_emptied/"+hdr, func(t *testing.T) {
				if code := runCall(t, proven, hdr, "status.example/done", nil, []models.EnvRewrite{{Key: "STATUS_X", Recorded: "status.example/done", Replayed: "", Kind: models.EnvRewriteKindEnv}}, nil); code != http.StatusOK {
					t.Fatalf("Rule 2 emptied %s got %d, want 200", hdr, code)
				}
			})
			t.Run("proven="+proven+"/rule3_stamped/"+hdr, func(t *testing.T) {
				if code := runCall(t, proven, hdr, "status.example/done", map[string]string{"env_header_key": lh}, []models.EnvRewrite{{Key: "OTHER", Recorded: "a", Replayed: "b", Kind: models.EnvRewriteKindEnv}}, nil); code != http.StatusOK {
					t.Fatalf("Rule 3 stamped %s got %d, want 200", hdr, code)
				}
			})
		}
		for _, hdr := range []string{"X-Partition-Id", "X-Partition-Key"} {
			lh := strings.ToLower(hdr)
			t.Run("proven="+proven+"/rule1_propagated/"+hdr, func(t *testing.T) {
				if code := runCall(t, proven, hdr, "p-7", map[string]string{models.MetadataPropagatedHeaders: lh}, nil, func(mm *MockManager) {
					mm.SetOpenTestAbsentAgentHeaders(map[string]string{hdr: "p-7"}, nil, nil)
				}); code != http.StatusOK {
					t.Fatalf("Rule 1 propagated %s got %d, want 200", hdr, code)
				}
			})
		}
	}
}

// TestHTTP_RequestHeaderBucketPolicyReRegistrationAfterStart verifies that
// registering, replacing, or clearing AbsentHeaderNamePolicy after the first
// request invalidates the requestNoiseFor memo immediately so unchanged
// OutgoingOptions never serve a stale bucket decision (neither failing open
// after Register(nil)/stricter policy nor staying stuck closed after late
// registration).
func TestHTTP_RequestHeaderBucketPolicyReRegistrationAfterStart(t *testing.T) {
	t.Cleanup(func() { models.RegisterAbsentHeaderNamePolicy(nil) })
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	b := `{"a":1}`
	liveReq := fmt.Sprintf("POST /v1/x HTTP/1.1\r\nHost: svc.local\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(b), b)
	opts := models.OutgoingOptions{
		DisableAutoHeaderNoise: true,
		NoiseConfig:            map[string]map[string][]string{"requestheader": {"x-vendor-span": {}}},
	}

	allow := func(name string, _ []string) bool { return name == "x-vendor-span" }
	deny := func(string, []string) bool { return false }

	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			sendBucket := func() int {
				p := startedDrainProxy(t, 10)
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				p.setMockManager(mm)
				t.Cleanup(func() { p.setMockManager(nil) })
				mk := makeHTTPTestMock("m-rereg", "svc.local", "/v1/x",
					map[string]string{"X-Vendor-Span": "s-1"}, b, nil, models.LifetimePerTest, t0)
				mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
				if proven == "1" {
					mm.ServeExactTest("t-rereg", []*models.Mock{mk})
				}
				p.ContinueTestErrorCapture()
				code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, opts, liveReq)
				return code
			}

			// 1. Unregistered -> 502, then late Register(allow) -> 200 with identical opts.
			models.RegisterAbsentHeaderNamePolicy(nil)
			if got := sendBucket(); got != http.StatusBadGateway {
				t.Fatalf("unregistered got %d, want 502", got)
			}
			models.RegisterAbsentHeaderNamePolicy(allow)
			if got := sendBucket(); got != http.StatusOK {
				t.Fatalf("after late Register(allow) got %d, want 200", got)
			}

			// 2. Register(nil) immediately restores fail-closed (502) with nothing in between.
			models.RegisterAbsentHeaderNamePolicy(nil)
			if got := sendBucket(); got != http.StatusBadGateway {
				t.Fatalf("after Register(nil) got %d, want 502", got)
			}

			// 3. Register(allow) -> 200, then stricter policy -> 502 with nothing in between.
			models.RegisterAbsentHeaderNamePolicy(allow)
			if got := sendBucket(); got != http.StatusOK {
				t.Fatalf("after re-Register(allow) got %d, want 200", got)
			}
			models.RegisterAbsentHeaderNamePolicy(deny)
			if got := sendBucket(); got != http.StatusBadGateway {
				t.Fatalf("after stricter Register(deny) got %d, want 502", got)
			}
			models.RegisterAbsentHeaderNamePolicy(nil)
		})
	}
}
