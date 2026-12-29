//go:build linux

package proxy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/internal/testnet"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"
)

// servingOwnServer hands serveOwnServer a connection process caller made to
// addr. It returns the app's end, and what serveOwnServer answers once it is
// done with it.
func servingOwnServer(ctx context.Context, t *testing.T, p *Proxy, mode models.Mode, caller int, addr string) (app *net.TCPConn, done chan bool) {
	t.Helper()
	at := netip.MustParseAddrPort(addr)
	dest := &agent.NetworkAddress{Version: 4, Port: uint32(at.Port()), KernelPid: uint32(caller), AgentNsPid: uint32(caller)}
	app, src := acceptedConn(t)
	if err := app.SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
		t.Fatal(err)
	}
	done = make(chan bool, 1)
	go func() {
		served := p.serveOwnServer(ctx, mode, src.Conn, dest, addr, nil)
		if !served {
			_, _ = bufio.NewReader(src).ReadString('\n') // its mocks would read it
		}
		_ = src.Close()
		done <- served
	}()
	return app, done
}

// ownServerCall is one call process caller made to addr on a connection of its
// own: whether serveOwnServer relayed it, and what the app read until the
// connection ended.
func ownServerCall(t *testing.T, p *Proxy, mode models.Mode, caller int, addr string) (served bool, got string) {
	t.Helper()
	app, done := servingOwnServer(context.Background(), t, p, mode, caller, addr)
	got = greet(t, app)
	_ = app.Close()
	return awaitEvent(t, done, "serveOwnServer returning after the app hung up"), got
}

// greet sends a greeter one call, and returns what the app read until the
// greeter ended its side.
func greet(t *testing.T, app net.Conn) string {
	t.Helper()
	if _, err := io.WriteString(app, "hello\n"); err != nil {
		t.Fatalf("the app's write: %v", err)
	}
	b, err := io.ReadAll(app)
	if err != nil {
		t.Fatalf("the app's read: %v", err)
	}
	return string(b)
}

const greeting = "the app's own server"

// serveEach is a server of this process at addr that hands each connection to
// handle, and closes it after.
func serveEach(t *testing.T, addr string, handle func(net.Conn)) *net.TCPListener {
	t.Helper()
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Skipf("cannot listen on %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { defer func() { _ = c.Close() }(); handle(c) }()
		}
	}()
	return l.(*net.TCPListener)
}

// greeter answers each connection's first line with greeting.
func greeter(t *testing.T, addr string) *net.TCPListener {
	t.Helper()
	return serveEach(t, addr, func(c net.Conn) {
		if _, err := bufio.NewReader(c).ReadString('\n'); err == nil {
			_, _ = io.WriteString(c, greeting)
		}
	})
}

// replayingProxy is an app replay's agent as Kubernetes runs it: beside the
// app in its pod (--is-docker), told no pid of it.
func replayingProxy() *Proxy { return &Proxy{IsDocker: true, logger: zap.NewNop()} }

// A replayed app that sets up a WireMock it runs in itself calls it over
// localhost. That server is up in the replay too, so it answers, whatever the
// recording has for its port: a recording made before those calls were told
// apart holds them as a dependency's, some of them only.
func TestAReplayedAppsCallToItsOwnServerReachesIt(t *testing.T) {
	recorded.forget()
	t.Cleanup(recorded.forget)
	rows := []struct{ listen, call string }{
		{"127.0.0.1:0", "127.0.0.1"}, {"[::1]:0", "::1"}, {"0.0.0.0:0", "127.0.0.1"},
		{"127.0.0.1:0", "::1"}, // "localhost", which names both, tried in this order
	}
	if lan, ok := lanIPv4(t); ok { // a pod's own address
		rows = append(rows, struct{ listen, call string }{"0.0.0.0:0", lan})
	}
	for _, tc := range rows {
		t.Run("listening at "+tc.listen+", called at "+tc.call, func(t *testing.T) {
			port := uint32(greeter(t, tc.listen).Addr().(*net.TCPAddr).Port)
			dst := net.JoinHostPort(tc.call, strconv.Itoa(int(port)))
			p := replayingProxy()
			for i, about := range []string{"a port no recording called", "a port the recording called"} {
				// Mocks of a call to a network address do not say it was this machine's.
				want := i == 0 || net.ParseIP(tc.call).IsLoopback()
				if served, got := ownServerCall(t, p, models.MODE_TEST, os.Getpid(), dst); served != want || (got == greeting) != want {
					t.Errorf("%s: served=%v, the app read %q; want its own server to answer: %v", about, served, got, want)
				}
				recorded.add([]*models.Mock{recordedPlainDep(port)})
			}
			if n := p.selfCalls.Load(); n == 0 {
				t.Error("no self-call is counted")
			}
		})
	}
}

// lanIPv4 is an IPv4 address of this machine that is not loopback, if it has
// one.
func lanIPv4(t *testing.T) (string, bool) {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && n.IP.To4() != nil {
			return n.IP.String(), true
		}
	}
	t.Log("this machine has no IPv4 address but loopback: a call to one is left out")
	return "", false
}

// The same, through the proxy's handling of a connection: the call never
// reaches the parsers, which have no mock for it here.
func TestAReplayedAppsCallToItsOwnServerIsRelayedByTheProxy(t *testing.T) {
	addr := greeter(t, "127.0.0.1:0").Addr().String()
	p := replayProxyTo(t, addr, models.OutgoingOptions{})
	p.IsDocker = true
	dest := ipv4Dest(t, addr)
	dest.KernelPid, dest.AgentNsPid = uint32(os.Getpid()), uint32(os.Getpid())
	p.DestInfo = fakeDestInfo{dest: dest}
	app, src := acceptedConn(t)
	done := make(chan error, 1)
	go func() { done <- p.handleConnection(context.Background(), src.Conn) }()
	if got := greet(t, app); got != greeting {
		t.Fatalf("the app read %q, want its own server's answer", got)
	}
	_ = app.Close()
	if err := awaitEvent(t, done, "handleConnection returning after the app hung up"); err != nil {
		t.Fatalf("handleConnection: %v", err)
	}
}

// Every byte goes both ways, and each side sees the other's end while its own
// is still open.
func TestAnOwnServersConnectionIsRelayedWhole(t *testing.T) {
	addr := serveEach(t, "127.0.0.1:0", func(c net.Conn) { // answers only once the app is done sending
		if b, err := io.ReadAll(c); err == nil {
			_, _ = c.Write(b)
		}
	}).Addr().String()
	app, done := servingOwnServer(context.Background(), t, replayingProxy(), models.MODE_TEST, os.Getpid(), addr)
	sent := bytes.Repeat([]byte("0123456789abcdef"), 1<<16)
	if _, err := app.Write(sent); err != nil {
		t.Fatal(err)
	}
	if err := app.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(app); err != nil || !bytes.Equal(got, sent) {
		t.Fatalf("the app read %d bytes (%v), want the %d it sent", len(got), err, len(sent))
	}
	if !awaitEvent(t, done, "serveOwnServer returning") {
		t.Fatal("serveOwnServer left the call to the mocks")
	}
}

// An app keeps a connection to its own server open for its life; the proxy
// stops without waiting for it.
func TestAnIdleConnectionToAnOwnServerEndsWithTheProxy(t *testing.T) {
	hungUp := make(chan struct{})
	addr := serveEach(t, "127.0.0.1:0", func(c net.Conn) {
		_, _ = io.WriteString(c, "up")
		_, _ = io.Copy(io.Discard, c)
		close(hungUp)
	}).Addr().String()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	app, done := servingOwnServer(ctx, t, replayingProxy(), models.MODE_TEST, os.Getpid(), addr)
	if _, err := io.ReadFull(app, make([]byte, 2)); err != nil {
		t.Fatalf("premise: the connection is not up: %v", err)
	}
	stop()
	awaitEvent(t, done, "the relay ending with the proxy")
	awaitEvent(t, hungUp, "the app's server seeing its connection end")
}

// A server that resets the connection under a waiting call, as a WireMock
// fault does, fails the call at once.
func TestAnOwnServersResetEndsTheCall(t *testing.T) {
	addr := serveEach(t, "127.0.0.1:0", func(c net.Conn) {
		_, _ = bufio.NewReader(c).ReadString('\n')
		_ = c.(*net.TCPConn).SetLinger(0)
	}).Addr().String()
	app, done := servingOwnServer(context.Background(), t, replayingProxy(), models.MODE_TEST, os.Getpid(), addr)
	if _, err := io.WriteString(app, "hello\n"); err != nil {
		t.Fatal(err)
	}
	var timeout net.Error
	if n, err := app.Read(make([]byte, 1)); n != 0 || err == nil || errors.As(err, &timeout) && timeout.Timeout() {
		t.Fatalf("the app read %d bytes (%v), want its connection ended", n, err)
	}
	awaitEvent(t, done, "serveOwnServer returning")
}

// A test's end waits for the calls keploy is still answering. One the app gave
// up on, which its own server has not answered, is not one.
func TestACallTheAppGaveUpOnHoldsUpNoTestsEnd(t *testing.T) {
	gaveUp, answer := make(chan struct{}), make(chan struct{})
	addr := serveEach(t, "127.0.0.1:0", func(c net.Conn) {
		_, _ = io.Copy(io.Discard, c)
		close(gaveUp)
		<-answer
	}).Addr().String()
	t.Cleanup(func() { close(answer) })
	tr := &inflight{}
	app, accepted := acceptedPair(t, tr)
	dest := ipv4Dest(t, addr)
	dest.KernelPid, dest.AgentNsPid = uint32(os.Getpid()), uint32(os.Getpid())
	go replayingProxy().serveOwnServer(integrations.WithRequestHolder(context.Background(), accepted), models.MODE_TEST, accepted, dest, addr, nil)
	if _, err := io.WriteString(app, "hello\n"); err != nil {
		t.Fatal(err)
	}
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	awaitEvent(t, gaveUp, "the app's server seeing the app's end")
	settled := make(chan struct{})
	go func() {
		waitSettled(t, tr, func() bool { return tr.Pending(true) == 0 })
		close(settled)
	}()
	awaitEvent(t, settled, "a test's end no longer waiting for the call")
}

// A connection already opened to the server (the handshake hold's) is the one
// the call goes over: left unused beside a second, it would hold a server that
// takes one connection at a time.
func TestACallToAnOwnServerTakesTheConnectionOpenedForIt(t *testing.T) {
	var accepted atomic.Int32
	addr := serveEach(t, "127.0.0.1:0", func(c net.Conn) {
		accepted.Add(1)
		if _, err := bufio.NewReader(c).ReadString('\n'); err == nil {
			_, _ = io.WriteString(c, greeting)
		}
	}).Addr().String()
	opened, err := util.DialUpstream(context.Background(), nil, "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	pre := util.NewPredialed(addr, opened)
	dest := ipv4Dest(t, addr)
	dest.KernelPid, dest.AgentNsPid = uint32(os.Getpid()), uint32(os.Getpid())
	app, src := acceptedConn(t)
	go func() {
		replayingProxy().serveOwnServer(context.Background(), models.MODE_TEST, src.Conn, dest, addr, pre)
		_ = src.Close()
	}()
	if got := greet(t, app); got != greeting {
		t.Fatalf("the app read %q, want its own server's answer", got)
	}
	if n := accepted.Load(); n != 1 {
		t.Errorf("the app's server got %d connections, want the one opened for the call", n)
	}
}

// A mock.real entry that names the app's own server still counts it reached:
// a run whose entry is never reached fails.
func TestAMockRealEntryForTheAppsOwnServerIsReached(t *testing.T) {
	addr := greeter(t, "127.0.0.1:0").Addr().String()
	p := replayProxyTo(t, addr, models.OutgoingOptions{})
	p.IsDocker = true
	p.real.Store(realProxy(t, []string{addr}, nil).real.Load())
	dest := ipv4Dest(t, addr)
	dest.KernelPid, dest.AgentNsPid = uint32(os.Getpid()), uint32(os.Getpid())
	p.DestInfo = fakeDestInfo{dest: dest}
	app, src := acceptedConn(t)
	done := make(chan error, 1)
	go func() { done <- p.handleConnection(context.Background(), src.Conn) }()
	if got := greet(t, app); got != greeting {
		t.Fatalf("the app read %q, want its own server's answer", got)
	}
	_ = app.Close()
	if err := awaitEvent(t, done, "handleConnection returning after the app hung up"); err != nil {
		t.Fatalf("handleConnection: %v", err)
	}
	if got := p.RealRun().Reached; !slices.Equal(got, []string{addr}) {
		t.Errorf("reached %v, want %v", got, addr)
	}
}

// Everything that is not a replayed app calling a server in its own process
// stays on the mocks.
func TestOnlyACallToTheAppsOwnServerLeavesTheMocks(t *testing.T) {
	l := greeter(t, "127.0.0.1:0")
	dst := l.Addr().String()
	nobody := testnet.RefusedAddr(t, "tcp")
	everywhere := strconv.Itoa(greeter(t, ":0").Addr().(*net.TCPAddr).Port) // as Java listens
	other := hold(t)

	mock := replayingProxy()
	mock.mockMode = true
	type row struct {
		name   string
		p      *Proxy
		mode   models.Mode
		caller int
		dst    string
	}
	rows := []row{
		{"a sidecar's port: another process listens there", replayingProxy(), models.MODE_TEST, other.Process.Pid, dst},
		{"a port nothing listens on", replayingProxy(), models.MODE_TEST, os.Getpid(), nobody},
		{"another machine's address", replayingProxy(), models.MODE_TEST, os.Getpid(), net.JoinHostPort("192.0.2.1", everywhere)},
		{"a caller the agent cannot name", replayingProxy(), models.MODE_TEST, 0, dst},
		{"a recording", replayingProxy(), models.MODE_RECORD, os.Getpid(), dst},
		{"keploy mock, which has a rule of its own", mock, models.MODE_TEST, os.Getpid(), dst},
	}
	if l, err := net.Listen("tcp", "[::1]:0"); err != nil {
		t.Logf("no IPv6 listener here (%v): a dial its server refuses is left out", err)
	} else {
		defer func() { _ = l.Close() }()
		rows = append(rows, row{"an address whose dial does not reach the server", replayingProxy(), models.MODE_TEST, os.Getpid(),
			net.JoinHostPort("0.0.0.0", strconv.Itoa(l.Addr().(*net.TCPAddr).Port))})
	}
	for _, tc := range rows {
		if served, got := ownServerCall(t, tc.p, tc.mode, tc.caller, tc.dst); served || got != "" {
			t.Errorf("%s: served=%v, the app read %q; want it left to the mocks", tc.name, served, got)
		}
	}
}

// A pre-fork server's workers share one listening socket: each is a holder,
// not only the one a walk of the processes finds first.
func TestHoldsListenerFindsEveryHolder(t *testing.T) {
	l, port := listenLocal(t)
	f, err := l.File()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	worker := exec.Command("sleep", "60")
	worker.ExtraFiles = []*os.File{f}
	if err := worker.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = worker.Process.Kill(); _ = worker.Wait() })

	ip := net.ParseIP("127.0.0.1")
	for _, pid := range []int{os.Getpid(), worker.Process.Pid} {
		if !holdsListener(pid, ip, port) {
			t.Errorf("process %d holds the listener and is not said to", pid)
		}
	}
	for _, pid := range []int{os.Getppid(), 0} {
		if holdsListener(pid, ip, port) {
			t.Errorf("process %d does not hold the listener and is said to", pid)
		}
	}
	_ = l.Close()
	if holdsListener(worker.Process.Pid+1<<22, ip, port) {
		t.Error("a process that is not there holds the listener")
	}
}

// The port alone does not name the server: the app may listen on it at one
// address and a sidecar at another, and the call goes where the kernel sends it.
func TestHoldsListenerAsksForTheSocketTheCallReaches(t *testing.T) {
	v4, v6 := netip.MustParseAddr("127.0.0.1"), netip.IPv6Loopback()
	any4, any6 := netip.IPv4Unspecified(), netip.IPv6Unspecified()
	lan4, lan6 := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("2001:db8::1")
	// The app's listener is a real one; a sidecar's inode is no fd of its.
	l, _ := listenLocal(t)
	f, err := l.File()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		t.Fatal(err)
	}
	app := func(at netip.Addr, family uint8, only bool) util.ListenSocket {
		return util.ListenSocket{Addr: at, Family: family, Inode: uint32(st.Ino), V6Only: only, V6OnlyKnown: family == unix.AF_INET6}
	}
	sidecar := func(at netip.Addr, family uint8, only bool) util.ListenSocket {
		s := app(at, family, only)
		s.Inode = 1
		return s
	}
	const in4, in6 = unix.AF_INET, unix.AF_INET6
	saved := listenSockets
	t.Cleanup(func() { listenSockets = saved })
	for _, tc := range []struct {
		name  string
		to    netip.Addr
		socks []util.ListenSocket
		want  bool
	}{
		{"the app at the address", v4, []util.ListenSocket{app(v4, in4, false)}, true},
		{"the app at every IPv4 address", v4, []util.ListenSocket{app(any4, in4, false)}, true},
		{"the app at every address, as Java listens", v4, []util.ListenSocket{app(any6, in6, false)}, true},
		{"the app at every address, called over IPv6", v6, []util.ListenSocket{app(any6, in6, false)}, true},
		{"the app at the address, the sidecar at every one", v4, []util.ListenSocket{sidecar(any4, in4, false), app(v4, in4, false)}, true},
		{"the app at IPv6 loopback, the sidecar called at IPv4's", v4, []util.ListenSocket{app(v6, in6, true), sidecar(v4, in4, false)}, false},
		{"the app at IPv4 loopback alone, called at IPv6's: localhost", v6, []util.ListenSocket{app(v4, in4, false)}, true},
		{"the sidecar at IPv4 loopback alone, called at IPv6's", v6, []util.ListenSocket{sidecar(v4, in4, false)}, false},
		{"the app at IPv4 loopback, the sidecar called at IPv6's", v6, []util.ListenSocket{app(v4, in4, false), sidecar(v6, in6, true)}, false},
		{"the app at another loopback address", v4, []util.ListenSocket{app(netip.MustParseAddr("127.0.0.2"), in4, false)}, false},
		{"the app at every address, the sidecar at the one called", v4, []util.ListenSocket{app(any4, in4, false), sidecar(v4, in4, false)}, false},
		{"the app at every IPv6 address, the sidecar at every IPv4 one", v4, []util.ListenSocket{app(any6, in6, false), sidecar(any4, in4, false)}, false},
		{"the app at every IPv6 address and no IPv4 one", lan4, []util.ListenSocket{app(any6, in6, true)}, false},
		{"the app at every IPv4 address, called over IPv6", lan6, []util.ListenSocket{app(any4, in4, false)}, false},
		{"the app one of several that share the address", v4, []util.ListenSocket{sidecar(v4, in4, false), app(v4, in4, false)}, true},
	} {
		listenSockets = func(uint16) ([]util.ListenSocket, error) { return tc.socks, nil }
		if got := holdsListener(os.Getpid(), net.IP(tc.to.AsSlice()), 80); got != tc.want {
			t.Errorf("%s: holds=%v, want %v", tc.name, got, tc.want)
		}
	}
}

// Without sock_diag, /proc/net/tcp says who listens. A link-local listener's
// address has its device as its zone in one of the two alone.
func TestHoldsListenerReadsProcWhenSockDiagFails(t *testing.T) {
	saved := listenSockets
	t.Cleanup(func() { listenSockets = saved })
	for _, tc := range []struct {
		network, at string
		reached     []string
		not         []string
	}{
		{"tcp4", "127.0.0.1", []string{"127.0.0.1", "::1"}, []string{"127.0.0.2"}},
		{"tcp4", "0.0.0.0", []string{"127.0.0.1", "192.0.2.1"}, []string{"2001:db8::1"}},
		{"tcp", "::", []string{"192.0.2.1", "2001:db8::1"}, nil}, // both families, as Java listens
		{"tcp6", "fe80::5%lo", []string{"fe80::5"}, []string{"fe80::6"}},
	} {
		l, err := listenFree(t, tc.network, tc.at)
		if err != nil {
			if tc.network != "tcp4" {
				t.Logf("no IPv6 listener at %s here (%v): left out", tc.at, err)
				continue
			}
			t.Fatal(err)
		}
		port := uint32(l.Addr().(*net.TCPAddr).Port)
		for from, read := range map[string]func(uint16) ([]util.ListenSocket, error){
			"sock_diag": saved,
			"/proc":     func(uint16) ([]util.ListenSocket, error) { return nil, errors.New("no inet_diag") },
		} {
			listenSockets = read
			for _, ip := range tc.reached {
				if !holdsListener(os.Getpid(), net.ParseIP(ip), port) {
					t.Errorf("%s: the app's listener at %s was not found for a call to %s", from, tc.at, ip)
				}
			}
			for _, ip := range tc.not {
				if holdsListener(os.Getpid(), net.ParseIP(ip), port) {
					t.Errorf("%s: the app's listener at %s is taken for a call to %s", from, tc.at, ip)
				}
			}
		}
	}
}

// ownServerMock is the recording of a call to host, made at at.
func ownServerMock(name, host string, at time.Time) *models.Mock {
	return &models.Mock{Name: name, Kind: models.HTTP, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
		Spec: models.MockSpec{
			HTTPReq:          &models.HTTPReq{Method: "POST", URL: "/vendor", Header: map[string]string{"Host": host}},
			ReqTimestampMock: at, ResTimestampMock: at.Add(time.Millisecond)}}
}

// ownServerCallTo is ownServerMock of a recording that says where the call
// went (destAddr), as an agent's does. One with no host is not HTTP.
func ownServerCallTo(name, host, dest string, at time.Time) *models.Mock {
	m := ownServerMock(name, host, at)
	m.Spec.Metadata = map[string]string{"destAddr": dest}
	if host == "" {
		m.Kind, m.Spec.HTTPReq = models.GENERIC, nil
	}
	return m
}

// The recorded calls to the app's own server are used by the app's making
// them, though no mock answered: else each was reported as a call the app no
// longer makes. Only those of the test it makes one in, and only those to that
// server: a call to another machine's same port, or to a sidecar, that the app
// dropped is still one it did not make, and so is one of a test in which it
// called its server no more.
func TestACallToTheAppsOwnServerUsesTheTestsMocksOfIt(t *testing.T) {
	addr := serveEach(t, "127.0.0.1:0", func(c net.Conn) { _, _ = io.Copy(c, c) }).Addr().String()
	port := strconv.Itoa(mustPort(t, addr))
	first := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	second := first.Add(time.Minute)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	p := replayingProxy()
	p.mockManager = mm
	recording := func() []*models.Mock {
		in := first.Add(100 * time.Millisecond)
		return []*models.Mock{
			ownServerMock("own", "localhost:"+port, in),
			ownServerMock("own-by-address", "127.0.0.1:"+port, in),
			ownServerMock("own-over-ipv6", "[::1]:"+port, in),
			ownServerCallTo("own-by-a-name", "stubs.example.com", "127.0.0.1:"+port, in),
			ownServerCallTo("own-not-http", "", "127.0.0.1:"+port, in),
			ownServerCallTo("another-machines-by-localhost", "localhost:"+port, "192.0.2.1:"+port, in),
			ownServerMock("own-in-the-second", "localhost:"+port, second.Add(100*time.Millisecond)),
			ownServerMock("another-machines", "payments:"+port, in),
			ownServerMock("a-sidecars", "localhost:1", in),
			ownServerMock("no-host", "", in),
		}
	}
	stage := func(start, end time.Time) { mm.SetMocksWithWindow(recording(), nil, start, end) }
	app, _ := servingOwnServer(context.Background(), t, p, models.MODE_TEST, os.Getpid(), addr)
	call := func() {
		t.Helper()
		if _, err := io.WriteString(app, "ping"); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(app, make([]byte, 4)); err != nil {
			t.Fatal(err)
		}
	}
	// As the replayer reads a test: its window closes as its response comes,
	// before what it used is asked for.
	expectUsed := func(when string, want ...string) {
		t.Helper()
		p.CloseActiveTestWindow(when)
		states, err := p.GetConsumedMocks(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		got := consumedNames(states)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("%s: used %v, want %v", when, got, want)
		}
	}

	all := []string{"own", "own-by-a-name", "own-by-address", "own-not-http", "own-over-ipv6"}
	stage(models.BaseTime, time.Now())
	call()
	expectUsed("a call as the app starts")
	mm.SetFilteredMocks(recording())
	call()
	expectUsed("a call with every test's mocks staged and no test open")
	stage(first, first.Add(time.Second))
	call()
	call()
	expectUsed("the first test, which calls it twice", all...)
	stage(second, second.Add(time.Second))
	expectUsed("the second test, which does not call it")
	stage(second, second.Add(time.Second))
	call()
	expectUsed("the second test, which calls it", "own-in-the-second")
	stage(first, first.Add(time.Second))
	call()
	expectUsed("the first test, run again", all...)
}

// Under exact serving a mock its test left unused fails it.
func TestAnExactTestsCallToTheAppsOwnServerIsNoMissingCall(t *testing.T) {
	own := greeter(t, "127.0.0.1:0").Addr().String()
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	p := replayingProxy()
	p.mockManager = mm
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	mocks := []*models.Mock{ownServerMock("own", own, at), ownServerMock("a-dependencys", "payments:80", at)}
	for _, tc := range []struct {
		name         string
		calls        bool
		used, unused []string
	}{
		{"the test calls it", true, []string{"own"}, []string{"a-dependencys"}},
		{"the test, run again", true, []string{"own"}, []string{"a-dependencys"}},
		{"the test calls it no more", false, nil, []string{"own", "a-dependencys"}},
	} {
		mm.ServeExactTest("T", mocks)
		if tc.calls {
			if served, _ := ownServerCall(t, p, models.MODE_TEST, os.Getpid(), own); !served {
				t.Fatal("premise: the call was not relayed")
			}
		}
		if err := p.ServeExactPool(models.PoolKeyNone, nil); err != nil {
			t.Fatal(err)
		}
		_, used, unused, _ := mm.ExactTestOutcome()
		if !slices.Equal(used, tc.used) || !slices.Equal(unused, tc.unused) {
			t.Errorf("%s: used %v, unused %v; want %v, %v", tc.name, used, unused, tc.used, tc.unused)
		}
	}
}
