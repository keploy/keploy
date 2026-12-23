//go:build !windows

package utils

import (
	"math"
	"os"
	"strconv"
	"strings"
)

// ParseSudoUID parses a SUDO_UID value into a positive 32-bit Unix UID
// (1..math.MaxInt32), trimming surrounding whitespace. It rejects 0,
// negative, non-numeric, or out-of-range values.
func ParseSudoUID(raw string) (uint32, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	uid, err := strconv.ParseUint(raw, 10, 32)
	if err != nil || uid == 0 || uid > math.MaxInt32 {
		return 0, false
	}
	return uint32(uid), true
}

// ParseSudoGID parses a SUDO_GID value into a non-negative 32-bit Unix GID
// (0..math.MaxInt32), trimming surrounding whitespace. It rejects empty,
// negative, non-numeric, or out-of-range values while allowing GID 0.
func ParseSudoGID(raw string) (uint32, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	gid, err := strconv.ParseUint(raw, 10, 32)
	if err != nil || gid > math.MaxInt32 {
		return 0, false
	}
	return uint32(gid), true
}

// IsOwnedByEffectiveOrSudoUser reports whether uid belongs to the current
// effective user or, when running as root under sudo, the invoking SUDO_UID.
func IsOwnedByEffectiveOrSudoUser(uid uint32) bool {
	euid := uint32(os.Geteuid())
	if uid == euid {
		return true
	}
	if euid == 0 {
		if sudoUID, ok := ParseSudoUID(os.Getenv("SUDO_UID")); ok && uid == sudoUID {
			return true
		}
	}
	return false
}
