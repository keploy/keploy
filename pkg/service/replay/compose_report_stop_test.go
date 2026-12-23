package replay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
)

// composeReads is a docker compose stack's stand-in agent, read as keploy's
// agent client reads it (readsAsAnAgentDoes), whose app's container keploy
// stops itself (StopComposeApp), the stack, keploy's agent among it, running
// on. The app makes a lookup no mock answers only as it stops, which the agent
// holds for the set's end read. Its stop says whether the set's post-script
// had run.
type composeReads struct {
	*readsAsAnAgentDoes
	post    string
	stopErr error

	mu      sync.Mutex
	stops   int
	starts  int
	postRan bool
	// stopped: the app's container has stopped, its stop's lookup made.
	stopped bool
}

func (c *composeReads) StopComposeApp(context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stops++
	_, err := os.Stat(c.post)
	c.postRan = err == nil
	if c.stopErr == nil {
		c.stopped = true
	}
	return "", c.stopErr
}

var _ composeAppStopper = (*composeReads)(nil)

// StartComposeApp answers as app.App's for a container it reads not running:
// anew is told before the start, which starts a new app.
func (c *composeReads) StartComposeApp(_ context.Context, anew func()) (models.ComposeAppStart, error) {
	anew()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.starts++
	c.stopped = false
	return models.ComposeAppStartedAnew, nil
}

// counts is the stops and starts of the app's container, and whether the
// set's post-script had run at its last stop.
func (c *composeReads) counts() (stops, starts int, postRan bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stops, c.starts, c.postRan
}

// composeReadHarness is the harness for a set of a docker compose stack whose
// agent is c (composeReads) and whose post-script makes c's file.
func composeReadHarness(t *testing.T, c *composeReads) *prRun {
	t.Helper()
	h := newPartialRunHarness(t, 2, 0)
	h.replayer.config.CommandType = string(utils.DockerCompose)
	// A set that brings its stack up afresh waits for the agent in it to
	// answer /health first.
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(agent.Close)
	h.replayer.config.Agent.AgentURI = agent.URL
	withSetDir(t, h)
	c.readsAsAnAgentDoes = &readsAsAnAgentDoes{prInstr: h.instr}
	c.post = filepath.Join(t.TempDir(), "post-ran")
	c.atEnd = func() ([]models.UnmatchedCall, error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if !c.stopped {
			// Still running: its stop's lookup is made only as it stops.
			return nil, nil
		}
		return []models.UnmatchedCall{stopLookup}, nil
	}
	h.replayer.instrumentation = c
	h.replayer.testSetConf = postScriptTouches{path: c.post}
	return h
}

// Case 40a: post_script runs before the app is stopped, a kept compose stack
// stays up between sets (only a per-set stack or a kept stack's last set that
// runs on its final attempt stops the app container), and an error while
// stopping after green tests is a warning keeping PASSED.
func TestAComposeAppIsStoppedOnceBeforeItsSetIsJudged(t *testing.T) {
	for _, tc := range []struct {
		name       string
		serveTest  bool
		finalTry   bool
		noLater    bool
		stops      int
		postBefore bool
	}{
		{"a stack the set brings up for itself", false, false, false, 1, true},
		{"a kept stack's last set that runs, its final attempt", true, true, true, 1, true},
		{"a kept stack's earlier set stays up", true, true, false, 0, false},
		{"a kept stack's last set, non-final attempt stays up", true, false, true, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &composeReads{}
			h := composeReadHarness(t, c)
			h.replayer.noLaterSetRuns, h.replayer.finalAttempt = tc.noLater, tc.finalTry
			status := h.runTestSet(t, tc.serveTest)
			if status != models.TestSetStatusPassed {
				t.Fatalf("status %s (reason %q), want PASSED", status, h.report.report.FailureReason)
			}
			stops, starts, postRan := c.counts()
			if stops != tc.stops || starts != 0 || (tc.stops > 0 && postRan != tc.postBefore) {
				t.Fatalf("%d stops (postRan=%v), %d starts; want %d (postRan=%v), 0", stops, postRan, starts, tc.stops, tc.postBefore)
			}
			if _, err := os.Stat(c.post); err != nil {
				t.Fatalf("post-script did not run: %v", err)
			}
			if tc.stops > 0 && !h.replayer.composeAppStopped {
				t.Fatal("composeAppStopped not recorded after stop")
			}
			if tc.stops == 0 && h.replayer.composeAppStopped {
				t.Fatal("composeAppStopped set even though kept stack stayed up")
			}
		})
	}
}

// Case 40a: after green tests, a compose app that exited on its own or whose
// stop returned an error logs a warning and keeps the PASSED verdict.
func TestAComposeAppsStopAfterGreenTestsWarnsAndKeepsPassed(t *testing.T) {
	c := &composeReads{stopErr: fmt.Errorf("the application's container exited with code 3: %w", models.ErrAppExitedOnItsOwn)}
	h := composeReadHarness(t, c)
	logs := observeWarnings(h)
	if status := h.run(t); status != models.TestSetStatusPassed {
		t.Fatalf("app exited on its own after green tests: status %s, want PASSED", status)
	}
	if stops, _, postRan := c.counts(); stops != 1 || !postRan {
		t.Fatalf("%d stops (postRan=%v), want 1 (postRan=true)", stops, postRan)
	}
	if ends := c.ends.Load(); ends != 0 {
		t.Fatalf("%d set-end reads after compose halt, want 0", ends)
	}
	foundExitWarn := false
	for _, e := range logs.All() {
		if strings.Contains(e.Message, "exited on its own before keploy stopped it") {
			foundExitWarn = true
		}
	}
	if !foundExitWarn {
		t.Fatal("missing WARN when compose app exited before set-end stop after green tests")
	}

	c = &composeReads{stopErr: errors.New("daemon gone")}
	h = composeReadHarness(t, c)
	logs = observeWarnings(h)
	if status := h.run(t); status != models.TestSetStatusPassed {
		t.Fatalf("stop failed after green tests: status %s, want PASSED", status)
	}
	if ends := c.ends.Load(); ends != 1 {
		t.Fatalf("stop failed: %d set-end reads, want 1", ends)
	}
	foundStopWarn := false
	for _, e := range logs.All() {
		if strings.Contains(e.Message, "could not stop the application's container before reading") {
			foundStopWarn = true
		}
	}
	if !foundStopWarn {
		t.Fatal("missing WARN when compose stop returned an error after green tests")
	}
}

// Case 40a: for a native app too, post_script runs BEFORE the app is stopped.
func TestRunTestSet_PostScriptRunsBeforeNativeAppStops(t *testing.T) {
	h := newPartialRunHarness(t, 2, 0)
	withSetDir(t, h)
	agent := readAsAnAgentIs(h)
	post := filepath.Join(t.TempDir(), "post-ran")
	app := &stopsAfterPost{readsAsAnAgentDoes: agent, post: post}
	h.replayer.instrumentation = app
	h.replayer.testSetConf = postScriptTouches{path: post}

	if status := h.run(t); status != models.TestSetStatusPassed {
		t.Fatalf("status %s (reason %q), want PASSED", status, h.report.report.FailureReason)
	}
	if app.stoppedN.Load() != 1 {
		t.Fatalf("native app stopped %d times, want 1", app.stoppedN.Load())
	}
	if !app.postRan.Load() {
		t.Fatal("native app was stopped BEFORE post_script ran; Case 40a requires post_script to run before the app is stopped")
	}
}

// deadAfterHaltCompose wraps composeReads and implements PIDMapReader,
// CaptureLossDrainer, CaptureLossReader, and OwnedLossTaker. Once
// StopComposeApp returns ErrAppExitedOnItsOwn, any subsequent agent RPC counts
// as a post-halt RPC and fails with an error, mirroring a dead compose agent.
type deadAfterHaltCompose struct {
	*composeReads
	halted        bool
	postHaltCalls int
}

func (d *deadAfterHaltCompose) StopComposeApp(ctx context.Context) (string, error) {
	killed, err := d.composeReads.StopComposeApp(ctx)
	if errors.Is(err, models.ErrAppExitedOnItsOwn) {
		d.mu.Lock()
		d.halted = true
		d.mu.Unlock()
	}
	return killed, err
}

func (d *deadAfterHaltCompose) checkPostHalt() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.halted {
		d.postHaltCalls++
		return errors.New("compose agent gone after app container exited")
	}
	return nil
}

func (d *deadAfterHaltCompose) GetPIDMapRefusals(context.Context) (models.PIDMapRefusals, error) {
	if err := d.checkPostHalt(); err != nil {
		return models.PIDMapRefusals{}, err
	}
	return models.PIDMapRefusals{}, nil
}

func (d *deadAfterHaltCompose) DrainCaptureLosses(context.Context) error {
	return d.checkPostHalt()
}

func (d *deadAfterHaltCompose) GetCaptureLosses(context.Context) (models.CaptureLosses, error) {
	if err := d.checkPostHalt(); err != nil {
		return nil, err
	}
	return nil, nil
}

func (d *deadAfterHaltCompose) TakeOwnedCaptureLosses(context.Context) ([]models.OwnedCaptureLoss, error) {
	if err := d.checkPostHalt(); err != nil {
		return nil, err
	}
	return nil, nil
}

func (d *deadAfterHaltCompose) NotifyGracefulShutdown(context.Context) error {
	return d.checkPostHalt()
}

var (
	_ PIDMapReader       = (*deadAfterHaltCompose)(nil)
	_ CaptureLossDrainer = (*deadAfterHaltCompose)(nil)
	_ CaptureLossReader  = (*deadAfterHaltCompose)(nil)
	_ OwnedLossTaker     = (*deadAfterHaltCompose)(nil)
)

// Case 40a (Blocker 1 regression): when StopComposeApp returns
// ErrAppExitedOnItsOwn after green tests, the compose stack and agent are
// gone. Replay must skip post-halt agent RPCs (PIDMapReader, CaptureLoss*,
// unclaimedCalls) and keep PASSED with !notJudged instead of turning into
// INTERNAL_ERR.
func TestAComposeAppsStopAfterGreenTestsWithDeadAgentSkipsPostHaltRPCs(t *testing.T) {
	c := &composeReads{stopErr: fmt.Errorf("container exited with code 3: %w", models.ErrAppExitedOnItsOwn)}
	h := composeReadHarness(t, c)
	h.replayer.config.Test.Mocking = true
	dead := &deadAfterHaltCompose{composeReads: c}
	h.replayer.instrumentation = dead
	h.replayer.markPIDMaps(context.Background())

	status := h.run(t)
	if status != models.TestSetStatusPassed {
		t.Fatalf("status = %s (notJudged=%v reason=%q); want PASSED after compose halt following green tests",
			status, h.replayer.notJudged("test-set-0"), h.report.report.FailureReason)
	}
	if h.replayer.notJudged("test-set-0") {
		t.Fatal("set was marked notJudged after compose halt following green tests")
	}
	dead.mu.Lock()
	postCalls := dead.postHaltCalls
	dead.mu.Unlock()
	if postCalls != 0 {
		t.Fatalf("replay made %d post-halt agent RPC(s) to a dead compose agent; want 0", postCalls)
	}
	if ends := c.ends.Load(); ends != 0 {
		t.Fatalf("replay made %d set-end GetMockErrors read(s) after compose halt; want 0", ends)
	}
	if h.replayer.lossLastRead {
		t.Fatal("composeHalted left r.lossLastRead=true; want reset between sets")
	}
}

// Case 40a (Blocker 1 regression): when StopComposeApp returns
// ErrAppExitedOnItsOwn AFTER a test already FAILED, replay must keep FAILED
// (never overwrite to APP_HALTED) and still skip dead-agent post-halt RPCs.
func TestAComposeAppsStopAfterFailedTestsKeepsFailedNotAppHalted(t *testing.T) {
	c := &composeReads{stopErr: fmt.Errorf("container exited with code 3: %w", models.ErrAppExitedOnItsOwn)}
	h := composeReadHarness(t, c)
	h.replayer.config.Test.Mocking = true
	h.replayer.hookImpl = prHooks{wrongBody: map[string]bool{"test-1": true}}
	dead := &deadAfterHaltCompose{composeReads: c}
	h.replayer.instrumentation = dead
	h.replayer.markPIDMaps(context.Background())

	status := h.run(t)
	if status != models.TestSetStatusFailed {
		t.Fatalf("status = %s (reason=%q); want FAILED preserved when compose container exited after failed tests",
			status, h.report.report.FailureReason)
	}
	dead.mu.Lock()
	postCalls := dead.postHaltCalls
	dead.mu.Unlock()
	if postCalls != 0 {
		t.Fatalf("replay made %d post-halt agent RPC(s) to a dead compose agent; want 0", postCalls)
	}
}
