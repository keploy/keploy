//go:build linux && pidmap_integration && replay_e2e

// The end-to-end replay test is behind its own tag (replay_e2e, with
// pidmap_integration): it imports pkg/agent/routes, whose dependencies open
// sockets as the test binary starts, and the PID map tests in the same binary
// (TestAProcessThePIDMapRefusesIsReported) count each socket a refused
// process opens. Run it with -tags "pidmap_integration replay_e2e".

package linux

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"go.keploy.io/server/v3/pkg/agent/routes"
	"go.keploy.io/server/v3/pkg/replaycaller"
)

// The whole path, in test mode: the replayer dials the agent's API port with
// a test case's PROXY line (replaycaller.Dial), the agent's server (in test
// mode: routes.WithReplayCallers, with these hooks) takes the connection off
// its HTTP API and dials the app naming the caller, and the app's
// getpeername() names the test case's recorded caller; the bytes go both
// ways.
func TestAReplayedTestCaseThroughTheAgentsServerShowsTheAppItsCaller(t *testing.T) {
	cg := holdCgroup(t)
	joinCgroup(t, cg)
	h := ingressHoldAgent(t)
	attachOwnConnections(t, h, cg)
	appSeesCallers(t, h, cg)

	appPort := sharedPort(t)
	app := listenShared(t, "tcp4", "127.0.0.1", appPort)
	// A free port for the agent's server, which listens with no port
	// sharing of its own.
	free, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	agentPort := uint16(free.Addr().(*net.TCPAddr).Port)
	_ = free.Close()
	// The agent's API, guarded by its token as the agent's is: a replayed
	// call is served only with that token (routes' replay-caller route).
	tok := strings.Repeat("ab", 32)
	mux := http.NewServeMux()
	mux.HandleFunc("/agent/replay-caller", (&routes.Agent{}).ReplayCallerAuth)
	router := routes.Authenticate(zap.NewNop(), tok)(mux)
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() {
		defer close(served)
		routes.StartAgentServer(routes.WithReplayCallers(ctx, h), zap.NewNop(), int(agentPort), false, router)
	}()
	defer func() {
		cancel()
		<-served
	}()

	caller := netip.MustParseAddrPort("10.244.0.68:38068")
	via := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(agentPort)))
	var conn net.Conn
	deadline := time.Now().Add(10 * time.Second)
	for {
		dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
		conn, err = replaycaller.Dial(dctx, via, replaycaller.For(caller, appPort), replaycaller.DialOptions{Auth: "Bearer " + tok})
		dcancel()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the agent's server never forwarded the replayed call: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	defer func() { _ = conn.Close() }()
	_ = app.(*net.TCPListener).SetDeadline(time.Now().Add(10 * time.Second))
	var a net.Conn
	a, err = app.Accept()
	if err != nil {
		t.Fatalf("the app accepted nothing: %v", err)
	}
	defer func() { _ = a.Close() }()
	if peer := peerOf(t, a); peer.Addr().Unmap() != caller.Addr() || peer.Port() != caller.Port() {
		t.Fatalf("the app sees %v as the caller, want the recorded caller %v", peer, caller)
	}
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 4)
	_ = a.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := a.Read(b); err != nil || string(b) != "ping" {
		t.Fatalf("the app read %q, %v", b, err)
	}
	if _, err := a.Write([]byte("pong")); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Read(b); err != nil || string(b) != "pong" {
		t.Fatalf("the replayer read %q, %v", b, err)
	}
}
