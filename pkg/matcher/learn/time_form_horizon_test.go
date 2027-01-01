package learn

import (
	"strconv"
	"testing"
	"time"
)

// A time to live or a look-back of a year or more, which the call's own
// window holds in both runs, is a read of the clock plus that offset like any
// shorter one: the time default reads its epoch form near its call moved by
// the offset (timeForms' by, nearSpan), not near the call alone, which the
// epochNear guard refuses beyond a year. So a 400-day expiry or a two-year
// cutoff still gets the form a replay checks it by, and its range still tells
// the right offset from one changed by a day.
func TestALongHorizonOffsetIsReadNearItsCallPlusTheOffset(t *testing.T) {
	const p = "body.data.expiresAt"
	ms := time.Millisecond
	call := time.Date(2026, 10, 31, 9, 0, 0, 0, time.UTC)
	fcall := call.Add(FullRoundLead - 8*ms)
	read, fread := call.Add(-40*ms), fcall.Add(-45*ms)
	w := &Window{Rec: Span{From: call.Add(-50 * ms), To: call}, F: Span{From: fcall.Add(-60 * ms), To: fcall}}
	for _, ttl := range []time.Duration{400 * 24 * time.Hour, 730 * 24 * time.Hour, -730 * 24 * time.Hour} {
		rec := strconv.FormatInt(read.Add(ttl).Unix(), 10)
		live := strconv.FormatInt(fread.Add(ttl).Unix(), 10)
		in := iCall(p, String, rec, live, call, fcall, w.ComparesOffsets(), nil, nil)
		in.TimeForm = true
		d := Decide(in)[0]
		if d.Outcome != OutcomeClock || d.Clock == nil {
			t.Fatalf("a %v offset: %s; want a Clock", ttl, oDescribe([]Decision{d}))
		}
		if d.Clock.Form == "" {
			t.Errorf("a %v offset: learned as %+v with no form; want its epoch form, read near its call plus the offset", ttl, *d.Clock)
			continue
		}
		span := Span{From: call.Add(-30 * ms), To: call}
		at := call.Add(-10 * ms)
		if !d.Clock.Holds(at.Add(ttl), time.Second, span.From, span.To) {
			t.Errorf("a %v offset: does not hold at its own read plus the offset in the call's span", ttl)
		}
		if d.Clock.Holds(at.Add(ttl+24*time.Hour), time.Second, span.From, span.To) {
			t.Errorf("a %v offset: holds one changed by a day", ttl)
		}
	}
}
