package variables

import (
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// A creation time and an expiry an hour (or day) later both move with the
// clock, and one written as the other is a regression that must be refused.
func TestTwoValues_ExpiryLaterWrittenAsCreationTimeIsRefused(t *testing.T) {
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	const live = "1796205600"
	created := Binding{Name: "createdAt", Value: live, Recorded: "1796200000", Mock: "mock-1", Place: "body.createdAt",
		Clock: []models.ClockRead{{At: t0, Res: time.Second}}}
	expires := Binding{Name: "expiresAt", Value: live, Recorded: "1796203600", Mock: "mock-2", Place: "body.expiresAt",
		Clock: []models.ClockRead{{At: t0.Add(time.Hour), Res: time.Second}}}
	if !TwoValues(created, expires) {
		t.Errorf("TwoValues(createdAt, expiresAt recorded 1h apart, same live value) = false; want true")
	}
	var tb Table
	tb.Start(nil)
	if _, _, _, ok := tb.BindAll(tb.Gen(), []Binding{created}); !ok {
		t.Fatal("createdAt did not bind")
	}
	if _, _, _, ok := tb.BindAll(tb.Gen(), []Binding{expires}); ok {
		t.Errorf("BindAll bound expiresAt to createdAt's live value although they were recorded an hour apart")
	}
	nb := Binding{Name: "notBefore", Value: live, Recorded: "1796200000", Mock: "mock-3", Place: "body.nbf",
		Clock: []models.ClockRead{{At: t0, Res: time.Second}}}
	na := Binding{Name: "notAfter", Value: live, Recorded: "1796286400", Mock: "mock-3", Place: "body.exp",
		Clock: []models.ClockRead{{At: t0.Add(24 * time.Hour), Res: time.Second}}}
	if !TwoValues(nb, na) {
		t.Errorf("notAfter (recorded a day after notBefore) written as notBefore was accepted")
	}
}

// Collapsing entity A (bound whole as uuid4) onto entity B (bound by words)
// must be refused in both bind orders, while two distinct UUID spans sharing
// one 4-hex middle group by chance still pass under KEPLOY_PROVEN=1, and a
// non-uuid4 whole binding (Format == "") does not trigger the uuid4 collapse
// projection.
func TestTable_WholeUUID4BesideAnotherEntitysWordRunIsRefused(t *testing.T) {
	const (
		recA      = "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9"
		recB      = "0b1c2d3e-4f5a-4b6c-8d7e-9f0a1b2c3d4e"
		live      = "7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f"
		liveOther = "11223344-5566-4f19-8888-99aabbccddee" // distinct UUID sharing only 4-hex group 2 ("4f19")
	)
	words := func(s string) []string {
		var out []string
		for _, w := range Words(s) {
			out = append(out, s[w[0]:w[1]])
		}
		return out
	}
	makeWords := func(rec, lv string) []Binding {
		rw, lw := words(rec), words(lv)
		var out []Binding
		for k := range rw {
			out = append(out, Binding{
				Name: "thingId" + string(rune('0'+k)), Value: lw[k], Recorded: rw[k], Mock: "mock-1", Place: "body.key#" + string(rune('1'+k)),
				WordRun: strings.Join(lw, wordRunSep), WordRunRecorded: strings.Join(rw, wordRunSep), WordRunAt: k,
			})
		}
		return out
	}
	bWords := makeWords(recB, live)
	a := Binding{Name: "appId", Value: live, Recorded: recA, Mock: "mock-2", Place: "body.id", Format: models.VariableFormatUUID4}

	for _, order := range []string{"words first", "whole first"} {
		t.Run(order, func(t *testing.T) {
			var tb Table
			tb.Start(nil)
			first, second := bWords, []Binding{a}
			if order == "whole first" {
				first, second = []Binding{a}, bWords
			}
			if _, _, _, ok := tb.BindAll(tb.Gen(), first); !ok {
				t.Fatal("first entity's id did not bind")
			}
			if why, _ := tb.MintedWhy(a, nil); why == "" {
				if _, _, _, ok := tb.BindAll(tb.Gen(), second); ok {
					t.Errorf("%s: entity A's id (recorded %s, bound whole) and entity B's id (recorded %s, bound by words) both bound to one live id %s", order, recA, recB, live)
				}
			}
		})
	}

	// Control: distinct live UUIDs that only happen to share a 4-hex middle
	// group ("4f19") must still pass under KEPLOY_PROVEN=1 in both orders.
	t.Run("distinct UUID spans sharing one 4-hex group still pass under proven switch", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		otherWords := makeWords(recB, liveOther)
		for _, order := range []string{"words first", "whole first"} {
			var tb Table
			tb.Start(nil)
			first, second := otherWords, []Binding{a}
			if order == "whole first" {
				first, second = []Binding{a}, otherWords
			}
			if _, _, _, ok := tb.BindAll(tb.Gen(), first); !ok {
				t.Fatalf("%s: first bind failed", order)
			}
			if bad, with, _, ok := tb.BindAll(tb.Gen(), second); !ok {
				t.Fatalf("%s: chance 4-hex group overlap between distinct UUIDs refused: bad=%+v with=%+v", order, bad, with)
			}
		}
	})

	// Non-uuid4 whole binding (Format == "") is not projected as a uuid4 collapse
	// against an unrelated word binding carrying one of its segments.
	t.Run("non-uuid4 whole binding does not trigger uuid4 collapse check", func(t *testing.T) {
		plainWhole := Binding{Name: "label", Value: live, Recorded: recA, Mock: "mock-2", Place: "body.label"}
		wordPart := Binding{Name: "code", Value: "8b2d", Recorded: "1234", Mock: "mock-1", Place: "body.code#0"}
		if TwoValues(plainWhole, wordPart) || TwoValues(wordPart, plainWhole) {
			t.Fatalf("non-uuid4 whole binding unexpectedly tripped uuid4 collapse check beside unrelated word binding")
		}
	})
}

// A test's Given value echoed into a fresh uuid4 bind must be refused whether
// the given is in force, in another reader scope (Beside), or bound earlier in
// the same BindAll batch.
func TestTable_UUID4MintedBindOfTestGivenIsRefused(t *testing.T) {
	const (
		recGiven = "aaaa1111-2222-4333-8444-555566667777"
		recMint  = "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9"
		live     = "7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f"
	)
	given := Binding{Name: models.GivenPrefix + "clientRef", Value: live, Recorded: recGiven, Mock: "test case t1", Place: "body.clientRef", Given: true}
	minted := Binding{Name: "appId", Value: live, Recorded: recMint, Mock: "mock-1", Place: "body.id", Format: models.VariableFormatUUID4}

	t.Run("in_force", func(t *testing.T) {
		var tb Table
		tb.Start(nil)
		if _, _, _, ok := tb.BindAll(tb.Gen(), []Binding{given}); !ok {
			t.Fatal("given did not bind")
		}
		why, with := tb.MintedWhy(minted, nil)
		if !strings.HasPrefix(why, "minted value reused:") || with.Name != given.Name {
			t.Errorf("Table.MintedWhy = (%q, %+v); want refused naming %s", why, with, given.Name)
		}
		if _, _, _, ok := tb.BindAll(tb.Gen(), []Binding{minted}); ok {
			t.Errorf("fresh-uuid4 variable bound to the value the test gave (%s)", live)
		}
	})

	t.Run("in_beside_reader_scope", func(t *testing.T) {
		var runTb, scopeTb Table
		runTb.KeepRun()
		scopeTb.ReadRunOf(&runTb)
		scopeTb.Start([]Binding{given})
		why, with := runTb.MintedWhy(minted, nil)
		if !strings.HasPrefix(why, "minted value reused:") || with.Name != given.Name {
			t.Errorf("run table MintedWhy beside reader scope given = (%q, %+v); want refused naming %s", why, with, given.Name)
		}
		if _, _, _, ok := runTb.BindAll(runTb.Gen(), []Binding{minted}); ok {
			t.Errorf("run table BindAll bound fresh uuid4 to reader scope's given value (%s)", live)
		}
	})

	t.Run("earlier_in_same_bind_batch", func(t *testing.T) {
		var tb Table
		tb.Start(nil)
		why, with := tb.MintedWhy(minted, []Binding{given})
		if !strings.HasPrefix(why, "minted value reused:") || with.Name != given.Name {
			t.Errorf("MintedWhy(earlier=[given]) = (%q, %+v); want refused naming %s", why, with, given.Name)
		}
		if bad, with, _, ok := tb.BindAll(tb.Gen(), []Binding{given, minted}); ok || bad.Name != minted.Name || with.Name != given.Name {
			t.Errorf("BindAll([given, minted]) = (bad=%+v with=%+v ok=%v); want refused %s beside %s", bad, with, ok, minted.Name, given.Name)
		}
	})
}

// A fresh uuid4 bind reusing a v4 UUID literal served earlier in replay answers
// (including across ReadRunOf tables) must be refused.
func TestTable_MintedFormatReusesServedUUIDIsRefused(t *testing.T) {
	const (
		recMint = "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9"
		seeded  = "9e9d3bbb-4711-47d4-b6ac-ee2563308712"
		fresh   = "7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f"
	)
	var runTb, scopeTb Table
	runTb.KeepRun()
	scopeTb.ReadRunOf(&runTb)
	scopeTb.Start(nil)
	scopeTb.NoteServedUUIDs("mock-list", `{"apps":[{"id":"`+seeded+`"}]}`)

	reused := Binding{Name: "appId", Value: seeded, Recorded: recMint, Mock: "mock-create", Place: "body.id", Format: models.VariableFormatUUID4}
	why, with := scopeTb.MintedWhy(reused, nil)
	if !strings.HasPrefix(why, "minted value reused:") || with.Mock != "mock-list" || with.Place != "served answer" {
		t.Fatalf("MintedWhy(served uuid) = (%q, %+v); want refused naming mock-list", why, with)
	}
	if _, _, _, ok := scopeTb.BindAll(scopeTb.Gen(), []Binding{reused}); ok {
		t.Fatal("BindAll accepted fresh uuid4 reusing served answer UUID")
	}
	okBind := Binding{Name: "appId", Value: fresh, Recorded: recMint, Mock: "mock-create", Place: "body.id", Format: models.VariableFormatUUID4}
	if _, _, _, ok := scopeTb.BindAll(scopeTb.Gen(), []Binding{okBind}); !ok {
		t.Fatal("BindAll rejected genuinely fresh uuid4")
	}
}

// Same-call reuse across two Format-minted variables must be refused by both
// MintedWhy and BindAll.
func TestTable_MintedFormatSameCallReuseIsRefused(t *testing.T) {
	const (
		recA = "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9"
		recB = "0b1c2d3e-4f5a-4b6c-8d7e-9f0a1b2c3d4e"
		live = "7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f"
	)
	first := Binding{Name: "reqId1", Value: live, Recorded: recA, Mock: "mock-1", Place: "body.id1", Format: models.VariableFormatUUID4, Call: true}
	second := Binding{Name: "reqId2", Value: live, Recorded: recB, Mock: "mock-1", Place: "body.id2", Format: models.VariableFormatUUID4, Call: true}
	var tb Table
	tb.Start(nil)
	if why, with := tb.MintedWhy(second, []Binding{first}); !strings.HasPrefix(why, "minted value reused:") || with.Name != "reqId1" {
		t.Fatalf("same-call Format reuse MintedWhy = (%q, %+v); want refused naming reqId1", why, with)
	}
	if bad, with, _, ok := tb.BindAll(tb.Gen(), []Binding{first, second}); ok || bad.Name != "reqId2" || with.Name != "reqId1" {
		t.Fatalf("same-call Format reuse BindAll = (bad=%+v with=%+v ok=%v); want refused reqId2 beside reqId1", bad, with, ok)
	}
}

// VariableFormatUUID4Base64 enforces 16-byte base64 RFC 4122 v4 UUID shape and
// freshness (for binary subtype-4 UUIDs).
func TestMintedWhy_UUID4Base64(t *testing.T) {
	toB64 := func(uuid string) string {
		raw, err := hex.DecodeString(strings.ReplaceAll(uuid, "-", ""))
		if err != nil {
			t.Fatalf("hex decode %q: %v", uuid, err)
		}
		return base64.StdEncoding.EncodeToString(raw)
	}
	recB64 := toB64("fff805f2-e2c5-4c0e-a656-6ac238c8b5c9")
	liveB64 := toB64("7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f")
	v7B64 := toB64("0199f1c4-8f40-7c3a-9b1e-2f6d3a4b5c6d")

	mk := func(val string) Binding {
		return Binding{
			Name: "binId", Value: val, Recorded: recB64, Mock: "mock-1",
			Place: "body.cmd.documents.0._id.$binary.base64", Format: models.VariableFormatUUID4Base64,
		}
	}
	if why := MintedWhy(mk(liveB64)); why != "" {
		t.Fatalf("fresh v4 base64 UUID refused: %s", why)
	}
	if why := MintedWhy(mk(recB64)); !strings.HasPrefix(why, "minted value reused:") {
		t.Fatalf("recorded v4 base64 reuse = %q; want minted value reused", why)
	}
	for _, bad := range []string{v7B64, "not-base64", "7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f", "AAAAAAAAAAAAAAAAAAAAAA=="} {
		if why := MintedWhy(mk(bad)); !strings.HasPrefix(why, "minted value of another shape:") {
			t.Fatalf("bad base64 %q: MintedWhy = %q; want minted value of another shape", bad, why)
		}
	}
}
