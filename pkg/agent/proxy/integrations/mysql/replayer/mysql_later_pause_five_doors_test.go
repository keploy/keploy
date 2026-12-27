package replayer_test

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestMySQL_FiveDoors_LaterPauseConcurrentChangedWrite_SkipNotCall proves
// the open-test later-pause Concurrent changed-write guard across the five
// MySQL changed-write doors (match.go, reordered_write_cols.go incl.
// pickMySQLOrderOnlyOwnMock, json_unique_fit.go, own_test_index.go,
// sole_own_write.go):
//   - A later-pause Concurrent data-returning write (LastInsertID > 0) is
//     SKIPPED for changed writes (beat, noted, num, list, reordered JSON/cols)
//     in both COM_QUERY and COM_STMT_EXECUTE.
//   - Skipping removes ONLY the candidate, NEVER the call: when a valid
//     own-test recording is also present, the call answers from it.
//   - Equal in-flight writes, receipt-only writes (LastInsertID == 0), and
//     changed reads (SELECT) stay 100% allowed.
func TestMySQL_FiveDoors_LaterPauseConcurrentChangedWrite_SkipNotCall(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	t1Start := recBase.Add(10 * time.Second)
	t1End := recBase.Add(20 * time.Second)
	t2Start := recBase.Add(40 * time.Second)
	t2End := recBase.Add(50 * time.Second)
	laterPauseTS := recBase.Add(30 * time.Second) // pause 1, strictly after test-1 end
	inT1TS := recBase.Add(15 * time.Second)

	setupOpenTestWithLaterConcurrent := func(t *testing.T, exact bool, own, concurrent []*models.Mock) *proxy.MockManager {
		t.Helper()
		all := append(append([]*models.Mock(nil), own...), concurrent...)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(exact)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: t1Start, End: t1End},
			{TestCase: "test-2", Start: t2Start, End: t2End},
		})
		mm.SetMocksWithWindow(all, nil, t1Start, t1End)
		mm.ServeExactBackground(models.RecordedWithS12Routing, nil, nil)
		mm.ServeExactTestConcurrent("test-1", own, concurrent)
		return mm
	}

	makeLaterCand := func(name, sql string, lastID uint64, noise []string) *models.Mock {
		m := mkPauseQueryMock(name, sql, lastID, 1, 0x0002, laterPauseTS, noise)
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.IsFiltered = true
		m.TestModeInfo.Concurrent = true
		m.Spec.Metadata["type"] = "mocks"
		return m
	}

	makeOwnCand := func(name, sql string, lastID uint64, noise []string) *models.Mock {
		m := mkPauseQueryMock(name, sql, lastID, 1, 0x0002, inT1TS, noise)
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.IsFiltered = true
		m.TestModeInfo.Concurrent = false
		m.Spec.Metadata["type"] = "mocks"
		return m
	}

	t.Run("order_only_door_noise_noted_skips_later_concurrent_write", func(t *testing.T) {
		// INSERT ... VALUES with regex noise triggers hasSQLValuesKeyword ->
		// pickMySQLOrderOnlyOwnMock (reordered_write_cols.go:7156), which MUST
		// skip a later-pause Concurrent data-returning write on a changed value.
		noise := []string{"^nz-[a-z]+$"}
		for _, exact := range []bool{false, true} {
			laterCand := makeLaterCand("later-noted-1", "INSERT INTO v_more_noted (worker, trace) VALUES ('mailer', 'nz-aaaaaaa')", 501, noise)
			mm := setupOpenTestWithLaterConcurrent(t, exact, nil, []*models.Mock{laterCand})

			req, dc := mkPauseQueryLive("INSERT INTO v_more_noted (worker, trace) VALUES ('mailer', 'nz-zzzzzzz')")
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil {
				t.Fatalf("exact=%v unexpected err: %v", exact, err)
			}
			if ok && resp != nil {
				t.Fatalf("exact=%v later-pause Concurrent noted write must be skipped, got ok=true lastID=%d", exact, okLastIDOf(resp))
			}
		}
	})

	t.Run("skip_candidate_not_call_picks_valid_own_mock_behind_later_concurrent", func(t *testing.T) {
		noise := []string{"^nz-[a-z]+$"}
		for _, exact := range []bool{false, true} {
			laterCand := makeLaterCand("later-noted-2", "INSERT INTO v_more_noted (worker, trace) VALUES ('mailer', 'nz-aaaaaaa')", 501, noise)
			ownCand := makeOwnCand("own-noted-2", "INSERT INTO v_more_noted (worker, trace) VALUES ('mailer', 'nz-bbbbbbb')", 101, noise)
			mm := setupOpenTestWithLaterConcurrent(t, exact, []*models.Mock{ownCand}, []*models.Mock{laterCand})

			req, dc := mkPauseQueryLive("INSERT INTO v_more_noted (worker, trace) VALUES ('mailer', 'nz-zzzzzzz')")
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil || !ok || okLastIDOf(resp) != 101 {
				t.Fatalf("exact=%v must skip later-pause Concurrent (501) and serve valid own mock (101), got ok=%v id=%d err=%v miss=%s", exact, ok, okLastIDOf(resp), err, miss)
			}
		}
	})

	t.Run("beat_clock_and_num_and_list_text_skip_later_concurrent", func(t *testing.T) {
		cases := []struct {
			name    string
			recSQL  string
			liveSQL string
		}{
			{
				name:    "beat_clock",
				recSQL:  "INSERT INTO v_more_beat (worker, beat_at) VALUES ('mailer', '2026-12-27 10:00:30')",
				liveSQL: "INSERT INTO v_more_beat (worker, beat_at) VALUES ('mailer', '2026-12-27 10:01:45')",
			},
			{
				name:    "num_changed",
				recSQL:  "INSERT INTO v_more_num (worker, seq) VALUES ('mailer', 1001)",
				liveSQL: "INSERT INTO v_more_num (worker, seq) VALUES ('mailer', 9999)",
			},
			{
				name:    "json_list_changed",
				recSQL:  `INSERT INTO v_more_list (worker, meta) VALUES ('mailer', '{"id":"550e8400-e29b-41d4-a716-446655440000","items":[1,2]}')`,
				liveSQL: `INSERT INTO v_more_list (worker, meta) VALUES ('mailer', '{"items":[2,1],"id":"660e8400-e29b-41d4-a716-446655440001"}')`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				for _, exact := range []bool{false, true} {
					laterCand := makeLaterCand("later-"+tc.name, tc.recSQL, 502, nil)
					mm := setupOpenTestWithLaterConcurrent(t, exact, nil, []*models.Mock{laterCand})
					req, dc := mkPauseQueryLive(tc.liveSQL)
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil {
						t.Fatalf("exact=%v unexpected err: %v", exact, err)
					}
					if ok && resp != nil {
						t.Fatalf("%s (exact=%v): later-pause Concurrent data write must be skipped, got ok=true lastID=%d", tc.name, exact, okLastIDOf(resp))
					}
				}
			})
		}
	})

	t.Run("prepared_changed_write_skips_later_concurrent_and_serves_own", func(t *testing.T) {
		const prepSQL = "INSERT INTO v_more_beat (worker, beat_at) VALUES (?, ?)"
		mkP := func(w, ts string) []mysql.Parameter {
			return []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: w},
				{Type: uint16(mysql.FieldTypeString), Value: ts},
			}
		}
		laterCand := mkPauseExecMock("later-prep-1", prepSQL, mkP("mailer", "2026-12-27T10:00:30Z"), 601, 1, 0x0002, laterPauseTS, nil)
		laterCand.TestModeInfo.Lifetime = models.LifetimePerTest
		laterCand.TestModeInfo.IsFiltered = true
		laterCand.TestModeInfo.Concurrent = true
		laterCand.Spec.Metadata["type"] = "mocks"

		for _, exact := range []bool{false, true} {
			mm := setupOpenTestWithLaterConcurrent(t, exact, nil, []*models.Mock{laterCand})
			req, dc := mkPauseExecLive(prepSQL, mkP("mailer", "2026-12-27T10:02:15Z"))
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil {
				t.Fatalf("exact=%v unexpected err: %v", exact, err)
			}
			if ok && resp != nil {
				t.Fatalf("exact=%v prepared later-pause Concurrent data write must be skipped, got ok=true lastID=%d", exact, okLastIDOf(resp))
			}
		}
	})

	t.Run("equal_write_and_receipt_only_and_changed_read_stay_allowed", func(t *testing.T) {
		// 1. Equal in-flight write MUST still match later-pause Concurrent mock.
		eqSQL := "INSERT INTO v_more_eq (worker, seq) VALUES ('mailer', 42)"
		laterEq := makeLaterCand("later-eq", eqSQL, 701, nil)
		mmEq := setupOpenTestWithLaterConcurrent(t, true, nil, []*models.Mock{laterEq})
		reqEq, dcEq := mkPauseQueryLive(eqSQL)
		respEq, okEq, missEq, errEq := replayer.MatchForTest(ctx, zap.NewNop(), reqEq, mmEq, dcEq)
		if errEq != nil || !okEq || okLastIDOf(respEq) != 701 {
			t.Fatalf("equal in-flight write must stay allowed, got ok=%v id=%d err=%v miss=%s", okEq, okLastIDOf(respEq), errEq, missEq)
		}

		// 2. Receipt-only write (LastInsertID == 0) MUST stay allowed.
		laterReceipt := makeLaterCand("later-ok", "UPDATE v_more_beat SET beat_at = '2026-12-27 10:00:30' WHERE worker = 'mailer'", 0, nil)
		mmRec := setupOpenTestWithLaterConcurrent(t, true, nil, []*models.Mock{laterReceipt})
		reqRec, dcRec := mkPauseQueryLive("UPDATE v_more_beat SET beat_at = '2026-12-27 10:01:45' WHERE worker = 'mailer'")
		respRec, okRec, missRec, errRec := replayer.MatchForTest(ctx, zap.NewNop(), reqRec, mmRec, dcRec)
		if errRec != nil || !okRec || respRec == nil {
			t.Fatalf("receipt-only later-pause Concurrent write (LastInsertID=0) must stay allowed, got ok=%v err=%v miss=%s", okRec, errRec, missRec)
		}

		// 3. Changed READ (SELECT) MUST stay allowed.
		laterRead := makeLaterCand("later-read", "SELECT id FROM v_more_beat WHERE beat_at > '2026-12-27 10:00:30'", 0, nil)
		laterRead.Spec.MySQLResponses[0].Header.Type = "TextResultSet"
		laterRead.Spec.MySQLResponses[0].Message = &mysql.TextResultSet{
			Columns: []*mysql.ColumnDefinition41{{Name: "id"}},
		}
		mmRd := setupOpenTestWithLaterConcurrent(t, true, nil, []*models.Mock{laterRead})
		reqRd, dcRd := mkPauseQueryLive("SELECT id FROM v_more_beat WHERE beat_at > '2026-12-27 10:01:45'")
		respRd, okRd, missRd, errRd := replayer.MatchForTest(ctx, zap.NewNop(), reqRd, mmRd, dcRd)
		if errRd != nil || !okRd || respRd == nil {
			t.Fatalf("changed READ against later-pause Concurrent mock must stay allowed, got ok=%v err=%v miss=%s", okRd, errRd, missRd)
		}
	})

	t.Run("order_only_insert_returning_background_allowed_in_open_test", func(t *testing.T) {
		// A zero-drift order-only JSON INSERT ... RETURNING background
		// recording (same/earlier window, NOT a later-pause Concurrent mock)
		// must NOT be routed into mysqlOutsideChangedAllowed when
		// diffLeaves == 0.
		bgReturning := mkPauseQueryMock(
			"bg-order-returning",
			`INSERT INTO v_more_json (meta) VALUES ('{"a":1,"b":2}') RETURNING id`,
			0, 1, 0x0002, recBase.Add(5*time.Second), nil,
		)
		bgReturning.Spec.MySQLResponses[0].Header.Type = "TextResultSet"
		bgReturning.Spec.MySQLResponses[0].Message = &mysql.TextResultSet{
			Columns: []*mysql.ColumnDefinition41{{Name: "id"}},
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: t1Start, End: t1End},
			{TestCase: "test-2", Start: t2Start, End: t2End},
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{bgReturning}, models.BaseTime, t2End)
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{bgReturning.Name}, nil)
		mm.ServeExactTest("test-1", nil)

		req, dc := mkPauseQueryLive(`INSERT INTO v_more_json (meta) VALUES ('{"b":2,"a":1}') RETURNING id`)
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("order-only INSERT ... RETURNING background mock (diffLeaves=0) must stay allowed, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})
}
