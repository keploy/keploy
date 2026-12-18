//go:build !race

package manager

import "time"

const (
	asgardLockHoldLimit      = 25 * time.Millisecond
	asgardConcurrentLagLimit = 50 * time.Millisecond
)
