package generic_test

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func mkTDSExecSQLOneJSONParam(sqlText, jsonPayload string) []byte {
	encodeU16 := func(s string) []byte {
		out := make([]byte, 0, len(s)*2)
		for _, r := range s {
			out = append(out, byte(r), byte(r>>8))
		}
		return out
	}
	appendNVar := func(dst []byte, name, val string) []byte {
		dst = append(dst, byte(len(name)))
		dst = append(dst, encodeU16(name)...)
		dst = append(dst, 0x00, 0xe7)
		u := encodeU16(val)
		var ml [2]byte
		binary.LittleEndian.PutUint16(ml[:], 4000)
		dst = append(dst, ml[:]...)
		dst = append(dst, 0x09, 0x04, 0xd0, 0x00, 0x34)
		var vl [2]byte
		binary.LittleEndian.PutUint16(vl[:], uint16(len(u)))
		dst = append(dst, vl[:]...)
		dst = append(dst, u...)
		return dst
	}
	body := []byte{
		0x16, 0x00, 0x00, 0x00,
		0x12, 0x00, 0x00, 0x00,
		0x02, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0x01, 0x00, 0x00, 0x00,
		0xff, 0xff, 0x0a, 0x00, 0x00, 0x00,
	}
	body = appendNVar(body, "", sqlText)
	body = appendNVar(body, "", "@p1 nvarchar(4000)")
	body = appendNVar(body, "@p1", jsonPayload)
	pkt := make([]byte, 8+len(body))
	pkt[0] = 0x03
	pkt[1] = 0x01
	binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
	pkt[6] = 1
	copy(pkt[8:], body)
	return pkt
}

// mkRealTDSOutputInsertedResp returns a real SQL Server TDS 0x04 tabular
// response for INSERT... OUTPUT INSERTED.n: ENVCHANGE + COLMETADATA(n) +
// ROW(rowID) + DONEINPROC + RETURNSTATUS + DONEPROC.
func mkRealTDSOutputInsertedResp(t *testing.T, rowID byte) []byte {
	t.Helper()
	raw, err := hex.DecodeString("0401003f00590100e3030012000081010000000000100038016e00d101000000ff1100c30001000000000000007900000000fe0000e0000000000000000000")
	if err != nil {
		t.Fatalf("decode tds row resp: %v", err)
	}
	raw[28] = rowID
	return raw
}

// mkRealTDSDoneOnlyResp returns a real SQL Server TDS 0x04 receipt response
// without OUTPUT: ENVCHANGE + DONEINPROC + RETURNSTATUS + DONEPROC.
func mkRealTDSDoneOnlyResp(t *testing.T) []byte {
	t.Helper()
	raw, err := hex.DecodeString("0401002d00590100e30300120000ff1100c30001000000000000007900000000fe0000e0000000000000000000")
	if err != nil {
		t.Fatalf("decode tds done resp: %v", err)
	}
	return raw
}

func TestGeneric_MSSQL_SingleRecordingDataBearingWriteGuard(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	baseTS := time.Date(2026, 12, 27, 18, 51, 30, 0, time.UTC)

	setupManager := func(t *testing.T, pool []*models.Mock, enterPause int, openTest string) *proxy.MockManager {
		t.Helper()
		t1Own := mkFinalReviewBinMock("own-t1", []byte("SELECT 1"), []byte("1"), baseTS.Add(2*time.Second), models.LifetimePerTest)
		t2Own := mkFinalReviewBinMock("own-t2", []byte("SELECT 2"), []byte("2"), baseTS.Add(22*time.Second), models.LifetimePerTest)
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return baseTS.Add(time.Hour + 10*time.Second), true })
		seedGenericPauseSchedule(mm, baseTS, []time.Duration{1 * time.Second, 21 * time.Second}, 5*time.Second)
		allRecs := append([]*models.Mock{t1Own, t2Own}, pool...)
		seedRecordedAllForTest(mm, allRecs)
		mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, pool, models.BaseTime, baseTS.Add(time.Hour))
		names := make([]string, len(pool))
		for i, m := range pool {
			names[i] = m.Name
		}
		mm.ServeExactBackground(models.RecordedWithS12Routing, names, nil)
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool("after-test-1", names)
		if enterPause >= 2 {
			mm.ServeExactTest("test-2", []*models.Mock{t2Own})
			if openTest == "" {
				mm.ServeExactPool("after-test-2", names)
			}
		} else if openTest != "" {
			mm.ServeExactTest(openTest, []*models.Mock{t2Own})
		}
		return mm
	}

	t.Run("between_tests_single_fitting_data_write_served_once_never_repeated", func(t *testing.T) {
		sqlOne := "INSERT INTO v_more_one(payload) OUTPUT INSERTED.n VALUES (@p1)"
		rec := mkFinalReviewBinMock("tds-one-p1",
			mkTDSExecSQLOneJSONParam(sqlOne, `{"worker":"mailer-alpha","ts":"2026-12-27T18:51:40.100000Z"}`),
			mkRealTDSOutputInsertedResp(t, 1), baseTS.Add(10*time.Second), models.LifetimePerTest)
		mm := setupManager(t, []*models.Mock{rec}, 1, "")

		live1 := mkTDSExecSQLOneJSONParam(sqlOne, `{"worker":"mailer-alpha","ts":"2026-12-27T19:51:40.100000Z"}`)
		ok1, _, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live1}, mm)
		if err1 != nil || !ok1 {
			t.Fatalf("call 1 on single fitting data-bearing TDS write must succeed: ok=%v err=%v", ok1, err1)
		}
		live2 := mkTDSExecSQLOneJSONParam(sqlOne, `{"worker":"mailer-alpha","ts":"2026-12-27T19:51:40.250000Z"}`)
		if ok2, _, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live2}, mm); err2 != nil || ok2 {
			t.Fatalf("extra call 2 on spent single data-bearing TDS write must be refused (never repeated): ok=%v err=%v", ok2, err2)
		}
		live3 := mkTDSExecSQLOneJSONParam(sqlOne, `{"worker":"mailer-alpha","ts":"2026-12-27T19:51:40.400000Z"}`)
		if ok3, _, err3 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live3}, mm); err3 != nil || ok3 {
			t.Fatalf("extra call 3 on spent single data-bearing TDS write must be refused: ok=%v err=%v", ok3, err3)
		}
	})

	t.Run("between_tests_single_nonfit_data_write_served_once_never_rule_a_loop", func(t *testing.T) {
		sqlBare := "INSERT INTO v_more_bare(payload) OUTPUT INSERTED.n VALUES (@p1)"
		rec := mkFinalReviewBinMock("tds-bare-p1",
			mkTDSExecSQLOneJSONParam(sqlBare, `{"worker":"mailer","trace":"nz-xzcrhlqdcmbi"}`),
			mkRealTDSOutputInsertedResp(t, 1), baseTS.Add(10*time.Second), models.LifetimePerTest)
		mm := setupManager(t, []*models.Mock{rec}, 1, "")

		live1 := mkTDSExecSQLOneJSONParam(sqlBare, `{"worker":"mailer","trace":"nz-aaaaaaaaaaaa"}`)
		ok1, _, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live1}, mm)
		if err1 != nil || !ok1 {
			t.Fatalf("call 1 on single non-fit data-bearing TDS write must succeed: ok=%v err=%v", ok1, err1)
		}
		live2 := mkTDSExecSQLOneJSONParam(sqlBare, `{"worker":"mailer","trace":"nz-bbbbbbbbbbbb"}`)
		if ok2, _, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live2}, mm); err2 != nil || ok2 {
			t.Fatalf("extra call 2 on spent single non-fit data-bearing TDS write must be refused (never Rule A repeat): ok=%v err=%v", ok2, err2)
		}
	})

	t.Run("between_tests_single_data_write_other_pause_refused", func(t *testing.T) {
		sqlList := "INSERT INTO v_more_list(payload) OUTPUT INSERTED.n VALUES (@p1)"
		// Recorded in Pause 1 (baseTS+10s), live call arrives in Pause 2 -> must be refused.
		recP1 := mkFinalReviewBinMock("tds-list-p1",
			mkTDSExecSQLOneJSONParam(sqlList, `{"worker":"mailer","tags":["mail","push","sms"]}`),
			mkRealTDSOutputInsertedResp(t, 1), baseTS.Add(10*time.Second), models.LifetimePerTest)
		mmP2 := setupManager(t, []*models.Mock{recP1}, 2, "")
		live := mkTDSExecSQLOneJSONParam(sqlList, `{"worker":"mailer","tags":["sms","mail","push"]}`)
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mmP2); err != nil || ok {
			t.Fatalf("Pause 1 single data-bearing TDS write must NOT answer Pause 2: ok=%v err=%v", ok, err)
		}

		// Recorded in Pause 2 (baseTS+30s), live call arrives in Pause 1 -> must be refused.
		recP2 := mkFinalReviewBinMock("tds-list-p2",
			mkTDSExecSQLOneJSONParam(sqlList, `{"worker":"mailer","tags":["mail","push","sms"]}`),
			mkRealTDSOutputInsertedResp(t, 9), baseTS.Add(30*time.Second), models.LifetimePerTest)
		mmP1 := setupManager(t, []*models.Mock{recP2}, 1, "")
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mmP1); err != nil || ok {
			t.Fatalf("Pause 2 single data-bearing TDS write must NOT answer Pause 1: ok=%v err=%v", ok, err)
		}
	})

	t.Run("between_tests_single_done_only_receipt_still_repeats", func(t *testing.T) {
		sqlOneOK := "INSERT INTO v_more_oneok(payload) VALUES (@p1)"
		rec := mkFinalReviewBinMock("tds-oneok-p1",
			mkTDSExecSQLOneJSONParam(sqlOneOK, `{"worker":"mailer-alpha","ts":"2026-12-27T18:51:40.100000Z"}`),
			mkRealTDSDoneOnlyResp(t), baseTS.Add(10*time.Second), models.LifetimePerTest)
		mm := setupManager(t, []*models.Mock{rec}, 1, "")

		for i, ts := range []string{
			"2026-12-27T19:51:40.100000Z",
			"2026-12-27T19:51:40.250000Z",
			"2026-12-27T19:51:40.400000Z",
		} {
			live := mkTDSExecSQLOneJSONParam(sqlOneOK, `{"worker":"mailer-alpha","ts":"`+ts+`"}`)
			if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm); err != nil || !ok {
				t.Fatalf("call %d on single DONE-only TDS receipt must remain answered: ok=%v err=%v", i+1, ok, err)
			}
		}
	})

	t.Run("open_test_single_data_write_timestamp_once_and_nonfit_refused", func(t *testing.T) {
		sqlOne := "INSERT INTO v_more_one(payload) OUTPUT INSERTED.n VALUES (@p1)"
		sqlBare := "INSERT INTO v_more_bare(payload) OUTPUT INSERTED.n VALUES (@p1)"
		recOne := mkFinalReviewBinMock("tds-one-p1-open",
			mkTDSExecSQLOneJSONParam(sqlOne, `{"worker":"mailer-alpha","ts":"2026-12-27T18:51:40.100000Z"}`),
			mkRealTDSOutputInsertedResp(t, 1), baseTS.Add(10*time.Second), models.LifetimePerTest)
		recBare := mkFinalReviewBinMock("tds-bare-p1-open",
			mkTDSExecSQLOneJSONParam(sqlBare, `{"worker":"mailer","trace":"nz-xzcrhlqdcmbi"}`),
			mkRealTDSOutputInsertedResp(t, 1), baseTS.Add(10*time.Second), models.LifetimePerTest)
		mm := setupManager(t, []*models.Mock{recOne, recBare}, 1, "test-2")

		// Timestamp-only fitting call in open test-2 (curPause=1) succeeds once, then refuses.
		liveNow := baseTS.Add(time.Hour + 10*time.Second)
		liveOne1 := mkTDSExecSQLOneJSONParam(sqlOne, fmt.Sprintf(`{"worker":"mailer-alpha","ts":"%s"}`, liveNow.Format(time.RFC3339Nano)))
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveOne1}, mm); err != nil || !ok {
			t.Fatalf("open-test call 1 on single fitting data-bearing TDS write must succeed: ok=%v err=%v", ok, err)
		}
		liveOne2 := mkTDSExecSQLOneJSONParam(sqlOne, fmt.Sprintf(`{"worker":"mailer-alpha","ts":"%s"}`, liveNow.Add(150*time.Millisecond).Format(time.RFC3339Nano)))
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveOne2}, mm); err != nil || ok {
			t.Fatalf("open-test call 2 on spent single data-bearing TDS write must be refused: ok=%v err=%v", ok, err)
		}
		// Non-fitting random trace in open test must be refused even when unused.
		liveBare := mkTDSExecSQLOneJSONParam(sqlBare, `{"worker":"mailer","trace":"nz-zzzzzzzzzzzz"}`)
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveBare}, mm); err != nil || ok {
			t.Fatalf("open-test non-fit call on single data-bearing TDS write must be refused: ok=%v err=%v", ok, err)
		}
	})

	t.Run("concurrent_single_data_write_served_exactly_once", func(t *testing.T) {
		sqlOne := "INSERT INTO v_more_one(payload) OUTPUT INSERTED.n VALUES (@p1)"
		rec := mkFinalReviewBinMock("tds-one-p1-race",
			mkTDSExecSQLOneJSONParam(sqlOne, `{"worker":"mailer-alpha","ts":"2026-12-27T18:51:40.100000Z"}`),
			mkRealTDSOutputInsertedResp(t, 1), baseTS.Add(10*time.Second), models.LifetimePerTest)
		mm := setupManager(t, []*models.Mock{rec}, 1, "")

		const workers = 8
		var hits atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func(idx int) {
				defer wg.Done()
				<-start
				ts := time.Date(2026, 12, 27, 19, 51, 40, (idx+1)*100_000_000, time.UTC).Format(time.RFC3339Nano)
				live := mkTDSExecSQLOneJSONParam(sqlOne, `{"worker":"mailer-alpha","ts":"`+ts+`"}`)
				if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm); err == nil && ok {
					hits.Add(1)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		if got := hits.Load(); got != 1 {
			t.Fatalf("concurrent calls against 1 data-bearing TDS recording served %d times; want exactly 1", got)
		}
	})

	t.Run("generic_open_test_single_write_refuses_200_different_callers", func(t *testing.T) {
		// One gap write between test-1 and test-2 returning request-specific
		// data ("wrote-1600001\n"): while test-2 is open, 200 different
		// never-recorded "WRITE log 8900100..8900299\n" calls must all be
		// refused (0/200), even when test-2 has an unused own recording.
		gapWrite := mkFinalReviewBinMock("generic-gap-write-1",
			[]byte("WRITE log 1600001\n"),
			[]byte("wrote-1600001\n"),
			baseTS.Add(10*time.Second), models.LifetimePerTest)
		ownRead := mkFinalReviewBinMock("generic-own-t2-read",
			[]byte("READ item 2000001\n"),
			[]byte("own-2000001\n"),
			baseTS.Add(22*time.Second), models.LifetimePerTest)
		mm := setupManager(t, []*models.Mock{gapWrite, ownRead}, 1, "test-2")

		const callers = 200
		var answered atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(callers)
		for i := 0; i < callers; i++ {
			go func(idx int) {
				defer wg.Done()
				<-start
				req := []byte(fmt.Sprintf("WRITE log %d\n", 8900100+idx))
				if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm); err == nil && ok {
					answered.Add(1)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		if got := answered.Load(); got != 0 {
			t.Fatalf("generic open-test single write answered %d/200 never-recorded callers; want 0", got)
		}
	})

	t.Run("mssql_open_test_receipt_only_write_answers_200_different_callers", func(t *testing.T) {
		// SQL Server receipt-only writes (INSERT INTO log_tbl(id) VALUES (@p1)
		// with DONE-only TDS 0x04 answers, mixing fresh-conn without ResetConnection
		// and pooled-conn with ResetConnection ENVCHANGE) must answer all 200
		// different never-recorded callers while test-2 is open, while a
		// data-bearing OUTPUT INSERTED.n write remains refused.
		sqlReceipt := "INSERT INTO log_tbl(id) VALUES (@p1)"
		pooledReceipt := mkRealTDSDoneOnlyResp(t)
		// Strip the 6-byte ResetConnection ack ENVCHANGE to mirror a fresh conn.
		freshReceipt := append([]byte(nil), pooledReceipt[:8]...)
		freshReceipt = append(freshReceipt, pooledReceipt[14:]...)
		freshLen := len(freshReceipt)
		freshReceipt[2] = byte(freshLen >> 8)
		freshReceipt[3] = byte(freshLen)

		// 1. Plain INT writes: never-recorded 8900100..8900299 MUST refuse.
		// MUST refuse 0/200 on bare-receipt SQL Server writes while test-2 is open.
		rec1 := mkFinalReviewBinMock("tds-log-tbl-1",
			mkTDSExecSQLOneJSONParam(sqlReceipt, "1600001"),
			freshReceipt, baseTS.Add(10*time.Second), models.LifetimePerTest)
		rec2 := mkFinalReviewBinMock("tds-log-tbl-2",
			mkTDSExecSQLOneJSONParam(sqlReceipt, "1600002"),
			pooledReceipt, baseTS.Add(11*time.Second), models.LifetimePerTest)
		mm := setupManager(t, []*models.Mock{rec1, rec2}, 1, "test-2")

		const callers = 200
		var answeredInt atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(callers)
		for i := 0; i < callers; i++ {
			go func(idx int) {
				defer wg.Done()
				<-start
				live := mkTDSExecSQLOneJSONParam(sqlReceipt, fmt.Sprintf("%d", 8900100+idx))
				if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm); err == nil && ok {
					answeredInt.Add(1)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		if got := answeredInt.Load(); got != 0 {
			t.Fatalf("mssql open-test plain-INT receipt write answered %d/%d callers; want 0", got, callers)
		}

		// 2. Admitted UUID writes: 200 concurrent callers MUST all confirm 200/200.
		recU1 := mkFinalReviewBinMock("tds-log-tbl-u1",
			mkTDSExecSQLOneJSONParam(sqlReceipt, "550e8400-e29b-41d4-a716-446655440001"),
			freshReceipt, baseTS.Add(10*time.Second), models.LifetimePerTest)
		recU2 := mkFinalReviewBinMock("tds-log-tbl-u2",
			mkTDSExecSQLOneJSONParam(sqlReceipt, "550e8400-e29b-41d4-a716-446655440002"),
			pooledReceipt, baseTS.Add(11*time.Second), models.LifetimePerTest)
		mmU := setupManager(t, []*models.Mock{recU1, recU2}, 1, "test-2")

		var answeredUUID atomic.Int32
		startU := make(chan struct{})
		var wgU sync.WaitGroup
		wgU.Add(callers)
		for i := 0; i < callers; i++ {
			go func(idx int) {
				defer wgU.Done()
				<-startU
				live := mkTDSExecSQLOneJSONParam(sqlReceipt, fmt.Sprintf("7c9e6679-7425-40de-944b-%012d", 1+idx))
				if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mmU); err == nil && ok {
					answeredUUID.Add(1)
				}
			}(i)
		}
		close(startU)
		wgU.Wait()
		if got := answeredUUID.Load(); got != callers {
			t.Fatalf("mssql open-test UUID receipt write answered %d/%d callers; want %d", got, callers, callers)
		}
	})
}
