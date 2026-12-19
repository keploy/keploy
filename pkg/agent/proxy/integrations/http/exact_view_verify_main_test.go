package http

import (
	"os"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
)

// The exact view's verify mode is on in every row: each recording the learn
// step reads as it kept it parsed (recordedParts) is parsed again and
// compared, so a row that changes a recording in place panics.
func TestMain(m *testing.M) {
	integrations.ExactViewVerify.Store(true)
	os.Exit(m.Run())
}
