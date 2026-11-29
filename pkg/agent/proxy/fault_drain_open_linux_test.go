//go:build linux

package proxy

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"go.uber.org/zap"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	ossHttp "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
)

// secondPair pairs a second connection on p (appSeq 2), accepted through the
// proxy's own accept as untoldPair's first one is.
func secondPair(t *testing.T, p *Proxy) (app, served *net.TCPConn, tracked *trackedConn) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	c, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	app = c.(*net.TCPConn)
	t.Cleanup(func() { _ = app.Close() })
	s, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	p.paired.add(s.(*net.TCPConn), 2, 0)
	_, tracked = p.acceptedConn(context.Background(), s)
	if tracked == nil || tracked.pairHoldPastFIN == nil {
		t.Fatal("premise: the proxy's accept keeps the second paired connection, its past-FIN holds registered")
	}
	t.Cleanup(func() { p.inflight.forget(tracked) })
	return app, s.(*net.TCPConn), tracked
}

// A drain that releases the past-FIN hold of a connection the application's
// stop ended leaves every connection it does not wait for as it was: one the
// application still holds open (no FIN) is not marked drained by it, so a
// fault answer that connection later half-closes on still holds past its FIN,
// as the application's own timeout needs, until a later drain releases it.
func TestADrainReleasingAClosingConnectionLeavesAnOpenOneUndrained(t *testing.T) {
	p, appA, trackedA := untoldPair(t)
	servedA := proxyServed(t, p)
	appB, servedB, trackedB := secondPair(t, p)

	runCtx, cancelRun := context.WithCancel(context.Background())
	t.Cleanup(cancelRun)
	h := ossHttp.New(zap.NewNop()).(*ossHttp.HTTP)
	enact := func(app *net.TCPConn, served net.Conn, tracked *trackedConn, name string, end func() error) <-chan error {
		t.Helper()
		req := []byte("GET /slow HTTP/1.1\r\nHost: dep\r\n\r\n")
		if _, err := app.Write(req); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(tracked, make([]byte, len(req))); err != nil {
			t.Fatal(err)
		}
		if err := end(); err != nil {
			t.Fatal(err)
		}
		awaitState(t, served.(*net.TCPConn), peerEnded, "the application's FIN on "+name)
		stub := &models.Mock{Name: name, Kind: models.HTTP, Spec: models.MockSpec{
			Fault: &models.Fault{Kind: models.FaultTimeout, AppEndedFirst: true},
		}}
		done := make(chan error, 1)
		go func() {
			defer p.paired.remove(served)
			_, err := h.EnactFault(integrations.WithRequestHolder(runCtx, tracked), tracked, stub)
			_ = tracked.Close()
			done <- err
		}()
		return done
	}

	// A: the application's stop ended it while its fault answer was held
	// past FIN. B: still open, so the drain neither waits for it nor marks it.
	doneA := enact(appA, servedA, trackedA, "mock-a", appA.Close)
	awaitIdle(t, trackedA, doneA)
	if err := drainAnswers(t, drainReturns(context.Background(), p), "once it released A's past-FIN hold"); err != nil {
		t.Fatalf("PairedBytesDrain = %v, want nil", err)
	}
	if err := <-doneA; err != nil {
		t.Fatalf("EnactFault on A = %v, want nil", err)
	}

	// B half-closes on its own fault answer after that drain: the hold still
	// outlasts its FIN, the application gets nothing until its own timeout.
	doneB := enact(appB, servedB, trackedB, "mock-b", appB.CloseWrite)
	for deadline := time.Now().Add(5 * time.Second); trackedB.idle.Load() == 0; time.Sleep(time.Millisecond) {
		select {
		case err := <-doneB:
			t.Fatalf("EnactFault on B returned (%v) at its half-close instead of holding past its FIN: the earlier drain, which waited only for A, marked B drained while it was open", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("premise: B's handler never entered its past-FIN hold")
		}
	}
	_ = appB.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if n, rerr := appB.Read(make([]byte, 16)); n != 0 || !errors.Is(rerr, os.ErrDeadlineExceeded) {
		t.Fatalf("B, open while an earlier drain released A, read %d bytes, %v after its half-close; want 0 bytes and its own timeout (the earlier drain must not have marked it drained)", n, rerr)
	}
	select {
	case err := <-doneB:
		t.Fatalf("EnactFault on B returned (%v) before any drain of B or the run's end", err)
	default:
	}

	// A later drain, now that B's application end has ended, releases it.
	if err := drainAnswers(t, drainReturns(context.Background(), p), "once a later drain releases B's past-FIN hold"); err != nil {
		t.Fatalf("later PairedBytesDrain = %v, want nil", err)
	}
	if err := <-doneB; err != nil {
		t.Fatalf("EnactFault on B = %v, want nil", err)
	}
}
