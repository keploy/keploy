//go:build unix

package http

import (
	"syscall"
	"testing"
)

func mapReadOnly(t *testing.T, src []byte) []byte {
	t.Helper()
	pageSize := syscall.Getpagesize()
	mapLen := ((len(src) + pageSize - 1) / pageSize) * pageSize
	if mapLen == 0 {
		mapLen = pageSize
	}
	mem, err := syscall.Mmap(-1, 0, mapLen, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
	if err != nil {
		t.Fatalf("mmap: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Munmap(mem) })
	copy(mem, src)
	if err := syscall.Mprotect(mem, syscall.PROT_READ); err != nil {
		t.Fatalf("mprotect PROT_READ: %v", err)
	}
	return mem[:len(src)]
}
