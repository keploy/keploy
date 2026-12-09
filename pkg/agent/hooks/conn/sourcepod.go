package conn

import "context"

// sourcePodCtxKey carries the source pod name through the capture context.
// Reentrancy seam: the enterprise DaemonSet agent sets it per connection
// (WithSourcePod) so Capture can stamp TestCase.SourcePod for per-pod
// attribution. OSS single-app callers never set it, so SourcePod stays empty.
type sourcePodCtxKey struct{}

// WithSourcePod returns a context carrying the source pod name. A no-op-shaped
// empty pod is allowed (stamps an empty SourcePod, same as not setting it).
func WithSourcePod(ctx context.Context, pod string) context.Context {
	return context.WithValue(ctx, sourcePodCtxKey{}, pod)
}

// SourcePodFromContext returns the source pod name carried on ctx, or "" when
// none was set.
func SourcePodFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if pod, ok := ctx.Value(sourcePodCtxKey{}).(string); ok {
		return pod
	}
	return ""
}

// clientAddrCtxKey carries the address of the client whose calls a capture
// context's connection forwards: keploy's ingress sets it per connection
// (WithClientAddr) to the caller it named to the application, and Capture
// stamps it as TestCase.ClientAddr, which replay shows the app again (pkg/replaycaller).
type clientAddrCtxKey struct{}

// WithClientAddr returns a context carrying addr as the calls' client.
func WithClientAddr(ctx context.Context, addr string) context.Context {
	return context.WithValue(ctx, clientAddrCtxKey{}, addr)
}

// ClientAddrFromContext returns the client address carried on ctx, or ""
// when none was set.
func ClientAddrFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if addr, ok := ctx.Value(clientAddrCtxKey{}).(string); ok {
		return addr
	}
	return ""
}
