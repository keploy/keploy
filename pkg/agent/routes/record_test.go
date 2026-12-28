package routes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	syncmgr "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	pTls "go.keploy.io/server/v3/pkg/agent/proxy/tls"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
)

// redirectAgentReadyFile rewrites the package-level agentReadyFilePath
// to a sandboxed path under t.TempDir() so tests exercise the real
// os.WriteFile path without clobbering /tmp/agent.ready on the host.
// The original value is restored via t.Cleanup.
func redirectAgentReadyFile(t *testing.T) string {
	t.Helper()
	orig := agentReadyFilePath
	sandbox := filepath.Join(t.TempDir(), "agent.ready")
	agentReadyFilePath = sandbox
	origReleased := appReleasedFilePath
	appReleasedFilePath = filepath.Join(filepath.Dir(sandbox), "keploy-app-released")
	t.Cleanup(func() { agentReadyFilePath = orig; appReleasedFilePath = origReleased })
	return sandbox
}

// A release notes that the pod's application was released, at its path, for
// an agent restarted in the pod (kdocker.MarkAppReleased writes it only where
// the process names a pod); a refused release notes nothing.
func TestMakeAgentReady_NotesTheAppReleased(t *testing.T) {
	redirectAgentReadyFile(t)
	var noted []string
	orig := markAppReleased
	markAppReleased = func(path string) error { noted = append(noted, path); return nil }
	t.Cleanup(func() { markAppReleased = orig })

	pTls.ResetCAReadyForTest()
	rr := httptest.NewRecorder()
	newTestAgent(t).MakeAgentReady(rr, httptest.NewRequest(http.MethodPost, "/agent/ready", nil))
	if rr.Code == http.StatusOK || len(noted) != 0 {
		t.Fatalf("a refused release: status %d, noted %v; want refused, nothing noted", rr.Code, noted)
	}

	pTls.CloseCAReadyForTest()
	rr = httptest.NewRecorder()
	newTestAgent(t).MakeAgentReady(rr, httptest.NewRequest(http.MethodPost, "/agent/ready", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d, want 200", rr.Code)
	}
	if len(noted) != 1 || noted[0] != appReleasedFilePath {
		t.Fatalf("noted %v, want the release noted once at %s", noted, appReleasedFilePath)
	}
}

// newTestAgent builds a routes.Agent with a test logger and nil service —
// MakeAgentReady does not touch svc, so a nil service is safe.
func newTestAgent(t *testing.T) *Agent {
	t.Helper()
	return &Agent{
		logger: zaptest.NewLogger(t, zaptest.Level(zap.WarnLevel)),
	}
}

func TestMakeAgentReady_RefusesWhenCANotReady(t *testing.T) {
	// Reset the package-level CAReady signal so this test observes the
	// "not ready" state regardless of previous tests in the binary.
	pTls.ResetCAReadyForTest()

	readyFile := redirectAgentReadyFile(t)
	a := newTestAgent(t)

	req := httptest.NewRequest(http.MethodPost, "/agent/agent/ready", nil)
	rr := httptest.NewRecorder()

	a.MakeAgentReady(rr, req)

	if got, want := rr.Code, http.StatusServiceUnavailable; got != want {
		t.Fatalf("status: got %d, want %d", got, want)
	}
	// Confirm the readiness file was NOT touched on the 503 path —
	// that's the whole point of the gate.
	if _, err := os.Stat(readyFile); !os.IsNotExist(err) {
		t.Fatalf("agent.ready must not be created on 503; stat err=%v", err)
	}
}

func TestMakeAgentReady_SucceedsWhenCAReady(t *testing.T) {
	pTls.ResetCAReadyForTest()
	pTls.CloseCAReadyForTest()

	readyFile := redirectAgentReadyFile(t)
	a := newTestAgent(t)

	req := httptest.NewRequest(http.MethodPost, "/agent/agent/ready", nil)
	rr := httptest.NewRecorder()

	a.MakeAgentReady(rr, req)

	if got, want := rr.Code, http.StatusOK; got != want {
		t.Fatalf("status: got %d, want %d; body=%q", got, want, rr.Body.String())
	}
	if _, err := os.Stat(readyFile); err != nil {
		t.Fatalf("agent.ready must be written on 200: %v", err)
	}
}

// TestMakeAgentReady_SurfacesCASetupFailure verifies that a terminal
// SetupCA error recorded via MarkCAFailed is reflected in the 503
// body instead of the generic "not yet written" message, and that
// the readiness file is NOT created. This is the failure-mode
// Copilot raised: without this path, operators see endless 503s with
// no diagnostic when SetupCA errored out at boot.
func TestMakeAgentReady_SurfacesCASetupFailure(t *testing.T) {
	pTls.ResetCAReadyForTest()
	pTls.MarkCAFailed(errors.New("synthetic: no writable CA store"))

	readyFile := redirectAgentReadyFile(t)
	a := newTestAgent(t)

	rr := httptest.NewRecorder()
	a.MakeAgentReady(rr, httptest.NewRequest(http.MethodPost, "/agent/agent/ready", nil))

	if got, want := rr.Code, http.StatusServiceUnavailable; got != want {
		t.Fatalf("status: got %d, want %d; body=%q", got, want, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "CA setup failed") {
		t.Fatalf("body should surface setup error, got %q", rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "synthetic: no writable CA store") {
		t.Fatalf("body should echo the underlying error, got %q", rr.Body.String())
	}
	if _, err := os.Stat(readyFile); !os.IsNotExist(err) {
		t.Fatalf("agent.ready must not be created on CA-setup-failure 503; stat err=%v", err)
	}

	// Clear the failure so subsequent tests in the binary see a
	// clean baseline regardless of ordering.
	pTls.ResetCAReadyForTest()
}

// TestMakeAgentReady_NoReadinessFileOn503 is a tight regression guard
// for the exact failure mode the gate protects against: an app
// container observing /tmp/agent.ready and booting before the CA
// bundle is on disk. It is intentionally narrower than the 503 test
// above so a regression lights up here first.
func TestMakeAgentReady_NoReadinessFileOn503(t *testing.T) {
	pTls.ResetCAReadyForTest()

	readyFile := redirectAgentReadyFile(t)
	a := newTestAgent(t)

	// Hit the endpoint several times; every call must 503 and none
	// must ever create the readiness file.
	for i := 0; i < 5; i++ {
		rr := httptest.NewRecorder()
		a.MakeAgentReady(rr, httptest.NewRequest(http.MethodPost, "/agent/agent/ready", nil))
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("call %d: expected 503, got %d", i, rr.Code)
		}
		if _, err := os.Stat(readyFile); !os.IsNotExist(err) {
			t.Fatalf("call %d: agent.ready leaked (stat err=%v)", i, err)
		}
	}

	// Now flip the signal and verify the next call writes the file.
	pTls.CloseCAReadyForTest()
	rr := httptest.NewRecorder()
	a.MakeAgentReady(rr, httptest.NewRequest(http.MethodPost, "/agent/agent/ready", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("after CA ready: expected 200, got %d", rr.Code)
	}
	if _, err := os.Stat(readyFile); err != nil {
		t.Fatalf("after CA ready: expected agent.ready on disk: %v", err)
	}
}

// A gRPC test case is checked against the recording's spans by its own window
// (GrpcReq to GrpcResp), as an HTTP one is by its HTTPReq and HTTPResp: one a
// pause of the memory guard overlapped, or a hole in a connection's capture,
// is left out, and one clear of both is streamed. Read as an HTTP test case's,
// its window was zero, on which the span checks make no claim, so every gRPC
// test case was streamed, without the mocks a pause or a hole had cost it.
func TestHandleIncoming_ChecksAGRPCTestCaseByItsOwnWindow(t *testing.T) {
	syncmgr.Get().SetWatermark(nil)
	tcs := make(chan *models.TestCase, 3)
	resp := openStream(t, tcs)
	grpcCase := func(name string, at time.Time) *models.TestCase {
		return &models.TestCase{Name: name, Kind: models.GRPC_EXPORT,
			GrpcReq: models.GrpcReq{Timestamp: at}, GrpcResp: models.GrpcResp{Timestamp: at.Add(time.Millisecond)}}
	}

	// A hole, in a stretch of its own: no span of another test reaches it.
	start := newStretch()
	if over, n := syncmgr.Get().WasMockOrphanedInWindow(start, start.Add(30*time.Second)); over {
		t.Fatalf("%d spans recorded before this test already cover its test cases", n)
	}
	syncmgr.Get().RecordOrphanWindow(start, start.Add(time.Millisecond))
	// A pause, on the clock the memory guard's spans are on.
	syncmgr.Get().SetMemoryPressure(true)
	during := time.Now()
	syncmgr.Get().SetMemoryPressure(false)

	tcs <- grpcCase("over-a-hole", start)
	tcs <- grpcCase("over-a-pause", during)
	tcs <- grpcCase("clean", start.Add(20*time.Second))
	close(tcs)
	if got := streamedNames(t, resp); len(got) != 1 || got[0] != "clean" {
		t.Fatalf("streamed %v, want only [clean]", got)
	}
}

// A test case the stream sent before a mock any test of the recording may
// need (a session's) is lost on its way out, whose window reaches past that
// mock's request (it began before it and ended after), is revoked by name: the span the loss opens reaches only
// the test cases checked after it. One checked after the loss that has no
// window to check is left out: it may need the mock. In a late stretch: the
// loss leaves the test cases out until the recording ends, at the real now.
func TestHandleIncoming_ALostSessionMockRevokesTheTestCasesSentBeforeIt(t *testing.T) {
	mgr := syncmgr.Get()
	mgr.SetWatermark(nil)
	mgr.SetRevokeCapable(true)
	t.Cleanup(func() { mgr.SetRevokeCapable(false) })
	start := newLateStretch()
	tcs := make(chan *models.TestCase, 1)
	names := streamOf(t, openStream(t, tcs))
	mgr.SetOutputChannel(make(chan *models.Mock)) // a consumer that takes nothing
	// A new channel ends the recording: the loss's span closes with it.
	t.Cleanup(func() { mgr.SetOutputChannel(make(chan *models.Mock, 1)) })

	tcs <- &models.TestCase{Name: "sent-before-the-loss", Kind: models.HTTP,
		HTTPReq: models.HTTPReq{Timestamp: start.Add(-time.Second)}, HTTPResp: models.HTTPResp{Timestamp: start.Add(time.Second)}}
	if name, ok := nextStreamed(t, names); !ok || name != "sent-before-the-loss" {
		t.Fatalf("streamed %q (open %v), want the test case before the loss", name, ok)
	}
	shared := &models.Mock{Kind: models.Kind("Kafka"), ConnectionID: "lost-session",
		Spec: models.MockSpec{Metadata: map[string]string{"type": "config"}, ReqTimestampMock: start, ResTimestampMock: start.Add(time.Millisecond)}}
	shared.DeriveLifetime()
	mgr.SendConfigMock(shared)
	mgr.CloseOutChan() // given up once the consumer took nothing for the close's bound
	if !mgr.WasMockDroppedForTC("sent-before-the-loss") {
		t.Fatal("a test case sent before the session's mock was lost, whose window reaches past its request, was not revoked")
	}
	tcs <- &models.TestCase{Name: "no-window-after-the-loss", Kind: models.HTTP}
	close(tcs)
	if name, ok := nextStreamed(t, names); ok {
		t.Fatalf("streamed %q after the loss, want none", name)
	}
}

// A test case the stream sent before a test's mock no test owns (the async
// capture's, requested after the first test case the stream sent) is lost on its
// way out, whose window holds that mock's request, is revoked by name: the
// stream gives the manager its window's start as well as its end. One sent
// after the loss whose window ends before the call is sent. In a late
// stretch: the loss revokes the only test case sent, so the start-up mock is
// then one before the recording's first test case, re-read as one any test
// may need, and leaves the test cases out from its request until the
// recording ends, at the real now.
func TestHandleIncoming_ALostAsyncMockRevokesTheTestCaseSentOverItsCall(t *testing.T) {
	mgr := syncmgr.Get()
	mgr.SetWatermark(nil)
	mgr.SetRevokeCapable(true)
	t.Cleanup(func() { mgr.SetRevokeCapable(false) })
	start := newLateStretch()
	mgr.StartRecordSession()
	tcs := make(chan *models.TestCase, 1)
	names := streamOf(t, openStream(t, tcs))
	mgr.SetOutputChannel(make(chan *models.Mock)) // a consumer that takes nothing
	t.Cleanup(func() { mgr.SetOutputChannel(make(chan *models.Mock, 1)) })

	tcs <- &models.TestCase{Name: "sent-over-its-call", Kind: models.HTTP,
		HTTPReq: models.HTTPReq{Timestamp: start.Add(-time.Second)}, HTTPResp: models.HTTPResp{Timestamp: start.Add(time.Second)}}
	if name, ok := nextStreamed(t, names); !ok || name != "sent-over-its-call" {
		t.Fatalf("streamed %q (open %v), want the test case before the loss", name, ok)
	}
	lost := &models.Mock{Kind: models.Kind("Kafka"), ConnectionID: "lost-async",
		Spec: models.MockSpec{ReqTimestampMock: start.Add(-500 * time.Millisecond), ResTimestampMock: start.Add(-400 * time.Millisecond)}}
	lost.DeriveLifetime()
	if got := mgr.AddMock(lost); got != syncmgr.MockTaken {
		t.Fatalf("the async capture's mock: %q, want it queued", got)
	}
	mgr.CloseOutChan() // given up once the consumer took nothing for the close's bound
	if !mgr.WasMockDroppedForTC("sent-over-its-call") {
		t.Fatal("a test case sent before a test's mock no test owns was lost, whose window holds its request, was not revoked")
	}
	tcs <- &models.TestCase{Name: "ended-before-the-call", Kind: models.HTTP,
		HTTPReq: models.HTTPReq{Timestamp: start.Add(-1500 * time.Millisecond)}, HTTPResp: models.HTTPResp{Timestamp: start.Add(-time.Second)}}
	close(tcs)
	if name, ok := nextStreamed(t, names); !ok || name != "ended-before-the-call" {
		t.Fatalf("streamed %q (open %v), want the test case that ended before the lost call", name, ok)
	}
}

// The window a test case is checked over against the memory guard's pauses
// and the holes in a connection's capture, on which a zero bound makes no
// claim: its own when it has both times; with no response time, to now; with
// no request time to trust (none, or one after its end), from the earliest
// request of its recording; and from the earliest of all (the Unix epoch)
// when that is unknown or after its end.
func TestSpanWindow(t *testing.T) {
	req := time.Unix(1_000, 0)
	resp := req.Add(time.Second)
	from := req.Add(-time.Minute)
	epoch := time.Unix(0, 0)
	for _, c := range []struct {
		name             string
		req, resp, from  time.Time
		wantFrom, wantTo time.Time
		wantToNowOrAfter bool
	}{
		{name: "both times", req: req, resp: resp, from: from, wantFrom: req, wantTo: resp},
		{name: "a request at its end", req: resp, resp: resp, from: from, wantFrom: resp, wantTo: resp},
		{name: "no request time", resp: resp, from: from, wantFrom: from, wantTo: resp},
		{name: "a request after its end", req: resp.Add(time.Nanosecond), resp: resp, from: from, wantFrom: from, wantTo: resp},
		{name: "no request time, the recording's start unknown", resp: resp, wantFrom: epoch, wantTo: resp},
		{name: "no request time, the recording started after its end", resp: resp, from: resp.Add(time.Nanosecond), wantFrom: epoch, wantTo: resp},
		{name: "no request time, the recording started at its end", resp: resp, from: resp, wantFrom: resp, wantTo: resp},
		{name: "no response time", req: req, from: from, wantFrom: req, wantToNowOrAfter: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := time.Now()
			gotFrom, gotTo := spanWindow(c.req, c.resp, c.from)
			if !gotFrom.Equal(c.wantFrom) {
				t.Errorf("from %v, want %v", gotFrom, c.wantFrom)
			}
			if c.wantToNowOrAfter {
				if gotTo.Before(before) {
					t.Errorf("to %v, want now (at or after %v)", gotTo, before)
				}
			} else if !gotTo.Equal(c.wantTo) {
				t.Errorf("to %v, want %v", gotTo, c.wantTo)
			}
		})
	}
}

// The earliest a request of a test case an incoming stream checks can have
// come: the earliest of its recording's start, the stream's own and the
// requests the stop of an ended recording found in flight; unknown (zero) when
// no recording has started.
func TestRequestsFrom(t *testing.T) {
	rec := time.Unix(2_000, 0)
	early, late := rec.Add(-time.Second), rec.Add(time.Second)
	lefts := func(ts ...time.Time) map[int64]struct{} {
		m := map[int64]struct{}{}
		for _, at := range ts {
			m[at.UnixNano()] = struct{}{}
		}
		return m
	}
	for _, c := range []struct {
		name      string
		recording time.Time
		stream    time.Time
		leftovers map[int64]struct{}
		want      time.Time
	}{
		{name: "no recording started", stream: early, leftovers: lefts(early), want: time.Time{}},
		{name: "the stream after the recording's start", recording: rec, stream: late, want: rec},
		{name: "the stream before the recording's start", recording: rec, stream: early, want: early},
		{name: "a request in flight across an earlier stop", recording: rec, stream: late, leftovers: lefts(late, early), want: early},
		{name: "a request in flight after the start", recording: rec, stream: late, leftovers: lefts(late.Add(time.Second)), want: rec},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := requestsFrom(c.recording, c.stream, c.leftovers); !got.Equal(c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

// A test case with no request time (or one after its end) is checked against
// the memory guard's pauses and the holes in a connection's capture over every
// request of its recording made before its end, as any may be its own (fail
// closed): one whose recording paused or lost a hole before its end is left
// out, and one that ended before it is streamed: a span from before its
// recording started leaves none out. A test case with no response time is
// checked to now. With a zero bound the checks made no claim, so such test
// cases were streamed without the mocks a pause or a hole cost them. On the
// real clock, each in a recording and stream of its own, which start after
// every span an earlier test recorded.
func TestHandleIncoming_ATestCaseWithNoRequestTimeIsCheckedOverItsRecording(t *testing.T) {
	mgr := syncmgr.Get()
	mgr.SetWatermark(nil)
	noRequestTime := func(name string, end time.Time) *models.TestCase {
		return &models.TestCase{Name: name, Kind: models.HTTP, HTTPResp: models.HTTPResp{Timestamp: end}}
	}
	for _, c := range []struct {
		name string
		span func() // records a span at the real now
	}{
		{name: "a pause", span: func() {
			mgr.SetMemoryPressure(true)
			mgr.SetMemoryPressure(false)
		}},
		{name: "a hole", span: func() {
			at := time.Now()
			mgr.RecordOrphanWindow(at, at.Add(time.Millisecond))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			// One before the recording starts: no request of its is in it.
			c.span()
			time.Sleep(2 * time.Millisecond)
			mgr.StartRecordSession()
			// No request an earlier test's stop found in flight is this
			// stream's: those reach back to that test's spans.
			mgr.TakeLeftovers()
			from := mgr.RecordingFrom()
			tcs := make(chan *models.TestCase, 5)
			resp := openStream(t, tcs)
			clean := time.Now()
			if over, n := mgr.WasPressureActiveInWindow(from, clean); over {
				t.Fatalf("%d pauses an earlier test left open cover this recording", n)
			}
			if over, n := mgr.WasMockOrphanedInWindow(from, clean); over {
				t.Fatalf("%d holes an earlier test left open cover this recording", n)
			}
			time.Sleep(2 * time.Millisecond)
			beforeSpan := time.Now()
			c.span()
			time.Sleep(2 * time.Millisecond)
			after := time.Now().Add(time.Millisecond)

			tcs <- noRequestTime("ended-before-it", clean)
			tcs <- noRequestTime("over-it", after)
			tcs <- &models.TestCase{Name: "request-after-its-end", Kind: models.HTTP,
				HTTPReq: models.HTTPReq{Timestamp: after.Add(time.Second)}, HTTPResp: models.HTTPResp{Timestamp: after}}
			tcs <- &models.TestCase{Name: "no-response-time", Kind: models.HTTP,
				HTTPReq: models.HTTPReq{Timestamp: beforeSpan}}
			tcs <- &models.TestCase{Name: "both-times-before-it", Kind: models.HTTP,
				HTTPReq: models.HTTPReq{Timestamp: from}, HTTPResp: models.HTTPResp{Timestamp: clean}}
			close(tcs)
			got := streamedNames(t, resp)
			if strings.Join(got, ",") != "ended-before-it,both-times-before-it" {
				t.Fatalf("streamed %v, want only [ended-before-it both-times-before-it]", got)
			}
		})
	}
}

// HandleIncoming fails closed on any test case whose captured response
// timestamp precedes its request timestamp even when no pressure or orphan
// span overlaps it, while streaming in-order test cases normally.
func TestHandleIncoming_FailsClosedOnInvertedTestCaseWithoutSpans(t *testing.T) {
	mgr := syncmgr.Get()
	mgr.SetWatermark(nil)
	mgr.StartRecordSession()
	mgr.TakeLeftovers()
	tcs := make(chan *models.TestCase, 4)
	resp := openStream(t, tcs)
	now := time.Now()
	tcs <- &models.TestCase{
		Name:     "http-in-order",
		Kind:     models.HTTP,
		HTTPReq:  models.HTTPReq{Timestamp: now},
		HTTPResp: models.HTTPResp{Timestamp: now.Add(time.Millisecond)},
	}
	tcs <- &models.TestCase{
		Name:     "http-inverted",
		Kind:     models.HTTP,
		HTTPReq:  models.HTTPReq{Timestamp: now.Add(time.Second)},
		HTTPResp: models.HTTPResp{Timestamp: now},
	}
	tcs <- &models.TestCase{
		Name:     "grpc-inverted",
		Kind:     models.GRPC_EXPORT,
		GrpcReq:  models.GrpcReq{Timestamp: now.Add(time.Second)},
		GrpcResp: models.GrpcResp{Timestamp: now},
	}
	tcs <- &models.TestCase{
		Name:     "http-equal-ts",
		Kind:     models.HTTP,
		HTTPReq:  models.HTTPReq{Timestamp: now},
		HTTPResp: models.HTTPResp{Timestamp: now},
	}
	close(tcs)
	got := streamedNames(t, resp)
	if strings.Join(got, ",") != "http-in-order,http-equal-ts" {
		t.Fatalf("streamed %v, want [http-in-order http-equal-ts] (inverted HTTP/gRPC TCs left out fail-closed)", got)
	}
}

// When ResolveRange refuses mocks for an inverted kept window, it revokes the
// test case by name so HandleIncoming still leaves it out even if the test
// case handed to the stream carries different (in-order) timestamps.
func TestHandleIncoming_RevokesTestCaseFromInvertedResolveEvenWhenOwnTimesInOrder(t *testing.T) {
	mgr := syncmgr.Get()
	mgr.SetWatermark(nil)
	mgr.StartRecordSession()
	mgr.TakeLeftovers()

	now := time.Now()
	mgr.ResolveRange(now.Add(time.Second), now, "test-revoked-by-inverted-resolve", true, true)

	tcs := make(chan *models.TestCase, 2)
	resp := openStream(t, tcs)
	tcs <- &models.TestCase{
		Name:     "test-revoked-by-inverted-resolve",
		Kind:     models.HTTP,
		HTTPReq:  models.HTTPReq{Timestamp: now},
		HTTPResp: models.HTTPResp{Timestamp: now.Add(10 * time.Millisecond)},
	}
	tcs <- &models.TestCase{
		Name:     "test-healthy",
		Kind:     models.HTTP,
		HTTPReq:  models.HTTPReq{Timestamp: now},
		HTTPResp: models.HTTPResp{Timestamp: now.Add(10 * time.Millisecond)},
	}
	close(tcs)
	got := streamedNames(t, resp)
	if strings.Join(got, ",") != "test-healthy" {
		t.Fatalf("streamed %v, want [test-healthy] (revoked test case must be left out by name)", got)
	}
}

// A test case that comes with a capture id and no name (a request captured
// without --sync, for a client that reads capture ids) is known to the stream
// by its capture id: one sent before a mock any test may need is lost, whose
// window reaches past that mock's request, is revoked by it, which the
// recording translates to the name it saved the test case under. Keyed by its
// empty name, it could not be revoked at all.
func TestHandleIncoming_ATestCaseWithACaptureIDIsRevokedByIt(t *testing.T) {
	mgr := syncmgr.Get()
	mgr.SetWatermark(nil)
	mgr.SetRevokeCapable(true)
	t.Cleanup(func() { mgr.SetRevokeCapable(false) })
	start := newLateStretch()
	tcs := make(chan *models.TestCase, 1)
	names := streamOf(t, openStream(t, tcs))
	mgr.SetOutputChannel(make(chan *models.Mock)) // a consumer that takes nothing
	t.Cleanup(func() { mgr.SetOutputChannel(make(chan *models.Mock, 1)) })

	id := models.CaptureIDPrefix + "routes-1"
	tcs <- &models.TestCase{CaptureID: id, Kind: models.HTTP,
		HTTPReq: models.HTTPReq{Timestamp: start.Add(-time.Second)}, HTTPResp: models.HTTPResp{Timestamp: start.Add(time.Second)}}
	if _, ok := nextStreamed(t, names); !ok {
		t.Fatal("the test case with a capture id was not streamed")
	}
	shared := &models.Mock{Kind: models.Kind("Kafka"), ConnectionID: "lost-session-capture-id",
		Spec: models.MockSpec{Metadata: map[string]string{"type": "config"}, ReqTimestampMock: start, ResTimestampMock: start.Add(time.Millisecond)}}
	shared.DeriveLifetime()
	mgr.SendConfigMock(shared)
	mgr.CloseOutChan()
	if !mgr.WasMockDroppedForTC(id) {
		t.Fatal("a test case sent with a capture id before a mock it may need was lost was not revoked by its capture id")
	}
	close(tcs)
}

// A test case whose capture id owns a mock that was dropped (its test was
// revoked by that id before the stream reached it) is left out: the stream
// asks by the capture id. Asked by its empty name, it was streamed without
// the mock.
func TestHandleIncoming_ATestCaseWhoseCaptureIDLostAMockIsLeftOut(t *testing.T) {
	mgr := syncmgr.Get()
	mgr.SetWatermark(nil)
	start := newStretch()
	id := models.CaptureIDPrefix + "routes-dropped"
	mgr.RevokeTestCase(id)
	tcs := make(chan *models.TestCase, 2)
	resp := openStream(t, tcs)
	tcs <- &models.TestCase{CaptureID: id, Kind: models.HTTP,
		HTTPReq: models.HTTPReq{Timestamp: start}, HTTPResp: models.HTTPResp{Timestamp: start.Add(time.Millisecond)}}
	tcs <- &models.TestCase{Name: "kept", Kind: models.HTTP,
		HTTPReq: models.HTTPReq{Timestamp: start.Add(time.Second)}, HTTPResp: models.HTTPResp{Timestamp: start.Add(time.Second + time.Millisecond)}}
	close(tcs)
	if got := streamedNames(t, resp); len(got) != 1 || got[0] != "kept" {
		t.Fatalf("streamed %q, want only [kept]: the test case whose capture id lost a mock was streamed", got)
	}
}

// A test case whose monotonic timestamps prove response >= request must be
// reconciled and streamed rather than dropped when the OS wall clock stepped
// backwards between the two readings.
func TestHandleIncoming_WallInvertedMonoOrderedTestCaseNotDropped(t *testing.T) {
	type goTimeLayout struct {
		wall uint64
		ext  int64
		loc  *time.Location
	}
	const hasMonotonic = 1 << 63
	const wallSecShift = 30

	makePair := func(base time.Time, delta time.Duration) (time.Time, time.Time) {
		res := base.Add(delta)
		rp := (*goTimeLayout)(unsafe.Pointer(&res))
		if rp.wall&hasMonotonic == 0 {
			t.Fatalf("setup invalid: base=%v has no monotonic reading", base)
		}
		rp.wall -= 1 << wallSecShift
		if res.Before(base) || !models.IsInvertedWindow(base, res) {
			t.Fatalf("setup invalid: before=%v inv=%v", res.Before(base), models.IsInvertedWindow(base, res))
		}
		return base, res
	}

	mgr := syncmgr.Get()
	mgr.SetWatermark(nil)
	mgr.StartRecordSession()
	mgr.TakeLeftovers()

	tcs := make(chan *models.TestCase, 4)
	resp := openStream(t, tcs)

	now := time.Now()
	httpReqT, httpRespT := makePair(now, 5*time.Millisecond)
	grpcReqT, grpcRespT := makePair(now.Add(10*time.Millisecond), 7*time.Millisecond)

	httpTC := &models.TestCase{
		Name:     "http-mono-ordered",
		Kind:     models.HTTP,
		HTTPReq:  models.HTTPReq{Timestamp: httpReqT},
		HTTPResp: models.HTTPResp{Timestamp: httpRespT},
	}
	grpcTC := &models.TestCase{
		Name:     "grpc-mono-ordered",
		Kind:     models.GRPC_EXPORT,
		GrpcReq:  models.GrpcReq{Timestamp: grpcReqT},
		GrpcResp: models.GrpcResp{Timestamp: grpcRespT},
	}
	tcs <- httpTC
	tcs <- grpcTC
	close(tcs)

	got := streamedNames(t, resp)
	if strings.Join(got, ",") != "http-mono-ordered,grpc-mono-ordered" {
		t.Fatalf("streamed %v, want [http-mono-ordered grpc-mono-ordered]", got)
	}
	if models.IsInvertedWindow(httpTC.HTTPReq.Timestamp, httpTC.HTTPResp.Timestamp) {
		t.Fatalf("httpTC response timestamp was not reconciled: req=%v resp=%v", httpTC.HTTPReq.Timestamp, httpTC.HTTPResp.Timestamp)
	}
	if models.IsInvertedWindow(grpcTC.GrpcReq.Timestamp, grpcTC.GrpcResp.Timestamp) {
		t.Fatalf("grpcTC response timestamp was not reconciled: req=%v resp=%v", grpcTC.GrpcReq.Timestamp, grpcTC.GrpcResp.Timestamp)
	}
}

// A --sync test case handed onto the stream whose open window is then given up
// under memory pressure (ResolveKeptIfOpen -> reportLeftOut + RevokeTestCase)
// must increment SuppressedUnderPressure exactly once, not twice when
// HandleIncoming pops the revoked test case during an overlapping pressure span.
func TestHandleIncoming_RevokedPressureWindowNotDoubleCounted(t *testing.T) {
	mgr := syncmgr.Get()
	mgr.SetWatermark(nil)
	mgr.SetOutputChannel(make(chan *models.Mock, 32))
	mgr.SetMappingChannel(context.Background(), make(chan models.TestMockMapping, 32))
	mgr.StartRecordSession()
	mgr.TakeLeftovers()
	mgr.SetFirstRequestSignaled()
	mgr.SetMemoryPressure(false)
	t.Cleanup(func() { mgr.SetMemoryPressure(false) })

	// Advance past the startup-mock rescue window so stale mocks are held for
	// open windows rather than rescued as startup traffic.
	warmupBase := time.Now().Add(-30 * time.Second)
	for i := 0; i < models.StartupMockTestCaseWindow; i++ {
		wStart := warmupBase.Add(time.Duration(i) * time.Millisecond)
		mgr.ResolveRange(wStart, wStart.Add(time.Millisecond), fmt.Sprintf("warmup-%d", i), true, true)
	}

	// Place a per-test mock inside win (>10s old) so ResolveRange moves it into
	// the hold buffer, then SetMemoryPressure(true) gives up win with
	// LostToMemoryPressure. Set end after the pressure span so
	// WasPressureActiveInWindow(start, end) is also true when HandleIncoming
	// pops the already-handed-on test case, in both arrival orders.
	for _, tcOrder := range []struct {
		name                string
		streamBeforeResolve bool
	}{
		{name: "resolve_before_stream", streamBeforeResolve: false},
		{name: "stream_before_resolve", streamBeforeResolve: true},
	} {
		t.Run(tcOrder.name, func(t *testing.T) {
			start := time.Now().Add(-12 * time.Second)
			win := mgr.OpenWindow(start, nil)
			defer win.Close()
			mockT := start.Add(10 * time.Millisecond)
			early := &models.Mock{
				Name:         "mocks",
				Kind:         models.HTTP,
				ConnectionID: "sync-pressure-dedup-conn-" + tcOrder.name,
				Spec: models.MockSpec{
					ReqTimestampMock: mockT,
					ResTimestampMock: mockT.Add(50 * time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{
					Lifetime:        models.LifetimePerTest,
					LifetimeDerived: true,
				},
			}
			mgr.AddMock(early)
			staleStart := time.Now().Add(-time.Second)
			mgr.ResolveRange(staleStart, staleStart.Add(5*time.Millisecond), "stale-sweep", true, true)

			before := mgr.SuppressedUnderPressure()
			mgr.SetMemoryPressure(true)
			mgr.SetMemoryPressure(false)
			end := time.Now().Add(time.Second)

			tcName := models.CaptureIDPrefix + "sync-pressure-dedup-" + tcOrder.name
			if on, _ := mgr.WasPressureActiveInWindow(start, end); !on {
				t.Fatal("fixture: expected pressure span to overlap [start, end]")
			}

			runStream := func() {
				tcs := make(chan *models.TestCase, 1)
				resp := openStream(t, tcs)
				tcs <- &models.TestCase{
					CaptureID: tcName,
					Kind:      models.HTTP,
					HTTPReq:   models.HTTPReq{Timestamp: start},
					HTTPResp:  models.HTTPResp{Timestamp: end},
				}
				close(tcs)
				if got := streamedNames(t, resp); len(got) != 0 {
					t.Fatalf("revoked pressure-dropped test case was streamed: %v", got)
				}
			}
			runResolve := func() {
				if mgr.ResolveKeptIfOpen(win, start, end, tcName, false) {
					t.Fatal("expected ResolveKeptIfOpen to fail for window given up under memory pressure")
				}
				mgr.RevokeTestCase(tcName)
			}

			if tcOrder.streamBeforeResolve {
				// Production HandOn -> ResolveKeptIfOpen order: HandleIncoming
				// suppresses the handed-on test case before ResolveKeptIfOpen runs.
				runStream()
				if got := mgr.SuppressedUnderPressure() - before; got != 1 {
					t.Fatalf("SuppressedUnderPressure delta after HandleIncoming = %d, want 1", got)
				}
				runResolve()
				if got := mgr.SuppressedUnderPressure() - before; got != 1 {
					t.Fatalf("SuppressedUnderPressure delta after ResolveKeptIfOpen = %d, want 1 (double-counted)", got)
				}
			} else {
				runResolve()
				if got := mgr.SuppressedUnderPressure() - before; got != 1 {
					t.Fatalf("SuppressedUnderPressure delta after ResolveKeptIfOpen = %d, want 1", got)
				}
				runStream()
				if got := mgr.SuppressedUnderPressure() - before; got != 1 {
					t.Fatalf("SuppressedUnderPressure delta after HandleIncoming = %d, want 1 (double-counted)", got)
				}
			}
		})
	}
}

// leftOutOf reads a HandleIncoming stream to its end: the names of the test
// cases it carried, and the spans of the requests it told as left out.
func leftOutOf(t *testing.T, resp *http.Response) (names []string, left []models.LeftOutRequest) {
	t.Helper()
	_, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	mr := multipart.NewReader(resp.Body, params["boundary"])
	for {
		p, err := mr.NextPart()
		if err != nil {
			return names, left
		}
		switch p.FormName() {
		case "metadata":
			var tc models.TestCase
			if err := json.NewDecoder(p).Decode(&tc); err != nil {
				t.Fatal(err)
			}
			names = append(names, tc.Name)
		case models.LeftOutPart:
			var r models.LeftOutRequest
			if err := json.NewDecoder(p).Decode(&r); err != nil {
				t.Fatal(err)
			}
			left = append(left, r)
		}
	}
}

// A test case the stream leaves out had its calls handed on already, on the
// mock stream: its client is told its span, and why, on the test-case stream.
// One it streams is not told.
func TestHandleIncoming_TellsTheSpanOfATestCaseItLeavesOut(t *testing.T) {
	mgr := syncmgr.Get()
	mgr.SetWatermark(nil)
	t.Cleanup(func() { mgr.TakeLeftOut() })
	for _, tc := range []struct {
		name string
		lose func(tc *models.TestCase, at time.Time)
		want string
	}{
		{name: "streamed", lose: func(*models.TestCase, time.Time) {}},
		{name: "a connection it did not record", want: models.LeftOutUnrecordedConnection, lose: func(_ *models.TestCase, at time.Time) {
			mgr.RecordOrphanWindow(at, at.Add(time.Millisecond))
		}},
		{name: "answer dated before its request", want: models.LeftOutInvalidWindow, lose: func(tc *models.TestCase, at time.Time) {
			tc.HTTPResp.Timestamp = at.Add(-time.Millisecond)
		}},
		{name: "a mock of its lost", want: models.LeftOutLostMock, lose: func(tc *models.TestCase, _ time.Time) {
			tc.Name = "left-out-lost-mock"
			mgr.RevokeTestCase(tc.Name)
		}},
		{name: "a pause of the memory guard", want: models.LeftOutMemoryPressure, lose: func(tc *models.TestCase, _ time.Time) {
			// On the real clock, after every span an earlier row recorded.
			tc.HTTPReq.Timestamp = time.Now()
			mgr.SetMemoryPressure(true)
			mgr.SetMemoryPressure(false)
			tc.HTTPResp.Timestamp = time.Now()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr.TakeLeftOut()
			at := newStretch()
			c := httpCaseAt("left-out", at)
			tc.lose(c, at)
			from, to := c.HTTPReq.Timestamp, c.HTTPResp.Timestamp
			tcs := make(chan *models.TestCase, 1)
			tcs <- c
			close(tcs)
			names, left := leftOutOf(t, openStream(t, tcs))
			if tc.want == "" {
				if len(names) != 1 || len(left) != 0 {
					t.Fatalf("streamed %v and told %+v, want it streamed and nothing told", names, left)
				}
				return
			}
			if len(names) != 0 || len(left) != 1 || left[0].Reason != tc.want || left[0].Version != models.LeftOutVersion {
				t.Fatalf("streamed %v and told %+v, want nothing streamed and one %s", names, left, tc.want)
			}
			if left[0].Start.After(from) || left[0].End.Before(to) {
				t.Fatalf("told [%v, %v], want it over [%v, %v]", left[0].Start, left[0].End, from, to)
			}
		})
	}
}

// A test case dropped while no stream was open (the hand-off between two
// recording owners) is told on the stream that comes next, and one told while
// a stream is open goes at once, before any test case.
func TestHandleIncoming_TellsWhatWasLeftOutBetweenStreamsAndAsItComes(t *testing.T) {
	mgr := syncmgr.Get()
	mgr.SetWatermark(nil)
	mgr.LeftOutWake()
	mgr.TakeLeftOut()
	at := newStretch()
	mgr.TellLeftOut(at, at.Add(time.Millisecond), models.LeftOutNotHandedOn)
	tcs := make(chan *models.TestCase)
	resp := openStream(t, tcs)
	_, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	// A span that never comes ends the read, not the test run.
	bound := time.AfterFunc(streamWait, func() { _ = resp.Body.Close() })
	defer bound.Stop()
	mr := multipart.NewReader(resp.Body, params["boundary"])
	next := func() models.LeftOutRequest {
		t.Helper()
		for {
			p, err := mr.NextPart()
			if err != nil {
				t.Fatal(err)
			}
			if p.FormName() != models.LeftOutPart {
				continue
			}
			var r models.LeftOutRequest
			if err := json.NewDecoder(p).Decode(&r); err != nil {
				t.Fatal(err)
			}
			return r
		}
	}
	if r := next(); r.Reason != models.LeftOutNotHandedOn || !r.Start.Equal(at) {
		t.Fatalf("the next stream told %+v", r)
	}
	mgr.TellLeftOut(at.Add(time.Second), at.Add(2*time.Second), models.LeftOutOverSizeLimit)
	if r := next(); r.Reason != models.LeftOutOverSizeLimit || !r.Start.Equal(at.Add(time.Second)) {
		t.Fatalf("the open stream told %+v", r)
	}
	close(tcs)
}
