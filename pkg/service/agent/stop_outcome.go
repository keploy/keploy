package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/models"
	kdocker "go.keploy.io/server/v3/pkg/platform/docker"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// stopOutcomeTimeout bounds the write leaveStopOutcome makes as the agent is
// stopped. It runs on the signal goroutine AHEAD of the agent's shutdown
// (utils.RegisterPreCancelHook), so a proxy that never answered would hold
// that shutdown until compose kills the container -- which loses the account
// anyway, and the agent's own teardown with it. Well inside the 10s compose
// gives a service to stop before it kills it.
const stopOutcomeTimeout = 3 * time.Second

// stopOutcomePath is where this agent leaves its replay's outcome as it is
// stopped, or "" where it leaves none.
//
// Only a containerised agent serving a mock replay leaves one. Under docker
// compose the agent is a service in the project, and compose stops every
// service the moment the app exits -- before the CLI can ask the agent what it
// served and missed, which is the whole of what a replay proves. So the agent
// says it on its way out, into its own container, where the CLI reads it back
// before its teardown removes the container (pkg/client/app). A native agent
// is asked over HTTP before it is stopped, and must not write into the host's
// /tmp.
func stopOutcomePath(opts models.SetupOptions) string {
	if opts.IsDocker && opts.MockMode && opts.Mode == models.MODE_TEST {
		return kdocker.AgentOutcomeFile
	}
	return ""
}

// armStopOutcome has this agent leave its replay's outcome at path as it is
// stopped: onStop (utils.RegisterPreCancelHook) runs the write ahead of the
// agent's shutdown. Whatever a previous run left there is cleared first, for
// the same reason as the readiness file: a container that is restarted
// rather than recreated keeps its /tmp, and the last run's account would
// stand in for this one.
func (a *Agent) armStopOutcome(path string, onStop func(func())) {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		a.logger.Debug("failed to remove a stale replay outcome", zap.String("path", path), zap.Error(err))
	}
	onStop(func() { a.leaveStopOutcome(path) })
}

// leaveStopOutcome writes the replay's outcome to path, giving up after
// stopOutcomeTimeout. A failure is only logged: the CLI that finds no file
// reports the outcome as unknown, which is the truth.
//
// Only the reads run on their own goroutine, and it is abandoned on giving up;
// the file is written here or not at all. A proxy that answers after the
// give-up, while the shutdown goes on, must not leave an account behind it for
// the CLI to read as this replay's.
func (a *Agent) leaveStopOutcome(path string) {
	ctx, cancel := context.WithTimeout(context.Background(), stopOutcomeTimeout)
	defer cancel()
	type read struct {
		body []byte
		err  error
	}
	done := make(chan read, 1)
	go func() {
		body, err := a.readStopOutcome(ctx)
		done <- read{body, err}
	}()
	select {
	case r := <-done:
		err := r.err
		if err == nil {
			err = writeFileWhole(path, r.body)
		}
		if err != nil {
			a.logger.Warn("could not leave what this replay served and missed for keploy to read",
				zap.String("path", path), zap.Error(err))
			return
		}
		a.logger.Debug("left what this replay served and missed for keploy to read", zap.String("path", path))
	case <-ctx.Done():
		a.logger.Warn("gave up leaving what this replay served and missed for keploy to read",
			zap.String("path", path), zap.Duration("after", stopOutcomeTimeout))
	}
}

// writeStopOutcome reads what the replay served and missed and writes it to
// path as a models.MockOutcome.
func (a *Agent) writeStopOutcome(ctx context.Context, path string) error {
	body, err := a.readStopOutcome(ctx)
	if err != nil {
		return err
	}
	return writeFileWhole(path, body)
}

// readStopOutcome reads what the replay served and missed, encoded as a
// models.MockOutcome. Both reads drain, exactly as the CLI's own end-of-run
// reads do: this is the last time they are made.
func (a *Agent) readStopOutcome(ctx context.Context) ([]byte, error) {
	// The windows say which test ran when, and with what verdict; the CLI
	// cannot ask a stopped agent for them. Read first: closing a test whose
	// process went away charges its misses, which the miss read below must
	// then see.
	windows, err := a.FinalScopeWindows(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to read what each test of this replay did: %w", err)
	}
	// Under the proven switch the agent then finishes its end of the run
	// (its hooks' AfterTestRun), as the CLI has it do where it can still
	// reach the agent (the mock service's settleRun), before the reads the
	// verdict rests on: an enterprise agent writes the row of each process
	// of the run it saw off the run's clock, the last test's among them.
	// The account says whether it did (MockOutcome.Settled): a CLI under
	// the switch does not judge a run without that word.
	settled, settleErr := false, ""
	if provenswitch.On() {
		if err := ActiveHooks.AfterTestRun(ctx, "", nil, models.TestCoverage{}); err != nil {
			settleErr = err.Error()
			a.logger.Warn("keploy's agent did not finish checking the replay's tests as it stopped, so keploy will not judge them", zap.Error(err))
		} else {
			settled = true
		}
	}
	consumed, err := a.GetConsumedMocks(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to read the mocks this replay served: %w", err)
	}
	filteredConsumed := consumed
	for i := range consumed {
		if consumed[i].NoticeOnly {
			filteredConsumed = make([]models.MockState, 0, len(consumed)-1)
			for _, st := range consumed {
				if !st.NoticeOnly {
					filteredConsumed = append(filteredConsumed, st)
				}
			}
			break
		}
	}
	consumed = filteredConsumed
	missCtx := ctx
	if provenswitch.On() {
		missCtx = models.WithSetEndRead(ctx)
	}
	missed, err := a.GetMockErrors(missCtx)
	missedUnread := ""
	if errors.Is(err, models.ErrUnmatchedCallsUnread) {
		// What was read is kept, and the account says it may be short, and
		// why (the reader names ErrUnmatchedCallsUnread itself).
		missedUnread = models.UnreadCause(err)
	} else if err != nil {
		return nil, fmt.Errorf("failed to read the calls this replay could not match: %w", err)
	}
	outcome := models.MockOutcome{Consumed: consumed, Missed: missed, Windows: windows, MissedUnread: missedUnread, Settled: settled, SettleError: settleErr}
	// What record's full round learned onto recordings from calls made in
	// other windows: the CLI writes it onto them beside what the consumed
	// ones learned.
	outcome.LearnedElsewhere, _ = a.LearnedElsewhere(ctx)
	if r, ok := a.Proxy.(coreAgent.ColdCacheStatsReader); ok {
		if _, notices, err := r.ColdCacheStats(); err == nil && len(notices) > 0 {
			outcome.ColdCacheNotices = notices
		}
	}
	// Nor whether its hooks could track every process. Hooks that never count
	// leave both fields out, which the CLI reads as "unknown" and lets pass.
	// A count that could not be read leaves its error instead: completeness
	// is then unproven, which the CLI must be able to tell from "never
	// counted" (--strict fails it), and the agent says so here too.
	refusals, err := a.PIDMapRefusals(ctx)
	switch {
	case err == nil:
		outcome.PIDMapRefusals = &refusals
	case errors.Is(err, models.ErrPIDMapRefusalsUnsupported):
		a.logger.Debug("these hooks do not count refused PID map inserts; none are left in the replay outcome", zap.Error(err))
	default:
		outcome.PIDMapRefusalsError = err.Error()
		a.logger.Warn("could not read the refused PID map inserts to leave in the replay outcome: keploy cannot prove that every process of the test command was tracked", zap.Error(err),
			zap.String("next_step", "check this agent's logs for a WARN about its PID maps"))
	}
	body, err := json.Marshal(outcome)
	if err != nil {
		return nil, fmt.Errorf("failed to encode the replay outcome: %w", err)
	}
	return body, nil
}

// writeFileWhole writes body to path through a temporary file renamed into
// place, so an agent killed halfway leaves no file rather than half of one. A
// missing file reads as "unknown"; a truncated one could only read as a parse
// error, or worse.
func writeFileWhole(path string, body []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmp.Name())
		}
	}()
	_, werr := tmp.Write(body)
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp.Name(), path)
	}
	if werr != nil {
		return werr
	}
	committed = true
	return nil
}
