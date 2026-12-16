package utils

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"go.uber.org/zap"
)

func TestAddDebugFileToGitIgnore_EscapesAndAnchors(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	initRepo := func(t *testing.T) string {
		t.Helper()
		repo := t.TempDir()
		cmd := exec.Command("git", "init", "-q")
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git init: %v (%s)", err, out)
		}
		return repo
	}

	assertIgnored := func(t *testing.T, repo, rel string, want bool) {
		t.Helper()
		ignored, known := GitIgnores(repo, filepath.Join(repo, rel))
		if !known {
			t.Fatalf("git could not classify %s", rel)
		}
		if ignored != want {
			t.Errorf("GitIgnores(%q) = %v, want %v", rel, ignored, want)
		}
	}

	t.Run("anchors origin and single-segment scope without over-matching deeper subtrees", func(t *testing.T) {
		repo := initRepo(t)
		keployDir := filepath.Join(repo, "keploy")
		if err := os.MkdirAll(keployDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := AddDebugFileToGitIgnore(zap.NewNop(), keployDir, "agent-debug.log"); err != nil {
			t.Fatalf("AddDebugFileToGitIgnore: %v", err)
		}
		assertIgnored(t, repo, "keploy/agent-debug.log", true)
		assertIgnored(t, repo, "keploy/test-set-1/agent-debug.log", true)
		assertIgnored(t, repo, "keploy/test-set-1/nested/agent-debug.log", false)
		assertIgnored(t, repo, "src/agent-debug.log", false)
		assertIgnored(t, repo, "keploy/test-set-1/tests/test-1.yaml", false)
	})

	t.Run("escapes gitignore metacharacters in user-chosen filenames", func(t *testing.T) {
		cases := []struct {
			name    string
			sibling string
			unixHit bool // filename invalid on Windows NTFS
		}{
			{name: "#dbg.log", sibling: "dbg.log"},
			{name: "!dbg.log", sibling: "dbg.log"},
			{name: "dbg[1].log", sibling: "dbg1.log"},
			{name: "dbg*.log", sibling: "dbgXY.log", unixHit: true},
			{name: "dbg?.log", sibling: "dbgX.log", unixHit: true},
			{name: `dbg\1.log`, sibling: "dbg1.log", unixHit: true},
			{name: "dbg.log ", sibling: "dbg.log", unixHit: true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if tc.unixHit && runtime.GOOS == "windows" {
					t.Skip("filename contains characters disallowed on Windows")
				}
				repo := initRepo(t)
				keployDir := filepath.Join(repo, "keploy")
				if err := os.MkdirAll(keployDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := AddDebugFileToGitIgnore(zap.NewNop(), keployDir, tc.name); err != nil {
					t.Fatalf("first AddDebugFileToGitIgnore(%q): %v", tc.name, err)
				}
				// Idempotent on repeat calls (including trailing-space patterns).
				if err := AddDebugFileToGitIgnore(zap.NewNop(), keployDir, tc.name); err != nil {
					t.Fatalf("second AddDebugFileToGitIgnore(%q): %v", tc.name, err)
				}
				escaped, err := EscapeGitIgnoreLiteral(tc.name)
				if err != nil {
					t.Fatalf("EscapeGitIgnoreLiteral(%q): %v", tc.name, err)
				}
				raw, err := os.ReadFile(filepath.Join(keployDir, ".gitignore"))
				if err != nil {
					t.Fatal(err)
				}
				wantOrigin, wantScoped := "/"+escaped, "/*/"+escaped
				var originCount, scopedCount int
				for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
					if line == wantOrigin {
						originCount++
					}
					if line == wantScoped {
						scopedCount++
					}
				}
				if originCount != 1 || scopedCount != 1 {
					t.Fatalf(".gitignore counts = (origin=%d, scoped=%d), want (1, 1):\n%s", originCount, scopedCount, raw)
				}

				assertIgnored(t, repo, "keploy/"+tc.name, true)
				assertIgnored(t, repo, "keploy/test-set-1/"+tc.name, true)
				assertIgnored(t, repo, "keploy/test-set-1/nested/"+tc.name, false)
				assertIgnored(t, repo, "keploy/"+tc.sibling, false)
				assertIgnored(t, repo, "keploy/test-set-1/"+tc.sibling, false)
			})
		}
	})

	t.Run("rejects invalid filenames and fails closed", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "keploy")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"", ".", "..", "a/b", "a\nb", "a\rb", "a\x00b"} {
			if err := AddDebugFileToGitIgnore(zap.NewNop(), dir, bad); err == nil {
				t.Errorf("AddDebugFileToGitIgnore(%q) succeeded, want error", bad)
			}
		}
		if _, err := os.Stat(filepath.Join(dir, ".gitignore")); !os.IsNotExist(err) {
			t.Fatalf(".gitignore must not be created for invalid filenames (stat err=%v)", err)
		}
	})
}
