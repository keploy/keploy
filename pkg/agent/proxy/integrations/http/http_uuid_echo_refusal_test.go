package http_test

import (
	"context"
	"fmt"
	"net/http"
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
	return fmt.Sprintf("11111111-2222-4333-8444-%012x", seed)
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
				})
			}
		})
	}
}
