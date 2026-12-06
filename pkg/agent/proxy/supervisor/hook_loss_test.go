package supervisor

import (
	"context"
	"sync/atomic"
	"testing"
)

func TestHookLossCountContext(t *testing.T) {
	t.Parallel()
	if got := HookLossCount(context.TODO()); got != 0 {
		t.Fatalf("HookLossCount(TODO) = %d, want 0", got)
	}
	if fn := HookLossCountFn(context.Background()); fn != nil {
		t.Fatal("HookLossCountFn(Background) != nil, want nil")
	}
	base := context.Background()
	if got := WithHookLossCount(base, nil); got != base {
		t.Fatal("WithHookLossCount(base, nil) wrapped ctx unnecessarily")
	}

	var count atomic.Uint64
	ctx := WithHookLossCount(base, count.Load)
	if got := HookLossCount(ctx); got != 0 {
		t.Fatalf("initial HookLossCount = %d, want 0", got)
	}
	count.Store(3)
	if got := HookLossCount(ctx); got != 3 {
		t.Fatalf("updated HookLossCount = %d, want 3", got)
	}

	if v, ok := HookLossBaseline(context.TODO()); ok || v != 0 {
		t.Fatalf("HookLossBaseline(TODO) = (%d, %v), want (0, false)", v, ok)
	}
	if v, ok := HookLossBaseline(ctx); ok || v != 0 {
		t.Fatalf("HookLossBaseline(without baseline) = (%d, %v), want (0, false)", v, ok)
	}
	bctx := WithHookLossBaseline(ctx, 11)
	if v, ok := HookLossBaseline(bctx); !ok || v != 11 {
		t.Fatalf("HookLossBaseline(bctx) = (%d, %v), want (11, true)", v, ok)
	}
	// Baseline 0 must still report ok=true so callers do not fall back to polling.
	zctx := WithHookLossBaseline(ctx, 0)
	if v, ok := HookLossBaseline(zctx); !ok || v != 0 {
		t.Fatalf("HookLossBaseline(zctx) = (%d, %v), want (0, true)", v, ok)
	}
}
