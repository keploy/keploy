package replayer_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func setupRealDiskMySQLManager(t *testing.T, exact bool, staged []*models.Mock, diskMocks []*models.Mock, cutoff time.Time) *proxy.MockManager {
	t.Helper()
	if exact {
		t.Setenv(provenswitch.Env, "1")
	} else {
		t.Setenv(provenswitch.Env, "")
	}
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	for _, m := range diskMocks {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	disk.Finalize()
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SetExactMatching(exact)
	mm.SeedStartupCutoff(cutoff)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetRecordingSource(disk.RangeKeys)
	mm.SetMocksWithWindow(nil, staged, models.BaseTime, cutoff.Add(time.Hour))
	poolNames := make([]string, 0, len(staged))
	for _, m := range staged {
		poolNames = append(poolNames, m.Name)
	}
	mm.ServeExactPool(models.PoolKeyNone, poolNames)
	return mm
}

// TestMySQL_AppStartDiskLookupRealDiskMocks verifies app-start disk lookup on the real
// MockManager + DiskMocks.RangeKeys path: exact on disk beats similar in RAM,
// store recorded order beats resident/disk split, reads repeat last after
// exhaustion, writes refuse once exhausted at app start, and every hit is
// marked consumed for unused-mock retention.
func TestMySQL_AppStartDiskLookupRealDiskMocks(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	for _, exact := range []bool{false, true} {
		mode := "unset_proven"
		if exact {
			mode = "exact"
		}
		for _, isText := range []bool{true, false} {
			proto := "text"
			if !isText {
				proto = "prepared"
			}
			t.Run(mode+"/"+proto+"/disk_before_ram_similar_and_store_order", func(t *testing.T) {
				const prepSQL = "SELECT val FROM boot_cfg WHERE k = ?"
				mkRec := func(name, key string, rows uint64, ts time.Time, lt models.Lifetime) *models.Mock {
					var m *models.Mock
					if isText {
						m = mkAutoLearnQueryMock(name, fmt.Sprintf("SELECT val FROM boot_cfg WHERE k = '%s'", key), rows, ts)
						m.Spec.Metadata["database"] = "shop"
					} else {
						m = mkAutoLearnExecMockWithAuth(name, prepSQL, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: key},
						}, rows, ts, "shop", "app")
					}
					m.TestModeInfo.Lifetime = lt
					return m
				}

				ramSim := mkRec("ram-similar", "other", 1, base.Add(1*time.Second), models.LifetimeSession)
				diskEarly := mkRec("disk-exact-early", "target", 101, base.Add(2*time.Second), models.LifetimeSession)
				stagedLate := mkRec("ram-exact-late", "target", 102, base.Add(3*time.Second), models.LifetimeSession)

				mm := setupRealDiskMySQLManager(t, exact,
					[]*models.Mock{ramSim},
					[]*models.Mock{ramSim, diskEarly, stagedLate},
					base.Add(30*time.Second),
				)

				var req mysql.Request
				var dctx *wire.DecodeContext
				if isText {
					req, dctx = mkAutoLearnQueryLive("SELECT val FROM boot_cfg WHERE k = 'target'")
					dctx.Database = "shop"
				} else {
					req, dctx = mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "target"},
					}, "shop", "app")
				}

				r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
				if err1 != nil || !ok1 || okRowsOf(r1) != 101 {
					t.Fatalf("call 1: want diskEarly(101), got ok=%v rows=%d err=%v miss=%s", ok1, okRowsOf(r1), err1, miss1)
				}
				r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
				if err2 != nil || !ok2 || okRowsOf(r2) != 102 {
					t.Fatalf("call 2: want stagedLate(102) in store order, got ok=%v rows=%d err=%v miss=%s", ok2, okRowsOf(r2), err2, miss2)
				}
				r3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
				if err3 != nil || !ok3 || okRowsOf(r3) != 102 {
					t.Fatalf("call 3: want repeat last stagedLate(102) for read, got ok=%v rows=%d err=%v miss=%s", ok3, okRowsOf(r3), err3, miss3)
				}

				consumed := make(map[string]bool)
				for _, cm := range mm.GetConsumedMocks() {
					consumed[cm.Name] = true
				}
				if !consumed[diskEarly.Name] || !consumed[stagedLate.Name] {
					t.Fatalf("expected both %s and %s in GetConsumedMocks, got %v", diskEarly.Name, stagedLate.Name, consumed)
				}
			})
		}
	}

	t.Run("disk_write_before_similarity_refused_after_exhausted_at_start", func(t *testing.T) {
		ramW := mkAutoLearnQueryMock("ram-w-sim", "INSERT INTO boot_log (k) VALUES ('other')", 1, base.Add(1*time.Second))
		ramW.Spec.Metadata["database"] = "shop"
		ramW.TestModeInfo.Lifetime = models.LifetimeSession
		ramW.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = 10

		diskW := mkAutoLearnQueryMock("disk-w-exact", "INSERT INTO boot_log (k) VALUES ('target')", 1, base.Add(2*time.Second))
		diskW.Spec.Metadata["database"] = "shop"
		diskW.TestModeInfo.Lifetime = models.LifetimeSession
		diskW.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = 99

		mm := setupRealDiskMySQLManager(t, true,
			[]*models.Mock{ramW},
			[]*models.Mock{ramW, diskW},
			base.Add(30*time.Second),
		)

		req, dctx := mkAutoLearnQueryLive("INSERT INTO boot_log (k) VALUES ('target')")
		dctx.Database = "shop"
		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
		if err1 != nil || !ok1 || r1 == nil {
			t.Fatalf("write call 1: want diskW(id=99), got ok=%v err=%v miss=%s", ok1, err1, miss1)
		}
		if okP, _ := r1.Message.(*mysql.OKPacket); okP == nil || okP.LastInsertID != 99 {
			t.Fatalf("write call 1: want LastInsertID=99, got %+v", r1.Message)
		}
		if _, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx); err2 != nil || ok2 {
			t.Fatalf("write call 2 at app start must be refused once exhausted, got ok=%v err=%v", ok2, err2)
		}
	})
}

// TestMySQL_SingleRecordedSlotRequiresAppStartAndUnused verifies that
// singleRecordedSlot only allows a changed lookup value before the first test
// AND only on an unused recording; in any ordinary gap after the first test,
// a never-recorded ID (9) is refused while the recorded ID (7) stays right.
func TestMySQL_SingleRecordedSlotRequiresAppStartAndUnused(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	for _, isText := range []bool{true, false} {
		proto := "text"
		if !isText {
			proto = "prepared"
		}
		t.Run(proto+"/ordinary_gap_refuses_unrecorded_id_9_serves_7", func(t *testing.T) {
			t.Setenv(provenswitch.Env, "1")
			const prepSQL = "SELECT bal FROM accounts WHERE id = ?"
			var rec7, t1Mock *models.Mock
			if isText {
				rec7 = mkAutoLearnQueryMock("gap-acc-7", "SELECT bal FROM accounts WHERE id = 7", 700, base.Add(1*time.Second))
				rec7.Spec.Metadata["database"] = "shop"
				t1Mock = mkAutoLearnQueryMock("t1-other", "SELECT 1", 1, base.Add(5*time.Second))
				t1Mock.Spec.Metadata["database"] = "shop"
			} else {
				rec7 = mkAutoLearnExecMockWithAuth("gap-acc-7", prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(7)},
				}, 700, base.Add(1*time.Second), "shop", "app")
				t1Mock = mkAutoLearnQueryMock("t1-other", "SELECT 1", 1, base.Add(5*time.Second))
				t1Mock.Spec.Metadata["database"] = "shop"
			}
			rec7.TestModeInfo.Lifetime = models.LifetimeSession
			t1Mock.TestModeInfo.Lifetime = models.LifetimePerTest

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SeedRecordedWindows([]models.TestWindow{
				{Start: base.Add(4 * time.Second), End: base.Add(8 * time.Second)},
			})
			mm.SetMocksWithWindow(nil, []*models.Mock{rec7, t1Mock}, models.BaseTime, base.Add(time.Minute))
			mm.ServeExactPool(models.PoolKeyNone, []string{rec7.Name})

			// Open and close test 1 so RunPlace().Reached advances past app start.
			mm.ServeExactTest("T1", []*models.Mock{t1Mock})
			mm.ServeExactPool(models.PoolKeyNone, []string{rec7.Name})

			var req9, req7 mysql.Request
			var dc9, dc7 *wire.DecodeContext
			if isText {
				req9, dc9 = mkAutoLearnQueryLive("SELECT bal FROM accounts WHERE id = 9")
				dc9.Database = "shop"
				req7, dc7 = mkAutoLearnQueryLive("SELECT bal FROM accounts WHERE id = 7")
				dc7.Database = "shop"
			} else {
				req9, dc9 = mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(9)},
				}, "shop", "app")
				req7, dc7 = mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(7)},
				}, "shop", "app")
			}

			// Never-recorded 9 in ordinary gap must be refused even before 7 is called.
			if r9, ok9, _, err9 := replayer.MatchForTest(ctx, zap.NewNop(), req9, mm, dc9); err9 != nil || ok9 {
				t.Fatalf("gap id=9 must be refused, got ok=%v rows=%d err=%v", ok9, okRowsOf(r9), err9)
			}
			// Recorded 7 still answers cleanly.
			if r7, ok7, miss7, err7 := replayer.MatchForTest(ctx, zap.NewNop(), req7, mm, dc7); err7 != nil || !ok7 || okRowsOf(r7) != 700 {
				t.Fatalf("gap id=7 must answer 700, got ok=%v rows=%d err=%v miss=%s", ok7, okRowsOf(r7), err7, miss7)
			}
			// Never-recorded 9 after 7 is used must also stay refused.
			if r9b, ok9b, _, err9b := replayer.MatchForTest(ctx, zap.NewNop(), req9, mm, dc9); err9b != nil || ok9b {
				t.Fatalf("gap id=9 after id=7 must stay refused, got ok=%v rows=%d err=%v", ok9b, okRowsOf(r9b), err9b)
			}
		})

		t.Run(proto+"/app_start_allows_unused_single_slot_refuses_once_used", func(t *testing.T) {
			t.Setenv(provenswitch.Env, "1")
			const prepSQL = "SELECT bal FROM accounts WHERE id = ?"
			var rec7 *models.Mock
			if isText {
				rec7 = mkAutoLearnQueryMock("start-acc-7", "SELECT bal FROM accounts WHERE id = 7", 700, base.Add(1*time.Second))
				rec7.Spec.Metadata["database"] = "shop"
			} else {
				rec7 = mkAutoLearnExecMockWithAuth("start-acc-7", prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(7)},
				}, 700, base.Add(1*time.Second), "shop", "app")
			}
			rec7.TestModeInfo.Lifetime = models.LifetimeSession

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetMocksWithWindow(nil, []*models.Mock{rec7}, models.BaseTime, base.Add(time.Minute))
			mm.ServeExactPool(models.PoolKeyNone, []string{rec7.Name})

			var req7, req9 mysql.Request
			var dc7, dc9 *wire.DecodeContext
			if isText {
				req7, dc7 = mkAutoLearnQueryLive("SELECT bal FROM accounts WHERE id = 7")
				dc7.Database = "shop"
				req9, dc9 = mkAutoLearnQueryLive("SELECT bal FROM accounts WHERE id = 9")
				dc9.Database = "shop"
			} else {
				req7, dc7 = mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(7)},
				}, "shop", "app")
				req9, dc9 = mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(9)},
				}, "shop", "app")
			}

			// Use the single recording for 7 at app start first.
			if r7, ok7, miss7, err7 := replayer.MatchForTest(ctx, zap.NewNop(), req7, mm, dc7); err7 != nil || !ok7 || okRowsOf(r7) != 700 {
				t.Fatalf("start id=7: want 700, got ok=%v rows=%d err=%v miss=%s", ok7, okRowsOf(r7), err7, miss7)
			}
			// Now rec7 is USED: id=9 must NOT reuse it even at app start.
			if r9, ok9, _, err9 := replayer.MatchForTest(ctx, zap.NewNop(), req9, mm, dc9); err9 != nil || ok9 {
				t.Fatalf("start id=9 after rec7 used must be refused, got ok=%v rows=%d err=%v", ok9, okRowsOf(r9), err9)
			}
		})
	}
}

// TestMySQL_OutsideWriteGapRepeatPerCaller verifies outside write repeat by caller identity:
//   - At app start (exhausted start write), a 3rd equal write beyond 2 recordings is refused.
//   - In gaps 1..3 after tests, the same equal write (equal gap write) and same-worker
//     clock-moved heartbeat (clock-moved heartbeat) repeat, while a different caller
//     (different caller in gap) stays refused.
//   - A renamed worker running consistently from app start through gaps 1..3
//     (renamed worker from start) repeats in all gaps because it was the caller
//     that took the recording, whereas a second worker appearing after the
//     first worker took it stays refused.
func TestMySQL_OutsideWriteGapRepeatPerCaller(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	t.Run("write_refused_at_start_equal_answered_in_gap_other_refused", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		w1 := mkAutoLearnQueryMock("seq-w1", "INSERT INTO seq_log (worker_id) VALUES ('w1')", 1, base.Add(1*time.Second))
		w1.Spec.Metadata["database"] = "shop"
		w1.TestModeInfo.Lifetime = models.LifetimeSession
		w1.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = 101

		w2 := mkAutoLearnQueryMock("seq-w2", "INSERT INTO seq_log (worker_id) VALUES ('w1')", 1, base.Add(2*time.Second))
		w2.Spec.Metadata["database"] = "shop"
		w2.TestModeInfo.Lifetime = models.LifetimeSession
		w2.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = 102

		t1 := mkAutoLearnQueryMock("t1-read", "SELECT 1", 1, base.Add(10*time.Second))
		t1.Spec.Metadata["database"] = "shop"
		t1.TestModeInfo.Lifetime = models.LifetimePerTest

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{
			{Start: base.Add(8 * time.Second), End: base.Add(12 * time.Second)},
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{w1, w2, t1}, models.BaseTime, base.Add(time.Minute))
		mm.ServeExactPool(models.PoolKeyNone, []string{w1.Name, w2.Name})

		reqW1, dcW1 := mkAutoLearnQueryLive("INSERT INTO seq_log (worker_id) VALUES ('w1')")
		dcW1.Database = "shop"
		reqW2, dcW2 := mkAutoLearnQueryLive("INSERT INTO seq_log (worker_id) VALUES ('w2')")
		dcW2.Database = "shop"

		// App start: 2 calls succeed (101, 102), 3rd is refused (exhausted start write).
		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), reqW1, mm, dcW1)
		if err1 != nil || !ok1 || r1.Message.(*mysql.OKPacket).LastInsertID != 101 {
			t.Fatalf("start call 1: want 101, got ok=%v err=%v miss=%s", ok1, err1, miss1)
		}
		r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), reqW1, mm, dcW1)
		if err2 != nil || !ok2 || r2.Message.(*mysql.OKPacket).LastInsertID != 102 {
			t.Fatalf("start call 2: want 102, got ok=%v err=%v miss=%s", ok2, err2, miss2)
		}
		if _, ok3, _, err3 := replayer.MatchForTest(ctx, zap.NewNop(), reqW1, mm, dcW1); err3 != nil || ok3 {
			t.Fatalf("start call 3 (exhausted start write) must be refused, got ok=%v err=%v", ok3, err3)
		}

		// Gaps 1..3: equal write (equal gap write) answers; other worker (seqwgapother) refused.
		for gap := 1; gap <= 3; gap++ {
			mm.ServeExactTest(fmt.Sprintf("T%d", gap), []*models.Mock{t1})
			mm.ServeExactPool(models.PoolKeyNone, []string{w1.Name, w2.Name})
			rg, okg, missg, errg := replayer.MatchForTest(ctx, zap.NewNop(), reqW1, mm, dcW1)
			if errg != nil || !okg || rg.Message.(*mysql.OKPacket).LastInsertID != 102 {
				t.Fatalf("gap %d equal write: want 102, got ok=%v err=%v miss=%s", gap, okg, errg, missg)
			}
			if _, okOther, _, errOther := replayer.MatchForTest(ctx, zap.NewNop(), reqW2, mm, dcW2); errOther != nil || okOther {
				t.Fatalf("gap %d other write must be refused, got ok=%v err=%v", gap, okOther, errOther)
			}
		}
	})

	t.Run("heartbeat_and_renamed_worker_by_caller_identity", func(t *testing.T) {
		for _, renamed := range []bool{false, true} {
			name := "same_worker_heartbeat"
			liveWorker := "w1"
			otherWorker := "w2"
			if renamed {
				name = "renamed_worker_heartbeat"
				liveWorker = "w2"
				otherWorker = "w3"
			}
			t.Run(name, func(t *testing.T) {
				t.Setenv(provenswitch.Env, "1")
				hb := mkAutoLearnQueryMock("hb-start",
					"UPDATE heartbeats SET seen_at = '2026-12-25 10:00:00' WHERE worker = 'w1'",
					1, base.Add(-24*time.Hour))
				hb.Spec.Metadata["database"] = "shop"
				hb.TestModeInfo.Lifetime = models.LifetimeSession

				t1 := mkAutoLearnQueryMock("t1-read", "SELECT 1", 1, base.Add(10*time.Second))
				t1.Spec.Metadata["database"] = "shop"
				t1.TestModeInfo.Lifetime = models.LifetimePerTest

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SeedRecordedWindows([]models.TestWindow{
					{Start: base.Add(8 * time.Second), End: base.Add(12 * time.Second)},
				})
				mm.SetMocksWithWindow(nil, []*models.Mock{hb, t1}, models.BaseTime, base.Add(time.Minute))
				mm.ServeExactPool(models.PoolKeyNone, []string{hb.Name})

				// App start: liveWorker takes the start heartbeat with today's clock.
				reqStart, dcStart := mkAutoLearnQueryLive(
					fmt.Sprintf("UPDATE heartbeats SET seen_at = '2026-12-26 10:00:01' WHERE worker = '%s'", liveWorker))
				dcStart.Database = "shop"
				if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqStart, mm, dcStart); err != nil || !ok {
					t.Fatalf("start heartbeat for %s: want ok, got ok=%v err=%v miss=%s", liveWorker, ok, err, miss)
				}

				// Gaps 1..3: same liveWorker with advancing timestamps answers; otherWorker stays refused.
				for gap := 1; gap <= 3; gap++ {
					mm.ServeExactTest(fmt.Sprintf("T%d", gap), []*models.Mock{t1})
					mm.ServeExactPool(models.PoolKeyNone, []string{hb.Name})
					reqGap, dcGap := mkAutoLearnQueryLive(
						fmt.Sprintf("UPDATE heartbeats SET seen_at = '2026-12-26 10:0%d:15' WHERE worker = '%s'", gap, liveWorker))
					dcGap.Database = "shop"
					if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqGap, mm, dcGap); err != nil || !ok {
						t.Fatalf("gap %d heartbeat for %s: want ok, got ok=%v err=%v miss=%s", gap, liveWorker, ok, err, miss)
					}
					// Plain-OK outside heartbeat (LastInsertID==0, no data) is never
					// refused outside a test even for another worker when only one
					// recording exists.
					reqOther, dcOther := mkAutoLearnQueryLive(
						fmt.Sprintf("UPDATE heartbeats SET seen_at = '2026-12-26 10:0%d:20' WHERE worker = '%s'", gap, otherWorker))
					dcOther.Database = "shop"
					if _, okOther, missOther, errOther := replayer.MatchForTest(ctx, zap.NewNop(), reqOther, mm, dcOther); errOther != nil || !okOther {
						t.Fatalf("gap %d plain-OK outside heartbeat for %s must answer OK, got ok=%v err=%v miss=%s", gap, otherWorker, okOther, errOther, missOther)
					}
				}
			})
		}
	})
}

// TestMySQL_NoBackwardGapPollAfterInTestNewerRead verifies that under
// exact matching, once a test serves a newer poll (200), a following gap poll
// never steps backward to an older recording (100) recorded in an earlier gap
// or already served.
func TestMySQL_NoBackwardGapPollAfterInTestNewerRead(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	for _, isText := range []bool{true, false} {
		proto := "text"
		if !isText {
			proto = "prepared"
		}
		t.Run(proto, func(t *testing.T) {
			t.Setenv(provenswitch.Env, "1")
			const prepSQL = "SELECT ver FROM state_tbl WHERE k = ?"
			mkPoll := func(name string, rows uint64, ts time.Time, lt models.Lifetime) *models.Mock {
				var m *models.Mock
				if isText {
					m = mkAutoLearnQueryMock(name, "SELECT ver FROM state_tbl WHERE k = 'cur'", rows, ts)
					m.Spec.Metadata["database"] = "shop"
				} else {
					m = mkAutoLearnExecMockWithAuth(name, prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "cur"},
					}, rows, ts, "shop", "app")
				}
				m.TestModeInfo.Lifetime = lt
				return m
			}

			// Gap 1 recording (after first test starts) holds older 100; Test 2 holds newer 200.
			gapOld100 := mkPoll("gap1-poll-100", 100, base.Add(12*time.Second), models.LifetimeSession)
			t2New200 := mkPoll("t2-poll-200", 200, base.Add(22*time.Second), models.LifetimePerTest)

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SeedRecordedWindows([]models.TestWindow{
				{Start: base.Add(5 * time.Second), End: base.Add(10 * time.Second)},
				{Start: base.Add(20 * time.Second), End: base.Add(25 * time.Second)},
			})
			mm.SetMocksWithWindow(nil, []*models.Mock{gapOld100, t2New200}, models.BaseTime, base.Add(time.Minute))
			mm.ServeExactTest("T2", []*models.Mock{t2New200})

			var req mysql.Request
			var dctx *wire.DecodeContext
			if isText {
				req, dctx = mkAutoLearnQueryLive("SELECT ver FROM state_tbl WHERE k = 'cur'")
				dctx.Database = "shop"
			} else {
				req, dctx = mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "cur"},
				}, "shop", "app")
			}

			// Inside T2: serves 200 (sets read high-water mark to t=22s, fromOutside=false).
			r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
			if err1 != nil || !ok1 || okRowsOf(r1) != 200 {
				t.Fatalf("in-test poll: want 200, got ok=%v rows=%d err=%v miss=%s", ok1, okRowsOf(r1), err1, miss1)
			}
			// T2 closes into gap: even though gapOld100 is unserved in the pool,
			// it was recorded after the first test and before 200, so gap must NOT step back to 100.
			mm.ServeExactPool(models.PoolKeyNone, []string{gapOld100.Name})
			r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
			if err2 != nil || !ok2 || okRowsOf(r2) != 200 {
				t.Fatalf("post-test gap poll must stay at 200 (no backward step to 100), got ok=%v rows=%d err=%v miss=%s", ok2, okRowsOf(r2), err2, miss2)
			}
		})
	}
}

// TestMySQL_LockingSelectWorkerAdvancesTestToGap verifies worker locking-read progression:
// a worker locking read (SELECT ... FOR UPDATE SKIP LOCKED) served inside a
// test advances to the next unused worker recording in the following gap.
func TestMySQL_LockingSelectWorkerAdvancesTestToGap(t *testing.T) {
	ctx := context.Background()
	t.Setenv(provenswitch.Env, "1")
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	const q = "SELECT id FROM jobs WHERE status = 'queued' ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED"
	job1 := mkAutoLearnQueryMock("worker-job-1", q, 11, base.Add(1*time.Second))
	job1.Spec.Metadata["database"] = "shop"
	job1.TestModeInfo.Lifetime = models.LifetimeSession

	job2 := mkAutoLearnQueryMock("worker-job-2", q, 22, base.Add(2*time.Second))
	job2.Spec.Metadata["database"] = "shop"
	job2.TestModeInfo.Lifetime = models.LifetimeSession

	t1 := mkAutoLearnQueryMock("t1-own", "SELECT 1", 1, base.Add(5*time.Second))
	t1.Spec.Metadata["database"] = "shop"
	t1.TestModeInfo.Lifetime = models.LifetimePerTest

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetMocksWithWindow(nil, []*models.Mock{job1, job2, t1}, models.BaseTime, base.Add(time.Minute))
	mm.ServeExactWorker([]string{job1.Name, job2.Name})
	mm.ServeExactTest("T1", []*models.Mock{t1})

	req, dctx := mkAutoLearnQueryLive(q)
	dctx.Database = "shop"
	r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
	if err1 != nil || !ok1 || okRowsOf(r1) != 11 {
		t.Fatalf("in-test locking select: want job1(11), got ok=%v rows=%d err=%v miss=%s", ok1, okRowsOf(r1), err1, miss1)
	}
	mm.ServeExactPool(models.PoolKeyNone, []string{job1.Name, job2.Name})
	r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
	if err2 != nil || !ok2 || okRowsOf(r2) != 22 {
		t.Fatalf("following gap locking select: want job2(22), got ok=%v rows=%d err=%v miss=%s", ok2, okRowsOf(r2), err2, miss2)
	}
}

// TestMySQL_MappedNeighbourNeverTakenByChangedCall verifies
// mapping-file ownership via integrations.BorrowedByChangedCall: when a
// mapping file assigns shared recordings to T1 (e.g. overlapping requests
// under static deduplication), T2's own app-made call (fresh UUID + clock
// timestamp) is still served, while a call with an unclear changed business
// value (amount) skips the neighbour-mapped recording.
func TestMySQL_MappedNeighbourNeverTakenByChangedCall(t *testing.T) {
	ctx := context.Background()
	t.Setenv(provenswitch.Env, "1")
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	r1 := mkAutoLearnQueryMock("t1-ins-1",
		"INSERT INTO payments (id, created_at, amount) VALUES ('550e8400-e29b-41d4-a716-446655440001', '2026-12-26 10:00:05', 500)",
		101, base.Add(5*time.Second))
	r1.Spec.Metadata["database"] = "shop"
	r1.TestModeInfo.Lifetime = models.LifetimePerTest
	r1.TestModeInfo.Concurrent = true

	r2 := mkAutoLearnQueryMock("t1-ins-2",
		"INSERT INTO payments (id, created_at, amount) VALUES ('6ba7b810-9dad-41d1-80b4-00c04fd430c8', '2026-12-26 10:00:06', 500)",
		102, base.Add(6*time.Second))
	r2.Spec.Metadata["database"] = "shop"
	r2.TestModeInfo.Lifetime = models.LifetimePerTest
	r2.TestModeInfo.Concurrent = true

	t2Own := mkAutoLearnQueryMock("t2-read-1", "SELECT 1", 1, base.Add(15*time.Second))
	t2Own.Spec.Metadata["database"] = "shop"
	t2Own.TestModeInfo.Lifetime = models.LifetimePerTest

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(time.Hour), true })
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range []*models.Mock{r1, r2, t2Own} {
			mc := m
			visit(mc.Name, func() (*models.Mock, error) { return mc, nil })
		}
		return nil
	})
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "T1", Start: base.Add(1 * time.Second), End: base.Add(10 * time.Second)},
		{TestCase: "T2", Start: base.Add(12 * time.Second), End: base.Add(20 * time.Second)},
	})
	mm.SetMocksWithWindow([]*models.Mock{r1, r2, t2Own}, nil, models.BaseTime, base.Add(time.Minute))
	mm.SetOwnersFromMappingFile(true)
	mm.SetPoolTests(map[string][]string{
		"T1": {r1.Name, r2.Name},
		"T2": {t2Own.Name},
	})
	mm.SetColdCacheOwners(map[string]string{
		r1.Name:    "T1",
		r2.Name:    "T1",
		t2Own.Name: "T2",
	}, nil, nil, false)
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.ServeExactTest("T2", []*models.Mock{t2Own, r1, r2})

	// Inside T2: a call with a changed business value (amount 500 -> 999)
	// must skip T1's mapped recordings via BorrowedByChangedCall.
	reqBadAmt, dcBadAmt := mkAutoLearnQueryLive(
		"INSERT INTO payments (id, created_at, amount) VALUES ('7c9e6679-7425-40de-944b-e07fc1f90ae7', '2026-12-26 11:00:05', 999)")
	dcBadAmt.Database = "shop"
	if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqBadAmt, mm, dcBadAmt); err != nil || ok {
		t.Fatalf("changed business amount inside T2 must skip T1-mapped recordings, got ok=%v resp=%v err=%v", ok, r, err)
	}

	// Inside T2: an app-made call (own fresh UUID + moved clock, same amount
	// 500) is NOT changed and MUST be served from the shared T1-mapped pool.
	reqAppMade, dcAppMade := mkAutoLearnQueryLive(
		"INSERT INTO payments (id, created_at, amount) VALUES ('7c9e6679-7425-40de-944b-e07fc1f90ae7', '2026-12-26 11:00:05', 500)")
	dcAppMade.Database = "shop"
	if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqAppMade, mm, dcAppMade); err != nil || !ok || r == nil {
		t.Fatalf("app-made UUID+clock INSERT inside T2 must be served, got ok=%v err=%v miss=%s", ok, err, miss)
	}

	// Inside T1 (owner): exact call still succeeds cleanly.
	mm.ServeExactTest("T1", []*models.Mock{r2})
	reqExact, dcExact := mkAutoLearnQueryLive(
		"INSERT INTO payments (id, created_at, amount) VALUES ('6ba7b810-9dad-41d1-80b4-00c04fd430c8', '2026-12-26 10:00:06', 500)")
	dcExact.Database = "shop"
	if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqExact, mm, dcExact); err != nil || !ok || r == nil {
		t.Fatalf("owner T1 exact call must succeed, got ok=%v err=%v miss=%s", ok, err, miss)
	}
}

// TestMySQL_InsideTestRefusesOutsideUnclearChangedValue verifies
// outside-recording guard via integrations.AllowOutsideRecordingChangedValue: inside an open
// test, a call with an unproved changed value (U11 vs recorded U7) never gets
// an outside-of-test recording (reads or writes, text or prepared, even when
// U7 is the sole unused recording), while exact U7, proven clock-moved diffs,
// and noise-marked fields continue to answer.
func TestMySQL_InsideTestRefusesOutsideUnclearChangedValue(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	for _, isText := range []bool{true, false} {
		proto := "text"
		if !isText {
			proto = "prepared"
		}
		t.Run(proto+"/read_u11_inside_test_refuses_outside_u7", func(t *testing.T) {
			t.Setenv(provenswitch.Env, "1")
			const prepSQL = "SELECT bal FROM accounts WHERE user_id = ?"
			var gapU7, t1Other *models.Mock
			if isText {
				gapU7 = mkAutoLearnQueryMock("gap-read-u7", "SELECT bal FROM accounts WHERE user_id = 'U7'", 700, base.Add(12*time.Second))
				gapU7.Spec.Metadata["database"] = "shop"
			} else {
				gapU7 = mkAutoLearnExecMockWithAuth("gap-read-u7", prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "U7"},
				}, 700, base.Add(12*time.Second), "shop", "app")
			}
			gapU7.TestModeInfo.Lifetime = models.LifetimeSession

			t1Other = mkAutoLearnQueryMock("t1-other", "SELECT 1", 1, base.Add(22*time.Second))
			t1Other.Spec.Metadata["database"] = "shop"
			t1Other.TestModeInfo.Lifetime = models.LifetimePerTest

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SeedRecordedWindows([]models.TestWindow{
				{Start: base.Add(5 * time.Second), End: base.Add(10 * time.Second)},
				{Start: base.Add(20 * time.Second), End: base.Add(25 * time.Second)},
			})
			mm.SetMocksWithWindow(nil, []*models.Mock{gapU7, t1Other}, models.BaseTime, base.Add(time.Minute))
			mm.ServeExactBackground(models.RecordedWithS12Routing, []string{gapU7.Name}, nil)
			mm.ServeExactPool(models.PoolKeyNone, []string{gapU7.Name})
			mm.ServeExactTest("T2", []*models.Mock{t1Other})

			var reqU11, reqU7 mysql.Request
			var dcU11, dcU7 *wire.DecodeContext
			if isText {
				reqU11, dcU11 = mkAutoLearnQueryLive("SELECT bal FROM accounts WHERE user_id = 'U11'")
				dcU11.Database = "shop"
				reqU7, dcU7 = mkAutoLearnQueryLive("SELECT bal FROM accounts WHERE user_id = 'U7'")
				dcU7.Database = "shop"
			} else {
				reqU11, dcU11 = mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "U11"},
				}, "shop", "app")
				reqU7, dcU7 = mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "U7"},
				}, "shop", "app")
			}

			// U11 asked FIRST inside T2 must be REFUSED (must not steal outside U7).
			if r11, ok11, _, err11 := replayer.MatchForTest(ctx, zap.NewNop(), reqU11, mm, dcU11); err11 != nil || ok11 {
				t.Fatalf("in-test U11 must be refused against outside U7, got ok=%v rows=%d err=%v", ok11, okRowsOf(r11), err11)
			}
			// Exact U7 still answers cleanly.
			if r7, ok7, miss7, err7 := replayer.MatchForTest(ctx, zap.NewNop(), reqU7, mm, dcU7); err7 != nil || !ok7 || okRowsOf(r7) != 700 {
				t.Fatalf("in-test exact U7 must answer 700, got ok=%v rows=%d err=%v miss=%s", ok7, okRowsOf(r7), err7, miss7)
			}
		})

		t.Run(proto+"/write_u11_inside_test_refuses_outside_u7", func(t *testing.T) {
			t.Setenv(provenswitch.Env, "1")
			const prepSQL = "INSERT INTO audit_log (user_id) VALUES (?)"
			var gapW7, t1Other *models.Mock
			if isText {
				gapW7 = mkAutoLearnQueryMock("gap-write-u7", "INSERT INTO audit_log (user_id) VALUES ('U7')", 1, base.Add(12*time.Second))
				gapW7.Spec.Metadata["database"] = "shop"
			} else {
				gapW7 = mkAutoLearnExecMockWithAuth("gap-write-u7", prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "U7"},
				}, 1, base.Add(12*time.Second), "shop", "app")
			}
			gapW7.TestModeInfo.Lifetime = models.LifetimeSession

			t1Other = mkAutoLearnQueryMock("t1-other", "SELECT 1", 1, base.Add(22*time.Second))
			t1Other.Spec.Metadata["database"] = "shop"
			t1Other.TestModeInfo.Lifetime = models.LifetimePerTest

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SeedRecordedWindows([]models.TestWindow{
				{Start: base.Add(5 * time.Second), End: base.Add(10 * time.Second)},
				{Start: base.Add(20 * time.Second), End: base.Add(25 * time.Second)},
			})
			mm.SetMocksWithWindow(nil, []*models.Mock{gapW7, t1Other}, models.BaseTime, base.Add(time.Minute))
			mm.ServeExactBackground(models.RecordedWithS12Routing, []string{gapW7.Name}, nil)
			mm.ServeExactPool(models.PoolKeyNone, []string{gapW7.Name})
			mm.ServeExactTest("T2", []*models.Mock{t1Other})

			var reqU11, reqU7 mysql.Request
			var dcU11, dcU7 *wire.DecodeContext
			if isText {
				reqU11, dcU11 = mkAutoLearnQueryLive("INSERT INTO audit_log (user_id) VALUES ('U11')")
				dcU11.Database = "shop"
				reqU7, dcU7 = mkAutoLearnQueryLive("INSERT INTO audit_log (user_id) VALUES ('U7')")
				dcU7.Database = "shop"
			} else {
				reqU11, dcU11 = mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "U11"},
				}, "shop", "app")
				reqU7, dcU7 = mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "U7"},
				}, "shop", "app")
			}

			// U11 asked FIRST inside T2 must be REFUSED (must not steal outside U7).
			if r11, ok11, _, err11 := replayer.MatchForTest(ctx, zap.NewNop(), reqU11, mm, dcU11); err11 != nil || ok11 {
				t.Fatalf("in-test write U11 must be refused against outside U7, got ok=%v resp=%v err=%v", ok11, r11, err11)
			}
			// Exact U7 still answers cleanly.
			if r7, ok7, miss7, err7 := replayer.MatchForTest(ctx, zap.NewNop(), reqU7, mm, dcU7); err7 != nil || !ok7 || r7 == nil {
				t.Fatalf("in-test exact write U7 must answer, got ok=%v err=%v miss=%s", ok7, err7, miss7)
			}
		})
	}
}

// TestMySQL_OwnUsedReadRefusesChangedIDAndServesEqual verifies that:
//  1. Once a test's own read recording has been used by its matching call A, a
//     subsequent read for a never-recorded customer ID B (UUID, text id, or
//     number) is refused rather than answered with A's data, while an equal
//     repeat of A still answers.
//  2. If another call took the test's own recording first, a later equal read
//     for A still gets its own recording.
func TestMySQL_OwnUsedReadRefusesChangedIDAndServesEqual(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	uuidA := "550e8400-e29b-41d4-a716-446655440001"
	uuidB := "7c9e6679-7425-40de-944b-e07fc1f90ae7"

	for _, isText := range []bool{true, false} {
		proto := "prepared"
		if isText {
			proto = "text"
		}
		t.Run("a_first_then_changed_b_refused_"+proto, func(t *testing.T) {
			for _, tc := range []struct {
				name string
				valA string
				valB string
			}{
				{"uuid", uuidA, uuidB},
				{"text_id", "U7", "U11"},
				{"number_id", "7", "9"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					prepSQL := "SELECT balance FROM accounts WHERE id = ?"
					var mA *models.Mock
					if isText {
						mA = mkAutoLearnQueryMock("own-a", fmt.Sprintf("SELECT balance FROM accounts WHERE id = '%s'", tc.valA), 101, base.Add(2*time.Second))
						mA.Spec.Metadata["database"] = "shop"
					} else {
						mA = mkAutoLearnExecMockWithAuth("own-a", prepSQL, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: tc.valA},
						}, 101, base.Add(2*time.Second), "shop", "app")
					}
					mA.TestModeInfo.Lifetime = models.LifetimePerTest

					mm := proxy.NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SeedRecordedWindows([]models.TestWindow{
						{TestCase: "T1", Start: base.Add(time.Second), End: base.Add(5 * time.Second)},
					})
					mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
						visit(mA.Name, func() (*models.Mock, error) { return mA, nil })
						return nil
					})
					mm.SetMocksWithWindow([]*models.Mock{mA}, nil, models.BaseTime, base.Add(time.Minute))
					mm.ServeExactPool(models.PoolKeyNone, nil)
					mm.ServeExactTest("T1", []*models.Mock{mA})

					mkLive := func(v string) (mysql.Request, *wire.DecodeContext) {
						if isText {
							r, dc := mkAutoLearnQueryLive(fmt.Sprintf("SELECT balance FROM accounts WHERE id = '%s'", v))
							dc.Database = "shop"
							return r, dc
						}
						return mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: v},
						}, "shop", "app")
					}

					reqA, dcA := mkLive(tc.valA)
					reqB, dcB := mkLive(tc.valB)

					r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), reqA, mm, dcA)
					if err1 != nil || !ok1 || okRowsOf(r1) != 101 {
						t.Fatalf("call 1 exact A: want 101, got ok=%v rows=%d err=%v miss=%s", ok1, okRowsOf(r1), err1, miss1)
					}
					if r2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), reqB, mm, dcB); err2 != nil || ok2 {
						t.Fatalf("call 2 changed B after used own A must be refused, got ok=%v resp=%v err=%v", ok2, r2, err2)
					}
					r3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), reqA, mm, dcA)
					if err3 != nil || !ok3 || okRowsOf(r3) != 101 {
						t.Fatalf("call 3 equal repeat A must still answer 101, got ok=%v rows=%d err=%v miss=%s", ok3, okRowsOf(r3), err3, miss3)
					}
				})
			}
		})

		t.Run("equal_a_still_answers_after_other_call_used_own_"+proto, func(t *testing.T) {
			prepSQL := "SELECT balance FROM accounts WHERE id = ?"
			var mA *models.Mock
			if isText {
				mA = mkAutoLearnQueryMock("own-a", fmt.Sprintf("SELECT balance FROM accounts WHERE id = '%s'", uuidA), 202, base.Add(2*time.Second))
				mA.Spec.Metadata["database"] = "shop"
			} else {
				mA = mkAutoLearnExecMockWithAuth("own-a", prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: uuidA},
				}, 202, base.Add(2*time.Second), "shop", "app")
			}
			mA.TestModeInfo.Lifetime = models.LifetimePerTest

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "T1", Start: base.Add(time.Second), End: base.Add(5 * time.Second)},
			})
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				visit(mA.Name, func() (*models.Mock, error) { return mA, nil })
				return nil
			})
			mm.SetMocksWithWindow([]*models.Mock{mA}, nil, models.BaseTime, base.Add(time.Minute))
			mm.ServeExactPool(models.PoolKeyNone, nil)
			mm.ServeExactTest("T1", []*models.Mock{mA})

			mkLive := func(v string) (mysql.Request, *wire.DecodeContext) {
				if isText {
					r, dc := mkAutoLearnQueryLive(fmt.Sprintf("SELECT balance FROM accounts WHERE id = '%s'", v))
					dc.Database = "shop"
					return r, dc
				}
				return mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: v},
				}, "shop", "app")
			}

			reqA, dcA := mkLive(uuidA)
			reqB, dcB := mkLive(uuidB)

			// First call B consumes unused own recording mA (app-minted UUID).
			if _, _, _, err1 := replayer.MatchForTest(ctx, zap.NewNop(), reqB, mm, dcB); err1 != nil {
				t.Fatalf("call 1 B unexpected err: %v", err1)
			}
			// Equal call A must ALWAYS receive its own recording mA regardless.
			r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), reqA, mm, dcA)
			if err2 != nil || !ok2 || okRowsOf(r2) != 202 {
				t.Fatalf("call 2 equal A after B must still get own recording 202, got ok=%v rows=%d err=%v miss=%s", ok2, okRowsOf(r2), err2, miss2)
			}
		})
	}
}

// TestMySQL_AppStartDiskLookupOrderAndErrorFallback verifies that:
//  1. An unused equal recording already in memory wins before consulting disk.
//  2. A disk lookup error is treated as a miss (never closing the connection).
func TestMySQL_AppStartDiskLookupOrderAndErrorFallback(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	t.Run("unused_ram_equal_wins_before_disk", func(t *testing.T) {
		ramMock := mkAutoLearnQueryMock("ram-equal", "SELECT val FROM boot_cfg WHERE k = 'mode'", 11, base)
		ramMock.Spec.Metadata["database"] = "shop"
		ramMock.TestModeInfo.Lifetime = models.LifetimeSession

		diskMock := mkAutoLearnQueryMock("disk-equal", "SELECT val FROM boot_cfg WHERE k = 'mode'", 22, base.Add(time.Second))
		diskMock.Spec.Metadata["database"] = "shop"
		diskMock.TestModeInfo.Lifetime = models.LifetimeSession

		diskCalls := 0
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			diskCalls++
			visit(diskMock.Name, func() (*models.Mock, error) { return diskMock, nil })
			return nil
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{ramMock}, models.BaseTime, base.Add(time.Minute))
		mm.ServeExactPool(models.PoolKeyNone, []string{ramMock.Name})

		req, dc := mkAutoLearnQueryLive("SELECT val FROM boot_cfg WHERE k = 'mode'")
		dc.Database = "shop"

		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err1 != nil || !ok1 || okRowsOf(r1) != 11 {
			t.Fatalf("call 1: want unused RAM mock rows=11, got ok=%v rows=%d err=%v miss=%s", ok1, okRowsOf(r1), err1, miss1)
		}
		if diskCalls != 0 {
			t.Fatalf("expected unused RAM equal match to skip disk lookup, got diskCalls=%d", diskCalls)
		}
	})

	t.Run("disk_lookup_error_never_closes_connection", func(t *testing.T) {
		otherMock := mkAutoLearnQueryMock("ram-other", "SELECT 1", 1, base)
		otherMock.Spec.Metadata["database"] = "shop"
		otherMock.TestModeInfo.Lifetime = models.LifetimeSession

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			return errors.New("simulated disk read failure")
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{otherMock}, models.BaseTime, base.Add(time.Minute))
		mm.ServeExactPool(models.PoolKeyNone, []string{otherMock.Name})

		req, dc := mkAutoLearnQueryLive("SELECT val FROM boot_cfg WHERE k = 'missing'")
		dc.Database = "shop"

		_, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil {
			t.Fatalf("disk lookup error must never return an error closing the connection, got err=%v", err)
		}
		if ok {
			t.Fatalf("expected miss for unrecorded query when disk errors")
		}
	})
}
