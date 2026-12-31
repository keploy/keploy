package http

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/matcher/learn"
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

func (d *outsideClockNoiseTestDb) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	for _, mc := range d.sessionMocks {
		m := mc
		if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
			return true, nil
		}
	}
	return true, nil
}

// outsideClockOriginTestDb exercises the real DynamicValOptions origin/inbound
// path (without the DynamicValKnownProvider short-circuit).
type outsideClockOriginTestDb struct {
	*hourlyPerfClockNoExactDb
	sessionMocks []*models.Mock
	openTest     string
	inboundSet   *dynamicval.KnownSet
	keepMu       sync.Mutex
	keepSlots    map[any]any
}

func (d *outsideClockOriginTestDb) Keep(slot any, mk func() any) (any, bool) {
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

func (d *outsideClockOriginTestDb) OpenTestCase() string { return d.openTest }

func (d *outsideClockOriginTestDb) GetSessionMocks() ([]*models.Mock, error) {
	return d.sessionMocks, nil
}

func (d *outsideClockOriginTestDb) GetUnFilteredMocks() ([]*models.Mock, error) {
	return d.sessionMocks, nil
}

func (d *outsideClockOriginTestDb) UpdateUnFilteredMock(_, _ *models.Mock) bool { return true }

func (d *outsideClockOriginTestDb) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	for _, mc := range d.sessionMocks {
		m := mc
		if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
			return true, nil
		}
	}
	return true, nil
}

func (d *outsideClockOriginTestDb) InboundOrigin() (*dynamicval.KnownSet, bool) {
	return d.inboundSet, false
}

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

	t.Run("patterned_global_body_noise_exempts_matching_timestamps", func(t *testing.T) {
		const targetURL = "http://reports.internal:8080/registry/heartbeat"
		recBody := `{"service":"orders","snapshotAt":"2026-12-20T08:00:00Z","status":"UP"}`
		liveBody := `{"service":"orders","snapshotAt":"2026-12-26T09:50:00Z","status":"UP"}`
		for _, key := range []string{"snapshotAt", "body.snapshotAt"} {
			noise := map[string][]string{key: {`^\d{4}-\d{2}-\d{2}T`}}
			if checkDoor(t, nextDayRecAt, nextDayNow, "POST", targetURL, recBody, nil, targetURL, liveBody, noise) {
				t.Fatalf("outsideToInsideClockMismatch must allow matching timestamps under patterned %s", key)
			}
			if !runMatch(t, nextDayRecAt, nextDayNow, "POST", targetURL, recBody, nil, targetURL, liveBody, noise) {
				t.Fatalf("patterned %s matching both timestamps must be served", key)
			}
		}
	})
}

func TestStrictHTTP_BodyURLSingleWordHostServedAndMultiLabelDomainRefused(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	const targetURL = "http://payments.internal:8080/webhooks"

	runCase := func(t *testing.T, recBody, liveBody string) bool {
		t.Helper()
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    "webhook-callback-mock",
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    targetURL,
					Header: map[string]string{
						"Host":         "payments.internal:8080",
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
				Lifetime: models.LifetimePerTest,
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
		in := mkHourlyPerfReq("POST", targetURL, map[string]string{
			"Host":         "payments.internal:8080",
			"Content-Type": "application/json",
		}, liveBody)
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ok, matched, _, err := h.matchOf(cctx, in, db, db, nil, nil, nil, false, false, false, false, false)
		if err != nil {
			t.Fatalf("matchOf returned error: %v", err)
		}
		return ok && matched != nil
	}

	t.Run("single_word_callback_url_host_served", func(t *testing.T) {
		if !runCase(t,
			`{"callback_url":"http://devbox:3000/hooks/paid"}`,
			`{"callback_url":"http://builder:3000/hooks/paid"}`,
		) {
			t.Fatal("expected single-word URL host devbox -> builder in body callback_url to be served")
		}
	})

	t.Run("multi_label_callback_url_domain_refused", func(t *testing.T) {
		if runCase(t,
			`{"callback_url":"https://acme.example.com/hooks/paid"}`,
			`{"callback_url":"https://evil.example.com/hooks/paid"}`,
		) {
			t.Fatal("expected multi-label URL domain acme.example.com -> evil.example.com in body callback_url to stay refused")
		}
	})

	t.Run("alnum_callback_url_host_served", func(t *testing.T) {
		if !runCase(t,
			`{"callback_url":"http://web01:3000/hooks/paid"}`,
			`{"callback_url":"http://localhost:3000/hooks/paid"}`,
		) {
			t.Fatal("expected alphanumeric URL host web01 -> localhost in body callback_url to be served")
		}
	})

	t.Run("multi_label_alnum_callback_url_host_served", func(t *testing.T) {
		if !runCase(t,
			`{"callback_url":"http://web1.corp.local/hooks/paid"}`,
			`{"callback_url":"http://staging.corp.local/hooks/paid"}`,
		) {
			t.Fatal("expected multi-label alphanumeric URL host web1.corp.local -> staging.corp.local in body callback_url to be served")
		}
	})

	t.Run("bare_alnum_code_to_word_refused_end_to_end", func(t *testing.T) {
		if runCase(t,
			`{"status":"1KI6"}`,
			`{"status":"shipped"}`,
		) {
			t.Fatal("expected bare alphanumeric code 1KI6 -> shipped in HTTP body to be refused")
		}
	})

	t.Run("bare_separator_code_to_word_served_end_to_end", func(t *testing.T) {
		if !runCase(t,
			`{"user_id":"USR-4821"}`,
			`{"user_id":"alice"}`,
		) {
			t.Fatal("expected separator code USR-4821 -> alice in HTTP body to stay served")
		}
	})
}

func TestHTTPClockZonePin_LoginWallRejectedSoleOutsideNeverPoisonsAndMultiSurvivorCommits(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)
	const eventsURL = "http://registry.internal:8080/events"
	const otherURL = "http://registry.internal:8080/other"

	mkOutside := func(name, targetURL, auth, body string) *models.Mock {
		hdr := map[string]string{
			"Host":         "registry.internal:8080",
			"Content-Type": "application/json",
		}
		if auth != "" {
			hdr["Authorization"] = auth
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    targetURL,
					Header: hdr,
					Body:   body,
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

	t.Run("login_wall_rejected_sole_outside_candidate_never_poisons_pin", func(t *testing.T) {
		const aliceAuth = "Basic YWxpY2U6c2VjcmV0" // alice:secret
		const bobAuth = "Basic Ym9iOnNlY3JldA=="   // bob:secret

		// Sole candidate on /events belongs to alice and carries a +1h timestamp.
		// A second mock on /other registers bob's Basic auth on the same host so
		// LoginWallIndex rejects bob's call to /events after the outside clock
		// filter runs.
		mAlice := mkOutside("evt-alice-plus1h", eventsURL, aliceAuth, `{"service":"orders","created_at":"2026-12-25 11:00:00"}`)
		mBobOther := mkOutside("other-bob-kolkata", otherURL, bobAuth, `{"service":"orders","created_at":"2026-12-25 15:30:00"}`)

		db := &outsideClockNoiseTestDb{
			hourlyPerfClockNoExactDb: &hourlyPerfClockNoExactDb{
				bucketTestNoExactViewDb: &bucketTestNoExactViewDb{
					mockMemDb: &mockMemDb{},
				},
				appClock: now,
			},
			sessionMocks: []*models.Mock{mAlice, mBobOther},
			openTest:     "test-1",
		}
		h := &HTTP{Logger: zap.NewNop()}
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// Step 1: bob calls /events -> rejected by login wall. Must NOT pin (+4, 0).
		inRejected := mkHourlyPerfReq("POST", eventsURL, map[string]string{
			"Host":          "registry.internal:8080",
			"Content-Type":  "application/json",
			"Authorization": bobAuth,
		}, `{"service":"orders","created_at":"2026-12-26 10:00:05"}`)
		ok, matched, _, err := h.matchOf(cctx, inRejected, db, db, nil, nil, nil, false, false, false, false, false)
		if err != nil {
			t.Fatalf("rejected matchOf returned error: %v", err)
		}
		if ok && matched != nil {
			t.Fatalf("expected login-wall refusal on /events for bob, got %s", matched.Name)
		}
		if z1, z2, pinned := integrations.DynamicValOptions(db, time.Time{}).ClockZonePin.Pair(); pinned {
			t.Fatalf("login-wall-rejected sole outside candidate poisoned ClockZonePin to (%d, %d)", z1, z2)
		}

		// Step 2: bob calls /other with Kolkata->UTC -> must succeed and pin (22, 0).
		inReal := mkHourlyPerfReq("POST", otherURL, map[string]string{
			"Host":          "registry.internal:8080",
			"Content-Type":  "application/json",
			"Authorization": bobAuth,
		}, `{"service":"orders","created_at":"2026-12-26 10:00:05"}`)
		ok, matched, _, err = h.matchOf(cctx, inReal, db, db, nil, nil, nil, false, false, false, false, false)
		if err != nil {
			t.Fatalf("real matchOf returned error: %v", err)
		}
		if !ok || matched == nil || matched.Name != "other-bob-kolkata" {
			t.Fatalf("expected real Kolkata->UTC call on /other to match, got ok=%v matched=%v", ok, matched)
		}
		if z1, z2, pinned := integrations.DynamicValOptions(db, time.Time{}).ClockZonePin.Pair(); !pinned || z1 != 22 || z2 != 0 {
			t.Fatalf("ClockZonePin.Pair() = (%d, %d, %v), want (22, 0, true)", z1, z2, pinned)
		}
	})

	t.Run("multi_survivor_exact_outside_match_commits_winner_pin_after_claim", func(t *testing.T) {
		m1 := mkOutside("evt-ist-1", eventsURL, "", `{"service":"orders","created_at":"2026-12-25 15:30:00"}`)
		m2 := mkOutside("evt-ist-2", eventsURL, "", `{"service":"orders","created_at":"2026-12-25 15:30:00"}`)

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
		in := mkHourlyPerfReq("POST", eventsURL, map[string]string{
			"Host":         "registry.internal:8080",
			"Content-Type": "application/json",
		}, `{"service":"orders","created_at":"2026-12-26 10:00:05"}`)
		n := h.newStrictNoise(nil, nil, nil)
		liveDest := destination{host: "registry.internal:8080"}
		served, _, _, err := h.strictServeFitsMode(context.Background(), in, liveDest, []*models.Mock{m1, m2}, func(*models.Mock) bool { return false }, db, n, false, false)
		if err != nil {
			t.Fatalf("strictServeFitsMode returned error: %v", err)
		}
		if served == nil {
			t.Fatal("expected multi-survivor outside match to serve a mock")
		}
		if z1, z2, pinned := integrations.DynamicValOptions(db, time.Time{}).ClockZonePin.Pair(); !pinned || z1 != 22 || z2 != 0 {
			t.Fatalf("multi-survivor exact outside serve must commit winner pin (22, 0), got (%d, %d, %v)", z1, z2, pinned)
		}
	})
}

func TestHTTPOutsideClockDoor_HuntZonesAppZonePlainDateDSTAndQueryPin(t *testing.T) {
	mkOutside := func(name, method, targetURL, body string, recAt time.Time) *models.Mock {
		hdr := map[string]string{
			"Host": "svc.internal:8080",
		}
		if body != "" {
			hdr["Content-Type"] = "application/json"
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				HTTPReq: &models.HTTPReq{
					Method: models.Method(method),
					URL:    targetURL,
					Header: hdr,
					Body:   body,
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

	t.Run("hunt1_app_zone_la_plain_date_served_wrong_and_inbound_refused", func(t *testing.T) {
		laLoc, err := time.LoadLocation("America/Los_Angeles")
		if err != nil {
			t.Fatalf("LoadLocation(America/Los_Angeles): %v", err)
		}
		// 2026-12-23T00:30:00Z = 2026-12-22 16:30 PST; 2026-12-24T18:00:00Z = 2026-12-24 10:00 PST.
		recAt := time.Date(2026, 12, 23, 0, 30, 0, 0, time.UTC)
		now := time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC)
		const targetURL = "http://svc.internal:8080/rates"

		runCase := func(liveBody string, inboundVal string) bool {
			m := mkOutside("rates-la", "POST", targetURL, `{"businessDate":"2026-12-22"}`, recAt)
			var ks *dynamicval.KnownSet
			if inboundVal != "" {
				ks = dynamicval.NewKnownSet()
				ks.AddInbound(inboundVal)
				ks.Freeze()
			}
			db := &outsideClockOriginTestDb{
				hourlyPerfClockNoExactDb: &hourlyPerfClockNoExactDb{
					bucketTestNoExactViewDb: &bucketTestNoExactViewDb{mockMemDb: &mockMemDb{}},
					appClock:                now,
				},
				sessionMocks: []*models.Mock{m},
				openTest:     "test-1",
				inboundSet:   ks,
			}
			h := &HTTP{Logger: zap.NewNop()}
			in := mkHourlyPerfReq("POST", targetURL, map[string]string{
				"Host":         "svc.internal:8080",
				"Content-Type": "application/json",
			}, liveBody)
			ctx := learn.WithProcZone(context.Background(), learn.ProcZone{Loc: laLoc, Name: "America/Los_Angeles"})
			ok, matched, _, err := h.matchOf(ctx, in, db, db, nil, nil, nil, false, false, false, false, false)
			if err != nil {
				t.Fatalf("matchOf returned error: %v", err)
			}
			return ok && matched != nil
		}

		if !runCase(`{"businessDate":"2026-12-24"}`, "") {
			t.Fatal("expected LA app businessDate 2026-12-22 -> 2026-12-24 under UTC agent to be served")
		}
		if runCase(`{"businessDate":"2026-12-21"}`, "") {
			t.Fatal("expected wrong businessDate 2026-12-21 to stay refused")
		}
		if runCase(`{"businessDate":"2026-12-24"}`, "2026-12-24") {
			t.Fatal("expected inbound businessDate 2026-12-24 to stay refused")
		}
	})

	t.Run("hunt2_lone_expiresAt_and_from_across_ny_dst_served_wrong_expiry_refused", func(t *testing.T) {
		nyLoc, err := time.LoadLocation("America/New_York")
		if err != nil {
			t.Fatalf("LoadLocation(America/New_York): %v", err)
		}
		recAt := time.Date(2026, 10, 20, 13, 0, 7, 0, time.UTC)
		now := time.Date(2026, 12, 24, 14, 0, 9, 0, time.UTC)
		const targetURL = "http://svc.internal:8080/lease"

		runCase := func(recBody, liveBody string, withZone bool) bool {
			m := mkOutside("lease-ny", "POST", targetURL, recBody, recAt)
			db := &outsideClockNoiseTestDb{
				hourlyPerfClockNoExactDb: &hourlyPerfClockNoExactDb{
					bucketTestNoExactViewDb: &bucketTestNoExactViewDb{mockMemDb: &mockMemDb{}},
					appClock:                now,
				},
				sessionMocks: []*models.Mock{m},
				openTest:     "test-1",
			}
			h := &HTTP{Logger: zap.NewNop()}
			in := mkHourlyPerfReq("POST", targetURL, map[string]string{
				"Host":         "svc.internal:8080",
				"Content-Type": "application/json",
			}, liveBody)
			ctx := context.Background()
			if withZone {
				ctx = learn.WithProcZone(ctx, learn.ProcZone{Loc: nyLoc, Name: "America/New_York"})
			}
			ok, matched, _, err := h.matchOf(ctx, in, db, db, nil, nil, nil, false, false, false, false, false)
			if err != nil {
				t.Fatalf("matchOf returned error: %v", err)
			}
			return ok && matched != nil
		}

		if !runCase(`{"owner":"orders","expiresAt":"2026-10-20T10:00:07"}`, `{"owner":"orders","expiresAt":"2026-12-24T10:00:09"}`, false) {
			t.Fatal("expected lone expiresAt across NY EDT->EST DST without ProcZone to be served")
		}
		if !runCase(`{"owner":"orders","expiresAt":"2026-10-20T10:00:07"}`, `{"owner":"orders","expiresAt":"2026-12-24T10:00:09"}`, true) {
			t.Fatal("expected lone expiresAt across NY EDT->EST DST with ProcZone to be served")
		}
		if !runCase(`{"owner":"orders","from":"2026-10-19T09:00:07"}`, `{"owner":"orders","from":"2026-12-23T09:00:09"}`, false) {
			t.Fatal("expected lone from=now-24h across NY EDT->EST DST to be served")
		}
		if runCase(`{"owner":"orders","expiresAt":"2026-10-20T10:00:07"}`, `{"owner":"orders","expiresAt":"2026-12-24T11:00:09"}`, true) {
			t.Fatal("expected wrong expiry (+1h -> +2h) across NY EDT->EST DST with ProcZone to stay refused")
		}
	})

	t.Run("hunt3_query_timestamp_ist_to_utc_pins_and_lone_ist_since_served_without_pinning", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 14, 0, 7, 0, time.UTC)
		now := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)
		recTSURL := "http://svc.internal:8080/changes?timestamp=2026-12-24T19:30:07"
		liveTSURL := "http://svc.internal:8080/changes?timestamp=2026-12-26T10:00:05"
		recSinceURL := "http://svc.internal:8080/changes?since=2026-12-24T19:30:07"
		recSinceUSURL := "http://svc.internal:8080/changes?since=2026-12-24T09:00:07"
		liveSinceURL := "http://svc.internal:8080/changes?since=2026-12-26T10:00:05"

		// Unpinned lone IST->UTC ?since= (positive real-world offset + live now)
		// is answered without creating a pin.
		mSinceOnly := mkOutside("changes-since-only", "GET", recSinceURL, "", recAt)
		dbUnpinned := &outsideClockNoiseTestDb{
			hourlyPerfClockNoExactDb: &hourlyPerfClockNoExactDb{
				bucketTestNoExactViewDb: &bucketTestNoExactViewDb{mockMemDb: &mockMemDb{}},
				appClock:                now,
			},
			sessionMocks: []*models.Mock{mSinceOnly},
			openTest:     "test-1",
		}
		h := &HTTP{Logger: zap.NewNop()}
		inSince := mkHourlyPerfReq("GET", liveSinceURL, map[string]string{
			"Host": "svc.internal:8080",
		}, "")
		if ok, matched, _, err := h.matchOf(context.Background(), inSince, dbUnpinned, dbUnpinned, nil, nil, nil, false, false, false, false, false); err != nil || !ok || matched == nil {
			t.Fatalf("expected unpinned lone GET /changes?since= IST->UTC to be served, got ok=%v matched=%v err=%v", ok, matched, err)
		}
		if z1, z2, pinned := integrations.DynamicValOptions(dbUnpinned, time.Time{}).ClockZonePin.Pair(); pinned {
			t.Fatalf("lone GET /changes?since= IST->UTC must not pin ClockZonePin, got (%d, %d)", z1, z2)
		}

		// Unpinned lone US->UTC ?since= (negative offset) stays refused and never pins.
		mSinceUS := mkOutside("changes-since-us", "GET", recSinceUSURL, "", recAt)
		dbUnpinnedUS := &outsideClockNoiseTestDb{
			hourlyPerfClockNoExactDb: &hourlyPerfClockNoExactDb{
				bucketTestNoExactViewDb: &bucketTestNoExactViewDb{mockMemDb: &mockMemDb{}},
				appClock:                now,
			},
			sessionMocks: []*models.Mock{mSinceUS},
			openTest:     "test-1",
		}
		if ok, matched, _, err := h.matchOf(context.Background(), inSince, dbUnpinnedUS, dbUnpinnedUS, nil, nil, nil, false, false, false, false, false); err != nil || (ok && matched != nil) {
			t.Fatalf("expected unpinned lone GET /changes?since= US->UTC to be refused, got ok=%v matched=%v err=%v", ok, matched, err)
		}
		if z1, z2, pinned := integrations.DynamicValOptions(dbUnpinnedUS, time.Time{}).ClockZonePin.Pair(); pinned {
			t.Fatalf("refused US->UTC ?since= must not pin ClockZonePin, got (%d, %d)", z1, z2)
		}

		// ?timestamp= IST->UTC pins (22, 0), and subsequent ?since= uses that pin and passes.
		mTS := mkOutside("changes-ts-ist", "GET", recTSURL, "", recAt)
		mSince := mkOutside("changes-since-ist", "GET", recSinceURL, "", recAt)
		db := &outsideClockNoiseTestDb{
			hourlyPerfClockNoExactDb: &hourlyPerfClockNoExactDb{
				bucketTestNoExactViewDb: &bucketTestNoExactViewDb{mockMemDb: &mockMemDb{}},
				appClock:                now,
			},
			sessionMocks: []*models.Mock{mTS, mSince},
			openTest:     "test-1",
		}
		inTS := mkHourlyPerfReq("GET", liveTSURL, map[string]string{
			"Host": "svc.internal:8080",
		}, "")
		ok, matched, _, err := h.matchOf(context.Background(), inTS, db, db, nil, nil, nil, false, false, false, false, false)
		if err != nil {
			t.Fatalf("matchOf returned error: %v", err)
		}
		if !ok || matched == nil {
			t.Fatal("expected GET /changes?timestamp= IST->UTC to be served")
		}
		if z1, z2, pinned := integrations.DynamicValOptions(db, time.Time{}).ClockZonePin.Pair(); !pinned || z1 != 22 || z2 != 0 {
			t.Fatalf("ClockZonePin.Pair() = (%d, %d, %v), want (22, 0, true)", z1, z2, pinned)
		}
		ok2, matched2, _, err := h.matchOf(context.Background(), inSince, db, db, nil, nil, nil, false, false, false, false, false)
		if err != nil {
			t.Fatalf("matchOf (?since= under pin) returned error: %v", err)
		}
		if !ok2 || matched2 == nil {
			t.Fatal("expected GET /changes?since= IST->UTC under existing pin to be served")
		}
	})

	t.Run("hunt4_ist_to_nyc_ordinary_requestTime_served_and_pins", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 14, 0, 7, 0, time.UTC)
		now := time.Date(2026, 12, 26, 15, 0, 5, 0, time.UTC)
		const targetURL = "http://svc.internal:8080/audit"

		m := mkOutside("audit-ist", "POST", targetURL, `{"event":"ready","requestTime":"2026-12-24T19:30:07"}`, recAt)
		db := &outsideClockNoiseTestDb{
			hourlyPerfClockNoExactDb: &hourlyPerfClockNoExactDb{
				bucketTestNoExactViewDb: &bucketTestNoExactViewDb{mockMemDb: &mockMemDb{}},
				appClock:                now,
			},
			sessionMocks: []*models.Mock{m},
			openTest:     "test-1",
		}
		h := &HTTP{Logger: zap.NewNop()}
		in := mkHourlyPerfReq("POST", targetURL, map[string]string{
			"Host":         "svc.internal:8080",
			"Content-Type": "application/json",
		}, `{"event":"ready","requestTime":"2026-12-26T10:00:05"}`)
		ok, matched, _, err := h.matchOf(context.Background(), in, db, db, nil, nil, nil, false, false, false, false, false)
		if err != nil {
			t.Fatalf("matchOf returned error: %v", err)
		}
		if !ok || matched == nil {
			t.Fatal("expected IST->NYC POST /audit requestTime to be served")
		}
		if z1, z2, pinned := integrations.DynamicValOptions(db, time.Time{}).ClockZonePin.Pair(); !pinned || z1 != 22 || z2 != -20 {
			t.Fatalf("ClockZonePin.Pair() = (%d, %d, %v), want (22, -20, true)", z1, z2, pinned)
		}
	})
}

func TestHTTPOutsideClockDoor_EurekaLastDirtyTimestampQueryServed(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 10, 0, 7, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)
	recDirty := strconv.FormatInt(recAt.Add(-24*time.Hour).UnixMilli(), 10)
	liveDirty := strconv.FormatInt(now.Add(-5*time.Minute).UnixMilli(), 10)
	recURL := "http://eureka.internal:8761/eureka/apps/ORDERS/h:orders:8080?status=UP&lastDirtyTimestamp=" + recDirty
	liveURL := "http://eureka.internal:8761/eureka/apps/ORDERS/h:orders:8080?status=UP&lastDirtyTimestamp=" + liveDirty

	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    "eureka-heartbeat-outside",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: recAt,
			HTTPReq: &models.HTTPReq{
				Method: models.Method("PUT"),
				URL:    recURL,
				Header: map[string]string{"Host": "eureka.internal:8761"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
			},
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimeSession,
		},
	}
	db := &outsideClockNoiseTestDb{
		hourlyPerfClockNoExactDb: &hourlyPerfClockNoExactDb{
			bucketTestNoExactViewDb: &bucketTestNoExactViewDb{mockMemDb: &mockMemDb{}},
			appClock:                now,
		},
		sessionMocks: []*models.Mock{m},
		openTest:     "test-1",
	}
	h := &HTTP{Logger: zap.NewNop()}
	in := mkHourlyPerfReq("PUT", liveURL, map[string]string{"Host": "eureka.internal:8761"}, "")
	n := h.newStrictNoise(nil, nil, nil)
	if outsideToInsideClockMismatch(context.Background(), in, m, func(*models.Mock) bool { return false }, db, n) {
		t.Fatal("outsideToInsideClockMismatch must excuse Eureka lastDirtyTimestamp process-start query param")
	}
	ok, matched, _, err := h.matchOf(context.Background(), in, db, db, nil, nil, nil, false, false, false, false, false)
	if err != nil {
		t.Fatalf("matchOf returned error: %v", err)
	}
	if !ok || matched == nil {
		t.Fatal("expected Eureka heartbeat PUT with differing lastDirtyTimestamp query param to be served")
	}
}

func TestHTTPOutsideClockDoor_UTCProcZoneInCodeNYDSTFallback(t *testing.T) {
	nyLoc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("LoadLocation(America/New_York): %v", err)
	}
	recAt := time.Date(2026, 10, 20, 13, 0, 7, 0, time.UTC)
	now := time.Date(2026, 12, 24, 14, 0, 9, 0, time.UTC)
	const pollURL = "http://svc.internal:8080/poll"
	const leaseURL = "http://svc.internal:8080/lease"

	runCase := func(targetURL, contentType, recBody, liveBody string, recT, liveT time.Time, loc *time.Location, locName string) bool {
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    "dst-outside-mock",
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: recT,
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    targetURL,
					Header: map[string]string{
						"Host":         "svc.internal:8080",
						"Content-Type": contentType,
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
				bucketTestNoExactViewDb: &bucketTestNoExactViewDb{mockMemDb: &mockMemDb{}},
				appClock:                liveT,
			},
			sessionMocks: []*models.Mock{m},
			openTest:     "test-1",
		}
		h := &HTTP{Logger: zap.NewNop()}
		in := mkHourlyPerfReq("POST", targetURL, map[string]string{
			"Host":         "svc.internal:8080",
			"Content-Type": contentType,
		}, liveBody)
		ctx := context.Background()
		if loc != nil {
			ctx = learn.WithProcZone(ctx, learn.ProcZone{Loc: loc, Name: locName})
		}
		ok, matched, _, err := h.matchOf(ctx, in, db, db, nil, nil, nil, false, false, false, false, false)
		if err != nil {
			t.Fatalf("matchOf returned error: %v", err)
		}
		return ok && matched != nil
	}

	t.Run("form_body_since_limit_with_utc_proc_zone_served", func(t *testing.T) {
		if !runCase(
			pollURL, "application/x-www-form-urlencoded",
			"since=2026-10-20T09%3A00%3A07&limit=50",
			"since=2026-12-24T09%3A00%3A09&limit=50",
			recAt, now, time.UTC, "UTC",
		) {
			t.Fatal("expected form body since+limit across NY DST with UTC ProcZone to be served")
		}
	})

	t.Run("lone_expiresAt_and_from_with_utc_proc_zone_served_and_wrong_expiry_refused", func(t *testing.T) {
		if !runCase(
			leaseURL, "application/json",
			`{"owner":"orders","expiresAt":"2026-10-20T10:00:07"}`,
			`{"owner":"orders","expiresAt":"2026-12-24T10:00:09"}`,
			recAt, now, time.UTC, "UTC",
		) {
			t.Fatal("expected lone expiresAt (+1h) across NY DST with UTC ProcZone to be served")
		}
		if !runCase(
			leaseURL, "application/json",
			`{"owner":"orders","from":"2026-10-19T09:00:07"}`,
			`{"owner":"orders","from":"2026-12-23T09:00:09"}`,
			recAt, now, time.UTC, "UTC",
		) {
			t.Fatal("expected lone from=now-24h across NY DST with UTC ProcZone to be served")
		}
		if runCase(
			leaseURL, "application/json",
			`{"owner":"orders","expiresAt":"2026-10-20T10:00:07"}`,
			`{"owner":"orders","expiresAt":"2026-12-24T11:00:09"}`,
			recAt, now, nyLoc, "America/New_York",
		) {
			t.Fatal("expected wrong expiry (+1h -> +2h) across NY DST with NY ProcZone to stay refused")
		}
		feb := time.Date(2026, 2, 20, 14, 0, 7, 0, time.UTC)
		jun := time.Date(2026, 6, 20, 13, 0, 9, 0, time.UTC)
		if runCase(
			leaseURL, "application/json",
			`{"owner":"orders","expiresAt":"2026-02-20T10:00:07"}`,
			`{"owner":"orders","expiresAt":"2026-06-20T11:00:09"}`,
			feb, jun, time.UTC, "UTC",
		) {
			t.Fatal("expected wrong expiry (+1h -> +2h) across NY spring-forward with UTC ProcZone to stay refused")
		}
		jan := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)
		jul := time.Date(2026, 7, 15, 10, 0, 5, 0, time.UTC)
		if runCase(
			leaseURL, "application/json",
			`{"owner":"orders","expiresAt":"2026-01-15T11:00:00"}`,
			`{"owner":"orders","expiresAt":"2026-07-15T12:00:05"}`,
			jan, jul, time.UTC, "UTC",
		) {
			t.Fatal("expected wrong UTC expiry (+1h -> +2h) across Jan->Jul with UTC ProcZone to stay refused")
		}
	})
}

func TestHTTPOutsideClockDoor_LookBackAndLookAheadWindowsRefused(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 3, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)
	const metricsURL = "http://svc.internal:8080/metrics"
	const remindersURL = "http://svc.internal:8080/reminders"

	mkMock := func(name, targetURL, body, respBody string, lifetime models.Lifetime) *models.Mock {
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
						"Host":         "svc.internal:8080",
						"Content-Type": "application/json",
					},
					Body: body,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       respBody,
				},
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:   lifetime,
				IsFiltered: lifetime == models.LifetimePerTest,
			},
		}
	}

	utcCtx := learn.WithProcZone(context.Background(), learn.ProcZone{Loc: time.UTC, Name: "UTC"})

	t.Run("from_1h_to_2h_refused", func(t *testing.T) {
		m := mkMock("metrics-1h", metricsURL, `{"from":"2026-12-24T09:00:02"}`, `{"window":"1h"}`, models.LifetimeSession)
		for _, tc := range []struct {
			name string
			ctx  context.Context
		}{
			{"with_utc_proc_zone", utcCtx},
			{"with_nil_proc_zone", context.Background()},
		} {
			db := &outsideClockNoiseTestDb{
				hourlyPerfClockNoExactDb: &hourlyPerfClockNoExactDb{
					bucketTestNoExactViewDb: &bucketTestNoExactViewDb{mockMemDb: &mockMemDb{}},
					appClock:                now,
				},
				sessionMocks: []*models.Mock{m},
				openTest:     "test-1",
			}
			h := &HTTP{Logger: zap.NewNop()}
			in := mkHourlyPerfReq("POST", metricsURL, map[string]string{
				"Host":         "svc.internal:8080",
				"Content-Type": "application/json",
			}, `{"from":"2026-12-26T08:00:04"}`)
			ok, matched, _, err := h.matchOf(tc.ctx, in, db, db, nil, nil, nil, false, false, false, false, false)
			if err != nil {
				t.Fatalf("%s: matchOf returned error: %v", tc.name, err)
			}
			if ok && matched != nil {
				t.Fatalf("%s: expected from 1h->2h to be refused, got %s", tc.name, matched.Name)
			}
		}
	})

	t.Run("remindAt_plus_1h_to_plus_2h_refused", func(t *testing.T) {
		m := mkMock("remind-1h", remindersURL, `{"remindAt":"2026-12-24T11:00:03"}`, `{"offset":"+1h"}`, models.LifetimeSession)
		for _, tc := range []struct {
			name string
			ctx  context.Context
		}{
			{"with_utc_proc_zone", utcCtx},
			{"with_nil_proc_zone", context.Background()},
		} {
			db := &outsideClockNoiseTestDb{
				hourlyPerfClockNoExactDb: &hourlyPerfClockNoExactDb{
					bucketTestNoExactViewDb: &bucketTestNoExactViewDb{mockMemDb: &mockMemDb{}},
					appClock:                now,
				},
				sessionMocks: []*models.Mock{m},
				openTest:     "test-1",
			}
			h := &HTTP{Logger: zap.NewNop()}
			in := mkHourlyPerfReq("POST", remindersURL, map[string]string{
				"Host":         "svc.internal:8080",
				"Content-Type": "application/json",
			}, `{"remindAt":"2026-12-26T12:00:05"}`)
			ok, matched, _, err := h.matchOf(tc.ctx, in, db, db, nil, nil, nil, false, false, false, false, false)
			if err != nil {
				t.Fatalf("%s: matchOf returned error: %v", tc.name, err)
			}
			if ok && matched != nil {
				t.Fatalf("%s: expected remindAt +1h->+2h to be refused, got %s", tc.name, matched.Name)
			}
		}
	})

	t.Run("three_startup_windows_1h_6h_12h_picks_exact_6h_first", func(t *testing.T) {
		m1h := mkMock("win-1h", metricsURL, `{"from":"2026-12-24T09:00:03"}`, `{"window":"1h"}`, models.LifetimeSession)
		m6h := mkMock("win-6h", metricsURL, `{"from":"2026-12-24T04:00:03"}`, `{"window":"6h"}`, models.LifetimeSession)
		m12h := mkMock("win-12h", metricsURL, `{"from":"2026-12-23T22:00:03"}`, `{"window":"12h"}`, models.LifetimeSession)
		db := &outsideClockNoiseTestDb{
			hourlyPerfClockNoExactDb: &hourlyPerfClockNoExactDb{
				bucketTestNoExactViewDb: &bucketTestNoExactViewDb{mockMemDb: &mockMemDb{}},
				appClock:                now,
			},
			sessionMocks: []*models.Mock{m1h, m6h, m12h},
			openTest:     "test-1",
		}
		h := &HTTP{Logger: zap.NewNop()}
		in6h := mkHourlyPerfReq("POST", metricsURL, map[string]string{
			"Host":         "svc.internal:8080",
			"Content-Type": "application/json",
		}, `{"from":"2026-12-26T04:00:05"}`)
		ok, matched, _, err := h.matchOf(utcCtx, in6h, db, db, nil, nil, nil, false, false, false, false, false)
		if err != nil {
			t.Fatalf("matchOf returned error: %v", err)
		}
		if !ok || matched == nil || matched.Name != "win-6h" {
			got := "<nil>"
			if matched != nil {
				got = matched.Name
			}
			t.Fatalf("expected 6h live request to pick win-6h (not win-1h), got ok=%v matched=%s", ok, got)
		}
	})

	t.Run("two_parallel_own_calls_1h_6h_reordered_6h_1h_each_gets_own", func(t *testing.T) {
		m1h := mkMock("own-1h", metricsURL, `{"from":"2026-12-24T09:00:03"}`, `{"window":"1h"}`, models.LifetimePerTest)
		m6h := mkMock("own-6h", metricsURL, `{"from":"2026-12-24T04:00:03"}`, `{"window":"6h"}`, models.LifetimePerTest)
		db := &outsideClockNoiseTestDb{
			hourlyPerfClockNoExactDb: &hourlyPerfClockNoExactDb{
				bucketTestNoExactViewDb: &bucketTestNoExactViewDb{
					mockMemDb: &mockMemDb{mocks: []*models.Mock{m1h, m6h}},
				},
				appClock: now,
			},
			openTest: "test-1",
		}
		h := &HTTP{Logger: zap.NewNop()}
		in6h := mkHourlyPerfReq("POST", metricsURL, map[string]string{
			"Host":         "svc.internal:8080",
			"Content-Type": "application/json",
		}, `{"from":"2026-12-26T04:00:05"}`)
		ok1, matched1, _, err := h.matchOf(utcCtx, in6h, db, db, nil, nil, nil, false, false, false, false, false)
		if err != nil {
			t.Fatalf("call 1 (6h) matchOf returned error: %v", err)
		}
		if !ok1 || matched1 == nil || matched1.Name != "own-6h" {
			got := "<nil>"
			if matched1 != nil {
				got = matched1.Name
			}
			t.Fatalf("call 1 (6h): want own-6h, got ok=%v matched=%s", ok1, got)
		}

		in1h := mkHourlyPerfReq("POST", metricsURL, map[string]string{
			"Host":         "svc.internal:8080",
			"Content-Type": "application/json",
		}, `{"from":"2026-12-26T09:00:05"}`)
		ok2, matched2, _, err := h.matchOf(utcCtx, in1h, db, db, nil, nil, nil, false, false, false, false, false)
		if err != nil {
			t.Fatalf("call 2 (1h) matchOf returned error: %v", err)
		}
		if !ok2 || matched2 == nil || matched2.Name != "own-1h" {
			got := "<nil>"
			if matched2 != nil {
				got = matched2.Name
			}
			t.Fatalf("call 2 (1h): want own-1h, got ok=%v matched=%s", ok2, got)
		}
	})
}

func TestHTTPOutsideClockDoor_WindowEndingNowAndQuerySinceRefused(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 17, 3, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 17, 5, 0, time.UTC)
	const metricsURL = "http://svc.internal:8080/metrics"
	const leaseURL = "http://svc.internal:8080/lease"
	const eventsURL = "http://svc.internal:8080/events"

	mkOutside := func(name, method, targetURL, body string) *models.Mock {
		hdr := map[string]string{"Host": "svc.internal:8080"}
		if body != "" {
			hdr["Content-Type"] = "application/json"
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				HTTPReq: &models.HTTPReq{
					Method: models.Method(method),
					URL:    targetURL,
					Header: hdr,
					Body:   body,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       `{"ok":true}`,
				},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		}
	}

	utcCtx := learn.WithProcZone(context.Background(), learn.ProcZone{Loc: time.UTC, Name: "UTC"})

	t.Run("json_start_end_ending_now_refused_and_followon_expiry_refused", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			ctx  context.Context
		}{
			{"utc_proc_zone", utcCtx},
			{"nil_proc_zone", context.Background()},
		} {
			mWin := mkOutside("win-prev-hour", "POST", metricsURL, `{"start":"2026-12-24T08:17:02","end":"2026-12-24T09:17:02"}`)
			mExp := mkOutside("lease-1h", "POST", leaseURL, `{"owner":"orders","expiresAt":"2026-12-24T11:17:03"}`)
			db := &outsideClockNoiseTestDb{
				hourlyPerfClockNoExactDb: &hourlyPerfClockNoExactDb{
					bucketTestNoExactViewDb: &bucketTestNoExactViewDb{mockMemDb: &mockMemDb{}},
					appClock:                now,
				},
				sessionMocks: []*models.Mock{mWin, mExp},
				openTest:     "test-1",
			}
			h := &HTTP{Logger: zap.NewNop()}
			inWin := mkHourlyPerfReq("POST", metricsURL, map[string]string{
				"Host":         "svc.internal:8080",
				"Content-Type": "application/json",
			}, `{"start":"2026-12-26T09:17:04","end":"2026-12-26T10:17:04"}`)
			ok, matched, _, err := h.matchOf(tc.ctx, inWin, db, db, nil, nil, nil, false, false, false, false, false)
			if err != nil {
				t.Fatalf("%s: matchOf error: %v", tc.name, err)
			}
			if ok && matched != nil {
				t.Fatalf("%s: expected previous-hour -> last-hour JSON window to be refused, got %s", tc.name, matched.Name)
			}
			if z1, z2, pinned := integrations.DynamicValOptions(db, time.Time{}).ClockZonePin.Pair(); pinned {
				t.Fatalf("%s: refused JSON window must not pin ClockZonePin, got (%d, %d)", tc.name, z1, z2)
			}

			// Follow-on expiresAt (+1h -> +2h) must stay refused on the same db.
			inExp := mkHourlyPerfReq("POST", leaseURL, map[string]string{
				"Host":         "svc.internal:8080",
				"Content-Type": "application/json",
			}, `{"owner":"orders","expiresAt":"2026-12-26T12:17:05"}`)
			okExp, matchedExp, _, err := h.matchOf(tc.ctx, inExp, db, db, nil, nil, nil, false, false, false, false, false)
			if err != nil {
				t.Fatalf("%s: follow-on expiry matchOf error: %v", tc.name, err)
			}
			if okExp && matchedExp != nil {
				t.Fatalf("%s: follow-on expiresAt +1h->+2h must stay refused, got %s", tc.name, matchedExp.Name)
			}
		}
	})

	t.Run("query_from_to_and_lone_since_1h_to_now_refused", func(t *testing.T) {
		mRange := mkOutside("q-range", "GET", "http://svc.internal:8080/metrics?from=2026-12-24T08:17:02&to=2026-12-24T09:17:02", "")
		mSince := mkOutside("q-since", "GET", "http://svc.internal:8080/changes?since=2026-12-24T09:17:02", "")
		db := &outsideClockNoiseTestDb{
			hourlyPerfClockNoExactDb: &hourlyPerfClockNoExactDb{
				bucketTestNoExactViewDb: &bucketTestNoExactViewDb{mockMemDb: &mockMemDb{}},
				appClock:                now,
			},
			sessionMocks: []*models.Mock{mRange, mSince},
			openTest:     "test-1",
		}
		h := &HTTP{Logger: zap.NewNop()}
		inRange := mkHourlyPerfReq("GET", "http://svc.internal:8080/metrics?from=2026-12-26T09:17:04&to=2026-12-26T10:17:04", map[string]string{"Host": "svc.internal:8080"}, "")
		if ok, m, _, err := h.matchOf(utcCtx, inRange, db, db, nil, nil, nil, false, false, false, false, false); err != nil || (ok && m != nil) {
			t.Fatalf("expected GET ?from=&to= previous-hour -> last-hour to be refused, got ok=%v m=%v err=%v", ok, m, err)
		}
		inSince := mkHourlyPerfReq("GET", "http://svc.internal:8080/changes?since=2026-12-26T10:17:04", map[string]string{"Host": "svc.internal:8080"}, "")
		if ok, m, _, err := h.matchOf(utcCtx, inSince, db, db, nil, nil, nil, false, false, false, false, false); err != nil || (ok && m != nil) {
			t.Fatalf("expected GET ?since= 1h->now to be refused, got ok=%v m=%v err=%v", ok, m, err)
		}
		if z1, z2, pinned := integrations.DynamicValOptions(db, time.Time{}).ClockZonePin.Pair(); pinned {
			t.Fatalf("refused query windows must not pin ClockZonePin, got (%d, %d)", z1, z2)
		}
	})

	t.Run("positive_control_existing_pin_allows_query_since_and_window", func(t *testing.T) {
		mCreate := mkOutside("evt-ist", "POST", eventsURL, `{"created_at":"2026-12-24T15:47:03"}`)
		mSince := mkOutside("q-since-ist", "GET", "http://svc.internal:8080/changes?since=2026-12-24T15:47:03", "")
		db := &outsideClockNoiseTestDb{
			hourlyPerfClockNoExactDb: &hourlyPerfClockNoExactDb{
				bucketTestNoExactViewDb: &bucketTestNoExactViewDb{mockMemDb: &mockMemDb{}},
				appClock:                now,
			},
			sessionMocks: []*models.Mock{mCreate, mSince},
			openTest:     "test-1",
		}
		h := &HTTP{Logger: zap.NewNop()}
		inCreate := mkHourlyPerfReq("POST", eventsURL, map[string]string{
			"Host":         "svc.internal:8080",
			"Content-Type": "application/json",
		}, `{"created_at":"2026-12-26T10:17:05"}`)
		if ok, m, _, err := h.matchOf(utcCtx, inCreate, db, db, nil, nil, nil, false, false, false, false, false); err != nil || !ok || m == nil {
			t.Fatalf("expected POST /events created_at IST->UTC to serve and pin, got ok=%v m=%v err=%v", ok, m, err)
		}
		if z1, z2, pinned := integrations.DynamicValOptions(db, time.Time{}).ClockZonePin.Pair(); !pinned || z1 != 22 || z2 != 0 {
			t.Fatalf("pin.Pair() = (%d, %d, %v), want (22, 0, true)", z1, z2, pinned)
		}
		inSince := mkHourlyPerfReq("GET", "http://svc.internal:8080/changes?since=2026-12-26T10:17:05", map[string]string{"Host": "svc.internal:8080"}, "")
		if ok, m, _, err := h.matchOf(utcCtx, inSince, db, db, nil, nil, nil, false, false, false, false, false); err != nil || !ok || m == nil {
			t.Fatalf("expected GET ?since= under existing IST->UTC pin to be served, got ok=%v m=%v err=%v", ok, m, err)
		}
	})
}
