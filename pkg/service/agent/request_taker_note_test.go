package agent

import (
	"testing"

	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	incoming "go.keploy.io/server/v3/pkg/agent/proxy/incoming"
	"go.uber.org/zap"
)

type requestTakerCheckSpy struct {
	coreAgent.Proxy
	check func() bool
}

func (s *requestTakerCheckSpy) SetRequestTakerCheck(fn func() bool) {
	s.check = fn
}

// Agent.New wires the ingress proxy's HasRequestTaker check into the proxy so
// case_binds can distinguish an unwired request taker from a test that never
// sent its request.
func TestAgentNewWiresRequestTakerCheckFromIngress(t *testing.T) {
	cfg := &config.Config{}
	ip := incoming.New(zap.NewNop(), nil, cfg)
	spy := &requestTakerCheckSpy{}

	_ = New(zap.NewNop(), nil, spy, nil, ip, cfg)
	if spy.check == nil {
		t.Fatal("Agent.New did not wire SetRequestTakerCheck on the proxy")
	}
	if spy.check() {
		t.Fatal("check returned true while ingress requestTaker is nil")
	}

	p := proxyPkg.New(zap.NewNop(), nil, cfg)
	ip.SetRequestTaker(p)
	if !spy.check() {
		t.Fatal("check returned false after ip.SetRequestTaker(p)")
	}

	ip.SetRequestTaker(nil)
	if spy.check() {
		t.Fatal("check returned true after clearing requestTaker")
	}

	// A typed-nil *IngressProxyManager must report false rather than panicking.
	var nilIP *incoming.IngressProxyManager
	if nilIP.HasRequestTaker() {
		t.Fatal("typed-nil IngressProxyManager.HasRequestTaker() returned true, want false")
	}
	spyNil := &requestTakerCheckSpy{}
	_ = New(zap.NewNop(), nil, spyNil, nil, nilIP, cfg)
	if spyNil.check == nil {
		t.Fatal("Agent.New did not wire SetRequestTakerCheck for typed-nil ingress")
	}
	if spyNil.check() {
		t.Fatal("typed-nil ingress check returned true, want false")
	}
}
