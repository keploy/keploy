package replayer_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestMySQL_BetweenTestsDataWriteChangedValues verifies that between tests, a
// data-bearing write (carrying LastInsertID) whose changed payload value is a
// decimal, negative number, 9+ digit integer, year-like 4-digit integer, or
// plain word is routed through DecideOutsideChangedCall (serving the oldest
// unused recording of the present pause) in both text and prepared protocols,
// while a value known from another recording stays refused.
func TestMySQL_BetweenTestsDataWriteChangedValues(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveBase := recBase.Add(24 * time.Hour)
	p1TS := recBase.Add(15 * time.Second)
	p2TS := recBase.Add(35 * time.Second)

	type changeCase struct {
		name      string
		table     string
		col       string
		rec1SQL   string
		rec2SQL   string
		liveSQL   string
		rec1Param mysql.Parameter
		rec2Param mysql.Parameter
		liveParam mysql.Parameter
	}

	cases := []changeCase{
		{
			name:      "decimal",
			table:     "metrics_dec",
			col:       "value",
			rec1SQL:   "INSERT INTO metrics_dec (name, value) VALUES ('cpu', 12.5)",
			rec2SQL:   "INSERT INTO metrics_dec (name, value) VALUES ('cpu', 14.2)",
			liveSQL:   "INSERT INTO metrics_dec (name, value) VALUES ('cpu', 13.7)",
			rec1Param: mysql.Parameter{Type: uint16(mysql.FieldTypeDouble), Value: float64(12.5)},
			rec2Param: mysql.Parameter{Type: uint16(mysql.FieldTypeDouble), Value: float64(14.2)},
			liveParam: mysql.Parameter{Type: uint16(mysql.FieldTypeDouble), Value: float64(13.7)},
		},
		{
			name:      "negative",
			table:     "metrics_neg",
			col:       "delta",
			rec1SQL:   "INSERT INTO metrics_neg (name, delta) VALUES ('temp', -3)",
			rec2SQL:   "INSERT INTO metrics_neg (name, delta) VALUES ('temp', -5)",
			liveSQL:   "INSERT INTO metrics_neg (name, delta) VALUES ('temp', -4)",
			rec1Param: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(-3)},
			rec2Param: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(-5)},
			liveParam: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(-4)},
		},
		{
			name:      "nine_plus_digits",
			table:     "metrics_big",
			col:       "counter",
			rec1SQL:   "INSERT INTO metrics_big (name, counter) VALUES ('bytes', 100000001)",
			rec2SQL:   "INSERT INTO metrics_big (name, counter) VALUES ('bytes', 100000002)",
			liveSQL:   "INSERT INTO metrics_big (name, counter) VALUES ('bytes', 200000002)",
			rec1Param: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100000001)},
			rec2Param: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100000002)},
			liveParam: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(200000002)},
		},
		{
			name:      "year_like",
			table:     "metrics_yr",
			col:       "code",
			rec1SQL:   "INSERT INTO metrics_yr (name, code) VALUES ('rev', 1987)",
			rec2SQL:   "INSERT INTO metrics_yr (name, code) VALUES ('rev', 1991)",
			liveSQL:   "INSERT INTO metrics_yr (name, code) VALUES ('rev', 2051)",
			rec1Param: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1987)},
			rec2Param: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1991)},
			liveParam: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2051)},
		},
		{
			name:      "plain_word",
			table:     "metrics_status",
			col:       "status",
			rec1SQL:   "INSERT INTO metrics_status (name, status) VALUES ('job', 'ok')",
			rec2SQL:   "INSERT INTO metrics_status (name, status) VALUES ('job', 'queued')",
			liveSQL:   "INSERT INTO metrics_status (name, status) VALUES ('job', 'failed')",
			rec1Param: mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "ok"},
			rec2Param: mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "queued"},
			liveParam: mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "failed"},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name+"/text", func(t *testing.T) {
			pool := []*models.Mock{
				mkPauseQueryMock("m1", tc.rec1SQL, 101, 1, 0x0002, p1TS, nil),
				mkPauseQueryMock("m2", tc.rec2SQL, 102, 2, 0x0002, p1TS.Add(time.Second), nil),
				mkPauseQueryMock("m3", tc.rec1SQL, 201, 3, 0x0002, p2TS, nil),
			}
			mm, t1, _ := setupPauseManager(t, true, recBase, pool)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
			advanceToPause1(mm, true, t1, pool, recBase)

			req1, dc1 := mkPauseQueryLive(tc.liveSQL)
			resp1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req1, mm, dc1)
			if err1 != nil || !ok1 || okLastIDOf(resp1) != 101 {
				t.Fatalf("first changed text write: want id=101, got ok=%v id=%d err=%v miss=%s", ok1, okLastIDOf(resp1), err1, miss1)
			}
			req2, dc2 := mkPauseQueryLive(tc.liveSQL)
			resp2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req2, mm, dc2)
			if err2 != nil || !ok2 || okLastIDOf(resp2) != 102 {
				t.Fatalf("second changed text write: want id=102, got ok=%v id=%d err=%v miss=%s", ok2, okLastIDOf(resp2), err2, miss2)
			}
			// Third call must NOT reuse pause 1 or steal pause 2 (id=201).
			req3, dc3 := mkPauseQueryLive(tc.liveSQL)
			if resp3, ok3, _, err3 := replayer.MatchForTest(ctx, zap.NewNop(), req3, mm, dc3); err3 != nil || ok3 {
				t.Fatalf("third changed text write must refuse (never steal pause 2), got ok=%v id=%d err=%v", ok3, okLastIDOf(resp3), err3)
			}
		})

		t.Run(tc.name+"/prepared", func(t *testing.T) {
			prepSQL := fmt.Sprintf("INSERT INTO %s (name, %s) VALUES (?, ?)", tc.table, tc.col)
			keyName := "cpu"
			switch tc.name {
			case "negative":
				keyName = "temp"
			case "nine_plus_digits":
				keyName = "bytes"
			case "year_like":
				keyName = "rev"
			case "plain_word":
				keyName = "job"
			}
			pool := []*models.Mock{
				mkPauseExecMock("m1", prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: keyName},
					tc.rec1Param,
				}, 101, 1, 0x0002, p1TS, nil),
				mkPauseExecMock("m2", prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: keyName},
					tc.rec2Param,
				}, 102, 2, 0x0002, p1TS.Add(time.Second), nil),
				mkPauseExecMock("m3", prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: keyName},
					tc.rec1Param,
				}, 201, 3, 0x0002, p2TS, nil),
			}
			mm, t1, _ := setupPauseManager(t, true, recBase, pool)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
			advanceToPause1(mm, true, t1, pool, recBase)

			req1, dc1 := mkPauseExecLive(prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: keyName},
				tc.liveParam,
			})
			resp1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req1, mm, dc1)
			if err1 != nil || !ok1 || okLastIDOf(resp1) != 101 {
				t.Fatalf("first changed prepared write: want id=101, got ok=%v id=%d err=%v miss=%s", ok1, okLastIDOf(resp1), err1, miss1)
			}
			req2, dc2 := mkPauseExecLive(prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: keyName},
				tc.liveParam,
			})
			resp2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req2, mm, dc2)
			if err2 != nil || !ok2 || okLastIDOf(resp2) != 102 {
				t.Fatalf("second changed prepared write: want id=102, got ok=%v id=%d err=%v miss=%s", ok2, okLastIDOf(resp2), err2, miss2)
			}
			req3, dc3 := mkPauseExecLive(prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: keyName},
				tc.liveParam,
			})
			if resp3, ok3, _, err3 := replayer.MatchForTest(ctx, zap.NewNop(), req3, mm, dc3); err3 != nil || ok3 {
				t.Fatalf("third changed prepared write must refuse (never steal pause 2), got ok=%v id=%d err=%v", ok3, okLastIDOf(resp3), err3)
			}
		})
	}

	// Safety check: a value known from another recording in the set MUST stay
	// refused (both text and prepared).
	t.Run("known_from_another_recording_stays_refused", func(t *testing.T) {
		const (
			knownVal = "other_recording_label_7913"
			prepSQL  = "INSERT INTO metrics_known (name, status) VALUES (?, ?)"
		)
		otherRec := nbMock("other-http-origin", 1, models.LifetimeSession,
			map[string]string{"type": "config"}, recBase.Add(time.Second),
			nbQueryReq("SELECT status FROM external_jobs WHERE id = 1"),
			nbRowResp("other-row", knownVal))
		otherRec.Spec.Metadata["database"] = "shop"

		t.Run("text", func(t *testing.T) {
			pool := []*models.Mock{
				otherRec.DeepCopy(),
				mkPauseQueryMock("m1", "INSERT INTO metrics_known (name, status) VALUES ('job', 'ok')", 301, 1, 0x0002, p1TS, nil),
			}
			mm, t1, _ := setupPauseManager(t, true, recBase, pool)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range pool {
					if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
						break
					}
				}
				return nil
			})
			advanceToPause1(mm, true, t1, pool, recBase)

			req, dc := mkPauseQueryLive(fmt.Sprintf("INSERT INTO metrics_known (name, status) VALUES ('job', '%s')", knownVal))
			if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || ok {
				t.Fatalf("known value from another recording (text) must stay refused, got ok=%v id=%d err=%v", ok, okLastIDOf(resp), err)
			}
		})

		t.Run("prepared", func(t *testing.T) {
			pool := []*models.Mock{
				otherRec.DeepCopy(),
				mkPauseExecMock("m1", prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "job"},
					{Type: uint16(mysql.FieldTypeString), Value: "ok"},
				}, 301, 1, 0x0002, p1TS, nil),
			}
			mm, t1, _ := setupPauseManager(t, true, recBase, pool)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range pool {
					if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
						break
					}
				}
				return nil
			})
			advanceToPause1(mm, true, t1, pool, recBase)

			req, dc := mkPauseExecLive(prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "job"},
				{Type: uint16(mysql.FieldTypeString), Value: knownVal},
			})
			if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || ok {
				t.Fatalf("known value from another recording (prepared) must stay refused, got ok=%v id=%d err=%v", ok, okLastIDOf(resp), err)
			}
		})
	})

	// Multi-pause check: when pause 1 records 3 writes and replay sends only 1
	// changed call in pause 1 (leaving 2 unused in pause 1), pause 2 MUST still
	// answer from pause 2's own first unused recording (never refuse and never
	// serve pause 1's leftover recording).
	t.Run("pause2_answers_own_pause_when_pause1_left_unused", func(t *testing.T) {
		p2TS := recBase.Add(35 * time.Second)
		pool := []*models.Mock{
			mkPauseQueryMock("p1-1", "INSERT INTO metrics_mp (name, value) VALUES ('cpu', 12.5)", 101, 1, 0x0002, p1TS, nil),
			mkPauseQueryMock("p1-2", "INSERT INTO metrics_mp (name, value) VALUES ('cpu', 12.5)", 102, 2, 0x0002, p1TS.Add(time.Second), nil),
			mkPauseQueryMock("p1-3", "INSERT INTO metrics_mp (name, value) VALUES ('cpu', 12.5)", 103, 3, 0x0002, p1TS.Add(2*time.Second), nil),
			mkPauseQueryMock("p2-1", "INSERT INTO metrics_mp (name, value) VALUES ('cpu', 12.5)", 201, 4, 0x0002, p2TS, nil),
			mkPauseQueryMock("p2-2", "INSERT INTO metrics_mp (name, value) VALUES ('cpu', 12.5)", 202, 5, 0x0002, p2TS.Add(time.Second), nil),
			mkPauseQueryMock("p2-3", "INSERT INTO metrics_mp (name, value) VALUES ('cpu', 12.5)", 203, 6, 0x0002, p2TS.Add(2*time.Second), nil),
		}
		mm, t1, t2 := setupPauseManager(t, true, recBase, pool)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		advanceToPause1(mm, true, t1, pool, recBase)

		req1, dc1 := mkPauseQueryLive("INSERT INTO metrics_mp (name, value) VALUES ('cpu', 13.7)")
		resp1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req1, mm, dc1)
		if err1 != nil || !ok1 || okLastIDOf(resp1) != 101 {
			t.Fatalf("pause 1 changed write: want id=101, got ok=%v id=%d err=%v miss=%s", ok1, okLastIDOf(resp1), err1, miss1)
		}

		// Advance past T2 into pause 2 while p1-2 and p1-3 remain unused.
		mm.ServeExactTest("T2", []*models.Mock{t2})
		mm.ReleaseExactTest("T2", recBase.Add(32*time.Second))
		mm.ServeExactPool("gap2", []string{"p1-1", "p1-2", "p1-3", "p2-1", "p2-2", "p2-3"})

		req2, dc2 := mkPauseQueryLive("INSERT INTO metrics_mp (name, value) VALUES ('cpu', 13.7)")
		resp2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req2, mm, dc2)
		if err2 != nil || !ok2 || okLastIDOf(resp2) != 201 {
			t.Fatalf("pause 2 changed write: want present-pause id=201, got ok=%v id=%d err=%v miss=%s", ok2, okLastIDOf(resp2), err2, miss2)
		}
	})
}

// TestMySQL_OneIntOutsideWrite16_17_4200 verifies that between-tests writes
// with one plain integer and plain-OK answers are never rejected by the
// read-only single-integer fast reject across 16, 17, and 4,200 (giant
// off-heap cohort) recordings for UPDATE, INSERT, DELETE, and CALL in both
// text and prepared protocols.
func TestMySQL_OneIntOutsideWrite16_17_4200(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveBase := recBase.Add(24 * time.Hour)
	p1TS := recBase.Add(15 * time.Second)

	type stmtSpec struct {
		name    string
		textFmt string
		prepSQL string
	}
	specs := []stmtSpec{
		{name: "UPDATE", textFmt: "UPDATE queue_stats SET depth = %d", prepSQL: "UPDATE queue_stats SET depth = ?"},
		{name: "INSERT", textFmt: "INSERT INTO queue_depth (depth) VALUES (%d)", prepSQL: "INSERT INTO queue_depth (depth) VALUES (?)"},
		{name: "DELETE", textFmt: "DELETE FROM queue_events WHERE seq = %d", prepSQL: "DELETE FROM queue_events WHERE seq = ?"},
		{name: "CALL", textFmt: "CALL record_depth(%d)", prepSQL: "CALL record_depth(?)"},
	}

	for _, count := range []int{16, 17} {
		count := count
		for _, sp := range specs {
			sp := sp
			t.Run(fmt.Sprintf("n=%d/%s/text", count, sp.name), func(t *testing.T) {
				pool := make([]*models.Mock, 0, count)
				for i := 0; i < count; i++ {
					pool = append(pool, mkPauseQueryMock(
						fmt.Sprintf("w-%s-%d", sp.name, i),
						fmt.Sprintf(sp.textFmt, 100+i),
						0, byte((i%200)+1), 0x0002,
						p1TS.Add(time.Duration(i)*time.Millisecond),
						nil,
					))
				}
				mm, t1, _ := setupPauseManager(t, true, recBase, pool)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
				advanceToPause1(mm, true, t1, pool, recBase)

				req, dc := mkPauseQueryLive(fmt.Sprintf(sp.textFmt, 99937))
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("n=%d %s text between tests must be answered, got ok=%v err=%v miss=%s", count, sp.name, ok, err, miss)
				}
			})

			t.Run(fmt.Sprintf("n=%d/%s/prepared", count, sp.name), func(t *testing.T) {
				pool := make([]*models.Mock, 0, count)
				for i := 0; i < count; i++ {
					pool = append(pool, mkPauseExecMock(
						fmt.Sprintf("p-%s-%d", sp.name, i),
						sp.prepSQL,
						[]mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100 + i)}},
						0, byte((i%200)+1), 0x0002,
						p1TS.Add(time.Duration(i)*time.Millisecond),
						nil,
					))
				}
				mm, t1, _ := setupPauseManager(t, true, recBase, pool)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
				advanceToPause1(mm, true, t1, pool, recBase)

				req, dc := mkPauseExecLive(sp.prepSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(99937)}})
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("n=%d %s prepared between tests must be answered, got ok=%v err=%v miss=%s", count, sp.name, ok, err, miss)
				}
			})
		}
	}

	// Giant off-heap ExactPoolWindow cohort (4,200 recordings > 4,096 giant
	// threshold) for UPDATE, INSERT, DELETE, and CALL in both text and
	// prepared protocols.
	const giantN = 4200
	for _, sp := range specs {
		sp := sp
		t.Run(fmt.Sprintf("n=%d_giant/%s/text", giantN, sp.name), func(t *testing.T) {
			pool := make([]*models.Mock, 0, giantN)
			poolNames := make([]string, 0, giantN)
			for i := 0; i < giantN; i++ {
				m := mkPauseQueryMock(
					fmt.Sprintf("gw-%s-%04d", sp.name, i),
					fmt.Sprintf(sp.textFmt, 1000+i),
					0, 1, 0x0002,
					p1TS.Add(time.Duration(i)*time.Microsecond),
					nil,
				)
				m.Spec.Metadata["type"] = "mocks"
				m.TestModeInfo.SortOrder = int64(i + 1)
				pool = append(pool, m)
				poolNames = append(poolNames, m.Name)
			}
			diskMM := setupGiantOffHeapPauseMM(t, recBase, liveBase, pool, poolNames)

			req, dc := mkPauseQueryLive(fmt.Sprintf(sp.textFmt, 99937))
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, diskMM, dc)
			if err != nil || !ok || resp == nil {
				t.Fatalf("giant n=%d %s text between tests must be answered, got ok=%v err=%v miss=%s", giantN, sp.name, ok, err, miss)
			}
		})

		t.Run(fmt.Sprintf("n=%d_giant/%s/prepared", giantN, sp.name), func(t *testing.T) {
			pool := make([]*models.Mock, 0, giantN)
			poolNames := make([]string, 0, giantN)
			for i := 0; i < giantN; i++ {
				m := mkPauseExecMock(
					fmt.Sprintf("gp-%s-%04d", sp.name, i),
					sp.prepSQL,
					[]mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1000 + i)}},
					0, 1, 0x0002,
					p1TS.Add(time.Duration(i)*time.Microsecond),
					nil,
				)
				m.Spec.Metadata["type"] = "mocks"
				m.TestModeInfo.SortOrder = int64(i + 1)
				pool = append(pool, m)
				poolNames = append(poolNames, m.Name)
			}
			diskMM := setupGiantOffHeapPauseMM(t, recBase, liveBase, pool, poolNames)

			req, dc := mkPauseExecLive(sp.prepSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(99937)}})
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, diskMM, dc)
			if err != nil || !ok || resp == nil {
				t.Fatalf("giant n=%d %s prepared between tests must be answered, got ok=%v err=%v miss=%s", giantN, sp.name, ok, err, miss)
			}
		})
	}
}

func setupGiantOffHeapPauseMM(
	t *testing.T,
	recBase, liveBase time.Time,
	pool []*models.Mock,
	poolNames []string,
) *proxy.MockManager {
	t.Helper()
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range pool {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	pw, err := proxy.NewExactPoolWindow(disk, 2<<20, poolNames, false, recBase, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "T1", Start: recBase.Add(8 * time.Second), End: recBase.Add(12 * time.Second)},
		{TestCase: "T2", Start: recBase.Add(28 * time.Second), End: recBase.Add(32 * time.Second)},
	})
	mm.SetExactPoolWindow(pw)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, recBase.Add(time.Hour))
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)
	mm.ServeExactTest("T1", nil)
	mm.ReleaseExactTest("T1", recBase.Add(12*time.Second))
	mm.ServeExactPool("gap1", poolNames)
	if !mm.WindowKindActive(models.MySQL) {
		t.Fatal("precondition: expected ExactPoolWindow active for MySQL")
	}
	return mm
}

// TestMySQL_DeferredOpenTestRefusalNotOverridden verifies that when an open
// test has an unused own candidate of the same SQL shape so the outside pause
// guard runs deferred after own matching misses, a refusal from
// decideMySQLOutsidePauseMock is preserved and NOT overridden by
// pickMySQLInTestBackgroundWrite, pickAutoLearnMySQLMock, or
// tryMySQLInTestExactGapWrite (text and prepared).
func TestMySQL_DeferredOpenTestRefusalNotOverridden(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveBase := recBase.Add(24 * time.Hour)
	// T1 window is [8s, 12s]; pause 1 worker mocks are at 15s..16s (later pause).
	t1TS := recBase.Add(10 * time.Second)
	p1TS := recBase.Add(15 * time.Second)

	const (
		tok1    = "11111111-1111-4111-8111-111111111111"
		tok2    = "22222222-2222-4222-8222-222222222222"
		tokLive = "44444444-4444-4444-8444-444444444444"
		prepSQL = "UPDATE bg_jobs SET token = ? WHERE tenant_id = ?"
	)

	t.Run("text", func(t *testing.T) {
		ownMock := mkPauseQueryMock("t1-own", fmt.Sprintf("UPDATE bg_jobs SET token = '%s' WHERE tenant_id = 'own-only'", tok1), 0, 1, 0x0002, t1TS, nil)
		ownMock.TestModeInfo.Lifetime = models.LifetimePerTest
		ownMock.TestModeInfo.IsFiltered = true
		ownMock.Spec.Metadata["type"] = "mocks"

		bg1 := mkPauseQueryMock("p1-bg-1", fmt.Sprintf("UPDATE bg_jobs SET token = '%s' WHERE tenant_id = 'system'", tok1), 0, 2, 0x0002, p1TS, nil)
		bg2 := mkPauseQueryMock("p1-bg-2", fmt.Sprintf("UPDATE bg_jobs SET token = '%s' WHERE tenant_id = 'system'", tok2), 0, 3, 0x0002, p1TS.Add(time.Second), nil)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "T1", Start: recBase.Add(8 * time.Second), End: recBase.Add(12 * time.Second)},
		})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{ownMock, bg1, bg2} {
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{ownMock}, []*models.Mock{bg1, bg2}, recBase.Add(8*time.Second), recBase.Add(12*time.Second))
		mm.ServeExactWorker([]string{bg1.Name, bg2.Name})
		mm.ServeExactTest("T1", []*models.Mock{ownMock})
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		req, dc := mkPauseQueryLive(fmt.Sprintf("UPDATE bg_jobs SET token = '%s' WHERE tenant_id = 'system'", tokLive))
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ok && resp != nil {
			t.Fatalf("deferred open-test refusal (text) must not be overridden by background write, got served")
		}
	})

	t.Run("prepared", func(t *testing.T) {
		ownMock := mkPauseExecMock("t1-own-prep", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: tok1},
			{Type: uint16(mysql.FieldTypeString), Value: "own-only"},
		}, 0, 1, 0x0002, t1TS, nil)
		ownMock.TestModeInfo.Lifetime = models.LifetimePerTest
		ownMock.TestModeInfo.IsFiltered = true
		ownMock.Spec.Metadata["type"] = "mocks"

		bg1 := mkPauseExecMock("p1-bg-prep-1", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: tok1},
			{Type: uint16(mysql.FieldTypeString), Value: "system"},
		}, 0, 2, 0x0002, p1TS, nil)
		bg2 := mkPauseExecMock("p1-bg-prep-2", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: tok2},
			{Type: uint16(mysql.FieldTypeString), Value: "system"},
		}, 0, 3, 0x0002, p1TS.Add(time.Second), nil)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "T1", Start: recBase.Add(8 * time.Second), End: recBase.Add(12 * time.Second)},
		})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{ownMock, bg1, bg2} {
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{ownMock}, []*models.Mock{bg1, bg2}, recBase.Add(8*time.Second), recBase.Add(12*time.Second))
		mm.ServeExactWorker([]string{bg1.Name, bg2.Name})
		mm.ServeExactTest("T1", []*models.Mock{ownMock})
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		req, dc := mkPauseExecLive(prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: tokLive},
			{Type: uint16(mysql.FieldTypeString), Value: "system"},
		})
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ok && resp != nil {
			t.Fatalf("deferred open-test refusal (prepared) must not be overridden by background write, got served")
		}
	})
}

// TestMySQL_StartHeartbeatOncePreparedAndText verifies that a heartbeat write
// with a moving timestamp recorded ONCE at app start (pause 0) is brought back
// fresh for every open test (T1, T2, T3, T4) in both prepared and text forms,
// whether or not it was also sent at app start, while a second call in the
// same open test or a different fixed key (another user's value) stays refused.
func TestMySQL_StartHeartbeatOncePreparedAndText(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveBase := recBase.Add(24 * time.Hour)
	startTS := recBase.Add(1 * time.Second)
	recNow := startTS.Format("2006-01-02 15:04:05.000")

	const prepSQL = "UPDATE hb_ms SET seen_at = ?, n = n + 1 WHERE app = ?"

	for _, sendAtStart := range []bool{true, false} {
		mode := "with_start_call"
		if !sendAtStart {
			mode = "without_start_call"
		}

		for _, isText := range []bool{false, true} {
			proto := "prepared"
			if isText {
				proto = "text"
			}
			t.Run(mode+"/"+proto, func(t *testing.T) {
				var startMock *models.Mock
				if isText {
					startMock = mkPauseQueryMock(
						"hb-start-once",
						fmt.Sprintf("UPDATE hb_iso SET seen_at = '%s', n = n + 1 WHERE app = 'a1'", recNow),
						0, 1, 0x0002, startTS, nil,
					)
				} else {
					startMock = mkPauseExecMock(
						"hb-start-once",
						prepSQL,
						[]mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: recNow},
							{Type: uint16(mysql.FieldTypeString), Value: "a1"},
						},
						0, 1, 0x0002, startTS, nil,
					)
				}
				startMock.Spec.Metadata["type"] = "mocks"

				tests := make([]*models.Mock, 4)
				windows := make([]models.TestWindow, 4)
				all := []*models.Mock{startMock}
				for i := 0; i < 4; i++ {
					ws := recBase.Add(time.Duration(10+i*20) * time.Second)
					we := ws.Add(4 * time.Second)
					tm := mkAutoLearnQueryMock(fmt.Sprintf("own-t%d", i+1), fmt.Sprintf("SELECT %d", i+1), 1, ws.Add(time.Second))
					tm.Spec.Metadata["database"] = "shop"
					tm.TestModeInfo.Lifetime = models.LifetimePerTest
					tests[i] = tm
					windows[i] = models.TestWindow{TestCase: fmt.Sprintf("T%d", i+1), Start: ws, End: we}
					all = append(all, tm)
				}

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
				mm.SeedRecordedWindows(windows)
				mm.SetMocksWithWindow(nil, all, models.BaseTime, recBase.Add(time.Hour))
				mm.ServeExactPool(models.PoolKeyNone, []string{startMock.Name})
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)

				callHB := func(offsetSec int, app string) (*mysql.Response, bool, string, error) {
					liveNow := liveBase.Add(time.Duration(offsetSec) * time.Second).Format("2006-01-02 15:04:05.000")
					if isText {
						req, dc := mkPauseQueryLive(fmt.Sprintf("UPDATE hb_iso SET seen_at = '%s', n = n + 1 WHERE app = '%s'", liveNow, app))
						return replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					}
					req, dc := mkPauseExecLive(prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: liveNow},
						{Type: uint16(mysql.FieldTypeString), Value: app},
					})
					return replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				}

				if sendAtStart {
					resp, ok, miss, err := callHB(1, "a1")
					if err != nil || !ok || resp == nil {
						t.Fatalf("app-start heartbeat must be answered: ok=%v err=%v miss=%s", ok, err, miss)
					}
				}

				for i := 0; i < 4; i++ {
					tName := fmt.Sprintf("T%d", i+1)
					mm.ServeExactWorker([]string{startMock.Name})
					mm.ServeExactTest(tName, []*models.Mock{tests[i]})

					// First heartbeat inside each open test MUST be answered.
					resp, ok, miss, err := callHB(10+i*10, "a1")
					if err != nil || !ok || resp == nil {
						t.Fatalf("%s first heartbeat must be answered: ok=%v err=%v miss=%s", tName, ok, err, miss)
					}
					// Another user/app value MUST stay refused.
					if badResp, badOK, _, badErr := callHB(11+i*10, "other-app"); badErr != nil || (badOK && badResp != nil) {
						t.Fatalf("%s different app value must be refused: ok=%v err=%v", tName, badOK, badErr)
					}
					// Second heartbeat inside the SAME test must NOT answer more than once.
					if dupResp, dupOK, _, dupErr := callHB(12+i*10, "a1"); dupErr != nil || (dupOK && dupResp != nil) {
						t.Fatalf("%s second heartbeat in same test must not answer more than once: ok=%v err=%v", tName, dupOK, dupErr)
					}

					mm.ReleaseExactTest(tName, windows[i].End)
					mm.ServeExactPool(fmt.Sprintf("gap-%d", i+1), []string{startMock.Name})
					// Between-tests gap heartbeat MUST keep answering.
					gResp, gOK, gMiss, gErr := callHB(15+i*10, "a1")
					if gErr != nil || !gOK || gResp == nil {
						t.Fatalf("gap after %s heartbeat must be answered: ok=%v err=%v miss=%s", tName, gOK, gErr, gMiss)
					}
				}
			})
		}
	}
}
