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

	t.Run("order_only_row_returning_write_background_allowed_in_open_test", func(t *testing.T) {
		// A zero-drift order-only JSON row-returning write (TextResultSet
		// response, e.g. MariaDB INSERT ... RETURNING) from outside-every-test
		// background (NOT a later-pause Concurrent mock) must NOT be routed
		// into mysqlOutsideChangedAllowed when diffLeaves == 0. Two background
		// recordings satisfy outsideTotal >= 2 so evalTier(false) is reached.
		bgTS1 := recBase.Add(2 * time.Second)
		bgTS2 := recBase.Add(3 * time.Second)
		mkBgReturning := func(name string, ts time.Time) *models.Mock {
			m := mkPauseQueryMock(
				name,
				`INSERT INTO v_more_json (meta) VALUES ('{"a":1,"b":2}')`,
				0, 1, 0x0002, ts, nil,
			)
			m.Spec.MySQLResponses[0].Header.Type = "TextResultSet"
			m.Spec.MySQLResponses[0].Message = &mysql.TextResultSet{
				Columns: []*mysql.ColumnDefinition41{{Name: "id"}},
			}
			return m
		}
		bg1 := mkBgReturning("bg-order-returning-1", bgTS1)
		bg2 := mkBgReturning("bg-order-returning-2", bgTS2)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: t1Start, End: t1End},
			{TestCase: "test-2", Start: t2Start, End: t2End},
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{bg1, bg2}, t1Start, t1End)
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{bg1.Name, bg2.Name}, nil)
		mm.ServeExactTest("test-1", nil)

		req, dc := mkPauseQueryLive(`INSERT INTO v_more_json (meta) VALUES ('{"b":2,"a":1}')`)
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("order-only row-returning write background mock (diffLeaves=0) must stay allowed, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	t.Run("noted_open_test_skips_later_concurrent_without_falling_back_to_earlier_pause", func(t *testing.T) {
		const sql = "INSERT INTO v_more_noted (worker, trace) VALUES (?, ?)"
		p1TS := t1End.Add(5 * time.Second)
		p2TS := t2End.Add(5 * time.Second)
		t3Start := recBase.Add(50 * time.Second)
		t3End := recBase.Add(60 * time.Second)
		p3TS := t3End.Add(5 * time.Second)
		t4Start := recBase.Add(70 * time.Second)
		t4End := recBase.Add(80 * time.Second)
		laterStraddleReq := t4Start.Add(-5 * time.Millisecond)
		laterStraddleRes := t4Start.Add(5 * time.Millisecond)

		wins := []models.TestWindow{
			{TestCase: "test-1", Start: t1Start, End: t1End},
			{TestCase: "test-2", Start: t2Start, End: t2End},
			{TestCase: "test-3", Start: t3Start, End: t3End},
			{TestCase: "test-4", Start: t4Start, End: t4End},
		}

		for _, isText := range []bool{false, true} {
			proto := "prepared"
			if isText {
				proto = "text"
			}
			t.Run(proto, func(t *testing.T) {
				var p1, p2, p3Later *models.Mock
				if isText {
					p1 = mkPauseQueryMock("noted-p1", "INSERT INTO v_more_noted (worker, trace) VALUES ('mailer', 'nz-aaaaaaaaaaaa')", 101, 1, 0x0002, p1TS, nil)
					p2 = mkPauseQueryMock("noted-p2", "INSERT INTO v_more_noted (worker, trace) VALUES ('mailer', 'nz-bbbbbbbbbbbb')", 202, 1, 0x0002, p2TS, nil)
					p3Later = mkPauseQueryMock("noted-p3-later", "INSERT INTO v_more_noted (worker, trace) VALUES ('mailer', 'nz-cccccccccccc')", 303, 1, 0x0002, p3TS, nil)
					for _, m := range []*models.Mock{p1, p2, p3Later} {
						m.Spec.Metadata["type"] = "mocks"
						m.Noise = []string{"^nz-[a-z]+$"}
					}
				} else {
					p1 = mkPauseExecMock("noted-p1", sql, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
						{Type: uint16(mysql.FieldTypeString), Value: "nz-aaaaaaaaaaaa"},
					}, 101, 1, 0x0002, p1TS, nil)
					p2 = mkPauseExecMock("noted-p2", sql, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
						{Type: uint16(mysql.FieldTypeString), Value: "nz-bbbbbbbbbbbb"},
					}, 202, 1, 0x0002, p2TS, nil)
					p3Later = mkPauseExecMock("noted-p3-later", sql, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
						{Type: uint16(mysql.FieldTypeString), Value: "nz-cccccccccccc"},
					}, 303, 1, 0x0002, p3TS, nil)
					for _, m := range []*models.Mock{p1, p2, p3Later} {
						m.Spec.Metadata["type"] = "mocks"
						m.Noise = []string{"^nz-[a-z]+$"}
					}
				}
				p3Later.Spec.ReqTimestampMock = laterStraddleReq
				p3Later.Spec.ResTimestampMock = laterStraddleRes
				p3Later.TestModeInfo.Concurrent = true

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SeedRecordedWindows(wins)
				mm.SetMocksWithWindow(nil, []*models.Mock{p1, p2, p3Later}, models.BaseTime, t4End)
				mm.ServeExactBackground(models.RecordedWithS12Routing, []string{p1.Name, p2.Name}, nil)

				callNoted := func(trace string) (*mysql.Response, bool, string, error) {
					if isText {
						req, dc := mkPauseQueryLive("INSERT INTO v_more_noted (worker, trace) VALUES ('mailer', '" + trace + "')")
						return replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					}
					req, dc := mkPauseExecLive(sql, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
						{Type: uint16(mysql.FieldTypeString), Value: trace},
					})
					return replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				}

				// Consume Pause 1's noted mock inside Test 2 (marks p1 used in outsideChangedUsed).
				mm.ServeExactTest("test-2", nil)
				resp1, ok1, miss1, err1 := callNoted("nz-livep1aaaaaa")
				if err1 != nil || !ok1 || okLastIDOf(resp1) != 101 {
					t.Fatalf("pause 1 noted (%s): want 101, got ok=%v id=%d err=%v miss=%s", proto, ok1, okLastIDOf(resp1), err1, miss1)
				}

				// Open Test 3 with Pause 3's straddling noted mock staged as later-pause Concurrent.
				// Pause 2's live call must skip p3Later AND must NOT fall back to used p1 (101);
				// it must serve Pause 2's own unused p2 (202), and the extra call must be refused.
				mm.ServeExactTestConcurrent("test-3", nil, []*models.Mock{p3Later})
				resp2, ok2, miss2, err2 := callNoted("nz-livep2bbbbbb")
				if err2 != nil || !ok2 || okLastIDOf(resp2) != 202 {
					t.Fatalf("pause 2 noted (%s): must serve 202 (not 101 earlier / 303 later), got ok=%v id=%d err=%v miss=%s", proto, ok2, okLastIDOf(resp2), err2, miss2)
				}
				respExtra, okExtra, _, errExtra := callNoted("nz-livep2extraa")
				if errExtra != nil || (okExtra && respExtra != nil) {
					t.Fatalf("pause 2 extra noted (%s): must refuse (never repeat used 101), got ok=%v id=%d err=%v", proto, okExtra, okLastIDOf(respExtra), errExtra)
				}
			})
		}
	})

	t.Run("single_masked_outside_recording_with_other_worker_concurrent", func(t *testing.T) {
		// One masked outside recording for worker-alpha in the gap before test-2,
		// plus an unused Concurrent recording for worker-beta in test-2's view.
		// Deferred outside-pause check returns FallbackReleased for a single
		// recording; the masked fallback must still serve worker-alpha's row
		// (reads stay reusable; writes serve once when unused and refuse repeat).
		p1TS := t1End.Add(5 * time.Second)
		t3Start := recBase.Add(50 * time.Second)
		t3End := recBase.Add(60 * time.Second)
		laterStraddleReq := t3Start.Add(-5 * time.Millisecond)
		laterStraddleRes := t3Start.Add(5 * time.Millisecond)
		samePauseStraddleReq := t2Start.Add(-5 * time.Millisecond)
		samePauseStraddleRes := t2Start.Add(5 * time.Millisecond)
		wins := []models.TestWindow{
			{TestCase: "test-1", Start: t1Start, End: t1End},
			{TestCase: "test-2", Start: t2Start, End: t2End},
			{TestCase: "test-3", Start: t3Start, End: t3End},
		}

		for _, isWrite := range []bool{false, true} {
			for _, isText := range []bool{false, true} {
				kind := "read"
				if isWrite {
					kind = "write"
				}
				proto := "prepared"
				if isText {
					proto = "text"
				}
				t.Run(kind+"/"+proto, func(t *testing.T) {
					const readPrepSQL = "SELECT id, scope FROM worker_sessions WHERE worker = ? AND token = ?"
					const writePrepSQL = "INSERT INTO worker_sessions (worker, token) VALUES (?, ?)"
					mkRowResp := func(m *models.Mock, payload string) {
						m.Spec.MySQLResponses[0].Header.Type = "TextResultSet"
						m.Spec.MySQLResponses[0].Message = &mysql.TextResultSet{
							Columns: []*mysql.ColumnDefinition41{{Name: "scope"}},
							Rows:    []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Name: "scope", Value: payload}}}},
						}
						m.Spec.MySQLResponses[0].Payload = payload
					}

					var outA, concB *models.Mock
					if !isWrite {
						if isText {
							outA = mkPauseQueryMock("single-read-a", "SELECT id, scope FROM worker_sessions WHERE worker = 'worker-alpha' AND token = 'nz-aaaaaaaaaaaa'", 0, 0, 0x0002, p1TS, nil)
							concB = mkPauseQueryMock("single-read-b", "SELECT id, scope FROM worker_sessions WHERE worker = 'worker-beta' AND token = 'nz-bbbbbbbbbbbb'", 0, 0, 0x0002, laterStraddleReq, nil)
						} else {
							outA = mkPauseExecMock("single-read-a", readPrepSQL, []mysql.Parameter{
								{Type: uint16(mysql.FieldTypeString), Value: "worker-alpha"},
								{Type: uint16(mysql.FieldTypeString), Value: "nz-aaaaaaaaaaaa"},
							}, 0, 0, 0x0002, p1TS, nil)
							concB = mkPauseExecMock("single-read-b", readPrepSQL, []mysql.Parameter{
								{Type: uint16(mysql.FieldTypeString), Value: "worker-beta"},
								{Type: uint16(mysql.FieldTypeString), Value: "nz-bbbbbbbbbbbb"},
							}, 0, 0, 0x0002, laterStraddleReq, nil)
						}
						mkRowResp(outA, "alpha-row")
						mkRowResp(concB, "beta-row")
						concB.Spec.ReqTimestampMock = laterStraddleReq
						concB.Spec.ResTimestampMock = laterStraddleRes
					} else {
						if isText {
							outA = mkPauseQueryMock("single-write-a", "INSERT INTO worker_sessions (worker, token) VALUES ('worker-alpha', 'nz-aaaaaaaaaaaa')", 101, 1, 0x0002, p1TS, nil)
							concB = mkPauseQueryMock("single-write-b", "INSERT INTO worker_sessions (worker, token) VALUES ('worker-beta', 'nz-bbbbbbbbbbbb')", 202, 1, 0x0002, samePauseStraddleReq, nil)
						} else {
							outA = mkPauseExecMock("single-write-a", writePrepSQL, []mysql.Parameter{
								{Type: uint16(mysql.FieldTypeString), Value: "worker-alpha"},
								{Type: uint16(mysql.FieldTypeString), Value: "nz-aaaaaaaaaaaa"},
							}, 101, 1, 0x0002, p1TS, nil)
							concB = mkPauseExecMock("single-write-b", writePrepSQL, []mysql.Parameter{
								{Type: uint16(mysql.FieldTypeString), Value: "worker-beta"},
								{Type: uint16(mysql.FieldTypeString), Value: "nz-bbbbbbbbbbbb"},
							}, 202, 1, 0x0002, samePauseStraddleReq, nil)
						}
						concB.Spec.ReqTimestampMock = samePauseStraddleReq
						concB.Spec.ResTimestampMock = samePauseStraddleRes
					}
					for _, m := range []*models.Mock{outA, concB} {
						m.Spec.Metadata["type"] = "mocks"
						m.Noise = []string{"^nz-[a-z]+$"}
					}
					concB.TestModeInfo.Concurrent = true

					mm := proxy.NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SeedRecordedWindows(wins)
					mm.SetMocksWithWindow(nil, []*models.Mock{outA, concB}, models.BaseTime, t3End)
					mm.ServeExactBackground(models.RecordedWithS12Routing, []string{outA.Name}, nil)
					mm.ServeExactTestConcurrent("test-2", nil, []*models.Mock{concB})

					call := func(tok string) (*mysql.Response, bool, string, error) {
						if !isWrite {
							if isText {
								req, dc := mkPauseQueryLive("SELECT id, scope FROM worker_sessions WHERE worker = 'worker-alpha' AND token = '" + tok + "'")
								return replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
							}
							req, dc := mkPauseExecLive(readPrepSQL, []mysql.Parameter{
								{Type: uint16(mysql.FieldTypeString), Value: "worker-alpha"},
								{Type: uint16(mysql.FieldTypeString), Value: tok},
							})
							return replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
						}
						if isText {
							req, dc := mkPauseQueryLive("INSERT INTO worker_sessions (worker, token) VALUES ('worker-alpha', '" + tok + "')")
							return replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
						}
						req, dc := mkPauseExecLive(writePrepSQL, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: "worker-alpha"},
							{Type: uint16(mysql.FieldTypeString), Value: tok},
						})
						return replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					}

					resp1, ok1, miss1, err1 := call("nz-liveaaaaaaaa")
					if err1 != nil || !ok1 || resp1 == nil {
						t.Fatalf("%s/%s call 1: want worker-alpha match, got ok=%v err=%v miss=%s", kind, proto, ok1, err1, miss1)
					}
					if !isWrite {
						if resp1.Payload != "alpha-row" {
							t.Fatalf("%s/%s call 1: want alpha-row, got %q", kind, proto, resp1.Payload)
						}
						resp2, ok2, miss2, err2 := call("nz-livebbbbbbbb")
						if err2 != nil || !ok2 || resp2 == nil || resp2.Payload != "alpha-row" {
							t.Fatalf("%s/%s call 2 (read reuse): want alpha-row, got ok=%v payload=%v err=%v miss=%s", kind, proto, ok2, resp2, err2, miss2)
						}
					} else {
						if okLastIDOf(resp1) != 101 {
							t.Fatalf("%s/%s call 1: want id=101, got id=%d", kind, proto, okLastIDOf(resp1))
						}
						resp2, ok2, _, err2 := call("nz-liveextraaaa")
						if err2 != nil || (ok2 && resp2 != nil) {
							t.Fatalf("%s/%s call 2 (used single write): must refuse, got ok=%v id=%d err=%v", kind, proto, ok2, okLastIDOf(resp2), err2)
						}
					}
				})
			}
		}
	})

	t.Run("single_masked_outside_unclear_worker_pool_uuid_aab", func(t *testing.T) {
		// Worker pool labels (worker-1 vs worker-2) are judged Unclear by
		// dynamicval and random UUID tokens are judged AppMinted, so own
		// look-alike pickers would steal worker-1's call into worker-2's
		// Concurrent recording unless the equal-at-unmasked-places deferred
		// masked outside fallback runs BEFORE own look-alike pickers.
		// Verify A, A, B across read/write x prepared/text:
		//   reads:  A, A, B -> (worker-1, worker-1, worker-2)
		//   writes: A, A, B -> (101, refused, 202)
		const uuidPat = `^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`
		const recUUIDA = "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		const recUUIDB = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
		const liveUUID1 = "6ba7b810-9dad-41d1-80b4-00c04fd430c8"
		const liveUUID2 = "e3b0c442-98fc-4c14-9afb-f4c8996fb924"
		const liveUUID3 = "3d6f0a8e-7c21-4f59-9a43-1e8b2c7d4f6a"

		p1TS := t1End.Add(5 * time.Second)
		t3Start := recBase.Add(50 * time.Second)
		t3End := recBase.Add(60 * time.Second)
		laterStraddleReq := t3Start.Add(-5 * time.Millisecond)
		laterStraddleRes := t3Start.Add(5 * time.Millisecond)
		samePauseStraddleReq := t2Start.Add(-5 * time.Millisecond)
		samePauseStraddleRes := t2Start.Add(5 * time.Millisecond)
		wins := []models.TestWindow{
			{TestCase: "test-1", Start: t1Start, End: t1End},
			{TestCase: "test-2", Start: t2Start, End: t2End},
			{TestCase: "test-3", Start: t3Start, End: t3End},
		}

		for _, masked := range []bool{false, true} {
			mode := "plain"
			if masked {
				mode = "masked"
			}
			for _, isWrite := range []bool{false, true} {
				for _, isText := range []bool{false, true} {
					kind := "read"
					if isWrite {
						kind = "write"
					}
					proto := "prepared"
					if isText {
						proto = "text"
					}
					t.Run(mode+"/"+kind+"/"+proto, func(t *testing.T) {
						const readPrepSQL = "SELECT id, scope FROM worker_sessions WHERE worker = ? AND token = ?"
						const writePrepSQL = "INSERT INTO worker_sessions (worker, token) VALUES (?, ?)"
						mkRowResp := func(m *models.Mock, payload string) {
							m.Spec.MySQLResponses[0].Header.Type = "TextResultSet"
							m.Spec.MySQLResponses[0].Message = &mysql.TextResultSet{
								Columns: []*mysql.ColumnDefinition41{{Name: "scope"}},
								Rows:    []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Name: "scope", Value: payload}}}},
							}
							m.Spec.MySQLResponses[0].Payload = payload
						}

						var outA, concB *models.Mock
						if !isWrite {
							if isText {
								outA = mkPauseQueryMock("pool-read-w1", "SELECT id, scope FROM worker_sessions WHERE worker = 'worker-1' AND token = '"+recUUIDA+"'", 0, 0, 0x0002, p1TS, nil)
								concB = mkPauseQueryMock("pool-read-w2", "SELECT id, scope FROM worker_sessions WHERE worker = 'worker-2' AND token = '"+recUUIDB+"'", 0, 0, 0x0002, laterStraddleReq, nil)
							} else {
								outA = mkPauseExecMock("pool-read-w1", readPrepSQL, []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: "worker-1"},
									{Type: uint16(mysql.FieldTypeString), Value: recUUIDA},
								}, 0, 0, 0x0002, p1TS, nil)
								concB = mkPauseExecMock("pool-read-w2", readPrepSQL, []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: "worker-2"},
									{Type: uint16(mysql.FieldTypeString), Value: recUUIDB},
								}, 0, 0, 0x0002, laterStraddleReq, nil)
							}
							mkRowResp(outA, "w1-row")
							mkRowResp(concB, "w2-row")
							concB.Spec.ReqTimestampMock = laterStraddleReq
							concB.Spec.ResTimestampMock = laterStraddleRes
						} else {
							if isText {
								outA = mkPauseQueryMock("pool-write-w1", "INSERT INTO worker_sessions (worker, token) VALUES ('worker-1', '"+recUUIDA+"')", 101, 1, 0x0002, p1TS, nil)
								concB = mkPauseQueryMock("pool-write-w2", "INSERT INTO worker_sessions (worker, token) VALUES ('worker-2', '"+recUUIDB+"')", 202, 1, 0x0002, samePauseStraddleReq, nil)
							} else {
								outA = mkPauseExecMock("pool-write-w1", writePrepSQL, []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: "worker-1"},
									{Type: uint16(mysql.FieldTypeString), Value: recUUIDA},
								}, 101, 1, 0x0002, p1TS, nil)
								concB = mkPauseExecMock("pool-write-w2", writePrepSQL, []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: "worker-2"},
									{Type: uint16(mysql.FieldTypeString), Value: recUUIDB},
								}, 202, 1, 0x0002, samePauseStraddleReq, nil)
							}
							concB.Spec.ReqTimestampMock = samePauseStraddleReq
							concB.Spec.ResTimestampMock = samePauseStraddleRes
						}
						for _, m := range []*models.Mock{outA, concB} {
							m.Spec.Metadata["type"] = "mocks"
							if masked {
								m.Noise = []string{uuidPat}
							}
						}
						concB.TestModeInfo.Concurrent = true

						mm := proxy.NewMockManager(nil, nil, zap.NewNop())
						t.Cleanup(mm.Close)
						mm.SetExactMatching(true)
						mm.SeedRecordedWindows(wins)
						mm.SetMocksWithWindow(nil, []*models.Mock{outA, concB}, models.BaseTime, t3End)
						mm.ServeExactBackground(models.RecordedWithS12Routing, []string{outA.Name}, nil)
						mm.ServeExactTestConcurrent("test-2", nil, []*models.Mock{concB})

						call := func(worker, tok string) (*mysql.Response, bool, string, error) {
							if !isWrite {
								if isText {
									req, dc := mkPauseQueryLive("SELECT id, scope FROM worker_sessions WHERE worker = '" + worker + "' AND token = '" + tok + "'")
									return replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
								}
								req, dc := mkPauseExecLive(readPrepSQL, []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: worker},
									{Type: uint16(mysql.FieldTypeString), Value: tok},
								})
								return replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
							}
							if isText {
								req, dc := mkPauseQueryLive("INSERT INTO worker_sessions (worker, token) VALUES ('" + worker + "', '" + tok + "')")
								return replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
							}
							req, dc := mkPauseExecLive(writePrepSQL, []mysql.Parameter{
								{Type: uint16(mysql.FieldTypeString), Value: worker},
								{Type: uint16(mysql.FieldTypeString), Value: tok},
							})
							return replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
						}

						tokA1, tokA2, tokB := recUUIDA, recUUIDA, recUUIDB
						if masked {
							tokA1, tokA2, tokB = liveUUID1, liveUUID2, liveUUID3
						}

						// Call 1 (A): worker-1 MUST get worker-1's row (never worker-2).
						r1, ok1, miss1, err1 := call("worker-1", tokA1)
						if err1 != nil || !ok1 || r1 == nil {
							t.Fatalf("%s/%s/%s call 1 (A): want worker-1 match, got ok=%v err=%v miss=%s", mode, kind, proto, ok1, err1, miss1)
						}
						if !isWrite {
							if r1.Payload != "w1-row" {
								t.Fatalf("%s/%s/%s call 1 (A): want w1-row, got %q", mode, kind, proto, r1.Payload)
							}
							// Call 2 (A): read repeats worker-1.
							r2, ok2, miss2, err2 := call("worker-1", tokA2)
							if err2 != nil || !ok2 || r2 == nil || r2.Payload != "w1-row" {
								t.Fatalf("%s/%s/%s call 2 (A): want w1-row, got ok=%v resp=%v err=%v miss=%s", mode, kind, proto, ok2, r2, err2, miss2)
							}
							// Call 3 (B): worker-2 gets worker-2's row.
							r3, ok3, miss3, err3 := call("worker-2", tokB)
							if err3 != nil || !ok3 || r3 == nil || r3.Payload != "w2-row" {
								t.Fatalf("%s/%s/%s call 3 (B): want w2-row, got ok=%v resp=%v err=%v miss=%s", mode, kind, proto, ok3, r3, err3, miss3)
							}
						} else {
							if okLastIDOf(r1) != 101 {
								t.Fatalf("%s/%s/%s call 1 (A): want id=101, got id=%d", mode, kind, proto, okLastIDOf(r1))
							}
							// Call 2 (A): second write for worker-1 MUST refuse (never steal worker-2).
							r2, ok2, _, err2 := call("worker-1", tokA2)
							if err2 != nil || (ok2 && r2 != nil) {
								t.Fatalf("%s/%s/%s call 2 (A repeat): must refuse, got ok=%v id=%d err=%v", mode, kind, proto, ok2, okLastIDOf(r2), err2)
							}
							// Call 3 (B): worker-2 MUST still get id=202.
							r3, ok3, miss3, err3 := call("worker-2", tokB)
							if err3 != nil || !ok3 || r3 == nil || okLastIDOf(r3) != 202 {
								t.Fatalf("%s/%s/%s call 3 (B): want id=202, got ok=%v id=%d err=%v miss=%s", mode, kind, proto, ok3, okLastIDOf(r3), err3, miss3)
							}
						}
					})
				}
			}
		}
	})
}
