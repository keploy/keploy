package http

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
	"weak"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/relay"
	pUtil "go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// AnswerFault is the fault a served mock's answer ends in, for a mock whose
// own (Spec.Fault) it overrides, or nil for the mock's own. keploy enterprise
// sets one (SetAnswerFault) so the faults it writes on mocks are enacted the
// way a recorded one is (serveFault). keploy mock replay's summary names each
// served mock's own fault (Mock.FaultServed); a hook that serves another one
// names it in its own output.
type AnswerFault func(ctx context.Context, stub *models.Mock) *models.Fault

// SetAnswerFault sets the fault hook replay asks before it serves a mock's
// answer; nil leaves every mock its own fault.
func (h *HTTP) SetAnswerFault(f AnswerFault) {
	if f == nil {
		h.answerFaultHook.Store(nil)
		return
	}
	h.answerFaultHook.Store(&f)
}

// answerFault is the fault stub's answer ends in at this serve: the hook's,
// when it gives one, else the mock's own (Spec.Fault, nil for a whole answer).
// A hook cannot take a recorded fault away: its nil is the mock's own.
func (h *HTTP) answerFault(ctx context.Context, stub *models.Mock) *models.Fault {
	if hook := h.answerFaultHook.Load(); hook != nil {
		if f := (*hook)(ctx, stub); f != nil {
			return f
		}
	}
	return stub.Spec.Fault
}

// EnactFault enacts the fault stub's answer ends in at this serve
// (answerFault: the hook's, else the mock's own) on the application's
// connection, as replay of an HTTP mock does (serveFault), for a parser that
// serves an HTTP mock its own way: keploy enterprise's SQS replay, whose
// calls are recorded by this parser, faults included. It reports whether the
// call is over, the connection to be closed; false, with nothing written, for
// a whole answer or a delay that ran its course, which the caller then
// serves. Its error names why a fault cannot be enacted, with nothing served:
// the caller must not serve the answer then.
func (h *HTTP) EnactFault(ctx context.Context, clientConn net.Conn, stub *models.Mock) (over bool, err error) {
	fault := h.answerFault(ctx, stub)
	if fault == nil {
		return false, nil
	}
	return h.serveFault(ctx, nil, clientConn, stub, fault)
}

// faultResetGrace bounds how long replay waits for the application to
// acknowledge the bytes sent before a reset (relay.ResetClientOnClose): as
// long as the relay waits at record.
const faultResetGrace = relay.DefaultHalfCloseGrace

// openAtStopBodyClaimKey names stub's recorded partial body among mockDb's
// once-claims (integrations.MockMemDb.ClaimOnce). Keyed by stub.Name when
// named so a DeepCopy promotion replaces the pointer without re-delivering
// the partial body; pointer fallback covers unnamed synthetic mocks.
func openAtStopBodyClaimKey(stub *models.Mock) string {
	if stub.Name != "" {
		return "http/open-at-stop/after-head-body\x00" + stub.Name
	}
	return fmt.Sprintf("http/open-at-stop/after-head-body\x00%p", stub)
}

// openAtStopBodyOnce is the fallback tracker used only when serveFault runs
// without a mockDb (direct EnactFault callers). When a mockDb is present,
// serveFault uses mockDb.ClaimOnce so partial-body delivery is scoped to the
// store's current pass (resets across test sets and retry cycles, and is
// shared across per-connection wrappers).
type openAtStopBodyOnce struct {
	mu   sync.Mutex
	seen map[weak.Pointer[models.Mock]]struct{}
}

func (o *openAtStopBodyOnce) claimFirst(stub *models.Mock) bool {
	if stub == nil {
		return true
	}
	wp := weak.Make(stub)
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.seen == nil {
		o.seen = make(map[weak.Pointer[models.Mock]]struct{})
	}
	if _, ok := o.seen[wp]; ok {
		return false
	}
	if len(o.seen) >= 64 {
		for k := range o.seen {
			if k.Value() == nil {
				delete(o.seen, k)
			}
		}
	}
	o.seen[wp] = struct{}{}
	return true
}

// serveFault enacts fault, the way stub's call ended, on the application's
// connection, as the upstream gave it at record:
//   - reset: the head and BodyBytes of the body when the fault came after the
//     head, then a reset (SO_LINGER 0, once the application acknowledged
//     every byte, relay.ResetClientOnClose);
//   - eof: nothing, then the connection's close;
//   - truncate: the head as recorded, with its Content-Length, and BodyBytes
//     of the body, then the close;
//   - timeout: the head and BodyBytes when after the head, then nothing more,
//     the connection held (holdAnswer) until the application closes it or
//     ctx ends: its own client's timeout ends it, never a clock here;
//   - stopped_reading: the head and BodyBytes of the body, framed without
//     the end (serveStoppedReading), then nothing more, the connection held
//     as for a timeout;
//   - delay: the whole answer once Delay has passed, or nothing when ctx ends
//     first.
//
// It reports whether the call is over, the connection to be closed: every
// kind but a delay that ran its course, after which the caller serves the
// whole answer. A fault this keploy cannot enact, or a mock whose answer
// cannot carry it, is an error naming why, and nothing is served: never the
// head as a whole answer.
func (h *HTTP) serveFault(ctx context.Context, mockDb integrations.MockMemDb, clientConn net.Conn, stub *models.Mock, fault *models.Fault) (bool, error) {
	if err := fault.Validate(); err != nil {
		return true, fmt.Errorf("http: mock %q: %w", stub.Name, err)
	}
	if fault.Kind == models.FaultDelay {
		held := time.NewTimer(fault.Delay)
		defer held.Stop()
		select {
		case <-held.C:
			h.Logger.Info("served a mock's fault", zap.String("mock", stub.Name), zap.String("fault", fault.String()))
			return false, nil
		case <-ctx.Done():
			return true, nil
		}
	}
	if fault.Kind == models.FaultStoppedReading {
		return h.serveStoppedReading(ctx, clientConn, stub, fault)
	}
	effective := fault
	bodyAlreadyDelivered := false
	if fault.Kind == models.FaultTimeout && fault.OpenAtStop && fault.AfterHead && fault.BodyBytes > 0 {
		var first bool
		if mockDb != nil {
			first = mockDb.ClaimOnce(openAtStopBodyClaimKey(stub))
		} else {
			first = h.openAtStopBody.claimFirst(stub)
		}
		if !first {
			cp := *fault
			cp.BodyBytes = 0
			effective = &cp
			bodyAlreadyDelivered = true
		}
	}
	pastFIN := heldPastFIN(clientConn, effective)
	if effective.SendsHead() {
		head, bodySlice, err := h.faultHeadParts(stub, effective)
		if err != nil {
			return true, err
		}
		var werr error
		if len(bodySlice) < answerSingleWriteMax {
			if len(bodySlice) > 0 {
				head = append(head, bodySlice...)
			}
			_, werr = clientConn.Write(head)
		} else {
			bufs := net.Buffers{head, bodySlice}
			_, werr = bufs.WriteTo(clientConn)
		}
		if werr != nil {
			if ctx.Err() != nil {
				return true, nil
			}
			return true, fmt.Errorf("http: write the head of mock %q, cut short: %w", stub.Name, werr)
		}
	}
	if bodyAlreadyDelivered {
		h.Logger.Info("served a mock's fault",
			zap.String("mock", stub.Name),
			zap.String("fault", effective.String()),
			zap.Bool("body_bytes_already_delivered", true))
	} else {
		h.Logger.Info("served a mock's fault", zap.String("mock", stub.Name), zap.String("fault", effective.String()))
	}
	switch effective.Kind {
	case models.FaultReset:
		if !relay.ResetClientOnClose(ctx, clientConn, faultResetGrace) && ctx.Err() == nil {
			h.Logger.Warn("the mock's recorded reset was served as a close: the application did not acknowledge what it was sent before it, or this platform cannot reset the socket",
				zap.String("mock", stub.Name))
		}
	case models.FaultTimeout:
		h.holdAnswer(ctx, stub.Name, clientConn, pastFIN)
	}
	return true, nil
}

// faultHead is the wire bytes a fault after the head sends: stub's status
// line and headers as recorded, Content-Length and Transfer-Encoding as the
// upstream sent them (not worked out over the body, which is cut short), then
// the first BodyBytes of the body as it came on the wire: never compressed or
// rewritten here. A mock whose body is kept as a stream's frames (StreamBody:
// a recording keeps a fault's body as its bytes, HTTPSchema.MarshalYAML, and
// one an earlier keploy wrote may hold frames), whose body holds fewer bytes
// than that, or a truncate
// whose head does not frame its body (no Content-Length, not chunked: the
// application would read the cut as the body's end), is refused. A recorded
// truncate always has one: an upstream's close ends a body its head did not
// frame whole.
func (h *HTTP) faultHead(stub *models.Mock, fault *models.Fault) ([]byte, error) {
	head, bodySlice, err := h.faultHeadParts(stub, fault)
	if err != nil {
		return nil, err
	}
	if len(bodySlice) == 0 {
		return head, nil
	}
	out := make([]byte, len(head)+len(bodySlice))
	copy(out, head)
	copy(out[len(head):], bodySlice)
	return out, nil
}

// faultHeadParts formats the status line and headers separately from a
// read-only zero-copy slice of the partial body so serveFault can scatter-
// gather large partial bodies via net.Buffers without copying them.
func (h *HTTP) faultHeadParts(stub *models.Mock, fault *models.Fault) ([]byte, []byte, error) {
	name := stub.Name
	loaded, err := withResponse(stub)
	if err != nil {
		return nil, nil, err
	}
	resp := loaded.Spec.HTTPResp
	if resp == nil || resp.StatusCode == 0 {
		return nil, nil, fmt.Errorf("http: mock %q has a fault after the head (%s) and no recorded head", name, fault)
	}
	if fault.BodyBytes > 0 && len(resp.StreamBody) > 0 {
		return nil, nil, fmt.Errorf("http: mock %q: its fault sends %d body bytes and its body is kept as a stream's frames, which do not keep the bytes the upstream sent (a field's spacing, the line ends, an event cut short); record the call again", name, fault.BodyBytes)
	}
	if fault.BodyBytes > int64(len(resp.Body)) {
		return nil, nil, fmt.Errorf("http: mock %q: its fault sends %d body bytes and its body holds %d", name, fault.BodyBytes, len(resp.Body))
	}
	protoMajor, protoMinor := 1, 1
	if loaded.Spec.HTTPReq != nil {
		protoMajor, protoMinor = loaded.Spec.HTTPReq.ProtoMajor, loaded.Spec.HTTPReq.ProtoMinor
	}
	header := pkg.ToWireHTTPHeader(resp.Header, resp.HeaderLineLengths)
	if fault.Kind == models.FaultTruncate && header.Get("Content-Length") == "" && header.Get("Transfer-Encoding") == "" {
		return nil, nil, fmt.Errorf("http: mock %q: its answer is cut short (%s) and its head has no Content-Length or Transfer-Encoding, so the application would read the cut as the body's end; give the head the whole body's Content-Length", name, fault)
	}
	headCap := 256
	if fault.BodyBytes < answerSingleWriteMax {
		headCap += int(fault.BodyBytes)
	}
	out := make([]byte, 0, headCap)
	out = append(out, "HTTP/"...)
	out = strconv.AppendInt(out, int64(protoMajor), 10)
	out = append(out, '.')
	out = strconv.AppendInt(out, int64(protoMinor), 10)
	out = append(out, ' ')
	out = strconv.AppendInt(out, int64(resp.StatusCode), 10)
	out = append(out, ' ')
	out = append(out, reasonPhrase(resp)...)
	out = append(out, "\r\n"...)
	for key, values := range header {
		for _, value := range values {
			out = appendHeaderLine(out, key, value)
		}
	}
	out = append(out, "\r\n"...)
	var bodySlice []byte
	if fault.BodyBytes > 0 {
		bodySlice = readOnlyStringBytes(resp.Body)[:fault.BodyBytes]
	}
	return out, bodySlice, nil
}

// serveStoppedReading enacts a stopped_reading fault (models.FaultStoppedReading)
// on the application's connection: stub's head and the first BodyBytes of its
// body, framed without the end (encodeAnswer, held), as far as the app read
// them at record, then nothing more, the connection held until the app closes
// it or ctx ends (holdUntilClosed), as the app closed it at record. An app
// that had all it wanted closes again; one that gave up on the rest (a stream
// it abandoned, its own timeout) waits on it again. An answer with no body by
// rule (to a HEAD, a 1xx, 204 or 304) is whole once its head is: nothing is
// written, and false tells the caller to serve it whole.
func (h *HTTP) serveStoppedReading(ctx context.Context, clientConn net.Conn, stub *models.Mock, fault *models.Fault) (bool, error) {
	name := stub.Name
	loaded, err := withResponse(stub)
	if err != nil {
		return true, err
	}
	resp := loaded.Spec.HTTPResp
	if resp == nil || resp.StatusCode == 0 {
		return true, fmt.Errorf("http: mock %q has a fault after the head (%s) and no recorded head", name, fault)
	}
	method := ""
	if loaded.Spec.HTTPReq != nil {
		method = string(loaded.Spec.HTTPReq.Method)
	}
	if responseHasNoBody(method, resp.StatusCode) {
		return false, nil
	}
	bodyLen := int64(len(resp.EffectiveBodyBytes()))
	if fault.BodyBytes > bodyLen {
		return true, fmt.Errorf("http: mock %q: its fault sends %d body bytes and its body holds %d", name, fault.BodyBytes, bodyLen)
	}
	read := func(header http.Header, body string) (http.Header, string) {
		return header, body[:fault.BodyBytes]
	}
	pastFIN := heldPastFIN(clientConn, fault)
	if _, _, err := h.writeAnswer(ctx, clientConn, loaded, read, fault, nil); err != nil {
		if ctx.Err() != nil {
			return true, nil
		}
		return true, fmt.Errorf("http: write what the app read of mock %q, cut short: %w", name, err)
	}
	h.Logger.Info("served a mock's fault", zap.String("mock", name), zap.String("fault", fault.String()))
	h.holdAnswer(ctx, name, clientConn, pastFIN)
	return true, nil
}

// heldPastFIN reports whether the hold of fault's answer on c holds past the
// application's FIN (holdUntilClosed). It does for a fault whose recording
// found the app had ended its side first (models.Fault.AppEndedFirst): that
// FIN may have been a half-close (shutdown(SHUT_WR), Node's socket.end(data))
// after which the app read on, and so may the one it sends at replay, before
// the answer or after it. That is known from the record alone, with no look
// at c, so the app's FIN cannot race it. For a fault without the mark
// (written by hand, or by a keploy that did not record it), it does only
// where the app's FIN (or a reset) is already in on c before the serve
// writes, c's socket asked at once (pUtil.PeerGone); where c's socket cannot
// be asked (a wrapper with no socket under it), the app's FIN ends the hold,
// as before.
func heldPastFIN(c net.Conn, fault *models.Fault) bool {
	if fault.AppEndedFirst {
		return true
	}
	gone, _ := pUtil.PeerGone(c)
	return gone
}

// holdAnswer holds c (holdUntilClosed) once an answer served from the
// recording named name is written. pastFIN (heldPastFIN) says the app's FIN
// may be a half-close: the hold then outlasts it, until a reset, ctx's end,
// a later answer of the same recording held (heldAnswers), or a teardown
// drain of the connection's close (integrations.HoldPastFIN).
func (h *HTTP) holdAnswer(ctx context.Context, name string, c net.Conn, pastFIN bool) {
	outlived, done := h.held.hold(ctx, name)
	defer done()
	var past context.Context
	if pastFIN {
		past = outlived
	}
	holdUntilClosed(ctx, c, past)
}

// holdUntilClosed reads, and drops, what the application sends on c until it
// closes c or ctx ends (decodeHTTP's InterruptOnDone ends the read then): a
// timeout answers nothing more, and it is the application's own client that
// gives up. A past that is not nil says the app's FIN may be a half-close
// (heldPastFIN), after which it reads on, not its close: the end of c's
// stream does not let the app go then. Only a reset, past's end (ctx's, or
// a later answer of the same recording held: heldAnswers), or a teardown
// drain of the connection's close (integrations.HoldPastFIN) ends the hold
// (pUtil.AwaitPeerReset; past alone where c's socket cannot be asked): an app
// that half-closed and then gave up sends nothing more, and waits until its
// own timeout as it did at record. Meanwhile the connection is marked idle
// (integrations.MarkIdle): its handler waits on the app, and holds no work a
// test's end waits for.
func holdUntilClosed(ctx context.Context, c net.Conn, past context.Context) {
	var buf [512]byte
	for ctx.Err() == nil {
		if _, err := c.Read(buf[:]); err != nil {
			if past != nil && errors.Is(err, io.EOF) {
				holdCtx, cancelHold := context.WithCancel(past)
				releaseDrain := integrations.HoldPastFIN(ctx, cancelHold)
				if holdCtx.Err() == nil {
					releaseIdle := integrations.MarkIdle(ctx)
					pUtil.AwaitPeerReset(holdCtx, c)
					releaseIdle()
				}
				releaseDrain()
				cancelHold()
			}
			return
		}
	}
}
