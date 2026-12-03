package http

import (
	"slices"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// stubCombinedRespMatcher simulates enterprise's ResponseMatcher for HTTP
// test-response matching so combined env-rewrite noise and absent response
// headers (WithAbsentResponseHeaders) behavior and precedence can be verified
// without enterprise policy in OSS.
type stubCombinedRespMatcher struct{}

func (stubCombinedRespMatcher) ApplyHTTP(res *models.Result, _, _ map[string][]string, _ bool, rewrites []models.EnvRewrite) bool {
	bodyResolved := false
	if len(res.BodyResult) > 0 && !res.BodyResult[0].Normal {
		exp := res.BodyResult[0].Expected
		act := res.BodyResult[0].Actual
		transformed := exp
		var matchedKeys []string
		for _, rw := range rewrites {
			if rw.Recorded != "" && rw.Replayed != "" && strings.Contains(transformed, rw.Recorded) {
				transformed = strings.ReplaceAll(transformed, rw.Recorded, rw.Replayed)
				matchedKeys = append(matchedKeys, rw.Key)
			}
		}
		if len(matchedKeys) > 0 && transformed == act {
			res.BodyResult[0].Normal = true
			bodyResolved = true
			res.EnvNoise = append(res.EnvNoise, models.EnvNoiseHit{
				Field:  "body",
				EnvKey: strings.Join(matchedKeys, ","),
			})
		}
	}
	for i := range res.HeadersResult {
		hr := &res.HeadersResult[i]
		if hr.Normal {
			continue
		}
		expVal := strings.Join(hr.Expected.Value, ",")
		actVal := strings.Join(hr.Actual.Value, ",")
		// Emptied env rewrite on an absent response header.
		if hr.Expected.Value != nil && hr.Actual.Value == nil {
			for _, rw := range rewrites {
				if rw.Recorded != "" && rw.Replayed == "" && rw.Recorded == expVal {
					hr.Normal = true
					res.EnvNoise = append(res.EnvNoise, models.EnvNoiseHit{
						Field:  "header." + strings.ToLower(hr.Expected.Key),
						EnvKey: rw.Key,
					})
					break
				}
			}
			continue
		}
		// Value substitution on a present response header.
		if hr.Expected.Value != nil && hr.Actual.Value != nil {
			for _, rw := range rewrites {
				if rw.Recorded == expVal && rw.Replayed == actVal {
					hr.Normal = true
					res.EnvNoise = append(res.EnvNoise, models.EnvNoiseHit{
						Field:  "header." + strings.ToLower(hr.Expected.Key),
						EnvKey: rw.Key,
					})
					break
				}
			}
		}
	}
	return bodyResolved
}

func (stubCombinedRespMatcher) ApplyGRPC(*models.Result, []envrewrite.GRPCResponseDiff, bool, []models.EnvRewrite) []string {
	return nil
}

// TestMatch_CombinedEnvNoiseAndAbsentResponseHeaders_BothModes verifies:
//   - A single HTTP test response carrying env-rewrite diffs (body + header
//     value rewritten by admission), an absent response header
//     (WithAbsentResponseHeaders), and a learned value-shape header pattern
//     PASSES with clean attribution.
//   - When BOTH absent response headers and an emptied EnvRewrite could claim
//     the same absent response header, absent response headers win without
//     duplicating an EnvNoise entry.
//   - On present headers with value diffs, CompareHeaders headerNoise patterns
//     run before envrewrite.ApplyHTTPResponse so pattern-matched headers are
//     marked normal without duplicating EnvNoise.
//   - Substring pattern noise ("key", "token", "x-id") NEVER excuses protected
//     headers (X-Api-Key, X-Auth-Token, X-Idempotency-Key), while exact
//     user-stored blank noise (header.etag: [], header.x-amz-request-id: [])
//     remains honored.
//   - Adding any unexplained diff (body or header) still FAILS.
func TestMatch_CombinedEnvNoiseAndAbsentResponseHeaders_BothModes(t *testing.T) {
	envrewrite.Register(nil, stubCombinedRespMatcher{})
	t.Cleanup(func() { envrewrite.Register(nil, nil) })

	rewrites := []models.EnvRewrite{
		{Key: "CLUSTER_NAME", Recorded: "cluster-rec", Replayed: "cluster-rep", Kind: models.EnvRewriteKindEnv},
		{Key: "HOP_EMPTIED", Recorded: "hop-empty-val", Replayed: "", Kind: models.EnvRewriteKindEnv},
	}

	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			t.Run("combined_env_noise_absent_header_and_learned_pattern_passes", func(t *testing.T) {
				tc := &models.TestCase{
					Name: "combined-resp-1",
					Noise: map[string][]string{
						"header.x-trace-id": {"^[0-9a-f]{32}$"},
					},
					HTTPResp: models.HTTPResp{
						StatusCode: 200,
						Header: map[string]string{
							"Content-Type": "application/json",
							"X-Cluster":    "cluster-rec",
							"X-Hop-Route":  "edge-route-1",
							"X-Trace-Id":   "0123456789abcdef0123456789abcdef",
						},
						Body: `{"cluster":"cluster-rec","ok":true}`,
					},
				}
				actual := &models.HTTPResp{
					StatusCode: 200,
					Header: map[string]string{
						"Content-Type": "application/json",
						"X-Cluster":    "cluster-rep",
						"X-Trace-Id":   "fedcba9876543210fedcba9876543210",
					},
					Body: `{"cluster":"cluster-rep","ok":true}`,
				}

				var excusedAbsent []string
				pass, res := Match(
					tc, actual, nil, false, false, zap.NewNop(), false,
					WithEnvRewrites(rewrites),
					WithAbsentResponseHeaders(map[string]struct{}{"x-hop-route": {}}, func(k string) {
						excusedAbsent = append(excusedAbsent, k)
					}),
				)
				if !pass {
					t.Fatalf("expected combined env-rewrite + absent response header + learned pattern to pass, res=%+v", res)
				}
				if !slices.Equal(excusedAbsent, []string{"x-hop-route"}) {
					t.Fatalf("excusedAbsent = %v, want [x-hop-route]", excusedAbsent)
				}
				var envFields []string
				for _, e := range res.EnvNoise {
					envFields = append(envFields, e.Field)
				}
				slices.Sort(envFields)
				wantEnvFields := []string{"body", "header.x-cluster"}
				if !slices.Equal(envFields, wantEnvFields) {
					t.Fatalf("EnvNoise fields = %v, want %v", envFields, wantEnvFields)
				}
			})

			t.Run("overlap_absent_response_header_wins_over_env_noise", func(t *testing.T) {
				tc := &models.TestCase{
					Name: "combined-resp-overlap",
					HTTPResp: models.HTTPResp{
						StatusCode: 200,
						Header: map[string]string{
							"Content-Type": "application/json",
							"X-Hop-Empty":  "hop-empty-val",
						},
						Body: `{"cluster":"cluster-rec"}`,
					},
				}
				actual := &models.HTTPResp{
					StatusCode: 200,
					Header: map[string]string{
						"Content-Type": "application/json",
					},
					Body: `{"cluster":"cluster-rep"}`,
				}

				var excusedAbsent []string
				pass, res := Match(
					tc, actual, nil, false, false, zap.NewNop(), false,
					WithEnvRewrites(rewrites),
					WithAbsentResponseHeaders(map[string]struct{}{"x-hop-empty": {}}, func(k string) {
						excusedAbsent = append(excusedAbsent, k)
					}),
				)
				if !pass {
					t.Fatalf("expected overlap response case to pass, res=%+v", res)
				}
				if !slices.Equal(excusedAbsent, []string{"x-hop-empty"}) {
					t.Fatalf("absent response headers must claim x-hop-empty, got %v", excusedAbsent)
				}
				for _, e := range res.EnvNoise {
					if e.Field == "header.x-hop-empty" {
						t.Fatalf("EnvNoise must not duplicate header already claimed by absent response headers: %+v", res.EnvNoise)
					}
				}
			})

			t.Run("precedence_compare_headers_pattern_runs_before_env_rewrite_attribution", func(t *testing.T) {
				// Both header.x-cluster regex pattern AND CLUSTER_NAME env rewrite
				// match X-Cluster's value diff; CompareHeaders marks it normal first
				// so ApplyHTTPResponse does not duplicate an EnvNoise entry for it.
				tc := &models.TestCase{
					Name: "combined-resp-pattern-precedence",
					Noise: map[string][]string{
						"header.x-cluster": {"^cluster-[a-z]+$"},
					},
					HTTPResp: models.HTTPResp{
						StatusCode: 200,
						Header: map[string]string{
							"Content-Type": "application/json",
							"X-Cluster":    "cluster-rec",
						},
						Body: `{"cluster":"cluster-rec"}`,
					},
				}
				actual := &models.HTTPResp{
					StatusCode: 200,
					Header: map[string]string{
						"Content-Type": "application/json",
						"X-Cluster":    "cluster-rep",
					},
					Body: `{"cluster":"cluster-rep"}`,
				}

				pass, res := Match(
					tc, actual, nil, false, false, zap.NewNop(), false,
					WithEnvRewrites(rewrites),
				)
				if !pass {
					t.Fatalf("expected pattern + env rewrite response to pass, res=%+v", res)
				}
				for _, e := range res.EnvNoise {
					if e.Field == "header.x-cluster" {
						t.Fatalf("CompareHeaders pattern noise runs before ApplyHTTPResponse; expected no duplicate EnvNoise for header.x-cluster, got %+v", res.EnvNoise)
					}
				}
			})

			t.Run("substring_pattern_noise_refuses_protected_headers_while_exact_blank_noise_passes", func(t *testing.T) {
				hexRec := "0123456789abcdef0123456789abcdef"
				hexAct := "fedcba9876543210fedcba9876543210"
				for _, c := range []struct {
					noiseKey string
					hdrName  string
				}{
					{"header.key", "X-Api-Key"},
					{"header.token", "X-Auth-Token"},
					{"header.x-id", "X-Idempotency-Key"},
				} {
					tc := &models.TestCase{
						Name: "shadow-" + c.hdrName,
						Noise: map[string][]string{
							c.noiseKey: {"^[0-9a-f]{32}$"},
						},
						HTTPResp: models.HTTPResp{
							StatusCode: 200,
							Header:     map[string]string{"Content-Type": "application/json", c.hdrName: hexRec},
							Body:       `{"ok":true}`,
						},
					}
					actual := &models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Content-Type": "application/json", c.hdrName: hexAct},
						Body:       `{"ok":true}`,
					}
					pass, _ := Match(tc, actual, nil, false, false, zap.NewNop(), false)
					if pass {
						t.Fatalf("substring pattern %q MUST NOT excuse protected response header %q", c.noiseKey, c.hdrName)
					}
				}

				// Exact user-stored blank noise on protected headers (etag, x-amz-request-id) MUST still pass.
				tcExactBlank := &models.TestCase{
					Name: "exact-blank-protected",
					Noise: map[string][]string{
						"header.etag":             {},
						"header.x-amz-request-id": {},
					},
					HTTPResp: models.HTTPResp{
						StatusCode: 200,
						Header: map[string]string{
							"Content-Type":     "application/json",
							"ETag":             `"v1"`,
							"X-Amz-Request-Id": "req-1",
						},
						Body: `{"ok":true}`,
					},
				}
				actualExactBlank := &models.HTTPResp{
					StatusCode: 200,
					Header: map[string]string{
						"Content-Type":     "application/json",
						"ETag":             `"v2"`,
						"X-Amz-Request-Id": "req-2",
					},
					Body: `{"ok":true}`,
				}
				if pass, res := Match(tcExactBlank, actualExactBlank, nil, false, false, zap.NewNop(), false); !pass {
					t.Fatalf("exact user-stored blank noise on ETag/X-Amz-Request-Id must still pass, res=%+v", res)
				}
			})

			t.Run("unexplained_diff_still_fails", func(t *testing.T) {
				tc := &models.TestCase{
					Name: "combined-resp-unexplained",
					HTTPResp: models.HTTPResp{
						StatusCode: 200,
						Header: map[string]string{
							"Content-Type": "application/json",
							"X-Cluster":    "cluster-rec",
							"X-Hop-Route":  "edge-route-1",
							"X-Required":   "must-exist",
						},
						Body: `{"cluster":"cluster-rec","ok":true}`,
					},
				}
				actual := &models.HTTPResp{
					StatusCode: 200,
					Header: map[string]string{
						"Content-Type": "application/json",
						"X-Cluster":    "cluster-rep",
					},
					Body: `{"cluster":"cluster-rep","ok":true}`,
				}

				pass, _ := Match(
					tc, actual, nil, false, false, zap.NewNop(), false,
					WithEnvRewrites(rewrites),
					WithAbsentResponseHeaders(map[string]struct{}{"x-hop-route": {}}, nil),
				)
				if pass {
					t.Fatal("unexplained missing response header X-Required MUST fail even when env-rewrite and absent response headers are active")
				}
			})

			t.Run("protected_absent_response_headers_denied_by_protect_list", func(t *testing.T) {
				for _, hdr := range []string{"Set-Cookie", "X-Api-Key", "X-Auth-Token", "X-Session-Token", "X-Client-Secret", "Idempotency-Key", "Www-Authenticate"} {
					if !models.IsProtectedHeader(hdr) {
						t.Fatalf("expected models.IsProtectedHeader to deny %q", hdr)
					}
					tc := &models.TestCase{
						Name: "combined-resp-protected-" + hdr,
						HTTPResp: models.HTTPResp{
							StatusCode: 200,
							Header: map[string]string{
								"Content-Type": "application/json",
								hdr:            "rec-protected-val",
							},
							Body: `{"cluster":"cluster-rec"}`,
						},
					}
					actual := &models.HTTPResp{
						StatusCode: 200,
						Header: map[string]string{
							"Content-Type": "application/json",
						},
						Body: `{"cluster":"cluster-rep"}`,
					}

					var excusedAbsent []string
					pass, _ := Match(
						tc, actual, nil, false, false, zap.NewNop(), false,
						WithEnvRewrites(rewrites),
						WithAbsentResponseHeaders(map[string]struct{}{strings.ToLower(hdr): {}}, func(k string) {
							excusedAbsent = append(excusedAbsent, k)
						}),
					)
					if pass {
						t.Fatalf("protected absent response header %q MUST fail even when listed in WithAbsentResponseHeaders", hdr)
					}
					if len(excusedAbsent) != 0 {
						t.Fatalf("protected response header %q must not be recorded as excused, got %v", hdr, excusedAbsent)
					}
				}
			})
		})
	}
}
