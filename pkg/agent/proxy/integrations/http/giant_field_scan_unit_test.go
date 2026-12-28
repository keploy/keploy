package http

import (
	"context"
	"fmt"
	"net/url"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func TestHTTPGiantMockFieldReader_OneParsePerRecordingFor50Fields(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC)
	body := `{"f0":"v0","f1":"v1","f2":"v2","f3":"v3","f4":"v4","f5":"v5","f6":"v6","f7":"v7","f8":"v8","f9":"v9","nested":{"org":"acme","tier":7}}`
	m := &models.Mock{
		Name: "m-1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method:    models.Method("POST"),
				URL:       "http://127.0.0.1:8097/api/v1/orders?region=us&env=prod",
				URLParams: map[string]string{"fallback": "fb1"},
				Body:      body,
			},
			ReqTimestampMock: t0,
		},
	}

	liveFields := map[string]string{
		"path.1":           "v1",
		"path.2":           "orders",
		"query.region":     "us",
		"query.env":        "prod",
		"query.fallback":   "fb1",
		"body.nested.org":  "acme",
		"body.nested.tier": "7",
	}
	for i := 0; i < 10; i++ {
		liveFields[fmt.Sprintf("body.f%d", i)] = fmt.Sprintf("v%d", i)
	}
	// Also query 40 missing body fields to verify 50+ lookups still parse JSON once.
	for i := 10; i < 50; i++ {
		liveFields[fmt.Sprintf("body.f%d", i)] = "absent"
	}

	u, _ := url.Parse("http://127.0.0.1:8097/api/v1/orders?region=us&env=prod")
	in := &req{method: "POST", url: u}
	lookup := newHTTPGiantMockFieldLookup(context.Background(), nil, in, destination{host: "127.0.0.1:8097"}, false, nil, liveFields)

	ResetHTTPGiantFieldJSONParsesForTest()
	for fk, want := range liveFields {
		got, ok := lookup.Value(m, fk)
		if want == "absent" {
			if ok {
				t.Fatalf("field %s: got (%q, true), want false", fk, got)
			}
			continue
		}
		if !ok || got != want {
			t.Fatalf("field %s: got (%q, %v), want (%q, true)", fk, got, ok, want)
		}
	}
	if parses := HTTPGiantFieldJSONParsesForTest(); parses != 1 {
		t.Fatalf("expected exactly 1 JSON parse across 50+ body fields, got %d", parses)
	}
}
