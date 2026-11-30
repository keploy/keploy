package models

import (
	"strings"
	"testing"
)

func grpcWorkerMock(name, method, reqBody, respBody string) *Mock {
	req := &GrpcReq{Headers: GrpcHeaders{PseudoHeaders: map[string]string{":path": method, ":authority": "orders:50051"}}}
	req.SetMessages([]GrpcLengthPrefixedMessage{{DecodedData: reqBody}})
	resp := &GrpcResp{Headers: GrpcHeaders{PseudoHeaders: map[string]string{":status": "200"}}}
	resp.SetMessages([]GrpcLengthPrefixedMessage{{DecodedData: respBody}})
	return &Mock{Name: name, Kind: GRPC_EXPORT, Spec: MockSpec{
		Metadata: map[string]string{"destAddr": "10.0.0.7:50051"},
		GRPCReq:  req, GRPCResp: resp,
	}}
}

// A worker-mock rule names a gRPC call by its method (":path"), as an HTTP
// rule names a call by its path: a glob, a regex, and the answer's messages.
func TestWorkerMockRuleMatchesAGRPCCallByItsMethod(t *testing.T) {
	poll := grpcWorkerMock("mock-1", "/jobs.Jobs/Poll", `1: {"w-1"}`, `1: {"none"}`)
	other := grpcWorkerMock("mock-2", "/orders.Orders/Get", `1: {"o-1"}`, `1: {"o-1"}`)
	for _, c := range []struct {
		name  string
		match map[string]string
		poll  bool
		other bool
	}{
		{"a method glob", map[string]string{"path": "/jobs.Jobs/*"}, true, false},
		{"an exact method", map[string]string{"path": "/orders.Orders/Get"}, false, true},
		{"a method regex", map[string]string{"pathregex": `^/jobs\.`}, true, false},
		{"the answer", map[string]string{"path": "/jobs.Jobs/*", "response": `"none"`}, true, false},
		{"an answer it does not give", map[string]string{"path": "/jobs.Jobs/*", "response": `"job-`}, false, false},
		{"a destination", map[string]string{"destination": "10.0.0.7:*"}, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := WorkerMockRule{Kind: string(GRPC_EXPORT), Match: c.match}
			if p := r.Validate(); len(p) > 0 {
				t.Fatalf("refused: %v", p)
			}
			if got := r.Matches(poll); got != c.poll {
				t.Fatalf("Poll: %v, want %v", got, c.poll)
			}
			if got := r.Matches(other); got != c.other {
				t.Fatalf("Get: %v, want %v", got, c.other)
			}
		})
	}
	if p := (WorkerMockRule{Kind: string(GRPC_EXPORT), Match: map[string]string{"method": "POST"}}).Validate(); len(p) == 0 {
		t.Fatal("a gRPC rule with an HTTP method key was accepted")
	}
}

// A rule derived from a gRPC mock names its method; a call's key tells two
// calls of a method apart by what they sent.
func TestWorkerMockRuleForAGRPCMock(t *testing.T) {
	m := grpcWorkerMock("mock-1", "/jobs.Jobs/Poll", `1: {"w-1"}`, `1: {"none"}`)
	r, err := SuggestWorkerMockRule(m)
	if err != nil {
		t.Fatal(err)
	}
	if r.Match["path"] != "/jobs.Jobs/Poll" || !r.Matches(m) {
		t.Fatalf("derived rule %+v does not name the mock's method", r)
	}
	if _, err := SuggestWorkerMockRule(&Mock{Name: "m", Kind: GRPC_EXPORT}); err == nil {
		t.Fatal("a gRPC mock with no method gave a rule")
	}
	k1, _ := WorkerMockCallKeyDetails(m)
	k2, _ := WorkerMockCallKeyDetails(grpcWorkerMock("mock-2", "/jobs.Jobs/Poll", `1: {"w-2"}`, `1: {"none"}`))
	k3, _ := WorkerMockCallKeyDetails(grpcWorkerMock("mock-3", "/jobs.Jobs/Poll", `1: {"w-1"}`, `1: {"job"}`))
	if k1 == k2 || k1 != k3 || !strings.Contains(k1, "/jobs.Jobs/Poll") {
		t.Fatalf("call keys: %q %q %q; want two calls that sent other messages apart, the same call whatever it got alike", k1, k2, k3)
	}
}
