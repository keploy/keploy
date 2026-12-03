package learn

import (
	"encoding/base64"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// Rows of the time default (Input.TimeForm): a changed time keeps its test
// and passes at replay with any value of its type and form; the clock
// checks run only where TimeForm is off (keploy.yml's strict times), and
// every row of them elsewhere in this package runs so.

// tForm is the form of cR, cF: an RFC 3339 text at the microsecond in UTC.
const tForm = "text 9999-99-99a99:99:99a"

// tzForm is cF's form written with a zone offset where Z was.
const tzForm = "text 9999-99-99a99:99:99+99:99"

// tTwoForms reports whether o is checked by the two forms a and b, in the
// one order models.FormsOf gives them.
func tTwoForms(o *models.ClockOffset, a, b string) bool {
	form, formF := models.FormsOf(a, b)
	return o != nil && formF != "" && o.Form == form && o.FormF == formF
}

// tKept checks ds is one time checked by form alone.
func tKept(t *testing.T, what string, ds []Decision, form string) {
	t.Helper()
	if len(ds) != 1 || ds[0].Outcome != OutcomeClock || ds[0].Clock == nil {
		t.Errorf("%s: %s; want one time checked by its form", what, oDescribe(ds))
		return
	}
	if c := *ds[0].Clock; c.Form != form {
		t.Errorf("%s: checked as %#v (%s); want the form %q", what, c, ds[0].Line, form)
	}
}

// tTyped is in with its leaf at cPath typed by its decoder (Instant).
func tTyped(in Input) Input {
	for _, sh := range []*Shape{&in.Rec, &in.Live} {
		l := sh.Leaves[cPath]
		l.Type = Instant
		sh.Leaves = map[string]Leaf{cPath: l}
	}
	return in
}

// tRefused checks ds is one refusal of kind.
func tRefused(t *testing.T, what string, ds []Decision, kind RefusalKind) {
	t.Helper()
	if len(ds) != 1 || ds[0].Refusal == nil || ds[0].Refusal.Kind != kind {
		t.Errorf("%s: %s; want refused %s", what, oDescribe(ds), kind)
	}
}

// tStrictThenDefault checks in is refused kind under strict times, and
// under the default kept by form (kept) or refused kind still.
func tStrictThenDefault(t *testing.T, what string, in Input, kind RefusalKind, kept bool, form string) {
	t.Helper()
	tRefused(t, what+", strict times", Decide(in), kind)
	in.TimeForm = true
	ds := Decide(in)
	if !kept {
		tRefused(t, what+", the time default", ds, kind)
		return
	}
	tKept(t, what, ds, form)
	if len(ds) == 1 && (!strings.Contains(ds[0].Line, "checked by its form alone") || !strings.Contains(ds[0].Line, string(kind))) {
		t.Errorf("%s: line %q; want it to say the form is checked and name the clock checks' refusal", what, ds[0].Line)
	}
}

// A time field is a decoder-typed time, a field a clock rule declares, or a
// value learning read as the application's clock; on one the time default
// settles the refusals of which read or which scope a moment is. A text in
// a clock layout that is none of them (a string that looks like a date) is
// found by its shape alone: it stays as learned, word by word. A moment an
// earlier answer holds is a bound value and stays refused on every field.
func TestTheTimeDefaultKeepsATimeTheClockChecksRefuse(t *testing.T) {
	const typedForm = "typed 9999-99-99a99:99:99a"
	stale := iMicro(cFAt.Add(-time.Minute))
	echo := cCall(cR, cF, nil, false)
	echo.Resp = []Leaf{{Path: "body.createdAt", Noise: "body.createdAt", Type: String, Value: cR}}
	rule := cCall(cR, cF, []Raw{cAns(cR, cF)}, true)
	rule.Source = cClock(cPath, models.ClockOffset{Min: -3 * time.Second, Max: -time.Second, Res: time.Microsecond})
	for _, c := range []struct {
		what              string
		in                Input
		kind              RefusalKind
		keptText, keptTyp bool
	}{
		{"an answer outside the scope holds the moment", cCall(cR, cF, []Raw{cAns(cR, cF)}, true), RefusalAnotherScope, false, true},
		{"round F's value a cached time, a minute old", cCall(cR, stale, nil, false), RefusalNoClockRead, false, true},
		{"an answer served with no view stated", cCall(cR, cF, []Raw{oAnswer("mock-7", 100*time.Millisecond, cF).ServedAs(1)}, false), RefusalUnknown, false, false},
		{"an answer that gave round F's moment as recorded", cCall(cR, cF, []Raw{oAnswer("mock-7", 100*time.Millisecond, cF).ServedAs(1).ServedAsRecorded()}, false), RefusalPick, false, false},
		{"the call's own answer holds the read", echo, RefusalCannotCheck, true, true},
		{"a clock rule's range holds neither run", rule, RefusalNoClockRead, true, true},
	} {
		tStrictThenDefault(t, c.what+" (a text)", c.in, c.kind, c.keptText, tForm)
		tStrictThenDefault(t, c.what+" (typed)", tTyped(c.in), c.kind, c.keptTyp, typedForm)
	}

	// A read learning holds in the call's span keeps its range under strict
	// times and is checked by form alone under the default.
	in := cCall(cR, cF, nil, false)
	ds := Decide(in)
	if len(ds) != 1 || ds[0].Outcome != OutcomeClock || ds[0].Clock == nil || ds[0].Clock.Form != "" {
		t.Fatalf("a read in the span, strict times: %s; want a read of the clock with no form", oDescribe(ds))
	}
	in.TimeForm = true
	ds = Decide(in)
	tKept(t, "a read in the span", ds, tForm)
	if len(ds) == 1 && ds[0].Clock != nil && ds[0].Clock.Res != time.Microsecond {
		t.Errorf("a read in the span: %+v; want its learned cut kept beside the form", *ds[0].Clock)
	}

	// A time that is one word of a text keeps where it stands: a replay
	// checks that word by its form and every other byte as recorded.
	word := cCall("at "+cR, "at "+stale, nil, false)
	word.Source, word.TimeForm = rule.Source, true
	ds = Decide(word)
	tKept(t, "a declared time inside a text", ds, tForm)
	if len(ds) == 1 && ds[0].Clock != nil {
		o := *ds[0].Clock
		if o.Word.IsZero() {
			t.Errorf("a declared time inside a text: %+v; want the word's place kept", o)
		}
		if ok, why := CheckClockReadForm(cPath, o, Leaf{Type: String, Value: "at " + iMicro(cFAt.Add(time.Hour))}, Span{}, false, true); !ok {
			t.Errorf("another instant in the same text: %s; want it passed", why)
		}
		if ok, _ := CheckClockReadForm(cPath, o, Leaf{Type: String, Value: "on " + cF}, Span{}, false, true); ok {
			t.Errorf("FALSE GREEN: the text around the time changed: passed; want refused")
		}
	}
}

// A read plus an offset this protocol's replay does not compare, in the
// call's window or since its test began: learning read it as the clock, so
// the time default checks a text of it by its form.
func TestTheTimeDefaultKeepsAReadWhoseOffsetIsNotCompared(t *testing.T) {
	const p = "body.filter.dirtyAt.$lte"
	rAt, fAt := oAt.Add(400*time.Millisecond), oAt.Add(2*time.Hour+150*time.Millisecond)
	rec, live := iMs(rAt.Add(-2*time.Second)), iMs(fAt.Add(-2*time.Second))
	off := models.ClockOffset{Min: -2010 * time.Millisecond, Max: -1990 * time.Millisecond, Res: time.Millisecond, Why: "the stub reading's line"}
	defer func(f func(string, typedInstant, typedInstant, *Window, *time.Location) (models.ClockOffset, string, bool), g func(Learned) (Learned, bool)) {
		clockInWindow, clockSinceBegin = f, g
	}(clockInWindow, clockSinceBegin)
	clockInWindow = func(string, typedInstant, typedInstant, *Window, *time.Location) (models.ClockOffset, string, bool) {
		return off, "", true
	}
	tStrictThenDefault(t, "an offset in the call's window", iCall(p, String, rec, live, rAt, fAt, iWin(rAt, fAt, 30*time.Millisecond), nil, nil), RefusalCannotCheck, true, "text 9999-99-99a99:99:99a")

	clockInWindow = func(string, typedInstant, typedInstant, *Window, *time.Location) (models.ClockOffset, string, bool) {
		return models.ClockOffset{}, "", false
	}
	clockSinceBegin = func(Learned) (Learned, bool) {
		o := off
		o.Since = models.SinceTestBegin
		return Learned{Kind: KindClockOffset, Offset: &o}, true
	}
	w := iWin(rAt, fAt, 30*time.Millisecond)
	w.Rec.Began, w.F.Began = rAt.Add(-5*time.Second), fAt.Add(-5*time.Second)
	in := iCall(p, String, rec, live, rAt, fAt, w, nil, nil)
	in.Drifts.clientTests = true
	tStrictThenDefault(t, "an offset since the test began", in, RefusalCannotCheck, true, "text 9999-99-99a99:99:99a")
}

// tTwoReads is a value the call's own test sent before it at two places in
// both runs, the later one its own call's read of the clock (learned a
// Clock there), and the earlier one too where both.
func tTwoReads(both bool) Input {
	const p = "body.since"
	rAt, fAt := oAt.Add(300*time.Millisecond), oAt.Add(time.Hour+320*time.Millisecond)
	rec, live := iMs(oAt.Add(-200*time.Millisecond)), iMs(oAt.Add(time.Hour-205*time.Millisecond))
	carried := iSent("mock-4", oAt.Add(-150*time.Millisecond), "body.createdAt", String, rec, live)
	reread := iSent("mock-7", oAt.Add(-120*time.Millisecond), "body.updatedAt", String, rec, live)
	carried.Seen[0].Clock, reread.Seen[0].Clock = both, true
	return iCall(p, String, rec, live, rAt, fAt, iWin(rAt, fAt, 50*time.Millisecond), []Earlier{carried, reread}, nil)
}

// A moment sent at two places, each its own call's read of the clock, is a
// copy of a read: the default checks it by form. Beside a place that is no
// read it is a bound value of two sources and stays refused.
func TestTheTimeDefaultKeepsAMomentOfTwoClockReads(t *testing.T) {
	tStrictThenDefault(t, "two reads of the clock", tTwoReads(true), RefusalTwoSources, true, "text 9999-99-99a99:99:99a")
	tStrictThenDefault(t, "a carried value beside a read", tTwoReads(false), RefusalTwoSources, false, "")

	// A read of two reads, then a text no read explains, in one call: the
	// second is still no time.
	in := tTwoReads(true)
	rAt, fAt := in.At, in.Arrived
	rec, live := iMs(rAt.Add(-20*time.Millisecond)), iMs(fAt.Add(-time.Minute))
	for _, sh := range []struct {
		s *Shape
		v string
	}{{&in.Rec, rec}, {&in.Live, live}} {
		sh.s.Leaves["body.zz"] = Leaf{Path: "body.zz", Noise: "body.zz", Type: String, Value: sh.v}
	}
	in.Drift = []string{"body.since", "body.zz"}
	in.TimeForm = true
	ds := Decide(in)
	if len(ds) != 2 || ds[0].Outcome != OutcomeClock || ds[1].Refusal == nil || ds[1].Refusal.Kind != RefusalNoClockRead {
		t.Errorf("two reads, then a cached text: %s; want a time, then refused no-clock-read", oDescribe(ds))
	}
}

func TestTheTimeDefaultLeavesWhatIsNoTime(t *testing.T) {
	declare := func(in Input) Input {
		in.Source = cClock(cPath, models.ClockOffset{Min: -3 * time.Second, Max: -time.Second, Res: time.Microsecond})
		in.TimeForm = true
		return in
	}
	// Two runs that write the value in two forms (a zone offset where Z
	// was): checked by its two forms alone, never by the clock checks.
	tz := cFAt.Add(-50 * time.Millisecond).UTC().Format("2006-01-02T15:04:05.000000-07:00")
	if ds := Decide(declare(cCall(cR, tz, []Raw{cAns(cR, tz)}, true))); len(ds) != 1 || !tTwoForms(ds[0].Clock, tForm, tzForm) || !strings.Contains(ds[0].Line, "checked by its form alone ("+tzForm+" or "+tForm+",") {
		t.Errorf("two forms: %s; want a time checked by both forms, its line naming them", oDescribe(ds))
	}
	if ds := Decide(cCall(cR, tz, []Raw{cAns(cR, tz)}, true)); len(ds) != 1 || ds[0].Outcome == OutcomeClock {
		t.Errorf("FALSE GREEN? two forms, strict times: %s; want refused", oDescribe(ds))
	}
	// A time inside a text whose words around it changed too: a replay
	// reads no clock there.
	if ds := Decide(declare(cCall("x "+cR, "y "+cF, nil, false))); len(ds) != 2 || ds[1].Refusal == nil || ds[1].Refusal.Kind != RefusalCannotCheck {
		t.Errorf("FALSE GREEN? a time in a text that changed around it: %s; want its word refused cannot-check", oDescribe(ds))
	}
	win := iWin(cRAt, cFAt, 60*time.Millisecond)
	near, nearF := iEpochMs(cRAt.Add(-50*time.Millisecond)), iEpochMs(cFAt.Add(-50*time.Millisecond))
	num := func(r, f string, w *Window) Input {
		return declare(iCall(cPath, Number, r, f, cRAt, cFAt, w, nil, nil))
	}
	// An epoch number found by its shape alone is no time.
	plain := iCall(cPath, Number, near, iEpochMs(cFAt.Add(-time.Minute)), cRAt, cFAt, win, nil, nil)
	plain.TimeForm = true
	if ds := Decide(plain); len(ds) != 1 || ds[0].Outcome == OutcomeClock {
		t.Errorf("FALSE GREEN? an epoch number no rule declares and no read explains: %s; want refused", oDescribe(ds))
	}
	// A declared epoch number is checked by its form where its moment lies
	// within a year of its call in both runs: ten days stale, or an hour
	// ahead (an expiry). Not a 13-digit number far from its call in either
	// run (an id), nor one with no span of its call.
	for _, c := range []struct {
		what string
		r, f string
		w    *Window
		kept bool
	}{
		{"ten days stale in round F", near, iEpochMs(cFAt.Add(-10 * 24 * time.Hour)), win, true},
		{"an hour ahead in round F", near, iEpochMs(cFAt.Add(time.Hour)), win, true},
		{"ten days stale as recorded", iEpochMs(cRAt.Add(-10 * 24 * time.Hour)), nearF, win, true},
		{"far in round F alone", near, iEpochMs(cFAt.Add(-2 * epochNear)), win, false},
		{"far as recorded alone", iEpochMs(cRAt.Add(-2 * epochNear)), nearF, win, false},
		{"far ahead in round F alone", near, iEpochMs(cFAt.Add(2 * epochNear)), win, false},
		{"a 13-digit id", "1234567890123", "1234567890999", win, false},
		{"no span of its call", near, nearF, nil, false},
		{"a counter", "42", "43", win, false},
	} {
		ds := Decide(num(c.r, c.f, c.w))
		switch {
		case c.kept:
			tKept(t, "a declared epoch number "+c.what, ds, "number 9999999999999")
		case len(ds) != 1 || ds[0].Outcome == OutcomeClock:
			t.Errorf("FALSE GREEN? a declared epoch number %s: %s; want refused", c.what, oDescribe(ds))
		}
	}
	// A declared word the reader reads no moment in (a number it matches by
	// its text alone: an epoch with a fraction ends inside it, so no instant
	// stands at its bytes) keeps its refusal, though the word alone reads as
	// an instant of one form in both runs.
	glued := declare(cCall("1731300000."+near, "1731300000."+nearF, nil, false))
	if ds := Decide(glued); len(ds) != 1 || ds[0].Outcome == OutcomeClock || ds[0].Refusal == nil || ds[0].Refusal.Kind != RefusalNoClockRead {
		t.Errorf("FALSE GREEN? a declared word with no moment read in it: %s; want refused %s", oDescribe(ds), RefusalNoClockRead)
	}
	// A declared text keeps its form however far from its call: a text in a
	// clock layout names its moment, as no 13-digit id does.
	far := iMicro(cFAt.Add(-2 * epochNear))
	tKept(t, "a declared text two years stale", Decide(declare(cCall(cR, far, nil, false))), tForm)
	// A minted rule names no clock: its field is no time by it.
	minted := cCall(cR, iMicro(cFAt.Add(-time.Minute)), nil, false)
	minted.Source = func(f string) (Source, bool) { return Source{Kind: SourceMinted, Rule: "an-id"}, f == cPath }
	minted.TimeForm = true
	if ds := Decide(minted); len(ds) != 1 || ds[0].Outcome == OutcomeClock {
		t.Errorf("FALSE GREEN? a field a minted rule names: %s; want no time", oDescribe(ds))
	}
	// A value keploy reads as no instant has no form.
	for _, l := range []Leaf{{Type: String, Value: "me"}, {Type: Number, Value: "42"}, {Type: String, Value: "0x1f"}} {
		if f := TimeForm(l); f != "" {
			t.Errorf("FALSE GREEN? %+v, no instant, has the form %q; want none", l, f)
		}
	}
	// A value an answer of the scope holds stays bound to it.
	val := cCall(cR, cF, []Raw{cAns(cR, cF)}, false)
	val.TimeForm = true
	if ds := Decide(val); len(ds) != 1 || ds[0].Outcome != OutcomeValue {
		t.Errorf("a value an answer of the scope holds: %s; want a Value still", oDescribe(ds))
	}
	// keploy reads an epoch number's moment only where it knows a span of
	// both runs: a span with no start is none.
	w := &Window{Rec: Span{To: cRAt}, F: Span{From: cFAt.Add(-time.Second), To: cFAt}}
	if f, _ := timeForms(TimeForm(Leaf{Type: Number, Value: near}), TimeForm(Leaf{Type: Number, Value: nearF}), Leaf{Type: Number, Value: near}, Leaf{Type: Number, Value: nearF}, w, nil); f != "" {
		t.Errorf("FALSE GREEN? an epoch number near a span with no start: read as near (%q)", f)
	}
	// Each run's epoch number is read against its own run's span: one near
	// the recorded span but in a round F span with no start is not near.
	wF := &Window{Rec: Span{From: cRAt.Add(-time.Second), To: cRAt}, F: Span{To: cFAt}}
	if f, _ := timeForms(TimeForm(Leaf{Type: Number, Value: near}), TimeForm(Leaf{Type: Number, Value: nearF}), Leaf{Type: Number, Value: near}, Leaf{Type: Number, Value: nearF}, wF, nil); f != "" {
		t.Errorf("FALSE GREEN? round F's epoch number with no round F span: read as near (%q)", f)
	}
	if f, _ := timeForms(TimeForm(Leaf{Type: Number, Value: near}), TimeForm(Leaf{Type: Number, Value: near}), Leaf{Type: Number, Value: near}, Leaf{Type: Number, Value: near}, &Window{Rec: wF.Rec, F: wF.Rec}, nil); f == "" {
		t.Errorf("precondition: an epoch number near both runs' spans has no form")
	}
	// Two runs two years apart: each epoch number is near its own run's
	// span and far from the other's.
	later := cRAt.AddDate(2, 0, 0)
	nearLater := iEpochMs(later.Add(-50 * time.Millisecond))
	w2 := &Window{Rec: Span{From: cRAt.Add(-time.Second), To: cRAt}, F: Span{From: later.Add(-time.Second), To: later}}
	if f, _ := timeForms(TimeForm(Leaf{Type: Number, Value: near}), TimeForm(Leaf{Type: Number, Value: nearLater}), Leaf{Type: Number, Value: near}, Leaf{Type: Number, Value: nearLater}, w2, nil); f == "" {
		t.Errorf("runs two years apart, each epoch number near its own run's span: no form; want one")
	}
	// A run whose value has no form gives the time no form.
	if f, g := timeForms(tForm, "", Leaf{Type: String, Value: cR}, Leaf{Type: String, Value: "me"}, nil, nil); f != "" || g != "" {
		t.Errorf("FALSE GREEN? round F's value of no form: forms %q, %q; want none", f, g)
	}
	if f, g := timeForms("", tForm, Leaf{Type: String, Value: "me"}, Leaf{Type: String, Value: cF}, nil, nil); f != "" || g != "" {
		t.Errorf("FALSE GREEN? a recorded value of no form: forms %q, %q; want none", f, g)
	}
}

func TestATimeFormPassesAnyInstantOfItsForm(t *testing.T) {
	s := func(v string) Leaf { return Leaf{Type: String, Value: v} }
	n := func(v string) Leaf { return Leaf{Type: Number, Value: v} }
	for _, c := range []struct {
		what      string
		rec, live Leaf
		pass      bool
	}{
		{"another instant, years apart", s("2026-11-11T08:00:00.123456Z"), s("2011-01-02T03:04:05.654321Z"), true},
		{"a fraction of fewer digits (trailing zeros dropped)", s("2026-11-11T08:00:00.123456Z"), s("2026-11-11T08:00:00.12Z"), true},
		{"an epoch in seconds", n("1762848000"), n("1762848999"), true},
		{"no fraction where one was (an all-zero fraction dropped)", s("2026-11-11T08:00:00.123Z"), s("2026-11-11T08:00:00Z"), true},
		{"a fraction where none was", s("2026-11-11T08:00:00Z"), s("2026-11-11T08:00:00.5Z"), true},
		{"a comma's fraction dropped", s("2026-11-11 08:00:00,123"), s("2026-11-11 08:00:00"), true},
		{"an epoch with its fraction dropped", n("1762848000.5"), n("1762848000"), true},
		{"a time of day with its fraction dropped", s("08:00:00.250"), s("08:00:00"), true},
		{"a zone offset where Z was", s("2026-11-11T08:00:00Z"), s("2026-11-11T13:30:00+05:30"), false},
		{"a space where T was", s("2026-11-11T08:00:00Z"), s("2026-11-11 08:00:00Z"), false},
		{"seconds where milliseconds were", n("1762848000000"), n("1762848000"), false},
		{"a text where a number was", n("1762848000000"), s("1762848000000"), false},
		{"a text where a typed instant was", Leaf{Type: Instant, Value: "2026-11-11T08:00:00.000Z"}, s("2026-11-11T08:00:00.000Z"), false},
		{"no instant", s("2026-11-11T08:00:00Z"), s("me"), false},
		{"another time-ordered UUID", s("c232ab00-9414-11ec-b3c8-9f6bdeced846"), s("5f3e2a10-1b2c-11ef-8a1b-0242ac120002"), true},
		{"a random UUID where a time-ordered one was", s("c232ab00-9414-11ec-b3c8-9f6bdeced846"), s("5f3e2a10-1b2c-41ef-8a1b-0242ac120002"), false},
	} {
		o := models.ClockOffset{Form: TimeForm(c.rec)}
		if o.Form == "" {
			t.Fatalf("%s: %+v reads as no time", c.what, c.rec)
		}
		ok, why := CheckClockReadForm("body.at", o, c.live, Span{}, false, true)
		if ok != c.pass {
			t.Errorf("%s: %+v against %q passed %v (%s); want %v", c.what, c.live, o.Form, ok, why, c.pass)
		}
		if !ok && (!strings.Contains(why, "learned as a time written as "+o.Form) || !strings.Contains(why, "it changed")) {
			t.Errorf("%s: refusal %q; want it to name the learned form and say the value changed", c.what, why)
		}
		if got := ReadsAsClockRead(o, c.live); got != c.pass {
			t.Errorf("%s: ReadsAsClockRead %v; want %v", c.what, got, c.pass)
		}
	}
	// A form leaves out a fraction of a second, and only that: an RFC 1123
	// date keeps its comma.
	for v, want := range map[string]string{
		"2026-11-11T08:00:00.123456Z":   "text 9999-99-99a99:99:99a",
		"2026-11-11 08:00:00,5":         "text 9999-99-99 99:99:99",
		"Wed, 11 Nov 2026 08:00:00 GMT": "text aaa, 99 aaa 9999 99:99:99 aaa",
	} {
		if got := TimeForm(s(v)); got != want {
			t.Errorf("the form of %q: %q; want %q", v, got, want)
		}
	}
	// A typed time keeps its form whatever its instant.
	ty := Leaf{Type: Instant, Value: "2026-11-11T08:00:00.000Z"}
	if ok, why := CheckClockReadForm("body.at", models.ClockOffset{Form: TimeForm(ty)}, Leaf{Type: Instant, Value: "2001-02-03T04:05:06.789Z"}, Span{}, false, true); !ok {
		t.Errorf("a typed time of another instant: %s; want it passed", why)
	}
}

func TestTimeFormsMeet(t *testing.T) {
	a, b := models.ClockOffset{Form: tForm}, models.ClockOffset{Form: "number 9999999999"}
	if m := a.Meet(a); m.Form != tForm || m.Empty() {
		t.Errorf("one form met with itself: %+v; want it kept", m)
	}
	if m := a.Meet(b); m.Form != models.FormApart || !m.Empty() {
		t.Errorf("two forms met: %+v; want apart, refused", m)
	}
	r := models.ClockOffset{Res: time.Millisecond}
	if m := a.Meet(r); m.Form != "" {
		t.Errorf("a form met with a range: %+v; want the range's checks", m)
	}
	if m := r.Meet(a); m.Form != "" {
		t.Errorf("a range met with a form: %+v; want the range's checks", m)
	}
}

// Under keploy.yml's mock.times: strict a replay sets a learned form aside
// (CheckClockReadForm with the default off; CheckClockRead always): a read
// learned with its range is checked by that range again, so a value of the
// form outside it is refused, and a time learned under the default by its
// form alone, with no range, is refused, saying to record it again under
// strict. With the default on, both pass any value of their form.
func TestStrictTimesSetALearnedFormAside(t *testing.T) {
	in := cCall(cR, cF, nil, false)
	in.TimeForm = true
	ds := Decide(in)
	if len(ds) != 1 || ds[0].Clock == nil || ds[0].Clock.Form == "" || ds[0].Clock.Res <= 0 || in.Window == nil {
		t.Fatalf("a read in the span under the default: %s; want a read with its range and a form", oDescribe(ds))
	}
	read, span := *ds[0].Clock, in.Window.F
	held, later := in.Live.Leaves[cPath], Leaf{Type: String, Value: iMicro(cFAt.Add(time.Hour))}
	formOnly := models.ClockOffset{Form: read.Form}
	const reRecord = "learned under the time default; re-record with mock.times: strict to check its range"
	for _, c := range []struct {
		what     string
		o        models.ClockOffset
		live     Leaf
		timeForm bool
		pass     bool
		says     string
	}{
		{"a read in its range, strict", read, held, false, true, ""},
		{"a read of the form an hour out of its range, strict", read, later, false, false, "a read of the application's clock"},
		{"a read of the form an hour out of its range, the default", read, later, true, true, ""},
		{"a time learned by its form alone, strict", formOnly, held, false, false, reRecord},
		{"a time learned by its form alone, the default", formOnly, later, true, true, ""},
	} {
		ok, why := CheckClockReadForm(cPath, c.o, c.live, span, true, c.timeForm)
		if ok != c.pass || !strings.Contains(why, c.says) {
			t.Errorf("%s: passed %v (%q); want %v saying %q", c.what, ok, why, c.pass, c.says)
		}
		if c.timeForm {
			continue
		}
		if ok2, why2 := CheckClockRead(cPath, c.o, c.live, span, true); ok2 != ok || why2 != why {
			t.Errorf("%s: CheckClockRead %v (%q); want CheckClockReadForm's with the default off", c.what, ok2, why2)
		}
	}
}

// A Value (a time learning bound to an earlier place that holds it) keeps
// its bind; beside it Decide gives the time default's check by its form
// (Decision.ByForm), which an adapter takes where it cannot hold the bind.
// Only a time gets one: a field a clock rule declares, a decoder-typed time,
// or a value bound to a place learning read as a plain read of the clock.
// A value of the same shape that is none of them, and any value under
// strict times, gets none.
func TestAValueThatIsATimeCarriesItsCheckByForm(t *testing.T) {
	const p = "body.since"
	rAt := oAt.Add(900 * time.Microsecond)
	fAt := oAt.Add(time.Hour + 950*time.Microsecond)
	rec, live := iMicro(rAt.Add(-600*time.Microsecond)), iMicro(fAt.Add(-610*time.Microsecond))
	sent := func(clock bool) []Earlier {
		e := iSent("mock-1", rAt.Add(-500*time.Microsecond), "body.createdAt", String, rec, live)
		e.Seen[0].Clock = clock
		return []Earlier{e}
	}
	call := func(clock, declared, typed, timeForm bool) Input {
		in := iCall(p, String, rec, live, rAt, fAt, iWin(rAt, fAt, 800*time.Microsecond), sent(clock), nil)
		if declared {
			in.Source = cClock(p, cMicro)
		}
		if typed {
			for _, sh := range []*Shape{&in.Rec, &in.Live} {
				l := sh.Leaves[p]
				l.Type = Instant
				sh.Leaves = map[string]Leaf{p: l}
			}
		}
		in.TimeForm = timeForm
		return in
	}
	for _, c := range []struct {
		what                                    string
		clock, declared, typed, tform, twoForms bool
		form                                    string
	}{
		{what: "bound to a read of the clock", clock: true, tform: true, form: "text 9999-99-99a99:99:99a"},
		{what: "a field a clock rule declares", declared: true, tform: true, form: "text 9999-99-99a99:99:99a"},
		{what: "a decoder-typed time", typed: true, tform: true},
		{what: "a value that is no time", tform: true},
		{what: "bound to a read of the clock, two forms", clock: true, tform: true, twoForms: true},
		{what: "bound to a read of the clock, strict times", clock: true},
		{what: "a field a clock rule declares, strict times", declared: true},
	} {
		in := call(c.clock, c.declared, c.typed, c.tform)
		if c.twoForms {
			// Round F wrote the moment with a zone offset, the earlier send
			// with it: a time its two runs wrote in two forms, checked by
			// either (FormF), as a Clock of two forms is.
			liveZone := fAt.Add(-610 * time.Microsecond).In(time.FixedZone("", 5*3600+1800)).Format("2006-01-02T15:04:05.000000-07:00")
			in.Live.Leaves[p] = Leaf{Path: p, Noise: p, Type: String, Value: liveZone}
			in.Earlier[0].Seen[0].Live = liveZone
			ds := Decide(in)
			form, formF := models.FormsOf(TimeForm(Leaf{Type: String, Value: rec}), TimeForm(Leaf{Type: String, Value: liveZone}))
			if len(ds) != 1 || ds[0].ByForm == nil || formF == "" || ds[0].ByForm.Form != form || ds[0].ByForm.FormF != formF ||
				!strings.Contains(ds[0].ByForm.Why, form+" or "+formF) {
				t.Errorf("%s: %s, by form %+v; want %q or %q", c.what, oDescribe(ds), ds[0].ByForm, form, formF)
			}
			continue
		}
		var d Decision
		if c.typed {
			ds := Decide(in)
			if len(ds) != 1 {
				t.Fatalf("%s: %s; want one decision", c.what, oDescribe(ds))
			}
			d = ds[0]
		} else {
			d = oWord(t, Decide(in), rec, live)
		}
		if c.typed {
			// A typed instant Decide reads by its decoder: its form is the
			// typed one, whatever the reader made of its text.
			if d.Outcome == OutcomeValue && (d.ByForm == nil || !strings.HasPrefix(d.ByForm.Form, "typed ")) {
				t.Errorf("%s: %s, by form %+v; want a typed form beside the Value", c.what, oDescribe([]Decision{d}), d.ByForm)
			}
			continue
		}
		iValue(t, c.what, d, "mock-1")
		switch {
		case c.form == "" && d.ByForm != nil:
			t.Errorf("FALSE GREEN? %s: checked by form %+v; want none", c.what, *d.ByForm)
		case c.form != "" && (d.ByForm == nil || d.ByForm.Form != c.form || !d.ByForm.Plain() || !strings.Contains(d.ByForm.Why, "checked by its form alone")):
			t.Errorf("%s: by form %+v; want %q checked by its form alone", c.what, d.ByForm, c.form)
		}
	}
}

// An id whose bytes begin with a moment (a Mongo ObjectId: its first four
// bytes are the second it was made, a hex text; a filter's _id, a role
// binding's key) is no time the time default checks by its form, even
// bound to an earlier place learning read as a read of the clock: Decide
// keeps it a Value with no check by form, so an adapter that cannot hold
// its bind refuses it.
func TestAnIdThatBeginsWithAMomentGetsNoCheckByForm(t *testing.T) {
	const p = "body.filter._id"
	rAt := oAt.Add(900 * time.Microsecond)
	fAt := oAt.Add(time.Hour + 950*time.Microsecond)
	oid := func(at time.Time, rest string) string { return strconv.FormatInt(at.Unix(), 16) + rest }
	rec, live := oid(rAt.Add(-time.Second), "32e505659b477299"), oid(fAt.Add(-time.Second), "32e505659b4772a3")
	for _, clock := range []bool{true, false} {
		e := iSent("mock-1", rAt.Add(-500*time.Microsecond), "body.documents.0._id", String, rec, live)
		e.Seen[0].Clock = clock
		in := iCall(p, String, rec, live, rAt, fAt, iWin(rAt, fAt, 800*time.Microsecond), []Earlier{e}, nil)
		in.TimeForm = true
		d := oWord(t, Decide(in), rec, live)
		iValue(t, "an ObjectId", d, "mock-1")
		if d.ByForm != nil {
			t.Errorf("FALSE GREEN? an ObjectId bound to a place learned as a read of the clock (%v): checked by form %+v; want none", clock, *d.ByForm)
		}
	}
}

// A Value that is one word of a longer text ("since <time> ok") carries the
// word in its check by form, as a Clock in a text does (Word: its bytes and
// the hashes of the text on each side), so a replay checks that word alone
// by its form and the rest of the text as it is. Where the text around it
// changed too, the sides a replay compares are not the same in both runs:
// the Value keeps its bind and gets no check by form.
func TestAValueThatIsAWordOfATextCarriesItsWordInItsCheckByForm(t *testing.T) {
	const p = "body.note"
	rAt := oAt.Add(900 * time.Microsecond)
	fAt := oAt.Add(time.Hour + 950*time.Microsecond)
	rec, live := iMicro(rAt.Add(-600*time.Microsecond)), iMicro(fAt.Add(-610*time.Microsecond))
	for _, c := range []struct {
		what              string
		recText, liveText string
		word              bool
	}{
		{"a word of a text whose rest is the same", "since " + rec + " ok", "since " + live + " ok", true},
		{"a word of a text that changed around it", "since " + rec + " n=1", "since " + live + " n=2", false},
	} {
		e := iSent("mock-1", rAt.Add(-500*time.Microsecond), "body.createdAt", String, rec, live)
		e.Seen[0].Clock = true
		in := iCall(p, String, c.recText, c.liveText, rAt, fAt, iWin(rAt, fAt, 800*time.Microsecond), []Earlier{e}, nil)
		in.TimeForm = true
		d := oWord(t, Decide(in), rec, live)
		iValue(t, c.what, d, "mock-1")
		switch {
		case !c.word && d.ByForm != nil:
			t.Errorf("FALSE GREEN? %s: checked by form %+v; want none", c.what, *d.ByForm)
		case c.word && d.ByForm == nil:
			t.Errorf("%s: no check by form; want one at its word", c.what)
		case c.word:
			start := len("since ")
			if want := models.ClockWordOf(c.recText, start, start+len(rec)); d.ByForm.Word != want {
				t.Errorf("%s: word %+v; want %+v", c.what, d.ByForm.Word, want)
			}
		}
	}
}

// BoundTimeLearned gives a variable bound whole the time default's check by
// its form where its field is a time and both runs write it as one, an
// epoch number near its call in its run: in one form, or in two, either of
// which a replay passes (FormF). A time is typed only where both runs typed
// it. An echo, a variable bound to a part of a value, a value that is no
// time, an epoch far from its call, no window, and strict times get none.
func TestABoundTimeLearnedIsCheckedByFormOnlyWhereItIsATime(t *testing.T) {
	rAt := time.Date(2026, 11, 11, 18, 35, 46, 0, time.UTC)
	fAt := rAt.Add(time.Minute)
	w := iWin(rAt, fAt, time.Second)
	sec := func(at time.Time) string { return strconv.FormatInt(at.Unix(), 10) }
	leaf := func(v string, typ Type) Leaf { return Leaf{Path: "body.data.createdAt", Value: v, Type: typ} }
	for _, c := range []struct {
		what          string
		ln            Learned
		declared, off bool
		w             *Window
		form, formF   string
	}{
		{what: "bound to a read of the clock", ln: Learned{Kind: KindVariable, Recorded: leaf(sec(rAt), Number), Live: leaf(sec(fAt), Number), From: Place{Whole: true, Clock: true}}, w: w, form: "number 9999999999"},
		{what: "declared", ln: Learned{Kind: KindVariable, Recorded: leaf(sec(rAt), Number), Live: leaf(sec(fAt), Number), From: Place{Whole: true}}, declared: true, w: w, form: "number 9999999999"},
		{what: "no time", ln: Learned{Kind: KindVariable, Recorded: leaf(sec(rAt), Number), Live: leaf(sec(fAt), Number), From: Place{Whole: true}}, w: w},
		{what: "strict times", ln: Learned{Kind: KindVariable, Recorded: leaf(sec(rAt), Number), Live: leaf(sec(fAt), Number), From: Place{Whole: true, Clock: true}}, off: true, w: w},
		{what: "an echo", ln: Learned{Kind: KindVariable, Recorded: leaf(sec(rAt), Number), Live: leaf(sec(fAt), Number), From: Place{Whole: true, Echo: true, Clock: true}}, w: w},
		{what: "a part of a value", ln: Learned{Kind: KindVariable, Recorded: leaf(sec(rAt), Number), Live: leaf(sec(fAt), Number), From: Place{Clock: true}}, w: w},
		{what: "noise", ln: Learned{Kind: KindNoise, Recorded: leaf(sec(rAt), Number), Live: leaf(sec(fAt), Number), From: Place{Whole: true, Clock: true}}, w: w},
		{what: "two forms", ln: Learned{Kind: KindVariable, Recorded: leaf(sec(rAt), Number), Live: leaf(iEpochMs(fAt), Number), From: Place{Whole: true, Clock: true}}, w: w, form: "number 9999999999", formF: "number 9999999999999"},
		{what: "two forms, round F's far from its call", ln: Learned{Kind: KindVariable, Recorded: leaf(sec(rAt), Number), Live: leaf(iEpochMs(fAt.Add(2*epochNear)), Number), From: Place{Whole: true, Clock: true}}, w: w},
		{what: "a typed time, untyped in round F, bound to a read of the clock", ln: Learned{Kind: KindVariable, Recorded: leaf(iMs(rAt), Instant), Live: leaf(iMs(fAt), String), From: Place{Whole: true, Clock: true}}, w: w, form: "text 9999-99-99a99:99:99a", formF: "typed 9999-99-99a99:99:99a"},
		{what: "a time of day", ln: Learned{Kind: KindVariable, Recorded: leaf(rAt.Format(time.TimeOnly), String), Live: leaf(fAt.Format(time.TimeOnly), String), From: Place{Whole: true, Clock: true}}, w: w},
		{what: "a time of day recorded, an instant in round F", ln: Learned{Kind: KindVariable, Recorded: leaf(rAt.Format(time.TimeOnly), String), Live: leaf(iMs(fAt), String), From: Place{Whole: true, Clock: true}}, w: w},
		{what: "an instant recorded, a time of day in round F", ln: Learned{Kind: KindVariable, Recorded: leaf(iMs(rAt), String), Live: leaf(fAt.Format(time.TimeOnly), String), From: Place{Whole: true, Clock: true}}, w: w},
		{what: "an untyped time, typed in round F", ln: Learned{Kind: KindVariable, Recorded: leaf(iMs(rAt), String), Live: leaf(iMs(fAt), Instant), From: Place{Whole: true}}, w: w},
		{what: "far as recorded", ln: Learned{Kind: KindVariable, Recorded: leaf(sec(rAt.Add(-2*epochNear)), Number), Live: leaf(sec(fAt), Number), From: Place{Whole: true, Clock: true}}, w: w},
		{what: "a typed time, untyped in round F", ln: Learned{Kind: KindVariable, Recorded: leaf(iMs(rAt), Instant), Live: leaf(iMs(fAt), String), From: Place{Whole: true}}, w: w},
		{what: "far from its call", ln: Learned{Kind: KindVariable, Recorded: leaf(sec(rAt), Number), Live: leaf(sec(fAt.Add(2*epochNear)), Number), From: Place{Whole: true, Clock: true}}, w: w},
		{what: "no window", ln: Learned{Kind: KindVariable, Recorded: leaf(sec(rAt), Number), Live: leaf(sec(fAt), Number), From: Place{Whole: true, Clock: true}}},
		{what: "a counter", ln: Learned{Kind: KindVariable, Recorded: leaf("42", Number), Live: leaf("43", Number), From: Place{Whole: true, Clock: true}}, w: w},
		{what: "a typed time", ln: Learned{Kind: KindVariable, Recorded: leaf(iMs(rAt), Instant), Live: leaf(iMs(fAt), Instant), From: Place{Whole: true}}, w: w, form: "typed 9999-99-99a99:99:99a"},
	} {
		got := BoundTimeLearned(c.ln, c.declared, c.w, !c.off)
		switch {
		case c.form == "" && got.ByForm != nil:
			t.Errorf("FALSE GREEN? %s: checked by form %+v; want none", c.what, *got.ByForm)
		case c.form != "" && (got.ByForm == nil || got.ByForm.Form != c.form || got.ByForm.FormF != c.formF || !strings.Contains(got.ByForm.Why, "checked by its form alone")):
			t.Errorf("%s: by form %+v; want %q (%q)", c.what, got.ByForm, c.form, c.formF)
		}
		if got.Kind != c.ln.Kind {
			t.Errorf("%s: kind %v; want %v kept", c.what, got.Kind, c.ln.Kind)
		}
	}
}

// Under the time default a time whose two record runs wrote it in two forms
// (a zone offset in one where the other wrote Z) is checked by its forms
// alone: a replay passes a value written in either, with a fraction or
// without, never its range, and refuses any other form, naming both.
// keploy.yml's mock.times: strict refuses it, saying to record it again.
func TestATimeItsRunsWroteInTwoFormsPassesEither(t *testing.T) {
	form, formF := models.FormsOf(tForm, tzForm)
	o := models.ClockOffset{Form: form, FormF: formF}
	if form != tzForm || formF != tForm {
		t.Fatalf("precondition: forms %q, %q; want the lesser, %q, first", form, formF, tzForm)
	}
	for _, c := range []struct {
		what string
		live string
		pass bool
	}{
		{"the form written with Z", "2001-02-03T04:05:06.789Z", true},
		{"the form written with a zone offset", "2001-02-03T04:05:06.789+05:30", true},
		{"the form written with Z, its fraction dropped", "2001-02-03T04:05:06Z", true},
		{"the form written with a zone offset, its fraction dropped", "2001-02-03T04:05:06+05:30", true},
		{"a third form", "2001-02-03 04:05:06Z", false},
		{"no instant", "me", false},
	} {
		live := Leaf{Type: String, Value: c.live}
		ok, why := CheckClockReadForm("body.at", o, live, Span{}, false, true)
		if ok != c.pass {
			t.Errorf("%s: %q passed %v (%s); want %v", c.what, c.live, ok, why, c.pass)
		}
		if !ok && !strings.Contains(why, "learned as a time written as "+tzForm+" or "+tForm) {
			t.Errorf("%s: refusal %q; want it to name both forms", c.what, why)
		}
		if got := ReadsAsClockRead(o, live); got != c.pass {
			t.Errorf("%s: ReadsAsClockRead %v; want %v", c.what, got, c.pass)
		}
		if ok, why := CheckClockRead("body.at", o, live, Span{}, false); ok || !strings.Contains(why, "written as "+tzForm+" or "+tForm+", checked by its form alone: learned under the time default; re-record with mock.times: strict") {
			t.Errorf("%s, strict times: passed %v (%q); want refused, naming both forms and saying to record again", c.what, ok, why)
		}
	}
	if (models.ClockOffset{Form: tForm}).WrittenAs("") || o.WrittenAs("") {
		t.Errorf("FALSE GREEN? no form read as one a time is written as")
	}

	// Two learnings of one place meet with the forms both checked by, the
	// same in either order: of two forms and one of them, that one; of two
	// that share none, no one check; of a form and a range, the range.
	const epochForm, millisForm = "number 9999999999", "number 9999999999999"
	for _, c := range []struct {
		what        string
		p           models.ClockOffset
		form, formF string
	}{
		{"the same two forms", o, tzForm, tForm},
		{"the same two forms, written the other way round", models.ClockOffset{Form: tForm, FormF: tzForm}, tzForm, tForm},
		{"one of the two forms", models.ClockOffset{Form: tForm}, tForm, ""},
		{"the other of the two forms", models.ClockOffset{Form: tzForm}, tzForm, ""},
		{"one of the two forms beside another", models.ClockOffset{Form: epochForm, FormF: tForm}, tForm, ""},
		{"another form", models.ClockOffset{Form: epochForm}, models.FormApart, ""},
		{"two other forms", models.ClockOffset{Form: epochForm, FormF: millisForm}, models.FormApart, ""},
		{"two learnings apart", models.ClockOffset{Form: models.FormApart}, models.FormApart, ""},
		{"a range", models.ClockOffset{Res: time.Millisecond}, "", ""},
	} {
		if m := o.Meet(c.p); m.Form != c.form || m.FormF != c.formF || m.Empty() != (c.form == models.FormApart) {
			t.Errorf("%s: met as %+v; want form %q beside %q", c.what, m, c.form, c.formF)
		}
		if m, n := c.p.Meet(o), o.Meet(c.p); m != n {
			t.Errorf("%s, met the other way: %+v; want %+v, the same in either order", c.what, m, n)
		}
	}
	// However its learnings are grouped: two forms met with each of the two
	// alone hold no one form, as the two alone do.
	z, f := models.ClockOffset{Form: tzForm}, models.ClockOffset{Form: tForm}
	if l, r := o.Meet(z).Meet(f), o.Meet(z.Meet(f)); l.Form != models.FormApart || r != l {
		t.Errorf("grouped two ways: %+v and %+v; want both apart", l, r)
	}

	// Learning keeps both forms of a read of the clock in the span that round
	// F wrote with a zone offset, and one form of a decoder-typed time whose
	// round F value dropped its fraction (a cached time cut to the second,
	// which the clock checks refuse).
	read := cCall(cR, cFAt.Add(-50*time.Millisecond).UTC().Format("2006-01-02T15:04:05.000000-07:00"), nil, false)
	read.TimeForm = true
	if ds := Decide(read); len(ds) != 1 || ds[0].Outcome != OutcomeClock || !tTwoForms(ds[0].Clock, tForm, tzForm) {
		t.Errorf("a read in the span round F wrote with a zone offset, the time default: %s; want a time checked by both forms", oDescribe(ds))
	}
	stale := cFAt.Add(-time.Minute).UTC().Format(time.RFC3339)
	in := tTyped(cCall(cR, stale, nil, false))
	tRefused(t, "a typed time whose round F value dropped its fraction, strict times", Decide(in), RefusalNoClockRead)
	in.TimeForm = true
	if ds := Decide(in); len(ds) != 1 || ds[0].Clock == nil || ds[0].Clock.Form != "typed 9999-99-99a99:99:99a" || ds[0].Clock.FormF != "" {
		t.Errorf("a typed time whose round F value dropped its fraction, the time default: %s; want it checked by its one form", oDescribe(ds))
	}
}

// A Value bound to a place learning read as a read of the clock, an epoch
// number one of whose runs names a moment far from its call, gets no check
// by form (timeFormOf: no form there), so an adapter that cannot hold its
// bind refuses it: an epoch that far is no stamp of the call's clock.
// (TestAValueThatIsATimeCarriesItsCheckByForm: one near its calls gets one.)
func TestABoundEpochFarFromItsCallGetsNoCheckByForm(t *testing.T) {
	const p = "body.since"
	rAt := oAt.Add(900 * time.Millisecond)
	fAt := oAt.Add(time.Hour + 950*time.Millisecond)
	for _, c := range []struct {
		what      string
		rec, live time.Time
		form      bool
	}{
		{"round F's far from its call", rAt.Add(-600 * time.Millisecond), fAt.Add(2 * epochNear), false},
		{"the recorded one far from its call", rAt.Add(-2 * epochNear), fAt.Add(-610 * time.Millisecond), false},
	} {
		rec, live := iEpochMs(c.rec), iEpochMs(c.live)
		e := iSent("mock-1", rAt.Add(-500*time.Millisecond), "body.createdAt", Number, rec, live)
		e.Seen[0].Clock = true
		in := iCall(p, Number, rec, live, rAt, fAt, iWin(rAt, fAt, 800*time.Millisecond), []Earlier{e}, nil)
		in.TimeForm = true
		ds := Decide(in)
		if len(ds) != 1 {
			t.Fatalf("%s: %s; want one decision", c.what, oDescribe(ds))
		}
		d := ds[0]
		iValue(t, c.what, d, "mock-1")
		switch {
		case !c.form && d.ByForm != nil:
			t.Errorf("FALSE GREEN? %s: checked by form %+v; want none", c.what, *d.ByForm)
		case c.form && (d.ByForm == nil || d.ByForm.Form != "number 9999999999999"):
			t.Errorf("%s: by form %+v; want the epoch millisecond's form", c.what, d.ByForm)
		}
	}
}

// A value bound whole to an earlier call's leaf learning read as a read of
// the clock plus an offset (Seen.Offset, an expiry: Place.Offset) is a time
// the time default checks by its form, as one bound to a plain read is; an
// epoch number is near its call where it is near the call moved by that
// offset (an expiry two years on). One bound to a leaf learning read no
// clock at gets no check by form, nor does one far from its call and from
// its call moved by the offset.
func TestABoundEpochOfAnOffsetReadGetsItsCheckByForm(t *testing.T) {
	const p = "body.expiresAt"
	const year = 365 * 24 * time.Hour
	rAt := oAt.Add(900 * time.Millisecond)
	fAt := oAt.Add(time.Hour + 950*time.Millisecond)
	read := func(d time.Duration) *models.ClockOffset {
		return &models.ClockOffset{Min: d, Max: d + time.Second, Res: time.Second}
	}
	for _, c := range []struct {
		what string
		ttl  time.Duration
		read *models.ClockOffset
		form bool
	}{
		{"a year on, an offset read", year, read(year), true},
		{"a year on, no read", year, nil, false},
		{"two years on, an offset read of two years", 2 * year, read(2 * year), true},
		{"three years on, an offset read of a year", 3 * year, read(year), false},
		// The span moved by the offset reaches as far as its widest offset
		// does: an offset read of a year to a year and thirty days (Max).
		{"two years and twenty days on, an offset read of a year to a year and thirty days", year + 386*24*time.Hour, &models.ClockOffset{Min: year, Max: year + 30*24*time.Hour, Res: time.Second}, true},
	} {
		rec, live := iEpochMs(rAt.Add(-600*time.Millisecond).Add(c.ttl)), iEpochMs(fAt.Add(-610*time.Millisecond).Add(c.ttl))
		e := iSent("mock-1", rAt.Add(-500*time.Millisecond), "body.expiresAt", Number, rec, live)
		e.Seen[0].Offset = c.read
		in := iCall(p, Number, rec, live, rAt, fAt, iWin(rAt, fAt, 800*time.Millisecond), []Earlier{e}, nil)
		in.TimeForm = true
		ds := Decide(in)
		if len(ds) != 1 {
			t.Fatalf("%s: %s; want one decision", c.what, oDescribe(ds))
		}
		d := ds[0]
		iValue(t, c.what, d, "mock-1")
		switch {
		case !c.form && d.ByForm != nil:
			t.Errorf("FALSE GREEN? %s: checked by form %+v; want none", c.what, *d.ByForm)
		case c.form && (d.ByForm == nil || d.ByForm.Form != "number 9999999999999" || !strings.Contains(d.ByForm.Why, "plus an offset")):
			t.Errorf("%s: by form %+v; want the epoch millisecond's form, bound to a read of the clock plus an offset", c.what, d.ByForm)
		}
	}
}

// An earlier call's request leaf the learn step read as the clock plus an
// offset (MockSpec.Clocks, as Named marks it) is a place that carries that
// offset (seenPlace), which makes a value bound to it whole a time
// (boundTime); a plain read is the clock's (Place.Clock), and a leaf with no
// read makes none.
func TestAPlaceCarriesTheOffsetReadItsCallLearned(t *testing.T) {
	const f = "body.data.expiresAt"
	year := 365 * 24 * time.Hour
	at := Leaf{Path: f, Type: Number, Value: "1825985612"}
	for _, c := range []struct {
		what   string
		clocks map[string]models.ClockOffset
		why    string
	}{
		{"a read plus a year", map[string]models.ClockOffset{f: {Min: year, Max: year + time.Second, Res: time.Second}}, "where keploy learned a read of the application's clock plus an offset"},
		{"a plain read", map[string]models.ClockOffset{f: {Res: time.Second}}, "where keploy learned a read of the application's clock"},
		{"no read", nil, ""},
	} {
		e := Named(Earlier{Mock: "mock-1", Own: true, Seen: []Seen{{Side: Request, Leaf: at, Live: "1825985613"}}}, nil, c.clocks)
		p := seenPlace(e, e.Seen[0], true)
		why := boundTime(at.Path, at, at, p, false)
		if c.why == "" && why != "" || c.why != "" && !strings.HasSuffix(why, c.why) {
			t.Errorf("%s: a value bound to the place is a time %q (place offset %+v); want %q", c.what, why, p.Offset, c.why)
		}
	}
}

// A clock read whose offset or span learning proved in both runs (a TTL
// held since test begin before the strict Began strip, an offset refused by
// offsetGuard, a fine look-back/TTL refused by clockInWindow, or a plain
// read since server-test begin) stays RefusalNoClockRead under strict times
// (TimeForm: false) and settles by form under the default (TimeForm: true)
// ONLY when no earlier place holds round F's moment, has a state keploy
// cannot read, or was given by round F before the call with its view
// unstated, the leaf is not a key, and an epoch lies within epochNear.
func TestTheTimeDefaultSettlesProvenNoClockReadAndKeepsGuards(t *testing.T) {
	rBase := time.Date(2026, 11, 28, 10, 0, 10, 0, time.UTC)
	fBase := time.Date(2026, 11, 28, 11, 0, 20, 0, time.UTC)
	sec := func(ts time.Time) string { return strconv.FormatInt(ts.Unix(), 10) }

	// 1. 30-day TTL read before a call whose narrow windows have asymmetric
	// waits across a second boundary (mock-1079 refreshToken.expiration):
	// rec waits 214ms across the second turn ([30d-1.160s, 30d-0.114s]),
	// F waits 100ms inside the same second ([30d-0.200s, 30d+0.850s]).
	// Their narrow intersection [30d-0.200s, 30d-0.114s] holds no whole
	// second (o.Fine() == true), while w.sinceBegin() proves 30d
	// (SinceTestBegin); order.go then strips Began and re-runs on &own
	// (fineV5Why -> RefusalNoClockRead).
	ttl30d := func(path string, ttl time.Duration, earlier []Earlier) Input {
		rRead := rBase.Add(900 * time.Millisecond)
		fRead := fBase.Add(50 * time.Millisecond)
		rFrom, rTo := rBase.Add(1114*time.Millisecond), rBase.Add(1160*time.Millisecond)
		fFrom, fTo := fBase.Add(150*time.Millisecond), fBase.Add(200*time.Millisecond)
		w := (&Window{
			Rec: Span{From: rFrom, To: rTo, Began: rBase},
			F:   Span{From: fFrom, To: fTo, Began: fBase},
		}).ComparesOffsets()
		rec := sec(rRead.Add(ttl).Truncate(time.Second))
		live := sec(fRead.Add(ttl).Truncate(time.Second))
		in := iCall(path, Number, rec, live, rTo, fTo, w, earlier, nil)
		in.Drifts.clientTests = true
		return in
	}
	const expPath = "body.docs.msgs.0.expiration.$numberLong"
	// ttl30dAt is ttl30d's call and windows with the leaf's moments given.
	ttl30dAt := func(path string, rec, live time.Time) Input {
		in := ttl30d(path, 0, nil)
		in.Rec.Leaves[path] = Leaf{Path: path, Noise: path, Type: Number, Value: sec(rec)}
		in.Live.Leaves[path] = Leaf{Path: path, Noise: path, Type: Number, Value: sec(live)}
		return in
	}
	tStrictThenDefault(t, "30d TTL proven via SinceTestBegin", ttl30d(expPath, 30*24*time.Hour, nil), RefusalNoClockRead, true, "number 9999999999")

	// 2. guardWhy path (offsetGuard Wide refusal on a proven offset).
	t.Run("offsetGuard wide refusal", func(t *testing.T) {
		defer func(prev func(string, typedInstant, typedInstant, *Window, *time.Location) (models.ClockOffset, string, bool)) {
			clockInWindow = prev
		}(clockInWindow)
		clockInWindow = func(string, typedInstant, typedInstant, *Window, *time.Location) (models.ClockOffset, string, bool) {
			return models.ClockOffset{Min: 2 * time.Hour, Max: 3 * time.Hour, Res: time.Second, Why: "stub wide offset"}, "", true
		}
		rTo, fTo := rBase.Add(50*time.Millisecond), fBase.Add(50*time.Millisecond)
		w := iWin(rTo, fTo, 30*time.Millisecond).ComparesOffsets()
		in := iCall(expPath, Number, sec(rBase.Add(2*time.Hour+30*time.Minute)), sec(fBase.Add(2*time.Hour+30*time.Minute)), rTo, fTo, w, nil, nil)
		tStrictThenDefault(t, "offsetGuard wide", in, RefusalNoClockRead, true, "number 9999999999")
	})

	// 2b. The guard's refusal on a real reading (no stub): a time to live
	// cut to the minute in Europe/Berlin, read in the hour its clocks go
	// back (offsetFallBackWhy), written as text at the millisecond. Both
	// runs stand at one offset from their call's window, so learning read
	// the clock; strict times refuse it, the default checks its form.
	t.Run("offsetGuard fall-back refusal, real reading", func(t *testing.T) {
		ber, err := time.LoadLocation("Europe/Berlin")
		if err != nil {
			t.Skip("no Europe/Berlin zone data:", err)
		}
		const p = "body.expiresAt"
		ms := time.Millisecond
		val := func(read time.Time) string {
			return firstShowingIn(read, time.Minute, ber).Add(2 * time.Hour).UTC().Format("2006-01-02T15:04:05.000Z")
		}
		call := time.Date(2026, 10, 25, 1, 10, 7, 300e6, time.UTC)
		fcall := call.Add(FullRoundLead)
		w := (&Window{Rec: Span{From: call.Add(-100 * ms), To: call}, F: Span{From: fcall.Add(-100 * ms), To: fcall}}).ComparesOffsets()
		in := iCall(p, String, val(call.Add(-30*ms)), val(fcall.Add(-30*ms)), call, fcall, w, nil, nil)
		in.Drifts.zone = ber
		tRefused(t, "fall-back TTL, strict times", Decide(in), RefusalNoClockRead)
		in.TimeForm = true
		ds := Decide(in)
		if len(ds) != 1 || ds[0].Outcome != OutcomeClock || ds[0].Clock == nil || ds[0].Clock.Form == "" || !strings.Contains(ds[0].Line, "checked by its form alone") {
			t.Errorf("fall-back TTL, the time default: %s; want one time checked by its form", oDescribe(ds))
		}
	})

	// 3. 1s look-back in a server-test window (!clientTests, TestFrom set,
	// Began zero): clockInWindow proves the offset and returns cutWhy=fineV5Why.
	rLBFrom, rLBTo := rBase.Add(500*time.Millisecond), rBase.Add(550*time.Millisecond)
	fLBFrom, fLBTo := fBase.Add(500*time.Millisecond), fBase.Add(550*time.Millisecond)
	wLB := (&Window{
		Rec: Span{From: rLBFrom, To: rLBTo, TestFrom: rBase.Add(-5 * time.Second)},
		F:   Span{From: fLBFrom, To: fLBTo, TestFrom: fBase.Add(-5 * time.Second)},
	}).ComparesOffsets()
	inLB := iCall("body.filter.updatedAt.$gte", Number, iEpochMs(rBase.Add(-500*time.Millisecond)), iEpochMs(fBase.Add(-500*time.Millisecond)), rLBTo, fLBTo, wLB, nil, nil)
	inLB.Drifts.clientTests = false
	tStrictThenDefault(t, "1s look-back in server-test window", inLB, RefusalNoClockRead, true, "number 9999999999999")

	// 4. Plain read since server-test begin (fromTestBegin()): read after
	// TestFrom and before the call's narrow window, with different waits in
	// rec and F so no call-window offset intersects.
	rSFrom, rSTo := rBase.Add(5*time.Second), rBase.Add(5*time.Second+50*time.Millisecond)
	fSFrom, fSTo := fBase.Add(5*time.Second), fBase.Add(5*time.Second+50*time.Millisecond)
	wServer := (&Window{
		Rec: Span{From: rSFrom, To: rSTo, TestFrom: rBase},
		F:   Span{From: fSFrom, To: fSTo, TestFrom: fBase},
	}).ComparesOffsets()
	inServer := iCall("body.createdAt", Number, iEpochMs(rBase.Add(200*time.Millisecond)), iEpochMs(fBase.Add(900*time.Millisecond)), rSTo, fSTo, wServer, nil, nil)
	inServer.Drifts.clientTests = false
	tStrictThenDefault(t, "plain read since server-test begin", inServer, RefusalNoClockRead, true, "number 9999999999999")

	// 4b. Recorded-only holds (hr=true, hl=false) even past maxLinePlaces
	// settle under TimeForm: true when round F's value there is known to be
	// another.
	rec30 := sec(rBase.Add(900 * time.Millisecond).Add(30 * 24 * time.Hour).Truncate(time.Second))
	live30 := sec(fBase.Add(50 * time.Millisecond).Add(30 * 24 * time.Hour).Truncate(time.Second))
	var manyRecOnly []Earlier
	for i := 1; i <= maxLinePlaces+2; i++ {
		e := iSent("mock-"+strconv.Itoa(i), rBase.Add(time.Duration(i)*10*time.Millisecond), "body.other", Number, rec30, "170000000"+strconv.Itoa(i))
		manyRecOnly = append(manyRecOnly, e)
	}
	tStrictThenDefault(t, "proven clock with 4+ earlier places holding rec only (hl=false)", ttl30d(expPath, 30*24*time.Hour, manyRecOnly), RefusalNoClockRead, true, "number 9999999999")

	// 5. Negative guards: ALL must stay RefusalNoClockRead under TimeForm: true.
	// 5a. Hold of round F's moment past maxLinePlaces must still refuse even
	// when earlier holds in hs hold rec only.
	pastLimit := append(append([]Earlier(nil), manyRecOnly[:maxLinePlaces+1]...), iSent("mock-live-past", rBase.Add(-time.Second), "body.other", Number, rec30, live30))
	pastLimit[len(pastLimit)-1].Own, pastLimit[len(pastLimit)-1].Run = false, true
	tStrictThenDefault(t, "proven clock with round F hold past maxLinePlaces", ttl30d(expPath, 30*24*time.Hour, pastLimit), RefusalNoClockRead, false, "")

	// 5b. clockCarriedWhy: earlier other-test call sent the same TTL moment.
	rCarryTo, fCarryTo := rBase.Add(50*time.Millisecond), fBase.Add(50*time.Millisecond)
	recCarry := sec(rBase.Add(20 * time.Millisecond).Add(30 * 24 * time.Hour).Truncate(time.Second))
	liveCarry := sec(fBase.Add(20 * time.Millisecond).Add(30 * 24 * time.Hour).Truncate(time.Second))
	otherTest := iSent("mock-other", rBase.Add(-time.Second), "body.expires", Number, recCarry, liveCarry)
	otherTest.Own, otherTest.Run = false, true
	wCarry := iWin(rCarryTo, fCarryTo, 40*time.Millisecond).ComparesOffsets()
	inCarry := iCall(expPath, Number, recCarry, liveCarry, rCarryTo, fCarryTo, wCarry, []Earlier{otherTest}, nil)
	inCarry.Drifts.clientTests = true
	tStrictThenDefault(t, "clockCarriedWhy from earlier other test", inCarry, RefusalNoClockRead, false, "")

	// 5c. Key fields (_id and url.path) must stay refused under TimeForm: true.
	tStrictThenDefault(t, "proven clock at _id key", ttl30d("body.docs.msgs.0._id", 30*24*time.Hour, nil), RefusalNoClockRead, false, "")
	tStrictThenDefault(t, "proven clock at url.path key", ttl30d("url.path.2", 30*24*time.Hour, nil), RefusalNoClockRead, false, "")

	// 5d. Beyond epochNear (5-year TTL) must stay refused under TimeForm: true.
	tStrictThenDefault(t, "5-year TTL beyond epochNear", ttl30d(expPath, 5*365*24*time.Hour, nil), RefusalNoClockRead, false, "")

	// 5e. Non-clock number (1s apart across runs 1h apart, outside window).
	// Its moments (2023) lie beyond epochNear of the calls, so the time
	// default's form check alone keeps it refused; the rows after it keep
	// every moment within epochNear, so only the proof decides them.
	wNon := iWin(rBase.Add(50*time.Millisecond), fBase.Add(50*time.Millisecond), 30*time.Millisecond).ComparesOffsets()
	inNon := iCall(expPath, Number, "1700000001", "1700000002", rBase.Add(50*time.Millisecond), fBase.Add(50*time.Millisecond), wNon, nil, nil)
	tStrictThenDefault(t, "non-clock number", inNon, RefusalNoClockRead, false, "")

	// 5f. A time to live another test's clock read before this test began
	// (an in-memory cache no place holds), the gap to this call changed
	// between the runs (40s recorded, 95s in round F): no one offset from
	// the call's window, and no read since the test began, holds both runs,
	// so learning proved no read of the clock and its shape alone never
	// makes it a time.
	tStrictThenDefault(t, "cached TTL read before the test began, gap changed", ttl30dAt(expPath, rBase.Add(-40*time.Second).Add(30*24*time.Hour), fBase.Add(-95*time.Second).Add(30*24*time.Hour)), RefusalNoClockRead, false, "")

	// 5g. A server test's value read before its test began (TestFrom), the
	// gap changed between the runs: the span from the test's begin holds
	// neither run's value, so no plain read since that begin is proved.
	inPre := iCall("body.createdAt", Number, iEpochMs(rBase.Add(-30*time.Second)), iEpochMs(fBase.Add(-75*time.Second)), rSTo, fSTo, wServer, nil, nil)
	inPre.Drifts.clientTests = false
	tStrictThenDefault(t, "server-test value read before its test began", inPre, RefusalNoClockRead, false, "")

	// 5h. A server test's value after its call in both runs, at offsets the
	// runs do not share: no read since the test's begin, no one offset.
	inAfter := iCall("body.createdAt", Number, iEpochMs(rBase.Add(9*time.Second)), iEpochMs(fBase.Add(40*time.Second)), rSTo, fSTo, wServer, nil, nil)
	inAfter.Drifts.clientTests = false
	tStrictThenDefault(t, "server-test value after its call, offsets not shared", inAfter, RefusalNoClockRead, false, "")
}

// A proven clock read refused as no-clock-read (a step-5 clock+offset read
// such as a 30s millisecond-epoch lease expiry refused by clockInWindow's
// fine-unit cut, or a server-test plain read since its begin) settles by form
// under the time default even when earlier places held the recorded moment
// only (hr=true, hl=false), provided no hold holds round F's moment, has a
// state keploy cannot read, or was given by round F before the call with its
// view unstated. Strict times (TimeForm: false), holds of round F's moment
// (with or without the recorded moment, in scope or in another test, in any
// position), unknown-state holds in any scope, unstated serves before the
// call (request or answer, in scope or another test, with or without views),
// unproved offsets, and key fields all stay refused.
func TestTheTimeDefaultSettlesLeaseOffsetWithRecordedOnlyHold(t *testing.T) {
	const (
		leasePath = "body.docs.msgs.0.u.$set.until.$numberLong"
		otherPath = "body.other.until.$numberLong"
		msForm    = "number 9999999999999"
		ttl       = 30 * time.Second
	)
	rBase := time.Date(2026, 12, 2, 5, 52, 52, 750e6, time.UTC)
	fBase := rBase.Add(FullRoundLead + 75*time.Second)
	rRead, fRead := rBase.Add(5*time.Millisecond), fBase.Add(5*time.Millisecond)
	rTo, fTo := rBase.Add(20*time.Millisecond), fBase.Add(20*time.Millisecond)
	recUntil := iEpochMs(rRead.Add(ttl))
	liveUntil := iEpochMs(fRead.Add(ttl))
	fOther := iEpochMs(fBase.Add(-2 * time.Second))
	w := (&Window{
		Rec: Span{From: rBase, To: rTo, Began: rBase.Add(-5 * time.Second)},
		F:   Span{From: fBase, To: fTo, Began: fBase.Add(-5 * time.Second)},
	}).ComparesOffsets()

	leaseCall := func(path, rec, live string, earlier []Earlier, raw []Raw) Input {
		in := iCall(path, Number, rec, live, rTo, fTo, w, earlier, raw)
		in.Drifts.clientTests = true
		return in
	}
	rawReq := func(name string, at time.Time, val string, served bool) Raw {
		r := RawOf(&models.Mock{Name: name, Kind: models.PostgresV3, Spec: models.MockSpec{
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
			PostgresV3: &models.PostgresV3Spec{Type: models.PostgresV3TypeQuery, Query: &models.PostgresV3QuerySpec{
				SQLNormalized: "UPDATE leases SET until = " + val,
				Response:      &models.PostgresV3Response{CommandComplete: "UPDATE 1"},
			}},
		}}, false)
		if served {
			r = r.ServedAs(1)
		}
		return r
	}
	rawAns := func(name string, at, answered time.Time, val string) Raw {
		return RawOf(&models.Mock{Name: name, Kind: models.PostgresV3, Spec: models.MockSpec{
			ReqTimestampMock: at,
			ResTimestampMock: answered,
			PostgresV3: &models.PostgresV3Spec{Type: models.PostgresV3TypeQuery, Query: &models.PostgresV3QuerySpec{
				SQLNormalized: "SELECT until FROM leases WHERE id = 7",
				Response:      &models.PostgresV3Response{Rows: []models.PostgresV3Cells{{{Value: val}}}, CommandComplete: "SELECT 1"},
			}},
		}}, false)
	}

	// Positive 1: another test's earlier send held the recorded lease expiry
	// only (hr=true, hl=false) and round F held another value there -> strict
	// refuses no-clock-read (proving clock + 30s), default settles by ms form.
	recOnlyOther := iSent("mock-prev", rBase.Add(-time.Second), otherPath, Number, recUntil, fOther)
	recOnlyOther.Own, recOnlyOther.Run = false, true
	inRecOnly := leaseCall(leasePath, recUntil, liveUntil, []Earlier{recOnlyOther}, nil)
	if ds := Decide(inRecOnly); len(ds) != 1 || ds[0].Refusal == nil || ds[0].Refusal.Kind != RefusalNoClockRead || !strings.Contains(ds[0].Refusal.Why, "clock + 30s") {
		t.Fatalf("lease strict refusal = %s; want no-clock-read proving clock + 30s", oDescribe(ds))
	}
	tStrictThenDefault(t, "lease until = clock + 30s at ms with other-test recorded-only hold", inRecOnly, RefusalNoClockRead, true, msForm)

	// Positive 2: an in-scope send of the call's own test held the recorded
	// expiry only at millisecond resolution (no fine cut, so no step-0
	// conflict) -> default settles by ms form.
	recOnlyOwn := iSent("mock-own", rBase.Add(-time.Second), otherPath, Number, recUntil, fOther)
	tStrictThenDefault(t, "lease until = clock + 30s at ms with in-scope own recorded-only hold", leaseCall(leasePath, recUntil, liveUntil, []Earlier{recOnlyOwn}, nil), RefusalNoClockRead, true, msForm)

	// Positive 3: unserved Raw request and late unserved Raw answer holding
	// the recorded expiry only (stateNotBefore, fUnstated=true, fGave=false)
	// -> round F never gave/sent them before this call, so default settles.
	lateAt := rTo.Add(5 * time.Millisecond)
	tStrictThenDefault(t, "lease until = clock + 30s at ms with unserved Raw request holding rec only", leaseCall(leasePath, recUntil, liveUntil, nil, []Raw{rawReq("mock-unserved", rBase.Add(-time.Second), recUntil, false)}), RefusalNoClockRead, true, msForm)
	tStrictThenDefault(t, "lease until = clock + 30s at ms with unserved late Raw answer holding rec only", leaseCall(leasePath, recUntil, liveUntil, nil, []Raw{rawAns("mock-unserved-ans", rBase.Add(-time.Second), lateAt, recUntil)}), RefusalNoClockRead, true, msForm)

	// Positive 4: server-test plain read since its test's begin (!clientTests)
	// with an in-scope send holding the recorded moment only -> settles by form.
	rSFrom, rSTo := rBase.Add(5*time.Second), rBase.Add(5*time.Second+50*time.Millisecond)
	fSFrom, fSTo := fBase.Add(5*time.Second), fBase.Add(5*time.Second+50*time.Millisecond)
	wServer := (&Window{
		Rec: Span{From: rSFrom, To: rSTo, TestFrom: rBase},
		F:   Span{From: fSFrom, To: fSTo, TestFrom: fBase},
	}).ComparesOffsets()
	srvRec, srvLive := iEpochMs(rBase.Add(200*time.Millisecond)), iEpochMs(fBase.Add(900*time.Millisecond))
	srvHold := iSent("mock-srv", rBase.Add(100*time.Millisecond), "body.at", Number, srvRec, iEpochMs(fBase.Add(100*time.Millisecond)))
	inServer := iCall("body.createdAt", Number, srvRec, srvLive, rSTo, fSTo, wServer, []Earlier{srvHold}, nil)
	inServer.Drifts.clientTests = false
	tStrictThenDefault(t, "server-test plain read since begin with recorded-only hold", inServer, RefusalNoClockRead, true, msForm)

	// Negative 1: carried value — another test's place holds the moment in BOTH
	// runs (hr=true, hl=true), even though cutWhy != "" kept clockCarriedWhy
	// from clearing provedClock -> must stay refused under TimeForm: true.
	carried := iSent("mock-other", rBase.Add(-time.Second), otherPath, Number, recUntil, liveUntil)
	carried.Own, carried.Run = false, true
	tStrictThenDefault(t, "lease until = clock + 30s carried from another test in both runs", leaseCall(leasePath, recUntil, liveUntil, []Earlier{carried}, nil), RefusalNoClockRead, false, "")

	// Negative 2: hold of round F's moment alone (hr=false, hl=true) in scope,
	// in another test, and past maxLinePlaces recorded-only holds -> must stay
	// refused (guards against requiring h.hr alongside h.hl).
	hlOnlyOwn := iSent("mock-hl-own", rBase.Add(-time.Second), otherPath, Number, iEpochMs(rBase.Add(-2*time.Second)), liveUntil)
	tStrictThenDefault(t, "lease until = clock + 30s with in-scope send holding round F moment only", leaseCall(leasePath, recUntil, liveUntil, []Earlier{hlOnlyOwn}, nil), RefusalNoClockRead, false, "")
	hlOnlyOther := hlOnlyOwn
	hlOnlyOther.Own, hlOnlyOther.Run = false, true
	tStrictThenDefault(t, "lease until = clock + 30s with other-test send holding round F moment only", leaseCall(leasePath, recUntil, liveUntil, []Earlier{hlOnlyOther}, nil), RefusalNoClockRead, false, "")
	var manyRecOnly []Earlier
	for i := 0; i < maxLinePlaces+3; i++ {
		manyRecOnly = append(manyRecOnly, iSent("mock-rec-"+strconv.Itoa(i), rBase.Add(-time.Duration(i+2)*time.Second), otherPath, Number, recUntil, fOther))
	}
	tStrictThenDefault(t, "lease until = clock + 30s with round F only hold past maxLinePlaces", leaseCall(leasePath, recUntil, liveUntil, append(manyRecOnly, hlOnlyOwn), nil), RefusalNoClockRead, false, "")

	// Negative 3: unknown round-F state (same instant as the call -> stateUnknown)
	// holding rec, both in scope and in another test -> fail closed.
	unknownOwn := iSent("mock-unknown", rTo, otherPath, Number, recUntil, fOther)
	tStrictThenDefault(t, "lease until = clock + 30s with in-scope stateUnknown hold", leaseCall(leasePath, recUntil, liveUntil, []Earlier{unknownOwn}, nil), RefusalNoClockRead, false, "")
	unknownOtherReq := rawReq("mock-unknown-other", rTo, recUntil, false).OfAnotherTest()
	tStrictThenDefault(t, "lease until = clock + 30s with other-test stateUnknown request hold", leaseCall(leasePath, recUntil, liveUntil, nil, []Raw{unknownOtherReq}), RefusalNoClockRead, false, "")

	// Negative 4: earlier Raw served before the call in round F with unstated
	// F view (fUnstated=true, fGave=true) holding rec across stateBefore request,
	// late stateNotBefore answer (in scope and another test), and late answer
	// served changed with views (fMay=false) -> fail closed.
	tStrictThenDefault(t, "lease until = clock + 30s with served unstated Raw request hold", leaseCall(leasePath, recUntil, liveUntil, nil, []Raw{rawReq("mock-unstated", rBase.Add(-time.Second), recUntil, true)}), RefusalNoClockRead, false, "")
	lateUnstatedOwn := rawAns("mock-late-own", rBase.Add(-time.Second), lateAt, recUntil).ServedAs(1)
	tStrictThenDefault(t, "lease until = clock + 30s with late answer served unstated in scope", leaseCall(leasePath, recUntil, liveUntil, nil, []Raw{lateUnstatedOwn}), RefusalNoClockRead, false, "")
	lateUnstatedOther := rawAns("mock-late-other", rBase.Add(-time.Second), lateAt, recUntil).ServedAs(1).OfAnotherTest()
	tStrictThenDefault(t, "lease until = clock + 30s with late answer served unstated in another test", leaseCall(leasePath, recUntil, liveUntil, nil, []Raw{lateUnstatedOther}), RefusalNoClockRead, false, "")
	lateChangedViews := rawAns("mock-late-views", rBase.Add(-time.Second), lateAt, recUntil).ServedAs(1).ServedChanged(
		rawAns("mock-late-views", rBase.Add(-time.Second), lateAt, recUntil),
		rawAns("mock-late-views", rBase.Add(-time.Second), lateAt, liveUntil),
	)
	tStrictThenDefault(t, "lease until = clock + 30s with late answer served changed with views", leaseCall(leasePath, recUntil, liveUntil, nil, []Raw{lateChangedViews}), RefusalNoClockRead, false, "")

	// Negative 5: a refusing hold placed before (or between) recorded-only
	// holds must still refuse (guards against checking only the first or last
	// hold, or overwriting a loop verdict instead of returning on any refusing
	// hold).
	unservedAfter := rawReq("mock-unserved-after", rBase.Add(-time.Second), recUntil, false)
	tStrictThenDefault(t, "lease until = clock + 30s with round F only send before recorded-only send", leaseCall(leasePath, recUntil, liveUntil, []Earlier{hlOnlyOwn, recOnlyOwn}, nil), RefusalNoClockRead, false, "")
	tStrictThenDefault(t, "lease until = clock + 30s with round F only send between recorded-only sends", leaseCall(leasePath, recUntil, liveUntil, []Earlier{recOnlyOwn, hlOnlyOwn, recOnlyOther}, nil), RefusalNoClockRead, false, "")
	tStrictThenDefault(t, "lease until = clock + 30s with stateUnknown send before recorded-only send", leaseCall(leasePath, recUntil, liveUntil, []Earlier{unknownOwn, recOnlyOwn}, nil), RefusalNoClockRead, false, "")
	tStrictThenDefault(t, "lease until = clock + 30s with round F only send before unserved recorded-only request", leaseCall(leasePath, recUntil, liveUntil, []Earlier{hlOnlyOwn}, []Raw{unservedAfter}), RefusalNoClockRead, false, "")
	tStrictThenDefault(t, "lease until = clock + 30s with late answer served unstated before unserved recorded-only request", leaseCall(leasePath, recUntil, liveUntil, nil, []Raw{lateUnstatedOwn, unservedAfter}), RefusalNoClockRead, false, "")

	// Negative 6: no clock + offset proof (wrong or arbitrary offset in F ->
	// provedClock == false) -> must stay refused with or without earlier holds.
	unprovedLive := iEpochMs(fRead.Add(90 * time.Second))
	tStrictThenDefault(t, "unproved future ms timestamp, no earlier holds", leaseCall(leasePath, recUntil, unprovedLive, nil, nil), RefusalNoClockRead, false, "")
	tStrictThenDefault(t, "unproved future ms timestamp, recorded-only hold", leaseCall(leasePath, recUntil, unprovedLive, []Earlier{recOnlyOther}, nil), RefusalNoClockRead, false, "")
	for _, d := range []time.Duration{0, 29 * time.Second, 31 * time.Second, 60 * time.Second} {
		tStrictThenDefault(t, "wrong offset in F ("+d.String()+") with recorded-only hold", leaseCall(leasePath, recUntil, iEpochMs(fRead.Add(d)), []Earlier{recOnlyOther}, nil), RefusalNoClockRead, false, "")
	}

	// Negative 7: key fields (_id, url.path) stay refused even with provedClock
	// and recorded-only hold.
	tStrictThenDefault(t, "lease offset at _id key with recorded-only hold", leaseCall("body.docs.msgs.0._id", recUntil, liveUntil, []Earlier{recOnlyOther}, nil), RefusalNoClockRead, false, "")
	tStrictThenDefault(t, "lease offset at url.path key with recorded-only hold", leaseCall("url.path.2", recUntil, liveUntil, []Earlier{recOnlyOther}, nil), RefusalNoClockRead, false, "")
}

// holdsLiveOrUnknown allows a recorded-only hold (not an unstated serve) to
// settle only at the two known place states (stateBefore, stateNotBefore); any
// other placeState value (the zero value, stateUnknown, or a future state)
// must fail closed.
func TestHoldsLiveOrUnknownFailsClosedOnUnreadStates(t *testing.T) {
	for _, st := range []placeState{0, stateUnknown, stateUnknown + 1, 255} {
		if !holdsLiveOrUnknown([]instantHold{{p: evPlace{state: st}, hr: true}}) {
			t.Errorf("state %d: recorded-only hold of an unread state settled; want it to fail closed", st)
		}
	}
	for _, st := range []placeState{stateBefore, stateNotBefore} {
		if holdsLiveOrUnknown([]instantHold{{p: evPlace{state: st}, hr: true}}) {
			t.Errorf("state %d: recorded-only hold of a known state refused; want it to settle", st)
		}
		if holdsLiveOrUnknown([]instantHold{{p: evPlace{state: st}, hr: true, coarseR: true, hl: true, coarseL: true}}) {
			t.Errorf("state %d: coarser-only hold in both runs of a known state refused; want it to settle", st)
		}
		if holdsLiveOrUnknown([]instantHold{{p: evPlace{state: st}, hr: false, hl: true, coarseL: true}}) {
			t.Errorf("state %d: round-F-only coarser hold of a known state refused; want it to settle", st)
		}
		if !holdsLiveOrUnknown([]instantHold{{p: evPlace{state: st}, hr: true, coarseR: false, hl: true, coarseL: true}}) {
			t.Errorf("state %d: non-coarse R hold with coarser-only F hold settled; want it to fail closed", st)
		}
		if !holdsLiveOrUnknown([]instantHold{{p: evPlace{state: st}, hr: true, coarseR: true, hl: true, coarseL: false}}) {
			t.Errorf("state %d: non-coarse round F hold of a known state settled; want it to refuse", st)
		}
	}
	for _, st := range []placeState{0, stateUnknown, stateUnknown + 1, 255} {
		if !holdsLiveOrUnknown([]instantHold{{p: evPlace{state: st}, hr: true, coarseR: true, hl: true, coarseL: true}}) {
			t.Errorf("state %d: coarser-only round F hold of an unread state settled; want it to fail closed", st)
		}
	}
	if !holdsLiveOrUnknown([]instantHold{{p: evPlace{state: stateBefore, fUnstated: true, fGave: true}, hr: true, coarseR: true, hl: true, coarseL: true}}) {
		t.Errorf("coarser-only round F hold with unstated serve settled; want it to fail closed")
	}
	if !holdsLiveOrUnknown([]instantHold{
		{p: evPlace{state: stateBefore}, hr: true, coarseR: true, hl: true, coarseL: true},
		{p: evPlace{state: stateBefore}, hr: true, coarseR: true, hl: true, coarseL: false},
	}) {
		t.Errorf("coarser-only hold followed by non-coarse hold settled; want it to fail closed")
	}
	if !holdsLiveOrUnknown([]instantHold{
		{p: evPlace{state: stateBefore}, hr: true, coarseR: true, hl: true, coarseL: true},
		{p: evPlace{state: stateUnknown}, hr: true},
	}) {
		t.Errorf("coarser-only hold followed by stateUnknown hold settled; want it to fail closed")
	}
}

// TestScanUncoveredDigitsRejectsPartialOverlap pins that a digit run only
// partially overlapping a keyed instant span is never treated as covered.
func TestScanUncoveredDigitsRejectsPartialOverlap(t *testing.T) {
	for _, tc := range []struct {
		what string
		u    string
		span instant
		want string
	}{
		{"right-side partial overlap", "2026-12-03120257", instant{start: 0, end: 10, keyed: true}, "03120257"},
		{"left-side partial overlap", "992026-12-03", instant{start: 2, end: 12, keyed: true}, "992026"},
	} {
		var seen []string
		scanUncoveredDigits(tc.u, []instant{tc.span}, func(run string) bool {
			seen = append(seen, run)
			return false
		})
		if len(seen) != 1 || seen[0] != tc.want {
			t.Fatalf("%s: uncovered runs = %v, want [%s]", tc.what, seen, tc.want)
		}
	}
}

// TestHasSubUnitDigitsFailsClosedOnEmptyTargets pins that an empty target set
// fails closed rather than granting coarseL.
func TestHasSubUnitDigitsFailsClosedOnEmptyTargets(t *testing.T) {
	var x readerIndex
	rt := x.text("2026-12-03")
	matched, read := rt.hasSubUnitDigits(nil, 24*time.Hour, nil)
	if !read || !matched {
		t.Fatalf("hasSubUnitDigits(nil) = (%v, %v), want (true, true)", matched, read)
	}
}

// TestExactRecordedHoldBesideCoarseLiveStampStaysConflict pins that an earlier
// in-scope place holding the recorded value at a fine cut (ns) stays a step-0
// conflict (never settling by form under the time default) even when round F's
// text there carries an unrelated same-day date or whole-hour stamp.
func TestExactRecordedHoldBesideCoarseLiveStampStaysConflict(t *testing.T) {
	rBase := time.Date(2026, 12, 3, 16, 0, 0, 0, time.UTC)
	day := rBase.Format("2006-01-02")
	hourDate := rBase.Format("Mon, 02 Jan 2006 15:04:05 GMT")
	lrAt := rBase.Add(10*time.Minute + 300*time.Millisecond)
	lfAt := rBase.Add(50*time.Minute + 800*time.Millisecond)
	lr := strconv.FormatInt(lrAt.Add(-2*time.Second-5*time.Millisecond-123456*time.Nanosecond).UnixNano(), 10)
	lf := strconv.FormatInt(lfAt.Add(-2*time.Second-7*time.Millisecond-654321*time.Nanosecond).UnixNano(), 10)
	other := strconv.FormatInt(rBase.Add(-3*time.Hour-17*time.Millisecond-4321*time.Nanosecond).UnixNano(), 10)
	mkPg := func(mock, word string) *models.Mock {
		return &models.Mock{Name: mock, Kind: models.PostgresV3, Spec: models.MockSpec{
			ReqTimestampMock: lrAt.Add(-3 * time.Second), ResTimestampMock: lrAt.Add(-2900 * time.Millisecond),
			PostgresV3: &models.PostgresV3Spec{Type: models.PostgresV3TypeQuery, Query: &models.PostgresV3QuerySpec{
				SQLNormalized: "SELECT lease FROM locks WHERE id = 7",
				Response:      &models.PostgresV3Response{Rows: []models.PostgresV3Cells{{{Value: word}}}, CommandComplete: "SELECT 1"},
			}},
		}}
	}
	changed := func(mock, rec, live string) Raw {
		return RawOf(mkPg(mock, rec), true).ServedAs(1).ServedLive(RawOf(mkPg(mock, live), true))
	}
	mkHTTP := func(mock, body string) *models.Mock {
		return &models.Mock{Name: mock, Kind: models.HTTP, Spec: models.MockSpec{
			HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://api.local/lease"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "application/json"}, Body: body},
			ReqTimestampMock: lrAt.Add(-3 * time.Second), ResTimestampMock: lrAt.Add(-2900 * time.Millisecond),
		}}
	}
	changedHTTP := func(mock, rec, live string) Raw {
		return RawOf(mkHTTP(mock, rec), true).ServedAs(1).ServedLive(RawOf(mkHTTP(mock, live), true))
	}
	send := func(mock, rec, live string) Earlier {
		at := lrAt.Add(-3 * time.Second)
		return Earlier{Mock: mock, At: at, Own: true, Payload: oPayload(mock, at),
			Seen: []Seen{{Side: Request, Leaf: oText("body.lease", rec), Live: live}}}
	}
	call := func(e []Earlier, raw []Raw) Input {
		return iCall("body.filter.dirtyAt.$lte", Number, lr, lf, lrAt, lfAt, iWin(lrAt, lfAt, 2500*time.Millisecond), e, raw)
	}
	for _, tc := range []struct {
		what string
		in   Input
		want RefusalKind
	}{
		{"changed answer {t:R} -> {t:other} with same-day stamp",
			call(nil, []Raw{changed("mock-cf-a1", `{"t":`+lr+`,"day":"`+day+`"}`, `{"t":`+other+`,"day":"`+day+`"}`)}), RefusalConflict},
		{"changed answer {t:R} -> {} with same-day stamp",
			call(nil, []Raw{changed("mock-cf-a2", `{"t":`+lr+`,"day":"`+day+`"}`, `{"day":"`+day+`"}`)}), RefusalConflict},
		{"changed answer {t:R} -> {t:other} with whole-hour HTTP date stamp",
			call(nil, []Raw{changed("mock-cf-a3", `{"t":`+lr+`,"d":"`+hourDate+`"}`, `{"t":`+other+`,"d":"`+hourDate+`"}`)}), RefusalConflict},
		{"in-scope send at=R -> at=other with same-day stamp",
			call([]Earlier{send("mock-cf-s1", "day="+day+" at="+lr, "day="+day+" at="+other)}, nil), RefusalConflict},
		{"in-scope send at=R -> at=0 with same-day stamp in F only",
			call([]Earlier{send("mock-cf-s2", "at="+lr, "day="+day+" at=0")}, nil), RefusalConflict},
		{"unchanged answer {t:R} with same-day stamp",
			call(nil, []Raw{changed("mock-cf-a4", `{"t":`+lr+`,"day":"`+day+`"}`, `{"t":`+lr+`,"day":"`+day+`"}`)}), RefusalConflict},
		{"raw HTTP 200 changed answer {t:R} -> {t:other} with same-day stamp",
			call(nil, []Raw{changedHTTP("mock-cf-http", `{"t":`+lr+`,"day":"`+day+`"}`, `{"t":`+other+`,"day":"`+day+`"}`)}), RefusalConflict},
		{"in-scope send at=R -> at=other with same-day stamp and 4-digit id",
			call([]Earlier{send("mock-cf-s3", "day="+day+" id=8080 at="+lr, "day="+day+" id=8080 at="+other)}, nil), RefusalConflict},
	} {
		tStrictThenDefault(t, tc.what, tc.in, tc.want, false, "")
	}
}

// A proven clock read refused as no-clock-read (such as a millisecond-epoch
// 30s lease expiry) settles by form under the time default when an earlier
// stated place holds round F's moment solely via a coarser unit covering it
// (such as a 24h UTC date or a whole hour in a startup request). Strict times,
// equal- or finer-resolution holds (including in another format or inside a
// decoded/escaped form), unknown-state holds, unstated serves, unproved
// offsets, and key fields all stay refused.
func TestTheTimeDefaultSettlesLeaseOffsetWithCoarserLiveHold(t *testing.T) {
	const (
		leasePath = "body.docs.msgs.0.u.$set.until.$numberLong"
		otherPath = "body.other.key"
		msForm    = "number 9999999999999"
		ttl       = 30 * time.Second
	)
	rBase := time.Date(2026, 12, 3, 12, 0, 10, 750e6, time.UTC)
	fBase := rBase.Add(FullRoundLead + 75*time.Second)
	rRead, fRead := rBase.Add(5*time.Millisecond), fBase.Add(5*time.Millisecond)
	rTo, fTo := rBase.Add(20*time.Millisecond), fBase.Add(20*time.Millisecond)
	rUntilAt, fUntilAt := rRead.Add(ttl), fRead.Add(ttl)
	recUntil, liveUntil := iEpochMs(rUntilAt), iEpochMs(fUntilAt)
	w := (&Window{
		Rec: Span{From: rBase, To: rTo, Began: rBase.Add(-5 * time.Second)},
		F:   Span{From: fBase, To: fTo, Began: fBase.Add(-5 * time.Second)},
	}).ComparesOffsets()

	leaseCall := func(path, rec, live string, earlier []Earlier, raw []Raw) Input {
		in := iCall(path, Number, rec, live, rTo, fTo, w, earlier, raw)
		in.Drifts.clientTests = true
		return in
	}
	startupReq := func(name string, at time.Time, text string, stated bool) Raw {
		r := RawOf(&models.Mock{Name: name, Kind: models.PostgresV3, Spec: models.MockSpec{
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
			PostgresV3: &models.PostgresV3Spec{Type: models.PostgresV3TypeQuery, Query: &models.PostgresV3QuerySpec{
				SQLNormalized: "INSERT INTO locks (id) VALUES ('" + text + "')",
				Response:      &models.PostgresV3Response{CommandComplete: "INSERT 1"},
			}},
		}}, false).ServedAs(1).ServedBeforeTheTest()
		if stated {
			r = r.ServedAsRecorded()
		}
		return r
	}

	// Positive 1: earlier stated startup request holds today's 24h UTC date
	// inside a key string ("lease:2026-12-03T12"), which covers both R and F
	// solely as a coarser unit (coarseL=true) -> strict refuses, default settles.
	startupDate := startupReq("mock-startup-date", rBase.Add(-time.Minute), "lease:2026-12-03T12", true)
	tStrictThenDefault(t, "lease until = clock + 30s at ms with stated startup 24h date hold", leaseCall(leasePath, recUntil, liveUntil, nil, []Raw{startupDate}), RefusalNoClockRead, true, msForm)

	// Positive 2: earlier in-scope send holding a plain 24h date string in both
	// runs -> strict refuses, default settles.
	dateSend := iSent("mock-date", rBase.Add(-time.Second), otherPath, String, "2026-12-03", "2026-12-03")
	tStrictThenDefault(t, "lease until = clock + 30s at ms with in-scope 24h date send", leaseCall(leasePath, recUntil, liveUntil, []Earlier{dateSend}, nil), RefusalNoClockRead, true, msForm)

	// Positive 3: earlier stated startup request holding a whole UTC hour
	// covering both R and F -> strict refuses, default settles.
	startupHour := startupReq("mock-startup-hour", rBase.Add(-time.Minute), "2026-12-03T12:00:00Z", true)
	tStrictThenDefault(t, "lease until = clock + 30s at ms with stated startup 1h hold", leaseCall(leasePath, recUntil, liveUntil, nil, []Raw{startupHour}), RefusalNoClockRead, true, msForm)

	// Positive 4: earlier stated send holding a 24h date beside an unrelated
	// small integer -> strict refuses, default settles.
	dateWithUnrelated := iSent("mock-date-num", rBase.Add(-time.Second), otherPath, String, "day=2026-12-03 n=7", "day=2026-12-03 n=7")
	tStrictThenDefault(t, "lease until = clock + 30s at ms with 24h date and unrelated number", leaseCall(leasePath, recUntil, liveUntil, []Earlier{dateWithUnrelated}, nil), RefusalNoClockRead, true, msForm)

	// Positive 5 & ordering negatives: two coarse date sends still settle, while
	// any refusing hold (non-coarse live hold or unknown-state hold) positioned
	// before, after, or between coarse holds still refuses.
	dateSendEarlier := iSent("mock-date-early", rBase.Add(-3*time.Second), "body.other.day0", String, "2026-12-03", "2026-12-03")
	dateSendMid := iSent("mock-date-mid", rBase.Add(-2*time.Second), "body.other.day1", String, "2026-12-03", "2026-12-03")
	sameMsRFCLater := iSent("mock-same-ms-later", rBase.Add(-time.Second), "body.other.at", String, iMs(rBase.Add(-2*time.Second)), iMs(fUntilAt))
	sameMsRFCEarlier := iSent("mock-same-ms-early", rBase.Add(-2*time.Second), "body.other.at", String, iMs(rBase.Add(-2*time.Second)), iMs(fUntilAt))
	unknownDateOrder := iSent("mock-unk-date-order", rTo, "body.other.later", String, "2026-12-03", "2026-12-03")
	tStrictThenDefault(t, "two coarse date sends settle", leaseCall(leasePath, recUntil, liveUntil, []Earlier{dateSendEarlier, dateSendMid}, nil), RefusalNoClockRead, true, msForm)
	tStrictThenDefault(t, "coarse date send earlier than exact 1ms live send", leaseCall(leasePath, recUntil, liveUntil, []Earlier{dateSendMid, sameMsRFCLater}, nil), RefusalNoClockRead, false, "")
	tStrictThenDefault(t, "exact 1ms live send earlier than coarse date send", leaseCall(leasePath, recUntil, liveUntil, []Earlier{sameMsRFCEarlier, dateSend}, nil), RefusalNoClockRead, false, "")
	tStrictThenDefault(t, "coarse, exact, coarse sends", leaseCall(leasePath, recUntil, liveUntil, []Earlier{dateSendEarlier, sameMsRFCEarlier, dateSend}, nil), RefusalNoClockRead, false, "")
	tStrictThenDefault(t, "coarse date send earlier than unknown-state coarse date send", leaseCall(leasePath, recUntil, liveUntil, []Earlier{dateSendMid, unknownDateOrder}, nil), RefusalNoClockRead, false, "")

	// Negative 1: earlier stated send holding round F's exact 1ms moment in
	// another format (RFC3339, h.key == m.key -> coarseL=false) -> must refuse.
	sameMsRFC := iSent("mock-same-ms", rBase.Add(-time.Second), otherPath, String, iMs(rBase.Add(-2*time.Second)), iMs(fUntilAt))
	tStrictThenDefault(t, "lease until = clock + 30s at ms with equal-resolution 1ms RFC3339 live hold", leaseCall(leasePath, recUntil, liveUntil, []Earlier{sameMsRFC}, nil), RefusalNoClockRead, false, "")

	// Negative 2 & 3: proven 1s-resolution offset (30d TTL via SinceTestBegin,
	// fineV5Why) with equal-resolution 1s RFC3339 live hold (coarseL=false) and
	// finer 1ms RFC3339 live hold (cuts via !finer -> coarseL=false) -> both
	// must refuse.
	rSecBase := rBase.Truncate(time.Second)
	fSecBase := fBase.Truncate(time.Second)
	rSecFrom, rSecTo := rSecBase.Add(1114*time.Millisecond), rSecBase.Add(1160*time.Millisecond)
	fSecFrom, fSecTo := fSecBase.Add(150*time.Millisecond), fSecBase.Add(200*time.Millisecond)
	wSec := (&Window{
		Rec: Span{From: rSecFrom, To: rSecTo, Began: rSecBase},
		F:   Span{From: fSecFrom, To: fSecTo, Began: fSecBase},
	}).ComparesOffsets()
	rExp := rSecBase.Add(900 * time.Millisecond).Add(30 * 24 * time.Hour).Truncate(time.Second)
	fExp := fSecBase.Add(50 * time.Millisecond).Add(30 * 24 * time.Hour).Truncate(time.Second)
	secCall := func(earlier []Earlier) Input {
		in := iCall("body.docs.msgs.0.expiration.$numberLong", Number, strconv.FormatInt(rExp.Unix(), 10), strconv.FormatInt(fExp.Unix(), 10), rSecTo, fSecTo, wSec, earlier, nil)
		in.Drifts.clientTests = true
		return in
	}
	equalSecHold := iSent("mock-eq-sec", rSecBase.Add(10*time.Millisecond), otherPath, String, "2020-01-01T00:00:00Z", fExp.UTC().Format(time.RFC3339))
	tStrictThenDefault(t, "1s offset with equal-resolution 1s RFC3339 live hold", secCall([]Earlier{equalSecHold}), RefusalNoClockRead, false, "")
	finerMsHold := iSent("mock-finer-ms", rSecBase.Add(10*time.Millisecond), otherPath, String, "2020-01-01T00:00:00.000Z", iMs(fExp.Add(456*time.Millisecond)))
	tStrictThenDefault(t, "1s offset with finer 1ms RFC3339 live hold", secCall([]Earlier{finerMsHold}), RefusalNoClockRead, false, "")
	roundedMsHold := iSent("mock-round-ms", rSecBase.Add(10*time.Millisecond), otherPath, String, "2020-01-01T00:00:00.000Z", iMs(fExp.Add(-400*time.Millisecond)))
	tStrictThenDefault(t, "1s offset with 1ms live hold rounding to it", secCall([]Earlier{roundedMsHold}), RefusalNoClockRead, false, "")
	roundedMsWithDate := iSent("mock-round-ms-date", rSecBase.Add(10*time.Millisecond), otherPath, String, "day 2020-01-01", "day "+fExp.UTC().Format("2006-01-02")+" at "+iMs(fExp.Add(-400*time.Millisecond)))
	tStrictThenDefault(t, "1s offset with 24h date plus 1ms live hold rounding to it", secCall([]Earlier{roundedMsWithDate}), RefusalNoClockRead, false, "")

	// Negative 4: earlier stated send holding a 24h date AND a percent-escaped
	// RFC3339 or JWT-encoded exact match of round F's 1ms moment (matched via
	// rawExtra) -> coarseL must be false, must stay refused.
	escapedLive := strings.ReplaceAll(iMs(fUntilAt), ":", "%3A")
	mixedEscaped := iSent("mock-escaped-ms", rBase.Add(-time.Second), otherPath, String, "lease:2026-12-03T12", "lease:2026-12-03T12&at="+escapedLive)
	tStrictThenDefault(t, "lease until = clock + 30s at ms with 24h date plus escaped exact 1ms live hold", leaseCall(leasePath, recUntil, liveUntil, []Earlier{mixedEscaped}, nil), RefusalNoClockRead, false, "")
	jwtLive := claimsToken(base64.RawURLEncoding, `{"until":`+liveUntil+`}`, claimSigA)
	mixedJWT := iSent("mock-jwt-ms", rBase.Add(-time.Second), otherPath, String, "lease:2026-12-03T12", "lease:2026-12-03T12 "+jwtLive)
	tStrictThenDefault(t, "lease until = clock + 30s at ms with 24h date plus JWT exact 1ms live hold", leaseCall(leasePath, recUntil, liveUntil, []Earlier{mixedJWT}, nil), RefusalNoClockRead, false, "")

	// Negative 5: stateUnknown even when coarseL is true -> must refuse.
	unknownDate := iSent("mock-unk-date", rTo, otherPath, String, "2026-12-03", "2026-12-03")
	tStrictThenDefault(t, "lease until = clock + 30s at ms with stateUnknown 24h date hold", leaseCall(leasePath, recUntil, liveUntil, []Earlier{unknownDate}, nil), RefusalNoClockRead, false, "")

	// Negative 6: fUnstated && fGave even when coarseL is true -> must refuse.
	unstatedDate := startupReq("mock-unstated-date", rBase.Add(-time.Minute), "lease:2026-12-03T12", false)
	tStrictThenDefault(t, "lease until = clock + 30s at ms with unstated served startup 24h date hold", leaseCall(leasePath, recUntil, liveUntil, nil, []Raw{unstatedDate}), RefusalNoClockRead, false, "")

	// Negative 7: provedClock == false even with coarseL == true -> must refuse.
	tStrictThenDefault(t, "unproved future ms timestamp with stated startup 24h date hold", leaseCall(leasePath, recUntil, iEpochMs(fRead.Add(90*time.Second)), nil, []Raw{startupDate}), RefusalNoClockRead, false, "")

	// Negative 8: key fields (_id, url.path) stay refused even with coarseL == true.
	tStrictThenDefault(t, "lease offset at _id key with stated startup 24h date hold", leaseCall("body.docs.msgs.0._id", recUntil, liveUntil, nil, []Raw{startupDate}), RefusalNoClockRead, false, "")
	tStrictThenDefault(t, "lease offset at url.path key with stated startup 24h date hold", leaseCall("url.path.2", recUntil, liveUntil, nil, []Raw{startupDate}), RefusalNoClockRead, false, "")

	// Negative 9: partly-read exact holds — an earlier place (send or answer)
	// whose live text holds round F's exact moment with only the date parsed as
	// an instant and the sub-unit part written in an unparsed format, split
	// across fields, compact digits, in the application's zone, or inside a
	// decoded form -> must NOT be called coarser-only and must stay refused.
	ansRow := func(name, word string) Raw {
		return RawOf(&models.Mock{Name: name, Kind: models.PostgresV3, Spec: models.MockSpec{
			ReqTimestampMock: rBase.Add(-time.Second), ResTimestampMock: rBase.Add(-time.Second + time.Millisecond),
			PostgresV3: &models.PostgresV3Spec{Type: models.PostgresV3TypeQuery, Query: &models.PostgresV3QuerySpec{
				SQLNormalized: "SELECT lease FROM locks WHERE id = 7",
				Response:      &models.PostgresV3Response{Rows: []models.PostgresV3Cells{{{Value: word}}}, CommandComplete: "SELECT 1"},
			}},
		}}, false)
	}
	otherAt := rBase.Add(-2 * time.Hour)
	for _, tc := range []struct {
		what   string
		layout string
		answer bool
	}{
		{"send: date + 12h02m57s.300", "2006-01-02 15h04m05s.000", false},
		{"answer: date + 12h02m57s.300", "2006-01-02 15h04m05s.000", true},
		{"send: date + dotted time 12.02.57,300", "2006-01-02 15.04.05,000", false},
		{"answer: date + dotted time 12.02.57,300", "2006-01-02 15.04.05,000", true},
		{"send: JSON date and time fields", `{"day":"2006-01-02","time":"150405.000"}`, false},
		{"answer: JSON date and time fields", `{"day":"2006-01-02","time":"150405.000"}`, true},
		{"send: date + compact time", "2006-01-02 150405000", false},
		{"send: date + time of day with comma fraction", "2006-01-02T15:04:05,000Z", false},
	} {
		rec := otherAt.UTC().Format(tc.layout)
		live := fUntilAt.UTC().Format(tc.layout)
		var in Input
		if tc.answer {
			in = leaseCall(leasePath, recUntil, liveUntil, nil, []Raw{ansRow("mock-part-ans", rec).ServedAs(1).ServedLive(ansRow("mock-part-ans", live))})
		} else {
			in = leaseCall(leasePath, recUntil, liveUntil, []Earlier{iSent("mock-part-send", rBase.Add(-time.Second), otherPath, String, rec, live)}, nil)
		}
		tStrictThenDefault(t, tc.what, in, RefusalNoClockRead, false, "")
	}
	// Sub-unit time written in the application's zone (IST) beside a UTC date.
	istUnparsed := iSent("mock-ist-part", rBase.Add(-time.Second), otherPath, String,
		otherAt.In(ist).Format("2006-01-02 15h04m"), fUntilAt.In(ist).Format("2006-01-02 15h04m"))
	inIST := leaseCall(leasePath, recUntil, liveUntil, []Earlier{istUnparsed}, nil)
	inIST.Drifts.zone = ist
	tStrictThenDefault(t, "send: date + app-zone unparsed hour/minute", inIST, RefusalNoClockRead, false, "")
	// Wall clock of no zone read in the application's zone (IST): an earlier
	// live send holding a 24h date plus round F's exact instant written in UTC
	// is non-coarser via inZone -> must stay refused.
	wall := func(at time.Time) string { return at.In(ist).Format("2006-01-02T15:04:05.000") }
	utcBesideDate := iSent("mock-utc-beside-date", rBase.Add(-time.Second), otherPath, String,
		"day=2026-12-03 at="+iMs(otherAt), "day=2026-12-03 at="+iMs(fUntilAt))
	inWallUTC := iCall("body.docs.msgs.0.u.$set.untilLocal", String, wall(rUntilAt), wall(fUntilAt), rTo, fTo, w, []Earlier{utcBesideDate}, nil)
	inWallUTC.Drifts.clientTests = true
	inWallUTC.Drifts.zone = ist
	tStrictThenDefault(t, "wall clock in app zone with 24h date plus UTC exact live hold", inWallUTC, RefusalNoClockRead, false, "")
	// Unparsed time inside a base64-encoded form beside a raw 24h date.
	b64Part := base64.StdEncoding.EncodeToString([]byte(fUntilAt.UTC().Format("15h04m05s.000")))
	b64Other := base64.StdEncoding.EncodeToString([]byte(otherAt.UTC().Format("15h04m05s.000")))
	inB64Part := leaseCall(leasePath, recUntil, liveUntil, []Earlier{
		iSent("mock-b64-part", rBase.Add(-time.Second), otherPath, String, "day=2026-12-03 blob="+b64Other, "day=2026-12-03 blob="+b64Part),
	}, nil)
	tStrictThenDefault(t, "send: raw date + base64 unparsed sub-unit time", inB64Part, RefusalNoClockRead, false, "")
	// Unpadded single-digit multi-part time ("1h2m3s") at 01:02:03.
	rEarlyBase := time.Date(2026, 12, 3, 0, 59, 10, 750e6, time.UTC)
	fEarlyBase := rEarlyBase.Add(FullRoundLead + 20*time.Second)
	rEarlyRead, fEarlyRead := rEarlyBase.Add(5*time.Millisecond), fEarlyBase.Add(5*time.Millisecond)
	rEarlyTo, fEarlyTo := rEarlyBase.Add(20*time.Millisecond), fEarlyBase.Add(20*time.Millisecond)
	// Choose ttl so fEarlyUntil lands on 01:02:03.xxx UTC (all single-digit H/M/S).
	earlyTTL := time.Date(2026, 12, 3, 1, 2, 3, 300e6, time.UTC).Sub(fEarlyRead)
	rEarlyUntil, fEarlyUntil := rEarlyRead.Add(earlyTTL), fEarlyRead.Add(earlyTTL)
	wEarly := (&Window{
		Rec: Span{From: rEarlyBase, To: rEarlyTo, Began: rEarlyBase.Add(-5 * time.Second)},
		F:   Span{From: fEarlyBase, To: fEarlyTo, Began: fEarlyBase.Add(-5 * time.Second)},
	}).ComparesOffsets()
	singleDigitTime := iSent("mock-single-digits", rEarlyBase.Add(-time.Second), otherPath, String, "2026-12-03 0h1m2s", "2026-12-03 1h2m3s")
	inSingle := iCall(leasePath, Number, iEpochMs(rEarlyUntil), iEpochMs(fEarlyUntil), rEarlyTo, fEarlyTo, wEarly, []Earlier{singleDigitTime}, nil)
	inSingle.Drifts.clientTests = true
	tStrictThenDefault(t, "send: date + unpadded single-digit 1h2m3s", inSingle, RefusalNoClockRead, false, "")

	// Negative 10: round F's value glued inside a token in raw text or in a
	// declared decoded form beside a raw 24h date -> must stay refused.
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	for _, tc := range []struct{ what, rec, live string }{
		{"raw date + base64 of lease_<value>", "day=2026-12-03 ref=" + b64("lease_1"), "day=2026-12-03 ref=" + b64("lease_"+liveUntil)},
		{"raw date + base64 of v<value>x", "day=2026-12-03 ref=" + b64("v1x"), "day=2026-12-03 ref=" + b64("v"+liveUntil+"x")},
		{"raw date + percent-escaped lease_<value>", "day=2026-12-03 ref=lease%5F1", "day=2026-12-03 ref=lease%5F" + liveUntil},
		{"raw date + raw lease_<value>", "day=2026-12-03 ref=lease_1", "day=2026-12-03 ref=lease_" + liveUntil},
		{"raw date + raw <value>ms", "day=2026-12-03 ttl=1ms", "day=2026-12-03 ttl=" + liveUntil + "ms"},
		// R holds recUntil glued inside base64 beside a 24h date while F holds
		// only a bare 24h date: coarseL=true on F, while containsInForms finds
		// recUntil inside base64 in R so coarseR=false and holdsLiveOrUnknown
		// keeps refusing under the time default.
		{"R glued base64 beside 24h date with bare 24h date in F", "2026-12-03 ref=" + b64("v"+recUntil+"x"), "2026-12-03"},
	} {
		in := leaseCall(leasePath, recUntil, liveUntil, []Earlier{
			iSent("mock-glued", rBase.Add(-time.Second), otherPath, String, tc.rec, tc.live),
		}, nil)
		tStrictThenDefault(t, tc.what, in, RefusalNoClockRead, false, "")
	}

	// Negative 11: by-construction digit-run (>=3 digits) and non-ASCII Unicode
	// digit denial across sends and answers: count-of-unit renderings (ms of
	// day beside day or hour, ms into hour, us of day, ticks, Excel serial day)
	// and non-ASCII digit scripts (fullwidth, Arabic-Indic), plus stated 3+
	// digit fail-closed controls (id=1202, port=8080).
	u, o := fUntilAt.UTC(), otherAt.UTC()
	msod := func(x time.Time) int64 {
		return int64(x.Hour()*3600+x.Minute()*60+x.Second())*1000 + int64(x.Nanosecond()/1e6)
	}
	msoh := func(x time.Time) int64 { return int64(x.Minute()*60+x.Second())*1000 + int64(x.Nanosecond()/1e6) }
	ticks := func(x time.Time) int64 { return x.UnixNano()/100 + 621355968000000000 }
	excel := func(x time.Time) string {
		d := x.Sub(time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC))
		return strconv.FormatFloat(float64(d)/float64(24*time.Hour), 'f', 10, 64)
	}
	transDigits := func(s string, zero rune) string {
		var b strings.Builder
		for _, r := range s {
			if r >= '0' && r <= '9' {
				b.WriteRune(zero + (r - '0'))
			} else {
				b.WriteRune(r)
			}
		}
		return b.String()
	}
	for _, tc := range []struct {
		what      string
		rec, live string
		ansKind   RefusalKind
	}{
		{"hour stamp + ms of day", "2026-12-03T10:00:00Z msod=" + strconv.FormatInt(msod(o), 10), "2026-12-03T12:00:00Z msod=" + strconv.FormatInt(msod(u), 10), RefusalPick},
		{"hour stamp + ms into hour", "2026-12-03T10:00:00Z +" + strconv.FormatInt(msoh(o), 10) + "ms", "2026-12-03T12:00:00Z +" + strconv.FormatInt(msoh(u), 10) + "ms", RefusalPick},
		{"date + ms of day", "day=2026-12-03 msod=" + strconv.FormatInt(msod(o), 10), "day=2026-12-03 msod=" + strconv.FormatInt(msod(u), 10), RefusalNoClockRead},
		{"date + us of day", "day=2026-12-03 us=" + strconv.FormatInt(msod(o)*1000, 10), "day=2026-12-03 us=" + strconv.FormatInt(msod(u)*1000, 10), RefusalNoClockRead},
		{"date + .NET ticks", "day=2026-12-03 ticks=" + strconv.FormatInt(ticks(o), 10), "day=2026-12-03 ticks=" + strconv.FormatInt(ticks(u), 10), RefusalNoClockRead},
		{"date + Excel serial day", "day=2026-12-03 xl=" + excel(o), "day=2026-12-03 xl=" + excel(u), RefusalNoClockRead},
		{"date + fullwidth digits", "day=2026-12-03 t=" + transDigits(o.Format("15:04:05.000"), '０'), "day=2026-12-03 t=" + transDigits(u.Format("15:04:05.000"), '０'), RefusalNoClockRead},
		{"date + Arabic-Indic digits", "day=2026-12-03 t=" + transDigits(o.Format("15:04:05.000"), '٠'), "day=2026-12-03 t=" + transDigits(u.Format("15:04:05.000"), '٠'), RefusalNoClockRead},
	} {
		tStrictThenDefault(t, "send: "+tc.what,
			leaseCall(leasePath, recUntil, liveUntil, []Earlier{iSent("mock-byc-send", rBase.Add(-time.Second), otherPath, String, tc.rec, tc.live)}, nil),
			RefusalNoClockRead, false, "")
		tStrictThenDefault(t, "answer: "+tc.what,
			leaseCall(leasePath, recUntil, liveUntil, nil, []Raw{ansRow("mock-byc-ans", tc.rec).ServedAs(1).ServedLive(ansRow("mock-byc-ans", tc.live))}),
			tc.ansKind, false, "")
	}
	for _, tc := range []struct{ what, text string }{
		{"stated fail-closed 4-digit id collision", "day=2026-12-03 id=1202"},
		{"stated fail-closed 4-digit port", "day=2026-12-03 port=8080"},
	} {
		tStrictThenDefault(t, tc.what,
			leaseCall(leasePath, recUntil, liveUntil, []Earlier{iSent("mock-len3", rBase.Add(-time.Second), otherPath, String, tc.text, tc.text)}, nil),
			RefusalNoClockRead, false, "")
	}

	// Negative 12: per-clause pins for short (1-2 digit) sub-unit matching,
	// percent-escaped and quoted-printable forms, second-resolution values, and
	// separate UTC vs written wall-clock targets on a zoned non-UTC instant.
	qpDigits := func(s string) string {
		var b strings.Builder
		for _, r := range s {
			if r >= '0' && r <= '9' {
				b.WriteString("=" + strings.ToUpper(strconv.FormatInt(int64(r), 16)))
			} else {
				b.WriteRune(r)
			}
		}
		return b.String()
	}
	pctDigits := func(s string) string {
		var b strings.Builder
		for _, r := range s {
			if r >= '0' && r <= '9' {
				b.WriteString("%" + strings.ToUpper(strconv.FormatInt(int64(r), 16)))
			} else {
				b.WriteRune(r)
			}
		}
		return b.String()
	}
	tStrictThenDefault(t, "quoted-printable sub-unit digits beside date",
		leaseCall(leasePath, recUntil, liveUntil, []Earlier{iSent("mock-qp", rBase.Add(-time.Second), otherPath, String,
			"day=2026-12-03 t="+qpDigits(o.Format("15h04m05s.000")), "day=2026-12-03 t="+qpDigits(u.Format("15h04m05s.000")))}, nil),
		RefusalNoClockRead, false, "")
	tStrictThenDefault(t, "percent-escaped sub-unit digits beside date",
		leaseCall(leasePath, recUntil, liveUntil, []Earlier{iSent("mock-pct", rBase.Add(-time.Second), otherPath, String,
			"2026-12-03 t="+pctDigits(o.Format("15h04m05s.000")), "2026-12-03 t="+pctDigits(u.Format("15h04m05s.000")))}, nil),
		RefusalNoClockRead, false, "")
	tStrictThenDefault(t, "2-digit hour alone beside 24h date",
		leaseCall(leasePath, recUntil, liveUntil, []Earlier{iSent("mock-hh", rBase.Add(-time.Second), otherPath, String,
			"2026-12-03 "+o.Format("15h"), "2026-12-03 "+u.Format("15h"))}, nil),
		RefusalNoClockRead, false, "")
	tStrictThenDefault(t, "2-digit minute alone beside 1h hour",
		leaseCall(leasePath, recUntil, liveUntil, []Earlier{iSent("mock-mm", rBase.Add(-time.Second), otherPath, String,
			"2026-12-03T10 "+o.Format("04m"), "2026-12-03T12 "+u.Format("04m"))}, nil),
		RefusalNoClockRead, false, "")
	tStrictThenDefault(t, "2-digit second alone beside 1h hour",
		leaseCall(leasePath, recUntil, liveUntil, []Earlier{iSent("mock-ss", rBase.Add(-time.Second), otherPath, String,
			"2026-12-03T10 "+o.Format("05s"), "2026-12-03T12 "+u.Format("05s"))}, nil),
		RefusalNoClockRead, false, "")
	// Second-resolution value (res == 1s): 2-digit second alone beside a 1h
	// hour must still be caught (checkSec covers res <= time.Second).
	secSubUnit := iSent("mock-sec-ss", rSecBase.Add(10*time.Millisecond), otherPath, String,
		"2020-01-01T00 00s", fExp.UTC().Format("2006-01-02T15 05s"))
	tStrictThenDefault(t, "1s offset with 2-digit second alone beside 1h hour", secCall([]Earlier{secSubUnit}), RefusalNoClockRead, false, "")
	// Zoned non-UTC instant (+05:30) with no appZone: UTC hour ("12") and
	// written wall-clock hour ("17") must both be denied beside a 24h date,
	// while a bare 24h date settles by form.
	rZoned := rUntilAt.In(ist).Format("2006-01-02T15:04:05.000-07:00")
	fZoned := fUntilAt.In(ist).Format("2006-01-02T15:04:05.000-07:00")
	zonedCall := func(e []Earlier) Input {
		in := iCall("body.docs.msgs.0.u.$set.untilZoned", String, rZoned, fZoned, rTo, fTo, w, e, nil)
		in.Drifts.clientTests = true
		return in
	}
	tStrictThenDefault(t, "zoned +05:30 lease with bare 24h date settles by form",
		zonedCall([]Earlier{iSent("mock-zoned-ctl", rBase.Add(-time.Second), otherPath, String, "2026-12-03", "2026-12-03")}),
		RefusalNoClockRead, true, tzForm)
	tStrictThenDefault(t, "zoned +05:30 lease with UTC 2-digit hour beside 24h date",
		zonedCall([]Earlier{iSent("mock-zoned-utc", rBase.Add(-time.Second), otherPath, String, "2026-12-03 10h", "2026-12-03 "+u.Format("15h"))}),
		RefusalNoClockRead, false, "")
	tStrictThenDefault(t, "zoned +05:30 lease with written wall-clock 2-digit hour beside 24h date",
		zonedCall([]Earlier{iSent("mock-zoned-wall", rBase.Add(-time.Second), otherPath, String, "2026-12-03 15h", "2026-12-03 "+fUntilAt.In(ist).Format("15h"))}),
		RefusalNoClockRead, false, "")
}

// The coarser-only live hold checks must behave identically when every text
// falls past readerBudget (the scanned path of formMomentIndex and scanForms).
func TestCoarserLiveHoldScannedPathParity(t *testing.T) {
	defer func(b, r int64) { bodyBudget, readerBudget = b, r }(bodyBudget, readerBudget)
	bodyBudget, readerBudget = 0, 1
	TestTheTimeDefaultSettlesLeaseOffsetWithCoarserLiveHold(t)
}

// Because coarserOnly is shared by coarseR (answer()), an earlier served answer
// that holds the recorded moment inside a declared form (percent-escaped,
// base64, or a JWT claim) beside a raw coarse date or hour is not coarser-only:
// for a typed Instant value it binds the answer as the value's source in both
// strict mode and under the time default (never falling through to settle by
// form). Untyped String values keep requiring raw text match (byText), and an
// answer holding only a coarse date beside an unrelated digit stays refused.
func TestCoarserOnlyAnswerInDeclaredFormBindsTypedInstant(t *testing.T) {
	rBase := time.Date(2026, 12, 3, 12, 0, 10, 750e6, time.UTC)
	fBase := rBase.Add(FullRoundLead + 75*time.Second)
	rRead, fRead := rBase.Add(5*time.Millisecond), fBase.Add(5*time.Millisecond)
	rTo, fTo := rBase.Add(20*time.Millisecond), fBase.Add(20*time.Millisecond)
	rUntilAt, fUntilAt := rRead.Add(30*time.Second), fRead.Add(30*time.Second)
	w := (&Window{
		Rec: Span{From: rBase, To: rTo, Began: rBase.Add(-5 * time.Second)},
		F:   Span{From: fBase, To: fTo, Began: fBase.Add(-5 * time.Second)},
	}).ComparesOffsets()
	recV, liveV := iMs(rUntilAt), iMs(fUntilAt)
	esc := func(s string) string { return strings.ReplaceAll(s, ":", "%3A") }
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(`{"at":"` + s + `"}`)) }
	jwt := func(s string) string { return claimsToken(base64.RawURLEncoding, `{"until":"`+s+`"}`, claimSigA) }
	ans := func(name, word string) Raw {
		return RawOf(&models.Mock{Name: name, Kind: models.PostgresV3, Spec: models.MockSpec{
			ReqTimestampMock: rBase.Add(-time.Second), ResTimestampMock: rBase.Add(-time.Second + time.Millisecond),
			PostgresV3: &models.PostgresV3Spec{Type: models.PostgresV3TypeQuery, Query: &models.PostgresV3QuerySpec{
				SQLNormalized: "SELECT link FROM leases WHERE id = 7",
				Response:      &models.PostgresV3Response{Rows: []models.PostgresV3Cells{{{Value: word}}}, CommandComplete: "SELECT 1"},
			}},
		}}, false)
	}
	for _, tc := range []struct {
		what      string
		rec, live string
		rawBind   bool
	}{
		{"escaped+date", "d=2026-12-03&at=" + esc(recV), "d=2026-12-03&at=" + esc(liveV), false},
		{"escaped-only", "at=" + esc(recV), "at=" + esc(liveV), false},
		{"base64+date", "d=2026-12-03 blob=" + b64(recV), "d=2026-12-03 blob=" + b64(liveV), false},
		{"jwt+hour", "lease:2026-12-03T12 " + jwt(recV), "lease:2026-12-03T12 " + jwt(liveV), false},
		{"raw+date", "d=2026-12-03&at=" + recV, "d=2026-12-03&at=" + liveV, true},
	} {
		name := "mock-ans-" + tc.what
		a := ans(name, tc.rec).ServedAs(1).ServedLive(ans(name, tc.live))
		for _, tf := range []bool{false, true} {
			inTyped := iCall("body.docs.msgs.0.u.$set.untilTyped", Instant, recV, liveV, rTo, fTo, w, nil, []Raw{a})
			inTyped.Drifts.clientTests = true
			inTyped.TimeForm = tf
			iValue(t, tc.what+" typed Instant (TimeForm="+strconv.FormatBool(tf)+")", oWord(t, Decide(inTyped), recV, liveV), name)

			inStr := iCall("body.docs.msgs.0.u.$set.untilText", String, recV, liveV, rTo, fTo, w, nil, []Raw{a})
			inStr.Drifts.clientTests = true
			inStr.TimeForm = tf
			if tc.rawBind {
				iValue(t, tc.what+" untyped String (TimeForm="+strconv.FormatBool(tf)+")", oWord(t, Decide(inStr), recV, liveV), name)
			} else {
				oRefused(t, tc.what+" untyped String (TimeForm="+strconv.FormatBool(tf)+")", oWord(t, Decide(inStr), recV, liveV), RefusalNoClockRead)
			}
		}
	}
	// Control: an earlier changed answer holding only a 24h date beside an
	// unrelated digit (even matching the hour "12") must stay coarseR=true so
	// answer() does not bind it as a source.
	coarseOnlyAns := ans("mock-ans-coarse-only", "d=2026-12-03&id=12").ServedAs(1).ServedLive(ans("mock-ans-coarse-only", "d=2026-12-03&id=13"))
	inCoarse := iCall("body.docs.msgs.0.u.$set.untilText", String, recV, liveV, rTo, fTo, w, nil, []Raw{coarseOnlyAns})
	inCoarse.Drifts.clientTests = true
	oRefused(t, "coarse date answer with unrelated digit stays refused (not bound)", oWord(t, Decide(inCoarse), recV, liveV), RefusalNoClockRead)
}
