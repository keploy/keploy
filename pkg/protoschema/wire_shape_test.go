package protoschema

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

const shapeProto = `syntax = "proto3";
package shape;
service S { rpc Get(M) returns (M); }
message Sub { int32 z = 1; string w = 2; }
message M {
  string name = 1;
  int32 count = 2;
  repeated int32 ids = 3;
  Sub sub = 4;
  repeated Sub subs = 5;
  oneof v { int32 a = 6; string b = 7; }
  optional int32 c = 8;
}
`

func shapeSchema(t *testing.T) *Schema {
	t.Helper()
	c, err := Compile(context.Background(), map[string][]byte{"shape.proto": []byte(shapeProto)})
	if err != nil {
		t.Fatal(err)
	}
	s, err := Load(c.DescriptorSet)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// edit is the recording decoded, change applied to its JSON, encoded back.
func edit(t *testing.T, s *Schema, recorded string, change func(map[string]any)) string {
	t.Helper()
	_, md, err := s.MessageTypes("/shape.S/Get")
	if err != nil {
		t.Fatal(err)
	}
	shown, err := s.DecodeProtoscope(md, recorded)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(shown.JSON, &obj); err != nil {
		t.Fatal(err)
	}
	change(obj)
	b, _ := json.Marshal(obj)
	out, err := s.EncodeProtoscope(md, b, recorded)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func lines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// An edit by field name changes what it edits and nothing else: a field the
// recording wrote at zero stays written, a repeated number stays unpacked or
// packed as recorded, at every level. A value the edit changes to zero is
// dropped, as proto3 writes it.
func TestEncodeProtoscopeKeepsTheRecordingsWireShape(t *testing.T) {
	s := shapeSchema(t)
	const rec = "1: {\"pen\"}\n2: 0\n3: 1\n3: 2\n4: {\n  1: 0\n  2: {\"a\"}\n}\n5: {\n  1: 0\n}\n"
	out := edit(t, s, rec, func(o map[string]any) { o["name"] = "ink" })
	want := []string{`1: {"ink"}`, "2: 0", "3: 1", "3: 2", "4: {", "1: 0", `2: {"a"}`, "}", "5: {1: 0}"}
	if got := lines(out); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("edited:\n%s\nwant the recording's shape with the name edited:\n%s", out, strings.Join(want, "\n"))
	}

	packed := edit(t, s, "3: {1 2}\n", func(o map[string]any) { o["ids"] = []any{1, 2, 3} })
	if got := lines(packed); len(got) != 1 || !strings.HasPrefix(got[0], "3: {") {
		t.Fatalf("a packed list edited: %q; want it packed", packed)
	}
	unpacked := edit(t, s, "3: 1\n3: 2\n", func(o map[string]any) { o["ids"] = []any{1, 2, 3} })
	if got := lines(unpacked); strings.Join(got, "|") != "3: 1|3: 2|3: 3" {
		t.Fatalf("an unpacked list edited: %q; want it unpacked", unpacked)
	}

	zeroed := edit(t, s, "2: 5\n", func(o map[string]any) { o["count"] = 0 })
	if strings.Contains(zeroed, "2:") {
		t.Fatalf("a count edited to zero: %q; proto3 writes none", zeroed)
	}
}

// An edit that chooses another member of a oneof, clears a field with
// presence, or removes a list element is kept: no zero the recording wrote
// comes back to undo it.
func TestEncodeProtoscopeKeepsAnEditOfPresence(t *testing.T) {
	s := shapeSchema(t)
	oneof := edit(t, s, "7: {\"\"}\n", func(o map[string]any) { delete(o, "b"); o["a"] = 5 })
	if got := lines(oneof); strings.Join(got, "|") != "6: 5" {
		t.Fatalf("another oneof member chosen: %q; want only it", oneof)
	}
	cleared := edit(t, s, "8: 0\n", func(o map[string]any) { delete(o, "c") })
	if strings.Contains(cleared, "8:") {
		t.Fatalf("an optional field cleared: %q; want it gone", cleared)
	}
	kept := edit(t, s, "8: 0\n1: {\"x\"}\n", func(o map[string]any) { o["name"] = "y" })
	if !strings.Contains(kept, "8: 0") {
		t.Fatalf("an optional field set to zero, kept: %q; want it written", kept)
	}
	// Element 0 (with an explicit zero) removed: element 1 is not given it.
	removed := edit(t, s, "5: {1: 0}\n5: {2: {\"w\"}}\n", func(o map[string]any) { o["subs"] = o["subs"].([]any)[1:] })
	if got := lines(removed); strings.Join(got, "|") != `5: {2: {"w"}}` {
		t.Fatalf("a list element removed: %q", removed)
	}
}
