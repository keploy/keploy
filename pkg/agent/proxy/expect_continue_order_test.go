package proxy

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func expectUploadMock(name string, at time.Time, refused bool) *models.Mock {
	hdr := map[string]string{
		"Host":           "deps.example",
		"Content-Type":   "application/json",
		"Content-Length": "16",
		"Expect":         "100-continue",
	}
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": models.HTTPClient},
			HTTPReq:          &models.HTTPReq{Method: "POST", ProtoMajor: 1, ProtoMinor: 1, URL: "http://deps.example/part", Header: hdr, Body: "0123456789abcdef"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, StatusMessage: "OK", ProtoMajor: 1, ProtoMinor: 1, Header: map[string]string{"Content-Length": "8"}, Body: "accepted"},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
	}
	if refused {
		m.Spec.Metadata[models.MetadataExpectContinueRefused] = "true"
		m.Spec.HTTPReq.Body = ""
		m.Spec.HTTPResp = &models.HTTPResp{
			StatusCode:    429,
			StatusMessage: "Too Many Requests",
			ProtoMajor:    1,
			ProtoMinor:    1,
			Header:        map[string]string{"Content-Length": "7", "Connection": "close"},
			Body:          "slowdwn",
		}
	}
	return m
}

func sendExpectUpload(t *testing.T, h integrations.Integrations, p *Proxy, db *MockManager) string {
	t.Helper()
	app, agentEnd := net.Pipe()
	ctx := models.WithMockMismatchReporter(context.Background(), p.sendMockNotFoundError)
	ctx = learn.WithTracker(ctx, p.learnTracker)
	defer func() { _ = app.Close() }()
	go func() {
		_ = h.MockOutgoing(ctx, agentEnd, &models.ConditionalDstCfg{}, db, models.OutgoingOptions{})
		_ = agentEnd.Close()
	}()
	_ = app.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := app.Write([]byte("POST /part HTTP/1.1\r\nHost: deps.example\r\nContent-Type: application/json\r\nContent-Length: 16\r\nExpect: 100-continue\r\n\r\n")); err != nil {
		return "write: " + err.Error()
	}
	br := bufio.NewReader(app)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		return "read: " + err.Error()
	}
	if resp.StatusCode == http.StatusContinue {
		if _, err := app.Write([]byte("0123456789abcdef")); err != nil {
			return "write body: " + err.Error()
		}
		resp, err = http.ReadResponse(br, nil)
		if err != nil {
			return "read final: " + err.Error()
		}
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp.Status + " " + string(b)
}

// TestExpectContinue_MockManager_AcceptedAndRefusedOrder verifies through the
// real MockManager (including ServeExactTest under KEPLOY_PROVEN=1) that
// same-shape accepted and refused Expect: 100-continue uploads are answered in
// recorded order in both directions.
func TestExpectContinue_MockManager_AcceptedAndRefusedOrder(t *testing.T) {
	orders := []struct {
		name           string
		firstRefused   bool
		cursorSaturate bool
		wantFirst      string
		wantSecond     string
	}{
		{
			name:         "accepted_then_refused",
			firstRefused: false,
			wantFirst:    "200 OK accepted",
			wantSecond:   "429 Too Many Requests slowdwn",
		},
		{
			name:         "refused_then_accepted",
			firstRefused: true,
			wantFirst:    "429 Too Many Requests slowdwn",
			wantSecond:   "200 OK accepted",
		},
		{
			name:           "per_test_cursor_saturate_accepted_then_refused",
			firstRefused:   false,
			cursorSaturate: true,
			wantFirst:      "200 OK accepted",
			wantSecond:     "429 Too Many Requests slowdwn",
		},
	}

	for _, ord := range orders {
		t.Run(ord.name, func(t *testing.T) {
			for _, proven := range []string{"", "1"} {
				t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
					t.Setenv(provenswitch.Env, proven)
					p := startedDrainProxy(t, 100)
					p.learnTracker = learn.NewTracker()
					now := time.Now()
					start := now.Add(time.Second)
					m1 := expectUploadMock("mock-part-1", start.Add(10*time.Millisecond), ord.firstRefused)
					m2 := expectUploadMock("mock-part-2", start.Add(20*time.Millisecond), !ord.firstRefused)
					if ord.cursorSaturate {
						m1.Spec.Metadata[models.MetadataLifetimeKey] = "per_test"
						m1.TestModeInfo.Lifetime = models.LifetimePerTest
						m1.TestModeInfo.Consume = models.ConsumeCursorSaturate
						m2.Spec.Metadata[models.MetadataLifetimeKey] = "per_test"
						m2.TestModeInfo.Lifetime = models.LifetimePerTest
						m2.TestModeInfo.Consume = models.ConsumeCursorSaturate
					}
					mm := NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SeedRecordedWindows([]models.TestWindow{{Start: start, End: start.Add(900 * time.Millisecond)}})
					mm.SetMocksWithWindow([]*models.Mock{m1, m2}, nil, models.BaseTime, now.Add(time.Hour))
					p.setMockManager(mm)
					t.Cleanup(func() { p.setMockManager(nil) })
					if proven == "1" {
						owned := []*models.Mock{roundMock(mm, "mock-part-1"), roundMock(mm, "mock-part-2")}
						mm.ServeExactTest("test-0", owned)
					}
					p.ContinueTestErrorCapture()
					h := httpint.New(zap.NewNop())
					first := sendExpectUpload(t, h, p, mm)
					second := sendExpectUpload(t, h, p, mm)
					if first != ord.wantFirst || second != ord.wantSecond {
						t.Fatalf("order mismatch: got first=%q second=%q; want first=%q second=%q", first, second, ord.wantFirst, ord.wantSecond)
					}
				})
			}
		})
	}
}
