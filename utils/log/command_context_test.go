package log

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
)

func newCommandContextTestLogger(t *testing.T) (*zap.Logger, *os.File) {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	t.Cleanup(TestOnlyResetSink)
	TestOnlyResetSink()

	console := createForTest(t, filepath.Join(t.TempDir(), "console.log"))
	setPrimarySink(console)
	logger, logFile, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if logFile != nil {
		t.Cleanup(func() { _ = CloseLogFile(logFile) })
	}
	return logger, console
}

// modeField is the mode a line is expected to carry: the logger emits it only
// when it says something the command does not.
func modeField(command, mode string) string {
	if mode == "" || mode == command {
		return ""
	}
	return mode
}

func assertCommandContextLine(t *testing.T, out string, command, mode string) {
	t.Helper()
	line := strings.TrimSpace(out)
	if line == "" {
		t.Fatal("expected a log line, got empty output")
	}
	jsonStart := strings.IndexByte(line, '{')
	if jsonStart < 0 {
		t.Fatalf("no JSON context in line: %q", line)
	}
	var fields map[string]string
	if err := json.Unmarshal([]byte(line[jsonStart:]), &fields); err != nil {
		t.Fatalf("unmarshal fields %q: %v", line[jsonStart:], err)
	}
	if fields["command"] != command {
		t.Errorf("command field = %q, want %q (line %q)", fields["command"], command, line)
	}
	gotMode, hasMode := fields["mode"]
	if mode == "" {
		if hasMode {
			t.Errorf("mode field = %q, want it omitted when it repeats the command (line %q)", gotMode, line)
		}
	} else if gotMode != mode {
		t.Errorf("mode field = %q, want %q (line %q)", gotMode, mode, line)
	}
	wantModes := 0
	if mode != "" {
		wantModes = 1
	}
	if strings.Count(out, `"command"`) != 1 || strings.Count(out, `"mode"`) != wantModes {
		t.Errorf("command/mode fields duplicated in line: %q", line)
	}
}

func TestCommandContextFieldListEmitsModeOnlyWhenItDiffers(t *testing.T) {
	cases := []struct {
		name    string
		command string
		mode    string
		want    map[string]string
	}{
		{"no context", "", "", nil},
		{"mode repeats the command", "record", "record", map[string]string{"command": "record"}},
		{"empty mode", "record", "", map[string]string{"command": "record"}},
		{"agent mode differs", "agent", "test", map[string]string{"command": "agent", "mode": "test"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fields := commandContextFieldList(tc.command, tc.mode)
			if len(fields) != len(tc.want) {
				t.Fatalf("fields = %v, want %v", fields, tc.want)
			}
			for _, f := range fields {
				if got, ok := tc.want[f.Key]; !ok || got != f.String {
					t.Errorf("field %q = %q, want %v", f.Key, f.String, tc.want)
				}
			}
		})
	}
}

func TestCommandContextFieldsPersistAcrossRebuilds(t *testing.T) {
	rebuilds := []struct {
		name  string
		build func(*zap.Logger) (*zap.Logger, error)
	}{
		{"none", func(l *zap.Logger) (*zap.Logger, error) { return l, nil }},
		{"ChangeLogLevel", func(*zap.Logger) (*zap.Logger, error) { return ChangeLogLevel(zap.DebugLevel) }},
		{"AddMode", func(*zap.Logger) (*zap.Logger, error) { return AddMode("agent") }},
		{"ChangeColorEncoding", func(*zap.Logger) (*zap.Logger, error) { return ChangeColorEncoding() }},
	}
	contexts := []struct {
		name    string
		command string
		mode    string
	}{
		{"mode repeats the command", "record", "record"},
		{"mode differs from the command", "agent", "test"},
	}
	for _, tc := range rebuilds {
		for _, ctx := range contexts {
			t.Run(tc.name+"/"+ctx.name, func(t *testing.T) {
				logger, console := newCommandContextTestLogger(t)
				logger = WithCommandContext(logger, ctx.command, ctx.mode)
				logger, err := tc.build(logger)
				if err != nil {
					t.Fatalf("%s: %v", tc.name, err)
				}
				logger.Info("probe")
				_ = logger.Sync()
				assertCommandContextLine(t, readFile(t, console.Name()), ctx.command, modeField(ctx.command, ctx.mode))
			})
		}
	}
}

func TestCommandContextFieldsSurviveRedirectToStderr(t *testing.T) {
	contexts := []struct {
		name    string
		command string
		mode    string
	}{
		{"mode repeats the command", "record", "record"},
		{"mode differs from the command", "agent", "test"},
	}
	for _, ctx := range contexts {
		t.Run(ctx.name, func(t *testing.T) {
			logger, _ := newCommandContextTestLogger(t)
			logger = WithCommandContext(logger, ctx.command, ctx.mode)

			out := captureFileOutput(t, &os.Stderr, func() {
				redirected, err := RedirectToStderr()
				if err != nil {
					t.Fatalf("RedirectToStderr: %v", err)
				}
				redirected.Info("probe")
				_ = redirected.Sync()
			})
			assertCommandContextLine(t, out, ctx.command, modeField(ctx.command, ctx.mode))
		})
	}
}

func TestWithCommandContextIsIdempotentAndReplacesPreviousContext(t *testing.T) {
	logger, console := newCommandContextTestLogger(t)
	logger = WithCommandContext(logger, "record", "record")
	logger = WithCommandContext(logger, "record", "record")
	logger.Info("recording")

	logger = WithCommandContext(logger, "test", "test")
	logger.Info("testing")

	logger = WithCommandContext(logger, "agent", "test")
	logger.Info("agent testing")
	_ = logger.Sync()

	lines := strings.Split(strings.TrimSpace(readFile(t, console.Name())), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 log lines, got %d: %q", len(lines), lines)
	}
	assertCommandContextLine(t, lines[0], "record", "")
	assertCommandContextLine(t, lines[1], "test", "")
	assertCommandContextLine(t, lines[2], "agent", "test")
}

func TestCommandContextFieldsReachDebugFileSinkAndSurviveRebuilds(t *testing.T) {
	contexts := []struct {
		name    string
		command string
		mode    string
	}{
		{"mode repeats the command", "replay", "replay"},
		{"mode differs from the command", "agent", "test"},
	}
	for _, ctx := range contexts {
		t.Run(ctx.name, func(t *testing.T) {
			logger, console := newCommandContextTestLogger(t)
			logger = WithCommandContext(logger, ctx.command, ctx.mode)

			debugFile := createForTest(t, filepath.Join(t.TempDir(), "debug.log"))
			withSink, sink := AddDebugFileSink(logger, debugFile, 0)
			if sink == nil {
				t.Fatal("AddDebugFileSink returned nil sink")
			}
			SetDebugFileSink(sink)
			t.Cleanup(func() { SetDebugFileSink(nil) })

			rebuilt, err := ChangeColorEncoding()
			if err != nil {
				t.Fatalf("ChangeColorEncoding: %v", err)
			}
			withSink = rebuilt
			withSink.Info("probe")
			_ = withSink.Sync()
			if err := sink.Flush(); err != nil {
				t.Fatalf("Flush: %v", err)
			}

			assertCommandContextLine(t, readFile(t, console.Name()), ctx.command, modeField(ctx.command, ctx.mode))
			assertCommandContextLine(t, readFile(t, debugFile.Name()), ctx.command, modeField(ctx.command, ctx.mode))
		})
	}
}

func TestNewAndResetClearCommandContext(t *testing.T) {
	t.Cleanup(TestOnlyResetSink)
	TestOnlyResetSink()

	setCommandContext("agent", "test")
	if _, _, fields := activeCommandContext(); len(fields) != 2 {
		t.Fatalf("setCommandContext did not store fields: %v", fields)
	}

	TestOnlyResetSink()
	if _, _, fields := activeCommandContext(); len(fields) != 0 {
		t.Fatalf("TestOnlyResetSink left command context fields: %v", fields)
	}

	setCommandContext("test", "test")
	t.Chdir(t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	console := createForTest(t, filepath.Join(t.TempDir(), "console.log"))
	setPrimarySink(console)
	logger, logFile, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if logFile != nil {
		t.Cleanup(func() { _ = CloseLogFile(logFile) })
	}
	if _, _, fields := activeCommandContext(); len(fields) != 0 {
		t.Fatalf("New left command context fields: %v", fields)
	}
	logger.Info("fresh")
	_ = logger.Sync()
	out := readFile(t, console.Name())
	if strings.Contains(out, `"command"`) || strings.Contains(out, `"mode"`) {
		t.Errorf("a fresh logger carried stale command context: %q", out)
	}
}
