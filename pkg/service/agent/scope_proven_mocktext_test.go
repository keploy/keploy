package agent

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

// A gRPC mock is named by its method, as an HTTP one is by its route, under
// either of its kinds.
func TestMockTextNamesAGRPCMocksMethod(t *testing.T) {
	for _, k := range []models.Kind{models.GRPC_EXPORT, models.GRPCFault} {
		m := &models.Mock{Kind: k, Spec: models.MockSpec{GRPCReq: &models.GrpcReq{Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/p.S/M"}}}}}
		if got := mockText("mock-1", m); got != "gRPC /p.S/M (mock-1)" {
			t.Errorf("%s: %q", k, got)
		}
	}
	if got := mockText("mock-2", &models.Mock{Kind: models.GRPC_EXPORT, Spec: models.MockSpec{GRPCReq: &models.GrpcReq{}}}); got != "gRPC mock mock-2" {
		t.Errorf("no method: %q", got)
	}
}
