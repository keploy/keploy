package generic_test

import (
	"context"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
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
		mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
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

	// SQL Server (TDS) bare-receipt writes obey the shared admit list after
	// app start: never-recorded plain numbers and order-N codes refuse while
	// UUID + today writes stay confirmed in both states.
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
		wantOK  bool
	}{
		{
			name:    "order_n_refused",
			recSQL:  "INSERT INTO dbo.orders (order_code, created_day) VALUES (N'order-1500001', N'2026-12-27')",
			liveSQL: "INSERT INTO dbo.orders (order_code, created_day) VALUES (N'order-8900100', N'2026-12-28')",
			wantOK:  false,
		},
		{
			name:    "plain_number_refused",
			recSQL:  "INSERT INTO dbo.orders (order_id, created_day) VALUES (1500001, N'2026-12-27')",
			liveSQL: "INSERT INTO dbo.orders (order_id, created_day) VALUES (8900100, N'2026-12-28')",
			wantOK:  false,
		},
		{
			name:    "uuid_today_admitted",
			recSQL:  "INSERT INTO dbo.orders (order_id, created_day) VALUES (N'9d8f4a2e-6c31-4b5e-8a72-1f9e3c5b7d01', N'2026-12-27')",
			liveSQL: "INSERT INTO dbo.orders (order_id, created_day) VALUES (N'7c1e9b4a-3f52-4d68-9e21-5a8c4f2b6e39', N'2026-12-28')",
			wantOK:  true,
		},
	} {
		for _, st := range states {
			t.Run(fmt.Sprintf("tds_admit/%s/%s", tdsCase.name, st.name), func(t *testing.T) {
				recPkt := mkTDSSQLBatch(tdsCase.recSQL)
				livePkt := mkTDSSQLBatch(tdsCase.liveSQL)
				pool := []*models.Mock{
					mkFinalReviewBinMock("tds-p0", recPkt, tdsDone, recTS.Add(2*time.Second), models.LifetimeSession),
					mkFinalReviewBinMock("tds-p1", recPkt, tdsDone, recTS.Add(22*time.Second), models.LifetimeSession),
				}
				mm := setupGenericBareReceiptEnv(t, recTS, recTS.Add(24*time.Hour), pool, st.openTest)
				ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{livePkt}, mm)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if ok != tdsCase.wantOK {
					t.Fatalf("SQL Server TDS bare receipt %s/%s: got ok=%v, want %v", tdsCase.name, st.name, ok, tdsCase.wantOK)
				}
			})
		}
	}

	// Exact INSERT INTO log_tbl(id) SELECT @p1 WHERE '<day>' = @p2 RPC form:
	// never-recorded plain INT @p1=8900100 MUST refuse in both gap and open
	// across both small (2 mocks) and giant (300 mocks, O(1)) pools, while
	// UUID + today stays confirmed.
	mkLogTblIntRPC := func(id int64, day string) []byte {
		stmt := fmt.Sprintf("INSERT INTO log_tbl(id) SELECT @p1 WHERE '%s' = @p2", day)
		allHdr := make([]byte, 22)
		allHdr[0] = 22
		allHdr[4] = 18
		allHdr[8] = 2
		allHdr[18] = 1
		encStr := func(name, v string) []byte {
			var b []byte
			b = append(b, byte(len(name)))
			for _, r := range name {
				b = append(b, byte(r), byte(r>>8))
			}
			b = append(b, 0x00, 0xE7)
			blen := len(v) * 2
			b = append(b, byte(blen), byte(blen>>8), 0x09, 0x04, 0xD0, 0x00, 0x34, byte(blen), byte(blen>>8))
			for _, r := range v {
				b = append(b, byte(r), byte(r>>8))
			}
			return b
		}
		encInt := func(name string, v int64) []byte {
			var b []byte
			b = append(b, byte(len(name)))
			for _, r := range name {
				b = append(b, byte(r), byte(r>>8))
			}
			b = append(b, 0x00, 0x26, 0x08, 0x08)
			for shift := 0; shift < 64; shift += 8 {
				b = append(b, byte(v>>shift))
			}
			return b
		}
		var body []byte
		body = append(body, allHdr...)
		body = append(body, 0xFF, 0xFF, 10, 0x00, 0x00, 0x00)
		body = append(body, encStr("", stmt)...)
		body = append(body, encStr("", "@p1 bigint,@p2 nvarchar(4000)")...)
		body = append(body, encInt("@p1", id)...)
		body = append(body, encStr("@p2", day)...)
		hdr := []byte{0x03, 0x01, byte((8 + len(body)) >> 8), byte(8 + len(body)), 0x00, 0x00, 0x01, 0x00}
		return append(hdr, body...)
	}
	for _, poolSize := range []int{2, 300} {
		for _, st := range states {
			t.Run(fmt.Sprintf("tds_log_tbl_int_rpc/n=%d/%s", poolSize, st.name), func(t *testing.T) {
				pool := make([]*models.Mock, 0, poolSize)
				for i := 0; i < poolSize; i++ {
					ts := recTS.Add(22*time.Second + time.Duration(i)*time.Millisecond)
					if i == 0 {
						ts = recTS.Add(2 * time.Second)
					}
					pool = append(pool, mkFinalReviewBinMock(
						fmt.Sprintf("log-int-%03d", i),
						mkLogTblIntRPC(int64(1500001+i%50), "2026-12-27"),
						tdsDone,
						ts,
						models.LifetimeSession,
					))
				}
				mm := setupGenericBareReceiptEnv(t, recTS, recTS.Add(24*time.Hour), pool, st.openTest)
				livePkt := mkLogTblIntRPC(8900100, "2026-12-28")
				generic.ResetCandidateVisitCounterForTest(true)
				defer generic.ResetCandidateVisitCounterForTest(false)
				ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{livePkt}, mm)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if ok {
					t.Fatalf("INSERT INTO log_tbl(id) SELECT @p1 WHERE day=@p2 with never-recorded INT 8900100 MUST refuse (pool=%d %s)", poolSize, st.name)
				}
				if poolSize >= 256 {
					maxVisits := int64(2)
					if st.openTest {
						// open_test checks only the constant-size own-test
						// slice (0 visits into the 300-mock giant bucket).
						maxVisits = 12
					}
					if visits := generic.CandidateVisitCountForTest(); visits > maxVisits {
						t.Fatalf("giant bucket plain-INT refusal visited %d candidates (want <= %d O(1))", visits, maxVisits)
					}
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

// TestTDS_OneDigitIDBesideDate_LookedUpAsIDFirst_NotWeekday verifies that a
// 1-digit SQL Server ID beside a calendar date is looked up as a plain ID
// first, never promoted to ShapeBucketSlotUnsafe or misjudged as a weekday.
func TestTDS_OneDigitIDBesideDate_LookedUpAsIDFirst_NotWeekday(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	// Recorded Monday 2026-12-28; replayed Tuesday 2026-12-29.
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)

	mkUnnamedRPC := func(idStr, day string) []byte {
		sqlText := fmt.Sprintf("SELECT value FROM users WHERE '%s' = @p1 AND '%s' = @p2", idStr, day)
		return buildTDSPauseRPC(sqlText, "@p1 nvarchar(4000),@p2 nvarchar(4000)", []string{"@p1", "@p2"}, []string{idStr, day})
	}
	mkNamedRPC := func(idStr, day string) []byte {
		sqlText := "SELECT value FROM users WHERE id = @p1 AND day = @p2"
		return buildTDSPauseRPC(sqlText, "@p1 nvarchar(4000),@p2 nvarchar(4000)", []string{"@p1", "@p2"}, []string{idStr, day})
	}

	variants := []struct {
		name  string
		mkPkt func(idStr, day string) []byte
	}{
		{name: "unnamed_positional", mkPkt: mkUnnamedRPC},
		{name: "named_id_col", mkPkt: mkNamedRPC},
	}
	for _, v := range variants {
		for _, poolSize := range []int{24, 300} {
			for _, openTest := range []bool{false, true} {
				state := "between_tests"
				if openTest {
					state = "open_test"
				}
				t.Run(fmt.Sprintf("%s/n=%d/%s", v.name, poolSize, state), func(t *testing.T) {
					pool := make([]*models.Mock, 0, poolSize)
					ids := []string{"1", "2", "5"}
					for i := 0; i < poolSize; i++ {
						idStr := fmt.Sprintf("%d", 100+i)
						if i < len(ids) {
							idStr = ids[i]
						}
						pool = append(pool, mkFinalReviewBinMock(
							fmt.Sprintf("u-%03d", i),
							v.mkPkt(idStr, "2026-12-28"),
							[]byte("row-"+idStr),
							recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond),
							models.LifetimeSession,
						))
					}
					mm := setupGenericBareReceiptEnv(t, recTS, liveNow, pool, openTest)

					// Live id=2 on Tuesday 2026-12-29 MUST return row-2 (NEVER row-1 via Mon->Tue weekday).
					ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{v.mkPkt("2", "2026-12-29")}, mm)
					if err2 != nil || !ok2 || decodeGenericRespData(t, resp2) != "row-2" {
						t.Fatalf("id=2 beside date MUST return row-2, got ok=%v err=%v resp=%q", ok2, err2, decodeGenericRespData(t, resp2))
					}
					// Live id=5 on Tuesday 2026-12-29 MUST return row-5 (NEVER refused as impossible weekday).
					ok5, resp5, err5 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{v.mkPkt("5", "2026-12-29")}, mm)
					if err5 != nil || !ok5 || decodeGenericRespData(t, resp5) != "row-5" {
						t.Fatalf("id=5 beside date MUST return row-5, got ok=%v err=%v resp=%q", ok5, err5, decodeGenericRespData(t, resp5))
					}
				})
			}
		}
	}
}

// TestGenericAppStart_NewWordAndDigitWriteAnswered_LockStillRefused verifies
// that at app start (BeforeFirstTest=true, >=16 recs), ordinary writes with a
// new word ("gamma") or 1-digit ID ("3") beside a date answer from unused
// startup recordings instead of hard-refusing on NeverRecorded.
func TestGenericAppStart_NewWordAndDigitWriteAnswered_LockStillRefused(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)

	t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), recTS.Add(15*time.Second), models.LifetimePerTest)
	boot := make([]*models.Mock, 0, 20)
	for i := 0; i < 10; i++ {
		word := "alpha"
		if i%2 == 1 {
			word = "beta"
		}
		boot = append(boot, mkGenericPauseTextMock(
			fmt.Sprintf("boot-word-%02d", i),
			fmt.Sprintf("WRITE cfg %s 2026-12-27\n", word),
			"OK\n",
			recTS.Add(time.Duration(i+1)*100*time.Millisecond),
			nil,
		))
	}
	for i := 0; i < 10; i++ {
		d := "1"
		if i%2 == 1 {
			d = "2"
		}
		boot = append(boot, mkGenericPauseTextMock(
			fmt.Sprintf("boot-num-%02d", i),
			fmt.Sprintf("WRITE num %s 2026-12-27\n", d),
			"OK\n",
			recTS.Add(2*time.Second+time.Duration(i+1)*100*time.Millisecond),
			nil,
		))
	}
	names := make([]string, len(boot))
	for i, m := range boot {
		names[i] = m.Name
	}

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second}, 10*time.Second)
	all := append([]*models.Mock{t1Own}, boot...)
	seedRecordedAllForTest(mm, all)
	mm.SetMocksWithWindow([]*models.Mock{t1Own}, boot, models.BaseTime, recTS.Add(time.Hour))
	mm.ServeExactPool("startup", names)

	if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("WRITE cfg gamma 2026-12-28\n")}, mm); err != nil || !ok {
		t.Fatalf("app-start ordinary write with new word gamma MUST answer, got ok=%v err=%v resp=%q", ok, err, decodeGenericRespData(t, resp))
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("WRITE cfg alpha 2026-12-28\n")}, mm); err != nil || !ok {
		t.Fatalf("app-start recorded alpha MUST still answer after gamma, got ok=%v err=%v resp=%q", ok, err, decodeGenericRespData(t, resp))
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("WRITE cfg beta 2026-12-28\n")}, mm); err != nil || !ok {
		t.Fatalf("app-start recorded beta MUST still answer after gamma, got ok=%v err=%v resp=%q", ok, err, decodeGenericRespData(t, resp))
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("WRITE num 3 2026-12-28\n")}, mm); err != nil || !ok {
		t.Fatalf("app-start ordinary write with new 1-digit 3 MUST answer, got ok=%v err=%v resp=%q", ok, err, decodeGenericRespData(t, resp))
	}
}

// TestSQLServerAppStart_NewWordBareReceiptAnswered_AlphaBetaAndLock verifies
// AD-44 (STOPPER YES): at app start (BeforeFirstTest=true, >=16 recs), a SQL
// Server TDS bare-receipt INSERT with a new word ("gamma") answers like
// v3.13.23, leaves recorded "alpha" and "beta" answerable afterwards, and still
// refuses both a ShedLock write with a new lock key and a data-bearing OUTPUT
// write with a new word.
func TestSQLServerAppStart_NewWordBareReceiptAnswered_AlphaBetaAndLock(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)

	mkCfgInsert := func(word, day string) []byte {
		return buildTDSPauseRPC(
			"INSERT INTO dbo.cfg(name, day) VALUES (@p1, @p2)",
			"@p1 nvarchar(4000),@p2 nvarchar(4000)",
			[]string{"@p1", "@p2"},
			[]string{word, day},
		)
	}
	bareDone := mkRealTDSDoneOnlyResp(t)
	t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), recTS.Add(15*time.Second), models.LifetimePerTest)
	boot := make([]*models.Mock, 0, 20)
	for i := 0; i < 20; i++ {
		word := "alpha"
		if i%2 == 1 {
			word = "beta"
		}
		boot = append(boot, mkFinalReviewBinMock(
			fmt.Sprintf("tds-boot-%02d", i),
			mkCfgInsert(word, "2026-12-27"),
			bareDone,
			recTS.Add(time.Duration(i+1)*100*time.Millisecond),
			models.LifetimeSession,
		))
	}
	names := make([]string, len(boot))
	for i, m := range boot {
		names[i] = m.Name
	}

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second}, 10*time.Second)
	seedRecordedAllForTest(mm, append([]*models.Mock{t1Own}, boot...))
	mm.SetMocksWithWindow([]*models.Mock{t1Own}, boot, models.BaseTime, recTS.Add(time.Hour))
	mm.ServeExactPool("startup", names)

	if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkCfgInsert("gamma", "2026-12-28")}, mm); err != nil || !ok {
		t.Fatalf("AD-44 SQL Server app-start bare-receipt INSERT with new word gamma MUST answer, got ok=%v err=%v", ok, err)
	}
	if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkCfgInsert("alpha", "2026-12-28")}, mm); err != nil || !ok {
		t.Fatalf("SQL Server app-start recorded alpha MUST still answer after gamma, got ok=%v err=%v", ok, err)
	}
	if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkCfgInsert("beta", "2026-12-28")}, mm); err != nil || !ok {
		t.Fatalf("SQL Server app-start recorded beta MUST still answer after gamma, got ok=%v err=%v", ok, err)
	}

	// ShedLock write at app start with an unrecorded lock name MUST still refuse.
	mkLockUpdate := func(lockName, day string) []byte {
		return buildTDSPauseRPC(
			"UPDATE shedlock SET lock_until = @p1 WHERE name = @p2",
			"@p1 nvarchar(4000),@p2 nvarchar(4000)",
			[]string{"@p1", "@p2"},
			[]string{day, lockName},
		)
	}
	lockBoot := make([]*models.Mock, 0, 20)
	for i := 0; i < 20; i++ {
		ln := "lock-a"
		if i%2 == 1 {
			ln = "lock-b"
		}
		lockBoot = append(lockBoot, mkFinalReviewBinMock(
			fmt.Sprintf("tds-lock-%02d", i),
			mkLockUpdate(ln, "2026-12-27"),
			bareDone,
			recTS.Add(time.Duration(i+1)*100*time.Millisecond),
			models.LifetimeSession,
		))
	}
	lockNames := make([]string, len(lockBoot))
	for i, m := range lockBoot {
		lockNames[i] = m.Name
	}
	mmLock := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mmLock.Close)
	mmLock.SetExactMatching(true)
	mmLock.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	seedGenericPauseSchedule(mmLock, recTS, []time.Duration{10 * time.Second}, 10*time.Second)
	seedRecordedAllForTest(mmLock, append([]*models.Mock{t1Own}, lockBoot...))
	mmLock.SetMocksWithWindow([]*models.Mock{t1Own}, lockBoot, models.BaseTime, recTS.Add(time.Hour))
	mmLock.ServeExactPool("startup", lockNames)
	if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkLockUpdate("lock-new", "2026-12-28")}, mmLock); err == nil && ok {
		t.Fatal("SQL Server app-start ShedLock write with new lock name MUST still refuse")
	}

	// Data-bearing OUTPUT write at app start with an unrecorded word MUST still refuse.
	dataBoot := make([]*models.Mock, 0, 20)
	for i := 0; i < 20; i++ {
		word := "alpha"
		if i%2 == 1 {
			word = "beta"
		}
		dataBoot = append(dataBoot, mkFinalReviewBinMock(
			fmt.Sprintf("tds-data-%02d", i),
			mkCfgInsert(word, "2026-12-27"),
			mkRealTDSOutputInsertedResp(t, byte(i+1)),
			recTS.Add(time.Duration(i+1)*100*time.Millisecond),
			models.LifetimeSession,
		))
	}
	dataNames := make([]string, len(dataBoot))
	for i, m := range dataBoot {
		dataNames[i] = m.Name
	}
	mmData := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mmData.Close)
	mmData.SetExactMatching(true)
	mmData.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	seedGenericPauseSchedule(mmData, recTS, []time.Duration{10 * time.Second}, 10*time.Second)
	seedRecordedAllForTest(mmData, append([]*models.Mock{t1Own}, dataBoot...))
	mmData.SetMocksWithWindow([]*models.Mock{t1Own}, dataBoot, models.BaseTime, recTS.Add(time.Hour))
	mmData.ServeExactPool("startup", dataNames)
	if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkCfgInsert("gamma", "2026-12-28")}, mmData); err == nil && ok {
		t.Fatal("SQL Server app-start data-bearing OUTPUT write with new word gamma MUST still refuse")
	}
}

// TestSQLServer_80TestMadeRowsBeforeFirstPause_GapRead1And200Callers verifies
// that 80 test-made SQL Server rows recorded inside test-1 in front of the
// first pause row are excluded by fixed-fact IsHidden before entering the
// outside-only ShapeBucketIndex, so between-tests reads answer from the pause
// row for both 1 caller and 200 concurrent callers without burning MaxLooks.
func TestSQLServer_80TestMadeRowsBeforeFirstPause_GapRead1And200Callers(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)

	mkReadRPC := func(idStr, day string) []byte {
		return buildTDSPauseRPC(
			"SELECT value FROM own WHERE id = @p1 AND day = @p2",
			"@p1 nvarchar(4000),@p2 nvarchar(4000)",
			[]string{"@p1", "@p2"},
			[]string{idStr, day},
		)
	}

	for _, tc := range []struct {
		name         string
		outsideCount int
		inTestLife   models.Lifetime
		outsideLife  models.Lifetime
	}{
		{name: "in_test_80_plus_outside_200", outsideCount: 200, inTestLife: models.LifetimePerTest, outsideLife: models.LifetimeSession},
		{name: "in_test_80_plus_outside_260", outsideCount: 260, inTestLife: models.LifetimePerTest, outsideLife: models.LifetimeSession},
		{name: "in_test_session_80_plus_outside_pertest_260", outsideCount: 260, inTestLife: models.LifetimeSession, outsideLife: models.LifetimePerTest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outsideCount := tc.outsideCount
			inTest := make([]*models.Mock, 0, 80)
			for i := 0; i < 80; i++ {
				m := mkFinalReviewBinMock(
					fmt.Sprintf("t1-read-%03d", i),
					mkReadRPC("1500001", "2026-12-27"),
					[]byte("in-test-wrong"),
					recTS.Add(11*time.Second+time.Duration(i)*time.Millisecond),
					tc.inTestLife,
				)
				m.TestModeInfo.IsFiltered = true
				inTest = append(inTest, m)
			}
			outside := make([]*models.Mock, 0, outsideCount)
			outsideNames := make([]string, 0, outsideCount)
			for i := 0; i < outsideCount; i++ {
				idStr := "1500001"
				if (outsideCount > 256 && i >= 70) || (outsideCount <= 256 && i > 0) {
					idStr = fmt.Sprintf("%d", 1500001+i)
				}
				nm := fmt.Sprintf("pause-read-%03d", i)
				outside = append(outside, mkFinalReviewBinMock(
					nm,
					mkReadRPC(idStr, "2026-12-27"),
					[]byte("own-"+idStr),
					recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond),
					tc.outsideLife,
				))
				outsideNames = append(outsideNames, nm)
			}
			allRecs := make([]*models.Mock, 0, len(inTest)+len(outside))
			allRecs = append(allRecs, inTest...)
			allRecs = append(allRecs, outside...)

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
			seedRecordedAllForTest(mm, allRecs)
			mm.SetMocksWithWindow(inTest, outside, models.BaseTime, recTS.Add(time.Hour))
			mm.ServeExactTest("test-1", inTest)
			mm.ServeExactPool("after-test-1", outsideNames)

			livePkt := mkReadRPC("1500001", "2026-12-28")
			ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{livePkt}, mm)
			if err1 != nil || !ok1 || decodeGenericRespData(t, resp1) != "own-1500001" {
				t.Fatalf("1 caller after 80 test-made rows MUST answer own-1500001, got ok=%v err=%v resp=%q", ok1, err1, decodeGenericRespData(t, resp1))
			}

			const callers = 200
			var answered atomic.Int64
			var wrong atomic.Int64
			var wg sync.WaitGroup
			wg.Add(callers)
			for i := 0; i < callers; i++ {
				go func() {
					defer wg.Done()
					ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{livePkt}, mm)
					if err != nil || !ok {
						return
					}
					if decodeGenericRespData(t, resp) != "own-1500001" {
						wrong.Add(1)
						return
					}
					answered.Add(1)
				}()
			}
			wg.Wait()
			if answered.Load() != callers || wrong.Load() != 0 {
				t.Fatalf("200 concurrent callers after 80 test-made rows: answered=%d/%d wrong=%d", answered.Load(), callers, wrong.Load())
			}
		})
	}
}

// TestSingleDigitBesideDate_UnifiedShapeProofRule verifies the unified shape-
// level weekday proof for bare single digits beside a calendar date across
// small sets, big sets (>256), between-tests, and open-test states for both
// 1 caller and 200 concurrent callers:
//   - user {1} on Monday -> live user 2 on Tuesday MUST refuse (1 rec proves nothing).
//   - user {1,3,4} on Monday -> live user 2 on Tuesday MUST refuse (not all fit Mon).
//   - user {1,2} on Monday -> live user 2 on Tuesday MUST return user 2's own row.
//   - sched with 200 (and 300) IDs on Monday (wd=1) -> live on Tuesday (wd=2)
//     MUST answer each ID's own row for 1 and 200 concurrent callers, while a
//     non-fitting weekday (wd=5 on Tuesday) MUST refuse.
//   - twoDays (same ID across Mon wd=1 and Tue wd=2) -> live Wed wd=3 answers.
func TestSingleDigitBesideDate_UnifiedShapeProofRule(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	// Monday 2026-12-28 (ISO weekday 1) -> Tuesday 2026-12-29 (ISO weekday 2).
	monTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	tueNow := monTS.Add(24 * time.Hour)
	wedNow := monTS.Add(48 * time.Hour)

	mkUserRPC := func(idStr, day string) []byte {
		sqlText := fmt.Sprintf("SELECT value FROM users WHERE '%s' = @p1 AND '%s' = @p2", idStr, day)
		return buildTDSPauseRPC(sqlText, "@p1 nvarchar(4000),@p2 nvarchar(4000)", []string{"@p1", "@p2"}, []string{idStr, day})
	}
	mkSchedRPC := func(idStr, wdStr, day string) []byte {
		sqlText := fmt.Sprintf("SELECT value FROM sched WHERE id = @p1 AND '%s' = @p2 AND '%s' = @p3", wdStr, day)
		return buildTDSPauseRPC(sqlText, "@p1 nvarchar(4000),@p2 nvarchar(4000),@p3 nvarchar(4000)", []string{"@p1", "@p2", "@p3"}, []string{idStr, wdStr, day})
	}

	userCases := []struct {
		name     string
		recIDs   []string
		wantOK   bool
		wantResp string
	}{
		{name: "user_only_1_refuses_2", recIDs: []string{"1"}, wantOK: false},
		{name: "user_1_3_4_refuses_2", recIDs: []string{"1", "3", "4"}, wantOK: false},
		{name: "user_1_2_returns_own_2", recIDs: []string{"1", "2"}, wantOK: true, wantResp: "user-2"},
	}
	for _, uc := range userCases {
		for _, openTest := range []bool{false, true} {
			state := "between_tests"
			if openTest {
				state = "open_test"
			}
			t.Run(uc.name+"/"+state, func(t *testing.T) {
				pool := make([]*models.Mock, 0, len(uc.recIDs))
				for i, id := range uc.recIDs {
					pool = append(pool, mkFinalReviewBinMock(
						fmt.Sprintf("usr-%02d", i),
						mkUserRPC(id, "2026-12-28"),
						[]byte("user-"+id),
						monTS.Add(22*time.Second+time.Duration(i)*time.Millisecond),
						models.LifetimeSession,
					))
				}
				mm := setupGenericBareReceiptEnv(t, monTS, tueNow, pool, openTest)
				live := mkUserRPC("2", "2026-12-29")

				// 1 caller check.
				ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
				if err1 != nil {
					t.Fatalf("1 caller err: %v", err1)
				}
				if ok1 != uc.wantOK {
					t.Fatalf("1 caller ok=%v (resp=%q), want ok=%v", ok1, decodeGenericRespData(t, resp1), uc.wantOK)
				}
				if uc.wantOK && decodeGenericRespData(t, resp1) != uc.wantResp {
					t.Fatalf("1 caller resp=%q, want %q", decodeGenericRespData(t, resp1), uc.wantResp)
				}

				// 200 concurrent callers check.
				const callers = 200
				var okCnt atomic.Int64
				var wrongCnt atomic.Int64
				var wg sync.WaitGroup
				wg.Add(callers)
				for i := 0; i < callers; i++ {
					go func() {
						defer wg.Done()
						ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
						if err != nil {
							wrongCnt.Add(1)
							return
						}
						if ok {
							okCnt.Add(1)
							if !uc.wantOK || decodeGenericRespData(t, resp) != uc.wantResp {
								wrongCnt.Add(1)
							}
						}
					}()
				}
				wg.Wait()
				wantCnt := int64(0)
				if uc.wantOK {
					wantCnt = callers
				}
				if okCnt.Load() != wantCnt || wrongCnt.Load() != 0 {
					t.Fatalf("200 callers: ok=%d (want %d) wrong=%d", okCnt.Load(), wantCnt, wrongCnt.Load())
				}
			})
		}
	}

	// Proven weekday via 200 IDs (and 300 IDs >256) on Monday -> Tuesday wd=2.
	for _, nIDs := range []int{200, 300} {
		for _, openTest := range []bool{false, true} {
			state := "between_tests"
			if openTest {
				state = "open_test"
			}
			t.Run(fmt.Sprintf("sched_%d_ids/%s", nIDs, state), func(t *testing.T) {
				pool := make([]*models.Mock, 0, nIDs)
				for i := 0; i < nIDs; i++ {
					idStr := fmt.Sprintf("%d", 1001+i)
					pool = append(pool, mkFinalReviewBinMock(
						fmt.Sprintf("sched-%03d", i),
						mkSchedRPC(idStr, "1", "2026-12-28"),
						[]byte("sched-"+idStr),
						monTS.Add(22*time.Second+time.Duration(i)*time.Millisecond),
						models.LifetimeSession,
					))
				}
				mm := setupGenericBareReceiptEnv(t, monTS, tueNow, pool, openTest)

				// 1 caller check (fitting Tuesday wd=2).
				ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkSchedRPC("1001", "2", "2026-12-29")}, mm)
				if err1 != nil || !ok1 || decodeGenericRespData(t, resp1) != "sched-1001" {
					t.Fatalf("1 caller sched-1001 Tue wd=2 MUST answer sched-1001, got ok=%v err=%v resp=%q", ok1, err1, decodeGenericRespData(t, resp1))
				}
				// Impossible Tuesday wd=5 MUST refuse.
				if okBad, respBad, errBad := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkSchedRPC("1001", "5", "2026-12-29")}, mm); errBad == nil && okBad {
					t.Fatalf("impossible Tuesday wd=5 MUST refuse, got %q", decodeGenericRespData(t, respBad))
				}

				// 200 concurrent callers each asking for their own distinct ID.
				const callers = 200
				var okCnt atomic.Int64
				var wrongCnt atomic.Int64
				var wg sync.WaitGroup
				wg.Add(callers)
				for i := 0; i < callers; i++ {
					idStr := fmt.Sprintf("%d", 1001+i)
					want := "sched-" + idStr
					pkt := mkSchedRPC(idStr, "2", "2026-12-29")
					go func() {
						defer wg.Done()
						ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{pkt}, mm)
						if err != nil || !ok {
							return
						}
						if decodeGenericRespData(t, resp) != want {
							wrongCnt.Add(1)
							return
						}
						okCnt.Add(1)
					}()
				}
				wg.Wait()
				if okCnt.Load() != callers || wrongCnt.Load() != 0 {
					t.Fatalf("200 concurrent sched callers: ok=%d/%d wrong=%d", okCnt.Load(), callers, wrongCnt.Load())
				}
			})
		}
	}

	// Proven weekday via two different calendar days (Mon wd=1, Tue wd=2 -> Wed wd=3).
	t.Run("two_days_proves_weekday_mon_tue_to_wed", func(t *testing.T) {
		pool := []*models.Mock{
			mkFinalReviewBinMock("day-mon", mkSchedRPC("9001", "1", "2026-12-28"), []byte("sched-9001"), monTS.Add(22*time.Second), models.LifetimeSession),
			mkFinalReviewBinMock("day-tue", mkSchedRPC("9001", "2", "2026-12-29"), []byte("sched-9001"), monTS.Add(23*time.Second), models.LifetimeSession),
		}
		mm := setupGenericBareReceiptEnv(t, monTS, wedNow, pool, false)
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkSchedRPC("9001", "3", "2026-12-30")}, mm)
		if err != nil || !ok || decodeGenericRespData(t, resp) != "sched-9001" {
			t.Fatalf("two-days proven weekday Wed wd=3 MUST answer sched-9001, got ok=%v err=%v resp=%q", ok, err, decodeGenericRespData(t, resp))
		}
		if okBad, respBad, errBad := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkSchedRPC("9001", "6", "2026-12-30")}, mm); errBad == nil && okBad {
			t.Fatalf("two-days proven weekday impossible Wed wd=6 MUST refuse, got %q", decodeGenericRespData(t, respBad))
		}
	})

	// Unrecorded ID whose value equals the live weekday digit (sched id=2, wd=2
	// on Tuesday against recorded {id=1, id=3} wd=1 on Monday) MUST NOT alias
	// the ID slot onto the proven weekday slot or serve sched-1's row.
	for _, openTest := range []bool{false, true} {
		state := "between_tests"
		if openTest {
			state = "open_test"
		}
		t.Run("unrecorded_id_matching_live_weekday_refused/"+state, func(t *testing.T) {
			mkPosSchedRPC := func(idStr, wdStr, day string) []byte {
				sqlText := fmt.Sprintf("SELECT value FROM sched WHERE '%s' = @p1 AND '%s' = @p2 AND '%s' = @p3", idStr, wdStr, day)
				return buildTDSPauseRPC(sqlText, "@p1 nvarchar(4000),@p2 nvarchar(4000),@p3 nvarchar(4000)", []string{"@p1", "@p2", "@p3"}, []string{idStr, wdStr, day})
			}
			pool := []*models.Mock{
				mkFinalReviewBinMock("sched-1", mkPosSchedRPC("1", "1", "2026-12-28"), []byte("sched-1"), monTS.Add(22*time.Second), models.LifetimeSession),
				mkFinalReviewBinMock("sched-3", mkPosSchedRPC("3", "1", "2026-12-28"), []byte("sched-3"), monTS.Add(23*time.Second), models.LifetimeSession),
			}
			mm := setupGenericBareReceiptEnv(t, monTS, tueNow, pool, openTest)
			// Recorded id=1 with Tue wd=2 MUST answer sched-1.
			ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkPosSchedRPC("1", "2", "2026-12-29")}, mm)
			if err1 != nil || !ok1 || decodeGenericRespData(t, resp1) != "sched-1" {
				t.Fatalf("recorded id=1 Tue wd=2 MUST answer sched-1, got ok=%v err=%v resp=%q", ok1, err1, decodeGenericRespData(t, resp1))
			}
			// Unrecorded id=2 with Tue wd=2 MUST refuse (never alias @p1 onto @p2),
			// for both 1 caller and 200 concurrent callers.
			liveUnrec := mkPosSchedRPC("2", "2", "2026-12-29")
			if ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveUnrec}, mm); err2 == nil && ok2 {
				t.Fatalf("unrecorded id=2 matching live Tue wd=2 MUST refuse, got %q", decodeGenericRespData(t, resp2))
			}
			const callers = 200
			var okCnt atomic.Int64
			var errCnt atomic.Int64
			var wg sync.WaitGroup
			wg.Add(callers)
			for i := 0; i < callers; i++ {
				go func() {
					defer wg.Done()
					ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveUnrec}, mm)
					if err != nil {
						errCnt.Add(1)
						return
					}
					if ok {
						okCnt.Add(1)
					}
				}()
			}
			wg.Wait()
			if okCnt.Load() != 0 || errCnt.Load() != 0 {
				t.Fatalf("200 callers unrecorded id=2 matching live Tue wd=2: ok=%d err=%d, want 0/0 refused", okCnt.Load(), errCnt.Load())
			}
		})
	}

	// Out-of-range digit ("8") in any recording of the shape MUST fail the
	// weekday proof (never skip the out-of-range row): user {1, 2, 8} on
	// Mon, Tue, Mon -> live user 3 on Wednesday MUST refuse for 200 concurrent
	// cold callers as the very first call of the set.
	for _, openTest := range []bool{false, true} {
		state := "between_tests"
		if openTest {
			state = "open_test"
		}
		t.Run("user_1_2_8_mon_tue_mon_refuses_wed_3_cold_200/"+state, func(t *testing.T) {
			pool := []*models.Mock{
				mkFinalReviewBinMock("u-mon-1", mkUserRPC("1", "2026-12-28"), []byte("user-1"), monTS.Add(22*time.Second), models.LifetimeSession),
				mkFinalReviewBinMock("u-tue-2", mkUserRPC("2", "2026-12-29"), []byte("user-2"), monTS.Add(23*time.Second), models.LifetimeSession),
				mkFinalReviewBinMock("u-mon-8", mkUserRPC("8", "2026-12-28"), []byte("user-8"), monTS.Add(24*time.Second), models.LifetimeSession),
			}
			mm := setupGenericBareReceiptEnv(t, monTS, wedNow, pool, openTest)
			live := mkUserRPC("3", "2026-12-30")
			const callers = 200
			var okCnt atomic.Int64
			var errCnt atomic.Int64
			var wg sync.WaitGroup
			wg.Add(callers)
			for i := 0; i < callers; i++ {
				go func() {
					defer wg.Done()
					ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
					if err != nil {
						errCnt.Add(1)
						return
					}
					if ok {
						okCnt.Add(1)
					}
				}()
			}
			wg.Wait()
			if okCnt.Load() != 0 || errCnt.Load() != 0 {
				t.Fatalf("user {1,2,8} Mon/Tue/Mon live Wed 3 cold 200 callers: ok=%d err=%d, want 0/0 refused", okCnt.Load(), errCnt.Load())
			}
		})
	}
}

// TestGenericAndSQLServer_AnsweredRecordingAlwaysInGetConsumedMocks verifies
// Class l (INBOX 16:49 #2): whenever an outside/background recording answers a
// call (via ShapeBucket gap_read, open_read, or outsideRuleASecondLook), its
// name MUST appear in GetConsumedMocks on the real store so --remove-unused-mocks
// never deletes it -- across 1 and 200 callers, small (<16) and big (>256) sets,
// and both between-tests and open-test states.
func TestGenericAndSQLServer_AnsweredRecordingAlwaysInGetConsumedMocks(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)

	mkReadRPC := func(idStr, day string) []byte {
		return buildTDSPauseRPC(
			"SELECT value FROM own WHERE id = @p1 AND day = @p2",
			"@p1 nvarchar(4000),@p2 nvarchar(4000)",
			[]string{"@p1", "@p2"},
			[]string{idStr, day},
		)
	}
	hasConsumed := func(mm *proxy.MockManager, name string) bool {
		for _, st := range mm.GetConsumedMocks() {
			if st.Name == name {
				return true
			}
		}
		return false
	}

	for _, poolSize := range []int{4, 280} {
		sizeLabel := "small"
		if poolSize > 256 {
			sizeLabel = "big"
		}
		for _, openTest := range []bool{false, true} {
			state := "between_tests"
			if openTest {
				state = "open_test"
			}
			t.Run(fmt.Sprintf("%s_%d/%s", sizeLabel, poolSize, state), func(t *testing.T) {
				pool := make([]*models.Mock, 0, poolSize)
				for i := 0; i < poolSize; i++ {
					idStr := fmt.Sprintf("%d", 1500001+i)
					pool = append(pool, mkFinalReviewBinMock(
						fmt.Sprintf("consumed-rec-%03d", i),
						mkReadRPC(idStr, "2026-12-28"),
						[]byte("own-"+idStr),
						recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond),
						models.LifetimeSession,
					))
				}
				mm := setupGenericBareReceiptEnv(t, recTS, liveNow, pool, openTest)
				live := mkReadRPC("1500001", "2026-12-29")

				// 1 caller MUST answer and list consumed-rec-000 in GetConsumedMocks.
				ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
				if err1 != nil || !ok1 || decodeGenericRespData(t, resp1) != "own-1500001" {
					t.Fatalf("1 caller MUST answer own-1500001, got ok=%v err=%v resp=%q", ok1, err1, decodeGenericRespData(t, resp1))
				}
				if !hasConsumed(mm, "consumed-rec-000") {
					t.Fatalf("1 caller: answered recording consumed-rec-000 missing from GetConsumedMocks (%d entries)", len(mm.GetConsumedMocks()))
				}

				// 200 concurrent callers on a fresh store MUST all answer and list consumed-rec-000.
				mm2 := setupGenericBareReceiptEnv(t, recTS, liveNow, pool, openTest)
				const callers = 200
				var okCnt atomic.Int64
				var wrongCnt atomic.Int64
				var wg sync.WaitGroup
				wg.Add(callers)
				for i := 0; i < callers; i++ {
					go func() {
						defer wg.Done()
						ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm2)
						if err != nil || !ok {
							return
						}
						if decodeGenericRespData(t, resp) != "own-1500001" {
							wrongCnt.Add(1)
							return
						}
						okCnt.Add(1)
					}()
				}
				wg.Wait()
				if okCnt.Load() != callers || wrongCnt.Load() != 0 {
					t.Fatalf("200 callers: ok=%d/%d wrong=%d", okCnt.Load(), callers, wrongCnt.Load())
				}
				if !hasConsumed(mm2, "consumed-rec-000") {
					t.Fatalf("200 callers: answered recording consumed-rec-000 missing from GetConsumedMocks (%d entries)", len(mm2.GetConsumedMocks()))
				}
			})
		}
	}

	// Generic text read served via outsideRuleASecondLook on a small (<16) set
	// after the first test MUST also be marked in GetConsumedMocks.
	t.Run("generic_text_small_4/between_tests", func(t *testing.T) {
		pool := make([]*models.Mock, 0, 4)
		for i := 0; i < 4; i++ {
			idStr := fmt.Sprintf("%d", 1500001+i)
			pool = append(pool, mkGenericPauseTextMock(
				fmt.Sprintf("gen-consumed-%03d", i),
				fmt.Sprintf("GET item %s 2026-12-28\n", idStr),
				"item-"+idStr+"\n",
				recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond),
				nil,
			))
		}
		mm := setupGenericBareReceiptEnv(t, recTS, liveNow, pool, false)
		live := []byte("GET item 1500001 2026-12-29\n")
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
		if err != nil || !ok || decodeGenericRespData(t, resp) != "item-1500001\n" {
			t.Fatalf("generic text small between-tests call 1 MUST answer item-1500001, got ok=%v err=%v resp=%q", ok, err, decodeGenericRespData(t, resp))
		}
		// Second call MUST still repeat the kept recording, and GetConsumedMocks
		// MUST include gen-consumed-000.
		ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
		if err2 != nil || !ok2 || decodeGenericRespData(t, resp2) != "item-1500001\n" {
			t.Fatalf("generic text small between-tests call 2 MUST repeat item-1500001, got ok=%v err=%v resp=%q", ok2, err2, decodeGenericRespData(t, resp2))
		}
		if !hasConsumed(mm, "gen-consumed-000") {
			t.Fatalf("generic text small between-tests: gen-consumed-000 missing from GetConsumedMocks (%d entries)", len(mm.GetConsumedMocks()))
		}
	})
}

// TestSQLServer_EverydayCell_TwoWindows_OpenTest_NoPauseOrT1Leak verifies
// INBOX 17:10 #2 / 16:58 #3 / 17:05: with Test 1 closed (own T1 rows), Pause 1
// (small 1 row or big 300 rows), and Test 2 open (7 own reads T2_R + 3 own
// writes T2_W), 8 live reads with new UUID + today (both L=0 no list and L=1
// JSON list) serve Test 2's 7 own rows first and call 8 repeats a T2_R row
// (or refuses) -- NEVER leaking PAUSE_R(1500001) or T1_R -- while a recorded
// pause UUID still returns its own PAUSE_R row.
func TestSQLServer_EverydayCell_TwoWindows_OpenTest_NoPauseOrT1Leak(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)

	mkRead := func(id, day string, withList bool) []byte {
		if !withList {
			return buildTDSPauseRPC(
				"SELECT value FROM own WHERE id = @p1 AND day = @p2",
				"@p1 nvarchar(4000),@p2 nvarchar(4000)",
				[]string{"@p1", "@p2"},
				[]string{id, day},
			)
		}
		var lb strings.Builder
		lb.WriteString(`{"id":`)
		fmt.Fprintf(&lb, "%q", id)
		lb.WriteString(`,"items":[`)
		for j := 0; j < 20; j++ {
			if j > 0 {
				lb.WriteByte(',')
			}
			fmt.Fprintf(&lb, `{"sku":"sku-%02d","qty":%d}`, j, (j%5)+1)
		}
		lb.WriteString(`]}`)
		payload := lb.String()
		return buildTDSPauseRPC(
			"SELECT value FROM own WHERE day = @p1 AND payload = @p2",
			"@p1 nvarchar(4000),@p2 nvarchar(4000)",
			[]string{"@p1", "@p2"},
			[]string{day, payload},
		)
	}
	mkUUID := func(prefix string, n int) string {
		return fmt.Sprintf("%s-5e6f-4a7b-8c9d-%012x", prefix, 0x102030400000+n)
	}

	for _, pauseN := range []int{1, 300} {
		sizeTag := "small"
		if pauseN > 16 {
			sizeTag = "big"
		}
		for _, withList := range []bool{false, true} {
			listTag := "L0"
			if withList {
				listTag = "L1"
			}
			t.Run(fmt.Sprintf("%s_%d/%s", sizeTag, pauseN, listTag), func(t *testing.T) {
				t1Own := make([]*models.Mock, 0, 3)
				for i := 0; i < 3; i++ {
					m := mkFinalReviewBinMock(
						fmt.Sprintf("t1-r-%d", i),
						mkRead(mkUUID("11111111", i), "2026-12-27", withList),
						[]byte(fmt.Sprintf("T1_R_%d", i)),
						recTS.Add(11*time.Second+time.Duration(i)*100*time.Millisecond),
						models.LifetimePerTest,
					)
					m.TestModeInfo.IsFiltered = true
					t1Own = append(t1Own, m)
				}
				pauseMocks := make([]*models.Mock, 0, pauseN)
				pauseNames := make([]string, 0, pauseN)
				for i := 0; i < pauseN; i++ {
					nm := fmt.Sprintf("pause-r-%03d", i)
					pauseMocks = append(pauseMocks, mkFinalReviewBinMock(
						nm,
						mkRead(mkUUID("55555555", i), "2026-12-27", withList),
						[]byte(fmt.Sprintf("PAUSE_R_%d", 1500001+i)),
						recTS.Add(21*time.Second+time.Duration(i)*10*time.Millisecond),
						models.LifetimeSession,
					))
					pauseNames = append(pauseNames, nm)
				}
				t2Own := make([]*models.Mock, 0, 7)
				for i := 0; i < 7; i++ {
					m := mkFinalReviewBinMock(
						fmt.Sprintf("t2-r-%d", i),
						mkRead(mkUUID("22222222", i), "2026-12-27", withList),
						[]byte(fmt.Sprintf("T2_R_%d", i)),
						recTS.Add(31*time.Second+time.Duration(i)*100*time.Millisecond),
						models.LifetimePerTest,
					)
					m.TestModeInfo.IsFiltered = true
					t2Own = append(t2Own, m)
				}

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
				all := make([]*models.Mock, 0, len(t1Own)+len(t2Own)+len(pauseMocks))
				all = append(all, t1Own...)
				all = append(all, t2Own...)
				all = append(all, pauseMocks...)
				seedRecordedAllForTest(mm, all)
				filtered := append(append([]*models.Mock(nil), t1Own...), t2Own...)
				mm.SetMocksWithWindow(filtered, pauseMocks, models.BaseTime, liveNow.Add(time.Hour))
				mm.ServeExactTest("test-1", t1Own)
				mm.ServeExactBackground(models.RecordedWithS12Routing, pauseNames, nil)
				mm.ServeExactTest("test-2", t2Own)

				t2Served := 0
				for call := 0; call < 8; call++ {
					pkt := mkRead(mkUUID("99999999", call), "2026-12-28", withList)
					ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{pkt}, mm)
					if err != nil {
						t.Fatalf("call %d err: %v", call+1, err)
					}
					if !ok {
						if call < 7 {
							t.Fatalf("call %d/8: expected own T2_R answer, got refused", call+1)
						}
						continue
					}
					got := decodeGenericRespData(t, resp)
					if strings.HasPrefix(got, "PAUSE_R_") || strings.HasPrefix(got, "T1_R_") {
						t.Fatalf("call %d/8 LEAKED foreign row %q (must be T2_R or refused)", call+1, got)
					}
					if !strings.HasPrefix(got, "T2_R_") {
						t.Fatalf("call %d/8 unexpected resp %q", call+1, got)
					}
					t2Served++
				}
				if t2Served < 7 {
					t.Fatalf("expected at least 7 T2_R answers, got %d", t2Served)
				}

				// Recorded pause UUID sent while Test 2 is open MUST still get its own PAUSE_R row (L=0).
				if !withList {
					recPausePkt := mkRead(mkUUID("55555555", 0), "2026-12-28", false)
					ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{recPausePkt}, mm)
					if err != nil || !ok || decodeGenericRespData(t, resp) != "PAUSE_R_1500001" {
						t.Fatalf("recorded pause UUID MUST return PAUSE_R_1500001, got ok=%v err=%v resp=%q", ok, err, decodeGenericRespData(t, resp))
					}
				} else if pauseN == 300 {
					// INBOX 17:14 #3: 300 recordings, list, recorded id at place 150,
					// test open, 200 callers MUST return PAUSE_R_1500151 (never capped at 64).
					rec150Pkt := mkRead(mkUUID("55555555", 150), "2026-12-28", true)
					const callers = 200
					var ok150 atomic.Int64
					var wrong150 atomic.Int64
					var wg sync.WaitGroup
					wg.Add(callers)
					for c := 0; c < callers; c++ {
						go func() {
							defer wg.Done()
							ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{rec150Pkt}, mm)
							if err != nil || !ok {
								return
							}
							if decodeGenericRespData(t, resp) != "PAUSE_R_1500151" {
								wrong150.Add(1)
								return
							}
							ok150.Add(1)
						}()
					}
					wg.Wait()
					if ok150.Load() != callers || wrong150.Load() != 0 {
						t.Fatalf("INBOX 17:14#3 recorded list at pos 150 (200c): ok=%d/%d wrong=%d", ok150.Load(), callers, wrong150.Load())
					}
				}
			})
		}
	}
}

// TestGeneric_EverydayCell_BigSet_OpenTest_DataBearingWritesRefuseAfterOwn
// verifies INBOX 17:11 #4: on a big (>256) Generic set with Test 2 open (3 own
// data-bearing writes T2_W + 300 outside data-bearing writes OUTSIDE_W), 10
// calls with new UUID + today serve Test 2's 3 own writes and REFUSE the
// remaining 7 calls -- never leaking OUTSIDE_W (matching small-set parity).
func TestGeneric_EverydayCell_BigSet_OpenTest_DataBearingWritesRefuseAfterOwn(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)

	mkUUID := func(prefix string, n int) string {
		return fmt.Sprintf("%s-5e6f-4a7b-8c9d-%012x", prefix, 0x203040500000+n)
	}
	mkWrite := func(id, day string, withList bool) string {
		if !withList {
			return fmt.Sprintf("WRITE own %s %s\n", id, day)
		}
		return fmt.Sprintf("WRITE own %s %s items=sku-00:1,sku-01:2\n", id, day)
	}

	for _, withList := range []bool{false, true} {
		listTag := "L0"
		if withList {
			listTag = "L1"
		}
		t.Run("big_300/"+listTag, func(t *testing.T) {
			t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), recTS.Add(11*time.Second), models.LifetimePerTest)
			t1Own.TestModeInfo.IsFiltered = true

			const outN = 300
			outMocks := make([]*models.Mock, 0, outN)
			outNames := make([]string, 0, outN)
			for i := 0; i < outN; i++ {
				id := mkUUID("66666666", i)
				nm := fmt.Sprintf("outside-w-%03d", i)
				outMocks = append(outMocks, mkGenericPauseTextMock(
					nm,
					mkWrite(id, "2026-12-27", withList),
					"wrote-"+id+"\n",
					recTS.Add(21*time.Second+time.Duration(i)*10*time.Millisecond),
					nil,
				))
				outNames = append(outNames, nm)
			}

			t2Own := make([]*models.Mock, 0, 3)
			for i := 0; i < 3; i++ {
				id := mkUUID("77777777", i)
				m := mkGenericPauseTextMock(
					fmt.Sprintf("t2-w-%d", i),
					mkWrite(id, "2026-12-27", withList),
					"T2_W_"+id+"\n",
					recTS.Add(31*time.Second+time.Duration(i)*100*time.Millisecond),
					nil,
				)
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				m.TestModeInfo.IsFiltered = true
				t2Own = append(t2Own, m)
			}

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
			all := make([]*models.Mock, 0, 1+len(t2Own)+len(outMocks))
			all = append(all, t1Own)
			all = append(all, t2Own...)
			all = append(all, outMocks...)
			seedRecordedAllForTest(mm, all)
			filtered := append([]*models.Mock{t1Own}, t2Own...)
			mm.SetMocksWithWindow(filtered, outMocks, models.BaseTime, liveNow.Add(time.Hour))
			mm.ServeExactTest("test-1", []*models.Mock{t1Own})
			mm.ServeExactBackground(models.RecordedWithS12Routing, outNames, nil)
			mm.ServeExactTest("test-2", t2Own)

			t2Served := 0
			refused := 0
			for call := 0; call < 10; call++ {
				req := []byte(mkWrite(mkUUID("88888888", call), "2026-12-28", withList))
				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm)
				if err != nil {
					t.Fatalf("call %d err: %v", call+1, err)
				}
				if !ok {
					refused++
					continue
				}
				got := decodeGenericRespData(t, resp)
				if !strings.HasPrefix(got, "T2_W_") {
					t.Fatalf("call %d/10 LEAKED outside write row %q (must refuse after 3 T2_W)", call+1, got)
				}
				t2Served++
			}
			if t2Served != 3 || refused != 7 {
				t.Fatalf("Generic big-set open writes: t2Served=%d refused=%d, want 3/7", t2Served, refused)
			}
		})
	}
}

// TestSQLServer_OpenTest_JSONParamMovedTimestamp_C17C18_1And200Callers verifies
// that a SQL Server sp_executesql read whose JSON parameter differs only by a
// moved timestamp (ISO-8601 or Unix epoch) is NOT falsely refused by the
// undated-JSON fast-refuse shortcut, serving c-17's exact row for both 1 caller
// and 200 concurrent callers across small (2) and big (300) pause pools while
// keeping undated 20-element JSON list refusals O(1) under 200 callers.
func TestSQLServer_OpenTest_JSONParamMovedTimestamp_C17C18_1And200Callers(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 27, 10, 0, 21, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)

	mkJobRPC := func(payload string) []byte {
		return buildTDSPauseRPC(
			"SELECT value FROM jobs WHERE payload = @p1",
			"@p1 nvarchar(4000)",
			[]string{"@p1"},
			[]string{payload},
		)
	}

	runC17Case := func(t *testing.T, poolSize int, mkPayload func(cust string, live bool) []byte) {
		t.Helper()
		t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), recTS.Add(11*time.Second), models.LifetimePerTest)
		t1Own.TestModeInfo.IsFiltered = true
		t2Own := mkFinalReviewBinMock("t2-own", []byte("GET /t2"), []byte("t2"), recTS.Add(31*time.Second), models.LifetimePerTest)
		t2Own.TestModeInfo.IsFiltered = true

		pauseMocks := make([]*models.Mock, 0, poolSize)
		pauseNames := make([]string, 0, poolSize)
		for i := 0; i < poolSize; i++ {
			cust := fmt.Sprintf("c-%d", 17+i)
			nm := fmt.Sprintf("pause-job-%03d", i)
			pauseMocks = append(pauseMocks, mkFinalReviewBinMock(
				nm,
				mkPayload(cust, false),
				[]byte("row-"+cust),
				recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond),
				models.LifetimeSession,
			))
			pauseNames = append(pauseNames, nm)
		}

		setupStore := func() *proxy.MockManager {
			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
			all := append([]*models.Mock{t1Own, t2Own}, pauseMocks...)
			seedRecordedAllForTest(mm, all)
			mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, pauseMocks, models.BaseTime, liveNow.Add(time.Hour))
			mm.ServeExactTest("test-1", []*models.Mock{t1Own})
			mm.ServeExactBackground(models.RecordedWithS12Routing, pauseNames, nil)
			mm.ServeExactTest("test-2", []*models.Mock{t2Own})
			return mm
		}

		livePkt := mkPayload("c-17", true)

		// 1 caller check (timed).
		mm1 := setupStore()
		t0 := time.Now()
		ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{livePkt}, mm1)
		d1 := time.Since(t0)
		if err1 != nil || !ok1 || decodeGenericRespData(t, resp1) != "row-c-17" {
			t.Fatalf("1 caller: got ok=%v err=%v resp=%q (want row-c-17)", ok1, err1, decodeGenericRespData(t, resp1))
		}

		// 200 concurrent callers check (timed).
		mm200 := setupStore()
		const callers = 200
		var okCnt atomic.Int64
		var wrongCnt atomic.Int64
		var wg sync.WaitGroup
		wg.Add(callers)
		t200 := time.Now()
		for c := 0; c < callers; c++ {
			go func() {
				defer wg.Done()
				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{livePkt}, mm200)
				if err != nil || !ok {
					return
				}
				if decodeGenericRespData(t, resp) != "row-c-17" {
					wrongCnt.Add(1)
					return
				}
				okCnt.Add(1)
			}()
		}
		wg.Wait()
		d200 := time.Since(t200)
		t.Logf("pool=%d: 1-caller=%v 200-callers=%v ok=%d/%d wrong=%d", poolSize, d1, d200, okCnt.Load(), callers, wrongCnt.Load())
		if okCnt.Load() != callers || wrongCnt.Load() != 0 {
			t.Fatalf("200 callers: ok=%d/%d wrong=%d", okCnt.Load(), callers, wrongCnt.Load())
		}
	}

	isoPayload := func(cust string, live bool) []byte {
		ts := "2026-12-27T10:00:21Z"
		if live {
			ts = "2026-12-28T10:00:21Z"
		}
		return mkJobRPC(fmt.Sprintf(`{"customer":%q,"since":%q}`, cust, ts))
	}
	epochPayload := func(cust string, live bool) []byte {
		ts := recTS.Unix()
		if live {
			ts = liveNow.Unix()
		}
		return mkJobRPC(fmt.Sprintf(`{"customer":%q,"since_epoch":%d}`, cust, ts))
	}
	jacksonArrayPayload := func(cust string, live bool) []byte {
		day := 27
		if live {
			day = 28
		}
		return mkJobRPC(fmt.Sprintf(`{"customer":%q,"since":[2026,12,%d,10,0,21]}`, cust, day))
	}
	compact14Payload := func(cust string, live bool) []byte {
		ts := "20261227100021"
		if live {
			ts = "20261228100021"
		}
		return mkJobRPC(fmt.Sprintf(`{"customer":%q,"since":%q}`, cust, ts))
	}
	localeSlashPayload := func(cust string, live bool) []byte {
		ts := "1/6/2026"
		if live {
			ts = "1/7/2026"
		}
		return mkJobRPC(fmt.Sprintf(`{"customer":%q,"since":%q}`, cust, ts))
	}
	dated20ItemsPayload := func(cust string, live bool) []byte {
		ts := "2026-12-27T10:00:21Z"
		if live {
			ts = "2026-12-28T10:00:21Z"
		}
		var lb strings.Builder
		fmt.Fprintf(&lb, `{"customer":%q,"createdAt":%q,"items":[`, cust, ts)
		for j := 0; j < 20; j++ {
			if j > 0 {
				lb.WriteByte(',')
			}
			fmt.Fprintf(&lb, `{"sku":"sku-%02d","qty":%d}`, j, (j%5)+1)
		}
		lb.WriteString(`]}`)
		return mkJobRPC(lb.String())
	}

	t.Run("iso_small_2", func(t *testing.T) {
		runC17Case(t, 2, isoPayload)
	})
	t.Run("iso_big_300", func(t *testing.T) {
		runC17Case(t, 300, isoPayload)
	})
	t.Run("epoch_small_2", func(t *testing.T) {
		runC17Case(t, 2, epochPayload)
	})
	t.Run("jackson_array_small_2", func(t *testing.T) {
		runC17Case(t, 2, jacksonArrayPayload)
	})
	t.Run("compact14_small_2", func(t *testing.T) {
		runC17Case(t, 2, compact14Payload)
	})
	t.Run("dated_20items_small_2", func(t *testing.T) {
		runC17Case(t, 2, dated20ItemsPayload)
	})
	t.Run("dated_20items_big_300", func(t *testing.T) {
		runC17Case(t, 300, dated20ItemsPayload)
	})

	// Question 17 (fast-path == full-path parity) + Question 20 (c-18 still
	// answers after c-17): run every JSON form (ISO, epoch, Jackson number
	// array, compact 14-digit yyyyMMddHHmmss, locale M/D/YYYY, reordered-key
	// undated JSON, and undated 20-element list new-UUID refusal) with
	// SetOutsideRuleABypassFastPathForTest(false) and (true) and verify exact
	// agreement on ok, response body, and consumed mock names.
	t.Run("fast_equals_full_parity_all_json_forms", func(t *testing.T) {
		type parityCase struct {
			name         string
			recTime      time.Time
			liveTime     time.Time
			mkRec        func(cust string) []byte
			liveCall1    []byte
			liveCall2    []byte
			wantOK1      bool
			wantResp1    string
			wantOK2      bool
			wantResp2    string
			wantConsumed []string
		}
		localeRec := time.Date(2026, 1, 6, 10, 0, 21, 0, time.UTC)
		localeLive := time.Date(2026, 1, 7, 10, 0, 21, 0, time.UTC)
		cases := []parityCase{
			{
				name:         "iso",
				recTime:      recTS,
				liveTime:     liveNow,
				mkRec:        func(c string) []byte { return isoPayload(c, false) },
				liveCall1:    isoPayload("c-17", true),
				liveCall2:    isoPayload("c-18", true),
				wantOK1:      true,
				wantResp1:    "row-c-17",
				wantOK2:      true,
				wantResp2:    "row-c-18",
				wantConsumed: []string{"pause-job-000", "pause-job-001"},
			},
			{
				name:         "epoch",
				recTime:      recTS,
				liveTime:     liveNow,
				mkRec:        func(c string) []byte { return epochPayload(c, false) },
				liveCall1:    epochPayload("c-17", true),
				liveCall2:    epochPayload("c-18", true),
				wantOK1:      true,
				wantResp1:    "row-c-17",
				wantOK2:      true,
				wantResp2:    "row-c-18",
				wantConsumed: []string{"pause-job-000", "pause-job-001"},
			},
			{
				name:         "jackson_array",
				recTime:      recTS,
				liveTime:     liveNow,
				mkRec:        func(c string) []byte { return jacksonArrayPayload(c, false) },
				liveCall1:    jacksonArrayPayload("c-17", true),
				liveCall2:    jacksonArrayPayload("c-18", true),
				wantOK1:      true,
				wantResp1:    "row-c-17",
				wantOK2:      true,
				wantResp2:    "row-c-18",
				wantConsumed: []string{"pause-job-000", "pause-job-001"},
			},
			{
				name:         "compact14",
				recTime:      recTS,
				liveTime:     liveNow,
				mkRec:        func(c string) []byte { return compact14Payload(c, false) },
				liveCall1:    compact14Payload("c-17", true),
				liveCall2:    compact14Payload("c-18", true),
				wantOK1:      true,
				wantResp1:    "row-c-17",
				wantOK2:      true,
				wantResp2:    "row-c-18",
				wantConsumed: []string{"pause-job-000", "pause-job-001"},
			},
			{
				name:         "locale_slash_1_7_2026",
				recTime:      localeRec,
				liveTime:     localeLive,
				mkRec:        func(c string) []byte { return localeSlashPayload(c, false) },
				liveCall1:    localeSlashPayload("c-17", true),
				liveCall2:    localeSlashPayload("c-18", true),
				wantOK1:      true,
				wantResp1:    "row-c-17",
				wantOK2:      true,
				wantResp2:    "row-c-18",
				wantConsumed: []string{"pause-job-000", "pause-job-001"},
			},
			{
				name:         "reordered_keys_undated",
				recTime:      recTS,
				liveTime:     liveNow,
				mkRec:        func(c string) []byte { return mkJobRPC(fmt.Sprintf(`{"customer":%q,"tier":"gold"}`, c)) },
				liveCall1:    mkJobRPC(`{"tier":"gold","customer":"c-17"}`),
				liveCall2:    mkJobRPC(`{"tier":"gold","customer":"c-18"}`),
				wantOK1:      true,
				wantResp1:    "row-c-17",
				wantOK2:      true,
				wantResp2:    "row-c-18",
				wantConsumed: []string{"pause-job-000", "pause-job-001"},
			},
			{
				name:     "undated_unknown_refuses",
				recTime:  recTS,
				liveTime: liveNow,
				mkRec: func(c string) []byte {
					return mkJobRPC(fmt.Sprintf(`{"customer":%q,"items":[{"sku":"sku-00","qty":1}]}`, c))
				},
				liveCall1:    mkJobRPC(`{"customer":"c-999","items":[{"sku":"sku-00","qty":1}]}`),
				liveCall2:    mkJobRPC(`{"customer":"c-18","items":[{"sku":"sku-00","qty":1}]}`),
				wantOK1:      false,
				wantOK2:      true,
				wantResp2:    "row-c-18",
				wantConsumed: []string{"pause-job-001"},
			},
			{
				name:     "reordered_list_3items",
				recTime:  recTS,
				liveTime: liveNow,
				mkRec: func(c string) []byte {
					return mkJobRPC(fmt.Sprintf(`{"customer":%q,"skus":["%s-a","%s-b","%s-c"]}`, c, c, c, c))
				},
				liveCall1:    mkJobRPC(`{"customer":"c-17","skus":["c-17-c","c-17-a","c-17-b"]}`),
				liveCall2:    mkJobRPC(`{"customer":"c-18","skus":["c-18-b","c-18-c","c-18-a"]}`),
				wantOK1:      true,
				wantResp1:    "row-c-17",
				wantOK2:      true,
				wantResp2:    "row-c-18",
				wantConsumed: []string{"pause-job-000", "pause-job-001"},
			},
			{
				name:     "reordered_list_600items_openjson",
				recTime:  recTS,
				liveTime: liveNow,
				mkRec: func(c string) []byte {
					var b strings.Builder
					b.WriteByte('[')
					for j := 0; j < 600; j++ {
						if j > 0 {
							b.WriteByte(',')
						}
						fmt.Fprintf(&b, `"%s-sku-%03d"`, c, j)
					}
					b.WriteByte(']')
					return mkJobRPC(b.String())
				},
				liveCall1: func() []byte {
					var b strings.Builder
					b.WriteByte('[')
					for j := 599; j >= 0; j-- {
						if j < 599 {
							b.WriteByte(',')
						}
						fmt.Fprintf(&b, `"c-17-sku-%03d"`, j)
					}
					b.WriteByte(']')
					return mkJobRPC(b.String())
				}(),
				liveCall2: func() []byte {
					var b strings.Builder
					b.WriteByte('[')
					for j := 0; j < 600; j++ {
						idx := (j + 137) % 600
						if j > 0 {
							b.WriteByte(',')
						}
						fmt.Fprintf(&b, `"c-18-sku-%03d"`, idx)
					}
					b.WriteByte(']')
					return mkJobRPC(b.String())
				}(),
				wantOK1:      true,
				wantResp1:    "row-c-17",
				wantOK2:      true,
				wantResp2:    "row-c-18",
				wantConsumed: []string{"pause-job-000", "pause-job-001"},
			},
			{
				name:     "numeric_1_vs_1_0_undated",
				recTime:  recTS,
				liveTime: liveNow,
				mkRec: func(c string) []byte {
					return mkJobRPC(fmt.Sprintf(`{"customer":%q,"qty":1}`, c))
				},
				liveCall1:    mkJobRPC(`{"customer":"c-17","qty":1.0}`),
				liveCall2:    mkJobRPC(`{"customer":"c-18","qty":1}`),
				wantOK1:      false,
				wantOK2:      true,
				wantResp2:    "row-c-18",
				wantConsumed: []string{"pause-job-001"},
			},
			{
				name:     "nested_json_string_jackson_date",
				recTime:  recTS,
				liveTime: liveNow,
				mkRec: func(c string) []byte {
					return mkJobRPC(fmt.Sprintf(`{"customer":%q,"meta":"{\"since\":[2026,12,27,10,0,21]}"}`, c))
				},
				liveCall1:    mkJobRPC(`{"customer":"c-17","meta":"{\"since\":[2026,12,28,10,0,21]}"}`),
				liveCall2:    mkJobRPC(`{"customer":"c-18","meta":"{\"since\":[2026,12,27,10,0,21]}"}`),
				wantOK1:      false,
				wantOK2:      true,
				wantResp2:    "row-c-18",
				wantConsumed: []string{"pause-job-001"},
			},
		}

		for _, pc := range cases {
			t.Run(pc.name, func(t *testing.T) {
				type runRes struct {
					ok1, ok1b, ok2 bool
					resp1          string
					resp1b         string
					resp2          string
					consumed       string
				}
				execMode := func(bypass bool) runRes {
					prev := generic.SetOutsideRuleABypassFastPathForTest(bypass)
					defer generic.SetOutsideRuleABypassFastPathForTest(prev)

					t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), pc.recTime.Add(11*time.Second), models.LifetimePerTest)
					t1Own.TestModeInfo.IsFiltered = true
					t2Own := mkFinalReviewBinMock("t2-own", []byte("GET /t2"), []byte("t2"), pc.recTime.Add(31*time.Second), models.LifetimePerTest)
					t2Own.TestModeInfo.IsFiltered = true
					pauseMocks := make([]*models.Mock, 0, 2)
					pauseNames := make([]string, 0, 2)
					for i, cust := range []string{"c-17", "c-18"} {
						nm := fmt.Sprintf("pause-job-%03d", i)
						pauseMocks = append(pauseMocks, mkFinalReviewBinMock(
							nm,
							pc.mkRec(cust),
							[]byte("row-"+cust),
							pc.recTime.Add(21*time.Second+time.Duration(i)*time.Millisecond),
							models.LifetimeSession,
						))
						pauseNames = append(pauseNames, nm)
					}
					mm := proxy.NewMockManager(nil, nil, logger)
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return pc.liveTime, true })
					seedGenericPauseSchedule(mm, pc.recTime, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
					seedRecordedAllForTest(mm, append([]*models.Mock{t1Own, t2Own}, pauseMocks...))
					mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, pauseMocks, models.BaseTime, pc.liveTime.Add(time.Hour))
					mm.ServeExactTest("test-1", []*models.Mock{t1Own})
					mm.ServeExactBackground(models.RecordedWithS12Routing, pauseNames, nil)
					mm.ServeExactTest("test-2", []*models.Mock{t2Own})

					// A, A, B sequence (Question 20): call1 twice, then call2.
					ok1, r1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{pc.liveCall1}, mm)
					if err1 != nil {
						t.Fatalf("bypass=%v call1a err: %v", bypass, err1)
					}
					ok1b, r1b, err1b := generic.FuzzyMatchForTest(ctx, logger, [][]byte{pc.liveCall1}, mm)
					if err1b != nil {
						t.Fatalf("bypass=%v call1b err: %v", bypass, err1b)
					}
					ok2, r2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{pc.liveCall2}, mm)
					if err2 != nil {
						t.Fatalf("bypass=%v call2 err: %v", bypass, err2)
					}
					var names []string
					for _, st := range mm.GetConsumedMocks() {
						names = append(names, st.Name)
					}
					sort.Strings(names)
					return runRes{
						ok1:      ok1,
						ok1b:     ok1b,
						ok2:      ok2,
						resp1:    decodeGenericRespData(t, r1),
						resp1b:   decodeGenericRespData(t, r1b),
						resp2:    decodeGenericRespData(t, r2),
						consumed: strings.Join(names, ","),
					}
				}
				fast := execMode(false)
				full := execMode(true)
				if fast != full {
					t.Fatalf("fast != full mismatch: fast=%+v full=%+v", fast, full)
				}
				if fast.ok1 != pc.wantOK1 || (pc.wantOK1 && fast.resp1 != pc.wantResp1) {
					t.Fatalf("call1a: got ok=%v resp=%q, want ok=%v resp=%q", fast.ok1, fast.resp1, pc.wantOK1, pc.wantResp1)
				}
				if fast.ok1b != pc.wantOK1 || (pc.wantOK1 && fast.resp1b != pc.wantResp1) {
					t.Fatalf("call1b: got ok=%v resp=%q, want ok=%v resp=%q", fast.ok1b, fast.resp1b, pc.wantOK1, pc.wantResp1)
				}
				if fast.ok2 != pc.wantOK2 || (pc.wantOK2 && fast.resp2 != pc.wantResp2) {
					t.Fatalf("call2: got ok=%v resp=%q, want ok=%v resp=%q", fast.ok2, fast.resp2, pc.wantOK2, pc.wantResp2)
				}
				wantCons := append([]string(nil), pc.wantConsumed...)
				sort.Strings(wantCons)
				if fast.consumed != strings.Join(wantCons, ",") {
					t.Fatalf("consumed: got %q, want %q", fast.consumed, strings.Join(wantCons, ","))
				}
			})
		}
	})

	// Undated 20-element JSON list with a new UUID MUST still fast-refuse in
	// O(1) under 200 concurrent callers across a 300-row pause pool.
	t.Run("reordered_list_pool_20", func(t *testing.T) {
		type runRes struct {
			ok1, ok1b, ok2 bool
			resp1          string
			resp1b         string
			resp2          string
			consumed       string
		}
		execMode := func(bypass bool) runRes {
			prev := generic.SetOutsideRuleABypassFastPathForTest(bypass)
			defer generic.SetOutsideRuleABypassFastPathForTest(prev)

			t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), recTS.Add(11*time.Second), models.LifetimePerTest)
			t1Own.TestModeInfo.IsFiltered = true
			t2Own := mkFinalReviewBinMock("t2-own", []byte("GET /t2"), []byte("t2"), recTS.Add(31*time.Second), models.LifetimePerTest)
			t2Own.TestModeInfo.IsFiltered = true

			pauseMocks := make([]*models.Mock, 0, 20)
			pauseNames := make([]string, 0, 20)
			for i := 0; i < 20; i++ {
				cust := fmt.Sprintf("c-%02d", i)
				nm := fmt.Sprintf("pause-job-%03d", i)
				rec := mkJobRPC(fmt.Sprintf(`{"customer":%q,"skus":["%s-a","%s-b","%s-c"]}`, cust, cust, cust, cust))
				pauseMocks = append(pauseMocks, mkFinalReviewBinMock(
					nm,
					rec,
					[]byte("row-"+cust),
					recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond),
					models.LifetimeSession,
				))
				pauseNames = append(pauseNames, nm)
			}
			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
			seedRecordedAllForTest(mm, append([]*models.Mock{t1Own, t2Own}, pauseMocks...))
			mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, pauseMocks, models.BaseTime, liveNow.Add(time.Hour))
			mm.ServeExactTest("test-1", []*models.Mock{t1Own})
			mm.ServeExactBackground(models.RecordedWithS12Routing, pauseNames, nil)
			mm.ServeExactTest("test-2", []*models.Mock{t2Own})

			live17 := mkJobRPC(`{"customer":"c-17","skus":["c-17-c","c-17-a","c-17-b"]}`)
			live18 := mkJobRPC(`{"customer":"c-18","skus":["c-18-b","c-18-c","c-18-a"]}`)
			ok1, r1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live17}, mm)
			if err1 != nil {
				t.Fatalf("bypass=%v call1a err: %v", bypass, err1)
			}
			ok1b, r1b, err1b := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live17}, mm)
			if err1b != nil {
				t.Fatalf("bypass=%v call1b err: %v", bypass, err1b)
			}
			ok2, r2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live18}, mm)
			if err2 != nil {
				t.Fatalf("bypass=%v call2 err: %v", bypass, err2)
			}
			var names []string
			for _, st := range mm.GetConsumedMocks() {
				names = append(names, st.Name)
			}
			sort.Strings(names)
			return runRes{
				ok1:      ok1,
				ok1b:     ok1b,
				ok2:      ok2,
				resp1:    decodeGenericRespData(t, r1),
				resp1b:   decodeGenericRespData(t, r1b),
				resp2:    decodeGenericRespData(t, r2),
				consumed: strings.Join(names, ","),
			}
		}
		fast := execMode(false)
		full := execMode(true)
		if fast != full {
			t.Fatalf("pool=20 fast != full: fast=%+v full=%+v", fast, full)
		}
		if !fast.ok1 || fast.resp1 != "row-c-17" || !fast.ok1b || fast.resp1b != "row-c-17" {
			t.Fatalf("pool=20 call1a/1b mismatch: %+v", fast)
		}
		if !fast.ok2 || fast.resp2 != "row-c-18" {
			t.Fatalf("pool=20 call2 mismatch: %+v", fast)
		}
		if fast.consumed != "pause-job-017,pause-job-018" {
			t.Fatalf("pool=20 consumed=%q, want pause-job-017,pause-job-018", fast.consumed)
		}
	})

	// Undated 20-element JSON list with a new UUID MUST still fast-refuse in
	// O(1) under 200 concurrent callers across a 300-row pause pool.
	t.Run("undated_json_list_fast_refuse_300_200c", func(t *testing.T) {
		t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), recTS.Add(11*time.Second), models.LifetimePerTest)
		t1Own.TestModeInfo.IsFiltered = true
		t2Own := mkFinalReviewBinMock("t2-own", []byte("GET /t2"), []byte("t2"), recTS.Add(31*time.Second), models.LifetimePerTest)
		t2Own.TestModeInfo.IsFiltered = true
		mkList := func(id, day string) []byte {
			var lb strings.Builder
			lb.WriteString(`{"id":`)
			fmt.Fprintf(&lb, "%q", id)
			lb.WriteString(`,"items":[`)
			for j := 0; j < 20; j++ {
				if j > 0 {
					lb.WriteByte(',')
				}
				fmt.Fprintf(&lb, `{"sku":"sku-%02d","qty":%d}`, j, (j%5)+1)
			}
			lb.WriteString(`]}`)
			return buildTDSPauseRPC(
				"SELECT value FROM own WHERE day = @p1 AND payload = @p2",
				"@p1 nvarchar(4000),@p2 nvarchar(4000)",
				[]string{"@p1", "@p2"},
				[]string{day, lb.String()},
			)
		}
		const n = 300
		pauseMocks := make([]*models.Mock, 0, n)
		pauseNames := make([]string, 0, n)
		for i := 0; i < n; i++ {
			nm := fmt.Sprintf("pause-list-%03d", i)
			uid := fmt.Sprintf("55555555-5e6f-4a7b-8c9d-%012x", 0x102030400000+i)
			pauseMocks = append(pauseMocks, mkFinalReviewBinMock(
				nm,
				mkList(uid, "2026-12-27"),
				[]byte(fmt.Sprintf("PAUSE_L_%d", i)),
				recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond),
				models.LifetimeSession,
			))
			pauseNames = append(pauseNames, nm)
		}
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
		seedRecordedAllForTest(mm, append([]*models.Mock{t1Own, t2Own}, pauseMocks...))
		mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, pauseMocks, models.BaseTime, liveNow.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactBackground(models.RecordedWithS12Routing, pauseNames, nil)
		mm.ServeExactTest("test-2", []*models.Mock{t2Own})

		const callers = 200
		var answered atomic.Int64
		var wg sync.WaitGroup
		wg.Add(callers)
		start := time.Now()
		for c := 0; c < callers; c++ {
			uid := fmt.Sprintf("99999999-5e6f-4a7b-8c9d-%012x", 0x900000000000+c)
			pkt := mkList(uid, "2026-12-28")
			go func() {
				defer wg.Done()
				if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{pkt}, mm); err == nil && ok {
					answered.Add(1)
				}
			}()
		}
		wg.Wait()
		elapsed := time.Since(start)
		t.Logf("undated_json_list 300-row 200c refuse elapsed=%v answered=%d", elapsed, answered.Load())
		if answered.Load() != 0 {
			t.Fatalf("undated JSON list new UUID MUST refuse all 200 callers, answered=%d", answered.Load())
		}
		if elapsed > 3*time.Second {
			t.Fatalf("undated JSON list 300-row 200c fast-refuse too slow: %v (want <= 3s)", elapsed)
		}
	})

	// Seeded random fast-path vs full-path parity across JSON parameter forms
	// (ISO, epoch, Jackson date array, compact 14-digit, locale M/D/YYYY,
	// reordered keys, undated lists, known vs unknown customers).
	t.Run("random_fast_equals_full_json_parity", func(t *testing.T) {
		rng := rand.New(rand.NewSource(20261229))
		const trials = 40
		for tr := 0; tr < trials; tr++ {
			form := rng.Intn(7)
			poolSize := 2 + rng.Intn(7) // 2..8 pause customers
			baseDay := time.Date(2026, 1, 5+rng.Intn(20), 8+rng.Intn(8), rng.Intn(60), rng.Intn(60), 0, time.UTC)
			nextDay := baseDay.Add(24 * time.Hour)

			mkForm := func(cust string, dt time.Time, reorder bool) []byte {
				switch form {
				case 0: // ISO-8601
					if reorder {
						return mkJobRPC(fmt.Sprintf(`{"since":%q,"customer":%q}`, dt.Format(time.RFC3339), cust))
					}
					return mkJobRPC(fmt.Sprintf(`{"customer":%q,"since":%q}`, cust, dt.Format(time.RFC3339)))
				case 1: // Unix epoch seconds
					return mkJobRPC(fmt.Sprintf(`{"customer":%q,"since_epoch":%d}`, cust, dt.Unix()))
				case 2: // Jackson LocalDateTime number array
					return mkJobRPC(fmt.Sprintf(`{"customer":%q,"since":[%d,%d,%d,%d,%d,%d]}`, cust, dt.Year(), int(dt.Month()), dt.Day(), dt.Hour(), dt.Minute(), dt.Second()))
				case 3: // Compact 14-digit yyyyMMddHHmmss
					return mkJobRPC(fmt.Sprintf(`{"customer":%q,"since":%q}`, cust, dt.Format("20060102150405")))
				case 4: // Locale M/D/YYYY
					return mkJobRPC(fmt.Sprintf(`{"customer":%q,"since":"%d/%d/%d"}`, cust, int(dt.Month()), dt.Day(), dt.Year()))
				case 5: // Undated reordered keys
					if reorder {
						return mkJobRPC(fmt.Sprintf(`{"tier":"gold","customer":%q}`, cust))
					}
					return mkJobRPC(fmt.Sprintf(`{"customer":%q,"tier":"gold"}`, cust))
				default: // Undated JSON with items list (reordered when reorder==true)
					if reorder {
						return mkJobRPC(fmt.Sprintf(`{"items":[{"sku":"sku-02","qty":2},{"qty":%d,"sku":"sku-01"}],"customer":%q}`, 1+(tr%3), cust))
					}
					return mkJobRPC(fmt.Sprintf(`{"customer":%q,"items":[{"sku":"sku-01","qty":%d},{"sku":"sku-02","qty":2}]}`, cust, 1+(tr%3)))
				}
			}

			targetIdx := rng.Intn(poolSize + 2) // occasionally unknown customer
			targetCust := fmt.Sprintf("c-%d", 100+targetIdx)
			if targetIdx >= poolSize {
				targetCust = fmt.Sprintf("c-unknown-%d", tr)
			}
			liveCall := mkForm(targetCust, nextDay, rng.Intn(2) == 1)

			type resRec struct {
				ok       bool
				resp     string
				consumed string
			}
			runOnce := func(bypass bool) resRec {
				prev := generic.SetOutsideRuleABypassFastPathForTest(bypass)
				defer generic.SetOutsideRuleABypassFastPathForTest(prev)

				t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), baseDay.Add(11*time.Second), models.LifetimePerTest)
				t1Own.TestModeInfo.IsFiltered = true
				t2Own := mkFinalReviewBinMock("t2-own", []byte("GET /t2"), []byte("t2"), baseDay.Add(31*time.Second), models.LifetimePerTest)
				t2Own.TestModeInfo.IsFiltered = true
				pauseMocks := make([]*models.Mock, 0, poolSize)
				pauseNames := make([]string, 0, poolSize)
				for i := 0; i < poolSize; i++ {
					cust := fmt.Sprintf("c-%d", 100+i)
					nm := fmt.Sprintf("rnd-job-%02d", i)
					pauseMocks = append(pauseMocks, mkFinalReviewBinMock(
						nm,
						mkForm(cust, baseDay, false),
						[]byte("row-"+cust),
						baseDay.Add(21*time.Second+time.Duration(i)*time.Millisecond),
						models.LifetimeSession,
					))
					pauseNames = append(pauseNames, nm)
				}
				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return nextDay, true })
				seedGenericPauseSchedule(mm, baseDay, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
				seedRecordedAllForTest(mm, append([]*models.Mock{t1Own, t2Own}, pauseMocks...))
				mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, pauseMocks, models.BaseTime, nextDay.Add(time.Hour))
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				mm.ServeExactBackground(models.RecordedWithS12Routing, pauseNames, nil)
				mm.ServeExactTest("test-2", []*models.Mock{t2Own})

				ok, r, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveCall}, mm)
				if err != nil {
					t.Fatalf("trial=%d form=%d bypass=%v err: %v", tr, form, bypass, err)
				}
				var names []string
				for _, st := range mm.GetConsumedMocks() {
					names = append(names, st.Name)
				}
				sort.Strings(names)
				return resRec{ok: ok, resp: decodeGenericRespData(t, r), consumed: strings.Join(names, ",")}
			}

			fast := runOnce(false)
			full := runOnce(true)
			if fast != full {
				t.Fatalf("trial=%d form=%d target=%s fast != full: fast=%+v full=%+v", tr, form, targetCust, fast, full)
			}
		}
	})
}
