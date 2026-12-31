package proxy

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestStrictHTTP_SameTestRecordedOrderAndTextOrder verifies same-test order:
//  1. Within a single test, elapsed time since test start never reorders equal-
//     looking recordings even when replay runs faster or slower than recording
//     (2,000 calls, both marked and unmarked, arrive 2,000/2,000 in recorded
//     order).
//  2. Two hundred new English sentences and log lines in one test are served
//     200/200 in exact recorded order, never reordered by accidental word
//     overlap.
func TestStrictHTTP_SameTestRecordedOrderAndTextOrder(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	replayNow := recAt.Add(24 * time.Hour)

	for _, withMarks := range []bool{false, true} {
		label := "unmarked"
		if withMarks {
			label = "marked"
		}
		t.Run("same_test_2000_calls_recorded_order_"+label, func(t *testing.T) {
			prevVerify := integrations.ExactViewVerify.Swap(false)
			t.Cleanup(func() { integrations.ExactViewVerify.Store(prevVerify) })
			const total = 2000
			mocks := make([]*models.Mock, 0, total)
			for i := 0; i < total; i++ {
				ts := recAt.Add(time.Duration(i*50) * time.Millisecond)
				id := deterministicTestUUIDv4("ord2k-rec", i+1)
				m := makeDynHTTPMock(
					fmt.Sprintf("call-%04d", i),
					http.MethodPost, "bulk.local", "/events", "application/json",
					fmt.Sprintf(`{"id":%q,"kind":"tick"}`, id),
					fmt.Sprintf(`{"seq":%d}`, i),
					ts,
				)
				m.TestModeInfo.IsFiltered = true
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				if withMarks {
					m.Spec.ReqBodyNoise = map[string][]string{"body.id": {}}
				}
				mocks = append(mocks, m)
			}
			mm, h, _ := runSingleOpenTestMM(t, mocks, replayNow, "")
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "tc-equal-leaf", Start: recAt, End: recAt.Add(time.Duration(total*50) * time.Millisecond)},
			})

			for i := 0; i < total; i++ {
				liveID := deterministicTestUUIDv4("ord2k-live", i+1)
				st, b := sendOneDoorHTTP(t, h, mm, http.MethodPost, "bulk.local", "/events", "application/json",
					fmt.Sprintf(`{"id":%q,"kind":"tick"}`, liveID), nil, models.OutgoingOptions{})
				want := fmt.Sprintf(`{"seq":%d}`, i)
				if st != http.StatusOK || b != want {
					t.Fatalf("call %d/%d (%s): status=%d body=%q, want 200 %s", i, total, label, st, b, want)
				}
			}
		})
	}

	t.Run("bulk_200_new_english_and_log_lines_recorded_order", func(t *testing.T) {
		for _, kind := range []string{"english", "loglines"} {
			t.Run(kind, func(t *testing.T) {
				const n = 200
				mocks := make([]*models.Mock, 0, n)
				for i := 0; i < n; i++ {
					var recText string
					if kind == "english" {
						recText = fmt.Sprintf("The quarterly billing audit summary for region %03d confirmed that every pending invoice was archived without delay during review cycle %03d.", i, i+500)
					} else {
						recText = fmt.Sprintf("INFO worker=%d stage=flush batch=%d status=done queue=main", i, 1000+i)
					}
					m := makeDynHTTPMock(
						fmt.Sprintf("%s-%03d", kind, i),
						http.MethodPost, "text.local", "/notes", "application/json",
						fmt.Sprintf(`{"message":%q}`, recText),
						fmt.Sprintf(`{"idx":%d}`, i),
						recAt.Add(time.Duration(i)*time.Millisecond),
					)
					m.TestModeInfo.IsFiltered = true
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					mocks = append(mocks, m)
				}
				mm, h, _ := runSingleOpenTestMM(t, mocks, replayNow, "")

				// Live texts deliberately share extra words with LATER recordings
				// to prove accidental shared words never reorder two new texts.
				for i := 0; i < n; i++ {
					other := n - 1 - i
					var liveText string
					if kind == "english" {
						liveText = fmt.Sprintf("Fresh deployment checklist notes covering archived invoice review cycle %03d while preparing overnight backup verification run %03d.", other+500, 900+i)
					} else {
						liveText = fmt.Sprintf("WARN worker=%d stage=flush batch=%d retry=yes queue=main", other, 1000+other)
					}
					st, b := sendOneDoorHTTP(t, h, mm, http.MethodPost, "text.local", "/notes", "application/json",
						fmt.Sprintf(`{"message":%q}`, liveText), nil, models.OutgoingOptions{})
					want := fmt.Sprintf(`{"idx":%d}`, i)
					if st != http.StatusOK || b != want {
						t.Fatalf("%s call %d/%d: status=%d body=%q, want 200 %s", kind, i, n, st, b, want)
					}
				}
			})
		}
	})
}

// TestStrictHTTP_FarFixedDatesReverseOrder verifies that far fixed dates
// (nightsfixpar_read and nightsfixpar_write): seven fixed dates more than 31
// days from both recording and replay clocks asked in reverse order (N6..N0)
// one day later match their own exact recordings 7/7 with zero clock override.
func TestStrictHTTP_FarFixedDatesReverseOrder(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	replayNow := recAt.Add(24 * time.Hour)
	fixedStart := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)

	for _, method := range []string{http.MethodGet, http.MethodPost} {
		t.Run("nightsfixpar_"+method, func(t *testing.T) {
			mocks := make([]*models.Mock, 0, 7)
			for i := 0; i < 7; i++ {
				d := fixedStart.AddDate(0, 0, i).Format("2006-01-02")
				var body, ct string
				urlPath := "/nights?date=" + d
				if method == http.MethodPost {
					urlPath = "/nights"
					ct = "application/json"
					body = fmt.Sprintf(`{"date":%q}`, d)
				}
				mocks = append(mocks, makeDynHTTPMock(
					fmt.Sprintf("nfix-%d", i),
					method, "hotel.local", urlPath, ct, body,
					fmt.Sprintf(`{"night":%d}`, i),
					recAt.Add(time.Duration(i)*time.Millisecond),
				))
			}
			mm, h, _ := runSingleOpenTestMM(t, mocks, replayNow, "")

			// Ask in reverse order N6..N0 so N5 sits earlier in recorded order than N6.
			for i := 6; i >= 0; i-- {
				d := fixedStart.AddDate(0, 0, i).Format("2006-01-02")
				var body, ct string
				urlPath := "/nights?date=" + d
				if method == http.MethodPost {
					urlPath = "/nights"
					ct = "application/json"
					body = fmt.Sprintf(`{"date":%q}`, d)
				}
				want := fmt.Sprintf(`{"night":%d}`, i)
				st, b := sendRawHTTPWithHeaders(t, h, mm, method, "hotel.local", urlPath, ct, body, nil)
				if st != http.StatusOK || b != want {
					t.Fatalf("%s reverse i=%d (%s): status=%d body=%q, want 200 %s", method, i, d, st, b, want)
				}
			}
		})
	}
	t.Run("periods_cal31d_last_month_first_54d", func(t *testing.T) {
		rec := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		live := time.Date(2027, 1, 25, 10, 0, 0, 0, time.UTC)
		mPrev := makeDynHTTPMock("m-prev", http.MethodGet, "bill.local", "/invoice?start=2026-11-01&end=2026-11-30", "", "", `{"period":"prev"}`, rec)
		mCurr := makeDynHTTPMock("m-curr", http.MethodGet, "bill.local", "/invoice?start=2026-12-01&end=2026-12-31", "", "", `{"period":"curr"}`, rec.Add(time.Millisecond))
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{mPrev, mCurr}, live, "")

		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "bill.local", "/invoice?start=2026-12-01&end=2026-12-31", "", "", nil); st != http.StatusOK || b != `{"period":"prev"}` {
			t.Fatalf("cal31d call 1 (last month): status=%d body=%q, want 200 prev", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "bill.local", "/invoice?start=2027-01-01&end=2027-01-31", "", "", nil); st != http.StatusOK || b != `{"period":"curr"}` {
			t.Fatalf("cal31d call 2 (this month): status=%d body=%q, want 200 curr", st, b)
		}
	})
}

// TestStrictHTTP_SpentFixedDateRefused verifies that a spent fixed date
// a GET recording already spent on its recorded fixed date refuses a second
// request asking a different fixed date (table_birth_both7, table_near_both7,
// req_future_both), while a single unused recording still serves its first call.
func TestStrictHTTP_SpentFixedDateRefused(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	replayNow := recAt.Add(24 * time.Hour)

	cases := []struct {
		name  string
		mkURL func(d string) string
		d1    string
		d2    string
	}{
		{"table_birth_both7_path", func(d string) string { return "/fixed/birth/" + d }, "1990-04-12", "1990-04-19"},
		{"table_birth_both7_query", func(d string) string { return "/fixed/birth?date=" + d }, "1990-04-12", "1990-04-19"},
		{"table_near_both7_path", func(d string) string { return "/fixed/near/" + d }, "2026-11-15", "2026-11-22"},
		{"req_future_both_query", func(d string) string { return "/fixed/future?date=" + d }, "2027-01-15", "2027-02-15"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m0 := makeDynHTTPMock("fix-0", http.MethodGet, "fixed.local", tc.mkURL(tc.d1), "", "", `{"fixed":"ok"}`, recAt)
			mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m0}, replayNow, "")

			if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "fixed.local", tc.mkURL(tc.d1), "", "", nil); st != http.StatusOK || b != `{"fixed":"ok"}` {
				t.Fatalf("call 1 (%s): status=%d body=%q, want 200 ok", tc.d1, st, b)
			}
			if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "fixed.local", tc.mkURL(tc.d2), "", "", nil); st != http.StatusBadGateway {
				t.Fatalf("call 2 (%s after spent %s): status=%d body=%q, want 502 refused", tc.d2, tc.d1, st, b)
			}
		})
	}

	t.Run("fixf_31d_req_near_both_and_table_near_both_refused", func(t *testing.T) {
		rec := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		live31d := time.Date(2027, 1, 25, 10, 0, 0, 0, time.UTC)
		for _, tc := range []struct {
			name    string
			outside bool
			mkURL   func(d string) string
		}{
			{"req_near_both_plain_read", false, func(d string) string { return "/fixed/req?date=" + d }},
			{"table_near_both_plain_read", true, func(d string) string { return "/fixed/table/" + d }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m0 := makeDynHTTPMock("near-0", http.MethodGet, "fixed.local", tc.mkURL("2026-11-15"), "", "", `{"fixed":"nov15"}`, rec)
				if tc.outside {
					mm := stageClockYAMLMM(t, "tc-"+tc.name, nil, []*models.Mock{m0}, rec, live31d, nil)
					mm.ResetForReplaySession()
					mm.ArmSetFence()
					h := httpint.New(zap.NewNop())
					if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "fixed.local", tc.mkURL("2026-11-15"), "", "", nil); st != http.StatusOK || b != `{"fixed":"nov15"}` {
						t.Fatalf("call 1 (2026-11-15): status=%d body=%q, want 200 nov15", st, b)
					}
					if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "fixed.local", tc.mkURL("2026-12-15"), "", "", nil); st != http.StatusBadGateway {
						t.Fatalf("call 2 (2026-12-15 after spent 2026-11-15 at +31d): status=%d body=%q, want 502 refused", st, b)
					}
					return
				}
				mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m0}, live31d, "")
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "fixed.local", tc.mkURL("2026-11-15"), "", "", nil); st != http.StatusOK || b != `{"fixed":"nov15"}` {
					t.Fatalf("call 1 (2026-11-15): status=%d body=%q, want 200 nov15", st, b)
				}
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "fixed.local", tc.mkURL("2026-12-15"), "", "", nil); st != http.StatusBadGateway {
					t.Fatalf("call 2 (2026-12-15 after spent 2026-11-15 at +31d): status=%d body=%q, want 502 refused", st, b)
				}
			})
		}
	})

	t.Run("unused_single_table_birth_still_serves", func(t *testing.T) {
		m0 := makeDynHTTPMock("birth-only", http.MethodGet, "fixed.local", "/fixed/birth/1990-04-12", "", "", `{"fixed":"ok"}`, recAt)
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m0}, replayNow, "")

		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "fixed.local", "/fixed/birth/1990-04-19", "", "", nil); st != http.StatusOK || b != `{"fixed":"ok"}` {
			t.Fatalf("unused single table_birth: status=%d body=%q, want 200 ok", st, b)
		}
	})
}

// TestStrictHTTP_DelimitedEmbeddedDateKeys verifies textkey1d across all 12
// combinations (visits:YYYY-MM-DD, stats:YYYYMMDD, visits:user-7:YYYY-MM-DD x
// ty/yt x in/out) plus a negative counter-test refusing a changed prefix
// (user-7 vs user-8).
func TestStrictHTTP_DelimitedEmbeddedDateKeys(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	replayNow := recAt.Add(24 * time.Hour)

	formats := []struct {
		name string
		mk   func(t time.Time) string
	}{
		{"visits_iso", func(d time.Time) string { return "visits:" + d.Format("2006-01-02") }},
		{"stats_compact", func(d time.Time) string { return "stats:" + d.Format("20060102") }},
		{"visits_user7_iso", func(d time.Time) string { return "visits:user-7:" + d.Format("2006-01-02") }},
	}

	for _, f := range formats {
		for _, order := range []string{"ty", "yt"} {
			for _, place := range []string{"in", "out"} {
				name := fmt.Sprintf("%s_%s_%s", f.name, order, place)
				t.Run(name, func(t *testing.T) {
					recToday := f.mk(recAt)
					recYday := f.mk(recAt.AddDate(0, 0, -1))
					liveToday := f.mk(replayNow)
					liveYday := f.mk(replayNow.AddDate(0, 0, -1))

					mkPath := func(k string) string {
						if place == "in" {
							return "/kv?key=" + k
						}
						return "/kv/" + k
					}

					var mocks []*models.Mock
					var calls [][2]string
					if order == "ty" {
						mocks = []*models.Mock{
							makeDynHTTPMock("k-t", http.MethodGet, "kv.local", mkPath(recToday), "", "", `{"slot":"today"}`, recAt),
							makeDynHTTPMock("k-y", http.MethodGet, "kv.local", mkPath(recYday), "", "", `{"slot":"yday"}`, recAt.Add(time.Millisecond)),
						}
						calls = [][2]string{{liveToday, `{"slot":"today"}`}, {liveYday, `{"slot":"yday"}`}}
					} else {
						mocks = []*models.Mock{
							makeDynHTTPMock("k-y", http.MethodGet, "kv.local", mkPath(recYday), "", "", `{"slot":"yday"}`, recAt),
							makeDynHTTPMock("k-t", http.MethodGet, "kv.local", mkPath(recToday), "", "", `{"slot":"today"}`, recAt.Add(time.Millisecond)),
						}
						calls = [][2]string{{liveYday, `{"slot":"yday"}`}, {liveToday, `{"slot":"today"}`}}
					}

					mm, h, _ := runSingleOpenTestMM(t, mocks, replayNow, "")
					for idx, c := range calls {
						st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "kv.local", mkPath(c[0]), "", "", nil)
						if st != http.StatusOK || b != c[1] {
							t.Fatalf("%s call %d (%s): status=%d body=%q, want 200 %s", name, idx+1, c[0], st, b, c[1])
						}
					}
				})
			}
		}
	}

	t.Run("matching_prefix_user7_beats_user8", func(t *testing.T) {
		m8 := makeDynHTTPMock("u8", http.MethodGet, "kv.local", "/kv/visits:user-8:2026-12-24", "", "", `{"slot":"u8"}`, recAt)
		m7 := makeDynHTTPMock("u7", http.MethodGet, "kv.local", "/kv/visits:user-7:2026-12-24", "", "", `{"slot":"u7"}`, recAt.Add(time.Millisecond))
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m8, m7}, replayNow, "")
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "kv.local", "/kv/visits:user-7:2026-12-25", "", "", nil); st != http.StatusOK || b != `{"slot":"u7"}` {
			t.Fatalf("user-7 vs user-8: status=%d body=%q, want 200 u7", st, b)
		}
	})
}

// TestStrictHTTP_NewFirstLookalikeRecovery verifies http.{sec,us,date,like}.newfirst:
// when Call 1 asks an unrecorded out-of-range value Z (-9d) and claims X via
// look-alike, Call 2 (X at exact 0s/0d distance) recovers X and leaves Y intact
// so Call 3 (Y at exact -1h/-1d distance) serves Y.
func TestStrictHTTP_NewFirstLookalikeRecovery(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	replayNow := recAt.Add(24 * time.Hour)

	cases := []struct {
		name                string
		recX, recY          string
		liveZ, liveX, liveY string
	}{
		{
			name:  "sec_epoch",
			recX:  fmt.Sprintf("%d", recAt.Unix()),
			recY:  fmt.Sprintf("%d", recAt.Add(-time.Hour).Unix()),
			liveZ: fmt.Sprintf("%d", replayNow.Add(-9*24*time.Hour).Unix()),
			liveX: fmt.Sprintf("%d", replayNow.Unix()),
			liveY: fmt.Sprintf("%d", replayNow.Add(-time.Hour).Unix()),
		},
		{
			name:  "us_epoch",
			recX:  fmt.Sprintf("%d", recAt.UnixMicro()),
			recY:  fmt.Sprintf("%d", recAt.Add(-time.Hour).UnixMicro()),
			liveZ: fmt.Sprintf("%d", replayNow.Add(-9*24*time.Hour).UnixMicro()),
			liveX: fmt.Sprintf("%d", replayNow.UnixMicro()),
			liveY: fmt.Sprintf("%d", replayNow.Add(-time.Hour).UnixMicro()),
		},
		{
			name:  "plain_date",
			recX:  recAt.Format("2006-01-02"),
			recY:  recAt.AddDate(0, 0, -1).Format("2006-01-02"),
			liveZ: replayNow.AddDate(0, 0, -9).Format("2006-01-02"),
			liveX: replayNow.Format("2006-01-02"),
			liveY: replayNow.AddDate(0, 0, -1).Format("2006-01-02"),
		},
		{
			name:  "like_prefix",
			recX:  recAt.Format("2006-01-02") + "%",
			recY:  recAt.AddDate(0, 0, -1).Format("2006-01-02") + "%",
			liveZ: replayNow.AddDate(0, 0, -9).Format("2006-01-02") + "%",
			liveX: replayNow.Format("2006-01-02") + "%",
			liveY: replayNow.AddDate(0, 0, -1).Format("2006-01-02") + "%",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mX := makeDynHTTPMock("nf-x", http.MethodGet, "ts.local", "/events?at="+url.QueryEscape(tc.recX), "", "", `{"slot":"X"}`, recAt)
			mY := makeDynHTTPMock("nf-y", http.MethodGet, "ts.local", "/events?at="+url.QueryEscape(tc.recY), "", "", `{"slot":"Y"}`, recAt.Add(time.Millisecond))
			mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{mX, mY}, replayNow, "")

			if st, _ := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "ts.local", "/events?at="+url.QueryEscape(tc.liveZ), "", "", nil); st != http.StatusOK {
				t.Fatalf("call 1 (Z=%s): status=%d, want 200", tc.liveZ, st)
			}
			if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "ts.local", "/events?at="+url.QueryEscape(tc.liveX), "", "", nil); st != http.StatusOK || b != `{"slot":"X"}` {
				t.Fatalf("call 2 (X=%s): status=%d body=%q, want 200 X", tc.liveX, st, b)
			}
			if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "ts.local", "/events?at="+url.QueryEscape(tc.liveY), "", "", nil); st != http.StatusOK || b != `{"slot":"Y"}` {
				t.Fatalf("call 3 (Y=%s): status=%d body=%q, want 200 Y", tc.liveY, st, b)
			}
		})
	}
}

// TestStrictHTTP_WriteUnclearPathSegmentRefused verifies write path refusal:
// an HTTP write with an unclear changed word or code in its URL path (e.g.
// PUT /items/bolt-7 against one recorded PUT /items/bolt-0) is refused (502),
// matching baseline, while an app-made UUID in a write path and an unclear word
// in a GET path stay served.
func TestStrictHTTP_WriteUnclearPathSegmentRefused(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	replayNow := recAt.Add(24 * time.Hour)

	for _, tc := range []struct {
		name   string
		method string
		rec    string
		live   string
	}{
		{"put_bolt", http.MethodPut, "/items/bolt-0", "/items/bolt-7"},
		{"put_cust_code", http.MethodPut, "/items/cust-2002", "/items/cust-8002"},
		{"put_mix", http.MethodPut, "/items/mix-0", "/items/mix-7"},
		{"post_acct", http.MethodPost, "/accounts/acct-1001", "/accounts/acct-9001"},
		{"delete_item", http.MethodDelete, "/items/bolt-0", "/items/bolt-7"},
	} {
		t.Run(tc.name+"_refused", func(t *testing.T) {
			m0 := makeDynHTTPMock("w-0", tc.method, "api.local", tc.rec, "application/json", `{"qty":1}`, `{"item":"orig"}`, recAt)
			mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m0}, replayNow, "")
			if st, b := sendRawHTTPWithHeaders(t, h, mm, tc.method, "api.local", tc.live, "application/json", `{"qty":1}`, nil); st != http.StatusBadGateway {
				t.Fatalf("%s %s -> %s: status=%d body=%q, want 502 refused", tc.method, tc.rec, tc.live, st, b)
			}
		})
	}

	t.Run("put_app_made_uuid_in_path_served", func(t *testing.T) {
		m0 := makeDynHTTPMock("w-uuid", http.MethodPut, "api.local", "/orders/"+deterministicTestUUIDv4("wpath-rec", 1), "application/json", `{"qty":1}`, `{"ok":true}`, recAt)
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m0}, replayNow, "")
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPut, "api.local", "/orders/"+deterministicTestUUIDv4("wpath-live", 1), "application/json", `{"qty":1}`, nil); st != http.StatusOK || b != `{"ok":true}` {
			t.Fatalf("PUT with fresh UUID path: status=%d body=%q, want 200 ok", st, b)
		}
	})

	t.Run("put_clock_timestamp_in_path_served", func(t *testing.T) {
		m0 := makeDynHTTPMock("w-ts", http.MethodPut, "api.local", "/snapshots/"+recAt.Format("2006-01-02"), "application/json", `{"qty":1}`, `{"snap":true}`, recAt)
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m0}, replayNow, "")
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPut, "api.local", "/snapshots/"+replayNow.Format("2006-01-02"), "application/json", `{"qty":1}`, nil); st != http.StatusOK || b != `{"snap":true}` {
			t.Fatalf("PUT with moved date path: status=%d body=%q, want 200 snap", st, b)
		}
	})

	t.Run("put_value_from_earlier_answer_in_path_served", func(t *testing.T) {
		mCreate := makeDynHTTPMock("w-create", http.MethodPost, "api.local", "/items", "application/json", `{"name":"a"}`, `{"code":"bolt-0"}`, recAt)
		mPut := makeDynHTTPMock("w-put", http.MethodPut, "api.local", "/items/bolt-0", "application/json", `{"qty":1}`, `{"updated":"ok"}`, recAt.Add(time.Millisecond))
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{mCreate, mPut}, replayNow, "")
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/items", "application/json", `{"name":"a"}`, nil); st != http.StatusOK || b != `{"code":"bolt-0"}` {
			t.Fatalf("POST create: status=%d body=%q", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPut, "api.local", "/items/bolt-0", "application/json", `{"qty":1}`, nil); st != http.StatusOK || b != `{"updated":"ok"}` {
			t.Fatalf("PUT with value from earlier answer: status=%d body=%q, want 200 updated", st, b)
		}
	})

	t.Run("put_changed_word_in_body_with_one_recording_served", func(t *testing.T) {
		m0 := makeDynHTTPMock("w-body", http.MethodPut, "api.local", "/items/same", "application/json", `{"code":"bolt-0"}`, `{"body":"ok"}`, recAt)
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m0}, replayNow, "")
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPut, "api.local", "/items/same", "application/json", `{"code":"bolt-7"}`, nil); st != http.StatusOK || b != `{"body":"ok"}` {
			t.Fatalf("PUT changed word in body: status=%d body=%q, want 200 ok", st, b)
		}
	})

	t.Run("get_unknown_word_in_path_still_served", func(t *testing.T) {
		m0 := makeDynHTTPMock("g-path", http.MethodGet, "api.local", "/items/bolt-0", "", "", `{"get":"ok"}`, recAt)
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m0}, replayNow, "")
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/items/bolt-7", "", "", nil); st != http.StatusOK || b != `{"get":"ok"}` {
			t.Fatalf("GET unknown word in path: status=%d body=%q, want 200 ok", st, b)
		}
	})
}

func TestStrictHTTP_LastWeekFirstThenThisWeekPlain3d(t *testing.T) {
	// Recorded Friday 2026-12-25: last Monday (2026-12-14) first, then this
	// Monday (2026-12-21). Replayed Monday 2026-12-28 (+3d): live asks last
	// Monday (2026-12-21) first, then this Monday (2026-12-28).
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	replayNow := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	t.Run("read_path_last_week_then_this_week", func(t *testing.T) {
		mLast := makeDynHTTPMock("w-last", http.MethodGet, "api.local", "/weeks/2026-12-14", "", "", `{"week":"last"}`, recAt)
		mThis := makeDynHTTPMock("w-this", http.MethodGet, "api.local", "/weeks/2026-12-21", "", "", `{"week":"this"}`, recAt.Add(time.Millisecond))
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{mLast, mThis}, replayNow, "")
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/weeks/2026-12-21", "", "", nil); st != http.StatusOK || b != `{"week":"last"}` {
			t.Fatalf("call 1 (live last week 2026-12-21): status=%d body=%q, want 200 last", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/weeks/2026-12-28", "", "", nil); st != http.StatusOK || b != `{"week":"this"}` {
			t.Fatalf("call 2 (live this week 2026-12-28): status=%d body=%q, want 200 this", st, b)
		}
	})

	t.Run("write_body_last_week_then_this_week", func(t *testing.T) {
		mLast := makeDynHTTPMock("ww-last", http.MethodPost, "api.local", "/weeks", "application/json", `{"week":"2026-12-14"}`, `{"week":"last"}`, recAt)
		mThis := makeDynHTTPMock("ww-this", http.MethodPost, "api.local", "/weeks", "application/json", `{"week":"2026-12-21"}`, `{"week":"this"}`, recAt.Add(time.Millisecond))
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{mLast, mThis}, replayNow, "")
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/weeks", "application/json", `{"week":"2026-12-21"}`, nil); st != http.StatusOK || b != `{"week":"last"}` {
			t.Fatalf("call 1 (live last week 2026-12-21): status=%d body=%q, want 200 last", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/weeks", "application/json", `{"week":"2026-12-28"}`, nil); st != http.StatusOK || b != `{"week":"this"}` {
			t.Fatalf("call 2 (live this week 2026-12-28): status=%d body=%q, want 200 this", st, b)
		}
	})
}

func TestStrictHTTP_ConcurrentPlanOrderBeatsRecordedTimestamp(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	replayNow := recAt.Add(24 * time.Hour)

	openConcurrent := func(t *testing.T, owned, shared []*models.Mock) (*MockManager, integrations.Integrations) {
		t.Helper()
		all := append(append([]*models.Mock(nil), owned...), shared...)
		mm, h, _ := runSingleOpenTestMM(t, all, replayNow, "")
		mm.ServeExactTestConcurrent("tc-equal-leaf", owned, shared)
		return mm, h
	}

	t.Run("unmarked_shared_plan_order_beats_older_recorded_timestamp", func(t *testing.T) {
		// Overlap plan places this test's own recording first (ID=0) even
		// though the shared neighbour's recording (ID=1) has an earlier
		// ReqTimestampMock.
		mOwn := makeDynHTTPMock("pair-own", http.MethodPost, "pair.local", "/orders", "application/json",
			fmt.Sprintf(`{"order_id":%q,"kind":"pair"}`, deterministicTestUUIDv4("pair-own", 1)),
			`{"from":"own"}`,
			recAt.Add(50*time.Millisecond),
		)
		mOwn.TestModeInfo.IsFiltered = true
		mOwn.TestModeInfo.Lifetime = models.LifetimePerTest

		mNeighbor := makeDynHTTPMock("pair-neighbor", http.MethodPost, "pair.local", "/orders", "application/json",
			fmt.Sprintf(`{"order_id":%q,"kind":"pair"}`, deterministicTestUUIDv4("pair-nbr", 1)),
			`{"from":"neighbor"}`,
			recAt,
		)
		mNeighbor.TestModeInfo.IsFiltered = true
		mNeighbor.TestModeInfo.Lifetime = models.LifetimePerTest

		mm, h := openConcurrent(t, nil, []*models.Mock{mOwn, mNeighbor})
		liveBody := fmt.Sprintf(`{"order_id":%q,"kind":"pair"}`, deterministicTestUUIDv4("pair-live", 1))
		if st, b := sendOneDoorHTTP(t, h, mm, http.MethodPost, "pair.local", "/orders", "application/json", liveBody, nil, models.OutgoingOptions{}); st != http.StatusOK || b != `{"from":"own"}` {
			t.Fatalf("unmarked shared concurrent pair: status=%d body=%q, want 200 own", st, b)
		}
	})

	t.Run("marked_shared_plan_order_beats_older_recorded_timestamp", func(t *testing.T) {
		mOwn := makeDynHTTPMock("mpair-own", http.MethodPost, "pair.local", "/orders", "application/json",
			fmt.Sprintf(`{"order_id":%q,"kind":"pair"}`, deterministicTestUUIDv4("mpair-own", 1)),
			`{"from":"own"}`,
			recAt.Add(50*time.Millisecond),
		)
		mOwn.TestModeInfo.IsFiltered = true
		mOwn.TestModeInfo.Lifetime = models.LifetimePerTest
		mOwn.Spec.ReqBodyNoise = map[string][]string{"body.order_id": {}}

		mNeighbor := makeDynHTTPMock("mpair-neighbor", http.MethodPost, "pair.local", "/orders", "application/json",
			fmt.Sprintf(`{"order_id":%q,"kind":"pair"}`, deterministicTestUUIDv4("mpair-nbr", 1)),
			`{"from":"neighbor"}`,
			recAt,
		)
		mNeighbor.TestModeInfo.IsFiltered = true
		mNeighbor.TestModeInfo.Lifetime = models.LifetimePerTest
		mNeighbor.Spec.ReqBodyNoise = map[string][]string{"body.order_id": {}}

		mm, h := openConcurrent(t, nil, []*models.Mock{mOwn, mNeighbor})
		liveBody := fmt.Sprintf(`{"order_id":%q,"kind":"pair"}`, deterministicTestUUIDv4("mpair-live", 1))
		if st, b := sendOneDoorHTTP(t, h, mm, http.MethodPost, "pair.local", "/orders", "application/json", liveBody, nil, models.OutgoingOptions{}); st != http.StatusOK || b != `{"from":"own"}` {
			t.Fatalf("marked shared concurrent pair: status=%d body=%q, want 200 own", st, b)
		}
	})

	t.Run("marked_shared_18_mocks_does_not_early_stop_on_older_neighbor", func(t *testing.T) {
		// More than 16 candidates triggers the fast-index / canUnbeatableStop
		// path where the oldest neighbour recording is visited before the
		// open test's newer planned recording (ID=0).
		shared := make([]*models.Mock, 0, 18)
		mOwn := makeDynHTTPMock("bigpair-own", http.MethodPost, "pair.local", "/orders", "application/json",
			fmt.Sprintf(`{"order_id":%q,"kind":"pair"}`, deterministicTestUUIDv4("bigpair-own", 1)),
			`{"from":"own"}`,
			recAt.Add(200*time.Millisecond),
		)
		mOwn.TestModeInfo.IsFiltered = true
		mOwn.TestModeInfo.Lifetime = models.LifetimePerTest
		mOwn.Spec.ReqBodyNoise = map[string][]string{"body.order_id": {}}
		shared = append(shared, mOwn)

		for i := 0; i < 17; i++ {
			mNbr := makeDynHTTPMock(fmt.Sprintf("bigpair-nbr-%02d", i), http.MethodPost, "pair.local", "/orders", "application/json",
				fmt.Sprintf(`{"order_id":%q,"kind":"pair"}`, deterministicTestUUIDv4("bigpair-nbr", i+1)),
				fmt.Sprintf(`{"from":"neighbor-%02d"}`, i),
				recAt.Add(time.Duration(i)*time.Millisecond),
			)
			mNbr.TestModeInfo.IsFiltered = true
			mNbr.TestModeInfo.Lifetime = models.LifetimePerTest
			mNbr.Spec.ReqBodyNoise = map[string][]string{"body.order_id": {}}
			shared = append(shared, mNbr)
		}

		mm, h := openConcurrent(t, nil, shared)
		liveBody := fmt.Sprintf(`{"order_id":%q,"kind":"pair"}`, deterministicTestUUIDv4("bigpair-live", 1))
		if st, b := sendOneDoorHTTP(t, h, mm, http.MethodPost, "pair.local", "/orders", "application/json", liveBody, nil, models.OutgoingOptions{}); st != http.StatusOK || b != `{"from":"own"}` {
			t.Fatalf("marked shared 18 concurrent mocks: status=%d body=%q, want 200 own", st, b)
		}
	})

	t.Run("non_shared_same_test_still_uses_recorded_order", func(t *testing.T) {
		mLater := makeDynHTTPMock("nonshared-later", http.MethodPost, "pair.local", "/orders", "application/json",
			fmt.Sprintf(`{"order_id":%q,"kind":"pair"}`, deterministicTestUUIDv4("ns-later", 1)),
			`{"from":"later"}`,
			recAt.Add(50*time.Millisecond),
		)
		mLater.TestModeInfo.IsFiltered = true
		mLater.TestModeInfo.Lifetime = models.LifetimePerTest

		mEarlier := makeDynHTTPMock("nonshared-earlier", http.MethodPost, "pair.local", "/orders", "application/json",
			fmt.Sprintf(`{"order_id":%q,"kind":"pair"}`, deterministicTestUUIDv4("ns-earlier", 1)),
			`{"from":"earlier"}`,
			recAt,
		)
		mEarlier.TestModeInfo.IsFiltered = true
		mEarlier.TestModeInfo.Lifetime = models.LifetimePerTest

		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{mLater, mEarlier}, replayNow, "")
		liveBody := fmt.Sprintf(`{"order_id":%q,"kind":"pair"}`, deterministicTestUUIDv4("ns-live", 1))
		if st, b := sendOneDoorHTTP(t, h, mm, http.MethodPost, "pair.local", "/orders", "application/json", liveBody, nil, models.OutgoingOptions{}); st != http.StatusOK || b != `{"from":"earlier"}` {
			t.Fatalf("non-shared same test: status=%d body=%q, want 200 earlier", st, b)
		}
	})
}
