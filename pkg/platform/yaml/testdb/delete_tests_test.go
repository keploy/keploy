package testdb

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
