package replay

import (
	matcherUtils "go.keploy.io/server/v3/pkg/matcher"
)

// responseIgnoreOrdering is the ignoreOrdering the response comparison runs
// with (matcherUtils.ResponseIgnoreOrdering, honouring test.ignoreOrdering).
// The replay's template layer reads it too, so what it asserts of a variable's
// place in an array, and what it refuses there, follow the comparison the
// test case gets. (A streamed use is asserted at its index either way:
// templates.Run.StreamUseFailures.)
func (r *Replayer) responseIgnoreOrdering() bool {
	return matcherUtils.ResponseIgnoreOrdering(r.config.Test.IgnoreOrdering)
}
