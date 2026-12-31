package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestWaitForAgentCapturesConsumeOnceStartupHealth verifies that real
// AgentClient.waitForAgent stores the /agent/health response headers into
// startupHealth, updates AgentVersion, and TakeStartupHealth returns them once
// then clears to nil for subsequent sets.
func TestWaitForAgentCapturesConsumeOnceStartupHealth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/health" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set(models.ExactServingAckHeader, models.ExactServingAckV1)
		w.Header().Set(models.AgentVersionHeader, "v3.13.24")
		if provenswitch.On() {
			w.Header().Set(provenswitch.HealthHeader, provenswitch.State())
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`"OK"`))
	}))
	defer srv.Close()

	cfg := &config.Config{}
	cfg.Agent.AgentURI = srv.URL + "/agent"
	client := New(zap.NewNop(), nil, cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.waitForAgent(ctx, make(chan error), false, models.SetupOptions{}); err != nil {
		t.Fatalf("waitForAgent err = %v", err)
	}
	if got := client.AgentVersion(); got != "v3.13.24" {
		t.Fatalf("AgentVersion after waitForAgent = %q, want the released version", got)
	}

	first := client.TakeStartupHealth()
	if first == nil {
		t.Fatal("first TakeStartupHealth = nil, want captured /agent/health headers")
	}
	if got := first.Get(models.ExactServingAckHeader); got != models.ExactServingAckV1 {
		t.Fatalf("captured %s = %q, want %q", models.ExactServingAckHeader, got, models.ExactServingAckV1)
	}
	if second := client.TakeStartupHealth(); second != nil {
		t.Fatalf("second TakeStartupHealth = %v, want nil (consume-once)", second)
	}
}
