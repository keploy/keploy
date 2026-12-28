//go:build !windows

package java

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// Package-internal seams overridable only in unit tests.
var (
	geteuidFn             = os.Geteuid
	lookupRootHomeFn      = defaultLookupRootHome
	userCacheDirFn        = os.UserCacheDir
	goosFn                = func() string { return runtime.GOOS }
	rootFallbackCacheBase = "/var/cache"
)

func defaultLookupRootHome() (string, error) {
	u, err := user.LookupId("0")
	if err != nil {
		return "", err
	}
	if u == nil || u.HomeDir == "" || !filepath.IsAbs(u.HomeDir) {
		return "", errors.New("root home directory is unavailable or not absolute")
	}
	return u.HomeDir, nil
}

// jacocoCacheBaseDir returns the trusted parent cache base directory for the
// current effective UID without reading user-controlled environment variables
// when running as root.
func jacocoCacheBaseDir() (string, error) {
	if geteuidFn() == 0 {
		rootHome, err := lookupRootHomeFn()
		if err == nil && filepath.IsAbs(rootHome) {
			if goosFn() == "darwin" {
				return filepath.Join(rootHome, "Library", "Caches"), nil
			}
			return filepath.Join(rootHome, ".cache"), nil
		}
		if !filepath.IsAbs(rootFallbackCacheBase) {
			return "", errors.New("fallback root cache base directory is not absolute")
		}
		return rootFallbackCacheBase, nil
	}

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

// ensurePersistentJacocoCacheDir resolves, creates (with 0700 on leaf dirs),
// and validates the versioned persistent private JaCoCo cache directory.
func ensurePersistentJacocoCacheDir() (string, error) {
	dir, err := jacocoCacheDir()
	if err != nil {
		return "", err
	}
	base := filepath.Dir(filepath.Dir(filepath.Dir(dir)))
	return ensurePrivateCacheDir(base)
}

// resolveExistingPersistentJacocoCacheDir resolves and validates an existing
// versioned persistent private JaCoCo cache directory without creating dirs.
func resolveExistingPersistentJacocoCacheDir() (string, error) {
	dir, err := jacocoCacheDir()
	if err != nil {
		return "", err
	}
	base := filepath.Clean(filepath.Dir(filepath.Dir(filepath.Dir(dir))))
	euid := geteuidFn()

	baseFile, err := openOwnedDirAt(unix.AT_FDCWD, base, base, euid, true, 0, 0o022, false)
	if err != nil {
		return "", err
	}
	defer func() { _ = baseFile.Close() }()

	keployPath := filepath.Join(base, "keploy")
	keployFile, err := openOwnedDirAt(int(baseFile.Fd()), "keploy", keployPath, euid, false, 0, 0o022, false)
	if err != nil {
		return "", err
	}
	defer func() { _ = keployFile.Close() }()

	jacocoPath := filepath.Join(keployPath, "jacoco")
	jacocoFile, err := openOwnedDirAt(int(keployFile.Fd()), "jacoco", jacocoPath, euid, false, 0o700, 0o077, false)
	if err != nil {
		return "", err
	}
	defer func() { _ = jacocoFile.Close() }()

	versionPath := filepath.Join(jacocoPath, jacocoReleaseVersion)
	versionFile, err := openOwnedDirAt(int(jacocoFile.Fd()), jacocoReleaseVersion, versionPath, euid, false, 0o700, 0o077, false)
	if err != nil {
		return "", err
	}
	_ = versionFile.Close()

	return versionPath, nil
}

// ensurePrivateCacheDir validates base and ensures
// <base>/keploy/jacoco/<version> exists with euid ownership and non-symlink
// invariants. <base>/keploy may already exist with mode 0755 (no group/world
// write); jacoco and <version> require exact mode 0700.
func ensurePrivateCacheDir(base string) (string, error) {
	if base == "" || !filepath.IsAbs(base) {
		return "", fmt.Errorf("cache base directory %q must be an absolute path", base)
	}
	base = filepath.Clean(base)
	euid := geteuidFn()

	baseFile, err := openOrCreateBaseDir(base, euid)
	if err != nil {
		return "", err
	}
	defer func() { _ = baseFile.Close() }()

	keployPath := filepath.Join(base, "keploy")
	if err := unix.Mkdirat(int(baseFile.Fd()), "keploy", 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return "", &os.PathError{Op: "mkdir", Path: keployPath, Err: err}
	}
	keployFile, err := openOwnedDirAt(int(baseFile.Fd()), "keploy", keployPath, euid, false, 0, 0o022, false)
	if err != nil {
		return "", err
	}
	defer func() { _ = keployFile.Close() }()

	jacocoPath := filepath.Join(keployPath, "jacoco")
	if err := unix.Mkdirat(int(keployFile.Fd()), "jacoco", 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return "", &os.PathError{Op: "mkdir", Path: jacocoPath, Err: err}
	}
	jacocoFile, err := openOwnedDirAt(int(keployFile.Fd()), "jacoco", jacocoPath, euid, false, 0o700, 0o077, false)
	if err != nil {
		return "", err
	}
	defer func() { _ = jacocoFile.Close() }()

	versionPath := filepath.Join(jacocoPath, jacocoReleaseVersion)
	if err := unix.Mkdirat(int(jacocoFile.Fd()), jacocoReleaseVersion, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return "", &os.PathError{Op: "mkdir", Path: versionPath, Err: err}
	}
	versionFile, err := openOwnedDirAt(int(jacocoFile.Fd()), jacocoReleaseVersion, versionPath, euid, false, 0o700, 0o077, false)
	if err != nil {
		return "", err
	}
	_ = versionFile.Close()

	return versionPath, nil
}

// openOrCreateBaseDir opens base if it exists and passes ownership/mode checks.
// If base does not exist, it validates filepath.Dir(base) and creates base
// inside it with mode 0700 before opening and verifying base.
func openOrCreateBaseDir(base string, euid int) (*os.File, error) {
	f, err := openOwnedDirAt(unix.AT_FDCWD, base, base, euid, true, 0, 0o022, false)
	if err == nil {
		return f, nil
	}
	if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, unix.ENOENT) {
		return nil, err
	}

	parent := filepath.Dir(base)
	if parent == base {
		return nil, err
	}
	parentFile, pErr := openOwnedDirAt(unix.AT_FDCWD, parent, parent, euid, true, 0, 0o022, false)
	if pErr != nil {
		return nil, pErr
	}
	defer func() { _ = parentFile.Close() }()

	name := filepath.Base(base)
	if mErr := unix.Mkdirat(int(parentFile.Fd()), name, 0o700); mErr != nil && !errors.Is(mErr, unix.EEXIST) {
		return nil, &os.PathError{Op: "mkdir", Path: base, Err: mErr}
	}
	return openOwnedDirAt(int(parentFile.Fd()), name, base, euid, true, 0, 0o022, false)
}

// fallbackTempBaseDir returns the base directory for temporary fallback caches.
// When running as root, it ignores TMPDIR (which may point to a non-root user's
// directory under sudo -E) and always uses the system temporary directory.
func fallbackTempBaseDir() string {
	if geteuidFn() == 0 {
		if goosFn() == "darwin" {
			return "/private/tmp"
		}
		return "/tmp"
	}
	if goosFn() == "darwin" && filepath.Clean(os.TempDir()) == "/tmp" {
		return "/private/tmp"
	}
	return ""
}

// createFallbackCacheDir creates a fresh, unpredictable, 0700 euid-owned
// temporary cache directory when the persistent cache directory cannot be used.
func createFallbackCacheDir() (string, error) {
	dir, err := os.MkdirTemp(fallbackTempBaseDir(), "keploy-jacoco-*")
	if err != nil {
		return "", err
	}
	parent := filepath.Dir(dir)
	euid := geteuidFn()

	parentFile, err := openVerifiedAncestorChain(parent, euid)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	defer func() { _ = parentFile.Close() }()

	fd, err := openatRestarted(int(parentFile.Fd()), filepath.Base(dir), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", &os.PathError{Op: "open", Path: dir, Err: err}
	}
	f := os.NewFile(uintptr(fd), dir)
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("failed to stat fallback cache directory %s: %w", dir, err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 || int(st.Uid) != euid {
		_ = f.Close()
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("fallback cache directory %s failed ownership verification", dir)
	}
	if fi.Mode().Perm() != 0o700 {
		if err := unix.Fchmod(int(f.Fd()), 0o700); err != nil {
			_ = f.Close()
			_ = os.RemoveAll(dir)
			return "", fmt.Errorf("failed to enforce 0700 on fallback cache directory %s: %w", dir, err)
		}
	}
	_ = f.Close()

	if err := verifyPrivateCacheDir(dir); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// verifyPrivateCacheDir verifies that dir and its ancestor chain satisfy
// ownership, mode, and non-symlink invariants.
func verifyPrivateCacheDir(dir string) error {
	f, err := openVerifiedPrivateCacheDir(dir)
	if err != nil {
		return err
	}
	return f.Close()
}

// openVerifiedPrivateCacheDir walks every ancestor from "/" down to dir using
// openat(2) so intermediate components cannot be swapped via untrusted symlinks
// or writable non-sticky directories, and verifies via fstat that dir is a real
// directory owned by euid with exact mode 0700.
func openVerifiedPrivateCacheDir(dir string) (*os.File, error) {
	if dir == "" || !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("cache directory %q must be an absolute path", dir)
	}
	dir = filepath.Clean(dir)
	parent := filepath.Dir(dir)
	if parent == dir {
		return nil, fmt.Errorf("cache directory %q cannot be filesystem root", dir)
	}
	euid := geteuidFn()

	parentFile, err := openVerifiedAncestorChain(parent, euid)
	if err != nil {
		return nil, err
	}
	defer func() { _ = parentFile.Close() }()

	return openOwnedDirAt(int(parentFile.Fd()), filepath.Base(dir), dir, euid, false, 0o700, 0o077, false)
}

func openVerifiedAncestorChain(parent string, euid int) (*os.File, error) {
	rootFD, err := openatRestarted(unix.AT_FDCWD, "/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: "/", Err: err}
	}
	curFile := os.NewFile(uintptr(rootFD), "/")
	rootFI, err := curFile.Stat()
	if err != nil {
		_ = curFile.Close()
		return nil, fmt.Errorf("failed to stat /: %w", err)
	}
	if err := verifyDirStat("/", rootFI, euid, true, 0, 0o022, true); err != nil {
		_ = curFile.Close()
		return nil, err
	}

	if parent == "/" {
		return curFile, nil
	}

	parts := strings.Split(strings.TrimPrefix(parent, "/"), "/")
	curPath := "/"
	for i, comp := range parts {
		if comp == "" {
			continue
		}
		curPath = filepath.Join(curPath, comp)
		isImmediateParent := i == len(parts)-1

		nextFD, openErr := openatRestarted(int(curFile.Fd()), comp, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if openErr != nil {
			if !isImmediateParent && isRootOwnedSymlinkAt(int(curFile.Fd()), comp) {
				nextFD, openErr = openatRestarted(int(curFile.Fd()), comp, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
			}
			if openErr != nil {
				_ = curFile.Close()
				return nil, &os.PathError{Op: "open", Path: curPath, Err: openErr}
			}
		}

		nextFile := os.NewFile(uintptr(nextFD), curPath)
		fi, statErr := nextFile.Stat()
		if statErr != nil {
			_ = nextFile.Close()
			_ = curFile.Close()
			return nil, fmt.Errorf("failed to stat ancestor directory %s: %w", curPath, statErr)
		}
		if err := verifyDirStat(curPath, fi, euid, true, 0, 0o022, true); err != nil {
			_ = nextFile.Close()
			_ = curFile.Close()
			return nil, err
		}
		_ = curFile.Close()
		curFile = nextFile
	}
	return curFile, nil
}

func isRootOwnedSymlinkAt(dirfd int, name string) bool {
	var st unix.Stat_t
	if err := unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return false
	}
	return uint32(st.Mode)&unix.S_IFMT == unix.S_IFLNK && st.Uid == 0
}

// verifyJaCoCoCli verifies that dir is a private euid-owned 0700 directory and
// that dir/jacococli.jar is a regular, non-symlink, euid-owned file with no
// group/world permission bits whose contents match expectedSHA256.
func verifyJaCoCoCli(dir, expectedSHA256 string) error {
	dirFile, err := openVerifiedPrivateCacheDir(dir)
	if err != nil {
		return err
	}
	defer func() { _ = dirFile.Close() }()

	cliPath := filepath.Join(filepath.Clean(dir), jacocoCliFileName)
	var lst unix.Stat_t
	if err := unix.Fstatat(int(dirFile.Fd()), jacocoCliFileName, &lst, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return &os.PathError{Op: "lstat", Path: cliPath, Err: err}
	}
	if uint32(lst.Mode)&unix.S_IFMT == unix.S_IFLNK {
		return fmt.Errorf("jacococli.jar at %s is a symlink", cliPath)
	}
	if uint32(lst.Mode)&unix.S_IFMT != unix.S_IFREG {
		return fmt.Errorf("jacococli.jar at %s is not a regular file", cliPath)
	}

	fd, err := openatRestarted(int(dirFile.Fd()), jacocoCliFileName, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: cliPath, Err: err}
	}
	f := os.NewFile(uintptr(fd), cliPath)
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("failed to stat %s: %w", cliPath, err)
	}
	if err := verifyJaCoCoCliStat(cliPath, fi, geteuidFn()); err != nil {
		return err
	}

	return verifyReaderSHA256(f, cliPath, expectedSHA256)
}

func verifyJaCoCoCliStat(cliPath string, fi os.FileInfo, euid int) error {
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return fmt.Errorf("jacococli.jar at %s is not a regular file", cliPath)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("failed to verify ownership of %s", cliPath)
	}
	if int(st.Uid) != euid {
		return fmt.Errorf("jacococli.jar at %s is owned by uid %d, expected uid %d", cliPath, st.Uid, euid)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("jacococli.jar at %s has insecure mode %04o; must not have group or world permissions", cliPath, fi.Mode().Perm())
	}
	if fi.Size() == 0 {
		return fmt.Errorf("jacococli.jar at %s is empty", cliPath)
	}
	if fi.Size() > jacocoMaxJarBytes {
		return fmt.Errorf("jacococli.jar at %s exceeds maximum allowed size of %d bytes", cliPath, jacocoMaxJarBytes)
	}
	return nil
}

func lstatCheckNotSymlinkAt(dirfd int, name, fullPath string) error {
	if dirfd == unix.AT_FDCWD {
		lfi, err := os.Lstat(fullPath)
		if err != nil {
			return err
		}
		if lfi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("cache directory %s is a symlink", fullPath)
		}
		return nil
	}
	var st unix.Stat_t
	if err := unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return &os.PathError{Op: "lstat", Path: fullPath, Err: err}
	}
	if uint32(st.Mode)&unix.S_IFMT == unix.S_IFLNK {
		return fmt.Errorf("cache directory %s is a symlink", fullPath)
	}
	return nil
}

func openOwnedDirAt(dirfd int, name, fullPath string, euid int, orRoot bool, exactMode, deny os.FileMode, allowRootSticky bool) (*os.File, error) {
	if err := lstatCheckNotSymlinkAt(dirfd, name, fullPath); err != nil {
		return nil, err
	}

	fd, err := openatRestarted(dirfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: fullPath, Err: err}
	}
	f := os.NewFile(uintptr(fd), fullPath)
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("failed to stat cache directory %s: %w", fullPath, err)
	}
	if err := verifyDirStat(fullPath, fi, euid, orRoot, exactMode, deny, allowRootSticky); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func verifyDirStat(path string, fi os.FileInfo, euid int, orRoot bool, exactMode, deny os.FileMode, allowRootSticky bool) error {
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("cache directory %s is a symlink", path)
	}
	if !fi.IsDir() {
		return fmt.Errorf("cache directory %s is not a directory", path)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cache directory %s ownership could not be verified", path)
	}
	uid := int(st.Uid)
	if uid != euid && (!orRoot || uid != 0) {
		return fmt.Errorf("cache directory %s is owned by uid %d, expected uid %d", path, uid, euid)
	}
	perm := fi.Mode().Perm()
	if exactMode != 0 {
		if perm != exactMode {
			return fmt.Errorf("cache directory %s has mode %04o, expected %04o", path, perm, exactMode)
		}
		return nil
	}
	if perm&deny != 0 {
		if allowRootSticky && uid == 0 && fi.Mode()&os.ModeSticky != 0 {
			return nil
		}
		return fmt.Errorf("cache directory %s has insecure mode %04o", path, perm)
	}
	return nil
}

func openatRestarted(dirfd int, name string, flag int, perm uint32) (int, error) {
	for {
		fd, err := unix.Openat(dirfd, name, flag, perm)
		if !errors.Is(err, unix.EINTR) {
			return fd, err
		}
	}
}
