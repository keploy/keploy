package proxy

import (
	"context"

	"go.keploy.io/server/v3/pkg/agent/proxy/util"
)

// SetRelocatedPort lets the proxy resolve the application's calls to a port
// keploy's ingress holds in the same network namespace (a same-pod sidecar's
// TLS port, or the application's own port) to the port that listener was moved
// to. Without it such a call reaches keploy's ingress forwarder as if it were
// incoming traffic to the application.
//
// f is the ingress manager's RelocatedPort: the port a listener the
// application bound was moved to while keploy serves the original, and
// whether one was.
func (p *Proxy) SetRelocatedPort(f func(uint16) (uint16, bool)) {
	p.relocatedPort = f
}

// withRelocatedPorts is ctx carrying where the application's bound ports were
// moved (util.WithRelocatedPorts), so the dials made for it on this connection
// reach the real listeners; or ctx itself, without a resolver, when nothing
// moves ports (a run without the ingress hold).
func (p *Proxy) withRelocatedPorts(ctx context.Context) context.Context {
	if p.relocatedPort == nil {
		return ctx
	}
	return util.WithRelocatedPorts(ctx, p.relocatedPort)
}
