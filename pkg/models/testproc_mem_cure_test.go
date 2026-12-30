package models

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"
)

type stubPayloadSource struct{}

func (stubPayloadSource) LoadPayload(context.Context, PayloadAt) (*Mock, error) {
	return nil, nil
}

func (stubPayloadSource) SetPayloadMutator(PayloadMutator) {}

func (stubPayloadSource) PayloadMutator() PayloadMutator { return nil }

func TestDeriveWindowMappingsWith_OmitFormattedTimestamps_BitForBitParity(t *testing.T) {
	base := time.Date(2026, 12, 28, 5, 0, 0, 123456789, time.UTC)
	windows := []TestWindow{
		{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(20 * time.Second), Clock: "mono"},
		{TestCase: "test-2", Start: base.Add(15 * time.Second), End: base.Add(25 * time.Second), Clock: "mono"},
		{TestCase: "test-3", Start: base.Add(40 * time.Second), End: base.Add(50 * time.Second), Clock: "mono"},
	}

	mocks := []WindowedMock{
		// Pre-start worker mock
		{Name: "m-pre", Kind: HTTP, At: base.Add(1 * time.Second), Res: base.Add(2 * time.Second), Place: base.Add(1 * time.Second), TestMock: true},
		// In-flight into test-1 (stays in test-1)
		{Name: "m-inflight-read", Kind: HTTP, At: base.Add(8 * time.Second), Res: base.Add(11 * time.Second), Place: base.Add(8 * time.Second), TestMock: true, InFlight: true},
		// In-flight into test-3 with WriteKind+Clock (routed under RouteInFlightWrites)
		{Name: "m-inflight-write", Kind: HTTP, At: base.Add(38 * time.Second), Res: base.Add(41 * time.Second), Place: base.Add(38 * time.Second), TestMock: true, InFlight: true, Clock: "mono", WriteKind: "POST"},
		// Single-window owned by test-1
		{Name: "m-t1", Kind: HTTP, At: base.Add(12 * time.Second), Res: base.Add(12*time.Second + 5*time.Millisecond), Place: base.Add(12 * time.Second), TestMock: true},
		// Overlapping window (test-1 & test-2 concurrency group)
		{Name: "m-overlap", Kind: HTTP, At: base.Add(17 * time.Second), Res: base.Add(17*time.Second + 5*time.Millisecond), Place: base.Add(17 * time.Second), TestMock: true},
		// Idle answer inside test-2 window -> worker
		{Name: "m-idle", Kind: HTTP, At: base.Add(18 * time.Second), Res: base.Add(18*time.Second + 2*time.Millisecond), Place: base.Add(18 * time.Second), TestMock: true, Idle: true},
		// Gap between test-2 and test-3 -> worker placed after test-2
		{Name: "m-gap", Kind: HTTP, At: base.Add(30 * time.Second), Res: base.Add(30*time.Second + 3*time.Millisecond), Place: base.Add(30 * time.Second), TestMock: true},
		// Proven background consumer poll outside + bookkeeping inside test-3
		{Name: "m-bg-poll", Kind: KAFKA, At: base.Add(31 * time.Second), Res: base.Add(31*time.Second + 1*time.Millisecond), Place: base.Add(31 * time.Second), TestMock: true, ConsumerLoop: ConsumerLoopPoll, ConsumerClient: "c1"},
		{Name: "m-bg-commit", Kind: KAFKA, At: base.Add(42 * time.Second), Res: base.Add(42*time.Second + 1*time.Millisecond), Place: base.Add(42 * time.Second), TestMock: true, ConsumerLoop: ConsumerLoopBookkeeping, ConsumerClient: "c1"},
		// Post-last-test worker mock (AtStop candidate)
		{Name: "m-post", Kind: HTTP, At: base.Add(60 * time.Second), Res: base.Add(60*time.Second + 4*time.Millisecond), Place: base.Add(60 * time.Second), TestMock: true},
	}
	// Add 200 extra gap mocks so the len(ms) > 64 worker pre-sizing path runs too.
	for i := 0; i < 200; i++ {
		at := base.Add(26*time.Second + time.Duration(i)*time.Millisecond)
		mocks = append(mocks, WindowedMock{
			Name:     fmt.Sprintf("m-bulk-%03d", i),
			Kind:     HTTP,
			At:       at,
			Res:      at.Add(500 * time.Microsecond),
			Place:    at,
			TestMock: true,
		})
	}

	stripTS := func(entries []MockEntry) []MockEntry {
		cp := make([]MockEntry, len(entries))
		for i, e := range entries {
			e.ReqTimestampMock = ""
			e.ResTimestampMock = ""
			cp[i] = e
		}
		return cp
	}

	for _, route := range []bool{false, true} {
		t.Run(fmt.Sprintf("route=%v", route), func(t *testing.T) {
			full := DeriveWindowMappingsWith(windows, mocks, DeriveOptions{RouteInFlightWrites: route})
			slim := DeriveWindowMappingsWith(windows, mocks, DeriveOptions{RouteInFlightWrites: route, OmitFormattedTimestamps: true})

			if !reflect.DeepEqual(full.Groups, slim.Groups) {
				t.Fatalf("Groups mismatch:\nfull=%+v\nslim=%+v", full.Groups, slim.Groups)
			}
			if !reflect.DeepEqual(full.Concurrent, slim.Concurrent) {
				t.Fatalf("Concurrent mismatch:\nfull=%+v\nslim=%+v", full.Concurrent, slim.Concurrent)
			}
			if !reflect.DeepEqual(full.Routed, slim.Routed) {
				t.Fatalf("Routed mismatch:\nfull=%+v\nslim=%+v", full.Routed, slim.Routed)
			}
			if len(full.Tests) != len(slim.Tests) {
				t.Fatalf("Tests len mismatch: full=%d slim=%d", len(full.Tests), len(slim.Tests))
			}
			for i := range full.Tests {
				if full.Tests[i].ID != slim.Tests[i].ID {
					t.Fatalf("Tests[%d].ID mismatch: %q vs %q", i, full.Tests[i].ID, slim.Tests[i].ID)
				}
				for j, e := range slim.Tests[i].Mocks {
					if e.ReqTimestampMock != "" || e.ResTimestampMock != "" {
						t.Fatalf("slim Tests[%d].Mocks[%d] kept formatted timestamps: req=%q res=%q", i, j, e.ReqTimestampMock, e.ResTimestampMock)
					}
				}
				if !reflect.DeepEqual(stripTS(full.Tests[i].Mocks), slim.Tests[i].Mocks) {
					t.Fatalf("Tests[%d].Mocks mismatch:\nfull=%+v\nslim=%+v", i, stripTS(full.Tests[i].Mocks), slim.Tests[i].Mocks)
				}
			}
			for i, e := range slim.Worker {
				if e.ReqTimestampMock != "" || e.ResTimestampMock != "" {
					t.Fatalf("slim Worker[%d] kept formatted timestamps: req=%q res=%q", i, e.ReqTimestampMock, e.ResTimestampMock)
				}
			}
			if !reflect.DeepEqual(stripTS(full.Worker), slim.Worker) {
				t.Fatalf("Worker mismatch (len full=%d slim=%d)", len(full.Worker), len(slim.Worker))
			}
			// Verify pre-sizing did not waste extra slice capacity.
			if cap(slim.Worker) != len(slim.Worker) {
				t.Fatalf("Worker capacity not exact: len=%d cap=%d", len(slim.Worker), cap(slim.Worker))
			}
		})
	}
}

func TestLeavePayloadOnDisk_PassThroughZeroAllocAndExactEquivalence(t *testing.T) {
	makeHTTPMock := func(name, method, rawURL string, hdr map[string]string) *Mock {
		return &Mock{
			Version: GetVersion(),
			Name:    name,
			Kind:    HTTP,
			Spec: MockSpec{
				HTTPReq: &HTTPReq{
					Method: Method(method),
					URL:    rawURL,
					Header: hdr,
				},
				HTTPResp: &HTTPResp{StatusCode: 200},
			},
		}
	}

	cases := []struct {
		name          string
		mock          *Mock
		wantNilStruct bool
		wantNilHdr    bool
	}{
		{
			name: "sqs_send_message_ordinary_content_type",
			mock: makeHTTPMock("sqs-1", "POST", "/", map[string]string{
				"Host":         "127.0.0.1:9324",
				"Content-Type": "application/x-amz-json-1.0",
				"X-Amz-Target": "AmazonSQS.SendMessage",
			}),
			wantNilStruct: true,
			wantNilHdr:    true,
		},
		{
			name: "ordinary_http_json",
			mock: makeHTTPMock("http-1", "GET", "/own/2000000", map[string]string{
				"Host":         "127.0.0.1:8097",
				"Content-Type": "application/json",
			}),
			wantNilStruct: true,
			wantNilHdr:    true,
		},
		{
			name: "otlp_protobuf_fingerprint_retained",
			mock: makeHTTPMock("otlp-1", "POST", "http://collector:4318/v1/traces", map[string]string{
				"Host":         "collector:4318",
				"Content-Type": "application/x-protobuf",
			}),
			wantNilStruct: true,
			wantNilHdr:    false,
		},
		{
			name: "elastic_apm_ndjson_fingerprint_retained",
			mock: makeHTTPMock("eapm-1", "POST", "http://apm:8200/intake/v2/events", map[string]string{
				"Host":         "apm:8200",
				"Content-Type": "application/x-ndjson; charset=utf-8",
			}),
			wantNilStruct: true,
			wantNilHdr:    false,
		},
		{
			name: "datadog_header_fingerprint_retained",
			mock: makeHTTPMock("dd-1", "POST", "http://dd:8126/v0.4/traces", map[string]string{
				"Host":              "dd:8126",
				"Datadog-Meta-Lang": "go",
			}),
			wantNilStruct: true,
			wantNilHdr:    false,
		},
		{
			name: "host_header_differs_from_url_host",
			mock: makeHTTPMock("vhost-1", "POST", "http://127.0.0.1:8080/v1/traces", map[string]string{
				"Host":         "telemetry.internal:8080",
				"Content-Type": "application/json",
			}),
			wantNilStruct: false,
			wantNilHdr:    true,
		},
	}

	ruleSets := []struct {
		name  string
		ports []PassThroughRule
		hosts []PassThroughRule
	}{
		{name: "no_user_rules"},
		{
			name:  "dynamic_user_port_9324",
			ports: []PassThroughRule{{Port: 9324, Mode: PassThroughSkip}},
		},
		{
			name:  "dynamic_user_host_telemetry",
			hosts: []PassThroughRule{{Host: "telemetry.internal", Mode: PassThroughRecordOne}},
		},
		{
			name:  "user_disables_otlp_builtin",
			hosts: []PassThroughRule{{ID: "otlp-http-traces", Mode: PassThroughOff}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inMem := tc.mock.DeepCopy()
			onDisk := tc.mock.DeepCopy()
			onDisk.LeavePayloadOnDisk(stubPayloadSource{}, PayloadAt{Offset: 0, Length: 128, Name: onDisk.Name})

			if tc.wantNilStruct && onDisk.onDisk.httpPassThrough != nil {
				t.Fatalf("expected nil fallback httpPassThrough struct for %s, got %+v", tc.name, onDisk.onDisk.httpPassThrough)
			}
			if !tc.wantNilStruct && onDisk.onDisk.httpPassThrough == nil {
				t.Fatalf("expected fallback httpPassThrough struct when Host header differs from URL host")
			}
			if tc.wantNilHdr {
				if onDisk.onDisk.httpPassThroughHdr != nil {
					t.Fatalf("expected nil httpPassThroughHdr for %s, got %+v", tc.name, onDisk.onDisk.httpPassThroughHdr)
				}
				if onDisk.onDisk.httpPassThrough != nil && onDisk.onDisk.httpPassThrough.header != nil {
					t.Fatalf("expected nil fallback header map for %s, got %+v", tc.name, onDisk.onDisk.httpPassThrough.header)
				}
			} else if onDisk.onDisk.httpPassThroughHdr == nil {
				t.Fatalf("expected telemetry fingerprint header to be retained for %s", tc.name)
			}

			for _, rs := range ruleSets {
				want := inMem.AnsweredByPassThrough(rs.ports, rs.hosts)
				got := onDisk.AnsweredByPassThrough(rs.ports, rs.hosts)
				if got != want {
					t.Fatalf("ruleSet=%s: AnsweredByPassThrough mismatch: onDisk=%v inMem=%v", rs.name, got, want)
				}
			}
		})
	}
}
