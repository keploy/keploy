//go:build linux && pidmap_integration

package linux

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.uber.org/zap"

	"go.keploy.io/server/v3/pkg/agent/routes"
	"go.keploy.io/server/v3/pkg/replaycaller"
)

// ownEntries is what the main object holds of the agent's connection of
// cookie: its ingress_own_socks entry (the four-tuple k_sockops noted, zero
// before its connect), whether ingress_own holds that four-tuple for it, and
// whether ingress_callers names a caller for it.
func ownEntries(h *Hooks, cookie uint64) (sock *ownConnKey, own, caller bool) {
	var k ownConnKey
	if h.objects.IngressOwnSocks.Lookup(cookie, &k) == nil {
		sock = &k
		var c uint64
		own = k.Family != 0 && h.objects.IngressOwn.Lookup(k, &c) == nil && c == cookie
	}
	var ic ingressCaller
	caller = h.objects.IngressCallers.Lookup(cookie, &ic) == nil
	return sock, own, caller
}

// In test mode keploy loads no ingress hold, and the agent still shows the
// app the caller a replayed test case recorded: a dial whose Control names
// the caller (Hooks.NameReplayedCaller) writes the main object's own maps,
// the main object's k_sockops notes the connection as the kernel begins it,
// and the app's accept() and getpeername() (the main object's getpeername
// hooks) name the caller, not keploy's loopback address. An IPv6 caller is
// not named on an IPv4 connection, which an IPv4 socket cannot name; the app
// then sees keploy's own address, as before. Once the agent's socket goes,
// k_app_conn_release takes every entry out.
func TestTheAppSeesAReplayedCallersRecordedCallerWithoutTheHold(t *testing.T) {
	cg := holdCgroup(t)
	joinCgroup(t, cg)
	h := ingressHoldAgent(t)
	attachOwnConnections(t, h, cg) // as load attaches them, in every mode
	appSeesCallers(t, h, cg)
	if h.IngressHeld() {
		t.Fatal("the hold is on: this test is of test mode, which loads none")
	}

	for _, r := range []struct {
		name    string
		network string // the app's listener, on the loopback of its family
		caller  string
		shown   bool
	}{
		{"IPv4 caller", "tcp4", "10.244.0.68:38068", true},
		{"IPv6 caller, IPv6 app", "tcp6", "[2001:db8::7]:4242", true},
		{"IPv4 caller, IPv6 app", "tcp6", "10.244.0.68:38068", true},
		{"IPv6 caller, IPv4 app", "tcp4", "[2001:db8::7]:4242", false},
	} {
		t.Run(r.name, func(t *testing.T) {
			host := "127.0.0.1"
			if r.network == "tcp6" {
				host = "::1"
			}
			port := sharedPort(t)
			app := listenShared(t, r.network, host, port)
			caller := netip.MustParseAddrPort(r.caller)

			var named bool
			d := net.Dialer{Timeout: 10 * time.Second, Control: func(network, _ string, c syscall.RawConn) error {
				named = h.NameReplayedCaller(c, network, caller)
				return nil
			}}
			conn, err := d.Dial("tcp", net.JoinHostPort(host, strconv.Itoa(int(port))))
			if err != nil {
				t.Fatal(err)
			}
			if named != r.shown {
				t.Fatalf("NameReplayedCaller reported %v, want %v", named, r.shown)
			}
			cookie := cookieOf(t, conn.(*net.TCPConn))
			_ = app.(*net.TCPListener).SetDeadline(time.Now().Add(10 * time.Second))
			a, err := app.Accept()
			if err != nil {
				t.Fatalf("the app accepted nothing: %v", err)
			}
			defer func() { _ = a.Close() }()

			sock, own, written := ownEntries(h, cookie)
			if r.shown && (sock == nil || !own || !written) {
				t.Fatalf("the main object holds sock %v, own %v, caller %v for keploy's connection; want all three (k_sockops did not note it?)", sock, own, written)
			}
			accepted := a.RemoteAddr().(*net.TCPAddr).AddrPort()
			peer := peerOf(t, a)
			if accepted != peer {
				t.Fatalf("the app's accept() named %v and getpeername() %v, want the same", accepted, peer)
			}
			if r.shown {
				if peer.Addr().Unmap() != caller.Addr().Unmap() || peer.Port() != caller.Port() {
					t.Fatalf("the app sees %v as the caller, want the recorded caller %v", peer, caller)
				}
			} else if !peer.Addr().Unmap().IsLoopback() || peer.Port() == caller.Port() {
				t.Fatalf("the app sees %v as the caller, want keploy's own loopback address", peer)
			}

			_ = conn.Close()
			deadline := time.Now().Add(5 * time.Second)
			for {
				sock, own, written = ownEntries(h, cookie)
				if sock == nil && !own && !written {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("after keploy's socket went the main object still holds sock %v, own %v, caller %v: k_app_conn_release did not clear them", sock, own, written)
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
}

// With KEPLOY_INGRESS_CLIENT_ADDR off nothing is named or written: the app
// sees keploy's address, as before.
func TestAReplayedCallerIsNotNamedWithTheSwitchOff(t *testing.T) {
	cg := holdCgroup(t)
	joinCgroup(t, cg)
	h := ingressHoldAgent(t)
	h.callersOff = true
	attachOwnConnections(t, h, cg)
	appSeesCallers(t, h, cg)
	port := sharedPort(t)
	app := listenShared(t, "tcp4", "127.0.0.1", port)
	var named bool
	d := net.Dialer{Timeout: 10 * time.Second, Control: func(network, _ string, c syscall.RawConn) error {
		named = h.NameReplayedCaller(c, network, netip.MustParseAddrPort("10.244.0.68:38068"))
		return nil
	}}
	conn, err := d.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if named {
		t.Fatal("a caller was named with the switch off")
	}
	if sock, _, written := ownEntries(h, cookieOf(t, conn.(*net.TCPConn))); sock != nil || written {
		t.Fatalf("the switch off, the main object holds sock %v, caller %v", sock, written)
	}
	a, err := app.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	if peer := peerOf(t, a); !peer.Addr().IsLoopback() {
		t.Fatalf("the app sees %v, want keploy's loopback address", peer)
	}
}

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
