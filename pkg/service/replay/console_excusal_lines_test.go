package replay

import (
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// TestTestSetSummaryConsoleLines_BothModes pins the keploy test console wiring
// for both outgoing request excusal lines (HeaderExcusedLines) and response
// env-rewrite excusal lines (ResponseEnvExcusedLine), ensuring each test's
// last cycle emits value-free lines and clean runs emit none.
func TestTestSetSummaryConsoleLines_BothModes(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			// Clean run with no excusals produces no console lines.
			clean := []models.TestResult{
				{TestCaseID: "test-clean"},
			}
			if got := testSetSummaryConsoleLines(clean); len(got) != 0 {
				t.Fatalf("clean run emitted unexpected console lines: %v", got)
			}

			// Multi-cycle test: only the last cycle for test-1 is emitted,
			// containing both HeaderExcusedLines and ResponseEnvExcusedLine.
			results := []models.TestResult{
				{
					TestCaseID: "test-1",
					Answers: []models.UnmatchedCall{
						{
							Protocol:      "HTTP",
							ActualSummary: "GET /stale-cycle",
							ClosestMock:   "mock-stale",
							Answer:        models.AnswerHeaderExcused,
							Differs:       []string{"header.x-stale"},
						},
					},
					Result: models.Result{
						EnvNoise: []models.EnvNoiseHit{
							{Field: "header.x-stale-resp", EnvKey: "STALE_KEY"},
						},
					},
				},
				{
					TestCaseID: "test-1",
					Answers: []models.UnmatchedCall{
						{
							Protocol:      "HTTP",
							ActualSummary: "POST /v1/orders",
							ClosestMock:   "mock-orders-1",
							Answer:        models.AnswerHeaderExcused,
							Differs:       []string{"body", "header.x-pod-name", "path"},
							FieldReasons: []models.FieldReason{
								{Field: "body", Why: "pod_identity_value: substituted by CLOUD_VPC"},
								{Field: "header.x-pod-name", Why: "pod_identity_value: substituted by POD_NAME"},
								{Field: "path", Why: "pod_identity_value: substituted by POD_NAME"},
							},
						},
					},
					Result: models.Result{
						EnvNoise: []models.EnvNoiseHit{
							{Field: "header.x-served-by", EnvKey: "HOSTNAME"},
							{Field: "body.host", EnvKey: "POD_NAME"},
						},
					},
				},
			}

			lines := testSetSummaryConsoleLines(results)
			if len(lines) != 2 {
				t.Fatalf("got %d console lines (%v), want 2 (outgoing excusal + response env excusal)", len(lines), lines)
			}

			joined := strings.Join(lines, "\n")
			if strings.Contains(joined, "stale") || strings.Contains(joined, "STALE_KEY") {
				t.Fatalf("earlier cycle must not appear in summary lines: %v", lines)
			}
			// Outgoing request excusal line.
			if !strings.Contains(lines[0], "test-1") ||
				!strings.Contains(lines[0], "mock-orders-1") ||
				!strings.Contains(lines[0], "header.x-pod-name") ||
				!strings.Contains(lines[0], "path") {
				t.Fatalf("unexpected outgoing excusal console line: %q", lines[0])
			}
			// Response env-rewrite excusal line.
			if !strings.Contains(lines[1], "test-1") ||
				!strings.Contains(lines[1], "header.x-served-by") ||
				!strings.Contains(lines[1], "HOSTNAME") ||
				!strings.Contains(lines[1], "body.host") ||
				!strings.Contains(lines[1], "POD_NAME") {
				t.Fatalf("unexpected response env excusal console line: %q", lines[1])
			}
		})
	}
}
