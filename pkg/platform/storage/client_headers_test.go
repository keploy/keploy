package storage

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

func TestStorageRequestsCarryClientVersionAndEditionHeaders(t *testing.T) {
	origVersion, origEdition := utils.Version, utils.Edition
	t.Cleanup(func() {
		utils.Version = origVersion
		utils.Edition = origEdition
	})

	cases := []struct {
		name     string
		version  string
		edition  string
		wantVer  string
		wantType string
		wantEd   string
	}{
		{name: "oss default", version: "3.8.0", edition: utils.DefaultEdition, wantVer: "3.8.0+oss", wantType: "oss-cli", wantEd: "oss"},
		{name: "enterprise override", version: "3.10.0", edition: "enterprise", wantVer: "3.10.0+enterprise", wantType: "enterprise-cli", wantEd: "enterprise"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			utils.Version = tc.version
			utils.Edition = tc.edition

			var (
				mu      sync.Mutex
				headers = map[string]http.Header{}
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				headers[r.URL.Path] = r.Header.Clone()
				mu.Unlock()
				switch r.URL.Path {
				case "/mock/upload":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"isSuccess":true}`))
				case "/mock/download":
					_, _ = w.Write([]byte(`ok`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)

			s := New(srv.URL, zap.NewNop())

			err := s.Upload(context.Background(), bytes.NewReader([]byte("yaml")), "m1", "app1", "tok")
			require.NoError(t, err)

			r, err := s.Download(context.Background(), "m1", "app1", "user1", "tok")
			require.NoError(t, err)
			_, err = io.ReadAll(r)
			require.NoError(t, err)

			mu.Lock()
			defer mu.Unlock()
			for _, p := range []string{"/mock/upload", "/mock/download"} {
				h := headers[p]
				require.NotNil(t, h, "missing request for %s", p)
				require.Equal(t, tc.wantVer, h.Get(utils.ClientVersionHeader), "path=%s", p)
				require.Equal(t, tc.wantType, h.Get(utils.ClientTypeHeader), "path=%s", p)
				require.Equal(t, tc.wantEd, h.Get(utils.ClientEditionHeader), "path=%s", p)
			}
		})
	}
}
