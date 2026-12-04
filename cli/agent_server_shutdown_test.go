package cli

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/bpfsafety"
	"go.keploy.io/server/v3/pkg/agent/routes"
	"go.keploy.io/server/v3/pkg/agent/token"
	"go.keploy.io/server/v3/pkg/service/agent"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestAgentServerJoinTimeoutDefaultBelowPodGracePeriod(t *testing.T) {
	got := agentServerJoinTimeout()
	want := routes.ServerShutdownBound() + agentServerJoinSlack
	if got != want {
		t.Fatalf("agentServerJoinTimeout() = %v, want %v", got, want)
	}
	const defaultPodTerminationGrace = 30 * time.Second
	if got >= defaultPodTerminationGrace {
		t.Fatalf("agentServerJoinTimeout() = %v, must stay below default pod terminationGracePeriodSeconds (%v)", got, defaultPodTerminationGrace)
	}
}

func TestWaitForAgentServer_PastCancelDeadline(t *testing.T) {
	t.Run("already-finished server succeeds with no warning even after deadline", func(t *testing.T) {
		core, logs := observer.New(zap.WarnLevel)
		done := make(chan struct{})
		close(done)
		if !waitForAgentServer(zap.New(core), done, time.Now().Add(-5*time.Second), 500*time.Millisecond) {
			t.Fatal("waitForAgentServer returned false for an already-closed serverDone channel")
		}
		if logs.Len() != 0 {
			t.Fatalf("unexpected warnings: %v", logs.All())
		}
	})

	t.Run("wedged server returns immediately once anchored deadline has elapsed", func(t *testing.T) {
		core, logs := observer.New(zap.WarnLevel)
		never := make(chan struct{})
		start := time.Now()
		if waitForAgentServer(zap.New(core), never, time.Now().Add(-5*time.Second), 500*time.Millisecond) {
			t.Fatal("waitForAgentServer returned true for a wedged server")
		}
		if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
			t.Fatalf("waitForAgentServer slept %v even though anchored deadline already passed", elapsed)
		}
		if logs.FilterMessageSnippet("agent HTTP server did not finish shutting down within timeout").Len() != 1 {
			t.Fatalf("expected one timeout warning, got %v", logs.All())
		}
	})
}

type delayedTeardownAgentSvc struct {
	agent.Service
	port            int
	teardownDelay   time.Duration
	setupErr        error
	waitBeforeErrCh <-chan struct{}
}

func (s *delayedTeardownAgentSvc) Setup(ctx context.Context, startCh chan int) error {
	select {
	case startCh <- s.port:
	case <-ctx.Done():
		return nil
	}
	if s.setupErr != nil {
		if s.waitBeforeErrCh != nil {
			<-s.waitBeforeErrCh
		}
		return s.setupErr
	}
	<-ctx.Done()
	if s.teardownDelay > 0 {
		time.Sleep(s.teardownDelay)
	}
	return context.Canceled
}

// TestAgentShutdownJoinWaitsForServerBeforeReturning verifies that RunE waits
// for startAgentServer to complete its drain after Setup returns, and exits
// promptly once the server finishes.
func TestAgentShutdownJoinWaitsForServerBeforeReturning(t *testing.T) {
	origStart := startAgentServer
	origTimeout := agentServerJoinTimeout
	t.Cleanup(func() {
		startAgentServer = origStart
		agentServerJoinTimeout = origTimeout
	})

	serverStarted := make(chan struct{})
	releaseServer := make(chan struct{})
	var serverFinished atomic.Bool

	startAgentServer = func(ctx context.Context, _ *zap.Logger, _ int, _ bool, _ http.Handler) {
		close(serverStarted)
		<-ctx.Done()
		<-releaseServer
		serverFinished.Store(true)
	}
	agentServerJoinTimeout = func() time.Duration { return 5 * time.Second }

	t.Setenv(token.Env, testAgentToken)
	utils.ErrCode = 0
	t.Cleanup(func() { utils.ErrCode = 0 })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	svc := &delayedTeardownAgentSvc{port: 1}
	cmd := Agent(ctx, zap.NewNop(), &config.Config{}, agentSvcFactory{svc: svc}, agentFlags{})

	runDone := make(chan error, 1)
	go func() { runDone <- cmd.RunE(cmd, nil) }()

	select {
	case <-serverStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("startAgentServer was not invoked")
	}

	cancel()

	// Setup returns immediately, but RunE must still be waiting on startAgentServer.
	select {
	case err := <-runDone:
		t.Fatalf("RunE returned (%v) before startAgentServer finished (serverFinished=%v)", err, serverFinished.Load())
	case <-time.After(150 * time.Millisecond):
	}
	if serverFinished.Load() {
		t.Fatal("serverFinished should still be false while releaseServer is held")
	}

	close(releaseServer)

	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("RunE returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunE did not return after startAgentServer finished")
	}
	if !serverFinished.Load() {
		t.Fatal("RunE returned without startAgentServer finishing")
	}
	if utils.ErrCode != 0 {
		t.Fatalf("utils.ErrCode = %d, want 0", utils.ErrCode)
	}
}

// TestAgentShutdownJoinAnchorsDeadlineToContextCancel verifies that when Setup
// spends time tearing down after ctx is cancelled, the join timeout is measured
// from cancellation rather than stacking on top of Setup's teardown duration.
func TestAgentShutdownJoinAnchorsDeadlineToContextCancel(t *testing.T) {
	origStart := startAgentServer
	origTimeout := agentServerJoinTimeout
	t.Cleanup(func() {
		startAgentServer = origStart
		agentServerJoinTimeout = origTimeout
	})

	serverStarted := make(chan struct{})
	unblockWedged := make(chan struct{})
	t.Cleanup(func() { close(unblockWedged) })

	startAgentServer = func(_ context.Context, _ *zap.Logger, _ int, _ bool, _ http.Handler) {
		close(serverStarted)
		<-unblockWedged
	}
	// Setup teardown (300ms) already exceeds the 200ms join timeout anchored at
	// ctx cancellation, so once Setup returns RunE must exit right away instead
	// of waiting another 200ms.
	agentServerJoinTimeout = func() time.Duration { return 200 * time.Millisecond }

	t.Setenv(token.Env, testAgentToken)
	utils.ErrCode = 0
	t.Cleanup(func() { utils.ErrCode = 0 })

	core, logs := observer.New(zap.WarnLevel)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var setupReturnedAt time.Time
	svc := &delayedTeardownAgentSvc{
		port:          1,
		teardownDelay: 350 * time.Millisecond,
	}
	cmd := Agent(ctx, zap.New(core), &config.Config{}, agentSvcFactory{svc: svc}, agentFlags{})

	runDone := make(chan error, 1)
	go func() {
		err := cmd.RunE(cmd, nil)
		runDone <- err
	}()

	select {
	case <-serverStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("startAgentServer was not invoked")
	}

	cancelAt := time.Now()
	cancel()

	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("RunE returned error: %v", err)
		}
		setupReturnedAt = time.Now()
	case <-time.After(5 * time.Second):
		t.Fatal("RunE hung past anchored join timeout")
	}

	total := setupReturnedAt.Sub(cancelAt)
	// Without anchoring to cancelAt, total would be >= 350ms + 200ms = 550ms.
	if total >= 500*time.Millisecond {
		t.Fatalf("RunE took %v after cancel; expected join deadline anchored to cancelAt (not stacked on top of Setup teardown)", total)
	}
	if logs.FilterMessageSnippet("agent HTTP server did not finish shutting down within timeout").Len() != 1 {
		t.Fatalf("expected one timeout warning, got %v", logs.All())
	}
}

// TestAgentShutdownCancelsServerWhenSetupFailsWithoutContextCancel verifies
// that if Setup returns an error after starting the HTTP server while the root
// ctx is still live, RunE cancels the server's context, joins it cleanly, and
// preserves the failure exit code.
func TestAgentShutdownCancelsServerWhenSetupFailsWithoutContextCancel(t *testing.T) {
	origStart := startAgentServer
	origTimeout := agentServerJoinTimeout
	t.Cleanup(func() {
		startAgentServer = origStart
		agentServerJoinTimeout = origTimeout
	})

	serverStarted := make(chan struct{})
	var serverSawCancel, serverExited atomic.Bool

	startAgentServer = func(ctx context.Context, _ *zap.Logger, _ int, _ bool, _ http.Handler) {
		close(serverStarted)
		<-ctx.Done()
		serverSawCancel.Store(true)
		time.Sleep(50 * time.Millisecond)
		serverExited.Store(true)
	}
	agentServerJoinTimeout = func() time.Duration { return 5 * time.Second }

	t.Setenv(token.Env, testAgentToken)
	utils.ErrCode = 0
	t.Cleanup(func() { utils.ErrCode = 0 })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	svc := &delayedTeardownAgentSvc{
		port:            1,
		setupErr:        errors.New("proxy crashed after port handoff"),
		waitBeforeErrCh: serverStarted,
	}
	cmd := Agent(ctx, zap.NewNop(), &config.Config{}, agentSvcFactory{svc: svc}, agentFlags{})
	if err := cmd.RunE(cmd, nil); err != nil {
		t.Fatalf("RunE returned %v", err)
	}
	if !serverSawCancel.Load() || !serverExited.Load() {
		t.Fatalf("serverSawCancel=%v serverExited=%v; RunE did not cancel and join server after Setup failure",
			serverSawCancel.Load(), serverExited.Load())
	}
	if utils.ErrCode != utils.ExitKeployError {
		t.Fatalf("utils.ErrCode = %d, want %d", utils.ErrCode, utils.ExitKeployError)
	}
}

type blockingSetupHook struct {
	entered   chan struct{}
	cancelled atomic.Bool
}

func (h *blockingSetupHook) AfterSetup(ctx context.Context) error {
	close(h.entered)
	<-ctx.Done()
	h.cancelled.Store(true)
	return ctx.Err()
}

// TestAgentShutdownCancelsAfterSetupHookWhenSetupFails verifies that
// agent.SetupAgentHook.AfterSetup receives serverCtx (not the uncancelled root
// ctx) so an early Setup failure cancels any blocked startup hook and exits
// promptly without waiting out agentServerJoinTimeout.
func TestAgentShutdownCancelsAfterSetupHookWhenSetupFails(t *testing.T) {
	origHook := agent.SetupAgentHook
	origStart := startAgentServer
	origTimeout := agentServerJoinTimeout
	t.Cleanup(func() {
		agent.SetupAgentHook = origHook
		startAgentServer = origStart
		agentServerJoinTimeout = origTimeout
	})

	hook := &blockingSetupHook{entered: make(chan struct{})}
	agent.SetupAgentHook = hook

	var serverCalled atomic.Bool
	startAgentServer = func(_ context.Context, _ *zap.Logger, _ int, _ bool, _ http.Handler) {
		serverCalled.Store(true)
	}
	agentServerJoinTimeout = func() time.Duration { return 5 * time.Second }

	t.Setenv(token.Env, testAgentToken)
	utils.ErrCode = 0
	t.Cleanup(func() { utils.ErrCode = 0 })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	svc := &delayedTeardownAgentSvc{
		port:            1,
		setupErr:        errors.New("setup failed while AfterSetup hook was running"),
		waitBeforeErrCh: hook.entered,
	}
	cmd := Agent(ctx, zap.NewNop(), &config.Config{}, agentSvcFactory{svc: svc}, agentFlags{})

	start := time.Now()
	if err := cmd.RunE(cmd, nil); err != nil {
		t.Fatalf("RunE returned %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("RunE took %v; expected AfterSetup hook to cancel promptly via serverCtx", elapsed)
	}
	if !hook.cancelled.Load() {
		t.Fatal("AfterSetup hook context was not cancelled when Setup failed")
	}
	if serverCalled.Load() {
		t.Fatal("startAgentServer should not have been called after AfterSetup returned an error")
	}
	if utils.ErrCode != utils.ExitKeployError {
		t.Fatalf("utils.ErrCode = %d, want %d", utils.ErrCode, utils.ExitKeployError)
	}
}

// TestAgentShutdownRunsBPFGracefulShutdownBeforeJoin verifies that RunE
// executes bpfsafety.GracefulShutdown immediately after Setup returns and
// before waiting on waitForAgentServer to finish draining the HTTP server.
func TestAgentShutdownRunsBPFGracefulShutdownBeforeJoin(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("bpfsafety active-work hooks are linux-only")
	}
	bpfsafety.ResetShutdownForTest(t)

	origStart := startAgentServer
	origTimeout := agentServerJoinTimeout
	t.Cleanup(func() {
		startAgentServer = origStart
		agentServerJoinTimeout = origTimeout
	})

	serverStarted := make(chan struct{})
	releaseServer := make(chan struct{})
	disarmRan := make(chan struct{})
	bpfsafety.RegisterDisarmHook(func() {
		close(disarmRan)
	})

	startAgentServer = func(ctx context.Context, _ *zap.Logger, _ int, _ bool, _ http.Handler) {
		close(serverStarted)
		<-ctx.Done()
		<-releaseServer
	}
	agentServerJoinTimeout = func() time.Duration { return 5 * time.Second }

	t.Setenv(token.Env, testAgentToken)
	utils.ErrCode = 0
	t.Cleanup(func() { utils.ErrCode = 0 })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	svc := &delayedTeardownAgentSvc{port: 1}
	cmd := Agent(ctx, zap.NewNop(), &config.Config{}, agentSvcFactory{svc: svc}, agentFlags{})

	runDone := make(chan error, 1)
	go func() { runDone <- cmd.RunE(cmd, nil) }()

	select {
	case <-serverStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("startAgentServer was not invoked")
	}

	cancel()

	// bpfsafety.GracefulShutdown must run BEFORE waitForAgentServer completes
	// (while releaseServer is still held).
	select {
	case <-disarmRan:
	case <-time.After(2 * time.Second):
		close(releaseServer)
		t.Fatal("bpfsafety.GracefulShutdown did not run before waiting on agent HTTP server join")
	}

	close(releaseServer)
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("RunE returned unexpected error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunE did not return after startAgentServer finished")
	}
}
