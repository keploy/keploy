package http

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"net"
	nethttp "net/http"
	"net/url"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/templates"
	"go.keploy.io/server/v3/pkg/variables"
	"go.uber.org/zap"
)

// sliceReaderConn implements net.Conn backed by a fixed byte slice, serving
// up to chunkSize bytes per Read and then io.EOF.
type sliceReaderConn struct {
	data      []byte
	off       int
	chunkSize int
}

func (c *sliceReaderConn) Read(p []byte) (int, error) {
	if c.off >= len(c.data) {
		return 0, io.EOF
	}
	n := len(c.data) - c.off
	if c.chunkSize > 0 && n > c.chunkSize {
		n = c.chunkSize
	}
	if n > len(p) {
		n = len(p)
	}
	copy(p[:n], c.data[c.off:c.off+n])
	c.off += n
	return n, nil
}

func (c *sliceReaderConn) Write(p []byte) (int, error)      { return len(p), nil }
func (c *sliceReaderConn) Close() error                     { return nil }
func (c *sliceReaderConn) LocalAddr() net.Addr              { return nil }
func (c *sliceReaderConn) RemoteAddr() net.Addr             { return nil }
func (c *sliceReaderConn) SetDeadline(time.Time) error      { return nil }
func (c *sliceReaderConn) SetReadDeadline(time.Time) error  { return nil }
func (c *sliceReaderConn) SetWriteDeadline(time.Time) error { return nil }

// TestContentLengthRequestReplayPrealloc64MiB verifies that reading a 64 MiB
// Content-Length request on replay preallocates once instead of slice-doubling
// 32 KiB -> 128 MiB garbage.
func TestContentLengthRequestReplayPrealloc64MiB(t *testing.T) {
	const bodySize = 64 << 20
	payload := bytes.Repeat([]byte("a"), bodySize)
	hdr := fmt.Appendf(nil, "POST /up HTTP/1.1\r\nHost: example.com\r\nContent-Length: %d\r\n\r\n", bodySize)

	h := &HTTP{Logger: zap.NewNop()}
	conn := &sliceReaderConn{data: payload, chunkSize: 32 << 10}
	finalReq := append([]byte(nil), hdr...)

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	if err := h.contentLengthRequest(context.Background(), &finalReq, conn, nil, bodySize); err != nil {
		t.Fatalf("contentLengthRequest failed: %v", err)
	}

	runtime.ReadMemStats(&after)
	totalAlloc := after.TotalAlloc - before.TotalAlloc

	if len(finalReq) != len(hdr)+bodySize {
		t.Fatalf("len(finalReq) = %d, want %d", len(finalReq), len(hdr)+bodySize)
	}
	if !bytes.Equal(finalReq[:len(hdr)], hdr) || finalReq[len(hdr)] != 'a' || finalReq[len(finalReq)-1] != 'a' {
		t.Fatal("finalReq content mismatch")
	}
	// Doubling after the first 1 MiB (capped at exact Content-Length) allocates
	// ~128 MiB total with exact final capacity (vs > 320 MiB from Go's 1.25x
	// append growth plus io.ReadAll's second full-body copy).
	if cap(finalReq) != len(finalReq) {
		t.Fatalf("cap(finalReq) = %d, want exact %d", cap(finalReq), len(finalReq))
	}
	const maxAlloc = 136 << 20
	if totalAlloc > maxAlloc {
		t.Fatalf("64 MiB contentLengthRequest TotalAlloc = %.2f MiB, want <= 136 MiB", float64(totalAlloc)/(1<<20))
	}
}

// TestContentLengthRequestStalledUploadDoesNotPrealloc64MiB verifies that a
// stalled replay upload claiming 64 MiB that delivers 1.1 MiB grows only by
// doubling past 1 MiB (~2 MiB capacity) and never preallocates 64 MiB.
func TestContentLengthRequestStalledUploadDoesNotPrealloc64MiB(t *testing.T) {
	const (
		claimedLen = 64 << 20
		sentLen    = (1 << 20) + (100 << 10) // 1.1 MiB
	)
	hdr := fmt.Appendf(nil, "POST /up HTTP/1.1\r\nHost: example.com\r\nContent-Length: %d\r\n\r\n", claimedLen)
	partial := bytes.Repeat([]byte("s"), sentLen)

	h := &HTTP{Logger: zap.NewNop()}
	conn := &sliceReaderConn{data: partial, chunkSize: 32 << 10}
	finalReq := append([]byte(nil), hdr...)

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	err := h.contentLengthRequest(context.Background(), &finalReq, conn, nil, claimedLen)
	if err != io.EOF {
		t.Fatalf("err = %v, want io.EOF", err)
	}

	runtime.ReadMemStats(&after)
	totalAlloc := after.TotalAlloc - before.TotalAlloc

	if len(finalReq) != len(hdr)+sentLen {
		t.Fatalf("len(finalReq) = %d, want %d", len(finalReq), len(hdr)+sentLen)
	}
	if cap(finalReq) > len(hdr)+(2<<20) {
		t.Fatalf("stalled 64 MiB upload held cap = %.2f MiB after 1.1 MiB, want <= 2 MiB",
			float64(cap(finalReq)-len(hdr))/(1<<20))
	}
	if totalAlloc > 8<<20 {
		t.Fatalf("stalled 64 MiB upload TotalAlloc = %.2f MiB after 1.1 MiB, want <= 8 MiB",
			float64(totalAlloc)/(1<<20))
	}
}

// bytesAndEOFConn returns data and io.EOF in the same Read call (like
// crypto/tls close_notify), exercising heldErrConn's split into (n, nil) +
// (0, io.EOF).
type bytesAndEOFConn struct {
	sliceReaderConn
	sent bool
}

func (c *bytesAndEOFConn) Read(p []byte) (int, error) {
	if c.sent {
		return 0, io.EOF
	}
	c.sent = true
	n := copy(p, c.data)
	return n, io.EOF
}

// TestContentLengthRequestBogusHeaderDoesNotOOM ensures a huge Content-Length
// header followed by immediate EOF or only a few bytes + EOF (including via
// heldErrConn) does not preallocate the claimed size.
func TestContentLengthRequestBogusHeaderDoesNotOOM(t *testing.T) {
	const claimedLen = 104_857_600 // 100 MiB
	hdr := fmt.Appendf(nil, "POST /up HTTP/1.1\r\nHost: example.com\r\nContent-Length: %d\r\n\r\n", claimedLen)

	cases := []struct {
		name     string
		makeConn func() net.Conn
		wantTail string
	}{
		{
			name:     "immediate_eof",
			makeConn: func() net.Conn { return &sliceReaderConn{} },
			wantTail: "",
		},
		{
			name:     "ten_bytes_then_eof_direct",
			makeConn: func() net.Conn { return &sliceReaderConn{data: []byte("0123456789"), chunkSize: 10} },
			wantTail: "0123456789",
		},
		{
			name: "ten_bytes_then_eof_via_heldErrConn",
			makeConn: func() net.Conn {
				return &heldErrConn{Conn: &sliceReaderConn{data: []byte("0123456789"), chunkSize: 10}}
			},
			wantTail: "0123456789",
		},
		{
			name: "ten_bytes_and_eof_same_read_via_heldErrConn",
			makeConn: func() net.Conn {
				return &heldErrConn{Conn: &bytesAndEOFConn{sliceReaderConn: sliceReaderConn{data: []byte("0123456789")}}}
			},
			wantTail: "0123456789",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &HTTP{Logger: zap.NewNop()}
			conn := tc.makeConn()
			finalReq := append([]byte(nil), hdr...)

			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)

			err := h.contentLengthRequest(context.Background(), &finalReq, conn, nil, claimedLen)
			if err != io.EOF {
				t.Fatalf("err = %v, want io.EOF", err)
			}

			runtime.ReadMemStats(&after)
			totalAlloc := after.TotalAlloc - before.TotalAlloc
			if totalAlloc >= 2<<20 {
				t.Fatalf("bogus 100 MiB Content-Length allocated %.2f MiB, want < 2 MiB", float64(totalAlloc)/(1<<20))
			}
			if got := string(finalReq[len(hdr):]); got != tc.wantTail {
				t.Fatalf("captured tail = %q, want %q", got, tc.wantTail)
			}
		})
	}
}

// TestExtractRequestBodyZeroCopyAndFallback verifies direct slicing of
// contiguous Content-Length bodies (zero allocations, capacity-capped) and
// fallback to io.ReadAll for chunked transfer encoding.
func TestExtractRequestBodyZeroCopyAndFallback(t *testing.T) {
	t.Run("content_length_zero_copy", func(t *testing.T) {
		body := bytes.Repeat([]byte("x"), 1<<20)
		reqBuf := fmt.Appendf(nil, "POST /up HTTP/1.1\r\nHost: example.com\r\nContent-Length: %d\r\n\r\n", len(body))
		reqBuf = append(reqBuf, body...)

		request, err := nethttp.ReadRequest(bufio.NewReader(bytes.NewReader(reqBuf)))
		if err != nil {
			t.Fatalf("ReadRequest: %v", err)
		}
		got, err := extractRequestBody(reqBuf, request)
		if err != nil {
			t.Fatalf("extractRequestBody: %v", err)
		}
		if !bytes.Equal(got, body) {
			t.Fatalf("body mismatch: len %d vs %d", len(got), len(body))
		}
		if unsafe.SliceData(got) != unsafe.SliceData(reqBuf[len(reqBuf)-len(body):]) {
			t.Fatal("expected extractRequestBody to slice reqBuf without copying")
		}
		if cap(got) != len(got) {
			t.Fatalf("expected capacity-capped slice: cap=%d len=%d", cap(got), len(got))
		}
	})

	t.Run("content_length_zero_empty", func(t *testing.T) {
		reqBuf := []byte("GET /ping HTTP/1.1\r\nHost: example.com\r\nContent-Length: 0\r\n\r\n")
		request, err := nethttp.ReadRequest(bufio.NewReader(bytes.NewReader(reqBuf)))
		if err != nil {
			t.Fatalf("ReadRequest: %v", err)
		}
		got, err := extractRequestBody(reqBuf, request)
		if err != nil {
			t.Fatalf("extractRequestBody: %v", err)
		}
		if got == nil || len(got) != 0 {
			t.Fatalf("expected empty non-nil slice, got %#v", got)
		}
	})

	t.Run("chunked_fallback", func(t *testing.T) {
		reqBuf := []byte("POST /up HTTP/1.1\r\nHost: example.com\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n6\r\n world\r\n0\r\n\r\n")
		request, err := nethttp.ReadRequest(bufio.NewReader(bytes.NewReader(reqBuf)))
		if err != nil {
			t.Fatalf("ReadRequest: %v", err)
		}
		got, err := extractRequestBody(reqBuf, request)
		if err != nil {
			t.Fatalf("extractRequestBody: %v", err)
		}
		if string(got) != "hello world" {
			t.Fatalf("chunked body = %q, want %q", string(got), "hello world")
		}
	})
}

// legacyFlattenJSONBytes is the pre-streaming json.Unmarshal + matcher.Flatten
// reference kept in tests to hold flattenJSONBytes to identical output.
func legacyFlattenJSONBytes(body []byte) map[string][]string {
	b := bytes.TrimSpace(body)
	if len(b) == 0 {
		return nil
	}
	var j any
	if err := json.Unmarshal(b, &j); err != nil {
		return nil
	}
	return matcher.Flatten(j)
}

// domHasCollidingDottedPaths reports whether any JSON object in j has two
// distinct keys whose matcher.Flatten paths collide (where Go map iteration
// order makes the legacy flatten winner nondeterministic).
func domHasCollidingDottedPaths(j any) bool {
	switch v := j.(type) {
	case map[string]any:
		seen := make(map[string]string, len(v))
		for k, child := range v {
			if domHasCollidingDottedPaths(child) {
				return true
			}
			nm := matcher.Flatten(child)
			for nk := range nm {
				fk := k
				if nk != "" {
					fk = fk + "." + nk
				}
				if prevK, dup := seen[fk]; dup && prevK != k {
					return true
				}
				seen[fk] = k
			}
		}
	case []any:
		for _, elem := range v {
			if domHasCollidingDottedPaths(elem) {
				return true
			}
		}
	}
	return false
}

// rawHasDupKeyWithDottedAncestor reports whether raw contains an object with a
// duplicate key alongside a dotted or empty key in the same or an ancestor
// object (the documented colliding-path-plus-empty-override edge case).
func rawHasDupKeyWithDottedAncestor(raw []byte) bool {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 {
		return false
	}
	dec := jsontext.NewDecoder(
		bytes.NewReader(b),
		jsontext.AllowInvalidUTF8(true),
		jsontext.AllowDuplicateNames(true),
	)
	var walk func(depth int, ancestorDotted bool) bool
	walk = func(depth int, ancestorDotted bool) bool {
		if depth > httpCorrJSONMaxDepth {
			return false
		}
		switch dec.PeekKind() {
		case '{':
			if _, err := dec.ReadToken(); err != nil {
				return false
			}
			seen := make(map[string]struct{}, 4)
			hasDup := false
			dotted := ancestorDotted
			for dec.PeekKind() != '}' {
				tok, err := dec.ReadToken()
				if err != nil || tok.Kind() != '"' {
					return false
				}
				k := tok.String()
				if k == "" || strings.IndexByte(k, '.') >= 0 {
					dotted = true
				}
				if _, ok := seen[k]; ok {
					hasDup = true
				} else {
					seen[k] = struct{}{}
				}
				if walk(depth+1, dotted) {
					return true
				}
			}
			if _, err := dec.ReadToken(); err != nil {
				return false
			}
			return hasDup && dotted
		case '[':
			if _, err := dec.ReadToken(); err != nil {
				return false
			}
			for dec.PeekKind() != ']' {
				if walk(depth+1, ancestorDotted) {
					return true
				}
			}
			if _, err := dec.ReadToken(); err != nil {
				return false
			}
			return false
		default:
			_, _ = dec.ReadToken()
			return false
		}
	}
	return walk(0, false)
}

// TestFlattenJSONBytesDifferential verifies streaming flattenJSONBytes against
// legacyFlattenJSONBytes across scalars, number formats (-0, 1.0, 1e3), BOM,
// depth 10,000 / 10,001, nested objects, arrays, duplicate keys, empty keys,
// escapes, invalid numbers, and trailing garbage.
func TestFlattenJSONBytesDifferential(t *testing.T) {
	depth10000 := strings.Repeat("[", 10000) + "1" + strings.Repeat("]", 10000)
	depth10001 := strings.Repeat("[", 10001) + "1" + strings.Repeat("]", 10001)

	cases := []struct {
		name      string
		doc       string
		wantNil   bool
		wantValue string // optional key "" or "n" sanity check when non-empty
	}{
		{name: "basic_types", doc: `{"a":1,"b":"two","c":true,"d":false,"e":null}`},
		{name: "nested_and_empties", doc: `{"a":{"b":[{"c":"x"},{"c":"y"}]},"empty":{},"arr":[]}`},
		{name: "dup_scalar", doc: `{"k":"first","k":"second"}`},
		{name: "dup_nested_obj", doc: `{"k":{"a":"old"},"k":{"b":"new"}}`},
		{name: "dup_empty_obj", doc: `{"k":{"a":"old"},"k":{}}`},
		{name: "dup_in_array", doc: `{"arr":[{"k":"keep"},{"k":"drop","k":"new"}]}`},
		{name: "empty_keys", doc: `{"a":{"":"v1"},"":{"b":"v2"},"c":{"":{"d":"v3"}},"":"v4"}`},
		{name: "dotted_same_val", doc: `{"a":{"b":"550e8400-e29b-41d4-a716-446655440000"},"a.b":"550e8400-e29b-41d4-a716-446655440000"}`},
		{name: "empty_dotted_same_val", doc: `{"":{"a":"v"},".a":"v"}`},
		{name: "dotted_empty_obj", doc: `{"a":{"b":"v1"},"a.b":{}}`},
		{name: "dotted_reverse_empty_obj", doc: `{"a.b":"v1","a":{"b":{}}}`},
		{name: "escapes", doc: `{"k\u0031":"val\n\t\"\\\u0041"}`},
		{name: "bare_string", doc: `"bare-string"`},
		{name: "bare_array", doc: `[1,2,3]`},
		{name: "bare_null", doc: `null`},
		{name: "neg_zero", doc: `{"n":-0}`, wantValue: "-0E+00"},
		{name: "bare_neg_zero", doc: `-0`, wantValue: "-0E+00"},
		{name: "float_one_dot_zero", doc: `{"n":1.0}`, wantValue: "1E+00"},
		{name: "sci_1e3", doc: `{"n":1e3}`, wantValue: "1E+03"},
		{name: "utf8_bom_refused", doc: "\xef\xbb\xbf{\"a\":1}", wantNil: true},
		{name: "depth_10000_accepted", doc: depth10000, wantValue: "1E+00"},
		{name: "depth_10001_refused", doc: depth10001, wantNil: true},
		{name: "overflow_1e500", doc: `{"big":1e500}`, wantNil: true},
		{name: "underflow_1e-500", doc: `{"tiny":1e-500}`},
		{name: "trailing_garbage", doc: `{"a":1} trailing`, wantNil: true},
		{name: "ndjson_trailing_token", doc: `{"a":1}{"b":2}`, wantNil: true},
		{name: "not_json", doc: `not json`, wantNil: true},
		{name: "empty", doc: ``, wantNil: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(tc.doc)
			want := legacyFlattenJSONBytes(raw)
			got := flattenJSONBytes(raw)
			if tc.wantNil && (got != nil || want != nil) {
				t.Fatalf("expected both nil, got=%#v want=%#v", got, want)
			}
			if !tc.wantNil && want == nil {
				t.Fatalf("expected accepted document, legacyFlattenJSONBytes returned nil")
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("mismatch:\n got  %#v\n want %#v", got, want)
			}
			if tc.wantValue != "" {
				vals := got["n"]
				if len(vals) == 0 {
					vals = got[""]
				}
				if len(vals) != 1 || vals[0] != tc.wantValue {
					t.Fatalf("got %#v, want scalar %q", got, tc.wantValue)
				}
			}
		})
	}
}

// FuzzFlattenJSONBytes compares streaming flattenJSONBytes against
// legacyFlattenJSONBytes on arbitrary inputs, skipping documents with
// colliding dotted paths where legacy map iteration order was random.
func FuzzFlattenJSONBytes(f *testing.F) {
	seeds := []string{
		`{"a":1,"b":"two","c":true,"d":false,"e":null}`,
		`{"n":-0,"f":1.0,"e":1e3,"u":1e-500}`,
		`{"a":{"b":[{"c":"x"},{"c":"y"}]},"empty":{},"arr":[]}`,
		`{"k":"first","k":"second"}`,
		`{"k":{"a":"old"},"k":{}}`,
		`{"a":{"":"v1"},"":{"b":"v2"}}`,
		`{"k\u0031":"val\n\t\"\\\u0041"}`,
		"\xef\xbb\xbf{\"a\":1}",
		`{"big":1e500}`,
		`{"a":1} trailing`,
		`[1,2,3]`,
		`"bare"`,
		`null`,
		`{"bad":"\xff\xfe","s":"\uD800"}`,
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		b := bytes.TrimSpace(data)
		var j any
		var want map[string][]string
		if len(b) > 0 && json.Unmarshal(b, &j) == nil {
			if domHasCollidingDottedPaths(j) || rawHasDupKeyWithDottedAncestor(b) {
				return
			}
			want = matcher.Flatten(j)
		}
		got := flattenJSONBytes(data)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("flattenJSONBytes(%q):\n got  %#v\n want %#v", data, got, want)
		}
	})
}

// TestFlattenJSONBytesCollidingDottedPaths verifies that colliding dotted and
// empty-key sibling paths in the same JSON object overwrite deterministically
// (last-seen wins), while array elements still append.
func TestFlattenJSONBytesCollidingDottedPaths(t *testing.T) {
	const u1 = "550e8400-e29b-41d4-a716-446655440000"
	cases := []struct {
		name string
		doc  string
		want map[string][]string
	}{
		{
			name: "same_value_dotted_collision_len1",
			doc:  `{"a":{"b":"` + u1 + `"},"a.b":"` + u1 + `"}`,
			want: map[string][]string{"a.b": {u1}},
		},
		{
			name: "empty_key_dotted_collision_len1",
			doc:  `{"":{"a":"v"},".a":"v"}`,
			want: map[string][]string{".a": {"v"}},
		},
		{
			name: "nested_overwritten_by_dotted_plain",
			doc:  `{"a":{"b":"` + u1 + `"},"a.b":"plain"}`,
			want: map[string][]string{"a.b": {"plain"}},
		},
		{
			name: "dotted_overwritten_by_nested_plain",
			doc:  `{"a.b":"` + u1 + `","a":{"b":"plain"}}`,
			want: map[string][]string{"a.b": {"plain"}},
		},
		{
			name: "dotted_overwritten_by_nested_number",
			doc:  `{"a.b":"` + u1 + `","a":{"b":123}}`,
			want: map[string][]string{"a.b": {"1.23E+02"}},
		},
		{
			name: "empty_key_overwritten_by_dot_prefix",
			doc:  `{"":{"a":"v1"},".a":"v2"}`,
			want: map[string][]string{".a": {"v2"}},
		},
		{
			name: "dot_prefix_overwritten_by_empty_key",
			doc:  `{".a":"v1","":{"a":"v2"}}`,
			want: map[string][]string{".a": {"v2"}},
		},
		{
			name: "ancestor_object_collision_across_depth",
			doc:  `{"x":{"a":{"b":"v1"}},"x.a":{"b":"v2"}}`,
			want: map[string][]string{"x.a.b": {"v2"}},
		},
		{
			name: "array_elements_append_while_object_sibling_overwrites",
			doc:  `{"arr":[{"a":{"b":"v1"}},{"a":{"b":"v2"},"a.b":"v3"}]}`,
			want: map[string][]string{"arr.a.b": {"v1", "v3"}},
		},
		{
			name: "outer_dotted_sibling_overwrites_array_of_objects",
			doc:  `{"a":[{"b":"v1"},{"b":"v2"}],"a.b":"v3"}`,
			want: map[string][]string{"a.b": {"v3"}},
		},
		{
			name: "dotted_array_sibling_overwrites_nested_array_and_appends_own",
			doc:  `{"a":{"b":["v1","v2"]},"a.b":["v3","v4"]}`,
			want: map[string][]string{"a.b": {"v3", "v4"}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := flattenJSONBytes([]byte(tc.doc))
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("doc %q:\n got  %#v\n want %#v", tc.doc, got, tc.want)
			}
		})
	}
}

// TestLiveViewFormLeafClonesBody verifies that form-bound values extracted via
// liveView / reqView.leaf do not alias input.body and stay intact if input.body
// is mutated afterward.
func TestLiveViewFormLeafClonesBody(t *testing.T) {
	body := []byte("token=plain_secret_token&other=123")
	u, err := url.Parse("http://example.com/submit")
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	inp := &req{
		method: "POST",
		url:    u,
		header: nethttp.Header{"Content-Type": []string{"application/x-www-form-urlencoded"}},
		body:   body,
	}

	lv := liveView(inp)
	place := variables.Place{
		Part: variables.PartBody,
		Path: []templates.PathSeg{{Key: "token"}},
	}
	h, ok := lv.leaf(place)
	if !ok {
		t.Fatal("expected form leaf to be found")
	}
	if h.value != "plain_secret_token" {
		t.Fatalf("leaf value = %q, want %q", h.value, "plain_secret_token")
	}

	bodyStart := uintptr(unsafe.Pointer(unsafe.SliceData(body)))
	bodyEnd := bodyStart + uintptr(len(body))
	valPtr := uintptr(unsafe.Pointer(unsafe.StringData(h.value)))
	if valPtr >= bodyStart && valPtr < bodyEnd {
		t.Fatalf("form leaf value aliases input.body backing array (valPtr=%#x inside [%#x, %#x))", valPtr, bodyStart, bodyEnd)
	}

	// Mutate input.body in place and verify the extracted value is unaffected.
	for i := range body {
		body[i] = 'X'
	}
	if h.value != "plain_secret_token" {
		t.Fatalf("leaf value mutated after input.body overwrite: got %q, want %q", h.value, "plain_secret_token")
	}
}

// TestZeroCopyReadOnlyGuard maps recorded and live body bytes into PROT_READ
// pages (on Unix) and runs every zero-copy HTTP matcher helper against them to
// guarantee none mutate read-only backing memory.
func TestZeroCopyReadOnlyGuard(t *testing.T) {
	raw := []byte(`{"id":"550e8400-e29b-41d4-a716-446655440000","name":"alice","n":1}`)
	roBytes := mapReadOnly(t, raw)
	roStr := unsafe.String(unsafe.SliceData(roBytes), len(roBytes))

	m := &models.Mock{
		Name: "m1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://example.com/items",
				Body:   roStr,
			},
			Correlations: []models.FieldCorrelation{{
				RequestPath:   "body.id",
				ResponsePaths: []string{"body.id"},
				RecordedValue: "550e8400-e29b-41d4-a716-446655440000",
				ValueClass:    "uuid",
			}},
		},
	}
	mUndecoded := &models.Mock{
		Name: "m2",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method:        models.Method("POST"),
				URL:           "http://example.com/bin",
				BodyUndecoded: true,
				BodyRaw:       models.BinaryBytes(roBytes),
			},
		},
	}

	h := &HTTP{Logger: zap.NewNop()}
	if got := h.byteEqualBody(roBytes, []*models.Mock{m}); got != m {
		t.Fatalf("byteEqualBody(Body) = %v, want m1", got)
	}
	if got := h.byteEqualBody(roBytes, []*models.Mock{mUndecoded}); got != mUndecoded {
		t.Fatalf("byteEqualBody(BodyRaw) = %v, want m2", got)
	}
	if ok, got := h.exactBodyMatchCtx(context.Background(), roBytes, []*models.Mock{m}, func(*models.Mock) bool { return true }); !ok || got != m {
		t.Fatalf("exactBodyMatchCtx = (%v, %v), want (true, m1)", ok, got)
	}
	u, _ := url.Parse("http://example.com/items")
	inp := &req{method: "POST", url: u, body: roBytes}
	p1, _, _ := h.exactBodyChunkForRedactionCtx(context.Background(), inp, nil, []*models.Mock{m}, func(*models.Mock) bool { return true })
	if len(p1) != 1 || p1[0] != m {
		t.Fatalf("exactBodyChunkForRedactionCtx = %v, want [m1]", p1)
	}
	if ok, err := h.bodyMatch(m, roBytes); err != nil || !ok {
		t.Fatalf("bodyMatch = (%v, %v), want (true, nil)", ok, err)
	}
	if n := recordedBytes([]*models.Mock{m, mUndecoded}, models.Method("POST")); n != int64(2*len(raw)) {
		t.Fatalf("recordedBytes = %d, want %d", n, 2*len(raw))
	}
	if ks := requestKeys(m); len(ks) != 1 {
		t.Fatalf("requestKeys(m) = %v, want 1 key", ks)
	}
	if ks := requestKeys(mUndecoded); len(ks) != 1 {
		t.Fatalf("requestKeys(mUndecoded) = %v, want 1 key", ks)
	}
	if ok, got, err := h.performFuzzyMatch(context.Background(), []*models.Mock{m}, roBytes); err != nil || !ok || got != m {
		t.Fatalf("performFuzzyMatch = (%v, %v, %v), want (true, m1, nil)", ok, got, err)
	}
	if hits := h.correlationMatches(roBytes, []*models.Mock{m}, true); len(hits) != 1 {
		t.Fatalf("correlationMatches = %d, want 1", len(hits))
	}
	if rb, ok := (httpNoiseAdapter{}).RecordedBody(m); !ok || !bytes.Equal(rb, raw) {
		t.Fatalf("httpNoiseAdapter.RecordedBody = (%d, %v)", len(rb), ok)
	}
	lv := liveView(inp)
	as := lv.asReq(inp)
	if unsafe.SliceData(as.body) != unsafe.SliceData(roBytes) {
		t.Fatal("expected unchanged liveView.asReq to reuse input.body without copying")
	}
}

// TestChunkedRequestReplayAndContentLengthRecord checks that chunkedRequest on
// replay frames split chunks/terminators cleanly and contentLengthRequest in
// record mode relays every byte to destConn.
func TestChunkedRequestReplayAndContentLengthRecord(t *testing.T) {
	h := &HTTP{Logger: zap.NewNop()}

	t.Run("chunked_replay_split_terminator", func(t *testing.T) {
		hdr := []byte("POST /chunked HTTP/1.1\r\nHost: example.com\r\nTransfer-Encoding: chunked\r\n\r\n")
		wireBody := []byte("5\r\nhello\r\n6\r\n world\r\n0\r\n\r\n")
		conn := &sliceReaderConn{data: wireBody, chunkSize: 3}
		finalReq := append([]byte(nil), hdr...)
		if err := h.chunkedRequest(context.Background(), &finalReq, conn, nil); err != nil {
			t.Fatalf("chunkedRequest failed: %v", err)
		}
		want := append(append([]byte(nil), hdr...), wireBody...)
		if !bytes.Equal(finalReq, want) {
			t.Fatalf("finalReq = %q, want %q", finalReq, want)
		}
	})

	t.Run("content_length_record_relays_to_dest", func(t *testing.T) {
		payload := bytes.Repeat([]byte("z"), 100*1024)
		clientConn := &sliceReaderConn{data: payload, chunkSize: 17 * 1024}
		var relayed bytes.Buffer
		destConn := &writeCaptureConn{dst: &relayed}
		finalReq := []byte("POST /rec HTTP/1.1\r\nHost: example.com\r\nContent-Length: 102400\r\n\r\n")
		hdrLen := len(finalReq)
		if err := h.contentLengthRequest(context.Background(), &finalReq, clientConn, destConn, len(payload)); err != nil {
			t.Fatalf("contentLengthRequest(record) failed: %v", err)
		}
		if !bytes.Equal(finalReq[hdrLen:], payload) {
			t.Fatal("recorded finalReq body mismatch")
		}
		if !bytes.Equal(relayed.Bytes(), payload) {
			t.Fatal("relayed destConn body mismatch")
		}
	})
}

type writeCaptureConn struct {
	sliceReaderConn
	dst *bytes.Buffer
}

func (c *writeCaptureConn) Write(p []byte) (int, error) {
	return c.dst.Write(p)
}

// TestExactBodyMissAndNonCorrelatedSkipLargeJSONParse ensures that a 16 MiB
// JSON miss against un-noised / non-correlated candidates skips DOM
// unmarshaling and full-body copies.
func TestExactBodyMissAndNonCorrelatedSkipLargeJSONParse(t *testing.T) {
	const size = 16 << 20
	var sb strings.Builder
	sb.Grow(size + 64)
	sb.WriteByte('[')
	for i := 0; sb.Len() < size; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `{"k":"v%07d","n":%d}`, i, i)
	}
	sb.WriteByte(']')
	recStr := sb.String()
	liveBytes := append([]byte(nil), recStr...)
	liveBytes[len(liveBytes)-3] = '9' // 1-byte diff near end

	m := &models.Mock{
		Name: "big",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://example.com/up",
				Body:   recStr,
			},
		},
	}
	h := &HTTP{Logger: zap.NewNop()}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	if ok, _ := h.exactBodyMatchCtx(context.Background(), liveBytes, []*models.Mock{m}, func(*models.Mock) bool { return true }); ok {
		t.Fatal("expected miss on 1-byte body diff")
	}
	if hits := h.correlationMatches(liveBytes, []*models.Mock{m}, true); len(hits) != 0 {
		t.Fatalf("expected 0 correlation hits, got %d", len(hits))
	}

	runtime.ReadMemStats(&after)
	runtime.KeepAlive(recStr)
	runtime.KeepAlive(liveBytes)

	totalAlloc := after.TotalAlloc - before.TotalAlloc
	if totalAlloc > 1<<20 {
		t.Fatalf("un-noised miss + non-correlated check allocated %.2f MiB, want < 1 MiB", float64(totalAlloc)/(1<<20))
	}
}

// TestFlattenJSONBytesFoldedScalarArraysAndCorrelationMatch verifies that
// flattenJSONBytes folds consecutive scalar array elements (200 objects x 1536
// floats) cleanly and correlationMatches matches + captures the live UUID.
func TestFlattenJSONBytesFoldedScalarArraysAndCorrelationMatch(t *testing.T) {
	const (
		recUUID  = "550e8400-e29b-41d4-a716-446655440000"
		liveUUID = "6ba7b810-9dad-11d1-80b4-00c04fd430c8"
		numObj   = 200
		dim      = 1536
	)
	recBody := buildABWeaviateBatchBody(recUUID, numObj, dim)
	liveBody := []byte(buildABWeaviateBatchBody(liveUUID, numObj, dim))

	flat := flattenJSONBytes(liveBody)
	if len(flat["requestId"]) != 1 || flat["requestId"][0] != liveUUID {
		t.Fatalf("requestId = %v, want [%s]", flat["requestId"], liveUUID)
	}
	if len(flat["objects.vector"]) != numObj*dim {
		t.Fatalf("len(objects.vector) = %d, want %d", len(flat["objects.vector"]), numObj*dim)
	}
	if len(flat["objects.class"]) != numObj {
		t.Fatalf("len(objects.class) = %d, want %d", len(flat["objects.class"]), numObj)
	}

	m := &models.Mock{
		Name: "weaviate-batch",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://weaviate.local/v1/batch/objects",
				Body:   recBody,
			},
			Correlations: []models.FieldCorrelation{{
				RequestPath:   "body.requestId",
				ResponsePaths: []string{"body.requestId"},
				RecordedValue: recUUID,
				ValueClass:    "uuid",
			}},
		},
	}
	h := &HTTP{Logger: zap.NewNop()}
	hits := h.correlationMatches(liveBody, []*models.Mock{m}, true)
	if len(hits) != 1 {
		t.Fatalf("correlationMatches returned %d hits, want 1", len(hits))
	}
	if hits[0].mock != m || hits[0].bindings["body.requestId"] != liveUUID {
		t.Fatalf("unexpected hit: mock=%v bindings=%v", hits[0].mock, hits[0].bindings)
	}

	// Verify a single-float mutation inside a folded vector rejects the match.
	mutated := bytes.Replace(liveBody, []byte(`"-0.500000"`), []byte(`"0.999999"`), 1)
	if bytes.Equal(mutated, liveBody) {
		mutated = bytes.Replace(liveBody, []byte(`-0.500000`), []byte(`0.999999`), 1)
	}
	if miss := h.correlationMatches(mutated, []*models.Mock{m}, true); len(miss) != 0 {
		t.Fatalf("expected 0 hits on mutated float vector, got %d", len(miss))
	}
}

// TestFlattenJSONBytesLazyCollisionBackfillAfterFoldedArray exercises lazy
// liveByPath backfill when a dotted or empty key appears after folded scalar
// arrays, nested objects, mixed arrays, and mid-frame compaction.
func TestFlattenJSONBytesLazyCollisionBackfillAfterFoldedArray(t *testing.T) {
	deterministic := []struct {
		name string
		doc  string
		want map[string][]string
	}{
		{
			name: "dotted_scalar_after_folded_array",
			doc:  `{"a":{"b":[1,2,3,4]},"a.b":"x"}`,
			want: map[string][]string{"a.b": {"x"}},
		},
		{
			name: "folded_array_after_dotted_scalar",
			doc:  `{"a.b":"x","a":{"b":[1,2,3,4]}}`,
			want: map[string][]string{"a.b": {"1E+00", "2E+00", "3E+00", "4E+00"}},
		},
		{
			name: "dotted_folded_array_after_nested_folded_array",
			doc:  `{"a":{"b":[1,2,3]},"a.b":[4,5,6]}`,
			want: map[string][]string{"a.b": {"4E+00", "5E+00", "6E+00"}},
		},
		{
			name: "nested_folded_array_after_dotted_folded_array",
			doc:  `{"a.b":[4,5,6],"a":{"b":[1,2,3]}}`,
			want: map[string][]string{"a.b": {"1E+00", "2E+00", "3E+00"}},
		},
		{
			name: "nested_object_overwritten_by_dotted_object_after_lazy_trigger",
			doc:  `{"x":{"a":{"b":[1,2,3]},"c":"keep"},"x.a":{"b":"overwritten"}}`,
			want: map[string][]string{"x.a.b": {"overwritten"}, "x.c": {"keep"}},
		},
		{
			name: "empty_key_dotted_after_folded_array",
			doc:  `{"":{"a":[1,2,3]},".a":"x"}`,
			want: map[string][]string{".a": {"x"}},
		},
		{
			name: "array_of_objects_late_dotted_preserves_prior_element",
			doc:  `{"arr":[{"a":{"b":[1,2,3]}},{"a":{"b":[4,5,6]},"a.b":"x"}]}`,
			want: map[string][]string{"arr.a.b": {"1E+00", "2E+00", "3E+00", "x"}},
		},
		{
			name: "outer_dotted_after_array_of_objects_with_folded_vectors",
			doc:  `{"a":[{"b":[1,2,3]},{"b":[4,5,6]}],"a.b":"z"}`,
			want: map[string][]string{"a.b": {"z"}},
		},
	}
	for _, tc := range deterministic {
		t.Run(tc.name, func(t *testing.T) {
			got := flattenJSONBytes([]byte(tc.doc))
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("doc %q:\n got  %#v\n want %#v", tc.doc, got, tc.want)
			}
		})
	}

	differential := []string{
		`{"m":[[1,2,3],[4,5,6]]}`,
		`{"m":[1,2,{"k":3},4,5]}`,
		`{"m":[1,{},2,[],3]}`,
		`{"arr":[{"v":[1,2,3]},{"v":[4,5,6]}],"solo":"ok"}`,
		`{"dup":[1,2,3],"keep":[7,8,9],"dup":[10,11]}`,
		`{"dup":[1,2,3],"dup":[4,5]}`,
		`{"a":[1,2,3],"b":"only","c":[4]}`,
	}
	for i, doc := range differential {
		var j any
		if err := json.Unmarshal([]byte(doc), &j); err != nil {
			t.Fatalf("unmarshal diff case %d: %v", i, err)
		}
		want := matcher.Flatten(j)
		got := flattenJSONBytes([]byte(doc))
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("diff case %d (%q):\n got  %#v\n want %#v", i, doc, got, want)
		}
	}

	// Compaction with >1024 dead folded arrays plus a late dotted key collision.
	var sb strings.Builder
	sb.WriteString(`{"a":{"b":[1,2,3]}`)
	for i := 0; i < 1200; i++ {
		fmt.Fprintf(&sb, `,"dup":[%d,%d,%d],"live%d":[%d,%d]`, i, i+1, i+2, i, i, i+10)
	}
	sb.WriteString(`,"dup":[99,100],"a.b":"final"}`)
	got := flattenJSONBytes([]byte(sb.String()))
	if !reflect.DeepEqual(got["a.b"], []string{"final"}) {
		t.Fatalf("a.b = %v, want [final]", got["a.b"])
	}
	if !reflect.DeepEqual(got["dup"], []string{"9.9E+01", "1E+02"}) {
		t.Fatalf("dup = %v, want [9.9E+01 1E+02]", got["dup"])
	}
	if !reflect.DeepEqual(got["live0"], []string{"0E+00", "1E+01"}) {
		t.Fatalf("live0 = %v, want [0E+00 1E+01]", got["live0"])
	}
	if !reflect.DeepEqual(got["live1199"], []string{"1.199E+03", "1.209E+03"}) {
		t.Fatalf("live1199 = %v, want [1.199E+03 1.209E+03]", got["live1199"])
	}
}

// TestExactBodyMatchLazyNoiseChecker ensures exactBodyMatchCtx stops scanning
// after the first valid NoiseChecker and builds subsequent checkers lazily so
// candidates after a match never compile regexes.
func TestExactBodyMatchLazyNoiseChecker(t *testing.T) {
	makeMock := func(name, body string, noise []string) *models.Mock {
		return &models.Mock{
			Name:  name,
			Kind:  models.HTTP,
			Noise: noise,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://example.com/items",
					Body:   body,
				},
			},
		}
	}

	const trailingCount = 1500
	trailing := make([]*models.Mock, trailingCount)
	for i := 0; i < trailingCount; i++ {
		trailing[i] = makeMock(
			fmt.Sprintf("tail-%d", i),
			`{"k":"other","v":"same"}`,
			[]string{fmt.Sprintf("^lazy_noise_never_compile_%d_[a-z]{3,8}_[0-9]+$", i)},
		)
	}

	h := &HTTP{Logger: zap.NewNop()}
	live := []byte(`{"k":"tok_9999","v":"same"}`)

	t.Run("first_candidate_matches_skips_trailing_regex_compile", func(t *testing.T) {
		first := makeMock("first", `{"k":"tok_0001","v":"same"}`, []string{`^tok_[0-9]+$`})
		candidates := append([]*models.Mock{first}, trailing...)

		// Warm the first candidate's regex in the cache.
		if ok, got := h.exactBodyMatchCtx(context.Background(), live, []*models.Mock{first}, func(*models.Mock) bool { return true }); !ok || got != first {
			t.Fatalf("warmup match = (%v, %v), want (true, first)", ok, got)
		}

		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)

		ok, got := h.exactBodyMatchCtx(context.Background(), live, candidates, func(*models.Mock) bool { return true })

		runtime.ReadMemStats(&after)
		if !ok || got != first {
			t.Fatalf("exactBodyMatchCtx = (%v, %v), want (true, first)", ok, got)
		}
		// Compiling 1500 unique trailing regexes allocates several MiB and
		// evicts the 1024-entry cache; lazy construction allocates a few KiB.
		if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 256<<10 {
			t.Fatalf("exactBodyMatchCtx allocated %.2f KiB with %d trailing candidates, want < 256 KiB",
				float64(alloc)/1024.0, trailingCount)
		}
	})

	t.Run("lazy_builds_subsequent_candidate_after_miss", func(t *testing.T) {
		noNoise := makeMock("no-noise", `{"k":"x","v":"miss"}`, nil)
		badNoise := makeMock("bad-noise", `{"k":"x","v":"miss"}`, []string{"[unclosed"})
		missNoise := makeMock("miss-noise", `{"k":"tok_0002","v":"different"}`, []string{`^tok_[0-9]+$`})
		hitNoise := makeMock("hit-noise", `{"k":"tok_0003","v":"same"}`, []string{`^tok_[0-9]+$`})

		candidates := append([]*models.Mock{noNoise, badNoise, missNoise, hitNoise}, trailing...)

		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)

		ok, got := h.exactBodyMatchCtx(context.Background(), live, candidates, func(*models.Mock) bool { return true })

		runtime.ReadMemStats(&after)
		if !ok || got != hitNoise {
			t.Fatalf("exactBodyMatchCtx = (%v, %v), want (true, hitNoise)", ok, got)
		}
		if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 256<<10 {
			t.Fatalf("exactBodyMatchCtx allocated %.2f KiB with %d trailing candidates, want < 256 KiB",
				float64(alloc)/1024.0, trailingCount)
		}
	})
}
