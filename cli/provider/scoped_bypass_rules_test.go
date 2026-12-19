package provider

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.keploy.io/server/v3/config"
	"go.uber.org/zap"
)

// keploy record and keploy test drop deprecated bypassRules from keploy.yml
// (mock.real replaces them) and refuse --pass-through-ports.
func TestScopedBypassRulesStayOutOfTheKernel(t *testing.T) {
	original := NativeCommandSupported
	t.Cleanup(func() { NativeCommandSupported = original })
	RegisterNativeCommandSupport(func(string, string) bool { return true })
	t.Cleanup(viper.Reset)

	const scoped = "bypassRules:\n  - host: api.example.com\n    port: 443\n  - port: 7003\n  - path: /v1/health\n    port: 8080\n"
	for _, command := range []string{"record", "test"} {
		for _, tc := range []struct {
			name    string
			yml     string
			args    []string
			refused string
		}{
			{"host and path rules dropped", scoped, nil, ""},
			{"pass-through-ports flag refused", scoped, []string{"--pass-through-ports", "7002"}, "mock.real"},
			{"port-only rule on mysql port dropped", "mysqlPorts: [3307]\nbypassRules:\n  - port: 3307\n", nil, ""},
		} {
			t.Run(command+" "+tc.name, func(t *testing.T) {
				viper.Reset()
				dir := t.TempDir()
				t.Chdir(dir)
				if err := os.WriteFile(filepath.Join(dir, "keploy.yml"), []byte(tc.yml), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(dir, "keploy"), 0o755); err != nil {
					t.Fatal(err)
				}
				cfg := config.New()
				c := NewCmdConfigurator(zap.NewNop(), cfg)
				root := &cobra.Command{Use: "keploy"}
				cmd := &cobra.Command{Use: command}
				root.AddCommand(cmd)
				if err := c.AddFlags(cmd); err != nil {
					t.Fatalf("AddFlags: %v", err)
				}
				args := append([]string{"--config-path", dir, "-c", "python app.py", "-p", dir}, tc.args...)
				if err := cmd.ParseFlags(args); err != nil {
					t.Fatalf("ParseFlags: %v", err)
				}
				if err := c.PreProcessFlags(cmd); err != nil {
					t.Fatalf("PreProcessFlags: %v", err)
				}
				err := c.ValidateFlags(context.Background(), cmd)
				if tc.refused != "" {
					if err == nil || !strings.Contains(err.Error(), tc.refused) {
						t.Fatalf("ValidateFlags = %v, want a refusal naming %s", err, tc.refused)
					}
					return
				}
				if err != nil {
					t.Fatalf("ValidateFlags: %v", err)
				}
				if got := config.GetByPassPorts(cfg); len(got) != 0 {
					t.Errorf("the kernel's ports = %v, want empty (bypassRules dropped)", got)
				}
				if len(cfg.BypassRules) != 0 {
					t.Errorf("bypassRules = %+v, want empty (bypassRules dropped)", cfg.BypassRules)
				}
			})
		}
	}
}
