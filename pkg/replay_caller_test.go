package pkg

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
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/replaycaller"
)

// fakeReplayAgent is keploy's agent forwarding replayed calls to the app at
// backend: it reads each connection's PROXY line (lines), answers
// AckRefused to the first refuse connections, as an agent whose app does
// not listen yet, and forwards the rest to backend.
type fakeReplayAgent struct {
	via    string
	mu     sync.Mutex
	lines  []string
	auths  []string // each call's credential (its auth line)
	refuse atomic.Int32
}

func startFakeReplayAgent(t *testing.T, backend string) *fakeReplayAgent {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	a := &fakeReplayAgent{via: ln.Addr().String()}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go a.serve(c, backend)
		}
	}()
	return a
}

func (a *fakeReplayAgent) serve(c net.Conn, backend string) {
	defer func() { _ = c.Close() }()
	br := bufio.NewReader(c)
	line, err := replaycaller.ReadLine(br)
	if err != nil {
		return
	}
	auth, err := replaycaller.ReadAuth(br)
	if err != nil {
		return
	}
	a.mu.Lock()
	a.auths = append(a.auths, auth)
	a.lines = append(a.lines, string(line))
	a.mu.Unlock()
	if a.refuse.Add(-1) >= 0 {
		_, _ = c.Write([]byte{replaycaller.AckRefused})
		return
	}
	app, err := net.Dial("tcp", backend)
	if err != nil {
		_, _ = c.Write([]byte{replaycaller.AckFailed})
		return
	}
	defer func() { _ = app.Close() }()
	if _, err := c.Write([]byte{replaycaller.AckOK}); err != nil {
		return
	}
	go func() { _, _ = io.Copy(app, br); _ = app.(*net.TCPConn).CloseWrite() }()
	_, _ = io.Copy(c, app)
}

func (a *fakeReplayAgent) seen() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.lines...)
}

func portOfAddr(t *testing.T, addr string) uint16 {
	t.Helper()
	_, p, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(p)
	if err != nil {
		t.Fatal(err)
	}
	return uint16(n)
}

// A test is sent through the agent only when everything says the agent can
// show the app its recorded caller at the port the test goes to.
func TestATestGoesThroughTheAgentOnlyWhenItCanBeShownItsCaller(t *testing.T) {
	base := func() (SimulationConfig, *models.TestCase) {
		return SimulationConfig{ReplayCallerVia: "127.0.0.1:16789"},
			&models.TestCase{ClientAddr: "10.0.0.7:4000", AppPort: 8080}
	}
	for _, r := range []struct {
		name     string
		change   func(*SimulationConfig, *models.TestCase)
		original string
		target   string
		isHTTP   bool
		through  bool
	}{
		{"HTTP to its own port", nil, "http://localhost:8080/x", "http://localhost:8080/x", true, true},
		{"gRPC to its own port", nil, "localhost:8080", "localhost:8080", false, true},
		{"HTTP on the scheme's port", func(_ *SimulationConfig, tc *models.TestCase) { tc.AppPort = 80 }, "http://localhost/x", "http://localhost/x", true, true},
		{"an IPv6 caller", func(_ *SimulationConfig, tc *models.TestCase) { tc.ClientAddr = "[2001:db8::7]:4000" }, "http://localhost:8080/x", "http://localhost:8080/x", true, true},
		{"no agent that forwards", func(c *SimulationConfig, _ *models.TestCase) { c.ReplayCallerVia = "" }, "http://localhost:8080/x", "http://localhost:8080/x", true, false},
		{"a base path", func(c *SimulationConfig, _ *models.TestCase) { c.TargetFromURL = true }, "http://localhost:8080/x", "http://localhost:8080/x", true, false},
		{"no app port", func(_ *SimulationConfig, tc *models.TestCase) { tc.AppPort = 0 }, "http://localhost:8080/x", "http://localhost:8080/x", true, false},
		{"no recorded caller", func(_ *SimulationConfig, tc *models.TestCase) { tc.ClientAddr = "" }, "http://localhost:8080/x", "http://localhost:8080/x", true, false},
		{"a caller with no port", func(_ *SimulationConfig, tc *models.TestCase) { tc.ClientAddr = "10.0.0.7" }, "http://localhost:8080/x", "http://localhost:8080/x", true, false},
		{"a caller on port 0", func(_ *SimulationConfig, tc *models.TestCase) { tc.ClientAddr = "10.0.0.7:0" }, "http://localhost:8080/x", "http://localhost:8080/x", true, false},
		{"an unspecified caller", func(_ *SimulationConfig, tc *models.TestCase) { tc.ClientAddr = "0.0.0.0:4000" }, "http://localhost:8080/x", "http://localhost:8080/x", true, false},
		{"test.port moved it", nil, "http://localhost:8080/x", "http://localhost:9090/x", true, false},
		{"gRPC moved", nil, "localhost:8080", "localhost:9090", false, false},
		{"a replaceWith rule", func(c *SimulationConfig, _ *models.TestCase) {
			c.URLReplacements = map[string]string{"localhost": "staging"}
		}, "http://localhost:8080/x", "http://staging:8080/x", true, false},
		// test.host: the loopback, by any name, or the recorded host goes
		// through the agent; a host the user named another machine with does
		// not.
		{"test.host 127.0.0.1", nil, "http://172.17.0.1:8080/x", "http://127.0.0.1:8080/x", true, true},
		{"test.host ::1", nil, "http://172.17.0.1:8080/x", "http://[::1]:8080/x", true, true},
		{"test.host LOCALHOST", nil, "http://172.17.0.1:8080/x", "http://LOCALHOST:8080/x", true, true},
		{"the recorded host, unmoved", nil, "http://172.17.0.1:8080/x", "http://172.17.0.1:8080/x", true, true},
		{"test.host another machine", nil, "http://localhost:8080/x", "http://app.internal:8080/x", true, false},
		{"test.host another address", nil, "http://localhost:8080/x", "http://10.1.2.3:8080/x", true, false},
		{"gRPC to another machine", nil, "localhost:8080", "app.internal:8080", false, false},
		{"gRPC to the recorded host", nil, "172.17.0.1:8080", "172.17.0.1:8080", false, true},
	} {
		t.Run(r.name, func(t *testing.T) {
			cfg, tc := base()
			if r.change != nil {
				r.change(&cfg, tc)
			}
			got := replayCallerDial(cfg, tc, r.original, r.target, tc.AppPort, r.isHTTP) != nil
			if got != r.through {
				t.Fatalf("through the agent: %v, want %v", got, r.through)
			}
		})
	}
	t.Run("KEPLOY_INGRESS_CLIENT_ADDR=off", func(t *testing.T) {
		t.Setenv(replaycaller.Env, "off")
		cfg, tc := base()
		if replayCallerDial(cfg, tc, "http://localhost:8080/x", "http://localhost:8080/x", tc.AppPort, true) != nil {
			t.Fatal("a test went through the agent with the naming of callers off")
		}
	})
}

// httpTestCase is a GET of path at the app at u, recorded from caller on the
// app's port.
func httpTestCase(u *url.URL, path, caller string, appPort uint16) *models.TestCase {
	return &models.TestCase{
		Name:       "tc",
		Kind:       models.HTTP,
		AppPort:    appPort,
		ClientAddr: caller,
		HTTPReq: models.HTTPReq{
			Method:     "GET",
			URL:        u.String() + path,
			Header:     map[string]string{},
			ProtoMajor: 1,
			ProtoMinor: 1,
		},
	}
}

// An HTTP test that recorded its caller is sent through the agent, which is
// handed a PROXY line naming that caller and the app's port, and the app's
// answer comes back as from the app; one that recorded none goes to the app
// directly, as before.
func TestAnHTTPTestIsSentThroughTheAgentWithItsCaller(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "hello "+r.URL.Path)
	}))
	defer app.Close()
	u, _ := url.Parse(app.URL)
	port := portOfAddr(t, u.Host)
	agent := startFakeReplayAgent(t, u.Host)

	resp, err := SimulateHTTP(context.Background(), httpTestCase(u, "/a", "10.0.0.7:4000", port), "set", zap.NewNop(), SimulationConfig{APITimeout: 10, ReplayCallerVia: agent.via})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Body != "hello /a" {
		t.Fatalf("the app answered %q", resp.Body)
	}
	want := "PROXY TCP4 10.0.0.7 127.0.0.1 4000 " + strconv.Itoa(int(port)) + "\r\n"
	if got := agent.seen(); len(got) != 1 || got[0] != want {
		t.Fatalf("the agent was sent %q, want one %q", got, want)
	}

	resp, err = SimulateHTTP(context.Background(), httpTestCase(u, "/b", "", port), "set", zap.NewNop(), SimulationConfig{APITimeout: 10, ReplayCallerVia: agent.via})
	if err != nil || resp.Body != "hello /b" {
		t.Fatalf("a test with no caller: %v, %+v", err, resp)
	}
	if got := agent.seen(); len(got) != 1 {
		t.Fatalf("a test with no recorded caller went through the agent: %q", got)
	}
}

// A refusal of the app's port the agent answers is re-sent as a refusal of a
// direct dial is: an app still starting is waited for, not failed.
func TestAnHTTPTestTheAgentFindsRefusedIsSentAgain(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "up")
	}))
	defer app.Close()
	u, _ := url.Parse(app.URL)
	port := portOfAddr(t, u.Host)
	agent := startFakeReplayAgent(t, u.Host)
	agent.refuse.Store(1)

	resp, err := SimulateHTTP(context.Background(), httpTestCase(u, "/", "10.0.0.7:4000", port), "set", zap.NewNop(), SimulationConfig{APITimeout: 10, ReplayCallerVia: agent.via})
	if err != nil || resp.Body != "up" {
		t.Fatalf("a test the agent first found refused: %v, %+v", err, resp)
	}
	if got := agent.seen(); len(got) != 2 {
		t.Fatalf("the agent was sent %d lines, want 2 (the refused one and its re-send)", len(got))
	}
}

// A test recorded over HTTP/2 in cleartext (h2c) goes through the agent too,
// with HTTP/2's prior knowledge on the connection the agent hands back.
func TestAnH2CTestIsSentThroughTheAgentWithItsCaller(t *testing.T) {
	var proto atomic.Int32
	app := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proto.Store(int32(r.ProtoMajor))
		_, _ = io.WriteString(w, "h2")
	}))
	app.Config.Protocols = new(http.Protocols)
	app.Config.Protocols.SetHTTP1(true)
	app.Config.Protocols.SetUnencryptedHTTP2(true)
	app.Start()
	defer app.Close()
	u, _ := url.Parse(app.URL)
	port := portOfAddr(t, u.Host)
	agent := startFakeReplayAgent(t, u.Host)

	tc := httpTestCase(u, "/", "[2001:db8::7]:4242", port)
	tc.HTTPReq.ProtoMajor, tc.HTTPReq.ProtoMinor = 2, 0
	resp, err := SimulateHTTP(context.Background(), tc, "set", zap.NewNop(), SimulationConfig{APITimeout: 10, ReplayCallerVia: agent.via})
	if err != nil || resp.Body != "h2" {
		t.Fatalf("an h2c test: %v, %+v", err, resp)
	}
	if proto.Load() != 2 {
		t.Fatalf("the app was asked over HTTP/%d, want HTTP/2", proto.Load())
	}
	want := "PROXY TCP6 2001:db8::7 ::1 4242 " + strconv.Itoa(int(port)) + "\r\n"
	if got := agent.seen(); len(got) != 1 || got[0] != want {
		t.Fatalf("the agent was sent %q, want one %q", got, want)
	}
}

// A gRPC test that recorded its caller is sent through the agent too.
func TestAGRPCTestIsSentThroughTheAgentWithItsCaller(t *testing.T) {
	addr := startStreamingServer(t, &streamingServer{respond: [][]byte{pbMsg("pong")}})
	port := portOfAddr(t, addr)
	agent := startFakeReplayAgent(t, addr)

	tc := grpcTestCase(addr, []models.GrpcLengthPrefixedMessage{{}})
	tc.AppPort, tc.ClientAddr = port, "10.0.0.7:4000"
	resp, err := SimulateGRPC(context.Background(), tc, "set", zap.NewNop(), SimulationConfig{APITimeout: 10, ReplayCallerVia: agent.via})
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.AllMessages(); len(got) != 1 || int(got[0].MessageLength) != len(pbMsg("pong")) {
		t.Fatalf("the app's answer did not come back through the agent: %+v", got)
	}
	want := "PROXY TCP4 10.0.0.7 127.0.0.1 4000 " + strconv.Itoa(int(port)) + "\r\n"
	if got := agent.seen(); len(got) != 1 || got[0] != want {
		t.Fatalf("the agent was sent %q, want one %q", got, want)
	}
}

// A test sent through the agent names the address its transport dialed as
// its peer, as a direct dial would: in Docker the app's port (8443 in the
// line) is published on another host port, and what the replayer keys by
// peer address (the TLS addresses that shook hands) must name that host
// port for a test sent through the agent and one sent directly alike.
func TestATestThroughTheAgentNamesTheAddressItWasSentToAsItsPeer(t *testing.T) {
	backend, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = backend.Close() }()
	go func() {
		for {
			c, err := backend.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	agent := startFakeReplayAgent(t, backend.Addr().String())
	u, _ := url.Parse("http://127.0.0.1:8443")
	tc := httpTestCase(u, "/", "10.0.0.7:4000", 8443)
	dial := replayCallerDial(SimulationConfig{ReplayCallerVia: agent.via}, tc, tc.HTTPReq.URL, tc.HTTPReq.URL, 8443, true)
	if dial == nil {
		t.Fatal("the test is not sent through the agent")
	}
	c, err := dial(context.Background(), "tcp", "127.0.0.1:32768") // the published port
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if got := c.RemoteAddr().String(); got != "127.0.0.1:32768" {
		t.Fatalf("the connection names %s as its peer, want the address it was sent to, 127.0.0.1:32768", got)
	}
	if got := agent.seen(); len(got) != 1 || got[0] != "PROXY TCP4 10.0.0.7 127.0.0.1 4000 8443\r\n" {
		t.Fatalf("the agent was sent %q, want the app's own port 8443 in the line", got)
	}
}

// A test sent through the agent carries the agent's credential
// (SimulationConfig.ReplayCallerAuth) on its auth line.
func TestATestThroughTheAgentCarriesTheAgentsCredential(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "up")
	}))
	defer app.Close()
	u, _ := url.Parse(app.URL)
	agent := startFakeReplayAgent(t, u.Host)
	resp, err := SimulateHTTP(context.Background(), httpTestCase(u, "/", "10.0.0.7:4000", portOfAddr(t, u.Host)), "set", zap.NewNop(),
		SimulationConfig{APITimeout: 10, ReplayCallerVia: agent.via, ReplayCallerAuth: "Bearer tok"})
	if err != nil || resp.Body != "up" {
		t.Fatalf("%v, %+v", err, resp)
	}
	agent.mu.Lock()
	defer agent.mu.Unlock()
	if len(agent.auths) != 1 || agent.auths[0] != "Bearer tok" {
		t.Fatalf("the agent was sent credentials %q, want [\"Bearer tok\"]", agent.auths)
	}
}

// fixedReach says every address on port unreachable is one the host cannot
// reach the app at, and every other one reachable.
type fixedReach struct{ unreachable uint16 }

func (r fixedReach) UnreachableAppPort(_ context.Context, _ string, port, _ uint16) string {
	if port == r.unreachable {
		return "the port is not published"
	}
	return ""
}

// A test sent to an address the host cannot reach the app at is dialed
// directly, as before this feature, and never through the agent: the agent,
// in the app's network namespace, would reach the app, and the test would
// pass where the user's own client cannot. A reachable one goes through the
// agent.
func TestATestTheHostCannotReachTheAppAtIsDialedDirectly(t *testing.T) {
	direct, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = direct.Close() }()
	accepted := make(chan struct{}, 4)
	go func() {
		for {
			c, err := direct.Accept()
			if err != nil {
				return
			}
			accepted <- struct{}{}
			_ = c.Close()
		}
	}()
	directPort := portOfAddr(t, direct.Addr().String())
	agent := startFakeReplayAgent(t, direct.Addr().String())
	u, _ := url.Parse("http://127.0.0.1:8080")
	tc := httpTestCase(u, "/", "10.0.0.7:4000", 8080)

	for _, r := range []struct {
		name    string
		reach   AppPortReachability
		through bool
	}{
		{"the host cannot reach it", fixedReach{unreachable: directPort}, false},
		{"the host reaches it", fixedReach{unreachable: 1}, true},
		{"no reachability check", nil, true},
	} {
		t.Run(r.name, func(t *testing.T) {
			before := len(agent.seen())
			cfg := SimulationConfig{ReplayCallerVia: agent.via, AppPortReachability: r.reach}
			dial := replayCallerDial(cfg, tc, tc.HTTPReq.URL, tc.HTTPReq.URL, 8080, true)
			if dial == nil {
				t.Fatal("no dial: the test is not one the agent could show its caller")
			}
			c, err := dial(context.Background(), "tcp", direct.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			_ = c.Close()
			select {
			case <-accepted:
			case <-time.After(5 * time.Second):
				t.Fatal("the app was not reached")
			}
			if got := len(agent.seen()) - before; (got == 1) != r.through {
				t.Fatalf("through the agent: %v (%d lines), want %v", got == 1, got, r.through)
			}
		})
	}
}
