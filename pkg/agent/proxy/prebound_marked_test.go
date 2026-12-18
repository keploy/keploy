package proxy

import (
	"context"
	"net"
	"sync"
	"syscall"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.uber.org/zap"
)

// preBoundCounter is the count of the proxy's connections that macOS's and
// Windows' hooks keep (they number the proxy's accepts themselves, from the
// shim's reports): it notes the proxy's mark of its listener and numbers each
// accepted connection.
type preBoundCounter struct {
	mu    sync.Mutex
	marks int
	next  uint64
}

func (c *preBoundCounter) MarkProxyListener(syscall.RawConn) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.marks++
	return nil
}

func (c *preBoundCounter) ProxyConnPair(syscall.RawConn) (agent.ProxyConnPairing, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.next++
	return agent.ProxyConnPairing{Seq: c.next}, nil
}

func (c *preBoundCounter) markCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.marks
}

// A proxy that starts on the listener its agent bound and held before the
// hooks were made (PreBindPorts: a native macOS or Windows agent's) is counted
// as one that bound its own listener is: the hooks that count the proxy's
// connections mark it, once, and the canary is counted before the proxy says
// it is ready. A pre-bound listener left unmarked had every count unknown from
// the start: with the proven switch no test's end could be settled, and with
// it off an agent settling reads read every test's misses at once, with a
// warning at each start.
func TestAPreBoundProxyListenerIsMarkedForTheHooksCount(t *testing.T) {
	pb, err := PreBindPorts(context.Background(), zap.NewNop(), 0, 0, 0, false)
	if err != nil {
		t.Fatalf("PreBindPorts: %v", err)
	}
	t.Cleanup(pb.CloseUnused)

	cfg := config.New()
	cfg.ProxyPort, cfg.DNSPort = pb.ProxyPort, pb.DNSPort
	p := New(zap.NewNop(), plainDestInfo{}, cfg)
	c := &preBoundCounter{}
	p.SetListenerCounter(c)

	ctx, cancel := context.WithCancel(WithPreBoundSockets(context.Background(), pb))
	ready := make(chan error, 1)
	done := make(chan error, 1)
	go func() { done <- p.Serve(ctx, ready) }()
	t.Cleanup(func() {
		cancel()
		<-done // the test binary's -timeout bounds it
	})
	if err := <-ready; err != nil {
		t.Fatalf("the proxy reported not ready: %v", err)
	}

	if got := uint32(p.Listener.Addr().(*net.TCPAddr).Port); got != pb.ProxyPort || p.Port != pb.ProxyPort {
		t.Fatalf("the proxy listens on %d (Port %d); want the pre-bound %d", got, p.Port, pb.ProxyPort)
	}
	wantMarks := len(pb.ProxyTargets)
	if wantMarks == 0 {
		wantMarks = 1
	}
	if m := c.markCount(); m != wantMarks {
		t.Fatalf("the hooks were asked to mark the pre-bound listener %d times; want %d", m, wantMarks)
	}
	if n, err := p.Accepted(); err != nil || n != uint64(wantMarks) {
		t.Fatalf("Accepted() after the start = %d, %v; want the canary's %d", n, err, wantMarks)
	}
	if !p.CountedFromStart() {
		t.Fatal("the proxy started on a pre-bound listener is not counted from its start")
	}
}
