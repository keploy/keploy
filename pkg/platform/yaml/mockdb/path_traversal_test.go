package mockdb

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"
)

// A test-set ID is one folder under MockPath (see DeleteMocksForSet's
// guard). The write/read entry points below previously joined it
// unchecked, so "../escape" would write or read outside the mocks
// directory. Every entry point must refuse traversal-shaped IDs
// without touching the filesystem outside (or inside) the root.
func TestMockDBRejectsTraversalTestSetIDs(t *testing.T) {
	badIDs := []string{"../escape", "a/b", "..", "/abs/path", "", `C:\win`}

	assertNothingEscaped := func(t *testing.T, dir string) {
		t.Helper()
		if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "escape")); !os.IsNotExist(err) {
			t.Fatalf("traversal output exists outside the mocks dir (stat err=%v)", err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("rejected IDs must write nothing inside the mocks dir either, found %v", entries)
		}
	}

	for _, id := range badIDs {
		t.Run("insert/"+id, func(t *testing.T) {
			clearRegistry(t)
			dir := t.TempDir()
			ys := New(zap.NewNop(), dir, "mocks")
			defer func() { _ = ys.Close() }()
			if err := ys.InsertMock(context.Background(), httpMock("mock-0"), id); err == nil {
				t.Fatalf("InsertMock with testSetID %q succeeded, want rejection", id)
			}
			assertNothingEscaped(t, dir)
		})

		t.Run("update/"+id, func(t *testing.T) {
			clearRegistry(t)
			dir := t.TempDir()
			ys := New(zap.NewNop(), dir, "mocks")
			defer func() { _ = ys.Close() }()
			if err := ys.UpdateMocks(context.Background(), id, nil, time.Time{}, time.Time{}); err == nil {
				t.Fatalf("UpdateMocks with testSetID %q succeeded, want rejection", id)
			}
			assertNothingEscaped(t, dir)
		})

		t.Run("read/"+id, func(t *testing.T) {
			clearRegistry(t)
			dir := t.TempDir()
			ys := New(zap.NewNop(), dir, "mocks")
			defer func() { _ = ys.Close() }()
			if _, err := ys.GetTestSetMocks(context.Background(), id, time.Time{}, time.Time{}, nil, nil); err == nil {
				t.Fatalf("GetTestSetMocks with testSetID %q succeeded, want rejection", id)
			}
			assertNothingEscaped(t, dir)
		})

		t.Run("persistLearned/"+id, func(t *testing.T) {
			clearRegistry(t)
			dir := t.TempDir()
			ys := New(zap.NewNop(), dir, "mocks")
			defer func() { _ = ys.Close() }()
			if _, err := ys.persistLearned(context.Background(), id, nil); err == nil {
				t.Fatalf("persistLearned with testSetID %q succeeded, want rejection", id)
			}
			assertNothingEscaped(t, dir)
		})
	}

	// A well-formed ID still works end to end (the guard must not
	// reject the names recording actually generates).
	t.Run("valid id still inserts", func(t *testing.T) {
		clearRegistry(t)
		dir := t.TempDir()
		ys := New(zap.NewNop(), dir, "mocks")
		defer func() { _ = ys.Close() }()
		if err := ys.InsertMock(context.Background(), httpMock("mock-0"), "test-set-0"); err != nil {
			t.Fatalf("InsertMock with valid id: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "test-set-0")); err != nil {
			t.Fatalf("valid insert did not create the set dir: %v", err)
		}
	})
}
