package http_test

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestHTTPOutsideClockDoor_StartupWorkerLookbackAndStartTimeISTToUTC(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 14, 0, 7, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)
	winStart := recAt.Add(time.Minute)
	winEnd := recAt.Add(time.Hour)

	mkWorkerMock := func(name, method, rawURL, reqBody, respBody string) *models.Mock {
		hdr := map[string]string{"Host": "svc.internal:8080"}
		if reqBody != "" {
			hdr["Content-Type"] = "application/json"
			hdr["Content-Length"] = strconv.Itoa(len(reqBody))
		}
		var urlParams map[string]string
		if parsed, err := url.Parse(rawURL); err == nil && len(parsed.Query()) > 0 {
			urlParams = make(map[string]string, len(parsed.Query()))
			for k, vs := range parsed.Query() {
				if len(vs) > 0 {
					urlParams[k] = vs[0]
				}
			}
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "HTTP"},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method(method),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        rawURL,
					URLParams:  urlParams,
					Header:     hdr,
					Body:       reqBody,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header: map[string]string{
						"Content-Type":   "application/json",
						"Content-Length": strconv.Itoa(len(respBody)),
					},
					Body: respBody,
				},
				ReqTimestampMock: recAt,
				ResTimestampMock: recAt.Add(5 * time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime: models.LifetimeSession,
			},
		}
	}

	setupMM := func(t *testing.T, proven string, mocks ...*models.Mock) *proxy.MockManager {
		t.Helper()
		t.Setenv(provenswitch.Env, proven)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(winStart)
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mc := range mocks {
				m := mc
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					return nil
				}
			}
			return nil
		})
		names := make([]string, len(mocks))
		for i, m := range mocks {
			names[i] = m.Name
		}
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, winEnd)
		mm.ServeExactWorker(names)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: winStart, End: winEnd}})
		mm.ServeExactTest("test-1", nil)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	sendWireWithLogs := func(t *testing.T, mm *proxy.MockManager, rawReq string) (int, string, int, error) {
		t.Helper()
		core, logs := observer.New(zapcore.InfoLevel)
		logger := zap.New(core)
		clientConn, serverConn := net.Pipe()
		deadline := time.Now().Add(10 * time.Second)
		_ = clientConn.SetDeadline(deadline)
		_ = serverConn.SetDeadline(deadline)
		parser := httpparser.New(logger)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "sync-client")
		ctx = context.WithValue(ctx, models.DestConnectionIDKey, "sync-dest")
		done := make(chan error, 1)
		go func() {
			done <- parser.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: "svc.internal:8080"}, mm, models.OutgoingOptions{})
			_ = serverConn.Close()
		}()
		if _, err := io.WriteString(clientConn, rawReq); err != nil {
			cancel()
			_ = clientConn.Close()
			_ = serverConn.Close()
			<-done
			return 0, "", 0, err
		}
		resp, readErr := http.ReadResponse(bufio.NewReader(clientConn), nil)
		var code int
		var body string
		if readErr == nil && resp != nil {
			code = resp.StatusCode
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			body = string(b)
		}
		_ = clientConn.Close()
		cancel()
		<-done
		notices := 0
		for _, entry := range logs.All() {
			if strings.Contains(entry.Message, "HTTP replay notice:") {
				notices++
			}
		}
		return code, body, notices, readErr
	}

	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven+"/run1_lone_since_ist_to_utc_answered_with_one_notice_and_no_pin", func(t *testing.T) {
			mSince := mkWorkerMock(
				"sync-changes-startup",
				"GET",
				"http://svc.internal:8080/changes?since=2026-12-24T19:30:07",
				"",
				`{"changes":["c1"]}`,
			)
			mLease := mkWorkerMock(
				"lease-startup",
				"POST",
				"http://svc.internal:8080/lease",
				`{"owner":"orders","expiresAt":"2026-12-24T15:00:07"}`,
				`{"ok":true}`,
			)
			mm := setupMM(t, proven, mSince, mLease)

			rawSince := "GET /changes?since=2026-12-26T10:00:05 HTTP/1.1\r\nHost: svc.internal:8080\r\nConnection: close\r\n\r\n"
			code, body, notices, err := sendWireWithLogs(t, mm, rawSince)
			if err != nil || code != 200 || body != `{"changes":["c1"]}` {
				t.Fatalf("expected startup worker GET /changes?since= IST->UTC to be answered, got code=%d body=%q err=%v", code, body, err)
			}
			if notices != 1 {
				t.Fatalf("expected 1 replay notice for GET /changes?since= IST->UTC, got %d", notices)
			}
			if z1, z2, pinned := integrations.DynamicValOptions(mm, time.Time{}).ClockZonePin.Pair(); pinned {
				t.Fatalf("lone GET /changes?since= IST->UTC must NOT pin ClockZonePin, got (%d, %d)", z1, z2)
			}

			if proven == "" {
				// Follow-on wrong expiresAt (+1h -> +2h) must stay refused by the
				// outside clock door (disabled under KEPLOY_PROVEN=1 by design).
				liveLease := `{"owner":"orders","expiresAt":"2026-12-26T12:00:05"}`
				rawLease := "POST /lease HTTP/1.1\r\nHost: svc.internal:8080\r\nContent-Type: application/json\r\nContent-Length: " +
					strconv.Itoa(len(liveLease)) + "\r\nConnection: close\r\n\r\n" + liveLease
				code2, body2, _, err2 := sendWireWithLogs(t, mm, rawLease)
				if err2 == nil && code2 == 200 {
					t.Fatalf("expected follow-on wrong expiresAt (+1h -> +2h) to stay refused, got code=%d body=%q", code2, body2)
				}
			}
		})

		t.Run("proven="+proven+"/run2_post_runs_startTime_ist_to_utc_answered_with_one_notice_and_no_pin", func(t *testing.T) {
			mRun := mkWorkerMock(
				"sync-run-startup",
				"POST",
				"http://svc.internal:8080/runs",
				`{"job":"sync","startTime":"2026-12-24T19:30:07"}`,
				`{"runId":"r1"}`,
			)
			mm := setupMM(t, proven, mRun)

			liveBody := `{"job":"sync","startTime":"2026-12-26T10:00:05"}`
			rawRun := "POST /runs HTTP/1.1\r\nHost: svc.internal:8080\r\nContent-Type: application/json\r\nContent-Length: " +
				strconv.Itoa(len(liveBody)) + "\r\nConnection: close\r\n\r\n" + liveBody
			code, body, notices, err := sendWireWithLogs(t, mm, rawRun)
			if err != nil || code != 200 || body != `{"runId":"r1"}` {
				t.Fatalf("expected startup worker POST /runs startTime IST->UTC to be answered, got code=%d body=%q err=%v", code, body, err)
			}
			if notices != 1 {
				t.Fatalf("expected 1 replay notice for POST /runs startTime IST->UTC, got %d", notices)
			}
			if z1, z2, pinned := integrations.DynamicValOptions(mm, time.Time{}).ClockZonePin.Pair(); pinned {
				t.Fatalf("POST /runs startTime IST->UTC must NOT pin ClockZonePin, got (%d, %d)", z1, z2)
			}
		})

		t.Run("proven="+proven+"/negative_us_to_utc_and_changed_window_and_endTime_refused", func(t *testing.T) {
			negCases := []struct {
				name     string
				method   string
				recURL   string
				recBody  string
				livePath string
				liveBody string
			}{
				{
					name:     "us_est_to_utc_since",
					method:   "GET",
					recURL:   "http://svc.internal:8080/changes?since=2026-12-24T09:00:07",
					livePath: "/changes?since=2026-12-26T10:00:05",
				},
				{
					name:     "utc_changed_lookback_minus_1h_to_now",
					method:   "GET",
					recURL:   "http://svc.internal:8080/changes?since=2026-12-24T13:00:07",
					livePath: "/changes?since=2026-12-26T10:00:05",
				},
				{
					name:     "blocked_endTime_ist_to_utc",
					method:   "POST",
					recURL:   "http://svc.internal:8080/runs",
					recBody:  `{"job":"sync","endTime":"2026-12-24T19:30:07"}`,
					livePath: "/runs",
					liveBody: `{"job":"sync","endTime":"2026-12-26T10:00:05"}`,
				},
				{
					name:     "india_start_end_window_ending_now",
					method:   "POST",
					recURL:   "http://svc.internal:8080/window",
					recBody:  `{"start":"2026-12-24T18:30:07","end":"2026-12-24T19:30:07"}`,
					livePath: "/window",
					liveBody: `{"start":"2026-12-26T09:00:05","end":"2026-12-26T10:00:05"}`,
				},
			}
			for _, tc := range negCases {
				if proven != "" && tc.liveBody != "" {
					// Outside clock door JSON body refusals are disabled under KEPLOY_PROVEN=1.
					continue
				}
				t.Run(tc.name, func(t *testing.T) {
					m := mkWorkerMock("sync-"+tc.name, tc.method, tc.recURL, tc.recBody, `{"ok":true}`)
					mm := setupMM(t, proven, m)
					var raw string
					if tc.liveBody == "" {
						raw = tc.method + " " + tc.livePath + " HTTP/1.1\r\nHost: svc.internal:8080\r\nConnection: close\r\n\r\n"
					} else {
						raw = tc.method + " " + tc.livePath + " HTTP/1.1\r\nHost: svc.internal:8080\r\nContent-Type: application/json\r\nContent-Length: " +
							strconv.Itoa(len(tc.liveBody)) + "\r\nConnection: close\r\n\r\n" + tc.liveBody
					}
					code, body, _, err := sendWireWithLogs(t, mm, raw)
					if err == nil && code == 200 {
						t.Fatalf("%s: expected refusal, got code=%d body=%q", tc.name, code, body)
					}
					if z1, z2, pinned := integrations.DynamicValOptions(mm, time.Time{}).ClockZonePin.Pair(); pinned {
						t.Fatalf("%s: refused call must not pin ClockZonePin, got (%d, %d)", tc.name, z1, z2)
					}
				})
			}
		})
	}
}
