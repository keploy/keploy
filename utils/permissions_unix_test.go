//go:build !windows

package utils

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"go.uber.org/zap"
)

// The permission probe must not follow symlinks out of the keploy
// folder: it opens probed paths by name, so a link to a file owned
// by another user would be opened (and reported) as if it were
// part of the tree.
//
// The probe only fires for files NOT owned by the caller, and root
// can open anything — so this needs foreign-owned fixtures checked
// as a non-root user: create them as root, drop privileges, then
// assert. Runs only under root (CI's non-root runners skip it; the
// JS-coverage sibling test covers the same skip shape unprivileged).
func TestCheckKeployFolderPermissionsSkipsSymlinks(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to chown fixtures to a foreign uid")
	}
	const nobody = 65534
	const testUser = 1000

	// Fixtures live directly under /tmp (not t.TempDir, whose
	// root-owned 0700 parent chain the dropped user cannot
	// traverse). The directories belong to the unprivileged user:
	// the probe must pass over them (no error, no skipped subtree)
	// and the dropped-privilege cleanup must remove the tree.
	// Only the fixture files are foreign-owned.
	root, err := os.MkdirTemp("", "sec12fix-*")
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
		if err := os.Chown(dir, testUser, testUser); err != nil {
			t.Fatal(err)
		}
	}
	// A real other-owned file: as testUser the probe's write-open is
	// denied and the file is reported.
	real := filepath.Join(keployPath, "real.txt")
	if err := os.WriteFile(real, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(real, nobody, nobody); err != nil {
		t.Fatal(err)
	}
	// A symlink (also other-owned) to an unreadable other-owned file
	// OUTSIDE the tree: following it would add a permission error
	// naming the link.
	outside := filepath.Join(root, "outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o000); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(outside, nobody, nobody); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(keployPath, "link-out")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(link, nobody, nobody); err != nil {
		t.Skipf("cannot lchown the symlink to a foreign uid: %v", err)
	}

	// Drop to the unprivileged user the probe is meant to serve.
	// Setgid first: after Setuid the egid can no longer be changed.
	if err := syscall.Setgid(testUser); err != nil {
		t.Fatalf("setgid: %v", err)
	}
	if err := syscall.Setuid(testUser); err != nil {
		t.Fatalf("setuid: %v", err)
	}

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
