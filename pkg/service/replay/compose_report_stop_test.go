package replay

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

// In proven mode a docker compose app is stopped once, at the set's end,
// before the set is judged (TestAComposeSetStopsItsAppBeforeItsEndsRead), and
// not again before the report.
func TestAComposeAppIsStoppedOnceBeforeItsSetIsJudged(t *testing.T) {
	provenOn(t, true)
	for _, serveTest := range []bool{false, true} {
		c := &composeReads{}
		h := composeReadHarness(t, c)
		h.replayer.noLaterSetRuns, h.replayer.finalAttempt = true, true
		h.runTestSet(t, serveTest)
		if stops, _, _ := c.counts(); stops != 1 {
			t.Fatalf("under the switch (kept stack: %v): %d stops of the app's container, want one", serveTest, stops)
		}
	}
}
