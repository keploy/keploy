package java

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

	// The 0.8.12 zip is about 4 MiB and lib/jacococli.jar is about 573 KiB.
	maxJacocoZipBytes     = 32 << 20
	maxJacocoJarBytes     = 8 << 20
	jacocoDownloadTimeout = 2 * time.Minute
	jacocoCLIEntry        = "lib/jacococli.jar"
)

func downloadAndExtractJaCoCoCli(ctx context.Context, logger *zap.Logger, version, dir string) error {
	cliPath := filepath.Join(dir, "jacococli.jar")
	if st, err := os.Stat(cliPath); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
		return nil
	}
	if version != jacocoReleaseVersion {
		return fmt.Errorf("JaCoCo %s has no pinned checksum; refusing to download a CLI that Keploy will execute", version)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	downloadURL := fmt.Sprintf("https://github.com/jacoco/jacoco/releases/download/v%s/jacoco-%s.zip", version, version)
	client := &http.Client{Timeout: jacocoDownloadTimeout}
	return installJaCoCoCLI(ctx, logger, client, downloadURL, jacocoZipSHA256, dir, maxJacocoZipBytes, maxJacocoJarBytes)
}

// installJaCoCoCLI downloads one JaCoCo distribution, checks its sha256, and
// writes lib/jacococli.jar into dir. The digest is checked before any jar is
// written. zipBytes and jarBytes bound the compressed zip and the extracted
// jar so a huge or expanding archive cannot fill the disk.
func installJaCoCoCLI(ctx context.Context, logger *zap.Logger, client *http.Client, downloadURL, wantSHA256, dir string, zipBytes, jarBytes int64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if client == nil {
		client = &http.Client{Timeout: jacocoDownloadTimeout}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			utils.LogError(logger, err, "failed to close response body")
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("JaCoCo download returned %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, zipBytes+1))
	if err != nil {
		return err
	}
	if int64(len(body)) > zipBytes {
		return fmt.Errorf("JaCoCo download is larger than %d bytes", zipBytes)
	}
	sum := sha256.Sum256(body)
	if got := hex.EncodeToString(sum[:]); got != strings.ToLower(wantSHA256) {
		return fmt.Errorf("JaCoCo download hashed to sha256 %s, but the pinned distribution is %s; refusing to extract a CLI Keploy will execute", got, strings.ToLower(wantSHA256))
	}
	return extractJaCoCoCLI(body, filepath.Join(dir, "jacococli.jar"), jarBytes)
}

// extractJaCoCoCLI writes the distribution's lib/jacococli.jar to cliPath.
// The entry name is not used as a path, so a zip member that climbs out of
// the archive cannot choose where the jar is written.
func extractJaCoCoCLI(body []byte, cliPath string, jarBytes int64) error {
	zipReader, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return err
	}
	var member *zip.File
	for _, file := range zipReader.File {
		if filepath.ToSlash(filepath.Clean(file.Name)) == jacocoCLIEntry {
			member = file
			break
		}
	}
	if member == nil {
		return fmt.Errorf("failed to find JaCoCo binaries in the distribution: %s is absent", jacocoCLIEntry)
	}
	if member.UncompressedSize64 > uint64(jarBytes) {
		return fmt.Errorf("%s claims %d uncompressed bytes, above the %d byte cap", jacocoCLIEntry, member.UncompressedSize64, jarBytes)
	}
	cliFile, err := member.Open()
	if err != nil {
		return err
	}
	defer func() {
		_ = cliFile.Close()
	}()

	dir := filepath.Dir(cliPath)
	outFile, err := os.CreateTemp(dir, ".jacococli-*.jar")
	if err != nil {
		return err
	}
	tmpName := outFile.Name()
	installed := false
	defer func() {
		if !installed {
			_ = outFile.Close()
			_ = os.Remove(tmpName)
		}
	}()
	n, err := io.Copy(outFile, io.LimitReader(cliFile, jarBytes+1))
	if err != nil {
		return err
	}
	if n > jarBytes {
		return fmt.Errorf("%s is larger than %d bytes", jacocoCLIEntry, jarBytes)
	}
	if n == 0 {
		return fmt.Errorf("jacococli.jar is empty or corrupted")
	}
	if err := outFile.Chmod(0o644); err != nil {
		return err
	}
	if err := outFile.Close(); err != nil {
		return err
	}
	// Rename first: on Unix it replaces the destination atomically, so a
	// report starting in another process never sees the CLI missing. If it
	// fails, a concurrent install may have won the race, so keep a usable
	// jar instead of deleting it out from under that report; only an empty
	// leftover is removed and replaced.
	if err := os.Rename(tmpName, cliPath); err != nil {
		if st, statErr := os.Stat(cliPath); statErr == nil && st.Mode().IsRegular() && st.Size() > 0 {
			// installed stays false, so the deferred cleanup drops our temp.
			return nil
		}
		if rmErr := os.Remove(cliPath); rmErr != nil && !os.IsNotExist(rmErr) {
			return rmErr
		}
		if err := os.Rename(tmpName, cliPath); err != nil {
			return err
		}
	}
	installed = true
	return nil
}

func jacocoCacheDir() string {
	if uid := os.Geteuid(); uid >= 0 {
		return filepath.Join(os.TempDir(), fmt.Sprintf("jacoco-%d", uid))
	}
	return filepath.Join(os.TempDir(), "jacoco")
}

func MergeAndGenerateJacocoReport(ctx context.Context, logger *zap.Logger) error {
	jacocoPath := jacocoCacheDir()
	jacocoCliPath := filepath.Join(jacocoPath, "jacococli.jar")
	err := MergeJacocoCoverageFiles(ctx, jacocoCliPath)
	if err == nil {
		err = generateJacocoReport(ctx, logger, jacocoCliPath)
		if err != nil {
			logger.Debug("failed to generate jacoco report", zap.Error(err))
		}
	} else {
		logger.Debug("failed to merge jacoco coverage data", zap.Error(err))
	}
	if err != nil {
		return err
	}
	return nil
}

func MergeJacocoCoverageFiles(ctx context.Context, jacocoCliPath string) error {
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
