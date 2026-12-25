package integrations

import "context"

// ProtocolEnvSwitcher adapts (ctx, mockDb) for a specific protocol when one
// keep-alive connection multiplexes two protocols (for example, SQS and plain
// HTTP on the same host). Installed by the proxy at parser dispatch time.
type ProtocolEnvSwitcher func(ctx context.Context, protocol string) (context.Context, MockMemDb)

type protocolEnvSwitcherKey struct{}

// WithProtocolEnvSwitcher attaches fn to ctx so cross-protocol keep-alive
// delegators (SQS <-> HTTP) can switch between ON-protocol exact matching and
// OFF-protocol v3.13.23 legacy mode per request on the same connection.
func WithProtocolEnvSwitcher(ctx context.Context, fn ProtocolEnvSwitcher) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, protocolEnvSwitcherKey{}, fn)
}

// SwitchProtocolEnv returns the (ctx, mockDb) configured for protocol via the
// switcher installed on ctx, or (ctx, fallback) when no switcher is installed.
func SwitchProtocolEnv(ctx context.Context, protocol string, fallback MockMemDb) (context.Context, MockMemDb) {
	if ctx == nil {
		return ctx, fallback
	}
	fn, ok := ctx.Value(protocolEnvSwitcherKey{}).(ProtocolEnvSwitcher)
	if !ok || fn == nil {
		return ctx, fallback
	}
	swCtx, swDb := fn(ctx, protocol)
	if swDb == nil {
		swDb = fallback
	}
	return swCtx, swDb
}
