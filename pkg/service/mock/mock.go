package mock

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/ids"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/service/record"
	"go.keploy.io/server/v3/utils"
	stallclock "go.keploy.io/server/v3/utils/stall"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
)

// mockService implements Service for the `keploy mock record|replay` flow.
type mockService struct {
	ids *ids.Map
	// console is where the replay names each call no mock answered whole,
	// for the user's eyes only and never for its log (sayMisses): keploy's
	// console, which keploy's CLI sets (SetConsole). nil, as New leaves it,
	// says nothing; MissesFile names every call either way.
	console io.Writer
	// drainClock is the clock the run's end measures its drain's stall on
	// (teardownDrain): nil, keploy's own runnable time; a test drives its
	// own.
	drainClock stallclock.Clock
	// servedAnnounced remembers which mocks have already been reported as
	// served, so the poll loop and the end-of-run flush cannot announce the
	// same mock twice. Guarded because the two run on different goroutines.
	servedAnnouncedMu sync.Mutex
	servedAnnounced   map[string]struct{}

	logger          *zap.Logger
	instrumentation Instrumentation
	mockDB          MockDB
	mappingDB       MappingDB // may be nil (suite-level only)
	testDB          TestDB    // set only for --record-requests
	store           Store
	hooks           record.RecordHooks // reused so enterprise obfuscation/encryption applies on record
	config          *config.Config
	// userCommand is the test command exactly as the user gave it. A build
	// that instruments natively rewrites config.Command after construction --
	// on macOS it becomes `DYLD_INSERT_LIBRARIES='/tmp/keploy-native-<pid>/…'
	// KEPLOY_SHIM_CTRL=… <command>` -- and that launch line is not the user's
	// command: recorded in the replay receipt it leaked a temp path, and
	// `keploy mock status` handed it back to agents as the command to run.
	// Held as utils.AppCommand: a log line names it by its program.
	userCommand utils.AppCommand
	// claims are, the run's claims (windows with
	// Claim set), which readWindows takes out of the windows it returns: a
	// record tags each pool mock with the key of the claim it was made
	// under (claimKeyOf).
	claims []models.ScopeWindow
	// refusals are, what the run's wire refused
	// (windows with Refused set), which readWindows takes out of the
	// windows it returns: the replay's receipt names them.
	refusals []models.RunRefusal
	// live and mocked are, where the run's calls
	// to local listeners went (windows with Live or Mocked set), which
	// readWindows takes out of the windows it returns: the per-test
	// receipts carry them to keploy's summary.
	live   []models.LiveRow
	mocked []models.MockedRow
	// realListed is, the mock.real destinations
	// each test's recording lists (mappings.yaml real:), by test ID, read
	// as a replay pushes the tests' clocks: the replay's receipt carries
	// them, for the verdict's rule 4 and UNFROZEN rows.
	realListed map[string][]string
	// mockOwners is, the tests that own each mock
	// of the per-test table the replay pushed (models.MockOwners), set by
	// pushProvenTable: the receipt names, on a test's miss that is another
	// test's recording, that test (withRecordedIn).
	mockOwners map[string][]string
	// skippedReadOf is, each read of a test the
	// replay's gate skips that pushProvenTable moved to the worker scope,
	// with that test (skippedReads' moved): the receipt names, on a miss one
	// past such a read (models.RepeatNote.SkippedRead), its test
	// (withSkippedTest).
	skippedReadOf map[string]string
	// series is, each series a declared rule
	// placed in the worker scope (models.MockEntry.Series), as
	// pushProvenTable read the set's mappings: each is required once per run
	// when it is due (requiredNotMade).
	series map[string]seriesDue
	// placed is, as series is, every series a declared rule (or keploy
	// record's own trail move) placed in the worker scope, the ones served,
	// not required, among them (placedSeries): what the run's RULE USED
	// lines count.
	placed map[string]seriesDue
	// repeats is what the run's end read of how many calls in tests each
	// series answered past its recorded count (readSeriesRepeats).
	repeats seriesRepeats
	// consumed is what the agent consumed, as every read of the run read it
	// (the wait for the series the run owes, awaitRequiredSeries, then the
	// run's end, reportOutcome), each recording once.
	consumed consumedReads
}

// New constructs the mock record/replay service. mappingDB and hooks may be nil
// (a nil hooks becomes a no-op; a nil mappingDB disables per-test scoping).
// store must be non-nil — pass FileStore for OSS.
func New(
	logger *zap.Logger,
	instrumentation Instrumentation,
	mockDB MockDB,
	mappingDB MappingDB,
	store Store,
	hooks record.RecordHooks,
	cfg *config.Config,
) Service {
	if hooks == nil {
		hooks = record.BaseRecordHooks{}
	}
	if store == nil {
		store = FileStore{}
	}
	return &mockService{
		logger:          logger,
		instrumentation: instrumentation,
		mockDB:          mockDB,
		mappingDB:       mappingDB,
		store:           store,
		hooks:           hooks,
		config:          cfg,
		userCommand:     utils.NewAppCommand(cfg.Command),
	}
}

// Overridable lets a downstream build (enterprise) swap the store and record
// hooks on a constructed mock service — the same post-construction override
// pattern Recorder.SetRecordHooks uses. The CLI's mock command type-asserts to
// this so enterprise can inject a registry-backed store and secret-obfuscation
// hooks without a mock-specific constructor.
type Overridable interface {
	SetStore(store Store)
	SetRecordHooks(hooks record.RecordHooks)
}

// SetStore replaces the mock-set store (e.g. enterprise's registry-backed store).
func (m *mockService) SetStore(store Store) {
	if store != nil {
		m.store = store
	}
}

// SetTestDB gives Record a store for the app's incoming requests (--record-requests).
func (m *mockService) SetTestDB(db TestDB) {
	m.testDB = db
}

// SetConsole makes w the service's console (mockService.console): keploy's
// CLI sets os.Stdout. A program that embeds the service sets it only to a
// place that is for the user's eyes alone, never to a stream its log is
// written from. nil says nothing.
func (m *mockService) SetConsole(w io.Writer) {
	m.console = w
}

// SetRecordHooks replaces the record hooks (e.g. enterprise secret obfuscation).
func (m *mockService) SetRecordHooks(hooks record.RecordHooks) {
	if hooks != nil {
		m.hooks = hooks
	}
}

// setName returns the configured mock-set name, defaulting to "default".
func (m *mockService) setName() string {
	name := m.config.Mock.Name
	if name == "" {
		return "default"
	}
	return name
}

// A replay's windows are never bounded: whatever they carry the begins keploy
// refused, which fail the run (readWindows). Those reads are what keploy's
// verdict rests on, and none has a deadline (design rule 15): the agent's
// answer, the connection's close or the run's context ends each, and the user
// ends the epilogueRead ones at a second interrupt.
//
// Natively the agent is keploy's own sibling and is alive right through
// teardown, so those reads always answer. Under compose the runner exiting is
// what stops the whole project — the agent service included — so every one of
// them is fired at an agent that is dying in that instant. (The replay's
// outcome is the exception: the agent leaves it as it stops, and it is read
// back from the stopped container instead -- ComposeOutcomeReader.) The agent
// client refuseProvenDocker refuses a docker command (docker compose, docker
// run, docker start) before anything starts. Inside a container keploy cannot
// tell which process runs the tests (a test process's claim is refused), and
// under compose the agent stops with the project, before a record can read
// what each test did: a run that could only end unjudged is refused up front
// instead.
func (m *mockService) refuseProvenDocker(verb string) error {
	if !utils.IsDockerCmd(utils.CmdType(m.config.CommandType)) {
		return nil
	}
	return fmt.Errorf("keploy mock %[1]s runs the test command natively: inside a container keploy cannot tell which process runs the tests, or read what each of them did. "+
		"Run the test command itself through keploy (keploy mock %[1]s -c \"go test -p 1 -json ./...\")", verb)
}

// isDockerCompose reports whether the wrapped command is a compose project.
// Compose inverts the usual startup order — see startComposeApp.
func (m *mockService) isDockerCompose() bool {
	return utils.CmdType(m.config.CommandType) == utils.DockerCompose
}

// startComposeApp resolves the ordering circularity compose introduces. It
// returns a non-nil channel — the one the project's eventual exit arrives on —
// exactly when it returns a nil error and the command is a compose one; the
// caller otherwise keeps the normal order and runs the app last.
//
// Under compose the keploy agent is itself a service in the compose project
// keploy generates, so it does not exist until the wrapped `docker compose up`
// runs. Yet handing over mock.real and arming the proxy need a live agent, and
// natively the app is the last thing started. So the project is brought up
// here, concurrently, and the caller receives its exit off the returned channel
// where it would otherwise have called Run.
//
// That would leave the app racing the proxy, which is what releaseComposeApp
// exists to prevent: the app service is gated behind the agent service's
// healthcheck, and that healthcheck only passes once keploy posts /agent/ready.
// This function therefore waits only for the agent to become REACHABLE; the
// app stays parked at its healthcheck until the caller has handed over
// mock.real and armed the proxy.
func (m *mockService) startComposeApp(ctx context.Context, errGrp *errgroup.Group, phase string, stopNoticeFrom context.Context) (chan models.AppError, error) {
	if !m.isDockerCompose() {
		return nil, nil
	}

	appExit := make(chan models.AppError, 1)
	errGrp.Go(func() error {
		exit := models.AppError{AppErrorType: models.ErrInternal, Err: errors.New("the app runner panicked")}
		defer utils.Recover(m.logger)
		defer func() { appExit <- exit }()
		if stopNoticeFrom != nil {
			exit = m.runStopNoted(stopNoticeFrom, ctx)
		} else {
			exit = m.instrumentation.Run(ctx, models.RunOptions{AppCommand: m.config.Command})
		}
		return nil
	})

	m.logger.Info("waiting for the keploy-agent compose service to come up",
		zap.String("agent-uri", pkg.ShownAgentURI(m.config.AgentURI())))

	agentCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	agentReadyCh := make(chan bool, 1)
	go pkg.AgentHealthTicker(agentCtx, m.logger, m.config.AgentURI, agentReadyCh)
	agentStart := pkg.WatchAgentStart(agentCtx, m.instrumentation)

	select {
	case ready, ok := <-agentReadyCh:
		if ok && ready {
			return appExit, nil
		}
		return nil, ctx.Err()
	case err := <-agentStart:
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("the keploy-agent docker compose started did not come up: %w", err)
	case appErr := <-appExit:
		if err := m.composeAgentFailure(); err != nil {
			return nil, err
		}
		m.propagateExit(appErr, phase)
		if appErr.ExitCode > 0 {
			return nil, fmt.Errorf("the compose project exited with code %d while keploy was waiting for the keploy-agent to come up", appErr.ExitCode)
		}
		return nil, fmt.Errorf("the compose project stopped while keploy was waiting for the keploy-agent to come up: %w", appErr)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// composeAgentFailure is the keploy-agent compose service having stopped while
// the app still needed it, as keploy's own failure, or nil.
func (m *mockService) composeAgentFailure() error {
	reader, ok := m.instrumentation.(ComposeAgentFailureReader)
	if !ok || !m.isDockerCompose() {
		return nil
	}
	return reader.ComposeAgentFailure()
}

// composeEnd is what ended a compose recording when the test command's own
// end, appExit, does not stand, or nil.
func (m *mockService) composeEnd(appExit int) error {
	reader, ok := m.instrumentation.(ComposeEndReader)
	if !ok || !m.isDockerCompose() {
		return nil
	}
	return reader.ComposeEndAfterReady(appExit)
}

// composeAgentLogTail returns the last redacted log lines from the compose
// keploy-agent container, or "" if unavailable.
func (m *mockService) composeAgentLogTail(ctx context.Context) string {
	reader, ok := m.instrumentation.(ComposeAgentLogsReader)
	if !ok || !m.isDockerCompose() {
		return ""
	}
	return reader.ComposeAgentLogTail(ctx)
}

// releaseComposeApp releases the app service, which has been parked at its
// healthcheck ever since startComposeApp brought the project up.
func (m *mockService) releaseComposeApp(ctx context.Context) error {
	if !m.isDockerCompose() {
		return nil
	}
	m.logger.Debug("marking the keploy-agent ready; the compose app service is released now")
	return m.instrumentation.MakeAgentReadyForDockerCompose(ctx)
}

// stopBeganNotifier is an Instrumentation that can tell the agent a
// recording's stop has begun (the agent client's NotifyStopBegun).
type stopBeganNotifier interface {
	NotifyStopBegun(ctx context.Context) error
}

// runUntilStopNoted returns the context the recorded test command runs on,
// with ctx's values, and ran, which releases it once the command's run has
// returned. ctx is parent's child (the recording's errgroup context). A stop
// of the user's (parent ends: Ctrl+C, or the record timer's stop) ends the
// command only once the agent has been told the recording's stop has begun,
// so the calls the command still has in flight are cut by a stop the agent
// knows of, and record no fault; ended with the stop, the command was killed
// first, and a call it had open was recorded as the application's giving up.
// keploy's own failure (ctx ends, parent does not) ends the command at once,
// with no notice: no stop of the user's began.
//
// One callback on ctx's end decides both, in that order: parent's end ends
// ctx too, and a context's Err is set before its children end, so the
// callback reads whose end it is; the notice, when there is one, returns
// before the command's context ends, with no second callback to race it.
func (m *mockService) runUntilStopNoted(parent, ctx context.Context) (runCtx context.Context, ran func()) {
	runCtx, stopRun := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() {
		if parent.Err() != nil {
			m.notifyStopBegun()
		}
		stopRun()
	})
	return runCtx, func() {
		stop()
		stopRun()
	}
}

// runStopNoted runs the recorded test command until it exits, on
// runUntilStopNoted's context (parent: the user's; ctx: the recording's), and
// releases that context once the run has returned, so a stop of the user's
// after it tells the agent nothing: no call of the command's is left to cut.
func (m *mockService) runStopNoted(parent, ctx context.Context) models.AppError {
	runCtx, ran := m.runUntilStopNoted(parent, ctx)
	defer ran()
	return m.instrumentation.Run(runCtx, models.RunOptions{AppCommand: m.config.Command})
}

// notifyStopBegun tells the agent the recording's stop has begun, bounded so
// an agent that does not answer cannot hold the stop. One that did not take
// it is said at WARN: a call the stop cuts may then be recorded as a timeout
// fault the application never met.
func (m *mockService) notifyStopBegun() {
	n, ok := m.instrumentation.(stopBeganNotifier)
	if !ok {
		return
	}
	notifyCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := n.NotifyStopBegun(notifyCtx); err != nil {
		m.logger.Warn("keploy could not tell the agent the recording is stopping: a call the stop cuts may be recorded as a timeout fault",
			zap.Error(err), zap.String("next_step", "check the mock's fault in the recording, or record again"))
	}
}

// notifyShutdown tells the agent the session is ending so connection errors are
// logged at debug level. The notification is bounded so an unresponsive agent
// can't hang teardown; with --from-container, restoring the user's container
// afterwards waits for the agent container to exit, or for a second Ctrl+C
// (AgentClient.RestoreFromContainer).
func (m *mockService) notifyShutdown() {
	notifyCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := m.instrumentation.NotifyGracefulShutdown(notifyCtx); err != nil {
		m.logger.Debug("failed to notify agent of graceful shutdown", zap.Error(err))
	}
}

// propagateExit mirrors the wrapped runner's exit status onto keploy's own
// process exit code (utils.ErrCode), so a wrapped `pytest`/`go test` failure
// fails the keploy process — the contract every CI job depends on. A clean
// runner exit leaves ErrCode at 0. phase is "record" or "replay" for logging.
func (m *mockService) propagateExit(appErr models.AppError, phase string) {
	switch appErr.AppErrorType {
	case models.ErrAppStopped:
		// Clean exit (code 0). Success.
		m.logger.Info("test command finished successfully", zap.String("phase", phase))
	case models.ErrCtxCanceled, "":
		// User interrupt or nothing to report — leave ErrCode untouched.
	case models.ErrUnExpected, models.ErrCommandError:
		code := appErr.ExitCode
		if code <= 0 {
			code = 1
		}
		utils.ErrCode = code
		m.logger.Info("test command exited non-zero; mirroring its exit code",
			zap.String("phase", phase), zap.Int("exitCode", code))
	default:
		utils.ErrCode = 1
		m.logger.Info("test command did not complete cleanly", zap.String("phase", phase), zap.String("reason", string(appErr.AppErrorType)))
	}
}
