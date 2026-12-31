// Package agent contains methods for setting up hooks and proxy along with registering keploy clients.
package agent

import (
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/captureloss"
	"go.keploy.io/server/v3/pkg/agent/containerkey"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/ids"
	"go.keploy.io/server/v3/pkg/agent/memoryguard"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	pTls "go.keploy.io/server/v3/pkg/agent/proxy/tls"
	"go.keploy.io/server/v3/pkg/agent/starts"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	kdocker "go.keploy.io/server/v3/pkg/platform/docker"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
)

type ClientMockStorage struct {
	// filtered = resident per-test mocks (only the disk-ineligible ones when
	// diskMocks is set; the full slice on the legacy blob path). unfiltered =
	// resident config/session pool (empty on the streaming path once
	// unfilteredDisk is engaged, except on write-error fallback).
	filtered   []*models.Mock
	unfiltered []*models.Mock
	// diskMocks (non-nil on the streaming path) holds window-eligible per-test
	// mocks on disk; UpdateMockParams loads only the current window from it.
	diskMocks *proxyPkg.DiskMocks
	// unfilteredDisk (non-nil on the streaming path under strict residency or
	// when UnfilteredCount exceeds unfilteredResidentLimit) holds the unfiltered
	// (config/session/connection) pool in a DiskMocks store with bounded
	// resident memory and lazy HTTP/Mongo response spilling.
	unfilteredDisk *proxyPkg.DiskMocks
	// decodedUnf caches a single decoded immutable snapshot of unfilteredDisk
	// for retain-off stagings (BaseTime, mode switches) when keptGen is
	// unchanged and neither replaced nor promotedToSession is non-empty.
	// Callers MUST pass unfOwned=false to FilterConfigMocks*NoDeepCopy so
	// per-test IsFiltered/consume/hydrate writes land on fresh ShallowCopies
	// and never mutate the cached snapshot.
	decodedUnfMu    sync.Mutex
	decodedUnfGen   uint64
	decodedUnf      []*models.Mock
	decodedUnfLoads atomic.Int64
	// id uniquely identifies this published storage generation; keptGen bumps
	// whenever loadKeptLearning updates stored mocks or disk onLoad hooks.
	id      uint64
	keptGen uint64
	// unfilteredWindowSensitive is true if any unfiltered mock can change
	// FilterConfigMocksTierAware routing across timestamp windows (WindowBound
	// or LifetimePerTest). unfilteredModeSensitive is true if any unfiltered
	// mock has window-invariant timestamp routing yet disagrees in order or
	// IsFiltered between FilterConfigMocksTierAware and
	// FilterConfigMocksMapping (half-timed or read-through mocks).
	unfilteredWindowSensitive bool
	unfilteredModeSensitive   bool
	globalPoolMetaOnce        sync.Once
	globalPoolMeta            map[models.Kind]any
	mu                        sync.RWMutex
	// refused names the mocks this store refused under the proven switch
	// (variables this keploy cannot follow, followable): each was logged as
	// it was refused. A mapping that lists one owns nothing for it, and the
	// call it recorded misses (mocksByName). The value says whether the mock
	// is a test mock (data-plane, and no answer the client never read:
	// models.Mock.OutsideTestScopes): one is a recorded call its test is
	// judged for (refusedOf).
	refused map[string]bool
	// statements is the set's statement catalog, read from diskMocks once
	// when it is built (DiskMocks.LoadStatements) and seeded on the proxy when
	// the store is published (seedStatementCatalog); nil with no on-disk store.
	statements []*models.Mock
	// dests is the recording's destinations as its mocks spell them
	// (recordedDests), noted as the mocks are read, before any is parked on
	// disk, and only under the proven switch (its only readers are proven
	// paths); nil until noted.
	dests recordedDests
	// originIdx holds the frozen set-wide origin index pre-built while decoded
	// recordings passed through ingest (StoreMocks, StoreMocksStream,
	// StoreMocksBatch/CommitStoreMocks), before any response was spilled to
	// disk. Frozen strictly before finalizeClientMocks publishes storage.
	originIdx *integrations.OriginIndexSnapshot
	// metrics records per-set residency observability and fail-safe state.
	metrics *setResidencyMetrics
}

type Agent struct {
	logger          *zap.Logger
	coreAgent.Proxy                // embedding the Proxy interface to transfer the proxy methods to the core object
	coreAgent.Hooks                // embedding the Hooks interface to transfer the hooks methods to the core object
	dockerClient    kdocker.Client //embedding the docker client to transfer the docker client methods to the core object
	coreAgent.IncomingProxy
	proxyStarted bool
	config       *config.Config
	// countsCalls: once its proxy was up, the kernel counted the calls
	// waiting for it (the proxy's CountedFromStart: its canary counted, the
	// bytes on its paired connections readable). Latched at the start
	// (latchCounting): a count lost later is a read that cannot vouch for
	// every miss, never a return to reads that do not settle.
	countsCalls atomic.Bool
	// exactMatchingMu serializes Proxy.SetExactMatching, Agent.exactMatching,
	// and pool publication in stageMocks so concurrent staging calls cannot
	// desync Agent vs Proxy, apply stale rollbacks, or run out-of-order disarms.
	exactMatchingMu sync.Mutex
	exactMatching   atomic.Bool
	// readLosses is the agent's count of its capture losses at the last read
	// of a test's misses settled with the switch off (lostSinceLastRead).
	readLosses atomic.Uint64
	// activeClients sync.Map
	// New field for storing client-specific mocks
	clientMocks sync.Map // map[uint64]*ClientMockStorage
	// nextStorageID assigns a monotonic generation to each published
	// ClientMockStorage; stagedUnf tracks the unfiltered snapshot currently
	// staged on Proxy so per-test UpdateMockParams calls can retain it in place.
	nextStorageID atomic.Uint64
	stagedUnfMu   sync.Mutex
	stagedUnf     stagedUnfilteredState
	stagedStartup stagedStartupState
	pass2Win      pass2WindowState
	// concurrentMocks holds a 1-slot overlap-group handoff cache of decoded
	// mocks shared across consecutive concurrent tests in the same staging
	// epoch (storageID + keptGen) so overlapping large payloads are not
	// re-decoded from DiskMocks on every test open.
	concurrentMocksMu        sync.Mutex
	concurrentMocksStorageID uint64
	concurrentMocksKeptGen   uint64
	concurrentMocks          map[string]*models.Mock
	// lastOwnedMocks holds a 1-slot handoff map of the currently open test's
	// decoded owned mocks (keyed by storageID + keptGen) so
	// servePoolAheadAndTrailing hands on unconsumed trailing mocks without
	// re-reading them from DiskMocks, and pops/clears the map immediately.
	lastOwnedMu        sync.Mutex
	lastOwnedStorageID uint64
	lastOwnedKeptGen   uint64
	lastOwnedMocks     map[string]*models.Mock
	Ip                 string

	// stagingMu guards active staged batched storemocks uploads (storemocks_staged.go).
	stagingMu              sync.Mutex
	staging                map[string]*storeMocksStage
	lastCommittedStagingID string
	stagingTTL             time.Duration // 0 uses defaultStoreMocksStageTTL

	// strictLogOnce keeps the Debug "strict mock-window containment is on"
	// line to once per agent process instead of once per test, so a
	// --debug log of a large suite is not swamped by it.
	strictLogOnce sync.Once

	// setupCtx is the Setup-scoped context captured during Setup().
	// It outlives any single /agent/incoming HTTP stream — which is the
	// whole point: StartIncomingProxy uses this instead of the request ctx
	// so the ingress proxy's :8080 listener survives the recorder closing
	// the stream on /record/stop. Without this, k8s-proxy's stop sequence
	// (HTTP graceful-shutdown notification + stream close) collapses the
	// listener while the agent + app are still running, kubelet probes
	// get connection refused, and the pod enters CrashLoopBackOff.
	//
	// Cancellation semantics, exactly: setupCtx is the ctx returned by
	// `errgroup.WithContext(parentCtx)` inside Setup, so it cancels when
	// EITHER (a) the parent ctx cancels — the process-shutdown signal
	// path (SIGTERM via utils/ctx.go), OR (b) any goroutine added to that
	// errgroup returns a non-nil error. (b) is the intended hook-load
	// failure path — if hooks fail mid-flight the proxy should also stop;
	// don't try to decouple this without first auditing what consumes
	// `models.ErrGroupKey` downstream.
	setupCtx context.Context

	// tcChan is the test case channel returned by IncomingProxy.Start.
	// We hold a reference so SetGracefulShutdown can spawn a drainer:
	// the recorder closes its consuming HTTP stream on /record/stop and
	// nothing else reads tcChan after that. Without draining, the 100-
	// slot buffer fills within seconds and subsequent ingress traffic
	// (including kubelet probes) blocks at the channel send.
	//
	// Reads + writes must hold incomingMu — StartIncomingProxy (HTTP
	// /agent/incoming handler) writes, SetGracefulShutdown (a different
	// HTTP handler goroutine) reads when spawning the drainer.
	tcChan chan *models.TestCase

	// drainCancel cancels the currently-active tcChan drainer (if any).
	// SetGracefulShutdown stashes the cancel func of the drainer it
	// spawned; StartIncomingProxy calls it when a new /agent/incoming
	// stream attaches, so a new recording session takes over the channel
	// without competing against the previous session's drainer. A new
	// SetGracefulShutdown after a fresh StartIncomingProxy spawns a
	// fresh drainer — this gives proper session-aware lifecycle (vs the
	// original sync.Once design which left a permanent drainer running
	// after the first /agent/graceful-shutdown and starved any
	// subsequent reconnect's HandleIncoming of test cases).
	//
	// Guarded by drainMu so SetGracefulShutdown and StartIncomingProxy
	// can't race on the cancel. drainDone closes when the active drainer
	// goroutine exits so StartIncomingProxy can join it before taking over
	// tcChan and any handoff-buffered test cases.
	drainCancel context.CancelFunc
	drainDone   chan struct{}
	drainMu     sync.Mutex

	// handoffMu guards the bounded recording-handoff buffer populated by the
	// handoff drainer between an outgoing owner's /agent/graceful-shutdown
	// (Keploy-Record-Handoff: true) and the successor owner's /agent/incoming
	// attach. Never acquire drainMu or incomingMu while holding handoffMu.
	handoffMu       sync.Mutex
	handoffBuf      []*models.TestCase
	handoffBytes    int64
	handoffDropped  uint64
	handoffMaxCount int
	handoffMaxBytes int64
	handoffTTL      time.Duration

	// streamCtx is the request ctx of the latest /agent/incoming stream
	// passed into StartIncomingProxy. The drainer in SetGracefulShutdown
	// waits on its cancellation BEFORE consuming from tcChan — otherwise
	// the drainer races with the still-active HandleIncoming for-loop
	// over the same channel and steals tail-end test cases that the
	// recorder hasn't picked up yet. The /agent/graceful-shutdown call
	// from the recorder precedes its stream close by however long it
	// takes the recorder to drain its own client-side queue and tear
	// the connection down; we must not start consuming during that
	// window.
	//
	// Guarded by incomingMu — see tcChan.
	streamCtx context.Context

	// incomingMu protects streamCtx and tcChan against concurrent access
	// from StartIncomingProxy and SetGracefulShutdown (different HTTP
	// handler goroutines). The single-watcher guarantee — i.e. that
	// reconnecting recorders don't leak ListenForIngressEvents goroutines
	// — is enforced inside IncomingProxy.Start itself (via a sync.Once
	// on the IngressProxyManager), not here, so subsequent Start calls
	// with different IncomingOptions still update the proxy's filtering
	// behavior instead of being silently ignored.
	incomingMu sync.Mutex

	// clockMu serialises the moves of the run's frozen clock (beginTestClock,
	// endTestClock, releaseTestClock) with their state, so a begin and an end
	// that cross never land out of order. clockHeld is the open test (its
	// worker and name) that holds the clock; clockMoved is the test whose
	// move is in force, the zero key when the clock is at the start time.
	// They part when a test's end cannot move the clock back: the test no
	// longer holds it, so the next test can begin, but the clock is still off
	// the start time until a move back succeeds. clockMu is never held while
	// scopeMu is taken.
	clockMu    sync.Mutex
	clockHeld  scopeKey
	clockMoved scopeKey
	// clockHeldStart is the holder's worker's start time (procStartTime),
	// "" when the agent cannot see that process: a begin from another worker
	// while the holder's has exited (or its pid is another process's now)
	// knows the holder's end will never come.
	clockHeldStart string

	// workerSendMu serializes serveWorkerExactly proxy deliveries so two
	// overlapping stagings never deliver ServeExactWorker / AddExactWorker
	// updates out of order. Always acquired strictly outside provenMu and
	// scopeMu.
	workerSendMu sync.Mutex

	// scope state backs the /agent/scope/* and /agent/mock/stats API that a
	// user's test runner (pytest / go test / jest / glue-code) calls to mark
	// per-test boundaries. In record mode it collects the agent-clock window for
	// each named test; in test (replay) mode it uses the CLI-supplied table to
	// restrict the served pool to one test's mocks. All fields guarded by scopeMu.
	scopeMu         sync.Mutex
	workerOpen      map[scopeKey]time.Time // record: (worker PID, test name) -> begin time (agent clock)
	scopeWindows    []models.ScopeWindow   // record: closed per-test windows
	scopeMeta       map[scopeKey]scopeMeta
	givenBytes      int                            // record, proven switch: the bytes of the values the session's tests gave, held with their windows (MaxGivenBytesPerRecord)
	scopeTable      map[string][]string            // replay: test name -> mock names (from mappings.yaml)
	testBegins      map[string]time.Time           // replay: test name -> when it began in its recording (SetTestBegins)
	testReal        map[string][]string            // replay: test name -> the mock.real destinations its recording lists (SetTestBegins)
	testSeeds       map[string]string              // replay: test name -> the seed its recording kept for its browser (SetTestSeeds)
	testCases       map[string][]models.ClientCase // replay: test name -> the requests its client test sent in its recording (SetTestCases)
	testGiven       map[string][]models.GivenValue // replay, proven switch: test ID -> the values it gave when recorded; replaced with the scope table (SetScopeGiven)
	testRepeats     map[string][]models.RepeatRead // replay, proven switch: test ID -> its repeated reads; replaced with the scope table (SetScopeRepeatReads)
	testPool        []string                       // keploy test, proven switch: the set's pool, served between test cases (exact_proven.go)
	testWorker      *testWorkerScope               // keploy test, proven switch: the set's worker scope, compact name/place/flags (exact_proven.go)
	testReached     map[string]bool                // keploy test, proven switch: the set's test cases the run has reached since its staging, begun or passed over (exact_proven.go reachTest)
	testReachAt     map[string]int                 // keploy test, proven switch: each reached test case's place in the order the run reached them (exact_proven.go)
	testOrder       []string                       // keploy test, proven switch: the set's test cases in the order its run takes them up (models.ExactServing.Order)
	testOrderAt     map[string]int                 // keploy test, proven switch: each test case's index in testOrder
	testPassed      int                            // keploy test, proven switch: how many of testOrder, from its start, the run has passed (reachTest)
	testBg          *testBackground                // keploy test, proven switch: the set's background under the background rules, nil for today's (exact_proven.go)
	testWorkerState *exactWorkerTracker            // keploy test, proven switch: incremental cumulative worker state for the current staging (exact_proven.go)
	loadedMocks     int                            // replay: count of mocks stored, for /agent/mock/stats
	// replay: the tests allowed to run (SetScopeGate); nil = every test runs.
	// Cleared by resetScopeState.
	gateRun    map[string]struct{}
	gateReason string
	gateWarned bool // NoteUngatable said so this session
	// replay: the scopes the gate told a harness to skip, each with the
	// outcome the route noted for an end of it not yet read
	// (takeGatedOutcome), and whether noteEndOfGated warned this session.
	gatedScopes    map[scopeKey]string
	gatedEndWarned bool
	// openSeq is each open window's id (models.ScopeWindow.Seq) as the proxy
	// was told it (coreAgent.TestWindowNoter); lastSeq the latest given.
	// Guarded by scopeMu.
	openSeq map[scopeKey]uint64
	lastSeq uint64

	// provenMu guards proven, the single-worker integration wire's state
	// (scope_proven.go), served under the proven switch. Never held while
	// taking scopeMu.
	provenMu sync.Mutex
	proven   provenWire
	// runsOwn is every loss of a session's own the wire made the run's
	// (provenWire.ownedRun: a cut-short end's, or a close counted in a
	// worker's gap between tests), for the agent's life, under provenMu. No
	// count of the proxy's holds one, so CaptureLosses adds them: the run's
	// own verdict (mock replay's and mock record's count of what the agent
	// could not capture while the test command ran) has every loss of the
	// run, those charged to no test among them. A session's reset keeps it,
	// as every count is kept.
	runsOwn models.CaptureLosses
	// session numbers the agent's sessions, each reset moving it on (0
	// before the first), with the wire held: the log of a loss a session
	// left unread names the session it was counted in (resetSession).
	session uint64
	// setRun is the keploy test run whose sessions sessionSets names
	// (models.TestSetSession.Run), "" for none, and setRunFrom its first
	// session: sessionSets has, for each of its latest sessions
	// (models.MaxSessionSets), the test set it served. earlierSets are the
	// losses of that run's earlier sessions that keploy test's next take
	// returns, each naming its set (keepEarlierSetLocked). Under provenMu.
	setRun      string
	setRunFrom  uint64
	sessionSets map[uint64]string
	earlierSets []models.OwnedCaptureLoss
	// instanceGen is, for each keploy instance id, the generation its next
	// claim gets (coreAgent.InstanceValue), for the agent's life: a session's
	// reset keeps it, so no claim of an id is stamped with the value of an
	// earlier one, whose processes' connections may still be open. With the
	// wire held.
	instanceGen [coreAgent.MaxInstanceID + 1]uint32
	// listenerDrops counts what the kernel dropped at the proxy's listener
	// that the tests' ends charged them (settledSince), as their own capture
	// loss, for the agent's life: CaptureLosses reads it with every other
	// count.
	listenerDrops captureloss.Counter
	// wire is held across every operation of the wire (a claim, a begin,
	// an end, the final reap) so they never interleave; taken before
	// provenMu.
	wire wireLock

	// replay, under the proven switch: the start time of the process that
	// opened each window in workerOpen (procStartTime), where it is known.
	openProc map[scopeKey]string

	// record, under the proven switch: the test scope each window in
	// workerOpen opened on the recording's mock manager (recordScope), which
	// tells the recorders what test a call was made in while the test is
	// open (syncMock.TestScope). spanMgr is that manager; nil is the
	// package global's (syncMock.Get).
	openScopes map[scopeKey]*syncMock.TestScope
	spanMgr    *syncMock.SyncMockManager
}

type requestTakerCheckSetter interface {
	SetRequestTakerCheck(func() bool)
}

type requestTakerChecker interface {
	HasRequestTaker() bool
}

func New(logger *zap.Logger, hook coreAgent.Hooks, proxy coreAgent.Proxy, client kdocker.Client, ip coreAgent.IncomingProxy, config *config.Config) *Agent {
	instrumentation := &Agent{
		logger:        logger,
		Hooks:         hook,
		Proxy:         proxy,
		IncomingProxy: ip,
		dockerClient:  client,
		config:        config,
	}
	if coreAgent.ProxyHook != nil && proxy != nil {
		proxy.SetAuxiliaryHook(coreAgent.ProxyHook)
	}
	// Where the run's calls to local listeners went, which the proxy tells
	// under the proven switch only (topology_proven.go).
	if s, ok := proxy.(topologySinkSetter); ok {
		s.SetTopologySink(instrumentation)
	}
	// Let the proxy know whether this agent's ingress has a request taker
	// wired so unbound request-bound variables report that honestly instead
	// of claiming no request reached the application.
	if s, ok := proxy.(requestTakerCheckSetter); ok {
		if chk, ok := ip.(requestTakerChecker); ok {
			s.SetRequestTakerCheck(chk.HasRequestTaker)
		}
	}
	coreAgent.RegisterIncomingProxy(ip)
	// Propagate the connection-pool idle retention from config into
	// the MockManager package default. Reset unconditionally — whether
	// config is present or nil — so a prior setter invocation
	// (embedder, multi-agent test) does not bleed retention state into
	// this agent instance. The setter itself treats <=0 as "revert to
	// the 5-minute default", so both paths below are safe.
	if config != nil {
		proxyPkg.SetConnectionIdleRetention(config.Test.ConnectionPoolIdleRetention)
	} else {
		proxyPkg.SetConnectionIdleRetention(0)
	}
	return instrumentation
}

// agentReadyFile is kdocker.AgentReadyFile, which Setup removes: a variable
// only so that a test running Setup leaves the host's alone.
var agentReadyFile = kdocker.AgentReadyFile

// Setup will create a new app and store it in the map, all the setup will be done here
func (a *Agent) Setup(ctx context.Context, startCh chan int) error {

	// Remove stale readiness file from a previous run so the Docker
	// healthcheck (`cat <AgentReadyFile>`) does not pass before the
	// CLI has stored mocks on the agent. The file is re-created later
	// by the MakeAgentReady HTTP handler in pkg/agent/routes/record.go
	// once setup is complete.
	if err := os.Remove(agentReadyFile); err != nil && !os.IsNotExist(err) {
		a.logger.Debug("failed to remove stale agent readiness file", zap.Error(err))
	}

	// A replay's outcome, left as the agent is stopped for a CLI that cannot
	// ask for it (see stopOutcomePath).
	if path := stopOutcomePath(a.config.Agent.SetupOptions); path != "" {
		a.armStopOutcome(path, utils.RegisterPreCancelHook)
	}

	// The mismatch hints name the command that records this kind of run again.
	mismatch.SetMockMode(a.config.Agent.MockMode)

	a.logger.Debug("Starting the agent in ", zap.String("mode", string(a.config.Agent.Mode)))
	// Setup returns only once what it started is torn down, however it
	// returns: Hook's teardown (the proxy's, which restores nsswitch.conf and
	// removes the CA from the trust store, then the hooks' unload) runs on
	// the group, and once Setup returns the agent command closes the server's
	// producersDone signal, joins HTTP server shutdown, and exits (main). A
	// stop that came before the port handoff, or while Hook was loading,
	// returned at once and so cut that teardown short. stop ends the run
	// whatever ctx does, for a Setup that returns before ctx is done.
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	errGrp, ctx := errgroup.WithContext(ctx)
	ctx = context.WithValue(ctx, models.ErrGroupKey, errGrp)
	tearDown := func() error {
		stop()
		a.closeAllStaging()
		a.logger.Debug("waiting for the agent's teardown before Setup returns")
		return errGrp.Wait()
	}

	// Capture the process-lifetime ctx (with errgroup attached) so
	// StartIncomingProxy can keep the ingress listener alive across
	// /agent/incoming HTTP stream closes.
	a.setupCtx = ctx

	passPortsUint := a.config.Agent.PassThroughPorts

	rules := make([]models.BypassRule, len(a.config.Agent.PassThroughPorts))
	for i, port := range passPortsUint {
		rules[i] = models.BypassRule{
			Port: port,
		}
	}

	err := a.Hook(ctx, models.HookOptions{
		Mode:          a.config.Agent.Mode,
		IsDocker:      a.config.Agent.IsDocker,
		EnableTesting: a.config.Agent.EnableTesting,
		Rules:         rules,
	})
	if err != nil {
		if ctx.Err() != nil {
			// The stop came while the agent was starting: nothing failed.
			a.logger.Info("The agent was stopped while it was starting; stopping what it had started", zap.Error(err))
		} else {
			a.logger.Error("failed to hook into the app", zap.Error(err))
			// The start has failed, here, before the teardown below, which
			// can take long: the CLI that waits for the agent fails it at
			// once, with the code it exits with (cli/agent.go).
			utils.FailBoot(err)
		}
		// What Hook loaded or started before it failed, or before the stop
		// that ended it, is torn down before the process exits.
		if terr := tearDown(); terr != nil && !errors.Is(terr, context.Canceled) {
			utils.LogError(a.logger, terr, "error while tearing down a failed agent setup")
		}
		return err
	}

	// Hooked into the app, the proxy up. The memory guard's start reads the
	// cgroup's files: a stage of the start (utils.BeginBootWork).
	endGuard := utils.BeginBootWork("the memory guard's start")
	err = memoryguard.Start(ctx, a.logger, a.config.Agent.IsDocker, a.config.Agent.MemoryLimit)
	endGuard()
	if err != nil {
		a.logger.Info("Memory guard unavailable, continuing without memory-aware recording. "+
			"Ensure cgroup filesystem is mounted in the container or set --memory-limit=0 to disable.",
			zap.Error(err))
	}

	select {
	case startCh <- int(a.config.Agent.AgentPort):
	case <-ctx.Done():
		a.logger.Info("Context cancelled before agent becomes healthy. Stopping the agent.")
		if terr := tearDown(); terr != nil && !errors.Is(terr, context.Canceled) {
			utils.LogError(a.logger, terr, "error while stopping the agent before it became healthy")
		}
		return nil
	}

	<-ctx.Done()
	err = tearDown()
	if err != nil && !errors.Is(err, context.Canceled) {
		utils.LogError(a.logger, err, "error during agent setup")
		return err
	}
	a.logger.Debug("Context cancelled, stopping the agent")
	return context.Canceled

}

func (a *Agent) StartIncomingProxy(ctx context.Context, opts models.IncomingOptions) (chan *models.TestCase, error) {
	// IncomingProxy.Start is given the agent's Setup-scoped ctx so the
	// ingress proxy's :8080 listener and the WatchBindEvents goroutine
	// outlive any single /agent/incoming HTTP stream — the listener must
	// keep serving kubelet probes and forwarding application traffic
	// right up until the agent process itself receives SIGTERM. See
	// incident notes 2026-05 (CrashLoopBackOff on /record/stop).
	//
	// The CALLER's ctx (the /agent/incoming request) is captured into
	// a.streamCtx so SetGracefulShutdown's drainer can wait for it to
	// cancel — that's the signal the recorder has finished consuming
	// tcChan and the drainer can safely take over without racing.
	//
	// Defensive guard: in the normal CLI boot path, Setup() runs in a
	// goroutine and assigns a.setupCtx before sending the agent port on
	// startCh, so the HTTP server (and any /agent/incoming handler) can
	// only come up after setupCtx is set. But misuse from tests or future
	// embedders that wire this struct manually could skip Setup; passing
	// a nil ctx into IncomingProxy.Start would later panic inside
	// WatchBindEvents on `<-ctx.Done()`. Returning a clear error here
	// makes the misuse diagnosable instead of crashing the agent process.
	if a.setupCtx == nil {
		return nil, errors.New("agent setupCtx is not initialized; ensure Setup() was called before StartIncomingProxy")
	}

	// A recording's incoming stream attaching begins a recording whose app
	// is not stopping (incoming stopping.go). The ingress is told its app is
	// stopping only by a client that started the agent (SetGracefulShutdown),
	// and such a client's streams never reconnect (they resume only to an
	// agent docker compose restarts), so an attach here is never one in the
	// middle of a stop.
	if s, ok := a.IncomingProxy.(interface{ SetStopping(bool) }); ok {
		s.SetStopping(false)
	}

	// IncomingProxy.Start is now idempotent (a sync.Once inside
	// IngressProxyManager.Start gates the ListenForIngressEvents
	// goroutine) AND it updates the proxy's IncomingOptions every call,
	// so we can safely invoke it on each /agent/incoming reconnect to
	// re-apply opts without leaking watchers or stomping in-flight
	// captures. Returns the same tcChan on repeat calls.
	tc := a.IncomingProxy.Start(a.setupCtx, opts)

	// Refresh streamCtx + cache tcChan under the same mutex
	// SetGracefulShutdown reads them under. A reconnecting recorder
	// gets a new request ctx each time, and the drainer must wait on
	// the LATEST one so it doesn't race with whichever HandleIncoming
	// for-loop is currently draining the channel.
	a.incomingMu.Lock()
	a.streamCtx = ctx
	a.tcChan = tc
	a.incomingMu.Unlock()

	// Cancel any drainer left over from a previous session and wait for it to
	// exit before returning tc — without this, a recorder reconnecting after
	// /agent/graceful-shutdown would race with the previous session's drainer
	// on tcChan or handoffBuf. Joining here gives the new session uncontested
	// ownership of both the handoff backlog and tcChan until its own
	// /agent/graceful-shutdown.
	a.drainMu.Lock()
	a.stopDrainerLocked()
	a.drainMu.Unlock()

	a.logger.Debug("Ingress proxy manager started and is listening for bind events.")
	return tc, nil
}

// NoteStopBegun tells the proxy that the recording's stop has begun, before
// the recording client stops the application (Proxy.NoteStopBegun): a call
// the stop cuts then records no fault. It has none of SetGracefulShutdown's
// other effects, which keploy mock record's client asks for after its drain.
func (a *Agent) NoteStopBegun(context.Context) error {
	s, ok := a.Proxy.(interface{ NoteStopBegun() })
	if !ok {
		return errors.New("this agent's proxy cannot note that a recording's stop has begun")
	}
	s.NoteStopBegun()
	return nil
}

// SetGracefulShutdown sets a flag to indicate the application is shutting down gracefully.
// When this flag is set, connection errors will be logged as debug instead of error.
func (a *Agent) SetGracefulShutdown(ctx context.Context) error {
	// Defensive: same misuse case as StartIncomingProxy — a manually-wired
	// Agent that skipped Setup would crash inside the drainer goroutine on
	// `<-a.setupCtx.Done()`. Surface as an error so HandleGracefulShutdown
	// can return 500, matching the no-Warn convention in AGENTS.md.
	if a.setupCtx == nil {
		return errors.New("agent setupCtx is not initialized; ensure Setup() was called before SetGracefulShutdown")
	}

	handoff := models.IsRecordHandoff(ctx)
	if handoff {
		if a.logger != nil {
			a.logger.Debug("Recording owner handoff signaled; buffering tcChan within bounds until successor attaches")
		}
	} else {
		if a.logger != nil {
			a.logger.Debug("Setting graceful shutdown flag on proxy")
		}
		if v, ok := a.clientMocks.Load(uint64(0)); ok {
			if st, _ := v.(*ClientMockStorage); st != nil && st.metrics != nil {
				st.metrics.emitSummaryOnce(a.logger, st)
			}
		}
	}

	// The recorder (k8s-proxy / keploy CLI) closes its /agent/incoming
	// streaming connection right after this call, which means no one
	// drains tcChan anymore. With the listener now decoupled from the
	// request ctx (StartIncomingProxy fix above), traffic keeps flowing
	// through the proxy — and every captured test case still gets sent
	// onto tcChan. Without an explicit drainer the 100-slot buffer
	// fills within a few probe cycles, and subsequent ingress traffic
	// blocks at the channel send.
	//
	// Spin up a SESSION-AWARE drainer: it lives only until either the
	// agent process exits OR the next /agent/incoming stream attaches
	// (StartIncomingProxy cancels and joins us via stopDrainerLocked so the
	// new session gets uncontested ownership of tcChan and any handoff backlog).
	// On a recording-owner handoff (models.WithRecordHandoff), the drainer
	// retains test cases in a bounded buffer (count, bytes, TTL) and counts
	// overflow/TTL drops via syncMock.NoteNotHandedOn without blocking ingress
	// and without calling Proxy.SetGracefulShutdown (which would note a
	// terminal stop and stop packet capture).
	a.incomingMu.Lock()
	tc := a.tcChan
	streamCtx := a.streamCtx
	a.incomingMu.Unlock()

	a.drainMu.Lock()
	a.stopDrainerLocked()
	if !handoff {
		a.clearHandoffBuffer()
	}
	if tc != nil {
		drainCtx, cancel := context.WithCancel(a.setupCtx)
		done := make(chan struct{})
		a.drainCancel = cancel
		a.drainDone = done
		if handoff {
			go a.runHandoffDrainer(drainCtx, done, streamCtx, tc)
		} else {
			go func() {
				defer close(done)
				// Wait for the recorder's /agent/incoming stream to close
				// before consuming. Otherwise this drainer races with the
				// HandleIncoming for-loop over the same tc channel and
				// steals tail-end test cases the recorder hasn't picked
				// up yet — manifests as test cases silently disappearing
				// from the last few seconds of a recording.
				//
				// Note: `Proxy.SetGracefulShutdown` (called below) does
				// NOT stop the ingress CaptureHook from producing new
				// test cases — it only flips an atomic flag that
				// downgrades connection-error severity in the proxy's
				// own logs and stops the optional packet-capture
				// pcap stream. The proxy keeps capturing test traffic
				// until its ctx is cancelled (process SIGTERM). So
				// "wait for streamCtx" is the only correct gate: it
				// guarantees HandleIncoming has stopped reading from
				// tcChan, and the drainer can take over without
				// racing.
				if streamCtx != nil {
					select {
					case <-streamCtx.Done():
					case <-drainCtx.Done():
						return
					}
				}
				for {
					select {
					case <-drainCtx.Done():
						return
					case item, ok := <-tc:
						if !ok {
							return
						}
						// discard — recording session is over
						discardHandoffUpload(a.logger, item)
					}
				}
			}()
		}
	}
	a.drainMu.Unlock()

	if handoff {
		return nil
	}

	// A recording client that drains after its stop (the route marks ctx so)
	// stops the app it started before the agent: a connection the app
	// refuses from here is it gone on purpose (incoming stopping.go).
	if s, ok := a.IncomingProxy.(interface{ SetStopping(bool) }); ok && models.DrainsAfterStop(ctx) {
		s.SetStopping(true)
	}
	return a.Proxy.SetGracefulShutdown(ctx)
}

// SubscribePcap synchronously subscribes w to the proxy's packet
// broadcaster. Returns an unsub func and nil on success; returns an
// error (and nil unsub) when capture is not active. Does not block.
func (a *Agent) SubscribePcap(w io.Writer, flush func()) (func(), error) {
	streamer, ok := a.Proxy.(coreAgent.PcapStreamer)
	if !ok {
		return nil, errors.New("packet capture not supported by this proxy")
	}
	return streamer.SubscribePcap(w, flush)
}

// StreamPcap subscribes w to the proxy's packet broadcaster. Blocks
// until ctx is cancelled. Returns an error when the underlying Proxy
// does not implement PcapStreamer (third-party impls) or when
// capture is not active (--capture-packets was off for this
// session). Error reporting is up to the HTTP layer; the recorder
// treats it as "no stream available".
func (a *Agent) StreamPcap(ctx context.Context, w io.Writer, flush func()) error {
	unsub, err := a.SubscribePcap(w, flush)
	if err != nil {
		return err
	}
	defer unsub()
	<-ctx.Done()
	return nil
}

// StreamKeylog subscribes w to the package-level NSS keylog fanout.
// Blocks until ctx is cancelled. Always succeeds — when capture is
// off the sink is just empty and w receives no bytes until the
// recorder also turns capture on (or the call ends).
func (a *Agent) StreamKeylog(ctx context.Context, w io.Writer) error {
	unsub := pTls.AddKeyLogSubscriber(w)
	defer unsub()
	<-ctx.Done()
	return nil
}

// outgoingMockBufferBytes is the byte budget for the agent → CLI mock
// channel. This is the *design* unit — operators (and the comment
// block in pkg/agent/proxy/syncMock/syncMock.go's drop log) reason
// about memory, not slot count, and PR #4172's relay-layer cap
// (DefaultPerConnCap, also bytes) uses the same convention. At
// 64 MiB this matches PR #4172's per-connection budget, which keeps
// the two layers symmetric and easy to audit against the agent's
// cgroup limit.
//
// Implementation detail: a Go channel is slot-counted, so the
// runtime cap is derived as outgoingMockBufferBytes / nominalMockSizeBytes.
// nominalMockSizeBytes is an *estimate* of "what one mock typically
// costs in memory" — it is NOT a measured average, and the runtime
// neither tracks per-mock byte size nor enforces this value as a
// per-mock ceiling. It exists solely to translate the design-unit
// byte budget into the slot count Go channels actually need.
//
// 4 KiB was picked from the per-mock size distribution observed in
// production bundles (provider-engagement test EKS, 2026-05-04:
// median ~1 KiB, mean ~2.3 KiB, p95 ~10 KiB, max ~27 KiB). 4 KiB
// sits between mean and p95 — high enough that workloads with
// mostly-typical mocks fit comfortably under the byte budget, low
// enough that workloads skewed toward p95 still get a useful number
// of slots. A workload with consistently-larger mocks (e.g. mostly
// p95+ Postgres rows) will pin proportionally more memory at slot
// cap than the nominal 64 MiB; this is the same expected-vs-worst
// tradeoff every slot-counted Go channel makes.
//
// Bumped (effectively) from 100-slot to 64 MiB-equivalent after
// the same production bundles showed the old 100-slot cap silently
// dropping ≥2048 mocks per pod within minutes of recording start.
// At the bundles' MEAN per-mock size of ~2.3 KiB (computed as
// 1.0 MiB total / 450 mocks for the 8eafdd8e bundle, ~2.2 KiB
// for 452c57e7, ~2.5 KiB for c48b2e08), 100 slots held only
// ~230 KiB worst-case — less than 1/4 of the 1.0 MiB the
// *successful* part of those sessions ended up writing to disk.
// The mean is what matters here, not the median (~1 KiB), because
// the producer fills slots with whatever it produces — bigger
// individual mocks weigh more on the channel even at slot cap.
//
// Why "byte budget then derive" instead of "two independent caps
// (slots AND bytes) like PR #4172"? PR #4172 needs the two-cap shape
// because individual chunks at the relay layer can be up to 32 KiB
// each (forward buffer size) and a single connection might emit
// thousands of them — the slot cap protects against pathological
// chunk-count explosions even when bytes are fine. At the
// outChan layer downstream of the relay, mocks are already
// per-protocol-message granularity (one HTTP req/resp pair, one
// PG query, etc.) — count and bytes track each other much more
// tightly, so a single byte budget is sufficient and avoids the
// "two knobs, both must be set, can drift" maintenance burden.
//
// The drop path itself is unchanged and still intentional: it is
// far better to lose a mock and keep recording than to OOM-kill the
// agent and lose every mock captured in the run. We just stop hitting
// the cliff at trivial loads.
const (
	outgoingMockBufferBytes int64 = 64 * 1024 * 1024 // 64 MiB
	nominalMockSizeBytes    int64 = 4 * 1024         // 4 KiB
	outgoingMockChanCap           = int(outgoingMockBufferBytes / nominalMockSizeBytes)
)

// resetScopeState clears the per-session scope bookkeeping — open scopes, the
// closed per-test windows, and their metadata — at the start of a record or
// replay session. A reused, long-lived agent process (compose, standalone)
// serves many sessions back to back; without this, one session's windows would
// bleed into the next and corrupt the mappings.yaml a later record builds from
// GetScopeWindows. It does NOT touch scopeTable/loadedMocks: the CLI installs
// those for a replay session via SetScopeTable before serving begins. The maps
// are lazily re-created by openWindow/NoteScope, so nil is the correct zero.
func (a *Agent) resetScopeState() {
	a.scopeMu.Lock()
	a.workerOpen, a.openProc = nil, nil
	// A test a previous session left open is no test case of this one, and
	// the proxy must not keep tagging serves with its window id.
	for k := range a.openSeq {
		a.closeSeqLocked(k)
	}
	a.openSeq = nil
	for _, s := range a.openScopes {
		s.Abandon()
	}
	a.openScopes = nil
	a.scopeWindows = nil
	a.scopeMeta = nil
	a.givenBytes = 0
	// A gate belongs to the replay that installed it; the CLI installs this
	// session's after the reset.
	a.gateRun, a.gateReason, a.gateWarned = nil, "", false
	a.gatedScopes, a.gatedEndWarned = nil, false
	// The tests' recorded begins belong to the replay that installed them;
	// the clock's holder is given back by releaseTestClock, before this.
	a.testBegins = nil
	a.testReal = nil
	a.testSeeds = nil
	a.testCases = nil
	// keploy test's pool belongs to the set that staged it.
	a.testPool = nil
	a.testWorker, a.testBg = nil, nil
	a.forgetReached()
	a.scopeMu.Unlock()
}

// beginLogKeySession begins a session's key for the path tags the agent's
// lines name its calls by (models.LogKeySession), as a recording or a
// replay's session begins: the ingress takes each connection from now under
// it (SetLogKeySession), the registry logs the processes the session's calls
// come from under it (starts.Registry.SetLogKeySession), and the returned
// ctx, which the proxy's Record or Mock is given, carries it to the proxy's
// session, whose connections are tagged under it. A session another
// program serves through this agent's proxy at the same time keeps the key
// of its own.
func (a *Agent) beginLogKeySession(ctx context.Context) context.Context {
	keys := models.NewLogKeySession()
	if s, ok := a.IncomingProxy.(interface {
		SetLogKeySession(*models.LogKeySession)
	}); ok {
		s.SetLogKeySession(keys)
	}
	// The record log names each process a call came from once, its command
	// line's words tagged under the session (starts.Registry).
	starts.Default.SetLogKeySession(keys)
	return models.WithLogKeySession(ctx, keys)
}

func (a *Agent) GetOutgoing(ctx context.Context, opts models.OutgoingOptions) (<-chan *models.Mock, error) {
	// First, so a clock that cannot move back fails the session before
	// anything of the previous one is reset (MockOutgoing).
	if err := a.releaseTestClock(ctx); err != nil {
		return nil, fmt.Errorf("keploy could not move the run's clock back from the previous session's last test: %w", err)
	}
	m := make(chan *models.Mock, outgoingMockChanCap)

	// A recording is a session of its own: its log names each path by a tag
	// under a key drawn now (beginLogKeySession), which no other session's
	// tag agrees with.
	ctx = a.beginLogKeySession(ctx)
	starts.Default.Reset()
	ids.Default.Reset()
	if err := a.resetSession(ctx); err != nil {
		return nil, err
	}
	err := a.Proxy.Record(ctx, m, opts)
	if err != nil {
		return nil, err
	}

	// Gate the deferred-orphan revoke protocol on what THIS CLI negotiated.
	// The proxy wires its outChan into the package-global syncMock manager
	// (syncMock.Get()) inside Record above; flip revoke emission on/off to
	// match the decoded capability before returning the stream so an older CLI
	// (SupportsDroppedRevoke=false, the default) never receives a RevokedTests
	// control frame it can't divert.
	syncMock.Get().SetRevokeCapable(opts.SupportsDroppedRevoke)
	// And whether it finds a revoked test case sent with no name (the async
	// capture names none) by its request time.
	syncMock.Get().SetRevokeByRequest(opts.SupportsRevokeByRequest)
	// And whether it reads capture ids: only then is a request captured
	// without --sync given one, which its mappings and test case carry.
	syncMock.Get().SetCaptureIDs(opts.SupportsCaptureIDs)

	return m, nil
}

func (a *Agent) GetMapping(ctx context.Context) (<-chan models.TestMockMapping, error) {
	mappingCh := make(chan models.TestMockMapping, 100)
	a.Proxy.Mapping(ctx, mappingCh)

	return mappingCh, nil
}

func (a *Agent) MockOutgoing(ctx context.Context, opts models.OutgoingOptions) error {
	// Redact secrets before dumping the options at Debug (mongoPassword / TLS key).
	redactedOpts := opts
	if redactedOpts.MongoPassword != "" {
		redactedOpts.MongoPassword = "****"
	}
	if redactedOpts.TLSPrivateKey != "" {
		redactedOpts.TLSPrivateKey = "****"
	}
	a.logger.Debug("MockOutgoing function called", zap.Any("options", redactedOpts))

	// A test the previous session left holding the run's clock (its end never
	// came, or could not move it back) gives it back before the new session
	// starts; a clock that cannot move back fails the session, which would
	// otherwise start on it, before anything of the previous one is reset.
	if err := a.releaseTestClock(ctx); err != nil {
		return fmt.Errorf("keploy could not move the run's clock back from the previous session's last test: %w", err)
	}
	// A new mock-serving session begins here (called once per replay). Clear the
	// on-miss capture buffer so a reused / long-lived agent process (compose,
	// standalone) never drains one replay's captured-on-miss mocks into a later,
	// unrelated set. Harmless when --on-miss is not "record" (buffer stays empty).
	httpparser.ResetCaptured()
	// So is a replay's session: its log names each path by a tag under a
	// key drawn now (beginLogKeySession). A miss of the session before that
	// the client reads after this keeps the tag its line named
	// (models.UnmatchedCall.PathTag).
	ctx = a.beginLogKeySession(ctx)
	starts.Default.Reset()
	ids.Default.Reset()
	if err := a.resetSession(ctx); err != nil {
		return err
	}
	// Whether the session runs the learn step, which its tests' begins keep
	// to their recorded order (keepRecordedOrder), and onto which tests'
	// recordings (learnsOnto).
	a.provenMu.Lock()
	a.proven.order.learn = opts.Learn
	a.proven.order.tests = maps.Clone(opts.LearnTests)
	a.provenMu.Unlock()

	// A parser holds a call for a later test only where a set's end read
	// files it (integrations.SetEndFiler), and the read files through this
	// Proxy (GetMockErrors): one that cannot (no SetEndFilingProxy, such as
	// a wrapper that forwards Mock alone) is told the client reads no set's
	// end, so no parser holds a call nothing would file.
	if _, files := a.Proxy.(coreAgent.SetEndFilingProxy); !files {
		opts.ReadsSetEnds = false
	}
	err := a.Proxy.Mock(ctx, opts)
	if err != nil {
		return err
	}

	return nil
}

func (a *Agent) Hook(ctx context.Context, opts models.HookOptions) error {
	// Every failure below is WRAPPED, never replaced: what failed decides the
	// agent's exit status (utils.ExitCodeFor), and that status is the only way
	// the CLI that launched this agent learns whether it lacks privileges or
	// the environment lacks something. A fresh "failed to hook into the app"
	// error here is what made every such agent exit the same.

	parentErrGrp := ctx.Value(models.ErrGroupKey).(*errgroup.Group)

	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	// create a new error group for the hooks
	hookErrGrp, _ := errgroup.WithContext(ctx)
	hookCtx := context.WithoutCancel(ctx) //so that main context doesn't cancel the hookCtx to control the lifecycle of the hooks
	hookCtx, hookCtxCancel := context.WithCancel(hookCtx)
	hookCtx = context.WithValue(hookCtx, models.ErrGroupKey, hookErrGrp)

	// create a new error group for the proxy
	proxyErrGrp, _ := errgroup.WithContext(ctx)
	proxyCtx := context.WithoutCancel(ctx) //so that main context doesn't cancel the proxyCtx to control the lifecycle of the proxy
	proxyCtx, proxyCtxCancel := context.WithCancel(proxyCtx)
	proxyCtx = context.WithValue(proxyCtx, models.ErrGroupKey, proxyErrGrp)

	// The body below adds the proxy's goroutines (start(), whose shutdown
	// removes the CA) and the hooks' (their unload) to their groups. The
	// teardown waits on those groups only once the body is over: a stop that
	// came while it ran found them still empty, returned at once, and left
	// the work the body added after it to no one, cut short by the exit.
	bodyDone := make(chan struct{})
	defer close(bodyDone)
	// startErr is the proxy's failure to start, which the body reports: the
	// teardown, which reads it once the body is over, does not report it
	// again as a failure to stop.
	var startErr error
	parentErrGrp.Go(func() error {
		<-ctx.Done()

		// Each stage of the teardown is a step of its progress, which the
		// CLI that stopped this agent reads (utils.TeardownStep).
		utils.TeardownStep()
		// Cancelled first: what the body is waiting on in the proxy ends.
		proxyCtxCancel()
		<-bodyDone
		err := proxyErrGrp.Wait()
		switch {
		case err != nil && startErr != nil:
			a.logger.Debug("the proxy's group ended with its failed start", zap.Error(err))
		case err != nil:
			utils.LogError(a.logger, err, "failed to stop the proxy")
		}
		utils.TeardownStep()

		hookCtxCancel()
		err = hookErrGrp.Wait()
		if err != nil {
			utils.LogError(a.logger, err, "failed to unload the hooks")
		}
		utils.TeardownStep()
		return nil
	})

	// The start below -- the hooks' load, the proxy's start, its CA install
	// -- is teardown work while a stop waits for it (bodyDone): it runs on
	// this goroutine, and a stop that came while it ran is kept from killing
	// the agent part way only while it makes progress here
	// (utils.BeginTeardownWork). It ends before bodyDone closes.
	// Where that progress cannot be seen (utils.TeardownProgressSeen), the
	// start is not marked so: it would count as progress throughout, and a
	// start wedged against the hooks' contract would never be killed.
	if utils.TeardownProgressSeen() {
		starting := utils.BeginTeardownWork()
		defer starting()
	}

	// load hooks if the mode changes ..
	hookCfg := coreAgent.HookCfg{
		Pid:      0,
		IsDocker: opts.IsDocker,
		Mode:     opts.Mode,
		Rules:    opts.Rules,
	}

	if coreAgent.EbpfProxyPortOverride != 0 {
		hookCfg.Port = coreAgent.EbpfProxyPortOverride
	}
	// The load can take long without a step (the kernel's verifier, on a
	// loaded host): a stage of the start, making progress while its thread
	// runs (utils.BeginBootWork).
	endLoad := utils.BeginBootWork("the hooks' load")
	err := a.Hooks.Load(hookCtx, hookCfg, a.config.Agent)
	endLoad()

	if err != nil {
		if ctx.Err() != nil {
			a.logger.Debug("the hooks' load ended with the stop", zap.Error(err))
		} else {
			utils.LogError(a.logger, err, "failed to load hooks")
		}
		return fmt.Errorf("failed to hook into the app: %w", err)
	}

	if a.proxyStarted {
		a.logger.Debug("Proxy already started")
		return nil
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	// DNSIPv4 is the address the proxy's DNS server answers with when it has
	// no recorded answer to serve, so it has to be one the application reaches
	// the proxy at — which the hooks that just loaded know, and hooks that do
	// not say leave the proxy's loopback default. Asking the machine for a
	// non-loopback address here instead, for every agent, kept a native one
	// from starting on a machine with none: a laptop with its network off,
	// exactly where replaying recorded mocks has to work.
	var DNSIPv4 string
	if h, ok := a.Hooks.(coreAgent.ProxyAddressReporter); ok {
		DNSIPv4 = h.ProxyIPv4()
	}
	if coreAgent.ProxyHook != nil {
		a.Proxy.SetAuxiliaryHook(coreAgent.ProxyHook)
	}
	// Under the proven switch, or for an agent that settles its reads, the
	// proxy's listener is marked for the hooks' count of the connections
	// waiting for it (proxyconns.go).
	a.markProxyListener()
	a.letProxyPortsMove()

	// The proxy's start can take long without a step: its CA's install runs
	// keytool, update-ca-certificates (whose Java hook starts a JVM) and
	// certutil, and the auxiliary hook loads BPF. A stage of the start, on
	// this goroutine (utils.BeginBootWork), with steps of its own inside.
	endProxy := utils.BeginBootWork("the proxy's start")
	err = a.Proxy.StartProxy(proxyCtx, coreAgent.ProxyOptions{
		DNSIPv4Addr: DNSIPv4,
		//DnsIPv6Addr: ""
	})
	endProxy()

	if err != nil {
		startErr = err
		if ctx.Err() != nil {
			a.logger.Debug("the proxy's start ended with the stop", zap.Error(err))
		} else {
			utils.LogError(a.logger, err, "failed to start proxy")
		}
		// StartProxy may have spawned proxy goroutines before the
		// failure point (TCP accept loop, TCP DNS, UDP DNS) — they
		// stay live until proxyCtx is cancelled. Before this fix
		// they leaked until the outer agent context was cancelled,
		// holding ports and consuming resources. Cancel here so the
		// partial proxy is torn down immediately. Matters now that
		// StartProxy propagates auxiliary-hook failures (keploy#4078)
		// rather than swallowing them.
		proxyCtxCancel()
		return fmt.Errorf("failed to hook into the app: %w", err)
	}

	a.proxyStarted = true
	a.latchCounting()
	return nil
}

// letProxyPortsMove lets the proxy and its DNS server move off a port another
// socket holds when they bind it (proxy.SetPortMover), where the hooks can be
// told where they then listen (coreAgent.ProxyPortsSetter) and redirect to the
// proxy's own port (no coreAgent.EbpfProxyPortOverride). The move is told to
// the hooks and kept in the agent's config. Elsewhere a taken port fails the
// start, naming what holds it.
//
// In Docker too. The agent container's network namespace, which the app
// joins, is not empty when the agent starts: on a user-defined network, as
// every compose stack's is, Docker's embedded DNS resolver listens in it on
// 127.0.0.11, on a TCP and a UDP port the kernel drew from the namespace's
// ephemeral range (32768-60999) before the agent ran. The CLI cannot see
// them from its own namespace, and their holder, dockerd, is in another PID
// namespace, so the agent cannot name it. A --proxy-port or --dns-port in
// that range met one of them now and then, and the agent failed its start.
// The app reaches the proxy and the DNS server through the hooks' redirect,
// and the CLI publishes neither on the host, so a moved port serves it as the
// configured one would have.
func (a *Agent) letProxyPortsMove() {
	setter, ok := a.Hooks.(coreAgent.ProxyPortsSetter)
	if !ok || coreAgent.EbpfProxyPortOverride != 0 {
		return
	}
	mover, ok := a.Proxy.(interface {
		SetPortMover(func(proxyPort, dnsPort uint32) error)
	})
	if !ok {
		return
	}
	mover.SetPortMover(func(proxyPort, dnsPort uint32) error {
		if err := setter.SetProxyPorts(proxyPort, dnsPort); err != nil {
			return err
		}
		a.config.Agent.ProxyPort, a.config.Agent.DnsPort = proxyPort, dnsPort
		a.config.ProxyPort, a.config.DNSPort = proxyPort, dnsPort
		return nil
	})
}

// BoundProxyPorts returns the proxy TCP port and DNS TCP/UDP port this agent
// actually bound, reported by /agent/health so the CLI updates its config with
// the live ports without probing ahead of time.
func (a *Agent) BoundProxyPorts() (proxyPort, dnsPort uint32) {
	if a == nil || a.config == nil {
		return 0, 0
	}
	if !coreAgent.SkipProxyListener {
		proxyPort = a.config.Agent.ProxyPort
		if proxyPort == 0 {
			proxyPort = a.config.ProxyPort
		}
	}
	if !coreAgent.IsObserveOnly() {
		dnsPort = a.config.Agent.DnsPort
		if dnsPort == 0 {
			dnsPort = a.config.DNSPort
		}
	}
	return proxyPort, dnsPort
}

func (a *Agent) GetConsumedMocks(ctx context.Context) ([]models.MockState, error) {
	// keploy test's read of what was consumed after a set's last test, with
	// the proven switch off, which reads the set's misses only after it, for
	// the set's report: every answer held for a later place of the set is
	// due (coreAgent.RunSetEnder). It files nothing: no parser holds a call
	// for a set whose client does not say it reads each set's end
	// (models.OutgoingOptions.ReadsSetEnds).
	if models.SetEndRead(ctx) {
		if e, ok := a.Proxy.(coreAgent.RunSetEnder); ok {
			e.EndRunSet()
		}
	}
	return a.Proxy.GetConsumedMocks(ctx)
}

func (a *Agent) GetMockErrors(ctx context.Context) ([]models.UnmatchedCall, error) {
	// keploy test's read of a set's end: every answer held for a later
	// place of the set is due (coreAgent.RunSetEnder), before the settle
	// below, so the read settles the calls those answers make and takes
	// their misses: it is the set's last.
	if models.SetEndRead(ctx) {
		if e, ok := a.Proxy.(coreAgent.RunSetEnder); ok {
			e.EndRunSet()
		}
	}
	// keploy test's read of a test's end: every answer held for the gap
	// after that test is due (reachRunTest), before the settle below, as at
	// the set's end, and as under exact serving the pool's view moves the
	// place before this read.
	if test, ok := models.TestEndRead(ctx); ok {
		a.reachRunTest(test, false)
	}
	// Under the proven switch a replay's read of its misses waits, as a
	// test's end does, until every call the application made is in the
	// proxy's hands and answered (settle_proven.go): the run's last read
	// included, so a call made after the last test's end is read, never
	// filed after it. One keploy cannot settle is a read that cannot vouch
	// for every miss. With the switch off an agent started for a run that
	// learns noise waits the same way where it can count the calls
	// (settlesReads): that noise is learned from these reads, and a miss
	// decided after the app answered its test (its own client gave up first)
	// would otherwise be read with the next test's.
	var settleErr error
	if (provenswitch.On() || a.settlesReads()) && a.replaying() {
		if lost := a.countingLost(); lost != nil {
			// With the switch off a NAT'd connection has dropped the run to
			// not counted: no read of it can vouch for every miss, and none
			// waits for calls that can never settle.
			settleErr = lost
		} else {
			// The settle's own read of the listener's drops is not used:
			// closeDropsGap, below, reads them after it.
			_, settleErr = a.settle(ctx, true)
			// A read whose watchdog gave up on connections it found stuck
			// (only the proven switch's settle gives up per connection)
			// says which, and what each held, as a test's end does: the
			// read's caller reports its misses unknown and points to
			// this log for why.
			var g gaveUp
			if errors.As(settleErr, &g) {
				a.logger.Warn("keploy's agent made no progress settling the application's calls before reading the misses; it gave up on them, so this read cannot vouch for every miss", zap.Strings("connections", g.held))
			}
			if lost := a.countingLost(); settleErr == nil && lost != nil {
				// Dropped while it settled: a call accepted since is not
				// kept, so the settle could not have seen it.
				settleErr = lost
			}
		}
		if !provenswitch.On() {
			// Counted whatever the settle said, so a loss is one read's.
			if err := a.lostSinceLastRead(ctx); settleErr == nil {
				settleErr = err
			}
		}
	}
	// What the listener dropped since the last test case's end, the settle
	// included, is counted now (closeDropsGap), just before the misses are
	// read: a drop goes where a miss made at the same moment goes, to the
	// test case whose misses this read takes (keploy test reads its losses
	// after it), and after the last test case to the run, as every loss
	// after it is: this read may be the run's last.
	a.closeDropsGap(ctx)
	// keploy test's read of a set's end: no test of the set is left to
	// answer a call a parser holds for one, so each such call is filed as a
	// miss now, in-band, and this read takes it. Its connection may outlive
	// the set's last test, and the miss it files when it ends would come
	// after this read, which is the set's last.
	var fileErr error
	if models.SetEndRead(ctx) {
		if f, ok := a.Proxy.(coreAgent.SetEndFilingProxy); ok {
			fileErr = f.FileAtSetEnd(ctx)
		}
	}
	errs, err := a.Proxy.GetMockErrors(ctx)
	if settleErr != nil && err == nil {
		err = fmt.Errorf("%w: keploy could not tell that every call reached it: %v", models.ErrUnmatchedCallsUnread, settleErr)
	}
	if fileErr != nil && err == nil {
		err = fmt.Errorf("%w: keploy could not file every call its parsers hold for a test of the set: %v", models.ErrUnmatchedCallsUnread, fileErr)
	}
	if err != nil && !errors.Is(err, models.ErrUnmatchedCallsUnread) {
		// A read that failed is answered without its list over HTTP: the
		// misses the wire charged stay for the read that succeeds. A read
		// that could not vouch for every miss is answered with what it read,
		// the charged misses included.
		return errs, err
	}
	// The misses the proven wire charged to a test at its end were drained
	// from the proxy then; they are still the run's misses.
	if charged := a.takeChargedMisses(); len(charged) > 0 {
		errs = append(charged, errs...)
	}
	return errs, err
}

// PIDMapRefusals counts the inserts into the hooks' PID maps the kernel has
// refused since they loaded, each of them a process whose calls this agent
// could not intercept (models.PIDMapRefusals). Hooks that do not count them give
// models.ErrPIDMapRefusalsUnsupported, "unknown".
func (a *Agent) PIDMapRefusals(ctx context.Context) (models.PIDMapRefusals, error) {
	r, ok := a.Hooks.(coreAgent.PIDMapReporter)
	if !ok {
		return models.PIDMapRefusals{}, models.ErrPIDMapRefusalsUnsupported
	}
	return r.PIDMapRefusals(ctx)
}

// BeginTestErrorCapture opens a per-test mock-error capture window so the
// replayer's subsequent GetMockErrors returns only this test's misses instead
// of draining a process-global queue. The replayer calls it before each test
// (in-process here, over HTTP via the agent client). Safe no-op return.
func (a *Agent) BeginTestErrorCapture(ctx context.Context) error {
	// a.Proxy is the agent.Proxy interface; reach the concrete capability via a
	// type-assertion so the interface stays unchanged. Older proxies without it
	// simply fall back to the legacy global queue. Under the proven switch a
	// proxy whose learn step reads the test case's request opens the window
	// with the learn step's test awaiting it, in one step
	// (coreAgent.TestRequestTaker).
	if provenswitch.ExactMatching() {
		if takerCtx, ok := a.Proxy.(interface{ BeginTestCaseCaptureCtx(context.Context) }); ok {
			takerCtx.BeginTestCaseCaptureCtx(ctx)
		} else if taker, ok := a.Proxy.(coreAgent.TestRequestTaker); ok {
			taker.BeginTestCaseCapture()
		} else if bCtx, ok := a.Proxy.(interface{ BeginTestErrorCaptureCtx(context.Context) }); ok {
			bCtx.BeginTestErrorCaptureCtx(ctx)
		} else if b, ok := a.Proxy.(interface{ BeginTestErrorCapture() }); ok {
			b.BeginTestErrorCapture()
		}
	} else if bCtx, ok := a.Proxy.(interface{ BeginTestErrorCaptureCtx(context.Context) }); ok {
		bCtx.BeginTestErrorCaptureCtx(ctx)
	} else if b, ok := a.Proxy.(interface{ BeginTestErrorCapture() }); ok {
		b.BeginTestErrorCapture()
	}
	if t := a.realTracker(); t != nil && provenswitch.On() {
		// A set's first test: what the REAL connections did before it (the
		// app's start-up) touched no test and is the run's already; its own
		// uses start here.
		t.BeginTest()
	}
	return nil
}

// ContinueTestErrorCapture opens the next test's capture window, carrying in
// the misses made since the previous test's window closed (the proxy's
// ContinueTestErrorCapture; under the proven switch, with the learn step's
// test awaiting its request, ContinueTestCaseCapture). A proxy without it
// opens a window as Begin does.
func (a *Agent) ContinueTestErrorCapture(ctx context.Context) error {
	takerCtx, takesCtx := a.Proxy.(interface{ ContinueTestCaseCaptureCtx(context.Context) })
	taker, takes := a.Proxy.(coreAgent.TestRequestTaker)
	takesCtx = takesCtx && provenswitch.ExactMatching()
	takes = takes && provenswitch.ExactMatching()
	cCtx, carriesCtx := a.Proxy.(interface{ ContinueTestErrorCaptureCtx(context.Context) })
	c, carries := a.Proxy.(interface{ ContinueTestErrorCapture() })
	if !takesCtx && !takes && !carriesCtx && !carries {
		return a.BeginTestErrorCapture(ctx)
	}
	switch {
	case takesCtx:
		takerCtx.ContinueTestCaseCaptureCtx(ctx)
	case takes:
		taker.ContinueTestCaseCapture()
	case carriesCtx:
		cCtx.ContinueTestErrorCaptureCtx(ctx)
	default:
		c.ContinueTestErrorCapture()
	}
	if t := a.realTracker(); t != nil && provenswitch.On() {
		// What was not captured while no test case ran is the run's
		// (design v14 §3.2 as amended for class e); this one's starts
		// here.
		t.BeginTest()
	}
	return nil
}

// CloseActiveTestWindow ends testName's active per-test mock window in
// non-exact replay mode as soon as SimulateRequest returns. It first settles
// the calls already in flight when the answer came, while testName's per-test
// pool still serves: such a call is the test's own (background only when
// declared or learned), so its own recording answers it. Only then is the
// per-test pool emptied (session/connection and startup pools stay intact),
// before the next test opens, so a tail that starts after the settle misses
// in the gap instead of reaching the next test's pool.
func (a *Agent) CloseActiveTestWindow(ctx context.Context, testName string) error {
	if testName != "" {
		a.reachRunTest(testName, false)
	}
	if a.replaying() {
		a.settleBeforeWindowClose(ctx, testName)
	}
	if c, ok := a.Proxy.(coreAgent.ActiveWindowCloser); ok {
		c.CloseActiveTestWindow(testName)
	}
	return nil
}

// settleBeforeWindowClose waits for the calls already in flight at a
// non-exact test window's close (CloseActiveTestWindow): by the kernel's
// connection counts where they count, else by what the proxy holds.
func (a *Agent) settleBeforeWindowClose(ctx context.Context, testName string) {
	if a.countsCalls.Load() && a.countingLost() == nil {
		if _, err := a.settleWindowClose(ctx); err != nil {
			a.logger.Debug("non-exact window close settle ended before all calls drained",
				zap.String("test", testName), zap.Error(err))
		}
		return
	}
	if ir, ok := a.Proxy.(coreAgent.InFlightReader); ok {
		if err := a.waitProxyInFlight(ctx, ir); err != nil {
			a.logger.Debug("non-exact window close in-flight drain ended",
				zap.String("test", testName), zap.Error(err))
		}
	}
}

// collectAsyncMocks returns the async subset (Mock.IsAsync, i.e. Spec.Async != nil).
func collectAsyncMocks(mocks []*models.Mock) []*models.Mock {
	var out []*models.Mock
	for _, m := range mocks {
		if m != nil && m.IsAsync() {
			out = append(out, m)
		}
	}
	return out
}

// wantsAsyncMocks reports whether the proxy consumes async mocks, so store
// paths can skip the (otherwise unconditional) async-tag scan when it doesn't.
func (a *Agent) wantsAsyncMocks() bool {
	_, ok := a.Proxy.(coreAgent.AsyncMockLoader)
	return ok
}

// loadAsyncIntoProxy hands the async corpus to the proxy if it supports it.
// Engine.Load REPLACES the corpus, so callers pass the COMPLETE async corpus
// for the test-set in a single call per store path — never per window.
func (a *Agent) loadAsyncIntoProxy(asyncMocks []*models.Mock) {
	// No early return on an empty corpus: Load REPLACES, so a test-set holding
	// no async mocks has to clear the previous set's rather than inherit them.
	if loader, ok := a.Proxy.(coreAgent.AsyncMockLoader); ok {
		loader.LoadAsyncMocks(asyncMocks)
	}
}

// StoreMocks stores the filtered and unfiltered mocks for a client ID.
//
// Unification (Phase 1): every mock is run through DeriveLifetime on
// entry so TestModeInfo.Lifetime is populated before any matcher reads
// it. This is a second safety-net — the mockdb disk loader already
// derives at load time, but StoreMocks is also reachable from other
// paths (grpc instrumentation transport, in-memory tests, etc.) where
// no prior DeriveLifetime has run. Calling it again is idempotent
// thanks to the LifetimeDerived-bool short-circuit in DeriveLifetime
// (LifetimePerTest is the zero value of Lifetime, so the bool is the
// only reliable "already classified" signal), so re-deriving here
// never double-bumps the legacyKindFallbackFires counter or races
// with concurrent matchers.
//
// Caveat: because the stored slices carry pointer copies (not deep
// copies) of the caller's mocks, DeriveLifetime's write to
// TestModeInfo.Lifetime is visible through the caller's slice as
// well. This is the intended semantic — the agent's storage shares the
// caller's objects, so the caller benefits from the cached Lifetime too
// (the proxy's pools hold the copies UpdateMockParams' filters make of
// them). Do NOT introduce a deep copy here unless a concrete
// mutation-safety regression lands first.
func (a *Agent) StoreMocks(ctx context.Context, filtered []*models.Mock, unfiltered []*models.Mock) error {
	for _, m := range filtered {
		if m != nil {
			if err := coreAgent.AdmitMock(m); err != nil {
				return err
			}
		}
	}
	for _, m := range unfiltered {
		if m != nil {
			if err := coreAgent.AdmitMock(m); err != nil {
				return err
			}
		}
	}

	storage := &ClientMockStorage{
		filtered:   make([]*models.Mock, len(filtered)),
		unfiltered: make([]*models.Mock, len(unfiltered)),
	}

	// Shallow copy the slices — only the outer backing array is
	// duplicated, the *models.Mock pointers are shared with the
	// caller's slices, so the DeriveLifetime below classifies the
	// caller's mocks too (see the caveat block before this function).
	// The proxy's pools hold the copies UpdateMockParams' filters make
	// of these objects (pkg/util.go), except when a call carries no
	// test window and the filters pass them through.
	copy(storage.filtered, filtered)
	copy(storage.unfiltered, unfiltered)
	if provenswitch.ExactMatching() {
		// Which recorded container keys are ambiguous, and the destinations
		// the recording names (read only by the proven paths), are read from
		// the whole set, before any mock is refused or consumed.
		var tally containerkey.RecordedTally
		storage.dests = recordedDests{}
		for _, m := range storage.filtered {
			tally.Add(m)
			storage.dests.add(m)
		}
		for _, m := range storage.unfiltered {
			tally.Add(m)
			storage.dests.add(m)
		}
		containerkey.Default.SetRecorded(&tally)
		storage.filtered = a.refuseUnfollowable(storage.filtered, storage)
		storage.unfiltered = a.refuseUnfollowable(storage.unfiltered, storage)
	}

	// Derive Lifetime once per mock before they enter the runtime pool.
	// Idempotent: DeriveLifetime short-circuits when the Lifetime
	// field is already set (i.e. the disk loader has already run),
	// so re-deriving here is safe and never double-counts the
	// legacyKindFallbackFires telemetry.
	for _, m := range storage.filtered {
		if m != nil {
			m.DeriveLifetime()
			mocknoise.MaterializeCorrelations(a.logger, m)
		}
	}
	for _, m := range storage.unfiltered {
		if m != nil {
			m.DeriveLifetime()
			mocknoise.MaterializeCorrelations(a.logger, m)
			if isUnfilteredWindowSensitive(m) {
				storage.unfilteredWindowSensitive = true
			}
			if isUnfilteredModeSensitive(m) {
				storage.unfilteredModeSensitive = true
			}
		}
	}
	if provenswitch.ExactMatching() {
		originBuilder := integrations.NewOriginIndexBuilder()
		if !originBuilder.Failed() && len(storage.filtered) > 0 {
			filtNames := make([]string, len(storage.filtered))
			for i := range storage.filtered {
				filtNames[i] = fmt.Sprintf("__resident_%d", i+1)
			}
			originBuilder.AddBatch(storage.filtered, filtNames)
		}
		if !originBuilder.Failed() && len(storage.unfiltered) > 0 {
			unfNames := make([]string, len(storage.unfiltered))
			for i := range storage.unfiltered {
				unfNames[i] = fmt.Sprintf("__resident_%d", len(storage.filtered)+i+1)
			}
			originBuilder.AddBatch(storage.unfiltered, unfNames)
		}
		storage.originIdx = originBuilder.Freeze()
	}

	a.finalizeClientMocks(ctx, storage)
	// Non-stream path keeps everything resident, so the complete async corpus
	// is exactly the async subset of filtered+unfiltered.
	if a.wantsAsyncMocks() {
		a.loadAsyncIntoProxy(append(collectAsyncMocks(filtered), collectAsyncMocks(unfiltered)...))
	}
	a.logger.Debug("Successfully stored mocks for client")
	return nil
}

// finalizeClientMocks publishes a fully-built storage as the active client mock
// pool (one sync.Map store, so a concurrent UpdateMockParams never sees a
// half-built pool) and seeds the freeze anchor. Shared by StoreMocks and
// StoreMocksStream.
func (a *Agent) finalizeClientMocks(ctx context.Context, storage *ClientMockStorage) {
	storage.id = a.nextStorageID.Add(1)
	a.invalidateStagedUnfiltered()
	if pws, ok := a.Proxy.(exactPoolWindowSetter); ok {
		_ = pws.SetExactPoolWindow(nil)
	}
	a.clearConcurrentMocks()
	a.clearLastOwnedMocks()
	// Close the superseded generation's on-disk store files (temp-file leak otherwise).
	if prev, ok := a.clientMocks.Load(uint64(0)); ok {
		if ps, _ := prev.(*ClientMockStorage); ps != nil {
			if ps.metrics != nil {
				ps.metrics.emitSummaryOnce(a.logger, ps)
			}
			if ps.diskMocks != nil && ps.diskMocks != storage.diskMocks {
				_ = ps.diskMocks.Close()
			}
			if ps.unfilteredDisk != nil && ps.unfilteredDisk != storage.unfilteredDisk {
				ps.decodedUnfMu.Lock()
				ps.decodedUnf = nil
				ps.decodedUnfMu.Unlock()
				_ = ps.unfilteredDisk.Close()
			}
		}
	}
	a.clientMocks.Store(uint64(0), storage)
	a.seedStatementCatalog(storage)
	a.seedRecordedDestinations(storage)

	// Track the loaded count for /agent/mock/stats.
	a.scopeMu.Lock()
	a.loadedMocks = len(storage.filtered) + len(storage.unfiltered)
	if storage.diskMocks != nil {
		a.loadedMocks += storage.diskMocks.Len()
	}
	if storage.unfilteredDisk != nil {
		a.loadedMocks += storage.unfilteredDisk.Len()
	}
	a.scopeMu.Unlock()

	// Seed the freeze anchor from the earliest request timestamp across the WHOLE
	// pool, including on-disk mocks (they often carry the earliest, boot, times).
	anchor := earliestReqTimestamp(storage.filtered, storage.unfiltered)
	for _, d := range []*proxyPkg.DiskMocks{storage.diskMocks, storage.unfilteredDisk} {
		if d != nil {
			if se := d.EarliestReqTs(); !se.IsZero() && (anchor.IsZero() || se.Before(anchor)) {
				anchor = se
			}
		}
	}
	if !anchor.IsZero() {
		if err := ActiveHooks.SetFreezeAnchor(ctx, anchor); err != nil {
			a.logger.Warn("SetFreezeAnchor hook returned error",
				zap.Error(err), zap.Time("anchor", anchor))
		}
	}
	a.wireAppClock()
}

// wireAppClock hands the proxy the clock keploy knows the app reads, when
// the proxy takes one (coreAgent.AppClockSetter): the hooks' reading of it
// (AppClockReader), with where its run to an instant began where the hooks
// tell it (AppClockRunReader, coreAgent.AppClockRunSetter; none otherwise),
// or, under the proven switch, the real clock where the
// hooks are this build's own (AgentHook), which move no clock: with no time
// hooks the app reads the real clock (realAppClock), whose run never began
// anywhere keploy reads (realAppClockRun). Other hooks that report
// no app clock may move it, so keploy cannot tell which clock the app reads,
// and hands the proxy none: a replay then refuses every learned read of the
// clock rather than check it against the wrong clock (learn.CheckClockRead).
func (a *Agent) wireAppClock() {
	s, ok := a.Proxy.(coreAgent.AppClockSetter)
	if !ok {
		return
	}
	r, reads := ActiveHooks.(AppClockReader)
	_, own := ActiveHooks.(*AgentHook)
	realClock := !reads && own && provenswitch.ExactMatching()
	// With the switch off the learn step reads no clock, and is handed none
	// below, as before. The background check alone reads a call's span
	// then (coreAgent.BackgroundClockSetter): on the real clock where the
	// hooks say no clock is moved (BackgroundClockReader), or are this
	// build's own, which move none; hooks that say neither hand it none.
	if bs, ok := a.Proxy.(coreAgent.BackgroundClockSetter); ok && !provenswitch.ExactMatching() {
		var f func(time.Time) (time.Time, bool)
		if br, tells := ActiveHooks.(BackgroundClockReader); tells {
			f = br.BackgroundAppClock
		} else if own {
			f = realAppClock
		}
		bs.SetBackgroundClock(f)
	}
	if rs, ok := a.Proxy.(coreAgent.AppClockRunSetter); ok {
		var run func(time.Time) (time.Time, bool)
		if rr, tells := ActiveHooks.(AppClockRunReader); tells && reads {
			run = rr.AppClockRunBegan
		} else if realClock {
			run = realAppClockRun
		}
		rs.SetAppClockRun(run)
	}
	if ss, ok := a.Proxy.(coreAgent.AppClockShownSetter); ok {
		var shown func(from, to time.Time) ([]learn.Span, bool)
		if sr, tells := ActiveHooks.(AppClockShownReader); tells && reads {
			shown = sr.AppClockShown
		}
		ss.SetAppClockShown(shown)
	}
	if ts, ok := a.Proxy.(coreAgent.TestClockShownSetter); ok {
		var shown func(from, to time.Time) ([]learn.Span, bool)
		if tr, tells := ActiveHooks.(TestClockShownReader); tells {
			shown = tr.TestClockShown
		}
		ts.SetTestClockShown(shown)
	}
	if reads {
		s.SetAppClock(r.AppClock)
		return
	}
	if realClock {
		s.SetAppClock(realAppClock)
	}
}

// realAppClock is the app's clock where no hooks move it: the real clock.
func realAppClock(real time.Time) (time.Time, bool) { return real, true }

// realAppClockRun is where realAppClock's run to an instant began: nothing
// moves the real clock, so it has run as one from before any instant keploy
// reads (the zero instant), and a span starts at its own bound (a set's
// first server test's call at the set's begin: learn.Tracker.LiveSpan).
func realAppClockRun(time.Time) (time.Time, bool) { return time.Time{}, true }

// StoreMocksStream decodes the mock corpus one frame at a time from dec (header
// counts split it into filtered then unfiltered), runs DeriveLifetime per mock,
// and publishes the built storage once. A decode error fails the whole ingest
// and leaves the previously-published pool intact — no partial publish.
func (a *Agent) StoreMocksStream(ctx context.Context, header models.MockStreamHeader, dec *gob.Decoder) error {
	total := header.FilteredCount + header.UnfilteredCount
	if header.FilteredCount < 0 || header.UnfilteredCount < 0 || total < 0 {
		return fmt.Errorf("storemocks stream: invalid counts (filtered=%d unfiltered=%d)", header.FilteredCount, header.UnfilteredCount)
	}
	// Each mock is numbered by its place in the set (a uint32,
	// models.TestModeInfo.LoadSeq), so a set too large to number is refused
	// before any mock is read: no two of its mocks share a place.
	if uint64(total) > math.MaxUint32 {
		return fmt.Errorf("storemocks stream: a set of %d mocks: a mock's place in the set counts at most %d", total, uint64(math.MaxUint32))
	}
	resBudget := proxyPkg.ResolveMockMemoryBudget(a.logger)
	var disk *proxyPkg.DiskMocks
	if pkg.IsStrictMockWindow(a.config != nil && a.config.Test.StrictMockWindow) || a.stagesMockReplay() {
		d, diskErr := proxyPkg.NewDiskMocksWithBudget(a.logger, diskStoreMemBudgetBytes(resBudget))
		if diskErr != nil {
			a.logger.Warn("on-disk mock store unavailable; keeping per-test mocks resident", zap.Error(diskErr))
		} else {
			d.SetDiskFallbackBudget(diskStoreFallbackMemBudgetBytes(resBudget))
			d.SetIndexBudget(resBudget.IndexBudgetBytes)
			d.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			if capBytes := resBudget.BudgetBytes / 4; capBytes > 0 && capBytes < (128<<20) {
				d.SetStartupCacheBudget(capBytes)
			}
			disk = d
		}
	}
	// Also spill unfiltered (config/session/connection) mocks into a bounded
	// DiskMocks store whenever disk residency is active OR the unfiltered pool
	// exceeds unfilteredResidentLimit, so large unfiltered corpora never stay
	// decoded in storage.unfiltered forever.
	var unfilteredDisk *proxyPkg.DiskMocks
	if header.UnfilteredCount > 0 && (disk != nil || header.UnfilteredCount > unfilteredResidentLimit || int64(header.UnfilteredCount)*3072 > resBudget.BudgetBytes) {
		unfMemCap := int64(unfilteredDiskBudgetBytes)
		if scaled := resBudget.BudgetBytes / 1024; scaled > 0 && scaled < unfMemCap {
			unfMemCap = scaled
		}
		ud, udErr := proxyPkg.NewDiskMocksWithBudget(a.logger, unfMemCap)
		if udErr != nil {
			a.logger.Warn("on-disk unfiltered mock store unavailable; keeping unfiltered mocks resident", zap.Error(udErr))
		} else {
			ud.SetDiskFallbackBudget(unfilteredDiskFallbackMemBudgetBytes(resBudget))
			ud.SetIndexBudget(resBudget.IndexBudgetBytes)
			ud.SetSortByReqTime()
			ud.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			unfilteredDisk = ud
		}
	}
	// Pre-size resident slices only when mocks actually stay resident in them;
	// when parked on disk, leave them empty so a large header does not allocate
	// an unused backing array.
	storage := &ClientMockStorage{
		diskMocks:      disk,
		unfilteredDisk: unfilteredDisk,
		metrics:        newSetResidencyMetrics(resBudget),
	}
	if disk == nil {
		storage.filtered = make([]*models.Mock, 0, presizeCap(header.FilteredCount))
	}
	if unfilteredDisk == nil {
		storage.unfiltered = make([]*models.Mock, 0, presizeCap(header.UnfilteredCount))
	}
	failStream := func(err error) error {
		if disk != nil {
			_ = disk.Close()
		}
		if unfilteredDisk != nil {
			_ = unfilteredDisk.Close()
		}
		return err
	}

	// Collect async mocks DURING decode, from every decoded mock, BEFORE the
	// disk/resident routing below. Under strict mock-window (the default) the
	// per-test async egress is parked on disk, not left in storage.filtered, so
	// collecting from the resident slices afterward would silently drop it.
	var asyncMocks []*models.Mock
	wantAsync := a.wantsAsyncMocks() // skip the per-mock async check when unused
	// Under the proven switch, which recorded container keys are ambiguous
	// is read from the whole set (containerkey.RecordedTally), and the
	// destinations the recording names are noted (recordedDests), every mock
	// counted as it is decoded, before any is refused or parked on disk.
	proven := provenswitch.ExactMatching()
	var tally containerkey.RecordedTally
	var originBuilder *integrations.OriginIndexBuilder
	if proven {
		storage.dests = recordedDests{}
		originBuilder = integrations.NewOriginIndexBuilder()
	}
	failStreamWithOrigin := func(err error) error {
		if originBuilder != nil {
			originBuilder.Abort()
		}
		return failStream(err)
	}

	for i := 0; i < total; i++ {
		if i%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return failStreamWithOrigin(err)
			}
		}
		var m models.Mock
		if err := dec.Decode(&m); err != nil {
			return failStreamWithOrigin(fmt.Errorf("storemocks stream: decode mock %d/%d: %w", i+1, total, err))
		}
		mock := &m
		if err := coreAgent.AdmitMock(mock); err != nil {
			return failStreamWithOrigin(err)
		}
		// Its place in the set as sent, kept whichever tier holds it below
		// (models.TestModeInfo.LoadSeq).
		mock.TestModeInfo.LoadSeq = uint32(i + 1)
		mock.DeriveLifetime()
		mocknoise.MaterializeCorrelations(a.logger, mock)
		if proven {
			tally.Add(mock)
			storage.dests.add(mock)
		}
		if proven && !a.followable(mock) {
			storage.noteRefused(mock)
			continue
		}
		if originBuilder != nil && !originBuilder.Failed() {
			originBuilder.AddMock(mock, fmt.Sprintf("__stream_%d", i+1))
		}
		if wantAsync && mock.IsAsync() {
			asyncMocks = append(asyncMocks, mock)
		}
		if i < header.FilteredCount {
			// Per-test region: window-eligible mocks go to disk, ineligible ones
			// (missing/invalid timestamps) stay resident so filter routing is exact.
			if disk != nil && proxyPkg.EligibleForDisk(mock) {
				if err := disk.Add(mock); err != nil {
					// Disk write failed — keep it resident so it's never lost.
					a.logger.Warn("on-disk mock write failed; keeping mock resident",
						zap.String("mock", mock.Name), zap.Error(err))
					storage.filtered = append(storage.filtered, mock)
				}
			} else {
				storage.filtered = append(storage.filtered, mock)
			}
		} else {
			if isUnfilteredWindowSensitive(mock) {
				storage.unfilteredWindowSensitive = true
			}
			if isUnfilteredModeSensitive(mock) {
				storage.unfilteredModeSensitive = true
			}
			if unfilteredDisk != nil {
				if err := unfilteredDisk.Add(mock); err != nil {
					a.logger.Warn("on-disk unfiltered mock write failed; keeping mock resident",
						zap.String("mock", mock.Name), zap.Error(err))
					storage.unfiltered = append(storage.unfiltered, mock)
				}
			} else {
				storage.unfiltered = append(storage.unfiltered, mock)
			}
		}
	}
	if proven {
		containerkey.Default.SetRecorded(&tally)
	}
	if originBuilder != nil {
		// Freeze right after the decode loop so mutable build maps are freed
		// before disk flush/statement loads and strictly before publication.
		storage.originIdx = originBuilder.Freeze()
	}
	if unfilteredDisk != nil {
		if err := unfilteredDisk.Flush(); err != nil {
			return failStream(fmt.Errorf("storemocks stream: flush the unfiltered on-disk store: %w", err))
		}
		unfilteredDisk.Finalize()
	}
	if disk != nil {
		if err := disk.Flush(); err != nil {
			return failStream(fmt.Errorf("storemocks stream: flush the on-disk store: %w", err))
		}
		disk.Finalize()
		statements, err := disk.LoadStatements()
		if err != nil {
			return failStream(fmt.Errorf("storemocks stream: read the statement catalog from the on-disk store: %w", err))
		}
		storage.statements = statements
	}
	if unfilteredDisk != nil {
		unfStatements, err := unfilteredDisk.LoadStatements()
		if err != nil {
			return failStream(fmt.Errorf("storemocks stream: read the statement catalog from the unfiltered on-disk store: %w", err))
		}
		if len(unfStatements) > 0 {
			storage.statements = dedupByName(storage.statements, unfStatements)
		}
	}
	if disk != nil || unfilteredDisk != nil {
		// diskBytes are the store's records in its file, residentBytes those
		// it keeps in memory (up to its resident budget): together, every
		// mock the store holds, as encoded.
		ptOnDisk, ptSpilled, ptDiskBytes, ptResBytes := 0, 0, int64(0), int64(0)
		if disk != nil {
			ptOnDisk = disk.Len()
			ptSpilled = disk.SpilledResponses()
			ptDiskBytes = disk.DiskBytes()
			ptResBytes = disk.ResidentBytes()
		}
		unfOnDisk, unfSpilled, unfDiskBytes, unfResBytes := 0, 0, int64(0), int64(0)
		if unfilteredDisk != nil {
			unfOnDisk = unfilteredDisk.Len()
			unfSpilled = unfilteredDisk.SpilledResponses()
			unfDiskBytes = unfilteredDisk.DiskBytes()
			unfResBytes = unfilteredDisk.ResidentBytes()
		}
		a.logger.Info("agent mock residency: per-test mocks parked on disk (windowed)",
			zap.Int("onDisk", ptOnDisk),
			zap.Int("spilledResponses", ptSpilled),
			zap.Int64("diskBytes", ptDiskBytes),
			zap.Int64("residentBytes", ptResBytes),
			zap.Int("residentPerTest", len(storage.filtered)),
			zap.Int("residentConfig", len(storage.unfiltered)),
			zap.Int("unfilteredOnDisk", unfOnDisk),
			zap.Int("unfilteredSpilledResponses", unfSpilled),
			zap.Int64("unfilteredDiskBytes", unfDiskBytes),
			zap.Int64("unfilteredResidentBytes", unfResBytes))
	}

	a.finalizeClientMocks(ctx, storage)
	// Load the complete async corpus once (captures disk-parked async mocks too,
	// since they were collected in the decode loop above).
	a.loadAsyncIntoProxy(asyncMocks)
	a.logger.Debug("Successfully stored streamed mocks for client",
		zap.Int("filtered", len(storage.filtered)),
		zap.Int("unfiltered", len(storage.unfiltered)))
	return nil
}

// followable reports whether this keploy can follow the variables a mock
// declares (models.MockVariables): those of a plain HTTP call, and those the
// parser of the mock's kind says it follows (integrations.VariableFollower,
// which a parser registers). A mock whose variables it cannot follow is never
// served, under the proven switch: served as recorded, it would answer a call
// whose variable does not hold. It is named in an error, and the call it was
// recorded for misses.
func (a *Agent) followable(m *models.Mock) bool {
	if m == nil || len(m.Spec.Variables) == 0 {
		return true
	}
	why := ""
	follow, registered := integrations.VariableFollowerOf(m.Kind)
	switch {
	case m.Kind == models.HTTP && m.IsAsync():
		why = "keploy does not follow variables on an async HTTP call"
	case m.Kind == models.HTTP:
		return true
	case !registered:
		why = "keploy follows variables on HTTP calls, and on the calls of a parser that says it does; the " + string(m.Kind) + " parser does not"
	default:
		ok, w := follow(m)
		if ok {
			return true
		}
		why = w
		if why == "" {
			why = "the " + string(m.Kind) + " parser does not follow this mock's variables"
		}
	}
	a.logger.Error("keploy cannot follow the variables of a recorded call, so it will not answer that call",
		zap.String("mock", m.Name), zap.String("kind", string(m.Kind)), zap.String("why", why),
		zap.String("next_step", "re-record the test with this keploy, or remove the variables block of "+m.Name+" to replay the call as recorded"))
	return false
}

// refuseUnfollowable drops the mocks whose variables this keploy cannot follow
// (followable), noting each in store.
func (a *Agent) refuseUnfollowable(mocks []*models.Mock, store *ClientMockStorage) []*models.Mock {
	out := mocks[:0]
	for _, m := range mocks {
		if a.followable(m) {
			out = append(out, m)
		} else if m != nil {
			store.noteRefused(m)
		}
	}
	return out
}

// noteRefused notes that the store refused mock; before the store is
// published.
func (s *ClientMockStorage) noteRefused(mock *models.Mock) {
	if mock == nil || mock.Name == "" {
		return
	}
	if s.refused == nil {
		s.refused = map[string]bool{}
	}
	s.refused[mock.Name] = !mock.OutsideTestScopes()
}

// loadUnfilteredSnapshot decodes unfilteredDisk once per keptGen so retain-off
// stagings (BaseTime, mode switches) with no replacements or lax promotions do
// not re-read and re-decode the full on-disk unfiltered store on every test.
// Callers MUST pass unfOwned=false to FilterConfigMocks*NoDeepCopy so the
// cached slice stays immutable across tests.
func (s *ClientMockStorage) loadUnfilteredSnapshot(keptGen uint64, unfDisk *proxyPkg.DiskMocks) ([]*models.Mock, error) {
	s.decodedUnfMu.Lock()
	defer s.decodedUnfMu.Unlock()
	if s.decodedUnf != nil && s.decodedUnfGen == keptGen {
		return s.decodedUnf, nil
	}
	loaded, err := unfDisk.LoadAll()
	if err != nil {
		return nil, err
	}
	s.decodedUnf = loaded
	s.decodedUnfGen = keptGen
	s.decodedUnfLoads.Add(1)
	return loaded, nil
}

// maxStreamPresize bounds the slice capacity pre-allocated from a /storemocks
// header's client-provided counts, so a malformed header can't trigger a huge
// upfront allocation (CodeQL: untrusted allocation size). Real pools are far
// smaller; a larger real count grows via append.
const maxStreamPresize = 1 << 20

// unfilteredResidentLimit caps how many unfiltered mocks stay decoded in
// storage.unfiltered on the streaming path even when strict mock-window disk
// residency is disabled (lax mode); larger pools spill to unfilteredDisk.
const unfilteredResidentLimit = 1024

// unfilteredDiskBudgetBytes caps the in-memory encoded gob buffer of
// unfilteredDisk so large unfiltered corpora spill promptly to the temp file.
const unfilteredDiskBudgetBytes = 256 << 10

type stagedUnfilteredState struct {
	valid           bool
	storageID       uint64
	keptGen         uint64
	windowSensitive bool
	modeSensitive   bool
	mapped          bool
}

type stagedStartupState struct {
	valid            bool
	storageID        uint64
	keptGen          uint64
	diskLoadGen      uint64
	firstWindowStart time.Time
	consumedRewinds  uint64
}

type pass2WindowState struct {
	valid       bool
	storageID   uint64
	keptGen     uint64
	loadGen     uint64
	budgetBytes int64
	exactStage  bool
	win         *proxyPkg.UnfilteredWindow
}

type unfilteredWindowSetter interface {
	SetUnfilteredWindow(w *proxyPkg.UnfilteredWindow) error
}

type exactPoolWindowSetter interface {
	SetExactPoolWindow(w *proxyPkg.ExactPoolWindow) error
}

type exactPoolWindowKeptResetter interface {
	ResetExactPoolWindowForKeptLearning()
}

type stageRetainPlan struct {
	retainUnfiltered        bool
	retainMappingUnfiltered bool
	retainStartup           bool
	stagedUnf               stagedUnfilteredState
	stagedStartup           stagedStartupState
}

func (a *Agent) invalidateStagedUnfiltered() {
	a.stagedUnfMu.Lock()
	a.stagedUnf = stagedUnfilteredState{}
	a.stagedStartup = stagedStartupState{}
	hadWin := a.pass2Win.valid
	a.pass2Win = pass2WindowState{}
	a.stagedUnfMu.Unlock()
	if hadWin {
		if ws, ok := a.Proxy.(unfilteredWindowSetter); ok {
			_ = ws.SetUnfilteredWindow(nil)
		}
	}
}

func (a *Agent) getPass2Window(storageID, keptGen, loadGen uint64, budgetBytes int64, exactStage bool) *proxyPkg.UnfilteredWindow {
	a.stagedUnfMu.Lock()
	defer a.stagedUnfMu.Unlock()
	if a.pass2Win.valid && a.pass2Win.storageID == storageID && a.pass2Win.keptGen == keptGen &&
		a.pass2Win.loadGen == loadGen && a.pass2Win.budgetBytes == budgetBytes && a.pass2Win.exactStage == exactStage {
		return a.pass2Win.win
	}
	return nil
}

func (a *Agent) setPass2Window(storageID, keptGen, loadGen uint64, budgetBytes int64, exactStage bool, w *proxyPkg.UnfilteredWindow) {
	a.stagedUnfMu.Lock()
	a.pass2Win = pass2WindowState{
		valid:       w != nil,
		storageID:   storageID,
		keptGen:     keptGen,
		loadGen:     loadGen,
		budgetBytes: budgetBytes,
		exactStage:  exactStage,
		win:         w,
	}
	a.stagedUnfMu.Unlock()
}

func (a *Agent) clearPass2WindowIfSet() {
	a.stagedUnfMu.Lock()
	had := a.pass2Win.valid
	a.pass2Win = pass2WindowState{}
	a.stagedUnfMu.Unlock()
	if had {
		if ws, ok := a.Proxy.(unfilteredWindowSetter); ok {
			_ = ws.SetUnfilteredWindow(nil)
		}
	}
}

func (a *Agent) setStagedUnfiltered(s stagedUnfilteredState) {
	a.stagedUnfMu.Lock()
	a.stagedUnf = s
	a.stagedUnfMu.Unlock()
}

func (a *Agent) setStagedStartup(s stagedStartupState) {
	a.stagedUnfMu.Lock()
	a.stagedStartup = s
	a.stagedUnfMu.Unlock()
}

func (a *Agent) matchesStagedUnfiltered(storageID, keptGen uint64, mapped, windowSensitive, modeSensitive bool) bool {
	a.stagedUnfMu.Lock()
	defer a.stagedUnfMu.Unlock()
	if !a.stagedUnf.valid || a.stagedUnf.storageID != storageID || a.stagedUnf.keptGen != keptGen {
		return false
	}
	// When KEPLOY_MOCK_WINDOW=off, disable Step 3's mapping/cross-mode delta
	// path while preserving the baseline pass-1 timestamp retain (gated only on
	// windowSensitive so half-timed and read-through mocks still retain in pass 1).
	if proxyPkg.MockWindowDisabled() {
		return !mapped && !a.stagedUnf.mapped && !windowSensitive && !a.stagedUnf.windowSensitive
	}
	// Same-mode timestamp -> timestamp (pass 1 or consecutive empty-mapping tests):
	// gated solely on windowSensitive (half-timed & read-through mocks are
	// window-invariant across timestamp windows, so pass 1 keeps LoadAll <= 1).
	if !mapped && !a.stagedUnf.mapped {
		return !windowSensitive && !a.stagedUnf.windowSensitive
	}
	// Same-mode mapped -> mapped: once a mapping-mode pool is staged, every
	// subsequent mapped test retains via S_true Δ T (LoadAll <= 2).
	if mapped && a.stagedUnf.mapped {
		return true
	}
	// Cross-mode (BaseTime/timestamp <-> mapped): safe to retain only when
	// neither windowSensitive nor modeSensitive (half-timed / read-through)
	// mocks are present, so both filters produce identical order and IsFiltered.
	return !modeSensitive && !a.stagedUnf.modeSensitive
}

func (a *Agent) matchesStagedStartup(storageID, keptGen, diskLoadGen uint64, firstWindowStart time.Time, consumedRewinds uint64) bool {
	a.stagedUnfMu.Lock()
	defer a.stagedUnfMu.Unlock()
	return a.stagedStartup.valid &&
		a.stagedStartup.storageID == storageID &&
		a.stagedStartup.keptGen == keptGen &&
		a.stagedStartup.diskLoadGen == diskLoadGen &&
		a.stagedStartup.firstWindowStart.Equal(firstWindowStart) &&
		a.stagedStartup.consumedRewinds == consumedRewinds
}

// isUnfilteredWindowSensitive reports whether m's FilterConfigMocksTierAware
// routing can vary across test windows. Non-WindowBound mocks with
// LifetimeSession or LifetimeConnection have window-independent routing
// (timed mocks take ruleSessionLifetime and untimed mocks always take
// ruleUntimed regardless of window bounds), so they never move between
// filtered and unfiltered across test windows.
func isUnfilteredWindowSensitive(m *models.Mock) bool {
	if m == nil {
		return false
	}
	if models.WindowBound(m.Kind) {
		return true
	}
	lt := m.TestModeInfo.Lifetime
	return lt != models.LifetimeSession && lt != models.LifetimeConnection
}

// isUnfilteredModeSensitive reports whether m's FilterConfigMocksTierAware
// order or IsFiltered semantics can disagree with FilterConfigMocksMapping
// even when its timestamp-mode routing is window-invariant. Read-through mocks
// take ruleStartup (hoisted with IsFiltered=true) and half-timed mocks
// (!Req.IsZero() && Res.IsZero()) take ruleUntimed (hoisted ahead of earlier
// timed mocks) in timestamp mode, whereas mapping mode keeps chronological
// order with IsFiltered=mapping[name]. Used only for mapped <-> timestamp
// transitions; pass-1 timestamp retention stays gated on
// isUnfilteredWindowSensitive alone.
func isUnfilteredModeSensitive(m *models.Mock) bool {
	if m == nil {
		return false
	}
	if m.IsReadThrough() {
		return true
	}
	return !m.Spec.ReqTimestampMock.IsZero() && m.Spec.ResTimestampMock.IsZero()
}

func presizeCap(n int) int {
	if n < 0 {
		return 0
	}
	if n > maxStreamPresize {
		return maxStreamPresize
	}
	return n
}

// earliestReqTimestamp returns the earliest non-zero ReqTimestampMock seen
// across the supplied mock slices, or a zero time.Time if none are set.
// Used to seed the time-freeze offset before the user app's first
// datetime.now() so cached recorded credentials don't appear expired.
func earliestReqTimestamp(filtered, unfiltered []*models.Mock) time.Time {
	var anchor time.Time
	consider := func(m *models.Mock) {
		if m == nil {
			return
		}
		ts := m.Spec.ReqTimestampMock
		if ts.IsZero() {
			return
		}
		if anchor.IsZero() || ts.Before(anchor) {
			anchor = ts
		}
	}
	for _, m := range filtered {
		consider(m)
	}
	for _, m := range unfiltered {
		consider(m)
	}
	return anchor
}

// loadPerTestMocks builds the per-test slice the filter runs over, loading from
// disk only what the filter's effective mode would keep (so the result matches
// the old full-resident path): mapping -> named mocks; strict -> window +
// startup band; lax -> all. Resident ineligible mocks are merged in; with no
// disk store (legacy path) the resident slice is returned unchanged.

// effectiveFirstWindowStart resolves the startup-band cutoff for this call.
//
// readerVal is what the proxy reports. On the FIRST window it is the zero time,
// because SetMocksWithWindow records it later in this same call — so every
// startup-band guard downstream is switched off for test #1, which is precisely
// the test a slow application bootstrap lands in. Deriving the cutoff from this
// call's own window start closes that, and uses the same predicate the manager
// applies (a zero or BaseTime start means "no window").
//
// isWindowedProxy gates the derivation because it is only sound where the
// manager adopts this same start as firstWindowStart in this call. A proxy with
// neither the reader nor that adoption reports zero on EVERY window, so an
// unguarded fallback would substitute the CURRENT window's start each time,
// collapsing "req < firstWindowStart" into "req < afterTime" and preserving
// every stale previous-test mock — the cross-test bleed strict mode exists to
// prevent, on the one path where strict is actually live.
func effectiveFirstWindowStart(isWindowedProxy bool, readerVal, afterTime time.Time) time.Time {
	if !readerVal.IsZero() || !isWindowedProxy {
		return readerVal
	}
	if afterTime.IsZero() || afterTime.Equal(models.BaseTime) {
		return readerVal
	}
	return afterTime
}

// inFlightFrom is, for a test window's call, the exclusive start of the gap
// before the window, from the proxy's recorded windows
// (coreAgent.InFlightPlanner): the calls sent after it and answered at or
// after the window's start are the window's test's. ok is false for a
// staging call, with no planner, or with no such gap.
func (a *Agent) inFlightFrom(params models.MockFilterParams) (time.Time, bool) {
	if params.AfterTime.IsZero() || params.AfterTime.Equal(models.BaseTime) || params.BeforeTime.IsZero() {
		return time.Time{}, false
	}
	planner, ok := a.Proxy.(coreAgent.InFlightPlanner)
	if !ok {
		return time.Time{}, false
	}
	return planner.InFlightFrom(params.AfterTime)
}

// loadPerTestMocks reads, from the on-disk store disk, the per-test mocks
// params' load mode (perTestLoadMode) asks for, beside resident. pool names
// per-test mocks to read as well (the exact staging's pool, stageMocks):
// those the mode's own load has not read already, nor holds resident, so
// none is decoded twice. The staging call says how many it read (poolMocks).
func (a *Agent) loadPerTestMocks(resident []*models.Mock, disk *proxyPkg.DiskMocks, params models.MockFilterParams, firstWindowStart time.Time, pool ...string) ([]*models.Mock, error) {
	return a.loadPerTestMocksWithStartup(resident, disk, params, firstWindowStart, time.Time{}, false, pool...)
}

func (a *Agent) loadPerTestMocksWithStartup(resident []*models.Mock, disk *proxyPkg.DiskMocks, params models.MockFilterParams, firstWindowStart, knownStartupCutoff time.Time, skipStartupBand bool, pool ...string) ([]*models.Mock, error) {
	mode := perTestLoadMode(params)
	if mode == loadModeStrictWindow {
		if cutoff, ok := stagingStartupCutoff(params); ok {
			resident = filterResidentForStartup(resident, cutoff, params.BeforeTime, pool)
		}
	}
	if disk == nil {
		return resident, nil
	}

	var loaded []*models.Mock
	var err error
	// readPool reads the pool's mocks that neither resident nor loaded holds.
	poolRead := false
	readPool := func() ([]*models.Mock, error) {
		poolRead = true
		if len(pool) == 0 {
			return nil, nil
		}
		have := make(map[string]struct{}, len(resident)+len(loaded))
		for _, list := range [][]*models.Mock{resident, loaded} {
			for _, m := range list {
				if m != nil {
					have[m.Name] = struct{}{}
				}
			}
		}
		want := make([]string, 0, len(pool))
		for _, n := range pool {
			if _, ok := have[n]; !ok {
				want = append(want, n)
			}
		}
		if len(want) == 0 {
			return nil, nil
		}
		return disk.LoadByNames(want)
	}
	switch mode {
	case loadModeMapping:
		loaded, err = disk.LoadByNames(params.MockMapping)
		// Beside the mocks the mapping names, those placed at their answer
		// that this test's window holds (models.PlaceOf), whatever the
		// mapping lists (pkg.FilterTcsMocksMappingInWindow). A staging
		// call's BaseTime start is no test's window: a scope's staging
		// (stageScope) names the test's whole recording.
		if err == nil && models.AnswerPlacedRegistered() && pkg.IsTestWindow(params.AfterTime, params.BeforeTime) {
			var placed []*models.Mock
			if placed, err = disk.LoadAnswerPlaced(params.AfterTime, params.BeforeTime); err == nil {
				loaded = append(loaded, placed...)
			}
		}
		// Keep app-startup mocks recorded before the first test available as
		// startup mocks during mapped test windows as well (not exact scope
		// stagings, whose mapping is the test's whole recording).
		if err == nil && !params.ExactMapping && pkg.IsTestWindow(params.AfterTime, params.BeforeTime) && !knownStartupCutoff.IsZero() {
			var startup []*models.Mock
			if startup, err = disk.LoadBefore(knownStartupCutoff); err == nil {
				loaded = append(loaded, startup...)
			}
		}
	case loadModeStrictWindow:
		if cutoff, ok := stagingStartupCutoff(params); ok {
			loaded, err = disk.LoadBefore(cutoff)
			if err != nil {
				break
			}
			startup := len(loaded)
			// Beside the startup band, the mocks a parser declares it
			// needs staged within the staging's window
			// (models.StagingWithStartup): a server push it files when
			// the set is staged and releases at its own test window. They
			// are read from the band's cutoff to the end of the
			// staging's window, so the two never overlap.
			declared := 0
			if models.StagedAtStagingRegistered() {
				var staged []*models.Mock
				staged, err = disk.LoadStaged(cutoff, params.BeforeTime)
				if err != nil {
					break
				}
				loaded = append(loaded, staged...)
				declared = len(staged)
			}
			// And the exact staging's pool (stageMocks), what the band and
			// the declared mocks have not read already.
			var poolMocks []*models.Mock
			poolMocks, err = readPool()
			if err != nil {
				break
			}
			loaded = append(loaded, poolMocks...)
			a.logger.Info("staged the set's app-startup mocks from the on-disk store; each test reads its own when it runs",
				zap.Int("startupMocks", startup),
				zap.Int("declaredMocks", declared),
				zap.Int("poolMocks", len(poolMocks)),
				zap.Int("onDisk", disk.Len()),
				zap.String("firstRecordedTest", cutoff.UTC().Format(time.RFC3339Nano)))
			break
		}
		// Widen the on-disk window read by MockWindowEdgeSkew so a plain
		// per-test mock the edge rule gives this window
		// (models.WindowSchedule.EdgeOwnedBy), placed just outside it,
		// reaches the window filter instead of being left unread on disk. Of
		// the margins only such mocks are kept (edgeMargin): every other
		// margin mock, one the edge rule gives the other window or leaves to
		// the in-flight rule among them, is left unread as on main. Not
		// widened when the proxy applies no edge rule (no recorded windows,
		// or exact serving), nor for an inverted window (its response before
		// its request), which LoadWindow clamps to its start.
		loadStart, loadEnd := params.AfterTime, params.BeforeTime
		var edgeWindows *models.WindowSchedule
		if r, ok := a.Proxy.(interface{ EdgeWindows() *models.WindowSchedule }); ok {
			edgeWindows = r.EdgeWindows()
		}
		widen := edgeWindows.Len() > 0 && !loadStart.Equal(models.BaseTime) && !loadEnd.Before(loadStart)
		if widen {
			loadStart = loadStart.Add(-models.MockWindowEdgeSkew)
			loadEnd = loadEnd.Add(models.MockWindowEdgeSkew)
		}
		loaded, err = disk.LoadWindow(loadStart, loadEnd)
		if err == nil && widen {
			loaded = edgeMargin(loaded, edgeWindows, params.AfterTime, params.BeforeTime)
		}
		if err == nil && !firstWindowStart.IsZero() && !skipStartupBand {
			var startup []*models.Mock
			startup, err = disk.LoadBefore(firstWindowStart)
			if err == nil {
				loaded = append(loaded, startup...)
			}
		}
		// Beside the window's own, the calls in flight when its test began:
		// sent in the gap before it, answered at or after its start (a
		// consumer's long poll). The window loads by place, which is the
		// request time for a call the in-flight rule applies to, so they
		// are in no window's load otherwise.
		if from, ok := a.inFlightFrom(params); err == nil && ok {
			var inFlight []*models.Mock
			inFlight, err = disk.LoadInFlight(from, params.AfterTime)
			if err == nil {
				loaded = append(loaded, inFlight...)
			}
		}
	default:
		loaded, err = disk.LoadAll()
	}
	if err == nil && !poolRead {
		var poolMocks []*models.Mock
		if poolMocks, err = readPool(); err == nil {
			loaded = append(loaded, poolMocks...)
		}
	}
	if err != nil {
		return nil, err
	}
	a.logger.Debug("agent mock residency: loaded per-test set from disk",
		zap.String("mode", mode),
		zap.Int("loadedFromDisk", len(loaded)),
		zap.Int("residentIneligible", len(resident)))
	return dedupByName(resident, loaded), nil
}

// filterResidentForStartup applies the initial-staging startup cutoff to
// resident per-test mocks: mocks placed before cutoff (or with no recorded
// timestamp), explicitly requested pool mocks, and parser-declared staged mocks
// within [cutoff, beforeTime] are kept; post-cutoff per-test mocks stay out of
// the boot startup tier.
func filterResidentForStartup(resident []*models.Mock, cutoff, beforeTime time.Time, pool []string) []*models.Mock {
	if len(resident) == 0 {
		return resident
	}
	var poolSet map[string]struct{}
	if len(pool) > 0 {
		poolSet = make(map[string]struct{}, len(pool))
		for _, name := range pool {
			poolSet[name] = struct{}{}
		}
	}
	declaredRegistered := models.StagedAtStagingRegistered()
	out := make([]*models.Mock, 0, len(resident))
	for _, m := range resident {
		if m == nil {
			continue
		}
		place := models.PlaceOf(m)
		if place.IsZero() || place.Before(cutoff) {
			out = append(out, m)
			continue
		}
		if _, ok := poolSet[m.Name]; ok {
			out = append(out, m)
			continue
		}
		if declaredRegistered && models.IsStagedAtStaging(m) {
			req := m.Spec.ReqTimestampMock
			if !req.Before(cutoff) && (beforeTime.IsZero() || !req.After(beforeTime)) {
				out = append(out, m)
				continue
			}
		}
	}
	return out
}

// appendStartupMocks preserves pre-first-test boot-time mocks alongside a
// mapped test's own mocks so MockManager keeps them in the startup tier on
// every test without pulling in post-cutoff per-test mocks.
func appendStartupMocks(mapped, candidates []*models.Mock, cutoff time.Time, owned bool) []*models.Mock {
	if cutoff.IsZero() || len(candidates) == 0 {
		return mapped
	}
	have := make(map[string]struct{}, len(mapped))
	for _, m := range mapped {
		if m != nil && m.Name != "" {
			have[m.Name] = struct{}{}
		}
	}
	var added []*models.Mock
	for _, m := range candidates {
		if m == nil {
			continue
		}
		place := models.PlaceOf(m)
		if place.IsZero() || !place.Before(cutoff) {
			continue
		}
		if m.Name != "" {
			if _, ok := have[m.Name]; ok {
				continue
			}
			have[m.Name] = struct{}{}
		}
		if owned {
			added = append(added, m)
		} else {
			added = append(added, m.ShallowCopy())
		}
	}
	if len(added) == 0 {
		return mapped
	}
	return append(mapped, added...)
}

// edgeMargin is loaded, a read of the window [start, end] widened by
// models.MockWindowEdgeSkew on both sides, less the margin mocks the edge rule
// does not give this window (models.WindowSchedule.EdgeOwnedBy over windows):
// what the window's own read holds (placed in it, models.PlaceOf), and of the
// margins only the mocks the edge rule gives it. The filter is in place.
func edgeMargin(loaded []*models.Mock, windows *models.WindowSchedule, start, end time.Time) []*models.Mock {
	out := loaded[:0]
	for _, m := range loaded {
		if m == nil {
			continue
		}
		if place := models.PlaceOf(m); (!place.Before(start) && !place.After(end)) || windows.EdgeOwnedBy(m, start, end) {
			out = append(out, m)
		}
	}
	return out
}

// seedStatementCatalog hands the proxy the stored set's statement catalog
// (storage.statements): the first recorded mock of each statement its on-disk
// store holds. An app may prepare at start the statements it runs only inside
// tests, and the set's staging reads only the mocks recorded before the first
// test (stagingStartupCutoff): the parser answers those prepares from the
// catalog, describe-only, never serving it. It is seeded once per store, when
// the store is published, so no test's call and no scope staging reads it
// again, and a store with no on-disk store (whose per-test mocks are all
// resident, so the staging reaches them) replaces the previous set's catalog
// with none. A proxy that cannot take it is not seeded.
func (a *Agent) seedStatementCatalog(storage *ClientMockStorage) {
	seeder, ok := a.Proxy.(coreAgent.StatementCatalogSeeder)
	if !ok {
		return
	}
	seeder.SeedStatementCatalog(storage.statements)
	if storage.diskMocks != nil || storage.unfilteredDisk != nil {
		onDisk, unfOnDisk := 0, 0
		if storage.diskMocks != nil {
			onDisk = storage.diskMocks.Len()
		}
		if storage.unfilteredDisk != nil {
			unfOnDisk = storage.unfilteredDisk.Len()
		}
		a.logger.Info("seeded the set's statement catalog from the on-disk store: the first recording of each statement, to describe a statement the app prepares before the test that runs it, never served",
			zap.Int("statements", len(storage.statements)),
			zap.Int("onDisk", onDisk),
			zap.Int("unfilteredOnDisk", unfOnDisk))
	}
}

// seedRecordedDestinations hands the proxy the stored set's recorded
// destinations (both HTTP/2/MySQL/default-port and HTTP/1): the first mock of
// each across resident mocks and the on-disk store (SelectRecordedDestinations,
// SelectRecordedHTTP1Destinations, DiskMocks.LoadDestinations,
// DiskMocks.LoadHTTP1Destinations). A set's staging reads only what was
// recorded before its first test, so a destination whose per-test mocks all
// lie inside tests would otherwise be unknown to the proxy's destination rules
// while the app starts and during unrelated test windows. They are seeded once
// per store, when it is published, and replace the previous store's (an empty
// store clears them); the proxy keeps them, and every staging derives from
// them beside what it stages. A read failure is logged; the rules then read
// what is staged, as before.
func (a *Agent) seedRecordedDestinations(storage *ClientMockStorage) {
	if seeder, ok := a.Proxy.(coreAgent.RecordedDestinationsSeeder); ok {
		mocks := proxyPkg.SelectRecordedDestinations(storage.filtered, storage.unfiltered)
		for _, d := range []*proxyPkg.DiskMocks{storage.diskMocks, storage.unfilteredDisk} {
			if d == nil {
				continue
			}
			loaded, err := d.LoadDestinations()
			if err != nil {
				utils.LogError(a.logger, err, "failed to read the set's recorded destinations from the on-disk store; the proxy reads them from what is staged")
				continue
			}
			if len(loaded) > 0 {
				mocks = dedupByName(mocks, loaded)
			}
		}
		seeder.SeedRecordedDestinations(mocks)
		if storage.diskMocks != nil || storage.unfilteredDisk != nil || len(mocks) > 0 {
			onDisk := 0
			if storage.diskMocks != nil {
				onDisk += storage.diskMocks.Len()
			}
			if storage.unfilteredDisk != nil {
				onDisk += storage.unfilteredDisk.Len()
			}
			a.logger.Debug("seeded the set's recorded destinations from the stored set",
				zap.Int("destinations", len(mocks)), zap.Int("onDisk", onDisk))
		}
	}
	if h1Seeder, ok := a.Proxy.(coreAgent.RecordedHTTP1DestinationsSeeder); ok {
		h1Mocks := proxyPkg.SelectRecordedHTTP1Destinations(storage.filtered, storage.unfiltered)
		for _, d := range []*proxyPkg.DiskMocks{storage.diskMocks, storage.unfilteredDisk} {
			if d == nil {
				continue
			}
			loaded, err := d.LoadHTTP1Destinations()
			if err != nil {
				utils.LogError(a.logger, err, "failed to read the set's recorded HTTP/1 destinations from the on-disk store; the proxy reads them from what is staged")
				continue
			}
			if len(loaded) > 0 {
				h1Mocks = dedupByName(h1Mocks, loaded)
			}
		}
		h1Seeder.SeedRecordedHTTP1Destinations(h1Mocks)
	}
}

// stagingStartupCutoff returns where a set's staging call stops reading the
// on-disk store, and whether the call is one.
//
// The replayer stages a set before the app starts, with the window BaseTime to
// now (replay.go's SendMockFilterParamsToAgent at set-up, on retry and for a
// replacement agent). The proxy files everything it is staged with then as
// app-startup traffic, and the set's first test refiles it to what was recorded
// before that test (MockManager.setMocksWithWindowLocked). Reading the window
// itself therefore brought the whole recording into memory only to stage it as
// startup traffic, and a long recording OOM-killed the agent before its app
// started. The startup traffic is what was recorded before the set's earliest
// recorded test, which the staging call carries. Beside it the call stages
// the mocks a parser declares it needs staged within the call's window
// (models.StagingWithStartup, DiskMocks.LoadStaged), and only those, from the
// cutoff to the end of the call's window.
//
// A set whose tests carry no request time has no such test, so its staging
// call reads the window it names.
func stagingStartupCutoff(params models.MockFilterParams) (time.Time, bool) {
	if !params.AfterTime.Equal(models.BaseTime) || params.FirstRecordedTestStart.IsZero() {
		return time.Time{}, false
	}
	return params.FirstRecordedTestStart, true
}

const (
	loadModeMapping      = models.MockLoadMapping
	loadModeStrictWindow = models.MockLoadStrictWindow
	loadModeLaxAll       = models.MockLoadLaxAll
)

// MockWindowOf is how the agent serves params' window, which its answer to
// /updatemockparams says (models.MockWindowHeader): its strict mock window
// mode, this process's KEPLOY_STRICT_MOCK_WINDOW folded in as the window
// filter folds it, and the per-test load mode its on-disk store reads by
// (perTestLoadMode). The replay's mock prune holds what the agent serves a
// test that got no answer by them, not by its own process's env, which the
// agent's may not share.
func (a *Agent) MockWindowOf(params models.MockFilterParams) models.MockWindowMode {
	return models.MockWindowMode{Strict: pkg.IsStrictMockWindow(params.StrictMockWindow), Load: perTestLoadMode(params)}
}

// perTestLoadMode is which per-test mocks loadPerTestMocks reads from disk for
// this call: mapping -> named mocks; strict -> window + startup band; lax -> all.
//
// Gate on the CALLER's flag, not the agent's own config. The two are
// independent: params.StrictMockWindow is what the replayer resolved for this
// run and is what the filter in UpdateMockParams uses, while a.config is the
// agent process's default. When they disagree, the windowed disk load would be
// picked while the filter that consumes its output ran lax (or the reverse) —
// the residency decision and the filtering decision have to come from one
// source. IsStrictMockWindow folds in the env override, so
// KEPLOY_STRICT_MOCK_WINDOW still opts out either way.
//
// keploy mock replay's own staging (params.ExactStaging) is the one call the
// opt-out does not reach: it is no user's window. Its load is the strict
// window's staging load (the band before the set's first test, the pool by
// name), so the opt-out cannot make it read the whole on-disk store.
func perTestLoadMode(params models.MockFilterParams) string {
	switch {
	case params.UseMappingBased && (len(params.MockMapping) > 0 || params.ExactMapping):
		// An exact empty mapping names no per-test mock: nothing is read.
		return loadModeMapping
	case (params.ExactStaging || pkg.IsStrictMockWindow(params.StrictMockWindow)) && !params.AfterTime.IsZero() && !params.BeforeTime.IsZero():
		return loadModeStrictWindow
	}
	return loadModeLaxAll
}

// stagesMockReplay reports whether this agent serves keploy mock replay
// under the proven switch, whose staging reads the on-disk store by what no
// test owns (stageForExactServing), whatever the strict window says.
func (a *Agent) stagesMockReplay() bool {
	return provenswitch.On() && a.config != nil && a.config.Agent.MockMode && a.config.Agent.Mode == models.MODE_TEST
}

// loadCarryOverLookahead loads the carry-over mocks (models.IsCarryOver: a
// RegisterCarryOver kind's, a StagingRelease need's) that the proxy's
// carry-over tier needs for this window beyond the window's own mocks: the
// range CarryOverLoadRange names, which starts where the previous window's
// load ended and reaches models.CarryOverLookahead past what this window
// releases, or, for the set's staging, what the app's startup reaches. They go
// to the proxy in the filtered slice, and the manager files the out-of-window
// ones into the carry-over tier.
//
// Only for the windowed disk loads (strict-window, mapping). The lax load
// already holds every mock, and its filter makes the out-of-window ones session
// mocks; nothing loads when no kind registered a carry-over predicate or a
// StagingRelease need, the proxy has no planner, or there is no disk store.
func (a *Agent) loadCarryOverLookahead(disk *proxyPkg.DiskMocks, params models.MockFilterParams) ([]*models.Mock, error) {
	if disk == nil || !models.CarryOverRegistered() || perTestLoadMode(params) == loadModeLaxAll {
		return nil, nil
	}
	planner, ok := a.Proxy.(coreAgent.CarryOverPlanner)
	if !ok {
		return nil, nil
	}
	from, to, ok := planner.CarryOverLoadRange(params.AfterTime)
	if !ok {
		return nil, nil
	}
	carry, err := disk.LoadCarryOver(from, to)
	if err != nil {
		return nil, err
	}
	a.logger.Debug("agent mock residency: loaded carry-over mocks ahead of their window",
		zap.Time("from", from), zap.Time("to", to), zap.Int("count", len(carry)))
	return carry, nil
}

// appendCarryOver adds the lookahead mocks the filtered slice does not hold
// already (by name), marked per-test like the rest of it.
func appendCarryOver(filtered, carry []*models.Mock) []*models.Mock {
	if len(carry) == 0 {
		return filtered
	}
	have := make(map[string]struct{}, len(filtered))
	for _, m := range filtered {
		if m != nil {
			have[m.Name] = struct{}{}
		}
	}
	for _, m := range carry {
		if m == nil {
			continue
		}
		if _, dup := have[m.Name]; dup {
			continue
		}
		have[m.Name] = struct{}{}
		m.TestModeInfo.IsFiltered = true
		filtered = append(filtered, m)
	}
	return filtered
}

// dedupByName concatenates two slices, keeping the first occurrence per name
// (collapses a window/startup-band overlap on the same mock).
func dedupByName(a, b []*models.Mock) []*models.Mock {
	out := make([]*models.Mock, 0, len(a)+len(b))
	seen := make(map[string]struct{}, len(a)+len(b))
	add := func(src []*models.Mock) {
		for _, m := range src {
			if m == nil {
				continue
			}
			if _, dup := seen[m.Name]; dup {
				continue
			}
			seen[m.Name] = struct{}{}
			out = append(out, m)
		}
	}
	add(a)
	add(b)
	return out
}

// ResetVariables forgets every test variable the replay has bound: a test
// begins. Under the proven switch the agent's route calls it for every mock
// filter a keploy test sends (one per test case, before the test case is
// sent), and BeginScopeAt as a test of keploy mock replay begins.
func (a *Agent) ResetVariables() {
	if resetter, ok := a.Proxy.(coreAgent.VariableResetter); ok {
		resetter.ResetVariables()
	}
}

// StartTestVariables begins a test's variables: it forgets what the previous
// test bound and binds the values the test's own request gave, under one lock.
func (a *Agent) StartTestVariables(given []models.VariableBinding) error {
	binder, ok := a.Proxy.(coreAgent.VariableBinder)
	if !ok {
		if len(given) == 0 {
			a.ResetVariables()
			return nil
		}
		return errors.New("this keploy agent's proxy keeps no test variables")
	}
	if !binder.StartVariables(given) && len(given) > 0 {
		return errors.New("this keploy agent holds no mocks to bind the test's variables to")
	}
	return nil
}

// TestVariables returns the test variables the current test has bound, and
// false when this agent's proxy keeps none.
func (a *Agent) TestVariables() ([]models.VariableBinding, bool) {
	binder, ok := a.Proxy.(coreAgent.VariableBinder)
	if !ok {
		return nil, false
	}
	return binder.BoundVariables()
}

// UpdateMockParams applies filtering parameters and updates the agent's mock manager
func (a *Agent) UpdateMockParams(ctx context.Context, params models.MockFilterParams) error {
	// keploy test's exact serving, under the proven switch (exact_proven.go).
	if params.Exact != nil && provenswitch.ExactMatching() {
		if s, ok := a.Proxy.(coreAgent.StrictMockWindowOptOutSetter); ok {
			s.SetStrictMockWindowOptedOut(!pkg.IsStrictMockWindow(true))
		}
		return a.serveKeployTestExactly(ctx, params, nil)
	}
	return a.stageMocks(ctx, params, nil, nil)
}

// setOpenTestAbsentHeaders atomically replaces the open test ID, all three
// Rule 1 absent agent-header sets, per-test ExcusedAbsentHeaderNames, and
// TolerateAbsentHeaderKeys on the proxy's mock manager. Passing empty testID,
// all nil, and tolerateAbsentKeys=false clears the active snapshot.
func (a *Agent) setOpenTestAbsentHeaders(testID string, propagated, hopMinted map[string]string, mintedKeys, excusedNames []string, tolerateAbsentKeys bool) {
	if s, ok := a.Proxy.(coreAgent.AbsentHeaderKeysToleratorSetter); ok {
		s.SetOpenTestAbsentHeaderRules(testID, propagated, hopMinted, mintedKeys, excusedNames, tolerateAbsentKeys)
		return
	}
	if s, ok := a.Proxy.(coreAgent.AbsentHeaderNamesSetter); ok {
		s.SetOpenTestAbsentHeaderNames(testID, propagated, hopMinted, mintedKeys, excusedNames)
		return
	}
	if s, ok := a.Proxy.(coreAgent.AbsentAgentHeadersSetter); ok {
		s.SetOpenTestAbsentAgentHeaders(propagated, hopMinted, mintedKeys)
		return
	}
	if s, ok := a.Proxy.(coreAgent.AbsentPropagatedHeadersSetter); ok {
		s.SetOpenTestAbsentPropagated(propagated)
	}
}

// openTestIDOf resolves the test ID for a test-opening MockFilterParams.
func openTestIDOf(params models.MockFilterParams) string {
	if params.OpenTestID != "" {
		return params.OpenTestID
	}
	if params.Exact != nil && params.Exact.Test != "" {
		return params.Exact.Test
	}
	if params.TestRequest != nil && params.TestRequest.Test != "" {
		return params.TestRequest.Test
	}
	return ""
}

// DrainExcusedAbsentHeaderNames returns and clears the absent-header-name
// excusals recorded for testID on the proxy's mock manager.
func (a *Agent) DrainExcusedAbsentHeaderNames(testID string) []models.ExcusedAbsentHeader {
	if r, ok := a.Proxy.(coreAgent.ExcusedAbsentHeaderNamesReader); ok {
		return r.DrainExcusedAbsentHeaderNames(testID)
	}
	return nil
}

// opening is a test's variables, begun as the mock filter that opens the test
// applies (OpenTestCase): with given bound.
type opening struct{ given []models.VariableBinding }

// ReadsClientTests reports whether the learn step reads this agent's tests
// as keploy mock's client tests (coreAgent.ClientTestsReader), under the
// proven switch: what the agent answers a keploy mock session's MockOutgoing
// with (models.ClientTestsReadHeader).
func (a *Agent) ReadsClientTests() bool {
	c, ok := a.Proxy.(coreAgent.ClientTestsReader)
	return ok && provenswitch.On() && c.ClientTests()
}

// ReadsTestRequest reports whether OpenTestCase hands the learn step the
// test case's request its filter carries (coreAgent.TestRequestTaker), under
// the proven switch: what the agent answers the opening filter with
// (models.TestRequestReadHeader).
func (a *Agent) ReadsTestRequest() bool {
	_, ok := a.Proxy.(coreAgent.TestRequestTaker)
	return ok && provenswitch.ExactMatching()
}

// OpenTestCase applies a keploy test case's mock filter that opens a test
// (models.MockFilterParams.BeginsTestVariables, under the proven switch) as
// UpdateMockParams does, and begins the test's variables with the values its
// request gave (the filter's Variables) bound, in the step that makes the
// test's mocks live (coreAgent.ExactTestOpener, coreAgent.WindowedTestOpener).
// No call the test's mocks answer binds before its variables begin: begun
// after, one of a set's first test answered between the two bound in the
// run's, which every later test of the set reads (a test answered with
// another's value, a false pass). A proxy that cannot open a test so opens
// one only when it keeps no variables, and none were given
// (opensWithoutVariables).
func (a *Agent) OpenTestCase(ctx context.Context, params models.MockFilterParams) error {
	if !provenswitch.ExactMatching() || !params.BeginsTestVariables() {
		return errors.New("this mock filter opens no test case, and begins no test's variables")
	}
	// The test case's own request, for the learn step: the replay sends the
	// request only after the filter is answered. A filter that carries none
	// (a keploy older than its agent) is given as such, and the learn step
	// refuses what only the request could account for. Giving it releases
	// the calls that wait for it (learn.Tracker.AwaitRequest), each of which
	// then reads its scope: under exact serving before the test's mocks go
	// live, since the test opens only once every call made before is
	// answered (settle_proven.go), the released ones among them, from the
	// pool; with its window staged otherwise, once the window is in, so
	// that a released call reads the test's own mocks, never the ones
	// before them by where the scheduler put it. Given whatever the
	// opening's outcome: no call waits for a test that did not open.
	taker, takes := a.Proxy.(coreAgent.TestRequestTaker)
	give := func() {
		if takes {
			taker.TakeTestRequest(params.TestRequest)
		}
	}
	open := &opening{given: params.Variables}
	if params.Exact != nil {
		give()
		// Refused before anything of the test case is served or settled.
		if _, ok := a.Proxy.(coreAgent.ExactTestOpener); !ok {
			if err := a.opensWithoutVariables(open.given); err != nil {
				return err
			}
		}
		return a.serveKeployTestExactly(ctx, params, open)
	}
	defer give()
	return a.stageMocks(ctx, params, nil, open)
}

// stageMocks stages on the proxy what UpdateMockParams stages for params, and
// with it the per-test mocks named alsoLoad that the on-disk store holds,
// whatever params' own load reads (mocksForParams). With open, the staging
// opens a test, whose variables begin with it (OpenTestCase).
func (a *Agent) stageMocks(ctx context.Context, params models.MockFilterParams, alsoLoad []string, open *opening) (retErr error) {
	return a.stageMocksWithMode(ctx, params, alsoLoad, open, false, nil, exactPinnedBreakdown{}, nil)
}

func (a *Agent) stageMocksWithMode(ctx context.Context, params models.MockFilterParams, alsoLoad []string, open *opening, exactUnfilteredSubset bool, exactPinnedNames []string, exactPinned exactPinnedBreakdown, exactOptionalBg map[string]struct{}) (retErr error) {
	stageStart := time.Now()
	var activeStorage *ClientMockStorage
	if v, ok := a.clientMocks.Load(uint64(0)); ok {
		if st, _ := v.(*ClientMockStorage); st != nil {
			activeStorage = st
			if st.metrics != nil {
				st.metrics.checkFailSafe(a.logger, st)
			}
		}
	}
	retainedUnf := false
	defer func() {
		if activeStorage != nil && activeStorage.metrics != nil && !params.AfterTime.Equal(models.BaseTime) {
			activeStorage.metrics.recordStage(time.Since(stageStart), retainedUnf)
		}
	}()

	// The window is opened in one step only through WindowedProxy's staging;
	// a proxy staged by SetMocks never is.
	wp, windowed := a.Proxy.(coreAgent.WindowedProxy)
	opener, opensInOneStep := a.Proxy.(coreAgent.WindowedTestOpener)
	opensInOneStep = opensInOneStep && windowed
	if open != nil && !opensInOneStep {
		if err := a.opensWithoutVariables(open.given); err != nil {
			return err
		}
	}
	retainer, canRetainProxy := a.Proxy.(coreAgent.UnfilteredRetainingWindowedProxy)
	mappingRetainer, canRetainMappingProxy := a.Proxy.(coreAgent.MappingUnfilteredRetainingWindowedProxy)
	allowRetainUnf := windowed && canRetainProxy && retainer.CanRetainUnfiltered() &&
		!params.AfterTime.Equal(models.BaseTime) && !params.AfterTime.IsZero() && !params.BeforeTime.IsZero()
	allowRetainMappingUnf := allowRetainUnf && canRetainMappingProxy && !proxyPkg.MockWindowDisabled()
	startupRetainer, canRetainStartupProxy := a.Proxy.(coreAgent.StartupRetainingWindowedProxy)
	allowRetainStartup := windowed && canRetainStartupProxy && perTestLoadMode(params) == loadModeStrictWindow &&
		!params.AfterTime.Equal(models.BaseTime) && !params.AfterTime.IsZero() && !params.BeforeTime.IsZero()

	filteredMocks, unfilteredMocks, plan, err := a.mocksForParamsWithRetainAndMode(ctx, params, allowRetainUnf, allowRetainMappingUnf, allowRetainStartup, exactUnfilteredSubset, exactPinnedNames, exactPinned, exactOptionalBg, alsoLoad...)
	if err != nil {
		return err
	}
	// Handed before the staging, which installs it with the trees it builds,
	// so a read of the set as recorded (integrations.RecordedSetRanger)
	// ranges one staging's trees and source, the last set's until then.
	a.readKindFromDisk()

	// Clear any previous test's absent agent-header rules and tolerance BEFORE
	// swapping the test window so no in-flight call on the outgoing window can
	// observe the incoming test's tolerance. On a test-opening call, install
	// the new rules only after the new window is live and staging succeeded.
	a.setOpenTestAbsentHeaders("", nil, nil, nil, nil, false)
	if params.BeginsTestVariables() {
		defer func() {
			if retErr == nil {
				a.setOpenTestAbsentHeaders(openTestIDOf(params), params.AbsentPropagatedHeaders, params.AbsentHopMintedHeaders, params.AbsentMintedAgentKeys, params.ExcusedAbsentHeaderNames, params.TolerateAbsentHeaderKeys)
			}
		}()
	}
	if open != nil {
		if is, ok := a.Proxy.(coreAgent.InboundTestRequestSetter); ok {
			is.SetInboundTestRequest(nil)
			inbReq := params.TestRequest
			if inbReq == nil {
				inbReq = params.OpenTestRequest
			}
			if inbReq != nil {
				defer func() {
					if retErr == nil {
						is.SetInboundTestRequest(inbReq)
					}
				}()
			}
		}
	}
	if em, ok := a.Proxy.(coreAgent.ExactMatchingSetter); ok {
		// Hold exactMatchingMu across arm -> pool publish -> rollback/disarm so
		// concurrent staging calls are strictly serialized with the proxy pool.
		// Because defers execute LIFO, the rollback/disarm defer runs before
		// Unlock.
		a.exactMatchingMu.Lock()
		defer a.exactMatchingMu.Unlock()
		if params.ExactMatching && provenswitch.ExactMatching() {
			prev := em.SetExactMatching(true)
			a.exactMatching.Store(true)
			defer func() {
				if retErr != nil {
					em.SetExactMatching(prev)
					a.exactMatching.Store(prev)
				}
			}()
		} else if params.StagesSet() || params.ExactStaging {
			defer func() {
				if retErr == nil {
					em.SetExactMatching(false)
					a.exactMatching.Store(false)
				}
			}()
		}
	}
	if params.StagesSet() || params.ExactStaging {
		if ew, ok := a.Proxy.(coreAgent.ExplicitWorkerStartupSetter); ok {
			var explicit []string
			if n := len(params.BackgroundMocks) + len(params.StartupMocks) + len(params.WorkerRuleMocks); n > 0 {
				explicit = make([]string, 0, n)
				explicit = append(explicit, params.BackgroundMocks...)
				explicit = append(explicit, params.StartupMocks...)
				explicit = append(explicit, params.WorkerRuleMocks...)
			}
			ew.SetExplicitWorkerStartupMocks(explicit)
		}
	}

	// Atomically update mocks AND the active test window when the proxy
	// supports the WindowedProxy extension. Otherwise fall back to the
	// stable SetMocks contract — third-party proxies without window
	// support keep working in legacy lax mode.
	if windowed {
		if plan.retainStartup {
			var retainErr error
			if open != nil && opensInOneStep {
				retainErr = startupRetainer.OpenTestWithWindowRetainingStartup(ctx, filteredMocks, unfilteredMocks, params.AfterTime, params.BeforeTime, open.given, plan.retainUnfiltered)
			} else {
				retainErr = startupRetainer.SetMocksWithWindowRetainingStartup(ctx, filteredMocks, unfilteredMocks, params.AfterTime, params.BeforeTime, plan.retainUnfiltered)
			}
			if retainErr == nil {
				retainedUnf = plan.retainUnfiltered
				if !plan.retainUnfiltered {
					a.setStagedUnfiltered(plan.stagedUnf)
				}
				return nil
			}
			if !errors.Is(retainErr, coreAgent.ErrUnfilteredNotRetained) && !errors.Is(retainErr, coreAgent.ErrStartupNotRetained) {
				if open != nil && opensInOneStep {
					utils.LogError(a.logger, retainErr, "failed to stage the test case's window on the proxy and begin its variables")
				} else {
					utils.LogError(a.logger, retainErr, "failed to set mocks and test window on proxy while retaining startup")
				}
				return retainErr
			}
			// Retention was invalidated concurrently. The proxy left its trees
			// untouched; fall back cleanly to a full load and full stage.
			if activeStorage != nil && activeStorage.metrics != nil {
				activeStorage.metrics.recordFallbackInvalidated()
			}
			a.invalidateStagedUnfiltered()
			filteredMocks, unfilteredMocks, plan, err = a.mocksForParamsWithRetainAndMode(ctx, params, false, false, false, exactUnfilteredSubset, exactPinnedNames, exactPinned, exactOptionalBg, alsoLoad...)
			if err != nil {
				return err
			}
			a.readKindFromDisk()
		} else if plan.retainMappingUnfiltered {
			var retainErr error
			if open != nil && opensInOneStep {
				retainErr = mappingRetainer.OpenTestFilteredWithMappingWindow(ctx, filteredMocks, params.MockMapping, params.AfterTime, params.BeforeTime, open.given)
			} else {
				retainErr = mappingRetainer.SetFilteredMocksWithMappingWindow(ctx, filteredMocks, params.MockMapping, params.AfterTime, params.BeforeTime)
			}
			if retainErr == nil {
				retainedUnf = true
				a.setStagedStartup(plan.stagedStartup)
				return nil
			}
			if !errors.Is(retainErr, coreAgent.ErrUnfilteredNotRetained) {
				if open != nil && opensInOneStep {
					utils.LogError(a.logger, retainErr, "failed to stage the mapping test case's window on the proxy and begin its variables")
				} else {
					utils.LogError(a.logger, retainErr, "failed to set filtered mocks and mapping test window on proxy")
				}
				return retainErr
			}
			// Retention was invalidated concurrently. The proxy left its trees
			// untouched; fall back cleanly to a full load and full stage.
			if activeStorage != nil && activeStorage.metrics != nil {
				activeStorage.metrics.recordFallbackInvalidated()
			}
			a.invalidateStagedUnfiltered()
			filteredMocks, unfilteredMocks, plan, err = a.mocksForParamsWithRetainAndMode(ctx, params, false, false, false, exactUnfilteredSubset, exactPinnedNames, exactPinned, exactOptionalBg, alsoLoad...)
			if err != nil {
				return err
			}
			a.readKindFromDisk()
		} else if plan.retainUnfiltered {
			var retainErr error
			if open != nil && opensInOneStep {
				retainErr = retainer.OpenTestFilteredWithWindow(ctx, filteredMocks, params.AfterTime, params.BeforeTime, open.given)
			} else {
				retainErr = retainer.SetFilteredMocksWithWindow(ctx, filteredMocks, params.AfterTime, params.BeforeTime)
			}
			if retainErr == nil {
				retainedUnf = true
				a.setStagedStartup(plan.stagedStartup)
				return nil
			}
			if !errors.Is(retainErr, coreAgent.ErrUnfilteredNotRetained) {
				if open != nil && opensInOneStep {
					utils.LogError(a.logger, retainErr, "failed to stage the test case's window on the proxy and begin its variables")
				} else {
					utils.LogError(a.logger, retainErr, "failed to set filtered mocks and test window on proxy")
				}
				return retainErr
			}
			// Retention was invalidated concurrently (e.g. DeleteUnFilteredMock,
			// ResetForReplaySession, or worker manager invalidation raced after
			// CanRetainUnfiltered). The proxy left its trees untouched; fall back
			// cleanly to loading the unfiltered pool and performing a full stage.
			if activeStorage != nil && activeStorage.metrics != nil {
				activeStorage.metrics.recordFallbackInvalidated()
			}
			a.invalidateStagedUnfiltered()
			filteredMocks, unfilteredMocks, plan, err = a.mocksForParamsWithRetainAndMode(ctx, params, false, false, false, exactUnfilteredSubset, exactPinnedNames, exactPinned, exactOptionalBg, alsoLoad...)
			if err != nil {
				return err
			}
			a.readKindFromDisk()
		}
		if open != nil && opensInOneStep {
			if err := opener.OpenTestWithWindow(ctx, filteredMocks, unfilteredMocks, params.AfterTime, params.BeforeTime, open.given); err != nil {
				utils.LogError(a.logger, err, "failed to stage the test case's window on the proxy and begin its variables")
				return err
			}
			a.propagateStatedKinds()
			a.setStagedUnfiltered(plan.stagedUnf)
			a.setStagedStartup(plan.stagedStartup)
			return nil
		}
		if err := wp.SetMocksWithWindow(ctx, filteredMocks, unfilteredMocks, params.AfterTime, params.BeforeTime); err != nil {
			utils.LogError(a.logger, err, "failed to set mocks and test window on proxy; verify the proxy implements WindowedProxy and the agent/proxy versions are in sync, or retry via the plain SetMocks fallback path")
			return err
		}
		a.propagateStatedKinds()
		a.setStagedUnfiltered(plan.stagedUnf)
		a.setStagedStartup(plan.stagedStartup)
	} else {
		a.invalidateStagedUnfiltered()
		if pws, ok := a.Proxy.(exactPoolWindowSetter); ok {
			_ = pws.SetExactPoolWindow(nil)
		}
		if err := a.Proxy.SetMocks(ctx, filteredMocks, unfilteredMocks); err != nil {
			utils.LogError(a.logger, err, "failed to set mocks on proxy")
			return err
		}
		a.propagateStatedKinds()
	}
	return nil
}

// errOpensApart refuses a test's opening on a proxy that keeps the test
// variables a replay binds (coreAgent.VariableBinder,
// coreAgent.VariableResetter) but cannot begin them as the test's mocks go
// live (coreAgent.ExactTestOpener, coreAgent.WindowedTestOpener): begun
// apart, a call one of its mocks answers between the two binds in no scope
// of the test's, and before a set's first test in the run's, which every
// later test of the set reads.
var errOpensApart = errors.New("this keploy agent's proxy keeps test variables but cannot begin them as a test opens; run the keploy agent of this keploy version")

// opensWithoutVariables says why a proxy that cannot open a test with its
// variables in one step cannot open it, given given: one that keeps
// variables would begin them apart (errOpensApart), and one that keeps none
// cannot bind given. nil when it keeps none and none were given: the test
// opens with nothing to begin.
func (a *Agent) opensWithoutVariables(given []models.VariableBinding) error {
	_, binds := a.Proxy.(coreAgent.VariableBinder)
	_, resets := a.Proxy.(coreAgent.VariableResetter)
	if binds || resets {
		return errOpensApart
	}
	if len(given) > 0 {
		return errors.New("this keploy agent's proxy keeps no test variables")
	}
	return nil
}

// seedConsumedRewinds hands the proxy the retry cycles the history params is
// built from was rewound for (models.MockFilterParams.ConsumedRewinds), before
// anything params asks is staged or served: a higher count starts a new pass
// over the set (MockManager.SeedConsumedRewinds). Every keploy test filter
// does it, exact serving's (serveKeployTestExactly) and the windows'
// (mocksForParams) alike; the same count handed again changes nothing.
func (a *Agent) seedConsumedRewinds(params models.MockFilterParams) {
	if seeder, ok := a.Proxy.(coreAgent.ConsumedRewindsSeeder); ok {
		seeder.SeedConsumedRewinds(params.ConsumedRewinds)
	}
}

// mocksForParams is the pool UpdateMockParams stages for params: the per-test
// and the session tier, filtered as params ask. It also applies what the
// staging call carries beside the pool (the startup cutoff, the recorded
// windows, the stateful cursors' reset), as UpdateMockParams always has.
// alsoLoad names per-test mocks the on-disk store holds to read as well,
// beside what params' own load reads.
func (a *Agent) mocksForParams(ctx context.Context, params models.MockFilterParams, alsoLoad ...string) ([]*models.Mock, []*models.Mock, error) {
	filtered, unfiltered, _, err := a.mocksForParamsWithRetain(ctx, params, false, false, false, alsoLoad...)
	return filtered, unfiltered, err
}

func (a *Agent) mocksForParamsWithRetain(ctx context.Context, params models.MockFilterParams, allowRetainUnf, allowRetainMappingUnf, allowRetainStartup bool, alsoLoad ...string) ([]*models.Mock, []*models.Mock, stageRetainPlan, error) {
	return a.mocksForParamsWithRetainAndMode(ctx, params, allowRetainUnf, allowRetainMappingUnf, allowRetainStartup, false, nil, exactPinnedBreakdown{}, nil, alsoLoad...)
}

func (a *Agent) mocksForParamsWithRetainAndMode(ctx context.Context, params models.MockFilterParams, allowRetainUnf, allowRetainMappingUnf, allowRetainStartup, exactUnfilteredSubset bool, exactPinnedNames []string, exactPinned exactPinnedBreakdown, exactOptionalBg map[string]struct{}, alsoLoad ...string) ([]*models.Mock, []*models.Mock, stageRetainPlan, error) {
	// Seed the startup-init cutoff from the set's earliest RECORDED test before
	// anything else touches the window. Without it the cutoff follows whichever
	// test fires FIRST, so a --test-sets selection, an ignored test or the
	// streaming deferral leaves it late and mocks belonging to a test that is
	// never run are classified as startup-init and served as bootstrap traffic.
	// Optional capability: a proxy that does not implement it keeps the
	// fired-window behaviour.
	if !params.FirstRecordedTestStart.IsZero() {
		if seeder, ok := a.Proxy.(coreAgent.StartupCutoffSeeder); ok {
			seeder.SeedStartupCutoff(params.FirstRecordedTestStart)
		}
	}
	// Same moment, same optional-capability style: the recorded window of every
	// test of the set, which lets the proxy release traffic the test windows do
	// not pace by themselves (server push) at the window it belongs to.
	if len(params.RecordedWindows) > 0 {
		if seeder, ok := a.Proxy.(coreAgent.RecordedWindowsSeeder); ok {
			seeder.SeedRecordedWindows(params.RecordedWindows)
		}
	}
	// And at every call, the retry cycles the history the filter is built
	// from was rewound for: the staging below counts a change of it with the
	// window it sets, as a new pass over the set
	// (integrations.WindowRewindCounter).
	a.seedConsumedRewinds(params)
	// A staging call (recordedSetShape populated: FirstRecordedTestStart and/or
	// RecordedWindows) marks a new test-set. Reset the stateful-dependency
	// cursors so each test-set replays its sequences (1,2,3…) from the start
	// rather than carrying a cursor across sets, while the per-test-case calls
	// (empty shape) leave them alone so a sequence spans the whole set. Optional
	// capability: a proxy without stateful cursors is a no-op.
	//
	// This reuses the same shape-non-empty staging heuristic as the startup
	// cutoff / recorded-window seeders above. A degenerate test-set whose cases
	// all carry a zero request timestamp produces an empty shape, so none of
	// these fire — the pre-existing limitation of that heuristic. Replacing it
	// with an explicit MockFilterParams.Staging flag (for all three) is a
	// tracked follow-up; real recordings always carry timestamps.
	if !params.FirstRecordedTestStart.IsZero() || len(params.RecordedWindows) > 0 {
		if resetter, ok := a.Proxy.(coreAgent.StatefulCursorResetter); ok {
			resetter.ResetStatefulCursors()
		}
	}

	a.logger.Debug("UpdateMockParams called",
		zap.Time("afterTime", params.AfterTime),
		zap.Time("beforeTime", params.BeforeTime),
		zap.Bool("useMappingBased", params.UseMappingBased),
		zap.Int("mockMappingCount", len(params.MockMapping)),
		zap.Bool("strictMockWindow", params.StrictMockWindow))

	// Strict mock-window comes from the per-call flag (params.StrictMockWindow,
	// test.strictMockWindow, on by default) or this process's
	// KEPLOY_STRICT_MOCK_WINDOW env override. Log the EFFECTIVE state, so a
	// --debug log shows strict mode whichever route turned it on.
	//
	// keploy mock replay's own staging (params.ExactStaging) is no user's
	// strict window: neither Debug line, both about keploy test's per-test
	// windows, is logged for it.
	strictEnabled := pkg.IsStrictMockWindow(params.StrictMockWindow)
	if !params.ExactStaging {
		if s, ok := a.Proxy.(coreAgent.StrictMockWindowOptOutSetter); ok {
			s.SetStrictMockWindowOptedOut(!strictEnabled)
		}
	}
	if strictEnabled && !params.ExactStaging {
		// Strict is the default, so this is the normal state of every
		// keploy test run, not something to act on: it is logged at Debug,
		// once per agent process (sync.Once). An INFO paragraph here printed
		// on every run, passing ones included, and sent readers of the
		// output after missing mocks that were not there (keploy/enterprise
		// #3683). test.strictMockWindow: false is the opt-out that reaches
		// every agent: it travels in these params, while the env var does
		// not reach an agent started through sudo.
		a.strictLogOnce.Do(func() {
			a.logger.Debug("strict mock-window containment is on",
				zap.Bool("viaPerCallFlag", params.StrictMockWindow),
				zap.Bool("viaEnvOverride", !params.StrictMockWindow && strictEnabled),
				zap.String("opt_out_config", "test.strictMockWindow: false"))
		})
		// Enterprise CI (python-postgres-tls) greps this line: keep its text.
		a.logger.Debug("strict mock window active for test",
			zap.Time("windowStart", params.AfterTime),
			zap.Time("windowEnd", params.BeforeTime))
	}

	// Get stored mocks for the client
	storageInterface, exists := a.clientMocks.Load(uint64(0))
	if !exists {
		return nil, nil, stageRetainPlan{}, fmt.Errorf("no mocks stored for client ID")
	}
	storage := storageInterface.(*ClientMockStorage)

	storage.mu.RLock()
	residentFiltered := make([]*models.Mock, len(storage.filtered))
	copy(residentFiltered, storage.filtered)
	residentUnfiltered := make([]*models.Mock, len(storage.unfiltered))
	copy(residentUnfiltered, storage.unfiltered)
	disk := storage.diskMocks
	unfDisk := storage.unfilteredDisk
	storageID := storage.id
	keptGen := storage.keptGen
	unfSensitive := storage.unfilteredWindowSensitive
	unfModeSensitive := unfSensitive || storage.unfilteredModeSensitive
	storage.mu.RUnlock()

	// The staging call (recordedSetShape populated, as for the cursors'
	// reset above), and keploy mock replay's own staging of a set
	// (ExactStaging) whatever windows its table sent, hands the proxy the
	// set's background recordings, read from every mock held for the set,
	// served or not: a set that names none clears the previous set's.
	// Install declared sessionCalls before retention/window decisions; defer
	// seedBackgroundRecordings until after useExactPoolWindow settles below so
	// optional key-paged gap mocks are omitted from MockManager.background only
	// when ExactPoolWindow is active (never for in-memory sets or non-key-paged
	// kinds, and never mutating params.BackgroundMocks used by
	// SetExplicitWorkerStartupMocks).
	seedBg := params.ExactStaging || !params.FirstRecordedTestStart.IsZero() || len(params.RecordedWindows) > 0
	if seedBg {
		// The session calls the client declares, before the set's
		// recordings are marked: an agent container reads no keploy.yaml
		// (models.DeclaredSessionCalls). A call that carries none leaves
		// the agent's as they are.
		params.SessionCalls.Install()
		if params.SessionCalls != nil {
			a.invalidateStagedUnfiltered()
		}
	}

	// On WindowedProxy the agent filter runs non-strict (SetMocksWithWindow does
	// the authoritative strict enforcement); env override still applies inside.
	_, isWindowedProxy := a.Proxy.(coreAgent.WindowedProxy)
	agentStrict := params.StrictMockWindow && !isWindowedProxy

	var knownStartupCutoff time.Time
	if reader, ok := a.Proxy.(coreAgent.FirstWindowStartReader); ok {
		knownStartupCutoff = reader.FirstTestWindowStart()
	}
	if knownStartupCutoff.IsZero() && !params.FirstRecordedTestStart.IsZero() {
		knownStartupCutoff = params.FirstRecordedTestStart
	}
	firstWindowStart := effectiveFirstWindowStart(isWindowedProxy, knownStartupCutoff, params.AfterTime)

	// Decide whether the already-staged startup tier can be retained across
	// this per-test window in legacy strict-window mode so disk.LoadBefore is
	// skipped instead of reloaded on every test.
	retainStartup := false
	if allowRetainStartup && disk != nil && !firstWindowStart.IsZero() && !params.AfterTime.Before(firstWindowStart) {
		if sr, ok := a.Proxy.(coreAgent.StartupRetainingWindowedProxy); ok &&
			a.matchesStagedStartup(storageID, keptGen, disk.LoadGen(), firstWindowStart, params.ConsumedRewinds) &&
			sr.CanRetainStartup(firstWindowStart, params.AgentOwnsConsumed, params.TotalConsumedMocks) {
			retainStartup = true
		}
	}

	// Load only what the filter will keep for this call (see loadPerTestMocks).
	// Under exact serving's initial stage, when the outside-test/worker pool
	// exceeds the residency budget, keep the large pool lazily on disk via
	// ExactPoolWindow instead of decoding every outside recording into RAM.
	const exactStagePoolTriggerBytes = 16 << 20
	const exactStagePoolBudgetBytes = 32 << 20
	const exactPoolFallbackWarnThreshold = 5000
	pws, hasPoolWinSetter := a.Proxy.(exactPoolWindowSetter)
	var useExactPoolWindow bool
	var preCutoffOffHeap bool
	var preCutoffCount int
	var stageCutoff time.Time
	logExactPoolFallback := func(reason string, extra ...zap.Field) {
		if a.logger == nil {
			return
		}
		// Compute distinct affected recordings without double-counting pre-cutoff
		// entries that already appear in alsoLoad (ex.Worker / ex.Pool).
		affected := len(alsoLoad)
		if preCutoffCount > 0 {
			if disk != nil && !stageCutoff.IsZero() && len(alsoLoad) > 0 {
				alsoSet := make(map[string]struct{}, len(alsoLoad))
				for _, n := range alsoLoad {
					if n != "" {
						alsoSet[n] = struct{}{}
					}
				}
				extraPre := 0
				if err := disk.RangeTimes(func(name string, place time.Time, _ bool, _ string) bool {
					if place.IsZero() || place.Before(stageCutoff) {
						if _, seen := alsoSet[name]; !seen {
							extraPre++
						}
					}
					return true
				}); err == nil {
					affected = len(alsoSet) + extraPre
				} else if preCutoffCount > affected {
					affected = preCutoffCount
				}
			} else if preCutoffCount > affected {
				affected = preCutoffCount
			}
		}
		if disk != nil {
			if total := disk.Len(); affected > total {
				affected = total
			}
		}
		fields := make([]zap.Field, 0, 5+len(extra))
		fields = append(fields,
			zap.String("reason", reason),
			zap.Int("affected", affected),
			zap.Int("pre_cutoff", preCutoffCount),
			zap.Int("also_load", len(alsoLoad)),
			zap.Int("limit", unfilteredResidentLimit),
		)
		fields = append(fields, extra...)
		if affected > exactPoolFallbackWarnThreshold {
			a.logger.Warn("exact pool window fell back to eager staging", fields...)
		} else {
			a.logger.Debug("exact pool window fell back to eager staging", fields...)
		}
	}
	if exactUnfilteredSubset && disk != nil && len(residentFiltered) == 0 &&
		(disk.EstimatedDecodedBytes() > exactStagePoolTriggerBytes || disk.Len() > exactPoolFallbackWarnThreshold) {
		if cutoff, hasCutoff := stagingStartupCutoff(params); hasCutoff {
			stageCutoff = cutoff
			var cntErr error
			preCutoffCount, cntErr = disk.CountBefore(cutoff)
			if cntErr != nil {
				utils.LogError(a.logger, cntErr, "failed to count pre-cutoff startup mocks in on-disk store")
				return nil, nil, stageRetainPlan{}, cntErr
			}
			preCutoffOffHeap = preCutoffCount > unfilteredResidentLimit
		}
		if len(alsoLoad) > unfilteredResidentLimit || preCutoffOffHeap {
			keyPagedCount := 0
			kinds := disk.KindsPresent()
			for _, k := range kinds {
				if proxyPkg.ExactPoolKeyPagedKind(k) {
					keyPagedCount += disk.CountByKind(k)
				}
			}
			var skipReason string
			switch {
			case proxyPkg.MockWindowDisabled():
				skipReason = "mock_window_disabled"
			case !isWindowedProxy:
				skipReason = "proxy_not_windowed"
			case !hasPoolWinSetter:
				skipReason = "proxy_no_pool_window_setter"
			case !disk.HasCompactIndex():
				skipReason = "no_compact_disk_index"
			case keyPagedCount <= unfilteredResidentLimit:
				skipReason = "no_key_paged_kind_over_limit"
			default:
				useExactPoolWindow = true
			}
			if skipReason != "" {
				logExactPoolFallback(skipReason, zap.Int("key_paged_count", keyPagedCount))
			}
		}
	}

	var originalFiltered []*models.Mock
	var err error
	if useExactPoolWindow {
		var fallbackReason string
		var effectivePinnedCount, protoCount int
		originalFiltered, fallbackReason, effectivePinnedCount, protoCount, err = a.loadExactStagePoolPinned(disk, params, exactPinnedNames, alsoLoad, preCutoffOffHeap)
		if err == nil && fallbackReason != "" {
			startupPinned := exactPinned.startup
			if preCutoffOffHeap {
				startupPinned = 0
			}
			logExactPoolFallback(fallbackReason,
				zap.String("stage_path", exactPinned.stagePath),
				zap.Int("pinned_names", effectivePinnedCount),
				zap.Int("pinned_raw_total", len(exactPinnedNames)),
				zap.Int("pinned_required_workers", exactPinned.requiredWorkers),
				zap.Int("pinned_worker_rules", exactPinned.workerRules),
				zap.Int("pinned_background", exactPinned.background),
				zap.Int("pinned_startup", startupPinned),
				zap.Int("pinned_startup_total", exactPinned.startup),
				zap.Int("pinned_protocol_phase", protoCount),
			)
			useExactPoolWindow = false
		}
		if err == nil && useExactPoolWindow {
			windowPoolNames := alsoLoad
			if preCutoffOffHeap && len(params.StartupMocks) > 0 {
				windowPoolNames = make([]string, 0, len(alsoLoad)+len(params.StartupMocks))
				windowPoolNames = append(windowPoolNames, alsoLoad...)
				windowPoolNames = append(windowPoolNames, params.StartupMocks...)
			}
			poolWin, pwErr := proxyPkg.NewExactPoolWindow(disk, exactStagePoolBudgetBytes, windowPoolNames, preCutoffOffHeap, stageCutoff, a.logger)
			if pwErr != nil {
				utils.LogError(a.logger, pwErr, "failed to initialize bounded exact pool window")
				return nil, nil, stageRetainPlan{}, pwErr
			}
			if setErr := pws.SetExactPoolWindow(poolWin); setErr != nil {
				utils.LogError(a.logger, setErr, "failed to install bounded exact pool window on proxy")
				return nil, nil, stageRetainPlan{}, setErr
			}
		}
	}
	if !useExactPoolWindow {
		if hasPoolWinSetter && (exactUnfilteredSubset || params.AfterTime.Equal(models.BaseTime)) {
			_ = pws.SetExactPoolWindow(nil)
		}
		originalFiltered, err = a.loadPerTestMocksWithStartup(residentFiltered, disk, params, firstWindowStart, knownStartupCutoff, retainStartup, alsoLoad...)
	}
	if err != nil {
		utils.LogError(a.logger, err, "failed to load this test's per-test mocks from the agent's on-disk store; the temp file may be unreadable or the pool was superseded mid-test")
		return nil, nil, stageRetainPlan{}, err
	}
	if seedBg {
		bgParams := params
		var omittedStartup []string
		if useExactPoolWindow && len(params.BackgroundMocks) > unfilteredResidentLimit && (len(exactOptionalBg) > 0 || preCutoffOffHeap) {
			bgParams.BackgroundMocks, omittedStartup = filterBackgroundNamesForExactPoolWindow(
				params.BackgroundMocks,
				exactOptionalBg,
				params.StartupMocks,
				params.WorkerRuleMocks,
				preCutoffOffHeap,
				stageCutoff,
				unfilteredResidentLimit,
				disk,
				unfDisk,
				residentFiltered,
				residentUnfiltered,
			)
		}
		a.seedBackgroundRecordingsWithOmittedStartup(bgParams, omittedStartup, [][]*models.Mock{residentFiltered, residentUnfiltered}, disk, unfDisk)
	}
	carryOver, err := a.loadCarryOverLookahead(disk, params)
	if err != nil {
		utils.LogError(a.logger, err, "failed to load the carry-over mocks for this test from the agent's on-disk store; the temp file may be unreadable or the pool was superseded mid-test")
		return nil, nil, stageRetainPlan{}, err
	}

	filteredOwned := len(residentFiltered) == 0 && disk != nil
	mapped := params.UseMappingBased && (len(params.MockMapping) > 0 || params.ExactMapping)

	var filteredMocks, promotedToSession []*models.Mock
	if mapped {
		filteredMocks = pkg.FilterTcsMocksMappingInWindowNoDeepCopy(ctx, a.logger, originalFiltered, params.MockMapping, params.AfterTime, params.BeforeTime, filteredOwned)
		if !params.ExactMapping && pkg.IsTestWindow(params.AfterTime, params.BeforeTime) && !knownStartupCutoff.IsZero() {
			filteredMocks = appendStartupMocks(filteredMocks, originalFiltered, knownStartupCutoff, filteredOwned)
		}
	} else {
		inFlightFrom, _ := a.inFlightFrom(params)
		var edgeWindows *models.WindowSchedule
		if r, ok := a.Proxy.(interface{ EdgeWindows() *models.WindowSchedule }); ok {
			edgeWindows = r.EdgeWindows()
		}
		filteredMocks, promotedToSession = pkg.FilterPerTestAndLaxPromotedWithWindowsNoDeepCopy(ctx, a.logger, originalFiltered, params.AfterTime, params.BeforeTime, agentStrict, firstWindowStart, inFlightFrom, params.StrictMockWindow, edgeWindows, filteredOwned)
	}

	// Compute derived-mock replacements BEFORE loading unfiltered so we know
	// whether any source mock must be omitted from the unfiltered pool for this
	// test.
	var replaced map[string]struct{}
	windowed := !params.AfterTime.IsZero() && !params.AfterTime.Equal(models.BaseTime)
	if mapped || windowed {
		own := filteredMocks
		if !mapped {
			own = nil
			w := pkg.ServeWindow{Start: params.AfterTime, End: params.BeforeTime}
			for _, m := range filteredMocks {
				if pkg.RecordedInWindow(m, w) {
					own = append(own, m)
				}
			}
		}
		replaced = models.ReplacedBy(own)
		if retainStartup && len(replaced) > 0 {
			// A derived mock in this window may replace a source in the startup
			// band; reload startup so WithoutReplaced omits it cleanly.
			startupReload, loadErr := disk.LoadBefore(firstWindowStart)
			if loadErr != nil {
				utils.LogError(a.logger, loadErr, "failed to reload startup band for derived replacement")
				return nil, nil, stageRetainPlan{}, loadErr
			}
			inFlightFrom, _ := a.inFlightFrom(params)
			var edgeWindows *models.WindowSchedule
			if r, ok := a.Proxy.(interface{ EdgeWindows() *models.WindowSchedule }); ok {
				edgeWindows = r.EdgeWindows()
			}
			stFiltered, stPromoted := pkg.FilterPerTestAndLaxPromotedWithWindowsNoDeepCopy(ctx, a.logger, startupReload, params.AfterTime, params.BeforeTime, agentStrict, firstWindowStart, inFlightFrom, params.StrictMockWindow, edgeWindows, true)
			filteredMocks = dedupByName(filteredMocks, stFiltered)
			promotedToSession = append(promotedToSession, stPromoted...)
			retainStartup = false
		}
		filteredMocks = models.WithoutReplaced(filteredMocks, replaced)
	}

	// Retain the already-staged unfiltered tier in place whenever the unfiltered
	// pool is unchanged for this test — zero disk decode, zero copy, and zero
	// unfiltered tree rebuild.
	//
	// BaseTime staging stays untouched (mapped=false, timestamp filter) so boot
	// IsFiltered and serving remain identical to today. On !unfModeSensitive
	// pools both filters share the exact same chronological order, so every
	// subsequent mapped or empty-mapping test (and every timestamp test when
	// !unfSensitive) retains the BaseTime pool and flips only S_true Δ T via
	// updateReplacing (LoadAll <= 1). On unfModeSensitive pools (half-timed or
	// read-through mocks, where mapping and timestamp sort orders diverge),
	// pass-1 timestamp tests still retain whenever !unfSensitive (LoadAll <= 1),
	// consecutive mapped tests retain in place (LoadAll <= 2 after BaseTime),
	// and each mapped <-> timestamp mode switch restages cleanly. Pools with
	// WindowBound or LifetimePerTest mocks set unfSensitive, so timestamp tests
	// restage while consecutive mapped tests still retain.
	if storage.metrics != nil && unfDisk != nil {
		storage.metrics.logAboveBudgetOnce(a.logger, storage)
	}

	// Pass-2 bounded unfiltered windowing: engages on Pass-2 mapping sessions
	// (params.UseMappingBased) for BaseTime, mapped, and unmapped timestamp-mode
	// tests alike when unfilteredDisk's estimated decoded footprint exceeds the
	// resolved residency budget B and KEPLOY_MOCK_WINDOW=off is not set.
	// Keeping the window engaged on unmapped Pass-2 tests avoids decoding the
	// entire pool via unfDisk.LoadAll() while UnfilteredWindow applies
	// FilterConfigMocksTierAwareNoDeepCopy's exact IsFiltered stamping and
	// filtered-first ordering across resident and admitted mocks.
	//
	// Under exact serving's initial stage (exactUnfilteredSubset), when the
	// unowned pool itself exceeds unfilteredResidentLimit and unfDisk's decoded
	// footprint exceeds exactStageUnfilteredWindowBudgetBytes, engage a bounded
	// UnfilteredWindow so huge idle session pools stay lazily on disk instead of
	// materializing hundreds of megabytes of unused trees and parsed caches.
	const exactStageUnfilteredWindowBudgetBytes = 32 << 20
	var winBudgetBytes int64
	if storage.metrics != nil && storage.metrics.budget.BudgetBytes > 0 {
		winBudgetBytes = storage.metrics.budget.BudgetBytes
	} else {
		winBudgetBytes = proxyPkg.ResolveMockMemoryBudget(a.logger).BudgetBytes
	}
	ws, hasWinSetter := a.Proxy.(unfilteredWindowSetter)
	useExactStageWindow := exactUnfilteredSubset &&
		hasWinSetter &&
		unfDisk != nil &&
		len(residentUnfiltered) == 0 &&
		len(promotedToSession) == 0 &&
		!proxyPkg.MockWindowDisabled() &&
		len(alsoLoad) > unfilteredResidentLimit &&
		unfDisk.EstimatedDecodedBytes() > exactStageUnfilteredWindowBudgetBytes
	if useExactStageWindow && winBudgetBytes > exactStageUnfilteredWindowBudgetBytes {
		winBudgetBytes = exactStageUnfilteredWindowBudgetBytes
	}
	usePass2Window := useExactStageWindow || (hasWinSetter &&
		!exactUnfilteredSubset &&
		params.UseMappingBased &&
		unfDisk != nil &&
		len(residentUnfiltered) == 0 &&
		len(promotedToSession) == 0 &&
		!proxyPkg.MockWindowDisabled() &&
		unfDisk.EstimatedDecodedBytes() > winBudgetBytes)

	retainUnfiltered := false
	retainMappingUnfiltered := false
	var unfilteredMocks []*models.Mock
	var stagedSnap stagedUnfilteredState

	if usePass2Window {
		var windowPinnedNames []string
		if useExactStageWindow {
			var pinErr error
			windowPinnedNames, pinErr = exactStageWindowPinnedNames(unfDisk, params, exactPinnedNames)
			if pinErr != nil {
				utils.LogError(a.logger, pinErr, "failed to collect exact-stage pinned unfiltered mock names")
				return nil, nil, stageRetainPlan{}, pinErr
			}
		}
		unfLoadGen := unfDisk.LoadGen()
		win := a.getPass2Window(storageID, keptGen, unfLoadGen, winBudgetBytes, useExactStageWindow)
		if win == nil {
			var wErr error
			win, wErr = proxyPkg.NewUnfilteredWindow(unfDisk, winBudgetBytes, nil, a.logger)
			if wErr != nil {
				utils.LogError(a.logger, wErr, "failed to initialize Pass-2 unfiltered mock window")
				return nil, nil, stageRetainPlan{}, wErr
			}
			win.SetReplaced(replaced)
			win.SetTimestampStrict(agentStrict)
			if useExactStageWindow {
				win.SetPinnedNames(windowPinnedNames)
			} else {
				win.SetPinnedNames(nil)
			}
			if err := ws.SetUnfilteredWindow(win); err != nil {
				utils.LogError(a.logger, err, "failed to install Pass-2 unfiltered mock window on proxy")
				return nil, nil, stageRetainPlan{}, err
			}
			a.setPass2Window(storageID, keptGen, unfLoadGen, winBudgetBytes, useExactStageWindow, win)
		} else {
			win.SetReplaced(replaced)
			win.SetTimestampStrict(agentStrict)
			if useExactStageWindow {
				win.SetPinnedNames(windowPinnedNames)
			} else {
				win.SetPinnedNames(nil)
			}
		}
		if !params.AfterTime.Equal(models.BaseTime) {
			retainUnfiltered = true
			_, hasMappingProxy := a.Proxy.(coreAgent.MappingUnfilteredRetainingWindowedProxy)
			retainMappingUnfiltered = mapped && hasMappingProxy
		}
	} else {
		a.clearPass2WindowIfSet()

		if len(replaced) > 0 && storage.metrics != nil {
			storage.metrics.recordFallbackReplaced()
		}
		if mapped {
			if allowRetainMappingUnf && !params.AfterTime.Equal(models.BaseTime) &&
				len(promotedToSession) == 0 && len(replaced) == 0 &&
				a.matchesStagedUnfiltered(storageID, keptGen, true, unfSensitive, unfModeSensitive) {
				retainUnfiltered = true
				retainMappingUnfiltered = true
			} else if unfModeSensitive && allowRetainMappingUnf && !params.AfterTime.Equal(models.BaseTime) &&
				len(promotedToSession) == 0 && len(replaced) == 0 && storage.metrics != nil &&
				!a.matchesStagedUnfiltered(storageID, keptGen, true, unfSensitive, unfModeSensitive) {
				storage.metrics.recordFallbackUnfSensitive()
			}
		} else {
			retainUnfiltered = allowRetainUnf && !unfSensitive &&
				len(promotedToSession) == 0 && len(replaced) == 0 &&
				a.matchesStagedUnfiltered(storageID, keptGen, false, unfSensitive, unfModeSensitive)
		}

		if !retainUnfiltered {
			originalUnfiltered := residentUnfiltered
			unfOwned := false
			if unfDisk != nil {
				var loadedUnf []*models.Mock
				var loadErr error
				reusedSnapshot := false
				if exactUnfilteredSubset {
					loadedUnf, loadErr = a.loadExactStageUnfiltered(unfDisk, residentUnfiltered, params, alsoLoad)
				} else if !proxyPkg.MockWindowDisabled() && len(replaced) == 0 && len(promotedToSession) == 0 {
					loadedUnf, loadErr = storage.loadUnfilteredSnapshot(keptGen, unfDisk)
					reusedSnapshot = loadErr == nil
				} else {
					loadedUnf, loadErr = unfDisk.LoadAll()
				}
				if loadErr != nil {
					utils.LogError(a.logger, loadErr, "failed to load unfiltered mocks from the agent's on-disk store")
					return nil, nil, stageRetainPlan{}, loadErr
				}
				if len(residentUnfiltered) == 0 {
					originalUnfiltered = loadedUnf
					// Only take ownership when freshly decoded; cached snapshots
					// MUST stay immutable (unfOwned=false) so per-test IsFiltered,
					// consume, and HydrateResponse mutations never leak across tests.
					unfOwned = !reusedSnapshot
				} else {
					originalUnfiltered = dedupByName(residentUnfiltered, loadedUnf)
				}
			}

			a.logger.Debug("Original mocks before filtering",
				zap.Int("originalFiltered", len(originalFiltered)),
				zap.Int("originalUnfiltered", len(originalUnfiltered)))

			if mapped {
				unfilteredMocks = pkg.FilterConfigMocksMappingNoDeepCopy(ctx, a.logger, originalUnfiltered, params.MockMapping, unfOwned)
			} else {
				unfilteredMocks = pkg.FilterConfigMocksTierAwareNoDeepCopy(ctx, a.logger, originalUnfiltered, params.AfterTime, params.BeforeTime, agentStrict, firstWindowStart, unfOwned)
				if len(promotedToSession) > 0 {
					unfilteredMocks = append(unfilteredMocks, promotedToSession...)
					a.logger.Debug("lax-promoted per-test mocks into session pool for cross-test reuse",
						zap.Int("count", len(promotedToSession)))
				}
			}

			// Count IsFiltered distribution for debugging
			var filteredCount, unfilteredCount int
			for _, m := range unfilteredMocks {
				if m.TestModeInfo.IsFiltered {
					filteredCount++
				} else {
					unfilteredCount++
				}
			}
			a.logger.Debug("After filtering",
				zap.Int("filteredMocks", len(filteredMocks)),
				zap.Int("unfilteredMocks", len(unfilteredMocks)),
				zap.Int("unfilteredWithIsFilteredTrue", filteredCount),
				zap.Int("unfilteredWithIsFilteredFalse", unfilteredCount))

			if len(replaced) > 0 {
				unfilteredMocks = models.WithoutReplaced(unfilteredMocks, replaced)
			}
			if !exactUnfilteredSubset && len(promotedToSession) == 0 && len(replaced) == 0 &&
				!params.AfterTime.IsZero() && !params.BeforeTime.IsZero() {
				if mapped {
					if !proxyPkg.MockWindowDisabled() {
						stagedSnap = stagedUnfilteredState{
							valid:           true,
							storageID:       storageID,
							keptGen:         keptGen,
							windowSensitive: unfSensitive,
							modeSensitive:   unfModeSensitive,
							mapped:          true,
						}
					}
				} else if !unfSensitive {
					stagedSnap = stagedUnfilteredState{
						valid:           true,
						storageID:       storageID,
						keptGen:         keptGen,
						windowSensitive: false,
						modeSensitive:   unfModeSensitive,
						mapped:          false,
					}
				}
			}
		}
	}

	var stagedStartupSnap stagedStartupState
	if !retainStartup && disk != nil && perTestLoadMode(params) == loadModeStrictWindow && len(replaced) == 0 {
		if cutoff, ok := stagingStartupCutoff(params); ok {
			stagedStartupSnap = stagedStartupState{
				valid:            true,
				storageID:        storageID,
				keptGen:          keptGen,
				diskLoadGen:      disk.LoadGen(),
				firstWindowStart: cutoff,
				consumedRewinds:  params.ConsumedRewinds,
			}
		} else if !firstWindowStart.IsZero() && !params.AfterTime.IsZero() && !params.BeforeTime.IsZero() {
			effectiveCut := firstWindowStart
			if params.AfterTime.Before(effectiveCut) {
				effectiveCut = params.AfterTime
			}
			stagedStartupSnap = stagedStartupState{
				valid:            true,
				storageID:        storageID,
				keptGen:          keptGen,
				diskLoadGen:      disk.LoadGen(),
				firstWindowStart: effectiveCut,
				consumedRewinds:  params.ConsumedRewinds,
			}
		}
	}

	// The carry-over lookahead bypasses the filter on purpose: on a windowed
	// proxy the filter runs lax and would make these session mocks, reachable in
	// every window and never consumed out of the manager's carry-over tier.
	// They are per-test mocks outside this window, which is exactly what
	// SetMocksWithWindow files into that tier. filterOutDeleted below still
	// drops the ones already consumed.
	filteredMocks = appendCarryOver(filteredMocks, carryOver)

	// Filter out deleted mocks if totalConsumedMocks is provided
	if params.AgentOwnsConsumed {
		if reader, ok := a.Proxy.(coreAgent.ConsumedStateReader); ok {
			filteredMocks = a.filterOutDeleted(filteredMocks, reader.GetPersistentConsumed())
		} else if params.TotalConsumedMocks != nil {
			a.logger.Warn("AgentOwnsConsumed set but proxy has no ConsumedStateReader; falling back to client-sent TotalConsumedMocks")
			filteredMocks = a.filterOutDeleted(filteredMocks, params.TotalConsumedMocks)
		}
	} else if params.TotalConsumedMocks != nil {
		filteredMocks = a.filterOutDeleted(filteredMocks, params.TotalConsumedMocks)
	}

	return filteredMocks, unfilteredMocks, stageRetainPlan{
		retainUnfiltered:        retainUnfiltered,
		retainMappingUnfiltered: retainMappingUnfiltered,
		retainStartup:           retainStartup,
		stagedUnf:               stagedSnap,
		stagedStartup:           stagedStartupSnap,
	}, nil
}

// ServedMocks reports the mocks served so far this session, keyed by mock name.
//
// It reads the proxy's never-drained persistent consumption map, NOT
// GetConsumedMocks: that one drains, so polling it mid-run would steal entries
// from the end-of-run outcome report and silently shrink both the consumed
// summary and the --strict verdict.
//
// Returns an empty map (not an error) when the proxy cannot expose the map, for
// the same reason ConsumedStateReader is an optional extension — a third-party
// Proxy without it must keep working, and a caller polling for progress should
// degrade to "nothing to show" rather than fail the run.
func (a *Agent) ServedMocks(_ context.Context) (map[string]models.MockState, error) {
	reader, ok := a.Proxy.(coreAgent.ConsumedStateReader)
	if !ok {
		a.logger.Debug("proxy has no ConsumedStateReader; no served-mock state to report")
		return map[string]models.MockState{}, nil
	}
	return reader.GetPersistentConsumed(), nil
}

// LearnedElsewhere reports what record's full round's learn step taught
// recordings from calls made in other windows than theirs, for learning only
// (coreAgent.LearnedElsewhereReader). None of it is consumption. Empty when
// the proxy cannot say: it then learned none.
func (a *Agent) LearnedElsewhere(_ context.Context) ([]models.MockState, error) {
	reader, ok := a.Proxy.(coreAgent.LearnedElsewhereReader)
	if !ok {
		return nil, nil
	}
	return reader.LearnedElsewhere(), nil
}

// ReadsConsumedForPerTestOnly reports whether svc, the service the route
// serves, reads the consumed history the way this one does: only in
// filterOutDeleted, over the per-test mocks it stages, which all come from the
// filtered half of StoreMocks. The route then advertises it to the client in
// models.ConsumedScopeHeader, so the client can stop sending the entries of
// every other mock it served.
//
// It is true only when svc is this agent itself. A service that embeds *Agent
// inherits this method but may override UpdateMockParams to read the history
// differently, so it does not inherit the answer, and its clients keep
// sending the whole history.
func (a *Agent) ReadsConsumedForPerTestOnly(svc Service) bool {
	s, ok := svc.(*Agent)
	return ok && s == a
}

// filterOutDeleted filters out deleted mocks based on totalConsumedMocks.
//
// A surviving mock whose recorded consumption state differs is returned as a
// copy carrying that state; the input is never written. The filters hand it
// fresh copies, but with no test window they pass the stored mocks through, and
// a stored mock staged by an earlier call is in the proxy's pools, where
// matchers read it concurrently.
func (a *Agent) filterOutDeleted(mocks []*models.Mock, totalConsumedMocks map[string]models.MockState) []*models.Mock {
	filtered := make([]*models.Mock, 0, len(mocks))
	for _, m := range mocks {
		// treat empty/missing names as never consumed
		if m == nil || m.Name == "" {
			filtered = append(filtered, m)
			continue
		}
		// we are picking mocks that are not consumed till now (not present in map),
		// and, mocks that are updated.
		if k, ok := totalConsumedMocks[m.Name]; !ok || k.Usage != models.Deleted {
			if ok && (m.TestModeInfo.IsFiltered != k.IsFiltered || m.TestModeInfo.SortOrder != k.SortOrder) {
				m = m.ShallowCopy()
				m.TestModeInfo.IsFiltered = k.IsFiltered
				m.TestModeInfo.SortOrder = k.SortOrder
			}
			filtered = append(filtered, m)
		}
	}
	return filtered
}
