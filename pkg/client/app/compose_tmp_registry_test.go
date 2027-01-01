package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
)

func writeRegistryFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// The registry is main's compose-cleanup ownership list: it
// accumulates this process's writes, hands out path copies callers
// cannot mutate, and — the load-bearing property — refuses to
// delete a registered path whose bytes a concurrent run has since
// replaced (WriteComposeFile truncates in place, so the pathname
// and inode survive a takeover; only the content identity differs).
func TestCreatedComposeTmpsRegistry(t *testing.T) {
	dir := t.TempDir()
	ours := filepath.Join(dir, "docker-compose-tmp.yaml")
	companion := filepath.Join(dir, "docker-compose-tmp-1.yaml")
	writeRegistryFile(t, ours, "services: ours\n")
	writeRegistryFile(t, companion, "services: companion\n")

	before := len(CreatedComposeTmps())
	registerComposeTmp(ours, []byte("services: ours\n"))
	registerComposeTmp(companion, []byte("services: companion\n"))

	got := CreatedComposeTmps()
	if len(got) != before+2 {
		t.Fatalf("registry size = %d, want %d (before %d + 2)", len(got), before+2, before)
	}
	if got[before] != ours || got[before+1] != companion {
		t.Fatalf("registry tail = %v, want the two registered paths in order", got[before:])
	}
	got[before] = "mutated"
	if again := CreatedComposeTmps(); again[before] == "mutated" {
		t.Fatal("CreatedComposeTmps returned the live slice; callers must get a copy")
	}

	// A concurrent run takes over the shared pathname: same path,
	// different bytes (and size, so no clock resolution is needed
	// for the mismatch to show).
	writeRegistryFile(t, ours, "services: theirs, written by the other run\n")

	DeleteCreatedComposeTmps(zap.NewNop())

	if _, err := os.Stat(ours); err != nil {
		t.Fatalf("cleanup deleted a compose file a concurrent run rewrote: %v", err)
	}
	if _, err := os.Stat(companion); !os.IsNotExist(err) {
		t.Fatalf("cleanup left our untouched companion file (stat err = %v)", err)
	}
}

// Claiming is exclusive: the canonical name when free (the common
// single-run case, which existing command shapes rely on), a
// run-unique sibling when another run already holds it — never the
// same path twice.
func TestClaimComposeTmpPathExclusive(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "docker-compose-tmp.yaml")

	first := claimComposeTmpPath(base)
	if first != base {
		t.Fatalf("first claim = %q, want the free canonical %q", first, base)
	}
	second := claimComposeTmpPath(base)
	if second == base {
		t.Fatalf("second claim returned the held canonical path %q", second)
	}
	if !strings.HasPrefix(filepath.Base(second), "docker-compose-tmp-") || !strings.HasSuffix(second, ".yaml") {
		t.Fatalf("unique claim = %q, want a docker-compose-tmp-<suffix>.yaml sibling", second)
	}
	for _, p := range []string{first, second} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("claimed path %s not created: %v", p, err)
		}
	}
}
