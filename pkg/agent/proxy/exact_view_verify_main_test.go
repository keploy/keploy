package proxy

import (
	"os"
	"testing"

	keployLog "go.keploy.io/server/v3/utils/log"
)

// Every row runs with the exact view's verify mode on (exactViewVerify): a read
// the view keeps materialised that differs from the same read recomputed fails
// the row.
func TestMain(m *testing.M) {
	exactViewVerify.Store(true)
	_ = os.Setenv(keployLog.ContentEnv, "1")
	os.Exit(m.Run())
}
