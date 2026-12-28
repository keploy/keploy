//go:build unix

package models

import (
	"syscall"
	"testing"
)

func mapReadOnly(t *testing.T, data []byte) []byte {
	t.Helper()
	page := syscall.Getpagesize()
	n := ((len(data) + page - 1) / page) * page
	if n == 0 {
		n = page
	}
	mem, err := syscall.Mmap(-1, 0, n, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		t.Fatalf("mmap failed: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Munmap(mem) })
	copy(mem, data)
	if err := syscall.Mprotect(mem, syscall.PROT_READ); err != nil {
		t.Fatalf("mprotect PROT_READ failed: %v", err)
	}
	return mem[:len(data)]
}
