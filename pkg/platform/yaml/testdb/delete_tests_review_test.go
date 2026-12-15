package testdb

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// A failure to remove a deleted test case's assets is said at ERROR by
// DeleteTests itself, naming the test case: callers such as mock re-record
// log a DeleteTests error at Debug only, so without this line the leak is
// invisible at the default level. (TestDeleteTestsAssetDeleteFailureCounts...
// counts ERROR lines across test-2 and test-4, and test-4 alone gives two, so
// it does not see this line go.)
func TestDeleteTestsAssetFailureSaidAtErrorNamingTheCase(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires non-root unix to enforce directory read-only mode")
	}
	root := filepath.Join(t.TempDir(), "keploy")
	writeTestCaseFiles(t, root, "set-1", "test-1")
	asset := writeAssetFixture(t, root, "set-1", "test-1")
	if err := os.Chmod(asset, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(asset, 0o755) })
	core, logs := observer.New(zapcore.DebugLevel)
	ts := New(zap.New(core), root)

	if err := ts.DeleteTests(context.Background(), "set-1", []string{"test-1"}); err == nil {
		t.Fatal("DeleteTests returned nil although test-1's assets could not be removed")
	}
	named := 0
	for _, e := range logs.FilterLevelExact(zapcore.ErrorLevel).All() {
		if e.ContextMap()["testcase id"] == "test-1" {
			named++
		}
	}
	if named == 0 {
		t.Fatalf("no ERROR line names test-1 for its assets left behind: %v", logs.All())
	}
}

// A recording folder that is not there holds no test case and no asset: every
// test case asked for is deleted, as one whose file is already gone is.
func TestDeleteTestsInAMissingRecordingFolderDeletesEach(t *testing.T) {
	root := filepath.Join(t.TempDir(), "keploy-never-made")
	ts := New(zap.NewNop(), root)
	if err := ts.DeleteTests(context.Background(), "set-1", []string{"test-1", "test-2"}); err != nil {
		t.Fatalf("DeleteTests in a recording folder that is not there: %v, want nil", err)
	}
}

// testSetID is one folder of the recording, as upsert and TestCaseFile take
// it (validateNameComponent). A test set ID that is a path must be refused,
// not cleaned: "set-1/.backup/<ts>" would otherwise remove the --must-pass
// backup's copy of the test case and, with this change, its assets.
func TestDeleteTestsRefusesTestSetIDThatIsAPath(t *testing.T) {
	root := filepath.Join(t.TempDir(), "keploy")
	backup := filepath.Join("set-1", ".backup", "20261130T000000")
	backupTests := writeTestCaseFiles(t, root, backup, "test-1")
	backupAsset := writeAssetFixture(t, root, backup, "test-1")
	ts := New(zap.NewNop(), root)

	for _, set := range []string{backup, "", ".", "..", "set-1/..", "./set-1"} {
		err := ts.DeleteTests(context.Background(), set, []string{"test-1"})
		if err == nil {
			t.Errorf("DeleteTests(%q) returned nil, want a refusal", set)
		}
	}
	if !onDisk(t, backupTests, "test-1") {
		t.Error("the backup's test-1 file was removed through a test set ID that is a path")
	}
	if _, err := os.Stat(filepath.Join(backupAsset, "body.txt")); err != nil {
		t.Errorf("the backup's test-1 assets were removed through a test set ID that is a path: %v", err)
	}
}

// A test set whose assets folder is a link to another set's assets folder
// (inside the recording, so os.Root follows it) must not lose that other
// set's assets: set-1's test-1 stays, and its body with it.
func TestDeleteTestsDoesNotFollowAnAssetsFolderLinkedInsideTheRecording(t *testing.T) {
	root := filepath.Join(t.TempDir(), "keploy")
	set1Tests := writeTestCaseFiles(t, root, "set-1", "test-1")
	set1Asset := writeAssetFixture(t, root, "set-1", "test-1")
	set2Tests := writeTestCaseFiles(t, root, "set-2", "test-1")
	if err := os.Symlink(filepath.Join("..", "set-1", "assets"), filepath.Join(root, "set-2", "assets")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	ts := New(zap.NewNop(), root)

	err := ts.DeleteTests(context.Background(), "set-2", []string{"test-1"})
	if !onDisk(t, set1Tests, "test-1") {
		t.Fatal("set-1's test-1 file went")
	}
	if _, statErr := os.Stat(filepath.Join(set1Asset, "body.txt")); statErr != nil {
		t.Fatalf("set-1's test-1 (still in its set) lost its assets through set-2's linked assets folder: %v (DeleteTests err: %v)", statErr, err)
	}
	var partial *PartialDeleteError
	if err == nil || !errors.As(err, &partial) || strings.Join(partial.FailedTestCases(), ",") != "test-1" || len(partial.DeletedTestCases()) != 0 {
		t.Fatalf("DeleteTests err = %v, want a *PartialDeleteError failing test-1 and deleting none", err)
	}
	// Refused before any file is removed: set-2's test-1 is not left with its
	// file gone.
	if !onDisk(t, set2Tests, "test-1") {
		t.Fatal("set-2's test-1 file was removed although its assets could not be")
	}
}

// A name Windows rewrites (a trailing dot or space, an NTFS stream suffix)
// must not reach another test case's assets: test-1 stays whole, and so does
// the set's assets folder.
func TestDeleteTestsNameWindowsRewritesKeepsOtherCases(t *testing.T) {
	for _, name := range []string{"test-1.", "test-1 ", "test-1. .", "...", "....", "test-1::$INDEX_ALLOCATION", "test-1:x"} {
		t.Run(name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "keploy")
			testsDir := writeTestCaseFiles(t, root, "set-1", "test-1")
			asset := writeAssetFixture(t, root, "set-1", "test-1")
			ts := New(zap.NewNop(), root)
			err := ts.DeleteTests(context.Background(), "set-1", []string{name})
			t.Logf("DeleteTests(%q) err=%v", name, err)
			if last := name[len(name)-1]; (last == '.' || last == ' ') && err == nil {
				t.Errorf("DeleteTests(%q) returned nil: a name Windows rewrites must be refused on every OS", name)
			}
			if !onDisk(t, testsDir, "test-1") {
				t.Errorf("DeleteTests(%q) removed test-1's file", name)
			}
			if _, statErr := os.Stat(filepath.Join(asset, "body.txt")); statErr != nil {
				t.Errorf("DeleteTests(%q) removed test-1's assets while test-1 stays: %v", name, statErr)
			}
			if _, statErr := os.Stat(filepath.Join(root, "set-1", "assets")); statErr != nil {
				t.Errorf("DeleteTests(%q) removed the set's assets folder: %v", name, statErr)
			}
		})
	}
}

// A set's tests folder may hold a test case in either format: the reader
// takes .yaml and .json alike (mid-migration, or after a normalize that wrote
// the other format), preferring the store's format for a name held in both. A
// test case kept as test-1.json is not "already gone" for a yaml store:
// deleting it removes every file the reader would load it from, then its
// assets. Before, test-1.json stayed and was reported deleted; with assets
// removed on "already gone", it also lost its body.
func TestDeleteTestsRemovesTheCaseInEitherFormatBeforeItsAssets(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []string
		store func(string) *TestYaml
	}{
		{"json case, yaml store", []string{"test-1.json"}, func(root string) *TestYaml { return New(zap.NewNop(), root) }},
		{"yaml case, json store", []string{"test-1.yaml"}, func(root string) *TestYaml { return NewWithFormat(zap.NewNop(), root, "json") }},
		{"both, yaml store", []string{"test-1.yaml", "test-1.json"}, func(root string) *TestYaml { return New(zap.NewNop(), root) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "keploy")
			dir := filepath.Join(root, "set-1", "tests")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			for _, f := range tc.files {
				if err := os.WriteFile(filepath.Join(dir, f), []byte("kind: Http\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			asset := writeAssetFixture(t, root, "set-1", "test-1")
			err := tc.store(root).DeleteTests(context.Background(), "set-1", []string{"test-1"})
			var left []string
			for _, f := range tc.files {
				if _, statErr := os.Stat(filepath.Join(dir, f)); statErr == nil {
					left = append(left, f)
				}
			}
			_, assetErr := os.Stat(filepath.Join(asset, "body.txt"))
			if len(left) > 0 && assetErr != nil {
				t.Fatalf("%v stays in the set but its assets went (DeleteTests err: %v)", left, err)
			}
			if err != nil {
				t.Fatalf("DeleteTests: %v", err)
			}
			if len(left) > 0 {
				t.Fatalf("%v was reported deleted but stays in the set, where replay still loads it", left)
			}
			if assetErr == nil {
				t.Fatal("test-1's assets stay after test-1 was deleted")
			}
		})
	}
}
