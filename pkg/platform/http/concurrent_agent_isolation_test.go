package http

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/routes"
	"go.keploy.io/server/v3/pkg/agent/token"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sync/errgroup"
)

func newMockGuardedAgent(t *testing.T, tok, caPEM string, proxyPort, dnsPort uint32) (*httptest.Server, *atomic.Int32) {
	srv, _, stopCalls := newMockGuardedAgentWithCounts(t, tok, caPEM, proxyPort, dnsPort)
	return srv, stopCalls
}

func newMockGuardedAgentWithCounts(t *testing.T, tok, caPEM string, proxyPort, dnsPort uint32) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	healthCalls := new(atomic.Int32)
	stopCalls := new(atomic.Int32)
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/agent/health" {
				healthCalls.Add(1)
			}
			next.ServeHTTP(w, req)
		})
	})
	r.Use(routes.Authenticate(zap.NewNop(), tok))
	r.Route("/agent", func(r chi.Router) {
		r.Get("/health", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(models.AgentProxyPortHeader, fmt.Sprintf("%d", proxyPort))
			w.Header().Set(models.AgentDNSPortHeader, fmt.Sprintf("%d", dnsPort))
			w.WriteHeader(http.StatusOK)
		})
		r.Get("/ca", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(caPEM))
		})
		r.Post("/stop", func(w http.ResponseWriter, _ *http.Request) {
			stopCalls.Add(1)
			w.WriteHeader(http.StatusOK)
		})
	})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv, healthCalls, stopCalls
}

// TestWaitForAgent_RefusesForeignAgentAndNeverStopsIt proves that when another
// keploy agent (different session token) owns the target port, waitForAgent
// rejects it immediately with pkg.ErrForeignAgent, never records the foreign
// agent's proxy/DNS ports, never marks the run ready, and endAgent never sends
// POST /agent/stop to the foreign agent.
func TestWaitForAgent_RefusesForeignAgentAndNeverStopsIt(t *testing.T) {
	const tokenA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const tokenB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	srvA, stopCallsA := newMockGuardedAgent(t, tokenA, "CA-A", 16789, 26789)

	confB := config.New()
	confB.Agent.AgentURI = srvA.URL + "/agent"
	confB.ProxyPort = 16789
	confB.DNSPort = 26789
	cliB := &AgentClient{
		logger: zap.NewNop(),
		client: agentHTTPClient(tokenB),
		conf:   confB,
	}
	run := newAgentRun()
	cliB.mu.Lock()
	cliB.run = run
	cliB.mu.Unlock()

	err := cliB.waitForAgent(context.Background(), make(chan error, 1), false, models.SetupOptions{})
	require.ErrorIs(t, err, pkg.ErrForeignAgent)
	require.False(t, run.ready.Load(), "must never mark foreign agent ready")
	require.True(t, run.foreignAgent.Load(), "must mark run foreignAgent so teardown skips POST /agent/stop")

	// Verify endAgent skips ask() (POST /agent/stop) and terminates only our own child.
	var askCalled, termCalled atomic.Bool
	cliB.endAgent(run, 12345,
		func() error {
			askCalled.Store(true)
			return nil
		},
		func() error {
			termCalled.Store(true)
			run.exited()
			return nil
		},
		func(bool) error { return nil },
		killReach{},
		func(context.Context) (utils.TeardownProgress, bool) { return utils.TeardownProgress{}, false },
	)
	require.False(t, askCalled.Load(), "endAgent must NOT call POST /agent/stop when foreignAgent is set")
	require.True(t, termCalled.Load(), "endAgent must still terminate our own child process")
	require.Zero(t, stopCallsA.Load(), "foreign Agent A must receive zero /agent/stop calls")
}

// TestWaitForAgent_NativeCollisionRetargetsFromBootReportToOwnAgent reproduces
// the exact concurrent-records interleaving where Agent A already answers
// /agent/health on candidate port P while Agent B is still booting and moves
// to its own pre-bound port P2. CLI B must reject Agent A (401 on /agent/health),
// retarget to P2 when boot.json appears, forget P and record P2 in token launch
// tracking, and fetch Agent B's CA.
func TestWaitForAgent_NativeCollisionRetargetsFromBootReportToOwnAgent(t *testing.T) {
	const tokenA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const tokenB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	srvA, healthCallsA, _ := newMockGuardedAgentWithCounts(t, tokenA, "CA-A", 16789, 26789)
	srvB, _ := newMockGuardedAgent(t, tokenB, "CA-B", 64548, 61655)
	portA := uint32(srvA.Listener.Addr().(*net.TCPAddr).Port)
	portB := uint32(srvB.Listener.Addr().(*net.TCPAddr).Port)

	bootDir := t.TempDir()
	bootPath := filepath.Join(bootDir, utils.BootProgressFileName)

	initialURI := fmt.Sprintf("http://%s:%d/agent", mockAgentHost(false), portA)
	retargetedURI := fmt.Sprintf("http://%s:%d/agent", mockAgentHost(false), portB)

	confB := config.New()
	confB.Agent.AgentPort = portA
	confB.Agent.AgentURI = initialURI
	confB.SetAgentURI(initialURI)
	cliB := &AgentClient{
		logger: zap.NewNop(),
		client: agentHTTPClient(tokenB),
		conf:   confB,
	}
	run := newAgentRun()
	run.bootReport = bootPath
	initSeq := token.RecordLaunch(initialURI)
	run.setLaunch(initialURI, initSeq)
	t.Cleanup(func() {
		token.ForgetLaunch(initialURI, initSeq)
		if seq, ok := token.Launched(retargetedURI); ok {
			token.ForgetLaunch(retargetedURI, seq)
		}
	})
	cliB.mu.Lock()
	cliB.run = run
	cliB.mu.Unlock()

	// Delay writing boot.json so CLI B definitely probes Agent A's /agent/health
	// first and receives 401 before Agent B announces its moved port P2.
	go func() {
		time.Sleep(150 * time.Millisecond)
		raw, err := json.Marshal(utils.BootProgress{Seq: 1, AgentPort: portB, Pid: os.Getpid()})
		if err == nil {
			_ = os.WriteFile(bootPath, raw, 0o600)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := cliB.waitForAgent(ctx, make(chan error, 1), false, models.SetupOptions{})
	require.NoError(t, err)
	require.True(t, run.ready.Load())
	require.False(t, run.foreignAgent.Load(), "foreignAgent must be cleared once retargeted to own agent")
	require.Equal(t, portB, confB.Agent.AgentPort)
	require.Equal(t, retargetedURI, confB.AgentURI())
	require.Equal(t, uint32(64548), confB.ProxyPort, "must record Agent B's proxy port, never Agent A's")
	require.Equal(t, uint32(61655), confB.DNSPort, "must record Agent B's DNS port, never Agent A's")

	_, oldStillLaunched := token.Launched(initialURI)
	require.False(t, oldStillLaunched, "superseded candidate URI must be forgotten after retargeting")
	_, newLaunched := token.Launched(retargetedURI)
	require.True(t, newLaunched, "retargeted URI must be recorded in token launch tracking")

	caPEM, err := cliB.fetchAgentCA(ctx)
	require.NoError(t, err)
	require.Equal(t, "CA-B", string(caPEM), "CLI B must fetch Agent B's CA, never Agent A's")
	require.Zero(t, healthCallsA.Load(), "CLI B must not send health probes or bearer token to unverified candidate port before boot.json")
}

// TestWaitForAgent_SharedInheritedTokenCollision proves that even when two
// concurrent native runs inherit the exact same KEPLOY_AGENT_TOKEN, CLI B
// never adopts Foreign Agent A on the candidate port: it waits for its own
// agent's boot.json, sends zero probes (and zero bearer tokens) to Agent A,
// retargets to Agent B, and fetches Agent B's CA.
func TestWaitForAgent_SharedInheritedTokenCollision(t *testing.T) {
	const sharedToken = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

	srvA, healthCallsA, stopCallsA := newMockGuardedAgentWithCounts(t, sharedToken, "CA-A", 16789, 26789)
	srvB, _ := newMockGuardedAgent(t, sharedToken, "CA-B", 64548, 61655)
	portA := uint32(srvA.Listener.Addr().(*net.TCPAddr).Port)
	portB := uint32(srvB.Listener.Addr().(*net.TCPAddr).Port)

	bootPath := filepath.Join(t.TempDir(), utils.BootProgressFileName)
	initialURI := fmt.Sprintf("http://%s:%d/agent", mockAgentHost(false), portA)
	retargetedURI := fmt.Sprintf("http://%s:%d/agent", mockAgentHost(false), portB)

	confB := config.New()
	confB.Agent.AgentPort = portA
	confB.Agent.AgentURI = initialURI
	confB.SetAgentURI(initialURI)
	cliB := &AgentClient{
		logger: zap.NewNop(),
		client: agentHTTPClient(sharedToken),
		conf:   confB,
	}
	run := newAgentRun()
	run.bootReport = bootPath
	initSeq := token.RecordLaunch(initialURI)
	run.setLaunch(initialURI, initSeq)
	t.Cleanup(func() {
		token.ForgetLaunch(initialURI, initSeq)
		if seq, ok := token.Launched(retargetedURI); ok {
			token.ForgetLaunch(retargetedURI, seq)
		}
	})
	cliB.mu.Lock()
	cliB.run = run
	cliB.mu.Unlock()

	go func() {
		time.Sleep(150 * time.Millisecond)
		raw, err := json.Marshal(utils.BootProgress{Seq: 1, AgentPort: portB, Pid: os.Getpid()})
		if err == nil {
			_ = os.WriteFile(bootPath, raw, 0o600)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := cliB.waitForAgent(ctx, make(chan error, 1), false, models.SetupOptions{})
	require.NoError(t, err)
	require.True(t, run.ready.Load())
	require.True(t, run.portConfirmed.Load())
	require.Equal(t, portB, confB.Agent.AgentPort)
	require.Equal(t, retargetedURI, confB.AgentURI())
	require.Equal(t, uint32(64548), confB.ProxyPort, "must record Agent B's proxy port, never Agent A's")
	require.Equal(t, uint32(61655), confB.DNSPort, "must record Agent B's DNS port, never Agent A's")
	require.Zero(t, healthCallsA.Load(), "must never probe foreign Agent A on unverified candidate port")
	require.Zero(t, stopCallsA.Load(), "must never stop foreign Agent A")

	caPEM, err := cliB.fetchAgentCA(ctx)
	require.NoError(t, err)
	require.Equal(t, "CA-B", string(caPEM), "CLI B must fetch Agent B's CA even under shared KEPLOY_AGENT_TOKEN")
}

// TestWaitForAgent_OlderForeignAgentCollision proves that an older (pre-fix)
// foreign agent on candidate port A that ignores Authorization on /agent/health
// and answers 200 OK is never adopted by CLI B when Agent B writes its own
// bound port to boot.json.
func TestWaitForAgent_OlderForeignAgentCollision(t *testing.T) {
	const tokenA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const tokenB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	var healthCallsA atomic.Int32
	rA := chi.NewRouter()
	rA.Route("/agent", func(r chi.Router) {
		r.Get("/health", func(w http.ResponseWriter, _ *http.Request) {
			healthCallsA.Add(1)
			w.Header().Set(models.AgentProxyPortHeader, "16789")
			w.Header().Set(models.AgentDNSPortHeader, "26789")
			w.WriteHeader(http.StatusOK)
		})
		r.Get("/ca", func(w http.ResponseWriter, req *http.Request) {
			if req.Header.Get("Authorization") != "Bearer "+tokenA {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte("CA-A"))
		})
	})
	srvA := httptest.NewServer(rA)
	t.Cleanup(srvA.Close)

	srvB, _ := newMockGuardedAgent(t, tokenB, "CA-B", 64548, 61655)
	portA := uint32(srvA.Listener.Addr().(*net.TCPAddr).Port)
	portB := uint32(srvB.Listener.Addr().(*net.TCPAddr).Port)

	bootPath := filepath.Join(t.TempDir(), utils.BootProgressFileName)
	initialURI := fmt.Sprintf("http://%s:%d/agent", mockAgentHost(false), portA)
	retargetedURI := fmt.Sprintf("http://%s:%d/agent", mockAgentHost(false), portB)

	confB := config.New()
	confB.Agent.AgentPort = portA
	confB.Agent.AgentURI = initialURI
	confB.SetAgentURI(initialURI)
	cliB := &AgentClient{
		logger: zap.NewNop(),
		client: agentHTTPClient(tokenB),
		conf:   confB,
	}
	run := newAgentRun()
	run.bootReport = bootPath
	initSeq := token.RecordLaunch(initialURI)
	run.setLaunch(initialURI, initSeq)
	t.Cleanup(func() {
		token.ForgetLaunch(initialURI, initSeq)
		if seq, ok := token.Launched(retargetedURI); ok {
			token.ForgetLaunch(retargetedURI, seq)
		}
	})
	cliB.mu.Lock()
	cliB.run = run
	cliB.mu.Unlock()

	go func() {
		time.Sleep(150 * time.Millisecond)
		raw, err := json.Marshal(utils.BootProgress{Seq: 1, AgentPort: portB, Pid: os.Getpid()})
		if err == nil {
			_ = os.WriteFile(bootPath, raw, 0o600)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := cliB.waitForAgent(ctx, make(chan error, 1), false, models.SetupOptions{})
	require.NoError(t, err)
	require.Equal(t, portB, confB.Agent.AgentPort)
	require.Equal(t, retargetedURI, confB.AgentURI())
	require.Zero(t, healthCallsA.Load(), "must never probe older foreign agent before boot.json")

	caPEM, err := cliB.fetchAgentCA(ctx)
	require.NoError(t, err)
	require.Equal(t, "CA-B", string(caPEM))
}

// TestWaitForAgent_StaleInFlightResponsesAfterRetargetAreIgnored proves that
// if a health probe to an earlier target URI is already in flight when the
// client retargets to Agent B's port, BOTH a stale in-flight 401 AND a stale
// in-flight 200 OK from the superseded URI are ignored instead of poisoning
// or hijacking the healthy run.
func TestWaitForAgent_StaleInFlightResponsesAfterRetargetAreIgnored(t *testing.T) {
	const tokenB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	for _, staleStatus := range []int{http.StatusUnauthorized, http.StatusOK} {
		t.Run(fmt.Sprintf("stale_%d", staleStatus), func(t *testing.T) {
			probeArrived := make(chan struct{})
			releaseStale := make(chan struct{})
			var firstProbe syncOnceFlag

			srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/agent/health" {
					firstProbe.Do(func() { close(probeArrived) })
					<-releaseStale
					if staleStatus == http.StatusOK {
						w.Header().Set(models.AgentProxyPortHeader, "16789")
						w.Header().Set(models.AgentDNSPortHeader, "26789")
					}
					w.WriteHeader(staleStatus)
					return
				}
				w.WriteHeader(http.StatusUnauthorized)
			}))
			t.Cleanup(func() {
				select {
				case <-releaseStale:
				default:
					close(releaseStale)
				}
				srvA.Close()
			})
			srvB, _ := newMockGuardedAgent(t, tokenB, "CA-B", 64548, 61655)
			portA := uint32(srvA.Listener.Addr().(*net.TCPAddr).Port)
			portB := uint32(srvB.Listener.Addr().(*net.TCPAddr).Port)

			initialURI := fmt.Sprintf("http://localhost:%d/agent", portA)
			retargetedURI := fmt.Sprintf("http://localhost:%d/agent", portB)

			confB := config.New()
			confB.Agent.AgentPort = portA
			confB.Agent.AgentURI = initialURI
			confB.SetAgentURI(initialURI)
			cliB := &AgentClient{
				logger: zap.NewNop(),
				client: agentHTTPClient(tokenB),
				conf:   confB,
			}
			run := newAgentRun()
			initSeq := token.RecordLaunch(initialURI)
			run.setLaunch(initialURI, initSeq)
			t.Cleanup(func() {
				token.ForgetLaunch(initialURI, initSeq)
				if seq, ok := token.Launched(retargetedURI); ok {
					token.ForgetLaunch(retargetedURI, seq)
				}
			})
			cliB.mu.Lock()
			cliB.run = run
			cliB.mu.Unlock()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			waitErrCh := make(chan error, 1)
			go func() {
				waitErrCh <- cliB.waitForAgent(ctx, make(chan error, 1), false, models.SetupOptions{})
			}()

			// Wait until the health probe to srvA is in flight.
			select {
			case <-probeArrived:
			case <-ctx.Done():
				t.Fatal("timed out waiting for in-flight probe to srvA")
			}

			// Retarget confB to Agent B BEFORE releasing srvA's stale response.
			seqB := token.RecordLaunch(retargetedURI)
			run.setLaunch(retargetedURI, seqB)
			confB.SetAgentURI(retargetedURI)

			// Now release srvA's stale 200 or 401.
			close(releaseStale)

			select {
			case err := <-waitErrCh:
				require.NoError(t, err, "stale in-flight %d from superseded URI must not abort or hijack healthy run", staleStatus)
			case <-ctx.Done():
				t.Fatalf("waitForAgent did not finish after stale %d", staleStatus)
			}
			require.True(t, run.ready.Load())
			require.False(t, run.foreignAgent.Load())
			require.Equal(t, retargetedURI, confB.AgentURI())
			require.Equal(t, uint32(64548), confB.ProxyPort, "must record Agent B's proxy port, never stale srvA's")
			require.Equal(t, uint32(61655), confB.DNSPort, "must record Agent B's DNS port, never stale srvA's")
			caPEM, err := cliB.fetchAgentCA(ctx)
			require.NoError(t, err)
			require.Equal(t, "CA-B", string(caPEM))
		})
	}
}

type syncOnceFlag struct{ done atomic.Bool }

func (f *syncOnceFlag) Do(fn func()) {
	if f.done.CompareAndSwap(false, true) {
		fn()
	}
}

// TestWaitForAgent_DockerMode401BeforeContainerReadyWaitsForPortTakenExit
// verifies that in docker-run mode:
//   - a 401 before our own container reports Ready: true does NOT short-circuit
//     with non-retryable ErrForeignAgent, so docker run's own retryable
//     utils.ErrPortTaken exit wins;
//   - a 401 AFTER our own container reports Ready: true fails loudly with
//     pkg.ErrForeignAgent.
func TestWaitForAgent_DockerMode401BeforeContainerReadyWaitsForPortTakenExit(t *testing.T) {
	const tokenA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const tokenB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	t.Run("before container reports ready, docker run ErrPortTaken wins", func(t *testing.T) {
		srvA, _ := newMockGuardedAgent(t, tokenA, "CA-A", 16789, 26789)
		origLook, origBootLook := bootLook, containerBootLook
		bootLook = 20 * time.Millisecond
		containerBootLook = func(*zap.Logger, containerAPI, *namedContainer) (func(context.Context) (utils.BootProgress, bool), func(context.Context) bool) {
			return func(context.Context) (utils.BootProgress, bool) {
				return utils.BootProgress{Seq: 1, Ready: false}, true
			}, func(context.Context) bool { return true }
		}
		t.Cleanup(func() { bootLook, containerBootLook = origLook, origBootLook })

		confB := config.New()
		confB.Agent.AgentURI = srvA.URL + "/agent"
		confB.SetAgentURI(confB.Agent.AgentURI)
		cliB := &AgentClient{
			logger: zap.NewNop(),
			client: agentHTTPClient(tokenB),
			conf:   confB,
		}
		run := newAgentRun()
		cliB.mu.Lock()
		cliB.run = run
		cliB.mu.Unlock()

		exited := make(chan error, 1)
		go func() {
			time.Sleep(150 * time.Millisecond)
			exited <- fmt.Errorf("docker run failed: %w", utils.ErrPortTaken)
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := cliB.waitForAgent(ctx, exited, true, models.SetupOptions{KeployContainer: "keploy-v3-test"})
		require.ErrorIs(t, err, utils.ErrPortTaken, "must let docker run's retryable ErrPortTaken win before container is ready")
		require.NotErrorIs(t, err, pkg.ErrForeignAgent)
	})

	t.Run("after container reports ready, 401 fails loudly with ErrForeignAgent", func(t *testing.T) {
		srvA, _ := newMockGuardedAgent(t, tokenA, "CA-A", 16789, 26789)
		origLook, origBootLook := bootLook, containerBootLook
		bootLook = 10 * time.Millisecond
		containerBootLook = func(*zap.Logger, containerAPI, *namedContainer) (func(context.Context) (utils.BootProgress, bool), func(context.Context) bool) {
			return func(context.Context) (utils.BootProgress, bool) {
				return utils.BootProgress{Seq: 2, Ready: true}, true
			}, func(context.Context) bool { return true }
		}
		t.Cleanup(func() { bootLook, containerBootLook = origLook, origBootLook })

		confB := config.New()
		confB.Agent.AgentURI = srvA.URL + "/agent"
		confB.SetAgentURI(confB.Agent.AgentURI)
		cliB := &AgentClient{
			logger: zap.NewNop(),
			client: agentHTTPClient(tokenB),
			conf:   confB,
		}
		run := newAgentRun()
		cliB.mu.Lock()
		cliB.run = run
		cliB.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := cliB.waitForAgent(ctx, make(chan error, 1), true, models.SetupOptions{KeployContainer: "keploy-v3-test"})
		require.ErrorIs(t, err, pkg.ErrForeignAgent)
		require.True(t, run.foreignAgent.Load())
	})
}

// TestWaitForAgent_CancelBeforeBootReportNeverProbesOrStopsCandidateURI ensures
// that if Foreign Agent A (even with a shared KEPLOY_AGENT_TOKEN) owns
// candidate port P and ctx is cancelled before Agent B ever writes boot.json,
// waitForAgent sends zero probes to P and endAgent skips POST /agent/stop so
// Foreign Agent A is never touched while our own child process is still terminated.
func TestWaitForAgent_CancelBeforeBootReportNeverProbesOrStopsCandidateURI(t *testing.T) {
	const sharedToken = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

	srvA, healthCallsA, stopCallsA := newMockGuardedAgentWithCounts(t, sharedToken, "CA-A", 16789, 26789)

	confB := config.New()
	confB.Agent.AgentURI = srvA.URL + "/agent"
	confB.SetAgentURI(confB.Agent.AgentURI)
	cliB := &AgentClient{
		logger: zap.NewNop(),
		client: agentHTTPClient(sharedToken),
		conf:   confB,
	}
	run := newAgentRun()
	run.bootReport = filepath.Join(t.TempDir(), utils.BootProgressFileName) // never written
	cliB.mu.Lock()
	cliB.run = run
	cliB.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- cliB.waitForAgent(ctx, make(chan error, 1), false, models.SetupOptions{})
	}()

	// Wait past several health ticks before cancelling to prove no probe leaks to Agent A.
	time.Sleep(150 * time.Millisecond)
	cancel()

	select {
	case err := <-errCh:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(3 * time.Second):
		t.Fatal("waitForAgent did not return after cancel")
	}

	var askCalled, termCalled atomic.Bool
	cliB.endAgent(run, 12345,
		func() error { askCalled.Store(true); run.exited(); return nil },
		func() error { termCalled.Store(true); run.exited(); return nil },
		func(bool) error { return nil },
		killReach{},
		func(context.Context) (utils.TeardownProgress, bool) { return utils.TeardownProgress{}, false },
	)
	require.Zero(t, healthCallsA.Load(), "waitForAgent must never probe unverified candidate URI before boot.json")
	require.False(t, askCalled.Load(), "endAgent must skip POST /agent/stop when native agent never confirmed its port")
	require.True(t, termCalled.Load())
	require.Zero(t, stopCallsA.Load())
}

// TestWaitForAgent_NativeBootReportConfirmedPortWithWrongTokenFailsLoudly
// ensures that if boot.json confirms the exact port that returns 401,
// waitForAgent fails loudly with pkg.ErrForeignAgent instead of looping.
func TestWaitForAgent_NativeBootReportConfirmedPortWithWrongTokenFailsLoudly(t *testing.T) {
	const tokenA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const tokenB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	srvA, _ := newMockGuardedAgent(t, tokenA, "CA-A", 16789, 26789)
	portA := uint32(srvA.Listener.Addr().(*net.TCPAddr).Port)

	bootPath := filepath.Join(t.TempDir(), utils.BootProgressFileName)
	raw, err := json.Marshal(utils.BootProgress{Seq: 1, AgentPort: portA, Pid: os.Getpid()})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(bootPath, raw, 0o600))

	confB := config.New()
	confB.Agent.AgentPort = portA
	confB.Agent.AgentURI = fmt.Sprintf("http://%s:%d/agent", mockAgentHost(false), portA)
	confB.SetAgentURI(confB.Agent.AgentURI)
	cliB := &AgentClient{
		logger: zap.NewNop(),
		client: agentHTTPClient(tokenB),
		conf:   confB,
	}
	run := newAgentRun()
	run.bootReport = bootPath
	cliB.mu.Lock()
	cliB.run = run
	cliB.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = cliB.waitForAgent(ctx, make(chan error, 1), false, models.SetupOptions{})
	require.ErrorIs(t, err, pkg.ErrForeignAgent)
	require.False(t, run.ready.Load())
}

// TestSetup_PropagatesRetargetedAgentPortAndCleansUpOnCAFetchFailure exercises
// AgentClient.Setup end-to-end with a fake native agent script to verify:
//  1. When the native agent retargets to portB via boot.json, Setup propagates
//     portB into opts.AgentPort / KEPLOY_MOCK_AGENT (not the stale candidate port).
//  2. When fetchAgentCA fails, Setup's deferred cleanup stops the agent instead
//     of leaking it because err was shadowed by caErr.
func TestSetup_PropagatesRetargetedAgentPortAndCleansUpOnCAFetchFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX sh fake native agent script")
	}

	writeFakeAgentScript := func(t *testing.T, reportPort uint32, pidFile string) string {
		t.Helper()
		script := filepath.Join(t.TempDir(), "fake-keploy.sh")
		body := fmt.Sprintf(`#!/bin/sh
echo "$$" > %q
pf=""
while [ $# -gt 0 ]; do
  case "$1" in
    --teardown-progress-file) pf="$2"; shift 2 ;;
    --teardown-progress-file=*) pf="${1#*=}"; shift ;;
    *) shift ;;
  esac
done
if [ -n "$pf" ]; then
  dir=$(dirname "$pf")
  printf '{"seq":1,"agentPort":%d,"pid":%%d}\n' "$$" > "$dir/%s"
fi
exec sleep 60
`, pidFile, reportPort, utils.BootProgressFileName)
		require.NoError(t, os.WriteFile(script, []byte(body), 0o700))
		return script
	}

	makeMockAgent := func(t *testing.T, tok string, caStatus int, pidFile string) (*httptest.Server, *atomic.Int32) {
		t.Helper()
		var stopCalls atomic.Int32
		r := chi.NewRouter()
		r.Use(routes.Authenticate(zap.NewNop(), tok))
		r.Route("/agent", func(r chi.Router) {
			r.Get("/health", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(models.AgentProxyPortHeader, "54321")
				w.Header().Set(models.AgentDNSPortHeader, "54322")
				w.WriteHeader(http.StatusOK)
			})
			r.Get("/ca", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(caStatus)
				if caStatus == http.StatusOK {
					_, _ = w.Write([]byte("-----BEGIN CERTIFICATE-----\nTEST\n-----END CERTIFICATE-----\n"))
				}
			})
			r.Post("/stop", func(w http.ResponseWriter, _ *http.Request) {
				stopCalls.Add(1)
				if raw, err := os.ReadFile(pidFile); err == nil {
					if pid, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && pid > 0 {
						if proc, ferr := os.FindProcess(pid); ferr == nil {
							_ = proc.Kill()
						}
					}
				}
				w.WriteHeader(http.StatusOK)
			})
		})
		srv := httptest.NewServer(r)
		t.Cleanup(srv.Close)
		return srv, &stopCalls
	}

	t.Run("retargeted native agent port propagates to KEPLOY_MOCK_AGENT", func(t *testing.T) {
		for _, k := range []string{"KEPLOY_MOCK_AGENT", token.MockAgentTokenEnv, "NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "CARGO_HTTP_CAINFO"} {
			t.Setenv(k, "")
		}

		pidFile := filepath.Join(t.TempDir(), "agent.pid")
		srvB, _ := makeMockAgent(t, token.Session(), http.StatusOK, pidFile)
		portB := uint32(srvB.Listener.Addr().(*net.TCPAddr).Port)
		// Hold a separate candidate port so Setup picks a free portA != portB,
		// then our fake native agent announces portB in boot.json.
		script := writeFakeAgentScript(t, portB, pidFile)

		origBin, origElev, origCmd := nativeAgentBinary, nativeAgentElevates, newNativeAgentCommand
		nativeAgentBinary = func() (string, error) { return script, nil }
		nativeAgentElevates = func(string) bool { return false }
		newNativeAgentCommand = func(bin string, args []string, _ bool) *exec.Cmd { return exec.Command(bin, args...) }
		t.Cleanup(func() {
			nativeAgentBinary, nativeAgentElevates, newNativeAgentCommand = origBin, origElev, origCmd
		})

		conf := config.New()
		conf.CommandType = string(utils.Native)
		cli := &AgentClient{
			logger: zap.NewNop(),
			client: agentHTTPClient(token.Session()),
			conf:   conf,
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		grp, gctx := errgroup.WithContext(ctx)
		gctx = context.WithValue(gctx, models.ErrGroupKey, grp)
		t.Cleanup(func() {
			cli.stopAgent()
			cancel()
			_ = grp.Wait()
			uriB := fmt.Sprintf("http://%s:%d/agent", mockAgentHost(false), portB)
			if seq, ok := token.Launched(uriB); ok {
				token.ForgetLaunch(uriB, seq)
			}
		})

		err := cli.Setup(gctx, "true", models.SetupOptions{
			CommandType: string(utils.Native),
			MockMode:    true,
		})
		require.NoError(t, err)
		require.Equal(t, portB, conf.Agent.AgentPort)
		require.Equal(t, fmt.Sprintf("http://%s:%d", mockAgentHost(false), portB), os.Getenv("KEPLOY_MOCK_AGENT"),
			"KEPLOY_MOCK_AGENT must reflect the retargeted native agent port, not the superseded candidate port")
	})

	t.Run("fetchAgentCA failure triggers Setup defer cleanup and stops agent", func(t *testing.T) {
		pidFile := filepath.Join(t.TempDir(), "agent.pid")
		srvB, stopCalls := makeMockAgent(t, token.Session(), http.StatusInternalServerError, pidFile)
		portB := uint32(srvB.Listener.Addr().(*net.TCPAddr).Port)
		script := writeFakeAgentScript(t, portB, pidFile)

		origBin, origElev, origCmd := nativeAgentBinary, nativeAgentElevates, newNativeAgentCommand
		nativeAgentBinary = func() (string, error) { return script, nil }
		nativeAgentElevates = func(string) bool { return false }
		newNativeAgentCommand = func(bin string, args []string, _ bool) *exec.Cmd { return exec.Command(bin, args...) }
		t.Cleanup(func() {
			nativeAgentBinary, nativeAgentElevates, newNativeAgentCommand = origBin, origElev, origCmd
		})

		conf := config.New()
		conf.CommandType = string(utils.Native)
		cli := &AgentClient{
			logger: zap.NewNop(),
			client: agentHTTPClient(token.Session()),
			conf:   conf,
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		grp, gctx := errgroup.WithContext(ctx)
		gctx = context.WithValue(gctx, models.ErrGroupKey, grp)
		t.Cleanup(func() {
			cancel()
			_ = grp.Wait()
			uriB := fmt.Sprintf("http://%s:%d/agent", mockAgentHost(false), portB)
			if seq, ok := token.Launched(uriB); ok {
				token.ForgetLaunch(uriB, seq)
			}
		})

		err := cli.Setup(gctx, "true", models.SetupOptions{
			CommandType: string(utils.Native),
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "fetching the CA")

		// Setup's deferred cleanup must have called stopAgent() (sending /agent/stop
		// and terminating the fake native agent child) BEFORE ctx is cancelled.
		run := cli.currentRun()
		require.NotNil(t, run)
		require.Eventually(t, run.isGone, 5*time.Second, 20*time.Millisecond,
			"Setup defer cleanup must stop the native agent when fetchAgentCA fails")
		require.GreaterOrEqual(t, stopCalls.Load(), int32(1), "Setup defer cleanup must ask the agent to stop")
	})
}

// TestWaitForAgent_NativeNoMoveKeepsSetupHostAndLogsNoRetarget (B2) verifies
// that when Setup picks http://127.0.0.1:<port>/agent and boot.json confirms
// that same port, applyBootPort keeps 127.0.0.1 (never flipping to localhost)
// and emits zero retargeting log lines.
func TestWaitForAgent_NativeNoMoveKeepsSetupHostAndLogsNoRetarget(t *testing.T) {
	const tok = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	srv, _ := newMockGuardedAgent(t, tok, "CA-OK", 54321, 54322)
	port := uint32(srv.Listener.Addr().(*net.TCPAddr).Port)

	bootPath := filepath.Join(t.TempDir(), utils.BootProgressFileName)
	raw, err := json.Marshal(utils.BootProgress{Seq: 1, AgentPort: port, Pid: os.Getpid()})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(bootPath, raw, 0o600))

	setupURI := fmt.Sprintf("http://%s:%d/agent", mockAgentHost(false), port)
	conf := config.New()
	conf.Agent.AgentPort = port
	conf.Agent.AgentURI = setupURI
	conf.SetAgentURI(setupURI)

	core, logs := observer.New(zap.InfoLevel)
	cli := &AgentClient{
		logger: zap.New(core),
		client: agentHTTPClient(tok),
		conf:   conf,
	}
	run := newAgentRun()
	run.bootReport = bootPath
	cli.mu.Lock()
	cli.run = run
	cli.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, cli.waitForAgent(ctx, make(chan error, 1), false, models.SetupOptions{}))
	require.Equal(t, setupURI, conf.AgentURI(), "no-move must keep Setup's host (127.0.0.1), never rewrite to localhost")
	for _, entry := range logs.All() {
		require.NotContains(t, entry.Message, "retargeting", "no-move must not emit a spurious retarget log")
	}
}

// TestWaitForAgent_DockerSharedTokenWaitsForContainerBootReady (N7) verifies
// that in docker-run mode with a shared KEPLOY_AGENT_TOKEN, a 200 OK from a
// foreign agent already listening on the candidate host port is NOT accepted
// before our own named container reports Ready: true, so docker run's retryable
// utils.ErrPortTaken wins cleanly.
func TestWaitForAgent_DockerSharedTokenWaitsForContainerBootReady(t *testing.T) {
	const sharedToken = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	t.Setenv(token.Env, sharedToken)
	srvA, _ := newMockGuardedAgent(t, sharedToken, "CA-A", 16789, 26789)

	origLook, origBootLook := bootLook, containerBootLook
	bootLook = 20 * time.Millisecond
	containerBootLook = func(*zap.Logger, containerAPI, *namedContainer) (func(context.Context) (utils.BootProgress, bool), func(context.Context) bool) {
		return func(context.Context) (utils.BootProgress, bool) {
			return utils.BootProgress{Seq: 1, Ready: false}, true
		}, func(context.Context) bool { return true }
	}
	t.Cleanup(func() { bootLook, containerBootLook = origLook, origBootLook })

	confB := config.New()
	confB.Agent.AgentURI = srvA.URL + "/agent"
	confB.SetAgentURI(confB.Agent.AgentURI)
	cliB := &AgentClient{
		logger: zap.NewNop(),
		client: agentHTTPClient(sharedToken),
		conf:   confB,
	}
	run := newAgentRun()
	cliB.mu.Lock()
	cliB.run = run
	cliB.mu.Unlock()

	exited := make(chan error, 1)
	go func() {
		time.Sleep(150 * time.Millisecond)
		exited <- fmt.Errorf("docker run failed: %w", utils.ErrPortTaken)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := cliB.waitForAgent(ctx, exited, true, models.SetupOptions{KeployContainer: "keploy-v3-shared-tok"})
	require.ErrorIs(t, err, utils.ErrPortTaken, "docker-run with shared token must not adopt foreign 200 OK before container Ready: true")
	require.False(t, run.ready.Load())
}

// TestWaitForAgent_StallWithoutBootReportNamesMissingPort (N10) verifies that
// when a native agent never writes boot.json and stalls, the error explicitly
// explains that the agent never reported its port.
func TestWaitForAgent_StallWithoutBootReportNamesMissingPort(t *testing.T) {
	origLook, origSilence := bootLook, bootSilence
	bootLook = 5 * time.Millisecond
	bootSilence = 40 * time.Millisecond
	t.Cleanup(func() { bootLook, bootSilence = origLook, origSilence })

	conf := config.New()
	conf.Agent.AgentURI = "http://127.0.0.1:1/agent"
	conf.SetAgentURI(conf.Agent.AgentURI)
	cli := &AgentClient{
		logger:      zap.NewNop(),
		client:      agentHTTPClient("ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"),
		conf:        conf,
		agentCancel: func() {},
	}
	run := newAgentRun()
	run.bootReport = filepath.Join(t.TempDir(), utils.BootProgressFileName) // never written
	cli.mu.Lock()
	cli.run = run
	cli.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := cli.waitForAgent(ctx, make(chan error, 1), false, models.SetupOptions{})
	require.ErrorIs(t, err, pkg.ErrAgentNotReady)
	require.Contains(t, err.Error(), "the agent never reported its port")
}
