package bindaddr

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func TestSpecificRejectsWildcards(t *testing.T) {
	bad := []string{"", "0.0.0.0", "::", "[::]", "::ffff:0.0.0.0", "not-an-ip"}
	for _, s := range bad {
		if got, err := ParseSpecific(s); err == nil {
			t.Fatalf("ParseSpecific(%q) = %v, want error", s, got)
		}
	}
	for _, ip := range []netip.Addr{
		{},
		netip.IPv4Unspecified(),
		netip.IPv6Unspecified(),
		netip.AddrFrom16([16]byte{10: 0xff, 11: 0xff}),
	} {
		if got, err := Specific(ip); !errors.Is(err, ErrUnspecifiedAddr) {
			t.Fatalf("Specific(%v) = (%v, %v), want ErrUnspecifiedAddr", ip, got, err)
		}
	}

	ok := []struct {
		in   string
		want string
		is6  bool
	}{
		{"127.0.0.1", "127.0.0.1", false},
		{"localhost", "127.0.0.1", false},
		{"::1", "::1", true},
		{"[::1]", "::1", true},
		{"::ffff:127.0.0.1", "127.0.0.1", false},
		{"172.17.0.2", "172.17.0.2", false},
	}
	for _, tc := range ok {
		got, err := ParseSpecific(tc.in)
		if err != nil {
			t.Fatalf("ParseSpecific(%q) unexpected error: %v", tc.in, err)
		}
		if got.String() != tc.want || got.Is6() != tc.is6 {
			t.Fatalf("ParseSpecific(%q) = (%s, is6=%v), want (%s, is6=%v)", tc.in, got.String(), got.Is6(), tc.want, tc.is6)
		}
	}
}

func TestListenPanicsUnderGoTestOnZeroSpecificAddr(t *testing.T) {
	t.Run("ListenTCP panics on invalid/unspecified", func(t *testing.T) {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("ListenTCP with zero SpecificAddr did not panic under go test")
			}
		}()
		_, _ = ListenTCP(context.Background(), SpecificAddr{}, 0)
	})
	t.Run("ListenPacket panics on invalid/unspecified", func(t *testing.T) {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("ListenPacket with zero SpecificAddr did not panic under go test")
			}
		}()
		_, _ = ListenPacket(context.Background(), SpecificAddr{addr: netip.IPv4Unspecified()}, 0)
	})
}

func TestListenTCPAndMultiListener(t *testing.T) {
	ctx := context.Background()
	ln4, err := ListenTCP(ctx, Loopback4(), 0)
	if err != nil {
		t.Fatalf("ListenTCP(127.0.0.1:0): %v", err)
	}
	port := uint16(ln4.Addr().(*net.TCPAddr).Port)
	listeners := []net.Listener{ln4}
	if ln6, err := ListenTCP(ctx, Loopback6(), port); err == nil {
		listeners = append(listeners, ln6)
	}
	ml, err := NewMultiListener(listeners...)
	if err != nil {
		for _, l := range listeners {
			_ = l.Close()
		}
		t.Fatalf("NewMultiListener: %v", err)
	}
	defer func() { _ = ml.Close() }()

	if ml.Addr().String() != ln4.Addr().String() {
		t.Fatalf("MultiListener.Addr() = %s, want primary IPv4 %s", ml.Addr(), ln4.Addr())
	}
	if len(ml.Listeners()) != len(listeners) {
		t.Fatalf("Listeners() len = %d, want %d", len(ml.Listeners()), len(listeners))
	}

	// Connect over IPv4 and verify Accept receives it.
	errCh := make(chan error, 1)
	go func() {
		c, err := ml.Accept()
		if err != nil {
			errCh <- err
			return
		}
		_ = c.Close()
		errCh <- nil
	}()
	c, err := net.Dial("tcp4", ln4.Addr().String())
	if err != nil {
		t.Fatalf("dial %s: %v", ln4.Addr(), err)
	}
	_ = c.Close()
	if err := <-errCh; err != nil {
		t.Fatalf("MultiListener.Accept: %v", err)
	}
}

func TestListenAppTCPAcceptsLoopbackAndWildcard(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		kind AppBindKind
		addr netip.Addr
	}{
		{"v4_loopback", AppBindV4, netip.AddrFrom4([4]byte{127, 0, 0, 1})},
		{"v4_any", AppBindV4, netip.IPv4Unspecified()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, err := NewAppAddr(tc.kind, tc.addr)
			if err != nil {
				t.Fatal(err)
			}
			ln, err := ListenAppTCP(ctx, app, 0)
			if err != nil {
				t.Fatalf("ListenAppTCP(%s): %v", app, err)
			}
			_ = ln.Close()
		})
	}
}

func TestMultiListenerClearDeadlineDiscardsStaleTimeouts(t *testing.T) {
	ctx := context.Background()
	ln1, err := ListenTCP(ctx, Loopback4(), 0)
	if err != nil {
		t.Fatal(err)
	}
	ln2, err := ListenTCP(ctx, Loopback4(), 0)
	if err != nil {
		_ = ln1.Close()
		t.Fatal(err)
	}
	ml, err := NewMultiListener(ln1, ln2)
	if err != nil {
		_ = ln1.Close()
		_ = ln2.Close()
		t.Fatal(err)
	}
	defer func() { _ = ml.Close() }()

	// Repeat across multiple expire->clear->accept cycles so any ordering race
	// between applying the cleared deadline to underlying listeners and
	// advancing the deadline epoch fails deterministically under -race.
	for iter := 0; iter < 25; iter++ {
		if err := ml.SetDeadline(time.Now().Add(-time.Second)); err != nil {
			t.Fatalf("iter %d SetDeadline(past): %v", iter, err)
		}
		if _, err := ml.Accept(); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("iter %d first Accept under past deadline = %v, want os.ErrDeadlineExceeded", iter, err)
		}
		// Give the second worker time to reach its parked timeout send.
		time.Sleep(5 * time.Millisecond)

		// Clear deadlines; the parked stale timeout from worker #2 must be
		// discarded rather than delivered to the next Accept().
		if err := ml.SetDeadline(time.Time{}); err != nil {
			t.Fatalf("iter %d SetDeadline(zero): %v", iter, err)
		}
		accepted := make(chan error, 1)
		go func() {
			c, err := ml.Accept()
			if err != nil {
				accepted <- err
				return
			}
			_ = c.Close()
			accepted <- nil
		}()
		target := ln2.Addr().String()
		if iter%2 == 1 {
			target = ln1.Addr().String()
		}
		c, err := net.DialTimeout("tcp4", target, 2*time.Second)
		if err != nil {
			t.Fatalf("iter %d dial %s: %v", iter, target, err)
		}
		_ = c.Close()
		select {
		case err := <-accepted:
			if err != nil {
				t.Fatalf("iter %d Accept after clearing deadline returned stale error: %v", iter, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("iter %d timed out waiting for Accept after clearing deadline", iter)
		}
	}
}

type timeoutStubListener struct {
	calls  atomic.Int32
	closed atomic.Bool
	addr   net.Addr
}

func (s *timeoutStubListener) Accept() (net.Conn, error) {
	if s.closed.Load() {
		return nil, net.ErrClosed
	}
	s.calls.Add(1)
	return nil, os.ErrDeadlineExceeded
}

func (s *timeoutStubListener) Close() error {
	s.closed.Store(true)
	return nil
}

func (s *timeoutStubListener) Addr() net.Addr { return s.addr }

func TestMultiListenerUnbufferedDoesNotSpinOnPastDeadline(t *testing.T) {
	addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}
	l1 := &timeoutStubListener{addr: addr}
	l2 := &timeoutStubListener{addr: addr}
	ml, err := NewMultiListener(l1, l2)
	if err != nil {
		t.Fatal(err)
	}
	// With no caller blocked in Accept(), unbuffered acceptCh must park each
	// worker after its first Accept() error rather than spinning ahead into a
	// buffered channel.
	time.Sleep(30 * time.Millisecond)
	c1, c2 := l1.calls.Load(), l2.calls.Load()
	_ = ml.Close()
	if c1 > 1 || c2 > 1 {
		t.Fatalf("workers spun past 1 Accept() call with no caller waiting: l1=%d l2=%d", c1, c2)
	}
}

func TestHostNetworkAndPodIPEnvHelpers(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     string
		wantSet bool
	}{
		{"env_1", "1", true},
		{"env_true", "true", true},
		{"env_TRUE", "TRUE", true},
		{"env_0", "0", false},
		{"env_false", "false", false},
		{"env_unset", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KEPLOY_HOST_NETWORK", tc.env)
			t.Setenv("KEPLOY_POD_IP", " 10.244.2.5 ")
			if got := HostNetworkEnabled(); got != tc.wantSet {
				t.Fatalf("HostNetworkEnabled() with %q = %v, want %v", tc.env, got, tc.wantSet)
			}
			if got := PodIPFromEnv(); got != "10.244.2.5" {
				t.Fatalf("PodIPFromEnv() = %q, want 10.244.2.5", got)
			}
		})
	}
}
