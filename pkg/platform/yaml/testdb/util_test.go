package testdb

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"testing"
	"time"

	httpMatcher "go.keploy.io/server/v3/pkg/matcher/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

func httpTestCase() models.TestCase {
	return models.TestCase{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "test-1",
		HTTPReq: models.HTTPReq{Method: models.Method("GET"), URL: "http://example.com/users"},
		HTTPResp: models.HTTPResp{
			StatusCode: 200,
			Body:       `{"ok":true}`,
		},
		Noise: map[string][]string{},
	}
}

func grpcTestCase() models.TestCase {
	return models.TestCase{
		Version: models.GetVersion(),
		Kind:    models.GRPC_EXPORT,
		Name:    "test-1",
		Noise:   map[string][]string{},
	}
}

// TestSpecMetadataStaysAbsentWhenUnset pins byte-compatibility with existing
// files: a testcase with no description must encode a nil Metadata map,
// exactly as before the metadata map existed.
func TestSpecMetadataStaysAbsentWhenUnset(t *testing.T) {
	if md := specMetadata(models.TestCase{}); md != nil {
		t.Fatalf("expected nil metadata for unset fields, got %v", md)
	}
	if schema := buildHTTPSchema(httpTestCase(), zap.NewNop()); schema.Metadata != nil {
		t.Fatalf("unmarked http testcase must not grow a metadata map, got %v", schema.Metadata)
	}
	if spec := buildGrpcSpec(grpcTestCase()); spec.Metadata != nil {
		t.Fatalf("unmarked grpc testcase must not grow a metadata map, got %v", spec.Metadata)
	}
}

// TestDecodeIgnoresUnknownMetadataKeys pins the forward-compat contract: a
// reader at this version decodes files whose metadata carries keys it does not
// know without error, and an absent metadata map yields empty fields.
func TestDecodeIgnoresUnknownMetadataKeys(t *testing.T) {
	logger := zap.NewNop()

	doc, err := EncodeTestcase(httpTestCase(), logger)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	// Splice a metadata map with only unknown keys into the spec node, the way
	// a newer writer would.
	var raw map[string]interface{}
	if err := doc.Spec.Decode(&raw); err != nil {
		t.Fatalf("spec to map: %v", err)
	}
	raw["metadata"] = map[string]string{"some_future_key": "x"}
	var node yamlLib.Node
	if err := node.Encode(raw); err != nil {
		t.Fatalf("map to node: %v", err)
	}
	doc.Spec = node

	got, err := Decode(doc, logger)
	if err != nil {
		t.Fatalf("decode with unknown metadata keys must not fail: %v", err)
	}
	if got.Description != "" {
		t.Fatalf("unknown keys must not bleed into fields: %+v", got)
	}
}

// A test case whose body a block scalar cannot carry (tab-indented JSON, a
// body that opens with a line break) is encoded, and reads back exactly.
// Node.Encode wrote it as a block and failed to parse that back: the test
// case was not saved.
func TestEncodeTestcaseCarriesABodyABlockScalarCannot(t *testing.T) {
	for _, body := range []string{"\t{\n\t\"a\": 1\n}", "\n\thello", " a\nb"} {
		tc := httpTestCase()
		tc.HTTPReq.Body, tc.HTTPResp.Body = body, body
		doc, err := EncodeTestcase(tc, zap.NewNop())
		if err != nil {
			t.Fatalf("body %q: EncodeTestcase: %v", body, err)
		}
		out, err := yamlLib.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		var read yaml.NetworkTrafficDoc
		if err := yamlLib.Unmarshal(out, &read); err != nil {
			t.Fatalf("body %q: the test case does not load: %v\n%s", body, err, out)
		}
		back, err := Decode(&read, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		if back.HTTPReq.Body != body || back.HTTPResp.Body != body {
			t.Fatalf("read back request %q, response %q, want %q", back.HTTPReq.Body, back.HTTPResp.Body, body)
		}
	}
}

// A test case keeps the line lengths of a header that arrived on more than one
// wire line (models.HeaderLineLengths), whether its body is written as yaml.v3
// picks or double-quoted through yaml.EncodeQuoted: replay sends the request
// with those lines again, and a test case that reads back without them is sent
// with the header folded into one line.
func TestEncodeTestcaseKeepsRecordedHeaderLines(t *testing.T) {
	reqLines := models.HeaderLineLengths{"X-Forwarded-For": {8, 8}}
	respLines := models.HeaderLineLengths{"Set-Cookie": {5, 5}}
	for _, body := range []string{`{"id":7}`, "\t{\n\t\"a\": 1\n}"} {
		tc := httpTestCase()
		tc.HTTPReq.Header = map[string]string{"X-Forwarded-For": "10.0.0.1,10.0.0.2"}
		tc.HTTPReq.HeaderLineLengths = reqLines
		tc.HTTPReq.Body = body
		tc.HTTPResp.Header = map[string]string{"Set-Cookie": "a=1;x,b=2;y"}
		tc.HTTPResp.HeaderLineLengths = respLines
		doc, err := EncodeTestcase(tc, zap.NewNop())
		if err != nil {
			t.Fatalf("body %q: EncodeTestcase: %v", body, err)
		}
		out, err := yamlLib.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		var read yaml.NetworkTrafficDoc
		if err := yamlLib.Unmarshal(out, &read); err != nil {
			t.Fatalf("body %q: the test case does not load: %v\n%s", body, err, out)
		}
		back, err := Decode(&read, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(back.HTTPReq.HeaderLineLengths, reqLines) || !reflect.DeepEqual(back.HTTPResp.HeaderLineLengths, respLines) {
			t.Fatalf("body %q: read back request lines %v and response lines %v, want %v and %v:\n%s",
				body, back.HTTPReq.HeaderLineLengths, back.HTTPResp.HeaderLineLengths, reqLines, respLines, out)
		}
		if back.HTTPReq.Body != body {
			t.Fatalf("read back request body %q, want %q", back.HTTPReq.Body, body)
		}
	}
}

// timeShapedTestCase is a recorded GET /projects whose answer carries common
// time-shaped values: RFC 3339 instants (created_at and updated_at, as a
// database returns a timestamptz), a date alone (since), an epoch in
// nanoseconds within a day of now (seq), and the HTTP Date header. Nothing
// else in it is time-shaped.
func timeShapedTestCase(now time.Time) models.TestCase {
	tc := httpTestCase()
	tc.Name = "get-projects-1"
	tc.HTTPReq.URL = "http://localhost:8080/projects"
	tc.HTTPResp.Header = map[string]string{"Content-Type": "application/json", "Date": now.UTC().Format(http.TimeFormat)}
	tc.HTTPResp.Body = projectsBody(now.Add(-350*time.Millisecond), now, now.UnixNano())
	return tc
}

func projectsBody(created, updated time.Time, seq int64) string {
	return fmt.Sprintf(`[{"id":"b3dae852-82a0-49b7-b9db-123c79dcabd6","name":"Alpha Project","status":"completed","created_at":%q,"updated_at":%q,"since":"2024-01-02","seq":%d}]`,
		created.UTC().Format(time.RFC3339Nano), updated.UTC().Format(time.RFC3339Nano), seq)
}

// writeAndReadBack writes tc the way keploy writes a test case file, in the
// given format, and reads the file back the way a replay loads it.
func writeAndReadBack(t *testing.T, tc models.TestCase, format string) *models.TestCase {
	t.Helper()
	logger := zap.NewNop()
	switch format {
	case "yaml":
		doc, err := EncodeTestcase(tc, logger)
		if err != nil {
			t.Fatalf("EncodeTestcase: %v", err)
		}
		out, err := yamlLib.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		var read yaml.NetworkTrafficDoc
		if err := yamlLib.Unmarshal(out, &read); err != nil {
			t.Fatalf("the test case does not load: %v\n%s", err, out)
		}
		back, err := Decode(&read, logger)
		if err != nil {
			t.Fatal(err)
		}
		return back
	case "json":
		doc, err := EncodeTestcaseJSON(tc, logger)
		if err != nil {
			t.Fatalf("EncodeTestcaseJSON: %v", err)
		}
		out, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		var read yaml.NetworkTrafficDocJSON
		if err := json.Unmarshal(out, &read); err != nil {
			t.Fatalf("the test case does not load: %v\n%s", err, out)
		}
		back, err := DecodeJSON(&read, logger)
		if err != nil {
			t.Fatal(err)
		}
		return back
	}
	t.Fatalf("no format %q", format)
	return nil
}

// Case 37n: time-shaped HTTP response fields are auto-noised as today when the
// recording has no learned/existing entry for them (using exact header keys so
// "Date" never substring-matches lookalikes), while preserving any existing
// learned/user entry untouched across case and exact/substring spellings.
func TestTimeShapedNoiseAutoAddedWhenUnlearned(t *testing.T) {
	want := map[string][]string{
		"header.=date":    {},
		"body.created_at": {},
		"body.updated_at": {},
		"body.since":      {},
		"body.seq":        {},
	}
	for _, format := range []string{"yaml", "json"} {
		t.Run(format, func(t *testing.T) {
			tc := timeShapedTestCase(time.Now())
			back := writeAndReadBack(t, tc, format)
			if !reflect.DeepEqual(back.Noise, want) {
				t.Fatalf("noise = %v, want %v", back.Noise, want)
			}
			if len(tc.Noise) != 0 {
				t.Fatalf("encoding mutated caller's tc.Noise: %v", tc.Noise)
			}
		})
		t.Run(format+", preserves learned regex entry across case and exact header spellings", func(t *testing.T) {
			tc := timeShapedTestCase(time.Now())
			tc.Noise = map[string][]string{
				"body.Created_At": {`^2026-`},
				"header.date":     {`^Wed`},
			}
			back := writeAndReadBack(t, tc, format)
			if got := back.Noise["body.Created_At"]; len(got) != 1 || got[0] != `^2026-` {
				t.Fatalf("learned body entry overwritten: got %v, want [^2026-]", got)
			}
			if _, dup := back.Noise["body.created_at"]; dup {
				t.Fatalf("duplicate lowercased body.created_at added alongside body.Created_At: %v", back.Noise)
			}
			if got := back.Noise["header.date"]; len(got) != 1 || got[0] != `^Wed` {
				t.Fatalf("learned header entry overwritten: got %v, want [^Wed]", got)
			}
			if _, dup := back.Noise["header.=date"]; dup {
				t.Fatalf("header.=date added alongside existing header.date regex: %v", back.Noise)
			}
			if _, ok := back.Noise["body.updated_at"]; !ok {
				t.Fatalf("unlearned time field body.updated_at missing from noise: %v", back.Noise)
			}
		})
		t.Run(format+", omits top-level time key that would override nested regex or leak onto non-time nested key", func(t *testing.T) {
			now := time.Now().UTC()
			tc := models.TestCase{
				Version: models.GetVersion(),
				Kind:    models.HTTP,
				Name:    "no-global-override",
				HTTPReq: models.HTTPReq{Method: "GET", URL: "http://app/items"},
				HTTPResp: models.HTTPResp{
					StatusCode: 200,
					Timestamp:  now,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body: fmt.Sprintf(`{"createdAt":%q,"value":%q,"order":{"createdAt":%q,"value":"ok"},"meta":{"date":%q,"date_status":"active"}}`,
						now.Format(time.RFC3339), now.Format(time.RFC3339), now.Format(time.RFC3339), now.Format(time.RFC3339)),
				},
				Noise: map[string][]string{"body.order.createdAt": {`^2020-`}},
			}
			back := writeAndReadBack(t, tc, format)
			if _, leaked := back.Noise["body.createdAt"]; leaked {
				t.Fatalf("top-level body.createdAt would globally override body.order.createdAt regex: %v", back.Noise)
			}
			if _, leaked := back.Noise["body.value"]; leaked {
				t.Fatalf("top-level body.value would globally silence non-time order.value: %v", back.Noise)
			}
			if _, leaked := back.Noise["body.meta.date"]; leaked {
				t.Fatalf("dotted body.meta.date would substring-silence meta.date_status: %v", back.Noise)
			}
			if got := back.Noise["body.order.createdAt"]; len(got) != 1 || got[0] != `^2020-` {
				t.Fatalf("existing nested regex lost: %v", back.Noise)
			}
		})
		t.Run(format+", omits mixed-case sibling non-time collision and protected headers", func(t *testing.T) {
			now := time.Now().UTC()
			tc := models.TestCase{
				Version: models.GetVersion(),
				Kind:    models.HTTP,
				Name:    "mixed-case-and-protected",
				HTTPReq: models.HTTPReq{Method: "GET", URL: "http://app/items"},
				HTTPResp: models.HTTPResp{
					StatusCode: 200,
					Timestamp:  now,
					Header: map[string]string{
						"Content-Type":   "application/json",
						"Date":           now.Format(http.TimeFormat),
						"ETag":           now.Format(time.RFC3339),
						"X-Auth-Expires": now.Format(time.RFC3339),
					},
					Body: fmt.Sprintf(`{"createdAt":%q,"createdat":"not-a-time","meta":{"date":%q,"Date":"not-a-time"}}`,
						now.Format(time.RFC3339), now.Format(time.RFC3339)),
				},
			}
			back := writeAndReadBack(t, tc, format)
			for _, forbidden := range []string{"body.createdAt", "body.meta.date", "header.=etag", "header.=x-auth-expires"} {
				if _, exists := back.Noise[forbidden]; exists {
					t.Fatalf("forbidden write-time noise key %q persisted: %v", forbidden, back.Noise)
				}
			}
			if _, ok := back.Noise["header.=date"]; !ok {
				t.Fatalf("standard Date header missing from noise: %v", back.Noise)
			}
		})
	}
}

// Case 37n: time-shaped gRPC response fields are auto-noised when unlearned
// (with exact header keys), while user/learned noise entries (body.4,
// body.decoded_data.*, header.=*) are preserved verbatim.
func TestGrpcTimeShapedNoiseAutoAddedWhenUnlearned(t *testing.T) {
	now := time.Now()
	mk := func() models.TestCase {
		tc := grpcTestCase()
		tc.Noise = map[string][]string{"body.decoded_data.4": {"^x"}, "body.9": {"^v"}}
		tc.GrpcResp = models.GrpcResp{
			Headers:  models.GrpcHeaders{PseudoHeaders: map[string]string{":status": "200"}, OrdinaryHeaders: map[string]string{"content-type": "application/grpc"}},
			Trailers: models.GrpcHeaders{OrdinaryHeaders: map[string]string{"grpc-status": "0", "x-served-at": now.UTC().Format(time.RFC3339)}},
		}
		tc.GrpcResp.SetMessages([]models.GrpcLengthPrefixedMessage{{DecodedData: fmt.Sprintf("1: {\"o-1\"}\n4: {\n  1: %d\n  2: 7\n}\n9: {\"v1\"}", now.Unix())}})
		return tc
	}
	for _, format := range []string{"yaml", "json"} {
		t.Run(format, func(t *testing.T) {
			tc := mk()
			back := writeAndReadBack(t, tc, format)
			if len(back.Noise["body.decoded_data.4"]) != 1 || back.Noise["body.decoded_data.4"][0] != "^x" || len(back.Noise["body.9"]) != 1 || back.Noise["body.9"][0] != "^v" {
				t.Fatalf("learned/user gRPC entries overwritten: got %v", back.Noise)
			}
			if _, dup := back.Noise["body.4"]; dup {
				t.Fatalf("body.4 added alongside existing body.decoded_data.4 regex: %v", back.Noise)
			}
			if _, ok := back.Noise["header.=x-served-at"]; !ok {
				t.Fatalf("unlearned gRPC time trailer missing exact header key: got %v", back.Noise)
			}
		})
	}
}

// Case 37n: times in responses are ignored as today when the recording has no
// learned entry for them, while lookalike headers and non-time fields stay strict.
func TestTimeShapedFieldAutoAddedWhenUnlearned(t *testing.T) {
	now := time.Now()
	replayed := func(created time.Time) *models.HTTPResp {
		return &models.HTTPResp{
			StatusCode: 200,
			Header:     map[string]string{"Content-Type": "application/json", "Date": now.Add(62 * time.Second).UTC().Format(http.TimeFormat)},
			Body:       projectsBody(created, now, now.UnixNano()),
		}
	}
	same, changed := replayed(now.Add(-350*time.Millisecond)), replayed(now.Add(-2*time.Hour))
	match := func(t *testing.T, tc *models.TestCase, actual *models.HTTPResp) bool {
		t.Helper()
		pass, _ := httpMatcher.Match(tc, actual, nil, false, false, zap.NewNop(), false, httpMatcher.WithAutoHeaderNoise(true))
		return pass
	}
	for _, format := range []string{"yaml", "json"} {
		t.Run(format, func(t *testing.T) {
			tc := writeAndReadBack(t, timeShapedTestCase(now), format)
			if !match(t, tc, same) {
				t.Fatal("a replay that answered the recorded created_at (and a new Date) failed")
			}
			if !match(t, tc, changed) {
				t.Fatal("Case 37n: a changed unlearned time-shaped field must pass as today")
			}
		})
	}
}

// Case 37n: a test case with nil Noise map does not panic and gets time-shaped
// noise written without mutating tc.Noise.
func TestATestCaseWithNoNoiseMapIsWrittenWithItsTimeShapedNoise(t *testing.T) {
	want := map[string][]string{
		"header.=date":    {},
		"body.created_at": {},
		"body.updated_at": {},
		"body.since":      {},
		"body.seq":        {},
	}
	for _, format := range []string{"yaml", "json"} {
		t.Run(format, func(t *testing.T) {
			tc := timeShapedTestCase(time.Now())
			tc.Noise = nil
			var back *models.TestCase
			if p := panicOf(func() { back = writeAndReadBack(t, tc, format) }); p != nil {
				t.Fatalf("writing a test case that has no noise map panicked: %v", p)
			}
			if !reflect.DeepEqual(back.Noise, want) {
				t.Fatalf("noise = %v, want %v", back.Noise, want)
			}
		})
	}
}

// Case 37n R3 regression: a JSON object carrying an empty-string key whose
// value reads as a time alongside non-time sibling keys must NEVER emit bare
// "body" (which would silence the entire response body on replay), and a
// malformed exact header candidate ("header.=") is ignored.
func TestEmptyJSONKeyDoesNotEmitBareBodyNoise(t *testing.T) {
	now := time.Now().UTC()
	tc := &models.TestCase{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "empty-key-json",
		HTTPReq: models.HTTPReq{Method: "GET", URL: "http://localhost:8081/empty-key"},
		HTTPResp: models.HTTPResp{
			StatusCode: 200,
			Timestamp:  now,
			Header:     map[string]string{"Content-Type": "application/json"},
			Body:       fmt.Sprintf(`{"":%q,"status":"ok"}`, now.Format(time.RFC3339)),
		},
	}
	back := writeAndReadBack(t, *tc, "yaml")
	if _, hasBareBody := back.Noise["body"]; hasBareBody {
		t.Fatalf("JSON object with empty-string time key falsely emitted bare body noise: %v", back.Noise)
	}
	merged := mergeUnlearnedWriteTimeNoise(nil, []string{"header.=", "header.=\x00bad"}, nil, false)
	if len(merged) != 0 {
		t.Fatalf("malformed exact header candidates must be ignored, got %v", merged)
	}
}

// panicOf runs f and returns what it panicked with, or nil.
func panicOf(f func()) (p any) {
	defer func() { p = recover() }()
	f()
	return nil
}
