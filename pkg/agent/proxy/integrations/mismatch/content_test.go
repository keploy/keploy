package mismatch

import (
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	keployLog "go.keploy.io/server/v3/utils/log"
)

func TestBuilder_ContentRedactedByDefaultAndIncludedWhenEnabled(t *testing.T) {
	const (
		recEmail  = "recorded.customer@example.com"
		liveEmail = "live.customer@example.com"
		recBody   = `POST /users HTTP/1.1` + "\n\n" + `{"email":"recorded.customer@example.com"}`
		liveBody  = `POST /users HTTP/1.1` + "\n\n" + `{"email":"live.customer@example.com"}`
	)

	build := func() *models.MockMismatchReport {
		return NewReport(ProtocolHTTP, "POST /users").
			WithPhase(models.MatchPhaseExhausted, 2).
			WithClosest("mock-1", []models.MockFieldDiff{
				{Path: "body.email", Kind: models.DiffKindValueChanged, Expected: recEmail, Actual: liveEmail},
				{Path: "body.age", Kind: models.DiffKindTypeChanged, Expected: "number: 42", Actual: "string: forty-two"},
				{Path: "body.opt", Kind: models.DiffKindMissingInLive, Expected: "secret-opt"},
			}).
			WithRenderedRequests(recBody, liveBody).
			Build()
	}

	t.Run("default_redacts_raw_payloads_and_values", func(t *testing.T) {
		t.Setenv(keployLog.ContentEnv, "")
		r := build()

		for _, leak := range []string{recEmail, liveEmail, "forty-two", "secret-opt", "42"} {
			if strings.Contains(r.Diff, leak) || strings.Contains(r.ClosestMockReq, leak) || strings.Contains(r.ReceivedReq, leak) {
				t.Fatalf("report leaked %q by default: diff=%q closest=%q received=%q", leak, r.Diff, r.ClosestMockReq, r.ReceivedReq)
			}
		}
		if len(r.FieldDiffs) != 3 {
			t.Fatalf("FieldDiffs len = %d, want 3", len(r.FieldDiffs))
		}
		if r.FieldDiffs[0].Path != "body.email" || r.FieldDiffs[0].Expected != ValueRedacted || r.FieldDiffs[0].Actual != ValueRedacted {
			t.Fatalf("FieldDiffs[0] = %+v, want redacted values with path kept", r.FieldDiffs[0])
		}
		if r.FieldDiffs[1].Expected != "number: "+ValueRedacted || r.FieldDiffs[1].Actual != "string: "+ValueRedacted {
			t.Fatalf("FieldDiffs[1] = %+v, want type prefix preserved with redacted values", r.FieldDiffs[1])
		}
		if r.FieldDiffs[2].Expected != ValueRedacted || r.FieldDiffs[2].Actual != "" {
			t.Fatalf("FieldDiffs[2] = %+v, want expected redacted and absent actual empty", r.FieldDiffs[2])
		}
		if !strings.Contains(r.ClosestMockReq, "redacted") || !strings.Contains(r.ReceivedReq, "redacted") {
			t.Fatalf("rendered requests should be summarized when redacted: closest=%q received=%q", r.ClosestMockReq, r.ReceivedReq)
		}
		if !strings.Contains(r.Diff, "body.email") {
			t.Fatalf("Diff must keep field path: %q", r.Diff)
		}
	})

	t.Run("enabled_preserves_raw_payloads_and_values", func(t *testing.T) {
		t.Setenv(keployLog.ContentEnv, "1")
		r := build()

		if r.FieldDiffs[0].Expected != recEmail || r.FieldDiffs[0].Actual != liveEmail {
			t.Fatalf("FieldDiffs[0] = %+v, want raw values when %s=1", r.FieldDiffs[0], keployLog.ContentEnv)
		}
		if r.ClosestMockReq != recBody || r.ReceivedReq != liveBody {
			t.Fatalf("rendered requests should be preserved when %s=1", keployLog.ContentEnv)
		}
		if !strings.Contains(r.Diff, recEmail) || !strings.Contains(r.Diff, liveEmail) {
			t.Fatalf("Diff should include raw values when %s=1: %q", keployLog.ContentEnv, r.Diff)
		}
	})

	t.Run("explicit_structural_diff_is_preserved_by_default", func(t *testing.T) {
		t.Setenv(keployLog.ContentEnv, "")
		const summary = "binds differ at $2"
		r := NewReport(ProtocolPostgres, "SELECT 1").
			WithPhase(models.MatchPhaseExhausted, 1).
			WithDiff(summary).
			Build()
		if r.Diff != summary {
			t.Fatalf("explicit Diff = %q, want %q preserved when %s is unset", r.Diff, summary, keployLog.ContentEnv)
		}
	})
}
