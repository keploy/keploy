package utils

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func initTestGitRepo(t *testing.T, dir string) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git is required to test GitIgnores: %v", err)
	}
	cmd := exec.Command(git, "init", "-q", dir)
	cmd.Env = stripGitRepoEnv(os.Environ())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init %s: %v: %s", dir, err, out)
	}
}

func TestStripGitRepoEnv(t *testing.T) {
	in := []string{
		"PATH=/usr/bin",
		"GIT_DIR=/unrelated/.git",
		"git_work_tree=/unrelated",
		"GIT_INDEX_FILE=/unrelated/.git/index",
		"GIT_COMMON_DIR=/unrelated/.git",
		"GIT_OBJECT_DIRECTORY=/unrelated/.git/objects",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=/other/objects",
		"GIT_CEILING_DIRECTORIES=/unrelated",
		"GIT_NAMESPACE=ns",
		"GIT_DISCOVERY_ACROSS_FILESYSTEM=1",
		"GIT_AUTHOR_NAME=tester",
		"HOME=/tmp/home",
	}
	got := stripGitRepoEnv(in)
	want := []string{"PATH=/usr/bin", "GIT_DISCOVERY_ACROSS_FILESYSTEM=1", "GIT_AUTHOR_NAME=tester", "HOME=/tmp/home"}
	if len(got) != len(want) {
		t.Fatalf("stripGitRepoEnv() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("stripGitRepoEnv()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// GitIgnores must inspect the repository containing dir (if any) even when
// the caller's environment sets GIT_DIR, GIT_WORK_TREE, or related git repo
// override variables (for example inside pre-commit / pre-push hooks).
func TestGitIgnoresIgnoresCallerGitRepoEnv(t *testing.T) {
	setUnrelatedEnv := func(t *testing.T, unrelated, ceiling string) {
		t.Helper()
		t.Setenv("GIT_DIR", filepath.Join(unrelated, ".git"))
		t.Setenv("GIT_WORK_TREE", unrelated)
		t.Setenv("GIT_INDEX_FILE", filepath.Join(unrelated, ".git", "index"))
		t.Setenv("GIT_COMMON_DIR", filepath.Join(unrelated, ".git"))
		t.Setenv("GIT_OBJECT_DIRECTORY", filepath.Join(unrelated, ".git", "objects"))
		t.Setenv("GIT_ALTERNATE_OBJECT_DIRECTORIES", filepath.Join(unrelated, ".git", "objects"))
		t.Setenv("GIT_CEILING_DIRECTORIES", ceiling)
		t.Setenv("GIT_NAMESPACE", "unrelated")
		t.Setenv("GIT_DISCOVERY_ACROSS_FILESYSTEM", "1")
	}

	t.Run("non-repo directory stays unknown despite unrelated GIT_DIR", func(t *testing.T) {
		unrelated := t.TempDir()
		initTestGitRepo(t, unrelated)
		plain := t.TempDir()
		setDir := filepath.Join(plain, "keploy", "test-set-0")
		if err := os.MkdirAll(setDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(plain, "keploy", ".gitignore"), []byte("/*/last-test-misses.yaml\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		setUnrelatedEnv(t, unrelated, "")
		if ignored, known := GitIgnores(setDir, "last-test-misses.yaml"); known {
			t.Fatalf("GitIgnores(non-repo) = (ignored=%v, known=%v), want known=false", ignored, known)
		}
	})

	t.Run("ignored file in target repo stays ignored despite unrelated GIT_DIR", func(t *testing.T) {
		unrelated := t.TempDir()
		initTestGitRepo(t, unrelated)
		target := t.TempDir()
		initTestGitRepo(t, target)
		setDir := filepath.Join(target, "keploy", "test-set-0")
		if err := os.MkdirAll(setDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(target, "keploy", ".gitignore"), []byte("/*/last-test-misses.yaml\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		// Ceiling set to target's child would hide target's .git if not stripped.
		setUnrelatedEnv(t, unrelated, filepath.Join(target, "keploy"))
		ignored, known := GitIgnores(setDir, "last-test-misses.yaml")
		if !known || !ignored {
			t.Fatalf("GitIgnores(target repo) = (ignored=%v, known=%v), want (true, true)", ignored, known)
		}
	})

	t.Run("un-ignored file in target repo stays un-ignored even if unrelated repo ignores everything", func(t *testing.T) {
		unrelated := t.TempDir()
		initTestGitRepo(t, unrelated)
		if err := os.WriteFile(filepath.Join(unrelated, ".gitignore"), []byte("*\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		target := t.TempDir()
		initTestGitRepo(t, target)
		setDir := filepath.Join(target, "keploy", "test-set-0")
		if err := os.MkdirAll(setDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(target, "keploy", ".gitignore"), []byte("/*/last-test-misses.yaml\n!*.yaml\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		setUnrelatedEnv(t, unrelated, "")
		ignored, known := GitIgnores(setDir, "last-test-misses.yaml")
		if !known || ignored {
			t.Fatalf("GitIgnores(un-ignored target) = (ignored=%v, known=%v), want (false, true)", ignored, known)
		}
	})
}
