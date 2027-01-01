package export

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/testdb"
	"go.uber.org/zap"
)

// Postman reads a form-data text field from "value" and a file field from
// "src"; it ignores any other key, so the field would be sent empty.
func TestConvertFormDataUsesPostmanFields(t *testing.T) {
	tests := []struct {
		name string
		form []models.FormData
		want string
	}{
		{
			name: "text field",
			form: []models.FormData{{Key: "name", Values: []string{"alice"}}},
			want: `[{"key":"name","type":"text","value":"alice"}]`,
		},
		{
			name: "empty text value is kept",
			form: []models.FormData{{Key: "note", Values: []string{""}}},
			want: `[{"key":"note","type":"text","value":""}]`,
		},
		{
			name: "field with several values repeats its key in order",
			form: []models.FormData{{Key: "tags", Values: []string{"y", "x"}}},
			want: `[{"key":"tags","type":"text","value":"y"},{"key":"tags","type":"text","value":"x"}]`,
		},
		{
			name: "file field",
			form: []models.FormData{{Key: "avatar", Paths: []string{"set/assets/test-1/avatar/a.png"}}},
			want: `[{"key":"avatar","type":"file","src":["set/assets/test-1/avatar/a.png"]}]`,
		},
		{
			name: "file field with several files",
			form: []models.FormData{{Key: "docs", Paths: []string{"a.pdf", "b.pdf"}}},
			want: `[{"key":"docs","type":"file","src":["a.pdf","b.pdf"]}]`,
		},
		{
			name: "path of a value stored in an asset file is not an upload",
			form: []models.FormData{{Key: "text", Values: []string{"small", ""}, Paths: []string{"", "set/assets/test-1/text/value_1.txt"}}},
			want: `[{"key":"text","type":"text","value":"small"},{"key":"text","type":"text","value":""}]`,
		},
		{
			name: "text and file fields keep the recorded order",
			form: []models.FormData{
				{Key: "file", Paths: []string{"a.txt"}},
				{Key: "name", Values: []string{"alice"}},
			},
			want: `[{"key":"file","type":"file","src":["a.txt"]},{"key":"name","type":"text","value":"alice"}]`,
		},
		{
			name: "no fields",
			form: []models.FormData{},
			want: `[]`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := requestBodyOf(t, convertSchema(tc.form, "multipart/form-data", ""))
			got, err := json.Marshal(body.Formdata)
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, string(got))
		})
	}
}

// The path a recorded upload is stored at reaches output.json.
func TestExportWritesRecordedFormData(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	t.Chdir(base)
	db := testdb.New(zap.NewNop(), filepath.Join(base, "keploy"))
	tc := &models.TestCase{
		Version: models.GetVersion(), Kind: models.HTTP, Name: "test-1",
		HTTPReq: models.HTTPReq{
			Method: "POST", URL: "http://127.0.0.1:9/upload",
			Header: map[string]string{"Content-Type": "multipart/form-data; boundary=b"},
			Form: []models.FormData{
				{Key: "name", Values: []string{"alice"}},
				{Key: "avatar", FileNames: []string{"a.png"}, FileContents: [][]byte{[]byte("png")}},
			},
		},
		HTTPResp: models.HTTPResp{StatusCode: 200, Body: "ok"},
	}
	require.NoError(t, db.InsertTestCase(ctx, tc, "set", false))
	require.NoError(t, Export(ctx, zap.NewNop()))

	out, err := os.ReadFile(filepath.Join(base, "output.json"))
	require.NoError(t, err)
	var collection struct {
		Item []struct {
			Item []struct {
				Request struct {
					Body struct {
						Formdata []map[string]interface{} `json:"formdata"`
					} `json:"body"`
				} `json:"request"`
			} `json:"item"`
		} `json:"item"`
	}
	require.NoError(t, json.Unmarshal(out, &collection))
	require.Len(t, collection.Item, 1)
	require.Len(t, collection.Item[0].Item, 1)
	want := []map[string]interface{}{
		{"key": "name", "type": "text", "value": "alice"},
		{"key": "avatar", "type": "file", "src": []interface{}{filepath.Join("set", "assets", "test-1", "avatar", "a.png")}},
	}
	assert.Equal(t, want, collection.Item[0].Item[0].Request.Body.Formdata)
}
