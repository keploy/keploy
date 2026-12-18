package learn

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func TestTestClockPlaces_MarksPatchedClockReadsAndGivesT2ByForm(t *testing.T) {
	recBegan := time.Date(2026, 11, 28, 16, 23, 41, 100_000_000, time.UTC)
	recReqAt := recBegan.Add(50 * time.Millisecond)       // 16:23:41.150 (second 41)
	recPrevCallAt := recBegan.Add(905 * time.Millisecond) // 16:23:42.005 (second 42)
	recAuditAt := recBegan.Add(920 * time.Millisecond)    // 16:23:42.020 (second 42)

	liveRealBegan := time.Now()
	liveShownBegan := recBegan.Add(FullRoundLead)               // 16:24:42.645
	liveReqReal := liveRealBegan.Add(50 * time.Millisecond)     // shown 16:24:42.695
	liveReqShown := liveShownBegan.Add(50 * time.Millisecond)   // 16:24:42.695 (second 42)
	livePrevShown := liveShownBegan.Add(400 * time.Millisecond) // 16:24:43.045 (second 43)
	liveAuditReal := liveRealBegan.Add(420 * time.Millisecond)
	liveAuditShown := liveShownBegan.Add(420 * time.Millisecond) // 16:24:43.065 (second 43)

	recSec := strconv.FormatInt(recReqAt.Unix(), 10)
	liveSec := strconv.FormatInt(liveReqShown.Unix(), 10)
	recStarted := strconv.FormatInt(recReqAt.Unix()-60, 10)
	liveStarted := strconv.FormatInt(liveReqShown.Unix()-60, 10)
	recMs := strconv.FormatInt(recReqAt.UnixMilli(), 10)
	liveMs := strconv.FormatInt(liveReqShown.UnixMilli(), 10)
	recUs := strconv.FormatInt(recReqAt.UnixMicro(), 10)
	liveUs := strconv.FormatInt(liveReqShown.UnixMicro(), 10)
	recNs := strconv.FormatInt(recReqAt.UnixNano(), 10)
	liveNs := strconv.FormatInt(liveReqShown.UnixNano(), 10)
	recRFC := recReqAt.UTC().Format(time.RFC3339)
	liveRFC := liveReqShown.UTC().Format(time.RFC3339)

	makeTracker := func(withPatchedClock bool) *Tracker {
		tr := NewTracker()
		tr.SetClientTests(true)
		tr.SetAppClock(func(real time.Time) (time.Time, bool) {
			return liveShownBegan.Add(real.Sub(liveRealBegan)), true
		})
		if withPatchedClock {
			tr.SetTestClockShown(func(from, to time.Time) ([]Span, bool) {
				if from.IsZero() || to.IsZero() || to.Before(from) {
					return nil, false
				}
				return []Span{{
					From: liveShownBegan.Add(from.Sub(liveRealBegan)),
					To:   liveShownBegan.Add(to.Sub(liveRealBegan)),
				}}, true
			})
		}
		tr.RecordedBegin(recBegan)
		tr.BeginAt(liveRealBegan)
		return tr
	}

	recBody := `{"startedAt":` + recStarted + `,"stoppedAt":` + recSec + `,"ms":` + recMs + `,"us":` + recUs + `,"ns":` + recNs +
		`,"rfc":"` + recRFC + `","fixed":1767225600,"count":42,"label":"ok","appName":"[E2E] app-` + recNs + `","uuid":"0193748a-b123-7abc-8def-0123456789ab"}`
	liveBody := `{"startedAt":` + liveStarted + `,"stoppedAt":` + liveSec + `,"ms":` + liveMs + `,"us":` + liveUs + `,"ns":` + liveNs +
		`,"rfc":"` + liveRFC + `","fixed":1767225600,"count":42,"label":"ok","appName":"[E2E] app-` + liveNs + `","uuid":"01937499-c456-7def-8abc-fedcba987654"}`

	recReq := &models.HTTPReq{
		Method:    models.Method("POST"),
		URL:       "http://api/k8s-proxy/recording-runs",
		Header:    map[string]string{"Content-Type": "application/json"},
		Body:      recBody,
		Timestamp: recReqAt,
	}
	liveReq := &models.HTTPReq{
		Method:    models.Method("POST"),
		URL:       "http://api/k8s-proxy/recording-runs",
		Header:    map[string]string{"Content-Type": "application/json"},
		Body:      liveBody,
		Timestamp: liveReqReal,
	}

	t.Run("patched test clock marks only actual clock reads as Seen.Clock", func(t *testing.T) {
		tr := makeTracker(true)
		tr.SetCases([]ClientCase{{Name: "test-46", Req: recReq}})
		if !tr.Incoming(liveReq, "", liveReqReal) {
			t.Fatal("incoming request did not pair with test-46")
		}
		_, earlier, _, _ := tr.Test()
		if len(earlier) != 1 {
			t.Fatalf("got %d earlier places; want 1", len(earlier))
		}
		clockByPath := map[string]bool{}
		for _, s := range earlier[0].Seen {
			clockByPath[s.Leaf.Path] = s.Clock
		}
		for _, wantTrue := range []string{"body.stoppedAt", "body.ms", "body.us", "body.ns", "body.rfc"} {
			if !clockByPath[wantTrue] {
				t.Errorf("%s: Seen.Clock=false; want true", wantTrue)
			}
		}
		for _, wantFalse := range []string{"body.startedAt", "body.fixed", "body.count", "body.label", "body.appName", "body.uuid"} {
			if clockByPath[wantFalse] {
				t.Errorf("FALSE GREEN? %s: Seen.Clock=true; want false (exact bind kept)", wantFalse)
			}
		}
	})

	t.Run("top-level JSON array enforces live type and rejects number-to-string mismatch", func(t *testing.T) {
		tr := makeTracker(true)
		arrRec := &models.HTTPReq{
			Method:    models.Method("POST"),
			URL:       "http://api/batch-runs",
			Header:    map[string]string{"Content-Type": "application/json"},
			Body:      `[{"stoppedAt":` + recSec + `,"changedType":` + recSec + `}]`,
			Timestamp: recReqAt,
		}
		arrLive := &models.HTTPReq{
			Method:    models.Method("POST"),
			URL:       "http://api/batch-runs",
			Header:    map[string]string{"Content-Type": "application/json"},
			Body:      `[{"stoppedAt":` + liveSec + `,"changedType":"` + liveSec + `"}]`,
			Timestamp: liveReqReal,
		}
		tr.SetCases([]ClientCase{{Name: "test-47", Req: arrRec}})
		if !tr.Incoming(arrLive, "", liveReqReal) {
			t.Fatal("incoming batch request did not pair")
		}
		_, earlier, _, _ := tr.Test()
		clockByPath := map[string]bool{}
		for _, s := range earlier[0].Seen {
			clockByPath[s.Leaf.Path] = s.Clock
		}
		if !clockByPath["body[0].stoppedAt"] {
			t.Errorf("body[0].stoppedAt: Seen.Clock=false; want true")
		}
		if clockByPath["body[0].changedType"] {
			t.Errorf("FALSE GREEN? body[0].changedType changed number->string across runs: Seen.Clock=true; want false")
		}
	})

	t.Run("unpatched test binary marks nothing as Seen.Clock", func(t *testing.T) {
		tr := makeTracker(false)
		tr.SetCases([]ClientCase{{Name: "test-46", Req: recReq}})
		if !tr.Incoming(liveReq, "", liveReqReal) {
			t.Fatal("incoming request did not pair")
		}
		_, earlier, _, _ := tr.Test()
		for _, s := range earlier[0].Seen {
			if s.Clock {
				t.Errorf("unpatched test binary marked %s as Seen.Clock=true; want false", s.Leaf.Path)
			}
		}
	})

	t.Run("same-second audit insert gets T2 form when test clock is patched, exact when unpatched or strict", func(t *testing.T) {
		const auditPath = "documents[0].audited_at"
		win := &Window{
			Rec: Span{From: recPrevCallAt, To: recAuditAt, Began: recBegan},
			F:   Span{From: livePrevShown, To: liveAuditShown, Began: liveShownBegan},
		}
		runDecide := func(patched, timeForm bool, path string) Decision {
			tr := makeTracker(patched)
			tr.SetCases([]ClientCase{{Name: "test-46", Req: recReq}})
			if !tr.Incoming(liveReq, "", liveReqReal) {
				t.Fatal("incoming request did not pair")
			}
			_, earlier, _, _ := tr.Test()
			ds := Decide(Input{
				Test:     "TestAutoReplayHistory",
				Mock:     "mock-1625",
				At:       recAuditAt,
				Arrived:  liveAuditReal,
				RecBegan: recBegan,
				Drift:    []string{path},
				Earlier:  earlier,
				Drifts:   tr.Drifts(),
				TimeForm: timeForm,
				Rec:      Shape{Leaves: map[string]Leaf{path: {Path: path, Noise: path, Type: Number, Value: recSec}}},
				Live:     Shape{Leaves: map[string]Leaf{path: {Path: path, Noise: path, Type: Number, Value: liveSec}}},
				Window:   win,
			})
			if len(ds) != 1 {
				t.Fatalf("got %d decisions; want 1", len(ds))
			}
			return ds[0]
		}

		// Patched + T2 default: Step 2 binds to the incoming test request slot
		// with From.Client=true and From.Clock=true, and timeDefault attaches
		// ByForm ("number 9999999999").
		d := runDecide(true, true, auditPath)
		if d.Outcome != OutcomeValue || !d.From.Client || !d.From.Clock || d.Clock != nil ||
			d.ByForm == nil || d.ByForm.Form != "number 9999999999" ||
			!strings.Contains(d.ByForm.Why, "read of the test's patched clock") {
			t.Fatalf("patched T2: got outcome=%v From.Client=%v From.Clock=%v ByForm=%+v Clock=%+v Line=%q; want OutcomeValue with ByForm number 9999999999",
				d.Outcome, d.From.Client, d.From.Clock, d.ByForm, d.Clock, d.Line)
		}

		// Unpatched: stays exact OutcomeValue with From.Clock=false and ByForm == nil.
		unpatched := runDecide(false, true, auditPath)
		if unpatched.Outcome != OutcomeValue || !unpatched.From.Client || unpatched.From.Clock || unpatched.ByForm != nil || unpatched.Clock != nil {
			t.Fatalf("unpatched: got outcome=%v From.Client=%v From.Clock=%v ByForm=%+v Clock=%+v; want exact OutcomeValue without ByForm",
				unpatched.Outcome, unpatched.From.Client, unpatched.From.Clock, unpatched.ByForm, unpatched.Clock)
		}

		// Strict times (mock.times: strict, TimeForm=false):
		// Because incoming test requests are Given slots (Step 2 runs before
		// Steps 5-7) and timeDefault runs only when TimeForm=true, strict mode
		// keeps the exact copy bind (OutcomeValue, ByForm=nil, Clock=nil) with
		// zero provenance change — both with a call window and without one.
		strict := runDecide(true, false, auditPath)
		if strict.Outcome != OutcomeValue || !strict.From.Client || !strict.From.Clock || strict.ByForm != nil || strict.Clock != nil {
			t.Fatalf("strict times (patched+window): got outcome=%v From.Client=%v From.Clock=%v ByForm=%+v Clock=%+v; want exact OutcomeValue (ByForm=nil, Clock=nil)",
				strict.Outcome, strict.From.Client, strict.From.Clock, strict.ByForm, strict.Clock)
		}

		unpatchedStrict := runDecide(false, false, auditPath)
		if unpatchedStrict.Outcome != OutcomeValue || !unpatchedStrict.From.Client || unpatchedStrict.From.Clock || unpatchedStrict.ByForm != nil || unpatchedStrict.Clock != nil {
			t.Fatalf("strict times (unpatched): got outcome=%v From.Client=%v From.Clock=%v ByForm=%+v Clock=%+v; want exact OutcomeValue",
				unpatchedStrict.Outcome, unpatchedStrict.From.Client, unpatchedStrict.From.Clock, unpatchedStrict.ByForm, unpatchedStrict.Clock)
		}

		trNoWin := makeTracker(true)
		trNoWin.SetCases([]ClientCase{{Name: "test-46", Req: recReq}})
		if !trNoWin.Incoming(liveReq, "", liveReqReal) {
			t.Fatal("incoming request did not pair (no window)")
		}
		_, earlierNoWin, _, _ := trNoWin.Test()
		noWinStrictDS := Decide(Input{
			Test:     "TestAutoReplayHistory",
			Mock:     "mock-1625",
			At:       recAuditAt,
			Arrived:  liveAuditReal,
			RecBegan: recBegan,
			Drift:    []string{auditPath},
			Earlier:  earlierNoWin,
			Drifts:   trNoWin.Drifts(),
			TimeForm: false,
			Rec:      Shape{Leaves: map[string]Leaf{auditPath: {Path: auditPath, Noise: auditPath, Type: Number, Value: recSec}}},
			Live:     Shape{Leaves: map[string]Leaf{auditPath: {Path: auditPath, Noise: auditPath, Type: Number, Value: liveSec}}},
			Window:   nil,
		})
		if len(noWinStrictDS) != 1 {
			t.Fatalf("strict times (no window): got %d decisions; want 1", len(noWinStrictDS))
		}
		noWinStrict := noWinStrictDS[0]
		if noWinStrict.Outcome != OutcomeValue || !noWinStrict.From.Client || !noWinStrict.From.Clock || noWinStrict.ByForm != nil || noWinStrict.Clock != nil {
			t.Fatalf("strict times (patched, no window): got outcome=%v From.Client=%v From.Clock=%v ByForm=%+v Clock=%+v; want exact OutcomeValue (ByForm=nil, Clock=nil)",
				noWinStrict.Outcome, noWinStrict.From.Client, noWinStrict.From.Clock, noWinStrict.ByForm, noWinStrict.Clock)
		}

		// Key place (_id): never gets T2 by-form.
		atID := runDecide(true, true, "documents[0]._id")
		if atID.ByForm != nil || (atID.Clock != nil && atID.Clock.Form != "") {
			t.Fatalf("key place _id: got ByForm=%v Clock=%v; want no by-form", atID.ByForm, atID.Clock)
		}
	})

	t.Run("BoundTimeLearned gives T2 ByForm for client test clock place", func(t *testing.T) {
		win := &Window{
			Rec: Span{From: recPrevCallAt, To: recAuditAt, Began: recBegan},
			F:   Span{From: livePrevShown, To: liveAuditShown, Began: liveShownBegan},
		}
		ln := Learned{
			Kind:     KindVariable,
			Recorded: Leaf{Path: "body.audited_at", Type: Number, Value: recSec},
			Live:     Leaf{Path: "body.audited_at", Type: Number, Value: liveSec},
			From:     Place{Mock: "test case test-46", Path: "body.stoppedAt", Whole: true, Client: true, Clock: true},
		}
		got := BoundTimeLearned(ln, false, win, true)
		if got.ByForm == nil || got.ByForm.Form != "number 9999999999" {
			t.Fatalf("BoundTimeLearned(client clock): got ByForm=%+v; want number 9999999999", got.ByForm)
		}
		if !strings.Contains(got.ByForm.Why, "read of the test's patched clock") {
			t.Errorf("BoundTimeLearned(client clock): why=%q; want mention of test's patched clock", got.ByForm.Why)
		}
	})
}

func TestTestClockBindFormAndHoldsBoundClockForm(t *testing.T) {
	recBegan := time.Date(2026, 11, 28, 16, 23, 41, 100_000_000, time.UTC)
	recReqAt := recBegan.Add(50 * time.Millisecond)

	liveRealBegan := time.Now()
	liveShownBegan := recBegan.Add(25 * time.Second)
	liveReqReal := liveRealBegan.Add(50 * time.Millisecond)
	liveReqShown := liveShownBegan.Add(50 * time.Millisecond)

	tr := NewTracker()
	tr.SetAppZone(time.FixedZone("IST", 5*3600+30*60))
	tr.SetTestClockShown(func(from, to time.Time) ([]Span, bool) {
		if from.IsZero() || to.IsZero() || to.Before(from) {
			return nil, false
		}
		return []Span{{
			From: liveShownBegan.Add(from.Sub(liveRealBegan)),
			To:   liveShownBegan.Add(to.Sub(liveRealBegan)),
		}}, true
	})
	tr.RecordedBegin(recBegan)
	tr.BeginAt(liveRealBegan)

	recSec := strconv.FormatInt(recReqAt.Unix(), 10)
	liveSec := strconv.FormatInt(liveReqShown.Unix(), 10)

	// Epoch s, ms, us, ns, RFC3339, and app-zone wall clock all succeed.
	for _, tc := range []struct {
		name     string
		rec      Leaf
		live     Leaf
		wantForm string
	}{
		{"epoch seconds number", Leaf{Type: Number, Value: recSec}, Leaf{Type: Number, Value: liveSec}, "number 9999999999"},
		{"epoch ms number", Leaf{Type: Number, Value: strconv.FormatInt(recReqAt.UnixMilli(), 10)}, Leaf{Type: Number, Value: strconv.FormatInt(liveReqShown.UnixMilli(), 10)}, "number 9999999999999"},
		{"epoch us number", Leaf{Type: Number, Value: strconv.FormatInt(recReqAt.UnixMicro(), 10)}, Leaf{Type: Number, Value: strconv.FormatInt(liveReqShown.UnixMicro(), 10)}, "number 9999999999999999"},
		{"epoch ns number", Leaf{Type: Number, Value: strconv.FormatInt(recReqAt.UnixNano(), 10)}, Leaf{Type: Number, Value: strconv.FormatInt(liveReqShown.UnixNano(), 10)}, "number 9999999999999999999"},
		{"RFC3339 string", Leaf{Type: String, Value: recReqAt.UTC().Format(time.RFC3339)}, Leaf{Type: String, Value: liveReqShown.UTC().Format(time.RFC3339)}, "text 9999-99-99a99:99:99a"},
		{"wall clock in app zone", Leaf{Type: String, Value: recReqAt.In(time.FixedZone("IST", 5*3600+30*60)).Format("2006-01-02 15:04:05")}, Leaf{Type: String, Value: liveReqShown.In(time.FixedZone("IST", 5*3600+30*60)).Format("2006-01-02 15:04:05")}, "text 9999-99-99 99:99:99"},
		// Negative controls:
		{"startedAt = now - 60", Leaf{Type: Number, Value: strconv.FormatInt(recReqAt.Unix()-60, 10)}, Leaf{Type: Number, Value: strconv.FormatInt(liveReqShown.Unix()-60, 10)}, ""},
		{"fixed instant 2026-01-01", Leaf{Type: Number, Value: "1767225600"}, Leaf{Type: Number, Value: "1767225600"}, ""},
		{"type mismatch rec number vs live string", Leaf{Type: Number, Value: recSec}, Leaf{Type: String, Value: liveSec}, ""},
		{"magnitude mismatch s vs ms", Leaf{Type: Number, Value: recSec}, Leaf{Type: Number, Value: strconv.FormatInt(liveReqShown.UnixMilli(), 10)}, ""},
		{"plain integer", Leaf{Type: Number, Value: "42"}, Leaf{Type: Number, Value: "43"}, ""},
		{"UUIDv7", Leaf{Type: String, Value: "0193748a-b123-7abc-8def-0123456789ab"}, Leaf{Type: String, Value: "01937499-c456-7def-8abc-fedcba987654"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tr.TestClockBindForm(tc.rec, tc.live, recReqAt, liveReqReal); got != tc.wantForm {
				t.Fatalf("TestClockBindForm(%s) = %q; want %q", tc.name, got, tc.wantForm)
			}
		})
	}

	// Non-monotonic wire arrival timestamp (time.Unix(0, n) as returned by
	// ingress LastReadTime) must still succeed when beganAt is monotonic and
	// testClockShown enforces monotonic bounds (as enterprise Clock.Shown does).
	t.Run("non-monotonic arrival falls back to monotonic time.Now upper bound", func(t *testing.T) {
		strictTr := NewTracker()
		strictTr.SetTestClockShown(func(from, to time.Time) ([]Span, bool) {
			if !hasMonotonicReading(from) || !hasMonotonicReading(to) || to.Before(from) {
				return nil, false
			}
			return []Span{{
				From: liveShownBegan.Add(from.Sub(liveRealBegan)),
				To:   liveShownBegan.Add(to.Sub(liveRealBegan)),
			}}, true
		})
		strictTr.RecordedBegin(recBegan)
		strictTr.BeginAt(liveRealBegan)
		wallOnlyArrival := time.Unix(0, liveReqReal.UnixNano())
		if hasMonotonicReading(wallOnlyArrival) {
			t.Fatal("precondition: time.Unix must not carry monotonic reading")
		}
		if got := strictTr.TestClockBindForm(Leaf{Type: Number, Value: recSec}, Leaf{Type: Number, Value: liveSec}, recReqAt, wallOnlyArrival); got != "number 9999999999" {
			t.Fatalf("wall-only arrival TestClockBindForm = %q; want number 9999999999", got)
		}
	})

	// Unpatched test binary (SetTestClockShown(nil) or returning false) returns "".
	tr.SetTestClockShown(nil)
	if got := tr.TestClockBindForm(Leaf{Type: Number, Value: recSec}, Leaf{Type: Number, Value: liveSec}, recReqAt, liveReqReal); got != "" {
		t.Fatalf("unpatched tracker returned %q; want empty", got)
	}
	tr.SetTestClockShown(func(from, to time.Time) ([]Span, bool) { return nil, false })
	if got := tr.TestClockBindForm(Leaf{Type: Number, Value: recSec}, Leaf{Type: Number, Value: liveSec}, recReqAt, liveReqReal); got != "" {
		t.Fatalf("false-returning TestClockShown returned %q; want empty", got)
	}

	// HoldsBoundClockForm checks:
	recNum := Leaf{Type: Number, Value: recSec}
	liveNextNum := Leaf{Type: Number, Value: strconv.FormatInt(liveReqShown.Unix()+1, 10)}
	recStrNum := Leaf{Type: String, Value: recSec}
	liveNextStrNum := Leaf{Type: String, Value: strconv.FormatInt(liveReqShown.Unix()+1, 10)}

	for _, tc := range []struct {
		name      string
		clockForm string
		place     string
		rec, live Leaf
		timeForm  bool
		want      bool
	}{
		{"same-magnitude next second (number)", "number 9999999999", "body.audited_at", recNum, liveNextNum, true, true},
		{"cross-protocol Mongo $numberLong string form", "number 9999999999", "body.cmd.documents.0.audited_at.$numberLong#0", recStrNum, liveNextStrNum, true, true},
		{"strict mode refuses", "number 9999999999", "body.audited_at", recNum, liveNextNum, false, false},
		{"empty clockForm (non-clock bind) refuses", "", "body.audited_at", recNum, liveNextNum, true, false},
		{"wrong magnitude ms vs s refuses", "number 9999999999", "body.audited_at", recNum, Leaf{Type: Number, Value: strconv.FormatInt(liveReqShown.UnixMilli(), 10)}, true, false},
		{"wrong type string vs number refuses", "number 9999999999", "body.audited_at", recNum, liveNextStrNum, true, false},
		{"non-time string refuses", "number 9999999999", "body.audited_at", recStrNum, Leaf{Type: String, Value: "not-a-time"}, true, false},
		{"both non-time strings refuse", "number 9999999999", "body.audited_at", Leaf{Type: String, Value: "not-a-time"}, Leaf{Type: String, Value: "also-not-a-time"}, true, false},
		{"key place _id refuses", "number 9999999999", "documents[0]._id", recNum, liveNextNum, true, false},
		{"key place _id#0 refuses", "number 9999999999", "body.cmd.documents.0._id#0", recStrNum, liveNextStrNum, true, false},
		{"key place body[\"_id\"] refuses", "number 9999999999", `body["_id"]`, recNum, liveNextNum, true, false},
		{"key place url.path.2 refuses", "number 9999999999", "url.path.2", recStrNum, liveNextStrNum, true, false},
		{"key place url.path[2] refuses", "number 9999999999", "url.path[2]", recStrNum, liveNextStrNum, true, false},
		{"UUID refuses", "text 9999-99-99a99:99:99a", "body.id", Leaf{Type: String, Value: "0193748a-b123-7abc-8def-0123456789ab"}, Leaf{Type: String, Value: "01937499-c456-7def-8abc-fedcba987654"}, true, false},
	} {
		t.Run("HoldsBoundClockForm/"+tc.name, func(t *testing.T) {
			if got := HoldsBoundClockForm(tc.clockForm, tc.place, tc.rec, tc.live, tc.timeForm); got != tc.want {
				t.Fatalf("HoldsBoundClockForm = %v; want %v", got, tc.want)
			}
		})
	}
}

// A time the test sends as a key (a URL path segment, an _id at any depth)
// names what the call fetches or writes: it stays a variable, bound exactly.
// Neither the learn step (Seen.Clock) nor the replay's case binds
// (TestClockBindForm, whose ClockForm every non-key use of the variable would
// then pass by form alone) treats it as a read of the test's clock.
func TestTestClockKeySourcesStayExact(t *testing.T) {
	recBegan := time.Date(2026, 11, 28, 16, 23, 41, 100_000_000, time.UTC)
	recReqAt := recBegan.Add(50 * time.Millisecond)
	liveRealBegan := time.Now()
	liveShownBegan := recBegan.Add(25 * time.Second)
	liveReqReal := liveRealBegan.Add(50 * time.Millisecond)
	liveReqShown := liveShownBegan.Add(50 * time.Millisecond)
	recSec := strconv.FormatInt(recReqAt.Unix(), 10)
	liveSec := strconv.FormatInt(liveReqShown.Unix(), 10)

	newTr := func() *Tracker {
		tr := NewTracker()
		tr.SetClientTests(true)
		tr.SetTestClockShown(func(from, to time.Time) ([]Span, bool) {
			if from.IsZero() || to.IsZero() || to.Before(from) {
				return nil, false
			}
			return []Span{{From: liveShownBegan.Add(from.Sub(liveRealBegan)), To: liveShownBegan.Add(to.Sub(liveRealBegan))}}, true
		})
		tr.RecordedBegin(recBegan)
		tr.BeginAt(liveRealBegan)
		return tr
	}

	t.Run("learn step marks no key leaf Seen.Clock", func(t *testing.T) {
		tr := newTr()
		rec := &models.HTTPReq{Method: "PUT", URL: "http://api/runs/" + recSec, Header: map[string]string{"Content-Type": "application/json"},
			Body: `{"_id":` + recSec + `,"ref":{"_id":` + recSec + `},"stoppedAt":` + recSec + `}`, Timestamp: recReqAt}
		live := &models.HTTPReq{Method: "PUT", URL: "http://api/runs/" + liveSec, Header: map[string]string{"Content-Type": "application/json"},
			Body: `{"_id":` + liveSec + `,"ref":{"_id":` + liveSec + `},"stoppedAt":` + liveSec + `}`, Timestamp: liveReqReal}
		tr.SetCases([]ClientCase{{Name: "test-1", Req: rec}})
		if !tr.Incoming(live, "", liveReqReal) {
			t.Fatal("incoming request did not pair with test-1")
		}
		_, earlier, _, _ := tr.Test()
		if len(earlier) != 1 {
			t.Fatalf("got %d earlier places; want 1", len(earlier))
		}
		clock := map[string]bool{}
		for _, s := range earlier[0].Seen {
			clock[s.Leaf.Path] = s.Clock
		}
		if !clock["body.stoppedAt"] {
			t.Errorf("body.stoppedAt: Seen.Clock=false; want true (control)")
		}
		for _, key := range []string{"url.path.1", "body._id", "body.ref._id"} {
			if clock[key] {
				t.Errorf("FALSE GREEN? key %s: Seen.Clock=true; want false (a key stays a variable)", key)
			}
		}
	})

	t.Run("replay binds give no ClockForm at a key place", func(t *testing.T) {
		tr := newTr()
		for _, tc := range []struct {
			place string
			typ   Type
		}{{"url.path[1]", String}, {"url.path.1", String}, {"body._id", Number}, {`body["_id"]`, Number}, {"body.ref._id", Number}, {"body.id#0", String}} {
			place := tc.place
			if place == "body.id#0" {
				place = "body._id#0"
			}
			if got := tr.TestClockBindForm(Leaf{Path: place, Type: tc.typ, Value: recSec}, Leaf{Path: place, Type: tc.typ, Value: liveSec}, recReqAt, liveReqReal); got != "" {
				t.Errorf("FALSE GREEN? TestClockBindForm at key %s = %q; want \"\"", place, got)
			}
		}
		if got := tr.TestClockBindForm(Leaf{Path: "body.stoppedAt", Type: Number, Value: recSec}, Leaf{Path: "body.stoppedAt", Type: Number, Value: liveSec}, recReqAt, liveReqReal); got != "number 9999999999" {
			t.Errorf("control body.stoppedAt: TestClockBindForm = %q; want number 9999999999", got)
		}
	})

	// Each run's half of the proof stands alone. The hooks hand the run's
	// clock spans whenever keploy mock runs on a clock file, whether or not
	// the test binary reads that clock: a harness on the real clock sends the
	// real instant, which the shown spans do not hold (live), and a value the
	// recording did not read in its test's span stays exact (rec).
	t.Run("each run's span must hold its own value", func(t *testing.T) {
		tr := newTr()
		realSec := strconv.FormatInt(liveReqReal.Unix()+3600, 10)
		if got := tr.TestClockBindForm(Leaf{Path: "body.stoppedAt", Type: Number, Value: recSec}, Leaf{Path: "body.stoppedAt", Type: Number, Value: realSec}, recReqAt, liveReqReal); got != "" {
			t.Errorf("FALSE GREEN? live value outside the test clock's spans: TestClockBindForm = %q; want \"\"", got)
		}
		oldSec := strconv.FormatInt(recBegan.Unix()-3600, 10)
		if got := tr.TestClockBindForm(Leaf{Path: "body.stoppedAt", Type: Number, Value: oldSec}, Leaf{Path: "body.stoppedAt", Type: Number, Value: liveSec}, recReqAt, liveReqReal); got != "" {
			t.Errorf("FALSE GREEN? recorded value outside its test's span: TestClockBindForm = %q; want \"\"", got)
		}
	})
}
