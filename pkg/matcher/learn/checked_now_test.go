package learn

import (
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

type rawTimeForCheckedNowTest struct {
	wall uint64
	ext  int64
	loc  *time.Location
}

const (
	checkedNowHasMono   = uint64(1) << 63
	checkedNowNsecShift = 30
	checkedNowNsecMask  = uint64(1)<<checkedNowNsecShift - 1
	checkedNowWallSkew  = 4 * time.Millisecond
)

// shiftWallForCheckedNowTest shifts t's wall clock by d while keeping its
// monotonic reading unchanged, modeling an OS preemption between time.Now's
// wall and monotonic reads or a wall-clock step.
func shiftWallForCheckedNowTest(t time.Time, d time.Duration) time.Time {
	r := (*rawTimeForCheckedNowTest)(unsafe.Pointer(&t))
	if r.wall&checkedNowHasMono == 0 {
		panic("shiftWallForCheckedNowTest: time.Time has no monotonic reading")
	}
	sec := int64(r.wall << 1 >> (checkedNowNsecShift + 1))
	nsec := int64(r.wall & checkedNowNsecMask)
	total := sec*1e9 + nsec + int64(d)
	sec, nsec = total/1e9, total%1e9
	if nsec < 0 {
		sec--
		nsec += 1e9
	}
	r.wall = checkedNowHasMono | uint64(sec)<<checkedNowNsecShift | uint64(nsec)
	return t
}

func wallSteppedForTest(a, b time.Time) bool {
	d := int64(b.Sub(a)) - (b.UnixNano() - a.UnixNano())
	return d > int64(checkedNowWallSkew) || -d > int64(checkedNowWallSkew)
}

func TestCheckedNowDiscardsPreemptedRead(t *testing.T) {
	for _, skew := range []time.Duration{
		20 * time.Millisecond,
		3 * time.Millisecond,
		1 * time.Millisecond,
	} {
		t.Run("preempted-"+skew.String(), func(t *testing.T) {
			base := CheckedNow()
			seq := []time.Time{
				shiftWallForCheckedNowTest(base.Add(skew), -skew),
				base.Add(skew + time.Millisecond),
				base.Add(skew + time.Millisecond + 10*time.Microsecond),
			}
			idx := 0
			t.Cleanup(SetNowFuncForTest(func() time.Time {
				got := seq[min(idx, len(seq)-1)]
				idx++
				return got
			}))

			got := CheckedNow()
			if idx != 3 {
				t.Fatalf("CheckedNow reads = %d, want 3 (preempted first read must be discarded)", idx)
			}
			if !got.Equal(seq[2]) {
				t.Fatalf("CheckedNow = %v, want clean read %v", got, seq[2])
			}
			if wallSteppedForTest(base, got) {
				t.Fatalf("wallStepped(base, CheckedNow()) = true, want false")
			}
		})
	}

	t.Run("8-disagreeing-pairs-fallthrough", func(t *testing.T) {
		base := CheckedNow()
		seq := make([]time.Time, 9)
		for i := range seq {
			shift := time.Duration(i*2) * time.Millisecond
			if i%2 == 1 {
				shift = -shift
			}
			seq[i] = shiftWallForCheckedNowTest(base.Add(time.Duration(i)*time.Millisecond), shift)
		}
		idx := 0
		t.Cleanup(SetNowFuncForTest(func() time.Time {
			got := seq[min(idx, len(seq)-1)]
			idx++
			return got
		}))

		got := CheckedNow()
		if idx != 9 {
			t.Fatalf("CheckedNow reads = %d, want exactly 9", idx)
		}
		if !got.Equal(seq[8]) {
			t.Fatalf("CheckedNow = %v, want 9th read %v", got, seq[8])
		}
	})
}

func TestTrackerNewSetUsesCheckedNow(t *testing.T) {
	t.Run("preempted read in NewSet is discarded before reaching AppClockShown", func(t *testing.T) {
		base := CheckedNow()
		var ticks atomic.Int64
		var extraMono atomic.Int64
		var armPreempt atomic.Bool
		var injected atomic.Int64

		t.Cleanup(SetNowFuncForTest(func() time.Time {
			step := time.Duration(ticks.Add(1))*time.Microsecond + time.Duration(extraMono.Load())
			cur := base.Add(step)
			if armPreempt.Swap(false) {
				injected.Add(1)
				extraMono.Add(int64(21 * time.Millisecond))
				return shiftWallForCheckedNowTest(cur.Add(20*time.Millisecond), -20*time.Millisecond)
			}
			return cur
		}))

		tr := NewTracker()
		tr.SetAppClock(func(time.Time) (time.Time, bool) { return time.Time{}, false })
		tr.SetAppClockRun(func(time.Time) (time.Time, bool) { return time.Time{}, false })
		var shownCalls int
		tr.SetAppClockShown(func(from, to time.Time) ([]Span, bool) {
			shownCalls++
			if wallSteppedForTest(from, to) {
				return nil, false
			}
			return []Span{{From: from, To: to}}, true
		})

		armPreempt.Store(true)
		tr.NewSet()
		if got := injected.Load(); got != 1 {
			t.Fatalf("injected preempted reads = %d, want 1", got)
		}
		spans, ok := tr.BackgroundSpans(CheckedNow())
		if !ok || len(spans) != 1 || shownCalls != 1 {
			t.Fatalf("BackgroundSpans = (%+v, %v) shownCalls=%d; want ok=true with 1 span", spans, ok, shownCalls)
		}
	})

	t.Run("NewSet reads through CheckedNow rather than raw time.Now", func(t *testing.T) {
		anchor := time.Now().Add(24 * time.Hour)
		var ticks atomic.Int64
		t.Cleanup(SetNowFuncForTest(func() time.Time {
			return anchor.Add(time.Duration(ticks.Add(1)) * time.Microsecond)
		}))

		tr := NewTracker()
		tr.SetAppClock(func(time.Time) (time.Time, bool) { return time.Time{}, false })
		tr.SetAppClockRun(func(time.Time) (time.Time, bool) { return time.Time{}, false })
		var gotFrom time.Time
		tr.SetAppClockShown(func(from, to time.Time) ([]Span, bool) {
			gotFrom = from
			if to.Before(from) {
				return nil, false
			}
			return []Span{{From: from, To: to}}, true
		})

		tr.NewSet()
		spans, ok := tr.BackgroundSpans(CheckedNow())
		if !ok || len(spans) != 1 {
			t.Fatalf("BackgroundSpans = (%+v, %v); want ok=true", spans, ok)
		}
		if d := gotFrom.Sub(anchor); d < 0 || d > time.Minute {
			t.Fatalf("setBegan passed to AppClockShown drifted %v from +24h injected clock; NewSet must use CheckedNow", d)
		}
	})

	t.Run("ServeClock NewSet and Served read through CheckedNow", func(t *testing.T) {
		anchor := time.Now().Add(24 * time.Hour)
		var ticks atomic.Int64
		t.Cleanup(SetNowFuncForTest(func() time.Time {
			return anchor.Add(time.Duration(ticks.Add(1)) * time.Microsecond)
		}))

		sc := &ServeClock{}
		sc.SetClock(func(real time.Time) (time.Time, bool) { return real, true })
		sc.NewSet()
		sc.Served()
		arrival := CheckedNow()
		spans, ok := sc.SpansOf(arrival)
		if !ok || len(spans) != 1 {
			t.Fatalf("ServeClock.SpansOf = (%+v, %v); want ok=true", spans, ok)
		}
		if d := spans[0].From.Sub(anchor); d < 0 || d > time.Minute {
			t.Fatalf("ServeClock.NewSet drifted %v from +24h injected clock", d)
		}
		sp, ok := sc.SpanTo(arrival)
		if !ok {
			t.Fatalf("ServeClock.SpanTo = (%+v, false); want ok=true", sp)
		}
		if d := sp.From.Sub(anchor); d < 0 || d > time.Minute {
			t.Fatalf("ServeClock.Served drifted %v from +24h injected clock", d)
		}
	})
}
