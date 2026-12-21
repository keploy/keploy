package learn

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

var serveClockT0 = time.Date(2026, 11, 6, 9, 0, 0, 0, time.UTC)

func realClock(real time.Time) (time.Time, bool) { return real, true }

// CallSpanOf reads the learn tracker's span of no recording on ctx, and
// nothing without one.
func TestCallSpanOf_ReadsTheServeClockElseTheTracker(t *testing.T) {
	arrival := serveClockT0.Add(10 * time.Second)
	var noCtx context.Context
	if _, ok := CallSpanOf(noCtx, arrival); ok {
		t.Fatal("a nil ctx: a span")
	}
	if _, ok := CallSpanOf(context.Background(), arrival); ok {
		t.Fatal("no tracker on ctx: a span")
	}
	tr := NewTracker()
	tr.SetAppClock(realClock)
	tr.ServedMockAt(&models.Mock{Name: "m"}, serveClockT0.Add(8*time.Second))

	want, wok := ClockSpanOf(WithTracker(context.Background(), tr), arrival, nil)
	if !wok || !want.From.Equal(serveClockT0.Add(8*time.Second)) {
		t.Fatalf("the tracker's span from %v %v; want 8 s in", want.From, wok)
	}
	if s, ok := CallSpanOf(WithTracker(context.Background(), tr), arrival); !ok || s != want {
		t.Fatalf("the tracker on ctx: span %+v %v; want the tracker's %+v", s, ok, want)
	}
}
