//go:build linux && pidmap_integration

// Root-only, like the other pidmap_integration tests: it loads keploy's BPF
// objects (the main one and the ingress lookup) into the running kernel and
// attaches the lookup to this process's network namespace.

package linux

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/rlimit"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sys/unix"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/internal/testnet"
	"go.keploy.io/server/v3/utils/bindaddr"
	"go.keploy.io/server/v3/utils/plaintcp"
)

// ingressHoldAgent loads keploy's main object as the agent does and returns
// the hooks, the hold not started.
func ingressHoldAgent(t *testing.T) *Hooks {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root to load BPF programs")
	}
	if err := rlimit.RemoveMemlock(); err != nil {
		t.Fatal(err)
	}
	spec, err := loadBpf()
	if err != nil {
		t.Fatal(err)
	}
	if p := spec.Programs["k_sockops"]; p != nil {
		p.Type = ebpf.SockOps
		p.AttachType = ebpf.AttachCGroupSockOps
	}
	h := NewHooks(zap.NewNop(), &config.Config{})
	if err := spec.LoadAndAssign(&h.objects, nil); err != nil {
		t.Fatalf("load keploy's BPF object: %v", err)
	}
	t.Cleanup(func() { _ = h.objects.Close() })
	return h
}

// heldPort is a port nothing listens on for the test's life:
// testnet.RefusedAddr holds it with a socket that never listens, at every
// address, so a call to it that the lookup leaves to the kernel is refused
// and no other socket can take it meanwhile. A socket that does not listen
// takes no call, and the lookup runs before the kernel's own, so the hold
// changes nothing the lookup or the park sees.
func heldPort(t *testing.T) uint16 {
	t.Helper()
	_, p, err := net.SplitHostPort(testnet.RefusedAddr(t, "tcp"))
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.ParseUint(p, 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	return uint16(n)
}

// sharedPort is heldPort for a row that listens at the port later:
// testnet.SharedPort holds it, and listenShared opens a listener beside the
// hold.
func sharedPort(t *testing.T) uint16 {
	t.Helper()
	return uint16(testnet.SharedPort(t))
}

// listenShared opens a plain TCP listener (no MPTCP, as the agent's
// forwarder is) at host:port, a port sharedPort holds, beside the hold. It
// is closed when the test ends if the test has not closed it.
func listenShared(t *testing.T, network, host string, port uint16) net.Listener {
	t.Helper()
	lc := testnet.SharedListenConfig()
	lc.SetMultipathTCP(false)
	ln, err := lc.Listen(context.Background(), network, net.JoinHostPort(host, strconv.Itoa(int(port))))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

func dialPort(port uint16) (net.Conn, error) {
	return net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))), 10*time.Second)
}

// movedAndNoted writes what the bind hooks write for an app socket that
// bound port orig on 0.0.0.0 and was moved: app_port_info[orig], and, with
// structs.FlagIngressHold, its note. It returns the moved port.
func movedAndNoted(t *testing.T, h *Hooks, orig uint16, note bool) uint16 {
	t.Helper()
	moved := heldPort(t)
	if err := h.objects.AppPortInfo.Update(orig, appPortTranslate{ProxyPort: orig, ApplicationPort: moved}, ebpf.UpdateAny); err != nil {
		t.Fatal(err)
	}
	if note {
		if err := h.objects.AppPortBinds.Update(appBindKey{Port: orig, Kind: appBindV4}, appBindCount{N: 1}, ebpf.UpdateAny); err != nil {
			t.Fatal(err)
		}
	}
	return moved
}

// holdCgroup is a cgroup of the test's own, where the hold attaches its
// release program as it does on the app's.
func holdCgroup(t *testing.T) string {
	t.Helper()
	cg, err := os.MkdirTemp(cgroupV2Root(t), "keploy-ingress-test-")
	if err != nil {
		t.Fatalf("create a cgroup: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(cg) })
	return cg
}

// attachOwnConnections attaches the main object's k_sockops and
// k_app_conn_release to cg, as load attaches them in every mode: they note
// the agent's own connections to the application as each begins and take
// their entries out as their sockets go (k_ingress_own.h), which the hold's
// lookup and the getpeername hooks read.
func attachOwnConnections(t *testing.T, h *Hooks, cg string) {
	t.Helper()
	for _, p := range []struct {
		prog   *ebpf.Program
		attach ebpf.AttachType
	}{
		{h.objects.K_sockops, ebpf.AttachCGroupSockOps},
		{h.objects.K_appConnRelease, ebpf.AttachCgroupInetSockRelease},
	} {
		l, err := link.AttachCgroup(link.CgroupOptions{Path: cg, Attach: p.attach, Program: p.prog})
		if err != nil {
			t.Fatalf("attach %v: %v", p.attach, err)
		}
		t.Cleanup(func() { _ = l.Close() })
	}
}

// armPark puts h's park in the lookup (ArmIngressPark), as the ingress
// manager does as its accept loop on it starts.
func armPark(t *testing.T, h *Hooks) {
	t.Helper()
	if err := h.ArmIngressPark(); err != nil {
		t.Fatal(err)
	}
}

// refusedPort dials port and fails the test unless it is refused.
func refusedPort(t *testing.T, port uint16, what string) {
	t.Helper()
	c, err := dialPort(port)
	if err == nil {
		_ = c.Close()
		t.Fatalf("%s: the call was answered, want it refused", what)
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("%s: %v, want refused", what, err)
	}
}

// The agent's hold against keploy's own objects: a port the bind hooks moved
// (app_port_info and the note of the app's bind, written here as they write
// them inside the app's bind) is refused while nothing holds it, as before;
// held, a call to it is accepted on the park with the dialed port as its
// local address, before any forwarder listens; once the forwarder is
// registered, the port's calls are the forwarder's. A moved port with no
// note (no socket of the app's bound it, or the hold's flag was off) is the
// kernel's. The park and the forwarder are plain TCP.
func TestAMovedPortIsHeldByTheParkUntilItsForwarderListens(t *testing.T) {
	h := ingressHoldAgent(t)
	orig := sharedPort(t)
	moved := movedAndNoted(t, h, orig, true)
	unnoted := heldPort(t)
	movedAndNoted(t, h, unnoted, false)
	if c, err := dialPort(orig); err == nil {
		_ = c.Close()
		t.Fatal("the moved port answered before anything held it")
	} else if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("dial before the hold: %v, want refused", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.startIngressHold(ctx, holdCgroup(t))
	armPark(t, h) // as the ingress manager does as its accept loop starts
	if !h.IngressHeld() {
		t.Fatal("the hold did not start on this kernel")
	}
	park := h.IngressParkListener()
	if p := listenerProtocol(t, park); p != unix.IPPROTO_TCP {
		t.Fatalf("the park is protocol %d, want plain TCP", p)
	}
	if got, ok := h.MovedPort(orig); !ok || got != moved {
		t.Fatalf("MovedPort(%d) = %d, %v; want %d", orig, got, ok, moved)
	}

	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := park.Accept()
		if err == nil {
			accepted <- c
		}
	}()
	c, err := dialPort(orig)
	if err != nil {
		t.Fatalf("dial the held port: %v, want the park to take it", err)
	}
	defer func() { _ = c.Close() }()
	select {
	case p := <-accepted:
		if got := p.LocalAddr().(*net.TCPAddr).Port; got != int(orig) {
			t.Fatalf("the parked connection's local port is %d, want the dialed %d", got, orig)
		}
		_ = p.Close()
	case <-time.After(10 * time.Second):
		t.Fatal("the park did not accept the call")
	}
	if n := h.IngressLookupCounts()["parked"]; n != 1 {
		t.Fatalf("parked %d, want 1", n)
	}
	refusedPort(t, unnoted, "a moved port no socket of the app's is noted for")
	if n := h.IngressLookupCounts()["not_where_the_app_bound"]; n == 0 {
		t.Fatalf("the unnoted port's lookup was not counted: %v", h.IngressLookupCounts())
	}

	fwd := listenShared(t, "tcp4", "0.0.0.0", orig)
	h.RegisterIngressForwarder(orig, fwd)
	fwdAccepted := make(chan struct{}, 1)
	go func() {
		c, err := fwd.Accept()
		if err == nil {
			_ = c.Close()
			fwdAccepted <- struct{}{}
		}
	}()
	c2, err := dialPort(orig)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c2.Close() }()
	select {
	case <-fwdAccepted:
	case <-time.After(10 * time.Second):
		t.Fatal("the registered forwarder did not get the port's call")
	}
	if n := h.IngressLookupCounts()["parked"]; n != 1 {
		t.Fatalf("parked %d after the forwarder registered, want still 1", n)
	}

	// Recording ends: the hold's link and park close with its context, so
	// the port is steered nowhere and, with nothing listening on it, refused,
	// as before keploy held it.
	_ = fwd.Close()
	cancel()
	for deadline := time.Now().Add(10 * time.Second); h.IngressHeld(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the hold did not close with its context")
		}
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		c, err := dialPort(orig)
		if err != nil && errors.Is(err, syscall.ECONNREFUSED) {
			break
		}
		if c != nil {
			_ = c.Close()
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the hold closed, a call to the port: %v, want it refused (the lookup and park still hold it)", err)
		}
	}
}

func listenerProtocol(t *testing.T, ln net.Listener) int {
	t.Helper()
	listeners := []net.Listener{ln}
	if ml, ok := ln.(*bindaddr.MultiListener); ok {
		listeners = ml.Listeners()
	}
	var first int
	for i, l := range listeners {
		rc, err := l.(*net.TCPListener).SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		var p int
		var gerr error
		if err := rc.Control(func(fd uintptr) { p, gerr = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_PROTOCOL) }); err != nil {
			t.Fatal(err)
		}
		if gerr != nil {
			t.Fatal(gerr)
		}
		if i == 0 {
			first = p
		} else if p != first {
			t.Fatalf("MultiListener socket %d protocol = %d, want %d", i, p, first)
		}
	}
	return first
}

// ingressSockHelperEnv runs the test binary as an app process in the hold's
// cgroup (TestMain): it opens a TCP socket, prints its cookie, and closes it
// when told, then says so.
const ingressSockHelperEnv = "KEPLOY_INGRESS_SOCK_HELPER"

func runIngressSockHelper() int {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
	if err != nil {
		fmt.Println("helper:", err)
		return 3
	}
	cookie, err := unix.GetsockoptUint64(fd, unix.SOL_SOCKET, unix.SO_COOKIE)
	if err != nil {
		fmt.Println("helper:", err)
		return 3
	}
	fmt.Println("cookie", cookie)
	in := bufio.NewReader(os.Stdin)
	if _, err := in.ReadString('\n'); err != nil {
		return 3
	}
	_ = unix.Close(fd)
	fmt.Println("closed")
	_, _ = io.Copy(io.Discard, in)
	return 0
}

// When an app socket the bind hooks noted goes, the hold's release program,
// which keploy attaches to the app's cgroup, takes its note back: the port
// the app let go is not held, and a call to it is refused, as without
// keploy (app_port_info still names where a bind of it would be moved).
func TestAPortWhoseSocketWentIsNotHeld(t *testing.T) {
	h := ingressHoldAgent(t)
	cg := holdCgroup(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.startIngressHold(ctx, cg)
	armPark(t, h) // as the ingress manager does as its accept loop starts
	if !h.IngressHeld() {
		t.Fatal("the hold did not start on this kernel")
	}
	go func() {
		for {
			c, err := h.IngressParkListener().Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	cgf, err := os.Open(cg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cgf.Close() }()
	cmd := exec.Command(appExe(), "-test.run=^$")
	cmd.Env = append(os.Environ(), ingressSockHelperEnv+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(cgf.Fd()), Pdeathsig: syscall.SIGKILL}
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdin.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	out := bufio.NewReader(stdout)
	line, err := out.ReadString('\n')
	var cookie uint64
	if _, serr := fmt.Sscanf(line, "cookie %d", &cookie); err != nil || serr != nil {
		t.Fatalf("the helper said %q (%v, %v)", line, err, serr)
	}

	// The note the bind hooks' post_bind writes for the helper's socket.
	orig := heldPort(t)
	movedAndNoted(t, h, orig, true)
	key := appBindKey{Port: orig, Kind: appBindV4}
	if err := h.objects.AppBindSocks.Update(cookie, key, ebpf.UpdateAny); err != nil {
		t.Fatal(err)
	}
	c, err := dialPort(orig)
	if err != nil {
		t.Fatalf("dial the noted port: %v, want the park to take it", err)
	}
	_ = c.Close()

	if _, err := io.WriteString(stdin, "close\n"); err != nil {
		t.Fatal(err)
	}
	if line, err := out.ReadString('\n'); err != nil || line != "closed\n" {
		t.Fatalf("the helper said %q (%v), want closed", line, err)
	}
	var k appBindKey
	if err := h.objects.AppBindSocks.Lookup(cookie, &k); !errors.Is(err, ebpf.ErrKeyNotExist) {
		t.Fatalf("the gone socket's note is still there (%+v, %v): the release program is not on the app's cgroup", k, err)
	}
	var n appBindCount
	if err := h.objects.AppPortBinds.Lookup(key, &n); err != nil || n.N != 0 {
		t.Fatalf("the port's count after its socket went: %+v (%v), want 0", n, err)
	}
	refusedPort(t, orig, "a port whose noted socket went")
}

// acceptedOn reports whether ln accepts a connection within 10 s (each call
// takes one).
func acceptedOn(ln net.Listener) <-chan bool {
	got := make(chan bool, 1)
	go func() {
		if tl, ok := ln.(*net.TCPListener); ok {
			_ = tl.SetDeadline(time.Now().Add(10 * time.Second))
		}
		c, err := ln.Accept()
		if err == nil {
			_ = c.Close()
		}
		got <- err == nil
	}()
	return got
}

// dialAccepted dials port and fails the test unless ln accepts the call.
func dialAccepted(t *testing.T, port uint16, ln net.Listener, what string) {
	t.Helper()
	got := acceptedOn(ln)
	c, err := dialPort(port)
	if err != nil {
		t.Fatalf("%s: dial: %v", what, err)
	}
	defer func() { _ = c.Close() }()
	if !<-got {
		t.Fatalf("%s did not get the call", what)
	}
}

// A port the agent yields (its forwarder found another listener, not
// keploy's, on it) is that listener's: the lookup leaves its calls to the
// kernel. A forwarder registered for the port later takes the yield back,
// so once that forwarder goes the park holds the port again. A stopped park
// (its accept loop could not go on) is out of the lookup and closed: a call
// to a moved port no forwarder takes is then refused, as without the hold.
func TestAYieldedPortIsItsListenersAndAStoppedParkHoldsNothing(t *testing.T) {
	h := ingressHoldAgent(t)
	orig := sharedPort(t)
	movedAndNoted(t, h, orig, true)
	other := listenShared(t, "tcp4", "127.0.0.1", orig)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.startIngressHold(ctx, holdCgroup(t))
	armPark(t, h) // as the ingress manager does as its accept loop starts
	if !h.IngressHeld() {
		t.Fatal("the hold did not start on this kernel")
	}
	park := h.IngressParkListener()
	dialAccepted(t, orig, park, "the park, before the agent yields the port,")

	h.YieldIngressPort(orig)
	dialAccepted(t, orig, other, "the listener that held the port")
	if n := h.IngressLookupCounts()["yielded_to_another_listener"]; n != 1 {
		t.Fatalf("yielded %d, want 1: %v", n, h.IngressLookupCounts())
	}
	_ = other.Close()

	fwd := listenShared(t, "tcp4", "0.0.0.0", orig)
	h.RegisterIngressForwarder(orig, fwd)
	dialAccepted(t, orig, fwd, "the forwarder registered after the yield")
	if n := h.IngressLookupCounts()["to_forwarder"]; n != 1 {
		t.Fatalf("to the forwarder %d, want 1 (the registration takes the yield back): %v", n, h.IngressLookupCounts())
	}
	_ = fwd.Close()
	dialAccepted(t, orig, park, "the park, once the forwarder that took the yield back went,")

	h.StopIngressPark()
	refusedPort(t, orig, "a moved port once the park stopped")
	if n := h.IngressLookupCounts()["no_park"]; n != 1 {
		t.Fatalf("no park %d, want 1: %v", n, h.IngressLookupCounts())
	}
	if tl, ok := park.(*net.TCPListener); ok {
		_ = tl.SetDeadline(time.Now().Add(10 * time.Second)) // an open park fails the test, not the run
	}
	if c, err := park.Accept(); err == nil {
		_ = c.Close()
		t.Fatal("the stopped park still accepts")
	} else if !errors.Is(err, net.ErrClosed) {
		t.Fatalf("the stopped park's Accept: %v, want it closed", err)
	}
}

// The hold closes while the ingress manager still calls it, as at the end of
// a recording, when StopAll unregisters the forwarders as the hold's context
// ends: every call either runs before the close, on maps still open, or
// finds no hold. Under the race detector (the root job builds these rows
// with -race) a call that used a map after letting go of the hold's lock is
// a race with the close. Each accessor loops in a goroutine of its own, so
// each is the last call a goroutine makes before the close, whichever runs
// then. Once closed, the calls answer as with no hold.
func TestTheHoldClosesOnlyBetweenItsCalls(t *testing.T) {
	h := ingressHoldAgent(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.startIngressHold(ctx, holdCgroup(t))
	armPark(t, h) // as the ingress manager does as its accept loop starts
	if !h.IngressHeld() {
		t.Fatal("the hold did not start")
	}
	orig := heldPort(t)
	movedAndNoted(t, h, orig, true)
	var lc net.ListenConfig
	lc.SetMultipathTCP(false)
	fwd, err := lc.Listen(context.Background(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fwd.Close() })

	calls := []func(){
		func() { h.RegisterIngressForwarder(orig, fwd) },
		func() { h.MovedPort(orig) },
		func() { _, _ = h.AppIPv6Binds(orig) },
		func() { h.UnregisterIngressForwarder(orig) },
		func() { h.YieldIngressPort(orig) },
		func() { h.IngressLookupCounts() },
		func() { h.StopIngressPark() },
	}
	callers := len(calls)
	stop := make(chan struct{})
	started := make(chan struct{}, callers)
	done := make(chan struct{}, callers)
	for _, call := range calls {
		go func() {
			defer func() { done <- struct{}{} }()
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				call()
				if n == 50 {
					started <- struct{}{}
				}
			}
		}()
	}
	for i := 0; i < callers; i++ {
		<-started
	}
	h.closeIngressHold()
	close(stop)
	for i := 0; i < callers; i++ {
		<-done
	}
	if h.IngressHeld() || h.IngressParkListener() != nil || h.IngressLookupCounts() != nil {
		t.Fatal("a closed hold still answers as held")
	}
	if _, ok := h.MovedPort(orig); ok {
		t.Fatal("a closed hold still reads the moved port")
	}
	if a, err := h.AppIPv6Binds(orig); a != nil || err != nil {
		t.Fatalf("a closed hold still reads the app's binds: %v, %v", a, err)
	}
}

// The hold reads which IPv6 addresses the app's sockets on a port take
// calls on from the bind hooks' notes, as the lookup matches them: an IPv6
// socket on ::1 takes ::1; one on :: takes ::, with IPV6_V6ONLY or without;
// an IPv4 socket, or an IPv6 one on a v4-mapped address (::ffff:127.0.0.1,
// how Java binds 127.0.0.1), takes no IPv6. A note no socket holds now, or
// another port's, takes nothing.
func TestTheHoldReadsTheIPv6AddressesTheAppsBindsTake(t *testing.T) {
	h := ingressHoldAgent(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.startIngressHold(ctx, holdCgroup(t))
	armPark(t, h) // as the ingress manager does as its accept loop starts
	if !h.IngressHeld() {
		t.Fatal("the hold did not start")
	}
	loop6 := netip.IPv6Loopback().As16()
	loop4 := [16]byte{127, 0, 0, 1}
	note := func(orig uint16, kind uint16, addr [16]byte, n uint32) {
		t.Helper()
		if err := h.objects.AppPortBinds.Update(appBindKey{Port: orig, Kind: kind, Addr: addr}, appBindCount{N: n}, ebpf.UpdateAny); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name  string
		kind  uint16
		addr  [16]byte
		wantA []netip.Addr
	}{
		{"an IPv4 socket on 0.0.0.0", appBindV4, [16]byte{}, nil},
		{"an IPv6 socket on ::ffff:127.0.0.1", appBindV4, loop4, nil},
		{"an IPv6 socket on :: without IPV6_V6ONLY", appBindV6Dual, [16]byte{}, []netip.Addr{netip.IPv6Unspecified()}},
		{"an IPv6 socket on :: with IPV6_V6ONLY", appBindV6, [16]byte{}, []netip.Addr{netip.IPv6Unspecified()}},
		{"an IPv6 socket on ::1", appBindV6, loop6, []netip.Addr{netip.IPv6Loopback()}},
	} {
		// Held by the parent: the notes stay in the map after a row
		// ends, so each row takes a port no other row is given.
		orig := heldPort(t)
		t.Run(c.name, func(t *testing.T) {
			note(orig, c.kind, c.addr, 1)
			note(orig, appBindV6, [16]byte{0xfd, 15: 5}, 0) // a socket on [fd00::5] that went
			note(orig+1, appBindV6, [16]byte{0xfd, 15: 6}, 1)
			got, err := h.AppIPv6Binds(orig)
			if err != nil || !slices.Equal(got, c.wantA) {
				t.Fatalf("the IPv6 addresses taken on port %d: %v, %v; want %v", orig, got, err, c.wantA)
			}
		})
	}
	// Several of the app's sockets live on one port (one on ::1 and a
	// dual-stack one on ::, beside an IPv4 one): every note is read, so the
	// forwarder checks each address they take.
	orig := heldPort(t)
	t.Run("an IPv6 socket on ::1, one on :: without IPV6_V6ONLY and an IPv4 one", func(t *testing.T) {
		note(orig, appBindV6, loop6, 1)
		note(orig, appBindV6Dual, [16]byte{}, 2)
		note(orig, appBindV4, [16]byte{}, 1)
		got, err := h.AppIPv6Binds(orig)
		slices.SortFunc(got, netip.Addr.Compare)
		want := []netip.Addr{netip.IPv6Unspecified(), netip.IPv6Loopback()}
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("the IPv6 addresses taken on port %d: %v, %v; want %v", orig, got, err, want)
		}
	})
}

// The notes Go writes and reads (appBind*) are the ones the C lookup matches
// (APP_BIND_*, ingress_bound_here): a held port's call is parked only where
// a noted socket of the app's would have taken it. A socket on :: without
// IPV6_V6ONLY takes both families; one on :: with it, all of IPv6 only; one
// on ::1, ::1 only; an IPv4 one, no IPv6. Each note here is written with
// Go's constant, so a Go constant that is not C's parks nothing, and a
// dual-stack app beside a listener on [::1]:P would get no IPv6 check.
func TestTheLookupParksWhereTheGoNotesSayTheAppsSocketsTakeCalls(t *testing.T) {
	h := ingressHoldAgent(t)
	if ln, err := net.Listen("tcp6", "[::1]:0"); err != nil {
		t.Skipf("no IPv6 loopback here: %v", err)
	} else {
		_ = ln.Close()
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.startIngressHold(ctx, holdCgroup(t))
	armPark(t, h) // as the ingress manager does as its accept loop starts
	if !h.IngressHeld() {
		t.Fatal("the hold did not start")
	}
	park := h.IngressParkListener()
	accepted := make(chan net.Conn, 8)
	go func() {
		for {
			c, err := park.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()
	for _, c := range []struct {
		name   string
		kind   uint16
		addr   [16]byte
		v4, v6 bool // whether a call to 127.0.0.1:P, and one to [::1]:P, is parked
	}{
		{"an IPv6 socket on :: without IPV6_V6ONLY", appBindV6Dual, [16]byte{}, true, true},
		{"an IPv6 socket on :: with IPV6_V6ONLY", appBindV6, [16]byte{}, false, true},
		{"an IPv6 socket on ::1", appBindV6, netip.IPv6Loopback().As16(), false, true},
		{"an IPv4 socket on 127.0.0.1", appBindV4, [16]byte{127, 0, 0, 1}, true, false},
	} {
		// Held by the parent, as above: each row's port is its own.
		orig := heldPort(t)
		t.Run(c.name, func(t *testing.T) {
			movedAndNoted(t, h, orig, false)
			if err := h.objects.AppPortBinds.Update(appBindKey{Port: orig, Kind: c.kind, Addr: c.addr}, appBindCount{N: 1}, ebpf.UpdateAny); err != nil {
				t.Fatal(err)
			}
			for _, d := range []struct {
				network, host string
				parked        bool
			}{{"tcp4", "127.0.0.1", c.v4}, {"tcp6", "::1", c.v6}} {
				addr := net.JoinHostPort(d.host, strconv.Itoa(int(orig)))
				before := h.IngressLookupCounts()["parked"]
				conn, err := net.DialTimeout(d.network, addr, 10*time.Second)
				if !d.parked {
					if err == nil {
						_ = conn.Close()
						t.Fatalf("a call to %s was answered; want it refused, as no noted socket takes it", addr)
					}
					if !errors.Is(err, syscall.ECONNREFUSED) {
						t.Fatalf("a call to %s: %v, want refused", addr, err)
					}
					if n := h.IngressLookupCounts()["parked"]; n != before {
						t.Fatalf("a call to %s: parked went from %d to %d, want it unmoved", addr, before, n)
					}
					continue
				}
				if err != nil {
					t.Fatalf("a call to %s: %v, want the park to take it", addr, err)
				}
				select {
				case p := <-accepted:
					if got := p.LocalAddr().(*net.TCPAddr).Port; got != int(orig) {
						t.Fatalf("a call to %s: the parked connection's local port is %d, want %d", addr, got, orig)
					}
					_ = p.Close()
				case <-time.After(10 * time.Second):
					t.Fatalf("a call to %s: the park did not accept it", addr)
				}
				_ = conn.Close()
				if n := h.IngressLookupCounts()["parked"]; n <= before {
					t.Fatalf("a call to %s: parked went from %d to %d, want it moved", addr, before, n)
				}
			}
		})
	}
}

// startIngressHold forwards reserved ports through loadIngressHold into
// openIngressPark so the park listener never claims a reserved agent port on
// a real kernel, releases any colliding socket before returning, and fails
// closed if no non-reserved port can be bound.
func TestStartIngressHoldAvoidsReservedPort(t *testing.T) {
	pickFreePort := func(t *testing.T) uint16 {
		t.Helper()
		probe, err := plaintcp.Listen(context.Background(), "tcp", "[::]:0")
		if err != nil {
			t.Fatalf("pick free port: %v", err)
		}
		port := ingressParkListenerPort(probe)
		_ = probe.Close()
		if port == 0 {
			t.Fatalf("probe bound port 0 (%v)", probe.Addr())
		}
		return port
	}

	t.Run("skips reserved port end-to-end through startIngressHold", func(t *testing.T) {
		h := ingressHoldAgent(t)
		reserved := pickFreePort(t)
		reservedAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(reserved)))

		origListen := ingressParkListen
		t.Cleanup(func() { ingressParkListen = origListen })

		calls := 0
		ingressParkListen = func(ctx context.Context, network, address string) (net.Listener, error) {
			calls++
			if calls == 1 {
				return origListen(ctx, network, reservedAddr)
			}
			return origListen(ctx, network, address)
		}

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(func() {
			cancel()
			h.closeIngressHold()
		})
		h.startIngressHold(ctx, holdCgroup(t), reserved)
		if !h.IngressHeld() {
			t.Fatal("the hold did not start after retrying past the reserved port")
		}
		if calls < 2 {
			t.Fatalf("ingressParkListen calls = %d, want >= 2", calls)
		}
		park := h.IngressParkListener()
		parkPort := ingressParkListenerPort(park)
		if parkPort == 0 || parkPort == reserved {
			t.Fatalf("park bound port %d, want non-zero port != reserved %d", parkPort, reserved)
		}
		armPark(t, h)

		// The colliding listener on reserved must have been closed before
		// startIngressHold returned so the agent's own listener can bind it.
		rebind, err := plaintcp.Listen(context.Background(), "tcp", reservedAddr)
		if err != nil {
			t.Fatalf("reserved port %d remained occupied after startIngressHold: %v", reserved, err)
		}
		_ = rebind.Close()
	})

	t.Run("fails closed and releases reserved port on exhaustion", func(t *testing.T) {
		h := ingressHoldAgent(t)
		core, logs := observer.New(zapcore.WarnLevel)
		h.logger = zap.New(core)
		reserved := pickFreePort(t)
		reservedAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(reserved)))

		origListen := ingressParkListen
		t.Cleanup(func() { ingressParkListen = origListen })

		calls := 0
		ingressParkListen = func(ctx context.Context, network, address string) (net.Listener, error) {
			calls++
			if calls == 1 {
				return origListen(ctx, network, reservedAddr)
			}
			return nil, syscall.EADDRINUSE
		}

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		h.startIngressHold(ctx, holdCgroup(t), reserved)
		if h.IngressHeld() || h.IngressParkListener() != nil {
			t.Fatalf("hold started despite failing to avoid reserved port %d", reserved)
		}
		if calls != 2 {
			t.Fatalf("ingressParkListen calls = %d, want 2", calls)
		}
		rebind, err := plaintcp.Listen(context.Background(), "tcp", reservedAddr)
		if err != nil {
			t.Fatalf("reserved port %d remained occupied after exhausted startIngressHold: %v", reserved, err)
		}
		_ = rebind.Close()

		warns := logs.FilterMessageSnippet("keploy cannot hold the application's port from its bind").All()
		if len(warns) != 1 {
			t.Fatalf("warn count = %d, want 1: %v", len(warns), logs.All())
		}
		errField, _ := warns[0].ContextMap()["error"].(string)
		if !strings.Contains(errField, "could not avoid reserved ports") {
			t.Fatalf("warn error = %q, want mention of could not avoid reserved ports", errField)
		}
	})
}
