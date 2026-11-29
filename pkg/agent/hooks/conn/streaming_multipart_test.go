package conn

import (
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
	got := ExtractFormDataFromReader(zap.NewNop(), strings.NewReader(valid), `Multipart/Form-Data; boundary="mybound"; charset=utf-8`)
	if len(got) != 1 || got[0].Key != "a" || len(got[0].Values) != 1 || got[0].Values[0] != "val" {
		t.Fatalf("unexpected parts from valid mixed-case/quoted stream: %+v", got)
	}

	// 2. Truncated stream (missing closing boundary) must terminate immediately (never spin).
	truncated := "--mybound\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\nval"
	if parts := ExtractFormDataFromReader(zap.NewNop(), strings.NewReader(truncated), `multipart/form-data; boundary=mybound`); len(parts) != 0 {
		t.Fatalf("expected 0 parts from truncated stream, got %+v", parts)
	}

	// 3. Empty/corrupt body with valid boundary must return empty without looping.
	if parts := ExtractFormDataFromReader(zap.NewNop(), strings.NewReader(""), `multipart/form-data; boundary=xyz`); len(parts) != 0 {
		t.Fatalf("expected 0 parts from empty body, got %+v", parts)
	}
}
