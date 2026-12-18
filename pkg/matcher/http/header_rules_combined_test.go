package http

import (
	"slices"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/matcher"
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

// stubPermissiveHTTPRespMatcher intentionally performs ZERO protect-list checks
// (excusing any header whose recorded->live diff is explained by substring
// replacement or an emptied rewrite) so tests prove the OSS seam in
// pkg/matcher/http/match.go enforces models.IsProtectedHeader itself.
type stubPermissiveHTTPRespMatcher struct{}

func (stubPermissiveHTTPRespMatcher) ApplyHTTP(res *models.Result, _, _ map[string][]string, _ bool, rewrites []models.EnvRewrite) bool {
	for i := range res.HeadersResult {
		hr := &res.HeadersResult[i]
		if hr.Normal {
			continue
		}
		expVal := strings.Join(hr.Expected.Value, ",")
		actVal := strings.Join(hr.Actual.Value, ",")
		key := hr.Expected.Key
		if key == "" {
			key = hr.Actual.Key
		}
		if hr.Expected.Value != nil && hr.Actual.Value == nil {
			for _, rw := range rewrites {
				if rw.Recorded != "" && rw.Replayed == "" && expVal == rw.Recorded {
					hr.Normal = true
					res.EnvNoise = append(res.EnvNoise, models.EnvNoiseHit{
						Field:  "header." + strings.ToLower(key),
						EnvKey: rw.Key,
					})
					break
				}
			}
			continue
		}
		if hr.Expected.Value != nil && hr.Actual.Value != nil {
			for _, rw := range rewrites {
				if rw.Recorded != "" && rw.Replayed != "" && strings.Contains(expVal, rw.Recorded) {
					if strings.ReplaceAll(expVal, rw.Recorded, rw.Replayed) == actVal {
						hr.Normal = true
						res.EnvNoise = append(res.EnvNoise, models.EnvNoiseHit{
							Field:  "header." + strings.ToLower(key),
							EnvKey: rw.Key,
						})
						break
					}
				}
			}
		}
	}
	return false
}

func (stubPermissiveHTTPRespMatcher) ApplyGRPC(*models.Result, []envrewrite.GRPCResponseDiff, bool, []models.EnvRewrite) []string {
	return nil
}

type stubRowDroppingHTTPRespMatcher struct {
	extraEnvNoise []models.EnvNoiseHit
}

func (s stubRowDroppingHTTPRespMatcher) ApplyHTTP(res *models.Result, _, _ map[string][]string, _ bool, _ []models.EnvRewrite) bool {
	res.HeadersResult = res.HeadersResult[:0]
	res.EnvNoise = append(res.EnvNoise, s.extraEnvNoise...)
	return false
}

func (stubRowDroppingHTTPRespMatcher) ApplyGRPC(*models.Result, []envrewrite.GRPCResponseDiff, bool, []models.EnvRewrite) []string {
	return nil
}

// TestMatch_ResponseEnvRewriteSeamHardDeniesProtectedHeaders_BothModes proves
// that pkg/matcher/http/match.go restores protected header rows and drops
// protected EnvNoise hits after envrewrite.ApplyHTTPResponse even when the
// registered ResponseMatcher has no protect-list check.
func TestMatch_ResponseEnvRewriteSeamHardDeniesProtectedHeaders_BothModes(t *testing.T) {
	envrewrite.Register(nil, stubPermissiveHTTPRespMatcher{})
	t.Cleanup(func() { envrewrite.Register(nil, nil) })

	rewrites := []models.EnvRewrite{
		{Key: "HOSTNAME", Recorded: "pod-a", Replayed: "pod-b", Kind: models.EnvRewriteKindPod},
		{Key: "EMPTIED_POD", Recorded: "sess-pod-a", Replayed: "", Kind: models.EnvRewriteKindEnv},
	}

	protectedCases := []struct {
		name      string
		header    string
		recVal    string
		actVal    string
		absentAct bool
	}{
		{"Set-Cookie_substituted", "Set-Cookie", "route=pod-a; Path=/", "route=pod-b; Path=/", false},
		{"Set-Cookie_emptied", "Set-Cookie", "sess-pod-a", "", true},
		{"Authorization_substituted", "Authorization", "Bearer pod-a", "Bearer pod-b", false},
		{"Authorization_emptied", "Authorization", "sess-pod-a", "", true},
		{"X-Api-Key_substituted", "X-Api-Key", "key-pod-a", "key-pod-b", false},
		{"X-Api-Key_emptied", "X-Api-Key", "sess-pod-a", "", true},
		{"X-Session-Id_substituted", "X-Session-Id", "pod-a", "pod-b", false},
		{"X-Session-Id_emptied", "X-Session-Id", "sess-pod-a", "", true},
	}

	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			for _, c := range protectedCases {
				t.Run(c.name, func(t *testing.T) {
					recHdrs := map[string]string{
						"Content-Type": "application/json",
						c.header:       c.recVal,
					}
					actHdrs := map[string]string{
						"Content-Type": "application/json",
					}
					if !c.absentAct {
						actHdrs[c.header] = c.actVal
					}
					tc := &models.TestCase{
						Name: "http-protect-" + c.name,
						HTTPResp: models.HTTPResp{
							StatusCode: 200,
							Header:     recHdrs,
							Body:       `{"ok":true}`,
						},
					}
					actual := &models.HTTPResp{
						StatusCode: 200,
						Header:     actHdrs,
						Body:       `{"ok":true}`,
					}
					pass, res := Match(tc, actual, nil, false, false, zap.NewNop(), false, WithEnvRewrites(rewrites))
					if pass {
						t.Fatalf("protected response header %q MUST fail closed even with permissive hook, res=%+v", c.header, res)
					}
					if len(res.EnvNoise) != 0 {
						t.Fatalf("protected response header %q MUST NOT record EnvNoise, got %+v", c.header, res.EnvNoise)
					}
				})
			}

			t.Run("positive_control_X-Served-By_passes", func(t *testing.T) {
				tc := &models.TestCase{
					Name: "http-control-served-by",
					HTTPResp: models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Content-Type": "application/json", "X-Served-By": "pod-a"},
						Body:       `{"ok":true}`,
					},
				}
				actual := &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json", "X-Served-By": "pod-b"},
					Body:       `{"ok":true}`,
				}
				pass, res := Match(tc, actual, nil, false, false, zap.NewNop(), false, WithEnvRewrites(rewrites))
				if !pass {
					t.Fatalf("positive control X-Served-By should pass, res=%+v", res)
				}
				if len(res.EnvNoise) != 1 || res.EnvNoise[0].Field != "header.x-served-by" || res.EnvNoise[0].EnvKey != "HOSTNAME" {
					t.Fatalf("EnvNoise = %+v, want single header.x-served-by hit", res.EnvNoise)
				}
			})

			t.Run("mixed_protected_and_allowed_fails_and_keeps_only_allowed_env_noise", func(t *testing.T) {
				tc := &models.TestCase{
					Name: "http-mixed-protect",
					HTTPResp: models.HTTPResp{
						StatusCode: 200,
						Header: map[string]string{
							"Content-Type": "application/json",
							"X-Served-By":  "pod-a",
							"Set-Cookie":   "route=pod-a; Path=/",
						},
						Body: `{"ok":true}`,
					},
				}
				actual := &models.HTTPResp{
					StatusCode: 200,
					Header: map[string]string{
						"Content-Type": "application/json",
						"X-Served-By":  "pod-b",
						"Set-Cookie":   "route=pod-b; Path=/",
					},
					Body: `{"ok":true}`,
				}
				pass, res := Match(tc, actual, nil, false, false, zap.NewNop(), false, WithEnvRewrites(rewrites))
				if pass {
					t.Fatalf("mixed protected + allowed response MUST fail closed, res=%+v", res)
				}
				if len(res.EnvNoise) != 1 || res.EnvNoise[0].Field != "header.x-served-by" {
					t.Fatalf("EnvNoise = %+v, want only header.x-served-by", res.EnvNoise)
				}
			})

			t.Run("hook_dropping_all_rows_still_fails_closed_and_restores_protected_row", func(t *testing.T) {
				envrewrite.Register(nil, stubRowDroppingHTTPRespMatcher{
					extraEnvNoise: []models.EnvNoiseHit{
						{Field: "header.Set-Cookie", EnvKey: "HOSTNAME"},
						{Field: "Header.X-Api-Key", EnvKey: "HOSTNAME"},
						{Field: "Header[Set-Cookie]", EnvKey: "HOSTNAME"},
					},
				})
				t.Cleanup(func() { envrewrite.Register(nil, stubPermissiveHTTPRespMatcher{}) })

				tc := &models.TestCase{
					Name: "http-drop-only-protected-row",
					HTTPResp: models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Set-Cookie": "route=pod-a; Path=/"},
						Body:       `{"ok":true}`,
					},
				}
				actual := &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Set-Cookie": "route=pod-b; Path=/"},
					Body:       `{"ok":true}`,
				}
				pass, res := Match(tc, actual, nil, false, false, zap.NewNop(), false, WithEnvRewrites(rewrites))
				if pass {
					t.Fatalf("hook dropping HeadersResult MUST STILL fail closed on Set-Cookie, res=%+v", res)
				}
				if len(res.EnvNoise) != 0 {
					t.Fatalf("mixed-case protected EnvNoise entries MUST be stripped, got %+v", res.EnvNoise)
				}
				restored := false
				for _, hr := range res.HeadersResult {
					if strings.EqualFold(hr.Expected.Key, "Set-Cookie") {
						if hr.Normal {
							t.Fatalf("restored Set-Cookie row MUST remain Normal=false, got %+v", hr)
						}
						restored = true
					}
				}
				if !restored {
					t.Fatalf("dropped Set-Cookie row MUST be re-appended to HeadersResult, got %+v", res.HeadersResult)
				}
			})

			t.Run("mixed_case_protected_env_noise_stripped_while_allowed_kept", func(t *testing.T) {
				envrewrite.Register(nil, stubRowDroppingHTTPRespMatcher{
					extraEnvNoise: []models.EnvNoiseHit{
						{Field: "  Header.Set-Cookie  ", EnvKey: "HOSTNAME"},
						{Field: "Header.X-Api-Key", EnvKey: "HOSTNAME"},
						{Field: "Header[X-Auth.Token]", EnvKey: "HOSTNAME"},
						{Field: "header.X-Served-By", EnvKey: "HOSTNAME"},
					},
				})
				t.Cleanup(func() { envrewrite.Register(nil, stubPermissiveHTTPRespMatcher{}) })

				tc := &models.TestCase{
					Name: "http-mixed-case-env-noise",
					HTTPResp: models.HTTPResp{
						StatusCode: 200,
						Header: map[string]string{
							"Content-Type": "application/json",
							"X-Served-By":  "pod-a",
							"Set-Cookie":   "route=pod-a; Path=/",
						},
						Body: `{"ok":true}`,
					},
				}
				actual := &models.HTTPResp{
					StatusCode: 200,
					Header: map[string]string{
						"Content-Type": "application/json",
						"X-Served-By":  "pod-b",
						"Set-Cookie":   "route=pod-b; Path=/",
					},
					Body: `{"ok":true}`,
				}
				pass, res := Match(tc, actual, nil, false, false, zap.NewNop(), false, WithEnvRewrites(rewrites))
				if pass {
					t.Fatalf("response with differing Set-Cookie MUST fail closed, res=%+v", res)
				}
				if len(res.EnvNoise) != 1 || res.EnvNoise[0].Field != "header.X-Served-By" {
					t.Fatalf("EnvNoise = %+v, want only header.X-Served-By (mixed-case protected entries stripped)", res.EnvNoise)
				}
			})
		})
	}
}

// TestMatch_UserNoiseUnchangedAndExactKeyIsolates_BothModes verifies that:
//  1. Plain user keploy.yml / test-case substring header noise patterns
//     continue to behave identically to legacy OSS behavior in both scopes and
//     both modes.
//  2. matcher.ExactKey("x-id") matches X-Id and NEVER shadows X-Idempotency-Key.
func TestMatch_UserNoiseUnchangedAndExactKeyIsolates_BothModes(t *testing.T) {
	userCases := []struct {
		name     string
		noiseKey string
		pattern  string
		header   string
		recVal   string
		actVal   string
	}{
		{
			name:     "token_pattern_on_X-Auth-Token",
			noiseKey: "token",
			pattern:  "^[0-9a-f]{32}$",
			header:   "X-Auth-Token",
			recVal:   "0123456789abcdef0123456789abcdef",
			actVal:   "fedcba9876543210fedcba9876543210",
		},
		{
			name:     "cookie_pattern_on_Set-Cookie",
			noiseKey: "cookie",
			pattern:  "^sid=[a-z]+; Path=/$",
			header:   "Set-Cookie",
			recVal:   "sid=abc; Path=/",
			actVal:   "sid=def; Path=/",
		},
		{
			name:     "auth_pattern_on_Authorization",
			noiseKey: "auth",
			pattern:  "^Bearer [a-z]+$",
			header:   "Authorization",
			recVal:   "Bearer alpha",
			actVal:   "Bearer beta",
		},
		{
			name:     "session_pattern_on_X-Session-Id",
			noiseKey: "session",
			pattern:  "^[0-9]+$",
			header:   "X-Session-Id",
			recVal:   "1001",
			actVal:   "2002",
		},
		{
			name:     "content_pattern_on_Content-Type",
			noiseKey: "content",
			pattern:  "^text/plain; charset=[a-z]$",
			header:   "Content-Type",
			recVal:   "text/plain; charset=a",
			actVal:   "text/plain; charset=b",
		},
	}

	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			for _, c := range userCases {
				for _, scope := range []string{"global", "testcase"} {
					t.Run(c.name+"/"+scope, func(t *testing.T) {
						recHdrs := map[string]string{c.header: c.recVal}
						actHdrs := map[string]string{c.header: c.actVal}
						if !strings.EqualFold(c.header, "Content-Type") {
							recHdrs["Content-Type"] = "text/plain"
							actHdrs["Content-Type"] = "text/plain"
						}
						tc := &models.TestCase{
							Name: "user-noise-" + c.name + "-" + scope,
							HTTPResp: models.HTTPResp{
								StatusCode: 200,
								Header:     recHdrs,
								Body:       "ok",
							},
						}
						actual := &models.HTTPResp{
							StatusCode: 200,
							Header:     actHdrs,
							Body:       "ok",
						}
						var globalNoise map[string]map[string][]string
						if scope == "global" {
							globalNoise = map[string]map[string][]string{
								"header": {c.noiseKey: {c.pattern}},
							}
						} else {
							tc.Noise = map[string][]string{
								"header." + c.noiseKey: {c.pattern},
							}
						}
						pass, res := Match(tc, actual, globalNoise, false, false, zap.NewNop(), false)
						if !pass {
							t.Fatalf("plain user %s noise header.%s MUST continue to pass on %s, res=%+v", scope, c.noiseKey, c.header, res)
						}
					})
				}
			}

			t.Run("exact_key_matches_X-Id_and_never_shadows_X-Idempotency-Key", func(t *testing.T) {
				hexRec := "0123456789abcdef0123456789abcdef"
				hexAct := "fedcba9876543210fedcba9876543210"
				exactGlobal := map[string]map[string][]string{
					"header": {matcher.ExactKey("x-id"): {"^[0-9a-f]{32}$"}},
				}

				tcExact := &models.TestCase{
					Name: "exact-key-x-id",
					HTTPResp: models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Content-Type": "text/plain", "X-Id": hexRec},
						Body:       "ok",
					},
				}
				actExact := &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "text/plain", "X-Id": hexAct},
					Body:       "ok",
				}
				if pass, res := Match(tcExact, actExact, exactGlobal, false, false, zap.NewNop(), false); !pass {
					t.Fatalf("ExactKey(x-id) MUST match X-Id, res=%+v", res)
				}

				tcShadow := &models.TestCase{
					Name: "exact-key-x-idempotency-key",
					HTTPResp: models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Content-Type": "text/plain", "X-Idempotency-Key": hexRec},
						Body:       "ok",
					},
				}
				actShadow := &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "text/plain", "X-Idempotency-Key": hexAct},
					Body:       "ok",
				}
				if pass, res := Match(tcShadow, actShadow, exactGlobal, false, false, zap.NewNop(), false); pass {
					t.Fatalf("ExactKey(x-id) MUST NOT match X-Idempotency-Key, res=%+v", res)
				}
			})

			t.Run("exact_header_noise_key_via_tc_noise_isolates_X-Trace_from_X-Trace-Token_and_X-Trace-Id", func(t *testing.T) {
				hexRec := "0123456789abcdef0123456789abcdef"
				hexAct := "fedcba9876543210fedcba9876543210"
				tcNoise := map[string][]string{
					matcher.ExactHeaderNoiseKey("x-trace"): {"^[0-9a-f]{32}$"},
				}

				tcExact := &models.TestCase{
					Name:  "tc-noise-exact-x-trace",
					Noise: tcNoise,
					HTTPResp: models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Content-Type": "text/plain", "X-Trace": hexRec},
						Body:       "ok",
					},
				}
				actExact := &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "text/plain", "X-Trace": hexAct},
					Body:       "ok",
				}
				if pass, res := Match(tcExact, actExact, nil, false, false, zap.NewNop(), false); !pass {
					t.Fatalf("tc.Noise ExactHeaderNoiseKey(x-trace) MUST excuse X-Trace, res=%+v", res)
				}

				for _, shadowed := range []string{"X-Trace-Token", "X-Trace-Id"} {
					tcShadow := &models.TestCase{
						Name:  "tc-noise-exact-no-shadow-" + shadowed,
						Noise: tcNoise,
						HTTPResp: models.HTTPResp{
							StatusCode: 200,
							Header:     map[string]string{"Content-Type": "text/plain", shadowed: hexRec},
							Body:       "ok",
						},
					}
					actShadow := &models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Content-Type": "text/plain", shadowed: hexAct},
						Body:       "ok",
					}
					if pass, res := Match(tcShadow, actShadow, nil, false, false, zap.NewNop(), false); pass {
						t.Fatalf("tc.Noise ExactHeaderNoiseKey(x-trace) MUST fail closed on %s, res=%+v", shadowed, res)
					}
				}
			})
		})
	}
}
