package models

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type OutgoingReq struct {
	OutgoingOptions OutgoingOptions `json:"outgoingOptions"`
	// TestSet is, from keploy test, the test set the session serves and the
	// run it is of (TestSetSession), the zero value from any other client
	// and from an older one, which sends none. It travels
	// beside OutgoingOptions, not in them: they are held by value in each
	// connection's supervisor.Session, whose 640 B size class has no room
	// left (TestASessionStaysInThe640ByteSizeClass).
	TestSet TestSetSession `json:"testSet"`
	// EnvRewrites carries admission-rewritten environment variable pairs for
	// auto-replay mock matching. Travels beside OutgoingOptions (never in them,
	// keeping supervisor.Session in its 640 B size class) with omitempty so
	// older agents ignore it and older clients omit it.
	EnvRewrites []EnvRewrite `json:"envRewrites,omitempty"`
}

// TestSetSession names the test set a session of keploy test's serves, and
// the run it is of: a token keploy test draws as its run starts, so an agent
// kept from an earlier run tells that run's sets from this one's, whose sets
// may have the same names. The agent stamps a capture loss it finds after
// that session ended with the set (OwnedCaptureLoss.EarlierSession), and
// keploy test reports it as that set's.
type TestSetSession struct {
	Run string `json:"run"`
	Set string `json:"set"`
}

type testSetSessionKey struct{}

// WithTestSetSession is ctx carrying s, the test set a MockOutgoing under it
// starts a session for (OutgoingReq.TestSet).
func WithTestSetSession(ctx context.Context, s TestSetSession) context.Context {
	return context.WithValue(ctx, testSetSessionKey{}, s)
}

// TestSetSessionOf is the test set WithTestSetSession put in ctx: the zero
// value for none.
func TestSetSessionOf(ctx context.Context) TestSetSession {
	s, _ := ctx.Value(testSetSessionKey{}).(TestSetSession)
	return s
}

type IncomingReq struct {
	IncomingOptions IncomingOptions `json:"incomingOptions"`
}

// AgentResp is the agent's reply to the control endpoints that report only
// success or failure: /mock, /updatemockparams and /storemocks.
//
// ErrorMsg carries the agent-side failure as a STRING, not an `error`. It used
// to be an `error`, which is an interface, and that made every failure reply
// undecodable:
//
//	json.Marshal   -> {"error":{}}          (message already destroyed:
//	                                         most error types export no fields)
//	json.Unmarshal -> "json: cannot unmarshal object into Go struct field
//	                   AgentResp.error of type error"
//	gob.Encode     -> "gob: type not registered for interface:
//	                   errors.errorString"  (the encode ABORTS partway: a
//	                   partial type descriptor has already been written to
//	                   the stream, so the peer receives a truncated value
//	                   and fails with "unexpected EOF", not an empty body)
//
// Only the success case (error == nil) ever round-tripped, so the CLI reported
// a JSON/gob decode error in place of every real agent failure.
//
// Two details are load-bearing for CLI/agent version skew — the two are
// released separately and are routinely mismatched during a rolling upgrade
// (see AgentClient.StoreMocks's legacy fallback for a precedent):
//
//  1. The JSON key stays "error" and is `omitempty`. On success the key is
//     omitted entirely, so an OLD CLI (which still has `Error error`) decodes
//     a new agent's success reply cleanly. Without omitempty it would receive
//     `"error":""` and fail to unmarshal a string into the interface — that
//     would be a flag day on the SUCCESS path, far worse than the bug fixed
//     here. On failure an old CLI still fails to decode, exactly as it does
//     today: no regression, and it fails loudly rather than silently.
//
//  2. The Go field is named ErrorMsg, not Error. gob puts FIELD NAMES and
//     FIELD TYPES in the type descriptor and rejects a field whose type
//     changed between versions, so keeping the name `Error` while changing
//     its type to string would break /storemocks for every mismatched pair,
//     in both directions and on success as well as failure. Renaming the
//     field instead makes it UNKNOWN to an old decoder, which gob silently
//     ignores, so IsSuccess still arrives and /storemocks keeps working.
//     Verified in TestAgentResp_WireCompatAcrossVersions.
type AgentResp struct {
	ErrorMsg  string `json:"error,omitempty"`
	IsSuccess bool   `json:"isSuccess"`
}

// UnmarshalJSON accepts both the current string form and the legacy form a
// pre-fix agent emits for "error" (an encoded error interface — `{}` in
// practice, or `null` on success). Without this a NEW CLI talking to an OLD
// agent would fail the decode and once again report a JSON error in place of
// the agent's failure; with it, IsSuccess and the HTTP status stay usable and
// the caller can surface the raw body. That direction is the one that actually
// occurs: the CLI ships first and the agent image trails it.
func (r *AgentResp) UnmarshalJSON(b []byte) error {
	var raw struct {
		Error     json.RawMessage `json:"error"`
		IsSuccess bool            `json:"isSuccess"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	r.IsSuccess = raw.IsSuccess
	r.ErrorMsg = ""
	if len(raw.Error) == 0 || string(raw.Error) == "null" {
		return nil
	}
	var msg string
	if err := json.Unmarshal(raw.Error, &msg); err == nil {
		r.ErrorMsg = msg
		return nil
	}
	// Legacy encoded-interface form. There is no message to recover — it was
	// destroyed by the old agent's marshal — so leave ErrorMsg empty and let
	// IsSuccess/status carry the verdict rather than failing the whole decode.
	return nil
}

// Err returns the agent-side failure as an error, or nil when there was none.
// Callers get a plain message: the agent's error VALUE cannot cross a process
// boundary, so errors.Is/errors.As against a sentinel never worked here and
// does not now. The replay classifier (isDockerComposeReplayShutdown) matches
// on the message text, which this restores.
func (r AgentResp) Err() error {
	if r.ErrorMsg == "" {
		return nil
	}
	return errors.New(r.ErrorMsg)
}

type TestMockMapping struct {
	TestName string   `json:"test_name"`
	MockIDs  []string `json:"mock_ids"`
	// StreamEnd marks the end of an agent's mapping stream, written once a
	// recording's client asked it to end its streams (StreamEndPath) and it
	// has put on the stream all it had: no test or mocks of its own.
	StreamEnd bool `json:"stream_end,omitempty" yaml:"-"`
	// RequestedAt dates the mapping as the agent owes it to a recording's
	// stop (BacklogBefore): the request time of the test it maps, or, for a
	// later delta to a past test's mapping, the earliest request time among
	// the mocks it adds. A recording that stops while its app goes on serving
	// judges the mapping by it, as it judges test cases and mocks by theirs:
	// one dated after the stop is of a request made after it, and not part of
	// the recording. Zero from an agent that does not say.
	RequestedAt time.Time `json:"requested_at,omitzero" yaml:"-"`
}

// ScopeReq is the body of POST /agent/scope/begin and /agent/scope/end — a
// test-runner plugin / glue-code marks a named per-test scope so the mock flow
// can attribute captured mocks to a test (record) or restrict the served pool
// to that test (replay).
type ScopeReq struct {
	Name string `json:"name"`
	// Pid is the calling test WORKER's PID (e.g. Node process.pid, os.Getpid()).
	// It keys the per-worker scope so two workers never overwrite one filter;
	// it does not keep parallel tests apart. A replay narrows by it only in a
	// run with the marks: every connection's view is then resolved from the
	// app starts on every read, and a connection of a process the worker did
	// not start (a shared app server) is served the one open test's mocks, or
	// refused while more than one test is open. Without the marks a replay
	// refuses a mapped test that begins with a pid (422): the test fails, and
	// the replay with it, whatever the harness does with the answer.
	// Optional: 0/omitted falls back to the single global scope, which
	// narrows every connection (a sequential run, a shared app, suite-level).
	Pid int `json:"pid,omitempty"`
	// At is the runner's own clock for this boundary; zero means the agent stamps its read time.
	At    time.Time `json:"at,omitzero"`
	Dir   string    `json:"dir,omitempty"`
	Suite bool      `json:"suite,omitempty"`
	// Outcome is the test's own verdict, sent with /agent/scope/end by a
	// harness that knows it (ScopeOutcomePassed / Failed / Skipped; common
	// spellings such as "pass", "fail", "pending" are accepted, see
	// NormalizeScopeOutcome). Optional: without it the replay knows what the
	// test used and missed, not whether it passed.
	Outcome string `json:"outcome,omitempty"`
	// CanSkip, sent with /agent/scope/begin, says the harness skips a test it
	// is told to (ScopeBeginResp.Action). Only such a begin is gated: a harness
	// that cannot skip would run the test anyway, against a pool the gate never
	// narrowed for it.
	CanSkip bool `json:"canSkip,omitempty"`
	// File and Project qualify the test's ID under the proven wire (TestID):
	// the test file a harness names, and its project (a Jest displayName).
	// A Go test sends neither; its instance's key is the path.
	File    string `json:"file,omitempty"`
	Project string `json:"project,omitempty"`
	// Random says how the test's browser drew its random numbers
	// (ScopeRandomSeeded or ScopeRandomOwn), from a harness that drives one
	// (@keploy/playwright). Sent with /agent/scope/begin, it is what the
	// harness means to do; sent with /agent/scope/end, what it did, which
	// replaces the begin's. Optional: without it keploy knows nothing of the
	// test's randomness.
	Random string `json:"random,omitempty"`
	// Seed, sent with /agent/scope/begin, is a seed the harness drew afresh
	// for the test's browser (NormalizeScopeSeed). It asks keploy for the
	// seed to draw from (ScopeBeginResp.Seed): a record keeps the begin's,
	// and a replay answers the one the test's recording kept instead.
	Seed string `json:"seed,omitempty"`
}

// How a test's browser drew its random numbers (ScopeReq.Random):
// ScopeRandomSeeded from the seed keploy answered its begin with
// (ScopeBeginResp.Seed), the same in its recording and every replay, so a
// call that still varies is drawn where the seeding does not reach (a
// server, a worker); ScopeRandomOwn from the browser's own, as its harness
// was told not to seed them or keploy gave it no seed.
const (
	ScopeRandomSeeded = "seeded"
	ScopeRandomOwn    = "own"
)

// maxScopeSeed bounds a seed's length: a seed is a number, which a harness
// sends as hex, and a longer one is no seed keploy keeps.
const maxScopeSeed = 64

// NormalizeScopeSeed is a begin's seed in lower case when it is 8 to
// maxScopeSeed hex digits, and "" for anything else: keploy keeps and
// answers no seed it cannot write back as it was sent.
func NormalizeScopeSeed(s string) string {
	v := strings.ToLower(strings.TrimSpace(s))
	if len(v) < 8 || len(v) > maxScopeSeed {
		return ""
	}
	for _, c := range v {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return ""
		}
	}
	return v
}

// NormalizeScopeRandom is ScopeRandomSeeded or ScopeRandomOwn for a begin or
// an end that says one of them, in any case, and "" for anything else: a
// word keploy does not know says nothing of the test's randomness.
func NormalizeScopeRandom(s string) string {
	switch v := strings.ToLower(strings.TrimSpace(s)); v {
	case ScopeRandomSeeded, ScopeRandomOwn:
		return v
	}
	return ""
}

// The verdicts a harness reports in ScopeReq.Outcome, and the two the agent
// records for a test the replay told not to run: ScopeOutcomeGated, which the
// gate's list (ScopeGateReq.Run or Skip) skipped, and ScopeOutcomeUnmet,
// skipped because a test it needs (ScopeGateReq.Needs) had not begun before
// it in this replay. An unmet test's run says nothing of it: the run that
// selects the test it needs runs it.
const (
	ScopeOutcomePassed  = "passed"
	ScopeOutcomeFailed  = "failed"
	ScopeOutcomeSkipped = "skipped"
	ScopeOutcomeGated   = "gated"
	ScopeOutcomeUnmet   = "unmet"
)

// maxScopeOutcome bounds a verdict a harness sends; anything longer is not one.
const maxScopeOutcome = 32

// NormalizeScopeOutcome maps a harness's verdict onto ScopeOutcomePassed,
// Failed or Skipped, accepting the spellings test runners use (go test's
// pass/fail, jest's pending, pytest's error and xfail). Anything else is
// returned lower-cased and cut to a bounded length, so a policy matching
// "passed" never proves it; "" stays "".
func NormalizeScopeOutcome(s string) string {
	v := strings.ToLower(strings.TrimSpace(s))
	switch v {
	case "", ScopeOutcomePassed, ScopeOutcomeFailed, ScopeOutcomeSkipped:
		return v
	case "pass", "ok", "success", "succeeded", "xpassed":
		return ScopeOutcomePassed
	case "fail", "error", "errored", "broken", "timedout", "timeout", "interrupted":
		return ScopeOutcomeFailed
	case "skip", "pending", "todo", "disabled", "ignored", "xfail", "xfailed":
		return ScopeOutcomeSkipped
	}
	if len(v) > maxScopeOutcome {
		v = v[:maxScopeOutcome]
	}
	return v
}

// ScopeBeginResp answers POST /agent/scope/begin. A test the replay gated out
// (see ScopeGateReq), begun by a harness that can skip (ScopeReq.CanSkip),
// gets Action ScopeActionSkip and the Reason; its harness skips it and sends
// no end for it, or an end whose Outcome is ScopeOutcomeSkipped, which is
// answered ok. Every other answer is exactly
// {"status":"ok"}, as before, so a harness that predates gating — or decodes
// the answer as strings — is unaffected, and a missing action means "run".
type ScopeBeginResp struct {
	// V is ScopeProtocolVersion under the proven wire, absent otherwise.
	V      int    `json:"v,omitempty"`
	Status string `json:"status"`
	Action string `json:"action,omitempty"`
	Reason string `json:"reason,omitempty"`
	// Seed is the seed the test's browser draws its random numbers from,
	// answered to a begin that sent one (ScopeReq.Seed): in a record, the
	// begin's own, or the one the test's first attempt in the record drew
	// (a retry draws the same numbers); in a replay, the one its recording
	// kept (MappedTestCase.Seed). "" when there is none: the test was
	// recorded with seeding off or before keploy kept seeds, and its
	// browser draws its own.
	Seed string `json:"seed,omitempty"`
}

// ScopeActionSkip is the ScopeBeginResp.Action telling a harness to skip.
const ScopeActionSkip = "skip"

// ScopeGateReq is the body of POST /agent/replay/gate: the replay CLI names the
// only tests that should run this replay (for instance, the ones a previous
// replay proved pass with every dependency mocked). Any other test — other
// than a subtest of a named one — is answered ScopeActionSkip at
// /agent/scope/begin, with Reason. A nil Run removes the gate: every test runs,
// the default. The gate applies in replay only, and ends with the replay
// session.
type ScopeGateReq struct {
	Run    []string `json:"run"`
	Reason string   `json:"reason,omitempty"`
	// Skip is the proven model's gate (design v14 §6.1): the tests keploy
	// skips, by ID, each with the reason its harness skips it with. It is a
	// deny list: every test it does not name runs. Read under the proven
	// switch, where it replaces Run.
	Skip map[string]string `json:"skip,omitempty"`
	// Needs, read with Skip, holds a test to tests that must run before it:
	// at its begin, the first ScopeNeed whose Test has not begun earlier in
	// this replay skips it with that need's Reason. Its call holds a value
	// their calls send in the same run (a run's variable), so it cannot run
	// without them.
	Needs map[string][]ScopeNeed `json:"needs,omitempty"`
	// SetFlags, read with Skip, are the flags that make a command a failed
	// test's reason names (keploy mock quarantine, keploy mock derive
	// --remove) act on the set this replay serves, as the replay CLI names
	// it ("--local", "--name", "<set>"). None: the commands carry no flags.
	SetFlags []string `json:"set_flags,omitempty"`
	// CloudSet, read with SetFlags, says the replayed set is Keploy Cloud's
	// recordings, which keploy mock derive does not change: a failed test's
	// reason names no command that takes an authored mock out of it, and its
	// quarantine command carries SetFlags as for any set.
	CloudSet bool `json:"cloud_set,omitempty"`
}

// ScopeNeed is one test a replayed test needs to have begun before it
// (ScopeGateReq.Needs), and the reason its harness skips it with when that
// test has not.
type ScopeNeed struct {
	Test   string `json:"test"`
	Reason string `json:"reason"`
	// Answers, when set, are the run's variables (RunVariable) Test makes
	// that the replayed test only receives: every place of each in its
	// recordings is in an answer, none in a request it sends. Such a need
	// never skips the test: where Test has not begun before it, the agent
	// answers each at its answer places with its recorded value, which no
	// check of the test's requests reads. A proxy that cannot answer them
	// so skips the test with Reason, as does an agent that predates the
	// field. An answer-only need may name no Test: no recording in this
	// run sends those values, so no test begins with them and the agent
	// always answers them as recorded.
	Answers []string `json:"answers,omitempty"`
}

// ScopeWindow is one recorded per-test scope: the agent-clock interval during
// which the named test made its outgoing calls. Record correlates captured
// mocks into these windows to build mappings.yaml — by source PID when the
// worker reported one, else by request timestamp. The PID match is exact only
// for a call the worker makes itself while one test of it is open: it is not
// parallel-safe (see PID).
type ScopeWindow struct {
	Name  string    `json:"name"`
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	// PID is the reporting worker's PID (ScopeReq.Pid), 0 if none. When set,
	// record attributes a captured mock to this window if the mock's source PID
	// (the kernel PID of the caller, not walked up the /proc tree) is this
	// worker's. Any other call (one from a child of the worker or from a
	// shared app server, or one with no source PID) falls back to the time
	// scan, which charges it to the latest-begun window open at that time,
	// whatever worker's; and two windows open at once in one worker (parallel
	// tests of one go test binary) share its PID, so the later-begun one takes
	// both tests' calls.
	PID uint32 `json:"pid,omitempty"`
	// Seq is the agent's id of a test window it held open, unique in its
	// run, which the mock states a replay's consumed read returns name
	// (MockState.AnsweredIn); 0 on a window keploy held open for no
	// serving: a test not run or refused at its begin, an application's
	// start, a claim, and every window of a proxy that cannot say what it
	// answered in.
	Seq     uint64    `json:"seq,omitempty"`
	Dir     string    `json:"dir,omitempty"`
	Suite   bool      `json:"suite,omitempty"`
	App     bool      `json:"app,omitempty"`
	Port    uint16    `json:"port,omitempty"`
	Program string    `json:"program,omitempty"`
	Place   string    `json:"place,omitempty"`
	N       int       `json:"n,omitempty"`
	Ready   time.Time `json:"ready,omitzero"`
	Ref     string    `json:"ref,omitempty"`
	Worker  uint32    `json:"worker,omitempty"`
	// Instance is, under the proven wire, the keploy instance of the test
	// worker whose test this window is (InstanceReq.Workers): only its
	// calls (models.Mock.Instance) are this window's. 0 in a run of one
	// worker, whose calls carry none.
	Instance uint32 `json:"instance,omitempty"`
	// Outcome is the verdict the test's harness reported when it ended the
	// scope (ScopeReq.Outcome); "" when it reported none.
	Outcome string `json:"outcome,omitempty"`
	// BeginRefused is, in a replay, why keploy refused the test at its begin,
	// on a window with no extent and the failed Outcome: the replay then
	// fails, whatever the test's harness did with the refusal and whatever
	// its runner exits. "" when keploy refused nothing.
	BeginRefused string `json:"beginRefused,omitempty"`
	// Random is how the test's browser drew its random numbers, as its end
	// said, else its begin (ScopeReq.Random, normalized); "" when neither
	// said.
	Random string `json:"random,omitempty"`
	// Seed is the seed keploy answered the test's begin with
	// (ScopeBeginResp.Seed); "" when it answered none. A record writes it
	// into the test's mapping (MappedTestCase.Seed).
	Seed string `json:"seed,omitempty"`
	// Evidence is, under the proven wire, what keploy saw that failed the
	// test at its end in a replay; nil when nothing did.
	Evidence *ScopeEvidence `json:"evidence,omitempty"`
	// Real is, under the proven wire, the mock.real destinations the test
	// used while it was open (design v14 §4): its REAL rows, and in a
	// record, the REAL list its recording carries.
	Real []RealUse `json:"real,omitempty"`
	// Given is, under the proven wire, the values the test gave while it
	// was open (POST /agent/scope/given), in the order it gave them: in a
	// record, the givens its mapping keeps (MappedTestCase.Given).
	Given []GivenValue `json:"given,omitempty"`
	// SkippedReads is, under the proven wire, in a replay, the names of the
	// reads of tests the replay's gate skips (moved to the worker scope)
	// that answered the test's calls while it was open, in the order they
	// did, whatever its outcome. A replay that never loads the skipped
	// tests' recordings has no answer for those calls.
	SkippedReads []string `json:"skippedReads,omitempty"`
	// Claim, under the proven wire, makes this no test's window but a claim:
	// from Start on, the run's test process is the one that claimed it with
	// this key (POST /agent/instance), until the next claim. A call made
	// while no test is open belongs to the pool slice of that key (design
	// v14 §5.2).
	Claim string `json:"claim,omitempty"`
	// Workers is, on a test worker's claim, how many test workers its
	// process declared the run's framework runs at once
	// (InstanceReq.Workers); 0 on a single test process's claim.
	Workers int `json:"workers,omitempty"`
	// Refused, under the proven wire, makes this no test's window but a
	// refusal keploy made at Start (RunRefusal).
	Refused *RunRefusal `json:"refused,omitempty"`
	// Live and Mocked, under the proven wire, make this no test's window
	// but one row of where the run's calls to local listeners went
	// (LiveRow, MockedRow), first seen at Start.
	Live   *LiveRow   `json:"live,omitempty"`
	Mocked *MockedRow `json:"mocked,omitempty"`
}

// PoolKeyNone is the pool slice of calls made before any test process
// claimed the run, and the slice a pool mock recorded without a key serves
// (design v14 U21).
const PoolKeyNone = "-"

// ScopeTableResp is the answer to POST /agent/scope/table: Served names the
// fields of the table the agent applied that an older agent ignores
// ("series"). An older agent answers with none, and the CLI refuses it for
// a table that has one of them: it would serve every recording of a series
// once, and a slower replay's repeat would miss.
type ScopeTableResp struct {
	Status string   `json:"status"`
	Served []string `json:"served,omitempty"`
}

// ScopeTableServedSeries is ScopeTableResp.Served's name for
// ScopeTableReq.Series.
const ScopeTableServedSeries = "series"

// ScopeTableServedSources is ScopeTableResp.Served's name for
// ScopeTableReq.Sources.
const ScopeTableServedSources = "sources"

// ScopeTableServedSessionCalls is ScopeTableResp.Served's name for
// ScopeTableReq.SessionCalls.
const ScopeTableServedSessionCalls = "sessionCalls"

// ScopeTableServedOnce is ScopeTableResp.Served's name for
// ScopeTableReq.Once.
const ScopeTableServedOnce = "once"

// ScopeTableReq is the body of POST /agent/scope/table — the replay CLI hands
// the agent the per-test name→mock-names table (from mappings.yaml) so the
// runner's /agent/scope/begin calls can restrict the served pool per test.
type ScopeTableReq struct {
	Mappings map[string][]string `json:"mappings"`
	// SessionCalls hands the agent, under the proven switch, the session
	// calls the client declares (DeclaredSessionCalls): it installs them
	// before it stages the set (ScopeTableServedSessionCalls). nil leaves
	// the agent's as they are.
	SessionCalls *DeclaredSessionCalls `json:"sessionCalls,omitempty"`
	Root         string                `json:"root,omitempty"`
	Sets         map[string]SetTable   `json:"sets,omitempty"`
	// Pool is, under the proven switch, each key's pool slice: the names of
	// the mocks recorded while no test was open, by the key of the claim
	// then (PoolKeyNone for none, and for a mock recorded without a key).
	// omitzero: an empty pool ({}) is sent, and means "serve no pool mock
	// between tests"; only a nil one is left out (with the switch off).
	Pool map[string][]string `json:"pool,omitzero"`
	// Windows is, under the proven switch, the recorded window of every test
	// of the set, the gated ones included: what keploy test's staging sends
	// as MockFilterParams.RecordedWindows. keploy mock replay derives each
	// from the set's mappings (the test's recorded begin and its own
	// recordings), so the learn step tells a test's own recordings from
	// another test's (integrations.TestWindows). With the switch off,
	// keploy mock replay sends them too, derived the same way. Under either
	// switch the agent reads them for the run's place (models.RunPlace) as
	// RunWindows says: an answer recorded in a later test than its call is
	// written once the replay reaches that test. Absent from an older CLI
	// and from a set with no test: the agent then knows none.
	Windows []TestWindow `json:"windows,omitempty"`
	// Given is, under the proven switch, the values each test gave when it
	// was recorded (MappedTestCase.Given), by test ID: a replay's given is
	// bound with the recorded value of its variable, so the learn step and
	// the replay pair the two. Absent when no test gave any.
	Given map[string][]GivenValue `json:"given,omitempty"`
	// Worker is, under the proven switch, each key's worker scope as keploy
	// mock replay reads the set's mappings.yaml (Mapping.Worker): the names
	// of the key's pool slice that worker: lists. Unlike the rest of the
	// slice, which answers only while no test is open, they answer whether a
	// test is open or not, after the open test's own, each at most one
	// request in the staging, and no test is required to make them. A name
	// no slice of its key holds is not served. Absent from an older CLI:
	// worker: entries then answer between tests only, as the pool's.
	Worker map[string][]string `json:"worker,omitempty"`
	// Trails is, under the proven switch, the test each worker-scope
	// recording trails (MockEntry.Trails), by the recording's name: only
	// names Worker holds, each naming a test of Mappings. The learn step
	// reads the places that test's own list left the run as such a call's
	// own (learn.Trail). Absent when no entry trails a test, and from an
	// older CLI: every call then reads only its own test's places.
	Trails map[string]string `json:"trails,omitempty"`
	// Series is, under the proven switch, by series (MockEntry.Series), the
	// names of the worker-scope recordings a rule the user declared in
	// keploy.yml placed there, in placement order: only names Worker holds.
	// Every recording of one series answers one request with one answer.
	// Inside the windows each answers at most once, as the rest of Worker
	// does, until every recording of its series has; from then on the
	// series' last-placed recording answers each repeat of the request.
	// Between tests they answer again, as the rest of Worker does. Absent
	// when no rule placed any. The agent's answer to the table names it
	// (ScopeTableResp.Served) when it serves it; the CLI refuses an agent
	// that does not.
	Series map[string][]string `json:"series,omitempty"`
	// Once is, under the proven switch, the series of Series whose
	// recordings each answer once in the run (MockEntry.Once): in a test's
	// window or between tests, through any door, and never again, so no
	// last-placed recording answers a repeat and a second call of the
	// request misses. Only ids Series holds. Absent when no series is once.
	// The agent's answer to the table names it (ScopeTableResp.Served) when
	// it serves it; the CLI refuses an agent that does not: an older agent
	// would answer the request again and again.
	Once []string `json:"once,omitempty"`
	// Sources is, under the proven switch, by recording name, the sources
	// rules the user declared in keploy.yml give fields of the recording's
	// request (MockEntry.Sources): only names the agent holds. The learn
	// step decides such a field by its source where learning alone could
	// not tell which source the value has. Absent when no rule declares
	// one. The agent's answer to the table names it
	// (ScopeTableResp.Served) when it learns by it, and refuses a source
	// of a kind it does not know (DeclaredSource.Check); the CLI refuses an
	// agent that does not name it.
	Sources map[string][]DeclaredSource `json:"sources,omitempty"`
	// TimeForm, under the proven switch, turns on the learn step's time
	// default (learn.Input.TimeForm): a changed time passes with any value
	// of the type and form it was recorded in. A caller that sets
	// MockCmd.TimeForm (keploy's T2 commands, unless keploy.yml asks for
	// strict times) sends it; every other caller sends none. An agent that
	// cannot take it decides times by the clock checks alone, as with none:
	// it refuses more, never passes more.
	TimeForm bool `json:"timeForm,omitempty"`
	// RepeatReads is, under the proven switch, each test's repeated reads
	// by test ID, as whatever names them for the replay named them
	// (mock.RegisterRepeatReadNamer): recordings of one read the test made
	// at least twice, every time with one answer. Exact serving answers
	// such a read once more than recorded, and does not charge one of its
	// recordings left unmade, when the recordings prove it
	// (TestModeInfo.RepeatRead). Absent when no test has one: every test
	// is then served its exact count.
	RepeatReads map[string][]RepeatRead `json:"repeatReads,omitempty"`
	// NotRequired is, under the proven switch, by test ID, the names of the
	// test's own list (Mappings) that keploy's judging marked served, not
	// required (MockEntry.NotRequired): each answers that test as its other
	// recordings do, and the test is not charged when its call is not made.
	// An agent that cannot take it refuses a table that has one. Absent
	// when no entry is marked.
	NotRequired map[string][]string `json:"notRequired,omitempty"`
	// SkippedReads is, under the proven switch, the names of Worker that
	// keploy mock replay moved there from the tests its gate skips: reads
	// the app made once and kept (an HTTP GET, HEAD or OPTIONS a test
	// recorded), made now in the window of whichever test runs first. Each
	// answers at most one request in the staging's windows, as the rest of
	// Worker does, and also a request one more than the open test's own
	// recordings of it, which the rest never answers: so a read answers at
	// most as many requests in the windows as the skipped test recorded it.
	// Each name maps to the skipped test that lists it, which a test's
	// extra-call line names (UnmatchedCall.SkippedReads). Absent from an
	// older CLI and when the gate skips no test.
	SkippedReads map[string]string `json:"skippedReads,omitempty"`
	// Background is, under the proven switch, the names of the set's
	// background recordings, the calls the application made on its own
	// rather than for a test's request: its mappings.yaml worker: mocks,
	// then its startup: mocks, each a pool slice holds, as keploy test's
	// staging names them (MockFilterParams.BackgroundMocks). The agent's
	// staging hands them to the proxy read-only, served or not, so a parser
	// can tell a miss is one more run of one of them
	// (MockMismatchReport.Background): listed, it counts against no test.
	// No call is served differently for it. The reads keploy mock replay
	// moved to Worker from the tests its gate skips (SkippedReads) are none
	// of them: they are tests' calls. Absent from an older CLI and from a
	// set with none: every miss stays its test's.
	Background []string `json:"background,omitempty"`
	// StartupRules is true when the set's mappings.yaml carries at least one
	// worker: entry placed by a declared kind: background rule with
	// startup: true (MockEntry.Rule != "" && MockEntry.Startup). Plain
	// recorded startup: entries do not set this flag.
	StartupRules bool `json:"startupRules,omitempty"`
}

// RepeatRead is one repeated read of a test (ScopeTableReq.RepeatReads): its
// name, which keploy says when it answers it once more, and the names of the
// test's own recordings of it, in recorded order.
type RepeatRead struct {
	Name  string   `json:"name"`
	Mocks []string `json:"mocks"`
}

// TestBeginsReq is the body of POST /agent/replay/clock, which only the keploy
// CLI sends: when each test of the replayed recording began
// (MappedTestCase.At), by test name. Under the proven switch the agent moves
// the clock of the run's processes to a test's begin while the test is open,
// and back to the run's start time after it (design v14 §3.4).
type TestBeginsReq struct {
	Begins map[string]time.Time `json:"begins"`
	// Real is, by test, the mock.real destinations its recording lists: such
	// a test runs on the real clock, not at its recorded begin (design v14
	// §3.4, F3). Absent when no test lists any.
	Real map[string][]string `json:"real,omitempty"`
	// Seeds is, by test, the seed its recording kept for its browser's
	// random numbers (MappedTestCase.Seed): a begin that asks for one is
	// answered it (ScopeBeginResp.Seed). Absent when no test kept one.
	Seeds map[string]string `json:"seeds,omitempty"`
	// Cases is, by test, the requests its client test sent the application
	// in its recording, in the order it sent them (MappedTestCase.Cases, each
	// read from its test case): under the proven switch the agent pairs each
	// request of the test that reaches the application with one of them, as
	// an earlier place of the test's calls (learn.Tracker.Incoming). Absent
	// when no test's recording kept its requests.
	Cases map[string][]ClientCase `json:"cases,omitempty"`
}

// ClientCase is one request a client test sent the application in its
// recording: its test case's name and its request as recorded, and each
// variable of the test bound at that request (MappedTestCase.Variables,
// CaseBind): a replay binds it from the request of the test that pairs with
// this one, before the application is given it.
type ClientCase struct {
	Name  string           `json:"name"`
	Req   HTTPReq          `json:"req"`
	Binds []ClientCaseBind `json:"binds,omitempty"`
}

// ClientCaseBind is one variable a client test case's request binds: its
// name, its recorded value, and its place in the request (CaseBind's place,
// in the grammar of a MockVariable's places).
type ClientCaseBind struct {
	Name     string `json:"name"`
	Recorded string `json:"recorded"`
	Place    string `json:"place"`
}

type SetTable struct {
	Boots  map[string][]string `json:"boots,omitempty"`
	Tests  map[string][]Owned  `json:"tests,omitempty"`
	Runner []string            `json:"runner,omitempty"`
	Start  time.Time           `json:"start,omitzero"`
}

type Owned struct {
	Name  string `json:"name"`
	Start string `json:"start,omitempty"`
}

// ErrMockStatsUnsupported reports that an agent cannot answer /agent/mock/stats
// at all — it predates the route, or its service does not implement the reader.
// It lives here, not in the HTTP client, so the replay service can recognise the
// condition without importing the concrete client it otherwise reaches only
// through its Instrumentation interface.
//
// Callers must treat it as "unknown", never as "no mocks stored": a caller that
// conflates the two reads an unreportable agent as a replaced one.
var ErrMockStatsUnsupported = errors.New("agent cannot report mock stats")

// ErrNoMappingStream is what GetMappings returns for an agent that predates
// test-mock mappings (keploy #3715): it has no /mappings route, so there is no
// mapping stream at all, and a recording goes on without one. It is not a
// failure, and not a stream the agent ended: a recorder that takes it for
// either says a loss that never happened.
var ErrNoMappingStream = errors.New("this keploy agent has no mapping stream")

// ErrScopeGateUnsupported is returned for an agent that cannot gate which
// tests run (one that predates POST /agent/replay/gate).
var ErrScopeGateUnsupported = errors.New("agent cannot gate which tests run")

// ColdCacheNotice describes one once-per-set cold-cache READ fallback
// answered from a start-up, between-test, or other-test recording.
type ColdCacheNotice struct {
	Kind        Kind   `json:"kind"`
	CallShape   string `json:"callShape"`
	OwnerTest   string `json:"ownerTest,omitempty"`
	ServingTest string `json:"servingTest,omitempty"`
	MockName    string `json:"mockName,omitempty"`
	Message     string `json:"message"`
}

// MockStats is the body of GET /agent/mock/stats — a non-draining snapshot of
// the mock session for the runner or the CLI end-of-run summary.
type MockStats struct {
	Loaded   int `json:"loaded"`
	Consumed int `json:"consumed"`
	Missed   int `json:"missed"`
	// InFlight is the number of outbound dependency calls currently in flight
	// in the proxy when this snapshot was read. Only populated when
	// InFlightCounted is true; zero when InFlightCounted is false means
	// in-flight calls are not tracked, not that none are in flight.
	InFlight int `json:"inFlight,omitempty"`
	// ActivityCounted says this agent populates Consumed and Missed on
	// /agent/mock/stats. False from an older agent that reports Loaded only.
	ActivityCounted bool `json:"activityCounted,omitempty"`
	// InFlightCounted says this agent tracks in-flight outbound calls and
	// populates InFlight on /agent/mock/stats. False when the proxy does not
	// retain accepted connections for in-flight tracking (for example, default
	// replay with KEPLOY_PROVEN unset and settle-reads off).
	InFlightCounted bool `json:"inFlightCounted,omitempty"`
	// SeriesCounted says the agent counts the calls in tests each series of
	// a declared rule (ScopeTableReq.Series) answered past its recorded
	// count, in SeriesRepeats. False from an agent that does not: its
	// SeriesRepeats is no count, not a count of none.
	SeriesCounted bool `json:"seriesCounted,omitempty"`
	// SeriesRepeats is, by series, how many calls in the current staging's
	// tests the series' last-placed recording answered past the series'
	// recorded count. A series with none is left out.
	SeriesRepeats map[string]int64 `json:"seriesRepeats,omitempty"`
	// ColdCacheCounted says this agent tracks cold-cache READ fallback
	// recordings and populates ColdCacheServed and ColdCacheNotices.
	ColdCacheCounted bool `json:"coldCacheCounted,omitempty"`
	// ColdCacheError is non-empty when an agent that tracks cold-cache READs
	// could not read them from its proxy (for example, no active mock manager).
	// Empty when read cleanly or on an older agent without cold-cache tracking.
	ColdCacheError string `json:"coldCacheError,omitempty"`
	// ColdCacheServed lists every recording name that answered a cold-cache
	// READ in the current set (unbounded by any notice cap, never counted as
	// consumed). --remove-unused-mocks retains every name listed here.
	ColdCacheServed []string `json:"coldCacheServed,omitempty"`
	// ColdCacheNotices lists the deduplicated cold-cache READ notices for the
	// current set's report and console output.
	ColdCacheNotices []ColdCacheNotice `json:"coldCacheNotices,omitempty"`
	// ColdCacheCrossTest lists per-test cross-test cold-cache READ hits
	// (ServingTest != OwnerTest, excluding startup and between-tests
	// recordings) so replay hooks can refuse noise learning when an own
	// recording of the same kind and call shape stayed unused.
	ColdCacheCrossTest []ColdCacheNotice `json:"coldCacheCrossTest,omitempty"`
}

type SetMocksReq struct {
	Filtered   []*Mock `json:"filtered"`
	UnFiltered []*Mock `json:"unFiltered"`
}

type StoreMocksReq struct {
	Filtered   []*Mock `json:"filtered"`
	UnFiltered []*Mock `json:"unFiltered"`
}

const StoreMocksStreamContentType = "application/x-gob-stream"

// MockStreamMinAgentVersion is the first keploy release whose agent takes the
// /storemocks stream (keploy #4327). Keploy Enterprise's first agent image built
// on it is v3.5.76.
const MockStreamMinAgentVersion = "v3.5.85"

// ErrAgentPredatesMockStream is the /storemocks failure of an agent older than
// MockStreamMinAgentVersion. Such an agent reads the body as one StoreMocksReq,
// fails on the MockStreamHeader that opens the stream, and answers 400 with an
// AgentResp whose error it cannot encode, so the reply holds a type and no
// value. Nothing this side sends makes it take the mocks, and the legacy
// single-shot framing it reads is gone (it held the whole corpus in memory), so
// the agent has to be upgraded. A caller that knows which agent it is talking
// to (k8s-proxy knows the image of the replay pods it made) names it.
var ErrAgentPredatesMockStream = errors.New("the agent is older than keploy " + MockStreamMinAgentVersion +
	" and cannot take the streamed mocks; upgrade the agent image to the version of the keploy that runs the replay")

// MockStreamEncodingZstd is the Content-Encoding of a zstd-compressed /storemocks
// stream. An agent that can decode it says so with "Accept-Encoding: zstd" on its
// /health response (RFC 7694), and the client compresses only for such an agent:
// an older one would read the compressed bytes as gob and fail the upload.
const MockStreamEncodingZstd = "zstd"

// MockStreamZstdWindow is the zstd window both ends of a /storemocks stream use.
// The client encodes with it and the agent refuses a stream that needs more, so
// a stream cannot make the agent allocate more than this for its window.
const MockStreamZstdWindow = 8 << 20

// MockStreamHeader is the first gob value on a /storemocks body; the counts
// pre-size the agent's slices and split the following mocks into filtered then
// unfiltered.
type MockStreamHeader struct {
	FilteredCount   int `json:"filteredCount"`
	UnfilteredCount int `json:"unfilteredCount"`
}

// StoreMocksProtocolHeader is advertised on GET /agent/health to negotiate
// chunked, resumable mock uploads. Clients fall back to legacy single-stream
// POST /agent/storemocks when an older agent omits this header.
const (
	StoreMocksProtocolHeader    = "X-Keploy-StoreMocks-Protocol"
	StoreMocksProtocolBatchedV1 = "batched-v1"
)

// AgentProxyPortHeader and AgentDNSPortHeader report the proxy TCP port and
// DNS TCP/UDP port the agent actually bound on GET /agent/health. Because the
// agent binds and holds these sockets itself and moves off a taken port
// atomically, the CLI learns the final ports from the health response without
// ever probing and releasing ports ahead of time.
const (
	AgentProxyPortHeader = "X-Keploy-Proxy-Port"
	AgentDNSPortHeader   = "X-Keploy-DNS-Port"
	// AgentNoCAHeader is returned with 204 No Content on GET /ca when the
	// agent is recording TLS via an in-process no-CA capture tap (zero MITM
	// CA generated or installed).
	AgentNoCAHeader = "X-Keploy-No-CA"
	// AgentSkipJavaTrustStoreHeader is returned with 200 OK on GET /ca when
	// the agent uses an in-process tap for JVM TLS during record mode while
	// still serving its ephemeral in-memory CA for env-trusting runtimes
	// (Node.js, Python, Go, Cargo). The native client skips creating a per-run
	// Java truststore and leaves JAVA_TOOL_OPTIONS untouched for trust.
	AgentSkipJavaTrustStoreHeader = "X-Keploy-Skip-Java-TrustStore"
)

// StoreMocksBeginReq opens a staged batched mock upload session on the agent.
type StoreMocksBeginReq struct {
	FilteredCount   int    `json:"filteredCount"`
	UnfilteredCount int    `json:"unfilteredCount"`
	AppID           uint64 `json:"appId,omitempty"`
}

// StoreMocksBeginResp is the agent's JSON reply to POST /agent/storemocks/begin.
// Fields are declared explicitly (rather than embedding AgentResp) so
// AgentResp's custom UnmarshalJSON does not swallow StagingID.
type StoreMocksBeginResp struct {
	ErrorMsg  string `json:"error,omitempty"`
	IsSuccess bool   `json:"isSuccess"`
	StagingID string `json:"stagingId,omitempty"`
}

// MockBatchHeader is the first gob value on a POST /agent/storemocks/batch
// body, identifying the batch sequence number and how many gob Mock frames
// follow it.
type MockBatchHeader struct {
	Seq   int
	Count int
}

// StoreMocksBatchResp is the agent's JSON reply to POST /agent/storemocks/batch.
type StoreMocksBatchResp struct {
	ErrorMsg    string `json:"error,omitempty"`
	IsSuccess   bool   `json:"isSuccess"`
	StagingID   string `json:"stagingId,omitempty"`
	Seq         int    `json:"seq"`
	ExpectedSeq int    `json:"expectedSeq,omitempty"`
	Ingested    int    `json:"ingested,omitempty"`
}

type MockFilterParams struct {
	AfterTime time.Time `json:"afterTime,omitempty"`
	// ExactMapping makes MockMapping the test's whole recording even when
	// it is empty: a test recorded with no call is served no per-test mock,
	// only the reusable tier. Without it an empty mapping means "none
	// supplied", which leaves the whole pool armed.
	ExactMapping bool `json:"exactMapping,omitempty"`
	// ExactMatching arms strict exact matching on the proxy's mock store
	// without installing a single-worker exactView, so keploy mock replay
	// enforces strict matching across all parsers while keeping its own
	// pool, scope, and parallel-worker lifecycle intact.
	ExactMatching bool `json:"exactMatching,omitempty"`
	// FirstRecordedTestStart is the request time of the EARLIEST RECORDED test
	// in the set being staged, which the replayer knows because it loads test
	// cases sorted by request timestamp. The agent seeds the manager's
	// startup-init cutoff from it so that cutoff follows the set's recorded
	// shape rather than whichever test happens to fire first — a --test-sets
	// selection, an ignored test or the streaming deferral otherwise leave it
	// late, and mocks from a test that never runs get served as bootstrap.
	// Zero means "not supplied"; the cutoff then falls back to the fired
	// windows, which is the pre-existing behaviour.
	FirstRecordedTestStart time.Time `json:"firstRecordedTestStart,omitempty"`
	// RecordedWindows is the [request, response] window of EVERY recorded test
	// of the set being staged, the unselected and ignored ones included. Sent
	// on the staging call only, beside FirstRecordedTestStart; the agent
	// applies it through the proxy's optional SeedRecordedWindows capability,
	// so traffic the test windows do not pace by themselves (a broker's server
	// push, and what the application publishes while handling it) can be
	// released by the recorded window it belongs to (models.WindowSchedule).
	// Empty means "not supplied": everything is then released at once, which
	// is the pre-existing behaviour.
	RecordedWindows []TestWindow `json:"recordedWindows,omitempty"`
	BeforeTime      time.Time    `json:"beforeTime,omitempty"`
	MockMapping     []string     `json:"mockMapping,omitempty"`
	UseMappingBased bool         `json:"useMappingBased"`
	// BackgroundMocks names the set's background recordings: its
	// mappings.yaml worker: and startup: mocks, the calls the application
	// made on its own rather than for a test's request. Sent on the staging
	// call only, beside RecordedWindows, under either switch. The agent
	// hands them to the proxy read-only, served or not, each with its
	// recorded span (BackgroundRecording), through the optional
	// BackgroundRecordingsSeeder capability, so a parser can tell a miss is
	// one more run of one of them (MockMismatchReport.Background). No test
	// is served differently for it. Empty: the set has none, and every miss
	// stays its test's.
	BackgroundMocks []string `json:"backgroundMocks,omitempty"`
	// DeriveBackgroundFromWindows, when true alongside empty BackgroundMocks
	// and non-empty RecordedWindows (outside ExactStaging), tells the agent to
	// derive outside-window recordings from RecordedWindows via
	// DeriveWindowMappings as the set's background recordings. Set explicitly
	// by the replayer only when mappings.yaml does not exist (GetMapping
	// returned nil, nil) and no CLI exact plan was built — for example round-1
	// DaemonSet auto-replay before mappings.yaml is written. False when an
	// explicit mappings.yaml exists (even with empty worker:/startup:) or
	// under an exact plan, so explicit files are never overridden.
	DeriveBackgroundFromWindows bool `json:"deriveBackgroundFromWindows,omitempty"`
	// AppendDerivedBackground, when true alongside DeriveBackgroundFromWindows
	// and non-empty BackgroundMocks (outside ExactStaging), tells the agent to
	// keep the explicit BackgroundMocks entries and append capped outside-window
	// derived background recordings (up to the derived entry/byte caps). Used
	// for source: keploy-test mappings so hand/curated worker entries stay
	// explicit while outside-window recordings stay bounded.
	AppendDerivedBackground bool `json:"appendDerivedBackground,omitempty"`
	// StartupMocks names, of BackgroundMocks, the set's plain startup:
	// mocks (BackgroundRecording.Startup): made before the first test and
	// covered by no declared rule. Under the proven switch alone: keploy
	// mock replay's agent sets it from the set's scope table, and keploy
	// test's staging call from its mappings.yaml, each as the set's
	// startup: mocks less its worker scope (a startup: true rule's
	// recording is placed in worker:, as is one learned between tests).
	// The agent marks only those of a kind a user can declare a call of
	// (StartupDeclarable), and leaves out one a keploy.yaml sessionCalls
	// entry names exactly. Empty: every background recording is the
	// background's in a test's window too, as before.
	StartupMocks []string `json:"startupMocks,omitempty"`
	// WorkerRuleMocks names the set's Mapping.Worker entries marked by
	// worker-mock rules (which BackgroundMocks excludes because they are
	// served as session mocks in non-proven mode). Sent on the staging call
	// only so MockManager knows the complete explicit Mapping.Worker +
	// Mapping.Startup name set for the Pass-1 guarded absent-header fallback.
	WorkerRuleMocks []string `json:"workerRuleMocks,omitempty"`
	// SessionCalls hands the agent, on the staging call under the proven
	// switch, the session calls the client declares (DeclaredSessionCalls):
	// it installs them before it marks or stages the set's recordings. nil
	// leaves the agent's as they are.
	SessionCalls *DeclaredSessionCalls `json:"sessionCalls,omitempty"`
	// AgentOwnsConsumed, when true, tells the agent to apply filterOutDeleted
	// from its OWN persistent consumption history instead of the
	// TotalConsumedMocks map the client would otherwise re-send every testcase
	// (which is O(testcases^2) marshaling). Default false = legacy behaviour.
	AgentOwnsConsumed  bool                 `json:"agentOwnsConsumed,omitempty"`
	TotalConsumedMocks map[string]MockState `json:"totalConsumedMocks,omitempty"`
	// ConsumedRewinds is how many times keploy test rewound the set's
	// consumed history for a retry cycle (ConsumedHistory.RewoundTo) to
	// reach the history this filter is built from, whether or not the map is
	// sent. Every keploy test filter carries it, exact serving's too. A
	// change of it starts a pass over the set again, at the window the call
	// sets, even one at the start the last pass ended in (the agent's
	// integrations.WindowRewindCounter), and a higher one starts a new pass
	// of the manager's once-claims (integrations.MockMemDb.ClaimOnce). Zero
	// for a set's own history, and from a client that predates it.
	ConsumedRewinds uint64 `json:"consumedRewinds,omitempty"`
	// ConsumedHistory, when set, is the history TotalConsumedMocks is the live
	// map of (ConsumedHistory.Map). It lets the client send an agent that
	// already holds an earlier state of it only the entries written since
	// (ConsumedSync), instead of the whole history at every test. Never on
	// the wire.
	ConsumedHistory *ConsumedHistory `json:"-"`
	// ConsumedRegion names the per-test mocks of the set: the only ones whose
	// entries an agent that reads the history for per-test mocks only
	// (ConsumedScopeHeader) is sent, when it is sent the whole history. Never
	// on the wire.
	ConsumedRegion map[string]struct{} `json:"-"`
	// StrictMockWindow controls whether out-of-window non-config mocks are
	// dropped rather than being promoted into the cross-test config pool.
	// Default TRUE (see config.Test default) — out-of-window per-test
	// mocks get dropped, eliminating cross-test bleed. Prepared
	// statements replay correctly under strict via LifetimeConnection
	// (per-connID pool). Set false to fall back to legacy lax behaviour
	// for older recordings that rely on implicit cross-test sharing.
	// The process-wide env override KEPLOY_STRICT_MOCK_WINDOW is OR-ed
	// in: an enabling value forces strict; an explicit disabling value
	// ("0") forces strict off regardless of the per-call flag.
	StrictMockWindow bool `json:"strictMockWindow,omitempty"`
	// ExactStaging marks the agent's own staging of keploy mock replay, which
	// asks for the strict window's staging load (StrictMockWindow) but is no
	// user's strict window: the strict window's notice, about keploy test's
	// per-test windows, is not printed for it. Never on the wire.
	ExactStaging bool `json:"-"`

	// Variables are the test variables the test's own request carries (its
	// test case's template values), under the proven switch: a mock filter
	// starts a test, and the agent binds these as the test begins, so a
	// dependency call that uses one is asserted to send that value. Empty for
	// every other caller.
	Variables []VariableBinding `json:"variables,omitempty"`

	// Exact makes the call keploy test's exact serving, under the proven
	// switch (design v14 §5.2): the agent stages nothing per test, and
	// serves each test case exactly its own mocks. nil for every other
	// caller, and always without the switch.
	Exact *ExactServing `json:"exact,omitempty"`

	// TestRequest is, on the filter that opens a test case in record's full
	// round (the learn step's round, under the proven switch), the test
	// case's own request: what the application was given before any call
	// of the test. The agent's learn step reads it as the test's earliest
	// place: a value the application took from it (a part of it, the next
	// of the slots it lists picked by its clock) is refused, never learned
	// as noise. nil for every other caller. An agent that reads it says so
	// in its answer (TestRequestReadHeader); one that predates it ignores
	// it, and the replay then keeps none of what that agent learned as noise
	// for the test (its request was not read). An agent that has it reads a
	// filter that opens a test case without it (a keploy older than its
	// agent) as a request it could not read, and refuses every value that
	// changed in the test.
	TestRequest *TestRequest `json:"testRequest,omitempty"`

	// OpenTestRequest carries the open test case's inbound request (recorded
	// and as sent) for exact-mode origin indexing whenever keploy test opens a
	// test case outside the learning round (when TestRequest is nil). Older
	// agents ignore this omitempty field cleanly without altering
	// BeginsTestVariables or TestRequestReadHeader accounting.
	OpenTestRequest *TestRequest `json:"openTestRequest,omitempty"`

	// LearnEnded is set, in record's full round (the learn step's round,
	// under the proven switch), on every filter of a test set's cycle after
	// its first: keploy replay's mock-consistency retry cycles
	// (config.RetryPassing) run the passing test cases again, test-1 after
	// test-N, so recorded order is no longer replay order there. The agent's
	// learn step then decides no request and pairs none until the next
	// set's staging: such a cycle is served as keploy test serves (exact
	// serving), with what the first cycle learned on the recordings
	// (Learned), judged, and learns nothing. What the set's first cycle
	// learned is what the replay keeps.
	// false on a set's staging and on each filter of its first cycle. The
	// agent keeps it ended for the rest of the set, whatever a later filter
	// says: only the next set's staging takes the learn step back up. The
	// agent's answer does not say it took it: an agent that ignored it would
	// learn on, but no released keploy agent has the learn step, so every
	// agent that learns is one that reads it.
	LearnEnded bool `json:"learnEnded,omitempty"`

	// Learned is, in record's full round, what the replay keeps of what its
	// test set's first cycle learned (the states of the mocks it consumed
	// that carry learned noise, variables or binds), sent once, with
	// LearnEnded, on the pool filter before the set's first retry cycle. The
	// agent serves every recording of the set from then on with it merged
	// (learn.KeptLearning), as the recording carries it once persisted: a
	// test that passed in the first cycle only through drift its learn step
	// learned is judged the same way in the retry cycles, never failed for
	// learning they do not take. It holds for the rest of the set: the next
	// set's mocks come without it. The agent refuses it on a filter without
	// LearnEnded (the learn step would read learned recordings as recorded).
	// nil on every other filter.
	Learned []MockState `json:"learned,omitempty"`

	// AbsentPropagatedHeaders maps lowercased header names to the open test's
	// normalized incoming request header value for propagated headers eligible
	// for absent-header excusal when a customer -javaagent was dropped.
	// Only valid on filters that open a test (BeginsTestVariables == true);
	// refused with 422 on staging or pool calls.
	AbsentPropagatedHeaders map[string]string `json:"absentPropagatedHeaders,omitempty"`

	// AbsentHopMintedHeaders maps lowercased header names to the open test's
	// normalized recorded response header value for hop-minted headers eligible
	// for value-checked absent-header excusal.
	// Only valid on filters that open a test (BeginsTestVariables == true);
	// refused with 422 on staging or pool calls.
	AbsentHopMintedHeaders map[string]string `json:"absentHopMintedHeaders,omitempty"`

	// AbsentMintedAgentKeys lists lowercased header names eligible for key-only
	// absent-header excusal (dropped-agent catalog or record-time universal
	// outgoing minted agent keys). Protected headers (IsProtectedAbsentHeader)
	// are always refused fail-closed.
	// Only valid on filters that open a test (BeginsTestVariables == true);
	// refused with 422 on staging or pool calls.
	AbsentMintedAgentKeys []string `json:"absentMintedAgentKeys,omitempty"`

	// OpenTestID identifies the test case opened by this filter (used to
	// attribute per-test absent-header-name excusals in MockManager without
	// relying on cumulative consumed-mock state).
	OpenTestID string `json:"openTestId,omitempty"`

	// ExcusedAbsentHeaderNames lists lowercased outgoing header names excused
	// for absence during the currently open test only (evaluated after Rule 1
	// and envrewrite; Rule 1/2/3 refusals are final). Names refused by the
	// registered AbsentHeaderNamePolicy (AllowsAbsentHeaderName, which refuses
	// every name fail-closed when unset) are dropped with a warning at the
	// agent route and are always refused fail-closed by MockManager.
	// Only valid on filters that open a test (BeginsTestVariables == true);
	// refused with 422 on staging or pool calls.
	ExcusedAbsentHeaderNames []string `json:"excusedAbsentHeaderNames,omitempty"`

	// TolerateAbsentHeaderKeys opts the currently open test into the Pass-1
	// guarded absent-header-key fallback tier in lax mode (off by default).
	// Never applies in KEPLOY_PROVEN=1, Pass 2 (ModeVerification), or when no
	// test is open. Only valid on filters that open a test
	// (BeginsTestVariables == true); refused with 422 on staging or pool calls.
	TolerateAbsentHeaderKeys bool `json:"tolerateAbsentHeaderKeys,omitempty" yaml:"tolerateAbsentHeaderKeys,omitempty"`
}

// HasAbsentAgentHeaders reports whether p carries any absent agent-header
// excusal rules (propagated, hop-minted, minted agent keys, per-test excused
// absent header names, or Pass-1 absent-header-key tolerance).
func (p MockFilterParams) HasAbsentAgentHeaders() bool {
	return len(p.AbsentPropagatedHeaders) > 0 ||
		len(p.AbsentHopMintedHeaders) > 0 ||
		len(p.AbsentMintedAgentKeys) > 0 ||
		len(p.ExcusedAbsentHeaderNames) > 0 ||
		p.TolerateAbsentHeaderKeys
}

// TestRequest is a keploy test case's own request, as the filter that opens
// it in record's full round carries it to the agent (MockFilterParams): each
// part as recorded and as keploy test sends it in this run (with its
// template values), or why keploy could not read it.
type TestRequest struct {
	// Test is the test case's name.
	Test string `json:"test"`
	// Parts are the request's parts, in a stable order: "url", each header
	// as "header.<name>", "body", each form field as "form.<key>".
	Parts []TestRequestPart `json:"parts,omitempty"`
	// Unread says why keploy could not read the request (a test case of a
	// kind it reads no request of, a body kept apart from the test case),
	// "" when it could. A request keploy could not read has no parts.
	Unread string `json:"unread,omitempty"`
	// RecordedAt is when the test case's request reached the application
	// in its recording, the instant keploy test's begin moves the app's
	// clock to: where the test began in its recording, which the learn step
	// reads its calls' windows from too (learn.Tracker.GiveRequest).
	// Zero where the recording holds none, or from a keploy older than its
	// agent: the windows then start at each call's previous call alone.
	RecordedAt time.Time `json:"recordedAt,omitzero"`
	// RawFormBody carries HTTPReq.RawFormBody for the recorded request: true
	// when an exact "application/x-www-form-urlencoded" recording was captured
	// raw on the wire, false for legacy pre-decoded recordings and non-exact-CT
	// requests.
	RawFormBody bool `json:"rawFormBody,omitempty"`
}

// TestRequestPart is one part of a test case's request, as recorded and as
// sent in this run.
type TestRequestPart struct {
	Name     string `json:"name"`
	Recorded string `json:"recorded"`
	Sent     string `json:"sent"`
}

// ExactServing is what a keploy test filter asks of exact serving, under the
// proven switch.
type ExactServing struct {
	// Stage is the set's staging call: the agent stages every mock of the
	// set once (the rest of the filter says how, as without exact serving),
	// then serves Pool between test cases.
	Stage bool `json:"stage,omitempty"`
	// Pool is, on the staging call, the set's pool: every mock no test
	// case's mapping lists. It answers between test cases, beside the
	// protocol-phase mocks.
	Pool []string `json:"pool,omitempty"`
	// Test opens this test case, which owns the data-plane mocks of Owned
	// (its mapping). Without Stage, an empty Test serves the pool again.
	Test  string   `json:"test,omitempty"`
	Owned []string `json:"owned,omitempty"`
	// PreSend, when set on a test-opening call (Test != ""), installs Test's
	// view in a pre-send state until keploy test calls ReleaseExactTest right
	// before sending Test's request. While held (or for any call whose arrival
	// is proven before ReleaseExactTest's NotBefore), calls are served from
	// the ended test's leftovers and the pool rather than Test's own
	// recordings, and unmatched calls are reported as between-tests.
	// PreSendKeep lists optional in-flight background recording names that may
	// remain answerable in the pre-send pool. An older agent ignores both.
	PreSend     bool     `json:"pre_send,omitempty"`
	PreSendKeep []string `json:"pre_send_keep,omitempty"`
	// Ahead is, on a call that serves the pool (no Test), the mocks of the
	// next test case's mapping that were in flight when it began: recorded
	// in the gap before its window, answered once it had begun
	// (models.WindowSchedule.InFlightInto). They answer between test cases,
	// each at most once, as that test case's own: one answered then counts
	// as answered when it opens. An agent that predates it ignores it.
	Ahead []string `json:"ahead,omitempty"`
	// Trailing is, on a call that serves the pool (no Test), the eligible
	// unused recording names of the test case that just ended, kept strictly
	// separate from Ahead so parsers never expose ended-test recordings to
	// mark-based or single-slot fallback. Each answers at most once in the
	// gap (or pre-send pool) via exactClaims and is never carried into the
	// next test.
	Trailing []string `json:"trailing,omitempty"`
	// Worker is, on the staging call, the set's worker scope
	// (Mapping.Worker): the mocks no test case owns, each with its place
	// (MockEntry.Place). The agent stages them with the pool, and each
	// answers from its place in the set's run on (once the run has reached
	// the test case it is placed after, see Order; from the start for an
	// empty place), whether a test case is open or not, after the open test
	// case's own, at most one request in the staging.
	Worker []MockEntry `json:"worker,omitempty"`
	// Order is, on the staging call, every test case of the set in the order
	// the run takes them up: recorded order, with the streaming test cases
	// (which the replay runs after the rest) last. It holds the ones the run
	// will not open too: those a --testcase selection leaves out, quarantined
	// or ignored ones, and those refused or failed unsent. When a test case
	// opens, the run has passed every test case before it in Order, opened
	// or not, so the worker-scope mocks placed after any of them answer from
	// then on: a place at a test case the run skipped is reached all the
	// same. A test case after the open one in Order is not passed until a
	// later one opens or a pass of the run ends (Passed), and a test case
	// that is not in Order is reached only as it opens. An agent that
	// predates it ignores it and reaches a place only when its test case
	// opens: a worker mock placed at a skipped test case then answers no
	// call, as before.
	Order []string `json:"order,omitempty"`
	// Passed is, on a call that serves the pool (no Stage, no Test), how
	// many test cases of Order, from its start, the run has passed. The
	// replay sends it as a pass of the set's run ends: its main loop (the
	// test cases before the streaming ones, or all of Order when no
	// streaming pass follows), and its streaming pass (all of Order). So a
	// test case the run skipped after the last one it opened (a quarantined
	// last test case, a --testcase selection that ends before the set does,
	// a skipped one before the streaming pass) reaches the worker-scope
	// mocks placed after it, for the calls the application makes after its
	// last test case. One no greater than what the run has passed already
	// passes nothing more, and one greater than Order's length passes all
	// of it. An agent that predates it ignores it and serves the pool
	// again: a place at a test case skipped after the last one opened then
	// answers no call, as before.
	Passed int `json:"passed,omitempty"`
	// Concurrent is, on a call that opens a test case (Test), the
	// recordings it may answer with beside Owned: those recorded while its
	// request and other tests' requests were open together, which keploy
	// record's full round shares between those tests (Mapping.Groups). Each
	// answers at most once in the staging, for whichever of those tests
	// makes its call first, and is never required of the test. Owned answer
	// before them. Sent only to an agent that says it serves them
	// (ExactConcurrentHeader); an agent that predates it ignores it.
	Concurrent []string `json:"concurrent,omitempty"`
	// Background names, on the staging call, the rules the set's background
	// (Worker and Pool) is served by: RecordedWithS12Routing for the background rules, which
	// the replay sends only for a set marked so (Mapping.RecordedWith), under
	// the proven switch, in a build whose judging enables them
	// (replay.RegisterS12Serving); empty for today's. An agent that predates
	// it ignores it, and serves by today's rules: never looser.
	Background string `json:"background,omitempty"`
	// Owners maps each test-owned recording name to its owning test case ID on
	// the staging call. Absent on staging calls from older strict replayers,
	// in which case ColdCacheReadPool returns ok=false (fail-closed).
	Owners map[string]string `json:"owners,omitempty"`
	// OwnersFromMappingFile reports whether Owners came from an explicit
	// mappings.yaml file rather than window-derived ownership.
	OwnersFromMappingFile bool `json:"ownersFromMappingFile,omitempty"`
	// OwnerOrder lists all test case IDs of the set in recorded order on the
	// staging call (even when Order is omitted because no worker-scope mock
	// carries a Place).
	OwnerOrder []string `json:"ownerOrder,omitempty"`
}

// ExactConcurrentHeader is the /storemocks response header in which an agent
// with the proven switch on says it serves a test case the recordings it
// shares with the tests that ran beside it (ExactServing.Concurrent).
// ExactConcurrentServes is its value. An agent that does not send it is never
// sent them.
const (
	ExactConcurrentHeader = "Keploy-Exact-Concurrent"
	ExactConcurrentServes = "1"
)

// BeginsTestVariables reports whether, under the proven switch, the agent
// begins a test's variables as it applies this filter: a filter that opens a
// test case, with exact serving or without. Two filters begin none:
//
//   - A test set's staging (StagesSet). The set's variables began at its
//     Mock (MockManager.NewVariableSet), as the learn step's set did
//     (learn.Tracker.NewSet), and what the set's start-up binds before its
//     first test begins is the run's, which every test of the set reads: a
//     scope begun at the staging would take the start-up's bindings as its
//     own, and the first test's would forget them.
//   - Exact serving's pool call. It ends a test case's serving, and the
//     variables its dependency calls bound stay readable until the next test
//     case's filter begins the next scope: keploy test reads them after it.
func (p MockFilterParams) BeginsTestVariables() bool {
	if p.StagesSet() {
		return false
	}
	return p.Exact == nil || p.Exact.Test != ""
}

// StagesSet reports whether the filter is a test set's staging: the set's
// mocks staged before any of its tests runs, from BaseTime and naming no
// test's mapping, as keploy test sends it once per set (exact serving's
// Stage, which it sends on that same call).
func (p MockFilterParams) StagesSet() bool {
	if p.Exact != nil {
		return p.Exact.Stage
	}
	return p.AfterTime.Equal(BaseTime) && len(p.MockMapping) == 0
}

// ConsumedScopeHeader is the /updatemockparams response header in which an agent
// says how it reads MockFilterParams.TotalConsumedMocks. ConsumedScopePerTest
// means only for the per-test mocks it stages, all of which the client handed
// it as the filtered half of StoreMocks; a client may then send just their
// entries. An agent that does not send the header, which includes every agent
// released before it, may read entries of other mocks too and must be sent the
// whole history: agents from v3.0.0-beta1 through v3.3.22 also applied it to the
// session pool.
const (
	ConsumedScopeHeader  = "X-Keploy-Consumed-Scope"
	ConsumedScopePerTest = "per-test"
)

// BackgroundRulesHeader is the /updatemockparams response header in which an
// agent says, answering a set's staging call (ExactServing.Stage), the rules
// it serves the set's background by: RecordedWithS12Routing when it applied
// the background rules (ExactServing.Background), absent for today's. An agent that does not
// send it, every agent released before background serving among them, serves by today's
// rules, and the replay then keeps today's checks for the set (its worker
// scope required by its end) whatever it asked for: never looser than the
// rules the set was served by.
const BackgroundRulesHeader = "X-Keploy-Background-Rules"

// MockWindowHeader is the /updatemockparams response header in which an agent
// says how it served the call's window (MockWindowMode.String): its strict
// mock window mode, with its own KEPLOY_STRICT_MOCK_WINDOW folded in, and its
// per-test load mode. The agent's process reads that env, which the replay's
// does not share: sudo drops it on the way to a native agent, a docker agent's
// container is not given it, and a k8s-proxy agent runs in its own pod. An
// agent that does not send the header, every agent released before it, has
// said nothing, and the replay's mock prune then assumes the mode that holds
// the most (MockWindowsSaid).
const MockWindowHeader = "X-Keploy-Mock-Window"

// The per-test load modes an agent says in MockWindowHeader: which per-test
// mocks its on-disk store loads for a call (the agent's perTestLoadMode).
const (
	// MockLoadMapping: the mocks the test's mapping names, and the
	// carry-over lookahead.
	MockLoadMapping = "mapping"
	// MockLoadStrictWindow: the window's mocks, the startup band, the calls
	// in flight, and the carry-over lookahead.
	MockLoadStrictWindow = "strict-window"
	// MockLoadLaxAll: every per-test mock, which the lax window filter
	// routes; no lookahead.
	MockLoadLaxAll = "lax-all"
)

// MockWindowMode is how an agent served one /updatemockparams call's window,
// as it says in MockWindowHeader.
type MockWindowMode struct {
	// Strict: its strict mock window was on for the call
	// (pkg.IsStrictMockWindow of the call's StrictMockWindow in the agent's
	// process).
	Strict bool
	// Load is its per-test load mode: MockLoadMapping, MockLoadStrictWindow
	// or MockLoadLaxAll.
	Load string
}

// Lookahead says the load runs the carry-over lookahead: a load by mapping or
// by the strict window, whenever the agent holds the per-test mocks on disk.
func (m MockWindowMode) Lookahead() bool {
	return m.Load == MockLoadMapping || m.Load == MockLoadStrictWindow
}

// String is m as MockWindowHeader carries it: "strict=on;load=<mode>", or
// "strict=off;load=<mode>".
func (m MockWindowMode) String() string {
	strict := "off"
	if m.Strict {
		strict = "on"
	}
	return "strict=" + strict + ";load=" + m.Load
}

// ParseMockWindowMode reads a MockWindowHeader value (MockWindowMode.String).
// ok is false for one that says nothing, or what this keploy cannot read.
func ParseMockWindowMode(v string) (m MockWindowMode, ok bool) {
	strict, load, found := strings.Cut(strings.TrimSpace(v), ";")
	if !found {
		return MockWindowMode{}, false
	}
	switch strict {
	case "strict=on":
		m.Strict = true
	case "strict=off":
	default:
		return MockWindowMode{}, false
	}
	switch load {
	case "load=" + MockLoadMapping, "load=" + MockLoadStrictWindow, "load=" + MockLoadLaxAll:
		m.Load = strings.TrimPrefix(load, "load=")
	default:
		return MockWindowMode{}, false
	}
	return m, true
}

// MockWindowsSaid is what an agent said in MockWindowHeader over a set's
// /updatemockparams calls, its staging and every test's window: Strict, that
// some call ran its strict mock window; Lookahead, that some call's load ran
// the carry-over lookahead. Either is the mode that holds more: the replay's
// mock prune asks what the agent serves a test that got no answer by them
// (pkg.ServeWindow), and holding one more mock is safe where deleting one the
// agent serves is not. When the agent has not said, the prune takes both.
type MockWindowsSaid struct {
	Strict, Lookahead bool
}

// Add folds one call's mode into s.
func (s *MockWindowsSaid) Add(m MockWindowMode) {
	s.Strict = s.Strict || m.Strict
	s.Lookahead = s.Lookahead || m.Lookahead()
}

// TestRequestReadHeader is the /updatemockparams response header in which an
// agent says, answering the filter that opens a keploy test case
// (MockFilterParams.TestRequest), that its learn step took the request the
// filter carried, or that it carried none (TestRequestRead). An agent that
// does not send it, every agent released before it among them, learns from
// the test without reading its request, so a value the application took from
// the request may be learned as noise: the replay keeps nothing the agent
// learned as noise, or as an echo, on the mocks the test consumed.
const (
	TestRequestReadHeader = "X-Keploy-Test-Request"
	TestRequestRead       = "read"
)

// AbsentPropagatedHeadersAckHeader is the /updatemockparams response header in
// which an agent acknowledges that it enforces MockFilterParams.AbsentPropagatedHeaders
// (installing it on test-opening calls and clearing it on staging/pool calls).
// An older agent omits this header; when the client sent a non-empty map and
// receives no ack, it surfaces AbsentHeadersNotApplied on the TestReport.
const (
	AbsentPropagatedHeadersAckHeader  = "X-Keploy-Absent-Propagated-Headers"
	AbsentPropagatedHeadersAckApplied = "applied"
)

// AbsentHeaderNamesAckHeader is the /updatemockparams response header in which
// an agent advertises support for MockFilterParams.ExcusedAbsentHeaderNames and
// the requestheader absent-name bucket. Set on every filter ack; an older agent
// omits it, causing the client to set TestReport.AbsentHeaderNamesUnsupported.
const (
	AbsentHeaderNamesAckHeader = "X-Keploy-Absent-Header-Names"
	AbsentHeaderNamesAckV1     = "v1"
)

// TolerateAbsentHeaderKeysAckHeader is the /updatemockparams response header in
// which an agent advertises that it understands
// MockFilterParams.TolerateAbsentHeaderKeys (the Pass-1 guarded absent-header-key
// fallback tier). It is a capability acknowledgement set on every accepted filter
// ack — including filters that do not set the flag and agents running with
// KEPLOY_PROVEN=1 (which forces tolerance off). Callers must treat it as
// "agent understands the field", never as "tolerance was applied".
const (
	TolerateAbsentHeaderKeysAckHeader = "X-Keploy-Tolerate-Absent-Header-Keys"
	TolerateAbsentHeaderKeysAckV1     = "v1"
)

// ExactServingAckHeader is the response header by which an agent advertises on
// /agent/health (and acknowledges on /agent/updatemockparams) that it runs
// exact mock serving. Older agents (legacy agent) omit this header; clients
// probe /agent/health once per test set and run the entire set on the released
// legacy path when it is absent.
const (
	ExactServingAckHeader = "X-Keploy-Exact-Serving"
	ExactServingAckV1     = "exact"
)

// IsExactServingAck reports whether an X-Keploy-Exact-Serving header value
// advertises exact mock serving.
func IsExactServingAck(v string) bool {
	return strings.TrimSpace(v) == ExactServingAckV1
}

// ErrExactServingAgentReplaced is returned when an agent that had previously
// advertised exact serving responds to an exact-serving /updatemockparams
// request without ExactServingAckHeader (indicating it was replaced mid-set
// by an older agent).
var ErrExactServingAgentReplaced = errors.New("keploy-agent was replaced mid-set by an older agent that does not advertise exact serving")

// ErrExactServingAgentMismatch is returned when a test set fell back to the
// released legacy path because /agent/health omitted ExactServingAckHeader,
// but a later StoreMocks response from the same agent advertised exact serving
// (e.g. a proxy stripped the header on /health or a newer agent answered).
var ErrExactServingAgentMismatch = errors.New("keploy-agent advertised exact serving on StoreMocks after /agent/health omitted it; refusing to continue leniently")

// ExcusedAbsentHeadersResp is the response body of
// GET /agent/excusedabsentheaders.
type ExcusedAbsentHeadersResp struct {
	Headers []ExcusedAbsentHeader `json:"headers,omitempty"`
}

// ClientTestsReadHeader is the /mock response header in which an agent says,
// answering a keploy mock session's MockOutgoing that turns its learn step on
// (OutgoingOptions.Learn, under the proven switch), that the learn step reads
// the session's tests as a test harness's client tests (ClientTestsRead):
// there a changed instant is learned as noise only where its call's window
// shows it a read of the application's clock. An agent that does not send
// it, every agent released before it among them, learns a value the harness
// gave the application as noise where it changed: keploy mock keeps nothing
// such an agent learned.
const (
	ClientTestsReadHeader = "X-Keploy-Client-Tests"
	ClientTestsRead       = "read"
)

// AgentVersionHeader is the response header in which an agent names its own
// keploy version, on every answer of its routes, where it was built with one.
// Where the CLI keeps nothing of what the agent learned, because the agent
// did not say it reads what this keploy sends it (TestRequestReadHeader,
// ClientTestsReadHeader), its reasons name the agent by it. An agent that
// does not send it, every agent released before it among them, is named as
// one that did not say its version.
const AgentVersionHeader = "X-Keploy-Agent-Version"

// AgentClockHeader is the response header in which an agent stamps its own
// wall-clock timestamp in Unix nanoseconds so a remote client can translate
// local response-receipt timestamps onto the agent's clock without cross-host
// clock skew.
const AgentClockHeader = "X-Keploy-Agent-Clock-Ns"

// AgentBootIDHeader is the response header in which an agent stamps its host
// kernel boot ID (/proc/sys/kernel/random/boot_id on Linux) so a client on the
// same host knows both processes read the exact same clock (zero offset, zero
// uncertainty) without guessing from a small RTT.
const AgentBootIDHeader = "X-Keploy-Agent-Boot-Id"

var (
	hostBootIDOnce sync.Once
	hostBootIDVal  string
)

// HostBootID returns the host kernel boot identifier from
// /proc/sys/kernel/random/boot_id when readable, or "" otherwise. Two
// processes reporting the same non-empty boot ID run on the same kernel and
// therefore share the exact same clock.
func HostBootID() string {
	hostBootIDOnce.Do(func() {
		b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
		if err == nil {
			hostBootIDVal = strings.TrimSpace(string(b))
		}
	})
	return hostBootIDVal
}

// UnmatchedCallsUnreadHeader is the /mockerrors response header in which an
// agent says the list in the body is incomplete (ErrUnmatchedCallsUnread), with
// why. The body is still the list that was read, so a client that does not know
// the header reads it as before. Only an agent with the proven switch on sends
// it.
const UnmatchedCallsUnreadHeader = "X-Keploy-Unmatched-Calls-Unread"

// AgentInstanceHeader is the response header in which an agent names the
// process that answers: an id the agent draws once, as its process starts.
// What a test set is judged on (the calls no mock answered, what its tests
// consumed, what keploy could not capture) is held in that process's memory,
// and an agent started again in its place (kubelet restarting a crashed
// sidecar, docker restarting a container) answers at the same address with
// none of it. Two answers that name different processes say that happened
// between them. Only an agent with the proven switch on sends it.
const AgentInstanceHeader = "X-Keploy-Agent-Instance"

// AgentReplacement is an agent process answering where another answered
// before it: First, the process that answered first since a watch began
// (AgentInstanceWatch), and Next, the first other one that answered after it.
type AgentReplacement struct {
	First string
	Next  string
}

// AgentInstanceWatch watches which agent process answers a client's agent
// address (AgentInstanceHeader): from when it begins, the first process to
// answer is the one the watch keeps to, and any other that answers after it
// replaced it.
type AgentInstanceWatch interface {
	// Replacement reports the first process that answered after the one the
	// watch keeps to, and whether one did.
	Replacement() (AgentReplacement, bool)
	// Accept says the process that answers now was set up again in full
	// before the application ran against it (the docker compose bring-up's
	// retry): nothing the watch keeps to was on the process it replaced, and
	// the watch keeps to this one from now on.
	Accept()
	// Stop ends the watch.
	Stop()
}

type UpdateMockParamsReq struct {
	FilterParams MockFilterParams `json:"filterParams"`
	// ConsumedSync, when set, says how FilterParams.TotalConsumedMocks relates
	// to the consumed history an agent keeps between calls. A client that
	// predates it never sends it, and an agent that predates it ignores it.
	ConsumedSync *ConsumedSync `json:"consumedSync,omitempty"`
}

// ConsumedSync lets an agent keep a client's consumed history between
// /updatemockparams calls, so the client does not send the whole history with
// every test, which made a replay's cost grow with the square of its tests.
//
// A full send (Full) carries the whole history in TotalConsumedMocks and starts
// a stream: the agent keeps the map under Stream at Seq. A later send of the
// same stream carries only the entries written since Base, the Seq of the
// send before it, and the agent adds them to what it keeps and filters with
// the result, which is exactly the map a full send would have carried. An
// agent that does not hold Stream at Base applies nothing and answers 409
// with ConsumedSyncHeader set to ConsumedSyncResync; the client then sends the
// whole history again.
type ConsumedSync struct {
	Stream string `json:"stream"`
	Full   bool   `json:"full,omitempty"`
	Base   uint64 `json:"base,omitempty"`
	Seq    uint64 `json:"seq"`
}

// ConsumedSyncHeader is the /updatemockparams response header in which an
// agent that keeps a client's consumed history (ConsumedSync) says what it
// holds after the call: "<stream>/<seq>". An agent that does not send it,
// which includes every agent released before it, keeps nothing, and is sent
// the whole history every time. ConsumedSyncResync, with status 409, says it
// does not hold the stream a send built on.
const (
	ConsumedSyncHeader = "X-Keploy-Consumed-Sync"
	ConsumedSyncResync = "resync"
)

// ConsumedSyncHeld is the ConsumedSyncHeader value of an agent that holds
// stream at seq.
func ConsumedSyncHeld(stream string, seq uint64) string {
	return stream + "/" + strconv.FormatUint(seq, 10)
}

type BeforeSimulateRequest struct {
	TimeStamp    time.Time `json:"timestamp"`
	TestSetID    string    `json:"testSetID"`
	TestCaseName string    `json:"testCaseName"`
	// Real, under the proven switch, is the mock.real destinations the test
	// case's recording lists: its request runs on the real clock, not at
	// TimeStamp (design v14 §3.4, F3).
	Real []string `json:"real,omitempty"`
	// Reanchor asks the agent to re-set the clock for the same in-flight test
	// case immediately before its request is written on the connection when
	// real time elapsed between BeforeSimulate and request write exceeded the
	// send-window bound.
	Reanchor bool `json:"reanchor,omitempty"`
}

// BeforeSimulateResponse is returned by /hooks/before-simulate when Reanchor
// is true. Callers fail closed: only an explicit Reanchored=true response
// resets the freeze-to-send lag origin.
type BeforeSimulateResponse struct {
	Reanchored bool `json:"reanchored"`
}

type AfterSimulateRequest struct {
	TestSetID    string `json:"testSetID"`
	TestCaseName string `json:"testCaseName"`
	// SendLagNS is the measured real elapsed time in nanoseconds between the
	// final clock set (BeforeSimulate or its Reanchor) and the request write
	// (httptrace GotConn or gRPC stream open). Zero when not measured.
	SendLagNS int64 `json:"sendLagNs,omitempty"`
}

type BeforeTestRunReq struct {
	TestRunID string `json:"testRunID"`
}

type BeforeTestSetCompose struct {
	TestRunID string `json:"testRunID"`
	// TestSetID is the test set boundary identifier used by the agent
	// to drive per-test-set side effects — currently debug-file
	// rotation, which used to piggyback on BeforeSimulate (per test
	// case) and consequently never produced a per-set log file for
	// test sets that resolved to NO_TESTS_TO_RUN.
	TestSetID string `json:"testSetID"`
}

type AfterTestRunReq struct {
	TestRunID  string       `json:"testRunID"`
	TestSetIDs []string     `json:"testSetIDs"`
	Coverage   TestCoverage `json:"coverage"`
}

// AppStartsAnewReq tells the agent that keploy starts the application anew
// for the test set TestSetID: no process of an earlier application runs on.
// FirstRecorded is the earliest instant one of the set's test cases was
// recorded at (its request's), zero where the set has none.
type AppStartsAnewReq struct {
	TestSetID     string    `json:"testSetID"`
	FirstRecorded time.Time `json:"firstRecorded"`
}

// ClockRunReq hands the agent the run id of the process that started it
// (POST /agent/hooks/clock-run): Run, never empty.
type ClockRunReq struct {
	Run string `json:"run"`
}

// NoTimelineHooks is the body of the 501 an agent of a keploy that has the
// clock-run route answers it with when its hooks keep no clock timeline
// (OSS's own, and a native macOS or Windows agent's), so take no run id.
const NoTimelineHooks = "no timeline hooks in this agent: it keeps no clock timeline, so it takes no run id"

type AppStart struct {
	At   time.Time `json:"at"`
	PID  uint32    `json:"pid"`
	Port uint16    `json:"port"`
}

type AppStartReq struct {
	Port int       `json:"port"`
	Pid  int       `json:"pid,omitempty"`
	At   time.Time `json:"at,omitzero"`
}

// BacklogVerdict is what the agent answers when a recording's stop asks
// whether it may still hand over something captured before the stop
// (GET /agent/record/pending, AgentBacklog). It has three values, and a fourth
// for an agent that can never tell: an answer that did not come is never read
// as "nothing pending".
type BacklogVerdict int

const (
	// BacklogCannotTell: no answer came (a timeout, a transport error, an
	// error status, a body that does not decode). The agent may still hold
	// something; the stop keeps waiting while it can. The zero value, so an
	// answer that was never filled in is never taken for BacklogClear.
	BacklogCannotTell BacklogVerdict = iota
	// BacklogPending: the agent may still hand over something captured
	// before the stop.
	BacklogPending
	// BacklogClear: the agent holds nothing more captured before the stop:
	// its capture, parsers and test-case queue are through it. What it has
	// already handed on and the client has not received yet (in its mock
	// manager's channel, the stream's encoder, the socket) is not counted:
	// clear is not delivered.
	BacklogClear
	// BacklogUnsupported: the agent cannot tell, and never will (it predates
	// the route, or its capture has no watermark). The stop goes by its
	// streams' quiet alone.
	BacklogUnsupported
)

func (v BacklogVerdict) String() string {
	switch v {
	case BacklogPending:
		return "pending"
	case BacklogClear:
		return "clear"
	case BacklogUnsupported:
		return "unsupported"
	}
	return "cannot tell"
}

// AgentBacklog is the agent's answer to whether it may still hand over a test
// case or a mock captured before a time.
type AgentBacklog struct {
	Verdict BacklogVerdict
	// EndMarkers says the agent counts in its answer the mappings it owes for
	// tests from before the time asked about, and ends its frame streams, each
	// with a marker after all it had, when a recording's client asks it to
	// (StreamEndPath): its client's drains then end on those events, not on a
	// stream's quiet. False from an agent that predates it, whose client goes
	// by quiet as before.
	EndMarkers bool
	// Progress is a count that moves whenever the agent's capture gets
	// further: with BacklogPending, a stop tells a backlog being worked
	// through from one that is not moving. Zero from an agent that predates
	// it.
	Progress uint64
	// WaitingOn says what is pending, when the agent can tell.
	WaitingOn string
}

// StreamEndPath is the agent route a recording's client POSTs to, once the
// agent has said it holds nothing more from before the client's stop, to have
// the agent end that recording's frame streams (test cases, mocks, mappings),
// named by their token (?token=, StreamEndTokenHeader): each puts on the
// stream what it still has, then its end marker (StreamEndKind,
// TestMockMapping.StreamEnd, a "stream-end" part), and ends. The agent also
// writes the same end marker when its HTTP server shuts down while an unheld
// frame stream is open; clients distinguish a requested end from an unasked
// agent stop via their recording token.
const StreamEndPath = "/record/end"

// StreamEndTokenHeader carries, on each frame stream's request, the token of
// the recording the stream is for: the agent ends the streams of the token a
// client names (StreamEndPath), that recording's alone, whoever started the
// agent (the client, or docker compose).
const StreamEndTokenHeader = "Keploy-Stream-End-Token"

type streamEndTokenKey struct{}

// WithStreamEndToken marks the frame streams opened on ctx as a recording's
// whose token is tok (StreamEndTokenHeader).
func WithStreamEndToken(ctx context.Context, tok string) context.Context {
	return context.WithValue(ctx, streamEndTokenKey{}, tok)
}

// StreamEndToken is the recording token of the frame streams opened on ctx
// (WithStreamEndToken): "" when none.
func StreamEndToken(ctx context.Context) string {
	t, _ := ctx.Value(streamEndTokenKey{}).(string)
	return t
}

// StreamEndKind is the kind of the marker that ends an agent's mock stream
// (on StreamEndPath or when the agent server drains at shutdown): a control
// frame, no mock, never recorded, and no dependency kind (mock.go's kinds).
const StreamEndKind Kind = "KeployStreamEnd"

// StreamEndPart is the form name of the multipart part that ends an agent's
// test-case stream (on StreamEndPath or at server shutdown). Its body is the
// session's StreamEndSummary.
const StreamEndPart = "stream-end"

// NotRecordedPart is the form name of a multipart part of an agent's
// test-case stream that tells its client of a request the agent's ingress
// served and did not record as a test case (its client went before the
// app's answer ended, the app answered before the whole body came, the
// answer is a stream). Its body is a NotRecordedCall. A client that predates
// it skips it, as it skips every part it does not know.
const NotRecordedPart = "not-recorded"

// NotRecordedCall is a request the agent's ingress did not record as a test
// case (NotRecordedPart), as its client's console names it: the agent's log
// names the request by its shape (each path segment {}) and its path tag
// (PathTag), and the client prints the request's method and path beside the
// same tag, so the user can tell which request the log line is about. The
// path, never the query's values: a streamed answer's URL often carries its
// token in the query (an EventSource can send no header).
type NotRecordedCall struct {
	Method string `json:"method"`
	// Path is the request's path, escaped as its request line carried it.
	Path string `json:"path"`
	// QueryKeys are the names of its query's parameters, as the log names
	// them (utils.GetReqMeta's "query keys").
	QueryKeys string `json:"query_keys,omitempty"`
	// PathTag is the tag the agent's line names the request by
	// (models.PathTag), made by the agent.
	PathTag string `json:"path_tag"`
	// Why is why the request is not a test case, in keploy's words.
	Why string `json:"why"`
}

// StreamEndSummary is the body of the test-case stream's end marker
// (StreamEndPart): what the agent's summary of the session says it lost, for
// its client to say in its own log. An agent docker compose runs logs through
// compose, which can drop its last lines as the stack stops: the client tears
// the stack down once its drains end at the markers.
type StreamEndSummary struct {
	TestCasesSent int `json:"tcs_sent_to_cli"`
	// TestCasesSuppressed counts test cases suppressed on the stream
	// (pressure/orphan overlap, capacity-dropped mock, or inverted
	// response-before-request timestamps) plus capture-level inverted-window
	// drops (InvertedResponseBeforeRequest). Other capture-level skips
	// (such as over-size-limit, pressure-paused, and left-out-in-flight) are
	// reported in their own fields rather than here.
	TestCasesSuppressed int `json:"tcs_suppressed_total"`
	// LeftOutInFlight: test cases left out because each stayed in flight
	// while mocks it may have made had to be let go.
	LeftOutInFlight uint64 `json:"tcs_left_out_in_flight"`
	// NotHandedOn: test cases of requests the app served that never reached
	// the stream: the agent's ingress stopped first.
	NotHandedOn uint64 `json:"tcs_not_handed_on,omitempty"`
	// UnnamedCallerConns: connections to a listener of the run's own process
	// tree whose caller the agent could not name in its PID namespace, so it
	// could not tell whether a test made the calls they carried: none was
	// recorded as a test case. Connections, not calls: the agent relays them
	// without reading the calls, so a keep-alive connection counts once.
	UnnamedCallerConns uint64 `json:"connections_from_unnamed_callers,omitempty"`
	// TLSRelayedConns: connections to the app that opened with a TLS
	// handshake, which the agent relayed to the app's own TLS unread: their
	// calls are encrypted, so none was recorded as a test case. Connections,
	// not calls: a keep-alive connection counts once.
	TLSRelayedConns uint64 `json:"connections_relayed_tls,omitempty"`
	// Unsettled: test cases saved before the agent had parsed all the
	// traffic they overlap.
	Unsettled int `json:"tcs_released_unsettled"`
	// MassSuppressed: a large share of the session's test cases was
	// suppressed (the agent's summary says so at WARN).
	MassSuppressed bool `json:"mass_suppressed"`
	// NotRecordedUnderPressure: requests not recorded because the memory
	// guard had paused recording when they came.
	NotRecordedUnderPressure PressureSkipSummary `json:"not_recorded_under_pressure,omitzero"`
	// MocksDropped: mocks the agent dropped as their parsers handed them over
	// or after, which the recording does not hold.
	MocksDropped MockDropSummary `json:"mocks_dropped,omitzero"`
	// NotRecordedOverSizeLimit: requests the app served that were not
	// recorded as test cases because each was over keploy's size limit for
	// a test case.
	NotRecordedOverSizeLimit OverSizeSkipSummary `json:"not_recorded_over_size_limit,omitzero"`
	// InvertedResponseBeforeRequest: test cases whose response timestamp
	// preceded their request timestamp and were left out fail-closed.
	InvertedResponseBeforeRequest uint64 `json:"tcs_response_dated_before_request,omitempty"`
}

// InvertedLeftOutSaid is what the agent's summary and its client say of test
// cases left out fail-closed because their response timestamp preceded their
// request timestamp.
const InvertedLeftOutSaid = "the keploy agent left some test cases out fail-closed: their response timestamp preceded their request timestamp"

// InvertedLeftOutNextStep is what the user can do when InvertedLeftOutSaid fires.
const InvertedLeftOutNextStep = "affected test cases were left out rather than saved without guaranteed mocks; re-run with --debug to inspect per-test timestamps, protocol, and ingress clock origin, and check agent logs for capture ring-buffer drops or stream desyncs"

// OverSizeLimitSaid is what the agent's summary and its client say of the
// requests a session did not record as test cases because each was over
// keploy's size limit for one (OverSizeSkipSummary).
const OverSizeLimitSaid = "the keploy agent did not record some requests the app served as test cases: each was over keploy's size limit for a test case (limit_bytes, body_limit_bytes); the console named up to 50 not-recorded calls per recording as they came, then counted the rest"

// OverSizeLimitNextStep is what the user can do about the requests
// OverSizeLimitSaid counts.
const OverSizeLimitNextStep = "these limits are fixed: no flag or setting raises them. While recording, call these endpoints with payloads under the limits, so that their test cases are recorded"

// OverSizeSkipSummary is how many requests a recording did not record as test
// cases because each was over keploy's size limit for one, the calls with the
// most of them, each named by its method, its path's shape and its path tag
// (the console printed its path beside the same tag), and the agent's limits
// (StreamEndSummary).
type OverSizeSkipSummary struct {
	Requests uint64   `json:"requests"`
	Calls    []string `json:"calls_most,omitempty"`
	// LimitBytes is the most a request and its response together may hold
	// to be recorded as a test case; BodyLimitBytes the most either body
	// may, as the agent reads it.
	LimitBytes     int `json:"limit_bytes,omitempty"`
	BodyLimitBytes int `json:"body_limit_bytes,omitempty"`
}

// MocksDroppedSaid is what the agent's summary and its client say of the mocks
// a session dropped (MockDropSummary).
const MocksDroppedSaid = "the keploy agent dropped some mocks after capturing them: the recording does not hold them, and a test case that needs one may fail at replay"

// MockDropSummary is how many mocks a recording's agent dropped, for memory
// pressure and for its mock output (closed, full, or its consumer stalled),
// and the first of them, each named with why (StreamEndSummary).
type MockDropSummary struct {
	ByPressure int64    `json:"by_memory_pressure" bson:"by_memory_pressure" yaml:"byMemoryPressure"`
	Capacity   uint64   `json:"for_the_output" bson:"for_the_output" yaml:"forTheOutput"`
	Named      []string `json:"first_dropped,omitempty" bson:"first_dropped,omitempty" yaml:"firstDropped,omitempty"`
}

// Dropped reports whether d counts a dropped mock.
func (d MockDropSummary) Dropped() bool { return d.ByPressure > 0 || d.Capacity > 0 }

// PressureSkipSummary is how many requests a recording did not record
// because the memory guard had paused recording when they came, and on how
// many connections (StreamEndSummary).
type PressureSkipSummary struct {
	Requests    uint64 `json:"requests"`
	Connections int    `json:"connections"`
}

// FrameStream names one of an agent's frame streams to a recording's client.
type FrameStream string

const (
	TestCaseStream FrameStream = "incoming"
	MockStream     FrameStream = "outgoing"
	MappingStream  FrameStream = "mappings"
)

// DrainsAfterStopHeader marks an agent frame stream (test cases, mocks,
// mappings) whose client drains it after a recording's stop and closes it
// before it stops the agent, and is the only thing that stops the agent: it
// started it (natively, or in a container it runs). `keploy record` and
// `keploy mock record` send it then. A stop signal the agent gets meanwhile
// (a `pkill -INT keploy`, or a stop of its container, that reaches it too)
// waits for such streams (utils.SetSignalHold). An agent something else
// stops (docker compose, with the project the client waits on; kubelet, with
// a sidecar's pod) gets no header, and stops on the signal as it always has:
// held for the client, it would only be killed at that stop's timeout.
const DrainsAfterStopHeader = "Keploy-Drains-After-Stop"

type drainsAfterStopKey struct{}

// WithDrainsAfterStop marks the agent frame streams opened on ctx as ones
// their client drains after the stop and closes before it stops the agent.
// The agent client sends DrainsAfterStopHeader for them when it started the
// agent itself. On the agent, the graceful-shutdown ctx carries it while such
// a client holds a stream: that client stops the app it started first.
func WithDrainsAfterStop(ctx context.Context) context.Context {
	return context.WithValue(ctx, drainsAfterStopKey{}, true)
}

// DrainsAfterStop reports whether ctx was marked with WithDrainsAfterStop.
func DrainsAfterStop(ctx context.Context) bool {
	v, _ := ctx.Value(drainsAfterStopKey{}).(bool)
	return v
}

// RecordHandoffHeader marks a /graceful-shutdown request sent because the
// recording control-plane client is handing off ownership (e.g., HA failover or
// rolling restart) while the recording itself continues and a successor client
// will reconnect /agent/incoming. Older agents ignore the header and run the
// plain discard drainer; agents that support it drain tcChan into a bounded
// handoff buffer (count, bytes, TTL) that the next /agent/incoming stream takes
// over, dropping and counting overflow/expiry via NoteNotHandedOn without ever
// blocking ingress.
const RecordHandoffHeader = "Keploy-Record-Handoff"

type recordHandoffKey struct{}

// WithRecordHandoff marks ctx as a recording-owner handoff (not a terminal
// recording stop) for AgentClient.NotifyGracefulShutdown and
// Agent.SetGracefulShutdown.
func WithRecordHandoff(ctx context.Context) context.Context {
	return context.WithValue(ctx, recordHandoffKey{}, true)
}

// IsRecordHandoff reports whether ctx was marked with WithRecordHandoff.
func IsRecordHandoff(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(recordHandoffKey{}).(bool)
	return v
}

// DrainsOnAgentStopHeader marks an agent frame stream (test cases, mocks,
// mappings) whose client drains it once the agent says a stop signal reached
// it (StopNoticePath), and closes it then: something else stops this agent
// (docker compose, with the app's project, also when the app exits on its
// own), and the client is not told otherwise before the agent goes. A stop
// signal the agent gets while such a stream has carried a frame, or the
// agent holds one for it, waits for the stream to close, as for a
// DrainsAfterStopHeader stream: the client, told, drains what the agent
// captured before the stop. An agent with nothing to hand over does not wait.
// `keploy record` sends it under docker compose, and watches StopNoticePath.
const DrainsOnAgentStopHeader = "Keploy-Drains-On-Agent-Stop"

// StopNoticePath is the agent route (GET) a recording's client of an agent
// something else stops waits on (DrainsOnAgentStopHeader): it answers 204 once
// a stop signal has reached the agent and the agent waits for the client to
// drain its streams. 404 from an agent that predates it.
const StopNoticePath = "/record/stopping"

// NetworkNamesPath is the agent route, under its prefix, the keploy CLI gives
// a docker-mode agent the names the replay's docker networks answer
// themselves on (netnames.List), and NetworkNamesAskPath the one it holds open
// for the agent's ask for a fresh list.
const (
	NetworkNamesPath    = "/dns/names"
	NetworkNamesAskPath = "/dns/names/ask"
)

type agentStopNoticeKey struct{}

// WithAgentStopNotice marks the agent frame streams opened on ctx as ones
// their client drains when the agent says a stop reached it
// (DrainsOnAgentStopHeader): the client watches StopNoticePath meanwhile.
func WithAgentStopNotice(ctx context.Context) context.Context {
	return context.WithValue(ctx, agentStopNoticeKey{}, true)
}

// AgentStopNotice reports whether ctx was marked with WithAgentStopNotice.
func AgentStopNotice(ctx context.Context) bool {
	v, _ := ctx.Value(agentStopNoticeKey{}).(bool)
	return v
}

// AgentCapabilitiesHeader is /agent/health's header listing what this agent
// does that an earlier one did not, one token each, comma-separated; a client
// matches each token exactly, and an agent without the header has none.
const AgentCapabilitiesHeader = "X-Keploy-Agent-Capabilities"

// CapabilityIngressFailOpen (AgentCapabilitiesHeader) says the agent steers
// the application's ports instead of moving its binds: the application keeps
// its port, so the agent's death leaves every call to it to the
// application's own socket, and a restarted agent steers the port again. An
// agent that moves the binds (its kernel cannot steer them) does not say it:
// its death leaves the application's ports refusing calls.
const CapabilityIngressFailOpen = "ingress-fail-open"
