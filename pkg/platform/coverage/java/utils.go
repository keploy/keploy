package java

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

const (
	// jacocoReleaseVersion is the CLI distribution PreProcess downloads.
	// The agent default in java.go is a different artifact (0.8.13 from the
	// local Maven repo) and is not this download.
	jacocoReleaseVersion = "0.8.12"

	// jacocoZipSHA256 is the sha256 of jacoco-0.8.12.zip. The same bytes are
	// published on GitHub releases and on Maven Central. The Maven Central
	// copy matches the sha1 Maven publishes beside it
	// (c77282468d7e311b7e3e4b03dc9a8c7837902b4b).
	jacocoZipSHA256 = "35cf2a2b8937659ecbc8d0d3902dfa7f55b7ed2250e82424036a3e1d12462cd7"

	// jacocoCliSHA256 is the sha256 of lib/jacococli.jar extracted from
	// jacoco-0.8.12.zip.
	jacocoCliSHA256 = "594c01125b84864a7fc5a9efab19b71b7de36b27346863f6d7cd0cd45400ceb0"

	// The 0.8.12 zip is about 4 MiB and lib/jacococli.jar is about 573 KiB.
	maxJacocoZipBytes     = 32 << 20
	maxJacocoJarBytes     = 8 << 20
	jacocoDownloadTimeout = 2 * time.Minute
	jacocoCLIEntry        = "lib/jacococli.jar"
	jacocoCliFileName     = "jacococli.jar"
)

// Package-internal seams overridable only in unit tests.
var (
	jacocoDownloadBaseURL   = "https://github.com/jacoco/jacoco/releases/download"
	jacocoExpectedZipSHA256 = jacocoZipSHA256
	jacocoExpectedSHA256    = jacocoCliSHA256
	jacocoHTTPClient        = &http.Client{Timeout: jacocoDownloadTimeout}
	jacocoMaxZipBytes       = int64(maxJacocoZipBytes)
	jacocoMaxJarBytes       = int64(maxJacocoJarBytes)

	jacocoCacheMu     sync.Mutex
	activeCacheDir    string
	activeCacheIsTemp bool

	errJacocoDigestMismatch = errors.New("jacococli.jar SHA-256 mismatch")
)

func setActiveJacocoCacheDir(dir string, isTemp bool) {
	jacocoCacheMu.Lock()
	oldDir := activeCacheDir
	oldIsTemp := activeCacheIsTemp
	activeCacheDir = dir
	activeCacheIsTemp = isTemp
	jacocoCacheMu.Unlock()

	if oldIsTemp && oldDir != "" && oldDir != dir {
		_ = os.RemoveAll(oldDir)
	}
}

func cleanupTempJacocoCacheDir(dir string) {
	if dir == "" {
		return
	}
	jacocoCacheMu.Lock()
	shouldRemove := activeCacheIsTemp && activeCacheDir == dir
	if shouldRemove {
		activeCacheDir = ""
		activeCacheIsTemp = false
	}
	jacocoCacheMu.Unlock()

	if shouldRemove {
		_ = os.RemoveAll(dir)
	}
}

func prepareJacocoCacheDir(logger *zap.Logger) (string, bool, error) {
	if logger == nil {
		logger = zap.NewNop()
	}

	dir, err := ensurePersistentJacocoCacheDir()
	if err == nil {
		if verifyErr := verifyJaCoCoCli(dir, jacocoExpectedSHA256); verifyErr == nil {
			setActiveJacocoCacheDir(dir, false)
			return dir, false, nil
		}
		writeErr := checkDirWritable(dir)
		if writeErr == nil {
			setActiveJacocoCacheDir(dir, false)
			return dir, false, nil
		}
		err = writeErr
	}

	logger.Debug("persistent jacoco cache directory unavailable; using temporary private directory", zap.Error(err))
	tmpDir, tmpErr := createFallbackCacheDir()
	if tmpErr != nil {
		return "", false, fmt.Errorf("failed to create fallback jacoco cache directory: %w", tmpErr)
	}
	setActiveJacocoCacheDir(tmpDir, true)
	return tmpDir, true, nil
}

func resolveActiveJacocoCacheDir() (string, bool, error) {
	jacocoCacheMu.Lock()
	dir := activeCacheDir
	isTemp := activeCacheIsTemp
	jacocoCacheMu.Unlock()

	if dir != "" {
		return dir, isTemp, nil
	}
	persistentDir, err := resolveExistingPersistentJacocoCacheDir()
	if err != nil {
		return "", false, err
	}
	return persistentDir, false, nil
}

func checkDirWritable(dir string) error {
	f, err := os.CreateTemp(dir, ".keploy-jacoco-probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	closeErr := f.Close()
	removeErr := os.Remove(name)
	if closeErr != nil {
		return closeErr
	}
	return removeErr
}

func verifyReaderSHA256(r io.Reader, pathLabel, expectedSHA256 string) error {
	wantSHA := strings.ToLower(strings.TrimSpace(expectedSHA256))
	if wantSHA == "" {
		return errors.New("expected jacococli.jar SHA-256 digest is empty")
	}

	hasher := sha256.New()
	n, err := io.Copy(hasher, io.LimitReader(r, jacocoMaxJarBytes+1))
	if err != nil {
		return fmt.Errorf("failed to hash %s: %w", pathLabel, err)
	}
	if n == 0 {
		return fmt.Errorf("jacococli.jar at %s is empty", pathLabel)
	}
	if n > jacocoMaxJarBytes {
		return fmt.Errorf("jacococli.jar at %s exceeds maximum allowed size of %d bytes", pathLabel, jacocoMaxJarBytes)
	}

	gotSHA := hex.EncodeToString(hasher.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(gotSHA), []byte(wantSHA)) != 1 {
		return fmt.Errorf("%w at %s: got %s, want %s", errJacocoDigestMismatch, pathLabel, gotSHA, wantSHA)
	}
	return nil
}

func verifyJaCoCoCliPath(cliPath, expectedSHA256 string) error {
	if cliPath == "" {
		return errors.New("jacococli.jar path is empty")
	}
	if filepath.Base(cliPath) != jacocoCliFileName {
		return fmt.Errorf("unexpected jacoco cli filename: %s", cliPath)
	}
	return verifyJaCoCoCli(filepath.Dir(cliPath), expectedSHA256)
}

func downloadAndExtractJaCoCoCli(ctx context.Context, logger *zap.Logger, version, dir string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	if version != jacocoReleaseVersion {
		return fmt.Errorf("JaCoCo %s has no pinned checksum; refusing to download a CLI that Keploy will execute", version)
	}
	if err := verifyPrivateCacheDir(dir); err != nil {
		return err
	}

	if err := verifyJaCoCoCli(dir, jacocoExpectedSHA256); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, errJacocoDigestMismatch) {
		return fmt.Errorf("refusing unverified cached jacoco cli: %w", err)
	}

	wantZipSHA := strings.ToLower(strings.TrimSpace(jacocoExpectedZipSHA256))
	if wantZipSHA == "" {
		return errors.New("expected jacoco distribution SHA-256 digest is empty")
	}
	wantJarSHA := strings.ToLower(strings.TrimSpace(jacocoExpectedSHA256))
	if wantJarSHA == "" {
		return errors.New("expected jacococli.jar SHA-256 digest is empty")
	}

	baseURL := strings.TrimRight(jacocoDownloadBaseURL, "/")
	downloadURL := fmt.Sprintf("%s/v%s/jacoco-%s.zip", baseURL, version, version)

	if err := installJaCoCoCLI(ctx, logger, jacocoHTTPClient, downloadURL, wantZipSHA, wantJarSHA, dir, jacocoMaxZipBytes, jacocoMaxJarBytes); err != nil {
		return err
	}

	cliPath := filepath.Join(filepath.Clean(dir), jacocoCliFileName)
	if err := verifyJaCoCoCli(dir, wantJarSHA); err != nil {
		_ = os.Remove(cliPath)
		return fmt.Errorf("installed jacococli.jar failed post-install verification: %w", err)
	}
	return nil
}

// installJaCoCoCLI downloads one JaCoCo distribution over HTTPS, verifies its
// sha256, and writes lib/jacococli.jar into dir. Both the archive digest and
// the extracted jar digest are required and verified before the jar is renamed
// into place. zipBytes and jarBytes bound the compressed zip and the extracted
// jar so a huge or expanding archive cannot fill the disk.
func installJaCoCoCLI(ctx context.Context, logger *zap.Logger, baseClient *http.Client, downloadURL, wantZipSHA256, wantJarSHA256, dir string, zipBytes, jarBytes int64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	if err := verifyPrivateCacheDir(dir); err != nil {
		return err
	}
	wantZipSHA := strings.ToLower(strings.TrimSpace(wantZipSHA256))
	if wantZipSHA == "" {
		return errors.New("expected jacoco distribution SHA-256 digest is empty")
	}
	wantJarSHA := strings.ToLower(strings.TrimSpace(wantJarSHA256))
	if wantJarSHA == "" {
		return errors.New("expected jacococli.jar SHA-256 digest is empty")
	}

	parsedURL, err := url.Parse(downloadURL)
	if err != nil || !strings.EqualFold(parsedURL.Scheme, "https") || parsedURL.Host == "" {
		return fmt.Errorf("refusing non-HTTPS jacoco download URL %q", downloadURL)
	}

	var client http.Client
	if baseClient != nil {
		client = *baseClient
	}
	if client.Timeout == 0 {
		client.Timeout = jacocoDownloadTimeout
	}
	origCheckRedirect := client.CheckRedirect
	client.CheckRedirect = func(redirectReq *http.Request, via []*http.Request) error {
		if redirectReq.URL == nil || !strings.EqualFold(redirectReq.URL.Scheme, "https") {
			return fmt.Errorf("refusing non-HTTPS redirect for jacoco download: %q", redirectReq.URL)
		}
		if origCheckRedirect != nil {
			return origCheckRedirect(redirectReq, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return fmt.Errorf("failed to build jacoco download request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to download jacoco distribution: %w", err)
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil {
			utils.LogError(logger, cerr, "failed to close response body")
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("JaCoCo download returned %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, zipBytes+1))
	if err != nil {
		return fmt.Errorf("failed to read jacoco distribution archive: %w", err)
	}
	if int64(len(body)) > zipBytes {
		return fmt.Errorf("JaCoCo download is larger than %d bytes", zipBytes)
	}
	sum := sha256.Sum256(body)
	gotZipSHA := hex.EncodeToString(sum[:])
	if subtle.ConstantTimeCompare([]byte(gotZipSHA), []byte(wantZipSHA)) != 1 {
		return fmt.Errorf("JaCoCo download hashed to sha256 %s, but the pinned distribution is %s; refusing to extract a CLI Keploy will execute", gotZipSHA, wantZipSHA)
	}
	return extractJaCoCoCLI(body, filepath.Join(filepath.Clean(dir), jacocoCliFileName), wantJarSHA, jarBytes)
}

func isExactJacocoCliEntry(name string) bool {
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") {
		return false
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			return false
		}
	}
	return path.Clean(name) == jacocoCLIEntry
}

// extractJaCoCoCLI writes the distribution's lib/jacococli.jar to cliPath
// with mode 0600 via a private temp file and atomic rename. The entry name is
// validated against traversal and duplicates and is never used as an output
// path. The extracted bytes must match wantJarSHA256 before the file is
// renamed into place.
func extractJaCoCoCLI(body []byte, cliPath, wantJarSHA256 string, jarBytes int64) error {
	wantJarSHA := strings.ToLower(strings.TrimSpace(wantJarSHA256))
	if wantJarSHA == "" {
		return errors.New("expected jacococli.jar SHA-256 digest is empty")
	}
	dir := filepath.Dir(cliPath)
	if err := verifyPrivateCacheDir(dir); err != nil {
		return err
	}

	zipReader, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return fmt.Errorf("failed to open jacoco zip archive: %w", err)
	}

	var member *zip.File
	for _, file := range zipReader.File {

		if strings.HasSuffix(file.Name, "jacococli.jar") {
			cliFile, err := file.Open()
			if err != nil {
				return err
			}
			defer func() {
				if err := cliFile.Close(); err != nil {
					utils.LogError(logger, err, "failed to close jacoco cli jar file")
				}
			}()

			outFile, err := os.Create(cliPath)
			if err != nil {
				return err
			}
			defer func() {
				if err := outFile.Close(); err != nil {
					utils.LogError(logger, err, "failed to close the output file for jacoco cli jar")
				}
			}()

			const maxCopyBytes = 100 << 20
			n, err := io.CopyN(outFile, cliFile, maxCopyBytes)
			if err != nil && err != io.ErrUnexpectedEOF {
				return err
			}
			if n == maxCopyBytes {
				return fmt.Errorf("jacococli.jar exceeds maximum allowed size of %d bytes", maxCopyBytes)


		if !isExactJacocoCliEntry(file.Name) {
			continue
		}
		if member != nil {
			return fmt.Errorf("jacoco archive contains duplicate %s entries", jacocoCLIEntry)
		}
		member = file
	}
	if member == nil {
		return fmt.Errorf("failed to find JaCoCo binaries in the distribution: %s is absent", jacocoCLIEntry)
	}
	if !member.Mode().IsRegular() {
		return fmt.Errorf("jacoco archive entry %s is not a regular file", jacocoCLIEntry)
	}
	if jarBytes > 0 && member.UncompressedSize64 > uint64(jarBytes) {
		return fmt.Errorf("%s claims %d uncompressed bytes, above the %d byte cap", jacocoCLIEntry, member.UncompressedSize64, jarBytes)
	}

	cliFile, err := member.Open()
	if err != nil {
		return fmt.Errorf("failed to open %s in archive: %w", jacocoCLIEntry, err)
	}
	defer func() { _ = cliFile.Close() }()

	outFile, err := os.CreateTemp(dir, ".jacococli-*.jar")
	if err != nil {
		return fmt.Errorf("failed to create temporary jacoco cli file: %w", err)
	}
	tmpName := outFile.Name()
	installed := false
	defer func() {
		if !installed {
			_ = outFile.Close()
			_ = os.Remove(tmpName)
		}
	}()

	if err := outFile.Chmod(0o600); err != nil {
		return fmt.Errorf("failed to set permissions on temporary jacoco cli file: %w", err)
	}

	hasher := sha256.New()
	n, err := io.Copy(io.MultiWriter(outFile, hasher), io.LimitReader(cliFile, jarBytes+1))
	if err != nil {
		return fmt.Errorf("failed to extract %s: %w", jacocoCLIEntry, err)
	}
	if n > jarBytes {
		return fmt.Errorf("%s is larger than %d bytes", jacocoCLIEntry, jarBytes)
	}
	if n == 0 {
		return errors.New("jacococli.jar is empty or corrupted")
	}

	gotJarSHA := hex.EncodeToString(hasher.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(gotJarSHA), []byte(wantJarSHA)) != 1 {
		return fmt.Errorf("downloaded %s SHA-256 mismatch: got %s, want %s", jacocoCLIEntry, gotJarSHA, wantJarSHA)
	}

	if err := outFile.Chmod(0o600); err != nil {
		return fmt.Errorf("failed to enforce permissions on temporary jacoco cli file: %w", err)
	}
	if err := outFile.Sync(); err != nil {
		return fmt.Errorf("failed to sync temporary jacoco cli file: %w", err)
	}
	if err := outFile.Close(); err != nil {
		return fmt.Errorf("failed to close temporary jacoco cli file: %w", err)
	}
	if err := verifyPrivateCacheDir(dir); err != nil {
		return err
	}

	// Rename atomically on Unix. If rename fails (e.g., an existing file at
	// cliPath on Windows), only accept the existing destination if it passes
	// full cryptographic and metadata verification; otherwise remove and retry.
	if err := os.Rename(tmpName, cliPath); err != nil {
		if verifyJaCoCoCli(dir, wantJarSHA) == nil {
			// installed stays false so deferred cleanup removes our temp file.
			return nil
		}
		if rmErr := os.Remove(cliPath); rmErr != nil && !os.IsNotExist(rmErr) {
			return rmErr
		}
		if err := os.Rename(tmpName, cliPath); err != nil {
			return fmt.Errorf("failed to install jacococli.jar: %w", err)
		}
	}
	installed = true
	return nil
}

func MergeAndGenerateJacocoReport(ctx context.Context, logger *zap.Logger) error {
	if logger == nil {
		logger = zap.NewNop()
	}

	jacocoPath, isTemp, err := resolveActiveJacocoCacheDir()
	if err != nil {
		logger.Debug("failed to resolve jacoco cache directory", zap.Error(err))
		return err
	}
	if isTemp {
		defer cleanupTempJacocoCacheDir(jacocoPath)
	}

	if err := verifyJaCoCoCli(jacocoPath, jacocoExpectedSHA256); err != nil {
		logger.Debug("failed to verify jacoco cli before merge", zap.Error(err))
		return err
	}

	jacocoCliPath := filepath.Join(filepath.Clean(jacocoPath), jacocoCliFileName)
	if err := MergeJacocoCoverageFiles(ctx, jacocoCliPath); err != nil {
		logger.Debug("failed to merge jacoco coverage data", zap.Error(err))
		return err
	}

	if err := verifyJaCoCoCli(jacocoPath, jacocoExpectedSHA256); err != nil {
		logger.Debug("failed to verify jacoco cli before report generation", zap.Error(err))
		return err
	}

	if err := generateJacocoReport(ctx, logger, jacocoCliPath); err != nil {
		logger.Debug("failed to generate jacoco report", zap.Error(err))
		return err
	}
	return nil
}

func MergeJacocoCoverageFiles(ctx context.Context, jacocoCliPath string) error {
	if err := verifyJaCoCoCliPath(jacocoCliPath, jacocoExpectedSHA256); err != nil {
		return fmt.Errorf("refusing to run unverified jacoco cli: %w", err)
	}

	// Find all .exec files in the target directory
	sourceFiles, err := filepath.Glob("target/*.exec")
	if err != nil {
		return fmt.Errorf("error finding coverage files: %w", err)
	}
	if len(sourceFiles) == 0 {
		return errors.New("no coverage files found")
	}

	// Construct the command arguments
	args := []string{
		"java",
		"-jar",
		jacocoCliPath,
		"merge",
	}

	args = append(args, sourceFiles...)

	// Specify the output file
	args = append(args, "--destfile", "target/keploy-e2e.exec")

	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("failed to merge coverage files: %w", err)
	}

	return nil
}

func generateJacocoReport(ctx context.Context, logger *zap.Logger, jacocoCliPath string) error {
	if err := verifyJaCoCoCliPath(jacocoCliPath, jacocoExpectedSHA256); err != nil {
		return fmt.Errorf("refusing to run unverified jacoco cli: %w", err)
	}

	reportDir := "target/site/keployE2E"

	// Ensure the report directory exists
	if err := utils.MkdirAllForUser(logger, reportDir, 0o755); err != nil {
		return fmt.Errorf("failed to create report directory: %w", err)
	}

	command := []string{
		"java",
		"-jar",
		jacocoCliPath,
		"report",
		"target/keploy-e2e.exec",
		"--classfiles",
		"target/classes",
		"--csv",
		reportDir + "/e2e.csv",
		"--html",
		reportDir,
	}

	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("failed to generate report: %w", err)
	}

	return nil
}
