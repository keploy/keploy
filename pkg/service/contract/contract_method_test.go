package contract

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// methodTestDB is a TestDB that serves the test cases given for each set.
type methodTestDB struct {
	sets  []string
	cases map[string][]*models.TestCase
}

func (d methodTestDB) GetAllTestSetIDs(context.Context) ([]string, error) { return d.sets, nil }

func (d methodTestDB) GetTestCases(_ context.Context, testSetID string) ([]*models.TestCase, error) {
	return d.cases[testSetID], nil
}

func (methodTestDB) ChangePath(string) {}

// methodMockDB is a MockDB that serves the mocks given for each set.
type methodMockDB struct {
	mocks map[string][]*models.HTTPDoc
}

func (d methodMockDB) GetHTTPMocks(_ context.Context, testSetID, _, _ string) ([]*models.HTTPDoc, error) {
	return d.mocks[testSetID], nil
}

// methodOpenAPIDB records the schemas the generators write, and whether each
// was appended, instead of writing them.
type methodOpenAPIDB struct {
	written []string
	appends []bool
}

func (*methodOpenAPIDB) GetTestCasesSchema(context.Context, string, string) ([]*models.OpenAPI, error) {
	return nil, nil
}

func (*methodOpenAPIDB) GetMocksSchemas(context.Context, string, string, string) ([]*models.OpenAPI, error) {
	return nil, nil
}

func (d *methodOpenAPIDB) WriteSchema(_ context.Context, _ *zap.Logger, _, outputPath, name string, _ models.OpenAPI, isAppend bool) error {
	d.written = append(d.written, filepath.Join(outputPath, name))
	d.appends = append(d.appends, isAppend)
	return nil
}

func (*methodOpenAPIDB) ChangePath(string) {}

// warns reports whether a warning was logged carrying every one of fields.
func warns(logs *observer.ObservedLogs, fields map[string]string) bool {
	for _, e := range logs.All() {
		if e.Level < zapcore.WarnLevel {
			continue
		}
		ctx := e.ContextMap()
		named := true
		for k, want := range fields {
			if got, _ := ctx[k].(string); got != want {
				named = false
				break
			}
		}
		if named {
			return true
		}
	}
	return false
}

// A method models.PathItem cannot hold (it has get, post, put, patch and
// delete) is an error the generators can recognise and skip, not a nil error
// with an empty document: that empty document used to fail the whole run with
// "value of openapi must be a non-empty string".
func TestHTTPDocToOpenAPI_UnsupportedMethod(t *testing.T) {
	for _, c := range []struct {
		name   string
		method string
	}{
		{"OPTIONS", "OPTIONS"},
		{"HEAD", "HEAD"},
		{"TRACE", "TRACE"},
		{"a gRPC call, whose method is empty", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			svc := &contract{}
			oapi, err := svc.HTTPDocToOpenAPI(zap.NewNop(), httpDocWith(c.method, "", `{"ok":true}`))
			if !errors.Is(err, errUnsupportedMethod) {
				t.Fatalf("HTTPDocToOpenAPI(%q) error = %v, want errUnsupportedMethod", c.method, err)
			}
			if len(oapi.Paths) != 0 {
				t.Fatalf("HTTPDocToOpenAPI(%q) returned %d paths, want an empty document", c.method, len(oapi.Paths))
			}
			if c.method != "" && !strings.Contains(err.Error(), c.method) {
				t.Fatalf("HTTPDocToOpenAPI(%q) error %q does not name the method", c.method, err)
			}
		})
	}
}

// A test set holding an OPTIONS request beside a GET one generates the GET's
// schema, skips the OPTIONS with a warning that names it, and is not an error.
func TestGenerateTestsSchemas_SkipsUnsupportedMethod(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	db := methodTestDB{
		sets: []string{"test-set-0"},
		cases: map[string][]*models.TestCase{
			"test-set-0": {
				{
					Version:  models.GetVersion(),
					Kind:     models.HTTP,
					Name:     "preflight",
					HTTPReq:  models.HTTPReq{Method: "OPTIONS", URL: "http://example.com/users"},
					HTTPResp: models.HTTPResp{StatusCode: 204},
				},
				{
					Version:  models.GetVersion(),
					Kind:     models.HTTP,
					Name:     "list-users",
					HTTPReq:  models.HTTPReq{Method: "GET", URL: "http://example.com/users"},
					HTTPResp: models.HTTPResp{StatusCode: 200, Body: `{"id":1}`},
				},
			},
		},
	}
	openapiDB := &methodOpenAPIDB{}
	s := &contract{logger: zap.New(core), testDB: db, openAPIDB: openapiDB, config: &config.Config{Path: t.TempDir()}}

	if err := s.GenerateTestsSchemas(context.Background(), nil); err != nil {
		t.Fatalf("GenerateTestsSchemas: %v, want the OPTIONS request skipped", err)
	}
	if len(openapiDB.written) != 1 || filepath.Base(openapiDB.written[0]) != "list-users" {
		t.Fatalf("GenerateTestsSchemas wrote %v, want only list-users", openapiDB.written)
	}
	if !warns(logs, map[string]string{"testSetID": "test-set-0", "testCase": "preflight", "method": "OPTIONS", "url": "http://example.com/users"}) {
		t.Fatalf("no warning named the skipped OPTIONS request; logged:\n%v", logs.All())
	}
}

// A mock set holding an OPTIONS mock beside a GET one generates the GET's
// schema, skips the OPTIONS with a warning that names it, and is not an
// error. The skipped mock is not counted as written, so the next one is not
// appended to a file that does not exist.
func TestGenerateMocksSchemas_SkipsUnsupportedMethod(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	preflight := httpDocWith("OPTIONS", "", "")
	preflight.Name = "preflight"
	listUsers := httpDocWith("GET", "", `{"id":1}`)
	listUsers.Name = "list-users"
	mappings := map[string][]string{"svc": {"http://example.com/users"}}
	openapiDB := &methodOpenAPIDB{}
	s := &contract{
		logger:    zap.New(core),
		testDB:    methodTestDB{sets: []string{"test-set-0"}},
		mockDB:    methodMockDB{mocks: map[string][]*models.HTTPDoc{"test-set-0": {&preflight, &listUsers}}},
		openAPIDB: openapiDB,
		config:    &config.Config{Path: t.TempDir(), Contract: config.Contract{Mappings: config.Mappings{ServicesMapping: mappings}}},
	}

	if err := s.GenerateMocksSchemas(context.Background(), nil, mappings); err != nil {
		t.Fatalf("GenerateMocksSchemas: %v, want the OPTIONS mock skipped", err)
	}
	if len(openapiDB.written) != 1 || filepath.Base(openapiDB.written[0]) != "mocks" {
		t.Fatalf("GenerateMocksSchemas wrote %v, want only the GET mock", openapiDB.written)
	}
	if len(openapiDB.appends) != 1 || openapiDB.appends[0] {
		t.Fatalf("GenerateMocksSchemas appends = %v, want the GET mock written fresh", openapiDB.appends)
	}
	if !warns(logs, map[string]string{"testSetID": "test-set-0", "mock": "preflight", "method": "OPTIONS", "url": "http://example.com/users"}) {
		t.Fatalf("no warning named the skipped OPTIONS mock; logged:\n%v", logs.All())
	}
}
