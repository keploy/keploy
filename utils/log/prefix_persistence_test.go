package log

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const wantAgentPrefix = "\U0001F430 Keploy(agent): "

func captureFileOutput(t *testing.T, target **os.File, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	orig := *target
	*target = w
	done := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	func() {
		defer func() {
			*target = orig
			_ = w.Close()
		}()
		fn()
	}()
	out := <-done
	_ = r.Close()
	return out
}

func assertAllLinesHavePrefix(t *testing.T, label, output, wantPrefix string, wantMsgs ...string) {
	t.Helper()
	lines := strings.Split(strings.TrimRight(output, "\n"), "\n")
	if len(lines) == 0 || (len(lines) == 1 && lines[0] == "") {
		t.Fatalf("%s: expected log output, got empty string", label)
	}
	for i, line := range lines {
		if !strings.HasPrefix(line, wantPrefix) {
			t.Fatalf("%s: line %d missing prefix %q:\n got %q", label, i+1, wantPrefix, line)
		}
	}
	for _, msg := range wantMsgs {
		if !strings.Contains(output, msg) {
			t.Fatalf("%s: expected message %q in output:\n%s", label, msg, output)
		}
	}
}

func TestAddModePrefixPersistsAcrossRebuilds(t *testing.T) {
	t.Cleanup(func() {
		SetDebugFileSink(nil)
		TestOnlyResetSink()
	})
	TestOnlyResetSink()

	if _, err := AddMode("agent"); err != nil {
		t.Fatalf("AddMode: %v", err)
	}

	// 1. ChangeLogLevel(DebugLevel) preserves the mode prefix on stdout.
	out := captureFileOutput(t, &os.Stdout, func() {
		logger, err := ChangeLogLevel(zap.DebugLevel)
		if err != nil {
			t.Fatalf("ChangeLogLevel: %v", err)
		}
		logger.Debug("after-level-change")
		_ = logger.Sync()
	})
	assertAllLinesHavePrefix(t, "ChangeLogLevel", out, wantAgentPrefix, "after-level-change")

	// 2. ChangeColorEncoding() disables ANSI while preserving the mode prefix.
	out = captureFileOutput(t, &os.Stdout, func() {
		logger, err := ChangeColorEncoding()
		if err != nil {
			t.Fatalf("ChangeColorEncoding: %v", err)
		}
		logger.Debug("after-color-change")
		_ = logger.Sync()
	})
	if strings.Contains(out, "\x1b") {
		t.Fatalf("ChangeColorEncoding emitted ANSI escape sequence:\n%q", out)
	}
	assertAllLinesHavePrefix(t, "ChangeColorEncoding", out, wantAgentPrefix, "after-color-change")

	// 3. RedirectToStderr() moves output to stderr while preserving the mode
	// prefix, and subsequent rebuilds keep both stderr and the mode prefix.
	errOut := captureFileOutput(t, &os.Stderr, func() {
		logger, err := RedirectToStderr()
		if err != nil {
			t.Fatalf("RedirectToStderr: %v", err)
		}
		logger.Debug("after-stderr-redirect")
		_ = logger.Sync()

		logger, err = ChangeLogLevel(zap.DebugLevel)
		if err != nil {
			t.Fatalf("ChangeLogLevel after RedirectToStderr: %v", err)
		}
		logger.Debug("after-stderr-level")
		_ = logger.Sync()

		logger, err = ChangeColorEncoding()
		if err != nil {
			t.Fatalf("ChangeColorEncoding after RedirectToStderr: %v", err)
		}
		logger.Debug("after-stderr-color")
		_ = logger.Sync()
	})
	assertAllLinesHavePrefix(
		t,
		"RedirectToStderr",
		errOut,
		wantAgentPrefix,
		"after-stderr-redirect",
		"after-stderr-level",
		"after-stderr-color",
	)
}

func TestNewResetsAddModePrefix(t *testing.T) {
	defaultPrefix := Emoji + " "

	cases := []struct {
		name  string
		build func(t *testing.T) *zap.Logger
	}{
		{
			name: "New",
			build: func(t *testing.T) *zap.Logger {
				t.Helper()
				logger, logFile, err := New()
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				t.Cleanup(func() { _ = CloseLogFile(logFile) })
				return logger
			},
		},
		{
			name: "NewWithoutFile",
			build: func(t *testing.T) *zap.Logger {
				t.Helper()
				logger, err := NewWithoutFile()
				if err != nil {
					t.Fatalf("NewWithoutFile: %v", err)
				}
				return logger
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("TMPDIR", t.TempDir())
			t.Cleanup(func() {
				SetDebugFileSink(nil)
				TestOnlyResetSink()
			})
			TestOnlyResetSink()

			if _, err := AddMode("agent"); err != nil {
				t.Fatalf("AddMode: %v", err)
			}

			out := captureFileOutput(t, &os.Stdout, func() {
				logger := tc.build(t)
				logger.Info("after-new-reset")
				_ = logger.Sync()

				rebuilt, err := ChangeLogLevel(zap.DebugLevel)
				if err != nil {
					t.Fatalf("ChangeLogLevel after %s: %v", tc.name, err)
				}
				rebuilt.Debug("after-new-rebuild")
				_ = rebuilt.Sync()
			})

			if strings.Contains(out, "Keploy(agent):") {
				t.Fatalf("%s did not clear mode prefix:\n%s", tc.name, out)
			}
			assertAllLinesHavePrefix(t, tc.name, out, defaultPrefix, "after-new-reset", "after-new-rebuild")
		})
	}
}

func TestAddModePrefixPersistsInDebugFileSinkAcrossRebuilds(t *testing.T) {
	cases := []struct {
		name           string
		attachBeforeOp bool
	}{
		{name: "AddModeThenDebugFileSink", attachBeforeOp: false},
		{name: "DebugFileSinkThenAddMode", attachBeforeOp: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(func() {
				SetDebugFileSink(nil)
				TestOnlyResetSink()
			})
			TestOnlyResetSink()

			debugPath := filepath.Join(t.TempDir(), "debug.log")
			f, err := os.Create(debugPath)
			if err != nil {
				t.Fatalf("create debug file: %v", err)
			}
			t.Cleanup(func() { _ = f.Close() })

			var sink *DebugFileSink
			if tc.attachBeforeOp {
				base, err := NewWithoutFile()
				if err != nil {
					t.Fatalf("NewWithoutFile: %v", err)
				}
				_, sink = AddDebugFileSink(base, f, 1<<20)
				SetDebugFileSink(sink)
				if _, err := AddMode("agent"); err != nil {
					t.Fatalf("AddMode: %v", err)
				}
			} else {
				base, err := AddMode("agent")
				if err != nil {
					t.Fatalf("AddMode: %v", err)
				}
				_, sink = AddDebugFileSink(base, f, 1<<20)
				SetDebugFileSink(sink)
			}

			_ = captureFileOutput(t, &os.Stdout, func() {
				logger, err := ChangeLogLevel(zapcore.DebugLevel)
				if err != nil {
					t.Fatalf("ChangeLogLevel: %v", err)
				}
				logger.Debug("debug-file-after-level")
				_ = logger.Sync()

				logger, err = ChangeColorEncoding()
				if err != nil {
					t.Fatalf("ChangeColorEncoding: %v", err)
				}
				logger.Debug("debug-file-after-color")
				_ = logger.Sync()
			})

			_ = captureFileOutput(t, &os.Stderr, func() {
				logger, err := RedirectToStderr()
				if err != nil {
					t.Fatalf("RedirectToStderr: %v", err)
				}
				logger.Debug("debug-file-after-stderr")
				_ = logger.Sync()
			})

			if err := sink.Flush(); err != nil {
				t.Fatalf("sink.Flush: %v", err)
			}

			fileBytes, err := os.ReadFile(debugPath)
			if err != nil {
				t.Fatalf("read debug file: %v", err)
			}
			assertAllLinesHavePrefix(
				t,
				tc.name+" debug file",
				string(fileBytes),
				wantAgentPrefix,
				"debug-file-after-level",
				"debug-file-after-color",
				"debug-file-after-stderr",
			)
		})
	}
}
