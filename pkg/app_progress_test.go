package pkg

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/internal/logleak"
	"go.keploy.io/server/v3/internal/testnet"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// TestAppProgressWatch_TenMinuteSlowBootNeverCutsOff proves (with a fake
// snapshot progression) that a slow-starting app making CPU or process-tree
// progress for over 10 minutes (far past the 2400-tick stall window) is NEVER
// cut off by the progress watchdog.
func TestAppProgressWatch_TenMinuteSlowBootNeverCutsOff(t *testing.T) {
	const step = 250 * time.Millisecond
	const totalSteps = 2600 // 2600 * 250ms = 650s > 10m

	var tick atomic.Int64
	restore := SetAppProgressForTest(0, func(context.Context) utils.AppTreeState {
		n := tick.Add(1)
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs: []utils.AppProcSample{
				{PID: 4242, StartTime: 100, CPU: time.Duration(n) * 10 * time.Millisecond},
			},
		}
	})
	defer restore()

	ctx := EndsWithApp(context.Background())
	watch := NewAppProgressWatch("accept a connection", "127.0.0.1:8080", step)
	for i := 0; i < totalSteps; i++ {
		if err := watch.Step(ctx); err != nil {
			t.Fatalf("step %d (%s): slow-booting app making CPU progress falsely stalled: %v", i, time.Duration(i)*step, err)
		}
	}
}

// TestAppProgressWatch_EarlyAuxPortDoesNotFailBeforeStallWindow proves that an
// app opening an early aux port (e.g. JDWP 5005) while booting for 150s (600
// ticks at 250ms) does NOT falsely fail within the 10m stall window.
func TestAppProgressWatch_EarlyAuxPortDoesNotFailBeforeStallWindow(t *testing.T) {
	const step = 250 * time.Millisecond
	const steps150s = 600 // 150s at 250ms

	restore := SetAppProgressForTest(0, func(context.Context) utils.AppTreeState {
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
			Listens:   []utils.AppListenEndpoint{{Addr: "127.0.0.1:5005", Port: 5005, NetNS: "ns1"}},
			Ports:     []int{5005},
		}
	})
	defer restore()

	ctx := EndsWithApp(context.Background())
	watch := NewAppProgressWatch("accept a connection", "127.0.0.1:8080", step)
	for i := 0; i <= steps150s; i++ {
		if err := watch.Step(ctx); err != nil {
			t.Fatalf("step %d (%s): app with early aux port 5005 falsely stalled before 150s: %v", i, time.Duration(i)*step, err)
		}
	}
}

// TestAppProgressWatch_WrongPortIdleStallsEvenWithBackgroundCPU proves that an
// app listening on port 8081 (not 8080) stalls cleanly once it stops opening
// new listeners, even if background heartbeats/GC still advance CPU time, and
// scans the tree exactly once per Step.
func TestAppProgressWatch_WrongPortIdleStallsEvenWithBackgroundCPU(t *testing.T) {
	var scans atomic.Int64
	restore := SetAppProgressForTest(3, func(context.Context) utils.AppTreeState {
		n := scans.Add(1)
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Duration(n) * 50 * time.Millisecond}},
			Listens:   []utils.AppListenEndpoint{{Addr: "127.0.0.1:8081", Port: 8081, NetNS: "ns1"}},
			Ports:     []int{8081},
		}
	})
	defer restore()

	ctx := EndsWithApp(context.Background())
	watch := NewAppProgressWatch("accept a connection", "127.0.0.1:8080", 250*time.Millisecond)
	var stallErr *AppStallError
	for i := 0; i < 10; i++ {
		if err := watch.Step(ctx); err != nil {
			stallErr = err
			break
		}
	}
	if stallErr == nil {
		t.Fatal("expected stall error for app listening on wrong port 8081")
	}
	if got := scans.Load(); got != 4 {
		t.Fatalf("tree scanned %d times across 1 init + 3 stall ticks, want exactly 4 (single scan per decision)", got)
	}
	for _, want := range []string{"127.0.0.1:8080", "8081", "not on 8080", "no new listening socket across"} {
		if !strings.Contains(stallErr.Reason, want) {
			t.Errorf("stall reason lacks %q: %q", want, stallErr.Reason)
		}
	}
	if strings.Contains(stallErr.Reason, "new process, or CPU time used") {
		t.Errorf("after-listen stall must only claim no new listening socket: %q", stallErr.Reason)
	}
}

// TestAppProgressWatch_LastProbeDetailMasksHostInLogReason verifies that
// describeObservedListens masks hostnames inside lastDetail for LogReason
// while keeping the diagnostic detail intact in Reason.
func TestAppProgressWatch_LastProbeDetailMasksHostInLogReason(t *testing.T) {
	restore := SetAppProgressForTest(1, func(context.Context) utils.AppTreeState {
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
			Listens:   []utils.AppListenEndpoint{{Addr: "127.0.0.1:8080", Port: 8080, NetNS: "ns1"}},
			Ports:     []int{8080},
		}
	})
	defer restore()

	secretHost := "internal-secret.corp.example"
	ctx := models.WithLogKeySession(EndsWithApp(context.Background()), models.NewLogKeySession())
	watch := NewAppProgressWatch("answer 2xx", secretHost+":8080", 250*time.Millisecond)
	watch.SetLastProbeDetail("x509: certificate is valid for other.local, not " + secretHost)

	var stallErr *AppStallError
	for i := 0; i < 4; i++ {
		if err := watch.Step(ctx); err != nil {
			stallErr = err
			break
		}
	}
	if stallErr == nil {
		t.Fatal("expected stall error")
	}
	if !strings.Contains(stallErr.Reason, secretHost) {
		t.Errorf("raw Reason should retain diagnostic host: %q", stallErr.Reason)
	}
	if strings.Contains(stallErr.LogReason, secretHost) {
		t.Errorf("LogReason leaked raw hostname %q in probe detail: %q", secretHost, stallErr.LogReason)
	}
}

// TestAppProgressWatch_WaitedPortOnDifferentAddressReportsActualEndpoint
// verifies that when the app listens on [::1]:8080 while keploy dials
// 127.0.0.1:8080, both the stall error and the periodic still-waiting line
// report [::1]:8080 rather than dropping 8080 and claiming "no listening TCP
// ports".
func TestAppProgressWatch_WaitedPortOnDifferentAddressReportsActualEndpoint(t *testing.T) {
	restore := SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
			Listens:   []utils.AppListenEndpoint{{Addr: "[::1]:8080", Port: 8080, NetNS: "ns1"}},
			Ports:     []int{8080},
		}
	})
	defer restore()

	ctx := EndsWithApp(utils.WithAppPID(context.Background()))
	utils.NoteAppPID(ctx, 4242)

	still := otherListenPorts(ctx, "127.0.0.1:8080")
	if !strings.Contains(still, "[::1]:8080") || !strings.Contains(still, "127.0.0.1:8080") {
		t.Fatalf("otherListenPorts for [::1]:8080 vs 127.0.0.1:8080 = %q, want both endpoints named", still)
	}

	watch := NewAppProgressWatch("accept a connection", "127.0.0.1:8080", 250*time.Millisecond)
	var stallErr *AppStallError
	for i := 0; i < 5; i++ {
		if err := watch.Step(ctx); err != nil {
			stallErr = err
			break
		}
	}
	if stallErr == nil {
		t.Fatal("expected stall error")
	}
	if strings.Contains(stallErr.Reason, "no listening TCP ports") {
		t.Fatalf("stall reason falsely claimed no listening ports: %q", stallErr.Reason)
	}
	if !strings.Contains(stallErr.Reason, "[::1]:8080") || !strings.Contains(stallErr.Reason, "127.0.0.1:8080") {
		t.Fatalf("stall reason = %q, want [::1]:8080 and 127.0.0.1:8080", stallErr.Reason)
	}
}

// TestAppProgressWatch_UnsupportedOSReportsHonestly verifies that when
// AppTreeState.Supported is false (e.g. macOS/Windows), keploy never falsely
// claims "no listening TCP ports found" and never fabricates a stall.
func TestAppProgressWatch_UnsupportedOSReportsHonestly(t *testing.T) {
	restore := SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
		return utils.AppTreeState{Supported: false}
	})
	defer restore()

	ctx := EndsWithApp(utils.WithAppPID(context.Background()))
	utils.NoteAppPID(ctx, 4242)

	watch := NewAppProgressWatch("accept a connection", "127.0.0.1:8080", 250*time.Millisecond)
	for i := 0; i < 10; i++ {
		if err := watch.Step(ctx); err != nil {
			t.Fatalf("unsupported OS must not fabricate a stall: %v", err)
		}
	}
	raw, _ := describeObservedListens(ctx, utils.AppTreeState{Supported: false}, "127.0.0.1:8080", "")
	if strings.Contains(raw, "no listening TCP ports") {
		t.Fatalf("unsupported OS falsely claimed no listening ports: %q", raw)
	}
	if !strings.Contains(raw, "not inspected on this OS") {
		t.Fatalf("unsupported OS message = %q, want honest OS unavailability note", raw)
	}
	still := otherListenPorts(ctx, "127.0.0.1:8080")
	if !strings.Contains(still, "not inspected on this OS") {
		t.Fatalf("still-waiting line on unsupported OS = %q, want honest note", still)
	}
}

// TestWaitToReSend_WrongPortLaunchedAppStallsInsteadOfHanging verifies that a
// refused HTTP request on an EndsWithApp context (both with address probing
// enabled and with --disable-app-ready-probe / WithoutAddressProbe) ends via
// *AppStallError naming the actual listening port instead of hanging forever.
func TestWaitToReSend_WrongPortLaunchedAppStallsInsteadOfHanging(t *testing.T) {
	wrongLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wrongLn.Close() }()
	wrongPort := wrongLn.Addr().(*net.TCPAddr).Port

	for _, disableProbe := range []bool{false, true} {
		name := "probe_enabled"
		if disableProbe {
			name = "probe_disabled"
		}
		t.Run(name, func(t *testing.T) {
			restore := SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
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
			defer restore()

			addr := refusingAddr(t)
			_, waitedPort, _ := net.SplitHostPort(addr)
			ctx, cancel := context.WithTimeout(EndsWithApp(context.Background()), 20*time.Second)
			defer cancel()
			if disableProbe {
				ctx = WithoutAddressProbe(ctx)
			}

			core, logs := observer.New(zapcore.InfoLevel)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/ping", nil)
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			resp, err := doRequestWithConnRefusedRetry(ctx, zap.New(core), &http.Client{Timeout: 10 * time.Second}, req, nil, 0)
			if resp != nil {
				_ = resp.Body.Close()
			}
			elapsed := time.Since(start)
			if err == nil {
				t.Fatal("expected stall error, got nil")
			}
			var stallErr *AppStallError
			if !errors.As(err, &stallErr) {
				t.Fatalf("expected *AppStallError after %s, got %T: %v", elapsed, err, err)
			}
			if !IsAppConnectionError(err) {
				t.Errorf("expected IsAppConnectionError(stallErr) == true, got false: %v", err)
			}
			if elapsed >= 15*time.Second {
				t.Fatalf("wrong-port waitToReSend took %s, expected fast stall exit", elapsed)
			}
			for _, want := range []string{strconv.Itoa(wrongPort), "not on " + waitedPort} {
				if !strings.Contains(stallErr.Reason, want) {
					t.Errorf("stall error lacks %q: %q", want, stallErr.Reason)
				}
			}
			if logs.FilterLevelExact(zapcore.ErrorLevel).Len() == 0 {
				t.Error("expected an ERROR log naming the stall")
			}
		})
	}
}

// TestAppProgressWatch_LogReasonRedactsHostname verifies that Reason keeps the
// raw hostname for report/console while LogReason masks it via LogKeySession.
func TestAppProgressWatch_LogReasonRedactsHostname(t *testing.T) {
	restore := SetAppProgressForTest(1, func(context.Context) utils.AppTreeState {
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
			Listens:   []utils.AppListenEndpoint{{Addr: "127.0.0.1:8081", Port: 8081, NetNS: "ns1"}},
			Ports:     []int{8081},
		}
	})
	defer restore()

	secretHost := "secret-payments.internal.example"
	ctx := models.WithLogKeySession(EndsWithApp(context.Background()), models.NewLogKeySession())
	watch := NewAppProgressWatch("accept a connection", net.JoinHostPort(secretHost, "8080"), 250*time.Millisecond)
	_ = watch.Step(ctx) // init
	stallErr := watch.Step(ctx)
	if stallErr == nil {
		t.Fatal("expected stall error")
	}
	if !strings.Contains(stallErr.Reason, secretHost) {
		t.Errorf("Reason should keep whole hostname for report/console: %q", stallErr.Reason)
	}
	if strings.Contains(stallErr.LogReason, secretHost) {
		t.Errorf("LogReason leaked raw hostname %q: %q", secretHost, stallErr.LogReason)
	}
}

// TestAppProgressWatch_ExitedOrUnreadableTreeDoesNotStall verifies that a
// snapshot that observes no live processes (Alive == false, e.g. unreadable
// /proc or exited PID) is not a definitive signal and must never fabricate a
// stall.
func TestAppProgressWatch_ExitedOrUnreadableTreeDoesNotStall(t *testing.T) {
	restore := SetAppProgressForTest(2, func(context.Context) utils.AppTreeState {
		return utils.AppTreeState{Supported: true, Alive: false}
	})
	defer restore()

	ctx := EndsWithApp(context.Background())
	watch := NewAppProgressWatch("accept a connection", "127.0.0.1:8080", 250*time.Millisecond)
	for i := 0; i < 10; i++ {
		if err := watch.Step(ctx); err != nil {
			t.Fatalf("Alive=false snapshot must not fabricate a stall: %v", err)
		}
	}
}

// TestAppProgressWatch_DefaultCadenceThrottlesScansToOncePerSecond verifies
// at the default 250ms poll cadence (no test limit hook), /proc is scanned at
// most once per second (601 total scans across 2400 wake-ups) and an idle app
// stalls at exactly wake-up 2400 (10m0s).
func TestAppProgressWatch_DefaultCadenceThrottlesScansToOncePerSecond(t *testing.T) {
	var scans atomic.Int64
	restore := SetAppProgressForTest(0, func(context.Context) utils.AppTreeState {
		scans.Add(1)
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
		}
	})
	defer restore()

	ctx := EndsWithApp(context.Background())
	watch := NewAppProgressWatch("accept a connection", "127.0.0.1:8080", 250*time.Millisecond)
	var stalledAt int
	for i := 0; i <= 2405; i++ {
		if err := watch.Step(ctx); err != nil {
			stalledAt = i
			if !strings.Contains(err.Reason, "no new listening socket, new process, or CPU time used") {
				t.Errorf("stall reason should state what was measured: %q", err.Reason)
			}
			break
		}
	}
	if stalledAt != 2400 {
		t.Fatalf("stalled at wake-up %d, want 2400 (10m0s)", stalledAt)
	}
	if got := scans.Load(); got != 601 {
		t.Fatalf("scanned %d times across 2400 250ms wake-ups, want 601 (1 init + 600 1s checks)", got)
	}
}

// TestAppProgressWatch_HealthURLMatchingListenerReportsActualAnswer verifies:
// when the app IS listening on the waited address (including localhost matching
// 127.0.0.1), the stall error reports the actual HTTP answer instead of
// claiming "listening on X, not on X".
func TestAppProgressWatch_HealthURLMatchingListenerReportsActualAnswer(t *testing.T) {
	for _, tc := range []struct {
		name       string
		waited     string
		bound      string
		lastDetail string
	}{
		{"ip_503", "127.0.0.1:8080", "127.0.0.1:8080", "HTTP 503 Service Unavailable"},
		{"localhost_404", "localhost:8080", "127.0.0.1:8080", "HTTP 404 Not Found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restore := SetAppProgressForTest(1, func(context.Context) utils.AppTreeState {
				return utils.AppTreeState{
					Supported: true,
					Alive:     true,
					Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
					Listens:   []utils.AppListenEndpoint{{Addr: tc.bound, Port: 8080, NetNS: "ns1"}},
					Ports:     []int{8080},
				}
			})
			defer restore()

			ctx := EndsWithApp(context.Background())
			watch := NewAppProgressWatch("answer 2xx", tc.waited, 500*time.Millisecond)
			watch.SetLastProbeDetail(tc.lastDetail)
			_ = watch.Step(ctx) // init
			stallErr := watch.Step(ctx)
			if stallErr == nil {
				t.Fatal("expected stall error")
			}
			if strings.Contains(stallErr.Reason, "not on ") {
				t.Fatalf("matching listener falsely claimed 'not on': %q", stallErr.Reason)
			}
			if !strings.Contains(stallErr.Reason, tc.lastDetail) || !strings.Contains(stallErr.Reason, tc.bound) {
				t.Fatalf("stall reason = %q, want %q and %q", stallErr.Reason, tc.bound, tc.lastDetail)
			}
		})
	}
}

// TestStillWaitingLineOmitsStallPromiseWhenUnsupported verifies that on Docker,
// compose, macOS, or Windows (Supported == false), waiting lines never promise
// that the wait ends "when it stalls without progress".
func TestStillWaitingLineOmitsStallPromiseWhenUnsupported(t *testing.T) {
	t.Run("unsupported", func(t *testing.T) {
		restore := SetAppProgressForTest(0, func(context.Context) utils.AppTreeState {
			return utils.AppTreeState{Supported: false}
		})
		defer restore()
		line := stillWaitingLine(EndsWithApp(context.Background()), "accept a connection", "127.0.0.1:8080", 30*time.Second)
		if strings.Contains(line, "stalls without progress") {
			t.Fatalf("unsupported platform falsely promised stall detection: %q", line)
		}
	})
	t.Run("supported", func(t *testing.T) {
		restore := SetAppProgressForTest(0, func(context.Context) utils.AppTreeState {
			return utils.AppTreeState{Supported: true, Alive: true}
		})
		defer restore()
		line := stillWaitingLine(EndsWithApp(context.Background()), "accept a connection", "127.0.0.1:8080", 30*time.Second)
		if !strings.Contains(line, "stalls without progress") {
			t.Fatalf("supported platform omitted stall notice: %q", line)
		}
	})
}

// TestSimulateHTTP_AppStallMasksHostnameInLogs verifies that when SimulateHTTP
// or SimulateHTTPStreaming stalls on an unserved host:port, the returned
// *AppStallError keeps the raw hostname for reports while structured logs
// (and LoggableAnswerErr) emit the host-masked LogReason.
func TestSimulateHTTP_AppStallMasksHostnameInLogs(t *testing.T) {
	// Hold a port that refuses connections on localhost without releasing it
	// back into the ephemeral pool while the test runs.
	port := testnet.SharedPort(t)

	restore := SetAppProgressForTest(1, func(context.Context) utils.AppTreeState {
		return utils.AppTreeState{
			Supported: true,
			Alive:     true,
			Procs:     []utils.AppProcSample{{PID: 4242, StartTime: 100, CPU: time.Second}},
			Listens:   []utils.AppListenEndpoint{{Addr: "127.0.0.1:8081", Port: 8081, NetNS: "ns1"}},
			Ports:     []int{8081},
		}
	})
	defer restore()

	target := "http://localhost:" + strconv.Itoa(port) + "/health"
	tc := &models.TestCase{
		Name: "tc-stall-mask",
		Kind: models.HTTP,
		HTTPReq: models.HTTPReq{
			Method:     models.Method(http.MethodGet),
			ProtoMajor: 1,
			ProtoMinor: 1,
			URL:        target,
			Header:     map[string]string{"Host": "localhost:" + strconv.Itoa(port)},
		},
	}

	for _, mode := range []string{"http", "streaming"} {
		t.Run(mode, func(t *testing.T) {
			logger, logs := logleak.Observe()
			ctx := models.WithLogKeySession(EndsWithApp(context.Background()), models.NewLogKeySession())
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()

			cfg := SimulationConfig{APITimeout: 5}
			var simErr error
			if mode == "http" {
				_, simErr = SimulateHTTP(ctx, tc, "test-set-0", logger, cfg)
			} else {
				_, simErr = SimulateHTTPStreaming(ctx, tc, "test-set-0", logger, cfg)
			}
			var stallErr *AppStallError
			if !errors.As(simErr, &stallErr) {
				t.Fatalf("%s: expected *AppStallError, got %T: %v", mode, simErr, simErr)
			}
			if !strings.Contains(stallErr.Reason, "localhost:"+strconv.Itoa(port)) {
				t.Fatalf("%s: returned report Reason should keep raw target localhost:%d: %q", mode, port, stallErr.Reason)
			}
			if strings.Contains(stallErr.LogReason, "localhost") {
				t.Fatalf("%s: LogReason leaked raw hostname localhost: %q", mode, stallErr.LogReason)
			}
			for _, e := range logs.All() {
				if strings.Contains(e.Message, "localhost") {
					t.Fatalf("%s: log message leaked raw hostname localhost: %q", mode, e.Message)
				}
				for _, f := range e.Context {
					if strings.Contains(f.String, "localhost") {
						t.Fatalf("%s: log field %s leaked raw hostname localhost: %q", mode, f.Key, f.String)
					}
					if er, ok := f.Interface.(error); ok && strings.Contains(er.Error(), "localhost") {
						t.Fatalf("%s: log error field %s leaked raw hostname localhost: %q", mode, f.Key, er.Error())
					}
				}
			}

			loggable := LoggableAnswerErr(simErr)
			if strings.Contains(loggable.Error(), "localhost") {
				t.Fatalf("%s: LoggableAnswerErr leaked raw hostname localhost: %q", mode, loggable.Error())
			}
			var unwrapped *AppStallError
			if !errors.As(loggable, &unwrapped) {
				t.Fatalf("%s: LoggableAnswerErr lost *AppStallError unwrapping", mode)
			}
		})
	}
}
