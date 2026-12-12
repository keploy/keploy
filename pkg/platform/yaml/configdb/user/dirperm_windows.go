//go:build !unix

package user

import (
	"errors"
	"fmt"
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
