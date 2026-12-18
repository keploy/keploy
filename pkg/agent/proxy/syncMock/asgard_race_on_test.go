//go:build race

package manager

import "time"

const (
	// Under -race, TSAN instrumentation plus CFS throttling on shared runners
	// pushes normal ~2-4ms lock holds past 120ms while the heldTree op ceilings
	// guard O(B * log H) tree work directly. Keep a 500ms lock-hold backstop
	// here alongside the strict 25ms !race bound, and keep the 50ms p95
	// concurrent resolve lag bound in both plain and -race builds.
	asgardLockHoldLimit      = 500 * time.Millisecond
	asgardConcurrentLagLimit = 50 * time.Millisecond
)
