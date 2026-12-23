package log

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// inTempDir points the OS temp directory at a directory of the test's own, on
// every platform: TMPDIR on Unix, TMP and TEMP on Windows.
func inTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, v := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(v, dir)
	}
	return dir
}

// A log is closed once and removed by default (so --help, report, mock record,
// and failed validations leave no temp file behind). The second close of the
// same log is a no-op: no error, and nothing now at the log's name is removed
// or changed.
func TestCloseLogFileOfAClosedLogIsANoOp(t *testing.T) {
	inTempDir(t)
	f, _, err := createLogFile()
	if err != nil {
		t.Fatal(err)
	}
	if err := CloseLogFile(f); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(f.Name()); !os.IsNotExist(err) {
		t.Fatalf("default CloseLogFile left the log on disk (lstat: %v)", err)
	}
	if err := os.WriteFile(f.Name(), []byte("another's\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CloseLogFile(f); err != nil {
		t.Errorf("the second close of a log = %v, want a no-op", err)
	}
	if err := DiscardLogFile(f); err != nil {
		t.Errorf("DiscardLogFile of a closed log = %v, want a no-op", err)
	}
	if err := RemoveLogFile(f); err != nil {
		t.Errorf("RemoveLogFile of a closed log = %v, want a no-op", err)
	}
	if b, err := os.ReadFile(f.Name()); err != nil || string(b) != "another's\n" {
		t.Errorf("closing a closed log removed or changed the file now at its name: %q, %v", b, err)
	}
}

func TestKeepLogFileRetainsLogAndDiscardOverridesIt(t *testing.T) {
	inTempDir(t)
	f, _, err := createLogFile()
	if err != nil {
		t.Fatal(err)
	}
	KeepLogFile(f)
	if err := CloseLogFile(f); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(f.Name()); err != nil {
		t.Fatalf("KeepLogFile + CloseLogFile must keep the log file on disk so the printed logs: path exists (lstat: %v)", err)
	}

	f2, _, err := createLogFile()
	if err != nil {
		t.Fatal(err)
	}
	KeepLogFile(f2)
	if err := DiscardLogFile(f2); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(f2.Name()); !os.IsNotExist(err) {
		t.Fatalf("DiscardLogFile must remove the log even after KeepLogFile (lstat: %v)", err)
	}
}

func TestPruneOldLogFilesKeepsNewestTen(t *testing.T) {
	dir := inTempDir(t)
	base := time.Now().Add(-time.Hour)
	for i := 0; i < 12; i++ {
		p := filepath.Join(dir, fmt.Sprintf("keploy-logs-%02d.txt", i))
		if err := os.WriteFile(p, []byte("log\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		ts := base.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	unrelated := filepath.Join(dir, "other.txt")
	if err := os.WriteFile(unrelated, []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	f, _, err := createLogFile()
	if err != nil {
		t.Fatal(err)
	}
	KeepLogFile(f)
	if err := CloseLogFile(f); err != nil {
		t.Fatal(err)
	}

	matches, err := filepath.Glob(filepath.Join(dir, LogFilePattern))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != maxKeptLogFiles {
		t.Fatalf("kept %d log files, want %d: %v", len(matches), maxKeptLogFiles, matches)
	}
	if _, err := os.Lstat(f.Name()); err != nil {
		t.Fatalf("newest log file %s was pruned: %v", f.Name(), err)
	}
	for _, old := range []string{"keploy-logs-00.txt", "keploy-logs-01.txt", "keploy-logs-02.txt"} {
		if _, err := os.Lstat(filepath.Join(dir, old)); !os.IsNotExist(err) {
			t.Errorf("old log file %s should have been pruned (lstat: %v)", old, err)
		}
	}
	if _, err := os.Lstat(unrelated); err != nil {
		t.Errorf("unrelated file was removed: %v", err)
	}
}

// A file this process did not create as its log is not its to remove.
func TestCloseLogFileLeavesAFileThatIsNotALog(t *testing.T) {
	dir := inTempDir(t)
	other, err := os.Create(filepath.Join(dir, "not-a-log.txt"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	if err := RemoveLogFile(other); err != nil {
		t.Errorf("RemoveLogFile of a file that is no log = %v, want a no-op", err)
	}
	if err := CloseLogFile(other); err != nil {
		t.Errorf("CloseLogFile of a file that is no log = %v, want a no-op", err)
	}
	if _, err := os.Lstat(other.Name()); err != nil {
		t.Errorf("closing a file that is no log removed it: %v", err)
	}
}
