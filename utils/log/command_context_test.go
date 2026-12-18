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
	if fields["mode"] != mode {
		t.Errorf("mode field = %q, want %q (line %q)", fields["mode"], mode, line)
	}
	if strings.Count(out, `"command"`) != 1 || strings.Count(out, `"mode"`) != 1 {
		t.Errorf("command/mode fields duplicated in line: %q", line)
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
	for _, tc := range rebuilds {
		t.Run(tc.name, func(t *testing.T) {
			logger, console := newCommandContextTestLogger(t)
			logger = WithCommandContext(logger, "record", "record")
			logger, err := tc.build(logger)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			logger.Info("probe")
			_ = logger.Sync()
			assertCommandContextLine(t, readFile(t, console.Name()), "record", "record")
		})
	}
}

func TestWithCommandContextIsIdempotentAndReplacesPreviousContext(t *testing.T) {
	logger, console := newCommandContextTestLogger(t)
	logger = WithCommandContext(logger, "record", "record")
	logger = WithCommandContext(logger, "record", "record")
	logger.Info("recording")
	_ = logger.Sync()

	logger = WithCommandContext(logger, "test", "test")
	logger.Info("testing")
	_ = logger.Sync()

	lines := strings.Split(strings.TrimSpace(readFile(t, console.Name())), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 log lines, got %d: %q", len(lines), lines)
	}
	assertCommandContextLine(t, lines[0], "record", "record")
	assertCommandContextLine(t, lines[1], "test", "test")
}

func TestCommandContextFieldsReachDebugFileSinkAndSurviveRebuilds(t *testing.T) {
	logger, console := newCommandContextTestLogger(t)
	logger = WithCommandContext(logger, "replay", "replay")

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

	assertCommandContextLine(t, readFile(t, console.Name()), "replay", "replay")
	assertCommandContextLine(t, readFile(t, debugFile.Name()), "replay", "replay")
}

func TestNewAndResetClearCommandContext(t *testing.T) {
	t.Cleanup(TestOnlyResetSink)
	TestOnlyResetSink()

	setCommandContext("record", "record")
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
