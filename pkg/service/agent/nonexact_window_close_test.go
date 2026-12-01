package agent

import (
	"context"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

type windowCloseSettleProxy struct {
	coreAgent.Proxy
	mu       sync.Mutex
	events   []string
	pending  int
	changed  chan struct{}
	closedCh chan struct{}
	// open is whether the test's per-test pool still serves: an in-flight
	// call that completes while it is open is answered from its own test's
	// recording ("served"), one that completes after the close misses.
	open bool
}

func newWindowCloseSettleProxy(pending int) *windowCloseSettleProxy {
	return &windowCloseSettleProxy{
		pending:  pending,
		changed:  make(chan struct{}),
		closedCh: make(chan struct{}),
		open:     true,
	}
}

func (p *windowCloseSettleProxy) CloseActiveTestWindow(testName string) {
	p.mu.Lock()
	p.events = append(p.events, "close:"+testName)
	p.open = false
	p.mu.Unlock()
	close(p.closedCh)
}

func (p *windowCloseSettleProxy) InFlightChanged() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.changed
}

func (p *windowCloseSettleProxy) InFlightState(_ bool) (int, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pending, nil
}

func (p *windowCloseSettleProxy) InFlightPendingProgress(_ bool) map[uint64]uint64 {
	return nil
}

func (p *windowCloseSettleProxy) finishOne() {
	p.mu.Lock()
	p.pending = 0
	if p.open {
		p.events = append(p.events, "served")
	} else {
		p.events = append(p.events, "missed")
	}
	old := p.changed
	p.changed = make(chan struct{})
	p.mu.Unlock()
	close(old)
}

// TestAgentCloseActiveTestWindowSettlesInFlightOnItsOwnPoolBeforeClosing:
// a call test-1's application had in flight when test-1's answer came is
// test-1's own (never background unless declared or learned), so it is
// answered from test-1's own recording: the settle runs while test-1's pool
// still serves, the pool is emptied only after it, and the close returns only
// then, before test-2 opens. Closing first made that call miss though its
// recording was in the pool.
func TestAgentCloseActiveTestWindowSettlesInFlightOnItsOwnPoolBeforeClosing(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	p := newWindowCloseSettleProxy(1)
	cfg := config.New()
	cfg.Agent.Mode = models.MODE_TEST
	a := &Agent{logger: zap.NewNop(), Proxy: p, config: cfg}

	done := make(chan error, 1)
	go func() {
		done <- a.CloseActiveTestWindow(context.Background(), "test-1")
	}()

	// While the in-flight call is pending the close neither returns nor
	// empties the pool.
	select {
	case err := <-done:
		t.Fatalf("CloseActiveTestWindow returned early while 1 call was still in flight: %v", err)
	case <-p.closedCh:
		t.Fatal("CloseActiveTestWindow emptied test-1's pool while its in-flight call was still pending")
	case <-time.After(40 * time.Millisecond):
	}

	p.finishOne()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("CloseActiveTestWindow: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("CloseActiveTestWindow did not return after in-flight call drained")
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.events) != 2 || p.events[0] != "served" || p.events[1] != "close:test-1" {
		t.Fatalf("events = %v; want [served close:test-1]: the in-flight call answered from test-1's pool, then the close", p.events)
	}
}

// TestAgentCloseActiveTestWindowClosesWithNothingInFlight: with no call in
// flight the close empties the pool at once and returns.
func TestAgentCloseActiveTestWindowClosesWithNothingInFlight(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	p := newWindowCloseSettleProxy(0)
	cfg := config.New()
	cfg.Agent.Mode = models.MODE_TEST
	a := &Agent{logger: zap.NewNop(), Proxy: p, config: cfg}
	if err := a.CloseActiveTestWindow(context.Background(), "test-1"); err != nil {
		t.Fatalf("CloseActiveTestWindow: %v", err)
	}
	select {
	case <-p.closedCh:
	default:
		t.Fatal("CloseActiveTestWindow did not close the proxy window")
	}
}
