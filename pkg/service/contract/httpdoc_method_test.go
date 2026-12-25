package contract

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// Regression tests for #5463: a recorded request whose method models.PathItem
// cannot hold (OPTIONS, HEAD, TRACE, or a non-HTTP/gRPC case with no HTTP
// method) must be skipped with a warning instead of aborting the whole
// `keploy contract generate` run with an empty document and a nil error.

func methodTestDoc(method, url, name string) models.HTTPDoc {
	doc := httpDocWith(method, "", `{"id":1}`)
	doc.Name = name
	doc.Spec.Request.URL = url
	return doc
}

type stubMethodTestDB struct {
	testCases []*models.TestCase
}

func (s stubMethodTestDB) GetAllTestSetIDs(context.Context) ([]string, error) {
	return []string{"test-set-0"}, nil
}

func (s stubMethodTestDB) GetTestCases(context.Context, string) ([]*models.TestCase, error) {
	return s.testCases, nil
}

func (s stubMethodTestDB) ChangePath(string) {}

type stubMethodMockDB struct {
	mocks []*models.HTTPDoc
}

func (s stubMethodMockDB) GetHTTPMocks(context.Context, string, string, string) ([]*models.HTTPDoc, error) {
	return s.mocks, nil
}

type recordedSchemaWrite struct {
	name     string
	isAppend bool
}

type recordingMethodOpenAPIDB struct {
	writes []recordedSchemaWrite
}

func (r *recordingMethodOpenAPIDB) GetTestCasesSchema(context.Context, string, string) ([]*models.OpenAPI, error) {
	return nil, nil
}

func (r *recordingMethodOpenAPIDB) GetMocksSchemas(context.Context, string, string, string) ([]*models.OpenAPI, error) {
	return nil, nil
}

func (r *recordingMethodOpenAPIDB) WriteSchema(_ context.Context, _ *zap.Logger, _, _, name string, _ models.OpenAPI, isAppend bool) error {
	r.writes = append(r.writes, recordedSchemaWrite{name: name, isAppend: isAppend})
	return nil
}

func (r *recordingMethodOpenAPIDB) ChangePath(string) {}

func TestHTTPDocToOpenAPI_UnsupportedMethod(t *testing.T) {
	svc := &contract{}
	for _, method := range []string{"OPTIONS", "HEAD", "TRACE", ""} {
		oapi, err := svc.HTTPDocToOpenAPI(zap.NewNop(), httpDocWith(method, "", `{"id":1}`))
		if !errors.Is(err, errUnsupportedMethod) {
			t.Fatalf("method %q: err = %v, want errUnsupportedMethod", method, err)
		}
		if oapi.OpenAPI != "" || len(oapi.Paths) != 0 {
			t.Fatalf("method %q: got non-empty document %+v, want empty", method, oapi)
		}
	}

	// A supported method is unaffected by the sentinel (including lowercase,
	// which is normalized before comparison).
	for _, method := range []string{"GET", "get"} {
		if _, err := svc.HTTPDocToOpenAPI(zap.NewNop(), httpDocWith(method, "", `{"id":1}`)); err != nil {
			t.Fatalf("%s: unexpected error %v", method, err)
		}
	}
}

// Regression test for the reviewer's second point on #5560: an unsupported
// method with a non-JSON response body (e.g. an OPTIONS "Allow" response)
// must be rejected by the method check before any body parsing, not fail with
// a JSON decoding error and abort the run.
func TestHTTPDocToOpenAPI_UnsupportedMethodNonJSONBody(t *testing.T) {
	doc := httpDocWith("OPTIONS", "", "Allow: GET, POST")
	oapi, err := (&contract{}).HTTPDocToOpenAPI(zap.NewNop(), doc)
	if !errors.Is(err, errUnsupportedMethod) {
		t.Fatalf("err = %v, want errUnsupportedMethod (method check must run before body parsing)", err)
	}
	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		t.Fatalf("err = %v, got a JSON parsing error instead of errUnsupportedMethod", err)
	}
	if oapi.OpenAPI != "" || len(oapi.Paths) != 0 {
		t.Fatalf("got non-empty document %+v, want empty", oapi)
	}
}

func TestGenerateTestsSchemas_SkipsUnsupportedMethod(t *testing.T) {
	rec := &recordingMethodOpenAPIDB{}
	svc := &contract{
		logger: zap.NewNop(),
		testDB: stubMethodTestDB{testCases: []*models.TestCase{
			{
				Name:    "test-1",
				Version: models.Version("api.keploy.io/v1beta1"),
				HTTPReq: models.HTTPReq{Method: models.Method("OPTIONS"), URL: "http://example.com/users"},
				HTTPResp: models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       `{"id":1}`,
				},
			},
			{
				Name:    "test-2",
				Version: models.Version("api.keploy.io/v1beta1"),
				HTTPReq: models.HTTPReq{Method: models.Method("GET"), URL: "http://example.com/users"},
				HTTPResp: models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       `{"id":1}`,
				},
			},
		}},
		openAPIDB: rec,
		config:    &config.Config{Path: "keploy"},
	}

	if err := svc.GenerateTestsSchemas(context.Background(), nil); err != nil {
		t.Fatalf("GenerateTestsSchemas failed: %v", err)
	}
	if len(rec.writes) != 1 || rec.writes[0].name != "test-2" {
		t.Fatalf("writes = %+v, want exactly the GET test case (test-2)", rec.writes)
	}
}

func TestGenerateMocksSchemas_SkipsUnsupportedMethod(t *testing.T) {
	rec := &recordingMethodOpenAPIDB{}
	unsupported := methodTestDoc("OPTIONS", "http://example.com/users", "mock-options")
	firstValid := methodTestDoc("GET", "http://example.com/users", "mock-users")
	secondValid := methodTestDoc("GET", "http://example.com/items", "mock-items")
	svc := &contract{
		logger:    zap.NewNop(),
		testDB:    stubMethodTestDB{},
		mockDB:    stubMethodMockDB{mocks: []*models.HTTPDoc{&unsupported, &firstValid, &secondValid}},
		openAPIDB: rec,
		config:    &config.Config{Path: "keploy"},
	}
	mappings := map[string][]string{
		"svc": {"http://example.com/users", "http://example.com/items"},
	}

	if err := svc.GenerateMocksSchemas(context.Background(), nil, mappings); err != nil {
		t.Fatalf("GenerateMocksSchemas failed: %v", err)
	}
	if len(rec.writes) != 2 {
		t.Fatalf("writes = %+v, want exactly the two GET mocks", rec.writes)
	}
	// The skipped OPTIONS mock must not consume the service's first write,
	// and the second valid mock of the same service must still append.
	if rec.writes[0].isAppend {
		t.Fatalf("first valid mock written with isAppend=true, want false: %+v", rec.writes[0])
	}
	if !rec.writes[1].isAppend {
		t.Fatalf("second valid mock written with isAppend=false, want true: %+v", rec.writes[1])
	}
}
