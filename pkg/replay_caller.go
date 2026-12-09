package pkg

import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/replaycaller"
)

// ReplayCallerRouter is the optional extension of a replay's
// instrumentation that knows where keploy's agent forwards replayed calls
// (pkg/replaycaller): the agent's API address (host:port), for
// SimulationConfig.ReplayCallerVia, or "" where it does not (an agent that
// does not say models.CapabilityReplayCaller, one not in test mode, or no
// agent). An instrumentation without it (a Kubernetes proxy's, an embedder's)
// sends every test case to the app, as before.
type ReplayCallerRouter interface {
	ReplayCallerVia(ctx context.Context) string
	// ReplayCallerAuth is the agent's control-plane credential, as the
	// Authorization header of its API carries it ("Bearer <token>"), or ""
	// for an agent with no token: a replayed call carries it, and the agent
	// serves none without it (SimulationConfig.ReplayCallerAuth).
	ReplayCallerAuth() string
}

// replayDial is a dial of the app's connection for one test case.
type replayDial func(ctx context.Context, network, addr string) (net.Conn, error)

// replayCallerDial is the dial a test case's connections to the app go
// through so that the app is shown the caller its recording kept
// (TestCase.ClientAddr): to the agent at cfg.ReplayCallerVia, with a PROXY
// line naming that caller and the app's port appPort (replaycaller.Dial). Nil
// (the test goes to the app directly, as before) unless every one of these
// holds:
//   - the replay knows the agent forwards replayed calls (ReplayCallerVia);
//   - the test goes to an app keploy runs, not to the base path's
//     (TargetFromURL), and its app port is known (appPort);
//   - KEPLOY_INGRESS_CLIENT_ADDR does not turn the naming of callers off;
//   - the test recorded a caller, an address and a port;
//   - the test goes to the port it was recorded on: target, where everything
//     that moves a test (ResolveTestTarget: test.port, a protocol's port,
//     replaceWith, test.host) has been applied, is on appPort, and no
//     replaceWith rule matched original, the recorded URL or authority;
//   - the test goes to the app keploy runs here: target's host is the
//     loopback ("localhost" or a loopback address), or the host the test was
//     recorded at (replayHostIsTheApps). The agent dials the app's appPort in
//     the app's own network namespace: a test the user sent elsewhere
//     (another port, another host, as test.host does) is sent where they
//     said.
//
// isHTTP says whether original and target are URLs (else authorities).
func replayCallerDial(cfg SimulationConfig, tc *models.TestCase, original, target string, appPort uint16, isHTTP bool) replayDial {
	if cfg.ReplayCallerVia == "" || cfg.TargetFromURL || appPort == 0 || tc == nil || replaycaller.OffInEnv() {
		return nil
	}
	caller, err := netip.ParseAddrPort(tc.ClientAddr)
	if err != nil || caller.Port() == 0 || caller.Addr().Unmap().IsUnspecified() {
		return nil
	}
	if _, _, replaced := urlReplacement(original, cfg.URLReplacements); replaced {
		return nil
	}
	host, port, ok := replayHostPort(target, isHTTP)
	if !ok || port != strconv.Itoa(int(appPort)) {
		return nil
	}
	if !replayHostIsTheApps(host, original, isHTTP) {
		return nil
	}
	via, auth, h := cfg.ReplayCallerVia, cfg.ReplayCallerAuth, replaycaller.For(caller, appPort)
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		// The connection names the address the test was sent to as its peer,
		// as a direct dial's would (replaycaller.DialOptions.Remote): resolved
		// as the transport would resolve it, the agent's line naming the
		// app's own port in its own network namespace instead.
		var remote net.Addr
		if ra, err := net.ResolveTCPAddr(network, addr); err == nil {
			remote = ra
		}
		return replaycaller.Dial(ctx, via, h, replaycaller.DialOptions{Remote: remote, Auth: auth})
	}
}

// replayHostPort is the host and port a test goes to: target as a URL (an
// HTTP test, the scheme's port when it names none) or as an authority (a
// gRPC one). ok is false for one that is neither.
func replayHostPort(target string, isHTTP bool) (host, port string, ok bool) {
	if isHTTP {
		u, err := url.Parse(target)
		if err != nil {
			return "", "", false
		}
		host, port = urlHostPort(u)
		return host, port, true
	}
	host, port, err := net.SplitHostPort(target)
	return host, port, err == nil
}

// replayHostIsTheApps reports whether host, where a test goes, is the app
// keploy runs here, which the agent reaches on its own loopback: "localhost"
// or a loopback address (test.host's default, and what a user names the app
// on this host with), or the host the test was recorded at (original), which
// nothing moved. Any other host is one the user sent the test to (test.host
// naming another machine), and the test goes there, not through the agent.
func replayHostIsTheApps(host, original string, isHTTP bool) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if a, err := netip.ParseAddr(host); err == nil && a.Unmap().IsLoopback() {
		return true
	}
	recorded, _, ok := replayHostPort(original, isHTTP)
	return ok && strings.EqualFold(host, recorded)
}
