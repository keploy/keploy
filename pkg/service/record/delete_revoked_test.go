package record

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/platform/yaml/testdb"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// fakeDeleter records each DeleteTests call and fails the names in fail; a
// batch of more than one name fails when batchFails is set, after deleting
// those before the first failing one, as a store that stops part way does.
type fakeDeleter struct {
	calls      [][]string
	fail       map[string]error
	batchFails bool
	gone       map[string]bool
}

func (f *fakeDeleter) DeleteTests(_ context.Context, _ string, ids []string) error {
	f.calls = append(f.calls, append([]string(nil), ids...))
	if f.gone == nil {
		f.gone = map[string]bool{}
	}
	for i, id := range ids {
		if f.gone[id] {
			return fmt.Errorf("delete %s: %w", id, fs.ErrNotExist)
		}
		if err := f.fail[id]; err != nil || (f.batchFails && len(ids) > 1 && i == len(ids)/2) {
			if err == nil {
				err = errors.New("the store stopped part way")
			}
			return err
		}
		f.gone[id] = true
	}
	return nil
}

func deletedNames(m map[string]struct{}) []string {
	var k []string
	for n := range m {
		k = append(k, n)
	}
	sort.Strings(k)
	return k
}

// The revoked test cases are deleted in one call: a shared loss can revoke
// thousands, and a store may make each call a round trip.
func TestDeleteRevokedAsksForThemAllInOneCall(t *testing.T) {
	f := &fakeDeleter{}
	got := deleteRevoked(context.Background(), zap.NewNop(), f, "set", []string{"a", "b", "c"})
	if len(f.calls) != 1 || len(f.calls[0]) != 3 {
		t.Fatalf("DeleteTests calls %v, want one with all three names", f.calls)
	}
	if fmt.Sprint(deletedNames(got)) != "[a b c]" {
		t.Fatalf("deleted %v, want [a b c]", deletedNames(got))
	}
}

// When the one call fails, each name is deleted on its own: one that cannot
// be deleted stays in the set and is not counted, the others are, and one
// the failed batch had deleted already (gone on the retry) counts as deleted.
func TestDeleteRevokedFallsBackToOneByOneWhenTheBatchFails(t *testing.T) {
	f := &fakeDeleter{fail: map[string]error{"c": errors.New("permission denied")}}
	got := deleteRevoked(context.Background(), zap.NewNop(), f, "set", []string{"a", "b", "c", "d"})
	if len(f.calls) != 5 {
		t.Fatalf("DeleteTests calls %v, want the batch then one per name", f.calls)
	}
	if fmt.Sprint(deletedNames(got)) != "[a b d]" {
		t.Fatalf("deleted %v, want [a b d]: c could not be deleted, a and b were deleted by the batch that stopped at c", deletedNames(got))
	}
	f = &fakeDeleter{batchFails: true}
	got = deleteRevoked(context.Background(), zap.NewNop(), f, "set", []string{"a", "b", "c", "d"})
	if fmt.Sprint(deletedNames(got)) != "[a b c d]" {
		t.Fatalf("deleted %v after a batch that stopped part way, want all four", deletedNames(got))
	}
}

// The yaml store's delete of a file that is not there (DeleteRecordingFileF,
// which its DeleteTests calls) says so as fs.ErrNotExist, which
// deleteRevoked's retry reads as deleted.
func TestDeleteRecordingFileSaysAMissingFileIsNotThere(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x.yaml"), []byte("a: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := yaml.DeleteRecordingFileF(zap.NewNop(), dir, dir, "x", yaml.FormatYAML); err != nil {
		t.Fatalf("deleting a file that is there: %v", err)
	}
	if err := yaml.DeleteRecordingFileF(zap.NewNop(), dir, dir, "x", yaml.FormatYAML); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("deleting a file that is not there: %v, want one that is fs.ErrNotExist", err)
	}
}

// With the yaml store, a batch that stops at a test case it cannot delete has
// deleted those before it; the one-by-one retry deletes the rest, finds the
// earlier ones gone and counts them deleted, and the only failure said is the
// test case that stays: no ERROR claims a deleted test case failed.
func TestDeleteRevokedWithTheYamlStoreSaysOnlyTheTestCaseThatStays(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "set", "tests")
	for _, n := range []string{"a", "b", "d"} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, n+".yaml"), []byte("kind: Http\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// c cannot be deleted: a non-empty directory stands in its file's place.
	if err := os.MkdirAll(filepath.Join(dir, "c.yaml", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	core, logs := observer.New(zapcore.DebugLevel)
	logger := zap.New(core)
	got := deleteRevoked(context.Background(), logger, testdb.New(logger, root), "set", []string{"a", "b", "c", "d"})
	if fmt.Sprint(deletedNames(got)) != "[a b d]" {
		t.Fatalf("deleted %v, want [a b d]", deletedNames(got))
	}
	for _, e := range logs.FilterLevelExact(zapcore.ErrorLevel).All() {
		if f, ok := e.ContextMap()["testcase id"]; ok && f != "c" {
			t.Fatalf("ERROR %q names %v, a test case the batch deleted", e.Message, f)
		}
		if f, ok := e.ContextMap()["file"]; ok && f != filepath.Join(dir, "c.yaml") {
			t.Fatalf("ERROR %q names %v, a test case the batch deleted", e.Message, f)
		}
	}
	if logs.FilterMessageSnippet("leaving it in the set").Len() != 1 {
		t.Fatalf("want one WARN for c, the test case that stays: %v", logs.All())
	}
}

type countingYamlDeleter struct {
	inner testCaseDeleter
	calls int
}

func (c *countingYamlDeleter) DeleteTests(ctx context.Context, setID string, ids []string) error {
	c.calls++
	return c.inner.DeleteTests(ctx, setID, ids)
}

// With *testdb.TestYaml's partial-delete reporting, deleteRevoked finishes in
// a single batch call without per-name retries, drops the caller's count by
// only the deleted cases, and logs the unremovable case once.
func TestDeleteRevokedUsesPartialDeleteReportWithoutRetrying(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "set", "tests")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"a", "b", "d"} {
		if err := os.WriteFile(filepath.Join(dir, n+".yaml"), []byte("kind: Http\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "c.yaml", "x"), 0o755); err != nil {
		t.Fatal(err)
	}

	core, logs := observer.New(zapcore.DebugLevel)
	logger := zap.New(core)
	wrapped := &countingYamlDeleter{inner: testdb.New(logger, root)}

	recordedCount := 4
	got := deleteRevoked(context.Background(), logger, wrapped, "set", []string{"a", "b", "c", "d"})
	recordedCount -= len(got)

	if wrapped.calls != 1 {
		t.Fatalf("DeleteTests called %d times, want 1 (no per-name retry when partial report is returned)", wrapped.calls)
	}
	if fmt.Sprint(deletedNames(got)) != "[a b d]" {
		t.Fatalf("deleted %v, want [a b d]", deletedNames(got))
	}
	if recordedCount != 1 {
		t.Fatalf("recordedCount = %d after partial delete, want 1 (only c remains)", recordedCount)
	}
	for _, gone := range []string{"a", "b", "d"} {
		if _, err := os.Stat(filepath.Join(dir, gone+".yaml")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s should be removed from disk, stat err=%v", gone, err)
		}
	}
	if n := logs.FilterMessage("failed to delete the testcase").Len(); n != 1 {
		t.Fatalf("want 1 ERROR for c (no retry duplicate), got %d: %v", n, logs.All())
	}
	if n := logs.FilterMessageSnippet("leaving it in the set").Len(); n != 1 {
		t.Fatalf("want 1 WARN for c, got %d: %v", n, logs.All())
	}

	// All-failing batch also completes in one call and drops the count by 0.
	wrapped.calls = 0
	gotNone := deleteRevoked(context.Background(), logger, wrapped, "set", []string{"c"})
	if wrapped.calls != 1 {
		t.Fatalf("all-failing DeleteTests called %d times, want 1", wrapped.calls)
	}
	if len(gotNone) != 0 {
		t.Fatalf("deleted %v when all failed, want empty", deletedNames(gotNone))
	}
}

// The batch's error joins every failure, so it is said once, not on each
// staying test case's WARN: there it would repeat every other test case's
// failure, and a shared loss that revokes thousands would log their square.
func TestDeleteRevokedSaysThePartialDeleteErrorOnce(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "set", "tests")
	names := []string{"a", "b", "c", "d"}
	for _, n := range names {
		if err := os.MkdirAll(filepath.Join(dir, n+".yaml", "x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	core, logs := observer.New(zapcore.WarnLevel)
	logger := zap.New(core)
	got := deleteRevoked(context.Background(), logger, testdb.New(zap.NewNop(), root), "set", names)
	if len(got) != 0 {
		t.Fatalf("deleted %v, want none", deletedNames(got))
	}
	perName := logs.FilterMessageSnippet("leaving it in the set").All()
	if len(perName) != len(names) {
		t.Fatalf("want one WARN per staying test case, got %d: %v", len(perName), logs.All())
	}
	for _, e := range perName {
		own := e.ContextMap()["testCase"]
		for _, f := range e.Context {
			if f.Type != zapcore.ErrorType {
				continue
			}
			for _, other := range names {
				if other != own && strings.Contains(f.Interface.(error).Error(), other+".yaml") {
					t.Fatalf("WARN for %v carries %s's failure: %v", own, other, f.Interface)
				}
			}
		}
	}
	summary := logs.FilterMessageSnippet("could not be deleted").All()
	if len(summary) != 1 {
		t.Fatalf("want the batch's error said once, got %d: %v", len(summary), logs.All())
	}
	for _, n := range names {
		if s := fmt.Sprint(summary[0].ContextMap()["error"]); !strings.Contains(s, n+".yaml") {
			t.Fatalf("the batch's error %q does not say %s's failure", s, n)
		}
	}
}
