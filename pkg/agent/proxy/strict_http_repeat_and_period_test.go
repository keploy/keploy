package proxy

import (
	"fmt"
	"math/rand"
	"net/http"
	"strings"
	"testing"
	"time"

	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestStrictHTTP_MovedDateRereadAndNewIDSecondRound(t *testing.T) {
	recDay := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	replayNextDay := recDay.Add(24 * time.Hour)

	t.Run("moved_date_reread_query_empty_pool", func(t *testing.T) {
		m1 := makeDynHTTPMock("stats-today", http.MethodGet, "stats.local", "/stats?date=2026-12-24", "", "", `{"day":1}`, recDay)
		m2 := makeDynHTTPMock("stats-yday", http.MethodGet, "stats.local", "/stats?date=2026-12-23", "", "", `{"day":2}`, recDay.Add(time.Millisecond))
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m1, m2}, replayNextDay, "")

		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "stats.local", "/stats?date=2026-12-25", "", "", nil); st != http.StatusOK || b != `{"day":1}` {
			t.Fatalf("call 1 (D+1): status=%d body=%q, want 200 day:1", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "stats.local", "/stats?date=2026-12-24", "", "", nil); st != http.StatusOK || b != `{"day":2}` {
			t.Fatalf("call 2 (D): status=%d body=%q, want 200 day:2", st, b)
		}
		// Pool is now empty; re-reading yesterday (2026-12-24) must return day:2,
		// never day:1 (whose recorded URL equalled 2026-12-24 before look-alike claim).
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "stats.local", "/stats?date=2026-12-24", "", "", nil); st != http.StatusOK || b != `{"day":2}` {
			t.Fatalf("call 3 (D repeat, empty pool): status=%d body=%q, want 200 day:2", st, b)
		}
	})

	t.Run("moved_date_reread_json_body_empty_pool", func(t *testing.T) {
		m1 := makeDynHTTPMock("es-today", http.MethodGet, "es.local", "/_search", "application/json", `{"date":"2026-12-24"}`, `{"day":1}`, recDay)
		m2 := makeDynHTTPMock("es-yday", http.MethodGet, "es.local", "/_search", "application/json", `{"date":"2026-12-23"}`, `{"day":2}`, recDay.Add(time.Millisecond))
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m1, m2}, replayNextDay, "")

		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "es.local", "/_search", "application/json", `{"date":"2026-12-25"}`, nil); st != http.StatusOK || b != `{"day":1}` {
			t.Fatalf("call 1 (D+1): status=%d body=%q, want 200 day:1", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "es.local", "/_search", "application/json", `{"date":"2026-12-24"}`, nil); st != http.StatusOK || b != `{"day":2}` {
			t.Fatalf("call 2 (D): status=%d body=%q, want 200 day:2", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "es.local", "/_search", "application/json", `{"date":"2026-12-24"}`, nil); st != http.StatusOK || b != `{"day":2}` {
			t.Fatalf("call 3 (D repeat, empty pool): status=%d body=%q, want 200 day:2", st, b)
		}
	})

	t.Run("moved_date_single_rec_unrecorded_day_refused", func(t *testing.T) {
		m1 := makeDynHTTPMock("only-today", http.MethodGet, "stats.local", "/stats?date=2026-12-24", "", "", `{"day":1}`, recDay)
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m1}, replayNextDay, "")

		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "stats.local", "/stats?date=2026-12-25", "", "", nil); st != http.StatusOK || b != `{"day":1}` {
			t.Fatalf("call 1 (D+1): status=%d body=%q, want 200 day:1", st, b)
		}
		// Only D was recorded and already answered D+1; asking D now has no recording and must refuse.
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "stats.local", "/stats?date=2026-12-24", "", "", nil); st == http.StatusOK {
			t.Fatalf("call 2 (unrecorded D after D+1 claimed m1): must refuse, got 200 body=%q", b)
		}
	})

	t.Run("moved_date_7day_loop_twice_empty_pool", func(t *testing.T) {
		mocks := make([]*models.Mock, 0, 7)
		for i := 0; i < 7; i++ {
			d := recDay.AddDate(0, 0, -i).Format("2006-01-02")
			mocks = append(mocks, makeDynHTTPMock(
				fmt.Sprintf("week-%d", i),
				http.MethodGet, "stats.local", "/stats?date="+d, "", "",
				fmt.Sprintf(`{"n":%d}`, i),
				recDay.Add(time.Duration(i)*time.Millisecond),
			))
		}
		mm, h, _ := runSingleOpenTestMM(t, mocks, replayNextDay, "")
		for round := 1; round <= 2; round++ {
			for i := 0; i < 7; i++ {
				d := replayNextDay.AddDate(0, 0, -i).Format("2006-01-02")
				want := fmt.Sprintf(`{"n":%d}`, i)
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "stats.local", "/stats?date="+d, "", "", nil); st != http.StatusOK || b != want {
					t.Fatalf("round %d day %d (%s): status=%d body=%q, want 200 %s", round, i, d, st, b, want)
				}
			}
		}
	})

	t.Run("second_round_seven_fixed_dates_new_uuid", func(t *testing.T) {
		base := time.Date(2027, 2, 23, 0, 0, 0, 0, time.UTC)
		mocks := make([]*models.Mock, 0, 7)
		for i := 0; i < 7; i++ {
			d := base.AddDate(0, 0, -i).Format("2006-01-02")
			recUUID := deterministicTestUUIDv4("fix-rec", i+1)
			mocks = append(mocks, makeDynHTTPMock(
				fmt.Sprintf("fix-%d", i),
				http.MethodGet, "nights.local", fmt.Sprintf("/events?night=%s&request_id=%s", d, recUUID), "", "",
				fmt.Sprintf(`{"row":"N%d"}`, i),
				recDay.Add(time.Duration(i)*time.Millisecond),
			))
		}
		mm, h, _ := runSingleOpenTestMM(t, mocks, replayNextDay, "")
		for round := 1; round <= 2; round++ {
			for i := 0; i < 7; i++ {
				d := base.AddDate(0, 0, -i).Format("2006-01-02")
				liveUUID := deterministicTestUUIDv4(fmt.Sprintf("fix-live-r%d", round), i+1)
				want := fmt.Sprintf(`{"row":"N%d"}`, i)
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "nights.local", fmt.Sprintf("/events?night=%s&request_id=%s", d, liveUUID), "", "", nil); st != http.StatusOK || b != want {
					t.Fatalf("round %d night %d (%s): status=%d body=%q, want 200 %s", round, i, d, st, b, want)
				}
			}
		}
	})

	t.Run("second_round_codeonce_id_read_new_uuid", func(t *testing.T) {
		m0 := makeDynHTTPMock("code-0", http.MethodGet, "nights.local", "/codeonce/events?night=2027-02-23&request_id="+deterministicTestUUIDv4("code-rec", 1), "", "", `{"row":"N0"}`, recDay)
		m1 := makeDynHTTPMock("code-1", http.MethodGet, "nights.local", "/codeonce/events?night=2027-02-22&request_id="+deterministicTestUUIDv4("code-rec", 2), "", "", `{"row":"N-1"}`, recDay.Add(time.Millisecond))
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m0, m1}, replayNextDay, "")

		calls := []struct {
			night string
			uuid  string
			want  string
		}{
			{"2027-02-23", deterministicTestUUIDv4("code-live", 1), `{"row":"N0"}`},
			{"2027-02-23", deterministicTestUUIDv4("code-live", 2), `{"row":"N0"}`},
			{"2027-02-22", deterministicTestUUIDv4("code-live", 3), `{"row":"N-1"}`},
		}
		for i, tc := range calls {
			if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "nights.local", fmt.Sprintf("/codeonce/events?night=%s&request_id=%s", tc.night, tc.uuid), "", "", nil); st != http.StatusOK || b != tc.want {
				t.Fatalf("codeonce call %d (%s): status=%d body=%q, want 200 %s", i+1, tc.night, st, b, tc.want)
			}
		}
	})

	t.Run("second_round_reqonce_id_read_new_uuid", func(t *testing.T) {
		m0 := makeDynHTTPMock("req-0", http.MethodGet, "nights.local", "/reqonce/events?night=2026-12-24&request_id="+deterministicTestUUIDv4("req-rec", 1), "", "", `{"row":"N0"}`, recDay)
		m1 := makeDynHTTPMock("req-1", http.MethodGet, "nights.local", "/reqonce/events?night=2026-12-23&request_id="+deterministicTestUUIDv4("req-rec", 2), "", "", `{"row":"N-1"}`, recDay.Add(time.Millisecond))
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m0, m1}, replayNextDay, `{"day":"2026-12-24"}`)

		calls := []struct {
			night string
			uuid  string
			want  string
		}{
			{"2026-12-24", deterministicTestUUIDv4("req-live", 1), `{"row":"N0"}`},
			{"2026-12-24", deterministicTestUUIDv4("req-live", 2), `{"row":"N0"}`},
			{"2026-12-23", deterministicTestUUIDv4("req-live", 3), `{"row":"N-1"}`},
		}
		for i, tc := range calls {
			if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "nights.local", fmt.Sprintf("/reqonce/events?night=%s&request_id=%s", tc.night, tc.uuid), "", "", nil); st != http.StatusOK || b != tc.want {
				t.Fatalf("reqonce call %d (%s): status=%d body=%q, want 200 %s", i+1, tc.night, st, b, tc.want)
			}
		}
	})

	t.Run("second_round_clockonce_id_read_new_uuid", func(t *testing.T) {
		m0 := makeDynHTTPMock("clk-0", http.MethodGet, "nights.local", "/clockonce/events?night=2026-12-24&request_id="+deterministicTestUUIDv4("clk-rec", 1), "", "", `{"row":"N0"}`, recDay)
		m1 := makeDynHTTPMock("clk-1", http.MethodGet, "nights.local", "/clockonce/events?night=2026-12-23&request_id="+deterministicTestUUIDv4("clk-rec", 2), "", "", `{"row":"N-1"}`, recDay.Add(time.Millisecond))
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m0, m1}, replayNextDay, "")

		calls := []struct {
			night string
			uuid  string
			want  string
		}{
			{"2026-12-25", deterministicTestUUIDv4("clk-live", 1), `{"row":"N0"}`},
			{"2026-12-25", deterministicTestUUIDv4("clk-live", 2), `{"row":"N0"}`},
			{"2026-12-24", deterministicTestUUIDv4("clk-live", 3), `{"row":"N-1"}`},
		}
		for i, tc := range calls {
			if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "nights.local", fmt.Sprintf("/clockonce/events?night=%s&request_id=%s", tc.night, tc.uuid), "", "", nil); st != http.StatusOK || b != tc.want {
				t.Fatalf("clockonce call %d (%s): status=%d body=%q, want 200 %s", i+1, tc.night, st, b, tc.want)
			}
		}
	})

	t.Run("second_round_codetwice_and_clocktwice_still_claim_second_recording", func(t *testing.T) {
		m0 := makeDynHTTPMock("ct-0", http.MethodGet, "nights.local", "/twice/events?night=2026-12-24&request_id="+deterministicTestUUIDv4("ct-rec", 1), "", "", `{"row":"N0#1"}`, recDay)
		m1 := makeDynHTTPMock("ct-1", http.MethodGet, "nights.local", "/twice/events?night=2026-12-24&request_id="+deterministicTestUUIDv4("ct-rec", 2), "", "", `{"row":"N0#2"}`, recDay.Add(time.Millisecond))
		m2 := makeDynHTTPMock("ct-2", http.MethodGet, "nights.local", "/twice/events?night=2026-12-23&request_id="+deterministicTestUUIDv4("ct-rec", 3), "", "", `{"row":"N-1"}`, recDay.Add(2*time.Millisecond))
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m0, m1, m2}, replayNextDay, "")

		calls := []struct {
			night string
			uuid  string
			want  string
		}{
			{"2026-12-25", deterministicTestUUIDv4("ct-live", 1), `{"row":"N0#1"}`},
			{"2026-12-25", deterministicTestUUIDv4("ct-live", 2), `{"row":"N0#2"}`},
			{"2026-12-24", deterministicTestUUIDv4("ct-live", 3), `{"row":"N-1"}`},
			// 4th call (both earlier live calls were 2026-12-25): must return first in recorded order (N0#1).
			{"2026-12-25", deterministicTestUUIDv4("ct-live", 4), `{"row":"N0#1"}`},
		}
		for i, tc := range calls {
			if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "nights.local", fmt.Sprintf("/twice/events?night=%s&request_id=%s", tc.night, tc.uuid), "", "", nil); st != http.StatusOK || b != tc.want {
				t.Fatalf("clocktwice call %d (%s): status=%d body=%q, want 200 %s", i+1, tc.night, st, b, tc.want)
			}
		}
	})

	t.Run("second_round_new_uuid_two_users_never_swap_and_third_refused", func(t *testing.T) {
		aliceTok := makeJWTTokenForSub("alice")
		bobTok := makeJWTTokenForSub("bob")
		charlieTok := makeJWTTokenForSub("charlie")

		mAlice := makeDynHTTPMockWithHeaders("u-alice", http.MethodGet, "users.local", "/events?night=2027-02-23&request_id="+deterministicTestUUIDv4("u-rec", 1), "", "", `{"user":"alice"}`, recDay, map[string]string{"Authorization": aliceTok})
		mBob := makeDynHTTPMockWithHeaders("u-bob", http.MethodGet, "users.local", "/events?night=2027-02-23&request_id="+deterministicTestUUIDv4("u-rec", 2), "", "", `{"user":"bob"}`, recDay.Add(time.Millisecond), map[string]string{"Authorization": bobTok})
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{mAlice, mBob}, replayNextDay, "")

		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "users.local", "/events?night=2027-02-23&request_id="+deterministicTestUUIDv4("u-live", 1), "", "", map[string]string{"Authorization": aliceTok}); st != http.StatusOK || b != `{"user":"alice"}` {
			t.Fatalf("alice #1: status=%d body=%q", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "users.local", "/events?night=2027-02-23&request_id="+deterministicTestUUIDv4("u-live", 2), "", "", map[string]string{"Authorization": bobTok}); st != http.StatusOK || b != `{"user":"bob"}` {
			t.Fatalf("bob #1: status=%d body=%q", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "users.local", "/events?night=2027-02-23&request_id="+deterministicTestUUIDv4("u-live", 3), "", "", map[string]string{"Authorization": aliceTok}); st != http.StatusOK || b != `{"user":"alice"}` {
			t.Fatalf("alice #2 (new uuid): status=%d body=%q, want 200 alice", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "users.local", "/events?night=2027-02-23&request_id="+deterministicTestUUIDv4("u-live", 4), "", "", map[string]string{"Authorization": bobTok}); st != http.StatusOK || b != `{"user":"bob"}` {
			t.Fatalf("bob #2 (new uuid): status=%d body=%q, want 200 bob", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "users.local", "/events?night=2027-02-23&request_id="+deterministicTestUUIDv4("u-live", 5), "", "", map[string]string{"Authorization": charlieTok}); st == http.StatusOK {
			t.Fatalf("charlie (unrecorded user) must be refused, got 200 body=%q", b)
		}
	})

	t.Run("second_round_new_uuid_diff_path_header_date_known_or_write_refused", func(t *testing.T) {
		mGet := makeDynHTTPMockWithHeaders("g-1", http.MethodGet, "strict.local", "/v1/items?night=2027-02-23&tier=gold&request_id="+deterministicTestUUIDv4("s-rec", 1), "", "", `{"ok":"gold"}`, recDay, map[string]string{"Accept": "application/json", "X-Tenant": "t1"})
		mPost := makeDynHTTPMockWithHeaders("p-1", http.MethodPost, "strict.local", "/v1/orders", "application/json", `{"night":"2027-02-23","request_id":"`+deterministicTestUUIDv4("s-rec", 2)+`"}`, `{"order":1}`, recDay.Add(time.Millisecond), map[string]string{"Accept": "application/json", "X-Tenant": "t1"})
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{mGet, mPost}, replayNextDay, "")

		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "strict.local", "/v1/items?night=2027-02-23&tier=gold&request_id="+deterministicTestUUIDv4("s-live", 1), "", "", map[string]string{"Accept": "application/json", "X-Tenant": "t1"}); st != http.StatusOK || b != `{"ok":"gold"}` {
			t.Fatalf("GET #1: status=%d body=%q", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "strict.local", "/v1/orders", "application/json", `{"night":"2027-02-23","request_id":"`+deterministicTestUUIDv4("s-live", 2)+`"}`, map[string]string{"Accept": "application/json", "X-Tenant": "t1"}); st != http.StatusOK || b != `{"order":1}` {
			t.Fatalf("POST #1: status=%d body=%q", st, b)
		}
		// Different path -> must refuse
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "strict.local", "/v2/items?night=2027-02-23&tier=gold&request_id="+deterministicTestUUIDv4("s-live", 3), "", "", map[string]string{"Accept": "application/json", "X-Tenant": "t1"}); st == http.StatusOK {
			t.Fatalf("different path must refuse, got 200 body=%q", b)
		}
		// Different meaning header (Accept) -> must refuse
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "strict.local", "/v1/items?night=2027-02-23&tier=gold&request_id="+deterministicTestUUIDv4("s-live", 4), "", "", map[string]string{"Accept": "text/csv", "X-Tenant": "t1"}); st == http.StatusOK {
			t.Fatalf("different Accept header must refuse, got 200 body=%q", b)
		}
		// Different custom header (X-Tenant) -> must refuse
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "strict.local", "/v1/items?night=2027-02-23&tier=gold&request_id="+deterministicTestUUIDv4("s-live", 9), "", "", map[string]string{"Accept": "application/json", "X-Tenant": "t2"}); st == http.StatusOK {
			t.Fatalf("different custom header must refuse, got 200 body=%q", b)
		}
		// Different date -> must refuse
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "strict.local", "/v1/items?night=2027-02-24&tier=gold&request_id="+deterministicTestUUIDv4("s-live", 5), "", "", map[string]string{"Accept": "application/json", "X-Tenant": "t1"}); st == http.StatusOK {
			t.Fatalf("different date must refuse, got 200 body=%q", b)
		}
		// Different business value -> must refuse
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "strict.local", "/v1/items?night=2027-02-23&tier=silver&request_id="+deterministicTestUUIDv4("s-live", 6), "", "", map[string]string{"Accept": "application/json", "X-Tenant": "t1"}); st == http.StatusOK {
			t.Fatalf("different business value must refuse, got 200 body=%q", b)
		}
		// Write repeat with new UUID -> must refuse (reads only!)
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "strict.local", "/v1/orders", "application/json", `{"night":"2027-02-23","request_id":"`+deterministicTestUUIDv4("s-live", 7)+`"}`, map[string]string{"Accept": "application/json", "X-Tenant": "t1"}); st == http.StatusOK {
			t.Fatalf("write repeat with new UUID must refuse, got 200 body=%q", b)
		}
		// Same read with new UUID -> must serve
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "strict.local", "/v1/items?night=2027-02-23&tier=gold&request_id="+deterministicTestUUIDv4("s-live", 8), "", "", map[string]string{"Accept": "application/json", "X-Tenant": "t1"}); st != http.StatusOK || b != `{"ok":"gold"}` {
			t.Fatalf("same GET with new UUID: status=%d body=%q, want 200 gold", st, b)
		}
	})

	t.Run("second_round_new_now_timestamp_served_and_different_midnight_refused", func(t *testing.T) {
		recNow := recDay.Add(5 * time.Minute)
		liveNow1 := replayNextDay.Add(5 * time.Minute)
		liveNow2 := liveNow1.Add(2 * time.Second)
		m0 := makeDynHTTPMock("now-0", http.MethodGet, "now.local", "/events?night=2027-02-23&ts="+recNow.Format(time.RFC3339), "", "", `{"row":"N0"}`, recNow)
		m1 := makeDynHTTPMock("now-1", http.MethodGet, "now.local", "/events?night=2027-02-22&ts="+recNow.Add(time.Second).Format(time.RFC3339), "", "", `{"row":"N-1"}`, recNow.Add(time.Second))
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m0, m1}, liveNow1, "")

		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "now.local", "/events?night=2027-02-23&ts="+liveNow1.Format(time.RFC3339), "", "", nil); st != http.StatusOK || b != `{"row":"N0"}` {
			t.Fatalf("call 1 (now1): status=%d body=%q, want 200 N0", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "now.local", "/events?night=2027-02-23&ts="+liveNow2.Format(time.RFC3339), "", "", nil); st != http.StatusOK || b != `{"row":"N0"}` {
			t.Fatalf("call 2 (now2 repeat): status=%d body=%q, want 200 N0", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "now.local", "/events?night=2027-02-22&ts="+liveNow2.Add(time.Second).Format(time.RFC3339), "", "", nil); st != http.StatusOK || b != `{"row":"N-1"}` {
			t.Fatalf("call 3 (N-1): status=%d body=%q, want 200 N-1", st, b)
		}
	})
}

func TestStrictHTTP_PeriodBoundaryRollover(t *testing.T) {
	// Recorded Friday 2026-12-25, replayed Monday 2026-12-28 (+3 days):
	// "this week" moves from 2026-12-21 to 2026-12-28, so "last week"
	// (2026-12-21) literally equals the first recording's recorded date.
	recFri := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	replayMon := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		t.Run("weeks2_fri_to_mon_"+method, func(t *testing.T) {
			m0 := makeDynHTTPMock("w0", method, "periods.local", "/summary?week=2026-12-21", "", "", `{"week":"this"}`, recFri)
			m1 := makeDynHTTPMock("w1", method, "periods.local", "/summary?week=2026-12-14", "", "", `{"week":"last"}`, recFri.Add(time.Millisecond))
			mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m0, m1}, replayMon, "")

			if st, b := sendRawHTTPWithHeaders(t, h, mm, method, "periods.local", "/summary?week=2026-12-28", "", "", nil); st != http.StatusOK || b != `{"week":"this"}` {
				t.Fatalf("%s call 1 (this week): status=%d body=%q, want 200 this", method, st, b)
			}
			if st, b := sendRawHTTPWithHeaders(t, h, mm, method, "periods.local", "/summary?week=2026-12-21", "", "", nil); st != http.StatusOK || b != `{"week":"last"}` {
				t.Fatalf("%s call 2 (last week == recorded w0): status=%d body=%q, want 200 last", method, st, b)
			}
		})
	}

	// Recorded Dec 30 2026, replayed Jan 2 2027 (+3 days): month rollover.
	recDec := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	replayJan := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		t.Run("months2_dec_to_jan_"+method, func(t *testing.T) {
			m0 := makeDynHTTPMock("m0", method, "periods.local", "/summary?month=2026-12-01", "", "", `{"month":"this"}`, recDec)
			m1 := makeDynHTTPMock("m1", method, "periods.local", "/summary?month=2026-11-01", "", "", `{"month":"last"}`, recDec.Add(time.Millisecond))
			mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m0, m1}, replayJan, "")

			if st, b := sendRawHTTPWithHeaders(t, h, mm, method, "periods.local", "/summary?month=2027-01-01", "", "", nil); st != http.StatusOK || b != `{"month":"this"}` {
				t.Fatalf("%s call 1 (this month): status=%d body=%q, want 200 this", method, st, b)
			}
			if st, b := sendRawHTTPWithHeaders(t, h, mm, method, "periods.local", "/summary?month=2026-12-01", "", "", nil); st != http.StatusOK || b != `{"month":"last"}` {
				t.Fatalf("%s call 2 (last month == recorded m0): status=%d body=%q, want 200 last", method, st, b)
			}
		})
	}

	t.Run("weeks8_newest_first_fri_to_mon", func(t *testing.T) {
		recBase := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
		liveBase := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
		mocks := make([]*models.Mock, 0, 8)
		for i := 0; i < 8; i++ {
			d := recBase.AddDate(0, 0, -7*i).Format("2006-01-02")
			mocks = append(mocks, makeDynHTTPMock(fmt.Sprintf("w8-%d", i), http.MethodGet, "periods.local", "/summary?week="+d, "", "", fmt.Sprintf(`{"w":%d}`, i), recFri.Add(time.Duration(i)*time.Millisecond)))
		}
		mm, h, _ := runSingleOpenTestMM(t, mocks, replayMon, "")
		for i := 0; i < 8; i++ {
			d := liveBase.AddDate(0, 0, -7*i).Format("2006-01-02")
			want := fmt.Sprintf(`{"w":%d}`, i)
			if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "periods.local", "/summary?week="+d, "", "", nil); st != http.StatusOK || b != want {
				t.Fatalf("week %d (%s): status=%d body=%q, want 200 %s", i, d, st, b, want)
			}
		}
	})
}

func TestStrictHTTP_BulkText200And2000Writes(t *testing.T) {
	prevVerify := exactViewVerify.Swap(false)
	t.Cleanup(func() { exactViewVerify.Store(prevVerify) })

	recWords := []string{
		"invoice", "ledger", "shipment", "warehouse", "receipt", "dispatch",
		"catalog", "balance", "summary", "schedule", "merchant", "fulfillment",
		"audit", "settlement", "voucher", "carrier", "inventory", "freight",
		"customs", "manifest", "packing", "tariff", "depot", "consignment",
	}
	liveWords := []string{
		"marble", "timber", "harbor", "meadow", "canyon", "cobalt",
		"quartz", "velvet", "copper", "willow", "summit", "orchid",
		"lantern", "breeze", "silver", "pebble", "cinder", "garden",
		"glacier", "anchor", "beacon", "forest", "ridge", "valley",
	}
	makeLongText := func(words []string, seed int64, targetBytes int) string {
		rng := rand.New(rand.NewSource(seed))
		var sb strings.Builder
		sb.Grow(targetBytes + 64)
		for sb.Len() < targetBytes {
			sentLen := 7 + rng.Intn(7)
			for k := 0; k < sentLen; k++ {
				if k > 0 {
					sb.WriteByte(' ')
				}
				sb.WriteString(words[rng.Intn(len(words))])
			}
			fmt.Fprintf(&sb, " ref-%d-%d. ", seed, rng.Intn(999999))
		}
		return sb.String()
	}

	recStart := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	replayStart := recStart.Add(5 * time.Minute)

	for _, n := range []int{200, 2000} {
		t.Run(fmt.Sprintf("json_new_2to5kb_text_and_time_%d", n), func(t *testing.T) {
			mocks := make([]*models.Mock, 0, n)
			for i := 0; i < n; i++ {
				sz := 2048 + (i*733)%3072
				recTS := recStart.Add(time.Duration(i*3) * time.Millisecond)
				body := fmt.Sprintf(`{"kind":"note","ts":%q,"text":%q}`, recTS.Format(time.RFC3339Nano), makeLongText(recWords, int64(10000+i), sz))
				mocks = append(mocks, makeDynHTTPMock(
					fmt.Sprintf("bt-%d", i),
					http.MethodPost, "notes.local", "/v1/notes", "application/json", body,
					fmt.Sprintf(`{"id":%d}`, i+1),
					recTS,
				))
			}
			mm, h, _ := runSingleOpenTestMM(t, mocks, replayStart, "")

			start := time.Now()
			wrong := 0
			refused := 0
			firstWrong := ""
			for i := 0; i < n; i++ {
				sz := 2048 + (i*911)%3072
				liveTS := replayStart.Add(time.Duration(i*7) * time.Millisecond)
				body := fmt.Sprintf(`{"kind":"note","ts":%q,"text":%q}`, liveTS.Format(time.RFC3339Nano), makeLongText(liveWords, int64(500000+i), sz))
				st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "notes.local", "/v1/notes", "application/json", body, nil)
				want := fmt.Sprintf(`{"id":%d}`, i+1)
				if st != http.StatusOK {
					refused++
					if firstWrong == "" {
						firstWrong = fmt.Sprintf("i=%d status=%d body=%q", i, st, resp)
					}
				} else if resp != want {
					wrong++
					if firstWrong == "" {
						firstWrong = fmt.Sprintf("i=%d got=%s want=%s", i, resp, want)
					}
				}
			}
			elapsed := time.Since(start)
			t.Logf("bulktext n=%d: elapsed=%v wrong=%d refused=%d first=%s", n, elapsed, wrong, refused, firstWrong)
			if wrong != 0 || refused != 0 {
				t.Fatalf("bulktext n=%d: wrong=%d refused=%d (first: %s)", n, wrong, refused, firstWrong)
			}
		})
	}
}

func TestStrictHTTP_OutsideFixedDaysTwoRounds(t *testing.T) {
	recDay := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	replayNextDay := recDay.Add(24 * time.Hour)

	t.Run("outside_three_fixed_days_recorded_once_two_rounds", func(t *testing.T) {
		m0 := makeClockMock("fix-out-0", http.MethodGet, "/events?night=2027-02-23", `{"row":"D0"}`, recDay, true)
		m1 := makeClockMock("fix-out-1", http.MethodGet, "/events?night=2027-02-24", `{"row":"D1"}`, recDay.Add(time.Millisecond), true)
		m2 := makeClockMock("fix-out-2", http.MethodGet, "/events?night=2027-02-25", `{"row":"D2"}`, recDay.Add(2*time.Millisecond), true)
		mm := stageClockYAMLMM(t, "tc-outside-once", nil, []*models.Mock{m0, m1, m2}, recDay, replayNextDay, nil)
		h := httpint.New(zap.NewNop())

		days := []struct {
			day  string
			want string
		}{
			{"2027-02-23", `{"row":"D0"}`},
			{"2027-02-24", `{"row":"D1"}`},
			{"2027-02-25", `{"row":"D2"}`},
		}
		for round := 1; round <= 2; round++ {
			for _, tc := range days {
				if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodGet, "/events?night="+tc.day)); st != http.StatusOK || b != tc.want {
					t.Fatalf("round %d day %s: status=%d body=%q, want 200 %s", round, tc.day, st, b, tc.want)
				}
			}
		}
	})

	t.Run("outside_three_fixed_days_recorded_twice_three_rounds", func(t *testing.T) {
		mocks := []*models.Mock{
			makeClockMock("fix-out2-0a", http.MethodGet, "/events?night=2027-02-23", `{"row":"D0#1"}`, recDay, true),
			makeClockMock("fix-out2-1a", http.MethodGet, "/events?night=2027-02-24", `{"row":"D1#1"}`, recDay.Add(time.Millisecond), true),
			makeClockMock("fix-out2-2a", http.MethodGet, "/events?night=2027-02-25", `{"row":"D2#1"}`, recDay.Add(2*time.Millisecond), true),
			makeClockMock("fix-out2-0b", http.MethodGet, "/events?night=2027-02-23", `{"row":"D0#2"}`, recDay.Add(3*time.Millisecond), true),
			makeClockMock("fix-out2-1b", http.MethodGet, "/events?night=2027-02-24", `{"row":"D1#2"}`, recDay.Add(4*time.Millisecond), true),
			makeClockMock("fix-out2-2b", http.MethodGet, "/events?night=2027-02-25", `{"row":"D2#2"}`, recDay.Add(5*time.Millisecond), true),
		}
		mm := stageClockYAMLMM(t, "tc-outside-twice", nil, mocks, recDay, replayNextDay, nil)
		h := httpint.New(zap.NewNop())

		rounds := [][3][2]string{
			{{"2027-02-23", `{"row":"D0#1"}`}, {"2027-02-24", `{"row":"D1#1"}`}, {"2027-02-25", `{"row":"D2#1"}`}},
			{{"2027-02-23", `{"row":"D0#2"}`}, {"2027-02-24", `{"row":"D1#2"}`}, {"2027-02-25", `{"row":"D2#2"}`}},
			{{"2027-02-23", `{"row":"D0#1"}`}, {"2027-02-24", `{"row":"D1#1"}`}, {"2027-02-25", `{"row":"D2#1"}`}},
		}
		for rIdx, r := range rounds {
			for _, tc := range r {
				if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodGet, "/events?night="+tc[0])); st != http.StatusOK || b != tc[1] {
					t.Fatalf("round %d day %s: status=%d body=%q, want 200 %s", rIdx+1, tc[0], st, b, tc[1])
				}
			}
		}
	})

	t.Run("outside_fixed_days_repeat_second_before_third_never_steals_neighbour", func(t *testing.T) {
		m0 := makeClockMock("fix-rep-0", http.MethodGet, "/events?night=2027-02-23", `{"row":"D0"}`, recDay, true)
		m1 := makeClockMock("fix-rep-1", http.MethodGet, "/events?night=2027-02-24", `{"row":"D1"}`, recDay.Add(time.Millisecond), true)
		mm := stageClockYAMLMM(t, "tc-outside-rep", nil, []*models.Mock{m0, m1}, recDay, replayNextDay, nil)
		h := httpint.New(zap.NewNop())

		for i, tc := range [][2]string{
			{"2027-02-23", `{"row":"D0"}`},
			{"2027-02-24", `{"row":"D1"}`},
			{"2027-02-24", `{"row":"D1"}`},
		} {
			if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeClockRawReq(http.MethodGet, "/events?night="+tc[0])); st != http.StatusOK || b != tc[1] {
				t.Fatalf("call %d day %s: status=%d body=%q, want 200 %s", i+1, tc[0], st, b, tc[1])
			}
		}
	})
}
