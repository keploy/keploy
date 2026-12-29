package routes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/service/agent"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

type exactHeaderStubSvc struct {
	agent.Service
	failUpdate bool
}

func (s *exactHeaderStubSvc) UpdateMockParams(_ context.Context, _ models.MockFilterParams) error {
	if s.failUpdate {
		return errors.New("update failed")
	}
	return nil
}

// TestHealthAdvertisesExactServingHeader verifies that GET /agent/health sets
// X-Keploy-Exact-Serving: exact (and X-Keploy-Agent-Version when non-empty)
// on the default strict-matching build.
func TestHealthAdvertisesExactServingHeader(t *testing.T) {
	origVer := utils.Version
	utils.Version = "v3.13.24-test"
	t.Cleanup(func() { utils.Version = origVer })

	rec := httptest.NewRecorder()
	(&Agent{logger: zap.NewNop()}).Health(rec, httptest.NewRequest(http.MethodGet, "/agent/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("health status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get(models.ExactServingAckHeader); got != models.ExactServingAckV1 {
		t.Fatalf("%s = %q, want %q", models.ExactServingAckHeader, got, models.ExactServingAckV1)
	}
	if got := rec.Header().Get(models.AgentVersionHeader); got != "v3.13.24-test" {
		t.Fatalf("%s = %q, want %q", models.AgentVersionHeader, got, "v3.13.24-test")
	}
}

// TestUpdateMockParamsExactServingAckHeader verifies that /agent/updatemockparams
// sets X-Keploy-Exact-Serving: exact when FilterParams.Exact is non-nil and
// succeeds, and omits it when FilterParams.Exact is nil or the update fails.
func TestUpdateMockParamsExactServingAckHeader(t *testing.T) {
	cases := []struct {
		name       string
		exact      *models.ExactServing
		failUpdate bool
		wantCode   int
		wantHeader string
	}{
		{
			name:       "exact params accepted",
			exact:      &models.ExactServing{Test: "test-1"},
			wantCode:   http.StatusOK,
			wantHeader: models.ExactServingAckV1,
		},
		{
			name:       "legacy params without exact omit header",
			exact:      nil,
			wantCode:   http.StatusOK,
			wantHeader: "",
		},
		{
			name:       "failed update omits header",
			exact:      &models.ExactServing{Test: "test-1"},
			failUpdate: true,
			wantCode:   http.StatusInternalServerError,
			wantHeader: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, err := json.Marshal(models.UpdateMockParamsReq{
				FilterParams: models.MockFilterParams{Exact: tc.exact},
			})
			if err != nil {
				t.Fatalf("marshal request: %v", err)
			}
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/agent/updatemockparams", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			a := &Agent{logger: zap.NewNop(), svc: &exactHeaderStubSvc{failUpdate: tc.failUpdate}}
			a.UpdateMockParams(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantCode)
			}
			if got := rec.Header().Get(models.ExactServingAckHeader); got != tc.wantHeader {
				t.Fatalf("%s = %q, want %q", models.ExactServingAckHeader, got, tc.wantHeader)
			}
		})
	}
}
