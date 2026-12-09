package replay

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/replaycaller"
)

// quietInstrumentation is an agent client whose simulate hooks do
// nothing.
type quietInstrumentation struct{ Instrumentation }

func (quietInstrumentation) BeforeSimulate(context.Context, *time.Time, string, string) error {
	return nil
}
func (quietInstrumentation) AfterSimulate(context.Context, string, string) error { return nil }

// routingInstrumentation is one that knows where the agent forwards
// replayed calls (pkg.ReplayCallerRouter).
type routingInstrumentation struct {
	quietInstrumentation
	via   string
	asked int
}

func (r *routingInstrumentation) ReplayCallerVia(context.Context) string {
	r.asked++
	return r.via
}

func (r *routingInstrumentation) ReplayCallerAuth() string { return "Bearer routing-token" }

// lineAgent is keploy's agent forwarding replayed calls to backend, keeping
// each PROXY line it is sent.
type lineAgent struct {
	via   string
	mu    sync.Mutex
	lines []string
}

func startLineAgent(t *testing.T, backend string) *lineAgent {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	a := &lineAgent{via: ln.Addr().String()}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				br := bufio.NewReader(c)
				line, err := replaycaller.ReadLine(br)
				if err != nil {
					return
				}
				auth, err := replaycaller.ReadAuth(br)
				if err != nil || auth != "Bearer routing-token" {
					return // not the credential the instrumentation gave
				}
				a.mu.Lock()
				a.lines = append(a.lines, string(line))
				a.mu.Unlock()
				app, err := net.Dial("tcp", backend)
				if err != nil {
					return
				}
				defer func() { _ = app.Close() }()
				_, _ = c.Write([]byte{replaycaller.AckOK})
				go func() { _, _ = io.Copy(app, br) }()
				_, _ = io.Copy(c, app)
			}()
		}
	}()
	return a
}

func (a *lineAgent) seen() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.lines...)
}

// The replay fills the simulation's ReplayCallerVia from an instrumentation
// that knows where the agent forwards replayed calls (pkg.ReplayCallerRouter,
// optional: one without it, a Kubernetes proxy's or an embedder's, sends every
// test to the app as before), and never for a run against a base path, where
// keploy runs no app: a test that recorded its caller then reaches the app
// through the agent, with a PROXY line naming that caller.
func TestTheReplaySendsATestThroughTheAgentOnlyWhereItsInstrumentationSays(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer app.Close()
	u, _ := url.Parse(app.URL)
	_, p, _ := net.SplitHostPort(u.Host)
	port, _ := strconv.Atoi(p)
	agent := startLineAgent(t, u.Host)

	tc := func() *models.TestCase {
		return &models.TestCase{
			Name: "tc", Kind: models.HTTP, AppPort: uint16(port), ClientAddr: "10.0.0.7:4000",
			HTTPReq: models.HTTPReq{Method: "GET", URL: "http://127.0.0.1:" + p + "/", Header: map[string]string{}, ProtoMajor: 1, ProtoMinor: 1},
		}
	}
	cfg := &config.Config{}
	cfg.Test.APITimeout = 10

	router := &routingInstrumentation{via: agent.via}
	for _, r := range []struct {
		name  string
		h     *Hooks
		lines int
	}{
		{"an instrumentation that does not know", newHooks(zap.NewNop(), cfg, quietInstrumentation{}, false), 0},
		{"one that says no agent forwards", newHooks(zap.NewNop(), cfg, &routingInstrumentation{}, false), 0},
		{"one that says where", newHooks(zap.NewNop(), cfg, router, false), 1},
	} {
		t.Run(r.name, func(t *testing.T) {
			before := len(agent.seen())
			resp, err := r.h.SimulateRequest(context.Background(), tc(), "set")
			if err != nil {
				t.Fatal(err)
			}
			if got := resp.(*models.HTTPResp).Body; got != "ok" {
				t.Fatalf("the app answered %q", got)
			}
			if got := len(agent.seen()) - before; got != r.lines {
				t.Fatalf("%d tests went through the agent, want %d", got, r.lines)
			}
		})
	}
	want := "PROXY TCP4 10.0.0.7 127.0.0.1 4000 " + p + "\r\n"
	if got := agent.seen(); len(got) != 1 || got[0] != want {
		t.Fatalf("the agent was sent %q, want %q", got, want)
	}

	// A run against a base path: the instrumentation is not even asked.
	based := newHooks(zap.NewNop(), cfg, router, false)
	based.appAt = u
	asked := router.asked
	withCaller := &models.TestCase{ClientAddr: "10.0.0.7:4000"}
	if via := based.replayCallerVia(context.Background(), withCaller); via != "" || router.asked != asked {
		t.Fatalf("a run against a base path is sent through the agent at %q (asked %d times)", via, router.asked-asked)
	}

	// A test that recorded no caller: the instrumentation is not asked.
	plain := newHooks(zap.NewNop(), cfg, router, false)
	asked = router.asked
	if via := plain.replayCallerVia(context.Background(), &models.TestCase{}); via != "" || router.asked != asked {
		t.Fatalf("a test with no recorded caller asked the agent (%d times), via %q", router.asked-asked, via)
	}
}
