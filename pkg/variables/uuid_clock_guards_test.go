package variables

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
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

// UUID freshness must compare canonical 16-byte identity across case, dashed vs
// base64 spellings, MongoDB $binary subtype "04" payloads, percent-escaped
// links, and ended-scope test givens, while preserving hex-boundary rejection
// and same-entity whole-vs-word matching.
func TestTable_CanonicalUUIDv4FreshnessAcrossCaseBase64EscapesAndScopes(t *testing.T) {
	toB64 := func(uuid string) string {
		raw, err := hex.DecodeString(strings.ReplaceAll(uuid, "-", ""))
		if err != nil {
			t.Fatalf("hex decode %q: %v", uuid, err)
		}
		return base64.StdEncoding.EncodeToString(raw)
	}
	const (
		recA   = "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9"
		recB   = "0b1c2d3e-4f5a-4b6c-8d7e-9f0a1b2c3d4e"
		seeded = "9e9d3bbb-4711-47d4-b6ac-ee2563308712"
		liveX  = "7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f"
		liveY  = "11223344-5566-4777-8888-99aabbccddee"
	)
	seededUpper := strings.ToUpper(seeded)
	seededB64 := toB64(seeded)
	liveXUpper := strings.ToUpper(liveX)
	liveXB64 := toB64(liveX)
	recAB64 := toB64(recA)
	recAUpper := strings.ToUpper(recA)

	t.Run("recorded value sent back in uppercase is refused", func(t *testing.T) {
		b := Binding{Name: "appId", Value: recAUpper, Recorded: recA, Mock: "mock-1", Place: "body.id", Format: models.VariableFormatUUID4}
		if why := MintedWhy(b); !strings.HasPrefix(why, "minted value reused:") {
			t.Fatalf("uppercase recorded reuse = %q; want minted value reused", why)
		}
	})

	t.Run("run-minted id reused in uppercase or base64 is refused", func(t *testing.T) {
		var tb Table
		tb.Start(nil)
		first := Binding{Name: "appId", Value: liveX, Recorded: recA, Mock: "mock-1", Place: "body.id", Format: models.VariableFormatUUID4}
		if _, _, _, ok := tb.BindAll(tb.Gen(), []Binding{first}); !ok {
			t.Fatal("first fresh bind failed")
		}
		tb.Start(nil)
		upper := Binding{Name: "otherId", Value: liveXUpper, Recorded: recB, Mock: "mock-2", Place: "body.id", Format: models.VariableFormatUUID4}
		if why, with := tb.MintedWhy(upper, nil); !strings.HasPrefix(why, "minted value reused:") || with.Name != "appId" {
			t.Fatalf("uppercase minted reuse MintedWhy = (%q, %+v); want refused naming appId", why, with)
		}
		if _, _, _, ok := tb.BindAll(tb.Gen(), []Binding{upper}); ok {
			t.Fatal("uppercase minted reuse passed BindAll")
		}
		asB64 := Binding{Name: "binId", Value: liveXB64, Recorded: recAB64, Mock: "mock-3", Place: "body.id.$binary.base64", Format: models.VariableFormatUUID4Base64}
		if why, with := tb.MintedWhy(asB64, nil); !strings.HasPrefix(why, "minted value reused:") || with.Name != "appId" {
			t.Fatalf("base64 reuse of dashed minted MintedWhy = (%q, %+v); want refused naming appId", why, with)
		}
		if _, _, _, ok := tb.BindAll(tb.Gen(), []Binding{asB64}); ok {
			t.Fatal("base64 reuse of dashed minted passed BindAll")
		}
	})

	t.Run("run-minted base64 id reused as dashed text is refused", func(t *testing.T) {
		var tb Table
		tb.Start(nil)
		first := Binding{Name: "binId", Value: liveXB64, Recorded: recAB64, Mock: "mock-1", Place: "body.id.$binary.base64", Format: models.VariableFormatUUID4Base64}
		if _, _, _, ok := tb.BindAll(tb.Gen(), []Binding{first}); !ok {
			t.Fatal("first base64 bind failed")
		}
		tb.Start(nil)
		asText := Binding{Name: "textId", Value: liveX, Recorded: recB, Mock: "mock-2", Place: "body.id", Format: models.VariableFormatUUID4}
		if why, with := tb.MintedWhy(asText, nil); !strings.HasPrefix(why, "minted value reused:") || with.Name != "binId" {
			t.Fatalf("dashed reuse of base64 minted MintedWhy = (%q, %+v); want refused naming binId", why, with)
		}
		if _, _, _, ok := tb.BindAll(tb.Gen(), []Binding{asText}); ok {
			t.Fatal("dashed reuse of base64 minted passed BindAll")
		}
	})

	t.Run("given id reused in another case or in a later test scope is refused", func(t *testing.T) {
		var tb Table
		tb.Start([]Binding{{Name: "given_id", Value: liveXUpper, Recorded: recB, Given: true, Mock: "test-1", Place: "test.req"}})
		lower := Binding{Name: "appId", Value: liveX, Recorded: recA, Mock: "mock-1", Place: "body.id", Format: models.VariableFormatUUID4}
		if why, with := tb.MintedWhy(lower, nil); !strings.HasPrefix(why, "minted value reused:") || with.Name != "given_id" {
			t.Fatalf("lower reuse of upper given = (%q, %+v); want refused naming given_id", why, with)
		}
		if _, _, _, ok := tb.BindAll(tb.Gen(), []Binding{lower}); ok {
			t.Fatal("lower reuse of upper given passed BindAll")
		}
		// Next test scope: ended scope's given UUID must still be refused.
		tb.Start(nil)
		if why, with := tb.MintedWhy(lower, nil); !strings.HasPrefix(why, "minted value reused:") || with.Name != "given_id" {
			t.Fatalf("ended-scope given reuse = (%q, %+v); want refused naming given_id", why, with)
		}
		if _, _, _, ok := tb.BindAll(tb.Gen(), []Binding{lower}); ok {
			t.Fatal("ended-scope given reuse passed BindAll")
		}
	})

	t.Run("served answer case normalization and base64 cross-spelling", func(t *testing.T) {
		// Served lowercase, bound uppercase (pins lowercase lookup).
		var tb1 Table
		tb1.Start(nil)
		tb1.NoteServedUUIDs("mock-list-lower", `{"id":"`+seeded+`"}`)
		bUpper := Binding{Name: "appId", Value: seededUpper, Recorded: recA, Mock: "mock-c", Place: "body.id", Format: models.VariableFormatUUID4}
		if why, with := tb1.MintedWhy(bUpper, nil); !strings.HasPrefix(why, "minted value reused:") || with.Mock != "mock-list-lower" {
			t.Fatalf("upper bind of lower served = (%q, %+v); want refused naming mock-list-lower", why, with)
		}
		// Served uppercase, bound lowercase (pins lowercase indexing).
		var tb2 Table
		tb2.Start(nil)
		tb2.NoteServedUUIDs("mock-list-upper", `{"id":"`+seededUpper+`"}`)
		bLower := Binding{Name: "appId", Value: seeded, Recorded: recA, Mock: "mock-c", Place: "body.id", Format: models.VariableFormatUUID4}
		if why, with := tb2.MintedWhy(bLower, nil); !strings.HasPrefix(why, "minted value reused:") || with.Mock != "mock-list-upper" {
			t.Fatalf("lower bind of upper served = (%q, %+v); want refused naming mock-list-upper", why, with)
		}
		// Served dashed text, bound as uuid4-base64.
		bBase64 := Binding{Name: "binId", Value: seededB64, Recorded: recAB64, Mock: "mock-c", Place: "body.id.$binary.base64", Format: models.VariableFormatUUID4Base64}
		if why, with := tb1.MintedWhy(bBase64, nil); !strings.HasPrefix(why, "minted value reused:") || with.Mock != "mock-list-lower" {
			t.Fatalf("base64 bind of dashed served = (%q, %+v); want refused naming mock-list-lower", why, with)
		}
		// Served Mongo $binary subtype 04 (both v2 key orders and legacy v1), bound as dashed and base64.
		for _, tc := range []struct {
			name string
			doc  string
		}{
			{"v2_base64_first", `{"_id":{"$binary":{"base64":"` + seededB64 + `","subType":"04"}}}`},
			{"v2_subtype_first", `{"_id":{"$binary":{"subType":"04","base64":"` + seededB64 + `"}}}`},
			{"v1_legacy_type", `{"_id":{"$binary":"` + seededB64 + `","$type":"04"}}`},
		} {
			var tbm Table
			tbm.Start(nil)
			tbm.NoteServedUUIDs("mock-"+tc.name, tc.doc)
			if why, _ := tbm.MintedWhy(bLower, nil); !strings.HasPrefix(why, "minted value reused:") {
				t.Errorf("%s: dashed bind of served $binary = %q; want refused", tc.name, why)
			}
			if why, _ := tbm.MintedWhy(bBase64, nil); !strings.HasPrefix(why, "minted value reused:") {
				t.Errorf("%s: base64 bind of served $binary = %q; want refused", tc.name, why)
			}
		}
	})

	t.Run("percent-escaped links are noted while hex runs are not", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			text string
		}{
			{"escaped_slash", `{"next":"https%3A%2F%2Fapi.example%2Fapps%2F` + seeded + `"}`},
			{"escaped_equals", `{"next":"https%3A%2F%2Fapi.example%2Fcb%3FappId%3D` + seeded + `"}`},
			{"escaped_dashes", `{"next":"appId%3D` + strings.ReplaceAll(seeded, "-", "%2D") + `"}`},
		} {
			var tb Table
			tb.Start(nil)
			tb.NoteServedUUIDs("mock-esc", tc.text)
			b := Binding{Name: "appId", Value: seeded, Recorded: recA, Mock: "mock-c", Place: "body.id", Format: models.VariableFormatUUID4}
			if why, with := tb.MintedWhy(b, nil); !strings.HasPrefix(why, "minted value reused:") || with.Mock != "mock-esc" {
				t.Errorf("%s: escaped served id = (%q, %+v); want refused naming mock-esc", tc.name, why, with)
			}
		}
		// Control: hex-letter adjacency (or %30='0') must not treat a longer hex run as a UUID.
		var tbHex Table
		tbHex.Start(nil)
		tbHex.NoteServedUUIDs("mock-hex", `{"hash":"dead`+liveY+`","tail":"`+liveY+`beef","esc0":"%30`+liveY+`"}`)
		bFresh := Binding{Name: "appId", Value: liveY, Recorded: recA, Mock: "mock-c", Place: "body.id", Format: models.VariableFormatUUID4}
		if why, _ := tbHex.MintedWhy(bFresh, nil); why != "" {
			t.Errorf("hex-adjacent non-UUID wrongly noted as served: %q", why)
		}
	})

	t.Run("same entity whole uuid4 beside its own word-run still passes", func(t *testing.T) {
		whole := Binding{Name: "appId", Value: liveX, Recorded: recA, Mock: "mock-1", Place: "body.id", Format: models.VariableFormatUUID4}
		word := Binding{
			Name: "appWord0", Value: strings.Split(liveX, "-")[0], Recorded: strings.Split(recA, "-")[0],
			Mock: "mock-2", Place: "body.key#1", WordRun: liveX, WordRunRecorded: recA, WordRunAt: 0,
		}
		if TwoValues(whole, word) || TwoValues(word, whole) {
			t.Fatalf("same entity whole uuid4 and word-run with matching recorded word was refused as collapse")
		}
	})

	t.Run("double percent-escaped link is noted", func(t *testing.T) {
		var tb Table
		tb.Start(nil)
		tb.NoteServedUUIDs("mock-dbl", `https://example.test/r?to=%252Fitems%252F`+liveX+`%252Fedit`)
		b := Binding{Name: "appId", Value: liveX, Recorded: recA, Mock: "mock-create", Place: "body.id", Format: models.VariableFormatUUID4}
		if why, with := tb.MintedWhy(b, nil); !strings.HasPrefix(why, "minted value reused:") || with.Mock != "mock-dbl" {
			t.Errorf("double percent-escaped id was not refused: why=%q with=%+v", why, with)
		}
	})

	t.Run("bson binary subtype short 4 and legacy subtype 03 orders are noted", func(t *testing.T) {
		rawX, err := hex.DecodeString(strings.ReplaceAll(liveX, "-", ""))
		if err != nil {
			t.Fatal(err)
		}
		var cs [16]byte
		cs[0], cs[1], cs[2], cs[3] = rawX[3], rawX[2], rawX[1], rawX[0]
		cs[4], cs[5] = rawX[5], rawX[4]
		cs[6], cs[7] = rawX[7], rawX[6]
		copy(cs[8:], rawX[8:])
		var jv [16]byte
		for i := 0; i < 8; i++ {
			jv[i] = rawX[7-i]
			jv[8+i] = rawX[15-i]
		}
		cases := []struct {
			name string
			doc  string
		}{
			{"v2_short4", `{"_id":{"$binary":{"base64":"` + liveXB64 + `","subType":"4"}}}`},
			{"v2_subtype03_std", `{"_id":{"$binary":{"base64":"` + liveXB64 + `","subType":"03"}}}`},
			{"v1_subtype03_std", `{"_id":{"$binary":"` + liveXB64 + `","$type":"03"}}`},
			{"v2_subtype03_csharp", `{"_id":{"$binary":{"base64":"` + base64.StdEncoding.EncodeToString(cs[:]) + `","subType":"03"}}}`},
			{"v2_subtype03_java", `{"_id":{"$binary":{"base64":"` + base64.StdEncoding.EncodeToString(jv[:]) + `","subType":"03"}}}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var tb Table
				tb.Start(nil)
				tb.NoteServedUUIDs("mock-"+tc.name, tc.doc)
				bText := Binding{Name: "appId", Value: liveX, Recorded: recA, Mock: "mock-create", Place: "body.id", Format: models.VariableFormatUUID4}
				if why, _ := tb.MintedWhy(bText, nil); !strings.HasPrefix(why, "minted value reused:") {
					t.Errorf("%s text bind was not refused: %q", tc.name, why)
				}
				bB64 := Binding{Name: "appId", Value: liveXB64, Recorded: recAB64, Mock: "mock-create", Place: "body.id", Format: models.VariableFormatUUID4Base64}
				if why, _ := tb.MintedWhy(bB64, nil); !strings.HasPrefix(why, "minted value reused:") {
					t.Errorf("%s base64 bind was not refused: %q", tc.name, why)
				}
			})
		}
	})

	t.Run("32hex bytea json unicode escape and jwt sub claim are noted", func(t *testing.T) {
		hexX := strings.ReplaceAll(liveX, "-", "")
		jwtHdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256"}`))
		jwtPay := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"` + liveX + `"}`))
		cases := []struct {
			name string
			body string
		}{
			{"32hex", `{"id":"` + hexX + `"}`},
			{"bytea_hex", `\x` + hexX},
			{"json_unicode_escape", `"\u003ca href=\"/apps\"\u003e` + liveX + `\u003c/a\u003e"`},
			{"jwt_sub", `{"token":"` + jwtHdr + `.` + jwtPay + `.sig"}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var tb Table
				tb.Start(nil)
				tb.NoteServedUUIDs("mock-"+tc.name, tc.body)
				b := Binding{Name: "appId", Value: liveX, Recorded: recA, Mock: "mock-create", Place: "body.id", Format: models.VariableFormatUUID4}
				if why, _ := tb.MintedWhy(b, nil); !strings.HasPrefix(why, "minted value reused:") {
					t.Errorf("%s was not refused: %q", tc.name, why)
				}
			})
		}
	})

	t.Run("give-path given reused in a later test scope is refused", func(t *testing.T) {
		var tb Table
		tb.Start(nil)
		if _, ok := tb.Give(Binding{Name: "given_id", Value: liveX, Recorded: recA, Given: true, Mock: "test-1", Place: "test.req"}); !ok {
			t.Fatal("Give returned false")
		}
		// Advance to the next test scope; the run-level givenUUIDs set must retain liveX.
		tb.Start(nil)
		b := Binding{Name: "appId", Value: strings.ToUpper(liveX), Recorded: recB, Mock: "mock-create", Place: "body.id", Format: models.VariableFormatUUID4}
		if why, _ := tb.MintedWhy(b, nil); !strings.HasPrefix(why, "minted value reused:") {
			t.Errorf("Give-path given reused in later scope was not refused: %q", why)
		}
		if _, _, _, ok := tb.BindAll(tb.Gen(), []Binding{b}); ok {
			t.Errorf("BindAll accepted Give-path given reused in later scope")
		}
	})
}

func TestTable_DeclaredMintedRuleCanonicalFreshness(t *testing.T) {
	const (
		recA  = "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9"
		liveX = "7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f"
	)
	shape := &models.MintedShape{Rule: "audit-id", MintedForm: models.MintedForm{MinLen: 36, MaxLen: 36}}

	t.Run("in_force_given_other_case", func(t *testing.T) {
		var tb Table
		tb.Start([]Binding{{Name: "given_id", Value: liveX, Recorded: recA, Given: true, Mock: "test-1", Place: "test.req"}})
		b := Binding{Name: "auditId", Value: strings.ToUpper(liveX), Recorded: recA, Mock: "mock-1", Place: "body.id", Minted: shape}
		if _, _, _, ok := tb.BindAll(tb.Gen(), []Binding{b}); ok {
			t.Fatal("BindAll accepted declared minted rule reusing in-force given in uppercase")
		}
	})

	t.Run("beside_given_other_case", func(t *testing.T) {
		var runTb, childTb Table
		runTb.KeepRun()
		childTb.ReadRunOf(&runTb)
		// Keep runTb in startup (!began) so readersScopes() exposes childTb's givens as beside.
		childTb.Start([]Binding{{Name: "given_id", Value: liveX, Recorded: recA, Given: true, Mock: "test-2", Place: "test.req"}})
		b := Binding{Name: "auditId", Value: strings.ToUpper(liveX), Recorded: recA, Mock: "mock-1", Place: "body.id", Minted: shape}
		if _, _, _, ok := runTb.BindAll(runTb.Gen(), []Binding{b}); ok {
			t.Fatal("BindAll accepted declared minted rule reusing beside given in uppercase")
		}
	})

	t.Run("recorded_other_case_why_reports_recorded", func(t *testing.T) {
		b := Binding{Name: "auditId", Value: strings.ToUpper(recA), Recorded: recA, Mock: "mock-1", Place: "body.id", Minted: shape}
		why := MintedWhy(b)
		if !strings.HasPrefix(why, "minted value reused:") || !strings.Contains(why, "value it was recorded with") {
			t.Fatalf("MintedWhy(declared uppercase recorded) = %q; want recorded reuse wording", why)
		}
	})
}

func TestTable_TwoValuesAndWordCollapseAreCanonicalAcrossCaseAndBase64(t *testing.T) {
	const (
		recA  = "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9"
		recB  = "11111111-2222-4333-8444-555555555555"
		liveX = "7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f"
		liveY = "9e9d3bbb-8b2d-47d4-b6ac-ee2563308712" // shares word #1 ("8b2d") with liveX by chance
	)
	rawX, _ := hex.DecodeString(strings.ReplaceAll(liveX, "-", ""))
	liveXB64 := base64.StdEncoding.EncodeToString(rawX)
	rawB, _ := hex.DecodeString(strings.ReplaceAll(recB, "-", ""))
	recBB64 := base64.StdEncoding.EncodeToString(rawB)

	for _, proven := range []string{"", "1"} {
		name := "proven_unset"
		if proven == "1" {
			name = "proven_1"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			// Whole non-minted UUID vs UPPERCASE and base64 fresh uuid4 bind (both orders).
			org := Binding{Name: "orgId", Value: liveX, Recorded: recA, Mock: "mock-org", Place: "body.orgId"}
			appUp := Binding{Name: "appId", Value: strings.ToUpper(liveX), Recorded: recB, Mock: "mock-app", Place: "body.appId", Format: models.VariableFormatUUID4}
			appB64 := Binding{Name: "appId", Value: liveXB64, Recorded: recBB64, Mock: "mock-app", Place: "body.appId", Format: models.VariableFormatUUID4Base64}
			if !TwoValues(org, appUp) || !TwoValues(appUp, org) {
				t.Errorf("TwoValues failed to refuse uppercase whole uuid4 colliding with non-minted orgId")
			}
			if !TwoValues(org, appB64) || !TwoValues(appB64, org) {
				t.Errorf("TwoValues failed to refuse base64 whole uuid4 colliding with non-minted orgId")
			}

			// 5-word bound entity vs UPPERCASE, lowercase, and base64 fresh uuid4 bind (both word cases).
			word0 := Binding{
				Name: "orgWord0", Value: strings.Split(liveX, "-")[0], Recorded: strings.Split(recA, "-")[0],
				Mock: "mock-org", Place: "url.path[1]#0", WordRun: liveX, WordRunRecorded: recA, WordRunAt: 0,
			}
			word0Up := Binding{
				Name: "orgWord0Up", Value: strings.ToUpper(strings.Split(liveX, "-")[0]), Recorded: strings.ToUpper(strings.Split(recA, "-")[0]),
				Mock: "mock-org", Place: "url.path[1]#0", WordRun: strings.ToUpper(liveX), WordRunRecorded: strings.ToUpper(recA), WordRunAt: 0,
			}
			appLow := Binding{Name: "appId", Value: liveX, Recorded: recB, Mock: "mock-app", Place: "body.appId", Format: models.VariableFormatUUID4}
			if !TwoValues(word0, appUp) || !TwoValues(appUp, word0) {
				t.Errorf("TwoValues failed to refuse uppercase whole uuid4 collapsing onto lowercase word-run")
			}
			if !TwoValues(word0Up, appLow) || !TwoValues(appLow, word0Up) {
				t.Errorf("TwoValues failed to refuse lowercase whole uuid4 collapsing onto uppercase word-run")
			}
			if !TwoValues(word0, appB64) || !TwoValues(appB64, word0) || !TwoValues(word0Up, appB64) || !TwoValues(appB64, word0Up) {
				t.Errorf("TwoValues failed to refuse base64 whole uuid4 collapsing onto word-run")
			}

			// Control: chance 1-word overlap across two distinct UUIDs still passes when proven=1.
			if proven == "1" {
				word1 := Binding{
					Name: "orgWord1", Value: strings.Split(liveX, "-")[1], Recorded: strings.Split(recA, "-")[1],
					Mock: "mock-org", Place: "url.path[1]#1", WordRun: liveX, WordRunRecorded: recA, WordRunAt: 1,
				}
				distinctUp := Binding{Name: "otherId", Value: strings.ToUpper(liveY), Recorded: recB, Mock: "mock-other", Place: "body.id", Format: models.VariableFormatUUID4}
				if TwoValues(word1, distinctUp) || TwoValues(distinctUp, word1) {
					t.Errorf("chance 1-word overlap across two distinct UUIDs was wrongly refused")
				}
			}
		})
	}
}

func TestTable_LateNoteAcrossNewSetDoesNotPoisonNewSetMemo(t *testing.T) {
	const (
		recA  = "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9"
		uuid1 = "9e9d3bbb-4711-47d4-b6ac-ee2563308712"
		uuid2 = "7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f"
	)
	var tb Table
	tb.Start(nil)

	// Simulate an in-flight NoteServedSpec from set 0 that checks specAlreadyNoted
	// before NewSet() and completes markSpecNoted after NewSet().
	oldGen, done := tb.specAlreadyNoted("mock-1")
	if done {
		t.Fatal("fresh table already had mock-1 noted")
	}
	tb.NewSet()
	tb.Start(nil)
	tb.markSpecNoted(oldGen, "mock-1", []string{uuid1})

	// Set 1 now serves its own mock-1 containing uuid2; the late set-0 note
	// must NOT have poisoned set 1's notedMocks memo.
	tb.NoteServedSpec("mock-1", &models.MockSpec{
		HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"id":"` + uuid2 + `"}`},
	})
	b2 := Binding{Name: "appId", Value: uuid2, Recorded: recA, Mock: "mock-create", Place: "body.id", Format: models.VariableFormatUUID4}
	if why, with := tb.MintedWhy(b2, nil); !strings.HasPrefix(why, "minted value reused:") || with.Mock != "mock-1" {
		t.Fatalf("set 1 mock-1 uuid2 was skipped due to poisoned memo: why=%q with=%+v", why, with)
	}
	// Set 0's uuid1 is still remembered in run-lifetime served set.
	b1 := Binding{Name: "appId", Value: uuid1, Recorded: recA, Mock: "mock-create", Place: "body.id", Format: models.VariableFormatUUID4}
	if why, _ := tb.MintedWhy(b1, nil); !strings.HasPrefix(why, "minted value reused:") {
		t.Fatalf("late set 0 uuid1 was lost from served set: why=%q", why)
	}
}

func TestTable_NoteServedSpecPerfScalesLinearlyAndAvoidsFullCopyOnEscapes(t *testing.T) {
	const recA = "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9"

	t.Run("50000_distinct_uuids_linear", func(t *testing.T) {
		const n = 50000
		var b strings.Builder
		b.Grow(n * 42)
		for i := 0; i < n; i++ {
			fmt.Fprintf(&b, `{"id":"7a91c304-8b2d-4f19-9e01-%012x"}`, i)
		}
		spec := models.MockSpec{HTTPResp: &models.HTTPResp{StatusCode: 200, Body: b.String()}}
		var tb Table
		tb.Start(nil)
		start := time.Now()
		tb.NoteServedSpec("mock-list-50k", &spec)
		elapsed := time.Since(start)
		if elapsed > 2*time.Second {
			t.Fatalf("NoteServedSpec(50k ids) took %v; expected linear-time scan", elapsed)
		}
		lastID := fmt.Sprintf("7a91c304-8b2d-4f19-9e01-%012x", n-1)
		if why, _ := tb.MintedWhy(Binding{Name: "id", Value: lastID, Recorded: recA, Mock: "mock-c", Place: "body.id", Format: models.VariableFormatUUID4}, nil); !strings.HasPrefix(why, "minted value reused:") {
			t.Fatalf("last id of 50k list was not noted: %q", why)
		}
	})

	t.Run("64MiB_body_with_percent_escape_bounded_alloc", func(t *testing.T) {
		const target = "7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f"
		const size = 64 * 1024 * 1024
		buf := make([]byte, size)
		for i := range buf {
			buf[i] = 'x'
		}
		copy(buf[size/2:], "%2F"+target+"%2F")
		spec := models.MockSpec{HTTPResp: &models.HTTPResp{StatusCode: 200, Body: string(buf)}}

		var tb Table
		tb.Start(nil)
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		tb.NoteServedSpec("mock-big-esc", &spec)
		runtime.ReadMemStats(&after)

		allocDelta := after.TotalAlloc - before.TotalAlloc
		if allocDelta > 4*1024*1024 {
			t.Fatalf("NoteServedSpec(64MiB with %%2F) allocated %d bytes; want bounded local decode window (<4 MiB)", allocDelta)
		}
		if why, with := tb.MintedWhy(Binding{Name: "id", Value: target, Recorded: recA, Mock: "mock-c", Place: "body.id", Format: models.VariableFormatUUID4}, nil); !strings.HasPrefix(why, "minted value reused:") || with.Mock != "mock-big-esc" {
			t.Fatalf("escaped id in 64MiB body was not noted: why=%q with=%+v", why, with)
		}
	})
}

// NoteServedSpec extracts v4 UUIDs from response payloads across every mock
// protocol (HTTP headers, HTTP/2, gRPC, MongoDB, PostgresV3 text and binary,
// MySQL, and Generic).
func TestTable_NoteServedSpecAcrossProtocols(t *testing.T) {
	const recA = "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9"
	toBytes := func(uuid string) []byte {
		raw, err := hex.DecodeString(strings.ReplaceAll(uuid, "-", ""))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	cases := []struct {
		name string
		uuid string
		spec models.MockSpec
	}{
		{
			name: "http_location_header",
			uuid: "9e9d3bbb-4711-47d4-b6ac-ee2563308712",
			spec: models.MockSpec{HTTPResp: &models.HTTPResp{Header: map[string]string{"Location": "/apps/9e9d3bbb-4711-47d4-b6ac-ee2563308712"}}},
		},
		{
			name: "http2_body",
			uuid: "7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f",
			spec: models.MockSpec{HTTP2Resp: &models.HTTP2Resp{Body: `{"id":"7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f"}`}},
		},
		{
			name: "grpc_body",
			uuid: "11223344-5566-4777-8888-99aabbccddee",
			spec: models.MockSpec{GRPCResp: &models.GrpcResp{Body: models.GrpcLengthPrefixedMessage{DecodedData: `id: "11223344-5566-4777-8888-99aabbccddee"`}}},
		},
		{
			name: "postgres_v3_text_and_binary",
			uuid: "22334455-6677-4888-9999-aabbccddeeff",
			spec: models.MockSpec{PostgresV3: &models.PostgresV3Spec{
				Type: models.PostgresV3TypeQuery,
				Query: &models.PostgresV3QuerySpec{
					Response: &models.PostgresV3Response{
						Rows: []models.PostgresV3Cells{{{Value: toBytes("22334455-6677-4888-9999-aabbccddeeff")}}},
					},
				},
			}},
		},
		{
			name: "generic_base64",
			uuid: "33445566-7788-4999-aaaa-bbccddeeff00",
			spec: models.MockSpec{GenericResponses: []models.Payload{{
				Message: []models.OutputBinary{{Type: "base64", Data: base64.StdEncoding.EncodeToString([]byte("33445566-7788-4999-aaaa-bbccddeeff00"))}},
			}}},
		},
		{
			name: "generic_text_payload",
			uuid: "44556677-8899-4aaa-bbbb-ccddeeff0011",
			spec: models.MockSpec{GenericResponses: []models.Payload{{
				Message: []models.OutputBinary{{Type: "utf-8", Data: "OK 44556677-8899-4aaa-bbbb-ccddeeff0011"}},
			}}},
		},
		{
			name: "generic_base64_embedded_raw_16_bytes",
			uuid: "55667788-99aa-4bbb-8ccc-ddeeff001122",
			spec: func() models.MockSpec {
				frame := append([]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07}, toBytes("55667788-99aa-4bbb-8ccc-ddeeff001122")...)
				frame = append(frame, 0xfe, 0xed, 0xfa, 0xce)
				return models.MockSpec{GenericResponses: []models.Payload{{
					Message: []models.OutputBinary{{Type: "base64", Data: base64.StdEncoding.EncodeToString(frame)}},
				}}}
			}(),
		},
		{
			name: "mongo_op_reply",
			uuid: "66778899-aabb-4ccc-9ddd-eeff00112233",
			spec: models.MockSpec{MongoResponses: []models.MongoResponse{{
				Message: &models.MongoOpReply{Documents: []string{`{"_id":"66778899-aabb-4ccc-9ddd-eeff00112233"}`}},
			}}},
		},
		{
			name: "mysql_text_result_set",
			uuid: "778899aa-bbcc-4ddd-aeee-ff0011223344",
			spec: models.MockSpec{MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Message: &mysql.TextResultSet{
						Rows: []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Value: "778899aa-bbcc-4ddd-aeee-ff0011223344"}}}},
					},
				},
			}}},
		},
		{
			name: "mysql_binary_result_set",
			uuid: "8899aabb-ccdd-4eee-bfff-001122334455",
			spec: models.MockSpec{MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Message: &mysql.BinaryProtocolResultSet{
						Rows: []*mysql.BinaryRow{{Values: []mysql.ColumnEntry{{Value: toBytes("8899aabb-ccdd-4eee-bfff-001122334455")}}}},
					},
				},
			}}},
		},
		{
			name: "postgres_v3_jsonb_map_cell",
			uuid: "99aabbcc-ddee-4fff-8000-112233445566",
			spec: models.MockSpec{PostgresV3: &models.PostgresV3Spec{
				Type: models.PostgresV3TypeQuery,
				Query: &models.PostgresV3QuerySpec{
					Response: &models.PostgresV3Response{
						Rows: []models.PostgresV3Cells{{{Value: map[string]any{"nested": "99aabbcc-ddee-4fff-8000-112233445566"}}}},
					},
				},
			}},
		},
		{
			name: "postgres_v3_array_slice_cell",
			uuid: "aabbccdd-eeff-4000-9111-223344556677",
			spec: models.MockSpec{PostgresV3: &models.PostgresV3Spec{
				Type: models.PostgresV3TypeQuery,
				Query: &models.PostgresV3QuerySpec{
					Response: &models.PostgresV3Response{
						Rows: []models.PostgresV3Cells{{{Value: []any{"aabbccdd-eeff-4000-9111-223344556677"}}}},
					},
				},
			}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var tb Table
			tb.Start(nil)
			tb.NoteServedSpec("mock-"+tc.name, &tc.spec)
			b := Binding{Name: "appId", Value: tc.uuid, Recorded: recA, Mock: "mock-create", Place: "body.id", Format: models.VariableFormatUUID4}
			if why, with := tb.MintedWhy(b, nil); !strings.HasPrefix(why, "minted value reused:") || with.Mock != "mock-"+tc.name {
				t.Errorf("%s: MintedWhy = (%q, %+v); want refused naming mock-%s", tc.name, why, with, tc.name)
			}
		})
	}
}
