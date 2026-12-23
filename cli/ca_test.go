package cli

import (
	"context"
	"strings"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestCACleanCommand_DescriptionAndMigrationGuidance(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	cmd := CA(context.Background(), zap.New(core), &config.Config{}, nil, nil)
	clean, _, err := cmd.Find([]string{"clean"})
	if err != nil || clean == nil || clean.Name() != "clean" {
		t.Fatalf("Find(clean) = %v, %v; want clean subcommand", clean, err)
	}
	for _, want := range []string{"%LOCALAPPDATA%\\Keploy\\ca", "LocalMachine\\Root", "compromised", "keploy ca clean"} {
		if !strings.Contains(clean.Long, want) {
			t.Errorf("`keploy ca clean` Long help missing %q:\n%s", want, clean.Long)
		}
	}
	if clean.Short == "" || clean.Example == "" {
		t.Fatalf("`keploy ca clean` Short=%q Example=%q; want both non-empty", clean.Short, clean.Example)
	}
	// Verify the command executes cleanly without touching host paths (temp dirs isolated).
	tmp := t.TempDir()
	for _, k := range []string{"TMPDIR", "TMP", "TEMP", "JAVA_HOME", "PATH"} {
		t.Setenv(k, tmp)
	}
	if err := clean.RunE(clean, nil); err != nil {
		t.Fatalf("clean.RunE = %v, want nil", err)
	}
	if logs.Len() < 2 {
		t.Fatalf("expected start and done info logs, got %v", logs.All())
	}
}
