package http

import (
	"context"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type outsideClockNoiseTestDb struct {
	*hourlyPerfClockNoExactDb
	sessionMocks []*models.Mock
	openTest     string
	keepMu       sync.Mutex
	keepSlots    map[any]any
}

func (d *outsideClockNoiseTestDb) Keep(slot any, mk func() any) (any, bool) {
	d.keepMu.Lock()
	defer d.keepMu.Unlock()
	if d.keepSlots == nil {
		d.keepSlots = make(map[any]any)
	}
	if v, ok := d.keepSlots[slot]; ok {
		return v, true
	}
	v := mk()
	d.keepSlots[slot] = v
	return v, true
}

func (d *outsideClockNoiseTestDb) DynamicValKnownValue(string) bool    { return false }
func (d *outsideClockNoiseTestDb) DynamicValRecordedValue(string) bool { return false }

func (d *outsideClockNoiseTestDb) OpenTestCase() string { return d.openTest }

func (d *outsideClockNoiseTestDb) GetSessionMocks() ([]*models.Mock, error) {
	return d.sessionMocks, nil
}

func (d *outsideClockNoiseTestDb) GetUnFilteredMocks() ([]*models.Mock, error) {
	return d.sessionMocks, nil
}

func (d *outsideClockNoiseTestDb) UpdateUnFilteredMock(_, _ *models.Mock) bool { return true }

func TestHTTPOutsideClockDoor_NoisedFieldsNeverRefused(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	const targetURL = "http://registry.internal:8080/registry/heartbeat"

	mkOutsideMock := func(name, body string, reqBodyNoise map[string][]string, noise []string) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			Noise:   noise,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				ReqBodyNoise:     reqBodyNoise,
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    targetURL,
					Header: map[string]string{
						"Host":         "registry.internal:8080",
						"Content-Type": "application/json",
					},
					Body: body,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       `{"ok":true}`,
				},
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime: models.LifetimeSession,
			},
		}
	}

	runMatch := func(t *testing.T, m *models.Mock, liveBody string, globalBodyNoise map[string][]string) bool {
		t.Helper()
		db := &outsideClockNoiseTestDb{
			hourlyPerfClockNoExactDb: &hourlyPerfClockNoExactDb{
				bucketTestNoExactViewDb: &bucketTestNoExactViewDb{
					mockMemDb: &mockMemDb{},
				},
				appClock: now,
			},
			sessionMocks: []*models.Mock{m},
			openTest:     "test-1",
		}
		h := &HTTP{Logger: zap.NewNop()}
		in := mkHourlyPerfReq("POST", targetURL, map[string]string{
			"Host":         "registry.internal:8080",
			"Content-Type": "application/json",
		}, liveBody)
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ok, matched, _, err := h.matchOf(cctx, in, db, db, nil, globalBodyNoise, nil, false, false, false, false, false)
		if err != nil {
			t.Fatalf("matchOf returned error: %v", err)
		}
		return ok && matched != nil
	}

	t.Run("builtAt_with_global_noise_allowed", func(t *testing.T) {
		m := mkOutsideMock(
			"heartbeat-built-at-global",
			`{"service":"orders","builtAt":"2026-12-20T08:00:00Z","status":"UP"}`,
			nil,
			nil,
		)
		liveBody := `{"service":"orders","builtAt":"2026-12-26T09:50:00Z","status":"UP"}`
		if !runMatch(t, m, liveBody, map[string][]string{"builtat": {}}) {
			t.Fatal("expected heartbeat with builtAt in globalNoise not to be vetoed when live builtAt is 10m old")
		}
	})

	t.Run("builtAt_with_req_body_noise_allowed", func(t *testing.T) {
		m := mkOutsideMock(
			"heartbeat-built-at-req-noise",
			`{"service":"orders","builtAt":"2026-12-20T08:00:00Z","status":"UP"}`,
			map[string][]string{"body.builtAt": {}},
			nil,
		)
		liveBody := `{"service":"orders","builtAt":"2026-12-26T09:50:00Z","status":"UP"}`
		if !runMatch(t, m, liveBody, nil) {
			t.Fatal("expected heartbeat with body.builtAt in ReqBodyNoise not to be vetoed")
		}
	})

	t.Run("arbitrary_timestamp_field_refused_without_noise_allowed_with_noise", func(t *testing.T) {
		recBody := `{"service":"orders","snapshotAt":"2026-12-20T08:00:00Z","status":"UP"}`
		liveBody := `{"service":"orders","snapshotAt":"2026-12-26T09:50:00Z","status":"UP"}`

		mUnmarked := mkOutsideMock("heartbeat-snapshot-unmarked", recBody, nil, nil)
		if runMatch(t, mUnmarked, liveBody, nil) {
			t.Fatal("expected unmarked snapshotAt with mismatched clock distance to stay refused")
		}

		mGlobal := mkOutsideMock("heartbeat-snapshot-global", recBody, nil, nil)
		if !runMatch(t, mGlobal, liveBody, map[string][]string{"snapshotat": {}}) {
			t.Fatal("expected snapshotAt marked in globalNoise not to be vetoed by outside clock door")
		}

		mReqNoise := mkOutsideMock("heartbeat-snapshot-reqnoise", recBody, map[string][]string{"body.snapshotAt": {}}, nil)
		if !runMatch(t, mReqNoise, liveBody, nil) {
			t.Fatal("expected snapshotAt marked in m.Spec.ReqBodyNoise not to be vetoed by outside clock door")
		}

		mNoiseSlice := mkOutsideMock("heartbeat-snapshot-mnoise", recBody, map[string][]string{"body.snapshotAt": {}}, []string{"body.snapshotAt"})
		if !runMatch(t, mNoiseSlice, liveBody, nil) {
			t.Fatal("expected snapshotAt marked in m.Noise not to be vetoed by outside clock door")
		}
	})
}

func TestHTTPClockZonePin_RejectedCandidateNeverPoisonsRealMatch(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)
	const targetURL = "http://registry.internal:8080/events"

	mkMock := func(name, body string) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    targetURL,
					Header: map[string]string{
						"Host":         "registry.internal:8080",
						"Content-Type": "application/json",
					},
					Body: body,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       `{"matched":"` + name + `"}`,
				},
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime: models.LifetimeSession,
			},
		}
	}

	// Candidate m1 has wrong user ("alice") and a +1h timestamp; candidate m2
	// has the real user ("bob") and a Kolkata (+05:30) timestamp. Evaluating
	// and rejecting m1 must not poison the shared ClockZonePin for m2.
	m1 := mkMock("evt-alice-plus1h", `{"user":"alice","created_at":"2026-12-25 11:00:00"}`)
	m2 := mkMock("evt-bob-kolkata", `{"user":"bob","created_at":"2026-12-25 15:30:00"}`)

	db := &outsideClockNoiseTestDb{
		hourlyPerfClockNoExactDb: &hourlyPerfClockNoExactDb{
			bucketTestNoExactViewDb: &bucketTestNoExactViewDb{
				mockMemDb: &mockMemDb{},
			},
			appClock: now,
		},
		sessionMocks: []*models.Mock{m1, m2},
		openTest:     "test-1",
	}
	h := &HTTP{Logger: zap.NewNop()}
	in := mkHourlyPerfReq("POST", targetURL, map[string]string{
		"Host":         "registry.internal:8080",
		"Content-Type": "application/json",
	}, `{"user":"bob","created_at":"2026-12-26 10:00:05"}`)

	cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ok, matched, _, err := h.matchOf(cctx, in, db, db, nil, nil, nil, false, false, false, false, false)
	if err != nil {
		t.Fatalf("matchOf returned error: %v", err)
	}
	if !ok || matched == nil || matched.Name != "evt-bob-kolkata" {
		got := "<nil>"
		if matched != nil {
			got = matched.Name
		}
		t.Fatalf("expected match evt-bob-kolkata without pin poisoning from rejected m1, got ok=%v matched=%s", ok, got)
	}
}

func TestHTTPOutsideClockDoor_ScopedAndPatternedNoiseNoLeak(t *testing.T) {
	sameDayRecAt := time.Date(2026, 12, 26, 0, 5, 7, 0, time.UTC)
	sameDayNow := time.Date(2026, 12, 26, 0, 5, 12, 0, time.UTC)
	nextDayRecAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	nextDayNow := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	runMatch := func(t *testing.T, recAt, now time.Time, method, recURL, recBody string, reqBodyNoise map[string][]string, liveURL, liveBody string, globalBodyNoise map[string][]string) bool {
		t.Helper()
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    "outside-scoped-noise-mock",
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				ReqBodyNoise:     reqBodyNoise,
				HTTPReq: &models.HTTPReq{
					Method: models.Method(method),
					URL:    recURL,
					Header: map[string]string{
						"Host":         "reports.internal:8080",
						"Content-Type": "application/json",
					},
					Body: recBody,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       `{"ok":true}`,
				},
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime: models.LifetimeSession,
			},
		}
		db := &outsideClockNoiseTestDb{
			hourlyPerfClockNoExactDb: &hourlyPerfClockNoExactDb{
				bucketTestNoExactViewDb: &bucketTestNoExactViewDb{
					mockMemDb: &mockMemDb{},
				},
				appClock: now,
			},
			sessionMocks: []*models.Mock{m},
			openTest:     "test-1",
		}
		h := &HTTP{Logger: zap.NewNop()}
		in := mkHourlyPerfReq(method, liveURL, map[string]string{
			"Host":         "reports.internal:8080",
			"Content-Type": "application/json",
		}, liveBody)
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ok, matched, _, err := h.matchOf(cctx, in, db, db, nil, globalBodyNoise, nil, false, false, false, false, false)
		if err != nil {
			t.Fatalf("matchOf returned error: %v", err)
		}
		return ok && matched != nil
	}

	checkDoor := func(t *testing.T, recAt, now time.Time, method, recURL, recBody string, reqBodyNoise map[string][]string, liveURL, liveBody string, globalBodyNoise map[string][]string) bool {
		t.Helper()
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    "outside-scoped-noise-mock",
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				ReqBodyNoise:     reqBodyNoise,
				HTTPReq: &models.HTTPReq{
					Method: models.Method(method),
					URL:    recURL,
					Header: map[string]string{
						"Host":         "reports.internal:8080",
						"Content-Type": "application/json",
					},
					Body: recBody,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       `{"ok":true}`,
				},
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime: models.LifetimeSession,
			},
		}
		db := &outsideClockNoiseTestDb{
			hourlyPerfClockNoExactDb: &hourlyPerfClockNoExactDb{
				bucketTestNoExactViewDb: &bucketTestNoExactViewDb{
					mockMemDb: &mockMemDb{},
				},
				appClock: now,
			},
			sessionMocks: []*models.Mock{m},
			openTest:     "test-1",
		}
		h := &HTTP{Logger: zap.NewNop()}
		in := mkHourlyPerfReq(method, liveURL, map[string]string{
			"Host":         "reports.internal:8080",
			"Content-Type": "application/json",
		}, liveBody)
		n := h.newStrictNoise(nil, globalBodyNoise, nil)
		return outsideToInsideClockMismatch(context.Background(), in, m, func(*models.Mock) bool { return false }, db, n)
	}

	t.Run("top_level_req_body_noise_does_not_exempt_nested_field", func(t *testing.T) {
		const targetURL = "http://reports.internal:8080/reports/query"
		recBody := `{"date":"2026-12-26","filter":{"date":"2026-12-26"}}`
		liveBody := `{"date":"2026-12-26","filter":{"date":"2026-12-25"}}`
		if !checkDoor(t, sameDayRecAt, sameDayNow, "POST", targetURL, recBody, map[string][]string{"body.date": {}}, targetURL, liveBody, nil) {
			t.Fatal("outsideToInsideClockMismatch must veto nested filter.date when only ReqBodyNoise[body.date] is set")
		}
		if runMatch(t, sameDayRecAt, sameDayNow, "POST", targetURL, recBody, map[string][]string{"body.date": {}}, targetURL, liveBody, nil) {
			t.Fatal("ReqBodyNoise[body.date] must not exempt nested filter.date from outside clock door")
		}
	})

	t.Run("req_body_noise_does_not_exempt_url_query_param", func(t *testing.T) {
		recURL := "http://reports.internal:8080/reports?at=2026-12-26"
		liveURL := "http://reports.internal:8080/reports?at=2026-12-25"
		if !checkDoor(t, sameDayRecAt, sameDayNow, "GET", recURL, "", map[string][]string{"body.at": {}}, liveURL, "", nil) {
			t.Fatal("outsideToInsideClockMismatch must veto URL query ?at= when only ReqBodyNoise[body.at] is set")
		}
		if runMatch(t, sameDayRecAt, sameDayNow, "GET", recURL, "", map[string][]string{"body.at": {}}, liveURL, "", nil) {
			t.Fatal("ReqBodyNoise[body.at] must not exempt URL query param ?at= from outside clock door")
		}
	})

	t.Run("patterned_global_body_noise_does_not_exempt_non_matching_timestamps", func(t *testing.T) {
		const targetURL = "http://reports.internal:8080/registry/heartbeat"
		recBody := `{"service":"orders","snapshotAt":"2026-12-20T08:00:00Z","status":"UP"}`
		liveBody := `{"service":"orders","snapshotAt":"2026-12-26T09:50:00Z","status":"UP"}`
		if !checkDoor(t, nextDayRecAt, nextDayNow, "POST", targetURL, recBody, nil, targetURL, liveBody, map[string][]string{"body.snapshotAt": {"^FIXED-.*"}}) {
			t.Fatal("outsideToInsideClockMismatch must veto non-matching timestamps under patterned body.snapshotAt: [^FIXED-.*]")
		}
		if runMatch(t, nextDayRecAt, nextDayNow, "POST", targetURL, recBody, nil, targetURL, liveBody, map[string][]string{"body.snapshotAt": {"^FIXED-.*"}}) {
			t.Fatal("patterned body.snapshotAt: [^FIXED-.*] must not exempt non-matching timestamps")
		}
	})
}
