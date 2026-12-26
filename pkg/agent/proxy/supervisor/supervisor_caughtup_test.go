package supervisor

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/utils/stall"
	"go.uber.org/zap/zaptest"
)

// TestSupervisor_CaughtUpIdleNotRetired verifies that:
//  1. When pending is true but CaughtUp() returns true, the watchdog never
//     retires the parser across >3 HangBudgets of runnable time.
//  2. CaughtUp() refreshes lastProgress on every look: when CaughtUp() flips
//     from true to false WITHOUT MarkPendingWork or BumpActivity running first
//     (modeling the window between tee.push and OnClientChunkTeed in relay.go),
//     the watchdog does NOT fire immediately; it gives the parser a fresh
//     HangBudget before retiring a real stall.
func TestSupervisor_CaughtUpIdleNotRetired(t *testing.T) {
	const budget = 40 * time.Millisecond
	const tick = budget / 4
	clk := &stall.ManualClock{}
	var caughtUp atomic.Bool
	caughtUp.Store(true)

	s := New(Config{
		Logger:     zaptest.NewLogger(t),
		HangBudget: budget,
		Clock:      clk,
		CaughtUp:   caughtUp.Load,
	})
	defer s.Close()

	s.MarkPendingWork()

	// Advance 4 full HangBudgets while caughtUp is true: must never fire.
	for i := 0; i < 16; i++ {
		waitPending(t, clk)
		clk.Advance(tick)
	}
	waitPending(t, clk)
	select {
	case <-s.hungCh:
		t.Fatal("caught-up idle supervisor was falsely declared hung")
	default:
	}

	// Simulate a new chunk arriving after the rest, observed between tee.push
	// and OnClientChunkTeed: caughtUp flips false with NO MarkPendingWork call.
	// Because hangExceeded refreshed lastProgress while caught up, advancing
	// less than HangBudget must NOT fire immediately.
	caughtUp.Store(false)
	for i := 0; i < 2; i++ {
		waitPending(t, clk)
		clk.Advance(tick)
	}
	waitPending(t, clk)
	select {
	case <-s.hungCh:
		t.Fatal("watchdog fired immediately after CaughtUp flipped false before HangBudget elapsed")
	default:
	}

	// Now let more than a full HangBudget pass with caughtUp=false: a real
	// stall after waking up must still be retired.
	clk.Advance(budget + time.Millisecond)
	select {
	case <-s.hungCh:
	case <-time.After(time.Minute):
		t.Fatal("watchdog did not retire supervisor after real stall following rest")
	}
}

// TestSupervisor_CaughtUpReleasesProcessClock verifies that armed() releases
// the 100 Hz process-clock sampler when pending is stuck true while CaughtUp()
// is true, and re-acquires it when CaughtUp() flips back to false.
// Not parallel: it swaps holdProcessClock, which only New reads.
func TestSupervisor_CaughtUpReleasesProcessClock(t *testing.T) {
	var holds, releases atomic.Int32
	saved := holdProcessClock
	holdProcessClock = func() func() {
		holds.Add(1)
		return func() { releases.Add(1) }
	}
	t.Cleanup(func() { holdProcessClock = saved })

	var caughtUp atomic.Bool
	const budget = 20 * time.Millisecond // tick = 5ms
	s := New(Config{
		Logger:     zaptest.NewLogger(t),
		HangBudget: budget,
		CaughtUp:   caughtUp.Load,
	})
	defer s.Close()

	waitFor := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(time.Minute)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
			time.Sleep(time.Millisecond)
		}
	}

	// Pending with unread work (caughtUp=false): must hold the process clock.
	s.MarkPendingWork()
	waitFor("did not hold process clock while pending and not caught up", func() bool {
		return holds.Load() == 1
	})

	// Parser catches up (still pending=true): armed() must release the clock.
	caughtUp.Store(true)
	waitFor("did not release process clock while caught up with pending=true", func() bool {
		return releases.Load() == 1
	})

	// New unread work arrives (caughtUp=false, still pending=true): must re-hold.
	caughtUp.Store(false)
	waitFor("did not re-hold process clock when new unread work arrived", func() bool {
		return holds.Load() == 2
	})

	s.Close()
	if r := releases.Load(); r != 2 {
		t.Fatalf("Close left process clock held (%d holds, %d releases)", holds.Load(), r)
	}
}

// TestSupervisor_CaughtUpNotCalledWhenPendingIsFalse verifies the ordering
// invariant required by proxy_v2: neither armed() nor hangExceeded() invokes
// CaughtUp before pending.Load() is true.
// Not parallel: swaps holdProcessClock.
func TestSupervisor_CaughtUpNotCalledWhenPendingIsFalse(t *testing.T) {
	saved := holdProcessClock
	holdProcessClock = func() func() { return func() {} }
	t.Cleanup(func() { holdProcessClock = saved })

	var calls atomic.Int32
	s := New(Config{
		Logger:     zaptest.NewLogger(t),
		HangBudget: 20 * time.Millisecond,
		CaughtUp: func() bool {
			calls.Add(1)
			return true
		},
	})
	defer s.Close()

	time.Sleep(60 * time.Millisecond)
	if n := calls.Load(); n != 0 {
		t.Fatalf("CaughtUp called %d time(s) while pending=false, want 0", n)
	}
}

// TestSupervisor_NilCaughtUpPreservesMainBehavior verifies that a nil CaughtUp
// callback preserves the existing pending-only hang rule.
func TestSupervisor_NilCaughtUpPreservesMainBehavior(t *testing.T) {
	const budget = 40 * time.Millisecond
	clk := &stall.ManualClock{}
	s := New(Config{
		Logger:     zaptest.NewLogger(t),
		HangBudget: budget,
		Clock:      clk,
	})
	res := make(chan Result, 1)
	ready := make(chan struct{})
	go func() {
		res <- s.Run(context.Background(), func(ctx context.Context, _ *Session) error {
			s.MarkPendingWork()
			close(ready)
			<-ctx.Done()
			return ctx.Err()
		}, &Session{})
	}()
	<-ready
	waitPending(t, clk)
	clk.Advance(budget + time.Millisecond)
	select {
	case r := <-res:
		if r.Status != StatusHung || !r.FallthroughToPassthrough {
			t.Fatalf("got status=%s fallthrough=%v, want hung+fallthrough", r.Status, r.FallthroughToPassthrough)
		}
		if got := s.AbortReason(); got != "parser hung" {
			t.Fatalf("AbortReason() = %q, want %q", got, "parser hung")
		}
	case <-time.After(time.Minute):
		t.Fatal("nil-CaughtUp supervisor did not retire on hang")
	}
}
