//go:build !unix

package user

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// EnsureHomeDir ensures dir (typically ~/.keploy or a directory under it)
// exists. POSIX mode bits are not enforced on non-Unix platforms.
func EnsureHomeDir(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return errors.New("keploy home directory path is empty")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("failed to create keploy directory %s: %w", dir, err)
	}
	return nil
}

func openKeployConfig(dir, name string) (*os.File, error) {
	if err := EnsureHomeDir(dir); err != nil {
		return nil, err
	}
	return os.OpenFile(filepath.Join(dir, name), os.O_RDWR|os.O_CREATE, 0o600)
}

func tempInstallationIDPath() string {
	dir := strings.TrimSpace(os.TempDir())
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, fmt.Sprintf("keploy-installation-id-%d", os.Getuid()))
}

func readTempInstallationIDFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errors.New("temp installation id path is not a regular file")
	}
	if fi.Size() < 0 || fi.Size() > maxTempInstallationIDBytes {
		return nil, errors.New("temp installation id file exceeds size limit")
	}
	b, err := io.ReadAll(io.LimitReader(f, maxTempInstallationIDBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxTempInstallationIDBytes {
		return nil, errors.New("temp installation id file exceeds size limit")
	}
	return b, nil
}
