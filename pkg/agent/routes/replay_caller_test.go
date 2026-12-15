package routes

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.uber.org/zap"

	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/replaycaller"
)

// fakeNamer is hooks that name callers: it notes each call, and names (or
// not) as told.
type fakeNamer struct {
	mu    sync.Mutex
	named []string // network + " " + caller, one per dial
	names bool
}

func (n *fakeNamer) NameReplayedCaller(_ syscall.RawConn, network string, caller netip.AddrPort) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.named = append(n.named, network+" "+caller.String())
	return n.names
}

func (n *fakeNamer) calls() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.named...)
}

// A replayed call is dialed only where the agent's own network namespace
// is: its line's destination when that is the loopback or one of the
// namespace's addresses, else the loopback, IPv4's then IPv6's, on its port.
// Never another address, whatever the line says: the agent's API port is
// reachable by anything that reaches the agent, and must relay nothing off
// the host.
func TestAReplayedCallIsDialedOnlyOnTheAgentsOwnAddresses(t *testing.T) {
	lo4 := netip.MustParseAddrPort("127.0.0.1:8080")
	lo6 := netip.MustParseAddrPort("[::1]:8080")
	local := netip.MustParseAddr("192.0.2.5")
	isLocal := func(a netip.Addr) (bool, error) { return a == local, nil }
	failing := func(netip.Addr) (bool, error) { return true, fmt.Errorf("no netlink") }
	for _, r := range []struct {
		name    string
		dst     string
		isLocal func(netip.Addr) (bool, error)
		want    []netip.AddrPort
	}{
		// The loopback the line names, then the other family's: an app may
		// listen on only one.
		{"IPv4 loopback", "127.0.0.1:8080", isLocal, []netip.AddrPort{lo4, lo6}},
		{"another IPv4 loopback", "127.0.0.2:8080", isLocal, []netip.AddrPort{netip.MustParseAddrPort("127.0.0.2:8080"), lo6}},
		{"IPv6 loopback", "[::1]:8080", isLocal, []netip.AddrPort{lo6, lo4}},
		{"a local address", "192.0.2.5:8080", isLocal, []netip.AddrPort{netip.MustParseAddrPort("192.0.2.5:8080")}},
		{"a remote address", "203.0.113.9:8080", isLocal, []netip.AddrPort{lo4, lo6}},
		{"a remote IPv6 address", "[2001:db8::9]:8080", isLocal, []netip.AddrPort{lo4, lo6}},
		{"the unspecified address", "0.0.0.0:8080", isLocal, []netip.AddrPort{lo4, lo6}},
		{"an address the kernel could not be asked about", "203.0.113.9:8080", failing, []netip.AddrPort{lo4, lo6}},
		{"no way to ask", "203.0.113.9:8080", nil, []netip.AddrPort{lo4, lo6}},
	} {
		t.Run(r.name, func(t *testing.T) {
			got := replayTargets(netip.MustParseAddrPort(r.dst), r.isLocal)
			if fmt.Sprint(got) != fmt.Sprint(r.want) {
				t.Fatalf("replayTargets(%s) = %v, want %v", r.dst, got, r.want)
			}
		})
	}
}

// appListener is the application: a loopback listener on port, whose
// connections it hands on.
func appListener(t *testing.T, network, addr string) (net.Listener, uint16) {
	t.Helper()
	ln, err := net.Listen(network, addr)
	if err != nil {
		t.Skipf("listen %s %s: %v", network, addr, err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln, uint16(ln.Addr().(*net.TCPAddr).Port)
}

// replayPair is a replayer's connection to a forwarder that serves its other
// end: the replayer's end, and the forwarder's serve's end.
func replayPair(t *testing.T, ctx context.Context, f *replayForwarder) (net.Conn, <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	client, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	server, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.serve(ctx, server, bufio.NewReader(server))
	}()
	return client, done
}

func readAck(t *testing.T, c net.Conn) byte {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	var b [1]byte
	if _, err := io.ReadFull(c, b[:]); err != nil {
		t.Fatalf("no answer to the PROXY line: %v", err)
	}
	_ = c.SetReadDeadline(time.Time{})
	return b[0]
}

// The forwarder reads a replayed call's line, dials the application's port
// naming the line's source as the caller, answers AckOK, and pipes the
// bytes both ways: what the replayer wrote after its line (in the same
// segment as it, too) reaches the application, the application's answer
// reaches the replayer, and the replayer's half-close reaches the
// application while the answer still comes back.
func TestTheForwarderNamesTheCallerAndPipesBothWays(t *testing.T) {
	app, port := appListener(t, "tcp4", "127.0.0.1:0")
	namer := &fakeNamer{names: true}
	f := newTestForwarder(namer)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, done := replayPair(t, ctx, f)

	line, err := testLine(replaycaller.For(netip.MustParseAddrPort("10.244.0.68:38068"), port))
	if err != nil {
		t.Fatal(err)
	}
	// The line and the first request bytes in one write: the forwarder
	// must keep what it read past the line.
	if _, err := c.Write(append(line, "hello "...)); err != nil {
		t.Fatal(err)
	}
	if ack := readAck(t, c); ack != replaycaller.AckOK {
		t.Fatalf("answer %q, want AckOK", ack)
	}
	if got, want := namer.calls(), []string{"tcp4 10.244.0.68:38068"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("the forwarder named %v, want %v", got, want)
	}
	a, err := app.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	if _, err := c.Write([]byte("world")); err != nil {
		t.Fatal(err)
	}
	_ = c.(*net.TCPConn).CloseWrite()
	_ = a.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, err := io.ReadAll(a)
	if err != nil {
		t.Fatalf("the application read %q, then %v (want the replayer's half-close as its EOF)", got, err)
	}
	if string(got) != "hello world" {
		t.Fatalf("the application read %q, want %q", got, "hello world")
	}
	if _, err := a.Write([]byte("answer")); err != nil {
		t.Fatal(err)
	}
	_ = a.Close()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	back, err := io.ReadAll(c)
	if err != nil || string(back) != "answer" {
		t.Fatalf("the replayer read %q, %v; want %q and the application's close", back, err, "answer")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the forwarder did not end once both sides were done")
	}
}

// Nothing listening on the application's port is answered AckRefused, as a
// direct dial would have been refused, so the replayer re-sends the test as
// it does for an application still starting. An IPv6 caller is dialed to the
// IPv6 loopback, where its line says.
func TestTheForwarderAnswersARefusedDialAsRefused(t *testing.T) {
	ln, port := appListener(t, "tcp4", "127.0.0.1:0")
	_ = ln.Close() // nothing listens on port now
	for _, caller := range []string{"10.0.0.7:4000", "[2001:db8::7]:4000"} {
		t.Run(caller, func(t *testing.T) {
			namer := &fakeNamer{names: true}
			f := newTestForwarder(namer)
			c, done := replayPair(t, context.Background(), f)
			line, err := testLine(replaycaller.For(netip.MustParseAddrPort(caller), port))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.Write(line); err != nil {
				t.Fatal(err)
			}
			if ack := readAck(t, c); ack != replaycaller.AckRefused {
				t.Fatalf("answer %q, want AckRefused", ack)
			}
			<-done
		})
	}
}

// A connection that begins with "PROXY " and then no line keploy sends is
// closed with no answer, and nothing is dialed: UNKNOWN, a malformed or
// overlong line, families mixed, port 0.
func TestTheForwarderClosesALineItDoesNotTakeWithoutDialing(t *testing.T) {
	for _, line := range []string{
		"PROXY UNKNOWN\r\n",
		"PROXY TCP4 10.0.0.1 127.0.0.1 1234 8080\n",
		"PROXY TCP4 10.0.0.1 ::1 1234 8080\r\n",
		"PROXY TCP6 ::1 127.0.0.1 1234 8080\r\n",
		"PROXY TCP4 10.0.0.1 127.0.0.1 1234 0\r\n",
		"PROXY TCP4 " + strings.Repeat("1", 120) + "\r\n",
	} {
		t.Run(strings.TrimSpace(line)[:min(30, len(strings.TrimSpace(line)))], func(t *testing.T) {
			namer := &fakeNamer{names: true}
			f := newTestForwarder(namer)
			c, done := replayPair(t, context.Background(), f)
			if _, err := c.Write([]byte(line)); err != nil {
				t.Fatal(err)
			}
			_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
			b, err := io.ReadAll(c)
			if len(b) != 0 {
				t.Fatalf("the forwarder answered %q to %q, want a close with no answer", b, line)
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				t.Fatalf("the forwarder did not close the connection of %q", line)
			}
			<-done
			if calls := namer.calls(); len(calls) != 0 {
				t.Fatalf("the forwarder dialed for %q: %v", line, calls)
			}
		})
	}
}

// A call whose caller the hooks cannot name (a map full, the hooks not
// loaded) is still forwarded: the application sees keploy's address, as
// before.
func TestTheForwarderForwardsACallItCannotName(t *testing.T) {
	app, port := appListener(t, "tcp4", "127.0.0.1:0")
	f := newTestForwarder(&fakeNamer{names: false})
	c, _ := replayPair(t, context.Background(), f)
	line, _ := testLine(replaycaller.For(netip.MustParseAddrPort("10.0.0.7:4000"), port))
	if _, err := c.Write(line); err != nil {
		t.Fatal(err)
	}
	if ack := readAck(t, c); ack != replaycaller.AckOK {
		t.Fatalf("answer %q, want AckOK", ack)
	}
	a, err := app.Accept()
	if err != nil {
		t.Fatal(err)
	}
	_ = a.Close()
}

// The server's stop (its context) ends a replayed call in flight.
func TestTheServersStopEndsAReplayedCall(t *testing.T) {
	app, port := appListener(t, "tcp4", "127.0.0.1:0")
	f := newTestForwarder(&fakeNamer{names: true})
	ctx, cancel := context.WithCancel(context.Background())
	c, done := replayPair(t, ctx, f)
	line, _ := testLine(replaycaller.For(netip.MustParseAddrPort("10.0.0.7:4000"), port))
	if _, err := c.Write(line); err != nil {
		t.Fatal(err)
	}
	if ack := readAck(t, c); ack != replaycaller.AckOK {
		t.Fatalf("answer %q, want AckOK", ack)
	}
	a, err := app.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the forwarder's call outlived the server's stop")
	}
	_ = a.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadAll(a); err != nil {
		t.Fatalf("the application's connection was not closed: %v", err)
	}
}

// /agent/health says replay-caller exactly while the server that answers it
// forwards replayed calls (its requests' context carries the namer).
func TestHealthSaysReplayCallerOnlyWhileTheServerForwardsThem(t *testing.T) {
	for _, r := range []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"forwarding", WithReplayCallers(context.Background(), &fakeNamer{}), models.CapabilityReplayCaller},
		{"not forwarding", context.Background(), ""},
		{"a nil namer", WithReplayCallers(context.Background(), nil), ""},
	} {
		t.Run(r.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/agent/health", nil).WithContext(r.ctx)
			(&Agent{logger: zap.NewNop()}).Health(rec, req)
			if got := rec.Header().Get(models.AgentCapabilitiesHeader); got != r.want {
				t.Fatalf("%s = %q, want %q", models.AgentCapabilitiesHeader, got, r.want)
			}
		})
	}
}

// The agent's server, in test mode (WithReplayCallers), serves its HTTP API
// as before, says replay-caller on /agent/health, and forwards a connection
// that begins with a PROXY line to the application, from the same port.
// Without it, a PROXY line is the HTTP server's (a 400), and /agent/health
// says nothing.
func TestTheAgentServerForwardsReplayedCallsOnlyInTestMode(t *testing.T) {
	for _, forwarding := range []bool{true, false} {
		t.Run(fmt.Sprintf("forwarding=%v", forwarding), func(t *testing.T) {
			app, appPort := appListener(t, "tcp4", "127.0.0.1:0")
			holder, port, addr := grabPort(t)
			_ = holder.Close()
			ctx, cancel := context.WithCancel(context.Background())
			namer := &fakeNamer{names: true}
			if forwarding {
				ctx = WithReplayCallers(ctx, namer)
			}
			mux := http.NewServeMux()
			a := &Agent{logger: zap.NewNop()}
			mux.HandleFunc("/agent/health", a.Health)
			mux.HandleFunc(replayCallerAuthPath, a.ReplayCallerAuth)
			router := Authenticate(zap.NewNop(), testAgentToken)(mux)
			serverDone := make(chan struct{})
			go func() {
				defer close(serverDone)
				StartAgentServer(ctx, zap.NewNop(), port, false, router)
			}()
			defer func() {
				cancel()
				<-serverDone
			}()

			client := &http.Client{Timeout: time.Second}
			var res *http.Response
			deadline := time.Now().Add(5 * time.Second)
			for {
				var err error
				res, err = client.Get("http://" + addr + "/agent/health")
				if err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the agent's server never answered: %v", err)
				}
				time.Sleep(20 * time.Millisecond)
			}
			_ = res.Body.Close()
			want := ""
			if forwarding {
				want = models.CapabilityReplayCaller
			}
			if res.StatusCode != http.StatusOK || res.Header.Get(models.AgentCapabilitiesHeader) != want {
				t.Fatalf("health answered %d with %q, want 200 with %q", res.StatusCode, res.Header.Get(models.AgentCapabilitiesHeader), want)
			}

			c, err := net.Dial("tcp4", addr)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			line, _ := testLine(replaycaller.For(netip.MustParseAddrPort("10.0.0.7:4000"), appPort))
			if _, err := c.Write(line); err != nil {
				t.Fatal(err)
			}
			if !forwarding {
				_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
				status, _ := bufio.NewReader(c).ReadString('\n')
				if !strings.Contains(status, "400") {
					t.Fatalf("an agent not in test mode answered a PROXY line %q, want its HTTP server's 400", status)
				}
				return
			}
			if ack := readAck(t, c); ack != replaycaller.AckOK {
				t.Fatalf("answer %q, want AckOK", ack)
			}
			_ = app.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second))
			a2, err := app.Accept()
			if err != nil {
				t.Fatalf("the application was not dialed: %v", err)
			}
			_ = a2.Close()
			if got := namer.calls(); len(got) != 1 || got[0] != "tcp4 10.0.0.7:4000" {
				t.Fatalf("the forwarder named %v", got)
			}
		})
	}
}

// testAgentToken is the control-plane token of the agents these tests run.
var testAgentToken = strings.Repeat("ab", 32)

// authRouter is an agent API router as the agent's is for its replayed
// calls: its guard (Authenticate with testAgentToken) before the route the
// forwarder checks a credential on.
func authRouter() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(replayCallerAuthPath, (&Agent{logger: zap.NewNop()}).ReplayCallerAuth)
	return Authenticate(zap.NewNop(), testAgentToken)(mux)
}

// newTestForwarder is the forwarder of an agent whose API takes
// testAgentToken.
func newTestForwarder(namer coreAgent.ReplayCallerNamer) *replayForwarder {
	return newReplayForwarder(zap.NewNop(), namer, authRouter())
}

// testLine is what the replayer sends for h to an agent that takes
// testAgentToken: the PROXY line, then the auth line.
func testLine(h replaycaller.Header) ([]byte, error) {
	line, err := replaycaller.Format(h)
	if err != nil {
		return nil, err
	}
	auth, err := replaycaller.FormatAuth("Bearer " + testAgentToken)
	if err != nil {
		return nil, err
	}
	return append(line, auth...), nil
}

// The forwarder serves exactly whom the agent's API serves: its router's
// guard decides. The agent's token is taken; another token, none, or an
// agent whose router lacks the route is not. An agent its operator started
// with no token (serveWithoutToken) takes a call with no credential, as its
// API does.
func TestTheForwarderTakesTheCredentialsTheAgentsAPITakes(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc(replayCallerAuthPath, (&Agent{logger: zap.NewNop()}).ReplayCallerAuth)
	guarded := routerAuthorizes(authRouter())
	open := routerAuthorizes(serveWithoutToken(zap.NewNop())(mux))
	for _, r := range []struct {
		name       string
		authorized func(string) bool
		auth       string
		want       bool
	}{
		{"the agent's token", guarded, "Bearer " + testAgentToken, true},
		{"another token", guarded, "Bearer " + strings.Repeat("cd", 32), false},
		{"no credential", guarded, "", false},
		{"a token with no scheme", guarded, testAgentToken, false},
		{"no token, the opt-out", open, "", true},
		{"a router without the route", routerAuthorizes(Authenticate(zap.NewNop(), testAgentToken)(http.NewServeMux())), "Bearer " + testAgentToken, false},
		{"no router", routerAuthorizes(nil), "Bearer " + testAgentToken, false},
	} {
		t.Run(r.name, func(t *testing.T) {
			if got := r.authorized(r.auth); got != r.want {
				t.Fatalf("authorized(%q) = %v, want %v", r.auth, got, r.want)
			}
		})
	}
}

// A replayed call without the agent's credential is closed before anything
// is dialed: one with another token, one with no auth line, and one whose
// auth line is malformed.
func TestTheForwarderDialsNothingForACallWithoutTheAgentsToken(t *testing.T) {
	h := replaycaller.For(netip.MustParseAddrPort("10.0.0.7:4000"), 8080)
	proxy, err := replaycaller.Format(h)
	if err != nil {
		t.Fatal(err)
	}
	wrong, _ := replaycaller.FormatAuth("Bearer " + strings.Repeat("cd", 32))
	for _, r := range []struct {
		name string
		rest string
	}{
		{"another token", string(wrong)},
		{"no auth line", "GET / HTTP/1.1\r\nHost: x\r\n\r\n"},
		{"an auth line without CR", replaycaller.AuthPrefix + " Bearer " + testAgentToken + "\n"},
	} {
		t.Run(r.name, func(t *testing.T) {
			namer := &fakeNamer{names: true}
			f := newTestForwarder(namer)
			client, server := net.Pipe()
			done := make(chan struct{})
			go func() {
				defer close(done)
				f.serve(context.Background(), server, bufio.NewReader(server))
			}()
			go func() { _, _ = client.Write(append(append([]byte(nil), proxy...), r.rest...)) }()
			_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
			var b [1]byte
			if n, err := client.Read(b[:]); n != 0 || err == nil {
				t.Fatalf("the forwarder answered %q (%v), want the connection closed with no answer", b[:n], err)
			}
			<-done
			if got := namer.calls(); len(got) != 0 {
				t.Fatalf("the forwarder dialed for a call without the agent's token: %v", got)
			}
		})
	}
}

// An IPv6 caller's line names ::1, and an application that listens on
// IPv4's loopback alone is still reached, on 127.0.0.1, as a direct dial of
// localhost would have reached it; the other way round alike.
func TestAReplayedCallReachesAnAppOnTheOtherLoopback(t *testing.T) {
	for _, r := range []struct {
		name, caller, appNet, appAddr, wantNamed string
	}{
		{"IPv6 caller, IPv4 app", "[2001:db8::7]:4242", "tcp4", "127.0.0.1:0", "tcp4 [2001:db8::7]:4242"},
		{"IPv4 caller, IPv6 app", "10.0.0.7:4000", "tcp6", "[::1]:0", "tcp6 10.0.0.7:4000"},
	} {
		t.Run(r.name, func(t *testing.T) {
			app, port := appListener(t, r.appNet, r.appAddr)
			namer := &fakeNamer{names: true}
			f := newTestForwarder(namer)
			client, server := net.Pipe()
			defer func() { _ = client.Close() }()
			go f.serve(context.Background(), server, bufio.NewReader(server))
			line, err := testLine(replaycaller.For(netip.MustParseAddrPort(r.caller), port))
			if err != nil {
				t.Fatal(err)
			}
			go func() { _, _ = client.Write(line) }()
			if ack := readAck(t, client); ack != replaycaller.AckOK {
				t.Fatalf("answer %q, want AckOK: the app on the other loopback was not reached", ack)
			}
			_ = app.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second))
			a, err := app.Accept()
			if err != nil {
				t.Fatalf("the app was not dialed: %v", err)
			}
			_ = a.Close()
			if got := namer.calls(); len(got) == 0 || got[len(got)-1] != r.wantNamed {
				t.Fatalf("the forwarder's dials named %v, want the last %q", got, r.wantNamed)
			}
		})
	}
}

// ownNonLoopbackIPv4 is one of this host's own IPv4 addresses that is not
// the loopback, for an application that listens only there.
func ownNonLoopbackIPv4(t *testing.T) netip.Addr {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Skipf("no interface addresses: %v", err)
	}
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil && p.Addr().Is4() && !p.Addr().IsLoopback() {
			return p.Addr()
		}
	}
	t.Skip("this host has no non-loopback IPv4 address")
	return netip.Addr{}
}

// An application that listens only on one of its own non-loopback addresses
// refuses both loopbacks: the forwarder then dials where it listens on the
// line's port (listenAddrs), names the caller there and answers AckOK, so the
// replayer does not take the test as refused and re-send it for ever. Where
// it listens is never trusted blindly: the agent's own addresses only.
func TestAReplayedCallReachesAnAppListeningOnlyOnItsOwnAddress(t *testing.T) {
	own := ownNonLoopbackIPv4(t)
	app, port := appListener(t, "tcp4", netip.AddrPortFrom(own, 0).String())
	namer := &fakeNamer{names: true}
	f := newTestForwarder(namer)
	var asked []uint16
	f.listenAddrs = func(_ context.Context, p uint16) ([]netip.Addr, error) {
		asked = append(asked, p)
		return []netip.Addr{own}, nil
	}
	client, server := net.Pipe()
	defer func() { _ = client.Close() }()
	go f.serve(context.Background(), server, bufio.NewReader(server))
	line, err := testLine(replaycaller.For(netip.MustParseAddrPort("10.244.0.68:38068"), port))
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = client.Write(line) }()
	if ack := readAck(t, client); ack != replaycaller.AckOK {
		t.Fatalf("answer %q, want AckOK: the app listening only on %s was not reached", ack, own)
	}
	_ = app.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second))
	a, err := app.Accept()
	if err != nil {
		t.Fatalf("the app was not dialed: %v", err)
	}
	_ = a.Close()
	if got := namer.calls(); len(got) == 0 || got[len(got)-1] != "tcp4 10.244.0.68:38068" {
		t.Fatalf("the forwarder's dials named %v, want the last to name the caller", got)
	}
	if fmt.Sprint(asked) != fmt.Sprint([]uint16{port}) {
		t.Fatalf("asked where the app listens on %v, want once on %d", asked, port)
	}
}

// Where the application listens is dialed only when it is the agent's own:
// a wildcard (the loopback dials reached it already), a multicast or zoned
// address, one isLocal denies or cannot answer for, and one already tried
// are left out.
func TestOnlyTheAppsOwnListenAddressesAreDialedAfterTheLoopback(t *testing.T) {
	own := netip.MustParseAddr("192.0.2.5")
	isLocal := func(a netip.Addr) (bool, error) {
		if a == netip.MustParseAddr("192.0.2.6") {
			return false, fmt.Errorf("no netlink")
		}
		// Everything else but the remote address passes, so the wildcard,
		// multicast and zoned addresses are left out by listenTargets itself.
		return a != netip.MustParseAddr("203.0.113.9"), nil
	}
	lo4 := netip.MustParseAddrPort("127.0.0.1:8080")
	lo6 := netip.MustParseAddrPort("[::1]:8080")
	listen := []netip.Addr{
		netip.MustParseAddr("0.0.0.0"), netip.MustParseAddr("::"),
		netip.MustParseAddr("224.0.0.1"), netip.MustParseAddr("fe80::1%eth0"),
		netip.MustParseAddr("203.0.113.9"), netip.MustParseAddr("192.0.2.6"),
		netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("::ffff:192.0.2.5"),
		own, netip.MustParseAddr("127.0.0.2"),
	}
	got := listenTargets(8080, listen, []netip.AddrPort{lo4, lo6}, isLocal)
	want := []netip.AddrPort{netip.MustParseAddrPort("192.0.2.5:8080"), netip.MustParseAddrPort("127.0.0.2:8080")}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("listenTargets = %v, want %v", got, want)
	}
	if got := listenTargets(8080, listen, nil, nil); fmt.Sprint(got) != fmt.Sprint([]netip.AddrPort{lo4, netip.MustParseAddrPort("127.0.0.2:8080")}) {
		t.Fatalf("with no way to ask isLocal: %v, want only loopbacks", got)
	}
}
