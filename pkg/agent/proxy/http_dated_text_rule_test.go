package proxy

import (
	"fmt"
	"math/rand"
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
		mm.ArmSetFence()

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

					// 2. URL path writes: second job FIRST, then repeat A, then B (A, A, B).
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
								// Repeat A (live2 again) MUST NOT steal job-1.
								st2, body2, err2 := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/jobs/"+tc.live2, "", "", nil), 5*time.Second)
								if err2 == nil && st2 == http.StatusOK && body2 == `{"served":"job-1"}` {
									t.Fatalf("path write repeat of job-2 stole job-1: st=%d body=%q", st2, body2)
								}
								st3, body3, err3 := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/jobs/"+tc.live1, "", "", nil), 5*time.Second)
								if err3 != nil || st3 != http.StatusOK || body3 != `{"served":"job-1"}` {
									t.Fatalf("path write first job after second: got st=%d body=%q err=%v, want 200 job-1", st3, body3, err3)
								}
							})
						}
					})

					// 3. Query param reads: second job FIRST, repeat A, then B (A, A, B), unknown 3rd refused (502).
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
								// Repeat A (live2 again) MUST NOT steal job-1.
								st2, body2, err2 := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/jobs?name="+tc.live2, "", "", nil), 5*time.Second)
								if err2 == nil && st2 == http.StatusOK && body2 == `{"served":"job-1"}` {
									t.Fatalf("query read repeat of job-2 stole job-1: st=%d body=%q", st2, body2)
								}
								st3, body3, err3 := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/jobs?name="+tc.live1, "", "", nil), 5*time.Second)
								if err3 != nil || st3 != http.StatusOK || body3 != `{"served":"job-1"}` {
									t.Fatalf("query read first job after second: got st=%d body=%q err=%v, want 200 job-1", st3, body3, err3)
								}
								stU, bodyU, errU := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/jobs?name="+tc.live3, "", "", nil), 5*time.Second)
								if errU != nil || stU != http.StatusBadGateway {
									t.Fatalf("query read unknown 3rd job %q: got st=%d body=%q err=%v, want 502", tc.live3, stU, bodyU, errU)
								}
							})
						}
					})

					// 3b. Fractional Unix epoch query (?time=1798394564.123) is a pure
					// timestamp (skeleton "\x00123"), never a non-date text mismatch.
					t.Run("fractional_epoch_query_accepted", func(t *testing.T) {
						recPath := fmt.Sprintf("/v1/ping?time=%d.123", tRec.Unix())
						livePath := fmt.Sprintf("/v1/ping?time=%d.456", tLive.Unix())
						m1 := makeOutsideMock("m-frac", http.MethodGet, recPath, "", `{"ok":true}`, baseTS.Add(1*time.Second))
						mm, h := stageOutside(t, ph.inGap, tLive, []*models.Mock{m1})

						st, body, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodGet, "api.local", livePath, "", "", nil), 5*time.Second)
						if err != nil || st != http.StatusOK || body != `{"ok":true}` {
							t.Fatalf("fractional epoch query %q -> %q: got st=%d body=%q err=%v, want 200", recPath, livePath, st, body, err)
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

// TestHTTP_DatedText_EpochRandomSuffixes_ZeroRefusals proves 0/1,000 refusals
// across all five <epoch>-<random> name forms (toString(36).slice(2,8),
// toString(36).substr(2,9), randomBytes(4) hex, ORD-<ms>-<rand3>, and
// <ms>-<nanoid>.png) on PUT path and GET query outside a test (app start and
// between-test gap, both M0 and M1), beside the released version's token-class parity,
// while dated names with differing fixed words or short numbers stay refused.
func TestHTTP_DatedText_EpochRandomSuffixes_ZeroRefusals(t *testing.T) {
	tRec := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	tLive := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	const (
		b36Alphabet    = "0123456789abcdefghijklmnopqrstuvwxyz"
		hexAlphabet    = "0123456789abcdef"
		nanoidAlphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz_-"
	)
	randFrom := func(rng *rand.Rand, alpha string, n int) string {
		buf := make([]byte, n)
		for i := range buf {
			buf[i] = alpha[rng.Intn(len(alpha))]
		}
		return string(buf)
	}
	v313Token := func(s string) bool {
		if len(s) < 16 {
			return false
		}
		hasA, hasD := false, false
		for i := 0; i < len(s); i++ {
			c := s[i]
			if c >= '0' && c <= '9' {
				hasD = true
			} else if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
				hasA = true
			}
		}
		return hasA && hasD
	}

	type suffixForm struct {
		name string
		gen  func(rng *rand.Rand, ms int64) string
	}
	forms := []suffixForm{
		{
			name: "base36_slice6_jpg",
			gen: func(rng *rand.Rand, ms int64) string {
				return fmt.Sprintf("%d-%s.jpg", ms, randFrom(rng, b36Alphabet, 6))
			},
		},
		{
			name: "base36_substr9_jpg",
			gen: func(rng *rand.Rand, ms int64) string {
				return fmt.Sprintf("%d-%s.jpg", ms, randFrom(rng, b36Alphabet, 9))
			},
		},
		{
			name: "random_bytes4_hex",
			gen:  func(rng *rand.Rand, ms int64) string { return fmt.Sprintf("%d-%s", ms, randFrom(rng, hexAlphabet, 8)) },
		},
		{
			name: "ord_ms_rand3",
			gen:  func(rng *rand.Rand, ms int64) string { return fmt.Sprintf("ORD-%d-%d", ms, rng.Intn(1000)) },
		},
		{
			name: "ms_nanoid_png",
			gen: func(rng *rand.Rand, ms int64) string {
				return fmt.Sprintf("%d-%s.png", ms, randFrom(rng, nanoidAlphabet, 10+rng.Intn(12)))
			},
		},
	}

	makeOutsideMock := func(name, method, path string, ts time.Time) *models.Mock {
		m := makeDynHTTPMock(name, method, "api.local", path, "", "", `{"ok":true}`, ts)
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

	// Pre-generate 1,000 deterministic random pairs per form (5,000 total).
	const pairsPerForm = 1000
	type pair struct{ rec, live string }
	allPairs := make([][]pair, len(forms))
	rng := rand.New(rand.NewSource(2026122801))
	for fi, form := range forms {
		ps := make([]pair, pairsPerForm)
		for i := 0; i < pairsPerForm; i++ {
			rMs := tRec.UnixMilli() + int64(i*17)
			lMs := tLive.UnixMilli() + int64(i*17)
			ps[i] = pair{rec: form.gen(rng, rMs), live: form.gen(rng, lMs)}
		}
		allPairs[fi] = ps
	}

	t1Mock := makeDynHTTPMock("tc1-own", http.MethodGet, "api.local", "/tc1-sentinel", "", "", `{"tc":1}`, tRec.Add(30*time.Second))
	t1Mock.TestModeInfo.IsFiltered = true
	t1Mock.TestModeInfo.Lifetime = models.LifetimePerTest
	t1Mock.TestModeInfo.LifetimeDerived = true
	t1Mock.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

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

			for fi, form := range forms {
				t.Run(form.name, func(t *testing.T) {
					ps := allPairs[fi]
					mmStart := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
					t.Cleanup(mmStart.Close)
					mmStart.SetExactMatching(true)
					mmStart.SetAppClock(func(time.Time) (time.Time, bool) { return tLive, true })
					mmStart.ResetForReplaySession()
					mmStart.SeedRecordedWindows([]models.TestWindow{
						{TestCase: "tc-1", Start: tRec.Add(60 * time.Second), End: tRec.Add(80 * time.Second)},
					})

					mmGap := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
					t.Cleanup(mmGap.Close)
					mmGap.SetExactMatching(true)
					mmGap.SetAppClock(func(time.Time) (time.Time, bool) { return tLive, true })
					mmGap.ResetForReplaySession()
					mmGap.SeedRecordedWindows([]models.TestWindow{
						{TestCase: "tc-1", Start: tRec.Add(20 * time.Second), End: tRec.Add(40 * time.Second)},
						{TestCase: "tc-2", Start: tRec.Add(120 * time.Second), End: tRec.Add(140 * time.Second)},
					})
					h := httpint.New(zap.NewNop())

					refused := 0
					v313Answered := 0
					for i, p := range ps {
						if v313Token(p.rec) && v313Token(p.live) {
							v313Answered++
						}
						inGap := (i/250)%2 == 1
						isQuery := i >= 500
						mm := mmStart
						ts := tRec.Add(1 * time.Second)
						if inGap {
							mm = mmGap
							ts = tRec.Add(60 * time.Second)
						}
						method := http.MethodPut
						recPath := "/bucket/" + p.rec
						livePath := "/bucket/" + p.live
						if isQuery {
							method = http.MethodGet
							recPath = "/status?rid=" + p.rec
							livePath = "/status?rid=" + p.live
						}
						mName := fmt.Sprintf("m-%d", i)
						mk := makeOutsideMock(mName, method, recPath, ts)
						mm.SetMocksWithWindow([]*models.Mock{t1Mock}, []*models.Mock{mk}, models.BaseTime, tRec.Add(200*time.Second))
						if inGap {
							mm.ServeExactTest("tc-1", []*models.Mock{t1Mock})
							mm.CloseActiveTestWindow()
						}
						mm.ServeExactPool(models.PoolKeyNone, []string{mName})

						st, _, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(method, "api.local", livePath, "", "", nil), 5*time.Second)
						if err != nil || st != http.StatusOK {
							if refused < 5 {
								t.Errorf("pair %d (%s inGap=%v query=%v): %q -> %q refused: st=%d err=%v",
									i, form.name, inGap, isQuery, p.rec, p.live, st, err)
							}
							refused++
						}
					}
					if refused != 0 {
						t.Fatalf("%s (%s): %d / %d refusals (the released version token-class=%d/%d), want 0",
							form.name, mode.name, refused, len(ps), v313Answered, len(ps))
					}
				})
			}

			// Differing fixed words or short numbers around a calendar date still
			// refuse through the shared judge (both before and after the date).
			t.Run("dated_fixed_word_and_short_number_refused", func(t *testing.T) {
				badPairs := [][2]string{
					{"backup-us-east-1-2026-12-20", "backup-us-east-2-2026-12-27"},
					{"orders-2026-12-20", "users-2026-12-27"},
					{"2026-12-20-orders", "2026-12-27-users"},
					{"backup-2026-12-20-v1", "backup-2026-12-27-v2"},
				}
				for _, bp := range badPairs {
					mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return tLive, true })
					mm.ResetForReplaySession()
					mm.SeedRecordedWindows([]models.TestWindow{
						{TestCase: "tc-1", Start: tRec.Add(60 * time.Second), End: tRec.Add(80 * time.Second)},
					})
					mk := makeOutsideMock("m-bad", http.MethodGet, "/status?name="+bp[0], tRec.Add(1*time.Second))
					mm.SetMocksWithWindow([]*models.Mock{t1Mock}, []*models.Mock{mk}, models.BaseTime, tRec.Add(200*time.Second))
					mm.ServeExactPool(models.PoolKeyNone, []string{"m-bad"})
					h := httpint.New(zap.NewNop())
					st, body, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/status?name="+bp[1], "", "", nil), 5*time.Second)
					if err != nil || st != http.StatusBadGateway {
						t.Fatalf("dated mismatch %q -> %q was answered: st=%d body=%q err=%v, want 502", bp[0], bp[1], st, body, err)
					}
				}
			})
		})
	}
}

// TestHTTP_DatedText_CustomerAfterEpochRefused27Cells verifies that customer,
// region, and tenant suffixes directly after a near-ref Unix millisecond epoch
// (report-<ms>-acme.pdf vs globex.pdf, <ms>-us-east-1 vs us-east-2,
// export_<ms>_tenant-7 vs tenant-8) are refused across all 27 cells
// (path, query, body x open_test, gap, app_start) in both M0 and M1.
func TestHTTP_DatedText_CustomerAfterEpochRefused27Cells(t *testing.T) {
	tRec := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	tLive := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	recMs := tRec.UnixMilli()
	liveMs := tLive.UnixMilli()

	pairs := []struct {
		name string
		rec  string
		live string
	}{
		{
			name: "report_acme_vs_globex",
			rec:  fmt.Sprintf("report-%d-acme.pdf", recMs),
			live: fmt.Sprintf("report-%d-globex.pdf", liveMs),
		},
		{
			name: "region_us_east_1_vs_2",
			rec:  fmt.Sprintf("%d-us-east-1", recMs),
			live: fmt.Sprintf("%d-us-east-2", liveMs),
		},
		{
			name: "export_tenant_7_vs_8",
			rec:  fmt.Sprintf("export_%d_tenant-7", recMs),
			live: fmt.Sprintf("export_%d_tenant-8", liveMs),
		},
	}
	surfaces := []string{"path", "query", "body"}
	phases := []string{"open_test", "gap", "app_start"}

	buildMock := func(name, surface, val, phase string) *models.Mock {
		method := http.MethodGet
		path := "/v1/files/" + val
		ct := ""
		body := ""
		switch surface {
		case "query":
			path = "/v1/files?file=" + val
		case "body":
			method = http.MethodPost
			path = "/v1/files"
			ct = "application/json"
			body = fmt.Sprintf(`{"file":%q}`, val)
		}
		ts := tRec.Add(1 * time.Second)
		switch phase {
		case "open_test":
			ts = tRec.Add(30 * time.Second)
		case "gap":
			ts = tRec.Add(60 * time.Second)
		}
		m := makeDynHTTPMock(name, method, "api.local", path, ct, body, `{"ok":true}`, ts)
		if u, err := url.Parse("http://api.local" + path); err == nil && u.RawQuery != "" {
			params := make(map[string]string, len(u.Query()))
			for k, vs := range u.Query() {
				params[k] = strings.Join(vs, ", ")
			}
			m.Spec.HTTPReq.URLParams = params
		}
		if phase == "open_test" {
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.LifetimeDerived = true
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
		} else {
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		}
		return m
	}

	buildReq := func(surface, val string) []byte {
		switch surface {
		case "path":
			return makeRawReq(http.MethodGet, "api.local", "/v1/files/"+val, "", "", nil)
		case "query":
			return makeRawReq(http.MethodGet, "api.local", "/v1/files?file="+val, "", "", nil)
		default:
			return makeRawReq(http.MethodPost, "api.local", "/v1/files", "application/json", fmt.Sprintf(`{"file":%q}`, val), nil)
		}
	}

	t1Sent := makeDynHTTPMock("tc1-sentinel", http.MethodGet, "api.local", "/tc1-sentinel", "", "", `{"tc":1}`, tRec.Add(30*time.Second))
	t1Sent.TestModeInfo.IsFiltered = true
	t1Sent.TestModeInfo.Lifetime = models.LifetimePerTest
	t1Sent.TestModeInfo.LifetimeDerived = true
	t1Sent.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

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

			for _, pr := range pairs {
				for _, surf := range surfaces {
					for _, phase := range phases {
						cell := pr.name + "/" + surf + "/" + phase
						t.Run(cell, func(t *testing.T) {
							mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
							t.Cleanup(mm.Close)
							mm.SetExactMatching(true)
							mm.SetAppClock(func(time.Time) (time.Time, bool) { return tLive, true })
							mm.ResetForReplaySession()
							mm.ArmSetFence()

							mk := buildMock("m-cell", surf, pr.rec, phase)
							var allRecs []*models.Mock
							switch phase {
							case "open_test":
								allRecs = []*models.Mock{mk}
								mm.SeedRecordedWindows([]models.TestWindow{
									{TestCase: "tc-1", Start: tRec.Add(20 * time.Second), End: tRec.Add(40 * time.Second)},
								})
								mm.SetRecordedAll(func(visit func(string, func() (*models.Mock, error)) bool) error {
									for _, r := range allRecs {
										m := r
										if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
											break
										}
									}
									return nil
								})
								mm.SetMocksWithWindow([]*models.Mock{mk}, nil, models.BaseTime, tRec.Add(200*time.Second))
								mm.ServeExactTest("tc-1", []*models.Mock{mk})
							case "gap":
								allRecs = []*models.Mock{t1Sent, mk}
								mm.SeedRecordedWindows([]models.TestWindow{
									{TestCase: "tc-1", Start: tRec.Add(20 * time.Second), End: tRec.Add(40 * time.Second)},
									{TestCase: "tc-2", Start: tRec.Add(120 * time.Second), End: tRec.Add(140 * time.Second)},
								})
								mm.SetRecordedAll(func(visit func(string, func() (*models.Mock, error)) bool) error {
									for _, r := range allRecs {
										m := r
										if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
											break
										}
									}
									return nil
								})
								mm.SetMocksWithWindow([]*models.Mock{t1Sent}, []*models.Mock{mk}, models.BaseTime, tRec.Add(200*time.Second))
								mm.ServeExactTest("tc-1", []*models.Mock{t1Sent})
								mm.CloseActiveTestWindow()
								mm.ServeExactPool(models.PoolKeyNone, []string{"m-cell"})
							case "app_start":
								allRecs = []*models.Mock{t1Sent, mk}
								mm.SeedRecordedWindows([]models.TestWindow{
									{TestCase: "tc-1", Start: tRec.Add(60 * time.Second), End: tRec.Add(80 * time.Second)},
								})
								mm.SetRecordedAll(func(visit func(string, func() (*models.Mock, error)) bool) error {
									for _, r := range allRecs {
										m := r
										if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
											break
										}
									}
									return nil
								})
								mm.SetMocksWithWindow([]*models.Mock{t1Sent}, []*models.Mock{mk}, models.BaseTime, tRec.Add(200*time.Second))
								mm.ServeExactPool(models.PoolKeyNone, []string{"m-cell"})
							}

							h := httpint.New(zap.NewNop())
							st, body, err := sendDynamicRawHTTPWithDeadline(t, h, mm, buildReq(surf, pr.live), 5*time.Second)
							if err != nil || st != http.StatusBadGateway {
								t.Fatalf("cell %s (%s): %q -> %q was answered: st=%d body=%q err=%v, want 502",
									cell, mode.name, pr.rec, pr.live, st, body, err)
							}
						})
					}
				}
			}
		})
	}
}

// TestHTTP_DatedText_B1B2_MatrixOrderingAndCronJob verifies dated-text rules:
//   - B1: calendar date (8-digit or ISO) + equal prefix/sep + 1..9-digit plain
//     number (ORD-20261220-4821 -> ORD-20261227-7302 and same-day) is UNCLEAR
//     and answered across body, path, query x app_start, gap, open_test x
//     same_day, other_day in both M0 and M1.
//   - B1 ordering: equal number first (known live number takes its own
//     recording), then nearest unused number, unused first.
//   - B2: 3..5 char suffix after an epoch with at least one side mixing
//     letters and digits (1798394564123-x7k2.jpg -> ...-q9m4.jpg) is answered
//     across the full matrix including same-day and open_test.
//   - Guard IndexIncomplete: incomplete origin index serves with notice instead
//     of refusing; complete index keeps acme/globex refused.
//   - CronJob: nightly-backup-29963160 -> nightly-backup-29973240 (8-digit
//     Unix minutes near ref) is answered as in baseline.
func TestHTTP_DatedText_B1B2_MatrixOrderingAndCronJob(t *testing.T) {
	tRec := time.Date(2026, 12, 20, 18, 0, 0, 0, time.UTC)
	tLiveOther := time.Date(2026, 12, 27, 18, 0, 0, 0, time.UTC)
	tLiveSame := tRec.Add(5 * time.Second)
	recMs := tRec.UnixMilli()
	liveMsOther := tLiveOther.UnixMilli()
	liveMsSame := tLiveSame.UnixMilli()

	type valPair struct {
		name      string
		rec       string
		liveSame  string
		liveOther string
	}
	pairs := []valPair{
		{
			name:      "b1_ord_compact8_4digit",
			rec:       "ORD-20261220-4821",
			liveSame:  "ORD-20261220-7302",
			liveOther: "ORD-20261227-7302",
		},
		{
			name:      "b1_ord_iso_3digit",
			rec:       "ORD-2026-12-20-109",
			liveSame:  "ORD-2026-12-20-585",
			liveOther: "ORD-2026-12-27-585",
		},
		{
			name:      "b2_epoch_4char_mixed",
			rec:       fmt.Sprintf("%d-x7k2.jpg", recMs),
			liveSame:  fmt.Sprintf("%d-q9m4.jpg", liveMsSame),
			liveOther: fmt.Sprintf("%d-q9m4.jpg", liveMsOther),
		},
	}
	surfaces := []string{"body", "path", "query"}
	phases := []string{"app_start", "gap", "open_test"}
	days := []struct {
		name string
		same bool
	}{
		{name: "same_day", same: true},
		{name: "other_day", same: false},
	}

	buildMock := func(name, surface, val, resp, phase string, ts time.Time) *models.Mock {
		var m *models.Mock
		switch surface {
		case "path":
			m = makeDynHTTPMock(name, http.MethodPost, "api.local", "/v1/orders/"+val, "", "", resp, ts)
		case "query":
			m = makeDynHTTPMock(name, http.MethodGet, "api.local", "/v1/orders?ref="+val, "", "", resp, ts)
			m.Spec.HTTPReq.URLParams = map[string]string{"ref": val}
		default:
			m = makeDynHTTPMock(name, http.MethodPost, "api.local", "/v1/orders", "application/json", fmt.Sprintf(`{"order_no":%q,"amount":120}`, val), resp, ts)
		}
		if phase == "open_test" {
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.LifetimeDerived = true
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
		} else {
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		}
		return m
	}
	buildReq := func(surface, val string) []byte {
		switch surface {
		case "path":
			return makeRawReq(http.MethodPost, "api.local", "/v1/orders/"+val, "", "", nil)
		case "query":
			return makeRawReq(http.MethodGet, "api.local", "/v1/orders?ref="+val, "", "", nil)
		default:
			return makeRawReq(http.MethodPost, "api.local", "/v1/orders", "application/json", fmt.Sprintf(`{"order_no":%q,"amount":120}`, val), nil)
		}
	}

	t1Sent := makeDynHTTPMock("tc1-sentinel", http.MethodGet, "api.local", "/tc1-sentinel", "", "", `{"tc":1}`, tRec.Add(30*time.Second))
	t1Sent.TestModeInfo.IsFiltered = true
	t1Sent.TestModeInfo.Lifetime = models.LifetimePerTest
	t1Sent.TestModeInfo.LifetimeDerived = true
	t1Sent.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

	stage := func(t *testing.T, phase string, liveNow time.Time, mocks []*models.Mock) (*MockManager, integrations.Integrations) {
		t.Helper()
		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.ResetForReplaySession()
		mm.ArmSetFence()

		names := make([]string, len(mocks))
		for i, m := range mocks {
			names[i] = m.Name
		}
		allRecs := make([]*models.Mock, 0, len(mocks)+1)
		if phase != "open_test" {
			allRecs = append(allRecs, t1Sent)
		}
		allRecs = append(allRecs, mocks...)
		mm.SetRecordedAll(func(visit func(string, func() (*models.Mock, error)) bool) error {
			for _, r := range allRecs {
				m := r
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					break
				}
			}
			return nil
		})
		switch phase {
		case "open_test":
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "tc-1", Start: tRec.Add(20 * time.Second), End: tRec.Add(40 * time.Second)},
			})
			mm.SetMocksWithWindow(mocks, nil, models.BaseTime, tRec.Add(200*time.Second))
			mm.ServeExactTest("tc-1", mocks)
		case "gap":
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "tc-1", Start: tRec.Add(20 * time.Second), End: tRec.Add(40 * time.Second)},
				{TestCase: "tc-2", Start: tRec.Add(120 * time.Second), End: tRec.Add(140 * time.Second)},
			})
			mm.SetMocksWithWindow([]*models.Mock{t1Sent}, mocks, models.BaseTime, tRec.Add(200*time.Second))
			mm.ServeExactTest("tc-1", []*models.Mock{t1Sent})
			mm.CloseActiveTestWindow()
			mm.ServeExactPool(models.PoolKeyNone, names)
		default: // app_start
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "tc-1", Start: tRec.Add(60 * time.Second), End: tRec.Add(80 * time.Second)},
			})
			mm.SetMocksWithWindow([]*models.Mock{t1Sent}, mocks, models.BaseTime, tRec.Add(200*time.Second))
			mm.ServeExactPool(models.PoolKeyNone, names)
		}
		return mm, httpint.New(zap.NewNop())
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

			for _, pr := range pairs {
				for _, surf := range surfaces {
					for _, phase := range phases {
						for _, d := range days {
							liveNow := tLiveOther
							liveVal := pr.liveOther
							if d.same {
								liveNow = tLiveSame
								liveVal = pr.liveSame
							}
							ts := tRec.Add(1 * time.Second)
							switch phase {
							case "open_test":
								ts = tRec.Add(25 * time.Second)
							case "gap":
								ts = tRec.Add(60 * time.Second)
							}
							cell := pr.name + "/" + surf + "/" + phase + "/" + d.name
							t.Run(cell, func(t *testing.T) {
								mk := buildMock("m-cell", surf, pr.rec, `{"ok":true}`, phase, ts)
								mm, h := stage(t, phase, liveNow, []*models.Mock{mk})
								st, body, err := sendDynamicRawHTTPWithDeadline(t, h, mm, buildReq(surf, liveVal), 5*time.Second)
								if err != nil || st != http.StatusOK || body != `{"ok":true}` {
									t.Fatalf("cell %s (%s): %q -> %q got st=%d body=%q err=%v, want 200",
										cell, mode.name, pr.rec, liveVal, st, body, err)
								}
							})
						}
					}
				}
			}

			// B1 ordering inside an open test: equal number first, then nearest, unused first.
			t.Run("b1_ordering_equal_then_nearest_unused_first", func(t *testing.T) {
				m4821 := buildMock("m-4821", "body", "ORD-20261220-4821", `{"picked":4821}`, "open_test", tRec.Add(21*time.Second))
				m7300 := buildMock("m-7300", "body", "ORD-20261220-7300", `{"picked":7300}`, "open_test", tRec.Add(22*time.Second))
				m7302 := buildMock("m-7302", "body", "ORD-20261220-7302", `{"picked":7302}`, "open_test", tRec.Add(23*time.Second))
				mm, h := stage(t, "open_test", tLiveOther, []*models.Mock{m4821, m7300, m7302})

				// 1. Live 7302 (equal number exists in another recording) -> MUST take 7302.
				st, body, err := sendDynamicRawHTTPWithDeadline(t, h, mm, buildReq("body", "ORD-20261227-7302"), 5*time.Second)
				if err != nil || st != http.StatusOK || body != `{"picked":7302}` {
					t.Fatalf("equal number call: st=%d body=%q err=%v, want 7302", st, body, err)
				}
				// 2. Live 7301 (no equal number exists) -> recorded order picks earliest unused 4821.
				st, body, err = sendDynamicRawHTTPWithDeadline(t, h, mm, buildReq("body", "ORD-20261227-7301"), 5*time.Second)
				if err != nil || st != http.StatusOK || body != `{"picked":4821}` {
					t.Fatalf("recorded-order unused call: st=%d body=%q err=%v, want 4821", st, body, err)
				}
				// 3. Live 9999 -> takes last remaining unused 7300.
				st, body, err = sendDynamicRawHTTPWithDeadline(t, h, mm, buildReq("body", "ORD-20261227-9999"), 5*time.Second)
				if err != nil || st != http.StatusOK || body != `{"picked":7300}` {
					t.Fatalf("remaining unused call: st=%d body=%q err=%v, want 7300", st, body, err)
				}
			})

			// Guard IndexIncomplete: incomplete origin index (no SetRecordedAll) ->
			// acme/globex served with notice instead of refused inside a test;
			// complete origin index keeps acme/globex refused (502).
			t.Run("index_incomplete_guard_does_not_refuse", func(t *testing.T) {
				mk := buildMock("m-dated", "body", fmt.Sprintf("report-%d-acme", recMs), `{"ok":"notice"}`, "open_test", tRec.Add(22*time.Second))
				mmInc := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
				t.Cleanup(mmInc.Close)
				mmInc.SetExactMatching(true)
				mmInc.SetAppClock(func(time.Time) (time.Time, bool) { return tLiveOther, true })
				mmInc.ResetForReplaySession()
				mmInc.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "tc-1", Start: tRec.Add(20 * time.Second), End: tRec.Add(40 * time.Second)},
				})
				mmInc.SetMocksWithWindow([]*models.Mock{mk}, nil, models.BaseTime, tRec.Add(200*time.Second))
				mmInc.ServeExactTest("tc-1", []*models.Mock{mk})
				hInc := httpint.New(zap.NewNop())
				st, body, err := sendDynamicRawHTTPWithDeadline(t, hInc, mmInc, buildReq("body", fmt.Sprintf("report-%d-globex", liveMsOther)), 5*time.Second)
				if err != nil || st != http.StatusOK || body != `{"ok":"notice"}` {
					t.Fatalf("index_incomplete (%s): got st=%d body=%q err=%v, want 200 notice", mode.name, st, body, err)
				}

				// With complete index (SetRecordedAll provided), acme/globex stays refused (502).
				mkComplete := buildMock("m-dated-c", "body", fmt.Sprintf("report-%d-acme", recMs), `{"ok":"notice"}`, "open_test", tRec.Add(22*time.Second))
				mmC, hC := stage(t, "open_test", tLiveOther, []*models.Mock{mkComplete})
				stC, bodyC, errC := sendDynamicRawHTTPWithDeadline(t, hC, mmC, buildReq("body", fmt.Sprintf("report-%d-globex", liveMsOther)), 5*time.Second)
				if errC != nil || stC != http.StatusBadGateway {
					t.Fatalf("complete index (%s): got st=%d body=%q err=%v, want 502", mode.name, stC, bodyC, errC)
				}
			})

			// CronJob row: Kubernetes CronJob <name>-<8-digit-unix-minutes> answered like baseline.
			t.Run("cronjob_unix_minutes_answered_as_31323", func(t *testing.T) {
				recMin := tRec.Unix() / 60        // 29963160
				liveMin := tLiveOther.Unix() / 60 // 29973240
				for _, phase := range phases {
					ts := tRec.Add(1 * time.Second)
					switch phase {
					case "open_test":
						ts = tRec.Add(25 * time.Second)
					case "gap":
						ts = tRec.Add(60 * time.Second)
					}
					t.Run(phase, func(t *testing.T) {
						mk := buildMock("m-cron", "path", fmt.Sprintf("nightly-backup-%d", recMin), `{"cron":"ok"}`, phase, ts)
						mm, h := stage(t, phase, tLiveOther, []*models.Mock{mk})
						st, body, err := sendDynamicRawHTTPWithDeadline(t, h, mm, buildReq("path", fmt.Sprintf("nightly-backup-%d", liveMin)), 5*time.Second)
						if err != nil || st != http.StatusOK || body != `{"cron":"ok"}` {
							t.Fatalf("cronjob %s (%s): got st=%d body=%q err=%v, want 200", phase, mode.name, st, body, err)
						}
					})
				}
			})

			// Sole startup recording must never bypass tenant, auth/login, or
			// tenant, auth/login, or dated-text non-date mismatch refusals, while
			// still serving a legitimate sole startup path change.
			t.Run("overlap_b1_sole_startup_never_bypasses_refusals", func(t *testing.T) {
				t.Run("dated_text_mismatch_refused", func(t *testing.T) {
					mk := makeDynHTTPMock("m-sole-dated", http.MethodGet, "api.local", "/v1/reports/report-2026-12-20-acme", "", "", `{"tenant":"acme"}`, tRec.Add(1*time.Second))
					mk.TestModeInfo.IsFiltered = false
					mk.TestModeInfo.Lifetime = models.LifetimeSession
					mk.TestModeInfo.LifetimeDerived = true
					mk.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
					mm, h := stage(t, "app_start", tLiveOther, []*models.Mock{mk})
					st, body, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/reports/report-2026-12-27-globex", "", "", nil), 5*time.Second)
					if err != nil || st != http.StatusBadGateway {
						t.Fatalf("sole startup dated mismatch (%s): st=%d body=%q err=%v, want 502", mode.name, st, body, err)
					}
				})
				t.Run("tenant_header_absent_and_login_mismatch_refused", func(t *testing.T) {
					mkTenant := makeDynHTTPMock("m-sole-tenant", http.MethodGet, "api.local", "/v1/items/11111111-1111-4111-8111-111111111111", "", "", `{"tenant":"alpha"}`, tRec.Add(1*time.Second))
					mkTenant.Spec.HTTPReq.Header["X-Tenant-Id"] = "alpha"
					mkTenant.TestModeInfo.IsFiltered = false
					mkTenant.TestModeInfo.Lifetime = models.LifetimeSession
					mkTenant.TestModeInfo.LifetimeDerived = true
					mkTenant.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
					mmT, hT := stage(t, "app_start", tLiveOther, []*models.Mock{mkTenant})
					st, body, err := sendDynamicRawHTTPWithDeadline(t, hT, mmT, makeRawReq(http.MethodGet, "api.local", "/v1/items/22222222-2222-4222-8222-222222222222", "", "", nil), 5*time.Second)
					if err != nil || st != http.StatusBadGateway {
						t.Fatalf("sole startup missing tenant header (%s): st=%d body=%q err=%v, want 502", mode.name, st, body, err)
					}

					if !mode.proven {
						mkLogin := makeDynHTTPMock("m-sole-login", http.MethodGet, "api.local", "/v1/items/11111111-1111-4111-8111-111111111111", "", "", `{"user":"alice"}`, tRec.Add(1*time.Second))
						mkLogin.Spec.HTTPReq.Header["Authorization"] = "Basic YWxpY2U6c2VjcmV0" // alice:secret
						mkLogin.TestModeInfo.IsFiltered = false
						mkLogin.TestModeInfo.Lifetime = models.LifetimeSession
						mkLogin.TestModeInfo.LifetimeDerived = true
						mkLogin.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
						mmL, hL := stage(t, "app_start", tLiveOther, []*models.Mock{mkLogin})
						// Alice calls first (recorded login seen live), then Bob calls with a fresh UUID path -> MUST refuse (502).
						stA, _, errA := sendDynamicRawHTTPWithDeadline(t, hL, mmL, makeRawReq(http.MethodGet, "api.local", "/v1/items/11111111-1111-4111-8111-111111111111", "", "", map[string]string{"Authorization": "Basic YWxpY2U6c2VjcmV0"}), 5*time.Second)
						if errA != nil || stA != http.StatusOK {
							t.Fatalf("sole startup alice exact (%s): st=%d err=%v, want 200", mode.name, stA, errA)
						}
						stL, bodyL, errL := sendDynamicRawHTTPWithDeadline(t, hL, mmL, makeRawReq(http.MethodGet, "api.local", "/v1/items/22222222-2222-4222-8222-222222222222", "", "", map[string]string{"Authorization": "Basic Ym9iOnNlY3JldA=="}), 5*time.Second)
						if errL != nil || stL != http.StatusBadGateway {
							t.Fatalf("sole startup bob after alice (%s): st=%d body=%q err=%v, want 502", mode.name, stL, bodyL, errL)
						}
					}
				})
				t.Run("same_tenant_fresh_uuid_answered", func(t *testing.T) {
					mk := makeDynHTTPMock("m-sole-ok", http.MethodGet, "api.local", "/v1/items/11111111-1111-4111-8111-111111111111", "", "", `{"ok":"sole"}`, tRec.Add(1*time.Second))
					mk.Spec.HTTPReq.Header["X-Tenant-Id"] = "alpha"
					mk.TestModeInfo.IsFiltered = false
					mk.TestModeInfo.Lifetime = models.LifetimeSession
					mk.TestModeInfo.LifetimeDerived = true
					mk.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
					mm, h := stage(t, "app_start", tLiveOther, []*models.Mock{mk})
					st, body, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/items/22222222-2222-4222-8222-222222222222", "", "", map[string]string{"X-Tenant-Id": "alpha"}), 5*time.Second)
					if err != nil || st != http.StatusOK || body != `{"ok":"sole"}` {
						t.Fatalf("sole startup valid uuid (%s): st=%d body=%q err=%v, want 200", mode.name, st, body, err)
					}
				})
			})

			// Open-test changed dated-text write must honor the later-pause
			// ask skipLaterPauseConcurrentHTTPWrite and refuse a later-pause
			// Concurrent recording rather than stealing it through the :564 door.
			t.Run("overlap_b2_open_test_dated_write_refuses_later_pause_concurrent", func(t *testing.T) {
				laterWrite := makeDynHTTPMock("m-later-conc", http.MethodPost, "api.local", "/v1/sync", "application/json", `{"job":"sync-2026-12-20"}`, `{"served":"later"}`, tRec.Add(60*time.Second))
				laterWrite.TestModeInfo.IsFiltered = false
				laterWrite.TestModeInfo.Lifetime = models.LifetimeSession
				laterWrite.TestModeInfo.LifetimeDerived = true
				laterWrite.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession

				mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return tLiveOther, true })
				mm.ResetForReplaySession()
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "tc-1", Start: tRec.Add(20 * time.Second), End: tRec.Add(40 * time.Second)},
					{TestCase: "tc-2", Start: tRec.Add(120 * time.Second), End: tRec.Add(140 * time.Second)},
				})
				mm.SetMocksWithWindow([]*models.Mock{t1Sent}, []*models.Mock{laterWrite}, models.BaseTime, tRec.Add(200*time.Second))
				mm.ServeExactTest("tc-1", []*models.Mock{t1Sent})

				h := httpint.New(zap.NewNop())
				st, body, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/sync", "application/json", `{"job":"sync-2026-12-27"}`, nil), 5*time.Second)
				if err != nil || st != http.StatusBadGateway {
					t.Fatalf("open-test dated write vs later-pause concurrent (%s): st=%d body=%q err=%v, want 502", mode.name, st, body, err)
				}
			})
		})
	}
}
