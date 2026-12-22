package replay

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type stubListenAgent struct {
	port uint16
}

func (s stubListenAgent) AppReadiness(_ context.Context, _ uint64) (models.AppReadiness, error) {
	return models.AppReadiness{
		ListenCount: 1,
		Listens:     []models.AppListen{{Port: s.port, Addr: "0.0.0.0", Here: true, Live: true}},
	}, nil
}

func TestProvenReadiness_HealthURLFallbackInvokesOnListenedAndOnHealthFallback(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	cfg := &config.Config{
		Test: config.Test{
			HealthURL:         srv.URL + "/companies",
			HealthPollTimeout: 120 * time.Millisecond,
		},
	}

	var listenedCalls, fallbackCalls atomic.Int32
	p := provenReadiness{
		logger: zap.NewNop(),
		cfg:    cfg,
		agent:  stubListenAgent{port: 8080},
		listen: 8080,
		onListened: func() {
			listenedCalls.Add(1)
		},
		onHealthFallback: func() {
			fallbackCalls.Add(1)
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ready, why := p.wait(ctx)
	if !ready || why != "" {
		t.Fatalf("expected health fallback to report ready=true why=\"\", got ready=%v why=%q", ready, why)
	}
	if listenedCalls.Load() != 1 {
		t.Fatalf("onListened calls = %d, want 1", listenedCalls.Load())
	}
	if fallbackCalls.Load() != 1 {
		t.Fatalf("onHealthFallback calls = %d, want 1", fallbackCalls.Load())
	}
	if hits.Load() == 0 {
		t.Fatalf("expected at least one health probe attempt before fallback")
	}
}
