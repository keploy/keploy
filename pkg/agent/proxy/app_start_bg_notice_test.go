package proxy

import (
	"context"
	"fmt"
	"net/url"
	"runtime"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func bgPollWorkerMongoMock(name string, ts time.Time, db, extraQuery string, epoch int64) *models.Mock {
	qExtra := ""
	if extraQuery != "" {
		qExtra = extraQuery + ","
	}
	section := fmt.Sprintf(
		`{ SectionSingle msg: {"findAndModify":"ptw_endpoints","new":true,"query":{%s"dirtyAt":{"$gt":{"$numberLong":"0"},"$lte":{"$numberLong":"%d"}},"$or":[{"claimedAt":{"$exists":false}},{"claimedAt":{"$lte":{"$numberLong":"%d"}}}]},"sort":{"dirtyAt":{"$numberInt":"1"}},"update":{"$set":{"claimedAt":{"$numberLong":"%d"}}},"lsid":{"id":{"$binary":{"base64":"6T0VpPwxTBWG4Qh9Cd8V4Q==","subType":"04"}}},"$db":"%s"} }`,
		qExtra, epoch-5, epoch-60, epoch, db,
	)
	return &models.Mock{
		Name: name,
		Kind: models.Mongo,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"destAddr": "127.0.0.1:27019",
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			MongoRequests: []models.MongoRequest{
				{
					Message: &models.MongoOpMessage{
						Sections: []string{section},
					},
				},
			},
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimePerTest,
		},
	}
}

func bgPollLiveMatchBody(db, extraQuery string, gtVal, epoch int64) string {
	qExtra := ""
	if extraQuery != "" {
		qExtra = extraQuery + ","
	}
	return fmt.Sprintf(
		`{"cmd":{"$db":"%s","findAndModify":"ptw_endpoints","new":true,"query":{%s"dirtyAt":{"$gt":{"$numberLong":"%d"},"$lte":{"$numberLong":"%d"}},"$or":[{"claimedAt":{"$exists":false}},{"claimedAt":{"$lte":{"$numberLong":"%d"}}}]},"sort":{"dirtyAt":{"$numberInt":"1"}},"update":{"$set":{"claimedAt":{"$numberLong":"%d"}}}}}`,
		db, qExtra, gtVal, epoch-5, epoch-60, epoch,
	)
}

func setupAppStartHiddenProxy(t *testing.T, bgMocks []*models.Mock) (*Proxy, *MockManager) {
	t.Helper()
	t0 := time.Date(2026, 12, 28, 1, 8, 50, 0, time.UTC)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(t0.Add(2 * time.Second))
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "get-quote-eur-1", Start: t0.Add(2 * time.Second), End: t0.Add(3 * time.Second)},
		{TestCase: "get-quote-gbp-1", Start: t0.Add(4 * time.Second), End: t0.Add(5 * time.Second)},
	})
	bgRecs := make([]models.BackgroundRecording, 0, len(bgMocks))
	bgNames := make([]string, 0, len(bgMocks))
	for _, mk := range bgMocks {
		bgRecs = append(bgRecs, models.BackgroundRecording{Mock: mk, Startup: false})
		bgNames = append(bgNames, mk.Name)
	}
	mm.SeedBackgroundRecordings(bgRecs)
	mm.SetExplicitWorkerStartupMocks(bgNames)
	mm.SetMocksWithWindow(bgMocks, nil, models.BaseTime, time.Now())
	mm.ServeExactBackground(models.RecordedWithS12Routing, nil, bgNames)
	mm.ServeExactPool(models.PoolKeyNone, nil)

	p := &Proxy{
		logger:      zap.NewNop(),
		errChannel:  make(chan error, 64),
		mockManager: mm,
	}
	p.missWindowOf(0).setStaged.Store(1)
	return p, mm
}

func TestAppStartHiddenBackgroundNotice_RowsAndModes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		proven string
	}{
		{name: "M0_unset", proven: ""},
		{name: "M1_proven", proven: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, tc.proven)
			t0 := time.Date(2026, 12, 28, 1, 8, 50, 0, time.UTC)
			recTS := t0.Add(3500 * time.Millisecond) // 2026-12-28T01:08:53.5Z (unix 1798420133)
			recEpoch := recTS.Unix()
			liveAt := recTS.Add(62 * time.Second) // 2026-12-28T01:09:55.5Z (unix 1798420195)
			liveEpoch := liveAt.Unix()

			// Recorded ONLY in a later pause (after firstRecordedTest at t0+2s).
			laterWorker := bgPollWorkerMongoMock("mock-worker-p1", recTS, "bgpoll", `"tenant":"acme","account_id":{"$numberLong":"1500000001"}`, recEpoch)
			// Recorded ONLY in a later pause with explicit Mongo user metadata (must fail closed).
			laterAuthedMongo := bgPollWorkerMongoMock("mock-worker-authed-p1", recTS, "authdb", `"tenant":"acme"`, recEpoch)
			laterAuthedMongo.Spec.Metadata["user"] = "alice"
			// Pause-0 background mock (NOT hidden by IsAppStartHidden).
			pause0Worker := bgPollWorkerMongoMock("mock-worker-p0", t0.Add(500*time.Millisecond), "p0db", `"tenant":"acme"`, t0.Add(500*time.Millisecond).Unix())
			// Later-pause HTTP GET background mock with Authorization + X-Org-Id headers.
			laterHTTP := &models.Mock{
				Name: "mock-http-p1",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"destAddr": "api.internal:8080"},
					ReqTimestampMock: recTS,
					ResTimestampMock: recTS.Add(10 * time.Millisecond),
					HTTPReq: &models.HTTPReq{
						Method: models.Method("GET"),
						URL:    fmt.Sprintf("http://api.internal:8080/health?ts=%d&account_id=1500000001", recEpoch),
						Header: map[string]string{
							"Host":          "api.internal:8080",
							"Authorization": "Bearer worker-token-A",
							"X-Org-Id":      "org-alpha",
						},
					},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			}
			// Later-pause HTTP POST background mock with no auth header and JSON body carrying a clock field.
			laterHTTPPost := &models.Mock{
				Name: "mock-http-post-p1",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"destAddr": "api.internal:8080"},
					ReqTimestampMock: recTS,
					ResTimestampMock: recTS.Add(10 * time.Millisecond),
					HTTPReq: &models.HTTPReq{
						Method: models.Method("POST"),
						URL:    "http://api.internal:8080/heartbeat",
						Header: map[string]string{
							"Host":         "api.internal:8080",
							"Content-Type": "application/json",
						},
						Body: fmt.Sprintf(`{"status":"UP","ts":"%s"}`, recTS.Format(time.RFC3339Nano)),
					},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			}

			p, mm := setupAppStartHiddenProxy(t, []*models.Mock{laterWorker, laterAuthedMongo, pause0Worker, laterHTTP, laterHTTPPost})

			// Start rule invariant: IsAppStartHidden stays true for later-pause worker mocks
			// and false for Pause-0 mocks.
			if !mm.IsAppStartHidden(laterWorker) {
				t.Fatalf("expected later-pause worker mock to remain IsAppStartHidden=true")
			}
			if !mm.IsAppStartHidden(laterHTTP) {
				t.Fatalf("expected later-pause HTTP worker mock to remain IsAppStartHidden=true")
			}
			if mm.IsAppStartHidden(pause0Worker) {
				t.Fatalf("expected pause-0 worker mock to have IsAppStartHidden=false")
			}
			visibleMongo := mm.BackgroundRecordings(models.Mongo)
			if len(visibleMongo) != 1 || visibleMongo[0].Mock.Name != "mock-worker-p0" {
				t.Fatalf("BackgroundRecordings(Mongo) at app start = %d items, want only mock-worker-p0", len(visibleMongo))
			}

			send := func(rep *models.MockMismatchReport) models.UnmatchedCall {
				t.Helper()
				if rep.At.IsZero() {
					rep.At = liveAt
				}
				origBody := rep.MatchBody
				p.BeginTestErrorCapture()
				p.sendMockNotFoundErrorFrom(
					context.Background(),
					models.NewMockMismatchError(fmt.Errorf("%w: %s", models.ErrNoMockMatched, rep.ActualSummary), rep),
					0, 0, nil,
				)
				// Original parser report must never be mutated with Background=true and must have MatchBody cleared.
				if origBody != "" && rep.MatchBody != "" {
					t.Fatalf("parser original report MatchBody was not cleared")
				}
				if rep.Background {
					t.Fatalf("parser original report was mutated to Background=true")
				}
				got, err := p.GetMockErrors(context.Background())
				if err != nil || len(got) != 1 {
					t.Fatalf("GetMockErrors = (%+v, %v), want 1 item", got, err)
				}
				return got[0]
			}

			// Row 1: Recorded ONLY in a later pause (same $db/tenant/account_id, moving measured clock)
			// -> BeforeSet=true, Background=true (notice), CountsAgainstTest=false in BOTH modes.
			rowLater := send(&models.MockMismatchReport{
				Protocol:      "MongoDB",
				ActualSummary: "findAndModify on ptw_endpoints",
				Destination:   "127.0.0.1:27019",
				MatchPhase:    models.MatchPhaseSchema,
				MatchBody:     bgPollLiveMatchBody("bgpoll", `"tenant":"acme","account_id":{"$numberLong":"1500000001"}`, 0, liveEpoch),
			})
			if !rowLater.BeforeSet || !rowLater.Background || rowLater.CountsAgainstTest() {
				t.Fatalf("row1 (later-pause Mongo): BeforeSet=%v Background=%v CountsAgainstTest=%v; want true, true, false",
					rowLater.BeforeSet, rowLater.Background, rowLater.CountsAgainstTest())
			}

			// Row 1b (B1 negative): Non-time 10-digit business ID (account_id 1500000001 -> 1500000002)
			// MUST NOT be excused as clock drift -> Background=false, CountsAgainstTest=true.
			rowNonTimeID := send(&models.MockMismatchReport{
				Protocol:      "MongoDB",
				ActualSummary: "findAndModify on ptw_endpoints",
				Destination:   "127.0.0.1:27019",
				MatchPhase:    models.MatchPhaseSchema,
				MatchBody:     bgPollLiveMatchBody("bgpoll", `"tenant":"acme","account_id":{"$numberLong":"1500000002"}`, 0, liveEpoch),
			})
			if !rowNonTimeID.BeforeSet || rowNonTimeID.Background || !rowNonTimeID.CountsAgainstTest() {
				t.Fatalf("row1b (non-time 10-digit account_id): BeforeSet=%v Background=%v CountsAgainstTest=%v; want true, false, true",
					rowNonTimeID.BeforeSet, rowNonTimeID.Background, rowNonTimeID.CountsAgainstTest())
			}

			// Row 2: Recorded NOWHERE -> Background=false, CountsAgainstTest=true.
			rowNowhere := send(&models.MockMismatchReport{
				Protocol:      "MongoDB",
				ActualSummary: "find on unknown_collection",
				Destination:   "127.0.0.1:27019",
				MatchPhase:    models.MatchPhaseSchema,
				MatchBody:     `{"cmd":{"$db":"bgpoll","find":"unknown_collection","filter":{}}}`,
			})
			if !rowNowhere.BeforeSet || rowNowhere.Background || !rowNowhere.CountsAgainstTest() {
				t.Fatalf("row2 (nowhere): BeforeSet=%v Background=%v CountsAgainstTest=%v; want true, false, true",
					rowNowhere.BeforeSet, rowNowhere.Background, rowNowhere.CountsAgainstTest())
			}

			// Row 3a: Recorded ONLY with another login ($db differs) -> Background=false, CountsAgainstTest=true.
			rowOtherDB := send(&models.MockMismatchReport{
				Protocol:      "MongoDB",
				ActualSummary: "findAndModify on ptw_endpoints",
				Destination:   "127.0.0.1:27019",
				MatchPhase:    models.MatchPhaseSchema,
				MatchBody:     bgPollLiveMatchBody("other_login_db", `"tenant":"acme","account_id":{"$numberLong":"1500000001"}`, 0, liveEpoch),
			})
			if !rowOtherDB.BeforeSet || rowOtherDB.Background || !rowOtherDB.CountsAgainstTest() {
				t.Fatalf("row3a (other $db): BeforeSet=%v Background=%v CountsAgainstTest=%v; want true, false, true",
					rowOtherDB.BeforeSet, rowOtherDB.Background, rowOtherDB.CountsAgainstTest())
			}

			// Row 3a2 (B2 Mongo user): Recorded mock carries Metadata["user"]="alice" -> fail closed.
			rowMongoUser := send(&models.MockMismatchReport{
				Protocol:      "MongoDB",
				ActualSummary: "findAndModify on ptw_endpoints",
				Destination:   "127.0.0.1:27019",
				MatchPhase:    models.MatchPhaseSchema,
				MatchBody:     bgPollLiveMatchBody("authdb", `"tenant":"acme"`, 0, liveEpoch),
			})
			if !rowMongoUser.BeforeSet || rowMongoUser.Background || !rowMongoUser.CountsAgainstTest() {
				t.Fatalf("row3a2 (Mongo user metadata fail-closed): BeforeSet=%v Background=%v CountsAgainstTest=%v; want true, false, true",
					rowMongoUser.BeforeSet, rowMongoUser.Background, rowMongoUser.CountsAgainstTest())
			}

			// Row 3b: Recorded ONLY with another tenant/user filter value -> Background=false, CountsAgainstTest=true.
			rowOtherTenant := send(&models.MockMismatchReport{
				Protocol:      "MongoDB",
				ActualSummary: "findAndModify on ptw_endpoints",
				Destination:   "127.0.0.1:27019",
				MatchPhase:    models.MatchPhaseSchema,
				MatchBody:     bgPollLiveMatchBody("bgpoll", `"tenant":"other_user","account_id":{"$numberLong":"1500000001"}`, 0, liveEpoch),
			})
			if !rowOtherTenant.BeforeSet || rowOtherTenant.Background || !rowOtherTenant.CountsAgainstTest() {
				t.Fatalf("row3b (other tenant): BeforeSet=%v Background=%v CountsAgainstTest=%v; want true, false, true",
					rowOtherTenant.BeforeSet, rowOtherTenant.Background, rowOtherTenant.CountsAgainstTest())
			}

			// Row 3c: Small integer drift (dirtyAt.$gt changed 0 -> 1) -> Background=false.
			rowIntDrift := send(&models.MockMismatchReport{
				Protocol:      "MongoDB",
				ActualSummary: "findAndModify on ptw_endpoints",
				Destination:   "127.0.0.1:27019",
				MatchPhase:    models.MatchPhaseSchema,
				MatchBody:     bgPollLiveMatchBody("bgpoll", `"tenant":"acme","account_id":{"$numberLong":"1500000001"}`, 1, liveEpoch),
			})
			if !rowIntDrift.BeforeSet || rowIntDrift.Background || !rowIntDrift.CountsAgainstTest() {
				t.Fatalf("row3c (small int drift): BeforeSet=%v Background=%v CountsAgainstTest=%v; want true, false, true",
					rowIntDrift.BeforeSet, rowIntDrift.Background, rowIntDrift.CountsAgainstTest())
			}

			// Row 3d: HTTP later-pause background call:
			// - same Authorization + X-Org-Id + moving ts + same account_id -> notice
			// - non-time 10-digit query account_id changed -> fails (B1)
			// - other Authorization or X-Org-Id or extra X-Access-Token -> fails (B2)
			// - empty ReceivedReq -> fails closed even when rec has no auth (B2)
			rowHTTPSame := send(&models.MockMismatchReport{
				Protocol:      "HTTP",
				ActualSummary: fmt.Sprintf("GET /health?ts=%d&account_id=1500000001", liveEpoch),
				Destination:   "api.internal:8080",
				MatchPhase:    models.MatchPhaseSchema,
				ReceivedReq:   fmt.Sprintf("GET /health?ts=%d&account_id=1500000001 HTTP/1.1\r\nHost: api.internal:8080\r\nAuthorization: Bearer worker-token-A\r\nX-Org-Id: org-alpha\r\n\r\n", liveEpoch),
			})
			if !rowHTTPSame.BeforeSet || !rowHTTPSame.Background || rowHTTPSame.CountsAgainstTest() {
				t.Fatalf("row3d (HTTP same login): BeforeSet=%v Background=%v CountsAgainstTest=%v; want true, true, false",
					rowHTTPSame.BeforeSet, rowHTTPSame.Background, rowHTTPSame.CountsAgainstTest())
			}
			rowHTTPBadQueryID := send(&models.MockMismatchReport{
				Protocol:      "HTTP",
				ActualSummary: fmt.Sprintf("GET /health?ts=%d&account_id=1500000002", liveEpoch),
				Destination:   "api.internal:8080",
				MatchPhase:    models.MatchPhaseSchema,
				ReceivedReq:   fmt.Sprintf("GET /health?ts=%d&account_id=1500000002 HTTP/1.1\r\nHost: api.internal:8080\r\nAuthorization: Bearer worker-token-A\r\nX-Org-Id: org-alpha\r\n\r\n", liveEpoch),
			})
			if !rowHTTPBadQueryID.BeforeSet || rowHTTPBadQueryID.Background || !rowHTTPBadQueryID.CountsAgainstTest() {
				t.Fatalf("row3d (HTTP non-time query account_id): BeforeSet=%v Background=%v CountsAgainstTest=%v; want true, false, true",
					rowHTTPBadQueryID.BeforeSet, rowHTTPBadQueryID.Background, rowHTTPBadQueryID.CountsAgainstTest())
			}
			rowHTTPOtherOrg := send(&models.MockMismatchReport{
				Protocol:      "HTTP",
				ActualSummary: fmt.Sprintf("GET /health?ts=%d&account_id=1500000001", liveEpoch),
				Destination:   "api.internal:8080",
				MatchPhase:    models.MatchPhaseSchema,
				ReceivedReq:   fmt.Sprintf("GET /health?ts=%d&account_id=1500000001 HTTP/1.1\r\nHost: api.internal:8080\r\nAuthorization: Bearer worker-token-A\r\nX-Org-Id: org-beta\r\n\r\n", liveEpoch),
			})
			if !rowHTTPOtherOrg.BeforeSet || rowHTTPOtherOrg.Background || !rowHTTPOtherOrg.CountsAgainstTest() {
				t.Fatalf("row3d (HTTP other X-Org-Id): BeforeSet=%v Background=%v CountsAgainstTest=%v; want true, false, true",
					rowHTTPOtherOrg.BeforeSet, rowHTTPOtherOrg.Background, rowHTTPOtherOrg.CountsAgainstTest())
			}
			rowHTTPExtraToken := send(&models.MockMismatchReport{
				Protocol:      "HTTP",
				ActualSummary: fmt.Sprintf("GET /health?ts=%d&account_id=1500000001", liveEpoch),
				Destination:   "api.internal:8080",
				MatchPhase:    models.MatchPhaseSchema,
				ReceivedReq:   fmt.Sprintf("GET /health?ts=%d&account_id=1500000001 HTTP/1.1\r\nHost: api.internal:8080\r\nAuthorization: Bearer worker-token-A\r\nX-Org-Id: org-alpha\r\nX-Access-Token: tok-9\r\n\r\n", liveEpoch),
			})
			if !rowHTTPExtraToken.BeforeSet || rowHTTPExtraToken.Background || !rowHTTPExtraToken.CountsAgainstTest() {
				t.Fatalf("row3d (HTTP extra X-Access-Token): BeforeSet=%v Background=%v CountsAgainstTest=%v; want true, false, true",
					rowHTTPExtraToken.BeforeSet, rowHTTPExtraToken.Background, rowHTTPExtraToken.CountsAgainstTest())
			}
			rowHTTPEmptyReceived := send(&models.MockMismatchReport{
				Protocol:      "HTTP",
				ActualSummary: "POST /heartbeat",
				Destination:   "api.internal:8080",
				MatchPhase:    models.MatchPhaseSchema,
				MatchBody:     fmt.Sprintf(`{"status":"UP","ts":"%s"}`, liveAt.Format(time.RFC3339Nano)),
			})
			if !rowHTTPEmptyReceived.BeforeSet || rowHTTPEmptyReceived.Background || !rowHTTPEmptyReceived.CountsAgainstTest() {
				t.Fatalf("row3d (HTTP empty ReceivedReq fail-closed): BeforeSet=%v Background=%v CountsAgainstTest=%v; want true, false, true",
					rowHTTPEmptyReceived.BeforeSet, rowHTTPEmptyReceived.Background, rowHTTPEmptyReceived.CountsAgainstTest())
			}

			// Row 3e (B2 production HTTP body via ReceivedReq with MatchBody==""):
			// clock-only body diff -> notice; non-time body diff -> fails.
			rowHTTPPostOK := send(&models.MockMismatchReport{
				Protocol:      "HTTP",
				ActualSummary: "POST /heartbeat",
				Destination:   "api.internal:8080",
				MatchPhase:    models.MatchPhaseSchema,
				ReceivedReq: fmt.Sprintf(
					"POST /heartbeat HTTP/1.1\r\nHost: api.internal:8080\r\nContent-Type: application/json\r\n\r\n{\"status\":\"UP\",\"ts\":\"%s\"}",
					liveAt.Format(time.RFC3339Nano),
				),
			})
			if !rowHTTPPostOK.BeforeSet || !rowHTTPPostOK.Background || rowHTTPPostOK.CountsAgainstTest() {
				t.Fatalf("row3e (HTTP POST ReceivedReq body time diff): BeforeSet=%v Background=%v CountsAgainstTest=%v; want true, true, false",
					rowHTTPPostOK.BeforeSet, rowHTTPPostOK.Background, rowHTTPPostOK.CountsAgainstTest())
			}
			rowHTTPPostBadBody := send(&models.MockMismatchReport{
				Protocol:      "HTTP",
				ActualSummary: "POST /heartbeat",
				Destination:   "api.internal:8080",
				MatchPhase:    models.MatchPhaseSchema,
				ReceivedReq: fmt.Sprintf(
					"POST /heartbeat HTTP/1.1\r\nHost: api.internal:8080\r\nContent-Type: application/json\r\n\r\n{\"status\":\"DOWN\",\"ts\":\"%s\"}",
					liveAt.Format(time.RFC3339Nano),
				),
			})
			if !rowHTTPPostBadBody.BeforeSet || rowHTTPPostBadBody.Background || !rowHTTPPostBadBody.CountsAgainstTest() {
				t.Fatalf("row3e (HTTP POST ReceivedReq body status diff): BeforeSet=%v Background=%v CountsAgainstTest=%v; want true, false, true",
					rowHTTPPostBadBody.BeforeSet, rowHTTPPostBadBody.Background, rowHTTPPostBadBody.CountsAgainstTest())
			}

			// Row 4: Pause-0 mock (NOT hidden by IsAppStartHidden) must NOT be excused here.
			rowPause0 := send(&models.MockMismatchReport{
				Protocol:      "MongoDB",
				ActualSummary: "findAndModify on ptw_endpoints",
				Destination:   "127.0.0.1:27019",
				MatchPhase:    models.MatchPhaseBody,
				MatchBody:     bgPollLiveMatchBody("p0db", `"tenant":"acme"`, 0, liveEpoch),
			})
			if !rowPause0.BeforeSet || rowPause0.Background || !rowPause0.CountsAgainstTest() {
				t.Fatalf("row4 (pause-0 not hidden): BeforeSet=%v Background=%v CountsAgainstTest=%v; want true, false, true",
					rowPause0.BeforeSet, rowPause0.Background, rowPause0.CountsAgainstTest())
			}

			// Row 5: Guards (NotOwned, TrailsOf, MissExtraCall) must never be excused.
			rowNotOwned := send(&models.MockMismatchReport{
				Protocol:      "MongoDB",
				ActualSummary: "findAndModify on ptw_endpoints",
				Destination:   "127.0.0.1:27019",
				MatchPhase:    models.MatchPhaseSchema,
				NotOwned:      true,
				MatchBody:     bgPollLiveMatchBody("bgpoll", `"tenant":"acme","account_id":{"$numberLong":"1500000001"}`, 0, liveEpoch),
			})
			if rowNotOwned.Background || !rowNotOwned.CountsAgainstTest() {
				t.Fatalf("row5 (NotOwned): Background=%v CountsAgainstTest=%v; want false, true",
					rowNotOwned.Background, rowNotOwned.CountsAgainstTest())
			}

			// Row 6: ClosestMock is a non-background pool mock at app start (no test open)
			// -> must still classify the later-pause background miss as Background=true.
			rowPoolClosest := send(&models.MockMismatchReport{
				Protocol:      "MongoDB",
				ActualSummary: "findAndModify on ptw_endpoints",
				Destination:   "127.0.0.1:27019",
				ClosestMock:   "mock-pool-unrelated",
				MatchPhase:    models.MatchPhaseSchema,
				MatchBody:     bgPollLiveMatchBody("bgpoll", `"tenant":"acme","account_id":{"$numberLong":"1500000001"}`, 0, liveEpoch),
			})
			if !rowPoolClosest.BeforeSet || !rowPoolClosest.Background || rowPoolClosest.CountsAgainstTest() {
				t.Fatalf("row6 (pool closest at start): BeforeSet=%v Background=%v CountsAgainstTest=%v; want true, true, false",
					rowPoolClosest.BeforeSet, rowPoolClosest.Background, rowPoolClosest.CountsAgainstTest())
			}
		})
	}
}

func mongoThreeFormWorkerMock(name string, ts time.Time, db, coll, lteJSON, setJSON string) *models.Mock {
	section := fmt.Sprintf(
		`{ SectionSingle msg: {"findAndModify":"%s","new":true,"query":{"dirtyAt":{"$gt":{"$numberLong":"0"}},"$or":[{"claimedAt":{"$exists":false}},{"claimedAt":{"$lte":%s}}]},"sort":{"dirtyAt":{"$numberInt":"1"}},"update":{"$set":{"claimedAt":%s},"$inc":{"n":{"$numberInt":"1"}}},"lsid":{"id":{"$binary":{"base64":"TQPj7xOhS6W6EmxCSE8q2w==","subType":"04"}}},"$db":"%s"} }`,
		coll, lteJSON, setJSON, db,
	)
	return &models.Mock{
		Name: name,
		Kind: models.Mongo,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"destAddr": "127.0.0.1:27017"},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			MongoRequests: []models.MongoRequest{
				{Message: &models.MongoOpMessage{Sections: []string{section}}},
			},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}
}

func mongoThreeFormLiveBody(db, coll, lteJSON, setJSON string, incVal int) string {
	return fmt.Sprintf(
		`{"cmd":{"$db":"%s","findAndModify":"%s","new":true,"query":{"dirtyAt":{"$gt":{"$numberLong":"0"}},"$or":[{"claimedAt":{"$exists":false}},{"claimedAt":{"$lte":%s}}]},"sort":{"dirtyAt":{"$numberInt":"1"}},"update":{"$set":{"claimedAt":%s},"$inc":{"n":{"$numberInt":"%d"}}}}}`,
		db, coll, lteJSON, setJSON, incVal,
	)
}

// TestAppStartHiddenBackgroundNotice_MongoThreeForms verifies the three
// MongoDB findAndModify heartbeat forms recorded only in a later pause
// (claims_fixed with no time, claims_iso with epoch seconds, claims_ms with
// BSON $date): 0 of 3 are answered at app start (IsAppStartHidden stays true
// and BackgroundRecordings returns 0), all 3 misses are marked Background=true
// notices in both M0 and M1, and wrong-value / static-date / other-login calls
// stay Background=false (CountsAgainstTest=true).
func TestAppStartHiddenBackgroundNotice_MongoThreeForms(t *testing.T) {
	for _, tc := range []struct {
		name   string
		proven string
	}{
		{name: "M0_unset", proven: ""},
		{name: "M1_proven", proven: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, tc.proven)
			t0 := time.Date(2026, 12, 28, 1, 8, 50, 0, time.UTC)
			recFixedTS := t0.Add(3400 * time.Millisecond)
			recIsoTS := t0.Add(3500 * time.Millisecond)
			recMsTS := t0.Add(3600 * time.Millisecond)
			liveAt := t0.Add(150 * time.Second)

			fixedMock := mongoThreeFormWorkerMock("mock-claims-fixed-p1", recFixedTS, "shop", "claims_fixed", `"x"`, `"UP"`)
			isoMock := mongoThreeFormWorkerMock("mock-claims-iso-p1", recIsoTS, "shop", "claims_iso",
				fmt.Sprintf(`{"$numberLong":"%d"}`, recIsoTS.Unix()),
				fmt.Sprintf(`{"$numberLong":"%d"}`, recIsoTS.Unix()))
			msMock := mongoThreeFormWorkerMock("mock-claims-ms-p1", recMsTS, "shop", "claims_ms",
				fmt.Sprintf(`{"$date":{"$numberLong":"%d"}}`, recMsTS.UnixMilli()),
				fmt.Sprintf(`{"$date":{"$numberLong":"%d"}}`, recMsTS.UnixMilli()))

			p, mm := setupAppStartHiddenProxy(t, []*models.Mock{fixedMock, isoMock, msMock})

			// 0 of 3 answered at app start: start rule hides all 3 from BackgroundRecordings.
			for _, mk := range []*models.Mock{fixedMock, isoMock, msMock} {
				if !mm.IsAppStartHidden(mk) {
					t.Fatalf("expected %s to remain IsAppStartHidden=true", mk.Name)
				}
			}
			if visible := mm.BackgroundRecordings(models.Mongo); len(visible) != 0 {
				t.Fatalf("BackgroundRecordings(Mongo) at app start = %d, want 0 (0 of 3 answered)", len(visible))
			}

			send := func(coll, body string) models.UnmatchedCall {
				t.Helper()
				rep := &models.MockMismatchReport{
					Protocol:      "MongoDB",
					ActualSummary: "findAndModify on " + coll,
					Destination:   "127.0.0.1:27017",
					At:            liveAt,
					MatchPhase:    models.MatchPhaseSchema,
					MatchBody:     body,
				}
				p.BeginTestErrorCapture()
				p.sendMockNotFoundErrorFrom(
					context.Background(),
					models.NewMockMismatchError(fmt.Errorf("%w: %s", models.ErrNoMockMatched, rep.ActualSummary), rep),
					0, 0, nil,
				)
				got, err := p.GetMockErrors(context.Background())
				if err != nil || len(got) != 1 {
					t.Fatalf("GetMockErrors(%s) = (%+v, %v), want 1", coll, got, err)
				}
				return got[0]
			}

			// All 3 forms -> notice (BeforeSet=true, Background=true, CountsAgainstTest=false).
			for _, pos := range []struct {
				label string
				coll  string
				body  string
			}{
				{
					label: "claims_fixed_no_time",
					coll:  "claims_fixed",
					body:  mongoThreeFormLiveBody("shop", "claims_fixed", `"x"`, `"UP"`, 1),
				},
				{
					label: "claims_iso_epoch_seconds",
					coll:  "claims_iso",
					body: mongoThreeFormLiveBody("shop", "claims_iso",
						fmt.Sprintf(`{"$numberLong":"%d"}`, liveAt.Unix()),
						fmt.Sprintf(`{"$numberLong":"%d"}`, liveAt.Unix()), 1),
				},
				{
					label: "claims_ms_bson_date_numberLong",
					coll:  "claims_ms",
					body: mongoThreeFormLiveBody("shop", "claims_ms",
						fmt.Sprintf(`{"$date":{"$numberLong":"%d"}}`, liveAt.UnixMilli()),
						fmt.Sprintf(`{"$date":{"$numberLong":"%d"}}`, liveAt.UnixMilli()), 1),
				},
				{
					label: "claims_ms_bson_date_rfc3339",
					coll:  "claims_ms",
					body: mongoThreeFormLiveBody("shop", "claims_ms",
						fmt.Sprintf(`{"$date":"%s"}`, liveAt.Format(time.RFC3339Nano)),
						fmt.Sprintf(`{"$date":"%s"}`, liveAt.Format(time.RFC3339Nano)), 1),
				},
			} {
				got := send(pos.coll, pos.body)
				if !got.BeforeSet || !got.Background || got.CountsAgainstTest() {
					t.Fatalf("%s: BeforeSet=%v Background=%v CountsAgainstTest=%v; want true, true, false",
						pos.label, got.BeforeSet, got.Background, got.CountsAgainstTest())
				}
			}

			// Negative controls: changed non-time value, other $db, changed $inc, static old date -> Background=false.
			for _, neg := range []struct {
				label string
				coll  string
				body  string
			}{
				{
					label: "claims_fixed_changed_value",
					coll:  "claims_fixed",
					body:  mongoThreeFormLiveBody("shop", "claims_fixed", `"y"`, `"UP"`, 1),
				},
				{
					label: "claims_iso_other_db",
					coll:  "claims_iso",
					body: mongoThreeFormLiveBody("other_shop", "claims_iso",
						fmt.Sprintf(`{"$numberLong":"%d"}`, liveAt.Unix()),
						fmt.Sprintf(`{"$numberLong":"%d"}`, liveAt.Unix()), 1),
				},
				{
					label: "claims_ms_changed_inc",
					coll:  "claims_ms",
					body: mongoThreeFormLiveBody("shop", "claims_ms",
						fmt.Sprintf(`{"$date":{"$numberLong":"%d"}}`, liveAt.UnixMilli()),
						fmt.Sprintf(`{"$date":{"$numberLong":"%d"}}`, liveAt.UnixMilli()), 2),
				},
				{
					label: "claims_ms_static_unrelated_date",
					coll:  "claims_ms",
					body: mongoThreeFormLiveBody("shop", "claims_ms",
						`{"$date":"2005-05-05T00:00:00Z"}`,
						`{"$date":"2005-05-05T00:00:00Z"}`, 1),
				},
			} {
				got := send(neg.coll, neg.body)
				if !got.BeforeSet || got.Background || !got.CountsAgainstTest() {
					t.Fatalf("%s: BeforeSet=%v Background=%v CountsAgainstTest=%v; want true, false, true",
						neg.label, got.BeforeSet, got.Background, got.CountsAgainstTest())
				}
			}
		})
	}
}

func TestAppStartHiddenBackgroundNotice_Scale30kParseCount(t *testing.T) {
	for _, tc := range []struct {
		name   string
		proven string
	}{
		{name: "M0_unset", proven: ""},
		{name: "M1_proven", proven: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, tc.proven)
			t0 := time.Date(2026, 12, 28, 1, 8, 50, 0, time.UTC)
			recTS := t0.Add(3500 * time.Millisecond)
			recEpoch := recTS.Unix()
			liveAt := recTS.Add(62 * time.Second)
			liveEpoch := liveAt.Unix()

			t.Run("Mongo_30k_200_misses", func(t *testing.T) {
				const totalRecs = 30000
				bgMocks := make([]*models.Mock, 0, totalRecs)
				// 29,999 later-pause hidden recordings spread across 300 distinct collections.
				for i := 0; i < totalRecs-1; i++ {
					coll := fmt.Sprintf("bulk_coll_%03d", i%300)
					section := fmt.Sprintf(
						`{ SectionSingle msg: {"find":"%s","filter":{"item":%d,"ts":{"$numberLong":"%d"}},"$db":"bgpoll"} }`,
						coll, i, recEpoch,
					)
					bgMocks = append(bgMocks, &models.Mock{
						Name: fmt.Sprintf("mock-bulk-%05d", i),
						Kind: models.Mongo,
						Spec: models.MockSpec{
							Metadata:         map[string]string{"destAddr": "127.0.0.1:27019"},
							ReqTimestampMock: recTS,
							ResTimestampMock: recTS.Add(time.Millisecond),
							MongoRequests: []models.MongoRequest{
								{Message: &models.MongoOpMessage{Sections: []string{section}}},
							},
						},
						TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
					})
				}
				// 1 target later-pause hidden worker mock on findAndModify / ptw_endpoints.
				bgMocks = append(bgMocks, bgPollWorkerMongoMock(
					"mock-worker-target", recTS, "bgpoll", `"tenant":"acme"`, recEpoch,
				))

				p, mm := setupAppStartHiddenProxy(t, bgMocks)

				// Fire 200 different misses at app start:
				// - 198 misses for distinct unrecorded (op, collection) buckets -> Background=false
				// - 1 miss hitting ptw_endpoints with wrong tenant -> Background=false
				// - 1 miss hitting ptw_endpoints with matching tenant + moving clock -> Background=true
				for i := 0; i < 198; i++ {
					rep := &models.MockMismatchReport{
						Protocol:      "MongoDB",
						ActualSummary: fmt.Sprintf("find on unseen_coll_%03d", i),
						Destination:   "127.0.0.1:27019",
						MatchPhase:    models.MatchPhaseSchema,
						MatchBody:     fmt.Sprintf(`{"cmd":{"$db":"bgpoll","find":"unseen_coll_%03d","filter":{"k":%d}}}`, i, i),
						At:            liveAt,
					}
					p.BeginTestErrorCapture()
					p.sendMockNotFoundErrorFrom(context.Background(),
						models.NewMockMismatchError(fmt.Errorf("%w: %s", models.ErrNoMockMatched, rep.ActualSummary), rep),
						0, 0, nil)
					got, err := p.GetMockErrors(context.Background())
					if err != nil || len(got) != 1 || got[0].Background || !got[0].CountsAgainstTest() {
						t.Fatalf("unseen miss %d: got=(%+v, %v), want Background=false CountsAgainstTest=true", i, got, err)
					}
				}

				repWrongTenant := &models.MockMismatchReport{
					Protocol:      "MongoDB",
					ActualSummary: "findAndModify on ptw_endpoints",
					Destination:   "127.0.0.1:27019",
					MatchPhase:    models.MatchPhaseSchema,
					MatchBody:     bgPollLiveMatchBody("bgpoll", `"tenant":"other"`, 0, liveEpoch),
					At:            liveAt,
				}
				p.BeginTestErrorCapture()
				p.sendMockNotFoundErrorFrom(context.Background(),
					models.NewMockMismatchError(fmt.Errorf("%w: %s", models.ErrNoMockMatched, repWrongTenant.ActualSummary), repWrongTenant),
					0, 0, nil)
				gotWrong, err := p.GetMockErrors(context.Background())
				if err != nil || len(gotWrong) != 1 || gotWrong[0].Background || !gotWrong[0].CountsAgainstTest() {
					t.Fatalf("wrong-tenant miss: got=(%+v, %v), want Background=false", gotWrong, err)
				}

				repMatch := &models.MockMismatchReport{
					Protocol:      "MongoDB",
					ActualSummary: "findAndModify on ptw_endpoints",
					Destination:   "127.0.0.1:27019",
					MatchPhase:    models.MatchPhaseSchema,
					MatchBody:     bgPollLiveMatchBody("bgpoll", `"tenant":"acme"`, 0, liveEpoch),
					At:            liveAt,
				}
				p.BeginTestErrorCapture()
				p.sendMockNotFoundErrorFrom(context.Background(),
					models.NewMockMismatchError(fmt.Errorf("%w: %s", models.ErrNoMockMatched, repMatch.ActualSummary), repMatch),
					0, 0, nil)
				gotMatch, err := p.GetMockErrors(context.Background())
				if err != nil || len(gotMatch) != 1 || !gotMatch[0].Background || gotMatch[0].CountsAgainstTest() {
					t.Fatalf("matching miss: got=(%+v, %v), want Background=true CountsAgainstTest=false", gotMatch, err)
				}

				if builds := mm.appStartIndexBuilds.Load(); builds != 1 {
					t.Fatalf("Mongo 30k index builds = %d, want 1", builds)
				}
				if liveParses := mm.appStartLiveParses.Load(); liveParses != 200 {
					t.Fatalf("Mongo 30k live parses = %d, want 200 (1 per miss)", liveParses)
				}
				if recParses := mm.appStartRecParses.Load(); recParses != 1 {
					t.Fatalf("Mongo 30k recorded parses = %d, want 1 (only matching bucket, parsed once)", recParses)
				}

				// Staging a new generation invalidates the previous index so newly
				// staged recordings are picked up and stale ones are forgotten.
				nextMock := bgPollWorkerMongoMock("mock-worker-gen2", recTS, "bgpoll", `"tenant":"gen2"`, recEpoch)
				mm.SeedBackgroundRecordings([]models.BackgroundRecording{{Mock: nextMock, Startup: false}})
				mm.SetExplicitWorkerStartupMocks([]string{nextMock.Name})
				mm.SetMocksWithWindow([]*models.Mock{nextMock}, nil, models.BaseTime, time.Now())
				mm.ServeExactBackground(models.RecordedWithS12Routing, nil, []string{nextMock.Name})

				repGen2 := &models.MockMismatchReport{
					Protocol:      "MongoDB",
					ActualSummary: "findAndModify on ptw_endpoints",
					Destination:   "127.0.0.1:27019",
					MatchPhase:    models.MatchPhaseSchema,
					MatchBody:     bgPollLiveMatchBody("bgpoll", `"tenant":"gen2"`, 0, liveEpoch),
					At:            liveAt,
				}
				p.BeginTestErrorCapture()
				p.sendMockNotFoundErrorFrom(context.Background(),
					models.NewMockMismatchError(fmt.Errorf("%w: %s", models.ErrNoMockMatched, repGen2.ActualSummary), repGen2),
					0, 0, nil)
				gotGen2, err := p.GetMockErrors(context.Background())
				if err != nil || len(gotGen2) != 1 || !gotGen2[0].Background || gotGen2[0].CountsAgainstTest() {
					t.Fatalf("gen2 miss: got=(%+v, %v), want Background=true", gotGen2, err)
				}
				if builds := mm.appStartIndexBuilds.Load(); builds != 2 {
					t.Fatalf("Mongo gen2 index builds = %d, want 2", builds)
				}
			})

			t.Run("HTTP_30k_200_misses", func(t *testing.T) {
				const totalRecs = 30000
				bgMocks := make([]*models.Mock, 0, totalRecs)
				for i := 0; i < totalRecs-1; i++ {
					bgMocks = append(bgMocks, &models.Mock{
						Name: fmt.Sprintf("mock-http-bulk-%05d", i),
						Kind: models.HTTP,
						Spec: models.MockSpec{
							Metadata:         map[string]string{"destAddr": "api.internal:8080"},
							ReqTimestampMock: recTS,
							ResTimestampMock: recTS.Add(time.Millisecond),
							HTTPReq: &models.HTTPReq{
								Method: models.Method("GET"),
								URL:    fmt.Sprintf("http://api.internal:8080/bulk/ep-%03d?i=%d", i%300, i),
								Header: map[string]string{"Host": "api.internal:8080"},
							},
						},
						TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
					})
				}
				bgMocks = append(bgMocks, &models.Mock{
					Name: "mock-http-target",
					Kind: models.HTTP,
					Spec: models.MockSpec{
						Metadata:         map[string]string{"destAddr": "api.internal:8080"},
						ReqTimestampMock: recTS,
						ResTimestampMock: recTS.Add(time.Millisecond),
						HTTPReq: &models.HTTPReq{
							Method: models.Method("GET"),
							URL:    fmt.Sprintf("http://api.internal:8080/health?ts=%d", recEpoch),
							Header: map[string]string{
								"Host":          "api.internal:8080",
								"Authorization": "Bearer worker-A",
							},
						},
					},
					TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
				})

				p, mm := setupAppStartHiddenProxy(t, bgMocks)

				for i := 0; i < 198; i++ {
					path := fmt.Sprintf("/unseen/path-%03d", i)
					rep := &models.MockMismatchReport{
						Protocol:      "HTTP",
						ActualSummary: "GET " + path,
						Destination:   "api.internal:8080",
						MatchPhase:    models.MatchPhaseSchema,
						ReceivedReq:   fmt.Sprintf("GET %s HTTP/1.1\r\nHost: api.internal:8080\r\n\r\n", path),
						At:            liveAt,
					}
					p.BeginTestErrorCapture()
					p.sendMockNotFoundErrorFrom(context.Background(),
						models.NewMockMismatchError(fmt.Errorf("%w: %s", models.ErrNoMockMatched, rep.ActualSummary), rep),
						0, 0, nil)
					got, err := p.GetMockErrors(context.Background())
					if err != nil || len(got) != 1 || got[0].Background || !got[0].CountsAgainstTest() {
						t.Fatalf("HTTP unseen miss %d: got=(%+v, %v), want Background=false", i, got, err)
					}
				}

				repWrongAuth := &models.MockMismatchReport{
					Protocol:      "HTTP",
					ActualSummary: fmt.Sprintf("GET /health?ts=%d", liveEpoch),
					Destination:   "api.internal:8080",
					MatchPhase:    models.MatchPhaseSchema,
					ReceivedReq:   fmt.Sprintf("GET /health?ts=%d HTTP/1.1\r\nHost: api.internal:8080\r\nAuthorization: Bearer worker-B\r\n\r\n", liveEpoch),
					At:            liveAt,
				}
				p.BeginTestErrorCapture()
				p.sendMockNotFoundErrorFrom(context.Background(),
					models.NewMockMismatchError(fmt.Errorf("%w: %s", models.ErrNoMockMatched, repWrongAuth.ActualSummary), repWrongAuth),
					0, 0, nil)
				gotWrong, err := p.GetMockErrors(context.Background())
				if err != nil || len(gotWrong) != 1 || gotWrong[0].Background || !gotWrong[0].CountsAgainstTest() {
					t.Fatalf("HTTP wrong-auth miss: got=(%+v, %v), want Background=false", gotWrong, err)
				}

				repMatch := &models.MockMismatchReport{
					Protocol:      "HTTP",
					ActualSummary: fmt.Sprintf("GET /health?ts=%d", liveEpoch),
					Destination:   "api.internal:8080",
					MatchPhase:    models.MatchPhaseSchema,
					ReceivedReq:   fmt.Sprintf("GET /health?ts=%d HTTP/1.1\r\nHost: api.internal:8080\r\nAuthorization: Bearer worker-A\r\n\r\n", liveEpoch),
					At:            liveAt,
				}
				p.BeginTestErrorCapture()
				p.sendMockNotFoundErrorFrom(context.Background(),
					models.NewMockMismatchError(fmt.Errorf("%w: %s", models.ErrNoMockMatched, repMatch.ActualSummary), repMatch),
					0, 0, nil)
				gotMatch, err := p.GetMockErrors(context.Background())
				if err != nil || len(gotMatch) != 1 || !gotMatch[0].Background || gotMatch[0].CountsAgainstTest() {
					t.Fatalf("HTTP matching miss: got=(%+v, %v), want Background=true", gotMatch, err)
				}

				if builds := mm.appStartIndexBuilds.Load(); builds != 1 {
					t.Fatalf("HTTP 30k index builds = %d, want 1", builds)
				}
				if liveParses := mm.appStartLiveParses.Load(); liveParses != 200 {
					t.Fatalf("HTTP 30k live parses = %d, want 200 (1 per miss)", liveParses)
				}
				if recParses := mm.appStartRecParses.Load(); recParses != 1 {
					t.Fatalf("HTTP 30k recorded parses = %d, want 1 (only matching bucket, parsed once)", recParses)
				}
			})

			t.Run("Mongo_30k_one_group_200_misses", func(t *testing.T) {
				const totalRecs = 30000
				bgMocks := make([]*models.Mock, 0, totalRecs)
				// All 30,000 recordings sit in ONE group (findAndModify on ptw_endpoints):
				// 29,999 distinct tenant/item payloads + 1 matching polling payload.
				for i := 0; i < totalRecs-1; i++ {
					bgMocks = append(bgMocks, bgPollWorkerMongoMock(
						fmt.Sprintf("mock-onegrp-mongo-%05d", i),
						recTS,
						"bgpoll",
						fmt.Sprintf(`"tenant":"t_%05d"`, i),
						recEpoch,
					))
				}
				bgMocks = append(bgMocks, bgPollWorkerMongoMock(
					"mock-onegrp-mongo-target", recTS, "bgpoll", `"tenant":"acme"`, recEpoch,
				))

				p, mm := setupAppStartHiddenProxy(t, bgMocks)

				runtime.GC()
				var beforeMS runtime.MemStats
				runtime.ReadMemStats(&beforeMS)

				start := time.Now()
				// 199 different unknown start misses on the SAME route (findAndModify / ptw_endpoints)
				// plus 1 matching time-drifted poll.
				for i := 0; i < 199; i++ {
					rep := &models.MockMismatchReport{
						Protocol:      "MongoDB",
						ActualSummary: "findAndModify on ptw_endpoints",
						Destination:   "127.0.0.1:27019",
						MatchPhase:    models.MatchPhaseSchema,
						MatchBody:     bgPollLiveMatchBody("bgpoll", fmt.Sprintf(`"tenant":"unseen_%03d"`, i), 0, liveEpoch),
						At:            liveAt,
					}
					p.BeginTestErrorCapture()
					p.sendMockNotFoundErrorFrom(context.Background(),
						models.NewMockMismatchError(fmt.Errorf("%w: %s", models.ErrNoMockMatched, rep.ActualSummary), rep),
						0, 0, nil)
					got, err := p.GetMockErrors(context.Background())
					if err != nil || len(got) != 1 || got[0].Background || !got[0].CountsAgainstTest() {
						t.Fatalf("one-group Mongo unseen miss %d: got=(%+v, %v), want Background=false", i, got, err)
					}
				}
				repMatch := &models.MockMismatchReport{
					Protocol:      "MongoDB",
					ActualSummary: "findAndModify on ptw_endpoints",
					Destination:   "127.0.0.1:27019",
					MatchPhase:    models.MatchPhaseSchema,
					MatchBody:     bgPollLiveMatchBody("bgpoll", `"tenant":"acme"`, 0, liveEpoch),
					At:            liveAt,
				}
				p.BeginTestErrorCapture()
				p.sendMockNotFoundErrorFrom(context.Background(),
					models.NewMockMismatchError(fmt.Errorf("%w: %s", models.ErrNoMockMatched, repMatch.ActualSummary), repMatch),
					0, 0, nil)
				gotMatch, err := p.GetMockErrors(context.Background())
				if err != nil || len(gotMatch) != 1 || !gotMatch[0].Background || gotMatch[0].CountsAgainstTest() {
					t.Fatalf("one-group Mongo match miss: got=(%+v, %v), want Background=true", gotMatch, err)
				}
				elapsed := time.Since(start)

				runtime.GC()
				var afterMS runtime.MemStats
				runtime.ReadMemStats(&afterMS)
				var liveDelta int64
				if afterMS.HeapAlloc > beforeMS.HeapAlloc {
					liveDelta = int64(afterMS.HeapAlloc - beforeMS.HeapAlloc)
				}
				t.Logf("Mongo_30k_one_group_200_misses (%s): elapsed=%v liveHeapBefore=%dKB liveHeapAfter=%dKB delta=%dKB liveParses=%d recParses=%d",
					tc.name, elapsed, beforeMS.HeapAlloc/1024, afterMS.HeapAlloc/1024, liveDelta/1024,
					mm.appStartLiveParses.Load(), mm.appStartRecParses.Load())

				if mm.appStartIndexBuilds.Load() != 1 {
					t.Fatalf("one-group Mongo index builds = %d, want 1", mm.appStartIndexBuilds.Load())
				}
				if mm.appStartLiveParses.Load() != 200 {
					t.Fatalf("one-group Mongo live parses = %d, want 200", mm.appStartLiveParses.Load())
				}
				if mm.appStartRecParses.Load() != 1 {
					t.Fatalf("one-group Mongo exact rec parses = %d, want 1 (only shape-matched mock)", mm.appStartRecParses.Load())
				}
				if liveDelta > 8<<20 {
					t.Fatalf("one-group Mongo live heap delta = %d bytes (> 8 MiB); index retained parsed trees?", liveDelta)
				}
				if mm.appStartBgIdx.Load() == nil {
					t.Fatalf("expected appStartBgIdx non-nil while at app start")
				}

				// Opening the first test MUST drop the app-start index immediately.
				mm.ServeExactTest("get-quote-eur-1", nil)
				if mm.appStartBgIdx.Load() != nil {
					t.Fatalf("expected appStartBgIdx to be dropped when first test opens")
				}
			})

			t.Run("Mongo_30k_one_group_identical_polls_200_misses", func(t *testing.T) {
				const totalRecs = 30000
				bgMocks := make([]*models.Mock, 0, totalRecs)
				// 30,000 identical-shape polling recordings on ONE route with advancing timestamps.
				for i := 0; i < totalRecs; i++ {
					ts := recTS.Add(time.Duration(i) * time.Millisecond)
					bgMocks = append(bgMocks, bgPollWorkerMongoMock(
						fmt.Sprintf("mock-ident-poll-%05d", i),
						ts,
						"bgpoll",
						`"tenant":"acme"`,
						ts.Unix(),
					))
				}
				p, mm := setupAppStartHiddenProxy(t, bgMocks)

				runtime.GC()
				var beforeMS runtime.MemStats
				runtime.ReadMemStats(&beforeMS)

				start := time.Now()
				// 199 unknown misses with different tenants + 1 static old-date miss hitting same shape!
				for i := 0; i < 199; i++ {
					rep := &models.MockMismatchReport{
						Protocol:      "MongoDB",
						ActualSummary: "findAndModify on ptw_endpoints",
						Destination:   "127.0.0.1:27019",
						MatchPhase:    models.MatchPhaseSchema,
						MatchBody:     bgPollLiveMatchBody("bgpoll", fmt.Sprintf(`"tenant":"other_%03d"`, i), 0, liveEpoch),
						At:            liveAt,
					}
					p.BeginTestErrorCapture()
					p.sendMockNotFoundErrorFrom(context.Background(),
						models.NewMockMismatchError(fmt.Errorf("%w: %s", models.ErrNoMockMatched, rep.ActualSummary), rep),
						0, 0, nil)
					got, err := p.GetMockErrors(context.Background())
					if err != nil || len(got) != 1 || got[0].Background || !got[0].CountsAgainstTest() {
						t.Fatalf("ident-poll unseen miss %d: got=(%+v, %v), want Background=false", i, got, err)
					}
				}
				repMatch := &models.MockMismatchReport{
					Protocol:      "MongoDB",
					ActualSummary: "findAndModify on ptw_endpoints",
					Destination:   "127.0.0.1:27019",
					MatchPhase:    models.MatchPhaseSchema,
					MatchBody:     bgPollLiveMatchBody("bgpoll", `"tenant":"acme"`, 0, liveEpoch),
					At:            liveAt,
				}
				p.BeginTestErrorCapture()
				p.sendMockNotFoundErrorFrom(context.Background(),
					models.NewMockMismatchError(fmt.Errorf("%w: %s", models.ErrNoMockMatched, repMatch.ActualSummary), repMatch),
					0, 0, nil)
				gotMatch, err := p.GetMockErrors(context.Background())
				if err != nil || len(gotMatch) != 1 || !gotMatch[0].Background || gotMatch[0].CountsAgainstTest() {
					t.Fatalf("ident-poll match miss: got=(%+v, %v), want Background=true", gotMatch, err)
				}
				elapsed := time.Since(start)

				runtime.GC()
				var afterMS runtime.MemStats
				runtime.ReadMemStats(&afterMS)
				var liveDelta int64
				if afterMS.HeapAlloc > beforeMS.HeapAlloc {
					liveDelta = int64(afterMS.HeapAlloc - beforeMS.HeapAlloc)
				}
				t.Logf("Mongo_30k_one_group_identical_polls (%s): elapsed=%v delta=%dKB liveParses=%d recParses=%d",
					tc.name, elapsed, liveDelta/1024, mm.appStartLiveParses.Load(), mm.appStartRecParses.Load())
				if mm.appStartRecParses.Load() != 1 {
					t.Fatalf("ident-poll exact rec parses = %d, want 1", mm.appStartRecParses.Load())
				}
				if liveDelta > 2<<20 {
					t.Fatalf("ident-poll live heap delta = %d bytes (> 2 MiB)", liveDelta)
				}
			})

			t.Run("HTTP_30k_one_group_200_misses", func(t *testing.T) {
				const totalRecs = 30000
				bgMocks := make([]*models.Mock, 0, totalRecs)
				// All 30,000 HTTP recordings on ONE route (GET /health).
				for i := 0; i < totalRecs-1; i++ {
					bgMocks = append(bgMocks, &models.Mock{
						Name: fmt.Sprintf("mock-onegrp-http-%05d", i),
						Kind: models.HTTP,
						Spec: models.MockSpec{
							Metadata:         map[string]string{"destAddr": "api.internal:8080"},
							ReqTimestampMock: recTS,
							ResTimestampMock: recTS.Add(time.Millisecond),
							HTTPReq: &models.HTTPReq{
								Method: models.Method("GET"),
								URL:    fmt.Sprintf("http://api.internal:8080/health?ts=%d&worker=w_%05d", recEpoch, i),
								Header: map[string]string{
									"Host":          "api.internal:8080",
									"Authorization": "Bearer worker-A",
								},
							},
						},
						TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
					})
				}
				bgMocks = append(bgMocks, &models.Mock{
					Name: "mock-onegrp-http-target",
					Kind: models.HTTP,
					Spec: models.MockSpec{
						Metadata:         map[string]string{"destAddr": "api.internal:8080"},
						ReqTimestampMock: recTS,
						ResTimestampMock: recTS.Add(time.Millisecond),
						HTTPReq: &models.HTTPReq{
							Method: models.Method("GET"),
							URL:    fmt.Sprintf("http://api.internal:8080/health?ts=%d&worker=primary", recEpoch),
							Header: map[string]string{
								"Host":          "api.internal:8080",
								"Authorization": "Bearer worker-A",
							},
						},
					},
					TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
				})

				p, mm := setupAppStartHiddenProxy(t, bgMocks)

				runtime.GC()
				var beforeMS runtime.MemStats
				runtime.ReadMemStats(&beforeMS)

				start := time.Now()
				for i := 0; i < 199; i++ {
					target := fmt.Sprintf("/health?ts=%d&worker=unseen_%03d", liveEpoch, i)
					rep := &models.MockMismatchReport{
						Protocol:      "HTTP",
						ActualSummary: "GET " + target,
						Destination:   "api.internal:8080",
						MatchPhase:    models.MatchPhaseSchema,
						ReceivedReq:   fmt.Sprintf("GET %s HTTP/1.1\r\nHost: api.internal:8080\r\nAuthorization: Bearer worker-A\r\n\r\n", target),
						At:            liveAt,
					}
					p.BeginTestErrorCapture()
					p.sendMockNotFoundErrorFrom(context.Background(),
						models.NewMockMismatchError(fmt.Errorf("%w: %s", models.ErrNoMockMatched, rep.ActualSummary), rep),
						0, 0, nil)
					got, err := p.GetMockErrors(context.Background())
					if err != nil || len(got) != 1 || got[0].Background || !got[0].CountsAgainstTest() {
						t.Fatalf("one-group HTTP unseen miss %d: got=(%+v, %v), want Background=false", i, got, err)
					}
				}
				targetMatch := fmt.Sprintf("/health?ts=%d&worker=primary", liveEpoch)
				repMatch := &models.MockMismatchReport{
					Protocol:      "HTTP",
					ActualSummary: "GET " + targetMatch,
					Destination:   "api.internal:8080",
					MatchPhase:    models.MatchPhaseSchema,
					ReceivedReq:   fmt.Sprintf("GET %s HTTP/1.1\r\nHost: api.internal:8080\r\nAuthorization: Bearer worker-A\r\n\r\n", targetMatch),
					At:            liveAt,
				}
				p.BeginTestErrorCapture()
				p.sendMockNotFoundErrorFrom(context.Background(),
					models.NewMockMismatchError(fmt.Errorf("%w: %s", models.ErrNoMockMatched, repMatch.ActualSummary), repMatch),
					0, 0, nil)
				gotMatch, err := p.GetMockErrors(context.Background())
				if err != nil || len(gotMatch) != 1 || !gotMatch[0].Background || gotMatch[0].CountsAgainstTest() {
					t.Fatalf("one-group HTTP match miss: got=(%+v, %v), want Background=true", gotMatch, err)
				}
				elapsed := time.Since(start)

				runtime.GC()
				var afterMS runtime.MemStats
				runtime.ReadMemStats(&afterMS)
				var liveDelta int64
				if afterMS.HeapAlloc > beforeMS.HeapAlloc {
					liveDelta = int64(afterMS.HeapAlloc - beforeMS.HeapAlloc)
				}
				t.Logf("HTTP_30k_one_group_200_misses (%s): elapsed=%v liveHeapBefore=%dKB liveHeapAfter=%dKB delta=%dKB liveParses=%d recParses=%d",
					tc.name, elapsed, beforeMS.HeapAlloc/1024, afterMS.HeapAlloc/1024, liveDelta/1024,
					mm.appStartLiveParses.Load(), mm.appStartRecParses.Load())

				if mm.appStartIndexBuilds.Load() != 1 {
					t.Fatalf("one-group HTTP index builds = %d, want 1", mm.appStartIndexBuilds.Load())
				}
				if mm.appStartLiveParses.Load() != 200 {
					t.Fatalf("one-group HTTP live parses = %d, want 200", mm.appStartLiveParses.Load())
				}
				if mm.appStartRecParses.Load() != 1 {
					t.Fatalf("one-group HTTP exact rec parses = %d, want 1", mm.appStartRecParses.Load())
				}
				if liveDelta > 8<<20 {
					t.Fatalf("one-group HTTP live heap delta = %d bytes (> 8 MiB); index retained parsed trees?", liveDelta)
				}
				if mm.appStartBgIdx.Load() == nil {
					t.Fatalf("expected appStartBgIdx non-nil while at app start")
				}

				// Opening the first test MUST drop the app-start index immediately.
				mm.ServeExactTest("get-quote-eur-1", nil)
				if mm.appStartBgIdx.Load() != nil {
					t.Fatalf("expected appStartBgIdx to be dropped when first test opens")
				}
			})
		})
	}
}

// TestAppStartHiddenBackgroundNotice_LargeBucketDistinctIDsAndStaticDates
// locks in that seenRep deduplication in >8-recording single buckets never
// drops distinct 10/13-digit non-time IDs (even recorded within 1s or at
// T/T+1) or distinct static calendar dates, while still refusing unrecorded
// values.
func TestAppStartHiddenBackgroundNotice_LargeBucketDistinctIDsAndStaticDates(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 1, 8, 50, 0, time.UTC)
	recAt := t0.Add(3500 * time.Millisecond)

	// Build a single >8-rec bucket on (find, accounts) mixing filler recs with:
	// - 10-digit account_id: 1700000000 (at recAt) and 1700000001 (at recAt+1s)
	// - 13-digit ms account_id: 1700000000001 and 1700000000002 (at recAt)
	// - neutral field v with 10-digit non-time IDs: 1700000010 and 1700000011
	// - static dates: birth_date "2020-01-01" and "2021-05-05"
	bgMocks := make([]*models.Mock, 0, 16)
	addRec := func(name, cmdJSON string, ts time.Time) {
		bgMocks = append(bgMocks, &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.Mongo,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"destAddr": "127.0.0.1:27019"},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(10 * time.Millisecond),
				MongoRequests: []models.MongoRequest{{
					Message: &models.MongoOpMessage{
						Sections: []string{"{ SectionSingle msg: " + cmdJSON + " }"},
					},
				}},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		})
	}
	for i := 0; i < 8; i++ {
		addRec(fmt.Sprintf("filler-%d", i), fmt.Sprintf(`{"find":"accounts","$db":"app","filter":{"slot":%d}}`, i), recAt)
	}
	addRec("acct-10-a", `{"find":"accounts","$db":"app","filter":{"account_id":{"$numberLong":"1700000000"}}}`, recAt)
	addRec("acct-10-b", `{"find":"accounts","$db":"app","filter":{"account_id":{"$numberLong":"1700000001"}}}`, recAt.Add(1*time.Second))
	addRec("acct-13-a", `{"find":"accounts","$db":"app","filter":{"account_id":{"$numberLong":"1700000000001"}}}`, recAt)
	addRec("acct-13-b", `{"find":"accounts","$db":"app","filter":{"account_id":{"$numberLong":"1700000000002"}}}`, recAt)
	addRec("neutral-a", `{"find":"accounts","$db":"app","filter":{"v":{"$numberLong":"1700000010"}}}`, recAt)
	addRec("neutral-b", `{"find":"accounts","$db":"app","filter":{"v":{"$numberLong":"1700000011"}}}`, recAt.Add(1*time.Second))
	addRec("bday-a", `{"find":"accounts","$db":"app","filter":{"birth_date":"2020-01-01"}}`, recAt)
	addRec("bday-b", `{"find":"accounts","$db":"app","filter":{"birth_date":"2021-05-05"}}`, recAt)

	for _, tc := range []struct {
		name   string
		proven string
	}{
		{name: "M0_unset", proven: ""},
		{name: "M1_proven", proven: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, tc.proven)
			_, mm := setupAppStartHiddenProxy(t, bgMocks)

			cases := []struct {
				name string
				body string
				want bool
			}{
				{"acct_10_a_verbatim", `{"cmd":{"find":"accounts","$db":"app","filter":{"account_id":{"$numberLong":"1700000000"}}}}`, true},
				{"acct_10_b_verbatim", `{"cmd":{"find":"accounts","$db":"app","filter":{"account_id":{"$numberLong":"1700000001"}}}}`, true},
				{"acct_10_unrecorded", `{"cmd":{"find":"accounts","$db":"app","filter":{"account_id":{"$numberLong":"1700000002"}}}}`, false},
				{"acct_13_a_verbatim", `{"cmd":{"find":"accounts","$db":"app","filter":{"account_id":{"$numberLong":"1700000000001"}}}}`, true},
				{"acct_13_b_verbatim", `{"cmd":{"find":"accounts","$db":"app","filter":{"account_id":{"$numberLong":"1700000000002"}}}}`, true},
				{"acct_13_unrecorded", `{"cmd":{"find":"accounts","$db":"app","filter":{"account_id":{"$numberLong":"1700000000003"}}}}`, false},
				{"neutral_a_verbatim", `{"cmd":{"find":"accounts","$db":"app","filter":{"v":{"$numberLong":"1700000010"}}}}`, true},
				{"neutral_b_verbatim", `{"cmd":{"find":"accounts","$db":"app","filter":{"v":{"$numberLong":"1700000011"}}}}`, true},
				{"neutral_unrecorded", `{"cmd":{"find":"accounts","$db":"app","filter":{"v":{"$numberLong":"1700000012"}}}}`, false},
				{"bday_a_verbatim", `{"cmd":{"find":"accounts","$db":"app","filter":{"birth_date":"2020-01-01"}}}`, true},
				{"bday_b_verbatim", `{"cmd":{"find":"accounts","$db":"app","filter":{"birth_date":"2021-05-05"}}}`, true},
				{"bday_unrecorded", `{"cmd":{"find":"accounts","$db":"app","filter":{"birth_date":"2022-06-06"}}}`, false},
			}
			for _, c := range cases {
				rep := &models.MockMismatchReport{
					Protocol:    "MongoDB",
					Destination: "127.0.0.1:27019",
					MatchPhase:  models.MatchPhaseNoMocks,
					At:          t0,
				}
				rep.SetMatchBody(c.body)
				got := mm.matchesAppStartHiddenBackground(context.Background(), rep)
				if got != c.want {
					t.Fatalf("%s: matchesAppStartHiddenBackground = %v, want %v", c.name, got, c.want)
				}
			}
		})
	}
}

// TestAppStartHiddenBackgroundNotice_VerbatimWorkerNotOwnedClassified reproduces
// the confirming-round failure where a startup poll hits its own later-pause
// worker: recording verbatim, causing the parser's NotOwned lookup to stamp
// NotOwned=true and ClosestMock="mock-2" even though mock-2 is already in the
// set's worker: scope and hidden only by IsAppStartHidden. Such calls must be
// classified as Background=true (NotOwned cleared), whereas a NotOwned hit on
// another test's owned recording must stay Background=false and NotOwned=true.
func TestAppStartHiddenBackgroundNotice_VerbatimWorkerNotOwnedClassified(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 1, 8, 50, 0, time.UTC)
	recT := t0.Add(3500 * time.Millisecond)
	pollEpoch := recT.Unix()
	workerMock := bgPollWorkerMongoMock("mock-2", recT, "bgpoll", "", pollEpoch)
	liveBody := bgPollLiveMatchBody("bgpoll", "", 0, pollEpoch)

	for _, tc := range []struct {
		name   string
		proven string
	}{
		{name: "M0_unset", proven: ""},
		{name: "M1_proven", proven: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, tc.proven)
			p, _ := setupAppStartHiddenProxy(t, []*models.Mock{workerMock})

			send := func(rep *models.MockMismatchReport) models.UnmatchedCall {
				t.Helper()
				p.BeginTestErrorCapture()
				p.sendMockNotFoundErrorFrom(
					context.Background(),
					models.NewMockMismatchError(fmt.Errorf("%w: %s", models.ErrNoMockMatched, rep.ActualSummary), rep),
					0, 0, nil,
				)
				got, err := p.GetMockErrors(context.Background())
				if err != nil || len(got) != 1 {
					t.Fatalf("GetMockErrors = (%+v, %v), want 1 item", got, err)
				}
				return got[0]
			}

			// Case 1: verbatim worker: hit marked NotOwned=true by FindStagedNotOwned.
			workerCall := send(&models.MockMismatchReport{
				Protocol:      "MongoDB",
				ActualSummary: "findAndModify on ptw_endpoints",
				Destination:   "127.0.0.1:27019",
				MatchPhase:    models.MatchPhaseNoMocks,
				ClosestMock:   "mock-2",
				NotOwned:      true,
				MatchBody:     liveBody,
				At:            recT,
			})
			if !workerCall.BeforeSet || !workerCall.Background || workerCall.NotOwned || workerCall.CountsAgainstTest() {
				t.Fatalf("verbatim worker NotOwned miss: BeforeSet=%v Background=%v NotOwned=%v Counts=%v; want true, true, false, false",
					workerCall.BeforeSet, workerCall.Background, workerCall.NotOwned, workerCall.CountsAgainstTest())
			}

			// Case 2: NotOwned hit pointing to another test's owned mock (not in worker:).
			otherCall := send(&models.MockMismatchReport{
				Protocol:      "MongoDB",
				ActualSummary: "findAndModify on ptw_endpoints",
				Destination:   "127.0.0.1:27019",
				MatchPhase:    models.MatchPhaseNoMocks,
				ClosestMock:   "mock-other-test-owned",
				NotOwned:      true,
				MatchBody:     liveBody,
				At:            recT,
			})
			if !otherCall.BeforeSet || otherCall.Background || !otherCall.NotOwned || !otherCall.CountsAgainstTest() {
				t.Fatalf("other-test NotOwned miss: BeforeSet=%v Background=%v NotOwned=%v Counts=%v; want true, false, true, true",
					otherCall.BeforeSet, otherCall.Background, otherCall.NotOwned, otherCall.CountsAgainstTest())
			}
		})
	}
}

// TestAppStartHiddenBackgroundNotice_SmallVsLargeBucketTimestampParity verifies
// that every timestamp/date form accepted (or refused) as KindTimestamp by
// dynamicval.MatchFieldValueVerdict produces the exact same verdict whether
// the app-start hidden background bucket holds 8 recordings (small-bucket
// pairwise comparison) or 9 recordings (large-bucket 8-byte shape-key lookup),
// across both modes (M0 unset and M1 KEPLOY_PROVEN=1) and across MongoDB,
// HTTP query parameters, and HTTP JSON bodies.
func TestAppStartHiddenBackgroundNotice_SmallVsLargeBucketTimestampParity(t *testing.T) {
	recAt := time.Date(2026, 12, 28, 10, 30, 0, 0, time.UTC)
	liveAt := time.Date(2026, 12, 29, 11, 30, 0, 0, time.UTC)
	twoYearsLater := time.Date(2029, 1, 15, 11, 30, 0, 0, time.UTC)

	recSec := recAt.Unix()
	liveSec := liveAt.Unix()
	recMs := recAt.UnixMilli()
	liveMs := liveAt.UnixMilli()
	recUs := recAt.UnixMicro()
	liveUs := liveAt.UnixMicro()
	recNs := recAt.UnixNano()
	liveNs := liveAt.UnixNano()

	type mongoParityRow struct {
		name      string
		field     string
		recVal    string // raw JSON value literal
		liveVal   string // raw JSON value literal
		recTime   time.Time
		liveTime  time.Time
		wantMatch bool
	}

	mongoRows := []mongoParityRow{
		// 1. Plain dates (string + JSON number)
		{name: "plain_iso_date", field: "run_day", recVal: `"2026-12-28"`, liveVal: `"2026-12-29"`, wantMatch: true},
		{name: "plain_compact_date_str", field: "run_day", recVal: `"20261228"`, liveVal: `"20261229"`, wantMatch: true},
		{name: "plain_compact_date_num", field: "run_day", recVal: `20261228`, liveVal: `20261229`, wantMatch: true},
		{name: "plain_dmy_slash", field: "run_day", recVal: `"28/12/2026"`, liveVal: `"29/12/2026"`, wantMatch: true},
		{name: "plain_dot_ymd", field: "run_day", recVal: `"2026.12.28"`, liveVal: `"2026.12.29"`, wantMatch: true},
		{name: "plain_dot_dmy", field: "run_day", recVal: `"28.12.2026"`, liveVal: `"29.12.2026"`, wantMatch: true},
		{name: "plain_named_dmy", field: "run_day", recVal: `"28-Dec-2026"`, liveVal: `"29-Dec-2026"`, wantMatch: true},
		{name: "plain_named_ymd", field: "run_day", recVal: `"2026-Dec-28"`, liveVal: `"2026-Dec-29"`, wantMatch: true},

		// 2. Extra date forms (date_forms.go)
		{name: "extra_partition_day_slash", field: "part", recVal: `"year=2026/month=12/day=28"`, liveVal: `"year=2026/month=12/day=29"`, wantMatch: true},
		{name: "extra_partition_hour_slash", field: "part", recVal: `"year=2026/month=12/day=28/hour=10"`, liveVal: `"year=2026/month=12/day=29/hour=11"`, wantMatch: true},
		{name: "extra_partition_short_amp", field: "part", recVal: `"y=2026&m=12&d=28"`, liveVal: `"y=2026&m=12&d=29"`, wantMatch: true},
		{name: "extra_partition_short_hour_amp", field: "part", recVal: `"y=2026&m=12&d=28&h=10"`, liveVal: `"y=2026&m=12&d=29&h=11"`, wantMatch: true},
		{name: "extra_named_month_short", field: "part", recVal: `"Dec 28, 2026"`, liveVal: `"Dec 29, 2026"`, wantMatch: true},
		{name: "extra_named_month_full", field: "part", recVal: `"December 28, 2026"`, liveVal: `"December 29, 2026"`, wantMatch: true},

		// 3. Compact YYYYMMDDHH (string + JSON number)
		{name: "compact_date_hour_str", field: "bucket_hour", recVal: `"2026122810"`, liveVal: `"2026122911"`, wantMatch: true},
		{name: "compact_date_hour_num", field: "bucket_hour", recVal: `2026122810`, liveVal: `2026122911`, wantMatch: true},

		// 4. AWS SigV4
		{name: "aws_sigv4_amz_date", field: "amz_date", recVal: `"20261228T103000Z"`, liveVal: `"20261229T113000Z"`, wantMatch: true},

		// 5. ISO-8601 / RFC3339 variants
		{name: "iso_rfc3339_utc", field: "ts", recVal: `"2026-12-28T10:30:00Z"`, liveVal: `"2026-12-29T11:30:00Z"`, wantMatch: true},
		{name: "iso_rfc3339nano_offset", field: "ts", recVal: `"2026-12-28T16:00:00.123456789+05:30"`, liveVal: `"2026-12-29T17:00:00.987654321+05:30"`, wantMatch: true},
		{name: "iso_lowercase_tz", field: "ts", recVal: `"2026-12-28t10:30:00z"`, liveVal: `"2026-12-29t11:30:00z"`, wantMatch: true},
		{name: "iso_java_zoned_datetime", field: "ts", recVal: `"2026-12-28T16:00:00+05:30[Asia/Kolkata]"`, liveVal: `"2026-12-29T17:00:00+05:30[Asia/Kolkata]"`, wantMatch: true},
		{name: "iso_nocolon_offset", field: "ts", recVal: `"2026-12-28T16:00:00+0530"`, liveVal: `"2026-12-29T17:00:00+0530"`, wantMatch: true},
		{name: "iso_2digit_offset", field: "ts", recVal: `"2026-12-28T10:30:00+00"`, liveVal: `"2026-12-29T11:30:00+00"`, wantMatch: true},
		{name: "iso_no_seconds_zone", field: "ts", recVal: `"2026-12-28T10:30Z"`, liveVal: `"2026-12-29T11:30Z"`, wantMatch: true},
		{name: "iso_naive_t_seconds", field: "ts", recVal: `"2026-12-28T10:30:00"`, liveVal: `"2026-12-29T11:30:00"`, wantMatch: true},
		{name: "iso_naive_t_no_seconds", field: "ts", recVal: `"2026-12-28T10:30"`, liveVal: `"2026-12-29T11:30"`, wantMatch: true},

		// 6. SQL / PG / Ruby / BigQuery / Go time.String()
		{name: "sql_colon_tz", field: "ts", recVal: `"2026-12-28 10:30:00+00:00"`, liveVal: `"2026-12-29 11:30:00+00:00"`, wantMatch: true},
		{name: "sql_2digit_tz", field: "ts", recVal: `"2026-12-28 10:30:00+00"`, liveVal: `"2026-12-29 11:30:00+00"`, wantMatch: true},
		{name: "sql_space_nocolon_tz", field: "ts", recVal: `"2026-12-28 10:30:00 +0000"`, liveVal: `"2026-12-29 11:30:00 +0000"`, wantMatch: true},
		{name: "sql_mst_utc", field: "ts", recVal: `"2026-12-28 10:30:00 UTC"`, liveVal: `"2026-12-29 11:30:00 UTC"`, wantMatch: true},
		{name: "go_time_string_monotonic", field: "ts", recVal: `"2026-12-28 10:30:00.123456 +0000 UTC m=+0.001234567"`, liveVal: `"2026-12-29 11:30:00.654321 +0000 UTC m=+0.009876543"`, wantMatch: true},
		{name: "sql_naive_datetime", field: "ts", recVal: `"2026-12-28 10:30:00"`, liveVal: `"2026-12-29 11:30:00"`, wantMatch: true},

		// 7. Alpha-starting HTTP / RFC / JS / Java / Ruby / ANSIC
		{name: "http_date_rfc1123_gmt", field: "ts", recVal: `"Mon, 28 Dec 2026 10:30:00 GMT"`, liveVal: `"Tue, 29 Dec 2026 11:30:00 GMT"`, wantMatch: true},
		{name: "http_date_rfc850", field: "ts", recVal: `"Monday, 28-Dec-26 10:30:00 GMT"`, liveVal: `"Tuesday, 29-Dec-26 11:30:00 GMT"`, wantMatch: true},
		{name: "js_date_tostring", field: "ts", recVal: `"Mon Dec 28 2026 10:30:00 GMT+0000 (Coordinated Universal Time)"`, liveVal: `"Tue Dec 29 2026 11:30:00 GMT+0000 (Coordinated Universal Time)"`, wantMatch: true},
		{name: "java_unix_date", field: "ts", recVal: `"Mon Dec 28 10:30:00 UTC 2026"`, liveVal: `"Tue Dec 29 11:30:00 UTC 2026"`, wantMatch: true},
		{name: "ruby_date", field: "ts", recVal: `"Mon Dec 28 10:30:00 +0000 2026"`, liveVal: `"Tue Dec 29 11:30:00 +0000 2026"`, wantMatch: true},
		{name: "ansic_date", field: "ts", recVal: `"Mon Dec 28 10:30:00 2026"`, liveVal: `"Tue Dec 29 11:30:00 2026"`, wantMatch: true},

		// 8. Compact yyyyMMddHHmmss (+ .SSS)
		{name: "compact_dt_14_str", field: "ts", recVal: `"20261228103000"`, liveVal: `"20261229113000"`, wantMatch: true},
		{name: "compact_dt_14_num", field: "ts", recVal: `20261228103000`, liveVal: `20261229113000`, wantMatch: true},
		{name: "compact_dt_18_ms_str", field: "ts", recVal: `"20261228103000.123"`, liveVal: `"20261229113000.456"`, wantMatch: true},

		// 9. Unix epochs: fractional, bare 10/13/16/19, signed +/-, $date, and _key/_id near clock
		{name: "unix_frac_sec_str", field: "ts", recVal: fmt.Sprintf(`"%d.123456"`, recSec), liveVal: fmt.Sprintf(`"%d.654321"`, liveSec), wantMatch: true},
		{name: "unix_frac_ms_str", field: "ts", recVal: fmt.Sprintf(`"%d.123"`, recMs), liveVal: fmt.Sprintf(`"%d.456"`, liveMs), wantMatch: true},
		{name: "unix_sec_10_num", field: "ts", recVal: fmt.Sprintf(`%d`, recSec), liveVal: fmt.Sprintf(`%d`, liveSec), wantMatch: true},
		{name: "unix_ms_13_num", field: "ts", recVal: fmt.Sprintf(`{"$numberLong":"%d"}`, recMs), liveVal: fmt.Sprintf(`{"$numberLong":"%d"}`, liveMs), wantMatch: true},
		{name: "unix_us_16_str", field: "ts", recVal: fmt.Sprintf(`"%d"`, recUs), liveVal: fmt.Sprintf(`"%d"`, liveUs), wantMatch: true},
		{name: "unix_ns_19_str", field: "ts", recVal: fmt.Sprintf(`"%d"`, recNs), liveVal: fmt.Sprintf(`"%d"`, liveNs), wantMatch: true},
		{name: "unix_signed_plus_str", field: "ts", recVal: fmt.Sprintf(`"+%d"`, recSec), liveVal: fmt.Sprintf(`"+%d"`, liveSec), wantMatch: true},
		{name: "unix_signed_minus_str", field: "ts", recVal: fmt.Sprintf(`"-%d"`, recSec), liveVal: fmt.Sprintf(`"-%d"`, liveSec), wantMatch: true},
		{name: "unix_signed_minus_num", field: "ts", recVal: fmt.Sprintf(`-%d`, recSec), liveVal: fmt.Sprintf(`-%d`, liveSec), wantMatch: true},
		{name: "unix_near_clock_on_key_field", field: "event_key", recVal: fmt.Sprintf(`%d`, recSec), liveVal: fmt.Sprintf(`%d`, liveSec), wantMatch: true},
		{name: "unix_near_clock_on_id_field", field: "run_id", recVal: fmt.Sprintf(`"%d"`, recSec), liveVal: fmt.Sprintf(`"%d"`, liveSec), wantMatch: true},
		{name: "mongo_extjson_date_iso", field: "claimedAt", recVal: `{"$date":"2026-12-28T10:30:00Z"}`, liveVal: `{"$date":"2026-12-29T11:30:00Z"}`, wantMatch: true},
		{name: "mongo_extjson_date_ms", field: "claimedAt", recVal: fmt.Sprintf(`{"$date":{"$numberLong":"%d"}}`, recMs), liveVal: fmt.Sprintf(`{"$date":{"$numberLong":"%d"}}`, liveMs), wantMatch: true},

		// 10. Negative / refusal + exact-literal cross-year parity rows
		{name: "refuse_static_historical_date", field: "birth_date", recVal: `"2020-01-01"`, liveVal: `"2020-01-02"`, wantMatch: false},
		{name: "refuse_far_account_id", field: "account_id", recVal: `1500000001`, liveVal: `1500000002`, wantMatch: false},
		{name: "refuse_format_mismatch", field: "ts", recVal: `"2026-12-28T10:30:00Z"`, liveVal: `"2026-12-29"`, wantMatch: false},
		{name: "refuse_non_time_word", field: "env", recVal: `"prod"`, liveVal: `"staging"`, wantMatch: false},
		{name: "verbatim_static_date", field: "birth_date", recVal: `"2020-01-01"`, liveVal: `"2020-01-01"`, wantMatch: true},
		{name: "verbatim_far_account_id", field: "account_id", recVal: `1500000001`, liveVal: `1500000001`, wantMatch: true},
		{name: "verbatim_epoch_rec_near_live_2yr_later", field: "ts", recVal: fmt.Sprintf(`%d`, recSec), liveVal: fmt.Sprintf(`%d`, recSec), recTime: recAt, liveTime: twoYearsLater, wantMatch: true},
		{name: "verbatim_epoch_rec_far_live_near_2yr_later", field: "ts", recVal: fmt.Sprintf(`%d`, twoYearsLater.Unix()), liveVal: fmt.Sprintf(`%d`, twoYearsLater.Unix()), recTime: recAt, liveTime: twoYearsLater, wantMatch: true},
	}

	buildMongoMocks := func(fillers int, field, val string, ts time.Time) []*models.Mock {
		mocks := make([]*models.Mock, 0, fillers+1)
		for i := 0; i < fillers; i++ {
			mocks = append(mocks, &models.Mock{
				Version: models.GetVersion(),
				Name:    fmt.Sprintf("filler-%d", i),
				Kind:    models.Mongo,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"destAddr": "127.0.0.1:27019"},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
					MongoRequests: []models.MongoRequest{{
						Message: &models.MongoOpMessage{
							Sections: []string{fmt.Sprintf(`{ SectionSingle msg: {"find":"parity_jobs","$db":"app","filter":{"filler":%d}} }`, i)},
						},
					}},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			})
		}
		mocks = append(mocks, &models.Mock{
			Version: models.GetVersion(),
			Name:    "target-rec",
			Kind:    models.Mongo,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"destAddr": "127.0.0.1:27019"},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				MongoRequests: []models.MongoRequest{{
					Message: &models.MongoOpMessage{
						Sections: []string{fmt.Sprintf(`{ SectionSingle msg: {"find":"parity_jobs","$db":"app","filter":{%q:%s}} }`, field, val)},
					},
				}},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		})
		return mocks
	}

	for _, mode := range []struct {
		name   string
		proven string
	}{
		{name: "M0_unset", proven: ""},
		{name: "M1_proven", proven: "1"},
	} {
		t.Run(mode.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, mode.proven)

			for _, row := range mongoRows {
				t.Run("mongo/"+row.name, func(t *testing.T) {
					rT := row.recTime
					if rT.IsZero() {
						rT = recAt
					}
					lT := row.liveTime
					if lT.IsZero() {
						lT = liveAt
					}
					_, mm8 := setupAppStartHiddenProxy(t, buildMongoMocks(7, row.field, row.recVal, rT))
					_, mm9 := setupAppStartHiddenProxy(t, buildMongoMocks(8, row.field, row.recVal, rT))

					rep := &models.MockMismatchReport{
						Protocol:    "MongoDB",
						Destination: "127.0.0.1:27019",
						MatchPhase:  models.MatchPhaseNoMocks,
						At:          lT,
					}
					rep.SetMatchBody(fmt.Sprintf(`{"cmd":{"find":"parity_jobs","$db":"app","filter":{%q:%s}}}`, row.field, row.liveVal))

					got8 := mm8.matchesAppStartHiddenBackground(context.Background(), rep)
					got9 := mm9.matchesAppStartHiddenBackground(context.Background(), rep)
					if got8 != row.wantMatch {
						t.Fatalf("8-rec verdict = %v, want %v (field=%s rec=%s live=%s)", got8, row.wantMatch, row.field, row.recVal, row.liveVal)
					}
					if got9 != got8 {
						t.Fatalf("8-rec vs 9-rec PARITY MISMATCH: 8-rec=%v 9-rec=%v (field=%s rec=%s live=%s)", got8, got9, row.field, row.recVal, row.liveVal)
					}
				})
			}

			// HTTP query parameter parity rows
			type httpQueryRow struct {
				name      string
				param     string
				recVal    string
				liveVal   string
				wantMatch bool
			}
			httpQueryRows := []httpQueryRow{
				{name: "aws_sigv4", param: "X-Amz-Date", recVal: "20261228T103000Z", liveVal: "20261229T113000Z", wantMatch: true},
				{name: "iso_lowercase_no_colon", param: "since", recVal: "2026-12-28t16:00:00+0530", liveVal: "2026-12-29t17:00:00+0530", wantMatch: true},
				{name: "iso_no_seconds", param: "since", recVal: "2026-12-28T10:30Z", liveVal: "2026-12-29T11:30Z", wantMatch: true},
				{name: "extra_partition_hour", param: "partition", recVal: "year=2026/month=12/day=28/hour=10", liveVal: "year=2026/month=12/day=29/hour=11", wantMatch: true},
				{name: "compact_dt_14", param: "ts", recVal: "20261228103000", liveVal: "20261229113000", wantMatch: true},
				{name: "signed_epoch", param: "ts", recVal: fmt.Sprintf("+%d", recSec), liveVal: fmt.Sprintf("+%d", liveSec), wantMatch: true},
				{name: "near_clock_key_field", param: "event_key", recVal: fmt.Sprintf("%d", recSec), liveVal: fmt.Sprintf("%d", liveSec), wantMatch: true},
				{name: "refuse_static_date", param: "day", recVal: "2020-01-01", liveVal: "2020-01-02", wantMatch: false},
			}
			for _, row := range httpQueryRows {
				t.Run("http_query/"+row.name, func(t *testing.T) {
					buildHTTP := func(fillers int) []*models.Mock {
						mocks := make([]*models.Mock, 0, fillers+1)
						for i := 0; i < fillers; i++ {
							mocks = append(mocks, &models.Mock{
								Name: fmt.Sprintf("http-filler-%d", i),
								Kind: models.HTTP,
								Spec: models.MockSpec{
									Metadata:         map[string]string{"destAddr": "api.internal:8080"},
									ReqTimestampMock: recAt,
									ResTimestampMock: recAt.Add(time.Millisecond),
									HTTPReq: &models.HTTPReq{
										Method: models.Method("GET"),
										URL:    fmt.Sprintf("http://api.internal:8080/poll?filler=%d", i),
										Header: map[string]string{"Host": "api.internal:8080"},
									},
								},
								TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
							})
						}
						q := url.Values{}
						q.Set(row.param, row.recVal)
						mocks = append(mocks, &models.Mock{
							Name: "http-target",
							Kind: models.HTTP,
							Spec: models.MockSpec{
								Metadata:         map[string]string{"destAddr": "api.internal:8080"},
								ReqTimestampMock: recAt,
								ResTimestampMock: recAt.Add(time.Millisecond),
								HTTPReq: &models.HTTPReq{
									Method: models.Method("GET"),
									URL:    "http://api.internal:8080/poll?" + q.Encode(),
									Header: map[string]string{"Host": "api.internal:8080"},
								},
							},
							TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
						})
						return mocks
					}
					_, mm8 := setupAppStartHiddenProxy(t, buildHTTP(7))
					_, mm9 := setupAppStartHiddenProxy(t, buildHTTP(8))

					lq := url.Values{}
					lq.Set(row.param, row.liveVal)
					target := "/poll?" + lq.Encode()
					rep := &models.MockMismatchReport{
						Protocol:      "HTTP",
						ActualSummary: "GET " + target,
						Destination:   "api.internal:8080",
						MatchPhase:    models.MatchPhaseSchema,
						ReceivedReq:   fmt.Sprintf("GET %s HTTP/1.1\r\nHost: api.internal:8080\r\n\r\n", target),
						At:            liveAt,
					}
					got8 := mm8.matchesAppStartHiddenBackground(context.Background(), rep)
					got9 := mm9.matchesAppStartHiddenBackground(context.Background(), rep)
					if got8 != row.wantMatch {
						t.Fatalf("8-rec verdict = %v, want %v", got8, row.wantMatch)
					}
					if got9 != got8 {
						t.Fatalf("8-rec vs 9-rec HTTP query PARITY MISMATCH: 8-rec=%v 9-rec=%v", got8, got9)
					}
				})
			}

			// HTTP JSON body parity rows
			type httpBodyRow struct {
				name      string
				field     string
				recVal    string
				liveVal   string
				wantMatch bool
			}
			httpBodyRows := []httpBodyRow{
				{name: "compact_date_num", field: "day", recVal: `20261228`, liveVal: `20261229`, wantMatch: true},
				{name: "compact_dt_14_num", field: "ts", recVal: `20261228103000`, liveVal: `20261229113000`, wantMatch: true},
				{name: "java_zoned_dt", field: "ts", recVal: `"2026-12-28T16:00:00+05:30[Asia/Kolkata]"`, liveVal: `"2026-12-29T17:00:00+05:30[Asia/Kolkata]"`, wantMatch: true},
				{name: "go_monotonic_ts", field: "ts", recVal: `"2026-12-28 10:30:00.123 +0000 UTC m=+0.001"`, liveVal: `"2026-12-29 11:30:00.456 +0000 UTC m=+0.002"`, wantMatch: true},
				{name: "js_date_tostring", field: "ts", recVal: `"Mon Dec 28 2026 10:30:00 GMT+0000 (UTC)"`, liveVal: `"Tue Dec 29 2026 11:30:00 GMT+0000 (UTC)"`, wantMatch: true},
				{name: "signed_minus_epoch_num", field: "ts", recVal: fmt.Sprintf(`-%d`, recSec), liveVal: fmt.Sprintf(`-%d`, liveSec), wantMatch: true},
				{name: "refuse_static_id", field: "account_id", recVal: `1500000001`, liveVal: `1500000002`, wantMatch: false},
			}
			for _, row := range httpBodyRows {
				t.Run("http_body/"+row.name, func(t *testing.T) {
					buildHTTPBody := func(fillers int) []*models.Mock {
						mocks := make([]*models.Mock, 0, fillers+1)
						for i := 0; i < fillers; i++ {
							mocks = append(mocks, &models.Mock{
								Name: fmt.Sprintf("httpb-filler-%d", i),
								Kind: models.HTTP,
								Spec: models.MockSpec{
									Metadata:         map[string]string{"destAddr": "api.internal:8080"},
									ReqTimestampMock: recAt,
									ResTimestampMock: recAt.Add(time.Millisecond),
									HTTPReq: &models.HTTPReq{
										Method: models.Method("POST"),
										URL:    "http://api.internal:8080/poll",
										Header: map[string]string{"Host": "api.internal:8080", "Content-Type": "application/json"},
										Body:   fmt.Sprintf(`{"filler":%d}`, i),
									},
								},
								TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
							})
						}
						mocks = append(mocks, &models.Mock{
							Name: "httpb-target",
							Kind: models.HTTP,
							Spec: models.MockSpec{
								Metadata:         map[string]string{"destAddr": "api.internal:8080"},
								ReqTimestampMock: recAt,
								ResTimestampMock: recAt.Add(time.Millisecond),
								HTTPReq: &models.HTTPReq{
									Method: models.Method("POST"),
									URL:    "http://api.internal:8080/poll",
									Header: map[string]string{"Host": "api.internal:8080", "Content-Type": "application/json"},
									Body:   fmt.Sprintf(`{%q:%s}`, row.field, row.recVal),
								},
							},
							TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
						})
						return mocks
					}
					_, mm8 := setupAppStartHiddenProxy(t, buildHTTPBody(7))
					_, mm9 := setupAppStartHiddenProxy(t, buildHTTPBody(8))

					liveBody := fmt.Sprintf(`{%q:%s}`, row.field, row.liveVal)
					rep := &models.MockMismatchReport{
						Protocol:      "HTTP",
						ActualSummary: "POST /poll",
						Destination:   "api.internal:8080",
						MatchPhase:    models.MatchPhaseSchema,
						MatchBody:     liveBody,
						ReceivedReq:   fmt.Sprintf("POST /poll HTTP/1.1\r\nHost: api.internal:8080\r\nContent-Type: application/json\r\n\r\n%s", liveBody),
						At:            liveAt,
					}
					got8 := mm8.matchesAppStartHiddenBackground(context.Background(), rep)
					got9 := mm9.matchesAppStartHiddenBackground(context.Background(), rep)
					if got8 != row.wantMatch {
						t.Fatalf("8-rec verdict = %v, want %v", got8, row.wantMatch)
					}
					if got9 != got8 {
						t.Fatalf("8-rec vs 9-rec HTTP body PARITY MISMATCH: 8-rec=%v 9-rec=%v", got8, got9)
					}
				})
			}
		})
	}
}
