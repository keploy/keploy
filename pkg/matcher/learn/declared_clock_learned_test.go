package learn

import (
	"cmp"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// DeclaredClockLearned settles what learning could not tell of a value's
// source at a field a clock rule declares (the PAT touch's lastUsedAt, whose
// second a test's UnixNano app name holds in both runs): an echo, noise or an
// unaccounted drift is a read of the clock where the rule's range holds both
// runs' values in the call's span; under the time default, a time of one
// form (an epoch number near its call) checked by that form, a range read
// too. Noise neither check holds is refused naming the rule; an echo or an
// unaccounted drift keeps its refusal. Every other decision and rule kind
// stands.
func TestDeclaredClockLearnedSettlesWhatLearningCannotTellOfItsSource(t *testing.T) {
	recAt := time.Date(2026, 11, 11, 16, 11, 22, 519_000_000, time.UTC)
	fAt := time.Date(2026, 11, 11, 16, 13, 20, 260_000_000, time.UTC)
	w := &Window{
		Rec: Span{From: recAt.Add(-5 * time.Millisecond), To: recAt},
		F:   Span{From: fAt.Add(-5 * time.Millisecond), To: fAt},
	}
	epoch := func(at time.Time) Leaf {
		return Leaf{Path: "body.data.lastUsedAt", Type: Number, Value: strconv.FormatInt(at.Unix(), 10)}
	}
	stamp := func(at time.Time) Leaf {
		return Leaf{Path: "body.data.updatedAt", Type: String, Value: at.Format(time.RFC3339)}
	}
	echo := func(rec, live Leaf) Learned {
		return Learned{Kind: KindVariable, Recorded: rec, Live: live, From: Place{Mock: "test case post-client-v1-apps-1", Path: "body.name", Echo: true}}
	}
	as := func(k Kind, l Learned) Learned {
		return Learned{Kind: k, Recorded: l.Recorded, Live: l.Live, Why: "learning's own reason", Refuted: "a source set aside"}
	}
	// bySource is l refused for its source alone (Learned.sourceWhy).
	bySource := func(l Learned) Learned {
		l.sourceWhy = l.Why
		return l
	}
	stale := func(l Learned) Learned {
		l.sourceWhy = "an earlier reason"
		return l
	}
	millis := func(at time.Time) Leaf {
		return Leaf{Path: "body.data.lastUsedAt", Type: Number, Value: strconv.FormatInt(at.UnixMilli(), 10)}
	}
	tod := func(at time.Time) Leaf {
		return Leaf{Path: "body.data.lastUsedAt", Type: String, Value: at.Format(time.TimeOnly)}
	}
	clock := Source{Kind: SourceClock, Rule: "pat-last-used-at", Clock: models.ClockOffset{Min: -time.Second, Res: time.Second}}
	noRange := Source{Kind: SourceClock, Rule: "pat-last-used-at", Clock: models.ClockOffset{Max: time.Second}}
	minted := Source{Kind: SourceMinted, Rule: "pat-last-used-at"}
	held := echo(epoch(recAt), epoch(fAt))
	lateF := echo(epoch(recAt), epoch(fAt.Add(time.Minute)))
	lateRec := echo(epoch(recAt.Add(-time.Minute)), epoch(fAt))
	name := Leaf{Path: "body.data.lastUsedAt", Type: String, Value: "e2e-go"}
	const epochForm, stampForm = "number 9999999999", "text 9999-99-99a99:99:99a"
	const millisForm = "number 9999999999999"
	fracStamp := func(at time.Time) Leaf {
		return Leaf{Path: "body.data.lastUsedAt", Type: String, Value: at.UTC().Format("2006-01-02T15:04:05.000Z")}
	}
	const (
		kept    = ""
		ranged  = "range"
		refused = "refused"
	)
	for _, c := range []struct {
		name     string
		ln       Learned
		src      Source
		w        *Window
		timeForm bool
		want     string // kept, ranged (a range read), refused, or a form
		form     string // of a range read: "" for none
		why      string // of a refusal, a part of its Why
	}{
		{"an echo both runs read in the span", held, clock, w, false, ranged, "", ""},
		{"an echo both runs read in the span, time default", held, clock, w, true, ranged, epochForm, ""},
		{"an echo round F read a minute late", lateF, clock, w, false, kept, "", ""},
		{"an echo round F read a minute late, time default", lateF, clock, w, true, epochForm, "", ""},
		{"an echo whose runs write two forms, time default", echo(epoch(recAt), Leaf{Path: "body.data.lastUsedAt", Type: Number, Value: strconv.FormatInt(fAt.Add(time.Minute).UnixMilli(), 10)}), clock, w, true, epochForm + " or " + millisForm, "", ""},
		{"an echo whose runs write two forms", echo(epoch(recAt), Leaf{Path: "body.data.lastUsedAt", Type: Number, Value: strconv.FormatInt(fAt.Add(time.Minute).UnixMilli(), 10)}), clock, w, false, kept, "", ""},
		{"a stamp echo whose round F wrote a fraction, time default", echo(stamp(recAt), fracStamp(fAt.Add(time.Minute))), clock, w, true, stampForm, "", ""},
		{"a stamp echo whose round F wrote a fraction", echo(stamp(recAt), fracStamp(fAt.Add(time.Minute))), clock, w, false, kept, "", ""},
		{"noise recorded as a stamp, round F an epoch over a year from its call, time default", as(KindNoise, echo(stamp(recAt), epoch(fAt.Add(400*24*time.Hour)))), clock, w, true, refused, "", "an epoch number, it names no moment near its call in both runs"},
		{"noise recorded as an epoch over a year from its call, round F a stamp, time default", as(KindNoise, echo(epoch(recAt.Add(-400*24*time.Hour)), stamp(fAt))), clock, w, true, refused, "", "an epoch number, it names no moment near its call in both runs"},
		{"noise recorded as a stamp, round F an epoch, no window, time default", as(KindNoise, echo(stamp(recAt), epoch(fAt))), clock, nil, true, refused, "", "an epoch number, it names no moment near its call in both runs"},
		{"an echo of no time", echo(name, name), clock, w, true, kept, "", ""},
		{"an echo round F read over a year from its call", echo(epoch(recAt), epoch(fAt.Add(400*24*time.Hour))), clock, w, true, kept, "", ""},
		{"an echo recorded over a year from its call", echo(epoch(recAt.Add(-400*24*time.Hour)), epoch(fAt.Add(time.Minute))), clock, w, true, kept, "", ""},
		{"an epoch echo with no window, time default", held, clock, nil, true, kept, "", ""},
		{"a stamp echo with no window, time default", echo(stamp(recAt), stamp(fAt.Add(time.Minute))), clock, nil, true, stampForm, "", ""},
		{"a stamp echo with no window", echo(stamp(recAt), stamp(fAt.Add(time.Minute))), clock, nil, false, kept, "", ""},
		{"noise both runs read in the span", as(KindNoise, held), clock, w, false, ranged, "", ""},
		{"noise round F read a minute late", as(KindNoise, lateF), clock, w, false, refused, "", "keploy.yml's rule pat-last-used-at declares it a read of the clock, and round F's value is no such read in its run"},
		{"noise recorded a minute early", as(KindNoise, lateRec), clock, w, false, refused, "", "and the recorded value is no such read in its run"},
		{"noise round F read a minute late, time default", as(KindNoise, lateF), clock, w, true, epochForm, "", ""},
		{"noise of no time, time default", as(KindNoise, echo(name, name)), clock, w, true, refused, "", "a run writes it in no form of an instant (none recorded, none in round F)"},
		{"noise over a year from its call, time default", as(KindNoise, echo(epoch(recAt), epoch(fAt.Add(400*24*time.Hour)))), clock, w, true, refused, "", "an epoch number, it names no moment near its call in both runs"},
		{"noise with no window", as(KindNoise, held), clock, nil, false, refused, "", "keploy knows no span of the call"},
		{"noise under a range keploy does not check", as(KindNoise, held), noRange, w, false, refused, "", "its range is one keploy does not check"},
		{"noise under a range keploy does not check, time default", as(KindNoise, lateF), noRange, w, true, epochForm, "", ""},
		{"noise in two layouts both runs read in the span", as(KindNoise, echo(epoch(recAt), millis(fAt))), clock, w, false, refused, "", "and its two runs write it in different layouts"},
		{"noise in two layouts, time default", as(KindNoise, echo(epoch(recAt), millis(fAt))), clock, w, true, epochForm + " or " + millisForm, "", ""},
		{"noise of a time of day recorded, an instant in round F, time default", as(KindNoise, echo(tod(recAt), stamp(fAt))), clock, w, true, refused, "", "a run writes it in no form of an instant (text 99:99:99 recorded, " + stampForm + " in round F)"},
		{"noise of an instant recorded, a time of day in round F, time default", as(KindNoise, echo(stamp(recAt), tod(fAt))), clock, w, true, refused, "", "a run writes it in no form of an instant (" + stampForm + " recorded, text 99:99:99 in round F)"},
		{"an echo in two layouts both runs read in the span", echo(epoch(recAt), millis(fAt)), clock, w, false, kept, "", ""},
		{"noise of a time of day", as(KindNoise, echo(tod(recAt), tod(fAt))), clock, w, false, refused, "", "keploy reads no moment in its value in a run"},
		{"noise of a time of day, time default", as(KindNoise, echo(tod(recAt), tod(fAt))), clock, w, true, refused, "", "a run writes it in no form of an instant (text 99:99:99 recorded, text 99:99:99 in round F)"},
		{"a drift refused for its source both runs read in the span", bySource(as(KindUnaccounted, held)), clock, w, false, ranged, "", ""},
		{"a drift refused for its source round F read a minute late", bySource(as(KindUnaccounted, lateF)), clock, w, false, kept, "", ""},
		{"a drift refused for its source round F read a minute late, time default", bySource(as(KindUnaccounted, lateF)), clock, w, true, epochForm, "", ""},
		{"a drift refused for another reason", as(KindUnaccounted, held), clock, w, true, kept, "", ""},
		{"a drift refused with no reason", Learned{Kind: KindUnaccounted, Recorded: held.Recorded, Live: held.Live}, clock, w, true, kept, "", ""},
		{"a drift refused for its source, then for another reason", stale(as(KindUnaccounted, held)), clock, w, true, kept, "", ""},
		{"an offset from the clock learning found", Learned{Kind: KindClockOffset, Recorded: lateF.Recorded, Live: lateF.Live, Offset: &models.ClockOffset{Min: time.Minute, Max: time.Minute, Res: time.Second}}, clock, w, true, kept, "", ""},
		{"an offset from the clock within declared plain span settles to plain read", Learned{Kind: KindClockOffset, Recorded: held.Recorded, Live: held.Live, Offset: &models.ClockOffset{Min: -time.Second, Max: -time.Second, Res: time.Second}}, clock, w, false, ranged, "", ""},
		{"a coincidental client request within declared plain span settles to plain read", Learned{Kind: KindVariable, Recorded: held.Recorded, Live: held.Live, From: Place{Mock: "test case post-apps-1", Path: "body.name", Client: true}}, clock, w, false, ranged, "", ""},
		{"a coincidental client request outside declared plain span stays bound", Learned{Kind: KindVariable, Recorded: lateF.Recorded, Live: lateF.Live, From: Place{Mock: "test case post-apps-1", Path: "body.name", Client: true}}, clock, w, false, kept, "", ""},
		{"a variable bound where it stands whole", Learned{Kind: KindVariable, Recorded: held.Recorded, Live: held.Live, From: Place{Mock: "mock-3", Path: "body.lastUsedAt", Whole: true}}, clock, w, true, kept, "", ""},
		{"a read of the clock learning found", Learned{Kind: KindClockRead, Recorded: lateF.Recorded, Live: lateF.Live, Read: &models.ClockOffset{Res: time.Minute}}, clock, w, true, kept, "", ""},
		{"an echo the answer carries", as(KindEcho, held), clock, w, true, kept, "", ""},
		{"a minted rule", held, minted, w, true, kept, "", ""},
		{"a minted rule on noise", as(KindNoise, lateF), minted, w, false, kept, "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := DeclaredClockLearned(c.ln, c.src, c.w, c.timeForm)
			switch c.want {
			case kept:
				if !reflect.DeepEqual(got, c.ln) {
					t.Fatalf("got %+v; want learning's decision %+v kept", got, c.ln)
				}
				return
			case refused:
				if got.Kind != KindUnaccounted || got.Read != nil || got.Recorded != c.ln.Recorded || got.Live != c.ln.Live || got.Refuted != c.ln.Refuted || !strings.Contains(got.Why, c.why) || !strings.Contains(got.Why, "pat-last-used-at") {
					t.Fatalf("got %+v; want it refused, naming the rule and %q", got, c.why)
				}
				return
			}
			o, ok := got.Clock()
			if got.Kind != KindClockRead || !ok || got.Recorded != c.ln.Recorded || got.Live != c.ln.Live || got.Refuted != c.ln.Refuted || got.Why != o.Why || !strings.Contains(o.Why, "pat-last-used-at") {
				t.Fatalf("got %+v (clock %+v); want a read of the clock the rule names", got, o)
			}
			if f := cmp.Or(c.form, c.want); strings.Contains(f, " or ") && !strings.Contains(o.Why, "checked by its form alone ("+f+",") {
				t.Fatalf("clock %+v; want its line to name both forms, %q", o, f)
			}
			if c.want == ranged {
				if o.Res != time.Second || o.Forms() != c.form || o.Layout != "epoch-s" {
					t.Fatalf("clock %+v; want the rule's range checked at a cut of 1s in the runs' layout, form %q", o, c.form)
				}
				return
			}
			if o.Forms() != c.want || o.Res != 0 {
				t.Fatalf("clock %+v; want a time checked by its form alone, %q", o, c.want)
			}
		})
	}
}

// A declared clock's range that holds both runs' values keeps its check
// beside the time default's forms: the two its runs wrote where they wrote
// two (a zone offset in round F where the recording wrote Z), and one where
// a run only dropped its all-zero fraction (a Go application's RFC 3339). A replay checks it by those
// forms alone; keploy.yml's mock.times: strict by the range alone.
func TestDeclaredClockLearnedKeepsTwoFormsBesideARangeThatHolds(t *testing.T) {
	recAt := time.Date(2026, 11, 11, 16, 11, 22, 519_000_000, time.UTC)
	fAt := time.Date(2026, 11, 11, 16, 13, 20, 260_000_000, time.UTC)
	w := &Window{Rec: Span{From: recAt.Add(-5 * time.Millisecond), To: recAt}, F: Span{From: fAt.Add(-5 * time.Millisecond), To: fAt}}
	rec := Leaf{Path: "body.data.updatedAt", Type: String, Value: recAt.Truncate(time.Second).Format("2006-01-02T15:04:05Z07:00")}
	clock := Source{Kind: SourceClock, Rule: "pat-updated-at", Clock: models.ClockOffset{Min: -time.Second, Res: time.Second}}
	for _, c := range []struct {
		what        string
		live        string
		form, formF string
	}{
		{"a zone offset where Z was", fAt.Truncate(time.Second).Format("2006-01-02T15:04:05.000-07:00"), "text 9999-99-99a99:99:99+99:99", "text 9999-99-99a99:99:99a"},
		{"a zero fraction where none was", fAt.Truncate(time.Second).Format("2006-01-02T15:04:05.000Z07:00"), "text 9999-99-99a99:99:99a", ""},
	} {
		live := Leaf{Path: "body.data.updatedAt", Type: String, Value: c.live}
		noise := Learned{Kind: KindNoise, Recorded: rec, Live: live, Why: "learning's own reason"}
		got := DeclaredClockLearned(noise, clock, w, true)
		o, ok := got.Clock()
		if got.Kind != KindClockRead || !ok || o.Res != time.Second || o.Form != c.form || o.FormF != c.formF || !strings.Contains(o.Why, "checked by its form alone ("+o.Forms()+",") {
			t.Fatalf("%s: got %+v (clock %+v); want the rule's range read kept, checked by the forms %q, %q, its line naming them", c.what, got, o, c.form, c.formF)
		}
		if strict := DeclaredClockLearned(noise, clock, w, false); strict.Read == nil || strict.Read.Form != "" || strict.Read.FormF != "" {
			t.Fatalf("%s, strict times: %+v; want the rule's range read with no form", c.what, strict)
		}
	}
}

// DeclaredBodySources reads a rule where a replay checks a declared clock
// (DeclaredClocks): a body field at its exact leaf path. A header's rule
// names no leaf the learn step decides, and a list of no body rule is nil.
func TestDeclaredBodySourcesReadsABodyFieldAtItsLeafPath(t *testing.T) {
	plain := &models.ClockOffset{Min: -time.Second, Res: time.Second}
	body := models.DeclaredSource{Rule: "pat-last-used-at", Kind: models.DeclaredSourceClock, Field: "body.data.lastUsedAt", Clock: plain}
	header := models.DeclaredSource{Rule: "sent-at", Kind: models.DeclaredSourceClock, Field: "header.X-Sent-At", Clock: plain}
	src := DeclaredBodySources([]models.DeclaredSource{body, header})
	if src == nil {
		t.Fatal("a body rule beside a header's: nil; want the body rule read")
	}
	if s, ok := src("body.data.lastUsedAt"); !ok || s.Kind != SourceClock || s.Rule != "pat-last-used-at" || s.Clock != *plain {
		t.Fatalf("body.data.lastUsedAt: %+v %v; want the body rule", s, ok)
	}
	for _, leaf := range []string{"header.X-Sent-At", "header.x-sent-at", "body.data", "body.data.lastUsedAt.x"} {
		if s, ok := src(leaf); ok {
			t.Errorf("%s: %+v; want no rule", leaf, s)
		}
	}
	if DeclaredBodySources([]models.DeclaredSource{header}) != nil || DeclaredBodySources(nil) != nil {
		t.Fatal("no body rule: want nil")
	}
}

// TestDeclaredClockLearnedOverridesClientRequestVariableOnlyWhenRangeHolds:
// when a field declared kind: clock was bound to an incoming client test
// request (From.Client == true) whose Unix-second word coincided with the
// app's clock read, DeclaredClockLearned settles it as KindClockRead if and
// only if the declared rule's range holds both runs in the call's span. A
// client-provided timestamp outside that range stays bound to the client
// request even under the time default (fail closed).
func TestDeclaredClockLearnedOverridesClientRequestVariableOnlyWhenRangeHolds(t *testing.T) {
	recAt := time.Date(2026, 11, 11, 16, 11, 22, 5_000_000, time.UTC)
	fAt := time.Date(2026, 11, 11, 16, 13, 20, 5_000_000, time.UTC)
	w := &Window{
		Rec: Span{From: recAt.Add(-time.Millisecond), To: recAt},
		F:   Span{From: fAt.Add(-time.Millisecond), To: fAt},
	}
	epoch := func(at time.Time) Leaf {
		return Leaf{Path: "body.data.createdAt", Type: Number, Value: strconv.FormatInt(at.Unix(), 10)}
	}
	clock := Source{Kind: SourceClock, Rule: "pat-created-at", Clock: models.ClockOffset{Min: -time.Second, Max: 0, Res: time.Second}}
	clientVar := func(rec, live Leaf) Learned {
		return Learned{
			Kind:     KindVariable,
			Recorded: rec,
			Live:     live,
			From:     Place{Mock: "test case test-4", Path: "body.replayId", Client: true, Given: true},
		}
	}

	// Read stamped 1s before call span (within min:-1s max:0s res:1s):
	// settled as KindClockRead, naming both the rule and the set-aside client place.
	for _, tc := range []struct {
		name      string
		path      string
		word      string
		claim     string
		wantPlace string
	}{
		{"whole client leaf", "body.replayId", "", "", "test case test-4 body.replayId"},
		{"word inside client leaf", "body.replayId", "body.replayId#7", "", "test case test-4 body.replayId#7"},
		{"JWT claim inside client leaf", "header.Authorization", "", "header.Authorization|jwt.iat#0", "test case test-4 header.Authorization (its JWT's iat claim)"},
	} {
		inRange := clientVar(epoch(recAt.Add(-time.Second)), epoch(fAt.Add(-time.Second)))
		inRange.From.Path = tc.path
		inRange.From.Word = tc.word
		inRange.From.Claim = tc.claim
		for _, tf := range []bool{false, true} {
			got := DeclaredClockLearned(inRange, clock, w, tf)
			o, ok := got.Clock()
			wantForm := ""
			if tf {
				wantForm = "number 9999999999"
			}
			if got.Kind != KindClockRead || !ok || o.Res != time.Second || o.Layout != "epoch-s" || o.Form != wantForm || o.FormF != "" {
				t.Fatalf("%s (timeForm=%v): got %+v (clock %+v); want KindClockRead res=1s layout=epoch-s form=%q", tc.name, tf, got, o, wantForm)
			}
			for _, want := range []string{"pat-created-at", tc.wantPlace} {
				if !strings.Contains(o.Why, want) || !strings.Contains(got.Why, want) {
					t.Fatalf("%s (timeForm=%v): Why %q / Clock.Why %q must name %q", tc.name, tf, got.Why, o.Why, want)
				}
			}
		}
	}

	// Timestamps outside the declared range in either or both runs must stay
	// bound to the client request even with timeForm=true.
	for _, tc := range []struct {
		name      string
		rec, live Leaf
	}{
		{"both runs 2m outside range", epoch(recAt.Add(-2 * time.Minute)), epoch(fAt.Add(-2 * time.Minute))},
		{"only recorded run in range, round F 2m outside", epoch(recAt.Add(-time.Second)), epoch(fAt.Add(-2 * time.Minute))},
		{"recorded run 2m outside, only round F in range", epoch(recAt.Add(-2 * time.Minute)), epoch(fAt.Add(-time.Second))},
	} {
		outOfRange := clientVar(tc.rec, tc.live)
		for _, tf := range []bool{false, true} {
			got := DeclaredClockLearned(outOfRange, clock, w, tf)
			if !reflect.DeepEqual(got, outOfRange) {
				t.Fatalf("FALSE GREEN? %s (timeForm=%v): got %+v; want original client variable kept", tc.name, tf, got)
			}
		}
	}

	// Guardrail: a KindClockRead learning already found (even when the declared
	// range holds both runs) stands untouched under both strict and default
	// times — never loosened to Form-only.
	inRangeRead := Learned{
		Kind:     KindClockRead,
		Recorded: epoch(recAt),
		Live:     epoch(fAt),
		Read:     &models.ClockOffset{Res: time.Second, Layout: "epoch-s", Why: "read in the call's span"},
		Why:      "read in the call's span",
	}
	for _, tf := range []bool{false, true} {
		got := DeclaredClockLearned(inRangeRead, clock, w, tf)
		if !reflect.DeepEqual(got, inRangeRead) {
			t.Fatalf("FALSE GREEN? in-range KindClockRead (timeForm=%v): got %+v; must stay window-checked with empty Form", tf, got)
		}
	}
}

// TestDeclaredClockLearnedSettlesClientTestUnreadRefusalFromClassifyArrived
// proves end-to-end (ClassifyArrived -> OffsetReadUnder -> DeclaredClockLearned)
// that a declared plain clock rule settles a client-test unread refusal when a
// pre-call instant sits inside the rule's span under w.ComparesOffsets() == nil
// and strict times (timeForm == false), and keeps out-of-range instants refused.
func TestDeclaredClockLearnedSettlesClientTestUnreadRefusalFromClassifyArrived(t *testing.T) {
	recAt := time.Date(2026, 11, 24, 10, 0, 10, 600_000_000, time.UTC)
	fAt := time.Date(2026, 11, 24, 10, 2, 11, 731_000_000, time.UTC)
	w := &Window{
		Rec: Span{From: recAt, To: recAt.Add(10 * time.Millisecond)},
		F:   Span{From: fAt, To: fAt.Add(10 * time.Millisecond)},
	}
	if w.offsets {
		t.Fatalf("test setup expected w.offsets == false")
	}

	plain := models.ClockOffset{Min: -time.Second, Max: 0, Res: time.Second}
	clockSrc := Source{Kind: SourceClock, Rule: "sweep-now", Clock: plain}
	// Truncated to 1s but written with millisecond zeros (.000Z), 600ms before
	// [From, To]: ClassifyArrived with !w.offsets and clientTests rejects it
	// under strict times (timeForm == false) as a client-test unread instant
	// because it sits before From at its written 1ms resolution, while the
	// declared plain clock rule {min: -1s, max: 0s, res: 1s} checks at the 1s cut.
	inRec := recAt.Truncate(time.Second).Format("2006-01-02T15:04:05.000Z")
	inF := fAt.Truncate(time.Second).Format("2006-01-02T15:04:05.000Z")

	dc := oClientDrifts()
	recShape := Shape{Leaves: map[string]Leaf{"body.processAfter": {Path: "body.processAfter", Type: String, Value: inRec}}}
	liveShape := Shape{Leaves: map[string]Leaf{"body.processAfter": {Path: "body.processAfter", Type: String, Value: inF}}}

	cl := ClassifyArrived(dc, []string{"body.processAfter"}, liveShape, recShape, recAt, fAt, nil, nil, nil, w, nil)
	if len(cl) != 1 {
		t.Fatalf("ClassifyArrived returned %d items, want 1", len(cl))
	}
	// Under mock.times: strict (timeForm == false), OffsetReadUnder restores the
	// strict refusal (KindUnaccounted with unreadWhy set, sourceWhy == "").
	strict := OffsetReadUnder(cl[0], false)
	if strict.Kind != KindUnaccounted {
		t.Fatalf("strict OffsetReadUnder = %+v; want KindUnaccounted client-test unread refusal", strict)
	}
	if got := DeclaredClockLearned(strict, clockSrc, w, false); got.Kind != KindClockRead || got.Read == nil || !got.Read.Plain() || got.Read.Res != time.Second || !strings.Contains(got.Read.Why, "sweep-now") {
		t.Fatalf("in-span declared plain clock under strict times: got %+v; want plain KindClockRead (res=1s) settled by sweep-now", got)
	}

	// Out-of-span pre-call instant (-5s before call) must stay refused.
	outRec := recAt.Add(-5 * time.Second).Format(time.RFC3339Nano)
	outF := fAt.Add(-5 * time.Second).Format(time.RFC3339Nano)
	recOut := Shape{Leaves: map[string]Leaf{"body.processAfter": {Path: "body.processAfter", Type: String, Value: outRec}}}
	liveOut := Shape{Leaves: map[string]Leaf{"body.processAfter": {Path: "body.processAfter", Type: String, Value: outF}}}
	clOut := ClassifyArrived(dc, []string{"body.processAfter"}, liveOut, recOut, recAt, fAt, nil, nil, nil, w, nil)
	strictOut := OffsetReadUnder(clOut[0], false)
	if got := DeclaredClockLearned(strictOut, clockSrc, w, false); got.Kind != KindUnaccounted {
		t.Fatalf("out-of-span declared plain clock under strict times: got %+v; want KindUnaccounted", got)
	}

	// Protocol-typed instant (typed.go classifyInstant -> typedUnreadWhy)
	// behaves identically through ClassifyArrived: in-span settles to plain
	// KindClockRead while out-of-span stays refused, without leaking into unreadWhy.
	typedRec := InstantLeaf("body.processAfter", "body.processAfter", recAt.Truncate(time.Second), time.Millisecond)
	typedLive := InstantLeaf("body.processAfter", "body.processAfter", fAt.Truncate(time.Second), time.Millisecond)
	typedCl := ClassifyArrived(dc, []string{"body.processAfter"},
		Shape{Leaves: map[string]Leaf{"body.processAfter": typedLive}},
		Shape{Leaves: map[string]Leaf{"body.processAfter": typedRec}},
		recAt, fAt, nil, nil, nil, w, nil)
	typedLn := OffsetReadUnder(typedCl[0], false)
	if typedLn.Kind != KindUnaccounted || typedLn.typedUnreadWhy == "" || typedLn.unreadWhy != "" {
		t.Fatalf("typed ClassifyArrived = %+v; want KindUnaccounted with typedUnreadWhy set and unreadWhy empty", typedLn)
	}
	if got := DeclaredClockLearned(typedLn, clockSrc, w, false); got.Kind != KindClockRead || got.Read == nil || !got.Read.Plain() || got.Read.Res != time.Second {
		t.Fatalf("typed in-span declared plain clock: got %+v; want plain KindClockRead (res=1s)", got)
	}
	typedOutRec := InstantLeaf("body.processAfter", "body.processAfter", recAt.Add(-5*time.Second), time.Millisecond)
	typedOutLive := InstantLeaf("body.processAfter", "body.processAfter", fAt.Add(-5*time.Second), time.Millisecond)
	typedOutCl := ClassifyArrived(dc, []string{"body.processAfter"},
		Shape{Leaves: map[string]Leaf{"body.processAfter": typedOutLive}},
		Shape{Leaves: map[string]Leaf{"body.processAfter": typedOutRec}},
		recAt, fAt, nil, nil, nil, w, nil)
	typedOutLn := OffsetReadUnder(typedOutCl[0], false)
	if got := DeclaredClockLearned(typedOutLn, clockSrc, w, false); got.Kind != KindUnaccounted {
		t.Fatalf("typed out-of-span declared plain clock: got %+v; want KindUnaccounted", got)
	}
}
