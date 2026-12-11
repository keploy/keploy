// Package textbody provides a thin OSS extension hook so an enterprise text
// body comparator can evaluate marked non-JSON text responses (HTML, XML,
// plain text, CSV) without placing judging logic in OSS. When no comparator is
// registered, Compare is a single atomic load no-op.
package textbody

import (
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/models"
)

// Input carries the recorded test case, live HTTP response, cloned app-wide
// text noise configuration, and whether strict comparison (compareAll or the
// proven switch) is active.
type Input struct {
	TestCase        *models.TestCase
	ActualResp      *models.HTTPResp
	GlobalTextNoise map[string][]string
	Strict          bool
}

// Outcome reports how a registered text-body comparator evaluated Input.
type Outcome struct {
	// Handled is true when the comparator judged or explicitly excused the
	// body (marked valid, warned, failed, or ignored via noise). When false
	// (unmarked test, unsupported media type, checksum mismatch, >1 MB), the
	// OSS matcher falls through to its unchanged default behavior.
	Handled bool
	// Compared is true when body bytes were actually compared (as opposed to
	// skipped via wildcard/per-test ignore). Only a real passing comparison
	// unlocks body-digest header excusal (ETag/Digest).
	Compared bool
	// Matched is true when the body matched modulo learned/dynamic ranges or
	// was explicitly ignored by noise.
	Matched bool
	// WarnOnly is true when !Matched in warn mode (non-strict): the test stays
	// passing while Result carries Status=warn and Changed=true.
	WarnOnly bool
	// Result carries structured comparison metadata attached to Result.TextBody
	// even when Handled is false (for example, an unmarked body that changed).
	Result *models.TextBodyResult
}

// Comparator evaluates non-JSON text responses for the HTTP matcher.
type Comparator interface {
	Compare(in Input) Outcome
}

var registered atomic.Pointer[Comparator]

// Register installs c as the active text-body comparator. Passing nil clears
// the registration (for tests).
func Register(c Comparator) {
	if c == nil {
		registered.Store(nil)
		return
	}
	registered.Store(&c)
}

// Compare invokes the registered comparator, returning (Outcome{}, false) when
// none is installed.
func Compare(in Input) (Outcome, bool) {
	p := registered.Load()
	if p == nil || *p == nil {
		return Outcome{}, false
	}
	return (*p).Compare(in), true
}
