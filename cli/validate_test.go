package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.keploy.io/server/v3/pkg/platform/yaml/testdb"
)

// writeRecordingForValidate records one test case and one mock under
// root/keploy/test-set-0 using the same writers keploy record uses.
func writeRecordingForValidate(t *testing.T, root string) {
	t.Helper()
	ctx := context.Background()
	keployDir := filepath.Join(root, "keploy")

	ts := testdb.New(zap.NewNop(), keployDir)
	require.NoError(t, ts.InsertTestCase(ctx, &models.TestCase{
		Version: models.GetVersion(), Kind: models.HTTP, Name: "test-1",
		Noise:    map[string][]string{},
		HTTPReq:  models.HTTPReq{Method: "GET", URL: "http://localhost:8080/x"},
		HTTPResp: models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
	}, "test-set-0", false))

	ms := mockdb.New(zap.NewNop(), keployDir, "mocks")
	require.NoError(t, ms.InsertMock(ctx, &models.Mock{
		Version: "api.keploy.io/v1beta1", Kind: models.HTTP, Name: "mock-0",
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://localhost:8080/x", ProtoMajor: 1, ProtoMinor: 1, Header: map[string]string{"Accept": "application/json"}},
			HTTPResp: &models.HTTPResp{StatusCode: 200, StatusMessage: "OK", Body: `{"ok":true}`},
		},
	}, "test-set-0"))
	require.NoError(t, ms.Close())
}

func runValidate(t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := newRealRoot()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), err
}

func TestValidateCommandValidRecording(t *testing.T) {
	root := t.TempDir()
	writeRecordingForValidate(t, root)

	out, err := runValidate(t, "validate", "--path", root)
	require.NoError(t, err, out)
	assert.Contains(t, out, "summary: 1 set(s), 1 test(s), 1 mock(s), 0 finding(s)")
}

func TestValidateCommandMissingMockReferenceFails(t *testing.T) {
	root := t.TempDir()
	writeRecordingForValidate(t, root)
	require.NoError(t, os.WriteFile(filepath.Join(root, "keploy", "test-set-0", "mappings.yaml"), []byte(`version: api.keploy.io/v1beta1
kind: TestMocksMapping
test_set_id: test-set-0
tests:
    - id: test-1
      mock_entries:
        - name: mock-9
          kind: Http
`), 0o600))

	out, err := runValidate(t, "validate", "--path", root)
	require.Error(t, err)
	assert.Contains(t, out, `reference mock "mock-9"`)
}

func TestValidateCommandJSONOutput(t *testing.T) {
	root := t.TempDir()
	writeRecordingForValidate(t, root)

	out, err := runValidate(t, "validate", "--json", "--path", root)
	require.NoError(t, err, out)

	var result struct {
		Sets         []string `json:"sets"`
		TestsChecked int      `json:"testsChecked"`
		MocksChecked int      `json:"mocksChecked"`
		Findings     []any    `json:"findings"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &result), "stdout must be pure JSON:\n%s", out)
	assert.Equal(t, []string{"test-set-0"}, result.Sets)
	assert.Equal(t, 1, result.TestsChecked)
	assert.Equal(t, 1, result.MocksChecked)
}
