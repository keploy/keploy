package replay

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

// connRefusedResult builds a TestResult shaped exactly like CreateFailedTestResult
// produces for a request the app never answered: synthetic status_code 0 plus the
// AppConnectionError category on the TOP-LEVEL FailureInfo.
func connRefusedResult(name string) models.TestResult {
	return models.TestResult{
		Name:   name,
		Status: models.TestStatusFailed,
		FailureInfo: models.FailureInfo{
			Risk:     models.High,
			Category: []models.FailureCategory{models.AppConnectionError},
		},
	}
}

func mockDiffResult(name string) models.TestResult {
	return models.TestResult{
		Name:   name,
		Status: models.TestStatusFailed,
		FailureInfo: models.FailureInfo{
			Risk:     models.High,
			Category: []models.FailureCategory{models.StatusCodeChanged},
		},
	}
}

func passedResult(name string) models.TestResult {
	return models.TestResult{Name: name, Status: models.TestStatusPassed}
}

// TestAnyAppConnectionError verifies detection reads the top-level FailureInfo —
// Result.FailureInfo is tagged json:"-" and is empty after a report-DB round-trip,
// so keying off it would silently never fire.
func TestAnyAppConnectionError(t *testing.T) {
	if !anyAppConnectionError([]models.TestResult{passedResult("a"), connRefusedResult("b")}) {
		t.Fatal("expected AppConnectionError to be detected on the top-level FailureInfo")
	}
	if anyAppConnectionError([]models.TestResult{passedResult("a"), mockDiffResult("b")}) {
		t.Fatal("a genuine mock-diff failure must not be reported as an app connection error")
	}
	if anyAppConnectionError(nil) {
		t.Fatal("no results must not report an app connection error")
	}

	// Category set ONLY on the non-serialized Result.FailureInfo must NOT count:
	// this pins the field-path choice so a refactor can't silently regress it.
	buried := models.TestResult{Name: "x", Status: models.TestStatusFailed}
	buried.Result.FailureInfo.Category = []models.FailureCategory{models.AppConnectionError}
	if anyAppConnectionError([]models.TestResult{buried}) {
		t.Fatal("must read TestResult.FailureInfo, not the json:\"-\" Result.FailureInfo")
	}
}

// TestShouldSkipPruning_AppUnreachableRunNeverPrunes is the regression test for the
// data-loss incident: 9 recorded test cases, every one failing with connection
// refused because the replay pod's app container crash-looped. RemoveUnusedMocks=true
// and PreserveFailedMocks=false (exactly what k8s-proxy auto-replay sets), which
// previously left skipPruning=false — so UpdateMocks ran with an EMPTY keep-set and
// deleted the recorded mocks. A crashed container must never destroy mocks.
func TestShouldSkipPruning_AppUnreachableRunNeverPrunes(t *testing.T) {
	results := make([]models.TestResult, 0, 9)
	for _, n := range []string{"get-users-1", "post-users-1", "get-users-by-id-1", "get-users-by-id-2",
		"get-users-by-id-3", "get-actuator-health-1", "get-api-students-1", "get-employees-1", "get-books-1"} {
		results = append(results, connRefusedResult(n))
	}

	// PreserveFailedMocks=false is the incident configuration.
	if !shouldSkipPruning(0, len(results), 0, false, anyAppConnectionError(results)) {
		t.Fatal("an all-connection-refused run must skip pruning even with PreserveFailedMocks=false")
	}
	// ...and the guard must not depend on that flag being set.
	if !shouldSkipPruning(0, len(results), 0, true, anyAppConnectionError(results)) {
		t.Fatal("an all-connection-refused run must skip pruning with PreserveFailedMocks=true too")
	}
}

// TestShouldSkipPruning_ZeroPassingNeverPrunes covers the general zero-signal case:
// no passing test means an empty keep-set, which carries no information about which
// mocks are needed — regardless of WHY the tests failed.
func TestShouldSkipPruning_ZeroPassingNeverPrunes(t *testing.T) {
	allMockDiff := []models.TestResult{mockDiffResult("a"), mockDiffResult("b")}
	if !shouldSkipPruning(0, 2, 0, false, anyAppConnectionError(allMockDiff)) {
		t.Fatal("zero passing tests must skip pruning: an empty keep-set is 'no information', not 'delete everything'")
	}
	if !shouldSkipPruning(0, 0, 0, false, anyAppConnectionError(nil)) {
		t.Fatal("a run with no results at all must skip pruning")
	}
}

// TestShouldSkipPruning_PruningStillWorks guards against over-correction: a healthy
// run with real signal must still prune, or RemoveUnusedMocks silently becomes a
// no-op and mocks accumulate forever.
func TestShouldSkipPruning_PruningStillWorks(t *testing.T) {
	// All passing, no failures: the canonical prune case.
	allPass := []models.TestResult{passedResult("a"), passedResult("b")}
	if shouldSkipPruning(2, 0, 0, false, anyAppConnectionError(allPass)) {
		t.Fatal("a fully passing run must prune unused mocks")
	}
	// Mixed pass/fail with PreserveFailedMocks=false: there IS a keep-set from the
	// passing tests, so pruning is justified (pre-existing behaviour, preserved).
	mixed := []models.TestResult{passedResult("a"), mockDiffResult("b")}
	if shouldSkipPruning(1, 1, 0, false, anyAppConnectionError(mixed)) {
		t.Fatal("a run with passing tests must still prune when PreserveFailedMocks is false")
	}
	// Same input, PreserveFailedMocks=true: the opt-in safety net still applies.
	if !shouldSkipPruning(1, 1, 0, true, anyAppConnectionError(mixed)) {
		t.Fatal("PreserveFailedMocks must still skip pruning when a test failed")
	}
	// Obsolete alone must also trip PreserveFailedMocks.
	if !shouldSkipPruning(1, 0, 1, true, anyAppConnectionError(allPass)) {
		t.Fatal("PreserveFailedMocks must skip pruning when a test is obsolete")
	}
}

// TestShouldSkipPruning_PassingRunWithAConnectionErrorIsStillZeroSignal verifies a
// partially-unreachable run does not prune: if any request never reached the app,
// that test's mocks look "unused" purely because of the transport failure, and
// pruning would delete them.
func TestShouldSkipPruning_PassingRunWithAConnectionErrorIsStillZeroSignal(t *testing.T) {
	mixed := []models.TestResult{passedResult("a"), connRefusedResult("b")}
	if !shouldSkipPruning(1, 1, 0, false, anyAppConnectionError(mixed)) {
		t.Fatal("a run containing any app-connection failure must not prune, even if other tests passed")
	}
}

// TestShouldPrune_WiresTheGuardIntoTheDecision pins the WIRING, not just the
// predicate.
//
// The data-loss bug is the whole conjunction — a correct shouldSkipPruning that
// is not consulted deletes mocks exactly as before. Testing only the predicate
// leaves that gap: disconnecting it at the call site kept every other test in
// this file green. shouldPrune is the single expression RunTestSet evaluates, so
// asserting on it covers the guard AND its wiring.
func TestShouldPrune_WiresTheGuardIntoTheDecision(t *testing.T) {
	appUnreachable := []models.TestResult{{
		Status:      models.TestStatusFailed,
		FailureInfo: models.FailureInfo{Category: []models.FailureCategory{models.AppConnectionError}},
	}}
	healthy := []models.TestResult{{Status: models.TestStatusPassed}}

	// complete is a run that scored every loaded test and read its results back;
	// each case changes one thing from it.
	complete := func(success, failure int, results []models.TestResult) pruneRun {
		return pruneRun{allTestsGotAVerdict: true, resultsComplete: true, success: success, failure: failure,
			appUnreachable: anyAppConnectionError(results)}
	}
	with := func(run pruneRun, change func(*pruneRun)) pruneRun { change(&run); return run }

	tests := []struct {
		name              string
		removeUnusedMocks bool
		instrument        bool
		run               pruneRun
		want              bool
		reason            string
		why               string
	}{
		{
			name: "app unreachable must not prune", removeUnusedMocks: true, instrument: true,
			run: complete(0, 3, appUnreachable), reason: "app_unreachable",
			why: "the guard must reach the decision: every request failed to connect, so nothing " +
				"vouches for any mock and pruning would destroy the recording over an infra fault",
		},
		{
			name: "healthy passing run still prunes", removeUnusedMocks: true, instrument: true,
			run: complete(3, 0, healthy), want: true,
			why: "RemoveUnusedMocks is a documented feature; the guard must not disable it",
		},
		{
			name: "feature off never prunes", removeUnusedMocks: false, instrument: true,
			run: complete(3, 0, healthy), reason: "disabled",
			why: "pruning is opt-in",
		},
		{
			name: "not instrumenting never prunes", removeUnusedMocks: true, instrument: false,
			run: complete(3, 0, healthy), reason: "disabled",
			why: "without instrumentation there is no trustworthy consumed-mock set at all",
		},
		{
			name: "a capture-incomplete run never prunes", removeUnusedMocks: true, instrument: true,
			run:    with(complete(3, 0, healthy), func(r *pruneRun) { r.captureIncomplete = true }),
			reason: "capture_incomplete",
			why: "a process the agent could not track made its calls to the real dependency, so the mocks " +
				"recorded for them look unused although every test passed",
		},
		{
			name: "a capture-unverified run never prunes", removeUnusedMocks: true, instrument: true,
			run:    with(complete(3, 0, healthy), func(r *pruneRun) { r.captureUnverified = true }),
			reason: "capture_unverified",
			why: "the agent counts processes it could not track, but the count could not be read, so nothing " +
				"shows the consumed-mock set is complete",
		},
		{
			name: "a stopped run whose count was lost names the stop, not the lost count", removeUnusedMocks: true, instrument: true,
			run: with(complete(3, 0, healthy), func(r *pruneRun) {
				r.allTestsGotAVerdict, r.captureUnverified, r.noAnswer = false, true, true
			}),
			reason: "not_every_test_got_a_verdict",
			why: "an agent stopped mid-run loses its count too; an unread count is no evidence of a loss, so the " +
				"rules that name what did go wrong (the stop, a request with no answer) keep their names",
		},
		{
			name: "a request with no answer is named ahead of a lost count", removeUnusedMocks: true, instrument: true,
			run: with(complete(3, 0, healthy), func(r *pruneRun) {
				r.captureUnverified, r.noAnswer, r.noAnswerUnheld = true, true, true
			}),
			reason: "no_answer",
			why:    "an unread count is the weakest evidence; the request that got no answer is what happened",
		},
		{
			name: "a lost count still refuses a run whose unanswered tests are held", removeUnusedMocks: true, instrument: true,
			run:    with(complete(3, 0, healthy), func(r *pruneRun) { r.captureUnverified, r.noAnswer = true, true }),
			reason: "capture_unverified",
			why:    "the per-test hold answers only the no-answer rule; every rule after it still refuses",
		},
		{
			name: "a capture-incomplete run is named ahead of the stop", removeUnusedMocks: true, instrument: true,
			run: with(complete(3, 0, healthy), func(r *pruneRun) {
				r.captureIncomplete, r.allTestsGotAVerdict = true, false
			}),
			reason: "capture_incomplete",
			why:    "a refused process is positive evidence that calls went live; it outranks every other reason",
		},
		{
			name: "a run that did not score every test never prunes", removeUnusedMocks: true, instrument: true,
			run:    with(complete(3, 0, healthy), func(r *pruneRun) { r.allTestsGotAVerdict = false }),
			reason: "not_every_test_got_a_verdict",
			why: "the tests the run never scored consumed nothing, and without mappings.yaml nothing " +
				"else keeps their mocks out of the delete",
		},
		{
			name: "a run with a test not judged for a stale mapping never prunes", removeUnusedMocks: true, instrument: true,
			run:    with(complete(3, 0, healthy), func(r *pruneRun) { r.mappingStale = true; r.internalErr = true }),
			reason: "mapping_stale",
			why: "a wrong answer whose calls diverged from its mapping is no verdict: the mapped mock it left " +
				"unconsumed may be what a re-record shows it still needs",
		},
		{
			name: "an INTERNAL_ERR run never prunes", removeUnusedMocks: true, instrument: true,
			run:    with(complete(3, 0, healthy), func(r *pruneRun) { r.internalErr = true }),
			reason: "internal_error",
			why:    "keploy lost part of the run, so the report the other rules read may be short",
		},
		{
			name: "unreadable results never prune", removeUnusedMocks: true, instrument: true,
			run:    with(complete(3, 0, nil), func(r *pruneRun) { r.resultsComplete = false }),
			reason: "results_unreadable",
			why:    "the connection-error rule reads the results; without them it cannot see a refused request",
		},
		{
			name: "a request that got no answer prunes around its test", removeUnusedMocks: true, instrument: true,
			run:  with(complete(1, 1, healthy), func(r *pruneRun) { r.noAnswer = true }),
			want: true,
			why: "a timed-out request consumed nothing for want of an answer, not for want of need, and the " +
				"caller keeps that test's own mocks (holdNoAnswerMocks); holding the whole set for it kept " +
				"every mock of a recording, every cycle, for one test that kept timing out",
		},
		{
			name: "failedUnheld refuses a PreserveFailedMocks=false run with a failing test", removeUnusedMocks: true, instrument: true,
			run:    with(complete(2, 1, healthy), func(r *pruneRun) { r.failedUnheld = true }),
			reason: "failed_unheld",
			why:    "when failing tests' mocks cannot be held (lax mode, missing window, or read failure), pruning must refuse",
		},
		{
			name: "failedUnheld refuses a PreserveFailedMocks=false run with an obsolete test", removeUnusedMocks: true, instrument: true,
			run:    with(complete(2, 0, healthy), func(r *pruneRun) { r.obsolete = 1; r.failedUnheld = true }),
			reason: "failed_unheld",
			why:    "obsolete tests' mocks must also be held or refuse with failed_unheld",
		},
		{
			name: "failedUnheld refuses even when loop failure and obsolete counters are zero (hook-failed row)", removeUnusedMocks: true, instrument: true,
			run:    with(complete(2, 0, healthy), func(r *pruneRun) { r.failedUnheld = true }),
			reason: "failed_unheld",
			why:    "a hook that flips PASSED->FAILED or adds an unnamed failed row with loop counters at 0 must still fail closed",
		},
		{
			name: "preserveFailedMocks outranks failedUnheld when PreserveFailedMocks=true", removeUnusedMocks: true, instrument: true,
			run:    with(complete(2, 1, healthy), func(r *pruneRun) { r.preserveFailedMocks = true; r.failedUnheld = true }),
			reason: "preserve_failed_mocks",
			why:    "PreserveFailedMocks=true always reports preserve_failed_mocks",
		},
		{
			name: "a request a cancel ended never prunes", removeUnusedMocks: true, instrument: true,
			run:    with(complete(1, 1, healthy), func(r *pruneRun) { r.noAnswer, r.noAnswerCanceled = true, true }),
			reason: "no_answer",
			why:    "a stop's cancel says nothing of the test it ended, so nothing names what to hold",
		},
		{
			name: "a request that got no answer never prunes when its test's mocks cannot be read", removeUnusedMocks: true, instrument: true,
			run:    with(complete(1, 1, healthy), func(r *pruneRun) { r.noAnswer, r.noAnswerUnheld = true, true }),
			reason: "no_answer",
			why:    "without the read nothing names the test's own mocks, so the whole set is held, as before",
		},
		{
			name: "no test passed never prunes", removeUnusedMocks: true, instrument: true,
			run: complete(0, 2, nil), reason: "no_test_passed",
			why: "nothing vouches for any mock",
		},
		{
			name: "preserveFailedMocks keeps a failing run's mocks", removeUnusedMocks: true, instrument: true,
			run:    with(complete(1, 1, healthy), func(r *pruneRun) { r.preserveFailedMocks = true }),
			reason: "preserve_failed_mocks",
			why:    "the caller opted in to keeping every mock when anything failed",
		},
		{
			name: "a zero pruneRun never prunes", removeUnusedMocks: true, instrument: true,
			reason: "not_every_test_got_a_verdict",
			why:    "a caller that forgets a field must fail closed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, reason := shouldPrune(tt.removeUnusedMocks, tt.instrument, tt.run)
			if got != tt.want || reason != tt.reason {
				t.Errorf("shouldPrune = (%v, %q), want (%v, %q): %s", got, reason, tt.want, tt.reason, tt.why)
			}
		})
	}
}
