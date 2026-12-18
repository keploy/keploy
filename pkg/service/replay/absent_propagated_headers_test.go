package replay

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	agenthttp "go.keploy.io/server/v3/pkg/platform/http"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

type absentProviderHooks struct {
	TestHooks
	headers map[string]string
	calls   int
}

func (h *absentProviderHooks) AbsentPropagatedHeaders(_ string, tc *models.TestCase) map[string]string {
	h.calls++
	if tc == nil {
		return nil
	}
	return maps.Clone(h.headers)
}

type recordingAckInstr struct {
	Instrumentation
	sent    []models.MockFilterParams
	ack     pkg.FilterAck
	version string
}

func (r *recordingAckInstr) UpdateMockParams(_ context.Context, p models.MockFilterParams) error {
	r.sent = append(r.sent, p)
	return nil
}

func (r *recordingAckInstr) SendFilterWithAck(_ context.Context, p models.MockFilterParams) (pkg.FilterAck, error) {
	r.sent = append(r.sent, p)
	return r.ack, nil
}

func (r *recordingAckInstr) AgentVersion() string {
	return r.version
}

// Verify openingOf calls OpeningAbsentPropagatedHeadersProvider in BOTH
// non-proven (KEPLOY_PROVEN=0) and proven (KEPLOY_PROVEN=1) modes, and both
// SendMockFilterParamsToAgent and serveExactTest forward it while set staging
// and serveExactPool send nil.
func TestOpeningAbsentPropagatedHeadersForwardedInBothModes(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			hooks := &absentProviderHooks{headers: map[string]string{"x-tenant-id": "tenant-a"}}
			instr := &recordingAckInstr{ack: pkg.FilterAck{AbsentPropagatedApplied: true}}
			cfg := config.New()
			r := &Replayer{
				logger:          zap.NewNop(),
				config:          cfg,
				hookImpl:        hooks,
				instrumentation: instr,
				instrument:      true,
			}
			tc := &models.TestCase{
				Name: "test-1",
				HTTPReq: models.HTTPReq{
					Header: map[string]string{"X-Tenant-Id": "tenant-a"},
				},
			}
			open := r.openingOf(nil, "test-set-0", tc)
			if hooks.calls != 1 {
				t.Fatalf("provider calls = %d, want 1", hooks.calls)
			}
			if open.absentPropagated["x-tenant-id"] != "tenant-a" {
				t.Fatalf("opening absentPropagated = %+v, want x-tenant-id=tenant-a", open.absentPropagated)
			}

			// Staging (open == nil) must NOT carry AbsentPropagatedHeaders.
			if err := r.SendMockFilterParamsToAgent(context.Background(), nil, models.BaseTime, time.Now(), nil, nil, false, recordedSetShape{}, nil); err != nil {
				t.Fatal(err)
			}
			if len(instr.sent) != 1 || len(instr.sent[0].AbsentPropagatedHeaders) != 0 {
				t.Fatalf("staging call carried absent headers: %+v", instr.sent)
			}

			// Non-proven per-test call forwards open.absentPropagated.
			t1 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
			if err := r.SendMockFilterParamsToAgent(context.Background(), []string{"m1"}, t1, t1.Add(time.Second), nil, nil, true, recordedSetShape{}, &open); err != nil {
				t.Fatal(err)
			}
			if instr.sent[1].AbsentPropagatedHeaders["x-tenant-id"] != "tenant-a" {
				t.Fatalf("per-test SendMockFilterParamsToAgent lost absent headers: %+v", instr.sent[1].AbsentPropagatedHeaders)
			}

			// Proven serveExactTest forwards open.absentPropagated, and
			// serveExactPool sends nil.
			plan := &exactPlan{
				owned: map[string][]string{"test-1": {"m1"}},
				ahead: map[string][]string{"test-2": {"m2"}},
			}
			if err := r.serveExactTest(context.Background(), plan, "test-1", open); err != nil {
				t.Fatal(err)
			}
			if instr.sent[2].AbsentPropagatedHeaders["x-tenant-id"] != "tenant-a" {
				t.Fatalf("serveExactTest lost absent headers: %+v", instr.sent[2].AbsentPropagatedHeaders)
			}
			if err := r.serveExactPool(context.Background(), plan, "test-2"); err != nil {
				t.Fatal(err)
			}
			if len(instr.sent[3].AbsentPropagatedHeaders) != 0 {
				t.Fatalf("serveExactPool must not send absent headers: %+v", instr.sent[3].AbsentPropagatedHeaders)
			}
			if r.absentNotApplied.reason() != "" {
				t.Fatalf("acked agent should have empty not-applied reason, got %q", r.absentNotApplied.reason())
			}
		})
	}
}

// Unacked old agent -> explicit "not applied" notice (both with
// AgentClient over HTTP and through Replayer.sendFilter).
func TestUnackedOldAgentRecordsAbsentHeadersNotAppliedNotice(t *testing.T) {
	t.Run("with_agent_version", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(models.AgentVersionHeader, "v3.5.0")
			// Intentionally omit X-Keploy-Absent-Propagated-Headers to simulate an older agent.
			_ = json.NewEncoder(w).Encode(models.AgentResp{IsSuccess: true})
		}))
		t.Cleanup(srv.Close)

		cfg := config.New()
		cfg.Agent.AgentURI = srv.URL
		client := agenthttp.New(zap.NewNop(), nil, cfg)
		r := &Replayer{
			logger:          zap.NewNop(),
			config:          cfg,
			instrumentation: client,
			instrument:      true,
		}
		err := r.sendFilter(context.Background(), models.MockFilterParams{
			AfterTime:               time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC),
			BeforeTime:              time.Date(2026, 10, 1, 10, 0, 1, 0, time.UTC),
			AbsentPropagatedHeaders: map[string]string{"x-tenant-id": "A"},
		})
		if err != nil {
			t.Fatalf("sendFilter: %v", err)
		}
		want := "absent propagated-header rules not applied: agent v3.5.0 predates them"
		if got := r.absentNotApplied.reason(); got != want {
			t.Fatalf("reason = %q, want %q", got, want)
		}
	})

	t.Run("without_agent_version", func(t *testing.T) {
		instr := &recordingAckInstr{ack: pkg.FilterAck{AbsentPropagatedApplied: false}}
		r := &Replayer{
			logger:          zap.NewNop(),
			config:          config.New(),
			instrumentation: instr,
			instrument:      true,
		}
		err := r.sendFilter(context.Background(), models.MockFilterParams{
			AfterTime:               time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC),
			BeforeTime:              time.Date(2026, 10, 1, 10, 0, 1, 0, time.UTC),
			AbsentPropagatedHeaders: map[string]string{"x-tenant-id": "A"},
		})
		if err != nil {
			t.Fatalf("sendFilter: %v", err)
		}
		want := "absent propagated-header rules not applied: agent predates them"
		if got := r.absentNotApplied.reason(); got != want {
			t.Fatalf("reason = %q, want %q", got, want)
		}
	})
}

func TestSummarizeExcusedAbsentHeaders(t *testing.T) {
	got := summarizeExcusedAbsentHeaders(map[string]models.MockState{
		"m1": {Name: "m1", ExcusedAbsentHeaders: []string{"x-tenant-id", "x-region"}},
		"m2": {Name: "m2", ExcusedAbsentHeaders: []string{"x-tenant-id"}},
		"m3": {Name: "m3"},
	})
	want := []models.ExcusedAbsentHeaderSummary{
		{Name: "x-region", Calls: 1},
		{Name: "x-tenant-id", Calls: 2},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("summarizeExcusedAbsentHeaders = %+v, want %+v", got, want)
	}
}

type agentHeadersProviderHooks struct {
	TestHooks
	opening  OpeningAbsentHeaders
	respHdrs map[string]AbsentHeaderReason
	calls    int
}

func (h *agentHeadersProviderHooks) AbsentAgentHeaders(_ string, tc *models.TestCase) OpeningAbsentHeaders {
	h.calls++
	if tc == nil {
		return OpeningAbsentHeaders{}
	}
	return h.opening
}

func (h *agentHeadersProviderHooks) AbsentResponseHeaders(_ string, tc *models.TestCase) map[string]AbsentHeaderReason {
	if tc == nil {
		return nil
	}
	return h.respHdrs
}

func TestOpeningAbsentAgentHeadersProviderAndLegacyFallbackInBothModes(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			t.Run("rich_provider_forwards_all_three_and_records_reasons", func(t *testing.T) {
				hooks := &agentHeadersProviderHooks{
					opening: OpeningAbsentHeaders{
						Propagated: map[string]string{"x-tenant-id": "tenant-a"},
						HopMinted:  map[string]string{"x-route-chain": "route-east"},
						MintedKeys: []string{"elastic-apm-traceparent", "x-sampled"},
						Reasons: map[string]AbsentHeaderReason{
							"x-tenant-id":             {Rule: "agent_headers_propagated", Reason: "propagated from incoming request"},
							"x-route-chain":           {Rule: "agent_headers_hop_minted", Reason: "hop-minted from test response"},
							"elastic-apm-traceparent": {Rule: "agent_headers_minted_catalog", Reason: "minted by dropped agent"},
							"x-sampled":               {Rule: "agent_headers_universal", Reason: "present on every recorded outgoing call"},
						},
					},
				}
				instr := &recordingAckInstr{ack: pkg.FilterAck{AbsentPropagatedApplied: true}}
				r := &Replayer{
					logger:          zap.NewNop(),
					config:          config.New(),
					hookImpl:        hooks,
					instrumentation: instr,
					instrument:      true,
				}
				tc := &models.TestCase{Name: "test-1"}
				open := r.openingOf(nil, "test-set-0", tc)
				if hooks.calls != 1 {
					t.Fatalf("provider calls = %d, want 1", hooks.calls)
				}
				if open.absentPropagated["x-tenant-id"] != "tenant-a" ||
					open.absentHopMinted["x-route-chain"] != "route-east" ||
					!slices.Equal(open.absentMintedKeys, []string{"elastic-apm-traceparent", "x-sampled"}) {
					t.Fatalf("unexpected opening: %+v", open)
				}

				// Non-proven per-test call forwards all three.
				t1 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
				if err := r.SendMockFilterParamsToAgent(context.Background(), []string{"m1"}, t1, t1.Add(time.Second), nil, nil, true, recordedSetShape{}, &open); err != nil {
					t.Fatal(err)
				}
				p := instr.sent[0]
				if p.AbsentPropagatedHeaders["x-tenant-id"] != "tenant-a" ||
					p.AbsentHopMintedHeaders["x-route-chain"] != "route-east" ||
					!slices.Equal(p.AbsentMintedAgentKeys, []string{"elastic-apm-traceparent", "x-sampled"}) {
					t.Fatalf("SendMockFilterParamsToAgent lost fields: %+v", p)
				}

				// Proven serveExactTest forwards all three; serveExactPool sends none.
				plan := &exactPlan{
					owned: map[string][]string{"test-1": {"m1"}},
					ahead: map[string][]string{"test-2": {"m2"}},
				}
				if err := r.serveExactTest(context.Background(), plan, "test-1", open); err != nil {
					t.Fatal(err)
				}
				pe := instr.sent[1]
				if pe.AbsentPropagatedHeaders["x-tenant-id"] != "tenant-a" ||
					pe.AbsentHopMintedHeaders["x-route-chain"] != "route-east" ||
					!slices.Equal(pe.AbsentMintedAgentKeys, []string{"elastic-apm-traceparent", "x-sampled"}) {
					t.Fatalf("serveExactTest lost fields: %+v", pe)
				}
				if err := r.serveExactPool(context.Background(), plan, "test-2"); err != nil {
					t.Fatal(err)
				}
				if instr.sent[2].HasAbsentAgentHeaders() {
					t.Fatalf("serveExactPool must not send absent agent headers: %+v", instr.sent[2])
				}

				// Summarize attaches Rule and Reason from opening provider.
				summary := r.absentExcused.summarize(map[string]models.MockState{
					"m1": {Name: "m1", ExcusedAbsentHeaders: []string{"x-tenant-id", "x-route-chain", "x-sampled"}},
				})
				want := []models.ExcusedAbsentHeaderSummary{
					{Name: "x-route-chain", Calls: 1, Rule: "agent_headers_hop_minted", Reason: "hop-minted from test response"},
					{Name: "x-sampled", Calls: 1, Rule: "agent_headers_universal", Reason: "present on every recorded outgoing call"},
					{Name: "x-tenant-id", Calls: 1, Rule: "agent_headers_propagated", Reason: "propagated from incoming request"},
				}
				if !slices.Equal(summary, want) {
					t.Fatalf("summary = %+v, want %+v", summary, want)
				}
			})

			t.Run("legacy_provider_defaults_rule_and_reason", func(t *testing.T) {
				hooks := &absentProviderHooks{headers: map[string]string{"X-Tenant-Id": "tenant-a"}}
				r := &Replayer{
					logger:   zap.NewNop(),
					config:   config.New(),
					hookImpl: hooks,
				}
				_ = r.openingOf(nil, "test-set-0", &models.TestCase{Name: "test-1"})
				summary := r.absentExcused.summarize(map[string]models.MockState{
					"m1": {Name: "m1", ExcusedAbsentHeaders: []string{"x-tenant-id"}},
				})
				want := []models.ExcusedAbsentHeaderSummary{
					{Name: "x-tenant-id", Calls: 1, Rule: "agent_headers", Reason: "propagated from incoming request"},
				}
				if !slices.Equal(summary, want) {
					t.Fatalf("legacy fallback summary = %+v, want %+v", summary, want)
				}
			})
		})
	}
}

func TestTestResponseAbsentHeadersProviderAndAggregationInBothModes(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			hooks := &agentHeadersProviderHooks{
				opening: OpeningAbsentHeaders{
					HopMinted: map[string]string{"x-route-chain": "route-east"},
					Reasons: map[string]AbsentHeaderReason{
						"x-route-chain": {Rule: "agent_headers_hop_minted", Reason: "hop-minted from test response"},
					},
				},
				respHdrs: map[string]AbsentHeaderReason{
					"X-Route-Chain": {Rule: "agent_headers_hop_minted", Reason: "hop-minted from test response"},
				},
			}
			r := &Replayer{
				logger:   zap.NewNop(),
				config:   config.New(),
				hookImpl: hooks,
			}

			tc := &models.TestCase{
				Name: "test-1",
				HTTPResp: models.HTTPResp{
					StatusCode: 200,
					Header: map[string]string{
						"Content-Type":  "application/json",
						"X-Route-Chain": "route-east",
					},
					Body: `{"ok":true}`,
				},
			}
			_ = r.openingOf(nil, "test-set-0", tc)

			// 1. Absent response header in provider map is excused (passes) and counted once.
			pass, _ := r.compareHTTPRespForReplay(tc, &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       `{"ok":true}`,
			}, "test-set-0", true)
			if !pass {
				t.Fatal("expected absent hop-minted response header to be excused")
			}

			// 2. Present-but-different value MUST still fail.
			tcDiff := &models.TestCase{
				Name: "test-1-diff",
				HTTPResp: models.HTTPResp{
					StatusCode: 200,
					Header: map[string]string{
						"Content-Type":  "application/json",
						"X-Route-Chain": "route-east",
					},
					Body: `{"ok":true}`,
				},
			}
			passDiff, _ := r.compareHTTPRespForReplay(tcDiff, &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json", "X-Route-Chain": "route-west"},
				Body:       `{"ok":true}`,
			}, "test-set-0", false)
			if passDiff {
				t.Fatal("expected present-but-different response header to FAIL")
			}

			// 3. Extra live header absent in recording MUST still fail.
			tcNoRoute := &models.TestCase{
				Name: "test-2",
				HTTPResp: models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       `{"ok":true}`,
				},
			}
			passExtra, _ := r.compareHTTPRespForReplay(tcNoRoute, &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json", "X-Route-Chain": "route-east"},
				Body:       `{"ok":true}`,
			}, "test-set-0", false)
			if passExtra {
				t.Fatal("expected extra live response header absent in recording to FAIL")
			}

			// 4. Aggregated TestReport.ExcusedAbsentHeaders combines served mock excusal + response excusal with Rule & Reason.
			summary := r.absentExcused.summarize(map[string]models.MockState{
				"m1": {Name: "m1", ExcusedAbsentHeaders: []string{"x-route-chain"}},
			})
			want := []models.ExcusedAbsentHeaderSummary{
				{Name: "x-route-chain", Calls: 2, Rule: "agent_headers_hop_minted", Reason: "hop-minted from test response"},
			}
			if !slices.Equal(summary, want) {
				t.Fatalf("aggregated summary = %+v, want %+v", summary, want)
			}

			// 5. Retry cycle where test-1 no longer excuses any response header clears
			// test-1's stale response entry while preserving other tests' entries.
			tcOther := &models.TestCase{
				Name: "test-other",
				HTTPResp: models.HTTPResp{
					StatusCode: 200,
					Header: map[string]string{
						"Content-Type":  "application/json",
						"X-Route-Chain": "route-east",
					},
					Body: `{"ok":true}`,
				},
			}
			if passOther, _ := r.compareHTTPRespForReplay(tcOther, &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       `{"ok":true}`,
			}, "test-set-0", false); !passOther {
				t.Fatal("expected test-other absent response header to be excused")
			}
			if passRetry, _ := r.compareHTTPRespForReplay(tc, &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json", "X-Route-Chain": "route-east"},
				Body:       `{"ok":true}`,
			}, "test-set-0", false); !passRetry {
				t.Fatal("expected retry of test-1 with present header to pass")
			}
			summaryAfterRetry := r.absentExcused.summarize(nil)
			wantAfterRetry := []models.ExcusedAbsentHeaderSummary{
				{Name: "x-route-chain", Calls: 1, Rule: "agent_headers_hop_minted", Reason: "hop-minted from test response"},
			}
			if !slices.Equal(summaryAfterRetry, wantAfterRetry) {
				t.Fatalf("summary after retry = %+v, want %+v (test-1 cleared, test-other preserved)", summaryAfterRetry, wantAfterRetry)
			}
		})
	}
}

func TestUnackedOldAgentNoticeForHopMintedAndMintedKeys(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params models.MockFilterParams
	}{
		{
			name: "hop_minted",
			params: models.MockFilterParams{
				AfterTime:              time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC),
				BeforeTime:             time.Date(2026, 10, 1, 10, 0, 1, 0, time.UTC),
				AbsentHopMintedHeaders: map[string]string{"x-route-chain": "r1"},
			},
		},
		{
			name: "minted_keys",
			params: models.MockFilterParams{
				AfterTime:             time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC),
				BeforeTime:            time.Date(2026, 10, 1, 10, 0, 1, 0, time.UTC),
				AbsentMintedAgentKeys: []string{"x-sampled"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			instr := &recordingAckInstr{ack: pkg.FilterAck{AbsentPropagatedApplied: false}, version: "v3.5.0"}
			r := &Replayer{
				logger:          zap.NewNop(),
				config:          config.New(),
				instrumentation: instr,
				instrument:      true,
			}
			if err := r.sendFilter(context.Background(), tc.params); err != nil {
				t.Fatalf("sendFilter: %v", err)
			}
			want := "absent propagated-header rules not applied: agent v3.5.0 predates them"
			if got := r.absentNotApplied.reason(); got != want {
				t.Fatalf("reason = %q, want %q", got, want)
			}
		})
	}
}
