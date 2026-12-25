package routes

import (
	"bytes"
	"context"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/containerkey"
	"go.keploy.io/server/v3/pkg/agent/netnames"
	syncmgr "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	httpclient "go.keploy.io/server/v3/pkg/platform/http"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils"
	"go.keploy.io/server/v3/utils/plaintcp/plaintcptest"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// grabPort binds an ephemeral port on the address the agent binds outside
// docker (agentBindAddr: loopback) and returns the listener (still holding the
// port), the numeric port, and that address. The hold is on that same address
// because on macOS a listener on every interface does not stop another from
// binding one address of its port (BSD's SO_REUSEADDR, which Go sets): a hold
// on ":0" left the agent's start there free to bind, and the row that waits on
// a held port to give up waited forever.
func grabPort(t *testing.T) (net.Listener, int, string) {
	t.Helper()
	ln, err := net.Listen("tcp", agentBindAddr(0, false))
	if err != nil {
		t.Fatalf("listen ephemeral: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	return ln, port, agentBindAddr(port, false)
}

// TestListenWithRetry_RecoversWhenPortFrees reproduces the couchbase-node flake:
// a previous session's agent still holds the published host port when this agent
// binds. The bind must not hard-fail — once the departing owner releases the
// port the retry acquires it.
func TestListenWithRetry_RecoversWhenPortFrees(t *testing.T) {
	holder, _, addr := grabPort(t)

	// Release the port shortly, mimicking the previous agent finishing teardown.
	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = holder.Close()
	}()

	ln, err := listenWithRetry(context.Background(), zap.NewNop(), addr, 5*time.Second, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("expected bind to recover after the port freed, got: %v", err)
	}
	_ = ln.Close()
}

// In docker the agent's HTTP listener is on every interface of its container,
// so it is plain TCP, never Go's default MPTCP.
func TestListenWithRetry_ListensPlainTCP(t *testing.T) {
	ln, err := listenWithRetry(context.Background(), zap.NewNop(), agentBindAddr(0, true), time.Second, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	plaintcptest.RequirePlainTCP(t, ln)
}

// TestListenWithRetry_GivesUpAfterBudget ensures the retry is bounded: a port
// that never frees fails after the budget rather than hanging forever.
func TestListenWithRetry_GivesUpAfterBudget(t *testing.T) {
	holder, _, addr := grabPort(t)
	defer func() { _ = holder.Close() }()

	start := time.Now()
	_, err := listenWithRetry(context.Background(), zap.NewNop(), addr, 300*time.Millisecond, 50*time.Millisecond)
	if err == nil {
		t.Fatal("expected an error when the port stays occupied past the budget")
	}
	if elapsed := time.Since(start); elapsed < 300*time.Millisecond {
		t.Fatalf("gave up before the budget elapsed: %v", elapsed)
	}
}

// TestListenWithRetry_HonorsContextCancel ensures a cancelled context unblocks
// the retry loop promptly instead of waiting out the budget.
func TestListenWithRetry_HonorsContextCancel(t *testing.T) {
	holder, _, addr := grabPort(t)
	defer func() { _ = holder.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	_, err := listenWithRetry(ctx, zap.NewNop(), addr, 10*time.Second, 50*time.Millisecond)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("did not honor cancel promptly: %v", elapsed)
	}
}

// TestListenWithRetry_ReturnsImmediatelyOnNonAddrInUse ensures the retry is
// strictly for "address already in use": any other listen error (here, an
// out-of-range port) surfaces at once and is never retried — the retry must not
// mask a genuine misconfiguration.
func TestListenWithRetry_ReturnsImmediatelyOnNonAddrInUse(t *testing.T) {
	start := time.Now()
	_, err := listenWithRetry(context.Background(), zap.NewNop(), "127.0.0.1:99999", 10*time.Second, time.Second)
	if err == nil {
		t.Fatal("expected an error for an invalid port")
	}
	if errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("an out-of-range port must not be classified as address-in-use: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("a non-address-in-use error must not be retried: took %v", elapsed)
	}
}

// TestAgentBindAddr_NativeModeIsLoopbackOnly guards the fix for the
// unauthenticated-agent-exposure report: native mode must never bind every
// interface, since /agent/pcap/keylog, /agent/stop, and /agent/storemocks
// have no auth and would otherwise be reachable by any local or
// network-adjacent process.
func TestAgentBindAddr_NativeModeIsLoopbackOnly(t *testing.T) {
	addr := agentBindAddr(12345, false)
	if !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Fatalf("native mode must bind loopback only, got addr %q", addr)
	}
}

// TestAgentBindAddrs_NeverWildcardAcrossModes verifies that the agent
// control-plane HTTP server NEVER binds wildcard 0.0.0.0 or [::] in any mode:
//   - native (!isDocker): 127.0.0.1 only
//   - docker --network host (isDocker && hostNetwork && podIP == ""): 127.0.0.1 only
//   - k8s hostNetwork: true (isDocker && hostNetwork && podIP != ""): 127.0.0.1 + podIP
//   - docker bridge / non-hostNetwork pod (isDocker && !hostNetwork): concrete interface IPs, never wildcard
func TestAgentBindAddrs_NeverWildcardAcrossModes(t *testing.T) {
	// 1. Native mode: loopback only (mandatory).
	native := agentBindAddrs(false, false, "")
	if len(native) != 1 || native[0].addr.String() != "127.0.0.1" || !native[0].mandatory {
		t.Fatalf("native mode = %v, want [127.0.0.1(mandatory)]", native)
	}

	// 2. docker --network host: loopback only (mandatory).
	dockerHost := agentBindAddrs(true, true, "")
	if len(dockerHost) != 1 || dockerHost[0].addr.String() != "127.0.0.1" || !dockerHost[0].mandatory {
		t.Fatalf("docker --network host = %v, want [127.0.0.1(mandatory)]", dockerHost)
	}

	// 3. k8s hostNetwork: true with KEPLOY_POD_IP: 127.0.0.1 + podIP only (both mandatory).
	k8sHost := agentBindAddrs(true, true, "10.244.0.15")
	if len(k8sHost) != 2 || k8sHost[0].addr.String() != "127.0.0.1" || !k8sHost[0].mandatory || k8sHost[1].addr.String() != "10.244.0.15" || !k8sHost[1].mandatory {
		t.Fatalf("k8s hostNetwork = %v, want [127.0.0.1(mandatory) 10.244.0.15(mandatory)]", k8sHost)
	}

	// 4. Docker bridge: concrete IPs including 127.0.0.1 and podIP, never wildcard.
	bridge := agentBindAddrs(true, false, "172.17.0.2")
	if len(bridge) < 2 || bridge[0].addr.String() != "127.0.0.1" || !bridge[0].mandatory {
		t.Fatalf("docker bridge = %v, want at least [127.0.0.1(mandatory), 172.17.0.2(mandatory)]", bridge)
	}
	for _, a := range bridge {
		if !a.addr.IsValid() || a.addr.Addr().IsUnspecified() {
			t.Fatalf("docker bridge returned unspecified/invalid bind addr: %v", a)
		}
	}

	// Primary agentBindAddr in docker mode is a concrete IP:port, never ":port".
	addr := agentBindAddr(12345, true)
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("agentBindAddr(12345, true) = %q, invalid listen address: %v", addr, err)
	}
	if port != "12345" {
		t.Errorf("agentBindAddr(12345, true) = %q, want port 12345", addr)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		t.Errorf("agentBindAddr(12345, true) = %q must never be wildcard", addr)
	}
}

// TestAgentBindAddrs_SkipsDownLoopbackAndLinkLocalInterfaces verifies that
// container interface enumeration only considers UP non-loopback interfaces and
// filters out link-local (IPv4 169.254.0.0/16 and IPv6 fe80::/10) and multicast
// addresses while keeping UP unicast interface addresses optional and explicit
// 127.0.0.1 / KEPLOY_POD_IP mandatory.
func TestAgentBindAddrs_SkipsDownLoopbackAndLinkLocalInterfaces(t *testing.T) {
	origListInterfaces := listInterfaces
	t.Cleanup(func() { listInterfaces = origListInterfaces })

	listInterfaces = func() ([]netInterface, error) {
		return []netInterface{
			{
				// Simulates a DOWN interface such as kube-ipvs0 holding ClusterIPs.
				flags: 0,
				addrs: []net.Addr{
					&net.IPNet{IP: net.ParseIP("10.96.0.1"), Mask: net.CIDRMask(32, 32)},
					&net.IPNet{IP: net.ParseIP("2001:db8:dead::1"), Mask: net.CIDRMask(64, 128)},
				},
			},
			{
				// Loopback interface must not add ::1 or duplicate 127.0.0.1.
				flags: net.FlagUp | net.FlagLoopback,
				addrs: []net.Addr{
					&net.IPNet{IP: net.ParseIP("127.0.0.1"), Mask: net.CIDRMask(8, 32)},
					&net.IPNet{IP: net.ParseIP("::1"), Mask: net.CIDRMask(128, 128)},
				},
			},
			{
				// UP non-loopback interface with link-local, multicast, and valid unicast IPs.
				flags: net.FlagUp,
				addrs: []net.Addr{
					&net.IPNet{IP: net.ParseIP("169.254.1.2"), Mask: net.CIDRMask(16, 32)},
					&net.IPNet{IP: net.ParseIP("fe80::1"), Mask: net.CIDRMask(64, 128)},
					&net.IPNet{IP: net.ParseIP("224.0.0.1"), Mask: net.CIDRMask(32, 32)},
					&net.IPNet{IP: net.ParseIP("172.17.0.2"), Mask: net.CIDRMask(16, 32)},
					&net.IPNet{IP: net.ParseIP("fd00::2"), Mask: net.CIDRMask(64, 128)},
				},
			},
		}, nil
	}

	got := agentBindAddrs(true, false, "")
	want := []struct {
		ip        string
		mandatory bool
	}{
		{"127.0.0.1", true},
		{"172.17.0.2", false},
		{"fd00::2", false},
	}
	if len(got) != len(want) {
		t.Fatalf("agentBindAddrs(true, false, \"\") = %v, want %v", got, want)
	}
	for i, w := range want {
		if got[i].addr.String() != w.ip || got[i].mandatory != w.mandatory {
			t.Fatalf("target[%d] = {%s mandatory=%v}, want {%s mandatory=%v}",
				i, got[i].addr, got[i].mandatory, w.ip, w.mandatory)
		}
	}

	// When KEPLOY_POD_IP matches an interface IP, it stays deduplicated and mandatory.
	withPod := agentBindAddrs(true, false, "172.17.0.2")
	wantWithPod := []struct {
		ip        string
		mandatory bool
	}{
		{"127.0.0.1", true},
		{"172.17.0.2", true},
		{"fd00::2", false},
	}
	if len(withPod) != len(wantWithPod) {
		t.Fatalf("agentBindAddrs(true, false, \"172.17.0.2\") = %v, want %v", withPod, wantWithPod)
	}
	for i, w := range wantWithPod {
		if withPod[i].addr.String() != w.ip || withPod[i].mandatory != w.mandatory {
			t.Fatalf("withPod[%d] = {%s mandatory=%v}, want {%s mandatory=%v}",
				i, withPod[i].addr, withPod[i].mandatory, w.ip, w.mandatory)
		}
	}
}

// TestStartAgentServer_ServesAfterTransientPortConflict is the end-to-end proof:
// the agent HTTP server starts while the port is still held, and begins serving
// once it frees — exactly the previous-session-teardown race from CI.
func TestStartAgentServer_ServesAfterTransientPortConflict(t *testing.T) {
	holder, port, _ := grabPort(t)

	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	ctx, cancel := context.WithCancel(context.Background())

	// Release the port after the server has already started retrying.
	go func() {
		time.Sleep(400 * time.Millisecond)
		_ = holder.Close()
	}()

	serverDone := make(chan struct{})
	defer func() {
		cancel()
		<-serverDone
	}()
	go func() {
		defer close(serverDone)
		StartAgentServer(ctx, zap.NewNop(), port, false, handler)
	}()

	url := fmt.Sprintf("http://127.0.0.1:%d/", port)
	client := &http.Client{Timeout: 500 * time.Millisecond}

	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := client.Get(url)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return // server recovered and is serving
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent HTTP server never started serving after the port freed (last err: %v)", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestNewAgentHTTPServer_BoundsIdleClientsWithoutCuttingStreams pins the two
// halves of the server's timeout policy. /agent/pcap/keylog and
// /agent/pcap/traffic hold one response open for a whole recording, so a
// ReadTimeout or WriteTimeout would cut them mid-stream; and without
// ReadHeaderTimeout a client that opens a connection and never finishes its
// request holds a goroutine forever on a port any local process can reach.
// Neither shows up in a test of a working flow: the streams are only cut after
// the timeout, and the slow client only costs a goroutine.
func TestNewAgentHTTPServer_BoundsIdleClientsWithoutCuttingStreams(t *testing.T) {
	srv := newAgentHTTPServer(http.NotFoundHandler())

	if srv.ReadTimeout != 0 || srv.WriteTimeout != 0 {
		t.Errorf("ReadTimeout=%v WriteTimeout=%v: either cuts the long-lived pcap and keylog streams mid-session",
			srv.ReadTimeout, srv.WriteTimeout)
	}
	if srv.ReadHeaderTimeout <= 0 {
		t.Error("no ReadHeaderTimeout: a client that never finishes its request line holds a goroutine indefinitely")
	}
	if srv.IdleTimeout <= 0 {
		t.Error("no IdleTimeout: a keep-alive connection that goes quiet is held indefinitely")
	}
}

// A server that cannot bind for a reason a fresh start would meet again (here,
// a port no TCP address has) fails the agent's start, reported at once: the
// agent lives on without its server, and nothing else would say so. Run in a
// process of its own: the start's report is the process's.
func TestABindThatFailsForGoodFailsTheStart(t *testing.T) {
	if os.Getenv(bootChildEnv) != "1" {
		if out, err := runTestChild(t, "TestABindThatFailsForGoodFailsTheStart", []string{bootChildEnv + "=1"}); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	path := filepath.Join(t.TempDir(), utils.BootProgressFileName)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The reporter writes into the test's temp dir until it has seen ctx end:
	// it is waited for before that dir is removed.
	reported := utils.ReportBootProgress(ctx, zap.NewNop(), path)
	t.Cleanup(func() { cancel(); <-reported })
	StartAgentServer(ctx, zap.NewNop(), 70000, false, http.NotFoundHandler()) // returns: no listener
	deadline := time.Now().Add(30 * time.Second)
	for {
		if b, err := os.ReadFile(path); err == nil {
			if p, err := utils.ParseBootProgress(b); err == nil && p.Failed {
				if p.Ready || !strings.Contains(p.Failure, "127.0.0.1:70000") {
					t.Fatalf("report %+v; want the bind's failure, not ready", p)
				}
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("a bind that failed for good did not fail the start")
		}
		time.Sleep(time.Millisecond)
	}
}

// A port still held when the bind's retries run out is no failure of the
// agent's start: a fresh start (the CLI's retry, on ports of its own) would not
// meet it again. The start, taking no step while it waited, is left to the
// CLI to give up on as stalled, which retries. Run in a process of its own:
// the start's report is the process's.
func TestABindToAPortStillHeldDoesNotFailTheStart(t *testing.T) {
	if os.Getenv(bootChildEnv) != "1" {
		// Its own timeout: a start that bound the port after all serves
		// forever, and must fail this row, not the package's whole run. The
		// child ends with this test however the test ends (startTestChild).
		if out, err := runTestChild(t, "TestABindToAPortStillHeldDoesNotFailTheStart", []string{bootChildEnv + "=1"}, "-test.timeout=2m"); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	held, port, _ := grabPort(t)
	defer held.Close()
	budget, interval := bindRetryBudget, bindRetryInterval
	bindRetryBudget, bindRetryInterval = 300*time.Millisecond, 20*time.Millisecond
	defer func() { bindRetryBudget, bindRetryInterval = budget, interval }()
	StartAgentServer(context.Background(), zap.NewNop(), port, false, http.NotFoundHandler()) // returns: the port stays held
	select {
	case <-utils.BootOver():
		t.Fatal("a port still held when the bind's retries ran out failed (or ended) the agent's start")
	default:
	}
}

// Under the proven switch the line the agent's HTTP server logs as it starts
// names the agent process as its answers do (processInstance,
// models.AgentInstanceHeader) and its pid, so the two processes a verdict
// names when the agent was started again ("agent process X, then Y") can be
// matched to the agent's starts in its log. With the switch off the line is
// as it was, its address alone.
func TestTheServersStartLineNamesTheAgentProcessUnderTheSwitch(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		t.Run(provenswitch.Env+"="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			// A port held and a context already done: the server logs its
			// start, finds the port taken and gives up at once, failing no
			// start (the context ended it).
			holder, port, _ := grabPort(t)
			defer holder.Close()
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			core, logs := observer.New(zap.InfoLevel)
			StartAgentServer(ctx, zap.New(core), port, false, http.NotFoundHandler())

			starts := logs.FilterMessage("Starting Agent's HTTP server").All()
			if len(starts) != 1 {
				t.Fatalf("%d start lines, want 1: %v", len(starts), logs.All())
			}
			got := starts[0].ContextMap()
			want := map[string]any{"addr": agentBindAddr(port, false)}
			if proven == "1" {
				want["agent process"] = processInstance
				want["pid"] = int64(os.Getpid())
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("start line's fields %v, want %v", got, want)
			}
		})
	}
	if processInstance == "" {
		t.Fatal("the agent process has no instance")
	}
}

// waitAgentServerListening waits until StartAgentServer has bound 127.0.0.1:port.
func waitAgentServerListening(t *testing.T, port int) {
	t.Helper()
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent HTTP server never started listening on %s (last err: %v)", addr, err)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// TestStartAgentServer_CancelsLongLivedHandlersOnShutdown reproduces the
// SIGTERM shutdown timeout seen when a long-lived stream (such as
// GET /agent/dns/names/ask held open by a live CLI process during compose
// teardown) stays open while the agent stops. Cancelling StartAgentServer's
// ctx must cancel active request contexts before Shutdown so those handlers
// exit promptly and Shutdown completes without hitting its 10s deadline.
func TestStartAgentServer_CancelsLongLivedHandlersOnShutdown(t *testing.T) {
	cases := []struct {
		name  string
		build func(entered, exited chan struct{}) http.Handler
		path  string
	}{
		{
			name: "streaming handler blocked on r.Context().Done()",
			path: "/stream",
			build: func(entered, exited chan struct{}) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/x-ndjson")
					w.WriteHeader(http.StatusOK)
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
					close(entered)
					defer close(exited)
					<-r.Context().Done()
				})
			},
		},
		{
			name: "real HandleNetworkNamesAsk (/agent/dns/names/ask)",
			path: "/agent/dns/names/ask?after=0",
			build: func(entered, exited chan struct{}) http.Handler {
				agent := &Agent{netNames: netnames.New()}
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					close(entered)
					defer close(exited)
					agent.HandleNetworkNamesAsk(w, r)
				})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			holder, port, _ := grabPort(t)
			_ = holder.Close()

			entered := make(chan struct{})
			exited := make(chan struct{})
			core, logs := observer.New(zap.InfoLevel)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			serverDone := make(chan struct{})
			go func() {
				defer close(serverDone)
				StartAgentServer(ctx, zap.New(core), port, false, tc.build(entered, exited))
			}()

			waitAgentServerListening(t, port)

			// Client opens the long-lived stream and intentionally keeps the TCP
			// connection open while the agent receives SIGTERM (ctx cancel).
			tr := &http.Transport{}
			t.Cleanup(tr.CloseIdleConnections)
			client := &http.Client{Transport: tr}
			resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, tc.path))
			if err != nil {
				t.Fatalf("GET %s: %v", tc.path, err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}

			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("handler never entered")
			}

			cancel()

			select {
			case <-exited:
			case <-time.After(2 * time.Second):
				t.Fatal("long-lived handler did not exit via r.Context().Done() on shutdown")
			}

			select {
			case <-serverDone:
			case <-time.After(2 * time.Second):
				t.Fatal("StartAgentServer did not return promptly after handler exited")
			}

			if errs := logs.FilterLevelExact(zap.ErrorLevel).All(); len(errs) != 0 {
				t.Fatalf("unexpected error logs on clean shutdown: %v", errs)
			}
		})
	}
}

// TestStartAgentServer_StopHandlerCompletesResponseOnShutdown verifies that a
// handler mimicking POST /agent/stop (which cancels the server ctx synchronously
// and then writes its 200 OK response) still delivers its full response before
// Shutdown finishes.
func TestStartAgentServer_StopHandlerCompletesResponseOnShutdown(t *testing.T) {
	holder, port, _ := grabPort(t)
	_ = holder.Close()

	core, logs := observer.New(zap.InfoLevel)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	reqCancelled := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		// Deterministically wait until the shutdown goroutine cancels active
		// request contexts before writing the response, proving POST /agent/stop
		// still delivers its full 200 OK reply during Shutdown.
		select {
		case <-r.Context().Done():
			close(reqCancelled)
		case <-time.After(2 * time.Second):
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("Agent stopped successfully\n"))
	})

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		StartAgentServer(ctx, zap.New(core), port, false, handler)
	}()

	waitAgentServerListening(t, port)

	resp, err := (&http.Client{Timeout: 5 * time.Second}).Post(
		fmt.Sprintf("http://127.0.0.1:%d/agent/stop", port),
		"application/json",
		nil,
	)
	if err != nil {
		t.Fatalf("POST /agent/stop: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	select {
	case <-reqCancelled:
	default:
		t.Fatal("handler did not observe r.Context().Done() before writing /agent/stop reply")
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read /agent/stop body: %v", err)
	}
	if resp.StatusCode != http.StatusOK || string(body) != "Agent stopped successfully\n" {
		t.Fatalf("got status=%d body=%q, want 200 \"Agent stopped successfully\\n\"", resp.StatusCode, string(body))
	}

	select {
	case <-serverDone:
	case <-time.After(2 * time.Second):
		t.Fatal("StartAgentServer did not return after /agent/stop completed")
	}

	if errs := logs.FilterLevelExact(zap.ErrorLevel).All(); len(errs) != 0 {
		t.Fatalf("unexpected error logs on /agent/stop shutdown: %v", errs)
	}
}

// TestStartAgentServer_ShutdownTimeoutLogsErrorAndForceCloses verifies that
// when a misbehaving handler ignores r.Context().Done(), StartAgentServer
// logs the shutdown timeout error after shutdownTimeout and force-closes the
// stalled connection via srv.Close() instead of leaking it.
func TestStartAgentServer_ShutdownTimeoutLogsErrorAndForceCloses(t *testing.T) {
	orig := shutdownTimeout
	shutdownTimeout = 150 * time.Millisecond
	t.Cleanup(func() { shutdownTimeout = orig })

	holder, port, _ := grabPort(t)
	_ = holder.Close()

	entered := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		close(entered)
		// Deliberately ignore r.Context().Done() to exercise the timeout + Close fallback.
		<-release
	})

	core, logs := observer.New(zap.InfoLevel)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		StartAgentServer(ctx, zap.New(core), port, false, handler)
	}()

	waitAgentServerListening(t, port)

	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	client := &http.Client{Transport: tr}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/stuck", port))
	if err != nil {
		t.Fatalf("GET /stuck: %v", err)
	}

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		_ = resp.Body.Close()
		t.Fatal("stuck handler never entered")
	}

	cancel()

	select {
	case <-serverDone:
	case <-time.After(2 * time.Second):
		_ = resp.Body.Close()
		t.Fatal("StartAgentServer did not return after shutdownTimeout expired")
	}

	errs := logs.FilterMessageSnippet("HTTP server shutdown did not complete").All()
	if len(errs) != 1 {
		_ = resp.Body.Close()
		t.Fatalf("got %d shutdown timeout error logs, want 1: %v", len(errs), logs.All())
	}

	// Because srv.Close() force-closed the stalled connection, reading from the
	// open response body must unblock promptly rather than hanging forever.
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		_, _ = io.ReadAll(resp.Body)
	}()
	select {
	case <-readDone:
		_ = resp.Body.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("client response body stayed open after shutdown timeout; expected srv.Close() to close it")
	}
}

// TestStartAgentServer_UnheldFrameStreamsDrainAndEmitEndMarkerOnShutdown proves
// that cancelling StartAgentServer's ctx never cuts unheld recording frame
// streams (HandleOutgoing, HandleMappings, HandleIncoming) prematurely:
//   - open unheld frame streams stay alive until their producer closes the
//     channel (including teardown-tail mocks handed over >2s after cancel),
//     bounded by shutdownTimeout - frameStreamDrainMargin;
//   - when the producer never closes its channel (such as HandleMappings),
//     reaching shutdownTimeout - frameStreamDrainMargin closes lc.frameEnding
//     so the stream drains, emits its end marker, and Shutdown completes
//     cleanly with zero error logs;
//   - lc.frameEnding closes unconditionally before cancelReqs() even when no
//     frame stream was active at the initial check;
//   - non-capture long-polls such as /agent/dns/names/ask still exit
//     immediately on shutdown even while an unheld frame stream is open.
func TestStartAgentServer_UnheldFrameStreamsDrainAndEmitEndMarkerOnShutdown(t *testing.T) {
	t.Run("HandleOutgoing drains buffered and post-cancel mocks then emits StreamEndKind", func(t *testing.T) {
		origTimeout, origMargin := shutdownTimeout, frameStreamDrainMargin
		shutdownTimeout, frameStreamDrainMargin = 1400*time.Millisecond, 700*time.Millisecond
		t.Cleanup(func() {
			shutdownTimeout, frameStreamDrainMargin = origTimeout, origMargin
		})

		holder, port, _ := grabPort(t)
		_ = holder.Close()

		mocks := make(chan *models.Mock, 16)
		mocks <- &models.Mock{Name: "buffered-before-stop", Kind: models.HTTP}

		a := &Agent{logger: zap.NewNop(), svc: streamsSvc{mocks: mocks}}
		core, logs := observer.New(zap.InfoLevel)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		serverDone := make(chan struct{})
		go func() {
			defer close(serverDone)
			StartAgentServer(ctx, zap.New(core), port, false, http.HandlerFunc(a.HandleOutgoing))
		}()
		waitAgentServerListening(t, port)

		tr := &http.Transport{}
		t.Cleanup(tr.CloseIdleConnections)
		resp, err := (&http.Client{Transport: tr}).Post(
			fmt.Sprintf("http://127.0.0.1:%d/agent/outgoing", port),
			"application/json",
			strings.NewReader("{}"),
		)
		if err != nil {
			t.Fatalf("POST /agent/outgoing: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		type outRes struct {
			names    []string
			sawEnd   bool
			endedErr error
		}
		got := make(chan outRes, 1)
		go func() {
			dec := gob.NewDecoder(resp.Body)
			var res outRes
			for {
				var m models.Mock
				if derr := dec.Decode(&m); derr != nil {
					if !errors.Is(derr, io.EOF) {
						res.endedErr = derr
					}
					got <- res
					return
				}
				if m.Kind == models.StreamEndKind {
					res.sawEnd = true
					continue
				}
				res.names = append(res.names, m.Name)
			}
		}()

		cancel() // SIGTERM to an unheld agent; mocks channel is never closed
		time.Sleep(50 * time.Millisecond)
		mocks <- &models.Mock{Name: "flushed-at-teardown", Kind: models.HTTP}

		select {
		case res := <-got:
			if res.endedErr != nil {
				t.Fatalf("outgoing decode error: %v", res.endedErr)
			}
			want := []string{"buffered-before-stop", "flushed-at-teardown"}
			if !reflect.DeepEqual(res.names, want) {
				t.Fatalf("received mocks %v, want %v", res.names, want)
			}
			if !res.sawEnd {
				t.Fatal("expected models.StreamEndKind end marker before stream EOF")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("outgoing stream never ended on shutdown")
		}

		select {
		case <-serverDone:
		case <-time.After(2 * time.Second):
			t.Fatal("StartAgentServer did not return after outgoing stream ended")
		}
		if errs := logs.FilterLevelExact(zap.ErrorLevel).All(); len(errs) != 0 {
			t.Fatalf("unexpected error logs: %v", errs)
		}
	})

	t.Run("HandleOutgoing delivers post-cancel mock and exits early when producer closes channel", func(t *testing.T) {
		holder, port, _ := grabPort(t)
		_ = holder.Close()

		mocks := make(chan *models.Mock, 16)
		a := &Agent{logger: zap.NewNop(), svc: streamsSvc{mocks: mocks}}
		core, logs := observer.New(zap.InfoLevel)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		serverDone := make(chan struct{})
		go func() {
			defer close(serverDone)
			StartAgentServer(ctx, zap.New(core), port, false, http.HandlerFunc(a.HandleOutgoing))
		}()
		waitAgentServerListening(t, port)

		tr := &http.Transport{}
		t.Cleanup(tr.CloseIdleConnections)
		resp, err := (&http.Client{Transport: tr}).Post(
			fmt.Sprintf("http://127.0.0.1:%d/agent/outgoing", port),
			"application/json",
			strings.NewReader("{}"),
		)
		if err != nil {
			t.Fatalf("POST /agent/outgoing: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		got := make(chan []string, 1)
		go func() {
			dec := gob.NewDecoder(resp.Body)
			var names []string
			for {
				var m models.Mock
				if derr := dec.Decode(&m); derr != nil {
					got <- names
					return
				}
				names = append(names, m.Name)
			}
		}()

		cancel()
		time.Sleep(50 * time.Millisecond)
		mocks <- &models.Mock{Name: "flushed-at-teardown", Kind: models.HTTP}
		time.Sleep(50 * time.Millisecond)
		close(mocks)

		select {
		case names := <-got:
			if !reflect.DeepEqual(names, []string{"flushed-at-teardown"}) {
				t.Fatalf("received mocks %v, want [flushed-at-teardown]", names)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("outgoing stream never ended after producer closed channel")
		}

		// Should exit well before the default 9s frame wait budget because the
		// producer closed the channel and the stream finished naturally.
		select {
		case <-serverDone:
		case <-time.After(1 * time.Second):
			t.Fatal("StartAgentServer waited out frame wait budget after stream already closed")
		}
		if errs := logs.FilterLevelExact(zap.ErrorLevel).All(); len(errs) != 0 {
			t.Fatalf("unexpected error logs: %v", errs)
		}
	})

	t.Run("HandleOutgoing delivers late teardown mock 2.5s after cancel under default shutdown budget", func(t *testing.T) {
		holder, port, _ := grabPort(t)
		_ = holder.Close()

		mocks := make(chan *models.Mock, 16)
		a := &Agent{logger: zap.NewNop(), svc: streamsSvc{mocks: mocks}}
		core, logs := observer.New(zap.InfoLevel)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		serverDone := make(chan struct{})
		go func() {
			defer close(serverDone)
			StartAgentServer(ctx, zap.New(core), port, false, http.HandlerFunc(a.HandleOutgoing))
		}()
		waitAgentServerListening(t, port)

		tr := &http.Transport{}
		t.Cleanup(tr.CloseIdleConnections)
		resp, err := (&http.Client{Transport: tr}).Post(
			fmt.Sprintf("http://127.0.0.1:%d/agent/outgoing", port),
			"application/json",
			strings.NewReader("{}"),
		)
		if err != nil {
			t.Fatalf("POST /agent/outgoing: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		type outRes struct {
			names    []string
			endedErr error
		}
		got := make(chan outRes, 1)
		go func() {
			dec := gob.NewDecoder(resp.Body)
			var res outRes
			for {
				var m models.Mock
				if derr := dec.Decode(&m); derr != nil {
					if !errors.Is(derr, io.EOF) {
						res.endedErr = derr
					}
					got <- res
					return
				}
				if m.Kind != models.StreamEndKind {
					res.names = append(res.names, m.Name)
				}
			}
		}()

		cancel()
		time.Sleep(2500 * time.Millisecond)
		mocks <- &models.Mock{Name: "parser-finished-in-drainGrace", Kind: models.HTTP}
		time.Sleep(200 * time.Millisecond)
		close(mocks)

		select {
		case res := <-got:
			if res.endedErr != nil {
				t.Fatalf("outgoing decode error: %v", res.endedErr)
			}
			want := []string{"parser-finished-in-drainGrace"}
			if !reflect.DeepEqual(res.names, want) {
				t.Fatalf("received non-marker mocks %v, want %v", res.names, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("outgoing stream never ended after late teardown mock")
		}

		// Producer closed mocks well before the 9s frame wait budget, so
		// StartAgentServer must return promptly.
		select {
		case <-serverDone:
		case <-time.After(2 * time.Second):
			t.Fatal("StartAgentServer did not return promptly after late teardown mock stream closed")
		}
		if errs := logs.FilterLevelExact(zap.ErrorLevel).All(); len(errs) != 0 {
			t.Fatalf("unexpected error logs: %v", errs)
		}
	})

	t.Run("HandleMappings drains buffered and post-cancel mappings then emits StreamEnd", func(t *testing.T) {
		origTimeout, origMargin := shutdownTimeout, frameStreamDrainMargin
		shutdownTimeout, frameStreamDrainMargin = 1400*time.Millisecond, 700*time.Millisecond
		t.Cleanup(func() {
			shutdownTimeout, frameStreamDrainMargin = origTimeout, origMargin
		})

		holder, port, _ := grabPort(t)
		_ = holder.Close()

		maps := make(chan models.TestMockMapping, 16)
		maps <- models.TestMockMapping{TestName: "buffered-map"}

		a := &Agent{logger: zap.NewNop(), svc: streamsSvc{maps: maps}}
		core, logs := observer.New(zap.InfoLevel)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		serverDone := make(chan struct{})
		go func() {
			defer close(serverDone)
			StartAgentServer(ctx, zap.New(core), port, false, http.HandlerFunc(a.HandleMappings))
		}()
		waitAgentServerListening(t, port)

		tr := &http.Transport{}
		t.Cleanup(tr.CloseIdleConnections)
		resp, err := (&http.Client{Transport: tr}).Post(
			fmt.Sprintf("http://127.0.0.1:%d/agent/mappings", port),
			"application/json",
			nil,
		)
		if err != nil {
			t.Fatalf("POST /agent/mappings: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		type mapRes struct {
			names    []string
			sawEnd   bool
			endedErr error
		}
		got := make(chan mapRes, 1)
		go func() {
			dec := json.NewDecoder(resp.Body)
			var res mapRes
			for {
				var m models.TestMockMapping
				if derr := dec.Decode(&m); derr != nil {
					if !errors.Is(derr, io.EOF) {
						res.endedErr = derr
					}
					got <- res
					return
				}
				if m.StreamEnd {
					res.sawEnd = true
					continue
				}
				res.names = append(res.names, m.TestName)
			}
		}()

		cancel()
		time.Sleep(50 * time.Millisecond)
		maps <- models.TestMockMapping{TestName: "flushed-map"}

		select {
		case res := <-got:
			if res.endedErr != nil {
				t.Fatalf("mappings decode error: %v", res.endedErr)
			}
			want := []string{"buffered-map", "flushed-map"}
			if !reflect.DeepEqual(res.names, want) {
				t.Fatalf("received mappings %v, want %v", res.names, want)
			}
			if !res.sawEnd {
				t.Fatal("expected TestMockMapping{StreamEnd: true} marker before EOF")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("mappings stream never ended on shutdown")
		}

		select {
		case <-serverDone:
		case <-time.After(2 * time.Second):
			t.Fatal("StartAgentServer did not return after mappings stream ended")
		}
		if errs := logs.FilterLevelExact(zap.ErrorLevel).All(); len(errs) != 0 {
			t.Fatalf("unexpected error logs: %v", errs)
		}
	})

	t.Run("HandleIncoming drains buffered and post-cancel test cases then emits StreamEndPart", func(t *testing.T) {
		origTimeout, origMargin := shutdownTimeout, frameStreamDrainMargin
		shutdownTimeout, frameStreamDrainMargin = 1400*time.Millisecond, 700*time.Millisecond
		t.Cleanup(func() {
			shutdownTimeout, frameStreamDrainMargin = origTimeout, origMargin
		})

		origWM := syncmgr.Get().Watermark()
		syncmgr.Get().SetWatermark(nil)
		t.Cleanup(func() { syncmgr.Get().SetWatermark(origWM) })

		holder, port, _ := grabPort(t)
		_ = holder.Close()

		tcs := make(chan *models.TestCase, 16)
		tcs <- windowedNow("buffered-tc")

		a := &Agent{logger: zap.NewNop(), svc: streamsSvc{tc: tcs}}
		core, logs := observer.New(zap.InfoLevel)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		serverDone := make(chan struct{})
		go func() {
			defer close(serverDone)
			StartAgentServer(ctx, zap.New(core), port, false, http.HandlerFunc(a.HandleIncoming))
		}()
		waitAgentServerListening(t, port)

		tr := &http.Transport{}
		t.Cleanup(tr.CloseIdleConnections)
		resp, err := (&http.Client{Transport: tr}).Post(
			fmt.Sprintf("http://127.0.0.1:%d/agent/incoming", port),
			"application/json",
			strings.NewReader("{}"),
		)
		if err != nil {
			t.Fatalf("POST /agent/incoming: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		_, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if err != nil {
			t.Fatalf("parse incoming Content-Type: %v", err)
		}
		mr := multipart.NewReader(resp.Body, params["boundary"])

		type inRes struct {
			names    []string
			summary  *models.StreamEndSummary
			endedErr error
		}
		got := make(chan inRes, 1)
		go func() {
			var res inRes
			for {
				part, perr := mr.NextPart()
				if perr != nil {
					if !errors.Is(perr, io.EOF) {
						res.endedErr = perr
					}
					got <- res
					return
				}
				switch part.FormName() {
				case models.StreamEndPart:
					var s models.StreamEndSummary
					if derr := json.NewDecoder(part).Decode(&s); derr != nil {
						res.endedErr = derr
						got <- res
						return
					}
					res.summary = &s
				case "metadata":
					var tc models.TestCase
					if derr := json.NewDecoder(part).Decode(&tc); derr != nil {
						res.endedErr = derr
						got <- res
						return
					}
					res.names = append(res.names, tc.Name)
				}
				_ = part.Close()
			}
		}()

		cancel()
		time.Sleep(50 * time.Millisecond)
		tcs <- windowedNow("flushed-tc")

		select {
		case res := <-got:
			if res.endedErr != nil {
				t.Fatalf("incoming multipart read error: %v", res.endedErr)
			}
			want := []string{"buffered-tc", "flushed-tc"}
			if !reflect.DeepEqual(res.names, want) {
				t.Fatalf("received test cases %v, want %v", res.names, want)
			}
			if res.summary == nil || res.summary.TestCasesSent != 2 {
				t.Fatalf("expected StreamEndSummary with TestCasesSent=2, got %+v", res.summary)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("incoming stream never ended on shutdown")
		}

		select {
		case <-serverDone:
		case <-time.After(2 * time.Second):
			t.Fatal("StartAgentServer did not return after incoming stream ended")
		}
		if errs := logs.FilterLevelExact(zap.ErrorLevel).All(); len(errs) != 0 {
			t.Fatalf("unexpected error logs: %v", errs)
		}
	})

	t.Run("HandleIncoming with closed tc and unsettled hold exits cleanly on shutdownEnding", func(t *testing.T) {
		origTimeout, origMargin := shutdownTimeout, frameStreamDrainMargin
		shutdownTimeout, frameStreamDrainMargin = 1400*time.Millisecond, 700*time.Millisecond
		t.Cleanup(func() {
			shutdownTimeout, frameStreamDrainMargin = origTimeout, origMargin
		})

		origWM := syncmgr.Get().Watermark()
		syncmgr.Get().SetWatermark(neverSettledWatermark{})
		t.Cleanup(func() { syncmgr.Get().SetWatermark(origWM) })

		holder, port, _ := grabPort(t)
		_ = holder.Close()

		tcs := make(chan *models.TestCase, 4)
		tcs <- windowedNow("unsettled-tc")
		close(tcs)

		a := &Agent{logger: zap.NewNop(), svc: streamsSvc{tc: tcs}}
		core, logs := observer.New(zap.InfoLevel)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		serverDone := make(chan struct{})
		go func() {
			defer close(serverDone)
			StartAgentServer(ctx, zap.New(core), port, false, http.HandlerFunc(a.HandleIncoming))
		}()
		waitAgentServerListening(t, port)

		tr := &http.Transport{}
		t.Cleanup(tr.CloseIdleConnections)
		resp, err := (&http.Client{Transport: tr}).Post(
			fmt.Sprintf("http://127.0.0.1:%d/agent/incoming", port),
			"application/json",
			strings.NewReader("{}"),
		)
		if err != nil {
			t.Fatalf("POST /agent/incoming: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		_, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if err != nil {
			t.Fatalf("parse incoming Content-Type: %v", err)
		}
		mr := multipart.NewReader(resp.Body, params["boundary"])

		gotEnd := make(chan bool, 1)
		go func() {
			sawEnd := false
			for {
				part, perr := mr.NextPart()
				if perr != nil {
					gotEnd <- sawEnd
					return
				}
				if part.FormName() == models.StreamEndPart {
					sawEnd = true
				}
				_ = part.Close()
			}
		}()

		time.Sleep(50 * time.Millisecond)
		cancel()

		select {
		case sawEnd := <-gotEnd:
			if !sawEnd {
				t.Fatal("expected StreamEndPart when shutdownEnding fired while hold had unsettled test cases")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("HandleIncoming stuck in closed-tc hold loop instead of exiting on shutdownEnding")
		}

		select {
		case <-serverDone:
		case <-time.After(2 * time.Second):
			t.Fatal("StartAgentServer did not return after HandleIncoming exited")
		}
		if errs := logs.FilterLevelExact(zap.ErrorLevel).All(); len(errs) != 0 {
			t.Fatalf("unexpected error logs: %v", errs)
		}
	})

	t.Run("non-capture names/ask exits immediately while concurrent unheld HandleOutgoing drains", func(t *testing.T) {
		origTimeout, origMargin := shutdownTimeout, frameStreamDrainMargin
		shutdownTimeout, frameStreamDrainMargin = 1600*time.Millisecond, 750*time.Millisecond
		t.Cleanup(func() {
			shutdownTimeout, frameStreamDrainMargin = origTimeout, origMargin
		})

		holder, port, _ := grabPort(t)
		_ = holder.Close()

		mocks := make(chan *models.Mock, 16)
		a := &Agent{logger: zap.NewNop(), svc: streamsSvc{mocks: mocks}, netNames: netnames.New()}

		askEntered := make(chan struct{})
		askExited := make(chan struct{})
		mux := http.NewServeMux()
		mux.HandleFunc("/agent/outgoing", a.HandleOutgoing)
		mux.HandleFunc("/agent/dns/names/ask", func(w http.ResponseWriter, r *http.Request) {
			close(askEntered)
			defer close(askExited)
			a.HandleNetworkNamesAsk(w, r)
		})

		core, logs := observer.New(zap.InfoLevel)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		serverDone := make(chan struct{})
		go func() {
			defer close(serverDone)
			StartAgentServer(ctx, zap.New(core), port, false, mux)
		}()
		waitAgentServerListening(t, port)

		tr := &http.Transport{}
		t.Cleanup(tr.CloseIdleConnections)
		client := &http.Client{Transport: tr}

		askResp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/agent/dns/names/ask?after=0", port))
		if err != nil {
			t.Fatalf("GET /agent/dns/names/ask: %v", err)
		}
		defer func() { _ = askResp.Body.Close() }()
		<-askEntered

		outResp, err := client.Post(
			fmt.Sprintf("http://127.0.0.1:%d/agent/outgoing", port),
			"application/json",
			strings.NewReader("{}"),
		)
		if err != nil {
			t.Fatalf("POST /agent/outgoing: %v", err)
		}
		defer func() { _ = outResp.Body.Close() }()

		type outRes struct {
			names  []string
			sawEnd bool
		}
		got := make(chan outRes, 1)
		go func() {
			dec := gob.NewDecoder(outResp.Body)
			var res outRes
			for {
				var m models.Mock
				if derr := dec.Decode(&m); derr != nil {
					got <- res
					return
				}
				if m.Kind == models.StreamEndKind {
					res.sawEnd = true
					continue
				}
				res.names = append(res.names, m.Name)
			}
		}()

		cancel()

		// names/ask must exit right away (well before the 850ms frame wait budget).
		select {
		case <-askExited:
		case <-time.After(400 * time.Millisecond):
			t.Fatal("names/ask waited for frame wait budget instead of exiting immediately on shutdown")
		}

		// Meanwhile HandleOutgoing stays alive during the wait budget and delivers a post-cancel mock.
		time.Sleep(50 * time.Millisecond)
		mocks <- &models.Mock{Name: "post-cancel-with-ask-closed", Kind: models.HTTP}

		select {
		case res := <-got:
			if !reflect.DeepEqual(res.names, []string{"post-cancel-with-ask-closed"}) || !res.sawEnd {
				t.Fatalf("got %+v, want names=[post-cancel-with-ask-closed] sawEnd=true", res)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("outgoing stream never ended")
		}

		select {
		case <-serverDone:
		case <-time.After(2 * time.Second):
			t.Fatal("StartAgentServer did not return")
		}
		if errs := logs.FilterLevelExact(zap.ErrorLevel).All(); len(errs) != 0 {
			t.Fatalf("unexpected error logs: %v", errs)
		}
	})

	t.Run("frameEnding closes unconditionally before cancelReqs when no frame stream is active", func(t *testing.T) {
		holder, port, _ := grabPort(t)
		_ = holder.Close()

		entered := make(chan struct{})
		frameEndingClosedAtCancel := make(chan bool, 1)
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			close(entered)
			// Do not call attachFrameStream: phase 2's initial activeDone()
			// check sees no active frame streams. frameEnding must still be
			// closed before reqCtx is cancelled so any late-attaching stream
			// reaches drain+marker instead of being cut without a marker.
			<-r.Context().Done()
			ending := serverFrameEnding(r.Context())
			select {
			case <-ending:
				frameEndingClosedAtCancel <- true
			default:
				frameEndingClosedAtCancel <- false
			}
		})

		core, logs := observer.New(zap.InfoLevel)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		serverDone := make(chan struct{})
		go func() {
			defer close(serverDone)
			StartAgentServer(ctx, zap.New(core), port, false, handler)
		}()
		waitAgentServerListening(t, port)

		tr := &http.Transport{}
		t.Cleanup(tr.CloseIdleConnections)
		resp, err := (&http.Client{Transport: tr}).Get(fmt.Sprintf("http://127.0.0.1:%d/late", port))
		if err != nil {
			t.Fatalf("GET /late: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		<-entered

		cancel()

		select {
		case closed := <-frameEndingClosedAtCancel:
			if !closed {
				t.Fatal("serverFrameEnding was not closed before reqCtx was cancelled when no frame stream was active")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("handler did not observe r.Context().Done() on shutdown")
		}

		// With no active frame streams, StartAgentServer must return promptly
		// rather than waiting out the default 9s frame wait budget.
		select {
		case <-serverDone:
		case <-time.After(2 * time.Second):
			t.Fatal("StartAgentServer did not return promptly with no active frame streams")
		}
		if errs := logs.FilterLevelExact(zap.ErrorLevel).All(); len(errs) != 0 {
			t.Fatalf("unexpected error logs: %v", errs)
		}
	})
}

// TestFrameStreamsDrainQueuedBacklogAtFrameEnding verifies that when a stream
// handler is blocked writing to a client that has not read yet and frameEnding
// closes while items remain queued in the channel, phase 2's post-close wait
// holds off cancelReqs so the handler drains every queued item and emits its
// StreamEnd marker before shutting down.
func TestFrameStreamsDrainQueuedBacklogAtFrameEnding(t *testing.T) {
	t.Run("mappings", func(t *testing.T) {
		origTimeout, origMargin := shutdownTimeout, frameStreamDrainMargin
		shutdownTimeout, frameStreamDrainMargin = 3*time.Second, 1500*time.Millisecond
		t.Cleanup(func() {
			shutdownTimeout, frameStreamDrainMargin = origTimeout, origMargin
		})

		holder, port, _ := grabPort(t)
		_ = holder.Close()

		const n = 24
		maps := make(chan models.TestMockMapping, 64)
		big := strings.Repeat("x", 512<<10)
		for i := 0; i < n; i++ {
			maps <- models.TestMockMapping{TestName: big}
		}

		a := &Agent{logger: zap.NewNop(), svc: streamsSvc{maps: maps}}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		serverDone := make(chan struct{})
		go func() {
			defer close(serverDone)
			StartAgentServer(ctx, zap.NewNop(), port, false, http.HandlerFunc(a.HandleMappings))
		}()
		waitAgentServerListening(t, port)

		tr := &http.Transport{}
		t.Cleanup(tr.CloseIdleConnections)
		resp, err := (&http.Client{Transport: tr}).Post(
			fmt.Sprintf("http://127.0.0.1:%d/agent/mappings", port),
			"application/json",
			strings.NewReader("{}"),
		)
		if err != nil {
			t.Fatalf("POST /agent/mappings: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		// Leave the client unread until after frameEnding (~1.5s) so the
		// handler is blocked on the full socket with items still queued.
		time.Sleep(100 * time.Millisecond)
		cancel()
		time.Sleep(1700 * time.Millisecond)
		queued := len(maps)
		if queued == 0 {
			t.Fatal("test setup: expected mappings still queued in channel at frameEnding")
		}

		type mapRes struct {
			real   int
			marker bool
			err    error
		}
		got := make(chan mapRes, 1)
		go func() {
			dec := json.NewDecoder(resp.Body)
			var res mapRes
			for {
				var m models.TestMockMapping
				if derr := dec.Decode(&m); derr != nil {
					if !errors.Is(derr, io.EOF) {
						res.err = derr
					}
					got <- res
					return
				}
				if m.StreamEnd {
					res.marker = true
				} else {
					res.real++
				}
			}
		}()

		select {
		case res := <-got:
			if res.err != nil {
				t.Fatalf("mapping decode error: %v", res.err)
			}
			if res.real != n || !res.marker {
				t.Fatalf("got %d of %d mappings (queued at frameEnding: %d) marker=%v", res.real, n, queued, res.marker)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("mapping stream never ended")
		}
		select {
		case <-serverDone:
		case <-time.After(5 * time.Second):
			t.Fatal("StartAgentServer never returned")
		}
	})

	t.Run("outgoing", func(t *testing.T) {
		origTimeout, origMargin := shutdownTimeout, frameStreamDrainMargin
		shutdownTimeout, frameStreamDrainMargin = 3*time.Second, 1500*time.Millisecond
		t.Cleanup(func() {
			shutdownTimeout, frameStreamDrainMargin = origTimeout, origMargin
		})

		holder, port, _ := grabPort(t)
		_ = holder.Close()

		const n = 24
		mocks := make(chan *models.Mock, 64)
		big := strings.Repeat("x", 512<<10)
		for i := 0; i < n; i++ {
			mocks <- &models.Mock{Name: big, Kind: models.HTTP}
		}

		a := &Agent{logger: zap.NewNop(), svc: streamsSvc{mocks: mocks}}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		serverDone := make(chan struct{})
		go func() {
			defer close(serverDone)
			StartAgentServer(ctx, zap.NewNop(), port, false, http.HandlerFunc(a.HandleOutgoing))
		}()
		waitAgentServerListening(t, port)

		tr := &http.Transport{}
		t.Cleanup(tr.CloseIdleConnections)
		resp, err := (&http.Client{Transport: tr}).Post(
			fmt.Sprintf("http://127.0.0.1:%d/agent/outgoing", port),
			"application/json",
			strings.NewReader("{}"),
		)
		if err != nil {
			t.Fatalf("POST /agent/outgoing: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		time.Sleep(100 * time.Millisecond)
		cancel()
		time.Sleep(1700 * time.Millisecond)
		queued := len(mocks)
		if queued == 0 {
			t.Fatal("test setup: expected mocks still queued in channel at frameEnding")
		}

		type outRes struct {
			real   int
			marker bool
			err    error
		}
		got := make(chan outRes, 1)
		go func() {
			dec := gob.NewDecoder(resp.Body)
			var res outRes
			for {
				var m models.Mock
				if derr := dec.Decode(&m); derr != nil {
					if !errors.Is(derr, io.EOF) {
						res.err = derr
					}
					got <- res
					return
				}
				if m.Kind == models.StreamEndKind {
					res.marker = true
				} else {
					res.real++
				}
			}
		}()

		select {
		case res := <-got:
			if res.err != nil {
				t.Fatalf("outgoing decode error: %v", res.err)
			}
			if res.real != n || !res.marker {
				t.Fatalf("got %d of %d mocks (queued at frameEnding: %d) marker=%v", res.real, n, queued, res.marker)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("outgoing stream never ended")
		}
		select {
		case <-serverDone:
		case <-time.After(5 * time.Second):
			t.Fatal("StartAgentServer never returned")
		}
	})
}

type pacedFrameResponseWriter struct {
	http.ResponseWriter
	flusher    http.Flusher
	onWrite    func(call int) error
	onFlush    func(call int)
	calls      int
	flushCalls int
}

func (p *pacedFrameResponseWriter) Write(b []byte) (int, error) {
	call := p.calls
	p.calls++
	if p.onWrite != nil {
		if err := p.onWrite(call); err != nil {
			return 0, err
		}
	}
	return p.ResponseWriter.Write(b)
}

func (p *pacedFrameResponseWriter) Flush() {
	call := p.flushCalls
	p.flushCalls++
	if p.onFlush != nil {
		p.onFlush(call)
	}
	if p.flusher != nil {
		p.flusher.Flush()
	}
}

// TestStartAgentServer_ActivelyDrainingFrameStreamIsNotCutMidBacklog verifies
// that when an unheld recording frame stream is actively draining queued frames
// after lc.frameEnding closes and the total drain takes longer than
// frameStreamDrainMargin (while each individual frame makes progress within
// the margin), StartAgentServer does not cut the connection via srv.Close()
// mid-frame. Every queued frame and the StreamEnd marker must be delivered
// cleanly with zero shutdown error logs.
func TestStartAgentServer_ActivelyDrainingFrameStreamIsNotCutMidBacklog(t *testing.T) {
	t.Run("mappings", func(t *testing.T) {
		origTimeout, origMargin, origCap := shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap
		shutdownTimeout = 600 * time.Millisecond
		frameStreamDrainMargin = 300 * time.Millisecond
		frameStreamDrainMaxCap = 4 * time.Second
		t.Cleanup(func() {
			shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap = origTimeout, origMargin, origCap
		})

		holder, port, _ := grabPort(t)
		_ = holder.Close()

		const n = 8
		maps := make(chan models.TestMockMapping, n)
		for i := 0; i < n; i++ {
			maps <- models.TestMockMapping{TestName: fmt.Sprintf("map-%d", i)}
		}

		a := &Agent{logger: zap.NewNop(), svc: streamsSvc{maps: maps}}
		firstBlocked := make(chan struct{})
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f, _ := w.(http.Flusher)
			pw := &pacedFrameResponseWriter{
				ResponseWriter: w,
				flusher:        f,
				onWrite: func(call int) error {
					if call == 0 {
						// Hold the first frame write until frameEnding closes so
						// the remaining queued frames must drain during Phase 2.
						close(firstBlocked)
						select {
						case <-serverFrameEnding(r.Context()):
						case <-r.Context().Done():
							return r.Context().Err()
						}
						return nil
					}
					// Pace each drained write (7 remaining mappings + StreamEnd
					// marker) at 75ms (< 300ms margin, 8*75ms = 600ms > 300ms
					// margin total).
					time.Sleep(75 * time.Millisecond)
					return nil
				},
			}
			a.HandleMappings(pw, r)
		})

		core, logs := observer.New(zap.InfoLevel)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		serverDone := make(chan struct{})
		go func() {
			defer close(serverDone)
			StartAgentServer(ctx, zap.New(core), port, false, handler)
		}()
		waitAgentServerListening(t, port)

		tr := &http.Transport{}
		t.Cleanup(tr.CloseIdleConnections)
		resp, err := (&http.Client{Transport: tr}).Post(
			fmt.Sprintf("http://127.0.0.1:%d/agent/mappings", port),
			"application/json",
			strings.NewReader("{}"),
		)
		if err != nil {
			t.Fatalf("POST /agent/mappings: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		select {
		case <-firstBlocked:
		case <-time.After(2 * time.Second):
			t.Fatal("HandleMappings did not reach first frame write")
		}

		type mapRes struct {
			real   int
			marker bool
			err    error
		}
		got := make(chan mapRes, 1)
		go func() {
			dec := json.NewDecoder(resp.Body)
			var res mapRes
			for {
				var m models.TestMockMapping
				if derr := dec.Decode(&m); derr != nil {
					if !errors.Is(derr, io.EOF) {
						res.err = derr
					}
					got <- res
					return
				}
				if m.StreamEnd {
					res.marker = true
				} else {
					res.real++
				}
			}
		}()

		cancel()

		select {
		case res := <-got:
			if res.err != nil {
				t.Fatalf("mapping decode error: %v", res.err)
			}
			if res.real != n || !res.marker {
				t.Fatalf("got %d of %d mappings marker=%v", res.real, n, res.marker)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("mapping stream never ended")
		}
		select {
		case <-serverDone:
		case <-time.After(5 * time.Second):
			t.Fatal("StartAgentServer never returned")
		}
		if errs := logs.FilterLevelExact(zap.ErrorLevel).All(); len(errs) != 0 {
			t.Fatalf("unexpected error logs: %v", errs)
		}
	})

	t.Run("outgoing", func(t *testing.T) {
		origTimeout, origMargin, origCap := shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap
		shutdownTimeout = 600 * time.Millisecond
		frameStreamDrainMargin = 300 * time.Millisecond
		frameStreamDrainMaxCap = 4 * time.Second
		t.Cleanup(func() {
			shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap = origTimeout, origMargin, origCap
		})

		holder, port, _ := grabPort(t)
		_ = holder.Close()

		const n = 8
		mocks := make(chan *models.Mock, n)
		for i := 0; i < n; i++ {
			mocks <- &models.Mock{Name: fmt.Sprintf("mock-%d", i), Kind: models.HTTP}
		}

		a := &Agent{logger: zap.NewNop(), svc: streamsSvc{mocks: mocks}}
		firstBlocked := make(chan struct{})
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f, _ := w.(http.Flusher)
			pw := &pacedFrameResponseWriter{
				ResponseWriter: w,
				flusher:        f,
				onWrite: func(call int) error {
					if call == 0 {
						close(firstBlocked)
						select {
						case <-serverFrameEnding(r.Context()):
						case <-r.Context().Done():
							return r.Context().Err()
						}
					}
					return nil
				},
				onFlush: func(call int) {
					// call 0 is the initial header flush before the loop;
					// pace the 8 mock flushes + StreamEndKind flush at 75ms
					// (9*75ms = 675ms > 300ms margin total).
					if call >= 1 {
						time.Sleep(75 * time.Millisecond)
					}
				},
			}
			a.HandleOutgoing(pw, r)
		})

		core, logs := observer.New(zap.InfoLevel)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		serverDone := make(chan struct{})
		go func() {
			defer close(serverDone)
			StartAgentServer(ctx, zap.New(core), port, false, handler)
		}()
		waitAgentServerListening(t, port)

		tr := &http.Transport{}
		t.Cleanup(tr.CloseIdleConnections)
		resp, err := (&http.Client{Transport: tr}).Post(
			fmt.Sprintf("http://127.0.0.1:%d/agent/outgoing", port),
			"application/json",
			strings.NewReader("{}"),
		)
		if err != nil {
			t.Fatalf("POST /agent/outgoing: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		select {
		case <-firstBlocked:
		case <-time.After(2 * time.Second):
			t.Fatal("HandleOutgoing did not reach first frame write")
		}

		type outRes struct {
			real   int
			marker bool
			err    error
		}
		got := make(chan outRes, 1)
		go func() {
			dec := gob.NewDecoder(resp.Body)
			var res outRes
			for {
				var m models.Mock
				if derr := dec.Decode(&m); derr != nil {
					if !errors.Is(derr, io.EOF) {
						res.err = derr
					}
					got <- res
					return
				}
				if m.Kind == models.StreamEndKind {
					res.marker = true
				} else {
					res.real++
				}
			}
		}()

		cancel()

		select {
		case res := <-got:
			if res.err != nil {
				t.Fatalf("outgoing decode error: %v", res.err)
			}
			if res.real != n || !res.marker {
				t.Fatalf("got %d of %d mocks marker=%v", res.real, n, res.marker)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("outgoing stream never ended")
		}
		select {
		case <-serverDone:
		case <-time.After(5 * time.Second):
			t.Fatal("StartAgentServer never returned")
		}
		if errs := logs.FilterLevelExact(zap.ErrorLevel).All(); len(errs) != 0 {
			t.Fatalf("unexpected error logs: %v", errs)
		}
	})

	t.Run("incoming", func(t *testing.T) {
		origTimeout, origMargin, origCap := shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap
		shutdownTimeout = 600 * time.Millisecond
		frameStreamDrainMargin = 300 * time.Millisecond
		frameStreamDrainMaxCap = 4 * time.Second
		t.Cleanup(func() {
			shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap = origTimeout, origMargin, origCap
		})

		origWM := syncmgr.Get().Watermark()
		syncmgr.Get().SetWatermark(nil)
		t.Cleanup(func() { syncmgr.Get().SetWatermark(origWM) })

		holder, port, _ := grabPort(t)
		_ = holder.Close()

		const n = 8
		tcs := make(chan *models.TestCase, n)
		for i := 0; i < n; i++ {
			tcs <- windowedNow(fmt.Sprintf("tc-%d", i))
		}

		a := &Agent{logger: zap.NewNop(), svc: streamsSvc{tc: tcs}}
		firstBlocked := make(chan struct{})
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f, _ := w.(http.Flusher)
			pw := &pacedFrameResponseWriter{
				ResponseWriter: w,
				flusher:        f,
				onWrite: func(call int) error {
					if call == 0 {
						close(firstBlocked)
						select {
						case <-serverFrameEnding(r.Context()):
						case <-r.Context().Done():
							return r.Context().Err()
						}
					}
					return nil
				},
				onFlush: func(call int) {
					// call 0 is the initial header flush; pace the 8 test-case
					// flushes + StreamEndPart flush at 75ms (9*75ms = 675ms >
					// 300ms margin total).
					if call >= 1 {
						time.Sleep(75 * time.Millisecond)
					}
				},
			}
			a.HandleIncoming(pw, r)
		})

		core, logs := observer.New(zap.InfoLevel)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		serverDone := make(chan struct{})
		go func() {
			defer close(serverDone)
			StartAgentServer(ctx, zap.New(core), port, false, handler)
		}()
		waitAgentServerListening(t, port)

		tr := &http.Transport{}
		t.Cleanup(tr.CloseIdleConnections)
		resp, err := (&http.Client{Transport: tr}).Post(
			fmt.Sprintf("http://127.0.0.1:%d/agent/incoming", port),
			"application/json",
			strings.NewReader("{}"),
		)
		if err != nil {
			t.Fatalf("POST /agent/incoming: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		select {
		case <-firstBlocked:
		case <-time.After(2 * time.Second):
			t.Fatal("HandleIncoming did not reach first frame write")
		}

		_, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if err != nil {
			t.Fatalf("parse incoming Content-Type: %v", err)
		}
		mr := multipart.NewReader(resp.Body, params["boundary"])

		type inRes struct {
			real    int
			summary *models.StreamEndSummary
			err     error
		}
		got := make(chan inRes, 1)
		go func() {
			var res inRes
			for {
				part, perr := mr.NextPart()
				if perr != nil {
					if !errors.Is(perr, io.EOF) {
						res.err = perr
					}
					got <- res
					return
				}
				switch part.FormName() {
				case models.StreamEndPart:
					var s models.StreamEndSummary
					if derr := json.NewDecoder(part).Decode(&s); derr != nil {
						res.err = derr
						got <- res
						return
					}
					res.summary = &s
				case "metadata":
					var tc models.TestCase
					if derr := json.NewDecoder(part).Decode(&tc); derr != nil {
						res.err = derr
						got <- res
						return
					}
					res.real++
				}
				_ = part.Close()
			}
		}()

		cancel()

		select {
		case res := <-got:
			if res.err != nil {
				t.Fatalf("incoming multipart read error: %v", res.err)
			}
			if res.real != n || res.summary == nil || res.summary.TestCasesSent != n {
				t.Fatalf("got %d of %d test cases summary=%+v", res.real, n, res.summary)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("incoming stream never ended")
		}
		select {
		case <-serverDone:
		case <-time.After(5 * time.Second):
			t.Fatal("StartAgentServer never returned")
		}
		if errs := logs.FilterLevelExact(zap.ErrorLevel).All(); len(errs) != 0 {
			t.Fatalf("unexpected error logs: %v", errs)
		}
	})
}

// TestStartAgentServer_StalledFrameStreamStillTimesOutAtShutdownTimeout
// verifies that progress-based drain extension does not delay shutdown when an
// open frame stream is genuinely stalled (zero frames written after
// lc.frameEnding closes).
func TestStartAgentServer_StalledFrameStreamStillTimesOutAtShutdownTimeout(t *testing.T) {
	origTimeout, origMargin, origCap := shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap
	shutdownTimeout = 400 * time.Millisecond
	frameStreamDrainMargin = 200 * time.Millisecond
	frameStreamDrainMaxCap = 5 * time.Second
	t.Cleanup(func() {
		shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap = origTimeout, origMargin, origCap
	})

	holder, port, _ := grabPort(t)
	_ = holder.Close()

	maps := make(chan models.TestMockMapping, 2)
	maps <- models.TestMockMapping{TestName: "stalled-1"}
	maps <- models.TestMockMapping{TestName: "stalled-2"}

	a := &Agent{logger: zap.NewNop(), svc: streamsSvc{maps: maps}}
	blocked := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, _ := w.(http.Flusher)
		pw := &pacedFrameResponseWriter{
			ResponseWriter: w,
			flusher:        f,
			onWrite: func(call int) error {
				if call == 0 {
					close(blocked)
				}
				// Block indefinitely (ignoring r.Context()) to simulate a
				// stalled write with zero forward progress.
				<-release
				return errors.New("stalled write released")
			},
		}
		a.HandleMappings(pw, r)
	})

	core, logs := observer.New(zap.InfoLevel)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		StartAgentServer(ctx, zap.New(core), port, false, handler)
	}()
	waitAgentServerListening(t, port)

	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	resp, err := (&http.Client{Transport: tr}).Post(
		fmt.Sprintf("http://127.0.0.1:%d/agent/mappings", port),
		"application/json",
		strings.NewReader("{}"),
	)
	if err != nil {
		t.Fatalf("POST /agent/mappings: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	select {
	case <-blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("HandleMappings did not block on first write")
	}

	start := time.Now()
	cancel()

	select {
	case <-serverDone:
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("stalled frame stream waited %v (expected ~shutdownTimeout=400ms, well below drainMaxCap=5s)", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("StartAgentServer hung waiting on a stalled frame stream")
	}

	errs := logs.FilterMessageSnippet("HTTP server shutdown did not complete").All()
	if len(errs) != 1 {
		t.Fatalf("got %d shutdown timeout error logs, want 1: %v", len(errs), logs.All())
	}
	if gotErr, _ := errs[0].ContextMap()["error"].(string); gotErr != context.DeadlineExceeded.Error() {
		t.Fatalf("shutdown timeout log error = %q, want %q", gotErr, context.DeadlineExceeded.Error())
	}

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		_, _ = io.ReadAll(resp.Body)
	}()
	select {
	case <-readDone:
	case <-time.After(2 * time.Second):
		t.Fatal("client response body stayed open after stalled stream force-close")
	}
}

// TestStartAgentServer_ContinuousFrameStreamBoundedByDrainMaxCap verifies that
// even if a producer continuously supplies frames after lc.frameEnding closes,
// Phase 2 still stops at shutdownTimeout + frameStreamDrainMaxCap.
func TestStartAgentServer_ContinuousFrameStreamBoundedByDrainMaxCap(t *testing.T) {
	origTimeout, origMargin, origCap := shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap
	shutdownTimeout = 400 * time.Millisecond
	frameStreamDrainMargin = 200 * time.Millisecond
	frameStreamDrainMaxCap = 600 * time.Millisecond
	t.Cleanup(func() {
		shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap = origTimeout, origMargin, origCap
	})

	holder, port, _ := grabPort(t)
	_ = holder.Close()

	maps := make(chan models.TestMockMapping, 16)
	stopProducer := make(chan struct{})
	producerDone := make(chan struct{})
	go func() {
		defer close(producerDone)
		for {
			select {
			case <-stopProducer:
				return
			case maps <- models.TestMockMapping{TestName: "continuous"}:
			}
		}
	}()
	t.Cleanup(func() {
		close(stopProducer)
		<-producerDone
	})

	a := &Agent{logger: zap.NewNop(), svc: streamsSvc{maps: maps}}
	started := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, _ := w.(http.Flusher)
		pw := &pacedFrameResponseWriter{
			ResponseWriter: w,
			flusher:        f,
			onWrite: func(call int) error {
				if call == 0 {
					close(started)
				}
				select {
				case <-time.After(20 * time.Millisecond):
					return nil
				case <-r.Context().Done():
					return r.Context().Err()
				}
			},
		}
		a.HandleMappings(pw, r)
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		StartAgentServer(ctx, zap.NewNop(), port, false, handler)
	}()
	waitAgentServerListening(t, port)

	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	resp, err := (&http.Client{Transport: tr}).Post(
		fmt.Sprintf("http://127.0.0.1:%d/agent/mappings", port),
		"application/json",
		strings.NewReader("{}"),
	)
	if err != nil {
		t.Fatalf("POST /agent/mappings: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		_, _ = io.Copy(io.Discard, resp.Body)
	}()
	t.Cleanup(func() {
		_ = resp.Body.Close()
		<-readDone
	})

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("HandleMappings never started writing")
	}

	start := time.Now()
	cancel()

	select {
	case <-serverDone:
		if elapsed := time.Since(start); elapsed < 600*time.Millisecond {
			t.Fatalf("StartAgentServer exited in %v; expected progress extension up to shutdownTimeout+drainMaxCap (~1s)", elapsed)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("StartAgentServer was not bounded by frameStreamDrainMaxCap")
	}
}

// TestStartAgentServer_PollGracePreservedWhenFrameStreamExitsAtFrameEnding
// verifies that even when frameStreamDrainMargin is smaller than
// net/http.Server.Shutdown's maxed-out 500ms+jitter poll backoff and an active
// frame stream exits right as lc.frameEnding closes, StartAgentServer still
// grants shutdownPollGrace so srv.Shutdown completes cleanly with zero error
// logs instead of racing into a false timeout.
func TestStartAgentServer_PollGracePreservedWhenFrameStreamExitsAtFrameEnding(t *testing.T) {
	runCase := func(t *testing.T, waitHandlerExitBeforeSecondCheck bool) {
		origTimeout, origMargin, origHook := shutdownTimeout, frameStreamDrainMargin, afterFrameEndingClosed
		// frameEndAt = 600ms and shutdownDeadline = 1s both fall inside
		// net/http.Server.Shutdown's maxed-out 500ms poll sleep (~536ms..~1036ms),
		// while keeping a 400ms margin well above scheduling jitter.
		shutdownTimeout = 1 * time.Second
		frameStreamDrainMargin = 400 * time.Millisecond
		t.Cleanup(func() {
			shutdownTimeout, frameStreamDrainMargin, afterFrameEndingClosed = origTimeout, origMargin, origHook
		})

		holder, port, _ := grabPort(t)
		_ = holder.Close()

		maps := make(chan models.TestMockMapping, 4)
		a := &Agent{logger: zap.NewNop(), svc: streamsSvc{maps: maps}}
		handlerDone := make(chan struct{})
		if waitHandlerExitBeforeSecondCheck {
			afterFrameEndingClosed = func() {
				select {
				case <-handlerDone:
				case <-time.After(2 * time.Second):
				}
			}
		}
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(handlerDone)
			a.HandleMappings(w, r)
		})

		core, logs := observer.New(zap.InfoLevel)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		serverDone := make(chan struct{})
		go func() {
			defer close(serverDone)
			StartAgentServer(ctx, zap.New(core), port, false, handler)
		}()
		waitAgentServerListening(t, port)

		tr := &http.Transport{}
		t.Cleanup(tr.CloseIdleConnections)
		resp, err := (&http.Client{Transport: tr}).Post(
			fmt.Sprintf("http://127.0.0.1:%d/agent/mappings", port),
			"application/json",
			strings.NewReader("{}"),
		)
		if err != nil {
			t.Fatalf("POST /agent/mappings: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		type mapRes struct {
			marker bool
			err    error
		}
		got := make(chan mapRes, 1)
		go func() {
			dec := json.NewDecoder(resp.Body)
			var res mapRes
			for {
				var m models.TestMockMapping
				if derr := dec.Decode(&m); derr != nil {
					if !errors.Is(derr, io.EOF) {
						res.err = derr
					}
					got <- res
					return
				}
				if m.StreamEnd {
					res.marker = true
				}
			}
		}()

		cancel()

		select {
		case res := <-got:
			if res.err != nil {
				t.Fatalf("mapping decode error: %v", res.err)
			}
			if !res.marker {
				t.Fatal("expected StreamEnd marker")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("mapping stream never ended")
		}
		select {
		case <-serverDone:
		case <-time.After(5 * time.Second):
			t.Fatal("StartAgentServer never returned")
		}
		if errs := logs.FilterLevelExact(zap.ErrorLevel).All(); len(errs) != 0 {
			t.Fatalf("unexpected error logs: %v", errs)
		}
	}

	t.Run("normal exit at frameEnding", func(t *testing.T) {
		runCase(t, false)
	})
	t.Run("exit between frameEnding close and second activeDone check", func(t *testing.T) {
		runCase(t, true)
	})
}

// TestStartAgentServer_LateFrameEndingStillGrantsDrainMargin verifies that when
// the shutdown goroutine reaches close(lc.frameEnding) late (for example due to
// a delayed listener close or scheduling pause near or past shutdownTimeout),
// an open recording frame stream still receives a full frameStreamDrainMargin
// window to write its StreamEnd marker and exit cleanly.
func TestStartAgentServer_LateFrameEndingStillGrantsDrainMargin(t *testing.T) {
	for _, late := range []time.Duration{0, 700 * time.Millisecond, 900 * time.Millisecond} {
		t.Run(late.String(), func(t *testing.T) {
			origTimeout, origMargin, origHook := shutdownTimeout, frameStreamDrainMargin, beforeListenersClosed
			shutdownTimeout = 750 * time.Millisecond
			frameStreamDrainMargin = 150 * time.Millisecond
			beforeListenersClosed = func() { time.Sleep(late) }
			t.Cleanup(func() {
				shutdownTimeout, frameStreamDrainMargin, beforeListenersClosed = origTimeout, origMargin, origHook
			})

			holder, port, _ := grabPort(t)
			_ = holder.Close()

			a := &Agent{logger: zap.NewNop(), svc: streamsSvc{maps: make(chan models.TestMockMapping, 4)}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			done := make(chan struct{})
			go func() {
				defer close(done)
				StartAgentServer(ctx, zap.NewNop(), port, false, http.HandlerFunc(a.HandleMappings))
			}()
			waitAgentServerListening(t, port)

			tr := &http.Transport{}
			t.Cleanup(tr.CloseIdleConnections)
			resp, err := (&http.Client{Transport: tr}).Post(
				fmt.Sprintf("http://127.0.0.1:%d/agent/mappings", port),
				"application/json",
				strings.NewReader("{}"),
			)
			if err != nil {
				t.Fatalf("POST /agent/mappings: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()

			cancel()

			marker := false
			dec := json.NewDecoder(resp.Body)
			for {
				var m models.TestMockMapping
				if err := dec.Decode(&m); err != nil {
					if !errors.Is(err, io.EOF) {
						t.Errorf("read: %v", err)
					}
					break
				}
				marker = marker || m.StreamEnd
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("StartAgentServer never returned")
			}
			if !marker {
				t.Errorf("late=%v: stream ended without StreamEnd marker", late)
			}
		})
	}
}

// TestStartAgentServer_SingleLargeFrameExceedingSocketBuffersDrainsCleanly
// verifies that a single large frame exceeding loopback TCP socket buffers
// (24 MiB) read steadily past frameStreamDrainMargin is not cut mid-frame.
func TestStartAgentServer_SingleLargeFrameExceedingSocketBuffersDrainsCleanly(t *testing.T) {
	origTimeout, origMargin, origCap := shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap
	shutdownTimeout = 1 * time.Second
	frameStreamDrainMargin = 500 * time.Millisecond
	frameStreamDrainMaxCap = 8 * time.Second
	t.Cleanup(func() {
		shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap = origTimeout, origMargin, origCap
	})

	holder, port, _ := grabPort(t)
	_ = holder.Close()

	const frameBytes = 24 << 20
	maps := make(chan models.TestMockMapping, 1)
	maps <- models.TestMockMapping{TestName: strings.Repeat("x", frameBytes)}

	a := &Agent{logger: zap.NewNop(), svc: streamsSvc{maps: maps}}
	firstBlocked := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, _ := w.(http.Flusher)
		pw := &pacedFrameResponseWriter{
			ResponseWriter: w,
			flusher:        f,
			onWrite: func(call int) error {
				if call == 0 {
					close(firstBlocked)
					select {
					case <-serverFrameEnding(r.Context()):
					case <-r.Context().Done():
						return r.Context().Err()
					}
				}
				return nil
			},
		}
		a.HandleMappings(pw, r)
	})

	core, logs := observer.New(zap.InfoLevel)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		StartAgentServer(ctx, zap.New(core), port, false, handler)
	}()
	waitAgentServerListening(t, port)

	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	resp, err := (&http.Client{Transport: tr}).Post(
		fmt.Sprintf("http://127.0.0.1:%d/agent/mappings", port),
		"application/json",
		strings.NewReader("{}"),
	)
	if err != nil {
		t.Fatalf("POST /agent/mappings: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	select {
	case <-firstBlocked:
	case <-time.After(5 * time.Second):
		t.Fatal("HandleMappings did not reach first frame write")
	}

	type readRes struct {
		body []byte
		err  error
	}
	got := make(chan readRes, 1)
	start := time.Now()
	const bytesPerSec = 8e6
	go func() {
		var buf bytes.Buffer
		// Pre-size buf so a 16 MiB buffer reallocation under -race and CPU
		// contention does not pause the client reader past frameStreamDrainMargin.
		buf.Grow(frameBytes + 1<<20)
		chunk := make([]byte, 64<<10)
		for {
			n, rerr := resp.Body.Read(chunk)
			if n > 0 {
				buf.Write(chunk[:n])
			}
			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					rerr = nil
				}
				got <- readRes{body: buf.Bytes(), err: rerr}
				return
			}
			due := start.Add(time.Duration(float64(buf.Len()) / bytesPerSec * float64(time.Second)))
			if d := time.Until(due); d > 0 {
				time.Sleep(d)
			}
		}
	}()

	cancel()

	var res readRes
	select {
	case res = <-got:
	case <-time.After(15 * time.Second):
		t.Fatal("large mapping stream never ended")
	}
	if res.err != nil {
		t.Fatalf("read error after %v (%d bytes): %v", time.Since(start), len(res.body), res.err)
	}
	dec := json.NewDecoder(bytes.NewReader(res.body))
	realCount, marker := 0, false
	for {
		var m models.TestMockMapping
		if derr := dec.Decode(&m); derr != nil {
			if !errors.Is(derr, io.EOF) {
				t.Fatalf("decode error: %v", derr)
			}
			break
		}
		if m.StreamEnd {
			marker = true
		} else {
			if len(m.TestName) != frameBytes {
				t.Fatalf("mapping payload len = %d, want %d", len(m.TestName), frameBytes)
			}
			realCount++
		}
	}
	if realCount != 1 || !marker {
		t.Fatalf("got %d of 1 large mappings, marker=%v", realCount, marker)
	}
	select {
	case <-serverDone:
	case <-time.After(5 * time.Second):
		t.Fatal("StartAgentServer never returned")
	}
	if errs := logs.FilterLevelExact(zap.ErrorLevel).All(); len(errs) != 0 {
		t.Fatalf("unexpected error logs: %v", errs)
	}
}

// TestStartAgentServer_FrameEndingAnchoredBeforeListenersClosed verifies that
// delay waiting for listenersClosed does not shift lc.frameEnding later and
// steal from frameStreamDrainMargin.
func TestStartAgentServer_FrameEndingAnchoredBeforeListenersClosed(t *testing.T) {
	origTimeout, origMargin, origHook := shutdownTimeout, frameStreamDrainMargin, beforeListenersClosed
	shutdownTimeout = 800 * time.Millisecond
	frameStreamDrainMargin = 300 * time.Millisecond
	beforeListenersClosed = func() { time.Sleep(350 * time.Millisecond) }
	t.Cleanup(func() {
		shutdownTimeout, frameStreamDrainMargin, beforeListenersClosed = origTimeout, origMargin, origHook
	})

	holder, port, _ := grabPort(t)
	_ = holder.Close()

	maps := make(chan models.TestMockMapping, 4)
	a := &Agent{logger: zap.NewNop(), svc: streamsSvc{maps: maps}}
	frameEndingAt := make(chan time.Time, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		go func() {
			<-serverFrameEnding(r.Context())
			frameEndingAt <- time.Now()
		}()
		a.HandleMappings(w, r)
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		StartAgentServer(ctx, zap.NewNop(), port, false, handler)
	}()
	waitAgentServerListening(t, port)

	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	resp, err := (&http.Client{Transport: tr}).Post(
		fmt.Sprintf("http://127.0.0.1:%d/agent/mappings", port),
		"application/json",
		strings.NewReader("{}"),
	)
	if err != nil {
		t.Fatalf("POST /agent/mappings: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	go func() { _, _ = io.Copy(io.Discard, resp.Body) }()

	cancelAt := time.Now()
	cancel()

	select {
	case ended := <-frameEndingAt:
		// frameEndAt is anchored at shutdownTimeout - margin = 500ms; if it
		// were anchored after the 350ms listenersClosed delay, it would fire
		// at ~850ms instead.
		if elapsed := ended.Sub(cancelAt); elapsed >= 680*time.Millisecond {
			t.Fatalf("frameEnding fired at %v after cancel (expected ~500ms, anchored before 350ms listenersClosed delay)", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("frameEnding never closed")
	}
	select {
	case <-serverDone:
	case <-time.After(5 * time.Second):
		t.Fatal("StartAgentServer never returned")
	}
}

// TestStartAgentServer_ProgressBeforeFrameEndingDoesNotExtendStalledDrain
// verifies that bytes written before lc.frameEnding closes are baselined at
// frameEnding and cannot grant an extra drain extension if the stream stalls
// before frameEnding.
func TestStartAgentServer_ProgressBeforeFrameEndingDoesNotExtendStalledDrain(t *testing.T) {
	origTimeout, origMargin, origCap := shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap
	shutdownTimeout = 800 * time.Millisecond
	frameStreamDrainMargin = 400 * time.Millisecond
	frameStreamDrainMaxCap = 5 * time.Second
	t.Cleanup(func() {
		shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap = origTimeout, origMargin, origCap
	})

	holder, port, _ := grabPort(t)
	_ = holder.Close()

	maps := make(chan models.TestMockMapping, 4)
	a := &Agent{logger: zap.NewNop(), svc: streamsSvc{maps: maps}}
	stalled := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, _ := w.(http.Flusher)
		pw := &pacedFrameResponseWriter{
			ResponseWriter: w,
			flusher:        f,
			onWrite: func(call int) error {
				if call == 0 {
					return nil
				}
				if call == 1 {
					close(stalled)
				}
				<-release
				return errors.New("stalled write released")
			},
		}
		a.HandleMappings(pw, r)
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		StartAgentServer(ctx, zap.NewNop(), port, false, handler)
	}()
	waitAgentServerListening(t, port)

	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	resp, err := (&http.Client{Transport: tr}).Post(
		fmt.Sprintf("http://127.0.0.1:%d/agent/mappings", port),
		"application/json",
		strings.NewReader("{}"),
	)
	if err != nil {
		t.Fatalf("POST /agent/mappings: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	go func() { _, _ = io.Copy(io.Discard, resp.Body) }()

	start := time.Now()
	cancel()
	// Write one frame during Phase 2's first wait (well before frameEndAt=400ms),
	// then stall on the second frame.
	time.Sleep(50 * time.Millisecond)
	maps <- models.TestMockMapping{TestName: "pre-frame-ending"}
	maps <- models.TestMockMapping{TestName: "stalled-after-pre"}

	select {
	case <-stalled:
	case <-time.After(2 * time.Second):
		t.Fatal("HandleMappings did not stall on second frame")
	}

	select {
	case <-serverDone:
		// Should stop at shutdownTimeout (~800ms), NOT extend by an extra
		// +400ms margin (~1200ms) from the pre-frameEnding write.
		if elapsed := time.Since(start); elapsed >= 1050*time.Millisecond {
			t.Fatalf("StartAgentServer took %v; pre-frameEnding progress should not extend a stalled drain past shutdownTimeout=800ms", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("StartAgentServer did not time out on stalled stream")
	}
}

// TestStartAgentServer_ZeroMarginDoesNotBusyLoopOrExtend verifies that when
// frameStreamDrainMargin is 0, Phase 2 stops at shutdownTimeout without busy-
// looping or extending to frameStreamDrainMaxCap even when progress advances
// on every check.
func TestStartAgentServer_ZeroMarginDoesNotBusyLoopOrExtend(t *testing.T) {
	origTimeout, origMargin, origCap, origAcked := shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap, tcpBytesAckedFn
	shutdownTimeout = 200 * time.Millisecond
	frameStreamDrainMargin = 0
	frameStreamDrainMaxCap = 600 * time.Millisecond
	var ackSeq uint64
	var ackMu sync.Mutex
	tcpBytesAckedFn = func(net.Conn) (uint64, bool) {
		ackMu.Lock()
		ackSeq++
		v := ackSeq
		ackMu.Unlock()
		return v, true
	}
	t.Cleanup(func() {
		shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap, tcpBytesAckedFn = origTimeout, origMargin, origCap, origAcked
	})

	holder, port, _ := grabPort(t)
	_ = holder.Close()

	maps := make(chan models.TestMockMapping, 4)
	maps <- models.TestMockMapping{TestName: "first"}
	maps <- models.TestMockMapping{TestName: "hold"}

	a := &Agent{logger: zap.NewNop(), svc: streamsSvc{maps: maps}}
	started := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, _ := w.(http.Flusher)
		pw := &pacedFrameResponseWriter{
			ResponseWriter: w,
			flusher:        f,
			onWrite: func(call int) error {
				if call == 0 {
					close(started)
					return nil
				}
				// Hold the stream open until Phase 3 cancels reqCtx so Phase 2
				// must exit via the margin<=0 guard rather than <-gone.
				<-r.Context().Done()
				return r.Context().Err()
			},
		}
		a.HandleMappings(pw, r)
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		StartAgentServer(ctx, zap.NewNop(), port, false, handler)
	}()
	waitAgentServerListening(t, port)

	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	resp, err := (&http.Client{Transport: tr}).Post(
		fmt.Sprintf("http://127.0.0.1:%d/agent/mappings", port),
		"application/json",
		strings.NewReader("{}"),
	)
	if err != nil {
		t.Fatalf("POST /agent/mappings: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		_, _ = io.Copy(io.Discard, resp.Body)
	}()
	t.Cleanup(func() {
		_ = resp.Body.Close()
		<-readDone
	})

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("HandleMappings never started writing")
	}

	start := time.Now()
	cancel()

	select {
	case <-serverDone:
		if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
			t.Fatalf("StartAgentServer took %v with margin=0; expected prompt stop at shutdownTimeout=200ms", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("StartAgentServer hung with frameStreamDrainMargin=0")
	}
}

// TestHandleMappings_DrainFlushesEachMappingBeforeNextWrite verifies that
// HandleMappings flushes after every drained mapping during drainAndEnd rather
// than buffering them until the final StreamEnd flush.
func TestHandleMappings_DrainFlushesEachMappingBeforeNextWrite(t *testing.T) {
	lc := &serverLifecycle{
		stopping:     make(chan struct{}),
		frameEnding:  make(chan struct{}),
		frameStreams: newStreamClients(),
		frameConns:   newFrameConnTracker(),
	}
	ctx := context.WithValue(context.Background(), serverLifecycleKey{}, lc)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1/mappings", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}

	const n = 16
	maps := make(chan models.TestMockMapping, n)
	for i := 0; i < n; i++ {
		maps <- models.TestMockMapping{TestName: fmt.Sprintf("m-%d", i)}
	}
	a := &Agent{logger: zap.NewNop(), svc: streamsSvc{maps: maps}}

	rec := newFlushableRecorder()
	var (
		flushes      int
		unflushedGap bool
	)
	pw := &pacedFrameResponseWriter{
		ResponseWriter: rec,
		flusher:        rec,
		onWrite: func(call int) error {
			if call == 0 {
				close(lc.frameEnding)
				return nil
			}
			// Initial header flush is flush #1; every prior mapping write must
			// have flushed before the next mapping write begins.
			if flushes < call+1 {
				unflushedGap = true
			}
			return nil
		},
		onFlush: func(int) {
			flushes++
		},
	}

	a.HandleMappings(pw, req)

	if unflushedGap {
		t.Fatal("HandleMappings drained a mapping without flushing before writing the next mapping")
	}
	dec := json.NewDecoder(strings.NewReader(rec.buf.String()))
	decoded, sawEnd := 0, false
	for {
		var m models.TestMockMapping
		if derr := dec.Decode(&m); derr != nil {
			if !errors.Is(derr, io.EOF) {
				t.Fatalf("decode error: %v", derr)
			}
			break
		}
		if m.StreamEnd {
			sawEnd = true
		} else {
			decoded++
		}
	}
	if decoded != n || !sawEnd {
		t.Fatalf("decoded %d of %d mappings, sawEnd=%v", decoded, n, sawEnd)
	}
}

// TestFrameStreams_DrainAndEndStopsOnCancelledContext verifies that
// drainAndEnd in HandleIncoming, HandleOutgoing, and HandleMappings stops
// immediately when r.Context() is cancelled rather than draining the remaining
// backlog or emitting a StreamEnd marker.
func TestFrameStreams_DrainAndEndStopsOnCancelledContext(t *testing.T) {
	const (
		total        = 24
		cancelAtItem = 12
	)

	t.Run("HandleMappings", func(t *testing.T) {
		lc := &serverLifecycle{
			stopping:     make(chan struct{}),
			frameEnding:  make(chan struct{}),
			frameStreams: newStreamClients(),
		}
		reqCtx, cancelReq := context.WithCancel(context.Background())
		defer cancelReq()
		ctx := context.WithValue(reqCtx, serverLifecycleKey{}, lc)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1/mappings", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}

		maps := make(chan models.TestMockMapping, total)
		for i := 0; i < total; i++ {
			maps <- models.TestMockMapping{TestName: fmt.Sprintf("m-%d", i)}
		}
		a := &Agent{logger: zap.NewNop(), svc: streamsSvc{maps: maps}}
		rec := newFlushableRecorder()
		pw := &pacedFrameResponseWriter{
			ResponseWriter: rec,
			flusher:        rec,
			onWrite: func(call int) error {
				if call == 0 {
					close(lc.frameEnding)
				}
				if call == cancelAtItem-1 {
					cancelReq()
				}
				return nil
			},
		}

		a.HandleMappings(pw, req)

		dec := json.NewDecoder(strings.NewReader(rec.buf.String()))
		count, sawEnd := 0, false
		for {
			var m models.TestMockMapping
			if derr := dec.Decode(&m); derr != nil {
				break
			}
			if m.StreamEnd {
				sawEnd = true
			} else {
				count++
			}
		}
		if count > cancelAtItem || sawEnd {
			t.Fatalf("HandleMappings kept draining after context cancel: wrote %d of %d mappings, sawEnd=%v", count, total, sawEnd)
		}
	})

	t.Run("HandleOutgoing", func(t *testing.T) {
		lc := &serverLifecycle{
			stopping:     make(chan struct{}),
			frameEnding:  make(chan struct{}),
			frameStreams: newStreamClients(),
		}
		reqCtx, cancelReq := context.WithCancel(context.Background())
		defer cancelReq()
		ctx := context.WithValue(reqCtx, serverLifecycleKey{}, lc)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1/outgoing", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}

		mocks := make(chan *models.Mock, total)
		for i := 0; i < total; i++ {
			mocks <- &models.Mock{Name: fmt.Sprintf("mock-%d", i), Kind: models.HTTP}
		}
		a := &Agent{logger: zap.NewNop(), svc: streamsSvc{mocks: mocks}}
		rec := newFlushableRecorder()
		pw := &pacedFrameResponseWriter{
			ResponseWriter: rec,
			flusher:        rec,
			onFlush: func(call int) {
				if call == 1 {
					close(lc.frameEnding)
				}
				if call == cancelAtItem {
					cancelReq()
				}
			},
		}

		a.HandleOutgoing(pw, req)

		dec := gob.NewDecoder(strings.NewReader(rec.buf.String()))
		count, sawEnd := 0, false
		for {
			var m models.Mock
			if derr := dec.Decode(&m); derr != nil {
				break
			}
			if m.Kind == models.StreamEndKind {
				sawEnd = true
			} else {
				count++
			}
		}
		if count > cancelAtItem || sawEnd {
			t.Fatalf("HandleOutgoing kept draining after context cancel: wrote %d of %d mocks, sawEnd=%v", count, total, sawEnd)
		}
	})

	t.Run("HandleIncoming", func(t *testing.T) {
		origWM := syncmgr.Get().Watermark()
		syncmgr.Get().SetWatermark(nil)
		t.Cleanup(func() { syncmgr.Get().SetWatermark(origWM) })

		lc := &serverLifecycle{
			stopping:     make(chan struct{}),
			frameEnding:  make(chan struct{}),
			frameStreams: newStreamClients(),
		}
		reqCtx, cancelReq := context.WithCancel(context.Background())
		defer cancelReq()
		ctx := context.WithValue(reqCtx, serverLifecycleKey{}, lc)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1/incoming", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}

		tcs := make(chan *models.TestCase, total)
		for i := 0; i < total; i++ {
			tcs <- windowedNow(fmt.Sprintf("tc-%d", i))
		}
		a := &Agent{logger: zap.NewNop(), svc: streamsSvc{tc: tcs}}
		rec := newFlushableRecorder()
		pw := &pacedFrameResponseWriter{
			ResponseWriter: rec,
			flusher:        rec,
			onFlush: func(call int) {
				if call == 1 {
					close(lc.frameEnding)
				}
				if call == cancelAtItem {
					cancelReq()
				}
			},
		}

		a.HandleIncoming(pw, req)

		_, params, err := mime.ParseMediaType(rec.Header().Get("Content-Type"))
		if err != nil {
			t.Fatalf("parse incoming Content-Type: %v", err)
		}
		mr := multipart.NewReader(strings.NewReader(rec.buf.String()), params["boundary"])
		count, sawEnd := 0, false
		for {
			part, perr := mr.NextPart()
			if perr != nil {
				break
			}
			switch part.FormName() {
			case models.StreamEndPart:
				sawEnd = true
			case "metadata":
				count++
			}
			_ = part.Close()
		}
		if count > cancelAtItem || sawEnd {
			t.Fatalf("HandleIncoming kept draining after context cancel: wrote %d of %d test cases, sawEnd=%v", count, total, sawEnd)
		}
	})
}

// TestTrackFrameProgress_SkipsManagedDrainClients verifies that managed-drain
// clients do not advance lc.frameProgress, while unheld streams do.
func TestTrackFrameProgress_SkipsManagedDrainClients(t *testing.T) {
	lc := &serverLifecycle{
		stopping:     make(chan struct{}),
		frameEnding:  make(chan struct{}),
		frameStreams: newStreamClients(),
		frameConns:   newFrameConnTracker(),
	}
	baseCtx := context.WithValue(context.Background(), serverLifecycleKey{}, lc)

	for _, hdr := range []string{models.DrainsAfterStopHeader, models.DrainsOnAgentStopHeader} {
		req, err := http.NewRequestWithContext(baseCtx, http.MethodPost, "http://127.0.0.1/mappings", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(hdr, "true")
		rec := newFlushableRecorder()
		w, stop := trackFrameProgress(rec, req)
		if _, err := w.Write([]byte("managed")); err != nil {
			t.Fatalf("Write(%s): %v", hdr, err)
		}
		stop()
		if got := lc.frameProgress.Load(); got != 0 {
			t.Fatalf("managed-drain (%s) advanced frameProgress to %d, want 0", hdr, got)
		}
	}

	req, err := http.NewRequestWithContext(baseCtx, http.MethodPost, "http://127.0.0.1/mappings", nil)
	if err != nil {
		t.Fatal(err)
	}
	rec := newFlushableRecorder()
	w, stop := trackFrameProgress(rec, req)
	if _, err := w.Write([]byte("unheld")); err != nil {
		t.Fatalf("Write(unheld): %v", err)
	}
	stop()
	if got := lc.frameProgress.Load(); got != 6 {
		t.Fatalf("unheld frameProgress = %d, want 6", got)
	}
}

// TestStartAgentServer_TCPAckProgressExtendsBlockedFrameWrite verifies that
// Phase 2 extends the drain window when TCP_INFO ACK progress advances on the
// stream's tracked connection (populated via srv.ConnContext) even while the
// handler's Write call is blocked and lc.frameProgress does not advance.
func TestStartAgentServer_TCPAckProgressExtendsBlockedFrameWrite(t *testing.T) {
	origTimeout, origMargin, origCap := shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap
	origAfterFE, origAcked := afterFrameEndingClosed, tcpBytesAckedFn
	shutdownTimeout = 600 * time.Millisecond
	frameStreamDrainMargin = 250 * time.Millisecond
	frameStreamDrainMaxCap = 4 * time.Second

	var (
		mu             sync.Mutex
		afterFE        bool
		ackSeq         uint64
		postFESamples  int
		sawNonNilConn  bool
		releaseWrite   = make(chan struct{})
		releaseOnce    sync.Once
		releaseUnblock = func() { releaseOnce.Do(func() { close(releaseWrite) }) }
	)
	afterFrameEndingClosed = func() {
		mu.Lock()
		afterFE = true
		mu.Unlock()
	}
	tcpBytesAckedFn = func(c net.Conn) (uint64, bool) {
		if c == nil {
			return 0, false
		}
		mu.Lock()
		sawNonNilConn = true
		ackSeq += 4096
		v := ackSeq
		if afterFE {
			postFESamples++
			// Release the blocked write only after Phase 2 has sampled ACK
			// progress at the end of the first drain window AND extended into
			// a second drain window.
			if postFESamples >= 2 {
				releaseUnblock()
			}
		}
		mu.Unlock()
		return v, true
	}
	t.Cleanup(func() {
		releaseUnblock()
		shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap = origTimeout, origMargin, origCap
		afterFrameEndingClosed, tcpBytesAckedFn = origAfterFE, origAcked
	})

	holder, port, _ := grabPort(t)
	_ = holder.Close()

	maps := make(chan models.TestMockMapping, 2)
	maps <- models.TestMockMapping{TestName: "ack-extended-frame"}

	a := &Agent{logger: zap.NewNop(), svc: streamsSvc{maps: maps}}
	writeBlocked := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, _ := w.(http.Flusher)
		pw := &pacedFrameResponseWriter{
			ResponseWriter: w,
			flusher:        f,
			onWrite: func(call int) error {
				if call == 0 {
					close(writeBlocked)
					select {
					case <-releaseWrite:
					case <-r.Context().Done():
						return r.Context().Err()
					}
				}
				return nil
			},
		}
		a.HandleMappings(pw, r)
	})

	core, logs := observer.New(zap.InfoLevel)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		StartAgentServer(ctx, zap.New(core), port, false, handler)
	}()
	waitAgentServerListening(t, port)

	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	resp, err := (&http.Client{Transport: tr}).Post(
		fmt.Sprintf("http://127.0.0.1:%d/agent/mappings", port),
		"application/json",
		strings.NewReader("{}"),
	)
	if err != nil {
		t.Fatalf("POST /agent/mappings: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	select {
	case <-writeBlocked:
	case <-time.After(3 * time.Second):
		t.Fatal("HandleMappings did not reach blocked first write")
	}

	type mapRes struct {
		names  []string
		marker bool
		err    error
	}
	got := make(chan mapRes, 1)
	go func() {
		dec := json.NewDecoder(resp.Body)
		var res mapRes
		for {
			var m models.TestMockMapping
			if derr := dec.Decode(&m); derr != nil {
				if !errors.Is(derr, io.EOF) {
					res.err = derr
				}
				got <- res
				return
			}
			if m.StreamEnd {
				res.marker = true
			} else {
				res.names = append(res.names, m.TestName)
			}
		}
	}()

	cancel()

	select {
	case res := <-got:
		if res.err != nil {
			t.Fatalf("mapping decode error: %v", res.err)
		}
		if len(res.names) != 1 || res.names[0] != "ack-extended-frame" || !res.marker {
			t.Fatalf("got mappings=%v marker=%v, want [ack-extended-frame] with StreamEnd", res.names, res.marker)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("mapping stream never ended")
	}
	select {
	case <-serverDone:
	case <-time.After(5 * time.Second):
		t.Fatal("StartAgentServer never returned")
	}
	mu.Lock()
	gotConn, gotSamples := sawNonNilConn, postFESamples
	mu.Unlock()
	if !gotConn || gotSamples < 2 {
		t.Fatalf("expected >=2 post-frameEnding TCP ACK samples on tracked conn, got sawNonNilConn=%v samples=%d", gotConn, gotSamples)
	}
	if errs := logs.FilterLevelExact(zap.ErrorLevel).All(); len(errs) != 0 {
		t.Fatalf("unexpected error logs: %v", errs)
	}
}

// TestStartAgentServer_StreamStallingAfterOneDrainWindowTimesOutPromptly
// verifies that Phase 2 rebases its progress baseline after each drain window:
// a stream that writes one frame during the first post-frameEnding window and
// then stalls must time out after one stalled margin window rather than being
// held open until frameStreamDrainMaxCap.
func TestStartAgentServer_StreamStallingAfterOneDrainWindowTimesOutPromptly(t *testing.T) {
	origTimeout, origMargin, origCap := shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap
	shutdownTimeout = 400 * time.Millisecond
	frameStreamDrainMargin = 200 * time.Millisecond
	frameStreamDrainMaxCap = 4 * time.Second
	t.Cleanup(func() {
		shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap = origTimeout, origMargin, origCap
	})

	holder, port, _ := grabPort(t)
	_ = holder.Close()

	maps := make(chan models.TestMockMapping, 4)
	maps <- models.TestMockMapping{TestName: "active-window-1"}
	maps <- models.TestMockMapping{TestName: "stalled-window-2"}

	a := &Agent{logger: zap.NewNop(), svc: streamsSvc{maps: maps}}
	ready := make(chan struct{})
	stalled := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, _ := w.(http.Flusher)
		pw := &pacedFrameResponseWriter{
			ResponseWriter: w,
			flusher:        f,
			onWrite: func(call int) error {
				if call == 0 {
					close(ready)
					// Wait until frameEnding closes so this write lands inside
					// Phase 2's first drain window and triggers exactly one
					// progress extension.
					select {
					case <-serverFrameEnding(r.Context()):
						return nil
					case <-r.Context().Done():
						return r.Context().Err()
					}
				}
				if call == 1 {
					close(stalled)
				}
				select {
				case <-r.Context().Done():
					return r.Context().Err()
				case <-release:
					return errors.New("stalled write released")
				}
			},
		}
		a.HandleMappings(pw, r)
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		StartAgentServer(ctx, zap.NewNop(), port, false, handler)
	}()
	waitAgentServerListening(t, port)

	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	resp, err := (&http.Client{Transport: tr}).Post(
		fmt.Sprintf("http://127.0.0.1:%d/agent/mappings", port),
		"application/json",
		strings.NewReader("{}"),
	)
	if err != nil {
		t.Fatalf("POST /agent/mappings: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		_, _ = io.Copy(io.Discard, resp.Body)
	}()
	t.Cleanup(func() {
		_ = resp.Body.Close()
		<-readDone
	})

	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		t.Fatal("HandleMappings did not reach first frame write")
	}

	start := time.Now()
	cancel()

	select {
	case <-stalled:
	case <-time.After(3 * time.Second):
		t.Fatal("HandleMappings did not stall on second frame")
	}

	select {
	case <-serverDone:
		elapsed := time.Since(start)
		// Expect one extension (~600ms), never held to hardCap (~4.4s).
		if elapsed < 500*time.Millisecond {
			t.Fatalf("StartAgentServer exited in %v; expected one progress extension past shutdownTimeout=400ms", elapsed)
		}
		if elapsed >= 2*time.Second {
			t.Fatalf("StartAgentServer took %v; stream stalling after one active window should stop after one margin window, not extend toward drainMaxCap", elapsed)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("StartAgentServer did not time out on stalled stream")
	}
}

// TestFrameConnTracker_UntrackRemovesConnectionAndStopsSampling verifies that
// untracking an ended frame stream removes its connection from frameConnTracker
// (preventing connection map leaks) and stops sampling it on subsequent
// advance calls.
func TestFrameConnTracker_UntrackRemovesConnectionAndStopsSampling(t *testing.T) {
	c1a, c1b := net.Pipe()
	defer func() { _ = c1a.Close(); _ = c1b.Close() }()
	c2a, c2b := net.Pipe()
	defer func() { _ = c2a.Close(); _ = c2b.Close() }()

	var (
		mu      sync.Mutex
		seq     = make(map[net.Conn]uint64)
		sampled = make(map[net.Conn]int)
	)
	tracker := &frameConnTracker{
		conns: make(map[net.Conn]uint64),
		ackedFn: func(c net.Conn) (uint64, bool) {
			mu.Lock()
			defer mu.Unlock()
			sampled[c]++
			seq[c] += 1024
			return seq[c], true
		},
	}

	untrack1 := tracker.track(c1a)
	untrack2 := tracker.track(c2a)

	tracker.mu.Lock()
	gotLen := len(tracker.conns)
	tracker.mu.Unlock()
	if gotLen != 2 {
		t.Fatalf("tracked conns = %d, want 2", gotLen)
	}

	mu.Lock()
	clear(sampled)
	mu.Unlock()
	if delta := tracker.advance(); delta != 2048 {
		t.Fatalf("advance with 2 tracked conns = %d, want 2048", delta)
	}
	mu.Lock()
	s1, s2 := sampled[c1a], sampled[c2a]
	clear(sampled)
	mu.Unlock()
	if s1 != 1 || s2 != 1 {
		t.Fatalf("sampled counts before untrack = (%d, %d), want (1, 1)", s1, s2)
	}

	// Untrack c1a twice to verify idempotency.
	untrack1()
	untrack1()

	tracker.mu.Lock()
	gotLen = len(tracker.conns)
	_, c1StillPresent := tracker.conns[c1a]
	tracker.mu.Unlock()
	if gotLen != 1 || c1StillPresent {
		t.Fatalf("after untrack(c1): len=%d c1Present=%v, want len=1 c1Present=false", gotLen, c1StillPresent)
	}

	if delta := tracker.advance(); delta != 1024 {
		t.Fatalf("advance after untrack(c1) = %d, want 1024", delta)
	}
	mu.Lock()
	s1, s2 = sampled[c1a], sampled[c2a]
	clear(sampled)
	mu.Unlock()
	if s1 != 0 || s2 != 1 {
		t.Fatalf("sampled counts after untrack(c1) = (%d, %d), want (0, 1)", s1, s2)
	}

	untrack2()
	tracker.mu.Lock()
	gotLen = len(tracker.conns)
	tracker.mu.Unlock()
	if gotLen != 0 {
		t.Fatalf("after untrack(c2): len=%d, want 0", gotLen)
	}
	if delta := tracker.advance(); delta != 0 {
		t.Fatalf("advance with no tracked conns = %d, want 0", delta)
	}

	// Also verify trackFrameProgress wires untrack through serverLifecycle.
	lc := &serverLifecycle{
		stopping:     make(chan struct{}),
		frameEnding:  make(chan struct{}),
		frameStreams: newStreamClients(),
		frameConns:   tracker,
	}
	ctx := context.WithValue(context.Background(), serverLifecycleKey{}, lc)
	ctx = context.WithValue(ctx, frameConnKey{}, c1a)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1/mappings", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, untrackReq := trackFrameProgress(newFlushableRecorder(), req)
	tracker.mu.Lock()
	gotLen = len(tracker.conns)
	tracker.mu.Unlock()
	if gotLen != 1 {
		t.Fatalf("trackFrameProgress tracked conns = %d, want 1", gotLen)
	}
	untrackReq()
	tracker.mu.Lock()
	gotLen = len(tracker.conns)
	tracker.mu.Unlock()
	if gotLen != 0 {
		t.Fatalf("after trackFrameProgress untrack: len=%d, want 0", gotLen)
	}
}

type scriptableResponseWriter struct {
	header  http.Header
	writeFn func(p []byte) (int, error)
}

func (s *scriptableResponseWriter) Header() http.Header         { return s.header }
func (s *scriptableResponseWriter) WriteHeader(int)             {}
func (s *scriptableResponseWriter) Write(p []byte) (int, error) { return s.writeFn(p) }

// TestFrameProgressWriter_CountsOnlyWrittenBytesAndChunksLargeWrites verifies
// that frameProgress advances strictly by bytes actually written (zero on
// failed writes, partial count on short writes) and chunks large slices into
// bounded <= frameProgressWriteChunk inner writes.
func TestFrameProgressWriter_CountsOnlyWrittenBytesAndChunksLargeWrites(t *testing.T) {
	lc := &serverLifecycle{
		stopping:     make(chan struct{}),
		frameEnding:  make(chan struct{}),
		frameStreams: newStreamClients(),
	}

	failRW := &scriptableResponseWriter{
		header: make(http.Header),
		writeFn: func([]byte) (int, error) {
			return 0, errors.New("broken pipe")
		},
	}
	fw := &frameProgressWriter{ResponseWriter: failRW, lc: lc}
	if _, err := fw.Write([]byte("payload")); err == nil {
		t.Fatal("expected write error")
	}
	if got := lc.frameProgress.Load(); got != 0 {
		t.Fatalf("failed write advanced frameProgress to %d, want 0", got)
	}

	partialRW := &scriptableResponseWriter{
		header: make(http.Header),
		writeFn: func([]byte) (int, error) {
			return 3, errors.New("short write")
		},
	}
	pw := &frameProgressWriter{ResponseWriter: partialRW, lc: lc}
	if n, err := pw.Write([]byte("payload")); err == nil || n != 3 {
		t.Fatalf("partial write got (%d, %v), want (3, err)", n, err)
	}
	if got := lc.frameProgress.Load(); got != 3 {
		t.Fatalf("partial write advanced frameProgress to %d, want 3", got)
	}

	var (
		innerCalls int
		maxChunk   int
	)
	chunkRW := &scriptableResponseWriter{
		header: make(http.Header),
		writeFn: func(p []byte) (int, error) {
			innerCalls++
			if len(p) > maxChunk {
				maxChunk = len(p)
			}
			return len(p), nil
		},
	}
	lc.frameProgress.Store(0)
	cw := &frameProgressWriter{ResponseWriter: chunkRW, lc: lc}
	big := make([]byte, 3*frameProgressWriteChunk+17)
	n, err := cw.Write(big)
	if err != nil || n != len(big) {
		t.Fatalf("chunked write got (%d, %v), want (%d, nil)", n, err, len(big))
	}
	if innerCalls != 4 || maxChunk != frameProgressWriteChunk {
		t.Fatalf("chunked write calls=%d maxChunk=%d, want 4 and %d", innerCalls, maxChunk, frameProgressWriteChunk)
	}
	if got := lc.frameProgress.Load(); got != uint64(len(big)) {
		t.Fatalf("chunked write frameProgress=%d, want %d", got, len(big))
	}
}

// TestFrameStreamWritersEnforceNonHTMLHeaders verifies that frame-stream
// handlers emit explicit non-HTML Content-Type and X-Content-Type-Options:
// nosniff headers, and that the streaming ResponseWriter wrappers defensively
// default to a non-HTML Content-Type + nosniff if a caller writes without
// setting one first while preserving any explicit caller Content-Type.
func TestFrameStreamWritersEnforceNonHTMLHeaders(t *testing.T) {
	t.Run("frameProgressWriter sets fallback non-HTML headers and preserves explicit Content-Type", func(t *testing.T) {
		lc := &serverLifecycle{
			stopping:     make(chan struct{}),
			frameEnding:  make(chan struct{}),
			frameStreams: newStreamClients(),
		}
		recDefault := newFlushableRecorder()
		wDefault := &frameProgressWriter{ResponseWriter: recDefault, flusher: recDefault, lc: lc}
		if _, err := wDefault.Write([]byte("<script>alert(1)</script>")); err != nil {
			t.Fatalf("Write: %v", err)
		}
		if got := recDefault.Header().Get("Content-Type"); got != "application/octet-stream" {
			t.Fatalf("fallback Content-Type = %q, want application/octet-stream", got)
		}
		if got := recDefault.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("fallback X-Content-Type-Options = %q, want nosniff", got)
		}
		if got := lc.frameProgress.Load(); got == 0 {
			t.Fatal("expected frameProgress to advance after Write")
		}

		recExplicit := newFlushableRecorder()
		recExplicit.Header().Set("Content-Type", "application/json")
		wExplicit := &frameProgressWriter{ResponseWriter: recExplicit, flusher: recExplicit, lc: lc}
		if _, err := wExplicit.Write([]byte(`{"ok":true}`)); err != nil {
			t.Fatalf("Write: %v", err)
		}
		if got := recExplicit.Header().Get("Content-Type"); got != "application/json" {
			t.Fatalf("explicit Content-Type = %q, want application/json", got)
		}
		if got := recExplicit.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
		}
	})

	t.Run("flushOnWrite sets fallback text/plain + nosniff and preserves explicit Content-Type", func(t *testing.T) {
		recDefault := newFlushableRecorder()
		fDefault := &flushOnWrite{w: recDefault, flusher: recDefault}
		if _, err := fDefault.Write([]byte("CLIENT_RANDOM 00 11\n")); err != nil {
			t.Fatalf("Write: %v", err)
		}
		if got := recDefault.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
			t.Fatalf("fallback Content-Type = %q, want text/plain; charset=utf-8", got)
		}
		if got := recDefault.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("fallback X-Content-Type-Options = %q, want nosniff", got)
		}

		recExplicit := newFlushableRecorder()
		recExplicit.Header().Set("Content-Type", "application/octet-stream")
		fExplicit := &flushOnWrite{w: recExplicit, flusher: recExplicit}
		if _, err := fExplicit.Write([]byte("raw")); err != nil {
			t.Fatalf("Write: %v", err)
		}
		if got := recExplicit.Header().Get("Content-Type"); got != "application/octet-stream" {
			t.Fatalf("explicit Content-Type = %q, want application/octet-stream", got)
		}
		if got := recExplicit.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
		}
	})

	t.Run("recording frame handlers set explicit non-HTML Content-Type and nosniff", func(t *testing.T) {
		origWM := syncmgr.Get().Watermark()
		syncmgr.Get().SetWatermark(nil)
		t.Cleanup(func() { syncmgr.Get().SetWatermark(origWM) })

		tcs := make(chan *models.TestCase)
		close(tcs)
		mocks := make(chan *models.Mock)
		close(mocks)
		maps := make(chan models.TestMockMapping)
		close(maps)
		a := &Agent{logger: zap.NewNop(), svc: streamsSvc{tc: tcs, mocks: mocks, maps: maps}}

		for _, tc := range []struct {
			name            string
			handler         http.HandlerFunc
			wantContentPref string
		}{
			{"HandleIncoming", a.HandleIncoming, "multipart/mixed;"},
			{"HandleOutgoing", a.HandleOutgoing, "application/x-gob"},
			{"HandleMappings", a.HandleMappings, "application/json"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req, err := http.NewRequest(http.MethodPost, "http://127.0.0.1/stream", strings.NewReader(`{}`))
				if err != nil {
					t.Fatal(err)
				}
				rec := newFlushableRecorder()
				tc.handler(rec, req)
				if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, tc.wantContentPref) {
					t.Fatalf("%s Content-Type = %q, want prefix %q", tc.name, ct, tc.wantContentPref)
				}
				if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
					t.Fatalf("%s X-Content-Type-Options = %q, want nosniff", tc.name, got)
				}
			})
		}
	})
}

// TestStartAgentServer_UnannouncedShutdownPreservesComposeRecreate reproduces
// the compose dependency-retry recreate failure where docker compose stops and
// recreates an idle agent container before the application has ever started
// (NoticeClientsHold == false, so AnnounceStop is never called).
//
// During that unannounced shutdown:
//  1. HandleStopNotice must answer 503 Service Unavailable — never an implicit
//     200 OK — so WatchAgentStop retries against the recreated agent instead
//     of triggering a false compose drain and deadlocking teardown.
//  2. HandleSettleContainers must answer 503 Service Unavailable rather than
//     an implicit 200 OK with an empty body.
//  3. Managed-drain recording frame streams (DrainsOnAgentStopHeader: true)
//     must exit promptly in Phase 1 WITHOUT emitting a StreamEnd marker so the
//     CLI's resumeStream loop reconnects to the recreated agent instead of
//     closing the channels permanently.
func TestStartAgentServer_UnannouncedShutdownPreservesComposeRecreate(t *testing.T) {
	t.Run("HandleStopNotice returns 503 on unannounced shutdown and WatchAgentStop stays open across recreate", func(t *testing.T) {
		freshStopNotice(t)
		holder, port, _ := grabPort(t)
		_ = holder.Close()

		a := &Agent{logger: zap.NewNop()}
		entered := make(chan struct{}, 4)
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != models.StopNoticePath {
				http.NotFound(w, r)
				return
			}
			select {
			case entered <- struct{}{}:
			default:
			}
			a.HandleStopNotice(w, r)
		})

		core1, logs1 := observer.New(zap.InfoLevel)
		ctx1, cancel1 := context.WithCancel(context.Background())
		defer cancel1()
		server1Done := make(chan struct{})
		go func() {
			defer close(server1Done)
			StartAgentServer(ctx1, zap.New(core1), port, false, handler)
		}()
		waitAgentServerListening(t, port)

		// Start both a direct raw GET and a real AgentClient.WatchAgentStop.
		tr := &http.Transport{}
		t.Cleanup(tr.CloseIdleConnections)
		rawClient := &http.Client{Transport: tr}
		rawStatus := make(chan int, 1)
		rawErr := make(chan error, 1)
		go func() {
			resp, err := rawClient.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, models.StopNoticePath))
			if err != nil {
				rawErr <- err
				return
			}
			_ = resp.Body.Close()
			rawStatus <- resp.StatusCode
		}()

		cfg := &config.Config{}
		cfg.Agent.AgentURI = fmt.Sprintf("http://127.0.0.1:%d", port)
		watchCtx, cancelWatch := context.WithCancel(context.Background())
		defer cancelWatch()
		agentClient := httpclient.New(zap.NewNop(), nil, cfg)
		stopping := agentClient.WatchAgentStop(watchCtx)

		// Wait until both the direct poll and WatchAgentStop have reached HandleStopNotice.
		for i := 0; i < 2; i++ {
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for stop-notice poll %d to reach handler", i+1)
			}
		}

		// Shut down the first agent WITHOUT calling AnnounceStop (idle compose recreate).
		cancel1()

		select {
		case err := <-rawErr:
			t.Fatalf("raw HandleStopNotice request failed: %v", err)
		case code := <-rawStatus:
			if code != http.StatusServiceUnavailable {
				t.Fatalf("unannounced shutdown HandleStopNotice status = %d, want 503", code)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("raw HandleStopNotice did not return on server shutdown")
		}

		select {
		case <-server1Done:
		case <-time.After(2 * time.Second):
			t.Fatal("first StartAgentServer did not return promptly on unannounced shutdown")
		}
		if logs1.FilterMessage("HTTP server shutdown did not complete; check for long-running handlers or increase shutdown timeout").Len() > 0 {
			t.Fatalf("unexpected shutdown timeout error: %v", logs1.All())
		}

		// WatchAgentStop must NOT close on the unannounced 503 shutdown.
		select {
		case <-stopping:
			t.Fatal("WatchAgentStop closed on unannounced agent shutdown (false AnnounceStop)")
		case <-time.After(200 * time.Millisecond):
		}

		// Start the recreated agent on the same port and wait for WatchAgentStop to reconnect.
		ctx2, cancel2 := context.WithCancel(context.Background())
		defer cancel2()
		server2Done := make(chan struct{})
		go func() {
			defer close(server2Done)
			StartAgentServer(ctx2, zap.NewNop(), port, false, handler)
		}()
		waitAgentServerListening(t, port)

		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("WatchAgentStop did not reconnect to recreated agent")
		}

		// Still open until the recreated agent genuinely announces a stop.
		select {
		case <-stopping:
			t.Fatal("WatchAgentStop closed before recreated agent called AnnounceStop")
		case <-time.After(150 * time.Millisecond):
		}

		AnnounceStop()

		select {
		case <-stopping:
		case <-time.After(2 * time.Second):
			t.Fatal("WatchAgentStop did not close after recreated agent called AnnounceStop")
		}

		cancel2()
		select {
		case <-server2Done:
		case <-time.After(2 * time.Second):
			t.Fatal("second StartAgentServer did not return")
		}
	})

	t.Run("HandleStopNotice still returns 204 when stop was announced", func(t *testing.T) {
		freshStopNotice(t)
		holder, port, _ := grabPort(t)
		_ = holder.Close()

		a := &Agent{logger: zap.NewNop()}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		serverDone := make(chan struct{})
		go func() {
			defer close(serverDone)
			StartAgentServer(ctx, zap.NewNop(), port, false, http.HandlerFunc(a.HandleStopNotice))
		}()
		waitAgentServerListening(t, port)

		AnnounceStop()

		tr := &http.Transport{}
		t.Cleanup(tr.CloseIdleConnections)
		resp, err := (&http.Client{Transport: tr}).Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, models.StopNoticePath))
		if err != nil {
			t.Fatalf("GET %s: %v", models.StopNoticePath, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("announced HandleStopNotice status = %d, want 204", resp.StatusCode)
		}

		cancel()
		select {
		case <-serverDone:
		case <-time.After(2 * time.Second):
			t.Fatal("StartAgentServer did not return")
		}
	})

	t.Run("HandleStopNotice returns 204 when AnnounceStop races with lc.stopping mid-wait", func(t *testing.T) {
		// Trigger AnnounceStop inside nonCaptureContext's Value lookup (after
		// the entry fast path has fallen through) while lc.stopping is already
		// closed, so both stopNotice.announced and ctx.Done() are closed when
		// HandleStopNotice reaches its wait select. Over 64 iterations Go's
		// pseudo-random select hits case <-ctx.Done() with probability
		// 1 - 2^-64, exercising the second announced check inside ctx.Done().
		for i := 0; i < 64; i++ {
			freshStopNotice(t)
			lc := &serverLifecycle{
				stopping:     make(chan struct{}),
				frameEnding:  make(chan struct{}),
				frameStreams: newStreamClients(),
			}
			close(lc.stopping)
			base := context.WithValue(context.Background(), serverLifecycleKey{}, lc)
			ctx := &lifecycleLookupHookCtx{
				Context: base,
				onLookup: func() {
					AnnounceStop()
				},
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1"+models.StopNoticePath, nil)
			if err != nil {
				t.Fatal(err)
			}
			a := &Agent{logger: zap.NewNop()}
			rec := newFlushableRecorder()
			a.HandleStopNotice(rec, req)
			if rec.Code != http.StatusNoContent {
				t.Fatalf("iter %d: HandleStopNotice answered %d when AnnounceStop raced lc.stopping, want 204", i, rec.Code)
			}
		}
	})

	t.Run("HandleSettleContainers returns 503 on server shutdown instead of implicit 200", func(t *testing.T) {
		saved := containerkey.Default
		t.Cleanup(func() { containerkey.Default = saved })
		containerkey.UsePushed()
		if err := containerkey.ApplySnapshot(containerkey.Snapshot{
			Source:     "cli",
			Seq:        1,
			Settles:    true,
			Containers: []containerkey.SnapshotContainer{},
		}); err != nil {
			t.Fatal(err)
		}

		holder, port, _ := grabPort(t)
		_ = holder.Close()

		a := &Agent{logger: zap.NewNop()}
		entered := make(chan struct{})
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(entered)
			a.HandleSettleContainers(w, r)
		})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		serverDone := make(chan struct{})
		go func() {
			defer close(serverDone)
			StartAgentServer(ctx, zap.NewNop(), port, false, handler)
		}()
		waitAgentServerListening(t, port)

		tr := &http.Transport{}
		t.Cleanup(tr.CloseIdleConnections)
		statusCh := make(chan int, 1)
		errCh := make(chan error, 1)
		go func() {
			resp, err := (&http.Client{Transport: tr}).Get(fmt.Sprintf("http://127.0.0.1:%d/agent/containers/settle?after=0", port))
			if err != nil {
				errCh <- err
				return
			}
			_ = resp.Body.Close()
			statusCh <- resp.StatusCode
		}()

		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("HandleSettleContainers never entered")
		}
		// Give AwaitSettleAsk a moment to park on ctx.Done().
		time.Sleep(25 * time.Millisecond)

		cancel()

		select {
		case err := <-errCh:
			t.Fatalf("GET /agent/containers/settle failed: %v", err)
		case code := <-statusCh:
			if code != http.StatusServiceUnavailable {
				t.Fatalf("HandleSettleContainers shutdown status = %d, want 503", code)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("HandleSettleContainers did not return on server shutdown")
		}
		select {
		case <-serverDone:
		case <-time.After(2 * time.Second):
			t.Fatal("StartAgentServer did not return promptly")
		}
	})

	for _, drainHeader := range []string{models.DrainsOnAgentStopHeader, models.DrainsAfterStopHeader} {
		t.Run("managed-drain streams ("+drainHeader+") exit promptly without StreamEnd marker on unannounced shutdown", func(t *testing.T) {
			freshStopNotice(t)
			origTimeout := shutdownTimeout
			origMargin := frameStreamDrainMargin
			// Deliberately long Phase-2 wait: if managed-drain streams mistakenly
			// attached to lc.frameStreams, shutdown would wait 4.5s instead of
			// exiting immediately in Phase 1.
			shutdownTimeout = 5 * time.Second
			frameStreamDrainMargin = 500 * time.Millisecond
			defer func() {
				shutdownTimeout = origTimeout
				frameStreamDrainMargin = origMargin
			}()

			holder, port, _ := grabPort(t)
			_ = holder.Close()

			tcCh := make(chan *models.TestCase)
			mockCh := make(chan *models.Mock)
			mapCh := make(chan models.TestMockMapping)
			a := &Agent{
				logger: zap.NewNop(),
				svc:    streamsSvc{tc: tcCh, mocks: mockCh, maps: mapCh},
			}
			mux := http.NewServeMux()
			mux.HandleFunc("/incoming", a.HandleIncoming)
			mux.HandleFunc("/outgoing", a.HandleOutgoing)
			mux.HandleFunc("/mappings", a.HandleMappings)

			core, logs := observer.New(zap.InfoLevel)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			serverDone := make(chan struct{})
			go func() {
				defer close(serverDone)
				StartAgentServer(ctx, zap.New(core), port, false, mux)
			}()
			waitAgentServerListening(t, port)

			tr := &http.Transport{}
			t.Cleanup(tr.CloseIdleConnections)
			client := &http.Client{Transport: tr}
			openStream := func(path, body string) *http.Response {
				req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d%s", port, path), strings.NewReader(body))
				if err != nil {
					t.Fatalf("new request %s: %v", path, err)
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set(drainHeader, "true")
				resp, err := client.Do(req)
				if err != nil {
					t.Fatalf("POST %s: %v", path, err)
				}
				if resp.StatusCode != http.StatusOK {
					_ = resp.Body.Close()
					t.Fatalf("POST %s status = %d, want 200", path, resp.StatusCode)
				}
				return resp
			}

			inResp := openStream("/incoming", `{}`)
			defer func() { _ = inResp.Body.Close() }()
			outResp := openStream("/outgoing", `{}`)
			defer func() { _ = outResp.Body.Close() }()
			mapResp := openStream("/mappings", `{}`)
			defer func() { _ = mapResp.Body.Close() }()

			inMarker := make(chan bool, 1)
			go func() {
				_, params, err := mime.ParseMediaType(inResp.Header.Get("Content-Type"))
				if err != nil {
					inMarker <- true
					return
				}
				mr := multipart.NewReader(inResp.Body, params["boundary"])
				for {
					part, err := mr.NextPart()
					if err != nil {
						inMarker <- false
						return
					}
					if part.FormName() == models.StreamEndPart {
						inMarker <- true
						return
					}
				}
			}()

			outMarker := make(chan bool, 1)
			go func() {
				dec := gob.NewDecoder(outResp.Body)
				for {
					var m models.Mock
					if err := dec.Decode(&m); err != nil {
						outMarker <- false
						return
					}
					if m.Kind == models.StreamEndKind {
						outMarker <- true
						return
					}
				}
			}()

			mapMarker := make(chan bool, 1)
			go func() {
				dec := json.NewDecoder(mapResp.Body)
				for {
					var m models.TestMockMapping
					if err := dec.Decode(&m); err != nil {
						mapMarker <- false
						return
					}
					if m.StreamEnd {
						mapMarker <- true
						return
					}
				}
			}()

			// Cancel StartAgentServer without AnnounceStop or EndRecordingStreams.
			start := time.Now()
			cancel()

			if got := <-inMarker; got {
				t.Fatal("HandleIncoming emitted StreamEndPart on unannounced shutdown; would prevent resumeStream")
			}
			if got := <-outMarker; got {
				t.Fatal("HandleOutgoing emitted StreamEndKind on unannounced shutdown; would prevent resumeStream")
			}
			if got := <-mapMarker; got {
				t.Fatal("HandleMappings emitted StreamEnd on unannounced shutdown; would prevent resumeStream")
			}
			select {
			case <-serverDone:
				if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
					t.Fatalf("StartAgentServer took %v to shut down managed-drain streams; expected immediate Phase-1 exit", elapsed)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("StartAgentServer stalled waiting on managed-drain streams")
			}
			if logs.FilterMessage("HTTP server shutdown did not complete; check for long-running handlers or increase shutdown timeout").Len() > 0 {
				t.Fatalf("unexpected shutdown timeout error: %v", logs.All())
			}
		})
	}

	t.Run("attachFrameStream skips managed-drain clients and tracks unheld streams", func(t *testing.T) {
		for _, drainHeader := range []string{models.DrainsOnAgentStopHeader, models.DrainsAfterStopHeader} {
			lc := &serverLifecycle{
				stopping:     make(chan struct{}),
				frameEnding:  make(chan struct{}),
				frameStreams: newStreamClients(),
			}
			ctx := context.WithValue(context.Background(), serverLifecycleKey{}, lc)
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1/incoming", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set(drainHeader, "true")

			detach := attachFrameStream(req)
			lc.frameStreams.mu.Lock()
			active := lc.frameStreams.n
			gone := lc.frameStreams.gone
			lc.frameStreams.mu.Unlock()
			if active != 0 {
				t.Fatalf("attachFrameStream(%s) incremented frameStreams.n to %d, want 0", drainHeader, active)
			}
			select {
			case <-gone:
			default:
				t.Fatalf("attachFrameStream(%s) opened frameStreams.gone; managed stream must not pin Phase 2", drainHeader)
			}
			detach()
		}

		// Control: an unheld stream (no managed-drain header) MUST attach until detached.
		lc := &serverLifecycle{
			stopping:     make(chan struct{}),
			frameEnding:  make(chan struct{}),
			frameStreams: newStreamClients(),
		}
		ctx := context.WithValue(context.Background(), serverLifecycleKey{}, lc)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1/incoming", nil)
		if err != nil {
			t.Fatal(err)
		}
		detach := attachFrameStream(req)
		lc.frameStreams.mu.Lock()
		active := lc.frameStreams.n
		lc.frameStreams.mu.Unlock()
		if active != 1 {
			t.Fatalf("unheld attachFrameStream frameStreams.n = %d, want 1", active)
		}
		detach()
		lc.frameStreams.mu.Lock()
		activeAfter := lc.frameStreams.n
		lc.frameStreams.mu.Unlock()
		if activeAfter != 0 {
			t.Fatalf("after detach frameStreams.n = %d, want 0", activeAfter)
		}
	})

	t.Run("HandleIncoming aborts on shutdownAbort alone without waiting for reqCtx or frameEnding", func(t *testing.T) {
		freshStopNotice(t)
		syncmgr.Get().SetWatermark(nil)

		lc := &serverLifecycle{
			stopping:     make(chan struct{}),
			frameEnding:  make(chan struct{}),
			frameStreams: newStreamClients(),
		}
		reqCtx, cancelReq := context.WithCancel(context.Background())
		defer cancelReq()
		ctx := context.WithValue(reqCtx, serverLifecycleKey{}, lc)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1/incoming", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(models.DrainsOnAgentStopHeader, "true")

		tcCh := make(chan *models.TestCase)
		defer close(tcCh)
		a := &Agent{
			logger: zap.NewNop(),
			svc:    streamsSvc{tc: tcCh},
		}
		rec := newFlushableRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			a.HandleIncoming(rec, req)
		}()

		select {
		case <-rec.flushed:
		case <-time.After(2 * time.Second):
			t.Fatal("HandleIncoming did not flush headers and enter main loop")
		}

		// Close ONLY lc.stopping (leaving req.Context() and lc.frameEnding open).
		close(lc.stopping)

		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("HandleIncoming did not exit on shutdownAbort while req.Context() and frameEnding stayed open")
		}
		if strings.Contains(rec.buf.String(), models.StreamEndPart) {
			t.Fatal("HandleIncoming wrote StreamEndPart on shutdownAbort")
		}
	})

	t.Run("HandleIncoming aborts on shutdownAbort while draining held test cases after tc closes", func(t *testing.T) {
		freshStopNotice(t)
		origMax := testCaseHoldMax
		testCaseHoldMax = 10 * time.Second
		t.Cleanup(func() { testCaseHoldMax = origMax })

		w := &switchWatermark{}
		syncmgr.Get().SetWatermark(w)
		t.Cleanup(func() { syncmgr.Get().SetWatermark(nil) })

		lc := &serverLifecycle{
			stopping:     make(chan struct{}),
			frameEnding:  make(chan struct{}),
			frameStreams: newStreamClients(),
		}
		reqCtx, cancelReq := context.WithCancel(context.Background())
		defer cancelReq()
		ctx := context.WithValue(reqCtx, serverLifecycleKey{}, lc)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1/incoming", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(models.DrainsOnAgentStopHeader, "true")

		tcCh := make(chan *models.TestCase, 1)
		a := &Agent{
			logger: zap.NewNop(),
			svc:    streamsSvc{tc: tcCh},
		}
		rec := newFlushableRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			a.HandleIncoming(rec, req)
		}()

		select {
		case <-rec.flushed:
		case <-time.After(2 * time.Second):
			t.Fatal("HandleIncoming did not flush headers")
		}

		// Feed one unsettled test case and close tcCh so HandleIncoming enters
		// its inner `for hold != nil && hold.Len() > 0` settle loop.
		start := newStretch()
		tcCh <- &models.TestCase{
			Name:     "held-tc",
			Kind:     models.HTTP,
			HTTPReq:  models.HTTPReq{Method: models.Method("GET"), URL: "http://example.local/held", Timestamp: start},
			HTTPResp: models.HTTPResp{StatusCode: 200, Timestamp: start.Add(time.Millisecond)},
		}
		close(tcCh)

		// Wait until HandleIncoming has consumed tcCh and entered the held-drain loop.
		deadline := time.Now().Add(2 * time.Second)
		for len(tcCh) > 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond)

		// Close ONLY lc.stopping (leaving req.Context(), frameEnding, and watermark unsettled).
		close(lc.stopping)

		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("HandleIncoming did not abort inner held-test-case drain loop on shutdownAbort")
		}
		if strings.Contains(rec.buf.String(), models.StreamEndPart) {
			t.Fatal("HandleIncoming wrote StreamEndPart while aborting held-test-case drain")
		}
	})

	t.Run("streaming nonCaptureContext handlers reject late requests with 503 once stopping", func(t *testing.T) {
		lc := &serverLifecycle{
			stopping:     make(chan struct{}),
			frameEnding:  make(chan struct{}),
			frameStreams: newStreamClients(),
		}
		close(lc.stopping)
		stoppingCtx := context.WithValue(context.Background(), serverLifecycleKey{}, lc)

		a := &Agent{logger: zap.NewNop(), netNames: netnames.New()}
		for _, tc := range []struct {
			name    string
			path    string
			handler http.HandlerFunc
		}{
			{"HandleNetworkNamesAsk", "/agent/dns/names/ask?after=0", a.HandleNetworkNamesAsk},
			{"HandlePcapStream", "/agent/pcap/traffic", a.HandlePcapStream},
			{"HandleKeylogStream", "/agent/pcap/keylog", a.HandleKeylogStream},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req, err := http.NewRequestWithContext(stoppingCtx, http.MethodGet, "http://127.0.0.1"+tc.path, nil)
				if err != nil {
					t.Fatal(err)
				}
				rec := newFlushableRecorder()
				tc.handler(rec, req)
				if rec.Code != http.StatusServiceUnavailable {
					t.Fatalf("%s on stopping server answered %d, want 503", tc.name, rec.Code)
				}
			})
		}
	})
}

type flushableRecorder struct {
	header    http.Header
	Code      int
	buf       strings.Builder
	flushOnce sync.Once
	flushed   chan struct{}
}

func newFlushableRecorder() *flushableRecorder {
	return &flushableRecorder{
		header:  make(http.Header),
		flushed: make(chan struct{}),
	}
}

func (f *flushableRecorder) Header() http.Header         { return f.header }
func (f *flushableRecorder) WriteHeader(code int)        { f.Code = code }
func (f *flushableRecorder) Write(p []byte) (int, error) { return f.buf.Write(p) }
func (f *flushableRecorder) Flush()                      { f.flushOnce.Do(func() { close(f.flushed) }) }

// lifecycleLookupHookCtx fires onLookup once on the first serverLifecycleKey
// lookup (inside nonCaptureContext), letting tests deterministically place an
// event between HandleStopNotice's entry fast path and its wait select.
type lifecycleLookupHookCtx struct {
	context.Context
	once     sync.Once
	onLookup func()
}

func (c *lifecycleLookupHookCtx) Value(key any) any {
	if key == (serverLifecycleKey{}) && c.onLookup != nil {
		c.once.Do(c.onLookup)
	}
	return c.Context.Value(key)
}

func TestServerShutdownBound(t *testing.T) {
	t.Run("defaults match formula and stay below 30s pod termination grace", func(t *testing.T) {
		got := ServerShutdownBound()
		want := shutdownTimeout + frameStreamDrainMaxCap + shutdownPollGrace
		if got != want {
			t.Fatalf("ServerShutdownBound() = %v, want %v", got, want)
		}
		if got >= 30*time.Second {
			t.Fatalf("ServerShutdownBound() = %v, must stay below 30s default Kubernetes terminationGracePeriodSeconds", got)
		}
	})

	t.Run("uses clamped margin when larger than drainMaxCap and clamps negatives", func(t *testing.T) {
		origTimeout, origMargin, origCap, origGrace := shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap, shutdownPollGrace
		t.Cleanup(func() {
			shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap, shutdownPollGrace = origTimeout, origMargin, origCap, origGrace
		})

		shutdownTimeout = 4 * time.Second
		frameStreamDrainMargin = 10 * time.Second // clamped to shutdownTimeout/2 = 2s
		frameStreamDrainMaxCap = 0
		shutdownPollGrace = 500 * time.Millisecond
		if got, want := ServerShutdownBound(), 6500*time.Millisecond; got != want {
			t.Fatalf("ServerShutdownBound() = %v, want %v", got, want)
		}

		shutdownTimeout = -1 * time.Second
		frameStreamDrainMargin = -1 * time.Second
		frameStreamDrainMaxCap = -1 * time.Second
		shutdownPollGrace = -1 * time.Second
		if got := ServerShutdownBound(); got != 0 {
			t.Fatalf("ServerShutdownBound() with negative knobs = %v, want 0", got)
		}
	})
}

// TestStartAgentServer_WorstCaseShutdownStaysWithinBound measures worst-case
// StartAgentServer shutdown durations against ServerShutdownBound so any drift
// between the implementation's hard cap / settle wait and the exported bound
// fails immediately.
func TestStartAgentServer_WorstCaseShutdownStaysWithinBound(t *testing.T) {
	origTimeout, origMargin, origCap, origGrace := shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap, shutdownPollGrace
	shutdownTimeout = 800 * time.Millisecond
	frameStreamDrainMargin = 200 * time.Millisecond
	frameStreamDrainMaxCap = 1000 * time.Millisecond
	shutdownPollGrace = 600 * time.Millisecond
	t.Cleanup(func() {
		shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap, shutdownPollGrace = origTimeout, origMargin, origCap, origGrace
	})

	bound := ServerShutdownBound()
	for _, tc := range []struct {
		name    string
		endless bool
		stuck   bool          // concurrent non-frame handler that ignores request context
		stopAt  time.Duration // when the producer stops after cancel (when !endless)
	}{
		{
			name:    "continuous producer stays within bound",
			endless: true,
		},
		{
			name:   "late drain with unresponsive handler stays within bound",
			stuck:  true,
			stopAt: 1200 * time.Millisecond,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			holder, port, _ := grabPort(t)
			_ = holder.Close()

			maps := make(chan models.TestMockMapping, 16)
			stopProd := make(chan struct{})
			prodDone := make(chan struct{})
			go func() {
				defer close(prodDone)
				for {
					select {
					case <-stopProd:
						return
					case maps <- models.TestMockMapping{TestName: "m"}:
					}
				}
			}()

			a := &Agent{logger: zap.NewNop(), svc: streamsSvc{maps: maps}}
			started := make(chan struct{})
			unstick := make(chan struct{})
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/stuck") {
					<-unstick
					return
				}
				f, _ := w.(http.Flusher)
				a.HandleMappings(&pacedFrameResponseWriter{
					ResponseWriter: w,
					flusher:        f,
					onWrite: func(call int) error {
						if call == 0 {
							close(started)
						}
						time.Sleep(15 * time.Millisecond)
						return r.Context().Err()
					},
				}, r)
			})

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			serverDone := make(chan struct{})
			go func() {
				defer close(serverDone)
				StartAgentServer(ctx, zap.NewNop(), port, false, handler)
			}()
			waitAgentServerListening(t, port)

			tr := &http.Transport{}
			t.Cleanup(tr.CloseIdleConnections)
			resp, err := (&http.Client{Transport: tr}).Post(
				fmt.Sprintf("http://127.0.0.1:%d/agent/mappings", port),
				"application/json",
				strings.NewReader("{}"),
			)
			if err != nil {
				t.Fatalf("POST /agent/mappings: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			go func() { _, _ = io.Copy(io.Discard, resp.Body) }()

			if tc.stuck {
				c, dialErr := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
				if dialErr != nil {
					t.Fatalf("dial /stuck: %v", dialErr)
				}
				defer func() { _ = c.Close() }()
				if _, werr := fmt.Fprintf(c, "GET /stuck HTTP/1.1\r\nHost: localhost\r\n\r\n"); werr != nil {
					t.Fatalf("write /stuck request: %v", werr)
				}
				time.Sleep(50 * time.Millisecond)
			}

			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("mapping stream did not start writing")
			}

			cancelAt := time.Now()
			cancel()
			if !tc.endless {
				time.AfterFunc(tc.stopAt, func() { close(stopProd) })
			}

			select {
			case <-serverDone:
			case <-time.After(bound + 5*time.Second):
				close(unstick)
				if tc.endless {
					close(stopProd)
				}
				<-prodDone
				t.Fatalf("StartAgentServer hung past bound %v", bound)
			}
			took := time.Since(cancelAt)
			close(unstick)
			if tc.endless {
				close(stopProd)
			}
			<-prodDone

			const jitterSlack = 200 * time.Millisecond
			if took > bound+jitterSlack {
				t.Fatalf("StartAgentServer took %v, exceeding ServerShutdownBound %v (+%v slack)", took, bound, jitterSlack)
			}
		})
	}
}

// TestStartAgentServer_StateNewSpareConnDoesNotDelayShutdown verifies that a
// raw TCP connection accepted by the server that never sends an HTTP request
// (http.StateNew) is closed promptly when shutdown begins instead of holding
// net/http.Server.Shutdown open for 5-6 seconds.
func TestStartAgentServer_StateNewSpareConnDoesNotDelayShutdown(t *testing.T) {
	holder, port, _ := grabPort(t)
	_ = holder.Close()

	core, logs := observer.New(zap.ErrorLevel)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		StartAgentServer(ctx, zap.New(core), port, false, http.NotFoundHandler())
	}()
	waitAgentServerListening(t, port)

	spare, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatalf("dial spare connection: %v", err)
	}
	defer func() { _ = spare.Close() }()
	// Let the server accept the connection and place it in StateNew.
	time.Sleep(50 * time.Millisecond)

	start := time.Now()
	cancel()

	select {
	case <-serverDone:
	case <-time.After(3 * time.Second):
		t.Fatal("StartAgentServer stalled waiting on spare StateNew connection")
	}
	if elapsed := time.Since(start); elapsed > 1*time.Second {
		t.Fatalf("StartAgentServer took %v to shut down with a spare StateNew connection; expected prompt close", elapsed)
	}
	if logs.Len() != 0 {
		t.Fatalf("unexpected error logs during clean shutdown: %v", logs.All())
	}
}

// TestStartAgentServer_ProducersDoneEndsQuietUnheldStreamPromptly verifies that
// once producersDone closes, open unheld recording frame streams that are quiet
// end with their StreamEnd marker after frameStreamProducerQuiet rather than
// waiting out shutdownTimeout - frameStreamDrainMargin, while trailing frames
// arriving within the quiet window and actively draining slow backlogs are
// still delivered completely.
func TestStartAgentServer_ProducersDoneEndsQuietUnheldStreamPromptly(t *testing.T) {
	t.Run("quiet unheld stream ends promptly with StreamEnd marker", func(t *testing.T) {
		origTimeout, origMargin, origQuiet := shutdownTimeout, frameStreamDrainMargin, frameStreamProducerQuiet
		shutdownTimeout = 8 * time.Second
		frameStreamDrainMargin = 1 * time.Second
		frameStreamProducerQuiet = 150 * time.Millisecond
		t.Cleanup(func() {
			shutdownTimeout, frameStreamDrainMargin, frameStreamProducerQuiet = origTimeout, origMargin, origQuiet
		})

		holder, port, _ := grabPort(t)
		_ = holder.Close()

		mocks := make(chan *models.Mock, 8)
		mocks <- &models.Mock{Name: "initial", Kind: models.HTTP}
		a := &Agent{logger: zap.NewNop(), svc: streamsSvc{mocks: mocks}}

		core, logs := observer.New(zap.ErrorLevel)
		producersDone := make(chan struct{})
		ctx, cancel := context.WithCancel(WithProducersDone(context.Background(), producersDone))
		defer cancel()

		serverDone := make(chan struct{})
		go func() {
			defer close(serverDone)
			StartAgentServer(ctx, zap.New(core), port, false, http.HandlerFunc(a.HandleOutgoing))
		}()
		waitAgentServerListening(t, port)

		tr := &http.Transport{}
		t.Cleanup(tr.CloseIdleConnections)
		resp, err := (&http.Client{Transport: tr}).Post(
			fmt.Sprintf("http://127.0.0.1:%d/agent/outgoing", port),
			"application/json",
			strings.NewReader("{}"),
		)
		if err != nil {
			t.Fatalf("POST /agent/outgoing: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		first := make(chan struct{})
		type outRes struct {
			names  []string
			sawEnd bool
			err    error
		}
		doneCh := make(chan outRes, 1)
		go func() {
			dec := gob.NewDecoder(resp.Body)
			var res outRes
			for {
				var m models.Mock
				if derr := dec.Decode(&m); derr != nil {
					if !errors.Is(derr, io.EOF) {
						res.err = derr
					}
					doneCh <- res
					return
				}
				if m.Kind == models.StreamEndKind {
					res.sawEnd = true
					continue
				}
				res.names = append(res.names, m.Name)
				if len(res.names) == 1 {
					close(first)
				}
			}
		}()

		select {
		case <-first:
		case <-time.After(5 * time.Second):
			t.Fatal("did not receive initial frame")
		}

		start := time.Now()
		close(producersDone)
		cancel()

		select {
		case <-serverDone:
		case <-time.After(4 * time.Second):
			t.Fatal("StartAgentServer waited out pre-drain timeout instead of ending quiet stream")
		}
		if elapsed := time.Since(start); elapsed > 1*time.Second {
			t.Fatalf("StartAgentServer took %v for quiet unheld stream after producersDone; expected prompt exit", elapsed)
		}

		res := <-doneCh
		if res.err != nil {
			t.Fatalf("stream decode error: %v", res.err)
		}
		if !reflect.DeepEqual(res.names, []string{"initial"}) || !res.sawEnd {
			t.Fatalf("got names=%v sawEnd=%v, want [initial] sawEnd=true", res.names, res.sawEnd)
		}
		if logs.Len() != 0 {
			t.Fatalf("unexpected error logs: %v", logs.All())
		}
	})

	t.Run("trailing frame inside quiet window is delivered before StreamEnd", func(t *testing.T) {
		origTimeout, origMargin, origQuiet := shutdownTimeout, frameStreamDrainMargin, frameStreamProducerQuiet
		shutdownTimeout = 8 * time.Second
		frameStreamDrainMargin = 1 * time.Second
		frameStreamProducerQuiet = 200 * time.Millisecond
		t.Cleanup(func() {
			shutdownTimeout, frameStreamDrainMargin, frameStreamProducerQuiet = origTimeout, origMargin, origQuiet
		})

		holder, port, _ := grabPort(t)
		_ = holder.Close()

		mocks := make(chan *models.Mock, 8)
		mocks <- &models.Mock{Name: "before", Kind: models.HTTP}
		a := &Agent{logger: zap.NewNop(), svc: streamsSvc{mocks: mocks}}

		producersDone := make(chan struct{})
		ctx, cancel := context.WithCancel(WithProducersDone(context.Background(), producersDone))
		defer cancel()

		serverDone := make(chan struct{})
		go func() {
			defer close(serverDone)
			StartAgentServer(ctx, zap.NewNop(), port, false, http.HandlerFunc(a.HandleOutgoing))
		}()
		waitAgentServerListening(t, port)

		tr := &http.Transport{}
		t.Cleanup(tr.CloseIdleConnections)
		resp, err := (&http.Client{Transport: tr}).Post(
			fmt.Sprintf("http://127.0.0.1:%d/agent/outgoing", port),
			"application/json",
			strings.NewReader("{}"),
		)
		if err != nil {
			t.Fatalf("POST /agent/outgoing: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		first := make(chan struct{})
		type outRes struct {
			names  []string
			sawEnd bool
			err    error
		}
		doneCh := make(chan outRes, 1)
		go func() {
			dec := gob.NewDecoder(resp.Body)
			var res outRes
			for {
				var m models.Mock
				if derr := dec.Decode(&m); derr != nil {
					if !errors.Is(derr, io.EOF) {
						res.err = derr
					}
					doneCh <- res
					return
				}
				if m.Kind == models.StreamEndKind {
					res.sawEnd = true
					continue
				}
				res.names = append(res.names, m.Name)
				if len(res.names) == 1 {
					close(first)
				}
			}
		}()

		select {
		case <-first:
		case <-time.After(5 * time.Second):
			t.Fatal("did not receive initial frame")
		}

		start := time.Now()
		close(producersDone)
		cancel()
		time.AfterFunc(60*time.Millisecond, func() {
			mocks <- &models.Mock{Name: "trailing", Kind: models.HTTP}
		})

		select {
		case <-serverDone:
		case <-time.After(4 * time.Second):
			t.Fatal("StartAgentServer did not exit promptly")
		}
		if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
			t.Fatalf("StartAgentServer took %v; expected prompt exit after quiet window", elapsed)
		}

		res := <-doneCh
		if res.err != nil {
			t.Fatalf("stream decode error: %v", res.err)
		}
		if !reflect.DeepEqual(res.names, []string{"before", "trailing"}) || !res.sawEnd {
			t.Fatalf("got names=%v sawEnd=%v, want [before trailing] sawEnd=true", res.names, res.sawEnd)
		}
	})

	t.Run("actively draining backlog continues past quiet window until complete", func(t *testing.T) {
		origTimeout, origMargin, origCap, origQuiet := shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap, frameStreamProducerQuiet
		shutdownTimeout = 1 * time.Second
		frameStreamDrainMargin = 300 * time.Millisecond
		frameStreamDrainMaxCap = 2 * time.Second
		frameStreamProducerQuiet = 100 * time.Millisecond
		t.Cleanup(func() {
			shutdownTimeout, frameStreamDrainMargin, frameStreamDrainMaxCap, frameStreamProducerQuiet = origTimeout, origMargin, origCap, origQuiet
		})

		holder, port, _ := grabPort(t)
		_ = holder.Close()

		const totalFrames = 20
		maps := make(chan models.TestMockMapping, totalFrames)
		for i := range totalFrames {
			maps <- models.TestMockMapping{TestName: fmt.Sprintf("t%d", i)}
		}
		a := &Agent{logger: zap.NewNop(), svc: streamsSvc{maps: maps}}

		firstWritten := make(chan struct{})
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f, _ := w.(http.Flusher)
			a.HandleMappings(&pacedFrameResponseWriter{
				ResponseWriter: w,
				flusher:        f,
				onWrite: func(call int) error {
					if call == 0 {
						close(firstWritten)
					}
					// 20 frames * 30ms = 600ms > frameStreamProducerQuiet (100ms).
					time.Sleep(30 * time.Millisecond)
					return r.Context().Err()
				},
			}, r)
		})

		producersDone := make(chan struct{})
		ctx, cancel := context.WithCancel(WithProducersDone(context.Background(), producersDone))
		defer cancel()

		serverDone := make(chan struct{})
		go func() {
			defer close(serverDone)
			StartAgentServer(ctx, zap.NewNop(), port, false, handler)
		}()
		waitAgentServerListening(t, port)

		tr := &http.Transport{}
		t.Cleanup(tr.CloseIdleConnections)
		resp, err := (&http.Client{Transport: tr}).Post(
			fmt.Sprintf("http://127.0.0.1:%d/agent/mappings", port),
			"application/json",
			strings.NewReader("{}"),
		)
		if err != nil {
			t.Fatalf("POST /agent/mappings: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		type mapRes struct {
			count  int
			sawEnd bool
			err    error
		}
		doneCh := make(chan mapRes, 1)
		go func() {
			dec := json.NewDecoder(resp.Body)
			var res mapRes
			for {
				var m models.TestMockMapping
				if derr := dec.Decode(&m); derr != nil {
					if !errors.Is(derr, io.EOF) {
						res.err = derr
					}
					doneCh <- res
					return
				}
				if m.StreamEnd {
					res.sawEnd = true
					continue
				}
				res.count++
			}
		}()

		select {
		case <-firstWritten:
		case <-time.After(5 * time.Second):
			t.Fatal("first frame never written")
		}

		close(producersDone)
		cancel()

		select {
		case <-serverDone:
		case <-time.After(5 * time.Second):
			t.Fatal("StartAgentServer did not finish draining backlog")
		}

		res := <-doneCh
		if res.err != nil {
			t.Fatalf("mapping stream decode error: %v", res.err)
		}
		if res.count != totalFrames || !res.sawEnd {
			t.Fatalf("got count=%d sawEnd=%v, want %d sawEnd=true", res.count, res.sawEnd, totalFrames)
		}
	})
}

// TestWaitQuietAfterProducersDone_ExtendsOnProgress verifies both rules of
// waitQuietAfterProducersDone: byte writes (frameProgress) and peer TCP ACKs
// (frameConns.advance) each extend quietUntil up to frameEndAt, rather than
// returning after the initial quiet window.
func TestWaitQuietAfterProducersDone_ExtendsOnProgress(t *testing.T) {
	t.Run("byte progress extends quiet window", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			lc := &serverLifecycle{
				frameConns: newFrameConnTracker(),
			}
			gone := make(chan struct{})
			const quiet = 60 * time.Millisecond
			const maxWait = 800 * time.Millisecond
			frameEndAt := time.Now().Add(maxWait)

			stopFeed := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				tk := time.NewTicker(20 * time.Millisecond)
				defer tk.Stop()
				for i := 0; i < 10; i++ {
					select {
					case <-stopFeed:
						return
					case <-tk.C:
						lc.frameProgress.Add(64)
					}
				}
			}()
			defer func() {
				close(stopFeed)
				wg.Wait()
			}()

			start := time.Now()
			waitQuietAfterProducersDone(lc, gone, quiet, frameEndAt)
			elapsed := time.Since(start)

			// 10 ticks * 20ms = 200ms of active progress + 60ms quiet >= 240ms.
			// Without extending quietUntil on byte progress, waitQuietAfterProducersDone
			// returns after the initial 60ms window.
			if elapsed < 240*time.Millisecond || elapsed >= maxWait {
				t.Fatalf("waitQuietAfterProducersDone returned in %v while byte progress was active; want in [240ms, %v)", elapsed, maxWait)
			}
		})
	})

	t.Run("peer ACK progress extends quiet window without new writes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var acked atomic.Uint64
			c1, c2 := net.Pipe()
			defer func() {
				_ = c1.Close()
				_ = c2.Close()
			}()
			tracker := &frameConnTracker{
				conns: make(map[net.Conn]uint64),
				ackedFn: func(net.Conn) (uint64, bool) {
					return acked.Load(), true
				},
			}
			untrack := tracker.track(c1)
			defer untrack()

			lc := &serverLifecycle{
				frameConns: tracker,
			}
			gone := make(chan struct{})
			const quiet = 60 * time.Millisecond
			const maxWait = 800 * time.Millisecond
			frameEndAt := time.Now().Add(maxWait)

			stopFeed := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				tk := time.NewTicker(20 * time.Millisecond)
				defer tk.Stop()
				for i := 0; i < 10; i++ {
					select {
					case <-stopFeed:
						return
					case <-tk.C:
						acked.Add(1024)
					}
				}
			}()
			defer func() {
				close(stopFeed)
				wg.Wait()
			}()

			start := time.Now()
			waitQuietAfterProducersDone(lc, gone, quiet, frameEndAt)
			elapsed := time.Since(start)

			// Without counting ackedDelta > 0 as progress, waitQuietAfterProducersDone
			// returns after the initial 60ms quiet window even though ACKs advance.
			if elapsed < 240*time.Millisecond || elapsed >= maxWait {
				t.Fatalf("waitQuietAfterProducersDone returned in %v while TCP ACKs were advancing; want in [240ms, %v)", elapsed, maxWait)
			}
		})
	})
}
