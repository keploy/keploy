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
