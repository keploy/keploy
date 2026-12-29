package routes

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/service/agent"
	"go.uber.org/zap"
)

type captureExactParamsSvc struct {
	agent.Service
	got      []models.MockFilterParams
	openedTC int
}

func (s *captureExactParamsSvc) UpdateMockParams(_ context.Context, p models.MockFilterParams) error {
	s.got = append(s.got, p)
	return nil
}

func (s *captureExactParamsSvc) OpenTestCase(_ context.Context, p models.MockFilterParams) error {
	s.openedTC++
	s.got = append(s.got, p)
	return nil
}

// TestUpdateMockParamsRouteForwardsExactMatching verifies that the HTTP
// /updatemockparams route decodes MockFilterParams.ExactMatching from JSON
// and routes whole-pool set staging (AfterTime == BaseTime, no MockMapping)
// straight to Service.UpdateMockParams rather than OpenTestCase.
func TestUpdateMockParamsRouteForwardsExactMatching(t *testing.T) {
	svc := &captureExactParamsSvc{}
	rt := &Agent{svc: svc, logger: zap.NewNop()}

	body, err := json.Marshal(models.UpdateMockParamsReq{
		FilterParams: models.MockFilterParams{
			AfterTime:     models.BaseTime,
			BeforeTime:    time.Now().UTC(),
			ExactMatching: true,
		},
	})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/agent/updatemockparams", bytes.NewReader(body))
	rt.UpdateMockParams(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s; want 200", rec.Code, rec.Body.String())
	}
	if svc.openedTC != 0 {
		t.Fatalf("OpenTestCase called %d times; want 0 for whole-pool set staging", svc.openedTC)
	}
	if len(svc.got) != 1 || !svc.got[0].ExactMatching {
		t.Fatalf("UpdateMockParams received %+v; want 1 call with ExactMatching=true", svc.got)
	}
}
