package replay

import (
	matcherUtils "go.keploy.io/server/v3/pkg/matcher"
)

// additiveAutoPassOff reports whether a response that only gained fields is
// failed like any other difference rather than passed by default: under
// auto-replay, which replays the very build it recorded.
func (r *Replayer) additiveAutoPassOff() bool {
	return r.config.Test.AutoReplay
}

// responseIgnoreOrdering is the ignoreOrdering the response comparison runs
// with (matcherUtils.ResponseIgnoreOrdering, honouring test.ignoreOrdering).
// The replay's template layer reads it too, so what it asserts of a variable's
// place in an array, and what it refuses there, follow the comparison the
// test case gets. (A streamed use is asserted at its index either way:
// templates.Run.StreamUseFailures.)
func (r *Replayer) responseIgnoreOrdering() bool {
	return matcherUtils.ResponseIgnoreOrdering(r.config.Test.IgnoreOrdering)
}
