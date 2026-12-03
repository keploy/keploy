package learn

import (
	"strings"
	"testing"
	"time"
)

// BoundTimeLearned attaches the time default's check by form (ByForm) to a
// whole-value match against a raw request of another protocol (From.Side == "",
// !givenWhole) only when the field is a proven time (declared clock rule, or a
// decoder-typed Instant) and both runs write it as an instant. Raw-answer
// copies (givenWhole, even when declared), partial matches, set-aside places,
// undeclared strings, keys, echoes, and strict mode stay fail closed (ByForm == nil).
func TestBoundTimeLearnedCrossProtocolRawPlace(t *testing.T) {
	rAt := time.Date(2026, 11, 11, 18, 35, 46, 0, time.UTC)
	fAt := rAt.Add(time.Minute)
	w := iWin(rAt, fAt, time.Second)
	recStr := rAt.Format(time.RFC3339)
	liveStr := fAt.Format(time.RFC3339)
	leafAt := func(path, v string, typ Type) Leaf { return Leaf{Path: path, Value: v, Type: typ} }

	for _, c := range []struct {
		what     string
		ln       Learned
		declared bool
		timeForm bool
		wantForm string
	}{
		{
			what: "declared RFC3339 matched whole in raw other-protocol recording",
			ln: Learned{
				Kind:     KindVariable,
				Recorded: leafAt("body.data.updatedAt", recStr, String),
				Live:     leafAt("body.data.updatedAt", liveStr, String),
				From:     Place{Mock: "mock-3098", Held: recStr},
			},
			declared: true,
			timeForm: true,
			wantForm: "text 9999-99-99a99:99:99a",
		},
		{
			what: "declared RFC3339 matched whole in raw mock answer stays fail closed",
			ln: Learned{
				Kind:     KindVariable,
				Recorded: leafAt("body.data.updatedAt", recStr, String),
				Live:     leafAt("body.data.updatedAt", liveStr, String),
				From:     Place{Mock: "mock-3098", Held: recStr, givenWhole: true},
			},
			declared: true,
			timeForm: true,
		},
		{
			what: "decoder-typed Instant matched whole in raw request",
			ln: Learned{
				Kind:     KindVariable,
				Recorded: leafAt("body.data.updatedAt", recStr, Instant),
				Live:     leafAt("body.data.updatedAt", liveStr, Instant),
				From:     Place{Mock: "mock-3098", Held: recStr},
			},
			declared: false,
			timeForm: true,
			wantForm: "typed 9999-99-99a99:99:99a",
		},
		{
			what: "undeclared decoder-typed Instant matched in raw answer stays fail closed",
			ln: Learned{
				Kind:     KindVariable,
				Recorded: leafAt("body.data.updatedAt", recStr, Instant),
				Live:     leafAt("body.data.updatedAt", liveStr, Instant),
				From:     Place{Mock: "mock-3098", Held: recStr, givenWhole: true},
			},
			declared: false,
			timeForm: true,
		},
		{
			what: "undeclared plain string matched whole in raw recording stays fail closed",
			ln: Learned{
				Kind:     KindVariable,
				Recorded: leafAt("body.data.updatedAt", recStr, String),
				Live:     leafAt("body.data.updatedAt", liveStr, String),
				From:     Place{Mock: "mock-3098", Held: recStr},
			},
			declared: false,
			timeForm: true,
		},
		{
			what: "declared RFC3339 under strict times stays fail closed",
			ln: Learned{
				Kind:     KindVariable,
				Recorded: leafAt("body.data.updatedAt", recStr, String),
				Live:     leafAt("body.data.updatedAt", liveStr, String),
				From:     Place{Mock: "mock-3098", Held: recStr},
			},
			declared: true,
			timeForm: false,
		},
		{
			what: "partial word match in raw recording stays fail closed",
			ln: Learned{
				Kind:     KindVariable,
				Recorded: leafAt("body.data.updatedAt", recStr, String),
				Live:     leafAt("body.data.updatedAt", liveStr, String),
				From:     Place{Mock: "mock-3098", Held: "2026"},
			},
			declared: true,
			timeForm: true,
		},
		{
			what: "empty Held with Whole false stays fail closed",
			ln: Learned{
				Kind:     KindVariable,
				Recorded: leafAt("body.data.updatedAt", recStr, String),
				Live:     leafAt("body.data.updatedAt", liveStr, String),
				From:     Place{Mock: "mock-3098"},
			},
			declared: true,
			timeForm: true,
		},
		{
			what: "SetAside raw place stays fail closed",
			ln: Learned{
				Kind:     KindVariable,
				Recorded: leafAt("body.data.updatedAt", recStr, String),
				Live:     leafAt("body.data.updatedAt", liveStr, String),
				From:     Place{Mock: "mock-3098", Held: recStr, SetAside: true},
			},
			declared: true,
			timeForm: true,
		},
		{
			what: "SetAside with Whole true stays fail closed",
			ln: Learned{
				Kind:     KindVariable,
				Recorded: leafAt("body.data.updatedAt", recStr, String),
				Live:     leafAt("body.data.updatedAt", liveStr, String),
				From:     Place{Mock: "mock-3098", Whole: true, SetAside: true},
			},
			declared: true,
			timeForm: true,
		},
		{
			what: "echo raw place stays fail closed in BoundTimeLearned",
			ln: Learned{
				Kind:     KindVariable,
				Recorded: leafAt("body.data.updatedAt", recStr, String),
				Live:     leafAt("body.data.updatedAt", liveStr, String),
				From:     Place{Mock: "mock-3098", Held: recStr, Echo: true},
			},
			declared: true,
			timeForm: true,
		},
		{
			what: "undeclared key place stays fail closed",
			ln: Learned{
				Kind:     KindVariable,
				Recorded: leafAt("body._id", recStr, Instant),
				Live:     leafAt("body._id", liveStr, Instant),
				From:     Place{Mock: "mock-3098", Held: recStr},
			},
			declared: false,
			timeForm: true,
		},
		{
			what: "declared non-time value stays fail closed",
			ln: Learned{
				Kind:     KindVariable,
				Recorded: leafAt("body.data.updatedAt", "token-alpha", String),
				Live:     leafAt("body.data.updatedAt", "token-beta", String),
				From:     Place{Mock: "mock-3098", Held: "token-alpha"},
			},
			declared: true,
			timeForm: true,
		},
	} {
		t.Run(c.what, func(t *testing.T) {
			got := BoundTimeLearned(c.ln, c.declared, w, c.timeForm)
			if c.wantForm == "" {
				if got.ByForm != nil {
					t.Fatalf("FALSE GREEN: got ByForm=%+v; want nil", *got.ByForm)
				}
				return
			}
			if got.ByForm == nil || got.ByForm.Form != c.wantForm || !strings.Contains(got.ByForm.Why, "checked by its form alone") {
				t.Fatalf("got ByForm=%+v; want Form=%q checked by form alone", got.ByForm, c.wantForm)
			}
		})
	}
}
