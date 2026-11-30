package log

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

type dropDebugCore struct {
	zapcore.Core
	dropped *atomic.Int64
}

func (c *dropDebugCore) With(fields []zapcore.Field) zapcore.Core {
	return &dropDebugCore{Core: c.Core.With(fields), dropped: c.dropped}
}

func (c *dropDebugCore) Check(ent zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if ent.Level == zapcore.DebugLevel && ent.Message == "hot-drop" {
		c.dropped.Add(1)
		return ce
	}
	return c.Core.Check(ent, ce)
}

type wrapperCountingRedactor struct {
	fieldCalls atomic.Int64
}

func (r *wrapperCountingRedactor) RedactEntry(_ *zapcore.Entry) {}
func (r *wrapperCountingRedactor) RedactField(f *zapcore.Field) {
	r.fieldCalls.Add(1)
	if f.Key == "secret" {
		f.String = "[REDACTED]"
	}
}
func (r *wrapperCountingRedactor) RedactEncoded(text string) string { return text }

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
	fn()
	_ = w.Close()
	*target = orig
	out := <-done
	_ = r.Close()
	return out
}

func TestSetConsoleCoreWrapper_PersistsAcrossRebuildsAndPreservesAddModePrefix(t *testing.T) {
	t.Cleanup(func() {
		SetRedactor(nil)
		SetDebugFileSink(nil)
		TestOnlyResetSink()
	})
	TestOnlyResetSink()

	var dropped atomic.Int64
	wrapper := func(inner zapcore.Core) zapcore.Core {
		return &dropDebugCore{Core: inner, dropped: &dropped}
	}

	// Set AddMode("agent") FIRST, then install the wrapper and run every rebuild helper.
	if _, err := AddMode("agent"); err != nil {
		t.Fatalf("AddMode: %v", err)
	}
	if _, err := SetConsoleCoreWrapper(wrapper); err != nil {
		t.Fatalf("SetConsoleCoreWrapper: %v", err)
	}

	// 1. ChangeLogLevel(DebugLevel): wrapper stays active AND Keploy(agent): prefix survives.
	out := captureFileOutput(t, &os.Stdout, func() {
		logger, err := ChangeLogLevel(zapcore.DebugLevel)
		if err != nil {
			t.Fatalf("ChangeLogLevel: %v", err)
		}
		logger.Debug("hot-drop")
		logger.Debug("kept-after-level")
		_ = logger.Sync()
	})
	if strings.Contains(out, "hot-drop") {
		t.Fatalf("expected hot-drop to be filtered after ChangeLogLevel, got:\n%s", out)
	}
	if !strings.Contains(out, "Keploy(agent):") || !strings.Contains(out, "kept-after-level") {
		t.Fatalf("expected Keploy(agent): prefix and kept-after-level after ChangeLogLevel, got:\n%s", out)
	}
	if dropped.Load() != 1 {
		t.Fatalf("dropped = %d, want 1", dropped.Load())
	}

	// 2. ChangeColorEncoding(): wrapper and prefix survive.
	out = captureFileOutput(t, &os.Stdout, func() {
		logger, err := ChangeColorEncoding()
		if err != nil {
			t.Fatalf("ChangeColorEncoding: %v", err)
		}
		logger.Debug("hot-drop")
		logger.Debug("kept-after-color")
		_ = logger.Sync()
	})
	if strings.Contains(out, "hot-drop") || !strings.Contains(out, "Keploy(agent):") || !strings.Contains(out, "kept-after-color") {
		t.Fatalf("wrapper or prefix lost across ChangeColorEncoding:\n%s", out)
	}
	if dropped.Load() != 2 {
		t.Fatalf("dropped = %d, want 2", dropped.Load())
	}

	// 3. RedirectToStderr() preserves wrapper and prefix on stderr.
	errOut := captureFileOutput(t, &os.Stderr, func() {
		logger, err := RedirectToStderr()
		if err != nil {
			t.Fatalf("RedirectToStderr: %v", err)
		}
		logger.Debug("hot-drop")
		logger.Debug("kept-on-stderr")
		_ = logger.Sync()
	})
	if strings.Contains(errOut, "hot-drop") || !strings.Contains(errOut, "Keploy(agent):") || !strings.Contains(errOut, "kept-on-stderr") {
		t.Fatalf("wrapper or prefix lost across RedirectToStderr:\n%s", errOut)
	}
	if dropped.Load() != 3 {
		t.Fatalf("dropped = %d, want 3", dropped.Load())
	}

	// 4. Clearing with nil restores unwrapped console output (logging the same
	// "hot-drop" message now passes through and dropped stays 3) while keeping
	// the Keploy(agent): prefix.
	clearedOut := captureFileOutput(t, &os.Stderr, func() {
		setPrimarySink(os.Stderr)
		unwrapped, err := SetConsoleCoreWrapper(nil)
		if err != nil {
			t.Fatalf("SetConsoleCoreWrapper(nil): %v", err)
		}
		unwrapped.Debug("hot-drop")
		_ = unwrapped.Sync()
	})
	if !strings.Contains(clearedOut, "hot-drop") || !strings.Contains(clearedOut, "Keploy(agent):") {
		t.Fatalf("expected unwrapped hot-drop with preserved prefix after nil wrapper, got:\n%s", clearedOut)
	}
	if dropped.Load() != 3 {
		t.Fatalf("dropped after nil clear = %d, want 3", dropped.Load())
	}
}

func TestSetConsoleCoreWrapper_SingleRedactionAndChildWithFields(t *testing.T) {
	t.Cleanup(func() {
		SetRedactor(nil)
		SetDebugFileSink(nil)
		TestOnlyResetSink()
	})
	TestOnlyResetSink()

	var dropped atomic.Int64
	redactor := &wrapperCountingRedactor{}
	SetRedactor(redactor)

	if _, err := SetConsoleCoreWrapper(func(inner zapcore.Core) zapcore.Core {
		return &dropDebugCore{Core: inner, dropped: &dropped}
	}); err != nil {
		t.Fatalf("SetConsoleCoreWrapper: %v", err)
	}

	out := captureFileOutput(t, &os.Stdout, func() {
		logger, err := ChangeLogLevel(zapcore.DebugLevel)
		if err != nil {
			t.Fatalf("ChangeLogLevel: %v", err)
		}
		// One With call must run RedactField once per field (no double redaction)
		// and carry child fields onto emitted lines.
		child := logger.With(zap.String("component", "ds-agent"), zap.String("secret", "top-secret"))
		if got := redactor.fieldCalls.Load(); got != 2 {
			t.Fatalf("With called RedactField %d times for 2 fields, want 2 (no double redaction)", got)
		}
		child.Debug("hot-drop")
		child.Debug("child-kept")
		_ = child.Sync()
	})
	if strings.Contains(out, "top-secret") {
		t.Fatalf("secret leaked into wrapped child output:\n%s", out)
	}
	if strings.Contains(out, "hot-drop") || dropped.Load() != 1 {
		t.Fatalf("expected child hot-drop to be filtered once (dropped=%d), got:\n%s", dropped.Load(), out)
	}
	if !strings.Contains(out, "ds-agent") || !strings.Contains(out, "child-kept") || !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("child With fields missing on wrapped logger:\n%s", out)
	}
}

func TestSetConsoleCoreWrapper_DebugFileSinkRemainsUnwrapped(t *testing.T) {
	t.Cleanup(func() {
		SetRedactor(nil)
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

	var dropped atomic.Int64
	if _, err := SetConsoleCoreWrapper(func(inner zapcore.Core) zapcore.Core {
		return &dropDebugCore{Core: inner, dropped: &dropped}
	}); err != nil {
		t.Fatalf("SetConsoleCoreWrapper: %v", err)
	}

	var sink *DebugFileSink
	consoleOut := captureFileOutput(t, &os.Stdout, func() {
		base, err := ChangeLogLevel(zapcore.DebugLevel)
		if err != nil {
			t.Fatalf("ChangeLogLevel: %v", err)
		}
		var logger *zap.Logger
		logger, sink = AddDebugFileSink(base, f, 1<<20)
		SetDebugFileSink(sink)
		// Rebuilding after AddDebugFileSink must keep the debug file sink unwrapped.
		logger, err = ChangeLogLevel(zapcore.DebugLevel)
		if err != nil {
			t.Fatalf("ChangeLogLevel after AddDebugFileSink: %v", err)
		}
		logger.Debug("hot-drop")
		logger.Info("always-kept")
		_ = logger.Sync()
		_ = sink.Flush()
	})

	if strings.Contains(consoleOut, "hot-drop") {
		t.Fatalf("console should have filtered hot-drop, got:\n%s", consoleOut)
	}
	fileBytes, err := os.ReadFile(debugPath)
	if err != nil {
		t.Fatalf("read debug file: %v", err)
	}
	if !strings.Contains(string(fileBytes), "hot-drop") || !strings.Contains(string(fileBytes), "always-kept") {
		t.Fatalf("AddDebugFileSink must remain unwrapped and capture hot-drop; got:\n%s", string(fileBytes))
	}
}
