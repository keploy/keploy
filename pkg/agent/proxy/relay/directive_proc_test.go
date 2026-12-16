package relay

import (
	"context"
	"crypto/tls"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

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
		if got := starttls.Load(); got != 1 {
			t.Fatalf("starttls_failed=%d; want 1", got)
		}
	})

	runPreamble := func(t *testing.T, answer byte, fn TLSUpgradeFn) (directive.Ack, byte, int32) {
		t.Helper()
		var starttls atomic.Int32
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
		return ack, gotByte, starttls.Load()
	}

	t.Run("opted_in_server_declines_tls_cleartext_continues", func(t *testing.T) {
		ack, gotByte, losses := runPreamble(t, 'N', nil)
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
		ack, gotByte, losses := runPreamble(t, 'S', nil)
		if ack.OK || !errors.Is(ack.Err, ErrNoTLSUpgrader) || string(ack.PreamblePayload) != "S" {
			t.Fatalf("ack=%+v; want OK=false Err=ErrNoTLSUpgrader PreamblePayload=S", ack)
		}
		if gotByte != 'S' {
			t.Fatalf("clientApp got %q; want 'S'", gotByte)
		}
		if losses != 1 {
			t.Fatalf("starttls_failed=%d; want 1 when server accepts TLS with nil upgrader", losses)
		}
	})

	t.Run("with_upgrader_present_flag_is_noop", func(t *testing.T) {
		var mu sync.Mutex
		var order []string
		fn, _ := recordingUpgrader(&mu, &order, "")
		ack, gotByte, losses := runPreamble(t, 'S', fn)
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
