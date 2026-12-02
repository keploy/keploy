//go:build linux

package routes

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/bpfsafety"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestHealthReportsDeadGraceDirCountHeader(t *testing.T) {
	t.Run("zero_omits_header", func(t *testing.T) {
		bpfsafety.SetDeadGraceDirCountForTest(t, 0)
		rec := httptest.NewRecorder()
		(&Agent{logger: zap.NewNop()}).Health(rec, httptest.NewRequest(http.MethodGet, "/agent/health", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("health answered %d", rec.Code)
		}
		if got := rec.Header().Get(models.AgentDeadGraceDirsHeader); got != "" {
			t.Fatalf("%s = %q when count is 0, want empty", models.AgentDeadGraceDirsHeader, got)
		}
	})

	t.Run("nonzero_sets_header", func(t *testing.T) {
		bpfsafety.SetDeadGraceDirCountForTest(t, 7)
		rec := httptest.NewRecorder()
		(&Agent{logger: zap.NewNop()}).Health(rec, httptest.NewRequest(http.MethodGet, "/agent/health", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("health answered %d", rec.Code)
		}
		if got := rec.Header().Get(models.AgentDeadGraceDirsHeader); got != "7" {
			t.Fatalf("%s = %q, want %q", models.AgentDeadGraceDirsHeader, got, "7")
		}
	})
}
