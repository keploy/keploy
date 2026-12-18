package util

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/connseq"
)

type stubRemoteConn struct {
	net.Conn
	remote net.Addr
	closed atomic.Bool
}

func (c *stubRemoteConn) RemoteAddr() net.Addr { return c.remote }
func (c *stubRemoteConn) Close() error {
	c.closed.Store(true)
	if c.Conn != nil {
		return c.Conn.Close()
	}
	return nil
}

func TestDialUpstream_BlocksResolvedMetadataInReplay(t *testing.T) {
	ctx, cancel := context.WithTimeout(WithBlockMetadataDials(context.Background()), 3*time.Second)
	defer cancel()

	for _, addr := range []string{
		"169.254.169.254:80",
		"169.254.170.23:80",
		"100.100.100.200:80",
		"[fd00:ec2::254]:80",
		"[fd20:ce::254]:80",
	} {
		t.Run(addr, func(t *testing.T) {
			var chained atomic.Bool
			d := &net.Dialer{
				Timeout: 2 * time.Second,
				ControlContext: func(_ context.Context, _, _ string, _ syscall.RawConn) error {
					chained.Store(true)
					return nil
				},
			}
			c, err := DialUpstream(ctx, d, "tcp", addr)
			if c != nil {
				_ = c.Close()
			}
			if err == nil {
				t.Fatalf("DialUpstream(%s) succeeded under WithBlockMetadataDials, want error", addr)
			}
			if !errors.Is(err, ErrMetadataDialBlocked) {
				t.Fatalf("DialUpstream(%s) error = %v, want errors.Is(_, ErrMetadataDialBlocked)", addr, err)
			}
			if chained.Load() {
				t.Fatalf("DialUpstream(%s) ran inner ControlContext after metadata refusal", addr)
			}
		})
	}

	// Non-metadata loopback dial succeeds and preserves caller's ControlContext.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		if c, aerr := ln.Accept(); aerr == nil {
			_ = c.Close()
		}
	}()
	t.Cleanup(func() { _ = ln.Close(); <-acceptDone })

	var prevCalled atomic.Bool
	sentinel := errors.New("caller-control-invoked")
	d := &net.Dialer{
		Timeout: 2 * time.Second,
		ControlContext: func(_ context.Context, _, _ string, _ syscall.RawConn) error {
			prevCalled.Store(true)
			return sentinel
		},
	}
	if _, err := DialUpstream(ctx, d, "tcp", ln.Addr().String()); !errors.Is(err, sentinel) || !prevCalled.Load() {
		t.Fatalf("expected chained ControlContext error %v (called=%v), got %v", sentinel, prevCalled.Load(), err)
	}

	c, err := DialUpstream(ctx, &net.Dialer{Timeout: 2 * time.Second}, "tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("DialUpstream(loopback) failed under WithBlockMetadataDials: %v", err)
	}
	_ = c.Close()

	// Port 53 (DNS) on link-local resolvers is exempt from the metadata dial block.
	for _, dnsAddr := range []string{
		"169.254.169.253:53",
		"169.254.20.10:53",
		"169.254.169.254:53",
		"[fd00:ec2::254]:53",
	} {
		t.Run("dns53_exempt_"+dnsAddr, func(t *testing.T) {
			var reachedInner atomic.Bool
			dnsSentinel := errors.New("dns53-allowed-to-inner-control")
			d := &net.Dialer{
				Timeout: 2 * time.Second,
				ControlContext: func(_ context.Context, _, _ string, _ syscall.RawConn) error {
					reachedInner.Store(true)
					return dnsSentinel
				},
			}
			_, err := DialUpstream(ctx, d, "tcp", dnsAddr)
			if errors.Is(err, ErrMetadataDialBlocked) {
				t.Fatalf("DialUpstream(%s) was wrongly blocked by metadata dial guard: %v", dnsAddr, err)
			}
			if !errors.Is(err, dnsSentinel) || !reachedInner.Load() {
				t.Fatalf("DialUpstream(%s) = %v (reachedInner=%v), want inner ControlContext sentinel", dnsAddr, err, reachedInner.Load())
			}
		})
	}
}

func TestDialRaw_AllowsPredialedLinkLocalDNS53InReplay(t *testing.T) {
	ctx, cancel := context.WithTimeout(WithBlockMetadataDials(context.Background()), 3*time.Second)
	defer cancel()
	client, server := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	stub := &stubRemoteConn{
		Conn:   client,
		remote: &net.TCPAddr{IP: net.ParseIP("169.254.169.253"), Port: 53},
	}
	pre := NewPredialed("169.254.169.253:53", connseq.NewUpstream(stub))
	c, err := DialRaw(ctx, nil, "tcp", "169.254.169.253:53", pre)
	if err != nil || c == nil {
		t.Fatalf("DialRaw(predialed link-local DNS:53) = (%v, %v), want allowed", c, err)
	}
	if stub.closed.Load() {
		t.Fatal("predialed link-local DNS:53 conn was unexpectedly closed")
	}
}

func TestDialRaw_RefusesPredialedMetadataConnInReplay(t *testing.T) {
	ctx, cancel := context.WithTimeout(WithBlockMetadataDials(context.Background()), 3*time.Second)
	defer cancel()
	client, server := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	stub := &stubRemoteConn{
		Conn:   client,
		remote: &net.TCPAddr{IP: net.ParseIP("169.254.169.254"), Port: 80},
	}
	pre := NewPredialed("alias.internal:80", connseq.NewUpstream(stub))
	c, err := DialRaw(ctx, nil, "tcp", "alias.internal:80", pre)
	if c != nil {
		_ = c.Close()
	}
	if err == nil || !errors.Is(err, ErrMetadataDialBlocked) {
		t.Fatalf("DialRaw(predialed metadata) = (%v, %v), want errors.Is(_, ErrMetadataDialBlocked)", c, err)
	}
	if !stub.closed.Load() {
		t.Fatal("DialRaw did not close refused pre-dialed metadata connection")
	}
}

func TestDialUpstream_ChainsLegacyControlCallback(t *testing.T) {
	ctx, cancel := context.WithTimeout(WithBlockMetadataDials(context.Background()), 3*time.Second)
	defer cancel()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		if c, aerr := ln.Accept(); aerr == nil {
			_ = c.Close()
		}
	}()
	t.Cleanup(func() { _ = ln.Close(); <-acceptDone })

	var prevCalled atomic.Bool
	sentinel := errors.New("legacy-control-invoked")
	d := &net.Dialer{
		Timeout: 2 * time.Second,
		Control: func(_, _ string, _ syscall.RawConn) error {
			prevCalled.Store(true)
			return sentinel
		},
	}
	if _, err := DialUpstream(ctx, d, "tcp", ln.Addr().String()); !errors.Is(err, sentinel) || !prevCalled.Load() {
		t.Fatalf("expected chained Control error %v (called=%v), got %v", sentinel, prevCalled.Load(), err)
	}
}
