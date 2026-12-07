package testdb

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// A test case's ClientAddr, the recorded call's client, survives its file
// (YAML and JSON, HTTP and gRPC): kept for replay, though nothing reads it yet; a
// test case without one reads back without one.
func TestATestCasesClientAddrSurvivesItsFile(t *testing.T) {
	cases := map[string]models.TestCase{
		"http": {Kind: models.HTTP, Name: "test-1",
			HTTPReq:  models.HTTPReq{Method: "GET", URL: "http://app:8080/hello", ProtoMajor: 1, ProtoMinor: 1},
			HTTPResp: models.HTTPResp{StatusCode: 200}},
		"grpc": {Kind: models.GRPC_EXPORT, Name: "test-2"},
	}
	for name, tc := range cases {
		for _, addr := range []string{"10.244.0.68:38068", "[2001:db8::7]:4242", ""} {
			tc := tc
			tc.ClientAddr = addr
			t.Run(name+"/yaml/"+addr, func(t *testing.T) {
				doc, err := EncodeTestcase(tc, zap.NewNop())
				if err != nil {
					t.Fatal(err)
				}
				back, err := Decode(doc, zap.NewNop())
				if err != nil {
					t.Fatal(err)
				}
				if back.ClientAddr != addr {
					t.Fatalf("ClientAddr read back %q, want %q", back.ClientAddr, addr)
				}
			})
			t.Run(name+"/json/"+addr, func(t *testing.T) {
				doc, err := EncodeTestcaseJSON(tc, zap.NewNop())
				if err != nil {
					t.Fatal(err)
				}
				back, err := DecodeJSON(doc, zap.NewNop())
				if err != nil {
					t.Fatal(err)
				}
				if back.ClientAddr != addr {
					t.Fatalf("ClientAddr read back %q, want %q", back.ClientAddr, addr)
				}
			})
		}
	}
}
