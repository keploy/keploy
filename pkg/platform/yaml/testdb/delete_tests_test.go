package testdb

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func writeTestCaseFiles(t *testing.T, root, set string, names ...string) string {
	t.Helper()
	dir := filepath.Join(root, set, "tests")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n+".yaml"), []byte("kind: Http\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func onDisk(t *testing.T, dir, name string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(dir, name+".yaml"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// A test case already gone is deleted: the call goes on to the next, says no
// ERROR, and returns no error. A recorder that asks again, one by one, for
// test cases a batch deleted before it failed part way must not read them as
// failures, nor print a failure for each.
func TestDeleteTestsGoesOnPastATestCaseAlreadyGone(t *testing.T) {
	root := t.TempDir()
	dir := writeTestCaseFiles(t, root, "set-1", "test-1", "test-3")
	core, logs := observer.New(zapcore.DebugLevel)
	ts := New(zap.New(core), root)

	if err := ts.DeleteTests(context.Background(), "set-1", []string{"test-1", "test-2", "test-3"}); err != nil {
		t.Fatalf("DeleteTests with test-2 already gone: %v, want nil", err)
	}
	if onDisk(t, dir, "test-1") || onDisk(t, dir, "test-3") {
		t.Fatal("a test case after the one already gone was not deleted")
	}
	if n := logs.FilterLevelExact(zapcore.ErrorLevel).Len(); n != 0 {
		t.Fatalf("%d ERROR lines for a test case already gone: %v", n, logs.FilterLevelExact(zapcore.ErrorLevel).All())
	}
	if logs.FilterMessage("the testcase to delete is already gone").Len() != 1 {
		t.Fatalf("want one Debug line naming the test case already gone, got %v", logs.All())
	}
}

// A test case that cannot be deleted is an error (said at ERROR), but
// DeleteTests keeps deleting every remaining test case in the batch, returns a
// joined error covering every failure, and reports the exact deduplicated list
// of test cases deleted (including ones already absent) so callers can update
// their counts accurately.
func TestDeleteTestsKeepsDeletingAfterFailureAndReportsDeleted(t *testing.T) {
	root := t.TempDir()
	dir := writeTestCaseFiles(t, root, "set-1", "test-1", "test-5")
	// Non-empty directories in place of test-2.yaml and test-4.yaml: os.Remove
	// fails with an error that is not fs.ErrNotExist. test-3 is already absent.
	for _, blocked := range []string{"test-2", "test-4"} {
		if err := os.MkdirAll(filepath.Join(dir, blocked+".yaml", "x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	core, logs := observer.New(zapcore.DebugLevel)
	ts := New(zap.New(core), root)

	err := ts.DeleteTests(context.Background(), "set-1", []string{
		"test-1", "test-2", "test-3", "test-4", "test-5", "test-1", "test-2",
	})
	if err == nil {
		t.Fatal("DeleteTests of test cases it cannot delete returned nil")
	}
	if onDisk(t, dir, "test-1") {
		t.Fatal("test-1 before the first failing test case was not deleted")
	}
	if onDisk(t, dir, "test-5") {
		t.Fatal("test-5 after failing test cases was not deleted; DeleteTests stopped early")
	}
	for _, blocked := range []string{"test-2", "test-4"} {
		if _, statErr := os.Stat(filepath.Join(dir, blocked+".yaml")); statErr != nil {
			t.Fatalf("%s unexpectedly vanished: %v", blocked, statErr)
		}
	}

	var multi interface{ Unwrap() []error }
	if !errors.As(err, &multi) || len(multi.Unwrap()) != 2 {
		t.Fatalf("DeleteTests error does not wrap a 2-error join: %v", err)
	}
	if !strings.Contains(err.Error(), "test-2") || !strings.Contains(err.Error(), "test-4") {
		t.Fatalf("DeleteTests joined error %q should name both test-2 and test-4", err.Error())
	}
	var partial *PartialDeleteError
	if !errors.As(err, &partial) {
		t.Fatalf("DeleteTests error %T does not match *PartialDeleteError", err)
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) {
		t.Fatalf("DeleteTests error does not unwrap to *os.PathError: %v", err)
	}

	var reported interface {
		DeletedTestCases() []string
		FailedTestCases() []string
	}
	if !errors.As(err, &reported) {
		t.Fatalf("DeleteTests error %T does not report deleted/failed test cases", err)
	}
	gotDeleted := reported.DeletedTestCases()
	wantDeleted := []string{"test-1", "test-3", "test-5"}
	if len(gotDeleted) != len(wantDeleted) || len(partial.Deleted) != len(wantDeleted) {
		t.Fatalf("DeletedTestCases = %v (struct %v), want %v", gotDeleted, partial.Deleted, wantDeleted)
	}
	for i := range wantDeleted {
		if gotDeleted[i] != wantDeleted[i] || partial.Deleted[i] != wantDeleted[i] {
			t.Fatalf("DeletedTestCases = %v (struct %v), want %v", gotDeleted, partial.Deleted, wantDeleted)
		}
	}
	// Mutating the returned slice must not corrupt the error's internal state.
	gotDeleted[0] = "mutated"
	if reported.DeletedTestCases()[0] != "test-1" || partial.Deleted[0] != "test-1" {
		t.Fatal("DeletedTestCases did not return a defensive copy")
	}

	gotFailed := reported.FailedTestCases()
	wantFailed := []string{"test-2", "test-4"}
	if len(gotFailed) != len(wantFailed) || len(partial.Failed) != len(wantFailed) {
		t.Fatalf("FailedTestCases = %v (struct %v), want %v", gotFailed, partial.Failed, wantFailed)
	}
	for i := range wantFailed {
		if gotFailed[i] != wantFailed[i] || partial.Failed[i] != wantFailed[i] {
			t.Fatalf("FailedTestCases = %v (struct %v), want %v", gotFailed, partial.Failed, wantFailed)
		}
	}

	if n := logs.FilterMessage("failed to delete the testcase").Len(); n != 2 {
		t.Fatalf("want 2 ERROR lines for test-2 and test-4, got %d: %v", n, logs.All())
	}
	if n := logs.FilterMessage("the testcase to delete is already gone").Len(); n != 1 {
		t.Fatalf("want 1 Debug line for test-3, got %d: %v", n, logs.All())
	}
}

// When every requested test case fails to delete, DeleteTests still attempts
// all of them, joins their errors, and reports an empty deleted list.
func TestDeleteTestsAllFailuresReportsEmptyDeleted(t *testing.T) {
	root := t.TempDir()
	dir := writeTestCaseFiles(t, root, "set-1")
	for _, blocked := range []string{"test-1", "test-2"} {
		if err := os.MkdirAll(filepath.Join(dir, blocked+".yaml", "x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ts := New(zap.NewNop(), root)

	err := ts.DeleteTests(context.Background(), "set-1", []string{"test-1", "test-2"})
	if err == nil {
		t.Fatal("DeleteTests returned nil when every file failed")
	}
	var multi interface{ Unwrap() []error }
	if !errors.As(err, &multi) || len(multi.Unwrap()) != 2 {
		t.Fatalf("DeleteTests error does not wrap a 2-error join: %v", err)
	}
	if !strings.Contains(err.Error(), "test-1") || !strings.Contains(err.Error(), "test-2") {
		t.Fatalf("DeleteTests joined error %q should name both test-1 and test-2", err.Error())
	}
	var reported interface {
		DeletedTestCases() []string
		FailedTestCases() []string
	}
	if !errors.As(err, &reported) {
		t.Fatalf("DeleteTests error %T does not report deleted/failed test cases", err)
	}
	if len(reported.DeletedTestCases()) != 0 {
		t.Fatalf("DeletedTestCases = %v, want empty", reported.DeletedTestCases())
	}
	if got := reported.FailedTestCases(); len(got) != 2 || got[0] != "test-1" || got[1] != "test-2" {
		t.Fatalf("FailedTestCases = %v, want [test-1 test-2]", got)
	}
}

func TestPartialDeleteErrorMatchesEveryJoinedCause(t *testing.T) {
	errA := errors.New("failure A")
	errB := errors.New("failure B")
	pe := &PartialDeleteError{
		Deleted: []string{"test-1"},
		Failed:  []string{"test-2", "test-3"},
		Err:     errors.Join(errA, errB),
	}
	if !errors.Is(pe, errA) || !errors.Is(pe, errB) {
		t.Fatalf("PartialDeleteError must match both joined causes via errors.Is: %v", pe)
	}
	var nilErr *PartialDeleteError
	if nilErr.Error() != "" || nilErr.Unwrap() != nil || nilErr.DeletedTestCases() != nil || nilErr.FailedTestCases() != nil {
		t.Fatal("nil *PartialDeleteError methods must return zero values")
	}
}

func writeAssetFixture(t *testing.T, root, set, name string) string {
	t.Helper()
	assetDir := filepath.Join(root, set, "assets", name)
	if err := os.MkdirAll(filepath.Join(assetDir, "upload"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assetDir, "body.txt"), []byte("large-body"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assetDir, "upload", "part.bin"), []byte("part"), 0o600); err != nil {
		t.Fatal(err)
	}
	return assetDir
}

func TestDeleteTestsRemovesCaseAssetsAndKeepsSiblings(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "keploy")
	ts := New(zap.NewNop(), root)

	large := strings.Repeat("a", LargeBodyThreshold+1)
	tc1 := &models.TestCase{
		Version: models.GetVersion(),
		Name:    "test-1",
		Kind:    models.HTTP,
		HTTPReq: models.HTTPReq{
			Method: models.Method("POST"),
			URL:    "http://example.com/upload",
			Body:   large,
			Form: []models.FormData{{
				Key:          "upload",
				FileNames:    []string{"doc.txt"},
				FileContents: [][]byte{[]byte("file-bytes")},
			}},
		},
		HTTPResp: models.HTTPResp{StatusCode: 200},
	}
	tc2 := &models.TestCase{
		Version:  models.GetVersion(),
		Name:     "test-2",
		Kind:     models.HTTP,
		HTTPReq:  models.HTTPReq{Method: models.Method("POST"), URL: "http://example.com/keep", Body: large},
		HTTPResp: models.HTTPResp{StatusCode: 200},
	}
	tc3 := &models.TestCase{
		Version:  models.GetVersion(),
		Name:     "test-3",
		Kind:     models.HTTP,
		HTTPReq:  models.HTTPReq{Method: models.Method("GET"), URL: "http://example.com/plain"},
		HTTPResp: models.HTTPResp{StatusCode: 200},
	}
	for _, tc := range []*models.TestCase{tc1, tc2, tc3} {
		if err := ts.InsertTestCase(ctx, tc, "set-1", false); err != nil {
			t.Fatalf("InsertTestCase(%s): %v", tc.Name, err)
		}
	}

	asset1 := filepath.Join(root, "set-1", "assets", "test-1")
	asset2 := filepath.Join(root, "set-1", "assets", "test-2")
	if _, err := os.Stat(filepath.Join(asset1, "body.txt")); err != nil {
		t.Fatalf("expected test-1 body asset before delete: %v", err)
	}
	if _, err := os.Stat(filepath.Join(asset1, "upload", "doc.txt")); err != nil {
		t.Fatalf("expected test-1 form asset before delete: %v", err)
	}

	if err := ts.DeleteTests(ctx, "set-1", []string{"test-1", "test-3"}); err != nil {
		t.Fatalf("DeleteTests: %v", err)
	}
	testsDir := filepath.Join(root, "set-1", "tests")
	if onDisk(t, testsDir, "test-1") || onDisk(t, testsDir, "test-3") {
		t.Fatal("deleted test case YAML still on disk")
	}
	if _, err := os.Lstat(asset1); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("test-1 assets directory still present after DeleteTests: %v", err)
	}
	if !onDisk(t, testsDir, "test-2") {
		t.Fatal("sibling test-2 YAML was unexpectedly deleted")
	}
	if _, err := os.Stat(filepath.Join(asset2, "body.txt")); err != nil {
		t.Fatalf("sibling test-2 assets unexpectedly removed: %v", err)
	}
}

func TestDeleteTestsCleansUpOrphanedAssetsWhenYAMLAlreadyGone(t *testing.T) {
	root := filepath.Join(t.TempDir(), "keploy")
	writeTestCaseFiles(t, root, "set-1")
	assetDir := writeAssetFixture(t, root, "set-1", "test-1")
	core, logs := observer.New(zapcore.DebugLevel)
	ts := New(zap.New(core), root)

	if err := ts.DeleteTests(context.Background(), "set-1", []string{"test-1"}); err != nil {
		t.Fatalf("DeleteTests with orphaned assets: %v, want nil", err)
	}
	if _, err := os.Lstat(assetDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphaned assets directory still present: %v", err)
	}
	if n := logs.FilterLevelExact(zapcore.ErrorLevel).Len(); n != 0 {
		t.Fatalf("unexpected ERROR logs: %v", logs.FilterLevelExact(zapcore.ErrorLevel).All())
	}
}

func TestDeleteTestsAssetDeleteFailureCountsAsPartialFailure(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires non-root unix to enforce directory read-only mode")
	}
	root := filepath.Join(t.TempDir(), "keploy")
	dir := writeTestCaseFiles(t, root, "set-1", "test-1", "test-2", "test-5")
	// test-4.yaml is a non-empty directory so its YAML delete fails; its
	// assets must stay untouched because test-4 remains in the set.
	if err := os.MkdirAll(filepath.Join(dir, "test-4.yaml", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	asset1 := writeAssetFixture(t, root, "set-1", "test-1")
	asset2 := writeAssetFixture(t, root, "set-1", "test-2")
	asset3 := writeAssetFixture(t, root, "set-1", "test-3") // YAML already absent
	asset4 := writeAssetFixture(t, root, "set-1", "test-4")
	asset5 := writeAssetFixture(t, root, "set-1", "test-5")

	// Make test-2's asset directory read-only so unlinking its contents fails.
	if err := os.Chmod(asset2, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(asset2, 0o755) })

	core, logs := observer.New(zapcore.DebugLevel)
	ts := New(zap.New(core), root)

	err := ts.DeleteTests(context.Background(), "set-1", []string{"test-1", "test-2", "test-3", "test-4", "test-5"})
	if err == nil {
		t.Fatal("DeleteTests returned nil when test-2 assets and test-4 YAML failed")
	}
	var partial *PartialDeleteError
	if !errors.As(err, &partial) {
		t.Fatalf("err %T does not match *PartialDeleteError", err)
	}
	wantDeleted := []string{"test-1", "test-3", "test-5"}
	if strings.Join(partial.DeletedTestCases(), ",") != strings.Join(wantDeleted, ",") {
		t.Fatalf("Deleted = %v, want %v", partial.DeletedTestCases(), wantDeleted)
	}
	wantFailed := []string{"test-2", "test-4"}
	if strings.Join(partial.FailedTestCases(), ",") != strings.Join(wantFailed, ",") {
		t.Fatalf("Failed = %v, want %v", partial.FailedTestCases(), wantFailed)
	}
	var multi interface{ Unwrap() []error }
	if !errors.As(err, &multi) || len(multi.Unwrap()) != 2 {
		t.Fatalf("expected 2 joined errors, got: %v", err)
	}
	if !strings.Contains(err.Error(), "test-2") || !strings.Contains(err.Error(), "test-4") {
		t.Fatalf("joined error %q should name test-2 and test-4", err.Error())
	}
	for _, gone := range []string{asset1, asset3, asset5} {
		if _, statErr := os.Lstat(gone); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected %s to be deleted, got: %v", gone, statErr)
		}
	}
	if _, statErr := os.Stat(filepath.Join(asset4, "body.txt")); statErr != nil {
		t.Fatalf("test-4 assets were deleted even though test-4.yaml could not be deleted: %v", statErr)
	}
	if logs.FilterLevelExact(zapcore.ErrorLevel).Len() < 2 {
		t.Fatalf("expected ERROR logs for test-2 assets and test-4 yaml, got: %v", logs.All())
	}

	// Unblock test-2's assets and retry: test-2.yaml is already gone, and the
	// retry must finish cleaning up test-2's assets and return nil.
	if err := os.Chmod(asset2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ts.DeleteTests(context.Background(), "set-1", []string{"test-2"}); err != nil {
		t.Fatalf("retry DeleteTests(test-2) after unblocking assets: %v", err)
	}
	if _, statErr := os.Lstat(asset2); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("test-2 assets still present after retry: %v", statErr)
	}
}

func TestDeleteTestsAssetDeletionIsSymlinkSafe(t *testing.T) {
	t.Run("assets-dir-symlink-escaping-root-refused-and-counted-failed", func(t *testing.T) {
		base := t.TempDir()
		root := filepath.Join(base, "keploy")
		outside := filepath.Join(base, "outside")
		if err := os.MkdirAll(filepath.Join(outside, "test-1"), 0o755); err != nil {
			t.Fatal(err)
		}
		kept := filepath.Join(outside, "test-1", "secret.txt")
		if err := os.WriteFile(kept, []byte("KEEP ME\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		writeTestCaseFiles(t, root, "set-1", "test-1")
		if err := os.Symlink(outside, filepath.Join(root, "set-1", "assets")); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}

		ts := New(zap.NewNop(), root)
		err := ts.DeleteTests(context.Background(), "set-1", []string{"test-1"})
		if err == nil || !strings.Contains(err.Error(), "only inside its recording") {
			t.Fatalf("DeleteTests err = %v, want recording escape refusal", err)
		}
		var partial *PartialDeleteError
		if !errors.As(err, &partial) {
			t.Fatalf("err %T does not match *PartialDeleteError", err)
		}
		if len(partial.DeletedTestCases()) != 0 || strings.Join(partial.FailedTestCases(), ",") != "test-1" {
			t.Fatalf("partial = deleted:%v failed:%v, want deleted:[] failed:[test-1]", partial.DeletedTestCases(), partial.FailedTestCases())
		}
		if got, rerr := os.ReadFile(kept); rerr != nil || string(got) != "KEEP ME\n" {
			t.Fatalf("outside file modified or deleted: %q (%v)", string(got), rerr)
		}
	})

	t.Run("case-asset-dir-symlink-escaping-root-does-not-delete-target", func(t *testing.T) {
		base := t.TempDir()
		root := filepath.Join(base, "keploy")
		outside := filepath.Join(base, "outside")
		if err := os.MkdirAll(outside, 0o755); err != nil {
			t.Fatal(err)
		}
		kept := filepath.Join(outside, "secret.txt")
		if err := os.WriteFile(kept, []byte("KEEP ME\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		writeTestCaseFiles(t, root, "set-1", "test-1")
		assetsRoot := filepath.Join(root, "set-1", "assets")
		if err := os.MkdirAll(assetsRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(assetsRoot, "test-1")
		if err := os.Symlink(outside, link); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}

		ts := New(zap.NewNop(), root)
		if err := ts.DeleteTests(context.Background(), "set-1", []string{"test-1"}); err != nil {
			t.Fatalf("DeleteTests: %v", err)
		}
		if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("symlink entry %s was not removed: %v", link, err)
		}
		if got, rerr := os.ReadFile(kept); rerr != nil || string(got) != "KEEP ME\n" {
			t.Fatalf("outside target modified or deleted: %q (%v)", string(got), rerr)
		}
	})

	t.Run("nested-asset-symlink-escaping-root-does-not-delete-target", func(t *testing.T) {
		base := t.TempDir()
		root := filepath.Join(base, "keploy")
		outside := filepath.Join(base, "outside")
		if err := os.MkdirAll(outside, 0o755); err != nil {
			t.Fatal(err)
		}
		kept := filepath.Join(outside, "secret.txt")
		if err := os.WriteFile(kept, []byte("KEEP ME\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		writeTestCaseFiles(t, root, "set-1", "test-1")
		assetDir := writeAssetFixture(t, root, "set-1", "test-1")
		if err := os.Symlink(outside, filepath.Join(assetDir, "linked-sub")); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}

		ts := New(zap.NewNop(), root)
		if err := ts.DeleteTests(context.Background(), "set-1", []string{"test-1"}); err != nil {
			t.Fatalf("DeleteTests: %v", err)
		}
		if _, err := os.Lstat(assetDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("assetDir %s still present: %v", assetDir, err)
		}
		if got, rerr := os.ReadFile(kept); rerr != nil || string(got) != "KEEP ME\n" {
			t.Fatalf("outside target modified or deleted: %q (%v)", string(got), rerr)
		}
	})
}

func TestDeleteTestsRefusesPathTraversalIDs(t *testing.T) {
	root := filepath.Join(t.TempDir(), "keploy")
	testsDir := writeTestCaseFiles(t, root, "set-1", "keep", "test-1")
	keepAsset := writeAssetFixture(t, root, "set-1", "keep")
	delAsset := writeAssetFixture(t, root, "set-1", "test-1")

	badIDs := []string{"", ".", "..", "../tests", "a/b"}
	ts := New(zap.NewNop(), root)
	err := ts.DeleteTests(context.Background(), "set-1", append(append([]string(nil), badIDs...), "test-1"))
	if err == nil {
		t.Fatal("DeleteTests returned nil for invalid/traversal testcase IDs")
	}
	var partial *PartialDeleteError
	if !errors.As(err, &partial) {
		t.Fatalf("err %T does not match *PartialDeleteError", err)
	}
	if strings.Join(partial.DeletedTestCases(), ",") != "test-1" {
		t.Fatalf("Deleted = %v, want [test-1]", partial.DeletedTestCases())
	}
	if strings.Join(partial.FailedTestCases(), "|") != strings.Join(badIDs, "|") {
		t.Fatalf("Failed = %q, want %q", partial.FailedTestCases(), badIDs)
	}
	if onDisk(t, testsDir, "test-1") {
		t.Fatal("valid test-1 YAML was not deleted")
	}
	if _, statErr := os.Lstat(delAsset); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("valid test-1 assets were not deleted: %v", statErr)
	}
	if !onDisk(t, testsDir, "keep") {
		t.Fatal("keep.yaml was unexpectedly deleted")
	}
	if _, statErr := os.Stat(filepath.Join(keepAsset, "body.txt")); statErr != nil {
		t.Fatalf("keep assets were unexpectedly deleted: %v", statErr)
	}
}
