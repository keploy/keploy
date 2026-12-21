package testdb

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// indexTestCase is an HTTP test case with large bodies and every small
// field a replay reads of the whole set.
func indexTestCase(name string, at time.Time) *models.TestCase {
	return &models.TestCase{
		Version: models.GetVersion(), Kind: models.HTTP, Name: name, Created: at.Unix(),
		HTTPReq: models.HTTPReq{
			Method: "POST", ProtoMajor: 1, ProtoMinor: 1, URL: "http://app:8080/orders/" + name,
			Header:    map[string]string{"Content-Type": "application/json", "Host": "app:8080"},
			Body:      `{"blob":"` + strings.Repeat("q", 64<<10) + `"}`,
			Timestamp: at,
		},
		HTTPResp: models.HTTPResp{
			StatusCode: 201, Header: map[string]string{"Content-Type": "application/json"},
			Body:      `{"blob":"` + strings.Repeat("r", 64<<10) + `"}`,
			Timestamp: at.Add(5 * time.Millisecond),
		},
		Noise:      map[string][]string{"body.id": {}},
		Assertions: map[models.AssertionType]interface{}{models.StatusCode: 201},
		AppPort:    8080,
	}
}

// TestCaseIndex holds each test case without its bodies, in GetTestCases'
// order, with every small field GetTestCases gives; GetTestCase reads each
// back whole by the index's name.
func TestTestCaseIndex(t *testing.T) {
	ctx := context.Background()
	ts := New(zap.NewNop(), t.TempDir())
	base := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	for i, name := range []string{"test-3", "test-1", "test-2"} {
		if err := ts.InsertTestCase(ctx, indexTestCase(name, base.Add(time.Duration(2-i)*time.Second)), "set", false); err != nil {
			t.Fatal(err)
		}
	}
	whole, err := ts.GetTestCases(ctx, "set")
	if err != nil {
		t.Fatal(err)
	}
	var noted []string
	index, ok, err := ts.TestCaseIndex(ctx, "set", func(tc *models.TestCase) {
		if tc.HTTPResp.Body == "" {
			t.Errorf("note was given %s without its body", tc.Name)
		}
		noted = append(noted, tc.Name)
	})
	if len(noted) != 3 {
		t.Errorf("note was given %v; want each of the 3 test cases once", noted)
	}
	if err != nil || !ok {
		t.Fatalf("TestCaseIndex = ok %v, err %v; want an index", ok, err)
	}
	if len(index) != len(whole) {
		t.Fatalf("index holds %d test cases, GetTestCases %d", len(index), len(whole))
	}
	for i, tc := range index {
		w := whole[i]
		if tc.Name != w.Name {
			t.Fatalf("index[%d] = %s, GetTestCases[%d] = %s: the index is not in GetTestCases' order", i, tc.Name, i, w.Name)
		}
		if tc.HTTPReq.Body != "" || tc.HTTPResp.Body != "" {
			t.Errorf("%s: the index kept a body (request %d bytes, response %d bytes)", tc.Name, len(tc.HTTPReq.Body), len(tc.HTTPResp.Body))
		}
		// Every other field is the whole test case's.
		want := IndexCopy(w)
		if !reflect.DeepEqual(tc, want) {
			t.Errorf("%s: index entry\n%+v\nwant the whole test case without its bodies\n%+v", tc.Name, tc, want)
		}
		if tc.HTTPReq.URL != w.HTTPReq.URL || tc.HTTPReq.Method != w.HTTPReq.Method || !reflect.DeepEqual(tc.HTTPReq.Header, w.HTTPReq.Header) ||
			tc.HTTPResp.StatusCode != w.HTTPResp.StatusCode || !reflect.DeepEqual(tc.Noise, w.Noise) || !reflect.DeepEqual(tc.Assertions, w.Assertions) ||
			tc.AppPort != w.AppPort || !tc.HTTPReq.Timestamp.Equal(w.HTTPReq.Timestamp) || !tc.HTTPResp.Timestamp.Equal(w.HTTPResp.Timestamp) {
			t.Errorf("%s: the index lost a small field", tc.Name)
		}
		got, err := ts.GetTestCase(ctx, "set", tc.Name)
		if err != nil {
			t.Fatalf("GetTestCase(%s): %v", tc.Name, err)
		}
		if !reflect.DeepEqual(got, w) {
			t.Errorf("GetTestCase(%s) is not GetTestCases' test case of that name", tc.Name)
		}
	}
}

// A test case file not named as its test case leaves the set to be read
// whole: GetTestCase opens a file by the name it is given.
func TestTestCaseIndexMisnamedFile(t *testing.T) {
	ctx := context.Background()
	ts := New(zap.NewNop(), t.TempDir())
	at := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	for _, name := range []string{"test-1", "test-2"} {
		if err := ts.InsertTestCase(ctx, indexTestCase(name, at), "set", false); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(ts.TcsPath, "set", "tests")
	if err := os.Rename(filepath.Join(dir, "test-2.yaml"), filepath.Join(dir, "copy-of-test-2.yaml")); err != nil {
		t.Fatal(err)
	}
	index, ok, err := ts.TestCaseIndex(ctx, "set", nil)
	if err != nil {
		t.Fatal(err)
	}
	if ok || index != nil {
		t.Fatalf("TestCaseIndex = %d test cases, ok %v; want none, not ok, for a file not named as its test case", len(index), ok)
	}
}

// A set with no tests directory has an empty index, as GetTestCases has no
// test case.
func TestTestCaseIndexNoTests(t *testing.T) {
	ts := New(zap.NewNop(), t.TempDir())
	index, ok, err := ts.TestCaseIndex(context.Background(), "absent", nil)
	if err != nil || !ok || len(index) != 0 {
		t.Fatalf("TestCaseIndex of a set with no tests = %d, ok %v, err %v; want 0, ok, nil", len(index), ok, err)
	}
}

// IndexCopy leaves tc as it was, drops a streamed response's frames for one
// empty frame (so a response with frames still has some), and keeps each
// gRPC message without its data.
func TestIndexCopy(t *testing.T) {
	stream := &models.TestCase{
		Kind: models.HTTP, Name: "sse", Curl: "curl http://app/events",
		HTTPReq: models.HTTPReq{URL: "http://app/events", Form: []models.FormData{{Key: "f", Values: []string{"v"}}}, BodyRaw: []byte("raw")},
		HTTPResp: models.HTTPResp{
			Header: map[string]string{"Content-Type": "text/event-stream"},
			StreamBody: []models.HTTPStreamChunk{
				{Data: []models.HTTPStreamDataField{{Key: "data", Value: strings.Repeat("x", 1024)}}},
				{Data: []models.HTTPStreamDataField{{Key: "data", Value: "y"}}},
			},
		},
		Mocks: []*models.Mock{{Name: "m"}},
	}
	c := IndexCopy(stream)
	if len(c.HTTPResp.StreamBody) != 1 || len(c.HTTPResp.StreamBody[0].Data) != 0 {
		t.Errorf("the copy's frames = %+v, want one empty frame", c.HTTPResp.StreamBody)
	}
	if c.Curl != "" || c.HTTPReq.Form != nil || c.HTTPReq.BodyRaw != nil || c.Mocks != nil {
		t.Errorf("the copy kept a body-sized field: %+v", c)
	}
	if len(stream.HTTPResp.StreamBody) != 2 || stream.Curl == "" || stream.Mocks == nil {
		t.Error("IndexCopy changed the test case it copied")
	}
	if IndexCopy(&models.TestCase{Kind: models.HTTP}).HTTPResp.StreamBody != nil {
		t.Error("a response with no frames has a frame in its copy")
	}

	grpc := &models.TestCase{
		Kind: models.GRPC_EXPORT, Name: "g",
		GrpcReq: models.GrpcReq{Body: models.GrpcLengthPrefixedMessage{MessageLength: 3, DecodedData: "req"},
			AdditionalMessages: []models.GrpcLengthPrefixedMessage{{MessageLength: 4, DecodedData: "req2", Seq: 3}}},
		GrpcResp: models.GrpcResp{Body: models.GrpcLengthPrefixedMessage{MessageLength: 4, DecodedData: "resp", Seq: 2}},
	}
	g := IndexCopy(grpc)
	if g.GrpcReq.Body.DecodedData != "" || g.GrpcResp.Body.DecodedData != "" || g.GrpcReq.AdditionalMessages[0].DecodedData != "" {
		t.Errorf("the copy kept a gRPC message's data: %+v", g)
	}
	if len(g.GrpcReq.AdditionalMessages) != 1 || g.GrpcReq.AdditionalMessages[0].Seq != 3 || g.GrpcResp.Body.Seq != 2 || g.GrpcReq.Body.MessageLength != 3 {
		t.Errorf("the copy lost a gRPC message's place or length: %+v", g)
	}
	if grpc.GrpcReq.AdditionalMessages[0].DecodedData != "req2" {
		t.Error("IndexCopy changed the messages of the test case it copied")
	}
	if IndexCopy(nil) != nil {
		t.Error("IndexCopy(nil) != nil")
	}
}

// A test case named as GetTestCase refuses a name ("..", which GetTestCases
// reads) leaves the set to be read whole: GetTestCase could not read it back.
func TestTestCaseIndexNameGetTestCaseRefuses(t *testing.T) {
	ctx := context.Background()
	ts := New(zap.NewNop(), t.TempDir())
	at := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	for _, name := range []string{"test-1", "get-v1-orders"} {
		if err := ts.InsertTestCase(ctx, indexTestCase(name, at), "set", false); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(ts.TcsPath, "set", "tests")
	data, err := os.ReadFile(filepath.Join(dir, "get-v1-orders.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	data = []byte(strings.ReplaceAll(string(data), "name: get-v1-orders", "name: get-v1..orders"))
	if err := os.WriteFile(filepath.Join(dir, "get-v1..orders.yaml"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "get-v1-orders.yaml")); err != nil {
		t.Fatal(err)
	}
	whole, err := ts.GetTestCases(ctx, "set")
	if err != nil || len(whole) != 2 {
		t.Fatalf("GetTestCases = %d test cases, %v; want both, the one named get-v1..orders among them", len(whole), err)
	}
	if _, err := ts.GetTestCase(ctx, "set", "get-v1..orders"); err == nil {
		t.Fatal("GetTestCase read get-v1..orders: the name no longer shows what the index must avoid")
	}
	index, ok, err := ts.TestCaseIndex(ctx, "set", nil)
	if err != nil {
		t.Fatal(err)
	}
	if ok || index != nil {
		t.Fatalf("TestCaseIndex = %d test cases, ok %v; want none, not ok, for a name GetTestCase refuses", len(index), ok)
	}
	if _, ok, _ := ts.TestCaseIndex(ctx, "a..b", nil); ok {
		t.Fatal("TestCaseIndex indexed a set whose id GetTestCase refuses")
	}
}
