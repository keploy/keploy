package validate

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.keploy.io/server/v3/pkg/platform/yaml/testdb"
)

func httpTestCase(name string) *models.TestCase {
	return &models.TestCase{
		Version: models.GetVersion(), Kind: models.HTTP, Name: name,
		Noise:    map[string][]string{},
		HTTPReq:  models.HTTPReq{Method: "GET", URL: "http://localhost:8080/x"},
		HTTPResp: models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
	}
}

func httpMock(name string) *models.Mock {
	return &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Kind:    models.HTTP,
		Name:    name,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: "GET", URL: "http://localhost:8080/x", ProtoMajor: 1, ProtoMinor: 1,
				Header: map[string]string{"Accept": "application/json"},
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, StatusMessage: "OK", Body: `{"ok":true}`},
		},
	}
}

// writeValidSet records one test case and one mock into root/<set>
// using the same writers record uses, so fixtures match the on-disk
// formats byte-for-byte in structure.
func writeValidSet(t *testing.T, root, set string) {
	t.Helper()
	ctx := context.Background()
	ts := testdb.New(zap.NewNop(), root)
	require.NoError(t, ts.InsertTestCase(ctx, httpTestCase("test-1"), set, false))

	ms := mockdb.New(zap.NewNop(), root, "mocks")
	require.NoError(t, ms.InsertMock(ctx, httpMock("mock-0"), set))
	require.NoError(t, ms.Close())
}

func writeMappings(t *testing.T, root, set, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(root, set, "mappings.yaml"), []byte(content), 0o600))
}

func findingText(r Result) string {
	var b strings.Builder
	for _, f := range r.Findings {
		b.WriteString(f.Path + ": " + f.Message + "\n")
	}
	return b.String()
}

func TestValidateValidSet(t *testing.T) {
	root := t.TempDir()
	writeValidSet(t, root, "test-set-0")
	writeMappings(t, root, "test-set-0", `version: api.keploy.io/v1beta1
kind: TestMocksMapping
test_set_id: test-set-0
tests:
    - id: test-1
      mock_entries:
        - name: mock-0
          kind: Http
`)

	r := Validate(root)
	assert.False(t, r.Failed(), "findings:\n%s", findingText(r))
	assert.Equal(t, []string{"test-set-0"}, r.Sets)
	assert.Equal(t, 1, r.TestsChecked)
	assert.Equal(t, 1, r.MocksChecked)
	assert.Empty(t, r.Findings)
}

func TestValidateNoMappingsIsFine(t *testing.T) {
	root := t.TempDir()
	writeValidSet(t, root, "test-set-0")

	r := Validate(root)
	assert.False(t, r.Failed(), "findings:\n%s", findingText(r))
}

func TestValidateNoSets(t *testing.T) {
	r := Validate(t.TempDir())
	assert.True(t, r.Failed())
	assert.Contains(t, findingText(r), "no test-set-* folders found")
	// Sets must serialize as [] (Findings already does), never null:
	// jq/typed consumers iterate it.
	assert.NotNil(t, r.Sets)
	assert.Empty(t, r.Sets)
	data, err := json.Marshal(r)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"sets":[]`)
}

func TestValidateEmptyAndMalformedTestFiles(t *testing.T) {
	root := t.TempDir()
	writeValidSet(t, root, "test-set-0")
	testsDir := filepath.Join(root, "test-set-0", "tests")

	require.NoError(t, os.WriteFile(filepath.Join(testsDir, "test-1.yaml"), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(testsDir, "test-2.yaml"), []byte(":\n\t- ["), 0o600))

	r := Validate(root)
	assert.True(t, r.Failed())
	text := findingText(r)
	assert.Contains(t, text, "test case file is empty")
	assert.Contains(t, text, "malformed test case")
}

func TestValidateDuplicateTestFormats(t *testing.T) {
	root := t.TempDir()
	writeValidSet(t, root, "test-set-0")
	testsDir := filepath.Join(root, "test-set-0", "tests")
	data, err := os.ReadFile(filepath.Join(testsDir, "test-1.yaml"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(testsDir, "test-1.json"), data, 0o600))

	r := Validate(root)
	assert.Contains(t, findingText(r), "exists in 2 formats")
}

func TestValidateMappingRefsAndDuplicates(t *testing.T) {
	root := t.TempDir()
	writeValidSet(t, root, "test-set-0")
	writeMappings(t, root, "test-set-0", `version: api.keploy.io/v1beta1
kind: TestMocksMapping
test_set_id: test-set-0
tests:
    - id: test-1
      mock_entries:
        - name: mock-0
          kind: Http
        - name: mock-9
          kind: Http
    - id: test-1
      mock_entries: []
`)

	r := Validate(root)
	assert.True(t, r.Failed())
	text := findingText(r)
	assert.Contains(t, text, `reference mock "mock-9"`)
	assert.Contains(t, text, `duplicate mapping entries for test "test-1"`)
}

// A mocks file that fails to decode must produce its own finding
// only — not a flood of false "not in the mock set" findings for
// mocks that exist on disk but were never decoded.
func TestValidateMalformedMocksDoesNotFloodMissingRefs(t *testing.T) {
	root := t.TempDir()
	writeValidSet(t, root, "test-set-0")
	require.NoError(t, os.WriteFile(filepath.Join(root, "test-set-0", "mocks.yaml"), []byte(":\n\t- ["), 0o600))
	writeMappings(t, root, "test-set-0", `version: api.keploy.io/v1beta1
kind: TestMocksMapping
test_set_id: test-set-0
tests:
    - id: test-1
      mock_entries:
        - name: mock-0
          kind: Http
`)

	r := Validate(root)
	text := findingText(r)
	assert.Contains(t, text, "malformed mocks")
	assert.NotContains(t, text, "not in the mock set")
}

// A file over the validation bound is skipped with a warning, not
// an error: it may be a perfectly healthy recording validate
// simply did not read.
func TestValidateOversizeTestFileWarnsAndSkips(t *testing.T) {
	root := t.TempDir()
	writeValidSet(t, root, "test-set-0")
	big := make([]byte, (64<<20)+1)
	require.NoError(t, os.WriteFile(filepath.Join(root, "test-set-0", "tests", "test-1.yaml"), big, 0o600))

	r := Validate(root)
	assert.False(t, r.Failed(), "oversize alone must not fail validation; findings:\n%s", findingText(r))
	found := false
	for _, f := range r.Findings {
		if f.Severity == SeverityWarn && strings.Contains(f.Message, "skipped, not validated") {
			found = true
		}
	}
	assert.True(t, found, "expected an oversize skip warning; findings:\n%s", findingText(r))
}

func TestValidateTruncatedGobMocks(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	ts := testdb.New(zap.NewNop(), root)
	require.NoError(t, ts.InsertTestCase(ctx, httpTestCase("test-1"), "test-set-0", false))

	ms := mockdb.New(zap.NewNop(), root, "mocks")
	ms.MockFormat = "gob"
	require.NoError(t, ms.InsertMock(ctx, httpMock("mock-0"), "test-set-0"))
	require.NoError(t, ms.InsertMock(ctx, httpMock("mock-1"), "test-set-0"))
	require.NoError(t, ms.Close())

	gobPath := filepath.Join(root, "test-set-0", "mocks.gob")
	data, err := os.ReadFile(gobPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(gobPath, data[:len(data)/2], 0o600))

	r := Validate(root)
	assert.True(t, r.Failed())
	assert.Contains(t, findingText(r), "truncated")
}
