package memoryguard

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadCgroupLimitFile(t *testing.T) {
	dir := t.TempDir()

	t.Run("finite positive limit", func(t *testing.T) {
		p := filepath.Join(dir, "memory.max")
		if err := os.WriteFile(p, []byte("1258291200\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		got, ok := readCgroupLimitFile(p)
		if !ok || got != 1258291200 {
			t.Fatalf("got (%d, %v), want (1258291200, true)", got, ok)
		}
	})

	t.Run("cgroup v2 max is unlimited", func(t *testing.T) {
		p := filepath.Join(dir, "memory.max.unlim")
		if err := os.WriteFile(p, []byte("max\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, ok := readCgroupLimitFile(p); ok || got != 0 {
			t.Fatalf("got (%d, %v), want (0, false)", got, ok)
		}
	})

	t.Run("cgroup v1 huge value is unlimited", func(t *testing.T) {
		p := filepath.Join(dir, "memory.limit_in_bytes")
		if err := os.WriteFile(p, []byte("9223372036854771712\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, ok := readCgroupLimitFile(p); ok || got != 0 {
			t.Fatalf("got (%d, %v), want (0, false)", got, ok)
		}
	})

	t.Run("missing file returns false", func(t *testing.T) {
		if got, ok := readCgroupLimitFile(filepath.Join(dir, "nope")); ok || got != 0 {
			t.Fatalf("got (%d, %v), want (0, false)", got, ok)
		}
	})
}
