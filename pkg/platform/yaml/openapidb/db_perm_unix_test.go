//go:build !windows

package openapidb

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestWriteSchema_DirModeUnderZeroUmask verifies that WriteSchema creates
// missing output directories with 0755 (never 0777) even under umask 0.
func TestWriteSchema_DirModeUnderZeroUmask(t *testing.T) {
	old := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(old) })

	root := t.TempDir()
	t.Chdir(root)

	outDir := filepath.Join(root, "schemas", "set-1")
	db := New(zap.NewNop(), root)
	if err := db.WriteSchema(context.Background(), zap.NewNop(), root, outDir, "test-1", models.OpenAPI{}, false); err != nil {
		t.Fatalf("WriteSchema: %v", err)
	}
	for _, d := range []string{filepath.Join(root, "schemas"), outDir} {
		st, err := os.Lstat(d)
		if err != nil {
			t.Fatalf("lstat %s: %v", d, err)
		}
		if got := st.Mode().Perm(); got != 0o755 {
			t.Fatalf("%s mode under umask 0 = %#o, want 0755", d, got)
		}
	}
}
