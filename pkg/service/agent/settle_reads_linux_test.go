//go:build linux

package agent

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// noDest names no connection's destination: the proxy's handler of a
// connection it accepts gives the connection up.
type noDest struct{}

func (noDest) Get(context.Context, uint16) (*coreAgent.NetworkAddress, error) {
	return nil, errors.New("none")
}
func (noDest) Delete(context.Context, uint16) error { return nil }

// numberingHooks are connHooks that number each connection the proxy accepts,
// as the kernel's count does: 1, 2, ...; and pair each after the first (the
// proxy's canary, which is no application's) with an application connection
// going to a closed port, so it is an application's call, never an unpaired
// connection the proxy refuses.
type numberingHooks struct {
	*connHooks
	seq atomic.Uint64
}

func (h *numberingHooks) ProxyConnPair(syscall.RawConn) (coreAgent.ProxyConnPairing, error) {
	n := h.seq.Add(1)
	if n == 1 {
		return coreAgent.ProxyConnPairing{Seq: n}, nil
	}
	return coreAgent.ProxyConnPairing{Seq: n, AppSeq: n - 1, Dst: &coreAgent.NetworkAddress{Version: 4, IPv4Addr: 0x7f000001, Port: 1}}, nil
}

// realSettlingAgentWith is an agent of the given settle-reads, its real proxy
// listening as StartProxy has it listen (markProxyListener first), with the
// given hooks and logger.
func realSettlingAgentWith(t *testing.T, _ bool, hooks coreAgent.Hooks, logger *zap.Logger) (*Agent, *proxyPkg.Proxy) {
	t.Helper()
	cfg := config.New()
	cfg.Agent.Mode = models.MODE_TEST
	cfg.ProxyPort = 0
	p := proxyPkg.New(zap.NewNop(), noDest{}, cfg)
	a := &Agent{logger: logger, Proxy: p, config: cfg, Hooks: hooks}
	a.markProxyListener()
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan error, 1)
	done := make(chan error, 1)
	go func() { done <- p.Serve(ctx, ready) }()
	require.NoError(t, <-ready)
	t.Cleanup(func() { cancel(); <-done })
	a.latchCounting() // as Hook does once the proxy is up
	return a, p
}

// hookLossHooks are numberingHooks that report capture losses of their own (the
// application's connections lost before the proxy got them), and a count of
// them that can no longer be read.
type hookLossHooks struct {
	*numberingHooks
	lost   atomic.Uint64
	broken atomic.Bool
}

func (h *hookLossHooks) CaptureLosses() models.CaptureLosses {
	return models.CaptureLosses{{Kind: models.CaptureLossAppConnLost, Count: h.lost.Load()}}
}

func (h *hookLossHooks) CaptureLossesErr() error {
	if h.broken.Load() {
		return errors.New("the hooks' loss counter stopped")
	}
	return nil
}

// The capture-loss mark advances on every read, its settle failed or not: a
// loss is the read's it happened before, so the next read, with none new and
// settled, is complete.
func TestTheLossMarkAdvancesOnAReadWhoseSettleFailed(t *testing.T) {
	h := &hookLossHooks{numberingHooks: &numberingHooks{connHooks: &connHooks{}}}
	a, p := realSettlingAgentWith(t, true, h, zap.NewNop())
	accepted, err := p.Accepted()
	require.NoError(t, err)
	h.count(accepted)
	_, err = a.GetMockErrors(context.Background())
	require.NoError(t, err)
	h.lost.Add(1)
	h.connHooks.mu.Lock()
	h.connHooks.err = models.ErrProxyConnsUnsupported // this read's settle fails
	h.connHooks.mu.Unlock()
	_, err = a.GetMockErrors(context.Background())
	require.ErrorIs(t, err, models.ErrUnmatchedCallsUnread)
	h.connHooks.mu.Lock()
	h.connHooks.err = nil
	h.connHooks.mu.Unlock()
	_, err = a.GetMockErrors(context.Background())
	require.NoError(t, err, "the loss was the failed read's; none since")
}

// natProxy is a real proxy whose dropped count the test sets: a NAT'd
// connection drops a counted run to not counted (CountingLost).
type natProxy struct {
	*proxyPkg.Proxy
	ch   chan struct{}
	lost atomic.Pointer[error]
}

func (p *natProxy) CountingLost() (<-chan struct{}, error) {
	if e := p.lost.Load(); e != nil {
		return p.ch, *e
	}
	return p.ch, nil
}

func (p *natProxy) drop() {
	err := fmt.Errorf("%w: a NAT'd connection", models.ErrProxyConnsUnsupported)
	p.lost.Store(&err)
	close(p.ch)
}

// Once a NAT'd connection has dropped the run to not counted, no read of its
// misses is complete: an in-flight settle ends unread immediately (rather than
// stalling until the watchdog fires), and every later read is unread at once.
func TestAReadAfterTheRunDroppedToNotCountedIsUnread(t *testing.T) {
	h := &numberingHooks{connHooks: &connHooks{}}
	a, p := realSettlingAgentWith(t, true, h, zap.NewNop())
	np := &natProxy{Proxy: p, ch: make(chan struct{})}
	a.Proxy = np
	accepted, err := p.Accepted()
	require.NoError(t, err)
	h.count(accepted + 1) // a call the kernel completed to the proxy, never accepted
	read := make(chan error, 1)
	go func() {
		_, err := a.GetMockErrors(context.Background())
		read <- err
	}()
	select {
	case err := <-read:
		t.Fatalf("the read did not wait for the call in flight: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	np.drop()
	select {
	case err := <-read:
		require.ErrorIs(t, err, models.ErrUnmatchedCallsUnread, "the settle in flight when the run dropped to not counted")
		require.ErrorContains(t, err, "NAT'd connection", "ended by the drop, not by the stall watchdog")
	case <-time.After(30 * time.Second):
		t.Fatal("the settle in flight did not end when the run dropped to not counted")
	}
	// Nothing in flight now: a read that settled would come back complete.
	h.count(accepted)
	_, err = a.GetMockErrors(context.Background())
	require.ErrorIs(t, err, models.ErrUnmatchedCallsUnread, "a read after it")
}

// droppingHooks are numberingHooks that drop the run to not counted (its
// reason set, its signal not yet closed) as the settle reads the counts: the
// settle can then finish before its abort goroutine hears of the drop.
type droppingHooks struct {
	*numberingHooks
	np    *natProxy
	armed atomic.Bool
}

func (h *droppingHooks) ProxyConnsEstablished(ctx context.Context) (uint64, error) {
	if h.armed.CompareAndSwap(true, false) {
		err := fmt.Errorf("%w: a NAT'd connection", models.ErrProxyConnsUnsupported)
		h.np.lost.Store(&err)
	}
	return h.numberingHooks.ProxyConnsEstablished(ctx)
}

// A drop while the read settles leaves the read unread even when the settle
// finished first: a call accepted after the drop is not kept, so the settle
// could not have seen it.
func TestADropDuringTheSettleLeavesTheReadUnread(t *testing.T) {
	h := &droppingHooks{numberingHooks: &numberingHooks{connHooks: &connHooks{}}}
	a, p := realSettlingAgentWith(t, true, h, zap.NewNop())
	np := &natProxy{Proxy: p, ch: make(chan struct{})}
	h.np = np
	a.Proxy = np
	accepted, err := p.Accepted()
	require.NoError(t, err)
	h.count(accepted)
	h.armed.Store(true)
	_, err = a.GetMockErrors(context.Background())
	require.ErrorIs(t, err, models.ErrUnmatchedCallsUnread, "dropped while the read settled")
	require.ErrorContains(t, err, "NAT'd connection")
}

// The same mid-settle drop must also fail settledSince (used by endTest and
// exact test-case settling), not only GetMockErrors, so no caller can judge a
// test passed after counting was lost mid-settle.
func TestADropDuringTheSettleFailsSettledSince(t *testing.T) {
	h := &droppingHooks{numberingHooks: &numberingHooks{connHooks: &connHooks{}}}
	a, p := realSettlingAgentWith(t, true, h, zap.NewNop())
	np := &natProxy{Proxy: p, ch: make(chan struct{})}
	h.np = np
	a.Proxy = np
	accepted, err := p.Accepted()
	require.NoError(t, err)
	h.count(accepted)
	h.armed.Store(true)
	err = a.settledSince(context.Background(), true, 0, "test-1")
	require.ErrorIs(t, err, models.ErrProxyConnsUnsupported, "dropped while settledSince settled")
	require.ErrorContains(t, err, "NAT'd connection")
}
