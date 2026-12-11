package http

import "time"

// SetReplayCallersRetryAfter sets replayCallersRetryAfter for a test of the
// external test package, and returns what puts it back.
func SetReplayCallersRetryAfter(d time.Duration) (restore func()) {
	old := replayCallersRetryAfter
	replayCallersRetryAfter = d
	return func() { replayCallersRetryAfter = old }
}
