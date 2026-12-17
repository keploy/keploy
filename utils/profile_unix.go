//go:build !windows

package utils

import (
	"fmt"
	"os"
	"syscall"
)

const profileOpenExtraFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK

func verifyExistingProfileFile(f *os.File) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("profile path %q is not a regular file (mode %s)", f.Name(), fi.Mode())
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("profile path %q: unsupported stat metadata", f.Name())
	}
	if st.Nlink != 1 {
		return fmt.Errorf("profile path %q has %d hard links, want 1", f.Name(), st.Nlink)
	}
	if !IsOwnedByEffectiveOrSudoUser(st.Uid) {
		return fmt.Errorf("profile path %q is owned by uid %d, refusing overwrite", f.Name(), st.Uid)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		if err := f.Chmod(perm & 0o600); err != nil {
			return fmt.Errorf("profile path %q: tighten permissions: %w", f.Name(), err)
		}
	}
	return nil
}
