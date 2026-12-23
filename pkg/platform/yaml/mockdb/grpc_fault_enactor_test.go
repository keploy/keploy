package mockdb

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// The gRPC fault tests read faulted gRPC mocks as a build whose gRPC mock
// server enacts faults (integrations') reads them.
func init() { models.RegisterFaultEnactor(models.GRPC_EXPORT) }

// withoutGRPCEnactor is a build whose gRPC mock server enacts no faults
// (plain keploy's), for one test.
func withoutGRPCEnactor(t *testing.T) {
	t.Helper()
	models.UnregisterFaultEnactor(models.GRPC_EXPORT)
	t.Cleanup(func() { models.RegisterFaultEnactor(models.GRPC_EXPORT) })
}

// A build whose gRPC mock server enacts no faults never serves a faulted
// gRPC mock: written in any format, it is skipped when read, and said to be
// a fault mock this build cannot enact.
func TestAFaultedGRPCMockIsSkippedWithoutAnEnactor(t *testing.T) {
	for _, format := range []string{"yaml", "json", "gob"} {
		t.Run(format, func(t *testing.T) {
			t.Setenv("KEPLOY_MOCK_FORMAT", format)
			dir := t.TempDir()
			ys := New(zap.NewNop(), dir, "mocks")
			f := models.Fault{Kind: models.FaultReset}
			if err := ys.InsertMock(context.Background(), grpcFaultMock("m", &f), pruneSet); err != nil {
				t.Fatal(err)
			}
			if err := ys.Close(); err != nil {
				t.Fatal(err)
			}
			withoutGRPCEnactor(t)
			set, err := NewWithFormat(zap.NewNop(), dir, "mocks", formatOf(format)).GetTestSetMocks(context.Background(), pruneSet, models.BaseTime, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC), nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if n := len(set.AllPerTest) + len(set.AllSession); n != 0 {
				t.Fatalf("served %d mocks; want the faulted gRPC mock skipped", n)
			}
			if len(set.Skipped) != 1 {
				t.Fatalf("skipped %+v; want the faulted gRPC mock named as skipped", set.Skipped)
			}
		})
	}
}
