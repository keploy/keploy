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
