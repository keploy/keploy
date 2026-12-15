package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"syscall"
	"time"

	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/lru"
	"go.uber.org/zap"
)

// errTCPDNSGateMissing tags fail-closed rejections when a Linux DestInfo
// implements DNSSlotPortsSetter without TCPDNSCreditVerifier.
var errTCPDNSGateMissing = errors.New("TCP DNS credit verifier missing")

type failClosedTCPDNSCreditVerifier struct{}

func (failClosedTCPDNSCreditVerifier) ConsumeTCPDNSCredit(_ netip.AddrPort) (bool, error) {
	return false, errTCPDNSGateMissing
}

const (
	rejectedTCPDNSPeersMax = 1024
	rejectedTCPDNSPeersTTL = 30 * time.Minute
	rejectedTCPDNSWarnMsg  = "rejected unredirected TCP DNS connection"
)

// gatedTCPDNSListener wraps a bound TCP DNS net.Listener so only peers proven
// by TCPDNSCreditVerifier (the kernel dns_tcp_credits map on Linux) to hold a
// fresh one-shot SYN credit from a redirected DNS (port 53) socket are handed
// to miekg/dns. Every other connection is closed immediately with zero bytes
// written, counted, and logged once per peer IP.
type gatedTCPDNSListener struct {
	net.Listener
	ctx      context.Context
	verifier agent.TCPDNSCreditVerifier
	p        *Proxy
}

// SyscallConn delegates to the underlying listener so preBoundReady can verify
// the OS socket handle before miekg/dns starts serving.
func (l *gatedTCPDNSListener) SyscallConn() (syscall.RawConn, error) {
	sc, ok := l.Listener.(syscall.Conn)
	if !ok {
		return nil, fmt.Errorf("%T does not implement syscall.Conn", l.Listener)
	}
	return sc.SyscallConn()
}

func (l *gatedTCPDNSListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		app := appEndOf(conn)
		ok, err := l.verifier.ConsumeTCPDNSCredit(app)
		if err == nil && ok {
			return conn, nil
		}
		// Count and log BEFORE sending RST/closing so any peer observing the
		// reset is guaranteed to see the incremented RejectedTCPDNSConns count.
		l.p.recordRejectedTCPDNS(l.ctx, app, err)
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetLinger(0)
		}
		_ = conn.Close()
	}
}

func (p *Proxy) gateTCPDNSListener(ctx context.Context, ln net.Listener) net.Listener {
	if ln == nil {
		return nil
	}
	verifier, ok := p.DestInfo.(agent.TCPDNSCreditVerifier)
	if !ok {
		if _, hasSlots := p.DestInfo.(agent.DNSSlotPortsSetter); hasSlots {
			p.logger.Error("DestInfo implements DNSSlotPortsSetter without TCPDNSCreditVerifier; refusing all TCP DNS connections")
			return &gatedTCPDNSListener{
				Listener: ln,
				ctx:      ctx,
				verifier: failClosedTCPDNSCreditVerifier{},
				p:        p,
			}
		}
		return ln
	}
	return &gatedTCPDNSListener{
		Listener: ln,
		ctx:      ctx,
		verifier: verifier,
		p:        p,
	}
}

// RejectedTCPDNSConns returns the total number of unredirected TCP DNS
// connections rejected by the TCP DNS accept gate.
func (p *Proxy) RejectedTCPDNSConns() uint64 {
	return p.rejectedTCPDNSConns.Load()
}

func (p *Proxy) recordRejectedTCPDNS(ctx context.Context, app netip.AddrPort, err error) {
	if ctx.Err() != nil {
		return
	}
	n := p.rejectedTCPDNSConns.Add(1)
	peer := app.String()
	if app.IsValid() {
		peer = app.Addr().String()
	}

	firstForPeer := false
	p.rejectedTCPDNSMu.Lock()
	if p.rejectedTCPDNSPeers == nil {
		p.rejectedTCPDNSPeers = lru.NewExpirable[string, struct{}](rejectedTCPDNSPeersMax, nil, rejectedTCPDNSPeersTTL)
	}
	if !p.rejectedTCPDNSPeers.Contains(peer) {
		p.rejectedTCPDNSPeers.Add(peer, struct{}{})
		firstForPeer = true
	}
	p.rejectedTCPDNSMu.Unlock()

	fields := []zap.Field{
		zap.String("peer", peer),
		zap.String("from", app.String()),
		zap.Uint64("rejected_tcp_dns_connections", n),
	}
	if err != nil {
		fields = append(fields, zap.Error(err))
	}
	if firstForPeer {
		p.logger.Warn(rejectedTCPDNSWarnMsg, fields...)
		return
	}
	p.logger.Debug(rejectedTCPDNSWarnMsg, fields...)
}
