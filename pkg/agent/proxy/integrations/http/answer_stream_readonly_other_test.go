//go:build !linux

package http

import (
	"crypto/sha256"
	"testing"
)

// newReadOnlyString returns a string copy of data and verifies in t.Cleanup
// that the backing bytes were never mutated.
func newReadOnlyString(t *testing.T, data []byte) string {
	t.Helper()
	if len(data) == 0 {
		return ""
	}
	s := string(data)
	want := sha256.Sum256(data)
	t.Cleanup(func() {
		got := sha256.Sum256([]byte(s))
		if got != want {
			t.Fatalf("stored response body was mutated during serve (sha256 changed)")
		}
	})
	return s
}
