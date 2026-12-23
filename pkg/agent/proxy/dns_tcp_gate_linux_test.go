//go:build linux

package proxy

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sync/errgroup"
)

type fakeTCPDNSCreditVerifier struct {
	fakeFilteredDestInfo
	mu       sync.Mutex
	credits  map[netip.AddrPort]time.Time
	consumed map[netip.AddrPort]int
	ttl      time.Duration
}

func newFakeTCPDNSCreditVerifier(ip4, ip6 string) *fakeTCPDNSCreditVerifier {
	return &fakeTCPDNSCreditVerifier{
		fakeFilteredDestInfo: fakeFilteredDestInfo{
			fakeProxyAddrDestInfo: fakeProxyAddrDestInfo{ip4: ip4, ip6: ip6},
		},
		credits:  map[netip.AddrPort]time.Time{},
		consumed: map[netip.AddrPort]int{},
		ttl:      2 * time.Second,
	}
}

func (f *fakeTCPDNSCreditVerifier) ConsumeTCPDNSCredit(peer netip.AddrPort) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ts, ok := f.credits[peer]
	if !ok {
		return false, nil
	}
	delete(f.credits, peer)
	f.consumed[peer]++
	if time.Since(ts) >= f.ttl {
		return false, nil
	}
	return true, nil
}

func (f *fakeTCPDNSCreditVerifier) PutFresh(peer netip.AddrPort) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.credits[peer] = time.Now()
}

func (f *fakeTCPDNSCreditVerifier) PutStale(peer netip.AddrPort) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.credits[peer] = time.Now().Add(-5 * time.Second)
}

func (f *fakeTCPDNSCreditVerifier) ConsumedCount(peer netip.AddrPort) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.consumed[peer]
}

func (f *fakeTCPDNSCreditVerifier) HasCredit(peer netip.AddrPort) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.credits[peer]
	return ok
}

var _ agent.TCPDNSCreditVerifier = (*fakeTCPDNSCreditVerifier)(nil)

func exchangeTCPFromLocal(t *testing.T, localIP, targetAddr, qname string) (*dns.Msg, netip.AddrPort, error) {
	t.Helper()
	d := net.Dialer{
		LocalAddr: &net.TCPAddr{IP: net.ParseIP(localIP), Port: 0},
		Timeout:   2 * time.Second,
	}
	rawConn, err := d.Dial("tcp4", targetAddr)
	if err != nil {
		return nil, netip.AddrPort{}, err
	}
	defer func() { _ = rawConn.Close() }()
	localAP := rawConn.LocalAddr().(*net.TCPAddr).AddrPort()
	_ = rawConn.SetDeadline(time.Now().Add(2 * time.Second))

	dc := &dns.Conn{Conn: rawConn}
	m := new(dns.Msg)
	m.SetQuestion(qname, dns.TypeA)
	if err := dc.WriteMsg(m); err != nil {
		return nil, localAP, err
	}
	resp, err := dc.ReadMsg()
	return resp, localAP, err
}

func TestTCPDNS_ExactBindAndAcceptGate(t *testing.T) {
	prevSkipCA := SkipCAForTest
	SkipCAForTest = true
	t.Cleanup(func() { SkipCAForTest = prevSkipCA })

	core, logs := observer.New(zapcore.WarnLevel)
	verifier := newFakeTCPDNSCreditVerifier("127.0.0.2", "")

	cfg := config.New()
	cfg.Agent.Mode = models.MODE_TEST
	cfg.ProxyPort = 0
	cfg.DNSPort = 0

	isolateGlobalSyncMock(t)
	p := New(zap.New(core), verifier, cfg)
	g, gctx := errgroup.WithContext(context.Background())
	ctx, cancel := context.WithCancel(gctx)
	ctx = context.WithValue(ctx, models.ErrGroupKey, g)
	t.Cleanup(func() {
		cancel()
		_ = g.Wait()
	})

	if err := p.StartProxy(ctx, agent.ProxyOptions{DNSIPv4Addr: "127.0.0.2"}); err != nil {
		t.Fatalf("StartProxy: %v", err)
	}

	// 1. TCP DNS listener must bind exact target 127.0.0.2 (never 0.0.0.0 or [::]).
	if p.tcpDNS == nil || p.tcpDNS.srv == nil || p.tcpDNS.srv.Listener == nil {
		t.Fatalf("expected active tcpDNS listener")
	}
	tcpAddr, ok := p.tcpDNS.srv.Listener.Addr().(*net.TCPAddr)
	if !ok || tcpAddr.IP.IsUnspecified() || tcpAddr.IP.String() != "127.0.0.2" {
		t.Fatalf("tcpDNS bound %v, want exact target 127.0.0.2:%d (no wildcard)", p.tcpDNS.srv.Listener.Addr(), p.DNSPort)
	}

	// 2. Non-target local address (127.0.0.1:<DNSPort>) must NOT have a listener.
	if resp, _, err := exchangeTCPFromLocal(t, "127.0.0.1", fmt.Sprintf("127.0.0.1:%d", p.DNSPort), "localhost."); err == nil {
		t.Fatalf("non-target local TCP 127.0.0.1:%d answered (rcode=%s), want connection refused", p.DNSPort, dns.RcodeToString[resp.Rcode])
	}

	// 3. Uncredited outsider hitting the exact bind target (127.0.0.2:<DNSPort>)
	//    must be closed immediately with NO DNS answer, counted, and logged once per peer IP.
	targetAddr := fmt.Sprintf("127.0.0.2:%d", p.DNSPort)
	for i := 0; i < 3; i++ {
		if resp, _, err := exchangeTCPFromLocal(t, "127.0.0.3", targetAddr, "localhost."); err == nil {
			t.Fatalf("outsider TCP query #%d to %s answered (rcode=%s), want closed with no answer", i+1, targetAddr, dns.RcodeToString[resp.Rcode])
		}
	}
	// Second distinct outsider peer IP (127.0.0.4) should trigger a second Warn log.
	if resp, _, err := exchangeTCPFromLocal(t, "127.0.0.4", targetAddr, "localhost."); err == nil {
		t.Fatalf("second outsider TCP query to %s answered (rcode=%s), want closed with no answer", targetAddr, dns.RcodeToString[resp.Rcode])
	}

	// 4. Stale SYN credit (> 2s TTL) must be rejected AND deleted (fail closed).
	staleReserve, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.ParseIP("127.0.0.5"), Port: 0})
	if err != nil {
		t.Fatalf("reserve stale port: %v", err)
	}
	staleAP := staleReserve.Addr().(*net.TCPAddr).AddrPort()
	_ = staleReserve.Close()
	verifier.PutStale(staleAP)
	{
		d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP("127.0.0.5"), Port: int(staleAP.Port())}, Timeout: 2 * time.Second}
		conn, err := d.Dial("tcp4", targetAddr)
		if err == nil {
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			dc := &dns.Conn{Conn: conn}
			m := new(dns.Msg)
			m.SetQuestion("localhost.", dns.TypeA)
			_ = dc.WriteMsg(m)
			if resp, rerr := dc.ReadMsg(); rerr == nil {
				_ = conn.Close()
				t.Fatalf("stale TCP DNS credit was answered (rcode=%s), want closed with no answer", dns.RcodeToString[resp.Rcode])
			}
			_ = conn.Close()
		}
	}
	waitStale := time.Now().Add(time.Second)
	for time.Now().Before(waitStale) && verifier.HasCredit(staleAP) {
		time.Sleep(10 * time.Millisecond)
	}
	if verifier.HasCredit(staleAP) {
		t.Fatalf("stale TCP DNS credit for %s was not deleted after rejection", staleAP)
	}

	// 5. Fresh SYN credit MUST be answered with NOERROR and consumed once.
	authReserve, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.ParseIP("127.0.0.6"), Port: 0})
	if err != nil {
		t.Fatalf("reserve authorized port: %v", err)
	}
	authAP := authReserve.Addr().(*net.TCPAddr).AddrPort()
	_ = authReserve.Close()
	verifier.PutFresh(authAP)
	{
		d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP("127.0.0.6"), Port: int(authAP.Port())}, Timeout: 2 * time.Second}
		conn, err := d.Dial("tcp4", targetAddr)
		if err != nil {
			t.Fatalf("dial authorized redirected TCP DNS: %v", err)
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		dc := &dns.Conn{Conn: conn}
		m := new(dns.Msg)
		m.SetQuestion("localhost.", dns.TypeA)
		if err := dc.WriteMsg(m); err != nil {
			t.Fatalf("write authorized TCP DNS: %v", err)
		}
		resp, err := dc.ReadMsg()
		if err != nil {
			t.Fatalf("read authorized TCP DNS reply: %v", err)
		}
		if resp.Rcode != dns.RcodeSuccess || len(resp.Answer) == 0 {
			t.Fatalf("authorized TCP DNS reply = %v, want NOERROR with answer", resp)
		}
	}
	if got := verifier.ConsumedCount(authAP); got != 1 {
		t.Fatalf("authorized DNS credit consumed count = %d, want 1", got)
	}

	// Wait briefly for rejection logs to flush.
	var warnCount int
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		warnCount = logs.FilterMessage(rejectedTCPDNSWarnMsg).Len()
		if warnCount >= 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	// 3 unique rejected peer IPs: 127.0.0.3 (3x -> 1 warn), 127.0.0.4 (1x -> 1 warn), 127.0.0.5 (1x stale -> 1 warn).
	if warnCount != 3 {
		t.Fatalf("rejected TCP DNS warn log count = %d, want 3 (once per unique peer IP)", warnCount)
	}

	// Concurrent burst from one peer IP must still log at most once and never race.
	var wg sync.WaitGroup
	var answered atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := exchangeTCPFromLocal(t, "127.0.0.7", targetAddr, "localhost."); err == nil {
				answered.Add(1)
			}
		}()
	}
	wg.Wait()
	if answered.Load() != 0 {
		t.Fatalf("concurrent unredirected TCP DNS burst got %d answers, want 0", answered.Load())
	}
	if got := logs.FilterMessage(rejectedTCPDNSWarnMsg).Len(); got != 4 {
		t.Fatalf("rejected TCP DNS warn log count after concurrent 8x burst from 127.0.0.7 = %d, want 4", got)
	}
	// Total rejections: 3 (127.0.0.3) + 1 (127.0.0.4) + 1 (127.0.0.5 stale) + 8 (127.0.0.7) = 13.
	if got := p.RejectedTCPDNSConns(); got != 13 {
		t.Fatalf("RejectedTCPDNSConns() = %d, want 13", got)
	}
}

func TestTCPDNS_RecordModeOutsiderCannotInjectMock(t *testing.T) {
	prevSkipCA := SkipCAForTest
	SkipCAForTest = true
	t.Cleanup(func() { SkipCAForTest = prevSkipCA })

	verifier := newFakeTCPDNSCreditVerifier("127.0.0.2", "")
	cfg := config.New()
	cfg.Agent.Mode = models.MODE_RECORD
	cfg.ProxyPort = 0
	cfg.DNSPort = 0

	isolateGlobalSyncMock(t)
	p := New(zap.NewNop(), verifier, cfg)
	g, gctx := errgroup.WithContext(context.Background())
	ctx, cancel := context.WithCancel(gctx)
	ctx = context.WithValue(ctx, models.ErrGroupKey, g)
	t.Cleanup(func() {
		cancel()
		_ = g.Wait()
	})

	if err := p.StartProxy(ctx, agent.ProxyOptions{DNSIPv4Addr: "127.0.0.2"}); err != nil {
		t.Fatalf("StartProxy: %v", err)
	}
	mockCh := make(chan *models.Mock, 16)
	if err := p.Record(ctx, mockCh, models.OutgoingOptions{}); err != nil {
		t.Fatalf("Proxy.Record: %v", err)
	}

	targetAddr := fmt.Sprintf("127.0.0.2:%d", p.DNSPort)
	if resp, _, err := exchangeTCPFromLocal(t, "127.0.0.8", targetAddr, "localhost."); err == nil {
		t.Fatalf("record-mode outsider TCP query answered (rcode=%s), want closed with no answer", dns.RcodeToString[resp.Rcode])
	}
	if got := p.RejectedTCPDNSConns(); got != 1 {
		t.Fatalf("RejectedTCPDNSConns() in record mode = %d, want 1", got)
	}
	select {
	case m := <-mockCh:
		t.Fatalf("outsider TCP DNS query injected mock in record mode: %+v", m)
	default:
	}
}
