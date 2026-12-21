package proxy

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestEndReplaySession_ClearsSessionMocksDNSAndClosesBootConns verifies that
// Proxy.EndReplaySession returns a MODE_TEST proxy to the exact fresh-pod
// no-session state:
//   - GetSession() becomes nil and getMockManager() becomes nil;
//   - DNS cache entries and Pass-1 DNS mocks are purged;
//   - pending mock errors and per-worker scopes are cleared;
//   - an incoming connection after EndReplaySession closes immediately under
//     serveWithoutSession (noSessionClose), never dialing upstream and never
//     invoking BeforeServing;
//   - a subsequent Mock() allocates a fresh MockManager cleanly with setGen=0.
func TestEndReplaySession_ClearsSessionMocksDNSAndClosesBootConns(t *testing.T) {
	addr, accepted, _ := echoUpstream(t)
	cfg := config.New()
	cfg.Agent.Mode = models.MODE_TEST
	p := New(zap.NewNop(), fakeDestInfo{dest: ipv4Dest(t, addr)}, cfg)
	p.nsswitchData = []byte("hosts: files dns\n")

	// Arm a Pass-1 replay session with a MockManager, a DNS mock, a cached DNS
	// entry, a pending mock error, and a per-worker scope.
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetUnFilteredMocks([]*models.Mock{{
		Name: "pass1-dns-mock",
		Kind: models.DNS,
		Spec: models.MockSpec{
			DNSReq:  &models.DNSReq{Name: "pass1.example.internal.", Qtype: dns.TypeA},
			DNSResp: &models.DNSResp{Rcode: dns.RcodeSuccess, Answers: []string{"pass1.example.internal. 60 IN A 10.20.30.40"}},
		},
	}})
	mm.setGen.Store(7)
	p.setMockManager(mm)
	p.setSession(&agent.Session{Mode: models.MODE_TEST})

	cachedMsg := new(dns.Msg)
	cachedMsg.SetQuestion("pass1.example.internal.", dns.TypeA)
	p.dnsCache.Add(generateCacheKey("pass1.example.internal.", dns.TypeA), dnsCacheEntry{
		Msg:          cachedMsg,
		FromUpstream: true,
	})
	p.SetWorkerScope(42, []string{"mock-1"})
	p.pendingMockErrors.addBounded(errors.New("pass1-miss"), maxPendingMockErrors)
	p.setStaged.Store(5)
	p.noteSetStart(setStart{epoch: 5, reads: 1, set: 1})
	p.SeedRecordedDestinations([]*models.Mock{{
		Kind: models.MySQL,
		Spec: models.MockSpec{Metadata: map[string]string{"destAddr": "10.0.0.1:3306"}},
	}})
	rewrites := []models.EnvRewrite{{Key: "DB_HOST", Recorded: "old", Replayed: "new"}}
	p.envRewrites.Store(&rewrites)
	cls := func(*models.MockMismatchReport) string { return "bg-rule" }
	p.bgMissClassifier.Store(&cls)
	p.totalMissed.Store(3)

	// Sanity check Pass-1 state is live before EndReplaySession.
	if p.GetSession() == nil {
		t.Fatal("expected active session before EndReplaySession")
	}
	if p.getMockManager() == nil {
		t.Fatal("expected active MockManager before EndReplaySession")
	}
	if _, ok := p.dnsCache.Get(generateCacheKey("pass1.example.internal.", dns.TypeA)); !ok {
		t.Fatal("expected DNS cache entry before EndReplaySession")
	}
	if _, found, err := p.getMockedDNSResponse(dns.Question{Name: "pass1.example.internal.", Qtype: dns.TypeA}); err != nil || !found {
		t.Fatalf("expected Pass-1 DNS mock before EndReplaySession, got found=%v err=%v", found, err)
	}

	// End the Pass-1 replay session (simulating in-place app container exit).
	p.EndReplaySession()

	if p.GetSession() != nil {
		t.Fatal("GetSession() must be nil after EndReplaySession")
	}
	if p.getMockManager() != nil {
		t.Fatal("getMockManager() must be nil after EndReplaySession")
	}
	if _, ok := p.dnsCache.Get(generateCacheKey("pass1.example.internal.", dns.TypeA)); ok {
		t.Fatal("DNS cache entry leaked across EndReplaySession")
	}
	if _, found, err := p.getMockedDNSResponse(dns.Question{Name: "pass1.example.internal.", Qtype: dns.TypeA}); err != nil || found {
		t.Fatalf("Pass-1 DNS mock leaked after EndReplaySession: found=%v err=%v", found, err)
	}
	if errs := p.pendingMockErrors.drain(); len(errs) != 0 {
		t.Fatalf("pendingMockErrors leaked across EndReplaySession: %v", errs)
	}
	if p.setStaged.Load() != 0 {
		t.Fatalf("missWindow.setStaged = %d, want 0", p.setStaged.Load())
	}
	p.startsMu.Lock()
	startsLen := len(p.starts)
	p.startsMu.Unlock()
	if startsLen != 0 {
		t.Fatalf("missWindow.starts len = %d, want 0", startsLen)
	}
	if len(p.seededDestinations()) != 0 {
		t.Fatalf("seededDestinations leaked across EndReplaySession: %d", len(p.seededDestinations()))
	}
	if p.envRewrites.Load() != nil {
		t.Fatal("envRewrites leaked across EndReplaySession")
	}
	if p.bgMissClassifier.Load() != nil {
		t.Fatal("bgMissClassifier leaked across EndReplaySession")
	}
	if p.totalMissed.Load() != 0 {
		t.Fatalf("totalMissed = %d, want 0", p.totalMissed.Load())
	}

	// Verify BeforeServing is NOT invoked and upstream is NOT dialled when a
	// newly restarted Pass-2 app connects before k8s-proxy stages Pass 2.
	origBefore := BeforeServing
	var beforeCalled atomic.Bool
	BeforeServing = func(Process, uint32, uint64, func() error) {
		beforeCalled.Store(true)
	}
	t.Cleanup(func() { BeforeServing = origBefore })

	app, src := acceptedConn(t)
	done := make(chan error, 1)
	go func() { done <- p.handleConnection(context.Background(), src) }()

	if err := awaitEvent(t, done, "handleConnection returning after noSessionClose"); err != nil {
		t.Fatalf("handleConnection after EndReplaySession: %v", err)
	}
	if err := awaitEvent(t, readErr(app), "app connection closed by noSessionClose"); !errors.Is(err, io.EOF) && err == nil {
		t.Fatalf("expected closed connection, got err=%v", err)
	}
	select {
	case c := <-accepted:
		_ = c.Close()
		t.Fatal("upstream must not be dialled in MODE_TEST after EndReplaySession")
	case <-time.After(50 * time.Millisecond):
	}
	if beforeCalled.Load() {
		t.Fatal("BeforeServing must not run while no session is active after EndReplaySession")
	}

	// Verify a fresh Pass-2 Mock() allocates a brand-new MockManager cleanly.
	if err := p.Mock(context.Background(), models.OutgoingOptions{Mocking: true, StartsTestSet: true}); err != nil {
		t.Fatalf("Pass-2 Mock() failed after EndReplaySession: %v", err)
	}
	t.Cleanup(func() { p.setMockManager(nil) })

	if p.GetSession() == nil {
		t.Fatal("expected active session after Pass-2 Mock()")
	}
	newMM := p.getMockManager()
	if newMM == nil {
		t.Fatal("expected fresh MockManager after Pass-2 Mock()")
	}
	if newMM == mm {
		t.Fatal("Pass-2 Mock() reused Pass-1 MockManager instead of allocating a fresh one")
	}
	if got := newMM.setGen.Load(); got != 1 {
		t.Fatalf("fresh Pass-2 MockManager setGen = %d, want 1 (fresh manager, not Pass-1 setGen=7)", got)
	}
}
