package mockdb

import (
	"path/filepath"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.uber.org/zap"
)

func TestLockSetFiles_TimesOutWhenWriterWedgedAndReleasesPartialLocks(t *testing.T) {
	base := t.TempDir()
	ys := NewWithFormat(zap.NewNop(), base, "mocks", yaml.FormatYAML)
	setID := "test-set-0"

	// Hold the YAML stripe lock as a wedged disk writer would.
	yamlLock := getMockFileLock(mockFileLockKey(filepath.Join(base, setID), "mocks", yaml.FormatYAML))
	yamlLock.Lock()

	start := time.Now()
	unlock, ok := ys.LockSetFiles(setID, 40*time.Millisecond)
	elapsed := time.Since(start)
	if ok || unlock != nil {
		if unlock != nil {
			unlock()
		}
		yamlLock.Unlock()
		t.Fatalf("LockSetFiles succeeded while writer lock was held")
	}
	if elapsed > 2*time.Second {
		yamlLock.Unlock()
		t.Fatalf("LockSetFiles waited %v, want bounded near 40ms", elapsed)
	}

	// Once the writer releases its lock, LockSetFiles must acquire all locks
	// cleanly (proving no partial locks leaked on the timed-out attempt).
	yamlLock.Unlock()
	unlock, ok = ys.LockSetFiles(setID, 200*time.Millisecond)
	if !ok || unlock == nil {
		t.Fatalf("LockSetFiles failed after writer released lock")
	}
	unlock()
}
