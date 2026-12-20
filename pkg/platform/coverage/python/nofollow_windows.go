//go:build windows

package python

import "os"

// oNoFollow is 0 on Windows, where O_NOFOLLOW is not supported.
const oNoFollow = 0

// oNonBlock is 0 on Windows, where POSIX O_NONBLOCK does not apply.
const oNonBlock = 0

// isNonRegularOpenErr is false on Windows, where POSIX O_NOFOLLOW/EISDIR checks do not apply.
func isNonRegularOpenErr(error) bool { return false }

// verifySingleLink is a no-op on Windows.
func verifySingleLink(os.FileInfo) error { return nil }
