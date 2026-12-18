package agent

import (
	"context"
	"time"

	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/hooks/structs"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
)

type AgentHooks interface {
	BeforeTestRun(ctx context.Context, testRunID string) error
	BeforeTestSetCompose(ctx context.Context, testSetID string) error
	AfterTestRun(ctx context.Context, testRunID string, testSetIDs []string, coverage models.TestCoverage) error
	BeforeSimulate(ctx context.Context, t time.Time, testSetID string, tcName string) error
	AfterSimulate(ctx context.Context, testSetID string, tcName string) error
	// SetFreezeAnchor advertises the earliest recording-era timestamp that
	// the user app should see during this test run. Hook implementations
	// that drive a clock-mock (e.g. the LD_PRELOAD time-freeze in the
	// enterprise build) should pin the offset file to this instant before
	// the user app's first datetime.now() call so any cached recorded
	// credentials, JWTs, or TLS certs look fresh. A zero anchor means
	// "no anchor available" and should be treated as a no-op.
	SetFreezeAnchor(ctx context.Context, anchor time.Time) error
}

// AppStartHook is an optional AgentHooks capability: AppStartsAnew is told
// that keploy starts the application anew for the test set testSetID (no
// process of an earlier application runs on), after the set's mocks are
// stored and before the application starts, with first, the earliest instant
// one of the set's test cases was recorded at (zero for none). Hooks that
// keep the app's clock from moving back (the enterprise time-freeze) drop
// what an earlier application read: a new process has read no instant. It is
// not told again to an agent that restarts under the running application.
type AppStartHook interface {
	AppStartsAnew(ctx context.Context, testSetID string, first time.Time) error
}

// ClockRunTaker is an optional AgentHooks capability: TakeClockRun takes the
// run id the process that started the agent hands it (ClockRunStarter, POST
// /agent/hooks/clock-run), before any call that can move the app's clock.
// Hooks that keep a run's timeline on clock files another run may have left
// (the enterprise time-freeze) mark that timeline with it. An agent whose
// hooks lack it keeps no such timeline and answers the route 501
// (models.NoTimelineHooks); 404 is an agent older than the route.
type ClockRunTaker interface {
	TakeClockRun(ctx context.Context, run string) error
}

// SimulateReanchorHook is an optional AgentHooks capability: ReanchorSimulate
// re-anchors the app's clock for the same in-flight test case immediately
// before its request is written when the gap since BeforeSimulate exceeded a
// small bound. It returns reanchored=true only when the clock was actually
// moved; an intentional refusal (e.g. gaveUp, opt-out, already ended) returns
// (false, nil) so the route answers {"reanchored":false} and the CLI preserves
// the original freeze-to-send lag origin. Hooks that do not implement it answer
// /hooks/before-simulate with Reanchor=true as 501 Not Implemented rather than
// re-running BeforeSimulate.
type SimulateReanchorHook interface {
	ReanchorSimulate(ctx context.Context, t time.Time, testSetID string, tcName string) (reanchored bool, err error)
}

// AfterSimulateLagHook is an optional AgentHooks capability:
// AfterSimulateWithLag runs AfterSimulate while also reporting the measured
// real elapsed lag between the final clock set and the request write so time
// freeze diagnostics can include send-window stalls alongside start clamps.
type AfterSimulateLagHook interface {
	AfterSimulateWithLag(ctx context.Context, testSetID string, tcName string, sendLag time.Duration) error
}

// AppClockReader is an optional AgentHooks capability: AppClock is the
// instant the app's clock showed at the real instant real, as the hooks moved
// it (the enterprise time-freeze), false where they cannot tell. The agent
// hands it to the proxy (coreAgent.AppClockSetter): the learn step reads a
// call's clock reads in the call's own window on it.
type AppClockReader interface {
	AppClock(real time.Time) (time.Time, bool)
}

// AppClockRunReader is an optional AgentHooks capability, beside
// AppClockReader: AppClockRunBegan is the real instant from which the app's
// clock has run as one to the real instant real, as the hooks moved it: the
// end of the last move they wrote at or before real (the first instant
// AppClock reads the moved clock at), told from the moves they made, false
// where AppClock(real) is. The agent hands it to the proxy
// (coreAgent.AppClockRunSetter): a test's first call, whose span on the
// app's clock would otherwise start at the previous test's last serve,
// before the test's begin moved the clock, and so be none, starts its span
// at the move. Hooks without it leave that call with no span, and a replay
// refuses its learned clock reads; and a span from the previous serve is
// then read at its two ends, which takes a stretch the clock left and came
// back to the same offset by (a real test, a frozen one, a real one) for
// one run, and passes a read made before it: hooks that move the clock
// should tell it. Where AppClock(real) is known it must tell it too; a
// false there gives the call no span.
type AppClockRunReader interface {
	AppClockRunBegan(real time.Time) (time.Time, bool)
}

// AppClockShownReader is an optional AgentHooks capability, beside
// AppClockRunReader: AppClockShown is what the app's clock showed between
// the real instants from and to, as the hooks moved it: a span on the app's
// clock per offset in force at some instant between them, in the order
// written, each over the real stretch it was in force (a move counted in
// both, from its write's begin to its end: a reader may read either offset
// meanwhile); false where AppClock is false at some instant between them.
// The agent hands it to the proxy (coreAgent.AppClockShownSetter): the
// check that a call no recording answered is one more run of the set's
// background work reads, beside the call's span from the move that began
// its clock's run (AppClockRunReader), the clock the application may have
// read before that move (learn.Tracker.SetAppClockShown). Hooks without it
// leave that check the run to the call alone, which refuses a background
// poll that read the clock before a test's begin moved it and reached
// keploy after.
type AppClockShownReader interface {
	AppClockShown(from, to time.Time) ([]learn.Span, bool)
}

// TestClockShownReader is an optional AgentHooks capability, beside
// AppClockShownReader: TestClockShown is what the test process's patched clock
// showed between the real instants from and to, as the hooks moved it; false
// where the test binary does not run on keploy's patched clock or the clock
// cannot be read between those instants. The agent hands it to the proxy
// (coreAgent.TestClockShownSetter) so values a client test read from its
// patched clock become clock places (T2 type and format check).
type TestClockShownReader interface {
	TestClockShown(from, to time.Time) ([]learn.Span, bool)
}

// BackgroundClockReader is an optional AgentHooks capability, for the
// check that a call no recording answered is one more run of the set's
// background work with the proven switch off (learn.CallSpanOf):
// BackgroundAppClock is the instant the app's clock showed at the real
// instant real, told only where the hooks know no clock of theirs is moved
// in the run, so the app reads the real one; false otherwise (a moved
// clock's runs are not told with the switch off, so no span is read on
// it). The agent hands it to the proxy (coreAgent.BackgroundClockSetter);
// the learn step reads nothing of it.
type BackgroundClockReader interface {
	BackgroundAppClock(real time.Time) (time.Time, bool)
}

type AgentHook struct{}

func (n *AgentHook) BeforeSimulate(ctx context.Context, t time.Time, testSetID string, tcName string) error {
	return nil
}

func (n *AgentHook) AfterSimulate(ctx context.Context, testSetID string, tcName string) error {
	return nil
}
func (n *AgentHook) BeforeTestRun(ctx context.Context, id string) error {
	return nil
}
func (n *AgentHook) BeforeTestSetCompose(ctx context.Context, id string) error {
	return nil
}
func (n *AgentHook) AfterTestRun(ctx context.Context, testRunID string, testSetIDs []string, coverage models.TestCoverage) error {
	return nil
}
func (n *AgentHook) SetFreezeAnchor(ctx context.Context, anchor time.Time) error {
	return nil
}

var (
	ActiveHooks AgentHooks = &AgentHook{}
)

func RegisterHooks(h AgentHooks) {
	ActiveHooks = h
}

type StartupHook interface {
	GetArgs(ctx context.Context) []string
}

// Default NoOp implementation
type StartupHooks struct{}

func (h *StartupHooks) GetArgs(ctx context.Context) []string { return nil }

// ClockRunStarter is an optional StartupHook capability: ClockRun is the run
// id the client hands each agent it set up once the agent answers (the
// agent's ClockRunTaker), "" for none. It travels over an agent route, never
// on the agent's command line: an agent older than its starter (a
// user-pinned agent image) answers the route 404 and runs on without it,
// where a flag it does not know would end it. One whose hooks keep no
// timeline answers 501, and the client takes that as nothing to hand.
type ClockRunStarter interface {
	ClockRun(ctx context.Context) string
}

// AgentReadyNotifier is an optional StartupHook capability: AgentReady is
// called with the agent's base URI whenever the client finishes setting up an
// agent (initially, at session start, and after a compose agent restart), so
// downstream hooks can deliver per-run state such as the app container ID to
// that agent.
type AgentReadyNotifier interface {
	AgentReady(ctx context.Context, agentURI string)
}

var StartupAgentHook StartupHook = &StartupHooks{}

func RegisterStartupHook(h StartupHook) {
	StartupAgentHook = h
}

type SetupHooks interface {
	AfterSetup(ctx context.Context) error
}

type SetupHook struct{}

func (s *SetupHook) AfterSetup(ctx context.Context) error {
	return nil
}

var SetupAgentHook SetupHooks = &SetupHook{}

func RegisterSetupHook(h SetupHooks) {
	SetupAgentHook = h
}

func RegisterProxyHook(h coreAgent.AuxiliaryProxyHook) {
	coreAgent.RegisterProxyHook(h)
}

func RegisterIncomingProxy(ip coreAgent.IncomingProxy) {
	coreAgent.RegisterIncomingProxy(ip)
}

type ExtraPassThroughPortsFn = coreAgent.ExtraPassThroughPortsFn

func RegisterExtraPassThroughPortsHook(h ExtraPassThroughPortsFn) {
	coreAgent.RegisterExtraPassThroughPortsHook(h)
}

func RegisterEbpfLoadedHook(h func(getMap func(string) coreAgent.Pinnable) error) {
	coreAgent.EbpfLoadedHook = h
}

func SetEbpfProxyPortOverride(port uint32) {
	coreAgent.EbpfProxyPortOverride = port
}

func SetSkipProxyListener(skip bool) {
	coreAgent.SkipProxyListener = skip
}

// SetAgentInfoCustomizer registers a callback that mutates AgentInfo
// before it is written to the BPF map. Use it to set the extensible
// Flags slot from a downstream build.
func SetAgentInfoCustomizer(fn func(info *structs.AgentInfo)) {
	coreAgent.AgentInfoCustomizer = fn
}

// SetInterceptPostgresSSLRequest enables proxy-level handling of the
// Postgres SSLRequest preamble. Leave disabled (default) when a
// Postgres parser is registered — the parser handles the handshake
// through the TLSUpgrader interface and double-handling breaks it.
func SetInterceptPostgresSSLRequest(enabled bool) {
	coreAgent.InterceptPostgresSSLRequest = enabled
}
