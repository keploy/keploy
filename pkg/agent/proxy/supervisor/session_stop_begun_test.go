package supervisor

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSessionSetStopBegunAt(t *testing.T) {
	base := time.Date(2026, 12, 10, 12, 30, 0, 0, time.UTC)

	var nilSess *Session
	nilSess.SetStopBegunAt(func() time.Time { return base })
	if at, ok := nilSess.StopBegunInstant(); ok || !at.IsZero() {
		t.Fatalf("nil Session.StopBegunInstant() = (%v, %v), want (zero, false)", at, ok)
	}

	s := &Session{}
	s.SetStopBegunAt(nil)
	if s.stops.Load() != nil {
		t.Fatal("SetStopBegunAt(nil) allocated sessionStops; want zero allocation")
	}
	if at, ok := s.StopBegunInstant(); ok || !at.IsZero() {
		t.Fatalf("unset StopBegunInstant() = (%v, %v), want (zero, false)", at, ok)
	}

	// Callback must be read lazily on StopBegunInstant, not evaluated eagerly
	// at SetStopBegunAt install time.
	var lazyNs atomic.Int64
	s.SetStopBegunAt(func() time.Time {
		if ns := lazyNs.Load(); ns != 0 {
			return time.Unix(0, ns).UTC()
		}
		return time.Time{}
	})
	if at, ok := s.StopBegunInstant(); ok || !at.IsZero() {
		t.Fatalf("zero lazy fn StopBegunInstant() = (%v, %v), want (zero, false)", at, ok)
	}
	want := base.Add(7 * time.Second)
	lazyNs.Store(want.UnixNano())
	if at, ok := s.StopBegunInstant(); !ok || !at.Equal(want) {
		t.Fatalf("flipped lazy fn StopBegunInstant() = (%v, %v), want (%v, true)", at, ok, want)
	}

	s.SetStopBegunAt(nil)
	if at, ok := s.StopBegunInstant(); ok || !at.IsZero() {
		t.Fatalf("cleared StopBegunInstant() = (%v, %v), want (zero, false)", at, ok)
	}

	// Concurrent SetStopBegunAt and StopBegunInstant must be race-free.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 200 {
			if i%3 == 0 {
				s.SetStopBegunAt(nil)
			} else {
				ts := base.Add(time.Duration(i) * time.Millisecond)
				s.SetStopBegunAt(func() time.Time { return ts })
			}
		}
	}()
	go func() {
		defer wg.Done()
		for range 200 {
			_, _ = s.StopBegunInstant()
		}
	}()
	wg.Wait()
}
