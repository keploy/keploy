package replay

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.keploy.io/server/v3/pkg/models"
)

// TestBackdateIsFirstRecordedTestStart covers the cases the replay Backdate
// relies on: firstRecordedTestStart must read gRPC test cases by kind and take
// the earliest test, not testCases[0].
func TestBackdateIsFirstRecordedTestStart(t *testing.T) {
	httpTS := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	grpcTS := time.Date(2025, 6, 7, 8, 9, 10, 0, time.UTC)
	earlyGrpcTS := httpTS.Add(-time.Hour)

	httpAt := func(at time.Time) *models.TestCase {
		return &models.TestCase{Kind: models.HTTP, HTTPReq: models.HTTPReq{Timestamp: at}}
	}
	grpcAt := func(at time.Time) *models.TestCase {
		return &models.TestCase{Kind: models.GRPC_EXPORT, GrpcReq: models.GrpcReq{Timestamp: at}}
	}

	tests := []struct {
		name      string
		testCases []*models.TestCase
		want      time.Time
	}{
		{name: "empty", testCases: nil, want: time.Time{}},
		{name: "nil first test case", testCases: []*models.TestCase{nil}, want: time.Time{}},
		{name: "http first", testCases: []*models.TestCase{httpAt(httpTS)}, want: httpTS},
		{name: "grpc first", testCases: []*models.TestCase{grpcAt(grpcTS)}, want: grpcTS},
		{name: "both timestamps zero", testCases: []*models.TestCase{{Kind: models.HTTP}, {Kind: models.GRPC_EXPORT}}, want: time.Time{}},
		{name: "grpc earlier than http testCases[0]", testCases: []*models.TestCase{httpAt(httpTS), grpcAt(earlyGrpcTS)}, want: earlyGrpcTS},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := firstRecordedTestStart(tt.testCases)
			assert.Truef(t, tt.want.Equal(got), "got %v, want %v", got, tt.want)
		})
	}
}
