package agent

import (
	"context"
	"testing"
)

func TestFinalCaptureLossReadContext(t *testing.T) {
	type otherKey struct{}

	var nilCtx context.Context
	if IsFinalCaptureLossRead(nilCtx) {
		t.Fatal("nil context must not report final capture-loss read")
	}
	if IsFinalCaptureLossRead(context.Background()) {
		t.Fatal("plain context must not report final capture-loss read")
	}

	marked := WithFinalCaptureLossRead(context.Background())
	if !IsFinalCaptureLossRead(marked) {
		t.Fatal("marked context must report final capture-loss read")
	}
	if !IsFinalCaptureLossRead(context.WithValue(marked, otherKey{}, 1)) {
		t.Fatal("derived context must preserve final capture-loss read")
	}
	if !IsFinalCaptureLossRead(WithFinalCaptureLossRead(nilCtx)) {
		t.Fatal("marking a nil context must return a marked context")
	}
}
