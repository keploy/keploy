package provider

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"go.keploy.io/server/v3/config"
	"go.uber.org/zap"
)

func TestEnsureInstallationID_LazyAndRespectsDisableTele(t *testing.T) {
	const hostID = "31b6af4fa06650c85cf7e197dd0398d0e1dc51a027362a36d87dec51c5aa0ee6"
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("KEPLOY_INDOCKER", "true")
	t.Setenv("INSTALLATION_ID", hostID)
	t.Setenv("KEPLOY_DISABLETELE", "")
	t.Setenv("DO_NOT_TRACK", "")

	keployYAML := filepath.Join(home, ".keploy", "keploy.yaml")

	// When telemetry is disabled (for example --disable-tele), no ID is
	// resolved and nothing is written to disk.
	disabledCfg := config.New()
	disabledCfg.DisableTele = true
	spDisabled := NewServiceProvider(zap.NewNop(), disabledCfg)
	spDisabled.ensureInstallationID(context.Background())

	if disabledCfg.InstallationID != "" {
		t.Fatalf("DisableTele=true resolved InstallationID=%q, want empty", disabledCfg.InstallationID)
	}
	if _, err := os.Stat(keployYAML); !os.IsNotExist(err) {
		t.Fatalf("DisableTele=true must not create %s (stat err=%v)", keployYAML, err)
	}

	// When telemetry is enabled inside a keploy-started container, the
	// host-passed INSTALLATION_ID is resolved without writing keploy.yaml.
	enabledCfg := config.New()
	enabledCfg.DisableTele = false
	spEnabled := NewServiceProvider(zap.NewNop(), enabledCfg)
	spEnabled.ensureInstallationID(context.Background())

	if enabledCfg.InstallationID != hostID {
		t.Fatalf("DisableTele=false resolved InstallationID=%q, want %q", enabledCfg.InstallationID, hostID)
	}
	if _, err := os.Stat(keployYAML); !os.IsNotExist(err) {
		t.Fatalf("ensureInstallationID must not write %s (stat err=%v)", keployYAML, err)
	}

	// When no host INSTALLATION_ID is passed in container mode, send no ID
	// and never mint or persist a fallback ID.
	t.Setenv("INSTALLATION_ID", "")
	emptyCfg := config.New()
	emptyCfg.DisableTele = false
	NewServiceProvider(zap.NewNop(), emptyCfg).ensureInstallationID(context.Background())
	if emptyCfg.InstallationID != "" {
		t.Fatalf("container without INSTALLATION_ID resolved %q, want empty", emptyCfg.InstallationID)
	}
	if _, err := os.Stat(keployYAML); !os.IsNotExist(err) {
		t.Fatalf("missing ID must not create %s (stat err=%v)", keployYAML, err)
	}
}

func TestGetService_ResolvesInstallationIDLazilyAndHonorsDisableTele(t *testing.T) {
	const hostID = "31b6af4fa06650c85cf7e197dd0398d0e1dc51a027362a36d87dec51c5aa0ee6"
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("KEPLOY_INDOCKER", "true")
	t.Setenv("INSTALLATION_ID", hostID)
	t.Setenv("KEPLOY_DISABLETELE", "")
	t.Setenv("DO_NOT_TRACK", "")

	keployDir := filepath.Join(home, ".keploy")
	keployYAML := filepath.Join(keployDir, "keploy.yaml")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// DisableTele=true: GetService must not resolve an ID or touch ~/.keploy.
	disabledCfg := config.New()
	disabledCfg.DisableTele = true
	_, _ = NewServiceProvider(zap.NewNop(), disabledCfg).GetService(ctx, "unknown-cmd")
	if disabledCfg.InstallationID != "" {
		t.Fatalf("GetService with DisableTele=true set InstallationID=%q, want empty", disabledCfg.InstallationID)
	}
	if _, err := os.Stat(keployYAML); !os.IsNotExist(err) {
		t.Fatalf("GetService with DisableTele=true must not create %s (stat err=%v)", keployYAML, err)
	}

	// DO_NOT_TRACK=1: GetService must not resolve an ID or create ~/.keploy.
	t.Run("DO_NOT_TRACK=1", func(t *testing.T) {
		t.Setenv("DO_NOT_TRACK", "1")
		dntCfg := config.New()
		_, _ = NewServiceProvider(zap.NewNop(), dntCfg).GetService(ctx, "unknown-cmd")
		if dntCfg.InstallationID != "" {
			t.Fatalf("GetService with DO_NOT_TRACK=1 set InstallationID=%q, want empty", dntCfg.InstallationID)
		}
		if _, err := os.Lstat(keployDir); !os.IsNotExist(err) {
			t.Fatalf("GetService with DO_NOT_TRACK=1 must not create %s (stat err=%v)", keployDir, err)
		}
	})

	// DisableTele=false: GetService resolves the host-passed ID without
	// creating ~/.keploy/keploy.yaml.
	enabledCfg := config.New()
	enabledCfg.DisableTele = false
	_, _ = NewServiceProvider(zap.NewNop(), enabledCfg).GetService(ctx, "unknown-cmd")
	if enabledCfg.InstallationID != hostID {
		t.Fatalf("GetService with DisableTele=false set InstallationID=%q, want %q", enabledCfg.InstallationID, hostID)
	}
	if _, err := os.Lstat(keployDir); !os.IsNotExist(err) {
		t.Fatalf("GetService must not create %s when resolving InstallationID (stat err=%v)", keployDir, err)
	}
}

func TestHonorTelemetryOptOut_FlagValueRespected(t *testing.T) {
	t.Setenv("DO_NOT_TRACK", "")
	newCmd := func(args ...string) *cobra.Command {
		cmd := &cobra.Command{Use: "config"}
		cmd.Flags().Bool("disable-tele", false, "")
		if err := cmd.ParseFlags(args); err != nil {
			t.Fatalf("ParseFlags(%v): %v", args, err)
		}
		return cmd
	}

	// Explicit --disable-tele=false must keep telemetry enabled even when the env var is set.
	t.Setenv("KEPLOY_DISABLETELE", "true")
	cfgFalse := config.New()
	NewCmdConfigurator(zap.NewNop(), cfgFalse).HonorTelemetryOptOut(newCmd("--disable-tele=false"))
	if cfgFalse.DisableTele {
		t.Fatal("explicit --disable-tele=false must not disable telemetry")
	}

	// Explicit --disable-tele=true disables telemetry.
	t.Setenv("KEPLOY_DISABLETELE", "")
	cfgTrue := config.New()
	NewCmdConfigurator(zap.NewNop(), cfgTrue).HonorTelemetryOptOut(newCmd("--disable-tele=true"))
	if !cfgTrue.DisableTele {
		t.Fatal("explicit --disable-tele=true must disable telemetry")
	}

	// Unchanged flag falls back to KEPLOY_DISABLETELE=true.
	t.Setenv("KEPLOY_DISABLETELE", "true")
	cfgEnv := config.New()
	NewCmdConfigurator(zap.NewNop(), cfgEnv).HonorTelemetryOptOut(newCmd())
	if !cfgEnv.DisableTele {
		t.Fatal("KEPLOY_DISABLETELE=true must disable telemetry when flag is unset")
	}

	// DO_NOT_TRACK=1 disables telemetry even when flag is unset.
	t.Setenv("KEPLOY_DISABLETELE", "")
	t.Setenv("DO_NOT_TRACK", "1")
	cfgDNT := config.New()
	NewCmdConfigurator(zap.NewNop(), cfgDNT).HonorTelemetryOptOut(newCmd())
	if !cfgDNT.DisableTele {
		t.Fatal("DO_NOT_TRACK=1 must disable telemetry")
	}
}
