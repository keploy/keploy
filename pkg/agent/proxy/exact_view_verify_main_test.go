package proxy

import (
	"os"
	"testing"
)

// Every row runs with the exact view's verify mode on (exactViewVerify): a read
// the view keeps materialised that differs from the same read recomputed fails
// the row.
func TestMain(m *testing.M) {
	exactViewVerify.Store(true)
	os.Exit(m.Run())
}
