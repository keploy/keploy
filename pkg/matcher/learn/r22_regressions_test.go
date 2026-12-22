package learn

import (
	"testing"
	"time"
)

func TestSpanHolds_HalfUpRoundedMillisecondClock(t *testing.T) {
	from := time.Date(2026, 12, 22, 13, 49, 15, 840_000_000, time.UTC)
	to := time.Date(2026, 12, 22, 13, 49, 15, 845_600_000, time.UTC)
	span := Span{From: from, To: to}

	// GORM's MySQL dialector calls time.Now().Round(time.Millisecond): at
	// 13:49:15.845600, Round(1ms) produces 13:49:15.846000 (+400µs > s.To).
	roundedUp := time.Date(2026, 12, 22, 13, 49, 15, 846_000_000, time.UTC)
	if !span.holds(roundedUp, time.Millisecond) {
		t.Fatalf("Span.holds rejected half-up +400us ms-rounded timestamp %v for span [%v, %v]", roundedUp, from, to)
	}

	// Strictly beyond +res/2 (+600µs > +500µs) must still be refused.
	tooFar := to.Add(600 * time.Microsecond)
	if span.holds(tooFar, time.Millisecond) {
		t.Fatalf("Span.holds accepted +600us past s.To for res=1ms")
	}

	// Coarse units (>= 1m, 24h) must NOT receive upper rounding slack.
	minuteTooFar := to.Add(10 * time.Second)
	if span.holds(minuteTooFar, time.Minute) {
		t.Fatalf("Span.holds accepted +10s past s.To for res=1m")
	}
}
