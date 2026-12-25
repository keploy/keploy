package http

// SETUP'S OWN WIRING: THE AGENT IT STARTS, AND WHAT IT DOES WHEN THAT FAILS.
//
// Setup is the one call that starts the agent, waits for it and then sets the
// application up. Its port drawing and its refusals are covered elsewhere;
// these rows drive the rest of it in process, with the agent's HTTP side a
// stand-in server and its process a child of this test binary, so no Docker
// daemon and no real keploy agent is needed.
//
// These tests swap package-level seams (newNativeAgentCommand, nativeAgentBinary,
// hostPort, perfEventParanoidPath), so they must stay sequential: do not add
// t.Parallel() here.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/volume"
	"golang.org/x/sync/errgroup"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/token"
	"go.keploy.io/server/v3/pkg/models"
	kdocker "go.keploy.io/server/v3/pkg/platform/docker"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// agentStandInEnv marks the child this test binary runs as the agent of a
// setup test: TestAgentProcessStandIn then lives until it is killed.
const agentStandInEnv = "KEPLOY_TEST_AGENT_STANDIN"

// TestAgentProcessStandIn stands in for a native agent process: the setup
// tests start this test binary with agentStandInEnv set, and a process that
// lives until it is stopped is all they need of one. In the suite itself the
// variable is unset and there is nothing to do.
func TestAgentProcessStandIn(t *testing.T) {
	if os.Getenv(agentStandInEnv) != "1" {
		t.Skip("helper process for the agent setup tests")
	}
	for {
		time.Sleep(time.Hour)
	}
}

// setupStandIn is the HTTP side of a native agent a Setup test starts: it
// answers health as a ready agent, the CA as the test asks, and a stop request
// by ending the process it stands in for.
type setupStandIn struct {
	port uint32
	// caStatus is what /ca answers: 204 No Content (with the no-CA header)
	// says no CA in record mode, which Setup then skips; 500 fails it.
	caStatus int
	// healthStatus is what /health answers; the default 200 finds the agent
	// ready. A row that needs the agent never to be ready answers 503.
	healthStatus atomic.Int32

	mu  sync.Mutex
	cmd *exec.Cmd

	healthReads atomic.Int32
	caReads     atomic.Int32
	stops       atomic.Int32
}

func newSetupStandIn(t *testing.T, caStatus int) *setupStandIn {
	t.Helper()
	sa := &setupStandIn{caStatus: caStatus}
	sa.healthStatus.Store(http.StatusOK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/health"):
			sa.healthReads.Add(1)
			if status := sa.healthStatus.Load(); status != http.StatusOK {
				w.WriteHeader(int(status))
				return
			}
			w.Header().Set(provenswitch.HealthHeader, provenswitch.State())
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/ca"):
			sa.caReads.Add(1)
			if sa.caStatus == http.StatusNoContent {
				w.Header().Set(models.AgentNoCAHeader, "1")
			}
			w.WriteHeader(sa.caStatus)
		case strings.HasSuffix(r.URL.Path, "/stop"):
			sa.stops.Add(1)
			sa.endProcess()
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	p, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	sa.port = uint32(p)
	return sa
}

// start notes the process the stand-in agent runs as, which a stop request
// then ends.
func (s *setupStandIn) start(cmd *exec.Cmd) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cmd = cmd
}

func (s *setupStandIn) endProcess() {
	s.mu.Lock()
	cmd := s.cmd
	s.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

// setupHarness is an AgentClient whose Setup reaches the stand-in agent at its
// own port and starts a stand-in process for it, with the run's context and
// errgroup. Every override is put back when the test ends.
func setupHarness(t *testing.T, sa *setupStandIn) (*AgentClient, context.Context, context.CancelFunc, *errgroup.Group) {
	t.Helper()

	wasHostPort := hostPort
	t.Cleanup(func() { hostPort = wasHostPort })
	hostPort = func(...uint32) (uint32, error) { return sa.port, nil }

	wasCmd, wasBin, wasElevates := newNativeAgentCommand, nativeAgentBinary, nativeAgentElevates
	t.Cleanup(func() {
		newNativeAgentCommand, nativeAgentBinary, nativeAgentElevates = wasCmd, wasBin, wasElevates
	})
	nativeAgentBinary = func() (string, error) { return os.Args[0], nil }
	nativeAgentElevates = func(string) bool { return false }
	newNativeAgentCommand = func(string, []string, bool) *exec.Cmd {
		cmd := exec.Command(os.Args[0], "-test.run=^TestAgentProcessStandIn$")
		cmd.Env = append(os.Environ(), agentStandInEnv+"=1")
		sa.start(cmd)
		return cmd
	}

	conf := &config.Config{}
	conf.ProxyPort, conf.DNSPort = 16790, 16791
	a := New(zap.NewNop(), nil, conf)

	grp, gctx := errgroup.WithContext(context.Background())
	ctx, cancel := context.WithCancel(context.WithValue(gctx, models.ErrGroupKey, grp))
	return a, ctx, cancel, grp
}

// setupRow is one Setup of a native command, as the tests below drive it.
func setupRow(t *testing.T, a *AgentClient, ctx context.Context) error {
	t.Helper()
	return a.Setup(ctx, "app", models.SetupOptions{CommandType: string(utils.Native), Mode: models.MODE_RECORD})
}

// waitAgentRun ends the run and waits for its goroutines, so nothing of one
// row outlives it.
func waitAgentRun(t *testing.T, cancel context.CancelFunc, grp *errgroup.Group) error {
	t.Helper()
	cancel()
	done := make(chan error, 1)
	go func() { done <- grp.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(time.Minute): // only turns a hang into a failure
		t.Fatal("the agent's run did not end")
		return nil
	}
}

// forgetAgentLaunch drops what starting the stand-in agent recorded of it: its
// address is this test's server's, and a later test's agent may get the same
// port (token.RecordLaunch).
func forgetAgentLaunch(t *testing.T, a *AgentClient) {
	t.Helper()
	uri := a.conf.AgentURI()
	if launch, ok := token.Launched(uri); ok {
		token.ForgetLaunch(uri, launch)
	}
}

// A start that cannot even find the agent binary fails Setup with that
// reason, and leaves no run of an agent behind.
func TestSetupFailsWhenTheAgentCannotStart(t *testing.T) {
	sa := newSetupStandIn(t, http.StatusNoContent)
	a, ctx, cancel, grp := setupHarness(t, sa)
	refused := errors.New("no keploy binary to start")
	nativeAgentBinary = func() (string, error) { return "", refused }

	err := setupRow(t, a, ctx)
	if !errors.Is(err, refused) {
		t.Fatalf("Setup = %v; want it to carry %v", err, refused)
	}
	if run := a.currentRun(); run == nil || !run.isGone() {
		t.Fatal("a start that failed left its run waiting for an agent")
	}
	if _, err := a.getApp(); err == nil {
		t.Fatal("a Setup that could not start the agent registered the app")
	}
	_ = waitAgentRun(t, cancel, grp)
}

// An agent that exits before it is ready fails Setup with its exit, and the
// application is never set up on an agent that is not there.
func TestSetupFailsWhenTheAgentExitsBeforeItIsReady(t *testing.T) {
	sa := newSetupStandIn(t, http.StatusNoContent)
	sa.healthStatus.Store(http.StatusServiceUnavailable) // it never becomes ready
	a, ctx, cancel, grp := setupHarness(t, sa)
	newNativeAgentCommand = func(string, []string, bool) *exec.Cmd {
		cmd := exec.Command(os.Args[0])
		cmd.Env = append(os.Environ(), agentExitEnv+"=1")
		return cmd
	}

	err := setupRow(t, a, ctx)
	if err == nil || !strings.Contains(err.Error(), "exited before it became ready") {
		t.Fatalf("Setup = %v; want the agent's early exit", err)
	}
	if _, err := a.getApp(); err == nil {
		t.Fatal("the app was set up although the agent exited before it was ready")
	}
	// The group's own error is the agent's exit; it races the cancel below,
	// so it is waited for, not asserted on.
	_ = waitAgentRun(t, cancel, grp)
	forgetAgentLaunch(t, a)
}

// A Setup that started the agent and then failed stops that agent: here the
// agent's CA cannot be fetched, so the application could not trust it. The
// cleanup is the deferred stopAgent, which cancels the run the stop then ends.
func TestSetupStopsTheAgentItStartedWhenClientCASetupFails(t *testing.T) {
	sa := newSetupStandIn(t, http.StatusInternalServerError)
	a, ctx, cancel, grp := setupHarness(t, sa)

	err := setupRow(t, a, ctx)
	if err == nil || !strings.Contains(err.Error(), "fetching the CA") {
		t.Fatalf("Setup = %v; want the agent's CA failure", err)
	}
	if !a.StartedAgent() {
		t.Fatal("the agent was not recorded as started")
	}
	if _, err := a.getApp(); err != nil {
		t.Fatalf("Setup did not register the app: %v", err)
	}
	_ = waitAgentRun(t, cancel, grp)
	forgetAgentLaunch(t, a)
	if sa.stops.Load() == 0 {
		t.Fatal("the failed Setup did not ask the agent it started to stop")
	}
	if run := a.currentRun(); run == nil || !run.isGone() {
		t.Fatal("the agent is still running after the failed Setup")
	}
}

// setupDaemon is the container engine a compose Setup asks about itself: its
// version (for host-gateway support) and its volumes (the sweep of earlier
// runs'). Both answer empty; nothing here runs a container.
type setupDaemon struct{ kdocker.Client }

func (setupDaemon) ServerVersion(context.Context) (types.Version, error) {
	return types.Version{APIVersion: "1.45"}, nil
}

func (setupDaemon) VolumeList(context.Context, volume.ListOptions) (volume.ListResponse, error) {
	return volume.ListResponse{}, nil
}

// Under compose no agent is started from here (the project starts it), so
// Setup goes on to set the application up, and hands its failure back: a
// detached command is refused, and the app is registered before that is asked.
func TestSetupReturnsTheAppsOwnSetupFailureUnderCompose(t *testing.T) {
	wasContainerPort := containerPort
	t.Cleanup(func() { containerPort = wasContainerPort })
	containerPort = func(...uint32) (uint32, error) { return 41235, nil }
	wasPerf := perfEventParanoidPath
	t.Cleanup(func() { perfEventParanoidPath = wasPerf })
	perfEventParanoidPath = filepath.Join(t.TempDir(), "perf_event_paranoid")
	if err := os.WriteFile(perfEventParanoidPath, []byte("2\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	conf := &config.Config{}
	conf.ProxyPort, conf.DNSPort = 16790, 16791
	a := New(zap.NewNop(), setupDaemon{}, conf)

	err := a.Setup(context.Background(), "docker compose up -d", models.SetupOptions{
		CommandType:     string(utils.DockerCompose),
		Mode:            models.MODE_RECORD,
		InMemoryCompose: []byte("services:\n  api:\n    image: alpine:3.21\n"),
	})
	if err == nil || !strings.Contains(err.Error(), "detached mode") {
		t.Fatalf("Setup = %v; want the app's own refusal of a detached command", err)
	}
	if a.StartedAgent() {
		t.Fatal("a compose Setup started an agent of its own")
	}
	if _, err := a.getApp(); err != nil {
		t.Fatalf("Setup did not register the app: %v", err)
	}
}

// Setup's whole native path, with a stand-in agent that answers: the address
// it chose is the agent's, the agent counts as started, the app is registered,
// and the agent is asked for its CA. The run is then ended, and the stop asks
// the agent to stop.
func TestSetupCompletesWithAStandInAgent(t *testing.T) {
	sa := newSetupStandIn(t, http.StatusNoContent)
	a, ctx, cancel, grp := setupHarness(t, sa)

	if err := setupRow(t, a, ctx); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	want := fmt.Sprintf("http://127.0.0.1:%d/agent", sa.port)
	if got := a.conf.AgentURI(); got != want {
		t.Fatalf("agent URI = %q; want %q", got, want)
	}
	if !a.StartedAgent() {
		t.Fatal("the agent was not recorded as started")
	}
	if _, err := a.getApp(); err != nil {
		t.Fatalf("Setup did not register the app: %v", err)
	}
	if sa.healthReads.Load() == 0 {
		t.Fatal("the agent was never asked its health")
	}
	if sa.caReads.Load() == 0 {
		t.Fatal("the client never fetched the agent's CA")
	}

	_ = waitAgentRun(t, cancel, grp)
	forgetAgentLaunch(t, a)
	if sa.stops.Load() == 0 {
		t.Fatal("the ended run did not ask the agent to stop")
	}
}
