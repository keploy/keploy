package util

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/connseq"
)

// selfSigned is a throwaway server certificate for 127.0.0.1.
func selfSigned(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// countingListener counts the connections a destination receives.
func countingListener(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	var n atomic.Int32
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			n.Add(1)
			t.Cleanup(func() { _ = c.Close() })
		}
	}()
	return l.Addr().String(), &n
}

func waitCount(t *testing.T, n *atomic.Int32, want int32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for n.Load() != want && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := n.Load(); got != want {
		t.Fatalf("destination saw %d connections, want %d", got, want)
	}
}

// TestDialRawUsesThePredialedConnectionOnce: the connection opened while the
// handshake was held is the connection's first dial of that address — the
// destination sees one connection, as it would without keploy — and a later
// dial (a redial after an abandoned attempt) opens a new one.
func TestDialRawUsesThePredialedConnectionOnce(t *testing.T) {
	addr, n := countingListener(t)
	pre, err := DialUpstream(context.Background(), nil, "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	p := NewPredialed(addr, pre)
	ctx := context.Background()

	c1, err := DialDestination(ctx, nil, "tcp", DialTarget{Addr: addr, Predialed: p})
	if err != nil {
		t.Fatal(err)
	}
	if c1 != pre {
		t.Fatal("the first dial opened a new connection instead of using the pre-dialled one")
	}
	waitCount(t, n, 1)

	c2, err := DialRaw(ctx, nil, "tcp", addr, p)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if c2 == pre {
		t.Fatal("the pre-dialled connection was handed out twice")
	}
	waitCount(t, n, 2)

	p.CloseIfUnused() // taken: must not close the connection the dial owns
	if _, err := c1.Write([]byte("x")); err != nil {
		t.Fatalf("CloseIfUnused closed a connection a dial had taken: %v", err)
	}
}

// TestDialRawLeavesOtherAddressesAlone: a dial of some other address (a
// CONNECT tunnel's target, a redirect) is not given the pre-dialled
// connection, which then stays the first dial of its own address's.
func TestDialRawLeavesOtherAddressesAlone(t *testing.T) {
	addr, _ := countingListener(t)
	other, n := countingListener(t)
	pre, err := DialUpstream(context.Background(), nil, "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	p := NewPredialed(addr, pre)
	ctx := context.Background()

	c, err := DialRaw(ctx, nil, "tcp", other, p)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c == pre {
		t.Fatal("a dial of another address got the pre-dialled connection")
	}
	waitCount(t, n, 1)
	if p.take("udp", addr) != nil {
		t.Fatal("a UDP dial was given the TCP connection")
	}
	if got, _ := DialRaw(ctx, nil, "tcp", addr, p); got != pre {
		t.Fatal("the pre-dialled connection was not kept for its own address")
	}
}

// TestCloseIfUnusedClosesAnUntakenConnection: a connection whose path never
// dialled (or that ended first) must not leave its upstream open.
func TestCloseIfUnusedClosesAnUntakenConnection(t *testing.T) {
	addr, _ := countingListener(t)
	pre, err := DialUpstream(context.Background(), nil, "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	p := NewPredialed(addr, pre)
	p.CloseIfUnused()
	if _, err := pre.Write([]byte("x")); err == nil {
		t.Fatal("the untaken connection is still open")
	}
	if got := p.take("tcp", addr); got != nil {
		t.Fatal("a closed pre-dialled connection was handed to a dial")
	}
	var nilP *Predialed
	nilP.CloseIfUnused() // no pre-dial: nothing to do, no panic
	if none := (*Predialed)(nil); none.take("tcp", addr) != nil {
		t.Fatal("a nil pre-dial produced a connection")
	}
}

// TestDialTLSHandshakesOverThePredialedConnection: a TLS destination's
// handshake runs on the pre-dialled connection, with the ServerName
// tls.Dialer would have inferred.
func TestDialTLSHandshakesOverThePredialedConnection(t *testing.T) {
	cert := selfSigned(t)
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var accepted atomic.Int32
	sni := make(chan string, 4)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			tc := c.(*tls.Conn)
			if err := tc.Handshake(); err == nil {
				sni <- tc.ConnectionState().ServerName
			}
			_ = c.Close()
		}
	}()
	addr := l.Addr().String()
	pre, err := DialUpstream(context.Background(), nil, "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := DialTLS(context.Background(), nil, "tcp", addr, &tls.Config{InsecureSkipVerify: true}, NewPredialed(addr, pre)) //nolint:gosec // test server
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if conn.NetConn() != pre {
		t.Fatal("the TLS handshake ran on a new connection")
	}
	if got := <-sni; got != "" {
		// An IP-literal address: crypto/tls sends no SNI for an IP, exactly as
		// tls.Dialer would not.
		t.Fatalf("SNI %q for an IP-literal address", got)
	}
	if accepted.Load() != 1 {
		t.Fatalf("destination saw %d connections, want 1", accepted.Load())
	}
}

// TestAliasLetsTheServerNameTakeTheConnection: the TLS path dials the server
// name the application sent; the connection opened to the address the
// application connected to must serve that dial, with that name as SNI,
// rather than a second connection the name resolves to.
func TestAliasLetsTheServerNameTakeTheConnection(t *testing.T) {
	cert := selfSigned(t)
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var accepted atomic.Int32
	sni := make(chan string, 4)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			tc := c.(*tls.Conn)
			if err := tc.Handshake(); err == nil {
				sni <- tc.ConnectionState().ServerName
			}
			_ = c.Close()
		}
	}()
	ipAddr := l.Addr().String()
	_, port, _ := net.SplitHostPort(ipAddr)
	byName := net.JoinHostPort("localhost", port)

	pre, err := DialUpstream(context.Background(), nil, "tcp", ipAddr)
	if err != nil {
		t.Fatal(err)
	}
	p := NewPredialed(ipAddr, pre)
	p.Alias(byName)
	conn, err := DialTLS(context.Background(), nil, "tcp", byName, &tls.Config{InsecureSkipVerify: true}, p) //nolint:gosec // test server
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if conn.NetConn() != pre {
		t.Fatal("the dial by name opened a new connection")
	}
	if got := <-sni; got != "localhost" {
		t.Fatalf("SNI %q, want localhost", got)
	}
	if n := accepted.Load(); n != 1 {
		t.Fatalf("destination saw %d connections, want 1", n)
	}
	var nilP *Predialed
	nilP.Alias(byName) // no pre-dial: nothing to alias, no panic
}

// TestDialTLSInfersServerNameAsTLSDialerDoes: with no ServerName the host
// part of the address is used, as written.
func TestDialTLSInfersServerNameAsTLSDialerDoes(t *testing.T) {
	for addr, want := range map[string]string{
		"db.example.com:5432": "db.example.com",
		"[::1]:443":           "[::1]",
		"localhost":           "localhost",
	} {
		got := make(chan string, 1)
		client, server := net.Pipe()
		go func() {
			srv := tls.Server(server, &tls.Config{GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
				got <- h.ServerName
				return nil, net.ErrClosed
			}})
			_ = srv.Handshake()
			_ = server.Close()
		}()
		_, _ = DialTLS(context.Background(), nil, "tcp", addr, &tls.Config{}, NewPredialed(addr, connseq.NewUpstream(client)))
		sn := <-got
		// crypto/tls drops an IP literal from the SNI it sends.
		if want == "[::1]" {
			want = ""
		}
		if sn != want {
			t.Errorf("addr %s: SNI %q, want %q", addr, sn, want)
		}
	}
}

// TestDialTLSHandshakeIsBoundByTheDialersTimeout: a destination that accepts
// and then never answers the handshake cannot hold the dial past the
// dialer's timeout, as with tls.Dialer.
func TestDialTLSHandshakeIsBoundByTheDialersTimeout(t *testing.T) {
	addr, _ := countingListener(t) // accepts, never speaks TLS
	start := time.Now()
	_, err := DialTLS(context.Background(), &net.Dialer{Timeout: 300 * time.Millisecond}, "tcp", addr, &tls.Config{InsecureSkipVerify: true}, nil) //nolint:gosec // test server
	if err == nil {
		t.Fatal("handshake with a silent destination succeeded")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("handshake ran %v past a 300ms dialer timeout", took)
	}
}

// TestDialTLSRedialsWhenTheIdlePredialWasJustClosed: a destination that
// closes the pre-dialled connection as the handshake begins (it sat idle
// since the application's connect) costs a fresh dial, not the request.
func TestDialTLSRedialsWhenTheIdlePredialWasJustClosed(t *testing.T) {
	cert := selfSigned(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var accepted atomic.Int32
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			if accepted.Add(1) == 1 {
				// Read the ClientHello, then close: the idle timeout firing
				// just as the handshake starts.
				_, _ = c.Read(make([]byte, 512))
				_ = c.Close()
				continue
			}
			go func() {
				tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{cert}})
				_ = tc.Handshake()
				time.Sleep(time.Second)
				_ = tc.Close()
			}()
		}
	}()
	addr := l.Addr().String()
	pre, err := DialUpstream(context.Background(), nil, "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := DialTLS(context.Background(), nil, "tcp", addr, &tls.Config{InsecureSkipVerify: true}, NewPredialed(addr, pre)) //nolint:gosec // test server
	if err != nil {
		t.Fatalf("DialTLS: %v; it must redial when the pre-dialled connection was closed under it", err)
	}
	defer conn.Close()
	if conn.NetConn() == pre {
		t.Fatal("the handshake ran on the closed connection")
	}
	// The redial is a dial of the destination like any other: the relay
	// refuses a destination with no Upstream (relay.New), so the
	// application's connection would die instead of being relayed.
	if connseq.Of(conn) == nil {
		t.Fatal("the redialled connection has no connseq.Upstream under its TLS")
	}
	waitCount(t, &accepted, 2)
}

func TestAdoptPendingReusesAliasedConnAndPropagatesError(t *testing.T) {
	t.Run("reuses_via_alias", func(t *testing.T) {
		addr, accepts := countingListener(t)
		done := make(chan struct{})
		release := make(chan struct{})
		var got net.Conn
		var dialErr error
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			defer close(done)
			select {
			case <-release:
			case <-ctx.Done():
				dialErr = ctx.Err()
				return
			}
			got, dialErr = DialUpstream(ctx, nil, "tcp", addr)
		}()

		pre := AdoptPending(addr, done, func() (net.Conn, error) { return got, dialErr }, cancel)
		pre.Alias("api.example.test:443")

		takenCh := make(chan net.Conn, 1)
		errCh := make(chan error, 1)
		go func() {
			c, err := DialRaw(context.Background(), nil, "tcp", "api.example.test:443", pre)
			takenCh <- c
			errCh <- err
		}()
		close(release)
		c := <-takenCh
		if err := <-errCh; err != nil {
			t.Fatalf("DialRaw: %v", err)
		}
		if c != got {
			t.Fatalf("DialRaw returned %v, want adopted conn %v", c, got)
		}
		_ = c.Close()
		waitCount(t, accepts, 1)
	})

	t.Run("propagates_dial_error_without_redial", func(t *testing.T) {
		addr, accepts := countingListener(t)
		done := make(chan struct{})
		wantErr := net.ErrClosed
		close(done)
		pre := AdoptPending(addr, done, func() (net.Conn, error) { return nil, wantErr }, func() {})
		c, err := DialRaw(context.Background(), nil, "tcp", addr, pre)
		if err != wantErr || c != nil {
			t.Fatalf("DialRaw = (%v, %v), want (nil, %v)", c, err, wantErr)
		}
		if accepts.Load() != 0 {
			t.Fatalf("destination saw %d accepts after pending dial error, want 0", accepts.Load())
		}
	})

	t.Run("caller_cancel_and_close_if_unused", func(t *testing.T) {
		done := make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())
		var got net.Conn
		var dialErr error
		go func() {
			defer close(done)
			<-ctx.Done()
			dialErr = ctx.Err()
		}()
		pre := AdoptPending("127.0.0.1:443", done, func() (net.Conn, error) { return got, dialErr }, cancel)
		dialCtx, dialCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer dialCancel()
		if c, err := DialRaw(dialCtx, nil, "tcp", "127.0.0.1:443", pre); err == nil || c != nil {
			t.Fatalf("DialRaw = (%v, %v), want context deadline error", c, err)
		}
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("pending dial was not cancelled on caller timeout")
		}

		// CloseIfUnused on an unused pending dial cancels it and closes a completed socket.
		c1, c2 := net.Pipe()
		t.Cleanup(func() { _ = c2.Close() })
		done2 := make(chan struct{})
		close(done2)
		pre2 := AdoptPending("127.0.0.1:443", done2, func() (net.Conn, error) { return c1, nil }, func() {})
		pre2.CloseIfUnused()
		buf := make([]byte, 1)
		if _, err := c2.Read(buf); err == nil {
			t.Fatal("CloseIfUnused did not close completed pending conn")
		}
	})

	t.Run("dialer_timeout_and_deadline_bounds_pending_take", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			d    func() *net.Dialer
		}{
			{"timeout", func() *net.Dialer { return &net.Dialer{Timeout: 150 * time.Millisecond} }},
			{"deadline", func() *net.Dialer { return &net.Dialer{Deadline: time.Now().Add(150 * time.Millisecond)} }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				done := make(chan struct{})
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				cancelled := make(chan struct{})
				go func() {
					defer close(done)
					<-ctx.Done()
					close(cancelled)
				}()
				pre := AdoptPending("127.0.0.1:1", done, func() (net.Conn, error) { return nil, ctx.Err() }, cancel)
				res := make(chan error, 1)
				go func() {
					c, err := DialRaw(context.Background(), tc.d(), "tcp", "127.0.0.1:1", pre)
					if c != nil {
						_ = c.Close()
						err = errors.New("unexpectedly returned a connection")
					}
					res <- err
				}()
				select {
				case err := <-res:
					if err == nil {
						t.Fatal("DialRaw returned nil error despite dialer bound expiring")
					}
				case <-time.After(5 * time.Second):
					cancel()
					t.Fatal("DialRaw waited past net.Dialer bound for a pending pre-dial")
				}
				select {
				case <-cancelled:
				case <-time.After(5 * time.Second):
					t.Fatal("pending dial was not cancelled when dialer bound expired")
				}
			})
		}
	})

	t.Run("taken_conn_survives_close_if_unused_and_second_look_is_nil", func(t *testing.T) {
		a, b := net.Pipe()
		defer func() { _ = a.Close(); _ = b.Close() }()
		done := make(chan struct{})
		close(done)
		pre := AdoptPending("127.0.0.1:9", done, func() (net.Conn, error) { return a, nil }, func() {})
		c := pre.Look("127.0.0.1:9")
		if c != a {
			t.Fatalf("Look = %v, want adopted conn %v", c, a)
		}
		pre.CloseIfUnused()
		go func() { _, _ = c.Write([]byte("x")) }()
		buf := make([]byte, 1)
		_ = b.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := b.Read(buf); err != nil {
			t.Fatalf("taken connection closed by CloseIfUnused: %v", err)
		}
		if again := pre.Look("127.0.0.1:9"); again != nil {
			t.Fatalf("second Look = %v, want nil", again)
		}
	})

	t.Run("timed_out_dial_raw_closes_late_arriving_connection", func(t *testing.T) {
		a, b := net.Pipe()
		t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
		done := make(chan struct{})
		cancelled := make(chan struct{})
		pre := AdoptPending("127.0.0.1:443", done, func() (net.Conn, error) {
			return a, nil
		}, func() {
			close(cancelled)
		})

		dctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		c, err := DialRaw(dctx, nil, "tcp", "127.0.0.1:443", pre)
		if c != nil {
			_ = c.Close()
			t.Fatal("DialRaw unexpectedly returned a conn after ctx timeout")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("DialRaw err = %v, want context.DeadlineExceeded", err)
		}
		select {
		case <-cancelled:
		case <-time.After(2 * time.Second):
			t.Fatal("pending cancel was not called when DialRaw timed out")
		}

		// Simulate a dial that completed concurrently with cancellation.
		// The drain goroutine must close the late connection so it never leaks.
		close(done)
		_ = b.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 1)
		if _, err := b.Read(buf); err == nil {
			t.Fatal("late connection remained open after DialRaw timed out")
		} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
			t.Fatalf("late connection was not closed after DialRaw timed out: %v", err)
		}
	})
}
