//go:build !unix

package user

import (
	"errors"
	"fmt"
	"os"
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

func openConfigFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
}
