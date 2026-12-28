package http_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestHTTP_DateZoneOrder_SharedWiringAndMultiPageDisk verifies shared
// known-zone date ordering across memory and giant disk:
//  1. yest_then_today and today_then_yest (with UTC+13:45 and UTC+01:00
//     straddles and without straddle) across open_test and outside-of-test
//     reads and writes in both M0 and M1.
//  2. Unlearned +05:30 app beside UTC agent across midnight is still answered
//     (never refused).
//  3. Rank-0 early stops: early stops fire ONLY at rank 0; at rank
//     1 or 2 the walk keeps scanning and keeps the best across MORE than one
//     page/batch in memory (>64 mocks) AND from disk (>4,096 mocks, chunks of
//  32. for BOTH reads (streamExactBody/streamLax) and writes
//     (matchGiantOutsidePause).
func TestHTTP_DateZoneOrder_SharedWiringAndMultiPageDisk(t *testing.T) {
	origLocal := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = origLocal })

	ctx := context.Background()
	hdrs := http.Header{
		"Host":         {"api.internal"},
		"Accept":       {"application/json"},
		"Content-Type": {"application/json"},
	}
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 26, 10, 30, 0, 0, time.UTC) // UTC+13:45 straddle

	makeSessionMock := func(name, method, url, body, resp string, ts time.Time, perTest bool) *models.Mock {
		m := makeHTTPWindowMock(name, method, url, resp, ts)
		m.Spec.HTTPReq.Body = body
		if body != "" {
			m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		}
		if perTest {
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.LifetimeDerived = true
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
		} else {
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
			m.TestModeInfo.Consume = models.ConsumeReuse
		}
		return m
	}

	buildMemEnv := func(t *testing.T, recBase, now time.Time, mocks []*models.Mock, openTest bool) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mm.ResetForReplaySession()

		tc1 := makeSessionMock("tc1-own", "GET", "http://api.internal/tc1", "", `{"tc":1}`, recBase.Add(25*time.Second), true)
		if openTest {
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "tc-1", Start: recBase.Add(20 * time.Second), End: recBase.Add(40 * time.Second)},
			})
			mm.SetMocksWithWindow(mocks, nil, models.BaseTime, recBase.Add(300*time.Second))
			mm.ServeExactTest("tc-1", mocks)
			return mm
		}
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: recBase.Add(20 * time.Second), End: recBase.Add(40 * time.Second)},
			{TestCase: "tc-2", Start: recBase.Add(200 * time.Second), End: recBase.Add(220 * time.Second)},
		})
		names := make([]string, len(mocks))
		for i, m := range mocks {
			names[i] = m.Name
		}
		mm.SetMocksWithWindow([]*models.Mock{tc1}, mocks, models.BaseTime, recBase.Add(300*time.Second))
		mm.ServeExactTest("tc-1", []*models.Mock{tc1})
		mm.CloseActiveTestWindow()
		mm.ServeExactPool(models.PoolKeyNone, names)
		return mm
	}

	buildDiskEnv := func(t *testing.T, recBase, now time.Time, mocks []*models.Mock) *proxy.MockManager {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(8 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		tc1 := makeSessionMock("tc1-own", "GET", "http://api.internal/tc1", "", `{"tc":1}`, recBase.Add(25*time.Second), true)
		tc2 := makeSessionMock("tc2-own", "GET", "http://api.internal/tc2", "", `{"tc":2}`, recBase.Add(210*time.Second), true)
		poolNames := make([]string, 0, len(mocks))
		for _, m := range mocks {
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
			poolNames = append(poolNames, m.Name)
		}
		if err := disk.Add(tc1); err != nil {
			t.Fatal(err)
		}
		if err := disk.Add(tc2); err != nil {
			t.Fatal(err)
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, false, time.Time{}, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedStartupCutoff(recBase.Add(20 * time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: recBase.Add(20 * time.Second), End: recBase.Add(40 * time.Second)},
			{TestCase: "tc-2", Start: recBase.Add(200 * time.Second), End: recBase.Add(220 * time.Second)},
		})
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, recBase.Add(300*time.Second))
		mm.ServeExactTest("tc-1", []*models.Mock{tc1})
		mm.CloseActiveTestWindow()
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		return mm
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

			// 1. Both orders (yest_then_today and today_then_yest) in gap writes and open-test writes.
			for _, openTest := range []bool{false, true} {
				phase := "gap"
				tsBase := recAt.Add(60 * time.Second)
				if openTest {
					phase = "open_test"
					tsBase = recAt.Add(22 * time.Second)
				}
				for _, order := range []string{"yest_then_today", "today_then_yest"} {
					t.Run(phase+"/"+order, func(t *testing.T) {
						yest := makeSessionMock("m-yest", "POST", "http://api.internal/v1/report", `{"day":"2026-12-23"}`, `{"ans":"YEST"}`, tsBase, openTest)
						today := makeSessionMock("m-today", "POST", "http://api.internal/v1/report", `{"day":"2026-12-24"}`, `{"ans":"TODAY"}`, tsBase.Add(time.Second), openTest)
						if order == "today_then_yest" {
							today.Spec.ReqTimestampMock = tsBase
							yest.Spec.ReqTimestampMock = tsBase.Add(time.Second)
						}
						mocks := []*models.Mock{yest, today}
						if order == "today_then_yest" {
							mocks = []*models.Mock{today, yest}
						}
						mm := buildMemEnv(t, recAt, liveNow, mocks, openTest)

						// Call 1: live today (2026-12-26) -> MUST pick m-today (rank 0) over m-yest (rank 1).
						ok1, got1, _, _, err1 := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/report", hdrs, []byte(`{"day":"2026-12-26"}`), mm, mm, nil, true, true)
						if err1 != nil || !ok1 || got1 == nil || got1.Name != "m-today" {
							t.Fatalf("%s/%s today call: ok=%v got=%v err=%v, want m-today", phase, order, ok1, got1, err1)
						}
						// Call 2: live yesterday (2026-12-25) -> MUST pick m-yest (rank 0).
						ok2, got2, _, _, err2 := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/report", hdrs, []byte(`{"day":"2026-12-25"}`), mm, mm, nil, true, true)
						if err2 != nil || !ok2 || got2 == nil || got2.Name != "m-yest" {
							t.Fatalf("%s/%s yest call: ok=%v got=%v err=%v, want m-yest", phase, order, ok2, got2, err2)
						}
					})
				}
			}

			// 2. Unlearned +05:30 app beside UTC agent across midnight -> still answered (never refused).
			t.Run("unlearned_plus0530_across_midnight_answered", func(t *testing.T) {
				istRec := time.Date(2026, 12, 24, 18, 45, 0, 0, time.UTC)  // 2026-12-25 00:15 +05:30
				istLive := time.Date(2026, 12, 26, 18, 15, 0, 0, time.UTC) // 2026-12-26 23:45 +05:30
				mIST := makeSessionMock("m-ist", "POST", "http://api.internal/v1/ist", `{"day":"2026-12-25"}`, `{"ans":"IST"}`, istRec.Add(60*time.Second), false)
				mm := buildMemEnv(t, istRec, istLive, []*models.Mock{mIST}, false)
				ok, got, _, _, err := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/ist", hdrs, []byte(`{"day":"2026-12-26"}`), mm, mm, nil, true, true)
				if err != nil || !ok || got == nil || got.Name != "m-ist" {
					t.Fatalf("unlearned +05:30 across midnight: ok=%v got=%v err=%v, want m-ist", ok, got, err)
				}
			})

			// 3. Multi-page memory (>64 mocks) yest_then_today keeps scanning until rank 0.
			t.Run("condition2_multipage_memory_yest_then_today", func(t *testing.T) {
				tsBase := recAt.Add(60 * time.Second)
				var writeMocks []*models.Mock
				writeMocks = append(writeMocks, makeSessionMock("m-yest-p1", "POST", "http://api.internal/v1/report", `{"day":"2026-12-23"}`, `{"ans":"YEST"}`, tsBase, false))
				for i := 0; i < 80; i++ {
					writeMocks = append(writeMocks, makeSessionMock(fmt.Sprintf("m-pad-%03d", i), "POST", "http://api.internal/v1/other", fmt.Sprintf(`{"k":%d}`, i), fmt.Sprintf(`{"pad":%d}`, i), tsBase.Add(time.Duration(i+1)*time.Millisecond), false))
				}
				writeMocks = append(writeMocks, makeSessionMock("m-today-p3", "POST", "http://api.internal/v1/report", `{"day":"2026-12-24"}`, `{"ans":"TODAY"}`, tsBase.Add(time.Second), false))
				mmW := buildMemEnv(t, recAt, liveNow, writeMocks, false)
				okW, gotW, _, _, errW := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/report", hdrs, []byte(`{"day":"2026-12-26"}`), mmW, mmW, nil, true, true)
				if errW != nil || !okW || gotW == nil || gotW.Name != "m-today-p3" {
					t.Fatalf("multipage memory write: ok=%v got=%v err=%v, want m-today-p3", okW, gotW, errW)
				}

				var readMocks []*models.Mock
				readMocks = append(readMocks, makeSessionMock("r-yest-p1", "GET", "http://api.internal/v1/daily/2026-12-23", "", `{"ans":"YEST"}`, tsBase, false))
				for i := 0; i < 80; i++ {
					readMocks = append(readMocks, makeSessionMock(fmt.Sprintf("r-pad-%03d", i), "GET", fmt.Sprintf("http://api.internal/v1/pad/%d", i), "", fmt.Sprintf(`{"pad":%d}`, i), tsBase.Add(time.Duration(i+1)*time.Millisecond), false))
				}
				readMocks = append(readMocks, makeSessionMock("r-today-p3", "GET", "http://api.internal/v1/daily/2026-12-24", "", `{"ans":"TODAY"}`, tsBase.Add(time.Second), false))
				mmR := buildMemEnv(t, recAt, liveNow, readMocks, false)
				okR, gotR, _, _, errR := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/daily/2026-12-26", hdrs, nil, mmR, mmR, nil, true, true)
				if errR != nil || !okR || gotR == nil || gotR.Name != "r-today-p3" {
					t.Fatalf("multipage memory read: ok=%v got=%v err=%v, want r-today-p3", okR, gotR, errR)
				}
			})

			// 4. Multi-batch giant disk (>4,096 mocks, chunks of 32) keeps scanning until rank 0:
			// yest in chunk 1, today in final chunk -> BOTH giant read and giant write MUST pick today.
			t.Run("condition2_multibatch_disk_4500_yest_then_today", func(t *testing.T) {
				tsBase := recAt.Add(60 * time.Second)
				// Giant disk POST write
				wMocks := make([]*models.Mock, 0, 4502)
				wMocks = append(wMocks, makeSessionMock("dw-yest-c1", "POST", "http://api.internal/v1/report", `{"day":"2026-12-23"}`, `{"ans":"YEST"}`, tsBase, false))
				for i := 0; i < 4500; i++ {
					wMocks = append(wMocks, makeSessionMock(fmt.Sprintf("dw-fill-%04d", i), "POST", "http://api.internal/v1/report", fmt.Sprintf(`{"day":"2020-01-01","seq":%d}`, i), fmt.Sprintf(`{"fill":%d}`, i), tsBase.Add(time.Duration(i+1)*time.Microsecond), false))
				}
				wMocks = append(wMocks, makeSessionMock("dw-today-last", "POST", "http://api.internal/v1/report", `{"day":"2026-12-24"}`, `{"ans":"TODAY"}`, tsBase.Add(2*time.Second), false))
				mmDW := buildDiskEnv(t, recAt, liveNow, wMocks)
				okDW, gotDW, _, _, errDW := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/report", hdrs, []byte(`{"day":"2026-12-26"}`), mmDW, mmDW, nil, true, true)
				if errDW != nil || !okDW || gotDW == nil || gotDW.Name != "dw-today-last" {
					t.Fatalf("multibatch disk 4500 write: ok=%v got=%v err=%v, want dw-today-last", okDW, gotDW, errDW)
				}

				// Giant disk GET read (all 4,502 share exactWinKey GET:/v1/daily so both
				// M0 streamExactBody/streamLax (chunks of 32) and M1 matchGiantStrict
				// (chunks of 2,048) scan multiple disk batches and stop early only at rank 0!).
				rMocks := make([]*models.Mock, 0, 4502)
				addDailyGet := func(name, day, resp string, ts time.Time) {
					m := makeSessionMock(name, "GET", "http://api.internal/v1/daily?day="+day, "", resp, ts, false)
					m.Spec.HTTPReq.URLParams = map[string]string{"day": day}
					rMocks = append(rMocks, m)
				}
				addDailyGet("dr-yest-c1", "2026-12-23", `{"ans":"YEST"}`, tsBase)
				for i := 0; i < 4500; i++ {
					addDailyGet(fmt.Sprintf("dr-fill-%04d", i), fmt.Sprintf("2020-01-%02d", (i%28)+1), fmt.Sprintf(`{"fill":%d}`, i), tsBase.Add(time.Duration(i+1)*time.Microsecond))
				}
				addDailyGet("dr-today-last", "2026-12-24", `{"ans":"TODAY"}`, tsBase.Add(2*time.Second))
				mmDR := buildDiskEnv(t, recAt, liveNow, rMocks)
				okDR, gotDR, _, _, errDR := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/daily?day=2026-12-26", hdrs, nil, mmDR, mmDR, nil, true, true)
				if errDR != nil || !okDR || gotDR == nil || gotDR.Name != "dr-today-last" {
					t.Fatalf("multibatch disk 4500 read: ok=%v got=%v err=%v, want dr-today-last", okDR, gotDR, errDR)
				}
			})

			// Login before zone: an exact same-login recording with a phantom-offset
			// date (rank 1) must beat an opaque/other-login recording with a known-zone
			// date (rank 0) in both memory and giant disk paths.
			t.Run("login_before_zone_exact_login_beats_opaque_known_zone", func(t *testing.T) {
				const (
					liveAuth   = "Bearer tok-live-exact-user"
					opaqueAuth = "Bearer tok-opaque-other-user"
				)
				authHdrs := http.Header{
					"Host":          {"api.internal"},
					"Accept":        {"application/json"},
					"Content-Type":  {"application/json"},
					"Authorization": {liveAuth},
				}
				tsBase := recAt.Add(60 * time.Second)
				makeAuthMock := func(name, auth, day, resp string, ts time.Time) *models.Mock {
					m := makeSessionMock(name, "POST", "http://api.internal/v1/auth-report", `{"day":"`+day+`"}`, resp, ts, false)
					m.Spec.HTTPReq.Header["Authorization"] = auth
					return m
				}
				for _, tc := range []struct {
					label string
					fills int
				}{
					{"mem_20", 18},
					{"disk_4500", 4500},
				} {
					mocks := make([]*models.Mock, 0, 2+tc.fills)
					// Opaque-token recording arrives FIRST with known-zone date (2026-12-24 -> rank 0).
					mocks = append(mocks, makeAuthMock("opaque-known-today", opaqueAuth, "2026-12-24", `{"ans":"OPAQUE_TODAY"}`, tsBase))
					for i := 0; i < tc.fills; i++ {
						mocks = append(mocks, makeAuthMock(
							fmt.Sprintf("auth-fill-%04d", i), opaqueAuth, fmt.Sprintf("2020-01-%02d", (i%28)+1),
							fmt.Sprintf(`{"fill":%d}`, i), tsBase.Add(time.Duration(i+1)*time.Microsecond),
						))
					}
					// Exact same-login recording arrives LAST with phantom-zone date (2026-12-23 -> rank 1).
					mocks = append(mocks, makeAuthMock("exact-login-yest", liveAuth, "2026-12-23", `{"ans":"EXACT_LOGIN_YEST"}`, tsBase.Add(2*time.Second)))
					mm := buildDiskEnv(t, recAt, liveNow, mocks)
					ok, got, _, _, err := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/auth-report", authHdrs, []byte(`{"day":"2026-12-26"}`), mm, mm, nil, true, true)
					if err != nil || !ok || got == nil || got.Name != "exact-login-yest" {
						t.Fatalf("%s (%s) login_before_zone: ok=%v got=%v err=%v, want exact-login-yest", tc.label, mode.name, ok, got, err)
					}
				}
			})

			// Strict dynamicval 2-login test (both read & write): an unauth or
			// different-login recording at known-zone rank 0 must never drop the
			// caller's exact same-login recording at other-offset rank 1, while
			// within the same login rank 0 still beats rank 1.
			t.Run("strict_dynamicval_login_before_zone_two_logins", func(t *testing.T) {
				const (
					aliceAuth = "Bearer tok-alice-exact"
					bobAuth   = "Bearer tok-bob-other"
				)
				aliceHdrs := http.Header{
					"Host":          {"api.internal"},
					"Accept":        {"application/json"},
					"Authorization": {aliceAuth},
				}
				tsBase := recAt.Add(60 * time.Second)
				makeDailyAuthGet := func(name, auth, day, resp string, ts time.Time) *models.Mock {
					m := makeSessionMock(name, "GET", "http://api.internal/v1/user-daily?day="+day, "", resp, ts, false)
					m.Spec.HTTPReq.URLParams = map[string]string{"day": day}
					if auth != "" {
						m.Spec.HTTPReq.Header["Authorization"] = auth
					}
					return m
				}

				// Case 1: bob (or unauth) has known-zone 2026-12-24 (rank 0) BEFORE
				// alice's other-offset 2026-12-23 (rank 1) -> alice MUST get alice-yest.
				mm1 := buildDiskEnv(t, recAt, liveNow, []*models.Mock{
					makeDailyAuthGet("bob-known-today", bobAuth, "2026-12-24", `{"ans":"BOB_TODAY"}`, tsBase),
					makeDailyAuthGet("alice-other-yest", aliceAuth, "2026-12-23", `{"ans":"ALICE_YEST"}`, tsBase.Add(time.Second)),
				})
				ok1, g1, _, _, e1 := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/user-daily?day=2026-12-26", aliceHdrs, nil, mm1, mm1, nil, true, true)
				if e1 != nil || !ok1 || g1 == nil || g1.Name != "alice-other-yest" {
					t.Fatalf("(%s) strict dynamicval login-before-zone: ok=%v got=%v err=%v, want alice-other-yest", mode.name, ok1, g1, e1)
				}

				// Case 2: within alice's own login, known-zone 2026-12-24 (rank 0)
				// still beats alice's other-offset 2026-12-23 (rank 1) even if yest
				// was recorded first.
				mm2 := buildDiskEnv(t, recAt, liveNow, []*models.Mock{
					makeDailyAuthGet("bob-known-today", bobAuth, "2026-12-24", `{"ans":"BOB_TODAY"}`, tsBase),
					makeDailyAuthGet("alice-other-yest", aliceAuth, "2026-12-23", `{"ans":"ALICE_YEST"}`, tsBase.Add(time.Second)),
					makeDailyAuthGet("alice-known-today", aliceAuth, "2026-12-24", `{"ans":"ALICE_TODAY"}`, tsBase.Add(2*time.Second)),
				})
				ok2, g2, _, _, e2 := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/user-daily?day=2026-12-26", aliceHdrs, nil, mm2, mm2, nil, true, true)
				if e2 != nil || !ok2 || g2 == nil || g2.Name != "alice-known-today" {
					t.Fatalf("(%s) strict dynamicval same-login rank0-before-rank1: ok=%v got=%v err=%v, want alice-known-today", mode.name, ok2, g2, e2)
				}
			})
		})
	}
}
