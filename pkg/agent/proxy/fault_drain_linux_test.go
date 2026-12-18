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
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils/stall"
)

// awaitIdle waits, bounded, until tracked has entered an idle mark
// (holdUntilClosed waiting in AwaitPeerReset), or done reports the handler
// returned first.
func awaitIdle(t *testing.T, tracked *trackedConn, done <-chan error) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for tracked.idle.Load() == 0 {
		select {
		case err := <-done:
			t.Fatalf("premise: handler returned (%v) before entering the past-FIN hold", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("premise: handler never marked the connection idle in its past-FIN hold")
		}
		time.Sleep(time.Millisecond)
	}
}

// A fault answer held past the application's FIN (FaultTimeout or
// FaultStoppedReading with AppEndedFirst, served through HTTP replay or
// EnactFault as enterprise SQS replay does) waits in AwaitPeerReset for a
// reset or the run's end. When the application stops cleanly (TCP FIN, no
// RST), teardown calls PairedBytesDrain before cancelling the proxy's context:
// the drain must release the past-FIN hold so the handler closes the
// connection cleanly, pairClosing counts zero losses, and the drain returns
// promptly instead of deadlocking for drainBudget and owning app_bytes_untold.
func TestADrainReleasesAFaultAnswerHeldPastTheApplicationsFIN(t *testing.T) {
	const req = "POST / HTTP/1.1\r\nHost: localhost:9324\r\nContent-Length: 4\r\n\r\nping"
	const head = "HTTP/1.1 200 OK\r\nContent-Length: 10\r\n\r\n"

	for _, tc := range []struct {
		name     string
		viaHTTP  bool
		fault    models.Fault
		wantRead string
	}{
		{
			name:  "enact_fault/timeout_before_head",
			fault: models.Fault{Kind: models.FaultTimeout, AppEndedFirst: true},
		},
		{
			name:     "enact_fault/timeout_after_head",
			fault:    models.Fault{Kind: models.FaultTimeout, AfterHead: true, BodyBytes: 5, AppEndedFirst: true},
			wantRead: head + "01234",
		},
		{
			name:     "enact_fault/stopped_reading",
			fault:    models.Fault{Kind: models.FaultStoppedReading, AfterHead: true, BodyBytes: 5, ContentLength: 10, AppEndedFirst: true},
			wantRead: head + "01234",
		},
		{
			name:    "mock_outgoing/timeout_before_head",
			viaHTTP: true,
			fault:   models.Fault{Kind: models.FaultTimeout, AppEndedFirst: true},
		},
	} {
		for _, proven := range []string{"", "1"} {
			t.Run(tc.name+"/KEPLOY_PROVEN="+proven, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				p, app, tracked := untoldPair(t)
				served := proxyServed(t, p)
				p.PairedBytesSession(1)
				p.paired.destined(served, "[::1]:9324")

				f := tc.fault
				stub := &models.Mock{
					Name: "mock-1308",
					Kind: models.HTTP,
					Spec: models.MockSpec{
						Metadata: map[string]string{"type": "config"},
						HTTPReq: &models.HTTPReq{
							Method:     "POST",
							URL:        "http://localhost:9324/",
							ProtoMajor: 1,
							ProtoMinor: 1,
							Header:     map[string]string{"Host": "localhost:9324", "Content-Length": "4"},
							Body:       "ping",
						},
						HTTPResp: &models.HTTPResp{
							StatusCode: 200,
							Header:     map[string]string{"Content-Length": "10"},
							Body:       "0123456789",
						},
						Fault: &f,
					},
				}

				if _, err := app.Write([]byte(req)); err != nil {
					t.Fatal(err)
				}
				if !tc.viaHTTP {
					if _, err := io.ReadFull(tracked, make([]byte, len(req))); err != nil {
						t.Fatal(err)
					}
				}

				runCtx, cancelRun := context.WithCancel(context.Background())
				t.Cleanup(cancelRun)
				handlerCtx := integrations.WithRequestHolder(runCtx, tracked)

				h := ossHttp.New(zap.NewNop()).(*ossHttp.HTTP)
				done := make(chan error, 1)
				go func() {
					defer p.paired.remove(served)
					var err error
					if tc.viaHTTP {
						mm := NewMockManager(nil, nil, zap.NewNop())
						t.Cleanup(mm.Close)
						mm.SetMocksWithWindow(nil, []*models.Mock{stub}, models.BaseTime, time.Now().Add(time.Hour))
						err = h.MockOutgoing(handlerCtx, tracked, &models.ConditionalDstCfg{Addr: "[::1]:9324", Port: 9324}, mm, models.OutgoingOptions{})
					} else {
						var over bool
						over, err = h.EnactFault(handlerCtx, tracked, stub)
						if err == nil && !over {
							err = errors.New("EnactFault returned over=false, want true")
						}
					}
					_ = tracked.Close()
					done <- err
				}()

				if tc.wantRead != "" {
					_ = app.SetReadDeadline(time.Now().Add(5 * time.Second))
					got := make([]byte, len(tc.wantRead))
					if _, err := io.ReadFull(app, got); err != nil {
						t.Fatalf("app read partial answer: %v", err)
					}
					if string(got) != tc.wantRead {
						t.Fatalf("app read %q, want %q", string(got), tc.wantRead)
					}
					_ = app.SetReadDeadline(time.Time{})
				}

				// Clean application shutdown (TCP FIN, no RST).
				if err := app.Close(); err != nil {
					t.Fatal(err)
				}
				awaitState(t, served.(*net.TCPConn), peerEnded, "the application's FIN")
				awaitIdle(t, tracked, done)

				// Teardown drains paired connections BEFORE cancelling runCtx.
				clk, got := drainAt(p)
				select {
				case err := <-got:
					if err != nil {
						t.Fatalf("PairedBytesDrain = %v, want nil", err)
					}
				case <-time.After(2 * time.Second):
					// Show the exact give-up loss if the drain deadlocked.
					clk.Advance(drainBudget)
					_ = drainAnswers(t, got, "after advancing manual clock on deadlock")
					owned := stuckLosses(t, p)
					t.Fatalf("PairedBytesDrain deadlocked on past-FIN fault hold before runCtx ended; after drainBudget owned=%+v", owned)
				}

				select {
				case err := <-done:
					if err != nil {
						t.Fatalf("handler returned %v, want nil", err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("handler did not exit after PairedBytesDrain returned")
				}
				if tracked.idle.Load() != 0 {
					t.Fatalf("idle mark count = %d after drain, want 0", tracked.idle.Load())
				}
				if owned := stuckLosses(t, p); len(owned) != 0 {
					t.Fatalf("stuckLosses = %+v, want none", owned)
				}
				if lost := lossesOf(p, models.CaptureLossAppBytesLost); lost != 0 {
					t.Fatalf("app_bytes_lost = %d, want 0", lost)
				}
				if untold := lossesOf(p, models.CaptureLossAppBytesUntold); untold != 0 {
					t.Fatalf("app_bytes_untold = %d, want 0", untold)
				}
			})
		}
	}
}

// If PairedBytesDrain begins after the application's FIN arrives but before
// holdUntilClosed reads io.EOF and registers its past-FIN hold, the hold must
// still end immediately instead of blocking in AwaitPeerReset.
func TestADrainBegunBeforeTheFaultHoldReachesEOFStillReleasesIt(t *testing.T) {
	p, app, tracked := untoldPair(t)
	served := proxyServed(t, p)
	p.PairedBytesSession(1)
	p.paired.destined(served, "[::1]:9324")

	req := []byte("POST / HTTP/1.1\r\nHost: localhost:9324\r\nContent-Length: 0\r\n\r\n")
	if _, err := app.Write(req); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(tracked, make([]byte, len(req))); err != nil {
		t.Fatal(err)
	}
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	awaitState(t, served.(*net.TCPConn), peerEnded, "the application's FIN")

	// Start PairedBytesDrain BEFORE EnactFault enters holdUntilClosed.
	clk, got := drainAt(p)
	awaitDrainLook(t, clk, got)

	runCtx, cancelRun := context.WithCancel(context.Background())
	t.Cleanup(cancelRun)
	h := ossHttp.New(zap.NewNop()).(*ossHttp.HTTP)
	stub := &models.Mock{
		Name: "mock-1308",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Fault: &models.Fault{Kind: models.FaultTimeout, AppEndedFirst: true},
		},
	}
	done := make(chan error, 1)
	go func() {
		defer p.paired.remove(served)
		over, err := h.EnactFault(integrations.WithRequestHolder(runCtx, tracked), tracked, stub)
		if err == nil && !over {
			err = errors.New("EnactFault returned over=false, want true")
		}
		_ = tracked.Close()
		done <- err
	}()

	select {
	case err := <-got:
		if err != nil {
			t.Fatalf("PairedBytesDrain = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		clk.Advance(drainBudget)
		_ = drainAnswers(t, got, "after advancing manual clock on deadlock")
		t.Fatalf("PairedBytesDrain deadlocked when started before holdUntilClosed read EOF; owned=%+v", stuckLosses(t, p))
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("EnactFault = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("EnactFault did not return after drain")
	}
	if owned := stuckLosses(t, p); len(owned) != 0 {
		t.Fatalf("stuckLosses = %+v, want none", owned)
	}
}

// While the application is alive and no drain is running, a genuine half-close
// (shutdown(SHUT_WR)) on a paired connection must still hold past the FIN so
// the application hits its own timeout instead of seeing an unexpected EOF.
func TestAHalfClosedFaultHoldStillOutlastsFINUntilDrainOrRunEnd(t *testing.T) {
	p, app, tracked := untoldPair(t)
	served := proxyServed(t, p)

	req := []byte("GET /slow HTTP/1.1\r\nHost: dep\r\n\r\n")
	if _, err := app.Write(req); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(tracked, make([]byte, len(req))); err != nil {
		t.Fatal(err)
	}
	if err := app.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	awaitState(t, served.(*net.TCPConn), peerEnded, "the application's half-close FIN")

	runCtx, cancelRun := context.WithCancel(context.Background())
	t.Cleanup(cancelRun)
	h := ossHttp.New(zap.NewNop()).(*ossHttp.HTTP)
	stub := &models.Mock{
		Name: "mock-halfclose",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Fault: &models.Fault{Kind: models.FaultTimeout, AppEndedFirst: true},
		},
	}
	done := make(chan error, 1)
	go func() {
		defer p.paired.remove(served)
		_, err := h.EnactFault(integrations.WithRequestHolder(runCtx, tracked), tracked, stub)
		_ = tracked.Close()
		done <- err
	}()

	awaitIdle(t, tracked, done)

	// While no drain runs, the half-closed app still gets nothing until its own
	// timeout (os.ErrDeadlineExceeded), never an early FIN from the proxy.
	_ = app.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	n, rerr := app.Read(make([]byte, 16))
	if n != 0 || !errors.Is(rerr, os.ErrDeadlineExceeded) {
		t.Fatalf("half-closed app read %d bytes, %v; want 0 bytes and timeout (hold must outlast FIN)", n, rerr)
	}
	select {
	case err := <-done:
		t.Fatalf("EnactFault returned (%v) before drain or run end on a half-closed connection", err)
	default:
	}

	// Teardown drain releases the hold and closes cleanly.
	if err := drainAnswers(t, drainReturns(context.Background(), p), "once drain releases the past-FIN hold"); err != nil {
		t.Fatalf("PairedBytesDrain = %v, want nil", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("EnactFault = %v, want nil", err)
	}
	_ = app.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, rerr := app.Read(make([]byte, 16)); n != 0 || !errors.Is(rerr, io.EOF) {
		t.Fatalf("after drain closed the connection, app read %d bytes, %v; want EOF", n, rerr)
	}
}

// Releasing a past-FIN hold must never suppress stuck-handler detection: if a
// handler returns from EnactFault and then hangs without closing/removing the
// connection, PairedBytesDrain must still wait drainBudget and own
// app_bytes_untold.
func TestADrainStillGivesUpOnAStuckHandlerAfterReleasingPastFIN(t *testing.T) {
	p, app, tracked := untoldPair(t)
	served := proxyServed(t, p)
	p.PairedBytesSession(3)
	p.paired.destined(served, "[::1]:9324")

	req := []byte("POST / HTTP/1.1\r\nHost: localhost:9324\r\nContent-Length: 0\r\n\r\n")
	if _, err := app.Write(req); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(tracked, make([]byte, len(req))); err != nil {
		t.Fatal(err)
	}
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	awaitState(t, served.(*net.TCPConn), peerEnded, "the application's FIN")

	runCtx, cancelRun := context.WithCancel(context.Background())
	t.Cleanup(cancelRun)
	h := ossHttp.New(zap.NewNop()).(*ossHttp.HTTP)
	stub := &models.Mock{
		Name: "mock-stuck-after-hold",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Fault: &models.Fault{Kind: models.FaultTimeout, AppEndedFirst: true},
		},
	}
	enacted := make(chan error, 1)
	releaseHandler := make(chan struct{})
	t.Cleanup(func() {
		close(releaseHandler)
		p.paired.remove(served)
	})
	go func() {
		_, err := h.EnactFault(integrations.WithRequestHolder(runCtx, tracked), tracked, stub)
		enacted <- err
		// Simulate a buggy handler that hangs after EnactFault without closing
		// or removing the connection.
		<-releaseHandler
	}()

	awaitIdle(t, tracked, enacted)

	clk, got := drainAt(p)
	// EnactFault must be released by the drain...
	select {
	case err := <-enacted:
		if err != nil {
			t.Fatalf("EnactFault = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		clk.Advance(drainBudget)
		_ = drainAnswers(t, got, "after deadlock")
		t.Fatal("EnactFault was not released by PairedBytesDrain")
	}
	// ...yet the drain must STILL hold and give up after drainBudget because
	// the handler never closed/removed the connection.
	awaitDrainLook(t, clk, got)
	clk.Advance(drainBudget - stall.Tick)
	awaitDrainLook(t, clk, got)
	clk.Advance(stall.Tick)
	if err := drainAnswers(t, got, "once drainBudget passed with handler stuck after EnactFault"); err != nil {
		t.Fatalf("PairedBytesDrain = %v, want nil (stuck close owned)", err)
	}
	owned := stuckLosses(t, p)
	if len(owned) != 1 || owned[0].Session != 3 || owned[0].Loss.Kind != models.CaptureLossAppBytesUntold {
		t.Fatalf("stuckLosses = %+v, want 1 app_bytes_untold in session 3", owned)
	}
}

// An earlier PairedBytesDrain that saw an open connection (no FIN sent yet)
// must not mark that connection as drained: if the connection later
// half-closes on a fault answer, it must still hold past FIN until a
// subsequent drain or the run's end.
func TestAnOpenConnectionIsNotMarkedDrainedByAnEarlierDrain(t *testing.T) {
	p, app, tracked := untoldPair(t)
	served := proxyServed(t, p)

	// Drain while the application still holds the connection open.
	if err := drainAnswers(t, drainReturns(context.Background(), p), "while connection is still open"); err != nil {
		t.Fatalf("early PairedBytesDrain = %v, want nil", err)
	}

	// Now the application sends a request and half-closes.
	req := []byte("GET /slow HTTP/1.1\r\nHost: dep\r\n\r\n")
	if _, err := app.Write(req); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(tracked, make([]byte, len(req))); err != nil {
		t.Fatal(err)
	}
	if err := app.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	awaitState(t, served.(*net.TCPConn), peerEnded, "the application's half-close FIN")

	runCtx, cancelRun := context.WithCancel(context.Background())
	t.Cleanup(cancelRun)
	h := ossHttp.New(zap.NewNop()).(*ossHttp.HTTP)
	stub := &models.Mock{
		Name: "mock-open-then-halfclose",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Fault: &models.Fault{Kind: models.FaultTimeout, AppEndedFirst: true},
		},
	}
	done := make(chan error, 1)
	go func() {
		defer p.paired.remove(served)
		_, err := h.EnactFault(integrations.WithRequestHolder(runCtx, tracked), tracked, stub)
		_ = tracked.Close()
		done <- err
	}()

	awaitIdle(t, tracked, done)
	_ = app.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	n, rerr := app.Read(make([]byte, 16))
	if n != 0 || !errors.Is(rerr, os.ErrDeadlineExceeded) {
		t.Fatalf("half-closed app after earlier drain read %d bytes, %v; want 0 bytes and timeout", n, rerr)
	}

	if err := drainAnswers(t, drainReturns(context.Background(), p), "once a later drain releases the hold"); err != nil {
		t.Fatalf("later PairedBytesDrain = %v, want nil", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("EnactFault = %v, want nil", err)
	}
}
