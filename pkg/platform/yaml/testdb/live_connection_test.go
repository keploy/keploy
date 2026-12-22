package testdb

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.uber.org/zap"
)

// The recorder's mark that a test needed a live connection someone else
// opened to the app (models.TestCase.LiveConnection) is a test-level block of
// the test case's file, in either format, read back whatever the proven
// switch: the labeller reads it from the test case the replay loads. A test
// case without it writes no such block. Mutation: leave it out of the encoder
// or the decoder of a format, or out of the JSON document codec, and a row
// fails.
func TestATestCasesLiveConnectionMarkSurvivesItsFile(t *testing.T) {
	use := &models.LiveConnectionUse{
		Kind:   models.LiveConnectionReverseHTTP2,
		Link:   models.LiveLinkContent,
		Path:   "GET /api/v1/items",
		Detail: "the question carried the test's method and path",
	}
	for _, format := range []yaml.Format{yaml.FormatYAML, yaml.FormatJSON} {
		for _, mark := range []*models.LiveConnectionUse{use, nil} {
			name := string(format) + "/marked"
			if mark == nil {
				name = string(format) + "/unmarked"
			}
			t.Run(name, func(t *testing.T) {
				dir := t.TempDir()
				ts := NewWithFormat(zap.NewNop(), dir, format)
				tc := &models.TestCase{
					Version: models.GetVersion(), Kind: models.HTTP, Name: "test-1",
					HTTPReq:        models.HTTPReq{Method: "GET", URL: "http://localhost:8080/items", Header: map[string]string{"Accept": "*/*"}},
					HTTPResp:       models.HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "application/json"}, Body: "{}"},
					LiveConnection: mark,
				}
				if err := ts.InsertTestCase(context.Background(), tc, "test-set-0", false); err != nil {
					t.Fatal(err)
				}
				files, err := filepath.Glob(filepath.Join(dir, "test-set-0", "tests", "*"))
				if err != nil || len(files) != 1 {
					t.Fatalf("test files %v (%v); want one", files, err)
				}
				data, err := os.ReadFile(files[0])
				if err != nil {
					t.Fatal(err)
				}
				if got := strings.Contains(string(data), "live_connection"); got != (mark != nil) {
					t.Fatalf("the file holds a live_connection block: %v; want %v:\n%s", got, mark != nil, data)
				}
				got, err := ts.GetTestCases(context.Background(), "test-set-0")
				if err != nil || len(got) != 1 {
					t.Fatalf("read back %d test cases (%v); want one", len(got), err)
				}
				if !reflect.DeepEqual(got[0].LiveConnection, mark) {
					t.Fatalf("LiveConnection read back %+v; want %+v", got[0].LiveConnection, mark)
				}
			})
		}
	}
}

// The JSON document codec carries the mark both ways: a writer outside the
// store that encodes a YAML document to JSON (yaml.MarshalDocIndent) and a
// reader that parses a JSON document (yaml.UnmarshalDoc).
func TestTheDocumentCodecCarriesTheLiveConnectionMark(t *testing.T) {
	tc := models.TestCase{
		Version: models.GetVersion(), Kind: models.HTTP, Name: "test-1",
		HTTPReq:        models.HTTPReq{Method: "GET", URL: "http://localhost:8080/items"},
		HTTPResp:       models.HTTPResp{StatusCode: 200, Body: "{}"},
		LiveConnection: &models.LiveConnectionUse{Kind: models.LiveConnectionOpaque, Link: models.LiveLinkTime},
	}
	doc, err := EncodeTestcase(tc, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	data, err := yaml.MarshalDocIndent(yaml.FormatJSON, doc)
	if err != nil {
		t.Fatal(err)
	}
	back, err := yaml.UnmarshalDoc(yaml.FormatJSON, data)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(back, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.LiveConnection, tc.LiveConnection) {
		t.Fatalf("through the JSON document codec LiveConnection is %+v; want %+v", got.LiveConnection, tc.LiveConnection)
	}
}
