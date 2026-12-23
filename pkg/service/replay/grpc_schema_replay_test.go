package replay

import (
	"bytes"
	"context"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/pkg"
	"go.uber.org/zap"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/protoschema"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"google.golang.org/grpc"
)

// shapeApp answers every call with a message of an order: as recorded, with a
// field added (a newer build), or with the order's value changed too.
type shapeApp struct {
	*orderApp
	mode atomic.Int32
}

const (
	shapeAsRecorded int32 = iota
	shapeAdded
	shapeAddedAndChanged
)

func newShapeApp(t *testing.T) *shapeApp {
	t.Helper()
	a := &shapeApp{orderApp: &orderApp{}}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a.addr = ln.Addr().String()
	_, port, _ := net.SplitHostPort(a.addr)
	p, _ := strconv.Atoi(port)
	a.port = uint16(p)
	server := grpc.NewServer(grpc.ForceServerCodec(bpRawCodec{}),
		grpc.UnknownServiceHandler(func(_ interface{}, stream grpc.ServerStream) error {
			var in []byte
			for stream.RecvMsg(&in) == nil {
			}
			out := []byte{0x0a, 0x03, 'o', '-', '1'}
			switch a.mode.Load() {
			case shapeAdded:
				out = append(out, 0x10, 0x07) // field 2, varint 7
			case shapeAddedAndChanged:
				out = []byte{0x0a, 0x03, 'o', '-', '2', 0x10, 0x07}
			}
			return stream.SendMsg(&out)
		}))
	go func() { _ = server.Serve(ln) }()
	t.Cleanup(server.Stop)
	return a
}

// The proto the stand-in app's calls were recorded with: an order of an id
// only (v1), or with the quantity field 2 already defined (where an answer
// holding it changed its value from zero).
const shapeProtoV1 = `syntax = "proto3";
package orders;
service Orders { rpc Get(Q) returns (O); }
message Q { string id = 1; }
message O { string id = 1; }
`

func shapeSource(t *testing.T, withQty bool, label string) *fakeSchemas {
	t.Helper()
	proto := shapeProtoV1
	if withQty {
		proto = strings.Replace(proto, "message O { string id = 1; }", "message O { string id = 1; int32 qty = 2; }", 1)
	}
	return &fakeSchemas{recorded: map[string]*protoschema.Schema{"test-set-0": ordersSchema(t, proto)}, recordedLabel: label}
}

// A gRPC answer that only gained a field passes, said, when the build added
// that field: the proto uploaded for the release the case was recorded on
// does not define it. proto3 writes no field at zero, so with no such proto
// (a plain keploy test, a release none was uploaded for, main's proto in its
// place) or one that defines the field (its value left zero), it fails, as
// one that changed a value does. Never in auto-replay or under the proven
// switch, nor under --schema-match.
func TestAGRPCAnswerThatOnlyGainedAFieldPasses(t *testing.T) {
	app := newShapeApp(t)
	tc := app.call(t, "test-1", "/orders.Orders/Get", nil)
	runWith := func(mode int32, src GrpcSchemaSource, tune func(*config.Config)) (models.TestSetStatus, models.TestResult) {
		app.mode.Store(mode)
		cp := *tc
		h := newTmplHarness(t, &tmplConf{}, []*models.TestCase{&cp}, tune)
		if src != nil {
			h.r.SetGrpcSchemaSource(src)
		}
		st := h.run(t)
		return st, h.result(t, "test-1")
	}
	added := shapeSource(t, false, "release:orders:v1")
	if st, r := runWith(shapeAdded, added, nil); st != models.TestSetStatusPassed {
		t.Fatalf("an answer that gained a field its recorded release's proto lacks: %s, %s", st, why(r))
	}
	for name, src := range map[string]GrpcSchemaSource{
		"no proto for the recording":         nil,
		"the recorded proto defines it":      shapeSource(t, true, "release:orders:v1"),
		"main's proto, not the release's":    shapeSource(t, false, "main"),
		"no upload for the recorded release": &fakeSchemas{},
	} {
		if st, _ := runWith(shapeAdded, src, nil); st != models.TestSetStatusFailed {
			t.Fatalf("%s: an added field passed (%s); it may be a value that left zero", name, st)
		}
	}
	if st, _ := runWith(shapeAddedAndChanged, added, nil); st != models.TestSetStatusFailed {
		t.Fatalf("an answer that gained a field and changed a value: %s, want FAILED", st)
	}
	if st, _ := runWith(shapeAdded, added, func(c *config.Config) { c.Test.AutoReplay = true }); st != models.TestSetStatusFailed {
		t.Fatalf("auto-replay passed an added field: %s, want FAILED", st)
	}
	t.Run("proven switch", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		if st, _ := runWith(shapeAdded, added, nil); st == models.TestSetStatusPassed {
			t.Fatal("under the proven switch an added field passed")
		}
	})
	// --schema-match does not auto-pass a gRPC answer, and compares it as
	// recorded (it has no shape comparison for gRPC): a changed value fails.
	if st, _ := runWith(shapeAdded, added, func(c *config.Config) { c.Test.SchemaMatch = true }); st != models.TestSetStatusFailed {
		t.Fatalf("--schema-match passed an added gRPC field: %s, want FAILED", st)
	}
}

// A field path is defined by a proto when every number on it is, through
// nested messages and map entries.
func TestDefinesFieldPath(t *testing.T) {
	s := ordersSchema(t, `syntax = "proto3";
package p;
service S { rpc M(A) returns (A); }
message B { int32 z = 1; }
message A { int32 x = 1; B b = 2; map<string, B> m = 3; repeated B l = 4; bytes blob = 5; }
`)
	_, md, err := s.MessageTypes("/p.S/M")
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{
		"1#0": true, "2#0.1#0": true, "3#0.1#0": true, "3#0.2#0.1#0": true, "4#1.1#0": true,
		"9#0": false, "2#0.9#0": false, "x": false,
		// Past int32: no field, never wrapped onto field 1 (2^32+1).
		"4294967297#0": false,
		// Under a defined field that is no message (x, an int; bytes a
		// reading took for a message): its value, so defined.
		"1#0.1#0": true, "5#0.2#0": true,
	} {
		if got := definesFieldPath(md, path); got != want {
			t.Errorf("definesFieldPath(%q) = %v, want %v", path, got, want)
		}
	}
}

// orderApp is a stand-in gRPC app's address, and the recording of a call to
// it (call): what shapeApp answers from.
type orderApp struct {
	addr string
	port uint16
}

func (a *orderApp) call(t *testing.T, name, method string, md map[string]string) *models.TestCase {
	t.Helper()
	headers := map[string]string{"content-type": "application/grpc"}
	for k, v := range md {
		headers[k] = v
	}
	req := models.GrpcReq{Headers: models.GrpcHeaders{
		PseudoHeaders:   map[string]string{":authority": a.addr, ":path": method, ":method": "POST", ":scheme": "http"},
		OrdinaryHeaders: headers,
	}}
	req.SetMessages([]models.GrpcLengthPrefixedMessage{{}})
	tc := &models.TestCase{Version: models.GetVersion(), Kind: models.GRPC_EXPORT, Name: name, AppPort: a.port, GrpcReq: req}
	resp, err := pkg.SimulateGRPC(context.Background(), tc, "test-set-0", zap.NewNop(), pkg.SimulationConfig{APITimeout: 5})
	if err != nil {
		t.Fatalf("recording %s: %v", name, err)
	}
	tc.GrpcResp = *resp
	return tc
}

// An answer the additive auto-pass passes is said once, as a pass: the
// console never shows it failing first.
func TestAnAutoPassedGRPCAnswerIsSaidOnceAsAPass(t *testing.T) {
	app := newShapeApp(t)
	tc := app.call(t, "test-1", "/orders.Orders/Get", nil)
	app.mode.Store(shapeAdded)
	h := newTmplHarness(t, &tmplConf{}, []*models.TestCase{tc}, nil)
	h.r.SetGrpcSchemaSource(shapeSource(t, false, "release:orders:v1"))
	var out bytes.Buffer
	h.r.SetConsole(&out)
	if st := h.run(t); st != models.TestSetStatusPassed {
		t.Fatalf("status %s", st)
	}
	got := out.String()
	if strings.Contains(got, "Testrun failed") || strings.Count(got, "Testrun passed for testcase") != 1 {
		t.Fatalf("console (%d bytes):\n%q\nwant one pass line and no failure", len(got), got)
	}
}

// A gRPC answer equal to its recording is said once as a pass, as before
// the quiet compare that precedes the auto-pass.
func TestAGRPCAnswerThatPassesIsSaidOnce(t *testing.T) {
	app := newShapeApp(t)
	tc := app.call(t, "test-1", "/orders.Orders/Get", nil)
	h := newTmplHarness(t, &tmplConf{}, []*models.TestCase{tc}, nil)
	var out bytes.Buffer
	h.r.SetConsole(&out)
	if st := h.run(t); st != models.TestSetStatusPassed {
		t.Fatalf("status %s", st)
	}
	if got := out.String(); strings.Count(got, "Testrun passed for testcase") != 1 {
		t.Fatalf("console (%d bytes):\n%q\nwant one pass line", len(got), got)
	}
}

// The additive auto-pass is kept from a test only when it failed on its own
// (a template's place, its own failure), as HTTP's is; a test merely
// printing no pass line (its mock set diverged) is still auto-passed, and
// its outcome is decided after, as for HTTP.
func TestTheAutoPassIsKeptOnlyFromATestThatFailedOnItsOwn(t *testing.T) {
	app := newShapeApp(t)
	tc := app.call(t, "test-1", "/orders.Orders/Get", nil)
	h := newTmplHarness(t, &tmplConf{}, []*models.TestCase{tc}, nil)
	h.r.SetGrpcSchemaSource(shapeSource(t, false, "release:orders:v1"))
	answer := tc.GrpcResp
	msgs := answer.AllMessages()
	msgs[0].DecodedData += "2: 7\n"
	answer.SetMessages(msgs)
	if pass, _ := h.r.compareGRPCWithSchemas(tc, &answer, "test-set-0", false, true, false); !pass {
		t.Fatal("a test printing no pass line (diverged mocks) was not auto-passed")
	}
	if pass, _ := h.r.compareGRPCWithSchemas(tc, &answer, "test-set-0", false, true, true); pass {
		t.Fatal("a test that failed on its own was auto-passed")
	}
}
