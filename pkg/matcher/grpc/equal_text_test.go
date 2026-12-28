package grpc

import (
	"math/rand"
	"strings"
	"testing"
	"unsafe"

	"github.com/protocolbuffers/protoscope"
	"go.keploy.io/server/v3/pkg/matcher/protobuf"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// CanonicalizeSame must be CanonicalizePair's output for two equal texts,
// for every order and schema option CanonicalizePair reads, so a passing
// message's row is what it always was.
func TestCanonicalizeSameIsCanonicalizePair(t *testing.T) {
	bodies := []string{
		"",
		"1: 2",
		"2: {\n  1: 7\n  3: {`0102`}\n}\n1: \"x\"\n2: {\n  1: 6\n}",
		"1: {`01020304`}\n1: 5\n2: {\n  3: {`0a0b`}\n}",
		"5: {\n  1: \"k2\"\n  2: 1\n}\n5: {\n  1: \"k1\"\n  2: 2\n}",
		protoscope.Write(append([]byte{0x0a, 0x10}, []byte("0123456789abcdef")...), protoscope.WriterOptions{}),
	}
	r := rand.New(rand.NewSource(1))
	raw := make([]byte, 3000)
	_, _ = r.Read(raw)
	bodies = append(bodies, protoscope.Write(append([]byte{0x0a, 0xb8, 0x17}, raw...), protoscope.WriterOptions{}))
	ords := []protobuf.Order{
		{},
		{Unordered: map[string]bool{"5": true}},
		{Packed: map[string]models.GrpcFieldShape{"1": {Kind: models.GrpcFieldScalar, Repeated: true}, "2.3": {Kind: models.GrpcFieldScalar, Repeated: true}}},
	}
	for bi, b := range bodies {
		for oi, ord := range ords {
			for _, keep := range []bool{false, true} {
				e, a := protobuf.CanonicalizePair(b, b, keep, ord)
				if e != a {
					t.Fatalf("body %d ord %d keep %v: CanonicalizePair of equal texts differs: %q vs %q", bi, oi, keep, e, a)
				}
				if got := protobuf.CanonicalizeSame(b, keep, ord); got != e {
					t.Fatalf("body %d ord %d keep %v: CanonicalizeSame = %q, CanonicalizePair = %q", bi, oi, keep, got, e)
				}
			}
		}
	}
}

// TestMatchEqualMessageHoldsOneCopy pins the retention of a passing
// message: its GrpcData row's two sides are one string, not two copies of
// the canonical text (a result lives in the report until its set ends).
func TestMatchEqualMessageHoldsOneCopy(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	raw := make([]byte, 1<<20)
	_, _ = r.Read(raw)
	text := protoscope.Write(append([]byte{0x0a, 0x80, 0x80, 0x40}, raw...), protoscope.WriterOptions{})
	tc := grpcTestCase(text, nil)
	// The answer's text is its own string, as SimulateGRPC writes it.
	actual := grpcActual(strings.Clone(text))
	ok, res := Match(tc, actual, map[string]map[string][]string{}, false, zap.NewNop(), false)
	if !ok {
		t.Fatalf("an equal answer failed: %+v", res.BodyResult)
	}
	for _, br := range res.BodyResult {
		if br.Type != models.GrpcData {
			continue
		}
		if !br.Normal || br.Expected != br.Actual {
			t.Fatalf("the equal message's row is not normal, or its sides differ")
		}
		if len(br.Expected) > 0 && unsafe.StringData(br.Expected) != unsafe.StringData(br.Actual) {
			t.Fatalf("the passing row holds two copies of its %d-byte canonical text; want one shared string", len(br.Expected))
		}
		return
	}
	t.Fatal("no GrpcData row")
}
