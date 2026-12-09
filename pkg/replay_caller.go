package pkg

import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"strconv"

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
//     replaceWith) has been applied, is on appPort, and no replaceWith rule
//     matched original, the recorded URL or authority. The agent dials the
//     app's appPort in the app's own network namespace: a test the user sent
//     elsewhere (another port, another host) is sent where they said.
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
	var port string
	if isHTTP {
		u, err := url.Parse(target)
		if err != nil {
			return nil
		}
		_, port = urlHostPort(u)
	} else if _, port, err = net.SplitHostPort(target); err != nil {
		return nil
	}
	if port != strconv.Itoa(int(appPort)) {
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
