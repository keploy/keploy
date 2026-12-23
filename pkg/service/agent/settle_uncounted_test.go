package agent

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type uncountedNoDest struct{}

func (uncountedNoDest) Get(context.Context, uint16) (*coreAgent.NetworkAddress, error) {
	return nil, errors.New("none")
}
func (uncountedNoDest) Delete(context.Context, uint16) error { return nil }

type uncountedNumberingHooks struct {
	*connHooks
	seq atomic.Uint64
}

func (h *uncountedNumberingHooks) ProxyConnPair(syscall.RawConn) (coreAgent.ProxyConnPairing, error) {
	n := h.seq.Add(1)
	if n == 1 {
		return coreAgent.ProxyConnPairing{Seq: n}, nil
	}
	return coreAgent.ProxyConnPairing{
		Seq:    n,
		AppSeq: n - 1,
		Dst:    &coreAgent.NetworkAddress{Version: 4, IPv4Addr: 0x7f000001, Port: 1},
	}, nil
}

type uncountedCanaryHooks struct {
	*connHooks
	from uint64
	seq  atomic.Uint64
}

func (h *uncountedCanaryHooks) ProxyConnPair(syscall.RawConn) (coreAgent.ProxyConnPairing, error) {
	if n := h.seq.Add(1); n < h.from {
		return coreAgent.ProxyConnPairing{Seq: n}, nil
	}
	return coreAgent.ProxyConnPairing{}, errors.New("an accepted connection of the proxy's marked listener has no sequence number")
}

func startRealAgentWithHooks(t *testing.T, hooks coreAgent.Hooks, logger *zap.Logger) (*Agent, *proxyPkg.Proxy) {
	t.Helper()
	cfg := config.New()
	cfg.Agent.Mode = models.MODE_TEST
	cfg.Agent.ClientNSPID = uint32(os.Getppid())
	cfg.ProxyPort = 0
	prevAgentPID := agentPID
	agentPID = -1
	prevSkip := proxyPkg.SkipNsswitchForTest
	proxyPkg.SkipNsswitchForTest = true
	p := proxyPkg.New(zap.NewNop(), uncountedNoDest{}, cfg)
	a := &Agent{logger: logger, Proxy: p, config: cfg, Hooks: hooks}
	a.markProxyListener()
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan error, 1)
	done := make(chan error, 1)
	go func() { done <- p.Serve(ctx, ready) }()
	t.Cleanup(func() {
		cancel()
		<-done
		proxyPkg.SkipNsswitchForTest = prevSkip
		agentPID = prevAgentPID
	})
	require.NoError(t, <-ready)
	require.NoError(t, p.Mock(ctx, models.OutgoingOptions{}))
	a.latchCounting()
	a.proven.losses = a.markCaptureLosses(ctx)
	return a, p
}

type uncountedStubProxy struct {
	gracefulProxy
	counted bool
}

func (p *uncountedStubProxy) CountedFromStart() bool { return p.counted }
func (*uncountedStubProxy) GetMockErrors(context.Context) ([]models.UnmatchedCall, error) {
	return nil, nil
}

// Case 40c: On environments where the agent cannot count connections from start
// (macOS/Windows hooks without ProxyConnsReporter, refused listener mark,
// uncounted canary, or unsupported OS/build-tag proxy where PairedBytesErr != nil),
// GetMockErrors and exact-serving test boundaries must read at once with a
// single Info notice instead of failing every read with ErrProxyConnsUnsupported
// / ErrUnmatchedCallsUnread (which turned green sets into INTERNAL_ERR).
func TestAnAgentThatCannotCountReadsAtOnceAsBefore(t *testing.T) {
	for _, tc := range []struct {
		name  string
		hooks coreAgent.Hooks
		notes int
	}{
		{"hooks that do not count (macOS/Windows/unsupported)", loadedHooks{}, 1},
		{"a mark the kernel refused (unmarked Linux)", &uncountedNumberingHooks{connHooks: &connHooks{markErr: errors.New("refused"), established: 100}}, 0},
		{"a canary the kernel did not count", &uncountedCanaryHooks{connHooks: &connHooks{established: 100}, from: 1}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zap.InfoLevel)
			a, p := startRealAgentWithHooks(t, tc.hooks, zap.New(core))
			require.False(t, p.CountedFromStart(), "proxy must not claim CountedFromStart")
			require.False(t, a.countsCalls.Load(), "agent must not latch countsCalls")

			// 1. GetMockErrors must succeed at once without ErrUnmatchedCallsUnread.
			_, err := a.GetMockErrors(context.Background())
			require.NoError(t, err, "uncounted agent must read mock errors at once without INTERNAL_ERR")

			// 2. Exact serving test open + test end (keploy test) must also succeed without ErrProxyConnsUnsupported.
			require.NoError(t, a.serveKeployTestExactly(context.Background(), models.MockFilterParams{
				Exact: &models.ExactServing{Test: "test-1"},
			}, nil), "exact test open must not fail with ErrProxyConnsUnsupported on uncounted agent")
			require.NoError(t, a.serveKeployTestExactly(context.Background(), models.MockFilterParams{
				Exact: &models.ExactServing{},
			}, nil), "exact test end must not fail with ErrProxyConnsUnsupported on uncounted agent")

			// 3. Per-test ProvenBegin + ProvenEnd on an uncounted agent must also succeed cleanly.
			_, serr := a.ClaimInstance(context.Background(), models.InstanceReq{
				Key: "pkg",
			}, os.Getpid())
			require.Nil(t, serr)
			_, serr = a.ProvenBegin(context.Background(), models.ScopeReq{
				Name:    "TestUncounted",
				CanSkip: true,
			})
			require.Nil(t, serr, "ProvenBegin must not fail with ErrProxyConnsUnsupported on uncounted agent")
			endResp, serr := a.ProvenEnd(context.Background(), models.ScopeReq{
				Name:    "TestUncounted",
				Outcome: "passed",
			})
			require.Nil(t, serr, "ProvenEnd must not fail with ErrProxyConnsUnsupported on uncounted agent")
			require.NotEqual(t, models.ScopeActionFail, endResp.Action, "uncounted agent must not fail green test with INTERNAL_ERR: %s", endResp.Reason)

			// 4. Info notice logged once for hooks that do not count; zero Warn/Error spam.
			require.Equal(t, tc.notes, logs.FilterMessageSnippet("do not count the calls waiting for its proxy").Len())
			require.Zero(t, logs.FilterLevelExact(zap.WarnLevel).Len(), "agent must not warn on expected non-counting hooks")
		})
	}

	// Also verify the CountingReporter=false path directly (e.g. macOS xnu table
	// unreadable or !linux/!darwin/!windows pairbytes_other.go where hooks
	// implement ProxyConnsReporter but proxy.CountedFromStart() is false).
	t.Run("proxy whose paired bytes cannot be read (CountedFromStart false)", func(t *testing.T) {
		mp := &uncountedStubProxy{counted: false}
		ch := &connHooks{err: models.ErrProxyConnsUnsupported}
		a := &Agent{
			logger: zap.NewNop(),
			Hooks:  ch,
			Proxy:  mp,
			config: &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}},
		}
		a.latchCounting()
		require.False(t, a.countsCalls.Load())
		_, err := a.GetMockErrors(context.Background())
		require.NoError(t, err, "CountedFromStart=false must read mock errors at once without INTERNAL_ERR")
	})
}

// Case 40c negative guard: an agent that WAS counted from start and later loses
// its count MUST still fail closed with ErrUnmatchedCallsUnread (never silently
// degrade back to uncounted reads).
func TestAnAgentThatLosesItsCountStillFailsClosed(t *testing.T) {
	h := &uncountedCanaryHooks{connHooks: &connHooks{}, from: 2}
	a, p := startRealAgentWithHooks(t, h, zap.NewNop())
	if !p.CountedFromStart() {
		// On platforms without Linux paired-bytes counting (e.g. Windows/macOS without
		// shim send counter or !linux/!darwin/!windows build), CountedFromStart is false
		// by design; test the counted-then-lost invariant via an uncountedStubProxy.
		mp := &uncountedStubProxy{counted: true}
		ch := &connHooks{err: models.ErrProxyConnsUnsupported}
		a2 := &Agent{logger: zap.NewNop(), Hooks: ch, Proxy: mp, config: &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}}}
		a2.latchCounting()
		require.True(t, a2.countsCalls.Load())
		_, err := a2.GetMockErrors(context.Background())
		require.ErrorIs(t, err, models.ErrUnmatchedCallsUnread, "lost count after CountedFromStart must still fail closed")
		return
	}
	require.True(t, a.countsCalls.Load())
	h.mu.Lock()
	h.err = models.ErrProxyConnsUnsupported
	h.mu.Unlock()
	_, err := a.GetMockErrors(context.Background())
	require.ErrorIs(t, err, models.ErrUnmatchedCallsUnread, "lost count after CountedFromStart must still fail closed")
}
