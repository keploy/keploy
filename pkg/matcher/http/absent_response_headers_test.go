package http

import (
	"slices"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func TestWithAbsentResponseHeaders_ExcusesAbsentOnlyInBothModes(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			t.Run("absent_allowed_key_excused", func(t *testing.T) {
				tc := &models.TestCase{
					Name: "test-1",
					HTTPResp: models.HTTPResp{
						StatusCode: 200,
						Header: map[string]string{
							"Content-Type":  "application/json",
							"X-Route-Chain": "route-edge-1",
						},
						Body: `{"ok":true}`,
					},
				}
				actual := &models.HTTPResp{
					StatusCode: 200,
					Header: map[string]string{
						"Content-Type": "application/json",
					},
					Body: `{"ok":true}`,
				}
				var excused []string
				pass, _ := Match(
					tc, actual, nil, false, false, zap.NewNop(), false,
					WithAbsentResponseHeaders(map[string]struct{}{"X-Route-Chain": {}}, func(k string) {
						excused = append(excused, k)
					}),
				)
				if !pass {
					t.Fatal("expected absent allowed response header to be excused")
				}
				if !slices.Equal(excused, []string{"x-route-chain"}) {
					t.Fatalf("excused = %v, want [x-route-chain]", excused)
				}
			})

			t.Run("present_with_different_value_still_fails", func(t *testing.T) {
				tc := &models.TestCase{
					Name: "test-2",
					HTTPResp: models.HTTPResp{
						StatusCode: 200,
						Header: map[string]string{
							"Content-Type":  "application/json",
							"X-Route-Chain": "route-edge-1",
						},
						Body: `{"ok":true}`,
					},
				}
				actual := &models.HTTPResp{
					StatusCode: 200,
					Header: map[string]string{
						"Content-Type":  "application/json",
						"X-Route-Chain": "route-edge-2",
					},
					Body: `{"ok":true}`,
				}
				var excused []string
				pass, _ := Match(
					tc, actual, nil, false, false, zap.NewNop(), false,
					WithAbsentResponseHeaders(map[string]struct{}{"x-route-chain": {}}, func(k string) {
						excused = append(excused, k)
					}),
				)
				if pass {
					t.Fatal("present-but-different value MUST still fail")
				}
				if len(excused) != 0 {
					t.Fatalf("value mismatch must not be recorded as excused, got %v", excused)
				}
			})

			t.Run("extra_live_key_absent_in_recording_still_fails", func(t *testing.T) {
				tc := &models.TestCase{
					Name: "test-3",
					HTTPResp: models.HTTPResp{
						StatusCode: 200,
						Header: map[string]string{
							"Content-Type": "application/json",
						},
						Body: `{"ok":true}`,
					},
				}
				actual := &models.HTTPResp{
					StatusCode: 200,
					Header: map[string]string{
						"Content-Type":  "application/json",
						"X-Route-Chain": "route-edge-1",
					},
					Body: `{"ok":true}`,
				}
				var excused []string
				pass, _ := Match(
					tc, actual, nil, false, false, zap.NewNop(), false,
					WithAbsentResponseHeaders(map[string]struct{}{"x-route-chain": {}}, func(k string) {
						excused = append(excused, k)
					}),
				)
				if pass {
					t.Fatal("extra live header absent in recording MUST still fail")
				}
				if len(excused) != 0 {
					t.Fatalf("extra live header must not be recorded as excused, got %v", excused)
				}
			})

			t.Run("absent_unlisted_key_still_fails", func(t *testing.T) {
				tc := &models.TestCase{
					Name: "test-4",
					HTTPResp: models.HTTPResp{
						StatusCode: 200,
						Header: map[string]string{
							"Content-Type":  "application/json",
							"X-Route-Chain": "route-edge-1",
							"X-Required":    "must-exist",
						},
						Body: `{"ok":true}`,
					},
				}
				actual := &models.HTTPResp{
					StatusCode: 200,
					Header: map[string]string{
						"Content-Type": "application/json",
					},
					Body: `{"ok":true}`,
				}
				var excused []string
				pass, _ := Match(
					tc, actual, nil, false, false, zap.NewNop(), false,
					WithAbsentResponseHeaders(map[string]struct{}{"x-route-chain": {}}, func(k string) {
						excused = append(excused, k)
					}),
				)
				if pass {
					t.Fatal("absent unlisted header X-Required MUST still fail")
				}
				if !slices.Equal(excused, []string{"x-route-chain"}) {
					t.Fatalf("excused = %v, want [x-route-chain]", excused)
				}
			})
		})
	}
}

func TestWithAbsentResponseHeaders_ProtectedHeadersFailClosed(t *testing.T) {
	protected := []string{
		"Set-Cookie",
		"Content-Type",
		"Content-Encoding",
		"Transfer-Encoding",
		"Authorization",
		"Proxy-Authorization",
		"Cookie",
		"Host",
		"X-Amz-Request-Id",
		":status",
		"Keploy-Test-Id",
		"grpc-status",
		"X-Api-Key",
		"X-Auth-Token",
		"X-Session-Token",
		"X-Client-Secret",
		"Idempotency-Key",
		"Www-Authenticate",
	}
	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			for _, hdr := range protected {
				t.Run(hdr, func(t *testing.T) {
					expectedHdrs := map[string]string{
						"X-Ok": "1",
						hdr:    "important-value",
					}
					actualHdrs := map[string]string{
						"X-Ok": "1",
					}
					tc := &models.TestCase{
						Name: "test-protected",
						HTTPResp: models.HTTPResp{
							StatusCode: 200,
							Header:     expectedHdrs,
							Body:       `{"ok":true}`,
						},
					}
					actual := &models.HTTPResp{
						StatusCode: 200,
						Header:     actualHdrs,
						Body:       `{"ok":true}`,
					}
					var excused []string
					pass, _ := Match(
						tc, actual, nil, false, false, zap.NewNop(), false,
						WithAbsentResponseHeaders(map[string]struct{}{hdr: {}}, func(k string) {
							excused = append(excused, k)
						}),
					)
					if pass {
						t.Fatalf("protected response header %q MUST never be excused when absent", hdr)
					}
					if len(excused) != 0 {
						t.Fatalf("protected response header %q must not be recorded as excused, got %v", hdr, excused)
					}
				})
			}
		})
	}
}

// Directly exercises the in-loop models.IsProtectedHeader guard in Match by
// seeding matchOptions.absentResponseHeaders without going through
// WithAbsentResponseHeaders.
func TestMatch_InnerLoopProtectedAbsentResponseHeaderGuard(t *testing.T) {
	protected := []string{"X-Api-Key", "X-Auth-Token", "X-Session-Token", "X-Client-Secret", "Authorization", "Set-Cookie"}
	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			for _, hdr := range protected {
				t.Run(hdr, func(t *testing.T) {
					tc := &models.TestCase{
						Name: "test-inner-protected",
						HTTPResp: models.HTTPResp{
							StatusCode: 200,
							Header:     map[string]string{"X-Ok": "1", hdr: "val"},
							Body:       `{"ok":true}`,
						},
					}
					actual := &models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"X-Ok": "1"},
						Body:       `{"ok":true}`,
					}
					var excused []string
					injectRaw := func(o *matchOptions) {
						o.absentResponseHeaders = map[string]struct{}{
							"x-api-key":       {},
							"x-auth-token":    {},
							"x-session-token": {},
							"x-client-secret": {},
							"authorization":   {},
							"set-cookie":      {},
						}
						o.onAbsentResponseHeaderExcused = func(k string) { excused = append(excused, k) }
					}
					pass, _ := Match(tc, actual, nil, false, false, zap.NewNop(), false, injectRaw)
					if pass {
						t.Fatalf("in-loop guard failed to deny protected absent response header %q", hdr)
					}
					if len(excused) != 0 {
						t.Fatalf("in-loop guard recorded protected header %q as excused: %v", hdr, excused)
					}
				})
			}
		})
	}
}

// TestResponseHeaderEndingInKeyStillExcused verifies that shipped absent
// response-header rules continue excusing non-credential response headers
// ending in -key (e.g. X-Cache-Key, Surrogate-Key).
func TestResponseHeaderEndingInKeyStillExcused(t *testing.T) {
	for _, hdr := range []string{"X-Cache-Id", "X-Cache-Key", "Surrogate-Key"} {
		t.Run(hdr, func(t *testing.T) {
			tc := &models.TestCase{
				Name: "t-resp-key",
				HTTPResp: models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json", hdr: "v"},
					Body:       `{"ok":true}`,
				},
			}
			act := &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       `{"ok":true}`,
			}
			pass, _ := Match(tc, act, nil, false, false, zap.NewNop(), false, WithAbsentResponseHeaders(map[string]struct{}{hdr: {}}, nil))
			if !pass {
				t.Errorf("response header %q should remain excused when provided by absent-response-headers hook", hdr)
			}
		})
	}
}
