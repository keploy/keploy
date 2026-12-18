package replay

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

// A result passed whole (an additive auto-pass) keeps no body size it never
// compared: a gRPC result, or an HTTP body read whole, leaves it zero and out
// of the report, not {normal: true, expected: 0, actual: 0}. A size that was
// compared (a body over 1 MB skipped) is marked normal.
func TestNormalizePassingResultMarksOnlyAComparedBodySize(t *testing.T) {
	r := &models.Result{StatusCode: models.IntResult{Expected: 200, Actual: 200}}
	normalizePassingHTTPResult(r)
	if !r.BodySizeResult.IsZero() {
		t.Fatalf("a size never compared became %+v", r.BodySizeResult)
	}
	r = &models.Result{BodySizeResult: models.IntResult{Expected: 2 << 20, Actual: 3 << 20}}
	normalizePassingHTTPResult(r)
	if !r.BodySizeResult.Normal || r.BodySizeResult.Expected != 2<<20 {
		t.Fatalf("a compared size: %+v, want it marked normal", r.BodySizeResult)
	}
}
