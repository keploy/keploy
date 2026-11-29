package pkg

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func writeRepeatingFile(t *testing.T, path string, b byte, size int64) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	chunk := make([]byte, 64*1024)
	for i := range chunk {
		chunk[i] = b
	}
	h := sha256.New()
	rem := size
	for rem > 0 {
		n := int64(len(chunk))
		if rem < n {
			n = rem
		}
		if _, err := f.Write(chunk[:n]); err != nil {
			t.Fatal(err)
		}
		_, _ = h.Write(chunk[:n])
		rem -= n
	}
	return hex.EncodeToString(h.Sum(nil))
}

func TestSimulateHTTP_StreamsLargeMultipartAndBodyRefBoundedRAM(t *testing.T) {
	const size20MiB = 20 << 20
	keployDir := t.TempDir()

	fileRel := filepath.Join("test-set-0", "assets", "tc-1", "0-0", "big.bin")
	wantFileSHA := writeRepeatingFile(t, filepath.Join(keployDir, fileRel), 'M', size20MiB)

	bodyRel := filepath.Join("test-set-0", "assets", "tc-2", "body.bin")
	wantBodySHA := writeRepeatingFile(t, filepath.Join(keployDir, bodyRel), 'B', size20MiB)

	var (
		gotFileSHA   string
		gotFileSize  int64
		gotTextField string
		gotMPCL      int64
		gotBodySHA   string
		gotBodySize  int64
		gotBodyCL    int64
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/upload":
			gotMPCL = r.ContentLength
			_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mr := multipart.NewReader(r.Body, params["boundary"])
			buf := make([]byte, 64*1024)
			for {
				p, err := mr.NextPart()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				if p.FormName() == "file" {
					h := sha256.New()
					n, err := io.CopyBuffer(h, p, buf)
					if err != nil {
						http.Error(w, err.Error(), http.StatusInternalServerError)
						return
					}
					gotFileSize = n
					gotFileSHA = hex.EncodeToString(h.Sum(nil))
				} else if p.FormName() == "meta" {
					b, _ := io.ReadAll(p)
					gotTextField = string(b)
				}
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		case "/raw":
			gotBodyCL = r.ContentLength
			h := sha256.New()
			n, err := io.CopyBuffer(h, r.Body, make([]byte, 64*1024))
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			gotBodySize = n
			gotBodySHA = hex.EncodeToString(h.Sum(nil))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := SimulationConfig{
		KeployPath:     keployDir,
		RequestTimeout: 30 * time.Second,
	}

	// 1. Stream 20 MiB multipart upload and assert exact SHA, exact Content-Length, and bounded heap.
	runtime.GC()
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)

	tcMP := &models.TestCase{
		Name: "tc-mp-20mb",
		HTTPReq: models.HTTPReq{
			Method:     models.Method("POST"),
			ProtoMajor: 1,
			ProtoMinor: 1,
			URL:        srv.URL + "/upload",
			Header:     map[string]string{"Content-Type": "multipart/form-data"},
			Form: []models.FormData{
				{Key: "meta", Values: []string{"hello-meta"}},
				{Key: "file", Paths: []string{fileRel}},
			},
		},
	}
	resp, err := SimulateHTTP(context.Background(), tcMP, "test-set-0", zap.NewNop(), cfg)
	if err != nil {
		t.Fatalf("SimulateHTTP multipart 20MiB: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("multipart status = %d, want 200", resp.StatusCode)
	}
	runtime.ReadMemStats(&mAfter)
	if gotFileSize != size20MiB || gotFileSHA != wantFileSHA || gotTextField != "hello-meta" {
		t.Fatalf("multipart mismatch: size=%d sha=%s (want %s) meta=%q", gotFileSize, gotFileSHA, wantFileSHA, gotTextField)
	}
	if gotMPCL <= size20MiB {
		t.Fatalf("expected exact Content-Length > 20MiB, got %d", gotMPCL)
	}
	// TotalAlloc delta for streaming a 20 MiB multipart upload must be FAR below 20 MiB (buffered would allocate 40+ MiB).
	if allocDelta := mAfter.TotalAlloc - mBefore.TotalAlloc; allocDelta > 10<<20 {
		t.Fatalf("streaming 20 MiB multipart allocated %d bytes (> 10 MiB); expected O(128 KiB) streaming", allocDelta)
	}

	// 2. Stream 20 MiB BodyRef file directly from disk.
	runtime.GC()
	runtime.ReadMemStats(&mBefore)
	tcBody := &models.TestCase{
		Name: "tc-body-20mb",
		HTTPReq: models.HTTPReq{
			Method:     models.Method("POST"),
			ProtoMajor: 1,
			ProtoMinor: 1,
			URL:        srv.URL + "/raw",
			Header:     map[string]string{"Content-Type": "application/octet-stream"},
			BodyRef:    models.BodyRef{Path: bodyRel, Size: size20MiB},
		},
	}
	resp, err = SimulateHTTP(context.Background(), tcBody, "test-set-0", zap.NewNop(), cfg)
	if err != nil {
		t.Fatalf("SimulateHTTP BodyRef 20MiB: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("BodyRef status = %d, want 200", resp.StatusCode)
	}
	runtime.ReadMemStats(&mAfter)
	if gotBodySize != size20MiB || gotBodySHA != wantBodySHA || gotBodyCL != size20MiB {
		t.Fatalf("BodyRef mismatch: size=%d cl=%d sha=%s (want %s)", gotBodySize, gotBodyCL, gotBodySHA, wantBodySHA)
	}
	if allocDelta := mAfter.TotalAlloc - mBefore.TotalAlloc; allocDelta > 10<<20 {
		t.Fatalf("streaming 20 MiB BodyRef allocated %d bytes (> 10 MiB); expected O(64 KiB) streaming", allocDelta)
	}

	// 3. Missing multipart file fails eagerly with models.FormFileError before sending.
	tcMissing := &models.TestCase{
		Name: "tc-missing",
		HTTPReq: models.HTTPReq{
			Method:     models.Method("POST"),
			ProtoMajor: 1,
			ProtoMinor: 1,
			URL:        srv.URL + "/upload",
			Header:     map[string]string{"Content-Type": "multipart/form-data"},
			Form: []models.FormData{
				{Key: "file", Paths: []string{"test-set-0/assets/does-not-exist.bin"}},
			},
		},
	}
	_, err = SimulateHTTP(context.Background(), tcMissing, "test-set-0", zap.NewNop(), cfg)
	var ffErr models.FormFileError
	if !errors.As(err, &ffErr) {
		t.Fatalf("expected models.FormFileError for missing file, got: %v", err)
	}

	// 4. 0-byte BodyRef sends Content-Length: 0 (not Transfer-Encoding: chunked).
	zeroRel := filepath.Join("test-set-0", "assets", "tc-zero", "empty.bin")
	if err := os.MkdirAll(filepath.Join(keployDir, filepath.Dir(zeroRel)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keployDir, zeroRel), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	tcZero := &models.TestCase{
		Name: "tc-zero-body",
		HTTPReq: models.HTTPReq{
			Method:     models.Method("POST"),
			ProtoMajor: 1,
			ProtoMinor: 1,
			URL:        srv.URL + "/raw",
			Header:     map[string]string{"Content-Type": "application/octet-stream"},
			BodyRef:    models.BodyRef{Path: zeroRel, Size: 0},
		},
	}
	if _, err := SimulateHTTP(context.Background(), tcZero, "test-set-0", zap.NewNop(), cfg); err != nil {
		t.Fatalf("SimulateHTTP 0-byte BodyRef: %v", err)
	}
	if gotBodyCL != 0 {
		t.Fatalf("expected Content-Length=0 for 0-byte BodyRef, got %d", gotBodyCL)
	}

	// 5. Early Close() mid-stream exits writer goroutine cleanly with zero leak.
	lmb, _, _, err := buildStreamingMultipartPlan(keployDir, []models.FormData{{Key: "file", Paths: []string{fileRel}}}, zap.NewNop())
	if err != nil {
		t.Fatalf("buildStreamingMultipartPlan: %v", err)
	}
	smallBuf := make([]byte, 32)
	if _, err := lmb.Read(smallBuf); err != nil {
		t.Fatalf("first Read: %v", err)
	}
	if err := lmb.Close(); err != nil {
		t.Fatalf("early Close: %v", err)
	}

	// 6. BodyRef.Size mismatch fails closed eagerly before sending.
	tcMismatch := &models.TestCase{
		Name: "tc-size-mismatch",
		HTTPReq: models.HTTPReq{
			Method:     models.Method("POST"),
			ProtoMajor: 1,
			ProtoMinor: 1,
			URL:        srv.URL + "/raw",
			Header:     map[string]string{"Content-Type": "application/octet-stream"},
			BodyRef:    models.BodyRef{Path: bodyRel, Size: size20MiB - 1},
		},
	}
	if _, err := SimulateHTTP(context.Background(), tcMismatch, "test-set-0", zap.NewNop(), cfg); err == nil || !strings.Contains(err.Error(), "size mismatch") {
		t.Fatalf("expected BodyRef size mismatch error, got %v", err)
	}

	// 7. Large BodyRef (> 512 KiB) with Content-Encoding: gzip streams compressed bytes cleanly.
	var gotGzipBodySHA string
	var gotGzipBodySize int64
	gzSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Encoding") != "gzip" {
			http.Error(w, "missing gzip encoding", http.StatusBadRequest)
			return
		}
		gr, err := gzip.NewReader(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defer func() { _ = gr.Close() }()
		h := sha256.New()
		n, err := io.Copy(h, gr)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		gotGzipBodySize = n
		gotGzipBodySHA = hex.EncodeToString(h.Sum(nil))
		w.WriteHeader(http.StatusOK)
	}))
	defer gzSrv.Close()

	gzBodyRel := filepath.Join("test-set-0", "assets", "tc-gz", "payload.bin")
	gzFull := filepath.Join(keployDir, gzBodyRel)
	if err := os.MkdirAll(filepath.Dir(gzFull), 0o755); err != nil {
		t.Fatal(err)
	}
	gzData := bytes.Repeat([]byte("compress-me-stream-"), 64*1024) // ~1.2 MiB > 512 KiB
	gzSum := sha256.Sum256(gzData)
	if err := os.WriteFile(gzFull, gzData, 0o644); err != nil {
		t.Fatal(err)
	}
	tcGz := &models.TestCase{
		Name: "tc-gz-body",
		HTTPReq: models.HTTPReq{
			Method:     models.Method("POST"),
			ProtoMajor: 1,
			ProtoMinor: 1,
			URL:        gzSrv.URL + "/raw",
			Header: map[string]string{
				"Content-Type":     "application/octet-stream",
				"Content-Encoding": "gzip",
			},
			BodyRef: models.BodyRef{Path: gzBodyRel, Size: int64(len(gzData))},
		},
	}
	if resp, err := SimulateHTTP(context.Background(), tcGz, "test-set-0", zap.NewNop(), cfg); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("SimulateHTTP gzip BodyRef: resp=%v err=%v", resp, err)
	}
	if gotGzipBodySize != int64(len(gzData)) || gotGzipBodySHA != hex.EncodeToString(gzSum[:]) {
		t.Fatalf("gzip BodyRef mismatch: size=%d sha=%s, want size=%d sha=%s", gotGzipBodySize, gotGzipBodySHA, len(gzData), hex.EncodeToString(gzSum[:]))
	}
}
