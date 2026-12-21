package proxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils/bindaddr"
	"go.uber.org/zap"
)

type loopbackV6DestInfo struct {
	agent.DestInfo
	targets   agent.RedirectTargets
	backend   netip.AddrPort
	mu        sync.Mutex
	bound     bool
	setCalled int
	setErr    error
	connsSeen int
}

func (d *loopbackV6DestInfo) RedirectTargets() agent.RedirectTargets {
	return d.targets
}

func (d *loopbackV6DestInfo) SetProxyLoopbackV6(bound bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.setCalled++
	d.bound = bound
	return d.setErr
}

func (d *loopbackV6DestInfo) GetForConn(_ context.Context, _ netip.AddrPort) (*agent.NetworkAddress, error) {
	d.mu.Lock()
	d.connsSeen++
	d.mu.Unlock()
	ip := d.backend.Addr().As16()
	return &agent.NetworkAddress{
		Version: 6,
		IPv6Addr: [4]uint32{
			uint32(ip[0])<<24 | uint32(ip[1])<<16 | uint32(ip[2])<<8 | uint32(ip[3]),
			uint32(ip[4])<<24 | uint32(ip[5])<<16 | uint32(ip[6])<<8 | uint32(ip[7]),
			uint32(ip[8])<<24 | uint32(ip[9])<<16 | uint32(ip[10])<<8 | uint32(ip[11]),
			uint32(ip[12])<<24 | uint32(ip[13])<<16 | uint32(ip[14])<<8 | uint32(ip[15]),
		},
		Port: uint32(d.backend.Port()),
	}, nil
}

func (d *loopbackV6DestInfo) DeleteForConn(_ context.Context, _ netip.AddrPort) error {
	return nil
}

// TestProxyServesNativeIPv6LoopbackAndReportsBoundState proves end-to-end:
//  1. When RedirectTargets includes [127.0.0.1, ::1] (OptionalV6=true) and [::1]
//     binds, Proxy.start invokes SetProxyLoopbackV6(true) BEFORE signalling
//     ready, accepts a tcp6 (IPV6_V6ONLY=1) connection on [::1]:port, resolves
//     the destination through DestInfo, and serves a real round-trip through
//     the proxy.
//  2. When only 127.0.0.1 is bound (IPv6 unavailable), Proxy.start invokes
//     SetProxyLoopbackV6(false) so hooks never publish a dead ::1 target.
//  3. If SetProxyLoopbackV6 returns an error, Proxy.start fails closed, reports
//     the error on readyChan, and closes the listener.
func TestProxyServesNativeIPv6LoopbackAndReportsBoundState(t *testing.T) {
	newTestProxy := func(di *loopbackV6DestInfo) *Proxy {
		cfg := config.New()
		cfg.ProxyPort = 0
		cfg.Agent.Mode = models.MODE_RECORD
		p := New(zap.NewNop(), di, cfg)
		return p
	}

	t.Run("serves tcp6 connection on [::1] and publishes bound=true before ready", func(t *testing.T) {
		probe, err := bindaddr.ListenTCP(context.Background(), bindaddr.Loopback6(), 0)
		if err != nil {
			t.Skipf("IPv6 loopback [::1] unavailable in this environment: %v", err)
		}
		_ = probe.Close()

		// Upstream IPv6 echo backend reached by the proxy.
		upLn, err := bindaddr.ListenTCP(context.Background(), bindaddr.Loopback6(), 0)
		if err != nil {
			t.Fatalf("listen upstream [::1]: %v", err)
		}
		defer func() { _ = upLn.Close() }()
		go func() {
			for {
				c, aerr := upLn.Accept()
				if aerr != nil {
					return
				}
				go func(conn net.Conn) {
					defer func() { _ = conn.Close() }()
					r := bufio.NewReader(conn)
					line, rerr := r.ReadString('\n')
					if rerr != nil {
						return
					}
					_, _ = fmt.Fprintf(conn, "ECHO:%s", line)
				}(c)
			}
		}()

		upAddr := upLn.Addr().(*net.TCPAddr).AddrPort()
		di := &loopbackV6DestInfo{
			targets: agent.RedirectTargets{
				Proxy:      []bindaddr.SpecificAddr{bindaddr.Loopback4(), bindaddr.Loopback6()},
				DNS:        []bindaddr.SpecificAddr{bindaddr.Loopback4(), bindaddr.Loopback6()},
				OptionalV6: true,
			},
			backend: upAddr,
		}

		p := newTestProxy(di)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		ready := make(chan error, 1)
		done := make(chan error, 1)
		go func() {
			done <- p.start(ctx, ready)
		}()

		select {
		case err := <-ready:
			if err != nil {
				t.Fatalf("Proxy.start failed: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Proxy.start ready")
		}

		di.mu.Lock()
		called, bound := di.setCalled, di.bound
		di.mu.Unlock()
		if called != 1 || !bound {
			t.Fatalf("SetProxyLoopbackV6 before ready: called=%d bound=%v, want called=1 bound=true", called, bound)
		}

		proxyPort := p.Listener.Addr().(*net.TCPAddr).Port
		conn, err := net.DialTimeout("tcp6", fmt.Sprintf("[::1]:%d", proxyPort), 3*time.Second)
		if err != nil {
			t.Fatalf("dial tcp6 [::1]:%d failed: %v", proxyPort, err)
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := fmt.Fprintln(conn, "hello-v6-proxy"); err != nil {
			t.Fatalf("write to proxy [::1]: %v", err)
		}
		reply, err := bufio.NewReader(conn).ReadString('\n')
		if err != nil {
			t.Fatalf("read from proxy [::1]: %v", err)
		}
		if strings.TrimSpace(reply) != "ECHO:hello-v6-proxy" {
			t.Fatalf("proxy [::1] reply = %q, want %q", strings.TrimSpace(reply), "ECHO:hello-v6-proxy")
		}

		di.mu.Lock()
		seen := di.connsSeen
		di.mu.Unlock()
		if seen < 1 {
			t.Fatalf("DestInfo.GetForConn calls = %d, want >= 1", seen)
		}

		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Proxy.start shutdown")
		}
	})

	t.Run("reports bound=false when only 127.0.0.1 is bound", func(t *testing.T) {
		di := &loopbackV6DestInfo{
			targets: agent.RedirectTargets{
				Proxy:      []bindaddr.SpecificAddr{bindaddr.Loopback4()},
				DNS:        []bindaddr.SpecificAddr{bindaddr.Loopback4()},
				OptionalV6: true,
			},
		}
		p := newTestProxy(di)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		ready := make(chan error, 1)
		done := make(chan error, 1)
		go func() { done <- p.start(ctx, ready) }()

		select {
		case err := <-ready:
			if err != nil {
				t.Fatalf("Proxy.start failed: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Proxy.start ready")
		}

		di.mu.Lock()
		called, bound := di.setCalled, di.bound
		di.mu.Unlock()
		if called != 1 || bound {
			t.Fatalf("SetProxyLoopbackV6 for IPv4-only listener: called=%d bound=%v, want called=1 bound=false", called, bound)
		}

		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Proxy.start shutdown")
		}
	})

	t.Run("fails closed and closes listener when SetProxyLoopbackV6 errors", func(t *testing.T) {
		wantErr := errors.New("bpf map update failed")
		di := &loopbackV6DestInfo{
			targets: agent.RedirectTargets{
				Proxy:      []bindaddr.SpecificAddr{bindaddr.Loopback4()},
				DNS:        []bindaddr.SpecificAddr{bindaddr.Loopback4()},
				OptionalV6: true,
			},
			setErr: wantErr,
		}
		p := newTestProxy(di)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		ready := make(chan error, 1)
		err := p.start(ctx, ready)
		if !errors.Is(err, wantErr) {
			t.Fatalf("Proxy.start err = %v, want %v", err, wantErr)
		}
		select {
		case rerr := <-ready:
			if !errors.Is(rerr, wantErr) {
				t.Fatalf("readyChan err = %v, want %v", rerr, wantErr)
			}
		default:
			t.Fatal("expected readyChan to receive SetProxyLoopbackV6 error")
		}
		if p.Listener == nil {
			t.Fatal("expected p.Listener to have been bound before closing")
		}
		if _, aerr := p.Listener.Accept(); !errors.Is(aerr, net.ErrClosed) {
			t.Fatalf("p.Listener.Accept() after fail-closed = %v, want net.ErrClosed", aerr)
		}
	})
}
