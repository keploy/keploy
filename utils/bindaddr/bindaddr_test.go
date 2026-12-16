package bindaddr

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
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
