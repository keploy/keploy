package replay

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	klog "go.keploy.io/server/v3/utils/log"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func captureLocalConsole(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	localConsoleMu.Lock()
	prev := localConsoleWriter
	localConsoleWriter = &buf
	localConsoleMu.Unlock()
	t.Cleanup(func() {
		localConsoleMu.Lock()
		localConsoleWriter = prev
		localConsoleMu.Unlock()
	})
	return &buf
}

func newFileBackedTestLogger(t *testing.T) (*zap.Logger, string) {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("KEPLOY_LOG_FILE", "")
	t.Setenv("KEPLOY_DEBUG_FILE", "")
	logger, logFile, err := klog.New()
	if err != nil {
		t.Fatalf("klog.New: %v", err)
	}
	if logFile == nil {
		t.Fatal("expected non-nil logFile from klog.New")
	}
	path := logFile.Name()
	t.Cleanup(func() {
		_ = logger.Sync()
		_ = klog.DiscardLogFile(logFile)
	})
	return logger, path
}

func TestLocalLogUX_ShapedInLogFileAndClearOnLocalConsoleOnly(t *testing.T) {
	t.Run("sayKeptInside writes shaped hosts to keploy-logs file and clear hosts to console stdout", func(t *testing.T) {
		t.Setenv("KEPLOY_INDOCKER", "")
		t.Setenv("KEPLOY_DEBUG_FILE", "")
		t.Setenv("KEPLOY_SHAPE_LOGS", "")
		t.Setenv("CI", "")

		consoleBuf := captureLocalConsole(t)
		logger, logPath := newFileBackedTestLogger(t)
		r := &Replayer{logger: logger, config: &config.Config{LocalCLILogs: true, InDocker: false}}

		// 2 DNS misses during tests + 4 DNS & 18 MongoDB misses outside tests = 24 total.
		r.keptInside.add([]models.UnmatchedCall{
			{Protocol: "DNS", ActualSummary: "A pyroscope.internal.", HostTag: "#111111111111"},
			{Protocol: "DNS", ActualSummary: "AAAA pyroscope.internal.", HostTag: "#111111111111"},
		})
		outside := make([]models.UnmatchedCall, 0, 22)
		for i := 0; i < 4; i++ {
			outside = append(outside, models.UnmatchedCall{Protocol: "DNS", ActualSummary: "A signoz.internal.", HostTag: "#222222222222"})
		}
		for i := 0; i < 18; i++ {
			outside = append(outside, models.UnmatchedCall{Protocol: "MongoDB", Destination: "api-server-mongodb.prod.svc.cluster.local:27017", HostTag: "#333333333333"})
		}
		r.keptInside.addOutsideTest(outside)
		r.sayKeptInside()
		_ = logger.Sync()

		// 1. Log file on disk (attached by Sentry/SES) MUST keep shaped form with zero clear hosts.
		fileBytes, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("read log file: %v", err)
		}
		fileText := string(fileBytes)
		for _, forbidden := range []string{"api-server-mongodb", "pyroscope.internal", "signoz.internal"} {
			if strings.Contains(fileText, forbidden) {
				t.Fatalf("keploy-logs file leaked clear host %q:\n%s", forbidden, fileText)
			}
		}
		if !strings.Contains(fileText, "{}.{}.{}.{}.{}:27017 #333333333333") {
			t.Fatalf("keploy-logs file missing shaped MongoDB host:\n%s", fileText)
		}
		if !strings.Contains(fileText, "(24 total: 2 during tests, 22 outside tests)") {
			t.Fatalf("keploy-logs file missing during/outside breakdown:\n%s", fileText)
		}

		// 2. Local CLI console stdout receives the clear destinations.
		consoleText := consoleBuf.String()
		for _, want := range []string{
			KeptInsidePrefix,
			"MongoDB api-server-mongodb.prod.svc.cluster.local:27017 (18)",
			"DNS pyroscope.internal (2)",
			"DNS signoz.internal (4)",
		} {
			if !strings.Contains(consoleText, want) {
				t.Fatalf("console stdout missing %q:\n%s", want, consoleText)
			}
		}
	})

	t.Run("sayKeptInside structured counts reconcile in-test and outside-test calls", func(t *testing.T) {
		t.Setenv("KEPLOY_INDOCKER", "")
		t.Setenv("KEPLOY_DEBUG_FILE", "")
		t.Setenv("KEPLOY_SHAPE_LOGS", "")
		t.Setenv("CI", "")

		_ = captureLocalConsole(t)
		core, logs := observer.New(zapcore.DebugLevel)
		r := &Replayer{logger: zap.New(core), config: &config.Config{LocalCLILogs: true, InDocker: false}}

		r.keptInside.add([]models.UnmatchedCall{
			{Protocol: "DNS", ActualSummary: "A pyroscope.internal.", HostTag: "#111111111111"},
			{Protocol: "DNS", ActualSummary: "AAAA pyroscope.internal.", HostTag: "#111111111111"},
		})
		r.keptInside.addOutsideTest([]models.UnmatchedCall{
			{Protocol: "MongoDB", Destination: "api-server-mongodb.prod.svc.cluster.local:27017", HostTag: "#333333333333"},
		})
		r.sayKeptInside()

		header, dests := keptLines(t, logs)
		if header == nil {
			t.Fatal("expected keptInside log line")
		}
		if got := header["calls"]; got != int64(3) {
			t.Fatalf("calls = %v, want 3", got)
		}
		if got := header["during_tests"]; got != int64(2) {
			t.Fatalf("during_tests = %v, want 2", got)
		}
		if got := header["outside_tests"]; got != int64(1) {
			t.Fatalf("outside_tests = %v, want 1", got)
		}
		joined := strings.Join(dests, "; ")
		if strings.Contains(joined, "api-server-mongodb") || !strings.Contains(joined, "{}.{}.{}.{}.{}:27017 #333333333333") {
			t.Fatalf("zap log field must stay shaped, got %q", joined)
		}
	})

	t.Run("health URL path keeps log file shaped and prints sanitized clear URL to local console", func(t *testing.T) {
		t.Setenv("KEPLOY_INDOCKER", "")
		t.Setenv("KEPLOY_DEBUG_FILE", "")
		t.Setenv("KEPLOY_SHAPE_LOGS", "")
		t.Setenv("CI", "")

		consoleBuf := captureLocalConsole(t)
		logger, logPath := newFileBackedTestLogger(t)

		// 1. Invalid health URL with hostname + credentials + query: file stays shaped, console gets sanitized clear URL.
		cfgInvalid := &config.Config{
			LocalCLILogs: true,
			InDocker:     false,
			Test: config.Test{
				HealthURL:            "ftp://user:secret@health.internal.example:8081/readyz?token=abc#frag",
				Delay:                0,
				DisableAppReadyProbe: true,
			},
		}
		waitForAppReadyStatus(context.Background(), logger, cfgInvalid, httpProbeTarget{})

		// 2. Valid health URL against a live local server (use localhost hostname so shaping replaces it with {}).
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		localhostURL := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1) + "/healthz?secret=xyz"
		cfgValid := &config.Config{
			LocalCLILogs: true,
			InDocker:     false,
			Test: config.Test{
				HealthURL:         localhostURL,
				HealthPollTimeout: 2 * time.Second,
			},
		}
		ok, _, _ := waitForAppReadyStatus(context.Background(), logger, cfgValid, httpProbeTarget{})
		if !ok {
			t.Fatal("waitForAppReadyStatus did not succeed against live health server")
		}
		_ = logger.Sync()

		fileBytes, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("read log file: %v", err)
		}
		fileText := string(fileBytes)
		for _, forbidden := range []string{"health.internal.example", "localhost", "user:secret", "token=abc", "secret=xyz"} {
			if strings.Contains(fileText, forbidden) {
				t.Fatalf("keploy-logs file leaked %q:\n%s", forbidden, fileText)
			}
		}

		consoleText := consoleBuf.String()
		if !strings.Contains(consoleText, "ftp://health.internal.example:8081/readyz") {
			t.Fatalf("console stdout missing sanitized invalid health URL:\n%s", consoleText)
		}
		wantPolling := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1) + "/healthz"
		if !strings.Contains(consoleText, wantPolling) {
			t.Fatalf("console stdout missing sanitized polling health URL %q:\n%s", wantPolling, consoleText)
		}
		for _, forbidden := range []string{"user:secret", "token=abc", "secret=xyz", "#frag"} {
			if strings.Contains(consoleText, forbidden) {
				t.Fatalf("console stdout leaked secret/query %q:\n%s", forbidden, consoleText)
			}
		}
	})

	t.Run("console-only clear output is suppressed for embedded, docker, CI, and debug-bundle runs", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			cfg    *config.Config
			envKey string
			envVal string
		}{
			{"embedded default (LocalCLILogs=false)", &config.Config{}, "", ""},
			{"in docker", &config.Config{LocalCLILogs: true, InDocker: true}, "", ""},
			{"CI env", &config.Config{LocalCLILogs: true}, "CI", "true"},
			{"debug bundle env", &config.Config{LocalCLILogs: true}, "KEPLOY_DEBUG_FILE", "/tmp/agent-debug.log"},
			{"shape override env", &config.Config{LocalCLILogs: true}, "KEPLOY_SHAPE_LOGS", "1"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("KEPLOY_INDOCKER", "")
				t.Setenv("KEPLOY_DEBUG_FILE", "")
				t.Setenv("KEPLOY_SHAPE_LOGS", "")
				t.Setenv("CI", "")
				if tc.envKey != "" {
					t.Setenv(tc.envKey, tc.envVal)
				}

				consoleBuf := captureLocalConsole(t)
				core, _ := observer.New(zapcore.DebugLevel)
				r := &Replayer{logger: zap.New(core), config: tc.cfg}
				r.keptInside.addOutsideTest([]models.UnmatchedCall{
					{Protocol: "MongoDB", Destination: "api-server-mongodb.prod.svc.cluster.local:27017", HostTag: "#333333333333"},
				})
				r.sayKeptInside()

				if consoleBuf.Len() != 0 {
					t.Fatalf("expected zero clear console output for %s, got %q", tc.name, consoleBuf.String())
				}
			})
		}
	})
}
