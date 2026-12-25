//go:build unix

package mocknoise

import (
	"syscall"
	"testing"
	"unsafe"
)

func readOnlyString(t *testing.T, src string) string {
	t.Helper()
	if len(src) == 0 {
		return ""
	}
	pageSize := syscall.Getpagesize()
	mapLen := ((len(src) + pageSize - 1) / pageSize) * pageSize
	mem, err := syscall.Mmap(-1, 0, mapLen, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
	if err != nil {
		t.Fatalf("mmap: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Munmap(mem) })
	copy(mem, src)
	if err := syscall.Mprotect(mem, syscall.PROT_READ); err != nil {
		t.Fatalf("mprotect PROT_READ: %v", err)
	}
	return unsafe.String(unsafe.SliceData(mem), len(src))
}
