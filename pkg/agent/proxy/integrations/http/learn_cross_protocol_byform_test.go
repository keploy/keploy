package http

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
)

// An HTTP PUT JSON field (updatedAt, RFC3339 seconds) bound to an earlier raw
// recording of another protocol (from.Side == "") falls back to its ByForm
// clock check under the time default instead of refusing the call. Every
// fail-closed case stays refused: strict mode (TimeForm off), undeclared
// non-clock values, non-time values, partial word matches, SetAside places,
// UUIDs, out-of-window epochs, and structured Response places.
func TestCrossProtocolBoundTimeFallsBackToForm(t *testing.T) {
	const field = "body.data.updatedAt"
	recAt := time.Date(2026, 11, 11, 18, 35, 46, 0, time.UTC)
	liveAt := time.Date(2026, 11, 11, 18, 37, 5, 0, time.UTC)
	window := &learn.Window{
		Rec: learn.Span{From: recAt.Add(-200 * time.Millisecond), To: recAt},
		F:   learn.Span{From: liveAt.Add(-200 * time.Millisecond), To: liveAt},
	}
	recStr := recAt.Format(time.RFC3339)
	liveStr := liveAt.Format(time.RFC3339)
	otherZone := liveAt.In(time.FixedZone("IST", 5*3600+30*60)).Format(time.RFC3339)
	secs := func(at time.Time) string { return strconv.FormatInt(at.Unix(), 10) }

	refusal := field + " carries a value the test's recording holds earlier (in mock-3098), where keploy cannot bind it yet: a call of another protocol, or inside its payload"
	m := &models.Mock{Name: "mock-3100"}
	jsonReq := learn.Shape{Fixed: map[string]string{"body": "json"}}
	clockRule := func(path string) func(string) []models.DeclaredSource {
		return func(string) []models.DeclaredSource {
			return []models.DeclaredSource{{
				Rule:  "record-updated-at",
				Kind:  models.DeclaredSourceClock,
				Field: path,
				Clock: &models.ClockOffset{Min: -time.Second, Res: time.Second},
			}}
		}
	}

	for _, tc := range []struct {
		what      string
		rec       learn.Leaf
		live      learn.Leaf
		from      learn.Place
		rules     func(string) []models.DeclaredSource
		timeForm  bool
		w         *learn.Window
		wantForm  string
		wantFormF string
		refused   string
	}{
		{
			what:     "declared RFC3339 seconds matched whole in raw other-protocol recording",
			rec:      learn.Leaf{Path: field, Value: recStr, Type: learn.String},
			live:     learn.Leaf{Path: field, Value: liveStr, Type: learn.String},
			from:     learn.Place{Mock: "mock-3098", Held: recStr},
			rules:    clockRule(field),
			timeForm: true,
			w:        window,
			wantForm: "text 9999-99-99a99:99:99a",
		},
		{
			what:     "explicit Whole+Clock on cross-protocol place",
			rec:      learn.Leaf{Path: field, Value: recStr, Type: learn.String},
			live:     learn.Leaf{Path: field, Value: liveStr, Type: learn.String},
			from:     learn.Place{Mock: "mock-3098", Whole: true, Clock: true},
			timeForm: true,
			w:        window,
			wantForm: "text 9999-99-99a99:99:99a",
		},
		{
			what:      "declared RFC3339 Z recorded and zone offset in round F",
			rec:       learn.Leaf{Path: field, Value: recStr, Type: learn.String},
			live:      learn.Leaf{Path: field, Value: otherZone, Type: learn.String},
			from:      learn.Place{Mock: "mock-3098", Held: recStr},
			rules:     clockRule(field),
			timeForm:  true,
			w:         window,
			wantForm:  "text 9999-99-99a99:99:99+99:99",
			wantFormF: "text 9999-99-99a99:99:99a",
		},
		{
			what:     "strict mode (TimeForm off) stays refused",
			rec:      learn.Leaf{Path: field, Value: recStr, Type: learn.String},
			live:     learn.Leaf{Path: field, Value: liveStr, Type: learn.String},
			from:     learn.Place{Mock: "mock-3098", Held: recStr},
			rules:    clockRule(field),
			timeForm: false,
			w:        window,
			refused:  refusal,
		},
		{
			what:     "undeclared plain string stays refused",
			rec:      learn.Leaf{Path: field, Value: recStr, Type: learn.String},
			live:     learn.Leaf{Path: field, Value: liveStr, Type: learn.String},
			from:     learn.Place{Mock: "mock-3098", Held: recStr},
			timeForm: true,
			w:        window,
			refused:  refusal,
		},
		{
			what:     "declared non-time value stays refused",
			rec:      learn.Leaf{Path: field, Value: "tok-1", Type: learn.String},
			live:     learn.Leaf{Path: field, Value: "tok-2", Type: learn.String},
			from:     learn.Place{Mock: "mock-3098", Held: "tok-1"},
			rules:    clockRule(field),
			timeForm: true,
			w:        window,
			refused:  refusal,
		},
		{
			what:     "partial word match in raw payload stays refused",
			rec:      learn.Leaf{Path: field, Value: recStr, Type: learn.String},
			live:     learn.Leaf{Path: field, Value: liveStr, Type: learn.String},
			from:     learn.Place{Mock: "mock-3098", Held: "2026"},
			rules:    clockRule(field),
			timeForm: true,
			w:        window,
			refused:  refusal,
		},
		{
			what:     "non-whole empty Held stays refused",
			rec:      learn.Leaf{Path: field, Value: recStr, Type: learn.String},
			live:     learn.Leaf{Path: field, Value: liveStr, Type: learn.String},
			from:     learn.Place{Mock: "mock-3098"},
			rules:    clockRule(field),
			timeForm: true,
			w:        window,
			refused:  refusal,
		},
		{
			what:     "SetAside raw place stays refused",
			rec:      learn.Leaf{Path: field, Value: recStr, Type: learn.String},
			live:     learn.Leaf{Path: field, Value: liveStr, Type: learn.String},
			from:     learn.Place{Mock: "mock-3098", Held: recStr, SetAside: true},
			rules:    clockRule(field),
			timeForm: true,
			w:        window,
			refused:  field + " carries a value keploy cannot name a source of: ",
		},
		{
			what:     "clock rule on another field stays refused",
			rec:      learn.Leaf{Path: field, Value: recStr, Type: learn.String},
			live:     learn.Leaf{Path: field, Value: liveStr, Type: learn.String},
			from:     learn.Place{Mock: "mock-3098", Held: recStr},
			rules:    clockRule("body.data.createdAt"),
			timeForm: true,
			w:        window,
			refused:  refusal,
		},
		{
			what: "minted rule instead of clock rule stays refused",
			rec:  learn.Leaf{Path: field, Value: recStr, Type: learn.String},
			live: learn.Leaf{Path: field, Value: liveStr, Type: learn.String},
			from: learn.Place{Mock: "mock-3098", Held: recStr},
			rules: func(string) []models.DeclaredSource {
				return []models.DeclaredSource{{Rule: "record-id", Kind: models.DeclaredSourceMinted, Field: field, Minted: &models.MintedForm{MinLen: 20, MaxLen: 20}}}
			},
			timeForm: true,
			w:        window,
			refused:  refusal,
		},
		{
			what:     "time-ordered UUID stays refused",
			rec:      learn.Leaf{Path: field, Value: "01931c3d-8f00-7000-8000-000000000001", Type: learn.String},
			live:     learn.Leaf{Path: field, Value: "01931c3e-9a00-7000-8000-000000000002", Type: learn.String},
			from:     learn.Place{Mock: "mock-3098", Held: "01931c3d-8f00-7000-8000-000000000001"},
			rules:    clockRule(field),
			timeForm: true,
			w:        window,
			refused:  refusal,
		},
		{
			what:     "epoch number far from call window stays refused",
			rec:      learn.Leaf{Path: field, Value: secs(recAt), Type: learn.Number},
			live:     learn.Leaf{Path: field, Value: secs(liveAt), Type: learn.Number},
			from:     learn.Place{Mock: "mock-3098", Held: secs(recAt)},
			rules:    clockRule(field),
			timeForm: true,
			w:        &learn.Window{Rec: window.Rec, F: learn.Span{From: liveAt.AddDate(2, 0, 0), To: liveAt.AddDate(2, 0, 0)}},
			refused:  refusal,
		},
		{
			what:     "epoch number with nil window stays refused",
			rec:      learn.Leaf{Path: field, Value: secs(recAt), Type: learn.Number},
			live:     learn.Leaf{Path: field, Value: secs(liveAt), Type: learn.Number},
			from:     learn.Place{Mock: "mock-3098", Held: secs(recAt)},
			rules:    clockRule(field),
			timeForm: true,
			w:        nil,
			refused:  refusal,
		},
		{
			what:     "structured Response place stays refused",
			rec:      learn.Leaf{Path: field, Value: recStr, Type: learn.String},
			live:     learn.Leaf{Path: field, Value: liveStr, Type: learn.String},
			from:     learn.Place{Mock: "mock-3098", Side: learn.Response, Path: "body.updatedAt", Whole: true},
			rules:    clockRule(field),
			timeForm: true,
			w:        window,
			refused:  field + " carries a value mock-3098 answered earlier in the test at body.updatedAt, which keploy cannot follow from an answer",
		},
	} {
		t.Run(tc.what, func(t *testing.T) {
			tr := learn.NewTracker()
			tr.Begin()
			test := tr.Epoch()
			// An earlier clock read on another field must remain alongside the fallback.
			other := learn.Leaf{Path: "body.data.createdAt", Value: secs(recAt), Type: learn.Number}
			read := learn.Learned{
				Kind:     learn.KindClockRead,
				Recorded: other,
				Live:     learn.Leaf{Path: other.Path, Value: secs(liveAt), Type: learn.Number},
				Read:     &models.ClockOffset{Res: time.Second},
			}
			learned := boundTimesOf([]learn.Learned{
				read,
				{Kind: learn.KindVariable, Recorded: tc.rec, Live: tc.live, From: tc.from},
			}, tc.rules, m, tc.w, tc.timeForm)

			p, why := learnPlan(tr, test, m, jsonReq, true, learned, nil, nil)
			if tc.refused != "" {
				if why != tc.refused || len(p.clocks) > 1 || len(p.vars) != 0 {
					t.Fatalf("why %q, clocks %v, vars %v; want refused: %q", why, p.clocks, p.vars, tc.refused)
				}
				if _, ok := p.clocks[field]; ok {
					t.Fatalf("FALSE GREEN: %s placed in p.clocks %+v", field, p.clocks)
				}
				return
			}
			o, ok := p.clocks[field]
			if why != "" || !ok || o.Form != tc.wantForm || o.FormF != tc.wantFormF || !o.Plain() || o.Res != 0 || len(p.vars) != 0 {
				t.Fatalf("why %q, clocks %+v, vars %v; want %s checked by form (%q / %q)", why, p.clocks, p.vars, field, tc.wantForm, tc.wantFormF)
			}
			if _, kept := p.clocks["body.data.createdAt"]; !kept {
				t.Errorf("clocks %+v; want existing clock read body.data.createdAt kept", p.clocks)
			}
			if !strings.Contains(o.Why, "checked by its form alone") || !strings.HasSuffix(o.Why, ": "+refusal) {
				t.Errorf("clock why %q; want time default named and refusal reason suffixed", o.Why)
			}
			// Replay check: valid RFC3339 seconds passes under time default,
			// invalid form fails, and strict times refuses.
			later := learn.Leaf{Path: field, Value: liveAt.Add(time.Hour).Format(time.RFC3339), Type: learn.String}
			if held, no := learn.CheckClockReadForm(field, o, later, learn.Span{}, true, true); !held {
				t.Errorf("replay RFC3339 seconds refused: %s", no)
			}
			if held, _ := learn.CheckClockReadForm(field, o, learn.Leaf{Path: field, Value: "not-a-time", Type: learn.String}, learn.Span{}, true, true); held {
				t.Errorf("FALSE GREEN: non-time passed form check %+v", o)
			}
			if held, _ := learn.CheckClockReadForm(field, o, learn.Leaf{Path: field, Value: secs(liveAt), Type: learn.Number}, learn.Span{}, true, true); held {
				t.Errorf("FALSE GREEN: epoch number passed RFC3339 form check %+v", o)
			}
			if held, no := learn.CheckClockReadForm(field, o, later, learn.Span{}, true, false); held || !strings.Contains(no, "re-record with mock.times: strict") {
				t.Errorf("strict replay: held %v (%q); want refused naming strict re-record", held, no)
			}
		})
	}
}

// End-to-end HTTP learnMatch proof: an earlier raw MongoDB mock holds the same
// RFC3339 timestamp as an HTTP PUT's body.data.updatedAt (declared a clock read
// in keploy.yml). Under the time default, learnMatch answers the PUT and stores
// body.data.updatedAt's ByForm clock check on the mock. Under strict mode,
// without the clock rule, or when the value is not a time, learnMatch refuses.
func TestLearnMatchCrossProtocolRawMockDeclaredClockFallsBackToByForm(t *testing.T) {
	recAt := time.Date(2026, 10, 14, 10, 0, 0, 0, time.UTC)
	liveAt := time.Date(2026, 11, 12, 1, 0, 0, 0, time.UTC)

	run := func(recVal, liveVal string, declare, timeForm bool) (*models.Mock, *learnMiss, *learnDb) {
		h, n, opts := learnOn(t)
		if declare {
			n.sources = func(mock string) []models.DeclaredSource {
				if mock == "mock-1" {
					return []models.DeclaredSource{{
						Rule:  "record-updated-at",
						Kind:  models.DeclaredSourceClock,
						Field: "body.data.updatedAt",
						Clock: &models.ClockOffset{Min: -time.Second, Res: time.Second},
					}}
				}
				return nil
			}
		}
		putBody := func(v string) string { return `{"data":{"updatedAt":"` + v + `","name":"k1"}}` }
		tr := clockedTracker()
		tr.Begin()

		// Earlier raw recording of another protocol (MongoDB) recorded before the HTTP PUT
		// that holds recVal verbatim in its spec, never served through HTTP leaf tracking.
		rawMongo := &models.Mock{
			Name: "mock-0",
			Kind: models.Mongo,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				ResTimestampMock: recAt,
				MongoRequests: []models.MongoRequest{{
					Message: &models.MongoOpMessage{
						Sections: []string{`{"createdAt":"` + recVal + `"}`},
					},
				}},
			},
		}
		httpPut := learnRecorded("mock-1", time.Second, "PUT", "/v1/secret/data/tokens/org/k1", putBody(recVal), nil, `{}`)
		httpPut.Spec.ReqTimestampMock = recAt.Add(100 * time.Millisecond)
		httpPut.Spec.ResTimestampMock = recAt.Add(120 * time.Millisecond)

		db := &learnDb{perTest: []*models.Mock{rawMongo, httpPut}}
		var store integrations.MockMemDb = db
		if timeForm {
			store = timeFormDb{db}
		}
		ctx := learn.WithTracker(context.Background(), tr)
		served, miss, err := h.learnMatch(ctx, live("PUT", "/v1/secret/data/tokens/org/k1", putBody(liveVal), nil), store, n, opts)
		if err != nil {
			t.Fatalf("learnMatch unexpected err: %v", err)
		}
		return served, miss, db
	}

	recStr := recAt.Format(time.RFC3339)
	liveStr := liveAt.Format(time.RFC3339)

	t.Run("declared clock under time default succeeds via ByForm", func(t *testing.T) {
		served, miss, db := run(recStr, liveStr, true, true)
		if served == nil || miss != nil || len(db.consumed) != 1 {
			t.Fatalf("served=%v miss=%+v consumed=%d; want PUT answered", served != nil, miss, len(db.consumed))
		}
		o, ok := db.consumed[0].Spec.Clocks["body.data.updatedAt"]
		if !ok || o.Form != "text 9999-99-99a99:99:99a" || !o.Plain() || o.Res != 0 {
			t.Fatalf("body.data.updatedAt clock = %+v (all %v); want RFC3339 ByForm clock", o, db.consumed[0].Spec.Clocks)
		}
		if !strings.Contains(o.Why, "checked by its form alone") || !strings.Contains(o.Why, "mock-0") {
			t.Errorf("clock why = %q; want ByForm and mock-0 cross-protocol context", o.Why)
		}
		// Verify replay behavior with CheckClockReadForm.
		next := learn.Leaf{Path: "body.data.updatedAt", Value: liveAt.Add(time.Minute).Format(time.RFC3339), Type: learn.String}
		if held, no := learn.CheckClockReadForm("body.data.updatedAt", o, next, learn.Span{}, true, true); !held {
			t.Errorf("replay valid RFC3339 refused: %s", no)
		}
		if held, _ := learn.CheckClockReadForm("body.data.updatedAt", o, learn.Leaf{Path: "body.data.updatedAt", Value: "bad", Type: learn.String}, learn.Span{}, true, true); held {
			t.Errorf("FALSE GREEN: invalid timestamp passed replay check")
		}
	})

	t.Run("strict mode refuses cross-protocol raw place", func(t *testing.T) {
		served, miss, _ := run(recStr, liveStr, true, false)
		if served != nil || miss == nil || !strings.Contains(miss.res.Why, "another protocol") {
			t.Fatalf("FALSE GREEN? strict mode: served=%v miss=%+v; want refused naming another protocol", served != nil, miss)
		}
	})

	t.Run("undeclared RFC3339 refuses cross-protocol raw place", func(t *testing.T) {
		served, miss, _ := run(recStr, liveStr, false, true)
		if served != nil || miss == nil || !strings.Contains(miss.res.Why, "another protocol") {
			t.Fatalf("FALSE GREEN? undeclared: served=%v miss=%+v; want refused naming another protocol", served != nil, miss)
		}
	})

	t.Run("declared non-time value refuses cross-protocol raw place", func(t *testing.T) {
		served, miss, _ := run("tok-alpha", "tok-beta", true, true)
		if served != nil || miss == nil || !strings.Contains(miss.res.Why, "another protocol") {
			t.Fatalf("FALSE GREEN? non-time: served=%v miss=%+v; want refused naming another protocol", served != nil, miss)
		}
	})
}
