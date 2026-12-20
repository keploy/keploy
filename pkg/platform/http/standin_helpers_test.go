package http

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.uber.org/zap"
)

type healthAnswer func(w http.ResponseWriter, n int32)

// healthSays is a health check that answers status, reporting the proven switch
// state ("" for an agent that predates the switch and sends no header).
func healthSays(state string, status int) healthAnswer {
	return func(w http.ResponseWriter, _ int32) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`"OK"`))
	}
}

// drops is a health check that drops the connection without an answer.
func drops(w http.ResponseWriter, _ int32) {
	if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
		_ = conn.Close()
	}
}

// standInAgent is an agent whose /health answers as it is told, and which
// counts what it is asked: reads of /health, POSTs to /agent/ready (each one
// releases the app) and anything else.
type standInAgent struct {
	url         string
	healthReads atomic.Int32
	readies     atomic.Int32
	others      atomic.Int32
}

func newStandIn(t *testing.T, health healthAnswer) *standInAgent {
	t.Helper()
	sa := &standInAgent{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/agent/ready"):
			sa.readies.Add(1)
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/health"):
			health(w, sa.healthReads.Add(1))
		default:
			sa.others.Add(1)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	sa.url = srv.URL
	return sa
}

func clientFor(uri string) *AgentClient {
	return New(zap.NewNop(), nil, &config.Config{Agent: config.Agent{AgentURI: uri}})
}

// clientRequests counts the requests an AgentClient sends itself, apart from
// the health checks of its readiness ticker (pkg.AgentHealthTickerWithAnswer),
// which has an HTTP client of its own and asks again whenever an answer is
// slower than a check waits for it, so what the stand-in counts depends on
// the clock and this count does not. With fail set, every request fails with
// what fail returns, as one to an agent that is gone would.
type clientRequests struct {
	base http.RoundTripper
	n    atomic.Int32
	fail func() error
}

func (c *clientRequests) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n.Add(1)
	if c.fail != nil {
		return nil, c.fail()
	}
	return c.base.RoundTrip(r)
}

// countClientRequests puts a clientRequests in front of a's own transport.
func countClientRequests(a *AgentClient) *clientRequests {
	base := a.client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	c := &clientRequests{base: base}
	a.client.Transport = c
	return c
}

var switchStates = []struct{ name, env string }{{name: "proven", env: ""}}
