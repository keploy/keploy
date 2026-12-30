package proxy

import (
	"context"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestOpenTestErrorCapture_RepeatedSameTokenPreservesCarriedMisses verifies
// that when a per-test error-capture open is retried with the same
// CaptureWindowToken (e.g. after a lost HTTP response), the agent keeps the
// already-open unread accumulator intact instead of swapping and dropping
// carried between-test misses.
func TestOpenTestErrorCapture_RepeatedSameTokenPreservesCarriedMisses(t *testing.T) {
	p := &Proxy{logger: zap.NewNop()}

	// Seed a between-test miss in pendingMockErrors before opening test-2.
	carriedErr := models.ParserError{
		ParserErrorType: models.ErrMockNotFound,
		MismatchReport: &models.MockMismatchReport{
			Protocol:      "HTTP",
			ActualSummary: "GET /between",
		},
	}
	p.pendingMockErrors.add(carriedErr)

	tokCtx := models.WithCaptureWindowToken(context.Background(), "test-2#1")
	p.ContinueTestErrorCaptureCtx(tokCtx)
	windowsAfterFirstOpen := p.testWindows.Load()

	// Retry with the same token (simulating lost HTTP answer on attempt 1).
	p.ContinueTestErrorCaptureCtx(tokCtx)
	if gotWins := p.testWindows.Load(); gotWins != windowsAfterFirstOpen {
		t.Fatalf("same-token retry swapped capture window: testWindows %d -> %d", windowsAfterFirstOpen, gotWins)
	}

	got, err := p.GetMockErrors(models.WithTestEndRead(context.Background(), "test-2"))
	if err != nil {
		t.Fatalf("GetMockErrors(test-2): %v", err)
	}
	if len(got) != 1 || got[0].ActualSummary != "GET /between" {
		t.Fatalf("GetMockErrors() = %+v after same-token retry; want 1 carried miss (GET /between)", got)
	}

	// Once read, a new open with a fresh token opens a clean window.
	nextCtx := models.WithCaptureWindowToken(context.Background(), "test-3#2")
	p.ContinueTestErrorCaptureCtx(nextCtx)
	after, err := p.GetMockErrors(models.WithTestEndRead(context.Background(), "test-3"))
	if err != nil {
		t.Fatalf("GetMockErrors(test-3): %v", err)
	}
	if len(after) != 0 {
		t.Fatalf("GetMockErrors() for next test = %+v; want empty", after)
	}
}
