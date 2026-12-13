package testdb

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestInsertAndGetTestCasesRoundTripsLiteralMergeKey(t *testing.T) {
	dir := t.TempDir()
	db := NewWithNaming(zap.NewNop(), dir, NamingSequential)
	now := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)

	tc := &models.TestCase{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "test-1",
		HTTPReq: models.HTTPReq{
			Method:     models.Method("GET"),
			ProtoMajor: 1,
			ProtoMinor: 1,
			URL:        "http://localhost:8080/echo?%3C%3C=shift",
			URLParams:  map[string]string{"<<": "shift", "a": "1"},
			Header:     map[string]string{"Host": "localhost:8080", "X-Merge": "<<"},
			Body:       "<<",
			Timestamp:  now,
		},
		HTTPResp: models.HTTPResp{
			StatusCode: 200,
			Header:     map[string]string{"Content-Type": "text/plain", "X-Resp": "<<"},
			Body:       "<<",
			Timestamp:  now.Add(10 * time.Millisecond),
		},
	}

	if err := db.InsertTestCase(context.Background(), tc, "ts-merge", false); err != nil {
		t.Fatalf("InsertTestCase: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "ts-merge", "tests", "test-1.yaml"))
	if err != nil {
		t.Fatalf("read written test-1.yaml: %v", err)
	}
	if !strings.Contains(string(raw), `"<<":`) {
		t.Fatalf("expected double-quoted merge key in test-1.yaml:\n%s", raw)
	}

	loaded, err := db.GetTestCases(context.Background(), "ts-merge")
	if err != nil {
		t.Fatalf("GetTestCases: %v\n%s", err, raw)
	}
	if len(loaded) != 1 {
		t.Fatalf("loaded %d tests, want 1", len(loaded))
	}
	got := loaded[0]
	if got.HTTPReq.URLParams["<<"] != "shift" {
		t.Errorf("URLParams[<<] = %q, want shift", got.HTTPReq.URLParams["<<"])
	}
	if got.HTTPReq.Header["X-Merge"] != "<<" {
		t.Errorf("Req Header[X-Merge] = %q, want <<", got.HTTPReq.Header["X-Merge"])
	}
	if got.HTTPReq.Body != "<<" || got.HTTPResp.Body != "<<" {
		t.Errorf("Req/Resp body = (%q, %q), want (<<, <<)", got.HTTPReq.Body, got.HTTPResp.Body)
	}
}

func TestGetTestCasesPartialLoadDoesNotHideValidTests(t *testing.T) {
	dir := t.TempDir()
	testsDir := filepath.Join(dir, "ts-partial", "tests")
	if err := os.MkdirAll(testsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	validYAML := func(name, ts string) string {
		return "version: api.keploy.io/v1beta1\n" +
			"kind: Http\n" +
			"name: " + name + "\n" +
			"spec:\n" +
			"  req:\n" +
			"    method: GET\n" +
			"    proto_major: 1\n" +
			"    proto_minor: 1\n" +
			"    url: http://localhost:8080/" + name + "\n" +
			"    header:\n" +
			"      Host: localhost:8080\n" +
			"    body: \"\"\n" +
			"    timestamp: " + ts + "\n" +
			"  resp:\n" +
			"    status_code: 200\n" +
			"    header:\n" +
			"      Content-Type: text/plain\n" +
			"    body: ok\n" +
			"    timestamp: " + ts + "\n"
	}

	// Corrupt file reproducing an unquoted !!merge key in url_params (the rt-059 failure).
	corruptMergeYAML := `version: api.keploy.io/v1beta1
kind: Http
name: test-2
spec:
  req:
    method: GET
    proto_major: 1
    proto_minor: 1
    url: http://localhost:8080/bad
    url_params:
      <<: bad-merge-scalar
    header:
      Host: localhost:8080
    body: ""
    timestamp: 2026-04-01T10:00:02Z
  resp:
    status_code: 200
    header:
      Content-Type: text/plain
    body: bad
    timestamp: 2026-04-01T10:00:02Z
`
	if err := os.WriteFile(filepath.Join(testsDir, "test-1.yaml"), []byte(validYAML("test-1", "2026-04-01T10:00:01Z")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(testsDir, "test-2.yaml"), []byte(corruptMergeYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(testsDir, "test-3.yaml"), []byte(validYAML("test-3", "2026-04-01T10:00:03Z")), 0o644); err != nil {
		t.Fatal(err)
	}

	core, logs := observer.New(zapcore.WarnLevel)
	db := New(zap.New(core), dir)

	tcs, err := db.GetTestCases(context.Background(), "ts-partial")
	if err == nil {
		t.Fatal("expected PartialTestLoadError, got nil")
	}
	var partial *models.PartialTestLoadError
	if !errors.As(err, &partial) {
		t.Fatalf("expected *models.PartialTestLoadError, got %T: %v", err, err)
	}
	if len(partial.Files) != 1 || partial.Files[0].File != "test-2.yaml" || partial.Files[0].Name != "test-2" {
		t.Fatalf("unexpected unreadable files: %+v", partial.Files)
	}
	if len(tcs) != 2 || tcs[0].Name != "test-1" || tcs[1].Name != "test-3" {
		names := make([]string, len(tcs))
		for i, tc := range tcs {
			names[i] = tc.Name
		}
		t.Fatalf("expected valid tests [test-1 test-3], got %v", names)
	}
	if logs.FilterLevelExact(zapcore.ErrorLevel).Len() == 0 {
		t.Fatal("expected at least one ERROR log naming the corrupt test file")
	}

	// All-corrupt set returns nil test slice plus PartialTestLoadError.
	allBadDir := filepath.Join(dir, "ts-all-bad", "tests")
	if err := os.MkdirAll(allBadDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(allBadDir, "test-1.yaml"), []byte("version: [broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	badTCs, badErr := db.GetTestCases(context.Background(), "ts-all-bad")
	if len(badTCs) != 0 {
		t.Fatalf("expected 0 test cases for all-corrupt set, got %d", len(badTCs))
	}
	var allBadPartial *models.PartialTestLoadError
	if !errors.As(badErr, &allBadPartial) || len(allBadPartial.Files) != 1 || allBadPartial.Files[0].File != "test-1.yaml" {
		t.Fatalf("expected PartialTestLoadError for test-1.yaml, got %v", badErr)
	}
}

func TestGetTestCasesLegacyIdenticalDuplicateHeaders(t *testing.T) {
	dir := t.TempDir()
	testsDir := filepath.Join(dir, "atg-flow", "tests")
	if err := os.MkdirAll(testsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Exact Keploy 2-dev duplicate-header recording shape from api-server/keploy/atg-flow.
	legacyYAML := `version: api.keploy.io/v1beta1
kind: Http
name: test-1
spec:
  req:
    method: GET
    proto_major: 1
    proto_minor: 1
    url: http://localhost:8080/api/auth/session
    header:
      Accept-Encoding: gzip, deflate, br, zstd
      Accept-Encoding: gzip, deflate, br, zstd
      Cookie: session=abc; csrf=xyz
      Cookie: session=abc; csrf=xyz
      Host: localhost:8080
      Keploy-Test-Id: test-1
      Keploy-Test-Id: test-1
      Keploy-Test-Set-Id: atg-flow
      Keploy-Test-Set-Id: atg-flow
      Sec-Ch-Ua: '"Chromium";v="124"'
      Sec-Ch-Ua: '"Chromium";v="124"'
    body: ""
    timestamp: 2024-06-06T09:16:33Z
  resp:
    status_code: 200
    header:
      Content-Type: application/json
      Content-Type: application/json
    body: '{"ok":true}'
    timestamp: 2024-06-06T09:16:34Z
`
	if err := os.WriteFile(filepath.Join(testsDir, "test-1.yaml"), []byte(legacyYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	core, logs := observer.New(zapcore.WarnLevel)
	db := New(zap.New(core), dir)

	tcs, err := db.GetTestCases(context.Background(), "atg-flow")
	if err != nil {
		t.Fatalf("GetTestCases failed on legacy identical duplicate headers: %v", err)
	}
	if len(tcs) != 1 {
		t.Fatalf("got %d test cases, want 1", len(tcs))
	}
	got := tcs[0]
	if got.HTTPReq.Header["Cookie"] != "session=abc; csrf=xyz" {
		t.Errorf("Cookie = %q, want single non-duplicated value", got.HTTPReq.Header["Cookie"])
	}
	if got.HTTPReq.Header["Keploy-Test-Id"] != "test-1" {
		t.Errorf("Keploy-Test-Id = %q, want test-1", got.HTTPReq.Header["Keploy-Test-Id"])
	}
	if got.HTTPReq.Header["Accept-Encoding"] != "gzip, deflate, br, zstd" {
		t.Errorf("Accept-Encoding = %q, want gzip, deflate, br, zstd", got.HTTPReq.Header["Accept-Encoding"])
	}
	if got.HTTPResp.Header["Content-Type"] != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got.HTTPResp.Header["Content-Type"])
	}
	if len(got.HTTPReq.HeaderLineLengths) != 0 || len(got.HTTPResp.HeaderLineLengths) != 0 {
		t.Errorf("identical duplicates should not set HeaderLineLengths, got req=%v resp=%v",
			got.HTTPReq.HeaderLineLengths, got.HTTPResp.HeaderLineLengths)
	}
	if logs.FilterLevelExact(zapcore.WarnLevel).Len() == 0 {
		t.Fatal("expected WARN logs for deduplicated legacy YAML headers")
	}
}

func TestGetTestCasesDistinctDuplicateHeadersPreservesWireLines(t *testing.T) {
	dir := t.TempDir()
	testsDir := filepath.Join(dir, "ts-dup-distinct", "tests")
	if err := os.MkdirAll(testsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	dupDistinctYAML := `version: api.keploy.io/v1beta1
kind: Http
name: test-1
spec:
  req:
    method: GET
    proto_major: 1
    proto_minor: 1
    url: http://localhost:8080/multi
    header:
      Host: localhost:8080
      X-Tag: first
      X-Tag: second
    body: ""
    timestamp: 2026-04-01T10:00:00Z
  resp:
    status_code: 200
    header:
      Set-Cookie: a=1; Path=/; Expires=Wed, 21 Oct 2015 07:28:00 GMT
      Set-Cookie: b=2; Path=/
    body: ok
    timestamp: 2026-04-01T10:00:01Z
`
	if err := os.WriteFile(filepath.Join(testsDir, "test-1.yaml"), []byte(dupDistinctYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	core, logs := observer.New(zapcore.WarnLevel)
	db := New(zap.New(core), dir)

	tcs, err := db.GetTestCases(context.Background(), "ts-dup-distinct")
	if err != nil {
		t.Fatalf("GetTestCases: %v", err)
	}
	if len(tcs) != 1 {
		t.Fatalf("got %d test cases, want 1", len(tcs))
	}
	got := tcs[0]

	reqWire := pkg.ToWireHTTPHeader(got.HTTPReq.Header, got.HTTPReq.HeaderLineLengths)
	if !reflect.DeepEqual(reqWire.Values("X-Tag"), []string{"first", "second"}) {
		t.Fatalf("req X-Tag wire lines = %v, want [first second]", reqWire.Values("X-Tag"))
	}
	respWire := pkg.ToWireHTTPHeader(got.HTTPResp.Header, got.HTTPResp.HeaderLineLengths)
	wantCookies := []string{
		"a=1; Path=/; Expires=Wed, 21 Oct 2015 07:28:00 GMT",
		"b=2; Path=/",
	}
	if !reflect.DeepEqual(respWire.Values("Set-Cookie"), wantCookies) {
		t.Fatalf("resp Set-Cookie wire lines = %v, want %v", respWire.Values("Set-Cookie"), wantCookies)
	}
	if logs.FilterLevelExact(zapcore.WarnLevel).Len() < 2 {
		t.Fatalf("expected WARN logs for both req and resp distinct duplicate headers, got %d", logs.Len())
	}

	// Re-encoding and decoding must preserve both wire lines cleanly without duplicates.
	encodedDoc, err := EncodeTestcase(*got, zap.NewNop())
	if err != nil {
		t.Fatalf("EncodeTestcase: %v", err)
	}
	raw, err := yaml.MarshalDoc(yaml.FormatYAML, encodedDoc)
	if err != nil {
		t.Fatalf("MarshalDoc: %v", err)
	}
	reparsed, err := yaml.UnmarshalDoc(yaml.FormatYAML, raw)
	if err != nil {
		t.Fatalf("UnmarshalDoc: %v", err)
	}
	roundTripped, err := Decode(reparsed, zap.NewNop())
	if err != nil {
		t.Fatalf("Decode round-trip: %v", err)
	}
	rtRespWire := pkg.ToWireHTTPHeader(roundTripped.HTTPResp.Header, roundTripped.HTTPResp.HeaderLineLengths)
	if !reflect.DeepEqual(rtRespWire.Values("Set-Cookie"), wantCookies) {
		t.Fatalf("round-tripped Set-Cookie wire lines = %v, want %v", rtRespWire.Values("Set-Cookie"), wantCookies)
	}
}

func TestGetTestCasesStillRejectsNonHeaderDuplicateKeys(t *testing.T) {
	dir := t.TempDir()
	testsDir := filepath.Join(dir, "ts-bad-dup", "tests")
	if err := os.MkdirAll(testsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	badDupYAML := `version: api.keploy.io/v1beta1
kind: Http
name: test-1
spec:
  req:
    method: GET
    method: POST
    proto_major: 1
    proto_minor: 1
    url: http://localhost:8080/bad
    header:
      Host: localhost:8080
    body: ""
    timestamp: 2026-04-01T10:00:00Z
  resp:
    status_code: 200
    header:
      Content-Type: text/plain
    body: ok
    timestamp: 2026-04-01T10:00:01Z
`
	if err := os.WriteFile(filepath.Join(testsDir, "test-1.yaml"), []byte(badDupYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	db := New(zap.NewNop(), dir)
	tcs, err := db.GetTestCases(context.Background(), "ts-bad-dup")
	if err == nil || len(tcs) != 0 {
		t.Fatalf("expected non-header duplicate key to fail decode, got tcs=%d err=%v", len(tcs), err)
	}
	var partial *models.PartialTestLoadError
	if !errors.As(err, &partial) || len(partial.Files) != 1 {
		t.Fatalf("expected PartialTestLoadError for bad non-header duplicate key, got %v", err)
	}
}
