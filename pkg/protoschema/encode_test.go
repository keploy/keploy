package protoschema

import (
	"errors"
	"strings"
	"testing"
)

// An order as recorded: a known field changed by an edit, one the schema
// does not define (#7, a field a newer build added) at the top and inside an
// item, kept as recorded.
const recordedOrder = `1: {"o-1"}
3: {"PENDING"}
4: {
  1: {"sku-1"}
  2: {
    1: 250
    2: {"USD"}
  }
  9: 3
}
7: 42`

// A message edited by its field names is written back as protoscope with the
// edit, and every field the schema does not define carried over at its place.
func TestEncodeProtoscopeWritesAnEditBack(t *testing.T) {
	s := compileOrders(t)
	_, md, err := s.MessageTypes("/demo.Orders/Read")
	if err != nil {
		t.Fatal(err)
	}
	shown, err := s.DecodeProtoscope(md, recordedOrder)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(shown.JSON), `"PENDING"`, `"SHIPPED"`, 1)
	if edited == string(shown.JSON) {
		t.Fatalf("setup: the decoded order holds no status: %s", shown.JSON)
	}
	out, err := s.EncodeProtoscope(md, []byte(edited), recordedOrder)
	if err != nil {
		t.Fatal(err)
	}
	back, err := s.DecodeProtoscope(md, out)
	if err != nil {
		t.Fatalf("the written body does not decode: %v\n%s", err, out)
	}
	if string(back.JSON) != edited {
		t.Fatalf("written back, the order reads\n%s\nwant\n%s", back.JSON, edited)
	}
	for _, want := range []string{`{"SHIPPED"}`, "7: 42", "9: 3", `{"sku-1"}`, "250"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the written body lacks %q:\n%s", want, out)
		}
	}
}

// A field the schema does not define cannot be edited by name: it is shown
// by a guess at its wire type.
func TestEncodeProtoscopeRefusesAnEditOfAnUnknownField(t *testing.T) {
	s := compileOrders(t)
	_, md, _ := s.MessageTypes("/demo.Orders/Read")
	shown, _ := s.DecodeProtoscope(md, recordedOrder)
	for name, edit := range map[string]func(string) string{
		"changed": func(j string) string { return strings.Replace(j, `"#7": 42`, `"#7": 43`, 1) },
		"removed": func(j string) string { return strings.Replace(j, `"#7": 42,`, "", 1) },
		"added":   func(j string) string { return strings.Replace(j, `"#7": 42`, `"#7": 42, "#8": 1`, 1) },
	} {
		t.Run(name, func(t *testing.T) {
			edited := edit(string(shown.JSON))
			if edited == string(shown.JSON) {
				t.Fatalf("setup: the edit changed nothing in %s", shown.JSON)
			}
			if _, err := s.EncodeProtoscope(md, []byte(edited), recordedOrder); !errors.Is(err, ErrUnknownFieldEdited) {
				t.Fatalf("err = %v, want ErrUnknownFieldEdited", err)
			}
		})
	}
}

// Removing the place that holds a field the schema does not define (an item
// of the order) removes the field with it: that is no edit of it.
func TestEncodeProtoscopeLetsAnEditRemoveWhatHoldsAnUnknownField(t *testing.T) {
	s := compileOrders(t)
	_, md, _ := s.MessageTypes("/demo.Orders/Read")
	out, err := s.EncodeProtoscope(md, []byte(`{"#7": 42, "id": "o-1", "status": "PENDING"}`), recordedOrder)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "sku-1") || strings.Contains(out, "9: 3") || !strings.Contains(out, "7: 42") {
		t.Fatalf("written:\n%s", out)
	}
}

// An edit that is not the message (a field it lacks, a value of another
// type) is refused, naming the message.
func TestEncodeProtoscopeRefusesAnotherMessage(t *testing.T) {
	s := compileOrders(t)
	_, md, _ := s.MessageTypes("/demo.Orders/Read")
	for _, bad := range []string{`{"id": "o-1", "nope": 1}`, `{"id": 5}`, `not json`} {
		if _, err := s.EncodeProtoscope(md, []byte(bad), `1: {"o-1"}`); err == nil {
			t.Fatalf("%s encoded", bad)
		}
	}
}

// A field the schema does not define inside a map value, or inside a message
// field, is carried over too.
func TestEncodeProtoscopeCarriesUnknownFieldsInMapsAndMessages(t *testing.T) {
	s := compileOrders(t)
	_, md, _ := s.MessageTypes("/demo.Orders/Read")
	const rec = `1: {"o-1"}
5: {
  1: {"sku-1"}
  2: {
    1: {"sku-1"}
    11: 5
  }
}
8: {
  1: 1700000000
  6: 9
}`
	shown, err := s.DecodeProtoscope(md, rec)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(shown.JSON), `"o-1"`, `"o-2"`, 1)
	out, err := s.EncodeProtoscope(md, []byte(edited), rec)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"11: 5", "6: 9", `{"o-2"}`} {
		if !strings.Contains(out, want) {
			t.Fatalf("the written body lacks %q:\n%s", want, out)
		}
	}
}
