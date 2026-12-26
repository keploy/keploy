package mock

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestFallbackBudgetAt(t *testing.T) {
	t.Run("no container limit defaults to 1 GiB", func(t *testing.T) {
		root := t.TempDir()
		cg := filepath.Join(root, "cgroup")
		if err := os.WriteFile(cg, []byte("0::/app\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "app"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "app", "memory.max"), []byte("max\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := fallbackBudgetAt(math.MaxInt64, cg, root); got != defaultFallbackMemoryBudget {
			t.Fatalf("budget = %d, want %d", got, defaultFallbackMemoryBudget)
		}
	})

	t.Run("cgroup v2 512 MiB gives 128 MiB", func(t *testing.T) {
		root := t.TempDir()
		cg := filepath.Join(root, "cgroup")
		if err := os.WriteFile(cg, []byte("0::/slice/pod\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "slice", "pod"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "slice", "memory.max"), []byte("2147483648\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "slice", "pod", "memory.max"), []byte("536870912\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := fallbackBudgetAt(math.MaxInt64, cg, root); got != 128<<20 {
			t.Fatalf("budget = %d, want %d", got, int64(128<<20))
		}
	})

	t.Run("cgroup v2 2400 MiB gives 600 MiB", func(t *testing.T) {
		root := t.TempDir()
		cg := filepath.Join(root, "cgroup")
		if err := os.WriteFile(cg, []byte("0::/pod\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "pod"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "pod", "memory.max"), []byte("2516582400\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := fallbackBudgetAt(math.MaxInt64, cg, root); got != 600<<20 {
			t.Fatalf("budget = %d, want %d", got, int64(600<<20))
		}
	})

	t.Run("parent cgroup cap and GOMEMLIMIT take minimum", func(t *testing.T) {
		root := t.TempDir()
		cg := filepath.Join(root, "cgroup")
		if err := os.WriteFile(cg, []byte("0::/parent/child\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "parent", "child"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "parent", "memory.max"), []byte("1073741824\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "parent", "child", "memory.max"), []byte("max\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := fallbackBudgetAt(math.MaxInt64, cg, root); got != 256<<20 {
			t.Fatalf("parent limit budget = %d, want %d", got, int64(256<<20))
		}
		if got := fallbackBudgetAt(512<<20, cg, root); got != 128<<20 {
			t.Fatalf("GOMEMLIMIT budget = %d, want %d", got, int64(128<<20))
		}
	})

	t.Run("cgroup v1 and floor/ceiling clamps", func(t *testing.T) {
		root := t.TempDir()
		cg := filepath.Join(root, "cgroup")
		if err := os.WriteFile(cg, []byte("4:cpu,memory:/kubepods/pod1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "memory", "kubepods", "pod1"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "memory", "kubepods", "pod1", "memory.limit_in_bytes"), []byte("33554432\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := fallbackBudgetAt(math.MaxInt64, cg, root); got != minFallbackMemoryBudget {
			t.Fatalf("clamped min budget = %d, want %d", got, minFallbackMemoryBudget)
		}
		if err := os.WriteFile(filepath.Join(root, "memory", "kubepods", "pod1", "memory.limit_in_bytes"), []byte("34359738368\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := fallbackBudgetAt(math.MaxInt64, cg, root); got != maxFallbackMemoryBudget {
			t.Fatalf("clamped max budget = %d, want %d", got, maxFallbackMemoryBudget)
		}
		// 64 KiB page-size unlimited sentinel (arm64/ppc64le cgroup v1) must be
		// treated as unlimited, defaulting to 1 GiB.
		if err := os.WriteFile(filepath.Join(root, "memory", "kubepods", "pod1", "memory.limit_in_bytes"), []byte("9223372036854710272\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := fallbackBudgetAt(math.MaxInt64, cg, root); got != defaultFallbackMemoryBudget {
			t.Fatalf("64K-page unlimited budget = %d, want %d", got, defaultFallbackMemoryBudget)
		}
	})
}
