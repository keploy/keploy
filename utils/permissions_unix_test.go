//go:build !windows

package utils

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"go.uber.org/zap"
)

const (
	sec12ChildEnv   = "KEPLOY_SEC12_PERM_CHILD"
	sec12FixtureEnv = "KEPLOY_SEC12_PERM_FIXTURE"
	sec12TestUser   = 1000
	sec12Nobody     = 65534
)

// The permission probe must not follow symlinks out of the keploy
// folder: it opens probed paths by name, so a link to a file owned
// by another user would be opened (and reported) as if it were
// part of the tree.
//
// The probe only fires for files NOT owned by the caller, and root
// can open anything — so the assertions run as an unprivileged
// user. That happens in a CHILD process (this same test binary,
// re-exec'd with an exec credential): dropping uid/gid in-process
// would change credentials for every later test and for cleanup
// (-count=2 would skip its second run). The parent stays root,
// owns fixture setup and cleanup. Runs only under root (CI's
// non-root runners skip it; the JS-coverage sibling test covers
// the same skip shape unprivileged).
func TestCheckKeployFolderPermissionsSkipsSymlinks(t *testing.T) {
	if os.Getenv(sec12ChildEnv) == "1" {
		sec12AssertProbeSkipsSymlink(t, os.Getenv(sec12FixtureEnv))
		return
	}
	if os.Geteuid() != 0 {
		t.Skip("needs root to chown fixtures to a foreign uid")
	}

	// Fixtures live under an explicit /tmp parent (not "" — that
	// honors $TMPDIR, whose ancestors the dropped user may not be
	// able to traverse). Only the fixture FILES are foreign-owned;
	// the directories belong to the unprivileged user so the probe
	// passes over them and cleanup can remove the tree.
	root, err := os.MkdirTemp("/tmp", "sec12fix-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	keployPath := filepath.Join(root, "keploy")
	if err := os.MkdirAll(keployPath, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{root, keployPath} {
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(dir, sec12TestUser, sec12TestUser); err != nil {
			t.Fatal(err)
		}
	}
	// A real other-owned file: as the unprivileged user the probe's
	// write-open is denied and the file is reported.
	real := filepath.Join(keployPath, "real.txt")
	if err := os.WriteFile(real, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(real, sec12Nobody, sec12Nobody); err != nil {
		t.Fatal(err)
	}
	// A symlink (also other-owned) to an unreadable other-owned file
	// OUTSIDE the tree: following it would add a permission error
	// naming the link.
	outside := filepath.Join(root, "outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o000); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(outside, sec12Nobody, sec12Nobody); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(keployPath, "link-out")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(link, sec12Nobody, sec12Nobody); err != nil {
		t.Skipf("cannot lchown the symlink to a foreign uid: %v", err)
	}

	cmd := exec.Command(os.Args[0], "-test.run", "^TestCheckKeployFolderPermissionsSkipsSymlinks$", "-test.v")
	cmd.Env = append(os.Environ(), sec12ChildEnv+"=1", sec12FixtureEnv+"="+root)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: sec12TestUser, Gid: sec12TestUser}}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("unprivileged assertion run failed: %v\n%s", err, out)
	}
}

// sec12AssertProbeSkipsSymlink is the child-process phase: already
// running as the unprivileged user (exec credential), fixtures at root.
func sec12AssertProbeSkipsSymlink(t *testing.T, root string) {
	t.Helper()
	if root == "" {
		t.Fatal("fixture dir env missing")
	}
	keployPath := filepath.Join(root, "keploy")
	real := filepath.Join(keployPath, "real.txt")
	link := filepath.Join(keployPath, "link-out")

	permErrors, err := CheckKeployFolderPermissions(zap.NewNop(), keployPath)
	if err != nil {
		t.Fatalf("CheckKeployFolderPermissions: %v", err)
	}
	var paths []string
	for _, pe := range permErrors {
		paths = append(paths, pe.Path)
	}
	for _, p := range paths {
		if p == link {
			t.Fatalf("the symlink %s was probed (followed outside the tree); errors: %v", link, paths)
		}
	}
	foundReal := false
	for _, p := range paths {
		if p == real {
			foundReal = true
		}
	}
	if !foundReal {
		t.Fatalf("the real other-owned file %s should be reported; got %v", real, paths)
	}
}
