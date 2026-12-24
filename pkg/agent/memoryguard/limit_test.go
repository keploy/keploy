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

func TestReadLowestCgroupLimitAncestorWalk(t *testing.T) {
	root := t.TempDir()
	sliceDir := filepath.Join(root, "kubepods.slice")
	podDir := filepath.Join(sliceDir, "pod123.slice")
	leafDir := filepath.Join(podDir, "container456.scope")
	if err := os.MkdirAll(leafDir, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Run("leaf max inherits finite parent limit", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(root, "memory.max"), []byte("max\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sliceDir, "memory.max"), []byte("1073741824\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(podDir, "memory.max"), []byte("536870912\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(leafDir, "memory.max"), []byte("max\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		got, ok := readLowestCgroupLimit(leafDir, root, cgroupV2)
		if !ok || got != 536870912 {
			t.Fatalf("got (%d, %v), want (536870912, true)", got, ok)
		}
	})

	t.Run("picks lowest finite cap across leaf and ancestors", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(leafDir, "memory.max"), []byte("2147483648\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		got, ok := readLowestCgroupLimit(leafDir, root, cgroupV2)
		if !ok || got != 536870912 {
			t.Fatalf("got (%d, %v), want (536870912, true)", got, ok)
		}
	})

	t.Run("all unlimited returns false", func(t *testing.T) {
		uRoot := t.TempDir()
		uLeaf := filepath.Join(uRoot, "sub")
		if err := os.MkdirAll(uLeaf, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(uRoot, "memory.max"), []byte("max\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(uLeaf, "memory.max"), []byte("max\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, ok := readLowestCgroupLimit(uLeaf, uRoot, cgroupV2); ok || got != 0 {
			t.Fatalf("got (%d, %v), want (0, false)", got, ok)
		}
	})
}

func TestReadHostMemoryBytesFrom(t *testing.T) {
	dir := t.TempDir()

	t.Run("valid meminfo", func(t *testing.T) {
		p := filepath.Join(dir, "meminfo")
		content := "MemTotal:       16777216 kB\nMemFree:         8388608 kB\n"
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		got, ok := readHostMemoryBytesFrom(p)
		want := int64(16) << 30
		if !ok || got != want {
			t.Fatalf("got (%d, %v), want (%d, true)", got, ok, want)
		}
	})

	t.Run("missing or malformed returns false", func(t *testing.T) {
		if got, ok := readHostMemoryBytesFrom(filepath.Join(dir, "missing")); ok || got != 0 {
			t.Fatalf("missing got (%d, %v), want (0, false)", got, ok)
		}
		for name, content := range map[string]string{
			"empty":    "",
			"zero":     "MemTotal: 0 kB\n",
			"negative": "MemTotal: -1024 kB\n",
			"garbage":  "MemTotal: abc kB\n",
			"no_total": "MemFree: 8388608 kB\n",
		} {
			p := filepath.Join(dir, name)
			if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if got, ok := readHostMemoryBytesFrom(p); ok || got != 0 {
				t.Fatalf("%s: got (%d, %v), want (0, false)", name, got, ok)
			}
		}
	})
}
