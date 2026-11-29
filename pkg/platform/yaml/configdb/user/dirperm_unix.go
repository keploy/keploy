//go:build unix

package user

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// fchmodFile tightens permissions on an open file or directory descriptor.
// Swappable in unit tests to verify fail-closed refusal when fchmod fails.
var fchmodFile = func(f *os.File, mode os.FileMode) error {
	return f.Chmod(mode)
}

// EnsureHomeDir ensures dir (typically ~/.keploy or a directory under it)
// exists as a real directory with owner-only permissions (0700). When the
// directory already exists with group or world bits set (for example 0755
// created by an older CLI), it tightens those bits via fchmod on an O_NOFOLLOW
// directory descriptor without adding owner write bits (e.g. 0555 -> 0500) and
// returns an error if tightening fails. Symlinks are never followed or
// chmodded through.
func EnsureHomeDir(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return errors.New("keploy home directory path is empty")
	}
	cleanDir := filepath.Clean(dir)
	cleanHome := filepath.Clean(HomeDir())

	if rel, err := filepath.Rel(cleanHome, cleanDir); err == nil &&
		rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		if err := ensureTopKeployDir(cleanHome); err != nil {
			return err
		}
		cur := cleanHome
		for _, seg := range strings.Split(rel, string(filepath.Separator)) {
			if seg == "" || seg == "." {
				continue
			}
			cur = filepath.Join(cur, seg)
			if err := ensureChildKeployDir(cur); err != nil {
				return err
			}
		}
		return nil
	}
	return ensureTopKeployDir(cleanDir)
}

func ensureTopKeployDir(dir string) error {
	exists, err := tightenDirNoFollow(dir)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("failed to create keploy directory %s: %w", dir, err)
	}
	_, err = tightenDirNoFollow(dir)
	return err
}

func ensureChildKeployDir(dir string) error {
	exists, err := tightenDirNoFollow(dir)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("failed to create keploy directory %s: %w", dir, err)
	}
	_, err = tightenDirNoFollow(dir)
	return err
}

// tightenDirNoFollow opens dir without following symlinks and strips any
// group/other permission bits via fchmod on the open directory descriptor.
// It returns (false, nil) only when dir does not exist.
func tightenDirNoFollow(dir string) (bool, error) {
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return false, nil
		}
		if errors.Is(err, syscall.ELOOP) {
			return true, fmt.Errorf("refusing to use symlinked keploy directory %s: %w", dir, err)
		}
		if errors.Is(err, syscall.ENOTDIR) {
			if lfi, lerr := os.Lstat(dir); lerr == nil && lfi.Mode()&os.ModeSymlink != 0 {
				return true, fmt.Errorf("refusing to use symlinked keploy directory %s: %w", dir, err)
			}
		}
		return true, fmt.Errorf("failed to open keploy directory %s: %w", dir, err)
	}
	f := os.NewFile(uintptr(fd), dir)
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return true, fmt.Errorf("failed to stat keploy directory %s: %w", dir, err)
	}
	if !fi.IsDir() {
		return true, fmt.Errorf("keploy path %s is not a directory", dir)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		// Clear group/other bits only — never add owner bits (for example,
		// turning an intentionally read-only 0555 directory into 0700).
		tight := perm & 0o700
		if cerr := fchmodFile(f, tight); cerr != nil {
			return true, fmt.Errorf("refusing to use keploy directory %s (mode %04o): failed to tighten permissions to %04o: %w", dir, perm, tight, cerr)
		}
	}
	return true, nil
}

// openConfigFile opens path without following symlinks, creating it owner-only
// (0600) and tightening any group/other bits on an existing file via fchmod.
func openConfigFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("refusing to write non-regular keploy config file %s", path)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		tight := perm & 0o600
		if cerr := fchmodFile(f, tight); cerr != nil {
			_ = f.Close()
			return nil, fmt.Errorf("refusing to write %s (mode %04o): failed to tighten permissions to %04o: %w", path, perm, tight, cerr)
		}
	}
	return f, nil
}
