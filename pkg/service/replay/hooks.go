// Package replay provides the hooks for the replay service
package replay

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

type Hooks struct {
	logger          *zap.Logger
	cfg             *config.Config
	instrumentation Instrumentation
	// tlsConfig, when non-nil, is forwarded to pkg.SimulationConfig.TLSConfig
	// so the replay HTTP transport pins a specific cert (e.g. cluster-mode
	// replay against a short-lived pod with a self-signed keystore).
	tlsConfig *tls.Config
	// cleartextGRPCFallbackHost, when non-empty, names the single non-loopback
	// host the caller opted into for SimulateGRPC's non-TLS cleartext fallback.
	cleartextGRPCFallbackHost string
	// tlsVerifiedAddrs tracks peer addresses whose TLS handshake succeeded in
	// this replay run so later calls to the same address never downgrade.
	tlsVerifiedOnce  sync.Once
	tlsVerifiedAddrs *pkg.TLSVerifiedAddrSet
	// appAt is where the app is when the run has no agent and its base path
	// names a host (see runsWithoutAgent): the base path, read. It is nil for
	// every other run, a base path that is only a path prefix included. It is
	// set once, when the hooks are made, as the replayer makes its own
	// decision once: a command set or cleared after that changes neither.
	appAt *url.URL
	// beforeRequestWrite, when installed by a caller (e.g. enterprise), runs
	// at GotConn (right before request bytes are written) with the elapsed real
	// time since BeforeSimulate began. When it re-anchors the clock, it returns
	// the instant before the successful re-anchor call and ok=true so the
	// reported send lag reflects the refreshed clock.
	beforeRequestWrite BeforeRequestWriteHook
	// Each keeps the note of its name to one line a run.
	hostUnused, portUnused, recordedHostUnsent sync.Once
}

// BeforeRequestWriteHook runs immediately before a simulated request is
// written on its connection (httptrace GotConn for HTTP/streaming, before
// NewStream for gRPC). sinceFreeze is the real elapsed time since
// BeforeSimulate began. Returning ok=true with a non-zero reanchoredAt resets
// the lag measurement origin to reanchoredAt. Returning a non-nil error aborts
// the request before any bytes reach the app and fails the test case with that
// error.
type BeforeRequestWriteHook func(ctx context.Context, tc *models.TestCase, at *time.Time, testSetID string, sinceFreeze time.Duration) (reanchoredAt time.Time, ok bool, err error)

// SetBeforeRequestWrite installs a hook invoked immediately before each
// simulated request is written to the application connection. Call before
// SimulateRequest.
func (h *Hooks) SetBeforeRequestWrite(fn BeforeRequestWriteHook) {
	h.beforeRequestWrite = fn
}

// SetReplayTLSConfig installs a *tls.Config that the replay HTTP client
// uses for HTTPS test cases. Call before SimulateRequest. nil resets to
// stdlib system-pool default.
func (h *Hooks) SetReplayTLSConfig(c *tls.Config) {
	h.tlsConfig = c
}

// SetCleartextGRPCFallbackHost names the single non-loopback host (hostname or
// IP literal, without port) for which SimulateGRPC may fall back to cleartext
// HTTP/2 when a :scheme https call receives a non-TLS answer. Empty string
// disables non-loopback fallback.
func (h *Hooks) SetCleartextGRPCFallbackHost(host string) {
	h.cleartextGRPCFallbackHost = strings.TrimSpace(host)
}

func (h *Hooks) verifiedTLSAddrs() *pkg.TLSVerifiedAddrSet {
	h.tlsVerifiedOnce.Do(func() {
		if h.tlsVerifiedAddrs == nil {
			h.tlsVerifiedAddrs = pkg.NewTLSVerifiedAddrSet()
		}
	})
	return h.tlsVerifiedAddrs
}

func NewHooks(logger *zap.Logger, cfg *config.Config, instrumentation Instrumentation) TestHooks {
	return newHooks(logger, cfg, instrumentation, runsWithoutAgent(cfg))
}

// newHooks is NewHooks for a replayer that has decided whether its run has an
// agent, so that the hooks go by the same decision.
func newHooks(logger *zap.Logger, cfg *config.Config, instrumentation Instrumentation, noAgent bool) *Hooks {
	h := &Hooks{
		cfg:             cfg,
		logger:          logger,
		instrumentation: instrumentation,
	}
	if !noAgent {
		return h
	}
	// A base path that cannot be read stops the run in Start, before a test
	// is sent, and a path prefix names no host.
	if base, err := parseBasePath(cfg.Test.BasePath); err == nil && base.Host != "" {
		h.appAt = base
	}
	return h
}

// realSimulator is an agent client that puts a mock.real test case on the
// real clock (AgentClient.BeforeSimulateReal).
type realSimulator interface {
	BeforeSimulateReal(ctx context.Context, timestamp *time.Time, testSetID, tcName string, real []string) error
}

// afterSimulateLagClient is an agent client that reports the measured
// freeze-to-send lag alongside AfterSimulate (AgentClient.AfterSimulateWithLag).
type afterSimulateLagClient interface {
	AfterSimulateWithLag(ctx context.Context, tcName, testSetID string, sendLag time.Duration) error
}

// beforeSimulateReanchorClient is an agent client that sends a pre-write
// Reanchor=true BeforeSimulate request (AgentClient.BeforeSimulateReanchor).
type beforeSimulateReanchorClient interface {
	BeforeSimulateReanchor(ctx context.Context, timestamp *time.Time, testSetID, tcName string) (bool, error)
}

// BeforeSimulateReanchor delegates a pre-write clock re-anchor request to the
// underlying instrumentation client, failing closed to (false, nil) when the
// client does not support it.
func (h *Hooks) BeforeSimulateReanchor(ctx context.Context, timestamp *time.Time, testSetID, tcName string) (bool, error) {
	if rc, ok := h.instrumentation.(beforeSimulateReanchorClient); ok {
		return rc.BeforeSimulateReanchor(ctx, timestamp, testSetID, tcName)
	}
	return false, nil
}

func (h *Hooks) afterSimulate(ctx context.Context, tcName, testSetID string, sendLag time.Duration) error {
	if sendLag > 0 {
		if lc, ok := h.instrumentation.(afterSimulateLagClient); ok {
			return lc.AfterSimulateWithLag(ctx, tcName, testSetID, sendLag)
		}
	}
	return h.instrumentation.AfterSimulate(ctx, tcName, testSetID)
}

// makeSendWindowTracker builds the GotConn callback and lag getter for one
// simulated test case. freezeBegan must be captured immediately before
// beforeSimulate so any stall inside BeforeSimulate, on the hook HTTP round
// trip, or between BeforeSimulate and connection readiness is included.
func (h *Hooks) makeSendWindowTracker(hookCtx context.Context, tc *models.TestCase, at *time.Time, testSetID string, freezeBegan time.Time) (func(context.Context) error, func() time.Duration) {
	if provenswitch.On() && len(tc.Real) > 0 {
		return nil, func() time.Duration { return 0 }
	}
	var (
		mu          sync.Mutex
		anchor      = freezeBegan
		measuredLag time.Duration
	)
	onGotConn := func(_ context.Context) error {
		mu.Lock()
		defer mu.Unlock()
		lag := time.Since(anchor)
		if lag < 0 {
			lag = 0
		}
		if h.beforeRequestWrite != nil && at != nil && !at.IsZero() {
			newAnchor, ok, err := h.beforeRequestWrite(hookCtx, tc, at, testSetID, lag)
			if err != nil {
				return err
			}
			if ok && !newAnchor.IsZero() {
				anchor = newAnchor
				lag = time.Since(anchor)
				if lag < 0 {
					lag = 0
				}
			}
		}
		measuredLag = lag
		return nil
	}
	getLag := func() time.Duration {
		mu.Lock()
		defer mu.Unlock()
		return measuredLag
	}
	return onGotConn, getLag
}

// beforeSimulate runs the before-simulate hook, which puts the run's clock at
// the test case's recorded request (at), or, under the proven switch for a
// test case whose recording lists mock.real destinations, then on real time
// (design v14 §3.4, F3). A freeze that fails is logged, as before; a real
// clock that cannot be had fails the case: it must not run at its recorded
// time against a dependency that answers at real time.
func (h *Hooks) beforeSimulate(ctx context.Context, tc *models.TestCase, at *time.Time, testSetID string) error {
	if provenswitch.On() && len(tc.Real) > 0 {
		rs, ok := h.instrumentation.(realSimulator)
		if !ok {
			return pkg.WrapSendAborted(fmt.Errorf("test case %s uses mock.real (%s), and this keploy's agent client cannot put it on the real clock", tc.Name, strings.Join(tc.Real, ", ")))
		}
		if err := rs.BeforeSimulateReal(ctx, at, testSetID, tc.Name, tc.Real); err != nil {
			// Whatever the hook began (a freeze, a coverage window) ends,
			// as after any case.
			if afterErr := h.instrumentation.AfterSimulate(ctx, tc.Name, testSetID); afterErr != nil {
				utils.LogError(h.logger, afterErr, "failed to call AfterSimulate hook")
			}
			return pkg.WrapSendAborted(err)
		}
		return nil
	}
	if err := h.instrumentation.BeforeSimulate(ctx, at, testSetID, tc.Name); err != nil {
		utils.LogError(h.logger, err, "failed to call BeforeSimulate hook")
	}
	return nil
}

// runLifeKey keys, in a test set's context, its run's own context
// (withRunLife).
type runLifeKey struct{}

// withRunLife marks set, a test set's context, with run, the context of the
// run it is part of, for the agent's hooks a test case calls
// (agentHookContext).
func withRunLife(set, run context.Context) context.Context {
	return context.WithValue(set, runLifeKey{}, run)
}

// agentHookContext is what SimulateRequest calls the agent's hooks on: the
// run's context when ctx is a test set's (withRunLife), and ctx otherwise.
// The set's context is cancelled at any instant: when the set's app exits
// (its watcher) or a test loop fails. A hook the agent answers with no body
// can still be waiting for that answer after the client has put its
// connection back in the pool (net/http, golang/go#82547); a cancel then
// closes the connection under the next request, which took it, and keploy's
// next read of the agent fails with the hook's cancel, on a context nothing
// cancelled ("failed to get scope windows ...: context canceled"). A set's
// app exiting does not cancel the run's context. What does: the user's stop,
// the run's teardown, and a failure on the run's errgroup (Start). That is
// the agent's unexpected exit, which ends a hook anyway (callHook), or, when
// the app is kept alive across sets (--keep-app-alive, or docker compose with
// mocks), the app's failure. That last one cuts hooks at any instant again,
// but the run then fails on the app's error, so no verdict rests on them.
// The test's own request stays on ctx: the app's exit ends it.
func agentHookContext(ctx context.Context) context.Context {
	if run, ok := ctx.Value(runLifeKey{}).(context.Context); ok {
		return run
	}
	return ctx
}

func (h *Hooks) SimulateRequest(ctx context.Context, tc *models.TestCase, testSetID string) (interface{}, error) {
	// The agent's hooks are keploy's own calls, on the run's context
	// (agentHookContext); the request to the app is on ctx.
	hookCtx := agentHookContext(ctx)

	// Extract URL replacements and port mappings: merge global + per-test-set
	// (test-set level overrides global for same key)
	urlReplacements, portMappings := mergeReplaceWith(h.cfg.Test, testSetID)

	switch tc.Kind {
	case models.HTTP:
		freezeBegan := time.Now()
		if err := h.beforeSimulate(hookCtx, tc, &tc.HTTPReq.Timestamp, testSetID); err != nil {
			return nil, err
		}
		onGotConn, getSendLag := h.makeSendWindowTracker(hookCtx, tc, &tc.HTTPReq.Timestamp, testSetID, freezeBegan)

		hostToUse := h.cfg.Test.Host
		if hostToUse == "" {
			hostToUse = "localhost"
		}

		// Compute effective config port:
		//   1. top-level port (all HTTP)
		//   2. ssePort overrides for SSE requests
		//   3. protocol-level port overrides per protocol
		configPort := effectiveHTTPConfigPort(tc, h.cfg.Test)

		// The test's URL carries the base path, and the request goes where it
		// says. test.host (localhost unless set), the recorded app_port and
		// the recorded Host header are where and what an app keploy starts is,
		// so they stay out (see pkg.SimulationConfig.TargetFromURL).
		if h.appAt != nil {
			h.noteHostUnused(ctx, hostToUse)
			hostToUse = ""
		}

		cfg := pkg.SimulationConfig{
			APITimeout: h.cfg.Test.APITimeout,
			// Under the switch only the user's own apiTimeout bounds the
			// app's answer (rule 15, row W1).
			Unbounded:       provenswitch.On() && !h.cfg.Test.APITimeoutSet,
			ConfigPort:      configPort,
			KeployPath:      h.cfg.Path,
			ConfigHost:      hostToUse,
			URLReplacements: urlReplacements,
			PortMappings:    portMappings,
			TargetFromURL:   h.appAt != nil,
			TLSConfig:       h.tlsConfig,

			TLSVerifiedAddrs:    h.verifiedTLSAddrs(),
			AppPortReachability: h.appPortReachability(),
			PublishedPort:       publishedPortsOf(h.logger, h.instrumentation).of(testSetID),
			ReplayCallerVia:     h.replayCallerVia(hookCtx, tc),
			ReplayCallerAuth:    h.replayCallerAuth(),
			OnGotConn:           onGotConn,
		}
		if h.appAt != nil {
			cfg.SentTo = func(target *url.URL, host, recordedHost string) { h.noteWhereSent(ctx, target, host, recordedHost) }
		}

		// Check if this is a streaming test case
		if pkg.IsHTTPStreamingTestCase(tc) {
			h.logger.Debug("Simulating HTTP streaming request", zap.Any("Test case", tc.Name))
			resp, err := pkg.SimulateHTTPStreaming(ctx, tc, testSetID, h.logger, cfg)

			if afterErr := h.afterSimulate(hookCtx, tc.Name, testSetID, getSendLag()); afterErr != nil {
				utils.LogError(h.logger, afterErr, "failed to call AfterSimulate hook")
			}

			return resp, err
		}

		// The test case by its name and its request's shape, never the
		// test case: it holds the recorded headers, bodies and metadata,
		// the app's credentials among them.
		h.logger.Debug("Simulating HTTP request", zap.String("testcase", tc.Name), zap.Any("metadata", utils.URLLogMeta(string(tc.HTTPReq.Method), tc.HTTPReq.URL)))
		resp, err := pkg.SimulateHTTP(ctx, tc, testSetID, h.logger, cfg)

		if err := h.afterSimulate(hookCtx, tc.Name, testSetID, getSendLag()); err != nil {
			utils.LogError(h.logger, err, "failed to call AfterSimulate hook")
		}

		return resp, err
	case models.GRPC_EXPORT:
		freezeBegan := time.Now()
		if err := h.beforeSimulate(hookCtx, tc, &tc.GrpcReq.Timestamp, testSetID); err != nil {
			return nil, err
		}
		onGotConn, getSendLag := h.makeSendWindowTracker(hookCtx, tc, &tc.GrpcReq.Timestamp, testSetID, freezeBegan)

		// The test case by its name and its method's path by its shape, as
		// an HTTP test's request: the report names the method whole.
		h.logger.Debug("Simulating gRPC request", zap.String("testcase", tc.Name), zap.String("method", utils.URLPathShape(&url.URL{Path: tc.GrpcReq.Headers.PseudoHeaders[":path"]})))
		hostToUse := h.cfg.Test.Host
		if hostToUse == "" {
			hostToUse = "localhost"
		}

		// A gRPC test has no URL for the base path to go in, so it goes to the
		// host the base path names in place of test.host. The base path's port
		// is the app's HTTP port: the test keeps the port it was recorded on,
		// or test.grpcPort.
		if h.appAt != nil {
			h.noteHostUnused(ctx, hostToUse)
			hostToUse = h.appAt.Hostname()
		}

		configPort := h.cfg.Test.GRPCPort
		if ps, ok := h.cfg.Test.Protocol["grpc"]; ok && ps.Port > 0 {
			configPort = ps.Port
		}

		// An explicit --base-path http://host[:port] opts ONLY that exact
		// host and port into SimulateGRPC's non-TLS cleartext fallback (never
		// https://, never other ports on the same host, never replaceWith
		// destinations, and still blocked once TLS succeeds to that address).
		var cleartextFallbackTarget string
		if h.appAt != nil && strings.EqualFold(h.appAt.Scheme, "http") {
			if host, port := h.appAt.Hostname(), portOf(h.appAt); host != "" && port != "" {
				cleartextFallbackTarget = net.JoinHostPort(host, port)
			}
		}

		resp, err := pkg.SimulateGRPC(ctx, tc, testSetID, h.logger, pkg.SimulationConfig{
			// A call recorded over TLS is replayed over TLS, verified as
			// an HTTPS test case is (SetReplayTLSConfig).
			TLSConfig:                   h.tlsConfig,
			CleartextGRPCFallbackHost:   h.cleartextGRPCFallbackHost,
			CleartextGRPCFallbackTarget: cleartextFallbackTarget,
			TLSVerifiedAddrs:            h.verifiedTLSAddrs(),
			// Bounds the response drain. Without it a bidi stream the server
			// holds open hangs the whole test set instead of failing one case.
			APITimeout: h.cfg.Test.APITimeout,
			// Under the switch only the user's own apiTimeout bounds the
			// app's answer (rule 15, row W1); a stream the app holds open
			// past its recording ends on its keepalives, not judged
			// (pkg.ErrStreamHeldOpen).
			Unbounded:       provenswitch.On() && !h.cfg.Test.APITimeoutSet,
			ConfigPort:      configPort,
			ConfigHost:      hostToUse,
			URLReplacements: urlReplacements,
			PortMappings:    portMappings,

			AppPortReachability: h.appPortReachability(),
			PublishedPort:       publishedPortsOf(h.logger, h.instrumentation).of(testSetID),
			ReplayCallerVia:     h.replayCallerVia(hookCtx, tc),
			ReplayCallerAuth:    h.replayCallerAuth(),
			OnGotConn:           onGotConn,
		})

		if err := h.afterSimulate(hookCtx, tc.Name, testSetID, getSendLag()); err != nil {
			utils.LogError(h.logger, err, "failed to call AfterSimulate hook")
		}

		return resp, err

	default:
		return nil, fmt.Errorf("unsupported test case kind: %s", tc.Kind)
	}

}

// replayCallerVia is where a test case that recorded its caller is sent so
// that the app is shown that caller (pkg.SimulationConfig.ReplayCallerVia):
// the agent's API address, from an instrumentation that knows the agent
// forwards replayed calls (pkg.ReplayCallerRouter), else "" and every test
// goes to the app as before. Never for a run against a base path (appAt):
// keploy runs no app there, and the tests go where the base path says. The
// agent is not asked for a test that recorded no caller (tc.ClientAddr):
// there is nothing to show the app, and the ask would only delay the test.
func (h *Hooks) replayCallerVia(ctx context.Context, tc *models.TestCase) string {
	if h.appAt != nil || tc == nil || tc.ClientAddr == "" {
		return ""
	}
	r, ok := h.instrumentation.(pkg.ReplayCallerRouter)
	if !ok || r == nil {
		return ""
	}
	return r.ReplayCallerVia(ctx)
}

// replayCallerAuth is the credential a test case sent through the agent
// carries (pkg.SimulationConfig.ReplayCallerAuth): the agent's control-plane
// token, as the instrumentation sends it on the agent's API, or "".
func (h *Hooks) replayCallerAuth() string {
	r, ok := h.instrumentation.(pkg.ReplayCallerRouter)
	if !ok || r == nil {
		return ""
	}
	return r.ReplayCallerAuth()
}

// noteHostUnused says, once a run, that the test.host the user set is not where
// the tests are sent, because the base path names the host. localhost is what
// test.host is when nobody set it, so it is not worth a line. Each host by its
// labels' shape beside its tag in ctx's session (models.HostLogName; an IP
// address whole): a host name is traffic, which the console and the report
// name whole.
func (h *Hooks) noteHostUnused(ctx context.Context, host string) {
	if host == "localhost" || host == h.appAt.Hostname() {
		return
	}
	h.hostUnused.Do(func() {
		h.logger.Warn("test.host is not used: a base path that names a host is where the tests are sent",
			zap.String("host", models.HostLogName(ctx, host)), zap.String("basePath", targetLogName(ctx, h.appAt.String())),
			zap.String("next_step", "leave test.host (--host) unset for a run against a base path, or put the host you meant in --base-path"))
	})
}

// noteWhereSent says, once a run each, where a request of a run against a
// base path goes other than where the base path or the recording would have
// it go: to another port than the one written in the base path (test.port and
// replaceWith move it), or under another Host than the one its test was
// recorded with. An app that checks the name it is asked for under, or writes
// it into its answers, answers differently from its recording then, and
// nothing else in the run says why.
func (h *Hooks) noteWhereSent(ctx context.Context, target *url.URL, host, recordedHost string) {
	if port := portOf(h.appAt); port != "" && portOf(target) != port {
		h.portUnused.Do(func() {
			h.logger.Warn("the port in the base path is not used: test.port or a replaceWith rule replaces it",
				zap.String("port", portOf(target)), zap.String("basePathPort", port), zap.String("basePath", targetLogName(ctx, h.appAt.String())),
				zap.String("next_step", "drop test.port (--port) or the replaceWith rule for a run against a base path, or put the port the app listens on in --base-path"))
		})
	}
	if recordedHost != "" && recordedHost != host {
		h.recordedHostUnsent.Do(func() {
			h.logger.Info("the tests ask for the app under the address they are sent to, not under the Host header they were recorded with",
				// Both by their labels' shape beside their tags in ctx's
				// session (models.HostLogName): a host name is traffic.
				zap.String("host", models.HostLogName(ctx, host)), zap.String("recordedHost", models.HostLogName(ctx, recordedHost)),
				zap.String("next_step", "if the app answers by the name it is asked for, give --base-path a name that reaches it and that it answers to"))
		})
	}
}

// portOf is the port a URL reaches: the one it writes, else its scheme's
// (80 for http, 443 for https); "" for neither.
func portOf(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	}
	return ""
}

// appPortReachability is the instrumentation's answer to "can this address ever
// reach the app?" when it has one (Docker mode), else nil: a refused test is
// then re-sent as an app still starting, as before.
func (h *Hooks) appPortReachability() pkg.AppPortReachability {
	return appPortReachabilityOf(h.instrumentation)
}

func effectiveHTTPConfigPort(tc *models.TestCase, cfg config.Test) uint32 {
	configPort := cfg.Port

	// Header-based SSE detection works for actual SSE streams but fails for CORS preflights
	// (OPTIONS), which usually don't have "text/event-stream" headers.
	isSSE := pkg.IsSSERequest(tc)

	// If this request was recorded on the configured SSE port, treat it as SSE even if it
	// doesn't look like SSE based on headers (e.g., OPTIONS preflight).
	if !isSSE && tc != nil && tc.AppPort > 0 && cfg.SSEPort > 0 && uint32(tc.AppPort) == cfg.SSEPort {
		isSSE = true
	}

	if isSSE {
		if cfg.SSEPort > 0 {
			configPort = cfg.SSEPort
		}
		if ps, ok := cfg.Protocol["sse"]; ok && ps.Port > 0 {
			configPort = ps.Port
		}
	} else {
		if ps, ok := cfg.Protocol["http"]; ok && ps.Port > 0 {
			configPort = ps.Port
		}
	}

	return configPort
}

// mergeReplaceWith extracts and merges URL replacements and port mappings
// from global and per-test-set replaceWith configuration. It is a free function
// (reading only config.Test) so the reset-resend readiness probe can resolve the
// same effective dial target the simulation uses — see resolveProbeTarget.
func mergeReplaceWith(testCfg config.Test, testSetID string) (map[string]string, map[uint32]uint32) {
	rw := testCfg.ReplaceWith
	hasData := len(rw.Global.URL) > 0 || len(rw.Global.Port) > 0 || len(rw.TestSets) > 0
	if !hasData {
		return nil, nil
	}

	urlReplacements := make(map[string]string)
	portMappings := make(map[uint32]uint32)

	// Start with global replacements
	for k, v := range rw.Global.URL {
		urlReplacements[k] = v
	}
	for k, v := range rw.Global.Port {
		portMappings[k] = v
	}

	// Override/add with per-test-set replacements
	if tsRW, ok := rw.TestSets[testSetID]; ok {
		for k, v := range tsRW.URL {
			urlReplacements[k] = v
		}
		for k, v := range tsRW.Port {
			portMappings[k] = v
		}
	}

	if len(urlReplacements) == 0 {
		urlReplacements = nil
	}
	if len(portMappings) == 0 {
		portMappings = nil
	}
	return urlReplacements, portMappings
}

func (h *Hooks) BeforeTestRun(ctx context.Context, testRunID string) error {
	h.logger.Debug("BeforeTestRun hook executed", zap.String("testRunID", testRunID))

	if err := h.instrumentation.BeforeTestRun(ctx, testRunID); err != nil {
		utils.LogError(h.logger, err, "failed to call BeforeTestRun hook")
	}

	return nil
}

func (h *Hooks) BeforeTestSetCompose(ctx context.Context, testRunID string, testSetID string, firstRun bool) error {
	h.logger.Debug("BeforeTestSetCompose hook executed", zap.String("testRunID", testRunID), zap.String("testSetID", testSetID))

	// Deliberately no log.RotateDebugFileForTestSet here. The CLI's
	// debug log stays at a single <cfg.Path>/cloud-debug.log for the
	// whole run; only the agent's debug log rotates per test set
	// (handled by HandleBeforeTestSetCompose in the agent process).

	if err := h.instrumentation.BeforeTestSetCompose(ctx, testRunID, testSetID, firstRun); err != nil {
		utils.LogError(h.logger, err, "failed to call BeforeTestSetCompose hook")
	}

	return nil
}

func (h *Hooks) BeforeTestSetReplay(ctx context.Context, testSetID string) error {
	h.logger.Debug("BeforeTestSetReplay hook executed", zap.String("testSetID", testSetID))
	return nil
}

func (h *Hooks) BeforeTestResult(ctx context.Context, testRunID string, testSetID string, testCaseResults []models.TestResult) error {
	h.logger.Debug("BeforeTestResult called")
	return nil
}

func (h *Hooks) AfterTestSetRun(ctx context.Context, testSetID string, status bool) error {
	return nil
}

func (h *Hooks) BeforeTestSetRun(ctx context.Context, testSetID string) error {
	return nil
}

// setHaltKey marks the context AfterTestSetRun is called with for a set that
// halted (WithSetHalt).
type setHaltKey struct{}

// WithSetHalt is ctx for AfterTestSetRun of a set that halted, for reason:
// the run's stop names the set with it. The replayer calls it; a TestHooks
// implementation's tests call it to build the context that end is told with.
func WithSetHalt(ctx context.Context, reason string) context.Context {
	return context.WithValue(ctx, setHaltKey{}, reason)
}

// SetHalt reports whether ctx, the context a TestHooks' AfterTestSetRun is
// called with, says that set halted: its application exited (APP_HALTED,
// APP_FAULT, or a docker compose stack that went down under it), or an
// internal error of keploy's stopped the run in it (INTERNAL_ERR). reason is
// what the run's stop names the set with, such as "the application exited
// during test-set test-set-0 with exit code 4: ...", and the run fails for
// it. Its tests that got no verdict got none because of this end, not for a
// difference in the app's answers.
//
// Most such sets end the run: their status is false and no set runs after
// them. Under docker compose, a stack per set, the run goes on past a set
// whose application exited, to the next set on a stack of its own; and a set
// whose application halted on one attempt and ran to a verdict on another (a
// flaky check's) has the status of its last attempt, true where that one
// passed. ctx may have ended already, with the application's exit as its
// cause: a hook that still writes detaches from it.
func SetHalt(ctx context.Context) (reason string, halted bool) {
	reason, halted = ctx.Value(setHaltKey{}).(string)
	return reason, halted
}

// setHaltAppLogsKey marks the application's last log lines in the context
// AfterTestSetRun is called with for a set that halted (WithSetHaltAppLogs).
type setHaltAppLogsKey struct{}

// WithSetHaltAppLogs is ctx with appLogs, the application's last log lines
// keploy took at the exit SetHalt(ctx) names. The replayer calls it; a
// TestHooks implementation's tests call it to build the context that end is
// told with.
func WithSetHaltAppLogs(ctx context.Context, appLogs string) context.Context {
	return context.WithValue(ctx, setHaltAppLogsKey{}, appLogs)
}

// SetHaltAppLogs is, for a set that halted because its application exited
// (SetHalt), the application's last log lines keploy took when it saw that
// exit: what the set's report keeps as its app_logs, the last lines that are
// not blank, with no terminal escapes. It is "" when the set did not halt,
// when its halt was an internal error of keploy's, or when keploy took no
// lines. They are the application's own output, not redacted: a hook that
// shows them anywhere but the set's own report redacts and bounds them first.
func SetHaltAppLogs(ctx context.Context) string {
	appLogs, _ := ctx.Value(setHaltAppLogsKey{}).(string)
	return appLogs
}

// setRefusalKey marks the context AfterTestSetRun is called with for a set
// that failSetRefusedMock refused (WithSetRefusal).
type setRefusalKey struct{}

// WithSetRefusal is ctx for AfterTestSetRun of a set that failed unrun because
// one of its mocks was refused (models.MockPayloadRefusal). The replayer calls
// it; a TestHooks implementation's tests call it to build the context that end
// is told with. Passing a nil refusal returns ctx unchanged.
func WithSetRefusal(ctx context.Context, refusal *models.MockPayloadRefusal) context.Context {
	if refusal == nil {
		return ctx
	}
	return context.WithValue(ctx, setRefusalKey{}, refusal)
}

// SetRefusal reports whether ctx, the context a TestHooks' AfterTestSetRun is
// called with, says that set was refused unrun because one of its mocks was
// refused (models.MockPayloadRefusal). When ok is true, refusal is non-nil.
func SetRefusal(ctx context.Context) (refusal *models.MockPayloadRefusal, ok bool) {
	refusal, ok = ctx.Value(setRefusalKey{}).(*models.MockPayloadRefusal)
	if !ok || refusal == nil {
		return nil, false
	}
	return refusal, true
}

// agentGoneKey marks a context whose run has no agent left to call
// (withoutAgent).
type agentGoneKey struct{}

// withoutAgent is ctx for a run-level hook whose run's agent has gone: under
// docker compose without a kept stack it goes down with each test set's
// stack. The hook's own work still runs; only its call to the agent is left
// out, which nothing would answer.
func withoutAgent(ctx context.Context) context.Context {
	return context.WithValue(ctx, agentGoneKey{}, true)
}

// agentGone reports whether ctx says its run's agent has gone (withoutAgent).
func agentGone(ctx context.Context) bool {
	gone, _ := ctx.Value(agentGoneKey{}).(bool)
	return gone
}

func (h *Hooks) AfterTestRun(ctx context.Context, testRunID string, testSetIDs []string, coverage models.TestCoverage) error {
	h.logger.Debug("AfterTestRun hook executed", zap.String("testRunID", testRunID), zap.Any("testSetIDs", testSetIDs), zap.Any("coverage", coverage))
	if agentGone(ctx) {
		h.logger.Debug("not calling the agent's after-test-run hook: under docker compose it went down with the last test set's stack")
		return nil
	}

	if err := h.instrumentation.AfterTestRun(ctx, testRunID, testSetIDs, coverage); err != nil {
		// Under the proven switch the agent's end of the run is part of the
		// run's checks: an enterprise agent refuses it when it could not
		// write the row of a program it saw off the run's clock. The error
		// is the caller's (models.AgentRunUnfinishedError), so that it does
		// not judge the run on checks the agent did not finish; the caller
		// logs it.
		if provenswitch.On() {
			return models.AgentRunUnfinished(ctx, err)
		}
		utils.LogError(h.logger, err, "failed to call AfterTestRun hook")
	}
	return nil
}

func (h *Hooks) GetConsumedMocks(ctx context.Context) ([]models.MockState, error) {
	consumedMocks, err := h.instrumentation.GetConsumedMocks(ctx)
	if err != nil {
		h.logger.Error("failed to get consumed mocks", zap.Error(err))
		return nil, err
	}
	return consumedMocks, nil
}

// GetNoisyTestCaseNames is a no-op in the default Hooks implementation.
// Callers that embed custom TestHooks should override this to return the
// noisy test case names collected during BeforeTestResult processing.
func (h *Hooks) GetNoisyTestCaseNames(testSetID string) []string {
	return nil
}
