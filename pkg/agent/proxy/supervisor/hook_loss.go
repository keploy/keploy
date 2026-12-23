package supervisor

import "context"

type hookLossCountKey struct{}

type hookLossBaselineKey struct{}

// WithHookLossCount attaches a monotonic counter of capture-hook calls the
// kernel may have skipped (for example, BPF fentry recursion_misses on both
// primary and backup instances) to ctx. A V2 parser's re-align path consults
// it on demand when a cut fails, so a silent kernel hook miss on a pooled
// connection resyncs at a later command instead of retiring the connection for
// good.
func WithHookLossCount(ctx context.Context, fn func() uint64) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, hookLossCountKey{}, fn)
}

// WithHookLossBaseline attaches the connection's initial capture-hook loss
// baseline (captured lock-free in capture order at connection creation, before
// the parser goroutine starts) to ctx. A V2 parser reads this baseline without
// invoking the on-demand counter on startup, avoiding per-connection BPF
// syscalls on healthy connection churn and detecting early hook misses that
// occurred before command-phase entry.
func WithHookLossBaseline(ctx context.Context, baseline uint64) context.Context {
	return context.WithValue(ctx, hookLossBaselineKey{}, baseline)
}

// HookLossBaseline returns the initial capture-hook loss baseline attached to
// ctx by WithHookLossBaseline, and whether one was explicitly set.
func HookLossBaseline(ctx context.Context) (uint64, bool) {
	if ctx == nil {
		return 0, false
	}
	v, ok := ctx.Value(hookLossBaselineKey{}).(uint64)
	return v, ok
}

// HookLossCountFn returns the capture-hook loss counter attached to ctx by
// WithHookLossCount, or nil when none is attached (proxy mode, or callers
// without kernel hook-loss accounting).
func HookLossCountFn(ctx context.Context) func() uint64 {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(hookLossCountKey{}).(func() uint64)
	return fn
}

// HookLossCount reads the capture-hook loss counter attached to ctx, or
// returns 0 when none is attached.
func HookLossCount(ctx context.Context) uint64 {
	if fn := HookLossCountFn(ctx); fn != nil {
		return fn()
	}
	return 0
}
