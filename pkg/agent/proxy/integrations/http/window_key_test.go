package http

import (
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

func TestHTTPWindowKey_ConsistentAcrossAllIndexesAndPinsUnsafeMocks(t *testing.T) {
	m1 := &models.Mock{
		Version: models.V1Beta1,
		Kind:    models.HTTP,
		Name:    "http-1",
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc.local/api/users/123", Body: `{"a":1}`},
			HTTPResp: &models.HTTPResp{StatusCode: 200},
		},
	}
	m2 := &models.Mock{
		Version: models.V1Beta1,
		Kind:    models.HTTP,
		Name:    "http-2",
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc.local/api/users/999", Body: `{"a":2}`},
			HTTPResp: &models.HTTPResp{StatusCode: 200},
		},
	}

	g1, ok1 := integrations.WindowGroupKey(m1)
	g2, ok2 := integrations.WindowGroupKey(m2)
	if !ok1 || !ok2 || g1 == "" || g1 != g2 {
		t.Fatalf("expected matching HTTP id-masked groups, got (%q,%v) vs (%q,%v)", g1, ok1, g2, ok2)
	}

	// pathIndex keys (both exact p-key and id-masked i-key) must resolve to g1.
	for _, k := range pathIndex.Keys(m1) {
		kind, gotG, ok := integrations.WindowGroupForLookup(pathIndex, k)
		if !ok || kind != models.HTTP || gotG != g1 {
			t.Fatalf("pathIndex key %q -> (%q,%q,%v), want (Http,%q,true)", k, kind, gotG, ok, g1)
		}
	}

	// requestIndex key must resolve to g1.
	for _, k := range requestIndex.Keys(m1) {
		kind, gotG, ok := integrations.WindowGroupForLookup(requestIndex, k)
		if !ok || kind != models.HTTP || gotG != g1 {
			t.Fatalf("requestIndex key %q -> (%q,%q,%v), want (Http,%q,true)", k, kind, gotG, ok, g1)
		}
	}

	// strictKeyIndexOf (without URL noise) s/u/b keys must resolve to g1.
	strictIx := strictKeyIndexOf(strictNoise{})
	for _, k := range strictIx.Keys(m1) {
		if k[0] == 'm' {
			continue // method-only wildcard key intentionally does not map to a single path group
		}
		kind, gotG, ok := integrations.WindowGroupForLookup(strictIx, k)
		if !ok || kind != models.HTTP || gotG != g1 {
			t.Fatalf("strictIndex key %q -> (%q,%q,%v), want (Http,%q,true)", k, kind, gotG, ok, g1)
		}
	}

	// Open-at-stop and variable-carrying mocks must stay pinned (ok=false).
	openMock := m1.DeepCopy()
	openMock.Spec.Fault = &models.Fault{OpenAtStop: true}
	if _, ok := integrations.WindowGroupKey(openMock); ok {
		t.Fatalf("open-at-stop HTTP mock must stay pinned")
	}

	varMock := m1.DeepCopy()
	varMock.Spec.Variables = models.MockVariables{"req.header.auth": {}}
	if _, ok := integrations.WindowGroupKey(varMock); ok {
		t.Fatalf("variable-carrying HTTP mock must stay pinned")
	}
}
