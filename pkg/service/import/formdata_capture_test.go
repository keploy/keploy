package postmanimport

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestCaptureMissingResponseSendsFormdataTextFields(t *testing.T) {
	// A Content-Type without a boundary, as a collection may carry, is replaced.
	for _, headers := range [][]map[string]interface{}{
		nil,
		{{"key": "content-type", "value": "multipart/form-data"}},
	} {
		var got map[string][]string
		var files int
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !assert.NoError(t, r.ParseMultipartForm(1<<20)) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			got = r.MultipartForm.Value
			files = len(r.MultipartForm.File)
		}))

		item := TestData{Request: PostmanRequest{
			Method: http.MethodPost,
			URL:    server.URL,
			Header: headers,
			Body: PostmanRequestBody{Mode: "formdata", Formdata: []map[string]interface{}{
				{"key": "name", "value": "demo", "type": "text"},
				{"key": "tag", "values": []interface{}{"a", "b"}},
				{"key": "upload", "type": "file", "src": "formdata_capture_test.go"},
			}},
		}}

		err := NewPostmanImporter(context.Background(), zap.NewNop()).processEmptyResponse(&item, nil, "")
		server.Close()

		require.NoError(t, err)
		assert.Equal(t, map[string][]string{"name": {"demo"}, "tag": {"a", "b"}}, got)
		assert.Zero(t, files, "a file the collection names must not be uploaded")
	}
}
