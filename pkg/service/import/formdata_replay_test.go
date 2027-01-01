package postmanimport

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestImportedFormdataRequestIsReplayedWithItsFields(t *testing.T) {
	cases := map[string][]map[string]interface{}{
		"no content type":      nil,
		"lower case header":    {{"key": "content-type", "value": "multipart/form-data"}},
		"another content type": {{"key": "Content-Type", "value": "application/json"}},
	}
	for name, headers := range cases {
		t.Run(name, func(t *testing.T) {
			var got map[string][]string
			server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				if assert.NoError(t, r.ParseMultipartForm(1<<20)) {
					got = r.MultipartForm.Value
				}
			}))
			defer server.Close()

			req := constructRequest(&PostmanRequest{
				Method: http.MethodPost,
				URL:    server.URL,
				Header: headers,
				Body: PostmanRequestBody{Mode: "formdata", Formdata: []map[string]interface{}{
					{"key": "name", "value": "demo", "type": "text"},
				}},
			}, nil)

			tc := &models.TestCase{Name: "test-1", Kind: models.HTTP, HTTPReq: req}
			_, err := pkg.SimulateHTTP(context.Background(), tc, "test-set-0", zap.NewNop(), pkg.SimulationConfig{APITimeout: 5})
			require.NoError(t, err)
			assert.Equal(t, map[string][]string{"name": {"demo"}}, got)
		})
	}
}

func TestImportedFormdataFileFieldsAreSkipped(t *testing.T) {
	var got map[string][]string
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if assert.NoError(t, r.ParseMultipartForm(1<<20)) {
			got = r.MultipartForm.Value
		}
	}))
	defer server.Close()

	core, logs := observer.New(zap.WarnLevel)
	pi := NewPostmanImporter(context.Background(), zap.New(core))

	req := constructRequest(&PostmanRequest{
		Method: http.MethodPost,
		URL:    server.URL,
		Body: PostmanRequestBody{Mode: "formdata", Formdata: []map[string]interface{}{
			{"key": "name", "value": "demo", "type": "text"},
			{"key": "avatar", "type": "file", "src": "/Users/me/pic.png"},
		}},
	}, nil)
	pi.dropFormFiles("test-1", &req)

	require.Len(t, req.Form, 1)
	assert.Equal(t, "name", req.Form[0].Key)
	assert.Equal(t, "multipart/form-data", req.Header["Content-Type"])

	warnings := logs.FilterMessageSnippet("form-data file").All()
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].ContextMap()["files"], "/Users/me/pic.png")

	tc := &models.TestCase{Name: "test-1", Kind: models.HTTP, HTTPReq: req}
	_, err := pkg.SimulateHTTP(context.Background(), tc, "test-set-0", zap.NewNop(), pkg.SimulationConfig{APITimeout: 5})
	require.NoError(t, err)
	assert.Equal(t, map[string][]string{"name": {"demo"}}, got)
}

func TestImportedFormdataOnlyFileFieldsLeavesNoMultipartHeader(t *testing.T) {
	pi := NewPostmanImporter(context.Background(), zap.NewNop())
	req := constructRequest(&PostmanRequest{
		Method: http.MethodPost,
		URL:    "http://localhost",
		Body: PostmanRequestBody{Mode: "formdata", Formdata: []map[string]interface{}{
			{"key": "avatar", "type": "file", "src": "/Users/me/pic.png"},
		}},
	}, nil)
	pi.dropFormFiles("test-1", &req)

	assert.Empty(t, req.Form)
	assert.NotContains(t, req.Header, "Content-Type")
}

func TestImportedFormdataWithoutFieldsDropsStaleBoundary(t *testing.T) {
	req := constructRequest(&PostmanRequest{
		Method: http.MethodPost,
		URL:    "http://localhost",
		Header: []map[string]interface{}{{"key": "Content-Type", "value": "multipart/form-data; boundary=abc"}},
		Body: PostmanRequestBody{Mode: "formdata", Formdata: []map[string]interface{}{
			{"key": "name", "value": "demo", "type": "text", "disabled": true},
		}},
	}, nil)

	assert.NotContains(t, req.Header, "Content-Type")
}
