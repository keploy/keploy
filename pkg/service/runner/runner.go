package integration

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"go.keploy.io/server/v3/config"
	keployPkg "go.keploy.io/server/v3/pkg"
	httpMatcher "go.keploy.io/server/v3/pkg/matcher/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
)

// Runner implements Service with all mock-loading and test execution inline.
type Runner struct {
	logger          *zap.Logger
	testCaseDB      TestCaseDB
	instrumentation Instrumentation
	mockDB          MockDB
	mappingDB       MappingDB
	config          *config.Config
	globalNoise     models.GlobalNoise

	// Per-test-set setup is cached so MockOutgoing / GetMocks / StoreMocks
	// run once per TestSetID instead of once per step. Mirrors replay.go's
	// RunTestSet layout — load the full mock pool for the set, then issue
	// per-test UpdateMockParams as each step runs. Stateful-protocol
	// matchers (PostgresV2 / MySQL) key off per-connID sortOrder across
	// tests in a set; replacing the pool between steps invalidates that
	// progression and produces spurious mock-miss errors on reused
	// connections (HikariCP, pgBouncer).
	setupMu    sync.Mutex
	currentSet *testSetSetup
}

// testSetSetup holds the cached per-test-set state so repeated RunTest
// calls for the same TestSetID skip the heavy setup path.
//
// mockKindByName is built from the loaded mock pool so mismatch
// reporting can filter DNS entries — DNS resolution order is
// non-deterministic and MockEntry.Kind on mappings is frequently empty,
// so replay.go:1499-1510 uses the same name→Kind fallback.
//
// useMappingBased mirrors replay's determineMockingStrategy output
// (replay.go:3443) so the DisableMapping config flag is honoured
// instead of being hardcoded to true.
//
// totalConsumed accumulates across every step in the set. It is sent
// on each UpdateMockParams as TotalConsumedMocks so stateful matchers
// (PostgresV2 / MySQL / Mongo v2) can see which mocks earlier steps
// already consumed — replay.go maintains the equivalent local map
// inside RunTestSet.
type testSetSetup struct {
	id       string
	mappings map[string][]models.MockEntry
	// startupMockNames is the test-set's boot traffic, merged into every test's
	// expected-name list by expectedMocksForTest. Constant for the whole set.
	startupMockNames []string
	// workerMockNames is the set's session-served worker scope (worker-rule:
	// and curation-background), excluded from per-test MockMismatch reporting
	// without bloating every test's MockMapping (O(T*C)).
	workerMockNames map[string]struct{}
	mockKindByName  map[string]models.Kind
	useMappingBased bool
	cleanup         func()

	consumedMu    sync.Mutex
	totalConsumed map[string]models.MockState
	// perTestRegion names the per-test mocks the set handed the agent, the
	// only ones whose consumed entries an agent that says so reads
	// (keployPkg.ConsumedForAgent).
	perTestRegion map[string]struct{}
}

func (s *testSetSetup) mergeConsumed(mocks []models.MockState) {
	if len(mocks) == 0 {
		return
	}
	s.consumedMu.Lock()
	defer s.consumedMu.Unlock()
	for _, m := range mocks {
		s.totalConsumed[m.Name] = m
	}
}

// snapshotConsumed returns the consumed history to send to the agent: only the
// entries of the set's per-test mocks when perTestOnly (the agent has said it
// reads no others), all of them otherwise.
func (s *testSetSetup) snapshotConsumed(perTestOnly bool) map[string]models.MockState {
	s.consumedMu.Lock()
	defer s.consumedMu.Unlock()
	if perTestOnly && s.perTestRegion != nil {
		return keployPkg.ConsumedForAgent(s.totalConsumed, s.perTestRegion)
	}
	out := make(map[string]models.MockState, len(s.totalConsumed))
	for k, v := range s.totalConsumed {
		out[k] = v
	}
	return out
}

// NewRunner creates a Runner with all dependencies.
func New(
	logger *zap.Logger,
	testCaseDB TestCaseDB,
	instrumentation Instrumentation,
	mockDB MockDB,
	mappingDB MappingDB,
	cfg *config.Config,
	globalNoise models.GlobalNoise,
) Service {
	if cfg != nil {
		httpMatcher.WarnEndpointNoiseProblems(logger, cfg.Test.GlobalNoise.Endpoints)
	}
	return &Runner{
		logger:          logger,
		testCaseDB:      testCaseDB,
		instrumentation: instrumentation,
		mockDB:          mockDB,
		mappingDB:       mappingDB,
		config:          cfg,
		globalNoise:     globalNoise,
	}
}

// Close tears down the current test-set's instrumentation state
// (NotifyGracefulShutdown + MockOutgoing errgroup). Callers that hold a
// Runner across multiple test-sets should invoke this when the session
// ends so the final set's resources are released; transitions between
// test-sets during normal operation call the same teardown internally.
func (r *Runner) Close() error {
	r.setupMu.Lock()
	defer r.setupMu.Unlock()
	if r.currentSet != nil && r.currentSet.cleanup != nil {
		r.currentSet.cleanup()
	}
	r.currentSet = nil
	return nil
}

func (r *Runner) RunTest(ctx context.Context, opts RunTestOpts) *TestResult {

	if opts.TestSetID == "" {
		return &TestResult{Passed: false, Error: "TestSetID is required"}
	}

	if opts.TestStepID == "" {
		return &TestResult{Passed: false, Error: "TestStepID is required"}
	}

	if opts.ServiceURL == "" {
		return &TestResult{Passed: false, Error: "ServiceURL is required"}
	}

	// 1. Fetch the recorded test case.
	tc, err := r.loadTestCase(ctx, opts.TestSetID, opts.TestStepID)
	if err != nil {
		return &TestResult{Passed: false, Error: fmt.Sprintf("failed to load test case: %v", err)}
	}

	// 2. Set up the test-set (idempotent per TestSetID — runs MockOutgoing,
	//    GetMocks, StoreMocks once per set, then caches).
	setup, err := r.ensureTestSetLoaded(ctx, opts.TestSetID, tc.HTTPReq.Timestamp)
	if err != nil {
		r.logger.Error("failed to load mocks; verify the recorded mocks exist and the mock store is accessible, then rerun the test",
			zap.String("testCase", tc.Name),
			zap.String("testSetID", opts.TestSetID),
			zap.Error(err),
		)
		return &TestResult{Passed: false, Error: fmt.Sprintf("failed to load mocks for test case %q: %v", tc.Name, err), Noise: tc.Noise}
	}

	// 3. Wait for app. Do this before per-test filter params so the
	//    agent's initial wide-window UpdateMockParams (set in setup)
	//    remains active for any startup-init traffic the app emits
	//    before this step's narrower window kicks in. Matches replay's
	//    ordering where the initial broad UpdateMockParams precedes
	//    the first per-test one (replay.go:1047 / 1156 → 1433). A caller
	//    that started the app gives its end (opts.AppEnded): the wait then
	//    has no budget and ends on the app's answer or its end.
	if err := waitForApp(ctx, opts.ServiceURL, appWaitBudget, opts.AppEnded, r.logger); err != nil {
		return &TestResult{Passed: false, Error: fmt.Sprintf("app not reachable: %v", err), Noise: tc.Noise}
	}

	// 4. Apply this step's per-test filter parameters. TotalConsumedMocks
	//    carries the cumulative consumption from earlier steps so
	//    stateful-protocol matchers can advance sortOrder correctly.
	expectedMocks := expectedMocksForTest(setup, tc.Name)
	if err := r.sendPerTestParams(ctx, setup, expectedMocks, tc.HTTPReq.Timestamp, tc.HTTPResp.Timestamp); err != nil {
		return &TestResult{Passed: false, Error: fmt.Sprintf("failed to apply per-test filter params: %v", err), Noise: tc.Noise}
	}

	// 5. Global noise.
	noise := r.globalNoise
	if r.config != nil {
		noise = httpMatcher.AddEndpointNoise(noise, r.config.Test.GlobalNoise.Endpoints, tc)
	}

	// 6. Execute: rewrite URL, fire HTTP request, compare response.
	passed, respCompare, execErr := r.executeAndCompare(ctx, tc, opts.ServiceURL, noise)
	if execErr != nil {
		return &TestResult{Passed: false, Error: fmt.Sprintf("test execution failed: %v", execErr), Noise: tc.Noise}
	}

	// 7. Capture this step's consumed mocks — used both for mismatch
	//    reporting and merged into the set-level totalConsumed that's
	//    sent on subsequent UpdateMockParams (replay.go:1470-1486).
	consumed, consumedErr := r.instrumentation.GetConsumedMocks(ctx)
	if consumedErr != nil {
		r.logger.Debug("failed to get consumed mocks", zap.Error(consumedErr))
	}
	setup.mergeConsumed(consumed)

	// 8. Check mock mismatches (DNS-filtered — DNS resolution order is
	//    non-deterministic, so it would produce spurious diffs). The
	//    mismatch report carries kind for every entry so downstream
	//    consumers never fall back to name-substring heuristics.
	mismatch := r.checkMockMismatches(setup, expectedEntriesForTest(setup, tc.Name), consumed)

	diffJSON, err := json.Marshal(respCompare)
	if err != nil {
		return &TestResult{
			Passed:         false,
			Error:          fmt.Sprintf("failed to serialize response diff: %v", err),
			Diff:           fmt.Sprintf("%+v", respCompare),
			MockMismatches: mismatch,
			Noise:          tc.Noise,
		}
	}

	return &TestResult{
		Passed:         passed,
		Diff:           string(diffJSON),
		MockMismatches: mismatch,
		Noise:          tc.Noise,
	}
}

// --- internal implementation ---

func (r *Runner) executeAndCompare(ctx context.Context, tc *models.TestCase, serviceURL string, noise models.GlobalNoise) (bool, models.RespCompare, error) {
	tcCopy := *tc

	orig, err := url.Parse(tc.HTTPReq.URL)
	if err != nil {
		return false, models.RespCompare{}, fmt.Errorf("invalid original URL: %w", err)
	}
	svc, err := url.Parse(serviceURL)
	if err != nil {
		return false, models.RespCompare{}, fmt.Errorf("invalid service URL: %w", err)
	}
	orig.Scheme = svc.Scheme
	orig.Host = svc.Host
	httpReq := tc.HTTPReq
	httpReq.URL = orig.String()
	tcCopy.HTTPReq = httpReq

	// Sent as written: one test case run alone has no test set's template
	// values, which belong to a replay of the whole set (pkg/templates). The
	// files kept beside the test case are read from its testdb's directory,
	// not the process's working directory.
	actual, err := keployPkg.SimulateHTTP(ctx, &tcCopy, "", r.logger, keployPkg.SimulationConfig{KeployPath: r.testCaseDB.Root()})
	if err != nil {
		return false, models.RespCompare{}, err
	}

	actualTC := *tc
	actualTC.HTTPResp = *actual

	passed, diff := httpMatcher.CompareHTTPResp(tc, &actualTC, noise, false, r.logger)
	return passed, diff, nil
}

func (r *Runner) loadTestCase(ctx context.Context, testSetID, testCaseName string) (*models.TestCase, error) {
	if r.testCaseDB == nil {
		return nil, fmt.Errorf("testCaseDB not configured")
	}
	return r.testCaseDB.GetTestCase(ctx, testSetID, testCaseName)
}

// ensureTestSetLoaded is idempotent per TestSetID. It primes the agent
// with the full mock pool for the set — MockOutgoing, GetFiltered/
// UnFilteredMocks, StoreMocks, MakeAgentReadyForDockerCompose — once,
// then caches the setup. Subsequent calls for the same TestSetID are
// a noop. A new TestSetID tears down the previous set before re-running
// the setup.
//
// The "once per set, not per step" design mirrors replay.go:RunTestSet
// (pkg/service/replay/replay.go:960-1055). Stateful-protocol matchers
// track per-connID sortOrder across tests in a set; replacing the pool
// between steps invalidates that progression and starves reused
// connections (HikariCP, pgBouncer) of their matching per-test mocks.
func (r *Runner) ensureTestSetLoaded(ctx context.Context, testSetID string, backdate time.Time) (*testSetSetup, error) {
	if r.instrumentation == nil && r.mockDB == nil {
		return nil, fmt.Errorf("mock loading requires instrumentation and mockDB; initialize both dependencies before running integration tests with mocks")
	}
	if r.instrumentation == nil {
		return nil, fmt.Errorf("mock loading requires instrumentation; initialize the instrumentation dependency before running integration tests with mocks")
	}
	if r.mockDB == nil {
		return nil, fmt.Errorf("mock loading requires mockDB; initialize the mock database dependency before running integration tests with mocks")
	}

	r.setupMu.Lock()
	defer r.setupMu.Unlock()

	if r.currentSet != nil && r.currentSet.id == testSetID {
		return r.currentSet, nil
	}

	if r.currentSet != nil && r.currentSet.cleanup != nil {
		r.currentSet.cleanup()
	}
	r.currentSet = nil

	setup, err := r.setupTestSet(ctx, testSetID, backdate)
	if err != nil {
		return nil, err
	}
	r.currentSet = setup
	return setup, nil
}

// setupTestSet runs the one-shot per-set work: errgroup-wrapped
// MockOutgoing + disk-level GetMocks + StoreMocks. Returns the setup
// record with a cleanup closure the caller stores on r.currentSet.
func (r *Runner) setupTestSet(parentCtx context.Context, testSetID string, backdate time.Time) (*testSetSetup, error) {
	g, gCtx := errgroup.WithContext(parentCtx)
	gCtx, cancel := context.WithCancel(context.WithValue(gCtx, models.ErrGroupKey, g))

	cleanupOnce := sync.Once{}
	cleanup := func() {
		cleanupOnce.Do(func() {
			if err := r.instrumentation.NotifyGracefulShutdown(context.Background()); err != nil {
				r.logger.Debug("failed to notify agent of graceful shutdown", zap.Error(err))
			}
			cancel()
			if err := g.Wait(); err != nil {
				r.logger.Error("mock teardown failed; check agent shutdown and cleanup logs to identify the failing teardown step",
					zap.Error(err),
					zap.String("testSetID", testSetID),
				)
			}
		})
	}
	// Until the setup succeeds, abort via cleanup on error.
	success := false
	defer func() {
		if !success {
			cleanup()
		}
	}()

	if r.config != nil {
		setupOpts := models.SetupOptions{
			Container:   r.config.ContainerName,
			CommandType: r.config.CommandType,
			DockerDelay: r.config.BuildDelay,
			BuildDelay:  r.config.BuildDelay,
			Mode:        models.MODE_TEST,

			// The same real-egress opt-ins keploy test hands its agent
			// (replay.go): this agent replays too, so it opens only what the
			// user named, and DNS stays inside the replay without them.
			GlobalPassthrough: r.config.Record.GlobalPassthrough,
			AllowEgress:       r.config.Test.AllowEgress,

			DisableHandshakeHold: r.config.Record.DisableHandshakeHold,
		}
		logger := r.logger
		if logger == nil {
			logger = zap.NewNop()
		}
		if err := keployPkg.RetryAgentSetup(gCtx, logger, func(c context.Context, _ int) error {
			return r.instrumentation.Setup(c, r.config.Command, setupOpts)
		}); err != nil {
			return nil, fmt.Errorf("setup failed: %w", err)
		}
	}

	// Gate every subsequent instrumentation call on the Keploy agent
	// actually being reachable. In sandbox / docker-compose runs the
	// keploy container was created moments ago and its host port forward
	// is still settling — firing MockOutgoing immediately produces a
	// "connect: connection refused" on the agent URL. Mirrors replay's
	// pre-MockOutgoing AgentHealthTicker gate (replay.go:939-952).
	if r.config != nil && r.config.AgentURI() != "" {
		// The gate follows the agent's start, as the record and replay gates
		// do, not a clock: it lasts while the start makes progress (and while
		// the engine has not run the agent's container yet), and ends once the
		// start fails or stops making progress (keployPkg.WatchAgentStart). On
		// a saturated CI daemon the agent container can take well over a
		// minute just to start; a fixed budget gave up on such a start, and
		// waited out the whole of it for one that had stopped.
		agentCtx, cancel := context.WithCancel(gCtx)
		agentReadyCh := make(chan bool, 1)
		go keployPkg.AgentHealthTicker(agentCtx, r.logger, r.config.AgentURI, agentReadyCh)
		agentStart := r.instrumentation.WatchAgentStart(agentCtx)
		select {
		case <-gCtx.Done():
			cancel()
			return nil, gCtx.Err()
		case err := <-agentStart:
			cancel()
			if gCtx.Err() != nil {
				return nil, gCtx.Err()
			}
			return nil, fmt.Errorf("keploy-agent at %s did not come up; check the agent container logs and ensure its host port is reachable: %w", keployPkg.ShownAgentURI(r.config.AgentURI()), err)
		case ready, ok := <-agentReadyCh:
			if !ok || !ready {
				cancel()
				return nil, gCtx.Err()
			}
		}
		cancel()
	}

	outOpts := models.OutgoingOptions{
		Mocking:  true,
		Backdate: backdate,
	}
	if r.config != nil {
		outOpts.RedisDrawn = r.config.Redis.DrawnKeys()
		outOpts.KeepAppAlive = r.config.Test.KeepAppAlive
		outOpts.Rules = r.config.BypassRules
		outOpts.MongoPassword = r.config.Test.MongoPassword
		outOpts.SQLDelay = time.Duration(r.config.Test.Delay) * time.Second
		outOpts.DisableAutoHeaderNoise = r.config.Test.DisableAutoHeaderNoise
		outOpts.MockNoiseDetection = r.config.Test.NoiseDetection()
		outOpts.MockNoiseStrict = r.config.Test.NoiseStrict()
		outOpts.DisableStatefulMocks = r.config.Test.DisableStatefulMocks
		outOpts.DisableMockCorrelation = r.config.Test.DisableMockCorrelation
		outOpts.MysqlPorts = r.config.MysqlPorts
		outOpts.DisableMysqlAutoDetect = r.config.DisableMysqlAutoDetect
		outOpts.DisableMysqlEndpointDrift = r.config.DisableMysqlEndpointDrift
		outOpts.DisablePgTimeSliceCohort = r.config.DisablePgTimeSliceCohort
		outOpts.PassThroughPorts = r.config.Record.PassThroughPorts
		outOpts.PassThroughHosts = r.config.Record.PassThroughHosts
		// Validate modes at load: NormalizeMode fails an unknown/typo'd mode CLOSED
		// (to "off" = no passthrough), which means a mistyped rule silently
		// suppresses the telemetry protection it meant to configure. Warn loudly so
		// the typo is visible instead of only surfacing as unexpected replay.
		for _, rule := range append(append([]models.PassThroughRule{}, outOpts.PassThroughPorts...), outOpts.PassThroughHosts...) {
			switch rule.Mode {
			case "", models.PassThroughSkip, models.PassThroughRecordOne, models.PassThroughOff:
			default:
				r.logger.Warn("passthrough: unrecognized mode, treated as no-passthrough (endpoint recorded normally); use skip|recordOne|off",
					zap.String("mode", string(rule.Mode)), zap.String("host", rule.Host), zap.Uint32("port", rule.Port))
			}
		}
	}
	// keploy.yml's matching noise, cut to the buckets the agent's mock
	// matchers read, as keploy test cuts it (models.MockMatchingNoise).
	noiseCfg := models.MockMatchingNoise(r.globalNoise)
	if len(noiseCfg) > 0 {
		outOpts.NoiseConfig = noiseCfg
	}
	// A set's session: what the agent recorded consumed of the previous
	// set's pool is not this set's (models.OutgoingOptions.StartsTestSet).
	outOpts.StartsTestSet = true
	if err := r.instrumentation.MockOutgoing(gCtx, outOpts); err != nil {
		return nil, fmt.Errorf("mock-outgoing failed: %w", err)
	}

	mappings, mocksThatHaveMappings, mocksWeNeed, startupMockNames, err := r.loadMappingsForSet(gCtx, testSetID)
	if err != nil {
		return nil, err
	}
	// The mocks the set's worker-mock rules / curated-background marked, served
	// to every step as session mocks (models.ServeWorkerScopeAsSession): added
	// once to the set-load maps (not merged into every test's startupMockNames /
	// MockMapping) so mapping-mode IsFiltered preference holds via
	// IsSessionMapped without O(T*C) MockMapping bloat. Curated entries only
	// promote when IsCuratedReadOnlyMock && !IsMessageDelivery; entries that
	// fail closed stay in filtered and are not added to workerMockSet.
	workerRuleMocks, curatedMocks := r.workerScopeNames(gCtx, testSetID)
	if len(workerRuleMocks)+len(curatedMocks) > 0 {
		if mocksThatHaveMappings == nil {
			mocksThatHaveMappings = make(map[string]bool, len(workerRuleMocks)+len(curatedMocks))
		}
		if mocksWeNeed == nil {
			mocksWeNeed = make(map[string]bool, len(workerRuleMocks)+len(curatedMocks))
		}
		for _, n := range workerRuleMocks {
			mocksThatHaveMappings[n] = true
			mocksWeNeed[n] = true
		}
		for _, n := range curatedMocks {
			mocksThatHaveMappings[n] = true
			mocksWeNeed[n] = true
		}
	}

	// Disk fetch uses the widest window; per-test containment is
	// enforced by the agent via UpdateMockParams at step time.
	filtered, unfiltered, skipped, whole, err := r.loadMocks(gCtx, testSetID, mocksThatHaveMappings, mocksWeNeed)
	if err != nil {
		return nil, err
	}
	filtered, unfiltered = models.ServeWorkerScopeAsSession(filtered, unfiltered, workerRuleMocks, curatedMocks)
	// A per-test read the recording proves stable is served to every step,
	// as keploy test serves it (models.ServeStableReadsAsSession); not under
	// the proven switch, where a step is answered only from what it owns.
	filtered, unfiltered = models.ServeStableReadsAsSession(filtered, unfiltered, whole.AllPerTest, whole.AllSession, r.recordedWindows(gCtx, testSetID))

	var workerMockSet map[string]struct{}
	if len(workerRuleMocks) > 0 || len(curatedMocks) > 0 {
		workerMockSet = make(map[string]struct{}, len(workerRuleMocks)+len(curatedMocks))
		for _, n := range workerRuleMocks {
			workerMockSet[n] = struct{}{}
		}
		if len(curatedMocks) > 0 {
			curatedWant := make(map[string]struct{}, len(curatedMocks))
			for _, n := range curatedMocks {
				curatedWant[n] = struct{}{}
			}
			for _, m := range unfiltered {
				if m != nil && m.TestModeInfo.IsSessionMapped {
					if _, ok := curatedWant[m.Name]; ok {
						workerMockSet[m.Name] = struct{}{}
					}
				}
			}
		}
	}

	// mockKindByName lets the mismatch-reporting path filter DNS
	// entries even when the mapping-entry Kind is empty
	// (replay.go:1499-1510 uses the same name→Kind fallback).
	mockKindByName := make(map[string]models.Kind, len(filtered)+len(unfiltered))
	for _, m := range filtered {
		mockKindByName[m.Name] = m.Kind
	}
	for _, m := range unfiltered {
		mockKindByName[m.Name] = m.Kind
	}
	// A document the decoders skipped is in no pool, but a mapping entry with
	// no kind can still name it; one the assertion leaves out (a connection
	// failure this keploy cannot replay) stays out by name (as in the
	// replayer's RunTestSet).
	for name, kind := range skipped {
		if _, ok := mockKindByName[name]; !ok && models.ExcludedFromDependencyAssertion(kind) {
			mockKindByName[name] = kind
		}
	}

	// What the agent holds: the pools less what this keploy never sends it
	// (models.AgentBound), so what is counted below is what was sent.
	filtered, unfiltered = models.AgentBound(filtered), models.AgentBound(unfiltered)

	// Seed the process-wide sort counter past the highest recorded
	// mock sortOrder so any live-generated mocks during replay don't
	// collide with the recorded mock ordering — replay.go:1128 does
	// the same on the non-compose path.
	keployPkg.InitSortCounter(int64(max(len(filtered), len(unfiltered))))

	if err := r.instrumentation.StoreMocks(gCtx, filtered, unfiltered); err != nil {
		return nil, fmt.Errorf("failed to store mocks: %w", err)
	}

	if err := r.instrumentation.MakeAgentReadyForDockerCompose(gCtx); err != nil {
		if errors.Is(err, provenswitch.ErrAgentSwitch) {
			return nil, err
		}
		r.logger.Debug("failed to mark agent ready", zap.Error(err))
	}

	// useMappingBased mirrors replay's determineMockingStrategy
	// (replay.go:3443). Mapping-based filtering is enabled when
	// mappings exist AND DisableMapping is not set.
	useMappingBased := len(mappings) > 0
	if r.config != nil && r.config.DisableMapping {
		useMappingBased = false
	}

	// Send an initial wide-window UpdateMockParams with empty
	// MockMapping so the agent has a valid filter active for any
	// startup-init traffic (HikariCP pool warm-up, driver handshakes)
	// that lands before the first per-test RunTest narrows the
	// window. Matches replay.go:1047 / 1156.
	initialParams := models.MockFilterParams{
		AfterTime:          models.BaseTime,
		BeforeTime:         time.Now(),
		MockMapping:        []string{},
		UseMappingBased:    useMappingBased,
		TotalConsumedMocks: map[string]models.MockState{},
		StrictMockWindow:   r.strictMockWindow(),
	}
	if err := r.instrumentation.UpdateMockParams(gCtx, initialParams); err != nil {
		return nil, fmt.Errorf("failed to set initial mock filter params: %w", err)
	}

	r.logger.Info("mocks loaded", zap.String("testSetID", testSetID),
		zap.Int("filtered", len(filtered)), zap.Int("unfiltered", len(unfiltered)),
		zap.Bool("useMappingBased", useMappingBased))

	success = true
	return &testSetSetup{
		id:               testSetID,
		mappings:         mappings,
		startupMockNames: startupMockNames,
		workerMockNames:  workerMockSet,
		mockKindByName:   mockKindByName,
		useMappingBased:  useMappingBased,
		totalConsumed:    map[string]models.MockState{},
		perTestRegion:    keployPkg.PerTestRegion(filtered),
		cleanup:          cleanup,
	}, nil
}

// strictMockWindow resolves the strict-window flag. cfg==nil
// (embedders) follows the shipped default of true; the agent-side env
// override KEPLOY_STRICT_MOCK_WINDOW=0 still wins.
func (r *Runner) strictMockWindow() bool {
	if r.config == nil {
		return true
	}
	return r.config.Test.StrictMockWindow
}

// loadMocks returns the test set's per-test and session pools over the widest
// window, from one read of its mock file when the mock store can (see
// keployPkg.TestSetMocksReader), otherwise with one read per pool. A store
// that indexes the file (keployPkg.TestSetMockIndexReader) leaves each mock's
// payload in it: the runner holds a small entry per mock, and StoreMocks reads
// each payload back as it sends the mock to the agent. skipped is the
// documents the store's decoders skipped (models.TestSetMocks.Skipped), nil
// from a store that reads one pool per call.
//
// whole holds the set's per-test and session mocks before the mapping prune
// (models.TestSetMocks.AllPerTest, AllSession), from a store that reads them;
// models.ServeStableReadsAsSession reads its evidence from them.
func (r *Runner) loadMocks(ctx context.Context, testSetID string, mocksThatHaveMappings, mocksWeNeed map[string]bool) (filtered, unfiltered []*models.Mock, skipped map[string]models.Kind, whole models.TestSetMocks, err error) {
	var set models.TestSetMocks
	switch reader := r.mockDB.(type) {
	case keployPkg.TestSetMockIndexReader:
		set, err = reader.IndexTestSetMocks(ctx, testSetID, models.BaseTime, time.Now(), mocksThatHaveMappings, mocksWeNeed)
	case keployPkg.TestSetMocksReader:
		set, err = reader.GetTestSetMocks(ctx, testSetID, models.BaseTime, time.Now(), mocksThatHaveMappings, mocksWeNeed)
	default:
		filtered, unfiltered, skipped, err = r.loadMocksPerPool(ctx, testSetID, mocksThatHaveMappings, mocksWeNeed)
		return filtered, unfiltered, skipped, models.TestSetMocks{}, err
	}
	if err != nil {
		// The pass that failed is the one the per-test pool was read in.
		return nil, nil, nil, models.TestSetMocks{}, fmt.Errorf("failed to get filtered mocks: %w", err)
	}
	return set.Filtered, set.Unfiltered, set.Skipped, models.TestSetMocks{AllPerTest: set.AllPerTest, AllSession: set.AllSession}, nil
}

// recordedWindows is the recorded window of each of testSetID's test cases,
// from a test-case store that reads a set's cases whole; nil from one that
// does not, or on a read error (the evidence then counts connections only).
func (r *Runner) recordedWindows(ctx context.Context, testSetID string) []models.TestWindow {
	reader, ok := r.testCaseDB.(interface {
		GetTestCases(ctx context.Context, testSetID string) ([]*models.TestCase, error)
	})
	if !ok {
		return nil
	}
	tcs, err := reader.GetTestCases(ctx, testSetID)
	if err != nil {
		r.logger.Debug("failed to read the test set's test cases for their recorded windows",
			zap.String("testSetID", testSetID), zap.Error(err))
		return nil
	}
	out := make([]models.TestWindow, 0, len(tcs))
	for _, tc := range tcs {
		if w := models.RecordedWindow(tc); !w.Start.IsZero() {
			out = append(out, w)
		}
	}
	return out
}

// loadMocksPerPool is loadMocks for a store that reads one pool per call.
func (r *Runner) loadMocksPerPool(ctx context.Context, testSetID string, mocksThatHaveMappings, mocksWeNeed map[string]bool) (filtered, unfiltered []*models.Mock, skipped map[string]models.Kind, err error) {
	filtered, err = r.mockDB.GetFilteredMocks(ctx, testSetID, models.BaseTime, time.Now(), mocksThatHaveMappings, mocksWeNeed)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to get filtered mocks: %w", err)
	}
	unfiltered, err = r.mockDB.GetUnFilteredMocks(ctx, testSetID, models.BaseTime, time.Now(), mocksThatHaveMappings, mocksWeNeed)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to get unfiltered mocks: %w", err)
	}
	return filtered, unfiltered, nil, nil
}

// workerRuleNames returns the combined session-served worker mock names
// (user worker-rule entries and curated-background entries).
func (r *Runner) workerRuleNames(ctx context.Context, testSetID string) []string {
	rules, curated := r.workerScopeNames(ctx, testSetID)
	if len(rules) == 0 && len(curated) == 0 {
		return nil
	}
	out := make([]string, 0, len(rules)+len(curated))
	out = append(out, rules...)
	out = append(out, curated...)
	return out
}

// workerScopeNames returns the set's user worker-rule mock names and two-pass
// curated-background mock names separately: none under the proven switch, which
// serves the worker scope on its own rules (the runner always serves through an
// agent, so the switch alone is keploy test's exact serving), none with mapping
// disabled, and none from a store that cannot read the whole mapping or on read
// error (which costs those mocks, not the run).
func (r *Runner) workerScopeNames(ctx context.Context, testSetID string) (workerRule, curated []string) {
	if r.mappingDB == nil || provenswitch.On() || (r.config != nil && r.config.DisableMapping) {
		return nil, nil
	}
	mr, ok := r.mappingDB.(interface {
		GetMapping(ctx context.Context, testSetID string) (*models.Mapping, error)
	})
	if !ok {
		return nil, nil
	}
	m, err := mr.GetMapping(ctx, testSetID)
	if err != nil {
		r.logger.Debug("failed to read the worker mocks from mappings; continuing without them",
			zap.String("testSetID", testSetID), zap.Error(err))
		return nil, nil
	}
	return m.WorkerRuleMockNames(), m.CuratedBackgroundMockNames()
}

// loadMappingsForSet returns the full per-test-case mapping and the
// set-level UNION of expected mocks across every test in the set.
// The UNION is what we pass to GetFilteredMocks / GetUnFilteredMocks
// so the StoreMocks call covers every step — per-step filtering then
// happens via UpdateMockParams.
func (r *Runner) loadMappingsForSet(ctx context.Context, testSetID string) (map[string][]models.MockEntry, map[string]bool, map[string]bool, []string, error) {
	if r.mappingDB == nil {
		return nil, nil, nil, nil, fmt.Errorf("mappingDB not configured; initialize the mapping database dependency to resolve which mocks are needed for test execution")
	}
	testMockMappings, hasMeaningful, err := r.mappingDB.Get(ctx, testSetID)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("failed to get mock mappings for test set %q: %w", testSetID, err)
	}

	// Startup mocks are absent from `tests:` by design, so Get cannot surface
	// them. Read separately; a failure costs the startup names, not the run.
	// Skipped when mapping is disabled, matching replay's early return: the names
	// are only consumed by the mapping-based loader, so reading them would be a
	// wasted file read per test set and a divergence between the two paths.
	var startupNames []string
	if r.config != nil && r.config.DisableMapping {
		return testMockMappings, map[string]bool{}, map[string]bool{}, startupNames, nil
	}
	if startup, serr := r.mappingDB.GetStartup(ctx, testSetID); serr != nil {
		r.logger.Debug("failed to read startup mocks from mappings; continuing without them",
			zap.String("testSetID", testSetID), zap.Error(serr))
	} else {
		startupNames = (&models.Mapping{Startup: startup}).StartupMockNames()
	}
	if !hasMeaningful {
		// No mappings on disk (OSS-shape recordings, e.g. local sandbox
		// replay against keploy/<testSetID>/{mocks.yaml,tests}). Fall
		// back to the "load every mock in the set" path — empty filter
		// maps make GetFilteredMocks/GetUnFilteredMocks include all
		// mocks, and useMappingBased flips to false downstream
		// (runner.go:427), which is the same path the OSS replay code
		// takes when DisableMapping is set. Returning an error here
		// would break every repo-mode sandbox replay that lacks the
		// enterprise-only mappings.yaml.
		return map[string][]models.MockEntry{}, map[string]bool{}, map[string]bool{}, startupNames, nil
	}
	mocksThatHaveMappings := make(map[string]bool)
	mocksWeNeed := make(map[string]bool)
	// Startup names go into BOTH maps. GetFilteredMocks prunes on
	// `isMappedToSpecificTest && !isNeededForCurrentRun`, so a name in only the
	// first map is dropped whenever a subset of tests runs.
	for _, n := range startupNames {
		mocksThatHaveMappings[n] = true
		mocksWeNeed[n] = true
	}
	for _, mocks := range testMockMappings {
		for _, m := range mocks {
			mocksThatHaveMappings[m.Name] = true
			mocksWeNeed[m.Name] = true
		}
	}
	return testMockMappings, mocksThatHaveMappings, mocksWeNeed, startupNames, nil
}

// expectedMocksForTest returns this step's expected mock-name list from
// the cached mapping. Used by sendPerTestParams for the agent's
// MockMapping filter — the agent only needs names. No error case — a
// missing test case name means the step has no mapped mocks, which is
// legal.
func expectedMocksForTest(setup *testSetSetup, testCaseName string) []string {
	if setup == nil {
		return nil
	}
	// Per-test names PLUS the test-set's startup names. sendPerTestParams hands
	// this to the agent as MockFilterParams.MockMapping, which on the
	// mapping-based path is loaded via disk.LoadByNames and nothing else — so
	// omitting startup names leaves the app's boot mocks (handshake, auth, pool
	// warm-up) out of the pool for every test.
	//
	// No local guard on an empty entry list: MergeStartupMockNames returns nil in
	// that case by design, so a test with no per-test mapping keeps an empty
	// MockMapping and the agent's wide-pool fallback rather than being narrowed
	// to the boot mocks alone.
	return models.MergeStartupMockNames(setup.mappings[testCaseName], setup.startupMockNames)
}

// expectedEntriesForTest returns this step's expected mocks as
// {name, kind} pairs for the mismatch report. Kind is sourced from the
// mapping entry when present; otherwise falls back to the name→Kind
// registry built from the loaded pool (mapping entries frequently have
// empty Kind, same issue replay.go:1499-1510 guards against).
func expectedEntriesForTest(setup *testSetSetup, testCaseName string) []MockRef {
	if setup == nil {
		return nil
	}
	entries, ok := setup.mappings[testCaseName]
	if !ok {
		return nil
	}
	out := make([]MockRef, 0, len(entries))
	for _, m := range entries {
		kind := m.Kind
		if kind == "" {
			if k, ok := setup.mockKindByName[m.Name]; ok {
				kind = string(k)
			}
		}
		out = append(out, MockRef{Name: m.Name, Kind: kind})
	}
	return out
}

// sendPerTestParams issues the per-step UpdateMockParams. The window
// [tcReqTime, tcRespTime] is what the agent's strict-window filter
// uses to bucket per-test mocks for this specific step.
// TotalConsumedMocks is a snapshot of everything consumed so far in
// the set so stateful matchers can advance sortOrder correctly across
// steps — replay.go:2440-2447 does the same.
func (r *Runner) sendPerTestParams(ctx context.Context, setup *testSetSetup, expected []string, tcReqTime, tcRespTime time.Time) error {
	params := models.MockFilterParams{
		AfterTime:          tcReqTime,
		BeforeTime:         tcRespTime,
		UseMappingBased:    setup.useMappingBased,
		MockMapping:        expected,
		TotalConsumedMocks: setup.snapshotConsumed(r.agentReadsConsumedPerTestOnly()),
		StrictMockWindow:   r.strictMockWindow(),
	}
	return r.instrumentation.UpdateMockParams(ctx, params)
}

// agentReadsConsumedPerTestOnly reports whether the agent has said it reads the
// consumed history only for the per-test mocks it stages (see
// models.ConsumedScopeHeader); until then the whole history is sent, because
// agents from v3.0.0-beta1 through v3.3.22 also applied it to the session pool.
func (r *Runner) agentReadsConsumedPerTestOnly() bool {
	s, ok := r.instrumentation.(keployPkg.ConsumedScopeReader)
	return ok && s.AgentReadsConsumedPerTestOnly()
}

// checkMockMismatches filters the kinds the per-test dependency comparison
// leaves out (models.ExcludedFromDependencyAssertion: DNS, whose resolution
// order is non-deterministic, and connection failures, which nothing consumes
// at replay yet) from both the expected and consumed sets before reporting,
// as the replayer's RunTestSet does. MockEntry.Kind
// in mappings is frequently empty, so we fall back to the kind registry
// built from the loaded mock pool.
//
// Both lists carry {Name, Kind} so downstream consumers (UI, stored
// reports) don't need to re-derive kind from the name. Kind on consumed
// entries comes from MockState.Kind (what the agent's matcher actually
// classified the mock as); on expected entries it comes from the
// mapping with a fallback to the loaded-pool kind registry for
// mappings that shipped without Kind fields.
func (r *Runner) checkMockMismatches(setup *testSetSetup, expected []MockRef, consumed []models.MockState) *MockMismatch {
	if r.instrumentation == nil {
		return nil
	}
	unasserted := func(name string, kind models.Kind) bool {
		if models.ExcludedFromDependencyAssertion(kind) {
			return true
		}
		if setup != nil {
			if k, ok := setup.mockKindByName[name]; ok && models.ExcludedFromDependencyAssertion(k) {
				return true
			}
		}
		return false
	}

	// Startup mocks are excluded from BOTH sides, for the same reason DNS is:
	// they belong to the test SET, not to any one step, so neither their presence
	// nor their absence in a given step is a mismatch.
	//
	// Excluding rather than adding them to `expected` is deliberate. They are now
	// merged into the names sent to the agent (expectedMocksForTest), so a step
	// that re-handshakes legitimately consumes one — it would otherwise surface
	// as an unexpected consumption. But listing them as EXPECTED would be worse:
	// every step that did not happen to re-consume one would then report it
	// missing.
	isStartup := func(name string) bool {
		if setup == nil {
			return false
		}
		if _, ok := setup.workerMockNames[name]; ok {
			return true
		}
		for _, n := range setup.startupMockNames {
			if n == name {
				return true
			}
		}
		return false
	}

	filteredExpected := make([]MockRef, 0, len(expected))
	for _, e := range expected {
		if unasserted(e.Name, models.Kind(e.Kind)) || isStartup(e.Name) {
			continue
		}
		filteredExpected = append(filteredExpected, e)
	}

	filteredConsumed := make([]MockRef, 0, len(consumed))
	for _, s := range consumed {
		if unasserted(s.Name, s.Kind) || isStartup(s.Name) {
			continue
		}
		filteredConsumed = append(filteredConsumed, MockRef{
			Name: s.Name,
			Kind: string(s.Kind),
		})
	}
	return &MockMismatch{
		ExpectedMocks: filteredExpected,
		ConsumedMocks: filteredConsumed,
	}
}

// appWaitBudget bounds the wait for an app whose caller gave no end of its run
// (RunTestOpts.AppEnded nil). A variable for tests.
var appWaitBudget = 2 * time.Minute

// appProbeTick is how long the wait leaves between two probes the app did not
// answer, and appSayEvery how many unanswered probes pass between the lines an
// unbudgeted wait says it still waits with. appProbeTimeout ends one probe the
// app has not answered in that long (0: none), and the wait probes again.
// Pacing only: none of them is a verdict. Variables for tests.
var (
	appProbeTick    = 2 * time.Second
	appSayEvery     = 30
	appProbeTimeout = 3 * time.Second
)

// answerNeverAccepted reports whether a probe's error says the app answered in
// a way that no later probe, nor the test's own request (it verifies the app's
// certificate as the probe does), can accept: a certificate that fails
// verification (an unknown authority, another host's, an expired one), or
// plain HTTP from an app the ServiceURL names as https. Refused connections
// and other TLS handshake errors (a TLS sidecar can send those while it
// starts) are not ready yet, not this.
func answerNeverAccepted(err error) bool {
	var verifyErr *tls.CertificateVerificationError
	return errors.As(err, &verifyErr) || errors.Is(err, http.ErrSchemeMismatch)
}

// waitForApp blocks until the app at serviceURL responds to an HTTP
// request. Given ended, the end of the app's run (RunTestOpts.AppEnded), it
// has no budget: it also ends when ended closes, with an error that says the
// app stopped before it answered, when ctx ends, or at once on an answer
// the test can never accept (answerNeverAccepted). An app compose holds
// from starting until a slow dependency is healthy is waited for however
// long that takes (enterprise atg-with-mocks pipelines 13105 and 13112: the
// two-minute budget ran out 8 s before compose started the app). With ended
// nil it ends, too, once timeout has elapsed. TCP reachability is no longer
// checked separately — the HTTP probe's underlying dial subsumes it
// and catches the strictly larger set of not-ready conditions (see
// below).
//
// The HTTP probe is what makes this correct for docker-compose
// deployments. `ports: a:b` has dockerd bind the host listener at
// container-create time, so a plain TCP dial succeeds against
// dockerd's port forwarder while the in-container app is still
// booting. Requests that follow get forwarded to a dead inner socket
// and come back ECONNRESET — the exact symptom that broke the
// enterprise sandbox's auto-replay phase on macOS.
//
// Any HTTP status code (200/404/400/405/501/...) counts as ready —
// we're not asserting anything about a specific endpoint, just that
// the app has accepted a connection, routed it, and produced a
// response. Only a transport-level error means it's still coming up.
//
// Native processes (bind-ready == traffic-ready) and Kubernetes
// Services (gated on Pod readiness by the control plane) satisfy
// the HTTP probe trivially. The HTTP probe adds failure modes that
// a TCP dial alone would have missed — client-side request timeout
// (3s per probe), TLS handshake / cert errors, slow header writes —
// and each of those conditions legitimately represents an app that
// isn't yet ready to serve traffic end-to-end, which is the signal
// we want during startup.
func waitForApp(ctx context.Context, serviceURL string, timeout time.Duration, ended <-chan struct{}, logger *zap.Logger) error {
	parsed, err := url.Parse(serviceURL)
	if err != nil || parsed.Host == "" {
		return fmt.Errorf("invalid service URL %q: check the ServiceURL and ensure it includes a valid host", serviceURL)
	}
	// Scheme is validated up front — the HTTP probe below can only dial
	// http/https. An unsupported scheme would make every probe attempt
	// fail at http.NewRequestWithContext time and spin the loop all
	// the way to the timeout with a misleading "timed out" error.
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("invalid service URL %q: scheme must be http or https (got %q)", serviceURL, parsed.Scheme)
	}
	host := parsed.Hostname()
	port := parsed.Port()
	if port == "" {
		if parsed.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	addr := net.JoinHostPort(host, port)

	// Scope the overall waiting deadline up front so every probe
	// attempt — including the very first — is cancelled when the
	// budget runs out. Using the parent ctx for the probe while the
	// outer select watches waitCtx would let a single slow probe run
	// past the budget. A wait given the app's end has no budget: its
	// probes end with ctx alone.
	var (
		waitCtx context.Context
		cancel  context.CancelFunc
	)
	if ended == nil {
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
	} else {
		waitCtx, cancel = context.WithCancel(ctx)
	}
	defer cancel()

	probeClient := &http.Client{
		Timeout: appProbeTimeout,
		// New connection each probe so we're exercising real readiness
		// rather than a cached keep-alive from an earlier attempt.
		Transport: &http.Transport{DisableKeepAlives: true},
		// Don't follow redirects. Our readiness contract is "any HTTP
		// status code = ready": a 301/302 from a warming-up app IS a
		// valid response, but the default http.Client would chase it
		// and potentially error out on the redirect target (TLS failure,
		// unreachable host, redirect loop) — surfacing a false negative.
		// Returning ErrUseLastResponse lets Do() return the raw 3xx.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// Build the probe URL from scheme + host only. `executeAndCompare`
	// later uses only `svc.Scheme` / `svc.Host` from the configured
	// ServiceURL (see runner.go:executeAndCompare), so a user setting
	// ServiceURL = "http://localhost:8080/api/v1" should NOT cause the
	// readiness probe to HEAD /api/v1 — the app's root may respond
	// with 200 while /api/v1 is a 404 that doesn't exist yet, or vice
	// versa. Probing the root gives us the same liveness signal every
	// deployment type (native / k8s / docker-compose) satisfies.
	probeURL := (&url.URL{Scheme: parsed.Scheme, Host: parsed.Host, Path: "/"}).String()

	// probe issues a single HTTP HEAD against probeURL and returns:
	//   nil          — response received (any status code; we care
	//                  about liveness, not correctness).
	//   fatal=true   — deterministic request-construction error; no
	//                  point retrying. Also, for a wait with no budget,
	//                  an answer no later probe can accept (see
	//                  answerNeverAccepted).
	//   fatal=false  — transport error (connect refused, reset, TLS
	//                  handshake fail, etc.); retry on the next tick.
	//
	// HEAD instead of GET: we only care that the handler pipeline is
	// live. HEAD doesn't trigger response-body generation, so it's
	// safer against apps whose `/` has side effects (analytics pings,
	// DB reads, expensive rendering) during startup. Servers that
	// don't implement HEAD for the route will reply 405 Method Not
	// Allowed / 501 Not Implemented — still counts as ready because
	// the connection was accepted and routed.
	//
	// The HTTP client performs its own TCP dial, so an explicit
	// net.DialTimeout before the HEAD would double the number of
	// connections per probe without catching anything the HEAD
	// doesn't already catch. Dropped for that reason.
	probe := func() (fatal bool, err error) {
		req, reqErr := http.NewRequestWithContext(waitCtx, http.MethodHead, probeURL, nil)
		if reqErr != nil {
			return true, reqErr
		}
		resp, httpErr := probeClient.Do(req)
		if httpErr != nil {
			// A wait with no budget would hold the run for as long as the
			// app runs on an answer no later probe can accept: it ends at
			// once instead. A budgeted wait retries it until its budget, as
			// before: a k8s ingress serves a placeholder certificate until
			// its own is loaded.
			if ended != nil && answerNeverAccepted(httpErr) {
				return true, fmt.Errorf("the app answered, but in a way the test's request can never accept: check the ServiceURL (--app-url)'s scheme and the app's certificate: %w", httpErr)
			}
			return false, httpErr
		}
		_ = resp.Body.Close()
		return false, nil
	}

	// Track the most recent probe error so the timeout message can
	// surface the actual failure mode (TLS handshake error, https-vs-
	// http mismatch, connection reset, DNS failure, ...) instead of a
	// generic "timed out" — operators need the last observed error to
	// diagnose why the app never became reachable.
	var lastErr error
	if fatal, err := probe(); err == nil {
		logger.Debug("app is reachable", zap.String("addr", addr))
		return nil
	} else if fatal {
		return fmt.Errorf("failed to probe %s: %w", addr, err)
	} else {
		lastErr = err
	}

	ticker := time.NewTicker(appProbeTick)
	defer ticker.Stop()

	// unanswered counts the probes the app has not answered: an unbudgeted
	// wait says every appSayEvery of them that it still waits, and on what,
	// so a run held by an app that does not come up says why it is held.
	unanswered := 1
	// stopped is the error of a wait whose waitCtx ended, and appEnded that of
	// one whose app's run ended before the app answered.
	stopped := func() error {
		if ctx.Err() != nil {
			// The caller's ctx ended (a signal, the caller's own bound):
			// no budget ran out.
			return fmt.Errorf("stopped waiting for app at %s: %w", addr, ctx.Err())
		}
		if lastErr != nil {
			return fmt.Errorf("timed out waiting for app at %s (last probe error: %v); check that the service is running and the ServiceURL is correct", addr, lastErr)
		}
		return fmt.Errorf("timed out waiting for app at %s; check that the service is running and the ServiceURL is correct", addr)
	}
	appEnded := func() error {
		return fmt.Errorf("the app's run ended before the app at %s answered (last probe error: %v); see the app's output for why it stopped", addr, lastErr)
	}
	for {
		select {
		case <-waitCtx.Done():
			return stopped()
		case <-ended:
			// Never ready when ended is nil (a nil channel never receives).
			return appEnded()
		case <-ticker.C:
			// A tick can be ready with waitCtx or the end (a probe that
			// outlasted the tick leaves one ready), and select picks at
			// random: they win over it, so no probe follows them.
			select {
			case <-waitCtx.Done():
				return stopped()
			case <-ended:
				return appEnded()
			default:
			}
			if fatal, err := probe(); err == nil {
				logger.Debug("app is reachable", zap.String("addr", addr))
				return nil
			} else if fatal {
				return fmt.Errorf("failed to probe %s: %w", addr, err)
			} else {
				lastErr = err
			}
			unanswered++
			if ended != nil && unanswered%appSayEvery == 0 {
				logger.Info("still waiting for the app to answer before running the test; its run has not ended: a compose stack may still be starting the app's dependencies, or the app listens elsewhere than the ServiceURL (--app-url) names",
					zap.String("addr", addr), zap.Int("unansweredProbes", unanswered), zap.NamedError("lastProbeError", lastErr))
			}
		}
	}
}
