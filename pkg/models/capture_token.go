package models

import "context"

// CaptureWindowTokenHeader identifies a logical per-test error-capture window
// open request so a transport-level retry after a lost HTTP response is
// idempotent on the agent instead of swapping the active accumulator and
// dropping carried misses.
const CaptureWindowTokenHeader = "X-Keploy-Capture-Token"

type captureWindowTokenKey struct{}

// WithCaptureWindowToken attaches token to ctx for Begin/ContinueTestErrorCapture.
func WithCaptureWindowToken(ctx context.Context, token string) context.Context {
	if token == "" {
		return ctx
	}
	return context.WithValue(ctx, captureWindowTokenKey{}, token)
}

// CaptureWindowToken returns the per-open idempotency token attached to ctx, or "".
func CaptureWindowToken(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	tok, _ := ctx.Value(captureWindowTokenKey{}).(string)
	return tok
}
