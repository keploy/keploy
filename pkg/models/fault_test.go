package models

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"go.mongodb.org/mongo-driver/v2/bson"
	"gopkg.in/yaml.v3"
)

// Each fault the format has, spelled the one way it has for it, validates;
// every other spelling is refused with the reason named.
func TestFaultValidate(t *testing.T) {
	for _, tc := range []struct {
		name string
		f    Fault
		want string // "" valid; else a part of the error
	}{
		{"reset before any byte", Fault{Kind: FaultReset}, ""},
		{"reset after the head", Fault{Kind: FaultReset, AfterHead: true, BodyBytes: 12}, ""},
		{"reset after the head, no body", Fault{Kind: FaultReset, AfterHead: true}, ""},
		{"eof", Fault{Kind: FaultEOF}, ""},
		{"timeout", Fault{Kind: FaultTimeout}, ""},
		{"timeout after the head", Fault{Kind: FaultTimeout, AfterHead: true, BodyBytes: 3}, ""},
		{"truncate", Fault{Kind: FaultTruncate, BodyBytes: 10}, ""},
		{"truncate after no body bytes", Fault{Kind: FaultTruncate}, ""},
		{"delay", Fault{Kind: FaultDelay, Delay: 3 * time.Second}, ""},
		{"stopped reading after the head", Fault{Kind: FaultStoppedReading, AfterHead: true, BodyBytes: 5}, ""},
		{"stopped reading after the head, no body read", Fault{Kind: FaultStoppedReading, AfterHead: true}, ""},
		{"stopped reading of a body sent with a length", Fault{Kind: FaultStoppedReading, AfterHead: true, BodyBytes: 5, ContentLength: 20}, ""},
		{"stopped reading of a body sent chunked", Fault{Kind: FaultStoppedReading, AfterHead: true, BodyBytes: 5, Chunked: true}, ""},
		{"stopped reading of an app that ended its side first", Fault{Kind: FaultStoppedReading, AfterHead: true, BodyBytes: 5, AppEndedFirst: true}, ""},
		{"timeout of an app that ended its side first", Fault{Kind: FaultTimeout, AppEndedFirst: true}, ""},
		{"timeout after the head, of an app that ended its side first", Fault{Kind: FaultTimeout, AfterHead: true, BodyBytes: 3, AppEndedFirst: true}, ""},
		{"timeout open at stop", Fault{Kind: FaultTimeout, OpenAtStop: true}, ""},
		{"timeout open at stop after the head", Fault{Kind: FaultTimeout, AfterHead: true, OpenAtStop: true}, ""},
		{"timeout open at stop after the head and part of the body", Fault{Kind: FaultTimeout, AfterHead: true, BodyBytes: 5, OpenAtStop: true}, ""},

		{"no kind", Fault{}, "no kind"},
		{"unknown kind", Fault{Kind: "tls_alert"}, "upgrade keploy"},
		{"eof after the head", Fault{Kind: FaultEOF, AfterHead: true}, "write kind truncate"},
		{"eof with body bytes", Fault{Kind: FaultEOF, BodyBytes: 4}, "set after_head"},
		{"truncate with after_head", Fault{Kind: FaultTruncate, AfterHead: true, BodyBytes: 1}, "leave after_head out"},
		{"delay of zero", Fault{Kind: FaultDelay}, "positive duration"},
		{"negative delay", Fault{Kind: FaultDelay, Delay: -time.Second}, "positive duration"},
		{"delay after the head", Fault{Kind: FaultDelay, Delay: time.Second, AfterHead: true}, "whole answer"},
		{"delay with body bytes", Fault{Kind: FaultDelay, Delay: time.Second, BodyBytes: 2}, "whole answer"},
		{"reset with a delay", Fault{Kind: FaultReset, Delay: time.Second}, "only kind delay"},
		{"timeout with a delay", Fault{Kind: FaultTimeout, Delay: time.Second}, "only kind delay"},
		{"negative body bytes", Fault{Kind: FaultTruncate, BodyBytes: -1}, "not negative"},
		{"reset with body bytes and no head", Fault{Kind: FaultReset, BodyBytes: 5}, "set after_head"},
		{"timeout with body bytes and no head", Fault{Kind: FaultTimeout, BodyBytes: 5}, "set after_head"},
		{"stopped reading with no head", Fault{Kind: FaultStoppedReading}, "write kind timeout"},
		{"stopped reading with a delay", Fault{Kind: FaultStoppedReading, AfterHead: true, Delay: time.Second}, "only kind delay"},
		{"stopped reading with a negative length", Fault{Kind: FaultStoppedReading, AfterHead: true, ContentLength: -1}, "not negative"},
		{"stopped reading with a length and chunked", Fault{Kind: FaultStoppedReading, AfterHead: true, ContentLength: 20, Chunked: true}, "one way"},
		{"timeout with a length", Fault{Kind: FaultTimeout, AfterHead: true, ContentLength: 20}, "only kind stopped_reading"},
		{"truncate chunked", Fault{Kind: FaultTruncate, BodyBytes: 5, Chunked: true}, "only kind stopped_reading"},
		{"reset with a length", Fault{Kind: FaultReset, AfterHead: true, ContentLength: 20}, "only kind stopped_reading"},
		{"eof chunked", Fault{Kind: FaultEOF, Chunked: true}, "only kind stopped_reading"},
		{"delay with a length", Fault{Kind: FaultDelay, Delay: time.Second, ContentLength: 20}, "a delay sends the whole answer"},
		{"delay chunked", Fault{Kind: FaultDelay, Delay: time.Second, Chunked: true}, "a delay sends the whole answer"},
		{"reset of an app that ended its side first", Fault{Kind: FaultReset, AppEndedFirst: true}, "only kinds stopped_reading and timeout"},
		{"eof of an app that ended its side first", Fault{Kind: FaultEOF, AppEndedFirst: true}, "only kinds stopped_reading and timeout"},
		{"truncate of an app that ended its side first", Fault{Kind: FaultTruncate, BodyBytes: 5, AppEndedFirst: true}, "only kinds stopped_reading and timeout"},
		{"delay of an app that ended its side first", Fault{Kind: FaultDelay, Delay: time.Second, AppEndedFirst: true}, "a delay sends the whole answer"},
		{"reset open at stop", Fault{Kind: FaultReset, OpenAtStop: true}, "open_at_stop"},
		{"eof open at stop", Fault{Kind: FaultEOF, OpenAtStop: true}, "open_at_stop"},
		{"truncate open at stop", Fault{Kind: FaultTruncate, BodyBytes: 5, OpenAtStop: true}, "open_at_stop"},
		{"stopped reading open at stop", Fault{Kind: FaultStoppedReading, AfterHead: true, BodyBytes: 5, OpenAtStop: true}, "open_at_stop"},
		{"delay open at stop", Fault{Kind: FaultDelay, Delay: time.Second, OpenAtStop: true}, "open_at_stop"},
		{"timeout open at stop and app ended first", Fault{Kind: FaultTimeout, AppEndedFirst: true, OpenAtStop: true}, "open_at_stop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.f.Validate()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("Validate(%+v) = %v, want nil", tc.f, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate(%+v) = %v, want an error naming %q", tc.f, err, tc.want)
			}
		})
	}
	if err := (*Fault)(nil).Validate(); err != nil {
		t.Fatalf("a call with no fault: %v", err)
	}
	if err := (&Fault{Kind: "tls_alert"}).Validate(); !errors.Is(err, ErrFaultUnsupported) {
		t.Fatalf("a kind of a newer format: %v, want ErrFaultUnsupported", err)
	}
}

// What a summary says the application got.
func TestFaultString(t *testing.T) {
	for _, tc := range []struct {
		f    *Fault
		want string
	}{
		{&Fault{Kind: FaultReset}, "upstream reset after 0 bytes"},
		{&Fault{Kind: FaultReset, AfterHead: true, BodyBytes: 12}, "upstream reset after the head and 12 body bytes"},
		{&Fault{Kind: FaultEOF}, "upstream closed with no answer"},
		{&Fault{Kind: FaultTimeout}, "no answer until the application closed"},
		{&Fault{Kind: FaultTimeout, OpenAtStop: true}, "open when the recording stopped: no answer, held until the application closed"},
		{&Fault{Kind: FaultTimeout, AfterHead: true, BodyBytes: 3}, "upstream sent the head and 3 body bytes, then nothing until the application closed"},
		{&Fault{Kind: FaultTruncate, BodyBytes: 10}, "upstream sent the head and 10 body bytes, then closed"},
		{&Fault{Kind: FaultStoppedReading, AfterHead: true, BodyBytes: 5}, "the application read the head and 5 body bytes, then stopped reading and closed"},
		{&Fault{Kind: FaultDelay, Delay: 1500 * time.Millisecond}, "answer held 1.5s"},
		{&Fault{Kind: "tls_alert"}, `fault "tls_alert"`},
		{nil, ""},
	} {
		if got := tc.f.String(); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.f, got, tc.want)
		}
	}
}

// A fault is enacted on HTTP, HTTP/2 and gRPC calls only: on any other call it
// is refused, never served as the recorded answer; on an HTTP call it is
// validated (a gRPC call's: TestAGRPCMocksFaultIsValidated).
func TestMockValidateFault(t *testing.T) {
	if err := (&Mock{Kind: Postgres}).ValidateFault(); err != nil {
		t.Fatalf("a mock with no fault: %v", err)
	}
	if err := (*Mock)(nil).ValidateFault(); err != nil {
		t.Fatalf("no mock: %v", err)
	}
	pg := &Mock{Name: "mock-3", Kind: Postgres, Spec: MockSpec{Fault: &Fault{Kind: FaultReset}}}
	err := pg.ValidateFault()
	if !errors.Is(err, ErrFaultUnsupported) || !strings.Contains(err.Error(), "mock-3") || !strings.Contains(err.Error(), "HTTP, HTTP/2 and gRPC calls only") {
		t.Fatalf("a fault on a Postgres call: %v, want it refused, naming the mock and why", err)
	}
	h := &Mock{Name: "mock-4", Kind: HTTP, Spec: MockSpec{Fault: &Fault{Kind: FaultTruncate, BodyBytes: 2}}}
	if err := h.ValidateFault(); err != nil {
		t.Fatalf("a truncate on an HTTP call: %v", err)
	}
	h.Spec.Fault.AfterHead = true
	if err := h.ValidateFault(); err == nil || !strings.Contains(err.Error(), "mock-4") {
		t.Fatalf("a misspelt fault on an HTTP call: %v, want it refused, naming the mock", err)
	}
}

// A copy of a mock has a fault of its own.
func TestDeepCopyCopiesTheFault(t *testing.T) {
	m := &Mock{Kind: HTTP, Spec: MockSpec{Fault: &Fault{Kind: FaultTruncate, BodyBytes: 4}}}
	c := m.DeepCopy()
	if c.Spec.Fault == nil || *c.Spec.Fault != *m.Spec.Fault {
		t.Fatalf("copy has fault %+v, want %+v", c.Spec.Fault, m.Spec.Fault)
	}
	c.Spec.Fault.BodyBytes = 9
	if m.Spec.Fault.BodyBytes != 4 {
		t.Fatal("the copy shares its fault with the mock it was copied from")
	}
}

// FaultServed names the mock and its fault as the application met it, for a
// replay summary; a mock with a whole answer, or none, names nothing.
func TestFaultServedNamesTheMockAndItsFault(t *testing.T) {
	var none *Mock
	for _, c := range []struct {
		mock *Mock
		want string
	}{
		{none, ""},
		{&Mock{Name: "mock-1", Kind: HTTP}, ""},
		{&Mock{Name: "mock-12", Kind: HTTP, Spec: MockSpec{Fault: &Fault{Kind: FaultReset}}}, "mock-12: upstream reset after 0 bytes, as recorded"},
		{&Mock{Name: "mock-7", Kind: HTTP, Spec: MockSpec{Fault: &Fault{Kind: FaultTimeout}}}, "mock-7: no answer until the application closed, as recorded"},
		{&Mock{Name: "mock-3", Kind: HTTP, Spec: MockSpec{Fault: &Fault{Kind: FaultTimeout, OpenAtStop: true}}}, "mock-3: open when the recording stopped: no answer, held until the application closed, as recorded"},
	} {
		if got := c.mock.FaultServed(); got != c.want {
			t.Errorf("FaultServed() = %q, want %q", got, c.want)
		}
	}
}

// A mock whose payload is left on disk (LeavePayloadOnDisk), as keploy test
// reads a set's mocks, still says the fault its answer ends in, for the
// replay summary: its Spec.Fault is back only once its payload is read back.
// It keeps a copy of its own, counted in what its index entry costs; a mock
// whose answer ends in no fault keeps none.
func TestFaultOfAMockWhosePayloadIsOnDisk(t *testing.T) {
	recorded := payloadMocks()
	src := &fileSource{recorded: recorded}
	onDisk := func(fault *Fault) *Mock {
		m := recorded["http"]()
		m.Name = "mock-4"
		m.Spec.Fault = fault
		m.DeriveLifetime()
		m.LeavePayloadOnDisk(src, PayloadAt{Name: "http"})
		return m
	}
	fault := &Fault{Kind: FaultTruncate, BodyBytes: 3, Observed: "the upstream closed the connection partway through the answer"}
	m := onDisk(fault)
	if !m.PayloadOnDisk() || m.Spec.Fault != nil {
		t.Fatalf("the payload stayed in memory: on disk %v, Spec.Fault %+v", m.PayloadOnDisk(), m.Spec.Fault)
	}
	if got := m.FaultOf(); got == nil || *got != *fault {
		t.Fatalf("FaultOf() = %+v, want %+v", got, fault)
	}
	if got, want := m.FaultServed(), "mock-4: upstream sent the head and 3 body bytes, then closed, as recorded"; got != want {
		t.Fatalf("FaultServed() = %q, want %q", got, want)
	}
	plain := onDisk(nil)
	if plain.FaultOf() != nil || plain.FaultServed() != "" {
		t.Fatalf("a mock with no fault: FaultOf() %+v, FaultServed() %q", plain.FaultOf(), plain.FaultServed())
	}
	if got, least := m.IndexEntryBytes()-plain.IndexEntryBytes(), int64(unsafe.Sizeof(*fault))+int64(len(fault.Observed)); got < least {
		t.Fatalf("the kept fault adds %d bytes to the index entry's cost, want at least %d", got, least)
	}
}

// The faults a replay served are named in the order it first served them,
// by name between mocks first served at one time; a consumed mock whose
// answer ends in no fault is not named.
func TestFaultsServedInTheOrderTheyWereServed(t *testing.T) {
	lines := map[string]string{"mock-9": "nine", "mock-2": "two", "mock-5": "five", "mock-1": "one"}
	consumed := []MockState{
		{Name: "mock-9", Timestamp: 30},
		{Name: "mock-3", Timestamp: 5},
		{Name: "mock-5", Timestamp: 10},
		{Name: "mock-2", Timestamp: 10},
		{Name: "mock-1", Timestamp: 20},
	}
	got := FaultsServed(consumed, func(name string) string { return lines[name] })
	if want := []string{"two", "five", "one", "nine"}; !slices.Equal(got, want) {
		t.Fatalf("FaultsServed() = %q, want %q", got, want)
	}
	if got := FaultsServed(nil, func(string) string { return "x" }); len(got) != 0 {
		t.Fatalf("no mock consumed: %q", got)
	}
}

// The kind a fault mock is written under has no "-": an open-source keploy
// skips a "-" kind as an enterprise one without a word, and the kind is there
// to make a keploy that knows no faults say it skipped the mock.
func TestFaultMockKindHasNoHyphen(t *testing.T) {
	if strings.Contains(string(HTTPFault), "-") || HTTPFault == HTTP {
		t.Fatalf("HTTPFault = %q", HTTPFault)
	}
}

// An HTTP mock with a fault is written as HttpFault, a gRPC one as
// GrpcFault, and only they; a document's kind and its fault must go together.
func TestDiskKindAndFaultKindMismatch(t *testing.T) {
	f := &Fault{Kind: FaultEOF}
	for _, tc := range []struct {
		m    Mock
		want Kind
	}{
		{Mock{Kind: HTTP, Spec: MockSpec{Fault: f}}, HTTPFault},
		{Mock{Kind: HTTP}, HTTP},
		{Mock{Kind: HTTP2, Spec: MockSpec{Fault: f}}, HTTP2Fault},
		{Mock{Kind: HTTP2}, HTTP2},
		{Mock{Kind: DNS, Spec: MockSpec{Fault: f}}, DNS},
		{Mock{Kind: GRPC_EXPORT, Spec: MockSpec{Fault: f}}, GRPCFault},
		{Mock{Kind: GRPC_EXPORT}, GRPC_EXPORT},
	} {
		if got := tc.m.DiskKind(); got != tc.want {
			t.Errorf("DiskKind(%s, fault %v) = %s, want %s", tc.m.Kind, tc.m.Spec.Fault, got, tc.want)
		}
	}
	for _, tc := range []struct {
		kind Kind
		f    *Fault
		bad  bool
	}{
		{HTTP, f, true}, {HTTPFault, nil, true}, {HTTPFault, f, false}, {HTTP, nil, false}, {DNS, f, false},
		{HTTP2, f, true}, {HTTP2Fault, nil, true}, {HTTP2Fault, f, false}, {HTTP2, nil, false},
		{GRPC_EXPORT, f, true}, {GRPCFault, nil, true}, {GRPCFault, f, false}, {GRPC_EXPORT, nil, false},
	} {
		if got := FaultKindMismatch(tc.kind, tc.f) != ""; got != tc.bad {
			t.Errorf("FaultKindMismatch(%s, %v) refuses: %v, want %v", tc.kind, tc.f, got, tc.bad)
		}
	}
}

// The mark of an app that ended its side first (AppEndedFirst) goes through
// BSON, as a mock stored in a database does, and comes back; a fault without
// it comes back without it, and writes no key for it.
func TestAFaultsAppEndedFirstMarkRoundTripsThroughBSON(t *testing.T) {
	for _, want := range []Fault{
		{Kind: FaultStoppedReading, AfterHead: true, BodyBytes: 5, Chunked: true, AppEndedFirst: true},
		{Kind: FaultTimeout, AppEndedFirst: true},
		{Kind: FaultStoppedReading, AfterHead: true, BodyBytes: 5, Chunked: true},
		{Kind: FaultTimeout},
	} {
		b, err := bson.Marshal(want)
		if err != nil {
			t.Fatal(err)
		}
		var got Fault
		if err := bson.Unmarshal(b, &got); err != nil || got != want {
			t.Fatalf("bson round trip of %+v = %+v (%v)", want, got, err)
		}
		if _, err := bson.Raw(b).LookupErr("app_ended_first"); (err == nil) != want.AppEndedFirst {
			t.Fatalf("bson of %+v: the app_ended_first key is there = %v, want %v", want, err == nil, want.AppEndedFirst)
		}
	}
}

// A gRPC mock's fault is accepted only by a build whose gRPC mock server
// enacts it; elsewhere it is refused (skipped when read), never served whole.
func TestAGRPCFaultNeedsAnEnactor(t *testing.T) {
	m := &Mock{Name: "m", Kind: GRPC_EXPORT, Spec: MockSpec{Fault: &Fault{Kind: FaultReset}}}
	faultEnactors.Delete(GRPC_EXPORT)
	t.Cleanup(func() { faultEnactors.Delete(GRPC_EXPORT) })
	if err := m.ValidateFault(); !errors.Is(err, ErrFaultUnsupported) {
		t.Fatalf("no enactor: %v; want ErrFaultUnsupported", err)
	}
	RegisterFaultEnactor(GRPC_EXPORT)
	if err := m.ValidateFault(); err != nil {
		t.Fatalf("with an enactor: %v", err)
	}
	if !FaultEnacted(HTTP) {
		t.Fatal("HTTP's faults are keploy's own to enact")
	}
}

func TestAnHTTP2FaultNeedsAnEnactor(t *testing.T) {
	m := &Mock{Name: "h2-watch", Kind: HTTP2, Spec: MockSpec{Fault: &Fault{Kind: FaultTimeout, OpenAtStop: true}}}
	faultEnactors.Delete(HTTP2)
	UnregisterHTTP2AfterHeadFaultEnactor()
	t.Cleanup(func() {
		faultEnactors.Delete(HTTP2)
		UnregisterHTTP2AfterHeadFaultEnactor()
	})
	if err := m.ValidateFault(); !errors.Is(err, ErrFaultUnsupported) {
		t.Fatalf("no enactor: %v; want ErrFaultUnsupported", err)
	}
	RegisterFaultEnactor(HTTP2)
	if err := m.ValidateFault(); err != nil {
		t.Fatalf("with an enactor: %v", err)
	}
	bad := &Mock{Name: "h2-bad", Kind: HTTP2, Spec: MockSpec{Fault: &Fault{Kind: FaultReset, AfterHead: true, Messages: 1}}}
	if err := bad.ValidateFault(); err == nil {
		t.Fatal("expected error for fault messages on HTTP2 mock")
	}
	for _, f := range []*Fault{
		{Kind: FaultTimeout},
		{Kind: FaultReset},
		{Kind: FaultEOF},
		{Kind: FaultDelay, Delay: time.Second},
	} {
		unsupported := &Mock{Name: "h2-other", Kind: HTTP2, Spec: MockSpec{Fault: f}}
		if err := unsupported.ValidateFault(); !errors.Is(err, ErrFaultUnsupported) {
			t.Fatalf("HTTP2 fault %+v: got %v, want ErrFaultUnsupported", f, err)
		}
	}

	// Without RegisterHTTP2AfterHeadFaultEnactor, even well-formed HTTP/2
	// open_at_stop after_head mocks (head-only and partial-body) must fail
	// closed with ErrFaultUnsupported and clear upgrade guidance so an older
	// integrations build skips only that mock instead of serving a no-head hold.
	validHeadOnly := &Mock{
		Name: "h2-watch-after-head",
		Kind: HTTP2,
		Spec: MockSpec{
			HTTP2Req:  &HTTP2Req{Method: Method("GET")},
			HTTP2Resp: &HTTP2Resp{StatusCode: 200, Headers: map[string]string{"content-type": "text/event-stream"}},
			Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true},
		},
	}
	validPartialBody := &Mock{
		Name: "h2-watch-partial-body",
		Kind: HTTP2,
		Spec: MockSpec{
			HTTP2Req: &HTTP2Req{Method: Method("GET")},
			HTTP2Resp: &HTTP2Resp{
				StatusCode: 200,
				Headers:    map[string]string{"content-type": "text/event-stream", "content-length": "100"},
				Body:       "data: initial\n\n",
			},
			Fault: &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true, BodyBytes: 15},
		},
	}
	for _, m := range []*Mock{validHeadOnly, validPartialBody} {
		err := m.ValidateFault()
		if !errors.Is(err, ErrFaultUnsupported) {
			t.Fatalf("unregistered %s: got %v, want ErrFaultUnsupported", m.Name, err)
		}
		if !strings.Contains(err.Error(), "this keploy cannot enact") || !strings.Contains(err.Error(), "upgrade") {
			t.Fatalf("unregistered %s error = %q, want 'this keploy cannot enact' and 'upgrade'", m.Name, err.Error())
		}
	}

	RegisterHTTP2AfterHeadFaultEnactor()
	t.Cleanup(UnregisterHTTP2AfterHeadFaultEnactor)
	if !HTTP2AfterHeadFaultEnacted() {
		t.Fatal("expected HTTP2AfterHeadFaultEnacted() to be true")
	}
	if err := validHeadOnly.ValidateFault(); err != nil {
		t.Fatalf("valid HTTP2 head-only after_head mock rejected: %v", err)
	}
	if got, want := validHeadOnly.FaultServed(), "h2-watch-after-head: open when the recording stopped: upstream sent the head and 0 body bytes, held until the application closed, as recorded"; got != want {
		t.Fatalf("head-only FaultServed() = %q, want %q", got, want)
	}
	if err := validPartialBody.ValidateFault(); err != nil {
		t.Fatalf("valid HTTP2 partial-body after_head mock rejected: %v", err)
	}
	if got, want := validPartialBody.FaultServed(), "h2-watch-partial-body: open when the recording stopped: upstream sent the head and 15 body bytes, held until the application closed, as recorded"; got != want {
		t.Fatalf("partial-body FaultServed() = %q, want %q", got, want)
	}

	for _, tc := range []struct {
		name    string
		mock    *Mock
		wantErr error
	}{
		{
			name: "chunked unsupported on HTTP2",
			mock: &Mock{Name: "m-chunked", Kind: HTTP2, Spec: MockSpec{
				HTTP2Resp: &HTTP2Resp{StatusCode: 200},
				Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true, Chunked: true},
			}},
			wantErr: ErrFaultUnsupported,
		},
		{
			name: "missing HTTP2Resp",
			mock: &Mock{Name: "m-noresp", Kind: HTTP2, Spec: MockSpec{
				Fault: &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true},
			}},
		},
		{
			name: "informational 100 status",
			mock: &Mock{Name: "m-100", Kind: HTTP2, Spec: MockSpec{
				HTTP2Resp: &HTTP2Resp{StatusCode: 100},
				Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true},
			}},
		},
		{
			name: "204 No Content bodyless status",
			mock: &Mock{Name: "m-204", Kind: HTTP2, Spec: MockSpec{
				HTTP2Resp: &HTTP2Resp{StatusCode: 204},
				Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true},
			}},
		},
		{
			name: "304 Not Modified bodyless status",
			mock: &Mock{Name: "m-304", Kind: HTTP2, Spec: MockSpec{
				HTTP2Resp: &HTTP2Resp{StatusCode: 304},
				Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true},
			}},
		},
		{
			name: "HEAD request method",
			mock: &Mock{Name: "m-head", Kind: HTTP2, Spec: MockSpec{
				HTTP2Req:  &HTTP2Req{Method: Method("HEAD")},
				HTTP2Resp: &HTTP2Resp{StatusCode: 200},
				Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true},
			}},
		},
		{
			name: "CONNECT request method",
			mock: &Mock{Name: "m-connect", Kind: HTTP2, Spec: MockSpec{
				HTTP2Req:  &HTTP2Req{Method: Method("CONNECT")},
				HTTP2Resp: &HTTP2Resp{StatusCode: 200},
				Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true},
			}},
		},
		{
			name: "zero body_bytes with non-empty recorded body",
			mock: &Mock{Name: "m-uncounted-body", Kind: HTTP2, Spec: MockSpec{
				HTTP2Resp: &HTTP2Resp{StatusCode: 200, Body: "data"},
				Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true, BodyBytes: 0},
			}},
		},
		{
			name: "body_bytes exceeds recorded body length",
			mock: &Mock{Name: "m-overflow-body", Kind: HTTP2, Spec: MockSpec{
				HTTP2Resp: &HTTP2Resp{StatusCode: 200, Body: "abc"},
				Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true, BodyBytes: 5},
			}},
		},
		{
			name: "negative body_bytes",
			mock: &Mock{Name: "m-neg-body", Kind: HTTP2, Spec: MockSpec{
				HTTP2Resp: &HTTP2Resp{StatusCode: 200},
				Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true, BodyBytes: -1},
			}},
		},
		{
			name: "Content-Length zero",
			mock: &Mock{Name: "m-cl0", Kind: HTTP2, Spec: MockSpec{
				HTTP2Resp: &HTTP2Resp{StatusCode: 200, Headers: map[string]string{"Content-Length": "0"}},
				Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true},
			}},
		},
		{
			name: "invalid Content-Length",
			mock: &Mock{Name: "m-cl-bad", Kind: HTTP2, Spec: MockSpec{
				HTTP2Resp: &HTTP2Resp{StatusCode: 200, Headers: map[string]string{"content-length": "not-a-num"}},
				Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true},
			}},
		},
		{
			name: "body_bytes meets Content-Length (already complete)",
			mock: &Mock{Name: "m-cl-done", Kind: HTTP2, Spec: MockSpec{
				HTTP2Resp: &HTTP2Resp{StatusCode: 200, Headers: map[string]string{"content-length": "5"}, Body: "hello"},
				Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true, BodyBytes: 5},
			}},
		},
		{
			name: "gRPC request content-type",
			mock: &Mock{Name: "m-grpc-req", Kind: HTTP2, Spec: MockSpec{
				HTTP2Req:  &HTTP2Req{Method: Method("POST"), Headers: map[string]string{"content-type": "application/grpc"}},
				HTTP2Resp: &HTTP2Resp{StatusCode: 200, Headers: map[string]string{"content-type": "text/event-stream"}},
				Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true},
			}},
		},
		{
			name: "gRPC response content-type with subtype",
			mock: &Mock{Name: "m-grpc-resp", Kind: HTTP2, Spec: MockSpec{
				HTTP2Req:  &HTTP2Req{Method: Method("POST")},
				HTTP2Resp: &HTTP2Resp{StatusCode: 200, Headers: map[string]string{"Content-Type": "application/grpc+proto; charset=utf-8"}},
				Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true},
			}},
		},
		{
			name: "response trailers present",
			mock: &Mock{Name: "m-trailers", Kind: HTTP2, Spec: MockSpec{
				HTTP2Req:  &HTTP2Req{Method: Method("GET")},
				HTTP2Resp: &HTTP2Resp{StatusCode: 200, Trailers: map[string]string{"x-checksum": "abc"}},
				Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true},
			}},
		},
		{
			name: "conflicting Content-Length headers",
			mock: &Mock{Name: "m-cl-conflict", Kind: HTTP2, Spec: MockSpec{
				HTTP2Req:  &HTTP2Req{Method: Method("GET")},
				HTTP2Resp: &HTTP2Resp{StatusCode: 200, Headers: map[string]string{"content-length": "6", "Content-Length": "9"}},
				Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true},
			}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.mock.ValidateFault()
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("%s: got %v, want %v", tc.name, err, tc.wantErr)
			}
		})
	}

	// application/grpc-web is ordinary HTTP/2 framing, not gRPC, and remains allowed.
	grpcWebMock := &Mock{Name: "m-grpc-web", Kind: HTTP2, Spec: MockSpec{
		HTTP2Req:  &HTTP2Req{Method: Method("POST"), Headers: map[string]string{"content-type": "application/grpc-web+proto"}},
		HTTP2Resp: &HTTP2Resp{StatusCode: 200, Headers: map[string]string{"content-type": "application/grpc-web+proto"}},
		Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true},
	}}
	if err := grpcWebMock.ValidateFault(); err != nil {
		t.Fatalf("grpc-web HTTP/2 after_head mock unexpectedly rejected: %v", err)
	}

	// Agreeing duplicate-case Content-Length headers remain allowed.
	agreeingCLMock := &Mock{Name: "m-cl-agree", Kind: HTTP2, Spec: MockSpec{
		HTTP2Req:  &HTTP2Req{Method: Method("GET")},
		HTTP2Resp: &HTTP2Resp{StatusCode: 200, Headers: map[string]string{"content-length": "10", "Content-Length": " 10 "}},
		Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true},
	}}
	if err := agreeingCLMock.ValidateFault(); err != nil {
		t.Fatalf("agreeing Content-Length HTTP/2 after_head mock unexpectedly rejected: %v", err)
	}
}

func TestFaultGRPCString(t *testing.T) {
	for _, tc := range []struct {
		f    *Fault
		want string
	}{
		{&Fault{Kind: FaultReset}, "upstream reset after 0 messages"},
		{&Fault{Kind: FaultReset, AfterHead: true, Messages: 2}, "upstream reset after the headers and 2 messages"},
		{&Fault{Kind: FaultTimeout, AfterHead: true, Messages: 1}, "upstream sent the headers and 1 message, then nothing until the application closed"},
		{&Fault{Kind: FaultTimeout}, "no answer until the application closed"},
		{&Fault{Kind: FaultDelay, Delay: 1500 * time.Millisecond}, "answer held 1.5s"},
		{nil, ""},
	} {
		if got := tc.f.GRPCString(); got != tc.want {
			t.Errorf("GRPCString(%+v) = %q, want %q", tc.f, got, tc.want)
		}
	}
}

// A replay summary says a gRPC mock's fault in messages, an HTTP one's in
// bytes.
func TestFaultServedSaysAGRPCFaultInMessages(t *testing.T) {
	f := &Fault{Kind: FaultReset, AfterHead: true, Messages: 2}
	for _, kind := range []Kind{GRPC_EXPORT, GRPCFault} {
		m := &Mock{Name: "g1", Kind: kind, Spec: MockSpec{Fault: f}}
		if got, want := m.FaultServed(), "g1: upstream reset after the headers and 2 messages, as recorded"; got != want {
			t.Errorf("%s: FaultServed() = %q, want %q", kind, got, want)
		}
	}
	h := &Mock{Name: "h1", Kind: HTTP, Spec: MockSpec{Fault: &Fault{Kind: FaultReset, AfterHead: true, BodyBytes: 4}}}
	if got, want := h.FaultServed(), "h1: upstream reset after the head and 4 body bytes, as recorded"; got != want {
		t.Errorf("HTTP: FaultServed() = %q, want %q", got, want)
	}
}

// An HTTP mock's kind mismatch is said as it always was (enterprise's mock
// check quotes it); a gRPC one's names its own kinds.
func TestFaultKindMismatchWording(t *testing.T) {
	f := &Fault{Kind: FaultReset}
	if got, want := FaultKindMismatch(HTTP, f), "an HTTP mock with a fault is written as kind HttpFault, not Http, so that a keploy that knows no faults skips it instead of serving its head as a whole answer; change its kind, or re-record it"; got != want {
		t.Errorf("HTTP: %q\nwant %q", got, want)
	}
	if got, want := FaultKindMismatch(GRPC_EXPORT, f), "a gRPC mock with a fault is written as kind GrpcFault, not gRPC, so that a keploy that knows no gRPC faults skips it instead of serving its messages as a whole answer; change its kind, or re-record it"; got != want {
		t.Errorf("gRPC: %q\nwant %q", got, want)
	}
}

// OpenAtStop round-trips through YAML and BSON, is omitted when false, survives
// LeavePayloadOnDisk, and is tolerated by a legacy YAML reader whose Fault
// struct has no open_at_stop field.
func TestFaultOpenAtStopRoundTripAndLegacyReader(t *testing.T) {
	want := Fault{
		Kind:       FaultTimeout,
		OpenAtStop: true,
		Observed:   "no answer by the recording's end",
	}
	raw, err := yaml.Marshal(want)
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}
	if !strings.Contains(string(raw), "open_at_stop: true") {
		t.Fatalf("yaml missing open_at_stop: true:\n%s", raw)
	}
	var got Fault
	if err := yaml.Unmarshal(raw, &got); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	if got != want {
		t.Fatalf("yaml round trip = %+v, want %+v", got, want)
	}

	plainRaw, err := yaml.Marshal(Fault{Kind: FaultTimeout})
	if err != nil {
		t.Fatalf("yaml.Marshal plain: %v", err)
	}
	if strings.Contains(string(plainRaw), "open_at_stop") {
		t.Fatalf("plain timeout fault unexpectedly wrote open_at_stop:\n%s", plainRaw)
	}

	// Legacy reader: a Fault struct without OpenAtStop decodes leniently and
	// sees a plain timeout fault.
	type legacyFault struct {
		Kind          FaultKind     `yaml:"kind"`
		AfterHead     bool          `yaml:"after_head,omitempty"`
		BodyBytes     int64         `yaml:"body_bytes,omitempty"`
		ContentLength int64         `yaml:"content_length,omitempty"`
		Chunked       bool          `yaml:"chunked,omitempty"`
		AppEndedFirst bool          `yaml:"app_ended_first,omitempty"`
		Delay         time.Duration `yaml:"delay,omitempty"`
		Observed      string        `yaml:"observed,omitempty"`
		Messages      int           `yaml:"messages,omitempty"`
	}
	var old legacyFault
	if err := yaml.Unmarshal(raw, &old); err != nil {
		t.Fatalf("legacy yaml.Unmarshal failed: %v", err)
	}
	if old.Kind != FaultTimeout || old.AfterHead || old.AppEndedFirst || old.Observed != want.Observed {
		t.Fatalf("legacy decode = %+v, want Kind=timeout without AfterHead/AppEndedFirst", old)
	}

	// BSON round trip.
	b, err := bson.Marshal(want)
	if err != nil {
		t.Fatalf("bson.Marshal: %v", err)
	}
	var gotBSON Fault
	if err := bson.Unmarshal(b, &gotBSON); err != nil || gotBSON != want {
		t.Fatalf("bson round trip = %+v (%v), want %+v", gotBSON, err, want)
	}
	if _, err := bson.Raw(b).LookupErr("open_at_stop"); err != nil {
		t.Fatalf("bson missing open_at_stop key: %v", err)
	}

	// Lazy payload copy (LeavePayloadOnDisk) preserves OpenAtStop and FaultServed.
	recorded := payloadMocks()
	src := &fileSource{recorded: recorded}
	m := recorded["http"]()
	m.Name = "mock-3"
	m.Spec.Fault = &want
	m.DeriveLifetime()
	m.LeavePayloadOnDisk(src, PayloadAt{Name: "http"})
	if got := m.FaultOf(); got == nil || *got != want {
		t.Fatalf("on-disk FaultOf() = %+v, want %+v", got, want)
	}
	if got, wantLine := m.FaultServed(), "mock-3: open when the recording stopped: no answer, held until the application closed, as recorded"; got != wantLine {
		t.Fatalf("on-disk FaultServed() = %q, want %q", got, wantLine)
	}
}
