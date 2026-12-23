package supervisor

import (
	"context"
	"io"
)

// LeftOutBodySpillFailed is the reason an HTTP/1 recorder leaves an exchange
// out when writing a large response body to its BodySpill fails (for example,
// when a spill budget is exhausted or disk I/O fails). The parser drains the
// remaining body bytes in discard mode and keeps recording later exchanges on
// the connection.
const LeftOutBodySpillFailed = "response body spill failed"

// BodySpill is an unlinked, seekable scratch store for a single large captured
// HTTP body so the parser streams multi-MiB bodies out of RAM while the kernel
// capture ring is draining, then reads the body once when building the mock.
type BodySpill interface {
	io.Writer
	io.ReaderAt
	Size() int64
	Close() error
}

// BodySpillOpener creates a BodySpill for one large HTTP exchange. Returning
// (nil, nil) signals that disk spill is intentionally disabled and the caller
// should stay in memory.
type BodySpillOpener func() (BodySpill, error)

type bodySpillOpenerKey struct{}

// WithBodySpillOpener attaches opener to ctx so parsers stream large bodies
// through the caller's spill store (for example an encrypted capturespill file
// in DaemonSet mode). Zero bytes are added to Session.
func WithBodySpillOpener(ctx context.Context, opener BodySpillOpener) context.Context {
	if opener == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, bodySpillOpenerKey{}, opener)
}

// InheritBodySpillOpener returns ctx unchanged when it already carries a
// BodySpillOpener or fallback does not; otherwise it attaches fallback's
// opener to ctx so callers that attach an opener on Session.Ctx never miss.
func InheritBodySpillOpener(ctx, fallback context.Context) context.Context {
	if ctx != nil {
		if opener, ok := ctx.Value(bodySpillOpenerKey{}).(BodySpillOpener); ok && opener != nil {
			return ctx
		}
	}
	if fallback == nil {
		return ctx
	}
	if opener, ok := fallback.Value(bodySpillOpenerKey{}).(BodySpillOpener); ok && opener != nil {
		return WithBodySpillOpener(ctx, opener)
	}
	return ctx
}

// HasBodySpillOpener reports whether ctx carries a non-nil BodySpillOpener.
// Callers can distinguish an attached opener intentionally returning (nil, nil)
// ("spill disabled; stay in memory without writing plaintext temp files") from
// a plain OSS context with no opener attached.
func HasBodySpillOpener(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	opener, ok := ctx.Value(bodySpillOpenerKey{}).(BodySpillOpener)
	return ok && opener != nil
}

// OpenBodySpill opens a BodySpill using the opener attached to ctx. When no
// opener is attached, it returns (nil, nil) so callers without a configured
// spill store stay in memory without writing plaintext temporary files.
func OpenBodySpill(ctx context.Context) (BodySpill, error) {
	if ctx != nil {
		if opener, ok := ctx.Value(bodySpillOpenerKey{}).(BodySpillOpener); ok && opener != nil {
			return opener()
		}
	}
	return nil, nil
}
