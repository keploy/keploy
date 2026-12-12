package user

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.uber.org/zap"
)

// withMachineID makes the OS machine id raw (or err) for one test.
func withMachineID(t *testing.T, raw string, err error) {
	t.Helper()
	old := machineID
	machineID = func() (string, error) { return raw, err }
	t.Cleanup(func() { machineID = old })
}

func withTempHome(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if runtime.GOOS == "windows" {
		t.Setenv("HOMEDRIVE", "")
		t.Setenv("HOMEPATH", "")
		t.Setenv("USERPROFILE", dir)
	} else {
		t.Setenv("HOME", dir)
	}
	t.Setenv("KEPLOY_DISABLETELE", "")
	t.Setenv("DO_NOT_TRACK", "")
	return dir
}

// The installation id is the keyed hash of the OS machine id, never the id:
// the expected value is HMAC-SHA256("keploy") keyed by the id, computed
// apart (Python's hmac), which is what machineid.ProtectedID("keploy") gives.
func TestGetInstallationIDSendsAKeyedHashOfTheMachineID(t *testing.T) {
	const raw = "3f2c9a1b7d4e4c0f9a6b2d8e1c5f7a90"
	const want = "31b6af4fa06650c85cf7e197dd0398d0e1dc51a027362a36d87dec51c5aa0ee6"
	for _, tc := range []struct {
		name     string
		inDocker string
		raw      string
		err      error
		envID    string
		want     string
	}{
		{name: "a machine id is sent hashed", raw: raw, want: want},
		{name: "a container keploy started sends the host's id as given", inDocker: "true", raw: "container-id", envID: want, want: want},
		{name: "KEPLOY_INDOCKER other than true reads the machine", inDocker: "1", raw: raw, envID: "host-id", want: want},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withTempHome(t)
			t.Setenv("KEPLOY_INDOCKER", tc.inDocker)
			t.Setenv("INSTALLATION_ID", tc.envID)
			withMachineID(t, tc.raw, tc.err)
			db := New(zap.NewNop(), nil)
			got, err := db.GetInstallationID(context.Background())
			if err != nil {
				t.Fatalf("GetInstallationID: %v", err)
			}
			if got != tc.want {
				t.Fatalf("GetInstallationID = %q, want %q", got, tc.want)
			}
			if looked := db.LookupInstallationID(context.Background()); looked != got {
				t.Fatalf("LookupInstallationID = %q, want %q", looked, got)
			}
		})
	}
}

// Single-path rule: when no OS machine id is available (or KEPLOY_INDOCKER=true
// carries no host INSTALLATION_ID), GetInstallationID and LookupInstallationID
// both return "" and never mint, read, or write a fallback ID (even if an old
// keploy.yaml happens to contain an installationID).
func TestGetInstallationIDReturnsEmptyWhenOSMachineIDUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name     string
		inDocker string
		raw      string
		err      error
		envID    string
	}{
		{name: "empty machine id", raw: ""},
		{name: "whitespace machine id", raw: "  \t\n"},
		{name: "machine id error", raw: "", err: errors.New("no machine id")},
		{name: "container with no INSTALLATION_ID", inDocker: "true", raw: "container-id", envID: ""},
		{name: "container with whitespace INSTALLATION_ID", inDocker: "true", raw: "container-id", envID: "   "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := withTempHome(t)
			t.Setenv("KEPLOY_INDOCKER", tc.inDocker)
			t.Setenv("INSTALLATION_ID", tc.envID)
			withMachineID(t, tc.raw, tc.err)

			db := New(zap.NewNop(), nil)
			got, err := db.GetInstallationID(context.Background())
			if err != nil {
				t.Fatalf("GetInstallationID: %v", err)
			}
			if got != "" {
				t.Fatalf("GetInstallationID = %q, want empty", got)
			}
			if looked := db.LookupInstallationID(context.Background()); looked != "" {
				t.Fatalf("LookupInstallationID = %q, want empty", looked)
			}
			if _, statErr := os.Lstat(filepath.Join(home, ".keploy")); !os.IsNotExist(statErr) {
				t.Fatalf("GetInstallationID created ~/.keploy (stat err=%v)", statErr)
			}

			// Even if a pre-existing keploy.yaml holds a legacy installationID,
			// it must not be used as a fallback source over the OS machine id.
			if err := db.WriteKeployConfig(&KeployConfig{InstallationID: "legacy-yaml-id"}); err != nil {
				t.Fatalf("WriteKeployConfig: %v", err)
			}
			if got2, err := db.GetInstallationID(context.Background()); err != nil || got2 != "" {
				t.Fatalf("GetInstallationID with legacy keploy.yaml = (%q, %v), want (\"\", nil)", got2, err)
			}
			if looked2 := db.LookupInstallationID(context.Background()); looked2 != "" {
				t.Fatalf("LookupInstallationID with legacy keploy.yaml = %q, want empty", looked2)
			}
		})
	}
}

// Two machines get two ids, and one machine the same id on every run.
func TestInstallationIDNamesEachMachineApart(t *testing.T) {
	a, b := installationID("machine-a"), installationID("machine-b")
	if a == b {
		t.Fatalf("two machine ids gave one installation id %q", a)
	}
	if again := installationID("machine-a"); again != a {
		t.Fatalf("one machine id gave %q, then %q", a, again)
	}
	if len(a) != 64 {
		t.Fatalf("installation id %q is %d characters, want the 64 of a hex SHA-256", a, len(a))
	}
}

func TestWriteKeployConfigEnforcesOwnerOnlyHomeDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX directory permission modes")
	}

	t.Run("fresh-home-creates-0700-dir-and-0600-file", func(t *testing.T) {
		home := withTempHome(t)
		if err := New(zap.NewNop(), nil).WriteKeployConfig(&KeployConfig{UpdatePrompt: "2026-12-12"}); err != nil {
			t.Fatalf("WriteKeployConfig: %v", err)
		}
		dirInfo, err := os.Lstat(filepath.Join(home, ".keploy"))
		if err != nil {
			t.Fatalf("lstat ~/.keploy: %v", err)
		}
		if got := dirInfo.Mode().Perm(); got != 0o700 {
			t.Fatalf("~/.keploy mode = %04o, want 0700", got)
		}
		fileInfo, err := os.Lstat(filepath.Join(home, ".keploy", "keploy.yaml"))
		if err != nil {
			t.Fatalf("lstat keploy.yaml: %v", err)
		}
		if got := fileInfo.Mode().Perm(); got != 0o600 {
			t.Fatalf("keploy.yaml mode = %04o, want 0600", got)
		}
	})

	t.Run("tightens-existing-0755-dir-to-0700", func(t *testing.T) {
		home := withTempHome(t)
		dir := filepath.Join(home, ".keploy")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		if err := New(zap.NewNop(), nil).WriteKeployConfig(&KeployConfig{UpdatePrompt: "2026-12-12"}); err != nil {
			t.Fatalf("WriteKeployConfig: %v", err)
		}
		dirInfo, err := os.Lstat(dir)
		if err != nil {
			t.Fatalf("lstat ~/.keploy: %v", err)
		}
		if got := dirInfo.Mode().Perm(); got != 0o700 {
			t.Fatalf("~/.keploy mode after WriteKeployConfig = %04o, want 0700", got)
		}
	})

	t.Run("readonly-0555-tightens-to-0500-without-adding-write-bit", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores directory write bits")
		}
		home := withTempHome(t)
		dir := filepath.Join(home, ".keploy")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatalf("chmod 0555: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

		err := New(zap.NewNop(), nil).WriteKeployConfig(&KeployConfig{UpdatePrompt: "2026-12-12"})
		if err == nil {
			t.Fatal("WriteKeployConfig succeeded on read-only 0555 ~/.keploy, want error")
		}
		dirInfo, statErr := os.Lstat(dir)
		if statErr != nil {
			t.Fatalf("lstat ~/.keploy: %v", statErr)
		}
		if got := dirInfo.Mode().Perm(); got != 0o500 {
			t.Fatalf("read-only ~/.keploy mode = %04o, want 0500", got)
		}
	})

	t.Run("refuses-symlinked-keploy-home-dir-without-chmod-or-write", func(t *testing.T) {
		home := withTempHome(t)
		target := t.TempDir()
		if err := os.Chmod(target, 0o755); err != nil {
			t.Fatalf("chmod target: %v", err)
		}
		link := filepath.Join(home, ".keploy")
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		err := New(zap.NewNop(), nil).WriteKeployConfig(&KeployConfig{UpdatePrompt: "2026-12-12"})
		if err == nil {
			t.Fatal("WriteKeployConfig succeeded through symlinked ~/.keploy, want refusal")
		}
		targetInfo, statErr := os.Lstat(target)
		if statErr != nil {
			t.Fatalf("lstat target: %v", statErr)
		}
		if got := targetInfo.Mode().Perm(); got != 0o755 {
			t.Fatalf("symlink target mode changed to %04o, want 0755 untouched", got)
		}
		if _, statErr := os.Lstat(filepath.Join(target, "keploy.yaml")); !os.IsNotExist(statErr) {
			t.Fatalf("WriteKeployConfig wrote keploy.yaml through symlink into target (stat err=%v)", statErr)
		}
	})

	t.Run("refuses-symlinked-keploy-yaml", func(t *testing.T) {
		home := withTempHome(t)
		dir := filepath.Join(home, ".keploy")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		canary := filepath.Join(t.TempDir(), "canary.yaml")
		if err := os.WriteFile(canary, []byte("untouched\n"), 0o644); err != nil {
			t.Fatalf("write canary: %v", err)
		}
		if err := os.Symlink(canary, filepath.Join(dir, "keploy.yaml")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		err := New(zap.NewNop(), nil).WriteKeployConfig(&KeployConfig{UpdatePrompt: "2026-12-12"})
		if err == nil {
			t.Fatal("WriteKeployConfig succeeded through symlinked keploy.yaml, want refusal")
		}
		got, readErr := os.ReadFile(canary)
		if readErr != nil {
			t.Fatalf("read canary: %v", readErr)
		}
		if string(got) != "untouched\n" {
			t.Fatalf("canary overwritten through symlink: %q", string(got))
		}
	})
}

func TestGetInstallationIDReturnsEmptyWhenTelemetryOff(t *testing.T) {
	cases := []struct {
		name string
		cfg  *config.Config
		env  map[string]string
	}{
		{name: "cfg.DisableTele", cfg: &config.Config{DisableTele: true}},
		{name: "KEPLOY_DISABLETELE with nil cfg", env: map[string]string{"KEPLOY_DISABLETELE": "true"}},
		{name: "KEPLOY_DISABLETELE with default cfg", cfg: config.New(), env: map[string]string{"KEPLOY_DISABLETELE": "true"}},
		{name: "DO_NOT_TRACK=1 with nil cfg", env: map[string]string{"DO_NOT_TRACK": "1"}},
		{name: "DO_NOT_TRACK=true with default cfg", cfg: config.New(), env: map[string]string{"DO_NOT_TRACK": "true"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := withTempHome(t)
			t.Setenv("KEPLOY_INDOCKER", "")
			t.Setenv("INSTALLATION_ID", "")
			withMachineID(t, "3f2c9a1b7d4e4c0f9a6b2d8e1c5f7a90", nil)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			db := New(zap.NewNop(), tc.cfg)
			got, err := db.GetInstallationID(context.Background())
			if err != nil {
				t.Fatalf("GetInstallationID: %v", err)
			}
			if got != "" {
				t.Fatalf("GetInstallationID while telemetry off = %q, want empty", got)
			}
			if looked := db.LookupInstallationID(context.Background()); looked != "" {
				t.Fatalf("LookupInstallationID while telemetry off = %q, want empty", looked)
			}
			if _, statErr := os.Lstat(filepath.Join(home, ".keploy")); !os.IsNotExist(statErr) {
				t.Fatalf("GetInstallationID while telemetry off created ~/.keploy (stat err=%v)", statErr)
			}
		})
	}
}
