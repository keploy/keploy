package routes

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/service/agent"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type noConnsHooks struct {
	coreAgent.Hooks
}

func (noConnsHooks) MarkProxyListener(syscall.RawConn) error { return nil }
func (noConnsHooks) ProxyConnPair(syscall.RawConn) (coreAgent.ProxyConnPairing, error) {
	return coreAgent.ProxyConnPairing{}, errors.New("no connection was counted")
}
func (noConnsHooks) ProxyConnsEstablished(context.Context) (uint64, error) { return 0, nil }
func (noConnsHooks) AppConnsEstablished(context.Context) (uint64, error)   { return 0, nil }
func (noConnsHooks) AppConnsSettled() (uint64, error)                      { return 0, nil }
func (noConnsHooks) WaitAppConnsSettled(context.Context, uint64) error     { return nil }

var _ coreAgent.ProxyConnsReporter = noConnsHooks{}

// absentExactProxy wraps MockManager and implements the optional proxy
// capabilities used by service/agent.Agent for exact serving tests.
type absentExactProxy struct {
	coreAgent.Proxy
	mm *proxyPkg.MockManager
}

func (*absentExactProxy) InFlightChanged() <-chan struct{}               { return make(chan struct{}) }
func (*absentExactProxy) InFlightPendingProgress(bool) map[uint64]uint64 { return nil }
func (*absentExactProxy) InFlightState(bool) (int, []string)             { return 0, nil }
func (*absentExactProxy) Accepted() (uint64, error)                      { return 0, nil }
func (*absentExactProxy) WaitAccepted(context.Context, uint64) error     { return nil }
func (*absentExactProxy) ListenDrops() (models.ListenDrops, error)       { return models.ListenDrops{}, nil }
func (*absentExactProxy) WaitPairedBytes(context.Context, uint64) error  { return nil }
func (*absentExactProxy) PairedBytesProgress() uint64                    { return 0 }

func (p *absentExactProxy) SetMocks(_ context.Context, filtered, unfiltered []*models.Mock) error {
	p.mm.SetFilteredMocks(filtered)
	p.mm.SetUnFilteredMocks(unfiltered)
	return nil
}

func (p *absentExactProxy) SetMocksWithWindow(_ context.Context, filtered, unfiltered []*models.Mock, start, end time.Time) error {
	p.mm.SetMocksWithWindow(filtered, unfiltered, start, end)
	return nil
}

func (p *absentExactProxy) OpenTestWithWindow(_ context.Context, filtered, unfiltered []*models.Mock, start, end time.Time, given []models.VariableBinding) error {
	p.mm.OpenTestWithWindow(filtered, unfiltered, start, end, given)
	return nil
}

func (p *absentExactProxy) ServeExactPool(key string, names []string) error {
	p.mm.ServeExactPool(key, names)
	return nil
}

func (p *absentExactProxy) ServeExactPoolAhead(key string, names []string, ahead []*models.Mock) error {
	p.mm.ServeExactPool(key, names, ahead...)
	return nil
}

func (p *absentExactProxy) ServeExactTest(test string, owned []*models.Mock) error {
	p.mm.ServeExactTest(test, owned)
	return nil
}

func (p *absentExactProxy) OpenExactTest(test string, owned []*models.Mock, given []models.VariableBinding) error {
	p.mm.OpenExactTest(test, owned, given)
	return nil
}

func (p *absentExactProxy) ExactTestOutcome() (string, []string, []string, bool) {
	return p.mm.ExactTestOutcome()
}

func (p *absentExactProxy) SetOpenTestAbsentPropagated(headers map[string]string) {
	p.mm.SetOpenTestAbsentPropagated(headers)
}

func (p *absentExactProxy) SetOpenTestAbsentAgentHeaders(propagated, hopMinted map[string]string, mintedKeys []string) {
	p.mm.SetOpenTestAbsentAgentHeaders(propagated, hopMinted, mintedKeys)
}

func (p *absentExactProxy) CloseActiveTestWindow(_ string) {
	p.mm.CloseActiveTestWindow()
}

var (
	_ coreAgent.ExactServer                   = (*absentExactProxy)(nil)
	_ coreAgent.InFlightReader                = (*absentExactProxy)(nil)
	_ coreAgent.AcceptCounter                 = (*absentExactProxy)(nil)
	_ coreAgent.PairedBytesWaiter             = (*absentExactProxy)(nil)
	_ coreAgent.AbsentPropagatedHeadersSetter = (*absentExactProxy)(nil)
	_ coreAgent.AbsentAgentHeadersSetter      = (*absentExactProxy)(nil)
)

// Absent agent headers on set staging (non-proven or proven) or ExactServing
// pool calls (!BeginsTestVariables()) MUST be refused with 422 and no ack header.
func TestUpdateMockParamsRefusesAbsentPropagatedHeadersWhenNotOpeningTest(t *testing.T) {
	cases := []struct {
		name   string
		proven string
		body   string
	}{
		{
			name:   "non_proven_set_staging",
			proven: "0",
			body:   `{"filterParams":{"afterTime":"2000-01-01T00:00:00Z","beforeTime":"2026-10-01T11:00:00Z","absentPropagatedHeaders":{"x-tenant-id":"A"}}}`,
		},
		{
			name:   "proven_exact_stage",
			proven: "1",
			body:   `{"filterParams":{"exact":{"stage":true,"pool":["m1"]},"absentPropagatedHeaders":{"x-tenant-id":"A"}}}`,
		},
		{
			name:   "proven_exact_pool",
			proven: "1",
			body:   `{"filterParams":{"exact":{"ahead":["m2"]},"absentPropagatedHeaders":{"x-tenant-id":"A"}}}`,
		},
		{
			name:   "non_proven_set_staging_hop_minted",
			proven: "",
			body:   `{"filterParams":{"afterTime":"2000-01-01T00:00:00Z","beforeTime":"2026-10-01T11:00:00Z","absentHopMintedHeaders":{"x-route-chain":"r1"}}}`,
		},
		{
			name:   "proven_exact_stage_hop_minted",
			proven: "1",
			body:   `{"filterParams":{"exact":{"stage":true,"pool":["m1"]},"absentHopMintedHeaders":{"x-route-chain":"r1"}}}`,
		},
		{
			name:   "proven_exact_pool_hop_minted",
			proven: "1",
			body:   `{"filterParams":{"exact":{"ahead":["m2"]},"absentHopMintedHeaders":{"x-route-chain":"r1"}}}`,
		},
		{
			name:   "non_proven_set_staging_minted_keys",
			proven: "",
			body:   `{"filterParams":{"afterTime":"2000-01-01T00:00:00Z","beforeTime":"2026-10-01T11:00:00Z","absentMintedAgentKeys":["x-sampled"]}}`,
		},
		{
			name:   "proven_exact_stage_minted_keys",
			proven: "1",
			body:   `{"filterParams":{"exact":{"stage":true,"pool":["m1"]},"absentMintedAgentKeys":["x-sampled"]}}`,
		},
		{
			name:   "proven_exact_pool_minted_keys",
			proven: "1",
			body:   `{"filterParams":{"exact":{"ahead":["m2"]},"absentMintedAgentKeys":["x-sampled"]}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, tc.proven)
			var events []string
			a := &Agent{logger: zap.NewNop(), svc: paramsSvc{events: &events}}
			rec := httptest.NewRecorder()
			a.UpdateMockParams(rec, httptest.NewRequest(http.MethodPost, "/agent/updatemockparams", strings.NewReader(tc.body)))
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422 (body: %s)", rec.Code, rec.Body.String())
			}
			if ack := rec.Header().Get(models.AbsentPropagatedHeadersAckHeader); ack != "" {
				t.Fatalf("refused 422 call must not set ack header, got %q", ack)
			}
			if len(events) != 0 {
				t.Fatalf("refused call must not invoke service, got events %v", events)
			}
		})
	}
}

func TestUpdateMockParamsRefusesMalformedAndOverLimitAbsentHeaders(t *testing.T) {
	manyKeys := make([]string, models.MaxAbsentAgentHeaderCount+1)
	for i := range manyKeys {
		manyKeys[i] = `"x-k-` + strings.Repeat("a", 2) + string(rune('a'+(i%26))) + string(rune('a'+((i/26)%26))) + `"`
	}
	overCountBody := `{"filterParams":{"afterTime":"2026-10-01T10:00:00Z","beforeTime":"2026-10-01T10:00:01Z","absentMintedAgentKeys":[` + strings.Join(manyKeys, ",") + `]}}`
	overValBody := `{"filterParams":{"afterTime":"2026-10-01T10:00:00Z","beforeTime":"2026-10-01T10:00:01Z","absentPropagatedHeaders":{"x-tenant-id":"` + strings.Repeat("v", models.MaxAbsentHeaderValueBytes+1) + `"}}}`

	cases := []struct {
		name   string
		proven string
		body   string
	}{
		{
			name:   "malformed_pseudo_header_minted",
			proven: "1",
			body:   `{"filterParams":{"exact":{"test":"test-a","owned":["m1"]},"absentMintedAgentKeys":[":authority"]}}`,
		},
		{
			name:   "malformed_empty_key",
			proven: "1",
			body:   `{"filterParams":{"exact":{"test":"test-a","owned":["m1"]},"absentPropagatedHeaders":{"":"A"}}}`,
		},
		{
			name:   "malformed_whitespace_key",
			proven: "1",
			body:   `{"filterParams":{"exact":{"test":"test-a","owned":["m1"]},"absentMintedAgentKeys":["x tenant"]}}`,
		},
		{
			name:   "malformed_crlf_key",
			proven: "1",
			body:   `{"filterParams":{"exact":{"test":"test-a","owned":["m1"]},"absentHopMintedHeaders":{"x-bad\r\n":"v"}}}`,
		},
		{
			name:   "empty_propagated_value",
			proven: "1",
			body:   `{"filterParams":{"exact":{"test":"test-a","owned":["m1"]},"absentPropagatedHeaders":{"x-tenant-id":"   "}}}`,
		},
		{
			name:   "empty_hop_minted_value",
			proven: "",
			body:   `{"filterParams":{"afterTime":"2026-10-01T10:00:00Z","beforeTime":"2026-10-01T10:00:01Z","absentHopMintedHeaders":{"x-route-chain":""}}}`,
		},
		{
			name:   "over_count_limit",
			proven: "",
			body:   overCountBody,
		},
		{
			name:   "over_value_size_limit",
			proven: "",
			body:   overValBody,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, tc.proven)
			var events []string
			a := &Agent{logger: zap.NewNop(), svc: paramsSvc{events: &events}}
			rec := httptest.NewRecorder()
			a.UpdateMockParams(rec, httptest.NewRequest(http.MethodPost, "/agent/updatemockparams", strings.NewReader(tc.body)))
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422 (body: %s)", rec.Code, rec.Body.String())
			}
			if ack := rec.Header().Get(models.AbsentPropagatedHeadersAckHeader); ack != "" {
				t.Fatalf("refused 422 call must not set ack header, got %q", ack)
			}
			if len(events) != 0 {
				t.Fatalf("refused call must not invoke service, got events %v", events)
			}
		})
	}
}

// Valid-token protected header names are dropped with a warning instead of
// returning HTTP 422 so version skew between an older proxy and a newer agent
// with a widened protect list never aborts a test set, while the protected
// names are never installed on MockManager and valid companion headers still
// take effect.
func TestUpdateMockParamsDropsProtectedAbsentHeadersWithWarn(t *testing.T) {
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		proven    string
		body      string
		protected string
	}{
		{
			name:      "protected_authorization_propagated",
			proven:    "1",
			body:      `{"filterParams":{"exact":{"test":"test-a","owned":["m1"]},"absentPropagatedHeaders":{"Authorization":"Bearer tok","X-Tenant-Id":"A"}}}`,
			protected: "authorization",
		},
		{
			name:      "protected_proxy_authorization_hop_minted",
			proven:    "1",
			body:      `{"filterParams":{"exact":{"test":"test-a","owned":["m1"]},"absentHopMintedHeaders":{"Proxy-Authorization":"Basic abc","X-Route-Chain":"edge-a"}}}`,
			protected: "proxy-authorization",
		},
		{
			name:      "protected_cookie_minted_key",
			proven:    "1",
			body:      `{"filterParams":{"exact":{"test":"test-a","owned":["m1"]},"absentMintedAgentKeys":["Cookie","X-Sampled"]}}`,
			protected: "cookie",
		},
		{
			name:      "protected_set_cookie_minted_key",
			proven:    "",
			body:      `{"filterParams":{"afterTime":"2026-10-01T10:00:00Z","beforeTime":"2026-10-01T10:00:01Z","absentMintedAgentKeys":["Set-Cookie","X-Sampled"]}}`,
			protected: "set-cookie",
		},
		{
			name:      "protected_content_encoding_propagated",
			proven:    "1",
			body:      `{"filterParams":{"exact":{"test":"test-a","owned":["m1"]},"absentPropagatedHeaders":{"Content-Encoding":"gzip","X-Tenant-Id":"A"}}}`,
			protected: "content-encoding",
		},
		{
			name:      "protected_x_amz_prefix_minted",
			proven:    "1",
			body:      `{"filterParams":{"exact":{"test":"test-a","owned":["m1"]},"absentMintedAgentKeys":["X-Amz-Date","X-Sampled"]}}`,
			protected: "x-amz-date",
		},
		{
			name:      "protected_keploy_prefix_propagated",
			proven:    "1",
			body:      `{"filterParams":{"exact":{"test":"test-a","owned":["m1"]},"absentPropagatedHeaders":{"keploy-test-id":"1","X-Tenant-Id":"A"}}}`,
			protected: "keploy-test-id",
		},
		{
			name:      "protected_grpc_prefix_minted",
			proven:    "1",
			body:      `{"filterParams":{"exact":{"test":"test-a","owned":["m1"]},"absentMintedAgentKeys":["grpc-status","X-Sampled"]}}`,
			protected: "grpc-status",
		},
		{
			name:      "protected_x_api_key_propagated",
			proven:    "1",
			body:      `{"filterParams":{"exact":{"test":"test-a","owned":["m1"]},"absentPropagatedHeaders":{"X-Api-Key":"secret-k","X-Tenant-Id":"A"}}}`,
			protected: "x-api-key",
		},
		{
			name:      "protected_x_auth_token_hop_minted",
			proven:    "",
			body:      `{"filterParams":{"afterTime":"2026-10-01T10:00:00Z","beforeTime":"2026-10-01T10:00:01Z","absentHopMintedHeaders":{"X-Auth-Token":"tok","X-Route-Chain":"edge-a"}}}`,
			protected: "x-auth-token",
		},
		{
			name:      "protected_x_hmac_sha256_minted",
			proven:    "1",
			body:      `{"filterParams":{"exact":{"test":"test-a","owned":["m1"]},"absentMintedAgentKeys":["X-Hmac-Sha256","X-Sampled"]}}`,
			protected: "x-hmac-sha256",
		},
		{
			name:      "protected_x_client_secret_minted",
			proven:    "",
			body:      `{"filterParams":{"afterTime":"2026-10-01T10:00:00Z","beforeTime":"2026-10-01T10:00:01Z","absentMintedAgentKeys":["X-Client-Secret","X-Sampled"]}}`,
			protected: "x-client-secret",
		},
		{
			name:      "protected_idempotency_key_propagated",
			proven:    "1",
			body:      `{"filterParams":{"exact":{"test":"test-a","owned":["m1"]},"absentPropagatedHeaders":{"Idempotency-Key":"idem-1","X-Tenant-Id":"A"}}}`,
			protected: "idempotency-key",
		},
		{
			name:      "protected_www_authenticate_hop_minted",
			proven:    "",
			body:      `{"filterParams":{"afterTime":"2026-10-01T10:00:00Z","beforeTime":"2026-10-01T10:00:01Z","absentHopMintedHeaders":{"Www-Authenticate":"Basic","X-Route-Chain":"edge-a"}}}`,
			protected: "www-authenticate",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, tc.proven)
			mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			cfg := config.New()
			cfg.Agent.Mode = models.MODE_TEST
			p := &absentExactProxy{mm: mm}
			mk := &models.Mock{
				Version: "api.keploy.io/v1beta1",
				Name:    "m1",
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"type":                           models.HTTPClient,
						models.MetadataPropagatedHeaders: "x-tenant-id," + tc.protected,
						models.MetadataHopMintedHeaders:  "x-route-chain," + tc.protected,
					},
					HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://deps/a", Header: map[string]string{"Host": "deps"}},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "a"},
					ReqTimestampMock: t0,
					ResTimestampMock: t0.Add(time.Millisecond),
				},
			}
			mk.TestModeInfo.Lifetime, mk.TestModeInfo.LifetimeDerived = models.LifetimePerTest, true
			svc := agent.New(zap.NewNop(), noConnsHooks{}, p, nil, nil, cfg)
			if err := svc.StoreMocks(context.Background(), []*models.Mock{mk}, nil); err != nil {
				t.Fatal(err)
			}
			core, logs := observer.New(zapcore.WarnLevel)
			a := &Agent{logger: zap.New(core), svc: svc}
			if tc.proven == "1" {
				stageRec := httptest.NewRecorder()
				a.UpdateMockParams(stageRec, httptest.NewRequest(http.MethodPost, "/agent/updatemockparams", strings.NewReader(`{"filterParams":{"afterTime":"2000-01-01T00:00:00Z","beforeTime":"2026-10-01T11:00:00Z","exact":{"stage":true}}}`)))
				if stageRec.Code != http.StatusOK {
					t.Fatalf("stage status = %d, want 200 (body: %s)", stageRec.Code, stageRec.Body.String())
				}
			}
			rec := httptest.NewRecorder()
			a.UpdateMockParams(rec, httptest.NewRequest(http.MethodPost, "/agent/updatemockparams", strings.NewReader(tc.body)))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get(models.AbsentPropagatedHeadersAckHeader); got != models.AbsentPropagatedHeadersAckApplied {
				t.Fatalf("ack header = %q, want %q", got, models.AbsentPropagatedHeadersAckApplied)
			}
			if logs.Len() == 0 {
				t.Fatalf("expected Warn log when dropping protected header %q", tc.protected)
			}
			fn := mm.AbsentOK(mk)
			if fn == nil {
				t.Fatalf("expected companion non-protected header to remain active on MockManager")
			}
			if fn(tc.protected, "Bearer tok") || fn(tc.protected, "Basic abc") || fn(tc.protected, "any") {
				t.Fatalf("protected header %q must never be excused on MockManager", tc.protected)
			}
			if !fn("x-tenant-id", "A") && !fn("x-route-chain", "edge-a") && !fn("x-sampled", "1") {
				t.Fatal("companion non-protected header was not installed after dropping protected header")
			}
		})
	}
}

// Shipped value-checked propagated headers ending in -key (e.g. x-partition-key)
// sent by an older replay client must keep succeeding with 200 OK and remain
// active on MockManager (not 422ed and not dropped).
func TestUpdateMockParamsAcceptsOlderReplayPropagatedKeyHeader(t *testing.T) {
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	for _, proven := range []string{"", "1"} {
		for _, hdr := range []string{"x-partition-id", "x-partition-key"} {
			t.Run("proven="+proven+"/"+hdr, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				svc := agent.New(zap.NewNop(), noConnsHooks{}, &absentExactProxy{mm: mm}, nil, nil, config.New())
				mk := &models.Mock{
					Version: "api.keploy.io/v1beta1",
					Name:    "m1",
					Kind:    models.HTTP,
					Spec: models.MockSpec{
						Metadata: map[string]string{
							"type":                           models.HTTPClient,
							models.MetadataPropagatedHeaders: hdr,
						},
						HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://api.local/v1/x"},
						HTTPResp:         &models.HTTPResp{StatusCode: 200},
						ReqTimestampMock: t0,
						ResTimestampMock: t0.Add(time.Millisecond),
					},
				}
				mk.TestModeInfo.Lifetime, mk.TestModeInfo.LifetimeDerived = models.LifetimePerTest, true
				if err := svc.StoreMocks(context.Background(), []*models.Mock{mk}, nil); err != nil {
					t.Fatal(err)
				}
				rt := &Agent{logger: zap.NewNop(), svc: svc}
				post := func(body string) *httptest.ResponseRecorder {
					rr := httptest.NewRecorder()
					rt.UpdateMockParams(rr, httptest.NewRequest(http.MethodPost, "/agent/updatemockparams", strings.NewReader(body)))
					return rr
				}
				stage := `{"filterParams":{"afterTime":"2000-01-01T00:00:00Z"}}`
				open := `{"filterParams":{"afterTime":"2026-10-01T10:00:00Z","beforeTime":"2026-10-01T10:01:00Z","mockMapping":["m1"],"absentPropagatedHeaders":{"` + hdr + `":"p-7"}}}`
				if proven == "1" {
					stage = `{"filterParams":{"exact":{"stage":true}}}`
					open = `{"filterParams":{"exact":{"test":"test-1","owned":["m1"]},"absentPropagatedHeaders":{"` + hdr + `":"p-7"}}}`
				}
				if rr := post(stage); rr.Code != http.StatusOK {
					t.Fatalf("stage status = %d, want 200 (body: %s)", rr.Code, rr.Body.String())
				}
				if rr := post(open); rr.Code != http.StatusOK {
					t.Fatalf("open status = %d, want 200 (body: %s)", rr.Code, rr.Body.String())
				}
				fn := mm.AbsentOK(mk)
				if fn == nil || !fn(hdr, "p-7") {
					t.Fatalf("shipped propagated header %q was not installed on MockManager", hdr)
				}
			})
		}
	}
}

// Under KEPLOY_PROVEN=1, every accepted filter call sets the ack header and
// replaces openTestAbsent; serveExactPool between test A and test B replaces it
// with empty so test A's values never leak into pool/ahead calls.
func TestUpdateMockParamsExactServingClearsAbsentPropagatedOnPoolAndStaging(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	cfg := config.New()
	cfg.Agent.Mode = models.MODE_TEST
	p := &absentExactProxy{mm: mm}

	mockA := &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    "mock-a",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                           models.HTTPClient,
				models.MetadataPropagatedHeaders: "x-tenant-id",
			},
			HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://deps/a", Header: map[string]string{"Host": "deps", "X-Tenant-Id": "A"}},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "a"},
			ReqTimestampMock: t0,
			ResTimestampMock: t0.Add(time.Millisecond),
		},
	}
	mockA.TestModeInfo.Lifetime, mockA.TestModeInfo.LifetimeDerived = models.LifetimePerTest, true

	mockB := &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    "mock-b",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                           models.HTTPClient,
				models.MetadataPropagatedHeaders: "x-tenant-id",
			},
			HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://deps/b", Header: map[string]string{"Host": "deps", "X-Tenant-Id": "B"}},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "b"},
			ReqTimestampMock: t0.Add(5 * time.Second),
			ResTimestampMock: t0.Add(5*time.Second + time.Millisecond),
		},
	}
	mockB.TestModeInfo.Lifetime, mockB.TestModeInfo.LifetimeDerived = models.LifetimePerTest, true

	svc := agent.New(zap.NewNop(), noConnsHooks{}, p, nil, nil, cfg)
	if err := svc.StoreMocks(context.Background(), []*models.Mock{mockA, mockB}, nil); err != nil {
		t.Fatal(err)
	}
	a := &Agent{logger: zap.NewNop(), svc: svc}

	postFilter := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		a.UpdateMockParams(rec, httptest.NewRequest(http.MethodPost, "/agent/updatemockparams", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /updatemockparams (%s): status %d body=%s", body, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get(models.AbsentPropagatedHeadersAckHeader); got != models.AbsentPropagatedHeadersAckApplied {
			t.Fatalf("ack header = %q, want %q", got, models.AbsentPropagatedHeadersAckApplied)
		}
		return rec
	}

	// 1. Stage set (exact.stage=true): active map starts empty.
	postFilter(`{"filterParams":{"afterTime":"2000-01-01T00:00:00Z","beforeTime":"2026-10-01T11:00:00Z","exact":{"stage":true}}}`)
	if mm.AbsentOK(mockA) != nil {
		t.Fatal("expected AbsentOK nil after set staging")
	}

	// 2. Open test-A with x-tenant-id: A.
	postFilter(`{"filterParams":{"exact":{"test":"test-a","owned":["mock-a"]},"absentPropagatedHeaders":{"x-tenant-id":"A"}}}`)
	fn := mm.AbsentOK(mockA)
	if fn == nil || !fn("x-tenant-id", "A") {
		t.Fatal("expected test-a to excuse x-tenant-id=A")
	}
	if fn("x-tenant-id", "B") {
		t.Fatal("test-a must refuse x-tenant-id=B")
	}

	// 3. serveExactPool between test-A and test-B (with ahead: ["mock-b"]):
	// MUST replace active map with empty so test-A's values never leak to
	// in-flight ahead/pool calls!
	postFilter(`{"filterParams":{"exact":{"ahead":["mock-b"]}}}`)
	if mm.AbsentOK(mockA) != nil || mm.AbsentOK(mockB) != nil {
		t.Fatal("expected serveExactPool to clear openTestAbsentPropagated to empty")
	}

	// 4. Open test-B with x-tenant-id: B, x-route-chain: edge-b, and minted key x-sampled.
	postFilter(`{"filterParams":{"exact":{"test":"test-b","owned":["mock-b"]},"absentPropagatedHeaders":{"x-tenant-id":"B"},"absentHopMintedHeaders":{"x-route-chain":"edge-b"},"absentMintedAgentKeys":["x-sampled"]}}`)
	fnB := mm.AbsentOK(mockB)
	if fnB == nil || !fnB("x-tenant-id", "B") || fnB("x-tenant-id", "A") {
		t.Fatal("expected test-b to excuse B and refuse A")
	}
	if !fnB("x-sampled", "1") {
		t.Fatal("expected test-b to excuse minted key x-sampled")
	}
	mockHop := &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    "mock-hop",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                          models.HTTPClient,
				models.MetadataHopMintedHeaders: "x-route-chain",
			},
			HTTPReq: &models.HTTPReq{Method: "GET", URL: "http://deps/h", Header: map[string]string{"Host": "deps", "X-Route-Chain": "edge-b"}},
		},
	}
	if fnHop := mm.AbsentOK(mockHop); fnHop == nil || !fnHop("x-route-chain", "edge-b") || fnHop("x-route-chain", "edge-a") {
		t.Fatal("expected test-b to excuse hop-minted x-route-chain=edge-b and refuse edge-a")
	}

	// 5. Re-staging clears all three sets atomically.
	postFilter(`{"filterParams":{"afterTime":"2000-01-01T00:00:00Z","beforeTime":"2026-10-01T11:00:00Z","exact":{"stage":true}}}`)
	if mm.AbsentOK(mockB) != nil || mm.AbsentOK(mockHop) != nil {
		t.Fatal("expected re-staging to clear all three absent header sets")
	}
}
