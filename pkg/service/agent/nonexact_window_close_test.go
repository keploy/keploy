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
}

func newWindowCloseSettleProxy(pending int) *windowCloseSettleProxy {
	return &windowCloseSettleProxy{
		pending:  pending,
		changed:  make(chan struct{}),
		closedCh: make(chan struct{}),
	}
}

func (p *windowCloseSettleProxy) CloseActiveTestWindow(testName string) {
	p.mu.Lock()
	p.events = append(p.events, "close:"+testName)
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
	p.events = append(p.events, "settled")
	old := p.changed
	p.changed = make(chan struct{})
	p.mu.Unlock()
	close(old)
}

func TestAgentCloseActiveTestWindowClosesWindowAndSettlesInFlightBeforeReturning(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	p := newWindowCloseSettleProxy(1)
	cfg := config.New()
	cfg.Agent.Mode = models.MODE_TEST
	a := &Agent{logger: zap.NewNop(), Proxy: p, config: cfg}

	done := make(chan error, 1)
	go func() {
		done <- a.CloseActiveTestWindow(context.Background(), "test-1")
	}()

	// Window must close immediately even while an in-flight call is still running.
	select {
	case <-p.closedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("CloseActiveTestWindow did not close the proxy window")
	}

	// Must stay blocked until the in-flight call completes (settling before N+1 opens).
	select {
	case err := <-done:
		t.Fatalf("CloseActiveTestWindow returned early while 1 call was still in flight: %v", err)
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
	if len(p.events) != 2 || p.events[0] != "close:test-1" || p.events[1] != "settled" {
		t.Fatalf("events = %v; want [close:test-1 settled]", p.events)
	}
}
