package proxy

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestShapeWideLearn guards all mirror + reviewer edge cases
// on shape-wide learning:
//   - B1: AB-BA deadlock (consumedMu -> swapMu.RLock in recordConsumeLocked)
//     and open-test LifetimeSession mock misattribution into curPauseConsumed.
//   - B2: Pause dirty-flag TOCTOU race and 4096 cap on curPauseConsumed.
//   - B3: ClearAutoLearnedNoise wiping manual ReqBodyNoise (when LearnShape!=nil
//     or when a bare stamped field aliases a manual body.<field> regex).
//   - B4: BackgroundShapeKey producing verb-only HTTP keys ("http|get") and
//     collapsing query-discriminated API endpoints (/?Action=ReceiveMessage vs
//     /?Action=SendMessage) onto "http|post /".
//   - B5: Exact-mode ServeExactTest/ServeExactPool and SetScopeMocksWithReplaced
//     failing to reset learnDirty and refresh openTestOwnedBgShapes.
func TestShapeWideLearn(t *testing.T) {
	t.Run("B1a_recordConsume_must_not_acquire_swapMu_under_consumedMu", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()

		// Non-exact mode (exactView == nil): hold swapMu.Lock() as
		// SetScopeMocksWithReplaced / dropPreviousSetConsumes do, and verify
		// recordConsume completes without blocking on swapMu.RLock() inside
		// consumedMu (AB-BA deadlock).
		mm.swapMu.Lock()
		done := make(chan error, 1)
		go func() {
			done <- mm.recordConsume(models.MockState{
				Name:             "m-deadlock-1",
				Kind:             models.HTTP,
				Lifetime:         models.LifetimeSession,
				ReqBodyNoise:     map[string][]string{"body.tag": {}},
				AutoLearnedNoise: "body.tag",
			}, 0, true)
		}()

		select {
		case err := <-done:
			mm.swapMu.Unlock()
			if err != nil {
				t.Fatalf("unexpected recordConsume error: %v", err)
			}
		case <-time.After(250 * time.Millisecond):
			mm.swapMu.Unlock()
			<-done
			t.Fatalf("B1a: recordConsume blocked waiting for swapMu while holding consumedMu (AB-BA deadlock with SetScopeMocksWithReplaced / dropPreviousSetConsumes)")
		}
	})

	t.Run("B1b_open_test_session_mock_not_stripped_as_pause_consume", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()

		base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
		mT1 := &models.Mock{
			Kind: models.HTTP,
			Name: "t1-main",
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://svc/items"},
				ReqTimestampMock: base.Add(35 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}
		mm.SetMocksWithWindow([]*models.Mock{mT1}, nil, base.Add(30*time.Second), base.Add(50*time.Second))

		// Close test-1 so FirstTestFired=true, then open test-2 (Active=true).
		mm.CloseActiveTestWindow()
		mm.SetMocksWithWindow([]*models.Mock{mT1}, nil, base.Add(90*time.Second), base.Add(110*time.Second))

		// Consume a LifetimeSession mock INSIDE clean open test-2 (Active=true, inScope=false).
		if err := mm.recordConsume(models.MockState{
			Name:             "sess-in-clean-open-test",
			Kind:             models.HTTP,
			Lifetime:         models.LifetimeSession,
			ReqBodyNoise:     map[string][]string{"body.region": {}},
			AutoLearnedNoise: "body.region",
		}, 0, true); err != nil {
			t.Fatalf("recordConsume failed: %v", err)
		}

		// Trigger a startup-excused or unrelated check: curPauseConsumed must
		// NOT contain an open-test session mock.
		mm.learnDirtyMu.RLock()
		_, inPauseSet := mm.curPauseConsumed["sess-in-clean-open-test"]
		mm.learnDirtyMu.RUnlock()
		if inPauseSet {
			t.Fatalf("B1b: open-test LifetimeSession mock was wrongly inserted into curPauseConsumed (gated on !inScope instead of !activeWin)")
		}
	})

	t.Run("B2a_pause_dirty_strips_past_4096_consumed_mocks", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()

		base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
		mm.SetMocksWithWindow(nil, nil, base.Add(30*time.Second), base.Add(50*time.Second))
		mm.CloseActiveTestWindow() // Pause 1: !Active && FirstTestFired

		const total = 4100
		for i := 0; i < total; i++ {
			name := fmt.Sprintf("p1-mock-%04d", i)
			if err := mm.recordConsume(models.MockState{
				Name:             name,
				Kind:             models.HTTP,
				Lifetime:         models.LifetimeSession,
				ReqBodyNoise:     map[string][]string{"body.tag": {}},
				AutoLearnedNoise: "body.tag",
			}, 0, true); err != nil {
				t.Fatalf("recordConsume(%s) failed: %v", name, err)
			}
		}

		// Now refuse a call in the same pause -> ALL 4100 pause mocks (including
		// #4096..#4099 beyond maxKnownBackgroundShapes) must have auto-learned noise stripped.
		mm.NoteRefusedCallShape("http|get /payments/{}", false)

		drained := mm.GetConsumedMocks()
		leaked := 0
		for _, st := range drained {
			if st.AutoLearnedNoise != "" || len(st.ReqBodyNoise) > 0 {
				leaked++
			}
		}
		if leaked > 0 {
			t.Fatalf("B2a: %d of %d pause-consumed mocks retained auto-learned noise after pause refusal (curPauseConsumed capped at 4096)", leaked, total)
		}
	})

	t.Run("B2b_pause_dirty_TOCTOU_concurrent_consume_and_refusal", func(t *testing.T) {
		for round := 0; round < 20; round++ {
			mm := NewMockManager(nil, nil, zap.NewNop())
			base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
			mm.SetMocksWithWindow(nil, nil, base.Add(30*time.Second), base.Add(50*time.Second))
			mm.CloseActiveTestWindow() // Pause 1

			const callers = 64
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(callers + 1)
			for i := 0; i < callers; i++ {
				idx := i
				go func() {
					defer wg.Done()
					<-start
					_ = mm.recordConsume(models.MockState{
						Name:             fmt.Sprintf("r%d-p1-m%d", round, idx),
						Kind:             models.HTTP,
						Lifetime:         models.LifetimeSession,
						ReqBodyNoise:     map[string][]string{"body.tag": {}},
						AutoLearnedNoise: "body.tag",
					}, 0, true)
				}()
			}
			go func() {
				defer wg.Done()
				<-start
				mm.NoteRefusedCallShape("http|get /payments/{}", false)
			}()
			close(start)
			wg.Wait()

			drained := mm.GetConsumedMocks()
			mm.Close()
			for _, st := range drained {
				if st.AutoLearnedNoise != "" || len(st.ReqBodyNoise) > 0 {
					t.Fatalf("B2b (round %d): pause mock %q leaked auto-learned noise across concurrent refusal TOCTOU: %+v", round, st.Name, st)
				}
			}
		}
	})

	t.Run("B3_ClearAutoLearnedNoise_preserves_manual_ReqBodyNoise_and_regex", func(t *testing.T) {
		// B3a: manual regex + empty AutoLearnedNoise must be preserved untouched.
		stManual := models.MockState{
			Name:             "m-manual",
			ReqBodyNoise:     map[string][]string{"body.ts": {"^2026-"}},
			AutoLearnedNoise: "",
		}
		models.ClearAutoLearnedNoise(&stManual)
		if pats := stManual.ReqBodyNoise["body.ts"]; len(pats) != 1 || pats[0] != "^2026-" {
			t.Fatalf("B3a: ClearAutoLearnedNoise wiped manual ReqBodyNoise when AutoLearnedNoise was empty; got %+v", stManual.ReqBodyNoise)
		}

		// B3b: auto-learned bare "region" alongside manual non-empty regex "body.region".
		stMixed := models.MockState{
			Name: "m-mixed",
			ReqBodyNoise: map[string][]string{
				"region":      {},
				"body.region": {"^v[0-9]+$"},
			},
			AutoLearnedNoise: "region",
		}
		models.ClearAutoLearnedNoise(&stMixed)
		if _, hasAuto := stMixed.ReqBodyNoise["region"]; hasAuto {
			t.Fatalf("B3b: expected auto-learned 'region' stripped; got %+v", stMixed.ReqBodyNoise)
		}
		if pats := stMixed.ReqBodyNoise["body.region"]; len(pats) != 1 || pats[0] != "^v[0-9]+$" {
			t.Fatalf("B3b: ClearAutoLearnedNoise deleted manual non-empty regex on 'body.region'; got %+v", stMixed.ReqBodyNoise)
		}
	})

	t.Run("B4_BackgroundShapeKey_verb_only_HTTP_and_query_discriminated_API", func(t *testing.T) {
		if k := models.BackgroundShapeKey("http", "", "", "GET"); k != "" {
			t.Fatalf("B4a: verb-only HTTP summary 'GET' must return empty key, got %q", k)
		}
		if k := models.BackgroundShapeKey("http", "", "", "GET http://"); k != "" {
			t.Fatalf("B4a: targetless HTTP summary 'GET http://' must return empty key, got %q", k)
		}
		kRecv := models.BackgroundShapeKey("http", "", "", "POST https://sqs.us-east-1.amazonaws.com/?Action=ReceiveMessage&QueueUrl=bg-q")
		kSend := models.BackgroundShapeKey("http", "", "", "POST https://sqs.us-east-1.amazonaws.com/?Action=SendMessage&QueueUrl=orders-q")
		if kRecv != "" && kRecv == kSend {
			t.Fatalf("B4b: query-discriminated SQS/AWS RPC calls collapsed to identical BackgroundShapeKey %q (ReceiveMessage vs SendMessage)", kRecv)
		}
	})

	t.Run("B5a_exact_mode_ServeExactTest_and_ServeExactPool_reset_dirty_and_owned", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()

		base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
		mT1 := &models.Mock{
			Kind: models.HTTP,
			Name: "t1-orders",
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "http://svc/orders"},
				ReqTimestampMock: base.Add(35 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}
		mT2 := &models.Mock{
			Kind: models.HTTP,
			Name: "t2-orders",
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "http://svc/orders"},
				ReqTimestampMock: base.Add(95 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(180*time.Second))

		mm.ServeExactTest("test-1", []*models.Mock{mT1})
		mm.NoteRefusedCallShape("http|post /unknown", false)
		if !mm.IsLearnWindowDirty() {
			t.Fatalf("expected test-1 dirty after unexcused refusal")
		}

		mm.ServeExactPool("gap-1", nil)
		if mm.IsLearnWindowDirty() {
			t.Fatalf("B5a: ServeExactPool failed to reset learnDirty after dirty test-1")
		}

		mm.NoteRefusedCallShape("http|post /orders", false)
		mm.ServeExactTest("test-2", []*models.Mock{mT2})
		if mm.IsLearnWindowDirty() {
			t.Fatalf("B5a: ServeExactTest failed to reset learnDirty after dirty pause-1")
		}
		mm.NoteRefusedCallShape("http|post /orders", false)
		if !mm.IsLearnWindowDirty() {
			t.Fatalf("B5a: ServeExactTest did not populate openTestOwnedBgShapes; test-2 own refusal was falsely excused")
		}
	})

	t.Run("B5b_SetScopeMocksWithReplaced_resets_learnDirty_on_window_change", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()

		base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
		m1 := &models.Mock{
			Kind: models.HTTP,
			Name: "scoped-t1",
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "http://svc/orders"},
				ReqTimestampMock: base.Add(10 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}
		m2 := &models.Mock{
			Kind: models.HTTP,
			Name: "scoped-t2",
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "http://svc/orders"},
				ReqTimestampMock: base.Add(40 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}
		mm.SetScopeMocksWithReplaced([]*models.Mock{m1}, nil, true, nil)
		mm.NoteRefusedCallShape("http|post /unknown", false)
		if !mm.IsLearnWindowDirty() {
			t.Fatalf("expected scoped test-1 dirty after unexcused refusal")
		}
		mm.SetScopeMocksWithReplaced(nil, nil, false, nil)
		mm.SetScopeMocksWithReplaced([]*models.Mock{m2}, nil, true, nil)
		if mm.IsLearnWindowDirty() {
			t.Fatalf("B5b: SetScopeMocksWithReplaced failed to reset learnDirty when opening scoped test-2")
		}
	})

	// R4 mirror regressions (prior revision B1, B2, B5a-d).
	t.Run("R4_B1_scoped_suite_pause_refusal_not_misclassified_as_startup", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()

		base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
		mT1 := &models.Mock{
			Kind: models.HTTP,
			Name: "scoped-r4-t1",
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://svc/items/1"},
				ReqTimestampMock: base.Add(10 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}
		mT2 := &models.Mock{
			Kind: models.HTTP,
			Name: "scoped-r4-t2",
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://svc/payments/999"},
				ReqTimestampMock: base.Add(40 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}
		mPause := &models.Mock{
			Kind: models.HTTP,
			Name: "m-pause-1",
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "http://svc/bg"},
				ReqTimestampMock: base.Add(20 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		}

		// Initial stage (before test 1), open test 1, then close test 1 (pause 1).
		mm.SetScopeMocksWithReplaced(nil, []*models.Mock{mPause}, false, nil)
		mm.SetScopeMocksWithReplaced([]*models.Mock{mT1}, []*models.Mock{mPause}, true, nil)
		mm.SetScopeMocksWithReplaced(nil, []*models.Mock{mPause}, false, nil)

		// Consume a pause mock with auto-learned noise, then refuse GET /payments/999.
		_ = mm.recordConsume(models.MockState{
			Name:             "m-pause-1",
			Kind:             models.HTTP,
			Lifetime:         models.LifetimeSession,
			ReqBodyNoise:     map[string][]string{"body.tag": {}},
			AutoLearnedNoise: "body.tag",
		}, 0, true)
		mm.NoteRefusedCallShape("http|get /payments/{}", false)

		if !mm.IsLearnWindowDirty() {
			t.Fatalf("R4 B1: pause refusal in scoped suite must mark pause dirty (not startup)")
		}
		for _, st := range mm.GetConsumedMocks() {
			if st.Name == "m-pause-1" && (st.AutoLearnedNoise != "" || len(st.ReqBodyNoise) > 0) {
				t.Fatalf("R4 B1: scoped pause refusal must strip m-pause-1 auto-learned mark; got %+v", st)
			}
		}

		// Open scoped test 2 owning GET /payments/999: must NOT be poisoned into startupBgShapes.
		mm.SetScopeMocksWithReplaced([]*models.Mock{mT2}, []*models.Mock{mPause}, true, nil)
		mm.NoteRefusedCallShape("http|get /payments/{}", false)
		if !mm.IsLearnWindowDirty() {
			t.Fatalf("R4 B1: pause refusal poisoned startupBgShapes and falsely excused test-2 own GET /payments/999")
		}
	})

	t.Run("R4_B2_exact_view_swap_atomic_with_learn_window_state_race", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()

		base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
		mT1 := &models.Mock{
			Kind: models.HTTP,
			Name: "ex-t1",
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://svc/orders/1"},
				ReqTimestampMock: base.Add(10 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(180*time.Second))

		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				mm.ServeExactTest("test-1", []*models.Mock{mT1})
				mm.ServeExactPool("gap-1", nil)
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 80; i++ {
				mm.NoteRefusedCallShape("http|get /orders/{}", false)
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 80; i++ {
				_ = mm.recordConsume(models.MockState{
					Name:             fmt.Sprintf("m-race-%d", i),
					Kind:             models.HTTP,
					Lifetime:         models.LifetimeSession,
					ReqBodyNoise:     map[string][]string{"body.tag": {}},
					AutoLearnedNoise: "body.tag",
				}, 0, true)
				_ = mm.GetConsumedMocks()
			}
		}()
		wg.Wait()
	})

	t.Run("R4_B5_BackgroundShapeKey_query_discriminators_and_fail_closed", func(t *testing.T) {
		kBg := models.BackgroundShapeKey("http", "", "", "POST https://sqs.us-east-1.amazonaws.com/?Action=ReceiveMessage&QueueUrl=bg-q")
		kOrd := models.BackgroundShapeKey("http", "", "", "POST https://sqs.us-east-1.amazonaws.com/?Action=ReceiveMessage&QueueUrl=orders-q")
		if kBg == "" || kOrd == "" || kBg == kOrd {
			t.Fatalf("R4 B5a: same Action with distinct QueueUrl must produce distinct non-empty keys; got %q vs %q", kBg, kOrd)
		}
		kReord := models.BackgroundShapeKey("http", "", "", "POST https://sqs.us-east-1.amazonaws.com/?QueueUrl=bg-q&Action=ReceiveMessage")
		if kReord != kBg {
			t.Fatalf("R4 B5a: reordered identical query params should canonicalize equally; got %q vs %q", kReord, kBg)
		}
		kHost1 := models.BackgroundShapeKey("http", "", "", "POST sqs.internal:4566/?foo=bar")
		kHost2 := models.BackgroundShapeKey("http", "", "", "POST sqs.internal:4566/?baz=qux")
		if kHost1 != "" && kHost1 == kHost2 {
			t.Fatalf("R4 B5b: scheme-less host:port/?... with different query must not collapse; got %q", kHost1)
		}
		if kDup := models.BackgroundShapeKey("http", "", "", "POST /?Action=SendMessage&Action=ReceiveMessage"); kDup != "" {
			t.Fatalf("R4 B5c: duplicate conflicting Action params must fail closed, got %q", kDup)
		}
		kHealth := models.BackgroundShapeKey("http", "", "", "GET /api/rpc?operationName=Health")
		kCharge := models.BackgroundShapeKey("http", "", "", "GET /api/rpc?operationName=Charge")
		if kHealth != "" && kHealth == kCharge {
			t.Fatalf("R4 B5d: non-root RPC query discriminator must not collapse; got %q", kHealth)
		}
		kCmd1 := models.BackgroundShapeKey("http", "", "", "POST /api?cmd_type=bg")
		kCmd2 := models.BackgroundShapeKey("http", "", "", "POST /api?cmd_type=charge")
		if kCmd1 != "" && kCmd1 == kCmd2 {
			t.Fatalf("R4 B5d: non-root cmd_type query must not collapse; got %q", kCmd1)
		}
	})

	// R5: window dirty flag is reset in ONE place (inside
	// the locked transition); no trailing ResetLearnWindowDirty runs after
	// windowMu.Unlock() to wipe a concurrent refusal.
	t.Run("R5_SA_single_locked_window_reset_no_trailing_wipe", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()

		base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
		mT1 := &models.Mock{
			Kind: models.HTTP,
			Name: "sa-t1",
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "http://svc/orders"},
				ReqTimestampMock: base.Add(10 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}
		mm.SetScopeMocksWithReplaced(nil, nil, false, nil)
		mm.SetScopeMocksWithReplaced([]*models.Mock{mT1}, nil, true, nil)

		// Race closing scope into pause against concurrent pause refusals:
		// every refusal landing after transitionLearnWindow must stay visible
		// (never overwritten by a second trailing ResetLearnWindowDirty).
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				mm.SetScopeMocksWithReplaced(nil, nil, false, nil)
				mm.SetScopeMocksWithReplaced([]*models.Mock{mT1}, nil, true, nil)
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 120; i++ {
				mm.NoteRefusedCallShape("http|get /payments/{}", false)
			}
		}()
		wg.Wait()

		// Deterministic post-transition check on all 7 staging entry points:
		// transition resets dirty=false, then an immediate refusal sets dirty=true.
		mm.SetScopeMocksWithReplaced(nil, nil, false, nil)
		if mm.IsLearnWindowDirty() {
			t.Fatalf("expected clean pause immediately after SetScopeMocksWithReplaced(open=false)")
		}
		mm.NoteRefusedCallShape("http|get /payments/{}", false)
		if !mm.IsLearnWindowDirty() {
			t.Fatalf("expected pause refusal to mark dirty=true")
		}
		mm.SetMocksWithWindow([]*models.Mock{mT1}, nil, base.Add(5*time.Second), base.Add(20*time.Second))
		if mm.IsLearnWindowDirty() {
			t.Fatalf("expected SetMocksWithWindow to reset dirty=false inside locked transition")
		}
		mm.NoteRefusedCallShape("http|post /unknown", false)
		if !mm.IsLearnWindowDirty() {
			t.Fatalf("expected open-test refusal to mark dirty=true")
		}
	})
}

func TestLearnDirty_R2_PauseAndHostIsolation(t *testing.T) {
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	t.Run("pause_or_late_refusal_never_poisons_known_bg_shapes", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		p := &Proxy{logger: zap.NewNop(), mockManager: mm, errChannel: make(chan error, 16)}

		// Test 1 runs (no pre-test-1 calls), closes, and a late business refusal arrives in Pause 1.
		mT1 := newTestHTTPMock("t1-order", "POST", "/orders", models.LifetimePerTest)
		mm.SetMocksWithWindow([]*models.Mock{mT1}, nil, base, base.Add(5*time.Second))
		mm.CloseActiveTestWindow()

		p.SendError(models.ParserError{
			ParserErrorType: models.ErrMockNotFound,
			MismatchReport: &models.MockMismatchReport{
				Protocol:      "HTTP",
				ActualSummary: "GET /payments/999",
			},
		})
		if !mm.IsLearnWindowDirty() {
			t.Fatalf("pause refusal must mark Pause 1 dirty")
		}

		// Test 2 opens owning ONLY POST /orders (NOT GET /payments/999).
		mT2 := newTestHTTPMock("t2-order", "POST", "/orders", models.LifetimePerTest)
		mm.SetMocksWithWindow([]*models.Mock{mT2}, nil, base.Add(10*time.Second), base.Add(15*time.Second))
		if mm.IsLearnWindowDirty() {
			t.Fatalf("Test 2 must start clean")
		}
		p.SendError(models.ParserError{
			ParserErrorType: models.ErrMockNotFound,
			MismatchReport: &models.MockMismatchReport{
				Protocol:      "HTTP",
				ActualSummary: "GET /payments/999",
			},
		})
		if !mm.IsLearnWindowDirty() {
			t.Fatalf("late/pause refusal of GET /payments/999 must NOT poison knownBgShapes or excuse Test 2")
		}
	})

	t.Run("root_rpc_and_cross_host_and_owned_write_isolation", func(t *testing.T) {
		if got := models.BackgroundShapeKey("http", "", "", "POST http://ddb:8000/"); got != "" {
			t.Fatalf("targetless root POST http://ddb:8000/ must return empty key, got %q", got)
		}
		if got := models.BackgroundShapeKey("http", "", "", "GET /"); got != "" {
			t.Fatalf("bare root GET / must return empty key, got %q", got)
		}

		kMetrics := models.BackgroundShapeKey("http", "", "", "GET http://metrics.internal/status")
		kBilling := models.BackgroundShapeKey("http", "", "", "GET http://billing.internal/status")
		if kMetrics == "" || kBilling == "" || kMetrics == kBilling {
			t.Fatalf("distinct hosts must produce distinct non-empty keys; got metrics=%q billing=%q", kMetrics, kBilling)
		}

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		// Pre-test-1 startup poll hits metrics.internal/status and POST http://ddb:8000/.
		mm.NoteRefusedCallShape(kMetrics, false)
		mm.NoteRefusedCallShape(models.BackgroundShapeKey("http", "", "", "POST http://ddb:8000/"), false)

		// Test 1 opens owning billing.internal/status.
		mBill := newTestHTTPMock("t1-billing", "GET", "http://billing.internal/status", models.LifetimePerTest)
		mm.SetMocksWithWindow([]*models.Mock{mBill}, nil, base, base.Add(5*time.Second))

		// Refused metrics.internal/status during Test 1 IS excused.
		mm.NoteRefusedCallShape(kMetrics, false)
		if mm.IsLearnWindowDirty() {
			t.Fatalf("startup metrics.internal/status poll must remain excused")
		}
		// Refused billing.internal/status during Test 1 MUST dirty Test 1.
		mm.NoteRefusedCallShape(kBilling, false)
		if !mm.IsLearnWindowDirty() {
			t.Fatalf("startup metrics.internal/status must NEVER excuse billing.internal/status")
		}

		// Owned mutating POST /orders must NEVER be excused even if seen at startup.
		mm2 := NewMockManager(nil, nil, zap.NewNop())
		defer mm2.Close()
		postOrders := models.BackgroundShapeKey("http", "", "", "POST http://svc/orders")
		mm2.NoteRefusedCallShape(postOrders, false)
		mOwnWrite := newTestHTTPMock("t1-own-post", "POST", "http://svc/orders", models.LifetimePerTest)
		mm2.SetMocksWithWindow([]*models.Mock{mOwnWrite}, nil, base, base.Add(5*time.Second))
		mm2.NoteRefusedCallShape(postOrders, false)
		if !mm2.IsLearnWindowDirty() {
			t.Fatalf("owned mutating POST /orders must NEVER be excused by startupBgShapes")
		}
	})
}
