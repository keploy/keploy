//go:build unix

package user

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// fchmodFile tightens permissions on an open file or directory descriptor.
// Swappable in unit tests to verify fail-closed refusal when fchmod fails.
var fchmodFile = func(f *os.File, mode os.FileMode) error {
	return f.Chmod(mode)
}

// geteuid, fchownFile, and isSameMount are swappable in unit tests, which run
// unprivileged.
var (
	geteuid     = os.Geteuid
	fchownFile  = func(f *os.File, uid, gid int) error { return f.Chown(uid, gid) }
	isSameMount = sameMount
)

// EnsureHomeDir ensures dir (typically ~/.keploy or a directory under it)
// exists as a real directory with owner-only permissions (0700). When the
// directory already exists with group or world bits set (for example 0755
// created by an older CLI), it tightens those bits via fchmod on an O_NOFOLLOW
// directory descriptor without adding owner write bits (e.g. 0555 -> 0500) and
// returns an error if tightening fails. Symlinks are never followed or
// chmodded through. Under sudo, a directory it creates is handed back to the
// user sudo ran keploy for (SUDO_UID:SUDO_GID), never to root, as enterprise's
// util.EnsureKeployHomeDir does.
func EnsureHomeDir(dir string) error {
	f, err := openHomeDir(dir)
	if err != nil {
		return err
	}
	return f.Close()
}

// openHomeDir is EnsureHomeDir that returns an O_NOFOLLOW handle on dir. It
// resolves the parent of the top directory (~/.keploy, or dir itself when dir
// is not under ~/.keploy) by path once, and from there makes, opens, checks,
// tightens and hands back each directory relative to its parent's handle
// (openat, mkdirat), so no path is resolved again between a check and what is
// done to what it checked, or between that and the file written in it.
func openHomeDir(dir string) (*os.File, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("keploy home directory path is empty")
	}
	cleanDir := filepath.Clean(dir)
	top := filepath.Clean(HomeDir())
	var segs []string
	if rel, err := filepath.Rel(top, cleanDir); err == nil &&
		rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		for _, seg := range strings.Split(rel, string(filepath.Separator)) {
			if seg != "" && seg != "." {
				segs = append(segs, seg)
			}
		}
	} else {
		top = cleanDir
	}
	parent, base := filepath.Dir(top), filepath.Base(top)
	if parent == top || base == "." || base == ".." || base == string(filepath.Separator) {
		return nil, fmt.Errorf("refusing to use %s as a keploy directory", top)
	}
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, fmt.Errorf("failed to create keploy directory %s: %w", parent, err)
	}
	pfd, err := unix.Open(parent, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("failed to open %s: %w", parent, err)
	}
	cur := os.NewFile(uintptr(pfd), parent)
	path := parent
	for _, seg := range append([]string{base}, segs...) {
		path = filepath.Join(path, seg)
		next, err := ensureDirAt(cur, seg, path)
		_ = cur.Close()
		if err != nil {
			return nil, err
		}
		cur = next
	}
	return cur, nil
}

// ensureDirAt opens (making it 0700 when absent) the directory name in
// parent without following a symlink, strips its group/other permission bits
// via fchmod on that descriptor, and hands it back to the invoking user when
// this call made it.
func ensureDirAt(parent *os.File, name, path string) (*os.File, error) {
	pfd := int(parent.Fd())
	created := false
	fd, err := openDirAt(pfd, name, path)
	if errors.Is(err, unix.ENOENT) {
		if merr := unix.Mkdirat(pfd, name, 0o700); merr == nil {
			created = true
		} else if !errors.Is(merr, unix.EEXIST) {
			return nil, fmt.Errorf("failed to create keploy directory %s: %w", path, merr)
		}
		fd, err = openDirAt(pfd, name, path)
	}
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("failed to stat keploy directory %s: %w", path, err)
	}
	if !fi.IsDir() {
		_ = f.Close()
		return nil, fmt.Errorf("keploy path %s is not a directory", path)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		// Clear group/other bits only — never add owner bits (for example,
		// turning an intentionally read-only 0555 directory into 0700).
		tight := perm & 0o700
		if cerr := fchmodFile(f, tight); cerr != nil {
			_ = f.Close()
			return nil, fmt.Errorf("refusing to use keploy directory %s (mode %04o): failed to tighten permissions to %04o: %w", path, perm, tight, cerr)
		}
	}
	if created {
		handBack(f)
	}
	return f, nil
}

// openDirAt opens name in the directory pfd as a directory, refusing a
// symlink. A missing name is an error that wraps unix.ENOENT.
func openDirAt(pfd int, name, path string) (int, error) {
	fd, err := unix.Openat(pfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err == nil {
		return fd, nil
	}
	if errors.Is(err, unix.ENOENT) {
		return -1, err
	}
	if errors.Is(err, unix.ELOOP) || isSymlinkAt(pfd, name) {
		return -1, fmt.Errorf("refusing to use symlinked keploy directory %s: %w", path, err)
	}
	return -1, fmt.Errorf("failed to open keploy directory %s: %w", path, err)
}

func isSymlinkAt(pfd int, name string) bool {
	var st unix.Stat_t
	return unix.Fstatat(pfd, name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK
}

// openKeployConfig opens name in dir (made as EnsureHomeDir makes it) relative
// to dir's handle and without following a symlink, creating it owner-only
// (0600) and handing it back to the invoking user under sudo when it creates
// it, and tightening any group/other bits on an existing file via fchmod.
func openKeployConfig(dir, name string) (*os.File, error) {
	d, err := openHomeDir(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = d.Close() }()
	path := filepath.Join(dir, name)
	dfd := int(d.Fd())
	created := false
	fd, err := unix.Openat(dfd, name, unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		fd, err = unix.Openat(dfd, name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
		if err == nil {
			created = true
		} else if errors.Is(err, unix.EEXIST) {
			fd, err = unix.Openat(dfd, name, unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		}
	}
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("refusing to write non-regular keploy config file %s", path)
	}
	if geteuid() == 0 {
		if err := checkRootConfigTarget(d, f, path); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		tight := perm & 0o600
		if cerr := fchmodFile(f, tight); cerr != nil {
			_ = f.Close()
			return nil, fmt.Errorf("refusing to write %s (mode %04o): failed to tighten permissions to %04o: %w", path, perm, tight, cerr)
		}
	}
	if created {
		handBack(f)
	}
	return f, nil
}

// checkRootConfigTarget refuses, when running as root (euid 0), to chmod,
// chown, or write a config file that has extra hard links (st_nlink != 1) or
// sits on a different mount than its parent directory. Both descriptors are
// fstat'ed directly; any stat or mount-check failure refuses closed.
func checkRootConfigTarget(dir, file *os.File, path string) error {
	var ds, fs unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &ds); err != nil {
		return fmt.Errorf("refusing to write keploy config file %s as root: failed to stat directory: %w", path, err)
	}
	if err := unix.Fstat(int(file.Fd()), &fs); err != nil {
		return fmt.Errorf("refusing to write keploy config file %s as root: failed to stat file: %w", path, err)
	}
	if fs.Nlink != 1 {
		return fmt.Errorf("refusing to write keploy config file %s as root: unexpected hard link count %d", path, fs.Nlink)
	}
	if ds.Dev != fs.Dev || !isSameMount(int(dir.Fd()), int(file.Fd())) {
		return fmt.Errorf("refusing to write keploy config file %s as root: file is on a different mount than its directory", path)
	}
	return nil
}

// invokingUser is the user and group sudo runs keploy for (SUDO_UID,
// SUDO_GID) when keploy runs as root under sudo. ok is false when there is no
// such user (not root, or no SUDO_UID/SUDO_GID that parse), and for SUDO_UID
// 0, so nothing is ever handed to root.
func invokingUser() (uid, gid int, ok bool) {
	if geteuid() != 0 {
		return 0, 0, false
	}
	uid, err := strconv.Atoi(strings.TrimSpace(os.Getenv("SUDO_UID")))
	if err != nil || uid <= 0 {
		return 0, 0, false
	}
	gid, err = strconv.Atoi(strings.TrimSpace(os.Getenv("SUDO_GID")))
	if err != nil || gid < 0 {
		return 0, 0, false
	}
	return uid, gid, true
}

// handBack gives f, which keploy just made as root under sudo, to the user
// sudo ran keploy for, through its descriptor, so a path swapped after it was
// made cannot redirect it. Best effort, as enterprise's EnsureKeployHomeDir: a
// sandbox that forbids chown must not fail the write.
func handBack(f *os.File) {
	if uid, gid, ok := invokingUser(); ok {
		_ = fchownFile(f, uid, gid)
	}
}

// tempInstallationIDPath returns the per-effective-user fallback path in
// os.TempDir() used when neither ~/.keploy/keploy.yaml nor boot_id is
// available. Using geteuid keeps the filename aligned with the ownership check
// in readTempInstallationIDFile.
func tempInstallationIDPath() string {
	dir := strings.TrimSpace(os.TempDir())
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, fmt.Sprintf("keploy-installation-id-%d", geteuid()))
}

// readTempInstallationIDFile opens path without following symlinks or blocking
// on non-regular files (such as FIFOs), verifies on the open descriptor that
// it is a regular file owned by the effective UID with no group or world
// permission bits and a bounded size, and reads at most
// maxTempInstallationIDBytes bytes from that descriptor.
func readTempInstallationIDFile(path string) ([]byte, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer func() { _ = f.Close() }()

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, errors.New("temp installation id path is not a regular file")
	}
	euid := geteuid()
	if euid < 0 || st.Uid != uint32(euid) {
		return nil, errors.New("temp installation id file has unexpected owner")
	}
	if st.Mode&0o077 != 0 {
		return nil, errors.New("temp installation id file has group or world permissions")
	}
	if st.Size < 0 || st.Size > maxTempInstallationIDBytes {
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
