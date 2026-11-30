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

// §5.1 row 9: Unacked old agent -> explicit "not applied" notice (both with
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
