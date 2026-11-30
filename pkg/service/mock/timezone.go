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

// replayTimezoneEnv decides whether local replay should inject TZ=<recordedTZ>
// into the app child process and logs truthfully what time zone replay uses:
//   - Empty/unknown or invalid recorded timezone: injects nothing.
//   - DockerRun / DockerStart / DockerCompose / FromContainer: injects nothing
//     and logs plainly that container/compose replays use the container's own
//     time zone (never claiming "replaying under the recorded time zone").
//   - Windows native: injects nothing and logs one clear WARN explaining that
//     Windows replays keep the host time zone (Go and the JVM read the Windows
//     registry and the MSVC CRT parses IANA TZ names as UTC).
//   - Unix native (Linux/macOS): injects TZ=<recordedTZ> and logs the recorded
//     and host time zones.
func (m *mockService) replayTimezoneEnv(ctx context.Context, name, goos string) []string {
	recordedTZ := m.recordedTimezone(ctx, name)
	if recordedTZ == "" {
		return nil
	}
	if kind := m.replayCommandKind(); utils.IsDockerCmd(kind) {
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
			fmt.Sprintf("replaying under the recorded time zone %s (host is %s)", recordedTZ, hostTZ),
			zap.String("mock-set", name),
			zap.String("recorded_timezone", recordedTZ),
			zap.String("host_timezone", hostTZ),
		)
	} else {
		m.logger.Info(
			fmt.Sprintf("replaying under the recorded time zone %s", recordedTZ),
			zap.String("mock-set", name),
			zap.String("recorded_timezone", recordedTZ),
		)
	}
	return []string{"TZ=" + recordedTZ}
}
