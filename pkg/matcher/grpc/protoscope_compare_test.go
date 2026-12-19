package grpc

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/protocolbuffers/protoscope"
	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"google.golang.org/protobuf/encoding/protowire"
)

// These pin the default (non-decoded) gRPC body comparison, the one every
// replay uses when no proto files are given: in-cluster auto-replay always.
// The body there is protoscope text (field numbers, guessed types), compared
// after canonicalization.

// A noisy field is named by its field-number path on the protoscope body
// (body: ["8.2.1"] is field 1 of field 2 of field 8). Without it a gRPC
// response carrying a timestamp or a generated id can never be denoised on
// this path: noise used to be applied on the JSON path only, and a replay
// with no protos never takes that path.
func TestMatch_ProtoscopeBodyNoiseByFieldNumber(t *testing.T) {
	const recorded = "1: {\"order-1\"}\n8: {\n  2: {\n    1: 1795582799\n    2: 999999000\n  }\n  3: {\"Pending\"}\n}"

	t.Run("a listed field-number path is ignored", func(t *testing.T) {
		tc := grpcTestCase(recorded, map[string][]string{"body": {"8.2.1"}})
		actual := grpcActual(strings.Replace(recorded, "1795582799", "1795590000", 1))
		_, res := Match(tc, actual, map[string]map[string][]string{}, true, zap.NewNop(), false)
		if !decodedDataNormal(res) {
			t.Fatalf("field 8.2.1 is noise, so only a noisy field differs; got a body mismatch")
		}
	})

	t.Run("a field outside the noisy path is still compared", func(t *testing.T) {
		tc := grpcTestCase(recorded, map[string][]string{"body": {"8.2.1"}})
		actual := grpcActual(strings.Replace(recorded, "Pending", "Shipped", 1))
		_, res := Match(tc, actual, map[string]map[string][]string{}, true, zap.NewNop(), false)
		if decodedDataNormal(res) {
			t.Fatalf("field 8.3 is not noise and differs; got a match")
		}
	})

	t.Run("a noisy path covers every occurrence of a repeated field", func(t *testing.T) {
		rec := "4: {\n  1: 100\n  2: {\"a\"}\n}\n4: {\n  1: 200\n  2: {\"b\"}\n}"
		act := "4: {\n  1: 101\n  2: {\"a\"}\n}\n4: {\n  1: 201\n  2: {\"b\"}\n}"
		tc := grpcTestCase(rec, map[string][]string{"body": {"4.1"}})
		_, res := Match(tc, grpcActual(act), map[string]map[string][]string{}, true, zap.NewNop(), false)
		if !decodedDataNormal(res) {
			t.Fatalf("4.1 is noise in every element of repeated field 4; got a body mismatch")
		}
	})

	t.Run("global noise applies too", func(t *testing.T) {
		tc := grpcTestCase(recorded, nil)
		actual := grpcActual(strings.Replace(recorded, "1795582799", "1795590000", 1))
		global := map[string]map[string][]string{"body": {"8.2.1": {}}}
		_, res := Match(tc, actual, global, true, zap.NewNop(), false)
		if !decodedDataNormal(res) {
			t.Fatalf("8.2.1 is global noise; got a body mismatch")
		}
	})
}

// ignoreOrdering is the user's setting for every response body. The
// protoscope path read only the proven switch, so a user who asked for list
// order to matter (ignoreOrdering: false) had it ignored for gRPC without
// protos, while HTTP and decoded gRPC honoured it.
func TestMatch_ProtoscopeHonoursIgnoreOrdering(t *testing.T) {
	const rec = "3: {\"first\"}\n3: {\"second\"}"
	const act = "3: {\"second\"}\n3: {\"first\"}"

	t.Run("ignoreOrdering false: a reordered repeated field differs", func(t *testing.T) {
		_, res := Match(grpcTestCase(rec, nil), grpcActual(act), map[string]map[string][]string{}, false, zap.NewNop(), false)
		if decodedDataNormal(res) {
			t.Fatalf("ignoreOrdering is false and repeated field 3 came back reordered; got a match")
		}
	})

	t.Run("ignoreOrdering true: a reordered repeated field still differs", func(t *testing.T) {
		_, res := Match(grpcTestCase(rec, nil), grpcActual(act), map[string]map[string][]string{}, true, zap.NewNop(), false)
		if decodedDataNormal(res) {
			t.Fatalf("order is always enforced; got a match for a reordered repeated field")
		}
	})

	t.Run("different fields in a different order always match", func(t *testing.T) {
		_, res := Match(grpcTestCase("1: 5\n2: {\"x\"}", nil), grpcActual("2: {\"x\"}\n1: 5"), map[string]map[string][]string{}, false, zap.NewNop(), false)
		if !decodedDataNormal(res) {
			t.Fatalf("protobuf gives the order of different fields no meaning; got a mismatch")
		}
	})
}

// A body over the old 1 MiB canonicalization cap was compared as whitespace-
// normalized text, so field order suddenly mattered: the same message with
// its fields in another order failed only because it was large.
func TestMatch_ProtoscopeLargeBodyKeepsTheSameRules(t *testing.T) {
	big := strings.Repeat("x", 1<<20+16)
	rec := "1: {\"" + big + "\"}\n2: 5"
	act := "2: 5\n1: {\"" + big + "\"}"
	_, res := Match(grpcTestCase(rec, nil), grpcActual(act), map[string]map[string][]string{}, true, zap.NewNop(), false)
	if !decodedDataNormal(res) {
		t.Fatalf("a body over 1 MiB with its fields reordered must compare like a small one; got a mismatch")
	}
}

// A pattern is matched against the value as written in a pattern: a long
// string protoscope splits over quoted pieces is joined, a float's comment and
// width suffix are dropped.
func TestMatch_ProtoscopeNoisePatternsReadTheValue(t *testing.T) {
	long := func(id string) string {
		return "1: {\n  \"" + id[:60] + "\"\n  \"" + id[60:] + "\"\n}\n2: {\"keep\"}"
	}
	idA := "id-" + strings.Repeat("a", 140)
	idB := "id-" + strings.Repeat("b", 140)

	cases := []struct {
		name, rec, act string
		noise          map[string][]string
		match          bool
	}{
		{"a split long string matches its whole value", long(idA), long(idB), map[string][]string{"body.1": {"^id-"}}, true},
		{"a split long string not matching stays compared", long(idA), long("xx" + idB[2:]), map[string][]string{"body.1": {"^id-"}}, false},
		{"a float with a comment and suffix", "3: 0.5i32   # 0x3f000000i32\n2: {\"keep\"}", "3: 0.75i32   # 0x3f400000i32\n2: {\"keep\"}", map[string][]string{"body.3": {`^0\.\d+$`}}, true},
		{"a repeated element whose value matches", "4: {\n  1: {\"tok-1\"}\n}\n4: {\n  1: {\"tok-2\"}\n}", "4: {\n  1: {\"tok-9\"}\n}\n4: {\n  1: {\"tok-8\"}\n}", map[string][]string{"body.4.1": {"^tok-"}}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tc := grpcTestCase(c.rec, nil)
			global := map[string]map[string][]string{"body": c.noise}
			_, res := Match(tc, grpcActual(c.act), global, true, zap.NewNop(), false)
			if got := decodedDataNormal(res); got != c.match {
				t.Fatalf("match = %v, want %v", got, c.match)
			}
		})
	}
}

// A noise entry whose pattern does not compile ignores nothing: a typo must
// never widen noise to "always".
func TestMatch_ProtoscopeInvalidNoisePatternIgnoresNothing(t *testing.T) {
	global := map[string]map[string][]string{"body": {"body.1": {"[unclosed"}}}
	_, res := Match(grpcTestCase("1: {\"a\"}", nil), grpcActual("1: {\"b\"}"), global, true, zap.NewNop(), false)
	if decodedDataNormal(res) {
		t.Fatal("field 1 changed and its only noise pattern is invalid; it was ignored")
	}
}

// With order kept, a field the schema names as a map compares its entries in
// any order; another repeated field keeps its order.
func TestMatch_ProtoscopeMapEntriesHaveNoOrder(t *testing.T) {
	rec := "5: {\n  1: {\"k1\"}\n  2: 1\n}\n5: {\n  1: {\"k2\"}\n  2: 2\n}"
	act := "5: {\n  1: {\"k2\"}\n  2: 2\n}\n5: {\n  1: {\"k1\"}\n  2: 1\n}"
	if _, res := Match(grpcTestCase(rec, nil), grpcActual(act), map[string]map[string][]string{}, false, zap.NewNop(), false, WithUnorderedFields([]string{"5"})); !decodedDataNormal(res) {
		t.Fatal("map field 5's entries came back in another order; it failed")
	}
	if _, res := Match(grpcTestCase(rec, nil), grpcActual(act), map[string]map[string][]string{}, false, zap.NewNop(), false); decodedDataNormal(res) {
		t.Fatal("without the schema's word that field 5 is a map, its reorder must fail with order kept")
	}
}

// A set built once reads the same as the list it was built from.
func TestMatch_ProtoscopeUnorderedFieldSet(t *testing.T) {
	rec := "5: {\n  1: {\"k1\"}\n  2: 1\n}\n5: {\n  1: {\"k2\"}\n  2: 2\n}"
	act := "5: {\n  1: {\"k2\"}\n  2: 2\n}\n5: {\n  1: {\"k1\"}\n  2: 1\n}"
	if _, res := Match(grpcTestCase(rec, nil), grpcActual(act), map[string]map[string][]string{}, false, zap.NewNop(), false, WithUnorderedFieldSet(map[string]bool{"5": true})); !decodedDataNormal(res) {
		t.Fatal("map field 5's entries came back in another order; it failed")
	}
	if _, res := Match(grpcTestCase(rec, nil), grpcActual(act), map[string]map[string][]string{}, false, zap.NewNop(), false, WithUnorderedFieldSet(map[string]bool{"6": true})); decodedDataNormal(res) {
		t.Fatal("field 5 is not in the set; its reorder must fail with order kept")
	}
}

// A body difference read through a schema is graded as a JSON one: a changed
// value is not a broken schema.
func TestMatch_ProtoscopeDifferenceGradedThroughTheDecoder(t *testing.T) {
	decode := func(e, a string) (string, string, bool) {
		return `{"status":"Pending"}`, `{"status":"Shipped"}`, true
	}
	_, withDecoder := Match(grpcTestCase("3: {\"Pending\"}", nil), grpcActual("3: {\"Shipped\"}"), map[string]map[string][]string{}, true, zap.NewNop(), false, WithAssessmentDecoder(decode))
	_, without := Match(grpcTestCase("3: {\"Pending\"}", nil), grpcActual("3: {\"Shipped\"}"), map[string]map[string][]string{}, true, zap.NewNop(), false)
	// Both grade a changed value; only the decoded grading names the field.
	if a := withDecoder.FailureInfo.Assessment; a == nil || !slices.Equal(a.ValueChanges, []string{"status"}) {
		t.Fatalf("grading did not use the decoded bodies: %+v", a)
	}
	if a := without.FailureInfo.Assessment; a == nil || !slices.Equal(a.ValueChanges, []string{"3"}) {
		t.Fatalf("without a decoder the field is named by its number: %+v", a)
	}
	if decodedDataNormal(withDecoder) {
		t.Fatal("the decoder must not change the verdict")
	}
}

// A nested map path ("2.4") is sorted, while the same field number at the top
// level keeps its order.
func TestMatch_ProtoscopeUnorderedPathsAreNested(t *testing.T) {
	rec := "2: {\n  4: {\"a\"}\n  4: {\"b\"}\n}\n4: {\"x\"}\n4: {\"y\"}"
	nestedSwapped := "2: {\n  4: {\"b\"}\n  4: {\"a\"}\n}\n4: {\"x\"}\n4: {\"y\"}"
	topSwapped := "2: {\n  4: {\"a\"}\n  4: {\"b\"}\n}\n4: {\"y\"}\n4: {\"x\"}"
	opt := WithUnorderedFields([]string{"2.4"})
	if _, res := Match(grpcTestCase(rec, nil), grpcActual(nestedSwapped), map[string]map[string][]string{}, false, zap.NewNop(), false, opt); !decodedDataNormal(res) {
		t.Fatal("map 2.4's entries reordered; it failed")
	}
	if _, res := Match(grpcTestCase(rec, nil), grpcActual(topSwapped), map[string]map[string][]string{}, false, zap.NewNop(), false, opt); decodedDataNormal(res) {
		t.Fatal("top-level field 4 is not the map 2.4; its reorder must fail with order kept")
	}
}

// With a decoder, a reorder alone keeps its own reason, not a value change.
func TestMatch_ProtoscopeReorderKeepsItsReasonWithADecoder(t *testing.T) {
	decode := func(e, a string) (string, string, bool) { return `{"v":["a","b"]}`, `{"v":["b","a"]}`, true }
	_, res := Match(grpcTestCase("3: {\"a\"}\n3: {\"b\"}", nil), grpcActual("3: {\"b\"}\n3: {\"a\"}"), map[string]map[string][]string{}, false, zap.NewNop(), false, WithAssessmentDecoder(decode))
	if a := res.FailureInfo.Assessment; a == nil || len(a.Reasons) == 0 || !strings.Contains(a.Reasons[0], "another order") {
		t.Fatalf("a reorder must say so; got %+v", res.FailureInfo.Assessment)
	}
}

// Order ignored, a repeated scalar (a packed record holds every element in
// one field) compares as its elements in any order, as a JSON array of
// scalars does, however protoscope wrote the record (hex, a message, a
// string, a float with its remark after the braces) and however the list was split
// (several records, elements one per line): the same elements pass, others
// fail, and each element is the value its field reads it as.
func TestMatch_PackedListIgnoringOrder(t *testing.T) {
	varints := models.GrpcFieldShape{Kind: models.GrpcFieldScalar, Repeated: true}
	bools := models.GrpcFieldShape{Kind: models.GrpcFieldScalar, Repeated: true, Bool: true}
	int32s := models.GrpcFieldShape{Kind: models.GrpcFieldScalar, Repeated: true, Varint32: true}
	fixed32s := models.GrpcFieldShape{Kind: models.GrpcFieldScalar, Repeated: true, Width: 4}
	// written is a message of field 3 holding each record's bytes, as
	// protoscope writes it.
	written := func(records ...[]byte) string {
		var b []byte
		b = protowire.AppendTag(b, 1, protowire.BytesType)
		b = protowire.AppendString(b, "o-1")
		for _, r := range records {
			b = protowire.AppendTag(b, 3, protowire.BytesType)
			b = protowire.AppendBytes(b, r)
		}
		return protoscope.Write(b, protoscope.WriterOptions{})
	}
	vs := func(v ...uint64) []byte {
		var b []byte
		for _, x := range v {
			b = protowire.AppendVarint(b, x)
		}
		return b
	}
	// Three fixed32s whose bytes read as a message of three fields, then
	// the same in another order (read as hex), and with one drifted.
	e1, e2, e3 := []byte{0x0d, 0, 0xc0, 0x3f}, []byte{0, 0x0d, 0x20, 0x40}, []byte{0, 0, 8, 1}
	cat := func(e ...[]byte) []byte { return slices.Concat(e...) }
	nested := func(list string) string { return "1: {\"o-1\"}\n4: {\n  3: {`" + list + "`}\n}" }
	// The records below are written as the case names them, or the case
	// tests something else.
	for form, text := range map[string]string{
		"a message":                  written(vs(8, 1)),
		"a string":                   written(vs(0x41, 0x42, 0x43)),
		"a float with its remark":    written(vs(9, 0, 0, 0, 0, 0, 0, 8184)),
		"fixed32s read as a message": written(cat(e1, e2, e3)),
	} {
		want := map[string]string{"a message": "3: {1: 1}", "a string": `3: {"ABC"}`, "a float with its remark": "i64", "fixed32s read as a message": "1: 4177920i32"}[form]
		if !strings.Contains(text, want) || form == "a float with its remark" && !strings.Contains(text, "}  ") {
			t.Fatalf("protoscope no longer writes %s as %q:\n%s", form, want, text)
		}
	}
	for _, tc := range []struct {
		name, rec, act string
		packed         map[string]models.GrpcFieldShape
		ignoreOrdering bool
		pass           bool
		noise          map[string][]string
	}{
		{"varints permuted", "3: {`010203`}", "3: {`030102`}", map[string]models.GrpcFieldShape{"3": varints}, true, false, nil},
		{"varints permuted, nested", nested("010203"), nested("030102"), map[string]models.GrpcFieldShape{"4.3": varints}, true, false, nil},
		{"varints of several bytes permuted", "3: {`ac0201`}", "3: {`01ac02`}", map[string]models.GrpcFieldShape{"3": varints}, true, false, nil},
		{"fixed32s permuted", "3: {`0100000002000000`}", "3: {`0200000001000000`}", map[string]models.GrpcFieldShape{"3": fixed32s}, true, false, nil},
		{"written as a message, then as hex", written(vs(8, 1)), written(vs(1, 8)), map[string]models.GrpcFieldShape{"3": varints}, true, false, nil},
		{"written as a string", written(vs(0x41, 0x42, 0x43)), written(vs(0x43, 0x41, 0x42)), map[string]models.GrpcFieldShape{"3": varints}, true, false, nil},
		{"varints written as a float with its remark after the braces", written(vs(9, 0, 0, 0, 0, 0, 0, 8184)), written(vs(0, 0, 0, 9, 0, 0, 0, 8184)), map[string]models.GrpcFieldShape{"3": varints}, true, false, nil},
		{"fixed32s written as a message", written(cat(e1, e2, e3)), written(cat(e3, e1, e2)), map[string]models.GrpcFieldShape{"3": fixed32s}, true, false, nil},
		{"split across records", written(vs(1, 2), vs(3)), written(vs(3, 1), vs(2)), map[string]models.GrpcFieldShape{"3": varints}, true, false, nil},
		{"one element per line", "1: {\"o-1\"}\n3: 1\n3: 2\n3: 3", "1: {\"o-1\"}\n3: {`0301`}\n3: 2", map[string]models.GrpcFieldShape{"3": varints}, true, false, nil},
		{"varints written in more bytes than they need, permuted", "3: {`810002`}", "3: {`028100`}", map[string]models.GrpcFieldShape{"3": varints}, true, false, nil},
		// Only order is ignored: an element's bytes compare as with order
		// kept.
		{"a bool written as 2", "3: {`0200`}", "3: {`0001`}", map[string]models.GrpcFieldShape{"3": bools}, true, false, nil},
		{"an int32 gaining high bits", "3: {`05`}", "3: {`8580808010`}", map[string]models.GrpcFieldShape{"3": int32s}, true, false, nil},
		{"a varint written in more bytes", "3: {`0102`}", "3: {`028100`}", map[string]models.GrpcFieldShape{"3": varints}, true, false, nil},
		{"varints drifted", "3: {`010203`}", "3: {`030104`}", map[string]models.GrpcFieldShape{"3": varints}, true, false, nil},
		{"other varints of the same bytes", "3: {`ac0201`}", "3: {`ac0102`}", map[string]models.GrpcFieldShape{"3": varints}, true, false, nil},
		{"a varint more", "3: {`0102`}", "3: {`010201`}", map[string]models.GrpcFieldShape{"3": varints}, true, false, nil},
		{"a varint more, in another record", written(vs(1, 2)), written(vs(2, 1), vs(1)), map[string]models.GrpcFieldShape{"3": varints}, true, false, nil},
		{"varints written as a float, drifted", written(vs(9, 0, 0, 0, 0, 0, 0, 8184)), written(vs(9, 0, 0, 0, 0, 0, 0, 8185)), map[string]models.GrpcFieldShape{"3": varints}, true, false, nil},
		{"fixed32s written as a message, drifted", written(cat(e1, e2, e3)), written(cat(e3, e1, []byte{0, 0x0d, 0x20, 0x41})), map[string]models.GrpcFieldShape{"3": fixed32s}, true, false, nil},
		{"order kept", "3: {`010203`}", "3: {`030102`}", map[string]models.GrpcFieldShape{"3": varints}, false, false, nil},
		{"no schema", "3: {`010203`}", "3: {`030102`}", nil, true, false, nil},
		{"another field", "3: {`010203`}", "3: {`030102`}", map[string]models.GrpcFieldShape{"5": varints}, true, false, nil},
		{"bytes that are no whole fixed32s", "3: {`010000000200`}", "3: {`020001000000`}", map[string]models.GrpcFieldShape{"3": fixed32s}, true, false, nil},
		{"a group", "3: !{1: 2}", "3: {`0802`}", map[string]models.GrpcFieldShape{"3": varints}, true, false, nil},
		{"a fixed32 on a varint field", "3: 5i32", "3: {`05000000`}", map[string]models.GrpcFieldShape{"3": varints}, true, false, nil},
		{"bytes protoscope could not read after an element's remark", "3: 1.5  # x\n`0000000000000440`", "3: 2.5\n3: 1.5", map[string]models.GrpcFieldShape{"3": {Kind: models.GrpcFieldScalar, Repeated: true, Width: 8}}, true, false, nil},
		{"bytes protoscope could not read after a record's remark", "3: {`0102`}  # 0x1i32\n`ffff`", "3: {`0201`}  # 0x1i32\n`eeee`", map[string]models.GrpcFieldShape{"3": varints}, true, false, nil},
		{"bytes protoscope could not read after a record", "3: {`0102`}\n`ffff`", "3: {`0201`}\n`eeee`", map[string]models.GrpcFieldShape{"3": varints}, true, false, nil},
		{"a varint cut across records", "3: {`81`}\n3: {`01`}", "3: {`8101`}", map[string]models.GrpcFieldShape{"3": varints}, true, false, nil},
		// A value its noise pattern allowed is unknown: no element of the
		// list (it read as 0), and its mark stays for the grading and the
		// learner.
		{"a value its pattern allowed against one it does not", "3: 7\n3: 0", "3: 0\n3: 0", map[string]models.GrpcFieldShape{"3": varints}, true, false, map[string][]string{"body.3": {"^7$"}}},
		{"values their pattern allowed, permuted", "3: 7\n3: 1", "3: 1\n3: 7", map[string]models.GrpcFieldShape{"3": varints}, true, true, map[string][]string{"body.3": {"^[17]$"}}},
		{"a record holding a value its pattern allowed", "3: {\n  1: 7\n  2: 1\n}", "3: {\n  1: 7\n  2: 2\n}", map[string]models.GrpcFieldShape{"3": varints}, true, false, map[string][]string{"body.3.1": {"^7$"}}},
	} {
		_, res := Match(grpcTestCase(tc.rec, tc.noise), grpcActual(tc.act), map[string]map[string][]string{}, tc.ignoreOrdering, zap.NewNop(), false, WithPackedFieldSet(tc.packed))
		if decodedDataNormal(res) != tc.pass {
			t.Errorf("%s: passed %v, want %v\n%s\n--\n%s", tc.name, decodedDataNormal(res), tc.pass, tc.rec, tc.act)
		}
		for _, b := range res.BodyResult {
			if b.Type == models.GrpcData && len(tc.noise) > 0 && !strings.Contains(b.Expected, noiseMark) {
				t.Errorf("%s: the noise mark is gone from the compared text:\n%s", tc.name, b.Expected)
			}
		}
	}
}

// A list of more elements than the budget, or lists whose elements would
// be more blocks than canonicalization takes, are left as written, on both
// sides when one side's are.
func TestCanonicalizeLeavesAListOverItsBoundsAsWritten(t *testing.T) {
	varints := models.GrpcFieldShape{Kind: models.GrpcFieldScalar, Repeated: true}
	ord := canonOrder{packed: map[string]models.GrpcFieldShape{"3": varints, "4": varints, "5": varints, "6": varints, "7": varints}}
	record := func(n, elements int) string { return strconv.Itoa(n) + ": {`" + strings.Repeat("01", elements) + "`}" }
	if over := record(3, maxPackedElements+1); !strings.Contains(canonicalizeWith(over, false, ord), over) {
		t.Errorf("a list of %d elements was split", maxPackedElements+1)
	}
	if under := record(3, maxPackedElements); strings.Contains(canonicalizeWith(under, false, ord), "`") {
		t.Errorf("a list of %d elements was left as written", maxPackedElements)
	}
	var lists []string
	for n := 3; n <= 7; n++ {
		lists = append(lists, record(n, maxPackedElements))
	}
	if got := canonicalizeWith(strings.Join(lists, "\n"), false, ord); strings.Count(got, "`") != 10 {
		t.Errorf("five lists of %d elements, %d blocks in all, were split", maxPackedElements, 5*maxPackedElements)
	}
	exp, act := record(3, maxPackedElements+1), record(3, maxPackedElements)
	if _, got := canonicalizePair(exp, act, false, ord); got != act {
		t.Errorf("a list the other side left as written was split on this one")
	}
	// Four lists fit in maxBlocks; with a fifth beside them, on the other
	// side, none does.
	four := strings.Join(lists[:4], "\n")
	if _, got := canonicalizePair(strings.Join(lists, "\n"), four, false, ord); strings.Count(got, "`") != 8 {
		t.Errorf("lists the other side left as written, past maxBlocks, were split on this one")
	}
	if got := canonicalizeWith("3: {`010203`}", false, ord); got != "3: 1\n3: 2\n3: 3" {
		t.Fatalf("a short list: %q", got)
	}
}

// A list under a repeated message is one path: each element of the parent
// that the other side's element left as written is left as written too.
func TestMatch_APackedListUnderARepeatedMessage(t *testing.T) {
	packed := WithPackedFieldSet(map[string]models.GrpcFieldShape{"4.3": {Kind: models.GrpcFieldScalar, Repeated: true}})
	noise := map[string][]string{"body.4.3": {"^7$"}}
	rec := "4: {\n  1: 1\n  3: {`010203`}\n}\n4: {\n  1: 2\n  3: 7\n  3: {`0102`}\n}"
	live := "4: {\n  1: 1\n  3: {`030102`}\n}\n4: {\n  1: 2\n  3: 7\n  3: {`0102`}\n}"
	if _, res := Match(grpcTestCase(rec, noise), grpcActual(live), map[string]map[string][]string{}, true, zap.NewNop(), false, packed); decodedDataNormal(res) {
		t.Error("a list permuted beside an element holding the same allowed value passed despite enforced ordering")
	}
	live = "4: {\n  1: 1\n  3: {`030102`}\n}\n4: {\n  1: 2\n  3: 8\n  3: {`0102`}\n}"
	_, res := Match(grpcTestCase(rec, noise), grpcActual(live), map[string]map[string][]string{}, true, zap.NewNop(), false, packed)
	for _, b := range res.BodyResult {
		if b.Type == models.GrpcData && (b.Normal || !strings.Contains(b.Actual, "{`030102`}")) {
			t.Errorf("one side's marked element did not leave the path as written on both:\n%s\n--\n%s", b.Expected, b.Actual)
		}
	}
}

// A packed list one side left as written (a noise mark in it) is left as
// written on the other side too.
func TestMatch_APackedListOneSideLeftAsWritten(t *testing.T) {
	packed := WithPackedFieldSet(map[string]models.GrpcFieldShape{"3": {Kind: models.GrpcFieldScalar, Repeated: true}})
	_, res := Match(grpcTestCase("1: {\"o-1\"}\n3: 7\n3: {`0102`}", map[string][]string{"body.3": {"^7$"}}), grpcActual("1: {\"o-1\"}\n3: 8\n3: {`0102`}"), map[string]map[string][]string{}, true, zap.NewNop(), false, packed)
	if decodedDataNormal(res) {
		t.Fatal("a value its pattern does not allow passed")
	}
	for _, b := range res.BodyResult {
		if b.Type == models.GrpcData && (!strings.Contains(b.Expected, "{`0102`}") || !strings.Contains(b.Actual, "{`0102`}")) {
			t.Fatalf("the list is not left as written on both sides:\n%s\n--\n%s", b.Expected, b.Actual)
		}
	}
	paths, skipped, _, _ := NoiseFieldPaths(*res, true)
	if len(paths) != 0 || slices.ContainsFunc(skipped, func(s matcher.NoiseSkip) bool { return s.Reason == matcher.NoiseSkipArrayLength }) {
		t.Fatalf("paths %v skipped %v: a changed value read as the list's length changing", paths, skipped)
	}
}
