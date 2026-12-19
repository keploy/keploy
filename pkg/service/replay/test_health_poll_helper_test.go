package replay

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
)

func setTestHealthPollTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	prev := defaultHealthPollTimeout
	if d > 0 {
		defaultHealthPollTimeout = d
	} else {
		defaultHealthPollTimeout = config.DefaultHealthPollTimeout
	}
	t.Cleanup(func() {
		defaultHealthPollTimeout = prev
	})
}
