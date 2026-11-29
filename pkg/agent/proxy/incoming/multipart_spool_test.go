package proxy

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"runtime"
	"testing"
)

func TestMultipartCaptureBuffer_SpoolsToDiskAndCleansUp(t *testing.T) {
	// 1. Spools 20 MiB to disk with bounded RAM under default 256 MiB limit.
	buf := newMultipartCaptureBuffer(defaultMultipartCaptureLimitBytes)
	defer buf.Cleanup()

	chunk := make([]byte, 64*1024)
	for i := range chunk {
		chunk[i] = 'P'
	}
	wantH := sha256.New()
	runtime.GC()
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)
	for written := 0; written < 20<<20; written += len(chunk) {
		if _, err := buf.Write(chunk); err != nil {
			t.Fatal(err)
		}
		_, _ = wantH.Write(chunk)
	}
	runtime.ReadMemStats(&mAfter)

	if buf.Truncated() || !buf.IsSpooled() {
		t.Fatalf("expected spooled non-truncated buffer, got truncated=%v spooled=%v", buf.Truncated(), buf.IsSpooled())
	}
	if allocDelta := mAfter.TotalAlloc - mBefore.TotalAlloc; allocDelta > 10<<20 {
		t.Fatalf("20 MiB multipart spool allocated %d bytes (> 10 MiB)", allocDelta)
	}
	spoolPath := buf.spoolPath
	rc, err := buf.TakeSpooledReader()
	if err != nil || rc == nil {
		t.Fatalf("TakeSpooledReader: rc=%v err=%v", rc, err)
	}
	gotH := sha256.New()
	n, err := io.CopyBuffer(gotH, rc, make([]byte, 64*1024))
	if err != nil || n != 20<<20 || hex.EncodeToString(gotH.Sum(nil)) != hex.EncodeToString(wantH.Sum(nil)) {
		t.Fatalf("spooled bytes mismatch: n=%d err=%v", n, err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(spoolPath); !os.IsNotExist(err) {
		t.Fatalf("expected spool file %s deleted on Close()", spoolPath)
	}

	// 2. Exceeding finite limit marks truncated and deletes spool file.
	small := newMultipartCaptureBuffer(1 << 20)
	defer small.Cleanup()
	for written := 0; written < 2<<20; written += len(chunk) {
		_, _ = small.Write(chunk)
	}
	if !small.Truncated() || small.IsSpooled() {
		t.Fatalf("expected truncated & cleaned up buffer past limit, got truncated=%v spooled=%v", small.Truncated(), small.IsSpooled())
	}

	// 3. Env var parsing: 0 -> unlimited (-1).
	t.Setenv("KEPLOY_MAX_TESTCASE_ASSET_BYTES", "0")
	if lim := multipartCaptureLimit(); lim != -1 {
		t.Fatalf("expected -1 (unlimited) for env=0, got %d", lim)
	}
}
