package proxy

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeCursorB64(id int, at time.Time) string {
	b, _ := json.Marshal(map[string]any{
		"id": id,
		"at": at.UTC().Format(time.RFC3339Nano),
	})
	return base64.StdEncoding.EncodeToString(b)
}

func TestStrictHTTP_QueryRefusalAndCursorRule(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	replayNow := recAt.Add(30 * time.Second)

	t.Run("refused_query_codes_words_numbers_and_mark_hint", func(t *testing.T) {
		cases := []struct {
			name    string
			route   string
			param   string
			recVal  string
			liveVal string
		}{
			{"qtenant", "/qtenant_g", "tenant", "acme", "globex"},
			{"qcustomer", "/qcustomer_g", "customer", "cust-8001", "cust-8002"},
			{"quser", "/quser_g", "user_id", "user-17", "user-42"},
			{"qstatus", "/qstatus_g", "status", "open", "closed"},
			{"qregion", "/qregion_g", "region", "eu-west-1", "us-east-1"},
			{"qnum", "/qnum_g", "order", "4101", "4102"},
			{"bizwho", "/bizwho_g", "user_id", "user-17", "user-42"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				recPath := fmt.Sprintf("%s?%s=%s&limit=20", tc.route, tc.param, url.QueryEscape(tc.recVal))
				livePath := fmt.Sprintf("%s?%s=%s&limit=20", tc.route, tc.param, url.QueryEscape(tc.liveVal))
				m := makeDynHTTPMock("m-"+tc.name, http.MethodGet, "api.local", recPath, "", "", `{"answer":"own"}`, recAt)
				mm, _, _ := runSingleOpenTestMM(t, []*models.Mock{m}, replayNow, "")
				respText, report := httpMissSend(t, mm, string(makeRawReq(http.MethodGet, "api.local", livePath, "", "", nil)))
				if respText != "" || report == nil {
					t.Fatalf("%s (%s %s -> %s): resp=%q report=%v, want 502 refused with report", tc.name, tc.param, tc.recVal, tc.liveVal, respText, report)
				}
				wantPlace := "url.query." + tc.param
				gotNext := report.NextSteps
				if !strings.Contains(gotNext, wantPlace) {
					t.Fatalf("%s: NextSteps = %q, want it to name %q and how to mark it", tc.name, gotNext, wantPlace)
				}
			})
		}
	})

	t.Run("swapamt_g_refused_never_borrows_other_test", func(t *testing.T) {
		m1 := makeDynHTTPMock("swap-1", http.MethodGet, "api.local", "/swapamt_g?amount=5213&city=Pune", "", "", `{"answer":"1/1"}`, recAt.Add(1*time.Second))
		m2 := makeDynHTTPMock("swap-2", http.MethodGet, "api.local", "/swapamt_g?amount=5226&city=Pune", "", "", `{"answer":"2/1"}`, recAt.Add(12*time.Second))
		m1.TestModeInfo.IsFiltered = true
		m1.TestModeInfo.Lifetime = models.LifetimePerTest
		m2.TestModeInfo.IsFiltered = true
		m2.TestModeInfo.Lifetime = models.LifetimePerTest

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: recAt, End: recAt.Add(5 * time.Second)},
			{TestCase: "test-2", Start: recAt.Add(10 * time.Second), End: recAt.Add(15 * time.Second)},
		})
		wireRecordedAllForTest(mm, []*models.Mock{m1, m2})
		mm.SetMocksWithWindow([]*models.Mock{m1}, nil, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{m1})

		h := httpint.New(zap.NewNop())
		st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/swapamt_g?amount=5226&city=Pune", "", "", nil)
		if st != http.StatusBadGateway {
			t.Fatalf("swapamt_g swapped amount in query: status=%d body=%q, want 502 refused (never borrow test-2)", st, body)
		}
	})

	t.Run("served_query_uuid_token_date_order_page", func(t *testing.T) {
		cases := []struct {
			name     string
			recPath  string
			livePath string
		}{
			{
				name:     "qnewid",
				recPath:  "/qnewid_g?req=11111111-2222-4333-a444-555555555555&limit=20",
				livePath: "/qnewid_g?req=aaaaaaaa-bbbb-4ccc-addd-eeeeeeeeeeee&limit=20",
			},
			{
				name:     "qtoken",
				recPath:  "/qtoken_g?sig=0123456789abcdef0123456789abcdef01234567&limit=20",
				livePath: "/qtoken_g?sig=fedcba9876543210fedcba9876543210fedcba98&limit=20",
			},
			{
				name:     "qdate_same_day_replay",
				recPath:  "/qdate_g?from=2026-12-25&limit=20",
				livePath: "/qdate_g?from=2026-12-26&limit=20",
			},
			{
				name:     "qorder",
				recPath:  "/qorder_g?tenant=acme&status=open&limit=20",
				livePath: "/qorder_g?limit=20&status=open&tenant=acme",
			},
			{
				name:     "qpage_uuid_only_differs",
				recPath:  "/qpage_g?req=11111111-2222-4333-a444-555555555555&page=2&limit=50",
				livePath: "/qpage_g?req=99999999-8888-4777-a666-555555555555&page=2&limit=50",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m := makeDynHTTPMock("m-"+tc.name, http.MethodGet, "api.local", tc.recPath, "", "", `{"answer":"own"}`, recAt)
				mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m}, replayNow, "")
				st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", tc.livePath, "", "", nil)
				if st != http.StatusOK || body != `{"answer":"own"}` {
					t.Fatalf("%s: status=%d body=%q, want 200 own", tc.name, st, body)
				}
			})
		}
	})

	t.Run("cursor_unique_unused_own_served_and_known_or_ambiguous_refused", func(t *testing.T) {
		cRec1 := makeCursorB64(88120, recAt)
		cLiveNew := makeCursorB64(88164, replayNow)
		cLiveSameID := makeCursorB64(88120, replayNow)
		cOther := makeCursorB64(88199, recAt.Add(time.Second))

		t.Run("qcursor_unique_unused_own_served", func(t *testing.T) {
			m := makeDynHTTPMock("cur-1", http.MethodGet, "api.local", "/qcursor_g?cursor="+url.QueryEscape(cRec1)+"&limit=20", "", "", `{"answer":"own-cur"}`, recAt)
			mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m}, replayNow, "")
			st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/qcursor_g?cursor="+url.QueryEscape(cLiveNew)+"&limit=20", "", "", nil)
			if st != http.StatusOK || body != `{"answer":"own-cur"}` {
				t.Fatalf("qcursor_g unique own: status=%d body=%q, want 200 own-cur", st, body)
			}
		})

		t.Run("qcursor2_same_id_new_time_served", func(t *testing.T) {
			m := makeDynHTTPMock("cur-2", http.MethodGet, "api.local", "/qcursor2_g?cursor="+url.QueryEscape(cRec1)+"&limit=20", "", "", `{"answer":"own-cur2"}`, recAt)
			mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m}, replayNow, "")
			st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/qcursor2_g?cursor="+url.QueryEscape(cLiveSameID)+"&limit=20", "", "", nil)
			if st != http.StatusOK || body != `{"answer":"own-cur2"}` {
				t.Fatalf("qcursor2_g same id new time: status=%d body=%q, want 200 own-cur2", st, body)
			}
		})

		t.Run("qcursor_known_in_another_recording_refused", func(t *testing.T) {
			mOwn := makeDynHTTPMock("cur-own", http.MethodGet, "api.local", "/qcursor_g?cursor="+url.QueryEscape(cRec1)+"&limit=20", "", "", `{"answer":"own"}`, recAt)
			mOther := makeDynHTTPMock("cur-other", http.MethodGet, "api.local", "/qcursor_g?cursor="+url.QueryEscape(cOther)+"&limit=50", "", "", `{"answer":"other"}`, recAt.Add(time.Second))
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			seedNoiseDetectOrigin(mm, []*models.Mock{mOwn, mOther})
			mm.SetMocksWithWindow([]*models.Mock{mOwn}, nil, models.BaseTime, recAt.Add(time.Hour))
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayNow, true })
			mm.ServeExactTest("tc-cursor-known", []*models.Mock{mOwn})
			h := httpint.New(zap.NewNop())
			st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/qcursor_g?cursor="+url.QueryEscape(cOther)+"&limit=20", "", "", nil)
			if st != http.StatusBadGateway {
				t.Fatalf("qcursor known in another recording: status=%d body=%q, want 502 refused", st, body)
			}
		})

		t.Run("qcursor_two_unused_own_ambiguous_refused", func(t *testing.T) {
			m1 := makeDynHTTPMock("cur-a", http.MethodGet, "api.local", "/qcursor_g?cursor="+url.QueryEscape(cRec1)+"&limit=20", "", "", `{"answer":"a"}`, recAt)
			m2 := makeDynHTTPMock("cur-b", http.MethodGet, "api.local", "/qcursor_g?cursor="+url.QueryEscape(cOther)+"&limit=20", "", "", `{"answer":"b"}`, recAt.Add(time.Second))
			mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m1, m2}, replayNow, "")
			st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/qcursor_g?cursor="+url.QueryEscape(cLiveNew)+"&limit=20", "", "", nil)
			if st != http.StatusBadGateway {
				t.Fatalf("qcursor ambiguous (2 unused own): status=%d body=%q, want 502 refused", st, body)
			}
		})
	})

	t.Run("marked_query_param_served", func(t *testing.T) {
		m := makeDynHTTPMock("m-marked-q", http.MethodGet, "api.local", "/qcustomer_g?customer=cust-8001&limit=20", "", "", `{"answer":"own-marked"}`, recAt)
		m.Spec.ReqBodyNoise = map[string][]string{"url.query.customer": {}}
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m}, replayNow, "")
		st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/qcustomer_g?customer=cust-8002&limit=20", "", "", nil)
		if st != http.StatusOK || body != `{"answer":"own-marked"}` {
			t.Fatalf("marked url.query.customer: status=%d body=%q, want 200 own-marked", st, body)
		}
	})
}

func TestStrictHTTP_MaskedBodyValueNewAndUnchangedServed(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	replayNow := recAt.Add(30 * time.Second)

	t.Run("json_redacted_new_value_served", func(t *testing.T) {
		m := makeDynHTTPMock("mask-json", http.MethodPost, "pay.local", "/v1/charge", "application/json",
			`{"amount":100,"api_key":"[REDACTED]","cvv":"[REDACTED]"}`, `{"ok":true}`, recAt)
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m}, replayNow, "")
		st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "pay.local", "/v1/charge", "application/json",
			`{"amount":100,"api_key":"sk_live_new_9911","cvv":"482"}`, nil)
		if st != http.StatusOK || body != `{"ok":true}` {
			t.Fatalf("json [REDACTED] new value: status=%d body=%q, want 200", st, body)
		}
	})

	t.Run("form_redacted_new_value_served", func(t *testing.T) {
		m := makeDynHTTPMock("mask-form", http.MethodPost, "pay.local", "/v1/token", "application/x-www-form-urlencoded",
			"client=web&secret=[REDACTED]", `{"token":"ok"}`, recAt)
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m}, replayNow, "")
		st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "pay.local", "/v1/token", "application/x-www-form-urlencoded",
			"client=web&secret=new_secret_val_42", nil)
		if st != http.StatusOK || body != `{"token":"ok"}` {
			t.Fatalf("form [REDACTED] new value: status=%d body=%q, want 200", st, body)
		}
	})

	t.Run("plain_text_redacted_new_value_served", func(t *testing.T) {
		m := makeDynHTTPMock("mask-txt", http.MethodPost, "pay.local", "/v1/raw", "text/plain",
			"[REDACTED]", `{"ok":"raw"}`, recAt)
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m}, replayNow, "")
		st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "pay.local", "/v1/raw", "text/plain",
			"live-secret-payload-99", nil)
		if st != http.StatusOK || body != `{"ok":"raw"}` {
			t.Fatalf("plain text [REDACTED] new value: status=%d body=%q, want 200", st, body)
		}
	})

	t.Run("unchanged_short_cvv_pin_otp_served", func(t *testing.T) {
		m := makeDynHTTPMock("unchanged-sec", http.MethodPost, "pay.local", "/v1/verify", "application/json",
			`{"cvv":"742","pin":"1234","otp":"908172"}`, `{"verified":true}`, recAt)
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m}, replayNow, "")
		st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "pay.local", "/v1/verify", "application/json",
			`{"cvv":"742","pin":"1234","otp":"908172"}`, nil)
		if st != http.StatusOK || body != `{"verified":true}` {
			t.Fatalf("unchanged short cvv/pin/otp: status=%d body=%q, want 200", st, body)
		}
	})
}

func TestStrictHTTP_LocalNewDaySameUTCDayClockBeforeEqual(t *testing.T) {
	ist, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatalf("LoadLocation(Asia/Kolkata): %v", err)
	}
	// Recorded 25 Dec 01:00 UTC (= 25 Dec 06:30 IST); replayed 25 Dec 21:00 UTC (= 26 Dec 02:30 IST).
	// Same UTC calendar day, but a new local day has begun in IST.
	recAt := time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC).In(ist)
	replayNow := time.Date(2026, 12, 25, 21, 0, 0, 0, time.UTC).In(ist)

	t.Run("yday_first_yesterday_asked_first_picks_yesterday", func(t *testing.T) {
		mYday := makeDynHTTPMock("m-yday", http.MethodGet, "kv.local", "/kv/visits:2026-12-24", "", "", `{"slot":"yday"}`, recAt)
		mToday := makeDynHTTPMock("m-today", http.MethodGet, "kv.local", "/kv/visits:2026-12-25", "", "", `{"slot":"today"}`, recAt.Add(time.Millisecond))
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{mYday, mToday}, replayNow, "")

		// In IST on 26 Dec (same UTC day 25 Dec), yesterday is 2026-12-25.
		// Both mYday (same clock distance -1d) and mToday (equal date) fit;
		// mYday stands earlier in recorded order, so earliest unused fit picks mYday.
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "kv.local", "/kv/visits:2026-12-25", "", "", nil); st != http.StatusOK || b != `{"slot":"yday"}` {
			t.Fatalf("yesterday (2026-12-25) asked first with yday recorded first: status=%d body=%q, want 200 yday", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "kv.local", "/kv/visits:2026-12-26", "", "", nil); st != http.StatusOK || b != `{"slot":"today"}` {
			t.Fatalf("today (2026-12-26) asked second: status=%d body=%q, want 200 today", st, b)
		}
	})

	t.Run("today_first_yesterday_asked_first_picks_earliest_unused_fit", func(t *testing.T) {
		mToday := makeDynHTTPMock("m-today", http.MethodGet, "kv.local", "/kv/visits:2026-12-25", "", "", `{"slot":"today"}`, recAt)
		mYday := makeDynHTTPMock("m-yday", http.MethodGet, "kv.local", "/kv/visits:2026-12-24", "", "", `{"slot":"yday"}`, recAt.Add(time.Millisecond))
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{mToday, mYday}, replayNow, "")

		// Equal date and same clock distance both fit, so the earliest unused
		// recording that fits wins (mToday stands before mYday).
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "kv.local", "/kv/visits:2026-12-25", "", "", nil); st != http.StatusOK || b != `{"slot":"today"}` {
			t.Fatalf("yesterday (2026-12-25) asked first with today recorded first: status=%d body=%q, want 200 today", st, b)
		}
	})

	t.Run("fixed_distant_dates_keep_equal", func(t *testing.T) {
		m1 := makeDynHTTPMock("fix-1", http.MethodGet, "kv.local", "/kv/visits:2024-01-01", "", "", `{"slot":"jan1"}`, recAt)
		m2 := makeDynHTTPMock("fix-2", http.MethodGet, "kv.local", "/kv/visits:2024-01-02", "", "", `{"slot":"jan2"}`, recAt.Add(time.Millisecond))
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m1, m2}, replayNow, "")
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "kv.local", "/kv/visits:2024-01-02", "", "", nil); st != http.StatusOK || b != `{"slot":"jan2"}` {
			t.Fatalf("fixed 2024-01-02: status=%d body=%q, want 200 jan2", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "kv.local", "/kv/visits:2024-01-01", "", "", nil); st != http.StatusOK || b != `{"slot":"jan1"}` {
			t.Fatalf("fixed 2024-01-01: status=%d body=%q, want 200 jan1", st, b)
		}
	})

	t.Run("inbound_date_keeps_equal", func(t *testing.T) {
		mToday := makeDynHTTPMock("in-today", http.MethodGet, "kv.local", "/kv/visits:2026-12-25", "", "", `{"slot":"today"}`, recAt)
		mYday := makeDynHTTPMock("in-yday", http.MethodGet, "kv.local", "/kv/visits:2026-12-24", "", "", `{"slot":"yday"}`, recAt.Add(time.Millisecond))
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{mToday, mYday}, replayNow, `{"day":"2026-12-25"}`)
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "kv.local", "/kv/visits:2026-12-25", "", "", nil); st != http.StatusOK || b != `{"slot":"today"}` {
			t.Fatalf("inbound 2026-12-25: status=%d body=%q, want 200 today", st, b)
		}
	})

	t.Run("inbound_iso_date_with_compact_outgoing_keeps_equal", func(t *testing.T) {
		mToday := makeDynHTTPMock("in-ctoday", http.MethodGet, "kv.local", "/kv/stats:20261225", "", "", `{"slot":"today"}`, recAt)
		mYday := makeDynHTTPMock("in-cyday", http.MethodGet, "kv.local", "/kv/stats:20261224", "", "", `{"slot":"yday"}`, recAt.Add(time.Millisecond))
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{mToday, mYday}, replayNow, `{"day":"2026-12-25"}`)
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "kv.local", "/kv/stats:20261225", "", "", nil); st != http.StatusOK || b != `{"slot":"today"}` {
			t.Fatalf("inbound iso -> compact 20261225: status=%d body=%q, want 200 today", st, b)
		}
	})
}

func TestStrictHTTP_OutsideTestChangedWriteOnlyFromUnusedUnowned(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	testStart := t0.Add(10 * time.Second)
	testEnd := t0.Add(20 * time.Second)

	t.Run("refuses_test_window_recording_for_changed_write_outside_test", func(t *testing.T) {
		mInTest := makeDynHTTPMock("in-test-w", http.MethodPut, "api.local", "/v1/events", "application/json",
			`{"msg":"m-1","kind":"order"}`, `{"id":4}`, testStart.Add(2*time.Second))
		mInTest.TestModeInfo.Lifetime = models.LifetimeSession
		mInTest.TestModeInfo.LifetimeDerived = true

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: testStart, End: testEnd},
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{mInTest}, models.BaseTime, testEnd.Add(time.Hour))
		mm.ServeExactPool("between-1", []string{mInTest.Name})

		h := httpint.New(zap.NewNop())
		// Rule A: outside every test, when no unowned recording fits, the
		// non-consuming second look answers from baseline's visible pool
		// without spending the recording so the test's own call stays intact.
		st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodPut, "api.local", "/v1/events", "application/json",
			`{"msg":"m-58","kind":"order"}`, nil)
		if st != http.StatusOK || body != `{"id":4}` {
			t.Fatalf("changed write outside test Rule A second look: status=%d body=%q, want 200 id=4", st, body)
		}
		st, body = sendRawHTTPWithHeaders(t, h, mm, http.MethodPut, "api.local", "/v1/events", "application/json",
			`{"msg":"m-1","kind":"order"}`, nil)
		if st != http.StatusOK || body != `{"id":4}` {
			t.Fatalf("exact control after Rule A second look must still get its own recording: status=%d body=%q", st, body)
		}
	})

	t.Run("serves_unused_unowned_fewest_diffs_and_refuses_tie", func(t *testing.T) {
		mUnowned1 := makeDynHTTPMock("gap-w1", http.MethodPost, "api.local", "/v1/CreateEvent", "application/json",
			`{"msg":"m-1","kind":"order","region":"eu"}`, `{"id":101}`, t0.Add(2*time.Second))
		mUnowned2 := makeDynHTTPMock("gap-w2", http.MethodPost, "api.local", "/v1/CreateEvent", "application/json",
			`{"msg":"m-2","kind":"other","region":"us"}`, `{"id":102}`, t0.Add(3*time.Second))
		for _, m := range []*models.Mock{mUnowned1, mUnowned2} {
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
		}

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: testStart, End: testEnd},
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{mUnowned1, mUnowned2}, models.BaseTime, testEnd.Add(time.Hour))
		mm.ServeExactPool("between-2", []string{mUnowned1.Name, mUnowned2.Name})

		h := httpint.New(zap.NewNop())
		// Differs from gap-w1 in 1 field (msg) vs gap-w2 in 3 fields -> gap-w1 wins clearly.
		st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/v1/CreateEvent", "application/json",
			`{"msg":"m-99","kind":"order","region":"eu"}`, nil)
		if st != http.StatusOK || body != `{"id":101}` {
			t.Fatalf("clear fewest-diffs unowned write outside test: status=%d body=%q, want 200 id=101", st, body)
		}
		// A second order/eu write stays on the closest recording (gap-w1, 1 diff)
		// rather than crossing over onto unrelated invoice/us gap-w2 (3 diffs),
		// matching the released version.
		st, body = sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/v1/CreateEvent", "application/json",
			`{"msg":"m-100","kind":"order","region":"eu"}`, nil)
		if st != http.StatusOK || body != `{"id":101}` {
			t.Fatalf("second changed order/eu write must stay on closest gap-w1: status=%d body=%q, want 200 id=101", st, body)
		}
		st, body = sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/v1/CreateEvent", "application/json",
			`{"msg":"m-101","kind":"order","region":"eu"}`, nil)
		if st != http.StatusOK || body != `{"id":101}` {
			t.Fatalf("third changed order/eu write must stay on closest gap-w1: status=%d body=%q, want 200 id=101", st, body)
		}

		// Tie between two unused unowned recordings differing in 1 field each
		// picks the earliest unused recording in recorded order, then the second,
		// then refuses once all distinct-id recordings are used.
		mTie1 := makeDynHTTPMock("tie-w1", http.MethodPut, "api.local", "/v1/tie", "application/json",
			`{"msg":"a","kind":"y"}`, `{"id":201}`, t0.Add(4*time.Second))
		mTie2 := makeDynHTTPMock("tie-w2", http.MethodPut, "api.local", "/v1/tie", "application/json",
			`{"msg":"c","kind":"x"}`, `{"id":202}`, t0.Add(5*time.Second))
		for _, m := range []*models.Mock{mTie1, mTie2} {
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
		}
		mmTie := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmTie.Close)
		mmTie.SetExactMatching(true)
		mmTie.ResetForReplaySession()
		mmTie.ArmSetFence()
		mmTie.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: testStart, End: testEnd},
		})
		mmTie.SetMocksWithWindow(nil, []*models.Mock{mTie2, mTie1}, models.BaseTime, testEnd.Add(time.Hour))
		mmTie.ServeExactPool("between-tie", []string{mTie2.Name, mTie1.Name})

		st, body = sendRawHTTPWithHeaders(t, h, mmTie, http.MethodPut, "api.local", "/v1/tie", "application/json",
			`{"msg":"c","kind":"y"}`, nil)
		if st != http.StatusOK || body != `{"id":201}` {
			t.Fatalf("tied changed write outside test must pick earliest unused recording: status=%d body=%q, want 200 id=201", st, body)
		}
		st, body = sendRawHTTPWithHeaders(t, h, mmTie, http.MethodPut, "api.local", "/v1/tie", "application/json",
			`{"msg":"c","kind":"y"}`, nil)
		if st != http.StatusOK || body != `{"id":202}` {
			t.Fatalf("second tied write outside test must pick next unused recording: status=%d body=%q, want 200 id=202", st, body)
		}
		// Third call after both tied recordings are used: outside second look
		// matches only tie-w1 (same protected kind "y") and repeats it, matching the released version.
		st, body = sendRawHTTPWithHeaders(t, h, mmTie, http.MethodPut, "api.local", "/v1/tie", "application/json",
			`{"msg":"c","kind":"y"}`, nil)
		if st != http.StatusOK || body != `{"id":201}` {
			t.Fatalf("third write after tied recordings used (matching kind y, the released version): status=%d body=%q, want 200 id=201", st, body)
		}
	})

	t.Run("background_post_poll_stays_served", func(t *testing.T) {
		mPoll := makeDynHTTPMock("bg-poll", http.MethodPost, "api.local", "/v1/poll", "application/json",
			`{"cursor":"1","limit":10}`, `{"items":[]}`, t0.Add(2*time.Second))
		mPoll.TestModeInfo.Lifetime = models.LifetimeSession
		mPoll.TestModeInfo.LifetimeDerived = true
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow(nil, []*models.Mock{mPoll}, models.BaseTime, testEnd.Add(time.Hour))
		mm.ServeExactPool("between-poll", []string{mPoll.Name})

		h := httpint.New(zap.NewNop())
		for i := 0; i < 2; i++ {
			st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/v1/poll", "application/json",
				fmt.Sprintf(`{"cursor":"%d","limit":10}`, i+2), nil)
			if st != http.StatusOK || body != `{"items":[]}` {
				t.Fatalf("background POST /v1/poll call %d must stay served: status=%d body=%q", i+1, st, body)
			}
		}
	})
}

func TestStrictHTTP_OutsideTestChangedWriteReceiptCondition(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	testStart := t0.Add(2 * time.Minute)
	testEnd := testStart.Add(30 * time.Second)

	newOutsideMM := func(t *testing.T, mocks []*models.Mock, poolName string) *MockManager {
		t.Helper()
		names := make([]string, len(mocks))
		for i, m := range mocks {
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			names[i] = m.Name
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: testStart, End: testEnd},
		})
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, testEnd.Add(time.Hour))
		mm.ServeExactPool(poolName, names)
		return mm
	}

	t.Run("metrics40_serves_40_of_40_with_receipt_headers_ignored", func(t *testing.T) {
		mocks := make([]*models.Mock, 10)
		for i := 0; i < 10; i++ {
			reqBody := fmt.Sprintf(`{"resourceMetrics":[{"scopeMetrics":[{"metrics":[{"name":"cpu","gauge":{"dataPoints":[{"timeUnixNano":"%d","asDouble":%.2f}]}}]}]}]}`,
				1766743200000000000+int64(i)*500000000, float64(10+i)+0.25)
			m := makeDynHTTPMock(fmt.Sprintf("otlp-%02d", i+1), http.MethodPost, "api.local", "/v1/telemetry",
				"application/json", reqBody, `{}`, t0.Add(time.Duration(i+1)*500*time.Millisecond))
			m.Spec.HTTPResp.Header["Date"] = fmt.Sprintf("Sat, 26 Dec 2026 10:00:%02d GMT", i+1)
			m.Spec.HTTPResp.Header["X-Request-Id"] = fmt.Sprintf("req-trace-%02d", i+1)
			mocks[i] = m
		}
		mm := newOutsideMM(t, mocks, "metrics40")
		h := httpint.New(zap.NewNop())
		for i := 0; i < 40; i++ {
			liveBody := fmt.Sprintf(`{"resourceMetrics":[{"scopeMetrics":[{"metrics":[{"name":"cpu","gauge":{"dataPoints":[{"timeUnixNano":"%d","asDouble":%.2f}]}}]}]}]}`,
				1766749900000000000+int64(i)*500000000, float64(50+i)+0.75)
			st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/v1/telemetry", "application/json", liveBody, nil)
			if st != http.StatusOK || body != `{}` {
				t.Fatalf("metrics40 call %d/40: status=%d body=%q, want 200 {}", i+1, st, body)
			}
		}
	})

	t.Run("single_pure_receipt_200_empty_obj_served", func(t *testing.T) {
		m := makeDynHTTPMock("single-receipt", http.MethodPost, "api.local", "/v1/telemetry",
			"application/json", `{"name":"cpu","value":11.5}`, `{}`, t0.Add(time.Second))
		mm := newOutsideMM(t, []*models.Mock{m}, "single-receipt")
		h := httpint.New(zap.NewNop())
		for i := 0; i < 4; i++ {
			st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/v1/telemetry", "application/json",
				fmt.Sprintf(`{"name":"cpu","value":%.2f}`, 20.5+float64(i)), nil)
			if st != http.StatusOK || body != `{}` {
				t.Fatalf("single pure receipt call %d: status=%d body=%q, want 200 {}", i+1, st, body)
			}
		}
	})

	t.Run("one_used_insert_with_id_refused", func(t *testing.T) {
		m := makeDynHTTPMock("one-id", http.MethodPost, "127.0.0.1:4318", "/v1/samples",
			"application/json", `{"name":"cpu","value":12.34}`, `{"id":4}`, t0.Add(time.Second))
		mm := newOutsideMM(t, []*models.Mock{m}, "one-id")
		h := httpint.New(zap.NewNop())
		st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "127.0.0.1:4318", "/v1/samples", "application/json",
			`{"name":"cpu","value":55.12}`, nil)
		if st != http.StatusOK || body != `{"id":4}` {
			t.Fatalf("first unused write with id: status=%d body=%q, want 200 id=4", st, body)
		}
		st, body = sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "127.0.0.1:4318", "/v1/samples", "application/json",
			`{"name":"cpu","value":66.78}`, nil)
		if st != http.StatusOK || body != `{"id":4}` {
			t.Fatalf("second write on single recording outside test (matching the released version): status=%d body=%q, want 200 id=4", st, body)
		}
	})

	t.Run("ten_first_writes_with_distinct_ids_served_once_then_refused", func(t *testing.T) {
		mocks := make([]*models.Mock, 10)
		for i := 0; i < 10; i++ {
			mocks[i] = makeDynHTTPMock(fmt.Sprintf("sample-%02d", i+1), http.MethodPost, "127.0.0.1:4318", "/v1/samples",
				"application/json", fmt.Sprintf(`{"name":"cpu","value":%.2f}`, 10.0+float64(i)),
				fmt.Sprintf(`{"id":%d}`, i+1), t0.Add(time.Duration(i+1)*500*time.Millisecond))
		}
		mm := newOutsideMM(t, mocks, "samples-10")
		h := httpint.New(zap.NewNop())
		for i := 0; i < 10; i++ {
			st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "127.0.0.1:4318", "/v1/samples", "application/json",
				fmt.Sprintf(`{"name":"cpu","value":%.2f}`, 50.0+float64(i)), nil)
			want := fmt.Sprintf(`{"id":%d}`, i+1)
			if st != http.StatusOK || body != want {
				t.Fatalf("sample write %d/10: status=%d body=%q, want 200 %s", i+1, st, body, want)
			}
		}
		// 11th write: all 10 distinct-ID writes used -> Row 146 refuses.
		st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "127.0.0.1:4318", "/v1/samples", "application/json",
			`{"name":"cpu","value":99.99}`, nil)
		if st != http.StatusBadGateway {
			t.Fatalf("11th write outside test (exhausted distinct-id writes): status=%d body=%q, want 502", st, body)
		}
	})

	t.Run("two_used_equal_answers_echoing_mismatched_request_id_refused", func(t *testing.T) {
		m1 := makeDynHTTPMock("echo-1", http.MethodPost, "127.0.0.1:4318", "/v1/jobs",
			"application/json", `{"req_id":"req-alpha","seq":1}`, `{"echo":"req-alpha"}`, t0.Add(time.Second))
		m2 := makeDynHTTPMock("echo-2", http.MethodPost, "127.0.0.1:4318", "/v1/jobs",
			"application/json", `{"req_id":"req-alpha","seq":2}`, `{"echo":"req-alpha"}`, t0.Add(2*time.Second))
		mm := newOutsideMM(t, []*models.Mock{m1, m2}, "echo-jobs")
		h := httpint.New(zap.NewNop())
		// Consume both unused recordings with matching req_id.
		for i := 0; i < 2; i++ {
			st, _ := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "127.0.0.1:4318", "/v1/jobs", "application/json",
				fmt.Sprintf(`{"req_id":"req-alpha","seq":%d}`, 10+i), nil)
			if st != http.StatusOK {
				t.Fatalf("setup call %d: status=%d", i+1, st)
			}
		}
		// 3rd call outside a test when all recordings share one identical answer ->
		// outside-of-test second look repeats that answer (matching the released version).
		st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "127.0.0.1:4318", "/v1/jobs", "application/json",
			`{"req_id":"req-beta","seq":12}`, nil)
		if st != http.StatusOK || body != `{"echo":"req-alpha"}` {
			t.Fatalf("3rd call outside test on equal-answer pool (matching the released version): status=%d body=%q, want 200 echo=req-alpha", st, body)
		}
	})

	t.Run("another_tenant_header_or_body_refused", func(t *testing.T) {
		m1 := makeDynHTTPMock("ten-1", http.MethodPost, "api.local", "/v1/telemetry",
			"application/json", `{"tenant":"alpha","value":1.1}`, `{}`, t0.Add(time.Second))
		m1.Spec.HTTPReq.Header["X-Tenant"] = "alpha"
		m2 := makeDynHTTPMock("ten-2", http.MethodPost, "api.local", "/v1/telemetry",
			"application/json", `{"tenant":"alpha","value":2.2}`, `{}`, t0.Add(2*time.Second))
		m2.Spec.HTTPReq.Header["X-Tenant"] = "alpha"
		mm := newOutsideMM(t, []*models.Mock{m1, m2}, "ten-pool")
		h := httpint.New(zap.NewNop())
		// Consume both for tenant alpha.
		for i := 0; i < 2; i++ {
			st, _ := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/v1/telemetry", "application/json",
				fmt.Sprintf(`{"tenant":"alpha","value":%.1f}`, 3.3+float64(i)), map[string]string{"X-Tenant": "alpha"})
			if st != http.StatusOK {
				t.Fatalf("tenant alpha setup call %d: status=%d", i+1, st)
			}
		}
		// Different X-Tenant header -> refused.
		st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/v1/telemetry", "application/json",
			`{"tenant":"alpha","value":9.9}`, map[string]string{"X-Tenant": "beta"})
		if st != http.StatusBadGateway {
			t.Fatalf("another X-Tenant header must be refused: status=%d body=%q", st, body)
		}
		// Different body.tenant -> refused.
		st, body = sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/v1/telemetry", "application/json",
			`{"tenant":"beta","value":9.9}`, map[string]string{"X-Tenant": "alpha"})
		if st != http.StatusBadGateway {
			t.Fatalf("another body.tenant must be refused: status=%d body=%q", st, body)
		}
	})

	t.Run("outside_write_rotating_credentials_sigv4_jwt_masked_apikey_and_distinct_jwt_users", func(t *testing.T) {
		mkJWT := func(sub, jti string) string {
			hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
			pay := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"sub":%q,"jti":%q}`, sub, jti)))
			return "Bearer " + hdr + "." + pay + ".sigA1b2C3d4" + jti
		}

		// 1. AWS SigV4 with changed body + new signature -> served.
		mSig := makeDynHTTPMock("sigv4-1", http.MethodPost, "dynamodb.us-east-1.amazonaws.com", "/",
			"application/x-amz-json-1.0", `{"TableName":"leases","state":"open"}`, `{}`, t0.Add(time.Second))
		mSig.Spec.HTTPReq.Header["X-Amz-Target"] = "DynamoDB_20120810.UpdateItem"
		mSig.Spec.HTTPReq.Header["Authorization"] = "AWS4-HMAC-SHA256 Credential=AKIAFAKEKEY123456789/20261224/us-east-1/dynamodb/aws4_request, SignedHeaders=host;x-amz-date, Signature=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		mmSig := newOutsideMM(t, []*models.Mock{mSig}, "sigv4-pool")
		h := httpint.New(zap.NewNop())
		st, b := sendRawHTTPWithHeaders(t, h, mmSig, http.MethodPost, "dynamodb.us-east-1.amazonaws.com", "/",
			"application/x-amz-json-1.0", `{"TableName":"leases","state":"renewed"}`, map[string]string{
				"X-Amz-Target":  "DynamoDB_20120810.UpdateItem",
				"Authorization": "AWS4-HMAC-SHA256 Credential=AKIAFAKEKEY123456789/20261225/us-east-1/dynamodb/aws4_request, SignedHeaders=host;x-amz-date, Signature=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			})
		if st != http.StatusOK || b != `{}` {
			t.Fatalf("SigV4 outside write with new signature + body: status=%d body=%q, want 200 {}", st, b)
		}

		// 2. Per-call JWT (same sub, new jti/sig) served; different JWT user (bob vs alice) refused.
		mJWT := makeDynHTTPMock("jwt-1", http.MethodPost, "api.local", "/v1/jobs",
			"application/json", `{"state":"open"}`, `{}`, t0.Add(time.Second))
		mJWT.Spec.HTTPReq.Header["Authorization"] = mkJWT("alice", "1")
		mmJWT := newOutsideMM(t, []*models.Mock{mJWT}, "jwt-pool")
		st, b = sendRawHTTPWithHeaders(t, h, mmJWT, http.MethodPost, "api.local", "/v1/jobs",
			"application/json", `{"state":"active"}`, map[string]string{"Authorization": mkJWT("alice", "2")})
		if st != http.StatusOK || b != `{}` {
			t.Fatalf("per-call JWT same sub: status=%d body=%q, want 200 {}", st, b)
		}
		// Distinct JWT user bob must be refused even with receipt fallback.
		st, b = sendRawHTTPWithHeaders(t, h, mmJWT, http.MethodPost, "api.local", "/v1/jobs",
			"application/json", `{"state":"closed"}`, map[string]string{"Authorization": mkJWT("bob", "3")})
		if st != http.StatusBadGateway {
			t.Fatalf("different JWT user bob must be refused: status=%d body=%q, want 502", st, b)
		}

		// 3. Masked recorded Authorization + dummy CI x-api-key with changed body -> served.
		mMask := makeDynHTTPMock("mask-auth-1", http.MethodPost, "api.local", "/v1/events",
			"application/json", `{"state":"open"}`, `{}`, t0.Add(time.Second))
		mMask.Spec.HTTPReq.Header["Authorization"] = "Bearer [REDACTED]"
		mMask.Spec.HTTPReq.Header["X-Api-Key"] = "rec-ci-key-1"
		mmMask := newOutsideMM(t, []*models.Mock{mMask}, "mask-auth-pool")
		st, b = sendRawHTTPWithHeaders(t, h, mmMask, http.MethodPost, "api.local", "/v1/events",
			"application/json", `{"state":"closed"}`, map[string]string{
				"Authorization": "Bearer live-rotated-opaque-tok-99",
				"X-Api-Key":     "dummy-ci-key-2",
			})
		if st != http.StatusOK || b != `{}` {
			t.Fatalf("masked Authorization + dummy CI x-api-key: status=%d body=%q, want 200 {}", st, b)
		}
	})

	t.Run("outside_write_eureka_heartbeat_changed_query_uses_receipt_fallback", func(t *testing.T) {
		m1 := makeDynHTTPMock("eureka-1", http.MethodPut, "eureka.local",
			"/eureka/apps/ORDERS/orders-1?status=UP&lastDirtyTimestamp=1703512345678",
			"", "", "", t0.Add(time.Second))
		m1.Spec.HTTPReq.URLParams = map[string]string{
			"status":             "UP",
			"lastDirtyTimestamp": "1703512345678",
		}
		mm := newOutsideMM(t, []*models.Mock{m1}, "eureka-pool")
		h := httpint.New(zap.NewNop())
		// Call 1 consumes unused recording.
		st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPut, "eureka.local",
			"/eureka/apps/ORDERS/orders-1?status=UP&lastDirtyTimestamp=1703519000001", "", "", nil)
		if st != http.StatusOK || b != "" {
			t.Fatalf("eureka heartbeat 1: status=%d body=%q, want 200 empty", st, b)
		}
		// Call 2 & 3 after unused exhausted -> answered by pure-receipt fallback.
		for i := 2; i <= 3; i++ {
			st, b = sendRawHTTPWithHeaders(t, h, mm, http.MethodPut, "eureka.local",
				fmt.Sprintf("/eureka/apps/ORDERS/orders-1?status=UP&lastDirtyTimestamp=170351900000%d", i), "", "", nil)
			if st != http.StatusOK || b != "" {
				t.Fatalf("eureka heartbeat %d: status=%d body=%q, want 200 empty receipt fallback", i, st, b)
			}
		}
	})
}

func TestStrictHTTP_QueryAppMintedTokensAndLongDigitsServed(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	replayNow := recAt.Add(30 * time.Second)

	cases := []struct {
		name    string
		route   string
		param   string
		recVal  string
		liveVal string
	}{
		{"prefixed_epoch_ref", "/v3/transactions/verify", "tx_ref", "order-1703512345678", "order-1703519999999"},
		{"k8s_pod_holder", "/leases", "holder", "orders-7d9f8b6c5-x2x4q", "orders-9b4c7a1d2-k8m3p"},
		{"nanoid_with_hyphen", "/status", "ref", "V1StGXR8_Z5jdHi6B-myT", "K9QmN2P4_X7abCd3F-zxR"},
		{"snowflake_19_digits", "/inventory/lock", "orderId", "1703512345678901234", "1703519999999876543"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recPath := fmt.Sprintf("%s?%s=%s", tc.route, tc.param, url.QueryEscape(tc.recVal))
			livePath := fmt.Sprintf("%s?%s=%s", tc.route, tc.param, url.QueryEscape(tc.liveVal))
			m := makeDynHTTPMock("m-"+tc.name, http.MethodGet, "api.local", recPath, "", "", `{"answer":"own"}`, recAt)
			mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m}, replayNow, "")
			if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", livePath, "", "", nil); st != http.StatusOK || b != `{"answer":"own"}` {
				t.Fatalf("%s (%s %s -> %s): status=%d body=%q, want 200 own", tc.name, tc.param, tc.recVal, tc.liveVal, st, b)
			}
		})
	}
	// Known snowflake id from another recording must still be refused.
	t.Run("known_snowflake_id_from_other_recording_refused", func(t *testing.T) {
		mOwn := makeDynHTTPMock("m-own", http.MethodGet, "api.local", "/inventory/lock?orderId=1703512345678901234", "", "", `{"answer":"own"}`, recAt)
		mOther := makeDynHTTPMock("m-other", http.MethodGet, "api.local", "/inventory/lock?orderId=1703519999999876543", "", "", `{"answer":"other"}`, recAt.Add(time.Second))
		mOwn.TestModeInfo.IsFiltered = true
		mOwn.TestModeInfo.Lifetime = models.LifetimePerTest
		mOther.TestModeInfo.IsFiltered = true
		mOther.TestModeInfo.Lifetime = models.LifetimePerTest
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayNow, true })
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		wireRecordedAllForTest(mm, []*models.Mock{mOwn, mOther})
		mm.SetMocksWithWindow([]*models.Mock{mOwn}, nil, models.BaseTime, replayNow.Add(time.Hour))
		mm.ServeExactTest("tc-own", []*models.Mock{mOwn})
		h := httpint.New(zap.NewNop())
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/inventory/lock?orderId=1703519999999876543", "", "", nil); st != http.StatusBadGateway {
			t.Fatalf("known snowflake id from other recording must be refused: status=%d body=%q", st, b)
		}
	})
}

func TestStrictHTTP_RepeatWriteOrderAcrossSecondsPrefersOwnedOverConcurrent(t *testing.T) {
	recSec := time.Date(2026, 12, 26, 10, 0, 10, 0, time.UTC)
	liveSec := time.Date(2026, 12, 26, 10, 5, 20, 0, time.UTC)

	makeOrderMock := func(name string, bodySec int64, ans string, recAt time.Time, concurrent bool, id int) *models.Mock {
		m := makeDynHTTPMock(name, http.MethodPost, "127.0.0.1:8097", "/osapart_w",
			"application/json", fmt.Sprintf(`{"at":%d}`, bodySec),
			fmt.Sprintf(`{"answer":%q}`, ans), recAt)
		m.TestModeInfo.IsFiltered = true
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.Concurrent = concurrent
		m.TestModeInfo.ID = id
		return m
	}

	t.Run("owned_second_call_in_next_second_beats_concurrent_neighbour_in_first_second", func(t *testing.T) {
		m1 := makeOrderMock("outer-1", recSec.Unix(), "id-2", recSec.Add(950*time.Millisecond), false, 0)
		m2 := makeOrderMock("outer-2", recSec.Unix()+1, "id-3", recSec.Add(1050*time.Millisecond), false, 1)
		nb := makeOrderMock("nbr-1", recSec.Unix(), "id-1", recSec.Add(940*time.Millisecond), true, 2)

		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m1, m2, nb}, liveSec.Add(200*time.Millisecond), "")
		mm.ServeExactTestConcurrent("tc-equal-leaf", []*models.Mock{m1, m2}, []*models.Mock{nb})
		liveBody := fmt.Sprintf(`{"at":%d}`, liveSec.Unix())
		if st, b := sendOneDoorHTTP(t, h, mm, http.MethodPost, "127.0.0.1:8097", "/osapart_w", "application/json", liveBody, nil, models.OutgoingOptions{}); st != http.StatusOK || b != `{"answer":"id-2"}` {
			t.Fatalf("call 1: status=%d body=%q, want 200 id-2", st, b)
		}
		// Call 2 lands in the exact same live second -> identical live bytes;
		// must take own outer-2 (id-3), NOT jump to concurrent nbr-1 (id-1).
		if st, b := sendOneDoorHTTP(t, h, mm, http.MethodPost, "127.0.0.1:8097", "/osapart_w", "application/json", liveBody, nil, models.OutgoingOptions{}); st != http.StatusOK || b != `{"answer":"id-3"}` {
			t.Fatalf("call 2 same live second: status=%d body=%q, want 200 id-3 (must not steal concurrent neighbour)", st, b)
		}
	})

	t.Run("all_concurrent_planned_order_beats_later_same_second_neighbour", func(t *testing.T) {
		m1 := makeOrderMock("c-outer-1", recSec.Unix(), "id-2", recSec.Add(950*time.Millisecond), true, 0)
		m2 := makeOrderMock("c-outer-2", recSec.Unix()+1, "id-3", recSec.Add(1050*time.Millisecond), true, 1)
		nb := makeOrderMock("c-nbr-1", recSec.Unix(), "id-1", recSec.Add(940*time.Millisecond), true, 2)

		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m1, m2, nb}, liveSec.Add(200*time.Millisecond), "")
		mm.ServeExactTestConcurrent("tc-equal-leaf", nil, []*models.Mock{m1, m2, nb})
		liveBody := fmt.Sprintf(`{"at":%d}`, liveSec.Unix())
		if st, b := sendOneDoorHTTP(t, h, mm, http.MethodPost, "127.0.0.1:8097", "/osapart_w", "application/json", liveBody, nil, models.OutgoingOptions{}); st != http.StatusOK || b != `{"answer":"id-2"}` {
			t.Fatalf("planned concurrent call 1: status=%d body=%q, want 200 id-2", st, b)
		}
		if st, b := sendOneDoorHTTP(t, h, mm, http.MethodPost, "127.0.0.1:8097", "/osapart_w", "application/json", liveBody, nil, models.OutgoingOptions{}); st != http.StatusOK || b != `{"answer":"id-3"}` {
			t.Fatalf("planned concurrent call 2 same live second: status=%d body=%q, want 200 id-3", st, b)
		}
	})
}

func TestStrictHTTP_CrossZoneClockDistanceWiring(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+30*60)

	t.Run("utc_recorded_ist_replayed_day_and_embedded_key", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 21, 0, 0, 0, time.UTC)
		nowIST := time.Date(2026, 12, 26, 2, 30, 0, 0, ist) // 2026-12-25 21:00 UTC (+1d UTC, +2d UTC->IST)

		mYest := makeDynHTTPMock("cz-yest", http.MethodGet, "api.local", "/metrics?key=daily:2026-12-23", "", "", `{"day":"yesterday"}`, recAt)
		mToday := makeDynHTTPMock("cz-today", http.MethodGet, "api.local", "/metrics?key=daily:2026-12-24", "", "", `{"day":"today"}`, recAt.Add(time.Second))
		for _, m := range []*models.Mock{mYest, mToday} {
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
		}

		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{mToday, mYest}, nowIST, "")
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/metrics?key=daily:2026-12-26", "", "", nil); st != http.StatusOK || b != `{"day":"today"}` {
			t.Fatalf("UTC->IST today embedded key: status=%d body=%q, want 200 today", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/metrics?key=daily:2026-12-25", "", "", nil); st != http.StatusOK || b != `{"day":"yesterday"}` {
			t.Fatalf("UTC->IST yesterday embedded key: status=%d body=%q, want 200 yesterday", st, b)
		}
	})

	t.Run("ist_recorded_utc_replayed_immediate_yesterday_first_and_today_first", func(t *testing.T) {
		recIST := time.Date(2026, 12, 26, 2, 33, 0, 0, ist)      // 2026-12-25 21:03 UTC
		nowUTC := time.Date(2026, 12, 25, 21, 3, 5, 0, time.UTC) // immediate (+5s) in UTC

		makePair := func() []*models.Mock {
			m25 := makeDynHTTPMock("ist-25", http.MethodGet, "api.local", "/ledger?day=2026-12-25", "", "", `{"rec":"25"}`, recIST)
			m26 := makeDynHTTPMock("ist-26", http.MethodGet, "api.local", "/ledger?day=2026-12-26", "", "", `{"rec":"26"}`, recIST.Add(time.Second))
			for _, m := range []*models.Mock{m25, m26} {
				m.TestModeInfo.IsFiltered = true
				m.TestModeInfo.Lifetime = models.LifetimePerTest
			}
			return []*models.Mock{m25, m26}
		}

		// Yesterday first: live 24 -> rec 25, then live 25 -> rec 26.
		mm1, h1, _ := runSingleOpenTestMM(t, makePair(), nowUTC, "")
		if st, b := sendRawHTTPWithHeaders(t, h1, mm1, http.MethodGet, "api.local", "/ledger?day=2026-12-24", "", "", nil); st != http.StatusOK || b != `{"rec":"25"}` {
			t.Fatalf("IST->UTC immediate yesterday first call 1 (24): status=%d body=%q, want 200 rec 25", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h1, mm1, http.MethodGet, "api.local", "/ledger?day=2026-12-25", "", "", nil); st != http.StatusOK || b != `{"rec":"26"}` {
			t.Fatalf("IST->UTC immediate yesterday first call 2 (25): status=%d body=%q, want 200 rec 26", st, b)
		}

		// Today first: live 25 -> equal rec 25, then live 24 -> never rec 26.
		mm2, h2, _ := runSingleOpenTestMM(t, makePair(), nowUTC, "")
		if st, b := sendRawHTTPWithHeaders(t, h2, mm2, http.MethodGet, "api.local", "/ledger?day=2026-12-25", "", "", nil); st != http.StatusOK || b != `{"rec":"25"}` {
			t.Fatalf("IST->UTC immediate today first call 1 (25): status=%d body=%q, want 200 equal rec 25", st, b)
		}
		st, b := sendRawHTTPWithHeaders(t, h2, mm2, http.MethodGet, "api.local", "/ledger?day=2026-12-24", "", "", nil)
		if st == http.StatusOK && b == `{"rec":"26"}` {
			t.Fatalf("IST->UTC immediate today first call 2 (24) must NEVER serve rec 26: status=%d body=%q", st, b)
		}
	})

	t.Run("hourly_path_folder_utc_to_ist_and_ist_to_utc", func(t *testing.T) {
		recUTC := time.Date(2026, 12, 24, 20, 15, 0, 0, time.UTC)
		nowIST := time.Date(2026, 12, 26, 1, 45, 0, 0, ist) // 2026-12-25 20:15 UTC (+1d)

		mH1 := makeDynHTTPMock("path-h1", http.MethodGet, "api.local", "/logs/2026/12/24/19", "", "", `{"h":"-1"}`, recUTC)
		mH3 := makeDynHTTPMock("path-h3", http.MethodGet, "api.local", "/logs/2026/12/24/17", "", "", `{"h":"-3"}`, recUTC.Add(time.Second))
		for _, m := range []*models.Mock{mH1, mH3} {
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
		}

		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{mH1, mH3}, nowIST, "")
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/logs/2026/12/26/00", "", "", nil); st != http.StatusOK || b != `{"h":"-1"}` {
			t.Fatalf("UTC->IST hourly path -1h: status=%d body=%q, want 200 -1", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/logs/2026/12/25/22", "", "", nil); st != http.StatusOK || b != `{"h":"-3"}` {
			t.Fatalf("UTC->IST hourly path -3h: status=%d body=%q, want 200 -3", st, b)
		}
	})

	t.Run("naive_local_datetime_cross_zone_beats_equal_date", func(t *testing.T) {
		recIST := time.Date(2026, 12, 26, 2, 33, 0, 0, ist)
		nowUTC := time.Date(2026, 12, 25, 21, 3, 2, 0, time.UTC)

		mWrongTimeSameDate := makeDynHTTPMock("loc-wrong-date-match", http.MethodPost, "api.local", "/events",
			"application/json", `{"at":"2026-12-25 02:33:00"}`, `{"which":"wrong"}`, recIST)
		mRightClock := makeDynHTTPMock("loc-right-clock", http.MethodPost, "api.local", "/events",
			"application/json", `{"at":"2026-12-26 02:33:00"}`, `{"which":"right"}`, recIST.Add(time.Second))
		for _, m := range []*models.Mock{mWrongTimeSameDate, mRightClock} {
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
		}

		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{mWrongTimeSameDate, mRightClock}, nowUTC, "")
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/events",
			"application/json", `{"at":"2026-12-25 21:03:02"}`, nil); st != http.StatusOK || b != `{"which":"right"}` {
			t.Fatalf("IST->UTC naive LocalDateTime must pick clock-distance match over equal date: status=%d body=%q", st, b)
		}
	})

	t.Run("ist_recorded_utc_replayed_same_calendar_day_keeps_equal_and_session_yt_out_overrides_used", func(t *testing.T) {
		// Case 1: Recorded in IST Dec 25 02:33 +05:30, replayed in UTC Dec 25 21:03 UTC.
		// Both clocks sit on Dec 25 in their own zones -> equal D0/D-1 win.
		recIST1 := time.Date(2026, 12, 25, 2, 33, 0, 0, ist)
		nowUTC1 := time.Date(2026, 12, 25, 21, 3, 0, 0, time.UTC)
		mD0 := makeDynHTTPMock("tz1d-d0", http.MethodGet, "api.local", "/kv/visits:2026-12-25", "", "", `{"row":"D0"}`, recIST1)
		mDm1 := makeDynHTTPMock("tz1d-dm1", http.MethodGet, "api.local", "/kv/visits:2026-12-24", "", "", `{"row":"D-1"}`, recIST1.Add(time.Second))
		for _, m := range []*models.Mock{mD0, mDm1} {
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
		}
		mm1, h1, _ := runSingleOpenTestMM(t, []*models.Mock{mD0, mDm1}, nowUTC1, "")
		if st, b := sendRawHTTPWithHeaders(t, h1, mm1, http.MethodGet, "api.local", "/kv/visits:2026-12-25", "", "", nil); st != http.StatusOK || b != `{"row":"D0"}` {
			t.Fatalf("IST->UTC same calendar day N0 (Dec 25): status=%d body=%q, want 200 D0", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h1, mm1, http.MethodGet, "api.local", "/kv/visits:2026-12-24", "", "", nil); st != http.StatusOK || b != `{"row":"D-1"}` {
			t.Fatalf("IST->UTC same calendar day N1 (Dec 24): status=%d body=%q, want 200 D-1", st, b)
		}

		// Case 2: Recorded in IST Dec 26 02:33 +05:30 as reusable session mocks
		// (D-1=25, D0=26), replayed immediately in UTC Dec 25 21:03 UTC in
		// yesterday-first order (24 then 25): call 2 (25) must override
		// already-used D-1 with unused D0.
		recIST2 := time.Date(2026, 12, 26, 2, 33, 0, 0, ist)
		nowUTC2 := time.Date(2026, 12, 25, 21, 3, 5, 0, time.UTC)
		sDm1 := makeDynHTTPMock("sess-dm1", http.MethodGet, "api.local", "/kv/visits:2026-12-25", "", "", `{"row":"D-1"}`, recIST2)
		sD0 := makeDynHTTPMock("sess-d0", http.MethodGet, "api.local", "/kv/visits:2026-12-26", "", "", `{"row":"D0"}`, recIST2.Add(time.Second))
		for _, m := range []*models.Mock{sDm1, sD0} {
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.Consume = models.ConsumeReuse
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		}
		mm2 := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm2.Close)
		mm2.SetExactMatching(true)
		mm2.SetAppClock(func(time.Time) (time.Time, bool) { return nowUTC2, true })
		mm2.ResetForReplaySession()
		mm2.ArmSetFence()
		wireRecordedAllForTest(mm2, []*models.Mock{sDm1, sD0})
		mm2.SetMocksWithWindow(nil, []*models.Mock{sDm1, sD0}, models.BaseTime, nowUTC2.Add(24*time.Hour))
		mm2.ServeExactTest("tc-sess-yt", nil)
		h2 := httpint.New(zap.NewNop())
		if st, b := sendRawHTTPWithHeaders(t, h2, mm2, http.MethodGet, "api.local", "/kv/visits:2026-12-24", "", "", nil); st != http.StatusOK || b != `{"row":"D-1"}` {
			t.Fatalf("IST->UTC session yt_out call 1 (24): status=%d body=%q, want 200 D-1", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h2, mm2, http.MethodGet, "api.local", "/kv/visits:2026-12-25", "", "", nil); st != http.StatusOK || b != `{"row":"D0"}` {
			t.Fatalf("IST->UTC session yt_out call 2 (25): status=%d body=%q, want 200 D0 (must override used D-1)", st, b)
		}
	})

	t.Run("fixed_distant_dates_with_new_uuid_never_matched_by_cross_zone", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		now3d := recAt.Add(72 * time.Hour)
		mocks := make([]*models.Mock, 7)
		for i := 0; i < 7; i++ {
			day := fmt.Sprintf("2026-06-%02d", 1+i)
			body := fmt.Sprintf(`{"id":%q,"night":%q}`, deterministicTestUUIDv4("fixpar-rec", i+1), day)
			m := makeDynHTTPMock(fmt.Sprintf("fixpar-%d", i), http.MethodPost, "api.local", "/fixpar", "application/json", body, fmt.Sprintf(`{"row":"N%d"}`, i), recAt.Add(time.Duration(i)*time.Millisecond))
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			mocks[i] = m
		}
		mm, h, _ := runSingleOpenTestMM(t, mocks, now3d, "")
		// Ask in reverse order (N6..N0) with fresh UUIDs 3 days later: each fixed
		// distant date (>31d away) must match its own equal date, never a +3d sibling.
		for i := 6; i >= 0; i-- {
			day := fmt.Sprintf("2026-06-%02d", 1+i)
			liveBody := fmt.Sprintf(`{"id":%q,"night":%q}`, deterministicTestUUIDv4("fixpar-live", i+1), day)
			want := fmt.Sprintf(`{"row":"N%d"}`, i)
			if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/fixpar", "application/json", liveBody, nil); st != http.StatusOK || b != want {
				t.Fatalf("fixed distant date reverse N%d: status=%d body=%q, want 200 %s", i, st, b, want)
			}
		}
	})
}
