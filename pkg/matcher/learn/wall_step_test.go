package learn

import (
	"testing"
	"time"
)

// The wall clock's time between two instants is held against their
// monotonic time: within wallStepTolerance (the reads of time.Now, a
// preemption between them) it is no step, beyond it either way it is one.
// Mutation: drop the backward bound, or the tolerance.
func TestWallStepOfToleratesPreemptionButNotAStepEitherWay(t *testing.T) {
	mono := 5 * time.Second
	for _, c := range []struct {
		name    string
		wall    time.Duration
		stepped bool
	}{
		{"agrees", mono, false},
		{"a preemption ahead", mono + wallStepTolerance, false},
		{"a preemption behind", mono - wallStepTolerance, false},
		{"stepped forward", mono + wallStepTolerance + time.Nanosecond, true},
		{"stepped backward", mono - wallStepTolerance - time.Nanosecond, true},
		{"stepped forward a minute", mono + time.Minute, true},
		{"stepped back before from", -time.Minute, true},
	} {
		if got := wallStepOf(c.wall, mono); got != c.stepped {
			t.Errorf("%s: wallStepOf(%v, %v) = %v; want %v", c.name, c.wall, mono, got, c.stepped)
		}
	}
}

// Instants read by time.Now carry monotonic readings, and with no step
// between them their wall and monotonic times agree: not stepped. An
// instant with no monotonic reading (one parsed, or rebuilt by time.Unix)
// tells no step, as before.
// Mutation: call every instant with no monotonic reading stepped.
func TestWallSteppedTellsAStepOnlyBetweenMonotonicInstants(t *testing.T) {
	from := time.Now()
	to := from.Add(1500 * time.Millisecond)
	if !hasMonotonicReading(from) || !hasMonotonicReading(to) {
		t.Fatal("time.Now carries no monotonic reading; the row tests nothing")
	}
	if wallStepped(from, to) {
		t.Fatal("instants read with no step between them are stepped")
	}
	if wallStepped(from.Round(0), to) || wallStepped(from, to.Round(0)) || wallStepped(from.Round(0), to.Round(0)) {
		t.Fatal("an instant with no monotonic reading tells a step")
	}
}

// liveClock.from still gives the span the clock reads between two instants
// read by time.Now, and between two with no monotonic reading, where the
// wall clock did not step: the check refuses nothing it gave before.
// Mutation: refuse every span from monotonic instants.
func TestLiveClockFromGivesTheSpanWhereTheWallClockDidNotStep(t *testing.T) {
	ahead := 3 * time.Second
	lc := liveClock{clock: func(real time.Time) (time.Time, bool) { return real.Add(ahead), true }}
	now := time.Now()
	for _, c := range []struct {
		name          string
		from, arrival time.Time
	}{
		{"monotonic", now, now.Add(250 * time.Millisecond)},
		{"wall only", time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC), time.Date(2026, 11, 27, 9, 0, 1, 0, time.UTC)},
	} {
		s, ok := lc.from(c.from, c.arrival)
		if !ok {
			t.Fatalf("%s: no span", c.name)
		}
		if !s.From.Equal(c.from.Add(ahead)) || !s.To.Equal(c.arrival.Add(ahead)) {
			t.Fatalf("%s: span = %v..%v; want %v..%v", c.name, s.From, s.To, c.from.Add(ahead), c.arrival.Add(ahead))
		}
	}
	if _, ok := lc.from(now.Add(time.Second), now); ok {
		t.Fatal("a span from after arrival")
	}
}
