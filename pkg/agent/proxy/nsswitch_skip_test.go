package proxy

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestSkipNsswitchForTest(t *testing.T) {
	origPath := nsSwitchConfig
	origSkip := SkipNsswitchForTest
	t.Cleanup(func() {
		nsSwitchConfig = origPath
		SkipNsswitchForTest = origSkip
	})

	t.Run("skip_enabled_leaves_nsswitch_untouched", func(t *testing.T) {
		nssPath := filepath.Join(t.TempDir(), "nsswitch.conf")
		orig := "hosts: files mdns4 dns\n"
		if err := os.WriteFile(nssPath, []byte(orig), 0o644); err != nil {
			t.Fatalf("write nsswitch.conf: %v", err)
		}
		nsSwitchConfig = nssPath
		SkipNsswitchForTest = true

		cfg := config.New()
		cfg.Agent.Mode = models.MODE_TEST
		p := New(zap.NewNop(), nil, cfg)

		if err := p.Mock(context.Background(), models.OutgoingOptions{Mocking: true}); err != nil {
			t.Fatalf("Mock with SkipNsswitchForTest=true: %v", err)
		}
		if len(p.nsswitchData) != 0 {
			t.Fatalf("expected empty nsswitchData when SkipNsswitchForTest=true, got %q", string(p.nsswitchData))
		}
		if err := p.setupNsswitchConfig(); err != nil {
			t.Fatalf("setupNsswitchConfig with SkipNsswitchForTest=true: %v", err)
		}
		got, err := os.ReadFile(nssPath)
		if err != nil {
			t.Fatalf("read nsswitch.conf: %v", err)
		}
		if string(got) != orig {
			t.Fatalf("nsswitch.conf modified despite SkipNsswitchForTest=true: got %q, want %q", string(got), orig)
		}

		p.nsswitchData = []byte("hosts: overwritten\n")
		if err := p.resetNsSwitchConfig(); err != nil {
			t.Fatalf("resetNsSwitchConfig with SkipNsswitchForTest=true: %v", err)
		}
		gotAfterReset, err := os.ReadFile(nssPath)
		if err != nil {
			t.Fatalf("read nsswitch.conf after reset: %v", err)
		}
		if string(gotAfterReset) != orig {
			t.Fatalf("resetNsSwitchConfig modified nsswitch.conf despite SkipNsswitchForTest=true: got %q, want %q", string(gotAfterReset), orig)
		}
	})

	t.Run("skip_disabled_preserves_setup_and_restore", func(t *testing.T) {
		nssPath := filepath.Join(t.TempDir(), "nsswitch.conf")
		orig := "hosts: files mdns4_minimal [NOTFOUND=return] dns\n"
		if err := os.WriteFile(nssPath, []byte(orig), 0o644); err != nil {
			t.Fatalf("write nsswitch.conf: %v", err)
		}
		nsSwitchConfig = nssPath
		SkipNsswitchForTest = false

		p := New(zap.NewNop(), nil, config.New())
		if err := p.setupNsswitchConfig(); err != nil {
			t.Fatalf("setupNsswitchConfig: %v", err)
		}
		modified, err := os.ReadFile(nssPath)
		if err != nil {
			t.Fatalf("read modified nsswitch.conf: %v", err)
		}
		if string(modified) != "hosts: files dns\n" {
			t.Fatalf("unexpected modified nsswitch.conf: %q", string(modified))
		}
		if err := p.resetNsSwitchConfig(); err != nil {
			t.Fatalf("resetNsSwitchConfig: %v", err)
		}
		restored, err := os.ReadFile(nssPath)
		if err != nil {
			t.Fatalf("read restored nsswitch.conf: %v", err)
		}
		if string(restored) != orig {
			t.Fatalf("restored nsswitch.conf = %q, want %q", string(restored), orig)
		}
	})
}
