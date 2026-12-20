package util

import (
	"context"
	"net"
	"strconv"
	"strings"
)

// RelocatedPorts says where keploy's ingress moved a port the application
// bound: for orig, the port its listener was moved to, and whether that is
// known. It is the ingress manager's answer
// (IngressProxyManager.RelocatedPort) on a connection's context
// (WithRelocatedPorts).
//
// While recording, the bind hooks move the application's listening ports and
// keploy's ingress forwarder takes the original ones. In a pod every container
// shares one network namespace, so a sidecar's port is moved too, and the
// application's egress to it reaches keploy's own ingress forwarder instead of
// the sidecar: a TLS handshake there was answered as HTTP, and the call failed
// with "tls: first record does not look like a TLS handshake". Dialling the
// moved port reaches the listener the application meant.
type RelocatedPorts func(orig uint16) (moved uint16, ok bool)

// relocatedPortsKey holds a connection's RelocatedPorts.
type relocatedPortsKey struct{}

// WithRelocatedPorts attaches to ctx where the ports the application bound
// were moved, so the dials DialDestination* make for the application reach the
// moved listeners. A nil r leaves ctx as it is.
func WithRelocatedPorts(ctx context.Context, r RelocatedPorts) context.Context {
	if r == nil {
		return ctx
	}
	return context.WithValue(ctx, relocatedPortsKey{}, r)
}

// relocatedPorts reads what WithRelocatedPorts attached, or nil.
func relocatedPorts(ctx context.Context) RelocatedPorts {
	r, _ := ctx.Value(relocatedPortsKey{}).(RelocatedPorts)
	return r
}

// dialAddrFor is addr as it must be dialled on ctx's connection: when it names
// a loopback address on a port keploy's ingress moved, the same host on the
// port it moved to. Every other address is returned unchanged, and so is one
// whose mapping is not known yet: the dial then reaches the ingress forwarder
// (or the park) as it did before, never another server.
//
// Only a loopback address is rewritten. A port number alone does not name a
// listener: 127.0.0.1:8443 is the pod's own sidecar, while a remote host's 8443
// is that host's, and the ingress's move says nothing about it.
func dialAddrFor(ctx context.Context, addr string) string {
	r := relocatedPorts(ctx)
	if r == nil {
		return addr
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if !isLoopbackHost(host) {
		return addr
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		return addr
	}
	moved, ok := r(uint16(port))
	if !ok || moved == 0 || moved == uint16(port) {
		return addr
	}
	return net.JoinHostPort(host, strconv.Itoa(int(moved)))
}

// isLoopbackHost reports whether host names the loopback interface of this
// machine: one of the two loopback IP literals, or localhost. Matched on the
// exact addresses, as loopbackCounterpart is: 127.0.0.2 is a distinct host,
// and a dial to it does not reach a listener on 127.0.0.1.
func isLoopbackHost(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return ip.Equal(net.IPv4(127, 0, 0, 1)) || ip.Equal(net.IPv6loopback)
	}
	return strings.EqualFold(host, "localhost")
}
