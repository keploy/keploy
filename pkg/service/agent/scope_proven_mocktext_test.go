package agent

import (
	"strings"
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

// An HTTP/2 mock shapes its URL the same way an HTTP/1 mock does, keeping
// authority and route shape while scrubbing query values under either kind.
func TestMockTextShapesHTTP2URL(t *testing.T) {
	for _, k := range []models.Kind{models.HTTP2, models.HTTP2Fault} {
		m := &models.Mock{
			Kind: k,
			Spec: models.MockSpec{
				HTTP2Req: &models.HTTP2Req{
					Method:    models.Method("GET"),
					Authority: "config.internal:8443",
					URL:       "/v1/buckets/app/values?watch=true&token=supersecret123",
				},
			},
		}
		got := mockText("mock-h2", m)
		want := "HTTP/2 GET config.internal:8443/v1/buckets/app/values?watch={}&token={} (mock-h2)"
		if got != want {
			t.Errorf("%s: got %q, want %q", k, got, want)
		}
		if strings.Contains(got, "supersecret123") {
			t.Errorf("%s: mockText leaked query value: %q", k, got)
		}
	}

	pathOnly := &models.Mock{
		Kind: models.HTTP2,
		Spec: models.MockSpec{
			HTTP2Req: &models.HTTP2Req{
				Method: models.Method("POST"),
				URL:    "/v1/items/507f1f77bcf86cd799439011?token=supersecret123",
			},
		},
	}
	if got, want := mockText("mock-h2-path", pathOnly), "HTTP/2 POST /v1/items/{}?token={} (mock-h2-path)"; got != want {
		t.Errorf("path only: got %q, want %q", got, want)
	}

	badURL := &models.Mock{
		Kind: models.HTTP2,
		Spec: models.MockSpec{
			HTTP2Req: &models.HTTP2Req{
				Method:    models.Method("GET"),
				Authority: "config.internal:8443",
				URL:       "/bad%zz?token=supersecret123",
			},
		},
	}
	if got := mockText("mock-h2-bad", badURL); got != "HTTP/2 GET {} (mock-h2-bad)" || strings.Contains(got, "supersecret123") {
		t.Errorf("invalid URL: got %q", got)
	}
}
