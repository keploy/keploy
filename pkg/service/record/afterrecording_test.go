package record

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type panicRecordHooks struct{ BaseRecordHooks }

func (panicRecordHooks) AfterRecordingComplete(context.Context, *RecordingCompleteContext) error {
	panic("hook boom")
}

// Issue #1867 (review R3-2): the end-of-recording hook runs data-driven work
// (the enterprise Basic-Auth re-key). A panic in it must NOT crash the recorder:
// the recording is already saved and the deferred orphan-revoke runs right after
// this call. "Best-effort" has to cover panics, not just returned errors.
func TestAfterRecordingComplete_RecoversFromHookPanic(t *testing.T) {
	r := &Recorder{
		logger: zap.NewNop(),
		config: &config.Config{Path: t.TempDir()},
		hooks:  panicRecordHooks{},
	}
	// Must return normally rather than propagate the panic.
	r.afterRecordingComplete(context.Background(), "test-set-1")
}

type ctxCaptureHooks struct {
	BaseRecordHooks
	gotErr error
}

func (h *ctxCaptureHooks) AfterRecordingComplete(ctx context.Context, _ *RecordingCompleteContext) error {
	h.gotErr = ctx.Err()
	return nil
}

// Issue #1867 (review R3-1): the recorder context is already cancelled on the
// normal SIGINT stop of an interactive recording. Handing it to the hook forces
// the consumer to ignore it (a footgun). afterRecordingComplete must pass a LIVE
// context so the post-record pass isn't skipped and the consumer can safely honor
// its own cancellation/deadline.
func TestAfterRecordingComplete_PassesLiveContext(t *testing.T) {
	h := &ctxCaptureHooks{}
	r := &Recorder{
		logger: zap.NewNop(),
		config: &config.Config{Path: t.TempDir()},
		hooks:  h,
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // recorder ctx already cancelled, as on a normal stop

	r.afterRecordingComplete(ctx, "test-set-1")

	if h.gotErr != nil {
		t.Fatalf("hook must receive a live (non-cancelled) context; got ctx.Err()=%v", h.gotErr)
	}
}

type ctxEndHooks struct {
	BaseRecordHooks
	onCall      func(ctx context.Context)
	hasDeadline bool
	errAtStart  error
	causeAtEnd  error
}

func (h *ctxEndHooks) AfterRecordingComplete(ctx context.Context, _ *RecordingCompleteContext) error {
	_, h.hasDeadline = ctx.Deadline()
	h.errAtStart = ctx.Err()
	if h.onCall != nil {
		h.onCall(ctx)
		h.causeAtEnd = context.Cause(ctx)
	}
	return nil
}

func newHookRecorder(t *testing.T, logger *zap.Logger, h RecordHooks) *Recorder {
	t.Helper()
	utils.ResetInterruptedAgain()
	utils.ClearInterrupted()
	t.Cleanup(func() { utils.ResetInterruptedAgain(); utils.ClearInterrupted() })
	return &Recorder{
		logger:     logger,
		config:     &config.Config{Path: t.TempDir()},
		hooks:      h,
		waitNotice: 20 * time.Millisecond,
	}
}

// The end-of-recording hook runs the enterprise Basic-Auth re-key, which
// bounds itself by the comparisons it counts. A 30 s deadline on its context
// cut that pass short on a loaded recorder, which left logins redacted and
// failed them (401) at replay, though an idle machine finished the same
// pass. The hook's context carries no deadline.
func TestAfterRecordingComplete_HookContextHasNoDeadline(t *testing.T) {
	h := &ctxEndHooks{}
	r := newHookRecorder(t, zap.NewNop(), h)
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()

	r.afterRecordingComplete(ctx, "test-set-1")

	if h.hasDeadline {
		t.Fatal("the end-of-recording hook's context has a deadline; a clock must not decide how much of the pass runs")
	}
	if h.errAtStart != nil {
		t.Fatalf("the hook's context had ended before the hook ran: %v", h.errAtStart)
	}
}

// saidWithin waits until logs hold a line with snippet, and reports whether
// they came to. The bound is a fail-safe for a stop that never says it.
func saidWithin(logs *observer.ObservedLogs, snippet string) bool {
	return saidTimesWithin(logs, snippet, 1)
}

// saidTimesWithin waits until logs hold n lines with snippet, and reports
// whether they came to. The bound is a fail-safe for a stop that never says
// them.
func saidTimesWithin(logs *observer.ObservedLogs, snippet string, n int) bool {
	deadline := time.Now().Add(30 * time.Second) // bounds only a stop that never says them
	for logs.FilterMessageSnippet(snippet).Len() < n {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
	return true
}

const (
	hookStillSnippet   = "Still running the post-record pass"
	hookOfferSnippet   = "press Ctrl+C again to stop it now"
	hookStoppedSnippet = "Stopping the post-record pass now"
)

// With no clock to end it, the pass is waited for as the stop's other
// unbounded work is: the stop says it is still running and, once the run was
// interrupted, that another interrupt stops it now. That interrupt ends the
// hook's context, and its cause says why, so the hook can say what it leaves.
func TestAfterRecordingComplete_ASecondInterruptAtTheOfferStopsTheHook(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	h := &ctxEndHooks{onCall: func(ctx context.Context) {
		if !saidWithin(logs, hookOfferSnippet) {
			t.Errorf("the stop never offered to end the post-record pass: %v", logs.All())
			return
		}
		if ctx.Err() != nil {
			t.Errorf("the hook's context ended before the user's second interrupt: %v", context.Cause(ctx))
			return
		}
		if !utils.MarkInterruptedAgain() {
			t.Error("the user's press after the offer did not stop the post-record pass")
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(30 * time.Second): // bounds only a press that never ends the hook
			t.Error("the user's press after the offer never ended the hook's context")
		}
	}}
	r := newHookRecorder(t, zap.New(core), h)
	utils.MarkInterrupted() // the stop

	r.afterRecordingComplete(context.Background(), "test-set-1")

	if t.Failed() {
		return
	}
	if !errors.Is(h.causeAtEnd, ErrHookStoppedNow) {
		t.Fatalf("the hook's context ended with cause %v, want %v", h.causeAtEnd, ErrHookStoppedNow)
	}
	if logs.FilterMessageSnippet(hookStillSnippet).Len() == 0 {
		t.Fatalf("the stop never said it waits for the post-record pass: %v", logs.All())
	}
	if logs.FilterMessageSnippet(hookStoppedSnippet).FilterField(zap.String("testSetID", "test-set-1")).Len() != 1 {
		t.Fatalf("the stop did not say once that the second interrupt stopped the pass: %v", logs.All())
	}
	if utils.MarkInterruptedAgain() {
		t.Fatal("the offer to stop the pass still stands after the pass ended")
	}
}

// A pass that ends on its own withdraws the offer as it ends: a later
// interrupt is no answer to a wait that is over.
func TestAfterRecordingComplete_ThePassWithdrawsItsOfferAsItEnds(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	h := &ctxEndHooks{onCall: func(context.Context) {
		if !saidWithin(logs, hookOfferSnippet) {
			t.Errorf("the stop never offered to end the post-record pass: %v", logs.All())
		}
	}}
	r := newHookRecorder(t, zap.New(core), h)
	utils.MarkInterrupted() // the stop

	r.afterRecordingComplete(context.Background(), "test-set-1")

	if utils.MarkInterruptedAgain() {
		t.Fatal("the offer to stop the pass still stands after the pass ended")
	}
	if h.causeAtEnd != nil {
		t.Fatalf("the pass's context ended though no one stopped it: %v", h.causeAtEnd)
	}
}

// A stop that began on its own (the app exited, a record timer) has no
// interrupt to answer: the stop still says it waits for the pass, and offers
// nothing until the user interrupts.
func TestAfterRecordingComplete_SaysItWaitsForThePassWithoutAnInterrupt(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	h := &ctxEndHooks{onCall: func(context.Context) {
		if !saidWithin(logs, hookStillSnippet) {
			t.Errorf("the stop never said it waits for the post-record pass: %v", logs.All())
		}
	}}
	r := newHookRecorder(t, zap.New(core), h)

	r.afterRecordingComplete(context.Background(), "test-set-1")

	if n := logs.FilterMessageSnippet(hookOfferSnippet).Len(); n != 0 {
		t.Fatalf("the stop offered to end the pass %d times with no interrupt to answer: %v", n, logs.All())
	}
	if h.causeAtEnd != nil {
		t.Fatalf("the pass's context ended though no one stopped it: %v", h.causeAtEnd)
	}
}

// A long pass that says nothing reads as a hang: the stop says again, at
// every notice period, that the pass is still running, as the stop's other
// waits do.
func TestAfterRecordingComplete_SaysAtEveryNoticeThatThePassIsStillRunning(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	h := &ctxEndHooks{onCall: func(context.Context) {
		if !saidTimesWithin(logs, hookStillSnippet, 3) {
			t.Errorf("the stop said %d times that it waits for the post-record pass, want one at each of 3 notices: %v",
				logs.FilterMessageSnippet(hookStillSnippet).Len(), logs.All())
		}
	}}
	r := newHookRecorder(t, zap.New(core), h)

	r.afterRecordingComplete(context.Background(), "test-set-1")

	if n := logs.FilterMessageSnippet(hookOfferSnippet).Len(); n != 0 {
		t.Fatalf("the stop offered to end the pass %d times with no interrupt to answer: %v", n, logs.All())
	}
}

// A stop that began on its own (the app exited, a record timer) and is then
// interrupted while the pass runs: the notices after that interrupt offer
// that another one stops the pass now, and it does.
func TestAfterRecordingComplete_AnInterruptDuringThePassBringsTheOffer(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	h := &ctxEndHooks{onCall: func(ctx context.Context) {
		if !saidWithin(logs, hookStillSnippet) {
			t.Errorf("the stop never said it waits for the post-record pass: %v", logs.All())
			return
		}
		if n := logs.FilterMessageSnippet(hookOfferSnippet).Len(); n != 0 {
			t.Errorf("the stop offered to end the pass %d times before any interrupt: %v", n, logs.All())
			return
		}
		utils.MarkInterrupted() // the user's first Ctrl+C, while the pass runs
		if !saidWithin(logs, hookOfferSnippet) {
			t.Errorf("the stop never offered to end the post-record pass after the interrupt: %v", logs.All())
			return
		}
		if ctx.Err() != nil {
			t.Errorf("the hook's context ended before the user's second interrupt: %v", context.Cause(ctx))
			return
		}
		if !utils.MarkInterruptedAgain() {
			t.Error("the user's press after the offer did not stop the post-record pass")
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(30 * time.Second): // bounds only a press that never ends the hook
			t.Error("the user's press after the offer never ended the hook's context")
		}
	}}
	r := newHookRecorder(t, zap.New(core), h)

	r.afterRecordingComplete(context.Background(), "test-set-1")

	if t.Failed() {
		return
	}
	if !errors.Is(h.causeAtEnd, ErrHookStoppedNow) {
		t.Fatalf("the hook's context ended with cause %v, want %v", h.causeAtEnd, ErrHookStoppedNow)
	}
}

// A Ctrl+C that answered an earlier wait's offer (a drain's "press Ctrl+C
// again to stop now") closes utils.StopNow for the rest of the process. The
// post-record pass never offered to stop at that press, so it does not stop
// at it: it runs, says it is running, and makes its own offer. So the pass's
// stop hears only the interrupt after its own offer, while the stop's other
// waits (the drains) select on StopNow. Were the pass to select on StopNow
// too, that earlier press would end it before it compared anything, and every
// Basic-Auth login it would have re-keyed would stay redacted and fail (401)
// at replay.
func TestAfterRecordingComplete_APressAtAnEarlierWaitDoesNotStopThePass(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	h := &ctxEndHooks{onCall: func(ctx context.Context) {
		if !saidWithin(logs, hookOfferSnippet) {
			t.Errorf("the pass never made its own offer: %v", logs.All())
			return
		}
		if ctx.Err() != nil {
			t.Errorf("the pass was stopped by a press it never offered to stop at: %v", context.Cause(ctx))
		}
	}}
	r := newHookRecorder(t, zap.New(core), h)
	utils.MarkInterrupted()             // the stop
	_, withdraw := utils.OfferStopNow() // a drain offers to stop now
	if !utils.MarkInterruptedAgain() {  // the user answers the drain's offer
		t.Fatal("setup: the drain's offer did not take the press")
	}
	withdraw()
	select {
	case <-utils.StopNow():
	default:
		t.Fatal("setup: StopNow is not closed after the press at the drain's offer")
	}

	r.afterRecordingComplete(context.Background(), "test-set-1")

	if h.causeAtEnd != nil {
		t.Fatalf("the pass's context ended with %v, though no press answered its offer", h.causeAtEnd)
	}
	if n := logs.FilterMessageSnippet(hookStoppedSnippet).Len(); n != 0 {
		t.Fatalf("the stop said %d times that it stopped the pass, though no press answered its offer: %v", n, logs.All())
	}
}

// `sudo pkill -f keploy`, as CI stops a recording, reaches keploy twice: once
// directly and once from sudo, which hands its copy on. A copy that comes
// while the pass runs, before the pass has offered to stop, answers no offer,
// so it does not stop the pass: only an interrupt after the pass's own offer
// does. The notices' clock is held, so the offer waits until the row moves it
// on, after the copy.
func TestAfterRecordingComplete_AnInterruptBeforeThePassOffersDoesNotStopIt(t *testing.T) {
	var mu sync.Mutex
	at := time.Unix(1_800_000_000, 0)
	defer utils.SetNoticeClockForTest(func() time.Time { mu.Lock(); defer mu.Unlock(); return at })()
	core, logs := observer.New(zapcore.InfoLevel)
	h := &ctxEndHooks{onCall: func(ctx context.Context) {
		if !saidWithin(logs, hookStillSnippet) {
			t.Errorf("the stop never said it waits for the post-record pass: %v", logs.All())
			return
		}
		if n := logs.FilterMessageSnippet(hookOfferSnippet).Len(); n != 0 {
			t.Errorf("the pass offered to stop %d times before a whole notice period after the stop's signal (the notices' clock is held): %v", n, logs.All())
			return
		}
		if utils.MarkInterruptedAgain() { // sudo's copy of the stop's signal
			t.Error("an offer to stop stood before the pass made its own, so sudo's copy of the stop's signal stopped it")
			return
		}
		// A stop that took the copy ends its notices; five more say it did not.
		if !saidTimesWithin(logs, hookStillSnippet, logs.FilterMessageSnippet(hookStillSnippet).Len()+5) {
			t.Errorf("the stop stopped saying the pass runs after an interrupt that answered no offer: %v", logs.All())
			return
		}
		if ctx.Err() != nil {
			t.Errorf("the pass was stopped by an interrupt that came before its offer: %v", context.Cause(ctx))
			return
		}
		mu.Lock()
		at = at.Add(time.Hour) // a whole notice period after the stop's signal
		mu.Unlock()
		if !saidWithin(logs, hookOfferSnippet) {
			t.Errorf("the pass never made its own offer: %v", logs.All())
			return
		}
		if ctx.Err() != nil {
			t.Errorf("the pass was stopped by an interrupt that came before its offer: %v", context.Cause(ctx))
		}
	}}
	r := newHookRecorder(t, zap.New(core), h)
	utils.MarkInterrupted() // the stop

	r.afterRecordingComplete(context.Background(), "test-set-1")

	if t.Failed() {
		return
	}
	if h.causeAtEnd != nil {
		t.Fatalf("the pass's context ended with %v, though no press answered its offer", h.causeAtEnd)
	}
	if n := logs.FilterMessageSnippet(hookStoppedSnippet).Len(); n != 0 {
		t.Fatalf("the stop said %d times that it stopped the pass, though no press answered its offer: %v", n, logs.All())
	}
}

type hookCtxKey struct{}

type ctxValueHooks struct {
	BaseRecordHooks
	got any
}

func (h *ctxValueHooks) AfterRecordingComplete(ctx context.Context, _ *RecordingCompleteContext) error {
	h.got = ctx.Value(hookCtxKey{})
	return nil
}

// The hook's context drops the recorder context's cancellation and deadline,
// not its values: what the recorder's context carries reaches the hook.
func TestAfterRecordingComplete_HookContextKeepsTheRecordersValues(t *testing.T) {
	h := &ctxValueHooks{}
	r := newHookRecorder(t, zap.NewNop(), h)
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), hookCtxKey{}, "the recorder's value"))
	cancel() // recorder ctx already cancelled, as on a normal stop

	r.afterRecordingComplete(ctx, "test-set-1")

	if h.got != "the recorder's value" {
		t.Fatalf("the hook's context carries %v for the recorder's key, want the recorder's value", h.got)
	}
}

type redactionIncompleteHooks struct {
	BaseRecordHooks
	err      error
	seenInfo []RecordingCompleteContext
}

func (h *redactionIncompleteHooks) AfterRecordingComplete(_ context.Context, info *RecordingCompleteContext) error {
	h.seenInfo = append(h.seenInfo, *info)
	return h.err
}

func TestAfterRecordingComplete_RedactionIncompleteLogsFilesAndClearWarning(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	h := &redactionIncompleteHooks{
		err: &RedactionIncompleteError{
			Err:   errors.New("decode failed on doc 3"),
			Files: []string{"test-set-1/mocks.yaml", "test-set-1/tests/test-1.yaml"},
		},
	}
	r := newHookRecorder(t, zap.New(core), h)

	r.runEndOfRecordingHooks(context.Background(), []string{"test-set-1"}, true, true)

	entries := logs.FilterMessageSnippet("sensitive values may remain in the clear").All()
	if len(entries) != 1 || entries[0].Level != zapcore.ErrorLevel {
		t.Fatalf("expected 1 error log warning about clear secrets, got %v", logs.All())
	}
	files, ok := entries[0].ContextMap()["files"].([]interface{})
	if !ok || len(files) != 2 || files[0] != "test-set-1/mocks.yaml" || files[1] != "test-set-1/tests/test-1.yaml" {
		t.Fatalf("expected affected files in error log, got %#v", entries[0].ContextMap()["files"])
	}
}

func TestRunEndOfRecordingHooks_DrainTimeoutFlushesAndRunsHooks(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	h := &redactionIncompleteHooks{}
	store := &closingMockDB{}
	r := newHookRecorder(t, zap.New(core), h)
	r.mockDB = store

	// When drain times out and non-noop hooks are registered, the store must be
	// flushed/closed and the hook must still run (with DrainTimedOut=true)
	// rather than silently skipping redaction.
	r.runEndOfRecordingHooks(context.Background(), []string{"test-set-1", "test-set-2"}, false, true)

	if store.closes != 1 {
		t.Fatalf("expected mock store to be flushed/closed once before post-record hook, got %d", store.closes)
	}
	if len(h.seenInfo) != 2 {
		t.Fatalf("expected hook to run for both sets on drain timeout, got %d calls: %+v", len(h.seenInfo), h.seenInfo)
	}
	for _, info := range h.seenInfo {
		if !info.DrainTimedOut {
			t.Errorf("expected DrainTimedOut=true for %+v", info)
		}
	}
	if logs.FilterMessageSnippet("flushing in-flight mock store writes").Len() != 1 {
		t.Fatalf("expected drain-timeout flush warning, got %v", logs.All())
	}
}

func TestRunEndOfRecordingHooks_DrainTimeoutCloseFailureWarnsClearSecrets(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	h := &redactionIncompleteHooks{}
	store := &closingMockDB{closeErr: errors.New("flush failed")}
	r := newHookRecorder(t, zap.New(core), h)
	r.mockDB = store

	r.runEndOfRecordingHooks(context.Background(), []string{"test-set-1"}, false, true)

	if len(h.seenInfo) != 0 {
		t.Fatalf("expected hook not to run when flush failed, got %+v", h.seenInfo)
	}
	entries := logs.FilterMessageSnippet("sensitive values may remain in the clear").All()
	if len(entries) != 1 || entries[0].Level != zapcore.ErrorLevel {
		t.Fatalf("expected 1 error log warning about clear secrets, got %v", logs.All())
	}
}

func TestRunEndOfRecordingHooks_StoreWriteFailureSkipsHookAndWarnsClearSecrets(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	h := &redactionIncompleteHooks{}
	r := newHookRecorder(t, zap.New(core), h)

	r.runEndOfRecordingHooks(context.Background(), []string{"test-set-1"}, true, false)

	if len(h.seenInfo) != 0 {
		t.Fatalf("expected hook not to run when store could not write every mock, got %+v", h.seenInfo)
	}
	entries := logs.FilterMessageSnippet("sensitive values may remain in the clear").All()
	if len(entries) != 1 || entries[0].Level != zapcore.ErrorLevel {
		t.Fatalf("expected 1 error log warning about clear secrets, got %v", logs.All())
	}
}

func TestIsRedactionIncomplete(t *testing.T) {
	if _, ok := IsRedactionIncomplete(nil); ok {
		t.Fatal("nil error must not be incomplete")
	}
	if _, ok := IsRedactionIncomplete(errors.New("other")); ok {
		t.Fatal("unrelated error must not be incomplete")
	}
	if files, ok := IsRedactionIncomplete(ErrRedactionIncomplete); !ok || len(files) != 0 {
		t.Fatalf("sentinel error: got (%v, %v), want (nil, true)", files, ok)
	}
	wrapped := &RedactionIncompleteError{Err: errors.New("boom"), Files: []string{"mocks.yaml"}}
	if !errors.Is(wrapped, ErrRedactionIncomplete) {
		t.Fatal("RedactionIncompleteError must match errors.Is(_, ErrRedactionIncomplete)")
	}
	files, ok := IsRedactionIncomplete(wrapped)
	if !ok || len(files) != 1 || files[0] != "mocks.yaml" {
		t.Fatalf("typed error: got (%v, %v), want ([mocks.yaml], true)", files, ok)
	}
}

func TestRunEndOfRecordingHooks_NoHooksRegisteredLogsNoRedactionError(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		hooks                RecordHooks
		recordDrainedCleanly bool
		storeWrote           bool
	}{
		{name: "base hooks store failure", hooks: BaseRecordHooks{}, recordDrainedCleanly: true, storeWrote: false},
		{name: "nil hooks store failure", hooks: nil, recordDrainedCleanly: true, storeWrote: false},
		{name: "base hooks drain timeout", hooks: BaseRecordHooks{}, recordDrainedCleanly: false, storeWrote: true},
		{name: "nil hooks drain timeout", hooks: nil, recordDrainedCleanly: false, storeWrote: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.WarnLevel)
			r := newHookRecorder(t, zap.New(core), tc.hooks)
			r.runEndOfRecordingHooks(context.Background(), []string{"test-set-1"}, tc.recordDrainedCleanly, tc.storeWrote)

			if errs := logs.FilterLevelExact(zapcore.ErrorLevel).All(); len(errs) != 0 {
				t.Fatalf("expected no error logs when no hooks are registered, got %v", errs)
			}
			if warns := logs.FilterLevelExact(zapcore.WarnLevel).All(); len(warns) != 1 {
				t.Fatalf("expected 1 warning log, got %v", warns)
			}
			if logs.FilterMessageSnippet("secret redaction").Len() != 0 {
				t.Fatalf("must not log secret redaction message when no hooks are registered, got %v", logs.All())
			}
		})
	}
}

type rewritingDrainHook struct {
	BaseRecordHooks
	ext      string
	seenInfo []RecordingCompleteContext
}

func (h *rewritingDrainHook) AfterRecordingComplete(_ context.Context, info *RecordingCompleteContext) error {
	h.seenInfo = append(h.seenInfo, *info)
	mockPath := filepath.Join(info.Path, info.TestSetID, "mocks."+h.ext)
	data, err := os.ReadFile(mockPath)
	if err != nil {
		return err
	}
	// Simulate a slow rewrite window (read -> process -> temp write -> atomic rename)
	// so any unsynchronized concurrent writer would lose mocks between read and rename.
	time.Sleep(15 * time.Millisecond)
	rewritten := bytes.ReplaceAll(data, []byte("raw-secret-token"), []byte("redacted-secret!"))
	tmpPath := mockPath + ".rewrite.tmp"
	if err := os.WriteFile(tmpPath, rewritten, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, mockPath); err != nil {
		return err
	}
	if info.DrainTimedOut {
		return &RedactionIncompleteError{
			Err:   errors.New("record drain timed out while writes were still in flight"),
			Files: []string{mockPath},
		}
	}
	return nil
}

func TestRunEndOfRecordingHooks_DrainTimeoutConcurrentWritesLoseNoMocks(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mockFormat string
		fileFormat yaml.Format
		ext        string
	}{
		{name: "yaml", mockFormat: "yaml", fileFormat: yaml.FormatYAML, ext: "yaml"},
		{name: "json", mockFormat: "yaml", fileFormat: yaml.FormatJSON, ext: "json"},
		{name: "gob", mockFormat: "gob", fileFormat: yaml.FormatYAML, ext: "gob"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KEPLOY_MOCK_FORMAT", tc.mockFormat)
			for round := 0; round < 5; round++ {
				base := t.TempDir()
				const set = "drain-race-set"
				store := mockdb.NewWithFormat(zap.NewNop(), base, "mocks", tc.fileFormat)
				store.MockFormat = tc.mockFormat

				ctx := context.Background()
				for i := 0; i < 40; i++ {
					m := &models.Mock{
						Version: models.GetVersion(),
						Kind:    models.HTTP,
						Spec: models.MockSpec{
							HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://dep/seed/" + strconv.Itoa(i)},
							HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"token":"raw-secret-token"}`},
						},
					}
					if err := store.InsertMock(ctx, m, set); err != nil {
						t.Fatalf("seed insert %d failed: %v", i, err)
					}
				}

				core, logs := observer.New(zapcore.WarnLevel)
				hook := &rewritingDrainHook{ext: tc.ext}
				r := newHookRecorder(t, zap.New(core), hook)
				r.config.Path = base
				r.mockDB = store

				stop := make(chan struct{})
				done := make(chan int, 1)
				go func() {
					n := 0
					for i := 0; ; i++ {
						select {
						case <-stop:
							done <- n
							return
						default:
						}
						m := &models.Mock{
							Version: models.GetVersion(),
							Kind:    models.HTTP,
							Spec: models.MockSpec{
								HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://dep/late/" + strconv.Itoa(i)},
								HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"late":` + strconv.Itoa(i) + `}`},
							},
						}
						if err := store.InsertMock(ctx, m, set); err != nil {
							continue
						}
						n++
						time.Sleep(time.Millisecond)
					}
				}()

				time.Sleep(5 * time.Millisecond)
				r.runEndOfRecordingHooks(ctx, []string{set}, false, true)
				close(stop)
				inserted := <-done
				if err := store.Close(); err != nil {
					t.Fatalf("final store close failed: %v", err)
				}

				if len(hook.seenInfo) != 1 || !hook.seenInfo[0].DrainTimedOut {
					t.Fatalf("round %d: expected hook called once with DrainTimedOut=true, got %+v", round, hook.seenInfo)
				}
				entries := logs.FilterMessageSnippet("sensitive values may remain in the clear").All()
				if len(entries) != 1 || entries[0].Level != zapcore.ErrorLevel {
					t.Fatalf("round %d: expected 1 incomplete-redaction error log, got %v", round, logs.All())
				}

				got := 0
				reader := mockdb.NewWithFormat(zap.NewNop(), base, "mocks", tc.fileFormat)
				if err := reader.WalkTestSetMocks(ctx, set, func(m *models.Mock, _, _ bool) {
					if m.Spec.HTTPResp != nil && strings.HasPrefix(m.Spec.HTTPResp.Body, `{"late":`) {
						got++
					}
				}); err != nil {
					t.Fatalf("round %d (%s): walk mocks failed: %v", round, tc.name, err)
				}
				if got < inserted {
					t.Fatalf("round %d (%s): lost %d mocks during drain-timeout rewrite (inserted=%d, on disk=%d)",
						round, tc.name, inserted-got, inserted, got)
				}
			}
		})
	}
}

type wedgedMockLocker struct {
	MockDB
	waits []time.Duration
}

func (w *wedgedMockLocker) LockSetFiles(_ string, wait time.Duration) (func(), bool) {
	w.waits = append(w.waits, wait)
	return nil, false
}

func TestRunEndOfRecordingHooks_SkipsHookWhenWedgedWriterHoldsFileLock(t *testing.T) {
	oldWait := wedgedWriterWait
	wedgedWriterWait = 50 * time.Millisecond
	defer func() { wedgedWriterWait = oldWait }()

	core, logs := observer.New(zapcore.InfoLevel)
	var called int
	hook := &ctxEndHooks{
		onCall: func(context.Context) {
			called++
		},
	}
	r := newHookRecorder(t, zap.New(core), hook)
	locker := &wedgedMockLocker{}
	r.mockDB = locker

	r.runEndOfRecordingHooks(context.Background(), []string{"test-set-0"}, false, true)

	if len(locker.waits) != 1 || locker.waits[0] != 50*time.Millisecond {
		t.Fatalf("LockSetFiles waits = %v, want [50ms]", locker.waits)
	}
	if called != 0 {
		t.Fatalf("AfterRecordingComplete called %d times while writer lock was wedged, want 0", called)
	}
	entries := logs.FilterMessageSnippet("sensitive values may remain in the clear").All()
	if len(entries) != 1 || entries[0].Level != zapcore.ErrorLevel {
		t.Fatalf("expected 1 error log when skipping hook on wedged writer, got %v", logs.All())
	}
}
