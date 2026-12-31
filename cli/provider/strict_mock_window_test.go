package provider

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
	"go.keploy.io/server/v3/config"
	"go.uber.org/zap"
)

func TestPreProcessFlags_StrictMockWindowExplicitOff(t *testing.T) {
	cases := []struct {
		name            string
		yaml            string
		wantStrict      bool
		wantExplicitOff bool
	}{
		{
			name:            "explicit false in keploy.yml",
			yaml:            "test:\n  strictMockWindow: false\n",
			wantStrict:      false,
			wantExplicitOff: true,
		},
		{
			name:            "key missing in keploy.yml",
			yaml:            "test:\n  delay: 5\n",
			wantStrict:      true,
			wantExplicitOff: false,
		},
		{
			name:            "explicit true in keploy.yml",
			yaml:            "test:\n  strictMockWindow: true\n",
			wantStrict:      true,
			wantExplicitOff: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			viper.Reset()
			saved := IsConfigFileFound
			t.Cleanup(func() { IsConfigFileFound = saved; viper.Reset() })
			IsConfigFileFound = false

			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "keploy.yml"), []byte(tc.yaml), 0o600); err != nil {
				t.Fatalf("write keploy.yml: %v", err)
			}
			cfg := config.New()
			cmd := newRecordCmdForTest(t, cfg)
			if err := cmd.Flags().Set("configPath", dir); err != nil {
				t.Fatalf("set configPath: %v", err)
			}
			if err := NewCmdConfigurator(zap.NewNop(), cfg).PreProcessFlags(cmd); err != nil {
				t.Fatalf("PreProcessFlags: %v", err)
			}
			if cfg.Test.StrictMockWindow != tc.wantStrict {
				t.Fatalf("StrictMockWindow = %v, want %v", cfg.Test.StrictMockWindow, tc.wantStrict)
			}
			if cfg.Test.StrictMockWindowExplicitOff != tc.wantExplicitOff {
				t.Fatalf("StrictMockWindowExplicitOff = %v, want %v", cfg.Test.StrictMockWindowExplicitOff, tc.wantExplicitOff)
			}
		})
	}
}
