package matcher

import (
	"cmp"
	"slices"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
)

// SortFailedAssertions puts the failed assertions an AssertionMatch found in
// a fixed order, whatever order the test case's assertions (a map) ran in:
// by type, then by header ignoring case, then by the header as written. An
// assertion named twice for one header (header_exists: [X-A, X-A]) is kept
// once.
func SortFailedAssertions(failed []models.FailedAssertion) []models.FailedAssertion {
	slices.SortFunc(failed, func(a, b models.FailedAssertion) int {
		return cmp.Or(
			cmp.Compare(a.Type, b.Type),
			cmp.Compare(strings.ToLower(a.Key), strings.ToLower(b.Key)),
			cmp.Compare(a.Key, b.Key),
		)
	})
	return slices.Compact(failed)
}
