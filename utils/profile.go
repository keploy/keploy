package utils

import (
	"os"

	"go.uber.org/zap"
)

// OpenProfileFile opens path for pprof output with mode 0600, handing file
// ownership back to SUDO_UID (and SUDO_GID when set) only when this call
// created the file as root. Existing files are opened without os.O_CREATE
// (with O_NOFOLLOW|O_NONBLOCK on Unix), verified as single-link regular files
// owned by the effective user or SUDO_UID, tightened to 0600 on the open
// descriptor if group or other bits are set, and truncated.
func OpenProfileFile(logger *zap.Logger, path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|profileOpenExtraFlags, 0o600)
	if err == nil {
		RestoreFileOwnershipOf(logger, f, path)
		return f, nil
	}
	if !os.IsExist(err) {
		return nil, err
	}
	f, err = os.OpenFile(path, os.O_WRONLY|profileOpenExtraFlags, 0o600)
	if err != nil {
		return nil, err
	}
	if verr := verifyExistingProfileFile(f); verr != nil {
		_ = f.Close()
		return nil, verr
	}
	if terr := f.Truncate(0); terr != nil {
		_ = f.Close()
		return nil, terr
	}
	return f, nil
}
