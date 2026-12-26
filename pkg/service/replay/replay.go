package replay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"facette.io/natsort"
	"github.com/k0kubun/pp/v3"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg"
	matcherUtils "go.keploy.io/server/v3/pkg/matcher"
	grpcMatcher "go.keploy.io/server/v3/pkg/matcher/grpc"
	httpMatcher "go.keploy.io/server/v3/pkg/matcher/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/coverage"
	"go.keploy.io/server/v3/pkg/platform/coverage/golang"
	"go.keploy.io/server/v3/pkg/platform/coverage/java"
	"go.keploy.io/server/v3/pkg/platform/coverage/javascript"
	"go.keploy.io/server/v3/pkg/platform/coverage/python"
	"go.keploy.io/server/v3/pkg/platform/telemetry"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/service/localfile"
	"go.keploy.io/server/v3/pkg/service/realclient"
	"go.keploy.io/server/v3/pkg/templates"
	"go.keploy.io/server/v3/utils"
	keployLog "go.keploy.io/server/v3/utils/log"
	"go.keploy.io/server/v3/utils/stall"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
)

const applicationFailedToRunLogMessage = "application failed to run; check the application logs for details or verify the app command is correct"

// startupMockCutoff returns the startup-mock exemption boundary for a test set:
// any mock recorded before this time is a startup mock that UpdateMocks must
// keep even when unconsumed. It is the request timestamp of the
// (models.StartupMockTestCaseWindow+1)-th test case (ordered by request time),
// so the startup window covers app boot through the recording of the Nth test
// case — the replay-side twin of the record-side IsStartup tagging keyed off
// SyncMockManager.resolvedTestCount.
//
// When recordedFirst is non-zero and strictly earlier than every test case
// currently held (or no held test case carries a usable timestamp), earlier
// test cases have already been retired while the mock file remains (for
// example, continuous auto-replay deleting replayed tests across rounds). The
// startup window ended in that earlier round, so recordedFirst is returned
// directly — matching staging's firstTestStart (recordedSetShape) — rather
// than advancing the cutoff into the current round's tests or keepAll.
//
// Otherwise, when the set has <= models.StartupMockTestCaseWindow test cases,
// the entire recording is startup; keepAll (the replay start time, pruneBefore)
// is returned so every recorded mock is retained — mocks recorded before replay
// start are kept by this exemption and any written after it are kept by
// UpdateMocks' post-replay-write rule. Returns the zero time when no test case
// carries a usable timestamp and recordedFirst is zero, which disables the
// exemption (matching the prior behaviour for timestamp-less sets).
func startupMockCutoff(testCases []*models.TestCase, keepAll, recordedFirst time.Time) time.Time {
	tcTimes := make([]time.Time, 0, len(testCases))
	for _, tc := range testCases {
		if tc == nil {
			continue
		}
		var candidate time.Time

		// Prefer high-precision request timestamps when available.
		if !tc.HTTPReq.Timestamp.IsZero() {
			candidate = tc.HTTPReq.Timestamp
		} else if !tc.GrpcReq.Timestamp.IsZero() {
			candidate = tc.GrpcReq.Timestamp
		} else if tc.Created > 0 {
			// Fallback to the coarser Created timestamp.
			candidate = time.Unix(tc.Created, 0)
		}

		if !candidate.IsZero() {
			tcTimes = append(tcTimes, candidate)
		}
	}
	sort.Slice(tcTimes, func(i, j int) bool { return tcTimes[i].Before(tcTimes[j]) })

	if !recordedFirst.IsZero() && (len(tcTimes) == 0 || recordedFirst.Before(tcTimes[0])) {
		return recordedFirst
	}

	if len(tcTimes) > models.StartupMockTestCaseWindow {
		return tcTimes[models.StartupMockTestCaseWindow]
	}
	if len(tcTimes) > 0 {
		return keepAll
	}
	return time.Time{}
}

// abortAfterTestSet reports whether the run stops after a test set that ended
// with status. A set that is only not judged (its evidence could not all be
// read: notJudged) does not stop it: the set fails as not judged, with every
// reason, and the run goes on so every set gets its verdict; the run exits
// non-zero. Anything else that is INTERNAL_ERR ends the round
// (shouldAbortTestRun).
func abortAfterTestSet(status models.TestSetStatus, cmdType utils.CmdType, notJudged bool) bool {
	if notJudged && status == models.TestSetStatusInternalErr {
		return false
	}
	return shouldAbortTestRun(status, cmdType)
}

func shouldAbortTestRun(status models.TestSetStatus, cmdType utils.CmdType) bool {
	switch status {
	case models.TestSetStatusAppHalted, models.TestSetStatusFaultUserApp:
		return cmdType != utils.DockerCompose
	case models.TestSetStatusInternalErr:
		return true
	default:
		return false
	}
}

func mapAppErrorToTestSetStatus(appErr models.AppError) (models.TestSetStatus, bool) {
	switch appErr.AppErrorType {
	case "":
		return models.TestSetStatusAppHalted, true
	case models.ErrCtxCanceled:
		return "", false
	case models.ErrCommandError:
		return models.TestSetStatusFaultUserApp, true
	case models.ErrUnExpected, models.ErrAppStopped, models.ErrTestBinStopped:
		return models.TestSetStatusAppHalted, true
	case models.ErrInternal:
		return models.TestSetStatusInternalErr, true
	default:
		return models.TestSetStatusAppHalted, true
	}
}

// neverReadyStatus is the status of a set whose wait for its application
// ended without it ready, from the application's run's error (appErr, the
// zero value when its run had not returned): the status its exit maps to,
// and exited, when it exited; the user's stop otherwise (no error, or the
// run's cancellation).
func neverReadyStatus(appErr models.AppError) (status models.TestSetStatus, exited bool) {
	status, exited = mapAppErrorToTestSetStatus(appErr)
	if !exited || appErr == (models.AppError{}) {
		return models.TestSetStatusUserAbort, false
	}
	return status, true
}

// stoppedSetStatus is the status of a set whose context ended before the
// application keploy started for it exited (ctx is the run's, the set's
// parent): when the exit of the application --keep-app-alive keeps across
// the run's sets ended the run (keptAppExit), the status that exit maps to,
// as for an application run per set, which it hands to setAppErr; else the
// user's stop.
func stoppedSetStatus(ctx context.Context, setAppErr func(models.AppError)) models.TestSetStatus {
	exit := keptAppExit(ctx)
	status, exited := neverReadyStatus(exit)
	if exited {
		setAppErr(exit)
	}
	return status
}

// keptAppExit is the exit of the application --keep-app-alive keeps across a
// run's sets, when that exit is what ended ctx: Start runs it in the run's
// errgroup, which cancels the run's context with the error the run returned
// as the cause. The zero value when ctx has not ended, or ended for anything
// else (the user's stop).
func keptAppExit(ctx context.Context) models.AppError {
	var appErr models.AppError
	// errors.As leaves appErr as it is when the cause holds no exit.
	_ = errors.As(context.Cause(ctx), &appErr)
	return appErr
}

// cancelledRunReason is the reason a run stops with when its context ended
// while a set ran and its user did not stop it: the set's error when it says
// more than the cancellation (an application that exited before it accepted
// a connection), else what ended the run (cause: the error of a goroutine of
// the run's errgroup, such as the exit of the application --keep-app-alive
// keeps), with the set testSet it stopped in. Never "replay completed
// successfully".
func cancelledRunReason(testSet string, setErr, cause error) string {
	switch {
	case setErr != nil && !errors.Is(setErr, context.Canceled):
		return fmt.Sprintf("failed to run test set: %v", setErr)
	case cause != nil && !errors.Is(cause, context.Canceled):
		return fmt.Sprintf("the run stopped during test-set %s: %v", testSet, cause)
	default:
		return "the run was cancelled before its test sets ended"
	}
}

// runCompletedReason is the reason a run stops with when nothing stopped it
// early and none of its sets halted.
const runCompletedReason = "replay completed successfully"

// haltedRunReason is the reason a set testSet that ended status (APP_HALTED
// or APP_FAULT, or under docker compose USER_ABORT, when its application's
// exit stopped it) gives the run's stop: the application's exit, with its
// code when it has one, when keploy saw it (exit, else the exit the set's
// error setErr wraps), else the set's status and its error. Never "replay
// completed successfully".
func haltedRunReason(testSet string, status models.TestSetStatus, exit models.AppError, setErr error) string {
	exit = haltedExit(exit, setErr)
	if exit == (models.AppError{}) {
		if setErr != nil {
			return fmt.Sprintf("test-set %s ended %s: %v", testSet, status, setErr)
		}
		return fmt.Sprintf("test-set %s ended %s", testSet, status)
	}
	code := ""
	if exit.ExitCode > 0 {
		code = fmt.Sprintf(" with exit code %d", exit.ExitCode)
	}
	return fmt.Sprintf("the application exited during test-set %s%s: %v", testSet, code, exit)
}

// haltedExit is the application's exit haltedRunReason names: exit when
// keploy saw one, else the exit the set's error setErr wraps, if any.
func haltedExit(exit models.AppError, setErr error) models.AppError {
	if exit == (models.AppError{}) {
		// errors.As leaves exit as it is when setErr wraps no exit.
		_ = errors.As(setErr, &exit)
	}
	return exit
}

// internalErrRunReason is the reason a set testSet that ended INTERNAL_ERR,
// and so stopped the run, gives the run's stop: the set, and the error of
// keploy's own failure that ended it (setErr), else the internal error the
// application's runner reported (exit, when it is one). Never "replay
// completed successfully".
func internalErrRunReason(testSet string, setErr error, exit models.AppError) string {
	if setErr == nil && exit.AppErrorType == models.ErrInternal {
		setErr = exit
	}
	if setErr == nil {
		return fmt.Sprintf("test-set %s ended %s", testSet, models.TestSetStatusInternalErr)
	}
	return fmt.Sprintf("test-set %s ended %s: %v", testSet, models.TestSetStatusInternalErr, setErr)
}

// noteSetStop records reason, set's, in stops, the reasons of a run's sets in
// their order, where at says which entry is whose: a set the run ran again
// (a flaky check's next attempt) keeps one: the end of its latest attempt
// that halted, or of the attempt whose INTERNAL_ERR stopped the run (always
// its last). The attempt named need not be its latest: one after a halt
// that passes or fails its tests, or ends INTERNAL_ERR only not judged,
// notes nothing, and the halt, which failed the run, stays its reason.
func noteSetStop(stops []string, at map[string]int, set, reason string) []string {
	if i, ok := at[set]; ok {
		stops[i] = reason
		return stops
	}
	at[set] = len(stops)
	return append(stops, reason)
}

// setAttempt is one attempt of a set (a flaky check's, or --must-pass's):
// its number (0 for none), the status it ended with, and, for a halt, the
// reason the run's stop names it with (haltedRunReason).
type setAttempt struct {
	n      int
	status models.TestSetStatus
	why    string
}

// orFirst is a, or b when a is none.
func (a setAttempt) orFirst(b setAttempt) setAttempt {
	if a.n != 0 {
		return a
	}
	return b
}

// runStopReason is the reason a run whose sets ended stops with: reason,
// what stopped it, unless that is runCompletedReason and sets of the run
// halted or stopped it (sets, their haltedRunReason or
// internalErrRunReason): then those, each with its set. A run with a set
// that halted or stopped it never stops with "replay completed
// successfully".
func runStopReason(reason string, sets []string) string {
	if reason != runCompletedReason || len(sets) == 0 {
		return reason
	}
	return strings.Join(sets, "; ")
}

func resolveTestSetStatus(cmdType utils.CmdType, current, derived models.TestSetStatus, err error) (models.TestSetStatus, bool) {
	switch current {
	case models.TestSetStatusAppHalted, models.TestSetStatusFaultUserApp, models.TestSetStatusInternalErr, models.TestSetStatusUserAbort:
		return current, true
	}
	switch derived {
	case models.TestSetStatusAppHalted, models.TestSetStatusFaultUserApp, models.TestSetStatusInternalErr, models.TestSetStatusUserAbort:
		return derived, true
	}
	if cmdType == utils.DockerCompose && isDockerComposeReplayShutdown(err) {
		return models.TestSetStatusAppHalted, true
	}
	return "", false
}

func isDockerComposeReplayShutdown(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	errMsg := strings.ToLower(err.Error())
	return strings.Contains(errMsg, "connection refused") ||
		strings.Contains(errMsg, "connection reset by peer") ||
		strings.Contains(errMsg, "broken pipe") ||
		strings.Contains(errMsg, "server closed") ||
		containsStandalonePhrase(errMsg, "unexpected eof") ||
		containsStandalonePhrase(errMsg, "eof") ||
		strings.Contains(errMsg, "found no test results")
}

func containsStandalonePhrase(msg, phrase string) bool {
	start := 0
	for {
		idx := strings.Index(msg[start:], phrase)
		if idx == -1 {
			return false
		}
		idx += start

		beforeIdx := idx - 1
		afterIdx := idx + len(phrase)
		beforeOK := beforeIdx < 0 || !isWordChar(msg[beforeIdx])
		afterOK := afterIdx >= len(msg) || !isWordChar(msg[afterIdx])
		if beforeOK && afterOK {
			return true
		}

		start = idx + 1
	}
}

func isWordChar(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '_'
}

// runShape carries what the report's reason string needs to know beyond the
// status. Two separate facts, because they are not interchangeable: a run can
// stop early for a reason that ALREADY has an honest diagnosis (an app that
// crashed), and that diagnosis must survive.
type runShape struct {
	// stoppedEarly: the cycle ended before every test it intended to run had
	// produced a verdict.
	stoppedEarly bool
	// downgradedFromPassed: stoppedEarly is what turned an otherwise-PASSED set
	// (or one FAILED only for selected test cases not on disk) into APP_FAULT,
	// so the status describes the partial run itself rather than something
	// that went wrong independently.
	downgradedFromPassed bool
	// notJudged is why an otherwise judged set is INTERNAL_ERR: evidence its
	// verdict needs could not be read (proven switch). Empty otherwise.
	notJudged string
	// realWhy is why mock.real fails the set (realSetFailure): a destination
	// its recordings list that its run never reached, or that never
	// answered. Empty otherwise.
	realWhy string
	// unclaimedWhy is why the calls the application made after the set's
	// last test that no mock answered fail it (unclaimedCalls). Empty
	// otherwise.
	unclaimedWhy string
	// notFoundWhy names the test cases the run selected that are not on
	// disk (notFoundSetReason): each fails the set. Empty otherwise.
	notFoundWhy string
	// staleWhy names the tests of a set with a verdict of its own (FAILED,
	// a partial run's APP_FAULT) that are not judged for a stale mapping
	// (FailureInfo.MappingStale), or for learning keploy did not keep
	// (FailureInfo.LearningNotKept). Empty otherwise: a set not judged says
	// it in notJudged.
	staleWhy string
}

const partialRunReason = "replay stopped before every test ran - the tests missing from the totals were not " +
	"verified; check the app_logs field and keploy's own logs for why the run ended early"

// withUnverifiedNote appends the unverified-tests note to a diagnosis that
// stands on its own, so a reader gets both facts rather than whichever one the
// status happened to name.
func withUnverifiedNote(base string, shape runShape) string {
	if !shape.stoppedEarly {
		return base
	}
	return base + "; it also stopped before every test ran, so treat the tests missing from the totals as unverified"
}

func describeTestSetFailure(status models.TestSetStatus, testCaseResults []models.TestResult, shape runShape) string {
	// The selected test cases not on disk fail the set whatever its status
	// says of the run (a FAILED set, a partial run's APP_FAULT, an app that
	// halted), so the reason names them first, beside the status's own.
	var why []string
	for _, w := range []string{shape.notFoundWhy, describeTestSetVerdict(status, testCaseResults, shape), shape.staleWhy} {
		if w != "" {
			why = append(why, w)
		}
	}
	return strings.Join(why, "; ")
}

// describeTestSetVerdict is describeTestSetFailure less the selected test
// cases not on disk (runShape.notFoundWhy) and the tests a set with a verdict
// of its own does not judge for a stale mapping (runShape.staleWhy).
func describeTestSetVerdict(status models.TestSetStatus, testCaseResults []models.TestResult, shape runShape) string {
	switch status {
	case models.TestSetStatusAppHalted, models.TestSetStatusFaultUserApp:
		// A run that stopped part-way gets its own wording, but ONLY when this
		// status came from that fact. It reaches this status without the app
		// necessarily having stopped — the common cause is the agent being
		// replaced mid-set and then refusing the per-test filter params — so
		// "application stopped during replay" would send the reader to an
		// application that is still running and still healthy.
		//
		// The inverse matters just as much: an app that genuinely crashed
		// mid-set ALSO stopped the run early, and it must keep its own
		// diagnosis rather than be told to go and read keploy's logs.
		if shape.downgradedFromPassed {
			return partialRunReason
		}
		if len(testCaseResults) == 0 {
			return "application startup failed - check application logs in the app_logs field for details and next steps"
		}
		return withUnverifiedNote(
			"application stopped during replay - check application logs in the app_logs field for details and next steps",
			shape)
	case models.TestSetStatusFailed:
		// A set that both failed a test AND stopped early said nothing at all
		// about the second half: the report read `Total 4, passed 0, failed 1`
		// with an empty reason, so the natural reading was that the other three
		// were skipped for some legitimate purpose. That is the same misreading
		// as #4618, arriving on a red set instead of a green one.
		if shape.stoppedEarly {
			return partialRunReason
		}
		if shape.realWhy != "" && shape.unclaimedWhy != "" {
			return shape.realWhy + "; " + shape.unclaimedWhy
		}
		return shape.realWhy + shape.unclaimedWhy
	case models.TestSetStatusInternalErr:
		if shape.notJudged != "" {
			return withUnverifiedNote(shape.notJudged, shape)
		}
		return withUnverifiedNote("replay failed with an internal error - please report this issue if it persists", shape)
	default:
		return ""
	}
}

// scoredNothing reports whether a test-set loaded test cases and produced no
// outcome for a single one of them: nothing passed, nothing failed, nothing was
// ignored, nothing was marked obsolete.
//
// testSetStatus starts at PASSED and is only ever downgraded, so such a run
// reaches the report still PASSED and is published as a green suite. Observed
// on enterprise pipeline 9321: a dependency crashed the compose stack, keploy's
// bring-up retry replaced the agent container so its mocks were gone, every
// request timed out against the readiness ceiling, and the run printed
// "Total tests: 4, passed 0, failed 0" and exited 0. Nothing was verified, and
// nothing said so.
//
// All FOUR counters, because each of the other three means the tests did run:
//   - ignored: the user asked for those to be skipped.
//   - obsolete: with StrictFailure off, a mock-set mismatch demotes a test that
//     executed and answered. An all-obsolete set is drifted mocks, not a dead
//     app — and calling it APP_FAULT would abort the remaining test-sets on the
//     native and docker-run paths (shouldAbortTestRun), turning a re-record
//     nudge into a halted run.
//
// A set with no test cases at all is NOT this: it returns earlier as
// NO_TESTS_TO_RUN, which is an honest answer to an honest question.
func scoredNothing(status models.TestSetStatus, loaded, success, failure, ignored, obsolete int) bool {
	return status == models.TestSetStatusPassed && loaded > 0 &&
		success == 0 && failure == 0 && ignored == 0 && obsolete == 0
}

// rewindConsumedForRetryCycle folds the finished cycle's consumption into the
// across-cycles record and returns the history the next cycle starts from: the
// baseline, so per-test single-use mocks are servable again. It is a new
// history, never the old one written back: an agent that keeps the old one
// (models.ConsumedSync) is sent the new one whole, as entries are only ever
// added to a history it holds.
//
// It also marks the AGENT's own consumption history stale. That rewind reaches
// the CLI's map only; under KEPLOY_AGENT_OWNS_CONSUMED the agent filters from
// its own history and nothing rewinds that one, so the retry would filter
// against the previous cycle and fail with match_phase=no_mocks — precisely the
// failure the rewind exists to prevent (#4622).
func (r *Replayer) rewindConsumedForRetryCycle(total *models.ConsumedHistory, baseline, allAcrossCycles map[string]models.MockState) *models.ConsumedHistory {
	for k, v := range total.Map() {
		allAcrossCycles[k] = v
	}
	r.agentHistoryStaleForSet.Store(true)
	// It counts one rewind more (models.MockFilterParams.ConsumedRewinds): the
	// agent starts a pass over the set again at the cycle's first window,
	// even one that starts where the last cycle ended, and under exact
	// serving at the cycle's first filter, which carries the count too
	// (exactPlan.rewinds).
	next := total.RewoundTo(baseline)
	if r.exact != nil {
		r.exact.rewinds = next.Rewinds()
		r.exact.resetOverlapForRetryCycle()
	}
	return next
}

// agentConsumedHistoryUnusable reports whether the agent's own consumption
// history can still be trusted for this send. Either cause disqualifies it.
func (r *Replayer) agentConsumedHistoryUnusable() bool {
	return r.agentHistoryIncompleteForRun.Load() || r.agentHistoryStaleForSet.Load()
}

// mockOutgoingForTestSet issues the per-test-set MockOutgoing and, only once
// the agent has ANSWERED it, drops the retry-rewind staleness.
//
// MockOutgoing is a synchronous call, and a nil error means the agent's handler
// ran to completion. That handler reaches Proxy.Mock, which either installs a
// brand-new MockManager (the first Mock of an agent process — its
// consumedPersistent starts empty) or calls ResetForReplaySession on the
// existing one, which wipes it. Either way the map the agent filters from
// under KEPLOY_AGENT_OWNS_CONSUMED is empty on return, so the history a rewind
// made stale is provably gone and the next set starts with both sides empty.
// pkg/agent/proxy pins that Mock really does this; it is one deletable line.
//
// The invariant is cross-process and not negotiated: a nil error proves the
// agent we CONTACTED reset, not that it is new enough to do so. An agent image
// older than the per-name clear has that bug independently of this flag — it is
// #4620, fixed agent-side — but be aware this stops masking it after a rewind.
//
// The ordering IS the safety argument, and it is asymmetric. Clearing late
// only keeps paying the marshaling this flag exists to avoid. Clearing early
// hands the new set's pool to an agent still holding the previous set's
// history — and mock names are unique only WITHIN a set, so the old mock-1
// (Usage: Deleted) would drop this set's unrelated mock-1 and stamp its
// IsFiltered/SortOrder onto it. That is a wrong test result, and it is exactly
// the defect #4621 fixed, re-introduced from the CLI side. Never hoist this
// above the call.
//
// Deliberately not used by the mid-set repair in ensureAgentHoldsStoredMocks:
// that MockOutgoing is a repair, not a set boundary, and its own latch must
// stay set across it.
func (r *Replayer) mockOutgoingForTestSet(ctx context.Context, testSetID string, opts models.OutgoingOptions) error {
	// Under the proven switch the agent is handed mock.real before each set
	// (design v14 §4): its destinations are reached for real. Only the run's
	// first push starts the agent's REAL bookkeeping afresh: what came
	// between two sets (a pooled connection's bytes, a connection keploy
	// could not capture) belongs to the run.
	if !r.noAgent {
		push := realclient.Push
		if r.realPushed.Load() {
			// The same run's next set: an agent that holds the list keeps
			// what the run saw; a replacement (a compose stack restarted
			// per set) is handed it afresh.
			push = realclient.Keep
		}
		if err := push(ctx, r.logger, r.instrumentation, r.mockReal()); err != nil {
			return err
		}
		r.realPushed.Store(true)
	}
	// A set boundary, unlike the repair's re-registration: what the agent
	// recorded consumed and nobody drained is the previous set's, which the
	// set's staging drops (models.OutgoingOptions.StartsTestSet).
	opts.StartsTestSet = true
	// keploy test judges what each set's end read files only under the
	// proven switch (unclaimedCalls; with it off the read names what it
	// returns and fails nothing, readAfterLastTest): the agent's parsers may
	// hold a call for a later test of the set only then
	// (models.OutgoingOptions.ReadsSetEnds).
	opts.ReadsSetEnds = provenswitch.On()
	if r.config != nil && r.config.Test.KeepAppAlive {
		opts.KeepAppAlive = true
	}
	// The session serves testSetID, of this run: a capture loss the agent
	// finds after the set's end is named as the set's (earlierSetLosses).
	if err := r.instrumentation.MockOutgoing(r.withTestSetSession(ctx, testSetID), opts); err != nil {
		return err
	}
	r.agentHistoryStaleForSet.Store(false)
	return nil
}

// cycleIncomplete reports that a retry cycle ended before every test it
// intended to run had produced a verdict.
//
// It compares against the cycle's OWN testsToRun rather than the loaded count,
// which is the only comparison that survives the shapes around it: `success` is
// ASSIGNED per cycle while `failure`/`obsolete` accumulate across cycles, and
// the loaded count also covers the ignored, the deferred streaming tests and
// anything a selected-test list dropped.
//
// Every test that RUNS lands in exactly one of passed/obsolete/failed, so a
// shortfall means the loop broke out early — unless the loop deliberately
// passed a test over, which records no verdict and is not a fault. That is what
// `skipped` carries. Both in-loop skip guards (a test absent from the selected
// list, and one in the ignored list) duplicate the pre-loop filter that builds
// activeTestCases, and testsToRun only ever holds tests that already cleared
// it, so today neither can fire and skipped is always 0.
//
// Counting them anyway is deliberate: it costs nothing and stops this
// predicate resting on that reachability argument. The asymmetry is the reason
// — a missed skip reports a healthy run as an app fault, and APP_FAULT aborts
// every remaining test-set on the native and docker-run paths
// (shouldAbortTestRun). Being wrong in that direction is worse than the bug
// this function exists to catch.
func cycleIncomplete(success, failure, obsolete, skipped, intended int) bool {
	return success+failure+obsolete+skipped < intended
}

func shouldIncludeAppLogs(status models.TestSetStatus) bool {
	switch status {
	case models.TestSetStatusAppHalted, models.TestSetStatusFaultUserApp, models.TestSetStatusInternalErr:
		return true
	default:
		return false
	}
}

type Replayer struct {
	// grpcSchemas holds the schemas gRPC bodies are shown with and noise
	// names are read against (grpc_proto_view.go): display only.
	grpcSchemas grpcSchemas
	// readyHosts holds, per test set, the hosts its readiness check waited on
	// (appReady): its not-ready reason names them whole for the report and
	// the console, and its log line by their shape and tag.
	readyHosts sync.Map
	// reportsTrackedSaid: the run said that git would track its reports
	// (sayReportsTracked), which it says once.
	reportsTrackedSaid atomic.Bool
	// captureOpenSeq numbers each logical openTestErrorCapture call so a
	// transport-level retry sends the same token and stays idempotent on the agent.
	captureOpenSeq atomic.Uint64
	// console is where the run says what is for the user's eyes only and
	// never for its log, as it names a call whole (the mismatch table, a call
	// of an earlier set that fails the run): keploy's console, which
	// keploy's CLI sets (SetConsole). nil, as NewReplayer leaves it, says
	// nothing: a program that embeds the replayer (a k8s proxy) writes its own
	// stdout to its log, and a call's summary holds what it sent.
	console io.Writer
	// appConsole is where the application's own lines keploy took (its
	// container's last log lines) are shown: the console alone, never
	// keploy's log, whose file a recovered panic sends to Sentry. nil,
	// keploy's console (log.PrimarySink); a test reads its own.
	appConsole io.Writer
	// drainClock is the clock the teardown's drains measure a stall on
	// (teardownDrain): nil, keploy's own runnable time; a test drives its
	// own.
	drainClock stall.Clock
	// unattributedSets are, with the proven switch off, the test sets of this
	// run with a test whose misses keploy could not all read
	// (MissesUnattributed): nothing may learn noise from them, which the
	// run's end says by name.
	unattributedMu   sync.Mutex
	unattributedSets map[string]bool
	// notJudgedSets are the test sets of this run that ended not judged
	// (markNotJudged): INTERNAL_ERR that does not end the round.
	notJudgedMu sync.Mutex
	// envRewrites holds admission-rewritten environment variable pairs for
	// auto-replay only (nil outside auto-replay). Guarded by atomic pointer so
	// concurrent test executions read lock-free.
	envRewrites   atomic.Pointer[[]models.EnvRewrite]
	notJudgedSets map[string]bool
	// neverReadySets are those of them not judged because their application
	// never got ready: they ran no test, and have no results.
	neverReadySets map[string]bool
	// neverReadyReasons holds the honest not-ready reason for each set in
	// neverReadySets so Start can pass it via SetHalt to AfterTestSetRun.
	neverReadyReasons map[string]string
	// keptAppNeverReadyWhy/Addr remember a readiness ceiling failure on a
	// kept-alive app so later test sets in the same run do not skip readiness
	// as "already warm" and fire into a still-refusing port.
	keptAppNeverReadyWhy  string
	keptAppNeverReadyAddr string
	// noVerdictSets are, per test set of this run, its tests that got no
	// verdict (TestResult.VerdictUnknown), whatever the set's status:
	// markNoVerdict. A stop that takes the set to USER_ABORT skips the rules
	// that leave it not judged, and Start's exit code reads these.
	noVerdictSets map[string][]string

	// exactForSetMu guards exactForSetState: the single per-test-set decision
	// resolved once at RunTestSet start (0=unresolved -> provenswitch.ExactMatching(),
	// 1=exact enabled, -1=legacy released path when the connected agent did not
	// advertise X-Keploy-Exact-Serving on /agent/health). exactLegacyNoticed
	// ensures the plain-language older-agent notice is emitted once per run.
	exactForSetMu            sync.Mutex
	exactForSetState         int
	exactForSetLegacyWarning string
	exactLegacyNoticed       bool

	logger          *zap.Logger
	testDB          TestDB
	mockDB          MockDB
	mappingDB       MappingDB
	reportDB        ReportDB
	testSetConf     TestSetConfig
	telemetry       Telemetry
	instrumentation Instrumentation
	config          *config.Config
	instrument      bool
	noAgent         bool // runsWithoutAgent, decided once in NewReplayer and handed to its hooks
	// realPushed: this run's agent holds its mock.real (mockOutgoingForTestSet).
	realPushed     atomic.Bool
	isLastTestCase bool
	// noLaterSetRuns: no set after the one running begins its session on the
	// agent (lastSetThatRuns): each is wholly ignored or has no test case.
	// The set is then the last that runs, not only the last by its place: the
	// last test case it sends (lastSentOf) carries KEPLOY-LAST-TESTCASE (an
	// SDK's finalization, its coverage among it), and its final attempt stops
	// the application --keep-app-alive keeps across sets (P101-c), or, with
	// the proven switch off, a docker compose stack reused across them.
	noLaterSetRuns bool
	// noSetFollows: the set running is the run's last by its place: every
	// other set of the run has returned, its report written, before it
	// begins. Under docker compose it, not the last set that runs
	// (noLaterSetRuns), calls the run's AfterTestRun at its end, after its
	// own report: the hook reads the report of every set it is handed, and a
	// later set wholly ignored, or with no test case, writes its report only
	// as it returns. When that set runs nothing, the hook is called after the
	// run, as for a run that ended early; with a stack per set its agent went
	// down with the last stack, and the hook's call to it is left out
	// (withoutAgent).
	noSetFollows bool
	// finalAttempt: the set's attempt now running is the last one the run
	// can give it (MaxFlakyChecks); no attempt of it comes after.
	finalAttempt bool
	// composeAppStopped: under the proven switch the last set's end stopped
	// the app's container of a compose stack kept across sets, which the
	// next set starts again (P101-c).
	composeAppStopped bool
	// keepAliveStop stops the application --keep-app-alive started once for
	// the run (natively, or with docker run), waits for it, and says why it
	// had to kill it, "" when it did not (P101-c). The last set's final
	// attempt calls it before its end's read: under the proven switch the
	// read that judges the set, with it off the read of the calls the app
	// made after the run's last test, after the set's post-script
	// (stopForSetEndRead). nil otherwise (docker compose).
	keepAliveStop func() string

	// exact is the set being replayed's exact serving, under the proven
	// switch (exact.go); nil otherwise.
	exact *exactPlan
	// ignoredSaid holds the settings said ignored under the switch
	// (noteIgnored), each once per run.
	ignoredSaid sync.Map

	// readySince is the agent's count of listens read before this set's
	// application was started anew (markReadiness), under the proven switch;
	// nil when none was read, readySinceErr when it could not be.
	readySince    *readyMark
	readySinceErr string
	// readyStalledAt is where the last set's wait called the application
	// stalled; nil once it got ready.
	readyStalledAt *progressMark
	// badHealthURLSaid says an invalid --health-url once a run.
	badHealthURLSaid sync.Once
	// readyTally is provenReadiness.tally for the sets' waits: tests only.
	readyTally *readTally

	// isFirstTestSet is true while the test set about to run is the first
	// of the current replay run to reach the wait for its application
	// (keptAppWaited). Read by the waitForAppReady gate so --delay applies
	// only to that test set when --keep-app-alive is set (later test sets
	// inherit a warm app and would otherwise pay --delay seconds of dead
	// time per boundary).
	isFirstTestSet bool
	// keptAppWaited is whether a test set of this run has reached the wait
	// for its application. The first to reach it waits for the application
	// --keep-app-alive keeps, whichever set that is: a set can end before
	// it (a replay hook refused one of its mocks, it has no test case to
	// send), and the next set must not fire at an application nobody
	// waited for.
	keptAppWaited      bool
	runDomainSet       *telemetry.DomainSet // collects host domains across a test run for telemetry
	testRunTestSets    []string             // all test set IDs for the current run (used by RunTestSet)
	testRunID          string               // current test run ID (used by RunTestSet)
	afterTestRunCalled bool                 // guards duplicate AfterTestRun calls
	hookImpl           TestHooks
	// The agent's own consumption history stops being authoritative for two
	// different reasons with two different lifetimes, so they are two latches.
	// Either one makes a filter-params send carry the CLI's map instead
	// (KEPLOY_AGENT_OWNS_CONSUMED is ignored for that send).
	//
	// agentHistoryIncompleteForRun: a replacement agent was re-registered
	// mid-set, so everything consumed before it started is missing from its
	// record and cannot be recovered WITHIN that set.
	//
	// Kept for the whole run, which is conservative rather than necessary: by
	// the same argument that expires the set-scoped latch below, the next
	// boundary wipes the replacement's history and RunTestSet allocates a fresh
	// CLI map, so both sides are empty and back in agreement. Un-sticking it
	// would buy the optimization back only for the remainder of a run in which
	// a repair already fired — an already-degraded path — at the cost of a
	// second piece of reasoning about a process we just concluded we could not
	// trust. The cost of leaving it is marshaling, and the failure direction is
	// the always-correct legacy path.
	agentHistoryIncompleteForRun atomic.Bool
	// agentHistoryStaleForSet: a --retry-passing-test cycle rewound the CLI's
	// map to its baseline so single-use mocks are servable again. Nothing
	// rewinds the agent's, so within this set the retry would be filtered
	// against the previous cycle and fail with match_phase=no_mocks.
	//
	// Scoped to the SET, because this cause expires at the boundary: #4621
	// makes the agent wipe its per-name history in ResetForReplaySession, which
	// the per-set MockOutgoing triggers, so from there on the rewind has
	// nothing left to be stale against. Cleared ONLY by mockOutgoingForTestSet,
	// i.e. strictly after the agent has answered that call.
	agentHistoryStaleForSet atomic.Bool

	completeTestReport    map[string]TestReportVerdict
	firstRun              bool
	completeTestReportMu  sync.RWMutex
	totalTests            int
	totalTestPassed       int
	totalTestFailed       int
	totalTestObsolete     int
	totalTestIgnored      int
	totalUncertainAnswers int
	consumedMockNames     map[string]struct{} // distinct mock names consumed across all test sets in the current run; size emitted as Mocks-Consumed on the TestRun event
	totalTestTimeTaken    time.Duration
	failedTCsBySetID      map[string][]string
	passedTCsBySetID      map[string][]string
	mockMismatchFailures  *TestFailureStore
	fallbackDeprecateOnce sync.Once
	// quarantined is each test this run skipped for a reason, with its reason
	// and kind, keyed by test set and test, for the run's summary.
	quarantinedMu sync.Mutex
	quarantined   map[[2]string]skipNote
	// refusedSets is each test set of this run keploy refused because a
	// replay hook refused one of its mocks, with why, for the run's summary
	// (failSetRefusedMock). Guarded by completeTestReportMu.
	refusedSets map[string]string
	// setRefusal is the MockPayloadRefusal that refused the current test set's
	// latest attempt (failSetRefusedMock), cleared before each test set and
	// attempt and handed to AfterTestSetRun via WithSetRefusal. Guarded by
	// completeTestReportMu.
	setRefusal *models.MockPayloadRefusal
	// pidMark is where the next test set's refused PID map inserts are
	// counted from (pidmaps.go).
	pidMark pidMapMark
	// pidMarked is whether this run has taken a mark yet: a compose stack
	// reused across test sets is marked by the first test set that reaches
	// its agent, whichever that is (a first test set can end before it).
	pidMarked bool
	// dnsOverflowMark tracks the last reported CaptureLossDNSSlotOverflow count
	// when running without the proven switch so each test set reports only new
	// refused DNS queries beyond the 16-nameserver slot cap.
	dnsOverflowMark uint64
	// lossMark is, under the proven switch, where the next test set's tests
	// count the agent's capture losses from (pidmaps.go); lossMarked is
	// whether this run has taken one yet; lossLast is the latest per-test
	// read, which the set's end counts what is left from, and lossLastAgent
	// the agent process that answered it.
	lossMark   captureLossMark
	lossMarked bool
	// owned are, under the proven switch, the losses a cut-short end owned
	// that keploy took from the agent since the last set's end applied them
	// (takeOwnedLosses, applyOwnedLosses); ownedErr is a take that failed.
	ownedMu       sync.Mutex
	owned         []models.OwnedCaptureLoss
	ownedErr      error
	lossLast      models.CaptureLosses
	lossLastRead  bool
	lossLastAgent string
	// lossAgent is the agent process that answered the latest capture-loss
	// read naming one; lossBasesAgent, the one the bases below that outlive
	// a test set were read from (lossAppBase, lossRunStart, lossRunBase).
	// Where they differ the agent was started again, and those bases count
	// nothing of the new one's (lossBasesAt), until keploy starts the
	// application anew under it (appStartsAnew).
	lossAgent      string
	lossBasesAgent string
	// lossRunBase is the run's first capture-loss mark, from which what
	// keploy cannot capture at all is counted for the whole run (decision
	// 20: a Unix-socket connection outlives the test set it was opened in).
	lossRunBase    models.CaptureLosses
	lossRunBaseSet bool
	// lossAppBase is the capture-loss mark the running application started
	// after, from which a process of the application's keploy could not
	// place (models.CaptureLossKind.AppLife) is counted: moved only where
	// keploy starts an application anew (appStartsAnew), so an application
	// kept running across sets (--keep-app-alive) keeps it; nil (the hooks'
	// load) for an application keploy did not start. lossAppRunsOn says the
	// last set's stop did not end its application, which then runs on under
	// the next set's start, with what it lost, and lossAppRunsOnWhy why.
	// lossAppKept says why the running application is older than the set
	// RunTestSet runs ("" where it started for it): what a set's tests are
	// charged from before the set began is said with it (appLossesCarriedIn).
	lossAppBase      models.CaptureLosses
	lossAppRunsOn    bool
	lossAppRunsOnWhy string
	lossAppKept      string
	// lossRunStart is the run's first capture-loss mark, from which a process
	// that outlives the application is counted (a refused exclusion);
	// lossRunStartSet, whether it was taken.
	lossRunStart    models.CaptureLosses
	lossRunStartSet bool
	// setEnd is how the final report of the test set RunTestSet is running
	// ends it, once it has one (noteSetEnd): the status it says, and why
	// (tellSetEnd); setEndCalls, the calls it charged to the set
	// (SetCallsHook); setEndAnswers, the answered calls it charged to the
	// set (SetAnswersHook). Reset before each run of a set.
	setEnd        *models.SetEnd
	setEndCalls   []models.UnmatchedCall
	setEndAnswers []models.UnmatchedCall
	// setAppExit is the exit of the application seen as the set RunTestSet
	// ran ended (the zero value when none was): what a run that stops on
	// that set's APP_HALTED or APP_FAULT names (haltedRunReason). Reset
	// before each run of a set.
	setAppExit models.AppError
	// setInternalErr is the error of keploy's own failure that ended the set
	// RunTestSet last ran to its end INTERNAL_ERR (nil when none did): what a
	// run that stops on that set names (internalErrRunReason). Each run of a
	// set that reaches its end sets it, so a set that ends INTERNAL_ERR, the
	// only one it is read for, never reads an earlier set's.
	setInternalErr error
	// setCalls are the calls of the set RunTestSet is running that no mock
	// answered and that are the set's, no test's (proven switch): those made
	// before its first test (before_set_calls.go).
	setCalls setCalls
	// setRunID is the id of the run (RunTestSet's testRunID) whose set
	// RunTestSet is running: the next step of a call outside every test
	// names the folder it moves the set's recordings into by it
	// (recordAgainCommand).
	setRunID string
	// earlierSetCalls are the calls of earlier sets' tests that keploy
	// decided only after their set had ended, which a later set's read
	// returned (proven switch): they fail the run, and no set
	// (earlier_set_calls.go).
	earlierSetCalls earlierSetCalls
	// earlierSetLosses are the capture losses of earlier sets that the
	// agent found after those sets had ended (earlier_set_losses.go), and
	// setSessionRun the token each set's session names this run by
	// (models.TestSetSession), drawn as the run starts.
	earlierSetLosses earlierSetLosses
	setSessionRun    string
	// keptInside is each destination the app called that no mock answered,
	// over the whole run, for the run's report of them (kept_inside.go).
	keptInside keptInside
	// requestsUnread are the test cases of the set RunTestSet is running
	// whose request the agent did not say its learn step took
	// (test_request_read.go).
	requestsUnread requestsUnread
	// absentNotApplied tracks whether the current test set sent non-empty
	// absent agent-header rules to an agent that did not acknowledge them.
	absentNotApplied absentNotAppliedState
	// absentHeaderNames tracks whether any /updatemockparams ack in the
	// current test set lacked X-Keploy-Absent-Header-Names: v1 (older agent).
	absentHeaderNames absentHeaderNamesState
	// absentExcused tracks per-set absent header reasons and excused
	// test-response headers for TestReport.ExcusedAbsentHeaders.
	absentExcused absentExcusedState
	// wholeSetIdx indexes the current test set's full mock lookup and test
	// ownership so miss next steps and failure blame lines can name the
	// recording test/mock across the whole set (whole_set_lookup.go).
	wholeSetIdx *wholeSetMockIndex
	// unexercisedMocksByTest records the missing per-test mock names per test
	// in the current test set so warnUnexercisedDependencies folds a PASSED
	// test into the outgoing-call diff table only when every unexercised mock
	// matches a missed call's ClosestMock.
	unexercisedMocksByTest map[string][]string
	// inProcess keeps the in-process fields of the results this run
	// inserts, for the report store's copies read back (inProcessResults).
	inProcess inProcessResults
}

// GetMockMismatchFailures returns a copy of the accumulated mock mismatch failures.
func (r *Replayer) GetMockMismatchFailures() []TestFailure {
	return r.mockMismatchFailures.GetFailures()
}

// GetTestRunID returns the run the latest Start named, the directory of its
// reports: "" until it names one, and for a Start that stopped before it did.
func (r *Replayer) GetTestRunID() string {
	return r.testRunID
}

func NewReplayer(logger *zap.Logger, testDB TestDB, mockDB MockDB, reportDB ReportDB, mappingDB MappingDB, testSetConf TestSetConfig, telemetry Telemetry, instrumentation Instrumentation, storage Storage, config *config.Config) Service {
	instrument := config.Command != ""
	// Decided here, from the config as it is now, and not read again: a caller
	// may change the command after this (enterprise's cloud replay builds the
	// replayer under a placeholder command and then puts the user's back).
	noAgent := runsWithoutAgent(config)
	defaultHook := newHooks(logger, config, instrumentation, noAgent)

	return &Replayer{
		logger:          logger,
		testDB:          testDB,
		mockDB:          mockDB,
		mappingDB:       mappingDB,
		reportDB:        reportDB,
		testSetConf:     testSetConf,
		telemetry:       telemetry,
		instrumentation: instrumentation,
		config:          config,
		instrument:      instrument,
		noAgent:         noAgent,
		hookImpl:        defaultHook,

		completeTestReport:   make(map[string]TestReportVerdict),
		failedTCsBySetID:     make(map[string][]string),
		mockMismatchFailures: NewTestFailureStore(),
	}
}

// SetConsole makes w the run's console (Replayer.console): keploy's CLI sets
// os.Stdout. A program that embeds the replayer sets it only to a place that
// is for the user's eyes alone (its UI), never to a stream its log is written
// from. nil says nothing.
func (r *Replayer) SetConsole(w io.Writer) {
	r.console = w
}

// isK8sPlatformReplay reports whether this replayer runs on the embedded
// Kubernetes/platform auto-replay path rather than the local keploy test CLI.
// CLI runs set Replayer.console (os.Stdout) and never show Recordings-page UI
// instructions; embedded Kubernetes auto-replay leaves console nil and runs
// inside a pod where kubelet sets KUBERNETES_SERVICE_HOST.
func (r *Replayer) isK8sPlatformReplay() bool {
	if r == nil || r.console != nil {
		return false
	}
	return os.Getenv("KUBERNETES_SERVICE_HOST") != ""
}

// canStreamSpilledResults reports whether RunTestSet can spill judged bodies
// during the loop and stream them into InsertReport without ever reading the
// whole set back into Go heap. Only the default *Hooks with --json off
// qualifies; custom hooks and --json stdout output read the full slice back
// and therefore stay resident (identical to main).
func (r *Replayer) canStreamSpilledResults() bool {
	if _, defaultHooks := r.hookImpl.(*Hooks); !defaultHooks {
		return false
	}
	return r.config == nil || !r.config.JSONOutput
}

// out is the run's console (Replayer.console), io.Discard when none is set:
// every line the replayer prints for a person (each test's pass or failure,
// a failure's diff, the summaries) goes there, so one built with defaults
// writes nothing to its process's stdout, which a program that embeds it (a
// k8s proxy) has as its pod's log.
func (r *Replayer) out() io.Writer {
	if r.console == nil {
		return io.Discard
	}
	return r.console
}

// sayReportsTracked says, at WARN, once a run, that git would track the run's
// reports (keploy/reports/<testRunID>), where git can say so (utils.GitIgnores:
// git is installed and the recording is in a work tree): keploy/.gitignore's
// "/reports/" is not enough where a later line of the user's un-ignores it
// ("!reports/"), and a report holds each test's calls whole, beside their
// path tags. The report is written all the same: it is the run's result.
func (r *Replayer) sayReportsTracked(testRunID string) {
	// Said once a run: no git is asked again once it has been said.
	if r.reportsTrackedSaid.Load() {
		return
	}
	run := filepath.Join("reports", testRunID)
	if ignored, known := utils.GitIgnores(r.config.Path, run); !known || ignored || r.reportsTrackedSaid.Swap(true) {
		return
	}
	r.logger.Warn("git does not ignore this run's reports, though keploy/.gitignore lists /reports/: a report holds each test's calls whole, a request's path and a statement's values among them, and git would commit it",
		zap.String("reports", filepath.Join(r.config.Path, run)),
		zap.String("next_step", "remove the .gitignore line that un-ignores keploy/reports (a later \"!\" line), or keep the reports out of what you commit"))
}

// printMockMismatches prints the run's mismatch table on its console
// (TestFailureStore.PrintFailuresTable): nothing with no console.
func (r *Replayer) printMockMismatches() {
	r.mockMismatchFailures.PrintFailuresTable(r.console)
}

// printOutgoingDiffTable prints a deduplicated (TEST, CALL, FIELDS) table on
// the console for passing default-mode runs with outgoing-call diffs.
func (r *Replayer) printOutgoingDiffTable(rows []TestFailure) {
	r.mockMismatchFailures.PrintOutgoingDiffTable(r.console, rows)
}

func (r *Replayer) SetTestHooks(testHooks TestHooks) {
	if testHooks == nil {
		return
	}
	r.hookImpl = testHooks
}

func (r *Replayer) GetTestHooks() TestHooks {
	return r.hookImpl
}

// SetReportDB replaces the report store used by the replayer. Call before
// Start; it is not goroutine-safe. Note that TestCaseReporter.AfterTestCaseRun
// receives *models.TestResult before ReportDB.InsertTestCaseResult is called.
func (r *Replayer) SetReportDB(reportDB ReportDB) {
	if reportDB == nil {
		return
	}
	r.reportDB = reportDB
}

// GetReportDB returns the report store currently installed on the replayer.
// Call before Start; it is not goroutine-safe.
func (r *Replayer) GetReportDB() ReportDB {
	return r.reportDB
}

// SetStoreMocksPrelude forwards p to the replayer's instrumentation when it
// implements models.StoreMocksPreludeSetter, and returns
// models.ErrStoreMocksPreludeUnsupported otherwise.
func (r *Replayer) SetStoreMocksPrelude(p models.StoreMocksPrelude) error {
	setter, ok := r.instrumentation.(models.StoreMocksPreludeSetter)
	if !ok {
		return models.ErrStoreMocksPreludeUnsupported
	}
	setter.SetStoreMocksPrelude(p)
	return nil
}

func (r *Replayer) Start(ctx context.Context) (err error) {

	r.logger.Debug("Starting Keploy replay... Please wait.")
	// A run of keploy test is a session of its own: what its log names by a
	// path tag it names under a key drawn now, carried in ctx
	// (models.LogKeySession), which no other run's tag agrees with, in this
	// process (a program that embeds the replayer runs many) or another; or
	// under the session ctx carries, one its embedder began for the run.
	ctx = models.EnsureLogKeySession(ctx)

	// The run's own teardown scope: what keploy sees its stops do (the
	// agent's, the app's, the daemons', a compose project's down) moves it,
	// and the run's drains below wait while it moves.
	ctx, teardown := utils.NewTeardownScope(ctx)
	// The pid of the application keploy starts (a native command's), for a
	// wait on it to name the ports it listens on (pkg.SayStillWaiting).
	ctx = utils.WithAppPID(ctx)

	// The exit code, recorded on EVERY way out of this function.
	//
	// There are nine returns and exactly one of them used to record the run:
	// the ordinary end of the loop. A user abort returned nil; a cancelled
	// context returned the context's error; and a run that never got as far
	// as the loop -- no test sets recorded, the report store unreadable, the
	// agent not coming up -- returned an error that goes nowhere, because
	// `keploy test` swallows Start's error and hands cobra a nil (cli/test.go)
	// so that a failure already reported is not printed a second time with a
	// usage dump. utils.ErrCode is therefore the ONLY thing left that can make
	// the process exit non-zero, and none of those paths set it: a suite
	// already red and then interrupted, and a CI job whose tests were never
	// recorded, both exited 0.
	//
	// Registered at the TOP and driven off the named return, so it covers the
	// returns that happen before there is any verdict to speak of, and so the
	// next early return added here cannot forget it.
	//
	// parentCtx is the context as passed into Start — canceled only by a
	// real user interrupt (SIGINT via utils.NewCtx). The errgroup-derived
	// ctx below additionally cancels on ANY goroutine error, so it must NOT
	// be used to detect user-abort: doing so would suppress TestRunAborted
	// for exactly the internal graceful-abort paths this telemetry targets.
	//
	// Captured before this defer, which reads it: `g, ctx :=` below reassigns
	// ctx in this same scope, and the teardown defer cancels that one before
	// this defer runs. Pinned by TestStartThatRunsNoTestExitsNonZero.
	parentCtx := ctx
	testRunResult := true
	// verdictReached: the loop over the selected test sets ended, every set
	// with its status, or the round ended on one's: the run has its verdict,
	// and a stop after it (the summary, coverage, the run's hooks, the
	// teardown) takes nothing from it.
	verdictReached := false
	// Marks of tests with no verdict are this run's, read by the exit code
	// below on every way out, the earliest included.
	r.forgetNoVerdicts()
	r.resetExactRunNotice()
	// So are the run's id, its totals, reports and failures, and the test
	// sets whose misses it could not attribute, which its getters, exit code
	// and end read: all cleared here, before the exit code's defer is
	// registered. The run id stays "" until this Start names its run, just
	// before its first test set.
	r.testRunID, r.testRunTestSets = "", nil
	r.forgetUnattributed()
	r.completeTestReportMu.Lock()
	r.completeTestReport = make(map[string]TestReportVerdict)
	r.totalTests, r.totalTestPassed, r.totalTestFailed, r.totalTestObsolete, r.totalTestIgnored, r.totalUncertainAnswers = 0, 0, 0, 0, 0, 0
	r.consumedMockNames = make(map[string]struct{})
	r.totalTestTimeTaken = 0
	r.refusedSets = nil
	r.completeTestReportMu.Unlock()
	r.forgetQuarantined()
	r.earlierSetCalls.reset()
	r.earlierSetLosses.reset()
	r.setSessionRun = newSetSessionRun()
	r.reportsTrackedSaid.Store(false)
	r.failedTCsBySetID = make(map[string][]string)
	r.passedTCsBySetID = make(map[string][]string)
	callUnmatchedBySetID := make(map[string]bool)
	r.mockMismatchFailures = NewTestFailureStore()
	defer func() { r.armStartExitCode(stoppedByItsUser(parentCtx), err, testRunResult, verdictReached) }()

	// A mock.real keploy cannot read is refused before anything runs (proven
	// switch only). This run's first push starts the agent's REAL
	// bookkeeping afresh.
	if err := realclient.Check(r.mockReal()); err != nil {
		utils.LogError(r.logger, err, "keploy cannot read keploy.yml mock.real")
		return err
	}
	r.realPushed.Store(false)
	if r.noAgent && len(r.mockReal()) > 0 {
		r.logger.Info("this run reaches the app at its base path with no keploy agent, so mock.real is not checked: no REAL rows, and no destination is required to be reached")
	}

	// creating error group to manage proper shutdown of all the go routines and to propagate the error to the caller
	g, ctx := errgroup.WithContext(ctx)
	ctx, cancel := context.WithCancel(context.WithValue(ctx, models.ErrGroupKey, g))

	setupErrGrp, _ := errgroup.WithContext(ctx)
	setupCtx := context.WithoutCancel(ctx)
	setupCtx, setupCtxCancel := context.WithCancel(setupCtx)
	setupCtx = context.WithValue(setupCtx, models.ErrGroupKey, setupErrGrp)

	var hookCancel context.CancelFunc
	var stopReason = runCompletedReason
	// summaryEmitted flips true once the normal TestRun summary fires. If the
	// run stops gracefully before that (setup/instrument failure), the defer
	// emits a TestRunAborted with the categorized reason instead.
	var summaryEmitted bool

	// defering the stop function to stop keploy in case of any error in record or in case of context cancellation
	defer func() {
		select {
		case <-parentCtx.Done():
			break
		default:
			r.logger.Info("stopping Keploy", zap.String("reason", stopReason))
			// Keploy-initiated (not user Ctrl+C, which lands in the
			// parentCtx.Done case above) graceful stop before any run summary
			// was emitted — record why so the replay funnel can see where test
			// runs die on setup. Graceful only; hard crashes are covered by
			// Sentry. parentCtx (not the errgroup ctx) is checked so internal
			// goroutine errors don't masquerade as user interrupts.
			if !summaryEmitted {
				r.telemetry.TestRunAborted(stopReason)
				if s, ok := r.telemetry.(interface{ Shutdown() }); ok {
					s.Shutdown()
				}
			}
		}

		// Notify the agent that we are shutting down gracefully. It covers early exits before RunTestSet runs
		// and shutdown paths where the per‑test‑set defer doesn’t execute (or never starts).
		// Bound it: context.Background() with no deadline meant an up-but-unresponsive
		// agent (common while it is still booting under CPU contention) could block this
		// POST — and therefore the whole teardown, which is the path SIGINT takes — forever.
		notifyCtx, notifyCancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := r.instrumentation.NotifyGracefulShutdown(notifyCtx); err != nil {
			r.logger.Debug("failed to notify agent of graceful shutdown", zap.Error(err))
		}
		notifyCancel()

		if hookCancel != nil {
			hookCancel()
		}
		cancel()
		// Bounded drain: a setup/run goroutine that wedges under contention and does
		// not observe cancel() must not be able to block this teardown forever, or
		// SIGINT (which runs through this same defer) is swallowed and the process
		// hangs until an external SIGKILL. Bounded by the run's teardown making
		// no progress, not by a time: a stop of the agent that keeps reporting
		// its steps, past any number of seconds, is never cut (teardownDrain).
		if err := r.teardownDrain("replay", g, teardownDrainStall, teardown); err != nil {
			utils.LogError(r.logger, err, "failed to stop replaying")
		}

		setupCtxCancel()
		if err := r.teardownDrain("replay-setup", setupErrGrp, teardownDrainStall, teardown); err != nil {
			utils.LogError(r.logger, err, "failed to stop replaying")
		}
	}()

	httpMatcher.WarnEndpointNoiseProblems(r.logger, r.config.Test.GlobalNoise.Endpoints)

	testSetIDs, err := r.testDB.GetAllTestSetIDs(ctx)
	if err != nil {
		stopReason = fmt.Sprintf("failed to get all test set ids: %v", err)
		utils.LogError(r.logger, err, stopReason)
		return fmt.Errorf("%s", stopReason)
	}

	if len(testSetIDs) == 0 {
		recordCmd := models.HighlightGrayString("keploy record")
		errMsg := fmt.Sprintf("No test sets found in the keploy folder. Please record testcases using %s command", recordCmd)
		utils.LogError(r.logger, err, errMsg)
		// Ran `keploy test` before any tests were recorded — a distinct
		// funnel signal, so surface it via the categorized stop reason
		// rather than letting the default "completed" mask it.
		stopReason = "no test sets found"
		return fmt.Errorf("%s", errMsg)
	}

	// The test sets this run replays, refused before anything starts when
	// one it is asked for is not recorded.
	selectedSets, err := r.selectTestSets(testSetIDs)
	if err != nil {
		stopReason = "a selected test set is not recorded"
		return err
	}
	r.logger.Info("Test Sets to be Replayed", zap.Strings("testSets", selectedSets))

	// The base path is read once, here, before any test is sent anywhere: one
	// keploy cannot read is put in no test's URL, and leaves every test going
	// to the address it was recorded at, or to test.host.
	if basePath := r.config.Test.BasePath; basePath != "" {
		if _, err := parseBasePath(basePath); err != nil {
			// The reason goes out as telemetry too, so it leaves out the base
			// path itself, which names a host of the user's.
			stopReason = "cannot read the base path"
			utils.LogError(r.logger, err, "cannot replay against the base path",
				zap.String("next_step", "write --base-path / test.basePath as an http or https URL with a host, as in http://localhost:8080 or https://staging.example.com/api, or as a path prefix such as /api"))
			return fmt.Errorf("cannot replay against the base path: %w", err)
		}
	}

	testRunID, err := r.GetNextTestRunID(ctx)
	if err != nil {
		stopReason = fmt.Sprintf("failed to get next test run id: %v", err)
		utils.LogError(r.logger, err, stopReason)
		return fmt.Errorf("%s", stopReason)
	}

	var language models.Language
	var executable string
	// only find language to calculate coverage if instrument is true
	if r.instrument {
		language, executable = utils.DetectLanguage(r.logger, r.config.Command)
		// if language is not provided and language detected is known
		// then set the language to detected language
		if r.config.Test.Language == "" {
			if language == models.Unknown {
				r.logger.Debug("failed to detect language, skipping coverage calculation. please use --language to manually set the language")
				r.config.Test.SkipCoverage = true
			} else {
				r.logger.Debug(fmt.Sprintf("%s language detected. please use --language to manually set the language if needed", language))
			}
			r.config.Test.Language = language
		} else if language != r.config.Test.Language && language != models.Unknown {
			utils.LogError(r.logger, nil, "language detected is different from the language provided")
			r.config.Test.SkipCoverage = true
		}
	}

	r.logger.Debug("language detected", zap.String("language", r.config.Test.Language.String()), zap.String("executable", executable))

	var cov coverage.Service
	switch r.config.Test.Language {
	case models.Go:
		cov = golang.New(ctx, r.logger, r.reportDB, r.config.Command, r.config.Test.CoverageReportPath, r.config.CommandType)
	case models.Python:
		// if the executable is not starting with "python" or "python3" then skipCoverage
		if !strings.HasPrefix(executable, "python") && !strings.HasPrefix(executable, "python3") {
			r.logger.Debug("python command not python or python3, skipping coverage calculation")
			r.config.Test.SkipCoverage = true
		}
		cov = python.New(ctx, r.logger, r.reportDB, r.config.Command, executable)
	case models.Javascript:
		cov = javascript.New(ctx, r.logger, r.reportDB, r.config.Command)
	case models.Java:
		cov = java.New(ctx, r.logger, r.reportDB, r.config.Command, r.config.Test.JacocoAgentPath, executable)
	default:
		r.config.Test.SkipCoverage = true
	}
	if !r.config.Test.SkipCoverage {
		if utils.CmdType(r.config.CommandType) == utils.Native {
			r.config.Command, err = cov.PreProcess(r.config.Test.DisableLineCoverage)

			if err != nil {
				r.config.Test.SkipCoverage = true
			}
		}
		err = os.Setenv("CLEAN", "true") // related to javascript coverage calculation
		if err != nil {
			r.config.Test.SkipCoverage = true
			r.logger.Debug("failed to set CLEAN env variable, skipping coverage calculation", zap.Error(err))
		}
	}

	// Instrument will load the hooks and start the proxy
	inst, err := r.Instrument(ctx)
	if err != nil {
		stopReason = fmt.Sprintf("failed to instrument: %v", err)
		utils.LogError(r.logger, err, stopReason)
		if ctx.Err() == context.Canceled {
			return err
		}
		// Unlike the cancelled run's return above and a failed test set's
		// below, this return is flat (#4792), so the code the setup's failure
		// is tagged with (an agent that lacked privileges: 3) is armed here,
		// while the tag is still in hand; armRunExitCode keeps it.
		utils.SetExitCodeOnce(utils.ExitCodeFor(err))
		return fmt.Errorf("%s", stopReason)
	}

	hookCancel = inst.HookCancel

	// Hoist cmdType up to before the test-set loop so the one-shot
	// user-app spawn below can read it. The original assignment that
	// lived just above the for-range over testSets is removed (kept
	// in a single canonical location here).
	cmdType := utils.CmdType(r.config.CommandType)

	// The agent is up, and the application it serves has not started (not
	// even the --keep-app-alive one below): the run's refused PID map inserts
	// are counted from here. A compose agent comes up with its project, in
	// RunTestSet, which marks it there.
	r.pidMarked, r.lossMarked = false, false
	r.lossRunBase, r.lossRunBaseSet = nil, false
	r.lossAppBase, r.lossAppRunsOn, r.lossAppRunsOnWhy, r.lossAppKept = nil, false, "", ""
	r.lossRunStart, r.lossRunStartSet = nil, false
	r.lossLastAgent, r.lossAgent, r.lossBasesAgent = "", "", ""
	if r.instrument && cmdType != utils.DockerCompose {
		r.markPIDMaps(ctx)
		r.appStartsAnew() // the run's first application starts after it
	}

	// --keep-app-alive: start the user app ONCE on the outer errgroup
	// so its lifecycle is tied to the whole replay run rather than a
	// single test-set. The per-test-set RunApplication spawn (and its
	// sibling NotifyGracefulShutdown notify) below is gated off via
	// the existing `serveTest` parameter on RunTestSet — we pass
	// `effectiveKeepAlive` as that parameter at the call site (line
	// ~480). Keeps long-lived TCP connections (asyncpg pool, HikariCP,
	// etc.) warm across the test-set boundary — the precondition the
	// cross-test-set session/startup-tier staleness bugs in
	// keploy/integrations#203 need to surface.
	//
	// Supported command types: docker-compose, docker-run,
	// docker-start, native. All of them ultimately call
	// r.instrumentation.Run(ctx, opts) — the only difference is what
	// child command runs — so the same one-shot spawn pattern works
	// for every cmdType. cmdType == Empty (no -c) means there is no
	// user application to manage; the same gate ALSO suppresses
	// passing serveTest=true to RunTestSet (which would otherwise skip
	// the per-test-set RunApplication path and leave the app
	// unstarted), and the per-test-set waitForAppReady skip below
	// stays armed only when the one-shot spawn actually fired.
	// Single computed predicate so all three gates move together.
	//
	// Docker-compose replay reuses the stack across test-sets BY DEFAULT (when
	// mocking is on): otherwise keploy tears down + recreates the whole
	// agent+app+network+volumes for every test-set, multiplying docker-daemon
	// create/destroy churn N-fold and re-paying a per-test-set agent-readiness
	// window — under loaded CI that churn is what blows past the readiness
	// timeout. The agent is reused safely: each test-set's mocks are re-scoped
	// in-band per set (MockOutgoing→ResetForReplaySession, StoreMocks,
	// SendMockFilterParamsToAgent), the same contract the runner already relies
	// on. Gated on Mocking so a replay against a real (unmocked) dependency —
	// where surviving app state across the boundary could change expected
	// before-state — still restarts per test-set. An explicit --keep-app-alive
	// keeps working unchanged (OR can only widen).
	composeReuse := cmdType == utils.DockerCompose && r.config.Test.Mocking
	effectiveKeepAlive := (r.config.Test.KeepAppAlive || composeReuse) && r.instrument && cmdType != utils.Empty

	// Records a --keep-app-alive app failure so the run can exit non-zero on
	// it. The errgroup alone cannot do that: nothing ever calls g.Wait(), so
	// the error this goroutine returns is collected by no one, and the exit
	// code is carried by utils.ErrCode rather than by Start's return value.
	var keepAliveAppErr atomic.Pointer[models.AppError]

	// This run's last set, and its final attempt, are this run's alone.
	r.keepAliveStop, r.noLaterSetRuns, r.noSetFollows, r.finalAttempt = nil, false, false, false
	r.composeAppStopped = false
	if effectiveKeepAlive {
		// Under the proven switch the app runs under a context of its own,
		// so the last set's end can stop it, and wait for it, before its
		// read (P101-c), as a set stops the app it started (P101-b).
		kaCtx, stopKeepAlive, keepAliveRan := keepAliveStopper(ctx, cmdType, func(ctx context.Context, exited <-chan struct{}) bool {
			return r.awaitAppExit(ctx, exited, teardown, "replay", teardownDrainStall)
		})
		r.keepAliveStop = stopKeepAlive
		g.Go(func() error {
			var appErr models.AppError
			defer func() { keepAliveRan(appErr) }()
			defer utils.Recover(r.logger)
			appErr = r.RunApplication(kaCtx, models.RunOptions{
				AppCommand: r.config.Command,
			})
			// Two outcomes that are NOT failures from the replay's
			// point of view:
			//   1. Zero-value AppError: RunApplication returned cleanly.
			//   2. ErrCtxCanceled: ctx was cancelled (normal end-of-run
			//      teardown — the outer Start() defers a graceful
			//      shutdown notify; the app exits as a consequence).
			// Either case → return nil; errgroup keeps the run alive.
			if appErr == (models.AppError{}) || appErr.AppErrorType == models.ErrCtxCanceled {
				return nil
			}
			// Anything else is an app startup / crash failure. Propagate
			// it back through the errgroup so g.Wait() at the bottom of
			// Start() surfaces the cause as the run's exit reason and
			// any sibling goroutine listening on the errgroup-derived
			// context unblocks. Logging the failure here too because
			// errgroup only ever returns the FIRST error — if the test
			// loop trips on a parallel error first, the actionable
			// next_step that explains WHY tests started failing en
			// masse would otherwise be hidden.
			utils.LogError(r.logger, fmt.Errorf("user application failed under --keep-app-alive: %v", appErr),
				applicationFailedToRunLogMessage,
				zap.String("kind", string(appErr.AppErrorType)),
				zap.Any("err", appErr),
				zap.String("next_step",
					"the user application started by --keep-app-alive exited or failed to start during the replay run. "+
						"Check the application's own logs (the -c command's stdout/stderr is captured by keploy) for the root cause. "+
						"Common causes: image build failure, port already in use, missing env var, dependency container crash-looped. "+
						"If the app is expected to manage its own lifecycle across test-sets, drop --keep-app-alive and let keploy "+
						"restart it per test-set instead."))
			keepAliveAppErr.Store(&appErr)
			return appErr
		})
	}

	var testSetResult bool
	abortTestRun := false
	// setStops: in their order, the reasons of the run's sets whose
	// application exited (haltedRunReason), the one that stopped the run or
	// those the run went on past (docker compose, a stack per set), and of
	// the set whose internal error stopped it (internalErrRunReason). The
	// run's stop names them (runStopReason), each set once (noteSetStop).
	var setStops []string
	setStopAt := map[string]int{}
	// setStopLogs is, by set, the application's last log lines keploy took
	// at the exit its entry of setStops names (haltedExit), noted with it:
	// none for an internal error's.
	setStopLogs := map[string]string{}
	r.afterTestRunCalled = false
	var flakyTestSets []string
	// haltFlakyTestSets are the sets flaky for a halt: their application
	// halted on one attempt and ran to a verdict on another. They are listed
	// apart from flakyTestSets, whose closing line sends the user to
	// --must-pass: --must-pass removes no test case for a halted attempt.
	var haltFlakyTestSets []string
	var testSets []string
	runDomainSet := telemetry.NewDomainSet()
	r.runDomainSet = runDomainSet
	testSets = selectedSets
	// cmdType is hoisted above the one-shot RunApplication block; the
	// original assignment that lived here is removed to keep a single
	// canonical declaration.
	r.testRunTestSets = testSets
	r.testRunID = testRunID
	startedTestSets := make([]string, 0, len(testSets))
	defer func() {
		clearCtx := context.WithoutCancel(ctx)
		for _, ts := range startedTestSets {
			r.reportDB.ClearTestCaseResults(clearCtx, testRunID, ts)
		}
	}()
	r.firstRun = true
	r.keptAppWaited = false
	r.clearKeptAppNeverReady()
	// What the run's last set does is done by the last set that runs
	// (noLaterSetRuns), not by the last set by its place: a later set that
	// is wholly ignored or has no test case returns before it begins its
	// session on the agent, and runs nothing of the app's. Done after it,
	// the application kept across sets, by --keep-app-alive or in a docker
	// compose stack reused across them, would stop in the run's teardown,
	// after every read, in no verdict, nor in the report's read of the calls
	// the app made after its last test (P101-c, stopForSetEndRead); and no
	// test case would carry KEPLOY-LAST-TESTCASE. The run's AfterTestRun is
	// not among them: it reads every set's report, so it waits for the last
	// set by its place (noSetFollows).
	lastRuns := r.lastSetThatRuns(ctx, testSets)
	for i, testSet := range testSets {
		startedTestSets = append(startedTestSets, testSet)
		var backupCreated bool
		testSetResult = false

		err := r.hookImpl.BeforeTestSetRun(ctx, testSet)
		if err != nil {
			stopReason = fmt.Sprintf("failed to run before test hook: %v", err)
			utils.LogError(r.logger, err, stopReason)
			if ctx.Err() == context.Canceled {
				return err
			}
			return fmt.Errorf("%s", stopReason)
		}

		if !r.config.Test.SkipCoverage {
			err = os.Setenv("TESTSETID", testSet) // related to java coverage calculation
			if err != nil {
				r.config.Test.SkipCoverage = true
				r.logger.Debug("failed to set TESTSETID env variable, skipping coverage calculation", zap.Error(err))
			}
		}

		r.noLaterSetRuns = i >= lastRuns
		r.noSetFollows = i == len(testSets)-1
		// Mirror of noLaterSetRuns but for the first-testset boundary:
		// the first set to reach the application's wait, not the set
		// at index 0 (keptAppWaited). Set BEFORE the RunTestSet call so
		// the waitForAppReady call sites in RunTestSet observe the
		// right value. Reset only at the top of this iteration (so a
		// flaky-retry attempt within the SAME iteration still observes
		// the same value).
		r.isFirstTestSet = !r.keptAppWaited

		r.completeTestReportMu.RLock()
		initTotal := r.totalTests
		initPassed := r.totalTestPassed
		initFailed := r.totalTestFailed
		initObsolete := r.totalTestObsolete
		initIgnored := r.totalTestIgnored
		initUncertainAnswers := r.totalUncertainAnswers
		initTimeTaken := r.totalTestTimeTaken
		// Snapshot a copy of the run-level distinct mock set so per-attempt
		// additions can be reverted on retry just like the int totals above.
		initConsumedMockNames := make(map[string]struct{}, len(r.consumedMockNames))
		for k := range r.consumedMockNames {
			initConsumedMockNames[k] = struct{}{}
		}
		r.completeTestReportMu.RUnlock()

		var initialFailedTCs map[string]bool
		flaky := false // only be changed during replay with --must-pass flag set
		// The refused test cases --must-pass keeps are said once per set.
		keptRefused := false
		// halt is the set's first attempt its application halted, and ran its
		// first that ran to a verdict (PASSED or FAILED); n is 0 for none. A
		// set with both is flaky, whatever its failed tests (flaky check).
		var halt, ran setAttempt
		r.completeTestReportMu.Lock()
		r.setRefusal = nil
		r.completeTestReportMu.Unlock()
		for attempt := 1; attempt <= int(r.config.Test.MaxFlakyChecks); attempt++ {

			// clearing testcase from map is required for 2 reasons:
			// 1st: in next attempt, we need to append results in a fresh array,
			// rather than appending in the old array which would contain outdated tc results.
			// 2nd: in must-pass mode, we delete the failed testcases from the map
			// if the array has some failed testcases, which has already been removed, then not cleaning
			// the array would mean deleting the already deleted failed testcases again (error).
			r.reportDB.ClearTestCaseResults(ctx, testRunID, testSet)

			// overwrite with values before testset run, so after all reruns we don't get a cummulative value
			// gathered from rerunning, instead only metrics from the last rerun would get added to the variables.
			r.completeTestReportMu.Lock()
			r.totalTests = initTotal
			r.totalTestPassed = initPassed
			r.totalTestFailed = initFailed
			r.totalTestObsolete = initObsolete
			r.totalTestIgnored = initIgnored
			r.totalUncertainAnswers = initUncertainAnswers
			r.totalTestTimeTaken = initTimeTaken
			// Re-clone from the snapshot so the next RunTestSet attempt
			// mutates a fresh per-attempt copy without polluting the
			// preserved snapshot for any further retry.
			r.consumedMockNames = make(map[string]struct{}, len(initConsumedMockNames))
			for k := range initConsumedMockNames {
				r.consumedMockNames[k] = struct{}{}
			}
			r.setRefusal = nil
			r.completeTestReportMu.Unlock()

			r.logger.Info("running", zap.String("test-set", models.HighlightString(testSet)), zap.Int("attempt", attempt))
			// serveTest=true reuses the pre-existing gating inside
			// RunTestSet (skips per-test-set RunApplication spawn and
			// NotifyGracefulShutdown). Pass `effectiveKeepAlive` —
			// not the raw config bool — so a `--keep-app-alive` set
			// with `--cmd-type=""` (or with instrument disabled) does
			// NOT skip per-test-set RunApplication while the one-shot
			// spawn was also suppressed; that combination would leave
			// the app entirely unstarted. With this gate the
			// historical per-test-set restart behaviour is preserved
			// whenever the one-shot spawn didn't fire.
			r.setEnd, r.setEndCalls, r.setEndAnswers = nil, nil, nil
			r.setCalls.reset()
			r.setAppExit = models.AppError{}
			// The set's exact plan is this run's: a run that ends before it
			// makes one tells its end hooks no earlier set's shares.
			r.exact = nil
			r.finalAttempt = noAttemptFollows(attempt, r.config.Test)
			testSetStatus, err := r.RunTestSet(ctx, testSet, testRunID, effectiveKeepAlive)
			r.tellSetEnd(testSet, testSetStatus, err)
			// halted is this attempt, when its application halted it.
			var halted setAttempt
			if err != nil {
				if ctx.Err() == context.Canceled {
					// The user's stop ends parentCtx, and the defer names no
					// reason then. Otherwise a goroutine of the run's
					// errgroup ended ctx (the exit of the application
					// --keep-app-alive keeps), and the reason names it.
					stopReason = cancelledRunReason(testSet, err, context.Cause(ctx))
					// The application's exit is what ended ctx: the set
					// halted (before its application accepted a
					// connection, or as its tests ran), and its hooks are
					// told so, and why, as those of a set that ends the
					// run on its status are. A user's stop is no halt.
					r.reportDB.ClearTestCaseResults(ctx, testRunID, testSet)
					if exit := keptAppExit(ctx); exit != (models.AppError{}) {
						if hookErr := r.hookImpl.AfterTestSetRun(WithSetHaltAppLogs(WithSetHalt(ctx, stopReason), exit.AppLogs), testSet, false); hookErr != nil {
							utils.LogError(r.logger, hookErr, "failed to execute after test set run hook", zap.String("testSet", testSet))
						}
					}
					return err
				}
				// DockerCompose: when the user-app container exits,
				// compose's --abort-on-container-exit cancels our inner
				// runTestSetCtx. RunTestSet then returns one of three
				// statuses depending on which goroutine wins the race —
				// AppHalted, FaultUserApp, or UserAbort (the last one
				// happens at line ~964 when the ctx-Done select case
				// fires before the appErr-status mapping). The outer
				// ctx is intact (we already early-returned above if it
				// was), so all three are recoverable: the next test set
				// builds a fresh compose. Other errors still abort.
				if cmdType == utils.DockerCompose &&
					(testSetStatus == models.TestSetStatusAppHalted ||
						testSetStatus == models.TestSetStatusFaultUserApp ||
						testSetStatus == models.TestSetStatusUserAbort) {
					utils.LogError(r.logger, err,
						"test set failed because the app exited; continuing to next test set",
						zap.String("test-set", testSet),
						zap.String("status", string(testSetStatus)))
					setStops = noteSetStop(setStops, setStopAt, testSet, haltedRunReason(testSet, testSetStatus, r.setAppExit, err))
					setStopLogs[testSet] = haltedExit(r.setAppExit, err).AppLogs
					testSetResult = false
					testRunResult = false
					break
				}
				stopReason = fmt.Sprintf("failed to run test set: %v", err)
				utils.LogError(r.logger, err, stopReason)
				r.reportDB.ClearTestCaseResults(ctx, testRunID, testSet)
				// Wrapped, not rebuilt from stopReason: a caller tells an
				// agent too old for the mock stream by its cause
				// (models.ErrAgentPredatesMockStream).
				return fmt.Errorf("failed to run test set: %w", err)
			}
			switch testSetStatus {
			case models.TestSetStatusAppHalted, models.TestSetStatusFaultUserApp:
				testSetResult = false
				// The exit of the application kept across the run's sets
				// (--keep-app-alive, or the stack docker compose keeps) ended
				// the run's context: no set can run after it, under compose
				// too, whose halted set the run otherwise goes on past on a
				// stack of its own. Either way the run's stop names the halt.
				abortTestRun = shouldAbortTestRun(testSetStatus, cmdType) || keptAppExit(ctx) != (models.AppError{})
				halted = setAttempt{n: attempt, status: testSetStatus, why: haltedRunReason(testSet, testSetStatus, r.setAppExit, nil)}
				setStops = noteSetStop(setStops, setStopAt, testSet, halted.why)
				setStopLogs[testSet] = r.setAppExit.AppLogs
				halt = halt.orFirst(halted)
			case models.TestSetStatusInternalErr:
				testSetResult = false
				abortTestRun = abortAfterTestSet(testSetStatus, cmdType, r.notJudged(testSet))
				// The run's stop names the internal error that stopped it. A
				// set only not judged does not stop it: its report says why.
				if abortTestRun {
					setStops = noteSetStop(setStops, setStopAt, testSet, internalErrRunReason(testSet, r.setInternalErr, r.setAppExit))
					delete(setStopLogs, testSet)
				}
			case models.TestSetStatusUserAbort:
				// A Ctrl+C does not un-fail the tests that already ran, nor
				// pass a test that got no verdict before it: the defer at
				// the top of Start records them.
				//
				// It stays a nil return. With the proven switch off a run
				// interrupted with nothing wrong yet, once a test got its
				// verdict, still exits 0 -- cancelled is not failed, and that
				// is the contract the rest of the CLI is built on (the
				// enterprise binary reads its own `interrupted` reason for
				// the same distinction). A run stopped before any test got a
				// verdict tested nothing, and exits 128+N, and under the
				// switch so does any run stopped before its verdict
				// (armStoppedRunExitCode).
				r.reportDB.ClearTestCaseResults(ctx, testRunID, testSet)
				return nil
			case models.TestSetStatusFailed:
				testSetResult = false
				ran = ran.orFirst(setAttempt{n: attempt, status: testSetStatus})
			case models.TestSetStatusPassed:
				testSetResult = true
				ran = ran.orFirst(setAttempt{n: attempt, status: testSetStatus})
			case models.TestSetStatusIgnored:
				testSetResult = false
			case models.TestSetStatusNoTestsToRun:
				testSetResult = false
			}

			if testSetStatus != models.TestSetStatusIgnored {
				testRunResult = testRunResult && testSetResult
				if abortTestRun {
					break
				}
			} else if provenswitch.On() {
				// An IGNORED set has nothing a flaky check could find, and a
				// set IGNORED under the switch ran its app to find none of its
				// tests had a verdict: another attempt only runs it again.
				// (Without the switch an IGNORED set is one the run skips
				// whole, which starts nothing.)
				break
			}

			var (
				failedTcIDs      []string
				passedTcIDs      []string
				mustPassDelete   []string
				mustPassRefused  []string
				hasCallUnmatched bool
				verdictErr       error
			)
			if !r.config.Test.MustPass {
				if vr, ok := r.reportDB.(TestCaseVerdictIDsReader); ok {
					if cu, hasCU := r.reportDB.(TestCaseCallUnmatchedReader); hasCU {
						failedTcIDs, passedTcIDs, verdictErr = vr.GetTestCaseVerdictIDs(ctx, testRunID, testSet)
						if verdictErr == nil {
							hasCallUnmatched, verdictErr = cu.HasCallUnmatchedFailure(ctx, testRunID, testSet)
						}
					} else if rr, ok := r.reportDB.(TestCaseResultRanger); ok {
						verdictErr = rr.RangeTestCaseResults(ctx, testRunID, testSet, func(res *models.TestResult) error {
							switch res.Status {
							case models.TestStatusFailed:
								failedTcIDs = append(failedTcIDs, res.TestCaseID)
								if slices.Contains(res.FailureInfo.Category, models.CallUnmatched) {
									hasCallUnmatched = true
								}
							case models.TestStatusPassed:
								passedTcIDs = append(passedTcIDs, res.TestCaseID)
							}
							return nil
						})
					} else {
						var tcResults []models.TestResult
						tcResults, verdictErr = r.reportDB.GetTestCaseResults(ctx, testRunID, testSet)
						if verdictErr == nil {
							failedTcIDs = getFailedTCs(tcResults)
							passedTcIDs = getPassedTCs(tcResults)
							for _, tc := range tcResults {
								if tc.Status == models.TestStatusFailed && slices.Contains(tc.FailureInfo.Category, models.CallUnmatched) {
									hasCallUnmatched = true
									break
								}
							}
						}
					}
				} else if rr, ok := r.reportDB.(TestCaseResultRanger); ok {
					verdictErr = rr.RangeTestCaseResults(ctx, testRunID, testSet, func(res *models.TestResult) error {
						switch res.Status {
						case models.TestStatusFailed:
							failedTcIDs = append(failedTcIDs, res.TestCaseID)
							if slices.Contains(res.FailureInfo.Category, models.CallUnmatched) {
								hasCallUnmatched = true
							}
						case models.TestStatusPassed:
							passedTcIDs = append(passedTcIDs, res.TestCaseID)
						}
						return nil
					})
				} else {
					var tcResults []models.TestResult
					tcResults, verdictErr = r.reportDB.GetTestCaseResults(ctx, testRunID, testSet)
					if verdictErr == nil {
						failedTcIDs = getFailedTCs(tcResults)
						passedTcIDs = getPassedTCs(tcResults)
						for _, tc := range tcResults {
							if tc.Status == models.TestStatusFailed && slices.Contains(tc.FailureInfo.Category, models.CallUnmatched) {
								hasCallUnmatched = true
								break
							}
						}
					}
				}
			} else {
				if mpr, ok := r.reportDB.(TestCaseMustPassVerdictsReader); ok {
					if cu, hasCU := r.reportDB.(TestCaseCallUnmatchedReader); hasCU {
						failedTcIDs, passedTcIDs, mustPassDelete, mustPassRefused, verdictErr = mpr.GetTestCaseMustPassVerdicts(ctx, testRunID, testSet)
						if verdictErr == nil {
							hasCallUnmatched, verdictErr = cu.HasCallUnmatchedFailure(ctx, testRunID, testSet)
						}
					} else if rr, ok := r.reportDB.(TestCaseResultRanger); ok {
						verdictErr = rr.RangeTestCaseResults(ctx, testRunID, testSet, func(res *models.TestResult) error {
							switch res.Status {
							case models.TestStatusFailed:
								failedTcIDs = append(failedTcIDs, res.TestCaseID)
								if slices.Contains(res.FailureInfo.Category, models.CallUnmatched) {
									hasCallUnmatched = true
								}
								if refusedUnsent(*res) || notFoundUnsent(*res) {
									mustPassRefused = append(mustPassRefused, res.TestCaseID)
								} else {
									mustPassDelete = append(mustPassDelete, res.TestCaseID)
								}
							case models.TestStatusPassed:
								passedTcIDs = append(passedTcIDs, res.TestCaseID)
							}
							return nil
						})
					} else {
						var tcResults []models.TestResult
						tcResults, verdictErr = r.reportDB.GetTestCaseResults(ctx, testRunID, testSet)
						if verdictErr == nil {
							failedTcIDs = getFailedTCs(tcResults)
							passedTcIDs = getPassedTCs(tcResults)
							mustPassDelete, mustPassRefused = mustPassDeletions(tcResults)
							for _, tc := range tcResults {
								if tc.Status == models.TestStatusFailed && slices.Contains(tc.FailureInfo.Category, models.CallUnmatched) {
									hasCallUnmatched = true
									break
								}
							}
						}
					}
				} else if rr, ok := r.reportDB.(TestCaseResultRanger); ok {
					verdictErr = rr.RangeTestCaseResults(ctx, testRunID, testSet, func(res *models.TestResult) error {
						switch res.Status {
						case models.TestStatusFailed:
							failedTcIDs = append(failedTcIDs, res.TestCaseID)
							if slices.Contains(res.FailureInfo.Category, models.CallUnmatched) {
								hasCallUnmatched = true
							}
							if refusedUnsent(*res) || notFoundUnsent(*res) {
								mustPassRefused = append(mustPassRefused, res.TestCaseID)
							} else {
								mustPassDelete = append(mustPassDelete, res.TestCaseID)
							}
						case models.TestStatusPassed:
							passedTcIDs = append(passedTcIDs, res.TestCaseID)
						}
						return nil
					})
				} else {
					var tcResults []models.TestResult
					tcResults, verdictErr = r.reportDB.GetTestCaseResults(ctx, testRunID, testSet)
					if verdictErr == nil {
						failedTcIDs = getFailedTCs(tcResults)
						passedTcIDs = getPassedTCs(tcResults)
						mustPassDelete, mustPassRefused = mustPassDeletions(tcResults)
						for _, tc := range tcResults {
							if tc.Status == models.TestStatusFailed && slices.Contains(tc.FailureInfo.Category, models.CallUnmatched) {
								hasCallUnmatched = true
								break
							}
						}
					}
				}
			}
			if verdictErr != nil {
				if r.saysResultsUnread(testSetStatus, testSet) {
					utils.LogError(r.logger, verdictErr, "failed to get testcase results")
				}
				break
			}
			r.failedTCsBySetID[testSet] = failedTcIDs
			r.passedTCsBySetID[testSet] = passedTcIDs
			callUnmatchedBySetID[testSet] = hasCallUnmatched

			// checking for flakiness when --must-pass flag is not set
			// else if --must-pass is set, delete the failed testcases and rerun
			if !r.config.Test.MustPass {
				// populate the map only once at first iteration for flakiness test
				if attempt == 1 {
					initialFailedTCs = make(map[string]bool)
					for _, id := range failedTcIDs {
						initialFailedTCs[id] = true
					}
					continue
				}
				// A set its application halted on one attempt and not on
				// another is flaky, whatever its failed tests: a halt may
				// file none FAILED. Its report is its latest attempt's (PASSED
				// for one that ran clean after the halt), and the halt fails
				// the run, so this line says which attempt halted, and how.
				if halt.n != 0 && ran.n != 0 {
					utils.LogError(r.logger, nil, "the testset is flaky: its application halted on one attempt and ran to a verdict on another, and the halt fails the run whatever that verdict",
						zap.String("testSet", testSet),
						zap.Int("haltedAttempt", halt.n), zap.String("haltedStatus", string(halt.status)), zap.String("halt", halt.why),
						zap.Int("verdictAttempt", ran.n), zap.String("verdictStatus", string(ran.status)),
						zap.String("next_step", "see why the application exited on the halted attempt (its logs in that attempt's output), then run the test-set again"))
					haltFlakyTestSets = append(haltFlakyTestSets, testSet)
					break
				}
				// checking if there is no mismatch in failed testcases across max retries
				// check both length and value
				if len(failedTcIDs) != len(initialFailedTCs) {
					utils.LogError(r.logger, nil, "the testset is flaky, rerun the testset with --must-pass flag to remove flaky testcases", zap.String("testSet", testSet))
					// don't run more attempts if the testset is flaky
					flakyTestSets = append(flakyTestSets, testSet)
					break
				}
				for _, id := range failedTcIDs {
					if _, ok := initialFailedTCs[id]; !ok {
						flaky = true
						utils.LogError(r.logger, nil, "the testset is flaky, rerun the testset with --must-pass flag to remove flaky testcases", zap.String("testSet", testSet))
						break
					}
				}
				if flaky {
					// don't run more attempts if the testset is flaky
					flakyTestSets = append(flakyTestSets, testSet)
					break
				}
				continue
			}

			// this would be executed only when --must-pass flag is set
			// we would be removing failed testcases
			//
			// An attempt its application halted removes none: a test the exit
			// cut short failed for the exit, not for what it checks, and
			// --must-pass would delete it from the set on disk. The next
			// attempt, if any, runs the set again; the halt fails the run.
			if halted.n != 0 {
				r.logger.Warn("--must-pass removes no test case for an attempt the application halted: its tests failed for the exit, not for what they check",
					zap.String("testSet", testSet), zap.Int("attempt", halted.n), zap.String("halt", halted.why))
				continue
			}
			if r.config.Test.MaxFailAttempts == 0 {
				utils.LogError(r.logger, nil, "no. of testset failure occurred during rerun reached maximum limit, testset still failing, increase count of maxFailureAttempts", zap.String("testSet", testSet))
				break
			}
			// A test case refused when its set loaded, or selected and not
			// on disk, was never sent, so there is nothing to remove it
			// for: it is kept, and said.
			failedTcIDs, refusedTcIDs := mustPassDelete, mustPassRefused
			if len(refusedTcIDs) > 0 && !keptRefused {
				keptRefused = true
				r.logger.Warn("--must-pass keeps the test cases refused when their test set loaded, or selected and not in it: they were never sent, so they are not removed, and the set fails until they are mended",
					zap.String("testSet", testSet), zap.Strings("testCaseIDs", refusedTcIDs),
					zap.String("next_step", "do what each one's reason in its report says (edit its placeholder, put a half-written set back, or select only recorded test cases), then run keploy test again"))
			}
			if len(failedTcIDs) == 0 {
				if len(refusedTcIDs) > 0 {
					// Only refusals fail, and no rerun can change one.
					break
				}
				// if no testcase failed in this attempt move to next attempt
				continue
			}

			// No backup, no deletion: a test case removed from a set whose
			// backup failed is a test case the user cannot get back, and every
			// rerun of the set makes that loss likelier. The set keeps its
			// failing test cases and stays failing, so the run says what
			// happened instead of leaving an emptied set behind.
			if !backupCreated {
				if err := r.createBackup(testSet); err != nil {
					utils.LogError(r.logger, err, "--must-pass deletes no test case of a test set it could not back up", zap.String("testSet", testSet),
						zap.String("next_step", "make the backup possible again (a readable test-set directory and a writable .backup under it) and run keploy test again: the failing test cases are kept as they are"))
					break
				}
				backupCreated = true
			}

			r.logger.Info("deleting failing testcases", zap.String("testSet", testSet), zap.Strings("testCaseIDs", failedTcIDs))

			if err := r.testDB.DeleteTests(ctx, testSet, failedTcIDs); err != nil {
				utils.LogError(r.logger, err, "failed to delete failing testcases", zap.String("testSet", testSet), zap.Strings("testCaseIDs", failedTcIDs))
				break
			}
			// The test cases removed leave the set's selection: the next
			// attempt runs what is left of it, and does not fail them as
			// selected and not on disk. A selection they empty leaves the
			// set nothing to run (an empty one would run every test case
			// on disk), so it is not run again.
			if !r.dropDeletedFromSelection(testSet, failedTcIDs) {
				r.logger.Warn("--must-pass removed every test case selected in this test set: it has nothing left to run, so it is not run again, and its last attempt's verdict stands",
					zap.String("testSet", testSet), zap.Strings("removed", failedTcIDs),
					zap.String("next_step", "select other test cases of the set in test.selectedTests in keploy.yml, or record new ones with keploy record"))
				break
			}
			// after deleting rerun it maxFlakyChecks times to be sure that no further testcase fails
			// and if it does then delete those failing testcases and rerun it again maxFlakyChecks times
			r.config.Test.MaxFailAttempts--
			attempt = 0
		}

		// The set's report is already written to disk and flaky / --must-pass
		// checks are done; drop the in-memory TestResult slice so the next set
		// and end-of-run hooks (AfterTestRun in native mode) do not keep every
		// test body live in reportDB.
		r.reportDB.ClearTestCaseResults(ctx, testRunID, testSet)

		// A set the run's stop names (setStops: its application exited, or
		// its internal error stopped the run) has its hooks told it halted,
		// and why (SetHalt), whether the run ends with it or goes on past it
		// (docker compose, a stack per set): a hook that reports each set
		// reports this one as halted for that reason, not as nothing, nor as
		// a difference in the app's answers.
		setEndCtx := ctx
		if at, ok := setStopAt[testSet]; ok {
			setEndCtx = WithSetHaltAppLogs(WithSetHalt(ctx, setStops[at]), setStopLogs[testSet])
		} else if reason := r.neverReadyReason(testSet); reason != "" {
			setEndCtx = WithSetHalt(ctx, reason)
		}
		r.completeTestReportMu.RLock()
		setRefusal := r.setRefusal
		r.completeTestReportMu.RUnlock()
		if setRefusal != nil {
			setEndCtx = WithSetRefusal(setEndCtx, setRefusal)
		}
		if abortTestRun {
			// The set ended the run, and no set runs after it. Its hooks are
			// still told it ended.
			if err := r.hookImpl.AfterTestSetRun(setEndCtx, testSet, false); err != nil {
				utils.LogError(r.logger, err, "failed to execute after test set run hook", zap.String("testSet", testSet))
			}
			break
		}

		err = r.hookImpl.AfterTestSetRun(setEndCtx, testSet, testSetResult)
		if err != nil {
			utils.LogError(r.logger, err, "failed to execute after test set run hook", zap.String("testSet", testSet))
		}

		if i == 0 && !r.config.Test.SkipCoverage {
			err = os.Setenv("CLEAN", "false") // related to javascript coverage calculation
			if err != nil {
				r.config.Test.SkipCoverage = true
				r.logger.Debug("failed to set CLEAN env variable, skipping coverage calculation.", zap.Error(err))
			}
			err = os.Setenv("APPEND", "--append") // related to python coverage calculation
			if err != nil {
				r.config.Test.SkipCoverage = true
				r.logger.Debug("failed to set APPEND env variable, skipping coverage calculation.", zap.Error(err))
			}
		}
	}
	stopReason = runStopReason(stopReason, setStops)
	verdictReached = true
	// A run none of whose tests got a verdict (every test set, or every test,
	// ignored or quarantined) verified nothing, so it does not pass, as a run
	// with no tests to run does not. With the switch on or off: its exit code
	// was 0. A run that failed already says why.
	r.completeTestReportMu.RLock()
	judged := r.totalTestPassed + r.totalTestFailed + r.totalTestObsolete
	failedTestCount := r.totalTestFailed
	r.completeTestReportMu.RUnlock()
	// verifiedNothing: the run fails for this alone, so no mock difference
	// failed it, and its mismatch table (the misses of tests that got no
	// verdict) is not shown as if one had.
	verifiedNothing := false
	if testRunResult && judged == 0 {
		testRunResult, verifiedNothing = false, true
		r.logger.Error("no test ran or got a verdict: every test set, or every test, of this run was ignored, so it verified nothing; the run fails",
			zap.Strings("test_sets", testSets),
			zap.String("next_step", "take a test set or test out of test.ignoredTests (or out of quarantine), or run only the test sets that should run with --test-sets"))
	}
	// A call an earlier set's test made that keploy decided only after that
	// set had ended fails the run: no set's verdict counts it.
	testRunResult = r.passesEarlierSetCalls(testRunResult)
	// So does a capture loss of an earlier set's that the agent found only
	// after that set had ended: that set is not judged.
	testRunResult = r.passesEarlierSetLosses(testRunResult)
	stopReason = finalStopReason(stopReason, stopReasonInput{
		testRunResult:    testRunResult,
		verifiedNothing:  verifiedNothing,
		failedTests:      failedTestCount,
		notJudgedSets:    r.notJudgedSetIDs(),
		hasEarlierCalls:  len(r.earlierSetCalls.failing()) > 0,
		hasEarlierLosses: len(r.earlierSetLosses.all()) > 0,
		keepAliveErr:     keepAliveAppErr.Load(),
	})
	if !r.config.Test.SkipCoverage && r.config.Test.Language == models.Java {
		err = java.MergeAndGenerateJacocoReport(ctx, r.logger)
		if err != nil {
			r.config.Test.SkipCoverage = true
		}
	}

	if len(flakyTestSets) > 0 {
		r.logger.Info("flaky testsets detected, please rerun the specific testsets with --must-pass flag to remove flaky testcases", zap.Strings("testSets", flakyTestSets))
	}
	if len(haltFlakyTestSets) > 0 {
		r.logger.Info("testsets flaky for an application halt detected: --must-pass removes no test case for a halted attempt",
			zap.Strings("testSets", haltFlakyTestSets),
			zap.String("next_step", "see why the application exited on each set's halted attempt (its logs in that attempt's output), then run those test-sets again"))
	}

	testRunStatus := "fail"
	if testRunResult {
		testRunStatus = "pass"
	}

	r.completeTestReportMu.RLock()
	passed := r.totalTestPassed
	failed := r.totalTestFailed
	mocksConsumed := len(r.consumedMockNames)
	r.completeTestReportMu.RUnlock()
	r.telemetry.TestRun(passed, failed, len(testSets), mocksConsumed, testRunStatus, map[string]interface{}{
		"host-domains": runDomainSet.ToSlice(),
	})
	// The run reached its summary; the teardown defer must not also emit a
	// TestRunAborted for this invocation.
	summaryEmitted = true
	// Shutdown is optional: the static Telemetry interface does not require it,
	// but the concrete implementation exposes it for graceful drain of in-flight events.
	if s, ok := r.telemetry.(interface{ Shutdown() }); ok {
		s.Shutdown()
	}

	if !abortTestRun {
		r.printSummary(ctx, testRunResult)
		r.sayUnattributed()
		r.sayKeptInside()

		// Partition recorded mismatches by whether they belong to FAILED tests
		// or to other tests, applying the counting filter (so synthetic DNS
		// misses and MatchPhaseNoRequest connections never noise up the output)
		// and keeping outgoing-call diffs visible even under --disable-mapping
		// and on mixed runs where another test failed.
		//
		// "Some testsets failed due to mock differences." is emitted ONLY in
		// strict mode (where mock/dependency diffs themselves fail tests). In
		// default mode, the verdict is the app's response diff: failed tests'
		// payload diffs stay in the single OUTGOING CALL DIFFS table, and any
		// non-payload failed-test mock block uses neutral wording pointing to
		// each test's response diff.
		if !verifiedNothing {
			anyCallUnmatched := false
			for _, had := range callUnmatchedBySetID {
				if had {
					anyCallUnmatched = true
					break
				}
			}
			r.emitRunMismatches(testRunResult, failedTestCount, anyCallUnmatched)
		}
		coverageData := models.TestCoverage{}
		var err error
		if !r.config.Test.SkipCoverage {
			r.logger.Info("calculating coverage for the test run and inserting it into the report")
			coverageData, err = cov.GetCoverage()
			if err == nil {
				r.logger.Sugar().Infoln(models.HighlightPassingString("Total Coverage Percentage: ", coverageData.TotalCov))
				err = cov.AppendCoverage(&coverageData, testRunID)
				if err != nil {
					utils.LogError(r.logger, err, "failed to update report with the coverage data")
				}

			} else {
				r.logger.Debug("failed to calculate coverage for the test run", zap.Error(err))
			}
		}

		//executing afterTestRun hook, executed after running all the test-sets
		if !r.afterTestRunCalled {
			// Under docker compose without a kept stack, the agent is part
			// of each set's stack and goes down with it, so the run's last
			// set by its place calls this hook at its end, after its
			// report, while its agent is up (RunTestSet, noSetFollows).
			// One that ran nothing (wholly ignored, with no test case, or
			// ended early) leaves no agent to answer here: the run's hooks
			// still run, all but the agent's (withoutAgent).
			hookCtx := ctx
			if cmdType == utils.DockerCompose && r.instrument && !effectiveKeepAlive {
				hookCtx = withoutAgent(ctx)
			}
			err = r.hookImpl.AfterTestRun(hookCtx, testRunID, testSets, coverageData)
			if err != nil {
				utils.LogError(r.logger, err, "failed to execute after test run hook")
			}
		}
	}

	// return non-zero error code so that pipeline processes
	// know that there is a failure in tests
	//
	// SetExitCodeOnce, not a bare assignment: a plain `utils.ErrCode =
	// errCode` also writes ZERO, so a green run wiped a code something else
	// had already armed -- a wrapped runner's own status, or one of Keploy's
	// (utils/exitcodes.go). Arming is one-way here; the defer at the top of
	// Start covers every other way out.
	errCode, runErr := replayRunOutcome(testRunResult, keepAliveAppErr.Load())
	if errCode != 0 {
		utils.SetExitCodeOnce(errCode)
	}
	return runErr
}

// emitRunMismatches prints the end-of-run mock mismatch tables and mapping
// divergence notes, including omission footers whenever failures were dropped
// due to the in-memory store limits.
func (r *Replayer) emitRunMismatches(testRunResult bool, failedTestCount int, anyCallUnmatched bool) {
	failedTests := make(map[[2]string]bool)
	for setID, ids := range r.failedTCsBySetID {
		for _, id := range ids {
			failedTests[[2]string{setID, id}] = true
		}
	}
	passedTests := make(map[[2]string]bool)
	for setID, ids := range r.passedTCsBySetID {
		for _, id := range ids {
			passedTests[[2]string{setID, id}] = true
		}
	}
	mocksFailTests := r.mocksCanFailTests() || anyCallUnmatched
	failedRows, tableUnmatched, mappingOnly := partitionRunMismatches(
		r.mockMismatchFailures.GetFailures(),
		failedTests,
		testRunResult,
		r.config.DisableMapping,
		mocksFailTests,
	)
	if len(failedRows) > 0 {
		msg := "Failed tests also made outgoing calls that did not match the recorded mocks (see each test's response diff for why it failed)."
		if mocksFailTests {
			msg = "Some testsets failed due to mock differences."
		}
		testSets := joinSortedTestSets(failedRows)
		r.logger.Info(msg,
			zap.String("test_sets", testSets),
			zap.String("next_step", failedMismatchNextStepFor(failedRows, r.isK8sPlatformReplay())),
		)
		r.mockMismatchFailures.PrintFailuresTableRows(r.console, failedRows)
	}
	unmadeRows := filterUnmadeNotCoveredByDrifted(r.mockMismatchFailures.GetUnmadeOutgoingCalls(), tableUnmatched)
	if len(unmadeRows) > 0 {
		tableUnmatched = append(tableUnmatched, unmadeRows...)
	}
	if len(tableUnmatched) > 0 {
		warnMsg := outgoingDiffTableWarnMessage(tableUnmatched, passedTests, testRunResult, failedTestCount)
		warnFields := []zap.Field{
			zap.String("test_sets", joinSortedTestSets(tableUnmatched)),
			zap.String("next_step", "Review the outgoing call diffs table below. Add drifting dynamic fields as noise (test.globalNoise), or re-record the test-set with 'keploy record' if the request structure changed."),
		}
		if len(unmadeRows) > 0 {
			warnFields = append(warnFields, zap.Strings("unmade_calls", unmadeCallDescriptions(unmadeRows)))
		}
		r.logger.Warn(warnMsg, warnFields...)
		r.printOutgoingDiffTable(tableUnmatched)
	}
	if len(mappingOnly) > 0 {
		if len(tableUnmatched) == 0 {
			mapMsg := "Tests passed, but some recorded mock mappings diverged."
			if !testRunResult {
				mapMsg = "Some recorded mock mappings diverged."
			}
			r.logger.Warn(mapMsg,
				zap.String("test_sets", joinSortedTestSets(mappingOnly)),
				zap.String("next_step", "Review the mock mapping differences below, or re-record the test-set with 'keploy record' if the outgoing calls changed."),
			)
		}
		r.mockMismatchFailures.PrintMappingDiffs(r.console, mappingOnly)
	}
}

// replayRunOutcome decides how a replay run reports itself: the process exit
// code, and the error Start returns.
//
// Two things make this worth naming rather than inlining.
//
// The exit code does NOT travel through Start's return value — it is carried
// by utils.ErrCode, so returning an error alone would still exit 0.
//
// And an app that died under --keep-app-alive is a failed run even when no
// test reported a failure, which is exactly the case that used to escape.
// testRunResult starts true and is only ever set false by a test-set that
// actually RAN, so an app failing to start leaves it true: zero tests
// execute, the summary reports nothing failed, and keploy exits 0 while
// logging "replay completed successfully". Every CI pipeline downstream reads
// that as a pass. The errgroup was supposed to carry the failure — the
// goroutine's own comment says g.Wait() surfaces it — but nothing in this
// package ever calls g.Wait(), so the error had nowhere to go.
func replayRunOutcome(testRunResult bool, keepAliveAppErr *models.AppError) (int, error) {
	if keepAliveAppErr != nil {
		return 1, fmt.Errorf("user application failed under --keep-app-alive: %v", *keepAliveAppErr)
	}
	if !testRunResult {
		return 1, nil
	}
	return 0, nil
}

// armRunExitCode records a failing run in the process exit code.
//
// Both ways out of Start use it -- the ordinary end of the loop and a user
// abort -- so the two cannot drift. They did: the abort path returned with no
// code at all, throwing away the verdict of every test set that had already
// run.
//
// THREE signals, because none of them covers the others.
//
// runErr is how the early returns -- before any test set has a verdict -- say
// the run did not happen: no tests recorded, the report store unreadable, the
// agent never healthy. `keploy test` throws that error away on purpose, so
// without this it reached nothing at all.
//
// testRunResult is the verdict of the test sets that reached one -- but it is
// folded in AFTER the per-set switch, so on every early return it is missing
// the set that was running. A one-set suite, the common shape, looked green
// however many of its tests had already failed.
//
// failedTests is the running count RunTestSet keeps as each test is judged,
// including for the set that was interrupted. It says nothing about a set
// that failed for a reason other than a test -- an app that never came up,
// no tests to run -- which is what testRunResult is for.
//
// A code already armed is left alone. It is more specific than this one:
// a wrapped runner's own status, or one of Keploy's (utils/exitcodes.go) --
// the agent client arms an agent's 3 or 6, and Start arms the code a failed
// setup is tagged with before it flattens that error. That is a deliberate
// change from the unconditional `utils.ErrCode = 1` this replaces.
//
// A run that ended with an error that still carries its tag (one Start
// returns as it is, such as a run the errgroup cancelled, or wraps, as a
// failed test set's) ends with the code that tag calls for
// (utils.ExitCodeFor), not a bare 1.
func armRunExitCode(runErr error, testRunResult bool, failedTests int) {
	switch {
	case runErr != nil:
		utils.SetExitCodeOnce(utils.ExitCodeFor(runErr))
	case !testRunResult || failedTests > 0:
		utils.SetExitCodeOnce(utils.ExitKeployError)
	}
}

// armStartExitCode records how Start ended in the process exit code, on
// every way out of it: stopped is whether its user stopped it (its root
// context was cancelled: stoppedByItsUser), err what Start returns,
// testRunResult the verdict of the sets that reached one, and
// verdictReached whether the loop over the selected sets ended.
//
// A cancelled ROOT context is not a failure -- cancelled is not failed, and
// under a signal the error Start returns is usually the cancellation itself.
// What a Ctrl+C must not do is erase a failure already reached, and
// testRunResult and the failed count carry that, nor a test that got no
// verdict (stoppedAfterNoVerdict). A DEADLINE, on the root or below it, is a
// different thing and still counts: only the root being cancelled is a user
// saying stop. A stop before any test got a verdict is never 0, nor, under
// the proven switch, a stop before the run's verdict (armStoppedRunExitCode).
func (r *Replayer) armStartExitCode(stopped bool, err error, testRunResult, verdictReached bool) {
	r.completeTestReportMu.RLock()
	failed := r.totalTestFailed
	// judged counts the tests that got a verdict, as the run's own "verified
	// nothing" rule counts them: a set its user stopped adds the tests it
	// judged before the stop to the totals too.
	judged := r.totalTestPassed + r.totalTestFailed + r.totalTestObsolete
	r.completeTestReportMu.RUnlock()
	runErr := err
	if stopped {
		runErr = nil
		if testRunResult && r.stoppedAfterNoVerdict() {
			testRunResult = false
		}
	}
	armRunExitCode(runErr, testRunResult, failed)
	armStoppedRunExitCode(r.logger, stopped && !verdictReached, judged == 0)
}

// armStoppedRunExitCode records a run its user's signal stopped before it
// had its verdict (stoppedBeforeVerdict) and before any of its tests got one
// (nothingJudged): it exits 128+N for the signal NewCtx's handler took
// (SIGINT 130, SIGHUP 129, SIGTERM 143; utils.InterruptExitCode), never 0,
// whatever the switch. Nothing was tested, so nothing passed: a stop during
// --delay, or anywhere else before the first test's verdict, exited 0 with
// the switch off. Under the proven switch a run stopped before its verdict exits
// 128+N whatever the tests it reached showed, as a `keploy mock replay`
// stopped before keploy judged it does (keploy#4700). A test that got no
// verdict before the stop, and a set whose tests all passed so far, are no
// pass of the suite (OBS-ctrlc). A code armed first is kept (a failure the
// run reached: 1), and a stop that is no signal's (a caller cancelling the
// run's context itself) arms nothing. With the switch off a run stopped
// with nothing wrong, once a test got its verdict, exits 0, the CLI's
// contract.
func armStoppedRunExitCode(logger *zap.Logger, stoppedBeforeVerdict, nothingJudged bool) {
	if !stoppedBeforeVerdict || utils.ErrCode != 0 {
		return
	}
	on := provenswitch.On()
	if !on && !nothingJudged {
		return
	}
	code := utils.InterruptExitCode()
	if code == 0 {
		return
	}
	utils.SetExitCodeOnce(code)
	if on {
		logger.Warn("the run was stopped before keploy judged it, so it has no verdict and does not pass ("+provenswitch.Env+"=1)",
			zap.Int("exit_code", code),
			zap.String("next_step", "run keploy test again and let it finish"))
		return
	}
	logger.Warn("the run was stopped before any test got a verdict, so it tested nothing and does not pass",
		zap.Int("exit_code", code),
		zap.String("next_step", "run keploy test again and let it finish"))
}

// stoppedAfterNoVerdict reports, with the proven switch off, whether a test
// of this run got no verdict before its user's stop (markNoVerdict), and
// says so: the run does not pass. Such a test leaves its set not judged, and
// fails the run, when the set ends on its own; a stop takes the set to
// USER_ABORT, where that rule does not run, and the run exited 0 (OBS-ctrlc).
// The one such test with the switch off is a wrong answer demoted to
// OBSOLETE for a stale mapping, which a stop cannot make: the answer and
// the mocks it consumed were read. Under the switch a stop before the
// verdict exits 128+N whatever it reached (armStoppedRunExitCode), and a
// test whose read the stop cut short has no verdict for the stop's sake.
func (r *Replayer) stoppedAfterNoVerdict() bool {
	if provenswitch.On() {
		return false
	}
	sets := r.noVerdicts()
	if len(sets) == 0 {
		return false
	}
	for _, set := range slices.Sorted(maps.Keys(sets)) {
		r.logger.Error("the run was stopped after tests of the test-set got no verdict, so it does not pass: each one's result in the report says why",
			zap.String("test-set", set),
			zap.Strings("tests", sets[set]),
			zap.String("next_step", "do what each one's result says (for a stale mapping: "+models.MappingStaleRemedy+"), then run keploy test again"))
	}
	return true
}

func (r *Replayer) Instrument(ctx context.Context) (*InstrumentState, error) {
	if !r.instrument {
		r.logger.Info("Keploy will not mock the outgoing calls when base path is provided", zap.String("base path", targetLogName(ctx, r.config.Test.BasePath)))
		return &InstrumentState{}, nil
	}
	passPortsUint := config.GetByPassPorts(r.config)
	passPortsUint32 := make([]uint32, len(passPortsUint)) // slice type of uint32
	for i, port := range passPortsUint {
		passPortsUint32[i] = uint32(port)
	}

	setupOpts := models.SetupOptions{Container: r.config.ContainerName, CommandType: r.config.CommandType, DockerDelay: r.config.BuildDelay, Mode: models.MODE_TEST, BuildDelay: r.config.BuildDelay, EnableTesting: true, GlobalPassthrough: r.config.Record.GlobalPassthrough, AllowEgress: r.config.Test.AllowEgress, DisableHandshakeHold: r.config.Record.DisableHandshakeHold, ChannelBindingShim: r.config.Record.ChannelBindingShim, ConfigPath: r.config.ConfigPath, PassThroughPorts: passPortsUint, InMemoryCompose: r.config.InMemoryCompose,
		// A run that learns noise from its misses settles each test's calls
		// before they are read, from the agent's start (SettleReads).
		SettleReads: r.config.Test.LearnsNoise}
	// Retry only a stalled agent bring-up (pkg.ErrAgentNotReady) with a fresh
	// agent; a healthy agent is set up once and the test set runs against it.
	err := pkg.RetryAgentSetup(ctx, r.logger, func(c context.Context, _ int) error {
		return r.instrumentation.Setup(c, r.config.Command, setupOpts)
	})
	if err != nil {
		stopReason := "failed setting up the environment"
		utils.LogError(r.logger, err, stopReason)
		// Keep the cause: a setup the user's cancel ended (context.Canceled,
		// from the agent's readiness wait, the retry's backoff, or the docker
		// setup hooks, which get the run's ctx) is the run's cancellation,
		// which Start does not log as a failure; and an agent that could not
		// start is named, with the tag its exit code is read from.
		return &InstrumentState{}, fmt.Errorf("%s: %w", stopReason, err)
	}
	return &InstrumentState{}, nil
}

func (r *Replayer) GetNextTestRunID(ctx context.Context) (string, error) {
	testRunIDs, err := r.reportDB.GetAllTestRunIDs(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return "", err
		}
		return "", fmt.Errorf("failed to get all test run ids: %w", err)
	}
	return pkg.NextID(testRunIDs, models.TestRunTemplateName), nil
}

func (r *Replayer) GetAllTestSetIDs(ctx context.Context) ([]string, error) {
	return r.testDB.GetAllTestSetIDs(ctx)
}

func (r *Replayer) GetTestCases(ctx context.Context, testID string) ([]*models.TestCase, error) {
	return r.testDB.GetTestCases(ctx, testID)
}

// runsWithoutAgent reports a replay against an app that is already running: a
// base path, and no command for keploy to start. Keploy starts no agent for it
// (see Instrument), so no call the app makes is mocked, and there is nowhere
// to load a mock, nothing to ask what one served, and no app of keploy's to
// watch.
//
// It asks for the base path and not only for the missing command. The base
// path is the user's word that the app is theirs, dependencies and all, which
// is what makes a replay with nothing mocked right. This CLI starts no run
// with neither (it asks for a command); a replayer built that way is left to
// fail on its first call to the agent rather than send the tests, unmocked,
// to whatever answers on the recorded port.
func runsWithoutAgent(cfg *config.Config) bool {
	return cfg.Command == "" && cfg.Test.BasePath != ""
}

// stoppedByItsUser reports whether ctx ended because the run's user stopped
// it: a context above it was cancelled, as utils.NewCtx's is on SIGINT and
// SIGTERM. A deadline is not a stop, and neither is the failure of a goroutine
// the run waits on, which an errgroup gives as the cancellation's cause.
func stoppedByItsUser(ctx context.Context) bool {
	return ctx.Err() != nil && context.Cause(ctx) == context.Canceled
}

// applyBasePath points an HTTP test case's request at test.basePath, when one
// is given. It rewrites the URL in place, so a test case takes it once: a
// second pass would join the base path's own path on again.
//
// A test it returns an error for must not be sent. Its URL still names the
// address it was recorded at, and a base-path run sends each test to the
// address in its URL: the request, which may be a write, would go to the
// recording's environment, and the answer would be compared as the app's.
func (r *Replayer) applyBasePath(ctx context.Context, testCase *models.TestCase) error {
	if r.config.Test.BasePath == "" || testCase.Kind != models.HTTP {
		return nil
	}
	newURL, err := requestAtBasePath(r.config.Test.BasePath, testCase.HTTPReq)
	if err != nil {
		return fmt.Errorf("cannot send the test to the base path %q: %w", r.config.Test.BasePath, err)
	}
	testCase.HTTPReq.URL = newURL
	r.logger.Debug("test case request origin", zap.String("testcase", testCase.Name), zap.Any("TestCaseURL", utils.URLLogMeta(string(testCase.HTTPReq.Method), testCase.HTTPReq.URL)), zap.String("basePath", targetLogName(ctx, r.config.Test.BasePath)))
	return nil
}

// failUnsentTest reports a test that was not sent to the app as failed, with
// why, and returns the error of writing that down.
func (r *Replayer) failUnsentTest(ctx context.Context, testRunID, testSetID string, testCase *models.TestCase, why error) error {
	// The reason by its shape: it can quote the test's URL.
	utils.LogError(r.logger, pkg.LoggableAnswerErr(why), "failed the test without sending it",
		zap.String("testcase", testCase.Name),
		zap.String("next_step", "write the test case's request URL with its scheme and host, as in http://localhost:8080/orders: they are what the base path replaces"))
	result := r.CreateFailedTestResult(testCase, testSetID, time.Now().UTC(), why)
	if err := r.insertTestCaseResult(ctx, testRunID, testSetID, result); err != nil {
		utils.LogError(r.logger, err, "failed to insert test case result for a test that was not sent")
		return err
	}
	return nil
}

// beforeFirstTestSet runs the BeforeTestRun hook ahead of the run's first test
// set, and of that one only.
func (r *Replayer) beforeFirstTestSet(ctx context.Context, testRunID string) {
	if !r.firstRun {
		return
	}
	if err := r.hookImpl.BeforeTestRun(ctx, testRunID); err != nil {
		stopReason := fmt.Sprintf("failed to run before test run hook: %v", err)
		utils.LogError(r.logger, err, stopReason)
	}
	r.firstRun = false
}

// testSetDrainStall bounds the drain of a test set's goroutines (the
// application and its watcher) once the set is over: how long, in time keploy
// could run, the set's teardown may make no progress (teardownDrain). A var,
// not a const, so a test can shrink it rather than wait it out.
var testSetDrainStall = 30 * time.Second

// setWatchSent is called by a test set's watch once it has sent the set's
// end on exitLoopChan. A no-op: a test replaces it to wait on that send, so
// it orders the watch before the test loop's next read of it.
var setWatchSent = func() {}

// teardownDrainStall is the same bound for the drains of a run's teardown.
const teardownDrainStall = 30 * time.Second

// teardownDrain waits for g, a group of the teardown of scope's run (or test
// set), for as long as that teardown moves (utils.TeardownScope: the agent's
// stop reporting its steps, the app or the daemons it left taking theirs on
// their way out, a compose project's down), and gives it up only once the
// teardown has made no progress for bound of keploy's runnable time. A fixed
// 30 s of wall time forced the shutdown of a stop still under way on a loaded
// host. A group that gives up still returns nil: a timeout never fails the
// teardown (utils.DrainErrGroup).
func (r *Replayer) teardownDrain(name string, g *errgroup.Group, bound time.Duration, scope *utils.TeardownScope) error {
	err, _ := utils.DrainErrGroupProgressOn(r.drainClock, r.logger, name, g, bound, scope.Moves)
	return err
}

func (r *Replayer) RunTestSet(ctx context.Context, testSetID string, testRunID string, serveTest bool) (models.TestSetStatus, error) {
	// The in-process fields kept of this set's results are read back within
	// this run of it, and only then (inProcessResults).
	defer r.inProcess.forget(testRunID, testSetID)
	// Whether this run of the set is judged is this run's to say: a mark left
	// by an earlier attempt, or an earlier Start, says nothing about it.
	r.forgetNotJudged(testSetID)
	// The losses cut-short ends owned that keploy takes in this set are this
	// set's: one that returns before its end applies them reports them as it
	// returns, and none reaches a later set (reportUnappliedOwnedLosses).
	// sessionBegun: the agent answered this set's MockOutgoing, so the session
	// open on it is this set's. Only then does the return take again: before
	// it the open session is an earlier set's (a wholly ignored set, one with
	// no test case, one that failed before its staging), and what a take
	// returned as the open session's own is that set's, found after its end.
	// Left on the agent, the next session's start keeps it as that set's
	// (models.OwnedCaptureLoss.EarlierSession), for the next take.
	ownedApplied, sessionBegun := false, false
	defer func() {
		if !ownedApplied {
			r.reportUnappliedOwnedLosses(context.WithoutCancel(ctx), testSetID, sessionBegun)
		}
	}()
	// beginSession begins the set's session on the agent, and notes when the
	// agent answered it (sessionBegun): every path that stages a set begins
	// it here.
	beginSession := func(ctx context.Context, opts models.OutgoingOptions) error {
		err := r.mockOutgoingForTestSet(ctx, testSetID, opts)
		sessionBegun = err == nil
		return err
	}
	// Where the app's ports are published is this run's to say too: the
	// agent container an attempt starts may publish them on other host ports.
	publishedPortsOf(r.logger, r.instrumentation).newRun(testSetID)

	// Under the proven switch the set is judged only if one agent process
	// answered for all of it (watchAgent): the watch begins before anything
	// of the set is staged on the agent, and is read after the set's last
	// read of it.
	agentWatch := r.watchAgent()
	if agentWatch != nil {
		defer agentWatch.Stop()
	}
	// An agent started again since the last set's end counts afresh: this
	// set counts from its start (markAgentChange).
	r.markAgentChange(ctx, serveTest)

	// The set's own teardown scope, part of its run's: what keploy sees the
	// stop of the set's app (and the daemons it left) do moves it, and the
	// set's drain waits while it moves.
	ctx, setTeardown := utils.NewTeardownScope(ctx)

	// creating error group to manage proper shutdown of all the go routines and to propagate the error to the caller
	runTestSetErrGrp, runTestSetCtx := errgroup.WithContext(ctx)
	runTestSetCtx = context.WithValue(runTestSetCtx, models.ErrGroupKey, runTestSetErrGrp)
	runTestSetCtx, runTestSetCtxCancel := context.WithCancel(runTestSetCtx)
	// A test case's calls to the agent's hooks are keploy's own, on the run's
	// context (agentHookContext): the set's is cancelled when its app exits.
	runTestSetCtx = withRunLife(runTestSetCtx, ctx)
	if r.instrument {
		runTestSetCtx = utils.WithAppPID(runTestSetCtx)
		if runsAppProcess(r.instrumentation) {
			// keploy runs the set's application's process (for this set,
			// or once for the run under --keep-app-alive), and its exit
			// cancels runTestSetCtx (the app watchers below, or Start's
			// group): the wait before the first test, and a test request
			// it refuses, wait for its address to accept, and only that
			// exit or keploy's stop ends the wait.
			runTestSetCtx = pkg.EndsWithApp(runTestSetCtx)
		}
	}
	// --disable-app-ready-probe says keploy may not dial the application's
	// address only to learn whether it accepts, whoever runs the
	// application: an embedder's port-forward is torn down by such a dial.
	if r.config.Test.DisableAppReadyProbe {
		runTestSetCtx = pkg.WithoutAddressProbe(runTestSetCtx)
	}

	// EVERY RECORDED VERDICT, for the reporter -- which is a different set from
	// finalTestCaseResults.
	//
	// finalTestCaseResults holds only the cases that reached the normal
	// end-of-test path. A case whose app never answered, whose response type
	// was wrong, or whose result came back nil is persisted by its own terminal
	// branch and never lands there. Reporting from the one site that filled
	// that map therefore reported a fraction of the run: measured on a set of
	// 4 with 3 no-answer failures, the run recorded 4 verdicts and the reporter
	// saw 1.
	//
	// Keyed by case name, so a --retry-passing cycle that re-runs a passing
	// case overwrites its earlier entry and the LAST verdict is the one
	// reported -- the old call sat inside that retry loop and fired once per
	// cycle.
	//
	// Drained by a defer below, not at the end of the happy path, because a run
	// that bails has still recorded the verdicts it got, and the consumer of
	// this hook (k8s-proxy's in-Pod driver) settles and retires cases from it.
	settledVerdicts := make(map[string]settledVerdict)
	reported := make(map[string]bool)
	_, hasVerdictReporter := r.hookImpl.(TestCaseReporter)
	// reportVerdict hands one case's verdict to the reporter and remembers it
	// was sent, so the drain below does not send it twice.
	//
	// ctx is a parameter because the two callers need different ones: a verdict
	// reported AS IT SETTLES gets the live run context, while the drain runs
	// from a defer, AFTER the teardown defer registered below has already
	// called runTestSetCtxCancel -- defers run last-in-first-out -- so it has
	// to strip the cancellation or every late verdict arrives on a dead
	// context. Harmless for today's two implementations, which ignore ctx, and
	// a trap for the next one.
	reportVerdict := func(ctx context.Context, tc *models.TestCase, res *models.TestResult) {
		reporter, ok := r.hookImpl.(TestCaseReporter)
		if !ok {
			return
		}
		reported[tc.Name] = true
		if err := reporter.AfterTestCaseRun(ctx, testSetID, tc, res); err != nil {
			utils.LogError(r.logger, err, "AfterTestCaseRun hook failed; the result stands and the replay continues",
				zap.String("testcase", tc.Name),
				zap.String("next_step", "check the AfterTestCaseRun implementation and anything it writes to (e.g. a progress file on a full disk)"))
		}
	}
	recordVerdict := func(tc *models.TestCase, res *models.TestResult) {
		if !hasVerdictReporter || tc == nil || res == nil || tc.Name == "" {
			return
		}
		// REPORTED AS IT SETTLES, in test order, on a live context.
		//
		// Collecting every verdict and draining them from the defer meant the
		// hook fired for the whole set at once, after RunTestSet returned, in
		// MAP order. Anything following it live -- enterprise's progress file,
		// k8s-proxy's per-case stream to the UI -- showed nothing for the
		// length of the set and then everything in a burst, in an order that
		// was not the run's.
		//
		// Except under RetryPassing, which re-runs passing cases: there the
		// last verdict is the one that counts, and reporting each cycle as it
		// happened would report a case as many times as it ran. Those are left
		// to the drain, which sends one verdict per case.
		if !r.config.RetryPassing {
			reportVerdict(runTestSetCtx, tc, res)
			return
		}
		settledVerdicts[tc.Name] = settledVerdict{tc: tc, result: res}
	}
	defer func() {
		// WHAT THE RUN DID NOT ALREADY REPORT. Under RetryPassing that is every
		// case, once; otherwise it is whatever settled after the last report --
		// a run that bails still records the verdicts it got, and the consumer
		// of this hook settles and retires cases from them.
		//
		// WithoutCancel because this defer runs after runTestSetCtxCancel.
		drainCtx := context.WithoutCancel(runTestSetCtx)
		for _, v := range settledVerdicts {
			if reported[v.tc.Name] {
				continue
			}
			reportVerdict(drainCtx, v.tc, v.result)
		}
	}()

	startTime := time.Now()
	pruneBefore := startTime.UTC()
	// notReady is why the set's application never got ready, under the
	// proven switch (readiness_proven.go): the set runs no test and is not
	// judged.
	notReady := ""
	// notBegun is why keploy did not begin a test case on its agent, under
	// exact serving (poolBeforeBegin, openTestErrorCapture): the set stopped
	// before that test case. The set's end marks the set not judged, and
	// says so, only when the set's status is keploy's own failure
	// (INTERNAL_ERR). A call that failed because the app's docker compose
	// stack went down leaves the set the app's status (APP_HALTED).
	var notBegun error
	// midSetReplacedErr is set when a strict agent is replaced mid-set by an
	// older agent that omits X-Keploy-Exact-Serving on /updatemockparams.
	var midSetReplacedErr error

	// exitLoopChan is never closed. The test loops below are its only readers,
	// and they have finished by the time the deferred drain runs; its writers
	// are the app watchers in runTestSetErrGrp, and a drain that times out
	// leaves the group running. Closing it after the drain ordered nothing for
	// the readers, and raced a watcher's send: the race detector caught the
	// close and the send unordered once the drain had given up, and a watcher
	// that sent after the close would have panicked.
	exitLoopChan := make(chan bool, 2)
	// appStopGaveUp: the set's end gave the stop of the application it
	// started up (awaitAppExit), its run still on: the stop made no
	// progress for the set's drain bound.
	appStopGaveUp := false
	defer func() {
		// Notify the agent before cancelling the app context so proxy logs shutdown errors as debug.
		if r.instrument && !serveTest {
			notifyCtx, notifyCancel := context.WithTimeout(context.Background(), 10*time.Second)
			if err := r.instrumentation.NotifyGracefulShutdown(notifyCtx); err != nil {
				r.logger.Debug("failed to notify agent of graceful shutdown", zap.Error(err))
			}
			notifyCancel()
		}
		runTestSetCtxCancel()
		// Bounded drain so a wedged per-test-set goroutine can't hang
		// teardown/SIGINT; by the set's teardown making no progress, not
		// by a time (teardownDrain). Not when the set's end already gave
		// its application's stop up on that bound (awaitAppExit): the
		// group cannot join without it, and a second wait of the bound
		// would only say so again.
		if appStopGaveUp {
			return
		}
		if err := r.teardownDrain("replay-testset", runTestSetErrGrp, testSetDrainStall, setTeardown); err != nil {
			utils.LogError(r.logger, err, "error in testLoopErrGrp")
		}
	}()

	// Clear previous set's calls before any early-return noteSetEnd path
	// (NO_TESTS_TO_RUN, wholeSetIgnored, failSetUnrun) can fire.
	r.setCalls.reset()
	if r.canStreamSpilledResults() {
		if _, canShallow := r.reportDB.(TestCaseResultShallowReader); canShallow {
			if enabler, ok := r.reportDB.(interface{ EnableResultSpill(string, string) }); ok {
				enabler.EnableResultSpill(testRunID, testSetID)
			}
		}
	}

	testCases, err := r.testDB.GetTestCases(runTestSetCtx, testSetID)
	if err != nil {
		return models.TestSetStatusFailed, fmt.Errorf("failed to get test cases: %w", err)
	}
	// A set a killed keploy templatize left half-written is refused, never
	// read as written; a set whose files cannot be read is an error, as one
	// whose test cases cannot be read is.
	if refused, err := r.refuseInterruptedSet(runTestSetCtx, testRunID, testSetID, testCases, startTime); refused || err != nil {
		return models.TestSetStatusFailed, err
	}

	// Extract host domains from test cases for telemetry (HTTP and gRPC only)
	if r.runDomainSet != nil {
		for _, tc := range testCases {
			r.runDomainSet.AddAll(telemetry.ExtractDomainsFromTestCase(tc))
		}
	}

	if len(testCases) == 0 {
		r.logger.Debug("no valid test cases found to run for test set", zap.String("test-set", testSetID))

		testReport := &models.TestReport{
			Version:   models.GetVersion(),
			TestSet:   testSetID,
			Status:    string(models.TestSetStatusNoTestsToRun),
			Total:     0,
			Ignored:   0,
			TimeTaken: time.Since(startTime).String(),
			CmdUsed:   r.config.Test.CmdUsed,
			Proven:    provenswitch.On(),
		}
		r.noteSetEnd(testReport)
		err = r.reportDB.InsertReport(runTestSetCtx, testRunID, testSetID, testReport)
		if err != nil {
			utils.LogError(r.logger, err, "failed to insert report")
			return models.TestSetStatusFailed, err
		}
		return models.TestSetStatusNoTestsToRun, nil
	}

	if wholeSetIgnored(r.config.Test.IgnoredTests, testSetID) {
		timeTaken := time.Since(startTime)
		testReport := &models.TestReport{
			Version:   models.GetVersion(),
			TestSet:   testSetID,
			Status:    string(models.TestSetStatusIgnored),
			Total:     len(testCases),
			Ignored:   len(testCases),
			TimeTaken: timeTaken.String(),
			CmdUsed:   r.config.Test.CmdUsed,
			Proven:    provenswitch.On(),
		}
		// Under the proven switch, or when the run's caller gave a reason for
		// the set's tests, the report names each skipped test, with its
		// reason, instead of counting them.
		if rows := r.ignoredSetResults(testSetID, testCases); rows != nil {
			for i := range rows {
				if err := r.insertTestCaseResult(runTestSetCtx, testRunID, testSetID, &rows[i]); err != nil {
					utils.LogError(r.logger, err, "failed to insert test case result")
					return models.TestSetStatusFailed, err
				}
			}
			testReport.Tests = rows
			testReport.Total = len(rows)
			testReport.Ignored = len(rows)
		}

		r.noteSetEnd(testReport)
		err = r.reportDB.InsertReport(runTestSetCtx, testRunID, testSetID, testReport)
		if err != nil {
			utils.LogError(r.logger, err, "failed to insert report")
			return models.TestSetStatusFailed, err
		}

		verdict := TestReportVerdict{
			total:     testReport.Total,
			failed:    0,
			passed:    0,
			obsolete:  0,
			ignored:   testReport.Ignored,
			status:    true,
			duration:  timeTaken,
			timeTaken: timeTaken.String(),
		}

		r.completeTestReportMu.Lock()
		r.completeTestReport[testSetID] = verdict
		r.totalTests += testReport.Total
		r.totalTestIgnored += testReport.Ignored
		r.totalTestTimeTaken += timeTaken
		r.completeTestReportMu.Unlock()

		return models.TestSetStatusIgnored, nil
	}

	// A test case the run selected by name that is not on disk fails, unsent,
	// with the set: the set's Total counts it, so it gets a verdict. A set
	// none of whose selected test cases is on disk has nothing to send, and
	// fails without starting the application.
	missing, selectedCount := missingSelected(r.config.Test.SelectedTests[testSetID], testCases)
	// notFoundRows are those test cases' rows, a set refused below fails with.
	var notFoundRows []models.TestResult
	if len(missing) > 0 {
		notFoundRows, err = r.failMissingSelected(runTestSetCtx, testRunID, testSetID, missing)
		if err != nil {
			return models.TestSetStatusFailed, err
		}
		if len(missing) == selectedCount {
			return models.TestSetStatusFailed, r.failSetUnrun(runTestSetCtx, testRunID, testSetID, notFoundRows, notFoundSetReason(testSetID, missing), startTime)
		}
	}

	var conf *models.TestSet
	if r.testSetConf != nil {
		conf, err = r.testSetConf.Read(runTestSetCtx, testSetID)
		if err != nil {
			if strings.Contains(err.Error(), "no such file or directory") || strings.Contains(err.Error(), "The system cannot find the file specified") {
				r.logger.Info("test-set config file not found, continuing execution...", zap.String("test-set", testSetID))
			} else {
				return models.TestSetStatusFailed, fmt.Errorf("failed to read test set config: %w", err)
			}
		}
	}
	if conf == nil {
		conf = &models.TestSet{}
	}

	// The set's template state for this run: each key at its config.yaml
	// value (rule 5 of pkg/templates). The run's own values live here and
	// nowhere else; config.yaml is never written back.
	tmplRun := templates.NewRun(r.logger, conf.Template, conf.Secret)
	// Placeholders a test case cannot run with are refused now, before any
	// is sent, and each such test case fails with the reason.
	tmplCheck := tmplRun.Check(testCases, templates.CheckOptions{
		IgnoreOrdering: r.responseIgnoreOrdering(),
		Streaming:      pkg.IsHTTPStreamingTestCase,
	})
	r.refuseUntiedArrayUses(testSetID, &tmplCheck, testCases)
	refusedTests := tmplCheck.Refused
	r.logTemplateCheck(testSetID, tmplCheck, testCases)

	if conf.PreScript != "" {
		// The script by its program (AppCommand), whole at DEBUG: it is a
		// command the user wrote, and may carry a credential.
		script := utils.NewAppCommand(conf.PreScript)
		r.logger.Info("Running Pre-script", zap.Inline(script), zap.String("test-set", testSetID))
		utils.LogWholeCommand(r.logger, "script", script)
		err := r.executeScript(runTestSetCtx, conf.PreScript)
		if err != nil {
			return models.TestSetStatusFaultScript, fmt.Errorf("failed to execute pre-script: %w", err)
		}
	}

	var appErrChan = make(chan models.AppError, 1)
	var appErr models.AppError
	var success int
	var failure int
	var obsolete int
	var ignored int
	// totalConsumedMocks is every mock the set's tests consumed, by name. The
	// agent client sends an agent that keeps it (models.ConsumedSync) only
	// what was written since its last call, so it is written only through Set.
	totalConsumedMocks := models.NewConsumedHistory(0)
	// consumers are the tests that consumed each mock, by name: whose an
	// unconsumed test mock went to, when a sibling's (markConsumedBy).
	consumers := map[string][]string{}
	// anyConsumedFetchErr records whether any GetConsumedMocks read failed
	// during this set: in default mode, unreadable consumption must never turn
	// a test red either in-loop or in the post-loop pass. Warn once per set.
	anyConsumedFetchErr := false
	noteConsumedFetchErr := func(err error) {
		if !anyConsumedFetchErr {
			anyConsumedFetchErr = true
			if !provenswitch.On() && r.exactMatchingForSet() && r.logger != nil {
				r.logger.Warn("Could not read answered recordings for this test set; strict counterpart failure checks are skipped for the rest of the set and unmatched calls are kept as report notices",
					zap.String("testSetID", testSetID),
					zap.Error(err))
			}
		}
	}
	// learnedLate are, by test, the mocks it consumed that a parser learned
	// on after the set's learn step ended (noteLearnedAfterEnd).
	learnedLate := map[string][]string{}
	// replayStarts is when each test began at this replay, its latest
	// attempt's (markUnmadeRepeats).
	replayStarts := map[string]time.Time{}
	var passingTotalConsumedMocks = map[string]models.MockState{}
	// perTestRegion names the per-test mocks this set hands the agent, the
	// only ones an agent that says so reads consumed entries for
	// (models.MockFilterParams.ConsumedRegion). nil until StoreMocks: then
	// everything is sent.
	var perTestRegion map[string]struct{}

	testSetStatus := models.TestSetStatusPassed
	// Each selected test case not on disk failed when the set loaded. It is
	// counted in failure only once every test the loops score is counted
	// (allTestsGotAVerdict): it is not a test on disk.
	notFoundWhy := ""
	if len(missing) > 0 {
		testSetStatus = models.TestSetStatusFailed
		notFoundWhy = notFoundSetReason(testSetID, missing)
	}
	testSetStatusByErrChan := models.TestSetStatusRunning
	var testSetStatusByErrChanMu sync.RWMutex
	var lastAppErr models.AppError
	setErrStatus := func(status models.TestSetStatus) {
		testSetStatusByErrChanMu.Lock()
		testSetStatusByErrChan = status
		testSetStatusByErrChanMu.Unlock()
	}
	setLastAppErr := func(appErr models.AppError) {
		testSetStatusByErrChanMu.Lock()
		lastAppErr = appErr
		testSetStatusByErrChanMu.Unlock()
	}
	getErrStatus := func() models.TestSetStatus {
		testSetStatusByErrChanMu.RLock()
		defer testSetStatusByErrChanMu.RUnlock()
		return testSetStatusByErrChan
	}
	getLastAppErr := func() models.AppError {
		testSetStatusByErrChanMu.RLock()
		defer testSetStatusByErrChanMu.RUnlock()
		return lastAppErr
	}
	// neverReady is the set's end when a wait before its first test ended
	// with nothing ready (before says what it waited for: the application to
	// accept a connection, or, under docker compose, keploy's agent in the
	// stack to answer healthy): the application keploy started for the set
	// exited first (its run set lastAppErr before its exit cancelled
	// runTestSetCtx), and the set fails as an exit does, saying so; else the
	// user stopped keploy. An application --keep-app-alive keeps across the
	// run's sets is run by Start, not by the set: its exit cancels the run's
	// context with that exit as the cause (keptAppExit).
	neverReady := func(before string) (models.TestSetStatus, error) {
		appErr := getLastAppErr()
		if appErr == (models.AppError{}) {
			appErr = keptAppExit(ctx)
		}
		status, exited := neverReadyStatus(appErr)
		if !exited {
			return status, context.Canceled
		}
		r.logger.Error("the application exited before "+before+": no test of the test-set was sent",
			zap.String("testSetID", testSetID), zap.String("exit", appErr.Error()))
		return status, fmt.Errorf("the application exited before %s: %w", before, appErr)
	}
	const (
		beforeAccept     = "it accepted a connection"
		beforeAgentReady = "keploy's agent in its stack was ready"
	)
	// stopAppBeforeSetEnd, under the proven switch, stops the application
	// keploy started for this set as the set's teardown does (an interrupt,
	// the runner's grace, then a kill) and waits for it to exit (P101-b). It
	// returns why the runner had to kill it (pkg/client/app setend_stop.go),
	// "" when it did not. nil when keploy started none here: a reused stack
	// (serveTest), a base path, docker compose.
	var stopAppBeforeSetEnd func() string
	// stopAppBeforeReport, with the proven switch off, stops the application
	// keploy started for this set (natively, or with docker run) as the set's
	// teardown does, and waits for it to exit, as the set's drain would
	// (awaitAppExit: while its stop moves, given up once it makes no
	// progress for that drain's bound), or the app's container of its docker
	// compose stack, the stack running on (StopComposeApp): the set's end
	// calls it after the set's post-script, so the calls the application
	// makes as it stops are read before the set's report is written
	// (stopForSetEndRead). nil when keploy started none here, when a later
	// set or attempt is served by the compose app, and under the switch.
	var stopAppBeforeReport func()
	// composeRestart, set, starts this set's compose app again, which the
	// last set's end stopped, once the set is staged on the agent.
	var composeRestart composeAppStopper
	// composeHalted: the set's end found its compose app exited on its own
	// (models.ErrAppExitedOnItsOwn), its exit taking keploy's agent down
	// with the stack: its end is not read, and under the switch, which
	// stops it before the set is judged, the set is APP_HALTED.
	composeHalted := false
	// appStopKilled is that why, as the app's run returned it; read once the
	// run has returned. appLeftRunning is what of the app its stop left
	// running (models.AppError.LeftRunning), read then too.
	var appStopKilled, appLeftRunning string

	cmdType := utils.CmdType(r.config.CommandType)
	// Check if mappings are present and decide filtering strategy
	var expectedTestMockMappings map[string][]models.MockEntry
	var useMappingBased bool
	// startupMockNames: the test-set's boot traffic. Merged into every test's
	// expected-name list because the mapping-based loader takes names only.
	var startupMockNames []string
	// backgroundExcluded: the test-set's startup, background, and worker-scoped
	// mock names excluded from per-test unconsumed-mock assertions on both the
	// expected and consumed sides.
	var backgroundExcluded []string
	isMappingEnabled := !r.config.DisableMapping
	r.resetExactForSet()
	if !(r.instrument && cmdType == utils.DockerCompose) {
		if err := r.resolveExactServingForSet(runTestSetCtx, testSetID, nil); err != nil {
			r.markNotJudged(testSetID)
			return models.TestSetStatusInternalErr, err
		}
	}
	r.exact = nil
	selectedTests := matcherUtils.ArrayToMap(r.config.Test.SelectedTests[testSetID])
	// Map mock name to Kind for DNS filtering (mappings may have empty Kind)
	mockKindByName := make(map[string]models.Kind)
	// piiMaskedAnswerServed tracks whether any test in this RunTestSet
	// invocation relaxed strict matching after a PII-masked answer (local to
	// this RunTestSet invocation; zero state kept on Replayer).
	piiMaskedAnswerServed := false
	notePIIMaskedConsumed := func(states []models.MockState) {
		if piiMaskedAnswerServed {
			return
		}
		for _, st := range states {
			if st.PIIMaskedRelaxed {
				piiMaskedAnswerServed = true
				return
			}
		}
	}
	// reusableMockNames marks mocks excluded from the per-test
	// consumed-vs-expected assertion: with KEPLOY_PROVEN unset, mocks whose
	// recorder-derived tier is reusable across tests (session / connection /
	// config), undelivered or passthrough mocks, plus backgroundExcluded (the
	// set's startup, worker-rule, and worker-scoped mocks). They stay in the
	// mapping so the pool is complete, while only per-test mocks are compared
	// so unconsumed reusable/background mocks never falsely demote tests to
	// OBSOLETE (the same reason DNS mocks are excluded). MockEntry carries no
	// tier, so we derive it from the loaded mocks (via TestModeInfo.Lifetime).
	//
	// Under exact serving (KEPLOY_PROVEN=1) it marks protocol-phase and
	// passthrough mocks (excludedFromTestMockAssertion) plus post-plan
	// backgroundExcluded (r.exact.worker and, when !fromWindows, trusted
	// startup: mocks in r.exact.pool): strictly disjoint from r.exact.owned,
	// so a test still asserts every data-plane mock its mapping owns, whatever
	// tier DeriveLifetime gives it.
	reusableMockNames := make(map[string]bool)
	// passThroughMockNames marks recorded HTTP mocks that an active egress
	// passthrough rule now answers without consuming (models.Mock.AnsweredByPassThrough):
	// left out of per-test and worker-scope unconsumed-mock assertions on both sides.
	passThroughMockNames := make(map[string]bool)
	// undeliveredMockNames marks the answers the client never read
	// (models.Mock.IsUndelivered), which no replay serves: the report's
	// expected side leaves them out (buildExpectedMockInfos,
	// reportedExpectedNames), whatever mapping names one.
	undeliveredMockNames := make(map[string]bool)
	// mockLookup maps a mock's name to its summary, protocol and target, for
	// the report: the per-test and session mocks as recorded. Built as the
	// mocks are loaded (loadTestSetMocks), or below, before the tests run,
	// when they are not loaded here.
	var mockLookup map[string]mockDisplayInfo
	// recordedWindowExpected holds per-test recorded test-driven outgoing calls
	// derived from recorded test windows when a set runs unmapped (e.g.
	// auto-replay before mappings.yaml exists), so default mode can report
	// recorded calls that were not seen in a passing test's window.
	var recordedWindowExpected map[string][]models.MockEntry
	addKinds := func(mocks []*models.Mock) {
		for _, m := range mocks {
			mockKindByName[m.Name] = m.Kind
			if m.AnsweredByPassThrough(r.config.Record.PassThroughPorts, r.config.Record.PassThroughHosts) {
				passThroughMockNames[m.Name] = true
			}
			if excludedFromTestMockAssertion(m, r.config.Record.PassThroughPorts, r.config.Record.PassThroughHosts) {
				reusableMockNames[m.Name] = true
			}
			if m.IsUndelivered() {
				undeliveredMockNames[m.Name] = true
			}
		}
	}
	// A document the decoders skipped is in no pool, but a mapping entry
	// recorded without a kind can still name it. One the assertion leaves out
	// (a connection failure this keploy cannot replay) must stay out of the
	// expected side, so its kind is known by name too. Other skipped kinds
	// keep the reports they had.
	addSkippedKinds := func(skipped map[string]models.Kind) {
		for name, kind := range skipped {
			if _, ok := mockKindByName[name]; !ok && models.ExcludedFromDependencyAssertion(kind) {
				mockKindByName[name] = kind
			}
		}
	}
	// loadMocksForAgent reads the set's mocks for the run (the mocking
	// strategy and the mapping's maps, then the pools), learns their kinds,
	// and stores on the agent what the agent holds: the pools less what this
	// keploy never sends it (models.AgentBound: the connection failures). It
	// returns those, so every count of what the agent holds (the compose
	// guard's among them) agrees with what was sent. The compose and the
	// native path both load through it.
	loadMocksForAgent := func() (filtered, unfiltered []*models.Mock, err error) {
		if _, ok := r.hookImpl.(wholeSetMockMutator); ok {
			return nil, nil, errWholeSetMockMutator
		}
		// The mocks the set's worker-mock rules and two-pass curation marked,
		// read once: user worker-rule entries are promoted unconditionally and
		// curated-background entries only when read-only and non-delivery
		// (models.ServeWorkerScopeAsSession).
		workerRuleMocks, curatedMocks := r.defaultWorkerScopeSplit(ctx, testSetID)
		useMappingBased, expectedTestMockMappings, startupMockNames = r.determineMockingStrategy(ctx, testSetID, isMappingEnabled)
		fileUseMappingBased, fileExpectedMappings := useMappingBased, expectedTestMockMappings
		// fromWindows: under the proven switch, a set with no mappings.yaml,
		// whose test windows say what each test case owns once its mocks are
		// read (windowOwnership).
		var fromWindows bool
		// windowsWhy: why the test windows say what each test case owns.
		var windowsWhy string
		// workerScope: under the proven switch, the set's worker scope, the
		// mocks no test case owns that answer from their place in the set's
		// run on (models.Mapping.Worker).
		var workerScope []models.MockEntry
		// conc: under the proven switch, the set's concurrency as its
		// mapping states it (models.Mapping.Groups, Shared).
		var conc *setConcurrency
		// s12Background: background serving serves the set (s12Serves), from its
		// mappings.yaml's mark. returnedMoves: the drift moves given back to
		// an owner this run runs (returnStaleMoves).
		var s12Background bool
		var returnedMoves map[string]string
		var recordedWith []string
		var keployTestMappings map[string][]models.MockEntry
		if r.exactServing() {
			// Under exact serving the mapping decides what each test case
			// owns; a missing, disabled, or unreadable mapping falls back to
			// test-window ownership (with one warning when unreadable).
			if expectedTestMockMappings, workerScope, conc, recordedWith, windowsWhy, keployTestMappings, err = r.provenMappingsWithCounts(ctx, testSetID); err != nil {
				return nil, nil, err
			}
			s12Background = r.s12Serves(testSetID, recordedWith)
			fromWindows = len(expectedTestMockMappings) == 0
			// Keep --assert-dependencies armed for readable source: keploy test
			// files (fileUseMappingBased == true, matching v3.8.9), while
			// keeping missing, unreadable, and disableMapping inert when the
			// staging switch is unset.
			useMappingBased = provenswitch.On() || !fromWindows || fileUseMappingBased
			// A drift move whose owner this run runs goes back to the owner
			// (the compatibility audit's B4), whatever serves the set. A set
			// whose windows give what each test owns derives its worker
			// scope from them too: no move of the file's is read.
			if !fromWindows {
				ignored := matcherUtils.ArrayToMap(r.config.Test.IgnoredTests[testSetID])
				// What the loop opens: selected, neither ignored nor refused
				// (a refused test fails unsent, and never opens).
				runs := func(name string) bool {
					if _, skip := ignored[name]; skip || len(refusedTests[name]) > 0 {
						return false
					}
					_, chosen := selectedTests[name]
					return chosen || len(selectedTests) == 0
				}
				if expectedTestMockMappings, workerScope, returnedMoves = returnStaleMoves(expectedTestMockMappings, workerScope, testCases, runs); len(returnedMoves) > 0 {
					r.logReturnedMoves(testSetID, returnedMoves)
				}
			}
		}
		mocksThatHaveMappings := make(map[string]bool)
		mocksWeNeed := make(map[string]bool)

		// Startup mocks are needed by EVERY test, so they go into both maps.
		// mocksThatHaveMappings alone would be wrong: GetFilteredMocks prunes on
		// `isMappedToSpecificTest && !isNeededForCurrentRun`, so a name present
		// only in the first map is dropped whenever a subset of tests is run.
		for _, n := range startupMockNames {
			mocksThatHaveMappings[n] = true
			mocksWeNeed[n] = true
		}
		// Session-served worker mocks (worker-rule: and curation-background)
		// are loaded once for the set and marked IsSessionMapped by
		// ServeWorkerScopeAsSession so mapping-mode match preference holds
		// without repeating every worker name in every test's MockMapping
		// (O(T*C)). Curated entries that fail the read-only/non-delivery guard
		// remain in filtered (per-test).
		for _, n := range workerRuleMocks {
			mocksThatHaveMappings[n] = true
			mocksWeNeed[n] = true
		}
		for _, n := range curatedMocks {
			mocksThatHaveMappings[n] = true
			mocksWeNeed[n] = true
		}
		// Under exact serving, workerScope holds every worker-scope entry
		// (including record.workerMocks and curated-background entries that
		// may also be dual-listed under an unselected test in mappings.yaml).
		// Keep all of them in mocksWeNeed so --selected-tests never prunes a
		// dual-listed worker recording before StoreMocks.
		for _, e := range workerScope {
			if e.Name != "" {
				mocksThatHaveMappings[e.Name] = true
				mocksWeNeed[e.Name] = true
			}
		}

		if isMappingEnabled && len(expectedTestMockMappings) > 0 {
			// Populate the Registry
			for _, mocks := range expectedTestMockMappings {
				for _, m := range mocks {
					mocksThatHaveMappings[m.Name] = true
				}
			}

			if len(selectedTests) > 0 {
				for testID := range selectedTests {
					if mocks, ok := expectedTestMockMappings[testID]; ok {
						for _, m := range mocks {
							mocksWeNeed[m.Name] = true
						}
					}
				}
				if r.exactMatchingForSet() {
					expandSelectedOverlapMocks(testCases, selectedTests, expectedTestMockMappings, mocksWeNeed)
				}
			} else {
				// Running all tests: every mapped mock is needed. Copy rather
				// than alias — mocksWeNeed was already seeded with the startup
				// names above, and `mocksWeNeed = mocksThatHaveMappings` would
				// alias both variables to one map (harmless today, but it makes
				// the two maps impossible to diverge later).
				for n := range mocksThatHaveMappings {
					mocksWeNeed[n] = true
				}
			}
			// keploy record's full round shares a grouped recording between
			// its group's tests: whichever test lists it, every one of them
			// may need it.
			if r.sharing() && conc != nil {
				for n := range conc.entries {
					mocksWeNeed[n] = true
				}
			}
		}
		// Attach overlap component ranges so IndexTestSetMocks computes the
		// 24-byte call-shape key once during decode ONLY for recordings that
		// fall inside an overlap component when ownership is derived from
		// windows (before LeavePayloadOnDisk drops payloads from memory).
		loadCtx := ctx
		if r.exactServing() && fromWindows {
			if overlapRanges := models.OverlapRangesOf(testCases); len(overlapRanges) > 0 {
				loadCtx = models.WithOverlapRanges(ctx, overlapRanges)
			}
		}
		// Get all mocks for mapping-based filtering
		filtered, unfiltered, payloads, lookup, skipped, err := r.loadTestSetMocks(loadCtx, testSetID, mocksThatHaveMappings, mocksWeNeed)
		if err != nil {
			return nil, nil, err
		}
		filtered, unfiltered = models.ServeWorkerScopeAsSession(filtered, unfiltered, workerRuleMocks, curatedMocks)
		servingMappings := expectedTestMockMappings
		if fromWindows {
			fileWorker := workerScope
			servingMappings, workerScope, conc = r.windowOwnershipOf(testSetID, testCases, windowsWhy, skipped.windowed, filtered, unfiltered)
			if len(fileWorker) > 0 {
				servingMappings = excludeKeptFileWorkerFromWindowMappings(servingMappings, fileWorker, filtered, unfiltered)
				workerScope = mergeKeptWorkerScope(workerScope, fileWorker)
			}
			if len(keployTestMappings) > 0 {
				servingMappings = r.assignTimelessMocksFromFile(testSetID, testCases, servingMappings, keployTestMappings, workerScope, filtered, unfiltered)
			}
			if len(startupMockNames) > 0 {
				workerScope = promoteTimelessStartupToWorker(servingMappings, workerScope, startupMockNames, filtered, unfiltered)
			}
			if !provenswitch.On() && fileUseMappingBased {
				// Use the file's own tests: lists for dependency assertions
				// (matching v3.8.9) while serving uses recorded windows.
				expectedTestMockMappings = fileExpectedMappings
				r.warnKeployTestMappingEdits(testSetID, fileExpectedMappings, servingMappings, filtered, unfiltered)
			} else {
				expectedTestMockMappings = servingMappings
			}
		}
		mockLookup = lookup
		if !useMappingBased && r.instrument {
			recordedWindowExpected = deriveRecordedWindowExpected(testCases, filtered, startupMockNames)
		}
		addKinds(filtered)
		addKinds(unfiltered)
		addSkippedKinds(skipped.kinds)
		if filtered == nil && unfiltered == nil {
			r.logger.Debug("no mocks found for test set", zap.String("testSetID", testSetID))
		}
		filtered, unfiltered = models.AgentBound(filtered), models.AgentBound(unfiltered)
		if err := r.mutatePayloads(ctx, payloads, filtered, unfiltered); err != nil {
			utils.LogError(r.logger, err, "failed to prepare the mocks' payloads for the agent")
			return nil, nil, err
		}

		if err := r.instrumentation.StoreMocks(ctx, filtered, unfiltered); err != nil {
			utils.LogError(r.logger, err, "failed to store mocks on agent")
			return nil, nil, err
		}
		if !r.exactMatchingForSet() {
			if ack, ok := r.instrumentation.(pkg.ExactStoreAckReader); ok && ack.AgentStoreMocksExactAck() {
				err := fmt.Errorf("%w (test_set=%q)", models.ErrExactServingAgentMismatch, testSetID)
				utils.LogError(r.logger, err, "agent advertised exact serving on StoreMocks after health omitted it; stopping the run")
				return nil, nil, err
			}
		}
		if obs, ok := r.hookImpl.(MocksStoredHook); ok {
			obs.AfterMocksStored(ctx, testSetID)
		}
		perTestRegion = pkg.PerTestRegion(filtered)
		if r.exactServing() {
			r.exact = newExactPlanWithExcluded(servingMappings, workerScope, passThroughMockNames, filtered, unfiltered)
			if !s12Background && !fromWindows {
				syncCutoff := firstRecordedTestStart(testCases)
				if recorded := r.recordedFirstTestStart(ctx, testSetID); !recorded.IsZero() && (syncCutoff.IsZero() || recorded.Before(syncCutoff)) {
					syncCutoff = recorded
				}
				r.exact.promoteSyncStartupPool(syncCutoff, testCases, startupMockNames, passThroughMockNames, filtered, unfiltered)
			}
			r.exact.noteAhead(servingMappings, testCases)
			r.exact.noteWindowOverlaps(testCases, filtered, unfiltered)
			r.exact.order, r.exact.mainPass = passOrder(testCases)
			if r.exact.share, err = newSharePlan(ctx, conc, workerScope, filtered, unfiltered); err != nil {
				return nil, nil, err
			}
			// keploy record's full round shares the recordings made while
			// several tests' requests were open between those tests, when
			// the agent serves them (models.ExactConcurrentHeader, read
			// from the StoreMocks just above): each test is then required
			// to make only its own (definite) recordings. Any other replay,
			// or an agent that does not say it serves them, keeps the
			// recorded ownership whole.
			expectedTestMockMappings = r.planShares(testSetID, expectedTestMockMappings)
			r.planOmittedTestCandidates(testSetID, testCases, servingMappings, passThroughMockNames, fromWindows, recordedWith, filtered, unfiltered)
			r.planTimelessPoolCandidates(testSetID, passThroughMockNames, fromWindows, keployTestMappings, skipped.windowed, filtered, unfiltered)
			r.planOverlapCandidatesWithCounts(testSetID, testCases, passThroughMockNames, fromWindows, keployTestMappings, filtered, unfiltered)
			if len(conf.Template) == 0 && len(conf.Secret) == 0 {
				r.exact.order, r.exact.mainPass = passOrder(r.exact.orderOverlapTests(testCases))
			}
			r.exact.background = s12Background
			r.exact.returned = returnedMoves
			r.exact.stopsDerived = fromWindows
			// The set's start is reached only when keploy starts its
			// application for it: an application kept alive from an earlier
			// set, or one keploy does not start, booted before this set.
			r.exact.bootSeen = r.instrument && !serveTest && (strings.TrimSpace(conf.AppCommand) != "" || strings.TrimSpace(r.config.Command) != "")
			r.noteOwnsNothing(testSetID)
		}
		// Exclude the set's startup, background, and worker-scoped mocks from
		// per-test unconsumed-mock assertions (eligibleExpectedEntries,
		// buildDepResults, unconsumedTestMocks, filteredMockNames): leaving a
		// background or worker-scoped mock unconsumed during a test window must
		// not mark the test OBSOLETE or fail it as a missing per-test dependency.
		// Computed after r.exact is built so exact serving derives exclusions
		// from post-plan ownership (r.exact.worker and trusted r.exact.pool
		// startup mocks), never excusing a test-owned mock in r.exact.owned.
		var fileExpectedNames map[string]bool
		if !provenswitch.On() && fromWindows && fileUseMappingBased {
			fileExpectedNames = make(map[string]bool)
			for _, entries := range fileExpectedMappings {
				for _, e := range entries {
					if e.Name != "" {
						fileExpectedNames[e.Name] = true
					}
				}
			}
		}
		backgroundExcluded = r.backgroundExcludedMockNamesWithFileExpected(ctx, testSetID, isMappingEnabled, fromWindows, startupMockNames, fileExpectedNames)
		for _, n := range backgroundExcluded {
			reusableMockNames[n] = true
		}
		return filtered, unfiltered, nil
	}

	if r.instrument && cmdType == utils.DockerCompose {
		// Under the switch keploy stops the app's container at the set's
		// end, its stack running on (keploy's agent among it), and reads the
		// set's end from the live agent (P101-c), as P101-b does for an app
		// it starts per set. A stack kept across sets has the app started
		// again here, its pids marked afresh and its readiness waited for.
		//
		// With the switch off keploy stops the app's container the same
		// way, its stack running on, but after the set's post-script, which
		// runs with the app up, and before the set's report: the read for
		// the report then takes the calls the app made as it stopped
		// (stopForSetEndRead). Only a set after which no other set or
		// attempt is served by the app is stopped: one the stack brings up
		// for itself, or the run's last set that runs (noLaterSetRuns) on an
		// attempt no other follows, as --keep-app-alive's app is stopped.
		stopper, ok := r.instrumentation.(composeAppStopper)
		// The app is started again below, once this set is staged on the
		// agent and its pids are marked (composeRestart), as compose starts
		// the first set's app only once the agent is ready.
		if ok && serveTest && r.composeAppStopped {
			composeRestart = stopper
			r.pidMarked = false
		}
		if ok && !provenswitch.On() && (!serveTest || r.noLaterSetRuns && r.finalAttempt) {
			stopAppBeforeReport = func() {
				_, err := stopper.StopComposeApp(utils.WithTestsDone(context.WithoutCancel(runTestSetCtx)))
				r.composeAppStopped = true
				switch {
				case errors.Is(err, models.ErrAppExitedOnItsOwn):
					// It exited on its own: the exit, which its watch
					// ends the run on, takes the stack down, keploy's
					// agent with it, so the set's end is not read. The
					// set's status stands, as for an app keploy started
					// itself that exits once its set is judged.
					composeHalted = true
					r.logger.Info("the application's container had exited on its own before keploy stopped it at the test-set's end: the calls it made after the set's last test are not read",
						zap.String("test-set", testSetID), zap.String("exit", err.Error()))
				case err != nil:
					// Read all the same: the agent runs on in the stack,
					// and the read says what it could not vouch for.
					r.logger.Warn("keploy could not stop the application's container before reading the calls it made after the test-set's last test: a call it makes as it stops later is not read",
						zap.String("test-set", testSetID), zap.Error(err))
				}
			}
		}
		if ok && provenswitch.On() {
			stopAppBeforeSetEnd = func() string {
				killed, err := stopper.StopComposeApp(utils.WithTestsDone(context.WithoutCancel(runTestSetCtx)))
				r.composeAppStopped = true
				switch {
				case errors.Is(err, models.ErrAppExitedOnItsOwn):
					// The app exited on its own before the set's end:
					// the set is APP_HALTED, as compose's abort on its exit
					// made it, and its end is not read (the halt takes the
					// stack, keploy's agent with it, down).
					setErrStatus(models.TestSetStatusAppHalted)
					composeHalted = true
					return ""
				case err != nil:
					return "keploy could not stop the application's container at the set's end (" + err.Error() + ")"
				case killed != "":
					return "keploy interrupted the application at the set's end and " + killed
				}
				return ""
			}
		}
		if !serveTest {
			runTestSetErrGrp.Go(func() error {
				defer utils.Recover(r.logger)
				appErr = r.RunApplication(runTestSetCtx, models.RunOptions{
					AppCommand: conf.AppCommand,
				})
				if appErr != (models.AppError{}) {
					setLastAppErr(appErr)
				}
				if mappedStatus, ok := mapAppErrorToTestSetStatus(appErr); ok {
					setErrStatus(mappedStatus)
				}
				if appErr.AppErrorType == models.ErrCtxCanceled || appErr == (models.AppError{}) {
					return nil
				}
				appErrChan <- appErr
				return nil
			})
		}

		// Checking for errors in the mocking and application
		runTestSetErrGrp.Go(func() error {
			defer utils.Recover(r.logger)
			select {
			case err := <-appErrChan:
				setLastAppErr(err)
				if mappedStatus, ok := mapAppErrorToTestSetStatus(err); ok {
					setErrStatus(mappedStatus)
				} else if err.AppErrorType == models.ErrCtxCanceled {
					return nil
				}
				utils.LogError(r.logger, err, applicationFailedToRunLogMessage)
			case <-runTestSetCtx.Done():
				setErrStatus(stoppedSetStatus(ctx, setLastAppErr))
			}
			exitLoopChan <- true
			setWatchSent()
			runTestSetCtxCancel()
			return nil
		})

		// When the stack is reused across test-sets (serveTest), the agent is
		// started once and stays healthy — only the first test-set needs to wait
		// for readiness. Re-paying a 120s window per test-set is dead time where a
		// transient daemon stall can land. Mirrors the waitForAppReady gating.
		var healthHdr http.Header
		if !serveTest || r.isFirstTestSet {
			// The wait follows the agent's start, not a clock: it lasts while
			// the start makes progress (and while the engine has not run the
			// agent's container yet: compose starts it in its own time), and
			// ends once the start fails or stops making progress
			// (pkg.WatchAgentStart). A fixed budget gave up on a start a
			// loaded host ran slowly, and waited out the whole of it for one
			// that had stopped.
			agentCtx, cancel := context.WithCancel(runTestSetCtx)
			defer cancel()

			agentReadyCh := make(chan http.Header, 1)
			go pkg.AgentHealthTickerWithAnswer(agentCtx, r.logger, r.config.AgentURI, agentReadyCh)
			agentStart := pkg.WatchAgentStart(agentCtx, r.instrumentation)

			// The wait ends when the agent answers healthy, when its start
			// fails, or when the set's context ends: the user stopped keploy,
			// or the application compose started exited before the agent was
			// healthy. It is read once it ends, the set's context first
			// (whichever case the select took): neverReady tells an exit from
			// the user's stop, so an exit fails the set as that exit does, not
			// as the user's stop. With the context live, the ticker has sent
			// non-nil headers (it closes its channel only once that context
			// ends), or the start failed.
			agentUp := false
			var startErr error
			select {
			case <-runTestSetCtx.Done():
			case startErr = <-agentStart:
			case healthHdr = <-agentReadyCh:
				agentUp = healthHdr != nil
			}
			switch {
			case runTestSetCtx.Err() != nil:
				return neverReady(beforeAgentReady)
			case !agentUp:
				// Tear down the compose stack we already created before returning,
				// so a retry's `compose up` doesn't hit "container name already in
				// use" — an agent that did not come up otherwise leaves the
				// dependency containers + project network behind. Fresh ctx since
				// runTestSetCtx is being torn down; composeDown bounds itself.
				if downErr := r.instrumentation.ComposeDownOnSetupFailure(context.Background()); downErr != nil {
					r.logger.Debug("composeDown after the agent did not come up failed", zap.Error(downErr))
				}
				return models.TestSetStatusFailed, fmt.Errorf("the keploy-agent docker compose started did not come up: %w", startErr)
			}
			cancel()
		}
		if err := r.resolveExactServingForSet(runTestSetCtx, testSetID, healthHdr); err != nil {
			r.markNotJudged(testSetID)
			return models.TestSetStatusInternalErr, err
		}
		isMappingEnabled = !r.config.DisableMapping

		// In case of Docker Compose : since for every test set the agent and application are restarted, hence each test set can be considered as an indicidual test run
		// We also need the firstRun for knowing the first test set run in the whole test mode for purpose like cleanup
		err := r.hookImpl.BeforeTestSetCompose(ctx, testRunID, testSetID, r.firstRun)
		if err != nil {
			stopReason := fmt.Sprintf("failed to run BeforeTestSetCompose hook: %v", err)
			utils.LogError(r.logger, err, stopReason)
		}
		r.firstRun = false
		// Prepare header + body noise configuration for mock matching
		mockNoiseConfig := PrepareMockNoiseConfig(r.config.Test.GlobalNoise.Global, r.config.Test.GlobalNoise.Testsets, testSetID)

		if r.config.Test.FallBackOnMiss {
			r.fallbackDeprecateOnce.Do(func() {
				r.logger.Info("fallBackOnMiss flag is deprecated and ignored. Replay is now always deterministic. Remove this flag from your config.")
			})
		}

		// Kept in a variable rather than inlined so the post-bring-up
		// re-registration repeats the exact same outgoing options. See
		// ensureAgentHoldsStoredMocks.
		outgoingOpts := models.OutgoingOptions{
			RedisDrawn:                r.config.Redis.DrawnKeys(),
			KeepAppAlive:              r.config.Test.KeepAppAlive,
			Rules:                     r.config.BypassRules,
			MongoPassword:             r.config.Test.MongoPassword,
			SQLDelay:                  time.Duration(r.config.Test.Delay) * time.Second,
			Mocking:                   r.config.Test.Mocking,
			Backdate:                  testCases[0].HTTPReq.Timestamp,
			NoiseConfig:               mockNoiseConfig,
			DisableAutoHeaderNoise:    r.config.Test.DisableAutoHeaderNoise,
			MockNoiseDetection:        r.config.Test.NoiseDetection(),
			MockNoiseStrict:           r.config.Test.NoiseStrict(),
			Learn:                     r.learning(),
			LearnPool:                 r.learningPool(),
			DisableStatefulMocks:      r.statefulMocksDisabled(),
			DisableMockCorrelation:    r.config.Test.DisableMockCorrelation,
			MysqlPorts:                r.config.MysqlPorts,
			DisableMysqlAutoDetect:    r.config.DisableMysqlAutoDetect,
			DisableMysqlEndpointDrift: r.config.DisableMysqlEndpointDrift,
			DisablePgTimeSliceCohort:  r.config.DisablePgTimeSliceCohort,
			PassThroughPorts:          r.config.Record.PassThroughPorts,
			PassThroughHosts:          r.config.Record.PassThroughHosts,
		}
		err = beginSession(runTestSetCtx, outgoingOpts)
		if err != nil {
			if ctx.Err() != context.Canceled {
				utils.LogError(r.logger, err, "failed to mock outgoing")
			}
			return models.TestSetStatusFailed, err
		}

		filteredMocks, unfilteredMocks, err := loadMocksForAgent()
		if refusal := mockRefusal(ctx, err); refusal != nil {
			return models.TestSetStatusFailed, r.failSetRefusedMock(runTestSetCtx, testRunID, testSetID, testCases, notFoundRows, refusal, startTime)
		}
		if errors.Is(err, models.ErrExactServingAgentMismatch) {
			r.markNotJudged(testSetID)
			return models.TestSetStatusInternalErr, err
		}
		if err != nil {
			return models.TestSetStatusFailed, err
		}

		if !isMappingEnabled {
			r.logger.Debug("Mapping-based mock filtering strategy is disabled, using timestamp-based mock filtering strategy")
		}

		// Send initial filtering parameters to set up mocks for test set
		err = r.SendMockFilterParamsToAgent(ctx, []string{}, models.BaseTime, time.Now(), totalConsumedMocks, perTestRegion, useMappingBased, r.recordedSetShape(ctx, testSetID, testCases), nil)
		if err != nil {
			if errors.Is(err, models.ErrExactServingAgentReplaced) {
				r.markNotJudged(testSetID)
				return models.TestSetStatusInternalErr, err
			}
			return models.TestSetStatusFailed, err
		}
		r.earlierSetCalls.begin(testSetID)

		// The compose agent is up and the app is still parked behind its
		// healthcheck: this test set's refused PID map inserts are counted from
		// here. Only for an agent this test set started; one reused across
		// test sets carries the mark the last test set left, once a test set
		// has taken one (pidMarked: the first test set can end before here).
		if !serveTest || !r.pidMarked {
			r.markPIDMaps(ctx)
			// A stack this set started, or one reused whose app starts for
			// the first time, starts its app anew; one started again below
			// is anew only where its start says so.
			if composeRestart == nil && r.appStartsAnew() {
				r.tellAppStartsAnew(runTestSetCtx, testSetID, testCases)
			}
		}

		err = r.instrumentation.MakeAgentReadyForDockerCompose(ctx)
		if errors.Is(err, provenswitch.ErrAgentSwitch) {
			// The agent and this keploy are on different proven paths: no
			// verdict of this set could be trusted.
			return models.TestSetStatusInternalErr, err
		}
		if err != nil {
			utils.LogError(r.logger, err, "Failed to make the request to make agent ready for the docker compose")
		}
		// A stack kept across sets has its app, which the last set's end
		// stopped, started again now: this set is staged on the agent and
		// its pids are marked, so its startup is this set's. A container
		// read not running starts a new app: the agent is told before the
		// docker start, as for a stack this set brings up, so the new
		// process's first clock read is already at this set's first case,
		// never at a later instant only the app before it read (told after
		// the start, the app could read that instant, then the agent's move
		// to the set's first case put its clock back).
		if composeRestart != nil {
			start, err := composeRestart.StartComposeApp(ctx, func() {
				if r.appStartsAnew() {
					r.tellAppStartsAnew(runTestSetCtx, testSetID, testCases)
				}
			})
			if err != nil {
				// The base stays where the container was not read not
				// running: the daemon may have carried the start out. One
				// read not running had its base taken before the start: it
				// held no process of the app before it, so whatever runs in
				// it next is a new app.
				utils.LogError(r.logger, err, "keploy could not start the application's container again for this test-set", zap.String("test-set", testSetID))
				return models.TestSetStatusAppHalted, err
			}
			r.composeAppStopped = false
			// Only a start of a container that was not running is a new
			// app; one that ran on (a stop that did not end it, a start told
			// failed that the daemon carried out), or one the daemon never
			// described, keeps its base, and what its processes lost. The
			// reason says which: an unread container was not found running.
			switch start {
			case models.ComposeAppStartedAnew:
				// Its base was taken, and the agent told, before its start
				// (above).
			case models.ComposeAppFoundRunning:
				r.lossAppKept = "keploy found the application's container still running when it started it for this test-set (its stop at an earlier test-set's end did not end it, or a start keploy was told failed was carried out by the docker daemon)"
			default:
				r.lossAppKept = "keploy could not read the application's container from the docker daemon when it started it for this test-set (the daemon gave no answer for keploy's stall bound), so it cannot tell whether its stop at an earlier test-set's end ended the application"
			}
		}

		// Wait for the user application to become ready before firing the first test.
		// Prefers polling Test.HealthURL when set, otherwise falls back to the fixed --delay sleep.
		//
		// --keep-app-alive: the app was spawned ONCE in Start() and
		// has already passed its readiness check during the first
		// test-set to reach this wait (keptAppWaited: a set can end
		// before it); the test-sets after it inherit the warm app, so
		// paying --delay seconds (or another HealthURL poll round)
		// per boundary is dead time. Skip for those. The first
		// test-set to reach the wait still runs it so the initial app
		// startup can finish (build/boot/connect) before the first
		// request fires.
		//
		// Gate keyed on `serveTest` (the parameter Start() computes
		// as `effectiveKeepAlive`) rather than the raw config bool,
		// so the skip ONLY arms when the one-shot spawn actually
		// fired. If --keep-app-alive was set on a cmdType where the
		// one-shot spawn was suppressed (cmdType == Empty / instrument
		// off), serveTest will be false here and the readiness wait
		// runs every test-set, matching the historical lifecycle.
		// Under the proven switch every set waits for its application's
		// readiness: a warm one is ready at the first read, one that
		// never got ready for the first set is not fired at for the next,
		// and a compose app keploy started again for this set is waited for,
		// as a start (not warm: its --delay is kept).
		r.keptAppWaited = true
		if ready, why := r.waitForKeptOrFreshApp(runTestSetCtx, testCases, testSetID, serveTest, serveTest && !r.isFirstTestSet && composeRestart == nil); !ready && why == "" {
			return neverReady(beforeAccept)
		} else if !ready {
			notReady = why
		}

		// The compose bring-up retry (pkg/client/app) can leave keploy's agent
		// replaced: compose starts again an agent it stopped, or recreates one
		// under a recreate flag, and the replacement boots empty. The CLI sets
		// it up again as this one was (pkg/platform/http/session.go); should that
		// not have taken, everything this session stored on the agent lived in
		// the process that went away, and the tests would fire against an agent
		// holding nothing and report zero executed tests (keploy#4614).
		// Re-register with the replacement, or fail this test set loudly rather
		// than proceeding mockless.
		if err := r.ensureAgentHoldsStoredMocks(ctx, testRunID, testSetID, outgoingOpts, filteredMocks, unfilteredMocks,
			totalConsumedMocks, useMappingBased, testCases); err != nil {
			if errors.Is(err, models.ErrExactServingAgentMismatch) || errors.Is(err, models.ErrExactServingAgentReplaced) {
				r.markNotJudged(testSetID)
				return models.TestSetStatusInternalErr, err
			}
			if refusal := mockRefusal(ctx, err); refusal != nil {
				return models.TestSetStatusFailed, r.failSetRefusedMock(runTestSetCtx, testRunID, testSetID, testCases, notFoundRows, refusal, startTime)
			}
			return models.TestSetStatusFailed, err
		}
		// An agent the retry started in place of the one before, while the
		// app had never started, holds all of this set's evidence; any
		// other agent found replaced does not (agentStartedBeforeApp).
		r.agentStartedBeforeApp(ctx, agentWatch)
	}

	// A base path replays against an app that is already running, with nothing
	// mocked: there are no mocks to load, no agent to hand them to and no app
	// to start. Of the setup below only the run's hook is left.
	if r.noAgent {
		r.beforeFirstTestSet(ctx, testRunID)
	}

	if cmdType != utils.DockerCompose && !r.noAgent {

		filteredMocks, unfilteredMocks, err := loadMocksForAgent()
		if refusal := mockRefusal(ctx, err); refusal != nil {
			return models.TestSetStatusFailed, r.failSetRefusedMock(runTestSetCtx, testRunID, testSetID, testCases, notFoundRows, refusal, startTime)
		}
		if errors.Is(err, models.ErrExactServingAgentMismatch) {
			r.markNotJudged(testSetID)
			return models.TestSetStatusInternalErr, err
		}
		if err != nil {
			return models.TestSetStatusFailed, err
		}
		r.beforeFirstTestSet(ctx, testRunID)
		isMappingEnabled := !r.config.DisableMapping

		if !isMappingEnabled {
			r.logger.Debug("Mapping-based mock filtering strategy is disabled, using timestamp-based mock filtering strategy")
		}

		pkg.InitSortCounter(int64(max(len(filteredMocks), len(unfilteredMocks))))

		// Prepare header + body noise configuration for mock matching
		mockNoiseConfig := PrepareMockNoiseConfig(r.config.Test.GlobalNoise.Global, r.config.Test.GlobalNoise.Testsets, testSetID)

		if r.config.Test.FallBackOnMiss {
			r.fallbackDeprecateOnce.Do(func() {
				r.logger.Info("fallBackOnMiss flag is deprecated and ignored. Replay is now always deterministic. Remove this flag from your config.")
			})
		}

		err = beginSession(runTestSetCtx, models.OutgoingOptions{
			RedisDrawn:                r.config.Redis.DrawnKeys(),
			KeepAppAlive:              r.config.Test.KeepAppAlive,
			Rules:                     r.config.BypassRules,
			MongoPassword:             r.config.Test.MongoPassword,
			SQLDelay:                  time.Duration(r.config.Test.Delay) * time.Second,
			Mocking:                   r.config.Test.Mocking,
			Backdate:                  testCases[0].HTTPReq.Timestamp,
			NoiseConfig:               mockNoiseConfig,
			DisableAutoHeaderNoise:    r.config.Test.DisableAutoHeaderNoise,
			MockNoiseDetection:        r.config.Test.NoiseDetection(),
			MockNoiseStrict:           r.config.Test.NoiseStrict(),
			Learn:                     r.learning(),
			LearnPool:                 r.learningPool(),
			DisableStatefulMocks:      r.statefulMocksDisabled(),
			DisableMockCorrelation:    r.config.Test.DisableMockCorrelation,
			MysqlPorts:                r.config.MysqlPorts,
			DisableMysqlAutoDetect:    r.config.DisableMysqlAutoDetect,
			DisableMysqlEndpointDrift: r.config.DisableMysqlEndpointDrift,
			DisablePgTimeSliceCohort:  r.config.DisablePgTimeSliceCohort,
			PassThroughPorts:          r.config.Record.PassThroughPorts,
			PassThroughHosts:          r.config.Record.PassThroughHosts,
		})
		if err != nil {
			if ctx.Err() != context.Canceled {
				utils.LogError(r.logger, err, "failed to mock outgoing")
			}
			return models.TestSetStatusFailed, err
		}

		// Send initial filtering parameters to set up mocks for test set
		err = r.SendMockFilterParamsToAgent(ctx, []string{}, models.BaseTime, time.Now(), totalConsumedMocks, perTestRegion, useMappingBased, r.recordedSetShape(ctx, testSetID, testCases), nil)
		if err != nil {
			if errors.Is(err, models.ErrExactServingAgentReplaced) {
				r.markNotJudged(testSetID)
				return models.TestSetStatusInternalErr, err
			}
			return models.TestSetStatusFailed, err
		}
		r.earlierSetCalls.begin(testSetID)

		if r.instrument {
			if !serveTest {
				// Under the proven switch the app runs under a context of its
				// own, so the set's end can stop it, and wait for it, before
				// it reads what the app did after its last test (P101-b). A
				// stop of it is the app's run ending (ErrCtxCanceled), never a
				// halt or an abort of the set.
				//
				// The stop's cause (models.ErrAppStoppedForSetEnd) has the app's
				// runner say, in the run's StopKilled, whether its stop had to
				// kill the app.
				appCtx := runTestSetCtx
				var appExited chan struct{}
				if provenswitch.On() {
					var stopApp context.CancelCauseFunc
					appCtx, stopApp = context.WithCancelCause(runTestSetCtx)
					appExited = make(chan struct{})
					stopAppBeforeSetEnd = func() string {
						stopApp(models.ErrAppStoppedForSetEnd)
						if r.awaitAppExit(runTestSetCtx, appExited, setTeardown, "replay-testset", testSetDrainStall) {
							// Ended, but for what its stop left running,
							// which runs on with what it lost.
							r.lossAppRunsOn = appLeftRunning != ""
							r.lossAppRunsOnWhy = ""
							if r.lossAppRunsOn {
								r.lossAppRunsOnWhy = fmt.Sprintf("the stop of the application at test-set %s's end left running %s", testSetID, appLeftRunning)
								r.logger.Error("the stop of the application at the test-set's end left part of it running: what keploy could not capture of its processes runs on into the next test-set, whose tests are charged it ("+provenswitch.Env+"=1)",
									zap.String("test-set", testSetID),
									zap.String("leftRunning", appLeftRunning),
									zap.String("next_step", "make the application's daemons end when it is stopped (stop them in its own shutdown), or start them before keploy, where they are outside dependencies"))
							}
							return appStopKilled
						}
						// Not known to have ended: the set's run ended
						// first, or its stop made no progress for the
						// set's drain bound.
						r.lossAppRunsOn = true
						r.lossAppRunsOnWhy = fmt.Sprintf("the stop of the application at test-set %s's end was not waited out (the test-set's run ended first)", testSetID)
						if runTestSetCtx.Err() == nil {
							appStopGaveUp = true
							r.lossAppRunsOnWhy = fmt.Sprintf("the stop of the application at test-set %s's end was not waited out (it made no progress for %v)", testSetID, testSetDrainStall)
						}
						return ""
					}
				} else {
					// With the switch off the app runs under a context of
					// its own too, so the set's end can stop it as its
					// teardown does (a plain cancel: no set-end stop's rules),
					// after the set's post-script, and wait for it, before it
					// reads the calls the app made after its last test and
					// writes the set's report (stopAppBeforeReport).
					var stopApp context.CancelFunc
					appCtx, stopApp = context.WithCancel(runTestSetCtx)
					appExited = make(chan struct{})
					stopAppBeforeReport = func() {
						stopApp()
						appStopGaveUp = !r.awaitAppExit(runTestSetCtx, appExited, setTeardown, "replay-testset", testSetDrainStall) && runTestSetCtx.Err() == nil
					}
				}
				// Under the proven switch: the listens the agent saw before
				// this set's application starts are not this one's, nor what
				// an earlier application's processes lost.
				r.markReadiness(runTestSetCtx)
				if r.appStartsAnew() {
					r.tellAppStartsAnew(runTestSetCtx, testSetID, testCases)
				}
				runTestSetErrGrp.Go(func() error {
					if appExited != nil {
						defer close(appExited)
					}
					defer utils.Recover(r.logger)
					appErr = r.RunApplication(appCtx, models.RunOptions{
						AppCommand: conf.AppCommand,
					})
					appStopKilled, appLeftRunning = appErr.StopKilled, appErr.LeftRunning
					if appErr != (models.AppError{}) {
						setLastAppErr(appErr)
					}
					if mappedStatus, ok := mapAppErrorToTestSetStatus(appErr); ok {
						setErrStatus(mappedStatus)
					}
					if appErr.AppErrorType == models.ErrCtxCanceled || appErr == (models.AppError{}) {
						return nil
					}
					appErrChan <- appErr
					return nil
				})
			} else {
				// One application, started once in Start, serves every set:
				// what its processes lost in an earlier one taints this one.
				r.lossAppKept = "the application is kept alive across test-sets (--keep-app-alive): keploy started it once, before the first test-set, and it runs on into this one"
			}

			// Checking for errors in the mocking and application
			runTestSetErrGrp.Go(func() error {
				defer utils.Recover(r.logger)
				select {
				case err := <-appErrChan:
					setLastAppErr(err)
					if mappedStatus, ok := mapAppErrorToTestSetStatus(err); ok {
						setErrStatus(mappedStatus)
					} else if err.AppErrorType == models.ErrCtxCanceled {
						return nil
					}
					utils.LogError(r.logger, err, applicationFailedToRunLogMessage)
				case <-runTestSetCtx.Done():
					setErrStatus(stoppedSetStatus(ctx, setLastAppErr))
				}
				exitLoopChan <- true
				setWatchSent()
				runTestSetCtxCancel()
				return nil
			})

			// Wait for the user application to become ready before firing the first test.
			// Prefers polling Test.HealthURL when set, otherwise falls back to the fixed --delay sleep.
			// See the parallel call in the docker-compose branch above
			// for the --keep-app-alive rationale. On the non-compose
			// paths (native, docker-run, docker-start) the one-shot
			// spawn in Start() also fires when KeepAppAlive is set
			// AND cmdType is non-empty AND instrument is enabled.
			// Gate keyed on `serveTest` (the Start()-computed
			// effectiveKeepAlive predicate) — identical to the compose
			// branch above — so the readiness skip arms only when the
			// one-shot spawn actually fired.
			r.keptAppWaited = true
			if ready, why := r.waitForKeptOrFreshApp(runTestSetCtx, testCases, testSetID, serveTest, serveTest && !r.isFirstTestSet); !ready && why == "" {
				return neverReady(beforeAccept)
			} else if !ready {
				notReady = why
			}

		} else if ready, why := r.appReady(runTestSetCtx, testCases, testSetID, false, false); !ready && why == "" {
			// An application keploy did not start (no command): under the
			// proven switch the first test's address must take a connect.
			return models.TestSetStatusUserAbort, context.Canceled
		} else if !ready {
			notReady = why
		}
	}
	// A base path replays against an application already running: under the
	// proven switch, the first test's address must take a connect first.
	if r.noAgent {
		if ready, why := r.appReady(runTestSetCtx, testCases, testSetID, false, false); !ready && why == "" {
			return models.TestSetStatusUserAbort, context.Canceled
		} else if !ready {
			notReady = why
		}
	}

	if notReady == "" {
		if err := r.hookImpl.BeforeTestSetReplay(runTestSetCtx, testSetID); err != nil {
			utils.LogError(r.logger, err, "BeforeTestSetReplay hook failed; inspect your custom hook implementation or disable it for this test set if this failure is expected",
				zap.String("testSetID", testSetID),
			)
		}
	}

	ignoredTests := matcherUtils.ArrayToMap(r.config.Test.IgnoredTests[testSetID])

	testCasesCount := len(testCases)

	if len(selectedTests) != 0 {
		testCasesCount = len(selectedTests)
	}

	// Inserting the initial report for the test set
	testReport := &models.TestReport{
		Version:   models.GetVersion(),
		Total:     testCasesCount,
		Status:    string(models.TestStatusRunning),
		TimeTaken: time.Since(startTime).String(),
		CmdUsed:   r.config.Test.CmdUsed,
		Proven:    provenswitch.On(),
	}

	err = r.reportDB.InsertReport(runTestSetCtx, testRunID, testSetID, testReport)
	if err != nil {
		utils.LogError(r.logger, err, "failed to insert report")
		return models.TestSetStatusFailed, err
	}

	// var to exit the loop
	var exitLoop bool
	// An application that never got ready runs no test: the set is not judged,
	// below.
	if notReady != "" {
		exitLoop = true
		testSetStatus = models.TestSetStatusInternalErr
	}
	// internalFailure is the error of keploy's own failure that ended the set
	// INTERNAL_ERR in a way that stops the run (abortAfterTestSet), noted
	// where keploy failed; the set's end hands it on (r.setInternalErr).
	var internalFailure error
	// endedFirst is the end of the set's own that the set's loop (status, what
	// it has so far) or its watch (getErrStatus) has recorded, if any: its
	// application's exit (APP_HALTED, APP_FAULT) or keploy's internal error.
	// An end of the run that comes after it (its user's stop, the exit of
	// the application kept across the sets) does not change it, wherever
	// keploy sees that end: a test loop's head, a request that fails, the
	// set's end.
	endedFirst := func(status models.TestSetStatus) (models.TestSetStatus, bool) {
		for _, s := range []models.TestSetStatus{status, getErrStatus()} {
			switch s {
			case models.TestSetStatusAppHalted, models.TestSetStatusFaultUserApp, models.TestSetStatusInternalErr:
				return s, true
			}
		}
		return "", false
	}
	// userStop is the status the run's user's stop gives the set: USER_ABORT,
	// unless an end of the set's own came first (endedFirst).
	userStop := func(status models.TestSetStatus) models.TestSetStatus {
		if ended, first := endedFirst(status); first {
			return ended
		}
		return models.TestSetStatusUserAbort
	}
	// runEnded reports whether the run's context (ctx) has ended for its
	// user's stop (Ctrl+C, SIGTERM), whatever the switch, or for the exit of
	// the application kept across its sets (--keep-app-alive), and the status
	// the set takes for it: an end of the set's own that came first
	// (endedFirst), else USER_ABORT for the stop and the exit's for the exit
	// (stoppedSetStatus, which notes the exit for the run's stop reason). The
	// test loops stop before their next test on it, and the set's end reads
	// it. The set's watch records the same, but on a goroutine of its own
	// that nothing orders before the next test starts: without this, a test
	// could be sent after the user's stop or to an application that had
	// exited, and the set end FAILED or USER_ABORT by scheduling. It reads
	// the run's context, not the set's: the watch of a per-set application
	// cancels the set's as that application exits, and that end is the
	// watch's to name. A test whose request the stop cut short keeps the
	// verdict endedPartWay gives it: none under the switch, FAILED without it.
	runEnded := func(status models.TestSetStatus) (models.TestSetStatus, bool) {
		if !stoppedByItsUser(ctx) && keptAppExit(ctx) == (models.AppError{}) {
			return "", false
		}
		if ended, first := endedFirst(status); first {
			return ended, true
		}
		return stoppedSetStatus(ctx, setLastAppErr), true
	}
	// watchEnded is the status the set takes at a test loop's head once its
	// watch has ended it (exitLoopChan): an end of the set's own recorded
	// before that head (endedFirst; keploy's error writing the set's results,
	// say) is kept, as resolveTestSetStatus keeps it at the set's end, else
	// the watch's (its application's exit, or the user's stop). Before, the
	// watch's replaced it whenever the watch had sent by the time the loop
	// read exitLoopChan, so which end the set took was down to scheduling.
	watchEnded := func(status models.TestSetStatus) models.TestSetStatus {
		if ended, first := endedFirst(status); first {
			return ended
		}
		return getErrStatus()
	}
	// endedPartWay reports whether the context of a run with no agent has
	// ended before its tests did, and the status the set ends with if so:
	// USER_ABORT when its user stopped it, INTERNAL_ERR for anything else (a
	// deadline, or a goroutine it waits on failing). The test loops stop on
	// it, and a test whose request it cut short gets no verdict: the end of
	// the run is what failed it, or cannot be told from what did. A run with an
	// agent learns the same from the goroutine that watches its app, through
	// exitLoopChan; one with no agent starts no app and has no such goroutine.
	//
	// Under the proven switch a run with an agent stops on it too, for its
	// user's stop only: the run's context (ctx, never the set's, which the
	// watch of a per-set app cancels as that app exits) ended by its user.
	// A request that stop cut short gets no verdict, so the run exits 128+N
	// (armStoppedRunExitCode), not 1 for a test it failed. Any other end of
	// such a run's context is the watch's to name (APP_HALTED for the app's
	// exit). With the switch off such a request still fails its test, as
	// before, and the run exits 1.
	//
	// An end of the set's own that came before the user's stop (userStop)
	// is not the stop's: the request it cut short is judged as with no stop.
	endedPartWay := func() (models.TestSetStatus, bool) {
		switch {
		case runTestSetCtx.Err() == nil:
			return "", false
		case !r.noAgent:
			if provenswitch.On() && stoppedByItsUser(ctx) && userStop(testSetStatus) == models.TestSetStatusUserAbort {
				return models.TestSetStatusUserAbort, true
			}
			return "", false
		case stoppedByItsUser(runTestSetCtx):
			return models.TestSetStatusUserAbort, true
		default:
			internalFailure = fmt.Errorf("the run ended before the set's tests did: %w", context.Cause(runTestSetCtx))
			return models.TestSetStatusInternalErr, true
		}
	}
	// captureOpened is whether a test of this set has opened its capture
	// window: every later test's window carries in the misses made since the
	// previous one closed (openTestErrorCapture).
	var captureOpened bool
	// What the previous set's application missed before its first test is
	// not this set's, nor are the tests whose request its agent did not read.
	r.setCalls.reset()
	r.setRunID = testRunID
	r.requestsUnread.reset()
	r.absentNotApplied.reset()
	r.absentHeaderNames.reset()
	r.absentExcused.reset()
	// Nor are the calls an earlier run of the set missed: a run that ends
	// before its report is written leaves no misses file naming them as
	// this run's (outsideTestMisses writes this run's). keploy mock replay's
	// misses file is its own, and stays.
	localfile.RemoveMisses(r.config.Path, testSetID, localfile.TestMissesFile)
	// var to store the error in the loop
	var loopErr error
	// Add secret files to .gitignore if they exist
	if len(conf.Secret) > 0 {
		err = utils.AddToGitIgnore(r.logger, r.config.Path, "/*/secret.yaml")
		if err != nil {
			r.logger.Debug("Failed to add secret files to .gitignore", zap.Error(err))
		}
	}

	actualTestMockMappings := &models.Mapping{
		Version:   string(models.GetVersion()),
		Kind:      models.MappingKind,
		TestSetID: testSetID,
	}
	var consumedMocks []models.MockState
	// unreadDrain says which read of what the application consumed failed,
	// outside a test's own read (consumptionUnread): the set's setup drain,
	// a connection reset's check. A run with any failed read writes no empty
	// entry (see the mapping write).
	unreadDrain := ""
	// A base path mocks nothing: none was consumed, and no agent could say.
	if !r.noAgent {
		consumedMocks, err = r.hookImpl.GetConsumedMocks(runTestSetCtx) // Getting mocks consumed during initial setup
		if err == nil {
			r.exact.noteUncertainAnswersNamed(consumedMocks)
			consumedMocks = stripNoticeOnlyMocks(consumedMocks)
		}
		if err != nil {
			unreadDrain = "what the application consumed before the first test"
			noteConsumedFetchErr(err)
			if resolvedStatus, ok := resolveTestSetStatus(cmdType, testSetStatus, getErrStatus(), err); ok {
				testSetStatus = resolvedStatus
				exitLoop = true
			} else {
				utils.LogError(r.logger, err, "failed to get consumed filtered mocks")
			}
		}
	}
	logConsumedMocksDebug(r.logger, "consumed mocks during initial setup", consumedMocks,
		zap.String("testSetID", testSetID),
		zap.Int("count", len(consumedMocks)))
	// Partition the pre-first-test consumption. Everything drained here was
	// consumed BEFORE any test fired, but it is not all the same tier:
	//
	//   - Reusable/session traffic (driver handshakes, auth, connection-pool
	//     warm-up) genuinely belongs to no test — it is what the STARTUP section
	//     below exists to record, and it is folded into totalConsumedMocks as
	//     before.
	//   - PER-TEST single-use mocks can also land here when the app-readiness
	//     gate (waitForAppReady, above) polls Test.HealthURL and that endpoint
	//     calls a mocked dependency. A /health handler that runs e.g. SELECT 1
	//     against a mocked DB makes the proxy serve — and DeleteFilteredMock
	//     permanently consume — a per-test mock that belongs to a recorded test
	//     case (classically the recorded get-health test's own SELECT 1).
	//     Folding THAT into totalConsumedMocks marks it Deleted, so every later
	//     per-test filterOutDeleted strips it and the test that owns it fails
	//     with no_mocks (an intermittent, misattributed "degraded"/500 on the
	//     probe endpoint).
	//
	// So re-arm per-test mocks the gate consumed by WITHHOLDING them from
	// totalConsumedMocks: the next per-test SendMockFilterParamsToAgent rebuilds
	// the serving pool from the stored corpus and, because they are not marked
	// Deleted, re-inserts them so their owning test consumes (and then counts)
	// them. This is the same withhold-to-re-arm effect the per-retry-cycle rewind
	// (rewindConsumedForRetryCycle) uses to re-serve per-test mocks each cycle.
	// The tier is decided by isReusableTierState on the recorder-derived
	// Lifetime/type carried through GetConsumedMocks; a session->per-test mis-tag
	// only re-arms a mock (keeps it available), and the reverse mis-tag is no
	// worse than before this fix (the original fold behaviour).
	//
	// NOTE: this withhold is CLI-side. Under the experimental
	// KEPLOY_AGENT_OWNS_CONSUMED=1 path the agent filters from its own
	// never-rewound consumedPersistent, which the CLI does not touch, so the
	// gate-consumption bug is not yet fixed there (that path is OFF by default;
	// closing it needs an agent-side "un-flag consumed" primitive).
	// A carry-over mock consumed before the first test (the agent flags it
	// CarryOver: a registered kind's, or a StagingRelease need's, such as a
	// message the app received as it started, or a publish it made then) is
	// consumed once. It is not re-armed below as a readiness gate's consume
	// is, which would serve it again in every test: it is kept, and recorded
	// in the startup section, whatever window its recorded time is released
	// in. The app consumed it before any test; a mapping-mode replay names
	// the startup section in every test's call (MergeStartupMockNames), and
	// a fetch of the mapped mocks brings the agent only what a section
	// lists. (The set's staging reaches it by its recorded time.)
	carried, initialConsumed := splitCarriedConsumed(consumedMocks)
	startupConsumed, rearmedConsumed := partitionInitialConsumed(initialConsumed)
	startupConsumed = append(startupConsumed, carried...)
	// Never re-arm a broker message delivery (SQS ReceiveMessage with Messages,
	// Kafka Fetch with records) consumed before the first test, even if an
	// older agent or test hook did not flag it CarryOver/Deleted: re-arming
	// would re-stage it into a test window and deliver the same message twice.
	startupConsumed, rearmedConsumed = splitInitialDeliveries(startupConsumed, rearmedConsumed, mockLookup)
	// Under exact serving a worker-scope mock (models.Mapping.Worker) the
	// application consumed before the first test is spent for the staging
	// on the agent (decision 31): nothing re-arms it, and the set's end
	// counts it as answered (awaitWorkerScope). Withheld, it was never
	// counted: the drain is the only read of it.
	startupConsumed, rearmedConsumed = r.exact.takeWorker(startupConsumed, rearmedConsumed)
	for _, m := range startupConsumed {
		totalConsumedMocks.Set(m)
		passingTotalConsumedMocks[m.Name] = m
	}
	for _, m := range rearmedConsumed {
		r.logger.Debug("re-arming a per-test mock consumed by the readiness gate before any test fired",
			zap.String("testSetID", testSetID),
			zap.String("mock", m.Name),
			zap.String("kind", string(m.Kind)))
		// Withheld from totalConsumedMocks (so it stays re-armed for serving),
		// but seed a NON-Deleted placeholder in passingTotalConsumedMocks so
		// --remove-unused-mocks / UpdateMocks does not prune this boot/readiness
		// mock from the corpus when its owning test happens to fail or be
		// deselected this run. passingTotalConsumedMocks is never sent to the
		// agent, so this does not undo the re-arm; if the owning test later
		// passes, it overwrites this with the real MockState. Mirrors the
		// non-executed-test preserve block below.
		if _, exists := passingTotalConsumedMocks[m.Name]; !exists {
			passingTotalConsumedMocks[m.Name] = models.MockState{Name: m.Name, Kind: m.Kind}
		}
	}

	// Record the boot-time traffic as the test-set's STARTUP section.
	//
	// These are, by definition, the reusable/session mocks consumed before the
	// first test fired — driver handshakes, auth, connection-pool warm-up. They
	// belong to no single test case, so upsertActualTestMockMapping's per-test
	// window filter can never attribute them (its own comment calls them
	// "session-level traffic that should not be per-test") and until now they
	// were simply absent from mappings.yaml.
	//
	// That absence is invisible on the timestamp path, which reloads them via
	// disk.LoadBefore(firstWindowStart), but fatal on the mapping path, which
	// loads strictly by name. Writing them here is what lets the reader hand
	// them back for every test. The reusable tier is written, the carry-over
	// mocks consumed as the app started, and the re-armed per-test mocks
	// requested before the first test (a boot consumer's fetches: the app's
	// startup traffic, whatever their lifetime; bootBandOf), wherever their
	// answer came at record: a replay serves such a fetch as the app starts,
	// as this one was.
	// A per-test mock re-armed above that was recorded in a test's window (a
	// readiness gate's) belongs to its own test's section, not to startup.
	firstStart := firstRecordedTestStart(testCases)
	setupBoot := bootBandOf(rearmedConsumed, models.NewWindowSchedule(recordedTestWindows(testCases)), firstStart, "")
	// Keep genuine pre-test-1 boot deliveries (recorded before firstStart) in
	// mappings.yaml's STARTUP section, while excluding test-window deliveries
	// (recorded at or after firstStart) that were consumed early during boot so
	// they are never baked into permanent startup traffic for future mapped runs.
	setStartupMocks(actualTestMockMappings, append(append([]models.MockState(nil), withoutMessageDeliveries(startupConsumed, mockLookup, firstStart)...), setupBoot...))

	// Snapshot the post-setup consumed-mock baseline. These are the
	// reusable/session mocks (driver handshake, auth, connection pool
	// warm-up) consumed during application bootstrap, before any test
	// fires. Each mock-consistency retry cycle re-runs the passing tests
	// as a fresh forward pass, so its serving pool must START from this
	// baseline — see the rewind at the top of the replay loop below.
	baselineConsumedMocks := make(map[string]models.MockState, totalConsumedMocks.Len())
	for k, v := range totalConsumedMocks.Map() {
		baselineConsumedMocks[k] = v
	}
	// Persistent union of every MockState consumed across ALL retry cycles.
	// totalConsumedMocks is rewound to baselineConsumedMocks at the start of
	// each retry cycle, so after the loop it no longer holds the full set of
	// consumed mocks. Two post-loop readers need that full union: the
	// run-level Mocks-Consumed telemetry (r.consumedMockNames) and the
	// schema-noise-detection persistence (PersistMockNoise, which reads the
	// learned ReqBodyNoise off each MockState value — including mocks a later
	// test failed on). Fold consumed mocks in here as cycles complete; last
	// write wins, matching the pre-rewind behavior where a re-consumed mock's
	// final-cycle MockState overwrote earlier ones.
	allConsumedAcrossCycles := make(map[string]models.MockState, totalConsumedMocks.Len())
	for k, v := range totalConsumedMocks.Map() {
		allConsumedAcrossCycles[k] = v
	}
	// Test-set-scoped dependency-assertion bookkeeping.
	//
	// depMissingTests collects the tests that lost a recorded outgoing call so
	// ONE Warn can be emitted per test set at the end, instead of one per test
	// on every run. Keyed by name, and recordUnexercised DELETES on a clean
	// cycle as well as inserting on a dirty one, so a RetryPassing cycle can
	// neither double-count a test nor leave a stale entry for one that
	// recovered — the summary always describes the same cycle the persisted
	// report does. The value is the test's status, so the summary can separate
	// the tests whose response still matched (the silent-green population)
	// from the ones that were demoted.
	//
	// depAssertionInertWarned makes the "you asked for --assert-dependencies
	// but it cannot run here" warning fire once per test set rather than once
	// per test.
	depMissingTests := map[string]models.TestStatus{}
	depAssertionInertWarned := false
	// consumedUnread names the tests that own test mocks and whose consumed
	// mocks could not be read (proven switch): see testMocksUnknown.
	var consumedUnread []string
	// variablesUnjudged names the tests whose captures could not be checked
	// against what their dependency calls carried (proven switch): a
	// keploy-side fault, so the set is not judged (testVariables);
	// variablesWhy is each one's reason. Both are scoped to a test's last
	// run, as consumedUnread is.
	var variablesUnjudged []string
	variablesWhy := map[string]string{}
	// missedTests names the tests a call of which found no mock, scoped to a
	// test's last run: a set whose recording's agent dropped mocks cannot
	// vouch for them (record_mocks_dropped.go).
	var missedTests []string
	variablesWarned := false
	// consumptionUnread names every test, in any cycle and with the switch on or
	// off, for which a read of what it consumed failed: what it consumed is not
	// known, so the mapping write leaves its entry as it is (passingTests).
	var consumptionUnread []string
	// obsoleteShaped names every test whose answer did not match while a
	// recorded mock of its mapping went unconsumed: the shape of a wrong-mock
	// serve, whatever verdict the flags or a hook give it. The mapping write
	// leaves its entry as it is (passingTests).
	var obsoleteShaped []string
	// leftRecordedUnconsumed names every test that left a recorded mock of its
	// mapping unconsumed, whatever its answer. One whose row also reports a
	// call no mock answered keeps its entry as it is too (passedMissShaped).
	var leftRecordedUnconsumed []string
	// The lookup of mock name -> summary, protocol and target from the mock
	// registry (once per test set). `target` is added for the DepResult writer:
	// neither models.MockEntry (the mapping side) nor models.MockState (the
	// consumed side) carries a destination, so the only place a human-meaningful
	// target exists is the loaded *models.Mock. Can legitimately stay empty —
	// r.mockDB may be nil and the lookup's reads swallow their errors — so
	// every consumer must degrade gracefully rather than assume a hit.
	if mockLookup == nil && !r.noAgent {
		// Not built with the mocks above: they were not loaded here. A base
		// path leaves it unread: with nothing mocked, the report has no mock
		// to describe.
		mockLookup = r.readMockLookup(runTestSetCtx, testSetID)
	}
	r.wholeSetIdx = newWholeSetMockIndex(mockLookup, expectedTestMockMappings, r.exact.ownersOf(), testCases)
	r.wholeSetIdx.setUIHint(r.isK8sPlatformReplay())
	r.unexercisedMocksByTest = map[string][]string{}
	defer func() {
		r.wholeSetIdx = nil
		r.unexercisedMocksByTest = nil
	}()

	// A run that started no application (an agent already up, no -c) has
	// not marked the capture losses its tests count from: its first test set
	// marks them here, before its first test (proven switch). Its application
	// is up already, and may have opened a Unix-socket connection that every
	// test rides on (decision 20): what keploy cannot capture at all is
	// counted from the hooks' load, as the agent counts it, not from here.
	if provenswitch.On() && !r.lossMarked {
		if !r.lossRunBaseSet {
			r.lossRunBase, r.lossRunBaseSet = nil, true
		}
		r.markCaptureLosses(runTestSetCtx)
		// So is what its processes lost: keploy starts no application, so
		// nothing moves lossAppBase from the hooks' load (nil).
	}
	if !r.instrument && !r.noAgent {
		r.lossAppKept = "keploy does not start the application (no command): it was up before keploy's first read, and the one application serves every test-set"
	}

	// Separate replay into regular and streaming buckets. Regular tests can use the
	// iterative replay path from main, while streaming tests are replayed sequentially
	// afterwards so long-lived connections do not block the normal flow.
	var activeTestCases []*models.TestCase
	var streamingTests []streamingTest
	// runOrder is the order the set runs and judges its tests in; the report
	// lists them in it.
	runOrder := newRunOrder()
	// streamingOutOfOrder: a streaming test case was recorded before a test
	// case that runs ahead of it (testCases are in recorded order), so the
	// deferred streaming pass does not run in the recorded order.
	streamingOutOfOrder := false
	for _, testCase := range testCases {
		if _, ok := selectedTests[testCase.Name]; !ok && len(selectedTests) != 0 {
			continue
		}

		if _, ok := ignoredTests[testCase.Name]; ok {
			testCaseResult := &models.TestResult{
				Kind:         ignoredKind(testCase),
				Name:         testSetID,
				Status:       models.TestStatusIgnored,
				TestCaseID:   testCase.Name,
				TestCasePath: filepath.Join(r.config.Path, testSetID),
				MockPath:     filepath.Join(r.config.Path, testSetID, "mocks.yaml"),
				SkipReason:   r.skipReasonFor(testSetID, testCase.Name),
				SkipKind:     r.skipKindFor(testSetID, testCase.Name),
			}
			runOrder.note(testCase.Name)
			recordVerdict(testCase, testCaseResult)
			loopErr = r.insertTestCaseResult(runTestSetCtx, testRunID, testSetID, testCaseResult)
			if loopErr != nil {
				utils.LogError(r.logger, loopErr, "failed to insert test case result")
				break
			}
			ignored++
			continue
		}

		if deferredStreaming(testCase) {
			streamingTests = append(streamingTests, newStreamingTest(testCase, expectedTestMockMappings))
			r.logger.Debug("deferring streaming test case",
				zap.String("testcase", testCase.Name),
				zap.String("testset", testSetID))
			continue
		}

		if len(streamingTests) > 0 {
			streamingOutOfOrder = true
		}
		activeTestCases = append(activeTestCases, testCase)
	}
	for _, tc := range activeTestCases {
		runOrder.note(tc.Name)
	}
	for _, st := range streamingTests {
		runOrder.note(st.testCase.Name)
	}

	testsToRun := activeTestCases
	if len(conf.Template) == 0 && len(conf.Secret) == 0 && r.exact != nil {
		testsToRun = r.exact.orderOverlapTests(activeTestCases)
	}
	// Each pass's template values: a RetryPassing cycle that skips a test
	// case still gives later ones the value a whole pass gives them.
	tmplPass := newPassValues(tmplRun, activeTestCases)
	// Mocks the agent reports consumed outside their own window (a late server
	// push, a carry-over publish) are kept and mapped by their own window, not
	// by the running test; see carryOverAttribution.
	carryAttr := newCarryOverAttribution(testCases)
	carryAttr.bootListed = len(setupBoot) > 0
	// stoppedEarly records that a cycle exited before every test it intended to
	// run had produced a verdict. The counters cannot express this on their own:
	// `success` is ASSIGNED per cycle while `failure`/`obsolete` accumulate, and
	// `testCasesCount` counts loaded tests including the ignored, the deferred
	// streaming ones and any the selection dropped. Comparing verdicts against
	// the cycle's own testsToRun is the only statement that stays true in all of
	// those cases.
	stoppedEarly := false
	// Tests whose request got no answer, classified off the error in hand by
	// pkg.IsAppNoAnswer, and whether a cancel ended one (pkg.IsNoAnswerCanceled:
	// a stop's, which says nothing of the test it ended).
	var noAnswerTests []string
	noAnswerCanceled := false
	sendAborted := false
	noteNoAnswer := func(name string, err error) {
		if pkg.IsAppNoAnswer(err) {
			noAnswerTests = append(noAnswerTests, name)
			noAnswerCanceled = noAnswerCanceled || pkg.IsNoAnswerCanceled(err)
		}
		if pkg.IsSendAborted(err) {
			sendAborted = true
		}
	}
	// drainBeforeFiling reads, under the proven switch or when exact serving
	// has active overlap sharing, what a test that ends early (no answer, an
	// answer of another type, or one judged on its start) consumed, before its
	// row is filed: its calls are its own, not the next test's, whose drain
	// would read them otherwise, and overlap planning needs both what it
	// consumed and its finished state in default mode too. Without the switch
	// on non-overlapping sets an early row files as it always did.
	//
	// answeredInGap and gapReadErr are what the gap before it answered of its
	// calls in flight, read as it opened under exact serving
	// (drainAnsweredInGap), and that read's failure: they are its own too.
	drainBeforeFiling := func(ctx context.Context, name string, answeredInGap []models.MockState, gapReadErr error) {
		if (!provenswitch.On() && !r.exact.hasOverlapShared()) || !r.instrument {
			return
		}
		early, err := r.hookImpl.GetConsumedMocks(ctx)
		if err == nil {
			err = gapReadErr
		}
		if err != nil {
			for _, m := range answeredInGap {
				totalConsumedMocks.Set(m)
			}
			notePIIMaskedConsumed(answeredInGap)
			r.exact.notePIIMaskedRelaxedOwned(name, answeredInGap)
			consumptionUnread = appendOnce(consumptionUnread, name)
			r.exact.noteShares(name, nil, err)
			return
		}
		r.exact.notePIIMaskedRelaxedOwned(name, answeredInGap)
		r.exact.noteUncertainAnswers(name, early)
		early = stripNoticeOnlyMocks(early)
		r.exact.notePIIMaskedRelaxed(name, early)
		early = append(answeredInGap, early...)
		for _, m := range early {
			totalConsumedMocks.Set(m)
		}
		notePIIMaskedConsumed(early)
		noteConsumers(consumers, name, early)
		noteLearnedAfterEnd(learnedLate, name, early)
		r.exact.noteShares(name, early, nil)
	}
	// finalTestCaseResults is each test's last judged row, in the order the
	// loop first judged the tests: ranging a map of them wrote a report's tests
	// in an order that changed on every run. Only when RunTestSet can stream
	// shallow results into InsertReport (default *Hooks with --json off) do we
	// stage judged rows in reportDB so heavy bodies offload to disk; custom
	// hooks, --json, and interface-only ReportDB wrappers do not opt into
	// spilling so rows stay resident.
	var resultStager TestCaseResultStager
	var useResultStager bool
	if r.canStreamSpilledResults() {
		if stager, ok := r.reportDB.(TestCaseResultStager); ok {
			if _, canShallow := r.reportDB.(TestCaseResultShallowReader); canShallow {
				resultStager = stager
				useResultStager = true
			}
		}
	}
	var finalTestCaseResults *judgedRows
	if !useResultStager {
		finalTestCaseResults = newJudgedRows()
	}
	uncertainCountByTest := make(map[string]int)
	// insertNow writes a row the test loop writes at once (IGNORED, no
	// answer, an internal error). A test an earlier RetryPassing cycle judged
	// has that cycle's row in finalTestCaseResults: it is written first and
	// leaves the map, so the store holds the test's rows in the order its
	// cycles ran and its last row is its last cycle's.
	insertNow := func(name string, res *models.TestResult) error {
		if useResultStager {
			if err := resultStager.TakeStagedTestCaseResult(runTestSetCtx, testRunID, testSetID, name); err != nil {
				return err
			}
			r.inProcess.commitStaged(testRunID, testSetID, name)
		} else if earlier := finalTestCaseResults.take(name); earlier != nil {
			if err := r.insertTestCaseResult(runTestSetCtx, testRunID, testSetID, earlier); err != nil {
				return err
			}
		}
		return r.insertTestCaseResult(runTestSetCtx, testRunID, testSetID, res)
	}
	// firstCycleLearned is, once a retry cycle of record's full round
	// begins, every mock state the set's first cycle consumed: what the learn
	// step learned there, the one cycle it learns in. nil while no retry
	// cycle ran.
	var firstCycleLearned map[string]models.MockState
	// lastStream: the deferred streaming test case the streaming pass sends
	// last (lastSentOf), in the last set that runs: it, not one of the
	// passes before it, carries KEPLOY-LAST-TESTCASE. nil when that pass
	// sends none: the last of the passes before it then carries it.
	var lastStream *models.TestCase
	if r.noLaterSetRuns {
		deferred := make([]*models.TestCase, 0, len(streamingTests))
		for _, st := range streamingTests {
			deferred = append(deferred, st.testCase)
		}
		lastStream = r.lastSentOf(deferred, refusedTests)
	}
	itr := 1
	if r.config.RetryPassing {
		itr = 5
	}
	for replay := 0; replay < itr; replay++ {
		// Mock-consistency retry cycles (replay > 0) re-run the tests that
		// passed the previous cycle as a fresh forward pass. Rewind the
		// consumed-mock filter to the post-setup baseline so each re-run
		// test's PER-TEST single-use mocks — consumed via DeleteFilteredMock
		// and flagged Usage=Deleted during the previous cycle — are served
		// again. Without this rewind those mocks stay in totalConsumedMocks
		// as Deleted; the agent's filterOutDeleted then strips them from the
		// retry pool and every test that drives a per-test mock (MongoDB
		// find/update, SQL query, non-idempotent HTTP) fails the retry with
		// match_phase=no_mocks even though it passed the first pass. The
		// window filter alone can't save them: the mock IS in the window,
		// it's the Deleted flag that removes it. Mocks consumed in the prior
		// cycle are folded into allConsumedAcrossCycles first so the post-loop
		// readers (Mocks-Consumed telemetry and PersistMockNoise) stay complete.
		if replay > 0 {
			// The first cycle's learning ends before it is read: after its
			// last test the pool is served with the learn step still on, so
			// a call the application makes there (a heartbeat) is learned,
			// and would be read only with the retry cycle's first test,
			// after firstCycleLearned. The learn step ends on the agent
			// first, and what the gap consumed is read now, the first
			// cycle's (endFirstCycleLearning).
			if r.learning() && firstCycleLearned == nil {
				gap, err := r.endFirstCycleLearning(runTestSetCtx, r.exact, nextExactTest(testsToRun, selectedTests, ignoredTests, refusedTests))
				if err != nil {
					if errors.Is(err, models.ErrExactServingAgentReplaced) {
						utils.LogError(r.logger, err, "agent was replaced mid-set by an older agent without exact serving; stopping test set as not judged")
						r.markNotJudged(testSetID)
						midSetReplacedErr = err
						internalFailure = err
						testSetStatus = models.TestSetStatusInternalErr
						exitLoop = true
						break
					}
					r.logger.Warn("keploy could not read what the application consumed after the test set's last test case, before its retry cycles: what the learn step learned there is not kept, and the next keploy test may not find it on the recordings",
						zap.String("testSetID", testSetID), zap.Error(err),
						zap.String("next_step", "run keploy record again"))
				}
				r.exact.noteUncertainAnswersNamed(gap)
				gap = stripNoticeOnlyMocks(gap)
				for _, m := range gap {
					totalConsumedMocks.Set(m)
				}
				notePIIMaskedConsumed(gap)
				r.exact.notePIIMaskedRelaxedNamed(gap)
			}
			totalConsumedMocks = r.rewindConsumedForRetryCycle(totalConsumedMocks, baselineConsumedMocks, allConsumedAcrossCycles)
			// Record's full round learns in the set's first cycle only. A
			// retry cycle runs the passing tests again, test-1 after
			// test-N, so recorded order is no longer replay order: a late
			// call of test-N read in test-1's window would be paired with
			// test-1's own recording and its value learned as noise. The
			// agent's learn step ends from the cycle's first filter on
			// (endLearning); the cycle is served as keploy test serves and
			// judged, and what the replay keeps is what the first cycle
			// learned (firstCycleLearned), never a later cycle's state of
			// the same mock, which carries none of it.
			if r.learning() && firstCycleLearned == nil {
				firstCycleLearned = make(map[string]models.MockState, len(allConsumedAcrossCycles))
				for k, v := range allConsumedAcrossCycles {
					firstCycleLearned[k] = v
				}
				r.logger.Info("keploy runs the test set's passing test cases again (retryPassing) without the learn step: those runs are judged with what the first run learned on the recordings, and learn nothing, as they do not run in the order the tests were recorded in; what is kept is what the first run learned",
					zap.String("testSetID", testSetID),
					zap.String("next_step", "nothing to do: a test that passed with the first run's learning is judged with it again"))
				// The retry cycles are served the recordings with what the
				// first cycle learned on them, as much as the replay keeps
				// (keptLearning): a test that passed in the first cycle only
				// through learned drift is judged with it again, never failed
				// for learning the retry cycles do not take.
				if err := r.serveFirstCycleLearned(runTestSetCtx, r.exact, nextExactTest(testsToRun, selectedTests, ignoredTests, refusedTests), r.keptLearning(firstCycleLearned, consumers)); err != nil {
					if errors.Is(err, models.ErrExactServingAgentReplaced) {
						utils.LogError(r.logger, err, "agent was replaced mid-set by an older agent without exact serving; stopping test set as not judged")
						r.markNotJudged(testSetID)
						midSetReplacedErr = err
						internalFailure = err
						testSetStatus = models.TestSetStatusInternalErr
						exitLoop = true
						break
					}
					r.logger.Warn("keploy could not serve the test set's retry cycles what its first run learned (the error names what the keploy agent cannot do): this retry is judged without the first cycle's learning, so a test that passed there only through drift it learned may fail in it, and keeps that failure",
						zap.String("testSetID", testSetID), zap.Error(err),
						zap.String("next_step", "run keploy record again, or without retryPassing (--retry-passing-test)"))
				}
			}
		}
		// Every pass over the set starts each template key at its recorded
		// value, so a cycle's producers capture again from their own answers;
		// a producer the cycle skips gives its last capture at its place.
		tmplPass.start()
		var nextTestsToRun []*models.TestCase
		var currentFailures int
		var currentObsolete int
		var currentSkipped int
		var currentSuccess int
		currentPassingMocks := make(map[string]models.MockState)

		// lastInPass: the test case whose request this pass sends last
		// (lastSentOf), in the last set that runs, when the streaming pass
		// after it sends none (lastStream). A retry cycle's pass sends it
		// on its own last.
		var lastInPass *models.TestCase
		if r.noLaterSetRuns && lastStream == nil {
			lastInPass = r.lastSentOf(testsToRun, refusedTests)
		}

		// Labelled so the two type-assertion failure paths inside
		// `switch testCase.Kind` can leave the LOOP. A bare `break` there exits
		// only the switch, and execution falls through to the scoring switch
		// with testPass=false/testResult=nil — counting the same test a second
		// time and then persisting an "internal error: comparison returned no
		// result" row for it, so a test that never ran shows up in the failure
		// total. Their sibling at the simulate-error site is not inside a
		// switch and has always exited the loop; these two differed only by
		// accident of nesting.
	testLoop:
		for idx, testCase := range testsToRun {
			tmplPass.reach(testCase)

			// The run's last test case, the pass's last sent of the last
			// set that runs (lastInPass), carries KEPLOY-LAST-TESTCASE.
			if testCase == lastInPass {
				r.isLastTestCase = true
				testCase.IsLast = true
			}

			if _, ok := selectedTests[testCase.Name]; !ok && len(selectedTests) != 0 {
				currentSkipped++
				continue
			}

			// No ignored test reaches this today: the loop that builds
			// activeTestCases reports each ignored test IGNORED, with its
			// reason and kind, and leaves it out, and testsToRun is
			// activeTestCases or the passes among them (nextTestsToRun).
			if _, ok := ignoredTests[testCase.Name]; ok {
				testCaseResult := &models.TestResult{
					Kind:         ignoredKind(testCase),
					Name:         testSetID,
					Status:       models.TestStatusIgnored,
					TestCaseID:   testCase.Name,
					TestCasePath: filepath.Join(r.config.Path, testSetID),
					MockPath:     filepath.Join(r.config.Path, testSetID, "mocks.yaml"),
					SkipReason:   r.skipReasonFor(testSetID, testCase.Name),
					SkipKind:     r.skipKindFor(testSetID, testCase.Name),
				}
				recordVerdict(testCase, testCaseResult)
				loopErr = insertNow(testCase.Name, testCaseResult)
				if loopErr != nil {
					utils.LogError(r.logger, loopErr, "failed to insert test case result")
					break
				}
				ignored++
				currentSkipped++
				continue
			}

			// Stop early before the hook and URL mutations if an exit signal is
			// already pending — avoids mutating test cases that will never run.
			select {
			case <-exitLoopChan:
				testSetStatus = watchEnded(testSetStatus)
				exitLoop = true
			default:
			}
			if status, ended := endedPartWay(); ended {
				testSetStatus, exitLoop = status, true
			}
			if status, ended := runEnded(testSetStatus); ended {
				testSetStatus, exitLoop = status, true
			}
			if exitLoop {
				break
			}

			// Exact serving: this test case opens next, unless it is refused
			// below. When the pool call before it did not name its calls in
			// flight (a retry cycle's first test case, or the one it named did
			// not open), they are named now, before its hooks run, and the pool
			// answers them until it opens (serveExactAhead).
			if len(refusedTests[testCase.Name]) == 0 {
				r.serveExactAhead(runTestSetCtx, r.exact, testCase.Name)
			}

			// Run pre-test mutation hook once per test case (not on retries) to
			// avoid compounding side effects from in-place mutations.
			if replay == 0 {
				if mutator, ok := r.hookImpl.(TestCaseMutator); ok {
					if err := mutator.BeforeTestCaseRun(runTestSetCtx, testCase, testSetID); err != nil {
						if refusal := testCaseRefusal(runTestSetCtx, err); refusal != nil {
							currentFailures++
							testSetStatus = models.TestSetStatusFailed
							if loopErr = r.failHookRefusedTest(runTestSetCtx, testRunID, testSetID, testCase, refusal); loopErr != nil {
								break
							}
							continue
						}
						r.sayBeforeTestCaseRunFailed(err, testCase)
					}
				}
			}

			// replace the request URL's BasePath/origin if provided — gated on
			// replay==0 to prevent the prefix from being joined on again on retries.
			if replay == 0 {
				if err := r.applyBasePath(ctx, testCase); err != nil {
					currentFailures++
					testSetStatus = models.TestSetStatusFailed
					if loopErr = r.failUnsentTest(runTestSetCtx, testRunID, testSetID, testCase, err); loopErr != nil {
						break
					}
					continue
				}
			}

			// A placeholder refused when the set loaded: the test case fails
			// with the reason, unsent.
			if why := refusedTests[testCase.Name]; len(why) > 0 {
				currentFailures++
				testSetStatus = models.TestSetStatusFailed
				if loopErr = r.failRefusedTest(runTestSetCtx, testRunID, testSetID, testCase, why); loopErr != nil {
					break
				}
				continue
			}

			var testStatus models.TestStatus
			var testResult *models.Result
			var testPass bool
			var loopErr error
			var captured []models.TemplateCapture
			var templateFailures []models.TemplateFailure
			// boundVariables is what the agent bound in this test (proven
			// switch), for the report; variablesUnchecked, why its captures
			// could not be checked (it then has no verdict).
			var boundVariables []models.VariableBinding
			variablesUnchecked := ""

			reqTime, respTime := testWindowOf(testCase)

			// Per-test names PLUS the test-set's startup names. On this path the
			// agent calls disk.LoadByNames(MockMapping) and loads nothing else,
			// so omitting startup names leaves the app's boot mocks (handshake,
			// auth, pool warm-up) out of the pool for every test — the gap the
			// startup section exists to close. The timestamp path needs no
			// equivalent: it reloads them via disk.LoadBefore(firstWindowStart).
			expectedNames := models.MergeStartupMockNames(expectedTestMockMappings[testCase.Name], startupMockNames)
			// Open this test's capture window BEFORE moving the agent's mock
			// window to it: moving it releases what the test recorded the app
			// being pushed (a Pulsar MESSAGE), and a call the app makes at once
			// in reaction is this test's. Opened after, that miss landed with
			// no window open and was discarded.
			// What the filter that opens the test case carries, read before
			// its capture window opens: the agent's learn step awaits the
			// request from then on.
			opening := r.openingOf(tmplRun, testSetID, testCase)
			// Exact serving: a test case begins only over the pool, never
			// over the last test case's own view (poolBeforeBegin). Its
			// capture window opens next, where the agent's learn tracker
			// begins it (openTestErrorCapture). When the agent takes no
			// pool call, or opens no window, the set stops here, before the
			// test case's view is asked for, never a pass, and keploy says
			// so at once (logStoppedBeforeTest). The set's end gives the
			// set its verdict (notBegun): not judged when the status is
			// keploy's own failure, else the status of what failed the call.
			beginErr := r.poolBeforeBegin(runTestSetCtx, r.exact, testCase.Name)
			if beginErr == nil {
				beginErr = r.openTestErrorCapture(runTestSetCtx, r.exact, &captureOpened, testCase.Name)
			}
			if beginErr != nil {
				exitLoop = true
				// A run stopped under the call (the user's stop, the app
				// watcher's cancel) is not keploy's failure: the set's end
				// gives it the status of whoever stopped it.
				if runTestSetCtx.Err() != nil {
					break
				}
				r.logStoppedBeforeTest(testSetID, beginErr)
				notBegun = beginErr
				if resolvedStatus, ok := resolveTestSetStatus(cmdType, testSetStatus, getErrStatus(), beginErr); ok {
					testSetStatus = resolvedStatus
				} else {
					testSetStatus = models.TestSetStatusInternalErr
				}
				break
			}
			if r.exact != nil {
				err = r.serveExactTest(runTestSetCtx, r.exact, testCase.Name, opening)
			} else {
				err = r.SendMockFilterParamsToAgent(runTestSetCtx, expectedNames, reqTime, respTime, totalConsumedMocks, perTestRegion, useMappingBased, recordedSetShape{}, &opening)
			}
			if err != nil {
				if errors.Is(err, models.ErrExactServingAgentReplaced) {
					utils.LogError(r.logger, err, "agent was replaced mid-set by an older agent without exact serving; stopping test set as not judged")
					r.markNotJudged(testSetID)
					midSetReplacedErr = err
					internalFailure = err
					testSetStatus = models.TestSetStatusInternalErr
					exitLoop = true
					break
				}
				if resolvedStatus, ok := resolveTestSetStatus(cmdType, testSetStatus, getErrStatus(), err); ok {
					testSetStatus = resolvedStatus
				} else {
					utils.LogError(r.logger, err, "failed to update mock parameters on agent")
				}
				break
			}
			// Exact serving: what the gap answered of this test case's calls in
			// flight was flagged consumed as it opened. It is read now, before
			// its request is sent, so that a drain after the request (the
			// transport-reset re-send gate, retryResetOnce) holds the request's
			// consumption alone; it is the test case's, read with the rest.
			if r.exact.isPIIMaskedRelaxed(testCase.Name) {
				cutoff, unc := r.agentTime(time.Now().UTC())
				r.setCalls.markPIIMaskedRelaxedFor(testCase.Name, cutoff.Add(-unc))
			}
			r.exact.clearPIIMaskedRelaxed(testCase.Name)
			r.exact.clearUncertainAnswers(testCase.Name)
			delete(uncertainCountByTest, testCase.Name)
			answeredInGap, gapReadErr := r.drainAnsweredInGap(runTestSetCtx, r.exact, testCase.Name)
			r.exact.noteUncertainAnswersOwned(testCase.Name, answeredInGap)
			answeredInGap = stripNoticeOnlyMocks(answeredInGap)
			notePIIMaskedConsumed(answeredInGap)
			r.exact.notePIIMaskedRelaxedOwned(testCase.Name, answeredInGap)

			// Host and Port replacements are now handled inside SimulateHTTP/SimulateGRPC via config parameters.
			// This ensures that replaceWith configuration takes precedence over global host/port overrides.

			started := time.Now().UTC()
			replayStarts[testCase.Name] = started
			r.setCalls.clearResponseReceived(testCase.Name)

			// What is sent: the request with this run's template values, on a
			// copy. testCase stays as written.
			sent := toSend(tmplRun, testCase)
			resp, loopErr := r.simulate(runTestSetCtx, &sent, testSetID)

			// A "connection reset by peer" / unexpected EOF while exchanging
			// the request is, under loaded CI replaying a DOCKER app, dominated
			// by docker's userland proxy (docker-proxy) resetting a freshly
			// accepted host-side connection during connection setup — the app
			// never processed the request, so zero mocks were consumed. That
			// case is a transient transport failure, not a real regression, and
			// keploy would otherwise record a false status_code=0.
			//
			// We re-send ONLY when it is provably safe: the agent reports that
			// THIS request consumed no new mocks. MockManager.GetConsumedMocks
			// is per-call and DRAINING (it returns only what was consumed since
			// the last drain, which the normal per-test drain already emptied),
			// so a non-empty result means this request burned a single-use mock
			// — the gate then refuses to retry, because re-running would
			// re-exercise non-idempotent logic against exhausted mocks and
			// fabricate a verdict. This mirrors the ECONNREFUSED re-send
			// (pkg.SimulateHTTP), just establishing the "nothing irreversible
			// happened" invariant via mock consumption instead of error type.
			//
			// On that refusal path retryResetOnce hands back the mocks its gate
			// DRAINED for this failed request; we fold them into
			// totalConsumedMocks so the next SendMockFilterParamsToAgent's
			// filterOutDeleted still drops those exhausted mocks (the drain only
			// affects keploy-side reporting, never the agent's own serving
			// state — see retryResetOnce).
			if loopErr != nil && pkg.IsTransportConnReset(loopErr) {
				retryResp, retried, drainedConsumed, drainErr := r.retryResetOnce(runTestSetCtx, &sent, testSetID, loopErr)
				if retried {
					resp, loopErr = retryResp, nil
				} else {
					r.exact.noteUncertainAnswers(testCase.Name, drainedConsumed)
					drainedConsumed = stripNoticeOnlyMocks(drainedConsumed)
					for _, m := range drainedConsumed {
						totalConsumedMocks.Set(m)
					}
					notePIIMaskedConsumed(drainedConsumed)
					r.exact.notePIIMaskedRelaxed(testCase.Name, drainedConsumed)
					// Fold drainedConsumed into answeredInGap so
					// drainBeforeFiling reports every mock this failed request
					// consumed to r.exact.noteShares / overlapPlan.
					if len(drainedConsumed) > 0 {
						answeredInGap = append(answeredInGap, drainedConsumed...)
					}
					if drainErr != nil && gapReadErr == nil {
						gapReadErr = drainErr
					}
					// No test's mapping reads this drain: its flagged mocks go
					// to their owners by the release rule.
					carryAttr.mapDrained(actualTestMockMappings, passingTotalConsumedMocks, drainedConsumed)
					if drainErr != nil {
						noteConsumedFetchErr(drainErr)
						if unreadDrain == "" {
							unreadDrain = "what " + testCase.Name + " consumed before its connection reset"
						}
					}
				}
			}

			// A gRPC stream the app kept open on keepalives
			// (pkg.ErrStreamHeldOpen): past its recording, every recorded
			// message having come, or short of it (pkg.ErrStreamStalled,
			// whose rest SimulateGRPC took from the recording). What came is
			// compared, with the recorded trailers the app never sent (as a
			// gRPC client reads them, a Trailers-Only recording's from its
			// one header block: models.GrpcResp.TrailersAsRead), and the
			// test has no verdict (FailureInfo.StreamHeldOpen, row W1).
			var heldOpen string
			if loopErr != nil && errors.Is(loopErr, pkg.ErrStreamHeldOpen) {
				if g, ok := resp.(*models.GrpcResp); ok && g != nil {
					g.Trailers = grpcMatcher.AsClientReads(sent.GrpcResp.TrailersAsRead())
					heldOpen, loopErr = loopErr.Error(), nil
				}
			}

			// The test case has its answer, or none: it ends here. Record when
			// the response was received before switching to the pool view so
			// calls made after response receipt are classified as post-response
			// notices regardless of which window decides them. Under exact
			// serving the agent serves the pool from now, so what is read next
			// is final, and a call the application makes from here, a late
			// asynchronous call of this test case's included, is the pool's.
			// (Waiting for the test case's calls still in flight comes with
			// the end count, stacked on the proxy's connection counter.)
			answeredAt := time.Now()
			respAt, respUnc := r.agentTime(answeredAt)
			if loopErr == nil {
				r.setCalls.noteResponseReceived(testCase.Name, respAt, respUnc)
			}
			exactEndErr := r.serveExactPool(runTestSetCtx, r.exact, nextExactTest(testsToRun[idx+1:], selectedTests, ignoredTests, refusedTests))
			if errors.Is(exactEndErr, models.ErrExactServingAgentReplaced) {
				utils.LogError(r.logger, exactEndErr, "agent was replaced mid-set by an older agent without exact serving; stopping test set as not judged")
				r.markNotJudged(testSetID)
				midSetReplacedErr = exactEndErr
				internalFailure = exactEndErr
				testSetStatus = models.TestSetStatusInternalErr
				exitLoop = true
				break
			}
			if r.exact == nil {
				r.closeNonExactWindow(runTestSetCtx, testCase.Name)
			}

			if loopErr != nil {
				if status, ended := endedPartWay(); ended {
					testSetStatus, exitLoop = status, true
					break
				}
			}

			if loopErr != nil && pkg.AnswerBegan(loopErr) && resp != nil {
				// An answer that began (its status and headers, gRPC
				// metadata) and then nothing of its body: its start is judged
				// first, apart from the template and capture path. A start
				// that differs is a judged failure; only one that matches
				// fails closed, not judged, below.
				if testCaseResult, differs := r.startFailedRow(tmplRun, &sent, noAnswerView(tmplRun, &sent), resp, testSetID, started); differs {
					sayStartJudged(r.logger, testCase.Name, loopErr)
					noteNoAnswer(testCase.Name, loopErr)
					drainBeforeFiling(runTestSetCtx, testCase.Name, answeredInGap, gapReadErr)
					currentFailures++
					testSetStatus = models.TestSetStatusFailed
					r.attachMockErrorsAt(runTestSetCtx, testSetID, testCase.Name, testCaseResult, answeredAt)
					recordVerdict(testCase, testCaseResult)
					loopErr = insertNow(testCase.Name, testCaseResult)
					if loopErr != nil {
						utils.LogError(r.logger, loopErr, "failed to insert test case result for an answer judged on its start")
						break
					}
					continue
				}
			}

			if loopErr != nil {
				sayNoAnswer(ctx, r.logger, testCase.Name, loopErr, "failed to simulate request")
				noteNoAnswer(testCase.Name, loopErr)
				drainBeforeFiling(runTestSetCtx, testCase.Name, answeredInGap, gapReadErr)
				currentFailures++
				testSetStatus = models.TestSetStatusFailed
				testCaseResult := r.CreateFailedTestResult(noAnswerView(tmplRun, &sent), testSetID, started, loopErr)
				markAnswerStalled(testCaseResult, loopErr)
				// Finalize the capture window even on this early exit, so a miss
				// during this (failed) test attaches here and isn't carried to
				// the next test or lost.
				r.attachMockErrorsAt(runTestSetCtx, testSetID, testCase.Name, testCaseResult, answeredAt)
				recordVerdict(testCase, testCaseResult)
				loopErr = insertNow(testCase.Name, testCaseResult)
				if loopErr != nil {
					utils.LogError(r.logger, loopErr, "failed to insert test case result for simulation error")
					break
				}
				continue
			}

			// instrumentConsumedFetchErr captures whether THIS test's per-test
			// consumed-mock fetch in instrument mode succeeded. Read later by
			// the per-test perTestConsumedKnown signal so a failed instrument
			// fetch is treated the same as a failed non-instrument fetch
			// (skip MockMismatches / MatchedCalls rather than emit stale data).
			var instrumentConsumedFetchErr error
			var perTestUncertainRaw []models.MockState
			if r.instrument {
				consumedMocks, err = r.hookImpl.GetConsumedMocks(runTestSetCtx)
				if err == nil {
					perTestUncertainRaw = consumedMocks
					r.exact.noteUncertainAnswers(testCase.Name, consumedMocks)
					consumedMocks = stripNoticeOnlyMocks(consumedMocks)
					notePIIMaskedConsumed(consumedMocks)
					r.exact.notePIIMaskedRelaxed(testCase.Name, consumedMocks)
				}
				if err == nil && exactEndErr != nil {
					err = exactEndErr
				}
				if err == nil && gapReadErr != nil {
					err = gapReadErr
				}
				if err == nil && len(answeredInGap) > 0 {
					consumedMocks = append(answeredInGap, consumedMocks...)
				}
				instrumentConsumedFetchErr = err
				if err != nil {
					notePIIMaskedConsumed(answeredInGap)
					consumptionUnread = appendOnce(consumptionUnread, testCase.Name)
					if resolvedStatus, ok := resolveTestSetStatus(cmdType, testSetStatus, getErrStatus(), err); ok {
						testSetStatus = resolvedStatus
						exitLoop = true
					} else {
						utils.LogError(r.logger, err, "failed to get consumed filtered mocks")
					}
					// On fetch failure, consumedMocks may carry stale/partial
					// data from the previous test. Clear it so downstream uses
					// in this iteration (logging, mockNames, upsertActualTest-
					// MockMapping) and the next iteration's filter params
					// don't attribute the previous test's data to this one.
					consumedMocks = nil
					noteConsumedFetchErr(err)
				}
				logConsumedMocksDebug(r.logger, "consumed mocks after test case simulation", consumedMocks,
					zap.String("testSetID", testSetID),
					zap.String("testCaseID", testCase.Name),
					zap.Int("count", len(consumedMocks)),
					zap.Bool("fetchOk", instrumentConsumedFetchErr == nil))
				// totalConsumedMocks aggregation is implicit-gated: on fetch
				// failure consumedMocks was nil'd above, so this loop is a
				// no-op and stale data can't leak into the next iteration's
				// filter params (SendMockFilterParamsToAgent).
				for _, m := range consumedMocks {
					totalConsumedMocks.Set(m)
				}
				noteConsumers(consumers, testCase.Name, consumedMocks)
				noteLearnedAfterEnd(learnedLate, testCase.Name, consumedMocks)
				r.exact.noteShares(testCase.Name, consumedMocks, instrumentConsumedFetchErr)
			}

			r.logger.Debug("test case kind", zap.String("kind", string(testCase.Kind)), zap.String("testcase", testCase.Name), zap.String("testset", testSetID))

			mockNames := make([]string, 0, len(consumedMocks))
			for _, m := range consumedMocks {
				mockNames = append(mockNames, m.Name)
			}

			expectedMocks, hasExpectedMocks := expectedTestMockMappings[testCase.Name]

			// Compute non-DNS expected and consumed name slices once; reused for subset check and mismatch reporting.
			// Only PER-TEST mocks participate in the consumed-vs-expected
			// assertion. DNS (non-deterministic resolution order),
			// connection failures (nothing consumes one at replay yet) and
			// reusable/startup-tier mocks (session / connection / config,
			// recorded once at app boot and shared across tests) stay in the
			// mapping but are excluded here, from both sides: including them
			// would falsely demote tests to OBSOLETE.
			//
			// eligibleExpectedEntries is the SHARED filter — literally the
			// same call buildDepResults makes. Both the verdict signal
			// (mockSetMismatch, via filteredExpectedNames) and the honesty
			// signal (noEligibleDeps, below) are derived from its result, so
			// they cannot drift from the rows the writer emits. It used to be
			// written out inline here and again in the writer; see the
			// function's doc comment for what a one-sided widening of those
			// two copies did to the report.
			allExpectedMocks := expectedMocks
			expectedMocks = r.exact.withoutOverlapSharedEntries(expectedMocks)
			eligibleExpected := eligibleExpectedEntries(expectedMocks, mockKindByName, reusableMockNames)
			filteredExpectedNames := make([]string, 0, len(eligibleExpected))
			for _, m := range eligibleExpected {
				filteredExpectedNames = append(filteredExpectedNames, m.Name)
			}
			allEligibleExpectedCount := len(filteredExpectedNames)
			if r.exact.hasOverlapShared() && len(expectedMocks) != len(allExpectedMocks) {
				allEligibleExpectedCount = countEligibleExpectedEntries(allExpectedMocks, mockKindByName, reusableMockNames)
			}

			// consumedOutsideAssertion is the consumed-side twin of
			// eligibleExpectedEntries (and the filter buildDepResults uses), so
			// the two sides exclude the same kinds and excluded mock names.
			filteredMockNames := make([]string, 0, len(consumedMocks))
			for _, m := range consumedMocks {
				if consumedOutsideAssertion(m) || reusableMockNames[m.Name] {
					continue
				}
				filteredMockNames = append(filteredMockNames, m.Name)
			}

			// depAssertionValid: the ONE predicate under which an
			// expected-vs-consumed comparison is a valid per-test assertion.
			// It gates the verdict signal (mockSetMismatch) AND the DepResult
			// rows that explain it, so the two cannot diverge.
			//
			// Every conjunct is load-bearing:
			//   - r.instrument: SendMockFilterParamsToAgent returns early when
			//     it is false, so the per-test mapping is NEVER ARMED and the
			//     agent serves from the whole pool. "Which mock got consumed
			//     for this request" is then decided across all tests, so the
			//     comparison is not attributable to one test at all.
			//   - useMappingBased && isMappingEnabled: without them
			//     determineMockingStrategy hands back defaultMappings and there
			//     is no per-test expectation to compare against.
			//   - hasExpectedMocks: nothing recorded for this test.
			//   - instrumentConsumedFetchErr == nil: the fetch failed and
			//     consumedMocks was cleared to nil above, which would
			//     deterministically compute mockSetMismatch=true (empty subset
			//     of any non-empty expected set) and falsely mark the test
			//     OBSOLETE — and, on the rows side, report every dependency as
			//     missing — because of an unrelated transport error.
			depAssertionValid := r.instrument && useMappingBased && isMappingEnabled && hasExpectedMocks && instrumentConsumedFetchErr == nil
			// Under the proven switch a test that owns test mocks has no verdict
			// when what it consumed could not be read: whether it made every
			// recorded call is unknown.
			testMocksUnread := testMocksUnknown(r.instrument && useMappingBased && isMappingEnabled, allEligibleExpectedCount, instrumentConsumedFetchErr)
			if testMocksUnread {
				consumedUnread = appendOnce(consumedUnread, testCase.Name)
			} else {
				// Scoped to the test's last run, whose row is the one kept
				// (finalTestCaseResults): a --retry-passing cycle that read
				// what it consumed clears an earlier cycle's unread read.
				consumedUnread = slices.DeleteFunc(consumedUnread, func(n string) bool { return n == testCase.Name })
			}

			mockSetMismatch := false
			if depAssertionValid {
				// Compare only per-test mocks (DNS + reusable/startup tiers
				// excluded above) since those are the only mocks
				// deterministically tied to a single test.
				mockSetMismatch = !isMockSubset(filteredMockNames, filteredExpectedNames)
			}
			// noEligibleDeps: the recording DOES map dependencies to this
			// test and the filter above removed every one of them, so
			// buildDepResults has nothing to assert and reports NOT-CHECKED
			// (see its eligibility guard). That is the ordinary outcome for a
			// recording whose mocks carry no per-test tier tag — untagged
			// HTTP/Postgres/MySQL egress is classified session-tier by
			// models.Mock.DeriveLifetime — so without a warning the user gets
			// a report full of `dependencies_checked: false` and no statement
			// of why.
			//
			// Computed from the SAME two lists the assertion itself uses
			// (expectedMocks, filteredExpectedNames), so the warning cannot
			// claim something buildDepResults disagrees with.
			noEligibleDeps := len(expectedMocks) > 0 && len(filteredExpectedNames) == 0

			// One WARN per test set when the knob was asked for but cannot be
			// honoured. Without it --assert-dependencies in CI against a
			// legacy (unmapped) test set, with test.disableMapping set, or
			// against a recording with no per-test-tier dependency at all,
			// produces a green run and no indication the assertion never ran
			// — the same silent-green class the slice exists to close.
			//
			// Called per TEST CASE (the latch keeps it one line per test set)
			// because noEligibleDeps is a property of this test's own mapped
			// entries, not of the test set.
			//
			// deferredStreaming is false here: this loop only ever sees the
			// non-streaming bucket. The streaming tests were split out above
			// and get their own latched call in Phase 2.
			//
			// instrumentConsumedFetchErr != nil is passed as its OWN reason
			// rather than being left to fall through to noEligibleDeps. A
			// failed fetch nils consumedMocks, which is a transport error the
			// operator can act on; blaming the recording's tier for it sent
			// them to re-tag a recording that was never the problem, and a
			// fetch failure on a test set WITH eligible dependencies used to
			// produce no warning at all.
			r.warnDependencyAssertionInert(testSetID, useMappingBased, isMappingEnabled, instrumentConsumedFetchErr != nil, false, noEligibleDeps, &depAssertionInertWarned)

			// A mock-set mismatch normally means "re-record", so the response
			// diff is suppressed as noise. With --assert-dependencies the test
			// is about to be marked FAILED instead of demoted to OBSOLETE, so
			// suppressing its diffs would hand the user a red test with no
			// explanation. Knob off (the default) is byte-identical to before.
			// Under the proven switch strict failure is always on, so a test
			// whose mock set diverged is never demoted: its response diff is the
			// explanation of its FAILED verdict and must be printed
			// (assertTestMocks is on under the switch). --strict-failure keeps
			// it FAILED too (resolveTestOutcome), so its diff is printed.
			// Every failed answer's diff is printed: a wrong answer demoted to
			// OBSOLETE is not judged and fails the run (FailureInfo.MappingStale),
			// so what differed is what its user reads before re-recording.
			emitFailureLogs := true

			// This test's misses are read now, once, with its response in, so
			// the verdict can hold a miss. Every result written for this test
			// below attaches this read (attachMisses): a second read would find
			// the agent's channel drained. Under the proven switch a miss fails
			// the test, so the result line, the counters and the retry list all
			// hold it (earlyMissed); with the switch off a miss keeps a test
			// whose mock set diverged from being demoted to OBSOLETE (missed):
			// it got no answer to a call, which is no sign its recording is out
			// of date, and the demotion would turn its failure into a green run.
			read := r.readMockErrorsAt(runTestSetCtx, testCase.Name, respAt)
			missed := dataPlaneMisses(read.calls)
			earlyMissed := 0
			if provenswitch.On() {
				earlyMissed = missed
			} else if r.exactMatchingForSet() && r.exact != nil && !anyConsumedFetchErr {
				earlyMissed = recordedValueMismatchCountForTestCtx(runTestSetCtx, r.exact, testCase.Name, read.calls, totalConsumedMocks.Map(), mockLookup)
			}
			attachMisses := func(res *models.TestResult) {
				r.attachReadMockErrors(read, testSetID, testCase.Name, res)
				if provenswitch.On() || earlyMissed > 0 {
					missCategory(res)
				}
				missedTests = noteMissed(missedTests, testCase.Name, res)
			}
			// Under the proven switch a test keploy's agent lost a call of (or
			// of a test before it) fails, as one with a miss does: read with
			// its misses, before the comparison, so the verdict holds it.
			lostCapture := read.failsOnCaptureLoss()
			// The switch fails this test whatever its answer says when a call
			// of it got no recorded answer, was not captured, or a recorded
			// call of it was not made: a comparison that matches prints no
			// pass line for it.
			failedOnItsOwn := earlyMissed > 0 || lostCapture || (provenswitch.On() && mockSetMismatch && r.assertTestMocks())
			// A matching answer does not pass a test the verdict fails anyway:
			// one the switch fails on its own, or one --assert-dependencies (or
			// a strict mock noise) fails for its diverged mock set with the
			// switch off. Its comparison prints no pass line; it is compared as
			// before.
			noPassLine := failedOnItsOwn || resolveTestOutcome(true, mockSetMismatch, r.config.Test.NoiseStrict(), r.assertTestMocks(), r.strictFailure()).Status != models.TestStatusPassed

			switch testCase.Kind {
			case models.HTTP:
				httpResp, ok := resp.(*models.HTTPResp)
				if !ok {
					r.logger.Error("invalid response type for HTTP test case")
					currentFailures++
					testSetStatus = models.TestSetStatusFailed
					testCaseResult := r.CreateFailedTestResult(noAnswerView(tmplRun, &sent), testSetID, started, errors.New("invalid response type for HTTP test case"))
					attachMisses(testCaseResult)
					recordVerdict(testCase, testCaseResult)
					loopErr = insertNow(testCase.Name, testCaseResult)
					if loopErr != nil {
						utils.LogError(r.logger, loopErr, fmt.Sprintf("failed to insert test case result for type assertion error in %s test case", testCase.Kind))
						break testLoop
					}
					continue
				}
				// The answer's captures first, then the rest of the expected
				// response at the run's values; then compare as written. A
				// variable place the answer does not satisfy fails the test
				// case whatever the comparison says.
				resolved := r.resolveExpected(tmplRun, &tmplCheck, &sent, httpResp, testSetID)
				tmplPass.captured(testCase, resolved.captures)
				captured = reportCaptures(resolved.captures)
				templateFailures = reportFailures(resolved.failures)
				var varFailures []models.TemplateFailure
				var unjudged string
				boundVariables, varFailures, unjudged = r.testVariables(runTestSetCtx, tmplRun, testCase, resolved.captures, opening.vars, &variablesWarned)
				templateFailures = append(templateFailures, varFailures...)
				if unjudged != "" {
					variablesUnjudged = appendOnce(variablesUnjudged, testCase.Name)
					variablesWhy[testCase.Name] = unjudged
					variablesUnchecked = unjudged
				} else {
					// A --retry-passing-test cycle that checked it clears an
					// earlier cycle's unchecked run (its row is the last's).
					variablesUnjudged = slices.DeleteFunc(variablesUnjudged, func(n string) bool { return n == testCase.Name })
					delete(variablesWhy, testCase.Name)
				}
				opts := resolved.opts
				if noPassLine || len(varFailures) > 0 {
					// The test case has failed on its own: no pass line.
					opts = append(opts, httpMatcher.WithoutPassLine())
				}
				if len(templateFailures) > 0 || failedOnItsOwn {
					// The test case has failed on its own: the additive-schema
					// auto-pass (compareHTTPRespForReplay) never passes it, and
					// its comparison rows stay as compared.
					testPass, testResult = r.compareHTTPResp(resolved.expected, httpResp, testSetID, emitFailureLogs, opts...)
				} else {
					testPass, testResult = r.compareHTTPRespForReplay(resolved.expected, httpResp, testSetID, emitFailureLogs, opts...)
				}
				if len(templateFailures) > 0 {
					testPass = false
					markTemplateFailures(testResult)
				}

			case models.GRPC_EXPORT:
				grpcResp, ok := resp.(*models.GrpcResp)
				if !ok {
					r.logger.Error("invalid response type for gRPC test case")
					currentFailures++
					testSetStatus = models.TestSetStatusFailed
					testCaseResult := r.CreateFailedTestResult(noAnswerView(tmplRun, &sent), testSetID, started, errors.New("invalid response type for gRPC test case"))
					attachMisses(testCaseResult)
					recordVerdict(testCase, testCaseResult)
					loopErr = insertNow(testCase.Name, testCaseResult)
					if loopErr != nil {
						utils.LogError(r.logger, loopErr, "failed to insert test case result for type assertion error")
						break testLoop
					}
					continue
				}

				respCopy := *grpcResp
				// The expected response with the run's template values, on a
				// copy: gRPC responses never capture.
				grpcExpected := noAnswerView(tmplRun, &sent)

				// Each use place is asserted on its own, against the answer
				// as it came, whatever the comparison and its noise say. It
				// is read first, so a test case it fails never prints the
				// comparison's pass line.
				templateFailures = reportFailures(r.grpcTemplateFailures(tmplRun, &tmplCheck, &sent, grpcResp, testSetID))
				// The protos never decide the verdict (grpc_proto_view.go).
				testPass, testResult = r.compareGRPCWithSchemas(grpcExpected, &respCopy, testSetID, emitFailureLogs, len(templateFailures) > 0 || noPassLine, len(templateFailures) > 0 || failedOnItsOwn)
				if len(templateFailures) > 0 {
					testPass = false
					markTemplateFailures(testResult)
				}
			}

			tcReqTime, tcRespTime := recordReqResTimestamps(testCase)
			carryAttr.mapConsumed(actualTestMockMappings, testCase.Name, tcReqTime, tcRespTime, consumedMocks)

			// log the consumed mocks during the test run of the test case for test set
			logConsumedMocksDebug(r.logger, "consumed mocks for test case", consumedMocks,
				zap.String("testSetID", testSetID),
				zap.String("testCaseID", testCase.Name),
				zap.Strings("mockNames", mockNames))

			// THE PER-TEST VERDICT, in one call.
			//
			// resolveTestOutcome takes the PRE-PROMOTION response result and
			// returns everything that follows from it: the persisted status,
			// whether the test set goes red, whether the mismatch is recorded
			// for the end-of-run report, and which log line explains it.
			//
			// It is a seam on purpose. The promotions used to be inline
			// `case testPass && <knob>:` arms of a switch inside this
			// 3000-line function, and a reviewer demonstrated that replacing
			// the --assert-dependencies arm with `testPass && false` left the
			// entire five-package suite green — i.e. the knob's only reason to
			// exist was unguarded. Every arm is now a table row in
			// TestResolveTestOutcome.
			//
			// The three knobs it weighs:
			//   - SchemaNoiseStrict: an expected mock was REJECTED because a
			//     non-noise request-body field drifted.
			//   - AssertDependencies: an expected per-test mock was not
			//     observed during this test's window, i.e. the app stopped
			//     making an outgoing call the recording says it makes. The
			//     response can still match — a deterministic dependency, a
			//     cached value, a swallowed error — so the response check
			//     alone cannot catch it, and today such a test passes. (One
			//     whose response failed too is demoted to OBSOLETE, which
			//     leaves it and its set not judged: false-pass row 0 of
			//     keploy-consumer-design-v2.md §5, closed.)
			//     DEFAULT OFF: every existing suite with a drifting mock pool
			//     would flip red on upgrade otherwise. The DepResult rows are
			//     written and rendered either way, so with the knob off the
			//     missing dependency is still visible in the report / JUnit /
			//     --format json — only the verdict differs.
			//   - StrictFailure: the pre-existing veto of the OBSOLETE
			//     demotion for a response-failing test.
			outcome := resolveTestOutcome(testPass, mockSetMismatch, r.config.Test.NoiseStrict(), r.assertTestMocks(), r.strictFailure())
			if mockSetMismatch {
				leftRecordedUnconsumed = appendOnce(leftRecordedUnconsumed, testCase.Name)
				if !testPass {
					obsoleteShaped = appendOnce(obsoleteShaped, testCase.Name)
				}
			}
			// A template failure is never demoted to OBSOLETE.
			outcome = keepTemplateFailure(outcome, len(templateFailures) > 0)
			// Under the proven switch a call of this test that got no recorded
			// answer fails it (earlyMissed, read before the comparison).
			if earlyMissed > 0 {
				outcome = failOnMisses(outcome)
				msg := "calls this test made got no recorded answer; failing testcase; the report lists each under unmatched_calls"
				if provenswitch.On() {
					msg = "calls this test made got no recorded answer; failing testcase (KEPLOY_PROVEN=1); the report lists each under unmatched_calls"
				}
				r.logger.Error(msg,
					zap.String("testcase", testCase.Name),
					zap.String("testset", testSetID),
					zap.Int("unmatchedCalls", earlyMissed))
			} else if missed > 0 && outcome.Status == models.TestStatusObsolete {
				outcome = failOnMisses(outcome)
				r.logger.Error(formatVetoedFailureMessage(testCase, resp, read.calls),
					zap.String("testcase", testCase.Name),
					zap.String("testset", testSetID),
					zap.String("kept_failed_by", vetoUnmatchedCallSwitchOff),
					zap.Int("unmatchedCalls", missed))
			}
			// A test that lost a call fails in this cycle, as one with a miss
			// does, so the result line, the counters and the retry list hold
			// it: a --retry-passing-test cycle runs only the tests that
			// passed, and one that ran it again and lost nothing passed it.
			// Said whatever else failed it, as a miss is: a lost call may be
			// why its answer is wrong.
			if lostCapture {
				outcome = failOnCaptureLoss(outcome)
				r.logger.Error("keploy's agent could not capture every call while this test or a test before it ran; failing testcase (KEPLOY_PROVEN=1); the report says what under capture_incomplete",
					zap.String("testcase", testCase.Name),
					zap.String("testset", testSetID))
			}
			switch outcome.Log {
			case mismatchLogSchemaNoiseReject:
				r.logger.Error("strict schema-noise: expected mock was rejected (non-noise request-body drift); failing testcase even though the response matched",
					zap.String("testcase", testCase.Name),
					zap.String("testset", testSetID),
					zap.Strings("expectedMocks", filteredExpectedNames),
					zap.Strings("actualMocks", filteredMockNames))
			case mismatchLogDependencyReject:
				if provenswitch.On() {
					// The switch rejects it, whatever the flags say.
					r.logger.Error("a recorded call of this test was not made during its window; failing testcase even though the response matched",
						zap.String("testcase", testCase.Name),
						zap.String("testset", testSetID),
						zap.String("reason", vetoFlagName(true, false)),
						zap.Strings("expectedMocks", filteredExpectedNames),
						zap.Strings("actualMocks", filteredMockNames))
					break
				}
				r.logger.Error("assert-dependencies: an expected per-test dependency was not observed during this test's window; failing testcase even though the response matched",
					zap.String("testcase", testCase.Name),
					zap.String("testset", testSetID),
					zap.Strings("expectedMocks", filteredExpectedNames),
					zap.Strings("actualMocks", filteredMockNames))
			case mismatchLogIgnoredResponseMatched:
				r.logger.Debug("mock mapping mismatch ignored because testcase passed",
					zap.String("testcase", testCase.Name),
					zap.String("testset", testSetID),
					zap.Strings("expectedMocks", filteredExpectedNames),
					zap.Strings("actualMocks", filteredMockNames))
			case mismatchLogVetoedFailure:
				r.logger.Error(formatVetoedFailureMessage(testCase, resp, read.calls),
					zap.String("testcase", testCase.Name),
					zap.String("testset", testSetID),
					zap.String("kept_failed_by", outcome.VetoFlags),
					zap.Strings("expectedMocks", filteredExpectedNames),
					zap.Strings("actualMocks", filteredMockNames))
			case mismatchLogObsolete:
				r.logger.Error("mock mapping mismatch detected; marking testcase as obsolete. Re-record the test case, or, if its mapping is stale, remap it with --disable-mapping --update-test-mapping (which serves it its recorded window); --update-test-mapping alone keeps its recorded mapping, as it updates only a passing test's",
					zap.String("testcase", testCase.Name),
					zap.String("testset", testSetID),
					zap.Strings("expectedMocks", filteredExpectedNames),
					zap.Strings("actualMocks", filteredMockNames))
			case mismatchLogNone:
			}
			if outcome.RecordMismatch {
				r.mockMismatchFailures.AddFailure(testSetID, testCase.Name, filteredExpectedNames, filteredMockNames)
			}
			// Fold the promotions back into testPass so the "result" line and
			// every later reader see the resolved verdict, exactly as they did
			// when the flips were inline.
			testPass = outcome.Status == models.TestStatusPassed

			if !testPass {
				r.logger.Info("result", zap.String("testcase id", models.HighlightFailingString(testCase.Name)), zap.String("testset id", models.HighlightFailingString(testSetID)), zap.String("passed", models.HighlightFailingString(testPass)))
			} else {
				r.logger.Info("result", zap.String("testcase id", models.HighlightPassingString(testCase.Name)), zap.String("testset id", models.HighlightPassingString(testSetID)), zap.String("passed", models.HighlightPassingString(testPass)))
			}
			testStatus = outcome.Status
			switch testStatus {
			case models.TestStatusPassed:
				currentSuccess++
				nextTestsToRun = append(nextTestsToRun, testCase)
				for _, m := range consumedMocks {
					passingTotalConsumedMocks[m.Name] = m
				}
			case models.TestStatusObsolete:
				currentObsolete++
			default:
				currentFailures++
			}
			carryAttr.keepWhateverTheVerdict(passingTotalConsumedMocks, testCase.Name, consumedMocks)
			if outcome.FailsTestSet {
				testSetStatus = models.TestSetStatusFailed
			}

			if testResult != nil {
				var testCaseResult *models.TestResult

				switch testCase.Kind {
				case models.HTTP:
					httpResp := resp.(*models.HTTPResp)

					testCaseResult = &models.TestResult{
						Kind:       models.HTTP,
						Name:       testSetID,
						Status:     testStatus,
						Started:    started.Unix(),
						Completed:  time.Now().UTC().Unix(),
						TestCaseID: testCase.Name,
						// The request as it was sent: each placeholder at
						// the value it carried.
						Req: models.HTTPReq{
							Method:        sent.HTTPReq.Method,
							ProtoMajor:    sent.HTTPReq.ProtoMajor,
							ProtoMinor:    sent.HTTPReq.ProtoMinor,
							URL:           sent.HTTPReq.URL,
							URLParams:     sent.HTTPReq.URLParams,
							Header:        sent.HTTPReq.Header,
							Body:          sent.HTTPReq.Body,
							BodyRaw:       sent.HTTPReq.BodyRaw,
							BodyUndecoded: sent.HTTPReq.BodyUndecoded,
							Binary:        sent.HTTPReq.Binary,
							Form:          sent.HTTPReq.Form,
							Timestamp:     sent.HTTPReq.Timestamp,

							HeaderLineLengths: sent.HTTPReq.HeaderLineLengths,
							RawFormBody:       sent.HTTPReq.RawFormBody,
						},
						Res:          *httpResp,
						TestCasePath: filepath.Join(r.config.Path, testSetID),
						MockPath:     filepath.Join(r.config.Path, testSetID, "mocks.yaml"),
						Noise:        testCase.Noise,
						Result:       *testResult,
						TimeTaken:    time.Since(started).String(),
						Captured:     captured,
						Variables:    boundVariables,

						TemplateFailures: templateFailures,
					}
					if sent.ExpectedRewrite != nil {
						testCaseResult.Rewritten = sent.ExpectedRewrite.Places
					}
				case models.GRPC_EXPORT:
					grpcResp := resp.(*models.GrpcResp)

					testCaseResult = &models.TestResult{
						Kind:         models.GRPC_EXPORT,
						Name:         testSetID,
						Status:       testStatus,
						Started:      started.Unix(),
						Completed:    time.Now().UTC().Unix(),
						TestCaseID:   testCase.Name,
						GrpcReq:      sent.GrpcReq,
						GrpcRes:      *grpcResp,
						TestCasePath: filepath.Join(r.config.Path, testSetID),
						MockPath:     filepath.Join(r.config.Path, testSetID, "mocks.yaml"),
						Noise:        testCase.Noise,
						Result:       *testResult,
						TimeTaken:    time.Since(started).String(),

						TemplateFailures: templateFailures,
					}
				}

				if testCaseResult != nil {
					if testStatus == models.TestStatusFailed && testResult.FailureInfo.Risk != models.None {
						testCaseResult.FailureInfo.Risk = testResult.FailureInfo.Risk
						testCaseResult.FailureInfo.Category = testResult.FailureInfo.Category
						testCaseResult.FailureInfo.Assessment = testResult.FailureInfo.Assessment
					}
					// Per-test consumed-mock fetch + failure-diagnostic population.
					// Two distinct outputs are computed from the per-test
					// consumed-mock list below:
					//   (a) MatchedCalls / UnmatchedCalls on FailureInfo —
					//       populated only on failed/obsolete tests
					//       (UnmatchedCalls is independent of the consumed
					//       set; MatchedCalls gates on perTestConsumedKnown).
					//   (b) TestResult.MockMismatches — populated on EVERY
					//       test (pass or fail) when consumed data is known.
					//
					// In non-instrument mode (k8s-proxy / remote agent) the
					// loop-scoped `consumedMocks` is only refreshed inside the
					// `if r.instrument` branch after simulation — for non-
					// instrument it stays at whatever the initial setup set,
					// which is stale for every test except the first. Fetch
					// the per-test consumed-mock set into a PER-TEST LOCAL
					// (perTestConsumed) rather than overwriting consumedMocks,
					// so the value doesn't leak into the next iteration's
					// upsertActualTestMockMapping / mockNames computations.
					// One fetch services both outputs (a) and (b).
					//
					// On fetch error we set perTestConsumedKnown=false and
					// skip both MatchedCalls population AND MockMismatches
					// for this test (rather than falling back to the stale
					// loop-scoped consumedMocks, which would emit misleading
					// data attributed to the wrong test case).
					// perTestConsumedKnown tracks whether consumed-mock data for
					// THIS test is reliable. Instrument mode: only when the
					// per-test fetch upstream (in the `if r.instrument` branch
					// after simulation) succeeded — a failed instrument fetch
					// leaves consumedMocks at stale/partial state, same as
					// non-instrument's stale loop-scope problem. Non-instrument
					// mode: only when this block's per-test fetch succeeds.
					// MatchedCalls / MockMismatches gate on this signal so
					// stale data isn't attributed to the wrong test case.
					// A base path has no fetch to make: it mocks nothing, so
					// there is no consumed mock to know of.
					perTestConsumed := consumedMocks
					perTestConsumedKnown := r.instrument && instrumentConsumedFetchErr == nil
					if !r.instrument && !r.noAgent {
						if fetched, fetchErr := r.hookImpl.GetConsumedMocks(runTestSetCtx); fetchErr == nil {
							perTestUncertainRaw = fetched
							perTestConsumed = stripNoticeOnlyMocks(fetched)
							perTestConsumedKnown = true
							notePIIMaskedConsumed(perTestConsumed)
						} else {
							// Mirror the instrument-mode skip: leaves
							// perTestConsumedKnown false so downstream skips
							// MatchedCalls AND MockMismatches (any consumed-
							// mock-derived field) rather than attribute stale
							// data. UnmatchedCalls is unaffected — independent
							// sources (mockMismatchFailures channel + GetMock-
							// Errors) still populate for failed/obsolete tests.
							r.logger.Debug("non-instrument GetConsumedMocks failed; skipping all consumed-mock-derived fields (MatchedCalls + MockMismatches) for this test",
								zap.String("testSetID", testSetID),
								zap.String("testCaseID", testCase.Name),
								zap.Error(fetchErr))
						}
					}
					if testStatus == models.TestStatusFailed || testStatus == models.TestStatusObsolete {
						// MatchedCalls is built from perTestConsumed and is
						// only meaningful when that data is known for THIS
						// test. Skip if not — stale data would attribute the
						// previous test's matched mocks to this one.
						if perTestConsumedKnown {
							for _, m := range perTestConsumed {
								if m.Kind != models.DNS {
									info := mockLookup[m.Name]
									protocol := info.protocol
									if protocol == "" {
										protocol = string(m.Kind)
									}
									testCaseResult.FailureInfo.MatchedCalls = append(testCaseResult.FailureInfo.MatchedCalls, models.MatchedCall{
										MockName: m.Name,
										Protocol: protocol,
										Summary:  info.summaryOf(),
									})
								}
							}
						}
					}
					// UnmatchedCalls is finalized for EVERY test, not just
					// failed/obsolete ones: (1) a miss during an otherwise-passing
					// test must still surface; (2) the per-test capture window
					// opened by openTestErrorCapture must be drained-and-closed
					// each iteration so a miss can't carry over to the next test.
					// attachMockErrors (GetMockErrors -> result + summary store) is
					// the single source of unmatched outgoing calls across all
					// transports — native and k8s alike reach the agent over HTTP,
					// so the agent's error channel is consumed only inside the
					// agent's own drain goroutine, never by the replayer.
					if testMocksUnread {
						// No verdict: its row says so, before any hook reads it.
						testCaseResult.FailureInfo.TestMocksUnread = true
					}
					if variablesUnchecked != "" {
						// No verdict either: what it captured was not checked.
						testCaseResult.FailureInfo.VariablesUnchecked = variablesUnchecked
					}
					if heldOpen != "" {
						// No verdict: the app kept its stream open past the
						// recording.
						testCaseResult.FailureInfo.StreamHeldOpen = heldOpen
					}
					attachMisses(testCaseResult)
					// Build the {expected, actual} mock set for THIS test case.
					// See buildExpectedMockInfos / buildActualMockInfos at the
					// bottom of this file for DNS-filter + perTestConsumed-known
					// semantics. Both extracted as helpers for unit testability.
					// Startup, background, and worker-scoped mock names
					// (backgroundExcluded) are dropped from BOTH sides, matching
					// the runner path (checkMockMismatches) and the existing DNS
					// carve-out. They belong to the test SET, so neither their
					// presence nor their absence in one test is a mismatch: a step
					// that re-handshakes or hits a background worker mock would
					// otherwise report an unexpected consumption, and one that did
					// not would report a phantom missing expectation for any name
					// that appears in both sections. Report-only — MockMismatches
					// does not drive the pass/fail or obsolescence verdict.
					expectedMockInfos := dropStartupMockInfos(buildExpectedMockInfos(allExpectedMocks, mockKindByName, undeliveredMockNames), backgroundExcluded)
					actualMockInfos := dropStartupMockInfos(buildActualMockInfos(perTestConsumed, perTestConsumedKnown), backgroundExcluded)

					// FIRST WRITER of models.Result.DepResult
					// (keploy-consumer-design-v2.md §2, §7 slice 4). Written
					// for EVERY test that reaches here — passed, failed or
					// obsolete — so a missing dependency is visible in the
					// report, JUnit and --format json regardless of the
					// verdict.
					//
					// Gated on the SAME depAssertionValid predicate as
					// mockSetMismatch: the rows are only a valid per-test
					// assertion when the per-test mock mapping was actually
					// ARMED on the agent, which is instrument mode only. Under
					// that predicate perTestConsumed == consumedMocks and
					// perTestConsumedKnown is implied, so the rows and the
					// verdict signal are computed from identical inputs.
					//
					// The dependencies that WERE observed collapse into a
					// plain count (Result.DepsConsumed) in every mode:
					// persistence is decoupled from the verdict knob on
					// purpose, so turning the CI gate on cannot multiply the
					// size of every report it writes. Result.DepsChecked is
					// written unconditionally under the predicate, which is
					// what makes "the assertion ran and found nothing"
					// expressible on disk and distinguishable from "the
					// assertion never ran" — for two short keys instead of the
					// ~224-byte aggregate row an earlier revision persisted per
					// test, on every report, to encode the same one bit.
					//
					// Rebuilt on every RetryPassing cycle: the last cycle's
					// rows land in finalTestCaseResults, overwriting earlier
					// ones, so no stale row survives a mock rewind.
					//
					// This is a read-only projection of bookkeeping the replay
					// loop already computes — no new capture path, and mock
					// matching / serving is untouched.
					depAssert := buildDepResults(expectedMocks, perTestConsumed, depAssertionValid && perTestConsumedKnown, reusableMockNames, mockKindByName, mockLookup)
					_, depLevel := attachDepResults(testCaseResult, testStatus, depAssert, r.assertTestMocks())
					recordUnexercised(depMissingTests, testCase.Name, testStatus, depLevel)
					recordUnexercisedMocks(r.unexercisedMocksByTest, testCase.Name, depAssert.Missing, depLevel)
					if !r.assertTestMocks() && testStatus == models.TestStatusPassed && perTestConsumedKnown {
						var unmadeMissing []models.UnconsumedMock
						if depAssert.Checked {
							unmadeMissing = depAssert.Missing
						} else if !useMappingBased && len(recordedWindowExpected[testCase.Name]) > 0 {
							unmadeMissing = unmadeFromWindowExpected(recordedWindowExpected[testCase.Name], perTestConsumed, reusableMockNames, mockKindByName, mockLookup)
						}
						unmadeRows := buildUnmadeOutgoingCallRows(testSetID, testCase.Name, unmadeMissing, mockLookup)
						r.mockMismatchFailures.SetUnmadeOutgoingCalls(testSetID, testCase.Name, unmadeRows)
						if len(unmadeRows) > 0 && depAssert.Checked {
							// The test's unmade row is its one report: what else it left
							// unexercised that no test drives (Kafka group coordination
							// recorded in its window by timing) folds with that row
							// instead of adding the set-level WARN for the same test.
							recordUnexercisedMocks(r.unexercisedMocksByTest, testCase.Name, filterTestDrivenUnconsumed(depAssert.Missing, mockLookup), depLevel)
						}
					} else {
						r.mockMismatchFailures.SetUnmadeOutgoingCalls(testSetID, testCase.Name, nil)
					}
					switch depLevel {
					case depLogError:
						r.logger.Error("dependency assertion failed: an expected dependency was not observed during this test's window",
							zap.String("testcase", testCase.Name),
							zap.String("testset", testSetID),
							zap.Strings("missingDependencies", depAssert.LogNames))
					case depLogDebug:
						// Per-test Debug only: an expected-but-unobserved mock
						// is the routine condition the OBSOLETE demotion exists
						// to tolerate, so a Warn here would add hundreds of new
						// lines per run to any suite with a drifting mock pool.
						// The test-set summary below carries the signal instead.
						r.logger.Debug("expected dependencies were not observed during this test's window (reported only; set test.assertDependencies / --assert-dependencies to fail on this)",
							zap.String("testcase", testCase.Name),
							zap.String("testset", testSetID),
							zap.Strings("missingDependencies", depAssert.LogNames))
					case depLogNone:
					}

					// TestResult.MockMismatches: populated for tests going
					// through this (non-streaming) replay path — regardless of
					// pass/fail or obsolescence — whenever what the test
					// consumed is known (mockMismatchesFor). The deferred
					// streaming-test path (Phase 2 stream replay) does NOT
					// populate this field today.
					testCaseResult.MockMismatches = mockMismatchesFor(perTestConsumedKnown, expectedMockInfos, actualMockInfos)
					if excused := r.drainExcusedAbsentHeaderNamesForTest(runTestSetCtx, testSetID, testCase.Name, opening); len(excused) > 0 {
						testCaseResult.ExcusedAbsentHeaderNames = excused
					}
					if perTestConsumedKnown && r.exact == nil {
						uncertainSrc := perTestUncertainRaw
						if len(uncertainSrc) == 0 {
							uncertainSrc = perTestConsumed
						}
						if uncertain, uCount := collectUncertainAnswersFromConsumedForTest(testCase.Name, uncertainSrc); uCount > 0 {
							testCaseResult.UncertainAnswers = uncertain
							testCaseResult.UncertainAnswerCount = uCount
							uncertainCountByTest[testCase.Name] = uCount
						} else {
							delete(uncertainCountByTest, testCase.Name)
						}
					}

					// Existing FailureInfo.MockMismatch semantics preserved:
					// only set when the test became OBSOLETE due to a real
					// mock-pool divergence. Downstream code that branches on
					// "is this an obsolete-mismatch?" keeps working.
					if mockSetMismatch && testStatus == models.TestStatusObsolete {
						testCaseResult.FailureInfo.MockMismatch = &models.MockMismatchInfo{
							ExpectedMocks: expectedMockInfos,
							ActualMocks:   actualMockInfos,
						}
					}
					// A wrong answer demoted to OBSOLETE has no verdict
					// (FailureInfo.MappingStale), and its set has none.
					if testStatus == models.TestStatusObsolete {
						testCaseResult.FailureInfo.MappingStale = mappingStaleReason
					}
					if useResultStager {
						if stageErr := resultStager.StageJudgedTestCaseResult(runTestSetCtx, testRunID, testSetID, testCaseResult); stageErr != nil {
							utils.LogError(r.logger, stageErr, "failed to stage final test case result")
							internalFailure = fmt.Errorf("failed to stage final test case result: %w", stageErr)
							testSetStatus = models.TestSetStatusInternalErr
						} else {
							r.inProcess.keepStaged(testRunID, testSetID, testCaseResult)
						}
					} else {
						finalTestCaseResults.put(testCase.Name, testCaseResult)
					}
					recordVerdict(testCase, testCaseResult)
				} else {
					utils.LogError(r.logger, nil, "test case result is nil")
					// Finalize the capture window and persist a failed result so a
					// miss during this test attaches here instead of leaking into a
					// later test (or vanishing) when we bail out on this internal error.
					failedResult := r.CreateFailedTestResult(testCase, testSetID, started, errors.New("internal error: test case result is nil"))
					attachMisses(failedResult)
					recordVerdict(testCase, failedResult)
					if insErr := insertNow(testCase.Name, failedResult); insErr != nil {
						utils.LogError(r.logger, insErr, "failed to insert failed test case result for nil test case result")
					}
					// Outcome was already counted at lines ~1850-1864; don't double-count here.
					break
				}
			} else {
				utils.LogError(r.logger, nil, "test result is nil")
				// Matcher returned no result (e.g. a comparison path returning
				// (false, nil)). Same as above: finalize the window + persist a
				// failed result so the miss surfaces and can't carry forward.
				failedResult := r.CreateFailedTestResult(testCase, testSetID, started, errors.New("internal error: comparison returned no result"))
				attachMisses(failedResult)
				recordVerdict(testCase, failedResult)
				if insErr := insertNow(testCase.Name, failedResult); insErr != nil {
					utils.LogError(r.logger, insErr, "failed to insert failed test case result for nil comparison result")
				}
				// Outcome was already counted at lines ~1850-1864; don't double-count here.
				break
			}

			// We need to sleep for a second to avoid mismatching of mocks during keploy testing via test-bench
			if r.config.EnableTesting {
				r.logger.Debug("sleeping for a second to avoid mismatching of mocks during keploy testing via test-bench")
				time.Sleep(time.Second)
			}
		}
		tmplPass.finish()
		// Every test this cycle meant to run must have produced a verdict. Short
		// of that, the loop broke out early — a failed result insert, an abort
		// signal, or the agent refusing the per-test filter params because it
		// was replaced mid-set (#4614) — and the tests it never reached are
		// simply absent from the report.
		if cycleIncomplete(currentSuccess, currentFailures, currentObsolete, currentSkipped, len(testsToRun)) {
			stoppedEarly = true
		} else if loopErr == nil && !exitLoop {
			// The cycle took up every test case it meant to: the run has
			// passed the set's test cases the main loop holds, those it
			// skipped after the last one it ran among them, or every test
			// case when no streaming pass follows. A retry cycle's end
			// tells the agent nothing more.
			r.passExactRun(runTestSetCtx, r.exact, len(streamingTests) > 0)
		}
		failure += currentFailures
		success = currentSuccess
		obsolete += currentObsolete
		// The passing tests run again only after a cycle a test failed in,
		// and not once a loss has tainted the set (proven switch): a test
		// this cycle ran clean, before the loss, would be charged the loss in
		// the next one, and that row would be its verdict.
		if currentFailures == 0 || replay == 2 || r.captureTaintsTheSet() {
			success = currentSuccess
			for k, v := range currentPassingMocks {
				passingTotalConsumedMocks[k] = v
			}
			break
		}

		// Otherwise, set up the passing tests to run again in the next replay cycle
		testsToRun = nextTestsToRun
		r.logger.Info("Retrying passing test cases to validate mock consistency", zap.Int("replay", replay+1), zap.Int("remaining_tests", len(testsToRun)))
	}
	if useResultStager {
		insertStart := time.Now()
		var err error
		if orderedStager, ok := resultStager.(TestCaseResultOrderedStager); ok {
			err = orderedStager.FlushStagedTestCaseResultsInOrder(runTestSetCtx, testRunID, testSetID, runOrder.place)
		} else {
			err = resultStager.FlushStagedTestCaseResults(runTestSetCtx, testRunID, testSetID)
		}
		if time.Since(insertStart) > 50*time.Millisecond {
			r.logger.Debug("Slow FlushStagedTestCaseResults", zap.Duration("duration", time.Since(insertStart)))
		}
		if err != nil {
			utils.LogError(r.logger, err, "failed to flush final test case results")
			internalFailure = fmt.Errorf("failed to flush final test case results: %w", err)
			testSetStatus = models.TestSetStatusInternalErr
		} else {
			r.inProcess.flushStaged(testRunID, testSetID)
		}
	} else {
		finalRows := finalTestCaseResults.inRunOrder()
		runOrder.sortPtrs(finalRows)
		for _, tcResult := range finalRows {
			insertStart := time.Now()
			err := r.insertTestCaseResult(runTestSetCtx, testRunID, testSetID, tcResult)
			if time.Since(insertStart) > 50*time.Millisecond {
				r.logger.Debug("Slow InsertTestCaseResult", zap.Duration("duration", time.Since(insertStart)))
			}
			if err != nil {
				utils.LogError(r.logger, err, "failed to insert final test case result")
				internalFailure = fmt.Errorf("failed to insert final test case result: %w", err)
				testSetStatus = models.TestSetStatusInternalErr
			}
		}
	}

	if loopErr != nil {
		runTestSetCtxCancel()
	}

	// ====== Phase 2: Execute deferred streaming tests sequentially ======
	// Only run Phase 2 if Phase 1 completed without fatal errors and there are deferred tests.
	if loopErr == nil && !exitLoop && len(streamingTests) > 0 {
		r.logger.Info("Now executing streaming tests",
			zap.String("testset", testSetID),
			zap.Int("count", len(streamingTests)))

		// The streaming half of the inert-knob warning, sharing Phase 1's
		// latch so a test set still emits at most ONE of these however many
		// streaming tests it deferred.
		//
		// This pass never calls resolveTestOutcome, and with the proven switch
		// off it writes no DepResult (see the NOTE further down), so
		// --assert-dependencies cannot promote anything here. (Under the
		// switch it judges its tests on their test mocks itself.) Without this call a CI run that points the flag at a
		// set of streaming tests exits 0 for an assertion that never
		// executed — the flag would be silently inert, which is exactly the
		// failure mode the flag exists to remove. deferredStreaming is true
		// unconditionally: reaching this block means len(streamingTests) > 0.
		// noEligibleDeps is false here and must stay false: this pass has no
		// per-test filtered expectation list to compute it from, and the
		// deferral is the accurate thing to say about these test cases.
		// consumedFetchFailed is false for the same reason — this pass fetches
		// no per-test consumed set, so it has no fetch outcome to report.
		r.warnDependencyAssertionInert(testSetID, useMappingBased, isMappingEnabled, false, true, false, &depAssertionInertWarned)

		// Record's full round learns in recorded order only. A streaming
		// test case recorded before a test case that ran ahead of it runs
		// out of that order here: a late call of the later-recorded test
		// read in its window would be paired with its own recording, which
		// that call was recorded after, and its drift learned. The pass so
		// ends the learn step as a retry cycle does (endFirstCycleLearning),
		// after what the application consumed since the set's last other
		// test case is read, and what the set keeps is what was learned
		// before it (firstCycleLearned). Its streaming test cases are
		// judged with as much of that learning on the recordings as the
		// replay keeps (serveFirstCycleLearned), and learn nothing; one
		// that needs drift learned fails. A set that ran retry cycles
		// ended its learn step, and was served that learning, before them.
		if r.learning() && firstCycleLearned == nil && streamingOutOfOrder {
			gap, err := r.endFirstCycleLearning(runTestSetCtx, r.exact, streamingTests[0].testCase.Name)
			if err != nil {
				if errors.Is(err, models.ErrExactServingAgentReplaced) {
					utils.LogError(r.logger, err, "agent was replaced mid-set by an older agent without exact serving; stopping streaming test set as not judged")
					r.markNotJudged(testSetID)
					midSetReplacedErr = err
					internalFailure = err
					testSetStatus = models.TestSetStatusInternalErr
					exitLoop = true
				} else {
					r.logger.Warn("keploy could not read what the application consumed after the test set's last test case, before its streaming test cases: what the learn step learned there is not kept, and the next keploy test may not find it on the recordings",
						zap.String("testSetID", testSetID), zap.Error(err),
						zap.String("next_step", "run keploy record again"))
				}
			}
			r.exact.noteUncertainAnswersNamed(gap)
			gap = stripNoticeOnlyMocks(gap)
			for _, m := range gap {
				totalConsumedMocks.Set(m)
			}
			notePIIMaskedConsumed(gap)
			r.exact.notePIIMaskedRelaxedNamed(gap)
			firstCycleLearned = make(map[string]models.MockState, len(allConsumedAcrossCycles)+totalConsumedMocks.Len())
			for k, v := range allConsumedAcrossCycles {
				firstCycleLearned[k] = v
			}
			for k, v := range totalConsumedMocks.Map() {
				firstCycleLearned[k] = v
			}
			r.logger.Info("keploy runs the test set's streaming test cases after its others, out of the order they were recorded in, without the learn step: they are judged with what the others learned on the recordings, and learn nothing; a streaming test case that needs a varying field learned fails",
				zap.String("testSetID", testSetID),
				zap.String("next_step", "record each streaming test case after the set's other test cases, or in a test set of its own, to have its varying fields learned"))
			// The pass is served the recordings with what the others
			// learned on them, as much as the replay keeps (keptLearning),
			// as a set's retry cycles are: with the learn step ended the
			// agent hands its staged recordings out as staged, so without
			// it a streaming test case would be judged with nothing learned.
			if !exitLoop {
				if err := r.serveFirstCycleLearned(runTestSetCtx, r.exact, streamingTests[0].testCase.Name, r.keptLearning(firstCycleLearned, consumers)); err != nil {
					if errors.Is(err, models.ErrExactServingAgentReplaced) {
						utils.LogError(r.logger, err, "agent was replaced mid-set by an older agent without exact serving; stopping streaming test set as not judged")
						r.markNotJudged(testSetID)
						midSetReplacedErr = err
						internalFailure = err
						testSetStatus = models.TestSetStatusInternalErr
						exitLoop = true
					} else {
						r.logger.Warn("keploy could not serve the test set's streaming test cases what its other test cases learned (the error names what the keploy agent cannot do): they are judged without that learning, so one that would pass only through drift the others learned may fail, and keeps that failure",
							zap.String("testSetID", testSetID), zap.Error(err),
							zap.String("next_step", "run keploy record again, or record each streaming test case after the set's other test cases"))
					}
				}
			}
		}

		for i, deferred := range streamingTests {
			tc := deferred.testCase

			// The last deferred streaming test case the pass sends
			// (lastStream) is the run's last test case, of the last set
			// that runs: finalization triggers here, not in Phase 1.
			if tc == lastStream {
				r.isLastTestCase = true
				tc.IsLast = true
			}

			// Check for exit signals before each streaming test
			select {
			case <-exitLoopChan:
				testSetStatus = watchEnded(testSetStatus)
				exitLoop = true
			default:
			}
			if status, ended := endedPartWay(); ended {
				testSetStatus, exitLoop = status, true
			}
			if status, ended := runEnded(testSetStatus); ended {
				testSetStatus, exitLoop = status, true
			}
			if exitLoop {
				break
			}

			// Exact serving: as the main loop names its test case's calls in
			// flight (the pass's first, or after one that did not open).
			if len(refusedTests[tc.Name]) == 0 {
				r.serveExactAhead(runTestSetCtx, r.exact, tc.Name)
			}

			// Run pre-test mutation before computing the mock window so that
			// any timestamp fields decrypted by the mutator feed into the filter.
			// Streaming Phase 2 has no retry loop so the replay==0 guard used
			// in Phase 1 is not needed here — each tc is executed exactly once.
			if mutator, ok := r.hookImpl.(TestCaseMutator); ok {
				if err := mutator.BeforeTestCaseRun(runTestSetCtx, tc, testSetID); err != nil {
					if refusal := testCaseRefusal(runTestSetCtx, err); refusal != nil {
						failure++
						testSetStatus = models.TestSetStatusFailed
						if loopErr = r.failHookRefusedTest(runTestSetCtx, testRunID, testSetID, tc, refusal); loopErr != nil {
							break
						}
						continue
					}
					r.sayBeforeTestCaseRunFailed(err, tc)
				}
			}

			// The base path goes in a streaming test's URL here: Phase 1, which
			// puts it in every other test's, defers these before that point.
			if err := r.applyBasePath(ctx, tc); err != nil {
				failure++
				testSetStatus = models.TestSetStatusFailed
				if loopErr = r.failUnsentTest(runTestSetCtx, testRunID, testSetID, tc, err); loopErr != nil {
					break
				}
				continue
			}
			// A placeholder refused when the set loaded (a streamed response
			// never captures): the test case fails with the reason, unsent.
			if why := refusedTests[tc.Name]; len(why) > 0 {
				failure++
				testSetStatus = models.TestSetStatusFailed
				if loopErr = r.failRefusedTest(runTestSetCtx, testRunID, testSetID, tc, why); loopErr != nil {
					break
				}
				continue
			}

			// Mock Window: Calculate the effective mock filter window for streaming
			// using the request timestamp to the response timestamp plus a timeout buffer.
			streamReqTime, streamRespTime := effectiveStreamMockWindow(tc, r.config.Test.APITimeout)
			// Merge startup names at the SEND site, not where expectedMocks was
			// built: the same slice is reused below for isMockSubsetWithConfig,
			// and only the agent's loader needs the wider list.
			//
			// The hazard of widening it at the build site is a FALSE PASS, not a
			// false mismatch. isMockSubsetWithConfig iterates CONSUMED and flags
			// anything absent from the expected set, so a larger expected set can
			// only ever report fewer mismatches. A per-test-lifetime mock that
			// happened to be consumed at boot lands in `startup:`, and adding it
			// to expected would have that unexpected consumption tolerated — a
			// test that should go OBSOLETE would pass instead.
			streamExpected := models.MergeStartupMockNames(expectedTestMockMappings[tc.Name], startupMockNames)
			// Open the per-test capture window before simulation, and before the
			// agent's mock window moves to this test (see the non-streaming
			// path). Unlike the non-streaming path we must NOT finalize it right
			// after SimulateRequest (which returns at response headers) —
			// outgoing mock calls keep happening while CompareHTTPStream consumes
			// the stream body below. Every exit path therefore calls
			// attachMockErrors only AFTER stream consumption has finished.
			// What the filter that opens the test case carries, read before
			// its capture window opens: the agent's learn step awaits the
			// request from then on.
			opening := r.openingOf(tmplRun, testSetID, tc)
			// Exact serving: a test case begins only over the pool, never
			// over the last test case's own view (poolBeforeBegin). Its
			// capture window opens next, where the agent's learn tracker
			// begins it (openTestErrorCapture). When the agent takes no
			// pool call, or opens no window, the set stops here, before the
			// test case's view is asked for, never a pass, and keploy says
			// so at once (logStoppedBeforeTest). The set's end gives the
			// set its verdict (notBegun): not judged when the status is
			// keploy's own failure, else the status of what failed the call.
			beginErr := r.poolBeforeBegin(runTestSetCtx, r.exact, tc.Name)
			if beginErr == nil {
				beginErr = r.openTestErrorCapture(runTestSetCtx, r.exact, &captureOpened, tc.Name)
			}
			if beginErr != nil {
				exitLoop = true
				// A run stopped under the call (the user's stop, the app
				// watcher's cancel) is not keploy's failure: the set's end
				// gives it the status of whoever stopped it.
				if runTestSetCtx.Err() != nil {
					break
				}
				r.logStoppedBeforeTest(testSetID, beginErr)
				notBegun = beginErr
				if resolvedStatus, ok := resolveTestSetStatus(cmdType, testSetStatus, getErrStatus(), beginErr); ok {
					testSetStatus = resolvedStatus
				} else {
					testSetStatus = models.TestSetStatusInternalErr
				}
				break
			}
			if r.exact != nil {
				err = r.serveExactTest(runTestSetCtx, r.exact, tc.Name, opening)
			} else {
				err = r.SendMockFilterParamsToAgent(runTestSetCtx, streamExpected, streamReqTime, streamRespTime, totalConsumedMocks, perTestRegion, useMappingBased, recordedSetShape{}, &opening)
			}
			if err != nil {
				if errors.Is(err, models.ErrExactServingAgentReplaced) {
					utils.LogError(r.logger, err, "agent was replaced mid-set by an older agent without exact serving; stopping streaming test set as not judged")
					r.markNotJudged(testSetID)
					midSetReplacedErr = err
					internalFailure = err
					testSetStatus = models.TestSetStatusInternalErr
					exitLoop = true
					break
				}
				utils.LogError(r.logger, err, "failed to update mock parameters for streaming test")
				loopErr = err
				break
			}
			// endStream ends the streamed test case under exact serving: the
			// agent serves the pool from then on, before the test case's
			// last read of what it consumed and its misses (as the main
			// loop serves it once its test case has its answer), so the
			// next test case never begins over this one's view. Every exit
			// calls it once and leaves the iteration (continue or break).
			// On the two endedPartWay exits it does nothing for a run with
			// no agent, which has no exact plan (r.exact is nil,
			// exactServing); a run with an agent reaches them only as its
			// user stops it (proven switch), when the call fails on the
			// ended context and no test case follows. A failed pool call is
			// returned, and served again at the next one's loop head
			// (poolBeforeBegin).
			endStream := func() error {
				if r.exact == nil {
					r.closeNonExactWindow(runTestSetCtx, tc.Name)
					return nil
				}
				rest := make([]*models.TestCase, 0, len(streamingTests)-i-1)
				for _, s := range streamingTests[i+1:] {
					rest = append(rest, s.testCase)
				}
				return r.serveExactPool(runTestSetCtx, r.exact, nextExactTest(rest, nil, nil, refusedTests))
			}
			// Exact serving: as the main loop reads what the gap answered.
			if r.exact.isPIIMaskedRelaxed(tc.Name) {
				cutoff, unc := r.agentTime(time.Now().UTC())
				r.setCalls.markPIIMaskedRelaxedFor(tc.Name, cutoff.Add(-unc))
			}
			r.exact.clearPIIMaskedRelaxed(tc.Name)
			r.exact.clearUncertainAnswers(tc.Name)
			delete(uncertainCountByTest, tc.Name)
			answeredInGap, gapReadErr := r.drainAnsweredInGap(runTestSetCtx, r.exact, tc.Name)
			r.exact.noteUncertainAnswersOwned(tc.Name, answeredInGap)
			answeredInGap = stripNoticeOnlyMocks(answeredInGap)
			notePIIMaskedConsumed(answeredInGap)
			r.exact.notePIIMaskedRelaxedOwned(tc.Name, answeredInGap)

			// Execute: SimulateRequest returns once response headers arrive;
			// for streaming cases the body reader is drained later by
			// CompareHTTPStream below, so in-stream mock consumption can
			// continue after this call returns.
			started := time.Now().UTC()
			replayStarts[tc.Name] = started
			r.setCalls.clearResponseReceived(tc.Name)
			// Sent with this run's template values, on a copy; what it is
			// expected to stream, likewise (a streamed response never
			// captures).
			sent := toSend(tmplRun, tc)
			resp, simErr := r.simulate(runTestSetCtx, &sent, testSetID)
			expectedStream := streamView(tmplRun, &sent)
			// What the stream delivered, kept only when a recorded frame
			// holds a use (streamTemplateFailures).
			var received *bytes.Buffer
			// Why the stream was not read to its end, when the app kept it
			// open on keepalives, past its recording or short of it
			// (pkg.ErrStreamHeldOpen, row W1).
			var streamHeldOpen string

			// Mirror the non-streaming reset-resend: a docker userland-proxy reset on
			// a freshly-accepted host-port conn under CI load never reached the app
			// (zero mocks consumed), so re-send rather than synthesize a false got=0
			// failure. retryResetOnce returns a fresh streaming response for a
			// streaming tc; on the unsafe refusal path we fold its drained mocks into
			// totalConsumedMocks identically to the non-streaming loop.
			if simErr != nil && pkg.IsTransportConnReset(simErr) {
				retryResp, retried, drainedConsumed, drainErr := r.retryResetOnce(runTestSetCtx, &sent, testSetID, simErr)
				if retried {
					resp, simErr = retryResp, nil
				} else {
					r.exact.noteUncertainAnswers(tc.Name, drainedConsumed)
					drainedConsumed = stripNoticeOnlyMocks(drainedConsumed)
					for _, m := range drainedConsumed {
						totalConsumedMocks.Set(m)
					}
					notePIIMaskedConsumed(drainedConsumed)
					r.exact.notePIIMaskedRelaxed(tc.Name, drainedConsumed)
					// Fold drainedConsumed into answeredInGap so
					// drainBeforeFiling reports every mock this failed
					// streaming request consumed to r.exact.noteShares /
					// overlapPlan.
					if len(drainedConsumed) > 0 {
						answeredInGap = append(answeredInGap, drainedConsumed...)
					}
					if drainErr != nil && gapReadErr == nil {
						gapReadErr = drainErr
					}
					carryAttr.mapDrained(actualTestMockMappings, passingTotalConsumedMocks, drainedConsumed)
					if drainErr != nil && unreadDrain == "" {
						unreadDrain = "what " + tc.Name + " consumed before its connection reset"
					}
				}
			}

			if simErr != nil {
				if status, ended := endedPartWay(); ended {
					endStreamOnFailure(r.logger, tc.Name, endStream())
					testSetStatus, exitLoop = status, true
					break
				}
			}

			if simErr != nil {
				sayNoAnswer(ctx, r.logger, tc.Name, simErr, "failed to simulate streaming request")
				noteNoAnswer(tc.Name, simErr)
				endStreamOnFailure(r.logger, tc.Name, endStream())
				drainBeforeFiling(runTestSetCtx, tc.Name, answeredInGap, gapReadErr)
				failure++
				testSetStatus = models.TestSetStatusFailed
				testCaseResult := r.CreateFailedTestResult(expectedStream, testSetID, started, simErr)
				markAnswerStalled(testCaseResult, simErr)
				r.attachMockErrors(runTestSetCtx, testSetID, tc.Name, testCaseResult)
				recordVerdict(tc, testCaseResult)
				loopErr = r.insertTestCaseResult(runTestSetCtx, testRunID, testSetID, testCaseResult)
				if loopErr != nil {
					utils.LogError(r.logger, loopErr, "failed to insert streaming test case result for simulation error")
					break
				}
				continue
			}

			httpResp, ok := resp.(*models.HTTPResp)
			if ok {
				respAt, respUnc := r.agentTime(time.Now())
				r.setCalls.noteResponseReceived(tc.Name, respAt, respUnc)
			}
			var hadStreamingMismatch bool              // Track if streaming comparison failed
			var streamMismatch *pkg.StreamMismatchInfo // Detailed mismatch info for body result

			// Pre-stream drain + mismatch snapshot: needed to decide whether
			// CompareHTTPStream below should emit failure logs. The mismatch
			// is re-evaluated after the post-stream drain so extra mocks
			// consumed while reading the stream body are counted too.
			mockNames := make([]string, 0)
			// streamConsumedErr is the first failure to read what this test
			// consumed, before or after its stream was read.
			var streamConsumedErr error
			if r.instrument {
				consumedMocks, err = r.hookImpl.GetConsumedMocks(runTestSetCtx)
				if err == nil {
					r.exact.noteUncertainAnswers(tc.Name, consumedMocks)
					consumedMocks = stripNoticeOnlyMocks(consumedMocks)
					notePIIMaskedConsumed(consumedMocks)
					r.exact.notePIIMaskedRelaxed(tc.Name, consumedMocks)
				}
				if err == nil && gapReadErr != nil {
					err = gapReadErr
				}
				if err == nil && len(answeredInGap) > 0 {
					consumedMocks = append(answeredInGap, consumedMocks...)
				}
				if err != nil {
					notePIIMaskedConsumed(answeredInGap)
					streamConsumedErr = err
					noteConsumedFetchErr(err)
					utils.LogError(r.logger, err, "failed to get consumed filtered mocks for streaming test")
					r.exact.noteShares(tc.Name, nil, err)
				} else {
					for _, m := range consumedMocks {
						totalConsumedMocks.Set(m)
						mockNames = append(mockNames, m.Name)
					}
					noteConsumers(consumers, tc.Name, consumedMocks)
					noteLearnedAfterEnd(learnedLate, tc.Name, consumedMocks)
					r.exact.noteShares(tc.Name, consumedMocks, nil)
				}
			}

			expectedMocks := deferred.expectedMocks
			mockSetMismatch := false
			hasExpectedMocks := len(expectedMocks) > 0
			streamLoopExpected := r.exact.withoutOverlapSharedNames(expectedMocks)
			if r.instrument && useMappingBased && isMappingEnabled && hasExpectedMocks {
				mockSetMismatch = !isMockSubsetWithConfig(streamAssertedConsumption(carryAttr.withoutStartupTraffic(consumedMocks, backgroundExcluded, tc.Name), reusableMockNames), streamLoopExpected)
			}
			// NOTE: with the proven switch off models.Result.DepResult is
			// deliberately NOT populated on the deferred streaming path, for
			// the same reason MockMismatches is not (see
			// models.TestResult.MockMismatches). deferred.expectedMocks is an
			// un-tier-filtered name slice built before the run, so
			// reusable/startup-tier mocks would show up as per-test
			// dependencies and go "missing" at random. Consumers must treat an
			// absent DepResult as "not available for this run mode", never as
			// "this test had no dependencies". Under the switch the rows are
			// written (attachStreamDepResults), from the filtered list the
			// streamed test's own verdict reads.
			//
			// Under the switch, or --strict-failure, a diverged mock set
			// demotes nothing, so the diff of a failed answer is printed as
			// the main loop prints it.
			// Every failed answer's diff is printed, as on the regular path.
			emitFailureLogs := true

			if !ok {
				// Handle streaming response type
				streamResp, streamOk := resp.(*pkg.StreamingHTTPResponse)
				if streamOk {
					noiseConfig := r.config.Test.GlobalNoise.Global
					if tsNoise, ok := r.config.Test.GlobalNoise.Testsets[testSetID]; ok {
						noiseConfig = LeftJoinNoise(r.config.Test.GlobalNoise.Global, tsNoise)
					}
					streamBodyNoise := map[string][]string{}
					if bodyNoise, ok := noiseConfig["body"]; ok {
						streamBodyNoise = matcherUtils.CloneNoiseMap(bodyNoise)
					}
					jsonNoiseKeys := pkg.CollectStreamingGlobalNoiseKeys(streamBodyNoise, tc.Noise)

					// When a recorded frame holds a use, the bytes the
					// comparison reads are kept too: each use is asserted
					// against the frame received at its position, whatever
					// the comparison's noise says.
					var streamReader io.Reader = streamResp.Reader
					if tmplRun.StreamHasUses(sent.HTTPResp) {
						received = &bytes.Buffer{}
						streamReader = io.TeeReader(streamResp.Reader, received)
					}
					// An answer that is not a stream (a JSON error to a recorded
					// stream, say) has no frames to compare: it is read whole and
					// compared below as a normal response is, so its result carries
					// what the app answered. It is read through streamReader so a
					// recorded frame's use is still asserted against it.
					notAStream := streamResp.StreamConfig.Mode == pkg.HTTPStreamModeNone
					var streamMatched bool
					var capturedBody string
					var streamMismatchInfo *pkg.StreamMismatchInfo
					var streamErr error
					if notAStream {
						var body []byte
						body, streamErr = io.ReadAll(streamReader)
						capturedBody = string(body)
					} else {
						streamMatched, capturedBody, streamMismatchInfo, streamErr = pkg.CompareHTTPStream(expectedStream.HTTPResp, streamReader, streamResp.StreamConfig, jsonNoiseKeys, r.logger)
					}
					if closeErr := streamResp.Reader.Close(); closeErr != nil {
						r.logger.Debug("failed to close streaming response reader", zap.Error(closeErr))
					}
					if errors.Is(streamErr, pkg.ErrStreamHeldOpen) {
						// The app kept the stream open on keepalives, past
						// its recording or short of it: compared as far as
						// it came, and the test has no verdict (row W1).
						streamHeldOpen, streamErr = streamErr.Error(), nil
					}
					if pkg.AnswerBegan(streamErr) {
						// Its status and headers came, and nothing of the
						// stream: judged on them first, apart from the
						// template and capture path. A start that differs is
						// a judged failure; only one that matches fails
						// closed, not judged, below.
						start := &models.HTTPResp{StatusCode: streamResp.StatusCode, StatusMessage: streamResp.StatusMessage, Header: streamResp.Header}
						if testCaseResult, differs := r.startFailedRow(tmplRun, &sent, expectedStream, start, testSetID, started); differs {
							sayStartJudged(r.logger, tc.Name, streamErr)
							noteNoAnswer(tc.Name, streamErr)
							endStreamOnFailure(r.logger, tc.Name, endStream())
							drainBeforeFiling(runTestSetCtx, tc.Name, answeredInGap, gapReadErr)
							failure++
							testSetStatus = models.TestSetStatusFailed
							r.attachMockErrors(runTestSetCtx, testSetID, tc.Name, testCaseResult)
							recordVerdict(tc, testCaseResult)
							loopErr = r.insertTestCaseResult(runTestSetCtx, testRunID, testSetID, testCaseResult)
							if loopErr != nil {
								utils.LogError(r.logger, loopErr, "failed to save a streaming test result judged on its start")
								break
							}
							continue
						}
					}

					if streamErr != nil {
						if status, ended := endedPartWay(); ended {
							endStreamOnFailure(r.logger, tc.Name, endStream())
							testSetStatus, exitLoop = status, true
							break
						}
					}

					if streamErr != nil {
						if errors.Is(streamErr, pkg.ErrAnswerStalled) {
							// Nothing of the stream came, the app keeping
							// it open (the stall rule, or its keepalives):
							// not judged, failing closed (ruling a).
							sayNoAnswer(ctx, r.logger, tc.Name, streamErr, "failed to read streaming response")
						} else if errors.Is(streamErr, pkg.ErrStreamNotRecorded) {
							// Its recording saved nothing of its stream
							// (a body over 1 MB): refused, its stream
							// unread, never passed on nothing.
							r.logger.Error("refusing this streaming test: its recording keeps nothing of its stream to compare the app's answer with; failing it",
								zap.String("testcase", tc.Name),
								zap.String("testset", testSetID),
								zap.Error(streamErr))
						} else {
							r.logger.Error("failed to read streaming response", zap.Error(streamErr))
						}
						noteNoAnswer(tc.Name, streamErr)
						endStreamOnFailure(r.logger, tc.Name, endStream())
						drainBeforeFiling(runTestSetCtx, tc.Name, answeredInGap, gapReadErr)
						failure++
						testSetStatus = models.TestSetStatusFailed
						testCaseResult := r.CreateFailedTestResult(expectedStream, testSetID, started, streamErr)
						markAnswerStalled(testCaseResult, streamErr)
						r.attachMockErrors(runTestSetCtx, testSetID, tc.Name, testCaseResult)
						recordVerdict(tc, testCaseResult)
						loopErr = r.insertTestCaseResult(runTestSetCtx, testRunID, testSetID, testCaseResult)
						if loopErr != nil {
							utils.LogError(r.logger, loopErr, "failed to save streaming test result")
							break
						}
						continue
					}

					if notAStream {
						httpResp = &models.HTTPResp{
							StatusCode:    streamResp.StatusCode,
							StatusMessage: streamResp.StatusMessage,
							Body:          capturedBody,
							Header:        streamResp.Header,
						}
					} else if !streamMatched {
						r.logger.Error("streaming response mismatch detected", zap.String("testcase", tc.Name))
						hadStreamingMismatch = true
						streamMismatch = streamMismatchInfo
						// Suppress HTTP matcher logs since we detected streaming mismatch
						emitFailureLogs = false
						// Create HTTPResp with captured body for proper diff display
						httpResp = &models.HTTPResp{
							StatusCode:    streamResp.StatusCode,
							StatusMessage: streamResp.StatusMessage,
							Body:          capturedBody,
							Header:        streamResp.Header,
						}
						// Will be compared by CompareHTTPResp below
					} else {
						bodyForMatcher := capturedBody
						if streamMatched {
							bodyForMatcher = expectedStream.HTTPResp.Body
						}

						httpResp = &models.HTTPResp{
							StatusCode:    streamResp.StatusCode,
							StatusMessage: streamResp.StatusMessage,
							Body:          bodyForMatcher,
							Header:        streamResp.Header,
						}
					}
				} else {
					errMsg := fmt.Sprintf("invalid response type for streaming HTTP test case, got %T", resp)
					r.logger.Error(errMsg)
					failure++
					testSetStatus = models.TestSetStatusFailed
					testCaseResult := r.CreateFailedTestResult(expectedStream, testSetID, started, errors.New(errMsg))
					endStreamOnFailure(r.logger, tc.Name, endStream())
					drainBeforeFiling(runTestSetCtx, tc.Name, answeredInGap, gapReadErr)
					r.attachMockErrors(runTestSetCtx, testSetID, tc.Name, testCaseResult)
					recordVerdict(tc, testCaseResult)
					loopErr = r.insertTestCaseResult(runTestSetCtx, testRunID, testSetID, testCaseResult)
					if loopErr != nil {
						utils.LogError(r.logger, loopErr, "failed to insert streaming test case result for type assertion error")
						break
					}
					continue
				}
			}

			// The streamed test case's answer is read whole: it ends here.
			// Record response receipt before switching to the pool view so
			// calls made after it are classified as post-response notices.
			// Under exact serving the agent serves the pool from now, so the
			// drain below reads all of the test case's consumption, and a
			// call the application makes from here is the pool's.
			streamAnsweredAt := time.Now()
			streamRespAt, streamRespUnc := r.agentTime(streamAnsweredAt)
			if !ok {
				r.setCalls.noteResponseReceived(tc.Name, streamRespAt, streamRespUnc)
			}
			if err := endStream(); err != nil {
				if errors.Is(err, models.ErrExactServingAgentReplaced) {
					utils.LogError(r.logger, err, "agent was replaced mid-set by an older agent without exact serving; stopping streaming test set as not judged")
					r.markNotJudged(testSetID)
					midSetReplacedErr = err
					internalFailure = err
					testSetStatus = models.TestSetStatusInternalErr
					exitLoop = true
					break
				}
				if streamConsumedErr == nil {
					streamConsumedErr = err
				}
			}

			// Drain mocks consumed during stream body transmission and union
			// with the pre-stream mocks captured earlier. GetConsumedMocks
			// drains on read, so if any mocks land between the pre-stream
			// drain and here (e.g., one backend call per SSE frame, consumed
			// while CompareHTTPStream was still reading frames above), they
			// would otherwise be dropped from mappings.yaml.
			if r.instrument {
				additionalMocks, drainErr := r.hookImpl.GetConsumedMocks(runTestSetCtx)
				if drainErr != nil {
					if streamConsumedErr == nil {
						streamConsumedErr = drainErr
					}
					noteConsumedFetchErr(drainErr)
					utils.LogError(r.logger, drainErr, "failed to get consumed filtered mocks for streaming test")
				}
				r.exact.noteUncertainAnswers(tc.Name, additionalMocks)
				additionalMocks = stripNoticeOnlyMocks(additionalMocks)
				for _, m := range additionalMocks {
					totalConsumedMocks.Set(m)
					mockNames = append(mockNames, m.Name)
				}
				notePIIMaskedConsumed(additionalMocks)
				r.exact.notePIIMaskedRelaxed(tc.Name, additionalMocks)
				noteConsumers(consumers, tc.Name, additionalMocks)
				noteLearnedAfterEnd(learnedLate, tc.Name, additionalMocks)
				r.exact.noteShares(tc.Name, additionalMocks, drainErr)
				consumedMocks = append(consumedMocks, additionalMocks...)
			}

			// Re-evaluate mismatch now that consumedMocks covers the full
			// test case (pre-stream + in-stream). If CompareHTTPStream
			// already forced emitFailureLogs=false on a streaming body
			// mismatch, it stays suppressed: that mismatch was logged.
			if r.instrument && useMappingBased && isMappingEnabled && hasExpectedMocks {
				mockSetMismatch = !isMockSubsetWithConfig(streamAssertedConsumption(carryAttr.withoutStartupTraffic(consumedMocks, backgroundExcluded, tc.Name), reusableMockNames), streamLoopExpected)
			}

			// Each use place is asserted on its own: the headers', and each
			// frame's against the frame received at its position, whatever
			// the stream comparison and its noise say. It is read first, so
			// a test case it fails never prints the comparison's pass line.
			var streamReceived string
			// Whether streamReceived is all the answer delivered: a whole
			// answer is, and so is a stream every recorded frame of which
			// matched. A stream that stopped matching was read no further
			// (the test case fails on that), so its later frames are not
			// asserted.
			var streamComplete bool
			switch {
			case received != nil:
				streamReceived, streamComplete = received.String(), !hadStreamingMismatch
			case ok:
				// The app answered whole, not as a stream: its body is what
				// was delivered, frame by frame.
				streamReceived, streamComplete = httpResp.Body, true
			}
			// Under the proven switch a streaming test owns its test mocks too,
			// and fails when one of them was not consumed. Decided once what
			// it consumed is read whole, before the comparison, so that
			// nothing says it passed.
			streamArmed := r.instrument && useMappingBased && isMappingEnabled
			streamTestMocksUnread := false
			streamExpectedAll := expectedTestMockMappings[tc.Name]
			streamExpectedLoop := r.exact.withoutOverlapSharedEntries(streamExpectedAll)
			streamOwned, streamUnconsumed := unconsumedTestMocks(streamArmed, streamExpectedLoop, consumedMocks, mockKindByName, reusableMockNames)
			streamAllOwned := streamOwned
			if r.exact.hasOverlapShared() && len(streamExpectedLoop) != len(streamExpectedAll) {
				streamAllOwned = countEligibleExpectedEntries(streamExpectedAll, mockKindByName, reusableMockNames)
			}
			if streamConsumedErr != nil {
				consumptionUnread = appendOnce(consumptionUnread, tc.Name)
			}
			if testMocksUnknown(streamArmed, streamAllOwned, streamConsumedErr) {
				// Not judged rather than failed on a partial read.
				consumedUnread = appendOnce(consumedUnread, tc.Name)
				streamUnconsumed = nil
				streamTestMocksUnread = true
			}
			// Said here unless the mock-set mismatch line below says it (once).
			if len(streamUnconsumed) > 0 && !mockSetMismatch {
				r.logger.Error("recorded calls of this streaming test were not made during it; failing it (KEPLOY_PROVEN=1)",
					zap.String("testcase", tc.Name),
					zap.String("testset", testSetID),
					zap.Strings("unconsumedMocks", namesOf(streamUnconsumed)))
			}
			// Its misses too, read once, now, and attached below. Under the
			// proven switch a miss fails the test (streamMissed); with it off a
			// miss keeps a test whose mock set diverged from being demoted to
			// OBSOLETE (streamCallsMissed), as in the request-response path.
			streamRead := r.readMockErrorsAt(runTestSetCtx, tc.Name, streamRespAt)
			streamCallsMissed := dataPlaneMisses(streamRead.calls)
			streamMissed := 0
			if provenswitch.On() {
				streamMissed = streamCallsMissed
			} else if r.exactMatchingForSet() && r.exact != nil && !anyConsumedFetchErr && streamConsumedErr == nil {
				streamMissed = recordedValueMismatchCountForTestCtx(runTestSetCtx, r.exact, tc.Name, streamRead.calls, totalConsumedMocks.Map(), mockLookup)
			}
			if streamMissed > 0 && !mockSetMismatch {
				msg := "calls this streaming test made got no recorded answer; failing it; the report lists each under unmatched_calls"
				if provenswitch.On() {
					msg = "calls this streaming test made got no recorded answer; failing it (KEPLOY_PROVEN=1); the report lists each under unmatched_calls"
				}
				r.logger.Error(msg,
					zap.String("testcase", tc.Name),
					zap.String("testset", testSetID),
					zap.Int("unmatchedCalls", streamMissed))
			}
			// And what keploy's agent could not capture while it ran (or a
			// test before it did): under the proven switch that fails it too.
			// Said here unless the mock-set mismatch line below says it (once).
			streamLostCapture := streamRead.failsOnCaptureLoss()
			if streamLostCapture && !mockSetMismatch {
				r.logger.Error("keploy's agent could not capture every call while this streaming test or a test before it ran; failing it (KEPLOY_PROVEN=1); the report says what under capture_incomplete",
					zap.String("testcase", tc.Name),
					zap.String("testset", testSetID))
			}
			// Every result written for this test below attaches that read.
			attachStreamMisses := func(res *models.TestResult) {
				r.attachReadMockErrors(streamRead, testSetID, tc.Name, res)
				if provenswitch.On() || streamMissed > 0 {
					missCategory(res)
				}
			}
			streamTemplateFailures := reportFailures(r.streamTemplateFailures(tmplRun, &tmplCheck, &sent, streamReceived, streamComplete, httpResp, testSetID))
			var streamOpts []httpMatcher.MatchOption
			if len(streamTemplateFailures) > 0 || len(streamUnconsumed) > 0 || streamMissed > 0 || streamLostCapture {
				streamOpts = append(streamOpts, httpMatcher.WithoutPassLine())
			}
			testPass, testResult := r.compareHTTPResp(expectedStream, httpResp, testSetID, emitFailureLogs, streamOpts...)
			if len(streamUnconsumed) > 0 || streamMissed > 0 || streamLostCapture {
				testPass = false
			}
			if testResult == nil {
				// Matcher returned no result (e.g. an internal compare path returning
				// (false, nil)). Handle it HERE, before the hadStreamingMismatch block
				// below dereferences testResult.BodyResult. Finalize the window + persist
				// a failed result so the miss surfaces and can't carry forward.
				utils.LogError(r.logger, nil, "streaming test result is nil")
				failedResult := r.CreateFailedTestResult(expectedStream, testSetID, started, errors.New("internal error: streaming comparison returned no result"))
				attachStreamMisses(failedResult)
				failure++
				testSetStatus = models.TestSetStatusFailed
				recordVerdict(tc, failedResult)
				if insErr := r.insertTestCaseResult(runTestSetCtx, testRunID, testSetID, failedResult); insErr != nil {
					utils.LogError(r.logger, insErr, "failed to insert failed streaming test case result for nil result")
				}
				continue
			}
			if len(streamTemplateFailures) > 0 {
				testPass = false
				markTemplateFailures(testResult)
			}
			// Override testPass if streaming comparison failed
			// (HTTP matcher skips body comparison for non-JSON bodies by default)
			if hadStreamingMismatch {
				testPass = false
				// Add body result showing the mismatched frame diff
				if streamMismatch != nil {
					expectedFrameDisplay := fmt.Sprintf("Frame %d: %s", streamMismatch.FrameIndex, streamMismatch.ExpectedFrame)
					actualFrameDisplay := fmt.Sprintf("Frame %d: %s", streamMismatch.FrameIndex, streamMismatch.ActualFrame)
					if streamMismatch.Reason != "" {
						actualFrameDisplay = fmt.Sprintf("Frame %d (%s): %s", streamMismatch.FrameIndex, streamMismatch.Reason, streamMismatch.ActualFrame)
					}
					testResult.BodyResult = append(testResult.BodyResult, models.BodyResult{
						Normal:   false,
						Type:     models.Plain,
						Expected: expectedFrameDisplay,
						Actual:   actualFrameDisplay,
					})
					// Display the streaming frame diff in same format as HTTP matcher
					logDiffs := matcherUtils.NewDiffsPrinterOut(r.console, tc.Name)
					logDiffs.PushBodyDiff(expectedFrameDisplay, actualFrameDisplay, nil)
					_ = logDiffs.Render()
				}
				// Log failure message in same format as HTTP matcher
				r.logger.Info("result", zap.String("testcase id", models.HighlightFailingString(tc.Name)), zap.String("testset id", models.HighlightFailingString(testSetID)), zap.String("passed", models.HighlightFailingString(false)))
				// Print user-facing failure message with red color on test case ID only (matching HTTP matcher style)
				_, _ = fmt.Fprintf(r.out(), "\nTestrun failed for testcase with id: \"%s%s%s\"\n\n--------------------------------------------------------------------\n\n",
					"\033[91m", tc.Name, "\033[0m")
			}

			tcReqTimeStream, tcRespTimeStream := recordReqResTimestamps(tc)
			carryAttr.mapConsumed(actualTestMockMappings, tc.Name, tcReqTimeStream, tcRespTimeStream, consumedMocks)

			// Log consumed mocks for streaming test
			r.logger.Debug("consumed mocks for streaming test case",
				zap.String("testSetID", testSetID),
				zap.String("testCaseID", tc.Name),
				zap.Strings("mockNames", mockNames))

			if mockSetMismatch {
				reportedExpected := reportedExpectedNames(expectedMocks, undeliveredMockNames)
				if testPass {
					r.logger.Debug("mock mapping mismatch ignored because streaming testcase passed",
						zap.String("testcase", tc.Name),
						zap.String("testset", testSetID),
						zap.Strings("expectedMocks", reportedExpected),
						zap.Strings("actualMocks", mockNames))
				} else if len(streamTemplateFailures) > 0 {
					r.logger.Error(formatVetoedFailureMessage(tc, httpResp, streamRead.calls),
						zap.String("testcase", tc.Name),
						zap.String("testset", testSetID),
						zap.String("kept_failed_by", vetoTemplateFailure),
						zap.Strings("expectedMocks", reportedExpected),
						zap.Strings("actualMocks", mockNames))
				} else if len(streamUnconsumed) > 0 || streamCallsMissed > 0 || streamLostCapture {
					reason := vetoUnconsumedTestMock
					switch {
					case len(streamUnconsumed) > 0:
					case streamCallsMissed > 0 && provenswitch.On():
						reason = vetoUnmatchedCall
					case streamCallsMissed > 0:
						reason = vetoUnmatchedCallSwitchOff
					default:
						reason = vetoCaptureLoss
					}
					r.logger.Error(formatVetoedFailureMessage(tc, httpResp, streamRead.calls),
						zap.String("testcase", tc.Name),
						zap.String("testset", testSetID),
						zap.String("kept_failed_by", reason),
						zap.Strings("expectedMocks", reportedExpected),
						zap.Strings("actualMocks", mockNames))
				} else if r.strictFailure() {
					// Under the switch, or --strict-failure, a failed answer is
					// FAILED whatever the mock set did (the verdict below): the
					// set's other consumption (a session-tier mock it shares) is
					// no reason to re-record it.
					r.logger.Error(formatVetoedFailureMessage(tc, httpResp, streamRead.calls),
						zap.String("testcase", tc.Name),
						zap.String("testset", testSetID),
						zap.String("kept_failed_by", vetoFlagName(false, true)),
						zap.Strings("expectedMocks", reportedExpected),
						zap.Strings("actualMocks", mockNames))
				} else {
					r.logger.Error("mock mapping mismatch detected for streaming testcase; marking as obsolete",
						zap.String("testcase", tc.Name),
						zap.String("testset", testSetID),
						zap.Strings("expectedMocks", reportedExpected),
						zap.Strings("actualMocks", mockNames))
				}
				// Every failing branch above lists the mismatch, on the
				// expected side as the report reads it.
				if !testPass {
					r.mockMismatchFailures.AddFailure(testSetID, tc.Name, reportedExpected, mockNames)
				}
			}

			if !hadStreamingMismatch {
				if !testPass {
					r.logger.Info("result", zap.String("testcase id", models.HighlightFailingString(tc.Name)), zap.String("testset id", models.HighlightFailingString(testSetID)), zap.String("passed", models.HighlightFailingString(testPass)))
				} else {
					r.logger.Info("result", zap.String("testcase id", models.HighlightPassingString(tc.Name)), zap.String("testset id", models.HighlightPassingString(testSetID)), zap.String("passed", models.HighlightPassingString(testPass)))
				}
			}

			//  Record: Update counters and persist result.
			//
			// The OBSOLETE shape for the mapping write: a wrong answer with a
			// recorded mock of its mapping left unconsumed (what mockSetMismatch
			// is in the main loop) or a mock outside it consumed (what it is
			// here).
			streamLeftRecorded := streamArmed && streamConsumedErr == nil &&
				leftRecordedMockUnconsumed(expectedTestMockMappings[tc.Name], consumedMocks, mockKindByName, reusableMockNames)
			if streamLeftRecorded {
				leftRecordedUnconsumed = appendOnce(leftRecordedUnconsumed, tc.Name)
			}
			if !testPass && (mockSetMismatch || streamLeftRecorded) {
				obsoleteShaped = appendOnce(obsoleteShaped, tc.Name)
			}
			var testStatus models.TestStatus
			if testPass {
				testStatus = models.TestStatusPassed
				success++
				for _, m := range consumedMocks {
					passingTotalConsumedMocks[m.Name] = m
				}
			} else if mockSetMismatch && !r.strictFailure() && len(streamTemplateFailures) == 0 && len(streamUnconsumed) == 0 && streamCallsMissed == 0 {
				// A template failure is never demoted to OBSOLETE, nor is a
				// test that left one of its test mocks unconsumed, or one a
				// call of which got no recorded answer, nor, under the proven
				// switch, any test.
				testStatus = models.TestStatusObsolete
				obsolete++
			} else {
				testStatus = models.TestStatusFailed
				failure++
				testSetStatus = models.TestSetStatusFailed
			}
			carryAttr.keepWhateverTheVerdict(passingTotalConsumedMocks, tc.Name, consumedMocks)

			if testResult != nil {
				testCaseResult := &models.TestResult{
					Kind:       models.HTTP,
					Name:       testSetID,
					Status:     testStatus,
					Started:    started.Unix(),
					Completed:  time.Now().UTC().Unix(),
					TestCaseID: tc.Name,
					// The request as it was sent.
					Req: models.HTTPReq{
						Method:        sent.HTTPReq.Method,
						ProtoMajor:    sent.HTTPReq.ProtoMajor,
						ProtoMinor:    sent.HTTPReq.ProtoMinor,
						URL:           sent.HTTPReq.URL,
						URLParams:     sent.HTTPReq.URLParams,
						Header:        sent.HTTPReq.Header,
						Body:          sent.HTTPReq.Body,
						BodyRaw:       sent.HTTPReq.BodyRaw,
						BodyUndecoded: sent.HTTPReq.BodyUndecoded,
						Binary:        sent.HTTPReq.Binary,
						Form:          sent.HTTPReq.Form,
						Timestamp:     sent.HTTPReq.Timestamp,

						HeaderLineLengths: sent.HTTPReq.HeaderLineLengths,
						RawFormBody:       sent.HTTPReq.RawFormBody,
					},
					Res:          *httpResp,
					TestCasePath: filepath.Join(r.config.Path, testSetID),
					MockPath:     filepath.Join(r.config.Path, testSetID, "mocks.yaml"),
					Noise:        tc.Noise,
					Result:       *testResult,
					TimeTaken:    time.Since(started).String(),

					TemplateFailures: streamTemplateFailures,
				}

				if testStatus == models.TestStatusFailed && testResult.FailureInfo.Risk != models.None {
					testCaseResult.FailureInfo.Risk = testResult.FailureInfo.Risk
					testCaseResult.FailureInfo.Category = testResult.FailureInfo.Category
				}
				// Under the proven switch a streamed test's test mocks are
				// asserted as the main loop's are (unconsumedTestMocks), so its
				// report carries the same rows and the same evidence: the
				// presence rows (Result.DepResult), its DEPENDENCY_MISSING
				// category, and the unconsumed test mocks by name. The inputs
				// are the ones that verdict read.
				testCaseResult.FailureInfo.TestMocksUnread = streamTestMocksUnread
				testCaseResult.FailureInfo.StreamHeldOpen = streamHeldOpen
				if testStatus == models.TestStatusObsolete {
					testCaseResult.FailureInfo.MappingStale = mappingStaleReason
				}
				if provenswitch.On() {
					attachStreamDepResults(testCaseResult, testStatus, expectedTestMockMappings[tc.Name], consumedMocks, streamArmed && streamConsumedErr == nil, reusableMockNames, mockKindByName, mockLookup)
				}

				// Finalize the capture window now - AFTER CompareHTTPStream and the
				// post-stream consumed-mock drain above, so in-stream mock misses
				// are included - and attach them to this result.
				attachStreamMisses(testCaseResult)

				recordVerdict(tc, testCaseResult)
				loopErr = r.insertTestCaseResult(runTestSetCtx, testRunID, testSetID, testCaseResult)
				if loopErr != nil {
					utils.LogError(r.logger, loopErr, "failed to save streaming test result")
					break
				}
			} else {
				// Unreachable: a nil testResult is finalized right after CompareHTTPResp
				// above (persists a failed result and continues). Defensive only.
				utils.LogError(r.logger, nil, "streaming test result is nil")
				break
			}
		}
		// The streaming pass took up every test case it meant to: the run
		// has passed every test case of the set, those it skipped after the
		// last one it ran among them.
		if loopErr == nil && !exitLoop {
			r.passExactRun(runTestSetCtx, r.exact, false)
		}
	}

	// Prune and mappings only; the report and stoppedEarly are unchanged. Every
	// loaded, non-ignored test must have a verdict from Phase 1 or Phase 2 (each
	// path counts one before it continues or breaks). stoppedEarly cannot say
	// this: it counts against testsToRun, which the selection already narrowed
	// (a selected-test list, a selection loop cut short) and which leaves out
	// the streaming tests.
	toScore := 0
	for _, tc := range testCases {
		if _, ok := ignoredTests[tc.Name]; !ok {
			toScore++
		}
	}
	allTestsGotAVerdict := success+failure+obsolete == toScore
	// The selected test cases not on disk are verdicts too, after that
	// count: a run that leaves a test on disk unrun is a subset, however many
	// names it selected that are not on disk.
	failure += len(missing)

	// Fold every mock consumed since the last rewind into the cross-cycle
	// union — the final main-loop cycle's mocks and the streaming Phase 2
	// mocks (Phase 2 appends to totalConsumedMocks and never rewinds).
	// Earlier retry cycles were already folded at each rewind above. This
	// must run after Phase 2's last write so the post-loop readers
	// (PersistMockNoise and the Mocks-Consumed telemetry) see the complete
	// union of everything consumed across all cycles and phases.
	for k, v := range totalConsumedMocks.Map() {
		allConsumedAcrossCycles[k] = v
	}

	// Drop any default-mode unmade outgoing-call rows whose recorded mock was
	// consumed elsewhere in the test set (e.g., an async / linger-batched
	// producer flushed after the test's HTTP response was written).
	r.mockMismatchFailures.PruneConsumedUnmadeOutgoingCalls(testSetID, allConsumedAcrossCycles)

	timeTaken := time.Since(startTime)

	readResultsCtx := context.WithoutCancel(runTestSetCtx)
	var (
		testCaseResults []models.TestResult
		resultsErr      error
		attachShallow   func(context.Context) context.Context
		releaseShallow  func()
		usedShallow     bool
	)
	if r.canStreamSpilledResults() {
		if sr, ok := r.reportDB.(TestCaseResultShallowReader); ok {
			testCaseResults, attachShallow, releaseShallow, resultsErr = sr.GetTestCaseResultsShallow(readResultsCtx, testRunID, testSetID)
			r.inProcess.restore(testRunID, testSetID, testCaseResults)
			if releaseShallow != nil {
				defer releaseShallow()
			}
			usedShallow = true
		}
	}
	if !usedShallow {
		testCaseResults, resultsErr = r.reportDB.GetTestCaseResults(readResultsCtx, testRunID, testSetID)
		// What a learner of noise reads that the store does not keep, put back
		// before any hook reads the results (inProcessResults).
		r.inProcess.restore(testRunID, testSetID, testCaseResults)
	}
	if resultsErr != nil {
		if runTestSetCtx.Err() != context.Canceled {
			if resolvedStatus, ok := resolveTestSetStatus(cmdType, testSetStatus, getErrStatus(), resultsErr); ok {
				testSetStatus = resolvedStatus
			} else {
				utils.LogError(r.logger, resultsErr, "failed to get test case results")
				internalFailure = fmt.Errorf("failed to get test case results: %w", resultsErr)
				testSetStatus = models.TestSetStatusInternalErr
			}
		}
	}
	// The store holds the rows in the order they were written, and the loop
	// writes a test it judged without an answer (or IGNORED) at once but a
	// judged answer only when its last cycle ends: put them back in the order
	// the set ran its tests, for the hooks, the failure reason and the report.
	// A test's own rows keep their order, cycle by cycle (insertNow).
	runOrder.sort(testCaseResults)
	// The prune's connection-error rule reads these back: unreadable or short of
	// the verdicts, they cannot vouch for anything (fail closed). They are
	// counted by test, as the verdicts count them (verdictCounts): a test
	// with two rows (an earlier cycle's and its last) is one test, so its
	// second row cannot stand in for another test's lost one.
	scoredTests := make(map[string]struct{}, len(testCaseResults))
	for _, tr := range testCaseResults {
		if tr.Status != models.TestStatusIgnored {
			scoredTests[tr.TestCaseID] = struct{}{}
		}
	}
	resultsComplete := resultsErr == nil && len(scoredTests) >= success+failure+obsolete

	// Under the proven switch, keploy record's full round settles which test
	// made each call recorded while several tests' requests were open (the
	// shares, concurrent_shares.go), before any evidence pass and every hook
	// read the results: what sharing cannot prove charges the tests it may
	// be, FAILED, with evidence every reader holds. Every other replay says,
	// on each miss and unconsumed recording of a test recorded beside others,
	// what keploy knows of that.
	// Reconcile overlap-shared recordings before concurrent annotations,
	// markConsumedBy, evidence snapshotting, and header tallies: a listed
	// recording answered to another test of its overlap group is not red and is
	// summarized in one report line; one consumed by no test of the group is
	// charged back to its listed test.
	overlapNotice, overlapMutated := r.reconcileOverlapUnconsumed(
		testSetID,
		testCaseResults,
		expectedTestMockMappings,
		consumers,
		r.instrument && !anyConsumedFetchErr,
		r.instrument && useMappingBased && isMappingEnabled && !anyConsumedFetchErr,
		reusableMockNames,
		mockKindByName,
		mockLookup,
		depMissingTests,
	)
	if overlapMutated && r.reportDB != nil {
		if usedShallow {
			if syncer, ok := r.reportDB.(TestCaseVerdictsSyncer); ok {
				syncer.SyncTestCaseVerdicts(testRunID, testSetID, testCaseResults)
			}
		} else {
			r.reportDB.ClearTestCaseResults(runTestSetCtx, testRunID, testSetID)
			for i := range testCaseResults {
				if insErr := r.insertTestCaseResult(runTestSetCtx, testRunID, testSetID, &testCaseResults[i]); insErr != nil {
					utils.LogError(r.logger, insErr, "failed to sync updated test result after overlap unconsumed reconciliation")
				}
			}
		}
	}

	// ONE summary line per test set for dependencies that were recorded but
	// not observed, in the default (knob off) mode (emitted after overlap
	// reconciliation so genuinely unconsumed overlap mocks are included).
	r.warnUnexercisedDependencies(testSetID, depMissingTests)

	sharesComplete := resultsComplete && (testSetStatus == models.TestSetStatusPassed || testSetStatus == models.TestSetStatusFailed)
	r.logShares(testSetID, r.exact.settleShares(models.LogKeys(ctx), testCaseResults, consumers, sharesComplete, mockLookup))
	if charged := r.exact.annotateConcurrent(models.LogKeys(ctx), testCaseResults, mockLookup); len(charged) > 0 {
		msg := "tests failed: they list a call recorded while multiple tests were open whose owner could not be determined; the report says why under unmatched_calls"
		if provenswitch.On() {
			msg = "tests failed: they list a call keploy record's full round could not give to one of the tests recorded beside them (" + provenswitch.Env + "=1); the report says why under unmatched_calls"
		}
		r.logger.Error(msg,
			zap.String("test-set", testSetID), zap.Strings("tests", charged),
			zap.String("next_step", "record these tests one request at a time"))
	}

	// Under the proven switch an unconsumed test mock a sibling consumed is
	// named with that sibling.
	if pairs := markConsumedBy(testCaseResults, consumers); len(pairs) > 0 {
		msg := "tests had a recorded call that a sibling test consumed instead; each is named under unconsumed_mocks.consumed_by"
		if provenswitch.On() {
			msg = "tests failed for a recorded call that a sibling test made instead: the order the shared mock pool served them in can decide this until each test's consumption is exact (KEPLOY_PROVEN=1); each is named under unconsumed_mocks.consumed_by"
		}
		r.logger.Warn(msg,
			zap.String("test-set", testSetID),
			zap.Strings("tests", pairs))
	}
	// A call no mock answered whose closest recording another test owns is
	// named with that test: likely a call it recorded, such as a later
	// exchange of a connection it opened.
	if named := markRecordedIn(testCaseResults, r.exact.ownersOf()); len(named) > 0 {
		msg := "tests made a call that another test recorded: likely, at record time that test made it on a connection it opened, whose handshake was recorded there; each is named under unmatched_calls.recorded_in"
		if provenswitch.On() {
			msg = "tests made a call that another test recorded: likely, at record time that test made it on a connection it opened, whose handshake was recorded there (KEPLOY_PROVEN=1); each is named under unmatched_calls.recorded_in"
		}
		r.logger.Warn(msg,
			zap.String("test-set", testSetID),
			zap.Strings("calls", named[:min(len(named), 20)]),
			zap.String("next_step", "record the test set again so each test opens the connections it uses, or keep the application's connection reuse as it was when recording"))
	}
	// The text report's line for each test's background writes answered by
	// their kind, unchecked, from its last result as the set
	// ends: once per test, whatever cycles it took.
	for _, line := range testSetSummaryConsoleLines(testCaseResults) {
		_, _ = fmt.Fprintln(r.out(), line)
	}
	// A call no mock answered whose closest recording was given back to its
	// owner (returnStaleMoves): the owner's quarantine no longer applies.
	if back := r.exact.returnedMissed(testCaseResults); len(back) > 0 {
		msg := "tests made a call that a recording moved to the background answered at record's judging, now its owner's own again: the move rested on the owner's quarantine, which no longer applies"
		if provenswitch.On() {
			msg += " (KEPLOY_PROVEN=1)"
		}
		r.logger.Error(msg,
			zap.String("test-set", testSetID),
			zap.Strings("calls", back[:min(len(back), 20)]),
			zap.String("next_step", "record the test set again: a recording re-derives what each test owns, and its judging what moves"))
	}
	// A call no mock answered that repeats a recording an earlier test made,
	// which already answered at this replay, is named with that test: the
	// application asked again where its recording did not, perhaps as an
	// answer it kept for a span of elapsed time ran out (models.RepeatNote).
	// The line claims that cause only when every note's gaps support it.
	if named, likely, answered := markRepeatOf(testCaseResults, consumers, testCases, mockLookup, replayStarts); len(named) > 0 {
		r.mockMismatchFailures.nameRepeats(testSetID, testCaseResults)
		where := "unmatched_calls.repeat_of"
		if answered > 0 {
			// A call a pairing answered (proven switch) is no miss: its
			// note is on the test's answers.
			where += ", or answers.repeat_of for a call another test's recording answered"
		}
		r.logger.Warn("tests made a call identical to one an earlier test made, which keploy already answered at this replay with that test's recording: "+repeatMissCause(likely, len(named))+"; each is named under "+where,
			zap.String("test-set", testSetID),
			zap.Strings("calls", named[:min(len(named), 20)]),
			zap.Int("count", len(named)),
			zap.Int("likely_elapsed_time", likely),
			zap.String("next_step", "record with that cache disabled or its span longer than the replay, or make the call in every test that needs it"))
	}
	// Its mirror, for a replay faster than the recording: a recorded call
	// this replay never made, identical to a recording an earlier test made
	// that answered at this replay, is named with that recording; the
	// application may still have held the earlier answer, which the line
	// claims only when every note's gaps support it.
	if named, likely := markUnmadeRepeats(testCaseResults, consumers, totalConsumedMocks.Map(), mockLookup, replayStarts, testCases); len(named) > 0 {
		r.logger.Warn("tests did not make a recorded call identical to one an earlier test made, which keploy answered at this replay with that test's recording: "+repeatUnmadeCause(likely, len(named))+"; each is named under unconsumed_mocks.repeat_of",
			zap.String("test-set", testSetID),
			zap.Strings("calls", named[:min(len(named), 20)]),
			zap.Int("count", len(named)),
			zap.Int("likely_elapsed_time", likely),
			zap.String("next_step", "record with that cache disabled, or make the call in every test that needs it"))
	}
	// Under the proven switch a test whose call got no recorded answer fails,
	// before the hook, so the hook sees the verdicts it is to act on. The loop
	// failed each already (earlyMissed, streamMissed); this finds one only if a
	// path wrote a result without that verdict.
	if provenswitch.On() || !anyConsumedFetchErr {
		if missed := failTestsWithMissesForPlanWithCtx(runTestSetCtx, r.exact, testCaseResults, consumers, totalConsumedMocks.Map(), mockLookup, r.exactMatchingForSet()); len(missed) > 0 {
			// Persist flipped rows back to reportDB so Start()'s GetTestCaseResults
			// read, failedTCsBySetID/passedTCsBySetID, flakiness checks, and
			// --must-pass all observe the post-loop FAILED verdicts.
			if r.reportDB != nil {
				if usedShallow {
					if syncer, ok := r.reportDB.(TestCaseVerdictsSyncer); ok {
						syncer.SyncTestCaseVerdicts(testRunID, testSetID, testCaseResults)
					}
				} else {
					r.reportDB.ClearTestCaseResults(runTestSetCtx, testRunID, testSetID)
					for i := range testCaseResults {
						if insErr := r.insertTestCaseResult(runTestSetCtx, testRunID, testSetID, &testCaseResults[i]); insErr != nil {
							utils.LogError(r.logger, insErr, "failed to sync updated test result after mock mismatch verdict")
						}
					}
				}
			}
			msg := "tests failed: a call they made got no recorded answer; the report lists each call under unmatched_calls"
			if provenswitch.On() {
				msg = "tests failed: a call they made got no recorded answer (KEPLOY_PROVEN=1); the report lists each call under unmatched_calls"
			}
			r.logger.Error(msg,
				zap.String("test-set", testSetID),
				zap.Strings("tests", missed))
		}
	}
	// Read before any hook runs, as the evidence floor reads it: a loss while
	// a test ran holds the prune and mappings.yaml below. The loop failed
	// each test it charged a loss already (lostCapture, streamLostCapture);
	// failTestsWithCaptureLoss finds one only if a path wrote a result
	// without that verdict, and adds CAPTURE_INCOMPLETE to each.
	testsLostCapture := anyTestLostCapture(testCaseResults)
	if tainted := failTestsWithCaptureLoss(testCaseResults); len(tainted) > 0 {
		r.logger.Error("tests failed: keploy's agent could not capture every call while they or a test before them ran (KEPLOY_PROVEN=1); the report says what under capture_incomplete",
			zap.String("test-set", testSetID),
			zap.Strings("tests", tainted))
	}
	// The evidence against each test, as the loop wrote it, before any hook can
	// touch it (holdEvidenceFloor reads it back). Also snapshot the pre-hook
	// result rows so mock pruning can hold failing/obsolete tests even when
	// BeforeTestResult rescues (FAILED->PASSED) or quarantines (FAILED->IGNORED)
	// a row without updating the loop's failure/obsolete counters.
	evidence := snapshotEvidence(testCaseResults)
	preHookResults := make([]models.TestResult, len(testCaseResults))
	copy(preHookResults, testCaseResults)
	err = r.hookImpl.BeforeTestResult(ctx, testRunID, testSetID, testCaseResults)
	if err != nil {
		stopReason := fmt.Sprintf("failed to run before test result hook: %v", err)
		utils.LogError(r.logger, err, stopReason)
	}
	// Under the proven switch the per-test verdicts, as the hook left them,
	// drive the set: its counters, its status, and so the report, JUnit and the
	// exit code. A hook may quarantine a test (IGNORED), but a test with
	// evidence against it (a call no mock answered, a recorded call it did not
	// make, as the loop wrote it before the hook ran) stays FAILED whatever the
	// hook set, removed or cleared: that is held here, once, for every hook,
	// test by test. A status that is no verdict counts as failed. The verdicts
	// drive the set only when every test's result row is there to count;
	// otherwise the loop's status stands. A set whose tests' consumption could
	// not all be read has no verdict at all.
	notJudged := ""
	// appLogsBeforeStop is what the app logged last, read before the set's
	// end stopped it (stopAppBeforeSetEnd), for a report that carries logs.
	appLogsBeforeStop := ""
	// consumedAtStopUnread is why what the app consumed as the set's end
	// stopped it could not be read.
	var consumedAtStopUnread error
	// stopKilled is why the set's end had to kill the app it stopped: its
	// shutdown is then not known, and the set is not judged.
	stopKilled := ""
	// realRun is what the set's run saw of mock.real beyond its test cases;
	// realListed the destinations the recordings of the test cases that ran
	// list; realWhy why they fail the set (proven switch).
	var realRun *models.RealRun
	var realListed []string
	realWhy, realUncaptured := "", ""
	// unclaimed are the calls the application made outside every test that
	// no mock answered, and those a parser held for a later test that none
	// answered (proven switch): no test takes them, so they fail the set
	// (unclaimed_calls.go, before_set_calls.go).
	var unclaimed []models.UnmatchedCall
	unclaimedReason := ""
	// ownWhy is unclaimedReason less the calls of unclaimed made outside
	// every test (models.UnmatchedCall.OutsideEveryTest), and
	// failedBySetCalls says the set's calls (before_set_calls.go) turned a
	// PASSED set FAILED: what TestReport.OutsideOnly is read from.
	ownWhy, failedBySetCalls := "", false
	// setAnswers are the answered calls the set's end charges to the set, no
	// test (proven switch): made before its first test or after its last.
	// They fail nothing (TestReport.SetAnswers, SetAnswersHook). They are
	// read where the set's own misses are, at the end of a set that is
	// judged; a set that ends otherwise has neither.
	var setAnswers []models.UnmatchedCall
	// workerMissing: under the proven switch, the set's worker-scope calls
	// its run reached the place of that the application never made
	// (awaitWorkerScope); workerUnread, why keploy could not read what they
	// answered, which leaves the set not judged.
	var workerMissing []string
	var workerUnread error
	// appNotStopped is why the set's end was read with its app still running
	// (P101-c), "" when keploy stopped it first.
	appNotStopped := ""
	if provenswitch.On() {
		// canStreamSpilledResults restricts usedShallow to default *Hooks,
		// whose BeforeTestResult is a no-op, so holdEvidenceFloor never
		// appends restored rows while shallow bodies are leased.
		var held []string
		scored := len(testCaseResults)
		testCaseResults, held = holdEvidenceFloor(testCaseResults, evidence)
		// A test the floor put back is written to the report store too: the
		// run's failed-test list is read back from it.
		for i := scored; i < len(testCaseResults); i++ {
			if insErr := r.insertTestCaseResult(runTestSetCtx, testRunID, testSetID, &testCaseResults[i]); insErr != nil {
				utils.LogError(r.logger, insErr, "failed to insert a test result the evidence floor put back")
			}
		}
		// The floor appends what it put back: a test takes its place in the
		// run again, and a row the hook renamed goes after every test.
		runOrder.sort(testCaseResults)
		if len(held) > 0 {
			r.logger.Error("a before-test-result hook passed, relabelled or removed tests with evidence against them, or cleared that evidence; they stay FAILED (KEPLOY_PROVEN=1)",
				zap.String("test-set", testSetID),
				zap.Strings("tests", held))
		}
	}
	// Derive TestReport header counts and judged set status from the result
	// rows in ONE place so post-loop verdict transitions (such as
	// failTestsWithMisses) are always reflected in header Success/Failure/
	// Obsolete/Ignored. When KEPLOY_PROVEN is off, preHookResults preserves
	// existing row-only BeforeTestResult hook semantics while keeping all
	// pre-hook verdicts (including failTestsWithMisses) in sync with header
	// counts.
	verdictRows := preHookResults
	if provenswitch.On() {
		verdictRows = testCaseResults
	}
	tally := tallyFromVerdicts(setTally{success, failure, obsolete, ignored, testSetStatus}, verdictRows, resultsComplete)
	success, failure, obsolete, ignored, testSetStatus = tally.success, tally.failure, tally.obsolete, tally.ignored, tally.status
	if provenswitch.On() {
		// The app keploy started for this set is stopped, and waited for,
		// before the set's end reads what it did after its last test (what
		// it reached of mock.real, the calls no mock answered, what keploy
		// could not capture): a call it makes only as it is stopped (a
		// publish its shutdown flushes, a write on its way out) is then read
		// with them, not left for no one to judge (P101-b). The agent is told
		// first, as the teardown tells it, so the app's shutdown errors are
		// logged as such. Its recent logs are taken before: a container
		// docker removes once stopped has none to give.
		// The set's worker scope (D3): before its application is stopped,
		// every worker-scope call its run reached the place of must have been
		// made. A worker makes its calls in its own time, so the end waits
		// for them, as long as the application lives and the calls keep
		// coming; one never made fails the set below.
		// A set that already failed is red whatever its worker scope did:
		// nothing waits for it. One FAILED only for the test cases it
		// selected that are not on disk is checked as it would be without
		// them (failedForNotFoundAlone): those were never part of the run,
		// so its worker scope still fails it, named, and then it is no
		// partial run's APP_FAULT either (partialRunDowngrade, below).
		// Under the background rules the set's end requires none of it
		// (exactPlan.background) but its trailing writes (models.MockEntry.
		// Trails, exactPlan.unansweredWorker): nothing waits for a set with
		// none.
		checkWorker := r.exact != nil && (!r.exact.background || len(r.exact.trailingWrites()) > 0) && captureOpened &&
			(testSetStatus == models.TestSetStatusPassed || failedForNotFoundAlone(testSetStatus, failure, len(missing), realWhy, unclaimedReason))
		if checkWorker {
			workerMissing, workerUnread = r.awaitWorkerScope(runTestSetCtx, r.exact, totalConsumedMocks.Map(), func(read []models.MockState) {
				r.exact.noteUncertainAnswersNamed(read)
				read = stripNoticeOnlyMocks(read)
				for _, m := range read {
					totalConsumedMocks.Set(m)
					allConsumedAcrossCycles[m.Name] = m
				}
				notePIIMaskedConsumed(read)
				r.exact.notePIIMaskedRelaxedNamed(read)
			})
		}
		stopDrained := false
		// The final attempt of a run's last set that runs stops the app
		// --keep-app-alive keeps across sets before its end's read, as a set
		// stops its own (P101-c): no set after it begins a session
		// (noLaterSetRuns), and no attempt of it follows.
		if stopAppBeforeSetEnd == nil && serveTest && r.noLaterSetRuns && r.finalAttempt && r.keepAliveStop != nil {
			stopAppBeforeSetEnd = r.keepAliveStop
		}
		if stopAppBeforeSetEnd != nil {
			notifyCtx, notifyCancel := context.WithTimeout(context.Background(), 10*time.Second)
			if err := r.instrumentation.NotifyGracefulShutdown(notifyCtx); err != nil {
				r.logger.Debug("failed to notify agent of graceful shutdown", zap.Error(err))
			}
			notifyCancel()
			logCtx, cancelLogs := context.WithTimeout(context.WithoutCancel(runTestSetCtx), 10*time.Second)
			appLogsBeforeStop = r.instrumentation.GetRecentAppLogs(logCtx)
			cancelLogs()
			stopKilled = stopAppBeforeSetEnd()
			if composeHalted {
				testSetStatus = models.TestSetStatusAppHalted
			}
			// What the app consumed as it stopped (a shutdown call a pool
			// mock answered) is drained now, into the set's: what the learn
			// step learned on it is then kept with the set's (persistLearned),
			// and the next set's first read does not take it, by its name,
			// for one of its own.
			//
			// Not on the set's context: the app watcher cancels it once an
			// app that exited on its own is recorded, and what that app
			// consumed is the set's all the same. On the run's, which the
			// user's stop cancels, and bounded (setEndDrainBudget): the
			// agent's client has no deadline of its own, and a read that does
			// not end leaves the set not judged, never a run that does not
			// end.
			// A halted compose app took keploy's agent down with its stack:
			// there is nothing to drain.
			if !composeHalted {
				drainCtx, cancelDrain := context.WithTimeout(ctx, setEndDrainBudget)
				consumed, err := r.hookImpl.GetConsumedMocks(drainCtx)
				cancelDrain()
				if err != nil {
					consumedAtStopUnread = err
				} else {
					r.exact.noteUncertainAnswersNamed(consumed)
					consumed = stripNoticeOnlyMocks(consumed)
					for _, m := range consumed {
						totalConsumedMocks.Set(m)
						allConsumedAcrossCycles[m.Name] = m
					}
					notePIIMaskedConsumed(consumed)
					r.exact.notePIIMaskedRelaxedNamed(consumed)
				}
				stopDrained = true
			}
		}
		// What the application consumed as keploy stopped it is read now:
		// the worker scope is judged again with it, the calls the recording
		// made as keploy record stopped its application included
		// (MockEntry.AtStop), which nothing waited for. A set whose app
		// keploy did not stop requires none of those, the ones a set with no
		// mappings.yaml marks as recorded after its last test
		// (exactPlan.stopsDerived) as well: it says which of those went
		// unjudged, as nothing says whether the application makes them on its
		// own, and why the set's end read nothing of the application's stop
		// (whyStopNotRead).
		if checkWorker && workerUnread == nil {
			workerMissing = r.exact.unansweredWorker(totalConsumedMocks.Map(), stopDrained)
			if unjudged := r.exact.unjudgedAtStop(totalConsumedMocks.Map(), stopDrained); len(unjudged) > 0 {
				r.logger.Warn("worker calls of this test set recorded after its last test ended went unjudged: the set has no mappings.yaml keploy record wrote to say whether the application makes them on its own or only as it is stopped, so each counts as one its stop makes, and keploy read nothing the application consumed as it stopped, so the set's end does not require them ("+provenswitch.Env+"=1)",
					zap.String("test-set", testSetID),
					zap.String("reason", whyStopNotRead(cmdType, serveTest, composeHalted)),
					zap.Int("count", len(unjudged)),
					zap.Strings("mocks", unjudged[:min(len(unjudged), 20)]),
					zap.String("next_step", "record the test set again with "+provenswitch.Env+"=1, without --sync and with mapping on: keploy record's mappings.yaml marks the calls the application makes as it is stopped, and the set's end then requires the others"))
			}
		}
		// Under background serving what today's rule would require is said, not
		// required, from what the set's end read (its stop's drain
		// included): a background call the application stopped making is
		// not caught, and nothing waits for one still to
		// come.
		if r.exact != nil && r.exact.background && captureOpened {
			// A trailing write is required all the same (unansweredWorker),
			// and is not said here.
			trailing := r.exact.trailingWrites()
			unanswered := slices.DeleteFunc(r.exact.unansweredWorkerOf(totalConsumedMocks.Map(), stopDrained), func(n string) bool { return trailing[n] })
			if len(unanswered) > 0 {
				r.logger.Info("background recordings of this test set that its end had not read answered: proven routing neither requires nor waits for them, so a background call the application stopped making is not caught ("+provenswitch.Env+"=1)",
					zap.String("test-set", testSetID),
					zap.Int("count", len(unanswered)),
					zap.Strings("mocks", unanswered[:min(len(unanswered), 20)]),
					zap.Bool("appStoppedAndDrained", stopDrained),
					zap.String("next_step", "if the application is meant to make these calls on its own, check that it still does"))
			}
		}
		// stoppedByUser records, once the run's user has stopped it (Ctrl+C,
		// SIGTERM), that the set is USER_ABORT, and reports it. The app
		// watcher records the same, but on a goroutine of its own, after the
		// reads below may already have failed for the stop: one the stop cut
		// short is the stop's, never a set whose calls could not be read.
		//
		// The run's context, not the set's: the app watcher cancels the set's
		// once it has recorded how the app ended, and that is no user's stop.
		// An end of the set's own the watcher recorded first (the app's exit
		// in the set's last test) is kept, as a test loop's head keeps it
		// (userStop).
		stoppedByUser := func() bool {
			if !stoppedByItsUser(ctx) {
				return false
			}
			if testSetStatus == models.TestSetStatusPassed || testSetStatus == models.TestSetStatusFailed {
				testSetStatus = userStop(testSetStatus)
			}
			return true
		}
		stoppedByUser()
		// mock.real (design v14 §4, §8.2): what the set's run reached, and
		// what keploy could not capture outside its test cases.
		var realErr error
		if !r.noAgent {
			// A run with no agent (a base path) has no REAL bookkeeping.
			realRun, realErr = realclient.Run(context.WithoutCancel(runTestSetCtx), r.instrumentation, r.mockReal())
		}
		switch {
		case realErr != nil && (testSetStatus == models.TestSetStatusPassed || testSetStatus == models.TestSetStatusFailed):
			notJudged = "keploy could not read the set's mock.real destinations from its agent: " + realErr.Error()
			r.logger.Error("test-set is not judged: keploy could not read which mock.real destinations its run reached; the run goes on to the next test-set",
				zap.String("test-set", testSetID), zap.Error(realErr))
			testSetStatus = models.TestSetStatusInternalErr
			r.markNotJudged(testSetID)
		case realRun != nil:
			realListed = realListedBy(testCases, testCaseResults)
			if h, ok := r.hookImpl.(RealRunHook); ok {
				h.SetRealRun(testSetID, realRun, realListed)
			}
			if why := realSetFailure(realRun, realListed, realUsedBy(testCaseResults)); why != "" {
				realWhy = why
				r.logger.Error("test-set failed: "+why, zap.String("test-set", testSetID))
				if testSetStatus == models.TestSetStatusPassed {
					testSetStatus = models.TestSetStatusFailed
				}
			}
			// What keploy could not capture outside every test case is the
			// set's capture verdict (rule 2), with the set's other losses
			// below: it fails the set, holds the prune, and fails JUnit.
			realUncaptured = models.RealUncapturedLosses(realRun.Incomplete).Text()
		}
		// A call made after the set's last test that no mock answered is a
		// pool miss no later test takes: it fails the set, named. A call a
		// parser held for a later test that none answered is the set's too
		// (filed at this read, or at its connection's end, and kept by
		// whichever read took it: before_set_calls.go). A read that cannot
		// vouch for every such call leaves the set unjudged. Only a set with
		// a verdict to give is read: one that stopped otherwise (the app
		// halted, the user aborted, keploy failed) keeps its status.
		// And only once a test of it opened its window: before that, what
		// the agent holds is the app's startup, which the first test's read
		// hands over as the set's. A call made then that no mock answered
		// fails the set too, named, and no test (before_set_calls.go).
		//
		// A stop that came after the loop (the app exited, the user
		// stopped the run) is not in testSetStatus yet: resolveTestSetStatus
		// below takes it from getErrStatus. Such a set is not read, and a
		// read that fails because the set was stopped meanwhile (its ctx is
		// cancelled) is the stop's, not the read's: the stop is its status,
		// as before, and it is not marked not judged, which would also keep
		// the run going (abortAfterTestSet) past an app that exited.
		_, stoppedBefore := resolveTestSetStatus(cmdType, testSetStatus, getErrStatus(), nil)
		if captureOpened && !stoppedBefore && (testSetStatus == models.TestSetStatusPassed || testSetStatus == models.TestSetStatusFailed) {
			if stopAppBeforeSetEnd == nil {
				appNotStopped = whyAppNotStopped(cmdType, serveTest)
				r.logger.Warn("keploy reads the set's end with its application still running: a call it makes after this read is not judged ("+provenswitch.Env+"=1)",
					zap.String("test-set", testSetID), zap.String("reason", appNotStopped))
			}
			calls, answeredAfter, unclaimedErr := r.unclaimedCalls(runTestSetCtx)
			setAnswers = append(r.setCalls.answers(), answeredAfter...)
			if workerUnread != nil {
				notJudged = alsoNotJudged(notJudged, "keploy could not read what the test set's worker scope (the calls no test owns) answered: "+workerUnread.Error())
				r.logger.Error("test-set is not judged: keploy could not read from its agent what the calls no test owns answered; the run goes on to the next test-set ("+provenswitch.Env+"=1)",
					zap.String("test-set", testSetID), zap.Error(workerUnread))
				testSetStatus = models.TestSetStatusInternalErr
				r.markNotJudged(testSetID)
			} else if len(workerMissing) > 0 {
				derivedWhy := r.exact.stopsDerivedWhy(workerMissing)
				unclaimedReason = workerWhy(workerMissing) + derivedWhy
				ownWhy = unclaimedReason
				next := "if the application no longer makes these calls on its own, record the test set again"
				if derivedWhy != "" {
					next = "record the test set again with " + provenswitch.Env + "=1, without --sync and with mapping on: keploy record's mappings.yaml marks the calls the application makes as it is stopped, and the set's end then waits for the others"
				}
				r.logger.Error("test-set failed: "+unclaimedReason+" ("+provenswitch.Env+"=1)",
					zap.String("test-set", testSetID), zap.Strings("mocks", workerMissing),
					zap.String("next_step", next))
				if testSetStatus == models.TestSetStatusPassed {
					testSetStatus = models.TestSetStatusFailed
				}
			}
			if own := r.setCalls.failing(); len(own) > 0 {
				own = r.withSetRecordings(runTestSetCtx, testSetID, own)
				unclaimed = append(unclaimed, own...)
				if unclaimedReason != "" {
					unclaimedReason += "; "
				}
				unclaimedReason += setCallsWhy(own) + r.exact.returnedWhy(own)
				if rest := notOutsideEveryTest(own); len(rest) > 0 {
					ownWhy = joinWhy(ownWhy, setCallsWhy(rest)+r.exact.returnedWhy(rest))
				}
				r.logSetCalls(testSetID, own)
				if testSetStatus == models.TestSetStatusPassed {
					testSetStatus = models.TestSetStatusFailed
					failedBySetCalls = true
				}
			}
			if _, stopped := resolveTestSetStatus(cmdType, testSetStatus, getErrStatus(), nil); unclaimedErr != nil && runTestSetCtx.Err() != nil && (stopped || stoppedByUser()) {
				r.logger.Debug("the read of the set's end was cut short by the set's stop; the stop is its status",
					zap.String("test-set", testSetID), zap.Error(unclaimedErr))
				unclaimedErr = nil
			}
			if unclaimedErr != nil {
				notJudged = alsoNotJudged(notJudged, "keploy could not read every call the application made after the set's last test, or that a parser held for a later test, that no mock answered: "+unclaimedErr.Error())
				r.logger.Error("test-set is not judged: keploy could not read every call its application made after its last test, or that a parser held for a later test, that no mock answered; the run goes on to the next test-set",
					zap.String("test-set", testSetID), zap.Int("callsRead", len(calls)), zap.Error(unclaimedErr))
				testSetStatus = models.TestSetStatusInternalErr
				r.markNotJudged(testSetID)
			}
		}
		if len(consumedUnread) > 0 && (testSetStatus == models.TestSetStatusPassed || testSetStatus == models.TestSetStatusFailed) {
			notJudged = consumedUnreadReason(consumedUnread)
			r.logger.Error("test-set is not judged: what some of its tests consumed could not be read from keploy's agent; the run goes on to the next test-set",
				zap.String("test-set", testSetID),
				zap.Strings("tests", consumedUnread))
			testSetStatus = models.TestSetStatusInternalErr
			// Not judged, not broken: the round goes on (abortAfterTestSet).
			r.markNotJudged(testSetID)
		}
		// The set's recording lacks mocks its agent dropped after capturing
		// them: a call that found no mock may have needed one of them
		// (record_mocks_dropped.go). A set not judged already names the drop
		// in its reason too. A set that stopped otherwise (its app exited,
		// its user stopped it) keeps that status, as a set whose stop drain
		// failed does, so the run stops past an app that exited; a WARN names
		// the drop. At the set's end a status other than PASSED or FAILED is
		// such a stop (resolveTestSetStatus).
		if d := conf.RecordMocksDropped; d != nil && d.Dropped() && (len(missedTests) > 0 || len(unclaimed) > 0) {
			why := mocksDroppedWhy(d, missedTests, len(unclaimed))
			_, stopped := resolveTestSetStatus(cmdType, testSetStatus, getErrStatus(), nil)
			switch {
			case notJudged != "":
				notJudged = alsoNotJudged(notJudged, "not judged: "+why)
				r.logger.Warn(why, zap.String("test-set", testSetID), zap.String("next_step", mocksDroppedNext))
			case !stopped:
				notJudged = "not judged: " + why
				r.logger.Error("test-set is not judged: "+why+"; the run goes on to the next test-set ("+provenswitch.Env+"=1)",
					zap.String("test-set", testSetID), zap.String("next_step", mocksDroppedNext))
				testSetStatus = models.TestSetStatusInternalErr
				r.markNotJudged(testSetID)
			default:
				r.logger.Warn(why, zap.String("test-set", testSetID), zap.String("next_step", mocksDroppedNext))
			}
		}
		// The set's end had to kill the app it stopped (it had not exited
		// when the stop's grace ran out): what the app would have done as
		// it stopped is not known, so neither is the set's verdict.
		if stopKilled != "" && (testSetStatus == models.TestSetStatusPassed || testSetStatus == models.TestSetStatusFailed || notJudged != "") {
			notJudged = alsoNotJudged(notJudged, "not judged: "+stopKilled+", and what it would have done as it stopped is not known")
			r.logger.Error("test-set is not judged: keploy had to kill the application it stopped at the set's end; the run goes on to the next test-set ("+provenswitch.Env+"=1)",
				zap.String("test-set", testSetID), zap.String("reason", stopKilled),
				zap.String("next_step", "make the application exit promptly on SIGINT (a shutdown that waits on something slow or that never comes, a handler that ignores it), then run the test-set again"))
			testSetStatus = models.TestSetStatusInternalErr
			r.markNotJudged(testSetID)
		}
		// What the app consumed as the set's end stopped it could not be
		// read: what was learned on it cannot be vouched for. A set that
		// stopped otherwise (the app halted, the user aborted) keeps that
		// status, as the read of its calls after the last test does.
		if _, stopped := resolveTestSetStatus(cmdType, testSetStatus, getErrStatus(), nil); consumedAtStopUnread != nil && !stopped && !stoppedByUser() &&
			(testSetStatus == models.TestSetStatusPassed || testSetStatus == models.TestSetStatusFailed || notJudged != "") {
			notJudged = alsoNotJudged(notJudged, "not judged: keploy could not read from its agent what the application consumed as the set's end stopped it: "+consumedAtStopUnread.Error())
			r.logger.Error("test-set is not judged: keploy could not read what its application consumed as it was stopped at the set's end; the run goes on to the next test-set ("+provenswitch.Env+"=1)",
				zap.String("test-set", testSetID), zap.Error(consumedAtStopUnread),
				zap.String("next_step", "check the agent's log for why the read failed, then run the test-set again"))
			testSetStatus = models.TestSetStatusInternalErr
			r.markNotJudged(testSetID)
		}
		if len(variablesUnjudged) > 0 && (testSetStatus == models.TestSetStatusPassed || testSetStatus == models.TestSetStatusFailed || notJudged != "") {
			notJudged = alsoNotJudged(notJudged, variablesUnjudgedReason(variablesUnjudged, variablesWhy[variablesUnjudged[0]]))
			r.logger.Error("test-set is not judged: keploy could not check what some of its tests captured against what their dependency calls carried; the run goes on to the next test-set",
				zap.String("test-set", testSetID),
				zap.Strings("tests", variablesUnjudged))
			testSetStatus = models.TestSetStatusInternalErr
			r.markNotJudged(testSetID)
		}
	}
	// With the proven switch off nothing else reads what the application
	// consumed after the set's last read: the last test's publish made after
	// it answered (its own by the release rule), or what a last test that got
	// no answer consumed without overlap sharing, an earlier test's carry-over
	// among it. Read now, before the prune and the
	// mapping, as the set's own, as the switch's stop drain is read: counted
	// as consumed (so the prune keeps what was consumed, and a flagged mock
	// whatever the verdict, keepWhateverTheVerdict), and its flagged mocks
	// given to their owners by the release rule (mapDrained), so no such owner
	// is taken for a test that consumed nothing. A read that fails leaves no
	// test an empty entry (the mapping write). The next set's setup drain no
	// longer reads this set's tail as its own.
	if !provenswitch.On() && r.instrument && r.mocksDependencies() {
		drainCtx, cancelDrain := context.WithTimeout(ctx, setEndDrainBudget)
		// Marked as the set's end read: the agent first moves the run's
		// place to the set's end, so an answer recorded after the set's last
		// test that ran is written now, not at the next set's staging
		// (models.WithSetEndRead). It is the switch-off run's last read of
		// the set; under the switch unclaimedCalls makes that read.
		late, lateErr := r.hookImpl.GetConsumedMocks(models.WithSetEndRead(drainCtx))
		cancelDrain()
		if lateErr != nil {
			if unreadDrain == "" {
				unreadDrain = "what the application consumed after the set's last read"
			}
		} else {
			r.exact.noteUncertainAnswersNamed(late)
			late = stripNoticeOnlyMocks(late)
			for _, m := range late {
				totalConsumedMocks.Set(m)
				allConsumedAcrossCycles[m.Name] = m
			}
			notePIIMaskedConsumed(late)
			r.exact.notePIIMaskedRelaxedNamed(late)
			carryAttr.keepWhateverTheVerdict(passingTotalConsumedMocks, "", late)
			carryAttr.mapDrained(actualTestMockMappings, passingTotalConsumedMocks, late)
		}
	}
	// With the proven switch off nothing read either what the application
	// missed after the set's last test: it is read for the set's report
	// alone (readAfterLastTest), since none of it fails the set; after the
	// read above, at which the agent writes the answers held for the set's
	// end, so it takes the calls they make. Only once a test of it opened its
	// window, as under the switch: before that, what the agent holds is the
	// application's start-up, which no test's read took. An application
	// keploy stops before the set's report (stopForSetEndRead) is stopped
	// after the set's post-script, which runs with it up, and the read waits
	// for that stop, so it takes the calls the application makes as it
	// stops: it is made just before the report, below. One keploy stops only
	// later (one --keep-app-alive keeps for a later set, one keploy did not
	// start) is read here, with it running.
	stopForRead := r.stopForSetEndRead(stopAppBeforeReport)
	if !provenswitch.On() && captureOpened && stopForRead == nil {
		readCtx, cancelRead := context.WithTimeout(ctx, setEndDrainBudget)
		r.readAfterLastTest(readCtx, testSetID)
		cancelRead()
	}
	if conf.PostScript != "" {
		//Execute the Post-script after each test-set if provided
		script := utils.NewAppCommand(conf.PostScript)
		r.logger.Info("Running Post-script", zap.Inline(script), zap.String("test-set", testSetID))
		utils.LogWholeCommand(r.logger, "script", script)
		err = r.executeScript(runTestSetCtx, conf.PostScript)
		if err != nil {
			return models.TestSetStatusFaultScript, fmt.Errorf("failed to execute post-script: %w", err)
		}
	}

	riskHigh, riskMed, riskLow := 0, 0, 0
	for _, tr := range testCaseResults {
		if tr.Status == models.TestStatusFailed && tr.Result.FailureInfo.Risk != models.None {
			switch tr.Result.FailureInfo.Risk {
			case models.High:
				riskHigh++
			case models.Medium:
				riskMed++
			case models.Low:
				riskLow++
			}
		}
	}

	// Checking errors for final iteration
	// Checking for errors in the loop
	if loopErr != nil && !errors.Is(loopErr, context.Canceled) {
		if resolvedStatus, ok := resolveTestSetStatus(cmdType, testSetStatus, getErrStatus(), loopErr); ok {
			testSetStatus = resolvedStatus
		} else {
			internalFailure = loopErr
			testSetStatus = models.TestSetStatusInternalErr
		}
	} else if resolvedStatus, ok := resolveTestSetStatus(cmdType, testSetStatus, getErrStatus(), nil); ok {
		testSetStatus = resolvedStatus
	}
	// A set its user stopped is USER_ABORT, whatever the switch, however its
	// test loop ended: a stop during its last test leaves no next test for
	// the loop to stop before, and the app watcher's USER_ABORT may not be
	// recorded yet (runEnded). Under the switch stoppedByUser has done
	// this already. A set an end of its own ended first keeps that end
	// (userStop), as resolveTestSetStatus has given it. So does a set in
	// whose last test the application kept across the sets exited: the
	// set's watch may not have recorded that exit yet either (runEnded).
	if testSetStatus == models.TestSetStatusPassed || testSetStatus == models.TestSetStatusFailed {
		if status, ended := runEnded(testSetStatus); ended {
			testSetStatus = status
		}
	}

	// A test whose unmatched calls could not all be read has no verdict, so its
	// set has none either: neither PASSED nor FAILED, and nothing a judge may
	// read as either (proven switch). A set already not judged for what its
	// tests consumed says both.
	// So has one whose capture could not be told (proven switch).
	if uncapturable, lost := testsKeployCannotCapture(testCaseResults); len(uncapturable) > 0 && (testSetStatus == models.TestSetStatusPassed || testSetStatus == models.TestSetStatusFailed || notJudged != "") {
		what := lost.NotJudgedText()
		notJudged = alsoNotJudged(notJudged, notCapturableReason(uncapturable, what))
		r.logger.Error("test-set is not judged: while some of its tests ran, the application called what keploy cannot capture, a TLS client abandoned its handshake, the kernel dropped connection attempts at keploy's proxy listener, the Docker daemon did not answer keploy's read of a container a call reached, or keploy's agent had been started again under the running application ("+provenswitch.Env+"=1)",
			zap.String("test-set", testSetID),
			zap.Strings("tests", uncapturable),
			zap.String("reason", lost.NotJudgedLogText()),
			zap.String("next_step", lost.NotJudgedRemedy()+", then run the test-set again"))
		testSetStatus = models.TestSetStatusInternalErr
		r.markNotJudged(testSetID)
	}
	if unreadCapture := testsWithUnreadCapture(testCaseResults); len(unreadCapture) > 0 && (testSetStatus == models.TestSetStatusPassed || testSetStatus == models.TestSetStatusFailed || notJudged != "") {
		notJudged = alsoNotJudged(notJudged, unreadCaptureReason(unreadCapture))
		r.logger.Error("test-set is not judged: keploy could not read whether its agent captured every call while some of its tests ran; the run goes on to the next test-set",
			zap.String("test-set", testSetID),
			zap.Strings("tests", unreadCapture),
			zap.String("next_step", "check the agent's log for why its count could not be read, then run the test-set again"))
		testSetStatus = models.TestSetStatusInternalErr
		r.markNotJudged(testSetID)
	}
	if heldOpen := testsWithStreamsHeldOpen(testCaseResults); len(heldOpen) > 0 && (testSetStatus == models.TestSetStatusPassed || testSetStatus == models.TestSetStatusFailed || notJudged != "") {
		// A test whose app kept its stream open on keepalives, past the
		// recording or short of it, has no verdict, so neither has its
		// set (row W1).
		notJudged = alsoNotJudged(notJudged, streamsHeldOpenReason(heldOpen))
		r.logger.Error("test-set is not judged: the app kept its stream open on keepalives in some of its tests, past the end of its recording or with the rest of it not coming; the run goes on to the next test-set",
			zap.String("test-set", testSetID),
			zap.Strings("tests", heldOpen),
			zap.String("next_step", streamsHeldOpenRemedy+", then run the test-set again"))
		testSetStatus = models.TestSetStatusInternalErr
		r.markNotJudged(testSetID)
	}
	if stalledAnswers := testsWithStalledAnswers(testCaseResults); len(stalledAnswers) > 0 && (testSetStatus == models.TestSetStatusPassed || testSetStatus == models.TestSetStatusFailed || notJudged != "") {
		// A test whose exchange ended with nothing of its answer to
		// compare has no verdict, so neither has its set (rule 15).
		notJudged = alsoNotJudged(notJudged, stalledAnswersReason(stalledAnswers))
		r.logger.Error("test-set is not judged: the app never answered some of its tests, sent nothing past an answer's headers, or never took a whole request, before keploy's stall bound passed or its keepalives showed it stalled; the run goes on to the next test-set",
			zap.String("test-set", testSetID),
			zap.Strings("tests", stalledAnswers),
			zap.String("next_step", stalledAnswersRemedy+", then run the test-set again"))
		testSetStatus = models.TestSetStatusInternalErr
		r.markNotJudged(testSetID)
	}
	unreadMisses := testsWithUnreadMisses(testCaseResults)
	if len(unreadMisses) > 0 && (testSetStatus == models.TestSetStatusPassed || testSetStatus == models.TestSetStatusFailed || notJudged != "") {
		notJudged = alsoNotJudged(notJudged, unreadMissesReason(unreadMisses))
		r.logger.Error("test-set is not judged: the calls some of its tests made that no mock answered could not all be read from keploy's agent; the run goes on to the next test-set",
			zap.String("test-set", testSetID),
			zap.Strings("tests", unreadMisses),
			zap.String("next_step", "check the agent's log for why the read was incomplete, then run the test-set again"))
		testSetStatus = models.TestSetStatusInternalErr
		r.markNotJudged(testSetID)
	}

	// A hook that could not read what the set's tests read (its recordings'
	// sealed values, say) says the set could not be checked, and why
	// (UncheckedHook). Under the proven switch a set with a verdict to give,
	// or one not judged already (an application that never got ready among
	// them), is not judged for it. Any other (the switch off, or a set that
	// halted, was stopped or faulted) keeps its status, and its report gives
	// the reason first (uncheckedFirst). Either way nothing of the run is
	// written back to the recording: no prune, no mappings.yaml, nothing
	// learned (below).
	unchecked := r.hookUnchecked(testSetID)
	uncheckedFirst := ""
	switch {
	case unchecked == "":
	case provenswitch.On() && (testSetStatus == models.TestSetStatusPassed || testSetStatus == models.TestSetStatusFailed || notJudged != "" || notReady != ""):
		notJudged = alsoNotJudged(notJudged, "not judged: "+unchecked)
		r.logger.Error("test-set is not judged: keploy could not read all its tests read, so it could not check them; the run goes on to the next test-set",
			zap.String("test-set", testSetID),
			zap.String("reason", unchecked))
		testSetStatus = models.TestSetStatusInternalErr
		r.markNotJudged(testSetID)
	default:
		uncheckedFirst = unchecked
		r.logger.Warn("keploy could not check every test of the test-set: it could not read all they read; the set keeps its status, and its report says why",
			zap.String("test-set", testSetID),
			zap.String("status", string(testSetStatus)),
			zap.String("reason", unchecked))
	}

	// An application that never got ready ran no test: the set is not judged,
	// saying why first.
	if notReady != "" {
		if notJudged == "" {
			notJudged = "not judged: " + notReady
		} else {
			notJudged = "not judged: " + notReady + "; " + notJudged
		}
		msg := "test-set is not judged: its application never got ready, so keploy fired none of its tests; the run goes on to the next test-set"
		if provenswitch.On() {
			msg += " (" + provenswitch.Env + "=1)"
		}
		r.logger.Error(msg,
			zap.String("test-set", testSetID),
			zap.String("reason", models.HostsInText(ctx, notReady, r.readyHostsOf(testSetID)...)),
			zap.String("next_step", "start the application so that it listens where the set's first test dials (or answers its --health-url), see its logs in this report for why it did not, then run the test-set again"))
		testSetStatus = models.TestSetStatusInternalErr
		r.markNotJudged(testSetID)
		r.markNeverReady(testSetID)
		r.markNeverReadyReason(testSetID, notReady)
	}
	// A test case keploy did not begin on its agent stopped the set before
	// it. When that left the set keploy's own failure (INTERNAL_ERR), the
	// set is not judged, saying why, and the run goes on to the next set
	// (abortAfterTestSet). A set the app's halt failed keeps the app's
	// status.
	if notBegun != nil && testSetStatus == models.TestSetStatusInternalErr {
		r.logNotBegun(testSetID, notBegun)
		notJudged = alsoNotJudged(notJudged, "not judged: "+notBegun.Error())
		r.markNotJudged(testSetID)
	}
	if midSetReplacedErr != nil && testSetStatus == models.TestSetStatusInternalErr {
		notJudged = alsoNotJudged(notJudged, "not judged: "+midSetReplacedErr.Error())
		r.markNotJudged(testSetID)
	}

	appFailure := getLastAppErr()
	r.setAppExit = appFailure
	appLogs := appFailure.AppLogs

	// A set that stopped part-way is not a pass. scoredNothing below catches
	// only the all-or-nothing case: with at least one test scored, its four-zero
	// predicate is false, and because a failure would have taken the `default`
	// arm of the scoring switch, an all-passing or all-obsolete partial run kept
	// its PASSED status. The report then showed the gap and still called it
	// green — `Total tests: 4, passed 2, failed 0` — so the natural reading was
	// that two tests were skipped for some legitimate reason (#4618).
	//
	// APP_FAULT rather than FAILED for the same reason scoredNothing picks it:
	// no test failed, so calling the set FAILED sends someone looking for a
	// failing assertion that does not exist. It is also a status
	// shouldIncludeAppLogs carries logs for, and describeTestSetFailure now
	// gives this case its own wording rather than blaming an application that
	// is usually still running.
	//
	// Known cost, accepted: shouldAbortTestRun(APP_FAULT) is true off compose,
	// so the remaining test-sets are skipped rather than run. That is the same
	// consequence scoredNothing's doc refuses for an all-obsolete set, and the
	// reasoning differs because the situation does: an all-obsolete set ran and
	// answered, while this one stopped for a reason that is very unlikely to be
	// specific to this test-set — a replaced agent stays replaced. Continuing
	// would spend the remaining sets producing failures with the same cause.
	// The exit code is non-zero either way; what is lost is per-set detail.
	//
	// Guarded on PASSED so it only ever adds information: a set already carrying
	// a more specific verdict — FAILED, USER_ABORT, whatever resolveTestSetStatus
	// chose, or the INTERNAL_ERR a later insert failure sets — keeps it.
	// Whether the downgrade below actually fired — NOT merely whether the run
	// stopped early. The two are different for every early exit that already
	// had an honest diagnosis, and the reason string keys off this one.
	//
	// An app that OOM-kills after test 2 of 10 sets APP_HALTED via the app-error
	// channel and breaks the loop, so stoppedEarly is true there too. Handing
	// that to describeTestSetFailure replaced "application stopped during
	// replay" with "check keploy's own logs for why the run ended early" —
	// deleting the correct diagnosis for a plain app crash, on the most common
	// way APP_HALTED is reached with results present.
	//
	// A set FAILED only for the test cases it selected that are not on disk
	// is downgraded too: those were never part of the run, so they do not
	// change what its stop says of it. Its reason still names them first
	// (describeTestSetFailure), and their rows stay FAILED.
	partialRunDowngrade := stoppedEarly && (testSetStatus == models.TestSetStatusPassed ||
		failedForNotFoundAlone(testSetStatus, failure, len(missing), realWhy, unclaimedReason))
	if stoppedEarly {
		// Logged whenever the run stopped early, not only when that changed the
		// status: a set that stopped early AND failed a test is still a set
		// whose remaining tests were never verified.
		const stoppedEarlyMsg = "test-set stopped before running every test; treat the tests missing from the totals as unverified, not as skipped"
		fields := []zap.Field{
			zap.String("test-set", testSetID),
			zap.Int("test-cases-loaded", testCasesCount),
			zap.Int("passed", success), zap.Int("failed", failure), zap.Int("obsolete", obsolete),
			zap.Bool("refusing-to-report-as-passed", partialRunDowngrade),
		}
		// A run with no agent has no application logs in its report: keploy
		// did not start the app. Its user stopping it is not an error, and
		// anything else that ended its context from above (ctx, which this
		// test set never cancels itself) has a cause to show.
		switch {
		case r.noAgent && testSetStatus == models.TestSetStatusUserAbort:
			r.logger.Info(stoppedEarlyMsg, append(fields,
				zap.String("next_step", "the run was stopped (Ctrl+C or SIGTERM): run it again to verify the rest"))...)
		case r.noAgent && ctx.Err() != nil:
			r.logger.Error(stoppedEarlyMsg, append(fields,
				zap.NamedError("cause", context.Cause(ctx)),
				zap.String("next_step", "the run's context ended before its tests did, for the cause given: give whatever runs keploy a longer deadline, or see why it ended the run"))...)
		case r.noAgent:
			r.logger.Error(stoppedEarlyMsg, append(fields,
				zap.String("next_step", "the run ended early rather than completing: the errors logged before this say why"))...)
		default:
			r.logger.Error(stoppedEarlyMsg, append(fields,
				zap.String("next_step", "the run ended early rather than completing: check the application logs in this report for why"))...)
		}
	}
	if partialRunDowngrade {
		testSetStatus = models.TestSetStatusFaultUserApp
	}

	// APP_FAULT rather than FAILED, because no test failed (see scoredNothing):
	// describeTestSetFailure already renders this exact case as "application
	// startup failed — check application logs", and shouldIncludeAppLogs
	// attaches those logs, which is what someone looking at an empty run needs.
	if scoredNothing(testSetStatus, testCasesCount, success, failure, ignored, obsolete) {
		r.logger.Error("test-set produced no results at all; refusing to report it as passed",
			zap.String("test-set", testSetID),
			zap.Int("test-cases-loaded", testCasesCount),
			zap.String("next_step", "nothing was verified by this run: check the application logs in this report, and — if a selected-test list is configured — that its names still match test cases in this set"))
		testSetStatus = models.TestSetStatusFaultUserApp
	}

	// A process the agent could not track -- the kernel refused it a place in
	// its PID map -- made calls that were not mocked and reached the real
	// dependency, so this test set's verdict was not reached against the
	// recording. FAILED when it would have passed; a status that already says
	// something went wrong keeps it. Either way the report says why first,
	// and what the tests consumed is no basis for the prune or for
	// mappings.yaml below: the mocks of those calls were consumed by nobody.
	//
	// A count that could not be read (pidMapVerdict.unverified) changes no
	// status, but holds the prune and mappings.yaml the same way: a consumed
	// set nothing shows is complete is no basis for deleting recorded mocks.
	pidVerdict := r.pidMapCaptureIncomplete(ctx, testSetID)
	captureIncomplete, captureUnverified := pidVerdict.incomplete, pidVerdict.unverified
	var captureWarnings []string
	if dnsNotice := r.dnsSlotOverflowNotice(ctx, testSetID); dnsNotice != "" {
		captureWarnings = append(captureWarnings, dnsNotice)
	}
	if legacyNotice := r.exactLegacyWarning(); legacyNotice != "" {
		captureWarnings = append(captureWarnings, legacyNotice)
	}
	if piiNotice := r.piiMaskedStrictNotice(piiMaskedAnswerServed); piiNotice != "" {
		captureWarnings = append(captureWarnings, piiNotice)
		r.logger.Info("test-set replay relaxed strict matching after a PII-masked answer",
			zap.String("test-set", testSetID),
			zap.String("notice", piiNotice))
	}
	if overlapNotice != "" {
		captureWarnings = append(captureWarnings, overlapNotice)
		r.logger.Info(overlapNotice, zap.String("test-set", testSetID))
	}
	// captureUnverifiedLog is captureUnverified as a log line carries it: a
	// loss's hosts by their shape (models.CaptureLosses.NotJudgedLogText).
	captureUnverifiedLog := captureUnverified
	// Under the proven switch, what the agent lost after this set's last
	// per-test read is the set's own, charged to none of its tests: the set
	// fails with it, and it holds the prune and mappings.yaml, as above. The
	// next test set's tests count from here, and so does an application the
	// next set starts anew (appStartsAnew).
	// What its tests were charged of the application's processes from before
	// it began is said with why the application ran on into it: read before
	// the set's end moves the mark.
	var carriedIn string
	if carried := r.appLossesCarriedIn(); len(carried) > 0 {
		carriedIn = appLossesCarriedInReason(carried, r.lossAppKept)
		r.logger.Error("test-set failed: a process of the application's that keploy could not capture before this test-set began runs on in it, and taints its tests ("+provenswitch.Env+"=1)",
			zap.String("test-set", testSetID),
			zap.String("lost", carried.LogText()),
			zap.String("why", r.lossAppKept),
			zap.String("next_step", "see the earlier test-set's report for where it was lost; each test charged with it says what to do"))
	}
	// The set's application stopped at its end (stopAppBeforeSetEnd): what
	// its stop's closes lost is counted before the set's reads below, so it
	// is the set's, never a later set's.
	var drainErr error
	if stopAppBeforeSetEnd != nil {
		drainErr = r.drainCaptureLosses(context.WithoutCancel(ctx))
	}
	late, lateErr := r.endCaptureLosses(context.WithoutCancel(ctx))
	// What a cut-short end owned that its loss was counted for after the
	// end: named in its test case's report, or the set's (applyOwnedLosses).
	r.takeOwnedLosses(context.WithoutCancel(ctx))
	ownedBySet, ownedErr := r.applyOwnedLosses(testCaseResults)
	ownedApplied = true
	late = append(late, ownedBySet...)
	if lateErr == nil {
		lateErr = ownedErr
	}
	if lateErr == nil {
		lateErr = drainErr
	}
	// A call keploy cannot capture at all (decision 20) is no loss of what it
	// saw: below, it leaves the set without a verdict, never failed.
	lateJudged, lateNotJudged := late.Split()
	for _, t := range []string{carriedIn, lateJudged.Text(), realUncaptured} {
		if t == "" {
			continue
		}
		if captureIncomplete == "" {
			captureIncomplete = t
		} else {
			captureIncomplete += "; " + t
		}
	}
	if lateErr != nil && captureIncomplete == "" && captureUnverified == "" {
		captureUnverified = models.CaptureLossesUnverified(lateErr)
		captureUnverifiedLog = captureUnverified
	}
	// A call keploy cannot capture at all after the set's last test
	// (decision 20): the set has no verdict, as one whose count is lost.
	if t := lateNotJudged.NotJudgedText(); t != "" && captureIncomplete == "" && captureUnverified == "" {
		captureUnverified, captureUnverifiedLog = t, lateNotJudged.NotJudgedLogText()
	}
	if captureIncomplete != "" && testSetStatus == models.TestSetStatusPassed {
		testSetStatus = models.TestSetStatusFailed
	}

	// A wrong answer demoted to OBSOLETE (switch off) has no verdict
	// (FailureInfo.MappingStale). A set that would read PASSED for it has
	// none either: never the silent pass it was (false-pass row 0). One that
	// has a verdict of its own keeps it, and its reason names the tests not
	// judged: a FAILED test failed whatever another's mapping says, a set that
	// stopped part-way (APP_FAULT, above) says so first, and so does one whose
	// calls reached a real dependency (captureIncomplete, just above). Placed
	// after those, so none is replaced by a remedy that re-records over it.
	staleMapping := testsWithStaleMapping(testCaseResults)
	// What record's full round learned, read before any test's verdict is
	// taken: a test whose learning keploy does not keep (its agent did not
	// say it read the test case's request) may have passed on that learning
	// alone, so it has no verdict (FailureInfo.LearningNotKept), said on its
	// row. A round a hook says could not read all its tests read keeps
	// nothing (below), and marks no test for it: its set is not judged
	// already, or keeps a status that says more.
	learnKeeps := r.learning() && r.instrument && unchecked == ""
	var learnedKept map[string]models.MockState
	var learningNotKeptBy, learningNotKeptFrom map[string][]string
	var learningNotKeptTests []string
	if learnKeeps {
		// A set that ran retry cycles keeps what its first cycle learned
		// (firstCycleLearned): a later cycle's state of a mock carries
		// nothing learned, and would take the first cycle's place.
		learnFrom := allConsumedAcrossCycles
		if firstCycleLearned != nil {
			learnFrom = firstCycleLearned
		}
		learnedKept, learningNotKeptBy, learningNotKeptFrom = r.readLearning(testSetID, r.exact.stripUnresolved(learnFrom), consumers)
		learningNotKeptTests = markLearningNotKept(testCaseResults, learningNotKeptBy, learningNotKeptFrom, r.requestsUnread.agentVersion())
	}
	// A test that consumed a mock a parser learned on after the set's learn
	// step ended (a retry cycle, the streaming pass after the first run) has
	// no verdict either: nothing keeps that learning, and its run leaned on
	// it (MockState.LearnedAfterEnd).
	learnedLateTests := markLearnedAfterEnd(testCaseResults, learnedLate)
	// What of the set has no verdict, whatever the set's status: Start's
	// exit code reads it for a set its user's stop took to USER_ABORT, where
	// none of the rules here and below leaves it not judged (OBS-ctrlc).
	r.markNoVerdict(testSetID, testsWithNoVerdict(testCaseResults))
	staleWhy, staleOnly := "", ""
	if len(staleMapping) > 0 {
		if testSetStatus == models.TestSetStatusPassed || notJudged != "" {
			why := staleMappingReason(staleMapping)
			if notJudged == "" {
				staleOnly = why
			}
			notJudged = alsoNotJudged(notJudged, why)
			r.logger.Error("test-set is not judged: some of its tests answered differently from their recording while the dependency calls they made diverged from their recorded mapping, so keploy cannot tell a regression from a stale mapping; the run goes on to the next test-set",
				zap.String("test-set", testSetID),
				zap.Strings("tests", staleMapping),
				zap.String("next_step", models.MappingStaleRemedy))
			testSetStatus = models.TestSetStatusInternalErr
			r.markNotJudged(testSetID)
		} else {
			staleWhy = staleMappingNote(staleMapping)
			r.logger.Error("some tests of the test-set are not judged: they answered differently from their recording while the dependency calls they made diverged from their recorded mapping, so keploy cannot tell a regression from a stale mapping; the set keeps its own status",
				zap.String("test-set", testSetID),
				zap.String("status", string(testSetStatus)),
				zap.Strings("tests", staleMapping),
				zap.String("next_step", models.MappingStaleRemedy))
		}
	}
	// A test whose learning keploy did not keep has no verdict (above). A
	// set that would read PASSED for it has none either: its tests may have
	// passed on what was not kept. One with a verdict of its own keeps it (a
	// FAILED test failed whatever was learned beside it), and its reason
	// names the tests not judged, as for a stale mapping.
	if len(learningNotKeptTests) > 0 {
		if testSetStatus == models.TestSetStatusPassed || notJudged != "" {
			notJudged = alsoNotJudged(notJudged, learningNotKeptReason(learningNotKeptTests, r.requestsUnread.agentVersion()))
			r.logger.Error("test-set is not judged: keploy did not keep what its agent learned for some of its tests, which may have passed on it alone; the run goes on to the next test-set",
				zap.String("test-set", testSetID),
				zap.Strings("tests", learningNotKeptTests),
				zap.String("next_step", learningNotKeptRemedy()))
			testSetStatus = models.TestSetStatusInternalErr
			r.markNotJudged(testSetID)
		} else {
			staleWhy = joinNotes(staleWhy, learningNotKeptNote(learningNotKeptTests, r.requestsUnread.agentVersion()))
			r.logger.Error("some tests of the test-set are not judged: keploy did not keep what its agent learned for them, and they may have passed on it alone; the set keeps its own status",
				zap.String("test-set", testSetID),
				zap.String("status", string(testSetStatus)),
				zap.Strings("tests", learningNotKeptTests),
				zap.String("next_step", learningNotKeptRemedy()))
		}
	}
	// So for a test that consumed what a parser learned after the learn
	// step ended (above).
	if len(learnedLateTests) > 0 {
		if testSetStatus == models.TestSetStatusPassed || notJudged != "" {
			notJudged = alsoNotJudged(notJudged, "not judged: "+learnedAfterEndNote(learnedLateTests))
			r.logger.Error("test-set is not judged: a parser learned on mocks some of its tests consumed after the set's learn step ended, which keploy does not keep, and they may have passed on it alone; the run goes on to the next test-set",
				zap.String("test-set", testSetID),
				zap.Strings("tests", learnedLateTests),
				zap.String("next_step", learnedAfterEndRemedy))
			testSetStatus = models.TestSetStatusInternalErr
			r.markNotJudged(testSetID)
		} else {
			staleWhy = joinNotes(staleWhy, learnedAfterEndNote(learnedLateTests))
			r.logger.Error("some tests of the test-set are not judged: a parser learned on mocks they consumed after the set's learn step ended, which keploy does not keep, and they may have passed on it alone; the set keeps its own status",
				zap.String("test-set", testSetID),
				zap.String("status", string(testSetStatus)),
				zap.Strings("tests", learnedLateTests),
				zap.String("next_step", learnedAfterEndRemedy))
		}
	}
	// Under the proven switch the set is judged only if one agent process
	// answered for all of it (watchAgent). Read here, after the set's last
	// read of its agent (the losses after its last test, above): an agent
	// started again in its place answered those reads holding none of what
	// the one before saw, so the set has no verdict, as one whose evidence
	// could not be read. Before the capture check below, which then does not
	// take the set for unjudged on its capture count alone.
	if agentWatch != nil && (testSetStatus == models.TestSetStatusPassed || testSetStatus == models.TestSetStatusFailed || notJudged != "") {
		if rep, replaced := agentWatch.Replacement(); replaced {
			notJudged = alsoNotJudged(notJudged, agentReplacedReason(rep))
			r.logger.Error("test-set is not judged: keploy's agent was started again while the test-set ran, and what the agent before saw is lost; the run goes on to the next test-set ("+provenswitch.Env+"=1)",
				zap.String("test-set", testSetID),
				zap.String("agentProcess", rep.First),
				zap.String("startedAgainAs", rep.Next),
				zap.String("next_step", "find why the agent restarted (its container's restart count, an OOM kill, its log), then run the test-set again"))
			testSetStatus = models.TestSetStatusInternalErr
			r.markNotJudged(testSetID)
		}
	}
	// Under the proven switch a set whose capture could not be verified has
	// no verdict, as one whose evidence could not be read: neither PASSED nor
	// FAILED. With the switch off it keeps its status (no flag of keploy test
	// asks for more), with the holds below.
	// unverifiedNotJudged: the set is INTERNAL_ERR for this alone, which the
	// prune below names as capture_unverified, not as keploy's own loss.
	unverifiedNotJudged := false
	if captureUnverified != "" && provenswitch.On() &&
		(testSetStatus == models.TestSetStatusPassed || testSetStatus == models.TestSetStatusFailed || notJudged != "") {
		unverifiedNotJudged = testSetStatus != models.TestSetStatusInternalErr
		notJudged = alsoNotJudged(notJudged, captureUnverified)
		r.logger.Error("test-set is not judged: keploy could not read whether its agent captured every call the application made; the run goes on to the next test-set ("+provenswitch.Env+"=1)",
			zap.String("test-set", testSetID), zap.String("reason", captureUnverifiedLog),
			zap.String("next_step", "check the agent's log for why its count could not be read, then run the test-set again"))
		testSetStatus = models.TestSetStatusInternalErr
		r.markNotJudged(testSetID)
	}
	// The report says what the capture check found (the founder rule: capture
	// is never silent). "incomplete" also fails the set, above; "unverified"
	// leaves the verdict as decided and only records that it is unconfirmed.
	var captureVerification *models.CaptureVerification
	switch {
	case captureIncomplete != "":
		captureVerification = &models.CaptureVerification{Status: models.CaptureIncompleteStatus, Reason: captureIncomplete}
	case captureUnverified != "":
		captureVerification = &models.CaptureVerification{Status: models.CaptureUnverifiedStatus, Reason: captureUnverified}
	}
	// Under the proven switch a set none of whose tests got a verdict, its
	// tests IGNORED, verified nothing, and is IGNORED, as a set the run skips
	// whole is, not PASSED. Last, so a status that says more (FAILED, not
	// judged, a partial run) keeps its place.
	if everyTestIgnored(testSetStatus, success, failure, obsolete, ignored) {
		r.logger.Warn("nothing in the test-set was verified: no test of it got a verdict (passed, failed or obsolete), and the ignored count says how many were ignored; it is reported IGNORED, not PASSED ("+provenswitch.Env+"=1)",
			zap.String("test-set", testSetID),
			zap.Int("ignored", ignored),
			zap.String("next_step", "its tests were skipped by the run's ignore list or set IGNORED by a before-test-result hook; the set is verified only when at least one of its tests runs and is not ignored"))
		testSetStatus = models.TestSetStatusIgnored
	}

	// Capture recent app logs before stopBeforeSetEndRead stops the container
	// when logs will be included or setCalls already holds a Late call.
	stoppedBeforeLate := false
	if !provenswitch.On() && captureOpened && stopForRead != nil {
		hadLateBeforeStop := r.setCalls.hasLate()
		if appLogs == "" && appLogsBeforeStop == "" && !composeHalted &&
			(shouldIncludeAppLogs(testSetStatus) || hadLateBeforeStop) {
			logCtx, cancelLogs := context.WithTimeout(context.WithoutCancel(runTestSetCtx), 10*time.Second)
			appLogsBeforeStop = r.instrumentation.GetRecentAppLogs(logCtx)
			cancelLogs()
		}
		r.stopBeforeSetEndRead(stopForRead)
		stoppedBeforeLate = !hadLateBeforeStop
		if !composeHalted {
			readCtx, cancelRead := context.WithTimeout(ctx, setEndDrainBudget)
			if r.readAfterLastTest(readCtx, testSetID) {
				testSetStatus = cutReadStatus(testSetStatus)
			}
			cancelRead()
		}
	}
	// Under exact matching with the proven switch off, a call with a proven
	// ArrivalAt strictly before its test's response (outside clock uncertainty)
	// whose recorded counterpart differed in a real value still fails a judged
	// set (PASSED/FAILED) even if keploy decided it late in a later window.
	// Everything without ArrivalAt or inside clock uncertainty is listed only.
	var lateFailOwners []string
	var lateFailCount int
	if !provenswitch.On() && r.exactServing() && r.exact != nil && !anyConsumedFetchErr && captureOpened &&
		(testSetStatus == models.TestSetStatusPassed || testSetStatus == models.TestSetStatusFailed) {
		if lateFail := r.setCalls.failingBeforeResponseForPlan(r.exact, totalConsumedMocks.Map(), mockLookup, true); len(lateFail) > 0 {
			lateFail = r.withSetRecordings(context.WithoutCancel(runTestSetCtx), testSetID, lateFail)
			unclaimed = append(unclaimed, lateFail...)
			why := setCallsWhy(lateFail) + r.exact.returnedWhy(lateFail)
			if failure == 0 {
				why += " (no single test is counted in Failure)"
			}
			unclaimedReason = joinWhy(unclaimedReason, why)
			r.logSetCalls(testSetID, lateFail)
			lateFailCount = len(lateFail)
			for _, c := range lateFail {
				owner := c.MadeIn
				if owner == "" {
					owner = c.TrailsOf
				}
				if owner != "" {
					lateFailOwners = appendOnce(lateFailOwners, owner)
				}
			}
			if testSetStatus == models.TestSetStatusPassed {
				testSetStatus = models.TestSetStatusFailed
				failedBySetCalls = true
			}
		}
	}

	// Snapshot this set's plan and consumption so any earlier-set call from
	// this set read during a later set applies the same counterpart gate.
	if r.exact != nil && !anyConsumedFetchErr {
		r.earlierSetCalls.noteSetPlan(testSetID, r.exact, totalConsumedMocks.Map(), mockLookup)
	}

	// What record's full round learned goes onto the recording before the
	// set is reported, and is said per test; a prune after it keeps it
	// (pruneKeeps). Run after the late-call check so learned values are not
	// persisted on a round turned FAILED by a late failure.
	if r.learning() && r.instrument {
		if !learnKeeps {
			r.logger.Warn("keploy did not keep what this full round of the record learned: it could not read all the set's tests read, so what it learned may be about values it could not read",
				zap.String("testSetID", testSetID),
				zap.String("reason", unchecked))
		} else if lateFailCount == 0 {
			if err := r.persistLearned(runTestSetCtx, testSetID, learnedKept, r.learnedElsewhere(runTestSetCtx, testSetID), ownerOf(expectedTestMockMappings), actualTestMockMappings, r.exact.consumerOf()); err != nil {
				utils.LogError(r.logger, err, "keploy did not complete the full round of this record: what its learn step learned was not kept", zap.String("testSetID", testSetID))
				internalFailure = fmt.Errorf("what the learn step learned was not kept: %w", err)
				testSetStatus = models.TestSetStatusInternalErr
			}
		}
	}

	// A set not judged only for a stale mapping is no application's fault:
	// its report carries no application logs. Evaluated after default-strict
	// lateFail so a set flipped PASSED -> FAILED keeps its app logs (or notes
	// that none were available when the container was already stopped before
	// the set-end read found the late call).
	includeLogs := shouldIncludeAppLogs(testSetStatus) || (failedBySetCalls && lateFailCount > 0)
	if !includeLogs || (staleOnly != "" && notJudged == staleOnly) {
		appLogs = ""
	} else if appLogs == "" {
		if appLogsBeforeStop != "" {
			appLogs = appLogsBeforeStop
		} else {
			logCtx, cancel := context.WithTimeout(context.WithoutCancel(runTestSetCtx), 10*time.Second)
			defer cancel()
			appLogs = r.instrumentation.GetRecentAppLogs(logCtx)
			if appLogs == "" && failedBySetCalls && lateFailCount > 0 {
				if stoppedBeforeLate {
					appLogs = "application logs unavailable: the application was stopped before the set-end read found this late call"
				} else {
					appLogs = "application logs unavailable: no recent application logs were captured"
				}
			}
		}
	}
	// The status is final here, and no error of keploy's that leaves the set
	// INTERNAL_ERR is noted past this point (a failed report write returns it).
	r.setInternalErr = internalFailure
	// The calls the set's application made outside every test that no mock
	// answered and that fail nothing: named in its report, said, and
	// written whole in its misses file, since nothing else names them
	// (outside_test_misses.go).
	outsideTest := r.outsideTestMisses(testSetID)
	// A set whose recording's agent dropped mocks: with the switch off a
	// WARN names the drop beside a test's miss and these, every read of
	// the set made; under the switch, beside these when no call the
	// verdict counts already named it (above).
	r.sayMocksDroppedBesideMisses(conf.RecordMocksDropped, testSetID, missedTests, len(unclaimed))
	shape := runShape{stoppedEarly: stoppedEarly, downgradedFromPassed: partialRunDowngrade, notJudged: notJudged, realWhy: realWhy, unclaimedWhy: unclaimedReason, notFoundWhy: notFoundWhy, staleWhy: staleWhy}
	failureReason := withUnchecked(uncheckedFirst, withCaptureIncomplete(captureIncomplete, describeTestSetFailure(testSetStatus, testCaseResults, shape)))
	shape.unclaimedWhy = ownWhy
	outsideOnly := failedOutsideOnly(testSetStatus, unclaimed, failedBySetCalls || failure > 0,
		withUnchecked(uncheckedFirst, withCaptureIncomplete(captureIncomplete, describeTestSetFailure(testSetStatus, testCaseResults, shape))))
	totalUncertainAnswers := applyUncertainAnswersToReport(r.exact, testCaseResults, uncertainCountByTest)
	testReport = &models.TestReport{
		Version:       models.GetVersion(),
		TestSet:       testSetID,
		Status:        string(testSetStatus),
		Total:         testCasesCount,
		Success:       success,
		Failure:       failure,
		Obsolete:      obsolete,
		Ignored:       ignored,
		Tests:         testCaseResults,
		TimeTaken:     timeTaken.String(),
		FailureReason: failureReason,
		AppLogs:       appLogs,
		HighRisk:      riskHigh,
		MediumRisk:    riskMed,
		LowRisk:       riskLow,
		CmdUsed:       r.config.Test.CmdUsed,

		CaptureVerification:          captureVerification,
		CaptureWarnings:              captureWarnings,
		Real:                         realRun,
		RealListed:                   realListed,
		RealFailure:                  realWhy,
		UnclaimedCalls:               unclaimed,
		OutsideTestMisses:            outsideTest,
		OutsideOnly:                  outsideOnly,
		AppNotStopped:                appNotStopped,
		Proven:                       provenswitch.On(),
		SetAnswers:                   setAnswers,
		ExcusedAbsentHeaders:         r.absentExcused.summarize(allConsumedAcrossCycles),
		AbsentHeadersNotApplied:      r.absentNotApplied.reason(),
		AbsentHeaderNamesUnsupported: r.absentHeaderNames.isUnsupported(),
		UncertainAnswerCount:         totalUncertainAnswers,
	}
	reportCtx := context.WithoutCancel(runTestSetCtx)
	if fin, ok := r.hookImpl.(TestReportAbsentHeadersFinalizer); ok {
		fin.FinalizeAbsentHeadersReport(reportCtx, testSetID, testReport)
	}
	r.noteSetEnd(testReport)

	// final report should have reason for sudden stop of the test run so this should get canceled
	insertReportCtx := reportCtx
	if attachShallow != nil {
		insertReportCtx = attachShallow(reportCtx)
	}
	err = r.reportDB.InsertReport(insertReportCtx, testRunID, testSetID, testReport)
	if err != nil {
		utils.LogError(r.logger, err, "failed to insert report")
		return models.TestSetStatusInternalErr, fmt.Errorf("failed to insert report")
	}

	err = utils.AddToGitIgnore(r.logger, r.config.Path, "/reports/")
	if err != nil {
		utils.LogError(r.logger, err, "failed to create .gitignore file")
	} else {
		r.sayReportsTracked(testRunID)
	}

	// Preserve mocks and mappings for tests that were expected but not executed in this run
	if len(expectedTestMockMappings) > 0 {
		for expectedTestCaseID, expectedMocks := range expectedTestMockMappings {
			testExecuted := false
			for _, tc := range activeTestCases {
				if tc.Name == expectedTestCaseID {
					testExecuted = true
					break
				}
			}

			if !testExecuted {
				// Preserve its expected mocks so they aren't deleted by UpdateMocks
				for _, m := range expectedMocks {
					if _, exists := passingTotalConsumedMocks[m.Name]; !exists {
						passingTotalConsumedMocks[m.Name] = models.MockState{
							Name: m.Name,
							Kind: models.Kind(m.Kind),
						}
					}
				}
			}
		}
	}

	// Remove the mocks no test case consumed (when no base path is provided).
	//
	// Pruning keeps what the tests consumed and deletes the rest, so it is only
	// sound when a mock going unconsumed actually means the app didn't need it. A
	// run whose app could not reach its dependencies fails every test and consumes
	// nothing — pruning that would delete the recording's mocks because of an
	// infrastructure fault. shouldPrune holds them and lists the reasons.
	pruneEnabled := r.removeUnusedMocks() && r.instrument
	// INTERNAL_ERR: keploy lost part of the run, e.g. a result insert. Not
	// a set that is INTERNAL_ERR only for a capture count that could not be
	// read (under the proven switch, above): that is capture_unverified. Nor
	// one not judged only for a stale mapping: that is mapping_stale.
	internalErr := testSetStatus == models.TestSetStatusInternalErr && !unverifiedNotJudged && (staleOnly == "" || notJudged != staleOnly)
	// Read once: the prune and the mappings hold below decide on the same values.
	// A pre-send abort (agent failure) keeps both holds via sendAborted (prune
	// refusal reason send_aborted) so we never prune a set or create
	// mappings.yaml from a run the agent aborted without misattributing it as
	// app_unreachable.
	appUnreachable := anyAppConnectionError(testCaseResults)
	pruneIn := pruneRun{
		allTestsGotAVerdict: allTestsGotAVerdict,
		internalErr:         internalErr,
		resultsComplete:     resultsComplete,
		noAnswer:            len(noAnswerTests) > 0,
		noAnswerCanceled:    noAnswerCanceled,
		sendAborted:         sendAborted,
		appUnreachable:      appUnreachable,
		captureIncomplete:   captureIncomplete != "" || testsLostCapture,
		captureUnverified:   captureUnverified != "",
		unchecked:           unchecked != "",
		mappingStale:        len(staleMapping) > 0,
		success:             success,
		failure:             failure + lateFailCount,
		obsolete:            obsolete,
		failedUnheld:        lateFailCount > 0,
		preserveFailedMocks: r.config.Test.PreserveFailedMocks,
	}
	prune, pruneRefusal := shouldPrune(r.removeUnusedMocks(), r.instrument, pruneIn)
	// A prune that runs past tests that got no answer, or past failing/obsolete
	// tests (whether PreserveFailedMocks is false or a hook marked a passing
	// test FAILED/OBSOLETE after the loop), keeps each one's own mocks
	// (holdNoAnswerAndFailedMocks), read only now that nothing else refuses it.
	// When failing/obsolete tests need holding, lax or unsaid mock-window modes
	// cannot safely name out-of-window unstated mocks promoted to the session
	// pool, so pruning refuses with "failed_unheld". When any hold cannot be
	// built, the whole set is preserved.
	var noAnswerHeld, failedHeld []testHold
	var heldAdded int
	var noAnswerHoldErr, failedHoldErr error
	var failedHoldTests []string
	var failedHoldNextStep string
	if prune {
		var identifiableFailed int
		var unaccountedFailures bool
		failedHoldTests, identifiableFailed, unaccountedFailures = failedTestsExcludingNoAnswer(preHookResults, testCaseResults, noAnswerTests, failure, obsolete)
		agentWin, agentWinKnown := r.agentMockWindowWithKnown()
		switch {
		case unaccountedFailures:
			if (failure + obsolete) > identifiableFailed {
				failedHoldErr = fmt.Errorf("failed/obsolete count (%d) exceeds identifiable tests to hold (%d)", failure+obsolete, identifiableFailed)
			} else {
				failedHoldErr = fmt.Errorf("found an unnamed failing/obsolete test result row without a TestCaseID")
			}
			failedHoldNextStep = "the run counted a failing or obsolete test without a matching named result row; inspect the test report for missing or unnamed test case entries, or re-run once the failure is resolved"
			pruneIn.failedUnheld = true
			prune, pruneRefusal = shouldPrune(r.removeUnusedMocks(), r.instrument, pruneIn)
		case len(failedHoldTests) > 0 && !agentWinKnown:
			failedHoldErr = fmt.Errorf("the agent did not say its mock-window mode, so out-of-window mocks served to failing/obsolete tests cannot be held safely")
			failedHoldNextStep = "upgrade the keploy agent so it reports X-Keploy-Mock-Window on /agent/updatemockparams (strict is the default), or fix the failing tests in failedHoldTests so pruning can run"
			pruneIn.failedUnheld = true
			prune, pruneRefusal = shouldPrune(r.removeUnusedMocks(), r.instrument, pruneIn)
		case len(failedHoldTests) > 0 && !agentWin.Strict:
			failedHoldErr = fmt.Errorf("agent ran in lax mock-window mode, so unstated out-of-window mocks served to failing/obsolete tests cannot be named by per-test window holds")
			failedHoldNextStep = "the failing tests' mocks cannot be held one by one in lax mode: unset KEPLOY_STRICT_MOCK_WINDOW=0 (strict is the default) to prune around them, or fix or re-record the failing tests in failedHoldTests; pruning resumes on the first run in which no test fails"
			pruneIn.failedUnheld = true
			prune, pruneRefusal = shouldPrune(r.removeUnusedMocks(), r.instrument, pruneIn)
		case len(noAnswerTests) > 0 || len(failedHoldTests) > 0:
			noAnswerHeld, failedHeld, heldAdded, noAnswerHoldErr, failedHoldErr = r.holdNoAnswerAndFailedMocks(runTestSetCtx, testSetID, noAnswerTests, failedHoldTests, testCases, carryAttr, agentWin, expectedTestMockMappings, consumers, passingTotalConsumedMocks)
			if noAnswerHoldErr != nil {
				pruneIn.noAnswerUnheld = true
				prune, pruneRefusal = shouldPrune(r.removeUnusedMocks(), r.instrument, pruneIn)
			} else if failedHoldErr != nil {
				failedHoldNextStep = "re-record the failing tests in failedHoldTests so each has a recorded request/response window, or verify the test set's mock store is readable"
				pruneIn.failedUnheld = true
				prune, pruneRefusal = shouldPrune(r.removeUnusedMocks(), r.instrument, pruneIn)
			}
		}
	}
	if prune && len(noAnswerHeld) > 0 {
		names, kept := make([]string, 0, min(len(noAnswerHeld), 20)), make([]int, 0, min(len(noAnswerHeld), 20))
		for _, h := range noAnswerHeld[:min(len(noAnswerHeld), 20)] {
			names, kept = append(names, h.test), append(kept, h.kept)
		}
		// Capped so an outage does not log every test.
		r.logger.Info("pruning unused mocks around the tests that got no answer: each one keeps its mapping entry's mocks, the mocks of its recorded window (placed in it, in flight when it began, or released first at it: a carry-over mock or a server push), and what it consumed",
			zap.String("testSetID", testSetID),
			zap.Int("noAnswerCount", len(noAnswerHeld)),
			zap.Strings("noAnswerTests", names),
			zap.Ints("keptMocks", kept))
	}
	if prune && len(failedHeld) > 0 {
		names, kept := make([]string, 0, min(len(failedHeld), 20)), make([]int, 0, min(len(failedHeld), 20))
		for _, h := range failedHeld[:min(len(failedHeld), 20)] {
			names, kept = append(names, h.test), append(kept, h.kept)
		}
		// Capped so a broad regression does not log every test.
		r.logger.Info("pruning unused mocks around failing/obsolete tests: each one keeps its mapping entry's mocks, the mocks of its recorded window (placed in it, in flight when it began, or released first at it: a carry-over mock or a server push), and what it consumed",
			zap.String("testSetID", testSetID),
			zap.Int("failedHoldCount", len(failedHeld)),
			zap.Strings("failedHoldTests", names),
			zap.Ints("keptMocks", kept),
			zap.Int("heldMocks", heldAdded))
	}
	if pruneEnabled && !prune {
		fields := []zap.Field{
			zap.String("testSetID", testSetID),
			zap.String("reason", pruneRefusal),
			zap.Int("passed", success),
			zap.Int("failed", failure+lateFailCount),
			zap.Int("obsolete", obsolete),
			zap.Int("testsToScore", toScore),
			zap.String("status", string(testSetStatus)),
			zap.Error(resultsErr),
		}
		if n := len(noAnswerTests); n > 0 {
			// A stop's cancel, or a failed read of the unanswered tests' own
			// mocks, holds the whole set for them; this names them. Capped so
			// an outage does not log every test.
			fields = append(fields, zap.Int("noAnswerCount", n), zap.Strings("noAnswerTests", noAnswerTests[:min(n, 20)]))
		}
		if n := len(failedHoldTests); n > 0 && pruneRefusal == "failed_unheld" {
			fields = append(fields, zap.Int("failedHoldCount", n), zap.Strings("failedHoldTests", failedHoldTests[:min(n, 20)]))
		}
		msg := "skipping mock pruning: this run's consumed-mock set is not trustworthy enough to delete against, so recorded mocks are preserved"
		switch {
		case pruneRefusal == "failed_unheld" && failedHoldErr != nil:
			msg = "skipping mock pruning: failing/obsolete tests' own mocks could not be held safely, so recorded mocks are preserved"
			fields = append(fields, zap.String("failedHold", "failing/obsolete tests' own mocks could not be held safely, so the whole set is preserved"), zap.NamedError("failedHoldError", failedHoldErr))
			if failedHoldNextStep != "" {
				fields = append(fields, zap.String("next_step", failedHoldNextStep))
			}
		case pruneRefusal != "no_answer":
		case noAnswerCanceled:
			// A stop's cancel says nothing of each test: the whole set is held.
			fields = append(fields, zap.String("noAnswerHold", "a cancel (a stop) ended a request, which says nothing of the test it ended, so the whole set is held"))
		case noAnswerHoldErr != nil:
			fields = append(fields, zap.String("noAnswerHold", "the unanswered tests' own mocks could not be read, so the whole set is held"), zap.NamedError("noAnswerHoldError", noAnswerHoldErr))
		}
		r.logger.Warn(msg, fields...)
	}
	var coldStats models.MockStats
	var coldStatsErr error
	var coldStatsRead bool
	if r.instrument && !r.noAgent && r.instrumentation != nil {
		coldStats, coldStatsErr = r.probeMockStats(runTestSetCtx)
		coldStatsRead = true
		if coldStatsErr == nil {
			for _, n := range coldStats.ColdCacheNotices {
				r.logger.Info("cold-cache read answered from another recording",
					zap.String("testSetID", testSetID),
					zap.String("kind", string(n.Kind)),
					zap.String("call", n.CallShape),
					zap.String("origin", n.Message),
					zap.String("recording", n.MockName))
			}
		}
	}
	var preservedFromFile []string
	if prune {
		var preserveErr error
		preservedFromFile, preserveErr = r.mappingFilePreservedBackgroundNames(runTestSetCtx, testSetID)
		if preserveErr != nil {
			prune = false
			r.logger.Warn("skipping --remove-unused-mocks: could not read mappings.yaml to preserve worker and startup entries",
				zap.String("testSetID", testSetID),
				zap.Error(preserveErr))
		}
	}
	if prune && coldStatsRead {
		switch {
		case coldStatsErr != nil:
			prune = false
			r.logger.Warn("skipping --remove-unused-mocks: could not read cold-cache served recording names from the agent",
				zap.String("testSetID", testSetID),
				zap.Error(coldStatsErr))
		case coldStats.ColdCacheError != "":
			prune = false
			r.logger.Warn("skipping --remove-unused-mocks: agent could not read cold-cache served recording names from its proxy",
				zap.String("testSetID", testSetID),
				zap.String("coldCacheError", coldStats.ColdCacheError))
		case !coldStats.ColdCacheCounted && r.exactMatchingForSet():
			prune = false
			r.logger.Warn("skipping --remove-unused-mocks: agent did not report cold-cache served recording names",
				zap.String("testSetID", testSetID))
		}
	}
	if prune {
		// Keep every recording that answered a cold-cache READ in this set
		// (unbounded by any notice cap, never counted as consumed).
		for _, name := range coldStats.ColdCacheServed {
			if name == "" {
				continue
			}
			if _, exists := passingTotalConsumedMocks[name]; !exists {
				passingTotalConsumedMocks[name] = models.MockState{Name: name}
			}
		}
		// Keep the set's background recordings (worker:, startup:), consumed or
		// not: no test owns one, so no test's consumption keeps it, and the next
		// run reads a call's miss against it. Also preserve every worker: and
		// startup: name directly from mappings.yaml regardless of disableMapping
		// or whether a test also lists it in tests:.
		for _, name := range r.backgroundMockNames(runTestSetCtx, testSetID) {
			if r.exact != nil && r.exact.promotedGap[name] {
				continue
			}
			if _, exists := passingTotalConsumedMocks[name]; !exists {
				passingTotalConsumedMocks[name] = models.MockState{Name: name}
			}
		}
		for _, name := range preservedFromFile {
			if _, exists := passingTotalConsumedMocks[name]; !exists {
				passingTotalConsumedMocks[name] = models.MockState{Name: name}
			}
		}
		// And the mocks its worker-mock rules marked: a run answers every
		// cold worker process with whichever copy it reaches first, so the
		// others go unconsumed, yet the next run's cold workers need them.
		for _, name := range r.workerRuleMockNames(runTestSetCtx, testSetID) {
			if _, exists := passingTotalConsumedMocks[name]; !exists {
				passingTotalConsumedMocks[name] = models.MockState{Name: name}
			}
		}

		// Keep the closest recorded counterpart of every refused outside/late
		// call (and any earlier-test late call listed in a later test's report)
		// so pruning never deletes a recording whose changed value made a
		// post-response call miss.
		for _, c := range r.setCalls.outside(provenswitch.On()) {
			for _, name := range []string{c.ClosestMock, c.Earlier} {
				if name != "" {
					if _, exists := passingTotalConsumedMocks[name]; !exists {
						passingTotalConsumedMocks[name] = models.MockState{Name: name}
					}
				}
			}
		}
		for _, tr := range testCaseResults {
			for _, c := range tr.FailureInfo.UnmatchedCalls {
				if !c.NotOwned && c.Earlier == "" {
					continue
				}
				for _, name := range []string{c.ClosestMock, c.Earlier} {
					if name != "" {
						if _, exists := passingTotalConsumedMocks[name]; !exists {
							passingTotalConsumedMocks[name] = models.MockState{Name: name}
						}
					}
				}
			}
		}

		noisyTestCases := r.hookImpl.GetNoisyTestCaseNames(testSetID)
		if len(noisyTestCases) > 0 {
			added := retainNoisyTestCaseMocks(noisyTestCases, actualTestMockMappings, passingTotalConsumedMocks)
			if added > 0 {
				r.logger.Debug("preserved mocks used by noisy testcases from pruning",
					zap.String("testSetID", testSetID),
					zap.Int("noisyTestCaseCount", len(noisyTestCases)),
					zap.Int("additionalMocksKept", added))
			}
		}

		// Compute the startup-mock cutoff so UpdateMocks can exempt startup/init
		// mocks from deletion. "Startup mocks" are every mock recorded from app
		// boot up to and including the StartupMockTestCaseWindow-th test case;
		// mocks recorded before the cutoff survive pruning while still keeping
		// their per-test mappings for replay matching. When the TestDB remembers
		// an earlier first recorded test than any test case still held (e.g.
		// continuous auto-replay across rounds), startupMockCutoff pins the
		// boundary to that earliest recorded test instead of advancing it into
		// the current round or pruneBefore.
		startupCutoffTime := startupMockCutoff(testCases, pruneBefore, r.recordedFirstTestStart(runTestSetCtx, testSetID))

		err = r.mockDB.UpdateMocks(runTestSetCtx, testSetID, passingTotalConsumedMocks, pruneBefore, startupCutoffTime)
		if err != nil {
			utils.LogError(r.logger, err, "failed to delete unused mocks")
		}
	} else if r.config.Test.NoiseDetection() && r.instrument && !provenswitch.On() {
		// (Under the proven switch only record's full round writes what was
		// learned, above: a replay in CI writes no recording.)
		// --schema-noise-detection without --remove-unused-mocks: the learned
		// req_body_noise used to ride only inside UpdateMocks (the pruning
		// path), so detection alone learned noise and threw it away at exit.
		// Persist it through the prune-free path instead. We persist noise
		// from ALL consumed mocks (not just passing tests): the mock matched,
		// so the request-side drift it learned is valid even when the test
		// later failed on its response.
		type mockNoisePersister interface {
			PersistMockNoise(ctx context.Context, testSetID string, mockStates map[string]models.MockState) error
		}
		if p, ok := r.mockDB.(mockNoisePersister); ok {
			if err := p.PersistMockNoise(runTestSetCtx, testSetID, allConsumedAcrossCycles); err != nil {
				utils.LogError(r.logger, err, "failed to persist learned request-body noise onto mocks")
			}
		} else {
			r.logger.Debug("mockDB implementation does not support prune-free noise persistence; learned req_body_noise not persisted")
		}
	}

	// Test-mode mapping write semantics:
	//
	//   UpdateTestMapping=true  → write/merge mappings.yaml
	//                             (operator-driven update), with
	//                             the entries of the passing tests
	//                             only; a new file only when it
	//                             would map a test (see below).
	//   UpdateTestMapping=false → create-if-not-present: write only
	//                             when mappings.yaml is absent for
	//                             this test-set AND we have at least
	//                             one populated test→mocks entry.
	//                             Once a file exists, we leave it
	//                             alone — repeat test runs don't
	//                             churn it.
	//
	// Rationale: mappings.yaml is the artifact k8s-proxy autoreplay
	// (and other final-candidate analyses) consults to find which
	// mocks each test consumed. Operators who never set the flag
	// still need a usable file the first time test mode runs; gating
	// strictly on UpdateTestMapping leaves them without one. The
	// create-if-not-present default closes that gap without changing
	// behaviour for existing users who already have a mappings.yaml
	// they don't want overwritten — they can keep flag=false and the
	// existing file is preserved. To refresh the passing tests'
	// entries, flag=true.
	//
	// Independence from DisableMapping: the two flags express
	// orthogonal concerns. DisableMapping picks the replay-time mock
	// FILTERING strategy (timestamp-vs-index); the mapping WRITE is
	// a separate side-effect that records consumption. We don't gate
	// the write on the filter strategy.
	//
	// The non-emptiness guard on the create-if-not-present branch (a
	// mock mapped to a test: mapsAMock; an empty entry maps none)
	// matters because mappingDoc is built from actualTestMockMappings,
	// which is populated by
	// upsertActualTestMockMapping calls that depend on consumedMocks,
	// which is fetched from r.hookImpl.GetConsumedMocks INSIDE
	// `if r.instrument` blocks. In non-instrument modes (e.g.
	// k8s-proxy autoreplay) consumedMocks stays empty,
	// so without this guard the first run would create an empty
	// mappings.yaml and every subsequent run would skip the create
	// branch (file exists), leaving autoreplay permanently without
	// the mappings the feature relies on. UpdateTestMapping=true
	// still creates a file that maps no mock when some test passed and
	// each passing test consumed nothing but startup traffic in a run
	// that served mocks (each gets an empty entry); it creates none with
	// no entry at all, and none from a run where no test passed. It maps no
	// mock, so each test is served its recorded window as with no
	// file, and every later flag run merges into it; only a later
	// default run's create is skipped, as for any file that exists.
	//
	// A new file gives every passing test an entry, or is not created,
	// with two exceptions. A passing test with no entry in it (its
	// consumption fell in no test's window or in another test's, or was
	// not read) is "no verdict" to a replay that skips a test with no
	// entry, which would skip a test that passed, run after run: no
	// default run writes into a file that exists. With no file the set
	// keeps its whole recording. (A file that exists is written as
	// before.) The exceptions (leftAsRecorded) get no entry and do not
	// hold the file, as before the empty entries, because the run did not
	// establish what such a test needs, so it gets no empty entry: a
	// passing test whose drain caught only other tests' flagged mocks (its
	// consumption is its owners', whose entries list it), and one whose
	// recording holds a carry-over mock the run attributed to no one (its
	// publish may come after every read). A new file is created without
	// it, as main creates it, and a replay that skips a test with no entry
	// skips it, as with main's file.
	//
	// No write may leave a loaded test out of the file for good because the
	// run lost it, as no default run adds to a file that exists. A run that did
	// not score every loaded test writes nothing: no create, no StoreMappings
	// merge, no backfill. A run where a test got no answer, was refused or lost
	// its result has no entry for that test, so by default it must not create
	// the file, but may backfill one that exists. --update-test-mapping writes
	// it either way: mapdb.Insert replaces only this run's entries, so the next
	// such run adds the missing test (MergeStartupMockNames keeps an unmapped
	// test on the time window).
	//
	// Only a passing test's entry is written (see mapping_verdicts.go),
	// decided on the verdicts as the report holds them, after the
	// BeforeTestResult hook. The document holds no entry for any other test, so
	// it keeps the one it has or, with none, stays on its recorded window. A
	// new file therefore lacks a test that did not pass, and keeps lacking it
	// under the default flag; that is not the loss the rule above guards
	// against. It is what the test is owed: the mocks of its recorded window
	// (a replay that skips a test with no entry reports it "skipped: no
	// mapping entry" instead of running it). Holding the create instead would
	// leave every test of a set with one failure with no mapping at all, where
	// a set recorded without a mappings.yaml gets one from its first replay
	// (enterprise's auto-replay, for one).
	passing := passingTests(testCaseResults, consumptionUnread, obsoleteShaped, passedMissShaped(testCaseResults, leftRecordedUnconsumed), lateFailOwners)
	mappingDoc, keptRecorded := passingEntriesOf(actualTestMockMappings, passing)
	// Read only when instrumented, the run served mocks, and every read of
	// what the application consumed succeeded: otherwise the agent was never
	// asked what a test consumed, or (--mocking=false, a global passthrough)
	// every call went to the real dependency and nothing was served to
	// consume, or a drain nobody read may hold a test's own mock (a publish
	// it made after it answered, landed in the next test's drain), and an
	// empty list would claim what nobody read. The first failed read is
	// named in the hold.
	if unreadDrain == "" && len(consumptionUnread) > 0 {
		unreadDrain = "what " + strings.Join(consumptionUnread[:min(len(consumptionUnread), 5)], ", ") + " consumed"
	}
	// leftAsRecorded: the passing tests that get no entry from this run and
	// do not hold a new file (see above): a catcher (caughtOnlyOthers), and
	// a test in carryOverUnattributed.
	var consumedNothing, leftAsRecorded map[string]struct{}
	// carryOverUnattributed: the passing tests that consumed nothing this
	// run read and have no entry, whose recording holds a carry-over mock
	// (the application's asynchronous output, its own by the release rule)
	// that the run attributed to no one. Not seeing it does not show the
	// test needs nothing: its publish may come after every read. Decided by
	// what the mapping lists, never by time. It gets no empty entry: a file
	// that exists keeps its recorded one, and a new file is created without
	// it. A test that has an entry from the run (another of its carry-overs
	// was read) is written as before.
	var carryOverUnattributed []string
	if r.instrument && r.mocksDependencies() && unreadDrain == "" {
		consumedNothing = carryAttr.consumedNothing()
		leftAsRecorded = carryAttr.caughtOnlyOthers()
		owners := carryAttr.unattributedCarryOverOwners(mockLookup, actualTestMockMappings)
		hasEntry := make(map[string]bool, len(mappingDoc.TestCases))
		for _, tc := range mappingDoc.TestCases {
			hasEntry[tc.ID] = true
		}
		for id := range consumedNothing {
			if _, ok := owners[id]; ok && passing[id] && !hasEntry[id] {
				carryOverUnattributed = append(carryOverUnattributed, id)
			}
		}
		sort.Strings(carryOverUnattributed)
		for _, id := range carryOverUnattributed {
			delete(consumedNothing, id)
			leftAsRecorded[id] = struct{}{}
		}
	}
	addConsumedNothingEntries(mappingDoc, testCaseResults, passing, consumedNothing)
	// A test in leftAsRecorded gets no entry from this run, and a new file
	// is created without one, as before the empty entries.
	unentered := withoutTests(passingWithNoEntry(mappingDoc, testCaseResults, passing), leftAsRecorded)
	// withheld: the passing tests a failed read kept from an empty entry (they
	// consumed nothing the run read), which a file that exists keeps as
	// recorded.
	var withheld []string
	if unreadDrain != "" && r.instrument && r.mocksDependencies() {
		nothing := carryAttr.consumedNothing()
		for _, id := range unentered {
			if _, ok := nothing[id]; ok {
				withheld = append(withheld, id)
			}
		}
	}
	markWrittenByKeployTest(mappingDoc)
	// Whether a boot consumer's fetch was caught by the set's setup drain or
	// by a test's drain is timing: a startup section holding the app's
	// startup traffic is written in recorded order, so two runs write it
	// alike. One with none is written as before.
	if carryAttr.bootListed {
		sortByRecordedTime(mappingDoc.Startup)
	}
	if len(passing) == 0 {
		// The boot traffic belongs to no test, and a run where no test passed
		// vouches for it no more than for the tests: the section on disk stays.
		mappingDoc.Startup = nil
	}
	mappingExists := sync.OnceValues(func() (bool, error) { return r.mappingDB.Exists(ctx, testSetID) })
	// Named where a write may put their entries: under the flag, or into a
	// file the run may create (the proven switch writes none).
	if n := len(carryOverUnattributed); n > 0 && !provenswitch.On() && r.mappingDB != nil {
		exists, existsErr := mappingExists()
		if r.config.Test.UpdateTestMapping || existsErr != nil || !exists {
			r.logger.Info("gave no entry to passing tests whose recording holds a carry-over mock this run attributed to no one (its publish may come after every read): a mappings.yaml that exists keeps their recorded entries, and one this run creates leaves them out",
				zap.String("testSetID", testSetID),
				zap.Int("count", n),
				zap.Strings("tests", carryOverUnattributed[:min(n, 20)]))
		}
	}
	holdMappings := ""
	// holdQuietly: a hold that is the expected outcome, logged at Debug.
	holdQuietly := false
	// heldForNoEntry: the hold is for a passing test a new file would give no
	// entry (unentered), whom the warning names.
	heldForNoEntry := false
	// holdNextStep: what the user can do about the hold, when there is a step.
	holdNextStep := ""
	// Whether the run had anything to write at all, before the verdicts took
	// their part: what the holds below are about. The empty entries the
	// passing tests got do not count: a default-flag run that mapped no mock
	// and no startup traffic has nothing to create (the create below needs a
	// mock mapped to a test), and says nothing, as before the empty entries.
	wouldWrite := r.mappingDB != nil && (r.config.Test.UpdateTestMapping ||
		len(actualTestMockMappings.TestCases) > 0 || len(actualTestMockMappings.Startup) > 0)
	switch {
	case !wouldWrite:
	case provenswitch.On():
		// Under the proven switch only record writes mappings.yaml (design
		// v14 §5.2): a replay never changes what a test owns.
		holdMappings, holdQuietly = "under KEPLOY_PROVEN only a record writes mappings.yaml", true
		if r.config.Test.UpdateTestMapping {
			r.noteIgnored("updateTestMapping (--update-test-mapping)", "only a record writes mappings.yaml")
		}
	case pidVerdict.incomplete != "":
		// Whatever the flag: a call of an untracked process reached the real
		// dependency, so the mock recorded for it is in no test's entry. A
		// file created from that lacks it for good, and --update-test-mapping
		// would put the short entries in place of the complete ones. First,
		// as in the prune's reasons: it is positive evidence of a loss.
		holdMappings = "the agent could not track every process the application ran, so the calls of an untracked one are in no test's entry"
	case captureIncomplete != "" || testsLostCapture:
		// The same for a call keploy lost (proven switch).
		holdMappings = "keploy could not capture every call the application made, so a lost call's mock is in no test's entry"
	case unchecked != "":
		// A hook could not read all the set's tests read (UncheckedHook): a
		// mock served unread may have matched no call, and is then in no
		// test's entry.
		holdMappings = "keploy could not read all the set's tests read, so a mock it served unread may be in no test's entry: " + unchecked
	case !allTestsGotAVerdict:
		holdMappings = "not every loaded test got a verdict"
	case pidVerdict.unverified != "":
		// The same, unproven either way: the agent's count could not be read.
		holdMappings = "keploy could not read whether the agent tracked every process the application ran, so the calls of an untracked one may be in no test's entry"
	case captureUnverified != "":
		holdMappings = "keploy could not verify that the agent captured every call the application made, so a call it did not see may be in no test's entry"
	case !r.config.Test.UpdateTestMapping && (len(noAnswerTests) > 0 || internalErr || !resultsComplete || appUnreachable || sendAborted):
		if exists, existsErr := mappingExists(); existsErr != nil || !exists {
			holdMappings = "a test got no answer, was refused or lost its result, and a new file would lack it for good"
		}
	case !mapsAMock(mappingDoc) && (len(passing) == 0 || !r.config.Test.UpdateTestMapping || (len(mappingDoc.TestCases) == 0 && len(unentered) == 0)):
		// A new file would map no mock to any test (its entries, if any, are
		// passing tests that consumed nothing), and, existing, would stop
		// every later default run from creating the one that does. Into a
		// file that exists the run goes on: the startup backfill, or the
		// flag's write, which puts the passing tests' empty entries in and
		// leaves every other entry on disk as it is (with nothing to write,
		// it does not touch the file).
		//
		// A flag run where tests passed creates the file for their empty
		// entries, though a test not counted as passing consumed mocks
		// (the case below holds it when a passing test would have no
		// entry), but never a file with no entry at all, which it would be
		// when every passing test caught only other tests' flagged mocks
		// (leftAsRecorded: no entry, and no hold below). The set then has a mapping, by which a replay that loads
		// only the mapped mocks uses the set's cut. The test not counted as
		// passing gets no entry: a local replay serves it its recorded
		// window, and a replay that skips a test with no entry reports it
		// "skipped: no mapping entry" instead of running it. Every later
		// flag run merges into the file (mapdb.Insert replaces only that
		// run's entries).
		if exists, existsErr := mappingExists(); existsErr != nil || !exists {
			switch {
			case len(keptRecorded) > 0:
				holdMappings = "no test that consumed a mock counts as passing, so a new file would map no test; a later run in which one passes creates it"
			case len(passing) == 0:
				holdMappings = "no test passed, so a new file would map no test; a later run in which a test that consumes a mock passes creates it"
			case len(mappingDoc.TestCases) == 0 && len(unentered) == 0:
				// Tests passed, none has an entry and none is held for: every
				// one caught only flagged mocks of tests this run maps no entry
				// for (an ignored one, say), or holds a carry-over mock the run
				// attributed to no one (leftAsRecorded). Quiet only where
				// nothing asked for a write.
				holdMappings = "every test that passed consumed only flagged mocks other tests own (carried over), or its recording holds a carry-over mock the run attributed to no one, so a new file would map no test; a later run in which a test that consumes a mock of its own passes creates it"
				holdQuietly = !r.config.Test.UpdateTestMapping
			default:
				holdMappings = "no test consumed a mock, so a new file would map no test"
				holdQuietly = true
			}
		}
	case len(unentered) > 0:
		// A new file gives every passing test an entry, or is not created
		// (see above, and its exception, not in unentered): the set keeps
		// its whole recording until a run that can give each passing test
		// one.
		if exists, existsErr := mappingExists(); existsErr != nil || !exists {
			holdMappings, holdNextStep = noEntryHold(r.instrument, r.mocksDependencies(), unreadDrain)
			heldForNoEntry = true
		}
	}
	shouldWriteMappings := r.config.Test.UpdateTestMapping && holdMappings == ""
	// The default flag creates a file only when it maps a mock to a test: one
	// of empty entries alone would stop every later default run from creating
	// the one that does.
	if !r.config.Test.UpdateTestMapping && holdMappings == "" && r.mappingDB != nil && mapsAMock(mappingDoc) {
		exists, existsErr := mappingExists()
		if existsErr != nil {
			r.logger.Debug("Skipping create-if-not-present mappings.yaml write — file-existence check failed; treating as 'exists' to avoid clobbering",
				zap.String("testSetID", testSetID),
				zap.Error(existsErr))
		} else if !exists {
			shouldWriteMappings = true
		}
	}

	// See backfillStartupSection: writes a STARTUP-ONLY document so the
	// operator's per-test mappings are never rewritten by a subset run. Only
	// into a file that exists: one it created would map no test (the hold
	// above names that case).
	if holdMappings != "" {
		// Into a file that exists, the default flag would only have backfilled
		// the startup section, so a subset run on a mapped set stays quiet.
		logHold := r.logger.Warn
		if holdQuietly {
			logHold = r.logger.Debug
		} else if !r.config.Test.UpdateTestMapping {
			if exists, existsErr := mappingExists(); existsErr == nil && exists {
				logHold = r.logger.Debug
			} else if heldForNoEntry {
				// Nothing asked for a write, and nothing is lost: the set
				// replays from each test's recorded window, as with no file.
				logHold = r.logger.Info
			}
		}
		fields := []zap.Field{zap.String("testSetID", testSetID), zap.String("reason", holdMappings)}
		if n := len(keptRecorded); n > 0 && !mapsAMock(mappingDoc) {
			fields = append(fields, zap.Int("count", n), zap.Strings("testsNotCountedAsPassing", keptRecorded[:min(n, 20)]))
		}
		if n := len(unentered); heldForNoEntry {
			fields = append(fields, zap.Int("passingWithNoEntryCount", n), zap.Strings("passingTestsWithNoEntry", unentered[:min(n, 20)]))
		}
		if holdNextStep != "" {
			fields = append(fields, zap.String("next_step", holdNextStep))
		}
		logHold("not writing mappings.yaml", fields...)
	} else if !shouldWriteMappings && r.mappingDB != nil && len(mappingDoc.Startup) > 0 {
		if exists, existsErr := mappingExists(); existsErr == nil && exists {
			r.backfillStartupSection(ctx, testSetID, mappingDoc)
		}
	}

	if shouldWriteMappings {
		// Only a set that holds connection failures can have mapping entries
		// for them to keep: every other set is written as before, with no
		// second read of its mapping file.
		if holdsConnFailures(mockKindByName) {
			onDisk, _, err := r.mappingDB.Get(ctx, testSetID)
			var onDiskStartup []models.MockEntry
			if err == nil {
				onDiskStartup, err = r.mappingDB.GetStartup(ctx, testSetID)
			}
			if err == nil {
				keepConnFailureMappings(mappingDoc, onDisk, onDiskStartup, mockKindByName)
			} else {
				r.logger.Debug("could not read the mapping file to keep its connection-failure entries", zap.String("testSetID", testSetID), zap.Error(err))
			}
		}
		logKept := func() {
			if n := len(keptRecorded); n > 0 {
				// Named, capped as the unanswered tests are: an auto-replay that
				// failed tests must say their mappings were left as recorded.
				r.logger.Info("left the mapping of the tests not counted as passing as recorded (their entry, or none: their recorded window): only a passing test's consumption updates mappings.yaml",
					zap.String("testSetID", testSetID),
					zap.Int("count", n),
					zap.Strings("tests", keptRecorded[:min(n, 20)]))
			}
			if n := len(withheld); n > 0 {
				// A read failed: no passing test is said to have consumed
				// nothing, and the entry of one that consumed nothing the run
				// read stays as recorded.
				r.logger.Info("left the entries of passing tests that consumed nothing keploy read as recorded: keploy could not read from its agent "+unreadDrain+", which may hold a mock one of them consumed",
					zap.String("testSetID", testSetID),
					zap.Int("count", n),
					zap.Strings("tests", withheld[:min(n, 20)]))
			}
		}
		// A document with no entry and no startup section has nothing to put
		// into a file that exists: it is left as it is, not rewritten. (Into
		// none, a flag run where tests passed and none consumed anything
		// writes a file of their empty entries.)
		nothingToWrite := false
		if len(mappingDoc.TestCases) == 0 && len(mappingDoc.Startup) == 0 {
			if exists, existsErr := mappingExists(); existsErr == nil && exists {
				nothingToWrite = true
			}
		}
		if nothingToWrite {
			logKept()
			r.logger.Debug("mappings.yaml left as it is: this run has no passing test's entry and no startup section to write",
				zap.String("testSetID", testSetID))
		} else if err := r.StoreMappings(ctx, mappingDoc); err != nil {
			r.logger.Error("Error saving test-mock mappings to YAML file", zap.Error(err))
		} else {
			logKept()
			// startupMocks is reported at INFO, not DEBUG, on purpose: it is the
			// only signal that the startup section was actually captured. Every
			// other trace of it (mapdb.GetStartup, determineMockingStrategy) is
			// DEBUG, and CI lanes do not run the replay at debug level — so
			// without this a run that silently recorded ZERO startup mocks looks
			// identical to one that recorded them correctly, and the whole
			// feature is unobservable from a green pipeline.
			r.logger.Info("Successfully saved test-mock mappings",
				zap.String("testSetID", testSetID),
				zap.Int("numTests", len(mappingDoc.TestCases)),
				zap.Int("startupMocks", len(mappingDoc.Startup)))
		}
	}

	// TODO Need to decide on whether to use global variable or not
	//
	// An IGNORED set (everyTestIgnored) is shown in the run's summary as a set
	// the run skips whole is.
	verdict := TestReportVerdict{
		total:            testReport.Total,
		failed:           testReport.Failure,
		passed:           testReport.Success,
		obsolete:         testReport.Obsolete,
		ignored:          testReport.Ignored,
		uncertainAnswers: testReport.UncertainAnswerCount,
		status:           testSetStatus == models.TestSetStatusPassed || testSetStatus == models.TestSetStatusIgnored,
		duration:         timeTaken,
		timeTaken:        timeTaken.String(),
	}

	r.completeTestReportMu.Lock()
	r.completeTestReport[testSetID] = verdict
	r.totalTests += testReport.Total
	r.totalTestPassed += testReport.Success
	r.totalTestFailed += testReport.Failure
	r.totalTestObsolete += testReport.Obsolete
	r.totalTestIgnored += testReport.Ignored
	r.totalUncertainAnswers += testReport.UncertainAnswerCount
	r.totalTestTimeTaken += timeTaken
	r.completeTestReportMu.Unlock()

	timeTakenStr := timeWithUnits(timeTaken)

	// An IGNORED set here is one whose tests were each ignored (everyTestIgnored):
	// it is printed as it was when it was reported PASSED.
	if testSetStatus == models.TestSetStatusFailed || testSetStatus == models.TestSetStatusPassed || testSetStatus == models.TestSetStatusIgnored {
		if r.config.JSONOutput {
			// On the run's console, as every line the replayer prints for
			// a person: the report holds each test's calls whole.
			if err := utils.NewJSONWriterOut(r.out(), true).Write(testReport); err != nil {
				utils.LogError(r.logger, err, "failed to print json testrun summary")
			}
		} else {

			if !r.config.DisableANSI {
				if testSetStatus == models.TestSetStatusFailed {
					pp.SetColorScheme(models.GetFailingColorScheme())
				} else {
					pp.SetColorScheme(models.GetPassingColorScheme())
				}

				summaryFormat := "\n <=========================================> \n" +
					"  TESTRUN SUMMARY. For test-set: %s\n" +
					"\tTotal tests:        %s\n" +
					"\tTotal test passed:  %s\n" +
					"\tTotal test failed:  %s\n"

				args := []interface{}{testReport.TestSet, testReport.Total, testReport.Success, testReport.Failure}
				if testReport.Obsolete > 0 {
					summaryFormat += "\tTotal test obsolete: %s\n"
					args = append(args, testReport.Obsolete)
				}

				if testReport.Ignored > 0 {
					summaryFormat += "\tTotal test ignored: %s\n"
					args = append(args, testReport.Ignored)
				}

				if uncertain := models.ReportUncertainAnswerCount(testReport); uncertain > 0 {
					summaryFormat += "\tUncertain answers:  %s\n"
					args = append(args, models.FormatUncertainAnswersCount(uncertain))
					if details := formatTerminalUncertainLines(testReport); details != "" {
						// Embed directly into summaryFormat rather than as a pp.Fprintf
						// string arg, which pp v3 quotes via strconv.Quote.
						summaryFormat += strings.ReplaceAll(details, "%", "%%")
					}
				}

				summaryFormat += "\tTime Taken:         %s\n <=========================================> \n\n"
				args = append(args, timeTakenStr)

				if _, err := pp.Fprintf(r.out(), summaryFormat, args...); err != nil {
					utils.LogError(r.logger, err, "failed to print testrun summary")
				}

			} else {
				var sb strings.Builder
				sb.WriteString("\n <=========================================> \n")
				sb.WriteString(fmt.Sprintf("  TESTRUN SUMMARY. For test-set: %s\n", testReport.TestSet))
				sb.WriteString(fmt.Sprintf("\tTotal tests:        %d\n", testReport.Total))
				sb.WriteString(fmt.Sprintf("\tTotal test passed:  %d\n", testReport.Success))
				sb.WriteString(fmt.Sprintf("\tTotal test failed:  %d\n", testReport.Failure))
				if testReport.Obsolete > 0 {
					sb.WriteString(fmt.Sprintf("\tTotal test obsolete: %d\n", testReport.Obsolete))
				}

				if testReport.Ignored > 0 {
					sb.WriteString(fmt.Sprintf("\tTotal test ignored: %d\n", testReport.Ignored))
				}

				if uncertain := models.ReportUncertainAnswerCount(testReport); uncertain > 0 {
					sb.WriteString(fmt.Sprintf("\tUncertain answers:  %s\n", models.FormatUncertainAnswersCount(uncertain)))
					sb.WriteString(formatTerminalUncertainLines(testReport))
				}

				sb.WriteString(fmt.Sprintf("\tTime Taken:         %s\n", timeTakenStr))
				sb.WriteString(" <=========================================> \n\n")

				_, _ = fmt.Fprint(r.out(), sb.String())
			}
		}
	}

	r.telemetry.TestSetRun(testReport.Success, testReport.Failure, testSetID, string(testSetStatus))

	// keploy test never writes config.yaml's template. It holds the values
	// as RECORDED: every run starts from them, and a capture takes the run's
	// own value from the app's answer as the run goes. A run's values belong
	// to that run; written back, the next run would start from a value the
	// recording never held. --update-template is kept, doing nothing, so a
	// keploy.yml or a CI line that sets it does not break.
	if r.config.Test.UpdateTemplate && len(conf.Template) > 0 {
		r.logger.Warn("--update-template no longer writes this run's template values into config.yaml: config.yaml keeps the recorded values, and {{capture ...}} placeholders take each run's values from the app's answers as the run goes",
			zap.String("testset", testSetID),
			zap.String("next_step", "remove --update-template (or test.updateTemplate) from your command or keploy.yml"))
	}

	// In Docker Compose mode, RunTestSet's defer block stops the agent container.
	// We must call AfterTestRun HERE (before defer fires) while the agent is alive,
	// in the run's last set by its place (noSetFollows), after its report: the
	// hook reads every set's report, and a later set, even one wholly ignored
	// or with no test case, writes its own only as it returns. Each attempt of
	// that set that ends here calls it (MaxFlakyChecks, --must-pass).
	// Start sets r.testRunTestSets for the run whose id it passes in as
	// testRunID, so when Start calls this the two name the same run.
	if r.noSetFollows && r.instrument && cmdType == utils.DockerCompose {
		r.afterTestRunCalled = true
		if hookErr := r.hookImpl.AfterTestRun(ctx, testRunID, r.testRunTestSets, models.TestCoverage{}); hookErr != nil {
			utils.LogError(r.logger, hookErr, "failed to execute after test run hook")
		}
	}

	// Merge mock NAMES (not the count) into the run-level distinct set so
	// duplicates across test sets aren't double-counted. allConsumedAcrossCycles
	// is the cross-cycle union (folded at each rewind and once after the loop),
	// so names consumed only in an earlier retry cycle aren't lost from the
	// Mocks-Consumed telemetry.
	r.completeTestReportMu.Lock()
	for name := range allConsumedAcrossCycles {
		r.consumedMockNames[name] = struct{}{}
	}
	r.completeTestReportMu.Unlock()
	logFaultsServed(r.logger, testSetID, mergeFaultConsumed(rearmedConsumed, allConsumedAcrossCycles), mockLookup)

	return testSetStatus, nil
}

func (r *Replayer) GetMocks(ctx context.Context, testSetID string, afterTime time.Time, beforeTime time.Time, mocksThatHaveMappings map[string]bool, mocksWeNeed map[string]bool) (filtered, unfiltered []*models.Mock, err error) {
	if reader, ok := r.mockDB.(pkg.TestSetMocksReader); ok {
		set, err := r.getTestSetMocks(ctx, reader, testSetID, afterTime, beforeTime, mocksThatHaveMappings, mocksWeNeed)
		return set.Filtered, set.Unfiltered, err
	}
	filtered, err = r.mockDB.GetFilteredMocks(ctx, testSetID, afterTime, beforeTime, mocksThatHaveMappings, mocksWeNeed)
	if err != nil {
		utils.LogError(r.logger, err, "failed to get filtered mocks")
		return nil, nil, err
	}
	unfiltered, err = r.mockDB.GetUnFilteredMocks(ctx, testSetID, afterTime, beforeTime, mocksThatHaveMappings, mocksWeNeed)
	if err != nil {
		utils.LogError(r.logger, err, "failed to get unfiltered mocks")
		return nil, nil, err
	}
	return filtered, unfiltered, err
}

// getTestSetMocks reads both of the test set's pools, and its session pool
// before the mapping prune, in one pass over its mock file.
func (r *Replayer) getTestSetMocks(ctx context.Context, reader pkg.TestSetMocksReader, testSetID string, afterTime time.Time, beforeTime time.Time, mocksThatHaveMappings map[string]bool, mocksWeNeed map[string]bool) (models.TestSetMocks, error) {
	set, err := reader.GetTestSetMocks(ctx, testSetID, afterTime, beforeTime, mocksThatHaveMappings, mocksWeNeed)
	if err != nil {
		// The pass that failed is the one the per-test pool was read in.
		utils.LogError(r.logger, err, "failed to get filtered mocks")
		return models.TestSetMocks{}, err
	}
	return set, nil
}

// loadTestSetMocks is GetMocks over the run's whole window, plus the report's
// mock lookup: the test set's per-test and session mocks as recorded.
// RunTestSet used to read the set's mock file once per pool and once more for
// the lookup, three full decodes before the first test. A store that reads
// every pool in one pass (pkg.TestSetMocksReader) gives the lookup from that
// read: the per-test candidates and the session pool before the mapping prune
// and the window filter. A store that reads one pool per call gives the
// per-test half from the pool it loaded, which the prune never takes a mock a
// running test expects from, and the session half from the session pool it
// loaded when the prune had nothing to drop, else from a read of its own.
//
// A store that indexes the set's mock file (pkg.TestSetMockIndexReader) leaves
// each mock's payload in the file: the mocks returned are small entries, whose
// payloads (payloads) are read back one at a time as they are sent. The lookup
// is built from what each mock kept of its payload, so it describes the mocks
// as they are on disk, before a MockPayloadMutator changes one.
// skipped is the documents of the mock file the store's decoders skipped
// (models.TestSetMocks Skipped and SkippedWindowed); none from a store that
// reads one pool per call.
func (r *Replayer) loadTestSetMocks(ctx context.Context, testSetID string, mocksThatHaveMappings map[string]bool, mocksWeNeed map[string]bool) (filtered, unfiltered []*models.Mock, payloads models.PayloadSource, lookup map[string]mockDisplayInfo, skipped skippedDocs, err error) {
	var set models.TestSetMocks
	switch reader := r.mockDB.(type) {
	case pkg.TestSetMockIndexReader:
		set, err = reader.IndexTestSetMocks(ctx, testSetID, models.BaseTime, time.Now(), mocksThatHaveMappings, mocksWeNeed)
	case pkg.TestSetMocksReader:
		set, err = reader.GetTestSetMocks(ctx, testSetID, models.BaseTime, time.Now(), mocksThatHaveMappings, mocksWeNeed)
	default:
		filtered, unfiltered, err = r.GetMocks(ctx, testSetID, models.BaseTime, time.Now(), mocksThatHaveMappings, mocksWeNeed)
		if err != nil {
			return nil, nil, nil, nil, skippedDocs{}, err
		}
		allSession := unfiltered
		if len(mocksThatHaveMappings) > 0 {
			allSession, err = r.mockDB.GetUnFilteredMocks(ctx, testSetID, models.BaseTime, time.Now(), nil, nil)
			if err != nil {
				r.logger.Debug("failed to read the session mocks for the report's mock lookup; the report will not describe them",
					zap.String("testSetID", testSetID), zap.Error(err))
				allSession = nil
			}
		}
		return filtered, unfiltered, nil, newMockLookup(filtered, allSession), skippedDocs{}, nil
	}
	if err != nil {
		// The pass that failed is the one the per-test pool was read in.
		utils.LogError(r.logger, err, "failed to get filtered mocks")
		return nil, nil, nil, nil, skippedDocs{}, err
	}
	return set.Filtered, set.Unfiltered, set.Payloads, newMockLookup(set.AllPerTest, set.AllSession), skippedDocs{kinds: set.Skipped, windowed: set.SkippedWindowed}, nil
}

// errWholeSetMockMutator refuses a run whose hooks still implement
// AfterGetMocks (wholeSetMockMutator).
var errWholeSetMockMutator = errors.New("the replay hooks implement AfterGetMocks, which keploy no longer calls: a test set's mocks are no longer loaded whole before they are sent to the agent, so a hook that changes them (a decryption) has to implement MutateMockPayload (replay.MockPayloadMutator), which is handed one mock at a time")

// payloadMutator is what each mock goes through on its way to the agent: its
// host domains are noted for telemetry (HTTP and gRPC only), and its payload
// is changed by the hooks' MockPayloadMutator. nil when neither is wanted.
func (r *Replayer) payloadMutator() models.PayloadMutator {
	hook, _ := r.hookImpl.(MockPayloadMutator)
	domains := r.runDomainSet
	if hook == nil && domains == nil {
		return nil
	}
	return func(ctx context.Context, m *models.Mock) error {
		if domains != nil {
			domains.AddAll(telemetry.ExtractDomainsFromMock(m))
		}
		if hook != nil {
			return hook.MutateMockPayload(ctx, m)
		}
		return nil
	}
}

// mutatePayloads has each of a test set's mocks go through payloadMutator on
// its way to the agent: a mock whose payload the read left on disk each time
// its payload is read back to be sent (payloads), one held whole (a gob
// file's, or a store's that indexes no file) now, once.
func (r *Replayer) mutatePayloads(ctx context.Context, payloads models.PayloadSource, pools ...[]*models.Mock) error {
	mutate := r.payloadMutator()
	prefetcher, _ := r.hookImpl.(MockPayloadBatchPrefetcher)
	if payloads != nil {
		payloads.SetPayloadMutator(mutate)
		if bmSrc, ok := payloads.(models.BatchPayloadMutatorSource); ok {
			if prefetcher != nil && mutate != nil {
				bmSrc.SetBatchPayloadMutator(func(ctx context.Context, batch []*models.Mock) error {
					if err := prefetcher.PrefetchMocks(ctx, batch); err != nil {
						return err
					}
					for _, m := range batch {
						if err := models.MutatePayload(ctx, m, mutate); err != nil {
							return err
						}
					}
					return nil
				})
			} else {
				bmSrc.SetBatchPayloadMutator(nil)
			}
		}
	}
	for _, pool := range pools {
		if prefetcher != nil && mutate != nil {
			var inMem []*models.Mock
			for _, m := range pool {
				if m != nil && !m.PayloadOnDisk() {
					inMem = append(inMem, m)
				}
			}
			if len(inMem) > 0 {
				if err := prefetcher.PrefetchMocks(ctx, inMem); err != nil {
					return err
				}
			}
		}
		for _, m := range pool {
			if m == nil || m.PayloadOnDisk() {
				continue
			}
			if err := models.MutatePayload(ctx, m, mutate); err != nil {
				return err
			}
		}
	}
	return nil
}

// skippedDocs is the documents of a set's mock file the store's decoders
// skipped: their kinds by name, and those whose request time could be read as
// test windows see them (models.TestSetMocks).
type skippedDocs struct {
	kinds    map[string]models.Kind
	windowed []models.WindowedMock
}

// readMockLookup reads the report's mock lookup for a test set whose mocks
// RunTestSet does not load: its per-test and session mocks, in one read when
// the store can, else in one read per pool (eachSetMock). A read that fails
// leaves its pool out of the lookup. A name in both pools keeps the session
// mock's entry, as newMockLookup does.
func (r *Replayer) readMockLookup(ctx context.Context, testSetID string) map[string]mockDisplayInfo {
	lookup := map[string]mockDisplayInfo{}
	if r.mockDB == nil {
		return lookup
	}
	err := r.eachSetMock(ctx, testSetID, false, func(m *models.Mock, _ bool) {
		addMockDisplayInfo(lookup, []*models.Mock{m})
	})
	if err != nil {
		r.logger.Debug("failed to read mocks for the report's mock lookup; the report will not describe them",
			zap.String("testSetID", testSetID), zap.Error(err))
	}
	return lookup
}

// newMockLookup builds the report's mock lookup from a test set's per-test and
// session mocks. A name in both, which the gob store's PostgresV2 mocks are,
// keeps the session mock's entry, as the lookup did when it held only those.
func newMockLookup(perTest, session []*models.Mock) map[string]mockDisplayInfo {
	lookup := make(map[string]mockDisplayInfo, len(perTest)+len(session))
	addMockDisplayInfo(lookup, perTest)
	addMockDisplayInfo(lookup, session)
	resolveMySQLPreparedCallKeys(lookup, perTest, session)
	return lookup
}

// resolveMySQLPreparedCallKeys resolves call keys for real in-memory MySQL
// COM_STMT_EXECUTE recordings (which carry StatementID + connID without
// repeating the SQL text) using the set's COM_STMT_PREPARE recordings.
// If the same (connID, stmtID) is prepared with two different SQL strings
// (StatementID reuse after COM_STMT_CLOSE), it is marked ambiguous and left
// empty (fail-closed) so it can never cause a false red or false green.
func resolveMySQLPreparedCallKeys(lookup map[string]mockDisplayInfo, groups ...[]*models.Mock) {
	type stmtRef struct {
		connID string
		stmtID uint32
	}
	var byConn map[stmtRef]string
	var ambigConn map[stmtRef]bool
	var byID map[uint32]string
	var ambigID map[uint32]bool
	for _, list := range groups {
		for _, m := range list {
			if m == nil || m.Kind != models.MySQL || m.PayloadOnDisk() {
				continue
			}
			connID, stmtID, sqlText, isPrep, _ := models.MySQLPreparedStmtInfo(m)
			if !isPrep || stmtID == 0 || sqlText == "" {
				continue
			}
			if byConn == nil {
				byConn = make(map[stmtRef]string)
				ambigConn = make(map[stmtRef]bool)
				byID = make(map[uint32]string)
				ambigID = make(map[uint32]bool)
			}
			ref := stmtRef{connID: connID, stmtID: stmtID}
			if prev, exists := byConn[ref]; exists && prev != sqlText {
				ambigConn[ref] = true
			} else {
				byConn[ref] = sqlText
			}
			if prev, exists := byID[stmtID]; exists && prev != sqlText {
				ambigID[stmtID] = true
			} else {
				byID[stmtID] = sqlText
			}
		}
	}
	if len(byConn) == 0 {
		return
	}
	for _, list := range groups {
		for _, m := range list {
			if m == nil || m.Kind != models.MySQL || m.PayloadOnDisk() {
				continue
			}
			info, ok := lookup[m.Name]
			if !ok || info.callKey != "" {
				continue
			}
			connID, stmtID, _, _, isExec := models.MySQLPreparedStmtInfo(m)
			if !isExec || stmtID == 0 {
				continue
			}
			ref := stmtRef{connID: connID, stmtID: stmtID}
			var sqlText string
			if !ambigConn[ref] {
				sqlText = byConn[ref]
			}
			if sqlText == "" && ref.connID == "" && !ambigConn[ref] && !ambigID[stmtID] {
				sqlText = byID[stmtID]
			}
			if key := models.MySQLStmtExecuteKey(sqlText); key != "" {
				info.callKey = key
				lookup[m.Name] = info
			}
		}
	}
}

// resolveOnDiskMySQLPreparedCallKeysCtx lazily resolves call keys for on-disk
// MySQL COM_STMT_EXECUTE mocks (which carry StatementID + connID without
// repeating SQL text) using LoadPayloadBatch and the run's ctx so cancellation
// stops disk reads promptly and all MySQL mocks in a file are read with one
// open/stat/close. Reused (connID, stmtID) pairs with distinct SQL fail closed
// to "". Every decoded on-disk MySQL mock's call key is cached on plan so no
// MySQL recording is decoded twice in the set.
func resolveOnDiskMySQLPreparedCallKeysCtx(ctx context.Context, plan *exactPlan, lookup map[string]mockDisplayInfo) error {
	if len(lookup) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var names []string
	var views []*models.OnDiskView
	for name, info := range lookup {
		if info.protocol != string(models.MySQL) || info.onDisk == nil {
			continue
		}
		names = append(names, name)
		views = append(views, info.onDisk)
	}
	if len(views) == 0 {
		return nil
	}
	infos, err := models.LoadOnDiskMySQLPreparedInfoBatch(ctx, views)
	if err != nil {
		return err
	}
	type stmtRef struct {
		connID string
		stmtID uint32
	}
	var byConn map[stmtRef]string
	var ambigConn map[stmtRef]bool
	var byID map[uint32]string
	var ambigID map[uint32]bool
	var execIndices []int
	for i, rec := range infos {
		if rec.IsPrepare && rec.StmtID != 0 && rec.SQLText != "" {
			if byConn == nil {
				byConn = make(map[stmtRef]string)
				ambigConn = make(map[stmtRef]bool)
				byID = make(map[uint32]string)
				ambigID = make(map[uint32]bool)
			}
			ref := stmtRef{connID: rec.ConnID, stmtID: rec.StmtID}
			if prev, exists := byConn[ref]; exists && prev != rec.SQLText {
				ambigConn[ref] = true
			} else {
				byConn[ref] = rec.SQLText
			}
			if prev, exists := byID[rec.StmtID]; exists && prev != rec.SQLText {
				ambigID[rec.StmtID] = true
			} else {
				byID[rec.StmtID] = rec.SQLText
			}
		} else if rec.IsExecute && rec.StmtID != 0 && rec.CallKey == "" && lookup[names[i]].callKey == "" {
			execIndices = append(execIndices, i)
		}
		if plan != nil {
			if plan.callKeyCache == nil {
				plan.callKeyCache = make(map[string]string, len(names))
			}
			if !rec.IsExecute || rec.StmtID == 0 || rec.CallKey != "" {
				plan.callKeyCache[names[i]] = rec.CallKey
			} else if lookup[names[i]].callKey != "" {
				plan.callKeyCache[names[i]] = lookup[names[i]].callKey
			}
		}
	}
	for _, idx := range execIndices {
		name := names[idx]
		rec := infos[idx]
		ref := stmtRef{connID: rec.ConnID, stmtID: rec.StmtID}
		var sqlText string
		if len(byConn) > 0 {
			if !ambigConn[ref] {
				sqlText = byConn[ref]
			}
			if sqlText == "" && ref.connID == "" && !ambigConn[ref] && !ambigID[ref.stmtID] {
				sqlText = byID[ref.stmtID]
			}
		}
		key := models.MySQLStmtExecuteKey(sqlText)
		if plan != nil {
			if plan.callKeyCache == nil {
				plan.callKeyCache = make(map[string]string, len(names))
			}
			plan.callKeyCache[name] = key
		}
		if key != "" {
			info := lookup[name]
			info.callKey = key
			lookup[name] = info
		}
	}
	return nil
}

// addMockDisplayInfo adds each mock's display info to the lookup, keyed by
// name; a later mock of the same name replaces an earlier one. A mock whose
// payload is on disk is kept as its view (models.OnDiskView), not itself, and
// asked when a report names it. Each
// says whether it is a carry-over mock, and its place, for the mapping
// (carryOverAttribution.unattributedCarryOverOwners).
func addMockDisplayInfo(lookup map[string]mockDisplayInfo, mocks []*models.Mock) {
	for _, mock := range mocks {
		var info mockDisplayInfo
		if mock.PayloadOnDisk() {
			info = mockDisplayInfo{protocol: string(mock.Kind), onDisk: mock.OnDiskView()}
		} else {
			info = mockDisplayInfo{
				summary:    models.MockSummaryFromSpec(mock),
				protocol:   string(mock.Kind),
				target:     mockTargetFromSpec(mock),
				request:    mock.RequestFingerprint(),
				recordedAt: mock.Spec.ReqTimestampMock,
				lifetime:   mock.TestModeInfo.Lifetime,
			}
			info.callKey = models.MockCallKey(mock)
		}
		info.destination = mockDestinationHost(mock)
		info.carryOver, info.place = models.IsCarryOver(mock), models.PlaceOf(mock)
		info.messageDelivery = models.IsMessageDelivery(mock)
		info.testDriven = isTestDrivenOutgoingMock(mock)
		info.fault = mock.FaultServed()
		lookup[mock.Name] = info
	}
}

// firstRecordedTestStart returns the request time of the earliest RECORDED test
// in the set, of any kind that opens a window (models.RecordedWindow: an HTTP
// or a gRPC test case). It is the earliest of them all, not the first
// case's: an HTTP case's request time was all that was read once, so a set of
// gRPC cases had no cutoff (its staging read the whole recording), and a set
// whose first test was a gRPC one cut at its first HTTP test, too late. A case
// of neither kind counts its HTTP request time, as every case did before. A
// case with no request time contributes nothing rather than pinning the
// cutoff to the zero time.
func firstRecordedTestStart(testCases []*models.TestCase) time.Time {
	var first time.Time
	for _, tc := range testCases {
		if tc == nil {
			continue
		}
		ts := models.RecordedWindow(tc).Start
		if ts.IsZero() && tc.Kind != models.HTTP && tc.Kind != models.GRPC_EXPORT {
			ts = tc.HTTPReq.Timestamp
		}
		if !ts.IsZero() && (first.IsZero() || ts.Before(first)) {
			first = ts
		}
	}
	return first
}

// recordedSetShape is what the staging call tells the agent about the set's
// recording as a whole. Per-test calls send the zero value.
//
//   - firstTestStart is the request time of the EARLIEST RECORDED test; the
//     agent seeds the startup-init cutoff from it instead of from whichever
//     test fires first.
//   - windows is the window of EVERY recorded test, selected or not; the agent
//     releases traffic the test windows do not pace by themselves (server push)
//     at the recorded window it belongs to.
//   - background names the set's background recordings, its worker: and
//     startup: mocks (models.MockFilterParams.BackgroundMocks), which the
//     agent hands the proxy read-only so a parser can tell a miss is one more
//     run of one of them. Set by the Replayer's recordedSetShape alone.
//   - startup names, of background, the set's plain startup: mocks under
//     the proven switch (models.MockFilterParams.StartupMocks,
//     backgroundMocksOf): a test's call identical to one is the test's own.
//   - sessionCalls hands the agent, under the proven switch, the session
//     calls keploy.yaml declares (models.MockFilterParams.SessionCalls): an
//     agent container reads no keploy.yaml.
type recordedSetShape struct {
	firstTestStart          time.Time
	windows                 []models.TestWindow
	background              []string
	startup                 []string
	workerRuleMocks         []string
	deriveBackground        bool
	appendDerivedBackground bool
	sessionCalls            *models.DeclaredSessionCalls
}

func recordedSetShapeOf(testCases []*models.TestCase) recordedSetShape {
	return recordedSetShape{
		firstTestStart: firstRecordedTestStart(testCases),
		windows:        recordedTestWindows(testCases),
	}
}

// recordedFirstTestStart returns the earliest test start the TestDB remembers
// for testSetID (RecordedStartReader), or the zero time when the TestDB does
// not implement RecordedStartReader, does not know it, or fails to read it.
func (r *Replayer) recordedFirstTestStart(ctx context.Context, testSetID string) time.Time {
	reader, ok := r.testDB.(RecordedStartReader)
	if !ok {
		return time.Time{}
	}
	recorded, err := reader.RecordedFirstTestStart(ctx, testSetID)
	if err != nil {
		if r.logger != nil {
			r.logger.Warn("could not read when the test set's first test was recorded; its startup traffic is taken from the test cases it holds now",
				zap.String("testSetID", testSetID), zap.Error(err))
		}
		return time.Time{}
	}
	return recorded
}

// recordedSetShape is the shape a staging call sends for testSetID: that of its
// test cases, with the first test moved back to the earliest test the set ever
// recorded when the TestDB keeps it (RecordedStartReader). The agent stages
// what was recorded before that test as the app's startup traffic, and every
// test of the run reads the same startup mocks, so a late first test would
// hand them most of the recording.
func (r *Replayer) recordedSetShape(ctx context.Context, testSetID string, testCases []*models.TestCase) recordedSetShape {
	shape := recordedSetShapeOf(testCases)
	shape.background, shape.startup, shape.workerRuleMocks, shape.deriveBackground = r.backgroundAndWorkerMocksOf(ctx, testSetID)
	shape.appendDerivedBackground = shape.deriveBackground && len(shape.background) > 0
	shape.sessionCalls = models.DeclaredSessionCallsToHandFor(r.exactServing() || r.exact != nil)
	if recorded := r.recordedFirstTestStart(ctx, testSetID); !recorded.IsZero() && (shape.firstTestStart.IsZero() || recorded.Before(shape.firstTestStart)) {
		shape.firstTestStart = recorded
	}
	return shape
}

// recordedTestWindows returns the window each recorded test opens on the agent
// when it runs — the same [req, res] pair the per-test SendMockFilterParamsToAgent
// call sends (HTTP and gRPC; other kinds open none) — for every test case of the
// set, including those this run does not select. A case with no request time
// opens no window and is left out.
func recordedTestWindows(testCases []*models.TestCase) []models.TestWindow {
	out := make([]models.TestWindow, 0, len(testCases))
	for _, tc := range testCases {
		start, end := testWindowOf(tc)
		if start.IsZero() {
			continue
		}
		out = append(out, models.TestWindow{TestCase: tc.Name, Start: start, End: end})
	}
	return out
}

// testWindowOf is the [req, res] window the per-test agent call opens for tc
// (models.RecordedWindow).
func testWindowOf(tc *models.TestCase) (time.Time, time.Time) {
	w := models.RecordedWindow(tc)
	return w.Start, w.End
}

// backgroundMockNames is the names of testSetID's background recordings
// (models.MockFilterParams.BackgroundMocks), under either switch: its
// mappings.yaml worker: mocks and its startup: mocks. Under the proven switch
// the worker scope is the one this run serves (exactPlan.worker: a stale move
// returned to its test is that test's again), otherwise the file's. nil with
// no mapping store, no file, or a file that cannot be read: every miss then
// stays its test's, as before.
func (r *Replayer) backgroundMockNames(ctx context.Context, testSetID string) []string {
	all, _, _, _ := r.backgroundAndWorkerMocksFor(ctx, testSetID, false)
	return all
}

// backgroundExcludedMockNames returns the mock names scoped to testSetID's
// startup, background, or worker traffic rather than to a single test case, so
// leaving one unconsumed during a test never triggers a per-test
// mockSetMismatch, OBSOLETE demotion, or missing-dependency failure:
//   - Under exact serving (KEPLOY_PROVEN=1): post-plan r.exact.worker (which
//     already excludes worker-rule entries, returned drift moves, and any
//     mock owned by a test in r.exact.owned) plus, when !fromWindows (i.e.
//     mappings.yaml was not rejected as source: keploy-test), startupMockNames
//     that landed in r.exact.pool (so dual-listed tests: + startup: mocks
//     owned by r.exact.owned stay enforced, and rejected mappings cannot
//     excuse window-owned mocks).
//   - Without exact serving: startupMockNames (mappings.yaml startup:) plus,
//     when mapping is enabled, session-served worker entries
//     (r.defaultWorkerScope) and the set's remaining mappings.yaml worker:
//     entries (r.backgroundMockNames).
func (r *Replayer) backgroundExcludedMockNames(ctx context.Context, testSetID string, isMappingEnabled, fromWindows bool, startupMockNames []string) []string {
	return r.backgroundExcludedMockNamesWithFileExpected(ctx, testSetID, isMappingEnabled, fromWindows, startupMockNames, nil)
}

func (r *Replayer) backgroundExcludedMockNamesWithFileExpected(ctx context.Context, testSetID string, isMappingEnabled, fromWindows bool, startupMockNames []string, fileExpectedNames map[string]bool) []string {
	var out []string
	seen := make(map[string]bool, len(startupMockNames))
	add := func(name string) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		out = append(out, name)
	}
	if r.exactServing() {
		if r.exact != nil {
			for _, e := range r.exact.worker {
				if fileExpectedNames[e.Name] {
					continue
				}
				add(e.Name)
			}
			if !fromWindows && len(startupMockNames) > 0 {
				inPool := make(map[string]bool, len(r.exact.pool))
				for _, n := range r.exact.pool {
					inPool[n] = true
				}
				for _, n := range startupMockNames {
					if inPool[n] {
						add(n)
					}
				}
			}
		}
		if provenswitch.On() {
			if r.exact == nil {
				return nil
			}
			return out
		}
		// With KEPLOY_PROVEN unset, also exclude the file's worker: and
		// startup: names (including dual-listed entries) so --assert-dependencies
		// and auto-replay keep released verdicts on existing mappings.yaml.
		for _, n := range startupMockNames {
			add(n)
		}
		if isMappingEnabled {
			for _, n := range r.mappingFileBackgroundNames(ctx, testSetID) {
				add(n)
			}
		}
		return out
	}
	for _, n := range startupMockNames {
		add(n)
	}
	if isMappingEnabled {
		for _, n := range r.defaultWorkerScope(ctx, testSetID) {
			add(n)
		}
		for _, n := range r.backgroundMockNames(ctx, testSetID) {
			add(n)
		}
	}
	return out
}

// backgroundMocksOf is backgroundMockNames (all), with, under exact matching,
// the names of its plain startup: mocks (startup,
// models.MockFilterParams.StartupMocks): its startup: mocks in no worker:
// entry of the file, a worker-mock rule's included, and not in the worker
// scope this run serves.
func (r *Replayer) backgroundMocksOf(ctx context.Context, testSetID string) (all, startup []string, derive bool) {
	all, startup, _, derive = r.backgroundAndWorkerMocksOf(ctx, testSetID)
	return all, startup, derive
}

// backgroundAndWorkerMocksOf reads mappings.yaml at most once to compute
// backgroundMocksOf plus the worker-rule mock names (equivalent to
// defaultWorkerScope) for recordedSetShape without a second mappings read.
func (r *Replayer) backgroundAndWorkerMocksOf(ctx context.Context, testSetID string) (all, startup, workerRule []string, derive bool) {
	return r.backgroundAndWorkerMocksFor(ctx, testSetID, true)
}

func (r *Replayer) backgroundAndWorkerMocksFor(ctx context.Context, testSetID string, includeDerivedWorker bool) (all, startup, workerRule []string, derive bool) {
	if r.mappingDB == nil {
		return nil, nil, nil, false
	}
	if includeDerivedWorker && r.config != nil && r.config.DisableMapping {
		return nil, nil, nil, true
	}
	var worker, fileWorker, startupEntries []models.MockEntry
	var keployTestSource bool
	if mr, ok := r.mappingDB.(mappingReader); ok {
		m, err := mr.GetMapping(ctx, testSetID)
		if err != nil {
			r.logger.Debug("could not read the test set's background recordings from its mappings.yaml; every miss stays its test's",
				zap.String("testSetID", testSetID), zap.Error(err))
			return nil, nil, nil, r.exactServing() || (r.exact != nil && r.exact.stopsDerived)
		}
		if m != nil {
			keployTestSource = m.Source == models.MappingSourceKeployTest
			fileWorker = m.Worker
			worker = models.WithoutWorkerRuleEntries(m.Worker)
			if keployTestSource && r.exact != nil && r.exact.stopsDerived {
				// Reject only test entries of source: keploy-test; keep its
				// worker: entries and any startup: entries not owned by a test
				// window, plus derived outside-window entries for staging.
				workerSet := make(map[string]bool, len(m.Worker))
				for _, e := range m.Worker {
					if e.Name != "" {
						workerSet[e.Name] = true
					}
				}
				ownedSet := exactOwnedSet(r.exact)
				for _, e := range m.Startup {
					if e.Name != "" && (workerSet[e.Name] || !ownedSet[e.Name]) {
						startupEntries = append(startupEntries, e)
					}
				}
			} else {
				startupEntries = m.Startup
			}
			if !r.exactServing() && (r.config == nil || !r.config.DisableMapping) {
				workerRule = m.WorkerRuleMockNames()
			}
		} else if r.exact == nil || r.exact.stopsDerived {
			derive = true
		}
	} else {
		var err error
		if startupEntries, err = r.mappingDB.GetStartup(ctx, testSetID); err != nil {
			r.logger.Debug("could not read the test set's startup recordings from its mappings.yaml; every miss stays its test's",
				zap.String("testSetID", testSetID), zap.Error(err))
			return nil, nil, nil, r.exactServing() || (r.exact != nil && r.exact.stopsDerived)
		}
	}
	if r.exact != nil {
		if !r.exact.stopsDerived {
			worker = models.WithoutWorkerRuleEntries(r.exact.worker)
		} else if keployTestSource {
			// Keep only explicit file worker/startup names in BackgroundMocks;
			// let the agent derive outside-window recordings under the
			// 512-entry / 8 MiB cap instead of sending unbounded derived names.
			if includeDerivedWorker {
				derive = true
			}
		}
	}
	all = (&models.Mapping{Worker: worker, Startup: startupEntries}).BackgroundMockNames()
	if !r.exactServing() && r.exact == nil {
		return all, nil, workerRule, derive
	}
	covered := map[string]bool{}
	for _, list := range [][]models.MockEntry{fileWorker, worker} {
		for _, e := range list {
			covered[e.Name] = true
		}
	}
	for _, e := range startupEntries {
		if e.Name != "" && !covered[e.Name] {
			covered[e.Name] = true
			startup = append(startup, e.Name)
		}
	}
	return all, startup, workerRule, derive
}

func exactOwnedSet(p *exactPlan) map[string]bool {
	if p == nil || len(p.owned) == 0 {
		return nil
	}
	out := make(map[string]bool)
	for _, names := range p.owned {
		for _, n := range names {
			if n != "" {
				out[n] = true
			}
		}
	}
	return out
}

// mappingFilePreservedBackgroundNames returns every worker: and startup: mock
// name written in mappings.yaml regardless of disableMapping or whether a test
// also lists the name under tests:, so --remove-unused-mocks never deletes a
// recording that the file's worker: or startup: sections still reference.
// Returns an error when mappings.yaml cannot be read so pruning fails closed
// rather than dropping unverified background entries.
func (r *Replayer) mappingFilePreservedBackgroundNames(ctx context.Context, testSetID string) ([]string, error) {
	if r.mappingDB == nil {
		return nil, nil
	}
	var names []string
	seen := make(map[string]bool)
	add := func(entries []models.MockEntry) {
		for _, e := range entries {
			if e.Name != "" && !seen[e.Name] {
				seen[e.Name] = true
				names = append(names, e.Name)
			}
		}
	}
	if mr, ok := r.mappingDB.(mappingReader); ok {
		m, err := mr.GetMapping(ctx, testSetID)
		if err != nil {
			return nil, err
		}
		if m == nil {
			return nil, nil
		}
		add(m.Worker)
		add(m.Startup)
		return names, nil
	}
	startup, err := r.mappingDB.GetStartup(ctx, testSetID)
	if err != nil {
		return nil, err
	}
	add(startup)
	return names, nil
}

func mergeKeptWorkerScope(base, extra []models.MockEntry) []models.MockEntry {
	out := make([]models.MockEntry, 0, len(base)+len(extra))
	idx := make(map[string]int, len(base)+len(extra))
	for _, e := range base {
		if e.Name == "" {
			continue
		}
		if _, dup := idx[e.Name]; dup {
			continue
		}
		idx[e.Name] = len(out)
		out = append(out, e)
	}
	for _, e := range extra {
		if e.Name == "" {
			continue
		}
		if i, dup := idx[e.Name]; dup {
			// Preserve explicit file worker-rule / curated / optional markers over bare derived entries.
			if models.IsWorkerRuleEntry(e) || models.IsCuratedBackgroundEntry(e) || e.Optional || e.Place != "" {
				out[i] = e
			}
			continue
		}
		idx[e.Name] = len(out)
		out = append(out, e)
	}
	return out
}

// excludeKeptFileWorkerFromWindowMappings removes explicit hand-added worker:
// entries (non-delivery) kept from a rejected source: keploy-test mappings.yaml
// out of window-derived per-test ownership so they land in exactPlan.worker
// rather than being trapped in a single test's owned list. Worker-rule and
// curated-background entries remain governed by newExactPlanWithExcluded's
// reusableWorker guard (which fails closed on deliveries and unmarked writes).
func excludeKeptFileWorkerFromWindowMappings(mappings map[string][]models.MockEntry, fileWorker []models.MockEntry, stored ...[]*models.Mock) map[string][]models.MockEntry {
	if len(mappings) == 0 || len(fileWorker) == 0 {
		return mappings
	}
	storedByName := make(map[string]*models.Mock)
	for _, list := range stored {
		for _, mk := range list {
			if mk != nil && mk.Name != "" {
				if _, seen := storedByName[mk.Name]; !seen {
					storedByName[mk.Name] = mk
				}
			}
		}
	}
	strip := make(map[string]bool, len(fileWorker))
	for _, e := range fileWorker {
		if e.Name == "" || e.Drift || e.Owner != "" || models.IsWorkerRuleEntry(e) || models.IsCuratedBackgroundEntry(e) {
			continue
		}
		if mk, ok := storedByName[e.Name]; ok && models.IsMessageDelivery(mk) {
			continue
		}
		strip[e.Name] = true
	}
	if len(strip) == 0 {
		return mappings
	}
	out := make(map[string][]models.MockEntry, len(mappings))
	for testID, entries := range mappings {
		kept := make([]models.MockEntry, 0, len(entries))
		for _, e := range entries {
			if strip[e.Name] {
				continue
			}
			kept = append(kept, e)
		}
		out[testID] = kept
	}
	return out
}

func (r *Replayer) mappingFileBackgroundNames(ctx context.Context, testSetID string) []string {
	if r.mappingDB == nil || (r.config != nil && r.config.DisableMapping) {
		return nil
	}
	mr, ok := r.mappingDB.(mappingReader)
	if !ok {
		entries, err := r.mappingDB.GetStartup(ctx, testSetID)
		if err != nil {
			return nil
		}
		out := make([]string, 0, len(entries))
		for _, e := range entries {
			if e.Name != "" {
				out = append(out, e.Name)
			}
		}
		return out
	}
	m, err := mr.GetMapping(ctx, testSetID)
	if err != nil || m == nil {
		return nil
	}
	out := make([]string, 0, len(m.Worker)+len(m.Startup))
	for _, e := range m.Worker {
		if e.Name != "" {
			out = append(out, e.Name)
		}
	}
	for _, e := range m.Startup {
		if e.Name != "" {
			out = append(out, e.Name)
		}
	}
	return out
}

// workerRuleMockNames is the names of the mocks testSetID's worker-mock rules
// marked (models.Mapping.WorkerRuleMockNames): nil with no mapping store, no file, or a
// file that cannot be read.
func (r *Replayer) workerRuleMockNames(ctx context.Context, testSetID string) []string {
	mr, ok := r.mappingDB.(mappingReader)
	if !ok {
		return nil
	}
	m, err := mr.GetMapping(ctx, testSetID)
	if err != nil || m == nil {
		return nil
	}
	return m.WorkerRuleMockNames()
}

// SendMockFilterParamsToAgent sends filtering parameters to agent instead of
// sending filtered mocks. consumed is the set's consumed history and region its
// per-test mocks (nil until the set's StoreMocks); the agent client decides how
// much of the history the call carries (models.ConsumedSync,
// models.ConsumedScopeHeader). shape is only meaningful on the set's staging
// call (see recordedSetShape); pass the zero value on per-test calls.
func (r *Replayer) SendMockFilterParamsToAgent(ctx context.Context, expectedMockMapping []string, afterTime, beforeTime time.Time, consumed *models.ConsumedHistory, region map[string]struct{}, useMappingBased bool, shape recordedSetShape, open *testOpening) error {
	if !r.instrument {
		r.logger.Debug("Keploy will not filter and set mocks when base path is provided", zap.String("base path", targetLogName(ctx, r.config.Test.BasePath)))
		return nil
	}

	// Build filter parameters. Default to strict=true when r.config is
	// nil (unit tests, embedders) — matches the shipped default in
	// config.Test.StrictMockWindow. The env override applies at the
	// agent so KEPLOY_STRICT_MOCK_WINDOW=0 still opts out without
	// touching code.
	strictMockWindow := r.strictMockWindow()
	// EXPERIMENTAL, default OFF: when KEPLOY_AGENT_OWNS_CONSUMED is set, the
	// agent applies filterOutDeleted from its own persistent consumption history
	// instead of us re-sending the ever-growing TotalConsumedMocks map every
	// testcase (O(testcases^2) marshaling). We then send a nil map to eliminate
	// that cost. Off by default so behaviour is byte-identical until proven
	// equivalent by the golden-reference harness.
	agentOwnsConsumed := os.Getenv("KEPLOY_AGENT_OWNS_CONSUMED") == "1" ||
		strings.EqualFold(os.Getenv("KEPLOY_AGENT_OWNS_CONSUMED"), "true")
	consumedForAgent, history := consumed.Map(), consumed
	if agentOwnsConsumed {
		consumedForAgent, history = nil, nil
	}
	// A replacement agent has no history to own, and never will for the mocks
	// consumed before it started. Send ours instead of letting it filter from
	// its own (empty) record.
	//
	// STICKY, not just this call. The flag is evaluated per request
	// (pkg/service/agent/agent.go), so handing the replacement one seeded call
	// and then reverting to AgentOwnsConsumed on every later per-test call would
	// put it straight back to filtering against an empty map — already-consumed
	// mocks re-served for the rest of the run. Once an agent has been replaced,
	// the CLI's map is the only complete record there is.
	if agentOwnsConsumed && r.agentConsumedHistoryUnusable() {
		agentOwnsConsumed = false
		consumedForAgent, history = consumed.Map(), consumed
		r.logger.Debug("sending the CLI's consumed-mock history: KEPLOY_AGENT_OWNS_CONSUMED is set but "+
			"the agent's own history is no longer authoritative for this run — either it was replaced "+
			"mid-run, or a retry cycle rewound the CLI's map and nothing rewinds the agent's",
			zap.Int("consumed", len(consumedForAgent)))
	}
	params := models.MockFilterParams{
		AfterTime:                   afterTime,
		BeforeTime:                  beforeTime,
		FirstRecordedTestStart:      shape.firstTestStart,
		RecordedWindows:             shape.windows,
		BackgroundMocks:             shape.background,
		DeriveBackgroundFromWindows: shape.deriveBackground,
		AppendDerivedBackground:     shape.appendDerivedBackground,
		StartupMocks:                shape.startup,
		WorkerRuleMocks:             shape.workerRuleMocks,
		SessionCalls:                shape.sessionCalls,
		MockMapping:                 expectedMockMapping,
		UseMappingBased:             useMappingBased || r.exact != nil,
		AgentOwnsConsumed:           agentOwnsConsumed,
		TotalConsumedMocks:          consumedForAgent,
		ConsumedRewinds:             consumed.Rewinds(),
		ConsumedHistory:             history,
		ConsumedRegion:              region,
		StrictMockWindow:            strictMockWindow,
	}
	// A test case's opening: the values its request gives, its absent
	// propagated headers, and in record's full round the request itself
	// (testOpening). nil on the set's staging.
	if open != nil {
		params.OpenTestID = open.testID
		params.Variables, params.TestRequest = open.vars, open.request
		params.AbsentPropagatedHeaders = open.absentPropagated
		params.AbsentHopMintedHeaders = open.absentHopMinted
		params.AbsentMintedAgentKeys = open.absentMintedKeys
		params.ExcusedAbsentHeaderNames = open.excusedAbsentNames
		if !provenswitch.On() {
			params.TolerateAbsentHeaderKeys = open.tolerateAbsentHeaderKeys
		}
	}
	// Under the proven switch the set's staging call (no mapping, from
	// BaseTime) stages the set once, and the agent then serves its pool
	// (exact.go).
	if r.exact != nil && afterTime.Equal(models.BaseTime) && len(expectedMockMapping) == 0 {
		params.Exact = &models.ExactServing{
			Stage:      true,
			Pool:       append([]string(nil), r.exact.pool...),
			Worker:     r.exact.staged(),
			Order:      r.exact.stagedOrder(),
			Owners:     r.exact.stagedOwners(),
			OwnerOrder: append([]string(nil), r.exact.order...),
		}
		if r.exact.background {
			params.Exact.Background = models.RecordedWithS12Routing
		}
	}

	// Send parameters to agent for filtering and mock updates
	err := r.sendFilter(ctx, params)
	if err != nil {
		utils.LogError(r.logger, err, "failed to update mock parameters on agent")
		return err
	}
	if ex := params.Exact; ex != nil && ex.Stage && ex.Background != "" {
		r.confirmBackground(ex.Background)
	}
	// The agent holds the run's order from here: the ends of the run's
	// passes tell it what the run passed (passExactRun).
	if ex := params.Exact; ex != nil && ex.Stage {
		r.exact.ordered = len(ex.Order) > 0
	}

	r.logger.Debug("Successfully sent mock filter parameters to agent",
		zap.Bool("useMappingBased", params.UseMappingBased),
		zap.Int("mockMappingCount", len(expectedMockMapping)))

	return nil
}

// mockStatsProbeTimeout bounds each /mock/stats read in the agent-replacement
// guard.
//
// The shared AgentClient is built with http.Client{} and no timeout, so without
// a per-call deadline a WEDGED agent — as opposed to a dead one, which fails
// fast — blocks this guard for as long as the test-set context lives. A
// pre-first-test gate that can hang is worse than the defect it guards: the run
// stops with no verdict at all instead of proceeding. pkg/service/mock/replay.go
// bounds its own served-mocks poll for exactly this reason.
//
// Generous for what it covers (one local HTTP round trip to the agent) so a
// merely busy agent is never mistaken for a wedged one.
// vars, not consts, so tests can shrink them rather than wait them out.
var (
	mockStatsProbeTimeout = 10 * time.Second

	// agentRepairTimeout bounds the whole re-registration. Bounding only the
	// probe would move the hang rather than remove it: MockOutgoing, StoreMocks,
	// UpdateMockParams and MakeAgentReadyForDockerCompose all go through the
	// same timeout-less AgentClient (pkg/platform/http/agent.go), so a wedged
	// agent would simply block at the first of them instead.
	//
	// Generous because StoreMocks streams the whole corpus, which is the one
	// genuinely large call here; the point is a ceiling, not a tight bound.
	agentRepairTimeout = 2 * time.Minute
)

// probeMockStats reads the agent's stats under mockStatsProbeTimeout.
func (r *Replayer) probeMockStats(ctx context.Context) (models.MockStats, error) {
	probeCtx, cancel := context.WithTimeout(ctx, mockStatsProbeTimeout)
	defer cancel()
	return r.instrumentation.GetMockStats(probeCtx)
}

// agentHoldsStoredCorpus decides whether the agent's loaded-mock count proves
// the corpus stored for this test set is still on the agent the tests would
// fire against. The loaded count is only ever written by StoreMocks on the
// agent process, so any non-zero value means that process received our store;
// zero while a non-empty corpus was stored is the replacement-agent signature
// (an agent the bring-up retry started that was not set up again).
func agentHoldsStoredCorpus(stored, loaded int) bool {
	return stored == 0 || loaded > 0
}

// ensureAgentHoldsStoredMocks verifies, after the docker-compose bring-up and
// before the first test of the set fires, that the agent still holds the mock
// corpus the setup stored on it, and re-registers the session with a
// replacement agent when it does not.
//
// Why this exists: the compose bring-up retry (pkg/client/app,
// shouldRetryComposeUp) answers a transient dependency crash by running `up`
// again, and compose can replace the injected keploy-agent there: it starts
// again an agent it stopped (every service attached), or recreates one (a
// recreate flag), and the replacement boots empty. The CLI's agent session
// sets the replacement up again once it answers (pkg/platform/http/
// session.go); this is the check that it took, and the repair when it did not.
// All of the session's replay state - the stored corpus, the proxy's mock
// manager, the mock filter params - lived in the agent that went away, and
// the straight-line setup above has already run: unrepaired, the tests fire
// against an agent holding nothing and the run reports zero executed tests
// (keploy#4614).
//
// The probe is the agent's non-draining /mock/stats loaded count rather than
// GetConsumedMocks: that one drains, and polling it here would steal entries
// the caller is about to fold into its initial-setup baseline.
//
// On a detected replacement the session is re-registered in the same order the
// setup used (BeforeTestSetCompose -> MockOutgoing -> StoreMocks ->
// SendMockFilterParamsToAgent -> MakeAgentReadyForDockerCompose) and the result
// is confirmed via stats; when the re-registration does not take, the test set
// fails loudly instead of proceeding mockless. When it fails and the app's
// container is no longer running, the failure names the app's exit rather than
// a replaced agent (appExitFailure).
//
// The whole repair runs under agentRepairTimeout, and from the moment a
// replacement is detected every later filter-params send carries the CLI's own
// consumption history (see agentHistoryIncompleteForRun).
//
// Whether the replacement holds this set's evidence is not decided here,
// where it is noticed, but from whether the application ran against the
// agent it replaced (agentStartedBeforeApp, after this): an agent found
// replaced here may be the bring-up retry's whose setup did not take, or one
// docker started again under an app that had started.
func (r *Replayer) ensureAgentHoldsStoredMocks(ctx context.Context, testRunID, testSetID string, outgoingOpts models.OutgoingOptions, filteredMocks, unfilteredMocks []*models.Mock, totalConsumedMocks *models.ConsumedHistory, useMappingBased bool, testCases []*models.TestCase) error {
	stored := len(filteredMocks) + len(unfilteredMocks)
	if !r.instrument || stored == 0 {
		return nil
	}

	stats, err := r.probeMockStats(ctx)
	if err != nil {
		// The probe itself failed. A transport blip is not evidence of a
		// replacement, so retry once before concluding anything; if the agent
		// still does not answer, fall through to the re-registration, which
		// fails loudly when the agent is genuinely gone.
		stats, err = r.probeMockStats(ctx)
		if err != nil {
			// ...unless the agent cannot answer this route AT ALL: one that
			// predates /mock/stats, or whose service has no reader. That is
			// version skew, not a replaced agent, and it is unfalsifiable from
			// here — re-registering would "confirm" against the same silence
			// and fail every docker-compose test set on an older agent. Leave
			// the run exactly as it was before this check existed.
			if errors.Is(err, models.ErrMockStatsUnsupported) {
				r.logger.Debug("agent cannot report mock stats; skipping the stored-mocks check for this test set",
					zap.String("testSetID", testSetID), zap.Error(err))
				return nil
			}
			r.logger.Warn("could not verify the agent's stored mocks before firing tests; attempting re-registration",
				zap.String("testSetID", testSetID), zap.Error(err))
		}
	}
	if err == nil && agentHoldsStoredCorpus(stored, stats.Loaded) {
		return nil
	}

	// An agent that does not answer at all may have gone with the app rather
	// than been replaced (see appExitFailure), so say which before concluding.
	// The re-registration below runs either way, exactly as before: only what
	// is reported changes.
	var appExit error
	if err != nil {
		appExit = r.appContainerExit(ctx)
	}
	if appExit != nil {
		r.logger.Warn("keploy-agent does not answer and the application's container is no longer running; re-registering the session's mocks before any test fires all the same",
			zap.String("testSetID", testSetID), zap.Int("stored", stored), zap.Error(appExit))
	} else {
		r.logger.Warn("keploy-agent no longer holds this test set's stored mocks (it was replaced during the docker compose bring-up); re-registering the session's mocks with the replacement before any test fires",
			zap.String("testSetID", testSetID), zap.Int("stored", stored), zap.Int("agentLoaded", stats.Loaded))
	}

	// Latch here, at the moment we conclude the agent was replaced, so EVERY
	// later send carries the CLI's consumption map — not just the one below.
	// The agent picks its filter source per request (pkg/service/agent), and a
	// replacement's own history is missing everything consumed before it
	// started, so handing filtering back to it on the next per-test call would
	// re-serve already-consumed mocks for the rest of the run.
	r.agentHistoryIncompleteForRun.Store(true)

	// One ceiling for the whole repair; see agentRepairTimeout.
	ctx, cancelRepair := context.WithTimeout(ctx, agentRepairTimeout)
	defer cancelRepair()

	// If this test set was staged for exact serving, confirm the replacement
	// agent also advertises exact serving before re-registering: sending
	// exact-only (zero-window) filters to an older replacement agent
	// (<= v3.13.23) would fail every test case in the set.
	if r.exactServing() {
		if prober, ok := r.instrumentation.(pkg.ExactServingProber); ok {
			supported, attempts, probeErr := r.probeExactServingWithRetry(ctx, prober)
			if probeErr != nil {
				if exitErr := r.appExitFailure(ctx, testSetID, probeErr); exitErr != nil {
					return exitErr
				}
				if r.logger != nil {
					r.logger.Error("replacement agent exact-serving health probe failed; stopping the run instead of falling back to legacy matching",
						zap.String("test_set", testSetID),
						zap.Int("attempts", attempts),
						zap.Error(probeErr))
				}
				return fmt.Errorf("%w: keploy-agent was replaced during the docker compose bring-up and probing the replacement for exact serving failed after %d attempts; stopping the run: %v", models.ErrExactServingAgentReplaced, attempts, probeErr)
			}
			if !supported {
				if r.logger != nil {
					r.logger.Error("replacement agent does not advertise exact serving; stopping the run",
						zap.String("test_set", testSetID))
				}
				return fmt.Errorf("%w: keploy-agent was replaced during the docker compose bring-up with an older agent that does not advertise exact serving; stopping the run for test set %q", models.ErrExactServingAgentReplaced, testSetID)
			}
		}
	}

	// Same first step as the setup sequence. The hook rotates the agent's
	// per-test-set debug sink (under KEPLOY_DEBUG_FILE) and runs any non-default
	// AgentHooks; both live in the agent process that just went away. Losing the
	// rotation costs precisely the artifact someone would want when asking why
	// the agent was replaced. Non-fatal here, as it is at the setup call site.
	//
	// r.firstRun is already false by now (setup clears it), which is correct: a
	// repair is not the first run and must not re-trigger first-run cleanup.
	if err := r.hookImpl.BeforeTestSetCompose(ctx, testRunID, testSetID, r.firstRun); err != nil {
		utils.LogError(r.logger, err, "failed to re-run BeforeTestSetCompose hook on the replacement agent")
	}
	// A replacement agent knows no list: it is handed it again.
	if err := realclient.Keep(ctx, r.logger, r.instrumentation, r.mockReal()); err != nil {
		return fmt.Errorf("keploy-agent was replaced during the docker compose bring-up and handing it test set %q's mock.real failed: %w", testSetID, err)
	}
	r.realPushed.Store(true)
	// The set's reads are its, as the set's own session said
	// (mockOutgoingForTestSet).
	outgoingOpts.ReadsSetEnds = provenswitch.On()
	if err := r.instrumentation.MockOutgoing(r.withTestSetSession(ctx, testSetID), outgoingOpts); err != nil {
		if exitErr := r.appExitFailure(ctx, testSetID, err); exitErr != nil {
			return exitErr
		}
		return fmt.Errorf("keploy-agent was replaced during the docker compose bring-up and re-registering test set %q's mocks failed at MockOutgoing: %w", testSetID, err)
	}
	if err := r.instrumentation.StoreMocks(ctx, filteredMocks, unfilteredMocks); err != nil {
		if mockRefusal(ctx, err) == nil {
			if exitErr := r.appExitFailure(ctx, testSetID, err); exitErr != nil {
				return exitErr
			}
		}
		return fmt.Errorf("keploy-agent was replaced during the docker compose bring-up and re-registering test set %q's mocks failed at StoreMocks: %w", testSetID, err)
	}
	if !r.exactMatchingForSet() {
		if ack, ok := r.instrumentation.(pkg.ExactStoreAckReader); ok && ack.AgentStoreMocksExactAck() {
			return fmt.Errorf("%w (test_set=%q)", models.ErrExactServingAgentMismatch, testSetID)
		}
	}
	if obs, ok := r.hookImpl.(MocksStoredHook); ok {
		obs.AfterMocksStored(ctx, testSetID)
	}
	if err := r.SendMockFilterParamsToAgent(ctx, []string{}, models.BaseTime, time.Now(), totalConsumedMocks, pkg.PerTestRegion(filteredMocks), useMappingBased, r.recordedSetShape(ctx, testSetID, testCases), nil); err != nil {
		if exitErr := r.appExitFailure(ctx, testSetID, err); exitErr != nil {
			return exitErr
		}
		return fmt.Errorf("keploy-agent was replaced during the docker compose bring-up and re-registering test set %q's mocks failed at the filter params: %w", testSetID, err)
	}
	// Same soft-fail as the setup call site: a readiness-file write that fails
	// does not stop the run (the compose healthchecks only gate app startup).
	// A proven-switch refusal does stop it, as it does there.
	if err := r.instrumentation.MakeAgentReadyForDockerCompose(ctx); err != nil {
		if errors.Is(err, provenswitch.ErrAgentSwitch) {
			return fmt.Errorf("keploy-agent was replaced during the docker compose bring-up and the new one cannot be run against: %w", err)
		}
		utils.LogError(r.logger, err, "Failed to make the request to make agent ready for the docker compose")
	}
	confirmed, err := r.probeMockStats(ctx)
	if err != nil {
		if errors.Is(err, models.ErrMockStatsUnsupported) {
			// Re-registration ran; this agent simply cannot report the result.
			// The session is no worse off than before the check existed, so do
			// not fail the set on an answer nobody can give.
			r.logger.Debug("agent cannot report mock stats; accepting the re-registration unconfirmed",
				zap.String("testSetID", testSetID))
			return nil
		}
		if exitErr := r.appExitFailure(ctx, testSetID, err); exitErr != nil {
			return exitErr
		}
		return fmt.Errorf("keploy-agent was replaced during the docker compose bring-up and re-registering test set %q's mocks could not be confirmed: %w", testSetID, err)
	}
	if !agentHoldsStoredCorpus(stored, confirmed.Loaded) {
		return fmt.Errorf("keploy-agent was replaced during the docker compose bring-up; re-registering test set %q's mocks did not take (the agent still reports no stored mocks), refusing to fire tests against a mockless agent", testSetID)
	}

	r.logger.Info("re-registered the session's mocks with the replacement keploy-agent",
		zap.String("testSetID", testSetID), zap.Int("mocks", stored))
	return nil
}

// appContainerExit is the application's container no longer running, as the
// instrumentation reports it (AppContainerExitReader), and nil while it runs,
// when the instrumentation cannot tell, or once ctx has ended: an interrupted
// or timed-out run is reported as it always was.
func (r *Replayer) appContainerExit(ctx context.Context) error {
	reader, ok := r.instrumentation.(AppContainerExitReader)
	if !ok || ctx.Err() != nil {
		return nil
	}
	return reader.AppContainerExit(ctx)
}

// appExitFailure is ensureAgentHoldsStoredMocks' failure when setting
// keploy-agent up again failed (agentErr) and the application's container is
// no longer running, and nil when it runs or that cannot be told; the caller
// then reports the agent as replaced, as before.
//
// Under docker compose the agent is a service in the app's project, and
// compose stops every service the moment the app's container exits. The agent
// that does not answer is then not a replaced one, and "replaced" sends
// whoever reads it after the wrong thing: what failed is the app, and its own
// output says why, so its recent log lines are shown after the failure's
// line, on the console alone (showAppLogs): never in keploy's log.
func (r *Replayer) appExitFailure(ctx context.Context, testSetID string, agentErr error) error {
	exit := r.appContainerExit(ctx)
	if exit == nil {
		return nil
	}
	r.logger.Error("the application's container is no longer running, and keploy-agent could not be set up for this test set during the docker compose bring-up; no test of this set was run",
		zap.String("testSetID", testSetID), zap.Error(exit),
		zap.String("next_step", "fix why the application exited: its last log lines follow this line on the console"))
	r.showAppLogs(r.instrumentation.GetRecentAppLogs(ctx))
	return fmt.Errorf("%w during the docker compose bring-up, before test set %q ran any test; setting keploy-agent up for it failed as well: %w", exit, testSetID, agentErr)
}

// showAppLogs shows the application's last log lines keploy took on the
// console (appConsole), between two lines that say whose they are, as the
// app's own output reaches it: cut by the active redactor's child-output
// rules (log.ChildOutputWriter), and never through keploy's logger. The
// logger writes every line to this run's log file as well, and a recovered
// panic sends that file's tail to Sentry: the app's lines carry its traffic
// and its secrets.
func (r *Replayer) showAppLogs(appLogs string) {
	appLogs = strings.TrimRight(appLogs, "\r\n")
	if appLogs == "" {
		return
	}
	console := r.appConsole
	if console == nil {
		console = keployLog.PrimarySink()
	}
	w := keployLog.NewChildOutputWriter(console)
	_, _ = io.WriteString(w, "--- the application's last log lines ---\n"+appLogs+"\n--- end of the application's log lines ---\n")
	_ = w.Flush()
}

type reportStreamReader interface {
	StreamReport(ctx context.Context, testRunID string, testSetID string, onTest func(*models.TestResult) error) (*models.TestReport, error)
}

func (r *Replayer) GetTestSetStatus(ctx context.Context, testRunID string, testSetID string) (models.TestSetStatus, error) {
	var (
		testReport *models.TestReport
		err        error
	)
	if sr, ok := r.reportDB.(reportStreamReader); ok {
		testReport, err = sr.StreamReport(ctx, testRunID, testSetID, func(*models.TestResult) error { return nil })
	} else {
		testReport, err = r.reportDB.GetReport(ctx, testRunID, testSetID)
	}
	if err != nil {
		return models.TestSetStatusFailed, fmt.Errorf("failed to get report: %w", err)
	}
	status, err := models.StringToTestSetStatus(testReport.Status)
	if err != nil {
		return models.TestSetStatusFailed, fmt.Errorf("failed to convert string to test set status: %w", err)
	}
	return status, nil
}

func (r *Replayer) CompareHTTPResp(tc *models.TestCase, actualResponse *models.HTTPResp, testSetID string, emitFailureLogs bool) (bool, *models.Result) {
	return r.compareHTTPResp(tc, actualResponse, testSetID, emitFailureLogs)
}

// schemaMatch reports whether a response is compared by its body's schema
// alone (test.schemaMatch, --schema-match). Never under the proven switch,
// where every response body is compared (design v14 U18: the setting is
// deleted at the flip): a schema match passes a value that changed, a field
// that was added and a reorder of same-shaped elements, so a response that
// differs would pass. The setting is then ignored, said once.
func (r *Replayer) schemaMatch() bool {
	if !r.config.Test.SchemaMatch {
		return false
	}
	if provenswitch.On() {
		r.noteIgnored("schemaMatch (--schema-match)", "every response body is compared, value by value")
		return false
	}
	return true
}

// SetEnvRewrites sets the admission-rewritten environment variable pairs for
// auto-replay sessions (nil clears). Never set on manual or local cloud replay.
func (r *Replayer) SetEnvRewrites(rewrites []models.EnvRewrite) {
	if len(rewrites) == 0 {
		r.envRewrites.Store(nil)
		return
	}
	cp := append([]models.EnvRewrite(nil), rewrites...)
	r.envRewrites.Store(&cp)
}

// EnvRewrites returns the active auto-replay EnvRewrite list, or nil.
func (r *Replayer) EnvRewrites() []models.EnvRewrite {
	if r == nil {
		return nil
	}
	p := r.envRewrites.Load()
	if p == nil || len(*p) == 0 {
		return nil
	}
	return *p
}

// compareHTTPResp is CompareHTTPResp with the matcher's options added.
func (r *Replayer) compareHTTPResp(tc *models.TestCase, actualResponse *models.HTTPResp, testSetID string, emitFailureLogs bool, opts ...httpMatcher.MatchOption) (bool, *models.Result) {
	// The matcher's lines, a failure's diff with both bodies among them, on
	// the run's console alone (Replayer.console), none without one.
	baseOpts := []httpMatcher.MatchOption{r.autoHeaderNoiseOpt(), httpMatcher.WithConsole(r.console)}
	if rw := r.EnvRewrites(); len(rw) > 0 {
		baseOpts = append(baseOpts, httpMatcher.WithEnvRewrites(rw))
	}
	if absentOpt, commit := r.absentResponseHeadersOpt(testSetID, tc); absentOpt != nil {
		baseOpts = append(baseOpts, absentOpt)
		defer commit()
	}
	opts = append(baseOpts, opts...)
	noiseConfig := r.httpNoiseConfig(testSetID, tc)
	originalBodySize := originalHTTPRespBodySize(tc, actualResponse)

	if r.schemaMatch() {
		pass, result := httpMatcher.MatchSchema(tc, actualResponse, r.logger, opts...)
		normalizeHTTPRespForReport(tc, actualResponse, originalBodySize)
		return pass, result
	}

	pass, result := httpMatcher.Match(tc, actualResponse, noiseConfig, r.config.Test.IgnoreOrdering, r.config.Test.CompareAll, r.logger, emitFailureLogs, opts...)
	normalizeHTTPRespForReport(tc, actualResponse, originalBodySize)

	return pass, result
}

func (r *Replayer) compareHTTPRespForReplay(tc *models.TestCase, actualResponse *models.HTTPResp, testSetID string, emitFailureLogs bool, opts ...httpMatcher.MatchOption) (bool, *models.Result) {
	// On the run's console alone, as compareHTTPResp's.
	baseOpts := []httpMatcher.MatchOption{r.autoHeaderNoiseOpt(), httpMatcher.WithConsole(r.console)}
	if rw := r.EnvRewrites(); len(rw) > 0 {
		baseOpts = append(baseOpts, httpMatcher.WithEnvRewrites(rw))
	}
	if absentOpt, commit := r.absentResponseHeadersOpt(testSetID, tc); absentOpt != nil {
		baseOpts = append(baseOpts, absentOpt)
		defer commit()
	}
	opts = append(baseOpts, opts...)
	noiseConfig := r.httpNoiseConfig(testSetID, tc)
	originalBodySize := originalHTTPRespBodySize(tc, actualResponse)

	if r.schemaMatch() {
		pass, result := httpMatcher.MatchSchema(tc, actualResponse, r.logger, opts...)
		normalizeHTTPRespForReport(tc, actualResponse, originalBodySize)
		return pass, result
	}

	if emitFailureLogs {
		pass, result := httpMatcher.Match(tc, cloneHTTPResp(actualResponse), noiseConfig, r.config.Test.IgnoreOrdering, r.config.Test.CompareAll, r.logger, false, opts...)
		if pass {
			// The quiet pre-match prints nothing, its pass line included:
			// print it here, as Match does when it emits its logs.
			httpMatcher.PrintPassLine(tc, r.logger, opts...)
			normalizeHTTPRespForReport(tc, actualResponse, originalBodySize)
			return pass, result
		}
		// Skipped outright when the auto-pass is off (auto-replay, the proven
		// switch) rather than left to the helper: this quiet pre-match exists
		// only so the auto-pass gets its shot before failure logs are emitted,
		// and calling the helper here as well as below would log the skip twice
		// for the same test case.
		if !r.additiveAutoPassOff() && r.autoPassHTTPResponseSchemaAddition(tc, actualResponse, testSetID, noiseConfig, result) {
			httpMatcher.PrintPassLine(tc, r.logger, opts...)
			normalizeHTTPRespForReport(tc, actualResponse, originalBodySize)
			return true, result
		}
	}

	pass, result := httpMatcher.Match(tc, actualResponse, noiseConfig, r.config.Test.IgnoreOrdering, r.config.Test.CompareAll, r.logger, emitFailureLogs, opts...)
	normalizeHTTPRespForReport(tc, actualResponse, originalBodySize)
	if !pass && r.autoPassHTTPResponseSchemaAddition(tc, actualResponse, testSetID, noiseConfig, result) {
		return true, result
	}

	return pass, result
}

// absentResponseHeadersOpt wires TestResponseAbsentHeadersProvider (when
// implemented by r.hookImpl) into httpMatcher.Match. The returned commit
// closure records any excused absent response headers into r.absentExcused
// once per comparison so quiet pre-match + logging match never double-count.
func (r *Replayer) absentResponseHeadersOpt(testSetID string, tc *models.TestCase) (httpMatcher.MatchOption, func()) {
	if tc == nil {
		return nil, nil
	}
	prov, ok := r.hookImpl.(TestResponseAbsentHeadersProvider)
	if !ok {
		return nil, nil
	}
	reasons := prov.AbsentResponseHeaders(testSetID, tc)
	if len(reasons) == 0 {
		if tc.Name != "" {
			r.absentExcused.clearResponseExcused(tc.Name)
		}
		return nil, nil
	}
	keys := make(map[string]struct{}, len(reasons))
	normReasons := make(map[string]AbsentHeaderReason, len(reasons))
	for k, reason := range reasons {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "" || models.IsProtectedHeader(lk) {
			continue
		}
		keys[lk] = struct{}{}
		normReasons[lk] = reason
	}
	if len(keys) == 0 {
		if tc.Name != "" {
			r.absentExcused.clearResponseExcused(tc.Name)
		}
		return nil, nil
	}
	excused := make(map[string]struct{})
	opt := httpMatcher.WithAbsentResponseHeaders(keys, func(k string) {
		excused[k] = struct{}{}
	})
	testName := tc.Name
	commit := func() {
		if len(excused) > 0 {
			r.absentExcused.recordResponseExcused(testName, excused, normReasons)
		} else if testName != "" {
			r.absentExcused.clearResponseExcused(testName)
		}
	}
	return opt, commit
}

// autoHeaderNoiseOpt ignores response headers Keploy already treats as
// per-request volatile for egress mock matching — X-Request-Id, Date, W3C and
// Datadog trace ids, cloud signing headers — so a test whose status and body
// match cannot fail on a value the application mints fresh every call.
//
// Honours the existing --disableAutoHeaderNoise flag, which until now only
// covered mock matching. One switch, both places.
func (r *Replayer) autoHeaderNoiseOpt() httpMatcher.MatchOption {
	return httpMatcher.WithAutoHeaderNoise(!r.config.Test.DisableAutoHeaderNoise)
}

func (r *Replayer) httpNoiseConfig(testSetID string, tc *models.TestCase) map[string]map[string][]string {
	noiseConfig := deepCopyNoiseConfig(r.config.Test.GlobalNoise.Global)
	if tsNoise, ok := r.config.Test.GlobalNoise.Testsets[testSetID]; ok {
		noiseConfig = LeftJoinNoise(noiseConfig, tsNoise)
	}
	if tc != nil {
		noiseConfig = httpMatcher.AddEndpointNoise(noiseConfig, r.config.Test.GlobalNoise.Endpoints, tc)
	}

	return noiseConfig
}

func deepCopyNoiseConfig(src map[string]map[string][]string) map[string]map[string][]string {
	if src == nil {
		return nil
	}

	dst := make(map[string]map[string][]string, len(src))
	for key, inner := range src {
		if inner == nil {
			dst[key] = nil
			continue
		}

		copiedInner := make(map[string][]string, len(inner))
		for innerKey, values := range inner {
			if values == nil {
				copiedInner[innerKey] = nil
				continue
			}

			copiedInner[innerKey] = append([]string(nil), values...)
		}

		dst[key] = copiedInner
	}

	return dst
}

func cloneHTTPResp(resp *models.HTTPResp) *models.HTTPResp {
	if resp == nil {
		return nil
	}

	clone := *resp
	if resp.Header != nil {
		clone.Header = make(map[string]string, len(resp.Header))
		for key, value := range resp.Header {
			clone.Header[key] = value
		}
	}

	return &clone
}

func originalHTTPRespBodySize(tc *models.TestCase, actualResponse *models.HTTPResp) int64 {
	if tc == nil || actualResponse == nil || !tc.HTTPResp.BodySkipped {
		return 0
	}

	return int64(len(actualResponse.EffectiveBodyBytes()))
}

func normalizeHTTPRespForReport(tc *models.TestCase, actualResponse *models.HTTPResp, originalBodySize int64) {
	if tc == nil || actualResponse == nil || !tc.HTTPResp.BodySkipped {
		return
	}

	actualResponse.BodySize = originalBodySize
	actualResponse.BodySkipped = true
	actualResponse.Body = ""
	actualResponse.BodyRaw = nil
}

func (r *Replayer) autoPassHTTPResponseSchemaAddition(tc *models.TestCase, actualResponse *models.HTTPResp, testSetID string, noiseConfig map[string]map[string][]string, result *models.Result) bool {
	// Auto-replay never auto-passes an additive change. The pass is for a NEWER
	// build that legitimately grew a response field; auto-replay runs the binary
	// it just recorded, so it cannot have grown one. An addition here is
	// nondeterminism or a mock served from the wrong window, and waving it
	// through hides exactly the class of defect auto-replay exists to catch. Let
	// it fall through to the normal verdict so the caller grades it instead.
	if r.config.Test.AutoReplay {
		if qualifiesForHTTPResponseSchemaAdditionPass(result) {
			r.logger.Info("skipping additive response-schema auto-pass during auto-replay",
				zap.String("testcase", tc.Name),
				zap.String("testset", testSetID))
		}
		return false
	}
	// The proven model asserts every response field: a response that gained a
	// field is a difference like any other, and the test fails on it.
	if provenswitch.On() {
		if qualifiesForHTTPResponseSchemaAdditionPass(result) {
			r.logger.Info("not auto-passing an additive response-schema change: every response field is asserted (KEPLOY_PROVEN=1)",
				zap.String("testcase", tc.Name),
				zap.String("testset", testSetID))
		}
		return false
	}
	if !qualifiesForHTTPResponseSchemaAdditionPass(result) {
		return false
	}

	assessment, assessmentErr := matcherUtils.ComputeFailureAssessmentJSON(
		tc.HTTPResp.Body,
		actualResponse.Body,
		bodyNoiseForTestCase(tc.Noise, noiseConfig),
		r.config.Test.IgnoreOrdering,
	)

	fields := []zap.Field{
		zap.String("protocol", "http"),
		zap.String("testcase", tc.Name),
		zap.String("testset", testSetID),
	}
	if assessment != nil {
		if len(assessment.AddedFields) > 0 {
			fields = append(fields, zap.Strings("added_fields", models.FieldShapes(assessment.AddedFields)))
		}
		if len(assessment.Reasons) > 0 {
			fields = append(fields, zap.Strings("assessment_reasons", assessment.Reasons))
		}
	}
	if assessmentErr != nil {
		fields = append(fields, zap.NamedError("assessment_error", assessmentErr))
	}

	r.logger.Info(
		"Additive response schema change detected. Passing testcase by default because only new response fields were added. Verify downstream consumers are not affected by the schema expansion.",
		fields...,
	)

	normalizePassingHTTPResult(result)
	return true
}

func qualifiesForHTTPResponseSchemaAdditionPass(result *models.Result) bool {
	if result == nil {
		return false
	}

	// Risk is the only signal that separates "the response gained fields" from
	// "the response gained fields AND an existing value moved". AssessJSON grades
	// the first Low and the second Medium, both under category SchemaAdded — so
	// the category set alone cannot tell them apart and the Risk gate has to
	// apply to every shape below, not just the first.
	//
	// It previously guarded only the plain SchemaAdded branch. The
	// Content-Length branch ran unguarded, and since adding a field to a JSON
	// body always changes Content-Length, that branch answered first for
	// essentially every additive diff — which made the Low gate unreachable and
	// auto-passed Medium-risk value changes. See #4578.
	// Read the BODY's risk, not FailureInfo.Risk. The latter is the max across
	// status/header/body (pkg/matcher/http/match.go), and HeaderChanged is only
	// ever appended inside a block that unconditionally maxes in Medium — so a
	// Content-Length diff alone forces the aggregate to Medium and would reject
	// the very case this pass exists for. FailureInfo.Assessment holds the
	// AssessJSON grade verbatim: Low = only new fields, Medium = new fields plus
	// value changes on existing fields.
	assessment := result.FailureInfo.Assessment
	if assessment == nil || assessment.Risk != models.Low {
		return false
	}

	return hasOnlyFailureCategories(result.FailureInfo.Category, models.SchemaAdded) ||
		hasOnlySchemaAdditionAndContentLengthDiff(result)
}

func hasOnlyFailureCategories(categories []models.FailureCategory, allowed ...models.FailureCategory) bool {
	if len(categories) == 0 {
		return false
	}

	allowedSet := make(map[models.FailureCategory]struct{}, len(allowed))
	for _, category := range allowed {
		allowedSet[category] = struct{}{}
	}

	for _, category := range categories {
		if _, ok := allowedSet[category]; !ok {
			return false
		}
	}

	return true
}

func hasOnlySchemaAdditionAndContentLengthDiff(result *models.Result) bool {
	if !hasOnlyFailureCategories(result.FailureInfo.Category, models.SchemaAdded, models.HeaderChanged) {
		return false
	}

	hasSchemaAdded := false
	hasHeaderChanged := false
	for _, category := range result.FailureInfo.Category {
		hasSchemaAdded = hasSchemaAdded || category == models.SchemaAdded
		hasHeaderChanged = hasHeaderChanged || category == models.HeaderChanged
	}

	return hasSchemaAdded && hasHeaderChanged && hasOnlyContentLengthDiff(result.HeadersResult)
}

func hasOnlyContentLengthDiff(headers []models.HeaderResult) bool {
	foundDiff := false

	for _, header := range headers {
		if header.Normal {
			continue
		}

		foundDiff = true
		key := strings.ToLower(header.Expected.Key)
		if key == "" {
			key = strings.ToLower(header.Actual.Key)
		}
		if key != "content-length" {
			return false
		}
		if len(header.Expected.Value) == 0 || len(header.Actual.Value) == 0 {
			return false
		}
	}

	return foundDiff
}

func normalizePassingHTTPResult(result *models.Result) {
	if result == nil {
		return
	}

	result.FailureInfo = models.FailureInfo{}
	result.StatusCode.Normal = true
	// Only a size that was compared (a body over 1 MB skipped) is marked:
	// a result that never compared one (a gRPC result, an HTTP body read
	// whole) keeps none, and leaves it out of the report (IntResult.IsZero).
	if !result.BodySizeResult.IsZero() {
		result.BodySizeResult.Normal = true
	}

	for i := range result.HeadersResult {
		result.HeadersResult[i].Normal = true
	}
	for i := range result.BodyResult {
		result.BodyResult[i].Normal = true
	}
	for i := range result.TrailerResult {
		result.TrailerResult[i].Normal = true
	}
}

func bodyNoiseForTestCase(testCaseNoise map[string][]string, noiseConfig map[string]map[string][]string) map[string][]string {
	bodyNoise := matcherUtils.CloneNoiseMap(noiseConfig["body"])

	// nil logger on purpose: Match already ran SplitNoise for this same test
	// case and emitted any warning, so passing one here would only duplicate it.
	tcBodyNoise, _, _ := matcherUtils.SplitNoise(testCaseNoise, nil)
	for field, regexArr := range tcBodyNoise {
		// SplitNoise already returns freshly-allocated slices.
		bodyNoise[field] = regexArr
	}

	return bodyNoise
}

func (r *Replayer) CompareGRPCResp(tc *models.TestCase, actualResp *models.GrpcResp, testSetID string, emitFailureLogs bool) (bool, *models.Result) {
	return r.compareGRPCResp(tc, actualResp, testSetID, emitFailureLogs, false)
}

// compareGRPCResp is CompareGRPCResp for a test case that may already have
// failed on its own (failedElsewhere: a template variable's place): a
// comparison that matches then prints no pass line for it.
func (r *Replayer) compareGRPCResp(tc *models.TestCase, actualResp *models.GrpcResp, testSetID string, emitFailureLogs, failedElsewhere bool, extra ...grpcMatcher.MatchOption) (bool, *models.Result) {
	noiseConfig := r.config.Test.GlobalNoise.Global
	if tsNoise, ok := r.config.Test.GlobalNoise.Testsets[testSetID]; ok {
		noiseConfig = LeftJoinNoise(r.config.Test.GlobalNoise.Global, tsNoise)
	}

	opts := []grpcMatcher.MatchOption{grpcMatcher.WithConsole(r.console), grpcMatcher.WithAutoHeaderNoise(!r.config.Test.DisableAutoHeaderNoise)}
	if rw := r.EnvRewrites(); len(rw) > 0 {
		opts = append(opts, grpcMatcher.WithEnvRewrites(rw))
	}
	if failedElsewhere {
		opts = append(opts, grpcMatcher.WithoutPassLine())
	}
	opts = append(opts, extra...)
	return grpcMatcher.Match(tc, actualResp, noiseConfig, r.config.Test.IgnoreOrdering, r.logger, emitFailureLogs, opts...)
}

// autoPassGRPCResponseSchemaAddition passes a gRPC test case that failed only
// because the answer added fields to its messages, as an HTTP one is passed
// (autoPassHTTPResponseSchemaAddition): every recorded field, status, header
// and trailer as recorded, at least one field more (grpcMatcher.
// AddedFieldsOnly). Never in auto-replay (the binary it just recorded cannot
// have grown a field) or under the proven switch (every field is asserted),
// and never under --schema-match, which already passes it.
func (r *Replayer) autoPassGRPCResponseSchemaAddition(tc *models.TestCase, actual *models.GrpcResp, testSetID string, result *models.Result, opts ...grpcMatcher.MatchOption) bool {
	if r.additiveAutoPassOff() || r.schemaMatch() || grpcMatcher.AssertionsReplaceComparison(tc) {
		return false
	}
	noiseConfig := r.config.Test.GlobalNoise.Global
	if tsNoise, ok := r.config.Test.GlobalNoise.Testsets[testSetID]; ok {
		noiseConfig = LeftJoinNoise(r.config.Test.GlobalNoise.Global, tsNoise)
	}
	added, ok := grpcMatcher.AddedFieldsOnly(tc, actual, noiseConfig, result, r.config.Test.IgnoreOrdering, opts...)
	if !ok || !r.fieldsNewSinceRecording(tc, testSetID, added) {
		return false
	}
	names := make([]string, len(added))
	for i, f := range added {
		names[i] = f.String()
	}
	r.logger.Info(
		"Additive response schema change detected. Passing testcase by default because only new response fields were added. Verify downstream consumers are not affected by the schema expansion.",
		zap.String("protocol", "grpc"),
		zap.String("testcase", tc.Name),
		zap.String("testset", testSetID),
		zap.Strings("added_fields", names),
	)
	normalizePassingHTTPResult(result)
	return true
}

func (r *Replayer) printSummary(_ context.Context, _ bool) {
	if r.config.JSONOutput {
		return
	}

	r.completeTestReportMu.RLock()
	totalTestsSnapshot := r.totalTests
	totalTestPassedSnapshot := r.totalTestPassed
	totalTestFailedSnapshot := r.totalTestFailed
	totalTestObsoleteSnapshot := r.totalTestObsolete
	totalTestIgnoredSnapshot := r.totalTestIgnored
	totalUncertainAnswersSnapshot := r.totalUncertainAnswers
	totalTestTimeTakenSnapshot := r.totalTestTimeTaken
	reportSnapshot := make(map[string]TestReportVerdict, len(r.completeTestReport))
	for key, val := range r.completeTestReport {
		reportSnapshot[key] = val
	}
	r.completeTestReportMu.RUnlock()

	if totalTestsSnapshot > 0 {
		testSuiteNames := make([]string, 0, len(reportSnapshot))
		for testSuiteName := range reportSnapshot {
			testSuiteNames = append(testSuiteNames, testSuiteName)
		}
		sort.SliceStable(testSuiteNames, func(i, j int) bool {
			testSuitePartsI := strings.Split(testSuiteNames[i], "-")
			testSuitePartsJ := strings.Split(testSuiteNames[j], "-")
			if len(testSuitePartsI) < 3 || len(testSuitePartsJ) < 3 {
				return testSuiteNames[i] < testSuiteNames[j]
			}
			testSuiteIDNumberI, err1 := strconv.Atoi(testSuitePartsI[2])
			testSuiteIDNumberJ, err2 := strconv.Atoi(testSuitePartsJ[2])
			if err1 != nil || err2 != nil {
				return false
			}
			return testSuiteIDNumberI < testSuiteIDNumberJ
		})

		totalTestTimeTakenStr := timeWithUnits(totalTestTimeTakenSnapshot)

		if !r.config.DisableANSI {
			summaryFormat := "\n <=========================================> \n  COMPLETE TESTRUN SUMMARY. \n" +
				"\tTotal tests: %s\n" +
				"\tTotal test passed: %s\n" +
				"\tTotal test failed: %s\n"
			summaryArgs := []interface{}{totalTestsSnapshot, totalTestPassedSnapshot, totalTestFailedSnapshot}
			if totalTestObsoleteSnapshot > 0 {
				summaryFormat += "\tTotal test obsolete: %s\n"
				summaryArgs = append(summaryArgs, totalTestObsoleteSnapshot)
			}
			if totalTestIgnoredSnapshot > 0 {
				summaryFormat += "\tTotal test ignored: %s\n"
				summaryArgs = append(summaryArgs, totalTestIgnoredSnapshot)
			}
			if totalUncertainAnswersSnapshot > 0 {
				summaryFormat += "\tUncertain answers: %s\n"
				summaryArgs = append(summaryArgs, models.FormatUncertainAnswersCount(totalUncertainAnswersSnapshot))
			}
			summaryFormat += "\tTotal time taken: %s\n"
			summaryArgs = append(summaryArgs, totalTestTimeTakenStr)

			if _, err := pp.Fprintf(r.out(), summaryFormat, summaryArgs...); err != nil {
				utils.LogError(r.logger, err, "failed to print test run summary")
				return
			}

			header := "\n\tTest Suite Name\t\tTotal Test\tPassed\t\tFailed"
			if totalTestObsoleteSnapshot > 0 {
				header += "\t\tObsolete"
			}
			if totalTestIgnoredSnapshot > 0 {
				header += "\t\tIgnored"
			}
			header += "\t\tTime Taken"
			if totalTestFailedSnapshot > 0 {
				header += "\tFailed Testcases"
			}
			header += "\t\n"

			_, err := pp.Fprintf(r.out(), header)
			if err != nil {
				utils.LogError(r.logger, err, "failed to print test suite summary header")
				return
			}

			for _, testSuiteName := range testSuiteNames {
				report := reportSnapshot[testSuiteName]
				if report.status {
					pp.SetColorScheme(models.GetPassingColorScheme())
				} else {
					pp.SetColorScheme(models.GetFailingColorScheme())
				}

				testSetTimeTakenStr := timeWithUnits(report.duration)

				var format strings.Builder
				args := []interface{}{}

				format.WriteString("\n\t%s\t\t%s\t\t%s\t\t%s")
				args = append(args, testSuiteName, report.total, report.passed, report.failed)

				if totalTestObsoleteSnapshot > 0 {
					format.WriteString("\t\t%s")
					args = append(args, report.obsolete)
				}

				if totalTestIgnoredSnapshot > 0 && !r.config.Test.MustPass {
					format.WriteString("\t\t%s")
					args = append(args, report.ignored)
				}

				format.WriteString("\t\t%s") // Time Taken
				args = append(args, testSetTimeTakenStr)

				if totalTestFailedSnapshot > 0 && !r.config.Test.MustPass {
					failedCasesStr := "-"
					if failedCases, ok := r.failedTCsBySetID[testSuiteName]; ok && len(failedCases) > 0 {
						failedCasesStr = strings.Join(failedCases, ", ")
					}
					format.WriteString("\t%s")
					args = append(args, failedCasesStr)
				}

				if _, err := pp.Fprintf(r.out(), format.String(), args...); err != nil {
					utils.LogError(r.logger, err, "failed to print test suite details")
					return
				}
			}
			_, _ = fmt.Fprint(r.out(), r.quarantinedSummary())
			_, _ = fmt.Fprint(r.out(), r.refusedSetsSummary())
			_, _ = fmt.Fprint(r.out(), r.earlierSetLossesSummary())
			if _, err := pp.Fprintf(r.out(), "\n<=========================================> \n\n"); err != nil {
				utils.LogError(r.logger, err, "failed to print separator")
				return
			}

		} else {
			_, _ = fmt.Fprintf(r.out(), "\n <=========================================> \n  COMPLETE TESTRUN SUMMARY. \n\tTotal tests: %d\n"+"\tTotal test passed: %d\n"+"\tTotal test failed: %d\n", totalTestsSnapshot, totalTestPassedSnapshot, totalTestFailedSnapshot)
			if totalTestObsoleteSnapshot > 0 {
				_, _ = fmt.Fprintf(r.out(), "\tTotal test obsolete: %d\n", totalTestObsoleteSnapshot)
			}
			if totalTestIgnoredSnapshot > 0 {
				_, _ = fmt.Fprintf(r.out(), "\tTotal test ignored: %d\n", totalTestIgnoredSnapshot)
			}
			if totalUncertainAnswersSnapshot > 0 {
				_, _ = fmt.Fprintf(r.out(), "\tUncertain answers: %s\n", models.FormatUncertainAnswersCount(totalUncertainAnswersSnapshot))
			}
			_, _ = fmt.Fprintf(r.out(), "\tTotal time taken: %s\n", totalTestTimeTakenStr)

			header := "\n\tTest Suite Name\t\tTotal Test\tPassed\t\tFailed"
			if totalTestObsoleteSnapshot > 0 {
				header += "\t\tObsolete"
			}
			if totalTestIgnoredSnapshot > 0 {
				header += "\t\tIgnored"
			}
			header += "\t\tTime Taken"
			if totalTestFailedSnapshot > 0 {
				header += "\tFailed Testcases"
			}
			header += "\t\n"

			_, _ = fmt.Fprint(r.out(), header)

			for _, testSuiteName := range testSuiteNames {
				report := reportSnapshot[testSuiteName]
				testSetTimeTakenStr := timeWithUnits(report.duration)

				var format strings.Builder
				args := []interface{}{}

				format.WriteString("\n\t%s\t\t%d\t\t%d\t\t%d")
				args = append(args, testSuiteName, report.total, report.passed, report.failed)

				if totalTestObsoleteSnapshot > 0 {
					format.WriteString("\t\t%d")
					args = append(args, report.obsolete)
				}

				if totalTestIgnoredSnapshot > 0 && !r.config.Test.MustPass {
					format.WriteString("\t\t%d")
					args = append(args, report.ignored)
				}

				format.WriteString("\t\t%s") // Time Taken
				args = append(args, testSetTimeTakenStr)

				if totalTestFailedSnapshot > 0 && !r.config.Test.MustPass {
					failedCasesStr := "-"
					if failedCases, ok := r.failedTCsBySetID[testSuiteName]; ok && len(failedCases) > 0 {
						failedCasesStr = strings.Join(failedCases, ", ")
					}
					format.WriteString("\t\t%s")
					args = append(args, failedCasesStr)
				}
				_, _ = fmt.Fprintf(r.out(), format.String(), args...)
			}

			_, _ = fmt.Fprint(r.out(), r.quarantinedSummary())
			_, _ = fmt.Fprint(r.out(), r.refusedSetsSummary())
			_, _ = fmt.Fprint(r.out(), r.earlierSetLossesSummary())
			_, _ = fmt.Fprint(r.out(), "\n<=========================================> \n\n")
		}
	} else if refused := r.refusedSetsSummary(); refused != "" {
		// The run counted no test case, so there is no table to print, but
		// it refused a set (each of whose test cases it ignores): the
		// summary still lists it, with its reason.
		_, _ = fmt.Fprint(r.out(), "\n <=========================================> \n  COMPLETE TESTRUN SUMMARY. \n\tTotal tests: 0"+refused+"\n<=========================================> \n\n")
	}
}
func (r *Replayer) RunApplication(ctx context.Context, opts models.RunOptions) models.AppError {
	return r.instrumentation.Run(ctx, opts)
}

func (r *Replayer) GetTestSetConf(ctx context.Context, testSet string) (*models.TestSet, error) {
	return r.testSetConf.Read(ctx, testSet)
}

func (r *Replayer) DenoiseTestCases(ctx context.Context, testSetID string, noiseParams []*models.NoiseParams) ([]*models.NoiseParams, error) {

	testCases, err := r.testDB.GetTestCases(ctx, testSetID)
	if err != nil {
		return nil, fmt.Errorf("failed to get test cases: %w", err)
	}

	for _, v := range testCases {
		for _, noiseParam := range noiseParams {
			if v.Name == noiseParam.TestCaseID {
				// append the noise map
				if noiseParam.Ops == string(models.OpsAdd) {
					v.Noise = mergeMaps(v.Noise, noiseParam.Assertion)
				} else {
					// remove from the original noise map
					v.Noise = removeFromMap(v.Noise, noiseParam.Assertion)
				}
				err = r.testDB.UpdateTestCase(ctx, v, testSetID, true)
				if err != nil {
					return nil, fmt.Errorf("failed to update test case: %w", err)
				}
				noiseParam.AfterNoise = v.Noise
			}
		}
	}

	return noiseParams, nil
}

func (r *Replayer) executeScript(ctx context.Context, script string) error {

	if script == "" {
		return nil
	}

	// Define the function to cancel the command
	cmdCancel := func(cmd *exec.Cmd) func() error {
		return func() error {
			return utils.InterruptProcessTree(r.logger, cmd.Process.Pid, syscall.SIGINT)
		}
	}

	cmdErr := utils.ExecuteCommand(ctx, r.logger, script, utils.Empty, cmdCancel, 25*time.Second, nil, nil)
	if cmdErr.Err != nil {
		return fmt.Errorf("failed to execute script: %w", cmdErr.Err)
	}
	return nil
}

func (r *Replayer) DeleteTestSet(ctx context.Context, testSetID string) error {
	return r.testDB.DeleteTestSet(ctx, testSetID)
}

func (r *Replayer) DeleteTests(ctx context.Context, testSetID string, testCaseIDs []string) error {
	return r.testDB.DeleteTests(ctx, testSetID, testCaseIDs)
}

// appendCategoryUnique appends c only if it is not already present.
func appendCategoryUnique(cats []models.FailureCategory, c models.FailureCategory) []models.FailureCategory {
	for _, x := range cats {
		if x == c {
			return cats
		}
	}
	return append(cats, c)
}

// anyAppConnectionError reports whether any test in the run failed because the
// application produced no response at all (connection refused/reset/EOF). Such
// a test says nothing about which mocks are needed — its request never reached
// the app — so it must not be read as evidence that mocks are unused.
//
// Reads the TOP-LEVEL TestResult.FailureInfo, not Result.FailureInfo, for the
// simple reason that CreateFailedTestResult only sets the category there for
// connection errors (and ReportResults reads Result.FailureInfo.Risk off the
// very same values), so this is about where the category is written, not about
// what survives.
func anyAppConnectionError(results []models.TestResult) bool {
	for _, tr := range results {
		for _, c := range tr.FailureInfo.Category {
			if c == models.AppConnectionError {
				return true
			}
		}
	}
	return false
}

// pruneInputUntrustworthy reports whether a run's consumed-mock set is too weak
// to justify deleting anything.
//
// Pruning keeps what the tests consumed and deletes the rest, which is only sound
// when a test not consuming a mock actually means "the app didn't need it". Two
// cases break that:
//
//   - success == 0: no test passed, so nothing vouches for any mock. The keep-set
//     collapses to what the startup/never-executed paths contributed, and every
//     mock a real request would have used is deleted.
//   - appUnreachable (any AppConnectionError, see anyAppConnectionError): those
//     requests never reached the app, so they consumed no mocks for want of a
//     connection, not for want of need.
//
// Both mean "no information", and pruning reads that as "delete" — which is the
// bug. Note this is NOT the same as "the run produced no signal at all": a run
// can have passing tests AND one connection error, and it lands here because that
// one test's mocks would be wrongly deleted. Callers must not describe it as a
// zero-passing run.
func pruneInputUntrustworthy(success int, appUnreachable bool) bool {
	return success == 0 || appUnreachable
}

// shouldSkipPruning decides whether a completed run is allowed to delete recorded
// mocks. Pruning is destructive and its input (the keep-set) is only trustworthy
// when the run actually produced signal, so there are two independent reasons to
// refuse:
//
//   - the keep-set is untrustworthy (pruneInputUntrustworthy): no test passed, or
//     some request never reached the app. Mocks went unconsumed for lack of
//     evidence, not because they are unused. This reason is deliberately
//     INDEPENDENT of preserveFailedMocks: callers turn that flag off (k8s-proxy
//     auto-replay sets it false), so it cannot serve as the safety net here. A
//     crashed container must never be able to destroy mocks.
//   - preserveFailedMocks (opt-in): a caller that wants every recorded mock kept
//     available for inspection whenever anything failed or went obsolete.
//
// shouldPrune is the COMPLETE gate on the destructive prune: it must be enabled
// (RemoveUnusedMocks), keploy must be instrumenting the run, and the run's
// consumed-mock set must be trustworthy enough to delete against. When it
// refuses, the second value names the rule, for the "skipping mock pruning" log:
//
//   - capture_incomplete: the agent could not track a process the application
//     ran (pidmaps.go). Its calls reached the real dependency, so the mocks
//     recorded for them were consumed by nobody, and every test may have passed.
//     Under the proven switch, also a call keploy lost while a test ran, or
//     after the set's last test (a TLS handshake a client aborted, a parser
//     stall): the mock recorded for it was consumed by nobody either.
//   - not_every_test_got_a_verdict: a subset or stopped run. The tests it did
//     not score consumed nothing, and only mappings.yaml protects their mocks.
//   - mapping_stale: a test answered wrong while its calls diverged from its
//     recorded mapping (FailureInfo.MappingStale). What it consumed is no
//     verdict's, and the mapped mock it left unconsumed may be what a
//     re-record shows it still needs.
//   - internal_error: keploy lost part of the run, such as a result insert.
//   - results_unreadable: the results the rules below read are missing or short.
//   - no_answer: a request consumed nothing for want of an answer, and its
//     test's own mocks cannot be held alone: a cancel ended it (a stop's,
//     which says nothing of that test), or the read of the set's mocks that
//     holds them failed (noAnswerUnheld). Otherwise the prune runs, and the
//     caller keeps each such test's mocks (holdNoAnswerMocks): one test that
//     keeps timing out no longer keeps every mock of its set.
//   - capture_unverified: the agent counts untracked processes, but the count
//     could not be read, so nothing shows the consumed-mock set is complete.
//     It is no evidence of a loss, so it comes after the rules that name what
//     did go wrong: an agent stopped mid-run loses the count too, and the
//     stop (not_every_test_got_a_verdict) is what the line must say.
//   - failed_unheld: pruning was not otherwise skipped (e.g. PreserveFailedMocks
//     is false, or a post-loop hook marked a passing row FAILED/OBSOLETE), at
//     least one failing or obsolete test needed holding, and its mocks could not
//     be held safely (lax or unsaid mock-window mode, an unaccounted failure, a
//     missing recorded window, or an unreadable mock file).
//   - send_aborted: a pre-send hook or agent failure aborted a test before its
//     request bytes reached the application (pkg.IsSendAborted), so its mocks
//     went unconsumed for lack of execution rather than lack of need.
//   - app_unreachable, no_test_passed, preserve_failed_mocks: shouldSkipPruning.
//
// It exists as one function because the data-loss bug lives in this conjunction,
// not in shouldSkipPruning alone — a correct predicate that isn't wired into the
// decision deletes mocks just the same. Keeping the whole condition here means a
// unit test can pin the wiring instead of only the predicate. A zero pruneRun
// never prunes.
func shouldPrune(removeUnusedMocks, instrument bool, run pruneRun) (bool, string) {
	switch {
	case !removeUnusedMocks || !instrument:
		return false, "disabled"
	case run.captureIncomplete:
		return false, "capture_incomplete"
	case run.unchecked:
		return false, "unchecked"
	case !run.allTestsGotAVerdict:
		return false, "not_every_test_got_a_verdict"
	case run.mappingStale:
		return false, "mapping_stale"
	case run.internalErr:
		return false, "internal_error"
	case !run.resultsComplete:
		return false, "results_unreadable"
	case run.noAnswer && (run.noAnswerCanceled || run.noAnswerUnheld):
		return false, "no_answer"
	case run.captureUnverified:
		return false, "capture_unverified"
	case run.sendAborted:
		return false, "send_aborted"
	case !shouldSkipPruning(run.success, run.failure, run.obsolete, run.preserveFailedMocks, run.appUnreachable):
		if run.failedUnheld {
			return false, "failed_unheld"
		}
		return true, ""
	case run.appUnreachable:
		return false, "app_unreachable"
	case run.success == 0:
		return false, "no_test_passed"
	}
	return false, "preserve_failed_mocks"
}

// pruneRun is what a finished run tells shouldPrune.
type pruneRun struct {
	allTestsGotAVerdict        bool // every loaded, non-ignored test was scored
	internalErr                bool // the set ended INTERNAL_ERR
	resultsComplete            bool // results read back, none short of the verdicts
	noAnswer                   bool // a request got no answer (pkg.IsAppNoAnswer)
	noAnswerCanceled           bool // a cancel ended one (pkg.IsNoAnswerCanceled): a stop's
	noAnswerUnheld             bool // the unanswered tests' own mocks could not be read (holdNoAnswerMocks)
	sendAborted                bool // a pre-send hook aborted a test before request bytes reached the app (pkg.IsSendAborted)
	failedUnheld               bool // failing/obsolete tests' own mocks could not be held safely (lax mode or missing window/read error)
	appUnreachable             bool // anyAppConnectionError over the results read back
	captureIncomplete          bool // the agent could not track a process (pidMapCaptureIncomplete), or lost a call (proven switch)
	captureUnverified          bool // the agent counts, but its count could not be read (pidMapVerdict)
	unchecked                  bool // a hook could not read all the set's tests read (UncheckedHook)
	mappingStale               bool // a test is not judged for a stale mapping (FailureInfo.MappingStale)
	success, failure, obsolete int
	preserveFailedMocks        bool
}

// shouldSkipPruning takes appUnreachable as computed once per set by
// anyAppConnectionError, so the prune and the mappings hold read one value.
func shouldSkipPruning(success, failure, obsolete int, preserveFailedMocks, appUnreachable bool) bool {
	if pruneInputUntrustworthy(success, appUnreachable) {
		return true
	}
	return preserveFailedMocks && (failure > 0 || obsolete > 0)
}

// CreateFailedTestResult builds the result of a test case that failed without
// a response to compare: err is why, and its text stands in for the response.
func (r *Replayer) CreateFailedTestResult(testCase *models.TestCase, testSetID string, started time.Time, err error) *models.TestResult {
	errorMessage := err.Error()
	testCaseResult := &models.TestResult{
		Kind:         testCase.Kind,
		Name:         testSetID,
		Status:       models.TestStatusFailed,
		Started:      started.Unix(),
		Completed:    time.Now().UTC().Unix(),
		TestCaseID:   testCase.Name,
		TestCasePath: filepath.Join(r.config.Path, testSetID),
		MockPath:     filepath.Join(r.config.Path, testSetID, "mocks.yaml"),
		Noise:        testCase.Noise,
		TimeTaken:    time.Since(started).String(),
	}

	var result *models.Result

	switch testCase.Kind {
	case models.HTTP:
		actualResponse := &models.HTTPResp{
			StatusCode: 0,
			Header:     make(map[string]string),
			Body:       errorMessage,
		}

		// The test case has failed on its own (no answer): what its
		// assertions say of the stand-in is printed, never a pass line.
		_, result = r.compareHTTPResp(testCase, actualResponse, testSetID, true, httpMatcher.WithoutPassLine())

		testCaseResult.Req = models.HTTPReq{
			Method:        testCase.HTTPReq.Method,
			ProtoMajor:    testCase.HTTPReq.ProtoMajor,
			ProtoMinor:    testCase.HTTPReq.ProtoMinor,
			URL:           testCase.HTTPReq.URL,
			URLParams:     testCase.HTTPReq.URLParams,
			Header:        testCase.HTTPReq.Header,
			Body:          testCase.HTTPReq.Body,
			BodyRaw:       testCase.HTTPReq.BodyRaw,
			BodyUndecoded: testCase.HTTPReq.BodyUndecoded,
			Binary:        testCase.HTTPReq.Binary,
			Form:          testCase.HTTPReq.Form,
			Timestamp:     testCase.HTTPReq.Timestamp,

			HeaderLineLengths: testCase.HTTPReq.HeaderLineLengths,
			RawFormBody:       testCase.HTTPReq.RawFormBody,
		}
		testCaseResult.Res = *actualResponse

	case models.GRPC_EXPORT:
		actualResponse := &models.GrpcResp{
			Headers: models.GrpcHeaders{
				PseudoHeaders:   make(map[string]string),
				OrdinaryHeaders: make(map[string]string),
			},
			Body: models.GrpcLengthPrefixedMessage{
				DecodedData: errorMessage,
			},
			Trailers: models.GrpcHeaders{
				PseudoHeaders:   make(map[string]string),
				OrdinaryHeaders: make(map[string]string),
			},
		}

		respCopy := *actualResponse

		// The protos never decide the verdict (grpc_proto_view.go).
		// The test has failed (no answer): no pass line and no auto-pass, as
		// HTTP's compare beside it.
		_, result = r.compareGRPCWithSchemas(testCase, &respCopy, testSetID, true, true, true)

		testCaseResult.GrpcReq = testCase.GrpcReq
		testCaseResult.GrpcRes = *actualResponse
	}

	if result != nil {
		testCaseResult.Result = *result
	}

	if result != nil && result.FailureInfo.Risk != models.None {
		testCaseResult.FailureInfo.Risk = result.FailureInfo.Risk
		testCaseResult.FailureInfo.Category = result.FailureInfo.Category
	}

	// Attribute a connection-level failure distinctly: the status_code=0 recorded
	// above is the synthetic value we use when the app produced NO response. If the
	// cause is a transport error (pkg.IsAppConnectionError: refused, dropped, host
	// not found) it is an app-unreachable/availability failure, NOT a content
	// regression — label it so operators and downstream (k8s-proxy reads
	// TestResult.FailureInfo) triage it as infra rather than a STATUS_CODE_CHANGED
	// regression. Raw StatusCode stays 0. The error is classified, not its text:
	// the reset re-send and the unreachable-port check read the same error.
	if pkg.IsSendAborted(err) {
		// The request was aborted before any bytes were sent (for example, an
		// agent-side pre-send hook failure): categorize as INTERNAL_FAILURE
		// rather than APP_CONNECTION_ERROR, APP_TIMEOUT, or a synthetic
		// STATUS_CODE_CHANGED regression.
		testCaseResult.FailureInfo.Category = []models.FailureCategory{models.InternalFailure}
		if result != nil {
			testCaseResult.Result.FailureInfo.Category = []models.FailureCategory{models.InternalFailure}
		}
	} else if pkg.IsAppTimeout(err) {
		// The app did not answer within test.apiTimeout: categorize the
		// failure as APP_TIMEOUT rather than synthetic STATUS_CODE_CHANGED or
		// SCHEMA_BROKEN content regressions from the status_code=0 stand-in.
		testCaseResult.FailureInfo.Category = []models.FailureCategory{models.AppTimeout}
		if result != nil {
			testCaseResult.Result.FailureInfo.Category = []models.FailureCategory{models.AppTimeout}
		}
	} else if pkg.IsAppConnectionError(err) {
		testCaseResult.FailureInfo.Category = appendCategoryUnique(testCaseResult.FailureInfo.Category, models.AppConnectionError)
	}

	return testCaseResult
}

func (r *Replayer) replaceHostInTestCase(testCase *models.TestCase, newHost, logContext string) error {
	var err error
	switch testCase.Kind {
	case models.HTTP:
		testCase.HTTPReq.URL, err = utils.ReplaceHost(testCase.HTTPReq.URL, newHost)
		if err != nil {
			utils.LogError(r.logger, utils.WithholdInput(err), fmt.Sprintf("failed to replace host to %s", logContext), zap.String("testcase", testCase.Name))
			return err
		}
		r.logger.Debug("", zap.String("testcase", testCase.Name), zap.Any(fmt.Sprintf("replaced %s", logContext), utils.URLLogMeta(string(testCase.HTTPReq.Method), testCase.HTTPReq.URL)))

	case models.GRPC_EXPORT:
		testCase.GrpcReq.Headers.PseudoHeaders[":authority"], err = utils.ReplaceGrpcHost(testCase.GrpcReq.Headers.PseudoHeaders[":authority"], newHost)
		if err != nil {
			utils.LogError(r.logger, utils.WithholdInput(err), fmt.Sprintf("failed to replace host to %s", logContext), zap.String("testcase", testCase.Name))
			return err
		}
		// The new :authority by its host's shape, as the HTTP line above
		// names the new URL's host (URLLogMeta).
		r.logger.Debug("", zap.String("testcase", testCase.Name), zap.String(fmt.Sprintf("replaced %s", logContext), models.HostShape(testCase.GrpcReq.Headers.PseudoHeaders[":authority"])))
	}
	return nil
}

func (r *Replayer) replacePortInTestCase(testCase *models.TestCase, newPort string) error {
	var err error
	switch testCase.Kind {
	case models.HTTP:
		testCase.HTTPReq.URL, err = utils.ReplacePort(testCase.HTTPReq.URL, newPort)
	case models.GRPC_EXPORT:
		testCase.GrpcReq.Headers.PseudoHeaders[":authority"], err = utils.ReplaceGrpcPort(testCase.GrpcReq.Headers.PseudoHeaders[":authority"], newPort)
	}
	if err != nil {
		utils.LogError(r.logger, err, "failed to replace port")
		return err
	}
	return nil
}

func (r *Replayer) GetSelectedTestSets(ctx context.Context) ([]string, error) {
	// get all the testset ids
	testSetIDs, err := r.testDB.GetAllTestSetIDs(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		utils.LogError(r.logger, err, "failed to get all test set ids")
		return nil, fmt.Errorf("failed to get test set ids")
	}
	return r.selectTestSets(testSetIDs)
}

// selectTestSets is the recorded test sets (testSetIDs) a run replays: those
// test.selectedTests names (-t/--test-sets, or keploy.yml), or every one when
// it names none, in their natural order and then the configured one.
//
// A name that is no recorded test set was dropped silently: -t
// "test-set-1,test-set-3" replayed test-set-1 alone and passed, and a
// selection naming no recorded set at all replayed every set. Now it is
// refused, naming it, under the proven switch and, with the switch off,
// whenever the selection is the command line's own
// (Test.SelectedFromCommandLine). With the switch off, a name keploy.yml's
// test.selectedTests inherited is still left out, with a Warn naming it, so a
// stale keploy.yml does not turn a run that passed red on upgrade; when it
// leaves no name, every set is replayed, as before.
//
// keploy.yml's test.selectedTests arrives with its keys lowercased (viper
// reads every key so: {MySet: []} is {myset: []}), so a name that is no
// recorded set's, but one recorded set's alone in another case, names that
// set, and the selection is keyed by it again, as the replay reads it per set.
func (r *Replayer) selectTestSets(testSetIDs []string) ([]string, error) {
	recorded := make(map[string]bool, len(testSetIDs))
	folded := make(map[string][]string, len(testSetIDs))
	for _, id := range testSetIDs {
		recorded[id] = true
		folded[strings.ToLower(id)] = append(folded[strings.ToLower(id)], id)
	}
	selected := r.config.Test.SelectedTests
	keyed := make(map[string][]string, len(selected))
	var unknown []string
	for name, cases := range selected {
		if recorded[name] {
			keyed[name] = cases
		}
	}
	for name, cases := range selected {
		if recorded[name] {
			continue
		}
		ids := folded[strings.ToLower(name)]
		if len(ids) != 1 {
			unknown = append(unknown, name)
			continue
		}
		if _, named := keyed[ids[0]]; !named {
			keyed[ids[0]] = cases
		}
	}
	if len(unknown) > 0 {
		natsort.Sort(unknown)
		known := slices.Clone(testSetIDs)
		natsort.Sort(known)
		if provenswitch.On() || r.config.Test.SelectedFromCommandLine {
			err := fmt.Errorf("the test set(s) %s named for this run are not recorded", strings.Join(unknown, ", "))
			utils.LogError(r.logger, err, "the run names a test set that is not recorded, so it replays none",
				zap.Strings("notRecorded", unknown),
				zap.Strings("recorded", known),
				zap.String("next_step", "name only recorded test sets in -t/--test-sets (comma-separated) or in test.selectedTests in keploy.yml, or record the missing ones with keploy record"))
			return nil, err
		}
		left := "the rest of the selection is replayed"
		if len(keyed) == 0 {
			left = "it names no recorded set, so every recorded set is replayed, as with no selection"
		}
		r.logger.Warn("keploy.yml's test.selectedTests names a test set that is not recorded, so this run leaves it out: "+left,
			zap.Strings("notRecorded", unknown),
			zap.Strings("recorded", known),
			zap.String("next_step", "remove the set from test.selectedTests in keploy.yml, or record it with keploy record; named with -t, or with the proven switch on, a set that is not recorded fails the run"))
	}
	if len(selected) > 0 {
		r.config.Test.SelectedTests = keyed
	}
	var testSets []string
	for _, id := range testSetIDs {
		if _, ok := r.config.Test.SelectedTests[id]; ok || len(r.config.Test.SelectedTests) == 0 {
			testSets = append(testSets, id)
		}
	}
	natsort.Sort(testSets)
	return r.applyTestSetOrder(testSets), nil
}

func (r *Replayer) applyTestSetOrder(testSets []string) []string {
	orderer, ok := r.hookImpl.(TestSetOrderer)
	if !ok {
		return testSets
	}
	reordered := orderer.OrderTestSets(testSets)
	if len(reordered) != len(testSets) {
		return testSets
	}
	return reordered
}

func (r *Replayer) StoreMappings(ctx context.Context, mapping *models.Mapping) error {
	// Save test-mock mappings to YAML file
	err := r.mappingDB.Insert(ctx, mapping)
	return err
}

// createBackup creates a timestamped backup of a test set directory before modification.
func (r *Replayer) createBackup(testSetID string) error {
	srcPath := filepath.Join(r.config.Path, testSetID)
	timestamp := time.Now().Format("20060102T150405")
	backupDestPath := filepath.Join(srcPath, ".backup", timestamp)

	if _, err := os.Stat(srcPath); os.IsNotExist(err) {
		return fmt.Errorf("source directory for backup does not exist: %s", srcPath)
	}

	if err := yaml.MkdirAllInRecording(r.config.Path, backupDestPath, 0755); err != nil {
		return fmt.Errorf("failed to create backup directory: %w", err)
	}

	err := r.copyDirContents(srcPath, backupDestPath)
	if err != nil {
		// Clean up the failed backup attempt
		_ = yaml.RemoveAllInRecording(r.config.Path, backupDestPath)
		return fmt.Errorf("failed to copy contents for backup: %w", err)
	}

	r.logger.Info("Successfully created a backup of the test set before modification.", zap.String("testSet", testSetID), zap.String("location", backupDestPath))
	return nil
}

// copyDirContents recursively copies contents from src to dst, excluding the
// .backup directory. Both are in the recording, and each file is read and
// written inside it: a file or a folder that links out of it is refused, not
// copied into the backup.
func (r *Replayer) copyDirContents(src, dst string) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		srcPath := filepath.Join(src, entry.Name())
		dstPath := filepath.Join(dst, entry.Name())

		// CRITICAL: Exclude the backup directory itself to prevent recursion.
		if entry.Name() == ".backup" {
			continue
		}

		fileInfo, err := yaml.StatInRecording(r.config.Path, srcPath)
		if err != nil {
			return err
		}

		if fileInfo.IsDir() {
			if err := yaml.MkdirAllInRecording(r.config.Path, dstPath, fileInfo.Mode().Perm()); err != nil {
				return err
			}
			if err := r.copyDirContents(srcPath, dstPath); err != nil {
				return err
			}
		} else {
			// It's a file, copy it.
			if err := r.copyFile(srcPath, dstPath, fileInfo.Mode()); err != nil {
				return err
			}
		}
	}
	return nil
}

// copyFile copies one file of the recording, closing both handles before it
// returns: a backup of a large test set holds one source and one destination
// open at a time, not one pair per file. The handles used to be deferred to the
// end of the walk, so a test set of a few hundred files could exceed the
// process's open file limit and fail the copy with "too many open files".
func (r *Replayer) copyFile(srcPath, dstPath string, mode os.FileMode) error {
	srcFile, err := yaml.OpenInRecording(r.config.Path, srcPath)
	if err != nil {
		return err
	}

	dstFile, err := yaml.OpenFileInRecording(r.config.Path, dstPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		_ = srcFile.Close()
		return err
	}

	if _, err := io.Copy(dstFile, srcFile); err != nil {
		_ = srcFile.Close()
		_ = dstFile.Close()
		return err
	}
	if err := dstFile.Chmod(mode); err != nil {
		_ = srcFile.Close()
		_ = dstFile.Close()
		return err
	}
	// Closed rather than deferred, so a write that only fails at close (a full
	// disk flushing the last block) fails the copy instead of passing silently.
	if err := dstFile.Close(); err != nil {
		_ = srcFile.Close()
		return err
	}
	return srcFile.Close()
}

// maxResetResends bounds how many times a transport-reset test request is
// re-sent. The reset is docker's userland-proxy resetting freshly-accepted
// host-port conns in bursts under load; under heavy CI contention that burst
// outlasts a couple of back-to-back attempts, so re-send work-slow — more
// attempts, spread by resetResendBackoff, to ride the burst out. Each attempt is
// gated on no-mock-consumed + port readiness, and a non-reset failure (genuinely
// broken app) still stops immediately, so the extra attempts only ever add
// latency on the reset path.
const maxResetResends = 6

// resetResendBackoff grows the pause between reset re-sends (attempt*backoff) so
// the bounded attempts spread across the docker-proxy reset window instead of
// hammering it back-to-back.
const resetResendBackoff = 300 * time.Millisecond

// resetResendReadyTimeout caps the per-attempt app-port readiness re-poll done
// before re-sending. It only ever adds latency on the (rare) reset path.
const resetResendReadyTimeout = 5 * time.Second

// retryResetOnce re-sends a test request that failed with a transport-level
// connection reset / unexpected EOF (origErr), but ONLY when doing so is
// provably safe. It returns (resp, true, nil) when a re-send produced a real
// response, and (nil, false, drained) when the request was not retried or every
// re-send also failed (the caller then treats origErr as the genuine failure).
//
// drained carries the mocks the safety gate observed-and-DRAINED for the
// just-failed request on the UNSAFE refusal path (see resetResendUnsafe and the
// drain-accounting note below); it is nil on every other path. The caller must
// fold it back into totalConsumedMocks so the agent's next-iteration filter
// (filterOutDeleted) still removes those exhausted single-use mocks.
//
// Safety invariant (this is the whole point): a reset is ambiguous about
// whether the app already consumed a single-use mock. MockManager.GetConsumed-
// Mocks is per-call and DRAINING — it returns only the mocks consumed SINCE the
// last drain, then clears its list. In the normal flow the per-test drain at
// RunTestSet (the `GetConsumedMocks` after a successful request) already emptied
// that list, so when we get here for a failed request the gate sees EXACTLY this
// request's consumption. We therefore re-send only while that per-call count is
// ZERO — i.e. THIS request consumed nothing irreversible. The moment it is >0 we
// stop and let the original error stand, so a mid-stream reset that already
// burned a mock is never re-run against exhausted mocks (which would fabricate a
// verdict). Under the dominant docker-proxy reset the app never saw the request,
// so the count stays at 0 and the re-send recovers the real response instead of
// a false status_code=0.
//
// Drain side-effect accounting: calling GetConsumedMocks in the gate DRAINS the
// agent's consumed-reporting list. This does NOT resurrect any exhausted mock —
// the agent serves from its mock TREES (DeleteFilteredMock removes a single-use
// mock from them on consume); the drained list is a separate keploy-side
// REPORTING channel. So a later test can never be re-served a drained-but-
// consumed mock by the agent's own state. The only risk is keploy-side: those
// drained mocks would be missing from totalConsumedMocks, so the next
// SendMockFilterParamsToAgent's filterOutDeleted would fail to filter them and
// SetMocksWithWindow could re-insert them into the serving pool. We close that
// by returning the drained mocks (UNSAFE path) for the caller to fold into
// totalConsumedMocks. On the SAFE path (count==0) the drain is a no-op, and the
// successful re-send's consumption is still accounted by the subsequent per-test
// GetConsumedMocks in RunTestSet (loopErr becomes nil, so that block runs).
//
// readErr is the gate's read of the agent, when it failed: what the failed
// request consumed is then unknown to the mapping (RunTestSet writes no empty
// entry from such a run).
func (r *Replayer) retryResetOnce(ctx context.Context, testCase *models.TestCase, testSetID string, origErr error) (resp interface{}, retried bool, drained []models.MockState, readErr error) {
	// The gate below is the agent's word that the request consumed no mock,
	// which proves the app never processed it only while its dependencies are
	// mocks. At a base path they are real and no agent can give that word: a
	// request the app may have processed is never sent twice.
	if r.noAgent {
		return nil, false, nil, nil
	}
	// A reset at an address the app can never be reached at (a published port
	// it listens behind only on 127.0.0.1 in its container) comes back on every
	// re-send, and waiting for it to serve first would wait out each gate.
	if pkg.IsUnreachableAppPort(origErr) {
		return nil, false, nil, nil
	}
	said := false
	for attempt := 1; attempt <= maxResetResends; attempt++ {
		if ctx.Err() != nil {
			return nil, false, nil, nil
		}

		// Refuse to retry if THIS request consumed a new mock (per-call count
		// > 0 since the last drain) — that means it was (at least partially)
		// processed and a re-send would not be idempotent. Hand the drained
		// mocks back so the caller can keep totalConsumedMocks accurate.
		if unsafe, drained, err := r.resetResendUnsafe(ctx); unsafe {
			r.logger.Debug("transport reset is not safe to re-send (a mock was consumed); leaving the original error",
				zap.String("testSetID", testSetID),
				zap.String("testCaseID", testCase.Name))
			return nil, false, drained, err
		}

		// Re-gate on the app actually serving again (HTTP-level, on the same
		// endpoint the request dials) so we re-send only once the app/proxy is
		// ready, not blindly. Best effort: if we can't determine a probeable
		// target we proceed — the bounded attempts still protect us.
		r.waitForResetResendReady(ctx, testCase, testSetID, &said)

		r.logger.Warn("test request reset by app/proxy before any mock was consumed; re-sending — the request was never processed, so this is not a retry of an assertion",
			zap.Int("attempt", attempt),
			zap.Int("maxRetries", maxResetResends),
			zap.String("testSetID", testSetID),
			zap.String("testCaseID", testCase.Name),
			zap.Error(origErr))

		// The test's capture window stays open across the re-send: what it
		// holds is this test's — the misses carried in from before it
		// (ContinueTestErrorCapture), those made as its mock window moved,
		// and any the failed try made (it consumed no mock) — and reopening
		// it would drop them.
		resp, err := r.simulate(ctx, testCase, testSetID)
		if err == nil {
			return resp, true, nil, nil
		}
		if !pkg.IsTransportConnReset(err) {
			// A different failure on the re-send (e.g. the app really is down):
			// stop and let the caller report the original transport reset.
			return nil, false, nil, nil
		}
		origErr = err
		// Back off (growing) before the next re-send so the bounded attempts
		// spread across the docker-proxy reset burst rather than hammering it.
		select {
		case <-ctx.Done():
			return nil, false, nil, nil
		case <-time.After(time.Duration(attempt) * resetResendBackoff):
		}
	}
	return nil, false, nil, nil
}

// resetResendUnsafe reports whether re-sending is unsafe because the failed
// request consumed at least one mock, and returns whatever it drained from the
// agent's consumed-reporting list so the caller can keep totalConsumedMocks
// accurate (see the drain side-effect note on retryResetOnce).
//
// GetConsumedMocks is per-call and DRAINING: it returns only the mocks consumed
// since the last drain (which, in the normal flow, is empty by the time we get
// here for a failed request). So the per-call result IS exactly this request's
// consumption, and the gate is unsafe iff that count is > 0. On a fetch error it
// returns unsafe=true with no drained mocks (fail safe): if we cannot prove
// nothing was consumed, we must not retry. The error is returned too.
func (r *Replayer) resetResendUnsafe(ctx context.Context) (bool, []models.MockState, error) {
	consumed, err := r.hookImpl.GetConsumedMocks(ctx)
	if err != nil {
		r.logger.Debug("could not fetch consumed mocks to validate reset re-send; not retrying", zap.Error(err))
		return true, nil, err
	}
	if len(stripNoticeOnlyMocks(consumed)) > 0 {
		return true, consumed, nil
	}
	if len(consumed) > 0 {
		// Preserve any late/named uncertain notices without blocking a safe
		// transport-reset resend when no real mock was consumed.
		r.exact.noteUncertainAnswersNamed(consumed)
	}
	return false, nil, nil
}

// waitForResetResendReady best-effort gates a reset re-send on the app actually
// serving again, bounded by resetResendReadyTimeout.
//
// It prefers an HTTP-level probe against the SAME endpoint the test request is
// dialed to — resolved via resolveProbeTarget, which mirrors the simulation's
// ResolveTestTarget (ConfigHost/--host, replaceWith, port precedence) rather than
// the raw recorded URL. This makes the gate address-family-correct (an IPv6
// "localhost" dial is gated on the IPv6 path, not a mismatched IPv4 127.0.0.1)
// and, unlike a bare TCP-accept gate, it does not declare readiness while
// docker's userland-proxy is still accepting-then-resetting connections
// mid-response. For a non-HTTP or unresolvable target it falls back to the docker
// published host-port TCP gate (no-op for native apps / unmapped publishes). On
// timeout it returns and lets the bounded re-send attempts run.
//
// When keploy started the application (pkg.AppExitEnds: its exit, a
// container's included, or keploy's stop ends ctx), the HTTP-level wait has no
// time limit: an application still starting behind docker's published port
// resets the request through docker's proxy instead of refusing it, and is
// waited for until it answers, as a refused request is (said once per request,
// said tells; then every so often while it waits, pkg.SayStillWaiting). A
// reset after it answered still counts toward maxResetResends. The resolution
// of the target, and the TCP gate on the published port (docker's proxy
// accepts there before the application does), keep resetResendReadyTimeout.
func (r *Replayer) waitForResetResendReady(ctx context.Context, testCase *models.TestCase, testSetID string, said *bool) {
	// The same opt-out as the pre-test gate, and this path needs it more,
	// not less. Its trigger is a transport-level reset — which, behind a
	// kubectl port-forward, is exactly what a dying forward produces.
	// Re-opening a connect-then-close probe against the same address in
	// response is the one thing most likely to finish it off. The
	// bounded re-sends themselves are unaffected; only the readiness
	// re-gate is skipped. See config.Test.DisableAppReadyProbe.
	if r.config.Test.DisableAppReadyProbe {
		return
	}

	wctx, cancel := context.WithTimeout(ctx, resetResendReadyTimeout)
	defer cancel()

	if scheme, host, port, ok := resolveProbeTarget(wctx, r.config.Test, testCase, testSetID, r.logger, publishedPortsOf(r.logger, r.instrumentation).of(testSetID)); ok {
		serveCtx := wctx
		if pkg.AppExitEnds(ctx) {
			serveCtx = ctx
			addr := net.JoinHostPort(host, port)
			if !*said {
				*said = true
				logLine, consoleLine := resetWaitLines(ctx, addr)
				r.logger.Info(logLine, zap.String("testSetID", testSetID), zap.String("testCaseID", testCase.Name))
				_, _ = fmt.Fprintln(r.out(), consoleLine)
			}
			defer sayStillWaiting(ctx, r.logger, "answer HTTP", addr, time.Now())()
		}
		if err := waitForHTTPServing(serveCtx, scheme, host, port); err != nil {
			r.logger.Debug("app not serving HTTP before reset re-send; re-sending anyway",
				zap.String("host", models.HostLogName(ctx, host)), zap.String("port", port), zap.Error(models.HostsInError(ctx, err, host)))
		}
		return
	}

	// A mapping it cannot read names no address to wait on, and the test is
	// sent again at once, as with no mapping.
	host, port, ok, _ := dockerPublishedHostPort(r.config.Command)
	if !ok {
		return
	}
	if err := pkg.WaitForPort(wctx, host, port, resetResendReadyTimeout); err != nil {
		r.logger.Debug("app host port not ready before reset re-send; re-sending anyway",
			zap.String("host", models.HostLogName(ctx, host)), zap.String("port", port), zap.Error(models.HostsInError(ctx, err, host)))
	}
}

// readyHostsOf is the hosts testSetID's readiness check waited on (appReady),
// none before it ran.
func (r *Replayer) readyHostsOf(testSetID string) []string {
	if v, ok := r.readyHosts.Load(testSetID); ok {
		if hs, ok := v.([]string); ok {
			return hs
		}
	}
	return nil
}

// resetWaitLines are the two lines that say a test request was reset at addr
// (the replay target) before the application took it: the log's, which names
// addr's host by its labels' shape beside its tag in the session ctx carries
// (models.HostLogName; an IP address whole), and the console's, which names it
// whole beside that tag (models.WithHostTag), so the user finds the log's
// line by its tag. A host name is traffic: the log never names it whole.
func resetWaitLines(ctx context.Context, addr string) (logLine, consoleLine string) {
	const say = "the test request was reset at %s before the application took it: waiting for the application to answer HTTP there, then sending it again. The wait ends when it does, when the application exits, or when keploy is stopped"
	return fmt.Sprintf(say, models.HostLogName(ctx, addr)), "keploy: " + fmt.Sprintf(say, models.WithHostTag(addr, models.HostTag(ctx, addr)))
}

// openTestErrorCapture opens a test's mock-error capture window on the agent,
// before the agent's mock window moves to the test, on BOTH the normal and
// streaming paths; the matching attachMockErrors/GetMockErrors closes it (the
// streaming path only after the stream body is fully consumed). The first test
// of a set begins it (beginTestErrorCapture): what was missed before, the
// app's startup, is no test's. Every later test continues it: the misses made
// since the previous test's window closed, with no test running, are carried
// into this one, the test running when they can first be reported, rather
// than dropped. An agent without the continue capability begins instead.
//
// Without exact serving it is best-effort: a failure only degrades to the old
// behaviour, and nil is returned. Under exact serving (plan non-nil) opening
// the window is where the agent's learn tracker begins test case name, and it
// must begin before name's view is installed: a tracker left on the last test
// case would file name's serves as that one's, and one that begins late would
// move serves name's view already made out of name. A failure is returned,
// and the set stops there, not judged, before name's view is asked for.
func (r *Replayer) openTestErrorCapture(ctx context.Context, plan *exactPlan, opened *bool, name string) error {
	// The window is the agent's. A base path has none, and no mock to miss.
	if r.noAgent {
		return nil
	}
	first := !*opened
	*opened = true
	callCtx := models.WithCaptureWindowToken(ctx, fmt.Sprintf("%s#%d", name, r.captureOpenSeq.Add(1)))
	openOnce := func() (string, error) {
		if c, ok := r.instrumentation.(interface {
			ContinueTestErrorCapture(context.Context) error
		}); ok && !first {
			return "continue", c.ContinueTestErrorCapture(callCtx)
		}
		return "begin", r.beginTestErrorCapture(callCtx)
	}
	what, err := openOnce()
	if err != nil && plan != nil && ctx.Err() == nil {
		what, err = openOnce()
	}
	if err == nil {
		return nil
	}
	if plan == nil {
		r.logger.Debug("failed to "+what+" test error capture", zap.Error(err))
		return nil
	}
	return fmt.Errorf("keploy's agent did not begin test case %s (it did not open the test case's capture window), so keploy served none of %s's mocks and stopped the test set there: %w", name, name, err)
}

// beginTestErrorCapture opens a per-test mock-error capture window on the agent
// (via an optional capability — older agents / non-agent instrumentations skip
// it and fall back to the legacy global queue) so a mock miss during this test
// attributes to THIS test instead of whichever test drains GetMockErrors next.
// What was missed with no window open since the set's mocks were staged (the
// application's start-up) the window carries as the set's, no test's
// (models.UnmatchedCall.BeforeSet). It returns the agent's
// error; openTestErrorCapture decides what a failure means.
func (r *Replayer) beginTestErrorCapture(ctx context.Context) error {
	if b, ok := r.instrumentation.(interface {
		BeginTestErrorCapture(context.Context) error
	}); ok {
		return b.BeginTestErrorCapture(ctx)
	}
	return nil
}

// closeNonExactWindow closes testName's active per-test mock window in
// non-exact mode as soon as SimulateRequest returns, settling in-flight calls
// before the next test opens so post-response tails cannot consume per-test
// mocks or bleed into the next test.
func (r *Replayer) closeNonExactWindow(ctx context.Context, testName string) {
	if r.noAgent || !r.instrument {
		return
	}
	if c, ok := r.instrumentation.(interface {
		CloseActiveTestWindow(context.Context, string) error
	}); ok {
		if err := c.CloseActiveTestWindow(ctx, testName); err != nil {
			r.logger.Debug("failed to close active test window after simulate return",
				zap.String("testCase", testName), zap.Error(err))
		}
	}
}

// attachMockErrors drains the per-test mock-error capture window (closing it)
// and records any unmatched outgoing calls onto the result and the end-of-run
// summary store. It must run on EVERY test-iteration exit — including the early
// simulation-error / invalid-response returns — so the window is finalized for
// THIS test and a miss is never carried forward to the next test or lost.
func (r *Replayer) attachMockErrors(ctx context.Context, testSetID, testCaseName string, result *models.TestResult) {
	r.attachReadMockErrors(r.readMockErrors(ctx, testCaseName), testSetID, testCaseName, result)
}

func (r *Replayer) attachMockErrorsAt(ctx context.Context, testSetID, testCaseName string, result *models.TestResult, answeredAt time.Time) {
	r.attachReadMockErrors(r.readMockErrorsAt(ctx, testCaseName, answeredAt), testSetID, testCaseName, result)
}

// testMisses is one read of a test's misses (readMockErrors): the calls no
// mock answered, and the read's error. asked is false when there was no agent
// to ask (a base path).
type testMisses struct {
	calls []models.UnmatchedCall
	// answers are the calls of the read that were answered
	// (models.UnmatchedCall.Answer, proven switch), split from calls at
	// intake: the test's Answers, never a miss.
	answers []models.UnmatchedCall
	err     error
	asked   bool
	// lost and lostErr are, under the proven switch, what the agent could not
	// capture that the test is charged (testCaptureLosses: a taint since the
	// test set began, a failed TLS handshake since the previous test), and
	// why that could not be told.
	lost    models.CaptureLosses
	lostErr error
	// real are the test's REAL rows, under the proven switch with a
	// mock.real list (readRealTest); realLost the connections keploy could
	// neither capture nor relay as real while it ran, as a capture loss
	// (models.RealUncapturedLosses), and realErr why they could not be read.
	real     []models.RealUse
	realLost models.CaptureLosses
	realErr  error
}

// noteUnattributed records a test set with a test whose misses keploy could
// not all read, with the switch off (sayUnattributed).
func (r *Replayer) noteUnattributed(testSetID string) {
	r.unattributedMu.Lock()
	defer r.unattributedMu.Unlock()
	if r.unattributedSets == nil {
		r.unattributedSets = map[string]bool{}
	}
	r.unattributedSets[testSetID] = true
}

// forgetUnattributed clears the test sets noteUnattributed recorded, as a run
// starts: they are a run's, and an earlier run's named at this one's end
// sets that this run may not have replayed at all.
func (r *Replayer) forgetUnattributed() {
	r.unattributedMu.Lock()
	defer r.unattributedMu.Unlock()
	r.unattributedSets = nil
}

// sayUnattributed names, at the run's end, the test sets with a test whose
// misses keploy could not all read: a miss may be missing from a test of
// theirs, or have been read with another test's, so no noise may be learned
// from them (enterprise's auto-noise reads the tests' mark). Each such test
// was said as it ran; this is the run's account.
func (r *Replayer) sayUnattributed() {
	r.unattributedMu.Lock()
	sets := make([]string, 0, len(r.unattributedSets))
	for id := range r.unattributedSets {
		sets = append(sets, id)
	}
	r.unattributedMu.Unlock()
	if len(sets) == 0 {
		return
	}
	sort.Strings(sets)
	msg := "keploy could not attribute every miss of these test sets to its test: a miss may be missing from one of their tests, or have been read with another's"
	if r.config != nil && r.config.Test.LearnsNoise {
		msg = "keploy could not attribute every miss of these test sets to its test, so no noise is learned from them"
	}
	r.logger.Warn(msg, zap.Int("testSets", len(sets)), zap.Strings("ids", sets))
}

// readMockErrors reads, once, the calls of test, the test just run, that no
// mock answered. Under the proven switch the main loop reads them before its
// verdict, which they are part of, and attaches that read afterwards.
func (r *Replayer) readMockErrors(ctx context.Context, test string) testMisses {
	return r.readMockErrorsAt(ctx, test, time.Time{})
}

func (r *Replayer) readMockErrorsAt(ctx context.Context, test string, answeredAt time.Time) testMisses {
	// A miss is the agent's to report. A base path has none, and no mocks.
	if r.noAgent {
		return testMisses{}
	}
	// Marked as test's end read: the agent first moves the run's place to
	// test's end, so an answer recorded after test is written now, with the
	// proven switch off too (models.WithTestEndRead).
	calls, err := r.instrumentation.GetMockErrors(models.WithTestEndRead(ctx, test))
	// Record earlier-set misses in keptInside before takeEarlierSetCalls strips
	// them from this test's read, and classify them alongside outside-test calls.
	var earlierCalls []models.UnmatchedCall
	for _, c := range calls {
		if c.EarlierSet > 0 {
			earlierCalls = append(earlierCalls, c)
		}
	}
	if len(earlierCalls) > 0 {
		r.keptInside.addOutsideTest(earlierCalls)
	}
	// A call an earlier set's test made is the run's, not this test's nor
	// this set's (earlier_set_calls.go).
	calls = r.takeEarlierSetCalls(calls)
	// What was missed before the set's first test, a call a parser held for
	// a later test that none answered (its connection ended in this test),
	// and a call made between the previous test and this one, are the set's,
	// not this test's (before_set_calls.go).
	var takenOutside []models.UnmatchedCall
	calls, takenOutside = r.setCalls.takeOfSplitAt(calls, test, answeredAt)
	lateInTest, pureOutside := splitKeptOutside(takenOutside)
	r.keptInside.addOutsideTest(pureOutside)
	r.keptInside.add(lateInTest)
	r.keptInside.add(calls)
	// An answered call is no miss: it is the test's answer (TestResult.Answers).
	calls, answers := splitAnswers(calls)
	r.wholeSetIdx.enrichCalls(calls, test) //nolint:contextcheck // models.OnDiskView.Summary does not take a context
	read := testMisses{calls: calls, answers: answers, err: err, asked: true}
	if provenswitch.On() {
		read.lost, read.lostErr = r.testCaptureLosses(ctx)
		r.takeOwnedLosses(ctx)
	}
	r.readRealTest(ctx, &read)
	return read
}

// attachReadMockErrors attaches a read of a test's misses to its result.
func (r *Replayer) attachReadMockErrors(read testMisses, testSetID, testCaseName string, result *models.TestResult) {
	if !read.asked {
		return
	}
	if len(read.real) > 0 && result != nil {
		result.Real = read.real
	}
	mockErrors, err := read.calls, read.err
	if err != nil {
		// A test whose misses could not all be read is marked, and whatever
		// was read is still attached. Under the proven switch a miss fails its
		// test, so such a test has no verdict and its test set is not judged
		// (UnmatchedCallsUnread; see testsWithUnreadMisses), unless the read
		// returned a miss: that miss was seen, and fails it. With the switch
		// off the set is judged as before, but the test is marked
		// MissesUnattributed: a miss may be missing from it, or have been read
		// with another test's, so nothing may take a failed difference of its
		// set for noise (enterprise's auto-noise reads the mark). It was
		// dropped at Debug, and a miss that went unread was then masked.
		if provenswitch.On() {
			markUnmatchedCallsUnread(result)
		} else {
			if result != nil {
				result.FailureInfo.MissesUnattributed = true
			}
			r.noteUnattributed(testSetID)
		}
		fields := []zap.Field{
			zap.String("testSetID", testSetID),
			zap.String("testCaseID", testCaseName),
			zap.Int("callsRead", len(mockErrors)),
			zap.Error(err),
		}
		switch {
		case provenswitch.On() && len(mockErrors) > 0:
			r.logger.Error("could not read every call this test made that no mock answered; it fails on the ones read", fields...)
		case provenswitch.On():
			r.logger.Error("could not read every call this test made that no mock answered; its test set is not judged", fields...)
		default:
			r.logger.Warn("could not read every call this test made that no mock answered; a miss may be missing from this test, or have been read with another test's", fields...)
		}
	}
	for _, me := range mockErrors {
		if result != nil {
			result.FailureInfo.UnmatchedCalls = append(result.FailureInfo.UnmatchedCalls, me)
		}
		r.mockMismatchFailures.AddUnmatchedCallForTest(testSetID, testCaseName, me)
	}
	if result != nil && len(read.answers) > 0 {
		result.Answers = append(result.Answers, read.answers...)
	}
	switch {
	case read.lostErr != nil:
		// The test's capture cannot be told: like a miss list not read
		// whole, it leaves the test without a verdict, and its set unjudged.
		if result != nil {
			result.FailureInfo.CaptureUnread = true
		}
		r.logger.Error("could not tell whether keploy's agent captured every call while this test ran; its test set is not judged",
			zap.String("testSetID", testSetID), zap.String("testCaseID", testCaseName), zap.Error(read.lostErr))
	case len(read.lost) > 0 && result != nil:
		// A call keploy cannot capture at all (decision 20) leaves the test
		// without a verdict; any other loss fails it.
		result.FailureInfo.CaptureIncomplete, result.FailureInfo.CannotCapture = read.lost.Split()
	}
	// The connections keploy could neither capture nor relay as real while
	// the test ran: capture incomplete, as a loss is, so the test fails with
	// CAPTURE_INCOMPLETE and what to change, never as a miss.
	switch {
	case read.realErr != nil:
		if result != nil {
			result.FailureInfo.CaptureUnread = true
		}
		r.logger.Error("could not read from keploy's agent which mock.real connections it could not capture while this test ran; its test set is not judged",
			zap.String("testSetID", testSetID), zap.String("testCaseID", testCaseName), zap.Error(read.realErr))
	case len(read.realLost) > 0 && result != nil:
		result.FailureInfo.CaptureIncomplete = append(append(models.CaptureLosses(nil), result.FailureInfo.CaptureIncomplete...), read.realLost...)
	}
}

// defaultWorkerScope is the names of the mocks the set's worker-mock rules
// marked, when this run serves them on the default rules: the worker-scope
// entries (models.Mapping.Worker) whose reason is a rule's
// (models.WorkerRuleReason), calls the user said the application makes on
// its own, typically once in each worker process (a JWKS fetch, a table's
// column list). Which test makes one at replay depends on which process is
// cold, not on the test's request, so each is served to every test.
//
// Every other worker entry is left to the proven switch's rules
// (provenMappings, newExactPlan), which serve a repeated call in its order: on
// the default rules two such entries answering one request differently would
// be served in no order. Under the switch, with mapping disabled, for a store
// that cannot read the whole mapping (mappingReader), and for a read that
// fails (which costs those mocks, not the run) it is nil. Unnamed entries are
// dropped, and a name is given once.
func (r *Replayer) defaultWorkerScope(ctx context.Context, testSetID string) []string {
	if r.mappingDB == nil || r.exactServing() || (r.config != nil && r.config.DisableMapping) {
		return nil
	}
	mr, ok := r.mappingDB.(mappingReader)
	if !ok {
		return nil
	}
	m, err := mr.GetMapping(ctx, testSetID)
	if err != nil {
		r.logger.Debug("Failed to read the worker scope from mappings; continuing without it",
			zap.String("testSetID", testSetID),
			zap.Error(err))
		return nil
	}
	return m.SessionWorkerMockNames()
}

// defaultWorkerScopeSplit returns the set's user worker-rule mock names and
// two-pass curated-background mock names separately so ServeWorkerScopeAsSession
// can enforce the read-only and non-delivery guard on curated entries alone.
func (r *Replayer) defaultWorkerScopeSplit(ctx context.Context, testSetID string) (workerRule, curated []string) {
	if r.mappingDB == nil || r.exactServing() || (r.config != nil && r.config.DisableMapping) {
		return nil, nil
	}
	mr, ok := r.mappingDB.(mappingReader)
	if !ok {
		return nil, nil
	}
	m, err := mr.GetMapping(ctx, testSetID)
	if err != nil {
		r.logger.Debug("Failed to read the worker scope from mappings; continuing without it",
			zap.String("testSetID", testSetID),
			zap.Error(err))
		return nil, nil
	}
	return m.WorkerRuleMockNames(), m.CuratedBackgroundMockNames()
}

// The third return is the test-set's startup mock names — boot traffic that
// belongs to no test case. On the mapping-based path the agent loads strictly
// by name (Agent.loadPerTestMocks -> disk.LoadByNames), so these must be merged
// into every per-test name list or the app's boot mocks are absent from the
// pool. Session-served worker mocks (defaultWorkerScopeSplit) are kept out of
// the per-test startup name list and marked IsSessionMapped once per set via
// models.ServeWorkerScopeAsSession. The timestamp path does not need them: it
// reloads startup mocks via disk.LoadBefore(firstWindowStart).
//
// Returned even when the mapping is not "meaningful", so a caller that falls
// back to timestamp filtering still sees them; harmless there, since that path
// ignores names entirely.
func (r *Replayer) determineMockingStrategy(ctx context.Context, testSetID string, isMappingEnabled bool) (bool, map[string][]models.MockEntry, []string) {
	// Default to timestamp-based strategy with empty mappings.
	defaultMappings := make(map[string][]models.MockEntry)

	if r.mappingDB == nil {
		r.logger.Debug("No mapping database available, using timestamp-based mock filtering strategy")
		return false, defaultMappings, nil
	}

	if !isMappingEnabled {
		// The calling function already logs this, so we don't log it again here.
		return false, defaultMappings, nil
	}

	// Startup mocks are read independently of the per-test mappings: they are
	// absent from `tests:` by design, so Get() cannot surface them. A read
	// failure here is not fatal — it costs the startup names, not the run.
	var startupNames []string
	if startup, serr := r.mappingDB.GetStartup(ctx, testSetID); serr != nil {
		r.logger.Debug("Failed to read startup mocks from mappings; continuing without them",
			zap.String("testSetID", testSetID),
			zap.Error(serr))
	} else {
		startupNames = (&models.Mapping{Startup: startup}).StartupMockNames()
	}
	// Worker mocks are NOT merged into startupNames here: merging them into
	// every test's per-test MockMapping (MergeStartupMockNames) would bloat
	// every UpdateMockParams call by O(C) and pin them in UnfilteredWindow.
	// Instead, loadMocksForAgent adds workerRuleMocks and curatedMocks to
	// set-load mocksWeNeed once, and models.ServeWorkerScopeAsSession marks
	// eligible entries IsSessionMapped=true once per set so mapping-mode
	// IsFiltered preference is preserved with zero per-test bloat.

	// Try to get mappings from the database.
	expectedTestMockMappings, hasMeaningfulMappings, err := r.mappingDB.Get(ctx, testSetID)
	if err != nil {
		r.logger.Debug("Failed to get mappings, falling back to timestamp-based filtering",
			zap.String("testSetID", testSetID),
			zap.Error(err))
		return false, defaultMappings, startupNames
	}

	// A set's worker mocks alone do not make it mapped: they are session mocks
	// on either path (models.ServeWorkerScopeAsSession), and a set whose tests
	// list nothing keeps the timestamp path, which reads each test's own mocks.
	if hasMeaningfulMappings {
		// Meaningful mappings were found, so use the mapping-based strategy.
		r.logger.Debug("Using mapping-based mock filtering strategy",
			zap.String("testSetID", testSetID),
			zap.Int("totalMappings", len(expectedTestMockMappings)),
			zap.Int("startupMocks", len(startupNames)))
		return true, expectedTestMockMappings, startupNames
	}

	// No meaningful mappings were found, so fall back to the timestamp-based strategy.
	//
	// NOTE: a test set whose ONLY outgoing traffic is startup traffic still
	// lands here — hasMeaningfulMappings counts per-test entries only. That is
	// deliberate: mapping-based selection exists to pick mocks PER TEST, and
	// with no per-test entry there is nothing to select. Such a set keeps the
	// timestamp path, which loads startup mocks via LoadBefore anyway.
	r.logger.Debug("No meaningful mappings found, using timestamp-based mock filtering strategy (legacy approach)",
		zap.String("testSetID", testSetID))
	return false, defaultMappings, startupNames
}

// isMockSubset checks if all expected mocks are present in the actual mocks list
// isReusableTierMock reports whether a loaded mock is a reusable, non-per-test
// tier — session / connection / config — recorded once at app startup and
// shared across every test rather than consumed by exactly one. Such mocks
// belong in the per-test mapping (so the replay mock pool is complete) but
// must be excluded from the per-test consumed-vs-expected assertion: they are
// not deterministically attributed to a single test's window, so comparing
// them would falsely demote tests to OBSOLETE. Only per-test mocks are
// compared. Tier is read from TestModeInfo.Lifetime (derived at ingest) with
// Spec.Metadata["type"] as a fallback for mocks whose lifetime wasn't derived.
func isReusableTierMock(m *models.Mock) bool {
	if m != nil && m.IsReadThrough() {
		return true
	}
	switch m.TestModeInfo.Lifetime {
	case models.LifetimeSession, models.LifetimeConnection:
		return true
	}
	if m.Spec.Metadata != nil {
		switch m.Spec.Metadata["type"] {
		case "config", "connection":
			return true
		}
	}
	return false
}

// isReusableTierState is the MockState (consumed-mock) equivalent of
// isReusableTierMock. GetConsumedMocks carries the recorder-derived Lifetime
// and metadata type, so session/connection/config/read-through mocks are carved
// out of the consumed side of the assertion and startup partitioning the same
// way they are on the expected side.
func isReusableTierState(s models.MockState) bool {
	if s.ReadThrough {
		return true
	}
	switch s.Lifetime {
	case models.LifetimeSession, models.LifetimeConnection:
		return true
	}
	switch s.Type {
	case "config", "connection":
		return true
	}
	return false
}

// partitionInitialConsumed splits the mocks consumed BEFORE the first test of a
// test set fired into two tiers:
//
//   - startup: reusable/session traffic (driver handshakes, auth, connection-
//     pool warm-up) that belongs to no single test. It is folded into the
//     consumed accounting and written as the test set's STARTUP section.
//   - rearm: per-test single-use mocks that were consumed this early only
//     because the app-readiness gate (waitForAppReady) polled an endpoint that
//     calls a mocked dependency (e.g. a /health handler running SELECT 1 against
//     a mocked DB). These belong to a real recorded test case, so they must NOT
//     be marked consumed here; withholding them from totalConsumedMocks re-arms
//     them (the next SendMockFilterParamsToAgent re-inserts them into the
//     serving pool) so their owning test consumes them.
//
// The tier is decided by isReusableTierState on the recorder-derived
// Lifetime/type carried through GetConsumedMocks.
func partitionInitialConsumed(consumed []models.MockState) (startup, rearm []models.MockState) {
	// The carry-over mocks the agent flagged are split off before
	// (splitCarriedConsumed): consumed once, never re-armed.
	for _, m := range consumed {
		if isReusableTierState(m) {
			startup = append(startup, m)
		} else {
			rearm = append(rearm, m)
		}
	}
	return startup, rearm
}

// splitCarriedConsumed splits the mocks consumed before a set's first test into
// those the agent flagged CarryOver (a carry-over mock, consumed once) and the
// rest, which partitionInitialConsumed sorts.
func splitCarriedConsumed(consumed []models.MockState) (carried, rest []models.MockState) {
	for _, m := range consumed {
		if m.CarryOver {
			carried = append(carried, m)
			continue
		}
		rest = append(rest, m)
	}
	return carried, rest
}

// splitInitialDeliveries moves any broker message delivery (SQS ReceiveMessage
// with Messages, Kafka Fetch with records) out of rearm and into startup with
// Usage=Deleted so the readiness-gate re-arm never re-stages a delivery
// consumed before the first test, and ensures any delivery already in startup
// (e.g. flagged CarryOver with Usage=Updated by an older agent or hook) is
// recorded Deleted for filterOutDeleted.
func splitInitialDeliveries(startup, rearm []models.MockState, lookup map[string]mockDisplayInfo) (nextStartup, nextRearm []models.MockState) {
	if len(lookup) == 0 {
		return startup, rearm
	}
	nextStartup = make([]models.MockState, len(startup))
	copy(nextStartup, startup)
	for i := range nextStartup {
		if lookup[nextStartup[i].Name].messageDelivery {
			nextStartup[i].Usage = models.Deleted
		}
	}
	for _, m := range rearm {
		if lookup[m.Name].messageDelivery {
			m.Usage = models.Deleted
			nextStartup = append(nextStartup, m)
			continue
		}
		nextRearm = append(nextRearm, m)
	}
	return nextStartup, nextRearm
}

func isMockSubset(actual []string, expected []string) bool {
	actualMap := make(map[string]bool)
	for _, mock := range actual {
		actualMap[mock] = true
	}

	for _, mock := range expected {
		if !actualMap[mock] {
			return false
		}
	}
	return true
}

// buildExpectedMockInfos converts the per-test expected mock list (from the
// recorded mappings) into the MockMismatchInfo.ExpectedMocks shape. Entries of
// a kind the per-test assertion leaves out (isUnassertedMockEntry: DNS, whose
// resolution order is non-deterministic, and connection failures, which
// nothing consumes at replay yet) are filtered out both at the entry level and
// via the mockKindByName lookup; listed here they would only ever show as
// spurious "expected, not consumed" entries. So are the answers the client
// never read (undelivered: models.Mock.IsUndelivered), which no replay serves,
// when a mapping names one (a hand edit, or another writer). Resolves an empty
// Kind by looking up mockKindByName so the consumer always gets a kind label
// when one is available.
//
// Extracted from RunTestSet for unit-testability.
func buildExpectedMockInfos(expectedMocks []models.MockEntry, mockKindByName map[string]models.Kind, undelivered map[string]bool) []models.MockMismatchMock {
	out := make([]models.MockMismatchMock, 0, len(expectedMocks))
	for _, m := range expectedMocks {
		if isUnassertedMockEntry(m, mockKindByName) || undelivered[m.Name] {
			continue
		}
		resolvedKind := m.Kind
		if resolvedKind == "" {
			if kind, ok := mockKindByName[m.Name]; ok {
				resolvedKind = string(kind)
			}
		}
		out = append(out, models.MockMismatchMock{Name: m.Name, Kind: resolvedKind})
	}
	return out
}

// buildActualMockInfos converts the per-test consumed mock list (from the
// instrumentation/agent) into the MockMismatchInfo.ActualMocks shape.
// `known` gates the build: when false (e.g. GetConsumedMocks failed for THIS
// test in non-instrument mode) we return an empty slice rather than walking
// stale data attributed to the wrong test case. Kinds the per-test assertion
// leaves out (models.ExcludedFromDependencyAssertion) are filtered, as they are
// from the expected list.
//
// Extracted from RunTestSet for unit-testability.
func buildActualMockInfos(consumed []models.MockState, known bool) []models.MockMismatchMock {
	out := make([]models.MockMismatchMock, 0, len(consumed))
	if !known {
		return out
	}
	for _, m := range consumed {
		if models.ExcludedFromDependencyAssertion(m.Kind) {
			continue
		}
		out = append(out, models.MockMismatchMock{Name: m.Name, Kind: string(m.Kind)})
	}
	return out
}

// backfillStartupSection adds the startup section to mappings.yaml when the
// replay captured one and the file on disk has none.
//
// Needed because the section is otherwise unreachable in the default flow:
// `keploy record` writes mappings.yaml through UpsertBatch (no startup
// capture), so by the time `keploy test` runs the file EXISTS, the
// create-if-absent branch above is skipped, UpdateTestMapping defaults to
// false, and the Startup slice built earlier is computed and discarded.
//
// ⚠ Written as a STARTUP-ONLY document, deliberately NOT by flipping
// shouldWriteMappings. That flag routes through StoreMappings ->
// mapdb.Insert, and Insert REPLACES per-test entries
// (`finalMappings[t.ID] = t.Mocks`) for every test in the document. On a
// subset run — `keploy test --tests test-A` — actualTestMockMappings holds
// only test-A, populated from THIS run's consumption, so the operator's
// curated list for test-A would be overwritten with whatever this run
// happened to consume. A short-circuited or partly-failed run writes a
// strict subset as authoritative, and the next mapping-based run fails that
// test with no_mocks. That is exactly the contract the create-if-not-present
// gate exists to protect ("once a file exists, leave it alone; to refresh the
// passing tests' entries, pass --update-test-mapping").
//
// With TestCases empty, Insert's seed-from-existing loop carries every
// on-disk entry's mocks through and only the section is added. Under the
// proven switch the rest of each entry (cases, dir, starts...) and the boots,
// suites and runner sections are kept too; without it Insert drops them, as
// it always has (mapdb.TestInsertKeepsWhatItDoesNotWrite).
//
// Fires at most once per test set (gated on the section being genuinely
// absent), so it cannot churn the file. A read failure costs the section,
// not the run. RunTestSet calls it only for a file that exists: a file it
// created would map no test and block the create that does.
//
// Extracted from RunTestSet so the gate is unit-testable: it is the exact
// decision that made the whole feature unreachable in the default flow, and the
// first fix for it clobbered per-test mappings.
func (r *Replayer) backfillStartupSection(ctx context.Context, testSetID string, actual *models.Mapping) {
	if r.mappingDB == nil || actual == nil || len(actual.Startup) == 0 {
		return
	}

	onDisk, err := r.mappingDB.GetStartup(ctx, testSetID)
	if err != nil {
		r.logger.Debug("Skipping startup-section backfill — could not read the existing section",
			zap.String("testSetID", testSetID),
			zap.Error(err))
		return
	}
	if len(onDisk) > 0 {
		return
	}

	startupOnly := &models.Mapping{
		Version:   actual.Version,
		Kind:      actual.Kind,
		TestSetID: testSetID,
		Startup:   actual.Startup,
	}
	if err := r.mappingDB.Insert(ctx, startupOnly); err != nil {
		r.logger.Error("Error adding the startup section to mappings.yaml", zap.Error(err))
		return
	}
	r.logger.Info("Added the startup section to mappings.yaml",
		zap.String("testSetID", testSetID),
		zap.Int("startupMocks", len(actual.Startup)))
}

// streamingTest is a test case deferred to the sequential streaming phase.
//
// Package-scoped rather than local to RunTestSet so newStreamingTest is
// testable: the field below carries an invariant that is easy to break by
// "simplifying".
type streamingTest struct {
	testCase *models.TestCase
	// expectedMocks is PER-TEST ONLY, deliberately.
	//
	// It feeds isMockSubsetWithConfig, which compares this against what the test
	// consumed. The agent's list is built separately at the send site and DOES
	// include the test-set's startup names — merging them here instead would be a
	// false pass: a per-test-lifetime mock consumed at boot lands in `startup:`,
	// and having it in the expected set would tolerate that unexpected
	// consumption, letting a test that should go OBSOLETE pass.
	expectedMocks []string
}

// newStreamingTest builds the deferred entry for a streaming test case. It
// copies the test case because the caller's loop variable is reused.
func newStreamingTest(testCase *models.TestCase, mappings map[string][]models.MockEntry) streamingTest {
	tcCopy := *testCase
	entries := mappings[testCase.Name]
	names := make([]string, len(entries))
	for i, m := range entries {
		names[i] = m.Name
	}
	return streamingTest{testCase: &tcCopy, expectedMocks: names}
}

// reportedExpectedNames is expected, a streaming test's expected mock names,
// as the mismatch report lists them: without the answers the client never
// read (undelivered: models.Mock.IsUndelivered), which no replay serves, so
// the report would name one as expected and not consumed. Only the report
// reads it; the mock-set check reads expected as it is.
func reportedExpectedNames(expected []string, undelivered map[string]bool) []string {
	out := make([]string, 0, len(expected))
	for _, name := range expected {
		if !undelivered[name] {
			out = append(out, name)
		}
	}
	return out
}

// settledVerdict is one case's final result, held for the TestCaseReporter.
//
// The test case travels with the result because the hook takes both and the
// terminal branches that record a verdict do not all have the original
// *models.TestCase in the same variable -- a no-answer failure reports the
// view it actually sent.
type settledVerdict struct {
	tc     *models.TestCase
	result *models.TestResult
}

// strictMockWindow is the user's window mode the replayer sends the agent
// (MockFilterParams.StrictMockWindow): config.Test.StrictMockWindow, strict
// when r.config is nil (unit tests, embedders), as the shipped default.
func (r *Replayer) strictMockWindow() bool {
	if r.config == nil {
		return true
	}
	return r.config.Test.StrictMockWindow
}

// testSetSummaryConsoleLines builds the per-test console summary lines emitted
// at the end of a test set run (unchecked background writes, before-write
// answers, deterministically excused outgoing request fields, and response
// env-rewrite excusals) from each test's last result.
func testSetSummaryConsoleLines(testCaseResults []models.TestResult) []string {
	var lines []string
	for _, res := range lastResultOfEachTest(testCaseResults) {
		if line := models.UncheckedLine(res.TestCaseID, res.Answers); line != "" {
			lines = append(lines, line)
		}
		// Each read it answered from before a write the replay had not made
		// yet, named with the write and the recording that answered.
		lines = append(lines, models.BeforeWriteLines(res.TestCaseID, res.Answers)...)
		lines = append(lines, models.HeaderExcusedLines(res.TestCaseID, res.Answers)...)
		if line := models.ResponseEnvExcusedLine(res.TestCaseID, res.Result.EnvNoise); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}
