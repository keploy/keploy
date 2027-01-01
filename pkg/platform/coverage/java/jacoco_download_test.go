package java

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestDownloadJaCoCoRefusesUnpinnedVersion(t *testing.T) {
	err := downloadAndExtractJaCoCoCli(context.Background(), zap.NewNop(), "9.9.9", makePrivateTestCacheDir(t))
	if err == nil {
		t.Fatal("an unpinned JaCoCo version was downloaded")
	}
}

func TestInstallJaCoCoCLIChecksThePinnedZip(t *testing.T) {
	jar := []byte("not a real cli, but not empty")
	body := zipBytes(t, jacocoCLIEntry, jar)
	sum := sha256.Sum256(body)
	dir := makePrivateTestCacheDir(t)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	err := installJaCoCoCLI(context.Background(), zap.NewNop(), srv.Client(), srv.URL, hex.EncodeToString(sum[:]), sha256Hex(jar), dir, int64(len(body)), int64(len(jar)))
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "jacococli.jar"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, jar) {
		t.Fatalf("extracted %q, want the jar from lib/jacococli.jar", got)
	}

	// A second member whose name climbs out of the archive is not the CLI.
	evil := zipBytes(t, "../jacococli.jar", []byte("escaped"))
	evilSum := sha256.Sum256(evil)
	evilDir := makePrivateTestCacheDir(t)
	evilSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(evil)
	}))
	defer evilSrv.Close()
	if err := installJaCoCoCLI(context.Background(), zap.NewNop(), evilSrv.Client(), evilSrv.URL, hex.EncodeToString(evilSum[:]), sha256Hex([]byte("escaped")), evilDir, int64(len(evil)), 1024); err == nil {
		t.Fatal("a zip whose only jacococli.jar climbs out of the archive was installed")
	}
	if _, err := os.Stat(filepath.Join(evilDir, "jacococli.jar")); !os.IsNotExist(err) {
		t.Fatalf("cli path after a rejected archive: %v", err)
	}
}

func TestInstallJaCoCoCLIRefusesABadChecksum(t *testing.T) {
	jar := []byte("cli")
	body := zipBytes(t, jacocoCLIEntry, jar)
	dir := makePrivateTestCacheDir(t)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	err := installJaCoCoCLI(context.Background(), zap.NewNop(), srv.Client(), srv.URL, "0000000000000000000000000000000000000000000000000000000000000000", sha256Hex(jar), dir, int64(len(body)), int64(len(jar)))
	if err == nil {
		t.Fatal("a zip with the wrong sha256 was extracted")
	}
	if _, statErr := os.Stat(filepath.Join(dir, "jacococli.jar")); !os.IsNotExist(statErr) {
		t.Fatalf("cli path after a bad checksum: %v", statErr)
	}
}

func TestInstallJaCoCoCLIKeepsAUsableCLIAtTheDestination(t *testing.T) {
	jar := []byte("fresh cli")
	body := zipBytes(t, jacocoCLIEntry, jar)
	sum := sha256.Sum256(body)
	dir := makePrivateTestCacheDir(t)
	cliPath := filepath.Join(dir, "jacococli.jar")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	// An empty leftover from a crashed install is replaced; a usable jar
	// already at the destination is never deleted before the new one lands.
	for _, existing := range [][]byte{nil, []byte("already installed")} {
		if err := os.WriteFile(cliPath, existing, 0o644); err != nil {
			t.Fatal(err)
		}
		err := installJaCoCoCLI(context.Background(), zap.NewNop(), srv.Client(), srv.URL, hex.EncodeToString(sum[:]), sha256Hex(jar), dir, int64(len(body)), int64(len(jar)))
		if err != nil {
			t.Fatalf("install over %d existing bytes: %v", len(existing), err)
		}
		got, readErr := os.ReadFile(cliPath)
		if readErr != nil {
			t.Fatalf("install over %d existing bytes left no CLI: %v", len(existing), readErr)
		}
		if len(got) == 0 {
			t.Fatalf("install over %d existing bytes left an empty CLI", len(existing))
		}
	}

	leftovers, err := filepath.Glob(filepath.Join(dir, ".jacococli-*.jar"))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("temporary files left behind: %v", leftovers)
	}
}

func TestInstallJaCoCoCLIRefusesADownloadPastTheZipCap(t *testing.T) {
	jar := []byte("cli")
	body := zipBytes(t, jacocoCLIEntry, jar)
	sum := sha256.Sum256(body)
	cap := int64(len(body)) - 1
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	// The body is a valid archive with the pinned digest; only the cap
	// stands between it and extraction, so this fails if the cap is gone.
	err := installJaCoCoCLI(context.Background(), zap.NewNop(), srv.Client(), srv.URL, hex.EncodeToString(sum[:]), sha256Hex(jar), makePrivateTestCacheDir(t), cap, int64(len(jar)))
	if err == nil {
		t.Fatal("a download past the zip cap was accepted")
	}
	if want := fmt.Sprintf("larger than %d bytes", cap); !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %q, want it to name the zip cap (%q)", err, want)
	}
}

func TestInstallJaCoCoCLIRefusesAnHTTPError(t *testing.T) {
	dir := makePrivateTestCacheDir(t)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusBadGateway)
	}))
	defer srv.Close()
	err := installJaCoCoCLI(context.Background(), zap.NewNop(), srv.Client(), srv.URL, jacocoZipSHA256, jacocoCliSHA256, dir, maxJacocoZipBytes, maxJacocoJarBytes)
	if err == nil {
		t.Fatal("a failed download was treated as a CLI")
	}
}

func TestInstallJaCoCoCLIRefusesATimeout(t *testing.T) {
	jar := []byte("cli")
	body := zipBytes(t, jacocoCLIEntry, jar)
	sum := sha256.Sum256(body)
	slow := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		_, _ = w.Write(body)
	}))
	defer slow.Close()
	client := slow.Client()
	client.Timeout = 50 * time.Millisecond

	// The body is a valid archive with the pinned digest; only the client
	// timeout stands between it and extraction, so this fails without it.
	err := installJaCoCoCLI(context.Background(), zap.NewNop(), client, slow.URL, hex.EncodeToString(sum[:]), sha256Hex(jar), makePrivateTestCacheDir(t), maxJacocoZipBytes, maxJacocoJarBytes)
	if err == nil {
		t.Fatal("a download that outlasted the client timeout was accepted")
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("error = %v, want a timeout", err)
	}
}

// A server that flushes headers and a few bytes, then goes silent,
// must fail on the stall bound — not hang until the caller's context
// (which carries no deadline) gives up.
func TestInstallJaCoCoCLIStalledBodyFails(t *testing.T) {
	jar := []byte("cli")
	body := zipBytes(t, jacocoCLIEntry, jar)
	sum := sha256.Sum256(body)

	orig := jacocoStallTimeout
	jacocoStallTimeout = 200 * time.Millisecond
	t.Cleanup(func() { jacocoStallTimeout = orig })

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		_, _ = w.Write(body[:4])
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done() // silent until the client gives up
	}))
	defer srv.Close()

	jarSum := sha256.Sum256(jar)
	start := time.Now()
	err := installJaCoCoCLI(context.Background(), zap.NewNop(), srv.Client(), srv.URL,
		hex.EncodeToString(sum[:]), hex.EncodeToString(jarSum[:]), t.TempDir(), int64(len(body)), int64(len(jar)))
	if err == nil || !strings.Contains(err.Error(), "stalled") {
		t.Fatalf("stalled body: err=%v, want a stall failure", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("stalled body took %s to fail, want prompt stall detection", elapsed)
	}
}

// A body that keeps making progress (each gap shorter than the stall
// bound, total longer than it) must still complete: the bound is on
// silence, not on overall duration.
func TestInstallJaCoCoCLIProgressingBodyCompletes(t *testing.T) {
	jar := []byte("cli")
	body := zipBytes(t, jacocoCLIEntry, jar)
	sum := sha256.Sum256(body)
	jarSum := sha256.Sum256(jar)

	orig := jacocoStallTimeout
	jacocoStallTimeout = 250 * time.Millisecond
	t.Cleanup(func() { jacocoStallTimeout = orig })

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := (len(body) + 4) / 5
		for i := 0; i < len(body); i += chunk {
			end := min(i+chunk, len(body))
			_, _ = w.Write(body[i:end])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			time.Sleep(120 * time.Millisecond)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	err := installJaCoCoCLI(context.Background(), zap.NewNop(), srv.Client(), srv.URL,
		hex.EncodeToString(sum[:]), hex.EncodeToString(jarSum[:]), dir, int64(len(body)), int64(len(jar)))
	if err != nil {
		t.Fatalf("progressing body: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "jacococli.jar"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, jar) {
		t.Fatalf("extracted %q, want the jar", got)
	}
}

func zipBytes(t *testing.T, name string, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	f, err := w.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
