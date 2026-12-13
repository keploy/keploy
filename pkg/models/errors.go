package models

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

type AppError struct {
	AppErrorType AppErrorType
	Err          error
	AppLogs      string
	// ExitCode is the wrapped application/test-runner's process exit code
	// when it is known (a Runtime exit carrying an *exec.ExitError). It is
	// -1 when no exit code is available (the command never started, was
	// killed by a signal, or exited cleanly with code 0 via ErrAppStopped).
	// The mock record/replay flows propagate this as keploy's own exit code
	// so a wrapped `pytest`/`go test` failure fails the keploy process too.
	ExitCode int
	// StopKilled, under the proven switch, says why keploy had to kill the
	// application it stopped at its test set's end (ErrAppStoppedForSetEnd),
	// or at a recording's end (P101-b-k): it had not exited when the stop's
	// grace ran out. "" when it exited within it, or when the stop was
	// another's.
	StopKilled string
	// LeftRunning, under the proven switch, says what of the application's
	// daemons its stop may have left running, with their pids where it has
	// them: one keploy cannot see (not dumpable, or another user's), which it
	// does not stop; one the kernel holds after its kill, this stop's or an
	// earlier one's; a process a daemon started on its way out; every daemon,
	// where keploy could not tell its own processes from them, or where its
	// children kept changing over every read of them; and whatever there is,
	// where keploy was asked to adopt the application's daemons and could
	// not. The application is then not known to have ended: what it lost runs
	// on with it. "" only where keploy knows its stop left nothing.
	LeftRunning string
}

// ErrAppStoppedForSetEnd is the cause keploy cancels an application's run
// with when, under the proven switch, it stops the app at its test set's end
// to read what the app did after the set's last test once it has exited
// (P101-b). The app's runner stops it as its teardown does, and says in
// AppError.StopKilled whether that had to kill it.
var ErrAppStoppedForSetEnd = errors.New("keploy stopped the application at its test set's end")

// ErrAppExitedOnItsOwn is what keploy's stop of an application it watches
// (a docker compose app, under the proven switch: P101-c) answers when the
// app had exited on its own before keploy asked it to stop: a halt, not a
// stop. Its set is APP_HALTED, as compose's abort on the app's exit made it.
var ErrAppExitedOnItsOwn = errors.New("the application exited on its own before keploy stopped it")

type AppErrorType string

func (e AppError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %v", e.AppErrorType, e.Err)
	}
	return string(e.AppErrorType)
}

// AppErrorType is a type of error that can be returned by the application
const (
	ErrCommandError   AppErrorType = "exited due to command error"
	ErrUnExpected     AppErrorType = "an unexpected error occurred"
	ErrInternal       AppErrorType = "an internal error occurred"
	ErrAppStopped     AppErrorType = "app stopped"
	ErrCtxCanceled    AppErrorType = "context canceled"
	ErrTestBinStopped AppErrorType = "test binary stopped"
)

// MockFieldDiffKind classifies a single field-level divergence between a live
// outgoing request and the closest recorded mock.
type MockFieldDiffKind string

const (
	DiffKindValueChanged  MockFieldDiffKind = "value_changed"   // same field, different value
	DiffKindTypeChanged   MockFieldDiffKind = "type_changed"    // same field, different JSON type
	DiffKindMissingInLive MockFieldDiffKind = "missing_in_live" // recorded mock has it, live request doesn't
	DiffKindMissingInMock MockFieldDiffKind = "missing_in_mock" // live request has it, recorded mock doesn't
	// DiffKindVariable: a place that holds a test variable holds another value
	// than the variable's this run (Expected: the variable's value; Actual: the
	// live value).
	DiffKindVariable MockFieldDiffKind = "variable"
)

// MockFieldDiff is one field-level difference between the live request and the
// closest candidate mock. Path uses the same vocabulary as the noise
// configuration (pkg/matcher): "body.<dotted.json.path>", "header.<name>",
// "query.<name>", plus the pseudo-fields "method" and "path". This shared
// grammar is deliberate: a user can copy Path straight into
// test.globalNoise / spec.assertions.noise.
type MockFieldDiff struct {
	Path     string            `json:"path" yaml:"path"`
	Kind     MockFieldDiffKind `json:"kind,omitempty" yaml:"kind,omitempty"`
	Expected string            `json:"expected,omitempty" yaml:"expected,omitempty"` // recorded (mock) value
	Actual   string            `json:"actual,omitempty" yaml:"actual,omitempty"`     // live request value
}

// Match-cascade phases recorded on MockMismatchReport.MatchPhase. They tell
// the user how far the matcher got before giving up, which determines the
// right remediation (re-record vs add noise vs fix candidate selection).
const (
	MatchPhaseNoMocks    = "no_mocks"             // no mocks were available to compare for this protocol: the pool is empty, or none survived filtering
	MatchPhaseSchema     = "no_schema_candidates" // nothing matched method/path/header-keys/query-keys (and, under the proven switch, the host)
	MatchPhaseBody       = "body_mismatch"        // schema candidates existed, request body ruled them all out
	MatchPhaseStrict     = "strict_noise_reject"  // candidates rejected by strict req-body-noise enforcement
	MatchPhaseExhausted  = "no_match"             // full cascade ran and nothing matched
	MatchPhaseProtoError = "protocol_error"       // matching aborted on a protocol/decode error
	// MatchPhaseVariable: a recorded call fit this one except that a test
	// variable it carries does not hold (proven switch): the call sent another
	// value than the one the variable was bound to this run, used it before
	// the call that binds it, or the mock declares a place keploy cannot follow.
	MatchPhaseVariable = "variable_mismatch"
	// MatchPhaseNoRequest: the client sent nothing. It waited for its server
	// to speak first, nothing answered it, and it closed the connection: no
	// call was made, so the miss is reported for its next step and fails no
	// test by itself (a dependency's TCP health check closes the same way).
	MatchPhaseNoRequest = "no_request"
)

// CountsAgainstTest reports whether a miss is evidence against the test it was
// made in: every miss but a DNS lookup's (the proxy answers an unrecorded name
// itself), a connection whose client sent nothing (MatchPhaseNoRequest: no
// call was made, and a dependency's TCP health check closes the same way), and
// a background miss (Background: the same request as one of the set's
// background recordings, which the application's background work makes, not
// a test). An answered call (Answer, under the proven switch) is no miss, and
// counts against nothing. Every verdict, count and evidence line that judges
// misses reads this, under either switch, and so does the set's: a background
// miss made before the set's first test fails no set either.
func (c UnmatchedCall) CountsAgainstTest() bool {
	return c.Answer == "" && !c.Background && !strings.EqualFold(c.Protocol, "DNS") && c.MatchPhase != MatchPhaseNoRequest
}

// CountsAgainstTest is UnmatchedCall.CountsAgainstTest for the report a miss
// is made from, for the places that hold the report and not the call.
func (r *MockMismatchReport) CountsAgainstTest() bool {
	return UnmatchedCall{Protocol: r.Protocol, MatchPhase: r.MatchPhase, Answer: r.Answer, Background: r.Background}.CountsAgainstTest()
}

// Destination-scope verdicts recorded on MockMismatchReport.DestinationScope.
// They answer a question the match cascade cannot: did any of the mocks this
// miss was actually compared against target the same upstream as the live
// call? A "no" is the signature of a call that was never in scope for the
// compared set — in Kubernetes typically a sibling container's egress, which
// replay intercepts pod-wide while record arms only the one container the
// user named, but equally endpoint/config drift between the recording and
// replay environments, or a per-test mock window that excluded the mock this
// call needed. See OutOfScopeDestinationCauses for the user-facing wording.
//
// The claim is deliberately LOCAL. Keploy cannot say from here that a
// destination was "never recorded": per-test mocks are consumed on match and
// stripped from every later pool, so a host whose mocks have all been served
// is missing from the pool while having been recorded all along. The verdict
// therefore speaks only for the compared set, which is evidence the report
// builder holds in its hand.
//
// Deliberately a three-state field, not a bool. "We checked and the
// destination was in the compared set" and "we could not check" are different
// facts, and collapsing them would make every protocol that never supplies
// destination evidence (Mongo, MySQL, Generic, ...) read as "checked, and it
// WAS there" — an unchecked negative asserted as a fact. The scope verdict
// travels ALONGSIDE MatchPhase, never on top of it: MatchPhase keeps
// reporting where the cascade actually stopped, which is the triage
// information a report reader needs next.
const (
	// DestinationScopeUnknown — no verdict. Either the protocol supplied no
	// destination evidence, or the evidence was not conclusive. Rendered as
	// an absent field everywhere; never as a negative.
	DestinationScopeUnknown = ""
	// DestinationScopeInComparedSet — at least one mock the matcher compared
	// against targets this destination, so the miss is a genuine
	// drift/candidate problem.
	DestinationScopeInComparedSet = "in_compared_set"
	// DestinationScopeNotInComparedSet — no mock in the compared set targets
	// this destination. It is NOT a claim that the destination was never
	// recorded; it is the strongest statement local evidence supports.
	DestinationScopeNotInComparedSet = "not_in_compared_set"
)

// OutOfScopeDestinationCauses explains a DestinationScopeNotInComparedSet
// miss: why nothing the matcher compared against targeted that upstream, and
// what to do about it.
//
// It is STATIC text and renderers MUST emit it ONCE PER TEST, never once per
// missed call. A single out-of-scope container produces one such miss per
// outgoing call it makes — 23 of 28 unmatched calls in the recording this
// diagnostic was built from — and repeating a paragraph per call buries the
// per-call facts (which upstream, which cascade stop) under kilobytes of
// identical prose. The per-call NextSteps therefore carries only the sentence
// that is specific to that call; everything shared lives here.
//
// Deliberately MODE-NEUTRAL. Keploy runs natively ("keploy record -c 'go run
// .'"), under docker, and in Kubernetes; only the Kubernetes mode has a pod
// whose sibling containers replay intercepts while record armed just one. The
// pod model is named as a Kubernetes specific rather than asserted at every
// user, so a native or docker user is not handed guidance that cannot apply
// to them.
//
// Cause (3) is keploy's own failure mode and has to be listed: the compared
// set is GetPerTestMocksInWindow() + GetSessionMocks(), so a per-test mock
// recorded for this very dependency but timestamped outside the current
// test's window is not in it and never was — a miss that is neither a
// container-scope mistake, nor endpoint drift, nor ignorable, and that the
// other three causes would send the user off to re-record for nothing.
//
// Wrapped at 100 columns; renderers indent it, they do not re-wrap it.
const OutOfScopeDestinationCauses = `Out-of-scope destinations: no mock in the compared set targeted the upstream these calls went to.
Likely causes:
  (1) The call came from a process or container Keploy was not recording. In Kubernetes, Keploy
      records ONE container per session — the one named when recording started — while replay
      intercepts the whole pod, so a sibling container's egress arrives with no mock behind it.
      Re-record with that container selected.
  (2) The replay environment points the application at a different endpoint than the recording
      environment did (config/env drift: another service address or port). Compare this host with
      the one recorded for the same dependency and align the replay configuration, or re-record
      against the new endpoint.
  (3) The mock for this dependency was recorded but fell outside this test's per-test mock window,
      so it was never in the set this call was compared against. Check the test set's mock
      timestamps and windowing before re-recording.
  (4) The call belongs to a sidecar or agent that is not part of the application under test. That
      miss is expected and can be ignored.
Mocks already served earlier in this run, or recorded outside this test's mock window, are no
longer in the compared set — this describes what was compared for these calls, not the whole
recording.`

// RenderOutOfScopeDestinationCauses returns OutOfScopeDestinationCauses with
// prefix prepended to every line, so the CLI and the file report can each
// indent the block to their own surrounding style without either of them
// re-wrapping (and re-drifting) the text.
func RenderOutOfScopeDestinationCauses(prefix string) string {
	lines := strings.Split(OutOfScopeDestinationCauses, "\n")
	for i, line := range lines {
		lines[i] = prefix + line
	}
	return strings.Join(lines, "\n")
}

// MockMismatchReport describes what didn't match when a mock lookup fails.
// It is populated by protocol-specific matching logic and surfaced to the user
// in the CLI mismatch table, the test-report yaml (FailureInfo.UnmatchedCalls)
// and the platform/UI APIs. Protocol parsers should build it via
// pkg/agent/proxy/integrations/mismatch so vocabulary stays uniform.
type MockMismatchReport struct {
	At            time.Time // when the call missed
	Protocol      string    // "HTTP", "MySQL", "PostgreSQL", "MongoDB", "gRPC", "HTTP/2", "Generic", "DNS"
	ActualSummary string    // Brief description of the actual request
	Destination   string    // outgoing call's destination/domain (HTTP Host, or host:port) — identifies WHICH upstream missed
	ClosestMock   string    // Name of the closest mock (empty if none)
	Diff          string    // Human-readable diff (protocol-specific)
	NextSteps     string    // Actionable suggestion for the user
	MatchPhase    string    // how far the match cascade got (MatchPhase* constants)
	// PathTag is an HTTP call's path tag (models.PathTag), made in the
	// session that logs the miss, the agent's (CallPathTag of its context),
	// and carried here so the console and the report print beside the call
	// the tag the agent's log line names it by. "" for a call of another
	// protocol.
	PathTag string `json:"path_tag,omitempty" yaml:"path_tag,omitempty"`
	// HostTag is the tag of Destination's host name (models.HostTag), made
	// in the session that logs the miss, the agent's, and carried here so
	// the console, the report and keploy mock replay's misses file print it
	// beside the destination whole: the agent's line names the destination
	// by its shape beside this tag ({}.{}.{}:443 #3fa2c1d0e9b8). "" for an
	// IP address, or no destination.
	HostTag string `json:"host_tag,omitempty" yaml:"host_tag,omitempty"`
	// Operation is the label of the operation an HTTP call carries, as the
	// registered reader names it (HTTPOperationLabel): "query GetAppLabels".
	// "" when it carries none. ActualSummary never holds it.
	Operation string
	// Command is the name of the call, as its parser reads it from the
	// request, for a protocol keploy has no shape of (CallShape ""): a cache
	// command ("GET"), a broker API ("Produce"), a queue operation
	// ("SendMessage"), a DNS query type ("A"). Never a value the call sent,
	// and "" when the parser names none. A miss's shape is it (MissShape).
	Command string
	// DestinationScope is the verdict on whether any mock the matcher
	// compared against targeted this call's upstream (DestinationScope*
	// constants; empty means the question was never answered). It is a
	// SEPARATE axis from MatchPhase on purpose — a call whose upstream is
	// absent from the compared set still has a real cascade stop, and
	// overwriting the phase with the verdict destroys that triage fact.
	DestinationScope string
	// ClosestOnAnotherRoute says the closest mock named (ClosestMock) is a
	// recording of another route than the call's, by the matcher's own rule
	// for a route: its method and path, with url noise and id segments
	// relaxed as the matcher relaxes them, and under the proven switch its
	// destination too. Its field diffs then say which recording was nearest,
	// not what drifted, and no recording of the call's route answered it: the
	// miss is the call's own, never a drift for noise. The HTTP parser sets
	// it; false where a protocol does not tell.
	ClosestOnAnotherRoute bool
	CandidateCount        int             // protocol mocks considered before giving up
	FieldDiffs            []MockFieldDiff // field-level diffs vs the closest mock, noise-vocabulary paths
	// ClosestMockReq / ReceivedReq are the FULL rendered requests for the CLI
	// side-by-side diff (left = recorded mock, right = live request). They are
	// the human-facing complement to FieldDiffs (machine-readable): the
	// renderer shows the whole mock with differing lines highlighted and falls
	// back to the FieldDiffs table when these are empty (older agents /
	// protocols that don't render whole requests). Sensitive/obfuscated values
	// are redacted by the producing parser before they land here.
	ClosestMockReq string // rendered request of the closest mock
	ReceivedReq    string // rendered request the app actually sent
	// MissKind is MissExtraCall when the matcher found the call identical to
	// one the open test's own mocks had already answered (exact serving,
	// under the proven switch), and Recorded is how many times that call was
	// recorded for the test. The proxy files every other miss by where it was
	// made. Empty without the switch.
	MissKind string
	Recorded int
	// SkippedReads names, for a MissExtraCall, the reads of tests the
	// replay's gate skips (keploy mock replay's worker: entries,
	// models.ScopeTableReq.SkippedReads) that answered the same call in the
	// open test's window, in the order they did: calls of the test that
	// Recorded does not count, which its extra-call line counts. Set by the
	// HTTP matcher, the only one a skipped read answers.
	SkippedReads []string
	// Differs names the compared fields in which the call differs from the
	// closest recording (host, header.<name>, body.<path>, ...), never a
	// value: the reason keploy gives for a failed test names them (proven
	// switch, design v14 §5.3). Set by the strict HTTP matcher (row S1).
	Differs []string
	// FieldReasons are, under the proven switch, the fields of Differs a
	// replay refused for a reason of their own, each with that reason: a
	// place the learn step learned as a read of the application's clock at
	// which the call carries no such read made in its window
	// (learn.CheckClockRead). Each names its field as Differs does, and no
	// value. Set by the strict HTTP matcher. Without the switch, the HTTP
	// matcher's miss under strict enforcement sets them too: each request-body
	// field keploy.yml's patterns guard whose value, on a side, is outside
	// them, with that reason.
	FieldReasons []FieldReason
	// VariablePlaces are, under the proven switch only, the URL path places
	// (url.path[<n>]) of a test variable on this call: those declared by the
	// closest mock or by a mock on the call's route (DeclaredPathPlaces), the
	// place a variable miss names, and the segments that hold a value the
	// test's variables have. The call holds the application's values there,
	// which the miss's shape writes {} (MissShape); the summary then names
	// the path escaped, as a place counts segments.
	VariablePlaces []string
	// BoundIn is, under the proven switch, of a miss whose closest
	// recording the variable pass refused (a variable miss,
	// MatchPhaseVariable, or a MongoDB call whose recorded answer gives a
	// variable another value than this run bound), where this run bound
	// each test variable the pass read to refuse the call, once, in the
	// order the pass read them: the variable the closest recording's place
	// (or answer) holds another value than, or the other variable whose
	// value the call (or answer) carries where it was recorded with
	// another. Each is the name the binding carries
	// (VariableBinding.Mock): the recording whose answer or request bound
	// it, or "test case <name>" where the test's own request did. A name,
	// never a value. A refusal that read no bound variable (a given, a
	// variable not bound yet) gives none, as does a parser that does not
	// name its bindings: a reader of a variable miss without it cannot tell
	// which recordings shaped the refusal beside the closest one. Set by
	// each matcher's variable check that names them (the HTTP and MongoDB
	// matchers').
	BoundIn []string
	// Given is, under the proven switch, the given (GivenVariable) a
	// variable miss is about: the call carried another value than the one the
	// test gave, or a value of another JSON type, or this run's test did not
	// give the value before the call. It is the test's own name for a value
	// it chose, never a value, and the miss's evidence names it
	// (UnmatchedCall.Sanitized). Set by the HTTP matcher's variable check.
	Given string
	// VariableWhy is, under the proven switch, why the variable pass refused
	// the call as ClosestMock's own call (MatchPhaseVariable): which of that
	// recording's variables does not hold in this run, at which place, and
	// which recording or test bound it, by their names, never a value. A
	// parser that cannot say why without a value leaves it empty. The miss's
	// evidence keeps it, each field path it names in its shape
	// (UnmatchedCall.Sanitized), so the next step a reader of the run gets
	// says what to fix.
	VariableWhy string
	// NotOwned says, under the proven switch, the call is ClosestMock, a
	// recording the open test does not own (byte for byte, or at the per-test
	// similarity): likely one another test recorded, which the replay names
	// (UnmatchedCall.RecordedIn).
	NotOwned bool
	// HeldPastWindow says, under the proven switch, the parser held the call
	// past its own window for a later test's recording, and files its miss
	// because none answered it by the set's end or its connection's end
	// (integrations.SetEndFiler). Such a call may have been made in a test
	// or between two (UnmatchedCall.Held).
	HeldPastWindow bool
	// Background says, under either switch, the call is background work that
	// counts against no test (UnmatchedCall.Background): either the parser
	// found it the same request as one of the set's background recordings
	// (mappings.yaml worker: or startup:, BackgroundRule == ""), or a
	// declared keploy.yml mock.rules kind: background match spec classified
	// it when no recording answered it (BackgroundRule names that rule ID).
	Background bool
	// BackgroundRule names the keploy.yml mock.rules (kind: background) rule
	// ID that classified this miss when no background recording answered it;
	// "" for a recording-matched background miss or a non-background miss.
	BackgroundRule string
	// MatchBody carries the live request's bounded canonical body (and $db for
	// MongoDB) solely for in-process declared-background miss classification
	// (SetBackgroundMissClassifier). Never serialized, never copied to
	// UnmatchedCall, never part of CLI dedupe keys, and cleared by the proxy
	// immediately after classification.
	MatchBody string `json:"-" yaml:"-" bson:"-"`
	// BackgroundBound, of a Background miss, names each place at which the
	// call differs from its background recording only by a value the call's
	// own test bound before it (BackgroundBinding). Empty when the call is
	// that recording's request apart from noise and clock reads alone.
	BackgroundBound []BackgroundBinding
	// TrailsOf names, under the proven switch, the test whose kept value the
	// missed call carries: the call is of a worker: recording's command and
	// collection that trails that test (mappings.yaml trails:), and at each
	// use place of every variable of that test the recording holds, the call
	// holds the value that test bound in this run. Such a call is that
	// test's clean-up, whichever window it lands in: its miss is charged to
	// no test's window and still counts (CountsAgainstTest), and judging
	// fails the trailed test on it. A test ID, never a value; "" for every
	// other miss (UnmatchedCall.TrailsOf).
	TrailsOf string
	// Reason is why the call missed, when the learn step decided it, or
	// MissViewReplaced when a test's begin or end, or another view served
	// between tests, replaced its view before its miss was diagnosed
	// (UnmatchedCall.Reason): only in record's full round.
	Reason string
	// Concurrent is UnmatchedCall.Concurrent: what the learn step knows of
	// the tests the call's recordings were made beside.
	Concurrent *ConcurrentNote
	// Answer, under the proven switch, says the call WAS answered, and how;
	// "" for a miss. AnswerProvisional: record's full round answered it with
	// ClosestMock, a recording another test owns (a pairing),
	// which judging then moves to the set's background; RecordedIn stays
	// empty on an answer (the parser's store names no recording's test), and
	// judging reads ClosestMock's owner off mappings.yaml. Drift says it
	// drifted, Differs naming the leaves learned as noise.
	// AnswerByKind: a background write answered by its kind, unchecked;
	// Reused says the kind's recordings were used up. An answer never counts
	// against a test and never lands in a miss list. The proxy's sink copies
	// these to the UnmatchedCall it makes of the report, as it copies the
	// miss fields.
	Answer    string `json:"answer,omitempty" yaml:"answer,omitempty"`
	Drift     bool   `json:"drift,omitempty" yaml:"drift,omitempty"`
	Reused    bool   `json:"reused,omitempty" yaml:"reused,omitempty"`
	WriteKind string `json:"write_kind,omitempty" yaml:"write_kind,omitempty"`
	// Source is the process that made the call (Origin's Comm and Exe; Clock
	// unused), which the proxy's sink fills from the connection's pid, for a
	// miss and an answer alike.
	Source *Origin `json:"source,omitempty" yaml:"source,omitempty"`
	// RecordedIn is UnmatchedCall.RecordedIn, which the sink copies. No
	// parser fills it: it stays empty on an answer (see Answer), and on a
	// miss the replay names the owner (UnmatchedCall.RecordedIn).
	RecordedIn string `json:"recorded_in,omitempty" yaml:"recorded_in,omitempty"`
	// Earlier names, under the proven switch, for a call of the open test's
	// own that changed (the test recorded the same method and path to the
	// same destination, and no recording answered the call), the latest
	// recording another test made of that method and path to that
	// destination before the earliest of the test's own: an earlier test's
	// window, which the replay passed. When that test made no such call at
	// this replay (it was skipped), the call likely changed because that
	// test's write is missing; judging reads the miss so. Never a recording
	// the call is (NotOwned names that one), nor one keploy cannot place
	// before the test's own (no request time). The replay names its owner
	// (UnmatchedCall.EarlierIn).
	Earlier string `json:"earlier,omitempty" yaml:"earlier,omitempty"`
	// Mark is where the call's parser found it when the call first read the
	// round (integrations.StampMark), under the proven switch: the miss was
	// decided there, so the proxy says whether it was made while the set's
	// mocks were being staged from it, never from the view serving when the
	// miss reaches the proxy, which can be the next staging's. RoundUnmarked
	// (the zero value) from a parser that marks no round. Never written to a
	// report: the proxy's sink reads it in the agent.
	Mark RoundMark `json:"-" yaml:"-"`
	// MarkedInTest is, with Mark set, that the call's first read found a
	// test's view (integrations.CallRound.InTest): the proxy files the miss
	// as made in that test (MissInTest), or outside every test when false,
	// from it, never from the view serving when the miss reaches the proxy,
	// which can be the pool view after the call's test ended, or the next
	// test's. Never written to a report.
	MarkedInTest bool `json:"-" yaml:"-"`
	// MarkEpoch is, with Mark set, the staging the call's first read was
	// made in (integrations.CallRound.Epoch): a miss whose call was marked
	// before a test set's staging is not that set's, however late its
	// report reaches the proxy (the proxy's set-start cut). Never written
	// to a report.
	MarkEpoch uint64 `json:"-" yaml:"-"`
	// MarkBounds is, with Mark set and MarkRound, the round's boundary count
	// the call's first read was made at (integrations.CallRound.Round,
	// RoundAt.Bounds): with MarkEpoch, it tells whether the call was marked
	// before or after a test's view was installed, however late its report
	// reaches the proxy (UnmatchedCall.Marked). MarkRound is false for a mark of
	// a store that keeps no boundary count. Never written to a report.
	MarkBounds uint64 `json:"-" yaml:"-"`
	MarkRound  bool   `json:"-" yaml:"-"`
	// MarkReads is, with Mark set, how many reads of the misses window the
	// call's store files its misses in had begun when the call's first read
	// was made (integrations.CallRound.Reads): with MarkEpoch, it tells
	// whether the call was marked before or after its test set's last read
	// of that window, however late its report reaches the proxy (the
	// proxy's set-start cut). Never written to a report.
	MarkReads uint64 `json:"-" yaml:"-"`
	// MarkedTest is, with Mark set, the test whose view the call's first
	// read found (integrations.CallRound.Test): "" for a pool view, and where
	// the store did not name it. Never written to a report.
	MarkedTest string `json:"-" yaml:"-"`
	// MarkedBeforeFirstTest is, with Mark set, that the call's first read
	// found a non-test view before the set's first test fired under exact
	// serving (integrations.CallRound.BeforeFirstTest): once the first test's
	// view is installed, later pool views between tests leave it false even
	// before that test's GetMockErrors read runs. Never written to a report.
	MarkedBeforeFirstTest bool `json:"-" yaml:"-"`
	// Repeat says the call is identical to a recording an earlier test of
	// the set made, which already answered that test's call at this replay
	// (RepeatNote); nil otherwise. ClosestMock is then that recording, but
	// for a call that is also a recording made elsewhere (NotOwned): that
	// recording stays ClosestMock, the reason the call missed, and the note
	// names the earlier one (RepeatNote.Mock, RepeatNote.ExplainMiss). A
	// pairing's answer (Answer AnswerProvisional, NotOwned) carries it by
	// the same rule (none for a call one more than the test recorded):
	// ClosestMock is the recording that answered, and the note names the
	// earlier one, for information only.
	Repeat *RepeatNote
}

// SetMatchBody sets the ephemeral canonical request body used solely for
// in-process declared-background miss classification.
func (r *MockMismatchReport) SetMatchBody(body string) {
	if r != nil {
		r.MatchBody = body
	}
}

// GetMatchBody returns the ephemeral canonical request body attached for
// in-process declared-background miss classification.
func (r *MockMismatchReport) GetMatchBody() string {
	if r == nil {
		return ""
	}
	return r.MatchBody
}

// RoundMark is where a call was when its first read of the round was made
// (MockMismatchReport.Mark).
type RoundMark uint8

const (
	// RoundUnmarked: the call's parser marks no round.
	RoundUnmarked RoundMark = iota
	// RoundMarkedSettled: the call's first read found a test's view, or a
	// pool view of a staged set.
	RoundMarkedSettled
	// RoundMarkedStaging: the call's first read found the replay staging the
	// set's mocks, where no recording answers a call.
	RoundMarkedStaging
)

// ErrAnswered is what an answer report travels as (ReportAnswer): no miss;
// nothing returns it.
var ErrAnswered = errors.New("keploy: an answered call, reported for judging")

// ErrNoMockMatched is the sentinel for a genuine mock miss — an outgoing call
// for which no recorded mock matched. Protocol parsers wrap it (errors.Is)
// when they report a miss, so the proxy can distinguish real misses from
// infrastructure/decode failures when building UnmatchedCalls for reports.
var ErrNoMockMatched = errors.New("no matching mock found")

// ErrUnmatchedCallsUnread says a read of a test's unmatched calls is
// incomplete: the agent could not vouch that every call no mock answered
// reached the list it returned (its error drain stopped, the read was given up,
// or a miss could not be queued), or the list could not be fetched at all. It
// comes back WITH whatever was read, so a caller that only reports misses keeps
// them, while one that judges must treat the test's evidence as unknown: under
// the proven switch the replayer marks the test FailureInfo.UnmatchedCallsUnread
// and its test set is not judged; with it off, FailureInfo.MissesUnattributed.
// An agent reports it with the switch on or off.
var ErrUnmatchedCallsUnread = errors.New("the unmatched calls of this test could not all be read")

// UnreadCause is why a read of the unmatched calls was incomplete: the text
// err carries after ErrUnmatchedCallsUnread's own ("…: <cause>"), or all of it
// when it carries none.
func UnreadCause(err error) string {
	if err == nil {
		return ""
	}
	return strings.TrimPrefix(err.Error(), ErrUnmatchedCallsUnread.Error()+": ")
}

type ParserError struct {
	ParserErrorType ParserErrorType
	Err             error
	MismatchReport  *MockMismatchReport // nil when no diff is available
	At              time.Time           // when the miss reached the proxy; a miss with no report has only this to say when it happened
	// MissKind is where the miss was made (MissInTest, MissExtraCall,
	// MissOutsideTest), set by the proxy under exact serving; empty without
	// the proven switch.
	MissKind string
	// Instance is the test worker whose process made the call, as the
	// kernel stamped its connection (0: no worker): its tests alone are
	// charged the miss.
	Instance uint32
	// Recorded is, for MissExtraCall, how many times the call was recorded
	// for the test.
	Recorded int
	// Staging is, under exact serving, that the miss was made while the
	// replay was staging a test set's mocks, which then answer no call: its
	// read says so in the call's next steps.
	Staging bool
}

type ParserErrorType string

func (e ParserError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %v", e.ParserErrorType, e.Err)
	}
	return string(e.ParserErrorType)
}

const (
	ErrMockNotFound ParserErrorType = "mock not found"
)

// mockMismatchError wraps an error with a MockMismatchReport so protocol
// decode layers can carry diff information through the error chain to proxy.go.
type mockMismatchError struct {
	err    error
	report *MockMismatchReport
}

func (e *mockMismatchError) Error() string { return e.err.Error() }
func (e *mockMismatchError) Unwrap() error { return e.err }

// MismatchReport returns the attached diff report.
func (e *mockMismatchError) MismatchReport() *MockMismatchReport { return e.report }

// NewMockMismatchError wraps err with a MockMismatchReport for propagation.
func NewMockMismatchError(err error, report *MockMismatchReport) error {
	if report == nil {
		return err
	}
	return &mockMismatchError{err: err, report: report}
}

// ErrMockEncode marks a mock-persist failure caused by THIS mock's own payload
// — an unsupported kind, a malformed spec, a value the encoder cannot represent
// — rather than by the storage environment.
//
// The distinction decides whether a recording survives. The recorder treats a
// failed mock insert as fatal and tears the whole session down, which is right
// for disk-full or storage-gone (every subsequent mock fails too) and badly
// wrong for one unencodable payload. A single gzip response body ended a
// 46-hour production recording that way. Errors wrapped with this sentinel are
// skipped and counted; everything else stays fatal.
var ErrMockEncode = errors.New("mock encode failure")

// ErrTestCaseEncode marks a test case the store refuses for THIS test case's
// own payload, a body its storage format cannot hold, rather than for the
// storage environment. As with ErrMockEncode, the failure says nothing about
// the next test case, so a recording skips and counts this one and goes on;
// every other insert error stays what it was.
var ErrTestCaseEncode = errors.New("test case encode failure")

// AgentRunUnfinishedError says keploy's agent did not finish its end of a run
// (its after-test-run hook failed, or the agent was gone) under the proven
// switch: as an enterprise agent's does when it could not write the row of a
// program it saw off the run's clock. The run's checks are then incomplete,
// and a caller does not judge the run on them. Err is the agent's own error.
type AgentRunUnfinishedError struct {
	Err error
}

func (e *AgentRunUnfinishedError) Error() string {
	return "keploy's agent did not finish checking the run's tests: " + e.Err.Error()
}

func (e *AgentRunUnfinishedError) Unwrap() error { return e.Err }

// AgentRunUnfinished is err, the failure of the agent's after-test-run hook
// called under ctx, as an AgentRunUnfinishedError: with ctx's cancel cause
// beside it, since a call the run's own cancel ended (the agent died) says
// only "canceled".
func AgentRunUnfinished(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); cause != nil && !errors.Is(err, cause) {
		err = fmt.Errorf("%w (%v)", err, cause)
	}
	return &AgentRunUnfinishedError{Err: err}
}

// TestCaseLoadFailure records a single test case file that failed to unmarshal
// or decode while loading a test set.
type TestCaseLoadFailure struct {
	Name string
	Path string
	Err  error
}

// PartialTestCasesLoadError is returned by TestDB.GetTestCases alongside every
// test case that DID decode when one or more test case files in the set failed
// to unmarshal or decode.
//
// Returning both the loaded test cases and this typed error lets callers that
// can run the valid test cases (such as replay) proceed without hiding the rest
// of the set while still reporting every undecodable file loudly and failing
// the test set (never silent). Callers that require the complete set (such as
// templatize or normalize) fail closed on the returned error.
type PartialTestCasesLoadError struct {
	TestSetID string
	Failed    []TestCaseLoadFailure
}

const maxLoadFailuresInError = 10

func (e *PartialTestCasesLoadError) Error() string {
	if e == nil || len(e.Failed) == 0 {
		return "failed to decode test cases"
	}
	limit := len(e.Failed)
	if limit > maxLoadFailuresInError {
		limit = maxLoadFailuresInError
	}
	parts := make([]string, 0, limit+1)
	for _, f := range e.Failed[:limit] {
		if f.Path != "" {
			parts = append(parts, fmt.Sprintf("%s (%s): %v", f.Name, f.Path, f.Err))
		} else {
			parts = append(parts, fmt.Sprintf("%s: %v", f.Name, f.Err))
		}
	}
	if len(e.Failed) > maxLoadFailuresInError {
		parts = append(parts, fmt.Sprintf("... and %d more", len(e.Failed)-maxLoadFailuresInError))
	}
	if e.TestSetID != "" {
		return fmt.Sprintf("failed to decode %d test case file(s) in %s: %s", len(e.Failed), e.TestSetID, strings.Join(parts, "; "))
	}
	return fmt.Sprintf("failed to decode %d test case file(s): %s", len(e.Failed), strings.Join(parts, "; "))
}

// Unwrap returns every per-file decode error so errors.Is and errors.As can
// inspect the underlying causes.
func (e *PartialTestCasesLoadError) Unwrap() []error {
	if e == nil || len(e.Failed) == 0 {
		return nil
	}
	errs := make([]error, 0, len(e.Failed))
	for _, f := range e.Failed {
		if f.Err != nil {
			errs = append(errs, f.Err)
		}
	}
	return errs
}
