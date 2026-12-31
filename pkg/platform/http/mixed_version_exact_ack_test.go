package http_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	httpclient "go.keploy.io/server/v3/pkg/platform/http"
	"go.uber.org/zap"
)

func TestAgentClientSupportsExactServing(t *testing.T) {
	t.Run("real legacy the released version agent omits both exact and version headers on /health", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/agent/health" {
				http.NotFound(w, r)
				return
			}
			hits.Add(1)
			// Legacy /agent/health emits neither X-Keploy-Exact-Serving
			// nor X-Keploy-Agent-Version.
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`"OK"`))
		}))
		defer srv.Close()

		c := newClient(t, srv.URL+"/agent")
		ok, err := c.SupportsExactServing(context.Background())
		if err != nil {
			t.Fatalf("SupportsExactServing err = %v, want nil", err)
		}
		if ok {
			t.Fatalf("SupportsExactServing = true, want false for the released version")
		}
		if got := c.AgentVersion(); got != "" {
			t.Fatalf("AgentVersion = %q, want empty for real the released version /health", got)
		}
		if hits.Load() != 1 {
			t.Fatalf("health hits = %d, want 1", hits.Load())
		}
	})

	t.Run("strict the released version agent advertises exact", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(models.ExactServingAckHeader, models.ExactServingAckV1)
			w.Header().Set(models.AgentVersionHeader, "v3.13.24")
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		c := newClient(t, srv.URL+"/agent")
		ok, err := c.SupportsExactServing(context.Background())
		if err != nil || !ok {
			t.Fatalf("SupportsExactServing = (%v, %v), want (true, nil)", ok, err)
		}
		if got := c.AgentVersion(); got != "v3.13.24" {
			t.Fatalf("AgentVersion = %q, want the released version", got)
		}
	})

	t.Run("unknown header value fails safe to false without error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(models.ExactServingAckHeader, "future-unknown")
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		c := newClient(t, srv.URL+"/agent")
		ok, err := c.SupportsExactServing(context.Background())
		if err != nil || ok {
			t.Fatalf("SupportsExactServing = (%v, %v), want (false, nil)", ok, err)
		}
	})

	t.Run("non-200 status returns false with error and clears prior version", func(t *testing.T) {
		var fail atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if fail.Load() {
				w.Header().Set(models.ExactServingAckHeader, models.ExactServingAckV1)
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set(models.ExactServingAckHeader, models.ExactServingAckV1)
			w.Header().Set(models.AgentVersionHeader, "v3.13.24")
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		c := newClient(t, srv.URL+"/agent")
		if ok, err := c.SupportsExactServing(context.Background()); err != nil || !ok || c.AgentVersion() != "v3.13.24" {
			t.Fatalf("initial probe: ok=%v err=%v ver=%q", ok, err, c.AgentVersion())
		}
		fail.Store(true)
		ok, err := c.SupportsExactServing(context.Background())
		if ok || err == nil {
			t.Fatalf("SupportsExactServing on 503 = (%v, %v), want (false, non-nil err)", ok, err)
		}
		if got := c.AgentVersion(); got != "" {
			t.Fatalf("AgentVersion after 503 = %q, want empty (stale version header leaked)", got)
		}
	})

	t.Run("context timeout returns false with error", func(t *testing.T) {
		block := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-block:
			case <-r.Context().Done():
			}
		}))
		defer func() {
			close(block)
			srv.Close()
		}()

		c := newClient(t, srv.URL+"/agent")
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		ok, err := c.SupportsExactServing(ctx)
		if ok || err == nil {
			t.Fatalf("SupportsExactServing on timeout = (%v, %v), want (false, non-nil err)", ok, err)
		}
	})

	t.Run("nil client or empty URI returns false with error", func(t *testing.T) {
		var nilClient *httpclient.AgentClient
		if ok, err := nilClient.SupportsExactServing(context.Background()); ok || err == nil {
			t.Fatalf("nil client SupportsExactServing = (%v, %v), want (false, non-nil err)", ok, err)
		}
		if hdr := nilClient.TakeStartupHealth(); hdr != nil {
			t.Fatalf("nil client TakeStartupHealth = %v, want nil", hdr)
		}
		empty := httpclient.New(zap.NewNop(), nil, &config.Config{})
		if ok, err := empty.SupportsExactServing(context.Background()); ok || err == nil {
			t.Fatalf("empty URI SupportsExactServing = (%v, %v), want (false, non-nil err)", ok, err)
		}
	})

	t.Run("downgrade from the released version to real the released version clears stale AgentVersion", func(t *testing.T) {
		var strict atomic.Bool
		strict.Store(true)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strict.Load() {
				w.Header().Set(models.ExactServingAckHeader, models.ExactServingAckV1)
				w.Header().Set(models.AgentVersionHeader, "v3.13.24")
			}
			// Downgraded the released version omits both headers on /agent/health.
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		c := newClient(t, srv.URL+"/agent")
		ok1, err1 := c.SupportsExactServing(context.Background())
		if err1 != nil || !ok1 || c.AgentVersion() != "v3.13.24" {
			t.Fatalf("strict: ok=%v err=%v ver=%q", ok1, err1, c.AgentVersion())
		}
		strict.Store(false)
		ok2, err2 := c.SupportsExactServing(context.Background())
		if err2 != nil || ok2 {
			t.Fatalf("downgraded: ok=%v err=%v, want (false, nil)", ok2, err2)
		}
		if got := c.AgentVersion(); got != "" {
			t.Fatalf("downgraded AgentVersion = %q, want empty (must not keep stale the released version)", got)
		}
	})
}
