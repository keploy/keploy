package replay

import (
	"context"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

func TestReplayReportCarriesDNSSlotOverflowNotice(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			h := newPartialRunHarness(t, 1, 0)
			h.replayer.config.Test.Mocking = true
			dnsOverflow := models.CaptureLosses{{
				Kind:  models.CaptureLossDNSSlotOverflow,
				Count: 4,
				What:  "ipv4=4 ipv6=0 (limit 16)",
			}}
			answers := []models.CaptureLosses{dnsOverflow}
			if proven == "1" {
				// Under KEPLOY_PROVEN=1, markPIDMaps reads baseline first, then test end reads overflow.
				answers = []models.CaptureLosses{nil, dnsOverflow}
			}
			instr := &prLossInstr{
				prInstr: h.instr,
				answers: answers,
			}
			h.replayer.instrumentation = instr
			h.replayer.markPIDMaps(context.Background())

			status := h.run(t)
			wantSubstr := "4 DNS queries refused: more than 16 distinct nameservers"
			if proven == "0" {
				if status != models.TestSetStatusPassed {
					t.Fatalf("default mode test set status = %q, want PASSED (warning only, never flip PASSED to FAILED)", status)
				}
				if h.report.report.CaptureVerification != nil {
					t.Fatalf("default mode CaptureVerification = %+v, want nil", h.report.report.CaptureVerification)
				}
				foundWarn := false
				for _, w := range h.report.report.CaptureWarnings {
					if strings.Contains(w, wantSubstr) {
						foundWarn = true
						break
					}
				}
				if !foundWarn {
					t.Fatalf("CaptureWarnings = %+v, want entry containing %q", h.report.report.CaptureWarnings, wantSubstr)
				}
			} else {
				if status != models.TestSetStatusFailed {
					t.Fatalf("proven mode test set status = %q, want FAILED", status)
				}
				// Under KEPLOY_PROVEN=1, the running test is charged the capture loss directly.
				foundInTest := false
				for _, tr := range h.report.report.Tests {
					if strings.Contains(tr.FailureInfo.CaptureIncomplete.Text(), wantSubstr) {
						foundInTest = true
					}
				}
				cv := h.report.report.CaptureVerification
				foundInSet := cv != nil && strings.Contains(cv.Reason, wantSubstr)
				if !foundInTest && !foundInSet {
					t.Fatalf("expected %q in test FailureInfo.CaptureIncomplete or set CaptureVerification (got tests=%+v cv=%+v)", wantSubstr, h.report.report.Tests, cv)
				}
			}
		})
	}
}
