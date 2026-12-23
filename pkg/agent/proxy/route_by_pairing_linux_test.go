//go:build linux

package proxy

import (
	"context"
	"errors"
	"strings"
	"syscall"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// What a proxy says when it cannot count or cannot read its paired bytes is a
// WARN where a read waits for its calls.
func TestAProxyThatOnlyRoutesByThePairingSaysWhyItCannotBelowAWarn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		settles bool
		want    zapcore.Level // the lowest level any of the lines may have
	}{
		{"proven default", false, zapcore.WarnLevel},
		{"settles reads", true, zapcore.WarnLevel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_ = tc.settles
			cfg := config.New()
			core, logs := observer.New(zap.DebugLevel)
			p := New(zap.New(core), plainDestInfo{}, cfg)
			p.warnUncounted(errors.New("no mark here"))
			p.pairedBytesUnsupported(errors.New("no sock_diag here"))
			if logs.Len() == 0 {
				t.Fatal("nothing said")
			}
			for _, e := range logs.All() {
				if tc.want == zapcore.WarnLevel && e.Level != zapcore.WarnLevel {
					t.Fatalf("%q at %v, want a WARN: a read waits for these calls", e.Message, e.Level)
				}
			}
		})
	}
}

// oneNATCounter is fakeCounter whose kernel tied the application's nat-th
// connection to none of the application's (a NAT between them), and paired
// every other one with dst.
type oneNATCounter struct {
	fakeCounter
	nat uint64
}

func (f *oneNATCounter) ProxyConnPair(rc syscall.RawConn) (agent.ProxyConnPairing, error) {
	p, err := f.fakeCounter.ProxyConnPair(rc)
	if err == nil && p.AppSeq == f.nat {
		p.AppSeq, p.Dst = 0, nil
	}
	return p, err
}

// One NAT'd connection among paired ones costs only itself its pairing: it is
// routed by its source port, as today, and each connection before and after it
// still goes where its own pairing says, never where the by-port map says. The
// run stops counting (CountingLost) with a single WARN.
func TestOneNATdConnectionAmongPairedOnesLosesOnlyItsOwnPairing(t *testing.T) {
	right := namedUpstream(t, "right")
	wrong := namedUpstream(t, "wrong")
	f := &oneNATCounter{fakeCounter: fakeCounter{dst: ipv4Dest(t, right)}, nat: 2}
	cfg := config.New()
	cfg.ProxyPort = 0
	cfg.Agent.Mode = models.MODE_RECORD // with no session yet: a call passes through
	core, logs := observer.New(zap.InfoLevel)
	p := New(zap.New(core), fakeDestInfo{dest: ipv4Dest(t, wrong)}, cfg)
	if err := p.InitIntegrations(context.Background()); err != nil {
		t.Fatal(err)
	}
	p.SetListenerCounter(f)
	ctx, cancel := context.WithCancel(context.Background())
	ready, done := make(chan error, 1), make(chan error, 1)
	go func() { done <- p.Serve(ctx, ready) }()
	if err := <-ready; err != nil {
		t.Fatal(err)
	}
	if !p.CountedFromStart() {
		t.Fatal("not counted from the start")
	}
	for i, want := range []string{"right", "wrong", "right", "right"} {
		if got := callThrough(t, p.Listener.Addr().String()); got != want {
			t.Fatalf("call %d of 4 reached %q, want %q (the 2nd is the NAT'd one, routed by its source port)", i+1, got, want)
		}
	}
	if _, lost := p.CountingLost(); lost == nil {
		t.Fatal("the NAT'd connection did not drop the run's count")
	}
	nat := logs.FilterMessageSnippet("NAT'd connection it cannot attribute").Len()
	warns := logs.FilterLevelExact(zap.WarnLevel).Filter(func(e observer.LoggedEntry) bool {
		return !strings.Contains(e.Message, "no session yet")
	}).Len()
	if nat != 1 || warns != 1 {
		t.Fatalf("said the NAT %d times, %d WARNs; want 1 WARN", nat, warns)
	}
	cancel()
	<-done
}
