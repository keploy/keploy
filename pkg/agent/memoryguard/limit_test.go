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

func TestReadContainerMemoryLimitEnvPrecedence(t *testing.T) {
	t.Run("valid KEPLOY_MEMORY_LIMIT_BYTES wins even without cgroupfs", func(t *testing.T) {
		got, src, ok := readContainerMemoryLimitWithEnv("1258291200", "/nonexistent/mounts", "/nonexistent/cgroup", "/nonexistent/mountinfo")
		if !ok || got != 1258291200 || src != "env-memory-limit" {
			t.Fatalf("got (%d, %q, %v), want (1258291200, env-memory-limit, true)", got, src, ok)
		}
	})

	t.Run("ReadContainerMemoryLimit reads live env var", func(t *testing.T) {
		t.Setenv(EnvMemoryLimitBytes, "1258291200")
		got, src, ok := ReadContainerMemoryLimit()
		if !ok || got != 1258291200 || src != "env-memory-limit" {
			t.Fatalf("got (%d, %q, %v), want (1258291200, env-memory-limit, true)", got, src, ok)
		}
	})

	t.Run("invalid or unlimited env values fall back cleanly", func(t *testing.T) {
		for _, bad := range []string{"", "0", "-100", "max", "not-a-number", "9223372036854771712"} {
			got, src, ok := readContainerMemoryLimitWithEnv(bad, "/nonexistent/mounts", "/nonexistent/cgroup", "/nonexistent/mountinfo")
			if ok || got != 0 || src != "" {
				t.Fatalf("env=%q got (%d, %q, %v), want (0, \"\", false)", bad, got, src, ok)
			}
		}
	})
}
