package http

import (
	"context"
	"strings"
	"testing"
	"time"

	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap/zaptest"
)

// TestPreStopAnswerDeliveredAfterWakeIsAnswered verifies that an answer
// captured BEFORE the recording's stop instant (ReadAt <= stopAt) but handed
// to recordV2 only after NoteStop woke it (as happens when a parser runs behind
// its capture) is recorded once, ANSWERED, with zero OpenAtStop mock.
func TestPreStopAnswerDeliveredAfterWakeIsAnswered(t *testing.T) {
	watchReq := []byte("GET /v1/buckets/app?watch=true HTTP/1.1\r\nHost: cfg.example\r\nX-Config-Bucket-Version: 1\r\n\r\n")
	answer := []byte("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 13\r\n\r\n{\"version\":2}")

	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			h := &HTTP{Logger: zaptest.NewLogger(t)}
			sess, sendReq, closeReq, sendResp, closeResp, mocks := newTestSession(t)
			mgr := syncMock.New(nil)
			sess.Mgr = mgr

			t0 := time.Now().Add(-2 * time.Second)
			sendReq(watchReq, t0, t0.Add(time.Millisecond))
			capturedAt := t0.Add(500 * time.Millisecond)
			stopAt := t0.Add(time.Second)

			done := make(chan error, 1)
			go func() { done <- h.recordV2(context.Background(), sess) }()
			for limit := time.Now().Add(5 * time.Second); ; {
				if w, _ := sess.DestStream.Waiting(); w {
					break
				}
				if time.Now().After(limit) {
					t.Fatal("recordV2 never waited on DestStream")
				}
				time.Sleep(time.Millisecond)
			}

			mgr.NoteStop(stopAt)
			time.Sleep(150 * time.Millisecond)
			sendResp(answer, capturedAt, capturedAt.Add(time.Millisecond))
			time.Sleep(100 * time.Millisecond)
			closeReq()
			closeResp()

			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("recordV2 did not return")
			}
			close(mocks)

			var watch, open, answered int
			for m := range mocks {
				if m.Spec.HTTPReq == nil || !strings.Contains(m.Spec.HTTPReq.URL, "watch=true") {
					continue
				}
				watch++
				if m.Spec.Fault != nil && m.Spec.Fault.OpenAtStop {
					open++
				} else if m.Spec.HTTPResp != nil && m.Spec.HTTPResp.StatusCode == 200 {
					answered++
				}
			}
			if watch != 1 || answered != 1 || open != 0 {
				t.Fatalf("pre-stop answer recorded %d times (%d answered, %d open-at-stop); want once answered", watch, answered, open)
			}
		})
	}
}

// TestPostStopAnswerDeliveredAfterWakeIsOpenAtStopOnly verifies the control:
// an answer captured AFTER the stop instant (ReadAt > stopAt) and delivered
// after NoteStop produces one OpenAtStop mock and drains the late answer for
// framing only (zero answered twin).
func TestPostStopAnswerDeliveredAfterWakeIsOpenAtStopOnly(t *testing.T) {
	watchReq := []byte("GET /v1/buckets/app?watch=true HTTP/1.1\r\nHost: cfg.example\r\nX-Config-Bucket-Version: 1\r\n\r\n")
	answer := []byte("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 13\r\n\r\n{\"version\":2}")

	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			h := &HTTP{Logger: zaptest.NewLogger(t)}
			sess, sendReq, closeReq, sendResp, closeResp, mocks := newTestSession(t)
			mgr := syncMock.New(nil)
			sess.Mgr = mgr

			t0 := time.Now().Add(-2 * time.Second)
			sendReq(watchReq, t0, t0.Add(time.Millisecond))
			stopAt := t0.Add(time.Second)
			capturedAt := stopAt.Add(300 * time.Millisecond)

			done := make(chan error, 1)
			go func() { done <- h.recordV2(context.Background(), sess) }()
			for limit := time.Now().Add(5 * time.Second); ; {
				if w, _ := sess.DestStream.Waiting(); w {
					break
				}
				if time.Now().After(limit) {
					t.Fatal("recordV2 never waited on DestStream")
				}
				time.Sleep(time.Millisecond)
			}

			mgr.NoteStop(stopAt)
			time.Sleep(150 * time.Millisecond)
			sendResp(answer, capturedAt, capturedAt.Add(time.Millisecond))
			time.Sleep(100 * time.Millisecond)
			closeReq()
			closeResp()

			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("recordV2 did not return")
			}
			close(mocks)

			var watch, open, answered int
			for m := range mocks {
				if m.Spec.HTTPReq == nil || !strings.Contains(m.Spec.HTTPReq.URL, "watch=true") {
					continue
				}
				watch++
				if m.Spec.Fault != nil && m.Spec.Fault.OpenAtStop {
					open++
				} else if m.Spec.HTTPResp != nil && m.Spec.HTTPResp.StatusCode == 200 {
					answered++
				}
			}
			if watch != 1 || open != 1 || answered != 0 {
				t.Fatalf("post-stop answer recorded %d times (%d open-at-stop, %d answered); want once open-at-stop", watch, open, answered)
			}
		})
	}
}

// TestOpenAtStopCaptureWatermarkWaitsBehindAndEmitsPastStop verifies that:
//   - while the producer's capture watermark is behind stopAt, recordV2 waits
//     without emitting OpenAtStop;
//   - as soon as the producer advances NoteCapturedThrough to >= stopAt with no
//     response chunk, recordV2 emits OpenAtStop immediately while streams stay open.
func TestOpenAtStopCaptureWatermarkWaitsBehindAndEmitsPastStop(t *testing.T) {
	watchReq := []byte("GET /v1/buckets/app?watch=true HTTP/1.1\r\nHost: cfg.example\r\n\r\n")

	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			h := &HTTP{Logger: zaptest.NewLogger(t)}
			sess, sendReq, closeReq, _, closeResp, mocks := newTestSession(t)
			mgr := syncMock.New(nil)
			sess.Mgr = mgr

			t0 := time.Now().Add(-2 * time.Second)
			stopAt := t0.Add(time.Second)
			sendReq(watchReq, t0, t0.Add(time.Millisecond))

			done := make(chan error, 1)
			go func() { done <- h.recordV2(context.Background(), sess) }()
			for limit := time.Now().Add(5 * time.Second); ; {
				if w, _ := sess.DestStream.Waiting(); w {
					break
				}
				if time.Now().After(limit) {
					t.Fatal("recordV2 never waited on DestStream")
				}
				time.Sleep(time.Millisecond)
			}

			// Watermark behind stopAt: NoteStop must NOT emit yet.
			sess.DestStream.NoteCapturedThrough(stopAt.Add(-200 * time.Millisecond))
			mgr.NoteStop(stopAt)
			select {
			case m := <-mocks:
				t.Fatalf("emitted mock %+v while capture watermark was behind stopAt", m)
			case <-time.After(150 * time.Millisecond):
			}

			// Advance watermark to stopAt with streams still open: must emit now.
			sess.DestStream.NoteCapturedThrough(stopAt)
			select {
			case m := <-mocks:
				if m.Spec.Fault == nil || !m.Spec.Fault.OpenAtStop || m.Spec.Fault.Kind != models.FaultTimeout {
					t.Fatalf("emitted mock fault = %+v, want OpenAtStop FaultTimeout", m.Spec.Fault)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("did not emit OpenAtStop after capture watermark reached stopAt")
			}

			closeReq()
			closeResp()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("recordV2 did not return after stream close")
			}
		})
	}
}
