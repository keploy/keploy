package provider

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/spf13/cobra"
	"go.keploy.io/server/v3/config"
	"go.uber.org/zap"
)

func TestEnsureInstallationID_LazyAndRespectsDisableTele(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("KEPLOY_INDOCKER", "true")
	t.Setenv("INSTALLATION_ID", "")
	t.Setenv("KEPLOY_DISABLETELE", "")
	t.Setenv("DO_NOT_TRACK", "")

	keployYAML := filepath.Join(home, ".keploy", "keploy.yaml")

	// When telemetry is disabled (for example --disable-tele), no fallback ID
	// may be generated or persisted to disk.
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

	// When telemetry is enabled, the fallback ID is resolved lazily and reused.
	enabledCfg := config.New()
	enabledCfg.DisableTele = false
	spEnabled := NewServiceProvider(zap.NewNop(), enabledCfg)
	spEnabled.ensureInstallationID(context.Background())

	if len(enabledCfg.InstallationID) != 64 {
		t.Fatalf("DisableTele=false resolved InstallationID=%q (len %d), want 64-hex", enabledCfg.InstallationID, len(enabledCfg.InstallationID))
	}
	if _, err := os.Stat(keployYAML); err != nil {
		t.Fatalf("expected %s to be persisted on enabled run: %v", keployYAML, err)
	}

	// A second enabled invocation reads the persisted ID rather than minting a new one.
	secondCfg := config.New()
	secondCfg.DisableTele = false
	NewServiceProvider(zap.NewNop(), secondCfg).ensureInstallationID(context.Background())
	if secondCfg.InstallationID != enabledCfg.InstallationID {
		t.Fatalf("second enabled run got %q, want persisted %q", secondCfg.InstallationID, enabledCfg.InstallationID)
	}
}

func TestGetService_ResolvesInstallationIDLazilyAndHonorsDisableTele(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("KEPLOY_INDOCKER", "true")
	t.Setenv("INSTALLATION_ID", "")
	t.Setenv("KEPLOY_DISABLETELE", "")
	t.Setenv("DO_NOT_TRACK", "")

	keployDir := filepath.Join(home, ".keploy")
	keployYAML := filepath.Join(keployDir, "keploy.yaml")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// DisableTele=true: GetService must not resolve or persist a fallback ID.
	disabledCfg := config.New()
	disabledCfg.DisableTele = true
	_, _ = NewServiceProvider(zap.NewNop(), disabledCfg).GetService(ctx, "unknown-cmd")
	if disabledCfg.InstallationID != "" {
		t.Fatalf("GetService with DisableTele=true set InstallationID=%q, want empty", disabledCfg.InstallationID)
	}
	if _, err := os.Stat(keployYAML); !os.IsNotExist(err) {
		t.Fatalf("GetService with DisableTele=true must not create %s (stat err=%v)", keployYAML, err)
	}

	// DO_NOT_TRACK=1: GetService must not create ~/.keploy or persist a fallback ID.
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

	// DisableTele=false: GetService itself invokes ensureInstallationID and persists a 64-hex ID in 0700 ~/.keploy.
	enabledCfg := config.New()
	enabledCfg.DisableTele = false
	_, _ = NewServiceProvider(zap.NewNop(), enabledCfg).GetService(ctx, "unknown-cmd")
	if len(enabledCfg.InstallationID) != 64 {
		t.Fatalf("GetService with DisableTele=false set InstallationID=%q (len %d), want 64-hex", enabledCfg.InstallationID, len(enabledCfg.InstallationID))
	}
	if _, err := os.Stat(keployYAML); err != nil {
		t.Fatalf("expected GetService to persist %s: %v", keployYAML, err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Lstat(keployDir)
		if err != nil {
			t.Fatalf("lstat %s: %v", keployDir, err)
		}
		if got := fi.Mode().Perm(); got != 0o700 {
			t.Fatalf("GetService created %s with mode %04o, want 0700", keployDir, got)
		}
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
