package proxy

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestMockReplaySession_DynamicValRefusesAllDrift proves that during a
// `keploy mock replay` session (both via scoped live-start view at
// scoped_mockdb.go and via MockManager.SetMockReplaySession), DynamicValOptions
// allows ONLY same-kind app-minted structured IDs (UUID, ULID, ObjectID, KSUID)
// and timestamps through the shared value judge, while refusing changed ordinary
// values, mismatched kinds, another login/credential, VerdictUnclear, and all
// non-value relaxations (headers, URLs, queries, table names, clock distance),
// and leaving normal `keploy test` unchanged.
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

	// Live mock-replay view (scoped_mockdb.go live=true, no env var involved).
	liveView := &scopedMockDb{MockMemDb: mm, pid: 55101, live: true}
	if !integrations.MockReplaySession(liveView) {
		t.Fatal("integrations.MockReplaySession(liveView) = false, want true")
	}
	opts := integrations.DynamicValOptions(liveView, base)
	if !opts.MockReplay {
		t.Fatal("DynamicValOptions(liveView).MockReplay = false, want true")
	}

	t.Run("same_kind_uuid_and_time_app_minted_ordinary_value_refused", func(t *testing.T) {
		v, k, _ := dynamicval.MatchFieldValueVerdict(
			"id",
			"550e8400-e29b-41d4-a716-446655440000",
			"660e8400-e29b-41d4-a716-446655440001",
			opts,
		)
		if v != dynamicval.VerdictAppMinted || k != dynamicval.KindUUID {
			t.Fatalf("mock replay UUID verdict=(%s,%s), want (app_minted,uuid)", v, k)
		}
		if k2, ok := dynamicval.MatchFieldValue(
			"created_at",
			"2026-12-26 10:00:00",
			"2026-12-27 10:00:00",
			opts,
		); !ok || k2 != dynamicval.KindTimestamp {
			t.Fatalf("mock replay MatchFieldValue(timestamp) = (%s,%v), want (timestamp,true)", k2, ok)
		}
		if vOrd, _, _ := dynamicval.MatchFieldValueVerdict("item", "book", "pen", opts); vOrd != dynamicval.VerdictDifferent {
			t.Fatalf("mock replay ordinary value book->pen verdict=%s, want different", vOrd)
		}
		if vKind, _, _ := dynamicval.MatchFieldValueVerdict("item", "book", "660e8400-e29b-41d4-a716-446655440001", opts); vKind != dynamicval.VerdictDifferent {
			t.Fatalf("mock replay mismatched kind book->UUID verdict=%s, want different", vKind)
		}
		if vCred, _, _ := dynamicval.MatchFieldValueVerdict("authorization", "550e8400-e29b-41d4-a716-446655440000", "660e8400-e29b-41d4-a716-446655440001", opts); vCred != dynamicval.VerdictDifferent {
			t.Fatalf("mock replay credential UUID verdict=%s, want different", vCred)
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

// TestMockReplaySession_AppMintedUUIDAndTimeAnsweredWithNotice verifies the
// B2 (b) contract end-to-end through the HTTP strict matcher under
// `keploy mock replay`:
//   - a write whose only new values are same-kind app-minted UUID + timestamp
//     (`{"id": uuid4(), "created_at": now(), "item": "book"}`) is answered and
//     records ONE UncertainAnswerNotice on the consumed mock;
//   - changing the ordinary value ("book" -> "pen") is refused and records ZERO
//     notices;
//   - changing a login/credential header or sending an unclear value is refused.
func TestMockReplaySession_AppMintedUUIDAndTimeAnsweredWithNotice(t *testing.T) {
	h := httpint.New(zap.NewNop())
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	now := recAt.Add(24 * time.Hour)
	const recUUID = "550e8400-e29b-41d4-a716-446655440000"
	const liveUUID = "7c9e6679-7425-40de-944b-e07fc1f90ae7"

	m1 := makeDynHTTPMock("ord-1", http.MethodPost, "api.local", "/v1/orders", "application/json",
		fmt.Sprintf(`{"id":%q,"created_at":"2026-12-26T10:00:00Z","item":"book","ids":"1,2,3","password":%q}`, recUUID, recUUID),
		`{"saved":true}`, recAt)

	mm := stageFilledDynamicMM(t, "tc-orders", []*models.Mock{m1}, recAt)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
	mm.SetMockReplaySession(true)

	// 1. Changed ordinary field ("book" -> "pen") MUST be refused with 0 notices.
	badBody := fmt.Sprintf(`{"id":%q,"created_at":"2026-12-27T10:00:00Z","item":"pen","ids":"1,2,3","password":%q}`, liveUUID, recUUID)
	stBad, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/orders", "application/json", badBody, nil))
	if stBad == http.StatusOK {
		t.Fatal("changed ordinary value (book->pen) returned 200 in mock replay, want refusal")
	}
	if consumed := mm.GetConsumedMocks(); len(consumed) != 0 {
		t.Fatalf("refused call recorded %d consumed mocks, want 0", len(consumed))
	}

	// 2. Credential/login field (even carrying a UUID) MUST be refused.
	credBody := fmt.Sprintf(`{"id":%q,"created_at":"2026-12-27T10:00:00Z","item":"book","ids":"1,2,3","password":%q}`, liveUUID, liveUUID)
	stAuth, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/orders", "application/json", credBody, nil))
	if stAuth == http.StatusOK {
		t.Fatal("changed password field returned 200 in mock replay, want refusal")
	}

	// 3. Unclear value (reordered id list "1,2,3" -> "3,2,1") MUST be refused.
	unclearBody := fmt.Sprintf(`{"id":%q,"created_at":"2026-12-27T10:00:00Z","item":"book","ids":"3,2,1","password":%q}`, liveUUID, recUUID)
	stUnclear, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/orders", "application/json", unclearBody, nil))
	if stUnclear == http.StatusOK {
		t.Fatal("unclear reordered list returned 200 in mock replay, want refusal")
	}

	// 4. Same-kind new UUID + now() with "item":"book" and equal password/ids MUST answer with ONE notice.
	okBody := fmt.Sprintf(`{"id":%q,"created_at":"2026-12-27T10:00:00Z","item":"book","ids":"1,2,3","password":%q}`, liveUUID, recUUID)
	stOK, bodyOK, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/orders", "application/json", okBody, nil))
	if stOK != http.StatusOK || bodyOK != `{"saved":true}` {
		t.Fatalf("same-kind UUID+now() in mock replay: status=%d body=%q, want 200 saved", stOK, bodyOK)
	}
	consumed := mm.GetConsumedMocks()
	if len(consumed) != 1 {
		t.Fatalf("expected 1 consumed mock, got %d", len(consumed))
	}
	if len(consumed[0].UncertainAnswers) != 1 {
		t.Fatalf("expected 1 UncertainAnswerNotice on mock-replay app-minted serve, got %d: %+v", len(consumed[0].UncertainAnswers), consumed[0].UncertainAnswers)
	}
}
