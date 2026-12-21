package pkg

import (
	"context"
	"io"
)

// ResponseBodyPolicy lets a TestHooks wrapper declare whether it inspects or
// transforms live HTTP response bodies after SimulateRequest returns.
type ResponseBodyPolicy struct {
	// RequireFullBody forces SimulateHTTP onto the in-memory response path
	// (disabling >1 MiB streaming body omission) so post-simulate readers see
	// the complete response body.
	RequireFullBody bool
	// WrapBodyReader is invoked only when the raw post-Content-Encoding
	// response body exceeds the inline threshold and SimulateHTTP transitions
	// to streaming. It is never called for <=1 MiB bodies (which keep raw
	// bytes intact for post-simulate hooks). finalize (if non-nil) runs at EOF
	// and fails closed on error.
	WrapBodyReader func(ctx context.Context, contentType string, r io.Reader) (wrapped io.Reader, finalize func() error)
}
