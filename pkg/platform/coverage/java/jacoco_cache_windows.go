//go:build windows

package java

import (
	"fmt"
	"os"
	"path/filepath"
)

// Package-internal seam overridable only in unit tests.
var userCacheDirFn = os.UserCacheDir

func jacocoCacheBaseDir() (string, error) {
	cacheDir, err := userCacheDirFn()
	if err != nil {
		return "", fmt.Errorf("failed to resolve user cache directory: %w", err)
	}
	if cacheDir == "" || !filepath.IsAbs(cacheDir) {
		return "", fmt.Errorf("user cache directory %q is not an absolute path", cacheDir)
	}
	return cacheDir, nil
}

// jacocoCacheDir returns the versioned persistent private JaCoCo CLI cache
// directory path (<base>/keploy/jacoco/<version>).
func jacocoCacheDir() (string, error) {
	base, err := jacocoCacheBaseDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "keploy", "jacoco", jacocoReleaseVersion), nil
}

// ensurePersistentJacocoCacheDir resolves, creates, and validates the
// persistent JaCoCo cache directory.
func ensurePersistentJacocoCacheDir() (string, error) {
	dir, err := jacocoCacheDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := verifyPrivateCacheDir(dir); err != nil {
		return "", err
	}
	return dir, nil
}

// resolveExistingPersistentJacocoCacheDir resolves and validates an existing
// persistent JaCoCo cache directory without creating directories.
func resolveExistingPersistentJacocoCacheDir() (string, error) {
	dir, err := jacocoCacheDir()
	if err != nil {
		return "", err
	}
	if err := verifyPrivateCacheDir(dir); err != nil {
		return "", err
	}
	return dir, nil
}

// createFallbackCacheDir creates a fresh temporary cache directory when the
// persistent cache directory cannot be used.
func createFallbackCacheDir() (string, error) {
	dir, err := os.MkdirTemp("", "keploy-jacoco-*")
	if err != nil {
		return "", err
	}
	if err := verifyPrivateCacheDir(dir); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// verifyPrivateCacheDir verifies that dir is an existing, non-symlink directory.
func verifyPrivateCacheDir(dir string) error {
	if dir == "" || !filepath.IsAbs(dir) {
		return fmt.Errorf("cache directory %q must be an absolute path", dir)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("cache directory %s is a symlink", dir)
	}
	if !fi.IsDir() {
		return fmt.Errorf("cache directory %s is not a directory", dir)
	}
	return nil
}

// verifyJaCoCoCli verifies that dir is a valid cache directory and that
// dir/jacococli.jar is a regular, non-symlink file whose contents match
// expectedSHA256.
func verifyJaCoCoCli(dir, expectedSHA256 string) error {
	if err := verifyPrivateCacheDir(dir); err != nil {
		return err
	}
	cliPath := filepath.Join(filepath.Clean(dir), jacocoCliFileName)
	lfi, err := os.Lstat(cliPath)
	if err != nil {
		return err
	}
	if lfi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("jacococli.jar at %s is a symlink", cliPath)
	}
	if !lfi.Mode().IsRegular() {
		return fmt.Errorf("jacococli.jar at %s is not a regular file", cliPath)
	}

	f, err := os.Open(cliPath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("failed to stat %s: %w", cliPath, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return fmt.Errorf("jacococli.jar at %s is not a regular file", cliPath)
	}
	if fi.Size() == 0 {
		return fmt.Errorf("jacococli.jar at %s is empty", cliPath)
	}
	if fi.Size() > jacocoMaxJarBytes {
		return fmt.Errorf("jacococli.jar at %s exceeds maximum allowed size of %d bytes", cliPath, jacocoMaxJarBytes)
	}

	return verifyReaderSHA256(f, cliPath, expectedSHA256)
}
