package learn

import (
	"slices"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/variables"
)

// A UUID copied from an earlier place whose hex groups all pair but one,
// the group that coincides between the runs: the coinciding group changes in
// neither run, so no word decision covers it, and bound word by word it
// stays literal. On replay a freshly generated UUID changes it, and the
// literal fails. One copied id is bound whole, at a step that reads all 36
// bytes, whatever a later run's groups are.

const (
	// cUUIDRec and cUUIDLive share their third group.
	cUUIDRec  = "11111111-2222-3333-4444-555555555555"
	cUUIDLive = "aaaaaaaa-bbbb-3333-dddd-eeeeeeeeeeee"
	// cUUIDNext is a later run's UUID: the shared group changed.
	cUUIDNext = "aaaaaaaa-bbbb-9999-dddd-eeeeeeeeeeee"
)

// cWhole checks ds decides the field once, whole, as a Value at mock, and
// that the bind reads the recorded UUID in the recorded text and the next
// run's in a text that holds it, at a step (a token or uuid step of a longer
// text), so no group of it stays literal.
func cWhole(t *testing.T, what string, ds []Decision, mock, recText, nextText string) {
	t.Helper()
	if len(ds) != 1 {
		t.Fatalf("%s: %s; want one decision, the field whole", what, oDescribe(ds))
	}
	d := ds[0]
	if d.Outcome != OutcomeValue || d.At.Word != -1 || d.From.Mock != mock {
		t.Fatalf("%s: %s; want a Value of %s, the field whole", what, oDescribe(ds), mock)
	}
	if got, ok := d.FromAt.WordOf(recText); !ok || got != cUUIDRec {
		t.Errorf("%s: the bind reads %q in %q; want the recorded UUID whole", what, got, recText)
	}
	if got, ok := d.FromAt.WordOf(nextText); !ok || got != cUUIDNext {
		t.Errorf("%s: the bind reads %q in %q; want the next run's UUID whole (the coinciding group bound)", what, got, nextText)
	}
}

// TestACopiedUUIDWithACoincidingGroupOfAStandaloneLeafIsBoundWhole: the
// source is the UUID's own leaf, and every word of the drifted UUID pairs;
// the id is still one value, bound whole.
func TestACopiedUUIDWithACoincidingGroupOfAStandaloneLeafIsBoundWhole(t *testing.T) {
	in := oInput("body.id", cUUIDRec, cUUIDLive, []Earlier{
		iSent("mock-9", oAt.Add(-time.Millisecond), "header.X-Id", String, cUUIDRec, cUUIDLive),
	}, nil)
	cWhole(t, "a UUID copied from a standalone leaf", Decide(in), "mock-9", cUUIDRec, cUUIDNext)
}

// TestACopiedUUIDWithACoincidingGroupInsideALongerTextIsBoundWhole: the
// source holds the UUID only inside a longer text (url.path /suites/<uuid>),
// where wholeCopy's exact match finds nothing; the id is one value, bound at
// the token that holds it, all 36 bytes. So it is glued to hyphenated text,
// where no token cut holds the UUID alone and the uuid step reads it.
func TestACopiedUUIDWithACoincidingGroupInsideALongerTextIsBoundWhole(t *testing.T) {
	for _, tc := range []struct{ what, before, after string }{
		{"a URL path", "/suites/", ""},
		{"hyphenated text", "ci-api-", "-deadbeef"},
	} {
		t.Run(tc.what, func(t *testing.T) {
			in := oInput("body.id", cUUIDRec, cUUIDLive, []Earlier{
				iSent("mock-9", oAt.Add(-time.Millisecond), "url.path.1", String, tc.before+cUUIDRec+tc.after, tc.before+cUUIDLive+tc.after),
			}, nil)
			ds := Decide(in)
			cWhole(t, "a UUID copied from "+tc.what, ds, "mock-9", tc.before+cUUIDRec+tc.after, tc.before+cUUIDNext+tc.after)
			if d := ds[0]; !slices.ContainsFunc(d.FromAt.Steps, func(st variables.Step) bool {
				return strings.HasPrefix(string(st), "token.") || strings.HasPrefix(string(st), "urltoken.") || strings.HasPrefix(string(st), "uuid.")
			}) {
				t.Errorf("a UUID copied from %s: bound at %s; want a token or uuid step", tc.what, d.FromAt.String())
			}
		})
	}
}

// TestAMintedUUIDCopiedIntoALongerTextIsBoundWhole: a minted UUID's copy
// inside a longer text is one use of the minted field whole, at the UUID step,
// where the minted value's runs share a group: word by word, the shared group
// changed in neither run and stayed literal, and a replay of another UUID
// failed there.
func TestAMintedUUIDCopiedIntoALongerTextIsBoundWhole(t *testing.T) {
	const path = "apps/"
	in, ref := mCopyInput(cUUIDRec, cUUIDLive, path+cUUIDRec, path+cUUIDLive, false)
	in.Source = mMinted(mPath)
	var uses []Decision
	for _, d := range Decide(in) {
		if mAtPath(d) == ref {
			uses = append(uses, d)
		}
	}
	if len(uses) != 1 {
		t.Fatalf("a minted UUID copied into %s<id>: %s; want one use of the minted field", path, oDescribe(uses))
	}
	d := uses[0]
	if d.Outcome != OutcomeValue || d.At.Word != -1 || d.From.Path != mPath || !d.From.Whole || d.FromAt.Word != -1 {
		t.Fatalf("a minted UUID copied into %s<id>: %s; want a Value of the minted field whole", path, oDescribe(uses))
	}
	if got, ok := d.At.WordOf(path + cUUIDRec); !ok || got != cUUIDRec {
		t.Errorf("a minted UUID copied into %s<id>: the use reads %q in the recorded text; want the UUID whole", path, got)
	}
	if got, ok := d.At.WordOf(path + cUUIDNext); !ok || got != cUUIDNext {
		t.Errorf("a minted UUID copied into %s<id>: the use reads %q in a later run's text; want its UUID whole (the coinciding group bound)", path, got)
	}
}

// TestAMintedUUIDHeldInsideALongerTextIsBoundWhole: the minted field itself is
// copied from an earlier place that holds it only inside a longer text, and its
// runs share a hex group. Every changed word binds to that place, yet the shared
// group has no word: kept word by word, it stays literal and a later run's UUID
// fails there. It is bound whole at the UUID step of that place instead.
func TestAMintedUUIDHeldInsideALongerTextIsBoundWhole(t *testing.T) {
	const path = "apps/"
	in := oInput(mPath, cUUIDRec, cUUIDLive, []Earlier{
		iSent("mock-9", oAt.Add(-time.Millisecond), "body.note", String, path+cUUIDRec, path+cUUIDLive),
	}, nil)
	in.Source = mMinted(mPath)
	ds := Decide(in)
	if len(ds) != 1 {
		t.Fatalf("a minted UUID an earlier text holds: %s; want one decision, the field whole", oDescribe(ds))
	}
	d := ds[0]
	if d.Outcome != OutcomeValue || d.At.Word != -1 || d.From.Mock != "mock-9" {
		t.Fatalf("a minted UUID an earlier text holds: %s; want a Value of mock-9, the field whole", oDescribe(ds))
	}
	if got, ok := d.At.WordOf(cUUIDNext); !ok || got != cUUIDNext {
		t.Errorf("a minted UUID an earlier text holds: the bind reads %q at the field in a later run; want its UUID whole", got)
	}
	if got, ok := d.FromAt.WordOf(path + cUUIDNext); !ok || got != cUUIDNext {
		t.Errorf("a minted UUID an earlier text holds: the bind reads %q at the earlier place in a later run; want its UUID whole (the coinciding group bound)", got)
	}
}
