package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// idleRestParser reads an initial client frame (for example a Redis PING or an
// HTTP/2 WINDOW_UPDATE) without emitting a mock or clearing pending work, then
// blocks in ClientStream.ReadChunk waiting for the next request. When a later
// request arrives after a long idle rest, it emits a mock and signals done.
type idleRestParser struct {
	stubParser
	firstRead   chan struct{}
	secondEmits *atomic.Int32
	secondDone  chan struct{}
}

func (idleRestParser) IsV2() bool { return true }

func (p idleRestParser) RecordOutgoing(_ context.Context, s *integrations.RecordSession) error {
	if _, err := s.V2.ClientStream.ReadChunk(); err != nil {
		return err
	}
	close(p.firstRead)

	// Block waiting for the post-rest request without clearing pending work.
	ch, err := s.V2.ClientStream.ReadChunk()
	if err != nil {
		return err
	}
	m := &models.Mock{Kind: models.HTTP, Name: "after-rest"}
	m.Spec.ReqTimestampMock = ch.ReadAt
	m.Spec.ResTimestampMock = time.Now()
	if err := s.V2.EmitMock(m); err != nil {
		return err
	}
	p.secondEmits.Add(1)
	close(p.secondDone)

	// Drain until connection or recording close so the parser stays alive cleanly.
	for {
		if _, err := s.V2.ClientStream.ReadChunk(); err != nil {
			return nil
		}
	}
}

// TestRecordViaSupervisor_IdleCaughtUpParserSurvivesLongRestAndRecordsAfter
// exercises the real recordViaSupervisor wiring (Supervisor + Relay.CaughtUp).
// A parser that consumed a non-mock client frame (leaving pending=true) and
// sits blocked in ReadChunk for >3 HangBudgets must not be retired as hung,
// and the request sent after the rest must record cleanly with no orphan span.
func TestRecordViaSupervisor_IdleCaughtUpParserSurvivesLongRestAndRecordsAfter(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	parser := idleRestParser{
		firstRead:   make(chan struct{}),
		secondEmits: &atomic.Int32{},
		secondDone:  make(chan struct{}),
	}
	// scale=200 compresses the 60s default HangBudget to 300ms wall time.
	h := newStopHarnessWithClock(t, parser, zap.New(core), newScaledClock(200))

	h.send(t, "PING\r\n")
	waitFor(t, parser.firstRead, "parser never read initial frame")

	// Rest for >3 HangBudgets (~220s runnable time at scale=200).
	time.Sleep(1100 * time.Millisecond)

	if n := logs.FilterMessageSnippet("parser retired").Len(); n != 0 {
		t.Fatalf("idle caught-up parser was retired %d time(s) during long rest", n)
	}

	req := h.send(t, "GET /after-rest HTTP/1.1\r\n\r\n")
	waitFor(t, parser.secondDone, "post-rest request was never recorded")
	if got := parser.secondEmits.Load(); got != 1 {
		t.Fatalf("emitted %d mocks after rest, want 1", got)
	}
	if over, _ := h.mgr.WasMockOrphanedInWindow(req.sent, req.arrived); over {
		t.Fatal("post-rest request fell into an orphan span")
	}

	h.end(t)
	noWarns(t, logs)
}

// slowUpstreamParser reads a client request (leaving pending=true) and then
// blocks on DestStream.ReadChunk waiting for a slow upstream response (such as
// SELECT SLEEP(90) or a slow LLM reply).
type slowUpstreamParser struct {
	stubParser
	reqRead  chan struct{}
	emitted  *atomic.Int32
	respDone chan struct{}
}

func (slowUpstreamParser) IsV2() bool { return true }

func (p slowUpstreamParser) RecordOutgoing(_ context.Context, s *integrations.RecordSession) error {
	req, err := s.V2.ClientStream.ReadChunk()
	if err != nil {
		return err
	}
	close(p.reqRead)

	resp, err := s.V2.DestStream.ReadChunk()
	if err != nil {
		return err
	}
	m := &models.Mock{Kind: models.HTTP, Name: "slow-upstream"}
	m.Spec.ReqTimestampMock = req.ReadAt
	m.Spec.ResTimestampMock = resp.ReadAt
	if err := s.V2.EmitMock(m); err != nil {
		return err
	}
	p.emitted.Add(1)
	close(p.respDone)

	for {
		if _, err := s.V2.ClientStream.ReadChunk(); err != nil {
			return nil
		}
	}
}

// TestRecordViaSupervisor_SlowUpstreamAnswerSurvivesLongWait proves that a
// parser that read the client request and waits >3 HangBudgets in ReadChunk
// for a silent upstream (e.g. SELECT SLEEP(90) or a slow LLM reply) is caught
// up rather than hung, and records the response cleanly when it arrives.
func TestRecordViaSupervisor_SlowUpstreamAnswerSurvivesLongWait(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	parser := slowUpstreamParser{
		reqRead:  make(chan struct{}),
		emitted:  &atomic.Int32{},
		respDone: make(chan struct{}),
	}
	h := newStopHarnessWithClock(t, parser, zap.New(core), newScaledClock(200))

	// Drain clientApp so relay writes from destSvc never block on socket buffers.
	go func() { _, _ = io.Copy(io.Discard, h.clientApp) }()

	req := h.send(t, "SELECT SLEEP(90)\n")
	waitFor(t, parser.reqRead, "parser never read slow-upstream request")

	// Server stays silent for >3 HangBudgets (~220s runnable time at scale=200).
	time.Sleep(1100 * time.Millisecond)

	if n := logs.FilterMessageSnippet("parser retired").Len(); n != 0 {
		t.Fatalf("parser waiting on slow upstream was retired %d time(s)", n)
	}

	if _, err := h.destSvc.Write([]byte("OK\n")); err != nil {
		t.Fatalf("destSvc write: %v", err)
	}
	waitFor(t, parser.respDone, "slow upstream response was never recorded")
	if got := parser.emitted.Load(); got != 1 {
		t.Fatalf("emitted %d mocks, want 1", got)
	}
	if over, _ := h.mgr.WasMockOrphanedInWindow(req.sent, time.Now()); over {
		t.Fatal("slow upstream exchange fell into an orphan span")
	}

	h.end(t)
	noWarns(t, logs)
}

// TestRecordViaSupervisor_RealStallWithUnreadBytesStillRetired confirms that a
// genuinely stuck parser that leaves teed client bytes unread is still retired
// as StatusHung.
func TestRecordViaSupervisor_RealStallWithUnreadBytesStillRetired(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	parser := behindAtTheStopParser{stuck: stuckUntilTheEnd(t), lost: &atomic.Int64{}, out: make(chan int, 1)}
	h := newStopHarnessWithClock(t, parser, zap.New(core), newScaledClock(200))

	h.send(t, "GET /stalled HTTP/1.1\r\n\r\n")
	waitUntilT(t, 10*time.Second, "hang watchdog retires stuck parser with unread bytes", func() bool {
		return logs.FilterMessageSnippet("parser retired").Len() > 0
	})
	retired := logs.FilterMessageSnippet("parser retired").All()
	if got := retired[0].ContextMap()["status"]; got != "hung" {
		t.Fatalf("retired status=%v, want hung", got)
	}
	h.end(t)
}

// pipelinedReadParser models a tokio-postgres pipelined second query: it reads
// query 1 from ClientStream, leaves query 2 unread on ClientStream while
// reading a long stream of response chunks on DestStream, and only reads query
// 2 after the server stream ends.
type pipelinedReadParser struct {
	stubParser
	gotQ1   chan struct{}
	gotQ2   chan struct{}
	respCnt *atomic.Int32
}

func (pipelinedReadParser) IsV2() bool { return true }

func (p pipelinedReadParser) RecordOutgoing(_ context.Context, s *integrations.RecordSession) error {
	var cbuf []byte
	readLine := func() error {
		for !bytes.Contains(cbuf, []byte("\n")) {
			ch, err := s.V2.ClientStream.ReadChunk()
			if err != nil {
				return err
			}
			cbuf = append(cbuf, ch.Bytes...)
		}
		idx := bytes.IndexByte(cbuf, '\n')
		cbuf = cbuf[idx+1:]
		return nil
	}

	if err := readLine(); err != nil {
		return err
	}
	close(p.gotQ1)

	// Read server rows without touching ClientStream (where Q2 sits unread).
	var dbuf []byte
	for !bytes.Contains(dbuf, []byte("DONE\n")) {
		ch, err := s.V2.DestStream.ReadChunk()
		if err != nil {
			return err
		}
		p.respCnt.Add(1)
		dbuf = append(dbuf, ch.Bytes...)
	}

	// Now read pipelined Q2 from ClientStream.
	if err := readLine(); err != nil {
		return err
	}
	close(p.gotQ2)

	for {
		if _, err := s.V2.ClientStream.ReadChunk(); err != nil {
			return nil
		}
	}
}

// TestRecordViaSupervisor_AlternatingStreamsGuard_PipelinedRead guards against
// regressing healthy alternating-stream parsers (a pipelined second query
// sitting unread on ClientStream for >3 HangBudgets while DestStream keeps
// streaming rows) using the real Relay.CaughtUp.
func TestRecordViaSupervisor_AlternatingStreamsGuard_PipelinedRead(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	parser := pipelinedReadParser{
		gotQ1:   make(chan struct{}),
		gotQ2:   make(chan struct{}),
		respCnt: &atomic.Int32{},
	}
	h := newStopHarnessWithClock(t, parser, zap.New(core), newScaledClock(200))
	go func() { _, _ = io.Copy(io.Discard, h.clientApp) }()

	h.send(t, "Q1\n")
	waitFor(t, parser.gotQ1, "parser never read Q1")
	// Send pipelined Q2, which sits unread on ClientStream during the row stream.
	h.send(t, "Q2\n")

	// Stream server rows for >3 HangBudgets (~1.1s wall = ~220s runnable at scale=200),
	// spacing chunks below the 300ms wall HangBudget so BumpActivity keeps firing.
	for i := 0; i < 20; i++ {
		if _, err := h.destSvc.Write([]byte("ROW\n")); err != nil {
			t.Fatalf("destSvc row %d: %v", i, err)
		}
		time.Sleep(60 * time.Millisecond)
	}
	if _, err := h.destSvc.Write([]byte("DONE\n")); err != nil {
		t.Fatalf("destSvc DONE: %v", err)
	}

	waitFor(t, parser.gotQ2, "parser never read pipelined Q2 after row stream")
	if n := logs.FilterMessageSnippet("parser retired").Len(); n != 0 {
		t.Fatalf("healthy pipelined-read parser was retired %d time(s)", n)
	}
	h.end(t)
	noWarns(t, logs)
}

// expect100UploadParser models a curl Expect: 100-continue upload: it reads
// client upload chunks for >3 HangBudgets while the server's 100 response sits
// unread on DestStream, and reads DestStream only after END.
type expect100UploadParser struct {
	stubParser
	gotEnd  chan struct{}
	gotResp chan struct{}
}

func (expect100UploadParser) IsV2() bool { return true }

func (p expect100UploadParser) RecordOutgoing(_ context.Context, s *integrations.RecordSession) error {
	var cbuf []byte
	for !bytes.Contains(cbuf, []byte("END\n")) {
		ch, err := s.V2.ClientStream.ReadChunk()
		if err != nil {
			return err
		}
		cbuf = append(cbuf, ch.Bytes...)
	}
	close(p.gotEnd)

	var dbuf []byte
	for !bytes.Contains(dbuf, []byte("100 Continue\r\n\r\n")) {
		ch, err := s.V2.DestStream.ReadChunk()
		if err != nil {
			return err
		}
		dbuf = append(dbuf, ch.Bytes...)
	}
	close(p.gotResp)

	for {
		if _, err := s.V2.ClientStream.ReadChunk(); err != nil {
			return nil
		}
	}
}

// TestRecordViaSupervisor_AlternatingStreamsGuard_Expect100Upload guards
// against regressing healthy alternating-stream parsers (a server 100 Continue
// sitting unread on DestStream for >3 HangBudgets while ClientStream keeps
// uploading body chunks) using the real Relay.CaughtUp.
func TestRecordViaSupervisor_AlternatingStreamsGuard_Expect100Upload(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	parser := expect100UploadParser{
		gotEnd:  make(chan struct{}),
		gotResp: make(chan struct{}),
	}
	h := newStopHarnessWithClock(t, parser, zap.New(core), newScaledClock(200))
	go func() { _, _ = io.Copy(io.Discard, h.clientApp) }()

	// Server sends 100 Continue early; it sits unread on DestStream throughout the upload.
	if _, err := h.destSvc.Write([]byte("HTTP/1.1 100 Continue\r\n\r\n")); err != nil {
		t.Fatalf("destSvc 100: %v", err)
	}

	// Upload client chunks for >3 HangBudgets (~1.1s wall = ~220s runnable at scale=200).
	for i := 0; i < 20; i++ {
		if _, err := h.clientApp.Write([]byte("BODY\n")); err != nil {
			t.Fatalf("clientApp body %d: %v", i, err)
		}
		time.Sleep(60 * time.Millisecond)
	}
	h.send(t, "END\n")

	waitFor(t, parser.gotEnd, "parser never read upload END")
	waitFor(t, parser.gotResp, "parser never read 100 Continue after upload")
	if n := logs.FilterMessageSnippet("parser retired").Len(); n != 0 {
		t.Fatalf("healthy upload parser was retired %d time(s)", n)
	}
	h.end(t)
	noWarns(t, logs)
}

// reportStoppedThenErrParser reads the first client chunk, waits until
// proceed is closed (so a second client chunk is queued unread before the
// stop), calls ReportStoppedOn (which stamps StoppedAt), and returns a
// non-ErrReported error.
type reportStoppedThenErrParser struct {
	stubParser
	firstRead chan struct{}
	proceed   <-chan struct{}
	exited    chan struct{}
}

func (reportStoppedThenErrParser) IsV2() bool { return true }

func (p reportStoppedThenErrParser) RecordOutgoing(_ context.Context, s *integrations.RecordSession) error {
	defer close(p.exited)
	ch, err := s.V2.ClientStream.ReadChunk()
	if err != nil {
		return err
	}
	close(p.firstRead)
	<-p.proceed
	s.V2.ReportStoppedOn(models.HTTP, ch.ReadAt, "framing lost")
	return errors.New("framing lost (not ErrReported)")
}

// TestRecordViaSupervisor_ReportStoppedOnWithNonErrReportedStaysUnlabeled
// proves that when a parser stops via ReportStoppedOn and then returns a
// non-ErrReported error, neither the unread-request spans recorded by
// parserReturned nor post-idle spans opened by UnrecordedConn.Note acquire a
// "parser error" label.
func TestRecordViaSupervisor_ReportStoppedOnWithNonErrReportedStaysUnlabeled(t *testing.T) {
	proceed := make(chan struct{})
	parser := reportStoppedThenErrParser{
		firstRead: make(chan struct{}),
		proceed:   proceed,
		exited:    make(chan struct{}),
	}
	h := newStopHarnessWithClock(t, parser, zap.NewNop(), nil)

	h.send(t, "REQ1\n")
	waitFor(t, parser.firstRead, "parser never read REQ1")

	// Queue REQ2 before the stop so parserReturned records a closed span for it.
	req2 := h.send(t, "REQ2\n")
	close(proceed)
	waitFor(t, parser.exited, "parser never returned after ReportStoppedOn")

	// Wait past UnrecordedIdleGrace (1s) + check interval (250ms) so the
	// initial span closes for idleness, then send REQ3 on the live passthrough
	// connection to reopen a post-idle span via UnrecordedConn.Note.
	time.Sleep(1400 * time.Millisecond)
	req3 := h.send(t, "REQ3\n")
	h.end(t)

	for _, tc := range []struct {
		name string
		req  sentRequest
	}{
		{"unread-before-stop", req2},
		{"post-idle-reopened", req3},
	} {
		if over, _ := h.mgr.WasMockOrphanedInWindow(tc.req.sent, tc.req.arrived); !over {
			t.Errorf("%s: WasMockOrphanedInWindow = false, want true", tc.name)
		}
		if srcs := h.mgr.OrphanSourcesInWindow(tc.req.sent, tc.req.arrived); len(srcs) != 0 {
			t.Errorf("%s: OrphanSourcesInWindow = %+v, want empty (must not leak parser error after ReportStoppedOn)", tc.name, srcs)
		}
	}
}
