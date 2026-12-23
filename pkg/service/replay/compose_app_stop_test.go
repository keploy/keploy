package replay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
)

var _ composeAppStopper = (*composeInstr)(nil)

// composeInstr is the harness's instrumentation with the stop and start of a
// compose app's container (AgentClient's), counting each.
type composeInstr struct {
	*prInstr
	stops, starts int
	killed        string
	stopErr       error
	startErr      error
	// order is the agent's readiness, the notices that the app starts anew
	// (noticedCompose) and the app's starts, as they came.
	order []string
	// stopped: the last stop ended the app's container, so a start starts
	// it anew; a stop that failed leaves it running.
	stopped bool
	// unread: the daemon gives keploy's start no answer of the container,
	// so the start cannot tell whether it starts it anew.
	unread bool
}

func (c *composeInstr) StopComposeApp(context.Context) (string, error) {
	c.stops++
	if c.stopErr == nil {
		c.stopped = true
	}
	return c.killed, c.stopErr
}

// StartComposeApp answers as app.App's: startErr is a container it cannot
// tell (no inspect, so no notice); a container read not running is told to
// anew before its docker start.
func (c *composeInstr) StartComposeApp(_ context.Context, anew func()) (models.ComposeAppStart, error) {
	c.starts++
	if c.startErr != nil {
		c.order = append(c.order, "start")
		return models.ComposeAppUnread, c.startErr
	}
	start := models.ComposeAppFoundRunning
	if c.stopped {
		start = models.ComposeAppStartedAnew
	}
	if c.unread {
		start = models.ComposeAppUnread
	}
	if start == models.ComposeAppStartedAnew {
		anew()
	}
	c.order = append(c.order, "start")
	c.stopped = false
	return start, nil
}

func (c *composeInstr) MakeAgentReadyForDockerCompose(ctx context.Context) error {
	c.order = append(c.order, "agent ready")
	return c.prInstr.MakeAgentReadyForDockerCompose(ctx)
}

// composeHarness is the harness for a set of a docker compose stack, with c as
// its instrumentation: a stack kept across sets (runServing), or one the set
// brings up afresh (run).
func composeHarness(t *testing.T, c *composeInstr) *prRun {
	t.Helper()
	h := newPartialRunHarness(t, 2, 0)
	h.replayer.config.CommandType = string(utils.DockerCompose)
	// A set that brings its stack up afresh (run: serveTest false) waits for
	// the agent in it to answer /health before anything else; with nothing
	// there the wait lasts until prTimeout ends the run.
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(agent.Close)
	h.replayer.config.Agent.AgentURI = agent.URL
	c.prInstr = h.instr
	h.replayer.instrumentation = c
	return h
}

// Case 40a: a kept compose stack stays up between sets and is stopped only on
// the run's last set that runs (noLaterSetRuns && finalAttempt); if a set
// follows an explicit stop, it starts the app container again once the agent
// is ready.
func TestAComposeSetStopsItsAppBeforeItsEndsRead(t *testing.T) {
	c := &composeInstr{}
	h := composeHarness(t, c)
	// Earlier set of a kept compose stack: stays up, 0 stops.
	if status := h.runServing(t); status != models.TestSetStatusPassed {
		t.Fatalf("earlier set: status %s, want PASSED", status)
	}
	if c.stops != 0 || c.starts != 0 || h.replayer.composeAppStopped {
		t.Fatalf("earlier kept-stack set: %d stops, %d starts, stopped %v; want kept compose stack to stay up (0 stops)",
			c.stops, c.starts, h.replayer.composeAppStopped)
	}
	// Last set that runs (final attempt): stops once before its end read.
	h.replayer.noLaterSetRuns, h.replayer.finalAttempt = true, true
	if status := h.runServing(t); status != models.TestSetStatusPassed {
		t.Fatalf("last set: status %s, want PASSED", status)
	}
	if c.stops != 1 || c.starts != 0 || h.report.report.AppNotStopped != "" || !h.replayer.composeAppStopped {
		t.Fatalf("%d stops, %d starts, app_not_stopped %q, stopped %v; want the app stopped once before the read, nothing said",
			c.stops, c.starts, h.report.report.AppNotStopped, h.replayer.composeAppStopped)
	}
	// A subsequent set after a stop starts it again once the agent is ready.
	c.order = nil
	h.replayer.noLaterSetRuns, h.replayer.finalAttempt = false, true
	if status := h.runServing(t); status != models.TestSetStatusPassed {
		t.Fatalf("the set after stop: status %s, want PASSED", status)
	}
	if c.starts != 1 || c.stops != 1 {
		t.Fatalf("the set after stop: %d starts, %d stops; want the app started again once and kept up", c.starts, c.stops)
	}
	if strings.Join(c.order, ",") != "agent ready,start" {
		t.Fatalf("the set after stop: %v; want the app started once the agent is ready for the set", c.order)
	}
}

// Case 40a: after green tests, a compose app's stop that had to kill it,
// failed, or found the container exited logs a warning and keeps PASSED; an
// app that could not be started again still halts the set (APP_HALTED).
func TestAComposeAppsStopThatKilledOrFailedLeavesTheSetUnjudged(t *testing.T) {
	for _, tc := range []struct {
		name string
		c    *composeInstr
		warn string
	}{
		{"killed", &composeInstr{killed: "its container had not stopped 5s later (the grace keploy's stop gives a docker compose app), so keploy killed it"}, "had to kill or could not cleanly stop"},
		{"failed", &composeInstr{stopErr: errors.New("daemon gone")}, "could not stop the application's container before reading"},
		{"exited", &composeInstr{stopErr: fmt.Errorf("the application's container exited with code 3: %w", models.ErrAppExitedOnItsOwn)}, "exited on its own before keploy stopped it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := composeHarness(t, tc.c)
			h.replayer.noLaterSetRuns, h.replayer.finalAttempt = true, true
			logs := observeWarnings(h)
			status := h.runServing(t)
			if status != models.TestSetStatusPassed || h.replayer.notJudged("test-set-0") {
				t.Fatalf("status %s, not judged %v, reason %q; want PASSED with warning (Case 40a)", status, h.replayer.notJudged("test-set-0"), h.report.report.FailureReason)
			}
			warned := false
			for _, e := range logs.All() {
				if strings.Contains(e.Message, tc.warn) {
					warned = true
				}
			}
			if !warned {
				t.Fatalf("missing WARN containing %q", tc.warn)
			}
		})
	}

	c := &composeInstr{startErr: errors.New("no such container")}
	h := composeHarness(t, c)
	h.replayer.composeAppStopped = true
	status, err := h.replayer.RunTestSet(context.Background(), "test-set-0", "test-run-0", true)
	if status != models.TestSetStatusAppHalted || err == nil || c.stops != 0 {
		t.Fatalf("an app that could not be started again: status %s (%v) after %d stops; want APP_HALTED with its error, no stop", status, err, c.stops)
	}
}
