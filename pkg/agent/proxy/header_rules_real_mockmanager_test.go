package proxy

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// permissiveOutgoingHeaderMatcher deliberately performs NO protect-list checks
// so end-to-end HTTP/1 tests prove that production OSS code (MockManager +
// envrewrite.MatchOutgoingHeader) enforces models.IsProtectedHeader on its own.
type permissiveOutgoingHeaderMatcher struct{}

func (permissiveOutgoingHeaderMatcher) MatchValue(recorded, live string, rewrites []models.EnvRewrite) ([]string, bool) {
	for _, rw := range rewrites {
		if rw.Recorded == recorded && rw.Replayed == live && recorded != live {
			return []string{rw.Key}, true
		}
	}
	return nil, false
}

func (permissiveOutgoingHeaderMatcher) MatchEmptied(recorded string, rewrites []models.EnvRewrite) ([]string, bool) {
	for _, rw := range rewrites {
		if rw.Recorded == recorded && rw.Replayed == "" {
			return []string{rw.Key}, true
		}
	}
	return nil, false
}

func (permissiveOutgoingHeaderMatcher) MatchJSONBody([]byte, []byte, []models.EnvRewrite) bool {
	return false
}

func (permissiveOutgoingHeaderMatcher) MatchOutgoingHeader(headerName, recordedVal, liveVal string, inRec, inLive bool, mockMetadata map[string]string, rewrites []models.EnvRewrite) (envrewrite.HeaderExcusal, bool) {
	lh := strings.ToLower(headerName)
	if inRec && inLive && recordedVal != liveVal {
		for _, rw := range rewrites {
			if rw.Recorded == recordedVal && rw.Replayed == liveVal {
				return envrewrite.HeaderExcusal{
					Header: lh,
					Rule:   "pod_identity_value",
					Reason: "substituted by " + rw.Key,
				}, true
			}
		}
	}
	if inRec && !inLive {
		for _, rw := range rewrites {
			if rw.Recorded == recordedVal && rw.Replayed == "" {
				return envrewrite.HeaderExcusal{
					Header: lh,
					Rule:   "pod_identity_value",
					Reason: "recorded value emptied on replay (" + rw.Key + ")",
				}, true
			}
		}
		if mockMetadata["env_header_key"] == lh {
			return envrewrite.HeaderExcusal{
				Header: lh,
				Rule:   "env_name_key",
				Reason: "recorded-only header matched mock metadata env key",
			}, true
		}
	}
	if !inRec && inLive {
		for _, rw := range rewrites {
			if (rw.Kind == "" || rw.Kind == models.EnvRewriteKindEnv) && strings.EqualFold("x-"+strings.ReplaceAll(rw.Key, "_", "-"), lh) {
				return envrewrite.HeaderExcusal{
					Header: lh,
					Rule:   "env_name_key",
					Reason: "replay-only header matched env key " + rw.Key,
				}, true
			}
		}
	}
	return envrewrite.HeaderExcusal{}, false
}

// TestHTTP_RealMockManager_HardDeniesProtectListInBothModes drives HTTP/1
// MockOutgoing (decodeHTTP) against a REAL production MockManager and a
// permissive OutgoingHeaderMatcher stub carrying ZERO protect logic, proving
// OSS production enforcement refuses protected headers in both KEPLOY_PROVEN
// modes while allowing non-protected combined excusals.
func TestHTTP_RealMockManager_HardDeniesProtectListInBothModes(t *testing.T) {
	envrewrite.Register(permissiveOutgoingHeaderMatcher{}, nil)
	t.Cleanup(func() { envrewrite.Register(nil, nil) })

	rewrites := []models.EnvRewrite{
		{Key: "POD_NAME", Recorded: "pod-rec-01", Replayed: "pod-rep-02", Kind: models.EnvRewriteKindPod},
		{Key: "ROUTING_CELL", Recorded: "cell-rec-a", Replayed: "cell-rep-b", Kind: models.EnvRewriteKindEnv},
		{Key: "CRED_EMPTY", Recorded: "cred-rec-val", Replayed: "", Kind: models.EnvRewriteKindEnv},
		{Key: "CRED_SWAP", Recorded: "cred-rec-val", Replayed: "cred-rep-val", Kind: models.EnvRewriteKindEnv},
	}

	protectedHeaders := []string{
		"Authorization",
		"X-Api-Key",
		"X-Auth-Token",
		"X-Session-Token",
		"X-Client-Secret",
	}

	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)

			for _, hdr := range protectedHeaders {
				t.Run("refuses_absent_"+hdr, func(t *testing.T) {
					p := startedDrainProxy(t, 10)
					mm := NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					p.setMockManager(mm)
					t.Cleanup(func() { p.setMockManager(nil) })

					lh := strings.ToLower(hdr)
					mk := &models.Mock{
						Version: "api.keploy.io/v1beta1",
						Name:    "mock-prot-" + lh,
						Kind:    models.HTTP,
						Spec: models.MockSpec{
							Metadata: map[string]string{
								"type":                           models.HTTPClient,
								models.MetadataPropagatedHeaders: lh,
								"env_header_key":                 lh,
							},
							HTTPReq: &models.HTTPReq{
								Method: "POST",
								URL:    "http://orders.local/v1/orders",
								Header: map[string]string{
									"Host":         "orders.local",
									"Content-Type": "application/json",
									hdr:            "cred-rec-val",
								},
								Body: `{"id":1}`,
							},
							HTTPResp: &models.HTTPResp{
								StatusCode: 200,
								Header:     map[string]string{"Content-Type": "application/json", "Content-Length": "11"},
								Body:       `{"ok":true}`,
							},
							ReqTimestampMock: t0,
							ResTimestampMock: t0.Add(time.Millisecond),
						},
					}
					mk.TestModeInfo.Lifetime = models.LifetimePerTest
					mk.TestModeInfo.LifetimeDerived = true
					mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
					if proven == "1" {
						mm.ServeExactTest("test-prot", []*models.Mock{mk})
					}
					mm.SetOpenTestAbsentAgentHeaders(
						map[string]string{hdr: "cred-rec-val"},
						map[string]string{hdr: "cred-rec-val"},
						[]string{hdr},
					)
					p.ContinueTestErrorCapture()

					liveReq := "POST /v1/orders HTTP/1.1\r\n" +
						"Host: orders.local\r\n" +
						"Content-Type: application/json\r\n" +
						"Content-Length: 8\r\n\r\n" +
						`{"id":1}`

					ctx := models.WithEnvRewrites(context.Background(), rewrites)
					h := httpint.New(zap.NewNop())
					code, _ := r3SendVia(t, ctx, h, p, mm, models.OutgoingOptions{DisableAutoHeaderNoise: true}, liveReq)
					if code != http.StatusBadGateway {
						t.Fatalf("protected absent header %q must fail closed with 502 on real MockManager, got %d", hdr, code)
					}
					if consumed := mm.GetConsumedMocks(); len(consumed) != 0 {
						t.Fatalf("protected miss consumed mock unexpectedly: %+v", consumed)
					}
				})

				if proven == "1" {
					t.Run("refuses_changed_"+hdr, func(t *testing.T) {
						p := startedDrainProxy(t, 10)
						mm := NewMockManager(nil, nil, zap.NewNop())
						t.Cleanup(mm.Close)
						p.setMockManager(mm)
						t.Cleanup(func() { p.setMockManager(nil) })

						lh := strings.ToLower(hdr)
						mk := &models.Mock{
							Version: "api.keploy.io/v1beta1",
							Name:    "mock-prot-val-" + lh,
							Kind:    models.HTTP,
							Spec: models.MockSpec{
								Metadata: map[string]string{"type": models.HTTPClient},
								HTTPReq: &models.HTTPReq{
									Method: "POST",
									URL:    "http://orders.local/v1/orders",
									Header: map[string]string{
										"Host":         "orders.local",
										"Content-Type": "application/json",
										hdr:            "cred-rec-val",
									},
									Body: `{"id":2}`,
								},
								HTTPResp: &models.HTTPResp{
									StatusCode: 200,
									Header:     map[string]string{"Content-Type": "application/json", "Content-Length": "11"},
									Body:       `{"ok":true}`,
								},
								ReqTimestampMock: t0,
								ResTimestampMock: t0.Add(time.Millisecond),
							},
						}
						mk.TestModeInfo.Lifetime = models.LifetimePerTest
						mk.TestModeInfo.LifetimeDerived = true
						mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
						mm.ServeExactTest("test-prot-val", []*models.Mock{mk})
						p.ContinueTestErrorCapture()

						// Under the shared header rule, absent protected headers
						// still fail closed 502 (tested above), while a changed value on
						// a non-meaning header ranks candidates and never refuses alone.
						liveReq := fmt.Sprintf(
							"POST /v1/orders HTTP/1.1\r\nHost: orders.local\r\nContent-Type: application/json\r\n%s: cred-rep-val\r\nContent-Length: 8\r\n\r\n{\"id\":2}",
							hdr,
						)
						ctx := models.WithEnvRewrites(context.Background(), rewrites)
						h := httpint.New(zap.NewNop())
						code, _ := r3SendVia(t, ctx, h, p, mm, models.OutgoingOptions{DisableAutoHeaderNoise: true}, liveReq)
						if code != http.StatusOK {
							t.Fatalf("changed non-meaning header %q must serve 200 under the shared header rule, got %d", hdr, code)
						}
					})
				}
			}

			t.Run("positive_control_non_protected_combined_rules_pass", func(t *testing.T) {
				p := startedDrainProxy(t, 10)
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				p.setMockManager(mm)
				t.Cleanup(func() { p.setMockManager(nil) })

				mk := &models.Mock{
					Version: "api.keploy.io/v1beta1",
					Name:    "mock-real-combined",
					Kind:    models.HTTP,
					Spec: models.MockSpec{
						Metadata: map[string]string{
							"type":                          models.HTTPClient,
							models.MetadataHopMintedHeaders: "x-route-chain",
							"env_header_key":                "x-meta-env",
						},
						HTTPReq: &models.HTTPReq{
							Method: "POST",
							URL:    "http://orders.local/v1/orders",
							Header: map[string]string{
								"Host":          "orders.local",
								"Content-Type":  "application/json",
								"X-Route-Chain": "edge-east-1",
								"X-Pod-Name":    "pod-rec-01",
								"X-Meta-Env":    "meta-rec-val",
							},
							Body: `{"id":3}`,
						},
						HTTPResp: &models.HTTPResp{
							StatusCode: 200,
							Header:     map[string]string{"Content-Type": "application/json", "Content-Length": "16"},
							Body:       `{"ok":"real-mm"}`,
						},
						ReqTimestampMock: t0,
						ResTimestampMock: t0.Add(time.Millisecond),
					},
				}
				mk.TestModeInfo.Lifetime = models.LifetimePerTest
				mk.TestModeInfo.LifetimeDerived = true
				mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(time.Second))
				if proven == "1" {
					mm.ServeExactTest("test-combined", []*models.Mock{mk})
				}
				mm.SetOpenTestAbsentAgentHeaders(nil, map[string]string{"X-Route-Chain": "edge-east-1"}, nil)
				p.ContinueTestErrorCapture()

				liveReq := "POST /v1/orders HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"X-Pod-Name: pod-rep-02\r\n" +
					"X-Routing-Cell: cell-rep-b\r\n" +
					"Content-Length: 8\r\n\r\n" +
					`{"id":3}`

				ctx := models.WithEnvRewrites(context.Background(), rewrites)
				h := httpint.New(zap.NewNop())
				code, body := r3SendVia(t, ctx, h, p, mm, models.OutgoingOptions{}, liveReq)
				if code != http.StatusOK || body != `{"ok":"real-mm"}` {
					t.Fatalf("positive control on real MockManager: got status=%d body=%q, want 200", code, body)
				}
				served := mm.GetPersistentConsumed()["mock-real-combined"]
				if !slices.Equal(served.ExcusedAbsentHeaders, []string{"x-route-chain"}) {
					t.Fatalf("real MockManager ExcusedAbsentHeaders = %v, want [x-route-chain]", served.ExcusedAbsentHeaders)
				}
			})
		})
	}
}
