package replayer_test

import (
	"context"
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
}
