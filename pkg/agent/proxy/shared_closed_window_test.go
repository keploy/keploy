package proxy

import (
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func TestClosedWindowSharedCure_PostgresStoreContractAndGuards(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "test-2", Start: base.Add(30 * time.Second), End: base.Add(35 * time.Second)},
	}

	mkPG := func(name string, off time.Duration, lt models.Lifetime, sortOrder int64) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.PostgresV3,
			Spec: models.MockSpec{
				ReqTimestampMock: base.Add(off),
				ResTimestampMock: base.Add(off + time.Millisecond),
				Metadata:         map[string]string{"name": "PostgresV3"},
			},
			TestModeInfo: models.TestModeInfo{
				ID:         int(sortOrder),
				SortOrder:  sortOrder,
				IsFiltered: lt == models.LifetimePerTest,
				Lifetime:   lt,
			},
		}
		if lt == models.LifetimeSession {
			m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
		}
		return m
	}

	t.Run("default_mode_postgres_store_contract_and_cross_pause_persistence", func(t *testing.T) {
		p0 := mkPG("pg-p0", 2*time.Second, models.LifetimeSession, 1)
		p0del := mkPG("pg-p0-del", 3*time.Second, models.LifetimePerTest, 2)
		p0del.TestModeInfo.IsFiltered = false
		t1 := mkPG("pg-t1", 12*time.Second, models.LifetimePerTest, 3)
		p1a := mkPG("pg-p1-a", 18*time.Second, models.LifetimeSession, 4)
		p1b := mkPG("pg-p1-b", 20*time.Second, models.LifetimeSession, 5)
		t2 := mkPG("pg-t2", 32*time.Second, models.LifetimePerTest, 6)
		p2 := mkPG("pg-p2", 40*time.Second, models.LifetimeSession, 7)

		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow([]*models.Mock{t1, t2}, []*models.Mock{p0, p0del, p1a, p1b, p2}, models.BaseTime, base.Add(time.Hour))
		mm.SeedRecordedWindows(windows)

		// App start with recorded window schedule: outside test is true.
		if !integrations.IsOutsideTest(mm) || !integrations.OutsideTestView(mm) {
			t.Fatalf("app start with window schedule: IsOutsideTest=%v OutsideTestView=%v; want true/true",
				integrations.IsOutsideTest(mm), integrations.OutsideTestView(mm))
		}
		if _, _, ok := integrations.OutsideTestPool(mm, models.PostgresV3); !ok {
			t.Fatal("app start with window schedule: OutsideTestPool(PostgresV3) ok=false; want true")
		}

		// Inside Test 1 window: outside test MUST be false.
		mm.SetFilteredMocksWithWindow([]*models.Mock{t1}, windows[0].Start, windows[0].End)
		if integrations.IsOutsideTest(mm) || integrations.OutsideTestView(mm) {
			t.Fatalf("inside test-1 window: IsOutsideTest=%v OutsideTestView=%v; want false/false",
				integrations.IsOutsideTest(mm), integrations.OutsideTestView(mm))
		}
		if _, _, ok := integrations.OutsideTestPool(mm, models.PostgresV3); ok {
			t.Fatal("inside test-1 window: OutsideTestPool(PostgresV3) ok=true; want false")
		}

		// Closed-window gap after Test 1: IsOutsideTest, OutsideTestView, OutsideTestPool, heldScope ALL agree.
		mm.CloseActiveTestWindow()
		if !integrations.IsOutsideTest(mm) || !integrations.OutsideTestView(mm) {
			t.Fatalf("closed-window gap after test-1: IsOutsideTest=%v OutsideTestView=%v; want true/true",
				integrations.IsOutsideTest(mm), integrations.OutsideTestView(mm))
		}
		call := mm.MarkCallRound()
		held, _ := mm.HoldToRound(call)
		if !integrations.IsOutsideTest(held) || !integrations.OutsideTestView(held) {
			t.Fatalf("closed-window gap heldScope: IsOutsideTest=%v OutsideTestView=%v; want true/true",
				integrations.IsOutsideTest(held), integrations.OutsideTestView(held))
		}
		pool, _, ok := integrations.OutsideTestPool(mm, models.PostgresV3)
		if !ok || !outsidePoolHasName(pool, "pg-p1-a") || !outsidePoolHasName(pool, "pg-p1-b") {
			t.Fatalf("closed-window gap OutsideTestPool(PostgresV3): ok=%v names=%v", ok, mockNamesOf(pool))
		}
		if cur, _, hasSched := integrations.CurrentPauseIndex(mm); !hasSched || cur != 1 {
			t.Fatalf("closed-window gap CurrentPauseIndex: cur=%d hasSched=%v; want 1/true", cur, hasSched)
		}

		// Zero allocations on IsOutsideTest in default closed-window gap.
		if allocs := testing.AllocsPerRun(50, func() { _ = mm.IsOutsideTest() }); allocs != 0 {
			t.Fatalf("IsOutsideTest allocated %.1f allocs/op; want 0", allocs)
		}

		// Consume pg-p1-a via keeping door and pg-p1-del via delete door during Pause 1 gap.
		if !mm.MarkMockAsUsed(*p1a) {
			t.Fatal("MarkMockAsUsed(pg-p1-a) returned false")
		}
		if !mm.OutsideUsed(p1a.Name) || !integrations.IsRecordingUsed(mm, p1a) {
			t.Fatalf("pg-p1-a after MarkMockAsUsed in gap: OutsideUsed=%v IsRecordingUsed=%v; want true/true",
				mm.OutsideUsed(p1a.Name), integrations.IsRecordingUsed(mm, p1a))
		}
		if !mm.DeleteUnFilteredMock(*p0del) {
			t.Fatal("DeleteUnFilteredMock(pg-p0-del) returned false")
		}
		if !mm.MockSpent(p0del.Name) {
			t.Fatal("pg-p0-del after DeleteUnFilteredMock in gap: MockSpent=false; want true")
		}

		// Transition through Test 2 (retaining SetFilteredMocksWithWindow AND CloseActiveTestWindow):
		// Guard (4): prior pause usage MUST NOT be forgotten!
		mm.SetFilteredMocksWithWindow([]*models.Mock{t2}, windows[1].Start, windows[1].End)
		if !mm.OutsideUsed(p1a.Name) || !integrations.IsRecordingUsed(mm, p1a) {
			t.Fatalf("inside test-2 window: prior pause usage lost! OutsideUsed=%v IsRecordingUsed=%v",
				mm.OutsideUsed(p1a.Name), integrations.IsRecordingUsed(mm, p1a))
		}
		mm.CloseActiveTestWindow()
		if !mm.OutsideUsed(p1a.Name) || !integrations.IsRecordingUsed(mm, p1a) {
			t.Fatalf("closed-window gap after test-2: prior pause usage lost! OutsideUsed=%v IsRecordingUsed=%v",
				mm.OutsideUsed(p1a.Name), integrations.IsRecordingUsed(mm, p1a))
		}
		if mm.OutsideUsed(p1b.Name) || integrations.IsRecordingUsed(mm, p1b) {
			t.Fatalf("pg-p1-b was never used, must stay unused")
		}
		poolAfterT2, _, ok := integrations.OutsideTestPool(mm, models.PostgresV3)
		if !ok {
			t.Fatal("OutsideTestPool after test-2 closed: ok=false; want true")
		}
		if outsidePoolHasName(poolAfterT2, p0del.Name) {
			t.Fatalf("deleted pg-p0-del reappeared in OutsideTestPool after test-2: %v", mockNamesOf(poolAfterT2))
		}
		// Unused pg-p1-b must precede used pg-p1-a.
		idxA, idxB := -1, -1
		for i, mk := range poolAfterT2 {
			switch mk.Name {
			case p1a.Name:
				idxA = i
			case p1b.Name:
				idxB = i
			}
		}
		if idxB < 0 || idxA < 0 || idxB >= idxA {
			t.Fatalf("expected unused pg-p1-b before used pg-p1-a, got order %v", mockNamesOf(poolAfterT2))
		}

		// Full per-test SetMocksWithWindow fallback (non-BaseTime, retainUnfiltered=false) MUST ALSO keep prior pause usage.
		mm.SetMocksWithWindow([]*models.Mock{t2}, []*models.Mock{p0, p1a, p1b, p2}, windows[1].Start, windows[1].End)
		mm.CloseActiveTestWindow()
		if !mm.OutsideUsed(p1a.Name) || !integrations.IsRecordingUsed(mm, p1a) {
			t.Fatalf("after non-retaining per-test SetMocksWithWindow + CloseActiveTestWindow: prior pause usage lost!")
		}

		// Next set (ResetForReplaySession + BaseTime staging) DOES clear prior-set usage.
		mm.ResetForReplaySession()
		mm.SetMocksWithWindow([]*models.Mock{t1}, []*models.Mock{p1a}, models.BaseTime, base.Add(time.Hour))
		mm.SeedRecordedWindows(windows)
		if mm.OutsideUsed(p1a.Name) {
			t.Fatal("next set after ResetForReplaySession must clear prior set's OutsideUsed")
		}
	})

	t.Run("a_a_b_sequence_across_closed_window_pauses", func(t *testing.T) {
		a1 := mkPG("seq-a-1", 18*time.Second, models.LifetimeSession, 1)
		a2 := mkPG("seq-a-2", 19*time.Second, models.LifetimeSession, 2)
		b1 := mkPG("seq-b-1", 20*time.Second, models.LifetimeSession, 3)
		t1 := mkPG("seq-t1", 12*time.Second, models.LifetimePerTest, 4)
		t2 := mkPG("seq-t2", 32*time.Second, models.LifetimePerTest, 5)

		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow([]*models.Mock{t1, t2}, []*models.Mock{a1, a2, b1}, models.BaseTime, base.Add(time.Hour))
		mm.SeedRecordedWindows(windows)

		mm.SetFilteredMocksWithWindow([]*models.Mock{t1}, windows[0].Start, windows[0].End)
		mm.CloseActiveTestWindow()
		// Consume A1 via UpdateUnFilteredMock keeping door in Pause 1.
		if !mm.UpdateUnFilteredMock(a1, a1.ShallowCopy()) {
			t.Fatal("UpdateUnFilteredMock(seq-a-1) returned false")
		}
		if !mm.OutsideUsed("seq-a-1") || mm.OutsideUsed("seq-a-2") || mm.OutsideUsed("seq-b-1") {
			t.Fatalf("after A1: used=(%v,%v,%v); want (true,false,false)",
				mm.OutsideUsed("seq-a-1"), mm.OutsideUsed("seq-a-2"), mm.OutsideUsed("seq-b-1"))
		}

		// Cross Test 2 boundary -> Pause 2 consumes A2 via MarkMockAsUsed.
		mm.SetFilteredMocksWithWindow([]*models.Mock{t2}, windows[1].Start, windows[1].End)
		mm.CloseActiveTestWindow()
		if !mm.MarkMockAsUsed(*a2) {
			t.Fatal("MarkMockAsUsed(seq-a-2) returned false")
		}
		if !mm.OutsideUsed("seq-a-1") || !mm.OutsideUsed("seq-a-2") || mm.OutsideUsed("seq-b-1") {
			t.Fatalf("after A1+A2 across pause boundary: used=(%v,%v,%v); want (true,true,false)",
				mm.OutsideUsed("seq-a-1"), mm.OutsideUsed("seq-a-2"), mm.OutsideUsed("seq-b-1"))
		}
		pool, _, ok := integrations.OutsideTestPool(mm, models.PostgresV3)
		if !ok || len(pool) < 3 || pool[0].Name != "seq-b-1" {
			t.Fatalf("A,A,B pool order: want unused seq-b-1 first, got ok=%v names=%v", ok, mockNamesOf(pool))
		}
	})

	t.Run("guards_1_and_2_unscoped_mock_replay_and_bare_SetMocks_unchanged", func(t *testing.T) {
		u1 := mkPG("u-1", 2*time.Second, models.LifetimeSession, 1)
		f1 := mkPG("f-1", 12*time.Second, models.LifetimePerTest, 2)

		// 1. Bare SetMocks: must stay false.
		mmBare := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mmBare.Close)
		mmBare.SetFilteredMocks([]*models.Mock{f1})
		mmBare.SetUnFilteredMocks([]*models.Mock{u1})
		if integrations.IsOutsideTest(mmBare) || integrations.OutsideTestView(mmBare) {
			t.Fatal("bare SetMocks must keep IsOutsideTest/OutsideTestView == false")
		}
		if _, _, ok := integrations.OutsideTestPool(mmBare, models.PostgresV3); ok {
			t.Fatal("bare SetMocks must keep OutsideTestPool ok == false")
		}

		// 2. Unscoped mock replay with SetExactMatching(true) (with and without SeedRunPlaceWindows): must stay false.
		mmReplayM1 := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mmReplayM1.Close)
		mmReplayM1.SetMocksWithWindow([]*models.Mock{f1}, []*models.Mock{u1}, models.BaseTime, base.Add(time.Hour))
		mmReplayM1.SetExactMatching(true)
		mmReplayM1.SeedRunPlaceWindows(windows)
		if integrations.IsOutsideTest(mmReplayM1) || integrations.OutsideTestView(mmReplayM1) {
			t.Fatal("unscoped mock replay (ExactMatching=true, SeedRunPlaceWindows) must keep IsOutsideTest/OutsideTestView == false")
		}
		if _, _, ok := integrations.OutsideTestPool(mmReplayM1, models.PostgresV3); ok {
			t.Fatal("unscoped mock replay (ExactMatching=true) must keep OutsideTestPool ok == false")
		}

		// 3. Unscoped mock replay with ExactMatching=false and SeedRunPlaceWindows (no SeedRecordedWindows): must stay false.
		mmReplayM0 := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mmReplayM0.Close)
		mmReplayM0.SetMocksWithWindow([]*models.Mock{f1}, []*models.Mock{u1}, models.BaseTime, base.Add(time.Hour))
		mmReplayM0.SeedRunPlaceWindows(windows)
		if integrations.IsOutsideTest(mmReplayM0) || integrations.OutsideTestView(mmReplayM0) {
			t.Fatal("unscoped mock replay (ExactMatching=false, SeedRunPlaceWindows only) must keep IsOutsideTest/OutsideTestView == false")
		}
		if _, _, ok := integrations.OutsideTestPool(mmReplayM0, models.PostgresV3); ok {
			t.Fatal("unscoped mock replay (ExactMatching=false, SeedRunPlaceWindows only) must keep OutsideTestPool ok == false")
		}
	})

	t.Run("concurrent_window_transitions_and_consumes_race_and_deadlock_free", func(t *testing.T) {
		p1 := mkPG("conc-p1", 18*time.Second, models.LifetimeSession, 1)
		t1 := mkPG("conc-t1", 12*time.Second, models.LifetimePerTest, 2)
		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow([]*models.Mock{t1}, []*models.Mock{p1}, models.BaseTime, base.Add(time.Hour))
		mm.SeedRecordedWindows(windows)

		var wg sync.WaitGroup
		stop := make(chan struct{})
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
						_ = integrations.IsOutsideTest(mm)
						_, _, _ = integrations.OutsideTestPool(mm, models.PostgresV3)
						_ = mm.OutsideUsed(p1.Name)
						_ = mm.MarkMockAsUsed(*p1)
					}
				}
			}()
		}
		for i := 0; i < 40; i++ {
			mm.SetFilteredMocksWithWindow([]*models.Mock{t1}, windows[0].Start, windows[0].End)
			mm.CloseActiveTestWindow()
		}
		close(stop)
		wg.Wait()
	})
}

func TestClosedWindowSharedCure_HTTP11_DefaultModeAndGapVsOpenParity(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "test-2", Start: base.Add(30 * time.Second), End: base.Add(35 * time.Second)},
	}
	mkFixture := func(t *testing.T) (*MockManager, integrations.Integrations, *models.Mock, *models.Mock) {
		t.Helper()
		t1 := makeOutsidePauseTestMock("cw-http-t1", "/t/1", `{"t":1}`, base.Add(12*time.Second))
		t2 := makeOutsidePauseTestMock("cw-http-t2", "/t/2", `{"t":2}`, base.Add(32*time.Second))
		p1 := makeOutsidePauseHTTPMock("cw-http-p1", "/jobs", fmt.Sprintf(`{"id":%q,"op":"run"}`, uuidFor(501, 1)), `{"seq":"p1"}`, base.Add(20*time.Second))
		p2 := makeOutsidePauseHTTPMock("cw-http-p2", "/jobs", fmt.Sprintf(`{"id":%q,"op":"run"}`, uuidFor(502, 1)), `{"seq":"p2"}`, base.Add(40*time.Second))
		mm, _ := setupOutsidePauseStore(t, windows, []*models.Mock{t1, t2}, []*models.Mock{p1, p2})
		mm.SetExactMatching(true)
		return mm, httpint.New(zap.NewNop()), t1, t2
	}

	t.Run("closed_window_gap_enforces_pause_and_remembers_across_test_2", func(t *testing.T) {
		mm, parser, t1, t2 := mkFixture(t)

		// Open Test 1 then close its window -> Pause 1 gap (NO ServeExactPool!).
		mm.SetFilteredMocksWithWindow([]*models.Mock{t1}, windows[0].Start, windows[0].End)
		mm.CloseActiveTestWindow()
		if !integrations.OutsideTestView(mm) || !integrations.IsOutsideTest(mm) {
			t.Fatalf("closed-window gap after test-1: OutsideTestView=%v IsOutsideTest=%v; want true/true",
				integrations.OutsideTestView(mm), integrations.IsOutsideTest(mm))
		}

		// Call 1 in Pause 1 gap serves p1.
		st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/jobs",
			map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"id":%q,"op":"run"}`, uuidFor(601, 1)))
		if st != http.StatusOK || body != `{"seq":"p1"}` {
			t.Fatalf("pause 1 gap call 1: got (%d, %q), want (200, p1)", st, body)
		}

		// Call 2 (extra) in Pause 1 gap MUST be refused (no Pause 2 steal, no p1 reuse).
		st, body = sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/jobs",
			map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"id":%q,"op":"run"}`, uuidFor(601, 2)))
		if st == http.StatusOK {
			t.Fatalf("pause 1 gap extra call MUST be refused, got (200, %q)", body)
		}

		// Open Test 2 then close its window -> Pause 2 gap.
		// Guard (4): p1 MUST stay marked used so Pause 2 serves p2 directly (not refusing on "unused p1").
		mm.SetFilteredMocksWithWindow([]*models.Mock{t2}, windows[1].Start, windows[1].End)
		mm.CloseActiveTestWindow()

		st, body = sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/jobs",
			map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"id":%q,"op":"run"}`, uuidFor(602, 1)))
		if st != http.StatusOK || body != `{"seq":"p2"}` {
			t.Fatalf("pause 2 gap call 1: got (%d, %q), want (200, p2)", st, body)
		}
		st, body = sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/jobs",
			map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"id":%q,"op":"run"}`, uuidFor(602, 2)))
		if st == http.StatusOK {
			t.Fatalf("pause 2 gap extra call MUST be refused, got (200, %q)", body)
		}
	})

	t.Run("gap_and_open_next_window_give_same_answer", func(t *testing.T) {
		mmGap, pGap, t1Gap, _ := mkFixture(t)
		mmGap.SetFilteredMocksWithWindow([]*models.Mock{t1Gap}, windows[0].Start, windows[0].End)
		mmGap.CloseActiveTestWindow()

		mmOpen, pOpen, t1Open, t2Open := mkFixture(t)
		mmOpen.SetFilteredMocksWithWindow([]*models.Mock{t1Open}, windows[0].Start, windows[0].End)
		mmOpen.CloseActiveTestWindow()
		mmOpen.SetFilteredMocksWithWindow([]*models.Mock{t2Open}, windows[1].Start, windows[1].End)

		live1 := fmt.Sprintf(`{"id":%q,"op":"run"}`, uuidFor(701, 1))
		live2 := fmt.Sprintf(`{"id":%q,"op":"run"}`, uuidFor(701, 2))
		hdr := map[string]string{"Content-Type": "application/json"}

		stGap1, bodyGap1 := sendRealStoreHTTP(t, pGap, mmGap, http.MethodPost, "api.pause.local", "/jobs", hdr, live1)
		stOpen1, bodyOpen1 := sendRealStoreHTTP(t, pOpen, mmOpen, http.MethodPost, "api.pause.local", "/jobs", hdr, live1)
		if stGap1 != http.StatusOK || bodyGap1 != `{"seq":"p1"}` || stOpen1 != stGap1 || bodyOpen1 != bodyGap1 {
			t.Fatalf("call 1 parity mismatch: gap=(%d,%q) open=(%d,%q), want both (200,p1)",
				stGap1, bodyGap1, stOpen1, bodyOpen1)
		}

		stGap2, bodyGap2 := sendRealStoreHTTP(t, pGap, mmGap, http.MethodPost, "api.pause.local", "/jobs", hdr, live2)
		stOpen2, bodyOpen2 := sendRealStoreHTTP(t, pOpen, mmOpen, http.MethodPost, "api.pause.local", "/jobs", hdr, live2)
		if stGap2 == http.StatusOK || stOpen2 == http.StatusOK {
			t.Fatalf("call 2 parity mismatch: gap=(%d,%q) open=(%d,%q), want both refused",
				stGap2, bodyGap2, stOpen2, bodyOpen2)
		}
	})

	t.Run("non_narrow_outside_heartbeat_with_changed_header_serves_in_gap", func(t *testing.T) {
		// Outside HTTP write with changing timestamp body (distinct answers p1/p2)
		// must enforce present-pause-only in the closed-window gap and never steal
		// Pause 2's recording.
		t1 := makeOutsidePauseTestMock("cw-hb-t1", "/t/1", `{"t":1}`, base.Add(12*time.Second))
		hb1 := makeRealStoreHTTPMock("cw-hb-p1", http.MethodPost, "api.pause.local", "/hb",
			map[string]string{"Content-Type": "application/json"},
			fmt.Sprintf(`{"at":%q,"op":"ping"}`, base.Add(20*time.Second).Format(time.RFC3339)),
			`{"hb":"p1"}`, base.Add(20*time.Second))
		hb1.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
		hb1.TestModeInfo.IsFiltered = false
		hb1.TestModeInfo.Lifetime = models.LifetimeSession
		hb1.TestModeInfo.Consume = models.ConsumeCursorSaturate
		hb2 := makeRealStoreHTTPMock("cw-hb-p2", http.MethodPost, "api.pause.local", "/hb",
			map[string]string{"Content-Type": "application/json"},
			fmt.Sprintf(`{"at":%q,"op":"ping"}`, base.Add(40*time.Second).Format(time.RFC3339)),
			`{"hb":"p2"}`, base.Add(40*time.Second))
		hb2.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
		hb2.TestModeInfo.IsFiltered = false
		hb2.TestModeInfo.Lifetime = models.LifetimeSession
		hb2.TestModeInfo.Consume = models.ConsumeCursorSaturate

		mm, _ := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, []*models.Mock{hb1, hb2})
		mm.SetExactMatching(true)
		liveNow := base.Add(24 * time.Hour)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		parser := httpint.New(zap.NewNop())

		mm.SetFilteredMocksWithWindow([]*models.Mock{t1}, windows[0].Start, windows[0].End)
		mm.CloseActiveTestWindow()

		liveTS := liveNow.Format(time.RFC3339)
		st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/hb",
			map[string]string{"Content-Type": "application/json"},
			fmt.Sprintf(`{"at":%q,"op":"ping"}`, liveTS))
		if st != http.StatusOK || body != `{"hb":"p1"}` {
			t.Fatalf("pause 1 gap POST /hb: got (%d, %q), want (200, hb p1)", st, body)
		}
		// Extra call in Pause 1 gap with a new timestamp MUST NOT steal Pause 2's hb2.
		st2, body2 := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/hb",
			map[string]string{"Content-Type": "application/json"},
			fmt.Sprintf(`{"at":%q,"op":"ping"}`, liveNow.Add(time.Minute).Format(time.RFC3339)))
		if st2 == http.StatusOK {
			t.Fatalf("pause 1 gap extra POST /hb MUST refuse (never steal hb2): got (%d, %q)", st2, body2)
		}
	})

	t.Run("q20_real_http_parser_a_a_b_and_q18_plain_ok_repeat_in_gap", func(t *testing.T) {
		t1 := makeOutsidePauseTestMock("cw-q20-t1", "/t/1", `{"t":1}`, base.Add(12*time.Second))
		recA := makeOutsidePauseHTTPMock("cw-q20-a", "/orders",
			fmt.Sprintf(`{"tenant":"alpha","id":%q}`, uuidFor(801, 1)), `{"order":"A-101"}`, base.Add(20*time.Second))
		recB := makeOutsidePauseHTTPMock("cw-q20-b", "/orders",
			fmt.Sprintf(`{"tenant":"beta","id":%q}`, uuidFor(802, 1)), `{"order":"B-202"}`, base.Add(21*time.Second))
		ok1 := makeOutsidePauseHTTPMock("cw-q18-ok1", "/ping",
			fmt.Sprintf(`{"at":%q,"svc":"worker"}`, base.Add(22*time.Second).Format(time.RFC3339)),
			`{"ok":true}`, base.Add(22*time.Second))
		ok2 := makeOutsidePauseHTTPMock("cw-q18-ok2", "/ping",
			fmt.Sprintf(`{"at":%q,"svc":"worker"}`, base.Add(23*time.Second).Format(time.RFC3339)),
			`{"ok":true}`, base.Add(23*time.Second))

		mm, _ := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, []*models.Mock{recA, recB, ok1, ok2})
		mm.SetExactMatching(true)
		liveNow := base.Add(24 * time.Hour)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		parser := httpint.New(zap.NewNop())

		mm.SetFilteredMocksWithWindow([]*models.Mock{t1}, windows[0].Start, windows[0].End)
		mm.CloseActiveTestWindow()

		hdr := map[string]string{"Content-Type": "application/json"}
		// Q20 A, A, B through real HTTP/1.1 parser:
		st1, b1 := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/orders", hdr,
			fmt.Sprintf(`{"tenant":"alpha","id":%q}`, uuidFor(901, 1)))
		if st1 != http.StatusOK || b1 != `{"order":"A-101"}` {
			t.Fatalf("Q20 call 1 (A): got (%d, %q), want (200, A-101)", st1, b1)
		}
		st2, b2 := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/orders", hdr,
			fmt.Sprintf(`{"tenant":"alpha","id":%q}`, uuidFor(901, 2)))
		if st2 == http.StatusOK {
			t.Fatalf("Q20 call 2 (extra A) MUST refuse (never steal B-202): got (%d, %q)", st2, b2)
		}
		st3, b3 := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/orders", hdr,
			fmt.Sprintf(`{"tenant":"beta","id":%q}`, uuidFor(902, 1)))
		if st3 != http.StatusOK || b3 != `{"order":"B-202"}` {
			t.Fatalf("Q20 call 3 (B): got (%d, %q), want (200, B-202)", st3, b3)
		}

		// Q18 plain-OK heartbeat repeats 1, 2, 3, 3, 3 in closed-window gap:
		for i := 0; i < 5; i++ {
			st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/ping", hdr,
				fmt.Sprintf(`{"at":%q,"svc":"worker"}`, liveNow.Add(time.Duration(i)*time.Second).Format(time.RFC3339)))
			if st != http.StatusOK || body != `{"ok":true}` {
				t.Fatalf("Q18 plain-OK heartbeat call %d: got (%d, %q), want (200, ok)", i+1, st, body)
			}
		}
	})
}

func TestClosedWindowSharedCure_B1_StartupRestoreAndSDKScopeClose(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "test-2", Start: base.Add(30 * time.Second), End: base.Add(35 * time.Second)},
	}

	t.Run("http_startup_per_test_mock_restored_across_test_1_and_test_2_gaps", func(t *testing.T) {
		boot := makeOutsidePauseTestMock("cw-b1-boot-http", "/settings", `{"cfg":"v1"}`, base.Add(2*time.Second))
		t1 := makeOutsidePauseTestMock("cw-b1-t1-http", "/t/1", `{"t":1}`, base.Add(12*time.Second))
		t2 := makeOutsidePauseTestMock("cw-b1-t2-http", "/t/2", `{"t":2}`, base.Add(32*time.Second))

		mm, _ := setupOutsidePauseStore(t, windows, []*models.Mock{boot, t1, t2}, nil)
		mm.SetExactMatching(true)
		parser := httpint.New(zap.NewNop())

		// Boot consumes LifetimePerTest startup mock via DeleteFilteredMock -> startup tier.
		st0, b0 := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.pause.local", "/settings", nil, "")
		if st0 != http.StatusOK || b0 != `{"cfg":"v1"}` {
			t.Fatalf("boot call: got (%d, %q), want (200, cfg v1)", st0, b0)
		}

		// Test 1 stages (restoring reusable startup mock) then closes -> Gap 1 MUST still answer!
		mm.SetMocksWithWindow([]*models.Mock{boot, t1}, nil, windows[0].Start, windows[0].End)
		mm.CloseActiveTestWindow()
		st1, b1 := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.pause.local", "/settings", nil, "")
		if st1 != http.StatusOK || b1 != `{"cfg":"v1"}` {
			t.Fatalf("gap 1 after test 1 restore: got (%d, %q), want (200, cfg v1)", st1, b1)
		}

		// Test 2 stages (restoring startup mock again) then closes -> Gap 2 MUST still answer!
		mm.SetMocksWithWindow([]*models.Mock{boot, t2}, nil, windows[1].Start, windows[1].End)
		mm.CloseActiveTestWindow()
		st2, b2 := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.pause.local", "/settings", nil, "")
		if st2 != http.StatusOK || b2 != `{"cfg":"v1"}` {
			t.Fatalf("gap 2 after test 2 restore: got (%d, %q), want (200, cfg v1)", st2, b2)
		}
	})

	t.Run("sdk_scope_close_clears_unscoped_spent_for_count_2_between_scopes", func(t *testing.T) {
		boot := makeOutsidePauseTestMock("cw-sdk-boot", "/boot", `{"ok":1}`, base.Add(2*time.Second))
		t1 := makeOutsidePauseTestMock("cw-sdk-t1", "/t/1", `{"t":1}`, base.Add(12*time.Second))

		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow([]*models.Mock{boot, t1}, nil, models.BaseTime, base.Add(time.Hour))
		mm.SetExactMatching(true)
		mm.SetScopedSuite(true)

		if !mm.DeleteFilteredMock(*boot) {
			t.Fatal("initial between-scopes DeleteFilteredMock returned false")
		}
		if !mm.MockSpent(boot.Name) {
			t.Fatal("expected MockSpent(cw-sdk-boot) == true before scope close")
		}

		// Open and close SDK scope -> scope close restages and clears unscopedSpent.
		mm.SetScopeMocks([]*models.Mock{t1}, nil, true)
		mm.SetScopeMocks([]*models.Mock{boot, t1}, nil, false)
		if mm.MockSpent(boot.Name) {
			t.Fatal("SDK scope close must clear unscopedSpent so -count=2 between scopes can answer")
		}
		pool, _, ok := integrations.OutsideTestPool(mm, models.HTTP)
		if !ok || !outsidePoolHasName(pool, boot.Name) {
			t.Fatalf("after SDK scope close, OutsideTestPool must include %s; got ok=%v names=%v", boot.Name, ok, mockNamesOf(pool))
		}
	})

	t.Run("q17_random_fast_vs_full_parity_across_window_transitions", func(t *testing.T) {
		p0 := makeOutsidePauseHTTPMock("cw-q17-p0", "/q17", `{"k":0}`, `{"r":0}`, base.Add(2*time.Second))
		p1a := makeOutsidePauseHTTPMock("cw-q17-p1a", "/q17", `{"k":1}`, `{"r":1}`, base.Add(18*time.Second))
		p1b := makeOutsidePauseHTTPMock("cw-q17-p1b", "/q17", `{"k":2}`, `{"r":2}`, base.Add(20*time.Second))
		p2 := makeOutsidePauseHTTPMock("cw-q17-p2", "/q17", `{"k":3}`, `{"r":3}`, base.Add(40*time.Second))
		t1 := makeOutsidePauseTestMock("cw-q17-t1", "/t/1", `{"t":1}`, base.Add(12*time.Second))
		t2 := makeOutsidePauseTestMock("cw-q17-t2", "/t/2", `{"t":2}`, base.Add(32*time.Second))

		mm, _ := setupOutsidePauseStore(t, windows, []*models.Mock{t1, t2}, []*models.Mock{p0, p1a, p1b, p2})
		mm.SetExactMatching(true)
		all := []*models.Mock{p0, p1a, p1b, p2}
		// Deterministic LCG across 60 phase/consume transitions.
		state := uint64(0x5eed1234)
		next := func(n int) int {
			state = state*6364136223846793005 + 1442695040888963407
			return int((state >> 33) % uint64(n))
		}
		usedExpected := map[string]bool{}
		for step := 0; step < 60; step++ {
			switch next(5) {
			case 0:
				mm.SetFilteredMocksWithWindow([]*models.Mock{t1}, windows[0].Start, windows[0].End)
				delete(usedExpected, p0.Name)
			case 1:
				mm.SetFilteredMocksWithWindow([]*models.Mock{t2}, windows[1].Start, windows[1].End)
				delete(usedExpected, p0.Name)
			case 2:
				mm.CloseActiveTestWindow()
			case 3:
				mk := all[next(len(all))]
				if integrations.IsOutsideTest(mm) {
					if mm.MarkMockAsUsed(*mk) {
						usedExpected[mk.Name] = true
					}
				}
			case 4:
				mk := all[next(len(all))]
				if integrations.IsOutsideTest(mm) {
					if mm.UpdateUnFilteredMock(mk, mk.ShallowCopy()) {
						usedExpected[mk.Name] = true
					}
				}
			}
			// Fast predicate IsOutsideTest MUST equal OutsideTestPool ok and OutsideTestView and heldScope.
			fast := integrations.IsOutsideTest(mm)
			view := integrations.OutsideTestView(mm)
			pool, _, fullOK := integrations.OutsideTestPool(mm, models.HTTP)
			call := mm.MarkCallRound()
			held, _ := mm.HoldToRound(call)
			heldFast := integrations.IsOutsideTest(held)
			if fast != fullOK || fast != view || fast != heldFast {
				t.Fatalf("step %d parity mismatch: IsOutsideTest=%v OutsideTestView=%v OutsideTestPool.ok=%v held=%v",
					step, fast, view, fullOK, heldFast)
			}
			if fast {
				// Unused mocks must always precede used mocks in OutsideTestPool.
				seenUsed := false
				for _, mk := range pool {
					u := mm.OutsideUsed(mk.Name)
					if u != usedExpected[mk.Name] {
						t.Fatalf("step %d OutsideUsed(%s)=%v want %v", step, mk.Name, u, usedExpected[mk.Name])
					}
					if u {
						seenUsed = true
					} else if seenUsed {
						t.Fatalf("step %d unused mock %s appeared after used mock in pool %v", step, mk.Name, mockNamesOf(pool))
					}
				}
			}
		}
	})

	t.Run("message_delivery_stays_single_consume_across_staging", func(t *testing.T) {
		t.Cleanup(models.RegisterMessageDelivery(models.HTTP, func(mk *models.Mock) bool {
			return mk != nil && mk.Spec.Metadata["msg_delivery"] == "1"
		}))

		deliv := makeOutsidePauseTestMock("cw-deliv-boot", "/sqs/recv", `{"msg":"only-once"}`, base.Add(2*time.Second))
		deliv.Spec.Metadata["msg_delivery"] = "1"
		t1 := makeOutsidePauseTestMock("cw-deliv-t1", "/t/1", `{"t":1}`, base.Add(12*time.Second))
		t2 := makeOutsidePauseTestMock("cw-deliv-t2", "/t/2", `{"t":2}`, base.Add(32*time.Second))

		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow([]*models.Mock{deliv, t1, t2}, nil, models.BaseTime, base.Add(time.Hour))
		mm.CloseActiveTestWindow()
		mm.SeedRecordedWindows(windows)
		mm.SetExactMatching(true)
		if !mm.DeleteFilteredMock(*deliv) {
			t.Fatal("boot consume of message delivery must succeed once")
		}
		if !mm.MockSpent(deliv.Name) || !mm.bootConsumed(deliv) {
			t.Fatalf("boot-consumed message delivery must be marked spent and bootConsumed; spent=%v boot=%v", mm.MockSpent(deliv.Name), mm.bootConsumed(deliv))
		}
		// Staging Test 1 and closing into Gap 1 must NOT restore a single-consume message delivery.
		mm.SetFilteredMocksWithWindow([]*models.Mock{t1}, windows[0].Start, windows[0].End)
		mm.CloseActiveTestWindow()
		if !mm.MockSpent(deliv.Name) || !mm.bootConsumed(deliv) {
			t.Fatalf("message delivery must stay spent across test staging boundaries; spent=%v boot=%v", mm.MockSpent(deliv.Name), mm.bootConsumed(deliv))
		}
		if mm.DeleteFilteredMock(*deliv) {
			t.Fatal("second consume of boot-consumed message delivery after test staging must be refused")
		}
	})

	t.Run("reset_clears_testFiredAtomic_and_baseWrap_forwards_IsScopedSuite", func(t *testing.T) {
		t1 := makeOutsidePauseTestMock("cw-rst-t1", "/t/1", `{"t":1}`, base.Add(12*time.Second))
		mm, _ := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, nil)
		mm.SetExactMatching(true)
		mm.SetFilteredMocksWithWindow([]*models.Mock{t1}, windows[0].Start, windows[0].End)
		mm.CloseActiveTestWindow()
		if !mm.testFiredAtomic.Load() || !integrations.IsOutsideTest(mm) {
			t.Fatal("expected testFiredAtomic=true and IsOutsideTest=true in closed gap before ResetForReplaySession")
		}
		mm.ResetForReplaySession()
		if mm.testFiredAtomic.Load() {
			t.Fatal("ResetForReplaySession must clear testFiredAtomic immediately")
		}
		// Set 2 initial staging without SeedRecordedWindows consumes boundaryPending and clears testWindows.
		mm.SetMocksWithWindow([]*models.Mock{t1}, nil, models.BaseTime, time.Time{})
		if integrations.IsOutsideTest(mm) {
			t.Fatal("after ResetForReplaySession + unscheduled Set 2 initial staging, IsOutsideTest must return false")
		}
		mm.SetScopedSuite(true)
		call := mm.MarkCallRound()
		held, _ := mm.HoldToRound(call)
		if !integrations.IsScopedSuite(held) {
			t.Fatal("heldScope must forward IsScopedSuite=true")
		}
		wrapped := &baseMockDbWrap{MockMemDb: mm}
		if !integrations.IsScopedSuite(wrapped) {
			t.Fatal("BaseMockDb wrapper must forward IsScopedSuite=true")
		}
	})
}

// TestClosedWindowSharedCure_PreSendAnnouncedGateClosed verifies the exact
// "next test announced, its recordings served (ServeExactTestPreSend), gate
// still closed" state (INBOX 13:16 #3):
//   - CurrentPauseIndex reports Pause 1 (between Test 1 and Test 2), never Pause 2.
//   - Every store and heldScope door reports outside=true, IsTestWindowActive=false,
//     and MockSpent reflects the gap pool (preSendPool), even when TrackerAhead is
//     true for the announced test.
//   - Once ReleaseExactTest opens the gate, fresh calls flip cleanly to inside Test 2.
func TestClosedWindowSharedCure_PreSendAnnouncedGateClosed(t *testing.T) {
	base := time.Date(2026, 12, 27, 13, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "test-2", Start: base.Add(30 * time.Second), End: base.Add(35 * time.Second)},
	}
	p1 := makeOutsidePauseTestMock("cw-ps-p1", "/gap", `{"r":"p1"}`, base.Add(20*time.Second))
	t1 := makeOutsidePauseTestMock("cw-ps-t1", "/t/1", `{"t":1}`, base.Add(12*time.Second))
	t2 := makeOutsidePauseTestMock("cw-ps-t2", "/t/2", `{"t":2}`, base.Add(32*time.Second))

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedRecordedWindows(windows)
	mm.SetMocksWithWindow([]*models.Mock{t1, t2}, []*models.Mock{p1}, models.BaseTime, base.Add(time.Hour))
	mm.SetExactMatching(true)
	mm.ServeExactPool(models.PoolKeyNone, []string{p1.Name})

	// Run Test 1 and close into Pause 1, spending p1 in Pause 1.
	mm.SetFilteredMocksWithWindow([]*models.Mock{t1}, windows[0].Start, windows[0].End)
	mm.ServeExactTest("test-1", []*models.Mock{t1})
	mm.CloseActiveTestWindow()
	mm.ServeExactPool(models.PoolKeyNone, []string{p1.Name})
	if !mm.DeleteUnFilteredMock(*p1) {
		t.Fatal("Pause 1 consume of p1 must succeed")
	}
	if !mm.MockSpent(p1.Name) {
		t.Fatalf("MockSpent(mm, p1) must be true right after Pause 1 consume; view=%v outside=%v", mm.exactView() != nil, mm.outsideNow() != nil)
	}

	// Now stage + serve Test 2's recordings with ServeExactTestPreSend while
	// the pre-send gate is STILL CLOSED (announced, recordings served, gate closed).
	mm.SetFilteredMocksWithWindow([]*models.Mock{t2}, windows[1].Start, windows[1].End)
	mm.ServeExactTestPreSend("test-2", []*models.Mock{t2}, nil, true, nil, []string{p1.Name})

	// Present pause MUST be Pause 1 (immediately before Test 2), never Pause 2.
	if pause, _, ok := integrations.CurrentPauseIndex(mm); !ok || pause != 1 {
		t.Fatalf("during ServeExactTestPreSend(test-2): CurrentPauseIndex(mm) = (%d, %v), want (1, true)", pause, ok)
	}
	// Every direct MockManager door MUST report outside=true and MockSpent(p1)=true.
	if !integrations.IsOutsideTest(mm) || !integrations.OutsideTestView(mm) || mm.IsTestWindowActive() {
		t.Fatalf("direct doors during preSend: IsOutsideTest=%v OutsideTestView=%v IsTestWindowActive=%v, want (true, true, false)",
			integrations.IsOutsideTest(mm), integrations.OutsideTestView(mm), mm.IsTestWindowActive())
	}
	if _, _, ok := integrations.OutsideTestPool(mm, models.HTTP); !ok {
		t.Fatal("OutsideTestPool(mm) must return ok=true while preSend gate is closed")
	}
	if !mm.MockSpent(p1.Name) {
		vNow := mm.activeReadView()
		t.Fatalf("MockSpent(mm, p1) must remain true while preSend gate is closed; vNow.test=%q psp=%v outside=%v epoch=%d stEpoch=%v",
			vNow.test, vNow.isPreSendPool, vNow.outside != nil, vNow.epoch.Load(), mm.outsideNow())
	}

	// Held call marked while preSend gate is closed (both with TrackerAhead=false and forced TrackerAhead=true):
	for _, forceAhead := range []bool{false, true} {
		call := mm.MarkCallRound()
		held, _ := mm.HoldToRound(call)
		if forceAhead {
			if hs, ok := held.(*heldScope); ok {
				hs.trackerAhead = true
				hs.g.readIn = nil
			}
		}
		if pause, _, ok := integrations.CurrentPauseIndex(held); !ok || pause != 1 {
			t.Fatalf("forceAhead=%v: CurrentPauseIndex(held) = (%d, %v), want (1, true)", forceAhead, pause, ok)
		}
		if !integrations.IsOutsideTest(held) || !integrations.OutsideTestView(held) {
			t.Fatalf("forceAhead=%v: held outside doors = (IsOutsideTest=%v, OutsideTestView=%v), want (true, true)",
				forceAhead, integrations.IsOutsideTest(held), integrations.OutsideTestView(held))
		}
		if _, _, ok := integrations.OutsideTestPool(held, models.HTTP); !ok {
			t.Fatalf("forceAhead=%v: OutsideTestPool(held) must return ok=true", forceAhead)
		}
		if hs, ok := held.(*heldScope); ok {
			if hs.TrackerAhead() {
				t.Fatalf("forceAhead=%v: heldScope.TrackerAhead() must be false while preSend gate is closed", forceAhead)
			}
			if hs.IsTestWindowActive() {
				t.Fatalf("forceAhead=%v: heldScope.IsTestWindowActive() must be false while preSend gate is closed", forceAhead)
			}
			if !hs.MockSpent(p1.Name) {
				t.Fatalf("forceAhead=%v: heldScope.MockSpent(p1) must be true while preSend gate is closed", forceAhead)
			}
		}
	}

	// Release the pre-send gate -> fresh call flips cleanly to inside Test 2.
	mm.ReleaseExactTest("test-2", time.Now())
	if integrations.IsOutsideTest(mm) || integrations.OutsideTestView(mm) || !mm.IsTestWindowActive() {
		t.Fatalf("after ReleaseExactTest: IsOutsideTest=%v OutsideTestView=%v IsTestWindowActive=%v, want (false, false, true)",
			integrations.IsOutsideTest(mm), integrations.OutsideTestView(mm), mm.IsTestWindowActive())
	}
	if _, _, ok := integrations.OutsideTestPool(mm, models.HTTP); ok {
		t.Fatal("after ReleaseExactTest, OutsideTestPool(mm) must return ok=false")
	}
}

type baseMockDbWrap struct {
	integrations.MockMemDb
}

func (w *baseMockDbWrap) BaseMockDb() integrations.MockMemDb { return w.MockMemDb }
