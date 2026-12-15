package http_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.keploy.io/server/v3/pkg/agent/routes"
	"go.keploy.io/server/v3/pkg/models"
	agentsvc "go.keploy.io/server/v3/pkg/service/agent"
	"go.uber.org/zap"
)

type envRewriteWireSvc struct {
	agentsvc.Service
	mu  sync.Mutex
	got [][]models.EnvRewrite
}

func (s *envRewriteWireSvc) MockOutgoing(ctx context.Context, _ models.OutgoingOptions) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got = append(s.got, models.EnvRewritesOf(ctx))
	return nil
}

// TestEnvRewritesReachTheAgentOverTheWire pins both sides of the /agent/mock
// wire boundary: AgentClient.MockOutgoing serializes EnvRewrites from ctx (and
// omits "envRewrites" completely when unset) and routes.DefaultRoutes restores
// them onto the service ctx.
func TestEnvRewritesReachTheAgentOverTheWire(t *testing.T) {
	t.Parallel()
	svc := &envRewriteWireSvc{}
	r := chi.NewRouter()
	routes.DefaultRoutes{}.New(r, svc, zap.NewNop())

	var (
		mu      sync.Mutex
		rawBody string
	)
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		rawBody = string(body)
		mu.Unlock()
		req.Body = io.NopCloser(bytes.NewReader(body))
		r.ServeHTTP(w, req)
	})
	srv := httptest.NewServer(wrapped)
	t.Cleanup(srv.Close)
	c := newClient(t, srv.URL+"/agent")

	rw := []models.EnvRewrite{{Key: "CLOUD_VPC", Recorded: "vpc-prod", Replayed: "vpc-replay"}}

	// 1. With env rewrites on ctx: wire JSON carries envRewrites and service ctx receives them.
	if err := c.MockOutgoing(models.WithEnvRewrites(context.Background(), rw), models.OutgoingOptions{Mocking: true}); err != nil {
		t.Fatalf("MockOutgoing with rewrites: %v", err)
	}
	mu.Lock()
	wireWith := rawBody
	mu.Unlock()
	if !strings.Contains(wireWith, `"envRewrites"`) {
		t.Fatalf("wire body missing envRewrites: %s", wireWith)
	}
	svc.mu.Lock()
	gotWith := svc.got
	svc.got = nil
	svc.mu.Unlock()
	if len(gotWith) != 1 || !reflect.DeepEqual(gotWith[0], rw) {
		t.Fatalf("service ctx got %+v, want [%+v]", gotWith, rw)
	}

	// 2. Without env rewrites: omitempty keeps wire JSON free of envRewrites and ctx gets nil.
	if err := c.MockOutgoing(context.Background(), models.OutgoingOptions{Mocking: true}); err != nil {
		t.Fatalf("MockOutgoing without rewrites: %v", err)
	}
	mu.Lock()
	wireWithout := rawBody
	mu.Unlock()
	if strings.Contains(wireWithout, `"envRewrites"`) {
		t.Fatalf("wire body unexpectedly contains envRewrites when unset: %s", wireWithout)
	}
	svc.mu.Lock()
	gotWithout := svc.got
	svc.got = nil
	svc.mu.Unlock()
	if len(gotWithout) != 1 || gotWithout[0] != nil {
		t.Fatalf("service ctx without rewrites got %+v, want [nil]", gotWithout)
	}
}
