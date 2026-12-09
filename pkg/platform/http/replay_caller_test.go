package http_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/token"
	"go.keploy.io/server/v3/pkg/models"
	httpclient "go.keploy.io/server/v3/pkg/platform/http"
)

// The OSS agent client is a pkg.ReplayCallerRouter: the replay asks it where
// replayed calls go.
var _ pkg.ReplayCallerRouter = (*httpclient.AgentClient)(nil)

// healthAgent answers /agent/health with caps as its capabilities (none, no
// header) and status, counting the asks.
func healthAgent(t *testing.T, caps string, status *atomic.Int32) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var asks atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/health" {
			http.NotFound(w, r)
			return
		}
		asks.Add(1)
		if caps != "" {
			w.Header().Set(models.AgentCapabilitiesHeader, caps)
		}
		code := http.StatusOK
		if status != nil && status.Load() != 0 {
			code = int(status.Load())
		}
		w.WriteHeader(code)
	}))
	t.Cleanup(srv.Close)
	return srv, &asks
}

// The client sends replayed calls through the agent only when the agent says
// it forwards them (models.CapabilityReplayCaller, among others it says), and
// then at the agent's own host:port. It asks once per agent address; an ask
// that gets no answer is asked again, while an answer is kept.
func TestTheClientSendsReplayedCallsThroughAnAgentThatSaysItForwardsThem(t *testing.T) {
	for _, r := range []struct {
		name string
		caps string
		via  bool
	}{
		{"an agent that forwards", models.CapabilityReplayCaller, true},
		{"among other capabilities", models.CapabilityIngressFailOpen + ", " + models.CapabilityReplayCaller, true},
		{"an agent that says other things", models.CapabilityIngressFailOpen, false},
		{"an agent older than the capability", "", false},
	} {
		t.Run(r.name, func(t *testing.T) {
			srv, asks := healthAgent(t, r.caps, nil)
			c := newClient(t, srv.URL+"/agent")
			want := ""
			if r.via {
				want = srv.Listener.Addr().String()
			}
			for i := 0; i < 3; i++ {
				if got := c.ReplayCallerVia(context.Background()); got != want {
					t.Fatalf("ReplayCallerVia = %q, want %q", got, want)
				}
			}
			if asks.Load() != 1 {
				t.Fatalf("the agent was asked %d times, want once", asks.Load())
			}
		})
	}
}

// An agent the client cannot get an answer from is asked again at the next
// test; an agent at a new address (one the run started again elsewhere) is
// asked anew.
func TestTheClientAsksAgainUntilItHasAnAnswerAndAnewForANewAgent(t *testing.T) {
	defer httpclient.SetReplayCallersRetryAfter(0)()
	var status atomic.Int32
	status.Store(http.StatusServiceUnavailable)
	srv, asks := healthAgent(t, models.CapabilityReplayCaller, &status)
	cfg := &config.Config{Agent: config.Agent{SetupOptions: models.SetupOptions{AgentURI: srv.URL + "/agent"}}}
	c := httpclient.New(zap.NewNop(), nil, cfg)
	if got := c.ReplayCallerVia(context.Background()); got != "" {
		t.Fatalf("an agent that did not answer 200 was taken to forward: %q", got)
	}
	status.Store(0)
	if got := c.ReplayCallerVia(context.Background()); got != srv.Listener.Addr().String() {
		t.Fatalf("ReplayCallerVia = %q once the agent answered", got)
	}
	if asks.Load() != 2 {
		t.Fatalf("asked %d times, want 2", asks.Load())
	}

	other, otherAsks := healthAgent(t, "", nil)
	cfg.SetAgentURI(other.URL + "/agent")
	if got := c.ReplayCallerVia(context.Background()); got != "" {
		t.Fatalf("the new agent, which does not forward, was sent through: %q", got)
	}
	if otherAsks.Load() != 1 {
		t.Fatalf("the agent at the new address was asked %d times, want once", otherAsks.Load())
	}
}

// No agent address, or one with no host, sends nothing through an agent.
func TestTheClientSendsNothingThroughAnAgentItHasNoAddressFor(t *testing.T) {
	for _, uri := range []string{"", "/agent", "::not a url"} {
		if got := newClient(t, uri).ReplayCallerVia(context.Background()); got != "" {
			t.Fatalf("ReplayCallerVia with agent URI %q = %q", uri, got)
		}
	}
}

// A failed ask is not repeated for the same agent within
// replayCallersRetryAfter: an agent whose health check does not answer
// delays one test in that time, not each.
func TestAFailedAskIsNotRepeatedAtOnce(t *testing.T) {
	defer httpclient.SetReplayCallersRetryAfter(time.Hour)()
	var status atomic.Int32
	status.Store(http.StatusServiceUnavailable)
	srv, asks := healthAgent(t, models.CapabilityReplayCaller, &status)
	cfg := &config.Config{Agent: config.Agent{SetupOptions: models.SetupOptions{AgentURI: srv.URL + "/agent"}}}
	c := httpclient.New(zap.NewNop(), nil, cfg)
	for i := 0; i < 3; i++ {
		if got := c.ReplayCallerVia(context.Background()); got != "" {
			t.Fatalf("an agent that did not answer 200 was taken to forward: %q", got)
		}
	}
	if asks.Load() != 1 {
		t.Fatalf("asked %d times, want once: a failed ask is not repeated within replayCallersRetryAfter", asks.Load())
	}
	// Another address is asked at once.
	other, otherAsks := healthAgent(t, models.CapabilityReplayCaller, nil)
	cfg.SetAgentURI(other.URL + "/agent")
	if got := c.ReplayCallerVia(context.Background()); got != other.Listener.Addr().String() || otherAsks.Load() != 1 {
		t.Fatalf("the agent at a new address: via %q, asked %d times, want it asked once and sent through", got, otherAsks.Load())
	}
}

// The credential a replayed call carries is the token the client sends on
// every request to the agent's API.
func TestTheClientsReplayCredentialIsItsSessionToken(t *testing.T) {
	c := httpclient.New(zap.NewNop(), nil, &config.Config{})
	tok := token.Session()
	if tok == "" {
		t.Skip("no session token in this process")
	}
	if got := c.ReplayCallerAuth(); got != "Bearer "+tok {
		t.Fatalf("ReplayCallerAuth = %q, want the session token as a bearer credential", got)
	}
}
