package protoschema

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"
)

func ordersMD(t *testing.T) protoreflect.MessageDescriptor {
	t.Helper()
	c, err := Compile(context.Background(), map[string][]byte{"o.proto": []byte(`syntax = "proto3";
package o;
import "google/protobuf/struct.proto";
import "google/protobuf/timestamp.proto";
service Orders { rpc Get(Q) returns (Order); }
message Q { string id = 1; }
message Line { string sku = 1; int32 qty = 3; }
message Order { string id = 1; repeated Line lines = 2; map<string, Line> by_sku = 4; google.protobuf.Struct meta = 5; google.protobuf.Timestamp updated_at = 6; }
`)})
	if err != nil {
		t.Fatal(err)
	}
	s, err := Load(c.DescriptorSet)
	if err != nil {
		t.Fatal(err)
	}
	_, md, err := s.MessageTypes("/o.Orders/Get")
	if err != nil {
		t.Fatal(err)
	}
	return md
}

// Each field-number path is named through the schema, every prefix of it: in
// nested messages, list elements and a Timestamp (keploy's matcher reads its
// seconds), a number the schema lacks by "#n"; not inside a map (even one
// keyed "value") or a Struct; a path that is not all numbers is skipped.
func TestFieldNamesOfNameEachNumberPath(t *testing.T) {
	md := ordersMD(t)
	got := FieldNamesOf(md, []string{"1", "2.1", "2.3", "4.2", "4.2.1", "5.1", "6.1", "9", "2.9", "status", "2.x", "0", ""})
	want := map[string]string{
		"id": "1", "lines": "2", "lines.sku": "2.1", "lines.qty": "2.3",
		"by_sku": "4", "meta": "5", "updated_at": "6", "updated_at.seconds": "6.1", "#9": "9", "lines.#9": "2.9",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("names %v\nwant %v", got, want)
	}
	// Past its 100th field a path is still read whole: not all numbers, not
	// a number path, as the matcher reads it.
	deep := strings.Repeat("6.", maxFieldNumberSegments)
	if got := FieldNamesOf(md, []string{deep + "1.x"}); got != nil {
		t.Fatalf("a deep path that is not all numbers: %v", got)
	}
	if got := FieldNamesOf(md, []string{deep + "1"}); got["updated_at"] != "6" {
		t.Fatalf("a deep number path: %v", got)
	}
	if got := FieldNamesOf(md, []string{"status"}); got != nil {
		t.Fatalf("no number path: %v", got)
	}
	if got := FieldNamesOf(nil, []string{"1"}); got != nil {
		t.Fatalf("no schema: %v", got)
	}
}

// What is stored is bounded by the paths: at most MaxFieldNumberPaths of them,
// each at most 100 fields deep, however deep the schema recurses.
func TestFieldNamesOfIsBounded(t *testing.T) {
	md := ordersMD(t)
	paths := make([]string, 0, MaxFieldNumberPaths+1)
	for i := 0; i < MaxFieldNumberPaths; i++ {
		paths = append(paths, "1")
	}
	paths = append(paths, "2.1") // the one past the bound
	if got := FieldNamesOf(md, paths); !reflect.DeepEqual(got, map[string]string{"id": "1"}) {
		t.Fatalf("paths past the bound read: %v", got)
	}

	c, err := Compile(context.Background(), map[string][]byte{"n.proto": []byte(`syntax = "proto3";
package n;
service S { rpc Walk(Node) returns (Node); }
message Node { Node next = 1; int32 v = 2; }
`)})
	if err != nil {
		t.Fatal(err)
	}
	s, err := Load(c.DescriptorSet)
	if err != nil {
		t.Fatal(err)
	}
	_, node, err := s.MessageTypes("/n.S/Walk")
	if err != nil {
		t.Fatal(err)
	}
	deep := strings.TrimSuffix(strings.Repeat("1.", 150), ".")
	got := FieldNamesOf(node, []string{deep})
	if len(got) != maxFieldNumberSegments {
		t.Fatalf("a %d-field path gave %d names, want %d", 150, len(got), maxFieldNumberSegments)
	}
	longest := strings.TrimSuffix(strings.Repeat("next.", maxFieldNumberSegments), ".")
	if got[longest] != strings.TrimSuffix(strings.Repeat("1.", maxFieldNumberSegments), ".") {
		t.Fatalf("the deepest name read %q", got[longest])
	}
}

// However the paths are written, what is stored stays within
// MaxFieldNamesBytes: a recursive message whose fields have long names, named
// along 1000 distinct paths 100 fields deep, would otherwise store hundreds
// of megabytes of prefixes.
func TestFieldNamesOfStaysWithinItsByteBudget(t *testing.T) {
	long := strings.Repeat("a", 60)
	c, err := Compile(context.Background(), map[string][]byte{"r.proto": []byte(`syntax = "proto3";
package r;
service S { rpc Get(Node) returns (Node); }
message Node { Node ` + long + `1 = 1; Node ` + long + `2 = 2; }
`)})
	if err != nil {
		t.Fatal(err)
	}
	s, err := Load(c.DescriptorSet)
	if err != nil {
		t.Fatal(err)
	}
	_, node, err := s.MessageTypes("/r.S/Get")
	if err != nil {
		t.Fatal(err)
	}
	paths := make([]string, 0, MaxFieldNumberPaths)
	for i := 0; i < MaxFieldNumberPaths; i++ {
		segs := make([]string, maxFieldNumberSegments)
		for j := range segs {
			// Path i's bits, so every path is distinct from its first fields.
			segs[j] = strconv.Itoa(1 + (i>>(j%10))&1)
		}
		paths = append(paths, strings.Join(segs, "."))
	}
	got := FieldNamesOf(node, paths)
	size := 0
	for name, number := range got {
		size += len(name) + len(number)
	}
	if size > MaxFieldNamesBytes || len(got) == 0 {
		t.Fatalf("%d names, %d bytes; want some, within %d", len(got), size, MaxFieldNamesBytes)
	}
}

// A number is read in any spelling the matcher reads ("06", "+6") and named
// by its one spelling, so the report names the key the matcher applied.
func TestFieldNamesOfReadsEverySpellingAsTheMatcherDoes(t *testing.T) {
	md := ordersMD(t)
	got := FieldNamesOf(md, []string{"06.01", "+6.+2"})
	want := map[string]string{"updated_at": "6", "updated_at.seconds": "6.1", "updated_at.nanos": "6.2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// The work is bounded as the result is: a field reached before is looked up,
// not named again, so the same deep path listed 1000 times, or 1000 paths
// sharing a 99-field prefix, cost about what naming it once does, and take
// none of the budget a path after them needs.
func TestFieldNamesOfNamesEachFieldOnce(t *testing.T) {
	c, err := Compile(context.Background(), map[string][]byte{"r.proto": []byte(`syntax = "proto3";
package r;
service S { rpc Get(Node) returns (Node); }
message Node { Node next = 1; Node other = 2; }
`)})
	if err != nil {
		t.Fatal(err)
	}
	s, err := Load(c.DescriptorSet)
	if err != nil {
		t.Fatal(err)
	}
	_, node, err := s.MessageTypes("/r.S/Get")
	if err != nil {
		t.Fatal(err)
	}
	deep := strings.TrimSuffix(strings.Repeat("1.", maxFieldNumberSegments), ".")
	same := make([]string, MaxFieldNumberPaths)
	shared := make([]string, MaxFieldNumberPaths)
	for i := range same {
		same[i] = deep
		shared[i] = deep[:len(deep)-1] + strconv.Itoa(1+i%2)
	}
	// A path after them is still named: those listed again took no budget.
	same[len(same)-1], shared[len(shared)-1] = "2", "2"
	for name, paths := range map[string][]string{"the same path": same, "a shared prefix": shared} {
		var names map[string]string
		allocs := testing.AllocsPerRun(3, func() { names = FieldNamesOf(node, paths) })
		// Naming each of the ~100 fields once, plus splitting each path.
		if len(names) < maxFieldNumberSegments || names["other"] != "2" || allocs > 4000 {
			t.Fatalf("%s: %d names, %.0f allocations", name, len(names), allocs)
		}
	}
}
