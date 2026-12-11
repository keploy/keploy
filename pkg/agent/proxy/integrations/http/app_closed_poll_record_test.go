//go:build linux || darwin || windows

package http

import (
	"fmt"
	"io"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestRecordV2_AppClosedLongPollRecordedWithClientClosedAt verifies through the
// real relay and recordV2 that when the application closes an unanswered call
// after the test's window ends, Fault.ClientClosedAt captures the relay's close
// instant while ResTimestampMock stays equal to ReqTimestampMock, so
// DeriveWindowMappings moves an IdleAfterWindow poll to worker: Optional: true
// without affecting the in-flight rule for ordinary abandoned HTTP calls.
func TestRecordV2_AppClosedLongPollRecordedWithClientClosedAt(t *testing.T) {
	defer models.RegisterIdleAfterWindow(models.HTTP, func(m *models.Mock) bool {
		f := m.FaultOf()
		return f != nil && f.Kind == models.FaultTimeout && f.AppEndedFirst && !f.AfterHead && !f.ClientClosedAt.IsZero()
	})()
	const body = `{"QueueUrl":"http://localhost:9324/000000000000/q","WaitTimeSeconds":20}`
	req := fmt.Sprintf("POST / HTTP/1.1\r\nHost: localhost:9324\r\nContent-Type: application/x-amz-json-1.0\r\nX-Amz-Target: AmazonSQS.ReceiveMessage\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	c := newRelayedConn(t)
	c.start(t)
	start := time.Now()
	write(t, c.app, c.src, req)
	relayed(t, c.dest, req)
	time.Sleep(100 * time.Millisecond)
	end := time.Now() // the test's window ends while the poll is open
	time.Sleep(400 * time.Millisecond)
	beforeClose := time.Now()
	_ = c.app.Close() // the application cancels its poller after the test
	buf := make([]byte, 1)
	_ = c.dest.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.dest.Read(buf); err != io.EOF {
		t.Fatalf("upstream read %v, want EOF", err)
	}
	mocks, err := c.finish(t)
	m := oneMock(t, mocks, err)
	wantFault(t, m, models.Fault{Kind: models.FaultTimeout, AppEndedFirst: true})
	if m.Spec.Fault.ClientClosedAt.IsZero() {
		t.Fatal("Fault.ClientClosedAt is zero; want relay's client close instant")
	}
	if !m.Spec.Fault.ClientClosedAt.After(end) {
		t.Fatalf("Fault.ClientClosedAt = %v, want strictly after window end %v (beforeClose=%v)", m.Spec.Fault.ClientClosedAt, end, beforeClose)
	}
	if !m.Spec.ResTimestampMock.Equal(m.Spec.ReqTimestampMock) {
		t.Fatalf("ResTimestampMock = %v, ReqTimestampMock = %v; ResTimestampMock must stay ReqTimestampMock so in-flight HTTP attribution is unchanged", m.Spec.ResTimestampMock, m.Spec.ReqTimestampMock)
	}
	m.Name = "mock-poll-1"
	d := models.DeriveWindowMappings([]models.TestWindow{{TestCase: "TestA", Start: start, End: end}}, []models.WindowedMock{models.NewWindowedMock(m)})
	if len(d.Tests[0].Mocks) != 0 || len(d.Worker) != 1 || !d.Worker[0].Optional {
		t.Fatalf("poll closed after window stayed owned/required: tests=%+v worker=%+v", d.Tests[0].Mocks, d.Worker)
	}
	if !models.NewWindowClassifier([]models.TestWindow{{TestCase: "TestA", Start: start, End: end}}).IsWorker(m) {
		t.Fatal("WindowClassifier.IsWorker = false for poll closed after window, want true")
	}
}

// TestRecordV2_AppClosedGapPollClosedInsideNextTestStaysRequired verifies that
// a poll sent in the gap between tests and closed by the application inside the
// next test's window is NOT marked Optional in worker:.
func TestRecordV2_AppClosedGapPollClosedInsideNextTestStaysRequired(t *testing.T) {
	defer models.RegisterIdleAfterWindow(models.HTTP, func(m *models.Mock) bool {
		f := m.FaultOf()
		return f != nil && f.Kind == models.FaultTimeout && f.AppEndedFirst && !f.AfterHead && !f.ClientClosedAt.IsZero()
	})()
	const body = `{"QueueUrl":"http://localhost:9324/000000000000/q","WaitTimeSeconds":20}`
	req := fmt.Sprintf("POST / HTTP/1.1\r\nHost: localhost:9324\r\nContent-Type: application/x-amz-json-1.0\r\nX-Amz-Target: AmazonSQS.ReceiveMessage\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	c := newRelayedConn(t)
	c.start(t)
	t0 := time.Now()
	write(t, c.app, c.src, req)
	relayed(t, c.dest, req)
	time.Sleep(150 * time.Millisecond)
	bStart := time.Now()
	time.Sleep(250 * time.Millisecond)
	_ = c.app.Close()
	buf := make([]byte, 1)
	_ = c.dest.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.dest.Read(buf); err != io.EOF {
		t.Fatalf("upstream read %v, want EOF", err)
	}
	mocks, err := c.finish(t)
	m := oneMock(t, mocks, err)
	if m.Spec.Fault == nil || m.Spec.Fault.ClientClosedAt.IsZero() {
		t.Fatalf("recorded fault missing ClientClosedAt: %+v", m.Spec.Fault)
	}
	m.Name = "mock-gap-1"
	ws := []models.TestWindow{
		{TestCase: "TestA", Start: t0.Add(-3 * time.Second), End: t0.Add(-2 * time.Second)},
		{TestCase: "TestB", Start: bStart, End: t0.Add(5 * time.Second)},
	}
	d := models.DeriveWindowMappings(ws, []models.WindowedMock{models.NewWindowedMock(m)})
	if len(d.Worker) != 1 || d.Worker[0].Optional {
		t.Fatalf("gap poll closed inside TestB must stay required in worker: %+v", d.Worker)
	}
}
