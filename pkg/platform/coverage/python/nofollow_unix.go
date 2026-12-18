//go:build !windows

package python

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// oNoFollow refuses a symbolic link at the final path component when opening
// .coveragerc so reading or updating it cannot follow a link to another file.
const oNoFollow = syscall.O_NOFOLLOW

// oNonBlock prevents opening a FIFO or device at .coveragerc from blocking
// before fstat verifies that the descriptor refers to a regular file.
const oNonBlock = syscall.O_NONBLOCK

// isNonRegularOpenErr reports whether err came from opening a symlink
// (O_NOFOLLOW -> ELOOP) or directory (O_RDWR -> EISDIR) at the target path.
func isNonRegularOpenErr(err error) bool {
	return errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EISDIR)
}

// verifySingleLink ensures an opened .coveragerc regular file has exactly one
// directory entry (link count 1) so updating it in place cannot modify another
// hardlinked path.
func verifySingleLink(fi os.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf(".coveragerc: unsupported stat metadata")
	}
	if st.Nlink != 1 {
		return fmt.Errorf(".coveragerc has %d links (refusing multi-link file)", uint64(st.Nlink))
	}
	return nil
}
