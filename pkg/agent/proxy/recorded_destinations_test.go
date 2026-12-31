package proxy

import (
	"context"
	"io"
	"net"
	"reflect"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/containerkey"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func destMock(kind models.Kind, meta map[string]string) *models.Mock {
	return &models.Mock{Kind: kind, Spec: models.MockSpec{Metadata: meta}}
}

// A recorded destination is what the seeded rules read: a MySQL mock's
// address, whether the test command started it and the recorded container it
// ran in (two mocks of one share a key; any of those that differs makes
// another), or an HTTP/2 mock's scheme and authority, whatever address it was
// dialled at. A mock of another kind, and one that names no destination, has
// none.
func TestDestinationKey_NamesWhatTheSeededRulesRead(t *testing.T) {
	base := destMock(models.MySQL, map[string]string{"destAddr": "172.19.0.3:6033"})
	same := destMock(models.MySQL, map[string]string{"destAddr": "172.19.0.3:6033", "type": "mocks"})
	if destinationKey(base) == "" || destinationKey(base) != destinationKey(same) {
		t.Fatalf("two mocks of one destination have keys %q and %q", destinationKey(base), destinationKey(same))
	}
	for name, m := range map[string]*models.Mock{
		"another address":   destMock(models.MySQL, map[string]string{"destAddr": "172.19.0.3:6034"}),
		"started by tests":  destMock(models.MySQL, map[string]string{"destAddr": "172.19.0.3:6033", "startedByTests": "true"}),
		"another container": destMock(models.MySQL, map[string]string{"destAddr": "172.19.0.3:6033", containerkey.MetadataKey: "db"}),
		"another instance":  destMock(models.MySQL, map[string]string{"destAddr": "172.19.0.3:6033", containerkey.InstanceKey: "i-2"}),
	} {
		if k := destinationKey(m); k == "" || k == destinationKey(base) {
			t.Errorf("%s: key %q, want another destination", name, k)
		}
	}
	h2 := func(authority string) *models.Mock {
		return &models.Mock{Kind: models.HTTP2, Spec: models.MockSpec{
			Metadata: map[string]string{"destAddr": "10.0.0.9:8443"},
			HTTP2Req: &models.HTTP2Req{Scheme: "https", Authority: authority},
		}}
	}
	if a, b := destinationKey(h2("api:8443")), destinationKey(h2("auth:8443")); a == "" || a == b {
		t.Fatalf("two HTTP/2 authorities behind one address have keys %q and %q; want one each", a, b)
	}
	for name, m := range map[string]*models.Mock{
		"an HTTP mock off the default MySQL ports": {Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{"destAddr": "10.0.0.2:80"}}},
		"an HTTP/2 mock, no authority":             {Kind: models.HTTP2, Spec: models.MockSpec{HTTP2Req: &models.HTTP2Req{Scheme: "https"}}},
		"no mock":                                  nil,
	} {
		if k := destinationKey(m); k != "" {
			t.Errorf("%s: key %q, want none", name, k)
		}
	}
}

// What a replay reads of a built-in default MySQL port (3306, 4000) is a
// destination too: a MySQL mock that names no address, which may be any default
// port's (one key for all of them), and any other dependency reached at a
// default port, wherever its mock names it (one key per port, whatever its
// kind or host).
func TestDestinationKey_NamesWhatADefaultPortHeld(t *testing.T) {
	if a, b := destinationKey(destMock(models.MySQL, map[string]string{})), destinationKey(destMock(models.MySQL, map[string]string{"type": "config"})); a == "" || a != b {
		t.Fatalf("MySQL mocks that name no address have keys %q and %q; want one, shared", a, b)
	}
	at4000 := map[string]*models.Mock{
		"HTTP, its Host":     httpMockTo("127.0.0.1:4000"),
		"HTTP, another host": httpMockTo("api.internal:4000"),
		"HTTP, its destAddr": httpMockAt("10.0.0.2:4000", "api.internal"),
		// destAddr is read before the Host: a virtual host naming
		// another port does not hide that the connection reached 4000.
		"HTTP, its destAddr, its Host naming another port": httpMockAt("10.0.0.2:4000", "api.internal:8080"),
		"gRPC, its :authority":                             grpcMockTo("orders:4000"),
		"HTTP/2, no authority":                             {Kind: models.HTTP2, Spec: models.MockSpec{Metadata: map[string]string{"destAddr": "10.0.0.2:4000"}, HTTP2Req: &models.HTTP2Req{Scheme: "http"}}},
		"generic, its destAddr":                            destMock(models.GENERIC, map[string]string{"destAddr": "10.0.0.2:4000"}),
	}
	want := destinationKey(httpMockTo("127.0.0.1:4000"))
	for name, m := range at4000 {
		if k := destinationKey(m); k == "" || k != want {
			t.Errorf("%s at 4000: key %q, want the port's %q", name, k, want)
		}
	}
	if k := destinationKey(httpMockTo("api:3306")); k == "" || k == want {
		t.Errorf("HTTP at 3306: key %q, want its own", k)
	}
	for name, m := range map[string]*models.Mock{
		"HTTP at 8080":                  {Kind: models.HTTP, Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Header: map[string]string{"Host": "api:8080"}}}},
		"HTTP whose Host names no port": {Kind: models.HTTP, Spec: models.MockSpec{HTTPReq: &models.HTTPReq{URL: "/x", Header: map[string]string{"Host": "api.internal"}}}},
		// destAddr is read before the Host: a Host claiming 4000 on a
		// connection that reached 8080 says nothing of 4000.
		"HTTP whose destAddr names 8080, its Host claiming 4000": httpMockAt("10.0.0.9:8080", "api.internal:4000"),
		"a DNS answer naming 4000":                               destMock(models.DNS, map[string]string{"destAddr": "10.0.0.2:4000"}),
		"a connection failure at 4000":                           destMock(models.ConnectionFailure, map[string]string{"destAddr": "10.0.0.2:4000"}),
	} {
		if k := destinationKey(m); k != "" {
			t.Errorf("%s: key %q, want none", name, k)
		}
	}
}

// The on-disk store keeps the first mock it holds of each recorded
// destination, in recorded order, with the switch on or off: two destinations
// on one port (b shares a's 6033) are both kept. Under the switch it also
// keeps the first mock of each port reached (reachedPortKey), which adds the
// mock of no known destination and none of the others: a-first is 6033's.
func TestLoadDestinations_KeepsTheFirstMockOfEachDestination(t *testing.T) {
	for _, c := range []struct {
		on   string
		want []string
	}{
		{"0", []string{"no-address", "a-first", "b"}},
		{"1", []string{"no-address", "a-first", "b"}},
	} {
		t.Run("KEPLOY_PROVEN="+c.on, func(t *testing.T) {
			t.Setenv(provenswitch.Env, c.on)
			s, err := NewDiskMocks(zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			at := func(name, addr string, sec int64) *models.Mock {
				m := perTestMockAt(name, sec)
				m.Kind = models.MySQL
				m.Spec.Metadata = map[string]string{"destAddr": addr}
				return m
			}
			for _, m := range []*models.Mock{
				at("a-late", "10.0.0.1:6033", 30), at("a-first", "10.0.0.1:6033", 10),
				at("b", "10.0.0.2:6033", 20), perTestMockAt("no-address", 5),
			} {
				if err := s.Add(m); err != nil {
					t.Fatal(err)
				}
			}
			got, err := s.LoadDestinations()
			if err != nil {
				t.Fatal(err)
			}
			var out []string
			for _, m := range got {
				out = append(out, m.Name)
			}
			if !reflect.DeepEqual(out, c.want) {
				t.Fatalf("destinations %v; want the first mock of each, in recorded order: %v", out, c.want)
			}
		})
	}
}

// Seeded destinations are what every staging derives the MySQL ports from,
// beside what it stages, whichever order the seed and a session's start come
// in: keploy test stores (and seeds) a set before its session starts
// (Proxy.Mock, which marks the MySQL ports stale), compose the other way
// round. A non-default MySQL port recorded only inside tests is then known
// while the app starts, and in its tests; over a second set, the second
// set's seed is, and the first set's port is not.
func TestSeededDestinationsAreKnownAtEveryStaging(t *testing.T) {
	mysqlAt := func(addr string) *models.Mock {
		return &models.Mock{Kind: models.MySQL, Spec: models.MockSpec{Metadata: map[string]string{"destAddr": addr}, ReqTimestampMock: time.Unix(100, 0)}}
	}
	ctx := context.Background()
	stage := func(p *Proxy) {
		t.Helper()
		if err := p.SetMocksWithWindow(ctx, nil, nil, models.BaseTime, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	session := func(p *Proxy) {
		t.Helper()
		if err := p.Mock(ctx, models.OutgoingOptions{}); err != nil {
			t.Fatalf("Mock: %v", err)
		}
	}
	for name, seededFirst := range map[string]bool{"seeded, then the session starts": true, "the session starts, then seeded": false} {
		t.Run(name, func(t *testing.T) {
			p := testProxy(t)
			for i, set := range []struct {
				seed       []*models.Mock
				known, not uint32
			}{
				{[]*models.Mock{mysqlAt("172.19.0.3:6033")}, 6033, 0},
				{[]*models.Mock{mysqlAt("172.19.0.4:6034")}, 6034, 6033},
			} {
				if seededFirst {
					p.SeedRecordedDestinations(set.seed)
					session(p)
				} else {
					session(p)
					p.SeedRecordedDestinations(set.seed)
				}
				stage(p)
				if !p.mysqlPorts.Has(set.known) {
					t.Fatalf("set %d: the seeded MySQL port %d is not known at the staging", i+1, set.known)
				}
				if err := p.SetMocksWithWindow(ctx, nil, nil, time.Unix(200, 0), time.Unix(201, 0)); err != nil {
					t.Fatal(err)
				}
				if !p.mysqlPorts.Has(set.known) {
					t.Fatalf("set %d: the seeded MySQL port %d is not known in a test", i+1, set.known)
				}
				if set.not != 0 && p.mysqlPorts.Has(set.not) {
					t.Fatalf("set %d: the previous set's port %d outlived its staging", i+1, set.not)
				}
			}
		})
	}
}

// A destination recorded speaking HTTP/2 is offered h2 while the app starts,
// before any of its mocks is staged, and across every test window of the set
// (whole-set HTTP/2 destination index), while unrecorded hosts and ports stay
// off h2. Through the replay's own calls, per set: Mock (the session, which
// reuses the manager and resets it for the set) and the store's seed, in
// either order, then the staging and a test. The next store's seed replaces
// the previous one.
func TestASeededHTTP2DestinationIsOfferedH2WhileTheAppStarts(t *testing.T) {
	h2At := func(authority string, at int64) []*models.Mock {
		return []*models.Mock{{Kind: models.HTTP2, Spec: models.MockSpec{
			HTTP2Req: &models.HTTP2Req{Scheme: "https", Authority: authority}, ReqTimestampMock: time.Unix(at, 0)}}}
	}
	ctx := context.Background()
	for name, seededFirst := range map[string]bool{"seeded, then the session starts": true, "the session starts, then seeded": false} {
		t.Run(name, func(t *testing.T) {
			p := testProxy(t)
			for i, set := range []struct {
				seed       []*models.Mock
				host, prev string
				test       time.Time
			}{
				{h2At("api.example:8443", 100), "api.example", "", time.Unix(200, 0)},
				{h2At("next.example:8443", 300), "next.example", "api.example", time.Unix(400, 0)},
			} {
				session := func() {
					t.Helper()
					if err := p.Mock(ctx, models.OutgoingOptions{}); err != nil {
						t.Fatalf("Mock: %v", err)
					}
				}
				if seededFirst {
					p.SeedRecordedDestinations(set.seed)
					session()
				} else {
					session()
					p.SeedRecordedDestinations(set.seed)
				}
				if err := p.SetMocksWithWindow(ctx, nil, nil, models.BaseTime, time.Now()); err != nil {
					t.Fatal(err)
				}
				if !p.replayTargetHasHTTP2Mock(set.host, 8443) {
					t.Fatalf("set %d: while the app starts, a destination recorded speaking HTTP/2 is not offered h2", i+1)
				}
				if p.replayTargetHasHTTP2Mock("other.example", 8443) || p.replayTargetHasHTTP2Mock(set.host, 9443) {
					t.Fatalf("set %d: another destination is offered h2", i+1)
				}
				if set.prev != "" && p.replayTargetHasHTTP2Mock(set.prev, 8443) {
					t.Fatalf("set %d: the previous store's HTTP/2 destination outlived the next store", i+1)
				}
				if err := p.SetMocksWithWindow(ctx, nil, nil, set.test, set.test.Add(time.Second)); err != nil {
					t.Fatal(err)
				}
				if !p.replayTargetHasHTTP2Mock(set.host, 8443) {
					t.Fatalf("set %d: in a test whose window holds no HTTP/2 mock of the destination, the whole-set HTTP/2 index must still offer h2", i+1)
				}
				if p.replayTargetHasHTTP2Mock("other.example", 8443) || p.replayTargetHasHTTP2Mock(set.host, 9443) {
					t.Fatalf("set %d: in a test window, another destination was wrongly offered h2", i+1)
				}
			}
		})
	}
}

// Under exact serving (KEPLOY_PROVEN) a test's own mocks live only in the open
// view, never in the staged trees. A TLS destination whose HTTP/2 mocks are
// seeded from the whole set is offered h2 while the app starts, during test-1,
// and during later tests whose own views hold no HTTP/2 mock of that host,
// while unrecorded hosts and ports stay off h2. Without a seed, a staged one
// the open view hides (the pool's, recorded between tests) offers h2 only
// while the view shows it.
func TestUnderExactServingTheOpenTestsHTTP2MocksOfferH2(t *testing.T) {
	ctx := context.Background()
	h2 := func(name string, at int64) *models.Mock {
		return &models.Mock{Name: name, Kind: models.HTTP2, Spec: models.MockSpec{
			HTTP2Req: &models.HTTP2Req{Scheme: "https", Authority: "api.example:8443"}, ReqTimestampMock: time.Unix(at, 0)}}
	}
	plain := &models.Mock{Name: "plain", Kind: models.HTTP}
	start := func(t *testing.T, seed, staged []*models.Mock) (*Proxy, *MockManager) {
		t.Helper()
		p := testProxy(t)
		p.SeedRecordedDestinations(seed)
		if err := p.Mock(ctx, models.OutgoingOptions{}); err != nil {
			t.Fatalf("Mock: %v", err)
		}
		if err := p.SetMocksWithWindow(ctx, staged, nil, models.BaseTime, time.Now()); err != nil {
			t.Fatal(err)
		}
		return p, p.getMockManager()
	}

	t.Run("the open test's own", func(t *testing.T) {
		own1 := h2("h2-test-1", 200)
		p, mm := start(t, []*models.Mock{own1}, nil)
		mm.ServeExactPool("-", nil)
		if !p.replayTargetHasHTTP2Mock("api.example", 8443) {
			t.Fatal("while the app starts, a destination recorded speaking HTTP/2 is not offered h2")
		}
		mm.ServeExactTest("test-1", []*models.Mock{own1})
		if !p.replayTargetHasHTTP2Mock("api.example", 8443) {
			t.Fatal("test-1 owns an HTTP/2 mock of the destination, and a connection it opens is offered http/1.1")
		}
		if p.replayTargetHasHTTP2Mock("api.example", 9443) {
			t.Fatal("another destination is offered h2")
		}
		mm.ServeExactTest("test-2", []*models.Mock{plain})
		if !p.replayTargetHasHTTP2Mock("api.example", 8443) {
			t.Fatal("test-2 owns no HTTP/2 mock of api.example, and whole-set HTTP/2 index failed to keep offering h2")
		}
		if p.replayTargetHasHTTP2Mock("never-h2.example", 8443) || p.replayTargetHasHTTP2Mock("api.example", 9443) {
			t.Fatal("an unrecorded host or port was wrongly offered h2 during test-2")
		}
	})
	t.Run("a staged one the view hides", func(t *testing.T) {
		pool := h2("h2-pool", 400)
		p, mm := start(t, nil, []*models.Mock{pool})
		mm.ServeExactPool("k", []string{pool.Name})
		if !p.replayTargetHasHTTP2Mock("api.example", 8443) {
			t.Fatal("between tests the view serves the pool's HTTP/2 mock, and its destination is not offered h2")
		}
		mm.ServeExactTest("test-2", []*models.Mock{plain})
		if p.replayTargetHasHTTP2Mock("api.example", 8443) {
			t.Fatal("test-2's view hides the pool's HTTP/2 mock, and its destination is offered h2 from the staged trees")
		}
	})
}

// Under the proven switch a set's staging reads only what was recorded before
// its first test, and a test's own mocks reach the proxy as the test opens,
// which derives nothing (ServeExactTest). What a built-in default MySQL port
// held is then known only from the on-disk store's seed: an HTTP or gRPC
// service the app called on 4000 only inside its tests replays on its client's
// bytes, not greeted as MySQL, from the app's start on, whichever of the seed
// and the session comes first. MySQL recorded there (TiDB), or a MySQL mock
// that names no address, keeps the port MySQL, and each set's seed replaces
// the previous one's.
func TestASeededDefaultPortDestinationDecidesItsReplay(t *testing.T) {
	inTest := func(name string, m *models.Mock) *models.Mock {
		m.Name = name
		m.Spec.ReqTimestampMock = time.Unix(100, 0).UTC()
		m.Spec.ResTimestampMock = m.Spec.ReqTimestampMock.Add(time.Millisecond)
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		return m
	}
	ctx := context.Background()
	const request = "GET /session HTTP/1.1\r\nHost: 127.0.0.1:4000\r\n\r\n"
	for name, seededFirst := range map[string]bool{"seeded, then the session starts": true, "the session starts, then seeded": false} {
		t.Run(name, func(t *testing.T) {
			p := testProxy(t)
			for i, set := range []struct {
				recorded []*models.Mock
				isMySQL  bool
				reason   string
			}{
				{[]*models.Mock{inTest("login", httpMockTo("127.0.0.1:4000"))}, false, "recorded-not-mysql"},
				{[]*models.Mock{inTest("tidb", mysqlMockAt("tidb:4000"))}, true, "known-port"},
				{[]*models.Mock{inTest("orders", grpcMockTo("orders:4000"))}, false, "recorded-not-mysql"},
				// Every mock keploy records names the address its
				// connection reached, read before its Host: a Host
				// naming no port, or another port, still says 4000,
				// and a Host claiming 4000 on a connection to 8080
				// says nothing of it.
				{[]*models.Mock{inTest("login", httpMockAt("127.0.0.1:4000", "api.internal"))}, false, "recorded-not-mysql"},
				{[]*models.Mock{inTest("login", httpMockAt("127.0.0.1:4000", "api.internal:8080"))}, false, "recorded-not-mysql"},
				{[]*models.Mock{inTest("login", httpMockAt("10.0.0.9:8080", "api.internal:4000"))}, true, "default-port"},
				{[]*models.Mock{inTest("login", httpMockTo("127.0.0.1:4000")), inTest("old-mysql", mysqlMockAt(""))}, true, "default-port"},
				{nil, true, "default-port"},
			} {
				s, err := NewDiskMocks(zap.NewNop())
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = s.Close() })
				for _, m := range set.recorded {
					if err := s.Add(m); err != nil {
						t.Fatal(err)
					}
				}
				seed, err := s.LoadDestinations()
				if err != nil {
					t.Fatal(err)
				}
				if seededFirst {
					p.SeedRecordedDestinations(seed)
				}
				if err := p.Mock(ctx, models.OutgoingOptions{}); err != nil {
					t.Fatalf("Mock: %v", err)
				}
				if !seededFirst {
					p.SeedRecordedDestinations(seed)
				}
				// The set's staging: nothing recorded before its first test.
				if err := p.SetMocksWithWindow(ctx, nil, nil, models.BaseTime, time.Now()); err != nil {
					t.Fatal(err)
				}
				app, srcConn := clientPair(t)
				if !set.isMySQL {
					if _, err := io.WriteString(app, request); err != nil {
						t.Fatal(err)
					}
				}
				r := awaitEvent(t, probeAsync(p, srcConn, "127.0.0.1:4000", 4000, models.MODE_TEST, models.OutgoingOptions{}), "the probe's verdict")
				if r.err != nil || r.probe.IsMySQL != set.isMySQL || r.probe.Reason != set.reason {
					t.Fatalf("set %d: IsMySQL=%v reason=%q err=%v, want %v/%s", i+1, r.probe.IsMySQL, r.probe.Reason, r.err, set.isMySQL, set.reason)
				}
			}
		})
	}
}

// Replay ALPN decides h2 vs HTTP/1 from the set's whole destination index
// across every phase (boot, unrelated test window, between tests, after the
// last test) in both KEPLOY_PROVEN modes, without offering h2 to HTTP/1-only
// hosts sharing the same port or hosts the set never spoke h2 with.
func TestReplayALPNWholeSetH2AndHTTP1OnlyDestinations(t *testing.T) {
	ctx := context.Background()
	h2Mock := func(name, auth string, at int64) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP2,
			Spec: models.MockSpec{
				HTTP2Req:         &models.HTTP2Req{Scheme: "https", Authority: auth, Method: models.Method("GET"), URL: "/v1/config"},
				ReqTimestampMock: time.Unix(at, 0).UTC(),
				ResTimestampMock: time.Unix(at+1, 0).UTC(),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
		}
	}
	h1Mock := func(name, host, urlStr string, at int64) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: urlStr, Header: map[string]string{"Host": host}},
				ReqTimestampMock: time.Unix(at, 0).UTC(),
				ResTimestampMock: time.Unix(at+1, 0).UTC(),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
		}
	}

	eachSwitchState(t, func(t *testing.T) {
		p := testProxy(t)
		set1H2 := h2Mock("cfg-h2", "config.example:8443", 300)
		set1H1SamePort := h1Mock("legacy-h1", "legacy.example:8443", "https://legacy.example:8443/health", 310)
		set1DualH2 := h2Mock("dual-h2", "dual.example:8443", 200)
		set1DualH1 := h1Mock("dual-h1", "dual.example:8443", "https://dual.example:8443/v1/items", 320)
		set1IPLitH1 := h1Mock("ip-h1", "10.0.0.5:8443", "https://10.0.0.5:8443/health", 330)
		set1IPLitH2 := h2Mock("ip-h2", "10.0.0.6:8443", 340)

		s, err := NewDiskMocks(zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		for _, m := range []*models.Mock{set1H2, set1H1SamePort, set1DualH2, set1DualH1, set1IPLitH1, set1IPLitH2} {
			if err := s.Add(m); err != nil {
				t.Fatal(err)
			}
		}
		dests, err := s.LoadDestinations()
		if err != nil {
			t.Fatal(err)
		}
		h1Dests, err := s.LoadHTTP1Destinations()
		if err != nil {
			t.Fatal(err)
		}
		p.SeedRecordedDestinations(dests)
		p.SeedRecordedHTTP1Destinations(h1Dests)
		if err := p.Mock(ctx, models.OutgoingOptions{}); err != nil {
			t.Fatalf("Mock: %v", err)
		}

		// Phase 1: before test 1 (boot).
		if err := p.SetMocksWithWindow(ctx, nil, nil, models.BaseTime, time.Now()); err != nil {
			t.Fatal(err)
		}
		if !p.replayOffersH2("", "config.example", nil, 8443) {
			t.Fatal("boot: host recorded speaking h2 inside a later test must be offered h2")
		}
		if p.replayOffersH2("", "legacy.example", nil, 8443) {
			t.Fatal("boot: HTTP/1-only host sharing port 8443 with an h2 host must stay HTTP/1")
		}
		if p.replayOffersH2("never-h2.example", "never-h2.example", nil, 8443) {
			t.Fatal("boot: unrecorded CONNECT host must not be offered h2")
		}
		if !p.replayOffersH2("", "never-recorded.example", nil, 8443) {
			t.Fatal("boot: unrecorded SNI host on a port with recorded h2 must keep boot port fallback even when another host spoke HTTP/1")
		}
		if p.replayOffersH2("", "", net.ParseIP("10.0.0.5"), 8443) {
			t.Fatal("boot: IP-literal client to HTTP/1-only destination must stay HTTP/1")
		}
		if p.replayOffersH2("", "", net.ParseIP("10.0.0.99"), 8443) || p.replayOffersH2("", "", nil, 8443) {
			t.Fatal("boot: unrecorded IP-literal or no-SNI client on a mixed port with HTTP/1 destinations must stay HTTP/1")
		}
		if !p.replayOffersH2("", "", net.ParseIP("10.0.0.6"), 8443) {
			t.Fatal("boot: IP-literal client to HTTP/2 destination must be offered h2")
		}
		if p.replayOffersH2("", "config.example", nil, 9443) {
			t.Fatal("boot: wrong port on an h2 host must not be offered h2")
		}

		// Phase 2: during test 1 (no config.example mocks in test 1's window).
		if err := p.SetMocksWithWindow(ctx, []*models.Mock{set1DualH1}, nil, time.Unix(315, 0).UTC(), time.Unix(325, 0).UTC()); err != nil {
			t.Fatal(err)
		}
		if !p.replayOffersH2("", "config.example", nil, 8443) {
			t.Fatal("in test 1: config.example recorded speaking h2 in the set must still be offered h2")
		}
		if p.replayOffersH2("", "legacy.example", nil, 8443) {
			t.Fatal("in test 1: HTTP/1-only host legacy.example on port 8443 must stay HTTP/1")
		}
		if p.replayOffersH2("", "dual.example", nil, 8443) {
			t.Fatal("in test 1: dual-protocol host whose open test owns an HTTP/1 mock must stay HTTP/1")
		}
		if p.replayOffersH2("", "", net.ParseIP("10.0.0.5"), 8443) {
			t.Fatal("in test 1: IP-literal client to HTTP/1-only destination 10.0.0.5:8443 must stay HTTP/1")
		}
		if !p.replayOffersH2("", "", net.ParseIP("10.0.0.6"), 8443) {
			t.Fatal("in test 1: IP-literal client to HTTP/2 destination 10.0.0.6:8443 must be offered h2")
		}
		if p.replayOffersH2("", "never-recorded.example", nil, 8443) {
			t.Fatal("in test 1: unrecorded SNI host must stay HTTP/1")
		}
		if p.replayOffersH2("", "", nil, 8443) {
			t.Fatal("in test 1: no-SNI no-IP client on mixed port must stay HTTP/1")
		}

		// Phase 3: after the last test (empty window / between tests).
		if err := p.SetMocksWithWindow(ctx, nil, nil, time.Unix(900, 0).UTC(), time.Unix(910, 0).UTC()); err != nil {
			t.Fatal(err)
		}
		if !p.replayOffersH2("", "config.example", nil, 8443) {
			t.Fatal("after last test: config.example must still be offered h2 from whole-set index")
		}
		if p.replayOffersH2("", "legacy.example", nil, 8443) {
			t.Fatal("after last test: HTTP/1-only host legacy.example must stay HTTP/1")
		}
		if p.replayOffersH2("", "", net.ParseIP("10.0.0.5"), 8443) {
			t.Fatal("after last test: IP-literal HTTP/1-only destination must stay HTTP/1")
		}

		// Phase 4: next test set replaces the index (config.example is now HTTP/1-only).
		set2H1 := h1Mock("cfg-h1", "config.example:8443", "https://config.example:8443/v1/settings", 1000)
		p.SeedRecordedDestinations(SelectRecordedDestinations([]*models.Mock{set2H1}))
		p.SeedRecordedHTTP1Destinations(SelectRecordedHTTP1Destinations([]*models.Mock{set2H1}))
		if p.replayOffersH2("", "config.example", nil, 8443) {
			t.Fatal("next set: HTTP/1-only host config.example inherited stale h2 from previous set")
		}

		// Phase 5: port specificity of recorded HTTP/1 index + unrecorded SNI
		// mid-set on an unambiguous h2-only port (no HTTP/1 recorded on :8443,
		// HTTP/1 recorded on :443 only).
		p2 := testProxy(t)
		h2OnlyPort := h2Mock("only-h2", "config.example:8443", 300)
		h1OtherPort := h1Mock("h1-443", "port-split.example:443", "https://port-split.example:443/health", 310)
		p2.SeedRecordedDestinations(SelectRecordedDestinations([]*models.Mock{h2OnlyPort, h1OtherPort}))
		p2.SeedRecordedHTTP1Destinations(SelectRecordedHTTP1Destinations([]*models.Mock{h2OnlyPort, h1OtherPort}))
		if err := p2.Mock(ctx, models.OutgoingOptions{}); err != nil {
			t.Fatalf("Mock: %v", err)
		}
		if !p2.recordedH1.has("port-split.example", 443) {
			t.Fatal("recordedH1 must match port-split.example on its recorded port 443")
		}
		if p2.recordedH1.has("port-split.example", 8443) {
			t.Fatal("recordedH1 must stay port-specific and not match port-split.example on unrecorded port 8443")
		}
		if err := p2.SetMocksWithWindow(ctx, nil, nil, models.BaseTime, time.Now()); err != nil {
			t.Fatal(err)
		}
		// At boot on an unambiguous h2-only port, port-level fallback offers h2
		// to port-split.example:8443 (whose HTTP/1 recording was on :443 only)
		// and to an unrecorded SNI behind a load balancer.
		if !p2.replayOffersH2("", "port-split.example", nil, 8443) {
			t.Fatal("boot: host recorded HTTP/1 on :443 only must not suppress h2 port fallback on unambiguous :8443")
		}
		if !p2.replayOffersH2("", "never-recorded.example", nil, 8443) {
			t.Fatal("boot: unrecorded SNI on unambiguous h2-only port :8443 must allow boot port fallback")
		}
		// Mid-set with no live h2 mocks: recorded h2 host still gets h2, while
		// an unrecorded SNI or no-SNI client stays HTTP/1 (no mid-set whole-set
		// port-level fallback).
		if err := p2.SetMocksWithWindow(ctx, nil, nil, time.Unix(100, 0).UTC(), time.Unix(110, 0).UTC()); err != nil {
			t.Fatal(err)
		}
		if !p2.replayOffersH2("", "config.example", nil, 8443) {
			t.Fatal("mid-set: recorded h2 host config.example:8443 must still be offered h2")
		}
		if p2.replayOffersH2("", "never-recorded.example", nil, 8443) {
			t.Fatal("mid-set: unrecorded SNI host must not be offered h2 when open window has no live h2")
		}
		if p2.replayOffersH2("", "", nil, 8443) {
			t.Fatal("mid-set: no-SNI client must not be offered h2 when open window has no live h2")
		}

		// Phase 6: realistic recorded HTTP/1 shapes (Host without port, path-only
		// URL, recorder metadata with "tls":"true" only on TLS exchanges) and
		// load-balancer unrecorded SNI on :443.
		recordedH1Mock := func(name, host, urlStr string, tls bool, at int64) *models.Mock {
			meta := map[string]string{
				"name":      "Http",
				"type":      models.HTTPClient,
				"operation": "GET",
				"connID":    "0",
			}
			if tls {
				meta["tls"] = "true"
			}
			m := h1Mock(name, host, urlStr, at)
			m.Spec.Metadata = meta
			return m
		}
		h2At8443 := h2Mock("h2-8443", "config.example:8443", 300)
		h2At80 := &models.Mock{
			Name: "h2-80",
			Kind: models.HTTP2,
			Spec: models.MockSpec{
				HTTP2Req:         &models.HTTP2Req{Scheme: "http", Authority: "config.example:80", Method: models.Method("GET"), URL: "/v1/config"},
				ReqTimestampMock: time.Unix(306, 0).UTC(),
				ResTimestampMock: time.Unix(307, 0).UTC(),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
		}

		for _, tc := range []struct {
			name                  string
			h2Authority           string
			h1Host, h1Path        string
			h1TLS                 bool
			wantH1Port            uint32
			wantOtherDefaultPort  uint32
			wantIPLitBootOn443    bool
			wantIPLitBootOn80     bool
			wantH1HostStaysH1Port uint32
		}{
			{
				name:                  "plaintext_user_svc_with_scheme_default_h2",
				h2Authority:           "api-lb.example",
				h1Host:                "user-svc",
				h1Path:                "/health",
				h1TLS:                 false,
				wantH1Port:            80,
				wantOtherDefaultPort:  443,
				wantIPLitBootOn443:    true,
				wantIPLitBootOn80:     false,
				wantH1HostStaysH1Port: 80,
			},
			{
				name:                  "plaintext_user_svc_with_explicit_443_h2",
				h2Authority:           "api-lb.example:443",
				h1Host:                "user-svc",
				h1Path:                "/health",
				h1TLS:                 false,
				wantH1Port:            80,
				wantOtherDefaultPort:  443,
				wantIPLitBootOn443:    true,
				wantIPLitBootOn80:     false,
				wantH1HostStaysH1Port: 80,
			},
			{
				name:                  "tls_other_host_on_443",
				h2Authority:           "api-lb.example",
				h1Host:                "auth.example",
				h1Path:                "/token",
				h1TLS:                 true,
				wantH1Port:            443,
				wantOtherDefaultPort:  80,
				wantIPLitBootOn443:    false,
				wantIPLitBootOn80:     true,
				wantH1HostStaysH1Port: 443,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p3 := testProxy(t)
				lbH2 := h2Mock("lb-h2", tc.h2Authority, 300)
				recH1 := recordedH1Mock("rec-h1", tc.h1Host, tc.h1Path, tc.h1TLS, 310)
				all := []*models.Mock{lbH2, h2At8443, h2At80, recH1}
				s3, err := NewDiskMocks(zap.NewNop())
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = s3.Close() })
				for _, m := range all {
					if err := s3.Add(m); err != nil {
						t.Fatal(err)
					}
				}
				dests3, err := s3.LoadDestinations()
				if err != nil {
					t.Fatal(err)
				}
				h1Dests3, err := s3.LoadHTTP1Destinations()
				if err != nil {
					t.Fatal(err)
				}
				p3.SeedRecordedDestinations(dests3)
				p3.SeedRecordedHTTP1Destinations(h1Dests3)
				if err := p3.Mock(ctx, models.OutgoingOptions{}); err != nil {
					t.Fatalf("Mock: %v", err)
				}

				if !p3.recordedH1.has(tc.h1Host, tc.wantH1Port) {
					t.Fatalf("recordedH1 must index %s on port %d", tc.h1Host, tc.wantH1Port)
				}
				if tc.h1TLS {
					if p3.recordedH1.has(tc.h1Host, tc.wantOtherDefaultPort) || p3.recordedH1.hasAnyOnPort(tc.wantOtherDefaultPort) {
						t.Fatalf("recordedH1 must not index TLS host %s on port %d", tc.h1Host, tc.wantOtherDefaultPort)
					}
				} else {
					// Legacy portless HTTP/1 recordings without Metadata["tls"]
					// match both default ports 80 and 443 for that named host
					// (matching httpMockCalled pt==0), while hasAnyOnPort keeps
					// unrecorded IP-literal fallback on :443 unambiguous.
					if !p3.recordedH1.has(tc.h1Host, 443) {
						t.Fatalf("recordedH1 must match portless no-tls host %s on port 443", tc.h1Host)
					}
					if p3.recordedH1.hasAnyOnPort(tc.wantOtherDefaultPort) {
						t.Fatalf("recordedH1.hasAnyOnPort must not block port %d for portless no-tls host %s", tc.wantOtherDefaultPort, tc.h1Host)
					}
				}
				if p3.recordedH1.has(tc.h1Host, 8443) || p3.recordedH1.hasAnyOnPort(8443) {
					t.Fatalf("recordedH1 must not wildcard non-default port 8443 for %s", tc.h1Host)
				}

				// Boot with empty staging and boot with the set staged: unrecorded LB
				// SNI on :443 must get h2, named h1 host stays HTTP/1 on its port, and
				// IP-literal/no-SNI fallback obeys port ambiguity.
				for _, stage := range []struct {
					label string
					mocks []*models.Mock
				}{
					{"boot-empty-staging", nil},
					{"boot-staged", all},
				} {
					if err := p3.SetMocksWithWindow(ctx, stage.mocks, nil, models.BaseTime, time.Now()); err != nil {
						t.Fatal(err)
					}
					if !p3.replayOffersH2("", "edge.example", nil, 443) {
						t.Fatalf("%s: unrecorded LB SNI edge.example:443 must be offered h2 at boot", stage.label)
					}
					if !p3.replayOffersH2("", "api-lb.example", nil, 443) {
						t.Fatalf("%s: recorded h2 host api-lb.example:443 must be offered h2", stage.label)
					}
					if p3.replayOffersH2("", tc.h1Host, nil, tc.wantH1HostStaysH1Port) {
						t.Fatalf("%s: recorded HTTP/1 host %s:%d must stay HTTP/1", stage.label, tc.h1Host, tc.wantH1HostStaysH1Port)
					}
					if got := p3.replayOffersH2("", "", net.ParseIP("10.0.0.99"), 443); got != tc.wantIPLitBootOn443 {
						t.Fatalf("%s: unrecorded IP-literal on :443 = %v, want %v", stage.label, got, tc.wantIPLitBootOn443)
					}
					if got := p3.replayOffersH2("", "", nil, 443); got != tc.wantIPLitBootOn443 {
						t.Fatalf("%s: no-SNI no-IP on :443 = %v, want %v", stage.label, got, tc.wantIPLitBootOn443)
					}
					if got := p3.replayOffersH2("", "", net.ParseIP("10.0.0.99"), 80); got != tc.wantIPLitBootOn80 {
						t.Fatalf("%s: unrecorded IP-literal on :80 = %v, want %v", stage.label, got, tc.wantIPLitBootOn80)
					}
					if !p3.replayOffersH2("", "", net.ParseIP("10.0.0.99"), 8443) {
						t.Fatalf("%s: unrecorded IP-literal on unambiguous :8443 must get h2 at boot", stage.label)
					}
				}

				// Mid-set with no live h2 mocks: recorded h2 host still gets h2, while
				// unrecorded LB SNI and IP-literal clients stay HTTP/1.
				if err := p3.SetMocksWithWindow(ctx, nil, nil, time.Unix(100, 0).UTC(), time.Unix(110, 0).UTC()); err != nil {
					t.Fatal(err)
				}
				if p3.replayOffersH2("", "edge.example", nil, 443) {
					t.Fatal("mid-set: unrecorded LB SNI edge.example:443 must stay HTTP/1 when open window has no live h2")
				}
				if p3.replayOffersH2("", tc.h1Host, nil, tc.wantH1HostStaysH1Port) {
					t.Fatalf("mid-set: recorded HTTP/1 host %s:%d must stay HTTP/1", tc.h1Host, tc.wantH1HostStaysH1Port)
				}
				if p3.replayOffersH2("", "", net.ParseIP("10.0.0.99"), 443) {
					t.Fatal("mid-set: unrecorded IP-literal on :443 must stay HTTP/1")
				}
				if !p3.replayOffersH2("", "api-lb.example", nil, 443) {
					t.Fatal("mid-set: recorded h2 host api-lb.example:443 must still be offered h2")
				}
			})
		}
	})
}

// TestReplayOffersH2_LegacyPortlessHTTP1WithoutTLSMeta verifies legacy portless HTTP/1 ALPN classification:
//  1. Pre-meta["tls"] HTTP/1 recordings (portless Host, path-only URL, no tls
//     metadata) count as 80 or 443 in recordedH1 across both named-host and
//     IP-literal branches (start, open test, between tests) = http/1.1.
//  2. The same works end-to-end through DiskMocks.LoadDestinations +
//     DiskMocks.LoadHTTP1Destinations.
//  3. A host with plaintext HTTP/1 on port 80 and HTTP/2 on port 443 stays h2.
//  4. A dual-protocol host with real HTTP/2 on 443 and HTTP/1 stays h2 at
//     start/between tests, while an open test owning only HTTP/1 stays http/1.1.
func TestReplayOffersH2_LegacyPortlessHTTP1WithoutTLSMeta(t *testing.T) {
	ctx := context.Background()
	mkLegacyH1 := func(name, host, urlStr string, at int64) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"name":      "Http",
					"type":      models.HTTPClient,
					"operation": "GET",
				},
				HTTPReq: &models.HTTPReq{
					Method: models.Method("GET"),
					URL:    urlStr,
					Header: map[string]string{"Host": host},
				},
				HTTPResp:         &models.HTTPResp{StatusCode: 200},
				ReqTimestampMock: time.Unix(at, 0).UTC(),
				ResTimestampMock: time.Unix(at+1, 0).UTC(),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
		}
	}
	mkH2 := func(name, auth string, at int64) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP2,
			Spec: models.MockSpec{
				HTTP2Req: &models.HTTP2Req{
					Scheme:    "https",
					Authority: auth,
					Method:    models.Method("POST"),
					URL:       "/v1/rpc",
				},
				HTTP2Resp:        &models.HTTP2Resp{StatusCode: 200},
				ReqTimestampMock: time.Unix(at, 0).UTC(),
				ResTimestampMock: time.Unix(at+1, 0).UTC(),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, LifetimeDerived: true},
		}
	}

	otherH2 := mkH2("h2-other-443", "other-h2.example.com:443", 100)
	azureH1 := mkLegacyH1("mock-10926-azure", "keploymocks.blob.core.windows.net", "/keployio?restype=container", 110)
	sqsH1 := mkLegacyH1("mock-4444-sqs", "sqs.us-west-2.amazonaws.com", "/", 120)
	ipH1 := mkLegacyH1("mock-ip-h1", "10.0.0.55", "/v1/items", 130)
	plain80H1 := mkLegacyH1("mock-plain80-h1", "dual80.example:80", "http://dual80.example/health", 140)
	dual80H2 := mkH2("mock-dual80-h2", "dual80.example:443", 145)
	dualPortlessH1 := mkLegacyH1("mock-dual-portless-h1", "dual-both.example", "/health", 150)
	dualPortlessH2 := mkH2("mock-dual-portless-h2", "dual-both.example:443", 155)
	all := []*models.Mock{otherH2, azureH1, sqsH1, ipH1, plain80H1, dual80H2, dualPortlessH1, dualPortlessH2}

	for _, fromDisk := range []bool{false, true} {
		label := "resident_seed"
		if fromDisk {
			label = "disk_load_destinations"
		}
		t.Run(label, func(t *testing.T) {
			p := testProxy(t)
			if fromDisk {
				s, err := NewDiskMocks(zap.NewNop())
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = s.Close() })
				for _, m := range all {
					if err := s.Add(m); err != nil {
						t.Fatal(err)
					}
				}
				dests, err := s.LoadDestinations()
				if err != nil {
					t.Fatal(err)
				}
				h1Dests, err := s.LoadHTTP1Destinations()
				if err != nil {
					t.Fatal(err)
				}
				p.SeedRecordedDestinations(dests)
				p.SeedRecordedHTTP1Destinations(h1Dests)
			} else {
				p.SeedRecordedDestinations(SelectRecordedDestinations(all))
				p.SeedRecordedHTTP1Destinations(SelectRecordedHTTP1Destinations(all))
			}
			if err := p.Mock(ctx, models.OutgoingOptions{}); err != nil {
				t.Fatalf("Mock: %v", err)
			}

			// Verify across all 3 lifecycle phases: start, inside open test, between tests.
			phases := []struct {
				name     string
				filtered []*models.Mock
				unfilt   []*models.Mock
				start    time.Time
				end      time.Time
			}{
				{"start", nil, []*models.Mock{otherH2}, models.BaseTime, time.Now()},
				{"in_test", []*models.Mock{azureH1, sqsH1, ipH1, plain80H1}, []*models.Mock{otherH2}, time.Unix(105, 0).UTC(), time.Unix(160, 0).UTC()},
				{"between_tests", nil, []*models.Mock{otherH2}, time.Unix(500, 0).UTC(), time.Unix(510, 0).UTC()},
			}
			for _, ph := range phases {
				if err := p.SetMocksWithWindow(ctx, ph.filtered, ph.unfilt, ph.start, ph.end); err != nil {
					t.Fatal(err)
				}
				// Legacy portless no-tls HTTPS HTTP/1 hosts must stay HTTP/1 on 443.
				if p.replayOffersH2("", "keploymocks.blob.core.windows.net", nil, 443) {
					t.Fatalf("%s/%s: legacy portless azure blob on 443 offered h2, want http/1.1", label, ph.name)
				}
				if p.replayOffersH2("", "sqs.us-west-2.amazonaws.com", nil, 443) {
					t.Fatalf("%s/%s: legacy portless sqs on 443 offered h2, want http/1.1", label, ph.name)
				}
				// IP-literal branch: legacy portless no-tls HTTP/1 IP must stay HTTP/1 on 443.
				if p.replayOffersH2("", "", net.ParseIP("10.0.0.55"), 443) {
					t.Fatalf("%s/%s: legacy portless IP 10.0.0.55 on 443 offered h2, want http/1.1", label, ph.name)
				}
				// Host with plaintext on 80 and HTTP/2 on 443 must stay h2 on 443.
				if !p.replayOffersH2("", "dual80.example", nil, 443) {
					t.Fatalf("%s/%s: plaintext-80 + h2-443 host dual80.example on 443 downgraded to http/1.1, want h2", label, ph.name)
				}
				// Host with real HTTP/2 on 443 and portless HTTP/1 stays h2 at start/between tests.
				if !p.replayOffersH2("", "dual-both.example", nil, 443) {
					t.Fatalf("%s/%s: dual-protocol host dual-both.example on 443 downgraded to http/1.1, want h2", label, ph.name)
				}
			}
			// Dual-protocol host whose open test directly owns only HTTP/1 (h5jth shape):
			// stays http/1.1 while no HTTP/2 recording of that host is live.
			if err := p.SetMocksWithWindow(ctx, []*models.Mock{dualPortlessH1}, []*models.Mock{otherH2}, time.Unix(148, 0).UTC(), time.Unix(152, 0).UTC()); err != nil {
				t.Fatal(err)
			}
			if p.replayOffersH2("", "dual-both.example", nil, 443) {
				t.Fatalf("%s/h5jth_open_test_h1_only: expected http/1.1 when open test owns only HTTP/1", label)
			}
		})
	}
}
