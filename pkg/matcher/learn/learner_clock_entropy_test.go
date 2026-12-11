package learn

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestDeclaredClockRangeNeverNarrowedBelowDeclared verifies that when a user
// declares a kind: clock rule (such as {min: -1s, max: 0s, res: 1s} on
// app_config_audits), a slower learning round that infers a narrower offset
// (such as clock - 1s excluding 0s) never narrows the stored check below the
// declared range, while values outside the declared range stay refused.
func TestDeclaredClockRangeNeverNarrowedBelowDeclared(t *testing.T) {
	t.Run("decide_slow_pass_preserves_declared_range_including_0s", func(t *testing.T) {
		recFrom := time.Date(2026, 12, 11, 1, 51, 20, 78_000_000, time.UTC)
		recTo := recFrom.Add(1340 * time.Millisecond)
		fFrom := time.Date(2026, 12, 11, 1, 57, 23, 78_000_000, time.UTC)
		fTo := fFrom.Add(1340 * time.Millisecond)
		recVal := strconv.FormatInt(recFrom.Unix(), 10)
		liveVal := strconv.FormatInt(fFrom.Unix(), 10)

		w := (&Window{
			Rec: Span{From: recFrom, To: recTo, Began: recFrom.Add(-500 * time.Millisecond)},
			F:   Span{From: fFrom, To: fTo, Began: fFrom.Add(-500 * time.Millisecond)},
		}).ComparesOffsets()
		in := iCall(cPath, String, recVal, liveVal, recTo, fTo, w, nil, nil)
		in.Source = cClock(cPath, models.ClockOffset{Min: -time.Second, Max: 0, Res: time.Second})

		ds := Decide(in)
		if len(ds) != 1 || ds[0].Outcome != OutcomeClock || ds[0].Clock == nil {
			t.Fatalf("got %s; want OutcomeClock", oDescribe(ds))
		}
		ck := *ds[0].Clock
		if !ck.Plain() {
			t.Fatalf("declared clock {min:-1s, max:0s} was narrowed to offset %s; want plain clock read including 0s", ck.String())
		}

		// Fast replay (0s delta): must PASS.
		fastFrom := time.Date(2026, 12, 11, 2, 5, 14, 470_000_000, time.UTC)
		fastTo := fastFrom.Add(400 * time.Millisecond)
		fastLeaf := Leaf{Path: cPath, Noise: cPath, Type: String, Value: strconv.FormatInt(fastTo.Unix(), 10)}
		if ok, why := CheckClockRead(cPath, ck, fastLeaf, Span{From: fastFrom, To: fastTo}, true); !ok {
			t.Fatalf("fast replay (0s delta) refused by learned clock %s: %s", ck.String(), why)
		}

		// Slow replay (-1s delta): must also PASS.
		slowLeaf := Leaf{Path: cPath, Noise: cPath, Type: String, Value: strconv.FormatInt(fastTo.Unix()-1, 10)}
		if ok, why := CheckClockRead(cPath, ck, slowLeaf, Span{From: fastFrom, To: fastTo}, true); !ok {
			t.Fatalf("slow replay (-1s delta) refused by learned clock %s: %s", ck.String(), why)
		}

		// Stale value (-5s delta): must stay REFUSED.
		staleLeaf := Leaf{Path: cPath, Noise: cPath, Type: String, Value: strconv.FormatInt(fastTo.Unix()-5, 10)}
		if ok, _ := CheckClockRead(cPath, ck, staleLeaf, Span{From: fastFrom, To: fastTo}, true); ok {
			t.Fatalf("stale replay (-5s delta) unexpectedly accepted by %s", ck.String())
		}
	})

	t.Run("decide_declared_offset_range_not_narrowed_to_single_observed_cut", func(t *testing.T) {
		recTo := time.Date(2026, 12, 11, 1, 51, 30, 500_000_000, time.UTC)
		fTo := time.Date(2026, 12, 11, 1, 57, 30, 500_000_000, time.UTC)
		recVal := strconv.FormatInt(recTo.Add(-60*time.Minute).Unix(), 10)
		liveVal := strconv.FormatInt(fTo.Add(-60*time.Minute).Unix(), 10)
		w := (&Window{
			Rec: Span{From: recTo.Add(-100 * time.Millisecond), To: recTo, Began: recTo.Add(-200 * time.Millisecond)},
			F:   Span{From: fTo.Add(-100 * time.Millisecond), To: fTo, Began: fTo.Add(-200 * time.Millisecond)},
		}).ComparesOffsets()
		in := iCall(cPath, String, recVal, liveVal, recTo, fTo, w, nil, nil)
		in.Source = cClock(cPath, models.ClockOffset{Min: -70 * time.Minute, Max: -50 * time.Minute, Res: time.Second})

		ds := Decide(in)
		if len(ds) != 1 || ds[0].Outcome != OutcomeClock || ds[0].Clock == nil {
			t.Fatalf("got %s; want OutcomeClock", oDescribe(ds))
		}
		ck := *ds[0].Clock

		replayTo := time.Date(2026, 12, 11, 2, 5, 30, 500_000_000, time.UTC)
		replaySpan := Span{From: replayTo.Add(-100 * time.Millisecond), To: replayTo}
		for _, off := range []time.Duration{-55 * time.Minute, -65 * time.Minute} {
			leaf := Leaf{Path: cPath, Noise: cPath, Type: String, Value: strconv.FormatInt(replayTo.Add(off).Unix(), 10)}
			if ok, why := CheckClockRead(cPath, ck, leaf, replaySpan, true); !ok {
				t.Fatalf("offset %v inside declared [-70m,-50m] refused by %s: %s", off, ck.String(), why)
			}
		}
		for _, off := range []time.Duration{-20 * time.Minute, -90 * time.Minute} {
			leaf := Leaf{Path: cPath, Noise: cPath, Type: String, Value: strconv.FormatInt(replayTo.Add(off).Unix(), 10)}
			if ok, _ := CheckClockRead(cPath, ck, leaf, replaySpan, true); ok {
				t.Fatalf("offset %v outside declared [-70m,-50m] unexpectedly accepted by %s", off, ck.String())
			}
		}
	})

	t.Run("http_declared_clock_learned_never_narrows_range", func(t *testing.T) {
		recFrom := time.Date(2026, 12, 11, 1, 51, 20, 78_000_000, time.UTC)
		recTo := recFrom.Add(1340 * time.Millisecond)
		fFrom := time.Date(2026, 12, 11, 1, 57, 23, 78_000_000, time.UTC)
		fTo := fFrom.Add(1340 * time.Millisecond)
		recLeaf := Leaf{Path: cPath, Noise: cPath, Type: String, Value: strconv.FormatInt(recFrom.Unix(), 10)}
		liveLeaf := Leaf{Path: cPath, Noise: cPath, Type: String, Value: strconv.FormatInt(fFrom.Unix(), 10)}
		w := (&Window{
			Rec: Span{From: recFrom, To: recTo, Began: recFrom.Add(-500 * time.Millisecond)},
			F:   Span{From: fFrom, To: fTo, Began: fFrom.Add(-500 * time.Millisecond)},
		}).ComparesOffsets()
		narrowed := models.ClockOffset{
			Min:    -1005293066 * time.Nanosecond,
			Max:    -5293066 * time.Nanosecond,
			Res:    time.Second,
			Layout: "epoch-s",
			Step:   time.Second,
		}
		ln := Learned{
			Kind:     KindClockOffset,
			Offset:   &narrowed,
			Recorded: recLeaf,
			Live:     liveLeaf,
		}
		src := Source{Kind: SourceClock, Rule: cRule, Clock: models.ClockOffset{Min: -time.Second, Max: 0, Res: time.Second}}
		got := DeclaredClockLearned(ln, src, w, false)
		ck, ok := got.Clock()
		if !ok || (got.Kind != KindClockRead && got.Kind != KindClockOffset) {
			t.Fatalf("got kind %s (%s); want clock read", got.Kind, got.Why)
		}
		if !ck.Plain() {
			t.Fatalf("HTTP declared clock {min:-1s, max:0s} was narrowed to offset %s; want plain clock read including 0s", ck.String())
		}
		fastFrom := time.Date(2026, 12, 11, 2, 5, 14, 470_000_000, time.UTC)
		fastTo := fastFrom.Add(400 * time.Millisecond)
		fastLeaf := Leaf{Path: cPath, Noise: cPath, Type: String, Value: strconv.FormatInt(fastTo.Unix(), 10)}
		if ok, why := CheckClockRead(cPath, ck, fastLeaf, Span{From: fastFrom, To: fastTo}, true); !ok {
			t.Fatalf("HTTP fast replay (0s delta) refused by %s: %s", ck.String(), why)
		}
	})

	t.Run("out_of_declared_range_learned_clock_falls_back_to_learned_instead_of_refusing", func(t *testing.T) {
		// Learned offset (+1h) is outside declared Plain {-1s, 0s} rule:
		// declaredClock must preserve the valid learned OutcomeClock rather
		// than converting it into RefusalNoClockRead.
		recTo := time.Date(2026, 12, 11, 1, 51, 30, 500_000_000, time.UTC)
		fTo := time.Date(2026, 12, 11, 1, 57, 30, 500_000_000, time.UTC)
		recVal := strconv.FormatInt(recTo.Add(time.Hour).Unix(), 10)
		liveVal := strconv.FormatInt(fTo.Add(time.Hour).Unix(), 10)
		w := (&Window{
			Rec: Span{From: recTo.Add(-100 * time.Millisecond), To: recTo, Began: recTo.Add(-200 * time.Millisecond)},
			F:   Span{From: fTo.Add(-100 * time.Millisecond), To: fTo, Began: fTo.Add(-200 * time.Millisecond)},
		}).ComparesOffsets()
		in := iCall(cPath, String, recVal, liveVal, recTo, fTo, w, nil, nil)
		in.Source = cClock(cPath, models.ClockOffset{Min: -time.Second, Max: 0, Res: time.Second})
		ds := Decide(in)
		if len(ds) != 1 || ds[0].Outcome != OutcomeClock || ds[0].Clock == nil {
			t.Fatalf("got %s; want preserved OutcomeClock when declared range rejects learned +1h offset", oDescribe(ds))
		}
	})

	t.Run("non_comparable_window_does_not_replace_plain_clock_with_one_sided_declared_rule", func(t *testing.T) {
		// Window without ComparesOffsets: a one-sided declared rule whose
		// CheckClockRead holds in both runs must NOT override a valid Plain
		// clock read when !ComparesOffsets, while ComparesOffsets adopts it.
		recTo := time.Date(2026, 12, 11, 1, 51, 30, 500_000_000, time.UTC)
		fTo := time.Date(2026, 12, 11, 5, 57, 30, 500_000_000, time.UTC)
		wNo := &Window{
			Rec: Span{From: recTo.Add(-100 * time.Millisecond), To: recTo, Began: recTo.Add(-200 * time.Millisecond)},
			F:   Span{From: fTo.Add(-100 * time.Millisecond), To: fTo, Began: fTo.Add(-200 * time.Millisecond)},
		}
		src := Source{Kind: SourceClock, Rule: cRule, Clock: models.ClockOffset{Min: -70 * time.Minute, Max: -50 * time.Minute, Res: time.Second}}
		recOffVal := strconv.FormatInt(recTo.Add(-60*time.Minute).Unix(), 10)
		liveOffVal := strconv.FormatInt(fTo.Add(-60*time.Minute).Unix(), 10)
		if ok, why := CheckClockRead(cPath, src.Clock, Leaf{Path: cPath, Noise: cPath, Type: String, Value: recOffVal}, wNo.Rec, true); !ok {
			t.Fatalf("setup precondition failed: CheckClockRead(rec) = false (%s)", why)
		}
		if ok, why := CheckClockRead(cPath, src.Clock, Leaf{Path: cPath, Noise: cPath, Type: String, Value: liveOffVal}, wNo.F, true); !ok {
			t.Fatalf("setup precondition failed: CheckClockRead(live) = false (%s)", why)
		}
		plainOff := models.ClockOffset{Res: time.Second, Layout: "epoch-s"}
		ln := Learned{
			Kind:     KindClockRead,
			Read:     &plainOff,
			Recorded: Leaf{Path: cPath, Noise: cPath, Type: String, Value: recOffVal},
			Live:     Leaf{Path: cPath, Noise: cPath, Type: String, Value: liveOffVal},
		}
		gotNo := DeclaredClockLearned(ln, src, wNo, false)
		ckNo, okNo := gotNo.Clock()
		if !okNo || !ckNo.Plain() {
			t.Fatalf("DeclaredClockLearned on !ComparesOffsets replaced plain clock with %+v", gotNo)
		}
		wYes := (&Window{Rec: wNo.Rec, F: wNo.F}).ComparesOffsets()
		gotYes := DeclaredClockLearned(ln, src, wYes, false)
		ckYes, okYes := gotYes.Clock()
		if !okYes || ckYes.Plain() || ckYes.Min != -70*time.Minute || ckYes.Max != -50*time.Minute {
			t.Fatalf("DeclaredClockLearned on ComparesOffsets did not adopt declared range: %+v", gotYes)
		}
		// Decide path on !ComparesOffsets with plain values keeps Plain OutcomeClock.
		recVal := strconv.FormatInt(recTo.Unix(), 10)
		liveVal := strconv.FormatInt(fTo.Unix(), 10)
		in := iCall(cPath, String, recVal, liveVal, recTo, fTo, wNo, nil, nil)
		in.Source = cClock(cPath, src.Clock)
		ds := Decide(in)
		if len(ds) != 1 || ds[0].Outcome != OutcomeClock || ds[0].Clock == nil || !ds[0].Clock.Plain() {
			t.Fatalf("Decide on !ComparesOffsets got %s; want preserved Plain OutcomeClock", oDescribe(ds))
		}
	})
}

// TestLowEntropyAndUnchangedFieldNeverBind guards against false variable
// bindings from either (a) an unchanged field inside a changed earlier raw
// reply (such as MongoDB's {"ok":{"$numberDouble":"1.0"}} beside a changed
// localTime) or (b) a low-entropy scalar (such as 1 -> 0 or true -> false)
// from an unrelated startup mock whose entropy cannot distinguish it from
// coincidence.
func TestLowEntropyAndUnchangedFieldNeverBind(t *testing.T) {
	const field = "body.docs.msgs.0.eventDetails.since_provision_s"

	t.Run("unchanged_ok_1_0_in_changed_startup_raw_mock_never_binds", func(t *testing.T) {
		mongoHello := func(localTime string) *models.Mock {
			return &models.Mock{
				Name: "mock-2",
				Kind: models.Mongo,
				Spec: models.MockSpec{
					ReqTimestampMock: oAt.Add(-2 * time.Second),
					ResTimestampMock: oAt.Add(-2*time.Second + 5*time.Millisecond),
					MongoRequests: []models.MongoRequest{{
						Message: &models.MongoOpMessage{Sections: []string{
							`{ SectionSingle msg: {"hello":{"$numberInt":"1"},"$db":"admin"} }`,
						}},
					}},
					MongoResponses: []models.MongoResponse{{
						Message: &models.MongoOpMessage{Sections: []string{
							`{ SectionSingle msg: {"localTime":"` + localTime + `","ok":{"$numberDouble":"1.0"}} }`,
						}},
					}},
				},
			}
		}
		recRaw := RawOf(mongoHello("2026-12-11T01:08:50Z"), true).ServedAs(1).ServedLive(RawOf(mongoHello("2026-12-11T01:35:25Z"), true))
		in := oInput(field, "1", "0", nil, []Raw{recRaw})
		in.Scope = func(string) Scope { return ScopeStartup }
		ds := Decide(in)
		if len(ds) == 0 {
			t.Fatalf("got 0 decisions; want refusal")
		}
		for _, d := range ds {
			if d.Outcome == OutcomeValue {
				t.Fatalf("falsely bound low-entropy field to unchanged mock-2 body.ok: %s (from=%+v)", oDescribe(ds), d.From)
			}
			if d.Outcome == OutcomeFresh {
				t.Fatalf("must fail closed (refused), not learn 1->0 as fresh minted value: %s", oDescribe(ds))
			}
		}
	})

	t.Run("unchanged_field_holding_both_high_entropy_values_never_binds", func(t *testing.T) {
		// High-entropy words ("alpha9999" -> "beta8888") are NOT filtered by
		// lowEntropyCrossScope; movedField's x != y guard alone must refuse a
		// binding when the shared JSON field holding both words stayed
		// unchanged across runs inside a mock that changed elsewhere.
		httpUnchangedTags := func(localTime string) *models.Mock {
			return &models.Mock{
				Name: "mock-2",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: oAt.Add(-2 * time.Second),
					ResTimestampMock: oAt.Add(-2*time.Second + 5*time.Millisecond),
					HTTPReq: &models.HTTPReq{
						Method: "GET",
						URL:    "http://svc.local/status",
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Content-Type": "application/json"},
						Body:       `{"localTime":"` + localTime + `","tags":"alpha9999 beta8888"}`,
					},
				},
			}
		}
		recRaw := RawOf(httpUnchangedTags("2026-12-11T01:08:50Z"), true).ServedAs(1).ServedLive(RawOf(httpUnchangedTags("2026-12-11T01:35:25Z"), true))
		in := oInput("body.docs.msgs.0.eventDetails.tag", "alpha9999", "beta8888", nil, []Raw{recRaw})
		in.Scope = func(string) Scope { return ScopeStartup }
		ds := Decide(in)
		if len(ds) != 1 || ds[0].Outcome != OutcomeRefused {
			t.Fatalf("high-entropy words in unchanged field must be refused, got %s", oDescribe(ds))
		}
	})

	t.Run("unrelated_changed_single_digit_scalar_never_binds", func(t *testing.T) {
		unrelated := oCarried("mock-2", "body.matchedCount", "1", "0", 2*time.Second, time.Second, 1)
		in := oInput(field, "1", "0", []Earlier{unrelated}, nil)
		in.Scope = func(string) Scope { return ScopeStartup }
		ds := Decide(in)
		if len(ds) == 0 {
			t.Fatalf("got 0 decisions; want refusal")
		}
		for _, d := range ds {
			if d.Outcome == OutcomeValue {
				t.Fatalf("falsely bound 1-digit scalar 1->0 to unrelated mock-2: %s (from=%+v)", oDescribe(ds), d.From)
			}
			if d.Outcome == OutcomeFresh {
				t.Fatalf("must fail closed (refused), not learn 1->0 as fresh: %s", oDescribe(ds))
			}
		}
	})

	t.Run("unrelated_changed_boolean_never_binds", func(t *testing.T) {
		unrelated := oCarried("mock-2", "body.enabled", "true", "false", 2*time.Second, time.Second, 1)
		in := oInput("body.docs.msgs.0.active", "true", "false", []Earlier{unrelated}, nil)
		in.Scope = func(string) Scope { return ScopeStartup }
		ds := Decide(in)
		if len(ds) == 0 {
			t.Fatalf("got 0 decisions; want refusal")
		}
		for _, d := range ds {
			if d.Outcome == OutcomeValue {
				t.Fatalf("falsely bound 1-bit boolean true->false to unrelated mock-2: %s (from=%+v)", oDescribe(ds), d.From)
			}
			if d.Outcome == OutcomeFresh {
				t.Fatalf("must fail closed (refused), not learn true->false as fresh: %s", oDescribe(ds))
			}
		}
	})

	t.Run("client_given_and_high_entropy_bindings_preserved", func(t *testing.T) {
		given := Earlier{
			Mock:        "test case post-orders-1",
			Given:       true,
			incoming:    true,
			At:          oAt.Add(-2 * time.Second),
			arrivedRec:  oAt.Add(-2 * time.Second),
			arrivedLive: oAt.Add(-2 * time.Second),
			Seen: []Seen{{
				Side:  Request,
				Leaf:  Leaf{Path: "body.order", Noise: "body.order", Type: String, Value: "order-17"},
				Live:  "order-18",
				Place: "body.order",
			}},
		}
		ds := Decide(oInput("body.cmd.filter.order", "order-17", "order-18", []Earlier{given}, nil))
		if len(ds) != 1 || ds[0].Outcome != OutcomeValue || !strings.Contains(ds[0].From.Mock, "post-orders-1") {
			t.Fatalf("client-given order-17->order-18 must stay bound: got %s", oDescribe(ds))
		}

		givenOneDigit := Earlier{
			Mock:        "test case post-flag-1",
			Given:       true,
			incoming:    true,
			At:          oAt.Add(-2 * time.Second),
			arrivedRec:  oAt.Add(-2 * time.Second),
			arrivedLive: oAt.Add(-2 * time.Second),
			Seen: []Seen{{
				Side:  Request,
				Leaf:  Leaf{Path: "body.flag", Noise: "body.flag", Type: String, Value: "1"},
				Live:  "0",
				Place: "body.flag",
			}},
		}
		dsFlag := Decide(oInput("body.cmd.filter.flag", "1", "0", []Earlier{givenOneDigit}, nil))
		if len(dsFlag) != 1 || dsFlag[0].Outcome != OutcomeValue || !strings.Contains(dsFlag[0].From.Mock, "post-flag-1") {
			t.Fatalf("client-given 1->0 must stay bound: got %s", oDescribe(dsFlag))
		}

		hiSrc := oCarried("mock-9", "body.token", "a1b2c3d4", "e5f60718", 2*time.Second, time.Second, 1)
		inHi := oInput("body.cmd.filter.token", "a1b2c3d4", "e5f60718", []Earlier{hiSrc}, nil)
		inHi.Scope = func(string) Scope { return ScopeStartup }
		ds2 := Decide(inHi)
		if len(ds2) != 1 || ds2[0].Outcome != OutcomeValue || ds2[0].From.Mock != "mock-9" {
			t.Fatalf("32-bit hex token from startup mock must stay bound: got %s", oDescribe(ds2))
		}

		inTestSmall := oCarried("mock-10", "body.seq", "1", "0", 2*time.Second, time.Second, 1)
		ds3 := Decide(oInput("body.cmd.filter.seq", "1", "0", []Earlier{inTestSmall}, nil))
		if len(ds3) != 1 || ds3[0].Outcome != OutcomeValue || ds3[0].From.Mock != "mock-10" {
			t.Fatalf("in-test single-digit scalar must stay bound: got %s", oDescribe(ds3))
		}
	})
}
