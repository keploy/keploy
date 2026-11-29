package mockdb

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.uber.org/zap"
)

func grpcFaultMock(name string, f *models.Fault) *models.Mock {
	req := &models.GrpcReq{Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/shop.Orders/Watch", ":method": "POST"}, OrdinaryHeaders: map[string]string{"content-type": "application/grpc"}}}
	req.SetMessages([]models.GrpcLengthPrefixedMessage{{DecodedData: `1: {"o-1"}`}})
	resp := &models.GrpcResp{Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":status": "200"}}, Trailers: models.GrpcHeaders{OrdinaryHeaders: map[string]string{"grpc-status": "0"}}}
	resp.SetMessages([]models.GrpcLengthPrefixedMessage{{DecodedData: `1: 1`}, {DecodedData: `1: 2`}})
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return &models.Mock{Version: models.GetVersion(), Name: name, Kind: models.GRPC_EXPORT, Spec: models.MockSpec{
		Metadata: map[string]string{"type": "config"}, GRPCReq: req, GRPCResp: resp, Fault: f,
		ReqTimestampMock: at, ResTimestampMock: at.Add(time.Millisecond),
	}}
}

// A gRPC mock's fault is written and read back in every format a set is
// stored in, as an HTTP mock's is, under its kind.
func TestAGRPCMocksFaultRoundTrips(t *testing.T) {
	want := models.Fault{Kind: models.FaultReset, AfterHead: true, Messages: 1}
	for _, format := range []string{"yaml", "json", "gob"} {
		t.Run(format, func(t *testing.T) {
			t.Setenv("KEPLOY_MOCK_FORMAT", format)
			dir := t.TempDir()
			ys := New(zap.NewNop(), dir, "mocks")
			f := want
			if err := ys.InsertMock(context.Background(), grpcFaultMock("m", &f), pruneSet); err != nil {
				t.Fatal(err)
			}
			if err := ys.Close(); err != nil {
				t.Fatal(err)
			}
			got := readSet(t, zap.NewNop(), dir, format)
			if len(got) != 1 || got[0].Kind != models.GRPC_EXPORT || got[0].FaultOf() == nil || *got[0].FaultOf() != want {
				t.Fatalf("read back %+v; want the gRPC mock with %+v", got, want)
			}
			if format == "gob" {
				return
			}
			// On disk it is of kind GrpcFault, which a keploy that enacts no
			// gRPC faults skips instead of serving the answer whole.
			var raw []byte
			files, _ := filepath.Glob(filepath.Join(dir, pruneSet, "mocks*"))
			for _, f := range files {
				b, err := os.ReadFile(f)
				if err != nil {
					t.Fatal(err)
				}
				raw = append(raw, b...)
			}
			if !strings.Contains(string(raw), string(models.GRPCFault)) || strings.Contains(string(raw), "kind: gRPC\n") || strings.Contains(string(raw), `"kind":"gRPC"`) {
				t.Fatalf("written as:\n%s\nwant kind %s", raw, models.GRPCFault)
			}
		})
	}
}

// A gRPC mock's fault must go with its kind: under kind gRPC (the kind an
// older keploy serves whole) it is skipped, and a GrpcFault document with no
// fault is skipped too; neither is served.
func TestAGRPCMocksFaultMustGoWithItsKind(t *testing.T) {
	doc := func(kind, fault string) string {
		return "version: api.keploy.io/v1beta1\nkind: " + kind + "\nname: m\nspec:\n  metadata: {}\n" + fault +
			"  grpcReq:\n    headers:\n      pseudo_headers:\n        \":path\": /p.S/M\n    body:\n      compression_flag: 0\n      message_length: 0\n      decoded_data: \"\"\n" +
			"  grpcResp:\n    headers:\n      pseudo_headers: {}\n      ordinary_headers: {}\n    body:\n      compression_flag: 0\n      message_length: 0\n      decoded_data: \"\"\n    trailers:\n      pseudo_headers: {}\n      ordinary_headers:\n        grpc-status: \"0\"\n"
	}
	const fault = "  fault:\n    kind: reset\n"
	for name, c := range map[string]struct {
		text   string
		served bool
	}{
		"a fault under kind gRPC":  {doc("gRPC", fault), false},
		"GrpcFault with no fault":  {doc("GrpcFault", ""), false},
		"GrpcFault with its fault": {doc("GrpcFault", fault), true},
		"a whole gRPC answer":      {doc("gRPC", ""), true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, pruneSet), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, pruneSet, "mocks.yaml"), []byte(c.text), 0o644); err != nil {
				t.Fatal(err)
			}
			got := readSet(t, zap.NewNop(), dir, "yaml")
			if served := len(got) == 1; served != c.served {
				t.Fatalf("read %+v; want served=%v", got, c.served)
			}
			if c.served && got[0].Kind != models.GRPC_EXPORT {
				t.Fatalf("read as kind %s, want gRPC", got[0].Kind)
			}
		})
	}
}

// A fault a gRPC answer cannot end in, or that its recording cannot hold,
// is refused, saying what to write.
func TestAGRPCMocksFaultIsValidated(t *testing.T) {
	for _, c := range []struct {
		f    models.Fault
		want string
	}{
		{models.Fault{Kind: models.FaultReset}, ""},
		{models.Fault{Kind: models.FaultTimeout, AfterHead: true, Messages: 2}, ""},
		{models.Fault{Kind: models.FaultDelay, Delay: time.Second}, ""},
		{models.Fault{Kind: models.FaultTruncate}, "HTTP body's framing"},
		{models.Fault{Kind: models.FaultEOF}, "HTTP body's framing"},
		{models.Fault{Kind: models.FaultStoppedReading}, "HTTP body's framing"},
		{models.Fault{Kind: models.FaultReset, BodyBytes: 3, AfterHead: true}, "counted in messages"},
		{models.Fault{Kind: models.FaultReset, Messages: 1}, "without after_head"},
		{models.Fault{Kind: models.FaultReset, AfterHead: true, Messages: 3}, "the recorded answer has 2"},
		{models.Fault{Kind: models.FaultReset, AfterHead: true, Messages: -1}, "not negative"},
	} {
		f := c.f
		err := grpcFaultMock("m", &f).ValidateFault()
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%+v refused: %v", c.f, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%+v: %v; want it refused saying %q", c.f, err, c.want)
		}
	}
	// An HTTP call is counted in bytes.
	h := variablesMock()
	h.Spec.Fault = &models.Fault{Kind: models.FaultReset, AfterHead: true, Messages: 1}
	if err := h.ValidateFault(); err == nil {
		t.Error("an HTTP fault counted in messages was accepted")
	}
	// Any other kind still enacts none.
	m := pruneMongoMock(0)
	m.Spec.Fault = &models.Fault{Kind: models.FaultReset}
	if err := m.ValidateFault(); !errors.Is(err, models.ErrFaultUnsupported) {
		t.Errorf("a Mongo fault: %v; want ErrFaultUnsupported", err)
	}
}

// The JSON mock encoding (EncodeMockJSON / DecodeMocksJSON) carries a gRPC
// mock's fault too.
func TestAGRPCMocksFaultRoundTripsAsAJSONMock(t *testing.T) {
	want := models.Fault{Kind: models.FaultTimeout, AfterHead: true, Messages: 2}
	f := want
	jm, ok, err := EncodeMockJSON(grpcFaultMock("m", &f), zap.NewNop())
	if err != nil || !ok {
		t.Fatalf("EncodeMockJSON: ok=%v err=%v", ok, err)
	}
	out, err := DecodeMocksJSON([]*yaml.NetworkTrafficDocJSON{jm}, zap.NewNop())
	if err != nil || len(out) != 1 || out[0].Kind != models.GRPC_EXPORT || out[0].Spec.Fault == nil || *out[0].Spec.Fault != want {
		t.Fatalf("json mock round-trip: err=%v %+v, want the gRPC mock with %+v", err, out, want)
	}
}
