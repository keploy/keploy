package replay

import (
	"context"
	"encoding/gob"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	httpclient "go.keploy.io/server/v3/pkg/platform/http"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/templates"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// stubExactProber implements pkg.ExactServingProber, pkg.StartupHealthReader,
// and pkg.AgentVersionReader for deterministic per-set decision tests.
type stubExactProber struct {
	*prInstr
	mu            sync.Mutex
	supported     bool
	probeErr      error
	failFirstN    int
	version       string
	startupHealth http.Header
	probes        int
}

func (s *stubExactProber) SupportsExactServing(_ context.Context) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.probes++
	if s.failFirstN > 0 && s.probes <= s.failFirstN {
		return false, s.probeErr
	}
	if s.failFirstN == 0 && s.probeErr != nil {
		return false, s.probeErr
	}
	return s.supported, nil
}

func (s *stubExactProber) AgentVersion() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.version
}

func (s *stubExactProber) TakeStartupHealth() http.Header {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.startupHealth
	s.startupHealth = nil
	return h
}

// TestResolveExactServingForSet_AllDecisionsAndLogLines verifies:
// (1) the released version (omits X-Keploy-Exact-Serving and X-Keploy-Agent-Version on
//
//	/health) -> legacy path + one WARN log (omitting empty agent_version)
//
// (2) downgrade strict -> legacy (healthHdr or probe) NEVER leaks
//
//	stale "the released version" into the fallback log
//
// (3) probe failure/timeout -> fails closed as not judged (INTERNAL_ERR) after
//
//	retries (never silently falls back to legacy on a transient error)
//
// (4) pre-fetched healthHdr (DockerCompose) and consume-once StartupHealthReader
//
//	(Native/DockerRun Set 1) make zero extra /agent/health probes on Set 1
//	while Set 2 re-probes
//
// (5) agent upgraded/downgraded between sets re-decides per set
// (6) remote-agent mode (!r.instrument && !r.noAgent) still resolves per-set
// (7) all replay ExactMatching sites honor the per-set decision
// (8) two concurrent Replayers (two pods with different agents) never interfere.
func TestResolveExactServingForSet_AllDecisionsAndLogLines(t *testing.T) {
	newReplayer := func(prober *stubExactProber) (*Replayer, *observer.ObservedLogs) {
		core, logs := observer.New(zap.InfoLevel)
		cfg := &config.Config{}
		cfg.Agent.AgentURI = "http://10.0.0.1:36789/agent"
		cfg.Test.Learn = true
		r := &Replayer{
			logger:          zap.New(core),
			config:          cfg,
			instrument:      true,
			instrumentation: prober,
		}
		return r, logs
	}

	origDelay := exactProbeRetryDelay
	exactProbeRetryDelay = time.Millisecond
	t.Cleanup(func() { exactProbeRetryDelay = origDelay })

	t.Run("real the released version falls back to released path with one WARN line and report warning", func(t *testing.T) {
		p := &stubExactProber{prInstr: &prInstr{}, supported: false, version: ""}
		r, logs := newReplayer(p)

		if err := r.resolveExactServingForSet(context.Background(), "test-set-0", nil); err != nil {
			t.Fatalf("resolveExactServingForSet err = %v, want nil", err)
		}
		if r.exactMatchingForSet() {
			t.Fatal("exactMatchingForSet = true, want false")
		}
		if r.exactServing() {
			t.Fatal("exactServing = true, want false")
		}
		if r.learning() {
			t.Fatal("learning = true, want false")
		}
		// failTestsWithMissesForPlanWith must NOT fail a passed test on legacy path.
		res := []models.TestResult{{
			TestCaseID: "test-1",
			Status:     models.TestStatusPassed,
			FailureInfo: models.FailureInfo{UnmatchedCalls: []models.UnmatchedCall{{
				Protocol: "HTTP", ActualSummary: "POST /orders",
				ClosestMock: "mock-1", MatchPhase: models.MatchPhaseBody, Kind: models.MissInTest,
			}}},
		}}
		if failed := failTestsWithMissesForPlanWith(nil, res, nil, nil, nil, r.exactMatchingForSet()); len(failed) != 0 || res[0].Status != models.TestStatusPassed {
			t.Fatalf("legacy failTestsWithMissesForPlanWith failed=%v status=%s; want empty/PASSED", failed, res[0].Status)
		}
		// openingOf / testVariables must produce no exact vars/request and skip
		// variableReader on the legacy path (even when captures are present).
		tc := &models.TestCase{
			Name:    "test-1",
			Kind:    models.HTTP,
			HTTPReq: models.HTTPReq{Method: "GET", URL: "http://app/items/42"},
		}
		if open := r.openingOf(nil, "test-set-0", tc); len(open.vars) != 0 || open.request != nil {
			t.Fatalf("legacy openingOf = (vars=%v, req=%v), want empty/nil", open.vars, open.request)
		}
		var warned bool
		caps := []templates.Capture{{Key: "id", Value: "42"}}
		if bound, fails, unjudged := r.testVariables(context.Background(), nil, tc, caps, nil, &warned); len(bound) != 0 || len(fails) != 0 || unjudged != "" {
			t.Fatalf("legacy testVariables = (%v, %v, %q), want nil/nil/empty", bound, fails, unjudged)
		}

		entries := logs.FilterMessage(exactLegacyNotice).All()
		if len(entries) != 1 {
			t.Fatalf("got %d legacy log entries, want 1", len(entries))
		}
		if entries[0].Level != zap.WarnLevel {
			t.Fatalf("legacy log level = %s, want WARN", entries[0].Level)
		}
		ctxMap := entries[0].ContextMap()
		if ctxMap["test_set"] != "test-set-0" || ctxMap["agent_uri"] == "" {
			t.Fatalf("unexpected log fields: %v", ctxMap)
		}
		if _, hasVer := ctxMap["agent_version"]; hasVer {
			t.Fatalf("unexpected agent_version field when agent sent no version: %v", ctxMap)
		}
		if w := r.exactLegacyWarning(); w != exactLegacyNotice {
			t.Fatalf("exactLegacyWarning = %q, want %q", w, exactLegacyNotice)
		}
		// Second legacy set in the same run must stay on the legacy path
		// WITHOUT repeating the WARN log or CaptureWarning.
		r.resetExactForSet()
		if err := r.resolveExactServingForSet(context.Background(), "test-set-1", nil); err != nil {
			t.Fatalf("resolveExactServingForSet(test-set-1) err = %v", err)
		}
		if r.exactMatchingForSet() {
			t.Fatal("exactMatchingForSet = true on second legacy set, want false")
		}
		if got := len(logs.FilterMessage(exactLegacyNotice).All()); got != 1 {
			t.Fatalf("legacy notice logged %d times in one run, want 1", got)
		}
		if w := r.exactLegacyWarning(); w != "" {
			t.Fatalf("second legacy set exactLegacyWarning = %q, want empty (once per run)", w)
		}
		// A new run resets the notice latch and emits once again.
		r.resetExactRunNotice()
		r.resetExactForSet()
		if err := r.resolveExactServingForSet(context.Background(), "test-set-2", nil); err != nil {
			t.Fatalf("resolveExactServingForSet(test-set-2) err = %v", err)
		}
		if got := len(logs.FilterMessage(exactLegacyNotice).All()); got != 2 {
			t.Fatalf("legacy notice after new run logged %d times, want 2", got)
		}
		if w := r.exactLegacyWarning(); w != exactLegacyNotice {
			t.Fatalf("new run exactLegacyWarning = %q, want %q", w, exactLegacyNotice)
		}
	})

	t.Run("probe failure or timeout retries and returns error instead of turning strict off", func(t *testing.T) {
		p := &stubExactProber{prInstr: &prInstr{}, supported: false, version: "v3.13.24", probeErr: context.DeadlineExceeded}
		r, logs := newReplayer(p)

		err := r.resolveExactServingForSet(context.Background(), "test-set-timeout", nil)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("resolveExactServingForSet err = %v, want DeadlineExceeded", err)
		}
		if !strings.Contains(err.Error(), "stopping the run") {
			t.Fatalf("resolveExactServingForSet err = %q, want mention of stopping the run", err.Error())
		}
		if p.probes != exactProbeMaxAttempts {
			t.Fatalf("probes = %d, want %d retries", p.probes, exactProbeMaxAttempts)
		}
		if !r.exactMatchingForSet() {
			t.Fatal("probe error must NOT flip exactMatchingForSet to false")
		}
		entries := logs.FilterMessage("agent exact-serving health probe failed; stopping the run instead of falling back to legacy matching").All()
		if len(entries) != 1 || entries[0].Level != zap.ErrorLevel {
			t.Fatalf("got %d ERROR log entries, want 1: %+v", len(entries), entries)
		}
		ctxMap := entries[0].ContextMap()
		if ctxMap["test_set"] != "test-set-timeout" || ctxMap["error"] == "" {
			t.Fatalf("unexpected probe-failure log fields: %v", ctxMap)
		}
	})

	t.Run("transient probe failure recovers on retry and stays exact", func(t *testing.T) {
		p := &stubExactProber{
			prInstr:    &prInstr{},
			supported:  true,
			version:    "v3.13.24",
			probeErr:   errors.New("temporary 503"),
			failFirstN: 2,
		}
		r, _ := newReplayer(p)
		if err := r.resolveExactServingForSet(context.Background(), "test-set-retry-ok", nil); err != nil {
			t.Fatalf("resolveExactServingForSet err = %v, want nil after retry recovery", err)
		}
		if p.probes != 3 {
			t.Fatalf("probes = %d, want 3", p.probes)
		}
		if !r.exactMatchingForSet() {
			t.Fatal("exactMatchingForSet = false after transient recovery, want true")
		}
	})

	t.Run("instrumentation without ExactServingProber logs INFO and assumes exact", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		r := &Replayer{
			logger:          zap.New(core),
			config:          &config.Config{},
			instrument:      true,
			instrumentation: &prInstr{}, // does not implement ExactServingProber
		}
		if err := r.resolveExactServingForSet(context.Background(), "test-set-no-prober", nil); err != nil {
			t.Fatalf("resolveExactServingForSet err = %v, want nil", err)
		}
		if !r.exactMatchingForSet() {
			t.Fatal("exactMatchingForSet = false without prober, want true")
		}
		entries := logs.FilterMessage("instrumentation does not expose exact-serving health probe; assuming exact serving for this test set").All()
		if len(entries) != 1 || entries[0].Level != zap.InfoLevel {
			t.Fatalf("got %d INFO entries for missing prober, want 1: %+v", len(entries), entries)
		}
	})

	t.Run("prefetched health headers avoid any second HTTP probe and never leak stale version", func(t *testing.T) {
		// Stub carries stale "the released version" from an earlier set; Set 2 gets a real
		// the released version healthHdr with neither ExactServing nor AgentVersion.
		p := &stubExactProber{prInstr: &prInstr{}, supported: true, version: "v3.13.24"}
		r, logs := newReplayer(p)

		realLegacyHdr := http.Header{}
		if err := r.resolveExactServingForSet(context.Background(), "test-set-1", realLegacyHdr); err != nil {
			t.Fatalf("test-set-1 err = %v", err)
		}
		if r.exactMatchingForSet() {
			t.Fatal("exactMatchingForSet = true for legacy healthHdr, want false")
		}
		if p.probes != 0 {
			t.Fatalf("SupportsExactServing called %d times when healthHdr was provided, want 0", p.probes)
		}
		if logs.Len() != 1 || logs.All()[0].Level != zap.WarnLevel || logs.All()[0].Message != exactLegacyNotice {
			t.Fatalf("unexpected log entries (must be plain WARN notice): %v", logs.All())
		}
		if _, hasVer := logs.All()[0].ContextMap()["agent_version"]; hasVer {
			t.Fatalf("unexpected stale agent_version field on real the released version healthHdr: %v", logs.All()[0].ContextMap())
		}

		// Strict header from AgentHealthTickerWithAnswer: switches back to true with zero probes.
		strictHdr := http.Header{models.ExactServingAckHeader: []string{models.ExactServingAckV1}}
		if err := r.resolveExactServingForSet(context.Background(), "test-set-2", strictHdr); err != nil {
			t.Fatalf("test-set-2 err = %v", err)
		}
		if !r.exactMatchingForSet() {
			t.Fatal("exactMatchingForSet = false for strict healthHdr, want true")
		}
		if r.exactLegacyWarning() != "" {
			t.Fatalf("exactLegacyWarning not cleared on strict set: %q", r.exactLegacyWarning())
		}
		if p.probes != 0 {
			t.Fatalf("SupportsExactServing called %d times when healthHdr was provided, want 0", p.probes)
		}
	})

	t.Run("consume-once StartupHealthReader avoids Set 1 probe on native/docker-run and re-probes Set 2", func(t *testing.T) {
		p := &stubExactProber{
			prInstr:       &prInstr{},
			supported:     true,
			version:       "v3.13.24",
			startupHealth: http.Header{}, // the released version startup /health answer
		}
		r, _ := newReplayer(p)

		// Set 1 consumes waitForAgent's startup health header -> 0 extra probes.
		if err := r.resolveExactServingForSet(context.Background(), "set-1", nil); err != nil {
			t.Fatalf("set-1 err = %v", err)
		}
		if r.exactMatchingForSet() {
			t.Fatal("set-1: got true, want false from startupHealth")
		}
		if p.probes != 0 {
			t.Fatalf("set-1 probes = %d, want 0 (reused startupHealth)", p.probes)
		}
		// Set 2 sees startupHealth already consumed -> probes the live agent afresh.
		if err := r.resolveExactServingForSet(context.Background(), "set-2", nil); err != nil {
			t.Fatalf("set-2 err = %v", err)
		}
		if !r.exactMatchingForSet() {
			t.Fatal("set-2: got false, want true from live probe")
		}
		if p.probes != 1 {
			t.Fatalf("set-2 probes = %d, want 1", p.probes)
		}
	})

	t.Run("remote-agent mode (!instrument && !noAgent) still resolves per-set", func(t *testing.T) {
		p := &stubExactProber{prInstr: &prInstr{}, supported: true, version: "v3.13.24"}
		r, _ := newReplayer(p)
		r.instrument = false
		r.noAgent = false

		if err := r.resolveExactServingForSet(context.Background(), "remote-strict", nil); err != nil {
			t.Fatalf("remote-strict err = %v", err)
		}
		if !r.exactMatchingForSet() {
			t.Fatal("remote-agent the released version: exactMatchingForSet = false, want true")
		}
		p.mu.Lock()
		p.supported = false
		p.version = ""
		p.mu.Unlock()
		if err := r.resolveExactServingForSet(context.Background(), "remote-legacy", nil); err != nil {
			t.Fatalf("remote-legacy err = %v", err)
		}
		if r.exactMatchingForSet() {
			t.Fatal("remote-agent the released version: exactMatchingForSet = true, want false")
		}
	})

	t.Run("agent replaced between sets re-decides per set", func(t *testing.T) {
		p := &stubExactProber{prInstr: &prInstr{}, supported: false, version: ""}
		r, _ := newReplayer(p)

		if err := r.resolveExactServingForSet(context.Background(), "set-1", nil); err != nil {
			t.Fatalf("set-1 err = %v", err)
		}
		if r.exactMatchingForSet() {
			t.Fatal("set-1: got true, want false")
		}
		// Agent rolled to the released version between sets.
		p.mu.Lock()
		p.supported = true
		p.version = "v3.13.24"
		p.mu.Unlock()
		if err := r.resolveExactServingForSet(context.Background(), "set-2", nil); err != nil {
			t.Fatalf("set-2 err = %v", err)
		}
		if !r.exactMatchingForSet() {
			t.Fatal("set-2 after upgrade: got false, want true")
		}
		// Agent rolled back to the released version between sets.
		p.mu.Lock()
		p.supported = false
		p.version = ""
		p.mu.Unlock()
		if err := r.resolveExactServingForSet(context.Background(), "set-3", nil); err != nil {
			t.Fatalf("set-3 err = %v", err)
		}
		if r.exactMatchingForSet() {
			t.Fatal("set-3 after rollback: got true, want false")
		}
		if p.probes != 3 {
			t.Fatalf("probes = %d, want 3 (one per set)", p.probes)
		}
	})

	t.Run("two pods with different agents keep independent per-replayer state", func(t *testing.T) {
		oldPod, _ := newReplayer(&stubExactProber{prInstr: &prInstr{}, supported: false})
		newPod, _ := newReplayer(&stubExactProber{prInstr: &prInstr{}, supported: true, version: "v3.13.24"})

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if err := oldPod.resolveExactServingForSet(context.Background(), "set-old", nil); err != nil {
					t.Errorf("oldPod err = %v", err)
				}
				if oldPod.exactMatchingForSet() {
					t.Errorf("oldPod leaked strict state on iter %d", i)
				}
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if err := newPod.resolveExactServingForSet(context.Background(), "set-new", nil); err != nil {
					t.Errorf("newPod err = %v", err)
				}
				if !newPod.exactMatchingForSet() {
					t.Errorf("newPod leaked legacy state on iter %d", i)
				}
			}
		}()
		wg.Wait()
	})
}

// wireCapture records every HTTP request sent by the replayer's AgentClient to
// a simulated agent server so the new strict replayer against a the released version
// agent can be verified against exact legacy mode wire & report invariants.
type wireCapture struct {
	mu                   sync.Mutex
	healthCalls          int
	healthStatus         int
	methodsPaths         []string
	outgoingReqs         []models.OutgoingOptions
	filterParams         []models.MockFilterParams
	mockErrors           []models.UnmatchedCall
	mockErrorsOnCall     func(callNum int) []models.UnmatchedCall
	mockErrorsCalls      int
	advertise            bool
	storeMocksAck        bool
	storeMocksConcurrent bool
	dropMidSetAckAfter   int
	updateCalls          int
	version              string
	loadedMocks          int
}

func (c *wireCapture) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()

		c.mu.Lock()
		c.methodsPaths = append(c.methodsPaths, r.Method+" "+r.URL.Path)
		advertise := c.advertise
		storeMocksAck := c.storeMocksAck
		storeMocksConcurrent := c.storeMocksConcurrent
		healthStatus := c.healthStatus
		ver := c.version
		c.mu.Unlock()

		// Legacy /agent/health does NOT emit X-Keploy-Agent-Version;
		// only emit it when version is explicitly configured (e.g. the released version).
		if ver != "" {
			w.Header().Set(models.AgentVersionHeader, ver)
		}

		switch r.URL.Path {
		case "/agent/health":
			c.mu.Lock()
			c.healthCalls++
			c.mu.Unlock()
			if healthStatus != 0 && healthStatus != http.StatusOK {
				w.WriteHeader(healthStatus)
				return
			}
			if advertise {
				w.Header().Set(models.ExactServingAckHeader, models.ExactServingAckV1)
			}
			if provenswitch.On() {
				w.Header().Set(provenswitch.HealthHeader, provenswitch.State())
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`"OK"`))

		case "/agent/mock":
			var req models.OutgoingReq
			_ = json.Unmarshal(body, &req)
			c.mu.Lock()
			c.outgoingReqs = append(c.outgoingReqs, req.OutgoingOptions)
			c.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(models.AgentResp{IsSuccess: true})

		case "/agent/storemocks":
			dec := gob.NewDecoder(strings.NewReader(string(body)))
			var hdr models.MockStreamHeader
			if err := dec.Decode(&hdr); err == nil {
				total := hdr.FilteredCount + hdr.UnfilteredCount
				for i := 0; i < total; i++ {
					var m models.Mock
					_ = dec.Decode(&m)
				}
				c.mu.Lock()
				c.loadedMocks = total
				c.mu.Unlock()
			}
			if advertise || storeMocksAck {
				w.Header().Set(models.ExactServingAckHeader, models.ExactServingAckV1)
			}
			if storeMocksConcurrent {
				w.Header().Set(models.ExactConcurrentHeader, models.ExactConcurrentServes)
			}
			w.Header().Set("Content-Type", "application/x-gob")
			w.WriteHeader(http.StatusOK)
			_ = gob.NewEncoder(w).Encode(models.AgentResp{IsSuccess: true})

		case "/agent/updatemockparams":
			var req models.UpdateMockParamsReq
			_ = json.Unmarshal(body, &req)
			c.mu.Lock()
			c.filterParams = append(c.filterParams, req.FilterParams)
			c.updateCalls++
			callNum := c.updateCalls
			dropAfter := c.dropMidSetAckAfter
			c.mu.Unlock()
			if advertise && req.FilterParams.Exact != nil && (dropAfter == 0 || callNum <= dropAfter) {
				w.Header().Set(models.ExactServingAckHeader, models.ExactServingAckV1)
			}
			if advertise && req.FilterParams.TestRequest != nil {
				w.Header().Set(models.TestRequestReadHeader, models.TestRequestRead)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(models.AgentResp{IsSuccess: true})

		case "/agent/ready":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(models.AgentResp{IsSuccess: true})

		case "/agent/mock/stats":
			c.mu.Lock()
			loaded := c.loadedMocks
			c.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(models.MockStats{Loaded: loaded})

		case "/agent/consumedmocks":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))

		case "/agent/mockerrors":
			c.mu.Lock()
			c.mockErrorsCalls++
			callNum := c.mockErrorsCalls
			fn := c.mockErrorsOnCall
			errs := append([]models.UnmatchedCall(nil), c.mockErrors...)
			c.mu.Unlock()
			if fn != nil {
				errs = fn(callNum)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(errs)

		case "/agent/variables":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))

		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}
	})
}

// wireAgentInstr routes all agent RPCs through the real httpclient.AgentClient
// to a simulated agent HTTP server so the exact wire payloads are exercised.
type wireAgentInstr struct {
	*prInstr
	client *httpclient.AgentClient
}

func (w *wireAgentInstr) MockOutgoing(ctx context.Context, opts models.OutgoingOptions) error {
	return w.client.MockOutgoing(ctx, opts)
}

func (w *wireAgentInstr) StoreMocks(ctx context.Context, f, u []*models.Mock) error {
	return w.client.StoreMocks(ctx, f, u)
}

func (w *wireAgentInstr) UpdateMockParams(ctx context.Context, params models.MockFilterParams) error {
	return w.client.UpdateMockParams(ctx, params)
}

func (w *wireAgentInstr) SendTestCaseFilter(ctx context.Context, params models.MockFilterParams) (bool, error) {
	return w.client.SendTestCaseFilter(ctx, params)
}

func (w *wireAgentInstr) TestVariables(ctx context.Context) ([]models.VariableBinding, error) {
	return w.client.TestVariables(ctx)
}

func (w *wireAgentInstr) MakeAgentReadyForDockerCompose(ctx context.Context) error {
	return w.client.MakeAgentReadyForDockerCompose(ctx)
}

func (w *wireAgentInstr) GetMockStats(ctx context.Context) (models.MockStats, error) {
	return w.client.GetMockStats(ctx)
}

func (w *wireAgentInstr) GetConsumedMocks(ctx context.Context) ([]models.MockState, error) {
	return w.client.GetConsumedMocks(ctx)
}

func (w *wireAgentInstr) GetMockErrors(ctx context.Context) ([]models.UnmatchedCall, error) {
	return w.client.GetMockErrors(ctx)
}

func (w *wireAgentInstr) SupportsExactServing(ctx context.Context) (bool, error) {
	return w.client.SupportsExactServing(ctx)
}

func (w *wireAgentInstr) TakeStartupHealth() http.Header {
	return w.client.TakeStartupHealth()
}

func (w *wireAgentInstr) AgentStoreMocksExactAck() bool {
	return w.client.AgentStoreMocksExactAck()
}

func (w *wireAgentInstr) AgentVersion() string {
	return w.client.AgentVersion()
}

func (w *wireAgentInstr) WatchAgentStart(ctx context.Context) <-chan error {
	return w.client.WatchAgentStart(ctx)
}

type wireMockDB struct{ *prMockDB }

func (*wireMockDB) PersistLearned(context.Context, string, map[string]models.MockState) (map[string][]string, error) {
	return nil, nil
}

// TestMixedVersionLegacyAgent_ByteIdenticalToReleasedPath proves against a
// realistic the released version agent (which emits neither X-Keploy-Exact-Serving nor
// X-Keploy-Agent-Version on /agent/health) that the new strict replayer:
//  1. Makes ZERO extra /agent/health HTTP calls on DockerCompose Set 1
//     (exact healthCalls == 2: 1 AgentHealthTickerWithAnswer + 1 StoreMocks probe).
//  2. Sends the exact legacy mode HTTP call sequence and payloads:
//     Learn=false, Exact=nil, Variables=nil, TestRequest=nil, UseMappingBased=true,
//     MockMapping=["mock-1"] on test-1, and zero /variables calls.
//  3. Produces the exact legacy mode verdict (PASSED on an injected
//     MatchPhaseBody miss), whereas the control arm against a strict mode
//     agent sends Exact!=nil, Learn=true, and fails the test set (FAILED).
func TestMixedVersionLegacyAgent_ByteIdenticalToReleasedPath(t *testing.T) {
	unmatched := []models.UnmatchedCall{{
		Protocol:      "HTTP",
		ActualSummary: "POST /orders",
		ClosestMock:   "mock-1",
		MatchPhase:    models.MatchPhaseBody,
		Differs:       []string{"body.amount"},
		FieldDiffs:    []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged}},
		Kind:          models.MissInTest,
	}}

	type armSnapshot struct {
		status          models.TestSetStatus
		healthCalls     int
		methodsPaths    []string
		outgoing        []models.OutgoingOptions
		filters         []models.MockFilterParams
		results         []models.TestResult
		captureWarnings []string
	}

	runArm := func(t *testing.T, advertise bool, ver string) armSnapshot {
		t.Helper()
		cap := &wireCapture{
			advertise: advertise,
			// Strict agent emits X-Keploy-Exact-Concurrent: serves on
			// /storemocks when KEPLOY_PROVEN=1 while omitting
			// X-Keploy-Exact-Serving on /health; that must NEVER trigger
			// ErrExactServingAgentMismatch.
			storeMocksConcurrent: !advertise,
			version:              ver,
			mockErrors:           unmatched,
		}
		srv := httptest.NewServer(cap.handler())
		defer srv.Close()

		h := newPartialRunHarness(t, 2, 0)
		h.replayer.config.CommandType = string(utils.DockerCompose)
		h.replayer.config.Agent.AgentURI = srv.URL + "/agent"
		h.replayer.config.Test.Learn = true
		h.replayer.config.DisableMapping = false
		t0 := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
		for i, tc := range h.cases {
			tc.HTTPReq.Timestamp = t0.Add(time.Duration(i*10) * time.Second)
			tc.HTTPResp.Timestamp = tc.HTTPReq.Timestamp.Add(time.Second)
		}
		h.mocks.filtered = []*models.Mock{{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    "mock-1",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "http://orders.internal/orders", Body: `{"amount":10}`},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
				ReqTimestampMock: t0.Add(100 * time.Millisecond),
				ResTimestampMock: t0.Add(200 * time.Millisecond),
			},
		}}
		h.mappings.exists = true
		h.mappings.onDisk = map[string][]models.MockEntry{
			"test-1": {{Name: "mock-1", Kind: string(models.HTTP), Timestamp: t0.Add(100 * time.Millisecond).UnixNano()}},
		}

		client := httpclient.New(zap.NewNop(), nil, h.replayer.config)
		h.replayer.mockDB = &wireMockDB{prMockDB: h.mocks}
		h.replayer.instrumentation = &wireAgentInstr{prInstr: h.instr, client: client}

		ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
		defer cancel()
		status, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", false)
		if err != nil {
			t.Fatalf("RunTestSet err = %v (status=%s)", err, status)
		}

		var finalTests []models.TestResult
		var captureWarnings []string
		if h.report.report != nil {
			finalTests = append([]models.TestResult(nil), h.report.report.Tests...)
			captureWarnings = append([]string(nil), h.report.report.CaptureWarnings...)
		}
		cap.mu.Lock()
		snap := armSnapshot{
			status:          status,
			healthCalls:     cap.healthCalls,
			methodsPaths:    append([]string(nil), cap.methodsPaths...),
			outgoing:        append([]models.OutgoingOptions(nil), cap.outgoingReqs...),
			filters:         append([]models.MockFilterParams(nil), cap.filterParams...),
			results:         finalTests,
			captureWarnings: captureWarnings,
		}
		cap.mu.Unlock()
		return snap
	}

	// Legacy arm: the released version agent (no X-Keploy-Exact-Serving, no X-Keploy-Agent-Version on /health).
	armLegacy := runArm(t, false, "")
	// Control arm: strict mode agent advertising X-Keploy-Exact-Serving: exact.
	armStrict := runArm(t, true, "v3.13.24")

	// 1. Exact /agent/health call count on DockerCompose Set 1:
	//    1 (AgentHealthTickerWithAnswer) + 1 (StoreMocks.probeStoreMocksCaps) = 2.
	if armLegacy.healthCalls != 2 {
		t.Fatalf("legacy arm healthCalls = %d, want exactly 2 (no extra /agent/health call); calls=%v", armLegacy.healthCalls, armLegacy.methodsPaths)
	}
	if armStrict.healthCalls != 2 {
		t.Fatalf("strict arm healthCalls = %d, want exactly 2; calls=%v", armStrict.healthCalls, armStrict.methodsPaths)
	}

	// 2. Verdict parity with legacy mode vs strict mode on the injected MatchPhaseBody miss:
	// Legacy mode does NOT fail passed tests via failTestsWithMissesForPlanWith -> all PASSED.
	// Strict mode DOES fail tests via failTestsWithMissesForPlanWith -> FAILED in final TestReport.Tests.
	if armLegacy.status != models.TestSetStatusPassed {
		t.Fatalf("legacy arm TestSetStatus = %s, want PASSED (released the released version verdict)", armLegacy.status)
	}
	if len(armLegacy.results) != 2 {
		t.Fatalf("legacy arm final report test count = %d, want 2", len(armLegacy.results))
	}
	for _, tr := range armLegacy.results {
		if tr.Status != models.TestStatusPassed {
			t.Fatalf("legacy arm test %s status = %s, want PASSED", tr.TestCaseID, tr.Status)
		}
	}
	if len(armStrict.results) != 2 {
		t.Fatalf("strict control arm final report test count = %d, want 2", len(armStrict.results))
	}
	if armStrict.status != models.TestSetStatusFailed {
		t.Fatalf("strict control arm TestSetStatus = %s, want FAILED", armStrict.status)
	}
	if armStrict.results[0].Status != models.TestStatusFailed {
		t.Fatalf("strict control arm test %s status = %s, want FAILED (owned MatchPhaseBody miss must fail under strict)", armStrict.results[0].TestCaseID, armStrict.results[0].Status)
	}

	// 3. OutgoingOptions.Learn requires provenswitch.On() && exactMatchingForSet()
	//    && config.Test.Learn (legacy arm always false; strict arm tracks provenswitch.On()).
	if len(armLegacy.outgoing) != 1 || armLegacy.outgoing[0].Learn {
		t.Fatalf("legacy arm OutgoingOptions = %+v, want 1 call with Learn=false", armLegacy.outgoing)
	}
	wantStrictLearn := provenswitch.On()
	if len(armStrict.outgoing) != 1 || armStrict.outgoing[0].Learn != wantStrictLearn {
		t.Fatalf("strict control arm OutgoingOptions = %+v, want 1 call with Learn=%v", armStrict.outgoing, wantStrictLearn)
	}
	// Legacy arm must record a plain CaptureWarnings entry in TestReport; strict arm must not.
	foundLegacyWarn := false
	for _, w := range armLegacy.captureWarnings {
		if w == exactLegacyNotice {
			foundLegacyWarn = true
			break
		}
	}
	if !foundLegacyWarn {
		t.Fatalf("legacy arm CaptureWarnings = %v, want warning %q", armLegacy.captureWarnings, exactLegacyNotice)
	}
	for _, w := range armStrict.captureWarnings {
		if w == exactLegacyNotice {
			t.Fatalf("strict control arm unexpectedly recorded legacy CaptureWarning: %q", w)
		}
	}

	// 4. Exact legacy mode MockFilterParams: zero Exact/Variables/TestRequest,
	//    UseMappingBased=true, and test-1 carries MockMapping=["mock-1"].
	if len(armLegacy.filters) != 3 {
		t.Fatalf("legacy arm filter count = %d, want 3 (initial + 2 tests)", len(armLegacy.filters))
	}
	for i, fp := range armLegacy.filters {
		if fp.Exact != nil {
			t.Fatalf("legacy filter[%d] sent non-nil Exact: %+v", i, fp.Exact)
		}
		if len(fp.Variables) != 0 {
			t.Fatalf("legacy filter[%d] sent Variables: %+v", i, fp.Variables)
		}
		if fp.TestRequest != nil {
			t.Fatalf("legacy filter[%d] sent TestRequest: %+v", i, fp.TestRequest)
		}
		if !fp.UseMappingBased {
			t.Fatalf("legacy filter[%d] UseMappingBased = false, want true", i)
		}
	}
	if !reflect.DeepEqual(armLegacy.filters[1].MockMapping, []string{"mock-1"}) {
		t.Fatalf("legacy test-1 MockMapping = %v, want [mock-1]", armLegacy.filters[1].MockMapping)
	}

	// Strict control arm MUST send non-nil Exact payloads.
	sawStrictExact := false
	for _, fp := range armStrict.filters {
		if fp.Exact != nil {
			sawStrictExact = true
			break
		}
	}
	if !sawStrictExact {
		t.Fatalf("strict control arm sent no Exact payload: %+v", armStrict.filters)
	}

	// 5. Zero /variables endpoint calls on legacy arm.
	for _, mp := range armLegacy.methodsPaths {
		if strings.Contains(mp, "/variables") {
			t.Fatalf("legacy arm called /variables endpoint: %v", armLegacy.methodsPaths)
		}
	}
}

// TestEnsureAgentHoldsStoredMocks_RefusesDowngradedReplacement verifies that if
// an agent running exact serving is replaced mid-set by an older legacy agent
// (no X-Keploy-Exact-Serving), ensureAgentHoldsStoredMocks refuses to send
// exact-serving filters to the older replacement rather than silently breaking
// every test case.
func TestEnsureAgentHoldsStoredMocks_RefusesDowngradedReplacement(t *testing.T) {
	cap := &wireCapture{
		advertise:   false, // replacement agent is the released version
		loadedMocks: 0,     // reports 0 mocks -> triggers replacement path
	}
	srv := httptest.NewServer(cap.handler())
	defer srv.Close()

	h := newPartialRunHarness(t, 1, 0)
	h.replayer.config.CommandType = string(utils.DockerCompose)
	h.replayer.config.Agent.AgentURI = srv.URL + "/agent"
	h.replayer.exactForSetState = 1 // set was staged for exact serving
	client := httpclient.New(zap.NewNop(), nil, h.replayer.config)
	h.replayer.instrumentation = &wireAgentInstr{prInstr: h.instr, client: client}

	mocks := []*models.Mock{{Version: models.GetVersion(), Kind: models.HTTP, Name: "mock-1"}}
	err := h.replayer.ensureAgentHoldsStoredMocks(
		context.Background(), "run-1", "test-set-0",
		models.OutgoingOptions{Learn: true},
		mocks, nil, nil, true, h.cases,
	)
	if err == nil || !strings.Contains(err.Error(), "does not advertise exact serving") {
		t.Fatalf("ensureAgentHoldsStoredMocks err = %v, want exact-serving refusal error", err)
	}
	// Must NOT have sent /agent/updatemockparams or /agent/storemocks to the older replacement.
	cap.mu.Lock()
	calls := append([]string(nil), cap.methodsPaths...)
	cap.mu.Unlock()
	for _, mp := range calls {
		if strings.Contains(mp, "/updatemockparams") || strings.Contains(mp, "/storemocks") {
			t.Fatalf("sent %s to downgraded replacement agent: calls=%v", mp, calls)
		}
	}
}

// appExitExactProberInstr embeds appExitInstr and implements pkg.ExactServingProber
// (matching real httpclient.AgentClient) so TestEnsureAgentHoldsStoredMocks_ReportsAppExitWhenExactProbeFails
// proves a crashed compose app still surfaces appExitFailure and app logs when
// SupportsExactServing fails first.
type appExitExactProberInstr struct {
	*appExitInstr
	probeErr   error
	failFirstN int
	probes     int
}

func (a *appExitExactProberInstr) SupportsExactServing(_ context.Context) (bool, error) {
	a.probes++
	if a.probeErr != nil && (a.failFirstN == 0 || a.probes <= a.failFirstN) {
		return false, a.probeErr
	}
	return true, nil
}

// TestEnsureAgentHoldsStoredMocks_RetriesExactProbeThreeTimes verifies that
// ensureAgentHoldsStoredMocks uses the same 3-try probe retry policy as
// resolveExactServingForSet: a transient probe error recovers on retry, and a
// persistent error tries 3 times and logs/returns that the run stops.
func TestEnsureAgentHoldsStoredMocks_RetriesExactProbeThreeTimes(t *testing.T) {
	origDelay := exactProbeRetryDelay
	exactProbeRetryDelay = time.Millisecond
	t.Cleanup(func() { exactProbeRetryDelay = origDelay })

	t.Run("persistent probe failure retries 3 times and reports stopping the run", func(t *testing.T) {
		f := &appExitExactProberInstr{
			appExitInstr: &appExitInstr{
				rearmInstr: &rearmInstr{statsErrCalls: 2},
			},
			probeErr: errors.New("temporary 503"),
		}
		core, logs := observer.New(zap.ErrorLevel)
		r := &Replayer{
			logger:           zap.New(core),
			config:           &config.Config{},
			instrument:       true,
			instrumentation:  f,
			hookImpl:         &rearmHooks{},
			exactForSetState: 1,
		}
		mocks := []*models.Mock{{Version: models.GetVersion(), Kind: models.HTTP, Name: "mock-1"}}
		err := r.ensureAgentHoldsStoredMocks(
			context.Background(), "run-1", "test-set-retry",
			models.OutgoingOptions{}, mocks, nil, nil, true, nil,
		)
		if !errors.Is(err, models.ErrExactServingAgentReplaced) || !strings.Contains(err.Error(), "stopping the run") {
			t.Fatalf("ensureAgentHoldsStoredMocks err = %v, want ErrExactServingAgentReplaced mentioning stopping the run", err)
		}
		if f.probes != exactProbeMaxAttempts {
			t.Fatalf("ensureAgentHoldsStoredMocks probes = %d, want %d", f.probes, exactProbeMaxAttempts)
		}
		entries := logs.FilterMessage("replacement agent exact-serving health probe failed; stopping the run instead of falling back to legacy matching").All()
		if len(entries) != 1 {
			t.Fatalf("got %d ERROR log entries, want 1: %+v", len(entries), logs.All())
		}
	})

	t.Run("transient probe failure recovers on attempt 3 and completes re-registration", func(t *testing.T) {
		f := &appExitExactProberInstr{
			appExitInstr: &appExitInstr{
				rearmInstr: &rearmInstr{statsErrCalls: 2, storeTakesEffect: true},
			},
			probeErr:   errors.New("temporary 503"),
			failFirstN: 2,
		}
		r := &Replayer{
			logger:           zap.NewNop(),
			config:           &config.Config{},
			instrument:       true,
			instrumentation:  f,
			hookImpl:         &rearmHooks{},
			exactForSetState: 1,
		}
		mocks := []*models.Mock{{Version: models.GetVersion(), Kind: models.HTTP, Name: "mock-1"}}
		if err := r.ensureAgentHoldsStoredMocks(
			context.Background(), "run-1", "test-set-retry-ok",
			models.OutgoingOptions{}, mocks, nil, nil, true, nil,
		); err != nil {
			t.Fatalf("ensureAgentHoldsStoredMocks err = %v, want nil after transient recovery", err)
		}
		if f.probes != 3 {
			t.Fatalf("ensureAgentHoldsStoredMocks probes = %d, want 3", f.probes)
		}
	})
}

// TestEnsureAgentHoldsStoredMocks_ReportsAppExitWhenExactProbeFails verifies
// that when the compose app container exits and takes keploy-agent down with
// it, a failing SupportsExactServing probe in ensureAgentHoldsStoredMocks still
// delegates to appExitFailure and prints the app's crash logs rather than
// blaming a replaced agent.
func TestEnsureAgentHoldsStoredMocks_ReportsAppExitWhenExactProbeFails(t *testing.T) {
	exit := errors.New("the application container demo exited with code 1")
	f := &appExitExactProberInstr{
		appExitInstr: &appExitInstr{
			rearmInstr: &rearmInstr{statsErrCalls: 2},
			exit:       exit,
			logs:       "FATAL app boot crash: missing config",
		},
		probeErr: errors.New("dial tcp 127.0.0.1:36789: connect: connection refused"),
	}
	var consoleBuf strings.Builder
	r := &Replayer{
		logger:           zap.NewNop(),
		config:           &config.Config{},
		instrument:       true,
		instrumentation:  f,
		hookImpl:         &rearmHooks{},
		exactForSetState: 1,
		appConsole:       &consoleBuf,
	}

	mocks := []*models.Mock{{Version: models.GetVersion(), Kind: models.HTTP, Name: "mock-1"}}
	err := r.ensureAgentHoldsStoredMocks(
		context.Background(), "run-1", "test-set-0",
		models.OutgoingOptions{}, mocks, nil, nil, true, nil,
	)
	if !errors.Is(err, exit) {
		t.Fatalf("ensureAgentHoldsStoredMocks err = %v, want wrapped app exit %v", err, exit)
	}
	if !strings.Contains(consoleBuf.String(), "FATAL app boot crash: missing config") {
		t.Fatalf("expected app crash logs on console, got %q", consoleBuf.String())
	}
}

// TestRunTestSet_ServeTestReprobesAgentBetweenSets verifies that when serveTest
// reuses an agent across test sets (skipping AgentHealthTickerWithAnswer on set 2),
// RunTestSet re-probes /agent/health for set 2 so an agent upgraded or replaced
// between sets gets its own exact-serving decision.
func TestRunTestSet_ServeTestReprobesAgentBetweenSets(t *testing.T) {
	var upgraded atomic.Bool
	cap := &wireCapture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cap.mu.Lock()
		cap.advertise = upgraded.Load()
		if cap.advertise {
			cap.version = "v3.13.24"
		} else {
			cap.version = ""
		}
		cap.mu.Unlock()
		cap.handler().ServeHTTP(w, r)
	}))
	defer srv.Close()

	h := newPartialRunHarness(t, 1, 0)
	h.replayer.config.CommandType = string(utils.DockerCompose)
	h.replayer.config.Agent.AgentURI = srv.URL + "/agent"
	h.replayer.isFirstTestSet = true
	client := httpclient.New(zap.NewNop(), nil, h.replayer.config)
	h.replayer.instrumentation = &wireAgentInstr{prInstr: h.instr, client: client}

	ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
	defer cancel()

	// Set 1: the released version agent -> legacy path.
	if status, err := h.replayer.RunTestSet(ctx, "test-set-0", "run-1", true); err != nil || status != models.TestSetStatusPassed {
		t.Fatalf("set 1 = (%s, %v), want PASSED", status, err)
	}
	if h.replayer.exactMatchingForSet() {
		t.Fatal("after set 1 against the released version: exactMatchingForSet = true, want false")
	}

	// Simulate pod/agent replacement to the released version between sets on serveTest=true.
	upgraded.Store(true)
	h.replayer.isFirstTestSet = false
	if status, err := h.replayer.RunTestSet(ctx, "test-set-0", "run-1", true); err != nil || status != models.TestSetStatusPassed {
		t.Fatalf("set 2 = (%s, %v), want PASSED", status, err)
	}
	if !h.replayer.exactMatchingForSet() {
		t.Fatal("after set 2 against upgraded the released version: exactMatchingForSet = false, want true")
	}

	// Simulate rollback back to the released version on set 3.
	upgraded.Store(false)
	if status, err := h.replayer.RunTestSet(ctx, "test-set-0", "run-1", true); err != nil || status != models.TestSetStatusPassed {
		t.Fatalf("set 3 = (%s, %v), want PASSED", status, err)
	}
	if h.replayer.exactMatchingForSet() {
		t.Fatal("after set 3 rollback to the released version: exactMatchingForSet = true, want false")
	}
	if got := client.AgentVersion(); got != "" {
		t.Fatalf("after set 3 rollback: AgentVersion = %q, want empty", got)
	}
}

// TestRunTestSet_ProbeFailureStopsAsNotJudged proves that a failing /agent/health
// probe stops the set as not judged (INTERNAL_ERR) after retrying rather than
// silently running a new agent on the released legacy path.
func TestRunTestSet_ProbeFailureStopsAsNotJudged(t *testing.T) {
	origDelay := exactProbeRetryDelay
	exactProbeRetryDelay = time.Millisecond
	t.Cleanup(func() { exactProbeRetryDelay = origDelay })

	cap := &wireCapture{healthStatus: http.StatusServiceUnavailable}
	srv := httptest.NewServer(cap.handler())
	defer srv.Close()

	h := newPartialRunHarness(t, 1, 0)
	h.replayer.config.CommandType = string(utils.Native)
	h.replayer.config.Agent.AgentURI = srv.URL + "/agent"
	client := httpclient.New(zap.NewNop(), nil, h.replayer.config)
	h.replayer.instrumentation = &wireAgentInstr{prInstr: h.instr, client: client}

	ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
	defer cancel()
	status, err := h.replayer.RunTestSet(ctx, "test-set-probe-fail", "run-1", false)
	if err == nil || status != models.TestSetStatusInternalErr {
		t.Fatalf("RunTestSet = (%s, %v), want (INTERNAL_ERR, non-nil err)", status, err)
	}
	if !h.replayer.notJudgedSets["test-set-probe-fail"] {
		t.Fatal("test-set-probe-fail was not marked notJudged on probe failure")
	}
	cap.mu.Lock()
	calls := cap.healthCalls
	cap.mu.Unlock()
	if calls != exactProbeMaxAttempts {
		t.Fatalf("healthCalls = %d, want %d retries", calls, exactProbeMaxAttempts)
	}
}

// TestRunTestSet_StoreMocksExactAckAfterLegacyHealthStopsNotJudged proves that
// if /agent/health omitted X-Keploy-Exact-Serving (e.g. proxy stripped it),
// and the later StoreMocks answer advertises exact serving, RunTestSet stops
// the set as not judged instead of continuing leniently.
func TestRunTestSet_StoreMocksExactAckAfterLegacyHealthStopsNotJudged(t *testing.T) {
	cap := &wireCapture{
		advertise:     false, // health omits header
		storeMocksAck: true,  // StoreMocks reveals agent IS new
	}
	srv := httptest.NewServer(cap.handler())
	defer srv.Close()

	h := newPartialRunHarness(t, 1, 0)
	h.replayer.config.CommandType = string(utils.Native)
	h.replayer.config.Agent.AgentURI = srv.URL + "/agent"
	client := httpclient.New(zap.NewNop(), nil, h.replayer.config)
	h.replayer.instrumentation = &wireAgentInstr{prInstr: h.instr, client: client}

	ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
	defer cancel()
	status, err := h.replayer.RunTestSet(ctx, "test-set-store-mismatch", "run-1", false)
	if !errors.Is(err, models.ErrExactServingAgentMismatch) || status != models.TestSetStatusInternalErr {
		t.Fatalf("RunTestSet = (%s, %v), want (INTERNAL_ERR, ErrExactServingAgentMismatch)", status, err)
	}
	if !h.replayer.notJudgedSets["test-set-store-mismatch"] {
		t.Fatal("test-set-store-mismatch was not marked notJudged on StoreMocks mismatch")
	}
}

// TestRunTestSet_MidSetReplacedByOlderAgentStopsNotJudged proves that if a
// strict agent is replaced mid-set by an older agent that omits
// X-Keploy-Exact-Serving on /updatemockparams, RunTestSet stops immediately as
// not judged (INTERNAL_ERR) instead of failing tests with a misleading diff.
func TestRunTestSet_MidSetReplacedByOlderAgentStopsNotJudged(t *testing.T) {
	cap := &wireCapture{
		advertise:          true,
		version:            "v3.13.24",
		dropMidSetAckAfter: 1, // initial stage acks, test-1 open omits header
	}
	srv := httptest.NewServer(cap.handler())
	defer srv.Close()

	h := newPartialRunHarness(t, 2, 0)
	h.replayer.config.CommandType = string(utils.Native)
	h.replayer.config.Agent.AgentURI = srv.URL + "/agent"
	client := httpclient.New(zap.NewNop(), nil, h.replayer.config)
	h.replayer.instrumentation = &wireAgentInstr{prInstr: h.instr, client: client}

	ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
	defer cancel()
	status, err := h.replayer.RunTestSet(ctx, "test-set-midset-replaced", "run-1", false)
	if err != nil {
		t.Fatalf("unexpected RunTestSet return err = %v", err)
	}
	if status != models.TestSetStatusInternalErr {
		t.Fatalf("RunTestSet status = %s, want INTERNAL_ERR", status)
	}
	if !h.replayer.notJudgedSets["test-set-midset-replaced"] {
		t.Fatal("test-set-midset-replaced was not marked notJudged on mid-set agent replacement")
	}
	if h.report.report == nil || !strings.Contains(h.report.report.FailureReason, "older agent") {
		var reason string
		if h.report.report != nil {
			reason = h.report.report.FailureReason
		}
		t.Fatalf("TestReport.FailureReason = %q, want explicit older-agent replacement reason", reason)
	}
}

// TestRunTestSet_DisableMappingHonoredOnLegacyIgnoredOnStrict verifies that
// --disable-mapping stays coherent with the per-set exact decision: honored on
// an older agent (legacy path sends UseMappingBased=false) and ignored on a
// strict agent (exact serving always uses mappings).
func TestRunTestSet_DisableMappingHonoredOnLegacyIgnoredOnStrict(t *testing.T) {
	for _, tc := range []struct {
		name           string
		advertise      bool
		wantMappingUse bool
	}{
		{name: "older legacy agent honors disableMapping", advertise: false, wantMappingUse: false},
		{name: "strict agent keeps mapping enabled", advertise: true, wantMappingUse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cap := &wireCapture{advertise: tc.advertise}
			srv := httptest.NewServer(cap.handler())
			defer srv.Close()

			h := newPartialRunHarness(t, 1, 0)
			h.replayer.config.CommandType = string(utils.Native)
			h.replayer.config.Agent.AgentURI = srv.URL + "/agent"
			h.replayer.config.DisableMapping = true
			h.mappings.exists = true
			h.mappings.onDisk = map[string][]models.MockEntry{
				"test-1": {{Name: "mock-1", Kind: string(models.HTTP)}},
			}
			client := httpclient.New(zap.NewNop(), nil, h.replayer.config)
			h.replayer.instrumentation = &wireAgentInstr{prInstr: h.instr, client: client}

			ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
			defer cancel()
			status, err := h.replayer.RunTestSet(ctx, "test-set-disable-map", "run-1", false)
			if err != nil || status != models.TestSetStatusPassed {
				t.Fatalf("RunTestSet = (%s, %v), want (PASSED, nil)", status, err)
			}
			cap.mu.Lock()
			filters := append([]models.MockFilterParams(nil), cap.filterParams...)
			cap.mu.Unlock()
			if len(filters) == 0 {
				t.Fatal("expected at least one /updatemockparams call")
			}
			if tc.advertise {
				if filters[0].Exact == nil {
					t.Fatalf("strict arm expected Exact filter, got %+v", filters[0])
				}
			} else {
				for _, f := range filters {
					if f.UseMappingBased {
						t.Fatalf("legacy arm with DisableMapping=true sent UseMappingBased=true: %+v", f)
					}
				}
			}
		})
	}
}

// TestRunTestSet_ComposeReplacementByOlderAgentReturnsInternalErrNotJudged proves
// that if docker-compose bring-up replaces the agent with an older one after
// staging exact mocks, ensureAgentHoldsStoredMocks wraps ErrExactServingAgentReplaced
// and RunTestSet returns INTERNAL_ERR + marks the set notJudged.
func TestRunTestSet_ComposeReplacementByOlderAgentReturnsInternalErrNotJudged(t *testing.T) {
	var replaced atomic.Bool
	cap := &wireCapture{advertise: true, version: "v3.13.24"}
	baseHandler := cap.handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if replaced.Load() {
			cap.mu.Lock()
			cap.advertise = false
			cap.version = ""
			cap.loadedMocks = 0
			cap.mu.Unlock()
		}
		baseHandler.ServeHTTP(w, r)
	}))
	defer srv.Close()

	h := newPartialRunHarness(t, 1, 0)
	h.replayer.config.CommandType = string(utils.DockerCompose)
	h.replayer.config.Agent.AgentURI = srv.URL + "/agent"
	t0 := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	h.mocks.filtered = []*models.Mock{{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "mock-1",
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: t0,
			ResTimestampMock: t0.Add(time.Second),
		},
	}}
	client := httpclient.New(zap.NewNop(), nil, h.replayer.config)
	h.replayer.instrumentation = &wireAgentInstr{prInstr: h.instr, client: client}

	// Simulate compose bring-up replacing the agent right before MakeAgentReadyForDockerCompose.
	origReady := h.replayer.instrumentation
	h.replayer.instrumentation = &composeReplaceTriggerInstr{
		wireAgentInstr: origReady.(*wireAgentInstr),
		onReady:        func() { replaced.Store(true) },
	}

	ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
	defer cancel()
	status, err := h.replayer.RunTestSet(ctx, "test-set-compose-replaced", "run-1", false)
	if !errors.Is(err, models.ErrExactServingAgentReplaced) || status != models.TestSetStatusInternalErr {
		t.Fatalf("RunTestSet = (%s, %v), want (INTERNAL_ERR, ErrExactServingAgentReplaced)", status, err)
	}
	if !h.replayer.notJudgedSets["test-set-compose-replaced"] {
		t.Fatal("test-set-compose-replaced was not marked notJudged on compose agent replacement")
	}
}

// TestRunTestSet_K8sProxyWrapperShapeBetweenTestsMissStaysPassed verifies
// that through the k8s-proxy Instrumentation wrapper shape (which does NOT
// forward BeginTestErrorCapture or ContinueTestErrorCapture), a refused
// background call landing between test-1 and test-2 (arriving unmarked with
// Kind == models.MissOutsideTest and a closest recording) is classified as
// the set's outside-test call and NEVER fails test-2 or the set.
// Exercises two distinct hosts/recordings on both strict and
// released legacy arms.
func TestRunTestSet_K8sProxyWrapperShapeBetweenTestsMissStaysPassed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		advertise bool
		version   string
	}{
		{name: "strict_agent_through_k8s_proxy_wrapper", advertise: true, version: "v3.13.24"},
		{name: "legacy_agent_through_k8s_proxy_wrapper", advertise: false, version: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cap := &wireCapture{
				advertise:   tc.advertise,
				version:     tc.version,
				loadedMocks: 2,
				mockErrorsOnCall: func(callNum int) []models.UnmatchedCall {
					// test-2's GetMockErrors read receives two unmarked
					// between-tests refused polls from two hosts (no Between
					// flag because k8s-proxy does not forward Begin/Continue).
					if callNum != 2 {
						return nil
					}
					return []models.UnmatchedCall{
						{
							Protocol:      "HTTP",
							Destination:   "poller-a.internal:443",
							ActualSummary: "GET /poll/status?tenant=a",
							ClosestMock:   "mock-poll-a",
							MatchPhase:    models.MatchPhaseBody,
							FieldDiffs:    []models.MockFieldDiff{{Path: "body.cursor", Kind: models.DiffKindValueChanged}},
							Kind:          models.MissOutsideTest,
						},
						{
							Protocol:      "HTTP",
							Destination:   "poller-b.internal:443",
							ActualSummary: "GET /poll/status?tenant=b",
							ClosestMock:   "mock-poll-b",
							MatchPhase:    models.MatchPhaseBody,
							FieldDiffs:    []models.MockFieldDiff{{Path: "body.cursor", Kind: models.DiffKindValueChanged}},
							Kind:          models.MissOutsideTest,
						},
					}
				},
			}
			srv := httptest.NewServer(cap.handler())
			defer srv.Close()

			h := newPartialRunHarness(t, 2, 0)
			h.replayer.config.CommandType = string(utils.DockerCompose)
			h.replayer.config.Agent.AgentURI = srv.URL + "/agent"
			client := httpclient.New(zap.NewNop(), nil, h.replayer.config)
			instr := &wireAgentInstr{prInstr: h.instr, client: client}

			// Confirm the wrapper shape matches k8s-proxy: no Begin/ContinueTestErrorCapture.
			if _, hasBegin := any(instr).(interface{ BeginTestErrorCapture(context.Context) error }); hasBegin {
				t.Fatal("test wrapper unexpectedly implements BeginTestErrorCapture")
			}
			if _, hasContinue := any(instr).(interface{ ContinueTestErrorCapture(context.Context) error }); hasContinue {
				t.Fatal("test wrapper unexpectedly implements ContinueTestErrorCapture")
			}
			h.mocks.filtered = []*models.Mock{{
				Version: models.GetVersion(),
				Kind:    models.HTTP,
				Name:    "mock-poll-a",
				Spec: models.MockSpec{
					HTTPReq:  &models.HTTPReq{Method: "POST", URL: "https://poller-a.internal:443/v1/poll"},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
				},
			}}
			h.mappings.exists = true
			h.mappings.onDisk = map[string][]models.MockEntry{
				"test-2": {{Name: "mock-poll-a", Kind: string(models.HTTP)}},
			}
			h.replayer.instrumentation = instr

			ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
			defer cancel()
			status, err := h.replayer.RunTestSet(ctx, "test-set-k8sp-gap", "run-k8sp-gap", false)
			if err != nil {
				t.Fatalf("RunTestSet err = %v (status=%s)", err, status)
			}
			if provenswitch.On() {
				if status != models.TestSetStatusFailed {
					t.Fatalf("RunTestSet status = %s, want FAILED under KEPLOY_PROVEN=1 for between-tests miss", status)
				}
			} else if status != models.TestSetStatusPassed {
				t.Fatalf("RunTestSet status = %s, want PASSED", status)
			}

			results, err := h.report.GetTestCaseResults(ctx, "run-k8sp-gap", "test-set-k8sp-gap")
			if err != nil {
				t.Fatalf("GetTestCaseResults err = %v", err)
			}
			byID := make(map[string]models.TestResult, len(results))
			for _, res := range results {
				byID[res.TestCaseID] = res
			}
			if byID["test-1"].Status != models.TestStatusPassed {
				t.Fatalf("test-1 status = %s, want PASSED (result=%+v)", byID["test-1"].Status, byID["test-1"])
			}
			if byID["test-2"].Status != models.TestStatusPassed {
				t.Fatalf("test-2 status = %s, want PASSED (unmatched=%+v)", byID["test-2"].Status, byID["test-2"].FailureInfo.UnmatchedCalls)
			}
			if len(byID["test-2"].FailureInfo.UnmatchedCalls) != 0 {
				t.Fatalf("test-2 own UnmatchedCalls = %+v, want 0 (between-tests MissOutsideTest must belong to the set)", byID["test-2"].FailureInfo.UnmatchedCalls)
			}
			if provenswitch.On() {
				failing := h.replayer.setCalls.failing()
				if len(failing) != 2 {
					t.Fatalf("setCalls.failing() = %d (%+v), want 2 under KEPLOY_PROVEN=1", len(failing), failing)
				}
			} else {
				outside := h.replayer.setCalls.outside(false)
				if len(outside) != 2 {
					t.Fatalf("outside-test calls = %d (%+v), want 2 listed for the set", len(outside), outside)
				}
			}
		})
	}
}

type composeReplaceTriggerInstr struct {
	*wireAgentInstr
	onReady func()
}

func (c *composeReplaceTriggerInstr) MakeAgentReadyForDockerCompose(ctx context.Context) error {
	if c.onReady != nil {
		c.onReady()
	}
	return c.wireAgentInstr.MakeAgentReadyForDockerCompose(ctx)
}

// TestAllReplayExactMatchingSitesReadPerSetDecision parses every non-test .go
// file in pkg/service/replay, pkg/models, and pkg/platform/http (whole file,
// including package-level var initializers and aliased imports) and asserts:
//  1. provenswitch.ExactMatching is NEVER called outside the audited per-set
//     resolver and standalone backward-compatibility wrappers.
//  2. Neither standalone backward-compatibility wrapper (failTestsWithMisses,
//     requestVariables) is called or referenced by ANY non-test code in
//     pkg/service/replay.
func TestAllReplayExactMatchingSitesReadPerSetDecision(t *testing.T) {
	allowed := map[string]map[string]bool{
		"pkg/service/replay/test_request_read.go": {
			"exactMatchingForSet":       true,
			"resolveExactServingForSet": true,
		},
		"pkg/service/replay/proven_verdicts.go": {
			"failTestsWithMisses":        true,
			"failTestsWithMissesForPlan": true,
		},
		"pkg/service/replay/templates.go": {
			"requestVariables": true,
		},
		"pkg/service/replay/concurrent_shares.go": {
			"settleShares":       true,
			"annotateConcurrent": true,
		},
		// PushScopeTableWithBackground is called only on mock-replay / standalone
		// scope push (guarded in pkg/provenswitch/exact_matching_guard_test.go).
		"pkg/platform/http/agent.go": {
			"PushScopeTableWithBackground": true,
		},
	}
	forbiddenWrappers := map[string]string{
		"failTestsWithMisses":        "pkg/service/replay/proven_verdicts.go",
		"failTestsWithMissesForPlan": "pkg/service/replay/proven_verdicts.go",
		"requestVariables":           "pkg/service/replay/templates.go",
	}

	dirs := []struct {
		rel    string
		prefix string
	}{
		{rel: ".", prefix: "pkg/service/replay"},
		{rel: filepath.Join("..", "..", "models"), prefix: "pkg/models"},
		{rel: filepath.Join("..", "..", "platform", "http"), prefix: "pkg/platform/http"},
	}

	fset := token.NewFileSet()
	var violations []string
	for _, d := range dirs {
		entries, err := os.ReadDir(d.rel)
		if err != nil {
			t.Fatalf("read %s dir: %v", d.prefix, err)
		}
		for _, ent := range entries {
			name := ent.Name()
			if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			key := d.prefix + "/" + name
			f, err := parser.ParseFile(fset, filepath.Join(d.rel, name), nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", key, err)
			}

			// Resolve actual import identifier for pkg/provenswitch (handles aliases).
			provenAlias := ""
			for _, imp := range f.Imports {
				path, err := strconv.Unquote(imp.Path.Value)
				if err != nil || path != "go.keploy.io/server/v3/pkg/provenswitch" {
					continue
				}
				if imp.Name != nil {
					provenAlias = imp.Name.Name
				} else {
					provenAlias = "provenswitch"
				}
			}

			// Walk every top-level declaration (FuncDecl AND GenDecl/var initializers).
			for _, decl := range f.Decls {
				enclosingFn := "<package-level>"
				var defIdent *ast.Ident
				if fn, ok := decl.(*ast.FuncDecl); ok {
					enclosingFn = fn.Name.Name
					defIdent = fn.Name
				}
				ast.Inspect(decl, func(n ast.Node) bool {
					switch node := n.(type) {
					case *ast.SelectorExpr:
						if provenAlias != "" {
							if id, ok := node.X.(*ast.Ident); ok && id.Name == provenAlias && node.Sel.Name == "ExactMatching" {
								if !allowed[key][enclosingFn] {
									pos := fset.Position(node.Pos())
									violations = append(violations, pos.String()+" in "+enclosingFn+" calls "+provenAlias+".ExactMatching directly")
								}
							}
						}
					case *ast.Ident:
						if node == defIdent {
							return true
						}
						if provenAlias == "." && node.Name == "ExactMatching" {
							if !allowed[key][enclosingFn] {
								pos := fset.Position(node.Pos())
								violations = append(violations, pos.String()+" in "+enclosingFn+" calls dot-imported ExactMatching directly")
							}
						}
						if d.prefix == "pkg/service/replay" {
							if defFile, forbidden := forbiddenWrappers[node.Name]; forbidden {
								if !(key == defFile && enclosingFn == node.Name) {
									pos := fset.Position(node.Pos())
									violations = append(violations, pos.String()+" in "+enclosingFn+" references standalone wrapper "+node.Name)
								}
							}
						}
					}
					return true
				})
			}
		}
	}
	if len(violations) > 0 {
		t.Fatalf("found sites bypassing per-set exact decision:\n%s", strings.Join(violations, "\n"))
	}
}
