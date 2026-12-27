package replayer_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestMySQL_ClosedWindowSharedCure_DefaultModeAndGapVsOpenParity reproduces
// the default-mode (KEPLOY_PROVEN unset, exactView == nil) closed-window gap
// on MySQL prepared INSERTs after CloseActiveTestWindow, verifies Guard (3)
// (!hasWindowSchedule in isMySQLScopedMockReplayWithoutExactView) and Guard (4)
// (usage preserved across pauses), and proves gap-vs-open-next-window parity.
func TestMySQL_ClosedWindowSharedCure_DefaultModeAndGapVsOpenParity(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recBase.Add(24 * time.Hour)
	sqlText := "INSERT INTO cw_pause_jobs (worker, run_id) VALUES (?, ?)"

	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recBase.Add(10 * time.Second), End: recBase.Add(15 * time.Second)},
		{TestCase: "test-2", Start: recBase.Add(30 * time.Second), End: recBase.Add(35 * time.Second)},
	}

	mkFixture := func(t *testing.T) (*proxy.MockManager, *models.Mock, *models.Mock) {
		t.Helper()
		m1 := mkPauseExecMock("cw-my-p1", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "worker"},
			{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-000000000101"},
		}, 701, 1, 0x0002, recBase.Add(20*time.Second), nil)
		m2 := mkPauseExecMock("cw-my-p2", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "worker"},
			{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-000000000102"},
		}, 702, 2, 0x0002, recBase.Add(40*time.Second), nil)
		t1 := mkAutoLearnQueryMock("cw-my-t1", "SELECT 1", 1, recBase.Add(12*time.Second))
		t1.Spec.Metadata["database"] = "shop"
		t1.TestModeInfo.Lifetime = models.LifetimePerTest
		t2 := mkAutoLearnQueryMock("cw-my-t2", "SELECT 2", 2, recBase.Add(32*time.Second))
		t2.Spec.Metadata["database"] = "shop"
		t2.TestModeInfo.Lifetime = models.LifetimePerTest

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow([]*models.Mock{t1, t2}, []*models.Mock{m1, m2}, models.BaseTime, recBase.Add(time.Hour))
		mm.SeedRecordedWindows(windows)
		return mm, t1, t2
	}

	callInsert := func(mm *proxy.MockManager, uid string) (bool, uint64, error) {
		req, dc := mkPauseExecLive(sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "worker"},
			{Type: uint16(mysql.FieldTypeString), Value: uid},
		})
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if !ok || err != nil {
			return false, 0, err
		}
		return true, okLastIDOf(resp), nil
	}

	t.Run("closed_window_gap_enforces_pause_guard_and_preserves_usage_across_test_2", func(t *testing.T) {
		mm, t1, t2 := mkFixture(t)

		mm.SetFilteredMocksWithWindow([]*models.Mock{t1}, windows[0].Start, windows[0].End)
		mm.CloseActiveTestWindow()

		// Pause 1 gap call 1: serves id=701.
		ok, id, err := callInsert(mm, "22222222-2222-4222-8222-000000000201")
		if err != nil || !ok || id != 701 {
			t.Fatalf("pause 1 gap call 1: want (ok=true, id=701), got (ok=%v, id=%d, err=%v)", ok, id, err)
		}

		// Pause 1 gap extra call: MUST refuse (no Pause 2 steal, no 701 reuse).
		if ok, id, err := callInsert(mm, "22222222-2222-4222-8222-000000000202"); err == nil && ok {
			t.Fatalf("pause 1 gap extra call MUST refuse, got id=%d", id)
		}

		// Test 2 open -> close: Pause 1's m1 stays used so Pause 2 serves id=702.
		mm.SetFilteredMocksWithWindow([]*models.Mock{t2}, windows[1].Start, windows[1].End)
		mm.CloseActiveTestWindow()

		ok, id, err = callInsert(mm, "22222222-2222-4222-8222-000000000203")
		if err != nil || !ok || id != 702 {
			t.Fatalf("pause 2 gap call 1: want (ok=true, id=702), got (ok=%v, id=%d, err=%v)", ok, id, err)
		}
		if ok, id, err := callInsert(mm, "22222222-2222-4222-8222-000000000204"); err == nil && ok {
			t.Fatalf("pause 2 gap extra call MUST refuse, got id=%d", id)
		}
	})

	t.Run("gap_and_open_next_window_give_same_answer", func(t *testing.T) {
		tsSQL := "INSERT INTO cw_pause_ticks (worker, fired_at) VALUES (?, ?)"
		fmtTS := func(ts time.Time) string { return ts.UTC().Format("2006-01-02 15:04:05") }
		mkTSFixture := func(t *testing.T) (*proxy.MockManager, *models.Mock, *models.Mock) {
			t.Helper()
			p1 := mkPauseExecMock("cw-my-ts-p1", tsSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "worker"},
				{Type: uint16(mysql.FieldTypeString), Value: fmtTS(recBase.Add(20 * time.Second))},
			}, 701, 1, 0x0002, recBase.Add(20*time.Second), nil)
			p2 := mkPauseExecMock("cw-my-ts-p2", tsSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "worker"},
				{Type: uint16(mysql.FieldTypeString), Value: fmtTS(recBase.Add(40 * time.Second))},
			}, 702, 2, 0x0002, recBase.Add(40*time.Second), nil)
			t1 := mkAutoLearnQueryMock("cw-my-ts-t1", "SELECT 1", 1, recBase.Add(12*time.Second))
			t1.Spec.Metadata["database"] = "shop"
			t1.TestModeInfo.Lifetime = models.LifetimePerTest
			t2 := mkAutoLearnQueryMock("cw-my-ts-t2", "SELECT 2", 2, recBase.Add(32*time.Second))
			t2.Spec.Metadata["database"] = "shop"
			t2.TestModeInfo.Lifetime = models.LifetimePerTest

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SetMocksWithWindow([]*models.Mock{t1, t2}, []*models.Mock{p1, p2}, models.BaseTime, recBase.Add(time.Hour))
			mm.SeedRecordedWindows(windows)
			return mm, t1, t2
		}
		callTS := func(mm *proxy.MockManager, ts time.Time) (bool, uint64, error) {
			req, dc := mkPauseExecLive(tsSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "worker"},
				{Type: uint16(mysql.FieldTypeString), Value: fmtTS(ts)},
			})
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if !ok || err != nil {
				return false, 0, err
			}
			return true, okLastIDOf(resp), nil
		}

		mmGap, t1Gap, _ := mkTSFixture(t)
		mmGap.SetFilteredMocksWithWindow([]*models.Mock{t1Gap}, windows[0].Start, windows[0].End)
		mmGap.CloseActiveTestWindow()

		mmOpen, t1Open, t2Open := mkTSFixture(t)
		mmOpen.SetFilteredMocksWithWindow([]*models.Mock{t1Open}, windows[0].Start, windows[0].End)
		mmOpen.CloseActiveTestWindow()
		mmOpen.SetFilteredMocksWithWindow([]*models.Mock{t2Open}, windows[1].Start, windows[1].End)

		okGap1, idGap1, errGap1 := callTS(mmGap, liveNow.Add(1*time.Second))
		okOpen1, idOpen1, errOpen1 := callTS(mmOpen, liveNow.Add(1*time.Second))
		if errGap1 != nil || !okGap1 || errOpen1 != nil || !okOpen1 || idGap1 != 701 || idOpen1 != idGap1 {
			t.Fatalf("call 1 parity mismatch: gap=(ok=%v id=%d err=%v) open=(ok=%v id=%d err=%v)",
				okGap1, idGap1, errGap1, okOpen1, idOpen1, errOpen1)
		}

		okGap2, idGap2, errGap2 := callTS(mmGap, liveNow.Add(2*time.Second))
		okOpen2, idOpen2, errOpen2 := callTS(mmOpen, liveNow.Add(2*time.Second))
		if (errGap2 == nil && okGap2) || (errOpen2 == nil && okOpen2) {
			t.Fatalf("call 2 parity mismatch: gap=(ok=%v id=%d err=%v) open=(ok=%v id=%d err=%v), want both refused",
				okGap2, idGap2, errGap2, okOpen2, idOpen2, errOpen2)
		}
	})

	t.Run("b1_startup_per_test_query_restored_across_test_1_and_test_2_gaps", func(t *testing.T) {
		boot := mkAutoLearnQueryMock("cw-my-b1-boot", "SELECT val FROM app_settings", 42, recBase.Add(2*time.Second))
		boot.Spec.Metadata["database"] = "shop"
		boot.TestModeInfo.Lifetime = models.LifetimePerTest
		t1 := mkAutoLearnQueryMock("cw-my-b1-t1", "SELECT 1", 1, recBase.Add(12*time.Second))
		t1.Spec.Metadata["database"] = "shop"
		t1.TestModeInfo.Lifetime = models.LifetimePerTest
		t2 := mkAutoLearnQueryMock("cw-my-b1-t2", "SELECT 2", 2, recBase.Add(32*time.Second))
		t2.Spec.Metadata["database"] = "shop"
		t2.TestModeInfo.Lifetime = models.LifetimePerTest

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow([]*models.Mock{boot, t1, t2}, nil, models.BaseTime, recBase.Add(time.Hour))
		mm.SeedRecordedWindows(windows)

		callBoot := func(phase string) {
			req, dc := mkPauseQueryLive("SELECT val FROM app_settings")
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil || !ok || resp == nil {
				t.Fatalf("%s: want startup SELECT served, got ok=%v resp=%v err=%v", phase, ok, resp, err)
			}
		}

		// Boot consumes startup mock via DeleteFilteredMock -> startup tier.
		callBoot("boot")
		// Test 1 stages (restoring reusable startup mock) then closes -> Gap 1 MUST still serve!
		mm.SetMocksWithWindow([]*models.Mock{boot, t1}, nil, windows[0].Start, windows[0].End)
		mm.CloseActiveTestWindow()
		callBoot("gap-1")
		// Test 2 stages (restoring startup mock again) then closes -> Gap 2 MUST still serve!
		mm.SetMocksWithWindow([]*models.Mock{boot, t2}, nil, windows[1].Start, windows[1].End)
		mm.CloseActiveTestWindow()
		callBoot("gap-2")
	})

	t.Run("q20_real_mysql_parser_a_a_b_and_q18_plain_ok_repeat_in_gap", func(t *testing.T) {
		recA := mkPauseExecMock("cw-my-q20-a", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "workerA"},
			{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-000000000801"},
		}, 801, 1, 0x0002, recBase.Add(20*time.Second), nil)
		recB := mkPauseExecMock("cw-my-q20-b", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "workerB"},
			{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-000000000802"},
		}, 802, 2, 0x0002, recBase.Add(21*time.Second), nil)
		hbSQL := "UPDATE cw_heartbeats SET seen_at = ? WHERE svc = ?"
		fmtTS := func(ts time.Time) string { return ts.UTC().Format("2006-01-02 15:04:05") }
		hb1 := mkPauseExecMock("cw-my-q18-hb1", hbSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: fmtTS(recBase.Add(22 * time.Second))},
			{Type: uint16(mysql.FieldTypeString), Value: "billing"},
		}, 0, 1, 0x0002, recBase.Add(22*time.Second), nil)
		hb2 := mkPauseExecMock("cw-my-q18-hb2", hbSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: fmtTS(recBase.Add(23 * time.Second))},
			{Type: uint16(mysql.FieldTypeString), Value: "billing"},
		}, 0, 1, 0x0002, recBase.Add(23*time.Second), nil)
		t1 := mkAutoLearnQueryMock("cw-my-q20-t1", "SELECT 1", 1, recBase.Add(12*time.Second))
		t1.Spec.Metadata["database"] = "shop"
		t1.TestModeInfo.Lifetime = models.LifetimePerTest

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow([]*models.Mock{t1}, []*models.Mock{recA, recB, hb1, hb2}, models.BaseTime, recBase.Add(time.Hour))
		mm.SeedRecordedWindows(windows)
		mm.SetFilteredMocksWithWindow([]*models.Mock{t1}, windows[0].Start, windows[0].End)
		mm.CloseActiveTestWindow()

		callW := func(worker, uid string) (bool, uint64, error) {
			req, dc := mkPauseExecLive(sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: worker},
				{Type: uint16(mysql.FieldTypeString), Value: uid},
			})
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if !ok || err != nil {
				return false, 0, err
			}
			return true, okLastIDOf(resp), nil
		}

		// Q20: A -> 801, extra A -> refused (never steals B), B -> 802.
		if ok, id, err := callW("workerA", "44444444-4444-4444-8444-000000000901"); err != nil || !ok || id != 801 {
			t.Fatalf("Q20 A #1: want (true, 801), got (%v, %d, %v)", ok, id, err)
		}
		if ok, id, err := callW("workerA", "44444444-4444-4444-8444-000000000902"); err == nil && ok {
			t.Fatalf("Q20 extra A MUST refuse (never steal B=802), got id=%d", id)
		}
		if ok, id, err := callW("workerB", "44444444-4444-4444-8444-000000000903"); err != nil || !ok || id != 802 {
			t.Fatalf("Q20 B #1: want (true, 802), got (%v, %d, %v)", ok, id, err)
		}

		// Q18: plain-OK heartbeat repeats 1, 2, 3, 3, 3 in closed-window gap.
		for i := 0; i < 5; i++ {
			req, dc := mkPauseExecLive(hbSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: fmtTS(liveNow.Add(time.Duration(i) * time.Second))},
				{Type: uint16(mysql.FieldTypeString), Value: "billing"},
			})
			if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || !ok {
				t.Fatalf("Q18 plain-OK heartbeat #%d: want ok=true, got ok=%v err=%v", i+1, ok, err)
			}
		}
	})

	t.Run("b2_outside_cache_6000_recordings_1_and_200_callers_in_gap", func(t *testing.T) {
		const nRecs = 6000
		pool := make([]*models.Mock, 0, nRecs)
		for i := 0; i < nRecs; i++ {
			m := mkAutoLearnQueryMock(fmt.Sprintf("cw-my-6k-%05d", i), fmt.Sprintf("SELECT %d FROM catalog WHERE k = %d", i, i), uint64(i+1), recBase.Add(20*time.Second+time.Duration(i)*time.Microsecond))
			m.Spec.Metadata["database"] = "shop"
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.IsFiltered = false
			pool = append(pool, m)
		}
		t1 := mkAutoLearnQueryMock("cw-my-6k-t1", "SELECT 999999", 1, recBase.Add(12*time.Second))
		t1.Spec.Metadata["database"] = "shop"
		t1.TestModeInfo.Lifetime = models.LifetimePerTest

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow([]*models.Mock{t1}, pool, models.BaseTime, recBase.Add(time.Hour))
		mm.SeedRecordedWindows(windows)
		mm.SetFilteredMocksWithWindow([]*models.Mock{t1}, windows[0].Start, windows[0].End)
		mm.CloseActiveTestWindow()

		// 1-caller warm-up builds the cached outside snapshot once.
		req0, dc0 := mkPauseQueryLive("SELECT 0 FROM catalog WHERE k = 0")
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req0, mm, dc0); err != nil || !ok {
			t.Fatalf("1-caller warm-up failed: ok=%v err=%v", ok, err)
		}

		// 200 concurrent callers in the gap MUST hit the cached snapshot (no O(200*6000) rebuild).
		start := time.Now()
		var wg sync.WaitGroup
		errCh := make(chan error, 200)
		for i := 0; i < 200; i++ {
			idx := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				req, dc := mkPauseQueryLive(fmt.Sprintf("SELECT %d FROM catalog WHERE k = %d", idx, idx))
				if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || !ok {
					errCh <- fmt.Errorf("caller %d: ok=%v err=%v", idx, ok, err)
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed > 10*time.Second {
			t.Fatalf("200 concurrent gap callers at 6,000 recordings took %v (cache regression?)", elapsed)
		}
	})
}
