package grpc

import (
	"slices"
	"strings"
	"testing"

	"github.com/protocolbuffers/protoscope"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"google.golang.org/protobuf/encoding/protowire"
)

// createdBody is the protoscope keploy records for a response with no
// schema: a message, a status, and a nested message whose field 9 is an id
// the server mints on every call.
func createdBody(id string) string {
	var inner []byte
	inner = protowire.AppendTag(inner, 10, protowire.BytesType)
	inner = protowire.AppendString(inner, "2026-12-14T10:00:00Z")
	inner = protowire.AppendTag(inner, 9, protowire.BytesType)
	inner = protowire.AppendString(inner, id)
	var b []byte
	b = protowire.AppendTag(b, 1, protowire.BytesType)
	b = protowire.AppendString(b, "Created")
	b = protowire.AppendTag(b, 2, protowire.VarintType)
	b = protowire.AppendVarint(b, 1)
	b = protowire.AppendTag(b, 5, protowire.BytesType)
	b = protowire.AppendBytes(b, inner)
	return protoscope.Write(b, protoscope.WriterOptions{})
}

// Without a schema, a response whose only body difference is a fresh id in a
// nested string field is a changed value under an unchanged schema (MEDIUM),
// as a JSON one is, not a broken schema (HIGH): auto-replay learns no noise
// for a HIGH failure, so the case stayed failed for good. The verdict is
// unchanged: it still fails.
func TestMatch_NoSchemaValueChangeIsNotABrokenSchema(t *testing.T) {
	tc := grpcTestCase(createdBody("3f6c1d2e-8b4a-4c7e-9d15-a2b3c4d5e6f7"), nil)
	tc.GrpcResp.Trailers.OrdinaryHeaders["timer"] = "12"
	act := grpcActual(createdBody("b7e2f9a1-5c3d-4e8f-a6b0-1d2c3e4f5a6b"))
	act.Trailers.OrdinaryHeaders["timer"] = "15"

	pass, res := Match(tc, act, map[string]map[string][]string{}, true, zap.NewNop(), false)
	if pass {
		t.Fatal("the id changed; the test passed")
	}
	fi := res.FailureInfo
	if fi.Risk != models.Medium || !slices.Equal(fi.Category, []models.FailureCategory{models.HeaderChanged, models.SchemaUnchanged}) {
		t.Fatalf("graded %s %v, want MEDIUM [HEADER_CHANGED SCHEMA_UNCHANGED]", fi.Risk, fi.Category)
	}
	if a := fi.Assessment; a == nil || !slices.Equal(a.ValueChanges, []string{"5.9"}) || len(a.AddedFields)+len(a.RemovedFields)+len(a.TypeChanges) != 0 {
		t.Fatalf("assessment %+v, want only field 5.9's value changed", fi.Assessment)
	}

	// The field-number path the assessment names is body noise the matcher
	// honours with no schema: with it the body matches.
	tc.Noise = map[string][]string{"body.5.9": {}}
	if _, res := Match(tc, act, map[string]map[string][]string{}, true, zap.NewNop(), false); !decodedDataNormal(res) {
		t.Fatal("body.5.9 is noise and is the only body difference; the body still differs")
	}
}

// Each protoscope difference is graded by field number and wire type, as a
// JSON difference is graded by name and type.
func TestMatch_NoSchemaGradesByFieldNumberAndWireType(t *testing.T) {
	for _, r := range []struct {
		name          string
		recorded, got string
		risk          models.RiskLevel
		category      models.FailureCategory
		changed       []string // the assessment's value changes
	}{
		{"a varint value", "1: 7", "1: 9", models.Medium, models.SchemaUnchanged, []string{"1"}},
		{"a nested string value", "2: {1: {\"a\"}}", "2: {1: {\"b\"}}", models.Medium, models.SchemaUnchanged, []string{"2.1"}},
		{"bytes the recorder wrote as a string, now as hex", "3: {\"ab\"}", "3: {`ff00`}", models.Medium, models.SchemaUnchanged, []string{"3"}},
		{"an empty length-delimited field gains bytes", "3: {}", "3: {\"x\"}", models.Medium, models.SchemaUnchanged, []string{"3"}},
		{"a repeated element's value", "4: {\"a\"}\n4: {\"b\"}", "4: {\"a\"}\n4: {\"c\"}", models.Medium, models.SchemaUnchanged, []string{"4"}},
		{"a field added", "1: 7", "1: 7\n2: {\"new\"}", models.Low, models.SchemaAdded, nil},
		{"a field added and a value changed", "1: 7", "1: 8\n2: {\"new\"}", models.Medium, models.SchemaAdded, []string{"1"}},
		{"a field removed", "1: 7\n2: {\"old\"}", "1: 7", models.High, models.SchemaBroken, nil},
		{"a nested field removed", "2: {1: {\"a\"}\n3: 4}", "2: {1: {\"a\"}}", models.High, models.SchemaBroken, nil},
		{"a varint now a string", "1: 7", "1: {\"7\"}", models.High, models.SchemaBroken, nil},
		// A length-delimited field whose bytes are no valid message on one
		// side is a string or bytes field: its content changed.
		{"a nested message now a string", "2: {1: 5}", "2: {\"hi\"}", models.Medium, models.SchemaUnchanged, []string{"2"}},
		{"a fixed32 now a fixed64", "1: 7i32", "1: 7i64", models.High, models.SchemaBroken, nil},
		{"a double now a varint", "1: 1.5  # 0x3ff8000000000000i64", "1: 2", models.High, models.SchemaBroken, nil},
		{"a group now a message", "7: !{1: 5}", "7: {1: 5}", models.High, models.SchemaBroken, nil},
		{"a sub-message holding text now a string", "2: {1: {\"hello world\"}\n2: 5}", "2: {\"hello world\"}", models.Medium, models.SchemaUnchanged, []string{"2"}},
		// Both sides parse as messages: compared field by field.
		{"an empty field now a message", "2: {}", "2: {1: 5}", models.Low, models.SchemaAdded, nil},
		{"a sub-message gaining a field", "2: {1: 5}", "2: {1: 5\n3: 1}", models.Low, models.SchemaAdded, nil},
		{"bytes after a message", "1: {2: 3}", "1: {2: 4}\n`ffff`", models.High, models.SchemaBroken, nil},
		// A list that comes back shorter or longer is graded as a JSON array
		// of another length is: values changed, not a field removed or added.
		{"a repeated field shorter", "1: 7\n4: {\"a\"}\n4: {\"b\"}", "1: 7\n4: {\"a\"}", models.Medium, models.SchemaUnchanged, []string{"4"}},
		{"a repeated message longer", "4: {1: 1}", "4: {1: 1}\n4: {1: 2}", models.Medium, models.SchemaUnchanged, []string{"4"}},
		// Rule A: a list is compared element by element; an element of
		// another wire shape is a structural change, the list longer or not.
		{"a list element of another wire type", "4: {\"a\"}\n4: {\"b\"}", "4: {\"a\"}\n4: {\"b\"}\n4: 7", models.High, models.SchemaBroken, nil},
		{"a list element now a message", "4: {\"a\"}\n4: {\"b\"}", "4: {\"a\"}\n4: {1: 5}", models.Medium, models.SchemaUnchanged, []string{"4"}},
		// Inside a field present on both sides, a field removed is removed,
		// whatever pattern guards the outer field.
		{"a nested field removed", "5: {9: 1\n10: 2}", "5: {10: 2}", models.High, models.SchemaBroken, nil},
		{"a body that is no message", "`ff00ff`", "`ff00fe`", models.High, models.SchemaBroken, nil},
	} {
		t.Run(r.name, func(t *testing.T) {
			pass, res := Match(grpcTestCase(r.recorded, nil), grpcActual(r.got), map[string]map[string][]string{}, false, zap.NewNop(), false)
			if pass {
				t.Fatal("the body differs; the test passed")
			}
			fi := res.FailureInfo
			if fi.Risk != r.risk || !slices.Equal(fi.Category, []models.FailureCategory{r.category}) {
				t.Fatalf("graded %s %v, want %s [%s]", fi.Risk, fi.Category, r.risk, r.category)
			}
			if r.changed != nil && (fi.Assessment == nil || !slices.Equal(fi.Assessment.ValueChanges, r.changed)) {
				t.Fatalf("assessment %+v, want value changes %v", fi.Assessment, r.changed)
			}
		})
	}
}

// A string's bytes may also parse as fields: protoscope, which tries a
// message first, then writes it as one (a fresh id does, now and then). Such
// a field read as a message on one side and as a string (bytes that are no
// message) on the other is a changed string: a field whose bytes are no
// message on either side is a string or bytes field (rule B; see also "a
// nested message now a string" in
// TestMatch_NoSchemaGradesByFieldNumberAndWireType).
func TestMatch_NoSchemaStringReadAsAMessageIsAString(t *testing.T) {
	const readsAsFields = "00000000-0000-4000-8000-000000000001"
	rec, live := createdBody(readsAsFields), createdBody("b7e2f9a1-5c3d-4e8f-a6b0-1d2c3e4f5a6b")
	if strings.Contains(rec, readsAsFields) {
		t.Fatalf("the id no longer reads as fields, so this tests nothing:\n%s", rec)
	}
	for _, sides := range [][2]string{{rec, live}, {live, rec}} {
		_, res := Match(grpcTestCase(sides[0], nil), grpcActual(sides[1]), map[string]map[string][]string{}, true, zap.NewNop(), false)
		fi := res.FailureInfo
		if fi.Risk != models.Medium || fi.Assessment == nil || !slices.Equal(fi.Assessment.ValueChanges, []string{"5.9"}) {
			t.Fatalf("graded %s %v, assessment %+v; want MEDIUM, field 5.9's value changed", fi.Risk, fi.Category, fi.Assessment)
		}
	}
}

// A field-number noise entry with patterns excuses each side's value it
// matches, not the field's presence: when only one side's value matches, the
// other's is outside the user's patterns, a changed value, never a field
// added (LOW, which an additive auto-pass trusts) or removed; when the field
// is missing from one side, it was removed (or added), whatever the value
// on the other.
func TestMatch_NoSchemaValueOutsideAPatternIsAChangedValue(t *testing.T) {
	// A pattern on a field both sides hold guards its value, not the fields
	// inside it: one removed there is removed.
	_, res := Match(grpcTestCase("5: {9: 1\n10: 2}", map[string][]string{"body.5": {"^never$"}}), grpcActual("5: {10: 2}"),
		map[string]map[string][]string{}, false, zap.NewNop(), false)
	if fi := res.FailureInfo; fi.Risk != models.High || fi.Assessment == nil || !slices.Equal(fi.Assessment.RemovedFields, []string{"5.9"}) {
		t.Fatalf("a field removed inside a guarded one: graded %s %v, assessment %+v; want HIGH, 5.9 removed", fi.Risk, fi.Category, fi.Assessment)
	}

	for _, sides := range [][2]string{{"1: 7\n2: 3", "2: 3"}, {"2: 3", "1: 7\n2: 3"}} {
		pass, res := Match(grpcTestCase(sides[0], map[string][]string{"body.1": {"^7$"}}), grpcActual(sides[1]), map[string]map[string][]string{}, false, zap.NewNop(), false)
		if fi := res.FailureInfo; pass || fi.Assessment == nil || len(fi.Assessment.AddedFields)+len(fi.Assessment.RemovedFields) != 1 {
			t.Fatalf("%q -> %q: pass %v, graded %s %v, assessment %+v; want failed, field 1 removed or added", sides[0], sides[1], pass, fi.Risk, fi.Category, fi.Assessment)
		}
	}

	for _, sides := range [][2]string{{"1: 7\n2: 3", "1: 9\n2: 3"}, {"1: 9\n2: 3", "1: 7\n2: 3"}} {
		tc := grpcTestCase(sides[0], map[string][]string{"body.1": {"^7$"}})
		pass, res := Match(tc, grpcActual(sides[1]), map[string]map[string][]string{}, false, zap.NewNop(), false)
		fi := res.FailureInfo
		if pass || fi.Risk != models.Medium || !slices.Equal(fi.Category, []models.FailureCategory{models.SchemaUnchanged}) ||
			fi.Assessment == nil || !slices.Equal(fi.Assessment.ValueChanges, []string{"1"}) || len(fi.Assessment.AddedFields)+len(fi.Assessment.RemovedFields) != 0 {
			t.Fatalf("%q -> %q: pass %v, graded %s %v, assessment %+v; want a failed MEDIUM SCHEMA_UNCHANGED, field 1's value changed", sides[0], sides[1], pass, fi.Risk, fi.Category, fi.Assessment)
		}
	}
}

// Two ids that each parse as a message of other fields (their bytes read as
// fixed-width floats, whose protoscope carries a comment) are two strings: a
// changed value, whichever way the other side reads.
func TestMatch_NoSchemaStringsBothReadAsMessages(t *testing.T) {
	body := func(id string) string {
		var b []byte
		b = protowire.AppendTag(b, 1, protowire.BytesType)
		b = protowire.AppendString(b, id)
		return protoscope.Write(b, protoscope.WriterOptions{})
	}
	// The second recorded id nests a message (field 4, 34 bytes) that ends
	// in a float: its closing brace follows a comment once canonicalized.
	nested := "\"\"" + strings.Repeat("%0000", 5) + "!abcdefgh"
	for _, c := range [][2]string{
		{"%0000!abcdefgh", "%0000!abcdefgi"}, {"%0000!abcdefgh", "!zbcdefgh%1111"}, {"%0000!abcdefgh", "3f6c1d2e-8b4a-4c7e-9d15-a2b3c4d5e6f7"},
		{nested, "3f6c1d2e-8b4a-4c7e-9d15-a2b3c4d5e6f7"},
	} {
		rec, live := body(c[0]), c[1]
		if !strings.Contains(rec, "i64") {
			t.Fatalf("precondition: %q reads as a message of floats", rec)
		}
		_, res := Match(grpcTestCase(rec, nil), grpcActual(body(live)), map[string]map[string][]string{}, false, zap.NewNop(), false)
		if fi := res.FailureInfo; fi.Risk != models.Medium || fi.Assessment == nil || !slices.Equal(fi.Assessment.ValueChanges, []string{"1"}) {
			t.Fatalf("%q: graded %s %v, assessment %+v; want MEDIUM, field 1's value changed", live, fi.Risk, fi.Category, fi.Assessment)
		}
		if paths, skipped := ProtoscopeNoisePaths(res.BodyResult[2].Expected, res.BodyResult[2].Actual, false); !slices.Equal(paths, []string{"1"}) || len(skipped) != 0 {
			t.Fatalf("%q: noise paths %v skipped %v; want [1]", live, paths, skipped)
		}
	}
}

// A field empty on one side ("{}") and a string read as a message on the
// other is a changed string, not a message that gained fields.
func TestMatch_NoSchemaEmptyFieldNowAStringReadAsAMessage(t *testing.T) {
	var b []byte
	b = protowire.AppendTag(b, 5, protowire.BytesType)
	b = protowire.AppendString(b, "00000000-0000-4000-8000-000000000001")
	live := protoscope.Write(b, protoscope.WriterOptions{})
	_, res := Match(grpcTestCase("5: {}", nil), grpcActual(live), map[string]map[string][]string{}, false, zap.NewNop(), false)
	if fi := res.FailureInfo; fi.Risk != models.Medium || fi.Assessment == nil || !slices.Equal(fi.Assessment.ValueChanges, []string{"5"}) || len(fi.Assessment.AddedFields) != 0 {
		t.Fatalf("graded %s %v, assessment %+v; want MEDIUM, field 5's value changed", fi.Risk, fi.Category, fi.Assessment)
	}
}

// Every message of a stream whose difference stands is graded: a later
// message that broke the schema is not hidden behind a first message that
// only changed a value.
func TestMatch_NoSchemaStreamGradedByItsWorstMessage(t *testing.T) {
	msgs := func(bodies ...string) []models.GrpcLengthPrefixedMessage {
		out := make([]models.GrpcLengthPrefixedMessage, 0, len(bodies))
		for _, b := range bodies {
			out = append(out, models.GrpcLengthPrefixedMessage{DecodedData: b, MessageLength: uint32(len(b))})
		}
		return out
	}
	tc := grpcTestCase("", nil)
	tc.GrpcResp.SetMessages(msgs("1: 7", "1: 7\n2: {\"kept\"}"))
	act := grpcActual("")
	act.SetMessages(msgs("1: 8", "1: 7"))
	_, res := Match(tc, act, map[string]map[string][]string{}, false, zap.NewNop(), false)
	if fi := res.FailureInfo; fi.Risk != models.High || !slices.Equal(fi.Category, []models.FailureCategory{models.SchemaBroken}) {
		t.Fatalf("graded %s %v, want HIGH [SCHEMA_BROKEN]: the second message lost field 2", fi.Risk, fi.Category)
	}
	// Its assessment says so, and only so: one broken category, no reason
	// that reads as values only changing.
	if a := res.FailureInfo.Assessment; a == nil || a.Risk != models.High || !slices.Equal(a.Category, []models.FailureCategory{models.SchemaBroken}) ||
		!slices.Equal(a.Reasons, []string{"Removed fields: 2"}) || !slices.Equal(a.ValueChanges, []string{"1"}) {
		t.Fatalf("assessment %+v; want HIGH [SCHEMA_BROKEN] naming field 2 removed and field 1 changed, with no other reason", a)
	}

	// A message no field-by-field reading grades makes the stream's
	// assessment HIGH too, never one that reads better than the result.
	act.SetMessages(msgs("1: 8", "`ff00fe`"))
	tc.GrpcResp.SetMessages(msgs("1: 7", "`ff00ff`"))
	_, res = Match(tc, act, map[string]map[string][]string{}, false, zap.NewNop(), false)
	if a := res.FailureInfo.Assessment; res.FailureInfo.Risk != models.High || a == nil || a.Risk != models.High ||
		!slices.Contains(a.Category, models.SchemaBroken) || !slices.Contains(a.Reasons, "Message 2 could not be read field by field.") {
		t.Fatalf("graded %s, assessment %+v; want HIGH, the assessment HIGH SCHEMA_BROKEN saying message 2 was not read", res.FailureInfo.Risk, a)
	}
	tc.GrpcResp.SetMessages(msgs("1: 7", "1: 7\n2: {\"kept\"}"))

	// The assessment names every message's fields: one changed a value,
	// another added a field.
	act.SetMessages(msgs("1: 8", "1: 7\n2: {\"kept\"}\n3: 1"))
	_, res = Match(tc, act, map[string]map[string][]string{}, false, zap.NewNop(), false)
	if a := res.FailureInfo.Assessment; res.FailureInfo.Risk != models.Medium || a == nil || !slices.Equal(a.ValueChanges, []string{"1"}) || !slices.Equal(a.AddedFields, []string{"3"}) {
		t.Fatalf("graded %s, assessment %+v; want MEDIUM naming field 1 changed and field 3 added", res.FailureInfo.Risk, a)
	}
}

// With a schema too, every standing message is graded: the decoder reads
// each, and a later message that lost a field is a broken schema.
func TestMatch_DecodedStreamGradedByItsWorstMessage(t *testing.T) {
	decoded := map[string]string{
		"1: 7": `{"n":7}`, "1: 8": `{"n":8}`,
		"1: 7\n2: 3": `{"n":7,"m":3}`,
	}
	decode := func(e, a string) (string, string, bool) {
		de, ok1 := decoded[e]
		da, ok2 := decoded[a]
		return de, da, ok1 && ok2
	}
	msgs := func(bodies ...string) []models.GrpcLengthPrefixedMessage {
		out := make([]models.GrpcLengthPrefixedMessage, 0, len(bodies))
		for _, b := range bodies {
			out = append(out, models.GrpcLengthPrefixedMessage{DecodedData: b, MessageLength: uint32(len(b))})
		}
		return out
	}
	tc := grpcTestCase("", nil)
	tc.GrpcResp.SetMessages(msgs("1: 7", "1: 7\n2: 3"))
	act := grpcActual("")
	act.SetMessages(msgs("1: 8", "1: 7"))
	_, res := Match(tc, act, map[string]map[string][]string{}, false, zap.NewNop(), false, WithAssessmentDecoder(decode))
	if fi := res.FailureInfo; fi.Risk != models.High || fi.Assessment == nil || !slices.Equal(fi.Assessment.RemovedFields, []string{"m"}) {
		t.Fatalf("graded %s %v, assessment %+v; want HIGH naming the decoded field m removed", fi.Risk, fi.Category, fi.Assessment)
	}
}

// A sub-message all of whose bytes print (text fields 4 to 15, each 32 to
// 126 bytes long) stays a message: one that lost a field lost it.
func TestMatch_NoSchemaPrintableSubMessageStaysAMessage(t *testing.T) {
	const a, b, c = "3f6c1d2e-8b4a-4c7e-9d15-a2b3c4d5e6f7", "b7e2f9a1-5c3d-4e8f-a6b0-1d2c3e4f5a6b", "0d9e8f7a-6b5c-4d3e-9f2a-1b0c9d8e7f6a"
	rec := "3: {4: {\"" + a + "\"}\n5: {\"" + b + "\"}}"
	live := "3: {4: {\"" + c + "\"}}"
	_, res := Match(grpcTestCase(rec, nil), grpcActual(live), map[string]map[string][]string{}, false, zap.NewNop(), false)
	if fi := res.FailureInfo; fi.Risk != models.High || fi.Assessment == nil || !slices.Equal(fi.Assessment.RemovedFields, []string{"3.5"}) {
		t.Fatalf("graded %s %v, assessment %+v; want HIGH, 3.5 removed", fi.Risk, fi.Category, fi.Assessment)
	}
	if paths, skipped := ProtoscopeNoisePaths(res.BodyResult[2].Expected, res.BodyResult[2].Actual, false); slices.Contains(paths, "3") || len(skipped) == 0 {
		t.Fatalf("learned %v, refused %v; want 3.5 refused and 3 never learned", paths, skipped)
	}
}

// A stream's merged assessment names each category once, and drops a
// message's reason its field lists no longer bear out.
func TestMergeAssessmentsKeepsOneOfEach(t *testing.T) {
	merged := mergeAssessments([]*models.FailureAssessment{
		{Risk: models.High, Category: []models.FailureCategory{models.SchemaBroken}, RemovedFields: []string{"2"}, Reasons: []string{"Removed fields: 2"}},
		{Risk: models.High, Category: []models.FailureCategory{models.InternalFailure}},
		{Risk: models.High, Category: []models.FailureCategory{models.SchemaBroken}, RemovedFields: []string{"3"}},
		{Risk: models.Medium, Category: []models.FailureCategory{models.SchemaUnchanged}, Reasons: []string{"Schema and values are identical.", encodingOnlyReason}},
	})
	if !slices.Equal(merged.Category, []models.FailureCategory{models.SchemaBroken, models.InternalFailure}) {
		t.Fatalf("categories %v, want SCHEMA_BROKEN and INTERNAL_FAILURE once each", merged.Category)
	}
	if !slices.Equal(merged.Reasons, []string{"Removed fields: 2, 3", encodingOnlyReason}) {
		t.Fatalf("reasons %v", merged.Reasons)
	}
}

// A body holding a noise mark is graded by field number, not decoded: a
// schema would read the mark as the field's value (a 0, or a field of the
// wrong wire type), taking a value outside its pattern for a field removed,
// or added.
func TestMatch_MarkedBodyIsNotDecoded(t *testing.T) {
	decoded := 0
	decode := WithAssessmentDecoder(func(expected, actual string) (string, string, bool) {
		decoded++
		return `{"name":"x"}`, `{"count":70}`, true
	})
	noise := map[string][]string{"body.5": {"^id-"}}
	_, res := Match(grpcTestCase("5: {\"id-1\"}\n6: 3", noise), grpcActual("5: {\"xyz\"}\n6: 3"),
		map[string]map[string][]string{}, false, zap.NewNop(), false, decode)
	fi := res.FailureInfo
	if decoded != 0 || fi.Risk != models.Medium || fi.Assessment == nil || !slices.Equal(fi.Assessment.ValueChanges, []string{"5"}) ||
		len(fi.Assessment.AddedFields)+len(fi.Assessment.RemovedFields) != 0 {
		t.Fatalf("decoded %d times, graded %s %v, assessment %+v; want field 5's value changed, by number", decoded, fi.Risk, fi.Category, fi.Assessment)
	}
	// With no mark, the decoder grades as before.
	Match(grpcTestCase("5: {\"id-1\"}\n6: 3", nil), grpcActual("5: {\"xyz\"}\n6: 3"),
		map[string]map[string][]string{}, false, zap.NewNop(), false, decode)
	if decoded == 0 {
		t.Fatal("a body with no mark was not decoded")
	}
}

// A message on one side and a value its noise pattern allowed on the other
// is a changed value, whichever side holds the message.
func TestProtoscopeAssessment_MarkAgainstAMessage(t *testing.T) {
	msg, mark := "2: 1\n3: {\n  1: 5\n}", "2: 1\n3: "+noiseMark
	for _, sides := range [][2]string{{msg, mark}, {mark, msg}} {
		a, ok := protoscopeAssessment(sides[0], sides[1])
		if !ok || a.Risk != models.Medium || !slices.Equal(a.ValueChanges, []string{"3"}) || len(a.AddedFields)+len(a.RemovedFields) != 0 {
			t.Fatalf("%q -> %q: %v %+v; want MEDIUM, field 3's value changed", sides[0], sides[1], ok, a)
		}
	}
}

// A mark equals only a mark: a live 0 outside the pattern beside an added
// field is no additive change.
func TestAddedFieldsOnly_AValueOutsideItsPatternIsNotTheMark(t *testing.T) {
	tc := grpcTestCase("5: 3", map[string][]string{"body.5": {"^3$"}})
	act := grpcActual("5: 0\n9: 1")
	_, res := Match(tc, act, map[string]map[string][]string{}, false, zap.NewNop(), false)
	if _, ok := AddedFieldsOnly(tc, act, map[string]map[string][]string{}, res, false); ok {
		t.Fatal("a value outside its pattern, 0, beside an added field was passed as additive")
	}
	act = grpcActual("5: 3\n9: 1")
	_, res = Match(tc, act, map[string]map[string][]string{}, false, zap.NewNop(), false)
	if _, ok := AddedFieldsOnly(tc, act, map[string]map[string][]string{}, res, false); !ok {
		t.Fatal("a value its pattern allows beside an added field was not passed as additive")
	}
}

// A value a noise pattern allowed keeps its field's wire type: the field now
// of another wire type is a changed schema, not a changed value.
func TestMatch_GuardedFieldOfAnotherWireType(t *testing.T) {
	noise := map[string][]string{"body.3": {"^7$"}}
	_, res := Match(grpcTestCase("2: 1\n3: 7", noise), grpcActual("2: 1\n3: {\n  1: 5\n}"),
		map[string]map[string][]string{}, false, zap.NewNop(), false)
	if fi := res.FailureInfo; fi.Risk != models.High || fi.Assessment == nil || !slices.Equal(fi.Assessment.TypeChanges, []string{"3"}) {
		t.Fatalf("a guarded varint now a message: graded %s %v, assessment %+v; want HIGH, 3 a type change", fi.Risk, fi.Category, fi.Assessment)
	}
	_, res = Match(grpcTestCase("2: 1\n3: 7\n3: 7", noise), grpcActual("2: 1\n3: 7\n3: 7\n3: 5i64"),
		map[string]map[string][]string{}, false, zap.NewNop(), false)
	if fi := res.FailureInfo; fi.Risk != models.High || fi.Assessment == nil || !slices.Equal(fi.Assessment.TypeChanges, []string{"3"}) {
		t.Fatalf("a guarded list gaining an element of another wire type: graded %s %v, assessment %+v; want HIGH, 3 a type change", fi.Risk, fi.Category, fi.Assessment)
	}
	_, res = Match(grpcTestCase("2: 1\n3: {\"abc\"}", map[string][]string{"body.3": {".*"}}), grpcActual("2: 1\n3: 7"),
		map[string]map[string][]string{}, false, zap.NewNop(), false)
	if fi := res.FailureInfo; fi.Risk != models.High || fi.Assessment == nil || !slices.Equal(fi.Assessment.TypeChanges, []string{"3"}) {
		t.Fatalf("a guarded string now a varint: graded %s %v, assessment %+v; want HIGH, 3 a type change", fi.Risk, fi.Category, fi.Assessment)
	}
	_, res = Match(grpcTestCase("2: 1\n3: !{\n  1: 5\n}", map[string][]string{"body.3": {".*"}}), grpcActual("2: 1\n3: {\"abc\"}"),
		map[string]map[string][]string{}, false, zap.NewNop(), false)
	if fi := res.FailureInfo; fi.Risk != models.High || fi.Assessment == nil || !slices.Equal(fi.Assessment.TypeChanges, []string{"3"}) {
		t.Fatalf("a guarded group now a string: graded %s %v, assessment %+v; want HIGH, 3 a type change", fi.Risk, fi.Category, fi.Assessment)
	}
	// A message too deep to walk is still a length-delimited field.
	deep := "1: 5"
	for i := 0; i < maxCanonDepth+3; i++ {
		deep = "1: {\n" + deep + "\n}"
	}
	if pass, res := Match(grpcTestCase("2: 1\n3: {\n"+deep+"\n}", map[string][]string{"body.3": {".*"}}), grpcActual("2: 1\n3: {\"abc\"}"),
		map[string]map[string][]string{}, false, zap.NewNop(), false); !pass {
		t.Fatalf("a guarded message too deep to walk, now a string the pattern allows, failed: %+v", res.FailureInfo)
	}
	// Values a pattern allows, however protoscope wrote them (a double
	// written with its bits, or as inf64), pass.
	if pass, res := Match(grpcTestCase("2: 1\n3: 1.5  # 0x3ff8000000000000i64", map[string][]string{"body.3": {".*"}}), grpcActual("2: 1\n3: inf64"),
		map[string]map[string][]string{}, false, zap.NewNop(), false); !pass {
		t.Fatalf("two doubles a pattern allows failed: %+v", res.FailureInfo)
	}
	// The same wire type, a value outside the pattern: a changed value.
	_, res = Match(grpcTestCase("2: 1\n3: 7", noise), grpcActual("2: 1\n3: 9"),
		map[string]map[string][]string{}, false, zap.NewNop(), false)
	if fi := res.FailureInfo; fi.Risk != models.Medium || fi.Assessment == nil || !slices.Equal(fi.Assessment.ValueChanges, []string{"3"}) {
		t.Fatalf("a guarded varint outside its pattern: graded %s %v, assessment %+v; want MEDIUM, 3's value changed", fi.Risk, fi.Category, fi.Assessment)
	}
}

// A body too deep to walk has no field-by-field reading, however deep the
// limit falls: no message past it is read as bytes.
func TestProtoscopeAssessment_TooDeepHasNoReading(t *testing.T) {
	wrap := func(s string) string {
		for i := 0; i < maxCanonDepth+3; i++ {
			s = "1: {\n" + s + "\n}"
		}
		return s
	}
	exp, act := wrap("2: 5\n3: 1"), wrap("2: 6")
	if a, ok := protoscopeAssessment(exp, act); ok {
		t.Fatalf("a body too deep was graded: %+v", a)
	}
	if paths, skipped := ProtoscopeNoisePaths(exp, act, false); len(paths) != 0 || len(skipped) != 1 || skipped[0].Reason != "STRUCTURAL" {
		t.Fatalf("a body too deep: paths %v skipped %v; want refused, structural", paths, skipped)
	}
}

// Every scalar protoscope writes with no schema has its wire type.
func TestScalarKind(t *testing.T) {
	for _, r := range []struct{ rest, kind string }{
		{"7", kindVarint}, {"-7", kindVarint}, {"long-form:1 7", kindVarint},
		{"7i32", kindI32}, {"1.5i32", kindI32}, {"inf32", kindI32}, {"-inf32", kindI32},
		{"7i64", kindI64}, {"1.5  # 0x3ff8000000000000i64", kindI64}, {"0x7ff8000000000001i64", kindI64},
		{"inf64", kindI64}, {"-inf64", kindI64}, {"1.0e10", kindI64}, {"-0.0", kindI64},
		{"EGROUP", ""}, {"-", ""}, {"z", ""}, {"inf", ""}, {"nan", ""}, {"long-form:x 7", ""},
	} {
		kind, ok := scalarKind(r.rest)
		if kind != r.kind || ok != (r.kind != "") {
			t.Errorf("scalarKind(%q) = %q %v, want %q", r.rest, kind, ok, r.kind)
		}
	}
}

// sameLow32 compares only the low 32 bits a 32-bit field reads: a value
// that differs only above bit 31 reads as the same field value, and a
// negative value reads as its unsigned low-32 form.
func TestSameLow32(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"7", "7", true},
		{"1", "2", false},
		{"4294967297", "1", true},            // 2^32+1 and 1: same low 32 bits
		{"18446744073709551615", "-1", true}, // max uint64 and -1
		{"-1", "4294967295", true},           // sign-extended -1 reads as 0xFFFFFFFF
		{"long-form:2 5", "5", true},
		{"4294967296", "1", false},
		{"x", "1", false},
	}
	for _, c := range cases {
		if got := sameLow32(c.a, c.b); got != c.want {
			t.Errorf("sameLow32(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}
