package replayer_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestMySQL_OutsidePauseGuard_TenRowsParityTable verifies ten live MySQL 8.4
// outside-of-test and open-test parity scenarios across text COM_QUERY and
// prepared COM_STMT_EXECUTE: plain-int counter writes, constant-UUID
// owner isolation, open-test background heartbeats, between-test plain-OK
// heartbeats, and strict in-test isolation controls.
func TestMySQL_OutsidePauseGuard_TenRowsParityTable(t *testing.T) {
	ctx := context.Background()
	recWall := time.Date(2026, 12, 27, 11, 30, 0, 0, time.UTC)

	const (
		uuidRec1  = "11111111-2222-4333-8444-555555550001"
		uuidRec2  = "11111111-2222-4333-8444-555555550002"
		uuidLive1 = "99999999-8888-4777-8666-555555550001"
		uuidA     = "4a7e1c2b-9f3d-4b8a-81e5-2c6d9a0f4b11"
		uuidB     = "8d3f5a9c-2e7b-4c1f-9a4e-7b2c5d8e1a22"
	)

	withOKInfo := func(m *models.Mock, info string, affected uint64) *models.Mock {
		if okP, ok := m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); ok && okP != nil {
			okP.Info = info
			okP.AffectedRows = affected
		}
		return m
	}

	// Case 1: plain-int counter/batch writes (>130B, zero timestamps)
	// at app start AND between tests, both text and prepared, plain-OK and AUTO_INCREMENT.
	t.Run("PlainIntCounterWrites_StartAndBetween", func(t *testing.T) {
		for _, isText := range []bool{true, false} {
			proto := "prepared"
			if isText {
				proto = "text"
			}
			for _, phase := range []string{"start", "between1"} {
				t.Run(proto+"_"+phase, func(t *testing.T) {
					const updPrep = "UPDATE worker_state SET processed_count=?, batch_num=?, status_description='batch-worker-update-over-130-bytes' WHERE worker='main' AND region_code='us-east-1' AND service_owner='team-batch'"
					const insPlainPrep = "INSERT INTO metrics_plain(worker, batch_id, count_val, region_code, service_owner, description_text) VALUES('main', ?, ?, 'us-east-1', 'team-batch', 'prepared-plain-int-write-row-over-130-bytes')"
					const insAutoPrep = "INSERT INTO metrics_auto(worker, batch_id, count_val, region_code, service_owner, description_text) VALUES('main', ?, ?, 'us-east-1', 'team-batch', 'auto-id-plain-int-write-over-130-bytes')"

					mkRecUpd := func(name string, cnt, batch int, ts time.Time) *models.Mock {
						if isText {
							q := fmt.Sprintf("UPDATE worker_state SET processed_count=%d, batch_num=%d, status_description='batch-worker-update-over-130-bytes' WHERE worker='main' AND region_code='us-east-1' AND service_owner='team-batch'", cnt, batch)
							return withOKInfo(mkPauseQueryMock(name, q, 0, 1, 2, ts, nil), "Rows matched: 1  Changed: 1  Warnings: 0", 1)
						}
						return withOKInfo(mkPauseExecMock(name, updPrep, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeLong), Value: int32(cnt)},
							{Type: uint16(mysql.FieldTypeLong), Value: int32(batch)},
						}, 0, 1, 2, ts, nil), "Rows matched: 1  Changed: 1  Warnings: 0", 1)
					}
					mkRecPlainIns := func(name string, batch, cnt int, ts time.Time) *models.Mock {
						if isText {
							q := fmt.Sprintf("INSERT INTO metrics_plain(worker, batch_id, count_val, region_code, service_owner, description_text) VALUES('main', %d, %d, 'us-east-1', 'team-batch', 'prepared-plain-int-write-row-over-130-bytes')", batch, cnt)
							return mkPauseQueryMock(name, q, 0, 1, 2, ts, nil)
						}
						return mkPauseExecMock(name, insPlainPrep, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeLong), Value: int32(batch)},
							{Type: uint16(mysql.FieldTypeLong), Value: int32(cnt)},
						}, 0, 1, 2, ts, nil)
					}
					mkRecAutoIns := func(name string, batch, cnt int, id uint64, ts time.Time) *models.Mock {
						if isText {
							q := fmt.Sprintf("INSERT INTO metrics_auto(worker, batch_id, count_val, region_code, service_owner, description_text) VALUES('main', %d, %d, 'us-east-1', 'team-batch', 'auto-id-plain-int-write-over-130-bytes')", batch, cnt)
							return mkPauseQueryMock(name, q, id, 1, 2, ts, nil)
						}
						return mkPauseExecMock(name, insAutoPrep, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeLong), Value: int32(batch)},
							{Type: uint16(mysql.FieldTypeLong), Value: int32(cnt)},
						}, id, 1, 2, ts, nil)
					}

					t0 := recWall.Add(1 * time.Second)
					t1 := recWall.Add(15 * time.Second)
					mocks := []*models.Mock{
						mkRecUpd("p0-u1", 10, 101, t0),
						mkRecUpd("p0-u2", 11, 102, t0.Add(time.Second)),
						mkRecPlainIns("p0-p1", 101, 10, t0),
						mkRecPlainIns("p0-p2", 102, 11, t0.Add(time.Second)),
						mkRecAutoIns("p0-a1", 101, 10, 1, t0),
						mkRecAutoIns("p0-a2", 102, 11, 2, t0.Add(time.Second)),
						mkRecUpd("p1-u1", 10, 101, t1),
						mkRecUpd("p1-u2", 11, 102, t1.Add(time.Second)),
						mkRecPlainIns("p1-p1", 101, 10, t1),
						mkRecPlainIns("p1-p2", 102, 11, t1.Add(time.Second)),
						mkRecAutoIns("p1-a1", 101, 10, 3, t1),
						mkRecAutoIns("p1-a2", 102, 11, 4, t1.Add(time.Second)),
					}
					mm, tm1, _ := setupPauseManager(t, true, recWall, mocks)
					askUpd := func(cnt, batch int) (mysql.Request, *wire.DecodeContext) {
						if isText {
							return mkPauseQueryLive(fmt.Sprintf("UPDATE worker_state SET processed_count=%d, batch_num=%d, status_description='batch-worker-update-over-130-bytes' WHERE worker='main' AND region_code='us-east-1' AND service_owner='team-batch'", cnt, batch))
						}
						return mkPauseExecLive(updPrep, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeLong), Value: int32(cnt)},
							{Type: uint16(mysql.FieldTypeLong), Value: int32(batch)},
						})
					}
					askPlain := func(batch, cnt int) (mysql.Request, *wire.DecodeContext) {
						if isText {
							return mkPauseQueryLive(fmt.Sprintf("INSERT INTO metrics_plain(worker, batch_id, count_val, region_code, service_owner, description_text) VALUES('main', %d, %d, 'us-east-1', 'team-batch', 'prepared-plain-int-write-row-over-130-bytes')", batch, cnt))
						}
						return mkPauseExecLive(insPlainPrep, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeLong), Value: int32(batch)},
							{Type: uint16(mysql.FieldTypeLong), Value: int32(cnt)},
						})
					}
					askAuto := func(batch, cnt int) (mysql.Request, *wire.DecodeContext) {
						if isText {
							return mkPauseQueryLive(fmt.Sprintf("INSERT INTO metrics_auto(worker, batch_id, count_val, region_code, service_owner, description_text) VALUES('main', %d, %d, 'us-east-1', 'team-batch', 'auto-id-plain-int-write-over-130-bytes')", batch, cnt))
						}
						return mkPauseExecLive(insAutoPrep, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeLong), Value: int32(batch)},
							{Type: uint16(mysql.FieldTypeLong), Value: int32(cnt)},
						})
					}

					if phase == "between1" {
						// Consume Pause 0 auto-id recordings during Pause 0 before entering Pause 1.
						for idx, pair := range [][2]int{{40, 401}, {41, 402}} {
							req, dc := askAuto(pair[1], pair[0])
							if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || !ok || okLastIDOf(resp) == 0 {
								t.Fatalf("p0 auto_ins %d (%s) failed: ok=%v id=%d err=%v miss=%s", idx+1, proto, ok, okLastIDOf(resp), err, miss)
							}
						}
						advanceToPause1(mm, true, tm1, mocks, recWall)
					}

					for idx, pair := range [][2]int{{50, 501}, {51, 502}} {
						// Plain-OK writes (LastInsertID == 0) with never-recorded
						// plain numbers and no clock/UUID diff must be refused
						// between tests (and for INSERT even at app start); row-keyed
						// varying-payload startup UPDATEs stay allowed at app start
						// (matching Fold 30 startup payload behavior).
						req, dc := askUpd(pair[0], pair[1])
						if phase == "between1" {
							if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || (ok && resp != nil) {
								t.Fatalf("upd %d (%s %s) plain-OK changed int must be refused: ok=%v err=%v", idx+1, proto, phase, ok, err)
							}
						} else {
							if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || !ok {
								t.Fatalf("upd %d (%s %s) startup payload update refused: ok=%v err=%v miss=%s", idx+1, proto, phase, ok, err, miss)
							}
						}
						req, dc = askPlain(pair[1], pair[0])
						if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || (ok && resp != nil) {
							t.Fatalf("plain_ins %d (%s %s) plain-OK changed int must be refused: ok=%v err=%v", idx+1, proto, phase, ok, err)
						}
						// Data-bearing AUTO_INCREMENT writes (LastInsertID > 0)
						// continue to claim the present pause's unused recordings.
						req, dc = askAuto(pair[1], pair[0])
						resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
						if err != nil || !ok || okLastIDOf(resp) == 0 {
							t.Fatalf("auto_ins %d (%s %s) failed: ok=%v id=%d err=%v miss=%s", idx+1, proto, phase, ok, okLastIDOf(resp), err, miss)
						}
					}
				})
			}
		}
	})

	// Case 2: A, A, B writes with distinct constant tenant_uuid at app start
	// AND between tests: A2 must NEVER steal B's AUTO_INCREMENT id, and B1
	// MUST still receive its own recorded id.
	t.Run("AAB_ConstantUUIDWrites_NoCrossWorkerSteal", func(t *testing.T) {
		for _, isText := range []bool{true, false} {
			proto := "prepared"
			if isText {
				proto = "text"
			}
			for _, phase := range []string{"start", "between1"} {
				t.Run(proto+"_"+phase, func(t *testing.T) {
					const prepSQL = "INSERT INTO worker_jobs(tenant_uuid, ts, payload) VALUES(?, ?, 'job-run-payload')"
					mkRec := func(name, uid, tsStr string, id uint64, ts time.Time) *models.Mock {
						if isText {
							q := fmt.Sprintf("INSERT INTO worker_jobs(tenant_uuid, ts, payload) VALUES('%s', '%s', 'job-run-payload')", uid, tsStr)
							return mkPauseQueryMock(name, q, id, 1, 2, ts, nil)
						}
						return mkPauseExecMock(name, prepSQL, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: uid},
							{Type: uint16(mysql.FieldTypeString), Value: tsStr},
						}, id, 1, 2, ts, nil)
					}
					ask := func(uid, tsStr string) (mysql.Request, *wire.DecodeContext) {
						if isText {
							return mkPauseQueryLive(fmt.Sprintf("INSERT INTO worker_jobs(tenant_uuid, ts, payload) VALUES('%s', '%s', 'job-run-payload')", uid, tsStr))
						}
						return mkPauseExecLive(prepSQL, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: uid},
							{Type: uint16(mysql.FieldTypeString), Value: tsStr},
						})
					}

					mocks := []*models.Mock{
						mkRec("p0-A", uuidA, "2026-12-27 11:30:01", 1, recWall.Add(1*time.Second)),
						mkRec("p0-B", uuidB, "2026-12-27 11:30:02", 2, recWall.Add(2*time.Second)),
						mkRec("p1-A", uuidA, "2026-12-27 11:30:15", 3, recWall.Add(15*time.Second)),
						mkRec("p1-B", uuidB, "2026-12-27 11:30:16", 4, recWall.Add(16*time.Second)),
					}
					mm, tm1, _ := setupPauseManager(t, true, recWall, mocks)
					wantA, wantB := uint64(1), uint64(2)
					if phase == "between1" {
						// Consume Pause 0 recordings during Pause 0 before entering Pause 1.
						r0A, dc0A := ask(uuidA, "2026-12-27 12:00:01")
						if resp0A, ok0A, miss0A, err0A := replayer.MatchForTest(ctx, zap.NewNop(), r0A, mm, dc0A); err0A != nil || !ok0A || okLastIDOf(resp0A) != 1 {
							t.Fatalf("p0 A (%s): want id=1, got ok=%v id=%d err=%v miss=%s", proto, ok0A, okLastIDOf(resp0A), err0A, miss0A)
						}
						r0B, dc0B := ask(uuidB, "2026-12-27 12:00:02")
						if resp0B, ok0B, miss0B, err0B := replayer.MatchForTest(ctx, zap.NewNop(), r0B, mm, dc0B); err0B != nil || !ok0B || okLastIDOf(resp0B) != 2 {
							t.Fatalf("p0 B (%s): want id=2, got ok=%v id=%d err=%v miss=%s", proto, ok0B, okLastIDOf(resp0B), err0B, miss0B)
						}
						advanceToPause1(mm, true, tm1, mocks, recWall)
						wantA, wantB = 3, 4
					}

					rA1, dcA1 := ask(uuidA, "2026-12-27 12:01:01")
					respA1, okA1, missA1, errA1 := replayer.MatchForTest(ctx, zap.NewNop(), rA1, mm, dcA1)
					if errA1 != nil || !okA1 || okLastIDOf(respA1) != wantA {
						t.Fatalf("A1 (%s %s): want id=%d, got ok=%v id=%d err=%v miss=%s", proto, phase, wantA, okA1, okLastIDOf(respA1), errA1, missA1)
					}

					rA2, dcA2 := ask(uuidA, "2026-12-27 12:01:02")
					respA2, okA2, _, errA2 := replayer.MatchForTest(ctx, zap.NewNop(), rA2, mm, dcA2)
					if errA2 == nil && okA2 && okLastIDOf(respA2) == wantB {
						t.Fatalf("A2 (%s %s) STOLE B's recording id=%d", proto, phase, wantB)
					}

					rB1, dcB1 := ask(uuidB, "2026-12-27 12:01:03")
					respB1, okB1, missB1, errB1 := replayer.MatchForTest(ctx, zap.NewNop(), rB1, mm, dcB1)
					if errB1 != nil || !okB1 || okLastIDOf(respB1) != wantB {
						t.Fatalf("B1 (%s %s): want own id=%d, got ok=%v id=%d err=%v miss=%s", proto, phase, wantB, okB1, okLastIDOf(respB1), errB1, missB1)
					}
				})
			}
		}
	})

	// Case 3: background UPDATE heartbeat arriving DURING an open test must
	// answer OK identically for both text COM_QUERY and prepared
	// COM_STMT_EXECUTE (even with real MySQL OKPacket.Info and AffectedRows=0).
	t.Run("OpenTestBgHeartbeat_TextAndPreparedParity", func(t *testing.T) {
		for _, isText := range []bool{true, false} {
			proto := "prepared"
			if isText {
				proto = "text"
			}
			t.Run(proto, func(t *testing.T) {
				const prepSQL = "UPDATE heartbeats SET seen_at=?, seq=? WHERE worker='hb-main'"
				mkRec := func(name, tsStr string, seq int, aff uint64, ts time.Time) *models.Mock {
					if isText {
						q := fmt.Sprintf("UPDATE heartbeats SET seen_at='%s', seq=%d WHERE worker='hb-main'", tsStr, seq)
						return withOKInfo(mkPauseQueryMock(name, q, 0, 1, 2, ts, nil), "Rows matched: 1  Changed: 0  Warnings: 0", aff)
					}
					return withOKInfo(mkPauseExecMock(name, prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: tsStr},
						{Type: uint16(mysql.FieldTypeLong), Value: int32(seq)},
					}, 0, 1, 2, ts, nil), "Rows matched: 1  Changed: 0  Warnings: 0", aff)
				}
				mocks := []*models.Mock{
					mkRec("p0-hb", "2026-12-27 11:30:01", 1, 0, recWall.Add(1*time.Second)),
					mkRec("p1-hb", "2026-12-27 11:30:15", 2, 0, recWall.Add(15*time.Second)),
				}
				mm, tm1, tm2 := setupPauseManager(t, true, recWall, mocks)
				mm.SetAppClock(func(time.Time) (time.Time, bool) {
					return time.Date(2026, 12, 27, 12, 20, 0, 0, time.UTC), true
				})
				advanceToPause1(mm, true, tm1, mocks, recWall)
				openTest2(mm, true, tm2, recWall)

				var req mysql.Request
				var dc *wire.DecodeContext
				if isText {
					req, dc = mkPauseQueryLive("UPDATE heartbeats SET seen_at='2026-12-27 12:20:01', seq=9 WHERE worker='hb-main'")
				} else {
					req, dc = mkPauseExecLive(prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "2026-12-27 12:20:01"},
						{Type: uint16(mysql.FieldTypeLong), Value: int32(9)},
					})
				}
				if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || !ok {
					t.Fatalf("open-test bg heartbeat (%s) refused: ok=%v err=%v miss=%s", proto, ok, err, miss)
				}
			})
		}
	})

	// Case 4: between-test plain-OK heartbeats (UPDATE with OKPacket.Info AND
	// pure-OK INSERT with LastInsertID=0, Info="") with moved SQL timestamps
	// must answer OK on call #1 AND N+1.
	t.Run("BetweenTestsHeartbeats_FirstCallAndNPlusOne", func(t *testing.T) {
		for _, isText := range []bool{true, false} {
			proto := "prepared"
			if isText {
				proto = "text"
			}
			t.Run(proto, func(t *testing.T) {
				const updPrep = "UPDATE heartbeats SET seen_at=?, seq=?, note='prepared-hb-check' WHERE worker='hb-main'"
				const insPrep = "INSERT INTO hb_pings(worker, tag, ts) VALUES('hb-main', ?, ?)"
				mkUpd := func(name, tsStr string, seq int, ts time.Time) *models.Mock {
					if isText {
						q := fmt.Sprintf("UPDATE heartbeats SET seen_at='%s', seq=%d, note='text-hb-gap' WHERE worker='hb-main'", tsStr, seq)
						return withOKInfo(mkPauseQueryMock(name, q, 0, 1, 2, ts, nil), "Rows matched: 1  Changed: 1  Warnings: 0", 1)
					}
					return withOKInfo(mkPauseExecMock(name, updPrep, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: tsStr},
						{Type: uint16(mysql.FieldTypeLong), Value: int32(seq)},
					}, 0, 1, 2, ts, nil), "Rows matched: 1  Changed: 1  Warnings: 0", 1)
				}
				mkIns := func(name, tag, tsStr string, ts time.Time) *models.Mock {
					if isText {
						q := fmt.Sprintf("INSERT INTO hb_pings(worker, tag, ts) VALUES('hb-main', '%s', '%s')", tag, tsStr)
						return mkPauseQueryMock(name, q, 0, 1, 2, ts, nil)
					}
					return mkPauseExecMock(name, insPrep, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: tag},
						{Type: uint16(mysql.FieldTypeString), Value: tsStr},
					}, 0, 1, 2, ts, nil)
				}

				mocks := []*models.Mock{
					mkUpd("p0-u", "2026-12-26 10:00:01", 1, recWall.Add(1*time.Second)),
					mkUpd("p1-u", "2026-12-26 10:10:01", 4, recWall.Add(15*time.Second)),
					mkIns("p0-i", "rec-start-1", "2026-12-26 10:00:03", recWall.Add(2*time.Second)),
					mkIns("p1-i", "rec-gap-1", "2026-12-26 10:10:01", recWall.Add(16*time.Second)),
				}
				mm, tm1, _ := setupPauseManager(t, true, recWall, mocks)
				advanceToPause1(mm, true, tm1, mocks, recWall)

				for call := 1; call <= 2; call++ {
					tsStr := fmt.Sprintf("2026-12-27 11:10:0%d", call)
					var reqU, reqI mysql.Request
					var dcU, dcI *wire.DecodeContext
					if isText {
						reqU, dcU = mkPauseQueryLive(fmt.Sprintf("UPDATE heartbeats SET seen_at='%s', seq=%d, note='text-hb-gap' WHERE worker='hb-main'", tsStr, 30+call))
						reqI, dcI = mkPauseQueryLive(fmt.Sprintf("INSERT INTO hb_pings(worker, tag, ts) VALUES('hb-main', 'rec-gap-1', '%s')", tsStr))
					} else {
						reqU, dcU = mkPauseExecLive(updPrep, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: tsStr},
							{Type: uint16(mysql.FieldTypeLong), Value: int32(40 + call)},
						})
						reqI, dcI = mkPauseExecLive(insPrep, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: "rec-gap-1"},
							{Type: uint16(mysql.FieldTypeString), Value: tsStr},
						})
					}
					if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqU, mm, dcU); err != nil || !ok {
						t.Fatalf("between1 UPDATE call %d (%s) refused: ok=%v err=%v miss=%s", call, proto, ok, err, miss)
					}
					if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqI, mm, dcI); err != nil || !ok {
						t.Fatalf("between1 pure-OK INSERT call %d (%s) refused: ok=%v err=%v miss=%s", call, proto, ok, err, miss)
					}
				}
			})
		}
	})

	// Control cases: strict in-test isolation must refuse a different customer
	// inside an open test even when outside-of-test recordings exist.
	t.Run("Controls_StrictCustomerIsolation", func(t *testing.T) {
		rec1 := mkPauseQueryMock("ctrl-1", "SELECT display_name FROM service_lookup_records WHERE region_code='us-east-1' AND tier_level='gold' AND service_owner='team-core' AND req_uuid='"+uuidRec1+"'", 0, 1, 2, recWall.Add(15*time.Second), nil)
		rec2 := mkPauseQueryMock("ctrl-2", "SELECT display_name FROM service_lookup_records WHERE region_code='us-east-1' AND tier_level='gold' AND service_owner='team-core' AND req_uuid='"+uuidRec2+"'", 0, 1, 2, recWall.Add(16*time.Second), nil)
		aliceRec := mkAutoLearnQueryMock("t2-alice", "SELECT name FROM items WHERE customer_key='cust-alice'", 1, recWall.Add(29*time.Second))
		aliceRec.Spec.Metadata["database"] = "shop"
		aliceRec.TestModeInfo.Lifetime = models.LifetimePerTest

		mocks := []*models.Mock{rec1, rec2}
		mm, tm1, _ := setupPauseManager(t, true, recWall, mocks)
		advanceToPause1(mm, true, tm1, mocks, recWall)
		openTest2(mm, true, aliceRec, recWall)

		reqDiff, dcDiff := mkPauseQueryLive("SELECT name FROM items WHERE customer_key='cust-bob'")
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqDiff, mm, dcDiff); err == nil && ok {
			t.Fatalf("different customer 'cust-bob' inside open test MUST be refused (not served 'cust-alice')")
		}
		_ = uuidLive1
	})
}
