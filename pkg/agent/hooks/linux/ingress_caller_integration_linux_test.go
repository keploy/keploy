//go:build linux && pidmap_integration

package linux

import (
	"context"
	"net"
	"net/netip"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/hooks/structs"
	incoming "go.keploy.io/server/v3/pkg/agent/proxy/incoming"
)

// callerConn is a call's client connection whose remote address is caller:
// the client keploy's ingress forwards the call for.
type callerConn struct {
	net.Conn
	caller net.Addr
}

func (c callerConn) RemoteAddr() net.Addr { return c.caller }

// noAddrConn is a call's client connection with no TCP address: the
// ingress has no caller to name for it.
type noAddrConn struct{ net.Conn }

func (noAddrConn) RemoteAddr() net.Addr { return &net.UnixAddr{Name: "@", Net: "unix"} }

// appSeesCallers attaches the main object's getpeername hooks to cg, as the
// agent does, with its connect hooks, which the agent attaches with them: they
// note the network namespace each of keploy's own connections is made in,
// which the getpeername hooks check (no client is registered, so they
// redirect nothing). It makes this process a member of the recorded application
// (pid_filter): in target_namespace_pids, with the agent registered in
// Docker mode and the agent's pid one no process has. The test process is
// then the app that accepts keploy's connections, and keploy too.
func appSeesCallers(t *testing.T, h *Hooks, cg string) {
	t.Helper()
	for _, p := range []struct {
		prog   *ebpf.Program
		attach ebpf.AttachType
	}{
		{h.objects.K_getpeername4, ebpf.AttachCgroupInet4GetPeername},
		{h.objects.K_getpeername6, ebpf.AttachCgroupInet6GetPeername},
		{h.objects.K_connect4, ebpf.AttachCGroupInet4Connect},
		{h.objects.K_connect6, ebpf.AttachCGroupInet6Connect},
	} {
		l, err := link.AttachCgroup(link.CgroupOptions{Path: cg, Attach: p.attach, Program: p.prog})
		if err != nil {
			t.Fatalf("attach %v: %v", p.attach, err)
		}
		t.Cleanup(func() { _ = l.Close() })
	}
	if err := h.objects.KeployAgentRegistrationMap.Update(uint32(0), structs.AgentInfo{IsDocker: 1}, ebpf.UpdateAny); err != nil {
		t.Fatal(err)
	}
	if err := h.objects.KeployAgentKernelPidMap.Update(uint32(0), uint32(0x7ffffff0), ebpf.UpdateAny); err != nil {
		t.Fatal(err)
	}
	if err := h.objects.TargetNamespacePids.Update(uint32(os.Getpid()), uint8(1), ebpf.UpdateAny); err != nil {
		t.Fatal(err)
	}
}

// peerOf is what getpeername(2) on c's socket names.
func peerOf(t *testing.T, c net.Conn) netip.AddrPort {
	t.Helper()
	rc, err := c.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var sa unix.Sockaddr
	var gerr error
	if err := rc.Control(func(fd uintptr) { sa, gerr = unix.Getpeername(int(fd)) }); err != nil {
		t.Fatal(err)
	}
	if gerr != nil {
		t.Fatal(gerr)
	}
	switch a := sa.(type) {
	case *unix.SockaddrInet4:
		return netip.AddrPortFrom(netip.AddrFrom4(a.Addr), uint16(a.Port))
	case *unix.SockaddrInet6:
		return netip.AddrPortFrom(netip.AddrFrom16(a.Addr), uint16(a.Port))
	}
	t.Fatalf("getpeername named %T", sa)
	return netip.AddrPort{}
}

// keploy's ingress names each forwarded call's real caller to the app
// (Hooks.NameCaller, in the Control of the dialer the ingress reaches the app
// with), against keploy's loaded objects: the app's accept() and
// getpeername() name the call's client, as they would without keploy. With
// no caller to name, or an IPv6 caller on keploy's IPv4 connection, which an
// IPv4 socket cannot name, the app sees keploy's own address, as before.
func TestTheAppSeesTheCallerKeploysIngressNames(t *testing.T) {
	cg := holdCgroup(t)
	joinCgroup(t, cg)
	h := ingressHoldAgent(t)
	startSteeringAgent(t, h, cg)
	appSeesCallers(t, h, cg)
	checkAppSeesCallers(t, h)
}

// The ingress hold is best effort: keploy records on without it where it
// does not load (a kernel without BPF sockmaps). The main object alone
// shows the app its callers then, through its own ingress_own_socks and
// ingress_callers, as the agent's load leaves it: sockops and the release
// hook attached with the connect and getpeername hooks, ingress captured
// (callerHooks), and no hold. With the hooks unloaded, no caller is named.
func TestTheAppSeesTheCallerKeploysIngressNamesWithoutTheHold(t *testing.T) {
	cg := holdCgroup(t)
	joinCgroup(t, cg)
	h := ingressHoldAgent(t)
	attachOwnConnections(t, h, cg)
	appSeesCallers(t, h, cg)
	if h.NamesCallers() {
		t.Fatal("NamesCallers before the hooks are on: no caller can be shown yet")
	}
	h.callerHooks.Store(true) // as load stores it where ingress is captured
	if h.IngressHeld() {
		t.Fatal("the hold is up; this test is for keploy without it")
	}
	checkAppSeesCallers(t, h)
	h.callerHooks.Store(false) // as unLoad does
	if h.NamesCallers() || h.IngressCallerCounts() != nil {
		t.Fatal("callers are still named with the hooks unloaded")
	}
}

// checkAppSeesCallers forwards calls through keploy's ingress to an app in
// this process, as the rows say, and checks what the app's accept() and
// getpeername() name.
func checkAppSeesCallers(t *testing.T, h *Hooks) {
	t.Helper()
	pm := incoming.New(zap.NewNop(), h, &config.Config{})

	for _, r := range []struct {
		name    string
		network string // the app's listener, on the loopback of its family
		caller  string // the call's client; "" for one with no TCP address
		shown   bool   // the app is shown caller; else keploy's address
		counted string // the IngressCallerCounts slot the app's accept() and getpeername() count in
		dual    bool   // the app listens on [::], and keploy forwards to 127.0.0.1 (the moved-bind forwarder's and the park's target for it)
	}{
		{"IPv4 caller", "tcp4", "10.244.0.68:38068", true, "named", false},
		{"IPv6 caller, IPv6 app", "tcp6", "[2001:db8::7]:4242", true, "named", false},
		{"IPv4 caller, IPv6 app", "tcp6", "10.244.0.68:38068", true, "named", false},
		{"no caller", "tcp4", "", false, "no_caller_written", false},
		// keploy writes no IPv6 caller for a tcp4 dial (NameCaller), so the
		// kernel finds no entry: the app at 127.0.0.1 alone does not take
		// [::1], so keploy dials 127.0.0.1.
		{"IPv6 caller, IPv4 app", "tcp4", "[2001:db8::7]:4242", false, "no_caller_written", false},
		// keploy dials [::1] for an IPv6 caller sent to 127.0.0.1, which the
		// app's [::] socket takes too, so the app is shown the caller.
		{"IPv6 caller, dual-stack app at 127.0.0.1", "tcp6", "[2001:db8::7]:4242", true, "named", true},
		{"IPv4 caller, dual-stack app at 127.0.0.1", "tcp6", "10.244.0.68:38068", true, "named", true},
	} {
		t.Run(r.name, func(t *testing.T) {
			host, dialHost := "127.0.0.1", "127.0.0.1"
			if r.network == "tcp6" {
				host, dialHost = "::1", "::1"
			}
			if r.dual {
				host, dialHost = "::", "127.0.0.1"
			}
			var port uint16
			var app net.Listener
			if r.dual {
				// A dual-stack socket ("tcp" on the unspecified address; Go's
				// "tcp6" sets IPV6_V6ONLY), on a port of its own: sharedPort's
				// hold binds 0.0.0.0 too, which refuses 127.0.0.1, and keploy
				// would find the app at [::1] by that refusal.
				ln, err := net.Listen("tcp", ":0")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = ln.Close() })
				app, port = ln, uint16(ln.Addr().(*net.TCPAddr).Port)
			} else {
				port = sharedPort(t)
				app = listenShared(t, r.network, host, port)
			}

			// The call's client connection: a real one, whose remote
			// address the ingress reads as the caller.
			cl, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cl.Close() }()
			far, err := net.Dial("tcp4", cl.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = far.Close() }()
			near, err := cl.Accept()
			if err != nil {
				t.Fatal(err)
			}
			var client net.Conn = noAddrConn{near}
			var want netip.AddrPort
			if r.caller != "" {
				want = netip.MustParseAddrPort(r.caller)
				client = callerConn{Conn: near, caller: net.TCPAddrFromAddrPort(want)}
			}

			ctx, cancel := context.WithCancel(context.Background())
			served := make(chan struct{})
			go func() {
				defer close(served)
				pm.ServeLive(ctx, client, net.JoinHostPort(dialHost, strconv.Itoa(int(port))), port)
			}()
			defer func() {
				cancel()
				_ = near.Close()
				<-served
			}()
			before := h.IngressCallerCounts()
			if before == nil {
				t.Fatal("IngressCallerCounts is nil while callers are named: the main object's ingress_caller_stats is not read")
			}
			_ = app.(*net.TCPListener).SetDeadline(time.Now().Add(10 * time.Second))
			a, err := app.Accept()
			if err != nil {
				t.Fatalf("the app accepted nothing: %v", err)
			}
			defer func() { _ = a.Close() }()
			accepted := a.RemoteAddr().(*net.TCPAddr).AddrPort()
			peer := peerOf(t, a)
			if accepted != peer {
				t.Fatalf("the app's accept() named %v and getpeername() %v, want the same", accepted, peer)
			}
			after := h.IngressCallerCounts()
			for name := range after {
				want := uint64(0)
				if name == r.counted {
					want = 2 // accept() and getpeername()
				}
				if got := after[name] - before[name]; got != want {
					t.Fatalf("IngressCallerCounts[%s] went up by %d, want %d: before %v, after %v", name, got, want, before, after)
				}
			}
			if r.shown {
				if peer.Addr().Unmap() != want.Addr().Unmap() || peer.Port() != want.Port() {
					t.Fatalf("the app sees %v as the caller, want the call's client %v", peer, want)
				}
				return
			}
			if !peer.Addr().Unmap().IsLoopback() || r.caller != "" && peer.Port() == want.Port() {
				t.Fatalf("the app sees %v as the caller, want keploy's own loopback address", peer)
			}
		})
	}
}
