package proxy

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

// TestStrictHTTP_DateOrderWithNewID_AndBuckets covers the four HTTP date/order
// families with a new UUID per call (INBOX 26 Dec 00:14):
//  1. nightsfixpar_read & nightsfixpar_write: 7 far fixed dates (>31d from
//     clock) with a new UUID per call asked in reverse order (N6..N0) 1d later.
//  2. months@3d, months@cal31d (start + range), monthsi@3d, monthsi@cal31d:
//     last month first, then this month, with a new UUID per call.
//  3. weeks@3d, weeks@cal5d (start + range): last week first, then this week,
//     with a new UUID per call.
//  4. bucketf@55: hourth & half4n (newest first, plain + id, read + write)
//     using naive ISO timestamps (2006-01-02T15:04:05) replayed at :55.
func TestStrictHTTP_DateOrderWithNewID_AndBuckets(t *testing.T) {
	t.Run("nightsfixpar_with_new_uuid_reverse_order", func(t *testing.T) {
		recAt := time.Date(2026, 12, 25, 10, 58, 46, 0, time.UTC)
		replayNow := recAt.Add(24 * time.Hour)
		fixedStart := time.Date(2027, 2, 23, 0, 0, 0, 0, time.UTC)

		for _, method := range []string{http.MethodGet, http.MethodPost} {
			t.Run(method, func(t *testing.T) {
				mocks := make([]*models.Mock, 0, 7)
				for i := 0; i < 7; i++ {
					d := fixedStart.AddDate(0, 0, i).Format("2006-01-02")
					recID := deterministicTestUUIDv4("nfix-rec-"+method, i+1)
					var urlPath, ct, body string
					if method == http.MethodGet {
						urlPath = fmt.Sprintf("/n_http_nightsfixpar_read_in/events?night=%s&request_id=%s", d, recID)
					} else {
						urlPath = "/n_http_nightsfixpar_write_in/events"
						ct = "application/json"
						body = fmt.Sprintf(`{"id": %q, "night": %q}`, recID, d)
					}
					m := makeDynHTTPMock(
						fmt.Sprintf("nfix-id-%s-%d", method, i),
						method, "127.0.0.1:19090", urlPath, ct, body,
						fmt.Sprintf(`{"row":"N%d"}`, i),
						recAt.Add(time.Duration(i*40)*time.Millisecond),
					)
					m.TestModeInfo.IsFiltered = true
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					mocks = append(mocks, m)
				}
				mm, h, _ := runSingleOpenTestMM(t, mocks, replayNow, "")
				for i := 6; i >= 0; i-- {
					d := fixedStart.AddDate(0, 0, i).Format("2006-01-02")
					liveID := deterministicTestUUIDv4("nfix-live-"+method, i+1)
					var urlPath, ct, body string
					if method == http.MethodGet {
						urlPath = fmt.Sprintf("/n_http_nightsfixpar_read_in/events?night=%s&request_id=%s", d, liveID)
					} else {
						urlPath = "/n_http_nightsfixpar_write_in/events"
						ct = "application/json"
						body = fmt.Sprintf(`{"id": %q, "night": %q}`, liveID, d)
					}
					want := fmt.Sprintf(`{"row":"N%d"}`, i)
					st, b := sendRawHTTPWithHeaders(t, h, mm, method, "127.0.0.1:19090", urlPath, ct, body, nil)
					if st != http.StatusOK || b != want {
						t.Errorf("reverse i=%d (%s): status=%d body=%q, want 200 %s", i, d, st, b, want)
					}
				}
			})
		}
	})

	t.Run("months_and_monthsi_and_weeks_with_new_uuid", func(t *testing.T) {
		type periodCase struct {
			name    string
			recAt   time.Time
			liveNow time.Time
			rec0    string
			rec1    string
			live0   string
			live1   string
		}
		cases := []periodCase{
			{
				name:    "months_3d_start_id",
				recAt:   time.Date(2033, 6, 29, 12, 0, 0, 0, time.UTC),
				liveNow: time.Date(2033, 7, 2, 12, 0, 0, 0, time.UTC),
				rec0:    "from=2033-05-01",
				rec1:    "from=2033-06-01",
				live0:   "from=2033-06-01",
				live1:   "from=2033-07-01",
			},
			{
				name:    "months_3d_range_id",
				recAt:   time.Date(2033, 6, 29, 12, 0, 0, 0, time.UTC),
				liveNow: time.Date(2033, 7, 2, 12, 0, 0, 0, time.UTC),
				rec0:    "from=2033-05-01&to=2033-06-01",
				rec1:    "from=2033-06-01&to=2033-07-01",
				live0:   "from=2033-06-01&to=2033-07-01",
				live1:   "from=2033-07-01&to=2033-08-01",
			},
			{
				name:    "months_cal31d_range_id",
				recAt:   time.Date(2033, 6, 10, 12, 0, 0, 0, time.UTC),
				liveNow: time.Date(2033, 7, 11, 12, 0, 0, 0, time.UTC),
				rec0:    "from=2033-05-01&to=2033-06-01",
				rec1:    "from=2033-06-01&to=2033-07-01",
				live0:   "from=2033-06-01&to=2033-07-01",
				live1:   "from=2033-07-01&to=2033-08-01",
			},
			{
				name:    "monthsi_3d_incl_id",
				recAt:   time.Date(2033, 6, 29, 12, 0, 0, 0, time.UTC),
				liveNow: time.Date(2033, 7, 2, 12, 0, 0, 0, time.UTC),
				rec0:    "from=2033-05-01&to=2033-05-31",
				rec1:    "from=2033-06-01&to=2033-06-30",
				live0:   "from=2033-06-01&to=2033-06-30",
				live1:   "from=2033-07-01&to=2033-07-31",
			},
			{
				name:    "monthsi_cal31d_incl_id",
				recAt:   time.Date(2033, 6, 10, 12, 0, 0, 0, time.UTC),
				liveNow: time.Date(2033, 7, 11, 12, 0, 0, 0, time.UTC),
				rec0:    "from=2033-05-01&to=2033-05-31",
				rec1:    "from=2033-06-01&to=2033-06-30",
				live0:   "from=2033-06-01&to=2033-06-30",
				live1:   "from=2033-07-01&to=2033-07-31",
			},
			{
				name:    "weeks_3d_start_id",
				recAt:   time.Date(2033, 6, 24, 12, 0, 0, 0, time.UTC), // Friday
				liveNow: time.Date(2033, 6, 27, 12, 0, 0, 0, time.UTC), // Monday (+3d)
				rec0:    "from=2033-06-13",
				rec1:    "from=2033-06-20",
				live0:   "from=2033-06-20",
				live1:   "from=2033-06-27",
			},
			{
				name:    "weeks_cal5d_range_id",
				recAt:   time.Date(2033, 6, 23, 12, 0, 0, 0, time.UTC), // Thursday
				liveNow: time.Date(2033, 6, 28, 12, 0, 0, 0, time.UTC), // Tuesday (+5d)
				rec0:    "from=2033-06-13&to=2033-06-20",
				rec1:    "from=2033-06-20&to=2033-06-27",
				live0:   "from=2033-06-20&to=2033-06-27",
				live1:   "from=2033-06-27&to=2033-07-04",
			},
		}
		for _, tc := range cases {
			for _, method := range []string{http.MethodGet, http.MethodDelete} {
				t.Run(tc.name+"_"+method, func(t *testing.T) {
					m0 := makeDynHTTPMock(
						tc.name+"-0", method, "127.0.0.1:19090",
						fmt.Sprintf("/%s/events?%s&request_id=%s", tc.name, tc.rec0, deterministicTestUUIDv4(tc.name+"-r0-"+method, 1)),
						"", "", `{"row":"N0"}`, tc.recAt,
					)
					m1 := makeDynHTTPMock(
						tc.name+"-1", method, "127.0.0.1:19090",
						fmt.Sprintf("/%s/events?%s&request_id=%s", tc.name, tc.rec1, deterministicTestUUIDv4(tc.name+"-r1-"+method, 2)),
						"", "", `{"row":"N1"}`, tc.recAt.Add(time.Millisecond),
					)
					m0.TestModeInfo.IsFiltered = true
					m0.TestModeInfo.Lifetime = models.LifetimePerTest
					m1.TestModeInfo.IsFiltered = true
					m1.TestModeInfo.Lifetime = models.LifetimePerTest
					mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m0, m1}, tc.liveNow, "")

					st0, b0 := sendRawHTTPWithHeaders(t, h, mm, method, "127.0.0.1:19090",
						fmt.Sprintf("/%s/events?%s&request_id=%s", tc.name, tc.live0, deterministicTestUUIDv4(tc.name+"-l0-"+method, 11)),
						"", "", nil)
					if st0 != http.StatusOK || b0 != `{"row":"N0"}` {
						t.Errorf("call 0: status=%d body=%q, want 200 N0", st0, b0)
					}
					st1, b1 := sendRawHTTPWithHeaders(t, h, mm, method, "127.0.0.1:19090",
						fmt.Sprintf("/%s/events?%s&request_id=%s", tc.name, tc.live1, deterministicTestUUIDv4(tc.name+"-l1-"+method, 12)),
						"", "", nil)
					if st1 != http.StatusOK || b1 != `{"row":"N1"}` {
						t.Errorf("call 1: status=%d body=%q, want 200 N1", st1, b1)
					}
				})
			}
		}
	})

	t.Run("bucketf_55_hourth_and_half4n_newest_first", func(t *testing.T) {
		// Recorded at 14:02/14:05 (shifted back 2h from 16:02/16:05), replayed at 16:55.
		t.Run("hourth_plain_and_id_read_and_write", func(t *testing.T) {
			recAt := time.Date(2026, 12, 25, 14, 5, 1, 0, time.UTC)
			liveNow := time.Date(2026, 12, 25, 16, 55, 10, 0, time.UTC)
			for _, withID := range []bool{false, true} {
				for _, method := range []string{http.MethodGet, http.MethodPost} {
					label := fmt.Sprintf("id=%v_%s", withID, method)
					t.Run(label, func(t *testing.T) {
						recVals := []string{"2026-12-25T14:00:00", "2026-12-25T13:00:00"}
						liveVals := []string{"2026-12-25T16:00:00", "2026-12-25T15:00:00"}
						mocks := make([]*models.Mock, 0, 2)
						for i, rv := range recVals {
							var u, ct, body string
							if method == http.MethodGet {
								u = "/b_http_sec_hourth/events?at=" + rv
								if withID {
									u += "&request_id=" + deterministicTestUUIDv4("hr-r-"+label, i+1)
								}
							} else {
								u = "/b_http_sec_hourth/events"
								ct = "application/json"
								if withID {
									body = fmt.Sprintf(`{"id":%q,"at":%q}`, deterministicTestUUIDv4("hr-r-"+label, i+1), rv)
								} else {
									body = fmt.Sprintf(`{"at":%q}`, rv)
								}
							}
							m := makeDynHTTPMock(fmt.Sprintf("hr-%s-%d", label, i), method, "127.0.0.1:19090", u, ct, body, fmt.Sprintf(`{"b":"N%d"}`, i), recAt.Add(time.Duration(i)*time.Millisecond))
							m.TestModeInfo.IsFiltered = true
							m.TestModeInfo.Lifetime = models.LifetimePerTest
							mocks = append(mocks, m)
						}
						mm, h, _ := runSingleOpenTestMM(t, mocks, liveNow, "")
						for i, lv := range liveVals {
							var u, ct, body string
							if method == http.MethodGet {
								u = "/b_http_sec_hourth/events?at=" + lv
								if withID {
									u += "&request_id=" + deterministicTestUUIDv4("hr-l-"+label, i+1)
								}
							} else {
								u = "/b_http_sec_hourth/events"
								ct = "application/json"
								if withID {
									body = fmt.Sprintf(`{"id":%q,"at":%q}`, deterministicTestUUIDv4("hr-l-"+label, i+1), lv)
								} else {
									body = fmt.Sprintf(`{"at":%q}`, lv)
								}
							}
							want := fmt.Sprintf(`{"b":"N%d"}`, i)
							st, b := sendRawHTTPWithHeaders(t, h, mm, method, "127.0.0.1:19090", u, ct, body, nil)
							if st != http.StatusOK || b != want {
								t.Errorf("call %d (%s): status=%d body=%q, want 200 %s", i, lv, st, b, want)
							}
						}
					})
				}
			}
		})

		t.Run("half4n_plain_and_id_read_and_write", func(t *testing.T) {
			recAt := time.Date(2026, 12, 25, 14, 2, 1, 0, time.UTC)
			liveNow := time.Date(2026, 12, 25, 16, 55, 10, 0, time.UTC)
			for _, withID := range []bool{false, true} {
				for _, method := range []string{http.MethodGet, http.MethodPost} {
					label := fmt.Sprintf("id=%v_%s", withID, method)
					t.Run(label, func(t *testing.T) {
						recVals := []string{"2026-12-25T14:00:00", "2026-12-25T13:30:00", "2026-12-25T13:00:00", "2026-12-25T12:30:00"}
						liveVals := []string{"2026-12-25T16:30:00", "2026-12-25T16:00:00", "2026-12-25T15:30:00", "2026-12-25T15:00:00"}
						mocks := make([]*models.Mock, 0, 4)
						for i, rv := range recVals {
							var u, ct, body string
							if method == http.MethodGet {
								u = "/b_http_sec_half4n/events?at=" + rv
								if withID {
									u += "&request_id=" + deterministicTestUUIDv4("h4-r-"+label, i+1)
								}
							} else {
								u = "/b_http_sec_half4n/events"
								ct = "application/json"
								if withID {
									body = fmt.Sprintf(`{"id":%q,"at":%q}`, deterministicTestUUIDv4("h4-r-"+label, i+1), rv)
								} else {
									body = fmt.Sprintf(`{"at":%q}`, rv)
								}
							}
							m := makeDynHTTPMock(fmt.Sprintf("h4-%s-%d", label, i), method, "127.0.0.1:19090", u, ct, body, fmt.Sprintf(`{"b":"N%d"}`, i), recAt.Add(time.Duration(i)*time.Millisecond))
							m.TestModeInfo.IsFiltered = true
							m.TestModeInfo.Lifetime = models.LifetimePerTest
							mocks = append(mocks, m)
						}
						mm, h, _ := runSingleOpenTestMM(t, mocks, liveNow, "")
						for i, lv := range liveVals {
							var u, ct, body string
							if method == http.MethodGet {
								u = "/b_http_sec_half4n/events?at=" + lv
								if withID {
									u += "&request_id=" + deterministicTestUUIDv4("h4-l-"+label, i+1)
								}
							} else {
								u = "/b_http_sec_half4n/events"
								ct = "application/json"
								if withID {
									body = fmt.Sprintf(`{"id":%q,"at":%q}`, deterministicTestUUIDv4("h4-l-"+label, i+1), lv)
								} else {
									body = fmt.Sprintf(`{"at":%q}`, lv)
								}
							}
							want := fmt.Sprintf(`{"b":"N%d"}`, i)
							st, b := sendRawHTTPWithHeaders(t, h, mm, method, "127.0.0.1:19090", u, ct, body, nil)
							if st != http.StatusOK || b != want {
								t.Errorf("call %d (%s): status=%d body=%q, want 200 %s", i, lv, st, b, want)
							}
						}
					})
				}
			}
		})
	})

	t.Run("many40o_gt16_bucket_old2_id_and_fixpar_id", func(t *testing.T) {
		prevVerify := integrations.ExactViewVerify.Swap(false)
		t.Cleanup(func() { integrations.ExactViewVerify.Store(prevVerify) })

		t.Run("old2_id_3d_20customers_40mocks", func(t *testing.T) {
			recAt := time.Date(2026, 12, 22, 18, 38, 0, 0, time.UTC)
			liveNow := time.Date(2026, 12, 25, 18, 38, 0, 0, time.UTC)
			for _, method := range []string{http.MethodGet, http.MethodDelete} {
				t.Run(method, func(t *testing.T) {
					mocks := make([]*models.Mock, 0, 40)
					idx := 0
					for c := 1; c <= 20; c++ {
						for k, d := range []string{"2026-10-25", "2026-11-25"} {
							u := fmt.Sprintf("/y_http_old2_id_3d/events?customer=%d&from=%s&request_id=%s",
								c, d, deterministicTestUUIDv4("m40o-old2-3d-r-"+method, idx+1))
							m := makeDynHTTPMock(fmt.Sprintf("m40o3d-%s-c%d-k%d", method, c, k), method, "127.0.0.1:19090", u, "", "",
								fmt.Sprintf(`{"row":"c%d-N%d"}`, c, 1-k), recAt.Add(time.Duration(idx)*time.Millisecond))
							m.TestModeInfo.IsFiltered = true
							m.TestModeInfo.Lifetime = models.LifetimePerTest
							mocks = append(mocks, m)
							idx++
						}
					}
					mm, h, _ := runSingleOpenTestMM(t, mocks, liveNow, "")
					lidx := 0
					for c := 1; c <= 20; c++ {
						for k, d := range []string{"2026-11-25", "2026-12-25"} {
							u := fmt.Sprintf("/y_http_old2_id_3d/events?customer=%d&from=%s&request_id=%s",
								c, d, deterministicTestUUIDv4("m40o-old2-3d-l-"+method, lidx+1))
							want := fmt.Sprintf(`{"row":"c%d-N%d"}`, c, 1-k)
							st, b := sendRawHTTPWithHeaders(t, h, mm, method, "127.0.0.1:19090", u, "", "", nil)
							if st != http.StatusOK || b != want {
								t.Errorf("customer=%d call=%d (%s): status=%d body=%q, want 200 %s", c, k, d, st, b, want)
							}
							lidx++
						}
					}
				})
			}
		})

		t.Run("old2_id_cal31d_20customers_40mocks", func(t *testing.T) {
			recAt := time.Date(2026, 11, 24, 15, 0, 0, 0, time.UTC)
			liveNow := time.Date(2026, 12, 25, 15, 0, 0, 0, time.UTC)
			for _, method := range []string{http.MethodGet, http.MethodDelete} {
				t.Run(method, func(t *testing.T) {
					mocks := make([]*models.Mock, 0, 40)
					idx := 0
					for c := 1; c <= 20; c++ {
						for k, d := range []string{"2026-10-01", "2026-11-01"} {
							u := fmt.Sprintf("/y_http_old2_id/events?customer=%d&from=%s&request_id=%s",
								c, d, deterministicTestUUIDv4("m40o-old2-r-"+method, idx+1))
							m := makeDynHTTPMock(fmt.Sprintf("m40o-%s-c%d-k%d", method, c, k), method, "127.0.0.1:19090", u, "", "",
								fmt.Sprintf(`{"row":"c%d-N%d"}`, c, 1-k), recAt.Add(time.Duration(idx)*time.Millisecond))
							m.TestModeInfo.IsFiltered = true
							m.TestModeInfo.Lifetime = models.LifetimePerTest
							mocks = append(mocks, m)
							idx++
						}
					}
					mm, h, _ := runSingleOpenTestMM(t, mocks, liveNow, "")
					lidx := 0
					for c := 1; c <= 20; c++ {
						for k, d := range []string{"2026-11-01", "2026-12-01"} {
							u := fmt.Sprintf("/y_http_old2_id/events?customer=%d&from=%s&request_id=%s",
								c, d, deterministicTestUUIDv4("m40o-old2-l-"+method, lidx+1))
							want := fmt.Sprintf(`{"row":"c%d-N%d"}`, c, 1-k)
							st, b := sendRawHTTPWithHeaders(t, h, mm, method, "127.0.0.1:19090", u, "", "", nil)
							if st != http.StatusOK || b != want {
								t.Errorf("customer=%d call=%d (%s): status=%d body=%q, want 200 %s", c, k, d, st, b, want)
							}
							lidx++
						}
					}
				})
			}
		})

		t.Run("fixpar_id_3d_20customers_140mocks", func(t *testing.T) {
			recAt := time.Date(2026, 12, 22, 15, 0, 0, 0, time.UTC)
			liveNow := time.Date(2026, 12, 25, 15, 0, 0, 0, time.UTC)
			days := []string{"2027-03-01", "2027-03-02", "2027-03-03", "2027-03-04", "2027-03-05", "2027-03-06", "2027-03-07"}
			for _, method := range []string{http.MethodGet, http.MethodDelete} {
				t.Run(method, func(t *testing.T) {
					mocks := make([]*models.Mock, 0, 140)
					idx := 0
					for c := 1; c <= 20; c++ {
						for k, d := range days {
							u := fmt.Sprintf("/y_http_fixpar_id/events?customer=%d&from=%s&request_id=%s",
								c, d, deterministicTestUUIDv4("m40o-fix-r-"+method, idx+1))
							m := makeDynHTTPMock(fmt.Sprintf("m40f-%s-c%d-k%d", method, c, k), method, "127.0.0.1:19090", u, "", "",
								fmt.Sprintf(`{"row":"c%d-N%d"}`, c, k), recAt.Add(time.Duration(idx)*time.Millisecond))
							m.TestModeInfo.IsFiltered = true
							m.TestModeInfo.Lifetime = models.LifetimePerTest
							mocks = append(mocks, m)
							idx++
						}
					}
					mm, h, _ := runSingleOpenTestMM(t, mocks, liveNow, "")
					lidx := 0
					for c := 1; c <= 20; c++ {
						for k := len(days) - 1; k >= 0; k-- {
							d := days[k]
							u := fmt.Sprintf("/y_http_fixpar_id/events?customer=%d&from=%s&request_id=%s",
								c, d, deterministicTestUUIDv4("m40o-fix-l-"+method, lidx+1))
							want := fmt.Sprintf(`{"row":"c%d-N%d"}`, c, k)
							st, b := sendRawHTTPWithHeaders(t, h, mm, method, "127.0.0.1:19090", u, "", "", nil)
							if st != http.StatusOK || b != want {
								t.Errorf("customer=%d k=%d (%s): status=%d body=%q, want 200 %s", c, k, d, st, b, want)
							}
							lidx++
						}
					}
				})
			}
		})
	})
}
