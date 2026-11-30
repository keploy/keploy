package log

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type debugSamplingTestRedactor struct {
	entries atomic.Int64
}

func (r *debugSamplingTestRedactor) RedactEntry(_ *zapcore.Entry) { r.entries.Add(1) }
func (r *debugSamplingTestRedactor) RedactField(_ *zapcore.Field) {}
func (r *debugSamplingTestRedactor) RedactEncoded(s string) string {
	return s
}

func TestWrapDebugSampling_SamplesDebugAndPreservesHigherLevels(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	logger := zap.New(WrapDebugSampling(core, time.Hour, 3, 10))

	for range 25 {
		logger.Debug("hot debug line")
	}
	for range 10 {
		logger.Debug("other debug line")
	}
	for range 25 {
		logger.Info("important info")
		logger.Warn("important warn")
		logger.Error("important error")
	}

	if got := logs.FilterMessage("hot debug line").Len(); got != 5 {
		t.Fatalf("hot debug line logged %d times, want 5 (first 3 + 13th + 23rd)", got)
	}
	if got := logs.FilterMessage("other debug line").Len(); got != 3 {
		t.Fatalf("other debug line logged %d times, want 3 (first 3)", got)
	}
	if got := logs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 25 {
		t.Fatalf("Info lines = %d, want 25 (must never be sampled)", got)
	}
	if got := logs.FilterLevelExact(zapcore.WarnLevel).Len(); got != 25 {
		t.Fatalf("Warn lines = %d, want 25 (must never be sampled)", got)
	}
	if got := logs.FilterLevelExact(zapcore.ErrorLevel).Len(); got != 25 {
		t.Fatalf("Error lines = %d, want 25 (must never be sampled)", got)
	}

	// Child logger created via With shares Debug sampling and still passes Info unsampled.
	child := logger.With(zap.String("component", "proxy"))
	for range 20 {
		child.Debug("child hot debug")
		child.Info("child info")
	}
	if got := logs.FilterMessage("child hot debug").Len(); got != 4 {
		t.Fatalf("child hot debug logged %d times, want 4 (first 3 + 13th)", got)
	}
	if got := logs.FilterMessage("child info").Len(); got != 20 {
		t.Fatalf("child info logged %d times, want 20", got)
	}

	// Non-positive tick or first leaves core unsampled.
	rawCore, rawLogs := observer.New(zapcore.DebugLevel)
	unsampled := zap.New(WrapDebugSampling(rawCore, 0, 1, 0))
	for range 10 {
		unsampled.Debug("no-op")
	}
	if got := rawLogs.Len(); got != 10 {
		t.Fatalf("disabled WrapDebugSampling logged %d, want 10", got)
	}
}

func TestEnableDebugSampling_SkipsRedactionSurvivesRebuildsAndLeavesDebugFileUnsampled(t *testing.T) {
	t.Cleanup(TestOnlyResetSink)
	t.Cleanup(func() { SetRedactor(nil) })

	dir := t.TempDir()
	consolePath := filepath.Join(dir, "console.log")
	consoleFile, err := os.Create(consolePath)
	if err != nil {
		t.Fatalf("create console file: %v", err)
	}
	t.Cleanup(func() { _ = consoleFile.Close() })
	setPrimarySink(consoleFile)

	redactor := &debugSamplingTestRedactor{}
	SetRedactor(redactor)

	if _, err := EnableDebugSampling(time.Hour, 2, 0); err != nil {
		t.Fatalf("EnableDebugSampling: %v", err)
	}
	logger, err := ChangeLogLevel(zapcore.DebugLevel)
	if err != nil {
		t.Fatalf("ChangeLogLevel: %v", err)
	}
	// Attach a debug file sink: console is sampled, debug file stays unsampled.
	debugFilePath := filepath.Join(dir, "debug.log")
	debugFile, err := os.Create(debugFilePath)
	if err != nil {
		t.Fatalf("create debug file: %v", err)
	}
	t.Cleanup(func() { _ = debugFile.Close() })
	logger, sink := AddDebugFileSink(logger, debugFile, FileCapBytes)

	for range 20 {
		logger.Debug("burst-after-change-level")
	}
	for range 5 {
		logger.Warn("warn-after-change-level")
	}
	if err := sink.Flush(); err != nil {
		t.Fatalf("flush debug file sink: %v", err)
	}

	consoleBytes, err := os.ReadFile(consolePath)
	if err != nil {
		t.Fatalf("read console file: %v", err)
	}
	consoleText := string(consoleBytes)
	if got := strings.Count(consoleText, "burst-after-change-level"); got != 2 {
		t.Fatalf("console got %d burst debug lines, want 2", got)
	}
	if got := strings.Count(consoleText, "warn-after-change-level"); got != 5 {
		t.Fatalf("console got %d warn lines, want 5", got)
	}

	debugFileBytes, err := os.ReadFile(debugFilePath)
	if err != nil {
		t.Fatalf("read debug file: %v", err)
	}
	if got := strings.Count(string(debugFileBytes), "burst-after-change-level"); got != 20 {
		t.Fatalf("debug file sink got %d debug lines, want all 20 unsampled", got)
	}

	// Rebuild via AddMode and ChangeColorEncoding without a debug file sink:
	// dropped debug lines must not even invoke the redactor.
	SetDebugFileSink(nil)
	redactor.entries.Store(0)
	modeLogger, err := AddMode("agent")
	if err != nil {
		t.Fatalf("AddMode: %v", err)
	}
	for range 30 {
		modeLogger.Debug("burst-after-add-mode")
	}
	if got := redactor.entries.Load(); got != 2 {
		t.Fatalf("redactor ran %d times across 30 identical debug lines after AddMode, want 2 (dropped lines must skip redaction)", got)
	}

	redactor.entries.Store(0)
	plainLogger, err := ChangeColorEncoding()
	if err != nil {
		t.Fatalf("ChangeColorEncoding: %v", err)
	}
	for range 30 {
		plainLogger.Debug("burst-after-color-encoding")
	}
	if got := redactor.entries.Load(); got != 2 {
		t.Fatalf("redactor ran %d times across 30 identical debug lines after ChangeColorEncoding, want 2", got)
	}

	// Disabling restores full Debug emission.
	redactor.entries.Store(0)
	offLogger, err := EnableDebugSampling(0, 0, 0)
	if err != nil {
		t.Fatalf("disable EnableDebugSampling: %v", err)
	}
	for range 10 {
		offLogger.Debug("burst-after-disable")
	}
	if got := redactor.entries.Load(); got != 10 {
		t.Fatalf("redactor ran %d times after disabling sampling, want 10", got)
	}
}
