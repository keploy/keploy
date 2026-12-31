package http_test

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func makePlainTextPublishMock(name, body, respBody string, ts time.Time, perTest bool) *models.Mock {
	m := &models.Mock{
		Name: name,
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":      "HTTP_CLIENT",
				"operation": http.MethodPost,
			},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method(http.MethodPost),
				URL:        "http://127.0.0.1:9099/publish",
				ProtoMajor: 1,
				ProtoMinor: 1,
				Header: map[string]string{
					"Host":         "127.0.0.1:9099",
					"Content-Type": "text/plain",
				},
				Body: body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode:    http.StatusOK,
				StatusMessage: "OK",
				ProtoMajor:    1,
				ProtoMinor:    1,
				Header: map[string]string{
					"Content-Type":   "text/plain",
					"Content-Length": strconv.Itoa(len(respBody)),
				},
				Body: respBody,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(2 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered:      perTest,
			LifetimeDerived: true,
		},
	}
	if perTest {
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
	} else {
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
	}
	return m
}

// TestHTTP_0944_PlainTextBody_RefusesWordDiffAllowsFormatDynamic proves that
// plain-text HTTP request bodies never get an "unclear" free pass: differing
// or added words ("after 1" -> "after 1-changed") are refused in BOTH modes
// (KEPLOY_PROVEN unset and =1), while tokens whose format proves self-change
// (UUID, date, measured duration, <=4-digit number) via the shared judge are
// served.
func TestHTTP_0944_PlainTextBody_RefusesWordDiffAllowsFormatDynamic(t *testing.T) {
	recAt := time.Date(2026, 7, 7, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

	cases := []struct {
		name     string
		recBody  string
		liveBody string
		wantCode int
	}{
		{
			name:     "after_1_changed_word_refused",
			recBody:  "after 1",
			liveBody: "after 1-changed",
			wantCode: http.StatusBadGateway,
		},
		{
			name:     "after_1_added_word_refused",
			recBody:  "after 1",
			liveBody: "after 1 extra",
			wantCode: http.StatusBadGateway,
		},
		{
			name:     "single_word_changed_refused",
			recBody:  "shutdown",
			liveBody: "shutdown-changed",
			wantCode: http.StatusBadGateway,
		},
		{
			name:     "only_date_differs_served",
			recBody:  "report 2026-07-07 ready",
			liveBody: "report 2026-12-29 ready",
			wantCode: http.StatusOK,
		},
		{
			name:     "only_uuid_differs_served",
			recBody:  "job a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d",
			liveBody: "job 9f8e7d6c-5b4a-4321-9876-543210fedcba",
			wantCode: http.StatusOK,
		},
		{
			name:     "only_short_number_differs_served",
			recBody:  "attempt 1 ok",
			liveBody: "attempt 42 ok",
			wantCode: http.StatusOK,
		},
		{
			name:     "only_measured_duration_differs_served",
			recBody:  "elapsed 12ms ok",
			liveBody: "elapsed 45ms ok",
			wantCode: http.StatusOK,
		},
	}

	for _, proven := range []bool{false, true} {
		mode := "proven_unset"
		if proven {
			mode = "proven_1"
		}
		t.Run(mode, func(t *testing.T) {
			provenswitch.Pin(proven)
			t.Cleanup(provenswitch.Unpin)

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					own := makePlainTextPublishMock("mock-own-0", tc.recBody, "ok "+tc.recBody+"\n", recAt.Add(25*time.Second), true)
					mm := proxy.NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
					mm.ResetForReplaySession()
					mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
					mm.SeedRecordedWindows([]models.TestWindow{
						{TestCase: "e-wait-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
					})
					mm.SetMocksWithWindow([]*models.Mock{own}, nil, recAt.Add(20*time.Second), recAt.Add(40*time.Second))
					mm.ServeExactTest("e-wait-1", []*models.Mock{own})

					h := httpparser.New(zap.NewNop())
					code, respBody, _ := sendPlainTextPublishHTTP(t, h, mm, "http://127.0.0.1:9099/publish", tc.liveBody)
					if code != tc.wantCode {
						t.Fatalf("%s/%s: got code=%d resp=%q, want %d", mode, tc.name, code, respBody, tc.wantCode)
					}
				})
			}
		})
	}
}

// TestHTTP_0944_ProvenOutside_ChangedShutdownAndStartupRefused proves that
// under KEPLOY_PROVEN=1, changed HTTP calls made outside every test (startup
// before the first test and shutdown after the last test) stay under exact
// matching and are refused rather than served by laxPasses or outside second
// look, while identical recorded calls are still served.
func TestHTTP_0944_ProvenOutside_ChangedShutdownAndStartupRefused(t *testing.T) {
	provenswitch.Pin(true)
	t.Cleanup(provenswitch.Unpin)

	recAt := time.Date(2026, 7, 7, 10, 0, 0, 0, time.UTC)

	t.Run("startup_before_first_test", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			liveBody string
			wantCode int
		}{
			{name: "exact_served", liveBody: "startup", wantCode: http.StatusOK},
			{name: "changed_refused", liveBody: "startup-changed", wantCode: http.StatusBadGateway},
		} {
			t.Run(tc.name, func(t *testing.T) {
				startupMock := makePlainTextPublishMock("mock-startup-0", "startup", "ok startup\n", recAt.Add(5*time.Second), false)
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.ResetForReplaySession()
				mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "c-ping-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(30 * time.Second)},
				})
				mm.SetMocksWithWindow(nil, []*models.Mock{startupMock}, models.BaseTime, recAt.Add(15*time.Second))
				mm.ServeExactWorker([]string{startupMock.Name})
				mm.ServeExactPool("", []string{startupMock.Name})

				h := httpparser.New(zap.NewNop())
				code, respBody, _ := sendPlainTextPublishHTTP(t, h, mm, "http://127.0.0.1:9099/publish", tc.liveBody)
				if code != tc.wantCode {
					t.Fatalf("startup/%s: got code=%d resp=%q, want %d", tc.name, code, respBody, tc.wantCode)
				}
			})
		}
	})

	t.Run("shutdown_after_last_test", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			liveBody string
			wantCode int
		}{
			{name: "exact_served", liveBody: "shutdown", wantCode: http.StatusOK},
			{name: "changed_refused", liveBody: "shutdown-changed", wantCode: http.StatusBadGateway},
		} {
			t.Run(tc.name, func(t *testing.T) {
				shutMock := makePlainTextPublishMock("mock-shutdown-0", "shutdown", "ok shutdown\n", recAt.Add(45*time.Second), false)
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.ResetForReplaySession()
				mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "c-ping-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(30 * time.Second)},
				})
				mm.SetMocksWithWindow(nil, []*models.Mock{shutMock}, models.BaseTime, recAt.Add(60*time.Second))
				mm.ServeExactWorker([]string{shutMock.Name})
				mm.ServeExactTest("c-ping-1", nil)
				mm.ServeExactPool("after-c-ping-1", []string{shutMock.Name})

				h := httpparser.New(zap.NewNop())
				code, respBody, _ := sendPlainTextPublishHTTP(t, h, mm, "http://127.0.0.1:9099/publish", tc.liveBody)
				if code != tc.wantCode {
					t.Fatalf("shutdown/%s: got code=%d resp=%q, want %d", tc.name, code, respBody, tc.wantCode)
				}
			})
		}
	})
}

// TestHTTP_0952_ReleaseModeUnset_Checks7_9_13 proves release-mode (KEPLOY_PROVEN
// unset) parity with the released version on fire-and-forget outside-test publishes:
//   - check 7 (changed shutdown publish after last test): refused (502)
//   - check 9 (bg changed shutdown publish after last test): refused (502)
//   - check 13 (changed startup publish before first test): answered (200)
func TestHTTP_0952_ReleaseModeUnset_Checks7_9_13(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	recAt := time.Date(2026, 7, 7, 10, 0, 0, 0, time.UTC)

	t.Run("check7_shutdown_changed_refused_502", func(t *testing.T) {
		shutMock := makePlainTextPublishMock("mock-shutdown-0", "shutdown", "ok shutdown\n", recAt.Add(45*time.Second), false)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "c-ping-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(30 * time.Second)},
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{shutMock}, models.BaseTime, recAt.Add(60*time.Second))
		mm.ServeExactWorker([]string{shutMock.Name})
		mm.ServeExactTest("c-ping-1", nil)
		mm.ServeExactPool("after-c-ping-1", []string{shutMock.Name})

		h := httpparser.New(zap.NewNop())
		code, respBody, _ := sendPlainTextPublishHTTP(t, h, mm, "http://127.0.0.1:9099/publish", "shutdown-changed")
		if code != http.StatusBadGateway {
			t.Fatalf("release check 7 shutdown-changed: got code=%d resp=%q, want 502", code, respBody)
		}
	})

	t.Run("check9_bg_shutdown_changed_refused_502", func(t *testing.T) {
		shutMock := makePlainTextPublishMock("mock-shutdown-bg-0", "shutdown", "ok shutdown\n", recAt.Add(45*time.Second), false)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "c-ping-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(30 * time.Second)},
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{shutMock}, models.BaseTime, recAt.Add(60*time.Second))
		mm.ServeExactWorker([]string{shutMock.Name})
		mm.ServeExactTest("c-ping-1", nil)
		mm.ServeExactPool("after-c-ping-1-bg", []string{shutMock.Name})

		h := httpparser.New(zap.NewNop())
		code, respBody, _ := sendPlainTextPublishHTTP(t, h, mm, "http://127.0.0.1:9099/publish", "shutdown-changed")
		if code != http.StatusBadGateway {
			t.Fatalf("release check 9 bg shutdown-changed: got code=%d resp=%q, want 502", code, respBody)
		}
	})

	t.Run("check13_startup_changed_answered_200", func(t *testing.T) {
		startupMock := makePlainTextPublishMock("mock-startup-0", "startup", "ok startup\n", recAt.Add(5*time.Second), false)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "c-ping-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(30 * time.Second)},
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{startupMock}, models.BaseTime, recAt.Add(15*time.Second))
		mm.ServeExactWorker([]string{startupMock.Name})
		mm.ServeExactPool("", []string{startupMock.Name})

		h := httpparser.New(zap.NewNop())
		code, respBody, _ := sendPlainTextPublishHTTP(t, h, mm, "http://127.0.0.1:9099/publish", "startup-changed")
		if code != http.StatusOK {
			t.Fatalf("release check 13 startup-changed: got code=%d resp=%q, want 200", code, respBody)
		}
	})
}

func sendPlainTextPublishHTTP(t *testing.T, h integrations.Integrations, mm *proxy.MockManager, rawURL, body string) (int, string, error) {
	t.Helper()
	code, _, respBody := sendRealDoorHTTPWithHeaders(t, h, mm, http.MethodPost, rawURL, body, map[string]string{"Content-Type": "text/plain"})
	return code, respBody, nil
}
