package replay

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.keploy.io/server/v3/pkg/models"
)

func TestFirstTestCaseTimestamp(t *testing.T) {
	httpTS := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	grpcTS := time.Date(2025, 6, 7, 8, 9, 10, 0, time.UTC)

	tests := []struct {
		name      string
		testCases []*models.TestCase
		want      time.Time
	}{
		{name: "empty", testCases: nil, want: time.Time{}},
		{name: "nil first test case", testCases: []*models.TestCase{nil}, want: time.Time{}},
		{name: "http first", testCases: []*models.TestCase{{Kind: models.HTTP, HTTPReq: models.HTTPReq{Timestamp: httpTS}}}, want: httpTS},
		{name: "grpc first", testCases: []*models.TestCase{{Kind: models.GRPC_EXPORT, GrpcReq: models.GrpcReq{Timestamp: grpcTS}}}, want: grpcTS},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.True(t, tt.want.Equal(firstTestCaseTimestamp(tt.testCases)))
		})
	}
}
