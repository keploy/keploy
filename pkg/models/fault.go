package models

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A Fault on a mock says how the call ended without its whole answer: the
// upstream reset the connection, closed it, sent part of the answer, or sent
// nothing before the application gave up. A recorded fault is what the
// upstream did at record, as the application saw it; replay gives the
// application the same fault for the same request.
//
// The answer's head, when the upstream sent one before the fault (truncate,
// or AfterHead), is the mock's response as recorded: its status line, its
// reason phrase and its headers, Content-Length as the upstream sent it, and
// the BodyBytes of its body the upstream sent. A stopped_reading fault's is a
// whole answer's instead, the fault keeping how the upstream framed the body
// (FaultStoppedReading).
//
// The format is closed: a kind this keploy does not know, or a field a kind
// does not take, is refused by Validate with the reason named, never served
// as some other fault or as a whole answer.
//
// On disk, on an HTTP mock's spec:
//
//	fault:
//	    kind: truncate
//	    body_bytes: 10
//	    observed: unexpected EOF
type Fault struct {
	// Kind is how the call ended.
	Kind FaultKind `json:"kind" yaml:"kind" bson:"kind"`
	// AfterHead: the upstream sent the answer's head (status line and
	// headers) and BodyBytes of its body before the fault. For reset and
	// timeout, and always for stopped_reading: a truncate always sends the
	// head, an eof never does (an eof after the head is a truncate).
	AfterHead bool `json:"after_head,omitempty" yaml:"after_head,omitempty" bson:"after_head,omitempty"`
	// BodyBytes is how many bytes of the body the upstream sent before the
	// fault, once it had sent the head.
	BodyBytes int64 `json:"body_bytes,omitempty" yaml:"body_bytes,omitempty" bson:"body_bytes,omitempty"`
	// ContentLength, for stopped_reading, is the Content-Length the upstream
	// sent the answer's head with, which replay sends it with: 0 for a head
	// with none. The mock's response carries the length of what the
	// application read instead, for a reader that drops the fault.
	ContentLength int64 `json:"content_length,omitempty" yaml:"content_length,omitempty" bson:"content_length,omitempty"`
	// Chunked, for stopped_reading: the upstream sent the body chunked,
	// which replay sends it as. A head with neither this nor a
	// ContentLength left the body to the connection's close to end.
	Chunked bool `json:"chunked,omitempty" yaml:"chunked,omitempty" bson:"chunked,omitempty"`
	// AppEndedFirst, for stopped_reading and timeout: at record the
	// application had ended its side (its FIN, or a reset) before the
	// upstream's end reached it, and the call was judged by that end. A FIN
	// cannot say whether the application closed or only half-closed
	// (shutdown(SHUT_WR)) and read on, so at replay its FIN, before the
	// answer or after it, does not end the hold: only a reset, the run's
	// end, or a later answer served from the same mock and held does. A
	// fault without it (written by hand, or by a keploy that did not record
	// it) ends the hold at the application's FIN, unless its socket says
	// that FIN was in before the answer was written.
	AppEndedFirst bool `json:"app_ended_first,omitempty" yaml:"app_ended_first,omitempty" bson:"app_ended_first,omitempty"`
	// OpenAtStop, for timeout: the call was still waiting for its answer when
	// the recording ended (the stop, or the application's own exit): for its
	// first byte, or, with AfterHead, for the rest of an answer whose head
	// (and BodyBytes of its body) the upstream had sent and was holding the
	// rest of (a long-poll that answers its head at once). Replay sends what
	// was sent and holds the connection until the application closes it or
	// the run ends.
	OpenAtStop bool `json:"open_at_stop,omitempty" yaml:"open_at_stop,omitempty" bson:"open_at_stop,omitempty"`
	// ClientClosedAt, for a no-head timeout with AppEndedFirst, is the capture
	// instant when the application closed its side of the connection
	// (Session.ClientEndAt). Kept separate from ResTimestampMock so the
	// in-flight rule (which reads ResTimestampMock for every HTTP mock) is
	// unchanged for abandoned HTTP calls, while window derivation can tell
	// whether an IdleAfterWindow call was cancelled in-window or after the
	// window ended.
	ClientClosedAt time.Time `json:"client_closed_at,omitzero" yaml:"client_closed_at,omitempty" bson:"client_closed_at,omitempty"`
	// Delay, for a delay, is how long the whole answer is held before it is
	// sent, bounded by the run. Only a delay takes one.
	Delay time.Duration `json:"delay,omitempty" yaml:"delay,omitempty" bson:"delay,omitempty"`
	// Observed is what the recorder saw, for a reader ("read: connection
	// reset by peer"). Replay does not read it.
	Observed string `json:"observed,omitempty" yaml:"observed,omitempty" bson:"observed,omitempty"`
	// Messages, on a gRPC call, is how many of its response messages went
	// out before the fault, after its headers (AfterHead): a gRPC answer is
	// counted in messages, not bytes (BodyBytes is HTTP's).
	Messages int `json:"messages,omitempty" yaml:"messages,omitempty" bson:"messages,omitempty"`
}

// FaultKind is how a call ended without its whole answer.
type FaultKind string

const (
	// FaultReset: the upstream reset the connection; the application read
	// ECONNRESET. Before any byte of an answer, or after the head and
	// BodyBytes of the body (AfterHead).
	FaultReset FaultKind = "reset"
	// FaultEOF: the upstream closed the connection (a FIN) before any byte
	// of an answer; the application read the end of the stream.
	FaultEOF FaultKind = "eof"
	// FaultTimeout: no answer came, or no more of one after the head and
	// BodyBytes of the body (AfterHead), before the application closed the
	// connection: its own client gave up. It is the application's close that
	// ends it, never a clock: replay answers nothing more and holds the
	// connection until the application closes it or the run ends; one
	// recorded with AppEndedFirst, until a reset, the run's end, or a later
	// answer served from the same mock and held.
	FaultTimeout FaultKind = "timeout"
	// FaultTruncate: the upstream sent the head, with the Content-Length it
	// sent, and BodyBytes of the body, then closed the connection.
	FaultTruncate FaultKind = "truncate"
	// FaultStoppedReading: the application read the answer's head and
	// BodyBytes of its body, then stopped reading and closed the connection,
	// whether the upstream sent more after that or nothing: what it read is
	// all it had, its end never. Its mock's response is a whole answer's,
	// the body as far as the application read it, decoded, with a
	// Content-Length of its size and no Transfer-Encoding, so a reader of
	// the mock that drops the fault serves it whole. The fault keeps how
	// the upstream framed the body (ContentLength, Chunked). Replay sends
	// that head framed so, and the body without its end: under the
	// upstream's Content-Length, which it does not reach; as one chunk with
	// no last chunk; or, framed by the close, as it is; a compressed body
	// flushed, not ended. Then it holds the connection until the
	// application closes it or the run ends (with AppEndedFirst, as a
	// recording writes it, until a reset, the run's end, or a later answer
	// served from the same mock and held), never ended by a clock.
	// AfterHead always.
	FaultStoppedReading FaultKind = "stopped_reading"
	// FaultDelay: the whole answer, sent once Delay has passed. A recording
	// holds none (a record makes no verdict on wall-clock time); a delay is
	// written by hand or by a tool, and replay bounds it by the run.
	FaultDelay FaultKind = "delay"
)

// ErrFaultUnsupported marks a fault this keploy cannot enact: a kind or a
// field of a newer format, or a fault on a call of a protocol it enacts no
// faults for.
var ErrFaultUnsupported = errors.New("unsupported fault")

// SendsHead reports whether the fault comes after the answer's head: the
// head is sent before it.
func (f *Fault) SendsHead() bool {
	return f.Kind == FaultTruncate || f.AfterHead
}

// Validate checks the fault is one this keploy can enact, spelled the one way
// the format has for it. The error names what is wrong.
func (f *Fault) Validate() error {
	if f == nil {
		return nil
	}
	switch f.Kind {
	case FaultReset, FaultTimeout:
	case FaultStoppedReading:
		if !f.AfterHead {
			return fmt.Errorf("fault stopped_reading without after_head: an application that closed before the head came had no answer; write kind timeout")
		}
		if f.ContentLength < 0 {
			return fmt.Errorf("fault stopped_reading with content_length %d: a length sent is not negative; leave it out for a head that sent none", f.ContentLength)
		}
		if f.ContentLength > 0 && f.Chunked {
			return fmt.Errorf("fault stopped_reading with content_length and chunked: a head frames its body one way; keep the one the upstream sent")
		}
	case FaultEOF:
		if f.AfterHead {
			return fmt.Errorf("fault eof with after_head: an upstream that closed after the head truncated the answer; write kind truncate")
		}
	case FaultTruncate:
		if f.AfterHead {
			return fmt.Errorf("fault truncate with after_head: a truncate always sends the head; leave after_head out")
		}
	case FaultDelay:
		if f.Delay <= 0 {
			return fmt.Errorf("fault delay of %s: a delay holds the answer for a positive duration", f.Delay)
		}
		if f.AfterHead || f.BodyBytes != 0 || f.ContentLength != 0 || f.Chunked || f.AppEndedFirst || f.OpenAtStop || !f.ClientClosedAt.IsZero() {
			return fmt.Errorf("fault delay with after_head, body_bytes, content_length, chunked, app_ended_first, open_at_stop or client_closed_at: a delay sends the whole answer")
		}
		return nil
	case "":
		return fmt.Errorf("fault with no kind: write one of reset, eof, timeout, truncate, stopped_reading, delay")
	default:
		return fmt.Errorf("%w: fault kind %q is not one this keploy knows (reset, eof, timeout, truncate, stopped_reading, delay); upgrade keploy", ErrFaultUnsupported, f.Kind)
	}
	if f.Delay != 0 {
		return fmt.Errorf("fault %s with a delay: only kind delay takes one", f.Kind)
	}
	if f.Kind != FaultStoppedReading && (f.ContentLength != 0 || f.Chunked) {
		return fmt.Errorf("fault %s with content_length or chunked: only kind stopped_reading takes them; its head is the mock's response as the upstream sent it", f.Kind)
	}
	if f.AppEndedFirst && f.Kind != FaultStoppedReading && f.Kind != FaultTimeout {
		return fmt.Errorf("fault %s with app_ended_first: only kinds stopped_reading and timeout take it; the upstream's end judged this call", f.Kind)
	}
	if f.OpenAtStop {
		if f.Kind != FaultTimeout {
			return fmt.Errorf("fault %s with open_at_stop: only kind timeout takes it", f.Kind)
		}
		if f.AppEndedFirst {
			return fmt.Errorf("fault timeout with open_at_stop and app_ended_first: the recording's end cut the call, not the application giving up")
		}
	}
	if !f.ClientClosedAt.IsZero() && (f.Kind != FaultTimeout || !f.AppEndedFirst || f.AfterHead || f.OpenAtStop) {
		return fmt.Errorf("fault %s with client_closed_at: only a no-head timeout with app_ended_first takes it", f.Kind)
	}
	if f.BodyBytes < 0 {
		return fmt.Errorf("fault %s with body_bytes %d: a count of bytes sent is not negative", f.Kind, f.BodyBytes)
	}
	if f.BodyBytes > 0 && !f.SendsHead() {
		return fmt.Errorf("fault %s with body_bytes %d and no head: body bytes come after the head; set after_head", f.Kind, f.BodyBytes)
	}
	return nil
}

// String says what the application gets from an HTTP call's fault, for
// output and summaries: "upstream reset after 0 bytes", "upstream sent the
// head and 10 body bytes, then closed". A gRPC call's is GRPCString.
func (f *Fault) String() string {
	if f == nil {
		return ""
	}
	sent := "0 bytes"
	if f.SendsHead() {
		sent = fmt.Sprintf("the head and %d body bytes", f.BodyBytes)
	}
	switch f.Kind {
	case FaultReset:
		return "upstream reset after " + sent
	case FaultEOF:
		return "upstream closed with no answer"
	case FaultTimeout:
		if f.AfterHead && f.OpenAtStop {
			return "open when the recording stopped: upstream sent " + sent + ", held until the application closed"
		}
		if f.AfterHead {
			return "upstream sent " + sent + ", then nothing until the application closed"
		}
		if f.OpenAtStop {
			return "open when the recording stopped: no answer, held until the application closed"
		}
		return "no answer until the application closed"
	case FaultTruncate:
		return "upstream sent " + sent + ", then closed"
	case FaultStoppedReading:
		return "the application read " + sent + ", then stopped reading and closed"
	case FaultDelay:
		return "answer held " + f.Delay.String()
	}
	return fmt.Sprintf("fault %q", string(f.Kind))
}

// HTTPFault is the kind an HTTP mock whose answer ends in a fault is written
// under, on disk only: read back, it is an HTTP mock (HTTP) with its
// Spec.Fault. A keploy that knows no faults (v3.6.204 and older) reads
// `kind: Http`, ignores the `fault:` block, and serves the head and the
// partial body as a whole answer; the same document under a kind it does not
// know is one it skips, saying it was recorded by a newer keploy, so the
// call misses. TestFaultMockKindHasNoHyphen keeps it out of the "-" kinds an
// open-source keploy skips without a word.
const HTTPFault Kind = "HttpFault"

// GRPCFault is HTTPFault for a gRPC mock: the kind a gRPC mock whose answer
// ends in a fault is written under, on disk only. Read back, it is a gRPC
// mock (GRPC_EXPORT) with its Spec.Fault. A keploy older than gRPC faults
// would read `kind: gRPC` and serve the answer whole; it skips this kind,
// which it does not know. This keploy skips it too unless its gRPC mock
// server enacts faults (FaultEnacted).
const GRPCFault Kind = "GrpcFault"

// HTTP2Fault is HTTPFault for an HTTP/2 mock: the kind an HTTP/2 mock whose
// answer ends in a fault (such as an open-at-stop long-poll stream) is written
// under, on disk only. Read back, it is an HTTP/2 mock (HTTP2) with its
// Spec.Fault. A keploy older than HTTP/2 faults skips this kind instead of
// serving a missing or partial response as a whole answer.
const HTTP2Fault Kind = "Http2Fault"

// faultDiskKinds maps a kind whose faults keploy enacts to the kind a mock
// of it with a fault is written under.
var faultDiskKinds = map[Kind]Kind{HTTP: HTTPFault, HTTP2: HTTP2Fault, GRPC_EXPORT: GRPCFault}

// FaultBaseKind is the kind a fault kind's document is read as (HTTP for
// HTTPFault, GRPC_EXPORT for GRPCFault); ok is false for another kind.
func FaultBaseKind(docKind Kind) (Kind, bool) {
	for base, disk := range faultDiskKinds {
		if disk == docKind {
			return base, true
		}
	}
	return "", false
}

// EnactsFaults reports whether kind is one keploy enacts faults on, written
// either way: its own kind, or its fault kind.
func EnactsFaults(kind Kind) bool {
	if _, ok := faultDiskKinds[kind]; ok {
		return true
	}
	_, ok := FaultBaseKind(kind)
	return ok
}

// DiskKind is the kind m is written under: its fault kind (HTTPFault,
// GRPCFault) for a mock of a kind keploy enacts faults on that has a fault,
// m.Kind otherwise.
func (m *Mock) DiskKind() Kind {
	if disk, ok := faultDiskKinds[m.Kind]; ok && m.Spec.Fault != nil {
		return disk
	}
	return m.Kind
}

// FaultKindMismatch is why a document's kind and its fault do not go
// together, "" when they do: a fault on a mock written under its own kind
// (Http, gRPC: an older keploy would serve its answer whole), or a fault
// kind's document (HttpFault, GrpcFault) with no fault.
func FaultKindMismatch(docKind Kind, f *Fault) string {
	switch {
	case docKind == HTTP && f != nil:
		return "an HTTP mock with a fault is written as kind " + string(HTTPFault) + ", not " + string(HTTP) + ", so that a keploy that knows no faults skips it instead of serving its head as a whole answer; change its kind, or re-record it"
	case docKind == HTTP2 && f != nil:
		return "an HTTP/2 mock with a fault is written as kind " + string(HTTP2Fault) + ", not " + string(HTTP2) + ", so that a keploy that knows no HTTP/2 faults skips it instead of serving its head as a whole answer; change its kind, or re-record it"
	case docKind == GRPC_EXPORT && f != nil:
		return "a gRPC mock with a fault is written as kind " + string(GRPCFault) + ", not " + string(GRPC_EXPORT) + ", so that a keploy that knows no gRPC faults skips it instead of serving its messages as a whole answer; change its kind, or re-record it"
	}
	if base, ok := FaultBaseKind(docKind); ok && f == nil {
		return "a mock of kind " + string(docKind) + " has no fault: give it its fault, or make it kind " + string(base) + " if its answer was whole"
	}
	return ""
}

// ValidateFault checks the mock's fault, if it has one: a fault this keploy
// can enact (Fault.Validate), on a call of a protocol it enacts faults for.
// HTTP's are enacted, gRPC's where this build's gRPC mock server enacts them
// (FaultEnacted), and HTTP/2's open-at-stop timeout holds where this build's
// HTTP/2 mock server enacts them; a fault on any other call fails closed,
// never served as its recorded answer.
func (m *Mock) ValidateFault() error {
	if m == nil || m.Spec.Fault == nil {
		return nil
	}
	switch m.Kind {
	case HTTP:
		if m.Spec.Fault.Messages != 0 {
			return fmt.Errorf("mock %q: fault messages on an HTTP call: an HTTP answer is counted in bytes; write body_bytes", m.Name)
		}
	case HTTP2:
		if err := m.validateHTTP2Fault(true); err != nil {
			return err
		}
		return nil
	case GRPC_EXPORT:
		if !FaultEnacted(GRPC_EXPORT) {
			return fmt.Errorf("%w: mock %q is a gRPC call with a fault (%s), and this build's gRPC mock server enacts no faults (an older integrations): skipped, not served as a whole answer", ErrFaultUnsupported, m.Name, m.Spec.Fault.GRPCString())
		}
		if err := m.validateGRPCFault(); err != nil {
			return fmt.Errorf("mock %q: %w", m.Name, err)
		}
	default:
		return fmt.Errorf("%w: mock %q is a %s call with a fault (%s); this keploy enacts faults on HTTP, HTTP/2 and gRPC calls only", ErrFaultUnsupported, m.Name, m.Kind, m.Spec.Fault)
	}
	if err := m.Spec.Fault.Validate(); err != nil {
		return fmt.Errorf("mock %q: %w", m.Name, err)
	}
	return nil
}

// validateGRPCFault checks a gRPC call's fault is one a gRPC answer can end
// in: a reset (the connection, before the answer or after its headers and
// Messages of its messages), a timeout (no answer, or no more of one,
// until the application gives up) or a delay. eof, truncate and
// stopped_reading are about an HTTP body's framing, which a gRPC answer
// does not have.
func (m *Mock) validateGRPCFault() error {
	f := m.Spec.Fault
	switch f.Kind {
	case FaultReset, FaultTimeout, FaultDelay:
	case FaultEOF, FaultTruncate, FaultStoppedReading:
		return fmt.Errorf("fault %s on a gRPC call: it is about an HTTP body's framing; write reset, timeout or delay", f.Kind)
	}
	if f.BodyBytes != 0 || f.ContentLength != 0 || f.Chunked {
		return fmt.Errorf("fault with body_bytes, content_length or chunked on a gRPC call: a gRPC answer is counted in messages; write messages")
	}
	if f.Messages < 0 {
		return fmt.Errorf("fault messages %d: a count is not negative", f.Messages)
	}
	if f.Messages > 0 && !f.AfterHead {
		return fmt.Errorf("fault messages %d without after_head: messages follow the answer's headers; write after_head: true", f.Messages)
	}
	if m.Spec.GRPCResp != nil && f.Messages > len(m.Spec.GRPCResp.AllMessages()) {
		return fmt.Errorf("fault messages %d: the recorded answer has %d", f.Messages, len(m.Spec.GRPCResp.AllMessages()))
	}
	return nil
}

// FaultOf is the fault m's answer ends in (Spec.Fault), nil for none. A mock
// whose payload is on disk (LeavePayloadOnDisk) has its Spec.Fault back only
// once the payload is read back; it keeps a copy for this until then.
func (m *Mock) FaultOf() *Fault {
	if m == nil {
		return nil
	}
	if m.onDisk != nil {
		return m.onDisk.fault
	}
	return m.Spec.Fault
}

// FaultServed says, for a replay summary, the fault the mock's answer ends in,
// as the application met it: "mock-12: upstream reset after 0 bytes, as
// recorded", or "as authored" for a mock written rather than recorded
// (IsAuthored); a gRPC mock's counted in messages ("upstream reset after
// the headers and 2 messages", Fault.GRPCString). It is "" for a mock whose
// answer ends in none.
func (m *Mock) FaultServed() string {
	f := m.FaultOf()
	if f == nil {
		return ""
	}
	how := ", as recorded"
	if m.IsAuthored() {
		how = ", as authored"
	}
	said := f.String()
	if m.Kind == GRPC_EXPORT || m.Kind == GRPCFault {
		said = f.GRPCString()
	}
	return m.Name + ": " + said + how
}

// FaultsServed is what a replay summary says of the faults a replay served:
// served(name) for each mock it consumed, the line of that mock's fault
// (Mock.FaultServed), "" for a mock whose answer ends in none, which is not
// named. The lines are in the order the mocks were first served
// (MockState.Timestamp), by name between mocks first served at one time.
func FaultsServed(consumed []MockState, served func(name string) string) []string {
	type line struct {
		state MockState
		text  string
	}
	var lines []line
	for _, st := range consumed {
		if text := served(st.Name); text != "" {
			lines = append(lines, line{st, text})
		}
	}
	sort.Slice(lines, func(i, j int) bool {
		if lines[i].state.Timestamp != lines[j].state.Timestamp {
			return lines[i].state.Timestamp < lines[j].state.Timestamp
		}
		return lines[i].state.Name < lines[j].state.Name
	})
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = l.text
	}
	return out
}

// faultEnactors are the kinds whose mock server in this build enacts a
// mock's fault (RegisterFaultEnactor). HTTP's is keploy's own.
var faultEnactors sync.Map

// RegisterFaultEnactor declares that this build's mock server for kind
// enacts a mock's fault (integrations' gRPC server registers GRPC_EXPORT). A
// faulted mock of a kind none enacts is skipped when read, never served as
// a whole answer, whatever order keploy and its integrations are upgraded
// in.
func RegisterFaultEnactor(kind Kind) { faultEnactors.Store(kind, true) }

// UnregisterFaultEnactor undoes RegisterFaultEnactor: for a test of a build
// whose mock server for kind enacts no faults (plain keploy's).
func UnregisterFaultEnactor(kind Kind) { faultEnactors.Delete(kind) }

// FaultEnacted reports whether this build enacts a fault on a mock of kind.
func FaultEnacted(kind Kind) bool {
	if kind == HTTP {
		return true
	}
	_, ok := faultEnactors.Load(kind)
	return ok
}

// http2AfterHeadEnactorKey is stored in faultEnactors once this build's HTTP/2
// mock server registers support for open_at_stop after_head holds. Older
// integrations binaries never call RegisterHTTP2AfterHeadFaultEnactor, so
// Mock.ValidateFault fails closed with ErrFaultUnsupported rather than letting
// an older replay serve an after_head mock as a no-head hold.
const http2AfterHeadEnactorKey Kind = "http2:after_head"

// RegisterHTTP2AfterHeadFaultEnactor declares that this build's HTTP/2 mock
// server enacts open_at_stop after_head holds (emitting the recorded HEADERS
// and any recorded partial body bytes without END_STREAM before holding).
func RegisterHTTP2AfterHeadFaultEnactor() { faultEnactors.Store(http2AfterHeadEnactorKey, true) }

// UnregisterHTTP2AfterHeadFaultEnactor undoes RegisterHTTP2AfterHeadFaultEnactor
// for tests covering builds paired with an older integrations package.
func UnregisterHTTP2AfterHeadFaultEnactor() { faultEnactors.Delete(http2AfterHeadEnactorKey) }

// HTTP2AfterHeadFaultEnacted reports whether this build's HTTP/2 mock server
// enacts open_at_stop after_head holds.
func HTTP2AfterHeadFaultEnacted() bool {
	_, ok := faultEnactors.Load(http2AfterHeadEnactorKey)
	return ok
}

// isGRPCContentType reports whether ct identifies gRPC framing
// ("application/grpc" or "application/grpc+...", ignoring case, surrounding
// whitespace, and ";"-parameters; deliberately excluding "application/grpc-web").
func isGRPCContentType(ct string) bool {
	ct = strings.ToLower(strings.TrimSpace(ct))
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	return ct == "application/grpc" || strings.HasPrefix(ct, "application/grpc+")
}

// validateHTTP2Fault checks an HTTP/2 call's fault against the schema rules for
// HTTP/2 open-at-stop timeout holds (both no-head and after-head). When
// requireEnactor is true (replay load via ValidateFault), it also requires this
// build to have registered the HTTP/2 fault enactor (and after-head enactor
// when AfterHead is set) so an older binary fails closed instead of serving a
// faulted mock whole or holding without headers. When requireEnactor is false
// (persistence via ValidateFaultForEncode), schema-valid HTTP/2 faults are
// accepted by persistence-only callers (such as k8s-proxy and api-server) that
// do not link the replay parser, while invalid or unsupported faults still fail.
func (m *Mock) validateHTTP2Fault(requireEnactor bool) error {
	if requireEnactor && !FaultEnacted(HTTP2) {
		return fmt.Errorf("%w: mock %q is an HTTP/2 call with a fault (%s), and this build's HTTP/2 mock server enacts no faults (an older integrations): skipped, not served as a whole answer", ErrFaultUnsupported, m.Name, m.Spec.Fault)
	}
	f := m.Spec.Fault
	if f.Messages != 0 {
		return fmt.Errorf("mock %q: fault messages on an HTTP/2 call: an HTTP/2 answer is counted in bytes; write body_bytes", m.Name)
	}
	// For HTTP/2 open_at_stop after_head with Chunked set, validate all other
	// fields first so invalid combinations (e.g. AppEndedFirst, Delay, negative
	// BodyBytes) still return ErrFaultInvalid, while a otherwise-valid chunked
	// HTTP/2 after_head fault returns ErrFaultUnsupported consistently with
	// replay validation.
	if f.Kind == FaultTimeout && f.OpenAtStop && f.AfterHead && f.Chunked {
		fc := *f
		fc.Chunked = false
		if err := fc.Validate(); err != nil {
			return fmt.Errorf("mock %q: %w", m.Name, err)
		}
		if requireEnactor && !HTTP2AfterHeadFaultEnacted() {
			return fmt.Errorf("%w: mock %q is an HTTP/2 call with fault %s; this keploy cannot enact HTTP/2 open_at_stop after_head holds (an older integrations): skipped, not served as a no-head hold; upgrade keploy", ErrFaultUnsupported, m.Name, f)
		}
		return fmt.Errorf("%w: mock %q is an HTTP/2 call with fault %s; HTTP/2 has no chunked transfer encoding", ErrFaultUnsupported, m.Name, f)
	}
	if err := f.Validate(); err != nil {
		return fmt.Errorf("mock %q: %w", m.Name, err)
	}
	if f.Kind != FaultTimeout || !f.OpenAtStop {
		return fmt.Errorf("%w: mock %q is an HTTP/2 call with fault %s; this build's HTTP/2 mock server enacts open_at_stop timeout holds only", ErrFaultUnsupported, m.Name, f)
	}
	if f.AfterHead {
		if requireEnactor && !HTTP2AfterHeadFaultEnacted() {
			// Older integrations' HTTP/2 mock server holds a stream with no
			// answer only; it sends no recorded HEADERS before the hold.
			return fmt.Errorf("%w: mock %q is an HTTP/2 call with fault %s; this keploy cannot enact HTTP/2 open_at_stop after_head holds (an older integrations): skipped, not served as a no-head hold; upgrade keploy", ErrFaultUnsupported, m.Name, f)
		}
		if err := m.validateHTTP2AfterHeadFault(); err != nil {
			return fmt.Errorf("mock %q: %w", m.Name, err)
		}
	}
	return nil
}

// validateHTTP2AfterHeadFault validates the recorded HTTP/2 head and optional
// partial body bytes on an open_at_stop after_head mock, matching the replay
// server's contract so malformed mocks fail closed on load.
func (m *Mock) validateHTTP2AfterHeadFault() error {
	f := m.Spec.Fault
	resp := m.Spec.HTTP2Resp
	if resp == nil || resp.StatusCode < 200 || resp.StatusCode > 599 {
		return fmt.Errorf("HTTP/2 open_at_stop after_head requires a recorded response head with status 200-599")
	}
	if resp.StatusCode == 204 || resp.StatusCode == 304 {
		return fmt.Errorf("HTTP/2 open_at_stop after_head cannot hold a body stream after status %d", resp.StatusCode)
	}
	if m.Spec.HTTP2Req != nil {
		method := string(m.Spec.HTTP2Req.Method)
		if strings.EqualFold(method, "HEAD") || strings.EqualFold(method, "CONNECT") {
			return fmt.Errorf("HTTP/2 open_at_stop after_head cannot hold a body stream for %s requests", method)
		}
		for k, v := range m.Spec.HTTP2Req.Headers {
			if strings.EqualFold(k, "content-type") && isGRPCContentType(v) {
				return fmt.Errorf("HTTP/2 open_at_stop after_head rejects gRPC request content-type %q", v)
			}
		}
	}
	for k, v := range resp.Headers {
		if strings.EqualFold(k, "content-type") && isGRPCContentType(v) {
			return fmt.Errorf("HTTP/2 open_at_stop after_head rejects gRPC response content-type %q", v)
		}
	}
	if len(resp.Trailers) > 0 {
		return fmt.Errorf("HTTP/2 open_at_stop after_head cannot carry response trailers")
	}
	if f.BodyBytes < 0 {
		return fmt.Errorf("HTTP/2 open_at_stop after_head body_bytes %d cannot be negative", f.BodyBytes)
	}
	if f.BodyBytes > int64(len(resp.Body)) {
		return fmt.Errorf("HTTP/2 open_at_stop after_head declares %d body_bytes but recorded body holds %d", f.BodyBytes, len(resp.Body))
	}
	if f.BodyBytes == 0 && len(resp.Body) > 0 {
		return fmt.Errorf("HTTP/2 open_at_stop after_head with body_bytes 0 must carry zero recorded body bytes, got %d", len(resp.Body))
	}
	var seenCL bool
	var clVal int64
	for k, v := range resp.Headers {
		if !strings.EqualFold(k, "content-length") {
			continue
		}
		cl, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil || cl <= 0 {
			return fmt.Errorf("HTTP/2 open_at_stop after_head has non-positive or invalid Content-Length %q", v)
		}
		if seenCL && cl != clVal {
			return fmt.Errorf("HTTP/2 open_at_stop after_head has conflicting Content-Length headers (%d vs %d)", clVal, cl)
		}
		seenCL = true
		clVal = cl
		if f.BodyBytes >= cl {
			return fmt.Errorf("HTTP/2 open_at_stop after_head body_bytes %d meets or exceeds Content-Length %d", f.BodyBytes, cl)
		}
	}
	return nil
}

// GRPCString is String for a gRPC call's fault, counted in messages:
// "upstream reset after the headers and 2 messages", "no answer until the
// application closed", "answer held 1.5s".
func (f *Fault) GRPCString() string {
	if f == nil {
		return ""
	}
	sent := "0 messages"
	if f.SendsHead() {
		unit := "messages"
		if f.Messages == 1 {
			unit = "message"
		}
		sent = fmt.Sprintf("the headers and %d %s", f.Messages, unit)
	}
	switch f.Kind {
	case FaultReset:
		return "upstream reset after " + sent
	case FaultTimeout:
		if f.AfterHead {
			return "upstream sent " + sent + ", then nothing until the application closed"
		}
		if f.OpenAtStop {
			return "open when the recording stopped: no answer, held until the application closed"
		}
		return "no answer until the application closed"
	case FaultDelay:
		return "answer held " + f.Delay.String()
	}
	return f.String()
}
