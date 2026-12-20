package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestAgentClient_NotifyGracefulShutdown_RecordHandoffHeader(t *testing.T) {
	t.Run("default_ctx_omits_handoff_header", func(t *testing.T) {
		var sawHeader atomic.Value
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/agent/graceful-shutdown" {
				calls.Add(1)
				sawHeader.Store(r.Header.Get(models.RecordHandoffHeader))
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		cfg := config.New()
		cfg.Agent.AgentURI = srv.URL + "/agent"
		c := New(zap.NewNop(), nil, cfg)

		if err := c.NotifyGracefulShutdown(context.Background()); err != nil {
			t.Fatalf("NotifyGracefulShutdown: %v", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("graceful-shutdown calls = %d, want 1", got)
		}
		if got, _ := sawHeader.Load().(string); got != "" {
			t.Fatalf("%s = %q, want empty on non-handoff shutdown", models.RecordHandoffHeader, got)
		}
	})

	t.Run("handoff_ctx_sets_handoff_header", func(t *testing.T) {
		var sawHeader atomic.Value
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/agent/graceful-shutdown" {
				calls.Add(1)
				sawHeader.Store(r.Header.Get(models.RecordHandoffHeader))
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		cfg := config.New()
		cfg.Agent.AgentURI = srv.URL + "/agent"
		c := New(zap.NewNop(), nil, cfg)

		if err := c.NotifyGracefulShutdown(models.WithRecordHandoff(context.Background())); err != nil {
			t.Fatalf("NotifyGracefulShutdown(WithRecordHandoff): %v", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("graceful-shutdown calls = %d, want 1", got)
		}
		if got, _ := sawHeader.Load().(string); got != "true" {
			t.Fatalf("%s = %q, want %q", models.RecordHandoffHeader, got, "true")
		}
	})
}
