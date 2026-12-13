package replay

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/internal/logleak"
	"go.keploy.io/server/v3/internal/testnet"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// TestRunTestSet_WrongPortLaunchedAppStallsNamingActualPorts proves end-to-end
// through RunTestSet (with KEPLOY_PROVEN off) that a launched app listening on
// the wrong port stalls cleanly as INTERNAL_ERR (not judged), fires 0 tests,
// and names both the waited port and the actual listening port.
func TestRunTestSet_WrongPortLaunchedAppStallsNamingActualPorts(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")

	wrongLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wrongLn.Close() }()
	wrongPort := wrongLn.Addr().(*net.TCPAddr).Port

	restore := pkg.SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
			Listens: []utils.AppListenEndpoint{
				{Addr: wrongLn.Addr().String(), Port: wrongPort, NetNS: "ns1"},
			},
			Ports: []int{wrongPort},
		}
	})
	t.Cleanup(restore)

	refusingPort := strconv.Itoa(testnet.SharedPort(t))
	refusing := net.JoinHostPort("127.0.0.1", refusingPort)

	h := newPartialRunHarness(t, 2, 0)
	for _, tc := range h.cases {
		tc.HTTPReq.URL = "http://" + refusing + "/items"
	}
	core, logs := observer.New(zapcore.InfoLevel)
	h.replayer.logger = zap.New(core)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	status, runErr := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", false)
	if runErr != nil {
		t.Fatalf("unexpected RunTestSet error: %v", runErr)
	}
	if status != models.TestSetStatusInternalErr {
		t.Fatalf("status = %q, want %q (not judged)", status, models.TestSetStatusInternalErr)
	}
	if got := len(h.report.results); got != 0 {
		t.Fatalf("fired %d tests against wrong-port app, want 0", got)
	}
	if h.report.report == nil {
		t.Fatal("expected report to be written")
	}
	for _, want := range []string{refusing, strconv.Itoa(wrongPort), "not on " + refusingPort} {
		if !strings.Contains(h.report.report.FailureReason, want) {
			t.Errorf("report FailureReason lacks %q: %q", want, h.report.report.FailureReason)
		}
	}
	if logs.FilterLevelExact(zapcore.ErrorLevel).Len() == 0 {
		t.Error("expected an ERROR log explaining the not-judged stall")
	}
}

// TestWaitForAppReadyReason_LaunchedAppSilentStalls verifies that a silent
// launched app listening on no TCP port stalls cleanly with a no-listening-ports
// explanation.
func TestWaitForAppReadyReason_LaunchedAppSilentStalls(t *testing.T) {
	restore := pkg.SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: 50 * time.Millisecond}},
		}
	})
	t.Cleanup(restore)

	refusingPort := strconv.Itoa(testnet.SharedPort(t))
	cfg := &config.Config{}
	cfg.Test.Delay = 0
	probe := httpProbeTarget{scheme: "http", host: "127.0.0.1", port: refusingPort, ok: true}

	ctx, cancel := context.WithTimeout(pkg.EndsWithApp(context.Background()), 10*time.Second)
	defer cancel()
	ok, why := waitForAppReadyReason(ctx, zap.NewNop(), cfg, probe)
	if ok {
		t.Fatal("waitForAppReadyReason returned ready=true for a silent app")
	}
	if !strings.Contains(why, "no listening TCP ports") {
		t.Fatalf("stall reason = %q, want mention of no listening TCP ports", why)
	}
}

// TestWaitForAppReadyReason_SlowBootPastHealthPollTimeoutNeverCutOff verifies:
// a slow-starting launched app making CPU progress past HealthPollTimeout (even
// 5x longer than HealthPollTimeout) is never cut off and succeeds once it binds
// its port.
func TestWaitForAppReadyReason_SlowBootPastHealthPollTimeoutNeverCutOff(t *testing.T) {
	var ticks atomic.Int64
	restore := pkg.SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
		n := ticks.Add(1)
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs: []utils.AppProcSample{
				{PID: 4242, StartTime: 100, CPU: time.Duration(n) * 20 * time.Millisecond},
			},
		}
	})
	t.Cleanup(restore)

	app := newSlowApp(t)
	cfg := &config.Config{}
	cfg.Test.Delay = 0
	cfg.Test.HealthPollTimeout = 200 * time.Millisecond
	probe := httpProbeTarget{scheme: "http", host: "127.0.0.1", port: app.port, ok: true}

	done := make(chan struct {
		ok  bool
		why string
	}, 1)
	go func() {
		ok, why := waitForAppReadyReason(pkg.EndsWithApp(context.Background()), zap.NewNop(), cfg, probe)
		done <- struct {
			ok  bool
			why string
		}{ok, why}
	}()

	// Hold past 5x HealthPollTimeout while CPU advances: must stay waiting.
	select {
	case res := <-done:
		t.Fatalf("slow-booting app making CPU progress was cut off early: ok=%v why=%q", res.ok, res.why)
	case <-time.After(1100 * time.Millisecond):
	}

	app.start()
	select {
	case res := <-done:
		if !res.ok || res.why != "" {
			t.Fatalf("want (true, \"\") once slow-booting app bound its port, got (%v, %q)", res.ok, res.why)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("waitForAppReadyReason did not finish after slow-booting app bound its port")
	}
}

// TestWaitForAppReadyReason_HealthURLDisableProbeWrongPortStalls verifies that
// --health-url combined with --disable-app-ready-probe polls
// pollHealthURLReason(..., 0) for a launched app, which must stall via the
// progress watchdog instead of hanging forever when the app is on another port.
func TestWaitForAppReadyReason_HealthURLDisableProbeWrongPortStalls(t *testing.T) {
	wrongLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wrongLn.Close() }()
	wrongPort := wrongLn.Addr().(*net.TCPAddr).Port

	restore := pkg.SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
			Listens: []utils.AppListenEndpoint{
				{Addr: wrongLn.Addr().String(), Port: wrongPort, NetNS: "ns1"},
			},
			Ports: []int{wrongPort},
		}
	})
	t.Cleanup(restore)

	refusingPort := strconv.Itoa(testnet.SharedPort(t))
	refusing := net.JoinHostPort("127.0.0.1", refusingPort)
	cfg := &config.Config{}
	cfg.Test.Delay = 0
	cfg.Test.HealthURL = "http://" + refusing + "/healthz"
	cfg.Test.HealthPollTimeout = 100 * time.Millisecond
	cfg.Test.DisableAppReadyProbe = true
	probe := httpProbeTarget{scheme: "http", host: "127.0.0.1", port: refusingPort, ok: true}

	ctx, cancel := context.WithTimeout(pkg.EndsWithApp(context.Background()), 10*time.Second)
	defer cancel()
	ok, why := waitForAppReadyReason(ctx, zap.NewNop(), cfg, probe)
	if ok {
		t.Fatal("waitForAppReadyReason returned ready=true for refusing health URL")
	}
	for _, want := range []string{refusing, strconv.Itoa(wrongPort), "not on " + refusingPort} {
		if !strings.Contains(why, want) {
			t.Errorf("health-url stall reason lacks %q: %q", want, why)
		}
	}
}

type realHTTPHooks struct {
	prHooks
	calls atomic.Int64
}

func (h *realHTTPHooks) SimulateRequest(ctx context.Context, tc *models.TestCase, testSetID string) (interface{}, error) {
	h.calls.Add(1)
	return pkg.SimulateHTTP(ctx, tc, testSetID, zap.NewNop(), pkg.SimulationConfig{APITimeout: 2})
}

// TestRunTestSet_DisableAppReadyProbeWrongPortStallsOnce verifies in
// RunTestSet: with --disable-app-ready-probe, the first test request enters
// waitToReSend, stalls cleanly via *pkg.AppStallError, and ends the set
// INTERNAL_ERR without repeating the stall wait for remaining tests.
func TestRunTestSet_DisableAppReadyProbeWrongPortStallsOnce(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")

	wrongLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wrongLn.Close() }()
	wrongPort := wrongLn.Addr().(*net.TCPAddr).Port

	restore := pkg.SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
			Listens: []utils.AppListenEndpoint{
				{Addr: wrongLn.Addr().String(), Port: wrongPort, NetNS: "ns1"},
			},
			Ports: []int{wrongPort},
		}
	})
	t.Cleanup(restore)

	refusingPort := strconv.Itoa(testnet.SharedPort(t))
	refusing := net.JoinHostPort("127.0.0.1", refusingPort)

	h := newPartialRunHarness(t, 3, 0)
	h.replayer.config.Test.DisableAppReadyProbe = true
	for _, tc := range h.cases {
		tc.HTTPReq.URL = "http://" + refusing + "/items"
	}
	hooks := &realHTTPHooks{}
	h.replayer.hookImpl = hooks

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	status, runErr := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", false)
	if runErr != nil {
		t.Fatalf("unexpected RunTestSet error: %v", runErr)
	}
	if status != models.TestSetStatusInternalErr {
		t.Fatalf("status = %q, want %q", status, models.TestSetStatusInternalErr)
	}
	if got := hooks.calls.Load(); got != 1 {
		t.Fatalf("SimulateRequest called %d times across 3 tests, want 1 (stall must stop the set)", got)
	}
	if h.report.report == nil || !strings.Contains(h.report.report.FailureReason, strconv.Itoa(wrongPort)) {
		t.Fatalf("expected FailureReason to name actual port %d, got report=%+v", wrongPort, h.report.report)
	}
}

// TestRunTestSet_KeepAppAliveSecondSetShortCircuitsAfterFirstSetStall verifies
// that under --keep-app-alive with KEPLOY_PROVEN off, once set 1 stalls on the
// wrong port, set 2 short-circuits immediately as INTERNAL_ERR if no new
// listening socket has appeared.
func TestRunTestSet_KeepAppAliveSecondSetShortCircuitsAfterFirstSetStall(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")

	wrongLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wrongLn.Close() }()
	wrongPort := wrongLn.Addr().(*net.TCPAddr).Port

	var snaps atomic.Int64
	restore := pkg.SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
		snaps.Add(1)
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
			Listens: []utils.AppListenEndpoint{
				{Addr: wrongLn.Addr().String(), Port: wrongPort, NetNS: "ns1"},
			},
			Ports: []int{wrongPort},
		}
	})
	t.Cleanup(restore)

	refusingPort := strconv.Itoa(testnet.SharedPort(t))
	refusing := net.JoinHostPort("127.0.0.1", refusingPort)

	h := newPartialRunHarness(t, 2, 0)
	for _, tc := range h.cases {
		tc.HTTPReq.URL = "http://" + refusing + "/items"
	}
	h.replayer.isFirstTestSet = true

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	status1, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", true)
	if err != nil || status1 != models.TestSetStatusInternalErr {
		t.Fatalf("set 1: status=%q err=%v, want INTERNAL_ERR", status1, err)
	}
	snapsAfterSet1 := snaps.Load()

	// Set 2 with same kept-alive app: must short-circuit in a single snapshot.
	h.replayer.isFirstTestSet = false
	start := time.Now()
	status2, err := h.replayer.RunTestSet(ctx, "test-set-1", "test-run-0", true)
	elapsed := time.Since(start)
	if err != nil || status2 != models.TestSetStatusInternalErr {
		t.Fatalf("set 2: status=%q err=%v, want INTERNAL_ERR", status2, err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("set 2 took %s, expected immediate short-circuit", elapsed)
	}
	if got := snaps.Load() - snapsAfterSet1; got != 1 {
		t.Fatalf("set 2 performed %d snapshots, want 1", got)
	}
	if got := len(h.report.results); got != 0 {
		t.Fatalf("set 2 fired %d tests, want 0", got)
	}
}

// TestRunTestSet_SwitchOffNotReadyRedactsHostnameInLogs verifies that when a
// switch-off readiness stall occurs against a hostname target, RunTestSet
// populates r.readyHosts so the structured ERROR log masks the raw hostname
// while the persisted report preserves it whole.
func TestRunTestSet_SwitchOffNotReadyRedactsHostnameInLogs(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")

	restore := pkg.SetAppProgressForTest(1, func(context.Context) utils.AppTreeState {
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
			Listens:   []utils.AppListenEndpoint{{Addr: "127.0.0.1:8081", Port: 8081, NetNS: "ns1"}},
			Ports:     []int{8081},
		}
	})
	t.Cleanup(restore)

	secretHost := "secret-orders.internal.example"
	refusingPort := strconv.Itoa(testnet.SharedPort(t))

	h := newPartialRunHarness(t, 1, 0)
	h.replayer.config.Test.Host = secretHost
	h.cases[0].HTTPReq.URL = "http://" + net.JoinHostPort(secretHost, refusingPort) + "/orders"
	core, logs := observer.New(zapcore.InfoLevel)
	h.replayer.logger = zap.New(core)

	ctx, cancel := context.WithTimeout(models.WithLogKeySession(context.Background(), models.NewLogKeySession()), 15*time.Second)
	defer cancel()
	status, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", false)
	if err != nil {
		t.Fatalf("unexpected RunTestSet error: %v", err)
	}
	if status != models.TestSetStatusInternalErr {
		t.Fatalf("status = %q, want %q", status, models.TestSetStatusInternalErr)
	}
	if h.report.report == nil || !strings.Contains(h.report.report.FailureReason, secretHost) {
		t.Fatalf("report FailureReason should keep raw hostname %q: %+v", secretHost, h.report.report)
	}
	errLogs := logs.FilterLevelExact(zapcore.ErrorLevel).All()
	if len(errLogs) == 0 {
		t.Fatal("expected structured ERROR log on not-ready stall")
	}
	for _, entry := range errLogs {
		if strings.Contains(entry.Message, secretHost) {
			t.Errorf("ERROR log message leaked raw hostname %q: %q", secretHost, entry.Message)
		}
		for _, f := range entry.Context {
			if strings.Contains(f.String, secretHost) {
				t.Errorf("ERROR log field %q leaked raw hostname %q: %q", f.Key, secretHost, f.String)
			}
		}
	}
}

// TestWaitForAppReadyReason_RealProcTreeWrongPortStalls exercises the real
// Linux /proc snapshot (no snapshot hook) with this process listening on a real
// TCP socket while waiting on a different refusing port.
func TestWaitForAppReadyReason_RealProcTreeWrongPortStalls(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("real /proc process-tree inspection runs on Linux")
	}
	wrongLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wrongLn.Close() }()
	wrongPort := wrongLn.Addr().(*net.TCPAddr).Port

	// Override ONLY the stall limit (snapFn=nil keeps the real utils.AppTreeSnapshot).
	restore := pkg.SetAppProgressForTest(2, nil)
	t.Cleanup(restore)

	refusingPort := strconv.Itoa(testnet.SharedPort(t))
	cfg := &config.Config{}
	cfg.Test.Delay = 0
	probe := httpProbeTarget{scheme: "http", host: "127.0.0.1", port: refusingPort, ok: true}

	ctx := pkg.EndsWithApp(utils.WithAppPID(context.Background()))
	utils.NoteAppPID(ctx, os.Getpid())
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	ok, why := waitForAppReadyReason(ctx, zap.NewNop(), cfg, probe)
	if ok {
		t.Fatal("waitForAppReadyReason returned ready=true for real /proc wrong-port listener")
	}
	for _, want := range []string{strconv.Itoa(wrongPort), "not on " + refusingPort} {
		if !strings.Contains(why, want) {
			t.Errorf("real /proc stall reason lacks %q: %q", want, why)
		}
	}
}

// TestRunTestSet_KeepAppAliveSet2OnServedPortIsNotShortCircuited verifies:
// under --keep-app-alive, after set 1 stalls on an unserved port, set 2
// dialing a port the kept app DOES serve must run and pass rather than being
// falsely marked INTERNAL_ERR.
func TestRunTestSet_KeepAppAliveSet2OnServedPortIsNotShortCircuited(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")

	served := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer served.Close()
	servedAddr := served.Listener.Addr().String()
	servedPort := served.Listener.Addr().(*net.TCPAddr).Port

	restore := pkg.SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
			Listens:   []utils.AppListenEndpoint{{Addr: servedAddr, Port: servedPort, NetNS: "ns1"}},
			Ports:     []int{servedPort},
		}
	})
	t.Cleanup(restore)

	refusingPort := strconv.Itoa(testnet.SharedPort(t))
	refusing := net.JoinHostPort("127.0.0.1", refusingPort)

	h := newPartialRunHarness(t, 2, 0)
	for _, tc := range h.cases {
		tc.HTTPReq.URL = "http://" + refusing + "/items"
	}
	h.replayer.isFirstTestSet = true

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	status1, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", true)
	if err != nil || status1 != models.TestSetStatusInternalErr {
		t.Fatalf("set 1: status=%q err=%v, want INTERNAL_ERR", status1, err)
	}

	// Set 2 targets the served port with the same kept-alive app: must run and pass.
	h.replayer.isFirstTestSet = false
	for _, tc := range h.cases {
		tc.HTTPReq.URL = "http://" + servedAddr + "/items"
	}
	status2, err := h.replayer.RunTestSet(ctx, "test-set-1", "test-run-0", true)
	if err != nil {
		t.Fatalf("set 2 unexpected error: %v", err)
	}
	if status2 != models.TestSetStatusPassed {
		t.Fatalf("set 2 on served port %s got status=%q (failure=%q), want PASSED", servedAddr, status2, h.report.report.FailureReason)
	}
	if got := len(h.report.results); got != 2 {
		t.Fatalf("set 2 ran %d tests, want 2", got)
	}
}

// TestRunTestSet_KeepAppAliveInLoopStallShortCircuitsLaterSetOnSameUnservedPort
// verifies that when set 1 is ready on port A, set 2 dials unserved port B and
// stalls in-loop, set 3 dialing the same unserved port B short-circuits in a
// single snapshot instead of waiting another full stall window.
func TestRunTestSet_KeepAppAliveInLoopStallShortCircuitsLaterSetOnSameUnservedPort(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")

	served := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer served.Close()
	servedAddr := served.Listener.Addr().String()
	servedPort := served.Listener.Addr().(*net.TCPAddr).Port

	var snaps atomic.Int64
	restore := pkg.SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
		snaps.Add(1)
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
			Listens:   []utils.AppListenEndpoint{{Addr: servedAddr, Port: servedPort, NetNS: "ns1"}},
			Ports:     []int{servedPort},
		}
	})
	t.Cleanup(restore)

	refusing := net.JoinHostPort("127.0.0.1", strconv.Itoa(testnet.SharedPort(t)))
	h := newPartialRunHarness(t, 1, 0)
	h.cases[0].HTTPReq.URL = "http://" + servedAddr + "/ok"
	h.replayer.isFirstTestSet = true

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	status1, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", true)
	if err != nil || status1 != models.TestSetStatusPassed {
		t.Fatalf("set 1: status=%q err=%v, want PASSED", status1, err)
	}

	// Set 2 dials an unserved port via real HTTP -> stalls in-loop & caches stall.
	h.replayer.isFirstTestSet = false
	h.replayer.hookImpl = &realHTTPHooks{}
	h.cases[0].HTTPReq.URL = "http://" + refusing + "/missing"
	status2, err := h.replayer.RunTestSet(ctx, "test-set-1", "test-run-0", true)
	if err != nil || status2 != models.TestSetStatusInternalErr {
		t.Fatalf("set 2: status=%q err=%v, want INTERNAL_ERR", status2, err)
	}
	snapsAfterSet2 := snaps.Load()

	// Set 3 dials the same unserved port -> short-circuits in 1 snapshot.
	status3, err := h.replayer.RunTestSet(ctx, "test-set-2", "test-run-0", true)
	if err != nil || status3 != models.TestSetStatusInternalErr {
		t.Fatalf("set 3: status=%q err=%v, want INTERNAL_ERR", status3, err)
	}
	if got := snaps.Load() - snapsAfterSet2; got != 1 {
		t.Fatalf("set 3 performed %d snapshots, want 1", got)
	}
}

// TestWaitForAppReadyReason_HealthURLMatchingPortNon2xxReportsActualStatus
// verifies end-to-end that when the app IS listening on the --health-url port
// (both 127.0.0.1:P and localhost:P) and returns 503/404, the stall reason
// reports the actual HTTP status and never says "not on <addr>".
func TestWaitForAppReadyReason_HealthURLMatchingPortNon2xxReportsActualStatus(t *testing.T) {
	for _, tc := range []struct {
		name       string
		urlHost    string
		statusCode int
		wantDetail string
	}{
		{"health503_ip", "127.0.0.1", http.StatusServiceUnavailable, "HTTP 503 Service Unavailable"},
		{"health404_localhost", "localhost", http.StatusNotFound, "HTTP 404 Not Found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.statusCode)
			}))
			defer srv.Close()
			boundAddr := srv.Listener.Addr().String()
			boundPort := srv.Listener.Addr().(*net.TCPAddr).Port

			restore := pkg.SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
				return utils.AppTreeState{
					Supported: true,
					Alive:     true,
					Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
					Listens:   []utils.AppListenEndpoint{{Addr: boundAddr, Port: boundPort, NetNS: "ns1"}},
					Ports:     []int{boundPort},
				}
			})
			t.Cleanup(restore)

			cfg := &config.Config{}
			cfg.Test.Delay = 0
			cfg.Test.HealthURL = "http://" + net.JoinHostPort(tc.urlHost, strconv.Itoa(boundPort)) + "/healthz"
			cfg.Test.HealthPollTimeout = 100 * time.Millisecond
			cfg.Test.DisableAppReadyProbe = true

			ctx, cancel := context.WithTimeout(pkg.EndsWithApp(context.Background()), 15*time.Second)
			defer cancel()
			ok, why := waitForAppReadyReason(ctx, zap.NewNop(), cfg, httpProbeTarget{})
			if ok {
				t.Fatal("expected stall on persistent non-2xx health URL")
			}
			if strings.Contains(why, "not on ") {
				t.Fatalf("health stall falsely said 'not on': %q", why)
			}
			if !strings.Contains(why, tc.wantDetail) || !strings.Contains(why, boundAddr) {
				t.Fatalf("health stall reason = %q, want %q and %q", why, boundAddr, tc.wantDetail)
			}
		})
	}
}

// TestWaitForAppReadyReason_UnsupportedTreeOmitsStallPromiseInLogs verifies:
// on Docker/compose (no PID noted) or non-Linux (Supported=false), waiting
// lines must never promise "stalls without progress".
func TestWaitForAppReadyReason_UnsupportedTreeOmitsStallPromiseInLogs(t *testing.T) {
	restore := pkg.SetAppProgressForTest(0, func(context.Context) utils.AppTreeState {
		return utils.AppTreeState{Supported: false}
	})
	t.Cleanup(restore)

	refusingPort := strconv.Itoa(testnet.SharedPort(t))
	cfg := &config.Config{}
	cfg.Test.Delay = 0
	probe := httpProbeTarget{scheme: "http", host: "127.0.0.1", port: refusingPort, ok: true}

	core, logs := observer.New(zapcore.InfoLevel)
	ctx, cancel := context.WithTimeout(pkg.EndsWithApp(context.Background()), 400*time.Millisecond)
	defer cancel()
	ok, why := waitForAppReadyReason(ctx, zap.New(core), cfg, probe)
	if ok || why != "" {
		t.Fatalf("want (false, \"\") on ctx cancel with Supported=false, got (%v, %q)", ok, why)
	}
	if logs.Len() == 0 {
		t.Fatal("expected initial waiting log line")
	}
	for _, entry := range logs.All() {
		if strings.Contains(entry.Message, "stalls without progress") || strings.Contains(entry.Message, "stall without progress") {
			t.Errorf("unsupported tree log falsely promised stall detection: %q", entry.Message)
		}
	}
}

type mixedPortHooks struct {
	prHooks
	calls atomic.Int64
}

func (h *mixedPortHooks) SimulateRequest(ctx context.Context, tc *models.TestCase, testSetID string) (interface{}, error) {
	h.calls.Add(1)
	if strings.Contains(tc.HTTPReq.URL, "/stall") {
		return pkg.SimulateHTTP(ctx, tc, testSetID, zap.NewNop(), pkg.SimulationConfig{APITimeout: 2})
	}
	return h.prHooks.SimulateRequest(ctx, tc, testSetID)
}

// TestRunTestSet_AppStallWithRetryPassingDoesNotRepeatCycle verifies that
// with --retry-passing-test enabled, if test 1 passes and test 2
// stalls via *pkg.AppStallError, the set stops cleanly without re-entering
// cycle 2 (preserving success == 1 and never logging a retry cycle).
func TestRunTestSet_AppStallWithRetryPassingDoesNotRepeatCycle(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")

	wrongLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wrongLn.Close() }()
	wrongPort := wrongLn.Addr().(*net.TCPAddr).Port

	restore := pkg.SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
			Listens:   []utils.AppListenEndpoint{{Addr: wrongLn.Addr().String(), Port: wrongPort, NetNS: "ns1"}},
			Ports:     []int{wrongPort},
		}
	})
	t.Cleanup(restore)

	refusing := net.JoinHostPort("127.0.0.1", strconv.Itoa(testnet.SharedPort(t)))
	h := newPartialRunHarness(t, 2, 0)
	core, logs := observer.New(zapcore.InfoLevel)
	h.replayer.logger = zap.New(core)
	h.replayer.config.RetryPassing = true
	h.replayer.config.Test.DisableAppReadyProbe = true
	h.cases[1].HTTPReq.URL = "http://" + refusing + "/stall"
	hooks := &mixedPortHooks{}
	h.replayer.hookImpl = hooks

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	status, runErr := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", false)
	if runErr != nil {
		t.Fatalf("unexpected RunTestSet error: %v", runErr)
	}
	if status != models.TestSetStatusFailed {
		t.Fatalf("status = %q, want FAILED", status)
	}
	if got := hooks.calls.Load(); got != 2 {
		t.Fatalf("SimulateRequest called %d times, want 2 (must not enter retry cycle 2 after stall)", got)
	}
	h.report.mu.Lock()
	rep := h.report.report
	h.report.mu.Unlock()
	if rep == nil {
		t.Fatal("expected report to be persisted")
	}
	// If `exitLoop ||` were dropped at the retry-cycle break, cycle 2
	// would enter with currentSuccess=0, break immediately on exitLoop, and
	// overwrite success from 1 to 0 while logging the retry cycle.
	if rep.Success != 1 || rep.Failure != 1 {
		t.Fatalf("report counts = (success=%d failure=%d), want (1, 1) — retry cycle 2 must not clobber cycle 1's passing count", rep.Success, rep.Failure)
	}
	for _, e := range logs.All() {
		if strings.Contains(e.Message, "Retrying passing test cases") {
			t.Fatalf("must not enter retry cycle 2 after AppStallError; saw log %q", e.Message)
		}
	}
}

// TestRunTestSet_KeepAppAliveHealthURLSet2OnServedPortIsNotShortCircuited
// verifies that with --keep-app-alive and --health-url (non-2xx within
// HealthPollTimeout, probing enabled), set 1 stalling on its unserved target
// must be keyed by set 1's address gate rather than the shared health URL, so
// set 2 dialing a served port runs and passes.
func TestRunTestSet_KeepAppAliveHealthURLSet2OnServedPortIsNotShortCircuited(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")

	h := newPartialRunHarness(t, 2, 0)
	served := strings.TrimPrefix(h.cases[0].HTTPReq.URL, "http://")
	served = served[:strings.Index(served, "/")]
	_, sp, err := net.SplitHostPort(served)
	if err != nil {
		t.Fatalf("split served addr %q: %v", served, err)
	}
	spn, err := strconv.Atoi(sp)
	if err != nil {
		t.Fatalf("parse served port %q: %v", sp, err)
	}

	restore := pkg.SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
			Listens:   []utils.AppListenEndpoint{{Addr: served, Port: spn, NetNS: "ns1"}},
			Ports:     []int{spn},
		}
	})
	t.Cleanup(restore)

	health := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(health.Close)

	h.replayer.config.Test.HealthURL = health.URL + "/health"
	h.replayer.config.Test.HealthPollTimeout = 200 * time.Millisecond

	refusing := net.JoinHostPort("127.0.0.1", strconv.Itoa(testnet.SharedPort(t)))
	for _, tc := range h.cases {
		tc.HTTPReq.URL = "http://" + refusing + "/items"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	h.replayer.isFirstTestSet = true
	s1, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", true)
	if err != nil {
		t.Fatalf("set 1 unexpected error: %v", err)
	}
	if s1 != models.TestSetStatusInternalErr {
		t.Fatalf("set 1 status = %q, want INTERNAL_ERR on unserved port %s", s1, refusing)
	}

	for _, tc := range h.cases {
		tc.HTTPReq.URL = "http://" + served + "/" + tc.Name
	}
	h.replayer.isFirstTestSet = false
	s2, err := h.replayer.RunTestSet(ctx, "test-set-1", "test-run-0", true)
	if err != nil {
		t.Fatalf("set 2 unexpected error: %v", err)
	}
	if s2 != models.TestSetStatusPassed {
		t.Fatalf("set 2 status = %q, want PASSED (set 1 stall under --health-url must not short-circuit set 2 on served %s)", s2, served)
	}
	h.report.mu.Lock()
	rep := h.report.report
	h.report.mu.Unlock()
	if rep == nil || rep.Success != 2 {
		t.Fatalf("set 2 report = %+v, want 2 passing tests", rep)
	}
}

// TestRunTestSet_KeepAppAliveClearsStallEntryWhenTargetRecovers verifies
// purely behaviorally that:
//   - when the listen set changes after a stalled target begins listening, a
//     subsequent non-first set re-probes, clears the stale entry, and passes;
//   - when a ready first set succeeds on a previously stalled target, the
//     ready path deletes the cached entry even if the reported listen set stays
//     unchanged, so a following non-first set does not falsely short-circuit.
func TestRunTestSet_KeepAppAliveClearsStallEntryWhenTargetRecovers(t *testing.T) {
	t.Run("listen_set_change_clears_entry_and_recovers", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")

		h := newPartialRunHarness(t, 1, 0)
		port := testnet.SharedPort(t)
		target := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		for _, tc := range h.cases {
			tc.HTTPReq.URL = "http://" + target + "/" + tc.Name
		}

		var recovered atomic.Bool
		restore := pkg.SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
			if recovered.Load() {
				return utils.AppTreeState{
					Supported: true,
					Alive:     true,
					Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
					Listens:   []utils.AppListenEndpoint{{Addr: target, Port: port, NetNS: "ns1"}},
					Ports:     []int{port},
				}
			}
			return utils.AppTreeState{
				Supported: true,
				Alive:     true,
				Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
			}
		})
		t.Cleanup(restore)

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		h.replayer.isFirstTestSet = true
		s1, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", true)
		if err != nil || s1 != models.TestSetStatusInternalErr {
			t.Fatalf("set 1 = (%q, %v), want (INTERNAL_ERR, nil)", s1, err)
		}
		key := "addr:" + target
		if _, exists := h.replayer.keptAppStalls[key]; !exists {
			t.Fatalf("expected keptAppStalls[%q] to be recorded after set 1 stall", key)
		}

		// Start a real listener on the previously stalled port and update the
		// observed listen set so set 2 exercises recovery with zero manual map
		// or config mutation.
		ln := testnet.ListenShared(t, "tcp", target)
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		srv.Listener = ln
		srv.Start()
		t.Cleanup(srv.Close)
		recovered.Store(true)

		h.replayer.isFirstTestSet = false
		s2, err := h.replayer.RunTestSet(ctx, "test-set-1", "test-run-0", true)
		if err != nil || s2 != models.TestSetStatusPassed {
			t.Fatalf("set 2 = (%q, %v), want (PASSED, nil)", s2, err)
		}
		if _, exists := h.replayer.keptAppStalls[key]; exists {
			t.Fatalf("keptAppStalls[%q] must be deleted once the target recovers", key)
		}
		h.report.mu.Lock()
		rep := h.report.report
		h.report.mu.Unlock()
		if rep == nil || rep.Success != 1 {
			t.Fatalf("set 2 report = %+v, want 1 passing test", rep)
		}
	})

	t.Run("ready_first_set_clears_stale_entry_even_with_same_listen_key", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")

		h := newPartialRunHarness(t, 1, 0)
		port := testnet.SharedPort(t)
		target := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		for _, tc := range h.cases {
			tc.HTTPReq.URL = "http://" + target + "/" + tc.Name
		}

		// Keep the reported listen set constant across all sets so a stale
		// stall entry would falsely match on set 3 unless the ready first set
		// (set 2) deletes it.
		restore := pkg.SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
			return utils.AppTreeState{
				Supported: true,
				Alive:     true,
				Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
			}
		})
		t.Cleanup(restore)

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		h.replayer.isFirstTestSet = true
		s1, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", true)
		if err != nil || s1 != models.TestSetStatusInternalErr {
			t.Fatalf("set 1 = (%q, %v), want (INTERNAL_ERR, nil)", s1, err)
		}
		key := "addr:" + target
		if _, exists := h.replayer.keptAppStalls[key]; !exists {
			t.Fatalf("expected keptAppStalls[%q] after set 1 stall", key)
		}

		ln := testnet.ListenShared(t, "tcp", target)
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		srv.Listener = ln
		srv.Start()
		t.Cleanup(srv.Close)

		// Ready first set must clear keptAppStalls[key].
		h.replayer.isFirstTestSet = true
		s2, err := h.replayer.RunTestSet(ctx, "test-set-1", "test-run-0", true)
		if err != nil || s2 != models.TestSetStatusPassed {
			t.Fatalf("ready first set = (%q, %v), want (PASSED, nil)", s2, err)
		}
		if _, exists := h.replayer.keptAppStalls[key]; exists {
			t.Fatalf("keptAppStalls[%q] must be deleted after a ready first set", key)
		}

		// Subsequent non-first set with the same listenKey must run and pass,
		// not short-circuit on the old stall entry.
		h.replayer.isFirstTestSet = false
		s3, err := h.replayer.RunTestSet(ctx, "test-set-2", "test-run-0", true)
		if err != nil || s3 != models.TestSetStatusPassed {
			t.Fatalf("post-recovery non-first set = (%q, %v), want (PASSED, nil)", s3, err)
		}
	})
}

// TestRunTestSet_KeepAppAliveDisableProbeIgnoresAppReadyProbeAddr verifies
// that with --keep-app-alive and --disable-app-ready-probe, setting
// test.appReadyProbeAddr in config must not key every set to that unused probe
// address. Set 1 stalling in-loop on its unserved port must not short-circuit
// set 2 dialing a served port.
func TestRunTestSet_KeepAppAliveDisableProbeIgnoresAppReadyProbeAddr(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")

	h := newPartialRunHarness(t, 2, 0)
	served := strings.TrimPrefix(h.cases[0].HTTPReq.URL, "http://")
	served = served[:strings.Index(served, "/")]
	_, sp, err := net.SplitHostPort(served)
	if err != nil {
		t.Fatalf("split served addr %q: %v", served, err)
	}
	spn, err := strconv.Atoi(sp)
	if err != nil {
		t.Fatalf("parse served port %q: %v", sp, err)
	}

	var snaps atomic.Int64
	restore := pkg.SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
		snaps.Add(1)
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
			Listens:   []utils.AppListenEndpoint{{Addr: served, Port: spn, NetNS: "ns1"}},
			Ports:     []int{spn},
		}
	})
	t.Cleanup(restore)

	refusing := net.JoinHostPort("127.0.0.1", strconv.Itoa(testnet.SharedPort(t)))
	h.replayer.config.Test.DisableAppReadyProbe = true
	h.replayer.config.Test.AppReadyProbeAddr = refusing
	h.replayer.hookImpl = &realHTTPHooks{}

	for _, tc := range h.cases {
		tc.HTTPReq.URL = "http://" + refusing + "/" + tc.Name
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	h.replayer.isFirstTestSet = true
	s1, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", true)
	if err != nil || s1 != models.TestSetStatusInternalErr {
		t.Fatalf("set 1 = (%q, %v), want (INTERNAL_ERR, nil) on unserved %s", s1, err, refusing)
	}

	for _, tc := range h.cases {
		tc.HTTPReq.URL = "http://" + served + "/" + tc.Name
		tc.Noise = map[string][]string{"header.Date": {}, "header.Content-Type": {}}
	}
	h.replayer.isFirstTestSet = false
	s2, err := h.replayer.RunTestSet(ctx, "test-set-1", "test-run-0", true)
	if err != nil || s2 != models.TestSetStatusPassed {
		t.Fatalf("set 2 = (%q, %v), want (PASSED, nil) on served %s when DisableAppReadyProbe=true", s2, err, served)
	}
	h.report.mu.Lock()
	rep := h.report.report
	h.report.mu.Unlock()
	if rep == nil || rep.Success != 2 {
		t.Fatalf("set 2 report = %+v, want 2 passing tests", rep)
	}

	// Set 3 dialing the original unserved port again must short-circuit in 1
	// snapshot via the DisableAppReadyProbe probeTargetForSet address fallback.
	for _, tc := range h.cases {
		tc.HTTPReq.URL = "http://" + refusing + "/" + tc.Name
	}
	snapsBeforeSet3 := snaps.Load()
	s3, err := h.replayer.RunTestSet(ctx, "test-set-2", "test-run-0", true)
	if err != nil || s3 != models.TestSetStatusInternalErr {
		t.Fatalf("set 3 = (%q, %v), want short-circuited (INTERNAL_ERR, nil)", s3, err)
	}
	if got := snaps.Load() - snapsBeforeSet3; got != 1 {
		t.Fatalf("set 3 performed %d snapshots, want 1 (short-circuit on unserved %s)", got, refusing)
	}

	// Set 4 with an invalid --health-url (non-HTTP scheme) must ignore the
	// invalid URL and still match the address-keyed stall in 1 snapshot.
	h.replayer.config.Test.HealthURL = "ftp://bad-scheme/health"
	snapsBeforeSet4 := snaps.Load()
	s4, err := h.replayer.RunTestSet(ctx, "test-set-3", "test-run-0", true)
	if err != nil || s4 != models.TestSetStatusInternalErr {
		t.Fatalf("set 4 = (%q, %v), want short-circuited (INTERNAL_ERR, nil)", s4, err)
	}
	if got := snaps.Load() - snapsBeforeSet4; got != 1 {
		t.Fatalf("set 4 performed %d snapshots, want 1 (invalid health URL must fall through to address key)", got)
	}
}

// TestRunTestSet_KeepAppAliveMalformedAppReadyProbeAddrFallsBackToSetTarget
// verifies that when test.appReadyProbeAddr has no port (invalid), the gate
// ignores it and gates the set's resolved target; keptAppTargetKey must apply
// the exact same rule so set 1 stalling on an unserved port does not
// short-circuit set 2 dialing a served port.
func TestRunTestSet_KeepAppAliveMalformedAppReadyProbeAddrFallsBackToSetTarget(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")

	h := newPartialRunHarness(t, 2, 0)
	served := strings.TrimPrefix(h.cases[0].HTTPReq.URL, "http://")
	served = served[:strings.Index(served, "/")]
	_, sp, err := net.SplitHostPort(served)
	if err != nil {
		t.Fatalf("split served addr %q: %v", served, err)
	}
	spn, err := strconv.Atoi(sp)
	if err != nil {
		t.Fatalf("parse served port %q: %v", sp, err)
	}

	restore := pkg.SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
			Listens:   []utils.AppListenEndpoint{{Addr: served, Port: spn, NetNS: "ns1"}},
			Ports:     []int{spn},
		}
	})
	t.Cleanup(restore)

	// Malformed appReadyProbeAddr (missing port): gate logs an error and falls
	// back to each set's resolved test target.
	h.replayer.config.Test.AppReadyProbeAddr = "127.0.0.1"

	refusing := net.JoinHostPort("127.0.0.1", strconv.Itoa(testnet.SharedPort(t)))
	for _, tc := range h.cases {
		tc.HTTPReq.URL = "http://" + refusing + "/" + tc.Name
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	h.replayer.isFirstTestSet = true
	s1, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", true)
	if err != nil || s1 != models.TestSetStatusInternalErr {
		t.Fatalf("set 1 = (%q, %v), want (INTERNAL_ERR, nil) on unserved %s", s1, err, refusing)
	}

	for _, tc := range h.cases {
		tc.HTTPReq.URL = "http://" + served + "/" + tc.Name
	}
	h.replayer.isFirstTestSet = false
	s2, err := h.replayer.RunTestSet(ctx, "test-set-1", "test-run-0", true)
	if err != nil || s2 != models.TestSetStatusPassed {
		t.Fatalf("set 2 = (%q, %v), want (PASSED, nil) on served %s with malformed appReadyProbeAddr", s2, err, served)
	}
	h.report.mu.Lock()
	rep := h.report.report
	h.report.mu.Unlock()
	if rep == nil || rep.Success != 2 {
		t.Fatalf("set 2 report = %+v, want 2 passing tests", rep)
	}
}

// TestRunTestSet_KeepAppAliveDisableProbeHealthURLShortCircuitsSecondSet pins
// that when --disable-app-ready-probe and --health-url are both set, a stall
// on --health-url is keyed by "health:<url>" (independent of each set's test
// URL) and short-circuits a second set with an unchanged listen set without
// re-polling the health endpoint.
func TestRunTestSet_KeepAppAliveDisableProbeHealthURLShortCircuitsSecondSet(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")

	h := newPartialRunHarness(t, 1, 0)
	var polls atomic.Int32
	health := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		polls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(health.Close)

	restore := pkg.SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
		}
	})
	t.Cleanup(restore)

	h.replayer.config.Test.DisableAppReadyProbe = true
	h.replayer.config.Test.HealthURL = health.URL + "/health"
	h.replayer.config.Test.HealthPollTimeout = 100 * time.Millisecond

	// Point set 1 and set 2 at distinct addresses so falling through to
	// probeTargetForSet would produce different "addr:" keys and fail to
	// short-circuit set 2.
	refusing1 := net.JoinHostPort("127.0.0.1", strconv.Itoa(testnet.SharedPort(t)))
	refusing2 := net.JoinHostPort("127.0.0.1", strconv.Itoa(testnet.SharedPort(t)))
	h.cases[0].HTTPReq.URL = "http://" + refusing1 + "/s1"

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	h.replayer.isFirstTestSet = true
	s1, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", true)
	if err != nil || s1 != models.TestSetStatusInternalErr {
		t.Fatalf("set 1 = (%q, %v), want (INTERNAL_ERR, nil)", s1, err)
	}
	pollsAfterSet1 := polls.Load()
	if pollsAfterSet1 == 0 {
		t.Fatal("expected set 1 to poll --health-url before stalling")
	}

	h.cases[0].HTTPReq.URL = "http://" + refusing2 + "/s2"
	h.replayer.isFirstTestSet = false
	s2, err := h.replayer.RunTestSet(ctx, "test-set-1", "test-run-0", true)
	if err != nil || s2 != models.TestSetStatusInternalErr {
		t.Fatalf("set 2 = (%q, %v), want short-circuited (INTERNAL_ERR, nil)", s2, err)
	}
	if got := polls.Load(); got != pollsAfterSet1 {
		t.Fatalf("set 2 polled --health-url %d extra times; expected short-circuit via health:<url> key", got-pollsAfterSet1)
	}
}

// TestRunTestSet_KeepAppAliveHealthURLNoProbeTargetShortCircuitsSecondSet
// verifies that when probing is enabled, --health-url is configured, and the
// set has no resolvable test probe target, both the readiness gate and the
// kept-alive stall key fall back to the health URL's host:port so set 2
// short-circuits in one snapshot when the listen set is unchanged.
func TestRunTestSet_KeepAppAliveHealthURLNoProbeTargetShortCircuitsSecondSet(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")

	h := newPartialRunHarness(t, 1, 0)
	h.cases[0].HTTPReq.URL = ""
	refusing := net.JoinHostPort("127.0.0.1", strconv.Itoa(testnet.SharedPort(t)))
	h.replayer.config.Test.HealthURL = "http://" + refusing + "/health"
	h.replayer.config.Test.HealthPollTimeout = 100 * time.Millisecond

	var snaps atomic.Int64
	restore := pkg.SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
		snaps.Add(1)
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
		}
	})
	t.Cleanup(restore)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	h.replayer.isFirstTestSet = true
	s1, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", true)
	if err != nil || s1 != models.TestSetStatusInternalErr {
		t.Fatalf("set 1 = (%q, %v), want (INTERNAL_ERR, nil)", s1, err)
	}
	snapsAfterSet1 := snaps.Load()

	h.replayer.isFirstTestSet = false
	s2, err := h.replayer.RunTestSet(ctx, "test-set-1", "test-run-0", true)
	if err != nil || s2 != models.TestSetStatusInternalErr {
		t.Fatalf("set 2 = (%q, %v), want short-circuited (INTERNAL_ERR, nil)", s2, err)
	}
	if got := snaps.Load() - snapsAfterSet1; got != 1 {
		t.Fatalf("set 2 performed %d snapshots, want 1 (health-url fallback key)", got)
	}
}

type countingPortReachInstr struct {
	*prInstr
	reachCalls atomic.Int64
}

func (c *countingPortReachInstr) UnreachableAppPort(context.Context, string, uint16, uint16) string {
	c.reachCalls.Add(1)
	return ""
}

// TestRunTestSet_KeepAppAliveUnstalledSkipsExtraProbeTarget verifies that
// switch-off --keep-app-alive sets with no recorded stall avoid redundant
// probeTargetForSet / AppPortReachability lookups on both ready first sets
// and warm post-first sets (protecting Docker runs from extra container
// inspection overhead).
func TestRunTestSet_KeepAppAliveUnstalledSkipsExtraProbeTarget(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")

	h := newPartialRunHarness(t, 1, 0)
	reachInstr := &countingPortReachInstr{prInstr: h.instr}
	h.replayer.instrumentation = reachInstr

	restore := pkg.SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
		return utils.AppTreeState{Supported: false}
	})
	t.Cleanup(restore)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	h.replayer.isFirstTestSet = true
	s1, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", true)
	if err != nil || s1 != models.TestSetStatusPassed {
		t.Fatalf("set 1 = (%q, %v), want (PASSED, nil)", s1, err)
	}
	// appReady probes once on set 1; the ready-delete path must not call
	// keptAppTargetKey when keptAppStalls is empty.
	callsAfterSet1 := reachInstr.reachCalls.Load()
	if callsAfterSet1 != 1 {
		t.Fatalf("set 1 UnreachableAppPort calls = %d, want 1 (no extra keptAppTargetKey lookup)", callsAfterSet1)
	}

	h.replayer.isFirstTestSet = false
	s2, err := h.replayer.RunTestSet(ctx, "test-set-1", "test-run-0", true)
	if err != nil || s2 != models.TestSetStatusPassed {
		t.Fatalf("set 2 = (%q, %v), want (PASSED, nil)", s2, err)
	}
	if got := reachInstr.reachCalls.Load(); got != callsAfterSet1 {
		t.Fatalf("warm set 2 made %d extra UnreachableAppPort calls, want 0 when keptAppStalls is empty", got-callsAfterSet1)
	}
}

// TestHttpHealthPoll_BadIPv6RedirectRedactsToken verifies that a 302 redirect
// whose Location contains a malformed IPv6 literal with a query token (in both
// lowercase and uppercase schemes) is redacted end-to-end through
// httpHealthPoll and waitForAppReadyReason without splitting at ']'.
func TestHttpHealthPoll_BadIPv6RedirectRedactsToken(t *testing.T) {
	for _, tc := range []struct {
		name     string
		location string
		secret   string
	}{
		{
			name:     "lowercase_ipv6_redirect",
			location: "http://[::1%zz]/sso?token=SECRETR_IPV6_TOKEN_987",
			secret:   "SECRETR_IPV6_TOKEN_987",
		},
		{
			name:     "uppercase_ipv6_redirect",
			location: "HTTP://[::1%zz]/sso?token=SECRETR_UPPER_IPV6_777",
			secret:   "SECRETR_UPPER_IPV6_777",
		},
		{
			name:     "quoted_ipv6_redirect_with_space",
			location: "http://[::1%zz]/sso?a=1 token=SECRET_AFTER_SPACE_555",
			secret:   "SECRET_AFTER_SPACE_555",
		},
		{
			name:     "escaped_quote_inside_location",
			location: `http://[::1%zz]/a"b?token=SECRET_ESC_777`,
			secret:   "SECRET_ESC_777",
		},
		{
			name:     "relative_bad_path_escape",
			location: "/sso%zz?token=SECRET_REL_PATH_999",
			secret:   "SECRET_REL_PATH_999",
		},
		{
			name:     "proto_relative_bad_path_escape",
			location: "//secret-sso.corp.example/sso%zz?token=SECRET_PR_PATH_888",
			secret:   "SECRET_PR_PATH_888",
		},
		{
			name:     "bare_relative_bad_escape",
			location: "sso%zz?token=SECRET_BARE_REL_555",
			secret:   "SECRET_BARE_REL_555",
		},
		{
			name:     "bare_relative_no_query_bad_escape",
			location: "SECRET_BARE_TENANT_4242%zz",
			secret:   "SECRET_BARE_TENANT_4242",
		},
		{
			name:     "ftp_scheme_bad_escape",
			location: "ftp://[::1%zz]/sso?token=SECRET_FTP_666",
			secret:   "SECRET_FTP_666",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", tc.location)
				w.WriteHeader(http.StatusFound)
			}))
			t.Cleanup(srv.Close)

			ok, detail := httpHealthPoll(context.Background(), srv.URL+"/health")
			if ok {
				t.Fatal("expected malformed IPv6 redirect to fail health poll")
			}
			if detail == "" {
				t.Fatal("expected non-empty error detail from malformed redirect")
			}
			if strings.Contains(detail, tc.secret) {
				t.Fatalf("httpHealthPoll detail leaked redirect query token %q: %q", tc.secret, detail)
			}
			if strings.Contains(detail, "secret-sso.corp.example") {
				t.Fatalf("httpHealthPoll detail leaked protocol-relative redirect host: %q", detail)
			}
			if detail != "redirect failed" {
				t.Fatalf("httpHealthPoll detail = %q, want %q", detail, "redirect failed")
			}

			// End-to-end through waitForAppReadyReason with the server's bound
			// port reported in Listens so describeObservedListens actually
			// includes "(last probe: ...)" in both the stall reason and logs.
			boundAddr := srv.Listener.Addr().String()
			boundPort := srv.Listener.Addr().(*net.TCPAddr).Port
			restore := pkg.SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
				return utils.AppTreeState{
					Supported: true,
					Alive:     true,
					Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
					Listens:   []utils.AppListenEndpoint{{Addr: boundAddr, Port: boundPort, NetNS: "ns1"}},
					Ports:     []int{boundPort},
				}
			})
			t.Cleanup(restore)

			cfg := &config.Config{}
			cfg.Test.HealthURL = srv.URL + "/health"
			cfg.Test.DisableAppReadyProbe = true
			cfg.Test.HealthPollTimeout = 100 * time.Millisecond

			core, logs := observer.New(zapcore.DebugLevel)
			ctx := models.WithLogKeySession(pkg.EndsWithApp(context.Background()), models.NewLogKeySession())
			ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()

			ready, why := waitForAppReadyReason(ctx, zap.New(core), cfg, httpProbeTarget{})
			if ready || why == "" {
				t.Fatalf("waitForAppReadyReason = (%v, %q), want stall with non-empty reason", ready, why)
			}
			if !strings.Contains(why, "last probe:") {
				t.Fatalf("expected stall reason to include last probe detail when port is listening: %q", why)
			}
			if strings.Contains(why, tc.secret) {
				t.Fatalf("stall reason leaked IPv6 redirect query token %q: %q", tc.secret, why)
			}
			for _, e := range logs.All() {
				if strings.Contains(e.Message, tc.secret) {
					t.Fatalf("log message leaked IPv6 redirect token %q: %q", tc.secret, e.Message)
				}
				for _, f := range e.Context {
					if strings.Contains(f.String, tc.secret) {
						t.Fatalf("log field %s leaked IPv6 redirect token %q: %q", f.Key, tc.secret, f.String)
					}
					if er, isErr := f.Interface.(error); isErr && strings.Contains(er.Error(), tc.secret) {
						t.Fatalf("log error field %s leaked IPv6 redirect token %q: %q", f.Key, tc.secret, er.Error())
					}
				}
			}
		})
	}

}

type stubTimeoutNetErr struct {
	msg     string
	timeout bool
}

func (e stubTimeoutNetErr) Error() string   { return e.msg }
func (e stubTimeoutNetErr) Timeout() bool   { return e.timeout }
func (e stubTimeoutNetErr) Temporary() bool { return false }

// TestFormatHealthPollError_TypedClassificationAndZeroLeak verifies that
// formatHealthPollError classifies Go's typed error hierarchy into fixed
// diagnostic strings and never interpolates raw error text, URLs, credentials,
// Location headers, hostnames, or certificate fields.
func TestFormatHealthPollError_TypedClassificationAndZeroLeak(t *testing.T) {
	const canary = "SECRET_CANARY_TOKEN_98765"
	const secretHost = "secret-tenant.internal.example"

	if got := formatHealthPollError(nil); got != "" {
		t.Fatalf("formatHealthPollError(nil) = %q, want empty", got)
	}

	wrapURL := func(inner error) error {
		return &url.Error{
			Op:  "Get",
			URL: "https://user:pw@" + secretHost + "/health?token=" + canary + "#frag",
			Err: inner,
		}
	}

	cases := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "context_canceled",
			err:  wrapURL(context.Canceled),
			want: "request canceled",
		},
		{
			name: "context_deadline",
			err:  wrapURL(context.DeadlineExceeded),
			want: "request timed out",
		},
		{
			name: "x509_unknown_authority",
			err:  wrapURL(x509.UnknownAuthorityError{Cert: &x509.Certificate{Subject: pkix.Name{CommonName: secretHost}}}),
			want: "TLS certificate signed by unknown authority",
		},
		{
			name: "x509_hostname_mismatch",
			err: wrapURL(x509.HostnameError{
				Certificate: &x509.Certificate{
					Subject:  pkix.Name{CommonName: secretHost},
					DNSNames: []string{"alt." + secretHost},
				},
				Host: secretHost,
			}),
			want: "TLS certificate does not match host",
		},
		{
			name: "x509_certificate_invalid",
			err:  wrapURL(x509.CertificateInvalidError{Cert: &x509.Certificate{Subject: pkix.Name{CommonName: secretHost}}, Reason: x509.Expired}),
			want: "TLS certificate is invalid",
		},
		{
			name: "x509_system_roots",
			err:  wrapURL(x509.SystemRootsError{}),
			want: "TLS system root certificates unavailable",
		},
		{
			name: "tls_cert_verification_fallback",
			err:  wrapURL(&tls.CertificateVerificationError{Err: errors.New("verify " + canary)}),
			want: "TLS certificate verification failed",
		},
		{
			name: "tls_record_header_http",
			err:  wrapURL(tls.RecordHeaderError{Msg: "bad " + canary, RecordHeader: [5]byte{'H', 'T', 'T', 'P', '/'}}),
			want: "TLS handshake failed (HTTP response to HTTPS client)",
		},
		{
			name: "tls_record_header_other",
			err:  wrapURL(tls.RecordHeaderError{Msg: "bad " + canary, RecordHeader: [5]byte{'S', 'S', 'H', '-', '2'}}),
			want: "TLS handshake failed (server did not speak TLS)",
		},
		{
			name: "tls_alert_error",
			err:  wrapURL(tls.AlertError(40)),
			want: "TLS handshake alert",
		},
		{
			name: "dns_not_found",
			err:  wrapURL(&net.DNSError{Name: secretHost, Err: "no such host " + canary, IsNotFound: true}),
			want: "DNS lookup failed (host not found)",
		},
		{
			name: "dns_timeout",
			err:  wrapURL(&net.DNSError{Name: secretHost, Err: "i/o timeout " + canary, IsTimeout: true}),
			want: "DNS lookup timed out",
		},
		{
			name: "dns_other",
			err:  wrapURL(&net.DNSError{Name: secretHost, Err: "server misbehaving " + canary}),
			want: "DNS lookup failed",
		},
		{
			name: "net_error_timeout",
			err:  wrapURL(&net.OpError{Op: "read", Net: "tcp", Err: stubTimeoutNetErr{msg: canary, timeout: true}}),
			want: "request timed out",
		},
		{
			name: "errno_conn_refused",
			err:  wrapURL(&net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}),
			want: "connection refused",
		},
		{
			name: "errno_conn_reset",
			err:  wrapURL(&net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}),
			want: "connection reset by peer",
		},
		{
			name: "errno_host_unreach",
			err:  wrapURL(&net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.EHOSTUNREACH)}),
			want: "no route to host",
		},
		{
			name: "errno_net_unreach",
			err:  wrapURL(&net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ENETUNREACH)}),
			want: "network is unreachable",
		},
		{
			name: "errno_conn_aborted",
			err:  wrapURL(&net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNABORTED)}),
			want: "connection aborted",
		},
		{
			name: "errno_epipe",
			err:  wrapURL(&net.OpError{Op: "write", Net: "tcp", Err: os.NewSyscallError("write", syscall.EPIPE)}),
			want: "broken pipe",
		},
		{
			name: "io_eof",
			err:  wrapURL(io.EOF),
			want: "connection closed before response",
		},
		{
			name: "io_unexpected_eof",
			err:  wrapURL(io.ErrUnexpectedEOF),
			want: "connection closed before response",
		},
		{
			name: "http_no_location",
			err:  wrapURL(http.ErrNoLocation),
			want: "redirect missing Location header",
		},
		{
			name: "net_op_dial",
			err:  wrapURL(&net.OpError{Op: "dial", Net: "tcp", Err: errors.New(canary)}),
			want: "network dial failed",
		},
		{
			name: "net_op_read",
			err:  wrapURL(&net.OpError{Op: "read", Net: "tcp", Err: errors.New(canary)}),
			want: "network read failed",
		},
		{
			name: "net_op_write",
			err:  wrapURL(&net.OpError{Op: "write", Net: "tcp", Err: errors.New(canary)}),
			want: "network write failed",
		},
		{
			name: "net_op_connect",
			err:  wrapURL(&net.OpError{Op: "connect", Net: "tcp", Err: errors.New(canary)}),
			want: "network connect failed",
		},
		{
			name: "net_op_untrusted_op",
			err:  wrapURL(&net.OpError{Op: "op-" + canary, Net: "tcp", Err: errors.New(canary)}),
			want: "network error",
		},
		{
			name: "nested_url_error_redirect",
			err:  wrapURL(fmt.Errorf("failed to parse Location header %q: %w", "/secret?token="+canary, &url.Error{Op: "parse", URL: "/secret?token=" + canary, Err: errors.New("invalid escape")})),
			want: "redirect failed",
		},
		{
			name: "opaque_redirect_and_escaped_quotes",
			err:  wrapURL(errors.New(`proxy error: "failed to parse Location header \"/` + secretHost + `?token=` + canary + `\""`)),
			want: "health request failed",
		},
		{
			name: "opaque_raw_quotes_and_delims",
			err:  errors.New(`err "http://` + secretHost + `/ok" '` + `?'token=` + canary + ` /` + secretHost + `/private`),
			want: "health request failed",
		},
		{
			name: "opaque_invalid_escape_and_newline",
			err:  errors.New("err \"\\z\\x3ftoken=" + canary + "\n/" + secretHost + "\""),
			want: "health request failed",
		},
		{
			name: "opaque_backtick_url",
			err:  errors.New("see https://user:pw@" + secretHost + "/a`?token=" + canary),
			want: "health request failed",
		},
		{
			name: "url_error_nil_inner",
			err:  &url.Error{Op: "Get", URL: "https://user:pw@" + secretHost + "/p?token=" + canary, Err: nil},
			want: "health request failed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := formatHealthPollError(tc.err)
			if got != tc.want {
				t.Fatalf("formatHealthPollError = %q, want %q", got, tc.want)
			}
			for _, forbidden := range []string{canary, secretHost, "user:pw", "token="} {
				if strings.Contains(got, forbidden) {
					t.Fatalf("formatHealthPollError leaked %q in %q", forbidden, got)
				}
			}
		})
	}

	ok, detail := httpHealthPoll(context.Background(), "://user:pw@"+secretHost+"/health?token="+canary)
	if ok || detail != "invalid health URL" {
		t.Fatalf("httpHealthPoll(invalid URL) = (%v, %q), want (false, %q)", ok, detail, "invalid health URL")
	}
}

func TestParseAppReadyProbeAddrNormalization(t *testing.T) {
	h, p, ok, err := parseAppReadyProbeAddr(":8080")
	if !ok || err != nil || h != "127.0.0.1" || p != "8080" {
		t.Fatalf("parseAppReadyProbeAddr(:8080) = (%q, %q, %v, %v), want (127.0.0.1, 8080, true, nil)", h, p, ok, err)
	}
	if _, _, ok, _ := parseAppReadyProbeAddr("127.0.0.1"); ok {
		t.Fatal("parseAppReadyProbeAddr(127.0.0.1) should reject missing port")
	}
	if _, _, ok, _ := parseAppReadyProbeAddr("127.0.0.1:"); ok {
		t.Fatal("parseAppReadyProbeAddr(127.0.0.1:) should reject empty port")
	}
}

// TestWaitForAppReadyReason_HealthDetailRedactsQueryTokenAndMasksHost verifies
// that when --health-url fails with a transport error (e.g. https:// against
// a plain-HTTP server), query parameters such as ?access_token=SECRET123 must
// never appear in the report stall reason or any log message/field.
func TestWaitForAppReadyReason_HealthDetailRedactsQueryTokenAndMasksHost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	addr := strings.TrimPrefix(srv.URL, "http://")
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("split %q: %v", addr, err)
	}
	port, _ := strconv.Atoi(portStr)

	restore := pkg.SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
			Listens:   []utils.AppListenEndpoint{{Addr: addr, Port: port, NetNS: "ns1"}},
			Ports:     []int{port},
		}
	})
	t.Cleanup(restore)

	const secret = "SECRET_HEALTH_TOKEN_123"
	cfg := &config.Config{}
	cfg.Test.HealthURL = "https://" + addr + "/health?access_token=" + secret
	cfg.Test.DisableAppReadyProbe = true
	cfg.Test.HealthPollTimeout = 200 * time.Millisecond

	core, logs := observer.New(zapcore.InfoLevel)
	ctx := models.WithLogKeySession(pkg.EndsWithApp(context.Background()), models.NewLogKeySession())
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	ok, why := waitForAppReadyReason(ctx, zap.New(core), cfg, httpProbeTarget{})
	if ok {
		t.Fatal("expected stall on https health probe against plain-HTTP server")
	}
	if why == "" {
		t.Fatal("expected non-empty stall reason")
	}
	if strings.Contains(why, secret) {
		t.Fatalf("stall reason leaked query token %q: %q", secret, why)
	}
	if !strings.Contains(why, "HTTP response to HTTPS client") {
		t.Errorf("stall reason should preserve diagnostic transport cause without URL: %q", why)
	}
	for _, e := range logs.All() {
		if strings.Contains(e.Message, secret) {
			t.Fatalf("log message leaked query token %q (level %s): %q", secret, e.Level, e.Message)
		}
		for _, f := range e.Context {
			if strings.Contains(f.String, secret) {
				t.Fatalf("log field %s leaked query token %q: %q", f.Key, secret, f.String)
			}
			if er, isErr := f.Interface.(error); isErr && strings.Contains(er.Error(), secret) {
				t.Fatalf("log error field %s leaked query token %q: %q", f.Key, secret, er.Error())
			}
		}
	}

	// Also verify formatHealthPollError never leaks credentials, host, or query
	// from an opaque transport error embedding a raw URL.
	formatted := formatHealthPollError(errors.New(`redirect failed at https://user:pass@secret.corp.internal:8443/health?token=` + secret + `#frag: tls error`))
	if formatted != "health request failed" {
		t.Fatalf("formatHealthPollError(opaque) = %q, want %q", formatted, "health request failed")
	}
	if strings.Contains(formatted, secret) || strings.Contains(formatted, "user:pass") || strings.Contains(formatted, "secret.corp.internal") {
		t.Fatalf("formatHealthPollError leaked secret/userinfo/host: %q", formatted)
	}
}

// TestHealthPollRedirectToSecretHostMasksHostnameInLogs verifies that when
// --health-url redirects 302 to a different hostname that fails DNS lookup,
// neither waitForAppReadyWithHosts's ERROR log nor RunTestSet's not-judged
// ERROR log leaks the redirected hostname or its query token.
func TestHealthPollRedirectToSecretHostMasksHostnameInLogs(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")

	const canaryHost = "app-" + logleak.Canary + ".invalid"
	const secretTok = "TOK_" + logleak.Canary
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://"+canaryHost+":9999/sso?token="+secretTok)
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(srv.Close)

	boundAddr := srv.Listener.Addr().String()
	boundPort := srv.Listener.Addr().(*net.TCPAddr).Port
	restore := pkg.SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
			Listens:   []utils.AppListenEndpoint{{Addr: boundAddr, Port: boundPort, NetNS: "ns1"}},
			Ports:     []int{boundPort},
		}
	})
	t.Cleanup(restore)

	h := newPartialRunHarness(t, 1, 0)
	logger, logs := logleak.Observe()
	h.replayer.logger = logger
	h.replayer.config.Test.HealthURL = srv.URL + "/health"
	h.replayer.config.Test.DisableAppReadyProbe = true
	h.replayer.config.Test.HealthPollTimeout = 100 * time.Millisecond

	ctx := models.WithLogKeySession(context.Background(), models.NewLogKeySession())
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	status, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", false)
	if err != nil {
		t.Fatalf("unexpected RunTestSet error: %v", err)
	}
	if status != models.TestSetStatusInternalErr {
		t.Fatalf("status = %q, want INTERNAL_ERR", status)
	}
	logleak.Check(t, logs, logleak.Canary, "health-url redirect to canary host")
}

// TestSayNoAnswer_AppStallErrorMasksHostname verifies that sayNoAnswer logs
// *pkg.AppStallError through LogReason rather than leaking the raw hostname.
func TestSayNoAnswer_AppStallErrorMasksHostname(t *testing.T) {
	const canaryHost = "app-" + logleak.Canary + ".corp.example"
	ctx := models.WithLogKeySession(context.Background(), models.NewLogKeySession())
	stallErr := &pkg.AppStallError{
		Reason:    "application stalled without accepting a connection on " + canaryHost + ":8080",
		LogReason: "application stalled without accepting a connection on " + models.HostLogName(ctx, canaryHost+":8080"),
		Waited:    canaryHost + ":8080",
	}
	logger, logs := logleak.Observe()
	sayNoAnswer(ctx, logger, "test-1", stallErr, "failed to simulate request")
	logleak.Check(t, logs, logleak.Canary, "sayNoAnswer AppStallError")
}

type streamingStallHooks struct {
	prHooks
	calls    atomic.Int32
	stallErr *pkg.AppStallError
}

func (s *streamingStallHooks) SimulateRequest(ctx context.Context, tc *models.TestCase, testSetID string) (interface{}, error) {
	s.calls.Add(1)
	if pkg.IsHTTPStreamingTestCase(tc) {
		if s.stallErr != nil {
			return nil, s.stallErr
		}
		return nil, &pkg.AppStallError{
			Reason:    "application stalled without accepting a connection on 127.0.0.1:49999 (no new listening socket across 2 checks / 500ms); the launched process tree is listening on port(s) 8081, not on 49999",
			LogReason: "application stalled without accepting a connection on 127.0.0.1:49999 (no new listening socket across 2 checks / 500ms); the launched process tree is listening on port(s) 8081, not on 49999",
			Waited:    "127.0.0.1:49999",
		}
	}
	return s.prHooks.SimulateRequest(ctx, tc, testSetID)
}

// TestRunTestSet_Phase2StreamingStallStopsAfterFirstTest verifies that the
// deferred streaming loop (Phase 2) stops immediately on *pkg.AppStallError:
// ending INTERNAL_ERR (not judged, with Waited hostname masked in logs) when
// zero prior tests ran, and breaking after recording the stalled streaming
// test when earlier tests ran (including when an earlier test was OBSOLETE).
func TestRunTestSet_Phase2StreamingStallStopsAfterFirstTest(t *testing.T) {
	t.Run("zero_prior_tests_marks_internal_err_and_masks_waited_host", func(t *testing.T) {
		const canaryHost = "stream-" + logleak.Canary + ".corp.example"
		h := newPartialRunHarness(t, 3, 0)
		logger, logs := logleak.Observe()
		h.replayer.logger = logger
		for _, tc := range h.cases {
			tc.HTTPResp.Header = map[string]string{"Content-Type": "text/event-stream"}
			tc.HTTPResp.Body = "data: hello\n\n"
		}
		h.replayer.config.Test.DisableAppReadyProbe = true
		hooks := &streamingStallHooks{
			stallErr: &pkg.AppStallError{
				Reason:    "application stalled without accepting a connection on " + canaryHost + ":49999 (no new listening socket across 2 checks / 500ms)",
				LogReason: "application stalled without accepting a connection on masked:49999",
				Waited:    canaryHost + ":49999",
			},
		}
		h.replayer.hookImpl = hooks

		ctx := models.WithLogKeySession(context.Background(), models.NewLogKeySession())
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		status, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", false)
		if err != nil {
			t.Fatalf("unexpected RunTestSet error: %v", err)
		}
		if status != models.TestSetStatusInternalErr {
			t.Fatalf("status = %q, want INTERNAL_ERR", status)
		}
		if got := hooks.calls.Load(); got != 1 {
			t.Fatalf("Phase 2 streaming called SimulateRequest %d times across 3 streaming tests, want 1", got)
		}
		if !h.replayer.notJudged("test-set-0") {
			t.Fatal("expected test-set-0 to be marked notJudged after streaming test 1 stall")
		}
		logleak.Check(t, logs, logleak.Canary, "Phase 2 streaming stall not-judged log")
	})

	t.Run("after_prior_obsolete_test_fails_not_internal_err", func(t *testing.T) {
		h := newPartialRunHarness(t, 3, 0)
		pinWindows(h)
		h.mappings.exists = true
		h.mappings.onDisk = map[string][]models.MockEntry{
			"test-1": mongoEntries("own-1", "own-1b"),
			"test-2": mongoEntries("own-2"),
			"test-3": mongoEntries("own-3"),
		}
		for _, tc := range h.cases[1:] {
			tc.HTTPResp.Header = map[string]string{"Content-Type": "text/event-stream"}
			tc.HTTPResp.Body = "data: hello\n\n"
		}
		baseHooks := prHooks{
			consumedFor: consumedByWindow(h, map[string][]models.MockState{
				"test-1": {mongoAt("own-1", 1050)},
			}),
			wrongBody: map[string]bool{"test-1": true},
		}
		hooks := &streamingStallHooks{prHooks: baseHooks}
		h.replayer.hookImpl = hooks
		h.replayer.config.Test.DisableAppReadyProbe = true

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		status, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", false)
		if err != nil {
			t.Fatalf("unexpected RunTestSet error: %v", err)
		}
		if status != models.TestSetStatusFailed {
			t.Fatalf("status = %q, want FAILED (test-1 already scored OBSOLETE)", status)
		}
		if got := hooks.calls.Load(); got != 2 {
			t.Fatalf("SimulateRequest called %d times across 3 tests, want 2 (must stop after test-2 stall)", got)
		}
		h.report.mu.Lock()
		rep := h.report.report
		h.report.mu.Unlock()
		if rep == nil || rep.Obsolete != 1 || rep.Failure != 1 {
			t.Fatalf("report = %+v, want Obsolete=1 Failure=1", rep)
		}
	})

	t.Run("after_prior_test_breaks_early", func(t *testing.T) {
		h := newPartialRunHarness(t, 4, 0)
		// test-1 runs in Phase 1 and passes; tests 2..4 are deferred to Phase 2.
		for _, tc := range h.cases[1:] {
			tc.HTTPResp.Header = map[string]string{"Content-Type": "text/event-stream"}
			tc.HTTPResp.Body = "data: hello\n\n"
		}
		h.replayer.config.Test.DisableAppReadyProbe = true
		hooks := &streamingStallHooks{}
		h.replayer.hookImpl = hooks

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		status, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", false)
		if err != nil {
			t.Fatalf("unexpected RunTestSet error: %v", err)
		}
		if status != models.TestSetStatusFailed {
			t.Fatalf("status = %q, want FAILED", status)
		}
		// 1 Phase 1 call + 1 Phase 2 stall call = 2 total (not 4).
		if got := hooks.calls.Load(); got != 2 {
			t.Fatalf("SimulateRequest called %d times (1 Phase 1 + 3 streaming), want 2", got)
		}
		h.report.mu.Lock()
		rep := h.report.report
		h.report.mu.Unlock()
		if rep == nil || rep.Success != 1 || rep.Failure != 1 {
			t.Fatalf("report = %+v, want Success=1 Failure=1", rep)
		}
	})
}

// TestHealthPollRedirectToMismatchedTLSCertMasksCertNamesInLogs verifies that
// when --health-url redirects to HTTPS whose trusted-CA certificate lists a
// different DNSName/CommonName (triggering x509.HostnameError), neither
// waitForAppReadyWithHosts nor RunTestSet's not-judged ERROR log leaks the
// certificate's DNSName or CommonName.
func TestHealthPollRedirectToMismatchedTLSCertMasksCertNamesInLogs(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")

	const sanPrimary = "san1-" + logleak.Canary + ".corp.example"
	const sanWildcard = "*.san2-" + logleak.Canary + ".corp.example"
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "benign-cn.example"},
		DNSNames:     []string{sanPrimary, sanWildcard},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create leaf cert: %v", err)
	}

	tlsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	tlsSrv.TLS = &tls.Config{
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{leafDER},
			PrivateKey:  leafKey,
		}},
	}
	tlsSrv.StartTLS()
	t.Cleanup(tlsSrv.Close)

	tlsPort := tlsSrv.Listener.Addr().(*net.TCPAddr).Port
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "https://localhost:"+strconv.Itoa(tlsPort)+"/health")
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(srv.Close)

	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	origClient := healthClient
	tr := newHealthClient().Transport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	healthClient = &http.Client{Transport: tr}
	t.Cleanup(func() {
		healthClient.CloseIdleConnections()
		healthClient = origClient
	})

	boundAddr := srv.Listener.Addr().String()
	boundPort := srv.Listener.Addr().(*net.TCPAddr).Port
	restore := pkg.SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
			Listens:   []utils.AppListenEndpoint{{Addr: boundAddr, Port: boundPort, NetNS: "ns1"}},
			Ports:     []int{boundPort},
		}
	})
	t.Cleanup(restore)

	h := newPartialRunHarness(t, 1, 0)
	logger, logs := logleak.Observe()
	h.replayer.logger = logger
	h.replayer.config.Test.HealthURL = srv.URL + "/health"
	h.replayer.config.Test.DisableAppReadyProbe = true
	h.replayer.config.Test.HealthPollTimeout = 100 * time.Millisecond

	ctx := models.WithLogKeySession(context.Background(), models.NewLogKeySession())
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	status, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", false)
	if err != nil {
		t.Fatalf("unexpected RunTestSet error: %v", err)
	}
	if status != models.TestSetStatusInternalErr {
		t.Fatalf("status = %q, want INTERNAL_ERR", status)
	}
	h.report.mu.Lock()
	rep := h.report.report
	h.report.mu.Unlock()
	if rep == nil || !strings.Contains(rep.FailureReason, "certificate is valid for") {
		t.Fatalf("expected x509.HostnameError detail in report reason, got %+v", rep)
	}
	logleak.Check(t, logs, logleak.Canary, "health-url redirect to mismatched TLS cert")
}

type obsoleteThenStallHooks struct {
	prHooks
	calls atomic.Int32
}

func (o *obsoleteThenStallHooks) SimulateRequest(ctx context.Context, tc *models.TestCase, testSetID string) (interface{}, error) {
	o.calls.Add(1)
	if tc.Name == "test-2" {
		return nil, &pkg.AppStallError{
			Reason:    "application stalled without accepting a connection on 127.0.0.1:49999 (no new listening socket across 2 checks / 500ms); the launched process tree is listening on port(s) 8081, not on 49999",
			LogReason: "application stalled without accepting a connection on 127.0.0.1:49999 (no new listening socket across 2 checks / 500ms); the launched process tree is listening on port(s) 8081, not on 49999",
			Waited:    "127.0.0.1:49999",
		}
	}
	return o.prHooks.SimulateRequest(ctx, tc, testSetID)
}

// TestRunTestSet_Phase1ObsoleteThenAppStallFailsNotInternalErr verifies that
// when test-1 is already scored OBSOLETE in Phase 1 and test-2 returns
// *pkg.AppStallError, the set ends FAILED (recording test-2's failure and
// stopping before test-3) rather than treating the set as 0-prior-tests
// INTERNAL_ERR.
func TestRunTestSet_Phase1ObsoleteThenAppStallFailsNotInternalErr(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")

	h := newPartialRunHarness(t, 3, 0)
	pinWindows(h)
	h.mappings.exists = true
	h.mappings.onDisk = map[string][]models.MockEntry{
		"test-1": mongoEntries("own-1", "own-1b"),
		"test-2": mongoEntries("own-2"),
		"test-3": mongoEntries("own-3"),
	}
	baseHooks := prHooks{
		consumedFor: consumedByWindow(h, map[string][]models.MockState{
			"test-1": {mongoAt("own-1", 1050)},
		}),
		wrongBody: map[string]bool{"test-1": true},
	}
	hooks := &obsoleteThenStallHooks{prHooks: baseHooks}
	h.replayer.hookImpl = hooks
	h.replayer.config.Test.DisableAppReadyProbe = true

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	status, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", false)
	if err != nil {
		t.Fatalf("unexpected RunTestSet error: %v", err)
	}
	if status != models.TestSetStatusFailed {
		t.Fatalf("status = %q, want FAILED (test-1 already scored OBSOLETE)", status)
	}
	if got := hooks.calls.Load(); got != 2 {
		t.Fatalf("SimulateRequest called %d times across 3 tests, want 2 (must stop after test-2 stall)", got)
	}
	h.report.mu.Lock()
	rep := h.report.report
	h.report.mu.Unlock()
	if rep == nil || rep.Obsolete != 1 || rep.Failure != 1 {
		t.Fatalf("report = %+v, want Obsolete=1 Failure=1", rep)
	}
}

type phase1FirstStallHooks struct {
	prHooks
	stallErr *pkg.AppStallError
}

func (p *phase1FirstStallHooks) SimulateRequest(context.Context, *models.TestCase, string) (interface{}, error) {
	return nil, p.stallErr
}

// TestRunTestSet_Phase1AppStallMasksWaitedHostInNotJudgedLog verifies that
// when test-1 in Phase 1 stalls with *pkg.AppStallError carrying a hostname in
// Waited, RunTestSet's not-judged ERROR log masks that hostname.
func TestRunTestSet_Phase1AppStallMasksWaitedHostInNotJudgedLog(t *testing.T) {
	const canaryHost = "phase1-" + logleak.Canary + ".corp.example"
	h := newPartialRunHarness(t, 2, 0)
	logger, logs := logleak.Observe()
	h.replayer.logger = logger
	h.replayer.config.Test.DisableAppReadyProbe = true
	h.replayer.hookImpl = &phase1FirstStallHooks{
		stallErr: &pkg.AppStallError{
			Reason:    "application stalled without accepting a connection on " + canaryHost + ":49999 (no new listening socket across 2 checks / 500ms)",
			LogReason: "application stalled without accepting a connection on masked:49999",
			Waited:    canaryHost + ":49999",
		},
	}

	ctx := models.WithLogKeySession(context.Background(), models.NewLogKeySession())
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	status, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", false)
	if err != nil {
		t.Fatalf("unexpected RunTestSet error: %v", err)
	}
	if status != models.TestSetStatusInternalErr {
		t.Fatalf("status = %q, want INTERNAL_ERR", status)
	}
	logleak.Check(t, logs, logleak.Canary, "Phase 1 stall not-judged log")
}
