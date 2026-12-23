//go:build !windows

package docker

import (
	"fmt"
	"math"
	"os"

	"go.keploy.io/server/v3/utils"
)

// profileGeteuid, profileGetuid, and profileGetgid are os.Geteuid, os.Getuid,
// and os.Getgid; tests swap them in to exercise both root-under-sudo and
// non-root caller paths without requiring root.
var (
	profileGeteuid = os.Geteuid
	profileGetuid  = os.Getuid
	profileGetgid  = os.Getgid
)

// profileCallerEnv returns SUDO_UID (and SUDO_GID when valid) for the host
// caller so a root keploy-agent container writes 0600 profile files owned by
// the non-root caller and can reopen them on subsequent runs.
//
// When the host CLI runs as root (e.g. under sudo or after ReexecWithSudo),
// only a valid non-zero SUDO_UID (1..math.MaxInt32) is forwarded; direct root
// invocations (no SUDO_UID, SUDO_UID=0, or invalid values) forward nothing.
// When the host CLI runs as a non-root user (e.g. docker group or macOS),
// SUDO_UID/SUDO_GID in the environment are ignored and the process's real
// UID/GID are forwarded instead.
func profileCallerEnv() []string {
	return profileCallerEnvFrom(
		profileGeteuid(),
		profileGetuid(),
		profileGetgid(),
		os.Getenv("SUDO_UID"),
		os.Getenv("SUDO_GID"),
	)
}

func profileCallerEnvFrom(euid, uid, gid int, sudoUID, sudoGID string) []string {
	if euid == 0 {
		u, ok := utils.ParseSudoUID(sudoUID)
		if !ok {
			return nil
		}
		envs := []string{fmt.Sprintf("SUDO_UID=%d", u)}
		if g, ok := utils.ParseSudoGID(sudoGID); ok {
			envs = append(envs, fmt.Sprintf("SUDO_GID=%d", g))
		}
		return envs
	}
	if uid <= 0 || uid > math.MaxInt32 {
		return nil
	}
	envs := []string{fmt.Sprintf("SUDO_UID=%d", uid)}
	if gid >= 0 && gid <= math.MaxInt32 {
		envs = append(envs, fmt.Sprintf("SUDO_GID=%d", gid))
	}
	return envs
}
