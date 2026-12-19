package replay

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/internal/testnet"
	"go.keploy.io/server/v3/pkg"
)

// newCfg builds a minimal config.Config with the replay/health knobs set.
// A 1-second --delay fallback keeps the "timeout" test fast.
func newCfg(healthURL string, pollTimeout time.Duration) *config.Config {
	cfg := &config.Config{}
	cfg.Test.Delay = 1
	cfg.Test.HealthURL = healthURL
	if pollTimeout > 0 {
		defaultHealthPollTimeout = pollTimeout
	} else {
		defaultHealthPollTimeout = config.DefaultHealthPollTimeout
	}
	return cfg
}

// readyWithin runs waitForAppReady under a context the row cancels when it
// ends, and fails the row when the gate has not decided within bound: a gate
// that waits with no end fails its row by the row's own check, not by the
// test binary's timeout.
func readyWithin(t *testing.T, bound time.Duration, logger *zap.Logger, cfg *config.Config, probe httpProbeTarget) bool {
	t.Helper()
	// An application keploy runs: its exit cancels its run's context.
	ctx, cancel := context.WithCancel(pkg.EndsWithApp(context.Background()))
	done := make(chan bool, 1)
	t.Cleanup(cancel)
	go func() { done <- waitForAppReady(ctx, logger, cfg, probe) }()
	select {
	case ok := <-done:
		return ok
	case <-time.After(bound):
		t.Fatalf("the readiness gate did not decide within %s", bound)
		return false
	}
}

// TestWaitForAppReady_200OnFirstTry verifies the happy path: a health endpoint
// that is up immediately unblocks replay in well under the --delay fallback
// window (and far under healthPollInterval).
func TestWaitForAppReady_200OnFirstTry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := newCfg(srv.URL, 5*time.Second)
	logger := zap.NewNop()

	start := time.Now()
	ok := waitForAppReady(context.Background(), logger, cfg, httpProbeTarget{})
	elapsed := time.Since(start)

	if !ok {
		t.Fatalf("expected waitForAppReady to return true on 200, got false")
	}
	if elapsed >= time.Second {
		t.Fatalf("expected <1s proceed on first-try 200, elapsed=%v", elapsed)
	}
}

// TestWaitForAppReady_503ThenOK verifies we honor the poll cadence: after N
// failing probes the (N+1)th 2xx unblocks replay at roughly N * healthPollInterval
// wall time (lower bound). This proves the loop is actually retrying rather
// than short-circuiting.
func TestWaitForAppReady_503ThenOK(t *testing.T) {
	const failures int32 = 3
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := atomic.AddInt32(&hits, 1)
		if n <= failures {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := newCfg(srv.URL, 10*time.Second)
	logger := zap.NewNop()

	start := time.Now()
	ok := waitForAppReady(context.Background(), logger, cfg, httpProbeTarget{})
	elapsed := time.Since(start)

	if !ok {
		t.Fatalf("expected waitForAppReady to eventually succeed, got false")
	}
	// Lower bound: N failing probes are spaced by healthPollInterval each,
	// so elapsed >= failures * healthPollInterval. Allow a small tolerance
	// (50ms) to absorb scheduler jitter and ticker drift in CI — without
	// it this assertion occasionally fires even when the poll cadence is
	// correct.
	const jitterTolerance = 50 * time.Millisecond
	minExpected := time.Duration(failures)*healthPollInterval - jitterTolerance
	if elapsed < minExpected {
		t.Fatalf("expected elapsed >= %v (N*500ms - %v tolerance) after %d failures, got %v", minExpected, jitterTolerance, failures, elapsed)
	}
	// Upper bound guard: still well below any plausible fallback window.
	if elapsed > 5*time.Second {
		t.Fatalf("elapsed %v unexpectedly high; poll loop may be mis-cadenced", elapsed)
	}
	if got := atomic.LoadInt32(&hits); got < failures+1 {
		t.Fatalf("expected at least %d hits, got %d", failures+1, got)
	}
}

// TestWaitForAppReady_NeverOK verifies the fallback path: when the health
// endpoint never returns 2xx we log at INFO and sleep for --delay.
func TestWaitForAppReady_NeverOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	// Short HealthPollTimeout so the test finishes fast; Delay=1s fallback is the
	// observable lower bound after the ceiling elapses.
	cfg := newCfg(srv.URL, 300*time.Millisecond)

	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)

	start := time.Now()
	ok := readyWithin(t, 30*time.Second, logger, cfg, httpProbeTarget{})
	elapsed := time.Since(start)

	// The health URL's own address accepts (it answers 500): past the poll
	// timeout, that accept is what the first test waits for.
	if !ok {
		t.Fatalf("expected waitForAppReady to proceed on the app's accept, got false")
	}
	if elapsed < 300*time.Millisecond {
		t.Fatalf("expected the health URL to be polled for its timeout (300ms), got %v", elapsed)
	}

	found := false
	for _, entry := range logs.All() {
		if strings.Contains(entry.Message, "has not answered 2xx within the poll timeout") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected INFO 'has not answered 2xx within the poll timeout' log, entries=%v", logs.All())
	}
}

// TestWaitForAppReady_EmptyURLUsesFixedDelay locks in the zero-change default:
// an empty HealthURL must reproduce the previous time.After(Delay) behavior and
// never touch the network.
func TestWaitForAppReady_EmptyURLUsesFixedDelay(t *testing.T) {
	// Point healthPoller at a stub that would fail the test if called, to
	// prove the empty-URL branch never invokes the poller.
	orig := healthPoller
	healthPoller = func(_ context.Context, _ string) bool {
		t.Fatalf("healthPoller must not be called when HealthURL is empty")
		return false
	}
	defer func() { healthPoller = orig }()

	cfg := newCfg("", 60*time.Second)
	cfg.Test.Delay = 0 // keep the test fast; semantics are the same
	logger := zap.NewNop()

	ok := waitForAppReady(context.Background(), logger, cfg, httpProbeTarget{})
	if !ok {
		t.Fatalf("expected waitForAppReady to return true in the default path")
	}
}

// TestWaitForAppReady_CtxCanceledAtCeiling is the round-3 select-race
// guard. pollCtx is derived from ctx, so when the parent ctx is canceled
// at (or after) the poll ceiling both ctx.Done() and pollCtx.Done() are
// ready simultaneously — Go's select may pick either. If the pollCtx
// branch wins, the old code fell through to the fixed-delay fallback and
// returned true, incorrectly letting replay proceed after a user abort.
// The fix is to check ctx.Err() inside the pollCtx branch and return
// false when the parent context has been canceled. To reliably exercise
// that branch we set HealthPollTimeout == cancel delay so the two wakeups
// are tied; the assertion must hold regardless of which branch select
// picks.
//
// Past the poll timeout the wait goes on for the app to accept a connection
// on the health URL's own address, so the health URL here names an address
// that refuses: only the cancel can end the wait.
func TestWaitForAppReady_CtxCanceledAtCeiling(t *testing.T) {
	// 50ms poll ceiling + 50ms cancel => both ctx.Done() and
	// pollCtx.Done() become ready at ~the same moment.
	cfg := newCfg("http://"+testnet.RefusedAddr(t, "tcp")+"/healthz", 50*time.Millisecond)
	cfg.Test.Delay = 10 // if the bug regresses, fallback sleep returns true after 10s

	logger := zap.NewNop()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	ok := waitForAppReady(ctx, logger, cfg, httpProbeTarget{})
	elapsed := time.Since(start)

	if ok {
		t.Fatalf("expected waitForAppReady to return false on user abort at ceiling boundary, got true (fell through to fallback)")
	}
	// If the bug regresses, elapsed would be ~10s (poll ceiling + full
	// Delay fallback). A comfortable ceiling of 2s catches that.
	if elapsed > 2*time.Second {
		t.Fatalf("ctx cancel should abort without fallback sleep; elapsed=%v suggests the fixed-delay branch ran", elapsed)
	}
}

// TestWaitForAppReady_MalformedURL_FallsBackToDelay locks in the
// invalid-URL behavior: the poll is skipped, we log at ERROR so
// operators see the misconfig, and we fall through to the fixed-delay
// path (same as an empty HealthURL). Crucially we must NOT return
// false — callers classify false as TestSetStatusUserAbort +
// context.Canceled, which would misreport a config typo as a user
// abort. Instead we return true after sleeping Test.Delay, matching
// the pre-health-url behavior so replay is never worse than before.
//
// To prove we never enter the poll loop we also swap out healthPoller
// with a stub that fails the test if called; that guards against the
// validation regressing back into the poll path even if the timing
// bound happens to pass for unrelated reasons.
func TestWaitForAppReady_MalformedURL_FallsBackToDelay(t *testing.T) {
	orig := healthPoller
	healthPoller = func(_ context.Context, _ string) bool {
		t.Fatalf("healthPoller must not be called when HealthURL is malformed — validation should fall through to the fixed-delay branch")
		return false
	}
	defer func() { healthPoller = orig }()

	// Delay is the observable lower bound for the fallback sleep;
	// keep it small to keep the test quick but large enough that
	// scheduler jitter cannot make elapsed land above it by accident.
	// HealthPollTimeout is large on purpose: if the fallback ever
	// regresses back into the poll loop, the healthPoller stub above
	// would catch it first.
	cfg := newCfg("not-a-url", 30*time.Second)
	cfg.Test.Delay = 1

	core, logs := observer.New(zap.ErrorLevel)
	logger := zap.New(core)

	start := time.Now()
	ok := waitForAppReady(context.Background(), logger, cfg, httpProbeTarget{})
	elapsed := time.Since(start)

	if !ok {
		t.Fatalf("expected waitForAppReady to return true on malformed URL (falls through to fixed-delay path), got false — callers would misclassify this as user abort")
	}
	// Lower bound: we must have actually slept Test.Delay seconds.
	// Allow a small jitter tolerance so ticker/timer drift doesn't
	// make this flake on loaded CI runners.
	const jitterTolerance = 50 * time.Millisecond
	minExpected := time.Duration(cfg.Test.Delay)*time.Second - jitterTolerance
	if elapsed < minExpected {
		t.Fatalf("expected elapsed >= %v (Delay fallback), got %v — did we skip the fixed-delay sleep?", minExpected, elapsed)
	}

	// Operator-facing log: must mention --health-url so grepping a CI log
	// actually tells the operator what to fix. Without this, the failure
	// mode is "keploy silently ran fixed delay" with no context.
	var foundLog bool
	for _, entry := range logs.All() {
		if strings.Contains(entry.Message, "invalid --health-url") {
			foundLog = true
			break
		}
	}
	if !foundLog {
		t.Fatalf("expected ERROR log mentioning 'invalid --health-url', entries=%v", logs.All())
	}
}

// TestWaitForAppReady_MalformedURL_TableDriven covers the set of
// malformed inputs we explicitly want to reject at the boundary: no
// scheme, non-http scheme, empty host after scheme, and outright
// garbage. Each must fall through to the fixed-delay branch (return
// true, sleep Test.Delay, never invoke the poller) rather than
// returning false — callers classify false as user abort, so a
// misconfigured URL must NOT be reported that way.
func TestWaitForAppReady_MalformedURL_TableDriven(t *testing.T) {
	cases := []struct {
		name string
		url  string
	}{
		{"missing scheme", "localhost:8080/health"},
		{"bare host no scheme", "example.com"},
		{"scheme but no host", "http://"},
		{"ftp scheme not supported", "ftp://example.com/health"},
		{"garbage", "not a url at all"},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			orig := healthPoller
			healthPoller = func(_ context.Context, _ string) bool {
				t.Fatalf("healthPoller must not be called for malformed URL %q", c.url)
				return false
			}
			defer func() { healthPoller = orig }()

			cfg := newCfg(c.url, 10*time.Second)
			// Delay=0 keeps the table fast; the empty-URL/fixed-delay
			// branch still returns true on an immediately-fired
			// time.After(0), which is exactly what we want to assert
			// here. The "did we actually sleep Test.Delay" lower-bound
			// check lives in the dedicated test above; this table's
			// job is to exhaustively prove every malformed shape
			// routes to the fixed-delay branch and returns true.
			cfg.Test.Delay = 0
			logger := zap.NewNop()

			ok := waitForAppReady(context.Background(), logger, cfg, httpProbeTarget{})

			if !ok {
				t.Fatalf("expected true (fall through to fixed-delay) for malformed URL %q, got false — callers would misclassify this as user abort", c.url)
			}
		})
	}
}

// TestWaitForAppReady_CtxCanceled verifies ctx cancellation is honored during
// the poll loop — caller should see false so it can return TestSetStatusUserAbort.
func TestWaitForAppReady_CtxCanceled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	cfg := newCfg(srv.URL, 10*time.Second)
	logger := zap.NewNop()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	ok := waitForAppReady(ctx, logger, cfg, httpProbeTarget{})
	elapsed := time.Since(start)

	if ok {
		t.Fatalf("expected waitForAppReady to return false on ctx cancel, got true")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("ctx cancel should unblock quickly, elapsed=%v", elapsed)
	}
}

// A stop (the application's exit or the user's) during the health poll ends
// the gate at once, not ready, and is not reported as the poll's timeout:
// the line that says the health URL did not answer within the poll timeout
// would name the wrong cause.
func TestAStopDuringTheHealthPollIsNotReportedAsItsTimeout(t *testing.T) {
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		polls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	core, logs := observer.New(zap.InfoLevel)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	done := make(chan bool, 1)
	go func() { done <- waitForAppReady(ctx, zap.New(core), newCfg(srv.URL, time.Minute), httpProbeTarget{}) }()

	deadline := time.Now().Add(10 * time.Second)
	for polls.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the health URL was never polled")
		}
		time.Sleep(5 * time.Millisecond)
	}
	stop()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("the gate reported the application ready after the stop")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the gate did not end at the stop")
	}
	if n := logs.FilterMessageSnippet("has not answered 2xx within the poll timeout").Len(); n != 0 {
		t.Errorf("a stop during the health poll was reported as its timeout: %v", logs.All())
	}
}

// TestWaitForAppReady_SlowFirstHealthResponseDoesNotAbandonRequest guards
// against piling up abandoned health-check requests inside a slow-booting app
// (such as Dropwizard/Jetty or Spring/Tomcat binding its port before servlets
// finish initializing under load). When a connected GET takes longer than
// healthProbeTimeout (1s) to answer, canceling and retrying leaves the earlier
// request queued in the server so it can execute concurrently with the first
// replayed tests and pollute per-test dedup coverage or consume per-test mocks.
func TestWaitForAppReady_SlowFirstHealthResponseDoesNotAbandonRequest(t *testing.T) {
	var hits atomic.Int32
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	releaseAbandoned := make(chan struct{})
	secondArrived := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := hits.Add(1)
		cur := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}

		if n == 1 {
			// Hold longer than healthProbeTimeout + healthPollInterval (1.5s) to
			// mimic slow first-request servlet initialization. If the poller
			// abandons this request at 1s and retries at 1.5s, request 2 arrives
			// while request 1 is still in flight; keep request 1 held until the
			// test observes the overlap after waitForAppReady returns.
			select {
			case <-time.After(healthProbeTimeout + 2*healthPollInterval):
			case <-secondArrived:
				<-releaseAbandoned
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		if n == 2 {
			close(secondArrived)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	defer close(releaseAbandoned)

	cfg := newCfg(srv.URL, 5*time.Second)
	ok := waitForAppReady(context.Background(), zap.NewNop(), cfg, httpProbeTarget{})
	inFlightAtReturn := inFlight.Load()

	if !ok {
		t.Fatalf("expected waitForAppReady to return true once the slow first health probe succeeds")
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected exactly 1 health probe request for a slow-booting server, got %d (maxInFlight=%d, inFlightAtReturn=%d)", got, maxInFlight.Load(), inFlightAtReturn)
	}
	if inFlightAtReturn != 0 {
		t.Fatalf("expected 0 in-flight health requests when waitForAppReady returned, got %d", inFlightAtReturn)
	}
}

// TestWaitForAppReady_Slow503Then200RetriesCleanly verifies that a slow non-2xx
// response (> healthProbeTimeout) still retries on the normal cadence without
// overlapping concurrent health requests.
func TestWaitForAppReady_Slow503Then200RetriesCleanly(t *testing.T) {
	var hits atomic.Int32
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := hits.Add(1)
		cur := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		if n == 1 {
			time.Sleep(healthProbeTimeout + 200*time.Millisecond)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := newCfg(srv.URL, 5*time.Second)
	ok := waitForAppReady(context.Background(), zap.NewNop(), cfg, httpProbeTarget{})
	if !ok {
		t.Fatalf("expected waitForAppReady to succeed on the second probe after a slow 503")
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("expected exactly 2 health probes (slow 503 then 200), got %d", got)
	}
	if got := maxInFlight.Load(); got != 1 {
		t.Fatalf("expected at most 1 in-flight health probe at a time, got %d", got)
	}
}

// TestWaitForAppReady_UnresponsiveServerHonorsPollCeiling verifies that a server
// that accepts TCP and never sends an HTTP response still falls back cleanly at
// HealthPollTimeout without stacking multiple abandoned requests.
func TestWaitForAppReady_UnresponsiveServerHonorsPollCeiling(t *testing.T) {
	var hits atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	cfg := newCfg(srv.URL, 300*time.Millisecond)
	cfg.Test.Delay = 0
	core, logs := observer.New(zap.InfoLevel)

	start := time.Now()
	ok := waitForAppReady(context.Background(), zap.New(core), cfg, httpProbeTarget{})
	elapsed := time.Since(start)

	if !ok {
		t.Fatalf("expected waitForAppReady to fall back and return true when poll ceiling expires")
	}
	if elapsed < 250*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("expected poll ceiling ~300ms, got elapsed=%v", elapsed)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected exactly 1 probe against an unresponsive server, got %d", got)
	}
	if logs.FilterMessageSnippet("health probe timed out").Len() == 0 {
		t.Fatalf("expected INFO 'health probe timed out' log, entries=%v", logs.All())
	}
}

// TestWaitForAppReady_CanceledDuringSlowHealthRequest verifies that canceling
// the parent context while a connected health request is blocked aborts
// immediately and returns false.
func TestWaitForAppReady_CanceledDuringSlowHealthRequest(t *testing.T) {
	started := make(chan struct{})
	var startOnce sync.Once
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startOnce.Do(func() { close(started) })
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	cfg := newCfg(srv.URL, 10*time.Second)
	cfg.Test.Delay = 10
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		select {
		case <-started:
			cancel()
		case <-ctx.Done():
		}
	}()

	start := time.Now()
	ok := waitForAppReady(ctx, zap.NewNop(), cfg, httpProbeTarget{})
	elapsed := time.Since(start)

	if ok {
		t.Fatalf("expected waitForAppReady to return false when canceled during a slow health probe")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("expected immediate return on cancel, got elapsed=%v", elapsed)
	}
}

// TestHttpHealthPoll_BoundsDialAndTLSHandshake verifies that keeping connected
// HTTP requests alive still bounds TCP dial and TLS handshake stalls to
// healthProbeTimeout so a stalled handshake retries cleanly instead of wedging
// the entire poll window.
func TestHttpHealthPoll_BoundsDialAndTLSHandshake(t *testing.T) {
	tr, ok := healthClient.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("expected healthClient.Transport to be *http.Transport, got %T", healthClient.Transport)
	}
	if tr.DialContext == nil {
		t.Fatalf("expected healthClient DialContext to be configured")
	}
	if tr.TLSHandshakeTimeout != healthProbeTimeout {
		t.Fatalf("expected healthClient TLSHandshakeTimeout=%v, got %v", healthProbeTimeout, tr.TLSHandshakeTimeout)
	}

	// Accept TCP on loopback and never complete the TLS ServerHello: httpHealthPoll
	// must fail around healthProbeTimeout (1s) instead of waiting for the 10s parent ctx.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()

	done := make(chan struct{})
	defer close(done)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		<-done
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	got := httpHealthPoll(ctx, "https://"+ln.Addr().String()+"/healthz")
	elapsed := time.Since(start)

	if got {
		t.Fatalf("expected false from stalled TLS handshake")
	}
	if elapsed > healthProbeTimeout+2*time.Second {
		t.Fatalf("expected TLS handshake stall to time out around %v, took %v", healthProbeTimeout, elapsed)
	}
}

// TestHttpHealthPoll_BoundsBodyDrainAfterAnswer: once the app has answered
// (status line and headers in), draining its body is bounded by
// healthProbeTimeout. A 2xx whose body never ends is ready at once, not at the
// poll ceiling, and a non-2xx whose body never ends lets the next poll go, on
// a new connection.
func TestHttpHealthPoll_BoundsBodyDrainAfterAnswer(t *testing.T) {
	for _, row := range []struct {
		name   string
		status int
		want   bool
	}{
		{"2xx with an endless body is ready", http.StatusOK, true},
		{"non-2xx with an endless body is not, and lets the next poll go", http.StatusServiceUnavailable, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(row.status)
				_, _ = w.Write([]byte("partial"))
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
				}
			}))
			defer srv.Close()
			defer close(release)
			defer healthClient.CloseIdleConnections()

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			start := time.Now()
			got := httpHealthPoll(ctx, srv.URL)
			elapsed := time.Since(start)
			if got != row.want {
				t.Fatalf("httpHealthPoll = %v, want %v", got, row.want)
			}
			if elapsed > healthProbeTimeout+5*time.Second {
				t.Fatalf("the drain of an endless body held the poll %v; want it bounded near %v, never the poll's ceiling", elapsed, healthProbeTimeout)
			}
			if ctx.Err() != nil {
				t.Fatalf("the poll ran to its ceiling: %v", ctx.Err())
			}
		})
	}
}
