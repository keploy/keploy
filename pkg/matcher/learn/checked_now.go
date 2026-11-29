package learn

import "time"

// maxReadSkew is the maximum wall-vs-monotonic disagreement accepted between
// two back-to-back time.Now reads when stamping real instants passed into
// AppClockShown / ShownWithReason.
const maxReadSkew = 50 * time.Microsecond

// checkedNowFunc is time.Now, replaceable in tests to exercise preempted reads
// or deterministic timelines.
var checkedNowFunc = time.Now

// SetNowFuncForTest replaces the clock reader used by CheckedNow, returning a
// function that restores the previous reader. Intended for tests exercising
// preempted reads or deterministic timelines across packages.
func SetNowFuncForTest(fn func() time.Time) func() {
	prev := checkedNowFunc
	checkedNowFunc = fn
	return func() { checkedNowFunc = prev }
}

// CheckedNow returns a current instant whose wall-minus-monotonic offset
// agrees with an adjacent read within maxReadSkew (50 us). Under CPU
// throttling, an OS preemption between time.Now's wall and monotonic reads can
// last tens or hundreds of milliseconds; discarding skewed reads prevents a
// single preempted instant in Tracker.NewSet (sticky for the whole set) or
// HTTP request arrival from triggering false wall_step refusals in
// AppClockShown / ShownWithReason. Bounded to 9 reads with no sleep or spin.
func CheckedNow() time.Time {
	a := checkedNowFunc()
	for i := 0; i < 8; i++ {
		b := checkedNowFunc()
		d := int64(b.Sub(a)) - (b.UnixNano() - a.UnixNano())
		if d >= -int64(maxReadSkew) && d <= int64(maxReadSkew) {
			return b
		}
		a = b
	}
	return a
}
