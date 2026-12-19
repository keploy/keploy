package grpc

import (
	"bytes"
	"testing"

	"github.com/protocolbuffers/protoscope"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func shapeCase(body string, trailers map[string]string) *models.TestCase {
	tc := metaCase(nil, trailers, nil)
	tc.GrpcResp.SetMessages([]models.GrpcLengthPrefixedMessage{{DecodedData: body}})
	return tc
}

func shapeActual(body string, trailers map[string]string) *models.GrpcResp {
	a := metaActual(nil, trailers)
	a.SetMessages([]models.GrpcLengthPrefixedMessage{{DecodedData: body}})
	return a
}

// An answer that differs from its recording only by fields it added is told
// apart from one that changed a value too, or dropped a field.
func TestAddedFieldsOnly(t *testing.T) {
	const rec = "1: {\"o-1\"}\n2: {\n  3: 5\n}\n4: {\"t\"}"
	run := func(body string, noise map[string][]string) ([]AddedField, bool) {
		tc := shapeCase(rec, nil)
		tc.Noise = noise
		act := shapeActual(body, nil)
		_, res := Match(tc, act, map[string]map[string][]string{}, false, zap.NewNop(), false)
		return AddedFieldsOnly(tc, act, map[string]map[string][]string{}, res, false)
	}
	added, ok := run("1: {\"o-1\"}\n2: {\n  3: 5\n  6: 1\n}\n4: {\"t\"}\n9: {\"new\"}", nil)
	if !ok || len(added) != 2 || added[0] != (AddedField{0, "2#0.6#0"}) || added[1] != (AddedField{0, "9#0"}) || added[1].String() != "message 0 field 9#0" {
		t.Fatalf("added = %v, %v; want the two added fields", added, ok)
	}
	if _, ok := run("1: {\"o-2\"}\n2: {\n  3: 5\n}\n4: {\"t\"}\n9: {\"new\"}", nil); ok {
		t.Fatal("an answer that changed a value and added a field was called additive")
	}
	if _, ok := run("1: {\"o-1\"}\n9: {\"new\"}", nil); ok {
		t.Fatal("an answer that dropped fields and added one was called additive")
	}
	if _, ok := run(rec, nil); ok {
		t.Fatal("an answer that added nothing was called additive")
	}
	// A field noise excuses may change beside the added one.
	if _, ok := run("1: {\"o-1\"}\n2: {\n  3: 5\n}\n4: {\"u\"}\n9: {\"new\"}", map[string][]string{"body.4": {}}); !ok {
		t.Fatal("an added field beside a noised field that changed was not additive")
	}
	// The status, the count and metadata must stand as recorded.
	tc := shapeCase(rec, nil)
	act := shapeActual(rec+"\n9: 1", map[string]string{"grpc-status": "13"})
	_, res := Match(tc, act, map[string]map[string][]string{}, false, zap.NewNop(), false)
	if _, ok := AddedFieldsOnly(tc, act, map[string]map[string][]string{}, res, false); ok {
		t.Fatal("an answer with another status was called additive")
	}
}

// A compression flag that changed is no added field.
func TestAddedFieldsOnly_ACompressionChangeIsNotAdditive(t *testing.T) {
	tc := shapeCase("1: 1", nil)
	act := shapeActual("1: 1\n2: 2", nil)
	res := &models.Result{StatusCode: models.IntResult{Normal: true}, BodyResult: []models.BodyResult{
		{Normal: false, Type: models.GrpcCompression, Expected: "0", Actual: "1"},
		{Normal: false, Type: models.GrpcData, Expected: "1: 1", Actual: "1: 1\n2: 2"},
	}}
	if _, ok := AddedFieldsOnly(tc, act, map[string]map[string][]string{}, res, false); ok {
		t.Fatal("an answer whose compression flag changed was called additive")
	}
	res.BodyResult[0].Normal = true
	if _, ok := AddedFieldsOnly(tc, act, map[string]map[string][]string{}, res, false); !ok {
		t.Fatal("control: the added field alone is additive")
	}
}

// A field the answer changed is never waved through beside one it added:
// bytes written as hex and a packed list are compared whole; a map's
// entries in any order, a list in order unless ordering is ignored.
func TestAddedFieldsOnly_ComparesEveryValue(t *testing.T) {
	added := func(rec, live string, ignoreOrdering bool, opts ...MatchOption) bool {
		tc := shapeCase(rec, nil)
		act := shapeActual(live, nil)
		_, res := Match(tc, act, map[string]map[string][]string{}, false, zap.NewNop(), false, opts...)
		_, ok := AddedFieldsOnly(tc, act, map[string]map[string][]string{}, res, ignoreOrdering, opts...)
		return ok
	}
	if added("1: {\"o-1\"}\n5: {`0102`}", "1: {\"o-1\"}\n5: {`0103`}\n9: 1", false) {
		t.Fatal("changed bytes beside an added field were passed")
	}
	if added("1: {\"o-1\"}\n5: {1 2}", "1: {\"o-1\"}\n5: {1 3}\n9: 1", false) {
		t.Fatal("a changed packed list beside an added field was passed")
	}
	if !added("1: {\"o-1\"}\n5: {`0102`}", "1: {\"o-1\"}\n5: {`0102`}\n9: 1", false) {
		t.Fatal("unchanged bytes beside an added field were not passed")
	}
	maps := WithUnorderedFieldSet(map[string]bool{"4": true})
	rec, live := "4: {1: {\"b\"} 2: 2}\n4: {1: {\"a\"} 2: 1}", "4: {1: {\"a\"} 2: 1}\n4: {1: {\"b\"} 2: 2}\n9: 1"
	if !added(rec, live, false, maps) {
		t.Fatal("a map's entries in another order beside an added field were not passed")
	}
	list := "3: 1\n3: 2"
	if added(list, "3: 2\n3: 1\n9: 1", false) {
		t.Fatal("a reordered list was passed though ordering counts")
	}
	if added(list, "3: 2\n3: 1\n9: 1", true) {
		t.Fatal("a reordered list was passed despite enforced ordering")
	}
}

// Order is always enforced, so a packed list in another order beside an added
// field is not additive, while the same elements in order (unpacked or packed)
// beside an added field are additive.
func TestAddedFieldsOnly_APackedListInAnotherOrder(t *testing.T) {
	packed := WithPackedFieldSet(map[string]models.GrpcFieldShape{"3": {Kind: models.GrpcFieldScalar, Repeated: true}})
	tc := shapeCase("1: {\"o-1\"}\n3: {`010203`}", nil)
	reordered := shapeActual("1: {\"o-1\"}\n3: {`030102`}\n9: {\"new\"}", nil)
	_, res := Match(tc, reordered, map[string]map[string][]string{}, true, zap.NewNop(), false, packed)
	if _, ok := AddedFieldsOnly(tc, reordered, map[string]map[string][]string{}, res, true, packed); ok {
		t.Fatal("a reordered packed list beside an added field was called additive despite enforced ordering")
	}
	sameOrder := shapeActual("1: {\"o-1\"}\n3: 1\n3: 2\n3: 3\n9: {\"new\"}", nil)
	_, res2 := Match(tc, sameOrder, map[string]map[string][]string{}, true, zap.NewNop(), false, packed)
	if added, ok := AddedFieldsOnly(tc, sameOrder, map[string]map[string][]string{}, res2, true, packed); !ok || len(added) != 1 || added[0] != (AddedField{0, "9#0"}) {
		t.Fatalf("same-order unpacked list beside added field: added = %v, %v; want field 9 alone", added, ok)
	}
	if _, ok := AddedFieldsOnly(tc, shapeActual("1: {\"o-1\"}\n3: {`030104`}\n9: {\"new\"}", nil), map[string]map[string][]string{}, res, true, packed); ok {
		t.Fatal("a list of other elements beside an added field was called additive")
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
