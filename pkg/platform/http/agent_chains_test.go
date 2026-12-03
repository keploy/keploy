package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// PushProvenTableWithChains sends Chains on the wire, refuses fail-closed with
// ErrAgentIgnoresRules when len(chains) > 0 and an older agent omits "chains"
// in ack.Served, and remains backward-compatible with older agents when
// len(chains) == 0.
func TestPushProvenTableWithChainsHandshake(t *testing.T) {
	var answer string
	var posted models.ScopeTableReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posted = models.ScopeTableReq{}
		if err := json.NewDecoder(r.Body).Decode(&posted); err != nil {
			t.Errorf("decode scope table: %v", err)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, answer)
	}))
	defer srv.Close()

	a := &AgentClient{logger: zap.NewNop(), client: http.Client{}, conf: &config.Config{Agent: config.Agent{AgentURI: srv.URL}}}
	push := func(series map[string][]string, chains []string) error {
		return a.PushProvenTableWithChains(context.Background(),
			map[string][]string{"o::TestA": {}},
			map[string][]string{"o": {"m1", "m2"}},
			map[string][]string{"o": {"m1", "m2"}},
			nil, nil, nil, nil, nil, nil, nil,
			series, nil, nil, chains, false, false)
	}

	series := map[string][]string{"touch/-/1": {"m1", "m2"}}
	chains := []string{"touch/-/1"}

	// Older agent acknowledging series only (missing "chains") is refused fail-closed.
	answer = `{"status":"ok","served":["series"]}`
	if err := push(series, chains); !errors.Is(err, ErrAgentIgnoresRules) {
		t.Fatalf("missing chains ack: got %v, want ErrAgentIgnoresRules", err)
	}
	if !slices.Equal(posted.Chains, chains) {
		t.Fatalf("posted chains = %v, want %v", posted.Chains, chains)
	}

	// Current agent acknowledging both "series" and "chains" succeeds.
	answer = `{"status":"ok","served":["series","chains"]}`
	if err := push(series, chains); err != nil {
		t.Fatalf("with chains ack: got %v, want nil", err)
	}

	// Backward compatibility: when len(chains) == 0, an older agent that omits
	// "chains" is accepted.
	answer = `{"status":"ok","served":["series"]}`
	if err := push(series, nil); err != nil {
		t.Fatalf("no chains with older agent: got %v, want nil", err)
	}
	if len(posted.Chains) != 0 {
		t.Fatalf("posted chains when nil = %v, want empty", posted.Chains)
	}

	// When chains is non-empty even without series (defensive), missing ack still fails closed.
	answer = `{"status":"ok"}`
	if err := push(nil, chains); !errors.Is(err, ErrAgentIgnoresRules) {
		t.Fatalf("chains only without ack: got %v, want ErrAgentIgnoresRules", err)
	}
}
