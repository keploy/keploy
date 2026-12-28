//go:build !unix

package http

import (
	"bytes"
	"testing"
)

func mapReadOnly(t *testing.T, src []byte) []byte {
	t.Helper()
	cp := bytes.Clone(src)
	t.Cleanup(func() {
		if !bytes.Equal(cp, src) {
			t.Fatal("input slice was mutated")
		}
	})
	return cp
}
