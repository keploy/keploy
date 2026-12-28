package proxy

import (
	"context"
	"fmt"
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
