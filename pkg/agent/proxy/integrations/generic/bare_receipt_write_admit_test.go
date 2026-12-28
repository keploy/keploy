package generic_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func setupGenericBareReceiptEnv(
	t *testing.T,
	baseTS, liveNow time.Time,
	pool []*models.Mock,
	openTest bool,
) *proxy.MockManager {
	t.Helper()
	logger := zap.NewNop()
	t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), baseTS.Add(15*time.Second), models.LifetimePerTest)
	t2Own := mkFinalReviewBinMock("t2-own", []byte("GET /t2"), []byte("t2"), baseTS.Add(35*time.Second), models.LifetimePerTest)
	poolNames := make([]string, len(pool))
	for i, m := range pool {
		poolNames[i] = m.Name
	}

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	seedGenericPauseSchedule(mm, baseTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
	allMocks := make([]*models.Mock, 0, len(pool)+2)
	allMocks = append(allMocks, t1Own, t2Own)
	allMocks = append(allMocks, pool...)
	seedRecordedAllForTest(mm, allMocks)
	mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, pool, models.BaseTime, baseTS.Add(time.Hour))
	mm.ServeExactTest("test-1", []*models.Mock{t1Own})
	if openTest {
		mm.ServeExactTest("test-2", []*models.Mock{t2Own})
	} else {
		mm.ServeExactPool("after-test-1", poolNames)
	}
	return mm
}

func TestGenericBareReceiptWriteAdmit_EightKindsControlsAndSQLServerUnchanged(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	recDay := "2026-12-27"
	nextDay := "2026-12-28"

	days := []struct {
		name    string
		liveNow time.Time
		liveDay string
		noDate  bool
	}{
		{name: "same_day", liveNow: recTS.Add(time.Minute), liveDay: recDay},
		{name: "next_day", liveNow: recTS.Add(24 * time.Hour), liveDay: nextDay},
		{name: "same_day_nodate", liveNow: recTS.Add(time.Minute), liveDay: "", noDate: true},
	}

	states := []struct {
		name     string
		openTest bool
	}{
		{name: "between_tests", openTest: false},
		{name: "open_test", openTest: true},
	}

	refusedKinds := []struct {
		name    string
		recVal  string
		liveVal string
	}{
		{name: "order_n", recVal: "order-1500001", liveVal: "order-8900100"},
		{name: "hex_12", recVal: "a1b2c3d4e5f6", liveVal: "f6e5d4c3b2a1"},
		{name: "private_ip", recVal: "10.0.1.15", liveVal: "10.0.2.89"},
		{name: "sess_uuid", recVal: "sess:9f3c7e1a-4b2d-48e5-9c10-7a6b5d4e3f21", liveVal: "sess:e4a1b8c2-7d3f-49a6-8b5e-1c2d3e4f5a60"},
		{name: "weekday_name", recVal: "monday", liveVal: "tuesday"},
		{name: "weekday_num", recVal: "dow=3", liveVal: "dow=4"},
		{name: "batch_num", recVal: "202612270001", liveVal: "202612280002"},
		{name: "birth_date_diff", recVal: "1990-05-15", liveVal: "1991-06-20"},
		{name: "birth_date_shift", recVal: "1990-05-15", liveVal: "1990-05-16"},
		{name: "plain_number", recVal: "1500001", liveVal: "8900100"},
	}

	for _, kind := range refusedKinds {
		for _, day := range days {
			for _, st := range states {
				tcName := fmt.Sprintf("refused/%s/%s/%s", kind.name, day.name, st.name)
				t.Run(tcName, func(t *testing.T) {
					recLine := fmt.Sprintf("WRITE log %s %s\n", kind.recVal, recDay)
					liveLine := fmt.Sprintf("WRITE log %s %s\n", kind.liveVal, day.liveDay)
					if day.noDate {
						recLine = fmt.Sprintf("WRITE log %s\n", kind.recVal)
						liveLine = fmt.Sprintf("WRITE log %s\n", kind.liveVal)
					}
					pool := []*models.Mock{
						mkGenericPauseTextMock("p0-1", recLine, "OK\n", recTS.Add(2*time.Second), nil),
						mkGenericPauseTextMock("p1-1", recLine, "OK\n", recTS.Add(22*time.Second), nil),
					}
					mm := setupGenericBareReceiptEnv(t, recTS, day.liveNow, pool, st.openTest)
					ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(liveLine)}, mm)
					if err == nil && ok {
						t.Fatalf("%s MUST be refused, got confirmed %q", tcName, decodeGenericRespData(t, resp))
					}
				})
			}
		}
	}

	// Positive controls: bare UUID and ShedLock distributed lock renewal MUST
	// confirm in both states across same-day and next-day runs.
	for _, day := range days {
		for _, st := range states {
			t.Run(fmt.Sprintf("admitted/bare_uuid/%s/%s", day.name, st.name), func(t *testing.T) {
				recLine := fmt.Sprintf("WRITE log 9f3c7e1a-4b2d-48e5-9c10-7a6b5d4e3f21 %s\n", recDay)
				liveLine := fmt.Sprintf("WRITE log e4a1b8c2-7d3f-49a6-8b5e-1c2d3e4f5a60 %s\n", day.liveDay)
				if day.noDate {
					recLine = "WRITE log 9f3c7e1a-4b2d-48e5-9c10-7a6b5d4e3f21\n"
					liveLine = "WRITE log e4a1b8c2-7d3f-49a6-8b5e-1c2d3e4f5a60\n"
				}
				pool := []*models.Mock{
					mkGenericPauseTextMock("p0-uuid", recLine, "OK\n", recTS.Add(2*time.Second), nil),
					mkGenericPauseTextMock("p1-uuid", recLine, "OK\n", recTS.Add(22*time.Second), nil),
				}
				mm := setupGenericBareReceiptEnv(t, recTS, day.liveNow, pool, st.openTest)
				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(liveLine)}, mm)
				if err != nil || !ok || decodeGenericRespData(t, resp) != "OK\n" {
					t.Fatalf("bare UUID control MUST confirm OK, got ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
				}
			})

			for _, ownerCase := range []struct {
				name      string
				recOwner  string
				liveOwner string
			}{
				{name: "worker_hex", recOwner: "worker-a1b2c3d4e5f6", liveOwner: "worker-f6e5d4c3b2a1"},
				{name: "worker_num", recOwner: "worker-1", liveOwner: "worker-2"},
			} {
				if day.noDate {
					continue
				}
				t.Run(fmt.Sprintf("admitted/shedlock_%s/%s/%s", ownerCase.name, day.name, st.name), func(t *testing.T) {
					recTSVal := recTS.Add(5 * time.Minute).Format(time.RFC3339)
					liveTSVal := day.liveNow.Add(5 * time.Minute).Format(time.RFC3339)
					recJSON := fmt.Sprintf(
						"POST {\"op\":\"write\",\"table\":\"shedlock\",\"name\":\"cleanup\",\"locked_by\":%q,\"lock_until\":%q}\n",
						ownerCase.recOwner, recTSVal,
					)
					liveJSON := fmt.Sprintf(
						"POST {\"op\":\"write\",\"table\":\"shedlock\",\"name\":\"cleanup\",\"locked_by\":%q,\"lock_until\":%q}\n",
						ownerCase.liveOwner, liveTSVal,
					)
					pool := []*models.Mock{
						mkGenericPauseTextMock("p0-lock", recJSON, "OK\n", recTS.Add(2*time.Second), nil),
						mkGenericPauseTextMock("p1-lock", recJSON, "OK\n", recTS.Add(22*time.Second), nil),
					}
					mm := setupGenericBareReceiptEnv(t, recTS, day.liveNow, pool, st.openTest)
					ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(liveJSON)}, mm)
					if err != nil || !ok || decodeGenericRespData(t, resp) != "OK\n" {
						t.Fatalf("ShedLock renewal MUST confirm OK, got ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
					}
				})
			}
		}
	}

	// SQL Server (TDS) bare receipts MUST stay unchanged (confirmed in both states).
	mkTDSSQLBatch := func(sqlText string) []byte {
		utf16 := make([]byte, 0, len(sqlText)*2)
		for _, r := range sqlText {
			utf16 = append(utf16, byte(r), byte(r>>8))
		}
		return mkCand2TDSMultiPacket(0x01, utf16, 4096)
	}
	tdsDone := []byte{
		0x04, 0x01, 0x00, 0x15, 0x00, 0x34, 0x01, 0x00,
		0xfd, 0x10, 0x00, 0xc3, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	}
	for _, tdsCase := range []struct {
		name    string
		recSQL  string
		liveSQL string
	}{
		{
			name:    "order_n",
			recSQL:  "INSERT INTO dbo.orders (order_code, created_day) VALUES (N'order-1500001', N'2026-12-27')",
			liveSQL: "INSERT INTO dbo.orders (order_code, created_day) VALUES (N'order-8900100', N'2026-12-28')",
		},
		{
			name:    "plain_number",
			recSQL:  "INSERT INTO dbo.orders (order_id, created_day) VALUES (1500001, N'2026-12-27')",
			liveSQL: "INSERT INTO dbo.orders (order_id, created_day) VALUES (8900100, N'2026-12-28')",
		},
	} {
		for _, st := range states {
			t.Run(fmt.Sprintf("tds_unchanged/%s/%s", tdsCase.name, st.name), func(t *testing.T) {
				recPkt := mkTDSSQLBatch(tdsCase.recSQL)
				livePkt := mkTDSSQLBatch(tdsCase.liveSQL)
				pool := []*models.Mock{
					mkFinalReviewBinMock("tds-p0", recPkt, tdsDone, recTS.Add(2*time.Second), models.LifetimeSession),
					mkFinalReviewBinMock("tds-p1", recPkt, tdsDone, recTS.Add(22*time.Second), models.LifetimeSession),
				}
				mm := setupGenericBareReceiptEnv(t, recTS, recTS.Add(24*time.Hour), pool, st.openTest)
				ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{livePkt}, mm)
				if err != nil || !ok {
					t.Fatalf("SQL Server TDS bare receipt MUST stay confirmed, got ok=%v err=%v", ok, err)
				}
			})
		}
	}

	// Regression checks for strict shared-list bare-receipt admission:
	// (1) next-day stale timestamp (recTS+3m when Now=recTS+24h) MUST refuse;
	// (2) JSON secret/header fields (api_key, authorization, cookie, x-request-id) MUST refuse;
	// (3) wrapped URL token MUST refuse.
	extraRefused := []struct {
		name    string
		liveNow time.Time
		rec     []byte
		live    []byte
	}{
		{
			name:    "stale_next_day_timestamp",
			liveNow: recTS.Add(24 * time.Hour),
			rec:     []byte("WRITE hb 2026-12-27T10:00:00Z\n"),
			live:    []byte("WRITE hb 2026-12-27T10:03:00Z\n"),
		},
		{
			name:    "json_api_key_uuid",
			liveNow: recTS.Add(24 * time.Hour),
			rec:     []byte("WRITE {\"op\":\"write\",\"api_key\":\"9d8f4a2e-6c31-4b5e-8a72-1f9e3c5b7d01\"}\n"),
			live:    []byte("WRITE {\"op\":\"write\",\"api_key\":\"7c1e9b4a-3f52-4d68-9e21-5a8c4f2b6e39\"}\n"),
		},
		{
			name:    "json_authorization_bearer",
			liveNow: recTS.Add(24 * time.Hour),
			rec:     []byte("WRITE {\"op\":\"write\",\"authorization\":\"Bearer tok-9d8f4a2e-6c31-4b5e-8a72-1f9e3c5b7d01\"}\n"),
			live:    []byte("WRITE {\"op\":\"write\",\"authorization\":\"Bearer tok-7c1e9b4a-3f52-4d68-9e21-5a8c4f2b6e39\"}\n"),
		},
		{
			name:    "json_cookie_session",
			liveNow: recTS.Add(24 * time.Hour),
			rec:     []byte("WRITE {\"op\":\"write\",\"cookie\":\"sid=9d8f4a2e-6c31-4b5e-8a72-1f9e3c5b7d01\"}\n"),
			live:    []byte("WRITE {\"op\":\"write\",\"cookie\":\"sid=7c1e9b4a-3f52-4d68-9e21-5a8c4f2b6e39\"}\n"),
		},
		{
			name:    "json_x_request_id_wrapped",
			liveNow: recTS.Add(24 * time.Hour),
			rec:     []byte("WRITE {\"op\":\"write\",\"x-request-id\":\"req-9d8f4a2e-6c31-4b5e-8a72-1f9e3c5b7d01\"}\n"),
			live:    []byte("WRITE {\"op\":\"write\",\"x-request-id\":\"req-7c1e9b4a-3f52-4d68-9e21-5a8c4f2b6e39\"}\n"),
		},
		{
			name:    "wrapped_url_token",
			liveNow: recTS.Add(24 * time.Hour),
			rec:     []byte("WRITE https://svc.internal/orders/ord-9d8f4a2e-6c31-4b5e-8a72-1f9e3c5b7d01\n"),
			live:    []byte("WRITE https://svc.internal/orders/ord-7c1e9b4a-3f52-4d68-9e21-5a8c4f2b6e39\n"),
		},
	}
	for _, tc := range extraRefused {
		for _, st := range states {
			t.Run(fmt.Sprintf("refused_strict/%s/%s", tc.name, st.name), func(t *testing.T) {
				pool := []*models.Mock{
					mkFinalReviewBinMock("rec-p0", tc.rec, []byte("OK\n"), recTS.Add(2*time.Second), models.LifetimeSession),
					mkFinalReviewBinMock("rec-p1", tc.rec, []byte("OK\n"), recTS.Add(22*time.Second), models.LifetimeSession),
				}
				mm := setupGenericBareReceiptEnv(t, recTS, tc.liveNow, pool, st.openTest)
				if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{tc.live}, mm); err == nil && ok {
					t.Fatalf("strict bare-receipt %s/%s MUST refuse, got %q", tc.name, st.name, decodeGenericRespData(t, resp))
				}
			})
		}
	}

	// Unhydrated origin index (IndexIncomplete=true) MUST fail closed instead
	// of silently clearing IndexIncomplete and admitting bare-receipt diffs.
	t.Run("fail_closed/unhydrated_index_incomplete", func(t *testing.T) {
		recLine := fmt.Sprintf("WRITE log 9f3c7e1a-4b2d-48e5-9c10-7a6b5d4e3f21 %s\n", recDay)
		liveLine := fmt.Sprintf("WRITE log e4a1b8c2-7d3f-49a6-8b5e-1c2d3e4f5a60 %s\n", nextDay)
		t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), recTS.Add(15*time.Second), models.LifetimePerTest)
		t2Own := mkFinalReviewBinMock("t2-own", []byte("GET /t2"), []byte("t2"), recTS.Add(35*time.Second), models.LifetimePerTest)
		pool := []*models.Mock{
			mkGenericPauseTextMock("p0-1", recLine, "OK\n", recTS.Add(2*time.Second), nil),
			mkGenericPauseTextMock("p1-1", recLine, "OK\n", recTS.Add(22*time.Second), nil),
		}
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recTS.Add(24 * time.Hour), true })
		seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
		// Deliberately omit SetRecordedAll so DynamicValOptions sets IndexIncomplete=true.
		mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, pool, models.BaseTime, recTS.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool("after-test-1", []string{"p0-1", "p1-1"})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(liveLine)}, mm); err == nil && ok {
			t.Fatalf("unhydrated IndexIncomplete bare-receipt write MUST fail closed, got %q", decodeGenericRespData(t, resp))
		}
	})
}
