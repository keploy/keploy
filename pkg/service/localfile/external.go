package localfile

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// externalRunBaseOverride lets tests isolate external run-state writes inside
// t.TempDir() instead of the host user's cache directory.
var externalRunBaseOverride string

// SetExternalRunBaseForTest redirects ExternalRunDir to base until restore is
// called. For tests only.
func SetExternalRunBaseForTest(base string) (restore func()) {
	was := externalRunBaseOverride
	externalRunBaseOverride = base
	return func() { externalRunBaseOverride = was }
}

func externalRunBase() (string, error) {
	if externalRunBaseOverride != "" {
		return externalRunBaseOverride, nil
	}
	if cacheDir, err := os.UserCacheDir(); err == nil && strings.TrimSpace(cacheDir) != "" {
		return filepath.Join(cacheDir, "keploy", "run-state"), nil
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("keploy-run-state-%d", os.Getuid())), nil
}

func cleanSetRel(set string) (string, error) {
	s := strings.TrimSpace(set)
	if s == "" || strings.ContainsRune(s, '\x00') {
		return "", fmt.Errorf("invalid mock set name %q", set)
	}
	cleaned := filepath.Clean(filepath.FromSlash(s))
	if cleaned == "." || cleaned == ".." || filepath.IsAbs(cleaned) ||
		strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid mock set name %q", set)
	}
	return cleaned, nil
}

func canonicalDirKey(keployDir string) (string, error) {
	abs, err := filepath.Abs(keployDir)
	if err != nil {
		return "", err
	}
	if resolved, rerr := filepath.EvalSymlinks(abs); rerr == nil {
		abs = resolved
	}
	sum := sha256.Sum256([]byte(filepath.Clean(abs)))
	return hex.EncodeToString(sum[:16]), nil
}

// ExternalRunDir returns a deterministic, user-private directory outside
// keployDir (and outside the user's project tree) for per-run local artifacts
// such as last-replay-misses.yaml and last-replay-unfrozen.json.
func ExternalRunDir(keployDir, set string) (string, error) {
	if strings.TrimSpace(keployDir) == "" {
		return "", errors.New("keployDir is empty")
	}
	base, err := externalRunBase()
	if err != nil {
		return "", err
	}
	key, err := canonicalDirKey(keployDir)
	if err != nil {
		return "", err
	}
	relSet, err := cleanSetRel(set)
	if err != nil {
		return "", err
	}
	return filepath.Join(base, key, relSet), nil
}

// ExternalFilePath returns the deterministic external path for file belonging
// to (keployDir, set), outside the user's project directory.
func ExternalFilePath(keployDir, set, file string) (string, error) {
	if file == "" || strings.ContainsAny(file, `/\`) || file == "." || file == ".." {
		return "", fmt.Errorf("invalid external artifact filename %q", file)
	}
	dir, err := ExternalRunDir(keployDir, set)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, file), nil
}

// WriteExternal atomically writes data to ExternalFilePath(keployDir, set, file)
// using a 0700 parent directory and 0600 temporary file renamed into place,
// never creating or modifying any file inside the user's project directory.
func WriteExternal(logger *zap.Logger, keployDir, set, file string, data []byte) (string, error) {
	target, err := ExternalFilePath(keployDir, set, file)
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, TempPrefixOf(file)+"*.tmp")
	if err != nil {
		return "", err
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmp.Name())
		}
	}()
	_, werr := tmp.Write(data)
	if werr == nil {
		werr = tmp.Chmod(0o600)
	}
	if logger != nil {
		utils.RestoreFileOwnershipOf(logger, tmp, tmp.Name())
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		tempWritten(tmp.Name())
		werr = os.Rename(tmp.Name(), target)
	}
	if werr != nil {
		return "", werr
	}
	committed = true
	return target, nil
}

// ReadExternal reads up to maxBytes from ExternalFilePath(keployDir, set, file),
// refusing symlinks and non-regular files.
func ReadExternal(keployDir, set, file string, maxBytes int64) ([]byte, error) {
	target, err := ExternalFilePath(keployDir, set, file)
	if err != nil {
		return nil, err
	}
	fi, err := os.Lstat(target)
	if err != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("external artifact %s is not a regular file", file)
	}
	f, err := os.Open(target)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if maxBytes <= 0 {
		return io.ReadAll(f)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > maxBytes {
		return nil, fmt.Errorf("external artifact %s exceeds %d bytes", file, maxBytes)
	}
	return b, nil
}

// RemoveExternal removes ExternalFilePath(keployDir, set, file) if present.
func RemoveExternal(keployDir, set, file string) error {
	target, err := ExternalFilePath(keployDir, set, file)
	if err != nil {
		return err
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
