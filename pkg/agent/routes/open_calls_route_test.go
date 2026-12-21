package routes

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"
)

func TestDefaultRoutesOpenCallsHandler(t *testing.T) {
	t.Run("nil handler returns 404", func(t *testing.T) {
		r := chi.NewRouter()
		(DefaultRoutes{}).New(r, nil, zap.NewNop())

		req := httptest.NewRequest(http.MethodGet, "/agent/open-calls", nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET /agent/open-calls with nil handler = %d, want 404", rec.Code)
		}
	})

	t.Run("wired handler serves GET /agent/open-calls", func(t *testing.T) {
		r := chi.NewRouter()
		called := false
		(DefaultRoutes{
			OpenCallsHandler: func(w http.ResponseWriter, _ *http.Request) {
				called = true
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"calls":[]}`))
			},
		}).New(r, nil, zap.NewNop())

		req := httptest.NewRequest(http.MethodGet, "/agent/open-calls", nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if !called || rec.Code != http.StatusOK || rec.Body.String() != `{"calls":[]}` {
			t.Fatalf("GET /agent/open-calls = (called=%v code=%d body=%q), want (true, 200, %q)", called, rec.Code, rec.Body.String(), `{"calls":[]}`)
		}
	})
}
