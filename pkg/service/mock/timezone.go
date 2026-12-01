package mock

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"

	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// recordedAppTimezone derives the single IANA time zone name agreed upon by
// every application process (or container) that made recorded calls in this
// recording. DNS and connection-failure entries are ignored because they are
// not bound to a recorded app connection's process zone.
//
// Fail-closed rule: if no eligible calls were recorded, if any call's process
// zone was unknown/unreadable (including Windows, macOS without procfs, or JVM
// -Duser.timezone= overrides), or if any two calls disagree on the IANA zone,
// returns "" (unknown — never guesses keploy's own host zone).
func recordedAppTimezone(recorded []capturedMock) string {
	var agreed string
	observed := false
	for _, mk := range recorded {
		if mk.kind == string(models.DNS) || mk.kind == string(models.ConnectionFailure) {
			continue
		}
		observed = true
		tz := models.NormalizeIANAZone(mk.tz)
		if tz == "" {
			return ""
		}
		if agreed == "" {
			agreed = tz
		} else if agreed != tz {
			return ""
		}
	}
	if !observed {
		return ""
	}
	return agreed
}

// resolveHostTimezone returns the host process's current IANA time zone name
// for informational Unix replay logs, or "" when unreadable. It is NEVER used
// as the recorded zone during `keploy mock record`.
func resolveHostTimezone() string {
	return resolveHostTimezoneWith("/", runtime.GOOS, os.LookupEnv)
}

func resolveHostTimezoneWith(root, goos string, lookupEnv func(string) (string, bool)) string {
	var (
		tz  string
		set bool
	)
	if lookupEnv != nil {
		tz, set = lookupEnv("TZ")
	}
	if goos == "windows" {
		if !set || tz == "" {
			return ""
		}
		return models.NormalizeIANAZone(tz)
	}
	loc, err := learn.ReadZone(root, tz, set)
	if err != nil || loc == nil {
		return ""
	}
	name := loc.String()
	if name == "" && set {
		trimmed := strings.TrimPrefix(tz, ":")
		if trimmed == "" || trimmed == "UTC" || trimmed == "Etc/UTC" {
			name = "UTC"
		}
	}
	return models.NormalizeIANAZone(name)
}

func (m *mockService) replayCommandKind() utils.CmdType {
	if m.config == nil {
		return utils.Native
	}
	if m.config.FromContainer != "" {
		return utils.FromContainer
	}
	switch kind := utils.CmdType(m.config.CommandType); kind {
	case utils.Native, utils.DockerRun, utils.DockerStart, utils.DockerCompose, utils.FromContainer:
		return kind
	}
	cmd := m.userCommand.WholeUnredacted()
	if cmd == "" {
		cmd = m.config.Command
	}
	return utils.FindDockerCmd(cmd)
}

func (m *mockService) replayCommandString() string {
	if cmd := m.userCommand.WholeUnredacted(); cmd != "" {
		return cmd
	}
	if m.config != nil {
		return m.config.Command
	}
	return ""
}

// commandStartsContainer reports whether cmd invokes a docker/podman container
// command even when preceded by shell environment assignments or `env` /
// `sudo` / `doas` prefixes (e.g. `env X=1 docker run ...`, `FOO=1 docker run ...`).
func commandStartsContainer(cmd string) bool {
	if utils.IsDockerCmd(utils.FindDockerCmd(cmd)) {
		return true
	}
	fields := strings.Fields(cmd)
	for len(fields) > 0 {
		if utils.IsDockerCmd(utils.FindDockerCmd(strings.Join(fields, " "))) {
			return true
		}
		w := fields[0]
		switch {
		case w == "env" || w == "/usr/bin/env":
			fields = fields[1:]
			for len(fields) > 0 {
				arg := fields[0]
				if arg == "--" {
					fields = fields[1:]
					break
				}
				if arg == "-u" || arg == "--unset" || arg == "-C" || arg == "--chdir" {
					if len(fields) >= 2 {
						fields = fields[2:]
						continue
					}
					return false
				}
				if strings.HasPrefix(arg, "-") {
					fields = fields[1:]
					continue
				}
				if k, _, ok := strings.Cut(arg, "="); ok && k != "" {
					fields = fields[1:]
					continue
				}
				break
			}
		case w == "sudo" || w == "doas":
			fields = fields[1:]
			for len(fields) > 0 && strings.HasPrefix(fields[0], "-") {
				arg := fields[0]
				if arg == "--" {
					fields = fields[1:]
					break
				}
				fields = fields[1:]
				if arg == "-u" || arg == "-g" || arg == "-C" || arg == "-D" || arg == "--user" || arg == "--group" {
					if len(fields) > 0 {
						fields = fields[1:]
					}
				}
			}
		case strings.Contains(w, "=") && !strings.HasPrefix(w, "=") && !strings.HasPrefix(w, "-"):
			fields = fields[1:]
		default:
			return false
		}
	}
	return false
}

// replayTimezoneEnv decides whether local replay should inject TZ=<recordedTZ>
// into the app child process and logs truthfully what time zone replay uses:
//   - Empty/unknown or invalid recorded timezone: injects nothing.
//   - DockerRun / DockerStart / DockerCompose / FromContainer (including
//     `env X=1 docker run ...` and `FOO=1 docker run ...` forms): injects
//     nothing and logs plainly that container/compose replays run in the
//     container's own time zone.
//   - Windows native: injects nothing and logs one clear WARN explaining that
//     Windows replays keep the host time zone (Go and the JVM read the Windows
//     registry and the MSVC CRT parses IANA TZ names as UTC).
//   - Unix native (Linux/macOS): injects TZ=<recordedTZ> into the replayed
//     command and notes that wrapper commands launching containers still run
//     those containers in their own time zone.
func (m *mockService) replayTimezoneEnv(ctx context.Context, name, goos string) []string {
	recordedTZ := m.recordedTimezone(ctx, name)
	if recordedTZ == "" {
		return nil
	}
	kind := m.replayCommandKind()
	if utils.IsDockerCmd(kind) || commandStartsContainer(m.replayCommandString()) {
		m.logger.Info(
			fmt.Sprintf("mock set was recorded in time zone %s; container/compose replays run in the container's own time zone", recordedTZ),
			zap.String("mock-set", name),
			zap.String("recorded_timezone", recordedTZ),
			zap.String("command_type", string(kind)),
		)
		return nil
	}
	if goos == "windows" {
		m.logger.Warn(
			fmt.Sprintf("mock set was recorded in time zone %s; Windows replays keep the host time zone (TZ is not injected because Go and the JVM read the Windows registry and the MSVC CRT parses IANA TZ names as UTC)", recordedTZ),
			zap.String("mock-set", name),
			zap.String("recorded_timezone", recordedTZ),
		)
		return nil
	}
	hostTZ := resolveHostTimezone()
	if hostTZ != "" {
		m.logger.Info(
			fmt.Sprintf("passing TZ=%s to the replayed command (host is %s; wrapper commands that launch containers still run those containers in their own time zone)", recordedTZ, hostTZ),
			zap.String("mock-set", name),
			zap.String("recorded_timezone", recordedTZ),
			zap.String("host_timezone", hostTZ),
		)
	} else {
		m.logger.Info(
			fmt.Sprintf("passing TZ=%s to the replayed command (wrapper commands that launch containers still run those containers in their own time zone)", recordedTZ),
			zap.String("mock-set", name),
			zap.String("recorded_timezone", recordedTZ),
		)
	}
	return []string{"TZ=" + recordedTZ}
}
