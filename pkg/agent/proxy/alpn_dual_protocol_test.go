package proxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent"
	pTls "go.keploy.io/server/v3/pkg/agent/proxy/tls"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func dualProtocolTLSClient(conn net.Conn, sni string, protos []string) *tls.Conn {
	return tls.Client(conn, &tls.Config{
		ServerName:         sni,
		NextProtos:         protos,
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			roots := x509.NewCertPool()
			if !roots.AppendCertsFromPEM(pTls.ActiveCACertPEM()) {
				return errors.New("no MITM CA for this run")
			}
			leaf := cs.PeerCertificates[0]
			if _, err := leaf.Verify(x509.VerifyOptions{DNSName: sni, Roots: roots}); err != nil {
				return fmt.Errorf("leaf CN %q: %w", leaf.Subject.CommonName, err)
			}
			return nil
		},
	})
}

// TestReplayOffersH2_DualProtocolKnowingNotServing verifies the ALPN offer for
// a dual-protocol destination (one present in both the HTTP/2 and HTTP/1
// destination lists, such as a secrets service speaking HTTP/2 for token/capability RPCs
// and HTTP/1.1 for /v1/sys/health liveness probes):
//   - Protocol knowledge is KNOWING, not SERVING: at app start (even when
//     later-pause recordings are hidden from serving), between tests (pause),
//     and in an open test that does not directly own recordings of this host,
//     a dual-protocol host offers h2 and is never downgraded by a background
//     or concurrent HTTP/1 recording.
//   - When an open test directly owns recordings of the dual-protocol host,
//     its own recordings decide:
//   - only HTTP/1 -> http/1.1 (even after already answered, so retries stay
//     on http/1.1),
//   - only HTTP/2 -> h2,
//   - both -> the protocol it still has unanswered (h2 if H2 is still
//     unanswered, http/1.1 if only H1 is still unanswered).
//   - An HTTP/1-only client (advertising only ["http/1.1"]) at the same dual
//     host still negotiates http/1.1, and a gRPC client (advertising ["h2"])
//     still negotiates h2 even during an open test owning HTTP/1.
//   - Single-protocol hosts (HTTP/2-only and HTTP/1-only) stay unchanged.
func TestReplayOffersH2_DualProtocolKnowingNotServing(t *testing.T) {
	const (
		dualHost = "secrets.example.internal"
		dualPort = uint32(8200)
		dualAuth = "secrets.example.internal:8200"
		dualIP   = "10.0.8.29"
		h2Host   = "stripe.example.com"
		h1Host   = "legacy.example.com"
		otherURL = "https://other.example.com:8200/ping"
	)

	base := time.Date(2026, 12, 27, 13, 22, 40, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base.Add(60 * time.Second), End: base.Add(70 * time.Second)},
		{TestCase: "test-2", Start: base.Add(120 * time.Second), End: base.Add(130 * time.Second)},
	}

	mkH1 := func(name, hostPort, path string, at time.Time, lt models.Lifetime) *models.Mock {
		m := h1MockForTest(name, hostPort, "https://"+hostPort+path)
		if m.Spec.Metadata == nil {
			m.Spec.Metadata = map[string]string{}
		}
		m.Spec.Metadata["tls"] = "true"
		m.Spec.ReqTimestampMock = at
		m.Spec.ResTimestampMock = at.Add(time.Millisecond)
		m.TestModeInfo.Lifetime = lt
		return m
	}
	mkH2 := func(name, auth string, at time.Time, lt models.Lifetime) *models.Mock {
		m := h2MockForTest(name, auth)
		m.Spec.ReqTimestampMock = at
		m.Spec.ResTimestampMock = at.Add(time.Millisecond)
		m.TestModeInfo.Lifetime = lt
		return m
	}

	// Build a full dual-protocol set mimicking a host with background HTTP/1
	// health probes and HTTP/2 RPCs:
	// - Pause-0 background HTTP/1 health probe (before test-1)
	// - Pause-1 later-pause HTTP/2 capability audit (after test-1, hidden from
	//   serving at app start by isLaterPauseAtAppStart)
	// - test-1 owned HTTP/2 token lookup
	// - H2-only and H1-only control hosts on the same port 8200
	newDualProxy := func(t *testing.T, seedBoth bool) (*Proxy, *MockManager, []*models.Mock) {
		t.Helper()
		bgH1Health := mkH1("mock-1555-health", dualAuth, "/v1/sys/health", base.Add(5*time.Second), models.LifetimePerTest)
		laterH2Caps := mkH2("mock-156-caps", dualAuth, base.Add(80*time.Second), models.LifetimePerTest)
		t1H2Pat := mkH2("mock-2611-pat", dualAuth, base.Add(62*time.Second), models.LifetimePerTest)
		h2Only := mkH2("mock-h2-only", h2Host+":8200", base.Add(85*time.Second), models.LifetimePerTest)
		h1Only := mkH1("mock-h1-only", h1Host+":8200", "/health", base.Add(5*time.Second), models.LifetimePerTest)
		all := []*models.Mock{bgH1Health, laterH2Caps, t1H2Pat, h2Only, h1Only}

		p := &Proxy{
			logger:     zap.NewNop(),
			DestInfo:   fakeDestInfo{dest: ipv4Dest(t, dualIP+":8200")},
			mysqlPorts: newMysqlPortRegistry(),
		}
		p.setSession(&agent.Session{
			Mode:            models.MODE_TEST,
			OutgoingOptions: models.OutgoingOptions{Mocking: true, DisableMysqlAutoDetect: true},
		})
		if seedBoth {
			p.SeedRecordedDestinations(SelectRecordedDestinations(all))
			p.SeedRecordedHTTP1Destinations(SelectRecordedHTTP1Destinations(all))
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow(all, nil, models.BaseTime, base.Add(time.Hour))
		poolNames := []string{bgH1Health.Name, laterH2Caps.Name, h2Only.Name, h1Only.Name}
		mm.StageExactBackground(models.RecordedWithS12Routing)
		mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		p.mockManager = mm
		return p, mm, all
	}

	// Helper to advance past test-1 and leave only the background HTTP/1 probe
	// (plus single-protocol controls) in the active background pool so no live
	// dual-host HTTP/2 mock remains in serving while recordedH2 and the staged
	// trees still know the host is dual-protocol.
	spendLaterH2 := func(t *testing.T, mm *MockManager, all []*models.Mock) {
		t.Helper()
		mm.ServeExactTest("test-1", []*models.Mock{all[2]})
		if !mm.DeleteFilteredMock(*all[2]) {
			t.Fatal("failed to consume test-1 H2 mock")
		}
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{all[0].Name, all[3].Name, all[4].Name}, nil)
		mm.ServeExactPool(models.PoolKeyNone, []string{all[0].Name, all[3].Name, all[4].Name})
		if mm.HasMocksByKind(models.HTTP2, func(mk *models.Mock) bool {
			return mk.Spec.HTTP2Req != nil && mk.Spec.HTTP2Req.Authority == dualAuth
		}) {
			t.Fatal("expected no live dual-host HTTP/2 mock after removing background H2 from active pool")
		}
	}

	// Row 1a & 1b: start (app start, seeded and unseeded full set) beside baseline.
	for _, seeded := range []bool{true, false} {
		label := "start_seeded"
		if !seeded {
			label = "start_unseeded_full_set"
		}
		t.Run(label, func(t *testing.T) {
			p, mm, _ := newDualProxy(t, seeded)
			if v := mm.exactView(); v == nil || !v.atAppStart {
				t.Fatalf("expected app-start view active, got %v", v)
			}
			// Even though Pause-1 mock-156-caps is hidden from SERVING at app
			// start while Pause-0 mock-1555-health is visible, KNOWING reads
			// the full set and keeps the dual host on h2.
			if !p.replayOffersH2("", dualHost, net.ParseIP(dualIP), dualPort) {
				t.Fatalf("%s: dual host downgraded to http/1.1 at app start by Pause-0 background HTTP/1 mock", label)
			}
			// Single-protocol controls stay unchanged.
			if !p.replayOffersH2("", h2Host, net.ParseIP(dualIP), dualPort) {
				t.Fatalf("%s: H2-only host downgraded to http/1.1", label)
			}
			if p.replayOffersH2("", h1Host, net.ParseIP(dualIP), dualPort) {
				t.Fatalf("%s: H1-only host upgraded to h2", label)
			}

			// Non-exact mode (SetMocksWithWindow, no app-start hiding): also offers h2.
			// (the released version's proxy ALPN check likewise checks live HTTP/2 first and offers h2.)
			pNonExact := &Proxy{
				logger:     zap.NewNop(),
				DestInfo:   fakeDestInfo{dest: ipv4Dest(t, dualIP+":8200")},
				mysqlPorts: newMysqlPortRegistry(),
			}
			pNonExact.setSession(&agent.Session{Mode: models.MODE_TEST, OutgoingOptions: models.OutgoingOptions{Mocking: true, DisableMysqlAutoDetect: true}})
			mmNonExact := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mmNonExact.Close)
			mmNonExact.SetMocksWithWindow(
				[]*models.Mock{
					mkH1("m1", dualAuth, "/v1/sys/health", base.Add(5*time.Second), models.LifetimePerTest),
					mkH2("m2", dualAuth, base.Add(80*time.Second), models.LifetimePerTest),
				},
				nil, models.BaseTime, base.Add(time.Hour),
			)
			pNonExact.mockManager = mmNonExact
			if !pNonExact.replayOffersH2("", dualHost, net.ParseIP(dualIP), dualPort) {
				t.Fatalf("%s: non-exact mode expected h2", label)
			}
		})
	}

	// Row 2: pause (between tests, after test-1 ran and closed; background HTTP/1
	// mock-1555 still present in pool, HTTP/2 mock spent or in another test).
	t.Run("pause_between_tests", func(t *testing.T) {
		p, mm, all := newDualProxy(t, true)
		bgH1, laterH2, t1H2 := all[0], all[1], all[2]
		mm.ServeExactTest("test-1", []*models.Mock{t1H2})
		mm.DeleteFilteredMock(*t1H2)
		// Return to pause between test-1 and test-2, and spend the only outside H2 mock.
		mm.ServeExactPool(models.PoolKeyNone, []string{bgH1.Name, laterH2.Name})
		mm.DeleteFilteredMock(*laterH2)

		if !p.replayOffersH2("", dualHost, net.ParseIP(dualIP), dualPort) {
			t.Fatal("pause: dual host downgraded to http/1.1 between tests by background HTTP/1 mock")
		}
		if p.replayOffersH2("", h1Host, net.ParseIP(dualIP), dualPort) {
			t.Fatal("pause: H1-only host upgraded to h2")
		}
	})

	// Row 3: open test owning ONLY HTTP/1 for the dual host:
	// - while a live background HTTP/2 recording (laterH2) is still served,
	//   HasMocksByKind(HTTP2) is true so replay offers h2;
	// - once no live HTTP/2 recording remains, replay offers http/1.1 both
	//   before AND after the test's own HTTP/1 mock is answered (retries stay
	//   on http/1.1).
	t.Run("test_with_own_http1_before_and_after_answered", func(t *testing.T) {
		p, mm, all := newDualProxy(t, true)
		ownH1 := mkH1("t2-own-h1", dualAuth, "/v1/sys/health", base.Add(122*time.Second), models.LifetimePerTest)
		mm.ServeExactTest("test-2", []*models.Mock{ownH1})

		// Background HTTP/2 recording is still live -> h2.
		if !p.replayOffersH2("", dualHost, net.ParseIP(dualIP), dualPort) {
			t.Fatal("open test with own HTTP/1 while background HTTP/2 is live must offer h2")
		}
		// Spend the background HTTP/2 recording, then re-open test-2 with own HTTP/1.
		spendLaterH2(t, mm, all)
		mm.ServeExactTest("test-2", []*models.Mock{ownH1})

		if p.replayOffersH2("", dualHost, net.ParseIP(dualIP), dualPort) {
			t.Fatal("open test with own HTTP/1 (unanswered, no live H2) must stay http/1.1")
		}
		// Consume the test's own HTTP/1 mock; retry must STILL stay on http/1.1.
		if !mm.DeleteFilteredMock(*ownH1) {
			t.Fatal("failed to consume test-2 own HTTP/1 mock")
		}
		if p.replayOffersH2("", dualHost, net.ParseIP(dualIP), dualPort) {
			t.Fatal("open test with own HTTP/1 (already answered) must stay http/1.1 for retries")
		}
	})

	// Row 3b: open test owning HTTP/1 plus a shared (v.cand) HTTP/2 recording
	// from overlapping tests. While the shared HTTP/2 recording is live
	// (unanswered and not taken by another test), replay must offer h2 (matching
	// the released version's proxy ALPN check); once answered or taken by another test, replay
	// offers http/1.1 for the owned HTTP/1 recording. Same rule when both H2 and
	// H1 are owned, owned H2 is answered, and a shared H2 remains live.
	t.Run("test_with_own_http1_and_shared_http2", func(t *testing.T) {
		negotiateDual := func(t *testing.T, p *Proxy) string {
			t.Helper()
			app, src := acceptedConn(t)
			done := make(chan error, 1)
			go func() { done <- p.handleConnection(context.Background(), src) }()
			client := dualProtocolTLSClient(app, dualHost, []string{"h2", "http/1.1"})
			if err := client.Handshake(); err != nil {
				t.Fatalf("dual-ALPN handshake failed: %v", err)
			}
			got := client.ConnectionState().NegotiatedProtocol
			_ = client.Close()
			_ = awaitEvent(t, done, "handleConnection returning after dual-ALPN client closed")
			return got
		}

		// Subcase (a) & (b): shared H2 unanswered -> h2; after answered -> http/1.1.
		p, mm, all := newDualProxy(t, true)
		// Spend background laterH2 so only the shared v.cand H2 mock can supply h2.
		spendLaterH2(t, mm, all)

		ownH1 := mkH1("t2-b1-own-h1", dualAuth, "/v1/sys/health", base.Add(122*time.Second), models.LifetimePerTest)
		sharedH2 := mkH2("t2-b1-shared-h2", dualAuth, base.Add(121*time.Second), models.LifetimePerTest)
		mm.ServeExactTestConcurrent("test-2", []*models.Mock{ownH1}, []*models.Mock{sharedH2})

		if !p.replayOffersH2("", dualHost, net.ParseIP(dualIP), dualPort) {
			t.Fatal("owned HTTP/1 + unanswered shared HTTP/2 must offer h2")
		}
		if got := negotiateDual(t, p); got != "h2" {
			t.Fatalf("owned HTTP/1 + unanswered shared HTTP/2 TLS negotiated %q, want h2", got)
		}

		if !mm.DeleteFilteredMock(*sharedH2) {
			t.Fatal("failed to consume shared HTTP/2 mock")
		}
		if p.replayOffersH2("", dualHost, net.ParseIP(dualIP), dualPort) {
			t.Fatal("owned HTTP/1 + answered shared HTTP/2 must offer http/1.1")
		}
		if got := negotiateDual(t, p); got != "http/1.1" {
			t.Fatalf("owned HTTP/1 + answered shared HTTP/2 TLS negotiated %q, want http/1.1", got)
		}

		// Subcase (c): shared H2 taken by another test (test-1) -> http/1.1.
		p2, mm2, all2 := newDualProxy(t, true)
		spendLaterH2(t, mm2, all2)
		sharedByA := mkH2("overlap-shared-h2", dualAuth, base.Add(55*time.Second), models.LifetimePerTest)
		mm2.ServeExactTestConcurrent("test-1", nil, []*models.Mock{sharedByA})
		if !mm2.DeleteFilteredMock(*sharedByA) {
			t.Fatal("failed to let test-1 claim shared HTTP/2 mock")
		}
		ownH1B := mkH1("t2-b1-own-h1-taken", dualAuth, "/v1/sys/health", base.Add(122*time.Second), models.LifetimePerTest)
		mm2.ServeExactTestConcurrent("test-2", []*models.Mock{ownH1B}, []*models.Mock{sharedByA})
		if p2.replayOffersH2("", dualHost, net.ParseIP(dualIP), dualPort) {
			t.Fatal("owned HTTP/1 + shared HTTP/2 taken by other test must offer http/1.1")
		}
		if got := negotiateDual(t, p2); got != "http/1.1" {
			t.Fatalf("owned HTTP/1 + shared HTTP/2 taken by other test TLS negotiated %q, want http/1.1", got)
		}

		// Subcase (d): owns both (owned H2 answered, owned H1 unanswered) + live shared H2 -> h2,
		// then after shared H2 answered -> http/1.1.
		p3, mm3, all3 := newDualProxy(t, true)
		spendLaterH2(t, mm3, all3)
		ownH1Both := mkH1("t2-both-sh-h1", dualAuth, "/v1/sys/health", base.Add(122*time.Second), models.LifetimePerTest)
		ownH2Both := mkH2("t2-both-sh-h2", dualAuth, base.Add(121*time.Second), models.LifetimePerTest)
		sharedH2Both := mkH2("t2-both-cand-h2", dualAuth, base.Add(120*time.Second), models.LifetimePerTest)
		mm3.ServeExactTestConcurrent("test-2", []*models.Mock{ownH1Both, ownH2Both}, []*models.Mock{sharedH2Both})
		if !mm3.DeleteFilteredMock(*ownH2Both) {
			t.Fatal("failed to consume own H2 mock")
		}
		if !p3.replayOffersH2("", dualHost, net.ParseIP(dualIP), dualPort) {
			t.Fatal("owned H2 answered + owned H1 unanswered + live shared H2 must offer h2")
		}
		if !mm3.DeleteFilteredMock(*sharedH2Both) {
			t.Fatal("failed to consume shared H2 mock")
		}
		if p3.replayOffersH2("", dualHost, net.ParseIP(dualIP), dualPort) {
			t.Fatal("owned H2 and shared H2 both answered + owned H1 unanswered must offer http/1.1")
		}
	})

	// Row 4: open test owning ONLY HTTP/2 for the dual host (before AND after answered).
	t.Run("test_with_own_http2_before_and_after_answered", func(t *testing.T) {
		p, mm, _ := newDualProxy(t, true)
		ownH2 := mkH2("t2-own-h2", dualAuth, base.Add(122*time.Second), models.LifetimePerTest)
		mm.ServeExactTest("test-2", []*models.Mock{ownH2})

		if !p.replayOffersH2("", dualHost, net.ParseIP(dualIP), dualPort) {
			t.Fatal("open test with own HTTP/2 (unanswered) must offer h2")
		}
		if !mm.DeleteFilteredMock(*ownH2) {
			t.Fatal("failed to consume test-2 own HTTP/2 mock")
		}
		if !p.replayOffersH2("", dualHost, net.ParseIP(dualIP), dualPort) {
			t.Fatal("open test with own HTTP/2 (already answered) must stay h2")
		}
	})

	// Row 5: open test owning BOTH HTTP/1 and HTTP/2 for the dual host:
	// decides by whichever it still has unanswered (once background HTTP/2 is spent).
	t.Run("test_with_own_both_decides_by_unanswered", func(t *testing.T) {
		p, mm, all := newDualProxy(t, true)
		spendLaterH2(t, mm, all)
		ownH1 := mkH1("t2-both-h1", dualAuth, "/v1/sys/health", base.Add(121*time.Second), models.LifetimePerTest)
		ownH2 := mkH2("t2-both-h2", dualAuth, base.Add(122*time.Second), models.LifetimePerTest)
		mm.ServeExactTest("test-2", []*models.Mock{ownH1, ownH2})

		// Both unanswered -> h2.
		if !p.replayOffersH2("", dualHost, net.ParseIP(dualIP), dualPort) {
			t.Fatal("both unanswered: want h2")
		}
		// Consume H2, H1 still unanswered -> http/1.1.
		if !mm.DeleteFilteredMock(*ownH2) {
			t.Fatal("failed to consume own H2")
		}
		if p.replayOffersH2("", dualHost, net.ParseIP(dualIP), dualPort) {
			t.Fatal("H2 answered, H1 still unanswered: want http/1.1")
		}
		// Consume H1 too -> both answered -> h2.
		if !mm.DeleteFilteredMock(*ownH1) {
			t.Fatal("failed to consume own H1")
		}
		if !p.replayOffersH2("", dualHost, net.ParseIP(dualIP), dualPort) {
			t.Fatal("both answered: want h2")
		}

		// Reverse order: consume H1 first, H2 still unanswered -> h2.
		ownH1b := mkH1("t2-both-h1b", dualAuth, "/v1/sys/health", base.Add(123*time.Second), models.LifetimePerTest)
		ownH2b := mkH2("t2-both-h2b", dualAuth, base.Add(124*time.Second), models.LifetimePerTest)
		mm.ServeExactTest("test-2", []*models.Mock{ownH1b, ownH2b})
		if !mm.DeleteFilteredMock(*ownH1b) {
			t.Fatal("failed to consume own H1b")
		}
		if !p.replayOffersH2("", dualHost, net.ParseIP(dualIP), dualPort) {
			t.Fatal("H1 answered, H2 still unanswered: want h2")
		}
	})

	// Row 6: open test without this host (test owns unrelated mock, background
	// HTTP/1 mock-1555 exists in pool, background HTTP/2 mock already spent,
	// AND a Concurrent straddling HTTP/1 candidate may sit in v.cand).
	t.Run("test_without_this_host_ignores_bg_and_concurrent_http1", func(t *testing.T) {
		p, mm, all := newDualProxy(t, true)
		unrelatedOwn := h1MockForTest("t2-unrelated", "other.example.com:8200", otherURL)
		concurrentH1 := mkH1("concurrent-health", dualAuth, "/v1/sys/health", base.Add(119*time.Second), models.LifetimePerTest)
		// Spend the outside HTTP/2 mock first so no live HTTP/2 mock remains in
		// the background pool while the open test runs.
		spendLaterH2(t, mm, all)
		mm.ServeExactTestConcurrent("test-2", []*models.Mock{unrelatedOwn}, []*models.Mock{concurrentH1})

		if !p.replayOffersH2("", dualHost, net.ParseIP(dualIP), dualPort) {
			t.Fatal("open test without this host must offer h2 and ignore background/concurrent HTTP/1 mocks")
		}
		if p.replayOffersH2("", h1Host, net.ParseIP(dualIP), dualPort) {
			t.Fatal("H1-only host must still stay http/1.1")
		}
	})

	// Row 7: HTTP/1-only client dialing the dual host over real TLS MITM
	// still negotiates http/1.1 even when replayOffersH2 returns true.
	t.Run("http1_only_client_at_dual_host", func(t *testing.T) {
		p, _, _ := newDualProxy(t, true)
		app, src := acceptedConn(t)
		done := make(chan error, 1)
		go func() { done <- p.handleConnection(context.Background(), src) }()

		client := dualProtocolTLSClient(app, dualHost, []string{"http/1.1"})
		if err := client.Handshake(); err != nil {
			t.Fatalf("http/1.1-only handshake failed: %v", err)
		}
		if got := client.ConnectionState().NegotiatedProtocol; got != "http/1.1" {
			t.Fatalf("http/1.1-only client negotiated %q, want http/1.1", got)
		}
		_ = client.Close()
		_ = awaitEvent(t, done, "handleConnection returning after http/1.1-only client closed")
	})

	// Row 8: gRPC client (NextProtos: ["h2"]) AND dual-ALPN client at a dual host.
	t.Run("grpc_at_dual_host", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			protos []string
			setup  func(mm *MockManager)
		}{
			{
				name:   "grpc_h2_only_at_start",
				protos: []string{"h2"},
				setup:  func(*MockManager) {},
			},
			{
				name:   "grpc_h2_only_during_own_http1_test",
				protos: []string{"h2"},
				setup: func(mm *MockManager) {
					ownH1 := mkH1("t2-h1-grpc", dualAuth, "/v1/sys/health", base.Add(122*time.Second), models.LifetimePerTest)
					mm.ServeExactTest("test-2", []*models.Mock{ownH1})
				},
			},
			{
				name:   "dual_alpn_client_at_start",
				protos: []string{"h2", "http/1.1"},
				setup:  func(*MockManager) {},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p, mm, _ := newDualProxy(t, true)
				tc.setup(mm)
				app, src := acceptedConn(t)
				done := make(chan error, 1)
				go func() { done <- p.handleConnection(context.Background(), src) }()

				client := dualProtocolTLSClient(app, dualHost, tc.protos)
				if err := client.Handshake(); err != nil {
					t.Fatalf("%s handshake failed: %v", tc.name, err)
				}
				if got := client.ConnectionState().NegotiatedProtocol; got != "h2" {
					t.Fatalf("%s negotiated %q, want h2", tc.name, got)
				}
				_ = client.Close()
				_ = awaitEvent(t, done, "handleConnection returning after gRPC client closed")
			})
		}
	})

	// Row 9: IP-literal dual host (no SNI, no CONNECT host) + concurrent -race check.
	t.Run("ip_literal_dual_host_and_race", func(t *testing.T) {
		bgH1 := mkH1("ip-bg-h1", dualIP+":8200", "/v1/sys/health", base.Add(5*time.Second), models.LifetimePerTest)
		laterH2 := mkH2("ip-later-h2", dualIP+":8200", base.Add(80*time.Second), models.LifetimePerTest)
		all := []*models.Mock{bgH1, laterH2}
		p := &Proxy{
			logger:     zap.NewNop(),
			DestInfo:   fakeDestInfo{dest: ipv4Dest(t, dualIP+":8200")},
			mysqlPorts: newMysqlPortRegistry(),
		}
		p.setSession(&agent.Session{Mode: models.MODE_TEST, OutgoingOptions: models.OutgoingOptions{Mocking: true, DisableMysqlAutoDetect: true}})
		p.SeedRecordedDestinations(SelectRecordedDestinations(all))
		p.SeedRecordedHTTP1Destinations(SelectRecordedHTTP1Destinations(all))
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow(all, nil, models.BaseTime, base.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{bgH1.Name, laterH2.Name})
		p.mockManager = mm

		ip := net.ParseIP(dualIP)
		if !p.replayOffersH2("", "", ip, dualPort) {
			t.Fatal("IP-literal dual host at start must offer h2")
		}
		// Spend background laterH2 before opening test-2 with only HTTP/1.
		mm.ServeExactPool(models.PoolKeyNone, []string{bgH1.Name, laterH2.Name})
		mm.DeleteFilteredMock(*laterH2)
		ownH1 := mkH1("ip-own-h1", dualIP+":8200", "/v1/sys/health", base.Add(122*time.Second), models.LifetimePerTest)
		mm.ServeExactTest("test-2", []*models.Mock{ownH1})
		if p.replayOffersH2("", "", ip, dualPort) {
			t.Fatal("IP-literal dual host in open test owning only HTTP/1 must stay http/1.1")
		}
		mm.DeleteFilteredMock(*ownH1)
		if p.replayOffersH2("", "", ip, dualPort) {
			t.Fatal("IP-literal dual host in open test with answered HTTP/1 must stay http/1.1")
		}

		// Concurrent readers + concurrent view installs & consumes under -race.
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				mH1 := mkH1("ip-race-h1", dualIP+":8200", "/v1/sys/health", base.Add(122*time.Second), models.LifetimePerTest)
				mH2 := mkH2("ip-race-h2", dualIP+":8200", base.Add(121*time.Second), models.LifetimePerTest)
				mm.ServeExactTest("test-2", []*models.Mock{mH1, mH2})
				mm.DeleteFilteredMock(*mH2)
				mm.DeleteFilteredMock(*mH1)
			}
		}()
		for g := 0; g < 16; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 50; i++ {
					_ = p.replayOffersH2("", "", ip, dualPort)
				}
			}()
		}
		wg.Wait()
	})
}
