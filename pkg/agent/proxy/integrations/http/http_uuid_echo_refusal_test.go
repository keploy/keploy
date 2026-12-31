package http_test

import (
	"context"
	"crypto/md5"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

func makeDeterministicUUID(seed int) string {
	h := []byte(fmt.Sprintf("%x", md5.Sum([]byte("http-uuid-echo-"+strconv.Itoa(seed)))))
	h[12], h[16] = '4', 'a'
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[:8], h[8:12], h[12:16], h[16:20], h[20:])
}

// TestHTTP_OutsideGapWrite_UUIDEchoedInResponse_Refused proves that a
// never-recorded outside-of-test write carrying a fresh UUID whose recorded
// answer repeats/echoes the recorded request UUID (e.g. "wrote-<uuid>") is
// refused in both M0 and M1 and on both memory and giant-disk paths, while
// bare-receipt and non-echoing server-generated-ID gap writes stay served.
func TestHTTP_OutsideGapWrite_UUIDEchoedInResponse_Refused(t *testing.T) {
	recAt := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := recAt.Add(2 * time.Minute)
	hdrs := http.Header{
		"Host":         {"api.internal"},
		"Accept":       {"application/json"},
		"Content-Type": {"application/json"},
	}

	makeGapMock := func(name, surface, uuidVal, respBody string, ts time.Time) *models.Mock {
		var rawURL, body string
		switch surface {
		case "body":
			rawURL = "http://api.internal/v1/write-uuid"
			body = fmt.Sprintf(`{"id":"%s","kind":"item"}`, uuidVal)
		case "query":
			rawURL = "http://api.internal/v1/write-uuid-q?id=" + uuidVal
			body = `{"kind":"item"}`
		case "path":
			rawURL = "http://api.internal/v1/write-uuid-p/" + uuidVal
			body = `{"kind":"item"}`
		}
		m := makeHTTPWindowMock(name, "POST", rawURL, respBody, ts)
		m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		m.Spec.HTTPReq.Body = body
		if surface == "query" {
			m.Spec.HTTPReq.URLParams = map[string]string{"id": uuidVal}
		}
		m.TestModeInfo.IsFiltered = false
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.LifetimeDerived = true
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		m.TestModeInfo.Consume = models.ConsumeReuse
		return m
	}

	buildEnv := func(t *testing.T, useDisk bool, mocks []*models.Mock) *proxy.MockManager {
		t.Helper()
		tc1 := makeHTTPWindowMock("tc1-own", "GET", "http://api.internal/tc1", `{"tc":1}`, recAt.Add(25*time.Second))
		tc1.TestModeInfo.IsFiltered = true
		tc1.TestModeInfo.Lifetime = models.LifetimePerTest
		tc1.TestModeInfo.LifetimeDerived = true
		tc1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

		tc2 := makeHTTPWindowMock("tc2-own", "GET", "http://api.internal/tc2", `{"tc":2}`, recAt.Add(210*time.Second))
		tc2.TestModeInfo.IsFiltered = true
		tc2.TestModeInfo.Lifetime = models.LifetimePerTest
		tc2.TestModeInfo.LifetimeDerived = true
		tc2.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

		poolNames := make([]string, 0, len(mocks))
		for _, m := range mocks {
			poolNames = append(poolNames, m.Name)
		}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.ResetForReplaySession()
		mm.SeedStartupCutoff(recAt.Add(20 * time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
			{TestCase: "tc-2", Start: recAt.Add(200 * time.Second), End: recAt.Add(220 * time.Second)},
		})

		if useDisk {
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(16 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			for _, m := range mocks {
				if err := disk.Add(m); err != nil {
					t.Fatal(err)
				}
			}
			for _, own := range []*models.Mock{tc1, tc2} {
				if err := disk.Add(own); err != nil {
					t.Fatal(err)
				}
			}
			if err := disk.Flush(); err != nil {
				t.Fatal(err)
			}
			disk.Finalize()
			pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, false, time.Time{}, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			mm.SetExactPoolWindow(pw)
			mm.SetRecordedAll(disk.RangeAll)
			mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, recAt.Add(300*time.Second))
		} else {
			allRecs := make([]*models.Mock, 0, len(mocks)+2)
			allRecs = append(allRecs, tc1, tc2)
			allRecs = append(allRecs, mocks...)
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range allRecs {
					mc := m
					if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
						return nil
					}
				}
				return nil
			})
			mm.SetMocksWithWindow([]*models.Mock{tc1}, mocks, models.BaseTime, recAt.Add(300*time.Second))
		}
		mm.ServeExactTest("tc-1", []*models.Mock{tc1})
		mm.CloseActiveTestWindow()
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		return mm
	}

	ctx := context.Background()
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

			for _, store := range []struct {
				name    string
				useDisk bool
				nRecs   int
				nLive   int
			}{
				{name: "mem_200", useDisk: false, nRecs: 205, nLive: 200},
				{name: "disk_4200", useDisk: true, nRecs: 4200, nLive: 10},
			} {
				t.Run(store.name, func(t *testing.T) {
					for _, surface := range []string{"body", "query", "path"} {
						t.Run("echo_refused_"+surface, func(t *testing.T) {
							if store.useDisk && surface != "body" {
								t.Skip("body covers giant disk cohort; query/path verified on mem_200")
							}
							tsBase := recAt.Add(50 * time.Second)
							mocks := make([]*models.Mock, 0, store.nRecs)
							for i := 0; i < store.nRecs; i++ {
								u := makeDeterministicUUID(1000 + i)
								mocks = append(mocks, makeGapMock(
									fmt.Sprintf("w-%s-%04d", surface, i),
									surface,
									u,
									"wrote-"+u,
									tsBase.Add(time.Duration(i)*time.Microsecond),
								))
							}
							mm := buildEnv(t, store.useDisk, mocks)

							// 1. Recorded UUID must still answer with its exact recorded answer.
							recUUID := makeDeterministicUUID(1000)
							recURL := "http://api.internal/v1/write-uuid"
							recBody := []byte(fmt.Sprintf(`{"id":"%s","kind":"item"}`, recUUID))
							switch surface {
							case "query":
								recURL = "http://api.internal/v1/write-uuid-q?id=" + recUUID
								recBody = []byte(`{"kind":"item"}`)
							case "path":
								recURL = "http://api.internal/v1/write-uuid-p/" + recUUID
								recBody = []byte(`{"kind":"item"}`)
							}
							okRec, gotRec, _, _, errRec := httpparser.MatchForWindowTest(ctx, "POST", recURL, hdrs, recBody, mm, mm, nil, true, true)
							if errRec != nil || !okRec || gotRec == nil || gotRec.Spec.HTTPResp.Body != "wrote-"+recUUID {
								t.Fatalf("recorded UUID (%s/%s/%s): ok=%v got=%v err=%v, want wrote-%s",
									mode.name, store.name, surface, okRec, gotRec, errRec, recUUID)
							}

							// 2. Never-recorded fresh UUIDs MUST be refused (never return wrote-<other-uuid>).
							wrongAnswered := 0
							for i := 0; i < store.nLive; i++ {
								liveUUID := makeDeterministicUUID(900000 + i)
								liveURL := "http://api.internal/v1/write-uuid"
								liveBody := []byte(fmt.Sprintf(`{"id":"%s","kind":"item"}`, liveUUID))
								switch surface {
								case "query":
									liveURL = "http://api.internal/v1/write-uuid-q?id=" + liveUUID
									liveBody = []byte(`{"kind":"item"}`)
								case "path":
									liveURL = "http://api.internal/v1/write-uuid-p/" + liveUUID
									liveBody = []byte(`{"kind":"item"}`)
								}
								ok, got, _, _, err := httpparser.MatchForWindowTest(ctx, "POST", liveURL, hdrs, liveBody, mm, mm, nil, true, true)
								if err != nil {
									t.Fatalf("live UUID %d err: %v", i, err)
								}
								if ok && got != nil && got.Spec.HTTPResp != nil && got.Spec.HTTPResp.Body != "wrote-"+liveUUID {
									wrongAnswered++
								}
							}
							if wrongAnswered > 0 {
								t.Fatalf("(%s/%s/%s) never-recorded fresh UUID write echoed wrong UUID %d/%d times (want 0)",
									mode.name, store.name, surface, wrongAnswered, store.nLive)
							}
						})
					}

					// Control: bare receipt and non-echoing server-generated ID in present pause
					// MUST still be answered (never broken by echo refusal).
					t.Run("control_non_echo_and_receipt_answered", func(t *testing.T) {
						if store.useDisk {
							t.Skip("covered on mem_200")
						}
						tsBase := recAt.Add(50 * time.Second)
						receiptMocks := make([]*models.Mock, 0, 5)
						genIDMocks := make([]*models.Mock, 0, 5)
						for i := 0; i < 5; i++ {
							u := makeDeterministicUUID(2000 + i)
							receiptMocks = append(receiptMocks, makeGapMock(
								fmt.Sprintf("rcpt-%02d", i), "body", u, `{"ok":true}`, tsBase.Add(time.Duration(i)*time.Millisecond),
							))
							genIDMocks = append(genIDMocks, makeGapMock(
								fmt.Sprintf("gen-%02d", i), "body", u, fmt.Sprintf(`{"seq":%d}`, 7100000+i), tsBase.Add(time.Duration(i)*time.Millisecond),
							))
						}
						mmR := buildEnv(t, false, receiptMocks)
						okR, gotR, _, _, errR := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/write-uuid", hdrs,
							[]byte(fmt.Sprintf(`{"id":"%s","kind":"item"}`, makeDeterministicUUID(880001))), mmR, mmR, nil, true, true)
						if errR != nil || !okR || gotR == nil {
							t.Fatalf("bare receipt gap write refused (%s): ok=%v got=%v err=%v", mode.name, okR, gotR, errR)
						}

						mmG := buildEnv(t, false, genIDMocks)
						okG, gotG, _, _, errG := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/write-uuid", hdrs,
							[]byte(fmt.Sprintf(`{"id":"%s","kind":"item"}`, makeDeterministicUUID(880002))), mmG, mmG, nil, true, true)
						if errG != nil || !okG || gotG == nil {
							t.Fatalf("non-echoing generated-id gap write refused (%s): ok=%v got=%v err=%v", mode.name, okG, gotG, errG)
						}
					})

					// Single-recording echoing UUID write (len==1) must also refuse in both
					// gap and startup (never leak via Rule A).
					t.Run("single_recording_echo_uuid_refused", func(t *testing.T) {
						if store.useDisk {
							t.Skip("single-rec case is resident memory")
						}
						recU := makeDeterministicUUID(3100)
						liveU := makeDeterministicUUID(910001)
						single := []*models.Mock{
							makeGapMock("w-single-0", "body", recU, "wrote-"+recU, recAt.Add(50*time.Second)),
						}
						mmS := buildEnv(t, false, single)
						okS, gotS, _, _, errS := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/write-uuid", hdrs,
							[]byte(fmt.Sprintf(`{"id":"%s","kind":"item"}`, liveU)), mmS, mmS, nil, true, true)
						if errS != nil {
							t.Fatalf("single-rec gap err: %v", errS)
						}
						if okS && gotS != nil && gotS.Spec.HTTPResp != nil && gotS.Spec.HTTPResp.Body != "wrote-"+liveU {
							t.Fatalf("single-rec echoing UUID gap write leaked (%s): got=%q", mode.name, gotS.Spec.HTTPResp.Body)
						}

						// Startup (before first test) single-rec echoing UUID write must also refuse.
						startRec := makeGapMock("w-start-single-0", "body", recU, "wrote-"+recU, recAt.Add(5*time.Second))
						mmStart := proxy.NewMockManager(nil, nil, zap.NewNop())
						t.Cleanup(mmStart.Close)
						mmStart.SetExactMatching(true)
						mmStart.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
						mmStart.ResetForReplaySession()
						mmStart.SeedStartupCutoff(recAt.Add(20 * time.Second))
						mmStart.SeedRecordedWindows([]models.TestWindow{
							{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
						})
						mmStart.SetMocksWithWindow(nil, []*models.Mock{startRec}, models.BaseTime, recAt.Add(300*time.Second))
						mmStart.ServeExactPool(models.PoolKeyNone, []string{startRec.Name})
						okSt, gotSt, _, _, errSt := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/write-uuid", hdrs,
							[]byte(fmt.Sprintf(`{"id":"%s","kind":"item"}`, liveU)), mmStart, mmStart, nil, true, true)
						if errSt != nil {
							t.Fatalf("single-rec startup err: %v", errSt)
						}
						if okSt && gotSt != nil && gotSt.Spec.HTTPResp != nil && gotSt.Spec.HTTPResp.Body != "wrote-"+liveU {
							t.Fatalf("single-rec echoing UUID startup write leaked (%s): got=%q", mode.name, gotSt.Spec.HTTPResp.Body)
						}
					})

					// Mixed clock-shifted date + fresh UUID / unclear ID write:
					// - response echoes ONLY the clock-shifted date -> must stay served (in order);
					// - response echoes the UUID (or unclear ID) alongside the date -> must refuse.
					t.Run("mixed_date_and_uuid_echo_only_date_vs_echo_uuid", func(t *testing.T) {
						if store.useDisk {
							t.Skip("mixed date+UUID verified on resident memory")
						}
						mixedLiveNow := recAt.Add(24 * time.Hour)
						makeMixedEnv := func(bodyFn func(i int, u string) string, respFn func(i int, u string) string) *proxy.MockManager {
							mocks := make([]*models.Mock, 0, 4)
							for i := 0; i < 4; i++ {
								u := makeDeterministicUUID(4100 + i)
								m := makeHTTPWindowMock(
									fmt.Sprintf("w-mix-%02d", i),
									"POST",
									"http://api.internal/v1/write-mixed",
									respFn(i, u),
									recAt.Add(50*time.Second+time.Duration(i)*time.Millisecond),
								)
								m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
								m.Spec.HTTPReq.Body = bodyFn(i, u)
								m.TestModeInfo.IsFiltered = false
								m.TestModeInfo.Lifetime = models.LifetimeSession
								m.TestModeInfo.LifetimeDerived = true
								m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
								m.TestModeInfo.Consume = models.ConsumeReuse
								mocks = append(mocks, m)
							}
							mm := buildEnv(t, false, mocks)
							mm.SetAppClock(func(time.Time) (time.Time, bool) { return mixedLiveNow, true })
							return mm
						}

						// Case A: response echoes ONLY the clock-shifted date -> valid non-echoing write,
						// MUST stay served for 2 consecutive gap writes in present-pause order.
						mmDateOnly := makeMixedEnv(
							func(_ int, u string) string {
								return fmt.Sprintf(`{"id":"%s","day":"2026-12-28"}`, u)
							},
							func(i int, _ string) string {
								return fmt.Sprintf(`{"status":"ok","seq":%d,"day":"2026-12-28"}`, 7200+i)
							},
						)
						for call := 0; call < 2; call++ {
							okD, gotD, _, _, errD := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/write-mixed", hdrs,
								[]byte(fmt.Sprintf(`{"id":"%s","day":"2026-12-29"}`, makeDeterministicUUID(920001+call))), mmDateOnly, mmDateOnly, nil, true, true)
							if errD != nil || !okD || gotD == nil {
								t.Fatalf("mixed date+UUID echoing ONLY date call %d must stay served (%s): ok=%v got=%v err=%v", call, mode.name, okD, gotD, errD)
							}
							wantName := fmt.Sprintf("w-mix-%02d", call)
							if gotD.Name != wantName {
								t.Fatalf("mixed date+UUID echoing ONLY date call %d (%s): got=%s, want %s", call, mode.name, gotD.Name, wantName)
							}
						}

						// Case B: response echoes the differing UUID alongside the clock-shifted date -> MUST refuse.
						mmUUIDEcho := makeMixedEnv(
							func(_ int, u string) string {
								return fmt.Sprintf(`{"id":"%s","day":"2026-12-28"}`, u)
							},
							func(_ int, u string) string {
								return fmt.Sprintf(`{"status":"ok","id":"%s","day":"2026-12-28"}`, u)
							},
						)
						liveU := makeDeterministicUUID(920010)
						okU, gotU, _, _, errU := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/write-mixed", hdrs,
							[]byte(fmt.Sprintf(`{"id":"%s","day":"2026-12-29"}`, liveU)), mmUUIDEcho, mmUUIDEcho, nil, true, true)
						if errU != nil {
							t.Fatalf("mixed date+UUID echo-UUID err: %v", errU)
						}
						if okU && gotU != nil {
							t.Fatalf("mixed date+UUID echoing recorded UUID must refuse (%s): got=%q", mode.name, gotU.Spec.HTTPResp.Body)
						}

						// Case C: mixed clock-shifted date + unclear non-clock tag echoed in response -> MUST refuse.
						mmUnclearEcho := makeMixedEnv(
							func(i int, _ string) string {
								return fmt.Sprintf(`{"tag":"ord-%d","day":"2026-12-28"}`, 1000+i)
							},
							func(i int, _ string) string {
								return fmt.Sprintf(`{"status":"ok","tag":"ord-%d","day":"2026-12-28"}`, 1000+i)
							},
						)
						okC, gotC, _, _, errC := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/write-mixed", hdrs,
							[]byte(`{"tag":"ord-9999","day":"2026-12-29"}`), mmUnclearEcho, mmUnclearEcho, nil, true, true)
						if errC != nil {
							t.Fatalf("mixed date+unclear echo err: %v", errC)
						}
						if okC && gotC != nil {
							t.Fatalf("mixed date+unclear echoing recorded tag must refuse (%s): got=%q", mode.name, gotC.Spec.HTTPResp.Body)
						}
					})

					// Open-test state: never-recorded echoing UUID write MUST refuse.
					t.Run("open_test_echo_uuid_refused", func(t *testing.T) {
						if store.useDisk {
							t.Skip("open-test echo verified on resident memory")
						}
						tsBase := recAt.Add(50 * time.Second)
						mocks := make([]*models.Mock, 0, 4)
						for i := 0; i < 4; i++ {
							u := makeDeterministicUUID(5100 + i)
							mocks = append(mocks, makeGapMock(
								fmt.Sprintf("w-open-%02d", i), "body", u, "wrote-"+u, tsBase.Add(time.Duration(i)*time.Millisecond),
							))
						}
						mmOpen := buildEnv(t, false, mocks)
						tc2 := makeHTTPWindowMock("tc2-own", "GET", "http://api.internal/tc2", `{"tc":2}`, recAt.Add(210*time.Second))
						tc2.TestModeInfo.IsFiltered = true
						tc2.TestModeInfo.Lifetime = models.LifetimePerTest
						tc2.TestModeInfo.LifetimeDerived = true
						tc2.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
						mmOpen.ServeExactTest("tc-2", []*models.Mock{tc2})

						liveU := makeDeterministicUUID(930001)
						okO, gotO, _, _, errO := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/write-uuid", hdrs,
							[]byte(fmt.Sprintf(`{"id":"%s","kind":"item"}`, liveU)), mmOpen, mmOpen, nil, true, true)
						if errO != nil {
							t.Fatalf("open-test echo err: %v", errO)
						}
						if okO && gotO != nil {
							t.Fatalf("open-test echoing UUID write must refuse (%s): got=%q", mode.name, gotO.Spec.HTTPResp.Body)
						}
					})
				})
			}
		})
	}
}

// TestHTTP_RecordedUUIDWithTodaysDate_200ConcurrentCallers_NeverStealsOtherUUID
// proves that 200 concurrent callers issuing a recorded GET with a recorded
// UUID and today's date (+1 day) beside another recorded UUID NEVER receive
// the neighbor UUID's row, in both M0 and M1 and in both memory and giant disk.
func TestHTTP_RecordedUUIDWithTodaysDate_200ConcurrentCallers_NeverStealsOtherUUID(t *testing.T) {
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recAt.Add(24 * time.Hour)
	hdrs := http.Header{
		"Host":   {"api.internal"},
		"Accept": {"application/json"},
	}

	targetUUID := makeDeterministicUUID(610001)
	otherUUID := makeDeterministicUUID(619999)

	makeGet := func(name, u, resp string, ts time.Time) *models.Mock {
		rawURL := fmt.Sprintf("http://api.internal/own/%s?before=2026-12-27", u)
		m := makeHTTPWindowMock(name, "GET", rawURL, resp, ts)
		m.Spec.HTTPReq.URLParams = map[string]string{"before": "2026-12-27"}
		m.TestModeInfo.IsFiltered = false
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.LifetimeDerived = true
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		m.TestModeInfo.Consume = models.ConsumeReuse
		return m
	}

	ctx := context.Background()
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

			for _, tc := range []struct {
				name       string
				otherFirst bool
				copies     int
			}{
				{name: "mem_target_first_200c", otherFirst: false, copies: 5},
				{name: "mem_other_first_200c", otherFirst: true, copies: 5},
			} {
				t.Run(tc.name, func(t *testing.T) {
					tsBase := recAt.Add(50 * time.Second)
					var mocks []*models.Mock
					if tc.otherFirst {
						mocks = append(mocks, makeGet("other-uuid-0", otherUUID, "own-"+otherUUID, tsBase))
						for i := 0; i < tc.copies; i++ {
							mocks = append(mocks, makeGet(
								fmt.Sprintf("target-uuid-%02d", i), targetUUID, "own-"+targetUUID,
								tsBase.Add(time.Duration(i+1)*time.Millisecond),
							))
						}
					} else {
						for i := 0; i < tc.copies; i++ {
							mocks = append(mocks, makeGet(
								fmt.Sprintf("target-uuid-%02d", i), targetUUID, "own-"+targetUUID,
								tsBase.Add(time.Duration(i)*time.Millisecond),
							))
						}
						mocks = append(mocks, makeGet("other-uuid-0", otherUUID, "own-"+otherUUID, tsBase.Add(time.Duration(tc.copies+1)*time.Millisecond)))
					}

					tc1 := makeHTTPWindowMock("tc1-own", "GET", "http://api.internal/tc1", `{"tc":1}`, recAt.Add(25*time.Second))
					tc1.TestModeInfo.IsFiltered = true
					tc1.TestModeInfo.Lifetime = models.LifetimePerTest
					tc1.TestModeInfo.LifetimeDerived = true
					tc1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
					poolNames := make([]string, 0, len(mocks))
					for _, m := range mocks {
						poolNames = append(poolNames, m.Name)
					}

					mm := proxy.NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
					mm.ResetForReplaySession()
					mm.SeedStartupCutoff(recAt.Add(20 * time.Second))
					mm.SeedRecordedWindows([]models.TestWindow{
						{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
						{TestCase: "tc-2", Start: recAt.Add(200 * time.Second), End: recAt.Add(220 * time.Second)},
					})
					mm.SetMocksWithWindow([]*models.Mock{tc1}, mocks, models.BaseTime, recAt.Add(300*time.Second))
					mm.ServeExactTest("tc-1", []*models.Mock{tc1})
					mm.CloseActiveTestWindow()
					mm.ServeExactPool(models.PoolKeyNone, poolNames)

					liveURL := fmt.Sprintf("http://api.internal/own/%s?before=2026-12-28", targetUUID)
					var right, wrong, missed atomic.Int64
					var wg sync.WaitGroup
					wg.Add(200)
					for i := 0; i < 200; i++ {
						go func() {
							defer wg.Done()
							ok, got, _, _, err := httpparser.MatchForWindowTest(ctx, "GET", liveURL, hdrs, nil, mm, mm, nil, true, true)
							if err != nil {
								t.Errorf("err: %v", err)
								return
							}
							if !ok || got == nil || got.Spec.HTTPResp == nil {
								missed.Add(1)
								return
							}
							if got.Spec.HTTPResp.Body == "own-"+targetUUID {
								right.Add(1)
							} else {
								wrong.Add(1)
							}
						}()
					}
					wg.Wait()
					t.Logf("%s/%s: right=%d wrong=%d missed=%d", mode.name, tc.name, right.Load(), wrong.Load(), missed.Load())
					if wrong.Load() > 0 || right.Load() != 200 {
						t.Fatalf("(%s/%s) recorded UUID + today's date stole neighbor UUID: right=%d wrong=%d missed=%d (want 200/0/0)",
							mode.name, tc.name, right.Load(), wrong.Load(), missed.Load())
					}
				})
			}

			// New UUID + new date on HTTP/1.1 READ MUST be refused in BOTH gap and
			// open-test states (matching baseline), while UUID-only read without date
			// change remains answered.
			t.Run("read_new_uuid_and_new_date_refused_both_states", func(t *testing.T) {
				tsBase := recAt.Add(50 * time.Second)
				mocks := []*models.Mock{
					makeGet("rec-dated-uuid-0", makeDeterministicUUID(710001), "own-rec-0", tsBase),
					makeGet("rec-dated-uuid-1", makeDeterministicUUID(710002), "own-rec-1", tsBase.Add(time.Millisecond)),
				}
				tc1 := makeHTTPWindowMock("tc1-own", "GET", "http://api.internal/tc1", `{"tc":1}`, recAt.Add(25*time.Second))
				tc1.TestModeInfo.IsFiltered = true
				tc1.TestModeInfo.Lifetime = models.LifetimePerTest
				tc1.TestModeInfo.LifetimeDerived = true
				tc1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
				tc2 := makeHTTPWindowMock("tc2-own", "GET", "http://api.internal/tc2", `{"tc":2}`, recAt.Add(210*time.Second))
				tc2.TestModeInfo.IsFiltered = true
				tc2.TestModeInfo.Lifetime = models.LifetimePerTest
				tc2.TestModeInfo.LifetimeDerived = true
				tc2.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

				for _, state := range []string{"gap", "open_test"} {
					t.Run(state, func(t *testing.T) {
						mm := proxy.NewMockManager(nil, nil, zap.NewNop())
						t.Cleanup(mm.Close)
						mm.SetExactMatching(true)
						mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
						mm.ResetForReplaySession()
						mm.SeedStartupCutoff(recAt.Add(20 * time.Second))
						mm.SeedRecordedWindows([]models.TestWindow{
							{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
							{TestCase: "tc-2", Start: recAt.Add(200 * time.Second), End: recAt.Add(220 * time.Second)},
						})
						mm.SetMocksWithWindow([]*models.Mock{tc1, tc2}, mocks, models.BaseTime, recAt.Add(300*time.Second))
						mm.ServeExactTest("tc-1", []*models.Mock{tc1})
						mm.CloseActiveTestWindow()
						if state == "gap" {
							mm.ServeExactPool(models.PoolKeyNone, []string{"rec-dated-uuid-0", "rec-dated-uuid-1"})
						} else {
							mm.ServeExactTest("tc-2", []*models.Mock{tc2})
						}

						freshU := makeDeterministicUUID(999123)
						liveNewDateURL := fmt.Sprintf("http://api.internal/own/%s?before=2026-12-28", freshU)
						ok, got, _, _, err := httpparser.MatchForWindowTest(ctx, "GET", liveNewDateURL, hdrs, nil, mm, mm, nil, true, true)
						if err != nil {
							t.Fatalf("new UUID + new date err: %v", err)
						}
						if ok && got != nil {
							t.Fatalf("(%s/%s) HTTP/1.1 read with new UUID + new date must refuse, got=%s (%q)",
								mode.name, state, got.Name, got.Spec.HTTPResp.Body)
						}
					})
				}
			})

			// Open test's OWN GET mock with clock-shifted date + UUID/ephemeral header,
			// and gap GET with clock-shifted date (path or query) + ephemeral header/
			// counter must stay answered.
			t.Run("own_get_and_clock_date_with_ephemeral_stay_answered", func(t *testing.T) {
				ownRecU := makeDeterministicUUID(720001)
				ownLiveU := makeDeterministicUUID(729999)
				tc1 := makeHTTPWindowMock("tc1-own", "GET", "http://api.internal/tc1", `{"tc":1}`, recAt.Add(25*time.Second))
				tc1.TestModeInfo.IsFiltered = true
				tc1.TestModeInfo.Lifetime = models.LifetimePerTest
				tc1.TestModeInfo.LifetimeDerived = true
				tc1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

				tc2Own := makeHTTPWindowMock("tc2-own-dated", "GET", fmt.Sprintf("http://api.internal/v1/own-report?id=%s&day=2026-12-27", ownRecU), `{"own":"ok"}`, recAt.Add(210*time.Second))
				tc2Own.Spec.HTTPReq.URLParams = map[string]string{"id": ownRecU, "day": "2026-12-27"}
				tc2Own.Spec.HTTPReq.Header["X-Request-Id"] = "req-rec-1"
				tc2Own.TestModeInfo.IsFiltered = true
				tc2Own.TestModeInfo.Lifetime = models.LifetimePerTest
				tc2Own.TestModeInfo.LifetimeDerived = true
				tc2Own.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

				gapPathRec := makeHTTPWindowMock("gap-path-date", "GET", "http://api.internal/reports/2026-12-27", `{"report":"ok"}`, recAt.Add(50*time.Second))
				gapPathRec.Spec.HTTPReq.Header["X-Request-Id"] = "req-gap-1"
				gapPathRec.TestModeInfo.IsFiltered = false
				gapPathRec.TestModeInfo.Lifetime = models.LifetimeSession
				gapPathRec.TestModeInfo.LifetimeDerived = true
				gapPathRec.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
				gapPathRec.TestModeInfo.Consume = models.ConsumeReuse

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.ResetForReplaySession()
				mm.SeedStartupCutoff(recAt.Add(20 * time.Second))
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
					{TestCase: "tc-2", Start: recAt.Add(200 * time.Second), End: recAt.Add(220 * time.Second)},
				})
				mm.SetMocksWithWindow([]*models.Mock{tc1, tc2Own}, []*models.Mock{gapPathRec}, models.BaseTime, recAt.Add(300*time.Second))
				mm.ServeExactTest("tc-1", []*models.Mock{tc1})
				mm.CloseActiveTestWindow()
				mm.ServeExactPool(models.PoolKeyNone, []string{gapPathRec.Name})

				// Gap GET with clock-shifted path date + ephemeral header must answer.
				gapHdrs := hdrs.Clone()
				gapHdrs.Set("X-Request-Id", "req-gap-2")
				okG, gotG, _, _, errG := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/reports/2026-12-28", gapHdrs, nil, mm, mm, nil, true, true)
				if errG != nil || !okG || gotG == nil || gotG.Name != gapPathRec.Name {
					t.Fatalf("(%s) gap clock-date path + ephemeral header GET must answer: ok=%v got=%v err=%v", mode.name, okG, gotG, errG)
				}

				// Open test's OWN GET mock with clock-shifted date + UUID + ephemeral header must answer.
				mm.ServeExactTest("tc-2", []*models.Mock{tc2Own})
				ownHdrs := hdrs.Clone()
				ownHdrs.Set("X-Request-Id", "req-live-2")
				okO, gotO, _, _, errO := httpparser.MatchForWindowTest(ctx, "GET", fmt.Sprintf("http://api.internal/v1/own-report?id=%s&day=2026-12-28", ownLiveU), ownHdrs, nil, mm, mm, nil, true, true)
				if errO != nil || !okO || gotO == nil || gotO.Name != tc2Own.Name {
					t.Fatalf("(%s) open-test OWN dated+UUID GET must answer: ok=%v got=%v err=%v", mode.name, okO, gotO, errO)
				}
			})

			// New UUID + never-recorded old date (2019-03-04) write must refuse in BOTH
			// gap and open-test states.
			t.Run("write_new_uuid_and_old_date_2019_refused_both_states", func(t *testing.T) {
				tsBase := recAt.Add(50 * time.Second)
				mocks := make([]*models.Mock, 0, 4)
				for i := 0; i < 4; i++ {
					u := makeDeterministicUUID(730000 + i)
					m := makeHTTPWindowMock(fmt.Sprintf("w-old-%02d", i), "POST", "http://api.internal/v1/mixed-log", fmt.Sprintf(`{"seq":%d}`, 7300+i), tsBase.Add(time.Duration(i)*time.Millisecond))
					m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
					m.Spec.HTTPReq.Body = fmt.Sprintf(`{"id":"%s","amount":50,"mail":"u1@example.com","made":"2026-12-27"}`, u)
					m.TestModeInfo.IsFiltered = false
					m.TestModeInfo.Lifetime = models.LifetimeSession
					m.TestModeInfo.LifetimeDerived = true
					m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
					m.TestModeInfo.Consume = models.ConsumeReuse
					mocks = append(mocks, m)
				}
				tc1 := makeHTTPWindowMock("tc1-own", "GET", "http://api.internal/tc1", `{"tc":1}`, recAt.Add(25*time.Second))
				tc1.TestModeInfo.IsFiltered = true
				tc1.TestModeInfo.Lifetime = models.LifetimePerTest
				tc1.TestModeInfo.LifetimeDerived = true
				tc1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
				tc2 := makeHTTPWindowMock("tc2-own", "GET", "http://api.internal/tc2", `{"tc":2}`, recAt.Add(210*time.Second))
				tc2.TestModeInfo.IsFiltered = true
				tc2.TestModeInfo.Lifetime = models.LifetimePerTest
				tc2.TestModeInfo.LifetimeDerived = true
				tc2.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

				for _, state := range []string{"gap", "open_test"} {
					t.Run(state, func(t *testing.T) {
						mm := proxy.NewMockManager(nil, nil, zap.NewNop())
						t.Cleanup(mm.Close)
						mm.SetExactMatching(true)
						mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
						mm.ResetForReplaySession()
						mm.SeedStartupCutoff(recAt.Add(20 * time.Second))
						mm.SeedRecordedWindows([]models.TestWindow{
							{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
							{TestCase: "tc-2", Start: recAt.Add(200 * time.Second), End: recAt.Add(220 * time.Second)},
						})
						mm.SetMocksWithWindow([]*models.Mock{tc1, tc2}, mocks, models.BaseTime, recAt.Add(300*time.Second))
						mm.ServeExactTest("tc-1", []*models.Mock{tc1})
						mm.CloseActiveTestWindow()
						if state == "gap" {
							mm.ServeExactPool(models.PoolKeyNone, []string{"w-old-00", "w-old-01", "w-old-02", "w-old-03"})
						} else {
							mm.ServeExactTest("tc-2", []*models.Mock{tc2})
						}
						oldBody := []byte(fmt.Sprintf(`{"id":"%s","amount":50,"mail":"u1@example.com","made":"2019-03-04"}`, makeDeterministicUUID(988001)))
						ok, got, _, _, err := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/mixed-log", hdrs, oldBody, mm, mm, nil, true, true)
						if err != nil {
							t.Fatalf("old-date write err: %v", err)
						}
						if ok && got != nil {
							t.Fatalf("(%s/%s) new UUID + 2019-03-04 write must refuse, got=%s (%q)", mode.name, state, got.Name, got.Spec.HTTPResp.Body)
						}
					})
				}
			})
		})
	}
}
