package util

import (
	"context"
	"net"
	"strconv"
	"syscall"
	"testing"
	"time"

	"go.keploy.io/server/v3/internal/testnet"
	"go.uber.org/zap"
)

// resolverOf is a RelocatedPorts from a map, answering as the ingress does:
// a port it holds has a moved port, every other port is itself.
func resolverOf(m map[uint16]uint16) RelocatedPorts {
	return func(orig uint16) (uint16, bool) {
		if moved, ok := m[orig]; ok {
			return moved, true
		}
		return orig, true
	}
}

// A call to a loopback port keploy's ingress moved is dialled at the port the
// real listener was moved to; every other address is dialled exactly as given.
// A port number alone names no listener: the same number on another host, or
// on another loopback address, is another server.
func TestDialAddrForRewritesOnlyLoopbackOnAMovedPort(t *testing.T) {
	ctx := WithRelocatedPorts(context.Background(), resolverOf(map[uint16]uint16{8443: 38235, 8080: 8080}))
	for _, tc := range []struct{ name, in, want string }{
		{"moved port on IPv4 loopback", "127.0.0.1:8443", "127.0.0.1:38235"},
		{"moved port on IPv6 loopback", "[::1]:8443", "[::1]:38235"},
		{"localhost is this machine", "localhost:8443", "localhost:38235"},
		{"LOCALHOST is the same name", "LocalHost:8443", "LocalHost:38235"},
		{"a port that was not moved", "127.0.0.1:9000", "127.0.0.1:9000"},
		{"a moved port that stayed put", "127.0.0.1:8080", "127.0.0.1:8080"},
		{"another host's same port", "10.0.0.5:8443", "10.0.0.5:8443"},
		{"a name that is not localhost", "sidecar:8443", "sidecar:8443"},
		{"127.0.0.2 is another host", "127.0.0.2:8443", "127.0.0.2:8443"},
		{"not an address", "8443", "8443"},
		{"empty", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := dialAddrFor(ctx, tc.in); got != tc.want {
				t.Errorf("dialAddrFor(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// With no resolver attached (a run without the ingress hold), nothing is
// rewritten.
func TestDialAddrForWithoutRelocatedPortsKeepsTheAddress(t *testing.T) {
	if got := dialAddrFor(context.Background(), "127.0.0.1:8443"); got != "127.0.0.1:8443" {
		t.Errorf("dialAddrFor = %q, want the address unchanged", got)
	}
}

// A mapping that is not known yet (the ingress holds the port but its forwarder
// has not started) leaves the address alone: the dial reaches the forwarder as
// it did before, never another server.
func TestDialAddrForUnknownMappingKeepsTheAddress(t *testing.T) {
	ctx := WithRelocatedPorts(context.Background(), func(uint16) (uint16, bool) { return 0, false })
	if got := dialAddrFor(ctx, "127.0.0.1:8443"); got != "127.0.0.1:8443" {
		t.Errorf("dialAddrFor = %q, want the address unchanged", got)
	}
	ctx = WithRelocatedPorts(context.Background(), func(uint16) (uint16, bool) { return 0, true })
	if got := dialAddrFor(ctx, "127.0.0.1:8443"); got != "127.0.0.1:8443" {
		t.Errorf("a zero moved port: dialAddrFor = %q, want the address unchanged", got)
	}
}

// The rewrite happens at dial time, and the family fallback then tries the
// other family at the MOVED port: falling back to the original port would
// reach keploy's ingress forwarder, the very listener this avoids.
func TestDialDestinationDialsTheMovedPortAndItsCounterpart(t *testing.T) {
	ctx := WithRelocatedPorts(context.Background(), resolverOf(map[uint16]uint16{8443: 38235}))
	var attempts []string
	_, err := DialDestinationWith(ctx, zap.NewNop(), DialTarget{Addr: "127.0.0.1:8443"},
		func(_ context.Context, addr string) (net.Conn, error) {
			attempts = append(attempts, addr)
			return nil, syscall.ECONNREFUSED
		})
	if err == nil {
		t.Fatal("expected failure: every dial is refused")
	}
	want := []string{"127.0.0.1:38235", "[::1]:38235"}
	if len(attempts) != len(want) {
		t.Fatalf("dialled %v, want %v", attempts, want)
	}
	for i := range want {
		if attempts[i] != want[i] {
			t.Fatalf("dialled %v, want %v", attempts, want)
		}
	}
}

// End to end over real sockets: a listener on the moved port is reached by a
// dial to the original port, which nothing serves.
func TestDialDestinationReachesTheListenerAtTheMovedPort(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen: %v", err)
	}
	defer func() { _ = ln.Close() }()
	moved := uint16(ln.Addr().(*net.TCPAddr).Port)

	origAddr := testnet.RefusedAddr(t, "tcp")
	_, origPortStr, err := net.SplitHostPort(origAddr)
	if err != nil {
		t.Fatalf("split %s: %v", origAddr, err)
	}
	orig, err := strconv.ParseUint(origPortStr, 10, 16)
	if err != nil {
		t.Fatalf("port in %s: %v", origAddr, err)
	}

	accepted := make(chan struct{})
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		close(accepted)
	}()

	ctx := WithRelocatedPorts(context.Background(), resolverOf(map[uint16]uint16{uint16(orig): moved}))
	conn, err := DialDestination(ctx, zap.NewNop(), "tcp4", DialTarget{Addr: net.JoinHostPort("127.0.0.1", origPortStr)})
	if err != nil {
		t.Fatalf("dial to the original port: %v", err)
	}
	defer func() { _ = conn.Close() }()
	select {
	case <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("the listener at the moved port was never reached")
	}
}
