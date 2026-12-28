package conn

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/memoryguard"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/platform/yaml/testdb"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	yamlLib "gopkg.in/yaml.v3"
)

// trackCloser wraps a response body and records whether Close was called.
type trackCloser struct {
	io.Reader
	closed bool
}

func (tc *trackCloser) Close() error { tc.closed = true; return nil }

// gzipBomb returns a gzip stream that inflates to MaxTestCaseSize+1 bytes.
func gzipBomb(t *testing.T) []byte {
	t.Helper()
	data, err := pkg.Compress(zap.NewNop(), "gzip", make([]byte, MaxTestCaseSize+1))
	if err != nil {
		t.Fatalf("compress bomb: %v", err)
	}
	return data
}

// TestCapture_DecompressOverLimit pins the behavior when a body inflates
// past MaxTestCaseSize during capture (#3867): the exchange is dropped with
// the regular size-limit message (not a corrupt-stream error), no testcase
// is emitted, and resp.Body is closed even on the request-side early return.
func TestCapture_DecompressOverLimit(t *testing.T) {
	newCapture := func(t *testing.T, reqBody []byte, reqEncoding string, respBody []byte, respEncoding string) (*observer.ObservedLogs, *trackCloser, chan *models.TestCase) {
		t.Helper()
		core, logs := observer.New(zap.ErrorLevel)
		logger := zap.New(core)

		req, err := http.NewRequest(http.MethodPost, "http://localhost:8080/upload", bytes.NewReader(reqBody))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		if reqEncoding != "" {
			req.Header.Set("Content-Encoding", reqEncoding)
		}

		body := &trackCloser{Reader: bytes.NewReader(respBody)}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       body,
		}
		if respEncoding != "" {
			resp.Header.Set("Content-Encoding", respEncoding)
		}

		tcChan := make(chan *models.TestCase, 1)
		Capture(context.Background(), logger, tcChan, req, resp, time.Now(), time.Now(), models.IncomingOptions{}, true, false, 8080)
		return logs, body, tcChan
	}

	assertDropped := func(t *testing.T, logs *observer.ObservedLogs, body *trackCloser, tcChan chan *models.TestCase) {
		t.Helper()
		select {
		case tc := <-tcChan:
			t.Fatalf("expected capture to be dropped, got testcase %q", tc.Name)
		default:
		}
		if !body.closed {
			t.Error("resp.Body must be closed when capture returns early")
		}
		// Exactly ONE Error-level log — the size-limit drop. Anything else
		// (Capture's decode-failure messages, or Decompress's internal
		// "failed to read the ... compressed data") is the oversized body
		// being misreported as a corrupt stream.
		if n := logs.Len(); n != 1 {
			t.Errorf("want exactly 1 error log (the size-limit drop), got %d: %v", n, logs.All())
		}
		if n := logs.FilterMessageSnippet("exceeds 5MB limit").Len(); n != 1 {
			t.Errorf("want 1 size-limit log, got %d (all: %v)", n, logs.All())
		}
	}

	t.Run("RequestBody", func(t *testing.T) {
		logs, body, tcChan := newCapture(t, gzipBomb(t), "gzip", []byte("ok"), "")
		assertDropped(t, logs, body, tcChan)
	})

	t.Run("ResponseBody", func(t *testing.T) {
		logs, body, tcChan := newCapture(t, []byte("hi"), "", gzipBomb(t), "gzip")
		assertDropped(t, logs, body, tcChan)
	})
}

func TestIsFiltered_FilterPolicy(t *testing.T) {
	logger := zap.NewNop()

	tests := []struct {
		name     string
		filters  []models.Filter
		method   string
		path     string
		expected bool
	}{
		{
			name: "Only Exclude - Match",
			filters: []models.Filter{
				{
					BypassRule:   models.BypassRule{Path: "/health"},
					FilterPolicy: models.Exclude,
				},
			},
			method:   "GET",
			path:     "/health",
			expected: true,
		},
		{
			name: "Only Exclude - No Match",
			filters: []models.Filter{
				{
					BypassRule:   models.BypassRule{Path: "/health"},
					FilterPolicy: models.Exclude,
				},
			},
			method:   "GET",
			path:     "/api/data",
			expected: false,
		},
		{
			name: "Only Include - Match",
			filters: []models.Filter{
				{
					BypassRule:   models.BypassRule{Path: "/api/.*"},
					FilterPolicy: models.Include,
				},
			},
			method:   "GET",
			path:     "/api/users",
			expected: false, // NOT filtered
		},
		{
			name: "Only Include - No Match",
			filters: []models.Filter{
				{
					BypassRule:   models.BypassRule{Path: "/api/.*"},
					FilterPolicy: models.Include,
				},
			},
			method:   "GET",
			path:     "/health",
			expected: true, // Filtered because it's not in the whitelist
		},
		{
			name: "Mixed - Include Match and Exclude Match (Exclude Wins)",
			filters: []models.Filter{
				{
					BypassRule:   models.BypassRule{Path: "/api/.*"},
					FilterPolicy: models.Include,
				},
				{
					BypassRule:   models.BypassRule{Path: "/api/admin"},
					FilterPolicy: models.Exclude,
				},
			},
			method:   "GET",
			path:     "/api/admin",
			expected: true, // Filtered because Exclude takes priority
		},
		{
			name: "Mixed - Include Match and Exclude No Match",
			filters: []models.Filter{
				{
					BypassRule:   models.BypassRule{Path: "/api/.*"},
					FilterPolicy: models.Include,
				},
				{
					BypassRule:   models.BypassRule{Path: "/api/admin"},
					FilterPolicy: models.Exclude,
				},
			},
			method:   "GET",
			path:     "/api/users",
			expected: false, // Not filtered
		},
		{
			name: "Multiple Includes - One Matches",
			filters: []models.Filter{
				{
					BypassRule:   models.BypassRule{Path: "/api/v1/.*"},
					FilterPolicy: models.Include,
				},
				{
					BypassRule:   models.BypassRule{Path: "/api/v2/.*"},
					FilterPolicy: models.Include,
				},
			},
			method:   "GET",
			path:     "/api/v2/users",
			expected: false, // Not filtered
		},
		{
			name: "Backward Compatibility - Default to Exclude",
			filters: []models.Filter{
				{
					BypassRule: models.BypassRule{Path: "/health"},
					// FilterPolicy is missing (defaults to empty string, which is Exclude logic)
				},
			},
			method:   "GET",
			path:     "/health",
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, _ := http.NewRequest(tt.method, "http://localhost"+tt.path, nil)
			opts := models.IncomingOptions{
				Filters: tt.filters,
			}
			got := IsFiltered(logger, req, opts)
			if got != tt.expected {
				t.Errorf("IsFiltered() = %v, want %v", got, tt.expected)
			}
		})
	}
}

// TestCaptureGRPC_SchemaKeyStamping pins the GRPCCaptureHook contract: the
// hook's schemaKey return is stamped onto the kept test case (so the control
// plane can mark cross-pod duplicates), a duplicate verdict still drops the
// capture, and with no hook installed the schema key stays empty.
func TestCaptureGRPC_SchemaKeyStamping(t *testing.T) {
	origHook := GRPCCaptureHook
	defer func() { GRPCCaptureHook = origHook }()

	newStream := func() *pkg.HTTP2Stream {
		return &pkg.HTTP2Stream{
			GRPCReq:  &models.GrpcReq{},
			GRPCResp: &models.GrpcResp{},
		}
	}
	const key = "GRPC|/svc.Users/Get|0|11|22"

	t.Run("hook stamps schema key on kept test case", func(t *testing.T) {
		GRPCCaptureHook = func(_ *models.GrpcReq, _ *models.GrpcResp) (bool, string) {
			return false, key
		}
		tChan := make(chan *models.TestCase, 1)
		CaptureGRPC(context.Background(), zap.NewNop(), tChan, newStream(), 9090, false, false, models.IncomingOptions{})
		select {
		case tc := <-tChan:
			if tc.SchemaKey != key {
				t.Fatalf("SchemaKey = %q, want %q", tc.SchemaKey, key)
			}
		default:
			t.Fatal("expected a captured test case")
		}
	})

	t.Run("duplicate verdict drops the capture", func(t *testing.T) {
		GRPCCaptureHook = func(_ *models.GrpcReq, _ *models.GrpcResp) (bool, string) {
			return true, key
		}
		tChan := make(chan *models.TestCase, 1)
		CaptureGRPC(context.Background(), zap.NewNop(), tChan, newStream(), 9090, false, false, models.IncomingOptions{})
		if len(tChan) != 0 {
			t.Fatal("duplicate must not emit a test case")
		}
	})

	t.Run("nil hook leaves schema key empty", func(t *testing.T) {
		GRPCCaptureHook = nil
		tChan := make(chan *models.TestCase, 1)
		CaptureGRPC(context.Background(), zap.NewNop(), tChan, newStream(), 9090, false, false, models.IncomingOptions{})
		select {
		case tc := <-tChan:
			if tc.SchemaKey != "" {
				t.Fatalf("SchemaKey = %q, want empty with no hook", tc.SchemaKey)
			}
		default:
			t.Fatal("expected a captured test case")
		}
	})
}

// A request header that arrived on several lines is replayed on those lines,
// in their order — recorded, written to disk, read back and sent. Folding them
// into one comma-joined line is not the same request: an app that reads the
// first value of `X_tenant: acme` twice gets "acme", while
// `X_tenant: acme,acme` gets "acme,acme" and rejects it, as a production
// service's header validation did for every such recorded test.
//
// A single line that carries commas stays one line: splitting `Accept: a, b`
// into two lines breaks servers that map headers into a dict.
func TestARepeatedRequestHeaderReplaysOnItsRecordedLines(t *testing.T) {
	type seen struct{ tenant, accept, cookie []string }
	var (
		mu  sync.Mutex
		got seen
	)
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = seen{r.Header.Values("X_tenant"), r.Header.Values("Accept"), r.Header.Values("Cookie")}
		mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	}))
	defer app.Close()
	appURL, err := url.Parse(app.URL)
	if err != nil {
		t.Fatal(err)
	}
	var appPort uint16
	if _, err := fmt.Sscanf(appURL.Port(), "%d", &appPort); err != nil {
		t.Fatal(err)
	}

	// Lines as the wire carried them. The two Cookie values carry commas of
	// their own, which a length-free split could not put back.
	wire := "GET /v1/session HTTP/1.1\r\n" +
		"Host: " + appURL.Host + "\r\n" +
		"X_tenant: acme\r\n" +
		"Accept: a, b\r\n" +
		"Cookie: a=1,2\r\n" +
		"X_tenant: acme\r\n" +
		"Cookie: b=3\r\n\r\n"
	req, err := http.ReadRequest(bufio.NewReader(strings.NewReader(wire)))
	if err != nil {
		t.Fatal(err)
	}
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok"))}

	tcChan := make(chan *models.TestCase, 1)
	Capture(context.Background(), zap.NewNop(), tcChan, req, resp, time.Now(), time.Now(), models.IncomingOptions{}, false, false, appPort)
	var recorded *models.TestCase
	select {
	case recorded = <-tcChan:
	default:
		t.Fatal("Capture emitted no test case")
	}

	// The recording as the test file stores it, and as replay reads it back.
	doc, err := testdb.EncodeTestcase(*recorded, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	onDisk, err := yamlLib.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var readBack yaml.NetworkTrafficDoc
	if err := yamlLib.Unmarshal(onDisk, &readBack); err != nil {
		t.Fatal(err)
	}
	tc, err := testdb.Decode(&readBack, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}

	if _, err := pkg.SimulateHTTP(context.Background(), tc, "test-set-0", zap.NewNop(), pkg.SimulationConfig{APITimeout: 5}); err != nil {
		t.Fatalf("SimulateHTTP: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := seen{tenant: []string{"acme", "acme"}, accept: []string{"a, b"}, cookie: []string{"a=1,2", "b=3"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the app got X_tenant %q, Accept %q, Cookie %q; recorded %q, %q, %q\n%s",
			got.tenant, got.accept, got.cookie, want.tenant, want.accept, want.cookie, onDisk)
	}
}

// A recording with no header on more than one line is stored exactly as it
// always was: nothing new appears on disk for the common case.
func TestARecordingWithoutRepeatedHeadersGainsNothingOnDisk(t *testing.T) {
	req, err := http.ReadRequest(bufio.NewReader(strings.NewReader(
		"GET /v1/session HTTP/1.1\r\nHost: localhost:8080\r\nAccept: a, b\r\nX_tenant: acme\r\n\r\n")))
	if err != nil {
		t.Fatal(err)
	}
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Set-Cookie": {"a=1", "b=2"}}, Body: io.NopCloser(strings.NewReader("ok"))}
	tcChan := make(chan *models.TestCase, 1)
	Capture(context.Background(), zap.NewNop(), tcChan, req, resp, time.Now(), time.Now(), models.IncomingOptions{}, false, false, 8080)
	tc := <-tcChan
	doc, err := testdb.EncodeTestcase(*tc, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	onDisk, err := yamlLib.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	// The response is never re-sent, so its repeated Set-Cookie changes
	// nothing either: a test case's response is only compared.
	if bytes.Contains(onDisk, []byte("header_line_lengths")) {
		t.Errorf("a recording without a repeated request header stores something new:\n%s", onDisk)
	}
	if bytes.Contains(onDisk, []byte("raw_form_body")) {
		t.Errorf("a non-form recording stores raw_form_body:\n%s", onDisk)
	}
}

func TestExactFormCaptureSetsRawFormBodyAndParameterizedOmitsIt(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ct       string
		body     string
		wantFlag bool
	}{
		{"exact form CT", "application/x-www-form-urlencoded", "a=1%262&b=x+y", true},
		{"charset form CT", "application/x-www-form-urlencoded; charset=utf-8", "a=1%262&b=x+y", false},
		{"json CT", "application/json", `{"a":"1%262"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := fmt.Sprintf("POST /submit HTTP/1.1\r\nHost: localhost:8080\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n%s",
				tc.ct, len(tc.body), tc.body)
			req, err := http.ReadRequest(bufio.NewReader(strings.NewReader(raw)))
			if err != nil {
				t.Fatal(err)
			}
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok"))}
			tcChan := make(chan *models.TestCase, 1)
			Capture(context.Background(), zap.NewNop(), tcChan, req, resp, time.Now(), time.Now(), models.IncomingOptions{}, false, false, 8080)
			got := <-tcChan
			if got.HTTPReq.RawFormBody != tc.wantFlag {
				t.Fatalf("RawFormBody = %v; want %v", got.HTTPReq.RawFormBody, tc.wantFlag)
			}
			if got.HTTPReq.Body != tc.body {
				t.Fatalf("Body = %q; want %q", got.HTTPReq.Body, tc.body)
			}
			doc, err := testdb.EncodeTestcase(*got, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			onDisk, err := yamlLib.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			if hasKey := bytes.Contains(onDisk, []byte("raw_form_body")); hasKey != tc.wantFlag {
				t.Fatalf("YAML contains raw_form_body = %v; want %v:\n%s", hasKey, tc.wantFlag, onDisk)
			}
		})
	}
}

// A multipart file part is captured into a temp file of the capturing process
// (dsmon F19). Saved by that process (sidecar, local) the persister copies it
// from there, as it always has. Saved by another one -- the DaemonSet agent
// streams the test case as JSON to k8s-proxy's control plane, where that temp
// file does not exist -- the bytes ride the test case (InlineFormFiles). Either
// way the asset is written byte for byte, binary content included, and replay
// sends the file.
func TestAMultipartFileReachesReplayWhereverItsTestCaseIsPersisted(t *testing.T) {
	file := []byte{'P', 'K', 0x03, 0x04, 0xff, 0xfe, 0x00, 0x80, 0xc3, 0x28, '\n'} // not valid UTF-8
	type sent struct {
		fields, files, fileNames map[string]string
	}
	var got sent
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = sent{fields: map[string]string{}, files: map[string]string{}, fileNames: map[string]string{}}
		mr, err := r.MultipartReader()
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			data, err := io.ReadAll(part)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if part.FileName() != "" {
				got.files[part.FormName()] = string(data)
				got.fileNames[part.FormName()] = part.FileName()
				continue
			}
			got.fields[part.FormName()] = string(data)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	for _, remote := range []bool{false, true} {
		name := "persisted by the capturing process"
		if remote {
			name = "persisted by another process"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			if err := mw.WriteField("namespace", "ns"); err != nil {
				t.Fatal(err)
			}
			fw, err := mw.CreateFormFile("classes", "classes.zip")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fw.Write(file); err != nil {
				t.Fatal(err)
			}
			if err := mw.Close(); err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequest(http.MethodPost, srv.URL+"/dedup/bytecode", &body)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", mw.FormDataContentType())
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"status":"stored"}`))}
			tcChan := make(chan *models.TestCase, 1)
			// App port 0: replay sends the request to the recorded URL, srv.
			Capture(ctx, zap.NewNop(), tcChan, req, resp, time.Now(), time.Now(), models.IncomingOptions{}, false, false, 0)
			tc := <-tcChan

			var tempPath string
			for _, form := range tc.HTTPReq.Form {
				if form.Key == "classes" && len(form.Paths) == 1 {
					tempPath = form.Paths[0]
				}
			}
			if tempPath == "" {
				t.Fatalf("the capture left no temp file for the file part: %+v", tc.HTTPReq.Form)
			}
			t.Cleanup(func() { _ = os.Remove(tempPath) })

			if remote {
				InlineFormFiles(zap.NewNop(), tc)
				if _, err := os.Stat(tempPath); !os.IsNotExist(err) {
					t.Fatalf("temp file %s left behind after its bytes were inlined (stat err %v)", tempPath, err)
				}
				// What the DaemonSet stream carries to the control plane.
				payload, err := json.Marshal(tc)
				if err != nil {
					t.Fatal(err)
				}
				var streamed models.TestCase
				if err := json.Unmarshal(payload, &streamed); err != nil {
					t.Fatal(err)
				}
				tc = &streamed
			} else {
				// What the agent client does with each test case it reads
				// from its agent (capturedByAgent): the part's path is the
				// file the capture left it in. The test store copies a part
				// only from such a file.
				for i := range tc.HTTPReq.Form {
					tc.HTTPReq.Form[i].Captured = slices.Clone(tc.HTTPReq.Form[i].Paths)
				}
			}

			keployPath := t.TempDir()
			db := testdb.New(zap.NewNop(), keployPath)
			if err := db.InsertTestCase(ctx, tc, "test-set-0", false); err != nil {
				t.Fatalf("insert test case: %v", err)
			}
			stored, err := db.GetTestCases(ctx, "test-set-0")
			if err != nil || len(stored) != 1 {
				t.Fatalf("stored test cases = %d (err %v), want 1", len(stored), err)
			}
			var asset string
			for _, form := range stored[0].HTTPReq.Form {
				if form.Key == "classes" && len(form.Paths) == 1 {
					asset = form.Paths[0]
				}
			}
			if asset == "" {
				t.Fatalf("the stored test case has no file for the file part: %+v", stored[0].HTTPReq.Form)
			}
			onDisk, err := os.ReadFile(filepath.Join(keployPath, asset))
			if err != nil || !bytes.Equal(onDisk, file) {
				t.Fatalf("asset %s = %q (err %v), want %q", asset, onDisk, err, file)
			}

			got = sent{}
			replayed, err := pkg.SimulateHTTP(ctx, stored[0], "test-set-0", zap.NewNop(), pkg.SimulationConfig{APITimeout: 10, KeployPath: keployPath})
			if err != nil {
				t.Fatalf("replay: %v", err)
			}
			if replayed.StatusCode != http.StatusOK {
				t.Fatalf("replay status = %d, want 200", replayed.StatusCode)
			}
			if got.files["classes"] != string(file) || got.fileNames["classes"] != "classes.zip" || got.fields["namespace"] != "ns" {
				t.Fatalf("replay sent files %q (names %v), fields %v; want classes.zip = %q and namespace = ns",
					got.files, got.fileNames, got.fields, file)
			}
		})
	}
}

// A part whose temp file is gone when its test case leaves for another process
// goes with no path, never the path of a file that process cannot read: a test
// store refuses an absolute path that comes with no contents, and would lose the
// whole test case for one part. It keeps the case, with that part's file lost,
// and the other part's bytes still ride it.
func TestAPartInlineFormFilesCannotReadGoesWithNoPath(t *testing.T) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for _, name := range []string{"gone.bin", "kept.bin"} {
		fw, err := mw.CreateFormFile("bundle", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write([]byte(name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	form := ExtractFormData(zap.NewNop(), body.Bytes(), mw.FormDataContentType())
	if len(form) != 2 || len(form[0].Paths) != 1 || len(form[1].Paths) != 1 {
		t.Fatalf("capture form = %+v, want two file parts with a temp file each", form)
	}
	gone, kept := form[0].Paths[0], form[1].Paths[0]
	t.Cleanup(func() { _ = os.Remove(gone); _ = os.Remove(kept) })
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	tc := &models.TestCase{
		Kind:          models.HTTP,
		HasBinaryFile: true,
		HTTPReq: models.HTTPReq{
			Method: http.MethodPost,
			URL:    "http://localhost:8080/upload",
			Header: map[string]string{"Content-Type": mw.FormDataContentType()},
			Form:   form,
		},
		HTTPResp: models.HTTPResp{StatusCode: http.StatusOK},
	}
	core, logs := observer.New(zap.ErrorLevel)
	InlineFormFiles(zap.New(core), tc)

	if f := tc.HTTPReq.Form[0]; len(f.Paths) != 1 || f.Paths[0] != "" || (len(f.FileContents) > 0 && f.FileContents[0] != nil) {
		t.Fatalf("gone part = %+v, want no path and no contents", f)
	}
	if f := tc.HTTPReq.Form[1]; len(f.Paths) != 1 || f.Paths[0] != "" || len(f.FileContents) != 1 || string(f.FileContents[0]) != "kept.bin" {
		t.Fatalf("kept part = %+v, want its bytes and no path", f)
	}
	wantPath := models.FormFilePathLogText(gone)
	if said := logs.FilterField(zap.String("path", wantPath)).All(); len(said) != 1 {
		t.Fatalf("logged %+v, want one line naming %s", logs.All(), wantPath)
	}

	// What the DaemonSet stream carries, persisted as k8s-proxy's control plane does.
	payload, err := json.Marshal(tc)
	if err != nil {
		t.Fatal(err)
	}
	var streamed models.TestCase
	if err := json.Unmarshal(payload, &streamed); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	keployPath := t.TempDir()
	db := testdb.New(zap.NewNop(), keployPath)
	if err := db.InsertTestCase(ctx, &streamed, "test-set-0", false); err != nil {
		t.Fatalf("insert test case: %v: a part with no file cost the whole test case", err)
	}
	stored, err := db.GetTestCases(ctx, "test-set-0")
	if err != nil || len(stored) != 1 {
		t.Fatalf("stored test cases = %d (err %v), want 1", len(stored), err)
	}
	if f := stored[0].HTTPReq.Form[0]; len(f.Paths) != 0 {
		t.Fatalf("stored gone part = %+v, want no file", f)
	}
	f := stored[0].HTTPReq.Form[1]
	if len(f.Paths) != 1 {
		t.Fatalf("stored kept part = %+v, want its file", f)
	}
	if onDisk, err := os.ReadFile(filepath.Join(keployPath, f.Paths[0])); err != nil || string(onDisk) != "kept.bin" {
		t.Fatalf("asset %s = %q (err %v), want kept.bin", f.Paths[0], onDisk, err)
	}
}

// While the memory guard has paused recording, a capture hook's skip closes
// the exchange's bodies and counts the request as not recorded, on the ingress
// connection its context names: a request that was in flight as the pause
// began is not recorded, and the recording says so. Recording running, it
// skips nothing and counts nothing.
func TestSkipUnderPressureClosesAndCountsOnTheIngressConnection(t *testing.T) {
	mgr := syncMock.New(zap.NewNop())
	ctx := syncMock.WithIngressConn(syncMock.NewContext(context.Background(), mgr), "10.0.0.1:5000 -> 127.0.0.1:8080")
	req := httptest.NewRequest(http.MethodPost, "/x", nil)
	reqBody := &trackCloser{Reader: strings.NewReader("in")}
	req.Body = reqBody
	respBody := &trackCloser{Reader: strings.NewReader("out")}
	resp := &http.Response{StatusCode: http.StatusOK, Body: respBody}

	if SkipUnderPressure(ctx, req, resp) || reqBody.closed || respBody.closed || mgr.NotRecordedUnderPressure().Total != 0 {
		t.Fatal("recording running: skipped, closed a body or counted")
	}
	restore := memoryguard.SetRecordingPausedForTest(true)
	skipped := SkipUnderPressure(ctx, req, resp)
	restore()
	if !skipped || !reqBody.closed || !respBody.closed {
		t.Fatalf("recording paused: skipped %v, request body closed %v, response body closed %v; want all", skipped, reqBody.closed, respBody.closed)
	}
	got := mgr.NotRecordedUnderPressure()
	if got.Total != 1 || got.ByConn["10.0.0.1:5000 -> 127.0.0.1:8080"] != 1 {
		t.Fatalf("not recorded under pressure: %+v, want the request on its connection", got)
	}
}

// A gRPC call is left out for a pause of the memory guard when the guard has
// paused recording now, or had as the forwarder read the call's request, and
// each one left out is counted on the ingress connection its context names. A
// call whose request was read while recording was not paused is not, however
// close to a pause its request's time is: the gRPC ingress tees a
// connection's whole stream through a pause, and only the calls the pause took
// part in are its cost. A request read just after a pause, in the tick its
// span ended in, is not in it: on a clock as coarse as Windows' the request's
// time cannot tell, and the first call after every pause was left out.
func TestSkipGRPCUnderPressureDecidesByThePauseAsTheRequestWasRead(t *testing.T) {
	mgr := syncMock.New(zap.NewNop())
	ctx := syncMock.WithIngressConn(syncMock.NewContext(context.Background(), mgr), "10.0.0.1:5000 -> 127.0.0.1:50051")
	// A span that holds every instant: the request's time must not decide.
	mgr.SetMemoryPressure(true)
	defer mgr.SetMemoryPressure(false)

	for _, c := range []struct {
		what            string
		pausedAtRequest bool
		now             bool // the guard has paused recording now
		want            bool
	}{
		{what: "a request read while recording was not paused, its time in a span"},
		{what: "a request read during the pause, decided after it", pausedAtRequest: true, want: true},
		{what: "a request read after the pause, decided during the next", now: true, want: true},
		{what: "a request read during a pause, decided during it", pausedAtRequest: true, now: true, want: true},
	} {
		restore := memoryguard.SetRecordingPausedForTest(c.now)
		got := SkipGRPCUnderPressure(ctx, c.pausedAtRequest)
		restore()
		if got != c.want {
			t.Errorf("%s: left out %v, want %v", c.what, got, c.want)
		}
	}
	if got := mgr.NotRecordedUnderPressure(); got.Total != 3 || got.ByConn["10.0.0.1:5000 -> 127.0.0.1:50051"] != 3 {
		t.Fatalf("not recorded under pressure: %+v, want the three calls left out, on their connection", got)
	}
}

// A test case a capture built reaches the recording's queue, or, when its
// ingress's context ends first, is counted on the manager the context carries
// as one not handed on (syncMock NoteNotHandedOn): never a silent loss. The
// gRPC capture hands its test cases on the same way.
func TestATestCaseTheCaptureCannotHandOnIsCounted(t *testing.T) {
	mgr := syncMock.New(zap.NewNop())
	live := syncMock.NewContext(context.Background(), mgr)
	stopped, stop := context.WithCancel(live)
	stop()

	queue := make(chan *models.TestCase, 1)
	if !HandOn(live, queue, &models.TestCase{Name: "kept"}) || len(queue) != 1 || mgr.NotHandedOn() != 0 {
		t.Fatalf("a running ingress with room in the queue: queued %d, counted %d; want it queued, none counted", len(queue), mgr.NotHandedOn())
	}
	if HandOn(stopped, make(chan *models.TestCase), &models.TestCase{Name: "lost"}) || mgr.NotHandedOn() != 1 {
		t.Fatalf("a stopped ingress with no reader: counted %d, want the test case counted as not handed on", mgr.NotHandedOn())
	}

	stream := &pkg.HTTP2Stream{GRPCReq: &models.GrpcReq{}, GRPCResp: &models.GrpcResp{}}
	origHook := GRPCCaptureHook
	GRPCCaptureHook = nil
	defer func() { GRPCCaptureHook = origHook }()
	CaptureGRPC(stopped, zap.NewNop(), make(chan *models.TestCase), stream, 9090, false, false, models.IncomingOptions{})
	if mgr.NotHandedOn() != 2 {
		t.Fatalf("a gRPC call's test case its stopped ingress could not hand on: counted %d in all, want 2", mgr.NotHandedOn())
	}
}

// With --sync a gRPC call's test case is named as its mocks' mapping is
// (TestMockMapping.TestName), as an HTTP request's is (Capture): the recording
// joins a mapping to its test case by that name, so a test case named
// otherwise (by its Keploy-Test-Name header, which a call seldom has, so the
// recorder names it) is saved without the mocks its call made. The name comes
// off the manager the call's context carries, the one an HTTP request's name
// comes off, so the two never share a name in its window map, and the call's
// mocks resolve on that manager.
func TestASyncGRPCTestCaseIsNamedAsItsMocksMapping(t *testing.T) {
	mgr := syncMock.New(zap.NewNop())
	out := make(chan *models.Mock, 4)
	mgr.SetOutputChannel(out)
	maps := make(chan models.TestMockMapping, 4)
	mctx, mcancel := context.WithCancel(context.Background())
	defer mcancel()
	mgr.SetMappingChannel(mctx, maps)
	mgr.SetFirstRequestSignaled()
	old := time.Now().Add(-time.Minute)
	for i := 0; i < models.StartupMockTestCaseWindow; i++ {
		mgr.ResolveRange(old, old, "", true, false)
	}
	origHook := GRPCCaptureHook
	GRPCCaptureHook = nil
	defer func() { GRPCCaptureHook = origHook }()

	// An HTTP request's capture on this manager took the name before.
	httpID := mgr.NextTestID()
	start := time.Now().Add(-time.Second)
	mgr.AddMock(&models.Mock{Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: start.Add(time.Millisecond)},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true}})
	stream := &pkg.HTTP2Stream{GRPCReq: &models.GrpcReq{Timestamp: start}, GRPCResp: &models.GrpcResp{Timestamp: time.Now()}}
	queue := make(chan *models.TestCase, 1)
	CaptureGRPC(syncMock.NewContext(context.Background(), mgr), zap.NewNop(), queue, stream, 9090, true, true, models.IncomingOptions{})

	var tc *models.TestCase
	select {
	case tc = <-queue:
	default:
		t.Fatal("the gRPC call's test case was not handed on")
	}
	if want := fmt.Sprintf("test-%d", httpID+1); tc.Name != want {
		t.Fatalf("the gRPC call's test case is named %q, want %q: the next name on its context's manager, after the HTTP request's", tc.Name, want)
	}
	select {
	case m := <-maps:
		if m.TestName != tc.Name || len(m.MockIDs) != 1 {
			t.Fatalf("the call's mocks were mapped to %q (%d mocks), want its test case %q with its one mock", m.TestName, len(m.MockIDs), tc.Name)
		}
	case <-time.After(10 * time.Second): // only turns a hang into a failure
		t.Fatal("the call's mocks were not mapped on its context's manager")
	}
}

// A gRPC call is filtered as an HTTP request is (IsGrpcFiltered): a health
// probe the recording's filters exclude by User-Agent (as k8s-proxy's built-in
// probe exclusion does) or a call a user's rule excludes by path is no test
// case and never reaches the static deduper; any other call is captured.
func TestCaptureGRPC_IngressFilters(t *testing.T) {
	origHook := GRPCCaptureHook
	defer func() { GRPCCaptureHook = origHook }()

	call := func(path, userAgent string) *pkg.HTTP2Stream {
		return &pkg.HTTP2Stream{
			GRPCReq: &models.GrpcReq{Headers: models.GrpcHeaders{
				PseudoHeaders:   map[string]string{":path": path, ":authority": "orders.shop:50051", ":method": "POST"},
				OrdinaryHeaders: map[string]string{"user-agent": userAgent, "content-type": "application/grpc"},
			}},
			GRPCResp: &models.GrpcResp{},
		}
	}
	opts := models.IncomingOptions{Filters: []models.Filter{
		{Headers: map[string]string{"User-Agent": `^(kube-probe/|grpc[-_]health[-_]probe)`}, FilterPolicy: "exclude"},
		{BypassRule: models.BypassRule{Path: "^/internal\\.Admin/"}, FilterPolicy: "exclude"},
	}}

	cases := []struct {
		name, path, ua string
		kept           bool
	}{
		{"kubelet gRPC probe", "/grpc.health.v1.Health/Check", "kube-probe/1.31 grpc-go/1.65.0", false},
		{"grpc_health_probe exec probe", "/grpc.health.v1.Health/Check", "grpc_health_probe grpc-go/1.48.0", false},
		{"grpc-health-probe exec probe", "/grpc.health.v1.Health/Check", "grpc-health-probe grpc-go/1.79.3", false},
		{"path a user excluded", "/internal.Admin/Flush", "grpc-go/1.72.0", false},
		{"an app's own call", "/shop.Orders/GetOrder", "grpc-go/1.72.0", true},
		{"another service's health call", "/grpc.health.v1.Health/Check", "grpc-go/1.72.0", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			deduped := false
			GRPCCaptureHook = func(_ *models.GrpcReq, _ *models.GrpcResp) (bool, string) {
				deduped = true
				return false, ""
			}
			tChan := make(chan *models.TestCase, 1)
			CaptureGRPC(context.Background(), zap.NewNop(), tChan, call(c.path, c.ua), 50051, false, false, opts)
			if got := len(tChan) == 1; got != c.kept {
				t.Fatalf("captured = %v, want %v", got, c.kept)
			}
			if deduped != c.kept {
				t.Fatalf("static deduper saw the call: %v, want %v (a filtered call is never counted)", deduped, c.kept)
			}
		})
	}
}

// The gRPC recorders inflate a side's messages up to the test-case size
// limit (pkg.MaxGrpcInflateBytes, which this package cannot be imported by):
// the two are one limit.
func TestTheGRPCInflateBoundIsTheTestCaseSizeLimit(t *testing.T) {
	if pkg.MaxGrpcInflateBytes != MaxTestCaseSize {
		t.Fatalf("pkg.MaxGrpcInflateBytes %d, MaxTestCaseSize %d: want one limit", pkg.MaxGrpcInflateBytes, MaxTestCaseSize)
	}
}

// A streaming call's every message counts toward the test-case size limit,
// on both sides: only Body was counted, so a stream of many messages, each
// small, was captured at any size (keploy/enterprise#3692 review). A stream
// under the limit is captured. Mutation: count Body alone again.
func TestCaptureGRPC_CountsEveryMessageOfAStreamTowardTheLimit(t *testing.T) {
	origHook := GRPCCaptureHook
	defer func() { GRPCCaptureHook = origHook }()
	GRPCCaptureHook = nil
	chunk := strings.Repeat("a", MaxTestCaseSize/4+1)
	stream := func(n int) *pkg.HTTP2Stream {
		req, resp := &models.GrpcReq{}, &models.GrpcResp{}
		var msgs []models.GrpcLengthPrefixedMessage
		for range n {
			msgs = append(msgs, models.GrpcLengthPrefixedMessage{MessageLength: uint32(len(chunk)), DecodedData: chunk})
		}
		req.SetMessages(msgs[:1])
		resp.SetMessages(msgs)
		return &pkg.HTTP2Stream{GRPCReq: req, GRPCResp: resp}
	}
	tChan := make(chan *models.TestCase, 1)
	CaptureGRPC(context.Background(), zap.NewNop(), tChan, stream(4), 9090, false, false, models.IncomingOptions{})
	if len(tChan) != 0 {
		t.Fatal("a stream whose messages come to more than the test-case limit was captured")
	}
	CaptureGRPC(context.Background(), zap.NewNop(), tChan, stream(2), 9090, false, false, models.IncomingOptions{})
	if len(tChan) != 1 {
		t.Fatal("a stream under the test-case limit was not captured")
	}
}

func TestCaptureAndCaptureGRPCDoNotCountFilteredUnderPressure(t *testing.T) {
	mgr := syncMock.New(zap.NewNop())
	ctx := syncMock.WithIngressConn(syncMock.NewContext(context.Background(), mgr), "10.0.0.1:5000 -> 127.0.0.1:8080")
	restore := memoryguard.SetRecordingPausedForTest(true)
	defer restore()

	// 1. Filtered HTTP kubelet probe in Capture while paused: 0 pressure drops, bodies closed.
	httpOpts := models.IncomingOptions{
		Filters: []models.Filter{{
			Headers: map[string]string{"User-Agent": "^kube-probe/"},
		}},
	}
	req, err := http.NewRequest(http.MethodGet, "http://app.local/healthz", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", "kube-probe/1.28")
	reqBody := &trackCloser{Reader: strings.NewReader("in")}
	respBody := &trackCloser{Reader: strings.NewReader("ok")}
	req.Body = reqBody
	resp := &http.Response{StatusCode: http.StatusOK, Body: respBody}
	Capture(ctx, zap.NewNop(), make(chan *models.TestCase, 1), req, resp, time.Now(), time.Now().Add(time.Millisecond), httpOpts, false, false, 8080)
	if !reqBody.closed || !respBody.closed {
		t.Fatalf("filtered paused HTTP Capture did not close bodies: req=%v resp=%v", reqBody.closed, respBody.closed)
	}
	if got := mgr.NotRecordedUnderPressure().Total; got != 0 {
		t.Fatalf("filtered HTTP probe counted %d under pressure, want 0", got)
	}

	// 2. Filtered gRPC health check in CaptureGRPC while paused: 0 pressure drops.
	grpcOpts := models.IncomingOptions{
		Filters: []models.Filter{{
			BypassRule: models.BypassRule{Path: `^/grpc\.health\.v1\.Health/`},
		}},
	}
	healthStream := &pkg.HTTP2Stream{
		RequestPaused: true,
		GRPCReq: &models.GrpcReq{
			Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/grpc.health.v1.Health/Check"}},
		},
		GRPCResp: &models.GrpcResp{},
	}
	CaptureGRPC(ctx, zap.NewNop(), make(chan *models.TestCase, 1), healthStream, 9090, false, false, grpcOpts)
	if got := mgr.NotRecordedUnderPressure().Total; got != 0 {
		t.Fatalf("filtered gRPC health check counted %d under pressure, want 0", got)
	}

	// 3. Non-filtered gRPC call in CaptureGRPC while paused: counted once.
	bizStream := &pkg.HTTP2Stream{
		RequestPaused: true,
		GRPCReq: &models.GrpcReq{
			Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/orders.Service/Create"}},
		},
		GRPCResp: &models.GrpcResp{},
	}
	CaptureGRPC(ctx, zap.NewNop(), make(chan *models.TestCase, 1), bizStream, 9090, false, false, grpcOpts)
	if got := mgr.NotRecordedUnderPressure().Total; got != 1 {
		t.Fatalf("non-filtered gRPC call counted %d under pressure, want 1", got)
	}

	// 4. h2c-shaped HTTP request (Host only on req.Host, unset on Header["Host"])
	// matching an include Host rule while paused is NOT treated as filtered and
	// IS counted once under pressure.
	h2cOpts := models.IncomingOptions{
		Filters: []models.Filter{{
			Headers:      map[string]string{"Host": `^public\.app$`},
			FilterPolicy: models.Include,
		}},
	}
	h2cReq, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://public.app/orders", nil)
	if err != nil {
		t.Fatal(err)
	}
	h2cReq.Host = "public.app"
	h2cReq.Header.Del("Host")
	h2cReqBody := &trackCloser{Reader: strings.NewReader("in")}
	h2cRespBody := &trackCloser{Reader: strings.NewReader("ok")}
	h2cReq.Body = h2cReqBody
	h2cResp := &http.Response{StatusCode: http.StatusOK, Body: h2cRespBody}
	Capture(ctx, zap.NewNop(), make(chan *models.TestCase, 1), h2cReq, h2cResp, time.Now(), time.Now().Add(time.Millisecond), h2cOpts, false, false, 8080)
	if !h2cReqBody.closed || !h2cRespBody.closed {
		t.Fatalf("paused h2c Capture did not close bodies: req=%v resp=%v", h2cReqBody.closed, h2cRespBody.closed)
	}
	if got := mgr.NotRecordedUnderPressure().Total; got != 2 {
		t.Fatalf("included h2c request under pressure counted %d total, want 2", got)
	}
}

// failingBody is a body whose read fails.
type failingBody struct{}

func (failingBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (failingBody) Close() error             { return nil }

// Without --sync an exchange's calls are handed on as the app makes them, so
// each way Capture and CaptureGRPC leave one out past that tells its span. One
// saved, and one the recording's filters exclude, tell none.
func TestTheCaptureTellsTheSpanOfWhatItLeavesOut(t *testing.T) {
	origHook := GRPCCaptureHook
	GRPCCaptureHook = nil
	defer func() { GRPCCaptureHook = origHook }()
	start := time.Now()
	end := start.Add(20 * time.Millisecond)
	big := strings.Repeat("x", MaxTestCaseSize+1)
	excluded := models.IncomingOptions{Filters: []models.Filter{{BypassRule: models.BypassRule{Path: "/orders"}, FilterPolicy: models.Exclude}}}
	httpCase := func(ctx context.Context, queue chan *models.TestCase, body io.ReadCloser, end time.Time, opts models.IncomingOptions) {
		req := httptest.NewRequest(http.MethodGet, "http://app.local/orders", nil)
		Capture(ctx, zap.NewNop(), queue, req, &http.Response{StatusCode: 200, Header: http.Header{}, Body: body}, start, end, opts, false, false, 8080)
	}
	ok := func() io.ReadCloser { return io.NopCloser(strings.NewReader("ok")) }
	grpcCase := func(ctx context.Context, queue chan *models.TestCase, data string) {
		CaptureGRPC(ctx, zap.NewNop(), queue, &pkg.HTTP2Stream{
			GRPCReq:  &models.GrpcReq{Timestamp: start, Body: models.GrpcLengthPrefixedMessage{DecodedData: data}},
			GRPCResp: &models.GrpcResp{Timestamp: end},
		}, 9090, false, false, models.IncomingOptions{})
	}
	for _, tc := range []struct {
		name            string
		paused, stopped bool
		run             func(ctx context.Context, queue chan *models.TestCase)
		want            string
	}{
		{name: "saved", run: func(ctx context.Context, q chan *models.TestCase) {
			httpCase(ctx, q, ok(), end, models.IncomingOptions{})
		}},
		{name: "over the size limit", want: models.LeftOutOverSizeLimit, run: func(ctx context.Context, q chan *models.TestCase) {
			httpCase(ctx, q, io.NopCloser(strings.NewReader(big)), end, models.IncomingOptions{})
		}},
		{name: "excluded, over the size limit", run: func(ctx context.Context, q chan *models.TestCase) {
			httpCase(ctx, q, io.NopCloser(strings.NewReader(big)), end, excluded)
		}},
		{name: "unreadable answer", want: models.LeftOutUnreadable, run: func(ctx context.Context, q chan *models.TestCase) {
			httpCase(ctx, q, failingBody{}, end, models.IncomingOptions{})
		}},
		{name: "excluded, unreadable answer", run: func(ctx context.Context, q chan *models.TestCase) {
			httpCase(ctx, q, failingBody{}, end, excluded)
		}},
		{name: "answer dated before its request", want: models.LeftOutInvalidWindow, run: func(ctx context.Context, q chan *models.TestCase) {
			// Stamps with no monotonic reading, which would repair the order.
			req := httptest.NewRequest(http.MethodGet, "http://app.local/orders", nil)
			Capture(ctx, zap.NewNop(), q, req, &http.Response{StatusCode: 200, Header: http.Header{}, Body: ok()}, end.Round(0), start.Round(0), models.IncomingOptions{}, false, false, 8080)
		}},
		{name: "paused", paused: true, want: models.LeftOutMemoryPressure, run: func(ctx context.Context, q chan *models.TestCase) {
			httpCase(ctx, q, ok(), end, models.IncomingOptions{})
		}},
		{name: "ingress stopped", stopped: true, want: models.LeftOutNotHandedOn, run: func(ctx context.Context, q chan *models.TestCase) {
			httpCase(ctx, q, ok(), end, models.IncomingOptions{})
		}},
		{name: "gRPC saved", run: func(ctx context.Context, q chan *models.TestCase) { grpcCase(ctx, q, "ok") }},
		{name: "gRPC over the size limit", want: models.LeftOutOverSizeLimit, run: func(ctx context.Context, q chan *models.TestCase) { grpcCase(ctx, q, big) }},
		{name: "gRPC paused", paused: true, want: models.LeftOutMemoryPressure, run: func(ctx context.Context, q chan *models.TestCase) { grpcCase(ctx, q, "ok") }},
		{name: "gRPC ingress stopped", stopped: true, want: models.LeftOutNotHandedOn, run: func(ctx context.Context, q chan *models.TestCase) { grpcCase(ctx, q, "ok") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer memoryguard.SetRecordingPausedForTest(tc.paused)()
			mgr := syncMock.New(zap.NewNop())
			mgr.LeftOutWake() // a stream reads the queue
			ctx, stop := context.WithCancel(syncMock.NewContext(context.Background(), mgr))
			defer stop()
			queue := make(chan *models.TestCase, 1)
			if tc.stopped {
				stop()
				queue = make(chan *models.TestCase)
			}
			tc.run(ctx, queue)
			got := mgr.TakeLeftOut()
			if tc.want == "" {
				if len(got) != 0 {
					t.Fatalf("told %+v, want nothing", got)
				}
				return
			}
			if len(got) != 1 || got[0].Reason != tc.want {
				t.Fatalf("told %+v, want one %s", got, tc.want)
			}
			if len(queue) != 0 {
				t.Fatal("the exchange was recorded too")
			}
			if got[0].Start.After(start) || got[0].End.Before(end) {
				t.Fatalf("told [%v, %v], want it over [%v, %v]", got[0].Start, got[0].End, start, end)
			}
		})
	}
}
