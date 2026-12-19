package http

import (
	"os"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	keployLog "go.keploy.io/server/v3/utils/log"
)

// The exact view's verify mode is on in every row: each recording the learn
// step reads as it kept it parsed (recordedParts) is parsed again and
// compared, so a row that changes a recording in place panics.
// Existing HTTP mismatch-redaction tests assert specific non-secret field
// values in rendered reports, so KEPLOY_LOG_CONTENT=1 is enabled by default
// for this package; default-redacted report behavior is verified explicitly in
// pkg/agent/proxy/integrations/mismatch/content_test.go and with
// t.Setenv(keployLog.ContentEnv, "") below.
func TestMain(m *testing.M) {
	integrations.ExactViewVerify.Store(true)
	_ = os.Setenv(keployLog.ContentEnv, "1")
	os.Exit(m.Run())
}
