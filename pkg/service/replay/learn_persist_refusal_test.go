package replay

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

func TestLearnPersistRefusal(t *testing.T) {
	for _, tc := range []struct {
		name              string
		unchecked         string
		notJudged         string
		captureIncomplete string
		captureUnverified string
		status            models.TestSetStatus
		wantRefuse        bool
	}{
		{name: "clean passed set persists", status: models.TestSetStatusPassed, wantRefuse: false},
		{name: "clean failed set persists", status: models.TestSetStatusFailed, wantRefuse: false},
		{name: "unchecked hook refuses", unchecked: "hook modified request", status: models.TestSetStatusPassed, wantRefuse: true},
		{name: "notJudged refuses", notJudged: "stale mapping", status: models.TestSetStatusPassed, wantRefuse: true},
		{name: "captureIncomplete refuses", captureIncomplete: "missed 2 calls", status: models.TestSetStatusFailed, wantRefuse: true},
		{name: "captureUnverified refuses", captureUnverified: "agent restarted", status: models.TestSetStatusInternalErr, wantRefuse: true},
		{name: "internal err refuses", status: models.TestSetStatusInternalErr, wantRefuse: true},
		{name: "app halted refuses", status: models.TestSetStatusAppHalted, wantRefuse: true},
		{name: "user abort refuses", status: models.TestSetStatusUserAbort, wantRefuse: true},
		{name: "app fault refuses", status: models.TestSetStatusFaultUserApp, wantRefuse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := learnPersistRefusal(tc.unchecked, tc.notJudged, tc.captureIncomplete, tc.captureUnverified, tc.status)
			if (got != "") != tc.wantRefuse {
				t.Fatalf("learnPersistRefusal = %q, wantRefuse=%v", got, tc.wantRefuse)
			}
		})
	}
}
