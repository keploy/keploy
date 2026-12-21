package replay

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/internal/testnet"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// acceptOnlyListener mimics docker's userland proxy in the failure state: it
// ACCEPTS the connection (so a TCP-accept gate is satisfied instantly) and then
// closes it without ever speaking HTTP, so no request can complete.
func acceptOnlyListener(t *testing.T) (host, port string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close() // accepted, then reset — exactly the docker-proxy shape
		}
	}()
	h, p, _ := net.SplitHostPort(ln.Addr().String())
	return h, p
}

// countingListener is acceptOnlyListener that also reports how many
// connections were made to it.
//
// The disable-probe contract is "no connect-then-close happens", and
// elapsed time cannot express that: against a listener that accepts
// instantly, a probe that IS made still returns in microseconds, so a
// wall-clock assertion passes whether or not the flag was honoured. The
// hazard being guarded against is the connection itself.
func countingListener(t *testing.T) (host, port string, conns *atomic.Int64) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var n atomic.Int64
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			n.Add(1)
			_ = c.Close()
		}
	}()
	h, p, _ := net.SplitHostPort(ln.Addr().String())
	return h, p, &n
}

func gateCfg(ceiling time.Duration) *config.Config {
	c := &config.Config{}
	if ceiling > 0 {
		defaultHealthPollTimeout = ceiling
	} else {
		defaultHealthPollTimeout = config.DefaultHealthPollTimeout
	}
	return c
}

// THE REGRESSION. A port that accepts TCP but never serves HTTP must NOT be
// accepted as ready for an HTTP app. This is the parse-server-linux failure:
// docker-proxy binds and accepts the instant the container is created, ~17-28s
// before the app inside is listening, so a TCP-accept gate passes immediately and
// replay fires into a port that resets its first request (status_code got=0 on
// the first test of the set).
func TestGateOnAppAddress_AcceptOnlyPortIsNotReadyForAnHTTPApp(t *testing.T) {
	host, port := acceptOnlyListener(t)
	core, logs := observer.New(zapcore.DebugLevel)

	start := time.Now()
	ok := gateOnAppAddress(context.Background(), zap.New(core), gateCfg(700*time.Millisecond),
		host, port, "test", httpProbeTarget{scheme: "http", host: host, port: port, ok: true})
	elapsed := time.Since(start)

	if !ok {
		t.Fatal("gate must stay best-effort and return true on timeout, never fail the run")
	}
	if elapsed < 500*time.Millisecond {
		t.Fatalf("gate returned after %v — it accepted a TCP-only port as ready for an HTTP app, "+
			"which is exactly the docker-proxy false-ready that fails the first test", elapsed)
	}
	if n := len(logs.FilterMessageSnippet("never completed an HTTP round-trip").All()); n != 1 {
		t.Fatalf("expected the HTTP-escalation warning, got %d", n)
	}
}

// The same port MUST still satisfy the gate for a non-HTTP app (MySQL, Redis,
// gRPC-only): probing it with HTTP could never parse a response, so escalating
// would burn the whole ceiling on every run. TCP accept is all we can prove.
func TestGateOnAppAddress_AcceptOnlyPortIsReadyForANonHTTPApp(t *testing.T) {
	host, port := acceptOnlyListener(t)

	start := time.Now()
	ok := gateOnAppAddress(context.Background(), zap.NewNop(), gateCfg(5*time.Second),
		host, port, "test", httpProbeTarget{})
	elapsed := time.Since(start)

	if !ok {
		t.Fatal("non-HTTP app must pass on TCP accept")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("non-HTTP app waited %v — the HTTP stage must be skipped entirely, "+
			"or every non-HTTP replay pays the ceiling", elapsed)
	}
}

// A genuinely serving app satisfies the gate immediately, so the raised ceiling
// costs a ready app nothing.
func TestGateOnAppAddress_ServingAppIsReadyImmediately(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound) // any completed response proves serving
	}))
	defer srv.Close()
	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())

	start := time.Now()
	ok := gateOnAppAddress(context.Background(), zap.NewNop(), gateCfg(3*time.Minute), host, port, "test",
		httpProbeTarget{scheme: "http", host: host, port: port, ok: true})
	if !ok {
		t.Fatal("a serving app must pass the gate")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("a ready app waited %v; the gate must satisfy on the first probe", elapsed)
	}
}

// For an application whose process keploy does not run, both stages share
// --health-poll-timeout, as on main. An address that accepts only as the
// ceiling runs out leaves no time for the HTTP stage: the gate fires the tests
// at once, starts no HTTP probe, and so says nothing about one.
func TestGateOnAppAddress_AnAcceptThatSpendsTheCeilingStartsNoHTTPStage(t *testing.T) {
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	core, logs := observer.New(zapcore.DebugLevel)

	// A ceiling of a nanosecond is spent by the time the address accepts the
	// gate's first dial, which it makes whatever the ceiling.
	if !gateOnAppAddress(context.Background(), zap.New(core), gateCfg(time.Nanosecond), host, port, "test",
		httpProbeTarget{scheme: "http", host: host, port: port, ok: true}) {
		t.Fatal("not ready, want the tests fired once the address accepted")
	}
	if n := requests.Load(); n != 0 {
		t.Errorf("the gate sent %d HTTP probes with no time left for them, want none", n)
	}
	if n := logs.FilterMessageSnippet("never completed an HTTP round-trip").Len(); n != 0 {
		t.Errorf("said %d times that no HTTP round-trip completed, when none was tried", n)
	}
}

// An operator-supplied health path must actually be the path requested.
func TestGateOnAppAddress_UsesConfiguredHealthPath(t *testing.T) {
	got := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case got <- r.URL.Path:
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())

	cfg := gateCfg(10 * time.Second)
	cfg.Test.HealthPath = "healthz" // deliberately missing the leading slash
	if !gateOnAppAddress(context.Background(), zap.NewNop(), cfg, host, port, "test",
		httpProbeTarget{scheme: "http", host: host, port: port, ok: true}) {
		t.Fatal("gate should pass against a serving app")
	}
	select {
	case p := <-got:
		if p != "/healthz" {
			t.Fatalf("probed %q, want /healthz — the configured health path was ignored", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("app never received the probe")
	}
}

// REGRESSION (review finding 1): stage 2 must probe the address the recorded
// tests actually DIAL, not whatever the docker/compose heuristic guessed.
//
// dockerPublishedHostPort returns the FIRST -p flag with no check that it is the
// HTTP port, so for `-p 5432:5432 -p 8080:8080` the gated address is the
// database. Stage 1 passes instantly (the port is bound), and an earlier revision
// then ran stage 2 against that same port — where HTTP can never answer — burning
// the whole ceiling on EVERY run, not just a cold start.
func TestGateOnAppAddress_ProbesTheResolvedTargetNotTheGatedPort(t *testing.T) {
	// The "published port" the heuristic picked: accepts TCP, never speaks HTTP.
	dbHost, dbPort := acceptOnlyListener(t)
	// The address the recorded tests actually dial: a real HTTP server.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	appHost, appPort, _ := net.SplitHostPort(srv.Listener.Addr().String())

	start := time.Now()
	ok := gateOnAppAddress(context.Background(), zap.NewNop(), gateCfg(10*time.Second),
		dbHost, dbPort, "docker-published-port",
		httpProbeTarget{scheme: "http", host: appHost, port: appPort, ok: true})
	elapsed := time.Since(start)

	if !ok {
		t.Fatal("gate must pass")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("gate took %v — stage 2 probed the GATED port instead of the resolved dial "+
			"target, so a multi-port app burns the full ceiling on every run", elapsed)
	}
}

// resolveTestSetProbeTarget must license stage 2 from EVIDENCE and decline when
// it has none — an empty or non-HTTP set leaves the gate TCP-only.
func TestResolveTestSetProbeTarget(t *testing.T) {
	cfg := config.Test{}
	if got := resolveTestSetProbeTarget(context.Background(), cfg, nil, "test-set-0", zap.NewNop(), nil, nil); got.ok {
		t.Error("an empty test set proves nothing and must not license HTTP probing")
	}
	if got := resolveTestSetProbeTarget(context.Background(), cfg, []*models.TestCase{nil}, "test-set-0", zap.NewNop(), nil, nil); got.ok {
		t.Error("a nil entry must not license HTTP probing")
	}
	if got := resolveTestSetProbeTarget(context.Background(), cfg, []*models.TestCase{{Kind: models.GRPC_EXPORT}}, "test-set-0", zap.NewNop(), nil, nil); got.ok {
		t.Error("a non-HTTP test set must not license HTTP probing")
	}
	// A recorded HTTP case resolves to the address the simulation would dial.
	tc := &models.TestCase{Kind: models.HTTP}
	tc.HTTPReq.URL = "http://localhost:6219/parse/health"
	got := resolveTestSetProbeTarget(context.Background(), cfg, []*models.TestCase{{Kind: models.GRPC_EXPORT}, tc}, "test-set-0", zap.NewNop(), nil, nil)
	if !got.ok {
		t.Fatal("a recorded HTTP test case must resolve a probe target")
	}
	if got.port != "6219" || got.scheme != "http" {
		t.Fatalf("resolved %s://%s:%s, want scheme http and port 6219", got.scheme, got.host, got.port)
	}
}

// portReach reports the listed ports unreachable from the host, as the Docker
// instrumentation does for a port the run command does not publish, and counts
// the questions per address.
type portReach struct {
	unreachable map[uint16]bool
	asked       map[string]int
}

func (p *portReach) UnreachableAppPort(_ context.Context, host string, port, _ uint16) string {
	p.asked[net.JoinHostPort(host, strconv.Itoa(int(port)))]++
	if p.unreachable[port] {
		return "it is not published on the host"
	}
	return ""
}

// The readiness gate must not probe a test the host can never reach. The
// first test of a set recorded on an unpublished port (an app calling its own
// in-container server during startup) made the gate spend its whole ceiling,
// 3 minutes by default, on every set before warning that the app "never
// completed an HTTP round-trip": the probe target is the first reachable test
// instead, and each address is asked about once.
func TestResolveTestSetProbeTargetSkipsAnUnreachableTest(t *testing.T) {
	tcOn := func(port int) *models.TestCase {
		tc := &models.TestCase{Kind: models.HTTP, AppPort: uint16(port)}
		tc.HTTPReq.URL = "http://localhost:" + strconv.Itoa(port) + "/echo"
		return tc
	}
	reach := &portReach{unreachable: map[uint16]bool{8096: true}, asked: map[string]int{}}
	got := resolveTestSetProbeTarget(context.Background(), config.Test{},
		[]*models.TestCase{tcOn(8096), tcOn(8096), tcOn(8095)}, "test-set-0", zap.NewNop(), reach, nil)
	if !got.ok || got.port != "8095" {
		t.Fatalf("probe target = %+v, want the reachable test on 8095", got)
	}
	if reach.asked["localhost:8096"] != 1 || reach.asked["localhost:8095"] != 1 {
		t.Errorf("asked %v, want each address once", reach.asked)
	}

	// Nothing reachable: no HTTP stage at all (the TCP-accept gate only), not
	// a probe of an address that cannot answer.
	reach = &portReach{unreachable: map[uint16]bool{8096: true}, asked: map[string]int{}}
	if got := resolveTestSetProbeTarget(context.Background(), config.Test{},
		[]*models.TestCase{tcOn(8096)}, "test-set-0", zap.NewNop(), reach, nil); got.ok {
		t.Errorf("probe target = %+v for a set with no reachable test, want none", got)
	}
}

// remapReach is the Docker instrumentation for an app whose port 8080 is
// published on host port publishedOn: a test reaches the app at that host port
// for app port 8080, and nowhere else. It records every question.
type remapReach struct {
	publishedOn uint16
	mu          sync.Mutex
	asked       []string
}

func (r *remapReach) UnreachableAppPort(_ context.Context, host string, port, appPort uint16) string {
	r.mu.Lock()
	r.asked = append(r.asked, fmt.Sprintf("%s for %d", net.JoinHostPort(host, strconv.Itoa(int(port))), appPort))
	r.mu.Unlock()
	if port == r.publishedOn && appPort == 8080 {
		return ""
	}
	return fmt.Sprintf("host port %d does not lead to the app's port %d", port, appPort)
}

// A compose app publishing "18067:8080", recorded on 8080 and replayed with
// --port 18067: the readiness gate's HTTP stage probes the host port the tests
// go to, asking about it for the app's port they were recorded on. Asked about
// the host port alone, the probe was dropped as unreachable, the gate passed on
// docker's own listener accepting a connection, and the first test was sent to
// an app still starting. Here the gate waits for the app's answer.
func TestTheReadinessGateProbesAHostPortPublishedToTheAppsPort(t *testing.T) {
	defer func(first, max time.Duration) { probeReachRecheckFirst, probeReachRecheckMax = first, max }(probeReachRecheckFirst, probeReachRecheckMax)
	probeReachRecheckFirst, probeReachRecheckMax = 20*time.Millisecond, 40*time.Millisecond

	// The app answers only after a few probes, as one still starting does.
	var probes atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if probes.Add(1) < 3 {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("cannot drop the connection")
				return
			}
			conn, _, _ := hj.Hijack()
			_ = conn.Close()
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	n, _ := strconv.Atoi(port)

	tc := &models.TestCase{Kind: models.HTTP, AppPort: 8080}
	tc.HTTPReq.URL = "http://127.0.0.1:18057/"
	reach := &remapReach{publishedOn: uint16(n)}
	cfg := config.Test{Host: host, Port: uint32(n)}
	probe := resolveTestSetProbeTarget(context.Background(), cfg, []*models.TestCase{tc}, "test-set-0", zap.NewNop(), reach, nil)
	if !probe.ok || probe.port != port {
		t.Fatalf("probe target = %+v, want the host port %s the tests are sent to", probe, port)
	}

	core, logs := observer.New(zapcore.DebugLevel)
	if !gateOnAppAddress(context.Background(), zap.New(core), gateCfg(30*time.Second), host, port, "compose-published-port", probe) {
		t.Fatal("gate must pass")
	}
	if probes.Load() < 3 {
		t.Errorf("the gate passed after %d probes, before the app answered", probes.Load())
	}
	if confirmed := logs.FilterMessageSnippet("app readiness confirmed").Len(); confirmed != 1 {
		t.Errorf("readiness not confirmed by a round-trip: %v", logs.All())
	}
	reach.mu.Lock()
	defer reach.mu.Unlock()
	if len(reach.asked) == 0 {
		t.Fatal("reach was never asked")
	}
	want := fmt.Sprintf("%s for 8080", net.JoinHostPort(host, port))
	for _, q := range reach.asked {
		if q != want {
			t.Errorf("asked %q, want every question about %q", q, want)
		}
	}
}

// --port sends every HTTP test to one host port, including tests recorded on
// another app port than the one it is published to (an app calling its own
// in-container server is recorded as ingress on that server's port). Such a
// test first in the set is unreachable there; a later test at the same address,
// recorded on the app's published port, is not, and is the one to probe.
func TestResolveTestSetProbeTargetAsksAboutAnAddressForEachAppPort(t *testing.T) {
	const hostPort = 18067
	tcOn := func(appPort uint16) *models.TestCase {
		tc := &models.TestCase{Kind: models.HTTP, AppPort: appPort}
		tc.HTTPReq.URL = "http://127.0.0.1:18057/"
		return tc
	}
	reach := &remapReach{publishedOn: hostPort}
	got := resolveTestSetProbeTarget(context.Background(), config.Test{Port: hostPort},
		[]*models.TestCase{tcOn(9000), tcOn(9000), tcOn(8080), tcOn(8080)}, "test-set-0", zap.NewNop(), reach, nil)
	if !got.ok || got.port != strconv.Itoa(hostPort) || got.appPort != 8080 {
		t.Fatalf("probe target = %+v, want host port %d for the test recorded on 8080", got, hostPort)
	}
	reach.mu.Lock()
	defer reach.mu.Unlock()
	want := []string{"localhost:18067 for 9000", "localhost:18067 for 8080"}
	if !slices.Equal(reach.asked, want) {
		t.Errorf("asked %v, want %v: each address once for each app port", reach.asked, want)
	}
}

// startingThenLoopbackReach is the Docker instrumentation for an app port that
// is published but where the app turns out to listen only on 127.0.0.1: until
// the app listens, nothing can be said about the port; from then on, the host
// cannot reach it.
type startingThenLoopbackReach struct {
	port  string
	asks  atomic.Int64
	after int64 // the ask from which the app is listening
}

func (s *startingThenLoopbackReach) UnreachableAppPort(_ context.Context, _ string, port, _ uint16) string {
	if strconv.Itoa(int(port)) != s.port {
		return ""
	}
	if s.asks.Add(1) < s.after {
		return ""
	}
	return "the app listens on port " + s.port + " only on 127.0.0.1 inside the container"
}

// The probe target is chosen as the app starts, and whether the app listens
// where a published port reaches it is unknown until it listens. When it turns
// out to listen only on 127.0.0.1 (the app's own internal server, recorded as
// ingress), docker accepts every probe and drops it, and the gate used to spend
// its whole ceiling (3 minutes by default) there before warning that the app
// never answered. It asks again while probing and moves on to the set's next
// test, which answers.
func TestGateOnAppAddress_MovesOnFromATargetThatTurnsOutUnreachable(t *testing.T) {
	defer func(first, max time.Duration) { probeReachRecheckFirst, probeReachRecheckMax = first, max }(probeReachRecheckFirst, probeReachRecheckMax)
	probeReachRecheckFirst, probeReachRecheckMax = 50*time.Millisecond, 100*time.Millisecond

	dropHost, dropPort := acceptOnlyListener(t) // the published, loopback-only port
	var answered atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		answered.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	_, livePort, _ := net.SplitHostPort(srv.Listener.Addr().String())
	tcOn := func(port string) *models.TestCase {
		n, _ := strconv.Atoi(port)
		tc := &models.TestCase{Kind: models.HTTP, AppPort: uint16(n)}
		tc.HTTPReq.URL = "http://localhost:" + port + "/echo"
		return tc
	}

	reach := &startingThenLoopbackReach{port: dropPort, after: 2}
	probe := resolveTestSetProbeTarget(context.Background(), config.Test{},
		[]*models.TestCase{tcOn(dropPort), tcOn(dropPort), tcOn(livePort)}, "test-set-0", zap.NewNop(), reach, nil)
	if !probe.ok || probe.port != dropPort {
		t.Fatalf("probe target = %+v, want the first test's port %s: the app is not listening yet", probe, dropPort)
	}

	core, logs := observer.New(zapcore.DebugLevel)
	start := time.Now()
	if !gateOnAppAddress(context.Background(), zap.New(core), gateCfg(30*time.Second), dropHost, dropPort, "docker-published-port", probe) {
		t.Fatal("gate must pass")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("gate took %v probing a port the host cannot reach", elapsed)
	}
	if answered.Load() == 0 {
		t.Error("the gate never probed the set's next test")
	}
	if n := logs.FilterMessageSnippet("never completed an HTTP round-trip").Len(); n != 0 {
		t.Errorf("the gate waited out its ceiling: %v", logs.All())
	}
	confirmed := logs.FilterMessageSnippet("app readiness confirmed").All()
	if len(confirmed) != 1 || confirmed[0].ContextMap()["probePort"] != livePort {
		t.Errorf("readiness confirmed by %v, want one round-trip on %s", confirmed, livePort)
	}

	// No other test to move on to: the TCP-accept stage stands, at once.
	reach = &startingThenLoopbackReach{port: dropPort, after: 2}
	probe = resolveTestSetProbeTarget(context.Background(), config.Test{},
		[]*models.TestCase{tcOn(dropPort)}, "test-set-0", zap.NewNop(), reach, nil)
	start = time.Now()
	if !gateOnAppAddress(context.Background(), zap.NewNop(), gateCfg(30*time.Second), dropHost, dropPort, "docker-published-port", probe) {
		t.Fatal("gate must pass")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("gate took %v with nothing reachable to probe", elapsed)
	}
}

// The default ceiling is only ever paid by an app that is NOT serving, so it is
// sized for a cold start on a loaded runner rather than for a warm one.
func TestDefaultHealthPollTimeoutIsGenerous(t *testing.T) {
	if config.DefaultHealthPollTimeout < 2*time.Minute {
		t.Fatalf("config.DefaultHealthPollTimeout=%v is too tight: a measured cold start on a loaded "+
			"shared runner took ~55s to first serve, and timing out here fires tests into a "+
			"not-yet-listening app", config.DefaultHealthPollTimeout)
	}
}

// --health-scheme must actually override the scheme resolved from the test set,
// AND a certificate we do not trust must still count as ready.
//
// Both are checked here because they are entangled. Certificate verification
// stays ON (disabling it is a real security finding, and CodeQL flags it), so an
// httptest self-signed server fails verification and the HTTP handler is never
// reached — which means asserting on the handler cannot prove the scheme. The
// TLS handshake itself is the observable: GetConfigForClient fires before
// verification, so it records that an https probe genuinely happened. If the
// override were ignored the probe would stay on http:// and no handshake would
// occur at all.
func TestGateOnAppAddress_HealthSchemeOverridesTheResolvedScheme(t *testing.T) {
	handshakes := make(chan string, 4)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetConfigForClient: func(chi *tls.ClientHelloInfo) (*tls.Config, error) {
			select {
			case handshakes <- chi.ServerName:
			default:
			}
			return nil, nil
		},
	}
	srv.StartTLS()
	defer srv.Close()
	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())

	cfg := gateCfg(8 * time.Second)
	cfg.Test.HealthScheme = "https" // force https over the resolved "http"

	start := time.Now()
	if !gateOnAppAddress(context.Background(), zap.NewNop(), cfg, host, port, "test",
		httpProbeTarget{scheme: "http", host: host, port: port, ok: true}) {
		t.Fatal("gate must pass")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("gate took %v — an untrusted certificate was treated as 'not ready', so any "+
			"self-signed local HTTPS fixture stalls the gate for its whole ceiling", elapsed)
	}

	select {
	case <-handshakes:
		// A TLS handshake happened: the override took effect.
	case <-time.After(2 * time.Second):
		t.Fatal("no TLS handshake was attempted — --health-scheme=https was ignored and the probe " +
			"stayed on http://")
	}
}

// A NATIVE app — no docker -p publish, no compose file, no appReadyProbeAddr —
// had no readiness gate at all beyond the fixed --delay, so one slower than that
// delay had its first test fired into a socket nothing was listening on yet.
// Observed on the python-cred-expiry lane (`python3 recorded_app.py`, --delay 5):
// 2 of 4 tests failed with `status_code expected=200 got=0`.
//
// The recorded test set already names the dial target, so it is used as the gate.
func TestWaitForAppReady_NativeAppGatesOnTheResolvedTarget(t *testing.T) {
	host, port := acceptOnlyListener(t) // accepts, never serves HTTP
	cfg := gateCfg(700 * time.Millisecond)
	cfg.Command = "python3 recorded_app.py" // native: none of the address gates fire
	cfg.Test.Delay = 0

	start := time.Now()
	ok := waitForAppReady(context.Background(), zap.NewNop(), cfg,
		httpProbeTarget{scheme: "http", host: host, port: port, ok: true})
	elapsed := time.Since(start)

	if !ok {
		t.Fatal("the gate must stay best-effort and proceed on timeout, never fail the run")
	}
	if elapsed < 500*time.Millisecond {
		t.Fatalf("returned after %v — a native app was declared ready without any HTTP round-trip, "+
			"so its first test can still fire into a not-yet-serving socket", elapsed)
	}
}

// ...and it must not gate when the test set gave no resolvable HTTP target,
// preserving the pure --delay behaviour for non-HTTP native apps. The wait
// runs under the row's own bound: a gate on some address would have no end.
func TestWaitForAppReady_NativeAppWithoutEvidenceIsNotGated(t *testing.T) {
	cfg := gateCfg(10 * time.Second)
	cfg.Command = "python3 recorded_app.py"
	cfg.Test.Delay = 0

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan bool, 1)
	go func() { done <- waitForAppReady(ctx, zap.NewNop(), cfg, httpProbeTarget{}) }()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("must proceed")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("still waiting after 2s with no resolvable target; a non-HTTP native app must keep the " +
			"pure --delay behaviour")
	}
}

// TestWaitForAppReady_DisableProbeIsHonoured covers the embedder that
// drives replay as a library where a connect-then-close probe is
// DESTRUCTIVE.
//
// keploy/k8s-proxy is the motivating case: on its cluster-mode path the
// app is reached through a kubectl port-forward, and probing it can make
// kubelet's SPDY relay tear the session down ("lost connection to pod"),
// killing the app and agent forwards together. It therefore supplies no
// test.appReadyProbeAddr — but it DOES set test.host, because that is
// what rewrites recorded request URLs.
//
// That is why the opt-out is a stated flag rather than an inference from
// "no gate input was supplied": for this caller that inference is simply
// false, and the resolved-test-target fallback would reach for test.host
// and probe it anyway.
func TestWaitForAppReady_DisableProbeIsHonoured(t *testing.T) {
	host, port := acceptOnlyListener(t) // accepts, never serves HTTP
	cfg := gateCfg(10 * time.Second)
	cfg.Command = "replay"
	cfg.CommandType = "docker-compose"
	cfg.Test.Host = host // set for request rewriting, NOT for probing
	cfg.Test.AppReadyProbeAddr = ""
	cfg.Test.DisableAppReadyProbe = true
	cfg.Test.Delay = 0

	start := time.Now()
	ok := waitForAppReady(context.Background(), zap.NewNop(), cfg,
		httpProbeTarget{scheme: "http", host: host, port: port, ok: true})
	elapsed := time.Since(start)

	if !ok {
		t.Fatal("the gate must stay best-effort and proceed, never fail the run")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("waited %v with probing disabled: the caller said a connect-then-close probe "+
			"is destructive in its environment, and this one tears down the very connection "+
			"it is testing", elapsed)
	}
}

// The opt-out must cover EVERY address gate, not just the fallback: the
// hazard is the connect-then-close itself, and each of them performs
// one. Asserted by counting connections, because against a listener that
// accepts instantly a wall-clock assertion passes whether or not the
// probe was made.
func TestWaitForAppReady_DisableProbeMakesNoConnection(t *testing.T) {
	for _, tc := range []struct {
		name  string
		apply func(cfg *config.Config, host, port string)
	}{
		{
			name: "explicit appReadyProbeAddr",
			apply: func(cfg *config.Config, host, port string) {
				cfg.Test.AppReadyProbeAddr = net.JoinHostPort(host, port)
			},
		},
		{
			name: "docker published port",
			apply: func(cfg *config.Config, host, port string) {
				cfg.Command = "docker run -p " + host + ":" + port + ":" + port + " myapp"
				cfg.CommandType = "docker-run"
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host, port, conns := countingListener(t)
			cfg := gateCfg(10 * time.Second)
			cfg.Command = "replay"
			cfg.CommandType = "docker-compose"
			cfg.Test.DisableAppReadyProbe = true
			cfg.Test.Delay = 0
			tc.apply(cfg, host, port)

			if !waitForAppReady(context.Background(), zap.NewNop(), cfg,
				httpProbeTarget{scheme: "http", host: host, port: port, ok: true}) {
				t.Fatal("must proceed")
			}
			if got := conns.Load(); got != 0 {
				t.Fatalf("%d connection(s) made to the app address with probing disabled. The "+
					"caller said a connect-then-close is destructive in its environment; a "+
					"gate that still dials tears down the very connection it is testing.", got)
			}
		})
	}
}

// ...and with the flag OFF the same gates still probe, so the opt-out is
// the only thing suppressing them.
func TestWaitForAppReady_ProbeConnectsWhenNotDisabled(t *testing.T) {
	host, port, conns := countingListener(t)
	cfg := gateCfg(700 * time.Millisecond)
	cfg.Command = "replay"
	cfg.CommandType = "docker-compose"
	cfg.Test.AppReadyProbeAddr = net.JoinHostPort(host, port)
	cfg.Test.Delay = 0

	if !waitForAppReady(context.Background(), zap.NewNop(), cfg,
		httpProbeTarget{scheme: "http", host: host, port: port, ok: true}) {
		t.Fatal("must proceed")
	}
	if got := conns.Load(); got == 0 {
		t.Fatal("no connection was made with probing ENABLED: the disable tests above would " +
			"then pass for the wrong reason")
	}
}

// And with the flag off, nothing changes — every gate that shipped in
// v3.6.41 still fires. This is the half the previous attempt got wrong:
// a guard keyed on command type silently dropped the gate for
// docker-start, docker run without a parseable -p, and compose without
// a published host port, all of which are gated on released v3.6.41.
func TestWaitForAppReady_DockerStartKeepsItsGate(t *testing.T) {
	host, port := acceptOnlyListener(t) // accepts TCP, never serves HTTP
	cfg := gateCfg(700 * time.Millisecond)
	cfg.Command = "docker start myapp" // no -p to parse
	cfg.CommandType = "docker-start"
	cfg.Test.Delay = 0

	start := time.Now()
	if !waitForAppReady(context.Background(), zap.NewNop(), cfg,
		httpProbeTarget{scheme: "http", host: host, port: port, ok: true}) {
		t.Fatal("must proceed")
	}
	if elapsed := time.Since(start); elapsed < 500*time.Millisecond {
		t.Fatalf("returned after %v — a docker-start app was declared ready with no HTTP "+
			"round-trip. Its ports were published at create time, so there is no -p to parse "+
			"and the resolved-test-target fallback is the only gate it has.", elapsed)
	}
}

// TestWaitForAppReady_UnreachableTargetReportsWhatWasObserved pins the
// reason stage 1 exists at all, which is not what an earlier version of
// this file assumed.
//
// That version skipped the fallback's stage-1 TCP dial, reasoning that
// it was a redundant connect-then-close on a path where a port-forward
// is hostile to exactly that shape. The reasoning was wrong and is worth
// recording: waitForHTTPServingPath sets DisableKeepAlives, so EVERY one
// of its 200ms polls is itself a fresh connect-then-close. Over the 3m
// default ceiling that is ~900 of them, and dropping the single stage-1
// dial removed roughly 1 in 900 — measured at 16 vs 15 against a 3s
// ceiling. It bought nothing.
//
// What it cost is this: with stage 1 skipped, an app that never accepts
// TCP at all is reported as "accepted TCP but never completed an HTTP
// round-trip", and WaitForPort's specific error is flattened to a bare
// context deadline. That is a false statement about the failure the
// operator is staring at, on the very case this gate was added for
// (status_code=0 because nothing was listening yet).
func TestWaitForAppReady_UnreachableTargetReportsWhatWasObserved(t *testing.T) {
	// A port nothing listens on: TCP never accepts.
	host, port, _ := net.SplitHostPort(testnet.RefusedAddr(t, "tcp"))

	core, logs := observer.New(zapcore.InfoLevel)
	logger := zap.New(core)

	cfg := gateCfg(700 * time.Millisecond)
	cfg.Command = "python3 recorded_app.py"
	cfg.CommandType = "native"
	cfg.Test.Delay = 0

	// The app's exit cancels its run's context: only that ends the wait.
	ctx, cancel := context.WithTimeout(pkg.EndsWithApp(context.Background()), 1500*time.Millisecond)
	defer cancel()
	if waitForAppReady(ctx, logger, cfg,
		httpProbeTarget{scheme: "http", host: host, port: port, ok: true}) {
		t.Fatal("the gate fired at an address that never accepted")
	}

	var got string
	for _, e := range logs.All() {
		if strings.Contains(e.Message, "waiting for the application to accept a connection on "+net.JoinHostPort(host, port)) {
			got = e.Message
		}
		if strings.Contains(e.Message, "app accepted TCP but never completed") {
			t.Fatalf("the gate reported %q for an address that never accepted TCP. Stage 1 is "+
				"what tells those two apart; skipping it makes the warning describe an "+
				"app-level HTTP problem when the truth is that nothing is listening.", e.Message)
		}
	}
	if got == "" {
		t.Fatal("no readiness warning was emitted for an address that never accepts; the " +
			"operator gets no signal at all about why the first test fired early")
	}
}

// servingCountingListener counts accepted connections and actually SERVES
// HTTP, so a readiness probe against it SUCCEEDS on the first attempt.
//
// countingListener accepts and immediately closes, which is never a
// completed HTTP response — so waitForHTTPServing polls it for the whole
// of resetResendReadyTimeout and makes ~25 connections rather than one.
// A test asserting only "the probe dialled" does not need the poll loop,
// and paying five seconds of wall clock for it buys no assertion.
//
// The count is also causally tight here in a way the accept-loop counter
// is not: ConnState fires StateNew before the request is read, so by the
// time the probe has its response the connection is already counted.
func servingCountingListener(t *testing.T) (host, port string, conns *atomic.Int64) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var n atomic.Int64
	srv := &http.Server{
		// ANY completed response proves the app serves — waitForHTTPServing
		// deliberately does not require 2xx, so 404 is the honest fixture.
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}),
		ConnState: func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				n.Add(1)
			}
		},
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	h, p, _ := net.SplitHostPort(ln.Addr().String())
	return h, p, &n
}

// The opt-out covers the reset-resend readiness re-gate too — that path
// needs it MORE, since its trigger is a transport reset, which behind a
// port-forward is what a dying forward produces. Asserted by counting
// connections.
//
// ONE LISTENER PER SUBTEST, and that is the whole fixture.
//
// This used to share a single listener and take `before := conns.Load()`
// at the top of each subtest. The counter is incremented by the server's
// own goroutine, so it is not causally complete when the code under test
// returns: connections the ENABLED subtest opened were still being
// counted when the DISABLED subtest snapshotted its baseline, and they
// were then attributed to a subtest that dialled nothing. Reproduced
// directly — the counter rose from 25 to 26 after the probe had
// returned, and the suite failed with exactly the "1 connection(s) made
// with probing disabled" this test prints.
//
// The old comment blamed a probe that "returns in microseconds against a
// listener that accepts". It does not: countingListener accepts and
// closes, waitForHTTPServing therefore never succeeds, and the poll loop
// ran the full five-second ceiling opening ~25 connections — which is
// what made the window wide enough to lose. A per-subtest listener
// removes the shared baseline entirely (nothing else can dial that
// port, so zero means zero), and serving HTTP makes the first sentence
// true.
func TestWaitForResetResendReady_HonoursTheDisableFlag(t *testing.T) {
	for _, tc := range []struct {
		name     string
		disabled bool
		wantMin  int64
	}{
		{"probing enabled", false, 1},
		{"probing disabled", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host, port, conns := servingCountingListener(t)
			cfg := gateCfg(500 * time.Millisecond)
			cfg.Test.Host = host
			cfg.Test.Port = uint32(mustAtoi(t, port))
			cfg.Test.DisableAppReadyProbe = tc.disabled

			r := &Replayer{config: cfg, logger: zap.NewNop()}
			r.waitForResetResendReady(context.Background(),
				&models.TestCase{
					// Kind is load-bearing: resolveProbeTarget returns
					// ok=false for anything that is not HTTP, so without
					// it the probe never runs and BOTH cases would show
					// zero connections — the disabled assertion would
					// pass for the wrong reason.
					Kind:    models.HTTP,
					HTTPReq: models.HTTPReq{URL: "http://" + host + ":" + port + "/x"},
				},
				"test-set-0", new(bool))

			made := conns.Load()
			if tc.disabled && made != 0 {
				t.Fatalf("%d connection(s) made with probing disabled; the reset-resend re-gate "+
					"re-opens the destructive probe in response to the very reset a dying "+
					"port-forward produces", made)
			}
			if !tc.disabled && made < tc.wantMin {
				t.Fatalf("no connection made with probing ENABLED: the disabled case above " +
					"would then pass for the wrong reason")
			}
		})
	}
}

func mustAtoi(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatalf("atoi %q: %v", s, err)
	}
	return n
}

// The reserved probe must not run an app handler. Echo routes GET
// /keploy/__readiness_probe__ to a `/:param` route (v4.9.0, as samples-go's
// echo-sql registers it), and that handler then queries its database before
// the first test opens a window: no recorded mock answers a call keploy made
// up, so the probe's query missed. Routers answer an OPTIONS for a GET-only
// route themselves (Echo 204, gin and net/http 404 or 405), without a handler.
func TestTheReservedProbeDoesNotRunACatchAllHandler(t *testing.T) {
	var handlerRuns, probes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probes.Add(1)
		if r.Method != http.MethodGet { // a GET-only route, as an app registers it
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		handlerRuns.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())

	if !gateOnAppAddress(context.Background(), zap.NewNop(), gateCfg(10*time.Second), host, port, "test",
		httpProbeTarget{scheme: "http", host: host, port: port, ok: true}) {
		t.Fatal("a serving app must pass the gate")
	}
	if probes.Load() == 0 {
		t.Fatal("the app never received the probe")
	}
	if n := handlerRuns.Load(); n != 0 {
		t.Fatalf("the readiness probe ran the app's catch-all GET handler %d time(s); it must be a request no handler serves", n)
	}
}

// A configured health path is the operator's endpoint, so it is requested as
// they would request it: with GET.
func TestAConfiguredHealthPathIsRequestedWithGet(t *testing.T) {
	got := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case got <- r.Method:
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())

	cfg := gateCfg(10 * time.Second)
	cfg.Test.HealthPath = "/healthz"
	if !gateOnAppAddress(context.Background(), zap.NewNop(), cfg, host, port, "test",
		httpProbeTarget{scheme: "http", host: host, port: port, ok: true}) {
		t.Fatal("gate should pass against a serving app")
	}
	if m := <-got; m != http.MethodGet {
		t.Fatalf("the configured health path was requested with %s, want GET", m)
	}
}
