package record

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// ErrHookStoppedNow is the cause the end-of-recording hook's context ends
// with when the user stops the pass at the interrupt it offered to stop at
// (RunAfterRecordingHook).
var ErrHookStoppedNow = errors.New("the user stopped the post-record pass at a second interrupt")

// ErrRedactionIncomplete is returned (directly or wrapped, for example in
// *RedactionIncompleteError) by AfterRecordingComplete when post-record
// redaction did not finish and sensitive values may remain in the clear on
// disk. Callers must fail closed: never publish the recording and log clearly
// that secrets may remain in the clear along with any affected files.
var ErrRedactionIncomplete = errors.New("post-record redaction did not complete; sensitive values may remain in the clear")

// RedactionIncompleteError signals that an end-of-recording redaction pass did
// not finish and names the files that may still hold unredacted values.
type RedactionIncompleteError struct {
	Err   error
	Files []string
}

func (e *RedactionIncompleteError) Error() string {
	if e == nil {
		return ErrRedactionIncomplete.Error()
	}
	if e.Err != nil {
		return fmt.Sprintf("%s: %v", ErrRedactionIncomplete.Error(), e.Err)
	}
	return ErrRedactionIncomplete.Error()
}

func (e *RedactionIncompleteError) Unwrap() []error {
	if e == nil {
		return nil
	}
	if e.Err != nil {
		return []error{ErrRedactionIncomplete, e.Err}
	}
	return []error{ErrRedactionIncomplete}
}

// IsRedactionIncomplete reports whether err signals incomplete post-record
// redaction and returns any affected file paths carried by a
// *RedactionIncompleteError.
func IsRedactionIncomplete(err error) (files []string, ok bool) {
	if err == nil {
		return nil, false
	}
	var inc *RedactionIncompleteError
	if errors.As(err, &inc) {
		return inc.Files, true
	}
	if errors.Is(err, ErrRedactionIncomplete) {
		return nil, true
	}
	return nil, false
}

// DefaultAfterRecordingHookTimeout bounds RunAfterRecordingHook so a stalled
// or looping hook cannot block shutdown indefinitely. It is deliberately far
// longer than the old 30s timeout that cut short legitimate passes on loaded
// recorders, while still guaranteeing termination.
const DefaultAfterRecordingHookTimeout = 5 * time.Minute

// afterRecordingHookTimeout is the timeout applied by RunAfterRecordingHook.
// Tests may override it to verify deadline enforcement without waiting minutes.
var afterRecordingHookTimeout = DefaultAfterRecordingHookTimeout

// RunAfterRecordingHook runs hooks.AfterRecordingComplete for info, and
// returns what it returns. keploy record's stop, keploy mock record, and
// keploy mock replay --on-miss record run the hook through it.
//
// The hook's context keeps ctx's values, detaches from ctx's cancellation and
// caller deadline (the recorder's context is already cancelled on the normal
// stop, and the pass must still run), and applies a generous bounded timeout
// (DefaultAfterRecordingHookTimeout) so a stalled hook cannot block shutdown
// forever.
//
// While the hook runs, every `every` it logs that the pass is still running
// (a long pass that says nothing reads as a hang) and, once the run has been
// interrupted, that another interrupt stops it now (utils.StopNowNotice). That
// interrupt ends the hook's context with ErrHookStoppedNow as its cause, and
// the hook is waited for as it returns: it says what it leaves undone.
func RunAfterRecordingHook(ctx context.Context, logger *zap.Logger, hooks RecordHooks, info *RecordingCompleteContext, every time.Duration) error {
	baseCtx := context.WithoutCancel(ctx)
	if timeout := afterRecordingHookTimeout; timeout > 0 {
		var cancelTimeout context.CancelFunc
		baseCtx, cancelTimeout = context.WithTimeout(baseCtx, timeout)
		defer cancelTimeout()
	}
	hookCtx, cancel := context.WithCancelCause(baseCtx)
	defer cancel(nil)
	stop := offerToStopTheHook(logger, info.TestSetID, every, cancel)
	defer stop()
	return hooks.AfterRecordingComplete(hookCtx, info)
}

// offerToStopTheHook gives RunAfterRecordingHook's notices, every `every`
// until stop is called: each says the pass is still running and, from the
// one that makes the offer (utils.StopNowNotice) on, that another interrupt
// stops it now. That interrupt calls cancel with ErrHookStoppedNow. stop
// returns once the notices are over and the offer is withdrawn.
func offerToStopTheHook(logger *zap.Logger, testSetID string, every time.Duration, cancel context.CancelCauseFunc) (stop func()) {
	if logger == nil {
		logger = zap.NewNop()
	}
	done := make(chan struct{})
	exited := make(chan struct{})
	notice := utils.NewStopNowNotice(every)
	go func() {
		defer close(exited)
		defer notice.Withdraw()
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-notice.Interrupt():
				logger.Warn("Stopping the post-record pass now, at the second interrupt: the recording is kept, without what the pass had left to do",
					zap.String("testSetID", testSetID))
				cancel(ErrHookStoppedNow)
				return
			case <-t.C:
			}
			msg := "Still running the post-record pass over the saved recording"
			if notice.Next() {
				msg += "; press Ctrl+C again to stop it now: the recording is then kept without what the pass has left to do"
			}
			logger.Info(msg, zap.String("testSetID", testSetID))
		}
	}()
	return func() {
		close(done)
		<-exited
	}
}
