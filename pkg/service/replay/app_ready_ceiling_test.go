package replay

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/internal/testnet"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type ceilingSpyHooks struct {
	prHooks
	beforeReplay atomic.Int32
	simulated    atomic.Int32
}

func (h *ceilingSpyHooks) BeforeTestSetReplay(ctx context.Context, testSetID string) error {
	h.beforeReplay.Add(1)
	return h.prHooks.BeforeTestSetReplay(ctx, testSetID)
}

func (h *ceilingSpyHooks) SimulateRequest(ctx context.Context, tc *models.TestCase, testSetID string) (interface{}, error) {
	h.simulated.Add(1)
	return h.prHooks.SimulateRequest(ctx, tc, testSetID)
}

// When the readiness ceiling expires while the app address is still not
// accepting TCP connections (e.g., an embedder-managed pod still booting),
// the gate must treat the app as not ready and never fire tests into a
// refusing port.
func TestGateOnAppAddress_RefusingPortAtCeilingTreatsAppAsNotReady(t *testing.T) {
	refusing := net.JoinHostPort("127.0.0.1", strconv.Itoa(testnet.SharedPort(t)))
	host, port, _ := net.SplitHostPort(refusing)

	core, logs := observer.New(zapcore.InfoLevel)
	cfg := &config.Config{}
	cfg.Test.AppReadyProbeAddr = refusing
	cfg.Test.HealthPollTimeout = 150 * time.Millisecond

	if gateOnAppAddress(context.Background(), zap.New(core), cfg, host, port, "app-ready-probe-addr", httpProbeTarget{}) {
		t.Fatal("gateOnAppAddress returned true on a refusing port after ceiling expired; must treat app as not ready")
	}
	if n := logs.FilterMessageSnippet("firing tests anyway").Len(); n != 0 {
		t.Errorf("logged 'firing tests anyway' %d times, want 0", n)
	}
	if n := logs.FilterMessageSnippet("did not accept a connection within the ceiling").Len(); n != 1 {
		t.Errorf("logged refusing ceiling message %d times, want 1", n)
	}
}

// End-to-end RunTestSet check in k8s-proxy's embedder shape: when the
// readiness ceiling expires while the app is not listening, zero tests are
// fired, BeforeTestSetReplay is not invoked, and the report records the
// honest not-ready reason.
func TestRunTestSet_AppNeverListeningAtCeilingFiresZeroTestsAndReportsReason(t *testing.T) {
	refusing := net.JoinHostPort("127.0.0.1", strconv.Itoa(testnet.SharedPort(t)))

	h := newPartialRunHarness(t, 2, 0)
	h.replayer.config.Command = "replay"
	h.replayer.config.Test.AppReadyProbeAddr = refusing
	h.replayer.config.Test.HealthPollTimeout = 150 * time.Millisecond
	h.replayer.instrumentation = embedderInstr{h.instr}
	spy := &ceilingSpyHooks{}
	h.replayer.hookImpl = spy

	ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
	defer cancel()
	status, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", false)
	if err != nil {
		t.Fatalf("RunTestSet returned unexpected error: %v", err)
	}
	if status != models.TestSetStatusInternalErr {
		t.Errorf("status = %q, want %q", status, models.TestSetStatusInternalErr)
	}
	if got := spy.simulated.Load(); got != 0 {
		t.Errorf("SimulateRequest called %d times on a refusing app, want 0", got)
	}
	if got := spy.beforeReplay.Load(); got != 0 {
		t.Errorf("BeforeTestSetReplay called %d times on a not-ready app, want 0", got)
	}
	if h.report.report == nil {
		t.Fatal("no TestReport written for the not-ready test set")
	}
	if !strings.Contains(h.report.report.FailureReason, refusing) || !strings.Contains(h.report.report.FailureReason, "did not accept a connection") {
		t.Errorf("FailureReason = %q, want honest reason naming %s and connection wait", h.report.report.FailureReason, refusing)
	}
}

// Positive control: an app that accepts TCP before the ceiling runs normally.
func TestRunTestSet_AppListeningBeforeCeilingRunsTests(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	h := newPartialRunHarness(t, 2, 0)
	h.replayer.config.Command = "replay"
	h.replayer.config.Test.AppReadyProbeAddr = addr
	h.replayer.config.Test.HealthPollTimeout = 2 * time.Second
	h.replayer.instrumentation = embedderInstr{h.instr}
	spy := &ceilingSpyHooks{}
	h.replayer.hookImpl = spy

	ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
	defer cancel()
	status, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", false)
	if err != nil {
		t.Fatalf("RunTestSet: %v", err)
	}
	if status != models.TestSetStatusPassed {
		t.Errorf("status = %q, want %q", status, models.TestSetStatusPassed)
	}
	if got := spy.simulated.Load(); got != 2 {
		t.Errorf("SimulateRequest called %d times, want 2", got)
	}
	if got := spy.beforeReplay.Load(); got != 1 {
		t.Errorf("BeforeTestSetReplay called %d times, want 1", got)
	}
}

// Context cancellation during the readiness wait returns (false, "") so the
// caller reports USER_ABORT / app-exit rather than a ceiling timeout.
func TestGateOnAppAddressStatus_ContextCancellationReturnsNoCeilingReason(t *testing.T) {
	refusing := net.JoinHostPort("127.0.0.1", strconv.Itoa(testnet.SharedPort(t)))
	host, port, _ := net.SplitHostPort(refusing)

	cfg := &config.Config{}
	cfg.Test.AppReadyProbeAddr = refusing
	cfg.Test.HealthPollTimeout = 5 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(40*time.Millisecond, cancel)

	ready, why := gateOnAppAddressStatus(ctx, zap.NewNop(), cfg, host, port, "app-ready-probe-addr", httpProbeTarget{})
	if ready {
		t.Fatal("gateOnAppAddressStatus returned ready=true after ctx cancellation")
	}
	if why != "" {
		t.Errorf("why = %q, want empty on context cancellation", why)
	}
}

// In a multi-test-set kept-alive run (k8s-proxy's DockerCompose shape), if the
// first test set hits the readiness ceiling because the app never listened, a
// subsequent test set must NOT treat the app as "already warm" and fire tests
// into the still-refusing port — and must not spend another full ceiling either.
func TestRunTestSet_KeptAliveSecondSetDoesNotFireIntoNeverReadyApp(t *testing.T) {
	refusing := net.JoinHostPort("127.0.0.1", strconv.Itoa(testnet.SharedPort(t)))

	h := newPartialRunHarness(t, 2, 0)
	h.replayer.config.Command = "replay"
	h.replayer.config.Test.AppReadyProbeAddr = refusing
	h.replayer.config.Test.HealthPollTimeout = 200 * time.Millisecond
	h.replayer.instrumentation = embedderInstr{h.instr}
	spy := &ceilingSpyHooks{}
	h.replayer.hookImpl = spy

	ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
	defer cancel()

	// Set 1: waits for the ceiling, fires 0 tests, marks kept app never ready.
	h.replayer.isFirstTestSet = true
	status1, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", true)
	if err != nil {
		t.Fatalf("set 1 RunTestSet: %v", err)
	}
	if status1 != models.TestSetStatusInternalErr {
		t.Fatalf("set 1 status = %q, want %q", status1, models.TestSetStatusInternalErr)
	}

	// Set 2: app is STILL refusing; must NOT fire tests and must fail fast
	// without spending another full ceiling.
	h.replayer.isFirstTestSet = false
	h.replayer.config.Test.HealthPollTimeout = 5 * time.Second
	start2 := time.Now()
	status2, err := h.replayer.RunTestSet(ctx, "test-set-1", "test-run-0", true)
	elapsed2 := time.Since(start2)
	if err != nil {
		t.Fatalf("set 2 RunTestSet: %v", err)
	}
	if status2 != models.TestSetStatusInternalErr {
		t.Errorf("set 2 status = %q, want %q", status2, models.TestSetStatusInternalErr)
	}
	if got := spy.simulated.Load(); got != 0 {
		t.Errorf("SimulateRequest called %d times across both sets, want 0", got)
	}
	if got := spy.beforeReplay.Load(); got != 0 {
		t.Errorf("BeforeTestSetReplay called %d times across both sets, want 0", got)
	}
	if elapsed2 >= 2*time.Second {
		t.Errorf("set 2 waited %v on an already-never-ready app, want fast fail without re-paying full ceiling", elapsed2)
	}
	if reason := h.replayer.neverReadyReason("test-set-1"); !strings.Contains(reason, refusing) {
		t.Errorf("set 2 neverReadyReason = %q, want reason naming %s", reason, refusing)
	}
}

// If the kept-alive app comes up between set 1 (which hit the ceiling) and
// set 2, set 2 detects that the port now accepts, clears the never-ready mark,
// and runs its tests normally.
func TestRunTestSet_KeptAliveSecondSetRecoversWhenAppStartsListening(t *testing.T) {
	// Hold the port for the test's life without listening so set 1 sees
	// ECONNREFUSED and no parallel test can steal it before ListenShared below.
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(testnet.SharedPort(t)))

	h := newPartialRunHarness(t, 2, 0)
	h.replayer.config.Command = "replay"
	h.replayer.config.Test.AppReadyProbeAddr = addr
	h.replayer.config.Test.HealthPollTimeout = 150 * time.Millisecond
	h.replayer.instrumentation = embedderInstr{h.instr}
	spy := &ceilingSpyHooks{}
	h.replayer.hookImpl = spy

	ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
	defer cancel()

	h.replayer.isFirstTestSet = true
	status1, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", true)
	if err != nil {
		t.Fatalf("set 1 RunTestSet: %v", err)
	}
	if status1 != models.TestSetStatusInternalErr {
		t.Fatalf("set 1 status = %q, want %q", status1, models.TestSetStatusInternalErr)
	}
	if spy.simulated.Load() != 0 {
		t.Fatalf("set 1 simulated %d requests, want 0", spy.simulated.Load())
	}

	// Start listening on addr beside the port hold before set 2.
	srvLn := testnet.ListenShared(t, "tcp", addr)
	srv := &httptest.Server{
		Listener: srvLn,
		Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})},
	}
	srv.Start()
	defer srv.Close()

	h.replayer.isFirstTestSet = false
	h.replayer.config.Test.HealthPollTimeout = 2 * time.Second
	status2, err := h.replayer.RunTestSet(ctx, "test-set-1", "test-run-0", true)
	if err != nil {
		t.Fatalf("set 2 RunTestSet: %v", err)
	}
	if status2 != models.TestSetStatusPassed {
		t.Errorf("set 2 status = %q, want %q", status2, models.TestSetStatusPassed)
	}
	if got := spy.simulated.Load(); got != 2 {
		t.Errorf("set 2 SimulateRequest calls = %d, want 2", got)
	}
	if why, keptAddr := h.replayer.keptAppNeverReady(); why != "" || keptAddr != "" {
		t.Errorf("keptAppNeverReady after set 2 recovery = (%q, %q), want (\"\", \"\")", why, keptAddr)
	}
}

// Not-ready ERROR logs must redact the target hostname on both the first test
// set and any subsequent kept-alive test sets (never leaking a raw hostname
// into the error log).
func TestRunTestSet_NotReadyRedactsTargetHostnameAcrossSets(t *testing.T) {
	target := net.JoinHostPort(canaryHost, "8080")
	core, logs := observer.New(zapcore.InfoLevel)

	h := newPartialRunHarness(t, 1, 0)
	h.replayer.logger = zap.New(core)
	h.replayer.config.Command = "replay"
	h.replayer.config.Test.AppReadyProbeAddr = target
	h.replayer.config.Test.HealthPollTimeout = 150 * time.Millisecond
	h.replayer.instrumentation = embedderInstr{h.instr}

	ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
	defer cancel()

	h.replayer.isFirstTestSet = true
	status1, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", true)
	if err != nil || status1 != models.TestSetStatusInternalErr {
		t.Fatalf("set 1 = (%q, %v), want (%q, nil)", status1, err, models.TestSetStatusInternalErr)
	}

	h.replayer.isFirstTestSet = false
	status2, err := h.replayer.RunTestSet(ctx, "test-set-1", "test-run-0", true)
	if err != nil || status2 != models.TestSetStatusInternalErr {
		t.Fatalf("set 2 = (%q, %v), want (%q, nil)", status2, err, models.TestSetStatusInternalErr)
	}

	notJudgedLogs := logs.FilterMessageSnippet("test-set is not judged: its application never got ready").All()
	if len(notJudgedLogs) != 2 {
		t.Fatalf("logged %d not-ready error lines, want 2", len(notJudgedLogs))
	}
	for i, entry := range notJudgedLogs {
		reason, _ := entry.ContextMap()["reason"].(string)
		if strings.Contains(reason, canaryHost) {
			t.Errorf("log %d leaked raw hostname %q in reason %q", i, canaryHost, reason)
		}
	}
}

// Start must pass the honest not-ready reason to AfterTestSetRun via SetHalt
// when a test set's application never listens by the ceiling.
func TestStart_NotReadySetPassesSetHaltReasonToAfterTestSetRun(t *testing.T) {
	refusing := net.JoinHostPort("127.0.0.1", strconv.Itoa(testnet.SharedPort(t)))
	h := newPartialRunHarness(t, 1, 0)
	h.replayer.config.Test.AppReadyProbeAddr = refusing
	h.replayer.config.Test.HealthPollTimeout = 150 * time.Millisecond
	h.replayer.instrumentation = embedderInstr{h.instr}
	ends := &setEndHooks{}
	h.replayer.hookImpl = ends

	startTwoSetsLogged(t, h)

	got := ends.got()
	if len(got) == 0 {
		t.Fatal("AfterTestSetRun was never called")
	}
	if !got[0].halted {
		t.Fatalf("AfterTestSetRun set %q: halted=false, want true", got[0].set)
	}
	if !strings.Contains(got[0].reason, refusing) || !strings.Contains(got[0].reason, "did not accept a connection") {
		t.Errorf("AfterTestSetRun SetHalt reason = %q, want reason naming %s", got[0].reason, refusing)
	}
}

// DockerCompose embedder path (k8s-proxy sets CommandType=docker-compose and
// serveTest=true): when set 1 hits the TCP readiness ceiling on a refusing
// port, neither set 1 nor set 2 fires tests or invokes BeforeTestSetReplay.
func TestRunTestSet_DockerComposeEmbedderNeverReadyFiresZeroTestsAcrossSets(t *testing.T) {
	refusing := net.JoinHostPort("127.0.0.1", strconv.Itoa(testnet.SharedPort(t)))
	agentSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer agentSrv.Close()

	h := newPartialRunHarness(t, 2, 0)
	h.replayer.config.Command = "replay"
	h.replayer.config.CommandType = string(utils.DockerCompose)
	h.replayer.config.Agent.AgentURI = agentSrv.URL + "/agent"
	h.replayer.config.Test.AppReadyProbeAddr = refusing
	h.replayer.config.Test.HealthPollTimeout = 150 * time.Millisecond
	h.replayer.instrumentation = embedderInstr{h.instr}
	spy := &ceilingSpyHooks{}
	h.replayer.hookImpl = spy

	ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
	defer cancel()

	h.replayer.isFirstTestSet = true
	status1, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", true)
	if err != nil {
		t.Fatalf("compose set 1 RunTestSet: %v", err)
	}
	if status1 != models.TestSetStatusInternalErr {
		t.Fatalf("compose set 1 status = %q, want %q", status1, models.TestSetStatusInternalErr)
	}

	h.replayer.isFirstTestSet = false
	h.replayer.config.Test.HealthPollTimeout = 5 * time.Second
	status2, err := h.replayer.RunTestSet(ctx, "test-set-1", "test-run-0", true)
	if err != nil {
		t.Fatalf("compose set 2 RunTestSet: %v", err)
	}
	if status2 != models.TestSetStatusInternalErr {
		t.Errorf("compose set 2 status = %q, want %q", status2, models.TestSetStatusInternalErr)
	}
	if got := spy.simulated.Load(); got != 0 {
		t.Errorf("compose SimulateRequest called %d times, want 0", got)
	}
	if got := spy.beforeReplay.Load(); got != 0 {
		t.Errorf("compose BeforeTestSetReplay called %d times, want 0", got)
	}
}

// When ctx is already cancelled on a post-first kept-alive test set whose app
// was previously never ready, waitForKeptOrFreshApp must return (false, "")
// so RunTestSet classifies the end as USER_ABORT rather than a ceiling timeout.
func TestWaitForKeptOrFreshApp_CancelledContextReturnsNoCeilingReason(t *testing.T) {
	refusing := net.JoinHostPort("127.0.0.1", strconv.Itoa(testnet.SharedPort(t)))
	h := newPartialRunHarness(t, 1, 0)
	h.replayer.isFirstTestSet = false
	h.replayer.setKeptAppNeverReady("app address "+refusing+" did not accept a connection within 150ms", refusing)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	ready, why := h.replayer.waitForKeptOrFreshApp(ctx, h.cases, "test-set-1", true, true)
	if ready {
		t.Fatal("waitForKeptOrFreshApp returned ready=true for cancelled context")
	}
	if why != "" {
		t.Errorf("why = %q, want empty on cancelled context", why)
	}
}

// Even when the port is already accepting TCP connections (so WaitForPort's
// upfront dial succeeds), a pre-cancelled context must still return (false, "")
// rather than reporting the app ready and firing tests into a cancelled run.
func TestGateOnAppAddressStatus_PreCancelledContextOnListeningPortReturnsFalse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	host, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))

	cfg := &config.Config{}
	cfg.Test.HealthPollTimeout = time.Second

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	ready, why := gateOnAppAddressStatus(ctx, zap.NewNop(), cfg, host, port, "app-ready-probe-addr", httpProbeTarget{})
	if ready {
		t.Fatal("gateOnAppAddressStatus returned ready=true on a pre-cancelled context")
	}
	if why != "" {
		t.Errorf("why = %q, want empty on pre-cancelled context", why)
	}
}

// When a kept-alive app recovers (starts accepting TCP) before test set 2,
// waitForKeptOrFreshApp must still delegate through r.appReady so Stage 2
// (--health-url / HTTP readiness) runs rather than short-circuiting on TCP.
func TestWaitForKeptOrFreshApp_RecoveryStillRunsAppReadyHealthCheck(t *testing.T) {
	var healthHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if healthHits.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	h := newPartialRunHarness(t, 1, 0)
	h.replayer.config.Test.AppReadyProbeAddr = addr
	h.replayer.config.Test.HealthURL = srv.URL
	h.replayer.config.Test.HealthPollTimeout = 2 * time.Second
	h.replayer.isFirstTestSet = false
	h.replayer.setKeptAppNeverReady("app address "+addr+" did not accept a connection within 150ms", addr)

	ready, why := h.replayer.waitForKeptOrFreshApp(context.Background(), h.cases, "test-set-1", true, true)
	if !ready || why != "" {
		t.Fatalf("waitForKeptOrFreshApp = (%v, %q), want (true, \"\")", ready, why)
	}
	if got := healthHits.Load(); got < 2 {
		t.Fatalf("healthHits = %d, want >= 2 (r.appReady must run on set-2 TCP recovery)", got)
	}
}

// forgetNotJudged must clear any previously recorded never-ready reason so a
// retry or subsequent attempt of the same test set never inherits a stale halt
// reason.
func TestForgetNotJudged_ClearsNeverReadyReason(t *testing.T) {
	h := newPartialRunHarness(t, 1, 0)
	h.replayer.markNotJudged("test-set-0")
	h.replayer.markNeverReady("test-set-0")
	h.replayer.markNeverReadyReason("test-set-0", "app address 127.0.0.1:9000 did not accept a connection within 150ms")

	h.replayer.forgetNotJudged("test-set-0")

	if h.replayer.notJudged("test-set-0") {
		t.Error("notJudged remained true after forgetNotJudged")
	}
	if h.replayer.neverReady("test-set-0") {
		t.Error("neverReady remained true after forgetNotJudged")
	}
	if got := h.replayer.neverReadyReason("test-set-0"); got != "" {
		t.Errorf("neverReadyReason = %q after forgetNotJudged, want empty", got)
	}
}

type startClearSpyHooks struct {
	prHooks
	replayer    *Replayer
	called      atomic.Bool
	whyAtStart  string
	addrAtStart string
}

func (h *startClearSpyHooks) BeforeTestSetRun(ctx context.Context, testSetID string) error {
	if !h.called.Swap(true) {
		h.whyAtStart, h.addrAtStart = h.replayer.keptAppNeverReady()
	}
	return h.prHooks.BeforeTestSetRun(ctx, testSetID)
}

// Start must clear keptAppNeverReady state left over from any prior run on the
// same Replayer instance before the first test set enters RunTestSet (and even
// when instrument is false so appReady never clears it).
func TestStart_ClearsPriorRunKeptAppNeverReadyState(t *testing.T) {
	h := newPartialRunHarness(t, 1, 0)
	h.replayer.instrument = false
	h.replayer.config.Command = ""
	h.replayer.config.Test.MaxFlakyChecks = 1
	h.replayer.instrumentation = embedderInstr{h.instr}
	spy := &startClearSpyHooks{replayer: h.replayer}
	h.replayer.hookImpl = spy
	h.replayer.setKeptAppNeverReady("stale not-ready reason from previous run", "127.0.0.1:9000")

	ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
	defer cancel()
	_ = h.replayer.Start(ctx)

	if !spy.called.Load() {
		t.Fatal("BeforeTestSetRun was never called during Start")
	}
	if spy.whyAtStart != "" || spy.addrAtStart != "" {
		t.Fatalf("keptAppNeverReady at BeforeTestSetRun = (%q, %q), want (\"\", \"\")", spy.whyAtStart, spy.addrAtStart)
	}
	if why, addr := h.replayer.keptAppNeverReady(); why != "" || addr != "" {
		t.Fatalf("keptAppNeverReady = (%q, %q) after Start, want (\"\", \"\")", why, addr)
	}
}
