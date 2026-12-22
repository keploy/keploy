package replay

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/matcher"
	grpcMatcher "go.keploy.io/server/v3/pkg/matcher/grpc"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/protoschema"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const ordersProto = `syntax = "proto3";
package demo;
service Orders { rpc Read(ReadReq) returns (Order); }
message ReadReq { string id = 1; }
message Ts { int64 seconds = 1; int32 nanos = 2; }
message Order {
  string id = 1;
  string status = 3;
  bool paid = 4;
  repeated bool flags = 5;
  Ts created_at = 8;
}
`

func protoReplayer(t *testing.T) *Replayer {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "orders.proto"), []byte(ordersProto), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.Test.ProtoDir = dir
	return &Replayer{config: cfg, logger: zap.NewNop()}
}

func ordersCase(body string, noise map[string][]string) *models.TestCase {
	return &models.TestCase{
		Name: "orders-read",
		Kind: models.GRPC_EXPORT,
		GrpcReq: models.GrpcReq{Headers: models.GrpcHeaders{
			PseudoHeaders: map[string]string{":path": "/demo.Orders/Read"},
		}},
		GrpcResp: models.GrpcResp{
			Headers: models.GrpcHeaders{
				PseudoHeaders:   map[string]string{":status": "200"},
				OrdinaryHeaders: map[string]string{"content-type": "application/grpc"},
			},
			Body:     models.GrpcLengthPrefixedMessage{MessageLength: uint32(len(body)), DecodedData: body},
			Trailers: models.GrpcHeaders{OrdinaryHeaders: map[string]string{"grpc-status": "0"}},
		},
		Noise: noise,
	}
}

func ordersResp(body string) *models.GrpcResp {
	tc := ordersCase(body, nil)
	return &tc.GrpcResp
}

// compareWithProtos runs the comparison both replay sites run.
func compareWithProtos(r *Replayer, tc *models.TestCase, actual *models.GrpcResp) (bool, *models.Result) {
	return r.compareGRPCWithSchemas(tc, actual, "set-1", false, false, false)
}

func TestFieldNumberPathTranslatesNames(t *testing.T) {
	r := protoReplayer(t)
	view := r.grpcProtoViewFor(ordersCase("", nil), "set-1")
	if view == nil || view.noiseMessage() == nil {
		t.Fatal("the test proto did not resolve /demo.Orders/Read")
	}
	md := view.noiseMessage()
	for key, want := range map[string]string{
		"created_at.seconds":      "8.1",
		"createdAt.seconds":       "8.1",
		"body.status":             "3",
		"body.created_at":         "8",
		"decoded_data.created_at": "8",
	} {
		if got, ok := fieldNumberPath(md, key); !ok || got != want {
			t.Errorf("%q -> %q (%v), want %q", key, got, ok, want)
		}
	}
	for _, key := range []string{"missing", "8.1", "created_at.unknown"} {
		if got, ok := fieldNumberPath(md, key); ok {
			t.Errorf("%q translated to %q, want no translation", key, got)
		}
	}
}

// A change in a field the proto does not define used to pass with protos
// given: protojson dropped it from both sides and the length difference was
// forgiven. Without protos it failed. Protos must never weaken the verdict.
func TestProtosNeverHideAChangeInAFieldTheyDoNotDefine(t *testing.T) {
	r := protoReplayer(t)
	recorded := "1: {\"o-1\"}\n3: {\"Pending\"}\n9: {\"tenant-a\"}"
	actual := "1: {\"o-1\"}\n3: {\"Pending\"}\n9: {\"tenant-b-longer\"}"
	pass, _ := compareWithProtos(r, ordersCase(recorded, nil), ordersResp(actual))
	if pass {
		t.Fatal("field 9 is not in the proto and changed; the test passed")
	}
}

// Noise written by field name keeps working: the protos translate it into
// the field-number path the comparison applies.
func TestNoiseByFieldNameStillAppliesWithProtos(t *testing.T) {
	recorded := "1: {\"o-1\"}\n3: {\"Pending\"}\n8: {\n  1: 1795582799\n  2: 5\n}"
	actual := "1: {\"o-1\"}\n3: {\"Pending\"}\n8: {\n  1: 1795590000\n  2: 5\n}"

	t.Run("test-case noise", func(t *testing.T) {
		r := protoReplayer(t)
		pass, _ := compareWithProtos(r, ordersCase(recorded, map[string][]string{"body": {"created_at.seconds"}}), ordersResp(actual))
		if !pass {
			t.Fatal("created_at.seconds is noise; only it differs; the test failed")
		}
	})
	t.Run("global noise", func(t *testing.T) {
		r := protoReplayer(t)
		r.config.Test.GlobalNoise.Global = map[string]map[string][]string{"body": {"createdAt.seconds": {}}}
		pass, _ := compareWithProtos(r, ordersCase(recorded, nil), ordersResp(actual))
		if !pass {
			t.Fatal("createdAt.seconds is global noise; only it differs; the test failed")
		}
	})
	t.Run("an unlisted field is still compared", func(t *testing.T) {
		r := protoReplayer(t)
		changed := strings.Replace(actual, "Pending", "Shipped", 1)
		pass, _ := compareWithProtos(r, ordersCase(recorded, map[string][]string{"body": {"created_at.seconds"}}), ordersResp(changed))
		if pass {
			t.Fatal("status changed and is not noise; the test passed")
		}
	})
}

// A failed test shows both bodies with field names; the verdict is the
// field-number comparison's.
func TestAFailedGrpcTestShowsBodiesWithFieldNames(t *testing.T) {
	r := protoReplayer(t)
	pass, res := compareWithProtos(r, ordersCase("1: {\"o-1\"}\n3: {\"Pending\"}", nil), ordersResp("1: {\"o-1\"}\n3: {\"Shipped\"}"))
	if pass {
		t.Fatal("status changed; the test passed")
	}
	d := res.GrpcDecode
	if d == nil {
		t.Fatal("no decoded view")
	}
	var exp, act map[string]any
	if json.Unmarshal([]byte(d.ExpectedJSON), &exp) != nil || json.Unmarshal([]byte(d.ActualJSON), &act) != nil ||
		exp["status"] != "Pending" || act["status"] != "Shipped" {
		t.Fatalf("decoded bodies not shown: %+v", d)
	}
	for _, b := range res.BodyResult {
		if b.Type == models.GrpcData && strings.Contains(b.Expected, "status") {
			t.Fatalf("BodyResult must keep the recorded protoscope; got %q", b.Expected)
		}
	}
}

// fakeSchemas is a GrpcSchemaSource (what cloud replay sets).
type fakeSchemas struct {
	recorded      map[string]*protoschema.Schema
	recordedLabel string
	target        *protoschema.Schema
	targetNote    string
	recordedAsked int
}

func (f *fakeSchemas) RecordedSchema(_ context.Context, testSetID string) (*protoschema.Schema, string, string) {
	f.recordedAsked++
	if s := f.recorded[testSetID]; s != nil {
		return s, f.recordedLabel, ""
	}
	return nil, "", "schema not uploaded for release app:v1: run keploy proto upload --release-tag app:v1"
}

func (f *fakeSchemas) TargetSchema(context.Context) (*protoschema.Schema, string, string) {
	if f.target == nil {
		return nil, "", f.targetNote
	}
	return f.target, "release:app:v2", ""
}

func ordersSchema(t *testing.T, proto string) *protoschema.Schema {
	t.Helper()
	c, err := protoschema.Compile(context.Background(), map[string][]byte{"orders.proto": []byte(proto)})
	if err != nil {
		t.Fatal(err)
	}
	s, err := protoschema.Load(c.DescriptorSet)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// With a schema source, each side decodes with its own release's schema:
// field 3 is `status` in the recorded release and `state` in the target.
func TestEachSideDecodesWithItsOwnReleasesSchema(t *testing.T) {
	r := &Replayer{config: &config.Config{}, logger: zap.NewNop()}
	v2 := strings.Replace(ordersProto, "string status = 3;", "string state = 3;", 1)
	src := &fakeSchemas{
		recorded:      map[string]*protoschema.Schema{"set-1": ordersSchema(t, ordersProto)},
		recordedLabel: "release:app:v1",
		target:        ordersSchema(t, v2),
	}
	r.SetGrpcSchemaSource(src)
	pass, res := compareWithProtos(r, ordersCase("1: {\"o-1\"}\n3: {\"Pending\"}", nil), ordersResp("1: {\"o-1\"}\n3: {\"Shipped\"}"))
	if pass {
		t.Fatal("field 3 changed; the test passed")
	}
	if res.GrpcDecode == nil || res.GrpcDecode.Expected != "release:app:v1" || res.GrpcDecode.Actual != "release:app:v2" {
		t.Fatalf("labels: %+v", res.GrpcDecode)
	}
	var exp, act map[string]any
	_ = json.Unmarshal([]byte(res.GrpcDecode.ExpectedJSON), &exp)
	_ = json.Unmarshal([]byte(res.GrpcDecode.ActualJSON), &act)
	if exp["status"] != "Pending" || act["state"] != "Shipped" {
		t.Fatalf("each side must use its own schema: %+v", res.GrpcDecode)
	}
}

// A recorded release with no uploaded schema shows both sides as recorded,
// with the reason; it never decodes with another release's schema.
func TestARecordedReleaseWithNoSchemaIsShownAsRecordedAndSaysSo(t *testing.T) {
	r := protoReplayer(t) // local protos exist, but must not stand in for the recorded release
	r.SetGrpcSchemaSource(&fakeSchemas{})
	rec, act := "3: {\"Pending\"}", "3: {\"Shipped\"}"
	_, res := compareWithProtos(r, ordersCase(rec, nil), ordersResp(act))
	if res.GrpcDecode == nil || !strings.Contains(res.GrpcDecode.Note, "not uploaded for release app:v1") || res.GrpcDecode.Expected != "" {
		t.Fatalf("decode info: %+v", res.GrpcDecode)
	}
	if res.GrpcDecode.ExpectedJSON != "" || res.GrpcDecode.ActualJSON != "" {
		t.Fatalf("bodies were decoded without the recorded release's schema: %+v", res.GrpcDecode)
	}
}

// The recorded release has its upload and the release under test has none:
// both sides stay as recorded, and the report says why in the source's words
// (the release to upload, and how), not a generic "upload it" -- the end of
// the run names the same release.
func TestTheReleaseUnderTestWithNoUploadIsNamed(t *testing.T) {
	r := &Replayer{config: &config.Config{}, logger: zap.NewNop()}
	const why = "schema not uploaded for release app:v2: run keploy proto upload --release-tag app:v2"
	r.SetGrpcSchemaSource(&fakeSchemas{
		recorded:      map[string]*protoschema.Schema{"set-1": ordersSchema(t, ordersProto)},
		recordedLabel: "release:app:v1",
		targetNote:    why,
	})
	_, res := compareWithProtos(r, ordersCase("3: {\"Pending\"}", nil), ordersResp("3: {\"Shipped\"}"))
	d := res.GrpcDecode
	if d == nil || d.ExpectedJSON != "" || d.ActualJSON != "" {
		t.Fatalf("both sides must stay as recorded: %+v", d)
	}
	if d.Note != "no schema for the new response: "+why {
		t.Fatalf("note = %q", d.Note)
	}
}

// Neither release has an upload: the note gives both reasons, as uploading
// either alone still decodes nothing.
func TestBothReleasesWithNoUploadAreNamed(t *testing.T) {
	r := &Replayer{config: &config.Config{}, logger: zap.NewNop()}
	const why = "schema not uploaded for release app:v2: run keploy proto upload --release-tag app:v2"
	r.SetGrpcSchemaSource(&fakeSchemas{targetNote: why})
	_, res := compareWithProtos(r, ordersCase("3: {\"Pending\"}", nil), ordersResp("3: {\"Shipped\"}"))
	want := "schema not uploaded for release app:v1: run keploy proto upload --release-tag app:v1; no schema for the new response: " + why
	if d := res.GrpcDecode; d == nil || d.Note != want {
		t.Fatalf("note = %+v, want %q", d, want)
	}
}

// The release under test is the recorded release, with no upload: its
// reason is given once, not once per side.
func TestTheSameReleaseWithNoUploadIsNamedOnce(t *testing.T) {
	r := &Replayer{config: &config.Config{}, logger: zap.NewNop()}
	const why = "schema not uploaded for release app:v1: run keploy proto upload --release-tag app:v1"
	r.SetGrpcSchemaSource(&fakeSchemas{targetNote: why})
	_, res := compareWithProtos(r, ordersCase("3: {\"Pending\"}", nil), ordersResp("3: {\"Shipped\"}"))
	if d := res.GrpcDecode; d == nil || d.Note != why {
		t.Fatalf("note = %+v, want %q", d, why)
	}
}

// The release under test answered with no schema and a reason (nothing was
// uploaded yet): it is asked again for the next test, and its schema used
// once the source has one.
func TestATargetWithNoSchemaIsAskedAgain(t *testing.T) {
	r := &Replayer{config: &config.Config{}, logger: zap.NewNop()}
	src := &fakeSchemas{
		recorded:      map[string]*protoschema.Schema{"set-1": ordersSchema(t, ordersProto)},
		recordedLabel: "release:app:v1",
		targetNote:    "schema not uploaded for release app:v2",
	}
	r.SetGrpcSchemaSource(src)
	_, first := compareWithProtos(r, ordersCase("3: {\"Pending\"}", nil), ordersResp("3: {\"Shipped\"}"))
	if first.GrpcDecode == nil || first.GrpcDecode.ActualJSON != "" {
		t.Fatalf("first test: %+v", first.GrpcDecode)
	}
	src.target = ordersSchema(t, ordersProto)
	_, second := compareWithProtos(r, ordersCase("3: {\"Pending\"}", nil), ordersResp("3: {\"Shipped\"}"))
	if d := second.GrpcDecode; d == nil || d.Actual != "release:app:v2" || !strings.Contains(d.ActualJSON, "Shipped") {
		t.Fatalf("second test: %+v", d)
	}
}

// A test set's schema is asked for once per run, not once per test case.
func TestTheRecordedSchemaIsResolvedOncePerTestSet(t *testing.T) {
	r := &Replayer{config: &config.Config{}, logger: zap.NewNop()}
	src := &fakeSchemas{recorded: map[string]*protoschema.Schema{"set-1": ordersSchema(t, ordersProto)}, recordedLabel: "release:app:v1"}
	r.SetGrpcSchemaSource(src)
	for i := 0; i < 5; i++ {
		compareWithProtos(r, ordersCase("3: {\"Pending\"}", nil), ordersResp("3: {\"Shipped\"}"))
	}
	if src.recordedAsked != 1 {
		t.Fatalf("RecordedSchema asked %d times, want 1", src.recordedAsked)
	}
}

// A set whose schema was not given on the first ask (a passing read failure)
// is asked again for its next test, and decoded once the source answers.
func TestARecordedSchemaNotGivenIsAskedAgain(t *testing.T) {
	r := &Replayer{config: &config.Config{}, logger: zap.NewNop()}
	src := &flakySchemas{schema: ordersSchema(t, ordersProto)}
	r.SetGrpcSchemaSource(src)
	_, first := compareWithProtos(r, ordersCase("3: {\"Pending\"}", nil), ordersResp("3: {\"Shipped\"}"))
	_, second := compareWithProtos(r, ordersCase("3: {\"Pending\"}", nil), ordersResp("3: {\"Shipped\"}"))
	if first.GrpcDecode == nil || first.GrpcDecode.ExpectedJSON != "" {
		t.Fatalf("first test: %+v", first.GrpcDecode)
	}
	if second.GrpcDecode == nil || second.GrpcDecode.ExpectedJSON == "" || src.recordedAsked != 2 || src.targetAsked != 2 {
		t.Fatalf("second test: %+v (recorded asked %d, target %d)", second.GrpcDecode, src.recordedAsked, src.targetAsked)
	}
}

// flakySchemas answers nothing on the first ask, then its schema.
type flakySchemas struct {
	schema                     *protoschema.Schema
	recordedAsked, targetAsked int
}

func (f *flakySchemas) RecordedSchema(context.Context, string) (*protoschema.Schema, string, string) {
	f.recordedAsked++
	if f.recordedAsked == 1 {
		return nil, "", "could not be read (timeout)"
	}
	return f.schema, "release:app:v1", ""
}

func (f *flakySchemas) TargetSchema(context.Context) (*protoschema.Schema, string, string) {
	f.targetAsked++
	if f.targetAsked == 1 {
		return nil, "", ""
	}
	return f.schema, "release:app:v2", ""
}

// A stream shows the message that differs, not the first one.
func TestAStreamShowsTheMessageThatDiffers(t *testing.T) {
	r := protoReplayer(t)
	rec := ordersCase("1: {\"same\"}", nil)
	rec.GrpcResp.AdditionalMessages = []models.GrpcLengthPrefixedMessage{{DecodedData: "1: {\"rec\"}"}}
	act := ordersResp("1: {\"same\"}")
	act.AdditionalMessages = []models.GrpcLengthPrefixedMessage{{DecodedData: "1: {\"live\"}"}}
	pass, res := compareWithProtos(r, rec, act)
	if pass {
		t.Fatal("message 1 differs; the test passed")
	}
	d := res.GrpcDecode
	if d == nil || d.MessageIndex != 1 || !strings.Contains(d.ExpectedJSON, "rec") || !strings.Contains(d.ActualJSON, "live") || d.Note == encodingOnlyNote {
		t.Fatalf("decoded view: %+v", d)
	}
}

// A passed gRPC test's bodies are shown with field names too, as a failed
// one's: the first message, with no note.
func TestAPassedGrpcTestShowsBodiesWithFieldNames(t *testing.T) {
	r := protoReplayer(t)
	body := "1: {\"o-1\"}\n3: {\"Shipped\"}"
	pass, res := compareWithProtos(r, ordersCase(body, nil), ordersResp(body))
	if !pass {
		t.Fatal("the same body failed")
	}
	d := res.GrpcDecode
	if d == nil {
		t.Fatal("a passed test has no decoded view")
	}
	var exp, act map[string]any
	if json.Unmarshal([]byte(d.ExpectedJSON), &exp) != nil || json.Unmarshal([]byte(d.ActualJSON), &act) != nil ||
		exp["status"] != "Shipped" || act["status"] != "Shipped" {
		t.Fatalf("decoded bodies not shown: %+v", d)
	}
	if d.MessageIndex != 0 || d.Note != "" || d.Expected != "local" || d.Actual != "local" {
		t.Fatalf("decoded view: %+v", d)
	}
}

// A passed stream shows its first message.
func TestAPassedStreamShowsItsFirstMessage(t *testing.T) {
	r := protoReplayer(t)
	rec := ordersCase("1: {\"first\"}", nil)
	rec.GrpcResp.AdditionalMessages = []models.GrpcLengthPrefixedMessage{{DecodedData: "1: {\"second\"}"}}
	act := ordersResp("1: {\"first\"}")
	act.AdditionalMessages = []models.GrpcLengthPrefixedMessage{{DecodedData: "1: {\"second\"}"}}
	pass, res := compareWithProtos(r, rec, act)
	if !pass {
		t.Fatal("the same stream failed")
	}
	d := res.GrpcDecode
	if d == nil || d.MessageIndex != 0 || !strings.Contains(d.ExpectedJSON, "first") || !strings.Contains(d.ActualJSON, "first") || d.Note != "" {
		t.Fatalf("decoded view: %+v", d)
	}
}

// A test that failed on its status alone shows its bodies with field names,
// never saying they differ only in encoding: they do not differ.
func TestAGrpcTestFailedOnItsStatusAloneShowsBodiesWithFieldNames(t *testing.T) {
	r := protoReplayer(t)
	body := "1: {\"o-1\"}\n3: {\"Shipped\"}"
	act := ordersResp(body)
	act.Trailers.OrdinaryHeaders = map[string]string{"grpc-status": "5", "grpc-message": "not found"}
	pass, res := compareWithProtos(r, ordersCase(body, nil), act)
	if pass {
		t.Fatal("the status changed; the test passed")
	}
	d := res.GrpcDecode
	if d == nil || d.MessageIndex != 0 || !strings.Contains(d.ActualJSON, "Shipped") || d.Note == encodingOnlyNote {
		t.Fatalf("decoded view: %+v", d)
	}
	// Compared: a learner of noise may learn from them.
	for _, b := range res.BodyResult {
		if b.NotCompared {
			t.Fatalf("a row the comparison wrote is marked not compared: %+v", b)
		}
	}
}

// A passed test whose recorded release has no upload says so, as a failed one.
func TestAPassedTestOfAReleaseWithNoSchemaSaysSo(t *testing.T) {
	r := protoReplayer(t)
	r.config.Test.ProtoDir = ""
	r.SetGrpcSchemaSource(&fakeSchemas{recorded: map[string]*protoschema.Schema{}})
	body := "1: {\"o-1\"}"
	pass, res := compareWithProtos(r, ordersCase(body, nil), ordersResp(body))
	if !pass {
		t.Fatal("the same body failed")
	}
	if d := res.GrpcDecode; d == nil || !strings.Contains(d.Note, "not uploaded for release app:v1") || d.ExpectedJSON != "" || d.ActualJSON != "" {
		t.Fatalf("decoded view: %+v", d)
	}
}

// A passed test whose assertions replaced the comparison, with no message
// on either answer side, has no response body to show: their row is a
// verdict, not a message. Its call still has one, shown decoded.
func TestAPassedAssertionTestWithNoMessageShowsNoBodies(t *testing.T) {
	r := protoReplayer(t)
	tc := ordersCase("", nil)
	tc.GrpcResp.Body = models.GrpcLengthPrefixedMessage{}
	tc.GrpcResp.NoMessages = true
	tc.Assertions = map[models.AssertionType]interface{}{models.StatusCode: 0}
	act := ordersResp("")
	act.Body = models.GrpcLengthPrefixedMessage{}
	act.NoMessages = true
	pass, res := compareWithProtos(r, tc, act)
	if !pass {
		t.Fatalf("the status assertion holds; the test failed: %+v", res)
	}
	if d := res.GrpcDecode; d == nil || d.ExpectedJSON != "" || d.ActualJSON != "" || d.Expected != "" || d.Actual != "" || d.FieldNumbers != nil || d.RequestJSON == "" {
		t.Fatalf("decoded view of no answer body: %+v", res.GrpcDecode)
	}
}

// Assertions replace the comparison: their failing verdict never reads as a
// difference in the messages, which are the same.
func TestAFailedAssertionTestNeverSaysItsSameBodiesDifferInEncoding(t *testing.T) {
	r := protoReplayer(t)
	body := "1: {\"o-1\"}\n3: {\"Shipped\"}"
	tc := ordersCase(body, nil)
	tc.Assertions = map[models.AssertionType]interface{}{models.HeaderExists: []string{"x-missing"}}
	pass, res := compareWithProtos(r, tc, ordersResp(body))
	if pass {
		t.Fatal("the header is missing; the test passed")
	}
	d := res.GrpcDecode
	if d == nil || d.MessageIndex != 0 || !strings.Contains(d.ActualJSON, "Shipped") || d.Note == encodingOnlyNote {
		t.Fatalf("decoded view: %+v", d)
	}
	// Not compared: no learner of noise learns from them.
	if len(res.BodyResult) != 1 || !res.BodyResult[0].NotCompared {
		t.Fatalf("the assertions' verdict row is not marked not compared: %+v", res.BodyResult)
	}
}

// A stream that lost a message shows its first and says the counts differ.
func TestAStreamOfADifferentLengthSaysSo(t *testing.T) {
	r := protoReplayer(t)
	rec := ordersCase("1: {\"first\"}", nil)
	rec.GrpcResp.AdditionalMessages = []models.GrpcLengthPrefixedMessage{{DecodedData: "1: {\"second\"}"}}
	pass, res := compareWithProtos(r, rec, ordersResp("1: {\"first\"}"))
	if pass {
		t.Fatal("a message is missing; the test passed")
	}
	d := res.GrpcDecode
	if d == nil || !strings.Contains(d.ExpectedJSON, "first") || !strings.Contains(d.Note, "different number of messages (2 recorded, 1 now)") {
		t.Fatalf("decoded view: %+v", d)
	}
}

// A body noised whole passes; a difference only in its encoding is never
// said of a test that passed.
func TestABodyNoisedWholeNeverSaysItDiffersInEncoding(t *testing.T) {
	r := protoReplayer(t)
	// The new body writes status's default value: the same fields, encoded
	// otherwise. Noise excuses the difference; the test passes.
	rec := ordersCase("1: {\"o-1\"}", map[string][]string{"body.decoded_data": {}, "body.message_length": {}})
	pass, res := compareWithProtos(r, rec, ordersResp("1: {\"o-1\"}\n3: {\"\"}"))
	if !pass {
		t.Fatalf("the body is noise; the test failed: %+v", res.BodyResult)
	}
	d := res.GrpcDecode
	if d == nil || !strings.Contains(d.ActualJSON, "o-1") || d.Note == encodingOnlyNote {
		t.Fatalf("decoded view: %+v", d)
	}
}

// A test that failed on its status, its body noised whole, never says the
// body differs in encoding: noise excused it.
func TestAFailedTestWithItsBodyNoisedNeverSaysItDiffersInEncoding(t *testing.T) {
	r := protoReplayer(t)
	rec := ordersCase("1: {\"o-1\"}", map[string][]string{"body.decoded_data": {}, "body.message_length": {}})
	act := ordersResp("1: {\"o-1\"}\n3: {\"\"}")
	act.Trailers.OrdinaryHeaders = map[string]string{"grpc-status": "5"}
	pass, res := compareWithProtos(r, rec, act)
	if pass {
		t.Fatal("the status changed; the test passed")
	}
	if d := res.GrpcDecode; d == nil || d.Note == encodingOnlyNote {
		t.Fatalf("decoded view: %+v", d)
	}
}

// A body that differs only in its encoding, read with the protos, fails
// graded: never with no risk, which replay would keep no reason for.
func TestABodyDifferingOnlyInEncodingIsGraded(t *testing.T) {
	r := protoReplayer(t)
	pass, res := compareWithProtos(r, ordersCase("1: {\"o-1\"}", nil), ordersResp("1: {\"o-1\"}\n3: {\"\"}"))
	if pass {
		t.Fatal("the bytes differ; the test passed")
	}
	if res.FailureInfo.Risk == models.None || res.FailureInfo.Assessment == nil || !slices.Contains(res.FailureInfo.Assessment.Reasons, "the decoded fields are equal: the bodies differ only in how they are encoded") {
		t.Fatalf("not graded: %+v", res.FailureInfo)
	}
}

// Test-case noise wins over global noise naming the same field, every run.
func TestTestCaseNoiseWinsOverGlobalForTheSameField(t *testing.T) {
	for i := 0; i < 20; i++ {
		r := protoReplayer(t)
		r.config.Test.GlobalNoise.Global = map[string]map[string][]string{"body": {"createdAt.seconds": {"^9"}}}
		tc := ordersCase("8: {\n  1: 1795582799\n}", map[string][]string{"body.created_at.seconds": {"^1"}})
		view := r.grpcProtoViewFor(tc, "set-1")
		got := r.withNameNoiseAsFieldNumbers(tc, view, "set-1").Noise["body.8.1"]
		if len(got) != 1 || got[0] != "^1" {
			t.Fatalf("run %d: body.8.1 = %v, want the test case's [^1]", i, got)
		}
	}
}

// A pattern written by name for an enum or message field is not translated:
// the recorded text is not the value the pattern was written against.
func TestPatternedNoiseOnANonScalarIsNotTranslated(t *testing.T) {
	r := protoReplayer(t)
	tc := ordersCase("", map[string][]string{"body.created_at": {"^2026-"}})
	view := r.grpcProtoViewFor(tc, "set-1")
	if _, ok := r.withNameNoiseAsFieldNumbers(tc, view, "set-1").Noise["body.8"]; ok {
		t.Fatal("a patterned key on message field created_at was translated")
	}
	tc = ordersCase("", map[string][]string{"body.created_at": nil})
	if _, ok := r.withNameNoiseAsFieldNumbers(tc, view, "set-1").Noise["body.8"]; !ok {
		t.Fatal("an unpatterned key on a message field must still translate")
	}
}

// The map fields a schema names are found at any depth.
func TestMapFieldPathsFromTheSchema(t *testing.T) {
	s := ordersSchema(t, `syntax = "proto3"; package demo;
service Orders { rpc Read(R) returns (O); }
message R {}
message Inner { map<string,int32> tags = 2; }
message O { map<string,string> labels = 5; Inner inner = 6; repeated Inner many = 7; }`)
	_, resp, _ := s.MessageTypes("/demo.Orders/Read")
	if got := strings.Join(mapFieldPaths(resp), ","); got != "5,6.2,7.2" {
		t.Fatalf("map paths = %s", got)
	}
}

// A map inside a map's value is found too.
func TestMapFieldPathsInsideMapValues(t *testing.T) {
	s := ordersSchema(t, `syntax = "proto3"; package demo;
service Orders { rpc Read(R) returns (O); }
message R {}
message Inner { map<string,int32> tags = 1; }
message O { map<string,Inner> by = 5; }`)
	_, resp, _ := s.MessageTypes("/demo.Orders/Read")
	if got := strings.Join(mapFieldPaths(resp), ","); got != "5,5.2.1" {
		t.Fatalf("map paths = %s", got)
	}
}

// Noise is the run's own configuration, written against the run's own
// protos. With an upload source but no upload for the recorded release, those
// protos still translate it, as before uploads existed: a run that never
// uploads keeps its verdicts. The bodies are still shown as recorded
// (TestARecordedReleaseWithNoSchemaIsShownAsRecordedAndSaysSo).
func TestNameNoiseFallsBackToTheRunsProtosWithoutAnUpload(t *testing.T) {
	recorded := "1: {\"o-1\"}\n3: {\"Pending\"}\n8: {\n  1: 1795582799\n  2: 5\n}"
	actual := strings.Replace(recorded, "1795582799", "1795590000", 1)
	r := protoReplayer(t)
	r.SetGrpcSchemaSource(&fakeSchemas{})
	pass, _ := compareWithProtos(r, ordersCase(recorded, map[string][]string{"body": {"created_at.seconds"}}), ordersResp(actual))
	if !pass {
		t.Fatal("created_at.seconds is noise in the run's protos and only it differs; the test failed")
	}
	changed := strings.Replace(actual, "Pending", "Shipped", 1)
	pass, res := compareWithProtos(r, ordersCase(recorded, map[string][]string{"body": {"created_at.seconds"}}), ordersResp(changed))
	if pass {
		t.Fatal("status changed and is not noise; the test passed")
	}
	if res.GrpcDecode == nil || res.GrpcDecode.ExpectedJSON != "" || !strings.Contains(res.GrpcDecode.Note, "not uploaded") {
		t.Fatalf("the run's protos must not stand in for the recorded release in the display: %+v", res.GrpcDecode)
	}
}

// Without the run's protos or an upload for the recorded release, a name is
// never translated: the release under test is another release, and its schema
// never reads the recorded side.
func TestNameNoiseIsNeverReadWithTheTargetRelease(t *testing.T) {
	r := &Replayer{config: &config.Config{}, logger: zap.NewNop()}
	r.SetGrpcSchemaSource(&fakeSchemas{target: ordersSchema(t, ordersProto)})
	tc := ordersCase("", map[string][]string{"body": {"status"}})
	view := r.grpcProtoViewFor(tc, "set-1")
	if _, ok := r.withNameNoiseAsFieldNumbers(tc, view, "set-1").Noise["body.3"]; ok {
		t.Fatal("status was translated with the target release's schema")
	}
}

// Grading reads both sides with the recorded schema: a rename plus a value
// change grades as the value change it is.
func TestGradingUsesOneSchema(t *testing.T) {
	r := &Replayer{config: &config.Config{}, logger: zap.NewNop()}
	v2 := strings.Replace(ordersProto, "string status = 3;", "string state = 3;", 1)
	r.SetGrpcSchemaSource(&fakeSchemas{
		recorded:      map[string]*protoschema.Schema{"set-1": ordersSchema(t, ordersProto)},
		recordedLabel: "release:app:v1",
		target:        ordersSchema(t, v2),
	})
	_, res := compareWithProtos(r, ordersCase("1: {\"o-1\"}\n3: {\"Pending\"}", nil), ordersResp("1: {\"o-2\"}\n3: {\"Pending\"}"))
	if res.FailureInfo.Risk != models.Medium {
		t.Fatalf("a value change under a renamed field graded %v (%+v)", res.FailureInfo.Risk, res.FailureInfo.Assessment)
	}
}

// Patterns are translated only for strings and plain integers.
func TestPatternReadableKinds(t *testing.T) {
	s := ordersSchema(t, `syntax = "proto3"; package demo;
service Orders { rpc Read(R) returns (O); }
message R {}
message O { string s = 1; int64 i = 2; bool b = 3; sint32 z = 4; double d = 5; fixed32 f = 6; uint64 u = 7; }`)
	_, resp, _ := s.MessageTypes("/demo.Orders/Read")
	want := map[string]bool{"s": true, "i": true, "u": true, "b": false, "z": false, "d": false, "f": false}
	for name, ok := range want {
		if got := patternReadable(resp.Fields().ByName(protoreflect.Name(name))); got != ok {
			t.Errorf("%s: readable = %v, want %v", name, got, ok)
		}
	}
}

// A recursive message's maps a few levels down are listed (a tree's attrs),
// and several recursive fields cannot make the list explode.
func TestMapFieldPathsFollowRecursiveTypes(t *testing.T) {
	s := ordersSchema(t, `syntax = "proto3"; package demo;
service Orders { rpc Read(R) returns (Node); }
message R {}
message Node { map<string,string> attrs = 1; repeated Node children = 2; repeated Node more = 3; }`)
	_, resp, _ := s.MessageTypes("/demo.Orders/Read")
	paths := mapFieldPaths(resp)
	got := strings.Join(paths, ",")
	if !strings.Contains(","+got+",", ",1,") || !strings.Contains(","+got+",", ",2.1,") || !strings.Contains(","+got+",", ",2.2.1,") {
		t.Fatalf("a child's attrs are not listed: %v", paths[:min(len(paths), 10)])
	}
}

// A schema whose recursive types reach many fields at every level is not
// walked exhaustively: the walk stops after maxWalkFields fields and says it
// is incomplete.
func TestTheSchemaWalkIsBounded(t *testing.T) {
	s := ordersSchema(t, `syntax = "proto3"; package demo;
service Orders { rpc Read(R) returns (Expr); }
message R {}
message Expr { Expr a = 1; Expr b = 2; Expr c = 3; Expr d = 4; Expr e = 5; Expr f = 6; Expr g = 7; Expr h = 8; Expr i = 9; Expr j = 10; Expr k = 11; string name = 12; }`)
	_, resp, _ := s.MessageTypes("/demo.Orders/Read")
	start := time.Now()
	w := walkSchema(resp)
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("the walk took %v", took)
	}
	if w.complete || w.visited != maxWalkFields {
		t.Fatalf("the budget must cut the walk: complete %v, %d fields visited", w.complete, w.visited)
	}
	flat := ordersSchema(t, ordersProto)
	_, flatResp, _ := flat.MessageTypes("/demo.Orders/Read")
	if !walkSchema(flatResp).complete {
		t.Fatal("a small schema's walk says it is incomplete")
	}
}

// Each replay says an invalid noise pattern once, not once per process.
func TestAnInvalidNoisePatternIsSaidOncePerRun(t *testing.T) {
	for run := 0; run < 2; run++ {
		core, logs := observer.New(zap.WarnLevel)
		r := &Replayer{config: &config.Config{}, logger: zap.New(core)}
		r.config.Test.GlobalNoise.Global = map[string]map[string][]string{"body": {"body.1": {"[unclosed"}}}
		for i := 0; i < 3; i++ {
			r.compareGRPCWithSchemas(ordersCase("1: {\"a\"}", nil), ordersResp("1: {\"b\"}"), "set-1", false, false, false)
		}
		if n := logs.FilterMessageSnippet("does not compile").Len(); n != 1 {
			t.Fatalf("run %d said it %d times, want once", run, n)
		}
	}
}

// A noise learner reading the decoded diff may name these fields whole but
// never reach into them: the replay translates the field and refuses a step
// past it (a map's key, a Struct's key, an Any's packed field). A failed
// test's GrpcDecode carries them.
func TestOpaqueFieldsAreWhereNoiseTranslationStops(t *testing.T) {
	s := ordersSchema(t, `syntax = "proto3"; package demo;
import "google/protobuf/struct.proto";
import "google/protobuf/any.proto";
import "google/protobuf/timestamp.proto";
service Orders { rpc Read(R) returns (O); }
message R {}
message Inner { map<string,int32> tags = 2; google.protobuf.Any extra = 3; string name = 4; }
message O { map<string,Inner> labels = 5; Inner inner = 6; repeated Inner many = 7; google.protobuf.Struct meta = 8; google.protobuf.Timestamp at = 9; }`)
	_, resp, _ := s.MessageTypes("/demo.Orders/Read")
	got := opaqueFieldNames(resp)
	if strings.Join(got, ",") != "inner.extra,inner.tags,labels,many.extra,many.tags,meta" {
		t.Fatalf("opaque fields = %v", got)
	}
	for _, p := range got {
		if _, ok := fieldNumberPath(resp, p); !ok {
			t.Errorf("%s must translate whole", p)
		}
		if path, ok := fieldNumberPath(resp, p+".k"); ok {
			t.Errorf("%s.k translated to %s; the learner was told it does not", p, path)
		}
	}
	// A step past one names an entry or a key, even when it is spelled like
	// one of the type's own fields or a list index: never widened to the whole
	// field.
	for _, key := range []string{"meta.fields", "inner.extra.value", "inner.extra.type_url", "labels.0", "labels.k.name", "meta.123"} {
		if path, ok := fieldNumberPath(resp, key); ok {
			t.Errorf("%s translated to %s", key, path)
		}
	}
	if path, ok := fieldNumberPath(resp, "many.0.name"); !ok || path != "7.4" {
		t.Errorf("a list index still reads every element: many.0.name = %q %v", path, ok)
	}

	r := &Replayer{config: &config.Config{}, logger: zap.NewNop()}
	r.SetGrpcSchemaSource(&fakeSchemas{recorded: map[string]*protoschema.Schema{"set-1": s}, recordedLabel: "release:app:v1", target: s})
	_, res := compareWithProtos(r, ordersCase("6: {\n  4: {\"a\"}\n}", nil), ordersResp("6: {\n  4: {\"b\"}\n}"))
	if res.GrpcDecode == nil || strings.Join(res.GrpcDecode.OpaqueFields, ",") != strings.Join(got, ",") || !res.GrpcDecode.OpaqueFieldsComplete {
		t.Fatalf("a failed test's decode must name its opaque fields: %+v", res.GrpcDecode)
	}
	// And by field number, for a learner of noise by field number.
	if strings.Join(res.GrpcDecode.OpaqueFieldNumbers, ",") != "5,6.2,6.3,7.2,7.3,8" {
		t.Fatalf("opaque field numbers = %v", res.GrpcDecode.OpaqueFieldNumbers)
	}
}

// gRPC body noise is learned by field number with a schema too: the path
// the learner reads off the comparison passes the next replay with the
// schema, and one with none (a release whose protos were never uploaded, a
// run without --proto-dir).
func TestNoiseLearnedByFieldNumberHoldsWithAndWithoutASchema(t *testing.T) {
	const rec, live = "1: {\"o-1\"}\n8: {\n  1: 100\n}", "1: {\"o-1\"}\n8: {\n  1: 200\n}"
	r := protoReplayer(t)
	pass, res := compareWithProtos(r, ordersCase(rec, nil), ordersResp(live))
	if pass || res.GrpcDecode == nil || res.GrpcDecode.ExpectedJSON == "" {
		t.Fatalf("precondition: a failed test decoded with the schema: pass %v decode %+v", pass, res.GrpcDecode)
	}
	paths, skipped, why, _ := grpcMatcher.NoiseFieldPaths(*res, false)
	if strings.Join(paths, ",") != "8.1" || len(skipped) != 0 || why != "" {
		t.Fatalf("learned %v skipped %v why %q; want 8.1 (created_at.seconds)", paths, skipped, why)
	}
	// The recorded schema's shapes travel with the result, so a proto3
	// default left out (nanos 0, then 5) is learned as the changed value it
	// is; with no schema it would be a field added, never learned.
	if sh := res.GrpcDecode.FieldShapes; sh["1"] != (models.GrpcFieldShape{Kind: models.GrpcFieldString, ImplicitPresence: true}) ||
		sh["8"] != (models.GrpcFieldShape{Kind: models.GrpcFieldMessage}) || sh["8.2"] != (models.GrpcFieldShape{Kind: models.GrpcFieldScalar, ImplicitPresence: true, Varint32: true}) {
		t.Fatalf("field shapes %+v", sh)
	}
	_, def := compareWithProtos(r, ordersCase(rec, nil), ordersResp("1: {\"o-1\"}\n8: {\n  1: 100\n  2: 5\n}"))
	if p, skipped, _, _ := grpcMatcher.NoiseFieldPaths(*def, false); strings.Join(p, ",") != "8.2" || len(skipped) != 0 {
		t.Fatalf("a default left out, then set: learned %v skipped %v; want 8.2", p, skipped)
	}
	noise := map[string][]string{"body." + paths[0]: {}}
	for _, rr := range []*Replayer{r, {config: &config.Config{}, logger: zap.NewNop()}} {
		if pass, res := compareWithProtos(rr, ordersCase(rec, noise), ordersResp(live)); !pass {
			t.Fatalf("schema %v: the learned noise did not pass: %+v", rr == r, res.BodyResult)
		}
	}
}

// Struct, Value and ListValue fields are not walked (a Struct recurses through
// Value without end): many of them spend no budget, a map declared after them
// is still listed, and the walk is complete.
func TestWellKnownTypesDoNotSpendTheWalk(t *testing.T) {
	s := ordersSchema(t, `syntax = "proto3"; package demo;
import "google/protobuf/struct.proto";
service Orders { rpc Read(R) returns (Page); }
message R {}
message Item { google.protobuf.Struct a = 1; google.protobuf.Struct b = 2; google.protobuf.Value v = 3; google.protobuf.ListValue l = 4; }
message Page { Item items = 1; Item featured = 2; Item prev = 3; Item next = 4; Item related = 5; Item more = 6; map<string,string> tags = 9; }`)
	_, resp, _ := s.MessageTypes("/demo.Orders/Read")
	w := walkSchema(resp)
	if !w.complete || w.visited >= maxWalkFields {
		t.Fatalf("complete %v after %d fields", w.complete, w.visited)
	}
	got := "," + strings.Join(w.maps, ",") + ","
	// A Struct's entries, a nested object in an entry, an object in a list in
	// an entry, a Value's object and its list's objects, a ListValue's.
	for _, want := range []string{",9,", ",1.1.1,", ",1.1.1.2.5.1,", ",1.1.1.2.6.1.5.1,", ",1.3.5.1,", ",1.3.6.1.5.1,", ",1.4.1.5.1,"} {
		if !strings.Contains(got, want) {
			t.Fatalf("maps %v lack %s", w.maps, strings.Trim(want, ","))
		}
	}
}

// The well-known types' generated map paths count against the walk budget: a
// recursive type full of Struct fields cannot list millions of them.
func TestWellKnownPathsSpendTheBudget(t *testing.T) {
	s := ordersSchema(t, `syntax = "proto3"; package demo;
import "google/protobuf/struct.proto";
service Orders { rpc Read(R) returns (Expr); }
message R {}
message Expr { Expr a = 1; Expr b = 2; Expr c = 3; Expr d = 4; Expr e = 5;
  google.protobuf.Struct s1 = 11; google.protobuf.Struct s2 = 12; google.protobuf.Struct s3 = 13; google.protobuf.Struct s4 = 14; google.protobuf.Struct s5 = 15; }`)
	_, resp, _ := s.MessageTypes("/demo.Orders/Read")
	w := walkSchema(resp)
	if len(w.maps) > maxWalkFields || w.visited > maxWalkFields {
		t.Fatalf("%d map paths after %d counted, budget %d", len(w.maps), w.visited, maxWalkFields)
	}
	if w.complete {
		t.Fatal("a walk the budget cut says it is complete")
	}
	if len(w.mapSet) != len(w.maps) {
		t.Fatalf("the set holds %d of %d paths", len(w.mapSet), len(w.maps))
	}
}

// The messages inside map values are walked after every field a name path can
// reach: a recursive map value spending the whole budget hides no later map or
// opaque field, and leaves the walk complete.
func TestMapValuesAreWalkedLast(t *testing.T) {
	s := ordersSchema(t, `syntax = "proto3"; package demo;
import "google/protobuf/struct.proto";
service Orders { rpc Read(R) returns (O); }
message R {}
message Expr { Expr a = 1; Expr b = 2; Expr c = 3; Expr d = 4; Expr e = 5; Expr f = 6; Expr g = 7; Expr h = 8; Expr i = 9; Expr j = 10; Expr k = 11; }
message O { map<string,Expr> exprs = 1; map<string,string> tags = 2; google.protobuf.Struct meta = 3; }`)
	_, resp, _ := s.MessageTypes("/demo.Orders/Read")
	w := walkSchema(resp)
	if !w.complete || w.visited != maxWalkFields {
		t.Fatalf("complete %v after %d fields: a cut inside a map value leaves every name-reachable field walked", w.complete, w.visited)
	}
	if !slices.Contains(w.maps, "2") || !slices.Contains(w.opaque, "tags") || !slices.Contains(w.opaque, "meta") {
		t.Fatalf("a field after the map was not walked: maps %v, opaque %v", w.maps, w.opaque)
	}
}

// A number names a list element only right after a list: anywhere else it is
// refused, never skipped onto another field or widened to the whole one.
func TestANumberInANamePathIsAListIndexOnly(t *testing.T) {
	s := ordersSchema(t, `syntax = "proto3"; package demo;
import "google/protobuf/struct.proto";
service Orders { rpc Read(R) returns (O); }
message R {}
message Inner { string name = 4; }
message O { Inner inner = 6; repeated Inner many = 7; string name = 4; repeated google.protobuf.Struct docs = 8; }`)
	_, resp, _ := s.MessageTypes("/demo.Orders/Read")
	for key, want := range map[string]string{"many.0.name": "7.4", "many.name": "7.4", "docs.0": "8", "docs": "8"} {
		if got, ok := fieldNumberPath(resp, key); !ok || got != want {
			t.Errorf("%s = %q %v, want %s", key, got, ok, want)
		}
	}
	for _, key := range []string{"inner.3", "6.name", "inner.0.name", "many.0.0", "docs.0.k"} {
		if got, ok := fieldNumberPath(resp, key); ok {
			t.Errorf("%s translated to %s", key, got)
		}
	}
}

// Noise reads the recorded release's schema first: where it and the run's own
// protos name field 3 differently, the recorded name translates.
func TestNameNoisePrefersTheRecordedSchema(t *testing.T) {
	r := protoReplayer(t) // local: field 3 is `status`
	recorded := ordersSchema(t, strings.Replace(ordersProto, "string status = 3;", "string state = 3;", 1))
	r.SetGrpcSchemaSource(&fakeSchemas{recorded: map[string]*protoschema.Schema{"set-1": recorded}, recordedLabel: "release:app:v1"})
	tc := ordersCase("", map[string][]string{"body": {"state", "status"}})
	got := r.withNameNoiseAsFieldNumbers(tc, r.grpcProtoViewFor(tc, "set-1"), "set-1").Noise
	if _, ok := got["body.3"]; !ok {
		t.Fatalf("state is field 3 in the recorded release; not translated: %v", got)
	}
	tc = ordersCase("", map[string][]string{"body": {"status"}})
	if _, ok := r.withNameNoiseAsFieldNumbers(tc, r.grpcProtoViewFor(tc, "set-1"), "set-1").Noise["body.3"]; ok {
		t.Fatal("status, the run's own name, was translated though the recorded release names field 3 state")
	}
}

// An upload that does not define the method (another service's protos) leaves
// the method's noise to the run's own protos.
func TestNameNoiseFallsBackPerMethod(t *testing.T) {
	r := protoReplayer(t)
	other := ordersSchema(t, `syntax = "proto3"; package other; service Billing { rpc Pay(P) returns (P); } message P { string id = 1; }`)
	r.SetGrpcSchemaSource(&fakeSchemas{recorded: map[string]*protoschema.Schema{"set-1": other}, recordedLabel: "release:app:v1"})
	tc := ordersCase("", map[string][]string{"body": {"status"}})
	if _, ok := r.withNameNoiseAsFieldNumbers(tc, r.grpcProtoViewFor(tc, "set-1"), "set-1").Noise["body.3"]; !ok {
		t.Fatal("the recorded upload does not define /demo.Orders/Read; the run's protos must translate its noise")
	}
}

// The recorded schema marks its bools (GrpcFieldShape.Bool), so a bool
// written as another varint of the same truth, alone in a list too, is no
// value the learner learns beside one that did drift (created_at.seconds),
// while a bool turned false is.
func TestABoolOfTheSameTruthIsNoNoise(t *testing.T) {
	r := protoReplayer(t)
	const rec = "1: {\"o-1\"}\n4: 1\n5: {1 1}\n8: {\n  1: 100\n}"
	_, res := compareWithProtos(r, ordersCase(rec, nil), ordersResp("1: {\"o-1\"}\n4: 2\n5: {1 2}\n8: {\n  1: 200\n}"))
	if res.GrpcDecode == nil {
		t.Fatal("precondition: the result was decoded with the schema")
	}
	sh := res.GrpcDecode.FieldShapes
	if !sh["4"].Bool || !sh["5"].Bool || !sh["5"].Repeated || sh["1"].Bool || sh["8.1"].Bool {
		t.Fatalf("field shapes %+v; want 4 and 5 (repeated) bools, no other", sh)
	}
	if !sh["8.2"].Varint32 || sh["8.1"].Varint32 || sh["4"].Varint32 {
		t.Fatalf("field shapes %+v; want nanos (int32) read from 32 bits, seconds (int64) and paid not", sh)
	}
	if p, skipped, why, _ := grpcMatcher.NoiseFieldPaths(*res, false); strings.Join(p, ",") != "8.1" || len(skipped) != 0 || why != "" {
		t.Fatalf("learned %v skipped %v why %q; want 8.1 alone", p, skipped, why)
	}
	_, res = compareWithProtos(r, ordersCase(rec, nil), ordersResp("1: {\"o-1\"}\n5: {1 0}\n8: {\n  1: 200\n}"))
	if p, _, _, _ := grpcMatcher.NoiseFieldPaths(*res, false); strings.Join(p, ",") != "4,5,8.1" {
		t.Fatalf("paid and a flag turned false: learned %v; want 4,5,8.1", p)
	}
}

// A field noise names by its field name, with a pattern the replayed value
// does not match, is never learned by number: that entry would overrule the
// pattern (the test case's own, or the run's), its author's to widen. So is
// a field inside one a pattern names that the replay could not translate (a
// message, whose recorded text is no value a pattern reads), which holds
// nothing. The refusal names the entry as its author wrote it; one the test
// case writes by number is named so.
func TestNoiseByNameWithAPatternIsNotOverruledByALearnedNumber(t *testing.T) {
	const rec, live = "1: {\"o-1\"}\n8: {\n  1: 100\n}", "1: {\"o-1\"}\n8: {\n  1: 200\n}"
	for _, c := range []struct {
		name   string
		noise  map[string][]string
		global map[string]map[string][]string
		entry  string
	}{
		{"the test case's, named as written", map[string][]string{"body.createdAt.seconds": {"^1"}}, nil, "body.createdAt.seconds"},
		{"the run's", nil, map[string]map[string][]string{"body": {"createdAt.seconds": {"^1"}}}, "body.createdAt.seconds"},
		{"untranslated, on the message it lies in", map[string][]string{"body.created_at": {"^2026-"}}, nil, "body.created_at"},
		{"the test case's by number over the run's by name", map[string][]string{"body.8.1": {"^1"}}, map[string]map[string][]string{"body": {"createdAt.seconds": {"^1"}}}, "body.8.1"},
		{"the test set's", nil, nil, "body.created_at.seconds"},
		{"the test case's by name over the run's by number", map[string][]string{"body.createdAt.seconds": {"^1"}}, map[string]map[string][]string{"body": {"8.1": {"^9"}}}, "body.createdAt.seconds"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := protoReplayer(t)
			r.config.Test.GlobalNoise.Global = c.global
			if c.noise == nil && c.global == nil {
				r.config.Test.GlobalNoise.Testsets = map[string]map[string]map[string][]string{"set-1": {"body": {"created_at.seconds": {"^1"}}}}
			}
			pass, res := compareWithProtos(r, ordersCase(rec, c.noise), ordersResp(live))
			if pass {
				t.Fatal("200 is not a value the pattern allows; the test passed")
			}
			paths, skipped, why, _ := grpcMatcher.NoiseFieldPaths(*res, false)
			// The recorded 100 is a value "^1" allows: only the replayed 200 is
			// shown. Untranslated, the pattern held nothing.
			recorded := ""
			if strings.Contains(c.name, "untranslated") {
				recorded = "100"
			}
			untranslated := recorded != ""
			want := matcher.NoiseSkip{Path: "8.1", Reason: matcher.NoiseSkipPatternTooNarrow, Entry: c.entry, Unapplied: untranslated, Recorded: recorded, Replayed: "200"}
			if len(paths) != 0 || why != "" || len(skipped) != 1 || skipped[0] != want {
				t.Fatalf("learned %v skipped %+v why %q; want the skip %+v", paths, skipped, why, want)
			}
		})
	}
}

// With no schema, the name a noise pattern holds a field by cannot be
// placed: nothing is learned by number (it may be that field), so the
// pattern is not overruled once a schema reads it.
func TestNoiseByNameWithAPatternAndNoSchemaLearnsNothing(t *testing.T) {
	const rec, live = "1: {\"o-1\"}\n8: {\n  1: 100\n}", "1: {\"o-1\"}\n8: {\n  1: 200\n}"
	r := &Replayer{config: &config.Config{}, logger: zap.NewNop()}
	pass, res := compareWithProtos(r, ordersCase(rec, map[string][]string{"body.createdAt.seconds": {"^1"}}), ordersResp(live))
	if pass {
		t.Fatal("the value changed; the test passed")
	}
	paths, _, why, reason := grpcMatcher.NoiseFieldPaths(*res, false)
	if len(paths) != 0 || reason != models.NoiseFailurePatternTooNarrow || !strings.Contains(why, "body.createdAt.seconds") {
		t.Fatalf("learned %v why %q reason %q", paths, why, reason)
	}
}

// A test case's own entry by number holds its field however its key is
// cased, over the run's name for the field translated beside it (the
// matcher folds keys and keeps the smallest), and a refusal names it.
func TestATestCasesNumberKeyInAnyCaseKeepsItsField(t *testing.T) {
	const rec, live = "1: {\"o-1\"}\n8: {\n  1: 100\n}", "1: {\"o-1\"}\n8: {\n  1: 200\n}"
	for i := 0; i < 20; i++ {
		r := protoReplayer(t)
		r.config.Test.GlobalNoise.Global = map[string]map[string][]string{"body": {"createdAt.seconds": {"^9"}}}
		_, res := compareWithProtos(r, ordersCase(rec, map[string][]string{"Body.8.1": {"^1"}}), ordersResp(live))
		_, skipped, _, _ := grpcMatcher.NoiseFieldPaths(*res, false)
		// "^1" allows the recorded 100; "^9" would not.
		if len(skipped) != 1 || skipped[0].Entry != "Body.8.1" || skipped[0].Recorded != "" || skipped[0].Replayed != "200" {
			t.Fatalf("run %d: skipped %+v, want Body.8.1 holding 8.1 to ^1", i, skipped)
		}
	}
}

// A packed repeated scalar (flags, one field holding every element) compares
// as its elements with protos, as its JSON array does, as test.ignoreOrdering
// says (keploy/enterprise#4091: the user's ordering contract holds with
// protos as without): order ignored, in any order; order kept, a permutation
// fails, and the learner, told the replay's ignoreOrdering as auto-replay
// tells it, says the order changed and learns nothing. The same list
// written one element per line (unpacked), as a parser reads it, is no
// difference either way.
func TestAPackedListPermutedPassesIgnoringOrderWithProtos(t *testing.T) {
	const rec, live = "1: {\"o-1\"}\n5: {`010001`}", "1: {\"o-1\"}\n5: {`000101`}"
	for _, ignoreOrdering := range []bool{true, false} {
		r := protoReplayer(t)
		r.config.Test.IgnoreOrdering = ignoreOrdering
		pass, res := compareWithProtos(r, ordersCase(rec, nil), ordersResp(live))
		if pass != ignoreOrdering {
			t.Errorf("ignoring order %v: passed %v", ignoreOrdering, pass)
		}
		if !ignoreOrdering {
			if paths, skipped, why, _ := grpcMatcher.NoiseFieldPaths(*res, ignoreOrdering); why != "" || len(paths) != 0 || len(skipped) != 1 || skipped[0].Path != "5" || skipped[0].Reason != "UNSTABLE_ORDER" {
				t.Errorf("order kept: learned %v refused %+v why %q; want 5 UNSTABLE_ORDER alone", paths, skipped, why)
			}
		}
		if pass, _ := compareWithProtos(r, ordersCase(rec, nil), ordersResp("1: {\"o-1\"}\n5: 1\n5: 0\n5: 1")); !pass {
			t.Errorf("ignoring order %v: the same list unpacked failed", ignoreOrdering)
		}
	}
	// Other elements fail, order ignored or not.
	r := protoReplayer(t)
	r.config.Test.IgnoreOrdering = true
	if pass, _ := compareWithProtos(r, ordersCase(rec, nil), ordersResp("1: {\"o-1\"}\n5: {`000001`}")); pass {
		t.Error("a packed list of other elements passed")
	}
}

// A repeated scalar inside a map's value, where no name path reaches, is
// compared as its elements in any order too when order is ignored, and in
// its order when order is kept; the map's entries compare in any order
// either way.
func TestAPackedListInAMapValuePermutedPassesIgnoringOrder(t *testing.T) {
	dir := t.TempDir()
	const proto = `syntax = "proto3";
package demo;
service Orders { rpc Read(ReadReq) returns (Order); }
message ReadReq { string id = 1; }
message Lines { repeated int32 qty = 1; }
message Order {
  string id = 1;
  map<string, Lines> lines = 9;
}
`
	if err := os.WriteFile(filepath.Join(dir, "orders.proto"), []byte(proto), 0o644); err != nil {
		t.Fatal(err)
	}
	entry := func(key, qty string) string { return "9: {\n  1: {\"" + key + "\"}\n  2: {1: {`" + qty + "`}}\n}" }
	rec := "1: {\"o-1\"}\n" + entry("a", "010203") + "\n" + entry("b", "04")
	for _, ignoreOrdering := range []bool{true, false} {
		cfg := &config.Config{}
		cfg.Test.ProtoDir = dir
		cfg.Test.IgnoreOrdering = ignoreOrdering
		r := &Replayer{config: cfg, logger: zap.NewNop()}
		if pass, _ := compareWithProtos(r, ordersCase(rec, nil), ordersResp("1: {\"o-1\"}\n"+entry("b", "04")+"\n"+entry("a", "010203"))); !pass {
			t.Errorf("ignoring order %v: a map's entries in another order failed", ignoreOrdering)
		}
		if pass, _ := compareWithProtos(r, ordersCase(rec, nil), ordersResp("1: {\"o-1\"}\n"+entry("a", "030102")+"\n"+entry("b", "04"))); pass != ignoreOrdering {
			t.Errorf("ignoring order %v: a map value's list in another order passed %v", ignoreOrdering, pass)
		}
		if pass, _ := compareWithProtos(r, ordersCase(rec, nil), ordersResp("1: {\"o-1\"}\n"+entry("a", "030104")+"\n"+entry("b", "04"))); pass {
			t.Errorf("ignoring order %v: a map value's list of other elements passed", ignoreOrdering)
		}
	}
}

// The recorded release's schema reads the noise even when the run has no
// schema for the new response (its bodies cannot be shown decoded): the
// result still carries the field shapes the comparison read the packed list
// by, so a learner reads it as the comparison did. Order kept, a permuted
// packed list is then refused as the list's order changing, not learned.
func TestTheRecordedSchemasShapesReachTheLearnerWithoutTheRunsSchema(t *testing.T) {
	const rec, live = "1: {\"o-1\"}\n5: {`010001`}", "1: {\"o-1\"}\n5: {`000101`}"
	r := &Replayer{config: &config.Config{}, logger: zap.NewNop()}
	r.SetGrpcSchemaSource(&fakeSchemas{recorded: map[string]*protoschema.Schema{"set-1": ordersSchema(t, ordersProto)}, recordedLabel: "release:app:v1", targetNote: "no schema uploaded for the release under test"})
	pass, res := compareWithProtos(r, ordersCase(rec, nil), ordersResp(live))
	if pass {
		t.Fatal("order kept: a permuted packed list passed")
	}
	if res.GrpcDecode == nil || res.GrpcDecode.ExpectedJSON != "" || res.GrpcDecode.FieldShapes == nil {
		t.Fatalf("want the recorded schema's field shapes and no decoded bodies, got %+v", res.GrpcDecode)
	}
	paths, skipped, why, _ := grpcMatcher.NoiseFieldPaths(*res, false)
	if why != "" || len(paths) != 0 || len(skipped) != 1 || skipped[0].Path != "5" || skipped[0].Reason != "UNSTABLE_ORDER" {
		t.Errorf("learned %v refused %+v why %q; want 5 UNSTABLE_ORDER alone", paths, skipped, why)
	}
}

// Only the schema the recording is read with says a field is a repeated
// scalar: with no upload defining the method (the run's protos grade it),
// the recorded field may have been a string, so its bytes compare as
// written.
func TestAPackedListIsSortedOnlyWithTheRecordedSchema(t *testing.T) {
	other := ordersSchema(t, `syntax = "proto3";
package other;
service Other { rpc Get(G) returns (G); }
message G { string id = 1; }
`)
	const rec, live = "1: {\"o-1\"}\n5: {`010001`}", "1: {\"o-1\"}\n5: {`000101`}"
	for name, src := range map[string]*fakeSchemas{
		"an upload without the method": {recorded: map[string]*protoschema.Schema{"set-1": other}, recordedLabel: "release:app:v1"},
		"no upload":                    {},
	} {
		r := protoReplayer(t)
		r.config.Test.IgnoreOrdering = true
		r.SetGrpcSchemaSource(src)
		if pass, _ := compareWithProtos(r, ordersCase(rec, nil), ordersResp(live)); pass {
			t.Errorf("%s: a list sorted by the run's protos passed", name)
		}
	}
	// The recorded release's own schema sorts it.
	r := protoReplayer(t)
	r.config.Test.IgnoreOrdering = true
	r.SetGrpcSchemaSource(&fakeSchemas{recorded: map[string]*protoschema.Schema{"set-1": ordersSchema(t, ordersProto)}, recordedLabel: "release:app:v1"})
	if pass, _ := compareWithProtos(r, ordersCase(rec, nil), ordersResp(live)); !pass {
		t.Error("with the recorded release's schema, a list in another order failed")
	}
}

// The call is decoded with the recorded release's schema, which reads the
// request the replay sent as recorded: alongside the bodies when both sides
// decode, alone when the new response has no schema or no message, with the
// recorded names when the new code renamed the field, and not at all without
// a recorded schema (never with another one). The test's noise written by
// field number is named with that schema too.
func TestTheRequestIsDecodedWithTheRecordedSchema(t *testing.T) {
	withReq := func(body string) *models.TestCase {
		tc := ordersCase(body, map[string][]string{"body.3": {}})
		tc.GrpcReq.Body = models.GrpcLengthPrefixedMessage{DecodedData: "1: {\"o-1\"}"}
		return tc
	}
	recorded := map[string]*protoschema.Schema{"set-1": ordersSchema(t, ordersProto)}
	for _, c := range []struct {
		name       string
		src        *fakeSchemas
		rec, act   string
		wantBodies bool
	}{
		{"both sides", &fakeSchemas{recorded: recorded, recordedLabel: "release:app:v1", target: ordersSchema(t, ordersProto)}, "3: {\"Pending\"}", "3: {\"Shipped\"}", true},
		{"no new-side schema", &fakeSchemas{recorded: recorded, recordedLabel: "release:app:v1", targetNote: "none"}, "3: {\"Pending\"}", "3: {\"Shipped\"}", false},
		{"an empty response message", &fakeSchemas{recorded: recorded, recordedLabel: "release:app:v1", target: ordersSchema(t, ordersProto)}, "", "", true},
		{"the new code renamed the request's field", &fakeSchemas{recorded: recorded, recordedLabel: "release:app:v1", target: ordersSchema(t, strings.Replace(ordersProto, "message ReadReq { string id = 1; }", "message ReadReq { string order_ref = 1; }", 1))}, "3: {\"Pending\"}", "3: {\"Shipped\"}", true},
	} {
		r := &Replayer{config: &config.Config{}, logger: zap.NewNop()}
		r.SetGrpcSchemaSource(c.src)
		_, res := compareWithProtos(r, withReq(c.rec), ordersResp(c.act))
		d := res.GrpcDecode
		if d == nil || d.Request != "release:app:v1" || !sameJSON([]byte(d.RequestJSON), []byte(`{"id":"o-1"}`)) {
			t.Fatalf("%s: request decode: %+v", c.name, d)
		}
		if wantNumbers := map[string]string{"status": "3"}; !reflect.DeepEqual(d.FieldNumbers, wantNumbers) {
			t.Fatalf("%s: field numbers %v, want %v", c.name, d.FieldNumbers, wantNumbers)
		}
		if got := d.ExpectedJSON != "" && d.ActualJSON != ""; got != c.wantBodies {
			t.Fatalf("%s: bodies decoded %v, want %v: %+v", c.name, got, c.wantBodies, d)
		}
	}

	r := protoReplayer(t) // local protos exist, but must not stand in for the recorded release
	r.SetGrpcSchemaSource(&fakeSchemas{})
	_, res := compareWithProtos(r, withReq("3: {\"Pending\"}"), ordersResp("3: {\"Shipped\"}"))
	if d := res.GrpcDecode; d == nil || d.RequestJSON != "" || d.Request != "" || d.FieldNumbers != nil {
		t.Fatalf("request decoded without the recorded release's schema: %+v", d)
	}
}

// A request whose decode would pass grpcRequestJSONBytes is not stored in
// each result: it is shown as recorded.
func TestALargeRequestIsNotStoredDecoded(t *testing.T) {
	r := &Replayer{config: &config.Config{}, logger: zap.NewNop()}
	r.SetGrpcSchemaSource(&fakeSchemas{
		recorded:      map[string]*protoschema.Schema{"set-1": ordersSchema(t, ordersProto)},
		recordedLabel: "release:app:v1",
		target:        ordersSchema(t, ordersProto),
	})
	tc := ordersCase("3: {\"Pending\"}", map[string][]string{"body.3": {}})
	tc.GrpcReq.Body = models.GrpcLengthPrefixedMessage{DecodedData: "1: {\"" + strings.Repeat("o", grpcRequestJSONBytes) + "\"}"}
	actual := tc.GrpcResp
	_, res := compareWithProtos(r, tc, &actual)
	d := res.GrpcDecode
	if d == nil || d.RequestJSON != "" || d.Request != "" || d.FieldNumbers["status"] != "3" {
		t.Fatalf("a %d-byte request stored decoded: request %q, %d bytes; field numbers %v", grpcRequestJSONBytes, d.Request, len(d.RequestJSON), d.FieldNumbers)
	}
	// The report says why, so a reader is not left to guess.
	if !strings.HasPrefix(d.RequestNote, "the request decodes to ") || !strings.Contains(d.RequestNote, "past the 65536 a report keeps") {
		t.Fatalf("request note %q", d.RequestNote)
	}
}

// A request recorded past grpcRequestRecordedBytes is not decoded at all:
// its decode could not be stored, so each result would pay for it for
// nothing (a 3 MB request cost 400 MB of allocations per test).
func TestATooLargeRecordedRequestIsNeverDecoded(t *testing.T) {
	r := &Replayer{config: &config.Config{}, logger: zap.NewNop()}
	r.SetGrpcSchemaSource(&fakeSchemas{
		recorded:      map[string]*protoschema.Schema{"set-1": ordersSchema(t, ordersProto)},
		recordedLabel: "release:app:v1",
		target:        ordersSchema(t, ordersProto),
	})
	const large = 16 << 20
	tc := ordersCase("3: {\"Pending\"}", map[string][]string{"body.3": {}})
	tc.GrpcReq.Body = models.GrpcLengthPrefixedMessage{DecodedData: "1: {\"" + strings.Repeat("o", large) + "\"}"}
	actual := tc.GrpcResp
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, res := compareWithProtos(r, tc, &actual)
	runtime.ReadMemStats(&after)
	if d := res.GrpcDecode; d == nil || d.RequestJSON != "" || d.FieldNumbers["status"] != "3" || !strings.HasPrefix(d.RequestNote, "the request is recorded at ") {
		t.Fatalf("decode %+v", d)
	}
	// Decoding it would allocate at least its own size again.
	if got := after.TotalAlloc - before.TotalAlloc; got > large/2 {
		t.Fatalf("a %d-byte recorded request allocated %d bytes: it was decoded", large, got)
	}
}

// A request the recorded schema cannot read is kept as recorded, and the
// report says why, also for a call answered with no message, where no other
// decode carries the note, and with no noise; also when that schema does not
// define the method at all.
func TestARequestThatDoesNotDecodeSaysWhy(t *testing.T) {
	const otherMethodProto = `syntax = "proto3";
package demo;
service Orders { rpc List(ReadReq) returns (Order); }
message ReadReq { string id = 1; }
message Order { string id = 1; }
`
	for _, c := range []struct {
		name, proto, request, why string
	}{
		{"it does not decode", ordersProto, "1: {\"unterminated", "the request did not decode with its schema: "},
		{"the schema lacks the method", otherMethodProto, "1: {\"o-1\"}", "the recorded release's schema does not define /demo.Orders/Read: "},
	} {
		for _, noAnswer := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, answered with no message %v", c.name, noAnswer), func(t *testing.T) {
				r := &Replayer{config: &config.Config{}, logger: zap.NewNop()}
				r.SetGrpcSchemaSource(&fakeSchemas{
					recorded:      map[string]*protoschema.Schema{"set-1": ordersSchema(t, c.proto)},
					recordedLabel: "release:app:v1",
					target:        ordersSchema(t, ordersProto),
				})
				tc := ordersCase("3: {\"Pending\"}", nil)
				if noAnswer {
					tc = ordersCase("", nil)
					tc.GrpcResp.NoMessages = true
					tc.GrpcResp.Trailers.OrdinaryHeaders["grpc-status"] = "5"
				}
				tc.GrpcReq.Body = models.GrpcLengthPrefixedMessage{DecodedData: c.request}
				actual := tc.GrpcResp
				_, res := compareWithProtos(r, tc, &actual)
				d := res.GrpcDecode
				if d == nil || d.RequestJSON != "" || !strings.HasPrefix(d.RequestNote, c.why) {
					t.Fatalf("decode %+v", d)
				}
			})
		}
	}
	if long := cutGrpcNote(strings.Repeat("é", 400)); len(long) > 300+len("…") || !utf8.ValidString(long) {
		t.Fatalf("a long note is cut to %d bytes, valid %v", len(long), utf8.ValidString(long))
	}
}

// A call answered with no message (an error status) still shows its
// request decoded.
func TestTheRequestIsDecodedForACallAnsweredWithNoMessage(t *testing.T) {
	r := &Replayer{config: &config.Config{}, logger: zap.NewNop()}
	r.SetGrpcSchemaSource(&fakeSchemas{
		recorded:      map[string]*protoschema.Schema{"set-1": ordersSchema(t, ordersProto)},
		recordedLabel: "release:app:v1",
		target:        ordersSchema(t, ordersProto),
	})
	tc := ordersCase("", nil)
	tc.GrpcReq.Body = models.GrpcLengthPrefixedMessage{DecodedData: "1: {\"o-1\"}"}
	tc.GrpcResp.NoMessages = true
	tc.GrpcResp.Trailers.OrdinaryHeaders["grpc-status"] = "5"
	actual := tc.GrpcResp
	_, res := compareWithProtos(r, tc, &actual)
	d := res.GrpcDecode
	if d == nil || d.Request != "release:app:v1" || !sameJSON([]byte(d.RequestJSON), []byte(`{"id":"o-1"}`)) || d.ExpectedJSON != "" || d.FieldNumbers != nil {
		t.Fatalf("request of a call with no answer message: %+v", d)
	}
}

// The report names the test's noise keys written by field number from the
// recorded schema alone, in every form the matcher reads a body path
// ("body.3", "BODY.8.1", "body.decoded_data.4", a "body" key's list, its
// paths "body."/"decoded_data." prefixed or not): every
// prefix of each, a number it lacks by "#n"; name keys and metadata keys are
// left as they are.
func TestTheFieldNumbersNameTheNoiseWrittenByNumber(t *testing.T) {
	r := &Replayer{config: &config.Config{}, logger: zap.NewNop()}
	r.SetGrpcSchemaSource(&fakeSchemas{
		recorded:      map[string]*protoschema.Schema{"set-1": ordersSchema(t, ordersProto)},
		recordedLabel: "release:app:v1",
		target:        ordersSchema(t, ordersProto),
	})
	tc := ordersCase("1: {\"o-1\"}", map[string][]string{"body.3": {}, "BODY.8.1": {}, "body.9": {}, "body.decoded_data.4": {}, "body": {"5", "status", "body.decoded_data.8.2"}, "body.status": {}, "header.=x-trace-id": {}})
	tc.GrpcResp.AdditionalMessages = []models.GrpcLengthPrefixedMessage{{DecodedData: "3: {\"Paid\"}\n8: {1: 5}"}}
	actual := tc.GrpcResp
	_, res := compareWithProtos(r, tc, &actual)
	want := map[string]string{"status": "3", "created_at": "8", "created_at.seconds": "8.1", "#9": "9", "paid": "4", "flags": "5", "created_at.nanos": "8.2"}
	if d := res.GrpcDecode; d == nil || !reflect.DeepEqual(d.FieldNumbers, want) {
		t.Fatalf("field numbers %+v, want %v", d, want)
	}
}
