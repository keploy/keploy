package proxy

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	hooksUtils "go.keploy.io/server/v3/pkg/agent/hooks/conn"
)

func TestMultipartCaptureBuffer_SpoolsToDiskAndCleansUp(t *testing.T) {
	// 1. Spools 20 MiB to disk with bounded RAM under default 256 MiB limit.
	buf := newMultipartCaptureBuffer(hooksUtils.DefaultMaxTestCaseAssetBytes + hooksUtils.MultipartCaptureFramingHeadroom)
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

	// 2. Exceeding finite limit marks OverMultipartLimit (NOT SpoolErr) and deletes spool file.
	small := newMultipartCaptureBuffer(1 << 20)
	defer small.Cleanup()
	for written := 0; written < 2<<20; written += len(chunk) {
		_, _ = small.Write(chunk)
	}
	if !small.Truncated() || small.IsSpooled() || !small.OverMultipartLimit() || small.SpoolErr() != nil {
		t.Fatalf("expected OverMultipartLimit & cleaned up buffer past limit, got truncated=%v spooled=%v overMP=%v spoolErr=%v",
			small.Truncated(), small.IsSpooled(), small.OverMultipartLimit(), small.SpoolErr())
	}

	// MultipartSpoolLimit.Why names KEPLOY_MAX_TESTCASE_ASSET_BYTES and 0=no limit, not "2.5 MiB".
	if why := hooksUtils.MultipartSpoolLimit.Why(); !strings.Contains(why, "KEPLOY_MAX_TESTCASE_ASSET_BYTES") || strings.Contains(why, "2.5 MiB") {
		t.Fatalf("MultipartSpoolLimit.Why() = %q, want KEPLOY_MAX_TESTCASE_ASSET_BYTES without 2.5 MiB", why)
	}

	// 3. Env var parsing and server-advertised cap (client can only lower on SaaS).
	t.Cleanup(func() { hooksUtils.SetServerMaxTestCaseAssetBytes(0, false) })
	t.Setenv("KEPLOY_MAX_TESTCASE_ASSET_BYTES", "0")
	if lim := multipartCaptureLimit(); lim != -1 {
		t.Fatalf("expected -1 (unlimited) for env=0 with no server cap, got %d", lim)
	}
	hooksUtils.SetServerMaxTestCaseAssetBytes(16<<20, true)
	wantSaaS := int64(16<<20) + hooksUtils.MultipartCaptureFramingHeadroom
	if lim := multipartCaptureLimit(); lim != wantSaaS {
		t.Fatalf("SaaS server 16 MiB with env=0 got %d, want %d (cannot raise past server cap)", lim, wantSaaS)
	}
	t.Setenv("KEPLOY_MAX_TESTCASE_ASSET_BYTES", "67108864")
	if lim := multipartCaptureLimit(); lim != wantSaaS {
		t.Fatalf("SaaS server 16 MiB with env=64MiB got %d, want %d", lim, wantSaaS)
	}
	t.Setenv("KEPLOY_MAX_TESTCASE_ASSET_BYTES", "8388608")
	if lim := multipartCaptureLimit(); lim != int64(8<<20)+hooksUtils.MultipartCaptureFramingHeadroom {
		t.Fatalf("SaaS server 16 MiB with env=8MiB got %d, want 8MiB+headroom", lim)
	}
	hooksUtils.SetServerMaxTestCaseAssetBytes(0, true)
	t.Setenv("KEPLOY_MAX_TESTCASE_ASSET_BYTES", "")
	if lim := multipartCaptureLimit(); lim != -1 {
		t.Fatalf("self-hosted server unlimited (0) with unset env got %d, want -1", lim)
	}
	hooksUtils.SetServerMaxTestCaseAssetBytes(0, false)
}

func TestMultipartCaptureBuffer_BoundedConcurrentSpoolsAndSpoolDir(t *testing.T) {
	// SpoolTempDir prefers KEPLOY_SPOOL_DIR, then SetSpoolDir, then TMPDIR, then $HOME/.keploy/spool.
	customDir := filepath.Join(t.TempDir(), "custom-spool")
	t.Setenv("KEPLOY_SPOOL_DIR", customDir)
	if got := hooksUtils.SpoolTempDir(); got != customDir {
		t.Fatalf("SpoolTempDir with KEPLOY_SPOOL_DIR = %q, want %q", got, customDir)
	}
	t.Setenv("KEPLOY_SPOOL_DIR", "")
	homeDir := t.TempDir()
	t.Setenv("TMPDIR", "")
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	wantHome := filepath.Join(homeDir, ".keploy", "spool")
	if got := hooksUtils.SpoolTempDir(); got != wantHome {
		t.Fatalf("SpoolTempDir with unset TMPDIR = %q, want %q (avoids tmpfs /tmp)", got, wantHome)
	}

	// Only maxConcurrentMultipartSpools may spill to disk simultaneously; excess gets SpoolErr (not OverMultipartLimit).
	bigChunk := make([]byte, multipartSpoolThresholdBytes+1024)
	active := make([]*captureBuffer, 0, maxConcurrentMultipartSpools)
	defer func() {
		for _, b := range active {
			b.Cleanup()
		}
	}()
	for i := 0; i < maxConcurrentMultipartSpools; i++ {
		b := newMultipartCaptureBuffer(10 << 20)
		_, _ = b.Write(bigChunk)
		if !b.IsSpooled() || b.Truncated() {
			t.Fatalf("spool %d failed unexpectedly: spooled=%v truncated=%v err=%v", i, b.IsSpooled(), b.Truncated(), b.SpoolErr())
		}
		active = append(active, b)
	}

	excess := newMultipartCaptureBuffer(10 << 20)
	defer excess.Cleanup()
	_, _ = excess.Write(bigChunk)
	if !excess.Truncated() || !errors.Is(excess.SpoolErr(), errMultipartSpoolBusy) || excess.OverMultipartLimit() {
		t.Fatalf("expected concurrent spool cap error, got truncated=%v overMP=%v spoolErr=%v",
			excess.Truncated(), excess.OverMultipartLimit(), excess.SpoolErr())
	}

	// Releasing one spool frees a slot immediately.
	active[0].Cleanup()
	afterRelease := newMultipartCaptureBuffer(10 << 20)
	defer afterRelease.Cleanup()
	_, _ = afterRelease.Write(bigChunk)
	if !afterRelease.IsSpooled() || afterRelease.Truncated() {
		t.Fatalf("expected spool to succeed after slot released, got spooled=%v truncated=%v err=%v",
			afterRelease.IsSpooled(), afterRelease.Truncated(), afterRelease.SpoolErr())
	}
}
