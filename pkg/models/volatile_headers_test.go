package models

import "testing"

// A per-request timing an Envoy (Istio) sidecar adds to every answer it
// proxies is volatile, as Rails's x-runtime is: a recording made through the
// sidecar holds one value, every replay another. So are the per-call binary
// trailers an OpenCensus-instrumented gRPC server sends (its timing, its
// trace context).
func TestIsVolatileResponseHeaderNamesEnvoysUpstreamTime(t *testing.T) {
	for _, name := range []string{"x-envoy-upstream-service-time", "X-Envoy-Upstream-Service-Time", "x-runtime", "grpc-server-stats-bin", "grpc-trace-bin"} {
		if !IsVolatileResponseHeader(name) {
			t.Fatalf("%s is not volatile", name)
		}
	}
	if IsVolatileResponseHeader("x-envoy-decorator-operation") {
		t.Fatal("an Envoy header that names the route, not a per-request value, is volatile")
	}
}
