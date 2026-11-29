package http

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

type rawTimeForHTTPCheckedNowTest struct {
	wall uint64
	ext  int64
	loc  *time.Location
}

const (
	httpCheckedNowHasMono   = uint64(1) << 63
	httpCheckedNowNsecShift = 30
	httpCheckedNowNsecMask  = uint64(1)<<httpCheckedNowNsecShift - 1
	httpCheckedNowWallSkew  = 4 * time.Millisecond
)

func shiftWallForHTTPCheckedNowTest(t time.Time, d time.Duration) time.Time {
	r := (*rawTimeForHTTPCheckedNowTest)(unsafe.Pointer(&t))
	if r.wall&httpCheckedNowHasMono == 0 {
		panic("shiftWallForHTTPCheckedNowTest: time.Time has no monotonic reading")
	}
	sec := int64(r.wall << 1 >> (httpCheckedNowNsecShift + 1))
	nsec := int64(r.wall & httpCheckedNowNsecMask)
	total := sec*1e9 + nsec + int64(d)
	sec, nsec = total/1e9, total%1e9
	if nsec < 0 {
		sec--
		nsec += 1e9
	}
	r.wall = httpCheckedNowHasMono | uint64(sec)<<httpCheckedNowNsecShift | uint64(nsec)
	return t
}

func httpWallSteppedForTest(a, b time.Time) bool {
	d := int64(b.Sub(a)) - (b.UnixNano() - a.UnixNano())
	return d > int64(httpCheckedNowWallSkew) || -d > int64(httpCheckedNowWallSkew)
}

// Under CPU throttling, a raw time.Now() read in learn.Tracker.NewSet or HTTP
// request arrival (decode.go) preempted for more than 4ms between its wall and
// monotonic halves makes AppClockShown fail closed with wall_step, so a
// background poll with a timestamp is no longer recognized as background. Both
// sources must read through learn.CheckedNow so preempted reads are discarded.
func TestDecodeHTTP_BackgroundSpanUsesCheckedNowForSetAndArrival(t *testing.T) {
	const addr, host = "127.0.0.1:8200", "poller.local:8200"
	recordedAt := time.Date(2026, 11, 23, 10, 0, 0, 500_000_000, time.UTC)
	liveAppTime := recordedAt.Add(2 * time.Hour)

	makeEpochRecs := func() []models.BackgroundRecording {
		out := make([]models.BackgroundRecording, 0, 3)
		for i := range 3 {
			sent := recordedAt.Add(time.Duration(i) * 7 * time.Second)
			read := sent.Add(-100 * time.Millisecond)
			m := httpMockAt(fmt.Sprintf("worker-poll-%d", i), "GET", host, fmt.Sprintf("/poll?since=%d", read.Unix()-60), nil, "", sent)
			out = append(out, models.BackgroundRecording{Mock: m, From: sent.Add(-2 * time.Second)})
		}
		return out
	}
	liveEpochRaw := rawHTTP("GET", host, fmt.Sprintf("/poll?since=%d", liveAppTime.Add(-100*time.Millisecond).Unix()-60), nil, "")

	learnedRec := httpMockAt("worker-clock-1", "GET", host, fmt.Sprintf("/poll?ts=%d", recordedAt.Unix()), nil, "", recordedAt)
	learnedRec.Spec.Clocks = map[string]models.ClockOffset{
		"url.query.ts": {Res: time.Second, Layout: "epoch-s"},
	}
	liveLearnedRaw := rawHTTP("GET", host, fmt.Sprintf("/poll?ts=%d", liveAppTime.Unix()), nil, "")

	modes := []struct {
		name   string
		proven string
		recs   []models.BackgroundRecording
		raw    string
	}{
		{
			name:   "proven=unset/epoch",
			proven: "",
			recs:   makeEpochRecs(),
			raw:    liveEpochRaw,
		},
		{
			name:   "proven=1/learned_clock",
			proven: "1",
			recs:   []models.BackgroundRecording{{Mock: learnedRec, From: recordedAt.Add(-5 * time.Second)}},
			raw:    liveLearnedRaw,
		},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, mode.proven)

			for _, tc := range []struct {
				name           string
				preemptNewSet  bool
				preemptArrival bool
			}{
				{name: "preempted read in NewSet is discarded", preemptNewSet: true},
				{name: "preempted read at HTTP arrival is discarded", preemptArrival: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					base := learn.CheckedNow()
					var ticks atomic.Int64
					var extraMono atomic.Int64
					var armPreempt atomic.Bool
					var injected atomic.Int64

					t.Cleanup(learn.SetNowFuncForTest(func() time.Time {
						step := time.Duration(ticks.Add(1))*time.Microsecond + time.Duration(extraMono.Load())
						cur := base.Add(step)
						if armPreempt.Swap(false) {
							injected.Add(1)
							extraMono.Add(int64(21 * time.Millisecond))
							return shiftWallForHTTPCheckedNowTest(cur.Add(20*time.Millisecond), -20*time.Millisecond)
						}
						return cur
					}))

					tr := learn.NewTracker()
					tr.SetAppClock(func(time.Time) (time.Time, bool) { return time.Time{}, false })
					tr.SetAppClockRun(func(time.Time) (time.Time, bool) { return time.Time{}, false })
					var shownCalls atomic.Int64
					var refused atomic.Bool
					tr.SetAppClockShown(func(from, to time.Time) ([]learn.Span, bool) {
						shownCalls.Add(1)
						if to.Before(from) || httpWallSteppedForTest(from, to) {
							refused.Store(true)
							return nil, false
						}
						return []learn.Span{{From: liveAppTime.Add(-time.Second), To: liveAppTime.Add(time.Second)}}, true
					})

					if tc.preemptNewSet {
						armPreempt.Store(true)
					}
					tr.NewSet()
					if tc.preemptArrival {
						armPreempt.Store(true)
					}

					db := &bgTestDb{mockMemDb: &mockMemDb{}, recs: mode.recs}
					rep := missReportWithCtx(t, learn.WithTracker(context.Background(), tr), db, addr, mode.raw, models.OutgoingOptions{})
					if got := injected.Load(); got != 1 {
						t.Fatalf("injected preempted reads = %d, want 1", got)
					}
					if shownCalls.Load() == 0 {
						t.Fatalf("AppClockShown was never called")
					}
					if refused.Load() {
						t.Fatalf("AppClockShown refused due to wall_step; preempted read was not discarded")
					}
					if !rep.Background || rep.CountsAgainstTest() {
						t.Fatalf("background poll got Background=%v CountsAgainstTest=%v; want Background=true CountsAgainstTest=false", rep.Background, rep.CountsAgainstTest())
					}
				})
			}

			t.Run("NewSet and HTTP decode arrival both read through CheckedNow rather than raw time.Now", func(t *testing.T) {
				anchor := time.Now().Add(24 * time.Hour)
				var ticks atomic.Int64
				t.Cleanup(learn.SetNowFuncForTest(func() time.Time {
					return anchor.Add(time.Duration(ticks.Add(1)) * time.Microsecond)
				}))

				tr := learn.NewTracker()
				tr.SetAppClock(func(time.Time) (time.Time, bool) { return time.Time{}, false })
				tr.SetAppClockRun(func(time.Time) (time.Time, bool) { return time.Time{}, false })
				var gotFrom, gotTo time.Time
				var shownCalls atomic.Int64
				tr.SetAppClockShown(func(from, to time.Time) ([]learn.Span, bool) {
					shownCalls.Add(1)
					gotFrom, gotTo = from, to
					if to.Before(from) {
						return nil, false
					}
					return []learn.Span{{From: liveAppTime.Add(-time.Second), To: liveAppTime.Add(time.Second)}}, true
				})

				tr.NewSet()
				db := &bgTestDb{mockMemDb: &mockMemDb{}, recs: mode.recs}
				rep := missReportWithCtx(t, learn.WithTracker(context.Background(), tr), db, addr, mode.raw, models.OutgoingOptions{})
				if shownCalls.Load() == 0 {
					t.Fatalf("AppClockShown was never called")
				}
				if d := gotFrom.Sub(anchor); d < 0 || d > time.Minute {
					t.Fatalf("AppClockShown from (NewSet) drifted %v from +24h injected clock", d)
				}
				if d := gotTo.Sub(anchor); d < 0 || d > time.Minute {
					t.Fatalf("AppClockShown to (HTTP decode arrival) drifted %v from +24h injected clock", d)
				}
				if !rep.Background || rep.CountsAgainstTest() {
					t.Fatalf("background poll got Background=%v CountsAgainstTest=%v; want Background=true CountsAgainstTest=false", rep.Background, rep.CountsAgainstTest())
				}
			})
		})
	}
}
