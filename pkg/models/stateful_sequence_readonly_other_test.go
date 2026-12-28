//go:build !unix

package models

import "testing"

func mapReadOnly(t *testing.T, data []byte) []byte {
	t.Helper()
	cp := make([]byte, len(data))
	copy(cp, data)
	return cp
}
