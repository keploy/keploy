package models

import (
	"errors"
	"testing"
	"time"
)

func TestValidateFaultForEncode(t *testing.T) {
	if err := (*Mock)(nil).ValidateFaultForEncode(); err != nil {
		t.Fatalf("nil mock: %v", err)
	}
	if err := (&Mock{Kind: HTTP, Name: "plain"}).ValidateFaultForEncode(); err != nil {
		t.Fatalf("plain HTTP mock: %v", err)
	}

	grpcResp := &GrpcResp{}
	grpcResp.SetMessages([]GrpcLengthPrefixedMessage{{DecodedData: `1: 1`}})

	for _, tc := range []struct {
		name string
		mock *Mock
		want error // nil = accept; else errors.Is target
	}{
		{
			name: "http valid timeout",
			mock: &Mock{Name: "h-ok", Kind: HTTP, Spec: MockSpec{Fault: &Fault{Kind: FaultTimeout}}},
			want: nil,
		},
		{
			name: "http valid open_at_stop",
			mock: &Mock{Name: "h-oas", Kind: HTTP, Spec: MockSpec{Fault: &Fault{Kind: FaultTimeout, OpenAtStop: true}}},
			want: nil,
		},
		{
			name: "http unknown fault kind bogus",
			mock: &Mock{Name: "h-bogus", Kind: HTTP, Spec: MockSpec{Fault: &Fault{Kind: "bogus"}}},
			want: ErrFaultUnsupported,
		},
		{
			name: "http empty fault kind",
			mock: &Mock{Name: "h-empty", Kind: HTTP, Spec: MockSpec{Fault: &Fault{}}},
			want: ErrFaultInvalid,
		},
		{
			name: "http reset with open_at_stop",
			mock: &Mock{Name: "h-reset-oas", Kind: HTTP, Spec: MockSpec{Fault: &Fault{Kind: FaultReset, OpenAtStop: true}}},
			want: ErrFaultInvalid,
		},
		{
			name: "http eof with after_head",
			mock: &Mock{Name: "h-eof-ah", Kind: HTTP, Spec: MockSpec{Fault: &Fault{Kind: FaultEOF, AfterHead: true}}},
			want: ErrFaultInvalid,
		},
		{
			name: "http fault with messages",
			mock: &Mock{Name: "h-msgs", Kind: HTTP, Spec: MockSpec{Fault: &Fault{Kind: FaultReset, AfterHead: true, Messages: 1}}},
			want: ErrFaultInvalid,
		},
		{
			name: "grpc valid reset without enactor",
			mock: &Mock{Name: "g-ok", Kind: GRPC_EXPORT, Spec: MockSpec{GRPCResp: grpcResp, Fault: &Fault{Kind: FaultReset}}},
			want: nil,
		},
		{
			name: "grpc valid delay without enactor",
			mock: &Mock{Name: "g-delay", Kind: GRPC_EXPORT, Spec: MockSpec{GRPCResp: grpcResp, Fault: &Fault{Kind: FaultDelay, Delay: time.Second}}},
			want: nil,
		},
		{
			name: "grpc unknown fault kind bogus",
			mock: &Mock{Name: "g-bogus", Kind: GRPC_EXPORT, Spec: MockSpec{GRPCResp: grpcResp, Fault: &Fault{Kind: "bogus"}}},
			want: ErrFaultUnsupported,
		},
		{
			name: "grpc empty fault kind",
			mock: &Mock{Name: "g-empty", Kind: GRPC_EXPORT, Spec: MockSpec{GRPCResp: grpcResp, Fault: &Fault{}}},
			want: ErrFaultInvalid,
		},
		{
			name: "grpc reset with open_at_stop",
			mock: &Mock{Name: "g-reset-oas", Kind: GRPC_EXPORT, Spec: MockSpec{GRPCResp: grpcResp, Fault: &Fault{Kind: FaultReset, OpenAtStop: true}}},
			want: ErrFaultInvalid,
		},
		{
			name: "grpc http-only eof fault",
			mock: &Mock{Name: "g-eof", Kind: GRPC_EXPORT, Spec: MockSpec{GRPCResp: grpcResp, Fault: &Fault{Kind: FaultEOF}}},
			want: ErrFaultInvalid,
		},
		{
			name: "grpc body_bytes rejected",
			mock: &Mock{Name: "g-bb", Kind: GRPC_EXPORT, Spec: MockSpec{GRPCResp: grpcResp, Fault: &Fault{Kind: FaultReset, AfterHead: true, BodyBytes: 3}}},
			want: ErrFaultInvalid,
		},
		{
			name: "grpc messages exceed recorded count",
			mock: &Mock{Name: "g-msgs", Kind: GRPC_EXPORT, Spec: MockSpec{GRPCResp: grpcResp, Fault: &Fault{Kind: FaultReset, AfterHead: true, Messages: 5}}},
			want: ErrFaultInvalid,
		},
		{
			name: "http2 valid open_at_stop without enactor",
			mock: &Mock{
				Name: "h2-oas",
				Kind: HTTP2,
				Spec: MockSpec{
					HTTP2Req:  &HTTP2Req{Method: Method("GET"), URL: "/v1/values?version=2&watch=true"},
					HTTP2Resp: &HTTP2Resp{},
					Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true},
				},
			},
			want: nil,
		},
		{
			name: "http2 valid open_at_stop after_head head-only without enactor",
			mock: &Mock{
				Name: "h2-oas-ah-head",
				Kind: HTTP2,
				Spec: MockSpec{
					HTTP2Req:  &HTTP2Req{Method: Method("GET"), URL: "/v1/values?version=2&watch=true"},
					HTTP2Resp: &HTTP2Resp{StatusCode: 200, Headers: map[string]string{"content-type": "text/event-stream"}},
					Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true},
				},
			},
			want: nil,
		},
		{
			name: "http2 valid open_at_stop after_head partial-body without enactor",
			mock: &Mock{
				Name: "h2-oas-ah-body",
				Kind: HTTP2,
				Spec: MockSpec{
					HTTP2Req: &HTTP2Req{Method: Method("GET"), URL: "/v1/values?version=2&watch=true"},
					HTTP2Resp: &HTTP2Resp{
						StatusCode: 200,
						Headers:    map[string]string{"content-type": "text/event-stream", "content-length": "100"},
						Body:       "data: initial\n\n",
					},
					Fault: &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true, BodyBytes: 15},
				},
			},
			want: nil,
		},
		{
			name: "http2 unknown fault kind bogus",
			mock: &Mock{Name: "h2-bogus", Kind: HTTP2, Spec: MockSpec{HTTP2Resp: &HTTP2Resp{}, Fault: &Fault{Kind: "bogus"}}},
			want: ErrFaultUnsupported,
		},
		{
			name: "http2 empty fault kind",
			mock: &Mock{Name: "h2-empty", Kind: HTTP2, Spec: MockSpec{HTTP2Resp: &HTTP2Resp{}, Fault: &Fault{}}},
			want: ErrFaultInvalid,
		},
		{
			name: "http2 reset with open_at_stop",
			mock: &Mock{Name: "h2-reset-oas", Kind: HTTP2, Spec: MockSpec{HTTP2Resp: &HTTP2Resp{}, Fault: &Fault{Kind: FaultReset, OpenAtStop: true}}},
			want: ErrFaultInvalid,
		},
		{
			name: "http2 timeout without open_at_stop",
			mock: &Mock{Name: "h2-to", Kind: HTTP2, Spec: MockSpec{HTTP2Resp: &HTTP2Resp{}, Fault: &Fault{Kind: FaultTimeout}}},
			want: ErrFaultUnsupported,
		},
		{
			name: "http2 reset unsupported",
			mock: &Mock{Name: "h2-reset", Kind: HTTP2, Spec: MockSpec{HTTP2Resp: &HTTP2Resp{}, Fault: &Fault{Kind: FaultReset}}},
			want: ErrFaultUnsupported,
		},
		{
			name: "http2 fault with messages",
			mock: &Mock{Name: "h2-msgs", Kind: HTTP2, Spec: MockSpec{HTTP2Resp: &HTTP2Resp{}, Fault: &Fault{Kind: FaultTimeout, OpenAtStop: true, Messages: 1}}},
			want: ErrFaultInvalid,
		},
		{
			name: "http2 after_head chunked unsupported",
			mock: &Mock{
				Name: "h2-ah-chunked",
				Kind: HTTP2,
				Spec: MockSpec{
					HTTP2Req:  &HTTP2Req{Method: Method("GET")},
					HTTP2Resp: &HTTP2Resp{StatusCode: 200},
					Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true, Chunked: true},
				},
			},
			want: ErrFaultUnsupported,
		},
		{
			name: "http2 empty kind with after_head and chunked is invalid not unsupported",
			mock: &Mock{
				Name: "h2-empty-ah-chunked",
				Kind: HTTP2,
				Spec: MockSpec{
					HTTP2Resp: &HTTP2Resp{StatusCode: 200},
					Fault:     &Fault{AfterHead: true, Chunked: true},
				},
			},
			want: ErrFaultInvalid,
		},
		{
			name: "http2 reset with after_head and chunked is invalid not unsupported",
			mock: &Mock{
				Name: "h2-reset-ah-chunked",
				Kind: HTTP2,
				Spec: MockSpec{
					HTTP2Resp: &HTTP2Resp{StatusCode: 200},
					Fault:     &Fault{Kind: FaultReset, AfterHead: true, Chunked: true},
				},
			},
			want: ErrFaultInvalid,
		},
		{
			name: "http2 open_at_stop after_head chunked with app_ended_first is invalid",
			mock: &Mock{
				Name: "h2-oas-ah-chunked-aef",
				Kind: HTTP2,
				Spec: MockSpec{
					HTTP2Resp: &HTTP2Resp{StatusCode: 200},
					Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true, Chunked: true, AppEndedFirst: true},
				},
			},
			want: ErrFaultInvalid,
		},
		{
			name: "http2 after_head bodyless 204 rejected",
			mock: &Mock{
				Name: "h2-ah-204",
				Kind: HTTP2,
				Spec: MockSpec{
					HTTP2Req:  &HTTP2Req{Method: Method("GET")},
					HTTP2Resp: &HTTP2Resp{StatusCode: 204},
					Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true},
				},
			},
			want: ErrFaultInvalid,
		},
		{
			name: "http2 after_head trailers rejected",
			mock: &Mock{
				Name: "h2-ah-trailers",
				Kind: HTTP2,
				Spec: MockSpec{
					HTTP2Req:  &HTTP2Req{Method: Method("GET")},
					HTTP2Resp: &HTTP2Resp{StatusCode: 200, Trailers: map[string]string{"x-t": "1"}},
					Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true},
				},
			},
			want: ErrFaultInvalid,
		},
		{
			name: "http2 after_head gRPC response content-type rejected",
			mock: &Mock{
				Name: "h2-ah-grpc",
				Kind: HTTP2,
				Spec: MockSpec{
					HTTP2Req:  &HTTP2Req{Method: Method("POST")},
					HTTP2Resp: &HTTP2Resp{StatusCode: 200, Headers: map[string]string{"content-type": "application/grpc"}},
					Fault:     &Fault{Kind: FaultTimeout, OpenAtStop: true, AfterHead: true},
				},
			},
			want: ErrFaultInvalid,
		},
		{
			name: "mongo with fault",
			mock: &Mock{Name: "mongo-f", Kind: Mongo, Spec: MockSpec{Fault: &Fault{Kind: FaultEOF}}},
			want: ErrFaultUnsupported,
		},
		{
			name: "disk-only HttpFault kind with fault",
			mock: &Mock{Name: "disk-hf", Kind: HTTPFault, Spec: MockSpec{Fault: &Fault{Kind: FaultTimeout}}},
			want: ErrFaultUnsupported,
		},
		{
			name: "disk-only GrpcFault kind with fault",
			mock: &Mock{Name: "disk-gf", Kind: GRPCFault, Spec: MockSpec{Fault: &Fault{Kind: FaultTimeout}}},
			want: ErrFaultUnsupported,
		},
		{
			name: "disk-only Http2Fault kind with fault",
			mock: &Mock{Name: "disk-h2f", Kind: HTTP2Fault, Spec: MockSpec{HTTP2Resp: &HTTP2Resp{}, Fault: &Fault{Kind: FaultTimeout, OpenAtStop: true}}},
			want: ErrFaultUnsupported,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			faultEnactors.Delete(GRPC_EXPORT)
			faultEnactors.Delete(HTTP2)
			UnregisterHTTP2AfterHeadFaultEnactor()
			t.Cleanup(func() {
				faultEnactors.Delete(GRPC_EXPORT)
				faultEnactors.Delete(HTTP2)
				UnregisterHTTP2AfterHeadFaultEnactor()
			})
			err := tc.mock.ValidateFaultForEncode()
			if tc.want == nil {
				if err != nil {
					t.Fatalf("ValidateFaultForEncode() = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("ValidateFaultForEncode() = %v, want errors.Is(_, %v)", err, tc.want)
			}
		})
	}
}

func TestValidateSpec_HTTP2AndHTTP2Fault(t *testing.T) {
	for _, kind := range []Kind{HTTP2, HTTP2Fault} {
		t.Run(string(kind), func(t *testing.T) {
			if err := (&Mock{Name: "ok", Kind: kind, Spec: MockSpec{HTTP2Req: &HTTP2Req{}, HTTP2Resp: &HTTP2Resp{}}}).ValidateSpec(); err != nil {
				t.Fatalf("valid %s rejected: %v", kind, err)
			}
			if err := (&Mock{Name: "no-req", Kind: kind, Spec: MockSpec{HTTP2Resp: &HTTP2Resp{}}}).ValidateSpec(); !errors.Is(err, ErrMockMalformed) {
				t.Fatalf("%s nil HTTP2Req: got %v, want ErrMockMalformed", kind, err)
			}
			if err := (&Mock{Name: "no-resp", Kind: kind, Spec: MockSpec{HTTP2Req: &HTTP2Req{}}}).ValidateSpec(); !errors.Is(err, ErrMockMalformed) {
				t.Fatalf("%s nil HTTP2Resp: got %v, want ErrMockMalformed", kind, err)
			}
		})
	}
}
