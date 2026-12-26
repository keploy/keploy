package replay

import (
	"context"
	"io"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// AppProcessRunner is an Instrumentation that says whether its Run runs the
// application's command as a process of its own and returns when that
// process exits, so that the exit ends the test set's run. Only for one that
// says so does replay wait for the application with no time limit (before
// the first test, and for a refused test request's address, pkg.EndsWithApp):
// the exit is what ends such a wait. An Instrumentation that does not say so
// (an embedder's whose Run only waits for its context to end, with no local
// application to exit) keeps the bounded waits, since nothing but the
// caller's stop would end an unbounded one.
type AppProcessRunner interface {
	RunsAppProcess() bool
}

// runsAppProcess reports whether instrumentation says its Run runs the
// application's process (AppProcessRunner).
func runsAppProcess(instrumentation Instrumentation) bool {
	p, ok := instrumentation.(AppProcessRunner)
	return ok && p.RunsAppProcess()
}

type Instrumentation interface {
	//Setup prepares the environment for the recording
	Setup(ctx context.Context, cmd string, opts models.SetupOptions) error

	MockOutgoing(ctx context.Context, opts models.OutgoingOptions) error
	// GetConsumedMocks to log the names of the mocks that were consumed during the test run of failed test cases
	GetConsumedMocks(ctx context.Context) ([]models.MockState, error)
	// Run is blocking call and will execute until error
	Run(ctx context.Context, opts models.RunOptions) models.AppError
	// GetErrorChannel returns the error channel from the proxy for monitoring proxy errors
	GetErrorChannel() <-chan error
	// GetMockErrors returns mock-not-found errors collected during replay
	GetMockErrors(ctx context.Context) ([]models.UnmatchedCall, error)
	BeforeSimulate(ctx context.Context, timestamp *time.Time, testSetID string, testCaseName string) error
	AfterSimulate(ctx context.Context, tcName string, testSetID string) error
	BeforeTestRun(ctx context.Context, testRunID string) error
	BeforeTestSetCompose(ctx context.Context, testRunID string, testSetID string, firstRun bool) error
	AfterTestRun(ctx context.Context, testRunID string, testSetIDs []string, coverage models.TestCoverage) error
	// New methods for improved mock management
	StoreMocks(ctx context.Context, filtered []*models.Mock, unFiltered []*models.Mock) error
	UpdateMockParams(ctx context.Context, params models.MockFilterParams) error
	// GetMockStats returns the agent's non-draining mock-session snapshot (the
	// loaded count plus consumed/missed totals). The compose setup uses it to
	// verify the agent still holds the stored corpus after the bring-up, before
	// any test fires: a replacement agent reports loaded 0.
	GetMockStats(ctx context.Context) (models.MockStats, error)
	GetRecentAppLogs(ctx context.Context) string
	MakeAgentReadyForDockerCompose(ctx context.Context) error
	// NotifyGracefulShutdown notifies the agent that the application is shutting down gracefully.
	// When this is called, connection errors will be logged as debug instead of error.
	NotifyGracefulShutdown(ctx context.Context) error
	// ComposeDownOnSetupFailure tears down the docker-compose stack (agent + app
	// + dependency containers + project network) when per-test-set setup fails
	// (e.g. agent-readiness timeout), so a retry's `compose up` does not hit a
	// "container name already in use" conflict. No-op for non-compose apps.
	ComposeDownOnSetupFailure(ctx context.Context) error
}

// AppContainerExitReader is an optional Instrumentation extension for an app
// run in docker: it says whether the app's container still runs.
//
// Under docker compose keploy's agent is a service in the app's project, and
// compose stops it the moment the app exits, so an agent that stops answering
// during the bring-up can be one that went with the app rather than one that
// was replaced. ensureAgentHoldsStoredMocks asks this before it says the
// agent was replaced.
type AppContainerExitReader interface {
	// AppContainerExit returns the app's container no longer running --
	// exited, dead, or restarting after an exit -- as an error naming it and
	// how it ended, and nil while it runs or when it cannot tell.
	AppContainerExit(ctx context.Context) error
}

type Service interface {
	Start(ctx context.Context) error
	Instrument(ctx context.Context) (*InstrumentState, error)
	GetNextTestRunID(ctx context.Context) (string, error)
	GetAllTestSetIDs(ctx context.Context) ([]string, error)
	RunTestSet(ctx context.Context, testSetID string, testRunID string, serveTest bool) (models.TestSetStatus, error)
	GetTestSetStatus(ctx context.Context, testRunID string, testSetID string) (models.TestSetStatus, error)
	GetTestCases(ctx context.Context, testID string) ([]*models.TestCase, error)
	GetTestSetConf(ctx context.Context, testSetID string) (*models.TestSet, error)
	RunApplication(ctx context.Context, opts models.RunOptions) models.AppError
	DenoiseTestCases(ctx context.Context, testSetID string, noiseParams []*models.NoiseParams) ([]*models.NoiseParams, error)
	DeleteTests(ctx context.Context, testSetID string, testCaseIDs []string) error
	DeleteTestSet(ctx context.Context, testSetID string) error

	StoreMappings(ctx context.Context, mapping *models.Mapping) error

	// CompareHTTPResp compares HTTP responses and returns match result with detailed diffs
	CompareHTTPResp(tc *models.TestCase, actualResponse *models.HTTPResp, testSetID string, emitFailureLogs bool) (bool, *models.Result)
	// CompareGRPCResp compares gRPC responses and returns match result with detailed diffs
	CompareGRPCResp(tc *models.TestCase, actualResp *models.GrpcResp, testSetID string, emitFailureLogs bool) (bool, *models.Result)
}

type TestDB interface {
	GetAllTestSetIDs(ctx context.Context) ([]string, error)
	GetTestCases(ctx context.Context, testSetID string) ([]*models.TestCase, error)
	UpdateTestCase(ctx context.Context, testCase *models.TestCase, testSetID string, enableLog bool) error
	DeleteTests(ctx context.Context, testSetID string, testCaseIDs []string) error
	DeleteTestSet(ctx context.Context, testSetID string) error
}

// RecordedStartReader is an optional TestDB capability: the request time of the
// earliest test case a test set ever recorded, which can predate every test case
// the set holds now. A zero time means the TestDB does not know it.
//
// A set's startup traffic is what was recorded before its first test, and the
// replayer otherwise takes that test from the test cases it is handed. That is
// wrong when the set's earlier test cases are gone while its mock file is not:
// k8s-proxy's auto-replay deletes a round's test cases from the recording's set
// once they are written back, and keeps adding to the same mock file. The next
// round's first test is then a late one, everything recorded before it counts
// as startup traffic, the agent stages most of the recording, and mock pruning
// exempts every historical mock from deletion.
type RecordedStartReader interface {
	RecordedFirstTestStart(ctx context.Context, testSetID string) (time.Time, error)
}

type MockDB interface {
	GetFilteredMocks(ctx context.Context, testSetID string, afterTime time.Time, beforeTime time.Time, mocksThatHaveMappings map[string]bool, mocksWeNeed map[string]bool) ([]*models.Mock, error)
	GetUnFilteredMocks(ctx context.Context, testSetID string, afterTime time.Time, beforeTime time.Time, mocksThatHaveMappings map[string]bool, mocksWeNeed map[string]bool) ([]*models.Mock, error)
	UpdateMocks(ctx context.Context, testSetID string, mockNames map[string]models.MockState, pruneBefore time.Time, startupCutoffTime time.Time) error
}

type ReportDB interface {
	GetAllTestRunIDs(ctx context.Context) ([]string, error)
	GetTestCaseResults(ctx context.Context, testRunID string, testSetID string) ([]models.TestResult, error)
	GetReport(ctx context.Context, testRunID string, testSetID string) (*models.TestReport, error)
	ClearTestCaseResults(_ context.Context, testRunID string, testSetID string)
	InsertTestCaseResult(ctx context.Context, testRunID string, testSetID string, result *models.TestResult) error // 1
	InsertReport(ctx context.Context, testRunID string, testSetID string, testReport *models.TestReport) error     // 2
	UpdateReport(ctx context.Context, testRunID string, testCoverage any) error
}

// TestCaseResultRanger is an optional ReportDB capability that iterates stored
// TestResult rows for a test set one at a time without materializing the full
// slice in memory.
type TestCaseResultRanger interface {
	RangeTestCaseResults(ctx context.Context, testRunID string, testSetID string, fn func(*models.TestResult) error) error
}

// TestCaseVerdictIDsReader is an optional ReportDB capability that returns the
// failed and passed test case IDs for a test set without reading spilled
// payloads or materializing full TestResult rows.
type TestCaseVerdictIDsReader interface {
	GetTestCaseVerdictIDs(ctx context.Context, testRunID string, testSetID string) (failedIDs []string, passedIDs []string, err error)
}

// TestCaseMustPassVerdictsReader is an optional ReportDB capability that
// returns the post-hook failed, passed, deletable, and unsent test case IDs
// for --must-pass without reading spilled payloads or materializing full
// TestResult rows.
type TestCaseMustPassVerdictsReader interface {
	GetTestCaseMustPassVerdicts(ctx context.Context, testRunID string, testSetID string) (failedIDs []string, passedIDs []string, deletableIDs []string, unsentIDs []string, err error)
}

// TestCaseCallUnmatchedReader is an optional ReportDB capability that reports
// whether any failed test case in a test set carries models.CallUnmatched
// without hydrating spilled payloads.
type TestCaseCallUnmatchedReader interface {
	HasCallUnmatchedFailure(ctx context.Context, testRunID string, testSetID string) (bool, error)
}

// TestCaseVerdictsSyncer is an optional ReportDB capability that updates
// stored row verdicts and lightweight failure metadata in place without
// clearing spilled payloads.
type TestCaseVerdictsSyncer interface {
	SyncTestCaseVerdicts(testRunID string, testSetID string, results []models.TestResult)
}

// TestCaseResultOrderedStager is an optional extension to TestCaseResultStager
// that flushes staged rows in the replay's recorded run order.
type TestCaseResultOrderedStager interface {
	FlushStagedTestCaseResultsInOrder(ctx context.Context, testRunID string, testSetID string, rank map[string]int) error
}

// TestCaseResultStager is an optional ReportDB capability that stages judged
// TestResult rows during the replay loop (sharing the bucket's spill threshold
// and spill file) and commits them in first-seen order without re-hydrating
// spilled bodies.
type TestCaseResultStager interface {
	StageJudgedTestCaseResult(ctx context.Context, testRunID string, testSetID string, result *models.TestResult) error
	TakeStagedTestCaseResult(ctx context.Context, testRunID string, testSetID string, testCaseID string) error
	FlushStagedTestCaseResults(ctx context.Context, testRunID string, testSetID string) error
}

// TestCaseResultShallowReader is an optional ReportDB capability that returns
// stored TestResult metadata rows (with spilled bodies omitted) along with a
// context attacher and release callback so InsertReport can stream each row's
// bodies from disk one at a time.
type TestCaseResultShallowReader interface {
	GetTestCaseResultsShallow(ctx context.Context, testRunID string, testSetID string) (rows []models.TestResult, attach func(context.Context) context.Context, release func(), err error)
}

type TestSetConfig interface {
	Read(ctx context.Context, testSetID string) (*models.TestSet, error)
	// ReadForUpdate reports a config.yaml that did not parse instead of
	// handing back a zero value. Read deliberately swallows that so
	// secret hydration continues; a caller that is about to REPLACE the
	// whole document must not.
	ReadForUpdate(ctx context.Context, testSetID string) (*models.TestSet, error)
	Write(ctx context.Context, testSetID string, testSet *models.TestSet) error
	ReadSecret(ctx context.Context, testSetID string) (map[string]interface{}, error)
}

type Telemetry interface {
	TestSetRun(success int, failure int, testSet string, runStatus string)
	TestRun(success int, failure int, testSets int, mocksConsumed int, runStatus string, metadata map[string]interface{})
	// TestRunAborted records a graceful replay stop that happened before the
	// TestRun summary was emitted (e.g. setup/instrumentation failed before
	// any test set ran), carrying a categorized stop_reason for the funnel.
	TestRunAborted(stopReason string)
	MockTestRun(utilizedMocks int)
}

type TestHooks interface {
	SimulateRequest(ctx context.Context, tc *models.TestCase, testSetID string) (interface{}, error)
	GetConsumedMocks(ctx context.Context) ([]models.MockState, error)
	// GetNoisyTestCaseNames returns test case names that were reclassified as noisy
	// for the provided test set during BeforeTestResult processing.
	GetNoisyTestCaseNames(testSetID string) []string
	BeforeTestRun(ctx context.Context, testRunID string) error
	BeforeTestSetCompose(ctx context.Context, testRunID string, testSetID string, firstRun bool) error
	BeforeTestSetRun(ctx context.Context, testSetID string) error
	BeforeTestSetReplay(ctx context.Context, testSetID string) error
	BeforeTestResult(ctx context.Context, testRunID string, testSetID string, testCaseResults []models.TestResult) error
	AfterTestSetRun(ctx context.Context, testSetID string, status bool) error
	AfterTestRun(ctx context.Context, testRunID string, testSetIDs []string, coverage models.TestCoverage) error // hook executed after running all the test-sets
}

// TestCaseMutator is an optional extension to TestHooks.
// RunTestSet detects it via type assertion; implementations that do not need
// per-test-case mutations can safely omit it without breaking existing code.
type TestCaseMutator interface {
	// BeforeTestCaseRun is invoked once per test case, before SimulateRequest.
	// Implementations may mutate tc in-place (e.g. decrypt protected fields,
	// inject headers). It is called at most once per test case even when
	// RetryPassing is enabled.
	BeforeTestCaseRun(ctx context.Context, tc *models.TestCase, testSetID string) error
}

// OpeningVariablesProvider is an optional extension to TestHooks.
// RunTestSet detects it via type assertion when building a test case's opening
// after BeforeTestCaseRun, and merges any returned VariableBindings into the
// opening's Variables (FilterParams.Variables) under the proven switch,
// keeping existing template bindings intact.
type OpeningVariablesProvider interface {
	OpeningVariables(testSetID, testCaseName string) []models.VariableBinding
}

// OpeningAbsentPropagatedHeadersProvider is an optional extension to TestHooks.
// RunTestSet detects it via type assertion in openingOf (in both non-proven
// and proven modes) and forwards any returned map on
// MockFilterParams.AbsentPropagatedHeaders when opening a test case.
type OpeningAbsentPropagatedHeadersProvider interface {
	AbsentPropagatedHeaders(testSetID string, tc *models.TestCase) map[string]string
}

// AbsentHeaderReason describes the rule and human-readable reason for excusing
// an absent header (carried into TestReport.ExcusedAbsentHeaders).
type AbsentHeaderReason struct {
	Rule   string
	Reason string
}

// OpeningAbsentHeaders is the full per-test absent agent-header excusal bundle
// returned by OpeningAbsentAgentHeadersProvider.
type OpeningAbsentHeaders struct {
	Propagated               map[string]string             // propagated: value-checked against propagated_headers mark
	HopMinted                map[string]string             // hop-minted: value-checked against hop_minted_headers mark
	MintedKeys               []string                      // minted agent keys: key-only (catalog + universal)
	ExcusedAbsentHeaderNames []string                      // per-test absent-name excusals evaluated after Rule 1 and envrewrite
	TolerateAbsentHeaderKeys bool                          // opt-in Pass-1 guarded absent-header-key fallback tier (non-proven only)
	Reasons                  map[string]AbsentHeaderReason // lowercased key -> {Rule, Reason} for report
}

// OpeningAbsentAgentHeadersProvider is an optional extension to TestHooks.
// RunTestSet detects it via type assertion in openingOf (in both non-proven
// and proven modes) ahead of OpeningAbsentPropagatedHeadersProvider and
// forwards Propagated, HopMinted, and MintedKeys on MockFilterParams when
// opening a test case.
type OpeningAbsentAgentHeadersProvider interface {
	AbsentAgentHeaders(testSetID string, tc *models.TestCase) OpeningAbsentHeaders
}

// TestResponseAbsentHeadersProvider is an optional extension to TestHooks.
// When implemented, HTTP test-response header comparison excuses any recorded
// response header key returned here that is ABSENT from the actual live
// response (inRec && !inLive; never value mismatches or extra live headers)
// and aggregates excused keys into TestReport.ExcusedAbsentHeaders with their
// Rule and Reason.
type TestResponseAbsentHeadersProvider interface {
	AbsentResponseHeaders(testSetID string, tc *models.TestCase) map[string]AbsentHeaderReason
}

// TestReportAbsentHeadersFinalizer is an optional extension to TestHooks.
// RunTestSet invokes FinalizeAbsentHeadersReport just before persisting the
// set's TestReport (which already carries AbsentHeadersNotApplied and
// ExcusedAbsentHeaders collected from the agent), allowing embedders to attach
// placement dropped-agent state and stamp-based diagnostics.
type TestReportAbsentHeadersFinalizer interface {
	FinalizeAbsentHeadersReport(ctx context.Context, testSetID string, report *models.TestReport)
}

// TestCaseReporter is an optional extension to TestHooks.
// RunTestSet detects it via type assertion once a test case has its FINAL
// verdict; implementations that do not need per-case reporting can safely omit
// it without breaking existing code.
//
// It exists because there is no per-case post-verdict hook otherwise.
// BeforeTestResult is handed the whole test set at once, and InsertTestCaseResult
// is batched and flushed after the retry loop closes — so what looks like a live
// feed is really a burst per test set. A supervising process that wants to show
// progress while a long test set runs, or to stream results across a process
// boundary, has nothing to attach to.
//
// Called EXACTLY ONCE per test case the run recorded a verdict for, with that
// verdict, after every retry cycle and the streaming phase have finished.
//
// "Recorded a verdict for" is the whole set, not the happy path: a case whose
// app never answered, whose response type was wrong, or whose result came back
// nil is persisted by its own terminal branch. An earlier version of this hook
// was called from the single site that filled finalTestCaseResults, which those
// branches never reach, and that site sat INSIDE the --retry-passing loop -- so
// it both missed verdicts and fired once per cycle for the ones it saw.
// Measured on a set of 4 with 3 no-answer failures: 4 verdicts recorded, 1
// reported.
//
// Once per case, with the LAST verdict: the run keeps a per-name map and drains
// it at the end, so a retry cycle that re-runs a passing case replaces its
// earlier entry rather than reporting twice.
//
// It is drained on every exit path, including a run that bails: those runs have
// still recorded the verdicts they got, and a consumer may be settling or
// retiring cases from them.
//
// Errors are logged and the replay continues: a reporter that cannot report
// must not be able to fail a run whose tests passed.
type TestCaseReporter interface {
	AfterTestCaseRun(ctx context.Context, testSetID string, tc *models.TestCase, result *models.TestResult) error
}

// MockPayloadMutator is an optional extension to TestHooks: it changes each
// mock's payload before the mock is sent to the agent (e.g. decrypts ENC:
// fields), so the agent receives plaintext values without plaintext ever being
// written to disk.
//
// A test set's mocks are not loaded whole: a read of a yaml or json mock file
// leaves each mock's payload in the file (models.Mock.LeavePayloadOnDisk), and
// the payload is read back, one mock at a time, only to be sent. The mutator
// is handed each mock whole as it is, and may change its payload only
// (models.MutatePayload): what decides a mock's pool was read before its
// payload was. It runs again on a mock sent again (a restarted agent's), on
// the payload as recorded.
type MockPayloadMutator interface {
	MutateMockPayload(ctx context.Context, m *models.Mock) error
}

// MockPayloadBatchPrefetcher is an optional extension to TestHooks: when a
// replay loads mock payloads in batches (models.BatchPayloadMutatorSource) or
// holds mocks in memory, PrefetchMocks is called once per batch before
// MutateMockPayload runs on each mock in that batch (for example, to batch
// decryption round trips across mocks).
type MockPayloadBatchPrefetcher interface {
	PrefetchMocks(ctx context.Context, mocks []*models.Mock) error
}

// MocksStoredHook is an optional extension to TestHooks notified immediately
// after StoreMocks finishes sending a test set's mocks to the agent — before
// MakeAgentReadyForDockerCompose unblocks app startup — so hooks such as
// mock-decryption summaries log in true execution order rather than after app
// boot.
type MocksStoredHook interface {
	AfterMocksStored(ctx context.Context, testSetID string)
}

// wholeSetMockMutator is the hook a replay called with a test set's mocks
// loaded whole, which it no longer loads (MockPayloadMutator). Hooks that
// still implement it are refused, loudly, rather than left uncalled: a
// decryption among them would otherwise silently stop.
type wholeSetMockMutator interface {
	AfterGetMocks(ctx context.Context, filtered []*models.Mock, unfiltered []*models.Mock) error
}

// TestSetOrderer is an optional extension to TestHooks.
// Start and GetSelectedTestSets detect it via type assertion after the
// natural-sort of test-set IDs; implementations that do not need a custom
// run order can safely omit it and keep the sorted order.
type TestSetOrderer interface {
	// OrderTestSets receives the natural-sorted test-set IDs and returns
	// them in the order they should run. The result must contain exactly
	// the same IDs; a result of a different length is ignored.
	OrderTestSets(testSets []string) []string
}

type Storage interface {
	Upload(ctx context.Context, file io.Reader, mockName string, appName string, jwtToken string) error // 3
	Download(ctx context.Context, mockName string, appName string, userName string, jwtToken string) (io.Reader, error)
}

type InstrumentState struct {
	HookCancel context.CancelFunc
}

type MappingDB interface {
	Insert(ctx context.Context, mapping *models.Mapping) error
	Get(ctx context.Context, testSetID string) (map[string][]models.MockEntry, bool, error)
	// GetStartup returns the test-set-scoped startup mocks — boot traffic
	// (handshakes, pool warm-up, config fetches) that belongs to no single
	// test and therefore never appears in Get's per-test map. Needed only by
	// the mapping-based path, which loads mocks strictly by name; the
	// timestamp path reloads the same mocks via LoadBefore. A missing file or
	// absent section returns nil, nil.
	GetStartup(ctx context.Context, testSetID string) ([]models.MockEntry, error)
	// Exists reports whether the given test-set has a mappings file on
	// disk, in either storage format (mappings.yaml or mappings.json, as
	// Get and Insert find it). Distinct from Get's second return (which
	// reports "file present AND contains at least one test case with
	// mocks") because the create-if-not-present write path needs to
	// distinguish "no file at all" from "file exists but has empty
	// entries" — only the former should trigger an automatic create.
	Exists(ctx context.Context, testSetID string) (bool, error)
}
