package protobuf

import (
	"bytes"
	"strconv"
	"strings"
	"testing"

	"github.com/protocolbuffers/protoscope"
	"go.keploy.io/server/v3/pkg/models"
)

// Under the switch the canonical form keeps a repeated field's order and
// orders fields by number; without it every sibling is sorted, as today.
func TestCanonicalizeKeepingRepeatedOrder(t *testing.T) {
	in := "2: 7\n1: {\"b\"}\n1: {\"a\"}"
	if got, want := CanonicalizeKeepingRepeatedOrder(in), "1: {\"b\"}\n1: {\"a\"}\n2: 7"; got != want {
		t.Fatalf("in order: %q, want %q", got, want)
	}
	if got := CanonicalizeTopLevelBlocks(in); !strings.HasPrefix(got, "1: {\"a\"}") {
		t.Fatalf("today's form must still sort every sibling: %q", got)
	}
}

// A list of more elements than the budget, or lists whose elements would
// be more blocks than canonicalization takes, are left as written, on both
// sides when one side's are.
func TestCanonicalizeLeavesAListOverItsBoundsAsWritten(t *testing.T) {
	varints := models.GrpcFieldShape{Kind: models.GrpcFieldScalar, Repeated: true}
	ord := Order{Packed: map[string]models.GrpcFieldShape{"3": varints, "4": varints, "5": varints, "6": varints, "7": varints}}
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
	if _, got := CanonicalizePair(exp, act, false, ord); got != act {
		t.Errorf("a list the other side left as written was split on this one")
	}
	// Four lists fit in maxBlocks; with a fifth beside them, on the other
	// side, none does.
	four := strings.Join(lists[:4], "\n")
	if _, got := CanonicalizePair(strings.Join(lists, "\n"), four, false, ord); strings.Count(got, "`") != 8 {
		t.Errorf("lists the other side left as written, past maxBlocks, were split on this one")
	}
	if got := canonicalizeWith("3: {`010203`}", false, ord); got != "3: 1\n3: 2\n3: 3" {
		t.Fatalf("a short list: %q", got)
	}
}

// Each element of a list written one per line reads back as its bytes.
func TestUnpackedElementsReadBackAsTheirBytes(t *testing.T) {
	for _, tc := range []struct {
		raw   []byte
		shape models.GrpcFieldShape
	}{
		{[]byte{0x01, 0xac, 0x02, 0x81, 0x00, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01}, models.GrpcFieldShape{Kind: models.GrpcFieldScalar, Repeated: true}},
		{[]byte{0x00, 0x00, 0xc0, 0x3f, 0x0d, 0x00, 0x00, 0x80}, models.GrpcFieldShape{Kind: models.GrpcFieldScalar, Repeated: true, Width: 4}},
		{[]byte{0, 0, 0, 0, 0, 0, 0xf8, 0x3f}, models.GrpcFieldShape{Kind: models.GrpcFieldScalar, Repeated: true, Width: 8}},
	} {
		var back []byte
		for _, e := range unpackedElements(tc.raw, tc.shape) {
			b, err := protoscope.NewScanner(e).Exec()
			if err != nil {
				t.Fatalf("%q: %v", e, err)
			}
			back = append(back, b...)
		}
		if !bytes.Equal(back, tc.raw) {
			t.Errorf("% x read back as % x (%q)", tc.raw, back, unpackedElements(tc.raw, tc.shape))
		}
	}
}
