package agent

import (
	"context"
	"sync/atomic"
	"testing"

	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type stubSessionEndingProxy struct {
	coreAgent.Proxy
	ended atomic.Bool
}

func (s *stubSessionEndingProxy) EndReplaySession() {
	s.ended.Store(true)
}

func TestAgentEndReplaySession_ClearsProxyAndStoredMocks(t *testing.T) {
	sp := &stubSessionEndingProxy{}
	a := &Agent{
		logger: zap.NewNop(),
		Proxy:  sp,
	}

	mock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "pass1-mock-1",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "HTTP_CLIENT"},
		},
	}
	if err := a.StoreMocks(context.Background(), []*models.Mock{mock}, nil); err != nil {
		t.Fatalf("StoreMocks: %v", err)
	}
	a.scopeMu.Lock()
	a.scopeTable = map[string][]string{"test-1": {"pass1-mock-1"}}
	beforeLoaded := a.loadedMocks
	a.scopeMu.Unlock()
	if beforeLoaded == 0 {
		t.Fatal("expected loadedMocks > 0 before EndReplaySession")
	}

	a.EndReplaySession()

	if !sp.ended.Load() {
		t.Fatal("Agent.EndReplaySession did not invoke Proxy.EndReplaySession")
	}
	if _, ok := a.clientMocks.Load(uint64(0)); ok {
		t.Fatal("clientMocks was not cleared by Agent.EndReplaySession")
	}
	a.scopeMu.Lock()
	loaded := a.loadedMocks
	tableLen := len(a.scopeTable)
	a.scopeMu.Unlock()
	if loaded != 0 {
		t.Fatalf("loadedMocks = %d after EndReplaySession, want 0", loaded)
	}
	if tableLen != 0 {
		t.Fatalf("scopeTable len = %d after EndReplaySession, want 0", tableLen)
	}
}
