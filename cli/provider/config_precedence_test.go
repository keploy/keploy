package provider

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// Config precedence (TEST-17/D38), pinned end-to-end through
// PreProcessFlags for appName — a string field reachable at every
// layer: --app-name flag > KEPLOY_APPNAME env > keploy.yml (with
// the <dir>.keploy.yml override merged over the base file) >
// unset. The StrictMockWindow env fold is a separate post-resolution
// override and is covered in pkg (strictwindow_env_test.go).
func TestConfigPrecedenceAppName(t *testing.T) {
	t.Cleanup(viper.Reset)
	t.Setenv(provenswitch.Env, "")

	for _, tc := range []struct {
		name string
		yml  string
		env  string // "" = unset via t.Setenv to empty (blank env is dropped)
		args []string
		want string
	}{
		{name: "keploy.yml only", yml: "appName: from-file\n", want: "from-file"},
		{name: "env only", env: "from-env", want: "from-env"},
		{name: "flag only", args: []string{"--app-name", "from-flag"}, want: "from-flag"},
		{name: "env beats file", yml: "appName: from-file\n", env: "from-env", want: "from-env"},
		{name: "flag beats env and file", yml: "appName: from-file\n", env: "from-env", args: []string{"--app-name", "from-flag"}, want: "from-flag"},
		{name: "blank env is unset, file stands", yml: "appName: from-file\n", want: "from-file"},
		{name: "nothing set", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			viper.Reset()
			savedFound := IsConfigFileFound
			t.Cleanup(func() { IsConfigFileFound = savedFound; viper.Reset() })
			IsConfigFileFound = false

			t.Setenv("KEPLOY_APPNAME", tc.env)

			cfg := config.New()
			cmd := newTestCmdForTest(t, cfg)
			args := append([]string{"--config-path", writeKeployYML(t, tc.yml)}, tc.args...)
			if err := cmd.ParseFlags(args); err != nil {
				t.Fatalf("ParseFlags(%q): %v", args, err)
			}
			c := NewCmdConfigurator(zap.NewNop(), cfg)
			if err := c.PreProcessFlags(cmd); err != nil {
				t.Fatalf("PreProcessFlags: %v", err)
			}
			if cfg.AppName != tc.want {
				t.Fatalf("cfg.AppName = %q, want %q", cfg.AppName, tc.want)
			}
		})
	}
}

// The <dir>.keploy.yml override in the application folder merges
// over the base keploy.yml: same config layer, later merge wins.
func TestConfigPrecedenceOverrideFile(t *testing.T) {
	t.Cleanup(viper.Reset)
	t.Setenv(provenswitch.Env, "")
	t.Setenv("KEPLOY_APPNAME", "")

	savedFound := IsConfigFileFound
	t.Cleanup(func() { IsConfigFileFound = savedFound; viper.Reset() })
	IsConfigFileFound = false

	proj := filepath.Join(t.TempDir(), "proj")
	if err := os.Mkdir(proj, 0o755); err != nil {
		t.Fatalf("mkdir proj: %v", err)
	}
	if err := os.WriteFile(filepath.Join(proj, "keploy.yml"), []byte("appName: base-file\n"), 0o600); err != nil {
		t.Fatalf("write keploy.yml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(proj, "proj.keploy.yml"), []byte("appName: override-file\n"), 0o600); err != nil {
		t.Fatalf("write override: %v", err)
	}
	t.Chdir(proj)

	cfg := config.New()
	cmd := newTestCmdForTest(t, cfg)
	// --config-path names a directory; Find looks for keploy.yml in it.
	args := []string{"--config-path", proj}
	if err := cmd.ParseFlags(args); err != nil {
		t.Fatalf("ParseFlags(%q): %v", args, err)
	}
	c := NewCmdConfigurator(zap.NewNop(), cfg)
	if err := c.PreProcessFlags(cmd); err != nil {
		t.Fatalf("PreProcessFlags: %v", err)
	}
	if cfg.AppName != "override-file" {
		t.Fatalf("cfg.AppName = %q, want override-file (override merges over base)", cfg.AppName)
	}
}
