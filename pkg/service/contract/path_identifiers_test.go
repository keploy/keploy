package contract

import (
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// Regression tests for #5464: path identifiers were taken from the whole URL
// string cut at every "/" and named by ranging over a map, so names changed
// between runs, a "/" in a query invented a path parameter, and a URL without
// a path produced an empty document.

func TestReplacePathIdentifiers_NamesFollowPathOrder(t *testing.T) {
	tests := []struct {
		name       string
		path       string
		identifier []string
		want       string
	}{
		{"same value twice", "/users/1/posts/1", []string{"1", "1"}, "/users/{param1}/posts/{param2}"},
		{"different values", "/users/1/posts/2", []string{"1", "2"}, "/users/{param1}/posts/{param2}"},
		{"repeated value around another", "/a/1/b/2/c/1", []string{"1", "2", "1"}, "/a/{param1}/b/{param2}/c/{param3}"},
		{"float segment", "/rates/1.5/history/2", []string{"1.5", "2"}, "/rates/{param1}/history/{param2}"},
		{"no identifiers", "/users/list", nil, "/users/list"},
		{"root", "/", nil, "/"},
		{"empty path is the root", "", nil, "/"},
		{"query is not part of the path", "/orders/12?next=/orders/12", []string{"12"}, "/orders/{param1}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			names := GenerateDummyNamesForIdentifiers(tt.identifier)
			// A map ranges in random order, so repeat to catch any dependence on it.
			for i := 0; i < 300; i++ {
				if got := ReplacePathIdentifiers(tt.path, names); got != tt.want {
					t.Fatalf("run %d: ReplacePathIdentifiers(%q) = %q, want %q", i, tt.path, got, tt.want)
				}
			}
		})
	}
}

func TestReplacePathIdentifiers_TenOrMoreNamesKeepNumericOrder(t *testing.T) {
	path := ""
	var ids []string
	want := ""
	for i := 1; i <= 12; i++ {
		path += "/x/7"
		ids = append(ids, "7")
		want += "/x/{param" + strconv.Itoa(i) + "}"
	}
	for i := 0; i < 50; i++ {
		if got := ReplacePathIdentifiers(path, GenerateDummyNamesForIdentifiers(ids)); got != want {
			t.Fatalf("run %d: got %q, want %q", i, got, want)
		}
	}
}

func TestExtractIdentifiers_ReadsOnlyThePath(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{"full URL", "http://example.com/users/1/posts/2", []string{"1", "2"}},
		{"bare path", "/users/1/posts/2", []string{"1", "2"}},
		{"slash in a query is not a path segment", "http://example.com/orders?next=/orders/12", nil},
		{"query after an identifier", "http://example.com/orders/7?next=/orders/12", []string{"7"}},
		{"numeric host and port are not identifiers", "http://127.0.0.1:8080/items/3", []string{"3"}},
		{"numeric host label", "http://12345/items/3", []string{"3"}},
		{"fragment", "http://example.com/items/3#/orders/12", []string{"3"}},
		{"no path", "http://example.com", nil},
		{"trailing slash", "http://example.com/items/3/", []string{"3"}},
		{"bare path with a query", "/items/3?x=/y/9", []string{"3"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ExtractIdentifiers(tt.in)
			if len(got) != len(tt.want) {
				t.Fatalf("ExtractIdentifiers(%q) = %v, want %v", tt.in, got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("ExtractIdentifiers(%q) = %v, want %v", tt.in, got, tt.want)
				}
			}
		})
	}
}

func TestExtractURLPath_MissingPathIsRoot(t *testing.T) {
	for _, in := range []string{"http://example.com", "https://example.com?x=1", "http://example.com:8080"} {
		path, host := ExtractURLPath(in)
		if path != "/" || host == "" {
			t.Errorf("ExtractURLPath(%q) = (%q, %q), want path %q and a host", in, path, host, "/")
		}
	}
}

func TestNaturalSortedKeys(t *testing.T) {
	got := sortedKeys(map[string]string{"param10": "", "param2": "", "param1": "", "a": "", "param01": ""})
	want := []string{"a", "param01", "param1", "param2", "param10"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func pathDoc(url string) models.HTTPDoc {
	return models.HTTPDoc{
		Version: "api.keploy.io/v1beta1",
		Kind:    "Http",
		Name:    "gen",
		Spec: models.HTTPSchema{
			Request: models.HTTPReq{Method: models.Method("GET"), URL: url},
			Response: models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       `{"ok":true}`,
			},
		},
	}
}

var templateParam = regexp.MustCompile(`\{([^}]+)\}`)

// The generated document must define exactly the parameters its path template
// names, validate as OpenAPI, and be identical on every run.
func TestHTTPDocToOpenAPI_PathParametersMatchThePath(t *testing.T) {
	tests := []struct {
		name       string
		url        string
		wantPath   string
		wantParams []string // path parameter names, in order
		wantQuery  []string
	}{
		{"same value twice", "http://example.com/users/1/posts/1", "/users/{param1}/posts/{param2}", []string{"param1", "param2"}, nil},
		{"slash in a query", "http://example.com/orders?next=/orders/12", "/orders", nil, []string{"next"}},
		{"identifier and a slash in a query", "http://example.com/orders/7?next=/orders/12", "/orders/{param1}", []string{"param1"}, []string{"next"}},
		{"no path", "http://example.com", "/", nil, nil},
		{"no path with a query", "http://example.com?page=2", "/", nil, []string{"page"}},
		{"eleven identifiers", "http://example.com/1/2/3/4/5/6/7/8/9/10/11", "/{param1}/{param2}/{param3}/{param4}/{param5}/{param6}/{param7}/{param8}/{param9}/{param10}/{param11}",
			[]string{"param1", "param2", "param3", "param4", "param5", "param6", "param7", "param8", "param9", "param10", "param11"}, nil},
	}
	svc := &contract{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var first string
			for i := 0; i < 100; i++ {
				doc, err := svc.HTTPDocToOpenAPI(zap.NewNop(), pathDoc(tt.url))
				if err != nil {
					t.Fatalf("run %d: HTTPDocToOpenAPI: %v", i, err)
				}
				if len(doc.Paths) != 1 {
					t.Fatalf("run %d: got %d paths, want 1: %v", i, len(doc.Paths), doc.Paths)
				}
				item, ok := doc.Paths[tt.wantPath]
				if !ok {
					t.Fatalf("run %d: path %q missing, have %v", i, tt.wantPath, doc.Paths)
				}
				if item.Get == nil {
					t.Fatalf("run %d: no GET operation for %q", i, tt.wantPath)
				}

				var pathNames, queryNames []string
				for _, p := range item.Get.Parameters {
					switch p.In {
					case "path":
						pathNames = append(pathNames, p.Name)
					case "query":
						queryNames = append(queryNames, p.Name)
					}
				}
				var inTemplate []string
				for _, m := range templateParam.FindAllStringSubmatch(tt.wantPath, -1) {
					inTemplate = append(inTemplate, m[1])
				}
				if !sameStrings(pathNames, inTemplate) || !sameStrings(pathNames, tt.wantParams) {
					t.Fatalf("run %d: path parameters %v, template names %v, want %v", i, pathNames, inTemplate, tt.wantParams)
				}
				if !sameStrings(queryNames, tt.wantQuery) {
					t.Fatalf("run %d: query parameters %v, want %v", i, queryNames, tt.wantQuery)
				}

				// The operation ID is random by design; everything else must repeat.
				item.Get.OperationID = ""
				raw, err := json.Marshal(doc)
				if err != nil {
					t.Fatalf("run %d: marshal: %v", i, err)
				}
				if i == 0 {
					first = string(raw)
					validateOpenAPI(t, raw)
				} else if string(raw) != first {
					t.Fatalf("run %d: output differs from run 0:\n%s\n%s", i, first, raw)
				}
			}
		})
	}
}

func validateOpenAPI(t *testing.T, raw []byte) {
	t.Helper()
	loader := openapi3.NewLoader()
	spec, err := loader.LoadFromData(raw)
	if err != nil {
		t.Fatalf("load generated document: %v\n%s", err, raw)
	}
	if err := spec.Validate(context.Background()); err != nil {
		t.Fatalf("generated document is not valid OpenAPI: %v\n%s", err, raw)
	}
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
