package replay

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func TestFirstTestCaseTimestamp(t *testing.T) {
	httpTS := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	grpcTS := time.Date(2025, 6, 7, 8, 9, 10, 0, time.UTC)

	cases := []struct {
		name string
		tcs  []*models.TestCase
		want time.Time
	}{
		{"empty", nil, time.Time{}},
		{"nil first", []*models.TestCase{nil}, time.Time{}},
		{"http first", []*models.TestCase{{Kind: models.HTTP, HTTPReq: models.HTTPReq{Timestamp: httpTS}}}, httpTS},
		{"grpc first", []*models.TestCase{{Kind: models.GRPC_EXPORT, GrpcReq: models.GrpcReq{Timestamp: grpcTS}}}, grpcTS},
	}
	for _, c := range cases {
		if got := firstTestCaseTimestamp(c.tcs); !got.Equal(c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
