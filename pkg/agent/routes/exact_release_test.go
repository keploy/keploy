package routes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/service/agent"
)

type stubReleaseSvc struct {
	agent.Service
	gotTest      string
	gotNotBefore time.Time
	calls        int
}

func (s *stubReleaseSvc) ReleaseExactTest(_ context.Context, test string, notBefore time.Time) error {
	s.calls++
	s.gotTest = test
	s.gotNotBefore = notBefore
	return nil
}

func TestReleaseExactTestRouteParsesTestAndNotBefore(t *testing.T) {
	svc := &stubReleaseSvc{}
	ag := &Agent{svc: svc}
	r := chi.NewRouter()
	r.Post("/test-window/release", ag.ReleaseExactTest)

	wantAt := time.Date(2026, 12, 26, 14, 0, 0, 123456789, time.UTC)
	req := httptest.NewRequest(http.MethodPost, "/test-window/release?test=test-9&not_before_ns=1798293600123456789", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if svc.calls != 1 || svc.gotTest != "test-9" || !svc.gotNotBefore.Equal(wantAt) {
		t.Fatalf("got (calls=%d, test=%q, notBefore=%v), want (1, %q, %v)", svc.calls, svc.gotTest, svc.gotNotBefore, "test-9", wantAt)
	}
	if wantBoot := models.HostBootID(); wantBoot != "" {
		if gotBoot := rec.Header().Get(models.AgentBootIDHeader); gotBoot != wantBoot {
			t.Fatalf("%s = %q, want %q", models.AgentBootIDHeader, gotBoot, wantBoot)
		}
	}
}

func TestRespondAgentAtStampsClockAndBootIDHeaders(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/updatemockparams", nil)
	rec := httptest.NewRecorder()
	respondAgentAt(rec, req, http.StatusOK, nil, time.Now())

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if rec.Header().Get(models.AgentClockHeader) == "" {
		t.Fatalf("missing %s header", models.AgentClockHeader)
	}
	if wantBoot := models.HostBootID(); wantBoot != "" {
		if gotBoot := rec.Header().Get(models.AgentBootIDHeader); gotBoot != wantBoot {
			t.Fatalf("%s = %q, want %q", models.AgentBootIDHeader, gotBoot, wantBoot)
		}
	}
}
