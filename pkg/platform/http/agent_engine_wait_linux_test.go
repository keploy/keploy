//go:build linux

package http

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	kdocker "go.keploy.io/server/v3/pkg/platform/docker"
	"go.keploy.io/server/v3/utils"
	"go.keploy.io/server/v3/utils/stall"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sync/errgroup"
)

// lagsDaemon is the engine's API of a daemon that takes the question of the
// agent container's removal at once, answers it when said is sent, and
// removes each volume asked (removed).
type lagsDaemon struct {
	kdocker.Client
	said    chan container.WaitResponse
	removed chan string
}

func (d *lagsDaemon) ContainerWait(context.Context, string, container.WaitCondition) (<-chan container.WaitResponse, <-chan error) {
	return d.said, make(chan error)
}

func (d *lagsDaemon) ContainerInspect(context.Context, string) (container.InspectResponse, error) {
	return container.InspectResponse{}, nil
}

func (d *lagsDaemon) VolumeRemove(_ context.Context, name string, _ bool) error {
	d.removed <- name
	return nil
}

// silentDaemon is the engine's API of a daemon that answers nothing: each
// question returns only once its context has ended.
type silentDaemon struct{ kdocker.Client }

func (silentDaemon) ContainerWait(ctx context.Context, _ string, _ container.WaitCondition) (<-chan container.WaitResponse, <-chan error) {
	<-ctx.Done()
	failed := make(chan error, 1)
	failed <- ctx.Err()
	return nil, failed
}

func (silentDaemon) ContainerInspect(ctx context.Context, _ string) (container.InspectResponse, error) {
	<-ctx.Done()
	return container.InspectResponse{}, ctx.Err()
}

func (silentDaemon) VolumeRemove(ctx context.Context, _ string, _ bool) error {
	<-ctx.Done()
	return ctx.Err()
}

// engineWaitRun starts a docker-mode agent run whose engine is docker (a
// script in dir) and api, waits until its `docker run` runs (it touches
// running), stops it, and starts the replay drain of its group (30 s of
// keploy's runnable time on clk without progress). It returns the run's
// exit and the drain's verdict (timedOut).
func engineWaitRun(t *testing.T, dir, docker string, api kdocker.Client, logger *zap.Logger) (clk *stall.ManualClock, exited <-chan error, drained <-chan bool) {
	t.Helper()
	fakeEngineForStartInDocker(t, dir, docker)
	clk = &stall.ManualClock{}
	boundClock = clk
	t.Cleanup(func() { boundClock = nil })
	a := &AgentClient{logger: logger, conf: &config.Config{InstallationID: "install-id"}, dockerClient: api}
	grp, gctx := errgroup.WithContext(context.Background())
	ctx, stop := context.WithCancel(context.WithValue(gctx, models.ErrGroupKey, grp))
	t.Cleanup(stop)
	exited, err := a.startAgent(ctx, true, models.SetupOptions{
		KeployContainer: engineWaitContainer, Mode: models.MODE_TEST, AgentPort: 43904, ProxyPort: 16793, DnsPort: 26793,
	})
	if err != nil {
		t.Fatalf("startAgent: %v", err)
	}
	awaitFile(t, "the agent's docker run", filepath.Join(dir, "running"))
	stop()
	verdict := make(chan bool, 1)
	go func() {
		_, timedOut := utils.DrainErrGroupProgressOn(clk, zap.NewNop(), "replay", grp, 30*time.Second, func() uint64 { return 0 })
		verdict <- timedOut
	}()
	return clk, exited, verdict
}

func awaitFile(t *testing.T, what, path string) {
	t.Helper()
	within(t, what, func() {
		for {
			if _, err := os.Stat(path); err == nil {
				return
			}
			time.Sleep(time.Millisecond)
		}
	})
}

// pass moves keploy's runnable time on clk by d, a second a step, letting
// what waits on it look between steps.
func pass(clk *stall.ManualClock, d time.Duration) {
	for passed := time.Duration(0); passed < d; passed += time.Second {
		time.Sleep(20 * time.Millisecond)
		clk.Advance(time.Second)
	}
}

// The stop of a docker-mode agent whose container exits at its SIGTERM, on a
// daemon that says so (`docker wait`) only after 40 s of keploy's runnable
// time: more than the replay drain's 30 s, within keploy's bound on the
// daemon's answer (daemonAnswerStall). The drain waited for the stop only
// while the agent reported its teardown, which it no longer could (`cp`
// fails): it gave up at 30 s, keploy exited, and the run's volumes were never
// removed. The run's wait on the engine (engineWait) holds the drains now:
// the drain waits, says at INFO what it waits for, and the run's volumes are
// removed once the daemon answers.
func TestDockerAgentStopOnALaggingDaemonRemovesTheRunsVolumes(t *testing.T) {
	dir := t.TempDir()
	answer := filepath.Join(dir, "answer")
	waited := filepath.Join(dir, "waited")
	core, logs := observer.New(zapcore.InfoLevel)
	daemon := &lagsDaemon{said: make(chan container.WaitResponse, 1), removed: make(chan string, 8)}
	clk, exited, drained := engineWaitRun(t, dir, `#!/bin/sh
case "$1 $2" in
"container run")
  : > "`+dir+`/running"
  while [ -d "`+dir+`" ] && [ ! -e "`+answer+`" ] && kill -0 "$PPID" 2>/dev/null; do sleep 0.05; done
  exit 0 ;;
esac
case "$1" in
kill) exit 0 ;;
cp) echo "Error response from daemon: Could not find the file" >&2; exit 1 ;;
wait)
  : > "`+waited+`"
  while [ -d "`+dir+`" ] && [ ! -e "`+answer+`" ]; do sleep 0.05; done
  echo 0; exit 0 ;;
esac
exit 0
`, daemon, zap.New(core))
	awaitFile(t, "the stop's docker wait", waited)
	pass(clk, 40*time.Second)
	select {
	case timedOut := <-drained:
		t.Fatalf("the replay drain ended (timedOut=%v) while the stop waited on the daemon's answer, within its bound", timedOut)
	case name := <-daemon.removed:
		t.Fatalf("volume %s asked to go before the daemon said the container exited", name)
	default:
	}
	if said := logs.FilterMessageSnippet("to stop keploy's agent container").FilterLevelExact(zapcore.InfoLevel).Len(); said != 1 {
		t.Fatalf("keploy said %d times at INFO what it waits for, want once", said)
	}
	// The daemon answers, within its bound.
	if err := os.WriteFile(answer, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	daemon.said <- container.WaitResponse{}
	within(t, "the run's end once the daemon answered", func() { <-exited })
	// Its hold on the drains ends with it, not at the bound.
	within(t, "the release of the run's hold on the drains", func() {
		for utils.AgentStopInProgress() {
			time.Sleep(time.Millisecond)
		}
	})
	within(t, "the replay drain", func() {
		if <-drained {
			t.Error("the replay drain gave up on the run's end")
		}
	})
	want := kdocker.RunVolumeFor(kdocker.KeployTLSVolumeName, engineWaitContainer)
	select {
	case name := <-daemon.removed:
		if name != want {
			t.Fatalf("the run's end asked to remove %s first, want %s", name, want)
		}
	default:
		t.Fatalf("the run ended without asking to remove its volume %s", want)
	}
	for _, e := range logs.FilterLevelExact(zapcore.WarnLevel).All() {
		if _, left := e.ContextMap()["volume"]; left || strings.Contains(e.Message, "has not answered keploy's stop") {
			t.Fatalf("a stop the daemon answered within its bound said at WARN: %s", e.Message)
		}
	}
}

// silentWaitDaemon takes the removal watch at once so the stop reaches
// `docker kill` and `docker wait`, then never answers the container's removal
// or volume removals until its context ends.
type silentWaitDaemon struct{ kdocker.Client }

func (silentWaitDaemon) ContainerWait(ctx context.Context, _ string, _ container.WaitCondition) (<-chan container.WaitResponse, <-chan error) {
	failed := make(chan error, 1)
	go func() {
		<-ctx.Done()
		failed <- ctx.Err()
	}()
	return make(chan container.WaitResponse), failed
}

func (silentWaitDaemon) ContainerInspect(ctx context.Context, _ string) (container.InspectResponse, error) {
	<-ctx.Done()
	return container.InspectResponse{}, ctx.Err()
}

func (silentWaitDaemon) VolumeRemove(ctx context.Context, _ string, _ bool) error {
	<-ctx.Done()
	return ctx.Err()
}

// The stop of a docker-mode agent on a daemon that never answers it: one
// that answers nothing, and one that takes the stop's signal but never says
// the container exited (`docker wait`). The run ends at keploy's bound on the
// daemon's answer (daemonAnswerStall) of runnable time, not before and not
// one bound a question later; the drain waits for it; and it says at WARN
// each of its volumes it could not remove, with the command that removes it.
func TestDockerAgentStopOnASilentDaemonEndsAtTheBound(t *testing.T) {
	for _, tc := range []struct {
		name      string
		kill      string
		api       kdocker.Client
		awaitWait bool
	}{
		{name: "the daemon answers nothing", kill: `while [ -d "$D" ]; do sleep 0.05; done; exit 1`, api: silentDaemon{}},
		{name: "the daemon takes the signal but never says the container exited", kill: `exit 0`, api: silentWaitDaemon{}, awaitWait: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			waited := filepath.Join(dir, "waited")
			core, logs := observer.New(zapcore.InfoLevel)
			clk, exited, drained := engineWaitRun(t, dir, `#!/bin/sh
D="`+dir+`"
case "$1 $2" in
"container run")
  : > "$D/running"
  while [ -d "$D" ] && kill -0 "$PPID" 2>/dev/null; do sleep 0.05; done
  exit 0 ;;
esac
case "$1" in
kill) `+tc.kill+` ;;
cp) while [ -d "$D" ]; do sleep 0.05; done; exit 1 ;;
wait)
  : > "`+waited+`"
  while [ -d "$D" ]; do sleep 0.05; done; exit 1 ;;
esac
exit 0
`, tc.api, zap.New(core))
			if tc.awaitWait {
				awaitFile(t, "the stop's docker wait", waited)
			}
			pass(clk, daemonAnswerStall-time.Second)
			// Wall time passes, keploy's runnable time does not.
			for i := 0; i < 25; i++ {
				time.Sleep(20 * time.Millisecond)
				clk.Pass()
			}
			select {
			case <-exited:
				t.Fatalf("the run ended at %v of keploy's runnable time, before the bound %v", clk.Runnable(), daemonAnswerStall)
			case timedOut := <-drained:
				t.Fatalf("the replay drain ended (timedOut=%v) before the run did", timedOut)
			default:
			}
			pass(clk, time.Second)
			got := make(chan struct{})
			go func() { <-exited; close(got) }()
			within(t, "the run's end at the bound", func() {
				for {
					select {
					case <-got:
						return
					case <-time.After(20 * time.Millisecond):
						clk.Pass()
					}
				}
			})
			if clk.Runnable() != daemonAnswerStall {
				t.Fatalf("the run ended at %v of keploy's runnable time, want the bound %v", clk.Runnable(), daemonAnswerStall)
			}
			within(t, "the replay drain", func() {
				if <-drained {
					t.Error("the replay drain gave up on the run's end")
				}
			})
			var left []string
			for _, e := range logs.FilterLevelExact(zapcore.WarnLevel).All() {
				name, ok := e.ContextMap()["volume"].(string)
				if !ok {
					continue
				}
				if !strings.HasSuffix(e.Message, "volume rm "+name) {
					t.Errorf("WARN %q does not end with the command that removes %s", e.Message, name)
				}
				if cause, _ := e.ContextMap()["cause"].(string); cause != errDaemonSilent.Error() {
					t.Errorf("the volume %s was left with cause %q, want %q", name, cause, errDaemonSilent)
				}
				left = append(left, name)
			}
			if want := kdocker.RunVolumeFor(kdocker.KeployTLSVolumeName, engineWaitContainer); len(left) == 0 || left[0] != want {
				t.Fatalf("said at WARN the volumes %v left, want %s first", left, want)
			}
		})
	}
}

// outlivingAppDaemon simulates a Docker daemon where a shared-PID-namespace
// app container cannot finish auto-removal until AFTER the agent container
// exits (e.g., when cgroup.kill is unsupported and a leftover child is
// reparented to the agent). ContainerInspect on the app blocks until the
// agent container has been removed; the app container's removal finishes
// appRemoveLag later; VolumeRemove returns Conflict while the app still mounts
// the run's volumes.
type outlivingAppDaemon struct {
	kdocker.Client
	agentName         string
	appName           string
	appID             string
	agentStillRunning bool
	holderInfo        container.InspectResponse
	heldVolumes       map[string]bool
	otherRunVol       string
	agentRemoved      chan struct{}
	appRemoved        chan struct{}
	agentOnce         sync.Once

	mu                    sync.Mutex
	removed               []string
	forced                bool
	appInspectBeforeAgent atomic.Bool
	appInspectCount       atomic.Int32
	listCalls             atomic.Int32
	conflictCount         atomic.Int32
	waitCalls             []string
}

func (d *outlivingAppDaemon) markAgentRemoved() {
	d.agentOnce.Do(func() { close(d.agentRemoved) })
}

func (d *outlivingAppDaemon) isAppRemoved() bool {
	select {
	case <-d.appRemoved:
		return true
	default:
		return false
	}
}

func (d *outlivingAppDaemon) ContainerWait(ctx context.Context, id string, _ container.WaitCondition) (<-chan container.WaitResponse, <-chan error) {
	d.mu.Lock()
	d.waitCalls = append(d.waitCalls, id)
	d.mu.Unlock()
	said := make(chan container.WaitResponse, 1)
	failed := make(chan error, 1)
	switch id {
	case d.agentName:
		go func() {
			select {
			case <-d.agentRemoved:
				said <- container.WaitResponse{}
			case <-ctx.Done():
				failed <- ctx.Err()
			}
		}()
	case d.appName, d.appID:
		go func() {
			select {
			case <-d.appRemoved:
				said <- container.WaitResponse{}
			case <-ctx.Done():
				failed <- ctx.Err()
			}
		}()
	default:
		go func() {
			<-ctx.Done()
			failed <- ctx.Err()
		}()
	}
	return said, failed
}

func (d *outlivingAppDaemon) ContainerInspect(ctx context.Context, id string) (container.InspectResponse, error) {
	if id == d.agentName {
		status := "exited"
		if d.agentStillRunning {
			status = "running"
		}
		return container.InspectResponse{
			ContainerJSONBase: &container.ContainerJSONBase{
				ID:    "agent-id",
				Name:  "/" + d.agentName,
				State: &container.State{Status: status, Running: d.agentStillRunning},
			},
		}, nil
	}
	if id == d.appName || id == d.appID {
		d.appInspectCount.Add(1)
		select {
		case <-d.agentRemoved:
		default:
			d.appInspectBeforeAgent.Store(true)
			select {
			case <-d.agentRemoved:
			case <-ctx.Done():
				return container.InspectResponse{}, ctx.Err()
			}
		}
		if d.isAppRemoved() {
			return container.InspectResponse{}, cerrdefs.ErrNotFound
		}
		return d.holderInfo, nil
	}
	return container.InspectResponse{}, cerrdefs.ErrNotFound
}

func (d *outlivingAppDaemon) ContainerList(_ context.Context, opts container.ListOptions) ([]container.Summary, error) {
	d.listCalls.Add(1)
	vols := opts.Filters.Get("volume")
	if len(vols) == 0 || d.isAppRemoved() || !d.heldVolumes[vols[0]] {
		return nil, nil
	}
	return []container.Summary{{ID: d.appID}}, nil
}

func (d *outlivingAppDaemon) VolumeRemove(_ context.Context, name string, force bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.forced = d.forced || force
	if name == d.otherRunVol {
		return fmt.Errorf("remove %s: volume is in use: %w", name, cerrdefs.ErrConflict)
	}
	if d.heldVolumes[name] && !d.isAppRemoved() {
		d.conflictCount.Add(1)
		return fmt.Errorf("remove %s: volume is in use - [%s]: %w", name, d.appID, cerrdefs.ErrConflict)
	}
	d.removed = append(d.removed, name)
	return nil
}

// TestDockerRunVolumesRemovedWhenAppContainerOutlivesAgent verifies both
// layers of the run-volume teardown fix under a fake engine reproducing the
// shared-PID-namespace race:
//   - Fix 1: appRemoval handed off via registerAppRemoval waits AFTER the
//     agent container is removed and before RemoveRunVolumes.
//   - Fix 2: even without appRemoval hand-off, RemoveRunVolumes inspects
//     in-use holders, waits for run-owned --rm containers, and retries
//     unforced within run.engine.
//   - Foreign holders are never waited on or forced and log WARN with the
//     exact `<cli> volume rm <name>` command; another live run's volume is
//     never touched.
func TestDockerRunVolumesRemovedWhenAppContainerOutlivesAgent(t *testing.T) {
	prevRunVols := kdocker.DockerConfig.RunVolumes
	kdocker.DockerConfig.RunVolumes = []kdocker.RunVolume{{Base: "keploy-sockets-vol", Target: "/tmp"}}
	t.Cleanup(func() { kdocker.DockerConfig.RunVolumes = prevRunVols })

	tlsVol := kdocker.RunVolumeFor(kdocker.KeployTLSVolumeName, engineWaitContainer)
	sockVol := kdocker.RunVolumeFor("keploy-sockets-vol", engineWaitContainer)
	const (
		appName     = "two-runs-app-A"
		appID       = "57ba43320dd700000000000000000000"
		otherRunVol = "keploy-sockets-vol-1111222233334444"
	)

	runFakeTeardown := func(t *testing.T, daemon *outlivingAppDaemon, handOff bool, releaseAppAfterAgent bool) (*observer.ObservedLogs, error) {
		t.Helper()
		dir := t.TempDir()
		answer := filepath.Join(dir, "answer")
		fakeEngineForStartInDocker(t, dir, `#!/bin/sh
case "$1 $2" in
"container run")
  : > "`+dir+`/running"
  while [ -d "`+dir+`" ] && [ ! -e "`+answer+`" ] && kill -0 "$PPID" 2>/dev/null; do sleep 0.02; done
  exit 0 ;;
esac
case "$1" in
kill)
  : > "`+answer+`"
  exit 0 ;;
cp) exit 1 ;;
wait)
  echo 0
  exit 0 ;;
esac
exit 0
`)
		core, logs := observer.New(zapcore.DebugLevel)
		a := &AgentClient{
			logger:       zap.New(core),
			conf:         &config.Config{InstallationID: "install-id"},
			dockerClient: daemon,
		}
		grp, gctx := errgroup.WithContext(context.Background())
		ctx, stop := context.WithCancel(context.WithValue(gctx, models.ErrGroupKey, grp))
		t.Cleanup(stop)

		exited, err := a.startAgent(ctx, true, models.SetupOptions{
			KeployContainer: engineWaitContainer, Mode: models.MODE_TEST, AgentPort: 43904, ProxyPort: 16793, DnsPort: 26793,
		})
		if err != nil {
			t.Fatalf("startAgent: %v", err)
		}
		awaitFile(t, "the agent's docker run", filepath.Join(dir, "running"))

		if handOff {
			w := kdocker.NewRemovalWatch(daemon, appName)
			if !a.registerAppRemoval(w) {
				t.Fatal("registerAppRemoval returned false while docker agent run was active")
			}
			if !w.Watch(context.Background()) {
				t.Fatal("appRemoval.Watch returned false")
			}
		}

		// Simulate the agent finishing removal shortly after stop, and the
		// shared-PID-ns app container finishing auto-removal 50ms AFTER the
		// agent's removal.
		go func() {
			for {
				if _, err := os.Stat(answer); err == nil {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			time.Sleep(15 * time.Millisecond)
			daemon.markAgentRemoved()
			if releaseAppAfterAgent {
				time.Sleep(50 * time.Millisecond)
				close(daemon.appRemoved)
			}
		}()

		stop()
		var runErr error
		within(t, "agent teardown", func() { runErr = <-exited })
		return logs, runErr
	}

	runOwnedInfo := container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{
			ID:    appID,
			Name:  "/" + appName,
			State: &container.State{Status: "exited", Running: false},
			HostConfig: &container.HostConfig{
				PidMode:     container.PidMode("container:" + engineWaitContainer),
				NetworkMode: container.NetworkMode("container:" + engineWaitContainer),
				AutoRemove:  true,
			},
		},
	}

	t.Run("handed-off appRemoval waits after agent stop and removes both run volumes", func(t *testing.T) {
		daemon := &outlivingAppDaemon{
			agentName:    engineWaitContainer,
			appName:      appName,
			appID:        appID,
			holderInfo:   runOwnedInfo,
			heldVolumes:  map[string]bool{tlsVol: true, sockVol: true},
			otherRunVol:  otherRunVol,
			agentRemoved: make(chan struct{}),
			appRemoved:   make(chan struct{}),
		}
		logs, _ := runFakeTeardown(t, daemon, true, true)

		if daemon.forced {
			t.Fatal("VolumeRemove was forced")
		}
		if daemon.appInspectBeforeAgent.Load() {
			t.Fatal("app ContainerInspect ran before agent container removal")
		}
		if got := daemon.conflictCount.Load(); got != 0 {
			t.Fatalf("VolumeRemove hit %d Conflict(s) despite handed-off appRemoval; appRemoval.Wait should finish before RemoveRunVolumes", got)
		}
		if got := daemon.listCalls.Load(); got != 0 {
			t.Fatalf("ContainerList called %d time(s) despite handed-off appRemoval", got)
		}
		got := strings.Join(daemon.removed, ",")
		want := tlsVol + "," + sockVol
		if got != want {
			t.Fatalf("removed volumes = %q, want %q", got, want)
		}
		for _, e := range logs.FilterLevelExact(zapcore.WarnLevel).All() {
			if _, ok := e.ContextMap()["volume"]; ok {
				t.Fatalf("unexpected volume WARN when app removal succeeded: %s", e.Message)
			}
		}
	})

	t.Run("RemoveRunVolumes waits on run-owned holder even without appRemoval hand-off", func(t *testing.T) {
		daemon := &outlivingAppDaemon{
			agentName:    engineWaitContainer,
			appName:      appName,
			appID:        appID,
			holderInfo:   runOwnedInfo,
			heldVolumes:  map[string]bool{tlsVol: true, sockVol: true},
			otherRunVol:  otherRunVol,
			agentRemoved: make(chan struct{}),
			appRemoved:   make(chan struct{}),
		}
		logs, _ := runFakeTeardown(t, daemon, false, true)

		if daemon.forced {
			t.Fatal("VolumeRemove was forced")
		}
		if daemon.conflictCount.Load() == 0 || daemon.listCalls.Load() == 0 {
			t.Fatalf("expected Conflict holder recovery path (conflicts=%d, listCalls=%d)", daemon.conflictCount.Load(), daemon.listCalls.Load())
		}
		got := strings.Join(daemon.removed, ",")
		want := tlsVol + "," + sockVol
		if got != want {
			t.Fatalf("removed volumes = %q, want %q", got, want)
		}
		for _, e := range logs.FilterLevelExact(zapcore.WarnLevel).All() {
			if _, ok := e.ContextMap()["volume"]; ok {
				t.Fatalf("unexpected volume WARN when Conflict holder retry succeeded: %s", e.Message)
			}
		}
	})

	t.Run("foreign holder leaves volumes unforced and logs WARN with volume rm command", func(t *testing.T) {
		foreignInfo := container.InspectResponse{
			ContainerJSONBase: &container.ContainerJSONBase{
				ID:    appID,
				Name:  "/foreign-container",
				State: &container.State{Status: "running", Running: true},
				HostConfig: &container.HostConfig{
					PidMode:     "",
					NetworkMode: "bridge",
					AutoRemove:  true,
				},
			},
		}
		daemon := &outlivingAppDaemon{
			agentName:    engineWaitContainer,
			appName:      appName,
			appID:        appID,
			holderInfo:   foreignInfo,
			heldVolumes:  map[string]bool{tlsVol: true, sockVol: true},
			otherRunVol:  otherRunVol,
			agentRemoved: make(chan struct{}),
			appRemoved:   make(chan struct{}),
		}
		logs, _ := runFakeTeardown(t, daemon, false, false)

		if daemon.forced {
			t.Fatal("VolumeRemove was forced for a foreign holder")
		}
		if len(daemon.removed) != 0 {
			t.Fatalf("removed volumes = %v, want none while foreign holder mounts them", daemon.removed)
		}
		for _, id := range daemon.waitCalls {
			if id == appID || id == appName {
				t.Fatalf("ContainerWait called for foreign container %q", id)
			}
		}
		var warned []string
		for _, e := range logs.FilterLevelExact(zapcore.WarnLevel).All() {
			vol, ok := e.ContextMap()["volume"].(string)
			if !ok {
				continue
			}
			if wantSuffix := "volume rm " + vol; !strings.HasSuffix(e.Message, wantSuffix) {
				t.Errorf("WARN %q does not end with %q", e.Message, wantSuffix)
			}
			warned = append(warned, vol)
		}
		if got, want := strings.Join(warned, ","), tlsVol+","+sockVol; got != want {
			t.Fatalf("warned volumes = %q, want %q", got, want)
		}
	})

	t.Run("agent still running skips handed-off app waits", func(t *testing.T) {
		daemon := &outlivingAppDaemon{
			agentName:         engineWaitContainer,
			appName:           appName,
			appID:             appID,
			agentStillRunning: true,
			holderInfo:        runOwnedInfo,
			heldVolumes:       map[string]bool{},
			otherRunVol:       otherRunVol,
			agentRemoved:      make(chan struct{}),
			appRemoved:        make(chan struct{}),
		}
		// Neither agentRemoved nor appRemoved ever closes; teardown must skip
		// waiting on the handed-off appRemoval because the agent inspect said
		// State.Running == true.
		_, _ = runFakeTeardown(t, daemon, true, false)
		if got := daemon.appInspectCount.Load(); got != 0 {
			t.Fatalf("app ContainerInspect called %d time(s) while agent still runs; expected 0", got)
		}
	})
}

type registerAppWiringDaemon struct {
	kdocker.Client
	exited      atomic.Bool
	watchCalled chan string
	removed     chan container.WaitResponse
}

func (d *registerAppWiringDaemon) ContainerInspect(_ context.Context, _ string) (container.InspectResponse, error) {
	if !d.exited.Load() {
		return container.InspectResponse{}, cerrdefs.ErrNotFound
	}
	return container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{
			State: &container.State{Status: "exited", Running: false},
		},
	}, nil
}

func (d *registerAppWiringDaemon) ContainerRemove(_ context.Context, _ string, _ container.RemoveOptions) error {
	return cerrdefs.ErrNotFound
}

func (d *registerAppWiringDaemon) ContainerList(_ context.Context, _ container.ListOptions) ([]container.Summary, error) {
	return nil, nil
}

func (d *registerAppWiringDaemon) ContainerKill(_ context.Context, _ string, _ string) error {
	return nil
}

func (d *registerAppWiringDaemon) ContainerWait(ctx context.Context, name string, _ container.WaitCondition) (<-chan container.WaitResponse, <-chan error) {
	select {
	case d.watchCalled <- name:
	default:
	}
	errCh := make(chan error, 1)
	go func() {
		<-ctx.Done()
		errCh <- ctx.Err()
	}()
	return d.removed, errCh
}

// TestRegisterAppWiresAppRemovalWatchToDockerAgentRun verifies the production
// wiring in AgentClient.registerApp: a --rm docker-run App created by
// registerApp hands its RemovalWatch to the active docker agentRun so App.Run
// returns without burning its pre-stop wait and agent teardown receives the
// armed watch via run.takeAppRemovals().
func TestRegisterAppWiresAppRemovalWatchToDockerAgentRun(t *testing.T) {
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	bin := filepath.Join(dir, "docker")
	script := `#!/bin/sh
: > "` + started + `"
trap 'exit 0' INT TERM
while [ -d "` + dir + `" ]; do sleep 0.02; done
exit 0
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake docker: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	daemon := &registerAppWiringDaemon{
		watchCalled: make(chan string, 4),
		removed:     make(chan container.WaitResponse, 1),
	}
	run := &agentRun{}
	run.openAppRemovals(engineWaitContainer)
	a := &AgentClient{
		logger:       zap.NewNop(),
		conf:         &config.Config{InstallationID: "install-id"},
		dockerClient: daemon,
		run:          run,
	}

	usrApp := a.registerApp("docker run --rm --name app-wired-test busybox:1.37", models.SetupOptions{
		Container:   "app-wired-test",
		CommandType: string(utils.DockerRun),
	})

	appCtx, appCancel := context.WithCancel(context.Background())
	done := make(chan models.AppError, 1)
	go func() { done <- usrApp.Run(appCtx) }()

	awaitFile(t, "fake docker start", started)
	daemon.exited.Store(true)
	appCancel()

	select {
	case gotName := <-daemon.watchCalled:
		if gotName != "app-wired-test" {
			t.Fatalf("ContainerWait container = %q, want app-wired-test", gotName)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("App.Run did not arm RemovalWatch on cancel")
	}

	// daemon.removed is NOT sent yet: if registerApp did not wire
	// SetOnAppRemovalWatch, App.Run would block for the 8s appRemovalWaitBudget
	// and run.takeAppRemovals() would be empty.
	select {
	case appErr := <-done:
		if appErr.AppErrorType != models.ErrCtxCanceled {
			t.Fatalf("App.Run error type = %v (err=%v), want ErrCtxCanceled", appErr.AppErrorType, appErr.Err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("App.Run blocked on pre-stop appRemoval wait; registerApp did not wire SetOnAppRemovalWatch")
	}

	watches := run.takeAppRemovals()
	if len(watches) != 1 || watches[0] == nil {
		t.Fatalf("run.takeAppRemovals() = %d watches, want 1 (registerApp must wire SetOnAppRemovalWatch)", len(watches))
	}

	// Confirm the handed-off watch is still armed for agent teardown.
	waitDone := make(chan struct{})
	go func() {
		watches[0].Wait(context.Background(), zap.NewNop())
		close(waitDone)
	}()
	select {
	case <-waitDone:
		t.Fatal("handed-off RemovalWatch.Wait returned before engine reported removal")
	case <-time.After(150 * time.Millisecond):
	}
	daemon.removed <- container.WaitResponse{}
	select {
	case <-waitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("handed-off RemovalWatch.Wait did not return after engine reported removal")
	}
}
