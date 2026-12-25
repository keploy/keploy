//go:build windows

package reportdb

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

const (
	spillMinFreeFloorBytes int64 = 64 << 20
	spillMaxFreeFloorBytes int64 = 1 << 30
	spillFreeCheckStep     int64 = 4 << 20
)

var (
	// ErrSpillLowDiskSpace indicates available disk space is below the safety
	// floor required for spilling test results.
	ErrSpillLowDiskSpace = errors.New("report spill: available disk space below safety floor")
)

func spillFreeSpaceFloor(totalBytes int64) int64 {
	floor := spillMinFreeFloorBytes
	if totalBytes > 0 {
		if pct := (totalBytes / 100) * 5; pct > floor {
			floor = pct
		}
		if floor > spillMaxFreeFloorBytes {
			floor = spillMaxFreeFloorBytes
		}
	}
	return floor
}

func dirFreeSpaceWindows(dir string) (availBytes, totalBytes int64, ok bool) {
	ptr, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, 0, false
	}
	var freeAvail, total, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(ptr, &freeAvail, &total, &totalFree); err != nil {
		return 0, 0, false
	}
	if freeAvail > 1<<63-1 {
		freeAvail = 1<<63 - 1
	}
	if total > 1<<63-1 {
		total = 1<<63 - 1
	}
	return int64(freeAvail), int64(total), true
}

// openSpillFile creates a temporary file with FILE_FLAG_DELETE_ON_CLOSE so
// Windows automatically deletes the file even if the process is killed
// abruptly, and returns its path so Close can log any failed cleanup.
func openSpillFile(reportDir string) (*os.File, string, error) {
	dir := os.TempDir()
	if avail, total, ok := dirFreeSpaceWindows(dir); ok && avail < spillFreeSpaceFloor(total) {
		fallback := ""
		if reportDir != "" {
			if info, err := os.Stat(reportDir); err == nil && info.IsDir() {
				fallback = reportDir
			} else if parent := filepath.Dir(reportDir); parent != "" && parent != reportDir {
				if info, err := os.Stat(parent); err == nil && info.IsDir() {
					fallback = parent
				}
			}
		}
		if fallback != "" {
			if fbAvail, fbTotal, fbOK := dirFreeSpaceWindows(fallback); fbOK && fbAvail >= spillFreeSpaceFloor(fbTotal) {
				dir = fallback
			} else {
				return nil, "", fmt.Errorf("%w: %s has %d bytes free", ErrSpillLowDiskSpace, dir, avail)
			}
		} else {
			return nil, "", fmt.Errorf("%w: %s has %d bytes free", ErrSpillLowDiskSpace, dir, avail)
		}
	}

	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, "", err
	}
	name := fmt.Sprintf("keploy-report-results-%d-%s.spill", os.Getpid(), hex.EncodeToString(rnd[:]))
	path := filepath.Join(dir, name)
	pathPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, "", err
	}
	// FILE_FLAG_DELETE_ON_CLOSE guarantees the OS removes the file when the
	// last handle closes (normal exit, crash, or Task Manager termination).
	flags := uint32(windows.FILE_ATTRIBUTE_TEMPORARY | windows.FILE_FLAG_DELETE_ON_CLOSE)
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	h, err := windows.CreateFile(
		pathPtr,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		share,
		nil,
		windows.CREATE_NEW,
		flags,
		0,
	)
	if err != nil {
		return nil, "", fmt.Errorf("create delete-on-close spill file %s: %w", path, err)
	}
	return os.NewFile(uintptr(h), path), path, nil
}

func checkSpillFileFreeSpace(f *os.File, fileOff, writeLen int64, checkedOff *int64) error {
	if f == nil || writeLen <= 0 {
		return nil
	}
	endOff := fileOff + writeLen
	if checkedOff != nil && *checkedOff > 0 && endOff-*checkedOff < spillFreeCheckStep && writeLen < spillFreeCheckStep {
		return nil
	}
	avail, total, ok := dirFreeSpaceWindows(filepath.Dir(f.Name()))
	if !ok {
		return nil
	}
	floor := spillFreeSpaceFloor(total)
	if avail-writeLen < floor {
		return fmt.Errorf("%w: %d bytes remaining after write (floor %d bytes)", ErrSpillLowDiskSpace, avail-writeLen, floor)
	}
	if checkedOff != nil {
		*checkedOff = endOff
	}
	return nil
}

func paceSpillPageCache(_ *os.File, _ int64, _, _ *int64) {}

func evictSpillReadPages(_ *os.File, _ int64, _ *int64, _ bool) {}

func adviseSpillReadStart(_ *os.File, _ int64, _ *int64) {}

func adviseSpillReadAhead(_ *os.File, _, _ int64, _ *int64) {}
