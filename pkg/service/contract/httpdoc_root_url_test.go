package contract

import (
	"testing"

	"go.uber.org/zap"
)

// Regression test for #5852: a recorded request to a root URL without a
// trailing slash (http://example.com or http://example.com?a=1) parses to an
// empty path. HTTPDocToOpenAPI used to treat that as an error but returned a
// stale nil error and an empty OpenAPI document, which then failed validation
// in GenerateMocksSchemas/GenerateTestsSchemas and aborted the whole run.
// OpenAPI represents the root resource as "/", matching http://example.com/.
func TestHTTPDocToOpenAPI_RootURLPath(t *testing.T) {
	tests := []struct {
		name     string
		url      string
		wantPath string
		wantQ    string
	}{
		{name: "root without slash", url: "http://example.com", wantPath: "/"},
		{name: "root with query", url: "http://example.com?a=1", wantPath: "/", wantQ: "a"},
		{name: "root with slash", url: "http://example.com/", wantPath: "/"},
		{name: "non-root path", url: "http://example.com/users", wantPath: "/users"},
	}

	svc := &contract{}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			doc := httpDocWith("GET", "", `{}`)
			doc.Spec.Request.URL = tc.url
			oapi, err := svc.HTTPDocToOpenAPI(zap.NewNop(), doc)
			if err != nil {
				t.Fatalf("HTTPDocToOpenAPI(%q) error = %v, want nil", tc.url, err)
			}
			if oapi.OpenAPI != "3.0.0" {
				t.Fatalf("OpenAPI version = %q, want %q", oapi.OpenAPI, "3.0.0")
			}
			item, ok := oapi.Paths[tc.wantPath]
			if !ok || item.Get == nil {
				t.Fatalf("paths = %v, want a GET operation at %q", oapi.Paths, tc.wantPath)
			}
			if tc.wantQ != "" {
				found := false
				for _, p := range item.Get.Parameters {
					if p.In == "query" && p.Name == tc.wantQ {
						found = true
					}
				}
				if !found {
					t.Fatalf("parameters = %v, want query parameter %q", item.Get.Parameters, tc.wantQ)
				}
			}
			if err := validateSchema(oapi); err != nil {
				t.Fatalf("validateSchema for %q: %v", tc.url, err)
			}
		})
	}
}
