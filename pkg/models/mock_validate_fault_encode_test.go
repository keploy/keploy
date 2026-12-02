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
			name: "http2 fault without enactor",
			mock: &Mock{Name: "h2-noen", Kind: HTTP2, Spec: MockSpec{Fault: &Fault{Kind: FaultTimeout, OpenAtStop: true}}},
			want: ErrFaultUnsupported,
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			faultEnactors.Delete(GRPC_EXPORT)
			faultEnactors.Delete(HTTP2)
			t.Cleanup(func() {
				faultEnactors.Delete(GRPC_EXPORT)
				faultEnactors.Delete(HTTP2)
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
