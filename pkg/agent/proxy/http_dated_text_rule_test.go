package proxy

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestHTTP_DatedText_OnlyDateCutNonDateDigitsPreserved verifies that dated
// text values in HTTP/1.1 outside-of-test calls (at app start and in a gap,
// across path, query, and JSON body) cut out ONLY parsed date/time tokens
// while preserving every non-date character and non-date digit verbatim:
//   - numbered/named jobs (east-1 vs east-2, shard-01 vs shard-02, v1 vs v2,
//     orders vs users) never cross-serve when the second job arrives first
//     on a new day, and A, A, B preserves B;
//   - bare 8-digit (YYYYMMDD), 10-digit Unix seconds, and 13-digit Unix
//     milliseconds are treated as clocks ONLY within 48h of their own
//     reference (recording time for recorded text, live call time for live
//     text), proved with a 7-day gap between record and replay and with old
//     numeric customer IDs (tenant-1712345678 vs tenant-1798765432,
//     account_20231105 vs account_20231106).
func TestHTTP_DatedText_OnlyDateCutNonDateDigitsPreserved(t *testing.T) {
	tRec := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	tLive := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC) // 7 days later (> 48h)

	type phaseSpec struct {
		name  string
		inGap bool
	}
	phases := []phaseSpec{
		{name: "app_start", inGap: false},
		{name: "gap", inGap: true},
	}

	stageOutside := func(t *testing.T, inGap bool, liveNow time.Time, mocks []*models.Mock) (*MockManager, integrations.Integrations) {
		t.Helper()
		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.ResetForReplaySession()

		t1Mock := makeDynHTTPMock("tc1-own", http.MethodGet, "api.local", "/tc1-sentinel", "", "", `{"tc":1}`, tRec.Add(30*time.Second))
		t1Mock.TestModeInfo.IsFiltered = true
		t1Mock.TestModeInfo.Lifetime = models.LifetimePerTest
		t1Mock.TestModeInfo.LifetimeDerived = true
		t1Mock.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

		names := make([]string, 0, len(mocks))
		for _, m := range mocks {
			names = append(names, m.Name)
		}
		if inGap {
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "tc-1", Start: tRec.Add(20 * time.Second), End: tRec.Add(40 * time.Second)},
				{TestCase: "tc-2", Start: tRec.Add(120 * time.Second), End: tRec.Add(140 * time.Second)},
			})
			mm.SetMocksWithWindow([]*models.Mock{t1Mock}, mocks, models.BaseTime, tRec.Add(200*time.Second))
			mm.ServeExactTest("tc-1", []*models.Mock{t1Mock})
			mm.CloseActiveTestWindow()
			mm.ServeExactPool(models.PoolKeyNone, names)
		} else {
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "tc-1", Start: tRec.Add(60 * time.Second), End: tRec.Add(80 * time.Second)},
			})
			mm.SetMocksWithWindow([]*models.Mock{t1Mock}, mocks, models.BaseTime, tRec.Add(200*time.Second))
			mm.ServeExactPool(models.PoolKeyNone, names)
		}
		return mm, httpint.New(zap.NewNop())
	}

	makeOutsideMock := func(name, method, path, body, resp string, ts time.Time) *models.Mock {
		ct := ""
		if body != "" {
			ct = "application/json"
		}
		m := makeDynHTTPMock(name, method, "api.local", path, ct, body, resp, ts)
		if u, err := url.Parse("http://api.local" + path); err == nil && u.RawQuery != "" {
			params := make(map[string]string, len(u.Query()))
			for k, vs := range u.Query() {
				params[k] = strings.Join(vs, ", ")
			}
			m.Spec.HTTPReq.URLParams = params
		}
		m.TestModeInfo.IsFiltered = false
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.LifetimeDerived = true
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		return m
	}

	type datedPairCase struct {
		name  string
		rec1  string
		rec2  string
		live2 string
		live1 string
		live3 string // unknown third name
	}
	namedCases := []datedPairCase{
		{
			name:  "east1_vs_east2",
			rec1:  "backup-us-east-1-2026-12-20",
			rec2:  "backup-us-east-2-2026-12-20",
			live2: "backup-us-east-2-2026-12-27",
			live1: "backup-us-east-1-2026-12-27",
			live3: "backup-us-east-3-2026-12-27",
		},
		{
			name:  "shard01_vs_shard02",
			rec1:  "shard-01-2026-12-20",
			rec2:  "shard-02-2026-12-20",
			live2: "shard-02-2026-12-27",
			live1: "shard-01-2026-12-27",
			live3: "shard-03-2026-12-27",
		},
		{
			name:  "v1_vs_v2",
			rec1:  "job-v1-2026-12-20",
			rec2:  "job-v2-2026-12-20",
			live2: "job-v2-2026-12-27",
			live1: "job-v1-2026-12-27",
			live3: "job-v3-2026-12-27",
		},
		{
			name:  "orders_vs_users",
			rec1:  "orders-2026-12-20",
			rec2:  "users-2026-12-20",
			live2: "users-2026-12-27",
			live1: "orders-2026-12-27",
			live3: "billing-2026-12-27",
		},
		{
			// Proves 7-day-apart recAt vs liveNow for 10-digit Unix seconds
			// (if the same ref or zero were passed, this fails).
			name:  "epoch10_7d_apart_second_first",
			rec1:  fmt.Sprintf("tenant-1-%d", tRec.Unix()),
			rec2:  fmt.Sprintf("tenant-2-%d", tRec.Unix()),
			live2: fmt.Sprintf("tenant-2-%d", tLive.Unix()),
			live1: fmt.Sprintf("tenant-1-%d", tLive.Unix()),
			live3: fmt.Sprintf("tenant-3-%d", tLive.Unix()),
		},
		{
			// Proves 7-day-apart recAt vs liveNow for 13-digit Unix millis.
			name:  "epoch13_7d_apart_second_first",
			rec1:  fmt.Sprintf("run-a-%d", tRec.UnixMilli()),
			rec2:  fmt.Sprintf("run-b-%d", tRec.UnixMilli()),
			live2: fmt.Sprintf("run-b-%d", tLive.UnixMilli()),
			live1: fmt.Sprintf("run-a-%d", tLive.UnixMilli()),
			live3: fmt.Sprintf("run-c-%d", tLive.UnixMilli()),
		},
		{
			// Proves 7-day-apart recAt vs liveNow for compact 8-digit YYYYMMDD.
			name:  "compact8_7d_apart_second_first",
			rec1:  "backup_1_20261220",
			rec2:  "backup_2_20261220",
			live2: "backup_2_20261227",
			live1: "backup_1_20261227",
			live3: "backup_3_20261227",
		},
	}

	for _, mode := range []struct {
		name   string
		proven bool
	}{
		{name: "default_proven0", proven: false},
		{name: "proven1", proven: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			provenswitch.Pin(mode.proven)
			t.Cleanup(provenswitch.Unpin)

			for _, ph := range phases {
				t.Run(ph.name, func(t *testing.T) {
					baseTS := tRec
					if ph.inGap {
						baseTS = tRec.Add(60 * time.Second)
					}

					// 1. JSON body writes: second job FIRST, then repeat A, then B (A, A, B).
					t.Run("write_body_second_job_first", func(t *testing.T) {
						for _, tc := range namedCases {
							t.Run(tc.name, func(t *testing.T) {
								m1 := makeOutsideMock("m1", http.MethodPost, "/v1/jobs", fmt.Sprintf(`{"job":%q}`, tc.rec1), `{"served":"job-1"}`, baseTS.Add(1*time.Second))
								m2 := makeOutsideMock("m2", http.MethodPost, "/v1/jobs", fmt.Sprintf(`{"job":%q}`, tc.rec2), `{"served":"job-2"}`, baseTS.Add(2*time.Second))
								mm, h := stageOutside(t, ph.inGap, tLive, []*models.Mock{m1, m2})

								// Call 1: live asks SECOND job first -> MUST get job-2.
								st, body, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/jobs", "application/json", fmt.Sprintf(`{"job":%q}`, tc.live2), nil), 5*time.Second)
								if err != nil || st != http.StatusOK || body != `{"served":"job-2"}` {
									t.Fatalf("second job first: got st=%d body=%q err=%v, want 200 job-2", st, body, err)
								}
								// Call 2: live asks SECOND job a second time -> MUST NOT steal job-1!
								st2, body2, err2 := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/jobs", "application/json", fmt.Sprintf(`{"job":%q}`, tc.live2), nil), 5*time.Second)
								if err2 == nil && st2 == http.StatusOK && body2 == `{"served":"job-1"}` {
									t.Fatalf("repeat of job-2 stole job-1: st=%d body=%q", st2, body2)
								}
								// Call 3: live asks FIRST job -> MUST still get job-1!
								st3, body3, err3 := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/jobs", "application/json", fmt.Sprintf(`{"job":%q}`, tc.live1), nil), 5*time.Second)
								if err3 != nil || st3 != http.StatusOK || body3 != `{"served":"job-1"}` {
									t.Fatalf("first job after second: got st=%d body=%q err=%v, want 200 job-1", st3, body3, err3)
								}
							})
						}
					})

					// 2. URL path writes & reads: second job FIRST, unknown 3rd refused on read.
					t.Run("path_second_job_first", func(t *testing.T) {
						for _, tc := range namedCases {
							t.Run(tc.name, func(t *testing.T) {
								m1 := makeOutsideMock("m1", http.MethodPost, "/v1/jobs/"+tc.rec1, "", `{"served":"job-1"}`, baseTS.Add(1*time.Second))
								m2 := makeOutsideMock("m2", http.MethodPost, "/v1/jobs/"+tc.rec2, "", `{"served":"job-2"}`, baseTS.Add(2*time.Second))
								mm, h := stageOutside(t, ph.inGap, tLive, []*models.Mock{m1, m2})

								st, body, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/jobs/"+tc.live2, "", "", nil), 5*time.Second)
								if err != nil || st != http.StatusOK || body != `{"served":"job-2"}` {
									t.Fatalf("path write second job first: got st=%d body=%q err=%v, want 200 job-2", st, body, err)
								}
								st3, body3, err3 := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/jobs/"+tc.live1, "", "", nil), 5*time.Second)
								if err3 != nil || st3 != http.StatusOK || body3 != `{"served":"job-1"}` {
									t.Fatalf("path write first job after second: got st=%d body=%q err=%v, want 200 job-1", st3, body3, err3)
								}
							})
						}
					})

					// 3. Query param reads: second job FIRST, unknown 3rd job MUST be refused (502).
					t.Run("query_read_second_job_first_and_unknown_refused", func(t *testing.T) {
						for _, tc := range namedCases {
							t.Run(tc.name, func(t *testing.T) {
								m1 := makeOutsideMock("m1", http.MethodGet, "/v1/jobs?name="+tc.rec1, "", `{"served":"job-1"}`, baseTS.Add(1*time.Second))
								m2 := makeOutsideMock("m2", http.MethodGet, "/v1/jobs?name="+tc.rec2, "", `{"served":"job-2"}`, baseTS.Add(2*time.Second))
								mm, h := stageOutside(t, ph.inGap, tLive, []*models.Mock{m1, m2})

								st, body, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/jobs?name="+tc.live2, "", "", nil), 5*time.Second)
								if err != nil || st != http.StatusOK || body != `{"served":"job-2"}` {
									t.Fatalf("query read second job first: got st=%d body=%q err=%v, want 200 job-2", st, body, err)
								}
								stU, bodyU, errU := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/jobs?name="+tc.live3, "", "", nil), 5*time.Second)
								if errU != nil || stU != http.StatusBadGateway {
									t.Fatalf("query read unknown 3rd job %q: got st=%d body=%q err=%v, want 502", tc.live3, stU, bodyU, errU)
								}
							})
						}
					})

					// 4. Bare numeric IDs outside 48h MUST NOT be cut out as dates
					// (tenant-1712345678 vs tenant-1798765432, account_20231105 vs account_20231106).
					t.Run("bare_numeric_outside_48h_never_cross_served", func(t *testing.T) {
						oldCases := []struct {
							name string
							a    string
							b    string
							unk  string
						}{
							{name: "unix10_customer_ids", a: "tenant-1712345678", b: "tenant-1798765432", unk: "tenant-1755555555"},
							{name: "compact8_account_ids", a: "account_20231105", b: "account_20231106", unk: "account_20231109"},
							{name: "unix13_order_ids", a: "ord-1712345678123", b: "ord-1798765432987", unk: "ord-1755555555000"},
						}
						for _, oc := range oldCases {
							t.Run(oc.name, func(t *testing.T) {
								m1 := makeOutsideMock("m1", http.MethodGet, "/v1/accounts/"+oc.a, "", `{"acct":"A"}`, baseTS.Add(1*time.Second))
								m2 := makeOutsideMock("m2", http.MethodGet, "/v1/accounts/"+oc.b, "", `{"acct":"B"}`, baseTS.Add(2*time.Second))
								mm, h := stageOutside(t, ph.inGap, tLive, []*models.Mock{m1, m2})

								// Ask unknown numeric ID -> MUST be refused (502), never cross-served A or B.
								stU, bodyU, errU := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/accounts/"+oc.unk, "", "", nil), 5*time.Second)
								if errU != nil || stU != http.StatusBadGateway {
									t.Fatalf("old numeric ID %q cross-served: st=%d body=%q err=%v, want 502", oc.unk, stU, bodyU, errU)
								}
							})
						}
					})
				})
			}
		})
	}
}
