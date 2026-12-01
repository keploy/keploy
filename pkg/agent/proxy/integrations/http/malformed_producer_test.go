package http

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// emitV2 must refuse a malformed HTTP mock (nil HTTPReq or nil HTTPResp) at the
// producer boundary rather than enqueueing it onto the mocks channel: the mock
// is reported left out and counted, never delivered downstream.
func TestEmitV2RefusesMalformedHTTPMock(t *testing.T) {
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			for _, tc := range []struct {
				name string
				mock *models.Mock
			}{
				{
					name: "nil HTTPReq",
					mock: &models.Mock{
						Version: models.GetVersion(),
						Kind:    models.HTTP,
						Spec: models.MockSpec{
							HTTPResp:         &models.HTTPResp{StatusCode: 200},
							ReqTimestampMock: at,
							ResTimestampMock: at.Add(time.Millisecond),
						},
					},
				},
				{
					name: "nil HTTPResp",
					mock: &models.Mock{
						Version: models.GetVersion(),
						Kind:    models.HTTP,
						Spec: models.MockSpec{
							HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://example.com/"},
							ReqTimestampMock: at,
							ResTimestampMock: at.Add(time.Millisecond),
						},
					},
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					core, logs := observer.New(zapcore.WarnLevel)
					logger := zap.New(core)
					mocks := make(chan *models.Mock, 4)
					mgr := syncMock.New(logger)
					sess := &supervisor.Session{
						Ctx:          context.Background(),
						Mocks:        mocks,
						Mgr:          mgr,
						Logger:       logger,
						ClientConnID: "conn-malformed",
					}
					lost := emitV2(sess, logger, tc.mock)
					if !lost {
						t.Fatalf("emitV2(%s) returned lost=false, want true", tc.name)
					}
					select {
					case got := <-mocks:
						t.Fatalf("malformed mock reached output channel: %+v", got)
					default:
					}
					if mgr.MocksLeftOut() == 0 {
						t.Fatalf("expected ReportLeftOut to increment MocksLeftOut")
					}
					var sawWarn bool
					for _, e := range logs.All() {
						if e.ContextMap()["warningCode"] == models.CaptureWarningMalformedMock {
							sawWarn = true
						}
					}
					if !sawWarn {
						t.Fatalf("missing producer warning with warningCode=%q; logs=%+v",
							models.CaptureWarningMalformedMock, logs.All())
					}
				})
			}
		})
	}
}

// Truncated requests, truncated responses, open-at-stop exchanges, and
// before-head faults in the V2 HTTP recorder must never emit a mock that fails
// ValidateSpec (nil HTTPReq or nil HTTPResp) in either proven mode.
func TestRecordV2NeverEmitsMalformedHTTPMockOnTruncatedOrOpenAtStopStreams(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		run  func(sendReq, sendResp func([]byte, time.Time, time.Time), closeReq, closeResp func())
	}{
		{
			name: "truncated request",
			run: func(sendReq, _ func([]byte, time.Time, time.Time), closeReq, closeResp func()) {
				sendReq([]byte("POST /half HTTP/1.1\r\nHost: example.com\r\nContent-Length: 50\r\n\r\npart"), t0, t0)
				closeReq()
				closeResp()
			},
		},
		{
			name: "open at stop before response",
			run: func(sendReq, _ func([]byte, time.Time, time.Time), closeReq, closeResp func()) {
				sendReq(canonicalRequest, t0, t0)
				closeReq()
				closeResp()
			},
		},
		{
			name: "truncated response mid-body",
			run: func(sendReq, sendResp func([]byte, time.Time, time.Time), closeReq, closeResp func()) {
				sendReq(canonicalRequest, t0, t0)
				sendResp([]byte("HTTP/1.1 200 OK\r\nContent-Length: 50\r\n\r\nshort"), t0.Add(time.Millisecond), t0.Add(time.Millisecond))
				closeReq()
				closeResp()
			},
		},
		{
			name: "complete exchange after valid stream",
			run: func(sendReq, sendResp func([]byte, time.Time, time.Time), closeReq, closeResp func()) {
				sendReq(canonicalRequest, t0, t0)
				sendResp(canonicalResponse, t0.Add(time.Millisecond), t0.Add(time.Millisecond))
				closeReq()
				closeResp()
			},
		},
	}

	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					var seq atomic.Uint64
					cStream, sendReq, closeReq := makeStreamOf(t, fakeconn.FromClient, 4, &seq)
					dStream, sendResp, closeResp := makeStreamOf(t, fakeconn.FromDest, 4, &seq)
					mocks := make(chan *models.Mock, 8)
					sess := &supervisor.Session{
						Ctx:          context.Background(),
						ClientStream: cStream,
						DestStream:   dStream,
						Mocks:        mocks,
						Logger:       zap.NewNop(),
						ClientConnID: "conn-edge",
					}
					tc.run(sendReq, sendResp, closeReq, closeResp)
					h := &HTTP{Logger: zap.NewNop()}
					_ = h.recordV2(context.Background(), sess)
					close(mocks)
					for m := range mocks {
						if err := m.ValidateSpec(); err != nil {
							t.Fatalf("producer emitted malformed mock on %s: %v", tc.name, err)
						}
					}
				})
			}
		})
	}
}
