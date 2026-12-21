package learn

import (
	"context"
	"time"
)

// CallSpanOf is the span on the application's clock of a call that reached
// keploy at arrival, for the check that a call no recording answered is one
// more run of the set's background work, and for nothing else: the learn
// tracker's span on ctx, of no recording (ClockSpanOf). false where no
// tracker tells one.
func CallSpanOf(ctx context.Context, arrival time.Time) (Span, bool) {
	if ctx == nil {
		return Span{}, false
	}
	return ClockSpanOf(ctx, arrival, nil)
}

// CallSpansOf is the spans on the application's clock of a background
// call that reached keploy at arrival, for the same check alone: its read
// of the clock holds in one of them (EpochOffset.HoldsIn). Each is bounded
// by the running set's begin, never by a serve: keploy cannot tell which
// call a background poller's read of the clock is ordered after, and a
// serve made between the read and the arrival would start a span after the
// read (Tracker.BackgroundSpans). Where the clock moved after the set's
// begin, they hold what it showed from there to the move that began the run
// to arrival, one span per offset in force, so a value a move jumped over
// holds in none. false where no tracker tells one.
func CallSpansOf(ctx context.Context, arrival time.Time) ([]Span, bool) {
	if ctx == nil {
		return nil, false
	}
	return ClockSpansOf(ctx, arrival)
}
