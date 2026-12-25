package routes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/service/agent"
	"go.uber.org/zap"
)

type noticeOnlySvc struct {
	agent.Service
	lastSuppressed bool
}

func (s *noticeOnlySvc) GetConsumedMocks(ctx context.Context) ([]models.MockState, error) {
	s.lastSuppressed = models.SuppressNoticeOnly(ctx)
	out := []models.MockState{{Name: "mock-1"}}
	if !s.lastSuppressed {
		out = append(out, models.MockState{Name: "mock-notice", NoticeOnly: true})
	}
	return out, nil
}

// TestGetConsumedMocksNoticeOnlyOptIn verifies that older runners omitting
// notice_only=1 never receive synthetic NoticeOnly carriers, while runners
// advertising notice_only=1 receive them cleanly.
func TestGetConsumedMocksNoticeOnlyOptIn(t *testing.T) {
	svc := &noticeOnlySvc{}
	a := &Agent{logger: zap.NewNop(), svc: svc}

	// Older runner (no notice_only query param) -> SuppressNoticeOnly(ctx) == true.
	recOld := httptest.NewRecorder()
	a.GetConsumedMocks(recOld, httptest.NewRequest(http.MethodGet, "/agent/consumedmocks", nil))
	if recOld.Code != http.StatusOK || !svc.lastSuppressed {
		t.Fatalf("old runner: code=%d suppressed=%v, want 200 and true", recOld.Code, svc.lastSuppressed)
	}
	var gotOld []models.MockState
	if err := json.Unmarshal(recOld.Body.Bytes(), &gotOld); err != nil || len(gotOld) != 1 {
		t.Fatalf("old runner body = %s (err=%v), want 1 non-notice entry", recOld.Body.String(), err)
	}

	// Newer runner (notice_only=1) -> SuppressNoticeOnly(ctx) == false.
	recNew := httptest.NewRecorder()
	a.GetConsumedMocks(recNew, httptest.NewRequest(http.MethodGet, "/agent/consumedmocks?"+models.NoticeOnlyReadQuery+"=1", nil))
	if recNew.Code != http.StatusOK || svc.lastSuppressed {
		t.Fatalf("new runner: code=%d suppressed=%v, want 200 and false", recNew.Code, svc.lastSuppressed)
	}
	var gotNew []models.MockState
	if err := json.Unmarshal(recNew.Body.Bytes(), &gotNew); err != nil || len(gotNew) != 2 || !gotNew[1].NoticeOnly {
		t.Fatalf("new runner body = %s (err=%v), want 2 entries with NoticeOnly=true", recNew.Body.String(), err)
	}
}
