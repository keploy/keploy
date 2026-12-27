package replayer_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestMySQL_R5_B2_GapChangedWriteAAB_NoCrossOwnerTheft reproduces mysql-r4-strict
// Blocker 2 (INBOX 16:00 #2a): with A ("cpu") and B ("mem") each recorded once in
// gap 1 and once in gap 2 (distinct LastInsertIDs), replaying A, A, B in gap 1
// with changed decimals must serve A1 (101) to call 1, REFUSE call 2 (must NOT
// steal B1 102), and serve B1 (102) to call 3. Verified for both text and
// prepared protocols.
func TestMySQL_R5_B2_GapChangedWriteAAB_NoCrossOwnerTheft(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveBase := recBase.Add(24 * time.Hour)
	p1TS := recBase.Add(15 * time.Second)
	p2TS := recBase.Add(35 * time.Second)

	t.Run("text", func(t *testing.T) {
		pool := []*models.Mock{
			mkPauseQueryMock("a1", "INSERT INTO metrics_aab (name, value) VALUES ('cpu', 12.5)", 101, 1, 0x0002, p1TS, nil),
			mkPauseQueryMock("b1", "INSERT INTO metrics_aab (name, value) VALUES ('mem', 40.1)", 102, 1, 0x0002, p1TS.Add(time.Second), nil),
			mkPauseQueryMock("a2", "INSERT INTO metrics_aab (name, value) VALUES ('cpu', 12.8)", 201, 1, 0x0002, p2TS, nil),
			mkPauseQueryMock("b2", "INSERT INTO metrics_aab (name, value) VALUES ('mem', 40.5)", 202, 1, 0x0002, p2TS.Add(time.Second), nil),
		}
		mm, t1, _ := setupPauseManager(t, true, recBase, pool)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		advanceToPause1(mm, true, t1, pool, recBase)

		// Call 1: A (cpu 13.7) -> must answer A1 (101).
		req1, dc1 := mkPauseQueryLive("INSERT INTO metrics_aab (name, value) VALUES ('cpu', 13.7)")
		resp1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req1, mm, dc1)
		if err1 != nil || !ok1 || okLastIDOf(resp1) != 101 {
			t.Fatalf("call 1 (A cpu 13.7): want id=101, got ok=%v id=%d err=%v miss=%s", ok1, okLastIDOf(resp1), err1, miss1)
		}

		// Call 2: A (cpu 13.9) -> must be REFUSED, never stealing B1 (102) or A2 (201).
		req2, dc2 := mkPauseQueryLive("INSERT INTO metrics_aab (name, value) VALUES ('cpu', 13.9)")
		resp2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req2, mm, dc2)
		if err2 != nil || ok2 {
			t.Fatalf("call 2 (second A cpu 13.9) must refuse without stealing B1/A2, got ok=%v id=%d err=%v", ok2, okLastIDOf(resp2), err2)
		}

		// Call 3: B (mem 41.9) -> must still answer B1 (102).
		req3, dc3 := mkPauseQueryLive("INSERT INTO metrics_aab (name, value) VALUES ('mem', 41.9)")
		resp3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), req3, mm, dc3)
		if err3 != nil || !ok3 || okLastIDOf(resp3) != 102 {
			t.Fatalf("call 3 (B mem 41.9): want id=102, got ok=%v id=%d err=%v miss=%s", ok3, okLastIDOf(resp3), err3, miss3)
		}
	})

	t.Run("prepared", func(t *testing.T) {
		const prepSQL = "INSERT INTO metrics_aab (name, value) VALUES (?, ?)"
		mkP := func(name string, val float64) []mysql.Parameter {
			return []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: name},
				{Type: uint16(mysql.FieldTypeDouble), Value: val},
			}
		}
		pool := []*models.Mock{
			mkPauseExecMock("a1-p", prepSQL, mkP("cpu", 12.5), 101, 1, 0x0002, p1TS, nil),
			mkPauseExecMock("b1-p", prepSQL, mkP("mem", 40.1), 102, 1, 0x0002, p1TS.Add(time.Second), nil),
			mkPauseExecMock("a2-p", prepSQL, mkP("cpu", 12.8), 201, 1, 0x0002, p2TS, nil),
			mkPauseExecMock("b2-p", prepSQL, mkP("mem", 40.5), 202, 1, 0x0002, p2TS.Add(time.Second), nil),
		}
		mm, t1, _ := setupPauseManager(t, true, recBase, pool)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		advanceToPause1(mm, true, t1, pool, recBase)

		// Call 1: A (cpu 13.7) -> must answer A1 (101).
		req1, dc1 := mkPauseExecLive(prepSQL, mkP("cpu", 13.7))
		resp1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req1, mm, dc1)
		if err1 != nil || !ok1 || okLastIDOf(resp1) != 101 {
			t.Fatalf("call 1 (A cpu 13.7): want id=101, got ok=%v id=%d err=%v miss=%s", ok1, okLastIDOf(resp1), err1, miss1)
		}

		// Call 2: A (cpu 13.9) -> must be REFUSED, never stealing B1 (102) or A2 (201).
		req2, dc2 := mkPauseExecLive(prepSQL, mkP("cpu", 13.9))
		resp2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req2, mm, dc2)
		if err2 != nil || ok2 {
			t.Fatalf("call 2 (second A cpu 13.9) must refuse without stealing B1/A2, got ok=%v id=%d err=%v", ok2, okLastIDOf(resp2), err2)
		}

		// Call 3: B (mem 41.9) -> must still answer B1 (102).
		req3, dc3 := mkPauseExecLive(prepSQL, mkP("mem", 41.9))
		resp3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), req3, mm, dc3)
		if err3 != nil || !ok3 || okLastIDOf(resp3) != 102 {
			t.Fatalf("call 3 (B mem 41.9): want id=102, got ok=%v id=%d err=%v miss=%s", ok3, okLastIDOf(resp3), err3, miss3)
		}
	})
}

// TestMySQL_R5_B3_OpenTestOwnWindowWorkerWriteAnswered reproduces mysql-r4-strict
// Blocker 3 (INBOX 16:00 #2a): a plain-OK worker write recorded twice inside T1's
// own window [8s, 20s] (no earlier recording) and replayed while T1 is open with
// a new UUID must be ANSWERED (not refused by rp <= curPause), while recordings
// lying strictly after T1's window end (pause 1) stay refused.
func TestMySQL_R5_B3_OpenTestOwnWindowWorkerWriteAnswered(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveBase := recBase.Add(24 * time.Hour)
	t1Start := recBase.Add(8 * time.Second)
	t1End := recBase.Add(20 * time.Second)
	inT1TS1 := recBase.Add(11 * time.Second)
	inT1TS2 := recBase.Add(13 * time.Second)
	afterT1TS1 := recBase.Add(25 * time.Second)
	afterT1TS2 := recBase.Add(26 * time.Second)

	const (
		tok1    = "11111111-1111-4111-8111-111111111111"
		tok2    = "22222222-2222-4222-8222-222222222222"
		tokLive = "99999999-9999-4999-8999-999999999999"
		prepSQL = "UPDATE jobs SET lock_token = ? WHERE queue = ?"
	)

	setupOpenT1 := func(t *testing.T, ownMock, bg1, bg2 *models.Mock) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "T1", Start: t1Start, End: t1End},
		})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{ownMock, bg1, bg2} {
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{ownMock}, []*models.Mock{bg1, bg2}, t1Start, t1End)
		mm.ServeExactWorker([]string{bg1.Name, bg2.Name})
		mm.ServeExactTest("T1", []*models.Mock{ownMock})
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	t.Run("text/own_window_answered", func(t *testing.T) {
		ownMock := mkPauseQueryMock("t1-own", fmt.Sprintf("UPDATE jobs SET lock_token = '%s' WHERE queue = 'own-only'", tok1), 0, 1, 0x0002, t1Start.Add(time.Second), nil)
		ownMock.TestModeInfo.Lifetime = models.LifetimePerTest
		ownMock.TestModeInfo.IsFiltered = true
		ownMock.Spec.Metadata["type"] = "mocks"

		bg1 := mkPauseQueryMock("t1-bg-1", fmt.Sprintf("UPDATE jobs SET lock_token = '%s' WHERE queue = 'default'", tok1), 0, 1, 0x0002, inT1TS1, nil)
		bg2 := mkPauseQueryMock("t1-bg-2", fmt.Sprintf("UPDATE jobs SET lock_token = '%s' WHERE queue = 'default'", tok2), 0, 1, 0x0002, inT1TS2, nil)
		mm := setupOpenT1(t, ownMock, bg1, bg2)

		req, dc := mkPauseQueryLive(fmt.Sprintf("UPDATE jobs SET lock_token = '%s' WHERE queue = 'default'", tokLive))
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("open-test own-window worker write (text) must be answered, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
		}
	})

	t.Run("prepared/own_window_answered", func(t *testing.T) {
		mkP := func(tok, q string) []mysql.Parameter {
			return []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: tok},
				{Type: uint16(mysql.FieldTypeString), Value: q},
			}
		}
		ownMock := mkPauseExecMock("t1-own-p", prepSQL, mkP(tok1, "own-only"), 0, 1, 0x0002, t1Start.Add(time.Second), nil)
		ownMock.TestModeInfo.Lifetime = models.LifetimePerTest
		ownMock.TestModeInfo.IsFiltered = true
		ownMock.Spec.Metadata["type"] = "mocks"

		bg1 := mkPauseExecMock("t1-bg-p-1", prepSQL, mkP(tok1, "default"), 0, 1, 0x0002, inT1TS1, nil)
		bg2 := mkPauseExecMock("t1-bg-p-2", prepSQL, mkP(tok2, "default"), 0, 1, 0x0002, inT1TS2, nil)
		mm := setupOpenT1(t, ownMock, bg1, bg2)

		req, dc := mkPauseExecLive(prepSQL, mkP(tokLive, "default"))
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("open-test own-window worker write (prepared) must be answered, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
		}
	})

	t.Run("text/later_pause_stays_refused", func(t *testing.T) {
		ownMock := mkPauseQueryMock("t1-own-lat", fmt.Sprintf("UPDATE jobs SET lock_token = '%s' WHERE queue = 'own-only'", tok1), 0, 1, 0x0002, t1Start.Add(time.Second), nil)
		ownMock.TestModeInfo.Lifetime = models.LifetimePerTest
		ownMock.TestModeInfo.IsFiltered = true
		ownMock.Spec.Metadata["type"] = "mocks"

		bg1 := mkPauseQueryMock("p1-bg-1", fmt.Sprintf("UPDATE jobs SET lock_token = '%s' WHERE queue = 'default'", tok1), 0, 1, 0x0002, afterT1TS1, nil)
		bg2 := mkPauseQueryMock("p1-bg-2", fmt.Sprintf("UPDATE jobs SET lock_token = '%s' WHERE queue = 'default'", tok2), 0, 1, 0x0002, afterT1TS2, nil)
		mm := setupOpenT1(t, ownMock, bg1, bg2)

		req, dc := mkPauseQueryLive(fmt.Sprintf("UPDATE jobs SET lock_token = '%s' WHERE queue = 'default'", tokLive))
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || (ok && resp != nil) {
			t.Fatalf("later-pause worker write (text) during T1 must stay refused, got ok=%v err=%v", ok, err)
		}
	})

	t.Run("prepared/later_pause_stays_refused", func(t *testing.T) {
		mkP := func(tok, q string) []mysql.Parameter {
			return []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: tok},
				{Type: uint16(mysql.FieldTypeString), Value: q},
			}
		}
		ownMock := mkPauseExecMock("t1-own-p-lat", prepSQL, mkP(tok1, "own-only"), 0, 1, 0x0002, t1Start.Add(time.Second), nil)
		ownMock.TestModeInfo.Lifetime = models.LifetimePerTest
		ownMock.TestModeInfo.IsFiltered = true
		ownMock.Spec.Metadata["type"] = "mocks"

		bg1 := mkPauseExecMock("p1-bg-p-1", prepSQL, mkP(tok1, "default"), 0, 1, 0x0002, afterT1TS1, nil)
		bg2 := mkPauseExecMock("p1-bg-p-2", prepSQL, mkP(tok2, "default"), 0, 1, 0x0002, afterT1TS2, nil)
		mm := setupOpenT1(t, ownMock, bg1, bg2)

		req, dc := mkPauseExecLive(prepSQL, mkP(tokLive, "default"))
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || (ok && resp != nil) {
			t.Fatalf("later-pause worker write (prepared) during T1 must stay refused, got ok=%v err=%v", ok, err)
		}
	})
}
