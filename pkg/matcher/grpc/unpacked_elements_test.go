package grpc

import (
	"bytes"
	"testing"

	"github.com/protocolbuffers/protoscope"
	"go.keploy.io/server/v3/pkg/models"
)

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
