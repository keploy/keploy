package conn

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestCapture_StreamsLargeMultipartRequestBoundedRAM(t *testing.T) {
	const size20MiB = 20 << 20
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	ct := mw.FormDataContentType()

	wantHashCh := make(chan string, 1)
	go func() {
		defer func() { _ = pw.Close() }()
		_ = mw.WriteField("note", "streamed-20mb")
		part, err := mw.CreateFormFile("file", "payload-20mb.bin")
		if err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		chunk := make([]byte, 64*1024)
		for i := range chunk {
			chunk[i] = 'S'
		}
		h := sha256.New()
		rem := size20MiB
		for rem > 0 {
			n := len(chunk)
			if rem < n {
				n = rem
			}
			if _, err := part.Write(chunk[:n]); err != nil {
				_ = pw.CloseWithError(err)
				return
			}
			_, _ = h.Write(chunk[:n])
			rem -= n
		}
		_ = mw.Close()
		wantHashCh <- hex.EncodeToString(h.Sum(nil))
	}()

	req, err := http.NewRequest(http.MethodPost, "http://example.local/upload", pr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", ct)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
	}

	tcCh := make(chan *models.TestCase, 1)
	runtime.GC()
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)

	Capture(context.Background(), zap.NewNop(), tcCh, req, resp, time.Now(), time.Now(), models.IncomingOptions{}, false, false, 8080)

	runtime.ReadMemStats(&mAfter)
	wantSHA := <-wantHashCh

	select {
	case tc := <-tcCh:
		defer RemoveFormFiles(zap.NewNop(), tc.HTTPReq.Form)
		if len(tc.HTTPReq.Form) != 2 {
			t.Fatalf("expected 2 form fields, got %d", len(tc.HTTPReq.Form))
		}
		filePath := tc.HTTPReq.Form[1].Paths[0]
		f, err := os.Open(filePath)
		if err != nil {
			t.Fatalf("open extracted file %q: %v", filePath, err)
		}
		h := sha256.New()
		n, err := io.CopyBuffer(h, f, make([]byte, 64*1024))
		_ = f.Close()
		if err != nil || n != size20MiB || hex.EncodeToString(h.Sum(nil)) != wantSHA {
			t.Fatalf("extracted file mismatch: n=%d err=%v sha=%s want=%s", n, err, hex.EncodeToString(h.Sum(nil)), wantSHA)
		}
		if allocDelta := mAfter.TotalAlloc - mBefore.TotalAlloc; allocDelta > 10<<20 {
			t.Fatalf("Capture of 20 MiB multipart allocated %d bytes (> 10 MiB); expected streaming O(64 KiB)", allocDelta)
		}
	default:
		t.Fatal("expected captured TestCase on channel")
	}
}

func TestExtractFormDataFromReader_TruncatedAndQuotedMixedCaseBoundary(t *testing.T) {
	// 1. Valid mixed-case Content-Type with quoted boundary and trailing params extracts cleanly.
	valid := "--mybound\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\nval\r\n--mybound--\r\n"
	got, _ := ExtractFormDataFromReader(zap.NewNop(), strings.NewReader(valid), `Multipart/Form-Data; boundary="mybound"; charset=utf-8`, -1)
	if len(got) != 1 || got[0].Key != "a" || len(got[0].Values) != 1 || got[0].Values[0] != "val" {
		t.Fatalf("unexpected parts from valid mixed-case/quoted stream: %+v", got)
	}

	// 2. Truncated stream (missing closing boundary) must terminate immediately (never spin).
	truncated := "--mybound\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\nval"
	if parts, _ := ExtractFormDataFromReader(zap.NewNop(), strings.NewReader(truncated), `multipart/form-data; boundary=mybound`, -1); len(parts) != 0 {
		t.Fatalf("expected 0 parts from truncated stream, got %+v", parts)
	}

	// 3. Empty/corrupt body with valid boundary must return empty without looping.
	if parts, _ := ExtractFormDataFromReader(zap.NewNop(), strings.NewReader(""), `multipart/form-data; boundary=xyz`, -1); len(parts) != 0 {
		t.Fatalf("expected 0 parts from empty body, got %+v", parts)
	}
}

// A streamed multipart body's non-file parts are held in memory, as the test
// case's: together with the response they get the test case's budget,
// MaxTestCaseSize. An exchange over it is left out and counted, as any other
// over it is; never kept without the parts that did not fit (its replay would
// send a request the app was never sent), and never held past the budget.
func TestCapture_StreamedMultipartFieldsGetTheTestCaseBudget(t *testing.T) {
	mib := 1 << 20
	field := func(n int) string { return strings.Repeat("v", n) }
	type part struct {
		key, file, value string
	}
	for _, row := range []struct {
		name     string
		parts    []part
		resp     int
		recorded bool
	}{
		{"one field over the budget", []part{{key: "f", file: "a.bin", value: "file bytes"}, {key: "small", value: "s"}, {key: "big", value: field(MaxTestCaseSize + 1)}}, 16, false},
		{"fields over the budget together", []part{{key: "a", value: field(2 * mib)}, {key: "f", file: "b.bin", value: "x"}, {key: "b", value: field(2 * mib)}, {key: "c", value: field(2 * mib)}}, 16, false},
		{"fields and the response over it together", []part{{key: "a", value: field(3 * mib)}}, 3 * mib, false},
		{"fields at the budget with the response", []part{{key: "a", value: field(MaxTestCaseSize - 16 - 1)}, {key: "f", file: "c.bin", value: "y"}, {key: "b", value: "z"}}, 16, true},
	} {
		t.Run(row.name, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			for _, p := range row.parts {
				if p.file != "" {
					w, err := mw.CreateFormFile(p.key, p.file)
					if err != nil {
						t.Fatal(err)
					}
					_, _ = io.WriteString(w, p.value)
					continue
				}
				if err := mw.WriteField(p.key, p.value); err != nil {
					t.Fatal(err)
				}
			}
			_ = mw.Close()
			s := openOverSizeSession(t, zap.NewNop())
			read := &countingBodyReader{r: bytes.NewReader(body.Bytes())}
			req, err := http.NewRequest(http.MethodPost, "http://app.local/upload", io.NopCloser(read))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", mw.FormDataContentType())
			resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/plain"}}, Body: io.NopCloser(strings.NewReader(strings.Repeat("r", row.resp)))}
			tcs := make(chan *models.TestCase, 1)
			Capture(s.ctx, zap.NewNop(), tcs, req, resp, time.Now(), time.Now(), models.IncomingOptions{}, false, false, 8080)
			var tc *models.TestCase
			select {
			case tc = <-tcs:
			default:
			}
			if !row.recorded {
				if tc != nil {
					t.Fatalf("recorded with %d of the request's %d parts; want it left out", len(tc.HTTPReq.Form), len(row.parts))
				}
				if n := s.mgr.OverSizeLimitCount(); n != 1 {
					t.Fatalf("over-size count %d, want 1", n)
				}
				if left, _ := os.ReadDir(tmp); len(left) != 0 {
					t.Fatalf("left %d temp files behind", len(left))
				}
				if read.n > int64(MaxTestCaseSize)+int64(mib) && read.n < int64(body.Len()) {
					t.Fatalf("read %d bytes of a %d-byte body past the budget", read.n, body.Len())
				}
				return
			}
			if tc == nil {
				t.Fatalf("left out (over-size count %d); want it recorded", s.mgr.OverSizeLimitCount())
			}
			defer RemoveFormFiles(zap.NewNop(), tc.HTTPReq.Form)
			if len(tc.HTTPReq.Form) != len(row.parts) {
				t.Fatalf("recorded %d parts, want %d", len(tc.HTTPReq.Form), len(row.parts))
			}
			for i, p := range row.parts {
				f := tc.HTTPReq.Form[i]
				if p.file != "" {
					if len(f.Paths) != 1 {
						t.Fatalf("part %d: paths %v", i, f.Paths)
					}
					b, err := os.ReadFile(f.Paths[0])
					if err != nil || string(b) != p.value {
						t.Fatalf("part %d: file %q, %v", i, b, err)
					}
					continue
				}
				if len(f.Values) != 1 || f.Values[0] != p.value {
					t.Fatalf("part %d: value of %d bytes, want %d", i, len(strings.Join(f.Values, "")), len(p.value))
				}
			}
		})
	}
}
