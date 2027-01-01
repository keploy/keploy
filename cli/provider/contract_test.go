// Package provider wires CLI flags to Keploy services.
package provider

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	"go.uber.org/zap"
)

func TestContractFlags(t *testing.T) {
	for _, command := range []string{"generate", "download", "test"} {
		t.Run(command, func(t *testing.T) {
			viper.Reset()
			found := IsConfigFileFound
			t.Cleanup(func() { IsConfigFileFound = found; viper.Reset() })
			dir := t.TempDir()
			data := []byte("contract:\n  driven: provider\n  services: [shop]\n  tests: [users]\n  download: false\n")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "keploy.yml"), data, 0o600))
			cfg := config.New()
			c := NewCmdConfigurator(zap.NewNop(), cfg)
			cmd := &cobra.Command{Use: command}
			(&cobra.Command{Use: "contract"}).AddCommand(cmd)
			require.NoError(t, c.AddFlags(cmd))
			require.NoError(t, cmd.ParseFlags([]string{"--path", dir, "--config-path", dir}))
			require.NoError(t, c.PreProcessFlags(cmd))
			require.NoError(t, c.ValidateFlags(t.Context(), cmd))
			require.Equal(t, "provider", cfg.Contract.Driven)
			require.Equal(t, []string{"shop"}, cfg.Contract.Services)
			require.Equal(t, []string{"users"}, cfg.Contract.Tests)
			if command == "test" {
				require.False(t, cfg.Contract.Download)
				require.True(t, cfg.Contract.Generate)
			}
			require.NoError(t, cmd.ParseFlags([]string{"--driven", "consumer", "-s", "other", "-t", "orders"}))
			require.NoError(t, c.ValidateFlags(t.Context(), cmd))
			require.Equal(t, "consumer", cfg.Contract.Driven)
			require.Equal(t, []string{"other"}, cfg.Contract.Services)
			require.Equal(t, []string{"orders"}, cfg.Contract.Tests)
			require.NoError(t, cmd.ParseFlags([]string{"--driven", "typo"}))
			require.ErrorContains(t, c.ValidateFlags(t.Context(), cmd), "unknown contract mode")
		})
	}
}
