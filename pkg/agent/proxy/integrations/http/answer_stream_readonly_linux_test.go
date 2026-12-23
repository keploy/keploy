//go:build linux

package http

import (
	"syscall"
	"testing"
	"unsafe"
)

// newReadOnlyString places data in a kernel PROT_READ-only mmap region and
// returns a string backed by those read-only pages. Any write through an
// unsafe.Slice aliasing the string's backing memory immediately traps with
// SIGSEGV rather than silently corrupting pooled mock state.
func newReadOnlyString(t *testing.T, data []byte) string {
	t.Helper()
	if len(data) == 0 {
		return ""
	}
	pageSize := syscall.Getpagesize()
	mapLen := ((len(data) + pageSize - 1) / pageSize) * pageSize
	mem, err := syscall.Mmap(-1, 0, mapLen, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
	if err != nil {
		t.Fatalf("mmap read-only backing: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Munmap(mem)
	})
	copy(mem, data)
	if err := syscall.Mprotect(mem, syscall.PROT_READ); err != nil {
		t.Fatalf("mprotect PROT_READ: %v", err)
	}
	return unsafe.String(&mem[0], len(data))
}
