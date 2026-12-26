package proxy

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestMockReplaySession_DynamicValRefusesAllDrift proves that during a
// `keploy mock replay` session (both via scoped live-start view at
// scoped_mockdb.go and via MockManager.SetMockReplaySession), DynamicValOptions
// causes the shared value judge to refuse every differing value (no app-minted
// UUID/token/timestamp, no unclear verdict, no rotated credential/header, no
// clock-distance or table-name relaxation), while a normal `keploy test`
// session on the same MockManager continues to judge dynamic values normally.
func TestMockReplaySession_DynamicValRefusesAllDrift(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	now := base.Add(24 * time.Hour)

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetInboundOrigin(dynamicval.NewKnownSet(), false)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
	recMock := &models.Mock{
		Name: "mock-1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: base,
			ResTimestampMock: base.Add(5 * time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: "POST",
				URL:    "http://api.local/orders",
				Body:   `{"id":"550e8400-e29b-41d4-a716-446655440000"}`,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       `{"ok":true}`,
			},
		},
	}
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		visit(recMock.Name, func() (*models.Mock, error) { return recMock, nil })
		return nil
	})
	mm.SetMocksWithWindow(nil, []*models.Mock{recMock}, models.BaseTime, base.Add(time.Hour))

	// Live mock-replay view (scoped_mockdb.go live=true):
	// Under shipped default (KEPLOY_PROVEN unset), MockReplaySession stays false.
	liveView := &scopedMockDb{MockMemDb: mm, pid: 55101, live: true}
	t.Run("shipped_default_disarms_mock_replay_session", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		if integrations.MockReplaySession(liveView) {
			t.Fatal("shipped default: integrations.MockReplaySession(liveView) = true, want false")
		}
		if defOpts := integrations.DynamicValOptions(liveView, base); defOpts.MockReplay {
			t.Fatal("shipped default: DynamicValOptions(liveView).MockReplay = true, want false")
		}
	})

	// Under KEPLOY_PROVEN=1, live mock-replay view arms MockReplaySession and refuses all drift.
	t.Setenv(provenswitch.Env, "1")
	if !integrations.MockReplaySession(liveView) {
		t.Fatal("integrations.MockReplaySession(liveView) = false, want true")
	}
	opts := integrations.DynamicValOptions(liveView, base)
	if !opts.MockReplay {
		t.Fatal("DynamicValOptions(liveView).MockReplay = false, want true")
	}

	t.Run("uuid_app_minted_refused", func(t *testing.T) {
		v, k, _ := dynamicval.MatchValueVerdict(
			"550e8400-e29b-41d4-a716-446655440000",
			"660e8400-e29b-41d4-a716-446655440001",
			opts,
		)
		if v != dynamicval.VerdictDifferent || k != dynamicval.KindNone {
			t.Fatalf("mock replay UUID verdict=(%s,%s), want (different,)", v, k)
		}
		if _, ok := dynamicval.MatchValue(
			"550e8400-e29b-41d4-a716-446655440000",
			"660e8400-e29b-41d4-a716-446655440001",
			opts,
		); ok {
			t.Fatal("mock replay MatchValue(UUID) = true, want false")
		}
	})

	t.Run("timestamp_and_clock_distance_refused", func(t *testing.T) {
		if dynamicval.MatchTimestamp("2026-12-26T10:00:00Z", "2026-12-27T10:00:00Z", opts) {
			t.Fatal("mock replay MatchTimestamp = true, want false")
		}
		if dynamicval.SameClockDistance("2026-12-26", "2026-12-27", opts) {
			t.Fatal("mock replay SameClockDistance = true, want false")
		}
	})

	t.Run("header_and_credential_refused", func(t *testing.T) {
		if _, ok := dynamicval.MatchHeader("X-Request-Id", "550e8400-e29b-41d4-a716-446655440000", "660e8400-e29b-41d4-a716-446655440001", opts); ok {
			t.Fatal("mock replay MatchHeader(X-Request-Id) = true, want false")
		}
		if dynamicval.MatchCredentialHeader("Authorization", "Bearer a1b2c3d4e5f6a1b2c3d4e5f6", "Bearer f6e5d4c3b2a1f6e5d4c3b2a1", opts) {
			t.Fatal("mock replay MatchCredentialHeader = true, want false")
		}
	})

	t.Run("table_name_url_query_and_unclear_refused", func(t *testing.T) {
		if v, _ := dynamicval.MatchTableNameVerdict("tmp_550e8400_e29b_41d4_a716_446655440000", "tmp_660e8400_e29b_41d4_a716_446655440001", opts); v != dynamicval.VerdictDifferent {
			t.Fatalf("mock replay MatchTableNameVerdict = %s, want different", v)
		}
		if v, _ := dynamicval.MatchTableNameVerdict("orders", "orders", opts); v != dynamicval.VerdictAppMinted {
			t.Fatalf("mock replay MatchTableNameVerdict(equal) = %s, want app_minted", v)
		}
		if _, ok := dynamicval.MatchURL(
			"https://s3.amazonaws.com/b/k?X-Amz-Date=20261226T100000Z&X-Amz-Signature=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			"https://s3.amazonaws.com/b/k?X-Amz-Date=20261227T100000Z&X-Amz-Signature=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			opts,
		); ok {
			t.Fatal("mock replay MatchURL = true, want false")
		}
		if v, _, _ := dynamicval.MatchValueVerdict("1,2,3", "3,2,1", opts); v != dynamicval.VerdictDifferent {
			t.Fatalf("mock replay MatchValueVerdict(reordered) = %s, want different", v)
		}
	})

	t.Run("normal_keploy_test_session_unchanged", func(t *testing.T) {
		if integrations.MockReplaySession(mm) {
			t.Fatal("integrations.MockReplaySession(bare keploy test mm) = true, want false")
		}
		testOpts := integrations.DynamicValOptions(mm, base)
		if testOpts.MockReplay {
			t.Fatal("DynamicValOptions(bare keploy test mm).MockReplay = true, want false")
		}
		v, k, _ := dynamicval.MatchValueVerdict(
			"550e8400-e29b-41d4-a716-446655440000",
			"660e8400-e29b-41d4-a716-446655440001",
			testOpts,
		)
		if v != dynamicval.VerdictAppMinted || k != dynamicval.KindUUID {
			t.Fatalf("normal keploy test UUID verdict=(%s,%s), want (app_minted,uuid)", v, k)
		}
	})
}

// TestMockReplaySession_CommandMatrixAndLifecycle verifies SELF-REVIEW 140
// across all 6 command shapes (`record`, `test`, `mock record`, `mock replay`,
// cluster replay, VM replay), session transitions, ServeInstance worker
// propagation, and wrapper forwarding (`scopedMockDb`, `roundScope`, `heldScope`).
func TestMockReplaySession_CommandMatrixAndLifecycle(t *testing.T) {
	ctx := context.Background()
	p := New(zap.NewNop(), fakeDestInfo{}, config.New())
	p.nsswitchData = []byte("preseeded-by-test")
	t.Cleanup(func() {
		if mm := p.getMockManager(); mm != nil {
			mm.Close()
		}
	})

	// 0. Shipped default (KEPLOY_PROVEN unset): keploy mock replay leaves
	// MockReplaySession disarmed on main, ServeInstance worker, and scoped views
	// across every kind.
	t.Run("shipped_default_off_for_all_kinds", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		for i, pol := range []models.MissPolicy{models.MissFail, models.MissPassthrough, models.MissRecord} {
			if err := p.Mock(ctx, models.OutgoingOptions{Mocking: true, StartsTestSet: true, OnMiss: pol}); err != nil {
				t.Fatalf("Proxy.Mock(shipped %s) failed: %v", pol, err)
			}
			mm0 := p.getMockManager()
			if integrations.MockReplaySession(mm0) {
				t.Fatalf("shipped default (%s): MockReplaySession(mm) = true, want false", pol)
			}
			instID := uint32(99 + i)
			if _, err := p.ServeInstance(instID); err != nil {
				t.Fatalf("ServeInstance(%d) failed: %v", instID, err)
			}
			p.instances.mu.RLock()
			wm0 := p.instances.mgrs[instID]
			p.instances.mu.RUnlock()
			if wm0 != nil && integrations.MockReplaySession(wm0) {
				t.Fatalf("shipped default (%s): ServeInstance worker MockReplaySession = true, want false", pol)
			}
			live0 := &scopedMockDb{MockMemDb: mm0, pid: 99, live: true}
			worker0 := &scopedMockDb{MockMemDb: mm0, src: p, pid: 99}
			for _, kind := range []models.Kind{
				models.HTTP, models.HTTP2, models.GRPC_EXPORT, models.MySQL,
				models.Postgres, models.PostgresV2, models.Mongo, models.REDIS,
				models.KAFKA, models.GENERIC, models.Kind("Memcached"), models.Kind("Couchbase"),
			} {
				if integrations.MockReplaySession(live0) || integrations.MockReplaySession(worker0) {
					t.Fatalf("shipped default (%s, kind=%s): scoped MockReplaySession = true, want false", pol, kind)
				}
				if integrations.DynamicValOptions(live0, time.Now()).MockReplay {
					t.Fatalf("shipped default (%s, kind=%s): DynamicValOptions.MockReplay = true, want false", pol, kind)
				}
			}
		}
	})

	// Under KEPLOY_PROVEN=1, mock replay arms MockReplaySession across all policies and wrappers.
	t.Setenv(provenswitch.Env, "1")

	// 1. keploy test / cluster replay / VM replay (OnMiss == "") -> false.
	if err := p.Mock(ctx, models.OutgoingOptions{Mocking: true, StartsTestSet: true}); err != nil {
		t.Fatalf("Proxy.Mock(keploy test) failed: %v", err)
	}
	if integrations.MockReplaySession(p.getMockManager()) {
		t.Fatal("keploy test session reported MockReplaySession=true, want false")
	}

	// 2. keploy mock replay (OnMiss == "fail") -> true on main + ServeInstance worker.
	if err := p.Mock(ctx, models.OutgoingOptions{Mocking: true, StartsTestSet: true, OnMiss: models.MissFail}); err != nil {
		t.Fatalf("Proxy.Mock(mock replay fail) failed: %v", err)
	}
	if !integrations.MockReplaySession(p.getMockManager()) {
		t.Fatal("mock replay (fail) session reported MockReplaySession=false, want true")
	}
	if _, err := p.ServeInstance(42); err != nil {
		t.Fatalf("ServeInstance(42) failed: %v", err)
	}
	p.instances.mu.RLock()
	wm := p.instances.mgrs[42]
	p.instances.mu.RUnlock()
	if wm == nil || !integrations.MockReplaySession(wm) {
		t.Fatal("ServeInstance worker under mock replay did not inherit MockReplaySession=true")
	}

	// 3. keploy mock replay (OnMiss == "passthrough" and "record") -> true.
	for _, pol := range []models.MissPolicy{models.MissPassthrough, models.MissRecord} {
		if err := p.Mock(ctx, models.OutgoingOptions{Mocking: true, OnMiss: pol}); err != nil {
			t.Fatalf("Proxy.Mock(mock replay %s) failed: %v", pol, err)
		}
		if !integrations.MockReplaySession(p.getMockManager()) {
			t.Fatalf("mock replay (%s) reported MockReplaySession=false, want true", pol)
		}
	}

	// 4. Transition back to keploy test / cluster / VM replay clears flag on main & workers.
	if err := p.Mock(ctx, models.OutgoingOptions{Mocking: true, StartsTestSet: true}); err != nil {
		t.Fatalf("Proxy.Mock(keploy test after mock replay) failed: %v", err)
	}
	if integrations.MockReplaySession(p.getMockManager()) {
		t.Fatal("keploy test after mock replay retained MockReplaySession=true")
	}
	p.instances.mu.RLock()
	wmAfter := p.instances.mgrs[42]
	p.instances.mu.RUnlock()
	if wmAfter != nil && integrations.MockReplaySession(wmAfter) {
		t.Fatal("ServeInstance worker retained MockReplaySession=true after keploy test transition")
	}

	// 5. Transition to keploy record / mock record capture clears flag.
	if err := p.Mock(ctx, models.OutgoingOptions{Mocking: true, OnMiss: models.MissFail}); err != nil {
		t.Fatalf("Proxy.Mock(mock replay before record) failed: %v", err)
	}
	if !integrations.MockReplaySession(p.getMockManager()) {
		t.Fatal("expected MockReplaySession=true before Record")
	}
	recCh := make(chan *models.Mock, 1)
	if err := p.Record(ctx, recCh, models.OutgoingOptions{}); err != nil {
		t.Fatalf("Proxy.Record failed: %v", err)
	}
	if integrations.MockReplaySession(p.getMockManager()) {
		t.Fatal("Proxy.Record did not clear MockReplaySession")
	}

	// 6. Wrappers: roundScope, heldScope, scopedMockDb (live, worker src, pass-through).
	mm := p.getMockManager()
	mm.SetMockReplaySession(true)
	if !integrations.MockReplaySession(&roundScope{MockManager: mm}) {
		t.Fatal("roundScope failed to forward MockReplaySession=true")
	}
	if !integrations.MockReplaySession(&heldScope{MockManager: mm}) {
		t.Fatal("heldScope failed to forward MockReplaySession=true")
	}
	if !integrations.MockReplaySession(&scopedMockDb{MockMemDb: mm}) {
		t.Fatal("pass-through scopedMockDb failed to forward MockReplaySession=true")
	}
	mm.SetMockReplaySession(false)
	if integrations.MockReplaySession(&scopedMockDb{MockMemDb: mm}) {
		t.Fatal("pass-through scopedMockDb reported true when underlying MockManager is false")
	}
	if !integrations.MockReplaySession(&scopedMockDb{MockMemDb: mm, live: true}) {
		t.Fatal("live scopedMockDb reported MockReplaySession=false, want true")
	}
	if !integrations.MockReplaySession(&scopedMockDb{MockMemDb: mm, src: p, pid: 99}) {
		t.Fatal("worker-scoped scopedMockDb reported MockReplaySession=false, want true")
	}
	if integrations.MockReplaySession(nil) {
		t.Fatal("MockReplaySession(nil) = true, want false")
	}
}

// TestMockReplaySession_ColdCacheReadPoolRefused verifies that ColdCacheReadPool
// returns (empty, false) when MockReplaySession is armed (no cross-test
// recordings in `keploy mock replay`), while `keploy test` on the same staged
// recordings continues to serve cold cache normally.
func TestMockReplaySession_ColdCacheReadPoolRefused(t *testing.T) {
	registerTestColdHTTPKeys(t)
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	url := "http://svc/config"
	key := "GET " + url

	m1 := makeColdHTTPMock("mock-cache-1", url, `{"v":1}`, base.Add(time.Second))
	m2 := makeColdHTTPMock("mock-cache-2", "http://svc/other", `{"v":2}`, base.Add(10*time.Second))

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	for _, m := range []*models.Mock{m1, m2} {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	disk.Finalize()

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: base, End: base.Add(5 * time.Second)},
		{TestCase: "test-2", Start: base.Add(8 * time.Second), End: base.Add(15 * time.Second)},
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.SetColdCacheSource(disk.RangeKeysMeta)
	mm.SetColdCacheOwners(
		map[string]string{"mock-cache-1": "test-1", "mock-cache-2": "test-2"},
		[]string{"test-1", "test-2"},
		nil,
		false,
	)
	mm.ServeExactTest("test-2", []*models.Mock{m2})

	// Under keploy test (MockReplaySession == false): ColdCacheReadPool finds test-1's read.
	set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
	if !ok {
		t.Fatal("keploy test ColdCacheReadPool = false, want true")
	}
	var gotName string
	set.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
		gotName = c.Name
		return false
	})
	if gotName != "mock-cache-1" {
		t.Fatalf("keploy test ColdCacheReadPool winner = %q, want mock-cache-1", gotName)
	}

	// Under keploy mock replay (MockReplaySession == true): ColdCacheReadPool refuses.
	mm.SetMockReplaySession(true)
	if s2, ok2 := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key}); ok2 || len(s2.Candidates) != 0 {
		t.Fatalf("mock replay ColdCacheReadPool = (%d, %v), want (0, false)", len(s2.Candidates), ok2)
	}
	scoped := &scopedMockDb{MockMemDb: mm, pid: 7777, live: true}
	if s3, ok3 := integrations.ColdCacheReadPool(scoped, models.HTTP, []string{key}); ok3 || len(s3.Candidates) != 0 {
		t.Fatalf("mock replay scoped ColdCacheReadPool = (%d, %v), want (0, false)", len(s3.Candidates), ok3)
	}
}

// TestMockReplaySession_PerKindDualMode verifies that Proxy.Mock(OnMiss != "")
// and scopedMockDb arm MockReplaySession only when KEPLOY_PROVEN=1, and keep
// it false under the shipped default (KEPLOY_PROVEN unset) for every protocol
// kind that reads MockReplaySession.
func TestMockReplaySession_PerKindDualMode(t *testing.T) {
	ctx := context.Background()
	kinds := []models.Kind{
		models.HTTP,
		models.HTTP2,
		models.GRPC_EXPORT,
		models.MySQL,
		models.Postgres,
		models.PostgresV2,
		models.Mongo,
		models.REDIS,
		models.KAFKA,
		models.GENERIC,
		models.Kind("SQS"),
		models.Kind("Pulsar"),
		models.Kind("Memcached"),
		models.Kind("Couchbase"),
		models.Kind("ZooKeeper"),
		models.Kind("Aerospike"),
	}
	for _, tc := range []struct {
		name     string
		proven   string
		wantMock bool
	}{
		{name: "shipped_default_off", proven: "", wantMock: false},
		{name: "proven_switch_on", proven: "1", wantMock: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, tc.proven)
			p := New(zap.NewNop(), fakeDestInfo{}, config.New())
			p.nsswitchData = []byte("preseeded-by-test")
			t.Cleanup(func() {
				if mm := p.getMockManager(); mm != nil {
					mm.Close()
				}
			})
			if err := p.Mock(ctx, models.OutgoingOptions{Mocking: true, StartsTestSet: true, OnMiss: models.MissFail}); err != nil {
				t.Fatalf("Proxy.Mock(OnMiss=fail): %v", err)
			}
			mm := p.getMockManager()
			views := []struct {
				label string
				db    integrations.MockMemDb
			}{
				{label: "mock_manager", db: mm},
				{label: "round_scope", db: &roundScope{MockManager: mm}},
				{label: "held_scope", db: &heldScope{MockManager: mm}},
				{label: "scoped_live", db: &scopedMockDb{MockMemDb: mm, pid: 101, live: true}},
				{label: "scoped_worker", db: &scopedMockDb{MockMemDb: mm, src: p, pid: 101}},
			}
			for _, kind := range kinds {
				t.Run(string(kind), func(t *testing.T) {
					for _, v := range views {
						if got := integrations.MockReplaySession(v.db); got != tc.wantMock {
							t.Fatalf("kind=%s view=%s MockReplaySession=%v, want %v", kind, v.label, got, tc.wantMock)
						}
						if got := integrations.DynamicValOptions(v.db, time.Now()).MockReplay; got != tc.wantMock {
							t.Fatalf("kind=%s view=%s DynamicValOptions.MockReplay=%v, want %v", kind, v.label, got, tc.wantMock)
						}
					}
				})
			}
		})
	}
}
