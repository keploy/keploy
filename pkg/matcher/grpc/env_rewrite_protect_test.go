package grpc

import (
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// stubPermissiveGRPCRespMatcher intentionally performs ZERO protect-list checks
// and also attempts to excuse and record EnvNoise for protected keys (including
// forced protected return keys, direct row Normal mutations, and EnvNoise hits)
// so tests prove the OSS seam in pkg/matcher/grpc/match.go enforces
// models.IsProtectedHeader itself.
type stubPermissiveGRPCRespMatcher struct {
	forceReturnKeys []string
	forceEnvNoise   []models.EnvNoiseHit
	flipAllRows     bool
	dropAllRows     bool
	seenDiffs       *[]envrewrite.GRPCResponseDiff
}

func (stubPermissiveGRPCRespMatcher) ApplyHTTP(*models.Result, map[string][]string, map[string][]string, bool, []models.EnvRewrite) bool {
	return false
}

func (s stubPermissiveGRPCRespMatcher) ApplyGRPC(res *models.Result, diffs []envrewrite.GRPCResponseDiff, _ bool, rewrites []models.EnvRewrite) []string {
	if s.seenDiffs != nil {
		*s.seenDiffs = append(*s.seenDiffs, diffs...)
	}
	if s.flipAllRows {
		for i := range res.HeadersResult {
			res.HeadersResult[i].Normal = true
		}
		for i := range res.TrailerResult {
			res.TrailerResult[i].Normal = true
		}
	}
	if s.dropAllRows {
		res.HeadersResult = res.HeadersResult[:0]
		res.TrailerResult = res.TrailerResult[:0]
	}
	var excused []string
	for _, d := range diffs {
		if d.Missing {
			for _, rw := range rewrites {
				if rw.Recorded != "" && rw.Replayed == "" && d.Expected == rw.Recorded {
					excused = append(excused, d.Key)
					res.EnvNoise = append(res.EnvNoise, models.EnvNoiseHit{
						Field:  d.Field,
						EnvKey: rw.Key,
					})
					break
				}
			}
			continue
		}
		for _, rw := range rewrites {
			if rw.Recorded != "" && rw.Replayed != "" && strings.Contains(d.Expected, rw.Recorded) {
				if strings.ReplaceAll(d.Expected, rw.Recorded, rw.Replayed) == d.Actual {
					excused = append(excused, d.Key)
					res.EnvNoise = append(res.EnvNoise, models.EnvNoiseHit{
						Field:  d.Field,
						EnvKey: rw.Key,
					})
					break
				}
			}
		}
	}
	excused = append(excused, s.forceReturnKeys...)
	res.EnvNoise = append(res.EnvNoise, s.forceEnvNoise...)
	return excused
}

// TestMatch_ResponseEnvRewriteSeamHardDeniesProtectedMetadata_BothModes verifies
// that pkg/matcher/grpc/match.go enforces models.IsProtectedHeader on both
// ordinary headers and trailers before and after envrewrite.ApplyGRPCResponse
// even when the registered ResponseMatcher performs no protect checks.
func TestMatch_ResponseEnvRewriteSeamHardDeniesProtectedMetadata_BothModes(t *testing.T) {
	rewrites := []models.EnvRewrite{
		{Key: "HOSTNAME", Recorded: "pod-a", Replayed: "pod-b", Kind: models.EnvRewriteKindPod},
		{Key: "EMPTIED_POD", Recorded: "sess-pod-a", Replayed: "", Kind: models.EnvRewriteKindEnv},
	}

	makeResp := func(headers, trailers map[string]string) models.GrpcResp {
		hdrMap := map[string]string{}
		for k, v := range headers {
			hdrMap[k] = v
		}
		trlMap := map[string]string{
			"grpc-status": "0",
		}
		for k, v := range trailers {
			trlMap[k] = v
		}
		return models.GrpcResp{
			Body: models.GrpcLengthPrefixedMessage{
				DecodedData:   `{"ok":true}`,
				MessageLength: uint32(len(`{"ok":true}`)),
			},
			Headers: models.GrpcHeaders{
				PseudoHeaders:   map[string]string{":status": "200"},
				OrdinaryHeaders: hdrMap,
			},
			Trailers: models.GrpcHeaders{
				PseudoHeaders:   map[string]string{},
				OrdinaryHeaders: trlMap,
			},
		}
	}

	protectedCases := []struct {
		name      string
		header    string
		recVal    string
		actVal    string
		absentAct bool
	}{
		{"set-cookie_substituted", "set-cookie", "route=pod-a; Path=/", "route=pod-b; Path=/", false},
		{"set-cookie_emptied", "set-cookie", "sess-pod-a", "", true},
		{"authorization_substituted", "authorization", "Bearer pod-a", "Bearer pod-b", false},
		{"authorization_emptied", "authorization", "sess-pod-a", "", true},
		{"x-api-key_substituted", "x-api-key", "key-pod-a", "key-pod-b", false},
		{"x-api-key_emptied", "x-api-key", "sess-pod-a", "", true},
		{"x-session-id_substituted", "x-session-id", "pod-a", "pod-b", false},
		{"x-session-id_emptied", "x-session-id", "sess-pod-a", "", true},
		{"grpc-custom_substituted", "grpc-custom", "pod-a", "pod-b", false},
		{"grpc-custom_emptied", "grpc-custom", "sess-pod-a", "", true},
		{"x-amz-date_substituted", "x-amz-date", "pod-a", "pod-b", false},
		{"x-amz-date_emptied", "x-amz-date", "sess-pod-a", "", true},
	}

	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			for _, isTrailer := range []bool{false, true} {
				loc := "ordinary_header"
				keyPrefix := "headers.ordinary_headers."
				fieldPrefix := "header."
				if isTrailer {
					loc = "trailer"
					keyPrefix = "trailers."
					fieldPrefix = "trailer."
				}

				for _, tcCase := range protectedCases {
					t.Run(loc+"/"+tcCase.name, func(t *testing.T) {
						// Even if the stub explicitly tries to return the
						// protected diff key and append EnvNoise for it (and
						// also injects grpc-encoding), the OSS seam MUST reject
						// both the key and the EnvNoise entries.
						envrewrite.Register(nil, stubPermissiveGRPCRespMatcher{
							forceReturnKeys: []string{
								keyPrefix + tcCase.header,
								keyPrefix + "grpc-encoding",
							},
							forceEnvNoise: []models.EnvNoiseHit{
								{Field: fieldPrefix + tcCase.header, EnvKey: "HOSTNAME"},
								{Field: fieldPrefix + "grpc-encoding", EnvKey: "HOSTNAME"},
							},
						})
						t.Cleanup(func() { envrewrite.Register(nil, nil) })

						recMeta := map[string]string{tcCase.header: tcCase.recVal}
						actMeta := map[string]string{}
						if !tcCase.absentAct {
							actMeta[tcCase.header] = tcCase.actVal
						}

						var expResp, actResp models.GrpcResp
						if isTrailer {
							expResp = makeResp(nil, recMeta)
							actResp = makeResp(nil, actMeta)
						} else {
							expResp = makeResp(recMeta, nil)
							actResp = makeResp(actMeta, nil)
						}

						tc := &models.TestCase{Name: "grpc-protect-" + loc + "-" + tcCase.name, GrpcResp: expResp}
						pass, res := Match(tc, &actResp, nil, false, zap.NewNop(), false, WithEnvRewrites(rewrites))
						if pass {
							t.Fatalf("protected %s %q MUST fail closed even with permissive response hook, res=%+v", loc, tcCase.header, res)
						}
						if len(res.EnvNoise) != 0 {
							t.Fatalf("protected %s %q MUST NOT retain EnvNoise hits, got %+v", loc, tcCase.header, res.EnvNoise)
						}
					})
				}

				// Positive control: non-protected x-served-by passes on both
				// ordinary headers and trailers, while any bogus grpc-encoding
				// EnvNoise injected by the hook is stripped.
				t.Run(loc+"/positive_control_x-served-by", func(t *testing.T) {
					envrewrite.Register(nil, stubPermissiveGRPCRespMatcher{
						forceReturnKeys: []string{keyPrefix + "grpc-encoding"},
						forceEnvNoise:   []models.EnvNoiseHit{{Field: fieldPrefix + "grpc-encoding", EnvKey: "HOSTNAME"}},
					})
					t.Cleanup(func() { envrewrite.Register(nil, nil) })

					recMeta := map[string]string{"x-served-by": "pod-a"}
					actMeta := map[string]string{"x-served-by": "pod-b"}
					var expResp, actResp models.GrpcResp
					if isTrailer {
						expResp = makeResp(nil, recMeta)
						actResp = makeResp(nil, actMeta)
					} else {
						expResp = makeResp(recMeta, nil)
						actResp = makeResp(actMeta, nil)
					}
					tc := &models.TestCase{Name: "grpc-control-" + loc, GrpcResp: expResp}
					pass, res := Match(tc, &actResp, nil, false, zap.NewNop(), false, WithEnvRewrites(rewrites))
					if !pass {
						t.Fatalf("positive control %s x-served-by should pass, res=%+v", loc, res)
					}
					if len(res.EnvNoise) != 1 || res.EnvNoise[0].Field != fieldPrefix+"x-served-by" || res.EnvNoise[0].EnvKey != "HOSTNAME" {
						t.Fatalf("EnvNoise = %+v, want single %sx-served-by hit (and grpc-encoding stripped)", res.EnvNoise, fieldPrefix)
					}
					rows := res.HeadersResult
					if isTrailer {
						rows = res.TrailerResult
					}
					foundRow := false
					for _, hr := range rows {
						if strings.EqualFold(hr.Expected.Key, "x-served-by") {
							foundRow = true
							if !hr.Normal {
								t.Fatalf("env-excused %s x-served-by row MUST have Normal=true on passing test, got %+v", loc, hr)
							}
						}
					}
					if !foundRow {
						t.Fatalf("expected %s x-served-by row in result, got %+v", loc, rows)
					}
				})

				// Mixed protected + non-protected metadata: ensures ApplyGRPC is
				// invoked (because x-served-by enters grpcDiffs) and verifies the
				// post-hook isProtectedGRPCMetadataPath guard refuses a forced
				// protected return key while preserving only x-served-by EnvNoise.
				t.Run(loc+"/mixed_protected_and_allowed_fails_and_keeps_only_allowed_env_noise", func(t *testing.T) {
					var seenDiffs []envrewrite.GRPCResponseDiff
					envrewrite.Register(nil, stubPermissiveGRPCRespMatcher{
						forceReturnKeys: []string{
							keyPrefix + "set-cookie",
							keyPrefix + "authorization",
						},
						forceEnvNoise: []models.EnvNoiseHit{
							{Field: "Header.Set-Cookie", EnvKey: "HOSTNAME"},
							{Field: "Trailer.Authorization", EnvKey: "HOSTNAME"},
							{Field: "Header[Set-Cookie]", EnvKey: "HOSTNAME"},
							{Field: "Trailer[Authorization]", EnvKey: "HOSTNAME"},
							{Field: fieldPrefix + "set-cookie", EnvKey: "HOSTNAME"},
							{Field: fieldPrefix + "authorization", EnvKey: "HOSTNAME"},
						},
						flipAllRows: true,
						seenDiffs:   &seenDiffs,
					})
					t.Cleanup(func() { envrewrite.Register(nil, nil) })

					recMeta := map[string]string{
						"x-served-by":   "pod-a",
						"set-cookie":    "route=pod-a; Path=/",
						"authorization": "Bearer pod-a",
					}
					actMeta := map[string]string{
						"x-served-by":   "pod-b",
						"set-cookie":    "route=pod-b; Path=/",
						"authorization": "Bearer pod-b",
					}
					var expResp, actResp models.GrpcResp
					if isTrailer {
						expResp = makeResp(nil, recMeta)
						actResp = makeResp(nil, actMeta)
					} else {
						expResp = makeResp(recMeta, nil)
						actResp = makeResp(actMeta, nil)
					}
					tc := &models.TestCase{Name: "grpc-mixed-" + loc, GrpcResp: expResp}
					pass, res := Match(tc, &actResp, nil, false, zap.NewNop(), false, WithEnvRewrites(rewrites))
					if pass {
						t.Fatalf("mixed %s with protected set-cookie/authorization MUST fail closed even when hook forces return keys and flips rows, res=%+v", loc, res)
					}
					// Pre-hook filter invariant: ApplyGRPC must NEVER receive
					// any protected header or trailer in diffs (only x-served-by).
					if len(seenDiffs) != 1 || seenDiffs[0].Key != keyPrefix+"x-served-by" {
						t.Fatalf("ApplyGRPC received unexpected diffs %+v, want only %sx-served-by (protected metadata must be filtered pre-hook)", seenDiffs, keyPrefix)
					}
					if len(res.EnvNoise) != 1 || res.EnvNoise[0].Field != fieldPrefix+"x-served-by" || res.EnvNoise[0].EnvKey != "HOSTNAME" {
						t.Fatalf("EnvNoise = %+v, want only %sx-served-by (mixed-case protected entries stripped)", res.EnvNoise, fieldPrefix)
					}
					var gotHeaderRes []models.HeaderResult
					if isTrailer {
						gotHeaderRes = res.TrailerResult
					} else {
						gotHeaderRes = res.HeadersResult
					}
					seenProtectedFailed := map[string]bool{}
					for _, hr := range gotHeaderRes {
						k := strings.ToLower(strings.TrimSpace(hr.Expected.Key))
						if k == "set-cookie" || k == "authorization" {
							if hr.Normal {
								t.Fatalf("protected %s %q must remain Normal=false even when hook flips rows directly, got %+v", loc, k, hr)
							}
							seenProtectedFailed[k] = true
						}
					}
					if !seenProtectedFailed["set-cookie"] || !seenProtectedFailed["authorization"] {
						t.Fatalf("expected set-cookie and authorization failures in %s result, saw %v (full=%+v)", loc, seenProtectedFailed, gotHeaderRes)
					}
				})

				t.Run(loc+"/hook_dropping_rows_still_restores_protected_row", func(t *testing.T) {
					envrewrite.Register(nil, stubPermissiveGRPCRespMatcher{
						dropAllRows: true,
						forceEnvNoise: []models.EnvNoiseHit{
							{Field: "Header.Set-Cookie", EnvKey: "HOSTNAME"},
							{Field: "Trailer.Authorization", EnvKey: "HOSTNAME"},
						},
					})
					t.Cleanup(func() { envrewrite.Register(nil, nil) })

					recMeta := map[string]string{
						"set-cookie":  "route=pod-a; Path=/",
						"x-served-by": "pod-a",
					}
					actMeta := map[string]string{
						"set-cookie":  "route=pod-b; Path=/",
						"x-served-by": "pod-b",
					}
					var expResp, actResp models.GrpcResp
					if isTrailer {
						expResp = makeResp(nil, recMeta)
						actResp = makeResp(nil, actMeta)
					} else {
						expResp = makeResp(recMeta, nil)
						actResp = makeResp(actMeta, nil)
					}
					tc := &models.TestCase{Name: "grpc-drop-rows-" + loc, GrpcResp: expResp}
					pass, res := Match(tc, &actResp, nil, false, zap.NewNop(), false, WithEnvRewrites(rewrites))
					if pass {
						t.Fatalf("dropping rows MUST STILL fail closed on set-cookie, res=%+v", res)
					}
					var gotHeaderRes []models.HeaderResult
					if isTrailer {
						gotHeaderRes = res.TrailerResult
					} else {
						gotHeaderRes = res.HeadersResult
					}
					restored := false
					for _, hr := range gotHeaderRes {
						if strings.EqualFold(hr.Expected.Key, "set-cookie") {
							if hr.Normal {
								t.Fatalf("restored %s set-cookie MUST remain Normal=false, got %+v", loc, hr)
							}
							restored = true
						}
					}
					if !restored {
						t.Fatalf("dropped %s set-cookie row MUST be re-appended, got %+v", loc, gotHeaderRes)
					}
				})
			}
		})
	}
}

// TestMatch_ExactHeaderNoiseKey_PerTestCase_BothModes verifies that the
// printable per-test-case key matcher.ExactHeaderNoiseKey("x-trace") passes
// through SplitNoise into gRPC comparison as an exact header match, excusing
// x-trace and failing closed on x-trace-token and x-trace-id in both modes.
func TestMatch_ExactHeaderNoiseKey_PerTestCase_BothModes(t *testing.T) {
	hexRec := "0123456789abcdef0123456789abcdef"
	hexAct := "fedcba9876543210fedcba9876543210"
	tcNoise := map[string][]string{
		matcher.ExactHeaderNoiseKey("x-trace"): {"^[0-9a-f]{32}$"},
	}

	makeResp := func(headers, trailers map[string]string) models.GrpcResp {
		hdrMap := map[string]string{}
		for k, v := range headers {
			hdrMap[k] = v
		}
		trlMap := map[string]string{"grpc-status": "0"}
		for k, v := range trailers {
			trlMap[k] = v
		}
		return models.GrpcResp{
			Body: models.GrpcLengthPrefixedMessage{
				DecodedData:   `{"ok":true}`,
				MessageLength: uint32(len(`{"ok":true}`)),
			},
			Headers: models.GrpcHeaders{
				PseudoHeaders:   map[string]string{":status": "200"},
				OrdinaryHeaders: hdrMap,
			},
			Trailers: models.GrpcHeaders{
				PseudoHeaders:   map[string]string{},
				OrdinaryHeaders: trlMap,
			},
		}
	}

	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			for _, isTrailer := range []bool{false, true} {
				loc := "ordinary_header"
				if isTrailer {
					loc = "trailer"
				}

				buildPair := func(name string) (models.GrpcResp, models.GrpcResp) {
					if isTrailer {
						return makeResp(nil, map[string]string{name: hexRec}), makeResp(nil, map[string]string{name: hexAct})
					}
					return makeResp(map[string]string{name: hexRec}, nil), makeResp(map[string]string{name: hexAct}, nil)
				}

				t.Run(loc+"/exact_excuses_x-trace", func(t *testing.T) {
					expResp, actResp := buildPair("x-trace")
					tc := &models.TestCase{Name: "grpc-exact-" + loc, Noise: tcNoise, GrpcResp: expResp}
					if pass, res := Match(tc, &actResp, nil, false, zap.NewNop(), false); !pass {
						t.Fatalf("tc.Noise ExactHeaderNoiseKey(x-trace) MUST excuse %s x-trace, res=%+v", loc, res)
					}
				})

				for _, shadowed := range []string{"x-trace-token", "x-trace-id"} {
					t.Run(loc+"/fails_closed_on_"+shadowed, func(t *testing.T) {
						expResp, actResp := buildPair(shadowed)
						tc := &models.TestCase{Name: "grpc-exact-shadow-" + loc + "-" + shadowed, Noise: tcNoise, GrpcResp: expResp}
						if pass, res := Match(tc, &actResp, nil, false, zap.NewNop(), false); pass {
							t.Fatalf("tc.Noise ExactHeaderNoiseKey(x-trace) MUST fail closed on %s %s, res=%+v", loc, shadowed, res)
						}
					})
				}
			}
		})
	}
}

// TestMatch_ExactHeaderNoiseKey_DottedMetadata_BothModes verifies that gRPC
// metadata lookup resolves the full metadata key after the block prefix
// ("headers.ordinary_headers." / "trailers.") rather than the last dot
// segment, so:
//   - header.=request-id excuses request-id and NEVER excuses dotted metadata
//     keys such as x-auth.request-id, session.request-id, or x.request-id;
//   - header.=x.request.id excuses x.request.id and NEVER excuses
//     x-auth.x.request.id or x-session-id;
//   - WithAutoHeaderNoise(true) never excuses a dotted protected key whose last
//     dot segment happens to match a volatile header name.
func TestMatch_ExactHeaderNoiseKey_DottedMetadata_BothModes(t *testing.T) {
	const (
		uuidRec = "11111111-2222-4333-8444-555555555555"
		uuidAct = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
		uuidPat = "^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$"
	)

	makeResp := func(headers, trailers map[string]string) models.GrpcResp {
		hdrMap := map[string]string{}
		for k, v := range headers {
			hdrMap[k] = v
		}
		trlMap := map[string]string{"grpc-status": "0"}
		for k, v := range trailers {
			trlMap[k] = v
		}
		return models.GrpcResp{
			Body: models.GrpcLengthPrefixedMessage{
				DecodedData:   `{"ok":true}`,
				MessageLength: uint32(len(`{"ok":true}`)),
			},
			Headers: models.GrpcHeaders{
				PseudoHeaders:   map[string]string{":status": "200"},
				OrdinaryHeaders: hdrMap,
			},
			Trailers: models.GrpcHeaders{
				PseudoHeaders:   map[string]string{},
				OrdinaryHeaders: trlMap,
			},
		}
	}

	reqIDNoise := map[string][]string{
		matcher.ExactHeaderNoiseKey("request-id"): {uuidPat},
	}
	dottedNoise := map[string][]string{
		matcher.ExactHeaderNoiseKey("x.request.id"): {uuidPat},
	}

	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			for _, isTrailer := range []bool{false, true} {
				loc := "ordinary_header"
				if isTrailer {
					loc = "trailer"
				}

				buildPair := func(name string) (models.GrpcResp, models.GrpcResp) {
					if isTrailer {
						return makeResp(nil, map[string]string{name: uuidRec}), makeResp(nil, map[string]string{name: uuidAct})
					}
					return makeResp(map[string]string{name: uuidRec}, nil), makeResp(map[string]string{name: uuidAct}, nil)
				}

				t.Run(loc+"/exact_request-id_excuses_only_request-id", func(t *testing.T) {
					expResp, actResp := buildPair("request-id")
					ctrlTC := &models.TestCase{Name: "grpc-ctrl-" + loc, GrpcResp: expResp}
					if pass, res := Match(ctrlTC, &actResp, nil, false, zap.NewNop(), false); pass {
						t.Fatalf("control without noise MUST fail on %s request-id, res=%+v", loc, res)
					}
					tc := &models.TestCase{Name: "grpc-reqid-" + loc, Noise: reqIDNoise, GrpcResp: expResp}
					if pass, res := Match(tc, &actResp, nil, false, zap.NewNop(), false); !pass {
						t.Fatalf("ExactHeaderNoiseKey(request-id) MUST excuse %s request-id, res=%+v", loc, res)
					}
				})

				for _, dotted := range []string{"x-auth.request-id", "session.request-id", "x.request-id"} {
					t.Run(loc+"/exact_request-id_never_excuses_"+dotted, func(t *testing.T) {
						expResp, actResp := buildPair(dotted)
						ctrlTC := &models.TestCase{Name: "grpc-ctrl-" + loc + "-" + dotted, GrpcResp: expResp}
						if pass, res := Match(ctrlTC, &actResp, nil, false, zap.NewNop(), false); pass {
							t.Fatalf("control without noise MUST fail on %s %s, res=%+v", loc, dotted, res)
						}
						tc := &models.TestCase{Name: "grpc-dotted-deny-" + loc + "-" + dotted, Noise: reqIDNoise, GrpcResp: expResp}
						if pass, res := Match(tc, &actResp, nil, false, zap.NewNop(), false); pass {
							t.Fatalf("ExactHeaderNoiseKey(request-id) MUST fail closed on %s %s, res=%+v", loc, dotted, res)
						}
					})
				}

				t.Run(loc+"/exact_dotted_key_excuses_x.request.id", func(t *testing.T) {
					expResp, actResp := buildPair("x.request.id")
					ctrlTC := &models.TestCase{Name: "grpc-dotted-ctrl-" + loc, GrpcResp: expResp}
					if pass, res := Match(ctrlTC, &actResp, nil, false, zap.NewNop(), false); pass {
						t.Fatalf("control without noise MUST fail on %s x.request.id, res=%+v", loc, res)
					}
					tc := &models.TestCase{Name: "grpc-dotted-allow-" + loc, Noise: dottedNoise, GrpcResp: expResp}
					if pass, res := Match(tc, &actResp, nil, false, zap.NewNop(), false); !pass {
						t.Fatalf("ExactHeaderNoiseKey(x.request.id) MUST excuse %s x.request.id, res=%+v", loc, res)
					}
				})

				for _, other := range []string{"x-auth.x.request.id", "x-session-id"} {
					t.Run(loc+"/exact_dotted_key_never_excuses_"+other, func(t *testing.T) {
						expResp, actResp := buildPair(other)
						tc := &models.TestCase{Name: "grpc-dotted-other-" + loc + "-" + other, Noise: dottedNoise, GrpcResp: expResp}
						if pass, res := Match(tc, &actResp, nil, false, zap.NewNop(), false); pass {
							t.Fatalf("ExactHeaderNoiseKey(x.request.id) MUST fail closed on %s %s, res=%+v", loc, other, res)
						}
					})
				}

				t.Run(loc+"/auto_header_noise_never_excuses_dotted_protected_key", func(t *testing.T) {
					expResp, actResp := buildPair("x-auth.x-request-id")
					tc := &models.TestCase{Name: "grpc-auto-dotted-" + loc, GrpcResp: expResp}
					if pass, res := Match(tc, &actResp, nil, false, zap.NewNop(), false, WithAutoHeaderNoise(true)); pass {
						t.Fatalf("WithAutoHeaderNoise(true) MUST NOT excuse dotted %s x-auth.x-request-id, res=%+v", loc, res)
					}
				})
			}
		})
	}
}
