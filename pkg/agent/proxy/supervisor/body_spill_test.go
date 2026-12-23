package supervisor

import (
	"context"
	"testing"
)

func TestOpenBodySpillWithoutOpenerReturnsNil(t *testing.T) {
	if HasBodySpillOpener(context.Background()) {
		t.Fatal("HasBodySpillOpener(Background) = true, want false")
	}
	if HasBodySpillOpener(nil) { //nolint:staticcheck // verify nil-context safety explicitly
		t.Fatal("HasBodySpillOpener(nil) = true, want false")
	}
	if HasBodySpillOpener(WithBodySpillOpener(context.Background(), nil)) {
		t.Fatal("HasBodySpillOpener(nil opener) = true, want false")
	}
	if !HasBodySpillOpener(WithBodySpillOpener(context.Background(), func() (BodySpill, error) { return nil, nil })) {
		t.Fatal("HasBodySpillOpener(non-nil opener) = false, want true")
	}
	sp, err := OpenBodySpill(context.Background())
	if err != nil || sp != nil {
		t.Fatalf("OpenBodySpill(Background) = (%v, %v), want (nil, nil)", sp, err)
	}
	sp, err = OpenBodySpill(nil) //nolint:staticcheck // verify nil-context safety explicitly
	if err != nil || sp != nil {
		t.Fatalf("OpenBodySpill(nil) = (%v, %v), want (nil, nil)", sp, err)
	}
}

func TestInheritBodySpillOpener(t *testing.T) {
	called := 0
	opener := func() (BodySpill, error) {
		called++
		return nil, nil
	}
	sessCtx := WithBodySpillOpener(context.Background(), opener)
	merged := InheritBodySpillOpener(context.Background(), sessCtx)
	sp, err := OpenBodySpill(merged)
	if err != nil || sp != nil || called != 1 {
		t.Fatalf("OpenBodySpill(merged) = (%v, %v, called=%d), want (nil, nil, 1)", sp, err, called)
	}

	// Existing opener on ctx wins over fallback.
	primaryCalled := 0
	primary := WithBodySpillOpener(context.Background(), func() (BodySpill, error) {
		primaryCalled++
		return nil, nil
	})
	kept := InheritBodySpillOpener(primary, sessCtx)
	_, _ = OpenBodySpill(kept)
	if primaryCalled != 1 || called != 1 {
		t.Fatalf("primaryCalled=%d fallbackCalled=%d, want (1, 1)", primaryCalled, called)
	}
}
