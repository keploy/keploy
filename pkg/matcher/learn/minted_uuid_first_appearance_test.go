package learn

import (
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// When a server-side handler mints a fresh RFC 4122 v4 UUID before querying
// downstream collections carrying that ID prior to inserting the entity,
// even if a 4-hex group of the v4 UUID collides by chance in earlier
// unrelated UUIDs of both runs (bothRunsWhy) or in an unserved recording
// (oneSideWhy), learning must decide the complete v4 UUID whole at its first
// outgoing appearance, state so legibly ("whole UUID bound at first appearance
// <place>"), and bind every later call carrying it whole to that first place.
func TestWholeV4UUIDBindsAtFirstOutgoingAppearance(t *testing.T) {
	const (
		recUUID  = "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9"
		liveUUID = "7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f"
		path     = "body.cmd.filter.appId"
	)

	// Earlier unrelated UUIDs in both runs hold word 1 ("e2c5"/"8b2d"), word 2
	// ("4c0e"/"4f19"), and word 3 ("a656"/"9e01"), and an unserved recording
	// also holds "4c0e". Neither the whole UUID nor its 32-bit/48-bit groups
	// appear anywhere earlier.
	unrelatedBoth := oServed("mock-972", false, false, Request,
		oText("body.docs.msgs.0.appId", "b0fd3b58-e2c5-4c0e-a656-c3d4e5f60718"),
		"c1ae4c69-8b2d-4f19-9e01-d4e5f6071829", 2*time.Second)
	unserved := mInsert("mock-990", 3*time.Second, "aa11bb22-cc33-4c0e-8888-112233445566", false)

	in := oInput(path, recUUID, liveUUID, unrelatedBoth, []Raw{unserved})
	in.Mock = "mock-5035"
	ds := Decide(in)
	if len(ds) != 1 {
		t.Fatalf("first appearance got %d decisions (%s); want 1 whole UUID decision", len(ds), oDescribe(ds))
	}
	d := ds[0]
	if d.Outcome != OutcomeFresh || d.At.Word != -1 || d.Recorded != recUUID || d.Full != liveUUID {
		t.Fatalf("first appearance = %s; want OutcomeFresh whole (%s -> %s)", oDescribe(ds), recUUID, liveUUID)
	}
	if d.Format != models.VariableFormatUUID4 {
		t.Fatalf("first appearance Format = %q; want %q", d.Format, models.VariableFormatUUID4)
	}
	if d.Minted != nil {
		t.Fatalf("first appearance Minted = %+v; want nil (must stay pure for keploy.yml minted rules)", d.Minted)
	}
	wantPhrase := "whole UUID bound at first appearance mock-5035 " + path
	if !strings.Contains(d.Line, wantPhrase) {
		t.Fatalf("legibility: line %q does not contain %q", d.Line, wantPhrase)
	}

	// Downstream calls (find apps, insert app_name_reservations, insert
	// app_config_audits) bind whole (OutcomeValue, Word == -1) to mock-5035.
	firstCall := oServed("mock-5035", false, false, Request, oText(path, recUUID), liveUUID, time.Second)
	for _, next := range []struct {
		mock, field string
	}{
		{"mock-5036", "body.cmd.filter._id"},
		{"mock-5040", "body.docs.msgs.0.appId"},
		{"mock-5041", "body.docs.msgs.0.app._id"},
	} {
		in2 := oInput(next.field, recUUID, liveUUID, append(unrelatedBoth, firstCall...), []Raw{unserved})
		in2.Mock = next.mock
		ds2 := Decide(in2)
		if len(ds2) != 1 {
			t.Fatalf("%s got %d decisions (%s); want 1 whole OutcomeValue", next.mock, len(ds2), oDescribe(ds2))
		}
		if ds2[0].Outcome != OutcomeValue || ds2[0].At.Word != -1 || ds2[0].From.Mock != "mock-5035" || ds2[0].From.Path != path {
			t.Fatalf("%s = %s; want whole OutcomeValue from mock-5035 %s", next.mock, oDescribe(ds2), path)
		}
	}

	// Same-call duplicate fields: first binds whole, second uses first; two
	// different F UUIDs at the same recorded UUID refuse as RefusalTwoSources.
	t.Run("same-call duplicate binds once and uses second", func(t *testing.T) {
		const f1, f2 = "body.docs.msgs.0.appId", "body.docs.msgs.0.app._id"
		inDup := oInput(f1, recUUID, liveUUID, unrelatedBoth, []Raw{unserved})
		inDup.Mock = "mock-5041"
		inDup.Drift = []string{f1, f2}
		inDup.Rec.Leaves[f2] = oText(f2, recUUID)
		inDup.Live.Leaves[f2] = oText(f2, liveUUID)
		dsDup := Decide(inDup)
		if len(dsDup) != 2 || dsDup[0].Outcome != OutcomeFresh || dsDup[0].At.Word != -1 ||
			dsDup[1].Outcome != OutcomeValue || dsDup[1].At.Word != -1 || dsDup[1].From.Mock != "mock-5041" || dsDup[1].From.Path != f1 {
			t.Fatalf("same-call dup = %s; want whole Fresh at %s then whole Value at %s", oDescribe(dsDup), f1, f2)
		}

		// Two different F UUIDs for the same recorded UUID -> RefusalTwoSources.
		inTwo := oInput(f1, recUUID, liveUUID, unrelatedBoth, []Raw{unserved})
		inTwo.Mock = "mock-5041"
		inTwo.Drift = []string{f1, f2}
		inTwo.Rec.Leaves[f2] = oText(f2, recUUID)
		inTwo.Live.Leaves[f2] = oText(f2, "11223344-5566-4777-8888-99aabbccddee")
		dsTwo := Decide(inTwo)
		for _, dt := range dsTwo {
			if dt.Outcome != OutcomeRefused || dt.Refusal == nil || dt.Refusal.Kind != RefusalTwoSources {
				t.Fatalf("two-sources = %s; want RefusalTwoSources", oDescribe(dsTwo))
			}
		}
	})
}

// Fail-closed guards for whole-v4-UUID learning: none of these cases may be
// silently accepted as a freshly minted whole UUID.
func TestWholeV4UUIDFailClosedGuards(t *testing.T) {
	const (
		recUUID  = "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9"
		liveUUID = "7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f"
		altUUID  = "11223344-5566-4777-8888-99aabbccddee"
		path     = "body.cmd.filter.appId"
	)

	t.Run("whole UUID copied from another test is RefusalAnotherScope", func(t *testing.T) {
		other := oServed("mock-other", true, false, Request, oText("body.id", recUUID), liveUUID, 2*time.Second)
		ds := Decide(oInput(path, recUUID, liveUUID, other, nil))
		if len(ds) != 1 || ds[0].Outcome != OutcomeRefused || ds[0].Refusal == nil || ds[0].Refusal.Kind != RefusalAnotherScope {
			t.Fatalf("other scope = %s; want RefusalAnotherScope", oDescribe(ds))
		}
	})

	t.Run("whole UUID conflict with earlier place is RefusalConflict", func(t *testing.T) {
		first := oServed("mock-5035", false, false, Request, oText(path, recUUID), liveUUID, 2*time.Second)
		ds := Decide(oInput("body.cmd.filter._id", recUUID, altUUID, first, nil))
		if len(ds) != 1 || ds[0].Outcome != OutcomeRefused || ds[0].Refusal == nil || ds[0].Refusal.Kind != RefusalConflict {
			t.Fatalf("conflict = %s; want RefusalConflict", oDescribe(ds))
		}
	})

	t.Run("earlier place holding 32-bit word 0 falls back to word-by-word", func(t *testing.T) {
		held0 := oCarried("mock-50", "body.ref", "lead fff805f2", "lead 7a91c304", 2*time.Second, time.Second, 1)
		ds := Decide(oInput(path, recUUID, liveUUID, []Earlier{held0}, nil))
		if len(ds) == 1 && ds[0].Outcome == OutcomeFresh && ds[0].At.Word == -1 {
			t.Fatalf("FALSE GREEN: 32-bit word 0 held at mock-50 was minted whole: %s", oDescribe(ds))
		}
		if d := oWord(t, ds, "fff805f2", "7a91c304"); d.Outcome != OutcomeValue || d.From.Mock != "mock-50" {
			t.Fatalf("word 0 = %s; want bound to mock-50", oDescribe([]Decision{d}))
		}
	})

	t.Run("earlier place holding 48-bit word 4 falls back to word-by-word", func(t *testing.T) {
		held4 := oCarried("mock-50", "body.ref", "tail 6ac238c8b5c9", "tail 2c4b8a7d6e5f", 2*time.Second, time.Second, 1)
		ds := Decide(oInput(path, recUUID, liveUUID, []Earlier{held4}, nil))
		if len(ds) == 1 && ds[0].Outcome == OutcomeFresh && ds[0].At.Word == -1 {
			t.Fatalf("FALSE GREEN: 48-bit word 4 held at mock-50 was minted whole: %s", oDescribe(ds))
		}
		if d := oWord(t, ds, "6ac238c8b5c9", "2c4b8a7d6e5f"); d.Outcome != OutcomeValue || d.From.Mock != "mock-50" {
			t.Fatalf("word 4 = %s; want bound to mock-50", oDescribe([]Decision{d}))
		}
	})

	t.Run("earlier place holding word 0 as conflict refuses", func(t *testing.T) {
		bad0 := oCarried("mock-50", "body.ref", "lead fff805f2", "lead 00000000", 2*time.Second, time.Second, 1)
		ds := Decide(oInput(path, recUUID, liveUUID, []Earlier{bad0}, nil))
		if d := oWord(t, ds, "fff805f2", "7a91c304"); d.Outcome != OutcomeRefused {
			t.Fatalf("FALSE GREEN: conflicted word 0 not refused: %s", oDescribe(ds))
		}
	})

	t.Run("constant prefix word 0 unchanged is not minted whole", func(t *testing.T) {
		const samePrefixLive = "fff805f2-8b2d-4f19-9e01-2c4b8a7d6e5f"
		ds := Decide(oInput(path, recUUID, samePrefixLive, nil, nil))
		if len(ds) == 1 && ds[0].At.Word == -1 {
			t.Fatalf("FALSE GREEN: UUID with unchanged word 0 was decided whole: %s", oDescribe(ds))
		}
	})

	t.Run("constant suffix word 4 unchanged is not minted whole", func(t *testing.T) {
		const sameSuffixLive = "7a91c304-8b2d-4f19-9e01-6ac238c8b5c9"
		ds := Decide(oInput(path, recUUID, sameSuffixLive, nil, nil))
		if len(ds) == 1 && ds[0].At.Word == -1 {
			t.Fatalf("FALSE GREEN: UUID with unchanged word 4 was decided whole: %s", oDescribe(ds))
		}
	})

	t.Run("non-v4 version or non-RFC4122 variant is not minted whole", func(t *testing.T) {
		both := oServed("mock-972", true, false, Request,
			oText("body.docs.msgs.0.appId", "b0fd3b58-e2c5-5c0e-0656-c3d4e5f60718"),
			"c1ae4c69-8b2d-5f19-0e01-d4e5f6071829", 2*time.Second)
		for _, tc := range []struct {
			name, r, l string
		}{
			{"version 5", "fff805f2-e2c5-5c0e-a656-6ac238c8b5c9", "7a91c304-8b2d-5f19-9e01-2c4b8a7d6e5f"},
			{"bad variant 0", "fff805f2-e2c5-4c0e-0656-6ac238c8b5c9", "7a91c304-8b2d-4f19-0e01-2c4b8a7d6e5f"},
			{"bad variant c", "fff805f2-e2c5-4c0e-c656-6ac238c8b5c9", "7a91c304-8b2d-4f19-ce01-2c4b8a7d6e5f"},
		} {
			ds := Decide(oInput(path, tc.r, tc.l, both, nil))
			if len(ds) == 1 && ds[0].At.Word == -1 && ds[0].Outcome == OutcomeFresh {
				t.Fatalf("FALSE GREEN (%s): non-v4 UUID was minted whole: %s", tc.name, oDescribe(ds))
			}
		}
	})

	t.Run("time-ordered UUID v7 stays on instant/word path", func(t *testing.T) {
		r7 := uuid7(oAt, "abc123456789abcdef")
		fAt := oAt.Add(time.Minute)
		l7 := uuid7(fAt, "def0123456789abcde")
		in := oInput(path, r7, l7, nil, nil)
		in.Arrived = fAt
		in.Window = &Window{
			Rec: Span{From: oAt.Add(-time.Second), To: oAt.Add(time.Second)},
			F:   Span{From: fAt.Add(-time.Second), To: fAt.Add(time.Second)},
		}
		ds := Decide(in)
		if len(ds) <= 1 {
			t.Fatalf("FALSE GREEN: UUID v7 collapsed into %d decision(s): %s", len(ds), oDescribe(ds))
		}
		for _, d := range ds {
			if d.Format != "" || (d.Outcome == OutcomeFresh && d.At.Word == -1) {
				t.Fatalf("FALSE GREEN: UUID v7 was swallowed as minted whole: %s", oDescribe(ds))
			}
		}
	})

	t.Run("standalone 4-hex code copied from earlier field binds to that field", func(t *testing.T) {
		code := oCarried("mock-48", "body.code", "4c0e", "4f19", 2*time.Second, time.Second, 1)
		ds := Decide(oInput(path, recUUID, liveUUID, []Earlier{code}, nil))
		if len(ds) == 1 && ds[0].At.Word == -1 && ds[0].Outcome == OutcomeFresh {
			t.Fatalf("FALSE GREEN: standalone 4-hex code from mock-48 was swallowed: %s", oDescribe(ds))
		}
		if d := oWord(t, ds, "4c0e", "4f19"); d.Outcome != OutcomeValue || d.From.Mock != "mock-48" {
			t.Fatalf("standalone code = %s; want bound to mock-48", oDescribe([]Decision{d}))
		}
	})

	t.Run("unread earlier recording refuses", func(t *testing.T) {
		in := oInput(path, recUUID, liveUUID, []Earlier{{Mock: "mock-unread", Unread: "truncated"}}, nil)
		ds := Decide(in)
		if len(ds) == 0 || ds[0].Outcome != OutcomeRefused || ds[0].Refusal == nil || ds[0].Refusal.Kind != RefusalUnread {
			t.Fatalf("unread = %s; want RefusalUnread", oDescribe(ds))
		}
	})

	t.Run("same-call bare v4 UUID links embedded prefix copy and refuses round-F mismatch without mentioning keploy.yml", func(t *testing.T) {
		mk := func(recID, liveID, recRef, liveRef string) Input {
			rec := Shape{Leaves: map[string]Leaf{
				"body._id": {Path: "body._id", Type: String, Value: recID},
				"body.ref": {Path: "body.ref", Type: String, Value: recRef},
			}}
			live := Shape{Leaves: map[string]Leaf{
				"body._id": {Path: "body._id", Type: String, Value: liveID},
				"body.ref": {Path: "body.ref", Type: String, Value: liveRef},
			}}
			return Input{
				Mock:    "mock-insert",
				Rec:     rec,
				Live:    live,
				Drift:   []string{"body._id", "body.ref"},
				PlaceOf: func(l Leaf, _ bool) (string, bool) { return l.Path, true },
				Caps:    Caps{BindAtWord: true, AnswerAtWord: true, FViewStated: true},
			}
		}
		ds := Decide(mk(recUUID, liveUUID, "apps/"+recUUID, "apps/"+liveUUID))
		if len(ds) != 6 {
			t.Fatalf("same-call embedded copy = %d decisions (%s); want 1 whole bind + 5 word uses", len(ds), oDescribe(ds))
		}
		if ds[0].Outcome != OutcomeFresh || ds[0].At.Word != -1 || ds[0].Format != models.VariableFormatUUID4 {
			t.Fatalf("id decision = %+v; want whole OutcomeFresh Format=uuid4", ds[0])
		}
		for i := 1; i < len(ds); i++ {
			if ds[i].Outcome != OutcomeValue || ds[i].From.Path != "body._id" || ds[i].FromAt.Word != i-1 {
				t.Fatalf("ref word %d = %+v; want OutcomeValue from body._id word %d", i, ds[i], i-1)
			}
			if strings.Contains(ds[i].Line, "keploy.yml's rule") || strings.Contains(ds[i].Line, "declares minted") {
				t.Fatalf("auto-minted copy line must not claim a keploy.yml minted rule: %q", ds[i].Line)
			}
		}
		otherUUID := "11111111-2222-4333-8444-555555555555"
		dsBad := Decide(mk(recUUID, liveUUID, "apps/"+recUUID, "apps/"+otherUUID))
		refused := 0
		for _, d := range dsBad {
			if d.Outcome == OutcomeRefused && d.Refusal != nil && d.Refusal.Kind == RefusalTwoSources {
				refused++
				if strings.Contains(d.Line, "keploy.yml's rule") || strings.Contains(d.Line, "declares minted") {
					t.Fatalf("auto-minted mismatch refusal must not claim a keploy.yml minted rule: %q", d.Line)
				}
			}
		}
		if refused != 5 {
			t.Fatalf("mismatched embedded copy refused %d words (%s); want 5 RefusalTwoSources", refused, oDescribe(dsBad))
		}
	})

	t.Run("same-call prefixed id first links later bare v4 UUID to its words", func(t *testing.T) {
		rec := Shape{Leaves: map[string]Leaf{
			"body._id": {Path: "body._id", Type: String, Value: "apps/" + recUUID},
			"body.ref": {Path: "body.ref", Type: String, Value: recUUID},
		}}
		live := Shape{Leaves: map[string]Leaf{
			"body._id": {Path: "body._id", Type: String, Value: "apps/" + liveUUID},
			"body.ref": {Path: "body.ref", Type: String, Value: liveUUID},
		}}
		ds := Decide(Input{
			Mock:    "mock-insert",
			Rec:     rec,
			Live:    live,
			Drift:   []string{"body._id", "body.ref"},
			PlaceOf: func(l Leaf, _ bool) (string, bool) { return l.Path, true },
			Caps:    Caps{BindAtWord: true, AnswerAtWord: true, FViewStated: true},
		})
		if len(ds) != 10 {
			t.Fatalf("prefixed-first = %d decisions (%s); want 5 binds + 5 uses", len(ds), oDescribe(ds))
		}
		for i := 5; i < 10; i++ {
			if ds[i].Outcome != OutcomeValue || ds[i].From.Path != "body._id" {
				t.Fatalf("ref decision %d = %+v; want OutcomeValue from body._id", i, ds[i])
			}
		}
	})
}
