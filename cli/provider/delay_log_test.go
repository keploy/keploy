package provider

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/viper"
	"go.keploy.io/server/v3/config"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestDelayAnnouncementSuppressedWhenHealthURLOrTriggerExample(t *testing.T) {
	original := NativeCommandSupported
	t.Cleanup(func() { NativeCommandSupported = original })
	RegisterNativeCommandSupport(func(string, string) bool { return true })
	t.Cleanup(viper.Reset)
	cases := []struct {
		name           string
		args           []string
		example        string
		wantDelayLog   bool
		wantExampleLog bool
	}{
		{
			name:           "health_url_set_suppresses_delay_and_trigger_example",
			args:           []string{"--base-path", "http://127.0.0.1:8080", "--delay", "5", "--health-url", "http://localhost:8081/healthz"},
			example:        "keploy cloud replay --trigger=https://example.com",
			wantDelayLog:   false,
			wantExampleLog: false,
		},
		{
			name:           "no_health_url_prints_delay_but_never_trigger_example",
			args:           []string{"--base-path", "http://127.0.0.1:8080", "--delay", "5"},
			example:        "keploy cloud replay --trigger=https://example.com",
			wantDelayLog:   true,
			wantExampleLog: false,
		},
		{
			name:           "no_health_url_prints_normal_example",
			args:           []string{"--base-path", "http://127.0.0.1:8080", "--delay", "5"},
			example:        "keploy test -c \"./app\" --delay 10",
			wantDelayLog:   true,
			wantExampleLog: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			viper.Reset()
			core, logs := observer.New(zap.InfoLevel)
			logger := zap.New(core)
			cfg := config.New()
			cmd := newTestCmdForTest(t, cfg)
			cmd.Example = tc.example
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "keploy", "test-set-0", "tests"), 0o755); err != nil {
				t.Fatalf("mkdir test-set-0: %v", err)
			}
			args := append([]string{"--config-path", writeKeployYML(t, ""), "--path", dir}, tc.args...)
			if err := cmd.ParseFlags(args); err != nil {
				t.Fatalf("ParseFlags(%q): %v", args, err)
			}
			c := NewCmdConfigurator(logger, cfg)
			if err := c.PreProcessFlags(cmd); err != nil {
				t.Fatalf("PreProcessFlags: %v", err)
			}
			if err := c.ValidateFlags(context.Background(), cmd); err != nil {
				t.Fatalf("ValidateFlags: %v", err)
			}

			var sawDelay, sawExample bool
			for _, entry := range logs.All() {
				if strings.Contains(entry.Message, "Delay is set to") {
					sawDelay = true
				}
				if strings.Contains(entry.Message, "Example usage:") {
					sawExample = true
				}
			}
			if sawDelay != tc.wantDelayLog {
				t.Errorf("sawDelay=%v, want %v (logs=%v)", sawDelay, tc.wantDelayLog, logs.All())
			}
			if sawExample != tc.wantExampleLog {
				t.Errorf("sawExample=%v, want %v (logs=%v)", sawExample, tc.wantExampleLog, logs.All())
			}
		})
	}
}
