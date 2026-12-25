package http

import (
	"context"
	"fmt"
	nethttp "net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// hourlyPerfClockNoExactDb models a non-ExactView shrinking store (like keploy
// mock replay / view=none) with a controllable replay clock.
type hourlyPerfClockNoExactDb struct {
	*bucketTestNoExactViewDb
	appClock time.Time
}

func (d *hourlyPerfClockNoExactDb) AppClockNow(real time.Time) (time.Time, bool) {
	if !d.appClock.IsZero() {
		return d.appClock, true
	}
	return real, false
}

func (d *hourlyPerfClockNoExactDb) MarkMockAsUsed(_ models.Mock) bool { return true }

func (d *hourlyPerfClockNoExactDb) MockSpent(string) bool { return false }

// hourlyPerfKeyedClockNoExactDb adds keyed per-test/session range reads for small
// outside-test path-date tests exercising keyedStrictReadAdmit.
type hourlyPerfKeyedClockNoExactDb struct {
	*hourlyPerfClockNoExactDb
}

func (d *hourlyPerfKeyedClockNoExactDb) RangePerTestMocksWithKey(ix *integrations.MockIndex, key string, fn func(*models.Mock) bool) error {
	mocks, err := d.GetPerTestMocksInWindow()
	if err != nil {
		return err
	}
	for _, m := range mocks {
		if m == nil {
			continue
		}
		for _, k := range ix.Keys(m) {
			if k == key {
				if !fn(m) {
					return nil
				}
				break
			}
		}
	}
	return nil
}

func (d *hourlyPerfKeyedClockNoExactDb) RangeSessionMocksWithKey(_ *integrations.MockIndex, _ string, _ func(*models.Mock) bool) error {
	return nil
}

func runHourlyPerfMatch(ctx context.Context, h *HTTP, in *req, db integrations.MockMemDb) (bool, *models.Mock, *matchDiag, error) {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return h.matchOf(cctx, in, db, db, nil, nil, nil, false, false, false, true, false)
}

func mkHourlyPerfReq(method, rawURL string, hdr map[string]string, body string) *req {
	parsed, _ := url.Parse(rawURL)
	h := make(nethttp.Header, len(hdr)+2)
	for k, v := range hdr {
		h.Set(k, v)
	}
	if h.Get("Host") == "" && parsed != nil {
		h.Set("Host", parsed.Host)
	}
	if len(body) > 0 && h.Get("Content-Length") == "" {
		h.Set("Content-Length", strconv.Itoa(len(body)))
	}
	return &req{
		method: method,
		url:    parsed,
		header: h,
		body:   []byte(body),
	}
}

// TestStrictHTTP_HourlyDatedFolderPaths verifies hourly dated folder paths:
// hourly S3 folder paths (YYYY/MM/DD/HH and YYYY-MM-DD/HH) compare whole hour
// steps against their own clock (whole-hour step rule), serving same-day and
// next-day hour shifts (including :05 -> :55 minute wrap) and refusing wrong
// hour offsets or out-of-range hours while keeping equal fixed numeric
// segments after a date folder served.
func TestStrictHTTP_HourlyDatedFolderPaths(t *testing.T) {
	prevV := integrations.ExactViewVerify.Swap(false)
	defer integrations.ExactViewVerify.Store(prevV)

	cases := []struct {
		name      string
		method    string
		recURL    string
		recAt     time.Time
		liveURL   string
		liveNow   time.Time
		wantServe bool
	}{
		{
			name:      "same_day_other_hour_served_05_to_55",
			method:    nethttp.MethodPut,
			recURL:    "http://s3.local/bucket/events/2026/12/24/10/11111111-1111-4111-8111-000000000001.json",
			recAt:     time.Date(2026, 12, 24, 10, 5, 0, 0, time.UTC),
			liveURL:   "http://s3.local/bucket/events/2026/12/24/14/22222222-2222-4222-8222-000000000002.json",
			liveNow:   time.Date(2026, 12, 24, 14, 55, 0, 0, time.UTC),
			wantServe: true,
		},
		{
			name:      "next_day_other_hour_served_2305_to_0255",
			method:    nethttp.MethodPut,
			recURL:    "http://s3.local/bucket/events/2026/12/24/23/11111111-1111-4111-8111-000000000001.json",
			recAt:     time.Date(2026, 12, 24, 23, 5, 0, 0, time.UTC),
			liveURL:   "http://s3.local/bucket/events/2026/12/25/02/22222222-2222-4222-8222-000000000002.json",
			liveNow:   time.Date(2026, 12, 25, 2, 55, 0, 0, time.UTC),
			wantServe: true,
		},
		{
			name:      "iso_date_hour_folder_same_day_served",
			method:    nethttp.MethodPut,
			recURL:    "http://s3.local/bucket/events/2026-12-24/10/11111111-1111-4111-8111-000000000001.json",
			recAt:     time.Date(2026, 12, 24, 10, 5, 0, 0, time.UTC),
			liveURL:   "http://s3.local/bucket/events/2026-12-24/14/22222222-2222-4222-8222-000000000002.json",
			liveNow:   time.Date(2026, 12, 24, 14, 55, 0, 0, time.UTC),
			wantServe: true,
		},
		{
			name:      "prev_completed_hour_step_minus1_served",
			method:    nethttp.MethodPut,
			recURL:    "http://s3.local/bucket/events/2026/12/24/09/11111111-1111-4111-8111-000000000001.json",
			recAt:     time.Date(2026, 12, 24, 10, 5, 0, 0, time.UTC),
			liveURL:   "http://s3.local/bucket/events/2026/12/24/13/22222222-2222-4222-8222-000000000002.json",
			liveNow:   time.Date(2026, 12, 24, 14, 55, 0, 0, time.UTC),
			wantServe: true,
		},
		{
			name:      "wrong_hour_11h_off_refused",
			method:    nethttp.MethodPut,
			recURL:    "http://s3.local/bucket/events/2026/12/24/10/11111111-1111-4111-8111-000000000001.json",
			recAt:     time.Date(2026, 12, 24, 10, 5, 0, 0, time.UTC),
			liveURL:   "http://s3.local/bucket/events/2026/12/24/03/22222222-2222-4222-8222-000000000002.json",
			liveNow:   time.Date(2026, 12, 24, 14, 55, 0, 0, time.UTC),
			wantServe: false,
		},
		{
			name:      "wrong_hour_1h_off_step_refused",
			method:    nethttp.MethodPut,
			recURL:    "http://s3.local/bucket/events/2026/12/24/10/11111111-1111-4111-8111-000000000001.json",
			recAt:     time.Date(2026, 12, 24, 10, 5, 0, 0, time.UTC),
			liveURL:   "http://s3.local/bucket/events/2026/12/24/13/22222222-2222-4222-8222-000000000002.json",
			liveNow:   time.Date(2026, 12, 24, 14, 55, 0, 0, time.UTC),
			wantServe: false,
		},
		{
			name:      "out_of_range_hour_25_refused",
			method:    nethttp.MethodPut,
			recURL:    "http://s3.local/bucket/events/2026/12/24/10/11111111-1111-4111-8111-000000000001.json",
			recAt:     time.Date(2026, 12, 24, 10, 5, 0, 0, time.UTC),
			liveURL:   "http://s3.local/bucket/events/2026/12/24/25/22222222-2222-4222-8222-000000000002.json",
			liveNow:   time.Date(2026, 12, 24, 14, 55, 0, 0, time.UTC),
			wantServe: false,
		},
		{
			name:      "fixed_numeric_segment_equal_after_date_served",
			method:    nethttp.MethodGet,
			recURL:    "http://s3.local/reports/2026/12/24/10",
			recAt:     time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC),
			liveURL:   "http://s3.local/reports/2026/12/25/10",
			liveNow:   time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC),
			wantServe: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"event":"upload"}`
			if tc.method == nethttp.MethodGet {
				body = ""
			}
			hdr := map[string]string{"Host": "s3.local"}
			if body != "" {
				hdr["Content-Type"] = "application/json"
			}
			m := mkBucketTestMock("s3-rec", tc.method, tc.recURL, hdr, body, `{"ok":true}`, models.LifetimePerTest, tc.recAt)
			db := newBucketTestSharedDb([]*models.Mock{m}, nil, nil)
			db.appClock = tc.liveNow
			h := New(zap.NewNop()).(*HTTP)
			in := mkHourlyPerfReq(tc.method, tc.liveURL, hdr, body)
			ok, stub, _, err := runHourlyPerfMatch(context.Background(), h, in, db)
			if err != nil {
				t.Fatalf("match error: %v", err)
			}
			gotServe := ok && stub != nil
			if gotServe != tc.wantServe {
				t.Fatalf("%s: got served=%v, want %v", tc.name, gotServe, tc.wantServe)
			}
		})
	}
}

// TestStrictHTTP_PathDateAscendingOrder verifies path-date ordering:
// ascending dates in the URL path (both 2-day and 7-day, ISO YYYY-MM-DD and
// slash YYYY/MM/DD), replayed +1 day, both inside an open test (ExactServing)
// and outside a test (view=none keyed read), must answer every day with its
// matching same-clock-distance recording rather than shifting by one day.
func TestStrictHTTP_PathDateAscendingOrder(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	prevV := integrations.ExactViewVerify.Swap(false)
	defer integrations.ExactViewVerify.Store(prevV)

	recAnchor := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	replayNow := recAnchor.AddDate(0, 0, 1)

	for _, mode := range []string{"inside_test", "outside_test"} {
		for _, days := range []int{2, 7} {
			for _, slashForm := range []bool{false, true} {
				formName := "iso"
				if slashForm {
					formName = "slash"
				}
				t.Run(fmt.Sprintf("%s_%dd_%s", mode, days, formName), func(t *testing.T) {
					fmtURL := func(day time.Time) string {
						if slashForm {
							return "http://rates.local/v1/" + day.Format("2006/01/02")
						}
						return "http://rates.local/v1/" + day.Format("2006-01-02")
					}
					mocks := make([]*models.Mock, 0, days)
					for i := 0; i < days; i++ {
						day := recAnchor.AddDate(0, 0, -(days - 1 - i))
						m := mkBucketTestMock(
							fmt.Sprintf("rate-%d", i),
							nethttp.MethodGet,
							fmtURL(day),
							map[string]string{"Host": "rates.local"},
							"",
							fmt.Sprintf(`{"idx":%d}`, i),
							models.LifetimePerTest,
							recAnchor.Add(time.Duration(i+1)*time.Second),
						)
						mocks = append(mocks, m)
					}

					var db integrations.MockMemDb
					if mode == "inside_test" {
						sdb := newBucketTestSharedDb(mocks, nil, nil)
						sdb.appClock = replayNow
						db = sdb
					} else {
						ndb := &hourlyPerfKeyedClockNoExactDb{
							hourlyPerfClockNoExactDb: &hourlyPerfClockNoExactDb{
								bucketTestNoExactViewDb: &bucketTestNoExactViewDb{
									mockMemDb: &mockMemDb{mocks: mocks, updateUnFilteredReturn: true, deleteFilteredReturn: true},
									gen:       1,
								},
								appClock: replayNow,
							},
						}
						db = ndb
					}

					h := New(zap.NewNop()).(*HTTP)
					for i := 0; i < days; i++ {
						liveDay := replayNow.AddDate(0, 0, -(days - 1 - i))
						in := mkHourlyPerfReq(nethttp.MethodGet, fmtURL(liveDay), map[string]string{"Host": "rates.local"}, "")
						ok, stub, _, err := runHourlyPerfMatch(context.Background(), h, in, db)
						if err != nil || !ok || stub == nil {
							t.Fatalf("day %d (%s) not served: ok=%v stub=%v err=%v", i, liveDay.Format("2006-01-02"), ok, stub, err)
						}
						want := fmt.Sprintf(`{"idx":%d}`, i)
						if stub.Spec.HTTPResp.Body != want {
							t.Fatalf("day %d (%s): got %s (%s), want %s (shifted by 1 day!)", i, liveDay.Format("2006-01-02"), stub.Spec.HTTPResp.Body, stub.Name, want)
						}
					}
				})
			}
		}
	}
}

// TestStrictHTTP_SameRouteLinearBodyParses verifies same-route linear body parses:
//  1. 1,000 PUT /documents/<stored uuid> calls with 5 KB unclear bodies inside
//     an open test must NOT open segBucket or re-parse remaining documents
//     (total equalLeafExtractHook parses <= n, ideally 0).
//  2. 1,000 PUT /documents/<new uuid> calls (forcing segBucket open on every
//     call) must parse each recorded body at most once across the entire
//     staging (total equalLeafExtractHook parses <= n, NOT O(N^2)).
//  3. 200 PUT /documents/<stored uuid> calls with 300 KB unclear bodies must
//     complete cleanly with zero cross-document body parses.
func TestStrictHTTP_SameRouteLinearBodyParses(t *testing.T) {
	prevV := integrations.ExactViewVerify.Swap(false)
	defer integrations.ExactViewVerify.Store(prevV)

	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	t.Run("1000_stored_uuid_5kb_unclear_zero_cross_parses", func(t *testing.T) {
		const n = 1000
		pad := strings.Repeat("a", 4800)
		mocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("11111111-1111-4111-8111-%012d", i)
			body := fmt.Sprintf(`{"doc":"doc-%04d","digest":"$2a$10$rec%04daaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","blob":"%s"}`, i, i, pad)
			mocks[i] = mkBucketTestMock(
				fmt.Sprintf("doc-%d", i),
				nethttp.MethodPut,
				"http://docs.local/documents/"+id,
				map[string]string{"Host": "docs.local", "Content-Type": "application/json"},
				body,
				fmt.Sprintf(`{"saved":%d}`, i),
				models.LifetimePerTest,
				recAt.Add(time.Duration(i)*time.Millisecond),
			)
		}
		db := newBucketTestSharedDb(mocks, nil, nil)
		db.appClock = recAt.Add(time.Hour)
		h := New(zap.NewNop()).(*HTTP)

		var parses atomic.Int64
		hook := func(_ *models.Mock) { parses.Add(1) }
		equalLeafExtractHook.Store(&hook)
		defer equalLeafExtractHook.Store(nil)

		start := time.Now()
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("11111111-1111-4111-8111-%012d", i)
			liveBody := fmt.Sprintf(`{"doc":"doc-%04d","digest":"$2a$10$liv%04dbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","blob":"%s"}`, i, i, pad)
			in := mkHourlyPerfReq(nethttp.MethodPut, "http://docs.local/documents/"+id, map[string]string{"Host": "docs.local", "Content-Type": "application/json"}, liveBody)
			ok, stub, _, err := runHourlyPerfMatch(context.Background(), h, in, db)
			if err != nil || !ok || stub == nil {
				t.Fatalf("call %d not served: ok=%v stub=%v err=%v", i, ok, stub, err)
			}
			want := fmt.Sprintf(`{"saved":%d}`, i)
			if stub.Spec.HTTPResp.Body != want {
				t.Fatalf("call %d got %q, want %q", i, stub.Spec.HTTPResp.Body, want)
			}
			if i >= 20 && parses.Load() > int64(n)*4 {
				t.Fatalf("O(N^2) body parses detected at call %d: parses=%d (want <= %d)", i, parses.Load(), n)
			}
		}
		elapsed := time.Since(start)
		if got := parses.Load(); got > n {
			t.Fatalf("1000 stored-uuid PUTs parsed %d bodies (want <= %d, ideally 0)", got, n)
		}
		t.Logf("1000x5KB stored-uuid PUT: parses=%d elapsed=%s (%.3f ms/call)", parses.Load(), elapsed, float64(elapsed.Microseconds())/float64(n)/1000.0)
	})

	t.Run("1000_new_uuid_5kb_linear_parses", func(t *testing.T) {
		const n = 1000
		pad := strings.Repeat("b", 4800)
		mocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("33333333-3333-4333-8333-%012d", i)
			body := fmt.Sprintf(`{"docKey":"doc-%04d","blob":"%s"}`, i, pad)
			mocks[i] = mkBucketTestMock(
				fmt.Sprintf("newdoc-%d", i),
				nethttp.MethodPut,
				"http://docs.local/documents/"+id,
				map[string]string{"Host": "docs.local", "Content-Type": "application/json"},
				body,
				fmt.Sprintf(`{"saved":%d}`, i),
				models.LifetimePerTest,
				recAt.Add(time.Duration(i)*time.Millisecond),
			)
		}
		db := newBucketTestSharedDb(mocks, nil, nil)
		db.appClock = recAt.Add(time.Hour)
		h := New(zap.NewNop()).(*HTTP)

		var parses atomic.Int64
		hook := func(_ *models.Mock) { parses.Add(1) }
		equalLeafExtractHook.Store(&hook)
		defer equalLeafExtractHook.Store(nil)

		start := time.Now()
		for i := 0; i < n; i++ {
			liveID := fmt.Sprintf("44444444-4444-4444-8444-%012d", i)
			liveBody := fmt.Sprintf(`{"docKey":"doc-%04d","blob":"%s"}`, i, pad)
			in := mkHourlyPerfReq(nethttp.MethodPut, "http://docs.local/documents/"+liveID, map[string]string{"Host": "docs.local", "Content-Type": "application/json"}, liveBody)
			ok, stub, _, err := runHourlyPerfMatch(context.Background(), h, in, db)
			if err != nil || !ok || stub == nil {
				t.Fatalf("call %d not served: ok=%v stub=%v err=%v", i, ok, stub, err)
			}
			want := fmt.Sprintf(`{"saved":%d}`, i)
			if stub.Spec.HTTPResp.Body != want {
				t.Fatalf("call %d got %q, want %q", i, stub.Spec.HTTPResp.Body, want)
			}
			if i >= 20 && parses.Load() > int64(n)*4 {
				t.Fatalf("O(N^2) body parses detected at call %d: parses=%d (want <= %d)", i, parses.Load(), n)
			}
		}
		elapsed := time.Since(start)
		if got := parses.Load(); got > n {
			t.Fatalf("1000 new-uuid PUTs parsed %d bodies (want <= %d)", got, n)
		}
		t.Logf("1000x5KB new-uuid PUT: parses=%d elapsed=%s (%.3f ms/call)", parses.Load(), elapsed, float64(elapsed.Microseconds())/float64(n)/1000.0)
	})

	t.Run("200_x_300kb_stored_uuid_put_unclear_fast", func(t *testing.T) {
		const n = 200
		pad := strings.Repeat("c", 300*1024)
		mocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("55555555-5555-4555-8555-%012d", i)
			body := fmt.Sprintf(`{"doc":"big-%04d","digest":"$2a$10$rec%04daaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","blob":"%s"}`, i, i, pad)
			mocks[i] = mkBucketTestMock(
				fmt.Sprintf("bigdoc-%d", i),
				nethttp.MethodPut,
				"http://docs.local/documents/"+id,
				map[string]string{"Host": "docs.local", "Content-Type": "application/json"},
				body,
				fmt.Sprintf(`{"big":%d}`, i),
				models.LifetimePerTest,
				recAt.Add(time.Duration(i)*time.Millisecond),
			)
		}
		db := newBucketTestSharedDb(mocks, nil, nil)
		db.appClock = recAt.Add(time.Hour)
		h := New(zap.NewNop()).(*HTTP)

		var parses atomic.Int64
		hook := func(_ *models.Mock) { parses.Add(1) }
		equalLeafExtractHook.Store(&hook)
		defer equalLeafExtractHook.Store(nil)

		start := time.Now()
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("55555555-5555-4555-8555-%012d", i)
			liveBody := fmt.Sprintf(`{"doc":"big-%04d","digest":"$2a$10$liv%04dbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","blob":"%s"}`, i, i, pad)
			in := mkHourlyPerfReq(nethttp.MethodPut, "http://docs.local/documents/"+id, map[string]string{"Host": "docs.local", "Content-Type": "application/json"}, liveBody)
			ok, stub, _, err := runHourlyPerfMatch(context.Background(), h, in, db)
			if err != nil || !ok || stub == nil {
				t.Fatalf("big call %d not served: ok=%v stub=%v err=%v", i, ok, stub, err)
			}
			if i >= 5 && parses.Load() > int64(n)*2 {
				t.Fatalf("O(N^2) 300KB body parses detected at call %d: parses=%d (want <= %d)", i, parses.Load(), n)
			}
		}
		elapsed := time.Since(start)
		if got := parses.Load(); got > n {
			t.Fatalf("200x300KB stored-uuid PUTs parsed %d bodies (want <= %d)", got, n)
		}
		t.Logf("200x300KB stored-uuid PUT: parses=%d elapsed=%s (%.3f ms/call)", parses.Load(), elapsed, float64(elapsed.Microseconds())/float64(n)/1000.0)
	})
}

// TestStrictHTTP_PathSegmentEqualLeafAndBatchContinuation verifies path-segment equal-leaf indexing and 64-step continuation:
//  1. GET /carts/<new uuid>/products/<stored product uuid> with 100 products
//     where product #80 arrives first ranks product #80 at proposals[0] in O(1)
//     via path-segment equal leaves and serves product #80.
//  2. When all 64 proposals return VerdictDifferent and free route-fitting
//     candidates remain further down the bucket, continuation finds and serves
//     the valid recording #80 instead of falsely refusing.
func TestStrictHTTP_PathSegmentEqualLeafAndBatchContinuation(t *testing.T) {
	prevV := integrations.ExactViewVerify.Swap(false)
	defer integrations.ExactViewVerify.Store(prevV)

	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	t.Run("100_products_parallel_product_80_first_o1", func(t *testing.T) {
		const n = 100
		mocks := make([]*models.Mock, n)
		for i := 1; i <= n; i++ {
			cartID := fmt.Sprintf("11111111-1111-4111-8111-%012d", i)
			prodID := fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-%012d", i)
			mocks[i-1] = mkBucketTestMock(
				fmt.Sprintf("prod-%d", i),
				nethttp.MethodGet,
				fmt.Sprintf("http://shop.local/carts/%s/products/%s", cartID, prodID),
				map[string]string{"Host": "shop.local"},
				"",
				fmt.Sprintf(`{"product":%d}`, i),
				models.LifetimePerTest,
				recAt.Add(time.Duration(i)*time.Millisecond),
			)
		}
		db := newBucketTestSharedDb(mocks, nil, nil)
		db.appClock = recAt.Add(time.Hour)
		h := New(zap.NewNop()).(*HTTP)

		liveCartID := "22222222-2222-4222-8222-999999999999"
		prod80ID := fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-%012d", 80)
		in := mkHourlyPerfReq(nethttp.MethodGet, fmt.Sprintf("http://shop.local/carts/%s/products/%s", liveCartID, prod80ID), map[string]string{"Host": "shop.local"}, "")

		beforeJudged := strictDynamicJudged.Load()
		ok, stub, _, err := runHourlyPerfMatch(context.Background(), h, in, db)
		judged := strictDynamicJudged.Load() - beforeJudged
		if err != nil || !ok || stub == nil {
			t.Fatalf("product 80 not served: ok=%v stub=%v err=%v (judged=%d)", ok, stub, err, judged)
		}
		if stub.Spec.HTTPResp.Body != `{"product":80}` {
			t.Fatalf("served %q (%s), want product 80", stub.Spec.HTTPResp.Body, stub.Name)
		}
		if judged > 2 {
			t.Fatalf("expected O(1) ranking for product 80 (<=2 judged), got judged=%d", judged)
		}
	})

	t.Run("64_different_continuation_serves_80th", func(t *testing.T) {
		const n = 100
		mocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("77777777-7777-4777-8777-%012d", i+1)
			body := fmt.Sprintf(`{"req_id":"%s","region":"eu"}`, id)
			target := "DynamoDB_20120810.PutItem"
			if i+1 == 80 {
				target = "DynamoDB_20120810.GetItem"
			}
			mocks[i] = mkBucketTestMock(
				fmt.Sprintf("job-%d", i+1),
				nethttp.MethodPost,
				"http://jobs.local/v1/jobs",
				map[string]string{
					"Host":         "jobs.local",
					"Content-Type": "application/json",
					"X-Amz-Target": target,
				},
				body,
				fmt.Sprintf(`{"job":%d}`, i+1),
				models.LifetimePerTest,
				recAt.Add(time.Duration(i+1)*time.Millisecond),
			)
		}

		db := newBucketTestSharedDb(mocks, nil, nil)
		db.appClock = recAt.Add(time.Hour)
		h := New(zap.NewNop()).(*HTTP)

		liveBody := `{"req_id":"88888888-8888-4888-8888-000000000080","region":"eu"}`
		in := mkHourlyPerfReq(nethttp.MethodPost, "http://jobs.local/v1/jobs", map[string]string{
			"Host":         "jobs.local",
			"Content-Type": "application/json",
			"X-Amz-Target": "DynamoDB_20120810.GetItem",
		}, liveBody)
		beforeJudged := strictDynamicJudged.Load()
		ok, stub, _, err := runHourlyPerfMatch(context.Background(), h, in, db)
		judged := strictDynamicJudged.Load() - beforeJudged
		if err != nil || !ok || stub == nil {
			t.Fatalf("job 80 behind 79 Different X-Amz-Target headers was refused: ok=%v stub=%v err=%v (judged=%d)", ok, stub, err, judged)
		}
		if stub.Spec.HTTPResp.Body != `{"job":80}` {
			t.Fatalf("served %q (%s), want job 80 (judged=%d)", stub.Spec.HTTPResp.Body, stub.Name, judged)
		}
		if judged <= 64 {
			t.Fatalf("expected continuation past 64 Different verdicts, got judged=%d", judged)
		}
	})
}

// TestStrictHTTP_ViewNoneMockReplaySpeed verifies view=none
// speed (no ServeExactTest!): sequential dynamic POSTs and dynamic-path GETs
// against a shrinking view=none store (n=2,000) build the equal-leaf bucket
// once (O(N) body parses, NOT O(N^2)) and stay fast per call.
func TestStrictHTTP_ViewNoneMockReplaySpeed(t *testing.T) {
	prevV := integrations.ExactViewVerify.Swap(false)
	defer integrations.ExactViewVerify.Store(prevV)

	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	t.Run("view_none_2000_dynamic_posts_linear_and_fast", func(t *testing.T) {
		const n = 2000
		mocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			body := fmt.Sprintf(`{"request_id":"11111111-1111-4111-8111-%012d","order":"ord-%05d","amount":100}`, i, i)
			mocks[i] = mkBucketTestMock(
				fmt.Sprintf("vn-post-%d", i),
				nethttp.MethodPost,
				"http://api.local/v1/orders",
				map[string]string{"Host": "api.local", "Content-Type": "application/json"},
				body,
				fmt.Sprintf(`{"order":%d}`, i),
				models.LifetimePerTest,
				recAt.Add(time.Duration(i)*time.Millisecond),
			)
		}
		db := &hourlyPerfClockNoExactDb{
			bucketTestNoExactViewDb: &bucketTestNoExactViewDb{
				mockMemDb: &mockMemDb{mocks: mocks, updateUnFilteredReturn: true, deleteFilteredReturn: true},
				gen:       1,
			},
			appClock: recAt.Add(time.Hour),
		}
		h := New(zap.NewNop()).(*HTTP)

		var parses atomic.Int64
		hook := func(_ *models.Mock) { parses.Add(1) }
		equalLeafExtractHook.Store(&hook)
		defer equalLeafExtractHook.Store(nil)
		buildsBefore := equalLeafBuildCount.Load()

		start := time.Now()
		for i := 0; i < n; i++ {
			liveBody := fmt.Sprintf(`{"request_id":"22222222-2222-4222-8222-%012d","order":"ord-%05d","amount":100}`, i, i)
			in := mkHourlyPerfReq(nethttp.MethodPost, "http://api.local/v1/orders", map[string]string{"Host": "api.local", "Content-Type": "application/json"}, liveBody)
			ok, stub, _, err := runHourlyPerfMatch(context.Background(), h, in, db)
			if err != nil || !ok || stub == nil {
				t.Fatalf("call %d not served: ok=%v stub=%v err=%v", i, ok, stub, err)
			}
			want := fmt.Sprintf(`{"order":%d}`, i)
			if stub.Spec.HTTPResp.Body != want {
				t.Fatalf("call %d got %q, want %q", i, stub.Spec.HTTPResp.Body, want)
			}
			if i >= 20 && parses.Load() > int64(n)*4 {
				t.Fatalf("view=none O(N^2) body parses detected at call %d: parses=%d builds=%d", i, parses.Load(), equalLeafBuildCount.Load()-buildsBefore)
			}
		}
		elapsed := time.Since(start)
		builds := equalLeafBuildCount.Load() - buildsBefore
		msPerCall := float64(elapsed.Microseconds()) / float64(n) / 1000.0
		t.Logf("view=none n=%d dynamic POSTs: parses=%d builds=%d elapsed=%s (%.3f ms/call)", n, parses.Load(), builds, elapsed, msPerCall)
		if parses.Load() > n {
			t.Fatalf("view=none parsed %d bodies for %d mocks (want <= %d)", parses.Load(), n, n)
		}
		if builds > 2 {
			t.Fatalf("view=none built %d equalLeafBuckets across %d calls (want <= 2)", builds, n)
		}
	})

	t.Run("view_none_2000_dynamic_path_gets_beside_foreign_posts", func(t *testing.T) {
		const nGets = 500
		const nForeign = 1500
		mocks := make([]*models.Mock, 0, nGets+nForeign)
		for i := 0; i < nForeign; i++ {
			body := fmt.Sprintf(`{"batch":%d,"pad":"%s"}`, i, strings.Repeat("z", 2048))
			mocks = append(mocks, mkBucketTestMock(
				fmt.Sprintf("foreign-post-%d", i),
				nethttp.MethodPost,
				"http://api.local/v1/batch",
				map[string]string{"Host": "api.local", "Content-Type": "application/json"},
				body,
				`{"ok":true}`,
				models.LifetimePerTest,
				recAt.Add(time.Duration(i)*time.Millisecond),
			))
		}
		for i := 0; i < nGets; i++ {
			id := fmt.Sprintf("99999999-9999-4999-8999-%012d", i)
			mocks = append(mocks, mkBucketTestMock(
				fmt.Sprintf("get-order-%d", i),
				nethttp.MethodGet,
				fmt.Sprintf("http://api.local/orders/%s?sku=sku-%04d", id, i),
				map[string]string{"Host": "api.local"},
				"",
				fmt.Sprintf(`{"ord":%d}`, i),
				models.LifetimePerTest,
				recAt.Add(time.Duration(nForeign+i)*time.Millisecond),
			))
		}
		db := &hourlyPerfClockNoExactDb{
			bucketTestNoExactViewDb: &bucketTestNoExactViewDb{
				mockMemDb: &mockMemDb{mocks: mocks, updateUnFilteredReturn: true, deleteFilteredReturn: true},
				gen:       1,
			},
			appClock: recAt.Add(time.Hour),
		}
		h := New(zap.NewNop()).(*HTTP)

		var foreignParses atomic.Int64
		hook := func(m *models.Mock) {
			if m != nil && strings.HasPrefix(m.Name, "foreign-post-") {
				foreignParses.Add(1)
			}
		}
		equalLeafExtractHook.Store(&hook)
		defer equalLeafExtractHook.Store(nil)
		buildsBefore := equalLeafBuildCount.Load()

		start := time.Now()
		for i := 0; i < nGets; i++ {
			liveID := fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-%012d", i)
			in := mkHourlyPerfReq(nethttp.MethodGet, fmt.Sprintf("http://api.local/orders/%s?sku=sku-%04d", liveID, i), map[string]string{"Host": "api.local"}, "")
			ok, stub, _, err := runHourlyPerfMatch(context.Background(), h, in, db)
			if err != nil || !ok || stub == nil {
				t.Fatalf("get %d not served: ok=%v stub=%v err=%v", i, ok, stub, err)
			}
			want := fmt.Sprintf(`{"ord":%d}`, i)
			if stub.Spec.HTTPResp.Body != want {
				t.Fatalf("get %d got %q, want %q", i, stub.Spec.HTTPResp.Body, want)
			}
		}
		elapsed := time.Since(start)
		builds := equalLeafBuildCount.Load() - buildsBefore
		msPerCall := float64(elapsed.Microseconds()) / float64(nGets) / 1000.0
		t.Logf("view=none %d dynamic GETs + %d foreign POSTs: foreignParses=%d builds=%d elapsed=%s (%.3f ms/call)",
			nGets, nForeign, foreignParses.Load(), builds, elapsed, msPerCall)
		if foreignParses.Load() != 0 {
			t.Fatalf("foreign POST bodies parsed = %d, want 0", foreignParses.Load())
		}
		if builds > 2 {
			t.Fatalf("dynamic GETs built %d equalLeafBuckets across %d calls (want <= 2)", builds, nGets)
		}
	})
}

// TestStrictHTTP_RFC3339DriftNoWrongNeighbor verifies that when a
// multi-minute recording spans into replay's live clock so a later recording's
// RFC3339 timestamp literally equals live write 0's now, equalLeafBucket never
// double-scores RAW_DATE + DATE_DIST on the same timestamp field (2 vs 1), and
// IndexIncomplete never penalizes w-0's moved timestamp behind the accidental
// raw-equal neighbor: all 2,000 writes serve in exact recorded order (0 wrong).
func TestStrictHTTP_RFC3339DriftNoWrongNeighbor(t *testing.T) {
	prevV := integrations.ExactViewVerify.Swap(false)
	defer integrations.ExactViewVerify.Store(prevV)

	const n = 2000
	liveBase := time.Date(2026, 12, 25, 13, 20, 0, 0, time.UTC)
	recBase := liveBase.Add(-5 * time.Minute)
	mocks := make([]*models.Mock, n)
	for i := 0; i < n; i++ {
		recTS := recBase.Add(time.Duration(i) * 200 * time.Millisecond)
		body := fmt.Sprintf(`{"ts":%q,"note":"rec-prose-note-%04d-alpha-beta-gamma"}`, recTS.Format(time.RFC3339Nano), i)
		mocks[i] = mkBucketTestMock(
			fmt.Sprintf("drift-%d", i),
			nethttp.MethodPost,
			"http://notes.local/v1/notes",
			map[string]string{"Host": "notes.local", "Content-Type": "application/json"},
			body,
			fmt.Sprintf(`{"note":%d}`, i),
			models.LifetimePerTest,
			recTS,
		)
	}
	db := newBucketTestSharedDb(mocks, nil, nil)
	h := New(zap.NewNop()).(*HTTP)

	for i := 0; i < n; i++ {
		liveTS := liveBase.Add(time.Duration(i) * 50 * time.Millisecond)
		db.appClock = liveTS
		liveBody := fmt.Sprintf(`{"ts":%q,"note":"live-prose-note-%04d-delta-epsilon-zeta"}`, liveTS.Format(time.RFC3339Nano), i)
		in := mkHourlyPerfReq(nethttp.MethodPost, "http://notes.local/v1/notes", map[string]string{"Host": "notes.local", "Content-Type": "application/json"}, liveBody)
		ok, stub, _, err := runHourlyPerfMatch(context.Background(), h, in, db)
		if err != nil || !ok || stub == nil {
			t.Fatalf("call %d not served: ok=%v stub=%v err=%v", i, ok, stub, err)
		}
		want := fmt.Sprintf(`{"note":%d}`, i)
		if stub.Spec.HTTPResp.Body != want {
			t.Fatalf("call %d served %s (%s), want %s (drift neighbor stole write!)", i, stub.Spec.HTTPResp.Body, stub.Name, want)
		}
	}
}

// BenchmarkStrictHTTP_SameRouteLargeDocs measures per-call latency on
// 2,000 x 5 KB and 200 x 300 KB PUT /documents/<stored uuid> with unclear bodies.
func BenchmarkStrictHTTP_SameRouteLargeDocs(b *testing.B) {
	prevV := integrations.ExactViewVerify.Swap(false)
	defer integrations.ExactViewVerify.Store(prevV)
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name     string
		n        int
		padBytes int
	}{
		{"2000x5KB", 2000, 4800},
		{"200x300KB", 200, 300 * 1024},
	} {
		b.Run(tc.name, func(b *testing.B) {
			pad := strings.Repeat("x", tc.padBytes)
			b.ResetTimer()
			for iter := 0; iter < b.N; iter++ {
				b.StopTimer()
				mocks := make([]*models.Mock, tc.n)
				reqs := make([]*req, tc.n)
				for i := 0; i < tc.n; i++ {
					id := fmt.Sprintf("11111111-1111-4111-8111-%012d", i)
					body := fmt.Sprintf(`{"doc":"doc-%04d","digest":"$2a$10$rec%04daaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","blob":"%s"}`, i, i, pad)
					mocks[i] = mkBucketTestMock(
						fmt.Sprintf("bdoc-%d", i),
						nethttp.MethodPut,
						"http://docs.local/documents/"+id,
						map[string]string{"Host": "docs.local", "Content-Type": "application/json"},
						body,
						fmt.Sprintf(`{"saved":%d}`, i),
						models.LifetimePerTest,
						recAt.Add(time.Duration(i)*time.Millisecond),
					)
					liveBody := fmt.Sprintf(`{"doc":"doc-%04d","digest":"$2a$10$liv%04dbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","blob":"%s"}`, i, i, pad)
					reqs[i] = mkHourlyPerfReq(nethttp.MethodPut, "http://docs.local/documents/"+id, map[string]string{"Host": "docs.local", "Content-Type": "application/json"}, liveBody)
				}
				db := newBucketTestSharedDb(mocks, nil, nil)
				db.appClock = recAt.Add(time.Hour)
				h := New(zap.NewNop()).(*HTTP)
				b.StartTimer()
				for i := 0; i < tc.n; i++ {
					ok, stub, _, err := h.matchOf(context.Background(), reqs[i], db, db, nil, nil, nil, false, false, false, true, false)
					if err != nil || !ok || stub == nil {
						b.Fatalf("call %d not served: ok=%v err=%v", i, ok, err)
					}
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*tc.n)/1e6, "ms/call")
		})
	}
}

// BenchmarkStrictHTTP_ViewNoneReplay measures view=none (no ServeExactTest)
// per-call latency at n=2,000 and n=10,000 dynamic calls.
func BenchmarkStrictHTTP_ViewNoneReplay(b *testing.B) {
	prevV := integrations.ExactViewVerify.Swap(false)
	defer integrations.ExactViewVerify.Store(prevV)
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	for _, n := range []int{2000, 10000} {
		b.Run(fmt.Sprintf("n=%d", n), func(b *testing.B) {
			for iter := 0; iter < b.N; iter++ {
				b.StopTimer()
				mocks := make([]*models.Mock, n)
				reqs := make([]*req, n)
				for i := 0; i < n; i++ {
					body := fmt.Sprintf(`{"request_id":"11111111-1111-4111-8111-%012d","order":"ord-%05d","amount":100}`, i, i)
					mocks[i] = mkBucketTestMock(
						fmt.Sprintf("bvn-%d", i),
						nethttp.MethodPost,
						"http://api.local/v1/orders",
						map[string]string{"Host": "api.local", "Content-Type": "application/json"},
						body,
						fmt.Sprintf(`{"order":%d}`, i),
						models.LifetimePerTest,
						recAt.Add(time.Duration(i)*time.Millisecond),
					)
					liveBody := fmt.Sprintf(`{"request_id":"22222222-2222-4222-8222-%012d","order":"ord-%05d","amount":100}`, i, i)
					reqs[i] = mkHourlyPerfReq(nethttp.MethodPost, "http://api.local/v1/orders", map[string]string{"Host": "api.local", "Content-Type": "application/json"}, liveBody)
				}
				db := &hourlyPerfClockNoExactDb{
					bucketTestNoExactViewDb: &bucketTestNoExactViewDb{
						mockMemDb: &mockMemDb{mocks: mocks, updateUnFilteredReturn: true, deleteFilteredReturn: true},
						gen:       1,
					},
					appClock: recAt.Add(time.Hour),
				}
				h := New(zap.NewNop()).(*HTTP)
				b.StartTimer()
				for i := 0; i < n; i++ {
					ok, stub, _, err := h.matchOf(context.Background(), reqs[i], db, db, nil, nil, nil, false, false, false, true, false)
					if err != nil || !ok || stub == nil {
						b.Fatalf("call %d not served: ok=%v err=%v", i, ok, err)
					}
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*n)/1e6, "ms/call")
		})
	}
}

func TestStrictHTTP_WritePathIncompleteOriginIndexRefused(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	liveNow := recAt.Add(time.Hour)
	hdr := map[string]string{"Host": "api.local", "Content-Type": "application/json"}
	body := `{"qty":1}`

	cases := []struct {
		name      string
		recURL    string
		liveURL   string
		wantServe bool
	}{
		{
			name:      "changed_word_in_path_refused",
			recURL:    "http://api.local/items/bolt-0",
			liveURL:   "http://api.local/items/bolt-7",
			wantServe: false,
		},
		{
			name:      "changed_code_in_path_refused",
			recURL:    "http://api.local/items/cust-2002",
			liveURL:   "http://api.local/items/cust-8002",
			wantServe: false,
		},
		{
			name:      "changed_number_in_path_refused",
			recURL:    "http://api.local/items/2002",
			liveURL:   "http://api.local/items/8002",
			wantServe: false,
		},
		{
			name:      "new_uuid_in_path_served",
			recURL:    "http://api.local/documents/33333333-3333-4333-8333-000000000001",
			liveURL:   "http://api.local/documents/44444444-4444-4444-8444-000000000002",
			wantServe: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := mkBucketTestMock("w-incomp", nethttp.MethodPut, tc.recURL, hdr, body, `{"ok":true}`, models.LifetimePerTest, recAt)
			db := newBucketTestSharedDb([]*models.Mock{m}, nil, nil)
			db.appClock = liveNow
			// Confirm the test harness genuinely exercises an incomplete origin index.
			opts, _, _ := httpDynamicValOptions(db)
			if !opts.IndexIncomplete {
				t.Fatalf("expected IndexIncomplete=true for bucket test db")
			}
			h := New(zap.NewNop()).(*HTTP)
			in := mkHourlyPerfReq(nethttp.MethodPut, tc.liveURL, hdr, body)
			ok, stub, _, err := runHourlyPerfMatch(context.Background(), h, in, db)
			if err != nil {
				t.Fatalf("match error: %v", err)
			}
			gotServe := ok && stub != nil
			if gotServe != tc.wantServe {
				t.Fatalf("%s: got served=%v, want %v", tc.name, gotServe, tc.wantServe)
			}
		})
	}
}
