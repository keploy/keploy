package relay

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/directive"
	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/models"
)

// A client-side TLS upgrade whose handshake failed is handed, with the
// upgrader's own error, to OnClientHandshakeFailed -- the proxy charges it
// as any client-side handshake -- and is no STARTTLS loss; a destination-side
// failure, an upgrade keploy could not make, still is. Without the hook, a
// client-side failure is one too, as before.
func TestAFailedClientSideUpgradeGoesToTheClientHandshakeHook(t *testing.T) {
	for _, tc := range []struct {
		name         string
		failSide     string
		hook         bool
		wantHook     bool
		wantStartTLS int
	}{
		{"the client's side, with the hook", "client", true, true, 0},
		{"the destination's side, with the hook", "dest", true, false, 1},
		{"the client's side, without the hook", "client", false, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var order []string
			fn, _ := recordingUpgrader(&mu, &order, tc.failSide)
			var starttls int
			var got error
			cfg := Config{TLSUpgradeFn: fn, OnCaptureLoss: func(k models.CaptureLossKind, _ string, _ ...models.LossHost) {
				mu.Lock()
				defer mu.Unlock()
				if k == models.CaptureLossSTARTTLS {
					starttls++
				}
			}}
			if tc.hook {
				cfg.OnClientHandshakeFailed = func(_ context.Context, err error) {
					mu.Lock()
					defer mu.Unlock()
					got = err
				}
			}
			h := newHarness(t, cfg)
			h.r.Directives() <- directive.UpgradeTLS(&tls.Config{}, &tls.Config{}, "upgrade")
			if ack := awaitAck(t, h); ack.OK {
				t.Fatal("the upgrade succeeded")
			}
			mu.Lock()
			defer mu.Unlock()
			if (got != nil) != tc.wantHook || (got != nil && got.Error() != "client upgrade failed (simulated)") {
				t.Fatalf("hook got %v, want called %v with the upgrader's error", got, tc.wantHook)
			}
			if starttls != tc.wantStartTLS {
				t.Fatalf("%d starttls_failed, want %d", starttls, tc.wantStartTLS)
			}
		})
	}
}

// The failed ack still says the client's side failed, and wraps its error.
func TestAClientHandshakeErrorReadsAsBefore(t *testing.T) {
	inner := errors.New("tls: bad certificate")
	err := error(&clientHandshakeError{err: inner})
	if err.Error() != "client TLS upgrade: tls: bad certificate" || !errors.Is(err, inner) {
		t.Fatalf("%v: want the old text, wrapping the handshake's error", err)
	}
}

// With a nil TLSUpgradeFn, a KindUpgradeTLS directive carrying a preamble
// refuses immediately by default (never blocking on a silent destination);
// only with ProbePreambleWithoutTLSUpgrade enabled (no-CA record mode) does it
// read the preamble so a server declining TLS continues in cleartext while a
// server accepting TLS is refused with ErrNoTLSUpgrader.
func TestNilTLSUpgradeFnRefusesBeforePreambleByDefaultAndProbesWhenOptedIn(t *testing.T) {
	pgDirective := func() directive.Directive {
		d := directive.UpgradeTLS(&tls.Config{}, &tls.Config{}, "postgres sslrequest")
		d.TLS.PreambleReadFromDest = 1
		d.TLS.PreambleForwardToSrc = true
		d.TLS.ProceedOnPreamble = []byte{'S'}
		return d
	}

	t.Run("default_refuses_immediately_without_reading_preamble", func(t *testing.T) {
		var starttls atomic.Int32
		h := newHarness(t, Config{
			TLSUpgradeFn: nil,
			OnCaptureLoss: func(k models.CaptureLossKind, _ string, _ ...models.LossHost) {
				if k == models.CaptureLossSTARTTLS {
					starttls.Add(1)
				}
			},
		})
		h.r.Directives() <- pgDirective()
		ack := awaitAck(t, h)
		if ack.OK || !errors.Is(ack.Err, ErrNoTLSUpgrader) {
			t.Fatalf("ack=%+v; want OK=false Err=ErrNoTLSUpgrader", ack)
		}
		// Charged once the client's bytes go through raw after the request.
		if got := starttls.Load(); got != 0 {
			t.Fatalf("starttls_failed=%d before any byte went through raw; want 0", got)
		}
		h.writeClient([]byte{0x16})
		h.readDest(1)
		if got := starttls.Load(); got != 1 {
			t.Fatalf("starttls_failed=%d; want 1", got)
		}
	})

	runPreamble := func(t *testing.T, answer byte, fn TLSUpgradeFn) (directive.Ack, byte, *atomic.Int32, *relayHarness) {
		t.Helper()
		starttls := new(atomic.Int32)
		h := newHarness(t, Config{
			TLSUpgradeFn:                   fn,
			ProbePreambleWithoutTLSUpgrade: true,
			OnCaptureLoss: func(k models.CaptureLossKind, _ string, _ ...models.LossHost) {
				if k == models.CaptureLossSTARTTLS {
					starttls.Add(1)
				}
			},
		})
		clientGot := make(chan byte, 1)
		go func() {
			buf := make([]byte, 1)
			if n, _ := h.clientApp.Read(buf); n == 1 {
				clientGot <- buf[0]
			}
			close(clientGot)
		}()
		h.r.Directives() <- pgDirective()
		awaitState(t, "D2C forwarder parked", func() bool {
			return forwarderParked(h.r, fakeconn.FromDest)
		})
		writeDone := make(chan error, 1)
		go func() {
			_, err := h.destSvc.Write([]byte{answer})
			writeDone <- err
		}()
		ack := awaitAck(t, h)
		if err := <-writeDone; err != nil {
			t.Fatalf("destSvc.Write(%q): %v", answer, err)
		}
		gotByte, ok := <-clientGot
		if !ok {
			t.Fatalf("clientApp did not receive forwarded preamble byte %q", answer)
		}
		return ack, gotByte, starttls, h
	}

	t.Run("opted_in_server_declines_tls_cleartext_continues", func(t *testing.T) {
		ack, gotByte, starttls, _ := runPreamble(t, 'N', nil)
		losses := starttls.Load()
		if !ack.OK || ack.TLSUpgraded || string(ack.PreamblePayload) != "N" {
			t.Fatalf("ack=%+v; want OK=true TLSUpgraded=false PreamblePayload=N", ack)
		}
		if gotByte != 'N' {
			t.Fatalf("clientApp got %q; want 'N'", gotByte)
		}
		if losses != 0 {
			t.Fatalf("starttls_failed=%d; want 0 when server declines TLS", losses)
		}
	})

	t.Run("opted_in_server_accepts_tls_refuses_with_no_upgrader", func(t *testing.T) {
		ack, gotByte, starttls, h := runPreamble(t, 'S', nil)
		if ack.OK || !errors.Is(ack.Err, ErrNoTLSUpgrader) || string(ack.PreamblePayload) != "S" {
			t.Fatalf("ack=%+v; want OK=false Err=ErrNoTLSUpgrader PreamblePayload=S", ack)
		}
		if gotByte != 'S' {
			t.Fatalf("clientApp got %q; want 'S'", gotByte)
		}
		// The client's ClientHello goes through raw: that is the loss.
		if losses := starttls.Load(); losses != 0 {
			t.Fatalf("starttls_failed=%d before the client sent anything after 'S'; want 0", losses)
		}
		h.writeClient([]byte{0x16, 0x03, 0x01})
		h.readDest(3)
		if losses := starttls.Load(); losses != 1 {
			t.Fatalf("starttls_failed=%d; want 1 when server accepts TLS with nil upgrader", losses)
		}
	})

	t.Run("with_upgrader_present_flag_is_noop", func(t *testing.T) {
		var mu sync.Mutex
		var order []string
		fn, _ := recordingUpgrader(&mu, &order, "")
		ack, gotByte, starttls, _ := runPreamble(t, 'S', fn)
		losses := starttls.Load()
		if !ack.OK || !ack.TLSUpgraded || string(ack.PreamblePayload) != "S" {
			t.Fatalf("ack=%+v; want OK=true TLSUpgraded=true PreamblePayload=S", ack)
		}
		if gotByte != 'S' {
			t.Fatalf("clientApp got %q; want 'S'", gotByte)
		}
		if losses != 0 {
			t.Fatalf("starttls_failed=%d; want 0 when upgrader succeeds", losses)
		}
	})
}

// A TLS upgrade the parser asked for that the relay could not make (no
// upgrader: no-CA record mode) is charged as a STARTTLS loss exactly when the
// client's bytes go through raw past the request the parser had read, whether
// the relay refused it while it ran (on time) or never handled it because the
// connection ended first (late, SettleUnhandledDirectives). A connection that
// ended at its request (a probe) lost nothing and is not charged either way;
// neither is anything once the recording's context is done, nor any other
// kind, and raw bytes are charged once however many chunks carry them and
// however many upgrades, on time or late, were asked for before them, through
// what the client had sent as the charge was claimed (claimUpgradeLoss). The
// forwarder's own check of a done context is not covered: cancelling the
// harness's context ends Run.
func TestAnUpgradeNotMadeIsChargedOnlyForRawBytesAfterIt(t *testing.T) {
	t.Parallel()
	sslRequest := []byte{0x00, 0x00, 0x00, 0x08, 0x04, 0xd2, 0x16, 0x2f}
	clientHello := []byte{0x16, 0x03, 0x01, 0x00, 0x00}
	for _, tc := range []struct {
		name string
		// onTime upgrades the relay refuses while it runs: the first before
		// the client's bytes after its request, a second after them.
		onTime int
		// readOn: the parser reads that many of the raw bytes after the
		// first refusal and asks again; with more, the client then sends
		// one more byte.
		readOn      int
		more        bool
		late        bool   // upgrades left for after Run returned
		upgrader    bool   // the relay has a TLSUpgradeFn (never called here)
		afterReq    []byte // the client's bytes after its request
		ctxDone     bool   // the context Settle is given
		wantLoss    int
		wantSettled int
	}{
		{name: "on time, raw bytes after the request", onTime: 1, afterReq: clientHello, wantLoss: 1},
		{name: "on time, a probe that ends at its request", onTime: 1},
		{name: "on time twice, raw bytes between them", onTime: 2, afterReq: clientHello, wantLoss: 1},
		{name: "on time, read on, asked again, new raw bytes", onTime: 1, readOn: len(clientHello), more: true, afterReq: clientHello, wantLoss: 2},
		// Charged through what the client had sent as the charge was claimed
		// (its first byte): the rest went past the parser's new read unclaimed.
		{name: "on time, read partly on, asked again", onTime: 1, readOn: 1, afterReq: clientHello, wantLoss: 2},
		{name: "on time, then late, raw bytes after the request", onTime: 1, late: true, afterReq: clientHello, wantLoss: 1},
		{name: "late, raw bytes after the request", late: true, afterReq: clientHello, wantLoss: 1, wantSettled: 1},
		{name: "late with an upgrader, raw bytes after the request", late: true, upgrader: true, afterReq: clientHello, wantLoss: 1, wantSettled: 1},
		{name: "late, a probe that ends at its request", late: true},
		{name: "late, raw bytes after the request, as the recording stops", late: true, afterReq: clientHello, ctxDone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var starttls atomic.Int32
			cfg := Config{OnCaptureLoss: func(k models.CaptureLossKind, _ string, _ ...models.LossHost) {
				if k == models.CaptureLossSTARTTLS {
					starttls.Add(1)
				}
			}}
			if tc.upgrader {
				cfg.TLSUpgradeFn = func(context.Context, net.Conn, bool, *tls.Config) (net.Conn, error) {
					t.Error("the upgrader was called for an upgrade the relay never handled")
					return nil, errors.New("not called")
				}
			}
			h := newHarness(t, cfg)
			refuse := func(reason string) {
				t.Helper()
				h.r.Directives() <- directive.UpgradeTLS(&tls.Config{}, &tls.Config{}, reason)
				if ack := awaitAck(t, h); ack.OK || !errors.Is(ack.Err, ErrNoTLSUpgrader) {
					t.Fatalf("ack=%+v; want OK=false Err=ErrNoTLSUpgrader", ack)
				}
			}
			h.writeClient(sslRequest)
			h.readDest(len(sslRequest))
			// The parser reads the request, and no further.
			got := make([]byte, len(sslRequest))
			if _, err := io.ReadFull(h.r.ClientStream(), got); err != nil {
				t.Fatalf("reading the request from the client stream: %v", err)
			}
			if tc.onTime > 0 {
				refuse("on-time upgrade")
				if n := starttls.Load(); n != 0 {
					t.Fatalf("%d STARTTLS losses at the refusal, before any raw byte; want 0", n)
				}
			}
			if len(tc.afterReq) > 0 {
				// In two writes: a loss is charged once, not per chunk.
				h.writeClient(tc.afterReq[:1])
				h.readDest(1)
				h.writeClient(tc.afterReq[1:])
				h.readDest(len(tc.afterReq) - 1)
			}
			if tc.onTime > 1 {
				refuse("on-time upgrade, again")
			}
			if tc.readOn > 0 {
				rest := make([]byte, tc.readOn)
				if _, err := io.ReadFull(h.r.ClientStream(), rest); err != nil {
					t.Fatalf("reading on in the client stream: %v", err)
				}
				refuse("on-time upgrade, after reading on")
				if tc.more {
					h.writeClient([]byte{0x17})
					h.readDest(1)
				}
			}
			// Both peers end the connection; Run returns with its context alive.
			_ = h.clientApp.Close()
			_ = h.destSvc.Close()
			select {
			case <-h.runDone:
			case <-time.After(5 * time.Second):
				t.Fatal("Run did not return once both peers had closed")
			}

			ctx := context.Background()
			if tc.ctxDone {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			if tc.late {
				h.r.Directives() <- directive.AbortMock("late abort")
				h.r.Directives() <- directive.UpgradeTLS(&tls.Config{}, &tls.Config{}, "late upgrade")
				h.r.Directives() <- directive.Pause(fakeconn.FromClient, "late pause")
				h.r.Directives() <- directive.UpgradeTLS(&tls.Config{}, &tls.Config{}, "late upgrade 2")
			}
			if n := h.r.SettleUnhandledDirectives(ctx); n != tc.wantSettled {
				t.Fatalf("settle charged %d upgrades, want %d", n, tc.wantSettled)
			}
			if got := int(starttls.Load()); got != tc.wantLoss {
				t.Fatalf("%d STARTTLS losses, want %d", got, tc.wantLoss)
			}
			if n := len(h.r.directives); n != 0 {
				t.Fatalf("%d directives left queued after the settle, want 0", n)
			}
		})
	}
}

// A directive channel the parser closed ends the settle: it does not spin on
// the closed channel's zero values.
func TestSettleUnhandledDirectivesEndsAtAClosedChannel(t *testing.T) {
	t.Parallel()
	h := newHarness(t, Config{})
	_ = h.clientApp.Close()
	_ = h.destSvc.Close()
	select {
	case <-h.runDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return once both peers had closed")
	}
	close(h.r.directives)
	settled := make(chan int, 1)
	go func() { settled <- h.r.SettleUnhandledDirectives(context.Background()) }()
	select {
	case n := <-settled:
		if n != 0 {
			t.Fatalf("settled %d upgrades from a closed channel, want 0", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SettleUnhandledDirectives did not return once the directive channel was closed")
	}
}
