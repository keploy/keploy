package proxy

import (
	"context"
	"net/netip"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/hooks/structs"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sync/errgroup"
)

type spyDNSSlotDestInfo struct {
	registerCalls atomic.Int64
	clearCalls    atomic.Int64
}

var (
	_ agent.DNSSlotPortsSetter    = (*spyDNSSlotDestInfo)(nil)
	_ agent.DNSSlotFilterAttacher = (*spyDNSSlotDestInfo)(nil)
	_ agent.TCPDNSCreditVerifier  = (*spyDNSSlotDestInfo)(nil)
)

func (s *spyDNSSlotDestInfo) Get(context.Context, uint16) (*agent.NetworkAddress, error) {
	return nil, nil
}
func (s *spyDNSSlotDestInfo) Delete(context.Context, uint16) error { return nil }
func (s *spyDNSSlotDestInfo) SetDNSSlotPorts(_, _ []uint32) error {
	s.registerCalls.Add(1)
	return nil
}
func (s *spyDNSSlotDestInfo) ClearDNSSlotPorts() {
	s.clearCalls.Add(1)
}
func (s *spyDNSSlotDestInfo) AttachDNSSlotFilter(syscall.RawConn) error {
	return nil
}
func (s *spyDNSSlotDestInfo) ConsumeTCPDNSCredit(netip.AddrPort) (bool, error) {
	return true, nil
}

// TestStartProxy_ObserveOnlySkipsDNSServersAndLog proves that in observe-only
// (proxyless) mode — FlagObserveOnly set via AgentInfoCustomizer +
// SkipProxyListener — StartProxy does NOT bind any UDP/TCP DNS listeners, does
// NOT register auxiliary DNS slot ports, and does NOT log "Keploy has taken
// control of the DNS resolution mechanism".
func TestStartProxy_ObserveOnlySkipsDNSServersAndLog(t *testing.T) {
	origSkip := agent.SkipProxyListener
	origCust := agent.AgentInfoCustomizer
	origCA := setupCAForApp
	t.Cleanup(func() {
		agent.SkipProxyListener = origSkip
		agent.AgentInfoCustomizer = origCust
		setupCAForApp = origCA
	})

	agent.SkipProxyListener = true
	agent.AgentInfoCustomizer = func(info *structs.AgentInfo) {
		info.Flags |= structs.FlagObserveOnly
	}
	setupCAForApp = func(context.Context, *zap.Logger, bool, int, string) error { return nil }

	core, logs := observer.New(zapcore.InfoLevel)
	spy := &spyDNSSlotDestInfo{}
	cfg := &config.Config{
		ProxyPort: 0,
		DNSPort:   0,
	}
	p := New(zap.New(core), spy, cfg)

	g, gctx := errgroup.WithContext(context.Background())
	ctx, cancel := context.WithCancel(gctx)
	ctx = context.WithValue(ctx, models.ErrGroupKey, g)
	defer func() {
		cancel()
		_ = p.stopDNSServers()
		_ = g.Wait()
	}()

	if err := p.StartProxy(ctx, agent.ProxyOptions{DNSIPv4Addr: "127.0.0.1"}); err != nil {
		t.Fatalf("StartProxy in observe-only mode failed: %v", err)
	}

	if p.tcpDNS != nil || p.tcp6DNS != nil || p.udpDNS != nil || p.udp6DNS != nil {
		t.Errorf("observe-only mode bound main DNS servers: tcp=%v tcp6=%v udp=%v udp6=%v; want all nil",
			p.tcpDNS != nil, p.tcp6DNS != nil, p.udpDNS != nil, p.udp6DNS != nil)
	}
	p.auxUDPDNSMu.Lock()
	auxCount := len(p.auxUDPDNS)
	p.auxUDPDNSMu.Unlock()
	if auxCount != 0 {
		t.Errorf("observe-only mode bound %d auxiliary UDP DNS slot servers, want 0", auxCount)
	}
	if got := spy.registerCalls.Load(); got != 0 {
		t.Errorf("observe-only mode called SetDNSSlotPorts %d times, want 0", got)
	}
	for _, entry := range logs.All() {
		if strings.Contains(entry.Message, "Keploy has taken control of the DNS") {
			t.Errorf("observe-only mode logged DNS takeover: %q", entry.Message)
		}
	}
}

// TestStartProxy_NormalModeStillStartsDNSServersAndLogs is the control test:
// when FlagObserveOnly is NOT set, StartProxy still binds DNS servers and logs
// "Keploy has taken control of the DNS".
func TestStartProxy_NormalModeStillStartsDNSServersAndLogs(t *testing.T) {
	origSkip := agent.SkipProxyListener
	origCust := agent.AgentInfoCustomizer
	origCA := setupCAForApp
	t.Cleanup(func() {
		agent.SkipProxyListener = origSkip
		agent.AgentInfoCustomizer = origCust
		setupCAForApp = origCA
	})

	agent.SkipProxyListener = true
	agent.AgentInfoCustomizer = nil
	setupCAForApp = func(context.Context, *zap.Logger, bool, int, string) error { return nil }

	core, logs := observer.New(zapcore.InfoLevel)
	spy := &spyDNSSlotDestInfo{}
	cfg := &config.Config{
		ProxyPort: 0,
		DNSPort:   0,
	}
	p := New(zap.New(core), spy, cfg)

	g, gctx := errgroup.WithContext(context.Background())
	ctx, cancel := context.WithCancel(gctx)
	ctx = context.WithValue(ctx, models.ErrGroupKey, g)
	defer func() {
		cancel()
		_ = p.stopDNSServers()
		_ = g.Wait()
	}()

	if err := p.StartProxy(ctx, agent.ProxyOptions{DNSIPv4Addr: "127.0.0.1"}); err != nil {
		t.Fatalf("StartProxy in non-observe-only mode failed: %v", err)
	}

	if p.tcpDNS == nil || p.udpDNS == nil {
		t.Fatalf("non-observe-only mode did not bind main DNS servers: tcp=%v udp=%v", p.tcpDNS != nil, p.udpDNS != nil)
	}
	sawTakeover := false
	for _, entry := range logs.All() {
		if strings.Contains(entry.Message, "Keploy has taken control of the DNS") {
			sawTakeover = true
			break
		}
	}
	if !sawTakeover {
		t.Errorf("non-observe-only mode did not log DNS takeover notice")
	}
}
