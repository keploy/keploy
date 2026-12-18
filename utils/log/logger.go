// Package log provides utility functions for logging.
package log

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/utils/linkout"
	"go.keploy.io/server/v3/utils/pathsafe"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

var Emoji = "\U0001F430" + " Keploy:"

// primarySink is the console destination every logger-rebuilding helper
// attaches its core to. nil means "os.Stdout, resolved at write time" — the
// historical default — and RedirectToStderr moves it to os.Stderr.
//
// nil rather than a captured os.Stdout on purpose: os.Stdout is a variable,
// and a test that swaps it for a pipe (which is how the CLI's stdout
// cleanliness is asserted end to end) must see its replacement, not the
// descriptor this package happened to observe at init. Same reason
// utils.JSONWriter resolves its default sink at Write time.
//
// It exists because the helpers below REBUILD the core from scratch. Before
// this, ChangeColorEncoding / ChangeLogLevel / AddMode each hardcoded
// os.Stdout, so any of them running AFTER RedirectToStderr silently undid the
// redirect and put log lines back on stdout — which corrupts every
// machine-readable stdout document keploy emits (`--json`, `keploy report
// --format junit|json`). Verified: `keploy report --format junit --json
// --disable-ansi` printed two INFO lines above the XML because --disable-ansi
// runs ChangeColorEncoding after the redirect.
//
// Guarded by a mutex rather than left as a plain var: the helpers run during
// single-threaded CLI startup, but the race detector runs over the whole
// binary and a package-level var written here and read from a logger rebuild
// elsewhere is exactly the kind of thing that goes unnoticed until it does not.
var (
	primarySinkMu sync.Mutex
	primarySink   *os.File
	primaryPrefix string
)

// commandContext is the command and mode of this CLI invocation. Every logger
// this package builds or rebuilds attaches the command as a structured field,
// and the mode only when it differs from the command, so a line keeps saying
// which command produced it across --debug, --disable-ansi, --json and agent
// mode without repeating the command name as a second field. Guarded by
// commandContextMu for the same reason as the sink state above: CLI startup is
// single-threaded, but the race detector runs the whole binary.
var (
	commandContextMu      sync.Mutex
	commandContextCommand string
	commandContextMode    string
	commandContextFields  []zap.Field
)

func setCommandContext(command, mode string) {
	commandContextMu.Lock()
	defer commandContextMu.Unlock()
	commandContextCommand = command
	commandContextMode = mode
	commandContextFields = commandContextFieldList(command, mode)
}

// commandContextFieldList is the structured context a command attaches: the
// command, and the mode only when it says something the command does not. For
// every command but the agent, CommandLogFields makes the mode the command's
// own name (record, replay, test), so emitting both put
// {"command":"record","mode":"record"} on every line for no information. The
// agent's --mode is the one mode that differs, and the one worth a field.
func commandContextFieldList(command, mode string) []zap.Field {
	if command == "" && mode == "" {
		return nil
	}
	fields := []zap.Field{zap.String("command", command)}
	if mode != "" && mode != command {
		fields = append(fields, zap.String("mode", mode))
	}
	return fields
}

func activeCommandContext() (command, mode string, fields []zap.Field) {
	commandContextMu.Lock()
	defer commandContextMu.Unlock()
	return commandContextCommand, commandContextMode, append([]zap.Field(nil), commandContextFields...)
}

// commandContextCore attaches the command context fields to a logger while
// remembering the unadorned core, so calling WithCommandContext again with the
// same command is a no-op and with a different one replaces the fields rather
// than appending a second copy. It also keeps the marker through logger.With,
// which is what makes an existing logger passed to a later CLI stage
// idempotent.
type commandContextCore struct {
	base    zapcore.Core
	applied zapcore.Core
	fields  []zapcore.Field
	command string
	mode    string
}

func newCommandContextCore(base zapcore.Core, command, mode string, fields []zap.Field) *commandContextCore {
	applied := base
	if len(fields) > 0 {
		applied = base.With(fields)
	}
	return &commandContextCore{
		base:    base,
		applied: applied,
		fields:  fields,
		command: command,
		mode:    mode,
	}
}

func (c *commandContextCore) Enabled(lvl zapcore.Level) bool { return c.applied.Enabled(lvl) }
func (c *commandContextCore) Check(ent zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	return c.applied.Check(ent, ce)
}
func (c *commandContextCore) Write(ent zapcore.Entry, fields []zapcore.Field) error {
	return c.applied.Write(ent, fields)
}
func (c *commandContextCore) Sync() error { return c.applied.Sync() }
func (c *commandContextCore) With(fields []zapcore.Field) zapcore.Core {
	return newCommandContextCore(c.base.With(fields), c.command, c.mode, c.fields)
}

func attachCommandContext(logger *zap.Logger, command, mode string, fields []zap.Field) *zap.Logger {
	if logger == nil {
		return nil
	}
	existing, wrapped := logger.Core().(*commandContextCore)
	if wrapped && existing.command == command && existing.mode == mode && len(fields) > 0 {
		return logger
	}
	base := logger.Core()
	if wrapped {
		base = existing.base
	}
	if len(fields) == 0 {
		if !wrapped {
			return logger
		}
		return logger.WithOptions(zap.WrapCore(func(zapcore.Core) zapcore.Core { return base }))
	}
	return logger.WithOptions(zap.WrapCore(func(zapcore.Core) zapcore.Core {
		return newCommandContextCore(base, command, mode, fields)
	}))
}

// WithCommandContext records command and mode as the active CLI context and
// returns logger carrying them as structured fields: the command, and the mode
// only when it differs from the command (the agent's --mode). Every logger
// subsequently built or rebuilt by this package (ChangeLogLevel,
// RedirectToStderr, AddMode, ChangeColorEncoding) also carries them. Calling it
// again with the same command and mode on the same logger returns the logger
// unchanged.
func WithCommandContext(logger *zap.Logger, command, mode string) *zap.Logger {
	setCommandContext(command, mode)
	_, _, fields := activeCommandContext()
	return attachCommandContext(logger, command, mode, fields)
}

func withActiveCommandContext(logger *zap.Logger) *zap.Logger {
	command, mode, fields := activeCommandContext()
	if len(fields) == 0 {
		return logger
	}
	return attachCommandContext(logger, command, mode, fields)
}

// setPrimarySink records the console destination for subsequent logger
// rebuilds. Not exported: the sink must only ever move as a side effect of a
// helper in this package that also rebuilds the logger.
func setPrimarySink(f *os.File) {
	primarySinkMu.Lock()
	defer primarySinkMu.Unlock()
	primarySink = f
}

func activePrefix() string {
	primarySinkMu.Lock()
	defer primarySinkMu.Unlock()
	if primaryPrefix == "" {
		return Emoji + " "
	}
	return primaryPrefix
}

func setPrimaryPrefix(prefix string) {
	primarySinkMu.Lock()
	defer primarySinkMu.Unlock()
	primaryPrefix = prefix
}

// PrimarySink reports the console destination the logger currently writes to.
//
// Callers that print non-log output — the logo and the version line — write
// through it so they stay on the same side of the stdout/stderr split as the
// logger. Without that the mechanism is only half a mechanism: `keploy report
// --format json` suppresses the logo outright, but any other future
// stdout-is-a-document mode would have to remember to suppress every banner
// individually instead of the split just holding.
func PrimarySink() *os.File {
	primarySinkMu.Lock()
	defer primarySinkMu.Unlock()
	if primarySink == nil {
		return os.Stdout
	}
	return primarySink
}

// TestOnlyResetSink restores the package-level console sink, mode prefix, and
// the shared LogCfg to their process-start values.
//
// RedirectToStderr and ChangeColorEncoding mutate package state that outlives
// a single test, so a test that drives the real CLI flag validation leaves the
// next test in that binary running against a logger pointing at stderr with a
// plain-console encoder. It exists so those tests can t.Cleanup themselves
// instead of being order-dependent, and it is exported only because the
// tests that need it (cli/provider) live in another package — an
// export_test.go cannot reach across that boundary.
//
// NOT FOR PRODUCTION USE, and named so it cannot be reached for by accident.
// Calling it from a running CLI does not rebuild the logger: the live *zap.
// Logger keeps whatever core it was built with (including the debug file
// sink), while the next helper that DOES rebuild — ChangeLogLevel, AddMode,
// ChangeColorEncoding — silently reverts to stdout and to the default
// encoder, undoing any --json / --format json redirect. Nothing in the
// non-test tree calls it; TestNoProductionCallerResetsTheSink pins that.
//
// LogCfg is written under primarySinkMu here because this is the one helper
// that can run from a *_test.go goroutine rather than from single-threaded CLI
// startup, which is where every other writer of LogCfg (New, ChangeLogLevel,
// ChangeColorEncoding) runs.
func TestOnlyResetSink() {
	primarySinkMu.Lock()
	defer primarySinkMu.Unlock()
	primarySink = nil
	primaryPrefix = ""
	setCommandContext("", "")
	LogCfg = defaultLogCfg()
}

// primarySyncer is what every core builder writes to: the console
// (PrimarySink) and this run's log file (logFileWriter). A rebuild (--debug's
// ChangeLogLevel, the agent's AddMode, --disable-ansi's ChangeColorEncoding,
// --json's RedirectToStderr) used to build it on the console alone, which
// left the log with only the lines logged before the flags were read: an
// agent's, none.
func primarySyncer() zapcore.WriteSyncer {
	return zapcore.NewMultiWriteSyncer(zapcore.AddSync(PrimarySink()), logFileWriter{})
}

// logFileSink is this run's log file, the one New opened, which every logger
// writes beside the console; nil while the run keeps none, and once
// CloseLogFile has closed it.
var logFileSink atomic.Pointer[os.File]

// FileCapBytes is how much a log file of keploy's may hold: the debug file
// (KEPLOY_DEBUG_FILE, AddDebugFileSink) and this run's log alike. The run's log
// is in the temp directory, which is often memory (a tmpfs /tmp), and a --debug
// run logs without end.
const FileCapBytes = 100 << 20

// logFileCap is FileCapBytes, which a test lowers.
var logFileCap int64 = FileCapBytes

// logFileCapNote is the log's last line, once it is full.
var logFileCapNote = fmt.Sprintf("keploy stopped writing to this log at its %d MiB cap; the console still has every line.\n", FileCapBytes>>20)

// logFileMode is the mode of this run's log while keploy writes it, and
// logFileSealedMode its mode once it is full (logFileRoom): its owner can
// still read it, and no keploy process writes it again.
const (
	logFileMode       os.FileMode = 0o600
	logFileSealedMode os.FileMode = 0o400
)

// logFileRoom keeps this run's log within logFileCap. The native agent appends
// to the CLI's log (ClientLogFileFlag), so the file holds the other process's
// lines too, which count toward the cap, and only the file tells how many: the
// writer looks at it (one fstat) before every line, so a process that has
// been quiet while the other filled the file knows it is full. When a line
// has no room left beside logFileCapNote, the writer seals the file (it takes
// away the owner's write bit, logFileSealedMode), writes the note, and writes
// nothing more. A process that finds the file sealed writes nothing more
// either, note included: a full log ends with the note, once, whichever
// process filled it, even where its last line was too long to fit and left
// room for shorter ones. Only two processes that fill it at the same instant
// (each looked before the other sealed) can both write a note. A line is
// written whole or not at all. The console still gets every line.
var logFileRoom struct {
	sync.Mutex
	f    *os.File // the log the state below is of
	full bool     // the note is written, or the file is sealed: nothing more is
}

// logFileWriter writes to logFileSink's file as it is at each write, so a
// logger built before the log was closed writes nothing more to it, never an
// error about a closed file. It keeps the file within its cap (logFileRoom).
type logFileWriter struct{}

func (logFileWriter) Write(p []byte) (int, error) {
	f := logFileSink.Load()
	if f == nil {
		return len(p), nil
	}
	r := &logFileRoom
	r.Lock()
	defer r.Unlock()
	if r.f != f {
		r.f, r.full = f, false
	}
	if r.full {
		return len(p), nil
	}
	fi, err := f.Stat()
	if err != nil {
		if errors.Is(err, os.ErrClosed) {
			return len(p), nil
		}
		return 0, err
	}
	if fi.Mode().Perm()&0o200 == 0 {
		r.full = true
		return len(p), nil
	}
	if fi.Size()+int64(len(p))+int64(len(logFileCapNote)) > logFileCap {
		r.full = true
		// Sealed first, so that the other process, which looks before each
		// line, stops at once. A file that cannot be sealed still gets the note.
		_ = f.Chmod(logFileSealedMode)
		if _, err := f.WriteString(logFileCapNote); err != nil && !errors.Is(err, os.ErrClosed) {
			return 0, err
		}
		return len(p), nil
	}
	if _, err := f.Write(p); err != nil && !errors.Is(err, os.ErrClosed) {
		return 0, err
	}
	return len(p), nil
}

func (logFileWriter) Sync() error {
	f := logFileSink.Load()
	if f == nil {
		return nil
	}
	if err := f.Sync(); err != nil && !errors.Is(err, os.ErrClosed) {
		return err
	}
	return nil
}

var LogCfg zap.Config

// IsQuietMode reports whether the global log level has been raised above
// Info (e.g. to Warn or Error by the enterprise CLI's cloud replay).
// Safe to call before New(): an uninitialised LogCfg, whose zero AtomicLevel
// would panic on Level(), returns false.
func IsQuietMode() bool {
	if LogCfg.Level == (zap.AtomicLevel{}) {
		return false
	}
	return LogCfg.Level.Level() > zap.InfoLevel
}

// Redactor rewrites log entries/fields in place to strip secrets before the
// underlying zap core writes them out. Implementations live outside this
// package (enterprise plugs in one that uses its secret detector) so OSS
// keploy stays free of product-specific redaction rules.
//
// There are two redaction hooks because zap fields come in two flavours:
//   - strings we can inspect directly (zap.String, the common case) — those
//     go through RedactEntry / RedactField before encoding, which lets us
//     redact by field NAME as well as value.
//   - everything else (zap.Any over http.Header, protocol structs, byte
//     packets, reflect-marshaled values) — those only exist as text after
//     zap's encoder runs. RedactEncoded operates on that final text, so it
//     catches anything the field-level pass couldn't reach. It sees the
//     line without the reset the encoder may end it with, and a line
//     it changes goes through the encoder's terminal rule again (see
//     redactingWriter), so it may return any text.
//
// Implementations MUST be safe for concurrent use — the methods are called
// on the log hot path from any goroutine.
type Redactor interface {
	RedactEntry(ent *zapcore.Entry)
	RedactField(f *zapcore.Field)
	RedactEncoded(text string) string
}

// redactorHolder wraps Redactor so atomic.Value always stores the same
// concrete type (atomic.Value panics on type changes across Stores).
type redactorHolder struct{ r Redactor }

var globalRedactor atomic.Value

// SetRedactor registers r as the active redactor for every logger built
// by this package. Pass nil to disable. Safe to call at any time; only
// log lines emitted after the call are affected. Registration is
// process-global by design — keploy daemonizes one logger and there is
// no per-logger or per-test scoping. If you need that later, the right
// move is to attach the redactor to the core/writer wrappers at
// construction time rather than reading it from a package var.
func SetRedactor(r Redactor) {
	globalRedactor.Store(redactorHolder{r: r})
}

// RedactText is text as a log line carries it: through the active redactor's
// pass over encoded text (Redactor.RedactEncoded), or as it is with none. For
// text that leaves the process outside a log line, as a log line would.
func RedactText(text string) string {
	if r := loadRedactor(); r != nil {
		return r.RedactEncoded(text)
	}
	return text
}

func loadRedactor() Redactor {
	v := globalRedactor.Load()
	if v == nil {
		return nil
	}
	return v.(redactorHolder).r
}

// redactingCore wraps a zapcore.Core and runs the active Redactor over every
// entry and field before delegating to the inner core. The indirection
// through loadRedactor() means SetRedactor can be called before or after
// logger construction — loggers built with a nil redactor at boot time
// still honor a redactor registered later.
type redactingCore struct {
	zapcore.Core
}

func newRedactingCore(c zapcore.Core) zapcore.Core {
	return &redactingCore{Core: c}
}

// Inner returns the wrapped core. Used by callers that need to compose
// new cores around the same redaction-aware structure (e.g. teeing on a
// second sink with a different level filter) without double-wrapping
// redaction.
func (c *redactingCore) Inner() zapcore.Core {
	return c.Core
}

func (c *redactingCore) With(fields []zapcore.Field) zapcore.Core {
	if r := loadRedactor(); r != nil {
		for i := range fields {
			r.RedactField(&fields[i])
		}
	}
	return &redactingCore{Core: c.Core.With(fields)}
}

// Check must be overridden so the CheckedEntry routes Write back through
// our wrapper rather than the embedded core directly. Without this, the
// embedded ioCore's Check would register itself and bypass redaction.
func (c *redactingCore) Check(ent zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if c.Enabled(ent.Level) {
		return ce.AddCore(ent, c)
	}
	return ce
}

func (c *redactingCore) Write(ent zapcore.Entry, fields []zapcore.Field) error {
	if r := loadRedactor(); r != nil {
		r.RedactEntry(&ent)
		for i := range fields {
			r.RedactField(&fields[i])
		}
	}
	if ent.Level >= zapcore.ErrorLevel {
		observeError(ent)
	}
	return c.Core.Write(ent, fields)
}

// errorObserver is what ObserveErrors set: told of each entry logged at ERROR
// or above.
var errorObserver atomic.Pointer[func(msg string)]

// lastObserved is the entry errorObserver was last told of: an entry a logger
// writes to two of its cores (the console and the debug file) is one entry.
var lastObserved struct {
	sync.Mutex
	at  time.Time
	msg string
}

// ObserveErrors has fn told the message of every entry logged at ERROR or above
// from now on, by any logger this package builds (each writes through a
// redacting core), once per entry, as redacted: the agent counts the
// ERRORs of its start for the CLI that waits for it (utils.NoteBootError). A
// nil fn stops it.
func ObserveErrors(fn func(msg string)) {
	if fn == nil {
		errorObserver.Store(nil)
		return
	}
	errorObserver.Store(&fn)
}

func observeError(ent zapcore.Entry) {
	fn := errorObserver.Load()
	if fn == nil {
		return
	}
	lastObserved.Lock()
	same := ent.Time.Equal(lastObserved.at) && ent.Message == lastObserved.msg
	lastObserved.at, lastObserved.msg = ent.Time, ent.Message
	lastObserved.Unlock()
	if !same {
		(*fn)(ent.Message)
	}
}

// redactingWriter wraps a zapcore.WriteSyncer and runs the active Redactor's
// RedactEncoded pass on every line before it reaches the sink. This is the
// last line of defence for fields that zap encodes via reflection (zap.Any,
// zap.Binary, zap.ByteString) — the field-level pass on Core.Write never
// sees those as strings, but by the time zap calls sink.Write the whole log
// line is a single formatted byte slice we can scan.
//
// It carries the encoder whose lines it writes, because a redactor can undo
// what that encoder made safe for the terminal: enterprise's keeps ESC, '['
// and ';' and maps each digit to a digit and each letter to a letter, which
// turns an SGR colour into a cursor move or a request the terminal answers
// into the user's input. So a line the redactor changed goes through the
// encoder's rule again, with its line ending, and the rule stays the last
// thing to touch a line before the sink. A line it left alone is already
// under the rule. consoleCore pairs the encoder of every logger this package
// builds with a redactingWriter this way, the --disable-ansi one included.
type redactingWriter struct {
	inner zapcore.WriteSyncer
	enc   consoleEncoder
}

func wrapWriter(w zapcore.WriteSyncer, enc consoleEncoder) zapcore.WriteSyncer {
	return &redactingWriter{inner: w, enc: enc}
}

func (w *redactingWriter) Write(p []byte) (int, error) {
	r := loadRedactor()
	if r == nil {
		return w.inner.Write(p)
	}
	// We transform p, hand the result to the sink, and report success in
	// terms of p — the io.Writer contract is "wrote n bytes from p"; the
	// transformation is invisible to the caller. On error, return 0 so
	// the caller can retry the original p without trying to reason about
	// partial writes of redacted text.
	//
	// The redactor sees the line without the reset the encoder ended it
	// with: a redactor that rewrites the value before it, as enterprise's
	// does to the rest of an "Authorization: " line, would rewrite the reset
	// too, into junk text, and the rule puts one back if the line needs it.
	line, text := p, w.enc.withoutEndReset(string(p))
	if redacted := r.RedactEncoded(text); redacted != text {
		out := linePool.Get()
		defer out.Free()
		w.enc.sanitizeRewritten(out, redacted)
		line = out.Bytes()
	}
	if _, err := w.inner.Write(line); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (w *redactingWriter) Sync() error {
	return w.inner.Sync()
}

// defaultLogCfg is the package's baseline zap.Config, factored out of New so
// the rebuild helpers can fall back to it.
func defaultLogCfg() zap.Config {
	cfg := zap.NewDevelopmentConfig()
	cfg.Encoding = "ansiConsole" // Use our custom encoder

	// Customize the encoder config
	cfg.EncoderConfig.EncodeTime = customTimeEncoder
	cfg.EncoderConfig.EncodeLevel = zapcore.CapitalColorLevelEncoder
	cfg.EncoderConfig.EncodeDuration = zapcore.StringDurationEncoder

	cfg.Level = zap.NewAtomicLevelAt(zap.InfoLevel)
	cfg.DisableStacktrace = true
	cfg.EncoderConfig.EncodeCaller = nil
	return cfg
}

// consoleCore builds the core of every logger this package makes: the console
// encoder cfg asks for — the plain one once ChangeColorEncoding has set
// --disable-ansi's "console" encoding, the ANSI one otherwise — writing to ws
// through a redactingWriter that carries the same encoder. Each rebuild takes
// its encoder from LogCfg through here, so one that runs after --disable-ansi
// (ChangeLogLevel, AddMode, RedirectToStderr, a debug file sink) keeps ESC off
// the terminal, as it keeps the sink RedirectToStderr chose.
func consoleCore(cfg zap.Config, ws zapcore.WriteSyncer, level zapcore.LevelEnabler) zapcore.Core {
	return consoleCoreWithPrefix(cfg, ws, level, activePrefix())
}

func consoleCoreWithPrefix(cfg zap.Config, ws zapcore.WriteSyncer, level zapcore.LevelEnabler, prefix string) zapcore.Core {
	var encoder consoleEncoder
	if cfg.Encoding == "console" {
		encoder = newConsoleEncoderWithPrefix(cfg.EncoderConfig, false, prefix)
	} else {
		encoder = newConsoleEncoderWithPrefix(cfg.EncoderConfig, true, prefix)
	}
	return zapcore.NewCore(encoder, wrapWriter(ws, encoder), level)
}

// ensureLogCfg makes the rebuild helpers safe to call before New() has run.
//
// They all build their core from LogCfg.Level, and the zero zap.AtomicLevel
// holds a nil *atomic.Int32 — so a logger built from an untouched LogCfg
// panics on its first Debug/Info call, at the call site rather than here. In
// the real binary New() always runs first, but the helpers are reachable from
// any entry point that has not (and from tests), and a nil-pointer panic
// inside the logger is a spectacularly bad failure mode for a CLI.
func ensureLogCfg() {
	if LogCfg.Level == (zap.AtomicLevel{}) {
		LogCfg = defaultLogCfg()
	}
}

// New builds the run's logger: the console, and beside it the run's log file,
// which it returns.
func New() (*zap.Logger, *os.File, error) {
	return newLogger(true)
}

// NewWithoutFile is New for a run that keeps no log file: one whose stdout is
// a document (--json, `report --format json`), which has no room for the
// `logs:` line that would name it. Nothing is created anywhere, so a run that
// is killed leaves nothing behind.
func NewWithoutFile() (*zap.Logger, error) {
	logger, _, err := newLogger(false)
	return logger, err
}

func newLogger(withFile bool) (*zap.Logger, *os.File, error) {
	// Register the ANSI-friendly encoder
	_ = zap.RegisterEncoder("ansiConsole", func(config zapcore.EncoderConfig) (zapcore.Encoder, error) {
		return NewANSIConsoleEncoder(config), nil
	})

	// The log file is a fresh temp file (LogFilePattern), or, for a native
	// agent, the CLI's (ClientLogFileFlag). A run that cannot create it (a
	// temp directory it may not write, one that is missing) loses the file,
	// not the command: it logs to the console only, and says so once at debug
	// (ChangeLogLevel). An agent that does not take the CLI's says where its
	// own is, and why at debug.
	var logFile *os.File
	var refused, notHanded, err error
	if withFile {
		logFile, refused, notHanded, err = openLogFile()
	}
	var notes []logFileNote
	if refused != nil {
		notes = append(notes, logFileNote{"not appending to the CLI's log", refused.Error()})
	}
	if notHanded != nil {
		notes = append(notes, logFileNote{"not handing this run's log to the user sudo ran keploy for", notHanded.Error()})
	}
	if err != nil {
		notes = append(notes, logFileNote{"keeping no log file; logging to the console only", err.Error()})
	}
	setLogFileNotes(notes)
	logFileSink.Store(logFile)

	LogCfg = defaultLogCfg()
	setPrimaryPrefix("")
	setCommandContext("", "")

	// Build the core with our custom encoder
	core := consoleCore(LogCfg, primarySyncer(), LogCfg.Level)

	logger := zap.New(newRedactingCore(core))
	if refused != nil && logFile != nil {
		logger.Info("this agent keeps a log of its own", zap.String("logs", logFile.Name()))
	}
	return logger, logFile, nil
}

// reattachDebugFileSink wraps logger with a tee branch onto the active
// debug-file sink (registered via SetDebugFileSink), reusing the
// existing buffered + capped writer chain so any in-flight rotation
// state is preserved. No-op when no sink is registered. The branch's
// encoder is the one LogCfg asks for (consoleCore), so the file follows
// --disable-ansi as the console does.
//
// Called by every helper that REBUILDS the core from scratch
// (AddMode, ChangeLogLevel, RedirectToStderr, ChangeColorEncoding) —
// without it, those helpers silently discard the file-sink tee that
// AddDebugFileSink installed at boot, and subsequent debug records
// only land on stdout/stderr. That is the bug that caused the
// keploy-agent's per-test-set agent-debug.log files to come out
// empty even though the rotation primitive was firing correctly:
// the tee was already gone by the time the first BeforeSimulate
// rotation ran.
func reattachDebugFileSink(logger *zap.Logger) *zap.Logger {
	return reattachDebugFileSinkWithPrefix(logger, activePrefix())
}

func reattachDebugFileSinkWithPrefix(logger *zap.Logger, prefix string) *zap.Logger {
	sink := GetDebugFileSink()
	if sink == nil || sink.buffered == nil {
		return logger
	}
	debugCore := newRedactingCore(consoleCoreWithPrefix(LogCfg, sink.buffered, debugSinkLevel{sink.capped}, prefix))
	return logger.WithOptions(zap.WrapCore(func(c zapcore.Core) zapcore.Core {
		return zapcore.NewTee(c, debugCore)
	}))
}

func ChangeLogLevel(level zapcore.Level) (*zap.Logger, error) {
	ensureLogCfg()
	LogCfg.Level = zap.NewAtomicLevelAt(level)
	if level == zap.DebugLevel {
		LogCfg.DisableStacktrace = false
		LogCfg.EncoderConfig.EncodeCaller = zapcore.ShortCallerEncoder
	}

	// Use our custom encoder when building
	core := consoleCore(LogCfg, primarySyncer(), LogCfg.Level)

	logger := withActiveCommandContext(reattachDebugFileSink(zap.New(newRedactingCore(core))))
	if level == zap.DebugLevel {
		for _, n := range takeLogFileNotes() {
			logger.Debug(n.msg, zap.String("reason", n.reason))
		}
	}
	return logger, nil
}

// logFileNote is one thing New could not do with the log file -- take the
// CLI's, create its own -- and why, kept for the first debug-level logger
// (ChangeLogLevel) to say, once: New runs at info level, before --debug is
// read, so a debug line of its own would never show.
type logFileNote struct{ msg, reason string }

var (
	logFileNotesMu sync.Mutex
	logFileNotes   []logFileNote
)

func setLogFileNotes(notes []logFileNote) {
	logFileNotesMu.Lock()
	defer logFileNotesMu.Unlock()
	logFileNotes = notes
}

// takeLogFileNotes returns the notes and clears them, so each is said once.
func takeLogFileNotes() []logFileNote {
	logFileNotesMu.Lock()
	defer logFileNotesMu.Unlock()
	notes := logFileNotes
	logFileNotes = nil
	return notes
}

// RedirectToStderr re-creates the logger writing to stderr instead of stdout,
// and moves the package's shared console sink there so every subsequent
// logger rebuild follows.
//
// Call this for every mode whose STDOUT is a machine-readable document: the
// global --json flag, and `keploy report --format json|junit`. A log line on
// stdout makes that document unparseable.
func RedirectToStderr() (*zap.Logger, error) {
	ensureLogCfg()
	// Move the shared sink FIRST so every later rebuild
	// (ChangeLogLevel / AddMode / ChangeColorEncoding) inherits stderr
	// instead of resetting the logger back onto stdout.
	setPrimarySink(os.Stderr)
	core := consoleCore(LogCfg, primarySyncer(), LogCfg.Level)

	logger := zap.New(newRedactingCore(core))
	return withActiveCommandContext(reattachDebugFileSink(logger)), nil
}

func AddMode(mode string) (*zap.Logger, error) {
	ensureLogCfg()
	cfg := LogCfg
	prefix := fmt.Sprintf("\U0001F430 Keploy(%s): ", mode)
	setPrimaryPrefix(prefix)

	core := consoleCoreWithPrefix(cfg, primarySyncer(), cfg.Level, prefix)

	logger := zap.New(newRedactingCore(core))
	return withActiveCommandContext(reattachDebugFileSinkWithPrefix(logger, prefix)), nil
}

func ChangeColorEncoding() (*zap.Logger, error) {
	ensureLogCfg()
	// For non-color mode, use the plain console encoder: the same terminal
	// safety as the ANSI one, and no ESC reaches the terminal from it. Every
	// later rebuild reads it back from LogCfg (consoleCore).
	LogCfg.Encoding = "console"
	LogCfg.EncoderConfig.EncodeLevel = zapcore.CapitalLevelEncoder

	// Build the core ourselves rather than using LogCfg.Build so the
	// underlying WriteSyncer passes through wrapWriter. zap.Config.Build
	// creates a stock ioCore whose sink we can't reach afterwards, which
	// would mean the post-encode RedactEncoded pass never runs in
	// --disable-ansi mode and non-string zap fields (Any/Binary/Reflect)
	// would leak from that path.
	core := consoleCore(LogCfg, primarySyncer(), LogCfg.Level)
	return withActiveCommandContext(reattachDebugFileSink(zap.New(newRedactingCore(core)))), nil
}

// cappedWriteSyncer wraps a WriteSyncer and stops accepting bytes once
// the running total of accepted bytes reaches cap. Past the cap, Write
// reports success and discards the input — this is intentional so that
// hitting the cap never tears down the logger or causes the goroutine
// logging to error out. The caller queries Capped() at the end of the
// run to learn whether truncation occurred.
//
// The inner WriteSyncer (and its underlying file, if owned) can be
// swapped at runtime via Swap. Used for per-test-set log rotation in
// the keploy-agent: BeforeSimulate flips the file when the test set
// changes. Writes are serialized through s.mu so a concurrent Write
// can't tear into a half-swapped inner.
type cappedWriteSyncer struct {
	mu      sync.Mutex
	inner   zapcore.WriteSyncer
	cap     int64
	written atomic.Int64
	capped  atomic.Bool
}

func newCappedWriteSyncer(inner zapcore.WriteSyncer, cap int64) *cappedWriteSyncer {
	return &cappedWriteSyncer{inner: inner, cap: cap}
}

func (s *cappedWriteSyncer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	written := s.written.Load()
	if written >= s.cap {
		s.capped.Store(true)
		return len(p), nil
	}
	remaining := s.cap - written
	if int64(len(p)) > remaining {
		n, err := s.inner.Write(p[:remaining])
		s.written.Add(int64(n))
		s.capped.Store(true)
		// Report we accepted the full slice so zap doesn't retry; the
		// overflow is intentionally dropped.
		return len(p), err
	}
	n, err := s.inner.Write(p)
	s.written.Add(int64(n))
	return n, err
}

func (s *cappedWriteSyncer) Sync() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.Sync()
}

func (s *cappedWriteSyncer) Capped() bool   { return s.capped.Load() }
func (s *cappedWriteSyncer) Written() int64 { return s.written.Load() }

// swap atomically replaces the inner WriteSyncer and resets the cap
// counters. Called by DebugFileSink.Swap after the upstream buffer has
// been flushed; bytes written before swap are guaranteed to land in
// the OLD inner because this method holds the write mutex.
func (s *cappedWriteSyncer) swap(inner zapcore.WriteSyncer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inner = inner
	s.written.Store(0)
	s.capped.Store(false)
}

// debugSinkLevel is the level filter of the debug-file branch: every level from
// Debug up, for as long as the file has room.
//
// Once the cap trips, cappedWriteSyncer throws away every byte it is handed. But
// zap encodes a record before any writer sees it, and encoding is most of what a
// record costs, so a branch left enabled past the cap keeps paying that cost for
// output that is dropped. A hot path that logs at Debug fills the file early in
// a run and then spends the rest of it formatting records nobody can read.
//
// Reporting the branch disabled lets zap's level check skip it before encoding,
// so a record costs nothing on a full sink. (A logger.With still adds its fields
// to the branch, as it must: a Swap can re-enable the branch later, and the
// child logger has to carry its fields into the new file.) Swap resets the cap,
// which re-enables it.
type debugSinkLevel struct{ capped *cappedWriteSyncer }

func (l debugSinkLevel) Enabled(lvl zapcore.Level) bool {
	if lvl < zapcore.DebugLevel {
		return false
	}
	return l.capped == nil || !l.capped.Capped()
}

// DebugFileSink is the caller-side handle for the debug-level file sink
// attached by AddDebugFileSink. It owns the buffered + capped writer
// chain in front of the underlying file. Flush before closing the file
// to guarantee all in-flight bytes hit disk.
//
// The mu mutex serializes Swap against itself; concurrent Writes through
// the buffered/capped chain are still safe via cappedWriteSyncer.mu.
type DebugFileSink struct {
	mu       sync.Mutex
	capped   *cappedWriteSyncer
	buffered *zapcore.BufferedWriteSyncer
	// rootDir and baseName are captured once, from the file the sink was
	// created with, and are NEVER reassigned: they are the anchor every
	// rotation target is resolved against. Deriving them from the live
	// path instead would mean a mis-set live path re-anchors the sink and
	// then validates the new target against itself, which is no check at
	// all.
	rootDir      string
	baseName     string
	originPath   string   // path currently being written to (informational)
	currentScope string   // last scope value seen by RotateForScope (e.g. test-set ID); empty for the original file
	owned        *os.File // file THIS sink opened during rotation (nil ⇒ the caller-supplied original, which the caller closes)
}

// Flush flushes the in-memory write buffer to the underlying file.
// Call before closing the file at the end of a run.
func (s *DebugFileSink) Flush() error {
	if s == nil || s.buffered == nil {
		return nil
	}
	return s.buffered.Sync()
}

// Capped reports whether the sink dropped any bytes due to its cap.
// Call after Flush at end-of-run to populate bundle metadata.
func (s *DebugFileSink) Capped() bool {
	if s == nil || s.capped == nil {
		return false
	}
	return s.capped.Capped()
}

// Written reports how many bytes were successfully written to the file.
func (s *DebugFileSink) Written() int64 {
	if s == nil || s.capped == nil {
		return 0
	}
	return s.capped.Written()
}

// OpenDebugFile opens path, the file KEPLOY_DEBUG_FILE names, for the debug
// log: made if it is not there, truncated if it is, and only inside the
// folder it is in. A link at path whose target stays in that folder is
// followed; one with an absolute target, or one that climbs out by "..", is
// refused with why (os.Root), and nothing is written where it leads. In
// keploy's agent container that folder is /keploy-host, the host's keploy
// folder, whose files come with the repository keploy runs in: a link a
// cloned repository carries there would otherwise have the agent truncate
// and write a file of the container's, or of a folder the host mounts into
// it. RotateForScope keeps every later file inside the same folder. A link
// out is said plainly (linkout.Error), not in os.Root's words.
func OpenDebugFile(path string) (*os.File, error) {
	dir, name := filepath.Dir(path), filepath.Base(path)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	f, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		if out := linkout.Explain(root, dir, name, debugLogRefusal(name, dir), err); out != nil {
			return nil, out
		}
		return nil, err
	}
	return f, nil
}

// debugLogRefusal is what keploy says for any refusal of the debug log name,
// a path inside the folder dir.
func debugLogRefusal(name, dir string) string {
	return fmt.Sprintf("the debug log %q is written only inside %q", name, dir)
}

// AddDebugFileSink returns a new logger that, in addition to whatever
// sinks the input logger already had, writes every debug-level-or-above
// entry to file via a 256 KiB buffered, capBytes-capped pipeline. Used
// by `keploy cloud replay` to capture the full debug stream for the
// support bundle without lifting the console level.
//
// The new sink is composed alongside the input logger's existing core
// via zapcore.NewTee. Each branch keeps its own level filter (the
// existing console core honors LogCfg.Level; the new debug-file core
// is locked at DebugLevel). The new branch is wrapped in its own
// redactingCore so field-level redaction runs before bytes hit the
// file, and the writer is wrapped in redactingWriter so post-encode
// redaction catches non-string fields rendered via reflection. Its
// encoder is the one LogCfg asks for (consoleCore), so under --disable-ansi
// no ESC reaches the file either.
//
// Caller owns `file`. Call DebugFileSink.Flush before closing the file
// at end-of-run.
func AddDebugFileSink(logger *zap.Logger, file *os.File, capBytes int64) (*zap.Logger, *DebugFileSink) {
	if logger == nil || file == nil {
		return logger, nil
	}
	if capBytes <= 0 {
		capBytes = FileCapBytes
	}
	capped := newCappedWriteSyncer(zapcore.AddSync(file), capBytes)
	// FlushInterval defaults to 30s in zap, which is too coarse: a
	// short test set (e.g. 2 test cases finishing in < 30s) can write
	// less than the 256 KiB buffer size and never trigger an
	// auto-flush. If the agent process is then killed by
	// docker-compose teardown before main's defer runs Flush(), the
	// buffered bytes are LOST and the per-test-set file ends up
	// empty. 1s keeps the buffering performance benefit while
	// bounding data-loss-on-crash to ~1s of records.
	buffered := &zapcore.BufferedWriteSyncer{WS: capped, Size: 256 << 10, FlushInterval: time.Second}
	debugCore := newRedactingCore(consoleCore(LogCfg, buffered, debugSinkLevel{capped}))
	contextCore, wrapped := logger.Core().(*commandContextCore)
	newLogger := logger.WithOptions(zap.WrapCore(func(c zapcore.Core) zapcore.Core {
		consoleBranch := c
		if wrapped {
			// Lift the context wrapper above the tee so both branches carry
			// the command fields once instead of the file branch losing them.
			consoleBranch = contextCore.base
		}
		tee := zapcore.NewTee(consoleBranch, debugCore)
		if wrapped && len(contextCore.fields) > 0 {
			return newCommandContextCore(tee, contextCore.command, contextCore.mode, contextCore.fields)
		}
		return tee
	}))
	return newLogger, &DebugFileSink{
		capped:     capped,
		buffered:   buffered,
		rootDir:    filepath.Dir(file.Name()),
		baseName:   filepath.Base(file.Name()),
		originPath: file.Name(),
	}
}

// Swap atomically swaps the underlying file the sink writes to.
// Buffered writes are flushed to the previous file before the swap, and
// the cap-tripped state is reset.
//
// Ownership: the caller opens newFile and keeps ownership of it — Swap
// never closes it. A file the SINK itself opened (during a previous
// RotateForScope) is closed here, because the caller has no handle on
// it and could not close it itself.
//
// Swap does not move the sink's rotation anchor: RotateForScope keeps
// resolving against the directory the sink was created with, so a swap
// to a file elsewhere cannot relocate future per-scope files.
//
// Concurrent log Writes are safe — they serialize through the inner
// cappedWriteSyncer's mutex, so no record can land half-written
// across the swap boundary.
func (s *DebugFileSink) Swap(newFile *os.File) error {
	if s == nil || s.capped == nil || s.buffered == nil || newFile == nil {
		return fmt.Errorf("debug file sink: swap called on uninitialized sink or nil file")
	}
	s.mu.Lock()
	if err := s.buffered.Sync(); err != nil {
		s.mu.Unlock()
		return fmt.Errorf("debug file sink: flush before swap: %w", err)
	}
	s.capped.swap(zapcore.AddSync(newFile))
	s.originPath = newFile.Name()
	prev := s.owned
	s.owned = nil
	s.mu.Unlock()
	// Close after the swap so no in-flight write can land on a closed fd.
	if prev != nil {
		_ = prev.Close()
	}
	return nil
}

// validateScope rejects any scope that is not a single, self-contained
// path segment. RotateForScope interpolates the scope into a filesystem
// path and opens the result with O_TRUNC, so an unvalidated value is an
// arbitrary-file-truncate primitive: the agent takes the test set ID
// straight off its HTTP API (HandleBeforeTestSetCompose json-decodes it
// out of the request body) and keploy commonly runs as root for its
// eBPF hooks.
//
// The rules live in utils/pathsafe so this and MockYaml.DeleteMocksForSet
// — the other place a test set ID reaches the filesystem — enforce ONE
// definition instead of two hand-maintained copies. An empty scope is
// valid here (it means "rotate back to the origin file"), which is the
// one point on which the two call sites differ.
func validateScope(scope string) error {
	if err := pathsafe.ValidateSingleSegment(scope, true); err != nil {
		return fmt.Errorf("debug file sink: rejecting scope: %w", err)
	}
	return nil
}

// RotateForScope swaps the sink to a per-scope file under the directory
// the sink was created in. Scope semantics are caller-defined; for the
// keploy-agent debug log this is the test set ID, and the resulting
// path is "<rootDir>/<scope>/<basename>" — e.g. a sink created on
// "/keploy-host/agent-debug.log" with scope "test-set-3" yields
// "/keploy-host/test-set-3/agent-debug.log".
//
// On the first call with a given scope, the new directory is created,
// the new file is opened (truncated), the buffered writer is flushed
// to the previous file, the inner writer is swapped, and the previous
// file is closed — unless it is the caller-supplied original, which
// stays open because the caller owns it. Repeated calls with the same
// scope are no-ops. An empty scope rotates back to the origin file.
//
// Containment is enforced by the OS, not by string inspection. Every
// filesystem operation goes through an os.Root opened on the sink's
// immutable root directory, which refuses any component that resolves
// outside it — including a pre-existing symlink planted in the debug
// log directory, which a lexical Abs/Clean/Rel check happily follows.
// That matters because the debug log directory is the user's keploy
// folder (bind-mounted into the agent container), so its contents are
// repo-controlled while the scope arrives over the agent's HTTP API.
// The scope is additionally required to be a single path segment (see
// validateScope), rejected with an error naming it — never silently
// rewritten.
//
// All errors are returned to the caller — typical caller logs at warn
// and proceeds without rotation rather than failing the surrounding
// operation. The method is concurrency-safe: parallel calls serialize
// through the sink mutex.
func (s *DebugFileSink) RotateForScope(scope string) error {
	if s == nil {
		return nil
	}
	// Validate before touching any state: an invalid scope must neither
	// reach the filesystem nor be recorded as currentScope (which would
	// make the next call with the same value a silent no-op).
	if err := validateScope(scope); err != nil {
		return err
	}
	s.mu.Lock()
	if scope == s.currentScope {
		s.mu.Unlock()
		return nil
	}
	rootDir, baseName := s.rootDir, s.baseName
	s.mu.Unlock()

	if rootDir == "" || baseName == "" {
		return fmt.Errorf("debug file sink: root directory unset; cannot derive scoped path")
	}

	// os.Root confines every path operation below to rootDir: components
	// that traverse out ("..") and symlinks that point out are refused by
	// the kernel-level resolution, so neither the mkdir nor the O_TRUNC
	// open can touch a file outside the debug log directory.
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return fmt.Errorf("debug file sink: opening debug log directory %q: %w", rootDir, err)
	}
	defer func() { _ = root.Close() }()

	rel := baseName
	if scope != "" {
		// Single segment by construction (validateScope), so one Mkdir is
		// enough — no MkdirAll walking caller-controlled components.
		if err := root.Mkdir(scope, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("debug file sink: mkdir %q in %q: %w", scope, rootDir, err)
		}
		rel = filepath.Join(scope, baseName)
	}
	newFile, err := root.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		if out := linkout.Explain(root, rootDir, rel, "debug file sink: "+debugLogRefusal(rel, rootDir), err); out != nil {
			return out
		}
		return fmt.Errorf("debug file sink: open %q under %q: %w", rel, rootDir, err)
	}

	s.mu.Lock()
	if err := s.buffered.Sync(); err != nil {
		s.mu.Unlock()
		_ = newFile.Close()
		return fmt.Errorf("debug file sink: flush before swap: %w", err)
	}
	s.capped.swap(zapcore.AddSync(newFile))
	s.originPath = newFile.Name()
	s.currentScope = scope
	prev := s.owned
	s.owned = newFile
	s.mu.Unlock()
	// Close the file we replaced AFTER the swap, so no concurrent write
	// can land on a closed descriptor. prev is nil on the first rotation:
	// that file belongs to the caller of AddDebugFileSink. Without this,
	// every rotation leaked a descriptor until the GC ran os.File's
	// finalizer, and the scope is caller-supplied, so a burst of distinct
	// scopes walked the agent's descriptor table up.
	if prev != nil {
		_ = prev.Close()
	}
	return nil
}

// CurrentScope reports the scope currently in effect (last value
// passed to RotateForScope), or "" if no rotation has happened.
func (s *DebugFileSink) CurrentScope() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.currentScope
}

// globalSinkHolder lets atomic.Value store the same concrete type for
// the package-wide debug file sink (atomic.Value panics on type
// changes across Stores).
type globalSinkHolder struct{ s *DebugFileSink }

var globalSink atomic.Value

// SetDebugFileSink registers s as the package-wide active debug file
// sink. Subsequent calls to DebugFileSink() return s. Pass nil to
// clear. Used by main entrypoints to publish the sink so cross-package
// helpers (e.g. RotateDebugFileForTestSet) can reach it without an
// explicit dependency injection chain.
func SetDebugFileSink(s *DebugFileSink) {
	globalSink.Store(globalSinkHolder{s: s})
}

// GetDebugFileSink returns the package-wide active sink registered by
// SetDebugFileSink, or nil when none is registered.
func GetDebugFileSink() *DebugFileSink {
	v := globalSink.Load()
	if v == nil {
		return nil
	}
	return v.(globalSinkHolder).s
}

// RotateDebugFileForTestSet is the package-level convenience helper
// the keploy-agent's BeforeSimulate route handler calls when a new
// test set begins. It locates the active sink (if any) and rotates
// to a per-test-set scope. Errors are returned for the caller to log;
// they are never fatal — log capture is a best-effort observability
// feature.
func RotateDebugFileForTestSet(testSetID string) error {
	sink := GetDebugFileSink()
	if sink == nil {
		return nil
	}
	return sink.RotateForScope(testSetID)
}
