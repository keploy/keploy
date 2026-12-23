//go:build !windows

package tls

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// holdRunLock creates dir's lock file and holds an exclusive flock on it until
// the file is closed: by remove, or by the kernel when the process exits. The
// lock is taken on a file under another name and the file then renamed into
// place, so the lock file is never seen unlocked while its run lives.
func holdRunLock(dir string) (*os.File, error) {
	f, err := os.CreateTemp(dir, "."+runLockName+"-*")
	if err != nil {
		return nil, err
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		err = os.Rename(f.Name(), filepath.Join(dir, runLockName))
	}
	if err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return nil, err
	}
	return f, nil
}

// runEnded reports whether dir's run has ended: its lock file is there and the
// flock on it is free. When it has, the caller holds the lock until release.
func runEnded(dir string) (release func(), ended bool) {
	f, err := os.Open(filepath.Join(dir, runLockName))
	if err != nil {
		return nil, false
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, false
	}
	return func() { _ = f.Close() }, true
}

// ownedByThisUser reports whether this process's user owns path. The temp
// directory is shared: a directory another user made under this user's name
// is not this user's to remove.
func ownedByThisUser(path string) bool {
	fi, err := os.Lstat(path)
	if err != nil {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}

// chmodDirNoFollow opens dir with O_DIRECTORY|O_NOFOLLOW|O_CLOEXEC, verifies
// ownership by the effective user, and applies mode via fchmod on the open
// descriptor so a symlink at dir is never followed.
func chmodDirNoFollow(dir string, mode os.FileMode) error {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("refusing to chmod directory %q owned by uid %d (expected %d)", dir, st.Uid, os.Geteuid())
	}
	return unix.Fchmod(fd, uint32(mode.Perm()))
}

// chmodExportDir applies mode to a Docker shared-volume export path using
// fchmod on an open directory descriptor. It tries chmodDirNoFollow first; if
// dir is a single-hop symlink owned by the current effective user pointing to a
// real directory also owned by the current effective user, it applies fchmod to
// that target directory. Symlinks or directories owned by another UID are
// refused.
func chmodExportDir(dir string, mode os.FileMode) error {
	err := chmodDirNoFollow(dir, mode)
	if err == nil {
		return nil
	}
	if !errors.Is(err, unix.ENOTDIR) && !errors.Is(err, unix.ELOOP) {
		return err
	}
	var lst unix.Stat_t
	if lerr := unix.Lstat(dir, &lst); lerr != nil {
		return err
	}
	if lst.Mode&unix.S_IFMT != unix.S_IFLNK {
		return err
	}
	if int(lst.Uid) != os.Geteuid() {
		return fmt.Errorf("refusing to chmod symlink %q owned by uid %d (expected %d)", dir, lst.Uid, os.Geteuid())
	}
	target, rerr := os.Readlink(dir)
	if rerr != nil {
		return rerr
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(dir), target)
	}
	return chmodDirNoFollow(target, mode)
}
