package http

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type outsideClockNoiseTestDb struct {
	*hourlyPerfClockNoExactDb
	sessionMocks []*models.Mock
	openTest     string
}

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
