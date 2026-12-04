package telemetry

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

func TestTelemetryPayloadAndHeadersCarryDefaultOSSEdition(t *testing.T) {
	origVersion, origEdition := utils.Version, utils.Edition
	t.Cleanup(func() {
		utils.Version = origVersion
		utils.Edition = origEdition
	})

	cases := []struct {
		name        string
		globalEd    string
		optEdition  string
		version     string
		wantEdition string
		wantHdrVer  string
		wantHdrType string
	}{
		{
			name:        "default oss",
			globalEd:    utils.DefaultEdition,
			version:     "3.8.0",
			wantEdition: "oss",
			wantHdrVer:  "3.8.0+oss",
			wantHdrType: "oss-cli",
		},
		{
			name:        "inherits downstream global edition",
			globalEd:    "enterprise",
			version:     "3.10.0",
			wantEdition: "enterprise",
			wantHdrVer:  "3.10.0+enterprise",
			wantHdrType: "enterprise-cli",
		},
		{
			name:        "explicit option overrides global edition",
			globalEd:    utils.DefaultEdition,
			optEdition:  "enterprise",
			version:     "3.10.0",
			wantEdition: "enterprise",
			wantHdrVer:  "3.10.0+enterprise",
			wantHdrType: "enterprise-cli",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			utils.Version = tc.version
			utils.Edition = tc.globalEd

			var (
				mu          sync.Mutex
				rawPayloads []map[string]interface{}
				reqHeaders  []http.Header
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]interface{}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode telemetry body: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				rawPayloads = append(rawPayloads, body)
				reqHeaders = append(reqHeaders, r.Header.Clone())
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)

			origURL := teleURL
			teleURL = srv.URL + "/analytics"
			t.Cleanup(func() { teleURL = origURL })

			tel := NewTelemetry(zap.NewNop(), Options{
				Enabled:        true,
				Version:        tc.version,
				Edition:        tc.optEdition,
				InstallationID: "inst-ed-1",
			})
			tel.TestRun(1, 0, 1, 2, "pass", nil)
			tel.Shutdown()

			mu.Lock()
			defer mu.Unlock()
			if len(rawPayloads) != 1 {
				t.Fatalf("received %d telemetry events, want 1", len(rawPayloads))
			}

			ev := rawPayloads[0]
			if got, _ := ev["edition"].(string); got != tc.wantEdition {
				t.Errorf("top-level edition = %q, want %q", got, tc.wantEdition)
			}
			if got, _ := ev["keploy_version"].(string); got != tc.version {
				t.Errorf("keploy_version = %q, want pure semver %q", got, tc.version)
			}
			meta, _ := ev["meta"].(map[string]interface{})
			if got, _ := meta["edition"].(string); got != tc.wantEdition {
				t.Errorf("meta.edition = %q, want %q", got, tc.wantEdition)
			}

			h := reqHeaders[0]
			if got := h.Get(utils.ClientVersionHeader); got != tc.wantHdrVer {
				t.Errorf("%s = %q, want %q", utils.ClientVersionHeader, got, tc.wantHdrVer)
			}
			if got := h.Get(utils.ClientTypeHeader); got != tc.wantHdrType {
				t.Errorf("%s = %q, want %q", utils.ClientTypeHeader, got, tc.wantHdrType)
			}
			if got := h.Get(utils.ClientEditionHeader); got != tc.wantEdition {
				t.Errorf("%s = %q, want %q", utils.ClientEditionHeader, got, tc.wantEdition)
			}
		})
	}
}
