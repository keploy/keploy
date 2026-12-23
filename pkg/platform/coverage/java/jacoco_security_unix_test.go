//go:build !windows

package java

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.uber.org/zap"
)

type fakeDirFileInfo struct {
	name string
	mode os.FileMode
	uid  uint32
}

func (f fakeDirFileInfo) Name() string       { return f.name }
func (f fakeDirFileInfo) Size() int64        { return 0 }
func (f fakeDirFileInfo) Mode() os.FileMode  { return f.mode }
func (f fakeDirFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeDirFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeDirFileInfo) Sys() any           { return &syscall.Stat_t{Uid: f.uid} }

func saveAndRestoreUnixCacheSeams(t *testing.T) {
	t.Helper()
	origGeteuid := geteuidFn
	origLookupRootHome := lookupRootHomeFn
	origUserCacheDir := userCacheDirFn
	origGoos := goosFn
	origRootFallback := rootFallbackCacheBase
	t.Cleanup(func() {
		geteuidFn = origGeteuid
		lookupRootHomeFn = origLookupRootHome
		userCacheDirFn = origUserCacheDir
		goosFn = origGoos
		rootFallbackCacheBase = origRootFallback
		setActiveJacocoCacheDir("", false)
	})
}

func installFakeJava(t *testing.T, scriptBody string) (binDir string) {
	t.Helper()
	binDir = t.TempDir()
	javaPath := filepath.Join(binDir, "java")
	script := "#!/bin/sh\n" + scriptBody + "\n"
	if err := os.WriteFile(javaPath, []byte(script), 0o700); err != nil {
		t.Fatalf("failed to write fake java script: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return binDir
}

func chdirTempWorkdirWithExec(t *testing.T) string {
	t.Helper()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("failed to get working directory: %v", err)
	}
	workDir := t.TempDir()
	targetDir := filepath.Join(workDir, "target")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("failed to create target dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(targetDir, "test-set-0.exec"), []byte("exec"), 0o600); err != nil {
		t.Fatalf("failed to create dummy exec file: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("failed to chdir to %s: %v", workDir, err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(origWD)
	})
	return workDir
}

func TestJaCoCoCacheDirUsesPrivateUserCache(t *testing.T) {
	saveAndRestoreUnixCacheSeams(t)

	fakeTmp := t.TempDir()
	t.Setenv("TMPDIR", fakeTmp)

	euid := os.Geteuid()
	legacyTmpDir := filepath.Join(fakeTmp, fmt.Sprintf("jacoco-%d", euid))
	if err := os.MkdirAll(legacyTmpDir, 0o755); err != nil {
		t.Fatalf("failed to create legacy tmp dir: %v", err)
	}
	legacyJar := filepath.Join(legacyTmpDir, jacocoCliFileName)
	if err := os.WriteFile(legacyJar, []byte("preexisting-jar"), 0o644); err != nil {
		t.Fatalf("failed to write preexisting jar: %v", err)
	}

	fakeBase := filepath.Join(t.TempDir(), "user-cache")
	if err := os.Mkdir(fakeBase, 0o700); err != nil {
		t.Fatalf("failed to create fake base: %v", err)
	}
	if err := os.Chmod(fakeBase, 0o700); err != nil {
		t.Fatalf("failed to chmod fake base: %v", err)
	}
	lookupRootHomeFn = func() (string, error) { return "", errors.New("fallback") }
	rootFallbackCacheBase = fakeBase
	userCacheDirFn = func() (string, error) { return fakeBase, nil }

	dir, err := jacocoCacheDir()
	if err != nil {
		t.Fatalf("jacocoCacheDir failed: %v", err)
	}
	wantDir := filepath.Join(fakeBase, "keploy", "jacoco", jacocoReleaseVersion)
	if dir != wantDir {
		t.Fatalf("jacocoCacheDir = %q, want %q", dir, wantDir)
	}
	if dir == legacyTmpDir || strings.HasPrefix(dir, filepath.Join(fakeTmp, "jacoco")) {
		t.Fatalf("jacocoCacheDir resolved to shared temp path %q", dir)
	}

	prepared, isTemp, err := prepareJacocoCacheDir(zap.NewNop())
	if err != nil {
		t.Fatalf("prepareJacocoCacheDir failed: %v", err)
	}
	if isTemp {
		t.Fatalf("expected persistent private cache dir, got temp %q", prepared)
	}
	if prepared != wantDir {
		t.Fatalf("prepareJacocoCacheDir = %q, want %q", prepared, wantDir)
	}
}

func TestJaCoCoExisting0755KeployParentPersistsAnd0775Refused(t *testing.T) {
	t.Run("existing 0755 euid-owned keploy parent persists without temp fallback", func(t *testing.T) {
		saveAndRestoreUnixCacheSeams(t)

		base := filepath.Join(t.TempDir(), "cache")
		if err := os.Mkdir(base, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(base, 0o700); err != nil {
			t.Fatal(err)
		}
		keployDir := filepath.Join(base, "keploy")
		if err := os.Mkdir(keployDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(keployDir, 0o755); err != nil {
			t.Fatal(err)
		}

		lookupRootHomeFn = func() (string, error) { return "", errors.New("use base") }
		rootFallbackCacheBase = base
		userCacheDirFn = func() (string, error) { return base, nil }

		dir, isTemp, err := prepareJacocoCacheDir(zap.NewNop())
		if err != nil {
			t.Fatalf("prepareJacocoCacheDir failed: %v", err)
		}
		if isTemp {
			t.Fatalf("expected persistent cache dir under 0755 keploy parent, got temp %q", dir)
		}
		want := filepath.Join(base, "keploy", "jacoco", jacocoReleaseVersion)
		if dir != want {
			t.Fatalf("prepareJacocoCacheDir = %q, want %q", dir, want)
		}
		for _, leaf := range []string{filepath.Join(keployDir, "jacoco"), want} {
			fi, err := os.Lstat(leaf)
			if err != nil {
				t.Fatalf("failed to stat %s: %v", leaf, err)
			}
			if fi.Mode().Perm() != 0o700 {
				t.Fatalf("leaf dir %s mode = %04o, want 0700", leaf, fi.Mode().Perm())
			}
		}
	})

	t.Run("group-writable 0775 keploy parent refused", func(t *testing.T) {
		saveAndRestoreUnixCacheSeams(t)

		base := filepath.Join(t.TempDir(), "cache")
		if err := os.Mkdir(base, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(base, 0o700); err != nil {
			t.Fatal(err)
		}
		keployDir := filepath.Join(base, "keploy")
		if err := os.Mkdir(keployDir, 0o775); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(keployDir, 0o775); err != nil {
			t.Fatal(err)
		}

		if _, err := ensurePrivateCacheDir(base); err == nil {
			t.Fatal("expected ensurePrivateCacheDir to reject 0775 keploy parent")
		}
	})
}

func TestJaCoCoRootCacheDirIgnoresCallerEnvVars(t *testing.T) {
	saveAndRestoreUnixCacheSeams(t)

	geteuidFn = func() int { return 0 }
	t.Setenv("XDG_RUNTIME_DIR", "/tmp/custom-xdg-runtime")
	t.Setenv("XDG_CACHE_HOME", "/tmp/custom-xdg-cache")
	t.Setenv("HOME", "/tmp/custom-home")

	lookupRootHomeFn = func() (string, error) { return "/var/test-root-home", nil }

	goosFn = func() string { return "linux" }
	gotLinux, err := jacocoCacheDir()
	if err != nil {
		t.Fatalf("jacocoCacheDir (linux root) failed: %v", err)
	}
	wantLinux := filepath.Join("/var/test-root-home", ".cache", "keploy", "jacoco", jacocoReleaseVersion)
	if gotLinux != wantLinux {
		t.Fatalf("linux root cache dir = %q, want %q", gotLinux, wantLinux)
	}

	goosFn = func() string { return "darwin" }
	gotDarwin, err := jacocoCacheDir()
	if err != nil {
		t.Fatalf("jacocoCacheDir (darwin root) failed: %v", err)
	}
	wantDarwin := filepath.Join("/var/test-root-home", "Library", "Caches", "keploy", "jacoco", jacocoReleaseVersion)
	if gotDarwin != wantDarwin {
		t.Fatalf("darwin root cache dir = %q, want %q", gotDarwin, wantDarwin)
	}

	lookupRootHomeFn = func() (string, error) { return "", errors.New("lookup failed") }
	rootFallbackCacheBase = "/var/test-cache"
	gotFallback, err := jacocoCacheDir()
	if err != nil {
		t.Fatalf("jacocoCacheDir (root fallback) failed: %v", err)
	}
	wantFallback := filepath.Join("/var/test-cache", "keploy", "jacoco", jacocoReleaseVersion)
	if gotFallback != wantFallback {
		t.Fatalf("root fallback cache dir = %q, want %q", gotFallback, wantFallback)
	}
}

func TestJaCoCoRejectsSymlinksWeakModesAndWrongOwner(t *testing.T) {
	jarBytes := []byte("PK\x03\x04verified-jar-bytes")
	jarSHA := sha256Hex(jarBytes)
	zipBytes := buildTestZip(t, []zipTestEntry{
		{name: "lib/jacococli.jar", body: jarBytes},
	})
	zipSHA := sha256Hex(zipBytes)

	t.Run("symlink cache directory refused", func(t *testing.T) {
		saveAndRestoreDownloadSeams(t)
		saveAndRestoreUnixCacheSeams(t)
		jacocoExpectedSHA256 = jarSHA

		root := t.TempDir()
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatal(err)
		}
		realTarget := filepath.Join(root, "real-target")
		if err := os.Mkdir(realTarget, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(realTarget, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(realTarget, jacocoCliFileName), jarBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(realTarget, jacocoCliFileName), 0o600); err != nil {
			t.Fatal(err)
		}

		keployDir := filepath.Join(root, "keploy")
		if err := os.Mkdir(keployDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(keployDir, 0o700); err != nil {
			t.Fatal(err)
		}
		symlinkJacoco := filepath.Join(keployDir, "jacoco")
		if err := os.Symlink(realTarget, symlinkJacoco); err != nil {
			t.Fatal(err)
		}

		if _, err := ensurePrivateCacheDir(root); err == nil {
			t.Fatal("expected ensurePrivateCacheDir to reject symlink jacoco dir")
		}
		if err := verifyPrivateCacheDir(symlinkJacoco); err == nil {
			t.Fatal("expected verifyPrivateCacheDir to reject symlink dir")
		}
		if err := verifyJaCoCoCli(symlinkJacoco, jarSHA); err == nil {
			t.Fatal("expected verifyJaCoCoCli to reject symlink dir")
		}
		if err := downloadAndExtractJaCoCoCli(context.Background(), zap.NewNop(), jacocoReleaseVersion, symlinkJacoco); err == nil {
			t.Fatal("expected downloadAndExtractJaCoCoCli to reject symlink dir")
		}
		setActiveJacocoCacheDir(symlinkJacoco, false)
		if err := MergeAndGenerateJacocoReport(context.Background(), zap.NewNop()); err == nil {
			t.Fatal("expected MergeAndGenerateJacocoReport to reject symlink dir")
		}
	})

	t.Run("symlink jacococli.jar refused and never overwritten", func(t *testing.T) {
		saveAndRestoreDownloadSeams(t)
		saveAndRestoreUnixCacheSeams(t)

		var reqCount atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			reqCount.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(zipBytes)
		}))
		defer srv.Close()

		jacocoDownloadBaseURL = srv.URL
		jacocoHTTPClient = srv.Client()
		jacocoExpectedZipSHA256 = zipSHA
		jacocoExpectedSHA256 = jarSHA

		dir := makePrivateTestCacheDir(t)
		otherDir := t.TempDir()
		realJar := filepath.Join(otherDir, "real.jar")
		if err := os.WriteFile(realJar, jarBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(realJar, 0o600); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(dir, jacocoCliFileName)
		if err := os.Symlink(realJar, linkPath); err != nil {
			t.Fatal(err)
		}

		if err := verifyJaCoCoCli(dir, jarSHA); err == nil {
			t.Fatal("expected verifyJaCoCoCli to reject symlink jacococli.jar")
		}
		if err := downloadAndExtractJaCoCoCli(context.Background(), zap.NewNop(), jacocoReleaseVersion, dir); err == nil {
			t.Fatal("expected downloadAndExtractJaCoCoCli to reject symlink jacococli.jar")
		}
		if got := reqCount.Load(); got != 0 {
			t.Fatalf("expected zero download requests when symlink exists, got %d", got)
		}
		if fi, err := os.Lstat(linkPath); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink should not have been overwritten (stat err=%v)", err)
		}
		setActiveJacocoCacheDir(dir, false)
		if err := MergeAndGenerateJacocoReport(context.Background(), zap.NewNop()); err == nil {
			t.Fatal("expected MergeAndGenerateJacocoReport to reject symlink jacococli.jar")
		}
	})

	t.Run("non-0700 jacoco or version leaf dir refused", func(t *testing.T) {
		for _, badMode := range []os.FileMode{0o755, 0o777, 0o750} {
			saveAndRestoreDownloadSeams(t)
			saveAndRestoreUnixCacheSeams(t)
			jacocoExpectedSHA256 = jarSHA

			root := t.TempDir()
			if err := os.Chmod(root, 0o700); err != nil {
				t.Fatal(err)
			}
			keployDir := filepath.Join(root, "keploy")
			jacocoDir := filepath.Join(keployDir, "jacoco")
			versionDir := filepath.Join(jacocoDir, jacocoReleaseVersion)
			if err := os.MkdirAll(versionDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(keployDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(jacocoDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(versionDir, badMode); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(versionDir, jacocoCliFileName), jarBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Join(versionDir, jacocoCliFileName), 0o600); err != nil {
				t.Fatal(err)
			}

			if _, err := ensurePrivateCacheDir(root); err == nil {
				t.Fatalf("expected ensurePrivateCacheDir to reject version dir mode %04o", badMode)
			}
			if err := verifyPrivateCacheDir(versionDir); err == nil {
				t.Fatalf("expected verifyPrivateCacheDir to reject mode %04o", badMode)
			}
			if err := verifyJaCoCoCli(versionDir, jarSHA); err == nil {
				t.Fatalf("expected verifyJaCoCoCli to reject dir mode %04o", badMode)
			}
		}
	})

	t.Run("group or world accessible jar refused and never overwritten", func(t *testing.T) {
		for _, badMode := range []os.FileMode{0o644, 0o666, 0o640} {
			saveAndRestoreDownloadSeams(t)
			saveAndRestoreUnixCacheSeams(t)

			var reqCount atomic.Int32
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				reqCount.Add(1)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(zipBytes)
			}))
			defer srv.Close()

			jacocoDownloadBaseURL = srv.URL
			jacocoHTTPClient = srv.Client()
			jacocoExpectedZipSHA256 = zipSHA
			jacocoExpectedSHA256 = jarSHA

			dir := makePrivateTestCacheDir(t)
			cliPath := filepath.Join(dir, jacocoCliFileName)
			if err := os.WriteFile(cliPath, jarBytes, badMode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(cliPath, badMode); err != nil {
				t.Fatal(err)
			}

			if err := verifyJaCoCoCli(dir, jarSHA); err == nil {
				t.Fatalf("expected verifyJaCoCoCli to reject jar mode %04o", badMode)
			}
			if err := downloadAndExtractJaCoCoCli(context.Background(), zap.NewNop(), jacocoReleaseVersion, dir); err == nil {
				t.Fatalf("expected downloadAndExtractJaCoCoCli to reject jar mode %04o", badMode)
			}
			if got := reqCount.Load(); got != 0 {
				t.Fatalf("expected zero download requests for mode %04o jar, got %d", badMode, got)
			}
		}
	})

	t.Run("world-writable base dir refused", func(t *testing.T) {
		saveAndRestoreUnixCacheSeams(t)
		base := t.TempDir()
		if err := os.Chmod(base, 0o777); err != nil {
			t.Fatal(err)
		}
		if _, err := ensurePrivateCacheDir(base); err == nil {
			t.Fatal("expected ensurePrivateCacheDir to reject 0777 base dir")
		}
	})

	t.Run("wrong owner rejected", func(t *testing.T) {
		saveAndRestoreDownloadSeams(t)
		saveAndRestoreUnixCacheSeams(t)
		jacocoExpectedSHA256 = jarSHA

		dir := makePrivateTestCacheDir(t)
		cliPath := filepath.Join(dir, jacocoCliFileName)
		if err := os.WriteFile(cliPath, jarBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(cliPath, 0o600); err != nil {
			t.Fatal(err)
		}

		// Directly exercise the jar ownership check independently of dir ownership.
		fi, err := os.Lstat(cliPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := verifyJaCoCoCliStat(cliPath, fi, os.Geteuid()+1); err == nil {
			t.Fatal("expected verifyJaCoCoCliStat to reject jar owned by a different uid")
		}

		// When running as real root, also verify end-to-end rejection of a foreign-owned jar
		// inside a valid root-owned 0700 cache directory.
		if os.Geteuid() == 0 {
			if err := os.Chown(cliPath, 65534, 65534); err != nil {
				t.Fatalf("failed to chown jar to nobody: %v", err)
			}
			if err := verifyJaCoCoCli(dir, jarSHA); err == nil {
				t.Fatal("expected verifyJaCoCoCli to reject foreign-owned jar in root dir")
			}
			if err := os.Chown(cliPath, 0, 0); err != nil {
				t.Fatalf("failed to restore jar ownership: %v", err)
			}
		}

		// Simulate a different effective UID so real directories owned by os.Geteuid() fail ownership checks.
		geteuidFn = func() int { return os.Geteuid() + 1 }

		if err := verifyPrivateCacheDir(dir); err == nil {
			t.Fatal("expected verifyPrivateCacheDir to reject wrong owner")
		}
		if err := verifyJaCoCoCli(dir, jarSHA); err == nil {
			t.Fatal("expected verifyJaCoCoCli to reject wrong owner")
		}
	})
}

func TestJaCoCoVerifyDirStatOwnershipAndStickyRules(t *testing.T) {
	// Foreign non-root owner with mode 0755 must be refused even when orRoot is true.
	for _, euid := range []int{0, 1000} {
		otherNonRootUID := uint32(65534)
		if euid == 65534 {
			otherNonRootUID = 1001
		}
		fi := fakeDirFileInfo{
			name: "foreign-ancestor",
			mode: os.ModeDir | 0o755,
			uid:  otherNonRootUID,
		}
		if err := verifyDirStat("/foreign-ancestor", fi, euid, true, 0, 0o022, true); err == nil {
			t.Fatalf("expected verifyDirStat to refuse foreign non-root uid %d for euid %d", otherNonRootUID, euid)
		}
	}

	// Sticky 1777 owned by a non-root UID (even euid itself) must be refused;
	// only root-owned sticky directories (e.g. /tmp) may be group/world-writable.
	nonRootStickySameUID := fakeDirFileInfo{
		name: "sticky-nonroot",
		mode: os.ModeDir | os.ModeSticky | 0o777,
		uid:  1000,
	}
	if err := verifyDirStat("/sticky-nonroot", nonRootStickySameUID, 1000, true, 0, 0o022, true); err == nil {
		t.Fatal("expected verifyDirStat to refuse 1777 sticky dir owned by non-root uid 1000")
	}

	nonRootStickyForeignUID := fakeDirFileInfo{
		name: "sticky-foreign",
		mode: os.ModeDir | os.ModeSticky | 0o777,
		uid:  65534,
	}
	if err := verifyDirStat("/sticky-foreign", nonRootStickyForeignUID, 0, true, 0, 0o022, true); err == nil {
		t.Fatal("expected verifyDirStat to refuse 1777 sticky dir owned by uid 65534")
	}

	// Root-owned sticky 1777 directory is permitted when allowRootSticky is true.
	rootSticky := fakeDirFileInfo{
		name: "tmp",
		mode: os.ModeDir | os.ModeSticky | 0o777,
		uid:  0,
	}
	if err := verifyDirStat("/tmp", rootSticky, 1000, true, 0, 0o022, true); err != nil {
		t.Fatalf("expected root-owned 1777 sticky dir to be accepted, got: %v", err)
	}
}

func TestJaCoCoFallbackIgnoresCallerTMPDIRForRoot(t *testing.T) {
	saveAndRestoreUnixCacheSeams(t)

	t.Setenv("TMPDIR", "/tmp/custom-tmpdir")
	geteuidFn = func() int { return 0 }

	goosFn = func() string { return "linux" }
	if got := fallbackTempBaseDir(); got != "/tmp" {
		t.Fatalf("fallbackTempBaseDir (linux root) = %q, want %q", got, "/tmp")
	}

	goosFn = func() string { return "darwin" }
	if got := fallbackTempBaseDir(); got != "/private/tmp" {
		t.Fatalf("fallbackTempBaseDir (darwin root) = %q, want %q", got, "/private/tmp")
	}

	// Non-root darwin with TMPDIR=/tmp should normalize to /private/tmp.
	geteuidFn = func() int { return 1000 }
	t.Setenv("TMPDIR", "/tmp")
	if got := fallbackTempBaseDir(); got != "/private/tmp" {
		t.Fatalf("fallbackTempBaseDir (darwin non-root /tmp) = %q, want %q", got, "/private/tmp")
	}
}

func TestJaCoCoRejectsInsecureAncestorDirectories(t *testing.T) {
	jarBytes := []byte("PK\x03\x04ancestor-verified-jar")
	jarSHA := sha256Hex(jarBytes)

	t.Run("group or world writable intermediate ancestor refused", func(t *testing.T) {
		for _, badMode := range []os.FileMode{0o770, 0o775, 0o777} {
			saveAndRestoreDownloadSeams(t)
			saveAndRestoreUnixCacheSeams(t)
			jacocoExpectedSHA256 = jarSHA

			root := t.TempDir()
			if err := os.Chmod(root, 0o700); err != nil {
				t.Fatal(err)
			}
			badAnc := filepath.Join(root, fmt.Sprintf("writable-ancestor-%04o", badMode))
			sub := filepath.Join(badAnc, "sub")
			jacocoDir := filepath.Join(sub, "jacoco")
			if err := os.MkdirAll(jacocoDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(sub, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(jacocoDir, 0o700); err != nil {
				t.Fatal(err)
			}
			cliPath := filepath.Join(jacocoDir, jacocoCliFileName)
			if err := os.WriteFile(cliPath, jarBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(cliPath, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(badAnc, badMode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(badAnc, 0o700) })

			if err := verifyPrivateCacheDir(jacocoDir); err == nil {
				t.Fatalf("expected verifyPrivateCacheDir to reject %04o ancestor", badMode)
			}
			if err := verifyJaCoCoCli(jacocoDir, jarSHA); err == nil {
				t.Fatalf("expected verifyJaCoCoCli to reject %04o ancestor", badMode)
			}
			if err := MergeJacocoCoverageFiles(context.Background(), cliPath); err == nil {
				t.Fatalf("expected MergeJacocoCoverageFiles to reject %04o ancestor", badMode)
			}
		}
	})

	t.Run("non-root sticky intermediate ancestor refused", func(t *testing.T) {
		saveAndRestoreDownloadSeams(t)
		saveAndRestoreUnixCacheSeams(t)
		jacocoExpectedSHA256 = jarSHA

		root := t.TempDir()
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatal(err)
		}
		stickyAnc := filepath.Join(root, "sticky-nonroot-ancestor")
		sub := filepath.Join(stickyAnc, "sub")
		jacocoDir := filepath.Join(sub, "jacoco")
		if err := os.MkdirAll(jacocoDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(jacocoDir, 0o700); err != nil {
			t.Fatal(err)
		}
		cliPath := filepath.Join(jacocoDir, jacocoCliFileName)
		if err := os.WriteFile(cliPath, jarBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(cliPath, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(stickyAnc, os.ModeSticky|0o777); err != nil {
			t.Fatal(err)
		}
		if os.Geteuid() == 0 {
			if err := os.Chown(stickyAnc, 65534, 65534); err != nil {
				t.Fatalf("failed to chown sticky ancestor to nobody: %v", err)
			}
			t.Cleanup(func() {
				_ = os.Chown(stickyAnc, 0, 0)
				_ = os.Chmod(stickyAnc, 0o700)
			})
		} else {
			t.Cleanup(func() { _ = os.Chmod(stickyAnc, 0o700) })
		}

		if err := verifyPrivateCacheDir(jacocoDir); err == nil {
			t.Fatal("expected verifyPrivateCacheDir to reject non-root sticky 1777 ancestor")
		}
		if err := verifyJaCoCoCli(jacocoDir, jarSHA); err == nil {
			t.Fatal("expected verifyJaCoCoCli to reject non-root sticky 1777 ancestor")
		}
	})

	t.Run("foreign-owned 0755 intermediate ancestor refused as root", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("requires uid 0 to chown ancestor directory")
		}
		saveAndRestoreDownloadSeams(t)
		saveAndRestoreUnixCacheSeams(t)
		jacocoExpectedSHA256 = jarSHA

		root := t.TempDir()
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatal(err)
		}
		foreignAnc := filepath.Join(root, "foreign-owned-ancestor")
		sub := filepath.Join(foreignAnc, "sub")
		jacocoDir := filepath.Join(sub, "jacoco")
		if err := os.MkdirAll(jacocoDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(jacocoDir, 0o700); err != nil {
			t.Fatal(err)
		}
		cliPath := filepath.Join(jacocoDir, jacocoCliFileName)
		if err := os.WriteFile(cliPath, jarBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(cliPath, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(foreignAnc, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(foreignAnc, 65534, 65534); err != nil {
			t.Fatalf("failed to chown ancestor to nobody: %v", err)
		}
		t.Cleanup(func() { _ = os.Chown(foreignAnc, 0, 0) })

		if err := verifyPrivateCacheDir(jacocoDir); err == nil {
			t.Fatal("expected verifyPrivateCacheDir to reject foreign-owned 0755 ancestor")
		}
		if err := verifyJaCoCoCli(jacocoDir, jarSHA); err == nil {
			t.Fatal("expected verifyJaCoCoCli to reject foreign-owned 0755 ancestor")
		}
	})

	t.Run("untrusted intermediate symlink ancestor refused", func(t *testing.T) {
		saveAndRestoreDownloadSeams(t)
		saveAndRestoreUnixCacheSeams(t)
		jacocoExpectedSHA256 = jarSHA

		root := t.TempDir()
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatal(err)
		}
		realAnc := filepath.Join(root, "real-anc")
		sub := filepath.Join(realAnc, "sub")
		jacocoDir := filepath.Join(sub, "jacoco")
		if err := os.MkdirAll(jacocoDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(realAnc, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(jacocoDir, 0o700); err != nil {
			t.Fatal(err)
		}
		cliPath := filepath.Join(jacocoDir, jacocoCliFileName)
		if err := os.WriteFile(cliPath, jarBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(cliPath, 0o600); err != nil {
			t.Fatal(err)
		}

		symAnc := filepath.Join(root, "sym-anc")
		if err := os.Symlink(realAnc, symAnc); err != nil {
			t.Fatal(err)
		}
		if os.Geteuid() == 0 {
			// Make the symlink non-root-owned so it is rejected even when running as root.
			if err := os.Lchown(symAnc, 65534, 65534); err != nil {
				t.Fatalf("failed to lchown intermediate symlink: %v", err)
			}
		}

		viaSymlinkDir := filepath.Join(symAnc, "sub", "jacoco")
		viaSymlinkJar := filepath.Join(viaSymlinkDir, jacocoCliFileName)

		if err := verifyPrivateCacheDir(viaSymlinkDir); err == nil {
			t.Fatal("expected verifyPrivateCacheDir to reject untrusted intermediate symlink")
		}
		if err := verifyJaCoCoCli(viaSymlinkDir, jarSHA); err == nil {
			t.Fatal("expected verifyJaCoCoCli to reject untrusted intermediate symlink")
		}
		if err := MergeJacocoCoverageFiles(context.Background(), viaSymlinkJar); err == nil {
			t.Fatal("expected MergeJacocoCoverageFiles to reject untrusted intermediate symlink")
		}
	})
}

func TestJaCoCoMergeSkipsJavaOnMismatchedJar(t *testing.T) {
	saveAndRestoreDownloadSeams(t)
	saveAndRestoreUnixCacheSeams(t)

	goodJar := []byte("PK\x03\x04good-jar")
	mismatchedJar := []byte("PK\x03\x04mismatched-jar")
	jacocoExpectedSHA256 = sha256Hex(goodJar)

	workDir := chdirTempWorkdirWithExec(t)
	marker := filepath.Join(workDir, "java-was-executed")
	installFakeJava(t, fmt.Sprintf(": > %q\nexit 0", marker))

	dir := makePrivateTestCacheDir(t)
	cliPath := filepath.Join(dir, jacocoCliFileName)
	if err := os.WriteFile(cliPath, mismatchedJar, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cliPath, 0o600); err != nil {
		t.Fatal(err)
	}

	setActiveJacocoCacheDir(dir, false)
	if err := MergeAndGenerateJacocoReport(context.Background(), zap.NewNop()); err == nil {
		t.Fatal("expected MergeAndGenerateJacocoReport to fail on mismatched jar")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("java was executed despite mismatched jacococli.jar (marker stat err: %v)", err)
	}
}

func TestJaCoCoFallbackTempDirUsedAndCleanedUp(t *testing.T) {
	saveAndRestoreDownloadSeams(t)
	saveAndRestoreUnixCacheSeams(t)

	jarBytes := []byte("PK\x03\x04fallback-verified-jar")
	zipBytes := buildTestZip(t, []zipTestEntry{
		{name: "lib/jacococli.jar", body: jarBytes},
	})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(zipBytes)
	}))
	defer srv.Close()

	jacocoDownloadBaseURL = srv.URL
	jacocoHTTPClient = srv.Client()
	jacocoExpectedZipSHA256 = sha256Hex(zipBytes)
	jacocoExpectedSHA256 = sha256Hex(jarBytes)

	// Force persistent cache dir validation to fail (0777 base dir).
	badBase := t.TempDir()
	if err := os.Chmod(badBase, 0o777); err != nil {
		t.Fatal(err)
	}
	lookupRootHomeFn = func() (string, error) { return "", errors.New("force fallback") }
	rootFallbackCacheBase = badBase
	userCacheDirFn = func() (string, error) { return badBase, nil }

	tmpDir, isTemp, err := prepareJacocoCacheDir(zap.NewNop())
	if err != nil {
		t.Fatalf("prepareJacocoCacheDir failed: %v", err)
	}
	if !isTemp {
		t.Fatalf("expected temporary fallback cache dir, got persistent %q", tmpDir)
	}
	if !strings.HasPrefix(filepath.Base(tmpDir), "keploy-jacoco-") {
		t.Fatalf("unexpected fallback temp dir name %q", tmpDir)
	}

	if err := downloadAndExtractJaCoCoCli(context.Background(), zap.NewNop(), jacocoReleaseVersion, tmpDir); err != nil {
		t.Fatalf("download into fallback dir failed: %v", err)
	}

	workDir := chdirTempWorkdirWithExec(t)
	logFile := filepath.Join(workDir, "java-invocations.log")
	installFakeJava(t, fmt.Sprintf("printf '%%s\\n' \"$*\" >> %q\nexit 0", logFile))

	if err := MergeAndGenerateJacocoReport(context.Background(), zap.NewNop()); err != nil {
		t.Fatalf("MergeAndGenerateJacocoReport failed: %v", err)
	}

	// Verify both merge and report ran using the verified fallback jar.
	invocations, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("failed to read fake java log: %v", err)
	}
	expectedJar := filepath.Join(tmpDir, jacocoCliFileName)
	lines := strings.Split(strings.TrimSpace(string(invocations)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 java invocations (merge + report), got %d: %q", len(lines), string(invocations))
	}
	if !strings.Contains(lines[0], "-jar "+expectedJar+" merge") {
		t.Fatalf("unexpected merge invocation: %q", lines[0])
	}
	if !strings.Contains(lines[1], "-jar "+expectedJar+" report") {
		t.Fatalf("unexpected report invocation: %q", lines[1])
	}

	// Fallback temporary cache directory must be cleaned up after report finishes.
	if _, err := os.Stat(tmpDir); !os.IsNotExist(err) {
		t.Fatalf("expected fallback temp dir %s to be cleaned up, stat err = %v", tmpDir, err)
	}
}

func TestJaCoCoPreExecVerificationDetectsMidRunChange(t *testing.T) {
	saveAndRestoreDownloadSeams(t)
	saveAndRestoreUnixCacheSeams(t)

	jarBytes := []byte("PK\x03\x04valid-jar-before-change")
	jacocoExpectedSHA256 = sha256Hex(jarBytes)

	// Configure standalone persistent cache without prior PreProcess.
	base := t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil {
		t.Fatal(err)
	}
	lookupRootHomeFn = func() (string, error) { return "", errors.New("use base") }
	rootFallbackCacheBase = base
	userCacheDirFn = func() (string, error) { return base, nil }

	persistentDir, err := ensurePersistentJacocoCacheDir()
	if err != nil {
		t.Fatalf("ensurePersistentJacocoCacheDir failed: %v", err)
	}
	cliPath := filepath.Join(persistentDir, jacocoCliFileName)
	if err := os.WriteFile(cliPath, jarBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cliPath, 0o600); err != nil {
		t.Fatal(err)
	}

	// Standalone call (activeCacheDir is empty).
	setActiveJacocoCacheDir("", false)

	workDir := chdirTempWorkdirWithExec(t)
	reportMarker := filepath.Join(workDir, "report-ran")
	// Fake java modifies jacococli.jar during the merge step; report must be refused.
	installFakeJava(t, fmt.Sprintf(`
case " $* " in
  *" merge "*)
    printf 'modified-between-merge-and-report' > %q
    exit 0
    ;;
esac
: > %q
exit 0
`, cliPath, reportMarker))

	err = MergeAndGenerateJacocoReport(context.Background(), zap.NewNop())
	if err == nil {
		t.Fatal("expected MergeAndGenerateJacocoReport to refuse report after mid-run modification")
	}
	if _, statErr := os.Stat(reportMarker); !os.IsNotExist(statErr) {
		t.Fatalf("java report was executed despite mid-run modification (stat err: %v)", statErr)
	}
}
