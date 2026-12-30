package models

import (
	"cmp"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/v2/bson"
)

type TestReport struct {
	Version       Version      `json:"version" yaml:"version"`
	Name          string       `json:"name" yaml:"name"`
	Status        string       `json:"status" yaml:"status"`
	FailureReason string       `json:"failureReason,omitempty" yaml:"failure_reason,omitempty"`
	Success       int          `json:"success" yaml:"success"`
	Failure       int          `json:"failure" yaml:"failure"`
	Obsolete      int          `json:"obsolete,omitempty" yaml:"obsolete,omitempty"`
	HighRisk      int          `json:"high_risk,omitempty" yaml:"high-risk,omitempty"`
	MediumRisk    int          `json:"medium_risk,omitempty" yaml:"medium-risk,omitempty"`
	LowRisk       int          `json:"low_risk,omitempty" yaml:"low-risk,omitempty"`
	Ignored       int          `json:"ignored" yaml:"ignored"`
	Total         int          `json:"total" yaml:"total"`
	Tests         []TestResult `json:"tests" yaml:"tests,omitempty"`
	TestSet       string       `json:"testSet" yaml:"test_set"`
	CreatedAt     int64        `json:"created_at" yaml:"created_at"`
	TimeTaken     string       `json:"time_taken" yaml:"time_taken"`
	CmdUsed       string       `json:"cmdUsed,omitempty" yaml:"cmdUsed,omitempty"`
	AppLogs       string       `json:"appLogs,omitempty" yaml:"app_logs,omitempty"`
	// CaptureVerification is what keploy's check that its agent tracked every
	// process of this test set found, when it found something: the capture
	// was incomplete (a process went untracked; the set is FAILED, and its
	// JUnit suite carries a failed "keploy capture" case), or could not be
	// verified (the count could not be read). Absent when nothing was lost,
	// and when nothing was checked (an agent that does not count, a run that
	// does not mock): a report does not tell those two apart.
	CaptureVerification *CaptureVerification `json:"capture_verification,omitempty" yaml:"capture_verification,omitempty"`
	// CaptureWarnings are non-fatal capture notices recorded in default mode
	// (for example, UDP DNS queries refused past the 16-nameserver slot limit).
	// They are emitted on the report without changing the test-set verdict.
	CaptureWarnings []string `json:"captureWarnings,omitempty" yaml:"capture_warnings,omitempty"`
	// Real is what the set's run saw of mock.real beyond its test cases
	// (proven switch): the destinations it reached, and the connections
	// keploy could not capture outside them. RealListed are the
	// destinations the recordings of its test cases that ran list. Absent
	// without a mock.real list.
	Real       *RealRun `json:"real,omitempty" yaml:"real,omitempty"`
	RealListed []string `json:"realListed,omitempty" yaml:"real_listed,omitempty"`
	// RealFailure is why mock.real failed the set (design v14 §8.2 rule 4):
	// a destination the recordings list that the run never reached, or
	// that never answered. JUnit fails a case of its own with it.
	RealFailure string `json:"realFailure,omitempty" yaml:"real_failure,omitempty"`
	// UnclaimedCalls are the calls the set's application made outside every
	// test that no mock answered (proven switch): after its last test, a pool
	// miss no later test takes, and before its first, as it started
	// (UnmatchedCall.BeforeSet); and those a parser held for a later test's
	// recording that no test answered, wherever they were made
	// (UnmatchedCall.Held). They fail the set; JUnit fails a case of its own
	// with them, and another with the held ones.
	UnclaimedCalls []UnmatchedCall `json:"unclaimedCalls,omitempty" yaml:"unclaimed_calls,omitempty"`
	// OutsideTestMisses are the calls the set's application made outside
	// every test that no mock answered and that fail nothing, each once
	// with how many times it was made, and what to do about it: with the
	// proven switch off, every one, made as it started, before the set's
	// first test, or after its last (no parser holds a call for a later
	// test then); with it on, those that count against no test (a DNS
	// lookup, a background call), made before its first test, after its
	// last, or held for a later test's recording. A call outside every test
	// is served, not required: the set's verdict is what it would be
	// without them. Each is named by its shape (OutsideTestMiss), as
	// keploy's log lines name a call: the report may be uploaded.
	OutsideTestMisses []OutsideTestMiss `json:"outsideTestMisses,omitempty" yaml:"outside_test_misses,omitempty"`
	// OutsideOnly says, under the proven switch, that keploy's replay failed
	// the set for the calls its application made outside every test alone
	// (UnclaimedCalls that are OutsideEveryTest: made between two tests, or
	// made in a test and decided after it ended): with them left out, the
	// set's reason is empty and it ends as its tests' verdicts end it
	// (PASSED when none of them failed). Those calls fail the run and no
	// test, so a reader that charges a set's own failure to every test of
	// the set charges these tests nothing for them. false for every other
	// set, and without the switch.
	OutsideOnly bool `json:"outsideOnly,omitempty" yaml:"outside_only,omitempty"`
	// AppNotStopped, under the proven switch, says why keploy read the set's
	// end with its application still running (a stack kept across test-sets,
	// --keep-app-alive, an application keploy did not start): a call the
	// application made after that read is not judged (P101-c). The set's
	// verdict is what the read found.
	AppNotStopped string `json:"appNotStopped,omitempty" yaml:"app_not_stopped,omitempty"`
	// Proven says the set was run under the proven switch (KEPLOY_PROVEN=1),
	// so its results carry the proven model's evidence: a report renders it
	// from this, not from the switch of the process rendering it. Set on
	// every report a set run under the switch writes; absent for a set run
	// without it.
	Proven bool `json:"proven,omitempty" yaml:"proven,omitempty"`
	// SetAnswers are, under the proven switch, the answered calls
	// (UnmatchedCall.Answer) the set's end charged to the set, no test: made
	// before its first test or after its last. They never fail
	// the set, nor land in UnclaimedCalls. Absent when there is none.
	SetAnswers []UnmatchedCall `json:"setAnswers,omitempty" yaml:"set_answers,omitempty"`
	// DroppedJavaAgents lists the redacted -javaagent tokens Keploy stripped
	// from the replay pod when DroppedJavaAgentsState is checked_dropped.
	DroppedJavaAgents []string `json:"droppedJavaAgents,omitempty" yaml:"droppedJavaAgents,omitempty"`
	// DroppedJavaAgentsState is the three-state result of checking whether
	// Keploy dropped a customer -javaagent from the replay pod:
	// checked_dropped, checked_none, or unknown.
	DroppedJavaAgentsState string `json:"droppedJavaAgentsState,omitempty" yaml:"droppedJavaAgentsState,omitempty"`
	// ExcusedAbsentHeaders summarizes the absent outgoing propagated headers
	// that actually excused a served call in this run, with call counts.
	ExcusedAbsentHeaders []ExcusedAbsentHeaderSummary `json:"excusedAbsentHeaders,omitempty" yaml:"excusedAbsentHeaders,omitempty"`
	// AbsentHeadersNotApplied explains that absent propagated-header rules
	// were sent by the client but not acknowledged by an older agent.
	AbsentHeadersNotApplied string `json:"absentHeadersNotApplied,omitempty" yaml:"absentHeadersNotApplied,omitempty"`
	// AbsentHeadersNotExcusedReason explains why absent propagated headers
	// were not excused (e.g. no agent dropped, unknown state, or unstamped set).
	AbsentHeadersNotExcusedReason string `json:"absentHeadersNotExcusedReason,omitempty" yaml:"absentHeadersNotExcusedReason,omitempty"`
	// AbsentHeaderNamesUnsupported is true when at least one /updatemockparams
	// ack in this test set lacked X-Keploy-Absent-Header-Names: v1 (older agent).
	AbsentHeaderNamesUnsupported bool `json:"absentHeaderNamesUnsupported,omitempty" yaml:"absent_header_names_unsupported,omitempty" bson:"absentheadernamesunsupported,omitempty"`
	// UncertainAnswerCount is the total number of uncertain-answer and
	// date-choice serves observed across this test set, including any events
	// beyond the per-test UncertainAnswers cap.
	UncertainAnswerCount int `json:"uncertain_answer_count,omitempty" yaml:"uncertain_answer_count,omitempty" bson:"uncertain_answer_count,omitempty"`
}

// Three-state values for TestReport.DroppedJavaAgentsState.
const (
	DroppedJavaAgentsStateCheckedDropped = "checked_dropped"
	DroppedJavaAgentsStateCheckedNone    = "checked_none"
	DroppedJavaAgentsStateUnknown        = "unknown"
)

// ExcusedAbsentHeaderSummary records one absent header name that excused at
// least one served call or test response during a test set run.
type ExcusedAbsentHeaderSummary struct {
	Name   string `json:"name" yaml:"name"`
	Calls  int    `json:"calls" yaml:"calls"`
	Rule   string `json:"rule,omitempty" yaml:"rule,omitempty" bson:"rule,omitempty"`
	Reason string `json:"reason,omitempty" yaml:"reason,omitempty" bson:"reason,omitempty"`
}

// Source values for ExcusedAbsentHeader.Source.
const (
	ExcusedAbsentHeaderSourceList           = "list"
	ExcusedAbsentHeaderSourceBucket         = "bucket"
	ExcusedAbsentHeaderSourcePass1Tolerated = "pass1_tolerated"
)

// ExcusedAbsentHeader records one absent outgoing request header name excused
// by the per-test ExcusedAbsentHeaderNames list ("list") or the requestheader
// bucket ("bucket") during a test case, attributed at excusal time by open
// test ID.
type ExcusedAbsentHeader struct {
	Name   string `json:"name" yaml:"name"`
	Source string `json:"source" yaml:"source"`
	Host   string `json:"host,omitempty" yaml:"host,omitempty"`
}

// CaptureVerificationStatus is the outcome of checking that the agent tracked
// every process of a test set.
type CaptureVerificationStatus string

const (
	// CaptureIncomplete: a process went untracked (the kernel refused it a
	// place in the agent's PID map), so its dependency calls may have reached
	// the real service unmocked. The set is FAILED for it.
	CaptureIncompleteStatus CaptureVerificationStatus = "incomplete"
	// CaptureUnverified: the agent counts untracked processes, but keploy
	// could not read the count, so the capture could not be confirmed. With
	// the proven switch off the set's pass/fail is left as decided (only
	// mock mode's --strict fails on it); with it on the set is not judged.
	CaptureUnverifiedStatus CaptureVerificationStatus = "unverified"
)

// CaptureVerification is the capture-completeness outcome carried in a
// TestReport (and the JUnit and json projections).
type CaptureVerification struct {
	Status CaptureVerificationStatus `json:"status" yaml:"status"`
	Reason string                    `json:"reason" yaml:"reason"`
}

type TestCoverage struct {
	FileCov  map[string]string `json:"fileCoverage" yaml:"file_coverage"`
	TotalCov string            `json:"totalCoverage" yaml:"total_coverage"`
	Loc      Loc               `json:"loc" yaml:"loc"`
}

type Loc struct {
	Total   int `json:"total" yaml:"total"`
	Covered int `json:"covered" yaml:"covered"`
}

func (tr *TestReport) GetKind() string {
	return "TestReport"
}

type TestResult struct {
	Kind         Kind        `json:"kind" yaml:"kind"`
	Name         string      `json:"name" yaml:"name"`
	Status       TestStatus  `json:"status" yaml:"status"`
	Started      int64       `json:"started" yaml:"started"`
	Completed    int64       `json:"completed" yaml:"completed"`
	TestCasePath string      `json:"testCasePath" yaml:"test_case_path"`
	MockPath     string      `json:"mockPath" yaml:"mock_path"`
	TestCaseID   string      `json:"testCaseID" yaml:"test_case_id"`
	Req          HTTPReq     `json:"req" yaml:"req,omitempty"`
	Res          HTTPResp    `json:"resp" yaml:"resp,omitempty"`
	GrpcReq      GrpcReq     `json:"grpcReq,omitempty" yaml:"grpcReq,omitempty"`
	GrpcRes      GrpcResp    `json:"grpcRes,omitempty" yaml:"grpcRes,omitempty"`
	Noise        Noise       `json:"noise" yaml:"noise,omitempty"`
	Result       Result      `json:"result" yaml:"result"`
	TimeTaken    string      `json:"time_taken" yaml:"time_taken"`
	FailureInfo  FailureInfo `json:"failure_info,omitempty" yaml:"failure_info,omitempty"`
	// SkipReason says why keploy skipped this test: set on an IGNORED result
	// whose skip carried a reason (a quarantine, with its class and why, or a
	// skip of another kind: SkipKind), and rendered into the JUnit <skipped>
	// message and the text report. Empty for every other result, and for a
	// test skipped without one.
	SkipReason string `json:"skip_reason,omitempty" yaml:"skip_reason,omitempty"`
	// SkipKind is the kind of the skip SkipReason gives the reason for: empty
	// for a quarantine (SkipQuarantined), and for every result without a
	// reason; SkipThisRunOnly for a test skipped for that run only, and
	// SkipUntilRerecorded for one skipped until it is recorded again.
	SkipKind SkipKind `json:"skip_kind,omitempty" yaml:"skip_kind,omitempty"`
	// MockMismatches captures expected vs actually-consumed mocks for THIS test.
	// Distinct from FailureInfo.MockMismatch (which only fires when the mock
	// pool diverged AND the test case is OBSOLETE) — this field is set for
	// every test that flows through the standard replay loop (pass or fail),
	// so passing tests can also surface their consumed mocks for the report UI.
	// Name mirrors the sandbox integration runner's
	// IntegrationStepResult.MockMismatches.
	//
	// Populated by:
	//   - Replayer.RunTestSet's per-test result block, both instrument and
	//     non-instrument (k8s-proxy / remote-agent) modes.
	//
	// NOT populated by:
	//   - The deferred streaming-test path (Phase 2 stream replay) — those
	//     TestResults are persisted without this field.
	//   - Standard replay loop when the per-test consumed-mock fetch
	//     (GetConsumedMocks, in either instrument or non-instrument mode)
	//     fails. The replayer skips emitting MockMismatches rather than
	//     attribute stale loop-scoped data to the wrong test case.
	//   - Replay without an agent, and results written before a test reaches
	//     the replay loop (a test that could not be sent).
	//
	// Present, even with both lists empty, whenever the consumed mocks were
	// read: an empty value says the test consumed no asserted mock and its
	// mapping names none (no mapping, or only DNS, connection-failure, startup
	// or undelivered entries). DNS, connection-failure and startup mocks are
	// never listed on either side, so it may have consumed those.
	// Consumers should treat an absent value as "data not available for
	// this test / run mode", NOT "no mocks were consumed".
	MockMismatches *MockMismatchInfo `json:"mock_mismatches,omitempty" yaml:"mock_mismatches,omitempty"`
	// Captured is what this test case's {{capture ...}} placeholders took
	// from the app's answer, in order: each key's value for the rest of the
	// run. Absent when the expected response captures nothing.
	Captured []TemplateCapture `json:"captured,omitempty" yaml:"captured,omitempty"`
	// TemplateFailures are the template variable places the app's answer
	// did not satisfy: a capture that found no value of its type, a use that
	// did not hold its key's value; or, for a test case refused when its set
	// loaded (never sent), each placeholder refused (Refused). Each fails
	// the test case on its own, noise or not, unless the mock set's
	// divergence demotes the test case to OBSOLETE (as it demotes any
	// failure without --strict-failure); the report still names the places.
	// Absent when there is none.
	TemplateFailures []TemplateFailure `json:"template_failures,omitempty" yaml:"template_failures,omitempty"`
	// Real are the mock.real destinations the test case used while it ran
	// (proven switch): its REAL rows. Absent when it used none.
	Real []RealUse `json:"real,omitempty" yaml:"real,omitempty"`
	// Variables are the test variables bound while the test case ran (proven
	// switch): the values its request sent, and each value a dependency call
	// carried where the learn step found it first, with where it was taken.
	// A later call that sent another value failed the test case as a miss.
	// Absent when none was bound.
	Variables []VariableBinding `json:"variables,omitempty" yaml:"variables,omitempty"`
	// ExcusedAbsentHeaderNames lists the absent outgoing request header names
	// excused during this test case by the per-test list or the requestheader
	// bucket, attributed at excusal time by open test ID.
	ExcusedAbsentHeaderNames []ExcusedAbsentHeader `json:"excusedAbsentHeaderNames,omitempty" yaml:"excused_absent_header_names,omitempty" bson:"excusedabsentheadernames,omitempty"`
	// UncertainAnswers lists redacted uncertain-answer and date-choice notices
	// recorded during this test case (capped at MaxUncertainAnswersPerTest
	// unique entries per test).
	UncertainAnswers []UncertainAnswerNotice `json:"uncertain_answers,omitempty" yaml:"uncertain_answers,omitempty" bson:"uncertain_answers,omitempty"`
	// UncertainAnswerCount records the total uncertain-answer events observed
	// for this test case when events exceed the per-test UncertainAnswers cap.
	UncertainAnswerCount int `json:"uncertain_answer_count,omitempty" yaml:"uncertain_answer_count,omitempty" bson:"uncertain_answer_count,omitempty"`
	// Answers are the answered calls (UnmatchedCall.Answer) charged to this
	// test's window, or to the gap before it, as misses are: under the
	// proven switch a pairing record's full round made and a background
	// write answered by its kind; with it off a call answered with the
	// recording of another call (AnsweredAsAnother: other_id,
	// closest_body). They never fail the test, nor land in
	// FailureInfo.UnmatchedCalls. Absent when there is none.
	Answers []UnmatchedCall `json:"answers,omitempty" yaml:"answers,omitempty"`
	// Rewritten are the places of the expected response a replay hook
	// rewrote for this send before the answer was compared with it
	// (TestCase.ExpectedRewrite), each with its recorded value and why: the
	// comparison read the rewritten value there. Absent when there is none.
	Rewritten []RewrittenPlace `json:"rewritten,omitempty" yaml:"rewritten,omitempty"`
	// AppliedTransforms records the declarative transforms applied for this
	// test case (on its request or matched mock answers). Absent when none ran.
	AppliedTransforms []AppliedTransform `json:"applied_transforms,omitempty" yaml:"applied_transforms,omitempty"`
	// ClockFreeze reports whether clock freeze was active for this test case
	// and, when active, the instant the application's clock was frozen to.
	// Absent when not recorded.
	ClockFreeze *ClockFreezeInfo `json:"clock_freeze,omitempty" yaml:"clock_freeze,omitempty"`
}

// AppliedTransform records one declarative replay transform applied during a
// test case, carrying metadata only (never raw recorded or live values).
type AppliedTransform struct {
	Name        string `json:"name" yaml:"name"`
	At          string `json:"at" yaml:"at"`
	Place       string `json:"place" yaml:"place"`
	Function    string `json:"function" yaml:"function"`
	SigningMode string `json:"signing_mode,omitempty" yaml:"signing_mode,omitempty"`
	SecretRef   string `json:"secret_ref,omitempty" yaml:"secret_ref,omitempty"`
	Summary     string `json:"summary,omitempty" yaml:"summary,omitempty"`
}

// ClockFreezeInfo reports whether clock freeze was active for a test case and
// the instant it was frozen to.
type ClockFreezeInfo struct {
	Active  bool       `json:"active" yaml:"active"`
	Instant *time.Time `json:"instant,omitempty" yaml:"instant,omitempty"`
}

// TemplateFailure is one template variable place a test case failed on, or
// one placeholder it was refused for when its test set loaded.
type TemplateFailure struct {
	// Where is the place: in the answer for a failure ("body.id", "header
	// Set-Cookie.sid"), in the test case for a refusal ("request body",
	// "response body.items[0].id").
	Where string `json:"where" yaml:"where"`
	// Placeholder is the placeholder as the test case writes it.
	Placeholder string `json:"placeholder" yaml:"placeholder"`
	// Why says what the place needed and what the answer held; for a
	// refusal, why the placeholder cannot run and the edit to make.
	Why string `json:"why" yaml:"why"`
	// Refused marks a placeholder refused when the test set loaded: the test
	// case was never sent, and there is no answer to accept. A refusal with
	// no Placeholder refuses the test case's whole test set (one an
	// interrupted keploy templatize left half-written, or one a mock of which
	// a replay hook refused; category TEST_SET_REFUSED), not a placeholder of
	// it.
	Refused bool `json:"refused,omitempty" yaml:"refused,omitempty"`
}

// TemplateCapture is one value a test case's expected response took from the
// app's answer through a {{capture ...}} placeholder.
type TemplateCapture struct {
	Key   string `json:"key" yaml:"key"`
	Value string `json:"value" yaml:"value"`
	// Where is the place in the answer: "body.items[0].id", "header Set-Cookie.sid".
	Where string `json:"where" yaml:"where"`
}

// FailureInfo captures structured diagnostic data about why a test case failed or became obsolete.
// Populated by the matcher (Risk/Category/Assessment) and the replayer (MatchedCalls/UnmatchedCalls/MockMismatch).
// Consumed by k8s-proxy to build TestCaseFailureDetails for the platform API.
type FailureInfo struct {
	Risk           RiskLevel          `json:"risk,omitempty" yaml:"risk,omitempty"`
	Category       []FailureCategory  `json:"category,omitempty" yaml:"category,omitempty"`
	Assessment     *FailureAssessment `json:"assessment,omitempty" yaml:"assessment,omitempty"`
	MockMismatch   *MockMismatchInfo  `json:"mock_mismatch,omitempty" yaml:"mock_mismatch,omitempty"`
	MatchedCalls   []MatchedCall      `json:"matched_calls,omitempty" yaml:"matched_calls,omitempty"`
	UnmatchedCalls []UnmatchedCall    `json:"unmatched_calls,omitempty" yaml:"unmatched_calls,omitempty"`
	// UnmatchedCallsUnread says UnmatchedCalls may be missing calls: the
	// agent's record of the calls no mock answered during this test could not
	// all be read (models.ErrUnmatchedCallsUnread, or the read failed). The
	// test's evidence is unknown, so its test set is not judged. Set only under
	// the proven switch.
	UnmatchedCallsUnread bool `json:"unmatched_calls_unread,omitempty" yaml:"unmatched_calls_unread,omitempty"`
	// MissesUnattributed says, with the proven switch off, what
	// UnmatchedCallsUnread says under it: the calls no mock answered during
	// this test could not all be read, so a miss of this test may be missing
	// from it, or have been read with another test's. With the switch off a
	// miss fails no test, so the test's verdict stands, and nothing reads this
	// as no verdict; but nothing may take a failed difference of its test set
	// for noise, which may be that miss's (enterprise's auto-noise learns none
	// for the set). Set only with the switch off.
	MissesUnattributed bool `json:"misses_unattributed,omitempty" yaml:"misses_unattributed,omitempty"`
	// TestMocksUnread says the mocks this test consumed could not be read
	// from keploy's agent, so whether it made every call it recorded is
	// unknown: it has no verdict, and its test set is not judged. Set only
	// under the proven switch, before any hook reads the result.
	TestMocksUnread bool `json:"test_mocks_unread,omitempty" yaml:"test_mocks_unread,omitempty"`
	// VariablesUnchecked says why what this test captured could not be
	// checked against what its dependency calls carried (a keploy-side
	// fault): it has no verdict, and its test set is not judged. Set only
	// under the proven switch.
	VariablesUnchecked string `json:"variables_unchecked,omitempty" yaml:"variables_unchecked,omitempty"`
	// UnconsumedMocks are, under KEPLOY_PROVEN=1, the test mocks this test
	// did not consume: the mocks of its recorded mapping its per-test
	// assertion owns (data-plane mocks; connection failures and
	// protocol-phase mocks are not owned) that it made no call for, each of
	// which fails it (a recorded call was not made). In recorded order, every
	// one: Result.DepResult caps its rows and names a target, not the mock.
	// Empty with the switch off, and for a test that owned none or whose
	// consumption was not read (TestMocksUnread).
	UnconsumedMocks []UnconsumedMock `json:"unconsumed_mocks,omitempty" yaml:"unconsumed_mocks,omitempty"`
	// CaptureIncomplete is, under KEPLOY_PROVEN=1, what keploy's agent could
	// not capture that is charged to this test, each of which fails it:
	//   - an agent-life kind (pid_map_refused, app_subtree_untracked, and any
	//     other kind): what the agent lost since the test set began, as this
	//     test ended. Such a loss taints the test running when it happened
	//     and every later test of the set (design v14 §3.2); a process of the
	//     application's that keploy could not place (AppLife) taints every
	//     test since that application started, in this set or an earlier one
	//     it served (--keep-app-alive), and one that outlives the application
	//     every test since the run began.
	//   - a test's own kind that is judged (CaptureLossKind.PerTest:
	//     tls_handshake_failed, capture_unread, connection_unrecorded; the
	//     other test's own kinds are not judged, CannotCapture, or evidence):
	//     what the agent lost while this test ran, since the previous test
	//     ended, for this test alone.
	//   - real_uncaptured (class e, mock.real): the connections keploy could
	//     neither capture nor relay as real that were undecided or used while
	//     this test ran, counted for this test alone. One undecided across
	//     several tests is charged to each; a test that never touched it is
	//     not (§3.2 as amended for class e). keploy relays nothing of such a
	//     connection, so no later test's calls escape capture through it.
	// Empty with the switch off.
	CaptureIncomplete CaptureLosses `json:"capture_incomplete,omitempty" yaml:"capture_incomplete,omitempty"`
	// CaptureUnread says, under KEPLOY_PROVEN=1, that keploy could not read
	// whether its agent captured every call while this test ran (the count
	// could not be read, at the test's end or at its set's mark): the test
	// has no verdict, and its set is not judged.
	CaptureUnread bool `json:"capture_unread,omitempty" yaml:"capture_unread,omitempty"`
	// CannotCapture is, under KEPLOY_PROVEN=1, what keploy cannot capture at
	// all that the application did while this test or one before it ran
	// (decision 20: a call over a Unix socket, or Unix sockets keploy cannot
	// see), and every other loss that leaves a test without a verdict
	// (CaptureLossKind.NotJudged: an agent started again while the
	// application ran on, agent_started_again, among them): the test has no
	// verdict, and its set is not judged. Never a failure.
	CannotCapture CaptureLosses `json:"cannot_capture,omitempty" yaml:"cannot_capture,omitempty"`
	// StreamHeldOpen says, under KEPLOY_PROVEN=1, why the app's stream was
	// not read to its end: the app kept it open on keepalives, past its
	// recording (every recorded frame, or message, came, then a keepalive
	// beyond the recorded ones), or short of it (two keepalives in a row
	// and nothing of the rest between them) (row W1). The test has no
	// verdict, and its set is not judged. Never a pass, and a failure only
	// on what came.
	StreamHeldOpen string `json:"stream_held_open,omitempty" yaml:"stream_held_open,omitempty"`
	// AnswerStalled says, under KEPLOY_PROVEN=1 with no apiTimeout of the
	// user's, what the stall rule waited for when it ended the test's
	// exchange before the app's answer began, or part-way through an answer
	// that is not streamed: the app took none of the request, or not all of
	// it, or sent nothing back for the rule's grace of keploy's runnable time
	// (pkg.AnswerStallGrace, rule 15). Nothing was compared: the row is
	// built as a test with no answer is (FAILED), and the test has no
	// verdict all the same (VerdictUnknown), nor has its set.
	AnswerStalled string `json:"answer_stalled,omitempty" yaml:"answer_stalled,omitempty"`
	// MappingStale says why an OBSOLETE test has no verdict: it answered
	// differently from its recording while the dependency calls it made
	// diverged from what its recorded mapping lists (a recorded mock of its
	// mapping left unconsumed, or a mock outside it consumed). keploy cannot
	// tell a regression from a stale mapping then, so the test is not
	// judged, and neither is its set: never the silent pass an OBSOLETE once
	// was (false-pass row 0). Set with the proven switch off, the only place
	// a wrong answer is demoted.
	MappingStale string `json:"mapping_stale,omitempty" yaml:"mapping_stale,omitempty"`
	// LearningNotKept says, under KEPLOY_PROVEN=1 in record's full round, why
	// keploy did not keep what its agent learned on the mocks this test
	// consumed, and what it did not keep: the agent did not say it read the
	// test case's request (an agent older than keploy), so a value the
	// application took from the request may have been learned as noise, or
	// as a variable that takes any value. A test that passed may have passed
	// on it alone, so the test has no verdict, and its test set is not
	// judged.
	LearningNotKept string `json:"learning_not_kept,omitempty" yaml:"learning_not_kept,omitempty"`
	// NotFound says why a FAILED test was never run: the run selected it by
	// name (test.selectedTests in keploy.yml, or the enterprise binary's -t
	// set:case), and its test set holds no test case of that name ("test
	// case <name> not found in <set>"). It has no request and no answer, and
	// is filed under TEST_CASE_NOT_FOUND.
	NotFound string `json:"not_found,omitempty" yaml:"not_found,omitempty"`
}

// MappingStaleRemedy is what to do about a test whose recorded mapping
// diverged from what it consumed (FailureInfo.MappingStale).
const MappingStaleRemedy = "re-record the test-set, or run keploy test with --disable-mapping --update-test-mapping to replay it by recorded time and write its mapping afresh"

// NotJudged is why the test has no verdict, whatever its status says: what
// keploy could not read or check of it (UnmatchedCallsUnread,
// TestMocksUnread, VariablesUnchecked, CaptureUnread, LearningNotKept), or
// what it cannot capture at all (CannotCapture, decision 20), one reason
// each.
// Empty for a judged test. Each is set only under the proven switch, so a
// result written without it is never unjudged, but for MappingStale, which is
// set with it off, the only place a wrong answer is demoted to OBSOLETE.
func (fi FailureInfo) NotJudged() []string {
	var why []string
	if fi.UnmatchedCallsUnread {
		why = append(why, "keploy could not read every call it made that no recorded mock answered")
	}
	if fi.TestMocksUnread {
		why = append(why, "keploy could not read which of its recorded calls it made")
	}
	if fi.VariablesUnchecked != "" {
		why = append(why, "keploy could not check what it captured against its dependency calls: "+fi.VariablesUnchecked)
	}
	if fi.CaptureUnread {
		why = append(why, "keploy could not read whether its agent captured every call while it ran")
	}
	if len(fi.CannotCapture) > 0 {
		why = append(why, strings.TrimPrefix(fi.CannotCapture.NotJudgedText(), "not judged: "))
	}
	if fi.StreamHeldOpen != "" {
		why = append(why, fi.StreamHeldOpen)
	}
	if fi.AnswerStalled != "" {
		why = append(why, fi.AnswerStalled)
	}
	if fi.MappingStale != "" {
		why = append(why, fi.MappingStale)
	}
	if fi.LearningNotKept != "" {
		why = append(why, fi.LearningNotKept)
	}
	return why
}

// VerdictUnknown is why the test has no verdict although its row reads as
// one (FailureInfo.NotJudged): empty for a judged test, for a FAILED one
// (what could not be read can only add to why it failed) unless nothing was
// compared because the stall rule ended its answer (AnswerStalled), and for
// one keploy skipped (IGNORED, which says it has no verdict). MappingStale
// counts on an OBSOLETE row only. JUnit and the NDJSON mark a test by this one
// predicate.
func (r TestResult) VerdictUnknown() []string {
	if r.Status == TestStatusIgnored {
		return nil
	}
	if r.Status == TestStatusFailed && r.FailureInfo.AnswerStalled == "" {
		return nil
	}
	// A FAILED row whose answer the stall rule ended (AnswerStalled) was
	// compared with nothing: its FAILED says no answer came, not that one
	// differed.
	fi := r.FailureInfo
	if r.Status != TestStatusObsolete {
		// MappingStale is a demoted wrong answer's: a row a hook relabelled
		// since says its own verdict.
		fi.MappingStale = ""
	}
	return fi.NotJudged()
}

// UnconsumedMock is a test mock a test did not consume
// (FailureInfo.UnconsumedMocks).
type UnconsumedMock struct {
	Name string `json:"name" yaml:"name"`
	Kind string `json:"kind,omitempty" yaml:"kind,omitempty"`
	// ConsumedBy names another test of the set that consumed this mock, when
	// one did: the call was made, by a sibling, and the order in which the
	// shared mock pool served the two can decide which test it counts for,
	// until each test's consumption is exact. Empty when no test consumed it.
	ConsumedBy string `json:"consumed_by,omitempty" yaml:"consumed_by,omitempty"`
	// Concurrent names, under the proven switch, the other tests whose
	// requests were open while this mock was recorded (Mapping.Groups),
	// comma-separated in window order (a string, so the struct stays
	// comparable). Unkept counts the tests whose requests were open beside
	// them that the recording did not keep (models.ConcurrencyGroup.Unkept):
	// one of those may have made it.
	Concurrent string `json:"concurrent,omitempty" yaml:"concurrent,omitempty"`
	// WhyNot says why this replay did not share the mock between those
	// tests (ConcurrentNotShared*: it lists it under this test by time
	// alone, or where keploy record's full round left it, unproven), with
	// Stated for ConcurrentNotSharedStates. Empty, with Concurrent or Unkept
	// set, only for the one case keploy proved: keploy record's full round
	// shared it between them and no call of theirs matched it exactly (it
	// learns nothing against a recording they share), so it is charged to
	// each of them that ran; Closest then names the one whose call came
	// closest to it, when the learn step saw one.
	WhyNot  string `json:"why_not,omitempty" yaml:"why_not,omitempty"`
	Stated  string `json:"stated,omitempty" yaml:"stated,omitempty"`
	Closest string `json:"closest,omitempty" yaml:"closest,omitempty"`
	Unkept  int    `json:"unkept,omitempty" yaml:"unkept,omitempty"`
	// RepeatOf says that this recorded call, which this replay never made, is
	// identical to a recording an earlier test of the set made, which
	// answered that test's call at this replay: an application that keeps an
	// answer for a span of elapsed time asked again at record, where the
	// recording ran past the span, and not at a faster replay
	// (models.RepeatNote). NextSteps is its sentence (ExplainUnmade). Both are
	// empty when no such recording is known.
	RepeatOf  *RepeatNote `json:"repeat_of,omitempty" yaml:"repeat_of,omitempty"`
	NextSteps string      `json:"next_steps,omitempty" yaml:"next_steps,omitempty"`
}

// MockMismatchMock identifies a mock in the expected/actual mock sets carried by
// MockMismatchInfo. Used for both the obsolete-mismatch reporting path
// (FailureInfo.MockMismatch) and the always-populated TestResult.MockMismatches
// field that exposes per-test mock consumption to report consumers.
type MockMismatchMock struct {
	Name string `json:"name" yaml:"name"`
	Kind string `json:"kind,omitempty" yaml:"kind,omitempty"`
}

// MockMismatchInfo records the expected (recorded) vs actual (consumed during
// replay) mock sets for a test case. Used in two places with different
// semantics:
//
//   - FailureInfo.MockMismatch — populated only when the test became OBSOLETE
//     due to mock-pool divergence (mocks were added/removed between recording
//     and replay).
//   - TestResult.MockMismatches — populated for EVERY test that went through
//     the replay loop, regardless of pass/fail or obsolescence, whenever its
//     consumed mocks were read, both lists empty for a test with no
//     dependency. Lets report UIs render expected vs consumed mocks for
//     passing tests too.
type MockMismatchInfo struct {
	ExpectedMocks []MockMismatchMock `json:"expected_mocks,omitempty" yaml:"expected_mocks,omitempty"`
	ActualMocks   []MockMismatchMock `json:"actual_mocks,omitempty" yaml:"actual_mocks,omitempty"`
}

// MatchedCall represents an outgoing call that was successfully matched to a recorded mock.
type MatchedCall struct {
	MockName string `json:"mock_name" yaml:"mock_name"`                   // internal mock reference for View Mock
	Protocol string `json:"protocol,omitempty" yaml:"protocol,omitempty"` // Http, Mongo, Postgres, etc.
	Summary  string `json:"summary,omitempty" yaml:"summary,omitempty"`   // e.g. "GET /posts?id=1", "DNS dep-service", "MongoDB find"
}

// FieldReason is a field a replay refused a call in, as a reason names it
// (no part that may be a value: FieldShape), and why it refused it, which
// names no value either (MockMismatchReport.FieldReasons).
type FieldReason struct {
	Field string `json:"field" yaml:"field"`
	Why   string `json:"why" yaml:"why"`
}

// FieldReasonShapes are rs whose field is its own shape (FieldShape), once
// each, for a reason that names them: a reason of a field that may name a
// value is left out, as its why may quote that field.
func FieldReasonShapes(rs []FieldReason) []FieldReason {
	var out []FieldReason
	for _, r := range rs {
		if r.Field == "" || r.Why == "" || FieldShape(r.Field) != r.Field || slices.Contains(out, r) {
			continue
		}
		out = append(out, r)
	}
	return out
}

// UnmatchedCall represents an outgoing call during replay that had no matching mock.
type UnmatchedCall struct {
	Protocol      string `json:"protocol" yaml:"protocol"`
	ActualSummary string `json:"actual_summary,omitempty" yaml:"actual_summary,omitempty"` // e.g. "POST /comments"
	// PathTag mirrors MockMismatchReport.PathTag: the tag of an HTTP call's
	// method and path that the agent's log line names it by, beside its
	// shape (models.PathTag). The report and the console print it beside the
	// summary, so a reader of the log finds the call here. "" for a call of
	// another protocol, or one an agent that tags none reported.
	PathTag     string `json:"path_tag,omitempty" yaml:"path_tag,omitempty"`
	Destination string `json:"destination,omitempty" yaml:"destination,omitempty"` // outgoing call's destination/domain (HTTP Host, or host:port) — which upstream missed
	// HostTag mirrors MockMismatchReport.HostTag: the tag of Destination's
	// host name that the agent's log line names it by, beside its shape
	// (models.HostTag). The report, the console and the misses file print it
	// beside the destination. "" for an IP address, or one an agent that tags
	// no host reported. Like PathTag, never in a receipt (Sanitized).
	HostTag string `json:"host_tag,omitempty" yaml:"host_tag,omitempty"`
	// Operation mirrors MockMismatchReport.Operation: the label of the
	// operation an HTTP call carries ("query GetAppLabels"), "" when none. It
	// names no value (HTTPOperationOf drops a label that could), so a
	// sanitized call keeps it. A line for a person names the call with it
	// (Named); ActualSummary never holds it, so no shape or identity does.
	Operation string `json:"operation,omitempty" yaml:"operation,omitempty"`
	// Command mirrors MockMismatchReport.Command: the name of a call of a
	// protocol keploy has no shape of ("GET", "Produce"), "" when its parser
	// names none. It names no value, so a sanitized call keeps it
	// (CommandName) and its shape is it (MissShape).
	Command string `json:"command,omitempty" yaml:"command,omitempty"`
	// LiveDestination is, under the proven switch, the address the call was
	// made to when Destination names it as the recording does instead (the
	// mocks' destAddr: 127.0.0.1:27017 where the app reached [::1]:27017,
	// the same loopback port), so a reader who greps mocks.yaml for
	// Destination finds the mocks; "" when the two are the same.
	LiveDestination string `json:"live_destination,omitempty" yaml:"live_destination,omitempty"`
	ClosestMock     string `json:"closest_mock,omitempty" yaml:"closest_mock,omitempty"` // internal mock reference for View Closest
	Diff            string `json:"diff,omitempty" yaml:"diff,omitempty"`
	NextSteps       string `json:"next_steps,omitempty" yaml:"next_steps,omitempty"` // actionable remediation guidance from the matcher
	// MatchPhase, CandidateCount and FieldDiffs mirror MockMismatchReport so
	// report consumers (CLI `keploy report`, report yaml, platform UI) can
	// render structured field-level drift instead of an opaque string. Paths
	// in FieldDiffs use the noise-config vocabulary and can be copied
	// verbatim into test.globalNoise / spec.assertions.noise.
	MatchPhase string `json:"match_phase,omitempty" yaml:"match_phase,omitempty"`
	// DestinationScope mirrors MockMismatchReport.DestinationScope
	// (DestinationScope* constants). It is a separate axis from MatchPhase:
	// "not_in_compared_set" says no mock this miss was compared against
	// targeted the call's upstream, while MatchPhase still reports where the
	// cascade stopped. Omitted when empty — the protocol supplied no
	// destination evidence, and an absent field is the only honest rendering
	// of "we did not check".
	DestinationScope string `json:"destination_scope,omitempty" yaml:"destination_scope,omitempty"`
	// ClosestOnAnotherRoute mirrors MockMismatchReport.ClosestOnAnotherRoute:
	// the closest mock named is a recording of another route than the call's.
	ClosestOnAnotherRoute bool            `json:"closest_on_another_route,omitempty" yaml:"closest_on_another_route,omitempty"`
	CandidateCount        int             `json:"candidate_count,omitempty" yaml:"candidate_count,omitempty"`
	FieldDiffs            []MockFieldDiff `json:"field_diffs,omitempty" yaml:"field_diffs,omitempty"`
	// ClosestMockReq / ReceivedReq carry the FULL rendered requests for the CLI
	// side-by-side whole-mock diff (left = mock, right = live request).
	ClosestMockReq string `json:"closest_mock_req,omitempty" yaml:"closest_mock_req,omitempty"`
	ReceivedReq    string `json:"received_req,omitempty" yaml:"received_req,omitempty"`
	// VariablePlaces mirrors MockMismatchReport.VariablePlaces: the URL path
	// places of a test variable on this call, under the proven switch only.
	VariablePlaces []string `json:"variable_places,omitempty" yaml:"variable_places,omitempty"`
	// BoundIn mirrors MockMismatchReport.BoundIn: the recordings at which
	// this run bound the test variables a variable miss's refusal read, by
	// name, never a value.
	BoundIn []string `json:"bound_in,omitempty" yaml:"bound_in,omitempty"`
	// Given mirrors MockMismatchReport.Given: the given a variable miss is
	// about, by its name, never its value.
	Given string `json:"given,omitempty" yaml:"given,omitempty"`
	// VariableWhy mirrors MockMismatchReport.VariableWhy: why the variable
	// pass refused the call as ClosestMock's, by names, never a value.
	VariableWhy string `json:"variable_why,omitempty" yaml:"variable_why,omitempty"`
	// At is when the call arrived (when ArrivalAt is true) or when it missed.
	At time.Time `json:"at,omitzero" yaml:"at,omitempty"`
	// ArrivalAt reports that At was stamped at call arrival (from MarkCallRound /
	// RoundSnapshot / RoundMeta) rather than at miss decision time.
	ArrivalAt bool `json:"arrival_at,omitempty" bson:"arrivalat,omitempty" yaml:"arrival_at,omitempty"`
	// KernelArrivalAt reports that At was stamped by the OS kernel (Linux
	// SO_TIMESTAMPNS / SCM_TIMESTAMPNS) when the call's first bytes reached
	// the proxy socket, rather than taken in userspace. Only a kernel-proven
	// arrival timestamp after a test's response may move a miss out of its
	// test.
	KernelArrivalAt bool `json:"kernel_arrival_at,omitempty" bson:"kernelarrivalat,omitempty" yaml:"kernel_arrival_at,omitempty"`
	// Kind is where the call was made, under the proven switch (MissInTest,
	// MissExtraCall, MissOutsideTest); empty without it. Recorded is, for an
	// extra call, how many times the test recorded that call.
	Kind string `json:"kind,omitempty" yaml:"kind,omitempty"`
	// Instance is the test worker whose process made the call (0, left
	// out: the run of one test process, or no worker).
	Instance uint32 `json:"instance,omitempty" yaml:"instance,omitempty"`
	Recorded int    `json:"recorded,omitempty" yaml:"recorded,omitempty"`
	// SkippedReads mirrors MockMismatchReport.SkippedReads: for an extra
	// call, the reads of tests the replay's gate skips that answered the
	// same call in the test's window, by name, never a value.
	SkippedReads []string `json:"skipped_reads,omitempty" yaml:"skipped_reads,omitempty"`
	// BeforeSet says, under the proven switch, that the call was made before
	// its test set's first test began, with no test's window open: the
	// application's startup. Its Kind is MissOutsideTest. It is the set's,
	// no test's: the replay fails the set with it, naming the call, and
	// charges no test (the read of the set's first test carries it).
	BeforeSet bool `json:"before_set,omitempty" yaml:"before_set,omitempty"`
	// EarlierSetTest names, under the proven switch, the test of an earlier
	// test set whose view the call was marked in (Marked.Test), when keploy
	// decided the call only after the next set's mocks were staged: that
	// test's own call, which no read of its set could take any more. Its Kind
	// is MissOutsideTest and BeforeSet is false: it is no call of the set
	// whose read returns it, nor of any of that set's tests, and none of them
	// is charged with it. keploy test fails the run with it, naming the test
	// and the set it was made in; keploy mock's agent lists it under that
	// test (WindowOf), charged to no test. Empty for every other call.
	EarlierSetTest string `json:"earlier_set_test,omitempty" yaml:"earlier_set_test,omitempty"`
	// EarlierSet is, under the proven switch, for a call of an earlier test
	// set that keploy decided only after the next set's mocks were staged,
	// how many sets before the one whose read returns it the call was made
	// in (1: the set run just before), by the agent's count of set starts:
	// a call with EarlierSetTest, or one of no test, made in that set while
	// no test's view named one (between two of its tests, or after its
	// last), before that set's last read, which at zero latency would have
	// failed that set with it. Its Kind is MissOutsideTest and BeforeSet is
	// false, as for EarlierSetTest: keploy test fails the run with it,
	// naming the set it was made in (and its test, where it names one), and
	// charges no set or test; keploy mock's agent lists it, charged to no
	// test. 0 for every other call.
	EarlierSet int `json:"earlier_set,omitempty" yaml:"earlier_set,omitempty"`
	// Held mirrors MockMismatchReport.HeldPastWindow: a parser held the call
	// past its own window for a later test's recording, and none answered it
	// by the set's end or its connection's end, where its miss was filed. It
	// may have been made in a test or between two. It is the set's, no
	// test's: whichever read takes it, the replay fails the set with it,
	// naming it as held, and charges no test.
	Held bool `json:"held,omitempty" yaml:"held,omitempty"`
	// Between says, under the proven switch, that the call was made between
	// two tests of its set: its miss was filed while no test's window was
	// open, and the call was made while no test's view served (Kind is
	// MissOutsideTest). The next test's read carries it. It is the set's, no
	// test's: the replay fails the set with it (outside every test), naming
	// the call and the tests it was made between, and charges no test.
	Between bool `json:"between,omitempty" yaml:"between,omitempty"`
	// MadeAfter and MadeBefore name, for a call made Between two tests, the
	// test whose end the replay read last before the call (empty when none
	// of the set's tests had ended) and the test whose read carried it, which
	// began after it was made. For an earlier set's call of no test
	// (EarlierSet, no EarlierSetTest) they name tests of the attempt of that
	// set that made it, placed by the call's time (At): the test that ended
	// last before it and the first that began after it, each empty where
	// there is none, and both when keploy cannot place it. Set by the
	// replay; names, never a value.
	MadeAfter  string `json:"made_after,omitempty" yaml:"made_after,omitempty"`
	MadeBefore string `json:"made_before,omitempty" yaml:"made_before,omitempty"`
	// Late says, under the proven switch, that keploy test read the call at
	// the end of a later test than the one it was made in: the call was made
	// while a test's view served (Kind is MissInTest or MissExtraCall), and
	// keploy decided its miss only after that test's end was read. It is the
	// set's, no test's: the replay fails the set with it (outside every
	// test), named under the test it was made in (MadeIn), and charges no
	// test, nor the test whose read took it, which did not make it.
	Late bool `json:"late,omitempty" yaml:"late,omitempty"`
	// MadeIn names, for a Late call, the test it was made in: the test whose
	// view its parser's first read found (MissMark.Test). For a parser that
	// marks no round the replay names the test whose end it read last before
	// the call's (MadeAfter): the view keploy decided the miss under. A
	// name, never a value.
	MadeIn string `json:"made_in,omitempty" yaml:"made_in,omitempty"`
	// ChargedTo names, under the proven switch, the test whose end charged
	// the call to it: the call counts against that test (CountsAgainstTest)
	// and that test's evidence lists it. Empty for a call no test was
	// charged with: one made before the test process claimed the run, one
	// made outside every test (before the first, between two, or after the
	// last), one that repeats a spent recording of the set's background
	// (WindowOf), and every call without the switch. keploy mock's receipt
	// lists those of them that count against a test
	// (Receipt.UnchargedMisses), and the background misses no test's
	// evidence lists (Receipt.BackgroundMisses).
	ChargedTo string `json:"charged_to,omitempty" yaml:"charged_to,omitempty"`
	// WindowOf names, under the proven switch, the test whose window a call
	// was made in when keploy charged it to no test because it repeats a
	// spent recording of the set's background (Repeat.Background): the
	// application's own schedule (a janitor's sweep, a timer) made it again
	// after that recording answered one call, and no recording of the open
	// test's own is that call (it is no extra call of the test's, nor a
	// recording another test made). Such a call never fails the test whose
	// window it lands in; the receipt lists it, by this name, so a reader
	// sees where it landed. It also names the test a call was marked in
	// (Marked.Test) when its miss reached keploy only after that test's end was
	// read, and the call was marked before the test that read it began being
	// served: that test's own call, which keploy decided late, is charged to no
	// test it did not make (the test that read it), and is listed under this
	// name, filed in or between tests alike, and when keploy decided it only
	// after the next test set's mocks were staged (the next set's first read
	// then carries it as an earlier set's test's call, EarlierSetTest). A background
	// repeat with a mark is listed under
	// the test whose view it was marked in, none for a pool view. Empty for
	// every other call, and for one made before that test began being served,
	// whose window is not known.
	WindowOf string `json:"window_of,omitempty" yaml:"window_of,omitempty"`
	// Marked is, under the proven switch, the round the call's parser marked it
	// in (MockMismatchReport.Mark): the zero MissMark for a parser that marks
	// no round. Never written to a report: the agent reads it at a test's end.
	Marked MissMark `json:"-" yaml:"-"`
	// Differs mirrors MockMismatchReport.Differs: the names of the fields in
	// which the call differs from its closest recording, without values.
	Differs []string `json:"differs,omitempty" yaml:"differs,omitempty"`
	// SetRecorded is what keploy's replay found of the call's shape among
	// every recording of its test set, under the proven switch, for a call
	// outside every test (SetShapeRecordings): models.RecordedShape,
	// models.RecordedNone, or "" when it did not read the set or could not
	// tell. ShapeRecordings reads it where the match phase compared no
	// recording of the shape.
	SetRecorded string `json:"set_recorded,omitempty" yaml:"set_recorded,omitempty"`
	// FieldReasons mirrors MockMismatchReport.FieldReasons: of the fields
	// in Differs, those a replay refused for a reason of its own, and why,
	// without values.
	FieldReasons []FieldReason `json:"field_reasons,omitempty" yaml:"field_reasons,omitempty"`
	// NotOwned mirrors MockMismatchReport.NotOwned: the call is ClosestMock,
	// a recording the test does not own.
	NotOwned bool `json:"not_owned,omitempty" yaml:"not_owned,omitempty"`
	// Background mirrors MockMismatchReport.Background, under either switch:
	// the call is background work that counts against no test
	// (CountsAgainstTest), either matching one of the set's background
	// recordings (mappings.yaml worker: or startup:, BackgroundRule == "") or
	// classified by a declared keploy.yml mock.rules kind: background rule
	// (BackgroundRule names that rule ID). It is listed with the test's
	// misses, fails no test and no set, and holds back no noise learning.
	Background bool `json:"background,omitempty" yaml:"background,omitempty"`
	// BackgroundRule mirrors MockMismatchReport.BackgroundRule: the keploy.yml
	// mock.rules (kind: background) rule ID that classified this miss when no
	// recording answered it; "" when matched against a background recording
	// or not a background miss.
	BackgroundRule string `json:"background_rule,omitempty" yaml:"background_rule,omitempty"`
	// BackgroundBound mirrors MockMismatchReport.BackgroundBound: of a
	// background miss, each place at which it differs from its background
	// recording only by a value its own test bound before it, and where the
	// test bound it. Names only, never a value.
	BackgroundBound []BackgroundBinding `json:"background_bound,omitempty" yaml:"background_bound,omitempty"`
	// TrailsOf mirrors MockMismatchReport.TrailsOf: the test whose kept value
	// the call carries, whose clean-up it is. Charged to no test's window
	// (ChargedTo is empty, WindowOf names the window it landed in), it still
	// counts against the tests (CountsAgainstTest), so the run's receipt
	// lists it (Receipt.UnchargedMisses) and the run fails on it; judging
	// fails the trailed test. A test ID, never a value, so a sanitized call
	// keeps it.
	TrailsOf string `json:"trailsOf,omitempty" yaml:"trailsOf,omitempty"`
	// RecordedIn names, under the proven switch, the other test of the set
	// that owns the recording a NotOwned call is (ClosestMock): the call is
	// likely one that test recorded, such as a later exchange of a connection
	// it opened, whose handshake was recorded there.
	RecordedIn string `json:"recorded_in,omitempty" yaml:"recorded_in,omitempty"`
	// OrderDependent says, under the proven switch, a test of one of a
	// run's parallel test workers made the call RecordedIn's test recorded:
	// a call a worker makes once (a token fetch, a pooled connection's
	// handshake) lands in whichever of its tests it runs first, and the
	// workers take tests in another order each run, so the call is no one
	// test's. The test fails on it, named, as it fails on any miss: keploy
	// never answers it with the other test's recording.
	OrderDependent bool `json:"order_dependent,omitempty" yaml:"order_dependent,omitempty"`
	// Earlier mirrors MockMismatchReport.Earlier: for a call of the test's
	// own that changed, the latest recording another test made of the same
	// method and path, to the same destination, before the test's own.
	// EarlierIn names, under the proven switch, the other test of the set
	// that owns it (NameEarlierIn): a test whose skip can explain the
	// change.
	Earlier   string `json:"earlier,omitempty" yaml:"earlier,omitempty"`
	EarlierIn string `json:"earlier_in,omitempty" yaml:"earlier_in,omitempty"`
	// Reason is why the call missed, in judging's words (design v14 §5.3,
	// §7.3): MissRequestChanged, MissUnstableOrder or MissUnmockedCall, or
	// MissViewReplaced for a call whose view a test's begin or end, or another
	// view served between tests, replaced before keploy diagnosed its miss (its
	// next steps say which). Only record's full round, where the learn step
	// runs, gives one; empty everywhere else, and for a call of that round no
	// reason of judging's names: one keploy could not judge because its own
	// store could not read a recorded answer back, one a parser's pairing found
	// tied between recordings whose replies differ, or one call more than the
	// test recorded (Kind and Recorded say so).
	Reason string `json:"reason,omitempty" yaml:"reason,omitempty"`
	// Concurrent is, under the proven switch, what keploy knows of the call
	// when the test was recorded while other tests' requests were open
	// (Mapping.Groups): with whom, and which of them its recording was
	// attributed to or taken by. nil for a call of a test recorded alone.
	Concurrent *ConcurrentNote `json:"concurrent,omitempty" yaml:"concurrent,omitempty"`
	// Answer, under the proven switch, says the call WAS answered, and how;
	// "" for a miss. AnswerProvisional: record's full round answered it with
	// ClosestMock, a recording another test owns (a pairing),
	// which judging then moves to the set's background; RecordedIn stays
	// empty on an answer (the parser's store names no recording's test), and
	// judging reads ClosestMock's owner off mappings.yaml. Drift says it
	// drifted, Differs naming the leaves learned as noise.
	// AnswerByKind: a background write answered by its kind, unchecked;
	// Reused says the kind's recordings were used up.
	// AnswerBeforeUnmadeWrite: a read made before a write of its test the
	// replay had not made yet, answered with ClosestMock, recorded before
	// that write; NextSteps names the write. An answer never counts
	// against a test and never lands in a miss list.
	Answer    string `json:"answer,omitempty" yaml:"answer,omitempty"`
	Drift     bool   `json:"drift,omitempty" yaml:"drift,omitempty"`
	Reused    bool   `json:"reused,omitempty" yaml:"reused,omitempty"`
	WriteKind string `json:"write_kind,omitempty" yaml:"write_kind,omitempty"`
	// Source is the process that made the call (Origin's Comm and Exe; Clock
	// unused), which the proxy's sink fills from the connection's pid, for a
	// miss and an answer alike.
	Source *Origin `json:"source,omitempty" yaml:"source,omitempty"`
	// Repeat mirrors MockMismatchReport.Repeat: the call is identical to a
	// recording an earlier test of the set made (ClosestMock, or
	// RepeatNote.Mock for a NotOwned call, whose ClosestMock stays the
	// recording made elsewhere), which already answered that test's call at
	// this replay; the replay names that test (RepeatNote.Test). A call a
	// pairing answered (Answer) carries it by a NotOwned miss's rule. nil
	// otherwise.
	Repeat *RepeatNote `json:"repeat_of,omitempty" yaml:"repeat_of,omitempty"`
	// Whole is, on a miss keploy's agent kept as evidence keeps one for the
	// run's end read (Charged), the call and its next step whole, for
	// keploy's console and the misses file, which name each call whole; nil
	// on every other miss, which holds them whole in its own fields. A type
	// of its own: no YAML file holds it, and Sanitized, which makes every
	// miss a receipt or a test's evidence holds, never copies it.
	Whole *WholeCall `json:"whole,omitempty" yaml:"-"`
}

// WholeCall is a call no mock answered as keploy's console and the misses
// file name it (UnmatchedCall.Whole): its summary with its operation's label
// (UnmatchedCall.Named) and the matcher's next step, as the call made them,
// every path and value in them whole. Never written to a receipt or a log.
type WholeCall struct {
	Call     string `json:"call,omitempty"`
	NextStep string `json:"next_step,omitempty"`
}

// ConcurrentNote is what keploy knows of a call made by a test that was
// recorded while other tests' requests were open (UnmatchedCall.Concurrent):
// names of tests and mocks only, never a value.
type ConcurrentNote struct {
	// With are the other tests whose requests were open beside this test's
	// while the call's recordings were made, in window order; Unkept counts
	// those the recording did not keep (deleted, or lost).
	With   []string `json:"with,omitempty" yaml:"with,omitempty"`
	Unkept int      `json:"unkept,omitempty" yaml:"unkept,omitempty"`
	// AttributedTo is the test the recording closest to the call, one made
	// while this test's request and others' were open, is listed under by
	// time alone (the one whose request came first), when it is not this
	// test. WhyNot says why this replay did not share that recording with
	// this test.
	AttributedTo string `json:"attributed_to,omitempty" yaml:"attributed_to,omitempty"`
	// MayBe are, for a call with no closest recording, the other tests that
	// list a recording of the call's own kind (KindsOfProtocol) made while
	// their requests and this test's were open, which this replay did not
	// share with this test: the call's recording may be one of theirs.
	// WhyNot then says why they were not shared, when it is one reason for
	// all of them.
	MayBe []string `json:"may_be,omitempty" yaml:"may_be,omitempty"`
	// Claimant is the test that answered its call with the recording this
	// call pairs with, recorded once while both were open.
	Claimant string `json:"claimant,omitempty" yaml:"claimant,omitempty"`
	// Class names the recordings keploy cannot tell apart for this call
	// (Case ConcurrentCaseClass: they got different answers;
	// ConcurrentCaseIncomparable: each is closer to it in some place).
	Class []string `json:"class,omitempty" yaml:"class,omitempty"`
	// Case is what keploy record's full round could not settle of the call
	// (ConcurrentCase*), for a call it charged with MissConcurrentAmbiguous
	// or MissConcurrentConflict; "" on a call it merely notes.
	Case string `json:"case,omitempty" yaml:"case,omitempty"`
	// Places are the call's places that differ from the recording closest
	// to it (bind.$N, literal.N), for ConcurrentCaseNotOwn.
	Places []string `json:"places,omitempty" yaml:"places,omitempty"`
	// WhyNot says why keploy did not share the call's recordings between
	// the tests (ConcurrentNotShared*), when it did not; Kind is the kind
	// keploy shares none of yet (ConcurrentNotSharedKind), and Stated what
	// the recording states that keploy does not share
	// (ConcurrentNotSharedStates: noise, variables, volatile positions, a
	// redacted value).
	WhyNot string `json:"why_not,omitempty" yaml:"why_not,omitempty"`
	Kind   string `json:"kind,omitempty" yaml:"kind,omitempty"`
	Stated string `json:"stated,omitempty" yaml:"stated,omitempty"`
}

// What keploy record's full round could not settle of a call of a test
// recorded beside others (ConcurrentNote.Case).
const (
	// ConcurrentCaseClass: recordings of the call keploy cannot tell apart
	// got different answers.
	ConcurrentCaseClass = "class"
	// ConcurrentCaseIncomparable: the recordings closest to the call are
	// each closer to it in some place.
	ConcurrentCaseIncomparable = "incomparable"
	// ConcurrentCaseNotOwn: it differs (at Places) from the recording
	// closest to it (Class), which another of the tests open while it was
	// recorded may have made: keploy does not learn what changed against a
	// recording another test may own.
	ConcurrentCaseNotOwn = "not_own"
	// ConcurrentCaseRetry: its attempts were answered by different
	// recordings.
	ConcurrentCaseRetry = "retry"
	// ConcurrentCaseConflict: it and another test's call (Claimant) pair
	// with one recording.
	ConcurrentCaseConflict = "conflict"
	// ConcurrentCaseUnresolved: the test lists a recording keploy record's
	// full round could not give to one test (MockEntryUnresolvedAmbiguous).
	ConcurrentCaseUnresolved = "unresolved"
)

// Why keploy did not share a call's recordings between the tests recorded
// beside each other (ConcurrentNote.WhyNot).
const (
	// ConcurrentNotSharedKind: keploy shares no recording of the kind yet.
	ConcurrentNotSharedKind = "kind"
	// ConcurrentNotSharedStates: the recording states what keploy does not
	// share (ConcurrentNote.Stated).
	ConcurrentNotSharedStates = "states"
	// ConcurrentNotSharedStrict: only keploy record's full round shares
	// recordings; this replay serves each to the test that lists it.
	ConcurrentNotSharedStrict = "strict"
	// ConcurrentNotSharedUnkept: it was recorded while a test the recording
	// did not keep was open, and no kept test lists it.
	ConcurrentNotSharedUnkept = "unkept"
	// ConcurrentNotSharedCall: keploy shares recordings of the kind, not
	// this one (ConcurrentNote.Kind): for SQL, only queries it compares by
	// value.
	ConcurrentNotSharedCall = "call"
	// ConcurrentNotSharedAgent: keploy record's full round, with an agent
	// that does not share recordings between tests (another version).
	ConcurrentNotSharedAgent = "agent"
	// ConcurrentNotSharedUnproven: keploy record's full round shared it, could
	// not tell which of the tests made its call, and left it with the test
	// that lists it now, which it charged (MockEntry.Unresolved).
	ConcurrentNotSharedUnproven = "unproven"
)

// Clone is a copy of n that shares nothing with it; nil for nil.
func (n *ConcurrentNote) Clone() *ConcurrentNote {
	if n == nil {
		return nil
	}
	c := *n
	c.With = append([]string(nil), n.With...)
	c.MayBe = append([]string(nil), n.MayBe...)
	c.Class = append([]string(nil), n.Class...)
	c.Places = append([]string(nil), n.Places...)
	return &c
}

// The reasons a call of a test recorded beside other tests carries
// (UnmatchedCall.Reason) when keploy record's full round, which shares their
// recordings, cannot tell which of them made it.
const (
	// MissConcurrentAmbiguous: the call's recordings, made while several
	// tests' requests were open, cannot be told apart for it: they got
	// different answers, or the learn step found none of them closest, or
	// the one closest to it is one another of the tests may have made
	// (keploy learns nothing against such a recording), or retries were
	// answered by different recordings.
	MissConcurrentAmbiguous = "concurrent_ambiguous"
	// MissConcurrentConflict: the call pairs with a recording another test
	// that was open beside it already answered with: one of the two made a
	// call it did not record.
	MissConcurrentConflict = "concurrent_conflict"
)

// The answers an answered call reports (UnmatchedCall.Answer,
// MockMismatchReport.Answer, ReportAnswer): the first three under the proven
// switch, the last two with it off.
const (
	// AnswerProvisional: record's full round paired the call with a recording
	// another test owns and answered it with that recording.
	AnswerProvisional = "provisional"
	// AnswerByKind: a background write answered by its write kind, unchecked.
	AnswerByKind = "by_kind"
	// AnswerBeforeUnmadeWrite: a read the replay made before a write of its
	// test it had not made yet, that the test recorded only after that
	// write (an application's cached copy expired at replay where it was
	// fresh at record), answered with the newest recording of the same
	// request made before the write, consuming nothing. Nothing is learned
	// from it; the report names it (BeforeWriteLines).
	AnswerBeforeUnmadeWrite = "before_unmade_write"
	// AnswerOtherID: with the proven switch off, no recording had the call's
	// URL, and the call was answered with the recording of a URL that
	// differs from it only at path segments or query values that look like
	// ids (all digits, a uuid, long hex, a long token; a query's digit run
	// of 10 or more), each of one shape on both sides: the recording of
	// another call, GET /users/1 for GET /users/3, GET /orders?id=<uuid> for
	// GET /orders?id=<another uuid>. ClosestMock names the recording, Diff
	// names its call, and Differs the places (url.path.<i>,
	// url.query.<name>). Where OutgoingOptions.DisableAutoURLDynamic is set,
	// such a call is a miss instead.
	AnswerOtherID = "other_id"
	// AnswerClosestBody: with the proven switch off, the call was answered
	// with the recording whose request body is closest to the call's, of the
	// recordings of its method and path, none of whose bodies is the call's
	// outside its noise (keploy.yml's request-body noise and the noise the
	// record learned; JSON compared field by field): the recording of
	// another call. Where one recording of its method and path is left to
	// serve it, only a field one of the two bodies holds and the other
	// does not, outside that noise, makes it another call's; values alone
	// that differ keep it served as the call's own, with no report.
	// ClosestMock names the recording, Diff names its call,
	// and Differs the body fields the call differs from it at ("body.ts"),
	// or "body" for bodies with no fields to compare.
	AnswerClosestBody = "closest_body"
	// AnswerHeaderExcused: the call was answered with its own recording after
	// one or more outgoing request header or field differences ("header.<name>",
	// "path", "query.<name>", "body", or "body.<n>") were deterministically
	// excused by a registered excusal rule (names/rules only, never values).
	// ClosestMock names the recording, Differs names the excused fields,
	// FieldReasons gives each field's rule and reason, and Diff summarizes
	// the excusals.
	AnswerHeaderExcused = "header_excused"
	// AnswerHeaderAbsentTolerated: with the proven switch off and per-test
	// TolerateAbsentHeaderKeys enabled, strict SchemaMatch left zero survivors
	// and the call was answered by tolerating absent non-protected,
	// non-discriminator recorded header keys. ClosestMock names the recording
	// and Differs names "header.<key>" for each tolerated absent header key.
	AnswerHeaderAbsentTolerated = "header_absent_tolerated"
	// AnswerColdCacheOtherTest: a call during this test was answered from
	// another test's recording via the cold-cache read pool while an own
	// recording of the same kind and call shape stayed unused. Downstream
	// noise learners must not learn noise from this test, and Diff names both
	// the asked and recorded values.
	AnswerColdCacheOtherTest = "cold_cache_other_test"
)

// AnsweredAsAnother reports whether answer says the call was answered with
// the recording of another call (AnswerOtherID, AnswerClosestBody): served,
// so no miss, and no test's verdict reads it, but nothing shows the call's
// own answer was served.
func AnsweredAsAnother(answer string) bool {
	return answer == AnswerOtherID || answer == AnswerClosestBody
}

// The reasons a miss of record's full round carries (UnmatchedCall.Reason),
// as the learn step decides them (package matcher/learn).
const (
	// MissRequestChanged: a recorded call had the request's method,
	// destination and shape, but the request differs from it in a way the
	// learn step does not learn (a field added or removed, a type changed, a
	// value several recorded calls explain equally, a value that flows from an
	// earlier call when nothing can follow it).
	MissRequestChanged = "request_changed"
	// MissUnstableOrder: the closest recorded call holds an array the request
	// sent with the recorded elements in another order (the order rule).
	MissUnstableOrder = "unstable_order"
	// MissUnmockedCall: no recorded call has the request's method,
	// destination and shape.
	MissUnmockedCall = "unmocked_call"
)

// MissViewReplaced is the reason of a miss of record's full round whose view
// went before keploy diagnosed it (UnmatchedCall.Reason): keploy record's
// full round decided the call in one view, a test's or the pool's between
// tests (its learn step did, or the variable pass for a call a recording
// that declares variables fits), and a test's begin or end, or another view
// of the recordings served between tests, replaced that view first, so
// keploy compared it with no recording and names none. Its next steps say
// which test ended or began, or that another view was served. Judging
// counts it as a miss (an unmocked call), and nothing of it moves a
// recording.
const MissViewReplaced = "view_replaced"

// MockOutcome is the end of a mock replay as the agent saw it: the mocks it
// served and the outgoing calls that matched none of them -- what
// /consumedmocks and /mockerrors answer, in one document. A containerised
// agent writes it as it stops (pkg/platform/docker AgentOutcomeFile), for the
// one caller that cannot ask it over HTTP: a docker compose run, where the
// agent is stopped along with the app.
type MockOutcome struct {
	Consumed []MockState     `json:"consumed"`
	Missed   []UnmatchedCall `json:"missed"`
	// Windows are the per-test scopes the runner reported (with their
	// verdicts), which a CLI that can no longer reach the agent — under
	// compose it is stopped with the runner — reads from here instead. A
	// window is a few hundred bytes, so they share the account's read bound
	// with the served and missed calls comfortably up to suites of tens of
	// thousands of tests.
	Windows []ScopeWindow `json:"windows,omitempty"`
	// MissedUnread is why Missed may be missing calls, empty when it is
	// complete: the agent's read of the calls no mock answered was
	// incomplete (ErrUnmatchedCallsUnread, under the proven switch). Missed
	// holds what was read.
	MissedUnread string `json:"missed_unread,omitempty"`
	// LearnedElsewhere is what record's full round's learn step taught
	// recordings from calls made in other windows than theirs, for
	// learning only (the agent's /mock/learned-elsewhere): none of it is
	// consumption, so Consumed never holds it.
	LearnedElsewhere []MockState `json:"learned_elsewhere,omitempty"`
	// PIDMapRefusals are the inserts into the agent's PID maps the kernel
	// refused over its life, which under compose is the replay's: processes
	// its hooks could not track. nil when it cannot count them, which is
	// "unknown".
	PIDMapRefusals *PIDMapRefusals `json:"pidMapRefusals,omitempty"`
	// PIDMapRefusalsError is why hooks that count those refusals could not be
	// read as the agent stopped; "" when they were read, or when the hooks do
	// not count them at all. It is what tells the CLI "the count was lost"
	// (completeness unproven: --strict fails it) from "this agent never
	// counts" (an older agent, or hooks without PID maps), which a nil
	// PIDMapRefusals alone cannot.
	PIDMapRefusalsError string `json:"pidMapRefusalsError,omitempty"`
	// Settled says that, under the proven switch, the agent finished its end
	// of the run (its hooks' AfterTestRun) before it read this account, as
	// the CLI has it do where it can still reach the agent: an enterprise
	// agent then writes the row of each process of the run it saw off the
	// run's clock, the last test's among them. SettleError is why it could
	// not. A CLI under the switch reads an account without Settled (an agent
	// that failed it, or an older one) as a run the agent did not finish,
	// and does not judge it. Without the switch neither is set.
	Settled     bool   `json:"settled,omitempty"`
	SettleError string `json:"settleError,omitempty"`
	// ColdCacheNotices lists the deduplicated cold-cache READ fallback notices
	// recorded during the replay, written as the agent stops under docker
	// compose so the CLI summary can display them after the container exits.
	ColdCacheNotices []ColdCacheNotice `json:"coldCacheNotices,omitempty"`
}

// MockSummaryFromSpec builds a protocol-generic summary string from a mock's spec.
func MockSummaryFromSpec(mock *Mock) string {
	if d := mock.onDisk; d != nil {
		if d.longSummary {
			return d.display(mock, MockSummaryFromSpec, string(mock.Kind))
		}
		return d.summary
	}
	if mock.Spec.HTTPReq != nil {
		return string(mock.Spec.HTTPReq.Method) + " " + mock.Spec.HTTPReq.URL
	}
	if mock.Spec.DNSReq != nil {
		return "DNS " + mock.Spec.DNSReq.Name
	}
	if len(mock.Spec.MongoRequests) > 0 {
		if op := mock.Spec.Metadata["operation"]; op != "" {
			return "MongoDB " + op
		}
		// A recorder that does not persist the operation can still get a
		// named summary: the command name is the first field of an OP_MSG's
		// first section document, so derive it from the message the mock
		// already carries rather than requiring a stored duplicate of it.
		if op := mongoOperationFromRequest(&mock.Spec.MongoRequests[0]); op != "" {
			return "MongoDB " + op
		}
		return "MongoDB"
	}
	if len(mock.Spec.MySQLRequests) > 0 {
		if op := mock.Spec.Metadata["operation"]; op != "" {
			return "MySQL " + op
		}
		return "MySQL"
	}
	if len(mock.Spec.PostgresRequestsV2) > 0 {
		if op := mock.Spec.Metadata["operation"]; op != "" {
			return "PostgreSQL " + op
		}
		return "PostgreSQL"
	}
	if mock.Spec.GRPCReq != nil {
		if op := mock.Spec.Metadata["operation"]; op != "" {
			return "gRPC " + op
		}
		return "gRPC"
	}
	if op := mock.Spec.Metadata["operation"]; op != "" {
		return string(mock.Kind) + " " + op
	}
	return string(mock.Kind)
}

// mongoOperationFromRequest derives the operation a Mongo request names, the
// same token Spec.Metadata["operation"] carries when a recorder stores one. An
// OP_MSG names its command as the first non-$ field of its first section
// document, and a legacy OP_QUERY targeting .$cmd as the first non-$ field of
// its query. Returns "" when there is no message or nothing recognisable to
// read from it.
func mongoOperationFromRequest(req *MongoRequest) string {
	if req == nil || req.Message == nil {
		return ""
	}
	switch msg := req.Message.(type) {
	case *MongoOpMessage:
		if msg == nil || len(msg.Sections) == 0 {
			return ""
		}
		// Only inspect Sections[0] (the command document); Sections[1:] carry
		// document sequences of user payloads whose first field is data, not a command.
		return firstDocumentField(msg.Sections[0])
	case *MongoOpQuery:
		if msg == nil {
			return ""
		}
		// In legacy OP_QUERY, Query is a command document only when targeting
		// .$cmd (or when FullCollectionName is empty in legacy fixtures).
		if msg.FullCollectionName != "" && !strings.HasSuffix(msg.FullCollectionName, ".$cmd") {
			return ""
		}
		return firstDocumentField(msg.Query)
	}
	return ""
}

// firstDocumentField returns the first non-$ command field name of a document
// held as a string, accepting valid raw BSON and valid JSON objects. Both
// carry field order from the wire, which is what makes the first command field
// the operation name.
func firstDocumentField(doc string) string {
	if len(doc) >= 8 {
		size := binary.LittleEndian.Uint32([]byte(doc[:4]))
		if size <= math.MaxInt32 && uint64(len(doc)) == uint64(size) && doc[len(doc)-1] == 0 {
			raw := bson.Raw(doc)
			if err := raw.Validate(); err != nil {
				return ""
			}
			elems, err := raw.Elements()
			if err != nil {
				return ""
			}
			for _, elem := range elems {
				key, err := elem.KeyErr()
				if err != nil {
					return ""
				}
				if strings.HasPrefix(key, "$") {
					continue
				}
				if isValidMongoOpName(key) {
					return key
				}
				return ""
			}
			return ""
		}
	}

	trimmed := strings.TrimSpace(doc)
	if !strings.HasPrefix(trimmed, "{") || !utf8.ValidString(trimmed) || !json.Valid([]byte(trimmed)) {
		return ""
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return ""
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return ""
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return ""
		}
		name, ok := keyTok.(string)
		if !ok {
			return ""
		}
		if strings.HasPrefix(name, "$") {
			var discard json.RawMessage
			if err := dec.Decode(&discard); err != nil {
				return ""
			}
			continue
		}
		if isValidMongoOpName(name) {
			return name
		}
		return ""
	}
	return ""
}

func isValidMongoOpName(name string) bool {
	if name == "" || !utf8.ValidString(name) || strings.HasPrefix(name, "$") {
		return false
	}
	for _, r := range name {
		if r == unicode.ReplacementChar || unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func (tr *TestResult) GetKind() string {
	return string(tr.Kind)
}

type TestSetStatus string

// constants for testSet status
const (
	TestSetStatusRunning      TestSetStatus = "RUNNING"
	TestSetStatusFailed       TestSetStatus = "FAILED"
	TestSetStatusPassed       TestSetStatus = "PASSED"
	TestSetStatusAppHalted    TestSetStatus = "APP_HALTED"
	TestSetStatusUserAbort    TestSetStatus = "USER_ABORT"
	TestSetStatusFaultUserApp TestSetStatus = "APP_FAULT"
	TestSetStatusInternalErr  TestSetStatus = "INTERNAL_ERR"
	TestSetStatusFaultScript  TestSetStatus = "SCRIPT_FAULT"
	TestSetStatusIgnored      TestSetStatus = "IGNORED"
	TestSetStatusNoTestsToRun TestSetStatus = "NO_TESTS_TO_RUN"
)

// SetEnd is how keploy test ended one run of a test set (each attempt, when
// maxFlakyChecks or --must-pass runs it again): the status the run ended it
// with, and why, as the set's final report's FailureReason says, or the error
// that ended the set before such a report was written. A set can end neither PASSED nor FAILED
// with only passing results (the app halted after some tests passed, or
// keploy could not judge the set), and FAILED with none failing (a capture
// loss after its last test): its results alone do not say how it ended.
// OutsideOnly is the final report's TestReport.OutsideOnly: the calls the
// set's application made outside every test alone failed it.
type SetEnd struct {
	Status      TestSetStatus `json:"status" yaml:"status"`
	Why         string        `json:"why,omitempty" yaml:"why,omitempty"`
	OutsideOnly bool          `json:"outsideOnly,omitempty" yaml:"outside_only,omitempty"`
}

func StringToTestSetStatus(s string) (TestSetStatus, error) {
	switch s {
	case "RUNNING":
		return TestSetStatusRunning, nil
	case "FAILED":
		return TestSetStatusFailed, nil
	case "PASSED":
		return TestSetStatusPassed, nil
	case "APP_HALTED":
		return TestSetStatusAppHalted, nil
	case "USER_ABORT":
		return TestSetStatusUserAbort, nil
	case "APP_FAULT":
		return TestSetStatusFaultUserApp, nil
	case "INTERNAL_ERR":
		return TestSetStatusInternalErr, nil
	case "NO_TESTS_TO_RUN":
		return TestSetStatusNoTestsToRun, nil
	default:
		return "", errors.New("invalid TestSetStatus value")
	}
}

type RiskLevel string

const (
	None   RiskLevel = "NONE"
	Low    RiskLevel = "LOW"
	Medium RiskLevel = "MEDIUM"
	High   RiskLevel = "HIGH"
)

type FailureCategory string

const (
	SchemaUnchanged   FailureCategory = "SCHEMA_UNCHANGED"    // schema is identical
	SchemaAdded       FailureCategory = "SCHEMA_ADDED"        // only new fields added; backward compatible
	SchemaBroken      FailureCategory = "SCHEMA_BROKEN"       // removed/changed fields, type mismatch, or entirely different schema
	StatusCodeChanged FailureCategory = "STATUS_CODE_CHANGED" // status code changed
	HeaderChanged     FailureCategory = "HEADER_CHANGED"      // header changed
	InternalFailure   FailureCategory = "INTERNAL_FAILURE"    // internal error in the tool
	// AppConnectionError means the app produced NO response at all (connection
	// refused/reset/EOF/host unreachable) — a transport/availability failure, not
	// a content regression. The synthetic status_code=0 such a failure records
	// must not be read as a STATUS_CODE_CHANGED regression.
	AppConnectionError FailureCategory = "APP_CONNECTION_ERROR"
	// AppTimeout means the app did not answer within test.apiTimeout — a
	// timeout failure, not a content regression. The synthetic status_code=0
	// such a failure records must not be read as STATUS_CODE_CHANGED or
	// SCHEMA_BROKEN.
	AppTimeout FailureCategory = "APP_TIMEOUT"
	// DependencyMissing means a per-test dependency the recording says this
	// test exercised (a mapped, non-reusable-tier mock) went unconsumed during
	// replay — the app stopped making an outgoing call it used to make. Set by
	// the replayer's DepResult writer alongside the DepResult rows themselves
	// (keploy-consumer-design-v2.md §5, false-pass row 0). Attached only to
	// FAILED/OBSOLETE tests so a passing test never grows a failure label.
	DependencyMissing FailureCategory = "DEPENDENCY_MISSING"
	// CallUnmatched: a call the test made got no recorded answer (a miss),
	// which fails it under KEPLOY_PROVEN=1. The calls are in
	// FailureInfo.UnmatchedCalls.
	CallUnmatched FailureCategory = "UNMATCHED_CALL"
	// CaptureIncompleteCategory: keploy's agent could not capture every call
	// while this test or one before it in its test set ran, which fails it
	// under KEPLOY_PROVEN=1. The losses are in FailureInfo.CaptureIncomplete.
	CaptureIncompleteCategory FailureCategory = "CAPTURE_INCOMPLETE"
	// TemplateVariable means a template variable place of the expected
	// response was not satisfied by the answer (a {{capture ...}} that found
	// no value of its type, or a use that did not hold its key's value), or
	// that the test case was refused when its test set loaded, for a
	// placeholder it cannot run with, and never sent.
	// TestResult.TemplateFailures names each place and why.
	TemplateVariable FailureCategory = "TEMPLATE_VARIABLE"
	// TestSetRefused means keploy refused the test case's whole test set and
	// ran none of it: an interrupted keploy templatize left the set
	// half-written, or a replay hook refused one of the set's mocks (Keploy
	// Enterprise: a sealed value its key service did not open). The set's
	// failure reason, and the test case's refusal in
	// TestResult.TemplateFailures, say which files or which mock, and why.
	TestSetRefused FailureCategory = "TEST_SET_REFUSED"
	// TestCaseRefused means a replay hook (BeforeTestCaseRun) refused this
	// single test case before sending it (models.TestCaseRefusal), leaving
	// the rest of the test set to run. TestResult.TemplateFailures names the
	// test case and why.
	TestCaseRefused FailureCategory = "TEST_CASE_REFUSED"
	// TestCaseNotFound means the run selected the test case by name and its
	// test set holds none of that name: it failed unsent, and
	// FailureInfo.NotFound says which.
	TestCaseNotFound FailureCategory = "TEST_CASE_NOT_FOUND"
)

// RejectionReason classifies why a test case was marked unreplayable during autoreplay.
// Used by k8s-proxy to populate TestCaseFailureDetails.Reason for the platform API.
type RejectionReason string

const (
	RejectionObsolete              RejectionReason = "OBSOLETE"                // mock mapping mismatch — mocks changed between recordings
	RejectionHighRisk              RejectionReason = "HIGH_RISK_FAILURE"       // response structure changed (status code, schema, headers)
	RejectionLowRiskNoNoise        RejectionReason = "LOW_RISK_NO_NOISE"       // minor diffs that can't be auto-suppressed as noise
	RejectionWarmRecordingUnmocked RejectionReason = "WARM_RECORDING_UNMOCKED" // read-only first-use call unrecorded because recording pod started before recording began
)

// ReasonLoopbackOutsideRun is the reason the agent logs when keploy passes a
// call through to a listener owned by the run's own process tree (a self-call)
// instead of serving it from a mock — so the log shows that a self-call reached
// the real handler, not a recording; a broken self-handler fails the run rather
// than passing on a stale mock.
const ReasonLoopbackOutsideRun = "loopback_outside_run"

// NoiseFailureReason explains why automatic noise extraction failed for a LOW_RISK_NO_NOISE test case.
type NoiseFailureReason string

const (
	NoiseFailureNonJSONBody    NoiseFailureReason = "NON_JSON_BODY"         // body is not JSON, can't do field-level diff
	NoiseFailureJSONParseError NoiseFailureReason = "JSON_PARSE_ERROR"      // JSON parse failed on expected or actual body
	NoiseFailureNoDiffsFound   NoiseFailureReason = "NO_DIFFS_FOUND"        // no specific differing fields identified
	NoiseFailureRootLevel      NoiseFailureReason = "ROOT_LEVEL_CHANGE"     // entire response value changed at root level
	NoiseFailureEmptyHeaderKey NoiseFailureReason = "HEADER_ONLY_EMPTY_KEY" // header diff but field name is empty

	// The reasons below are refusals rather than failures: the difference was
	// identified precisely, and suppressing it would delete an assertion instead
	// of tolerating nondeterminism. The first five carry a matcher.NoiseSkipReason
	// through; the last two are the producer's own and have no matcher analogue.
	NoiseFailureStructuralChange  NoiseFailureReason = "STRUCTURAL_CHANGE"    // field appeared, vanished, or changed shape
	NoiseFailureArrayLengthChange NoiseFailureReason = "ARRAY_LENGTH_CHANGE"  // array grew or shrank; only a subtree-wide entry excuses it
	NoiseFailureUnrepresentable   NoiseFailureReason = "UNREPRESENTABLE_PATH" // a JSON key contains ".", so no path names it alone
	NoiseFailureOverBroadPath     NoiseFailureReason = "OVER_BROAD_PATH"      // the path would also silence a field that did not drift
	NoiseFailureOrderAmbiguous    NoiseFailureReason = "ORDER_AMBIGUOUS"      // ignoreOrdering: which array element drifted is unknowable
	NoiseFailureBodyDerivedHeader NoiseFailureReason = "BODY_DERIVED_HEADER"  // e.g. Content-Length; fix the body diff instead
	NoiseFailureTooManyDiffs      NoiseFailureReason = "TOO_MANY_DIFFS"       // a broken endpoint, not a noisy one
	// NoiseFailurePatternTooNarrow — the field already carries a noise entry, but
	// a regex-guarded one whose pattern does not describe the replayed value.
	// Only the author of that pattern can say whether the new value belongs in
	// it, so auto-noise reports it rather than quietly widening the assertion
	// someone deliberately narrowed.
	NoiseFailurePatternTooNarrow NoiseFailureReason = "PATTERN_TOO_NARROW"
	// NoiseFailureUnresolved — the derived entries do not make the matcher accept
	// the response. It is the backstop: the matcher is asked directly rather than
	// modelled, so a difference can never be reported as handled when the next
	// replay would fail on it again.
	NoiseFailureUnresolved NoiseFailureReason = "UNRESOLVED"
	// NoiseFailureUnstableOrder — an array came back in another order (the order
	// rule, matcher.ArrayReordered), and carries matcher.NoiseSkipUnstableOrder
	// through. A refusal: noise on the array's fields would only hide the
	// reorder, so the case stays failed and is judged as unstable order.
	NoiseFailureUnstableOrder NoiseFailureReason = "UNSTABLE_ORDER"
)

// FailureAssessment contains JSON structural analysis of response body differences.
// Populated by the matcher's classifyJSONDifferences function.
type FailureAssessment struct {
	Category      []FailureCategory `json:"category,omitempty" yaml:"category,omitempty"`
	Risk          RiskLevel         `json:"risk,omitempty" yaml:"risk,omitempty"`
	AddedFields   []string          `json:"added_fields,omitempty" yaml:"added_fields,omitempty"`
	RemovedFields []string          `json:"removed_fields,omitempty" yaml:"removed_fields,omitempty"`
	TypeChanges   []string          `json:"type_changes,omitempty" yaml:"type_changes,omitempty"`
	ValueChanges  []string          `json:"value_changes,omitempty" yaml:"value_changes,omitempty"`
	Reasons       []string          `json:"reasons,omitempty" yaml:"reasons,omitempty"`
}

type Result struct {
	StatusCode     IntResult      `json:"status_code" bson:"status_code" yaml:"status_code"`
	FailureInfo    FailureInfo    `json:"-" yaml:"-"`
	HeadersResult  []HeaderResult `json:"headers_result" bson:"headers_result" yaml:"headers_result"`
	BodyResult     []BodyResult   `json:"body_result" bson:"body_result" yaml:"body_result"`
	BodySizeResult IntResult      `json:"body_size_result,omitzero" bson:"body_size_result,omitempty" yaml:"body_size_result,omitempty"` // used when body was skipped (>1MB); zero otherwise (a gRPC result too) and then left out (IntResult.IsZero)
	// EnvNoise lists response fields whose differences were explained strictly
	// by admission-rewritten environment variables during auto-replay (names
	// only, never values). Empty outside auto-replay or when no env rewrite hit.
	EnvNoise []EnvNoiseHit `json:"env_noise,omitempty" bson:"env_noise,omitempty" yaml:"env_noise,omitempty"`
	// GrpcDecode says how a gRPC test's bodies are shown: which schema
	// decoded each side, or why a side is shown as recorded. Display only:
	// the verdict is always the field-number comparison. Nil for HTTP and for
	// a run given no protos at all.
	GrpcDecode *GrpcDecodeInfo `json:"grpc_decode,omitempty" bson:"grpc_decode,omitempty" yaml:"grpc_decode,omitempty"`
	// ProtobufText is an HTTP test's protobuf bodies as text: their bytes are
	// not UTF-8, so a report sent as JSON cannot show them. Display only. Nil
	// when no body has a text.
	ProtobufText *ProtobufText `json:"protobuf_text,omitempty" bson:"protobuf_text,omitempty" yaml:"protobuf_text,omitempty"`
	// DepResult carries per-test DEPENDENCY assertions: ONE ROW PER OUTGOING
	// DEPENDENCY THAT WENT MISSING — a call the recording says this test
	// exercised that was NOT observed during the test's window
	// (Meta[i].Normal == false). Written by the replayer's standard
	// (non-streaming) per-test result block for every test — passed, failed or
	// obsolete — from the existing expected-vs-consumed mock bookkeeping.
	//
	// EMPTY IS NOT "NOT CHECKED": it means nothing went missing OR the
	// assertion never ran, and the two are told apart by DepsChecked below,
	// never by len(DepResult). Read it through Result.DependenciesChecked().
	//
	// SCOPE, so an absent row is not misread as coverage: only mocks recorded
	// as PER-TEST tier are asserted. Session/connection-tier mocks and DNS are
	// excluded, and an untagged HTTP / HTTP2 / Postgres / MySQL / Generic mock
	// is classified session-tier by Mock.DeriveLifetime — so an ordinary
	// recorded outgoing call is NOT necessarily covered, and a recording whose
	// mocks carry no tier tag produces no rows and DepsChecked=false for every
	// test.
	//
	// The dependencies that WERE exercised are NOT persisted here, in any
	// mode: they collapse into the DepsConsumed count. Measured through
	// reportdb.InsertReport, one row per consumed dependency costs ~190 bytes
	// of YAML each, and a Postgres-chatty suite consumes 50-200 mocks per
	// test — 3-11 MB per test-set report of `consumed/consumed` boilerplate no
	// consumer reads. The identities are already persisted by
	// TestResult.MatchedCalls.
	//
	// COMPATIBILITY: statuses, exit codes and every other field are unchanged
	// when nothing is missing and --assert-dependencies is off, and a test
	// that loses nothing serializes `dep_result: []` exactly as it did before
	// this field had a writer — the only added bytes are the two scalars
	// below.
	//
	// Deliberately carries NO omitempty — every report written before this
	// field had a writer already serializes `dep_result: []`, and adding
	// omitempty would change every existing report on disk.
	//
	// See keploy-consumer-design-v2.md §2 and §7 slice 4.
	DepResult []DepResult `json:"dep_result" bson:"dep_result" yaml:"dep_result"`

	// DepsChecked is the persisted proof that the per-test dependency
	// assertion RAN for this test, over AT LEAST ONE ELIGIBLE DEPENDENCY. It
	// is the ONE BIT that makes `dep_result: []` unambiguous: without it a
	// test that lost nothing and a test whose assertion never executed (a
	// --base-path / remote-agent run, --disable-mapping, a test set with no
	// usable mappings.yaml, a failed per-test consumed-mock fetch, the
	// deferred streaming path, a test the mapping records no dependency for, a
	// test whose every mapped dependency was ineligible, or any report written
	// before this field had a writer) are byte-identical on disk — and a
	// consumer applying the documented "any(matched == false)" rule reports
	// "no dependency regressions" for a run in which the question was never
	// asked.
	//
	// ELIGIBLE means recorded as PER-TEST tier. Session/connection-tier mocks
	// are excluded from the assertion (shared across every test, so not
	// attributable to one test's window) and so is DNS. Because
	// Mock.DeriveLifetime classifies an untagged HTTP / HTTP2 / Postgres /
	// MySQL / Generic mock as session-tier, a recording whose mocks carry no
	// per-test tier tag has nothing eligible and this bit is false for every
	// one of its tests — which is the honest answer, not a clean one.
	//
	// omitempty on purpose: false is the pre-slice-4 value, so an unchecked
	// test and every report already on disk serialize exactly as before. A
	// checked test costs one short key instead of the ~224-byte aggregate
	// DepResult row an earlier revision of this slice wrote for the same bit.
	//
	// Read it through Result.DependenciesChecked().
	DepsChecked bool `json:"deps_checked,omitempty" bson:"deps_checked,omitempty" yaml:"deps_checked,omitempty"`

	// DepsConsumed is how many recorded per-test dependencies WERE observed
	// during this test's window. Meaningful only when DepsChecked is true;
	// omitempty keeps it off the wire for an unchecked test and for a checked
	// test that consumed nothing.
	//
	// It replaces the per-dependency matched rows (see DepResult above): the
	// magnitude is what a report consumer uses — "12 of 12 exercised" versus
	// "0 of 12" is the difference between a healthy test and an app that never
	// reached its database — while the identities live in
	// TestResult.MatchedCalls.
	DepsConsumed int `json:"deps_consumed,omitempty" bson:"deps_consumed,omitempty" yaml:"deps_consumed,omitempty"`

	TrailerResult []HeaderResult `json:"trailer_result,omitempty" bson:"trailer_result,omitempty" yaml:"trailer_result,omitempty"`
}

type DepResult struct {
	Name string          `json:"name" bson:"name" yaml:"name"`
	Type string          `json:"type" bson:"type" yaml:"type"`
	Meta []DepMetaResult `json:"meta" bson:"meta" yaml:"meta"`
}

type DepMetaResult struct {
	Normal   bool   `json:"normal" bson:"normal" yaml:"normal"`
	Key      string `json:"key" bson:"key" yaml:"key"`
	Expected string `json:"expected" bson:"expected" yaml:"expected"`
	Actual   string `json:"actual" bson:"actual" yaml:"actual"`
}

// IntResult is one integer the comparison compared: a status, a body's size.
type IntResult struct {
	Normal   bool `json:"normal" bson:"normal" yaml:"normal"`
	Expected int  `json:"expected" bson:"expected" yaml:"expected"`
	Actual   int  `json:"actual" bson:"actual" yaml:"actual"`
	// ExpectedText is what the test's failed status assertions asked for
	// ("201", "one of 200, 201", "4xx", an unreadable value; several joined by
	// "; "): a report shows it as the expected status. Expected is always the
	// recorded status, which readers take it for.
	ExpectedText string `json:"expected_text,omitempty" bson:"expected_text,omitempty" yaml:"expected_text,omitempty"`
}

// IsZero reports whether r holds nothing: no comparison was made. A field
// tagged omitzero (JSON) or omitempty (BSON, YAML) is then left out.
func (r IntResult) IsZero() bool { return r == IntResult{} }

type HeaderResult struct {
	Normal   bool   `json:"normal" bson:"normal" yaml:"normal"`
	Expected Header `json:"expected" bson:"expected" yaml:"expected"`
	Actual   Header `json:"actual" bson:"actual" yaml:"actual"`
}

type Header struct {
	Key   string   `json:"key" bson:"key" yaml:"key"`
	Value []string `json:"value" bson:"value" yaml:"value"`
}

type BodyResult struct {
	Normal   bool     `json:"normal" bson:"normal" yaml:"normal"`
	Type     BodyType `json:"type" bson:"type" yaml:"type"`
	Expected string   `json:"expected" bson:"expected" yaml:"expected"`
	Actual   string   `json:"actual" bson:"actual" yaml:"actual"`
	// FieldDiff is which fields of an HTTP protobuf body differ from the
	// recording. Normal stays the verdict: with test.compareAll off, a body
	// that differs is Normal and has a FieldDiff. Nil when none differs.
	FieldDiff *FieldDiff `json:"field_diff,omitempty" bson:"field_diff,omitempty" yaml:"field_diff,omitempty"`
	// NotCompared marks a row that is not a comparison of the bodies: a
	// gRPC test case's assertions replaced the comparison, and this row is
	// their verdict. A learner of noise learns nothing from it. In-process
	// only.
	NotCompared bool `json:"-" bson:"-" yaml:"-"`
	// NoiseGuards are the body fields of a gRPC message that noise entries
	// with value patterns held to those values when it was compared, by
	// field-number path ("8", "5.9"), each with its entry as written
	// ("body.5.9", "body.created_at.seconds"): an entry by field number, or
	// by field name read with the schema, translated or not. A value the
	// pattern does not allow is still compared. A learner must not answer a
	// difference at, inside or around one with an entry of its own, which
	// would overrule the pattern its author wrote. In-process only.
	NoiseGuards map[string]NoiseGuard `json:"-" bson:"-" yaml:"-"`
	// UnplacedNoise are the test case's own body noise entries (as written)
	// that name a field by its field name with value patterns, when the
	// message was compared with no schema to place them: which field each
	// holds is not known, so a learner learns no field of the message by
	// number (one may be theirs). The run's and the test set's are left out:
	// written for every test, HTTP ones too, they may name no field of this
	// message at all. In-process only.
	UnplacedNoise []string `json:"-" bson:"-" yaml:"-"`
}

// ProtobufText is an HTTP test's protobuf bodies written by field number
// (protoscope: `1: {"cart-42"}`), as a gRPC message is. A body that has none is
// "": it is no protobuf message, is too large, or lost bytes when recorded. It
// holds the bodies' values, so it is masked and cut wherever they are.
type ProtobufText struct {
	Request  string `json:"request,omitempty" bson:"request,omitempty" yaml:"request,omitempty"`
	Expected string `json:"expected,omitempty" bson:"expected,omitempty" yaml:"expected,omitempty"`
	Actual   string `json:"actual,omitempty" bson:"actual,omitempty" yaml:"actual,omitempty"`
}

// Map is t with f applied to each of its texts, nil for nil.
func (t *ProtobufText) Map(f func(string) string) *ProtobufText {
	if t == nil {
		return nil
	}
	return &ProtobufText{Request: f(t.Request), Expected: f(t.Expected), Actual: f(t.Actual)}
}

// WithProtobufText is r as a report shows it, each protobuf body that has a
// text by that text. r itself is not changed.
func (r TestResult) WithProtobufText() TestResult {
	t := r.Result.ProtobufText
	if t == nil {
		return r
	}
	if t.Request != "" {
		r.Req.Body, r.Req.BodyRaw, r.Req.BodyUndecoded = t.Request, nil, false
	}
	if t.Actual != "" {
		r.Res.Body, r.Res.BodyRaw, r.Res.BodyUndecoded = t.Actual, nil, false
	}
	if len(r.Result.BodyResult) > 0 {
		r.Result.BodyResult = slices.Clone(r.Result.BodyResult)
		row := &r.Result.BodyResult[0]
		row.Expected, row.Actual = cmp.Or(t.Expected, row.Expected), cmp.Or(t.Actual, row.Actual)
	}
	return r
}

// FieldDiff names the fields of a protobuf body that differ from the
// recording, by field-number path ("5.9"). It holds no value: a report keeps
// it where values are masked.
type FieldDiff struct {
	Changed     []string `json:"changed,omitempty" bson:"changed,omitempty" yaml:"changed,omitempty"`
	Added       []string `json:"added,omitempty" bson:"added,omitempty" yaml:"added,omitempty"`
	Removed     []string `json:"removed,omitempty" bson:"removed,omitempty" yaml:"removed,omitempty"`
	TypeChanged []string `json:"type_changed,omitempty" bson:"type_changed,omitempty" yaml:"type_changed,omitempty"`
	// Learnable are the paths a body noise entry may name to excuse a value
	// that changes on every run.
	Learnable []string `json:"learnable,omitempty" bson:"learnable,omitempty" yaml:"learnable,omitempty"`
	// Reordered: only the order of a repeated field's elements differs.
	Reordered bool `json:"reordered,omitempty" bson:"reordered,omitempty" yaml:"reordered,omitempty"`
	// RecordingDamaged: the recorded body lost bytes when it was recorded, so
	// the answer was not compared with it. Recording again fixes it.
	RecordingDamaged bool `json:"recording_damaged,omitempty" bson:"recording_damaged,omitempty" yaml:"recording_damaged,omitempty"`
}

// FieldDiff is the protobuf difference the response was not failed on, nil for
// none.
func (r Result) FieldDiff() *FieldDiff {
	for _, b := range r.BodyResult {
		if b.Normal && b.FieldDiff != nil {
			return b.FieldDiff
		}
	}
	return nil
}

// String says the difference in a line, field numbers only.
func (d *FieldDiff) String() string {
	if d.RecordingDamaged {
		return "the recorded body lost bytes when it was recorded, so it was not compared; record again"
	}
	var parts []string
	for _, p := range []struct {
		fields []string
		what   string
	}{{d.Changed, "changed"}, {d.Added, "added"}, {d.Removed, "removed"}, {d.TypeChanged, "of another type"}} {
		if len(p.fields) > 0 {
			parts = append(parts, "field "+strings.Join(p.fields, ", ")+" "+p.what)
		}
	}
	if d.Reordered {
		parts = append(parts, "a repeated field's elements in another order")
	}
	if len(parts) == 0 {
		return "differs"
	}
	return strings.Join(parts, "; ")
}

// NoiseGuard is a noise entry with value patterns that holds a body field
// (BodyResult.NoiseGuards).
type NoiseGuard struct {
	// Entry is the entry as its author wrote it.
	Entry string
	// Unapplied says the replay could not apply its patterns to the field
	// (a pattern written by field name for a field whose recorded value no
	// pattern reads: an enum, a message, bytes, a bool, a sint, a float or
	// a fixed-width field), so the entry holds it to no value.
	Unapplied bool
}

type TestStatus string

// constants for test status
const (
	TestStatusPending  TestStatus = "PENDING"
	TestStatusRunning  TestStatus = "RUNNING"
	TestStatusFailed   TestStatus = "FAILED"
	TestStatusPassed   TestStatus = "PASSED"
	TestStatusIgnored  TestStatus = "IGNORED"
	TestStatusObsolete TestStatus = "OBSOLETE"
)

type (
	Noise        map[string][]string
	GlobalNoise  map[string]map[string][]string
	TestsetNoise map[string]map[string]map[string][]string
)

// TeachingWindow is a window in which a call taught a recording of another
// window, for learning only (MockState.TaughtIn). Test is the test whose
// window it was (the one open when the call came), "" between tests. At is
// when the last such call of that window taught the recording: its learn
// step, just after the call came. A window is named once per recording.
type TeachingWindow struct {
	Test string    `json:"test,omitempty" yaml:"test,omitempty"`
	At   time.Time `json:"at" yaml:"at"`
}

// GrpcDecodeInfo describes the decoded view of a gRPC test's bodies.
type GrpcDecodeInfo struct {
	// Expected and Actual name the schema each side was decoded with:
	// "release:<image ref>" (uploaded for that release), "main" (the app's
	// own proto, main's, read in place of a release with none: the new side
	// only; the recorded side is read with its release's own or none),
	// "local" (the run's --proto-dir), or "" when that side is shown as
	// recorded.
	Expected string `json:"expected,omitempty" bson:"expected,omitempty" yaml:"expected,omitempty"`
	Actual   string `json:"actual,omitempty" bson:"actual,omitempty" yaml:"actual,omitempty"`
	// ExpectedJSON and ActualJSON are one message of each side with field
	// names: the first differing one, else (a passed test, one that failed on
	// its status, headers or message count, or one whose assertions replaced
	// the comparison) the first. MessageIndex says which message of a stream.
	// Display only; BodyResult keeps the recorded protoscope the verdict read.
	ExpectedJSON string `json:"expected_json,omitempty" bson:"expected_json,omitempty" yaml:"expected_json,omitempty"`
	ActualJSON   string `json:"actual_json,omitempty" bson:"actual_json,omitempty" yaml:"actual_json,omitempty"`
	MessageIndex int    `json:"message_index,omitempty" bson:"message_index,omitempty" yaml:"message_index,omitempty"`
	// Request names the schema the call's first message was decoded with:
	// the recorded release's, as Expected, since the replay sends the
	// recorded request. RequestJSON is that message with field names. Set
	// whenever that schema reads it into at most 64 KiB, whether or not the
	// response sides could be read, so a report shows the call as this run
	// read it and never decodes it again later with whatever proto is
	// uploaded then. Display only.
	Request     string `json:"request,omitempty" bson:"request,omitempty" yaml:"request,omitempty"`
	RequestJSON string `json:"request_json,omitempty" bson:"request_json,omitempty" yaml:"request_json,omitempty"`
	// RequestNote says why the request is not in RequestJSON though the
	// recorded release's schema was read: it does not define the method, the
	// request is recorded or decoded past what a report keeps, or it did not
	// decode. "" when it is there, or when there was no schema (Note says
	// why). Display only.
	RequestNote string `json:"request_note,omitempty" bson:"request_note,omitempty" yaml:"request_note,omitempty"`
	// FieldNumbers names the test's noise keys written by field number
	// (TestResult.Noise, "body.2.1"): each prefix's dotted path of names
	// ("items.sku") mapped to its path of field numbers ("2.1"), read from
	// the recorded side's schema alone, never from the messages, and bounded
	// (protoschema.FieldNamesOf). How a report names such a key. Display only.
	FieldNumbers map[string]string `json:"field_numbers,omitempty" bson:"field_numbers,omitempty" yaml:"field_numbers,omitempty"`
	// ExpectedUnknownFields and ActualUnknownFields count the fields each
	// side carries that its schema does not define (shown as "#<number>").
	ExpectedUnknownFields int `json:"expected_unknown_fields,omitempty" bson:"expected_unknown_fields,omitempty" yaml:"expected_unknown_fields,omitempty"`
	ActualUnknownFields   int `json:"actual_unknown_fields,omitempty" bson:"actual_unknown_fields,omitempty" yaml:"actual_unknown_fields,omitempty"`
	// Note says why the bodies are not decoded, or what to look at: a schema
	// not uploaded for the recorded release, a method no schema defines, or
	// a difference only in encoding.
	Note string `json:"note,omitempty" bson:"note,omitempty" yaml:"note,omitempty"`
	// OpaqueFields are the field-name paths (ExpectedJSON's keys, with no list
	// indices) of fields a noise path can name whole but not step past: maps,
	// whose JSON keys are entry keys, and google.protobuf.Struct, Value,
	// ListValue and Any, whose JSON is not their fields. OpaqueFieldsComplete
	// says the list covers every field of the message; a recursive or very
	// large schema's may not, and a learner then cannot tell a path it may
	// learn. In-process only, for a noise learner reading the decoded diff;
	// never stored or sent.
	OpaqueFields         []string `json:"-" bson:"-" yaml:"-"`
	OpaqueFieldsComplete bool     `json:"-" bson:"-" yaml:"-"`
	// OpaqueFieldNumbers are OpaqueFields by field-number path ("4",
	// "2.3"), for a learner of noise by field number. In-process only.
	OpaqueFieldNumbers []string `json:"-" bson:"-" yaml:"-"`
	// FieldShapes are the recorded schema's fields by field-number path, so
	// a learner of noise by field number reads what the protoscope alone
	// cannot tell: a string that parsed as a message, a default left out.
	// Set with OpaqueFieldNumbers; in-process only.
	FieldShapes map[string]GrpcFieldShape `json:"-" bson:"-" yaml:"-"`
}

// GrpcFieldShape is what a schema says one field is.
type GrpcFieldShape struct {
	// Kind is GrpcFieldMessage, GrpcFieldString, GrpcFieldBytes or
	// GrpcFieldScalar.
	Kind string
	// ImplicitPresence: a singular scalar, string or bytes field with no
	// presence of its own (proto3's default), left out of the wire exactly
	// when it holds its default.
	ImplicitPresence bool
	// Repeated: a repeated field. A repeated scalar may be sent packed, as
	// one length-delimited field of its elements, each Width bytes long
	// (4 or 8 for a fixed-width scalar; 0 for a varint).
	Repeated bool
	Width    int
	// Bool: a bool, whose every varint but 0 is true. Varint32: a 32-bit
	// varint (int32, uint32, sint32, an enum), read from its varint's low 32
	// bits.
	Bool     bool
	Varint32 bool
}

// The kinds of GrpcFieldShape.
const (
	GrpcFieldMessage = "message"
	GrpcFieldString  = "string"
	GrpcFieldBytes   = "bytes"
	GrpcFieldScalar  = "scalar"
)
