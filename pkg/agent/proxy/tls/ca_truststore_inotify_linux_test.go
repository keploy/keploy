//go:build linux

package tls

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"syscall"
	"testing"
)

type trustStoreDirWatch struct {
	fd int
}

func newTrustStoreDirWatch(t *testing.T, dir string) *trustStoreDirWatch {
	t.Helper()
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		t.Fatalf("inotify_init1: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Close(fd) })
	if _, err := syscall.InotifyAddWatch(fd, dir, syscall.IN_CREATE|syscall.IN_MOVED_TO); err != nil {
		t.Fatalf("inotify_add_watch(%s): %v", dir, err)
	}
	return &trustStoreDirWatch{fd: fd}
}

func (w *trustStoreDirWatch) drainEvents(t *testing.T) (created, movedTo []string) {
	t.Helper()
	buf := make([]byte, 4096)
	for {
		n, err := syscall.Read(w.fd, buf)
		if err != nil {
			if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) {
				return created, movedTo
			}
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			t.Fatalf("read inotify: %v", err)
		}
		if n <= 0 {
			return created, movedTo
		}
		off := 0
		for off+syscall.SizeofInotifyEvent <= n {
			mask := binary.NativeEndian.Uint32(buf[off+4 : off+8])
			nameLen := int(binary.NativeEndian.Uint32(buf[off+12 : off+16]))
			off += syscall.SizeofInotifyEvent
			if nameLen < 0 || off+nameLen > n {
				break
			}
			raw := buf[off : off+nameLen]
			off += nameLen
			if nul := bytes.IndexByte(raw, 0); nul >= 0 {
				raw = raw[:nul]
			}
			name := string(raw)
			if mask&syscall.IN_CREATE != 0 {
				created = append(created, name)
			}
			if mask&syscall.IN_MOVED_TO != 0 {
				movedTo = append(movedTo, name)
			}
		}
	}
}

func (w *trustStoreDirWatch) clear(t *testing.T) {
	t.Helper()
	_, _ = w.drainEvents(t)
}

func (w *trustStoreDirWatch) drainAndAssert(t *testing.T, iter int, targetName string) {
	t.Helper()
	created, movedTo := w.drainEvents(t)
	if len(created) == 0 {
		t.Fatalf("iteration %d: inotify observed zero IN_CREATE events", iter)
	}
	tmpPrefix := "." + targetName + ".tmp-"
	for _, name := range created {
		if name == targetName || !strings.HasPrefix(name, tmpPrefix) {
			t.Fatalf("iteration %d: unexpected IN_CREATE for %q (want only staging prefix %q)", iter, name, tmpPrefix)
		}
	}
	foundRename := false
	for _, name := range movedTo {
		if name == targetName {
			foundRename = true
			break
		}
	}
	if !foundRename {
		t.Fatalf("iteration %d: inotify observed no IN_MOVED_TO for %q (got %v)", iter, targetName, movedTo)
	}
}
