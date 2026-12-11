//go:build linux && pidmap_integration

package linux

import (
	"net"
	"net/netip"
	"strconv"
	"syscall"
	"testing"
	"time"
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
		own     bool // the app listens only on one of the namespace's own non-loopback addresses
	}{
		{"IPv4 caller", "tcp4", "10.244.0.68:38068", true, false},
		{"IPv6 caller, IPv6 app", "tcp6", "[2001:db8::7]:4242", true, false},
		{"IPv4 caller, IPv6 app", "tcp6", "10.244.0.68:38068", true, false},
		{"IPv6 caller, IPv4 app", "tcp4", "[2001:db8::7]:4242", false, false},
		// The replay handler dials such an app where it listens
		// (listenTargets): its connection is noted and named the same way.
		{"IPv4 caller, app on its own address", "tcp4", "10.244.0.68:38068", true, true},
	} {
		t.Run(r.name, func(t *testing.T) {
			host := "127.0.0.1"
			if r.network == "tcp6" {
				host = "::1"
			}
			if r.own {
				host = ownIPv4(t)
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

// ownIPv4 is one of the network namespace's own IPv4 addresses that is not
// the loopback; the test is skipped where there is none (a bare unshare
// --net namespace: add one, e.g. a dummy link with 10.99.0.1/32).
func ownIPv4(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Skipf("no interface addresses: %v", err)
	}
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil && p.Addr().Is4() && !p.Addr().IsLoopback() {
			return p.Addr().String()
		}
	}
	t.Skip("this network namespace has no non-loopback IPv4 address")
	return ""
}
