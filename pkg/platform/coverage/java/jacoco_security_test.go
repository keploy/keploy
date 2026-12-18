package java

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"go.uber.org/zap"
)

type zipTestEntry struct {
	name string
	body []byte
	mode os.FileMode
}

func buildTestZip(t *testing.T, entries []zipTestEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, entry := range entries {
		hdr := &zip.FileHeader{
			Name:   entry.name,
			Method: zip.Deflate,
		}
		if entry.mode != 0 {
			hdr.SetMode(entry.mode)
		} else {
			hdr.SetMode(0o644)
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("failed to create zip header %q: %v", entry.name, err)
		}
		if _, err := w.Write(entry.body); err != nil {
			t.Fatalf("failed to write zip entry %q: %v", entry.name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("failed to close zip writer: %v", err)
	}
	return buf.Bytes()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func saveAndRestoreDownloadSeams(t *testing.T) {
	t.Helper()
	origBaseURL := jacocoDownloadBaseURL
	origZipSHA := jacocoExpectedZipSHA256
	origSHA := jacocoExpectedSHA256
	origClient := jacocoHTTPClient
	origMaxZip := jacocoMaxZipBytes
	origMaxJar := jacocoMaxJarBytes
	t.Cleanup(func() {
		jacocoDownloadBaseURL = origBaseURL
		jacocoExpectedZipSHA256 = origZipSHA
		jacocoExpectedSHA256 = origSHA
		jacocoHTTPClient = origClient
		jacocoMaxZipBytes = origMaxZip
		jacocoMaxJarBytes = origMaxJar
		setActiveJacocoCacheDir("", false)
	})
}

func makePrivateTestCacheDir(t *testing.T) string {
	t.Helper()
	parent := t.TempDir()
	if runtime.GOOS != "windows" {
		if err := os.Chmod(parent, 0o700); err != nil {
			t.Fatalf("failed to chmod parent temp dir: %v", err)
		}
	}
	dir := filepath.Join(parent, "jacoco")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("failed to create cache dir: %v", err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatalf("failed to chmod cache dir: %v", err)
		}
	}
	return dir
}

func assertNoFilesInDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("failed to read cache dir %s: %v", dir, err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("expected no files left in %s, found: %v", dir, names)
	}
}

func TestJaCoCoPinnedDefaults(t *testing.T) {
	if jacocoReleaseVersion != "0.8.16" {
		t.Fatalf("jacocoReleaseVersion = %q, want %q", jacocoReleaseVersion, "0.8.16")
	}
	const wantZipSHA = "a7b90535b30a7159dab62d8db0b276ed1f7bc73b7c2354d314503cd34b9c00ba"
	if jacocoZipSHA256 != wantZipSHA {
		t.Fatalf("jacocoZipSHA256 = %q, want %q", jacocoZipSHA256, wantZipSHA)
	}
	const wantCliSHA = "1f2a806225623fbd9f53d1ee0e42a6975323de0adebe01c12fc464ed147d756a"
	if jacocoCliSHA256 != wantCliSHA {
		t.Fatalf("jacocoCliSHA256 = %q, want %q", jacocoCliSHA256, wantCliSHA)
	}
	if !strings.HasPrefix(jacocoDownloadBaseURL, "https://") {
		t.Fatalf("jacocoDownloadBaseURL = %q, must use https://", jacocoDownloadBaseURL)
	}
}

func TestJaCoCoDownloadAndExtractHappyPathAndCacheReuse(t *testing.T) {
	saveAndRestoreDownloadSeams(t)

	jarBytes := []byte("PK\x03\x04test-jacoco-cli-jar-payload")
	zipBytes := buildTestZip(t, []zipTestEntry{
		{name: "README.txt", body: []byte("readme")},
		{name: "lib/jacocoagent.jar", body: []byte("agent")},
		{name: "lib/jacococli.jar", body: jarBytes},
	})

	var reqCount atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		if r.URL.Path != "/v"+jacocoReleaseVersion+"/jacoco-"+jacocoReleaseVersion+".zip" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(zipBytes)
	}))
	defer srv.Close()

	jacocoDownloadBaseURL = srv.URL
	jacocoHTTPClient = srv.Client()
	jacocoExpectedZipSHA256 = sha256Hex(zipBytes)
	jacocoExpectedSHA256 = sha256Hex(jarBytes)

	dir := makePrivateTestCacheDir(t)

	if err := downloadAndExtractJaCoCoCli(context.Background(), zap.NewNop(), jacocoReleaseVersion, dir); err != nil {
		t.Fatalf("first downloadAndExtractJaCoCoCli failed: %v", err)
	}
	if got := reqCount.Load(); got != 1 {
		t.Fatalf("download request count = %d, want 1", got)
	}

	cliPath := filepath.Join(dir, jacocoCliFileName)
	gotBytes, err := os.ReadFile(cliPath)
	if err != nil {
		t.Fatalf("failed to read installed jacococli.jar: %v", err)
	}
	if !bytes.Equal(gotBytes, jarBytes) {
		t.Fatalf("installed jacococli.jar bytes mismatch")
	}

	if runtime.GOOS != "windows" {
		fi, err := os.Lstat(cliPath)
		if err != nil {
			t.Fatalf("failed to lstat installed jacococli.jar: %v", err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("installed jacococli.jar mode = %04o, want 0600", fi.Mode().Perm())
		}
	}

	// Ensure no leftover staging temp files exist alongside jacococli.jar.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("failed to read cache dir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != jacocoCliFileName {
		t.Fatalf("unexpected entries in cache dir: %v", entries)
	}

	// Second call must reuse the verified cache without hitting the network.
	if err := downloadAndExtractJaCoCoCli(context.Background(), zap.NewNop(), jacocoReleaseVersion, dir); err != nil {
		t.Fatalf("second downloadAndExtractJaCoCoCli failed: %v", err)
	}
	if got := reqCount.Load(); got != 1 {
		t.Fatalf("expected cache reuse without network call, got %d requests", got)
	}
}

func TestJaCoCoDownloadRejectsInvalidResponsesAndArchives(t *testing.T) {
	jarBytes := []byte("PK\x03\x04valid-jar-bytes")
	validSHA := sha256Hex(jarBytes)
	validZip := buildTestZip(t, []zipTestEntry{
		{name: "lib/jacococli.jar", body: jarBytes},
	})
	validZipSHA := sha256Hex(validZip)

	t.Run("non-HTTPS URL refused", func(t *testing.T) {
		saveAndRestoreDownloadSeams(t)
		dir := makePrivateTestCacheDir(t)

		var reqCount atomic.Int32
		httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			reqCount.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(validZip)
		}))
		defer httpSrv.Close()

		jacocoDownloadBaseURL = httpSrv.URL
		jacocoHTTPClient = httpSrv.Client()
		jacocoExpectedZipSHA256 = validZipSHA
		jacocoExpectedSHA256 = validSHA

		err := downloadAndExtractJaCoCoCli(context.Background(), zap.NewNop(), jacocoReleaseVersion, dir)
		if err == nil {
			t.Fatal("expected error for non-HTTPS URL, got nil")
		}
		if got := reqCount.Load(); got != 0 {
			t.Fatalf("expected zero HTTP requests for non-HTTPS URL, got %d", got)
		}
		assertNoFilesInDir(t, dir)
	})

	t.Run("HTTPS to HTTP redirect downgrade refused", func(t *testing.T) {
		saveAndRestoreDownloadSeams(t)
		dir := makePrivateTestCacheDir(t)

		var httpReqCount atomic.Int32
		httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			httpReqCount.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(validZip)
		}))
		defer httpSrv.Close()

		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, httpSrv.URL+r.URL.Path, http.StatusFound)
		}))
		defer tlsSrv.Close()

		jacocoDownloadBaseURL = tlsSrv.URL
		jacocoHTTPClient = tlsSrv.Client()
		jacocoExpectedZipSHA256 = validZipSHA
		jacocoExpectedSHA256 = validSHA

		err := downloadAndExtractJaCoCoCli(context.Background(), zap.NewNop(), jacocoReleaseVersion, dir)
		if err == nil {
			t.Fatal("expected error for HTTP redirect downgrade, got nil")
		}
		if got := httpReqCount.Load(); got != 0 {
			t.Fatalf("expected zero plain-HTTP redirect requests, got %d", got)
		}
		assertNoFilesInDir(t, dir)
	})

	t.Run("non-200 HTTP status refused", func(t *testing.T) {
		saveAndRestoreDownloadSeams(t)
		dir := makePrivateTestCacheDir(t)

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			// Return a valid zip body with a non-200 status so only the status check rejects it.
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write(validZip)
		}))
		defer srv.Close()

		jacocoDownloadBaseURL = srv.URL
		jacocoHTTPClient = srv.Client()
		jacocoExpectedZipSHA256 = validZipSHA
		jacocoExpectedSHA256 = validSHA

		err := downloadAndExtractJaCoCoCli(context.Background(), zap.NewNop(), jacocoReleaseVersion, dir)
		if err == nil {
			t.Fatal("expected error for HTTP 404, got nil")
		}
		assertNoFilesInDir(t, dir)
	})

	t.Run("oversized zip rejected", func(t *testing.T) {
		saveAndRestoreDownloadSeams(t)
		dir := makePrivateTestCacheDir(t)

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			// Serve a valid zip exceeding the configured size cap by 1 byte.
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(validZip)
		}))
		defer srv.Close()

		jacocoDownloadBaseURL = srv.URL
		jacocoHTTPClient = srv.Client()
		jacocoExpectedZipSHA256 = validZipSHA
		jacocoExpectedSHA256 = validSHA
		jacocoMaxZipBytes = int64(len(validZip)) - 1

		err := downloadAndExtractJaCoCoCli(context.Background(), zap.NewNop(), jacocoReleaseVersion, dir)
		if err == nil {
			t.Fatal("expected error for oversized zip archive, got nil")
		}
		assertNoFilesInDir(t, dir)
	})

	t.Run("zip SHA-256 mismatch rejected even with valid jar SHA-256", func(t *testing.T) {
		saveAndRestoreDownloadSeams(t)
		dir := makePrivateTestCacheDir(t)

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(validZip)
		}))
		defer srv.Close()

		jacocoDownloadBaseURL = srv.URL
		jacocoHTTPClient = srv.Client()
		jacocoExpectedZipSHA256 = "0000000000000000000000000000000000000000000000000000000000000000"
		jacocoExpectedSHA256 = validSHA

		err := downloadAndExtractJaCoCoCli(context.Background(), zap.NewNop(), jacocoReleaseVersion, dir)
		if err == nil {
			t.Fatal("expected zip SHA-256 mismatch error, got nil")
		}
		assertNoFilesInDir(t, dir)
	})

	t.Run("missing lib/jacococli.jar rejected", func(t *testing.T) {
		saveAndRestoreDownloadSeams(t)
		dir := makePrivateTestCacheDir(t)

		zipBytes := buildTestZip(t, []zipTestEntry{
			{name: "jacococli.jar", body: jarBytes},
			{name: "other/lib/jacococli.jar", body: jarBytes},
		})
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(zipBytes)
		}))
		defer srv.Close()

		jacocoDownloadBaseURL = srv.URL
		jacocoHTTPClient = srv.Client()
		jacocoExpectedZipSHA256 = sha256Hex(zipBytes)
		jacocoExpectedSHA256 = validSHA

		err := downloadAndExtractJaCoCoCli(context.Background(), zap.NewNop(), jacocoReleaseVersion, dir)
		if err == nil {
			t.Fatal("expected error when lib/jacococli.jar is missing, got nil")
		}
		assertNoFilesInDir(t, dir)
	})

	t.Run("path traversal entry rejected", func(t *testing.T) {
		saveAndRestoreDownloadSeams(t)
		dir := makePrivateTestCacheDir(t)

		zipBytes := buildTestZip(t, []zipTestEntry{
			{name: "foo/../lib/jacococli.jar", body: jarBytes},
			{name: "../lib/jacococli.jar", body: jarBytes},
			{name: "/lib/jacococli.jar", body: jarBytes},
			{name: `lib\jacococli.jar`, body: jarBytes},
		})
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(zipBytes)
		}))
		defer srv.Close()

		jacocoDownloadBaseURL = srv.URL
		jacocoHTTPClient = srv.Client()
		jacocoExpectedZipSHA256 = sha256Hex(zipBytes)
		jacocoExpectedSHA256 = validSHA

		err := downloadAndExtractJaCoCoCli(context.Background(), zap.NewNop(), jacocoReleaseVersion, dir)
		if err == nil {
			t.Fatal("expected error for traversal zip entries, got nil")
		}
		assertNoFilesInDir(t, dir)
	})

	t.Run("duplicate lib/jacococli.jar rejected", func(t *testing.T) {
		saveAndRestoreDownloadSeams(t)
		dir := makePrivateTestCacheDir(t)

		zipBytes := buildTestZip(t, []zipTestEntry{
			{name: "lib/jacococli.jar", body: jarBytes},
			{name: "./lib/jacococli.jar", body: jarBytes},
		})
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(zipBytes)
		}))
		defer srv.Close()

		jacocoDownloadBaseURL = srv.URL
		jacocoHTTPClient = srv.Client()
		jacocoExpectedZipSHA256 = sha256Hex(zipBytes)
		jacocoExpectedSHA256 = validSHA

		err := downloadAndExtractJaCoCoCli(context.Background(), zap.NewNop(), jacocoReleaseVersion, dir)
		if err == nil {
			t.Fatal("expected error for duplicate lib/jacococli.jar entries, got nil")
		}
		assertNoFilesInDir(t, dir)
	})

	t.Run("non-regular zip entry rejected", func(t *testing.T) {
		saveAndRestoreDownloadSeams(t)
		dir := makePrivateTestCacheDir(t)

		zipBytes := buildTestZip(t, []zipTestEntry{
			{name: "lib/jacococli.jar", body: []byte("/etc/passwd"), mode: os.ModeSymlink | 0o777},
		})
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(zipBytes)
		}))
		defer srv.Close()

		jacocoDownloadBaseURL = srv.URL
		jacocoHTTPClient = srv.Client()
		jacocoExpectedZipSHA256 = sha256Hex(zipBytes)
		jacocoExpectedSHA256 = sha256Hex([]byte("/etc/passwd"))

		err := downloadAndExtractJaCoCoCli(context.Background(), zap.NewNop(), jacocoReleaseVersion, dir)
		if err == nil {
			t.Fatal("expected error for symlink zip entry, got nil")
		}
		assertNoFilesInDir(t, dir)
	})

	t.Run("oversized jar entry rejected", func(t *testing.T) {
		saveAndRestoreDownloadSeams(t)
		dir := makePrivateTestCacheDir(t)

		bigJar := bytes.Repeat([]byte("J"), 64)
		zipBytes := buildTestZip(t, []zipTestEntry{
			{name: "lib/jacococli.jar", body: bigJar},
		})
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(zipBytes)
		}))
		defer srv.Close()

		jacocoDownloadBaseURL = srv.URL
		jacocoHTTPClient = srv.Client()
		jacocoExpectedZipSHA256 = sha256Hex(zipBytes)
		jacocoExpectedSHA256 = sha256Hex(bigJar)
		jacocoMaxJarBytes = 32

		err := downloadAndExtractJaCoCoCli(context.Background(), zap.NewNop(), jacocoReleaseVersion, dir)
		if err == nil {
			t.Fatal("expected error for oversized jar entry, got nil")
		}
		assertNoFilesInDir(t, dir)
	})

	t.Run("jar SHA-256 mismatch in downloaded zip rejected", func(t *testing.T) {
		saveAndRestoreDownloadSeams(t)
		dir := makePrivateTestCacheDir(t)

		zipBytes := buildTestZip(t, []zipTestEntry{
			{name: "lib/jacococli.jar", body: []byte("mismatched-payload")},
		})
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(zipBytes)
		}))
		defer srv.Close()

		jacocoDownloadBaseURL = srv.URL
		jacocoHTTPClient = srv.Client()
		jacocoExpectedZipSHA256 = sha256Hex(zipBytes)
		jacocoExpectedSHA256 = validSHA

		err := downloadAndExtractJaCoCoCli(context.Background(), zap.NewNop(), jacocoReleaseVersion, dir)
		if err == nil {
			t.Fatal("expected SHA-256 mismatch error, got nil")
		}
		assertNoFilesInDir(t, dir)
	})

	t.Run("extractJaCoCoCLI rejects bad jar SHA-256 before rename", func(t *testing.T) {
		saveAndRestoreDownloadSeams(t)
		dir := makePrivateTestCacheDir(t)
		cliPath := filepath.Join(dir, jacocoCliFileName)

		mismatchedZip := buildTestZip(t, []zipTestEntry{
			{name: "lib/jacococli.jar", body: []byte("mismatched-payload")},
		})
		if err := extractJaCoCoCLI(mismatchedZip, cliPath, validSHA, maxJacocoJarBytes); err == nil {
			t.Fatal("expected extractJaCoCoCLI to reject SHA-256 mismatch before rename")
		}
		assertNoFilesInDir(t, dir)
	})
}

func TestJaCoCoStaleOwnedJarReplacedByVerifiedDownload(t *testing.T) {
	saveAndRestoreDownloadSeams(t)

	freshJar := []byte("PK\x03\x04fresh-verified-jacoco-cli")
	staleJar := []byte("PK\x03\x04stale-corrupted-jacoco-cli")
	zipBytes := buildTestZip(t, []zipTestEntry{
		{name: "lib/jacococli.jar", body: freshJar},
	})

	var reqCount atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reqCount.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(zipBytes)
	}))
	defer srv.Close()

	jacocoDownloadBaseURL = srv.URL
	jacocoHTTPClient = srv.Client()
	jacocoExpectedZipSHA256 = sha256Hex(zipBytes)
	jacocoExpectedSHA256 = sha256Hex(freshJar)

	dir := makePrivateTestCacheDir(t)
	cliPath := filepath.Join(dir, jacocoCliFileName)
	if err := os.WriteFile(cliPath, staleJar, 0o600); err != nil {
		t.Fatalf("failed to write stale jar: %v", err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(cliPath, 0o600); err != nil {
			t.Fatalf("failed to chmod stale jar: %v", err)
		}
	}

	if err := downloadAndExtractJaCoCoCli(context.Background(), zap.NewNop(), jacocoReleaseVersion, dir); err != nil {
		t.Fatalf("expected stale owned jar to be replaced by verified download, got: %v", err)
	}
	if got := reqCount.Load(); got != 1 {
		t.Fatalf("download request count = %d, want 1", got)
	}
	gotBytes, err := os.ReadFile(cliPath)
	if err != nil {
		t.Fatalf("failed to read replaced jar: %v", err)
	}
	if !bytes.Equal(gotBytes, freshJar) {
		t.Fatalf("replaced jar bytes mismatch")
	}

	// Subsequent call must reuse the verified cache without downloading again.
	if err := downloadAndExtractJaCoCoCli(context.Background(), zap.NewNop(), jacocoReleaseVersion, dir); err != nil {
		t.Fatalf("second downloadAndExtractJaCoCoCli failed: %v", err)
	}
	if got := reqCount.Load(); got != 1 {
		t.Fatalf("expected cache reuse after self-heal, got %d requests", got)
	}
}

func TestJaCoCoMismatchedJarRefusedBeforeExec(t *testing.T) {
	saveAndRestoreDownloadSeams(t)

	goodJar := []byte("PK\x03\x04good-jacoco-cli")
	mismatchedJar := []byte("PK\x03\x04mismatched-jacoco-cli")
	jacocoExpectedSHA256 = sha256Hex(goodJar)

	dir := makePrivateTestCacheDir(t)
	cliPath := filepath.Join(dir, jacocoCliFileName)
	if err := os.WriteFile(cliPath, mismatchedJar, 0o600); err != nil {
		t.Fatalf("failed to write mismatched jar: %v", err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(cliPath, 0o600); err != nil {
			t.Fatalf("failed to chmod mismatched jar: %v", err)
		}
	}

	// Direct verification must fail on digest mismatch.
	if err := verifyJaCoCoCli(dir, jacocoExpectedSHA256); err == nil {
		t.Fatal("expected verifyJaCoCoCli to refuse mismatched jar, got nil")
	}

	// Direct MergeJacocoCoverageFiles must refuse mismatched jar before exec.
	if err := MergeJacocoCoverageFiles(context.Background(), cliPath); err == nil {
		t.Fatal("expected MergeJacocoCoverageFiles to refuse mismatched jar, got nil")
	}

	// MergeAndGenerateJacocoReport must refuse mismatched jar and never invoke java.
	setActiveJacocoCacheDir(dir, false)
	if err := MergeAndGenerateJacocoReport(context.Background(), zap.NewNop()); err == nil {
		t.Fatal("expected MergeAndGenerateJacocoReport to refuse mismatched jar, got nil")
	}
}
