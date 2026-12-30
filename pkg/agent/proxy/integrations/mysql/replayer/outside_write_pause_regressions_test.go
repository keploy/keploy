package replayer_test

import (
	"context"
	"fmt"
	"strconv"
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
		rec3SQL   string
		liveSQL   string
		rec1Param mysql.Parameter
		rec2Param mysql.Parameter
		rec3Param mysql.Parameter
		liveParam mysql.Parameter
	}

	cases := []changeCase{
		{
			name:      "decimal",
			table:     "metrics_dec",
			col:       "value",
			rec1SQL:   "INSERT INTO metrics_dec (name, value) VALUES ('cpu', 12.5)",
			rec2SQL:   "INSERT INTO metrics_dec (name, value) VALUES ('cpu', 14.2)",
			rec3SQL:   "INSERT INTO metrics_dec (name, value) VALUES ('cpu', 16.8)",
			liveSQL:   "INSERT INTO metrics_dec (name, value) VALUES ('cpu', 13.7)",
			rec1Param: mysql.Parameter{Type: uint16(mysql.FieldTypeDouble), Value: float64(12.5)},
			rec2Param: mysql.Parameter{Type: uint16(mysql.FieldTypeDouble), Value: float64(14.2)},
			rec3Param: mysql.Parameter{Type: uint16(mysql.FieldTypeDouble), Value: float64(16.8)},
			liveParam: mysql.Parameter{Type: uint16(mysql.FieldTypeDouble), Value: float64(13.7)},
		},
		{
			name:      "negative",
			table:     "metrics_neg",
			col:       "delta",
			rec1SQL:   "INSERT INTO metrics_neg (name, delta) VALUES ('temp', -3)",
			rec2SQL:   "INSERT INTO metrics_neg (name, delta) VALUES ('temp', -5)",
			rec3SQL:   "INSERT INTO metrics_neg (name, delta) VALUES ('temp', -7)",
			liveSQL:   "INSERT INTO metrics_neg (name, delta) VALUES ('temp', -4)",
			rec1Param: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(-3)},
			rec2Param: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(-5)},
			rec3Param: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(-7)},
			liveParam: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(-4)},
		},
		{
			name:      "nine_plus_digits",
			table:     "metrics_big",
			col:       "counter",
			rec1SQL:   "INSERT INTO metrics_big (name, counter) VALUES ('bytes', 100000001)",
			rec2SQL:   "INSERT INTO metrics_big (name, counter) VALUES ('bytes', 100000002)",
			rec3SQL:   "INSERT INTO metrics_big (name, counter) VALUES ('bytes', 100000003)",
			liveSQL:   "INSERT INTO metrics_big (name, counter) VALUES ('bytes', 200000002)",
			rec1Param: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100000001)},
			rec2Param: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100000002)},
			rec3Param: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100000003)},
			liveParam: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(200000002)},
		},
		{
			name:      "year_like",
			table:     "metrics_yr",
			col:       "code",
			rec1SQL:   "INSERT INTO metrics_yr (name, code) VALUES ('rev', 1987)",
			rec2SQL:   "INSERT INTO metrics_yr (name, code) VALUES ('rev', 1991)",
			rec3SQL:   "INSERT INTO metrics_yr (name, code) VALUES ('rev', 1995)",
			liveSQL:   "INSERT INTO metrics_yr (name, code) VALUES ('rev', 2051)",
			rec1Param: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1987)},
			rec2Param: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1991)},
			rec3Param: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1995)},
			liveParam: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2051)},
		},
		{
			name:      "plain_word",
			table:     "metrics_status",
			col:       "status",
			rec1SQL:   "INSERT INTO metrics_status (name, status) VALUES ('job', 'ok')",
			rec2SQL:   "INSERT INTO metrics_status (name, status) VALUES ('job', 'queued')",
			rec3SQL:   "INSERT INTO metrics_status (name, status) VALUES ('job', 'running')",
			liveSQL:   "INSERT INTO metrics_status (name, status) VALUES ('job', 'failed')",
			rec1Param: mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "ok"},
			rec2Param: mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "queued"},
			rec3Param: mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "running"},
			liveParam: mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "failed"},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name+"/text", func(t *testing.T) {
			// Pause 2 carries distinct rec3 so the varying field does not form
			// a cross-pause repeating A,B,A pattern (6D Rule 5; [vmone] YES 11:21).
			pool := []*models.Mock{
				mkPauseQueryMock("m1", tc.rec1SQL, 101, 1, 0x0002, p1TS, nil),
				mkPauseQueryMock("m2", tc.rec2SQL, 102, 2, 0x0002, p1TS.Add(time.Second), nil),
				mkPauseQueryMock("m3", tc.rec3SQL, 201, 3, 0x0002, p2TS, nil),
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
					tc.rec3Param,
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

	// Regression guard (6D Rule 5; [vmone] YES 11:21): when a value repeats
	// across pauses alongside a distinct sibling (A, B, A), an unrecorded C
	// MUST be refused (v3.13.23 refuses changed pause writes too).
	t.Run("repeating_ABA_across_pauses_refuses_new_C", func(t *testing.T) {
		pool := []*models.Mock{
			mkPauseQueryMock("aba-1", "INSERT INTO metrics_status (name, status) VALUES ('job', 'ok')", 101, 1, 0x0002, p1TS, nil),
			mkPauseQueryMock("aba-2", "INSERT INTO metrics_status (name, status) VALUES ('job', 'queued')", 102, 2, 0x0002, p1TS.Add(time.Second), nil),
			mkPauseQueryMock("aba-3", "INSERT INTO metrics_status (name, status) VALUES ('job', 'ok')", 201, 3, 0x0002, p2TS, nil),
		}
		mm, t1, _ := setupPauseManager(t, true, recBase, pool)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		advanceToPause1(mm, true, t1, pool, recBase)

		reqC, dcC := mkPauseQueryLive("INSERT INTO metrics_status (name, status) VALUES ('job', 'failed')")
		if respC, okC, _, errC := replayer.MatchForTest(ctx, zap.NewNop(), reqC, mm, dcC); errC != nil || okC || respC != nil {
			t.Fatalf("A,B,A repeating across pauses MUST refuse unrecorded C ('failed'), got ok=%v id=%d err=%v", okC, okLastIDOf(respC), errC)
		}
	})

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

// TestMySQL_OneIntOutsideWrite16_17_4200 verifies that between-tests single-
// integer plain-OK writes with a never-recorded number are refused (not
// answered with a synthetic OK) across 16, 17, and 4,200 (giant off-heap
// cohort) recordings for UPDATE, INSERT, DELETE, and CALL in both text and
// prepared protocols.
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
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || ok || resp != nil {
					t.Fatalf("n=%d %s text between tests with never-recorded int must be refused, got ok=%v resp=%v err=%v", count, sp.name, ok, resp, err)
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
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || ok || resp != nil {
					t.Fatalf("n=%d %s prepared between tests with never-recorded int must be refused, got ok=%v resp=%v err=%v", count, sp.name, ok, resp, err)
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
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, diskMM, dc)
			if err != nil || ok || resp != nil {
				t.Fatalf("giant n=%d %s text between tests with never-recorded int must be refused, got ok=%v resp=%v err=%v", giantN, sp.name, ok, resp, err)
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
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, diskMM, dc)
			if err != nil || ok || resp != nil {
				t.Fatalf("giant n=%d %s prepared between tests with never-recorded int must be refused, got ok=%v resp=%v err=%v", giantN, sp.name, ok, resp, err)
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
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetRecordingSource(disk.RangeKeys)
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

	// B3 regressions: 13-digit ms epoch (int64 + string) and nomap (!hasSched).
	type hbFormat struct {
		name      string
		isText    bool
		isInt64MS bool
		nomap     bool
	}
	extraCases := []hbFormat{
		{name: "ms_epoch_int64/prepared", isText: false, isInt64MS: true, nomap: false},
		{name: "ms_epoch_string/prepared", isText: false, isInt64MS: false, nomap: false},
		{name: "ms_epoch/text", isText: true, isInt64MS: true, nomap: false},
		{name: "nomap_ms_epoch_int64/prepared", isText: false, isInt64MS: true, nomap: true},
		{name: "nomap_iso/prepared", isText: false, isInt64MS: false, nomap: true},
		{name: "nomap_ms_epoch/text", isText: true, isInt64MS: true, nomap: true},
	}
	for _, tc := range extraCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			recMS := startTS.UnixMilli()
			recMSStr := strconv.FormatInt(recMS, 10)
			var startMock *models.Mock
			switch {
			case tc.isText:
				startMock = mkPauseQueryMock(
					"hb-start-extra",
					fmt.Sprintf("UPDATE hb_ms SET seen_at = %d, n = n + 1 WHERE app = 'a1'", recMS),
					0, 1, 0x0002, startTS, nil,
				)
			case tc.isInt64MS:
				startMock = mkPauseExecMock(
					"hb-start-extra",
					prepSQL,
					[]mysql.Parameter{
						{Type: uint16(mysql.FieldTypeLongLong), Value: recMS},
						{Type: uint16(mysql.FieldTypeString), Value: "a1"},
					},
					0, 1, 0x0002, startTS, nil,
				)
			case tc.nomap:
				startMock = mkPauseExecMock(
					"hb-start-extra",
					prepSQL,
					[]mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: recNow},
						{Type: uint16(mysql.FieldTypeString), Value: "a1"},
					},
					0, 1, 0x0002, startTS, nil,
				)
			default:
				startMock = mkPauseExecMock(
					"hb-start-extra",
					prepSQL,
					[]mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: recMSStr},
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
				tm := mkAutoLearnQueryMock(fmt.Sprintf("own-extra-t%d", i+1), fmt.Sprintf("SELECT %d", i+1), 1, ws.Add(time.Second))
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
			if !tc.nomap {
				mm.SeedRecordedWindows(windows)
			}
			mm.SetMocksWithWindow(nil, all, models.BaseTime, recBase.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, []string{startMock.Name})
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)

			callHB := func(offsetSec int, app string) (*mysql.Response, bool, string, error) {
				ts := liveBase.Add(time.Duration(offsetSec) * time.Second)
				switch {
				case tc.isText:
					req, dc := mkPauseQueryLive(fmt.Sprintf("UPDATE hb_ms SET seen_at = %d, n = n + 1 WHERE app = '%s'", ts.UnixMilli(), app))
					return replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				case tc.isInt64MS:
					req, dc := mkPauseExecLive(prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeLongLong), Value: ts.UnixMilli()},
						{Type: uint16(mysql.FieldTypeString), Value: app},
					})
					return replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				case tc.nomap:
					req, dc := mkPauseExecLive(prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: ts.Format("2006-01-02 15:04:05.000")},
						{Type: uint16(mysql.FieldTypeString), Value: app},
					})
					return replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				default:
					req, dc := mkPauseExecLive(prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: strconv.FormatInt(ts.UnixMilli(), 10)},
						{Type: uint16(mysql.FieldTypeString), Value: app},
					})
					return replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				}
			}

			if resp, ok, miss, err := callHB(1, "a1"); err != nil || !ok || resp == nil {
				t.Fatalf("app-start heartbeat must be answered: ok=%v err=%v miss=%s", ok, err, miss)
			}
			for i := 0; i < 4; i++ {
				tName := fmt.Sprintf("T%d", i+1)
				mm.ServeExactWorker([]string{startMock.Name})
				mm.ServeExactTest(tName, []*models.Mock{tests[i]})

				resp, ok, miss, err := callHB(10+i*10, "a1")
				if err != nil || !ok || resp == nil {
					t.Fatalf("%s first heartbeat must be answered: ok=%v err=%v miss=%s", tName, ok, err, miss)
				}
				if badResp, badOK, _, badErr := callHB(11+i*10, "other-app"); badErr != nil || (badOK && badResp != nil) {
					t.Fatalf("%s different app value must be refused: ok=%v err=%v", tName, badOK, badErr)
				}
				if dupResp, dupOK, _, dupErr := callHB(12+i*10, "a1"); dupErr != nil || (dupOK && dupResp != nil) {
					t.Fatalf("%s second heartbeat in same test must not answer more than once: ok=%v err=%v", tName, dupOK, dupErr)
				}
				mm.ReleaseExactTest(tName, windows[i].End)
			}
		})
	}
}

// TestMySQL_BetweenTestsDataWriteChangedValues_TwoWorkersAndRowKey verifies:
//   - Two workers/tenants sharing a between-tests UPDATE/INSERT shape do not
//     poison each other via a call-wide known-value flag (orders' own call
//     still answers with orders' recording while a known recorded value on the
//     differing payload slot stays refused).
//   - An UPDATE whose SET slot and WHERE row-key slot both differ (including
//     reordered SET assignments) MUST be refused rather than serving another
//     row's recording.
func TestMySQL_BetweenTestsDataWriteChangedValues_TwoWorkersAndRowKey(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveBase := recBase.Add(24 * time.Hour)
	p1TS := recBase.Add(15 * time.Second)

	setupPause1 := func(t *testing.T, mocks []*models.Mock) *proxy.MockManager {
		t.Helper()
		names := make([]string, len(mocks))
		for i, m := range mocks {
			m.Spec.Metadata["type"] = "mocks"
			names[i] = m.Name
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "T1", Start: recBase.Add(8 * time.Second), End: recBase.Add(12 * time.Second)},
			{TestCase: "T2", Start: recBase.Add(28 * time.Second), End: recBase.Add(32 * time.Second)},
		})
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recBase.Add(time.Hour))
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", recBase.Add(12*time.Second))
		mm.ServeExactPool("gap-1", names)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	t.Run("two_workers_update/text", func(t *testing.T) {
		r1 := mkPauseQueryMock("w-billing", "UPDATE worker_stats SET note = 'alpha' WHERE worker = 'billing'", 101, 1, 0x0002, p1TS, nil)
		r2 := mkPauseQueryMock("w-orders", "UPDATE worker_stats SET note = 'beta' WHERE worker = 'orders'", 202, 1, 0x0002, p1TS.Add(time.Second), nil)
		mm := setupPause1(t, []*models.Mock{r1, r2})

		// Orders sends a new plain word: must NOT be poisoned by billing's row
		// differing on worker='orders' (which is in the known value set).
		req, dc := mkPauseQueryLive("UPDATE worker_stats SET note = 'gamma' WHERE worker = 'orders'")
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("orders changed-value UPDATE must be answered, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if got := okLastIDOf(resp); got != 202 {
			t.Fatalf("expected orders recording LastInsertID=202, got %d", got)
		}
	})

	t.Run("two_workers_update/prepared", func(t *testing.T) {
		const sql = "UPDATE worker_stats SET note = ? WHERE worker = ?"
		r1 := mkPauseExecMock("wp-billing", sql, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "alpha"},
			{Type: uint16(mysql.FieldTypeString), Value: "billing"},
		}, 101, 1, 0x0002, p1TS, nil)
		r2 := mkPauseExecMock("wp-orders", sql, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "beta"},
			{Type: uint16(mysql.FieldTypeString), Value: "orders"},
		}, 202, 1, 0x0002, p1TS.Add(time.Second), nil)
		mm := setupPause1(t, []*models.Mock{r1, r2})

		req, dc := mkPauseExecLive(sql, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "gamma"},
			{Type: uint16(mysql.FieldTypeString), Value: "orders"},
		})
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("orders prepared UPDATE must be answered, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if got := okLastIDOf(resp); got != 202 {
			t.Fatalf("expected orders recording LastInsertID=202, got %d", got)
		}
	})

	t.Run("two_workers_insert/text", func(t *testing.T) {
		r1 := mkPauseQueryMock("i-billing", "INSERT INTO events (svc, note) VALUES ('billing', 'alpha')", 301, 1, 0x0002, p1TS, nil)
		r2 := mkPauseQueryMock("i-orders", "INSERT INTO events (svc, note) VALUES ('orders', 'beta')", 302, 1, 0x0002, p1TS.Add(time.Second), nil)
		mm := setupPause1(t, []*models.Mock{r1, r2})

		req, dc := mkPauseQueryLive("INSERT INTO events (svc, note) VALUES ('orders', 'gamma')")
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("orders changed-value INSERT must be answered, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if got := okLastIDOf(resp); got != 302 {
			t.Fatalf("expected orders recording LastInsertID=302, got %d", got)
		}
	})

	t.Run("two_workers_insert/prepared", func(t *testing.T) {
		const sql = "INSERT INTO events (svc, note) VALUES (?, ?)"
		r1 := mkPauseExecMock("ip-billing", sql, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "billing"},
			{Type: uint16(mysql.FieldTypeString), Value: "alpha"},
		}, 301, 1, 0x0002, p1TS, nil)
		r2 := mkPauseExecMock("ip-orders", sql, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "orders"},
			{Type: uint16(mysql.FieldTypeString), Value: "beta"},
		}, 302, 1, 0x0002, p1TS.Add(time.Second), nil)
		mm := setupPause1(t, []*models.Mock{r1, r2})

		req, dc := mkPauseExecLive(sql, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "orders"},
			{Type: uint16(mysql.FieldTypeString), Value: "gamma"},
		})
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("orders prepared INSERT must be answered, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if got := okLastIDOf(resp); got != 302 {
			t.Fatalf("expected orders recording LastInsertID=302, got %d", got)
		}
	})

	t.Run("row_key_mismatch_after_set_diff/text", func(t *testing.T) {
		r1 := mkPauseQueryMock("row-1", "UPDATE cust_notes SET note = 'alpha' WHERE id = 1", 11, 1, 0x0002, p1TS, nil)
		mm := setupPause1(t, []*models.Mock{r1})

		req, dc := mkPauseQueryLive("UPDATE cust_notes SET note = 'gamma' WHERE id = 2")
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || (ok && resp != nil) {
			t.Fatalf("UPDATE with different WHERE id=2 must be refused (must not serve id=1), got ok=%v err=%v", ok, err)
		}
	})

	t.Run("row_key_mismatch_after_set_diff/prepared", func(t *testing.T) {
		const sql = "UPDATE cust_notes SET note = ? WHERE id = ?"
		r1 := mkPauseExecMock("rowp-1", sql, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "alpha"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
		}, 11, 1, 0x0002, p1TS, nil)
		mm := setupPause1(t, []*models.Mock{r1})

		req, dc := mkPauseExecLive(sql, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "gamma"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2)},
		})
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || (ok && resp != nil) {
			t.Fatalf("prepared UPDATE with different WHERE id=2 must be refused, got ok=%v err=%v", ok, err)
		}
	})

	t.Run("row_key_mismatch_reordered_set/text", func(t *testing.T) {
		r1 := mkPauseQueryMock("rowr-1", "UPDATE cust_notes SET tag = 'x', note = 'alpha' WHERE id = 1", 11, 1, 0x0002, p1TS, nil)
		mm := setupPause1(t, []*models.Mock{r1})

		req, dc := mkPauseQueryLive("UPDATE cust_notes SET note = 'gamma', tag = 'x' WHERE id = 2")
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || (ok && resp != nil) {
			t.Fatalf("reordered-SET UPDATE with different WHERE id=2 must be refused, got ok=%v err=%v", ok, err)
		}
	})

	// cc2 B1: 1 recording left per owner (cpu/mem), single recording, and
	// upsert with identical LastInsertID (AsToday), in gap and at app start.
	for _, atStart := range []bool{false, true} {
		phase := "gap"
		recTS := p1TS
		if atStart {
			phase = "app_start"
			recTS = recBase.Add(1 * time.Second)
		}
		setupPhase := func(t *testing.T, mocks []*models.Mock) *proxy.MockManager {
			t.Helper()
			names := make([]string, len(mocks))
			for i, m := range mocks {
				m.Spec.Metadata["type"] = "mocks"
				names[i] = m.Name
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "T1", Start: recBase.Add(8 * time.Second), End: recBase.Add(12 * time.Second)},
				{TestCase: "T2", Start: recBase.Add(28 * time.Second), End: recBase.Add(32 * time.Second)},
			})
			mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recBase.Add(time.Hour))
			if atStart {
				mm.ServeExactPool(models.PoolKeyNone, names)
			} else {
				mm.ServeExactTest("T1", nil)
				mm.ReleaseExactTest("T1", recBase.Add(12*time.Second))
				mm.ServeExactPool("gap-1", names)
			}
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)
			return mm
		}

		t.Run("one_left_cpu_mem/"+phase+"/text", func(t *testing.T) {
			rCPU := mkPauseQueryMock("m-cpu", "INSERT INTO metrics (name, value) VALUES ('cpu', 12.5)", 101, 1, 0x0002, recTS, nil)
			rMem := mkPauseQueryMock("m-mem", "INSERT INTO metrics (name, value) VALUES ('mem', 40.1)", 102, 1, 0x0002, recTS.Add(time.Second), nil)
			mm := setupPhase(t, []*models.Mock{rCPU, rMem})

			req1, dc1 := mkPauseQueryLive("INSERT INTO metrics (name, value) VALUES ('cpu', 13.7)")
			resp1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req1, mm, dc1)
			if err1 != nil || !ok1 || resp1 == nil || okLastIDOf(resp1) != 101 {
				t.Fatalf("cpu must get 101, got ok=%v id=%d err=%v miss=%s", ok1, okLastIDOf(resp1), err1, miss1)
			}
			req2, dc2 := mkPauseQueryLive("INSERT INTO metrics (name, value) VALUES ('mem', 41.9)")
			resp2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req2, mm, dc2)
			if err2 != nil || !ok2 || resp2 == nil || okLastIDOf(resp2) != 102 {
				t.Fatalf("mem must get 102, got ok=%v id=%d err=%v miss=%s", ok2, okLastIDOf(resp2), err2, miss2)
			}
		})

		t.Run("one_left_cpu_mem/"+phase+"/prepared", func(t *testing.T) {
			const sql = "INSERT INTO metrics (name, value) VALUES (?, ?)"
			rCPU := mkPauseExecMock("mp-cpu", sql, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "cpu"},
				{Type: uint16(mysql.FieldTypeDouble), Value: float64(12.5)},
			}, 101, 1, 0x0002, recTS, nil)
			rMem := mkPauseExecMock("mp-mem", sql, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "mem"},
				{Type: uint16(mysql.FieldTypeDouble), Value: float64(40.1)},
			}, 102, 1, 0x0002, recTS.Add(time.Second), nil)
			mm := setupPhase(t, []*models.Mock{rCPU, rMem})

			req1, dc1 := mkPauseExecLive(sql, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "cpu"},
				{Type: uint16(mysql.FieldTypeDouble), Value: float64(13.7)},
			})
			resp1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req1, mm, dc1)
			if err1 != nil || !ok1 || resp1 == nil || okLastIDOf(resp1) != 101 {
				t.Fatalf("cpu prepared must get 101, got ok=%v id=%d err=%v miss=%s", ok1, okLastIDOf(resp1), err1, miss1)
			}
			req2, dc2 := mkPauseExecLive(sql, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "mem"},
				{Type: uint16(mysql.FieldTypeDouble), Value: float64(41.9)},
			})
			resp2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req2, mm, dc2)
			if err2 != nil || !ok2 || resp2 == nil || okLastIDOf(resp2) != 102 {
				t.Fatalf("mem prepared must get 102, got ok=%v id=%d err=%v miss=%s", ok2, okLastIDOf(resp2), err2, miss2)
			}
		})

		t.Run("single_rec_and_same_id_upsert/"+phase+"/text", func(t *testing.T) {
			r1 := mkPauseQueryMock("s-1", "INSERT INTO metrics_one (name, value) VALUES ('cpu', 12.5)", 101, 1, 0x0002, recTS, nil)
			mm1 := setupPhase(t, []*models.Mock{r1})
			req1, dc1 := mkPauseQueryLive("INSERT INTO metrics_one (name, value) VALUES ('cpu', 13.7)")
			resp1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req1, mm1, dc1)
			if err1 != nil || !ok1 || resp1 == nil || okLastIDOf(resp1) != 101 {
				t.Fatalf("single rec must get 101, got ok=%v id=%d err=%v miss=%s", ok1, okLastIDOf(resp1), err1, miss1)
			}

			u1 := mkPauseQueryMock("u-1", "INSERT INTO metrics_up (name, value) VALUES ('cpu', 12.5) ON DUPLICATE KEY UPDATE value = 12.5", 501, 1, 0x0002, recTS, nil)
			u2 := mkPauseQueryMock("u-2", "INSERT INTO metrics_up (name, value) VALUES ('cpu', 14.2) ON DUPLICATE KEY UPDATE value = 14.2", 501, 1, 0x0002, recTS.Add(time.Second), nil)
			mm2 := setupPhase(t, []*models.Mock{u1, u2})
			req2, dc2 := mkPauseQueryLive("INSERT INTO metrics_up (name, value) VALUES ('cpu', 13.7) ON DUPLICATE KEY UPDATE value = 13.7")
			resp2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req2, mm2, dc2)
			if err2 != nil || !ok2 || resp2 == nil || okLastIDOf(resp2) != 501 {
				t.Fatalf("same-id upsert must get 501, got ok=%v id=%d err=%v miss=%s", ok2, okLastIDOf(resp2), err2, miss2)
			}
		})
	}

	// cc2 B2: A, A, B in gap 1 (with gap 2 recordings also staged) -- second A
	// must NOT steal B's recording, and B must then receive its own recording.
	t.Run("aab_second_a_does_not_steal_b/text", func(t *testing.T) {
		p2TS := recBase.Add(35 * time.Second)
		mocks := []*models.Mock{
			mkPauseQueryMock("a1", "INSERT INTO metrics_aab (name, value) VALUES ('cpu', 12.5)", 101, 1, 0x0002, p1TS, nil),
			mkPauseQueryMock("b1", "INSERT INTO metrics_aab (name, value) VALUES ('mem', 40.1)", 102, 1, 0x0002, p1TS.Add(time.Second), nil),
			mkPauseQueryMock("a2", "INSERT INTO metrics_aab (name, value) VALUES ('cpu', 14.2)", 201, 1, 0x0002, p2TS, nil),
			mkPauseQueryMock("b2", "INSERT INTO metrics_aab (name, value) VALUES ('mem', 42.3)", 202, 1, 0x0002, p2TS.Add(time.Second), nil),
		}
		mm := setupPause1(t, mocks)

		reqA1, dcA1 := mkPauseQueryLive("INSERT INTO metrics_aab (name, value) VALUES ('cpu', 13.7)")
		respA1, okA1, missA1, errA1 := replayer.MatchForTest(ctx, zap.NewNop(), reqA1, mm, dcA1)
		if errA1 != nil || !okA1 || respA1 == nil || okLastIDOf(respA1) != 101 {
			t.Fatalf("first A must get 101, got ok=%v id=%d err=%v miss=%s", okA1, okLastIDOf(respA1), errA1, missA1)
		}
		reqA2, dcA2 := mkPauseQueryLive("INSERT INTO metrics_aab (name, value) VALUES ('cpu', 13.9)")
		respA2, okA2, _, errA2 := replayer.MatchForTest(ctx, zap.NewNop(), reqA2, mm, dcA2)
		if errA2 != nil || (okA2 && respA2 != nil) {
			t.Fatalf("second A must NOT steal B's recording (must refuse), got ok=%v id=%d err=%v", okA2, okLastIDOf(respA2), errA2)
		}
		reqB, dcB := mkPauseQueryLive("INSERT INTO metrics_aab (name, value) VALUES ('mem', 41.9)")
		respB, okB, missB, errB := replayer.MatchForTest(ctx, zap.NewNop(), reqB, mm, dcB)
		if errB != nil || !okB || respB == nil || okLastIDOf(respB) != 102 {
			t.Fatalf("B must still get 102 after second A, got ok=%v id=%d err=%v miss=%s", okB, okLastIDOf(respB), errB, missB)
		}
	})

	t.Run("aab_second_a_does_not_steal_b/prepared", func(t *testing.T) {
		const sql = "INSERT INTO metrics_aab (name, value) VALUES (?, ?)"
		p2TS := recBase.Add(35 * time.Second)
		mocks := []*models.Mock{
			mkPauseExecMock("ap1", sql, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "cpu"}, {Type: uint16(mysql.FieldTypeDouble), Value: float64(12.5)}}, 101, 1, 0x0002, p1TS, nil),
			mkPauseExecMock("bp1", sql, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "mem"}, {Type: uint16(mysql.FieldTypeDouble), Value: float64(40.1)}}, 102, 1, 0x0002, p1TS.Add(time.Second), nil),
			mkPauseExecMock("ap2", sql, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "cpu"}, {Type: uint16(mysql.FieldTypeDouble), Value: float64(14.2)}}, 201, 1, 0x0002, p2TS, nil),
			mkPauseExecMock("bp2", sql, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "mem"}, {Type: uint16(mysql.FieldTypeDouble), Value: float64(42.3)}}, 202, 1, 0x0002, p2TS.Add(time.Second), nil),
		}
		mm := setupPause1(t, mocks)

		reqA1, dcA1 := mkPauseExecLive(sql, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "cpu"}, {Type: uint16(mysql.FieldTypeDouble), Value: float64(13.7)}})
		respA1, okA1, missA1, errA1 := replayer.MatchForTest(ctx, zap.NewNop(), reqA1, mm, dcA1)
		if errA1 != nil || !okA1 || respA1 == nil || okLastIDOf(respA1) != 101 {
			t.Fatalf("first A prepared must get 101, got ok=%v id=%d err=%v miss=%s", okA1, okLastIDOf(respA1), errA1, missA1)
		}
		reqA2, dcA2 := mkPauseExecLive(sql, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "cpu"}, {Type: uint16(mysql.FieldTypeDouble), Value: float64(13.9)}})
		respA2, okA2, _, errA2 := replayer.MatchForTest(ctx, zap.NewNop(), reqA2, mm, dcA2)
		if errA2 != nil || (okA2 && respA2 != nil) {
			t.Fatalf("second A prepared must NOT steal B's recording, got ok=%v id=%d err=%v", okA2, okLastIDOf(respA2), errA2)
		}
		reqB, dcB := mkPauseExecLive(sql, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "mem"}, {Type: uint16(mysql.FieldTypeDouble), Value: float64(41.9)}})
		respB, okB, missB, errB := replayer.MatchForTest(ctx, zap.NewNop(), reqB, mm, dcB)
		if errB != nil || !okB || respB == nil || okLastIDOf(respB) != 102 {
			t.Fatalf("B prepared must still get 102, got ok=%v id=%d err=%v miss=%s", okB, okLastIDOf(respB), errB, missB)
		}
	})

	// cc2 B3: worker write recorded inside open test T1's own window with new
	// UUID must be served during T1 (not refused as a future-pause recording).
	for _, isText := range []bool{true, false} {
		proto := "prepared"
		if isText {
			proto = "text"
		}
		t.Run("worker_write_inside_open_test_own_window/"+proto, func(t *testing.T) {
			const sql = "UPDATE jobs SET lock_token = ? WHERE queue = ?"
			t1Start := recBase.Add(8 * time.Second)
			t1End := recBase.Add(12 * time.Second)
			var w1, w2 *models.Mock
			if isText {
				w1 = mkPauseQueryMock("wk-1", "UPDATE jobs SET lock_token = '11111111-1111-4111-8111-111111111111' WHERE queue = 'default'", 0, 1, 0x0002, t1Start.Add(1*time.Second), nil)
				w2 = mkPauseQueryMock("wk-2", "UPDATE jobs SET lock_token = '22222222-2222-4222-8222-222222222222' WHERE queue = 'default'", 0, 1, 0x0002, t1Start.Add(2*time.Second), nil)
			} else {
				w1 = mkPauseExecMock("wk-1", sql, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111111"},
					{Type: uint16(mysql.FieldTypeString), Value: "default"},
				}, 0, 1, 0x0002, t1Start.Add(1*time.Second), nil)
				w2 = mkPauseExecMock("wk-2", sql, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "22222222-2222-4222-8222-222222222222"},
					{Type: uint16(mysql.FieldTypeString), Value: "default"},
				}, 0, 1, 0x0002, t1Start.Add(2*time.Second), nil)
			}
			w1.Spec.Metadata["type"] = "mocks"
			w2.Spec.Metadata["type"] = "mocks"
			ownT1 := mkAutoLearnQueryMock("own-t1-wk", "SELECT 1", 1, t1Start.Add(500*time.Millisecond))
			ownT1.Spec.Metadata["database"] = "shop"
			ownT1.TestModeInfo.Lifetime = models.LifetimePerTest

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "T1", Start: t1Start, End: t1End},
				{TestCase: "T2", Start: recBase.Add(28 * time.Second), End: recBase.Add(32 * time.Second)},
			})
			mm.SetMocksWithWindow(nil, []*models.Mock{w1, w2, ownT1}, models.BaseTime, recBase.Add(time.Hour))
			mm.ServeExactWorker([]string{w1.Name, w2.Name})
			mm.ServeExactTest("T1", []*models.Mock{ownT1})
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)

			var (
				resp *mysql.Response
				ok   bool
				miss string
				err  error
			)
			if isText {
				req, dc := mkPauseQueryLive("UPDATE jobs SET lock_token = '33333333-3333-4333-8333-333333333333' WHERE queue = 'default'")
				resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			} else {
				req, dc := mkPauseExecLive(sql, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "33333333-3333-4333-8333-333333333333"},
					{Type: uint16(mysql.FieldTypeString), Value: "default"},
				})
				resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			}
			if err != nil || !ok || resp == nil {
				t.Fatalf("worker write recorded inside T1's own window must be served during T1, got ok=%v err=%v miss=%s", ok, err, miss)
			}
		})
	}
}

// TestMySQL_OutsidePauseNarrowingAndGapRepeat verifies outside-pause owner
// narrowing, spent-recording gap repeat, per-candidate known-value skipping,
// and two-recording same-key row-key refusal (text and prepared, gap and app
// start):
//  1. A changing field matching a later gap's recording must not empty the
//     present pause's unused recording (metrics with workers=3 vs workers=4).
//  2. A single registration recording used up at app start must still repeat
//     once per subsequent gap via lookupMySQLOutsideWriteGapRepeat (and refuse
//     a second call in the same gap).
//  3. When the oldest recording is flagged knownValRejected and a second
//     unflagged recording in the present pause fits, the second must be served.
//  4. Two recordings of id=1 with different notes must still refuse a live
//     UPDATE targeting id=2 (text, prepared, and reordered SET).
func TestMySQL_OutsidePauseNarrowingAndGapRepeat(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveBase := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	startTS := recBase.Add(1 * time.Second)
	p1TS := recBase.Add(15 * time.Second)
	p2TS := recBase.Add(35 * time.Second)

	setupAtPhaseWithKnown := func(t *testing.T, atStart bool, mocks []*models.Mock, knownVals ...string) *proxy.MockManager {
		t.Helper()
		names := make([]string, len(mocks))
		for i, m := range mocks {
			m.Spec.Metadata["type"] = "mocks"
			names[i] = m.Name
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "T1", Start: recBase.Add(8 * time.Second), End: recBase.Add(12 * time.Second)},
			{TestCase: "T2", Start: recBase.Add(28 * time.Second), End: recBase.Add(32 * time.Second)},
			{TestCase: "T3", Start: recBase.Add(48 * time.Second), End: recBase.Add(52 * time.Second)},
		})
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recBase.Add(time.Hour))
		if atStart {
			mm.ServeExactPool(models.PoolKeyNone, names)
		} else {
			mm.ServeExactTest("T1", nil)
			mm.ReleaseExactTest("T1", recBase.Add(12*time.Second))
			mm.ServeExactPool("gap-1", names)
		}
		ks := dynamicval.NewKnownSet()
		for _, kv := range knownVals {
			ks.Add(kv)
		}
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}
	setupAtPhase := func(t *testing.T, atStart bool, mocks []*models.Mock) *proxy.MockManager {
		t.Helper()
		return setupAtPhaseWithKnown(t, atStart, mocks)
	}

	okLastIDOf := func(resp *mysql.Response) uint64 {
		if resp == nil {
			return 0
		}
		if okP, ok := resp.Message.(*mysql.OKPacket); ok && okP != nil {
			return okP.LastInsertID
		}
		return 0
	}

	// Case 1: metrics worker with workers=4 matching later gap must still
	// serve present pause's unused recording (101), text and prepared, gap and app start.
	for _, atStart := range []bool{false, true} {
		phase := "gap"
		curTS, nextTS := p1TS, p2TS
		if atStart {
			phase = "app_start"
			curTS, nextTS = startTS, p1TS
		}
		for _, isText := range []bool{true, false} {
			proto := "prepared"
			if isText {
				proto = "text"
			}
			t.Run("metrics_later_gap_workers/"+phase+"/"+proto, func(t *testing.T) {
				const sql = "INSERT INTO metrics (name, value, workers) VALUES (?, ?, ?)"
				var r1, r2 *models.Mock
				if isText {
					r1 = mkPauseQueryMock("m-cur", "INSERT INTO metrics (name, value, workers) VALUES ('cpu', 12.5, 3)", 101, 1, 0x0002, curTS, nil)
					r2 = mkPauseQueryMock("m-next", "INSERT INTO metrics (name, value, workers) VALUES ('cpu', 13.9, 4)", 102, 1, 0x0002, nextTS, nil)
				} else {
					r1 = mkPauseExecMock("m-cur", sql, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "cpu"},
						{Type: uint16(mysql.FieldTypeDouble), Value: float64(12.5)},
						{Type: uint16(mysql.FieldTypeLongLong), Value: int64(3)},
					}, 101, 1, 0x0002, curTS, nil)
					r2 = mkPauseExecMock("m-next", sql, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "cpu"},
						{Type: uint16(mysql.FieldTypeDouble), Value: float64(13.9)},
						{Type: uint16(mysql.FieldTypeLongLong), Value: int64(4)},
					}, 102, 1, 0x0002, nextTS, nil)
				}
				mm := setupAtPhase(t, atStart, []*models.Mock{r1, r2})
				var (
					resp *mysql.Response
					ok   bool
					miss string
					err  error
				)
				if isText {
					req, dc := mkPauseQueryLive("INSERT INTO metrics (name, value, workers) VALUES ('cpu', 12.9, 4)")
					resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				} else {
					req, dc := mkPauseExecLive(sql, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "cpu"},
						{Type: uint16(mysql.FieldTypeDouble), Value: float64(12.9)},
						{Type: uint16(mysql.FieldTypeLongLong), Value: int64(4)},
					})
					resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				}
				if err != nil || !ok || resp == nil || okLastIDOf(resp) != 101 {
					t.Fatalf("metrics (%s/%s) must serve present pause 101, got ok=%v id=%d err=%v miss=%s", phase, proto, ok, okLastIDOf(resp), err, miss)
				}
			})
		}
	}

	// Case 2: single registration write recorded once at app start with
	// version 1.4.2; live sends 1.4.3 at app start (answered 101), then 1.4.3
	// in gap 1 (answered 101 once per gap), then 1.4.3 again in gap 1 (refused).
	for _, isText := range []bool{true, false} {
		proto := "prepared"
		if isText {
			proto = "text"
		}
		t.Run("registration_repeat_next_gap/"+proto, func(t *testing.T) {
			const sql = "INSERT INTO service_registry (name, version) VALUES (?, ?) ON DUPLICATE KEY UPDATE version = VALUES(version)"
			var r1 *models.Mock
			if isText {
				r1 = mkPauseQueryMock("reg-1", "INSERT INTO service_registry (name, version) VALUES ('svc', '1.4.2') ON DUPLICATE KEY UPDATE version = VALUES(version)", 101, 1, 0x0002, startTS, nil)
			} else {
				r1 = mkPauseExecMock("reg-1", sql, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "svc"},
					{Type: uint16(mysql.FieldTypeString), Value: "1.4.2"},
				}, 101, 1, 0x0002, startTS, nil)
			}
			mm := setupAtPhase(t, true, []*models.Mock{r1})

			callReg := func(ver string) (*mysql.Response, bool, string, error) {
				if isText {
					req, dc := mkPauseQueryLive(fmt.Sprintf("INSERT INTO service_registry (name, version) VALUES ('svc', '%s') ON DUPLICATE KEY UPDATE version = VALUES(version)", ver))
					return replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				}
				req, dc := mkPauseExecLive(sql, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "svc"},
					{Type: uint16(mysql.FieldTypeString), Value: ver},
				})
				return replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			}

			resp0, ok0, miss0, err0 := callReg("1.4.3")
			if err0 != nil || !ok0 || resp0 == nil || okLastIDOf(resp0) != 101 {
				t.Fatalf("app-start registration (%s) must answer 101, got ok=%v id=%d err=%v miss=%s", proto, ok0, okLastIDOf(resp0), err0, miss0)
			}
			mm.ServeExactTest("T1", nil)
			mm.ReleaseExactTest("T1", recBase.Add(12*time.Second))
			mm.ServeExactPool("gap-1", []string{r1.Name})

			resp1, ok1, miss1, err1 := callReg("1.4.3")
			if err1 != nil || !ok1 || resp1 == nil || okLastIDOf(resp1) != 101 {
				t.Fatalf("gap-1 registration (%s) must repeat caller's own answer 101 once per gap, got ok=%v id=%d err=%v miss=%s", proto, ok1, okLastIDOf(resp1), err1, miss1)
			}
			resp2, ok2, _, err2 := callReg("1.4.3")
			if err2 != nil || (ok2 && resp2 != nil) {
				t.Fatalf("second gap-1 registration (%s) in same gap must be refused, got ok=%v id=%d err=%v", proto, ok2, okLastIDOf(resp2), err2)
			}
		})
	}

	// Case 3: oldest recording ('cpu_load', 12.5, 'idle') -> 101 is flagged
	// knownValRejected when live sends ('mem_load', 41.9, 'idle'); second unflagged
	// recording ('mem_load', 40.1, 'busy') -> 102 must be served (text & prepared, gap & app start).
	for _, atStart := range []bool{false, true} {
		phase := "gap"
		ts1, ts2 := p1TS, p1TS.Add(time.Second)
		if atStart {
			phase = "app_start"
			ts1, ts2 = startTS, startTS.Add(time.Second)
		}
		for _, isText := range []bool{true, false} {
			proto := "prepared"
			if isText {
				proto = "text"
			}
			t.Run("oldest_flagged_second_fits/"+phase+"/"+proto, func(t *testing.T) {
				const sql = "INSERT INTO metrics (name, value, state) VALUES (?, ?, ?)"
				var r1, r2 *models.Mock
				if isText {
					r1 = mkPauseQueryMock("ms-cpu", "INSERT INTO metrics (name, value, state) VALUES ('cpu_load', 12.5, 'idle')", 101, 1, 0x0002, ts1, nil)
					r2 = mkPauseQueryMock("ms-mem", "INSERT INTO metrics (name, value, state) VALUES ('mem_load', 40.1, 'busy')", 102, 1, 0x0002, ts2, nil)
				} else {
					r1 = mkPauseExecMock("ms-cpu", sql, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "cpu_load"},
						{Type: uint16(mysql.FieldTypeDouble), Value: float64(12.5)},
						{Type: uint16(mysql.FieldTypeString), Value: "idle"},
					}, 101, 1, 0x0002, ts1, nil)
					r2 = mkPauseExecMock("ms-mem", sql, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "mem_load"},
						{Type: uint16(mysql.FieldTypeDouble), Value: float64(40.1)},
						{Type: uint16(mysql.FieldTypeString), Value: "busy"},
					}, 102, 1, 0x0002, ts2, nil)
				}
				mm := setupAtPhaseWithKnown(t, atStart, []*models.Mock{r1, r2}, "mem_load")
				var (
					resp *mysql.Response
					ok   bool
					miss string
					err  error
				)
				if isText {
					req, dc := mkPauseQueryLive("INSERT INTO metrics (name, value, state) VALUES ('mem_load', 41.9, 'idle')")
					resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				} else {
					req, dc := mkPauseExecLive(sql, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "mem_load"},
						{Type: uint16(mysql.FieldTypeDouble), Value: float64(41.9)},
						{Type: uint16(mysql.FieldTypeString), Value: "idle"},
					})
					resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				}
				if err != nil || !ok || resp == nil || okLastIDOf(resp) != 102 {
					t.Fatalf("oldest flagged (%s/%s) must serve second unflagged 102, got ok=%v id=%d err=%v miss=%s", phase, proto, ok, okLastIDOf(resp), err, miss)
				}
			})
		}
	}

	// Case 4: two recordings of id=1 with different notes; live UPDATE for
	// id=2 must be refused (text, prepared, reordered SET).
	t.Run("two_same_id_row_key_mismatch/text", func(t *testing.T) {
		r1 := mkPauseQueryMock("r2-1", "UPDATE cust_notes SET note = 'alpha' WHERE id = 1", 11, 1, 0x0002, p1TS, nil)
		r2 := mkPauseQueryMock("r2-2", "UPDATE cust_notes SET note = 'beta' WHERE id = 1", 12, 1, 0x0002, p1TS.Add(time.Second), nil)
		mm := setupAtPhase(t, false, []*models.Mock{r1, r2})
		req, dc := mkPauseQueryLive("UPDATE cust_notes SET note = 'gamma' WHERE id = 2")
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || (ok && resp != nil) {
			t.Fatalf("two-rec UPDATE id=2 must be refused, got ok=%v id=%d err=%v", ok, okLastIDOf(resp), err)
		}
	})
	t.Run("two_same_id_row_key_mismatch/prepared", func(t *testing.T) {
		const sql = "UPDATE cust_notes SET note = ? WHERE id = ?"
		r1 := mkPauseExecMock("rp2-1", sql, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "alpha"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
		}, 11, 1, 0x0002, p1TS, nil)
		r2 := mkPauseExecMock("rp2-2", sql, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "beta"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
		}, 12, 1, 0x0002, p1TS.Add(time.Second), nil)
		mm := setupAtPhase(t, false, []*models.Mock{r1, r2})
		req, dc := mkPauseExecLive(sql, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "gamma"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2)},
		})
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || (ok && resp != nil) {
			t.Fatalf("two-rec prepared UPDATE id=2 must be refused, got ok=%v id=%d err=%v", ok, okLastIDOf(resp), err)
		}
	})
	t.Run("two_same_id_row_key_mismatch/reordered_set", func(t *testing.T) {
		r1 := mkPauseQueryMock("rr2-1", "UPDATE cust_notes SET tag = 'x', note = 'alpha' WHERE id = 1", 11, 1, 0x0002, p1TS, nil)
		r2 := mkPauseQueryMock("rr2-2", "UPDATE cust_notes SET tag = 'x', note = 'beta' WHERE id = 1", 12, 1, 0x0002, p1TS.Add(time.Second), nil)
		mm := setupAtPhase(t, false, []*models.Mock{r1, r2})
		req, dc := mkPauseQueryLive("UPDATE cust_notes SET note = 'gamma', tag = 'x' WHERE id = 2")
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || (ok && resp != nil) {
			t.Fatalf("two-rec reordered-SET UPDATE id=2 must be refused, got ok=%v id=%d err=%v", ok, okLastIDOf(resp), err)
		}
	})
}
